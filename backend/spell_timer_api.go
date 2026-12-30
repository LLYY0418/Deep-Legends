package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// spellTimerStatusResponse 对应 GET /api/spell-timer/status 和启用/确认/装备价值接口的统一响应。
type spellTimerStatusResponse struct {
	Supported bool   `json:"supported"`
	Enabled   bool   `json:"enabled"`
	Equipment bool   `json:"equipment"`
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
			Equipment: false,
			State:     "unsupported",
			Busy:      false,
		}
	}
	m.mu.Lock()
	enabled := m.enabled
	equipment := m.equipmentEnabled
	busy := m.installBusy
	isForeign := m.connected && m.isForeignClient
	needsConfirmFlag := m.helperNeedsConfirm
	m.mu.Unlock()

	if !enabled {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   false,
			Equipment: equipment,
			State:     "off",
			Busy:      busy,
		}
	}
	if isForeign {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   true,
			Equipment: equipment,
			State:     "ready",
			Busy:      busy,
		}
	}
	taskState := m.deps.QueryTaskState()
	if needsConfirmFlag || taskState != spellInputTaskReady {
		return spellTimerStatusResponse{
			Supported: true,
			Enabled:   true,
			Equipment: equipment,
			State:     "needs-confirm",
			Busy:      busy,
		}
	}
	return spellTimerStatusResponse{
		Supported: true,
		Enabled:   true,
		Equipment: equipment,
		State:     "ready",
		Busy:      busy,
	}
}

// SetEquipment 处理 Tab 装备价值子开关切换：默认关闭、依赖已开启的技能计时、绝不隐式开启计时或触发安装确认；持久化失败时回滚内存状态。
// 使用独立串行锁 settingMu 保护检查/保存/应用，避免与 SetEnabled 交错产生撕裂且不重复持 m.mu。
func (m *spellTimerManager) SetEquipment(enabled bool, persist func(bool) error) (spellTimerStatusResponse, int) {
	if !m.deps.Supported() {
		return spellTimerStatusResponse{
			Supported: false,
			Enabled:   false,
			Equipment: false,
			State:     "unsupported",
			Busy:      false,
		}, http.StatusOK
	}
	m.settingMu.Lock()
	defer m.settingMu.Unlock()

	if enabled && !m.IsEnabled() {
		resp := m.Status()
		resp.Error = "请先开启敌方技能计时"
		return resp, http.StatusConflict
	}
	if persist != nil {
		if err := persist(enabled); err != nil {
			resp := m.Status()
			resp.Error = "设置保存失败"
			return resp, http.StatusInternalServerError
		}
	}
	m.SetEquipmentFlag(enabled)
	return m.Status(), http.StatusOK
}

// SetEnabled 处理开关切换：打开时仅在需要助手且任务非 ready 时弹一次系统确认；关闭保留任务并立刻停会话。
// 两开关的检查/保存/应用均由独立串行锁 settingMu 保护，且不在等待安装确认时持 settingMu，避免与确认流程死锁。
func (m *spellTimerManager) SetEnabled(ctx context.Context, enabled bool, persist func(bool) error) (spellTimerStatusResponse, int) {
	if !m.deps.Supported() {
		return spellTimerStatusResponse{
			Supported: false,
			Enabled:   false,
			Equipment: false,
			State:     "unsupported",
			Busy:      false,
		}, http.StatusOK
	}

	if !enabled {
		m.settingMu.Lock()
		defer m.settingMu.Unlock()

		if persist != nil {
			if err := persist(false); err != nil {
				resp := m.Status()
				resp.Error = "设置保存失败"
				return resp, http.StatusInternalServerError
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
			m.settingMu.Lock()
			defer m.settingMu.Unlock()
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

	m.settingMu.Lock()
	if persist != nil {
		if err := persist(true); err != nil {
			resp := m.Status()
			resp.Error = "设置保存失败"
			m.settingMu.Unlock()
			return resp, http.StatusInternalServerError
		}
	}
	m.SetEnabledFlag(true)
	m.ClearNeedsConfirm()
	m.settingMu.Unlock()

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
		FetchSessionMeta: func(ctx context.Context) *spellTimerSessionMeta {
			client := a.currentSpellTimerClient()
			if client == nil {
				return nil
			}
			return a.buildSpellTimerSessionMeta(ctx, client)
		},
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			return a.loadSpellTimerChampionFace(championKey, championID)
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return a.loadSpellTimerSpellIcon(spellKey)
		},
		LoadSpellBaseCooldowns: func(ctx context.Context) map[string]float64 {
			return a.loadSpellTimerBaseCooldowns(ctx)
		},
		LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
			return a.loadSpellTimerUltimateSpec(ctx, championID)
		},
		LoadUltimateIcon: func(ctx context.Context, spec spellTimerUltimateSpec) (*MayhemPixelView, bool) {
			return a.loadSpellTimerUltimateIcon(ctx, spec)
		},
		LoadHasteCatalog: func(ctx context.Context) *spellTimerHasteCatalog {
			return a.loadSpellTimerHasteCatalog(ctx)
		},
		LookupChampionID: func(championKey string) int64 {
			return a.lookupSpellTimerChampionIDByKey(championKey)
		},
		LookupChampionIDByName: func(championName string) int64 {
			return a.lookupSpellTimerChampionIDByName(championName)
		},
		FetchSpectatorCosmic: func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic {
			return a.fetchSpellTimerSpectatorCosmic(ctx, region, selfPUUID, selfTeamID)
		},
		FetchSpectatorPerks: func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerEnemyPerks {
			return a.fetchSpellTimerSpectatorPerks(ctx, region, selfPUUID, selfTeamID)
		},
		LookupCachedCosmic: func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
			return a.lookupCachedSpellTimerCosmic(playerRefs, championID, primaryStyleID, subStyleID)
		},
		LookupCachedPerks: func(playerRefs []string, championID, primaryStyleID, subStyleID int64) spellTimerEnemyPerks {
			return a.lookupCachedSpellTimerPerks(playerRefs, championID, primaryStyleID, subStyleID)
		},
		RecordDiagnostic: func(event map[string]any) {
			a.recordDiagnostic(event)
		},
	})
	if a.storage != nil {
		settings := a.storage.spellTimerSettings()
		mgr.SetEnabledFlag(settings.Enabled)
		mgr.SetEquipmentFlag(settings.Equipment)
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

func (a *app) currentSpellTimerClient() *LCUClient {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	client := a.lcu
	if client != nil && a.shutdownClient == client {
		client = nil
	}
	a.mu.RUnlock()
	return client
}

// refreshSpellTimerClientContext 在设置打开/确认或已开时查询状态时按需判断一次区服（platformInfo 自带缓存），
// 非对局阶段与关闭开关时不触发任何 LCU 请求。
func (a *app) refreshSpellTimerClientContext() {
	client := a.currentSpellTimerClient()
	if client == nil {
		return
	}
	mgr := a.ensureSpellTimerManager()
	isForeign := !isTencentClient(client)
	mgr.SetClientContext(true, isForeign)
}

func (a *app) notifySpellTimerPhase(client *LCUClient, phase string) {
	a.notifySpellTimerPhaseInternal(client, phase, false, 0)
}

// notifySpellTimerPhaseIfUnchanged 仅在阶段事件代次未变化时通知计时器，防止首次读取的旧阶段覆盖事件推来的新阶段。
func (a *app) notifySpellTimerPhaseIfUnchanged(client *LCUClient, phase string, expectedSeq uint64) {
	a.notifySpellTimerPhaseInternal(client, phase, true, expectedSeq)
}

func (a *app) notifySpellTimerPhaseInternal(client *LCUClient, phase string, onlyIfSeqMatch bool, expectedSeq uint64) {
	mgr := a.ensureSpellTimerManager()
	if client == nil {
		a.gameplayFlow.mu.Lock()
		a.gameplayFlow.spellTimerPhaseSeq++
		a.gameplayFlow.mu.Unlock()
		mgr.SetClientContext(false, false)
		return
	}

	// 旧连接晚到的阶段事件不能推进代次、停掉新连接的会话，也不能把已断开的状态改回已连接。
	a.mu.RLock()
	current := a.lcu == client
	a.mu.RUnlock()
	if !current {
		return
	}

	phase = strings.TrimSpace(phase)
	a.gameplayFlow.mu.Lock()
	if onlyIfSeqMatch && a.gameplayFlow.spellTimerPhaseSeq != expectedSeq {
		a.gameplayFlow.mu.Unlock()
		return
	}
	if !onlyIfSeqMatch {
		a.gameplayFlow.spellTimerPhaseSeq++
	}
	epoch := mgr.NextPhaseEpoch()
	a.gameplayFlow.mu.Unlock()

	// 仅标记已连接，保留已知区服判断；非活动阶段或开关关闭时绝不发任何 LCU 请求。
	mgr.MarkConnected()
	if !isSpellTimerActivePhase(phase) || !mgr.IsEnabled() {
		mgr.HandlePhaseWithEpoch(epoch, phase, nil)
		return
	}

	// 开关已开且处于 InProgress/Reconnect：在后台协程里先判断区服再读 session，每步均核对单调代次。
	go func() {
		defer a.recoverPanic("spell_timer.phase")
		isForeign := !isTencentClient(client)
		if !mgr.SetClientContextWithEpoch(epoch, true, isForeign) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		meta := a.buildSpellTimerSessionMeta(ctx, client)
		mgr.HandlePhaseWithEpoch(epoch, phase, meta)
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
				ChampionID      int64  `json:"championId"`
				PUUID           string `json:"puuid"`
				ObfuscatedPUUID string `json:"obfuscatedPuuid"`
				SummonerID      int64  `json:"summonerId"`
			} `json:"teamOne"`
			TeamTwo []struct {
				ChampionID      int64  `json:"championId"`
				PUUID           string `json:"puuid"`
				ObfuscatedPUUID string `json:"obfuscatedPuuid"`
				SummonerID      int64  `json:"summonerId"`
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

	// 判断己方队伍，收集敌方原始 championId 与 puuid/obfuscatedPuuid（仅用于国服内存缓存查询，绝不进诊断）
	inTeamOne := false
	inTeamTwo := false
	for _, p := range session.GameData.TeamOne {
		if meta.SelfPUUID != "" && (strings.EqualFold(p.PUUID, meta.SelfPUUID) || strings.EqualFold(p.ObfuscatedPUUID, meta.SelfPUUID)) {
			inTeamOne = true
			meta.SelfTeamID = 100
			break
		}
	}
	if !inTeamOne {
		for _, p := range session.GameData.TeamTwo {
			if meta.SelfPUUID != "" && (strings.EqualFold(p.PUUID, meta.SelfPUUID) || strings.EqualFold(p.ObfuscatedPUUID, meta.SelfPUUID)) {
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
			var refs []string
			if ref := strings.TrimSpace(p.PUUID); ref != "" {
				refs = append(refs, ref)
			}
			if obf := strings.TrimSpace(p.ObfuscatedPUUID); obf != "" && obf != strings.TrimSpace(p.PUUID) {
				refs = append(refs, obf)
			}
			// 无论英雄目录是否已热身，始终保留原始 championId 与 playerRefs
			meta.EnemyRosterMeta = append(meta.EnemyRosterMeta, spellTimerEnemyRef{
				ChampionID: p.ChampionID,
				PlayerRefs: refs,
			})
			key := strings.ToLower(a.lookupSpellTimerChampionKeyByID(p.ChampionID))
			if key != "" {
				meta.EnemyChampionIDs[key] = p.ChampionID
				if len(refs) > 0 {
					meta.EnemyPlayerRefs[key] = append(meta.EnemyPlayerRefs[key], refs...)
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

// lookupSpellTimerChampionIDByName 按中文名、称号或英文名查找英雄 ID；英雄目录未加载时回退内置中文名表。
func (a *app) lookupSpellTimerChampionIDByName(championName string) int64 {
	want := strings.TrimSpace(championName)
	if want == "" {
		return 0
	}
	if a != nil && a.champions != nil {
		a.champions.mu.Lock()
		for id, meta := range a.champions.championMeta {
			if strings.EqualFold(strings.TrimSpace(meta.NameZH), want) ||
				strings.EqualFold(strings.TrimSpace(meta.TitleZH), want) ||
				strings.EqualFold(strings.TrimSpace(meta.NameEN), want) {
				a.champions.mu.Unlock()
				return int64(id)
			}
		}
		a.champions.mu.Unlock()
	}
	return lookupBundledChampionIDByName(want)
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

// spellTimerSpellCatalogEntry 为客户端 summoner-spells.json 的精简条目。
type spellTimerSpellCatalogEntry struct {
	ID       int64   `json:"id"`
	Name     string  `json:"name"`
	Cooldown float64 `json:"cooldown"`
	IconPath string  `json:"iconPath"`
}

// spellTimerIDToKey 精确映射召唤师技能 ID 到标准技能键（避免字符串猜测漏掉 14=点燃 SummonerIgnite.png 等）。
var spellTimerIDToKey = map[int64]string{
	1:  "SummonerBoost",
	3:  "SummonerExhaust",
	4:  "SummonerFlash",
	6:  "SummonerHaste",
	7:  "SummonerHeal",
	11: "SummonerSmite",
	12: "SummonerTeleport",
	14: "SummonerDot",
	21: "SummonerBarrier",
}

// resolveSpellTimerSpellIconPath 先按召唤师技能 ID 精确查找 iconPath，仅在 ID 未命中时用字符串兜底。
func resolveSpellTimerSpellIconPath(spells []spellTimerSpellCatalogEntry, spellKey string) (string, bool) {
	key := strings.TrimSpace(spellKey)
	if key == "" {
		return "", false
	}
	for _, sp := range spells {
		if mapped, ok := spellTimerIDToKey[sp.ID]; ok && mapped == key && strings.TrimSpace(sp.IconPath) != "" {
			return strings.TrimSpace(sp.IconPath), true
		}
	}
	// 兜底：字符串匹配（兼容 SummonerDot -> ignite）
	wantLower := strings.ToLower(strings.TrimPrefix(key, "Summoner"))
	for _, sp := range spells {
		iconPath := strings.TrimSpace(sp.IconPath)
		if iconPath == "" {
			continue
		}
		lowerPath := strings.ToLower(iconPath)
		if strings.Contains(lowerPath, strings.ToLower(key)) ||
			(wantLower != "" && strings.Contains(lowerPath, "summoner_"+wantLower)) ||
			(key == "SummonerDot" && strings.Contains(lowerPath, "ignite")) {
			return iconPath, true
		}
	}
	return "", false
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

	var spells []spellTimerSpellCatalogEntry
	if err := a.clientCatalogJSON(ctx, client, "/lol-game-data/assets/v1/summoner-spells.json", &spells); err != nil {
		return nil, false
	}
	iconPath, ok := resolveSpellTimerSpellIconPath(spells, spellKey)
	if !ok {
		return nil, false
	}
	data, err := client.GetBytesContext(ctx, iconPath)
	if err != nil {
		return nil, false
	}
	view, err := decodeSpellTimerIconView(data)
	if err != nil {
		return nil, false
	}
	return view, true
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
	var spells []spellTimerSpellCatalogEntry
	if err := a.clientCatalogJSON(reqCtx, client, "/lol-game-data/assets/v1/summoner-spells.json", &spells); err != nil {
		return nil
	}
	out := make(map[string]float64)
	for _, sp := range spells {
		if key, ok := spellTimerIDToKey[sp.ID]; ok && key != "SummonerSmite" && sp.Cooldown > 0 {
			out[key] = sp.Cooldown
		}
	}
	return out
}

// spellTimerAppUltCache 按 *app 实例隔离地缓存已读取的英雄大招规格（按 championID 索引）。
var spellTimerAppUltCache sync.Map // map[*app]*spellTimerUltSpecCache

type spellTimerUltSpecCache struct {
	mu    sync.RWMutex
	specs map[int64]spellTimerUltimateSpec
}

func spellTimerUltCacheForApp(a *app) *spellTimerUltSpecCache {
	if a == nil {
		return nil
	}
	if v, ok := spellTimerAppUltCache.Load(a); ok {
		return v.(*spellTimerUltSpecCache)
	}
	created := &spellTimerUltSpecCache{specs: make(map[int64]spellTimerUltimateSpec, 16)}
	actual, _ := spellTimerAppUltCache.LoadOrStore(a, created)
	return actual.(*spellTimerUltSpecCache)
}

func normalizeSpellTimerUltCooldowns(src []float64) [3]float64 {
	var out [3]float64
	if len(src) == 0 {
		return out
	}
	for i := 0; i < 3; i++ {
		if i < len(src) {
			out[i] = src[i]
		} else {
			out[i] = src[len(src)-1]
		}
	}
	return out
}

// loadSpellTimerUltimateSpec 优先从客户端 /lol-game-data/assets/v1/champions/{id}.json 读取 R 技能冷却与充能属性并按 championID 内存缓存，
// 失败时回退现有 Data Dragon 技能描述。
func (a *app) loadSpellTimerUltimateSpec(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
	if a == nil || championID <= 0 {
		return spellTimerUltimateSpec{}, false
	}
	cache := spellTimerUltCacheForApp(a)
	if cache != nil {
		cache.mu.RLock()
		if cached, ok := cache.specs[championID]; ok {
			cache.mu.RUnlock()
			return cached, true
		}
		cache.mu.RUnlock()
	}

	// 1. 优先读客户端 /lol-game-data/assets/v1/champions/{id}.json
	client := a.currentSpellTimerClient()
	if client != nil {
		reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var detail struct {
			Spells []struct {
				CooldownCoefficients []float64 `json:"cooldownCoefficients"`
				IconPath             string    `json:"iconPath"`
				ImagePath            string    `json:"imagePath"`
				AbilityIconPath      string    `json:"abilityIconPath"`
				Ammo                 struct {
					MaxAmmo spellTimerAmmoMax `json:"maxAmmo"`
				} `json:"ammo"`
			} `json:"spells"`
		}
		path := fmt.Sprintf("/lol-game-data/assets/v1/champions/%d.json", championID)
		err := client.RequestJSON(reqCtx, "GET", path, nil, &detail)
		cancel()
		if err == nil && len(detail.Spells) >= 4 {
			rSpell := detail.Spells[3]
			iconPath := strings.TrimSpace(rSpell.IconPath)
			if iconPath == "" {
				iconPath = strings.TrimSpace(rSpell.ImagePath)
			}
			if iconPath == "" {
				iconPath = strings.TrimSpace(rSpell.AbilityIconPath)
			}
			spec := spellTimerUltimateSpec{
				ChampionID: championID,
				Cooldowns:  normalizeSpellTimerUltCooldowns(rSpell.CooldownCoefficients),
				MaxAmmo:    int(rSpell.Ammo.MaxAmmo),
				IconPath:   iconPath,
				Source:     "lcu",
			}
			if cache != nil {
				cache.mu.Lock()
				cache.specs[championID] = spec
				cache.mu.Unlock()
			}
			return spec, true
		}
	}

	// 2. 失败回退 Data Dragon
	provider := a.championDataProvider()
	if provider == nil {
		return spellTimerUltimateSpec{}, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	meta, err := provider.championMetadataByID(reqCtx, int(championID))
	if err != nil || strings.TrimSpace(meta.Key) == "" {
		return spellTimerUltimateSpec{}, false
	}
	descriptions, err := provider.loadChampionAbilityDescriptions(withDDragonForegroundRequired(reqCtx), meta.Key)
	if err != nil {
		return spellTimerUltimateSpec{}, false
	}
	rDesc, ok := descriptions["R"]
	if !ok {
		return spellTimerUltimateSpec{}, false
	}
	iconPath := ""
	if p := strings.TrimSpace(rDesc.Path); p != "" {
		iconPath = "ddragon:" + p
	}
	spec := spellTimerUltimateSpec{
		ChampionID: championID,
		Cooldowns:  normalizeSpellTimerUltCooldowns(rDesc.Cooldowns),
		MaxAmmo:    rDesc.MaxAmmo,
		IconPath:   iconPath,
		Source:     "ddragon",
	}
	if cache != nil {
		cache.mu.Lock()
		cache.specs[championID] = spec
		cache.mu.Unlock()
	}
	return spec, true
}

// loadSpellTimerUltimateIcon 读取英雄大招图标，用于 P4 浮层左列显示。
func (a *app) loadSpellTimerUltimateIcon(ctx context.Context, spec spellTimerUltimateSpec) (*MayhemPixelView, bool) {
	if a == nil || strings.TrimSpace(spec.IconPath) == "" {
		return nil, false
	}
	iconPath := strings.TrimSpace(spec.IconPath)
	if strings.HasPrefix(iconPath, "ddragon:") {
		provider := a.championDataProvider()
		if provider == nil {
			return nil, false
		}
		reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		data, err := a.loadChampionRemoteAsset(reqCtx, provider, "ddragon", dataDragonHost, strings.TrimPrefix(iconPath, "ddragon:"))
		if err != nil || len(data) == 0 {
			return nil, false
		}
		view, err := decodeSpellTimerIconView(data)
		if err != nil {
			return nil, false
		}
		return view, true
	}
	client := a.currentSpellTimerClient()
	if client == nil {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, err := client.GetBytesContext(reqCtx, iconPath)
	if err != nil || len(data) == 0 {
		return nil, false
	}
	view, err := decodeSpellTimerIconView(data)
	if err != nil {
		return nil, false
	}
	return view, true
}

// loadSpellTimerHasteCatalog 优先从客户端 items.json / perks.json 动态解析冷却减少数值，失败回退默认目录。
func (a *app) loadSpellTimerHasteCatalog(ctx context.Context) *spellTimerHasteCatalog {
	client := a.currentSpellTimerClient()
	if client == nil {
		return defaultSpellTimerHasteCatalog()
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var items []spellTimerItemCatalogEntry
	_ = a.clientCatalogJSON(reqCtx, client, "/lol-game-data/assets/v1/items.json", &items)
	var perks []gameplayPerk
	_ = a.clientCatalogJSON(reqCtx, client, "/lol-game-data/assets/v1/perks.json", &perks)
	if len(items) == 0 && len(perks) == 0 {
		return defaultSpellTimerHasteCatalog()
	}
	return buildSpellTimerHasteCatalog(items, perks)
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
	if mgr.IsEnabled() {
		a.refreshSpellTimerClientContext()
	}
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
	if req.Enabled {
		a.refreshSpellTimerClientContext()
	}
	resp, statusCode := mgr.SetEnabled(r.Context(), req.Enabled, func(enabled bool) error {
		if a.storage == nil {
			return nil
		}
		return a.storage.setSpellTimerEnabled(enabled)
	})
	// 对局中途打开开关：关着时没查过 session，若当前已在 InProgress/Reconnect 且尚无活动会话，立即补一次阶段通知。
	if req.Enabled && statusCode == http.StatusOK && !resp.Declined && resp.Enabled {
		if phase := mgr.CurrentPhase(); isSpellTimerActivePhase(phase) && !mgr.HasActiveSession() {
			if client := a.currentSpellTimerClient(); client != nil {
				a.notifySpellTimerPhase(client, phase)
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *app) handleSpellTimerConfirm(w http.ResponseWriter, r *http.Request) {
	mgr := a.ensureSpellTimerManager()
	a.refreshSpellTimerClientContext()
	resp, statusCode := mgr.Confirm(r.Context())
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *app) handleSpellTimerEquipment(w http.ResponseWriter, r *http.Request) {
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
	resp, statusCode := mgr.SetEquipment(req.Enabled, func(enabled bool) error {
		if a.storage == nil {
			return nil
		}
		return a.storage.setSpellTimerEquipment(enabled)
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(resp)
}
