package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	specialistRuneCacheTTL     = 6 * time.Hour
	specialistRunePlayerLimit  = 3
	specialistRuneMatchIDCount = 30
	specialistRuneMatchScanMax = 10
	specialistRunePerPlayerMax = 3
	// Account, filtered match list, and up to ten details for each of three players.
	specialistRuneRequestBudget    = specialistRunePlayerLimit * (2 + specialistRuneMatchScanMax)
	specialistRuneRequestTimeout   = 25 * time.Second
	specialistRunePartialCacheTTL  = 30 * time.Minute
	specialistRuneEmptyCacheTTL    = 30 * time.Minute
	specialistRuneNegativeCacheTTL = 15 * time.Second
	specialistRuneMissingRankTTL   = 30 * time.Second
	specialistAccountCacheTTL      = 7 * 24 * time.Hour
	specialistAccountTimeout       = 5 * time.Second
	specialistMatchIDsTimeout      = 5 * time.Second
	specialistMatchDetailTimeout   = 4 * time.Second
	specialistTimelineTimeout      = 6 * time.Second
	specialistOpponentRankTimeout  = 5 * time.Second
	specialistRiotQueueTimeout     = 3 * time.Second
	specialistSlotQueueTimeout     = 3 * time.Second
	specialistMatchConcurrency     = 3
	specialistRecentSummaryTTL     = 30 * time.Minute
	specialistMatchFailureLimit    = 3
	// 对手段位补全软时限：超时后不阻塞正式行返回，剩余段位在后台异步回填缓存。
	specialistOpponentRankSoftWait = 400 * time.Millisecond
	// 连续检查超过该场次仍无目标英雄与分路样本时提前止损。
	specialistNoSampleProbe = 6

	// 额度管理阈值（120 秒窗口）
	specialistVisibleSkillReserve = 10
	specialistBgPrefetchStartMax  = 60
	specialistBgPrefetchStopAt    = 70
)

type specialistOutcome string

const (
	specialistOutcomeSuccess          specialistOutcome = ""
	specialistOutcomeNoPositionSample specialistOutcome = "no-position-sample"
	specialistOutcomeTimeout          specialistOutcome = "upstream-timeout"
	specialistOutcomeRateLimited      specialistOutcome = "rate-limited"
	specialistOutcomeThrottled        specialistOutcome = "rate-limited"
	specialistOutcomeError            specialistOutcome = "upstream-error"
)

const (
	specialistPlayerStateIdle     = "idle"
	specialistPlayerStateScanning = "scanning"
	specialistPlayerStateWaiting  = "waiting"
	specialistPlayerStateReady    = "ready"
	specialistPlayerStateEmpty    = "empty"
	specialistPlayerStateFailed   = "failed"
)

type specialistPlayerView struct {
	Index         int    `json:"index"`
	PlayerName    string `json:"playerName"`
	TagLine       string `json:"tagLine"`
	Region        string `json:"region"`
	Tier          string `json:"tier"`
	Division      string `json:"division"`
	LeaguePoints  string `json:"leaguePoints"`
	ChampionGames int    `json:"championGames"`
	State         string `json:"state"`
}

type specialistRunesRequestOptions struct {
	PlayerIndex int
	Progressive bool
	Complete    bool
	Retry       bool
}

type specialistRunesResult struct {
	Players      []specialistPlayerView
	Runes        []gameplayRecommendationRune
	Outcome      specialistOutcome
	Pending      bool
	WaitSeconds  int
	RanksPending bool
}

type specialistRuneCacheEntry struct {
	expiresAt    time.Time
	position     string
	runes        []gameplayRecommendationRune
	outcome      specialistOutcome
	ranksPending bool
}

type specialistRuneFlight struct {
	done         chan struct{}
	first        chan struct{}
	partialMu    sync.Mutex
	partial      []gameplayRecommendationRune
	position     string
	runes        []gameplayRecommendationRune
	outcome      specialistOutcome
	ranksPending bool
	waiters      int
}

func (f *specialistRuneFlight) snapshotPartial() []gameplayRecommendationRune {
	if f == nil {
		return nil
	}
	f.partialMu.Lock()
	defer f.partialMu.Unlock()
	return cloneSpecialistRunes(f.partial)
}

type specialistPlayerFlight struct {
	done             chan struct{}
	isRetry          bool
	background       atomic.Bool
	keepAlive        bool
	waiters          int
	abandoned        bool
	restartRequested bool
	continuedTo      *specialistPlayerFlight
	cancel           context.CancelFunc
}

// specialistPlayerScanResume 保存单名选手因额度暂停时的续扫位置，下一轮从此处继续，不重复请求已扫对局。
type specialistPlayerScanResume struct {
	account            riotAccount
	accountLoaded      bool
	summaryHit         bool
	matchIDsLoaded     bool
	matchIDs           []string
	nextMatchIdx       int
	probedWithoutMatch int
	freshSummaries     []specialistMatchSummary
}

type specialistPlayerSlot struct {
	meta         championTopPlayer
	state        string
	runes        []gameplayRecommendationRune
	outcome      specialistOutcome
	expiresAt    time.Time
	waitUntil    time.Time
	flight       *specialistPlayerFlight
	ranksPending bool
	rankRetryOn  bool
	resume       *specialistPlayerScanResume
}

type specialistTargetState struct {
	mu           sync.Mutex
	key          string
	championID   int64
	championSlug string
	championName string
	position     string

	boardLoaded  bool
	boardExpires time.Time
	boardLookup  specialistLeaderboardLookup
	players      []*specialistPlayerSlot

	// 目标级取消上下文：切到另一个英雄/位置时取消未开始的请求和后台预取。
	activeCtx    context.Context
	activeCancel context.CancelFunc
	bgRunning    bool
	retired      bool // 更换 Riot Key 后作废：不再续扫、不再预取
	resumeTimer  *time.Timer
	resumeAt     time.Time

	// 诊断汇总（specialist_quota_summary）
	counter        *specialistQuotaCounter
	startedAt      time.Time
	firstSkillAt   time.Time
	quotaWaitStart time.Time
	quotaWaitTotal time.Duration
}

type specialistMatchSummary struct {
	matchID     string
	championID  int64
	position    string
	gameCreated int64
}

type specialistRecentSummaryCacheEntry struct {
	expiresAt time.Time
	summaries []specialistMatchSummary
}

type specialistFailureTracker struct {
	mu        sync.Mutex
	timedOut  bool
	throttled bool
	failed    bool
	resetAt   time.Time
}

type specialistRequestBudget struct {
	remaining int
}

type specialistOpponentRankBatch struct {
	ctx        context.Context
	lookup     func(context.Context, string) rankScoreEntry
	perTimeout time.Duration
	semaphore  chan struct{}
	mu         sync.Mutex
	requested  map[string]struct{}
	entries    map[string]rankScoreEntry
	failed     map[string]struct{}
	wait       sync.WaitGroup
}

func (b *specialistRequestBudget) take() bool {
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

// Keep cache and single-flight entries independent per champion and lane.
// A delimited string avoids collisions between champion IDs and lane ordinals.
func specialistRuneKey(championID int64, position string) string {
	return fmt.Sprintf("%d|%s", championID, canonicalSpecialistPosition(position))
}

func canonicalSpecialistPosition(position string) string {
	switch strings.ToLower(strings.TrimSpace(position)) {
	case "middle":
		return "mid"
	case "bottom":
		return "adc"
	case "utility":
		return "support"
	default:
		return strings.ToLower(strings.TrimSpace(position))
	}
}

func specialistPlayerViewFromSlot(index int, slot *specialistPlayerSlot) specialistPlayerView {
	tier, division := specialistTier(slot.meta.Tier)
	state := slot.state
	if state == "" {
		state = specialistPlayerStateIdle
	}
	return specialistPlayerView{
		Index:         index,
		PlayerName:    strings.TrimSpace(slot.meta.Name),
		TagLine:       strings.TrimSpace(slot.meta.Tagline),
		Region:        riotRegionKR,
		Tier:          tier,
		Division:      division,
		LeaguePoints:  strings.TrimSpace(slot.meta.LP),
		ChampionGames: specialistGames(slot.meta.Games),
		State:         state,
	}
}

func (t *specialistTargetState) snapshotAllRunes() []gameplayRecommendationRune {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var all []gameplayRecommendationRune
	for _, slot := range t.players {
		if len(slot.runes) > 0 {
			all = append(all, cloneSpecialistRunes(slot.runes)...)
		}
	}
	return all
}

func (t *specialistTargetState) snapshotLocked(playerIndex int, now time.Time) specialistRunesResult {
	players := make([]specialistPlayerView, 0, len(t.players))
	runes := make([]gameplayRecommendationRune, 0, len(t.players)*specialistRunePerPlayerMax)
	anyRanksPending := false
	for idx, slot := range t.players {
		players = append(players, specialistPlayerViewFromSlot(idx, slot))
		if len(slot.runes) > 0 {
			rows := cloneSpecialistRunes(slot.runes)
			for i := range rows {
				rows[i].PlayerIndex = idx
			}
			runes = append(runes, rows...)
		}
		if slot.ranksPending {
			anyRanksPending = true
		}
	}
	res := specialistRunesResult{
		Players:      players,
		Runes:        runes,
		RanksPending: anyRanksPending,
	}
	if len(t.players) == 0 {
		res.Outcome = specialistOutcomeNoPositionSample
		return res
	}
	if playerIndex < 0 || playerIndex >= len(t.players) {
		res.Outcome = specialistOutcomeNoPositionSample
		return res
	}
	slot := t.players[playerIndex]
	switch slot.state {
	case specialistPlayerStateScanning:
		res.Pending = true
	case specialistPlayerStateWaiting:
		res.Pending = true
		if now.Before(slot.waitUntil) {
			res.WaitSeconds = max(1, int(math.Ceil(slot.waitUntil.Sub(now).Seconds())))
		} else {
			res.WaitSeconds = 1
		}
		res.Outcome = specialistOutcomeRateLimited
	case specialistPlayerStateReady:
		res.Pending = false
		res.Outcome = specialistOutcomeSuccess
	case specialistPlayerStateEmpty:
		res.Pending = false
		res.Outcome = specialistOutcomeNoPositionSample
	case specialistPlayerStateFailed:
		res.Pending = false
		res.Outcome = slot.outcome
		if res.Outcome == "" {
			res.Outcome = specialistOutcomeError
		}
	default:
		res.Pending = slot.flight != nil
	}
	return res
}

func (t *specialistTargetState) cancelPendingLocked() {
	if t.activeCancel != nil {
		t.activeCancel()
		t.activeCancel = nil
	}
	if t.resumeTimer != nil {
		t.resumeTimer.Stop()
		t.resumeTimer = nil
		t.resumeAt = time.Time{}
	}
	t.bgRunning = false
	for _, slot := range t.players {
		if slot.flight != nil && slot.flight.cancel != nil {
			slot.flight.cancel()
		}
	}
}

func (t *specialistTargetState) ensureActiveContextLocked() context.Context {
	if t.activeCtx == nil || t.activeCtx.Err() != nil {
		t.activeCtx, t.activeCancel = context.WithCancel(context.Background())
	}
	return t.activeCtx
}

func (p *riotProvider) activateSpecialistTarget(key string) {
	if p == nil {
		return
	}
	var prevKey string
	p.specialistActiveMu.Lock()
	if p.specialistActiveKey != "" && p.specialistActiveKey != key {
		prevKey = p.specialistActiveKey
	}
	p.specialistActiveKey = key
	p.specialistActiveMu.Unlock()
	if prevKey == "" {
		return
	}
	p.specialistMu.Lock()
	prevTarget := p.specialistTargets[prevKey]
	p.specialistMu.Unlock()
	if prevTarget != nil {
		prevTarget.mu.Lock()
		prevTarget.cancelPendingLocked()
		prevTarget.mu.Unlock()
	}
}

func (p *riotProvider) isSpecialistTargetActive(key string) bool {
	if p == nil || p.specialistClosed.Load() {
		return false
	}
	p.specialistActiveMu.Lock()
	defer p.specialistActiveMu.Unlock()
	return p.specialistActiveKey == "" || p.specialistActiveKey == key
}

// closeSpecialistState 统一停止所有绝活哥自动续扫定时器、后台预取与在途扫描，供程序退出时调用。
func (p *riotProvider) closeSpecialistState() {
	if p == nil {
		return
	}
	p.specialistClosed.Store(true)
	p.specialistActiveMu.Lock()
	p.specialistActiveKey = ""
	p.specialistActiveMu.Unlock()

	p.specialistMu.Lock()
	targets := make([]*specialistTargetState, 0, len(p.specialistTargets))
	for _, target := range p.specialistTargets {
		if target != nil {
			targets = append(targets, target)
		}
	}
	p.specialistMu.Unlock()

	for _, target := range targets {
		target.mu.Lock()
		target.cancelPendingLocked()
		target.mu.Unlock()
	}
}

func (p *riotProvider) getOrCreateSpecialistTarget(key string, championID int64, championSlug, championName, position string) *specialistTargetState {
	p.specialistMu.Lock()
	defer p.specialistMu.Unlock()
	if p.specialistTargets == nil {
		p.specialistTargets = make(map[string]*specialistTargetState)
	}
	if len(p.specialistTargets) >= 256 {
		for k, target := range p.specialistTargets {
			if k != key && len(p.specialistTargets) >= 256 {
				target.mu.Lock()
				busy := target.bgRunning
				for _, slot := range target.players {
					if slot.flight != nil {
						busy = true
						break
					}
				}
				target.mu.Unlock()
				if !busy {
					delete(p.specialistTargets, k)
				}
			}
		}
	}
	target := p.specialistTargets[key]
	if target == nil {
		target = &specialistTargetState{
			key:          key,
			championID:   championID,
			championSlug: championSlug,
			championName: championName,
			position:     position,
			counter:      &specialistQuotaCounter{},
			startedAt:    p.nowTime(),
		}
		p.specialistTargets[key] = target
	} else {
		target.mu.Lock()
		if championSlug != "" {
			target.championSlug = championSlug
		}
		if championName != "" {
			target.championName = championName
		}
		target.mu.Unlock()
	}
	return target
}

func (a *app) handleGameplaySpecialistRunes(w http.ResponseWriter, r *http.Request) {
	championID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("championId")), 10, 64)
	if err != nil || championID <= 0 || championID > 10000 {
		http.Error(w, "推荐英雄无效", http.StatusBadRequest)
		return
	}
	query := r.URL.Query()
	position, err := normalizeOPGGPosition(query.Get("position"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	playerIndex := 0
	if rawPlayer := strings.TrimSpace(query.Get("player")); rawPlayer != "" {
		parsed, parseErr := strconv.Atoi(rawPlayer)
		if parseErr != nil || parsed < 0 || parsed >= 10 {
			http.Error(w, "推荐选手序号无效", http.StatusBadRequest)
			return
		}
		playerIndex = parsed
	}
	retry := query.Get("retry") == "1"
	provider := a.championDataProvider()
	started := time.Now()
	progressive := query.Get("progressive") == "1"
	complete := query.Get("complete") == "1"
	autoPosition := progressive && query.Get("resolvePosition") == "1"
	recordHandler := func(outcome, reason string) {
		if provider.diag != nil {
			provider.diag(map[string]any{"event": "specialist_runes_handler", "champion_id": championID, "position": canonicalSpecialistPosition(position), "outcome": outcome, "reason": reason,
				"duration_ms": time.Since(started).Milliseconds(), "progressive": progressive, "resolve_position": autoPosition, "player": playerIndex, "retry": retry})
		}
	}
	if !riotKeyConfigured() || a.riot == nil {
		recordHandler("skipped", "riot-key-missing")
		respondJSON(w, map[string]any{"reason": "riot-key-missing", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0})
		return
	}
	if riotActiveKeyInvalid() {
		recordHandler("skipped", "riot-key-invalid")
		respondJSON(w, map[string]any{"reason": "riot-key-invalid", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0})
		return
	}
	if riotKeySource() == "relay" {
		if _, err := a.riot.relayOrigin(r.Context()); err != nil {
			recordHandler("skipped", "riot-relay-unavailable")
			respondJSON(w, map[string]any{"reason": "riot-relay-unavailable", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0})
			return
		}
	}
	recordHandler("accepted", "")
	ctx, cancel := context.WithTimeout(r.Context(), specialistRuneRequestTimeout)
	defer cancel()
	metadata, err := provider.championMetadataByID(ctx, int(championID))
	if err != nil {
		recordHandler("failed", "champion-metadata")
		http.Error(w, "暂时无法识别当前英雄", http.StatusNotFound)
		return
	}
	if autoPosition {
		tier, tierErr := gameplayRecommendationTier(opggModeSpecs["ranked"], query.Get("tier"))
		if tierErr != nil {
			http.Error(w, "推荐段位无效", http.StatusBadRequest)
			return
		}
		if position == "" && !strings.EqualFold(strings.TrimSpace(query.Get("gameMode")), "PRACTICETOOL") && query.Get("smite") == "1" {
			position = "jungle"
		}
		warmLeaderboard := func(candidate string) {
			if candidate != "" {
				a.riot.prefetchSpecialistLeaderboard(metadata.Slug, candidate, "handler-position")
			}
		}
		var onOfficialPositions func([]championPositionOption)
		if position != "" {
			warmLeaderboard(position)
		} else {
			onOfficialPositions = func(rows []championPositionOption) {
				candidate, _, err := resolveGameplayRecommendationPosition("", rows)
				if err == nil {
					warmLeaderboard(candidate)
				}
			}
		}
		livePosCtx := context.WithValue(ctx, liveRecommendationLoadKey{}, true)
		positions, positionErr := provider.loadRecommendationPositions(livePosCtx, int(championID), position, tier, onOfficialPositions)
		if positionErr != nil {
			recordHandler("failed", "position-source-unavailable")
			respondJSON(w, map[string]any{"reason": "position-source-unavailable", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0})
			return
		}
		position, _, err = resolveGameplayRecommendationPosition(position, positions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	res := a.riot.requestSpecialistRunesWithOptions(ctx, championID, metadata.Slug, metadata.NameZH, position, specialistRunesRequestOptions{
		PlayerIndex: playerIndex,
		Progressive: progressive,
		Complete:    complete,
		Retry:       retry,
	})
	a.riot.attachReadySpecialistStarters(res.Runes)
	if res.Runes == nil {
		res.Runes = []gameplayRecommendationRune{}
	}
	if res.Players == nil {
		res.Players = []specialistPlayerView{}
	}
	if progressive {
		reason := ""
		if !res.Pending && res.WaitSeconds == 0 && len(res.Runes) == 0 {
			reason = string(res.Outcome)
			if riotActiveKeyInvalid() {
				reason = "riot-key-invalid"
			}
			if riotKeySource() == "relay" && riotRelays.unavailable() {
				reason = "riot-relay-unavailable"
			}
			if reason == "" {
				reason = string(specialistOutcomeNoPositionSample)
			}
		} else if !res.Pending && res.WaitSeconds == 0 && res.Outcome != specialistOutcomeSuccess {
			// 当前选中选手无数据（但别的选手有行），若为失败态则带出 reason。
			if playerIndex >= 0 && playerIndex < len(res.Players) && (res.Players[playerIndex].State == specialistPlayerStateFailed || res.Players[playerIndex].State == specialistPlayerStateEmpty) {
				reason = string(res.Outcome)
			}
		}
		if res.WaitSeconds > 0 {
			// 等待额度恢复期间保持骨架，不显示错误。
			reason = ""
		}
		outcomeLabel := "ready"
		if res.Pending || res.WaitSeconds > 0 {
			outcomeLabel = "pending"
		} else if len(res.Runes) == 0 {
			outcomeLabel = "empty"
		}
		recordHandler(outcomeLabel, reason)
		payload := map[string]any{
			"players":     res.Players,
			"runes":       res.Runes,
			"position":    position,
			"pending":     res.Pending,
			"waitSeconds": res.WaitSeconds,
			"reason":      reason,
		}
		if res.RanksPending {
			payload["ranksPending"] = true
		}
		respondJSON(w, payload)
		return
	}
	if len(res.Runes) == 0 {
		reason := string(res.Outcome)
		if riotActiveKeyInvalid() {
			reason = "riot-key-invalid"
		}
		if riotKeySource() == "relay" && riotRelays.unavailable() {
			reason = "riot-relay-unavailable"
		}
		if reason == "" {
			reason = string(specialistOutcomeNoPositionSample)
		}
		recordHandler("empty", reason)
		respondJSON(w, map[string]any{"reason": reason, "runes": res.Runes, "position": position, "players": res.Players, "waitSeconds": res.WaitSeconds})
		return
	}
	respondJSON(w, res.Runes)
}

func (p *riotProvider) specialistRunes(ctx context.Context, championID int64, championSlug, championName string, positions ...string) ([]gameplayRecommendationRune, specialistOutcome) {
	position := ""
	if len(positions) > 0 {
		position = positions[0]
	}
	runes, outcome, _, _ := p.requestSpecialistRunes(ctx, championID, championSlug, championName, position, false)
	return runes, outcome
}

func (p *riotProvider) requestSpecialistRunes(ctx context.Context, championID int64, championSlug, championName, position string, progressive bool) ([]gameplayRecommendationRune, specialistOutcome, bool, bool) {
	res := p.requestSpecialistRunesWithOptions(ctx, championID, championSlug, championName, position, specialistRunesRequestOptions{
		PlayerIndex: 0,
		Progressive: progressive,
		Complete:    !progressive,
	})
	return res.Runes, res.Outcome, res.Pending, res.RanksPending
}

func (p *riotProvider) requestSpecialistRunesWithOptions(ctx context.Context, championID int64, championSlug, championName, position string, opts specialistRunesRequestOptions) specialistRunesResult {
	if p == nil || p.champions == nil || p.specialistClosed.Load() || !riotKeyConfigured() || championID <= 0 || strings.TrimSpace(championSlug) == "" {
		return specialistRunesResult{
			Players: []specialistPlayerView{},
			Runes:   []gameplayRecommendationRune{},
			Outcome: specialistOutcomeError,
		}
	}
	now := p.nowTime()
	position = canonicalSpecialistPosition(position)
	key := specialistRuneKey(championID, position)

	// 前台收到新目标时，取消上一个目标尚未开始的请求和后台预取。
	p.activateSpecialistTarget(key)

	// 兼容旧测试直接预置 p.specialistCache[key] 的场景（非重试且无 target 时直接返回）。
	if !opts.Retry {
		p.specialistMu.Lock()
		pruneTTLCache(p.specialistCache, now, 256, func(v specialistRuneCacheEntry) time.Time { return v.expiresAt })
		_, hasTarget := p.specialistTargets[key]
		if !hasTarget {
			if cached, ok := p.specialistCache[key]; ok && cached.position == position && now.Before(cached.expiresAt) {
				result := cloneSpecialistRunes(cached.runes)
				ranksPending := cached.ranksPending
				outcome := cached.outcome
				p.specialistMu.Unlock()
				p.attachReadySpecialistStarters(result)
				return specialistRunesResult{
					Players:      []specialistPlayerView{},
					Runes:        result,
					Outcome:      outcome,
					Pending:      false,
					RanksPending: ranksPending,
				}
			}
		}
		p.specialistMu.Unlock()
	}

	if !opts.Progressive && ctx.Err() != nil {
		p.specialistMu.Lock()
		p.specialistCache[key] = specialistRuneCacheEntry{
			expiresAt: now.Add(specialistRuneNegativeCacheTTL),
			position:  position,
			outcome:   specialistOutcomeTimeout,
		}
		p.specialistMu.Unlock()
		return specialistRunesResult{
			Players: []specialistPlayerView{},
			Runes:   []gameplayRecommendationRune{},
			Outcome: specialistOutcomeTimeout,
		}
	}

	target := p.getOrCreateSpecialistTarget(key, championID, championSlug, championName, position)

	// 第一步：确保榜单已加载（名单一到即可展示所有选手页签）。
	if err := p.ensureSpecialistLeaderboard(ctx, target, opts.Retry); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeTimeout,
			}
		}
	}

	// 最多 4 轮有限循环：处理 abandoned flight 等待结束重判，以及后台提升衔接新一轮前台扫描。
	for attempt := 0; attempt < 4; attempt++ {
		if p.specialistClosed.Load() {
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeError,
			}
		}
		target.mu.Lock()
		if len(target.players) == 0 {
			res := target.snapshotLocked(opts.PlayerIndex, p.nowTime())
			target.mu.Unlock()
			return res
		}
		playerIndex := opts.PlayerIndex
		if playerIndex < 0 {
			playerIndex = 0
		}
		if playerIndex >= len(target.players) {
			res := target.snapshotLocked(playerIndex, p.nowTime())
			target.mu.Unlock()
			p.attachReadySpecialistStarters(res.Runes)
			return res
		}

		slot := target.players[playerIndex]
		now = p.nowTime()
		var waitFlight *specialistPlayerFlight

		if slot.flight != nil && slot.flight.abandoned {
			// 旧 flight 已被上一个等待者取消，不得并入。
			if opts.Progressive && !opts.Complete {
				// progressive 不阻塞等待，登记收尾后立即开一轮前台扫描并返回快照。
				slot.flight.restartRequested = true
				slot.state = specialistPlayerStateScanning
				res := target.snapshotLocked(playerIndex, p.nowTime())
				target.mu.Unlock()
				p.attachReadySpecialistStarters(res.Runes)
				return res
			}
			abandonedDone := slot.flight.done
			target.mu.Unlock()
			select {
			case <-abandonedDone:
				continue
			case <-ctx.Done():
				target.mu.Lock()
				res := target.snapshotLocked(playerIndex, p.nowTime())
				target.mu.Unlock()
				p.attachReadySpecialistStarters(res.Runes)
				if len(res.Runes) == 0 && !opts.Progressive {
					res.Pending = false
					if res.Outcome == "" {
						res.Outcome = specialistOutcomeTimeout
					}
				}
				return res
			}
		}

		if slot.flight != nil {
			// 同一目标同一选手进行中的扫描/重试合并成一次；若原为后台预取，原子提升为前台策略。
			slot.flight.background.Store(false)
			if opts.Progressive && !opts.Complete {
				slot.flight.keepAlive = true
			}
			waitFlight = slot.flight
		} else {
			needScan := false
			clearResume := false
			switch slot.state {
			case specialistPlayerStateReady:
				if now.After(slot.expiresAt) {
					needScan = true
					clearResume = true
				} else if opts.Retry && (len(slot.runes) == 0 || slot.ranksPending) {
					needScan = true
					clearResume = true
				} else if slot.ranksPending {
					p.triggerMissingRanksRetryLocked(target, playerIndex, slot)
				}
			case specialistPlayerStateEmpty, specialistPlayerStateFailed:
				if opts.Retry || now.After(slot.expiresAt) {
					needScan = true
					clearResume = true
				}
			case specialistPlayerStateWaiting:
				if opts.Retry || !now.Before(slot.waitUntil) {
					needScan = true
				} else {
					p.scheduleSpecialistAutoResumeLocked(target, slot.waitUntil)
				}
			default:
				needScan = true
			}

			if needScan {
				if p.specialistClosed.Load() {
					res := target.snapshotLocked(playerIndex, p.nowTime())
					target.mu.Unlock()
					p.attachReadySpecialistStarters(res.Runes)
					return res
				}
				if clearResume {
					slot.resume = nil
				}
				activeCtx := target.ensureActiveContextLocked()
				scanCtx, scanCancel := context.WithCancel(activeCtx)
				flight := &specialistPlayerFlight{
					done:      make(chan struct{}),
					isRetry:   opts.Retry,
					keepAlive: opts.Progressive && !opts.Complete,
					cancel:    scanCancel,
				}
				flight.background.Store(false)
				slot.flight = flight
				slot.state = specialistPlayerStateScanning
				slot.waitUntil = time.Time{}
				if opts.Retry {
					slot.expiresAt = time.Time{}
					slot.outcome = specialistOutcomeSuccess
				}
				waitFlight = flight
				goSafe("specialist-player-scan", func() {
					defer scanCancel()
					p.runSpecialistPlayerScan(scanCtx, target, playerIndex, flight)
				})
			} else if slot.state == specialistPlayerStateReady {
				// 当前选手已就绪，满足窗口阈值时在后台一位一位预取其他选手。
				p.maybeStartSpecialistBackgroundPrefetchLocked(target)
			}
		}

		// progressive 且未要求 complete：名单一到（或当前已在扫/等额度）立刻返回快照。
		if opts.Progressive && !opts.Complete {
			res := target.snapshotLocked(playerIndex, p.nowTime())
			target.mu.Unlock()
			p.attachReadySpecialistStarters(res.Runes)
			return res
		}
		if waitFlight != nil {
			waitFlight.waiters++
		}
		target.mu.Unlock()

		// 非 progressive 或 complete=1：等待本次扫描完成或请求取消；
		// 仅当所有同步等待者都退出（waiters 归零）且非 keepAlive 时才置 abandoned 并取消共享扫描。
		if waitFlight != nil {
			select {
			case <-waitFlight.done:
				target.mu.Lock()
				if waitFlight.waiters > 0 {
					waitFlight.waiters--
				}
				continued := waitFlight.continuedTo != nil
				target.mu.Unlock()
				if continued {
					// 原后台扫描被前台提升并在收尾时无缝衔接到了新一轮前台扫描，重新判断并等待新一轮结果。
					continue
				}
			case <-ctx.Done():
				shouldCancel := false
				target.mu.Lock()
				if waitFlight.waiters > 0 {
					waitFlight.waiters--
				}
				if waitFlight.waiters == 0 && !waitFlight.keepAlive && !waitFlight.abandoned && waitFlight.cancel != nil {
					waitFlight.abandoned = true
					shouldCancel = true
				}
				target.mu.Unlock()
				if shouldCancel {
					waitFlight.cancel()
					// 若非 progressive，短等扫描收尾（让已完成的部分行和对手段位软等待落盘）。
					if !opts.Progressive {
						select {
						case <-waitFlight.done:
						case <-time.After(specialistOpponentRankSoftWait + 150*time.Millisecond):
						}
					}
				}
				target.mu.Lock()
				res := target.snapshotLocked(playerIndex, p.nowTime())
				target.mu.Unlock()
				p.attachReadySpecialistStarters(res.Runes)
				if len(res.Runes) == 0 && !opts.Progressive {
					res.Pending = false
					if res.Outcome == "" {
						res.Outcome = specialistOutcomeTimeout
					}
				}
				return res
			}
		}

		target.mu.Lock()
		res := target.snapshotLocked(playerIndex, p.nowTime())
		target.mu.Unlock()
		p.attachReadySpecialistStarters(res.Runes)
		return res
	}

	target.mu.Lock()
	res := target.snapshotLocked(opts.PlayerIndex, p.nowTime())
	target.mu.Unlock()
	p.attachReadySpecialistStarters(res.Runes)
	return res
}

func (p *riotProvider) ensureSpecialistLeaderboard(ctx context.Context, target *specialistTargetState, retry bool) error {
	now := p.nowTime()
	target.mu.Lock()
	if !retry && target.boardLoaded && now.Before(target.boardExpires) {
		target.mu.Unlock()
		return nil
	}
	slug, pos := target.championSlug, target.position
	target.mu.Unlock()

	started := p.nowTime()
	players, lookup := p.specialistLeaderboard(ctx, slug, pos, false)
	if len(players) > specialistRunePlayerLimit {
		players = players[:specialistRunePlayerLimit]
	}
	leaderboardMS := p.nowTime().Sub(started).Milliseconds()

	target.mu.Lock()
	defer target.mu.Unlock()
	if len(players) == 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		target.players = nil
		target.boardLoaded = true
		target.boardExpires = p.nowTime().Add(specialistRuneEmptyCacheTTL)
		target.boardLookup = lookup
		return nil
	}
	if !target.boardLoaded || p.nowTime().After(target.boardExpires) || len(target.players) == 0 {
		existing := make(map[string]*specialistPlayerSlot, len(target.players))
		for _, s := range target.players {
			existing[strings.ToLower(strings.TrimSpace(s.meta.Name)+"#"+strings.TrimSpace(s.meta.Tagline))] = s
		}
		slots := make([]*specialistPlayerSlot, 0, len(players))
		for _, meta := range players {
			id := strings.ToLower(strings.TrimSpace(meta.Name) + "#" + strings.TrimSpace(meta.Tagline))
			if prev, ok := existing[id]; ok {
				prev.meta = meta
				slots = append(slots, prev)
			} else {
				slots = append(slots, &specialistPlayerSlot{
					meta:  meta,
					state: specialistPlayerStateIdle,
				})
			}
		}
		target.players = slots
		target.boardLoaded = true
		target.boardExpires = p.nowTime().Add(specialistLeaderboardTTL)
		target.boardLookup = lookup
		p.recordSpecialistDiagnostic(map[string]any{
			"event":              "specialist_runes_start",
			"champion_id":        target.championID,
			"position":           target.position,
			"players_parsed":     len(slots),
			"leaderboard_ms":     leaderboardMS,
			"parallel":           false,
			"cache_hit":          lookup.CacheHit,
			"prefetch_hit":       lookup.PrefetchHit,
			"leaderboard_joined": lookup.Joined,
		})
	}
	return nil
}

// runSpecialistPlayerScan 执行单名选手的扫描：
// 1. 扫描类请求遵守预留 10 次可见行加点额度（后台预取在已用达到 70 时停止）；
// 2. puuid 存盘 7 天，对局小索引过滤非目标英雄/分路；
// 3. 扫到合格对局后立刻取时间线（优先级高于继续扫描下一场），所有选手一致；
// 4. 对手段位各自从发出时独立计时 5 秒，失败/取消不带空段位缓存 6 小时并在后台补取；
// 5. 额度不足时记录恢复时刻并安排自动续扫，绝不记成 upstream-timeout。
func (p *riotProvider) runSpecialistPlayerScan(scanCtx context.Context, target *specialistTargetState, playerIndex int, flight *specialistPlayerFlight) {
	started := p.nowTime()
	var (
		account                   riotAccount
		accountLoaded             bool
		summaryHit                bool
		matchIDsLoaded            bool
		matchIDs                  []string
		nextMatchIdx              int
		consecutiveDetailFailures int
		probedWithoutMatch        int
		scanComplete              = true
		freshSummaries            []specialistMatchSummary
	)
	matches := make([]gameplayRecommendationRune, 0, specialistRunePerPlayerMax)

	target.mu.Lock()
	if playerIndex < 0 || playerIndex >= len(target.players) {
		target.mu.Unlock()
		close(flight.done)
		return
	}
	slot := target.players[playerIndex]
	player := slot.meta
	championID := target.championID
	championName := target.championName
	position := target.position
	if target.startedAt.IsZero() {
		target.startedAt = started
	}
	counter := target.counter
	if counter == nil {
		counter = &specialistQuotaCounter{}
		target.counter = counter
	}
	// 若存在上次因额度暂停保存的续扫进度，直接恢复已有行和游标，跳过已扫对局。
	if slot.resume != nil {
		account = slot.resume.account
		accountLoaded = slot.resume.accountLoaded
		summaryHit = slot.resume.summaryHit
		matchIDsLoaded = slot.resume.matchIDsLoaded
		matchIDs = append([]string(nil), slot.resume.matchIDs...)
		nextMatchIdx = slot.resume.nextMatchIdx
		probedWithoutMatch = slot.resume.probedWithoutMatch
		freshSummaries = append([]specialistMatchSummary(nil), slot.resume.freshSummaries...)
		if len(slot.runes) > 0 {
			matches = cloneSpecialistRunes(slot.runes)
		}
	}
	target.mu.Unlock()

	scanCtx = withSpecialistQuotaCounter(scanCtx, counter)
	opponentRanks := newSpecialistOpponentRankBatch(context.Background(), p.opponentRankScore)
	for _, existingRow := range matches {
		if strings.TrimSpace(existingRow.opponentPUUID) != "" && strings.TrimSpace(existingRow.OpponentTier) == "" {
			opponentRanks.add(existingRow.opponentPUUID)
		}
	}
	failures := &specialistFailureTracker{}
	var bgStoppedByQuota bool
	var timelineMissed bool // 有行因额度或取消没取到时间线，续扫时要补
	var rateLimitedReset time.Time

	buildResume := func() *specialistPlayerScanResume {
		return &specialistPlayerScanResume{
			account:            account,
			accountLoaded:      accountLoaded,
			summaryHit:         summaryHit,
			matchIDsLoaded:     matchIDsLoaded,
			matchIDs:           append([]string(nil), matchIDs...),
			nextMatchIdx:       nextMatchIdx,
			probedWithoutMatch: probedWithoutMatch,
			freshSummaries:     append([]specialistMatchSummary(nil), freshSummaries...),
		}
	}

	checkScanQuota := func() bool {
		if scanCtx.Err() != nil {
			return false
		}
		snap := p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime())
		if flight.background.Load() {
			if snap.used >= specialistBgPrefetchStopAt {
				bgStoppedByQuota = true
				return false
			}
			return true
		}
		// 给当前可见行加点预留 10 次额度，扫描不能占用。
		if snap.limit > specialistVisibleSkillReserve && snap.remaining <= specialistVisibleSkillReserve {
			if !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() {
				rateLimitedReset = laterTime(rateLimitedReset, snap.resetAt)
				failures.recordWithReset(errThrottled, snap.resetAt)
				return false
			}
		}
		return true
	}

	recordFailure := func(step string, err error) {
		resetAt := p.extractQuotaResetAt(err, p.nowTime())
		if !resetAt.IsZero() {
			rateLimitedReset = laterTime(rateLimitedReset, resetAt)
		}
		failures.recordWithReset(err, resetAt)
		p.recordSpecialistDiagnostic(map[string]any{
			"event":            "specialist_runes_step_failed",
			"step":             step,
			"errorKind":        specialistErrorKind(err),
			"budget_remaining": p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime()).remaining,
		})
	}

	// noteTimelineFailure 记录时间线失败；因额度或取消停下时返回 true，这一行留到续扫时补。
	// 其他失败（如该局没有时间线）维持原样，不反复重试。
	noteTimelineFailure := func(err error) bool {
		if scanCtx.Err() != nil {
			timelineMissed = true
			return true
		}
		if !errors.Is(err, errThrottled) && specialistErrorKind(err) != "rate-limit" {
			return false
		}
		timelineMissed = true
		if flight.background.Load() {
			bgStoppedByQuota = true
		} else {
			recordFailure("timeline", err)
		}
		return true
	}

	// 收尾逻辑：写回 slot、同步兼容缓存、触发段位补取/自动续扫/后台预取、记录汇总诊断。
	defer func() {
		if hook := p.specialistScanBeforeFinishHook; hook != nil {
			hook()
		}
		now := p.nowTime()
		ranksPending := false
		if len(matches) > 0 {
			if opponentRanks.waitWithTimeout(specialistOpponentRankSoftWait) {
				opponentRanks.applyReady(matches)
			} else {
				opponentRanks.applyReady(matches)
			}
			if opponentRanks.hasMissing(matches) {
				ranksPending = true
			}
		}

		var needRankTail bool
		var needAutoResume bool
		var autoResumeAt time.Time
		var finalOutcome specialistOutcome
		var nextFlight *specialistPlayerFlight
		var nextScanCtx context.Context
		var nextScanCancel context.CancelFunc

		target.mu.Lock()
		// 还有对局没扫，或已扫到的行因额度或取消缺时间线，都算没扫完。
		hasRemainingWork := timelineMissed || (len(matches) < specialistRunePerPlayerMax && (!matchIDsLoaded || nextMatchIdx < len(matchIDs)))
		promotedAfterBgStop := bgStoppedByQuota && !target.retired && !flight.background.Load() && !flight.abandoned && scanCtx.Err() == nil && !p.specialistClosed.Load()
		restartAfterAbandoned := !promotedAfterBgStop && !target.retired && flight.restartRequested && !p.specialistClosed.Load()
		if promotedAfterBgStop || restartAfterAbandoned {
			// 在同一临界区内无缝衔接到新一轮前台扫描：保留已扫到的行和续扫位置，不落 idle 也不重复请求已扫对局。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			if hasRemainingWork {
				slot.resume = buildResume()
			} else {
				slot.resume = nil
			}
			activeCtx := target.ensureActiveContextLocked()
			nextScanCtx, nextScanCancel = context.WithCancel(activeCtx)
			nextFlight = &specialistPlayerFlight{
				done:      make(chan struct{}),
				keepAlive: flight.keepAlive || restartAfterAbandoned,
				cancel:    nextScanCancel,
			}
			nextFlight.background.Store(false)
			slot.flight = nextFlight
			slot.state = specialistPlayerStateScanning
			slot.waitUntil = time.Time{}
			if promotedAfterBgStop {
				flight.continuedTo = nextFlight
			}
			target.mu.Unlock()
			goSafe("specialist-player-scan-continue", func() {
				defer nextScanCancel()
				p.runSpecialistPlayerScan(nextScanCtx, target, playerIndex, nextFlight)
			})
			close(flight.done)
			return
		}
		if slot.flight == flight {
			slot.flight = nil
		}
		// 收尾优先判断「因额度停下且没扫完且不足上限」，避免把只扫到一部分的结果误标成 ready 并缓存 30 分钟。
		incompleteByQuota := (bgStoppedByQuota || failures.isRateLimited()) && hasRemainingWork
		incompleteByCancel := scanCtx.Err() != nil && hasRemainingWork
		if incompleteByQuota && bgStoppedByQuota {
			// 后台预取达到 70 次上限停下：保留已有行和续扫位置，保持 idle（不能标为 ready），用户点开立即续扫。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			slot.resume = buildResume()
			slot.state = specialistPlayerStateIdle
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.expiresAt = time.Time{}
			slot.ranksPending = ranksPending
			finalOutcome = specialistOutcomeSuccess
		} else if incompleteByQuota && failures.isRateLimited() {
			// 前台（或后台遇 429）因额度停下且未扫完：保留已有行和续扫位置，设为 waiting 并按恢复时刻自动续扫。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			slot.resume = buildResume()
			resetAt := failures.quotaResetAt()
			if resetAt.IsZero() {
				resetAt = rateLimitedReset
			}
			if !resetAt.After(now) {
				snap := p.riotAppQuotaSnapshot(p.clusterHost(), now)
				if snap.resetAt.After(now) {
					resetAt = snap.resetAt
				} else {
					resetAt = now.Add(time.Second)
				}
			}
			slot.state = specialistPlayerStateWaiting
			slot.waitUntil = resetAt
			slot.outcome = specialistOutcomeRateLimited
			slot.expiresAt = resetAt
			slot.ranksPending = ranksPending
			if target.quotaWaitStart.IsZero() {
				target.quotaWaitStart = now
			}
			needAutoResume = !flight.background.Load() && p.isSpecialistTargetActive(target.key)
			autoResumeAt = resetAt
			finalOutcome = specialistOutcomeRateLimited
		} else if incompleteByCancel {
			// 被切走英雄取消且尚未扫完：保留已扫到的行和续扫位置，回到 idle 便于切回续扫，不写完成缓存。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
				slot.resume = buildResume()
			} else {
				slot.resume = nil
			}
			slot.state = specialistPlayerStateIdle
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.expiresAt = time.Time{}
			slot.ranksPending = ranksPending
			finalOutcome = specialistOutcomeSuccess
		} else if len(matches) > 0 {
			slot.runes = cloneSpecialistRunes(matches)
			slot.resume = nil
			slot.state = specialistPlayerStateReady
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.ranksPending = ranksPending
			ttl := specialistRuneCacheTTL
			if len(matches) < specialistRunePerPlayerMax {
				ttl = specialistRunePartialCacheTTL
			}
			if ranksPending {
				// 缺段位时绝不缓存 6 小时。
				ttl = min(ttl, specialistRuneMissingRankTTL)
				needRankTail = !slot.rankRetryOn
				if needRankTail {
					slot.rankRetryOn = true
				}
			}
			slot.expiresAt = now.Add(ttl)
			if !target.quotaWaitStart.IsZero() {
				target.quotaWaitTotal += now.Sub(target.quotaWaitStart)
				target.quotaWaitStart = time.Time{}
			}
			finalOutcome = specialistOutcomeSuccess
		} else if bgStoppedByQuota {
			// 后台预取达到 70 次上限自动停下，保持 idle，不记失败。
			slot.resume = buildResume()
			slot.state = specialistPlayerStateIdle
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.expiresAt = time.Time{}
			finalOutcome = specialistOutcomeSuccess
		} else if failures.isRateLimited() {
			slot.resume = buildResume()
			resetAt := failures.quotaResetAt()
			if resetAt.IsZero() {
				resetAt = rateLimitedReset
			}
			if !resetAt.After(now) {
				snap := p.riotAppQuotaSnapshot(p.clusterHost(), now)
				if snap.resetAt.After(now) {
					resetAt = snap.resetAt
				} else {
					resetAt = now.Add(time.Second)
				}
			}
			slot.state = specialistPlayerStateWaiting
			slot.waitUntil = resetAt
			slot.outcome = specialistOutcomeRateLimited
			// 失败缓存最长到额度恢复时刻。
			slot.expiresAt = resetAt
			if target.quotaWaitStart.IsZero() {
				target.quotaWaitStart = now
			}
			needAutoResume = !flight.background.Load() && p.isSpecialistTargetActive(target.key)
			autoResumeAt = resetAt
			finalOutcome = specialistOutcomeRateLimited
		} else if scanCtx.Err() != nil {
			// 被切走英雄取消且尚未拿到行：不写失败缓存，回到 idle 便于切回重扫。
			slot.resume = nil
			slot.state = specialistPlayerStateIdle
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.expiresAt = time.Time{}
			finalOutcome = specialistOutcomeSuccess
		} else {
			slot.resume = nil
			outcome := failures.outcome(scanCtx.Err())
			finalOutcome = outcome
			if outcome == specialistOutcomeNoPositionSample {
				slot.state = specialistPlayerStateEmpty
				slot.outcome = specialistOutcomeNoPositionSample
				slot.expiresAt = now.Add(specialistRuneEmptyCacheTTL)
			} else {
				slot.state = specialistPlayerStateFailed
				slot.outcome = outcome
				ttl := specialistRuneNegativeCacheTTL
				snap := p.riotAppQuotaSnapshot(p.clusterHost(), now)
				if snap.resetAt.After(now) && snap.resetAt.Sub(now) < ttl {
					ttl = snap.resetAt.Sub(now)
				}
				slot.expiresAt = now.Add(ttl)
			}
		}

		// 同步一份兼容缓存到 p.specialistCache（供旧调用方/starter 匹配读取）；
		// 只要目标下仍有未扫完选手，绝不把未完成结果当成完成存 6 小时或 30 分钟。
		allRunes := make([]gameplayRecommendationRune, 0, len(target.players)*specialistRunePerPlayerMax)
		anyRanksPending := false
		anyIncomplete := false
		for _, s := range target.players {
			if len(s.runes) > 0 {
				allRunes = append(allRunes, cloneSpecialistRunes(s.runes)...)
			}
			if s.ranksPending {
				anyRanksPending = true
			}
			if s.resume != nil || s.state == specialistPlayerStateWaiting || s.state == specialistPlayerStateScanning || (s.state == specialistPlayerStateIdle && len(s.runes) > 0) {
				anyIncomplete = true
			}
		}

		if needAutoResume {
			p.scheduleSpecialistAutoResumeLocked(target, autoResumeAt)
		}
		if !flight.background.Load() && slot.state == specialistPlayerStateReady && p.isSpecialistTargetActive(target.key) {
			p.maybeStartSpecialistBackgroundPrefetchLocked(target)
		}

		firstSkillMS := int64(-1)
		if !target.firstSkillAt.IsZero() && !target.startedAt.IsZero() {
			firstSkillMS = max(0, target.firstSkillAt.Sub(target.startedAt).Milliseconds())
		}
		waitQuotaMS := target.quotaWaitTotal.Milliseconds()
		if !target.quotaWaitStart.IsZero() {
			waitQuotaMS += max(0, now.Sub(target.quotaWaitStart).Milliseconds())
		}
		requestsUsed := counter.requests.Load()
		target.mu.Unlock()

		p.specialistMu.Lock()
		if anyIncomplete {
			delete(p.specialistCache, target.key)
		} else if len(allRunes) > 0 {
			cacheTTL := specialistRuneCacheTTL
			if anyRanksPending {
				cacheTTL = specialistRuneMissingRankTTL
			} else if len(allRunes) < specialistRunePlayerLimit*specialistRunePerPlayerMax {
				cacheTTL = specialistRunePartialCacheTTL
			}
			p.specialistCache[target.key] = specialistRuneCacheEntry{
				expiresAt:    now.Add(cacheTTL),
				position:     position,
				runes:        allRunes,
				outcome:      specialistOutcomeSuccess,
				ranksPending: anyRanksPending,
			}
		}
		p.specialistMu.Unlock()

		if needRankTail {
			goSafe("specialist-opponent-ranks-tail", func() {
				p.finishAndRetryOpponentRanks(target, playerIndex, opponentRanks)
			})
		}

		if !flight.background.Load() {
			snap := p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime())
			p.recordSpecialistDiagnostic(map[string]any{
				"event":           "specialist_quota_summary",
				"champion_id":     championID,
				"position":        position,
				"requests_used":   requestsUsed,
				"quota_remaining": snap.remaining,
				"first_skill_ms":  firstSkillMS,
				"wait_quota_ms":   waitQuotaMS,
			})
			p.recordSpecialistDiagnostic(map[string]any{
				"event":          "specialist_runes_done",
				"champion_id":    championID,
				"position":       position,
				"player_index":   playerIndex,
				"runes_returned": len(matches),
				"outcome":        finalOutcome,
				"duration_ms":    p.nowTime().Sub(started).Milliseconds(),
			})
		}
		close(flight.done)
	}()

	if strings.TrimSpace(player.Name) == "" || strings.TrimSpace(player.Tagline) == "" {
		recordFailure("player", errors.New("specialist player identity is incomplete"))
		return
	}

	// 外层循环：若扫描因后台 70 阈值暂停，但期间被前台请求并入提升为前台策略，则继续扫完剩余步骤。
	for {
		bgStoppedByQuota = false
		timelineMissed = false
		// 续扫时若已有行在上轮停在时间线之前，优先补齐该行加点（不重复请求对局详情）。
		if len(matches) > 0 {
			for rowPos := range matches {
				if matches[rowPos].Build != nil && len(matches[rowPos].Build.SkillOrder) > 0 {
					continue
				}
				if !validRiotMatchID(matches[rowPos].runeMatchID) || matches[rowPos].runeParticipantID <= 0 {
					continue
				}
				if scanCtx.Err() != nil {
					timelineMissed = true
					break
				}
				if flight.background.Load() && p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime()).used >= specialistBgPrefetchStopAt {
					bgStoppedByQuota = true
					timelineMissed = true
					break
				}
				tlCtx, tlCancel := context.WithTimeout(scanCtx, specialistTimelineTimeout)
				tlCtx = withRiotQueueLimit(tlCtx, specialistTimelineTimeout)
				tlData, tlErr := p.specialistMatchTimeline(tlCtx, matches[rowPos].runeMatchID, matches[rowPos].runeParticipantID)
				tlCancel()
				if tlErr == nil {
					matches[rowPos].StarterItemIDs = append([]int64{}, tlData.StarterItemIDs...)
					if len(tlData.SkillOrder) > 0 {
						if matches[rowPos].Build == nil {
							matches[rowPos].Build = &gameplayRecommendationBuild{}
						}
						matches[rowPos].Build.SkillOrder = append([]string{}, tlData.SkillOrder...)
						target.mu.Lock()
						if target.firstSkillAt.IsZero() {
							target.firstSkillAt = p.nowTime()
						}
						target.mu.Unlock()
					}
					target.mu.Lock()
					slot.runes = cloneSpecialistRunes(matches)
					target.mu.Unlock()
				} else if noteTimelineFailure(tlErr) {
					break
				}
			}
			// 加点因额度或取消没补上时不再往下扫新对局；期间被提升为前台则立刻重来。
			if timelineMissed {
				if bgStoppedByQuota && !flight.background.Load() {
					continue
				}
				return
			}
		}
		if !accountLoaded {
			// 步骤 1：获取账号 puuid（7 天磁盘缓存命中时不消耗额度）。
			if !p.hasCachedSpecialistAccount(scanCtx, player.Name, player.Tagline) && !checkScanQuota() {
				if bgStoppedByQuota && !flight.background.Load() {
					continue
				}
				return
			}
			accountCtx, accountCancel := specialistStepContext(scanCtx, specialistAccountTimeout)
			accountCtx = withRiotAccountTTL(accountCtx, specialistAccountCacheTTL)
			accountCtx = context.WithValue(accountCtx, riotPassiveAccountLookupKey{}, true)
			var err error
			account, err = p.accountByRiotID(accountCtx, player.Name, player.Tagline)
			accountCancel()
			if err != nil {
				recordFailure("account", err)
				return
			}
			accountLoaded = true
		}

		if !matchIDsLoaded {
			// 步骤 2：获取近期排位对局列表（优先复用 30 分钟内已扫描汇总）。
			var summaries []specialistMatchSummary
			summaries, summaryHit = p.specialistRecentSummaries(account.PUUID, p.nowTime())
			matchIDs = specialistSummaryCandidates(summaries, championID, position)
			if !summaryHit {
				if !checkScanQuota() {
					if bgStoppedByQuota && !flight.background.Load() {
						continue
					}
					return
				}
				idsCtx, idsCancel := specialistStepContext(scanCtx, specialistMatchIDsTimeout)
				var err error
				matchIDs, err = p.matchIDsFiltered(idsCtx, account.PUUID, 0, specialistRuneMatchIDCount, 420, "ranked")
				idsCancel()
				if err != nil {
					recordFailure("match_ids", err)
					return
				}
				if len(matchIDs) > specialistRuneMatchScanMax {
					matchIDs = matchIDs[:specialistRuneMatchScanMax]
				}
			}
			freshSummaries = make([]specialistMatchSummary, 0, len(matchIDs))
			matchIDsLoaded = true
		}

		// 步骤 3：逐场扫描对局，先查对局小索引跳过非目标英雄/分路；
		// 扫到合格对局后立刻取时间线（优先级高于继续扫描下一场）。
		for nextMatchIdx < len(matchIDs) {
			matchID := matchIDs[nextMatchIdx]
			if len(matches) >= specialistRunePerPlayerMax {
				break
			}
			if scanCtx.Err() != nil {
				scanComplete = false
				break
			}
			if consecutiveDetailFailures >= specialistMatchFailureLimit {
				scanComplete = false
				break
			}
			if len(matches) == 0 && probedWithoutMatch >= specialistNoSampleProbe {
				scanComplete = false
				break
			}

			// 先查本地对局小索引：已知非目标英雄/分路直接跳过，不请求对局详情。
			if idxEntry, ok := p.lookupSpecialistMatchIndex(matchID, account.PUUID); ok {
				if idxEntry.ChampionID != championID || idxEntry.Position != position {
					freshSummaries = append(freshSummaries, specialistMatchSummary{
						matchID:    matchID,
						championID: idxEntry.ChampionID,
						position:   idxEntry.Position,
					})
					probedWithoutMatch++
					nextMatchIdx++
					continue
				}
			}

			// 若对局详情不在内存/磁盘缓存中，需遵守扫描额度门控（预留 10 次给可见行加点）。
			if !p.hasCachedSpecialistMatch(matchID) && !checkScanQuota() {
				scanComplete = false
				break
			}

			stepCtx, cancelStep := specialistStepContext(scanCtx, specialistMatchDetailTimeout)
			match, detailErr := p.matchByID(stepCtx, matchID)
			cancelStep()
			if detailErr != nil {
				recordFailure("match_detail", detailErr)
				consecutiveDetailFailures++
				scanComplete = false
				if failures.isRateLimited() {
					// 限流失败不推进下标，续扫时从此局重试，已扫过的局不重复请求。
					break
				}
				nextMatchIdx++
				continue
			}
			consecutiveDetailFailures = 0
			nextMatchIdx++

			participant, found := specialistParticipant(match, account.PUUID)
			if !found {
				recordFailure("match_participant", errors.New("Riot match detail is missing the requested participant"))
				scanComplete = false
				continue
			}
			positionKey := canonicalSpecialistPosition(riotPositionKey(participant))
			// 写入对局小索引（有条数上限），下次切换英雄/分路直接过滤。
			p.storeSpecialistMatchIndex(matchID, account.PUUID, participant.ChampionID, positionKey)
			freshSummaries = append(freshSummaries, specialistMatchSummary{
				matchID:     matchID,
				championID:  participant.ChampionID,
				position:    positionKey,
				gameCreated: match.Info.GameCreation,
			})
			if participant.ChampionID != championID || positionKey != position {
				probedWithoutMatch++
				continue
			}

			runeRow, ok := specialistRuneFromParticipant(championID, championName, player, match, participant, len(matches))
			if !ok {
				continue
			}
			runeRow.PlayerIndex = playerIndex
			runeRow.Position = positionKey
			runeRow.Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+len(matches))
			if opponent := specialistOpponent(match, participant, positionKey); opponent.ChampionID > 0 {
				runeRow.OpponentChampionID = opponent.ChampionID
				runeRow.OpponentChampionName = p.specialistChampionName(opponent.ChampionID)
				runeRow.OpponentPlayerName = firstNonEmpty(strings.TrimSpace(opponent.RiotIDGameName), strings.TrimSpace(opponent.SummonerName))
				runeRow.OpponentTagLine = strings.TrimSpace(opponent.RiotIDTagline)
				runeRow.opponentPUUID = strings.TrimSpace(opponent.PUUID)
			}

			// 先将已拿到的符文/装备行写入 slot（前端可见装备不等加点），并异步触发独立计时的对手段位查询。
			rowPos := len(matches)
			matches = append(matches, runeRow)
			opponentRanks.add(runeRow.opponentPUUID)
			target.mu.Lock()
			slot.runes = cloneSpecialistRunes(matches)
			target.mu.Unlock()

			// 加点优先：扫到合格对局马上同步取时间线，优先级高于继续扫描下一场；
			// 后台预取同样遵守已用 < 70 限制，前台可见行加点可使用预留的最后 10 次额度。
			if !flight.background.Load() || p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime()).used < specialistBgPrefetchStopAt {
				tlCtx, tlCancel := context.WithTimeout(scanCtx, specialistTimelineTimeout)
				tlCtx = withRiotQueueLimit(tlCtx, specialistTimelineTimeout)
				tlData, tlErr := p.specialistMatchTimeline(tlCtx, matchID, participant.ParticipantID)
				tlCancel()
				if tlErr == nil {
					matches[rowPos].StarterItemIDs = append([]int64{}, tlData.StarterItemIDs...)
					if len(tlData.SkillOrder) > 0 {
						if matches[rowPos].Build == nil {
							matches[rowPos].Build = &gameplayRecommendationBuild{}
						}
						matches[rowPos].Build.SkillOrder = append([]string{}, tlData.SkillOrder...)
						target.mu.Lock()
						if target.firstSkillAt.IsZero() {
							target.firstSkillAt = p.nowTime()
						}
						target.mu.Unlock()
					}
					target.mu.Lock()
					slot.runes = cloneSpecialistRunes(matches)
					target.mu.Unlock()
				} else if noteTimelineFailure(tlErr) {
					break
				}
			} else {
				bgStoppedByQuota = true
				timelineMissed = true
				break
			}
		}

		// 若刚因后台 70 阈值停下，但此时已被前台并入提升为前台，则继续扫完剩余对局。
		if bgStoppedByQuota && !flight.background.Load() && scanCtx.Err() == nil && (timelineMissed || (len(matches) < specialistRunePerPlayerMax && nextMatchIdx < len(matchIDs))) {
			scanComplete = true
			continue
		}
		break
	}

	if !summaryHit && scanComplete && len(freshSummaries) == len(matchIDs) {
		p.cacheSpecialistRecentSummaries(account.PUUID, freshSummaries, p.nowTime())
	}
}

func (p *riotProvider) hasCachedSpecialistAccount(ctx context.Context, gameName, tagLine string) bool {
	if p == nil {
		return false
	}
	now := p.nowTime()
	key := riotAccountMemoryKey(riotPinnedIdentityContext(ctx), gameName, tagLine)
	p.accountMu.Lock()
	cached, ok := p.accountCache[key]
	p.accountMu.Unlock()
	if ok && cached.err == nil && now.Before(cached.expiresAt) {
		return true
	}
	if p.identityDisk != nil {
		identity := "account:" + strings.ToLower(gameName+"#"+tagLine)
		if entry, err := p.identityDisk.readDisk(p.identityContextKey(ctx, identity)); err == nil && now.Before(entry.ExpiresAt) {
			return true
		}
	}
	return false
}

func (p *riotProvider) hasCachedSpecialistMatch(matchID string) bool {
	if p == nil {
		return false
	}
	p.cacheMu.Lock()
	_, ok := p.matchCache[matchID]
	p.cacheMu.Unlock()
	if ok {
		return true
	}
	if p.matchDisk != nil {
		if _, ok := p.matchDisk.lookupReady(matchID); ok {
			return true
		}
	}
	return false
}

// maybeStartSpecialistBackgroundPrefetchLocked 在 120s 窗口已用 < 60 时，
// 启动单协程按顺序一位一位后台预取当前目标尚未扫描的选手，达到 70 立即停止。
func (p *riotProvider) maybeStartSpecialistBackgroundPrefetchLocked(target *specialistTargetState) {
	if p.specialistClosed.Load() || target.retired || target.bgRunning {
		return
	}
	hasIdle := false
	for _, s := range target.players {
		if s.state == specialistPlayerStateIdle && s.flight == nil {
			hasIdle = true
			break
		}
	}
	if !hasIdle {
		return
	}
	snap := p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime())
	if snap.used >= specialistBgPrefetchStartMax {
		return
	}
	activeCtx := target.ensureActiveContextLocked()
	target.bgRunning = true
	goSafe("specialist-bg-prefetch", func() {
		defer func() {
			target.mu.Lock()
			target.bgRunning = false
			target.mu.Unlock()
		}()
		for {
			if p.specialistClosed.Load() || activeCtx.Err() != nil || !p.isSpecialistTargetActive(target.key) {
				return
			}
			snap := p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime())
			if snap.used >= specialistBgPrefetchStopAt {
				return
			}
			nextIdx := -1
			var flight *specialistPlayerFlight
			var scanCtx context.Context
			var scanCancel context.CancelFunc
			target.mu.Lock()
			if activeCtx.Err() != nil {
				target.mu.Unlock()
				return
			}
			for i, s := range target.players {
				if s.state == specialistPlayerStateIdle && s.flight == nil {
					nextIdx = i
					scanCtx, scanCancel = context.WithCancel(activeCtx)
					flight = &specialistPlayerFlight{
						done:      make(chan struct{}),
						keepAlive: true,
						cancel:    scanCancel,
					}
					flight.background.Store(true)
					s.flight = flight
					s.state = specialistPlayerStateScanning
					break
				}
			}
			target.mu.Unlock()
			if nextIdx < 0 {
				return
			}
			p.runSpecialistPlayerScan(scanCtx, target, nextIdx, flight)
			scanCancel()
		}
	})
}

// scheduleSpecialistAutoResumeLocked 安排额度恢复时刻自动续扫，不需要用户手动点重试。
func (p *riotProvider) scheduleSpecialistAutoResumeLocked(target *specialistTargetState, resumeAt time.Time) {
	if p.specialistClosed.Load() || target.retired {
		return
	}
	now := p.nowTime()
	if !resumeAt.After(now) {
		resumeAt = now.Add(50 * time.Millisecond)
	}
	if target.resumeTimer != nil && !target.resumeAt.IsZero() && !resumeAt.Before(target.resumeAt) {
		return
	}
	if target.resumeTimer != nil {
		target.resumeTimer.Stop()
	}
	delay := resumeAt.Sub(now)
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	target.resumeAt = resumeAt
	target.resumeTimer = time.AfterFunc(delay, func() {
		defer recoverPanic("specialist_runes.autoResume")
		if p.specialistClosed.Load() || !p.isSpecialistTargetActive(target.key) {
			return
		}
		target.mu.Lock()
		target.resumeTimer = nil
		target.resumeAt = time.Time{}
		if p.specialistClosed.Load() {
			target.mu.Unlock()
			return
		}
		activeCtx := target.ensureActiveContextLocked()
		for idx, s := range target.players {
			if s.state == specialistPlayerStateWaiting && s.flight == nil {
				scanCtx, scanCancel := context.WithCancel(activeCtx)
				flight := &specialistPlayerFlight{
					done:      make(chan struct{}),
					keepAlive: true,
					cancel:    scanCancel,
				}
				flight.background.Store(false)
				s.flight = flight
				s.state = specialistPlayerStateScanning
				s.waitUntil = time.Time{}
				playerIdx := idx
				goSafe("specialist-auto-resume", func() {
					defer scanCancel()
					p.runSpecialistPlayerScan(scanCtx, target, playerIdx, flight)
				})
				// 一次只自动恢复一个正在等待的前台选手。
				break
			}
		}
		target.mu.Unlock()
	})
}

// triggerMissingRanksRetryLocked 当命中缓存但仍有行缺段位时，触发一次异步补取。
func (p *riotProvider) triggerMissingRanksRetryLocked(target *specialistTargetState, playerIndex int, slot *specialistPlayerSlot) {
	if p.specialistClosed.Load() || slot.rankRetryOn || !slot.ranksPending || p.opponentRankScore == nil {
		return
	}
	slot.rankRetryOn = true
	rows := cloneSpecialistRunes(slot.runes)
	goSafe("specialist-opponent-ranks-retry", func() {
		batch := newSpecialistOpponentRankBatch(context.Background(), p.opponentRankScore)
		for _, row := range rows {
			if strings.TrimSpace(row.opponentPUUID) != "" && strings.TrimSpace(row.OpponentTier) == "" {
				batch.add(row.opponentPUUID)
			}
		}
		p.finishAndRetryOpponentRanks(target, playerIndex, batch)
	})
}

// finishAndRetryOpponentRanks 等待当前段位批次完成后回填，对被取消/未成功的段位补取一次；
// 只有全部段位就绪时才允许恢复 6 小时缓存。
func (p *riotProvider) finishAndRetryOpponentRanks(target *specialistTargetState, playerIndex int, batch *specialistOpponentRankBatch) {
	defer func() {
		target.mu.Lock()
		if playerIndex >= 0 && playerIndex < len(target.players) {
			target.players[playerIndex].rankRetryOn = false
		}
		target.mu.Unlock()
	}()
	if batch != nil {
		batch.wait.Wait()
	}
	applyAndCheck := func(src *specialistOpponentRankBatch) []string {
		target.mu.Lock()
		defer target.mu.Unlock()
		if playerIndex < 0 || playerIndex >= len(target.players) {
			return nil
		}
		slot := target.players[playerIndex]
		if len(slot.runes) == 0 {
			slot.ranksPending = false
			return nil
		}
		updated := cloneSpecialistRunes(slot.runes)
		if src != nil {
			src.applyReady(updated)
		}
		slot.runes = updated
		missing := collectMissingOpponentRankPUUIDs(updated)
		if len(missing) == 0 {
			slot.ranksPending = false
			if slot.state == specialistPlayerStateReady {
				ttl := specialistRuneCacheTTL
				if len(updated) < specialistRunePerPlayerMax {
					ttl = specialistRunePartialCacheTTL
				}
				slot.expiresAt = p.nowTime().Add(ttl)
			}
		} else {
			slot.ranksPending = true
			if slot.state == specialistPlayerStateReady && slot.expiresAt.After(p.nowTime().Add(specialistRuneMissingRankTTL)) {
				slot.expiresAt = p.nowTime().Add(specialistRuneMissingRankTTL)
			}
		}
		return missing
	}

	missing := applyAndCheck(batch)
	if len(missing) > 0 && p.opponentRankScore != nil && !p.specialistClosed.Load() {
		retryBatch := newSpecialistOpponentRankBatch(context.Background(), p.opponentRankScore)
		for _, puuid := range missing {
			retryBatch.add(puuid)
		}
		retryBatch.wait.Wait()
		applyAndCheck(retryBatch)
	}

	// 同步刷新兼容缓存 p.specialistCache；目标存在未扫完选手时绝不写入长缓存。
	target.mu.Lock()
	allRunes := make([]gameplayRecommendationRune, 0, len(target.players)*specialistRunePerPlayerMax)
	anyPending := false
	anyIncomplete := false
	for _, s := range target.players {
		if len(s.runes) > 0 {
			allRunes = append(allRunes, cloneSpecialistRunes(s.runes)...)
		}
		if s.ranksPending {
			anyPending = true
		}
		if s.resume != nil || s.state == specialistPlayerStateWaiting || s.state == specialistPlayerStateScanning || (s.state == specialistPlayerStateIdle && len(s.runes) > 0) {
			anyIncomplete = true
		}
	}
	pos := target.position
	key := target.key
	target.mu.Unlock()

	p.specialistMu.Lock()
	if anyIncomplete {
		delete(p.specialistCache, key)
	} else if len(allRunes) > 0 {
		if entry, ok := p.specialistCache[key]; ok {
			entry.runes = allRunes
			entry.ranksPending = anyPending
			if !anyPending {
				ttl := specialistRuneCacheTTL
				if len(allRunes) < specialistRunePlayerLimit*specialistRunePerPlayerMax {
					ttl = specialistRunePartialCacheTTL
				}
				entry.expiresAt = p.nowTime().Add(ttl)
			} else if entry.expiresAt.After(p.nowTime().Add(specialistRuneMissingRankTTL)) {
				entry.expiresAt = p.nowTime().Add(specialistRuneMissingRankTTL)
			}
			entry.position = pos
			p.specialistCache[key] = entry
		}
	}
	p.specialistMu.Unlock()
}

func collectMissingOpponentRankPUUIDs(runes []gameplayRecommendationRune) []string {
	seen := map[string]struct{}{}
	var missing []string
	for _, row := range runes {
		puuid := strings.TrimSpace(row.opponentPUUID)
		if puuid == "" || strings.TrimSpace(row.OpponentTier) != "" {
			continue
		}
		if _, dup := seen[puuid]; dup {
			continue
		}
		seen[puuid] = struct{}{}
		missing = append(missing, puuid)
	}
	return missing
}

func (p *riotProvider) extractQuotaResetAt(err error, now time.Time) time.Time {
	if err == nil {
		return time.Time{}
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) && statusErr.retryAfter > 0 {
		return now.Add(time.Duration(statusErr.retryAfter) * time.Second)
	}
	if errors.Is(err, errThrottled) || specialistErrorKind(err) == "rate-limit" {
		snap := p.riotAppQuotaSnapshot(p.clusterHost(), now)
		if snap.resetAt.After(now) {
			return snap.resetAt
		}
		return now.Add(time.Second)
	}
	return time.Time{}
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// finishSpecialistRuneFlight 保留给旧单测使用：写回结果并遵循失败缓存最长不超过额度恢复时刻的规则。
func (p *riotProvider) finishSpecialistRuneFlight(key string, flight *specialistRuneFlight, runes []gameplayRecommendationRune, outcome specialistOutcome, fetchedAt time.Time) {
	result := cloneSpecialistRunes(runes)
	p.specialistMu.Lock()
	if p.specialistFlights[key] == flight && (len(result) > 0 || outcome == specialistOutcomeNoPositionSample || outcome == specialistOutcomeRateLimited || outcome == specialistOutcomeTimeout) {
		ttl := specialistRuneCacheTTL
		if len(result) == 0 {
			ttl = specialistRuneEmptyCacheTTL
			if outcome == specialistOutcomeRateLimited || outcome == specialistOutcomeTimeout {
				ttl = specialistRuneNegativeCacheTTL
			}
		} else if len(result) < specialistRunePlayerLimit*specialistRunePerPlayerMax {
			ttl = specialistRunePartialCacheTTL
		}
		p.specialistCache[key] = specialistRuneCacheEntry{expiresAt: fetchedAt.Add(ttl), position: flight.position, runes: result, outcome: outcome, ranksPending: flight.ranksPending}
		pruneTTLCache(p.specialistCache, fetchedAt, 256, func(v specialistRuneCacheEntry) time.Time { return v.expiresAt })
	}
	flight.runes = cloneSpecialistRunes(result)
	flight.outcome = outcome
	if p.specialistFlights[key] == flight {
		delete(p.specialistFlights, key)
	}
	close(flight.done)
	p.specialistMu.Unlock()
}

// loadSpecialistRunes 保留给现有单测调用，走新版按选手扫描（默认扫当前第 0 位选手）。
func (p *riotProvider) loadSpecialistRunes(ctx context.Context, championID int64, championSlug, championName, position string) ([]gameplayRecommendationRune, specialistOutcome) {
	res := p.requestSpecialistRunesWithOptions(ctx, championID, championSlug, championName, position, specialistRunesRequestOptions{
		PlayerIndex: 0,
		Progressive: false,
		Complete:    true,
	})
	return res.Runes, res.Outcome
}

func specialistStepContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	return withRiotQueueLimit(stepCtx, specialistRiotQueueTimeout), cancel
}

func acquireSpecialistSlot(ctx context.Context, slots chan struct{}, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return nil
	case <-timer.C:
		return errThrottled
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *specialistFailureTracker) record(err error) {
	f.recordWithReset(err, time.Time{})
}

func (f *specialistFailureTracker) recordWithReset(err error, resetAt time.Time) {
	if f == nil || err == nil {
		return
	}
	kind := specialistErrorKind(err)
	f.mu.Lock()
	switch kind {
	case "rate-limit":
		f.throttled = true
		if resetAt.After(f.resetAt) {
			f.resetAt = resetAt
		}
	case "timeout", "canceled":
		f.timedOut = true
	default:
		f.failed = true
	}
	f.mu.Unlock()
}

func (f *specialistFailureTracker) isRateLimited() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.throttled
}

func (f *specialistFailureTracker) quotaResetAt() time.Time {
	if f == nil {
		return time.Time{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resetAt
}

func (f *specialistFailureTracker) outcome(ctxErr error) specialistOutcome {
	if f == nil {
		return specialistOutcomeNoPositionSample
	}
	f.mu.Lock()
	timedOut, throttled, failed := f.timedOut, f.throttled, f.failed
	f.mu.Unlock()
	// 额度不足永远优先归类为 rate-limited，绝不记成 upstream-timeout。
	if throttled {
		return specialistOutcomeRateLimited
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(ctxErr, context.Canceled) || timedOut {
		return specialistOutcomeTimeout
	}
	if failed {
		return specialistOutcomeError
	}
	return specialistOutcomeNoPositionSample
}

func (p *riotProvider) specialistRecentSummaries(puuid string, now time.Time) ([]specialistMatchSummary, bool) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" {
		return nil, false
	}
	p.specialistMu.Lock()
	pruneTTLCache(p.specialistRecent, now, 256, func(v specialistRecentSummaryCacheEntry) time.Time { return v.expiresAt })
	entry, ok := p.specialistRecent[puuid]
	if ok && !now.Before(entry.expiresAt) {
		delete(p.specialistRecent, puuid)
		ok = false
	}
	p.specialistMu.Unlock()
	if !ok {
		return nil, false
	}
	return append([]specialistMatchSummary(nil), entry.summaries...), true
}

func (p *riotProvider) cacheSpecialistRecentSummaries(puuid string, summaries []specialistMatchSummary, fetchedAt time.Time) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" {
		return
	}
	p.specialistMu.Lock()
	p.specialistRecent[puuid] = specialistRecentSummaryCacheEntry{
		expiresAt: fetchedAt.Add(specialistRecentSummaryTTL),
		summaries: append([]specialistMatchSummary(nil), summaries...),
	}
	pruneTTLCache(p.specialistRecent, fetchedAt, 256, func(v specialistRecentSummaryCacheEntry) time.Time { return v.expiresAt })
	p.specialistMu.Unlock()
}

func specialistSummaryCandidates(summaries []specialistMatchSummary, championID int64, position string) []string {
	position = canonicalSpecialistPosition(position)
	result := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		if summary.championID == championID && canonicalSpecialistPosition(summary.position) == position && strings.TrimSpace(summary.matchID) != "" {
			result = append(result, summary.matchID)
		}
	}
	return result
}

func newSpecialistOpponentRankBatch(ctx context.Context, lookup func(context.Context, string) rankScoreEntry) *specialistOpponentRankBatch {
	return &specialistOpponentRankBatch{
		ctx:        ctx,
		lookup:     lookup,
		perTimeout: specialistOpponentRankTimeout,
		semaphore:  make(chan struct{}, matchTiersRankConcurrency),
		requested:  make(map[string]struct{}),
		entries:    make(map[string]rankScoreEntry),
		failed:     make(map[string]struct{}),
	}
}

func (b *specialistOpponentRankBatch) add(puuid string) {
	puuid = strings.TrimSpace(puuid)
	if b == nil || b.lookup == nil || puuid == "" {
		return
	}
	b.mu.Lock()
	if _, exists := b.requested[puuid]; exists {
		b.mu.Unlock()
		return
	}
	b.requested[puuid] = struct{}{}
	b.wait.Add(1)
	b.mu.Unlock()
	go func() {
		defer recoverPanic("specialist_runes.add.1")
		defer b.wait.Done()
		select {
		case b.semaphore <- struct{}{}:
			defer func() { <-b.semaphore }()
		case <-b.ctx.Done():
			b.mu.Lock()
			b.failed[puuid] = struct{}{}
			b.mu.Unlock()
			return
		}
		// 每个段位请求从自己真正发出时独立计时（5 秒），不与前置扫描共享倒计时。
		timeout := b.perTimeout
		if timeout <= 0 {
			timeout = specialistOpponentRankTimeout
		}
		reqCtx, cancel := context.WithTimeout(b.ctx, timeout)
		entry := b.lookup(reqCtx, puuid)
		timedOutOrCanceled := reqCtx.Err() != nil
		cancel()
		b.mu.Lock()
		if entry.known {
			b.entries[puuid] = entry
			delete(b.failed, puuid)
		} else if timedOutOrCanceled || !entry.known {
			b.failed[puuid] = struct{}{}
		}
		b.mu.Unlock()
	}()
}

func (b *specialistOpponentRankBatch) hasMissing(runes []gameplayRecommendationRune) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, row := range runes {
		puuid := strings.TrimSpace(row.opponentPUUID)
		if puuid == "" || strings.TrimSpace(row.OpponentTier) != "" {
			continue
		}
		if entry, ok := b.entries[puuid]; !ok || !entry.known {
			return true
		}
	}
	return false
}

func (b *specialistOpponentRankBatch) apply(runes []gameplayRecommendationRune) {
	if b == nil {
		return
	}
	b.wait.Wait()
	b.applyReady(runes)
}

func (b *specialistOpponentRankBatch) waitWithTimeout(timeout time.Duration) bool {
	if b == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		defer recoverPanic("specialist_runes.waitWithTimeout")
		b.wait.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (b *specialistOpponentRankBatch) applyReady(runes []gameplayRecommendationRune) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for index := range runes {
		entry, ok := b.entries[strings.TrimSpace(runes[index].opponentPUUID)]
		if !ok || !entry.known {
			continue
		}
		runes[index].OpponentTier = entry.tier
		runes[index].OpponentDivision = entry.division
		if entry.winRateKnown {
			winRate := entry.winRate
			runes[index].OpponentWinRate = &winRate
		}
	}
}

func (p *riotProvider) recordSpecialistDiagnostic(event map[string]any) {
	if p != nil && p.champions != nil && p.champions.diag != nil {
		p.champions.diag(event)
	}
}

func specialistErrorKind(err error) string {
	if err == nil {
		return "other"
	}
	if errors.Is(err, errThrottled) {
		return "rate-limit"
	}
	value := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(value, "timeout") || strings.Contains(value, "deadline") {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, errRiotNotFound) || strings.Contains(value, "404") || strings.Contains(value, "未找到") {
		return "404"
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.status == http.StatusTooManyRequests:
			return "rate-limit"
		case statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden:
			return "forbidden"
		case statusErr.status >= 500 && statusErr.status <= 599:
			return "5xx"
		}
	}
	if strings.Contains(value, "429") || strings.Contains(value, "限流") {
		return "rate-limit"
	}
	if strings.Contains(value, "403") || strings.Contains(value, "api key") || strings.Contains(value, "无权") {
		return "forbidden"
	}
	if strings.Contains(value, "无法解析") || strings.Contains(value, "缺少必要字段") || strings.Contains(value, "invalid") || strings.Contains(value, "json") {
		return "parse"
	}
	return "other"
}

func specialistParticipant(match *riotMatch, puuid string) (riotParticipant, bool) {
	if match == nil || strings.TrimSpace(puuid) == "" {
		return riotParticipant{}, false
	}
	for _, participant := range match.Info.Participants {
		if participant.PUUID == puuid {
			return participant, true
		}
	}
	return riotParticipant{}, false
}

func specialistOpponent(match *riotMatch, subject riotParticipant, requestedPosition string) riotParticipant {
	if match == nil {
		return riotParticipant{}
	}
	position := strings.ToLower(strings.TrimSpace(requestedPosition))
	if position == "mid" {
		position = "middle"
	}
	if position == "adc" {
		position = "bottom"
	}
	if position == "support" {
		position = "utility"
	}
	for _, candidate := range match.Info.Participants {
		if candidate.TeamID == subject.TeamID || candidate.ChampionID <= 0 {
			continue
		}
		candidatePosition := strings.ToLower(strings.TrimSpace(candidate.TeamPosition))
		if candidatePosition == "" {
			candidatePosition = strings.ToLower(strings.TrimSpace(candidate.IndividualPosition))
		}
		if position != "" && candidatePosition == position {
			return candidate
		}
	}
	return riotParticipant{}
}

func (p *riotProvider) specialistChampionName(championID int64) string {
	if p == nil || p.champions == nil {
		return ""
	}
	p.champions.mu.Lock()
	metadata := p.champions.championMeta[int(championID)]
	p.champions.mu.Unlock()
	if strings.TrimSpace(metadata.NameZH) != "" {
		return metadata.NameZH
	}
	if strings.TrimSpace(metadata.Key) != "" {
		return metadata.Key
	}
	if championID > 0 {
		return "英雄 " + strconv.FormatInt(championID, 10)
	}
	return ""
}

func specialistRuneFromParticipant(championID int64, championName string, player championTopPlayer, match *riotMatch, participant riotParticipant, index int) (gameplayRecommendationRune, bool) {
	selected := make([]int64, 0, 9)
	var primaryStyleID, subStyleID int64
	for styleIndex, style := range participant.Perks.Styles {
		description := strings.ToLower(strings.TrimSpace(style.Description))
		switch {
		case strings.Contains(description, "primary"):
			primaryStyleID = style.Style
		case strings.Contains(description, "sub") || strings.Contains(description, "secondary"):
			subStyleID = style.Style
		case styleIndex == 0 && primaryStyleID == 0:
			primaryStyleID = style.Style
		case subStyleID == 0:
			subStyleID = style.Style
		}
		for _, selection := range style.Selections {
			if selection.Perk > 0 {
				selected = append(selected, selection.Perk)
			}
		}
	}
	statMods := compactPositiveInt64(participant.Perks.StatPerks.Offense, participant.Perks.StatPerks.Flex, participant.Perks.StatPerks.Defense)
	items := itemSlots(participant.Item0, participant.Item1, participant.Item2, participant.Item3, participant.Item4, participant.Item5, participant.Item6)
	selected = append(selected, statMods...)
	request := gameplayRuneApplyRequest{
		ChampionName: championName, Source: "绝活哥", ChampionID: championID,
		PrimaryStyleID: primaryStyleID, SubStyleID: subStyleID, SelectedPerkIDs: selected,
	}
	if validateRuneApplyRequest(request) != nil {
		return gameplayRecommendationRune{}, false
	}
	tier, division := specialistTier(player.Tier)
	games := specialistGames(player.Games)
	riotID := strings.TrimSpace(player.Name) + "#" + strings.TrimSpace(player.Tagline)
	result := "loss"
	if riotMatchInfoIsRemake(&match.Info) {
		result = "remake"
	} else if participant.Win {
		result = "win"
	}
	winRate := player.WinRate
	gameCount := games
	return gameplayRecommendationRune{
		Key: "specialist-" + strconv.Itoa(index), Title: riotID, ChampionID: championID, ChampionName: championName,
		PrimaryStyleID: primaryStyleID, SubStyleID: subStyleID, Spell1ID: participant.Summoner1ID, Spell2ID: participant.Summoner2ID,
		SelectedPerkIDs: selected, StatModIDs: statMods, ItemIDs: items,
		runeMatchID: match.Metadata.MatchID, runeParticipantID: participant.ParticipantID,
		Stats:      gameplayRecommendationStats{WinRate: &winRate, Games: &gameCount},
		PlayerName: strings.TrimSpace(player.Name), TagLine: strings.TrimSpace(player.Tagline), Tier: tier, Division: division,
		LeaguePoints: strings.TrimSpace(player.LP), ChampionGames: games, PlayedAt: normalizeEpochMillis(match.Info.GameCreation), Result: result, Region: riotRegionKR,
	}, true
}

func specialistTier(value string) (string, string) {
	parts := strings.Fields(strings.ToLower(strings.TrimSpace(value)))
	if len(parts) == 0 {
		return "", ""
	}
	division := ""
	if len(parts) > 1 {
		division = map[string]string{"1": "I", "2": "II", "3": "III", "4": "IV"}[parts[1]]
		if division == "" {
			division = strings.ToUpper(parts[1])
		}
	}
	return parts[0], division
}

func specialistGames(value string) int {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, value)
	games, _ := strconv.Atoi(digits)
	return games
}

func cloneSpecialistRunes(source []gameplayRecommendationRune) []gameplayRecommendationRune {
	result := make([]gameplayRecommendationRune, len(source))
	copy(result, source)
	for index := range result {
		result[index].SelectedPerkIDs = append([]int64(nil), source[index].SelectedPerkIDs...)
		result[index].StatModIDs = append([]int64(nil), source[index].StatModIDs...)
		result[index].ItemIDs = append([]int64(nil), source[index].ItemIDs...)
		result[index].StarterItemIDs = append([]int64(nil), source[index].StarterItemIDs...)
		if source[index].Build != nil {
			build := *source[index].Build
			build.SkillOrder = append([]string(nil), source[index].Build.SkillOrder...)
			result[index].Build = &build
		}
		if source[index].OpponentWinRate != nil {
			winRate := *source[index].OpponentWinRate
			result[index].OpponentWinRate = &winRate
		}
	}
	return result
}
