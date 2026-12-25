package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// champSelectTimer 表示下发给前端的选人阶段计时器信息（无有效数据时省略）。
type champSelectTimer struct {
	Phase                   string `json:"phase"`
	AdjustedTimeLeftInPhase int64  `json:"adjustedTimeLeftInPhase"`
	InternalNowInEpochMs    int64  `json:"internalNowInEpochMs"`
}

// Deliberately independent from gameplayPlayer: no player name, ref or identity
// may enter this fast channel, including when LCU exposes obfuscated identities.
type champSelectLiteCell struct {
	ChampionName     string `json:"championName,omitempty"`
	CellID           int64  `json:"cellId"`
	Team             int64  `json:"team"`
	ChampionID       int64  `json:"championId"`
	PickIntent       int64  `json:"pickIntent"`
	Locked           bool   `json:"locked"`
	AssignedPosition string `json:"assignedPosition"`
	InferredPosition string `json:"inferredPosition,omitempty"`
	PrimaryPosition  string `json:"primaryPosition,omitempty"`
	Spell1ID         int64  `json:"spell1Id"`
	Spell2ID         int64  `json:"spell2Id"`
}
type champSelectLite struct {
	EventAtMS         int64                 `json:"eventAtMs"`
	SentAtMS          int64                 `json:"sentAtMs"`
	Type              string                `json:"type"`
	GameID            int64                 `json:"gameId"`
	LocalPlayerCellID *int64                `json:"localPlayerCellId"`
	Version           uint64                `json:"version"`
	Cells             []champSelectLiteCell `json:"cells"`
	BenchEnabled      bool                  `json:"benchEnabled"`
	BenchChampionIDs  []int64               `json:"benchChampionIds"`
	SubsetChampionIDs []int64               `json:"subsetChampionIds"`
	MyTeamBans        []int64               `json:"myTeamBans,omitempty"`
	TheirTeamBans     []int64               `json:"theirTeamBans,omitempty"`
	Timer             *champSelectTimer     `json:"timer,omitempty"`
	// subsetResolved 标记本次 lite 是否已完成可选子集探测，防止同步缓存校验时误清已有子集。
	subsetResolved bool
}
type champSelectLiteState struct {
	latestAt         time.Time
	mu               sync.Mutex
	client           *LCUClient
	latest           champSelectLite
	latestSig        string
	subsetClient     *LCUClient
	subsetGameID     int64
	subsetEndpoint   string
	subsetDiscovered bool
	subsetFailCount  int
	subsetRetryAfter time.Time
	samples          map[string][]int64
	counts           map[string]int
	maxima           map[string]int64
}

func champSelectTimerFromLCU(t lcuChampSelectTimer) *champSelectTimer {
	if strings.TrimSpace(t.Phase) == "" && t.AdjustedTimeLeftInPhase == 0 && t.InternalNowInEpochMs == 0 {
		return nil
	}
	return &champSelectTimer{
		Phase:                   t.Phase,
		AdjustedTimeLeftInPhase: t.AdjustedTimeLeftInPhase,
		InternalNowInEpochMs:    t.InternalNowInEpochMs,
	}
}

func nonNilInt64Slice(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

func sameOptionalInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneOptionalInt64Slice(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	return append([]int64(nil), ids...)
}

func champSelectLiteFromSession(session lcuChampSelectSession) champSelectLite {
	return champSelectLiteFromSessionWithLookup(session, nil)
}

// champSelectLiteFromSessionWithLookup 构建选人快速通道快照，同步提取 Ban 位、敌方已完成锁定
// 英雄及 0ms 联合分路推断结果，使 SSE 通道与 /api/gameplay/live 保持完全一致。
func champSelectLiteFromSessionWithLookup(session lcuChampSelectSession, lookupCachedShares func(championID int64) (map[string]float64, bool)) champSelectLite {
	myTeamBans, theirTeamBans := extractChampSelectBans(session)
	value := champSelectLite{
		Type:              "champselect-lite",
		GameID:            session.GameID,
		LocalPlayerCellID: session.LocalPlayerCellID,
		Cells:             []champSelectLiteCell{},
		BenchEnabled:      session.BenchEnabled,
		BenchChampionIDs:  champSelectBenchIDs(session),
		SubsetChampionIDs: []int64{},
		MyTeamBans:        myTeamBans,
		TheirTeamBans:     theirTeamBans,
		Timer:             champSelectTimerFromLCU(session.Timer),
		subsetResolved:    !session.AllowSubsetChampionPicks,
	}
	names := bundledChampionNames()
	for team, players := range map[int64][]lcuChampSelectPlayer{100: session.MyTeam, 200: session.TheirTeam} {
		for _, p := range players {
			if p.CellID == nil {
				continue
			}
			champID := p.ChampionID
			pickIntent := p.ChampionPickIntent
			locked := p.ChampionID > 0
			if team == 200 {
				var uncompletedHover bool
				champID, locked, uncompletedHover = resolveEnemyChampSelectPick(p, session.Actions)
				if uncompletedHover {
					pickIntent = 0
				}
			}
			displayID := champID
			if displayID <= 0 {
				displayID = positiveChampionPickIntent(pickIntent)
			}
			value.Cells = append(value.Cells, champSelectLiteCell{
				ChampionName:     names[displayID],
				CellID:           *p.CellID,
				Team:             team,
				ChampionID:       champID,
				PickIntent:       pickIntent,
				Locked:           locked,
				AssignedPosition: p.AssignedPosition,
				PrimaryPosition:  championPrimaryLane(displayID),
				Spell1ID:         p.Spell1ID,
				Spell2ID:         p.Spell2ID,
			})
		}
	}
	sort.Slice(value.Cells, func(i, j int) bool { return value.Cells[i].CellID < value.Cells[j].CellID })
	if shouldInferChampSelectLiteEnemyLanes(session) {
		inferChampSelectLiteEnemyLanes(value.Cells, lookupCachedShares)
	}
	return value
}

// champSelectTimerSignature 仅纳入阶段名参与去重签名，忽略毫秒级倒计时与 epoch 时间戳，
// 避免真实 LCU 每次读取都刷新毫秒值导致 SSE 去重失效。
type champSelectTimerSignature struct {
	Phase string `json:"phase"`
}

type champSelectSignaturePayload struct {
	Cells             []champSelectLiteCell      `json:"cells"`
	BenchEnabled      bool                       `json:"benchEnabled"`
	BenchChampionIDs  []int64                    `json:"benchChampionIds"`
	SubsetChampionIDs []int64                    `json:"subsetChampionIds"`
	MyTeamBans        []int64                    `json:"myTeamBans,omitempty"`
	TheirTeamBans     []int64                    `json:"theirTeamBans,omitempty"`
	Timer             *champSelectTimerSignature `json:"timer,omitempty"`
}

func (v champSelectLite) signature() string {
	cells := v.Cells
	if cells == nil {
		cells = []champSelectLiteCell{}
	}
	var timerSig *champSelectTimerSignature
	if v.Timer != nil {
		timerSig = &champSelectTimerSignature{Phase: v.Timer.Phase}
	}
	raw, _ := json.Marshal(champSelectSignaturePayload{
		Cells:             cells,
		BenchEnabled:      v.BenchEnabled,
		BenchChampionIDs:  nonNilInt64Slice(v.BenchChampionIDs),
		SubsetChampionIDs: nonNilInt64Slice(v.SubsetChampionIDs),
		MyTeamBans:        v.MyTeamBans,
		TheirTeamBans:     v.TheirTeamBans,
		Timer:             timerSig,
	})
	return string(raw)
}
func champSelectResponseSignature(v gameplayLiveResponse) string {
	lite := champSelectLite{
		Cells:             []champSelectLiteCell{},
		BenchEnabled:      v.BenchEnabled,
		BenchChampionIDs:  nonNilInt64Slice(v.BenchChampionIDs),
		SubsetChampionIDs: nonNilInt64Slice(v.SubsetChampionIDs),
		MyTeamBans:        v.MyTeamBans,
		TheirTeamBans:     v.TheirTeamBans,
		Timer:             v.Timer,
	}
	for _, p := range v.Players {
		if p.CellID != nil {
			lite.Cells = append(lite.Cells, champSelectLiteCell{
				ChampionName:     p.ChampionName,
				CellID:           *p.CellID,
				Team:             p.TeamID,
				ChampionID:       p.ChampionID,
				PickIntent:       p.ChampionPickIntent,
				Locked:           p.ChampionLocked,
				AssignedPosition: p.Position,
				InferredPosition: p.InferredPosition,
				PrimaryPosition:  p.PrimaryPosition,
				Spell1ID:         p.Spell1ID,
				Spell2ID:         p.Spell2ID,
			})
		}
	}
	sort.Slice(lite.Cells, func(i, j int) bool { return lite.Cells[i].CellID < lite.Cells[j].CellID })
	return lite.signature()
}
func mergeChampSelectLite(v gameplayLiveResponse, lite champSelectLite) gameplayLiveResponse {
	return mergeChampSelectLiteWithLookup(v, lite, nil)
}

// mergeChampSelectLiteWithLookup 将选人快速通道的最新锁定、Ban 位与分路信息合并到实时对局响应，
// 并在适用 5v5 峡谷模式时同步刷新敌方联合分路推断。
func mergeChampSelectLiteWithLookup(v gameplayLiveResponse, lite champSelectLite, lookupCachedShares func(championID int64) (map[string]float64, bool)) gameplayLiveResponse {
	if v.Phase != "ChampSelect" || v.GameID != lite.GameID {
		return v
	}
	v.BenchEnabled = lite.BenchEnabled
	v.BenchChampionIDs = append([]int64{}, nonNilInt64Slice(lite.BenchChampionIDs)...)
	if lite.subsetResolved {
		v.SubsetChampionIDs = append([]int64{}, nonNilInt64Slice(lite.SubsetChampionIDs)...)
	} else {
		v.SubsetChampionIDs = append([]int64{}, nonNilInt64Slice(v.SubsetChampionIDs)...)
	}
	v.MyTeamBans = cloneOptionalInt64Slice(lite.MyTeamBans)
	v.TheirTeamBans = cloneOptionalInt64Slice(lite.TheirTeamBans)
	if lite.Timer != nil {
		timerCopy := *lite.Timer
		v.Timer = &timerCopy
	} else {
		v.Timer = nil
	}
	v.Players = append([]gameplayLivePlayer(nil), v.Players...)
	for i, p := range v.Players {
		if p.CellID == nil {
			continue
		}
		for _, cell := range lite.Cells {
			if *p.CellID != cell.CellID {
				continue
			}
			if p.ChampionID != cell.ChampionID || p.ChampionPickIntent != cell.PickIntent {
				p.ChampionName = cell.ChampionName
			}
			p.ChampionID, p.ChampionPickIntent, p.ChampionLocked = cell.ChampionID, positiveChampionPickIntent(cell.PickIntent), cell.Locked
			p.ChampionPickPending = cell.PickIntent < 0
			p.Position = normalizeGameflowPosition(cell.AssignedPosition, "")
			p.InferredPosition = cell.InferredPosition
			p.PrimaryPosition = cell.PrimaryPosition
			p.Spell1ID, p.Spell2ID = cell.Spell1ID, cell.Spell2ID
			if p.IsCurrent {
				old := v.ResolvedChampionID
				v.CurrentChampionID = cell.ChampionID
				v.ResolvedChampionID = cell.ChampionID
				if v.ResolvedChampionID <= 0 {
					v.ResolvedChampionID = positiveChampionPickIntent(cell.PickIntent)
				}
				if old != v.ResolvedChampionID {
					v.ClientRecommendation = nil
					v.ChampionAbilities = nil
				}
			}
			v.Players[i] = p
			break
		}
	}
	if shouldInferEnemyLanes(v.Phase, v.MapID, v.QueueID, v.GameMode) {
		inferEnemyLanePositions(v.Phase, v.Players, lookupCachedShares)
	} else {
		for i := range v.Players {
			v.Players[i].InferredPosition = ""
		}
	}
	return v
}
func (a *app) mergeLatestChampSelect(client *LCUClient, v gameplayLiveResponse) gameplayLiveResponse {
	s := &a.champLite
	s.mu.Lock()
	lite, valid := s.latest, s.client == client && s.latestAt.After(v.champSelectObservedAt)
	s.mu.Unlock()
	if valid {
		return mergeChampSelectLiteWithLookup(v, lite, a.cachedChampionLaneSharesLookup())
	}
	return v
}

// invalidateChampSelectLite 作废内存中缓存的最新选人 lite 快照（保留延迟采样），避免跨局回退读到上一局数据。
func (a *app) invalidateChampSelectLite() {
	if a == nil {
		return
	}
	s := &a.champLite
	s.mu.Lock()
	s.client = nil
	s.latest = champSelectLite{}
	s.latestSig = ""
	s.latestAt = time.Time{}
	s.mu.Unlock()
}

// invalidateChampSelectLiteIfGame 仅当内存中的选人 lite 属于指定旧对局时作废，避免误清已到达的新局数据。
func (a *app) invalidateChampSelectLiteIfGame(gameID int64) {
	if a == nil || gameID <= 0 {
		return
	}
	s := &a.champLite
	s.mu.Lock()
	if s.latest.Version > 0 && s.latest.GameID == gameID {
		s.client = nil
		s.latest = champSelectLite{}
		s.latestSig = ""
		s.latestAt = time.Time{}
	}
	s.mu.Unlock()
}

// Leading delivery, a fixed (never reset) 150ms window, and one trailing
// delivery. One consumer owns reads, so slow LCU responses cannot reorder cells.
func (a *app) runChampSelectLitePump(ctx context.Context, client *LCUClient, events <-chan time.Time) {
	var tick <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var pending time.Time
	send := func(at time.Time) {
		a.publishChampSelectLite(ctx, client, at)
		a.broadcastEvent("champselect:changed")
		if timer == nil {
			timer = time.NewTimer(champSelectEventDebounce)
		} else {
			timer.Reset(champSelectEventDebounce)
		}
		tick = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case at := <-events:
			if tick == nil {
				send(at)
			} else if pending.IsZero() {
				pending = at
			}
		case <-tick:
			tick = nil
			if !pending.IsZero() {
				at := pending
				pending = time.Time{}
				send(at)
			}
		}
	}
}
func (a *app) publishChampSelectLite(ctx context.Context, client *LCUClient, arrived time.Time) bool {
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var session lcuChampSelectSession
	if client.RequestJSON(readCtx, http.MethodGet, champSelectAPI+"/session", nil, &session) != nil || ctx.Err() != nil {
		return false
	}
	lite := champSelectLiteFromSessionWithLookup(session, a.cachedChampionLaneSharesLookup())
	if session.AllowSubsetChampionPicks {
		if ids, resolved := a.readChampSelectSubsetIDsWithStatus(readCtx, client, session); resolved {
			lite.SubsetChampionIDs = ids
			lite.subsetResolved = true
		}
	}
	s := &a.champLite
	s.mu.Lock()
	// 子集探测或读取临时失败时沿用同局已推送的子集列表，避免覆盖先前有效数据或误判签名变化。
	if !lite.subsetResolved && s.client == client && s.latest.Version > 0 && s.latest.GameID == lite.GameID {
		lite.SubsetChampionIDs = append([]int64{}, nonNilInt64Slice(s.latest.SubsetChampionIDs)...)
	}
	sig := lite.signature()
	// 变更检测纳入 cells/benchEnabled/benchChampionIds/subsetChampionIds 与 timer(有无及 phase)，
	// 忽略 timer 毫秒倒计时变化；任一有效字段变化即推送新版本，完全无变化时跳过冗余 SSE。
	if s.client == client && s.latest.Version > 0 && s.latest.GameID == lite.GameID && sameOptionalInt64(s.latest.LocalPlayerCellID, lite.LocalPlayerCellID) && s.latestSig == sig {
		s.mu.Unlock()
		return false
	}
	lite.Version = s.latest.Version + 1
	lite.EventAtMS = arrived.UnixMilli()
	lite.SentAtMS = time.Now().UnixMilli()
	s.client, s.latest, s.latestSig, s.latestAt = client, lite, sig, time.Now()
	s.mu.Unlock()
	raw, _ := json.Marshal(lite)
	a.broadcastEvent(string(raw))
	a.noteChampSelectLatency("event_to_sse", time.Since(arrived).Milliseconds())
	a.prewarmArenaSession(ctx, client, session)
	a.prefetchSpecialistForChampSelect(session)
	return true
}
func (a *app) noteChampSelectLatency(stage string, ms int64) {
	s := &a.champLite
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samples == nil {
		s.samples = map[string][]int64{}
		s.counts = map[string]int{}
		s.maxima = map[string]int64{}
	}
	s.counts[stage]++
	s.maxima[stage] = max(s.maxima[stage], ms)
	if len(s.samples[stage]) < 2048 {
		s.samples[stage] = append(s.samples[stage], ms)
	}
}
func (a *app) flushChampSelectLatency() {
	s := &a.champLite
	s.mu.Lock()
	samples, counts, maxima := s.samples, s.counts, s.maxima
	s.samples, s.counts, s.maxima = nil, nil, nil
	s.mu.Unlock()
	if len(samples) == 0 {
		return
	}
	stages := map[string]any{}
	for stage, values := range samples {
		sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
		stages[stage] = map[string]any{"count": counts[stage], "sample_count": len(values), "p50_ms": values[len(values)/2], "max_ms": maxima[stage]}
	}
	a.recordDiagnostic(map[string]any{"event": "champselect_latency", "stages": stages})
}
func (a *app) handleChampSelectLatency(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Stage      string `json:"stage"`
		DurationMS int64  `json:"durationMs"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256)
	defer r.Body.Close()
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || req.DurationMS < 0 || req.DurationMS > 120000 {
		http.Error(w, "invalid latency", 400)
		return
	}
	switch req.Stage {
	case "card_render", "recommendation_loading", "client_ready", "pros_ready", "specialists_ready", "build_ready":
	default:
		http.Error(w, "invalid stage", 400)
		return
	}
	a.noteChampSelectLatency(req.Stage, req.DurationMS)
	w.WriteHeader(http.StatusNoContent)
}
func (a *app) handleClientRecommendation(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("championId"), 10, 64)
	mapID, _ := strconv.ParseInt(r.URL.Query().Get("mapId"), 10, 64)
	a.mu.RLock()
	client := a.lcu
	connected := a.clientSessionConnectedLocked()
	a.mu.RUnlock()
	if !connected || client == nil {
		http.Error(w, "客户端尚未连接", 409)
		return
	}
	if id <= 0 || id > 10000 {
		http.Error(w, "invalid champion", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	value, err := loadClientRecommendationContext(ctx, client, id, r.URL.Query().Get("position"), mapID)
	if err != nil {
		http.Error(w, fmt.Sprint("客户端推荐暂不可用"), http.StatusBadGateway)
		return
	}
	respondJSON(w, map[string]any{"championId": id, "clientRecommendation": value})
}
