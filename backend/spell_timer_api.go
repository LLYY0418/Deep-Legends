package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// spellTimerStatusResponse 对应 GET /api/spell-timer/status 和启用/确认接口的统一响应。
type spellTimerStatusResponse struct {
	Supported bool   `json:"supported"`
	Enabled   bool   `json:"enabled"`
	State     string `json:"state"` // ready | needs-confirm | off | unsupported
	Busy      bool   `json:"busy"`
	Declined  bool   `json:"declined,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (m *spellTimerManager) Status() spellTimerStatusResponse {
	if !m.deps.Supported() {
		return spellTimerStatusResponse{
			Supported: false,
			Enabled:   false,
			State:     "unsupported",
			Busy:      false,
		}
	}
	m.mu.Lock()
	enabled := m.enabled
	busy := m.installBusy
	isForeign := m.connected && m.isForeignClient
	needsConfirmFlag := m.helperNeedsConfirm
	m.mu.Unlock()

	if !enabled {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   false,
			State:     "off",
			Busy:      busy,
		}
	}
	if isForeign {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   true,
			State:     "ready",
			Busy:      busy,
		}
	}
	taskState := m.deps.QueryTaskState()
	if needsConfirmFlag || taskState != spellInputTaskReady {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   true,
			State:     "needs-confirm",
			Busy:      busy,
		}
	}
	return spellTimerStatusResponse{
		Supported: true,
		Enabled:   true,
		State:     "ready",
		Busy:      busy,
	}
}

// SetEnabled 处理开关切换：打开时仅在需要助手且任务非 ready 时弹一次系统确认；关闭保留任务并立刻停会话。
func (m *spellTimerManager) SetEnabled(ctx context.Context, enabled bool, persist func(bool) error) (spellTimerStatusResponse, int) {
	if !m.deps.Supported() {
		return spellTimerStatusResponse{
			Supported: false,
			Enabled:   false,
			State:     "unsupported",
			Busy:      false,
		}, http.StatusOK
	}

	if !enabled {
		if persist != nil {
			if err := persist(false); err != nil {
				return spellTimerStatusResponse{
					Supported: true,
					Enabled:   m.IsEnabled(),
					State:     m.Status().State,
					Error:     "设置保存失败",
				}, http.StatusInternalServerError
			}
		}
		m.SetEnabledFlag(false)
		return m.Status(), http.StatusOK
	}

	// 判断是否需要弹系统管理员确认
	m.mu.Lock()
	isForeign := m.connected && m.isForeignClient
	phase := m.phase
	m.mu.Unlock()

	needInstall := !isForeign && m.deps.QueryTaskState() != spellInputTaskReady
	if needInstall {
		if isSpellTimerConfirmBlockedPhase(phase) {
			resp := m.Status()
			resp.Error = "对局结束后再打开"
			return resp, http.StatusConflict
		}
		resp, code := m.runInstallOnce(ctx, func() error {
			if persist != nil {
				if err := persist(true); err != nil {
					return err
				}
			}
			m.SetEnabledFlag(true)
			m.ClearNeedsConfirm()
			return nil
		})
		if code == http.StatusOK && !resp.Declined {
			m.TryStartIfInGame()
		}
		return resp, code
	}

	if persist != nil {
		if err := persist(true); err != nil {
			resp := m.Status()
			resp.Error = "设置保存失败"
			return resp, http.StatusInternalServerError
		}
	}
	m.SetEnabledFlag(true)
	m.ClearNeedsConfirm()
	m.TryStartIfInGame()
	return m.Status(), http.StatusOK
}

// Confirm 在 needs-confirm 状态下重新安装助手任务；对局中一律拒绝，并发点击只弹一次。
func (m *spellTimerManager) Confirm(ctx context.Context) (spellTimerStatusResponse, int) {
	if !m.deps.Supported() {
		return spellTimerStatusResponse{
			Supported: false,
			Enabled:   false,
			State:     "unsupported",
			Busy:      false,
		}, http.StatusOK
	}
	m.mu.Lock()
	phase := m.phase
	m.mu.Unlock()
	if isSpellTimerConfirmBlockedPhase(phase) {
		resp := m.Status()
		resp.Error = "对局结束后再打开"
		return resp, http.StatusConflict
	}
	resp, code := m.runInstallOnce(ctx, func() error {
		m.ClearNeedsConfirm()
		return nil
	})
	if code == http.StatusOK && !resp.Declined {
		m.TryStartIfInGame()
	}
	return resp, code
}

func (m *spellTimerManager) runInstallOnce(ctx context.Context, onSuccess func() error) (spellTimerStatusResponse, int) {
	m.mu.Lock()
	if m.installBusy {
		m.mu.Unlock()
		resp := m.Status()
		resp.Busy = true
		return resp, http.StatusConflict
	}
	m.installBusy = true
	m.mu.Unlock()

	m.installMu.Lock()
	defer func() {
		m.installMu.Unlock()
		m.mu.Lock()
		m.installBusy = false
		m.mu.Unlock()
	}()

	err := m.deps.InstallTask(ctx)
	if err != nil {
		if errors.Is(err, errSpellInputDeclined) {
			resp := m.Status()
			resp.Busy = false
			resp.Declined = true
			return resp, http.StatusOK
		}
		resp := m.Status()
		resp.Busy = false
		resp.Error = "管理员确认未完成"
		return resp, http.StatusInternalServerError
	}
	if onSuccess != nil {
		if err := onSuccess(); err != nil {
			resp := m.Status()
			resp.Busy = false
			resp.Error = "设置保存失败"
			return resp, http.StatusInternalServerError
		}
	}
	resp := m.Status()
	resp.Busy = false
	return resp, http.StatusOK
}

// --- app 接线辅助方法 ---

func (a *app) ensureSpellTimerManager() *spellTimerManager {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.spellTimer != nil {
		return a.spellTimer
	}
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		LiveClient: &defaultSpellTimerLiveClient{app: a},
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			return a.loadSpellTimerChampionFace(championKey, championID)
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return a.loadSpellTimerSpellIcon(spellKey)
		},
		LoadSpellBaseCooldowns: func(ctx context.Context) map[string]float64 {
			return a.loadSpellTimerBaseCooldowns(ctx)
		},
		FetchSpectatorCosmic: func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic {
			return a.fetchSpellTimerSpectatorCosmic(ctx, region, selfPUUID, selfTeamID)
		},
		LookupCachedCosmic: func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
			return a.lookupCachedSpellTimerCosmic(playerRefs, championID, primaryStyleID, subStyleID)
		},
		RecordDiagnostic: func(event map[string]any) {
			a.recordDiagnostic(event)
		},
	})
	if a.storage != nil {
		mgr.SetEnabledFlag(a.storage.spellTimerSettings().Enabled)
	}
	a.spellTimer = mgr
	return mgr
}

func (a *app) stopSpellTimer(reason string) {
	a.mu.RLock()
	mgr := a.spellTimer
	a.mu.RUnlock()
	if mgr != nil {
		mgr.Stop(reason)
	}
}

func (a *app) notifySpellTimerPhase(client *LCUClient, phase string) {
	mgr := a.ensureSpellTimerManager()
	if client == nil {
		mgr.SetClientContext(false, false)
		return
	}
	isForeign := !isTencentClient(client)
	mgr.SetClientContext(true, isForeign)

	phase = strings.TrimSpace(phase)
	if !isSpellTimerActivePhase(phase) {
		mgr.HandlePhase(phase, nil)
		return
	}

	// 读取 LCU gameflow session 判断队列/地图/模式，避免在范围外对局产生任何副作用
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		meta := a.buildSpellTimerSessionMeta(ctx, client)
		mgr.HandlePhase(phase, meta)
	}()
}

func (a *app) buildSpellTimerSessionMeta(ctx context.Context, client *LCUClient) *spellTimerSessionMeta {
	if client == nil {
		return nil
	}
	var session struct {
		GameData struct {
			GameID int64 `json:"gameId"`
			Queue  struct {
				ID       int64  `json:"id"`
				MapID    int    `json:"mapId"`
				GameMode string `json:"gameMode"`
			} `json:"queue"`
			TeamOne []struct {
				ChampionID int64  `json:"championId"`
				PUUID      string `json:"puuid"`
				SummonerID int64  `json:"summonerId"`
			} `json:"teamOne"`
			TeamTwo []struct {
				ChampionID int64  `json:"championId"`
				PUUID      string `json:"puuid"`
				SummonerID int64  `json:"summonerId"`
			} `json:"teamTwo"`
		} `json:"gameData"`
		Map struct {
			ID       int    `json:"id"`
			GameMode string `json:"gameMode"`
		} `json:"map"`
	}
	if err := client.RequestJSON(ctx, "GET", "/lol-gameflow/v1/session", nil, &session); err != nil {
		return nil
	}
	mapID := session.Map.ID
	if mapID == 0 {
		mapID = session.GameData.Queue.MapID
	}
	gameMode := strings.TrimSpace(session.Map.GameMode)
	if gameMode == "" {
		gameMode = strings.TrimSpace(session.GameData.Queue.GameMode)
	}

	a.mu.RLock()
	summoner := a.summoner
	a.mu.RUnlock()

	var selfCandidates []string
	if summoner.GameName != "" && summoner.TagLine != "" {
		selfCandidates = append(selfCandidates, summoner.GameName+"#"+summoner.TagLine)
	}
	if summoner.GameName != "" {
		selfCandidates = append(selfCandidates, summoner.GameName)
	}
	if summoner.DisplayName != "" {
		selfCandidates = append(selfCandidates, summoner.DisplayName)
	}

	meta := &spellTimerSessionMeta{
		GameID:                 session.GameData.GameID,
		QueueID:                session.GameData.Queue.ID,
		MapID:                  mapID,
		GameMode:               gameMode,
		Elevated:               isTencentClient(client),
		Region:                 clientRiotPlatform(client),
		SelfPUUID:              strings.TrimSpace(summoner.PUUID),
		SelfIdentityCandidates: selfCandidates,
		EnemyChampionIDs:       make(map[string]int64),
		EnemyPlayerRefs:        make(map[string][]string),
	}

	// 判断己方队伍，收集敌方英雄 ID 与 playerRef（仅用于国服内存缓存查询）
	inTeamOne := false
	inTeamTwo := false
	for _, p := range session.GameData.TeamOne {
		if meta.SelfPUUID != "" && strings.EqualFold(p.PUUID, meta.SelfPUUID) {
			inTeamOne = true
			meta.SelfTeamID = 100
			break
		}
	}
	if !inTeamOne {
		for _, p := range session.GameData.TeamTwo {
			if meta.SelfPUUID != "" && strings.EqualFold(p.PUUID, meta.SelfPUUID) {
				inTeamTwo = true
				meta.SelfTeamID = 200
				break
			}
		}
	}
	enemyTeam := session.GameData.TeamTwo
	if inTeamTwo {
		enemyTeam = session.GameData.TeamOne
	}
	if inTeamOne || inTeamTwo {
		for _, p := range enemyTeam {
			if p.ChampionID <= 0 {
				continue
			}
			key := strings.ToLower(a.lookupSpellTimerChampionKeyByID(p.ChampionID))
			if key != "" {
				meta.EnemyChampionIDs[key] = p.ChampionID
				if ref := strings.TrimSpace(p.PUUID); ref != "" {
					meta.EnemyPlayerRefs[key] = append(meta.EnemyPlayerRefs[key], ref)
				}
			}
		}
	}
	return meta
}

func (a *app) lookupSpellTimerChampionKeyByID(championID int64) string {
	if a != nil && a.champions != nil && championID > 0 {
		a.champions.mu.Lock()
		meta, ok := a.champions.championMeta[int(championID)]
		a.champions.mu.Unlock()
		if ok && strings.TrimSpace(meta.Key) != "" {
			return strings.TrimSpace(meta.Key)
		}
	}
	return ""
}

func (a *app) lookupSpellTimerChampionIDByKey(championKey string) int64 {
	if a == nil || a.champions == nil || strings.TrimSpace(championKey) == "" {
		return 0
	}
	want := strings.ToLower(strings.TrimSpace(championKey))
	a.champions.mu.Lock()
	defer a.champions.mu.Unlock()
	if id, ok := a.champions.championIDs[want]; ok && id > 0 {
		return int64(id)
	}
	for id, meta := range a.champions.championMeta {
		if strings.EqualFold(meta.Key, want) || strings.EqualFold(meta.Slug, want) || strings.EqualFold(meta.NameEN, want) {
			return int64(id)
		}
	}
	return 0
}

func (a *app) loadSpellTimerChampionFace(championKey string, championID int64) ([]float32, bool) {
	id := championID
	if id <= 0 {
		id = a.lookupSpellTimerChampionIDByKey(championKey)
	}
	if id <= 0 {
		return nil, false
	}
	path := "/lol-game-data/assets/v1/champion-icons/" + formatInt64(id) + ".png"
	if data, ok := bundledChampionIcon(path); ok {
		if face, err := buildSpellTimerFaceTemplate(data); err == nil {
			return face, true
		}
	}
	a.mu.RLock()
	client := a.lcu
	a.mu.RUnlock()
	if client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if data, err := client.GetBytesContext(ctx, path); err == nil {
			if face, err := buildSpellTimerFaceTemplate(data); err == nil {
				return face, true
			}
		}
	}
	return nil, false
}

func (a *app) loadSpellTimerSpellIcon(spellKey string) (*MayhemPixelView, bool) {
	a.mu.RLock()
	client := a.lcu
	a.mu.RUnlock()
	if client == nil || strings.TrimSpace(spellKey) == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var spells []struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		IconPath string `json:"iconPath"`
	}
	if err := a.clientCatalogJSON(ctx, client, "/lol-game-data/assets/v1/summoner-spells.json", &spells); err != nil {
		return nil, false
	}
	wantLower := strings.ToLower(strings.TrimPrefix(spellKey, "Summoner"))
	for _, sp := range spells {
		lowerPath := strings.ToLower(sp.IconPath)
		if strings.Contains(lowerPath, strings.ToLower(spellKey)) || (wantLower != "" && strings.Contains(lowerPath, "summoner_"+wantLower)) {
			if data, err := client.GetBytesContext(ctx, sp.IconPath); err == nil {
				if view, err := decodeSpellTimerIconView(data); err == nil {
					return view, true
				}
			}
		}
	}
	return nil, false
}

func (a *app) loadSpellTimerBaseCooldowns(ctx context.Context) map[string]float64 {
	a.mu.RLock()
	client := a.lcu
	a.mu.RUnlock()
	if client == nil {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var spells []struct {
		ID       int64   `json:"id"`
		Name     string  `json:"name"`
		Cooldown float64 `json:"cooldown"`
		IconPath string  `json:"iconPath"`
	}
	if err := a.clientCatalogJSON(reqCtx, client, "/lol-game-data/assets/v1/summoner-spells.json", &spells); err != nil {
		return nil
	}
	idToKey := map[int64]string{
		4:  "SummonerFlash",
		12: "SummonerTeleport",
		1:  "SummonerBoost",
		3:  "SummonerExhaust",
		6:  "SummonerHaste",
		7:  "SummonerHeal",
		21: "SummonerBarrier",
		14: "SummonerDot",
	}
	out := make(map[string]float64)
	for _, sp := range spells {
		if key, ok := idToKey[sp.ID]; ok && sp.Cooldown > 0 {
			out[key] = sp.Cooldown
		}
	}
	return out
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// --- HTTP 接口处理器 ---

func (a *app) handleSpellTimerStatus(w http.ResponseWriter, r *http.Request) {
	mgr := a.ensureSpellTimerManager()
	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, mgr.Status())
}

func (a *app) handleSpellTimerEnabled(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	defer r.Body.Close()
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&req) != nil || d.Decode(&extra) != io.EOF {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	mgr := a.ensureSpellTimerManager()
	resp, statusCode := mgr.SetEnabled(r.Context(), req.Enabled, func(enabled bool) error {
		if a.storage == nil {
			return nil
		}
		return a.storage.setSpellTimerEnabled(enabled)
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *app) handleSpellTimerConfirm(w http.ResponseWriter, r *http.Request) {
	mgr := a.ensureSpellTimerManager()
	resp, statusCode := mgr.Confirm(r.Context())
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(resp)
}
