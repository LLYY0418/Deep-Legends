package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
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
	specialistVisibleSkillReserve      = 10
	specialistOpponentRankMinRemaining = 40
	specialistBgPrefetchStartMax       = 60
	specialistBgPrefetchStopAt         = 70
	// R350 P2：未锁定英雄在同一位选手停留补齐阈值（实测单份 100/120s 额度下 3s+40 仅出 12/30 位、3s+70 仅出 15/30 位；
	// 定为停留满 5 秒且可用线路最高剩余额度 >= 70 才静默补到 3 条，三种网络下均稳定出 18/30 位）。
	specialist_dwell_refill_delay     = 5 * time.Second
	specialist_dwell_refill_min_quota = 70

	// R338 P1：首局时间线独占软等待窗（正常单飞独占带宽，超时放开后续对局对冲防卡首行）
	specialistFirstTimelineExclusiveWait = 600 * time.Millisecond

	// R337 P2：同对位扩展查找通道常量（仅 locked=true && enemy>0 时启用）
	specialistRuneSameMatchupIDCount      = 50
	specialistSameMatchupCandidateLimit   = 5
	specialistSameMatchupPerPlayerMax     = 2
	specialistSameMatchupTargetMax        = 3
	specialistSameMatchupVisibleMaxRows   = 4
	specialistSameMatchupBgStartMax       = 55
	specialistSameMatchupBgStopAt         = 65
	specialistSameMatchupProbeMaxPerEntry = 8
	specialistOPGGPreScreenTimeout        = 5 * time.Second
	specialistOPGGPreScreenMaxPages       = 2
	specialistOPGGPreScreenCacheTTL       = 5 * time.Minute
	specialistOPGGPreScreenCacheMax       = 128

	// R345 P6：重开、提前投降或时长过短（< 5 分钟）的对局不作为绝活哥符文与出装推荐样本。
	specialistMinValidMatchDurationSeconds int64 = remakeFallbackMaxDurationSeconds

	// R346 P4：每位选手最多读取 20 场详情（不含本地小索引直接跳过），全程并发 3；
	// 一次锁定英雄内所有换人合计最多读取 40 场详情，触顶立即停止，绝不连续读 76 场触发限流。
	specialistPlayerDetailCap     = 20
	specialistTargetSwapDetailCap = 40

	// R338 P1：OP.GG 预筛无结果时 Riot 安全余量兜底（120s 窗口已用 <45 时探查第 2/3 位未扫选手前 3 场）
	specialistSameMatchupRiotFallbackMaxUsed = 45
	specialistSameMatchupRiotFallbackProbes  = 3
)

type specialistOutcome string

const (
	specialistOutcomeSuccess          specialistOutcome = ""
	specialistOutcomeNoPositionSample specialistOutcome = "no-position-sample"
	specialistOutcomeTimeout          specialistOutcome = "upstream-timeout"
	specialistOutcomeCanceled         specialistOutcome = "canceled"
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
	Index                  int    `json:"index"`
	PlayerName             string `json:"playerName"`
	TagLine                string `json:"tagLine"`
	Region                 string `json:"region"`
	Tier                   string `json:"tier"`
	Division               string `json:"division"`
	LeaguePoints           string `json:"leaguePoints"`
	ChampionGames          int    `json:"championGames"`
	State                  string `json:"state"`
	HasSameMatchup         bool   `json:"hasSameMatchup,omitempty"`
	SameMatchupCount       int    `json:"sameMatchupCount,omitempty"`
	Unlocked_single_paused bool   `json:"unlockedSinglePaused,omitempty"`
}

type specialistRunesRequestOptions struct {
	PlayerIndex     int
	Progressive     bool
	Complete        bool
	Retry           bool
	HasSince        bool
	Since           int64
	StartedAt       time.Time
	EnemyChampionID int64
	HasLocked       bool
	Locked          bool
	dwell_refill    bool
}

// isLocked 返回本次请求是否处于已锁定完整模式；省略 locked 参数时默认视同已锁定以兼容旧调用方。
func (o specialistRunesRequestOptions) isLocked() bool {
	return !o.HasLocked || o.Locked
}

type specialistRunesResult struct {
	Players                []specialistPlayerView
	Runes                  []gameplayRecommendationRune
	Outcome                specialistOutcome
	Pending                bool
	BackgroundPending      bool `json:"backgroundPending,omitempty"`
	SameMatchupPending     bool
	Unlocked_single_paused bool `json:"unlockedSinglePaused,omitempty"`
	WaitSeconds            int
	RanksPending           bool
	Revision               int64
}

// specialistRuneResponseItem 在不改动 gameplayRecommendationRune 结构体定义的前提下，
// 为跨分路回退条目补充 offRole 标记，供前端直观展示实际对局位置。
type specialistRuneResponseItem struct {
	gameplayRecommendationRune
	OffRole bool `json:"offRole,omitempty"`
}

func decorateSpecialistRuneResponseItems(runes []gameplayRecommendationRune, targetPosition string) []specialistRuneResponseItem {
	if len(runes) == 0 {
		return []specialistRuneResponseItem{}
	}
	targetPos := canonicalSpecialistPosition(targetPosition)
	out := make([]specialistRuneResponseItem, len(runes))
	for i, row := range runes {
		rowPos := canonicalSpecialistPosition(row.Position)
		out[i] = specialistRuneResponseItem{
			gameplayRecommendationRune: row,
			OffRole:                    targetPos != "" && rowPos != "" && rowPos != targetPos,
		}
	}
	return out
}

// isSpecialistExcludedShortOrRemakeMatch 判断对局是否为重开、提前投降或时长过短（< 5 分钟），
// 常规扫描与同对位扫描均跳过此类对局并继续往后补取合格样本。
func isSpecialistExcludedShortOrRemakeMatch(match *riotMatch) bool {
	if match == nil {
		return true
	}
	info := &match.Info
	if riotMatchInfoIsRemake(info) {
		return true
	}
	for _, part := range info.Participants {
		if part.GameEndedInEarlySurrender {
			return true
		}
	}
	duration := riotMatchDurationSeconds(info)
	if duration > 0 && duration < specialistMinValidMatchDurationSeconds {
		return true
	}
	return false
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
	locked           atomic.Bool  // true=已锁定完整模式；false=未锁定轻扫模式
	dwell_refill     atomic.Bool  // true=未锁定时在同一选手停留达标后静默补齐到 3 条
	stopAfterBatch   atomic.Bool  // 未锁定轻扫在客户端断开且无等待者时，当前批次结束后立即止损
	enemyChampionID  atomic.Int64 // 已锁定且指定敌方英雄时，启用 count=50 与本地同对位索引优先
	keepAlive        bool
	waiters          int
	abandoned        bool
	restartRequested bool
	continuedTo      *specialistPlayerFlight
	cancel           context.CancelFunc
	requestStartedAt time.Time
	leaderboardMS    int64
}

// specialistRowState 记录单条候选对局行及其完整状态：
// 仅当符文、出装、加点都齐，或该局时间线明确失败/无数据时 complete=true，方可对外发布。
type specialistRowState struct {
	row      gameplayRecommendationRune
	complete bool
	seqIdx   int
}

// specialistPlayerScanResume 保存单名选手因额度暂停时的续扫位置，下一轮从此处继续，不重复请求已扫对局。
type specialistPlayerScanResume struct {
	account               riotAccount
	accountLoaded         bool
	summaryHit            bool
	matchIDsLoaded        bool
	matchIDs              []string
	nextMatchIdx          int
	detailReads           int
	offRoleCandidateAdded bool
	probedWithoutMatch    int
	freshSummaries        []specialistMatchSummary
	candidates            []specialistRowState
	prefetchedMatches     map[string]*riotMatch
	consumedMatchIDs      map[string]bool
}

type specialistPlayerSlot struct {
	meta                   championTopPlayer
	state                  string
	runes                  []gameplayRecommendationRune
	sameMatchupRunes       map[int64][]gameplayRecommendationRune // 按敌方英雄 ID 缓存通过同对位通道补拉到的完整行
	puuid                  string
	knownMatchIDs          []string
	knownMatchIDsCount     int
	knownMatchIDsAt        time.Time
	revision               int64
	notifyCh               chan struct{}
	firstRowAt             time.Time
	outcome                specialistOutcome
	expiresAt              time.Time
	waitUntil              time.Time
	flight                 *specialistPlayerFlight
	offRoleRefining        bool // R346 P4：异位样本已秒出（Pending=false），后台仍在剩余额度内继续查找同位置样本
	diskRefreshRunning     bool // R347 P4：磁盘行缓存命中后后台静默查新正在进行
	disk_refresh_deferred  bool // R350 P2：未锁定时磁盘命中延后后台查新，待锁定后再执行
	unlocked_single_paused bool // R350 P2：未锁定时取完 1 条完整行立即停下（无骨架、不写完整缓存），待锁定或停留补齐
	low_quota_paused       bool // R349 P1：低额度暂停标记
	low_quota_refilling    bool // R349 P1 / R350 P2：从 1 条暂停态静默补齐到 3 条期间保持 Pending=false 不出尾部骨架
	ranksPending           bool
	rankRetryOn            bool
	resume                 *specialistPlayerScanResume
}

// notifyChanLocked 返回当前轮次的通知 channel，必须在 target.mu 锁下调用。
func (s *specialistPlayerSlot) notifyChanLocked() <-chan struct{} {
	if s.notifyCh == nil {
		s.notifyCh = make(chan struct{})
	}
	return s.notifyCh
}

// broadcastLocked 在 target.mu 锁下关闭并轮换通知 channel，唤醒等待修订号推进的长轮询请求。
func (s *specialistPlayerSlot) broadcastLocked() {
	if s.notifyCh != nil {
		close(s.notifyCh)
		s.notifyCh = nil
	}
}

// specialistSameMatchupState 记录目标英雄/分路针对指定敌方英雄的后台同对位查找进度。
type specialistSameMatchupState struct {
	enemyChampionID int64
	running         bool
	done            bool
	waitUntil       time.Time
	resumeTimer     *time.Timer
	fetchedTotal    int
	fetchedByPlayer map[int]int
	opggChecked     map[int]bool
	opggSummaries   map[int][]specialistOPGGMatchSummary
	probedMatches   map[int]map[string]bool
}

type specialistTargetState struct {
	mu                sync.Mutex
	key               string
	championID        int64
	championSlug      string
	championName      string
	position          string
	activeEnemy       int64
	active_player_idx int
	active_locked     bool
	sameMatchup       map[int64]*specialistSameMatchupState
	boardFullPlayers  []championTopPlayer

	boardLoaded      bool
	boardExpires     time.Time
	boardLookup      specialistLeaderboardLookup
	players          []*specialistPlayerSlot
	exhaustedPlayers map[string]bool // R345 P6：记录已扫完且无任何合格样本的候选选手，防止排行榜前 10 换人重复尝试
	detailReads      int             // R346 P4：本目标扫描周期内所有选手/换人合计已读取的非索引跳过详情数（上限 40）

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
	matchID            string
	championID         int64
	position           string
	opponentChampionID int64
	gameCreated        int64
	excluded           bool
}

type specialistRecentSummaryCacheEntry struct {
	expiresAt time.Time
	summaries []specialistMatchSummary
}

type specialist_ranked_ids_cache_entry struct {
	expires_at      time.Time
	requested_count int
	ids             []string
}

type specialistFailureTracker struct {
	mu        sync.Mutex
	timedOut  bool
	canceled  bool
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
		Index:                  index,
		PlayerName:             strings.TrimSpace(slot.meta.Name),
		TagLine:                strings.TrimSpace(slot.meta.Tagline),
		Region:                 riotRegionKR,
		Tier:                   tier,
		Division:               division,
		LeaguePoints:           strings.TrimSpace(slot.meta.LP),
		ChampionGames:          specialistGames(slot.meta.Games),
		State:                  state,
		Unlocked_single_paused: slot.unlocked_single_paused && slot.resume != nil,
	}
}

func (t *specialistTargetState) snapshotAllRunes() []gameplayRecommendationRune {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var all []gameplayRecommendationRune
	seenKey := make(map[string]struct{}, len(t.players)*specialistSameMatchupVisibleMaxRows)
	appendRows := func(rows []gameplayRecommendationRune) {
		for _, row := range cloneSpecialistRunes(rows) {
			if row.Key != "" {
				if _, exists := seenKey[row.Key]; exists {
					continue
				}
				seenKey[row.Key] = struct{}{}
			}
			all = append(all, row)
		}
	}
	for _, slot := range t.players {
		if len(slot.runes) > 0 {
			appendRows(slot.runes)
		}
		for _, smRows := range slot.sameMatchupRunes {
			if len(smRows) > 0 {
				appendRows(smRows)
			}
		}
	}
	return all
}

// mergedSlotRunesForEnemy 按敌方英雄过滤并合并单名选手的常规行与同对位补拉行：
//  1. enemyChampionID <= 0 时保持原顺序与原数量不变；
//  2. enemyChampionID > 0 时将同对位完整行（OpponentChampionID == enemyChampionID）按对局时间倒序置顶，
//     后接同位置常规行，再接异位回退行，单选手最多返回 specialistSameMatchupVisibleMaxRows（4）行，并返回同对位完整局数。
func mergedSlotRunesForEnemy(slot *specialistPlayerSlot, playerIndex int, enemyChampionID int64, targetPosition string) ([]gameplayRecommendationRune, int) {
	if slot == nil {
		return nil, 0
	}
	if enemyChampionID <= 0 {
		if len(slot.runes) == 0 {
			return nil, 0
		}
		rows := cloneSpecialistRunes(slot.runes)
		for i := range rows {
			rows[i].PlayerIndex = playerIndex
		}
		return rows, 0
	}
	// 先收集所有完整行并按 matchID 去重，优先保留常规扫描与同对位扫描中信息更完整的一份。
	type dedupRow struct {
		row gameplayRecommendationRune
	}
	ordered := make([]dedupRow, 0, len(slot.runes)+len(slot.sameMatchupRunes[enemyChampionID]))
	byMatch := make(map[string]int, len(slot.runes)+len(slot.sameMatchupRunes[enemyChampionID]))
	addRow := func(row gameplayRecommendationRune) {
		row.PlayerIndex = playerIndex
		dedupKey := strings.TrimSpace(row.runeMatchID)
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%s|%d|%d", row.Key, row.PlayedAt, row.OpponentChampionID)
		}
		if prevIdx, exists := byMatch[dedupKey]; exists {
			prev := ordered[prevIdx].row
			// 若已有记录缺段位或加点而新记录齐全，则用新记录补全展示信息。
			prevHasSkill := prev.Build != nil && len(prev.Build.SkillOrder) > 0
			newHasSkill := row.Build != nil && len(row.Build.SkillOrder) > 0
			if (!prevHasSkill && newHasSkill) || (strings.TrimSpace(prev.OpponentTier) == "" && strings.TrimSpace(row.OpponentTier) != "") {
				ordered[prevIdx].row = row
			}
			return
		}
		byMatch[dedupKey] = len(ordered)
		ordered = append(ordered, dedupRow{row: row})
	}
	for _, row := range cloneSpecialistRunes(slot.sameMatchupRunes[enemyChampionID]) {
		addRow(row)
	}
	for _, row := range cloneSpecialistRunes(slot.runes) {
		addRow(row)
	}
	if len(ordered) == 0 {
		return nil, 0
	}
	sameRows := make([]gameplayRecommendationRune, 0, len(ordered))
	otherRows := make([]gameplayRecommendationRune, 0, len(ordered))
	for _, item := range ordered {
		if item.row.OpponentChampionID == enemyChampionID {
			sameRows = append(sameRows, item.row)
		} else {
			otherRows = append(otherRows, item.row)
		}
	}
	// 同对位行按对局时间倒序；非同对位行保证同位置排在异位之前，各自按对局时间倒序排列。
	sort.SliceStable(sameRows, func(i, j int) bool {
		return sameRows[i].PlayedAt > sameRows[j].PlayedAt
	})
	canonicalTargetPos := canonicalSpecialistPosition(targetPosition)
	sort.SliceStable(otherRows, func(i, j int) bool {
		if canonicalTargetPos != "" {
			iOnRole := canonicalSpecialistPosition(otherRows[i].Position) == canonicalTargetPos
			jOnRole := canonicalSpecialistPosition(otherRows[j].Position) == canonicalTargetPos
			if iOnRole != jOnRole {
				return iOnRole
			}
		}
		return otherRows[i].PlayedAt > otherRows[j].PlayedAt
	})
	sameCount := len(sameRows)
	merged := make([]gameplayRecommendationRune, 0, min(specialistSameMatchupVisibleMaxRows, len(sameRows)+len(otherRows)))
	merged = append(merged, sameRows...)
	merged = append(merged, otherRows...)
	if len(merged) > specialistSameMatchupVisibleMaxRows {
		merged = merged[:specialistSameMatchupVisibleMaxRows]
	}
	return merged, sameCount
}

func (t *specialistTargetState) snapshotLocked(playerIndex int, now time.Time) specialistRunesResult {
	return t.snapshotForEnemyLocked(playerIndex, now, 0)
}

// isSameMatchupPendingLocked 判断目标在指定敌方英雄下的同对位深扫是否仍在运行或等待额度自动恢复。
func (t *specialistTargetState) isSameMatchupPendingLocked(enemyChampionID int64, now time.Time) bool {
	if t == nil || enemyChampionID <= 0 || t.retired {
		return false
	}
	sm := t.sameMatchup[enemyChampionID]
	if sm == nil || sm.done {
		return false
	}
	if sm.running {
		return true
	}
	return !sm.waitUntil.IsZero() && now.Before(sm.waitUntil)
}

func (t *specialistTargetState) reserveTargetDetailBudgetLocked(want int) int {
	rem := specialistTargetSwapDetailCap - t.detailReads
	if rem <= 0 || want <= 0 {
		return 0
	}
	granted := min(want, rem)
	t.detailReads += granted
	return granted
}

func (t *specialistTargetState) releaseTargetDetailBudgetLocked(n int) {
	if n <= 0 {
		return
	}
	t.detailReads -= n
	if t.detailReads < 0 {
		t.detailReads = 0
	}
}

func (t *specialistTargetState) snapshotForEnemyLocked(playerIndex int, now time.Time, enemyChampionID int64) specialistRunesResult {
	players := make([]specialistPlayerView, 0, len(t.players))
	runes := make([]gameplayRecommendationRune, 0, len(t.players)*specialistSameMatchupVisibleMaxRows)
	anyRanksPending := false
	capExhausted := t.detailReads >= specialistTargetSwapDetailCap
	selectedRowCount := 0
	for idx, slot := range t.players {
		rows, sameCount := mergedSlotRunesForEnemy(slot, idx, enemyChampionID, t.position)
		if idx == playerIndex {
			selectedRowCount = len(rows)
		}
		// R346 P4：达到上限仍无合格对局的空选手从展示页签中剔除；全目标 40 场上限触顶时，未扫描且无样本的选手也不再展示空页签。
		if slot.state == specialistPlayerStateEmpty && len(rows) == 0 {
			continue
		}
		if capExhausted && slot.state == specialistPlayerStateIdle && slot.flight == nil && len(rows) == 0 {
			continue
		}
		view := specialistPlayerViewFromSlot(idx, slot)
		if enemyChampionID > 0 && sameCount > 0 {
			view.HasSameMatchup = true
			view.SameMatchupCount = sameCount
		}
		players = append(players, view)
		if len(rows) > 0 {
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
	res.Revision = slot.revision
	switch slot.state {
	case specialistPlayerStateScanning:
		if slot.low_quota_refilling && selectedRowCount > 0 {
			res.Pending = false
			res.BackgroundPending = true
		} else {
			res.Pending = true
		}
	case specialistPlayerStateWaiting:
		// R347 P5 / R349 P1：选手处于额度等待或低额度单条暂停态且已有 >=1 条合格行时，顶层 Pending=false 不触发尾部骨架，
		// 改由 BackgroundPending=true 通知前端静默等待额度恢复或锁定后补齐；0 行时仍保持 Pending=true。
		if selectedRowCount > 0 {
			res.Pending = false
			res.BackgroundPending = true
		} else {
			res.Pending = true
		}
		if now.Before(slot.waitUntil) {
			res.WaitSeconds = max(1, int(math.Ceil(slot.waitUntil.Sub(now).Seconds())))
		} else {
			res.WaitSeconds = 1
		}
		if slot.low_quota_paused && selectedRowCount > 0 {
			res.Outcome = specialistOutcomeSuccess
		} else {
			res.Outcome = specialistOutcomeRateLimited
		}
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
	if slot.diskRefreshRunning || slot.low_quota_refilling {
		res.BackgroundPending = true
	}
	res.Unlocked_single_paused = slot.unlocked_single_paused && slot.resume != nil
	// R345 P6 + R346 P4：拆分「当前玩家自身还在加载 (Pending)」与「后台同对位/异位补齐同位置仍在查找 (SameMatchupPending)」两个状态；
	// 所选玩家自身已 ready（含异位秒出后后台继续找同位置）/empty/failed 时 Pending 必须为 false，绝不让前端出现尾部骨架屏。
	res.SameMatchupPending = (enemyChampionID > 0 && t.isSameMatchupPendingLocked(enemyChampionID, now)) || slot.offRoleRefining
	return res
}

func specialistPlayerIdentityKey(meta championTopPlayer) string {
	return strings.ToLower(strings.TrimSpace(meta.Name) + "#" + strings.TrimSpace(meta.Tagline))
}

// pickReplacementCandidateLocked 从排行榜前 10 候选中挑选下一位尚未展示且尚未耗尽样本的选手，
// 供当前槽位在 50 场同位置与任意位置回退均无样本时自动顶替，避免展示列表出现空页签。
func (t *specialistTargetState) pickReplacementCandidateLocked(excludeSlotIdx int) (championTopPlayer, bool) {
	if t == nil || len(t.boardFullPlayers) == 0 {
		return championTopPlayer{}, false
	}
	used := make(map[string]bool, len(t.players)+len(t.exhaustedPlayers))
	for k, v := range t.exhaustedPlayers {
		if v {
			used[k] = true
		}
	}
	for idx, s := range t.players {
		if idx == excludeSlotIdx || s == nil {
			continue
		}
		if key := specialistPlayerIdentityKey(s.meta); key != "#" {
			used[key] = true
		}
	}
	limit := min(specialistLeaderboardRowLimit, len(t.boardFullPlayers))
	for i := 0; i < limit; i++ {
		cand := t.boardFullPlayers[i]
		if strings.TrimSpace(cand.Name) == "" || strings.TrimSpace(cand.Tagline) == "" {
			continue
		}
		key := specialistPlayerIdentityKey(cand)
		if used[key] {
			continue
		}
		return cand, true
	}
	return championTopPlayer{}, false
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
	for _, sm := range t.sameMatchup {
		if sm == nil {
			continue
		}
		if sm.resumeTimer != nil {
			sm.resumeTimer.Stop()
			sm.resumeTimer = nil
		}
		sm.running = false
	}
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

// is_strictly_active_specialist_target 要求目标当前确实是正在查看的活跃英雄（空字符串代表已离开/已关闭，不自动续扫）。
func (p *riotProvider) is_strictly_active_specialist_target(key string) bool {
	if p == nil || p.specialistClosed.Load() || key == "" {
		return false
	}
	p.specialistActiveMu.Lock()
	defer p.specialistActiveMu.Unlock()
	return p.specialistActiveKey == key
}

// cancel_other_champion_specialist_targets 在预选悬停切换到新英雄（含 warmOnly）时，立即停止已离开英雄的在途请求与自动续扫。
func (p *riotProvider) cancel_other_champion_specialist_targets(champion_id int64) {
	if p == nil || champion_id <= 0 {
		return
	}
	prefix := strconv.FormatInt(champion_id, 10) + "|"
	var prev_key string
	p.specialistActiveMu.Lock()
	if p.specialistActiveKey != "" && !strings.HasPrefix(p.specialistActiveKey, prefix) {
		prev_key = p.specialistActiveKey
		p.specialistActiveKey = ""
	}
	p.specialistActiveMu.Unlock()
	if prev_key == "" {
		return
	}
	p.specialistMu.Lock()
	prev_target := p.specialistTargets[prev_key]
	p.specialistMu.Unlock()
	if prev_target != nil {
		prev_target.mu.Lock()
		prev_target.cancelPendingLocked()
		prev_target.mu.Unlock()
	}
}

// closeSpecialistState 统一停止所有绝活哥自动续扫定时器、后台预取与在途扫描，供程序退出时调用。
func (p *riotProvider) closeSpecialistState() {
	if p == nil {
		return
	}
	p.specialistClosed.Store(true)
	p.stopSpecialistIdlePrewarm()
	specialistFirstTimelineWaitOverrides.Delete(p)
	specialistOPGGPreScreenHooks.Delete(p)
	clearSpecialistOPGGPreScreenCache(p)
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

	var wait_dones []chan struct{}
	for _, target := range targets {
		target.mu.Lock()
		target.cancelPendingLocked()
		for _, slot := range target.players {
			if slot.flight != nil && slot.flight.done != nil {
				wait_dones = append(wait_dones, slot.flight.done)
			}
			slot.broadcastLocked()
		}
		target.mu.Unlock()
	}
	for _, done_ch := range wait_dones {
		select {
		case <-done_ch:
		case <-time.After(300 * time.Millisecond):
		}
	}
	p.specialistBoards.rowsDiskMu.Lock()
	rows_store := p.specialistBoards.rowsDisk
	p.specialistBoards.rowsDiskMu.Unlock()
	if rows_store != nil {
		rows_store.mu.Lock()
		rows_store.mu.Unlock()
	}
	riotUserKeys.mu.Lock()
	bg_probe_done := riotUserKeys.probe_done
	riotUserKeys.mu.Unlock()
	if bg_probe_done != nil {
		select {
		case <-bg_probe_done:
		case <-time.After(3500 * time.Millisecond):
		}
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
	dwell_refill := query.Get("refill") == "1" || strings.EqualFold(strings.TrimSpace(query.Get("refill")), "true")
	var enemyChampionID int64
	if rawEnemy := strings.TrimSpace(query.Get("enemy")); rawEnemy != "" {
		// 可选对位敌方英雄 ID：正整数生效，<=0 或非法值忽略为 0，绝不阻断常规推荐。
		if parsedEnemy, parseErr := strconv.ParseInt(rawEnemy, 10, 64); parseErr == nil && parsedEnemy > 0 && parsedEnemy <= 1000000 {
			enemyChampionID = parsedEnemy
		}
	}
	hasLocked := false
	locked := true
	if rawLocked := strings.TrimSpace(query.Get("locked")); rawLocked != "" {
		// 省略 locked 参数时保持旧行为（视同 locked=true）；显式传 0/false 时进入未锁定轻扫模式。
		hasLocked = true
		if rawLocked == "0" || strings.EqualFold(rawLocked, "false") {
			locked = false
		}
	}
	var sinceRevision int64
	hasSince := false
	if rawSince := strings.TrimSpace(query.Get("since")); rawSince != "" {
		parsedSince, parseErr := strconv.ParseInt(rawSince, 10, 64)
		if parseErr != nil || parsedSince < 0 {
			http.Error(w, "推荐修订号无效", http.StatusBadRequest)
			return
		}
		sinceRevision = parsedSince
		hasSince = true
	}
	provider := a.championDataProvider()
	started := time.Now()
	progressive := query.Get("progressive") == "1"
	complete := query.Get("complete") == "1"
	warmOnly := query.Get("warmOnly") == "1" || strings.EqualFold(strings.TrimSpace(query.Get("warmOnly")), "true")
	autoPosition := (progressive || warmOnly) && query.Get("resolvePosition") == "1"
	recordHandler := func(outcome, reason string) {
		if provider.diag != nil {
			provider.diag(map[string]any{"event": "specialist_runes_handler", "champion_id": championID, "position": canonicalSpecialistPosition(position), "outcome": outcome, "reason": reason,
				"duration_ms": time.Since(started).Milliseconds(), "progressive": progressive, "warm_only": warmOnly, "resolve_position": autoPosition, "player": playerIndex, "retry": retry, "enemy": enemyChampionID, "locked": locked})
		}
	}
	// 前台绝活哥请求（含 warmOnly 预选预热）到达时立即暂停常用英雄闲置预热，让路前台连接池。
	a.pauseSpecialistIdlePrewarm(true)
	if !riotKeyConfigured() || a.riot == nil {
		recordHandler("skipped", "riot-key-missing")
		payload := map[string]any{"reason": "riot-key-missing", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)}
		if warmOnly {
			payload["warmOnly"] = true
		}
		respondJSON(w, payload)
		return
	}
	if !warmOnly && riotActiveKeyInvalid() {
		recordHandler("skipped", "riot-key-invalid")
		respondJSON(w, map[string]any{"reason": "riot-key-invalid", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)})
		return
	}
	if !warmOnly && riotKeySource() == "relay" {
		if _, err := a.riot.relayOrigin(r.Context()); err != nil {
			if errors.Is(r.Context().Err(), context.Canceled) {
				recordHandler("canceled", string(specialistOutcomeCanceled))
				respondJSON(w, map[string]any{"reason": string(specialistOutcomeCanceled), "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)})
				return
			}
			recordHandler("skipped", "riot-relay-unavailable")
			respondJSON(w, map[string]any{"reason": "riot-relay-unavailable", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)})
			return
		}
	}
	if errors.Is(r.Context().Err(), context.Canceled) {
		if !locked && !warmOnly {
			a.riot.stopUnlockedSpecialistFlightIfOrphaned(championID, position, playerIndex)
		}
		recordHandler("canceled", string(specialistOutcomeCanceled))
		payload := map[string]any{"reason": string(specialistOutcomeCanceled), "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)}
		if warmOnly {
			payload["warmOnly"] = true
		}
		respondJSON(w, payload)
		return
	}
	recordHandler("accepted", "")
	ctx, cancel := context.WithTimeout(r.Context(), specialistRuneRequestTimeout)
	defer cancel()
	metadata, err := provider.championMetadataByID(ctx, int(championID))
	if err != nil {
		if errors.Is(r.Context().Err(), context.Canceled) {
			if !locked && !warmOnly {
				a.riot.stopUnlockedSpecialistFlightIfOrphaned(championID, position, playerIndex)
			}
			recordHandler("canceled", string(specialistOutcomeCanceled))
			payload := map[string]any{"reason": string(specialistOutcomeCanceled), "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)}
			if warmOnly {
				payload["warmOnly"] = true
			}
			respondJSON(w, payload)
			return
		}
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
			if candidate != "" && !warmOnly {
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
			if errors.Is(r.Context().Err(), context.Canceled) {
				recordHandler("canceled", string(specialistOutcomeCanceled))
				payload := map[string]any{"reason": string(specialistOutcomeCanceled), "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)}
				if warmOnly {
					payload["warmOnly"] = true
				}
				respondJSON(w, payload)
				return
			}
			recordHandler("failed", "position-source-unavailable")
			respondJSON(w, map[string]any{"reason": "position-source-unavailable", "runes": []gameplayRecommendationRune{}, "players": []specialistPlayerView{}, "pending": false, "waitSeconds": 0, "revision": int64(0)})
			return
		}
		position, _, err = resolveGameplayRecommendationPosition(position, positions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	// R338 P1：warmOnly=1 轻量预热仅拉取/复用 OP.GG 专家榜名单并返回 players，
	// 绝对发 0 次 Riot API 请求，不启动扫描或后台预取，请求取消时若无其他等待者立即中断上游 HTTP 请求。
	if warmOnly {
		a.riot.cancel_other_champion_specialist_targets(championID)
		allPlayers, _ := a.riot.specialistLeaderboard(ctx, metadata.Slug, position, false)
		if errors.Is(r.Context().Err(), context.Canceled) {
			recordHandler("canceled", string(specialistOutcomeCanceled))
			respondJSON(w, map[string]any{
				"players":     []specialistPlayerView{},
				"runes":       []gameplayRecommendationRune{},
				"position":    position,
				"pending":     false,
				"warmOnly":    true,
				"waitSeconds": 0,
				"reason":      string(specialistOutcomeCanceled),
				"revision":    int64(0),
			})
			return
		}
		maxBoardPlayers := specialistRunePlayerLimit
		if locked && enemyChampionID > 0 {
			maxBoardPlayers = specialistSameMatchupCandidateLimit
		}
		limit := min(maxBoardPlayers, len(allPlayers))
		players := make([]specialistPlayerView, 0, limit)
		for i := 0; i < limit; i++ {
			meta := allPlayers[i]
			tier, division := specialistTier(meta.Tier)
			players = append(players, specialistPlayerView{
				Index:         i,
				PlayerName:    strings.TrimSpace(meta.Name),
				TagLine:       strings.TrimSpace(meta.Tagline),
				Region:        riotRegionKR,
				Tier:          tier,
				Division:      division,
				LeaguePoints:  strings.TrimSpace(meta.LP),
				ChampionGames: specialistGames(meta.Games),
				State:         specialistPlayerStateIdle,
			})
		}
		outcomeLabel := "ready"
		if len(players) == 0 {
			outcomeLabel = "empty"
		}
		recordHandler(outcomeLabel, "")
		respondJSON(w, map[string]any{
			"players":     players,
			"runes":       []gameplayRecommendationRune{},
			"position":    position,
			"pending":     false,
			"warmOnly":    true,
			"waitSeconds": 0,
			"reason":      "",
			"revision":    int64(0),
		})
		return
	}
	res := a.riot.requestSpecialistRunesWithOptions(ctx, championID, metadata.Slug, metadata.NameZH, position, specialistRunesRequestOptions{
		PlayerIndex:     playerIndex,
		Progressive:     progressive,
		Complete:        complete,
		Retry:           retry,
		HasSince:        hasSince,
		Since:           sinceRevision,
		StartedAt:       started,
		EnemyChampionID: enemyChampionID,
		HasLocked:       hasLocked,
		Locked:          locked,
		dwell_refill:    dwell_refill,
	})
	a.riot.attachReadySpecialistStarters(res.Runes)
	if res.Runes == nil {
		res.Runes = []gameplayRecommendationRune{}
	}
	if res.Players == nil {
		res.Players = []specialistPlayerView{}
	}
	// R338 P1：请求自身被客户端主动取消（r.Context().Err() == context.Canceled）时，一律判定为 canceled，绝不误报 upstream-timeout。
	reqCanceled := errors.Is(r.Context().Err(), context.Canceled) || res.Outcome == specialistOutcomeCanceled
	if progressive {
		if reqCanceled && len(res.Runes) == 0 {
			recordHandler("canceled", string(specialistOutcomeCanceled))
			respondJSON(w, map[string]any{
				"players":     res.Players,
				"runes":       res.Runes,
				"position":    position,
				"pending":     false,
				"waitSeconds": 0,
				"reason":      string(specialistOutcomeCanceled),
				"revision":    res.Revision,
			})
			return
		}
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
			// 当前选中选手无数据（但别的选手有行），按实际槽位 Index 匹配失败态或已剔除的空态带出 reason。
			selectedFound := false
			for _, pv := range res.Players {
				if pv.Index == playerIndex {
					selectedFound = true
					if pv.State == specialistPlayerStateFailed || pv.State == specialistPlayerStateEmpty {
						reason = string(res.Outcome)
					}
					break
				}
			}
			if !selectedFound && res.Outcome == specialistOutcomeNoPositionSample {
				reason = string(res.Outcome)
			}
		}
		if res.WaitSeconds > 0 {
			// 等待额度恢复期间保持骨架，不显示错误。
			reason = ""
		}
		outcomeLabel := "ready"
		if reqCanceled {
			outcomeLabel = "canceled"
			if reason == string(specialistOutcomeTimeout) {
				reason = string(specialistOutcomeCanceled)
			}
		} else if res.Pending || res.WaitSeconds > 0 {
			outcomeLabel = "pending"
		} else if len(res.Runes) == 0 {
			outcomeLabel = "empty"
		}
		recordHandler(outcomeLabel, reason)
		payload := map[string]any{
			"players":     res.Players,
			"runes":       decorateSpecialistRuneResponseItems(res.Runes, position),
			"position":    position,
			"pending":     res.Pending,
			"waitSeconds": res.WaitSeconds,
			"reason":      reason,
			"revision":    res.Revision,
		}
		if res.BackgroundPending {
			payload["backgroundPending"] = true
		}
		if res.SameMatchupPending {
			payload["sameMatchupPending"] = true
		}
		if res.Unlocked_single_paused {
			payload["unlockedSinglePaused"] = true
		}
		if res.RanksPending {
			payload["ranksPending"] = true
		}
		respondJSON(w, payload)
		return
	}
	if len(res.Runes) == 0 {
		reason := string(res.Outcome)
		if reqCanceled {
			reason = string(specialistOutcomeCanceled)
			recordHandler("canceled", reason)
			respondJSON(w, map[string]any{"reason": reason, "runes": []specialistRuneResponseItem{}, "position": position, "players": res.Players, "waitSeconds": 0, "revision": res.Revision})
			return
		}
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
		respondJSON(w, map[string]any{"reason": reason, "runes": []specialistRuneResponseItem{}, "position": position, "players": res.Players, "waitSeconds": 0, "revision": res.Revision})
		return
	}
	respondJSON(w, decorateSpecialistRuneResponseItems(res.Runes, position))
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
	if opts.StartedAt.IsZero() {
		opts.StartedAt = now
	}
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

	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			if !opts.isLocked() {
				p.stopUnlockedSpecialistFlightIfOrphaned(championID, position, opts.PlayerIndex)
			}
			// 主动取消（前端切英雄/切页断开）绝不写负缓存，也不判 upstream-timeout。
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeCanceled,
			}
		}
		if !opts.Progressive {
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
	}

	target := p.getOrCreateSpecialistTarget(key, championID, championSlug, championName, position)
	locked := opts.isLocked()
	enemyID := opts.EnemyChampionID
	maxBoardPlayers := specialistRunePlayerLimit
	if locked && enemyID > 0 {
		// 已锁定且已知对位敌方英雄时，将候选榜单扩展至前 5 名以覆盖同对位扩展查找。
		maxBoardPlayers = specialistSameMatchupCandidateLimit
	}

	// 第一步：确保榜单已加载（名单一到即可展示所有选手页签）。
	leaderboardMS, err := p.ensureSpecialistLeaderboard(ctx, target, opts.Retry, maxBoardPlayers)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			if !locked {
				p.stopUnlockedSpecialistFlightIfOrphaned(championID, position, opts.PlayerIndex)
			}
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeCanceled,
			}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeTimeout,
			}
		}
	}

	// 有限循环：处理 abandoned flight 等待结束重判、后台提升衔接以及排行榜前 10 自动换人顶替。
	for attempt := 0; attempt < specialistLeaderboardRowLimit+4; attempt++ {
		if p.specialistClosed.Load() {
			return specialistRunesResult{
				Players: []specialistPlayerView{},
				Runes:   []gameplayRecommendationRune{},
				Outcome: specialistOutcomeError,
			}
		}
		target.mu.Lock()
		if len(target.players) == 0 {
			res := target.snapshotForEnemyLocked(opts.PlayerIndex, p.nowTime(), enemyID)
			target.mu.Unlock()
			return res
		}
		if locked && enemyID > 0 {
			target.activeEnemy = enemyID
		}
		playerIndex := opts.PlayerIndex
		if playerIndex < 0 {
			playerIndex = 0
		}
		if playerIndex >= len(target.players) {
			res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
			target.mu.Unlock()
			p.attachReadySpecialistStarters(res.Runes)
			return res
		}

		// R349 P1：切换选手页签后，记录当前正在看的选手，并立即取消该英雄下其他已离开选手页签尚未结束的前台扫描。
		prev_active_player := target.active_player_idx
		target.active_player_idx = playerIndex
		target.active_locked = locked
		var other_cancels []context.CancelFunc
		if prev_active_player != playerIndex {
			for idx, other_slot := range target.players {
				if idx == playerIndex || other_slot == nil || other_slot.flight == nil || other_slot.flight.abandoned {
					continue
				}
				if !other_slot.flight.background.Load() && other_slot.flight.waiters == 0 && other_slot.flight.cancel != nil {
					other_slot.flight.abandoned = true
					other_slot.flight.stopAfterBatch.Store(true)
					other_cancels = append(other_cancels, other_slot.flight.cancel)
				}
			}
		}
		for _, cancel_fn := range other_cancels {
			cancel_fn()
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
				res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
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
				res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
				target.mu.Unlock()
				p.attachReadySpecialistStarters(res.Runes)
				if len(res.Runes) == 0 {
					if errors.Is(ctx.Err(), context.Canceled) {
						res.Pending = false
						res.Outcome = specialistOutcomeCanceled
					} else if !opts.Progressive {
						res.Pending = false
						if res.Outcome == "" {
							res.Outcome = specialistOutcomeTimeout
						}
					}
				}
				return res
			}
		}

		if slot.flight != nil {
			// 同一目标同一选手进行中的扫描/重试合并成一次；若原为后台预取，原子提升为前台策略。
			slot.flight.background.Store(false)
			if locked {
				// 从未锁定轻扫升级到已锁定完整模式时，同步开启完整扫描、预取与同对位能力。
				slot.flight.locked.Store(true)
				if enemyID > 0 {
					slot.flight.enemyChampionID.Store(enemyID)
				}
			} else if opts.dwell_refill && !slot.flight.dwell_refill.Load() {
				best_avail_rem, _ := p.max_available_specialist_quota(p.clusterHost(), now)
				if best_avail_rem >= specialist_dwell_refill_min_quota {
					slot.flight.dwell_refill.Store(true)
				}
			}
			if opts.Progressive && !opts.Complete {
				slot.flight.keepAlive = true
			}
			waitFlight = slot.flight
		} else {
			// R347 P4 + R350 P2：首次命中空闲槽位时优先读取本地磁盘持久化行缓存（按 英雄+分路+选手）；
			// 已锁定时命中后后台静默查新，未锁定时直接展示且不在后台刷新（待锁定后再查新与预取）。
			if !opts.Retry && slot.state == specialistPlayerStateIdle && len(slot.runes) == 0 {
				pKey := specialistPlayerIdentityKey(slot.meta)
				if diskSnap, ok := p.readSpecialistRowsDisk(championID, position, pKey, now); ok && len(diskSnap.Rows) > 0 {
					restored := cloneSpecialistRunes(diskSnap.Rows)
					for i := range restored {
						restored[i].PlayerIndex = playerIndex
						restored[i].TimelineSettled = true
						if strings.TrimSpace(restored[i].Key) == "" {
							restored[i].Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+i)
						}
					}
					slot.runes = restored
					if diskSnap.PUUID != "" {
						slot.puuid = diskSnap.PUUID
					}
					slot.state = specialistPlayerStateReady
					slot.outcome = specialistOutcomeSuccess
					slot.waitUntil = time.Time{}
					slot.ranksPending = diskSnap.RanksPending
					ttl := specialistRuneCacheTTL
					if len(restored) < specialistRunePerPlayerMax {
						ttl = specialistRunePartialCacheTTL
					}
					if slot.ranksPending {
						ttl = min(ttl, specialistRuneMissingRankTTL)
					}
					slot.expiresAt = now.Add(ttl)
					slot.revision++
					if slot.firstRowAt.IsZero() {
						slot.firstRowAt = now
					}
					if locked {
						slot.disk_refresh_deferred = false
						p.startSpecialistDiskRefreshLocked(target, playerIndex, slot, locked, enemyID)
						if slot.ranksPending {
							p.triggerMissingRanksRetryLocked(target, playerIndex, slot)
						}
						p.maybeStartSpecialistBackgroundPrefetchLocked(target)
						if enemyID > 0 {
							p.maybeStartSpecialistSameMatchupScanLocked(target, enemyID, playerIndex)
						}
					} else {
						slot.disk_refresh_deferred = true
					}
					res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
					target.mu.Unlock()
					doneNow := p.nowTime()
					firstMS := max(0, doneNow.Sub(opts.StartedAt).Milliseconds())
					p.recordSpecialistDiagnostic(map[string]any{
						"event":             "specialist_runes_done",
						"champion_id":       championID,
						"position":          position,
						"player_index":      playerIndex,
						"runes_returned":    len(restored),
						"outcome":           specialistOutcomeSuccess,
						"duration_ms":       firstMS,
						"first_row_ms":      firstMS,
						"total_ms":          firstMS,
						"leaderboard_ms":    leaderboardMS,
						"account_ms":        int64(0),
						"ids_ms":            int64(0),
						"first_detail_ms":   int64(0),
						"first_timeline_ms": int64(0),
						"disk_hit":          true,
					})
					p.attachReadySpecialistStarters(res.Runes)
					return res
				}
			}

			needScan := false
			clearResume := false
			allow_dwell_refill := false
			switch slot.state {
			case specialistPlayerStateReady:
				if slot.unlocked_single_paused && slot.resume != nil {
					if locked {
						needScan = true
					} else if opts.dwell_refill {
						best_avail_rem, _ := p.max_available_specialist_quota(p.clusterHost(), now)
						if best_avail_rem >= specialist_dwell_refill_min_quota {
							needScan = true
							allow_dwell_refill = true
						}
					} else if now.After(slot.expiresAt) {
						needScan = true
						clearResume = true
					}
				} else if now.After(slot.expiresAt) {
					needScan = true
					clearResume = true
				} else if opts.Retry && (len(slot.runes) == 0 || slot.ranksPending) {
					needScan = true
					clearResume = true
				} else {
					if locked && slot.disk_refresh_deferred {
						slot.disk_refresh_deferred = false
						p.startSpecialistDiskRefreshLocked(target, playerIndex, slot, locked, enemyID)
					}
					if slot.ranksPending && (locked || !slot.disk_refresh_deferred) {
						p.triggerMissingRanksRetryLocked(target, playerIndex, slot)
					}
				}
			case specialistPlayerStateEmpty, specialistPlayerStateFailed:
				if opts.Retry || now.After(slot.expiresAt) {
					needScan = true
					clearResume = true
				}
			case specialistPlayerStateWaiting:
				best_avail_rem, _ := p.max_available_specialist_quota(p.clusterHost(), now)
				if opts.Retry || !now.Before(slot.waitUntil) || (slot.low_quota_paused && (locked || (opts.dwell_refill && best_avail_rem >= specialist_dwell_refill_min_quota))) {
					needScan = true
					allow_dwell_refill = !locked && opts.dwell_refill
				} else {
					p.scheduleSpecialistAutoResumeLocked(target, slot.waitUntil)
				}
			default:
				needScan = true
			}

			if needScan {
				if p.specialistClosed.Load() {
					res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
					target.mu.Unlock()
					p.attachReadySpecialistStarters(res.Runes)
					return res
				}
				was_paused_with_rows := (slot.low_quota_paused || slot.unlocked_single_paused) && len(slot.runes) > 0 && !clearResume
				slot.low_quota_paused = false
				slot.unlocked_single_paused = false
				if clearResume {
					slot.resume = nil
					slot.firstRowAt = time.Time{}
				}
				activeCtx := target.ensureActiveContextLocked()
				scanCtx, scanCancel := context.WithCancel(activeCtx)
				flight := &specialistPlayerFlight{
					done:             make(chan struct{}),
					isRetry:          opts.Retry,
					keepAlive:        opts.Progressive && !opts.Complete,
					cancel:           scanCancel,
					requestStartedAt: opts.StartedAt,
					leaderboardMS:    leaderboardMS,
				}
				flight.background.Store(false)
				flight.locked.Store(locked)
				flight.dwell_refill.Store(allow_dwell_refill)
				if locked && enemyID > 0 {
					flight.enemyChampionID.Store(enemyID)
				}
				slot.flight = flight
				slot.state = specialistPlayerStateScanning
				slot.offRoleRefining = false
				slot.low_quota_refilling = was_paused_with_rows
				slot.waitUntil = time.Time{}
				if opts.Retry {
					slot.expiresAt = time.Time{}
					slot.outcome = specialistOutcomeSuccess
					// 手动重试时重置本目标换人详情额度与耗尽名单，允许用户发起新一轮查找。
					target.detailReads = 0
					target.exhaustedPlayers = nil
				}
				waitFlight = flight
				goSafe("specialist-player-scan", func() {
					defer scanCancel()
					p.runSpecialistPlayerScan(scanCtx, target, playerIndex, flight)
				})
			} else if slot.state == specialistPlayerStateReady && locked {
				// 仅在已锁定完整模式下才后台预取其他选手；未锁定轻扫绝不启动后台预取。
				p.maybeStartSpecialistBackgroundPrefetchLocked(target)
			}
		}

		// 仅在已锁定且指定敌方英雄时异步启动同对位扩展查找通道，绝不阻塞首屏第一行返回。
		if locked && enemyID > 0 {
			p.maybeStartSpecialistSameMatchupScanLocked(target, enemyID, playerIndex)
		}

		// progressive 且未要求 complete：名单一到（或当前已在扫/等额度）立刻返回快照。
		if opts.Progressive && !opts.Complete {
			res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
			target.mu.Unlock()
			p.attachReadySpecialistStarters(res.Runes)
			return res
		}
		bgWaitPending := (locked && enemyID > 0 && target.isSameMatchupPendingLocked(enemyID, p.nowTime())) || slot.offRoleRefining || slot.diskRefreshRunning || slot.low_quota_refilling
		// complete=1 且带 since：若当前修订号已大于 since，或既无在途常规扫描也无在途后台补齐/查新，立即返回快照。
		if opts.Complete && opts.HasSince && (slot.revision > opts.Since || (waitFlight == nil && !bgWaitPending)) {
			res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
			target.mu.Unlock()
			p.attachReadySpecialistStarters(res.Runes)
			return res
		}
		var notifyCh <-chan struct{}
		if waitFlight != nil {
			waitFlight.waiters++
			if opts.Complete && opts.HasSince {
				notifyCh = slot.notifyChanLocked()
			}
		} else if opts.Complete && opts.HasSince && bgWaitPending {
			notifyCh = slot.notifyChanLocked()
		}
		target.mu.Unlock()

		// 常规扫描已结束但同对位深扫/异位补齐/磁盘查新仍在跑时，长轮询等待 slot.notifyCh 唤醒直至新行产出或后台收敛，避免空转。
		if waitFlight == nil && opts.Complete && opts.HasSince && bgWaitPending {
			for {
				select {
				case <-notifyCh:
					target.mu.Lock()
					stillBgPending := (locked && enemyID > 0 && target.isSameMatchupPendingLocked(enemyID, p.nowTime())) || slot.offRoleRefining || slot.diskRefreshRunning || slot.low_quota_refilling
					if slot.revision > opts.Since || !stillBgPending {
						res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
						target.mu.Unlock()
						p.attachReadySpecialistStarters(res.Runes)
						return res
					}
					notifyCh = slot.notifyChanLocked()
					target.mu.Unlock()
				case <-ctx.Done():
					target.mu.Lock()
					res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
					target.mu.Unlock()
					p.attachReadySpecialistStarters(res.Runes)
					if len(res.Runes) == 0 && errors.Is(ctx.Err(), context.Canceled) {
						res.Pending = false
						res.Outcome = specialistOutcomeCanceled
					}
					return res
				}
			}
		}

		// 非 progressive 或 complete=1：
		// - 带 since 的长轮询监听 notifyCh，在修订号变大时正常换轮返回（不触发 abandoned/cancel）；
		// - 当请求因 ctx.Done() 取消且 waiters 归零时：非 keepAlive 或未锁定轻扫（locked==false）均立即止损取消共享扫描。
		if waitFlight != nil {
			if opts.Complete && opts.HasSince {
				continued := false
				for {
					select {
					case <-notifyCh:
						target.mu.Lock()
						if slot.revision > opts.Since {
							// 正常换轮：仅递减 waiters 并返回当前快照，不取消共享扫描、不置 abandoned。
							if waitFlight.waiters > 0 {
								waitFlight.waiters--
							}
							res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
							target.mu.Unlock()
							p.attachReadySpecialistStarters(res.Runes)
							return res
						}
						if slot.flight != waitFlight {
							if waitFlight.waiters > 0 {
								waitFlight.waiters--
							}
							continued = waitFlight.continuedTo != nil
							target.mu.Unlock()
							break
						}
						notifyCh = slot.notifyChanLocked()
						target.mu.Unlock()
						continue
					case <-waitFlight.done:
						target.mu.Lock()
						if waitFlight.waiters > 0 {
							waitFlight.waiters--
						}
						continued = waitFlight.continuedTo != nil
						target.mu.Unlock()
					case <-ctx.Done():
						shouldCancel := false
						target.mu.Lock()
						if waitFlight.waiters > 0 {
							waitFlight.waiters--
						}
						stopUnlocked := !waitFlight.locked.Load() && waitFlight.waiters == 0
						if ((waitFlight.waiters == 0 && !waitFlight.keepAlive) || stopUnlocked) && !waitFlight.abandoned && waitFlight.cancel != nil {
							waitFlight.abandoned = true
							if stopUnlocked {
								waitFlight.stopAfterBatch.Store(true)
							}
							shouldCancel = true
						}
						target.mu.Unlock()
						if shouldCancel {
							waitFlight.cancel()
							if !opts.Progressive {
								select {
								case <-waitFlight.done:
								case <-time.After(specialistOpponentRankSoftWait + 150*time.Millisecond):
								}
							}
						}
						target.mu.Lock()
						res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
						target.mu.Unlock()
						p.attachReadySpecialistStarters(res.Runes)
						if len(res.Runes) == 0 {
							if errors.Is(ctx.Err(), context.Canceled) {
								res.Pending = false
								res.Outcome = specialistOutcomeCanceled
							} else if !opts.Progressive {
								res.Pending = false
								if res.Outcome == "" {
									res.Outcome = specialistOutcomeTimeout
								}
							}
						}
						return res
					}
					break
				}
				if continued {
					continue
				}
			} else {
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
					stopUnlocked := !waitFlight.locked.Load() && waitFlight.waiters == 0
					if ((waitFlight.waiters == 0 && !waitFlight.keepAlive) || stopUnlocked) && !waitFlight.abandoned && waitFlight.cancel != nil {
						waitFlight.abandoned = true
						if stopUnlocked {
							waitFlight.stopAfterBatch.Store(true)
						}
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
					res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
					target.mu.Unlock()
					p.attachReadySpecialistStarters(res.Runes)
					if len(res.Runes) == 0 {
						if errors.Is(ctx.Err(), context.Canceled) {
							res.Pending = false
							res.Outcome = specialistOutcomeCanceled
						} else if !opts.Progressive {
							res.Pending = false
							if res.Outcome == "" {
								res.Outcome = specialistOutcomeTimeout
							}
						}
					}
					return res
				}
			}
		}

		target.mu.Lock()
		res := target.snapshotForEnemyLocked(playerIndex, p.nowTime(), enemyID)
		target.mu.Unlock()
		p.attachReadySpecialistStarters(res.Runes)
		return res
	}

	target.mu.Lock()
	res := target.snapshotForEnemyLocked(opts.PlayerIndex, p.nowTime(), enemyID)
	target.mu.Unlock()
	p.attachReadySpecialistStarters(res.Runes)
	return res
}

func (p *riotProvider) ensureSpecialistLeaderboard(ctx context.Context, target *specialistTargetState, retry bool, maxPlayers int) (int64, error) {
	if maxPlayers <= 0 {
		maxPlayers = specialistRunePlayerLimit
	}
	now := p.nowTime()
	target.mu.Lock()
	if !retry && target.boardLoaded && now.Before(target.boardExpires) {
		// 若已有榜单缓存且本次需要扩展到更多候选选手（如锁定且含 enemy 时由 3 名扩至 5 名），原地补齐槽位而不重置既有选手状态。
		if len(target.players) < maxPlayers && len(target.boardFullPlayers) > len(target.players) {
			existing := make(map[string]struct{}, len(target.players))
			for _, s := range target.players {
				existing[strings.ToLower(strings.TrimSpace(s.meta.Name)+"#"+strings.TrimSpace(s.meta.Tagline))] = struct{}{}
			}
			for _, meta := range target.boardFullPlayers {
				if len(target.players) >= maxPlayers {
					break
				}
				id := strings.ToLower(strings.TrimSpace(meta.Name) + "#" + strings.TrimSpace(meta.Tagline))
				if _, exists := existing[id]; exists {
					continue
				}
				existing[id] = struct{}{}
				target.players = append(target.players, &specialistPlayerSlot{
					meta:  meta,
					state: specialistPlayerStateIdle,
				})
			}
		}
		target.mu.Unlock()
		return 0, nil
	}
	slug, pos := target.championSlug, target.position
	target.mu.Unlock()

	started := p.nowTime()
	allPlayers, lookup := p.specialistLeaderboard(ctx, slug, pos, false)
	players := allPlayers
	if len(players) > maxPlayers {
		players = players[:maxPlayers]
	}
	leaderboardMS := max(0, p.nowTime().Sub(started).Milliseconds())

	target.mu.Lock()
	defer target.mu.Unlock()
	if len(allPlayers) == 0 {
		if ctx.Err() != nil {
			return leaderboardMS, ctx.Err()
		}
		target.boardFullPlayers = nil
		target.players = nil
		target.boardLoaded = true
		target.boardExpires = p.nowTime().Add(specialistRuneEmptyCacheTTL)
		target.boardLookup = lookup
		return leaderboardMS, nil
	}
	if !target.boardLoaded || p.nowTime().After(target.boardExpires) || len(target.players) == 0 {
		if target.boardLoaded && p.nowTime().After(target.boardExpires) {
			target.detailReads = 0
			target.exhaustedPlayers = nil
		}
		target.boardFullPlayers = cloneChampionTopPlayers(allPlayers)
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
	return leaderboardMS, nil
}

var specialistFirstTimelineWaitOverrides sync.Map // map[*riotProvider]time.Duration

// setSpecialistFirstTimelineExclusiveWait 允许单测按 provider 注入更短的首局时间线独占软等待窗（传 <=0 恢复默认 600ms）。
func (p *riotProvider) setSpecialistFirstTimelineExclusiveWait(d time.Duration) {
	if p == nil {
		return
	}
	if d <= 0 {
		specialistFirstTimelineWaitOverrides.Delete(p)
		return
	}
	specialistFirstTimelineWaitOverrides.Store(p, d)
}

func (p *riotProvider) firstTimelineExclusiveWait() time.Duration {
	if p != nil {
		if raw, ok := specialistFirstTimelineWaitOverrides.Load(p); ok {
			if d, valid := raw.(time.Duration); valid && d > 0 {
				return d
			}
		}
	}
	return specialistFirstTimelineExclusiveWait
}

// runSpecialistPlayerScan 执行单名选手的扫描：
//  1. 扫描类请求遵守预留 10 次可见行加点额度（后台预取在已用达到 70 时停止），并行前先预占额度；
//  2. puuid 存盘 7 天，对局小索引过滤非目标英雄/分路，分批并行读取；
//  3. 当尚无已发布行时，第 1 场合格对局先独占带宽单飞时间线（默认 600ms 软等待窗），正常完成后立即发布首行再并行拉取后续对局；
//     任意已完成（complete==true）的候选行均按「同对位优先 → PlayedAt 倒序 → 槽位序」立即发布并推进 revision，不再受下标 0 连续前缀阻塞，且行 Key 绑定创建槽位永不跳动；
//  4. 对手段位各自从发出时独立计时 5 秒，失败/取消不带空段位缓存 6 小时并在后台补取；
//  5. 额度不足时保留已成功结果与续扫位置并安排自动续扫，绝不记成 upstream-timeout。
func (p *riotProvider) runSpecialistPlayerScan(scanCtx context.Context, target *specialistTargetState, playerIndex int, flight *specialistPlayerFlight) {
	started := p.nowTime()
	reqStart := flight.requestStartedAt
	if reqStart.IsZero() {
		reqStart = started
	}
	var (
		account                   riotAccount
		accountLoaded             bool
		summaryHit                bool
		matchIDsLoaded            bool
		matchIDs                  []string
		nextMatchIdx              int
		detailReadsThisPlayer     int
		offRoleCandidateAdded     bool
		consecutiveDetailFailures int
		probedWithoutMatch        int
		scanComplete              = true
		freshSummaries            []specialistMatchSummary
		prefetchedMatches         map[string]*riotMatch
		consumedMatchIDs          map[string]bool
		leaderboardMS             = flight.leaderboardMS
		accountMS                 int64
		idsMS                     int64
		firstDetailMS             int64 = -1
		firstDetailAnyMS          int64 = -1
		firstTimelineMS           int64 = -1
	)

	var (
		rowsMu               sync.Mutex
		candidates           []*specialistRowState
		publishedCount       int
		bgStoppedByQuota     bool
		unlocked_single_stop bool
		timelineMissed       bool // 有行因额度或取消没取到时间线，续扫时要补
		rateLimitedReset     time.Time
		tlWG                 sync.WaitGroup
	)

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
	// 若存在上次因额度暂停保存的续扫进度，直接恢复已有候选行、预取结果和游标，跳过已扫对局。
	if slot.resume != nil {
		account = slot.resume.account
		accountLoaded = slot.resume.accountLoaded
		summaryHit = slot.resume.summaryHit
		matchIDsLoaded = slot.resume.matchIDsLoaded
		matchIDs = append([]string(nil), slot.resume.matchIDs...)
		nextMatchIdx = slot.resume.nextMatchIdx
		detailReadsThisPlayer = slot.resume.detailReads
		offRoleCandidateAdded = slot.resume.offRoleCandidateAdded
		probedWithoutMatch = slot.resume.probedWithoutMatch
		freshSummaries = append([]specialistMatchSummary(nil), slot.resume.freshSummaries...)
		if len(slot.resume.prefetchedMatches) > 0 {
			prefetchedMatches = make(map[string]*riotMatch, len(slot.resume.prefetchedMatches))
			for k, v := range slot.resume.prefetchedMatches {
				prefetchedMatches[k] = v
			}
		}
		if len(slot.resume.consumedMatchIDs) > 0 {
			consumedMatchIDs = make(map[string]bool, len(slot.resume.consumedMatchIDs))
			for k, v := range slot.resume.consumedMatchIDs {
				if v {
					consumedMatchIDs[k] = true
				}
			}
		}
		if len(slot.resume.candidates) > 0 {
			candidates = make([]*specialistRowState, len(slot.resume.candidates))
			for i, st := range slot.resume.candidates {
				cloned := cloneSpecialistRunes([]gameplayRecommendationRune{st.row})[0]
				if strings.TrimSpace(cloned.Key) == "" {
					cloned.Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+i)
				}
				candidates[i] = &specialistRowState{row: cloned, complete: st.complete, seqIdx: st.seqIdx}
				if strings.TrimSpace(cloned.runeMatchID) != "" {
					if consumedMatchIDs == nil {
						consumedMatchIDs = make(map[string]bool)
					}
					consumedMatchIDs[strings.TrimSpace(cloned.runeMatchID)] = true
				}
				if st.complete {
					publishedCount++
				}
			}
		} else if len(slot.runes) > 0 {
			restored := cloneSpecialistRunes(slot.runes)
			candidates = make([]*specialistRowState, len(restored))
			for i, row := range restored {
				hasSkill := row.Build != nil && len(row.Build.SkillOrder) > 0
				if strings.TrimSpace(row.Key) == "" {
					row.Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+i)
				}
				candidates[i] = &specialistRowState{row: row, complete: hasSkill, seqIdx: i}
				if strings.TrimSpace(row.runeMatchID) != "" {
					if consumedMatchIDs == nil {
						consumedMatchIDs = make(map[string]bool)
					}
					consumedMatchIDs[strings.TrimSpace(row.runeMatchID)] = true
				}
				if hasSkill {
					publishedCount++
				}
			}
		}
	}
	target.mu.Unlock()

	// 首行独占状态：若本选手尚无任何已发布完整行，第 1 场合格对局的时间线先独占软等待窗单飞。
	firstRowExclusiveDone := publishedCount > 0
	var firstTLDone chan struct{}
	var firstTLStartedAt time.Time

	scanCtx = withSpecialistQuotaCounter(scanCtx, counter)
	opponentRanks := newSpecialistOpponentRankBatch(scanCtx, p.opponentRankScore)
	if p.canQuerySpecialistOpponentRank(p.nowTime()) {
		for _, st := range candidates {
			if strings.TrimSpace(st.row.opponentPUUID) != "" && strings.TrimSpace(st.row.OpponentTier) == "" {
				opponentRanks.add(st.row.opponentPUUID)
			}
		}
	}
	failures := &specialistFailureTracker{}

	cloneCandidatesLocked := func() []specialistRowState {
		if len(candidates) == 0 {
			return nil
		}
		out := make([]specialistRowState, len(candidates))
		for i, st := range candidates {
			out[i] = specialistRowState{
				row:      cloneSpecialistRunes([]gameplayRecommendationRune{st.row})[0],
				complete: st.complete,
				seqIdx:   st.seqIdx,
			}
		}
		return out
	}

	countOnRoleCandidatesLocked := func() int {
		count := 0
		for _, st := range candidates {
			if position == "" || canonicalSpecialistPosition(st.row.Position) == position {
				count++
			}
		}
		return count
	}

	// collectCompletedRowsLocked 收集全部已完成候选行并按「同位置优先 → 同对位优先 → PlayedAt 倒序 → 候选槽位序」稳定排序，
	// 严格保留候选创建时绑定的固定槽位 Key（绝不按发布下标覆写，防止后到对局挤乱前端已选 Key）。
	collectCompletedRowsLocked := func() ([]gameplayRecommendationRune, bool) {
		type completedCandidate struct {
			candIdx int
			seqIdx  int
			row     gameplayRecommendationRune
		}
		completed := make([]completedCandidate, 0, len(candidates))
		hasIncomplete := false
		for idx, st := range candidates {
			if !st.complete {
				hasIncomplete = true
				continue
			}
			row := cloneSpecialistRunes([]gameplayRecommendationRune{st.row})[0]
			row.TimelineSettled = true
			row.PlayerIndex = playerIndex
			if strings.TrimSpace(row.Key) == "" {
				row.Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+idx)
			}
			completed = append(completed, completedCandidate{candIdx: idx, seqIdx: st.seqIdx, row: row})
		}
		if len(completed) == 0 {
			return nil, hasIncomplete
		}
		focusEnemy := flight.enemyChampionID.Load()
		sort.SliceStable(completed, func(i, j int) bool {
			if position != "" {
				iOnRole := canonicalSpecialistPosition(completed[i].row.Position) == position
				jOnRole := canonicalSpecialistPosition(completed[j].row.Position) == position
				if iOnRole != jOnRole {
					return iOnRole
				}
			}
			if focusEnemy > 0 {
				iSame := completed[i].row.OpponentChampionID == focusEnemy
				jSame := completed[j].row.OpponentChampionID == focusEnemy
				if iSame != jSame {
					return iSame
				}
			}
			if completed[i].row.PlayedAt != completed[j].row.PlayedAt {
				return completed[i].row.PlayedAt > completed[j].row.PlayedAt
			}
			if completed[i].seqIdx != completed[j].seqIdx {
				return completed[i].seqIdx < completed[j].seqIdx
			}
			return completed[i].candIdx < completed[j].candIdx
		})
		out := make([]gameplayRecommendationRune, len(completed))
		for i, item := range completed {
			out[i] = item.row
		}
		return out, hasIncomplete
	}

	completePrefixSnapshot := func() ([]gameplayRecommendationRune, bool) {
		rowsMu.Lock()
		defer rowsMu.Unlock()
		return collectCompletedRowsLocked()
	}

	// publishCompletePrefix（R338 废除连续前缀阻塞 + R346 P4 异位秒出无骨架）：
	// 任意候选行完成即按统一规则排序发布、递增修订号并唤醒长轮询；
	// 若当前仅有异位样本发布且前台扫描仍在剩余额度内继续查找同位置，立刻将槽位切为 ready + offRoleRefining=true，
	// 保持 Pending=false 不出尾部骨架屏，待同位置找到后插入排在异位前面并静默收敛。
	var publishMu sync.Mutex
	publishCompletePrefix := func() {
		publishMu.Lock()
		defer publishMu.Unlock()
		rowsMu.Lock()
		published, _ := collectCompletedRowsLocked()
		if len(published) <= publishedCount {
			rowsMu.Unlock()
			return
		}
		delta := len(published) - publishedCount
		hasOnRolePublished := false
		for _, row := range published {
			if position == "" || canonicalSpecialistPosition(row.Position) == position {
				hasOnRolePublished = true
				break
			}
		}
		opponentRanks.applyReady(published)
		publishedCount = len(published)
		rowsMu.Unlock()

		now := p.nowTime()
		target.mu.Lock()
		slot.runes = published
		slot.revision += int64(delta)
		if slot.firstRowAt.IsZero() && len(published) > 0 {
			slot.firstRowAt = now
		}
		if !flight.background.Load() && len(published) > 0 && !hasOnRolePublished {
			slot.state = specialistPlayerStateReady
			slot.offRoleRefining = true
		}
		slot.broadcastLocked()
		target.mu.Unlock()
	}

	buildResume := func() *specialistPlayerScanResume {
		rowsMu.Lock()
		savedCandidates := cloneCandidatesLocked()
		rowsMu.Unlock()
		var savedPrefetched map[string]*riotMatch
		if len(prefetchedMatches) > 0 {
			savedPrefetched = make(map[string]*riotMatch, len(prefetchedMatches))
			for k, v := range prefetchedMatches {
				savedPrefetched[k] = v
			}
		}
		var savedConsumed map[string]bool
		if len(consumedMatchIDs) > 0 {
			savedConsumed = make(map[string]bool, len(consumedMatchIDs))
			for k, v := range consumedMatchIDs {
				if v {
					savedConsumed[k] = true
				}
			}
		}
		return &specialistPlayerScanResume{
			account:               account,
			accountLoaded:         accountLoaded,
			summaryHit:            summaryHit,
			matchIDsLoaded:        matchIDsLoaded,
			matchIDs:              append([]string(nil), matchIDs...),
			nextMatchIdx:          nextMatchIdx,
			detailReads:           detailReadsThisPlayer,
			offRoleCandidateAdded: offRoleCandidateAdded,
			probedWithoutMatch:    probedWithoutMatch,
			freshSummaries:        append([]specialistMatchSummary(nil), freshSummaries...),
			candidates:            savedCandidates,
			prefetchedMatches:     savedPrefetched,
			consumedMatchIDs:      savedConsumed,
		}
	}

	checkScanQuota := func() bool {
		if scanCtx.Err() != nil {
			return false
		}
		is_bg := flight.background.Load()
		view := p.specialist_route_quota(p.clusterHost(), p.nowTime(), is_bg)
		if is_bg {
			if view.effective_used >= specialistBgPrefetchStopAt {
				rowsMu.Lock()
				bgStoppedByQuota = true
				rowsMu.Unlock()
				return false
			}
			return true
		}
		// 给当前可见行加点预留 10 次额度，按当前实际使用线路的桶判断。
		if view.snap.limit > specialistVisibleSkillReserve && view.effective_rem <= specialistVisibleSkillReserve {
			if !p.has_healthy_alternate_quota_route(view.route, p.clusterHost(), p.nowTime(), false) {
				rowsMu.Lock()
				rateLimitedReset = laterTime(rateLimitedReset, view.snap.resetAt)
				rowsMu.Unlock()
				failures.recordWithReset(errThrottled, view.snap.resetAt)
				return false
			}
		}
		return true
	}

	recordFailure := func(step string, err error) {
		now_fail := p.nowTime()
		resetAt := p.extractQuotaResetAt(err, now_fail)
		if !resetAt.IsZero() {
			rowsMu.Lock()
			rateLimitedReset = laterTime(rateLimitedReset, resetAt)
			rowsMu.Unlock()
		}
		failures.recordWithReset(err, resetAt)
		view := p.specialist_route_quota(p.clusterHost(), now_fail, flight.background.Load())
		p.recordSpecialistDiagnostic(map[string]any{
			"event":            "specialist_runes_step_failed",
			"step":             step,
			"errorKind":        specialistErrorKind(err),
			"budget_remaining": view.effective_rem,
			"quota_route":      view.route,
			"direct_remaining": view.direct_remaining,
			"relay_remaining":  view.relay_remaining,
		})
	}

	// noteTimelineFailure 记录时间线失败；因额度或取消停下时返回 true，这一行留到续扫时补。
	// 其他失败（如该局没有时间线）维持原样，视为该行已完整并发布。
	noteTimelineFailure := func(err error) bool {
		if scanCtx.Err() != nil {
			rowsMu.Lock()
			timelineMissed = true
			rowsMu.Unlock()
			return true
		}
		if !errors.Is(err, errThrottled) && specialistErrorKind(err) != "rate-limit" {
			return false
		}
		rowsMu.Lock()
		timelineMissed = true
		if flight.background.Load() {
			bgStoppedByQuota = true
		}
		rowsMu.Unlock()
		if !flight.background.Load() {
			recordFailure("timeline", err)
		}
		return true
	}

	// fetchTimelineForRow 为指定候选行获取时间线；成功或明确失败/无数据时标 complete 并尝试发布。
	fetchTimelineForRow := func(rowPos int, matchID string, participantID int64) bool {
		if !validRiotMatchID(matchID) || participantID <= 0 {
			rowsMu.Lock()
			candidates[rowPos].complete = true
			if firstTimelineMS < 0 {
				firstTimelineMS = 0
			}
			rowsMu.Unlock()
			publishCompletePrefix()
			return true
		}
		tlStart := p.nowTime()
		tlCtx, tlCancel := context.WithTimeout(scanCtx, specialistTimelineTimeout)
		tlCtx = withRiotQueueLimit(tlCtx, specialistTimelineTimeout)
		tlData, tlErr := p.specialistMatchTimeline(tlCtx, matchID, participantID)
		tlCancel()
		tlElapsedMS := max(0, p.nowTime().Sub(tlStart).Milliseconds())
		if tlErr == nil {
			rowsMu.Lock()
			candidates[rowPos].row.StarterItemIDs = append([]int64{}, tlData.StarterItemIDs...)
			if len(tlData.SkillOrder) > 0 {
				if candidates[rowPos].row.Build == nil {
					candidates[rowPos].row.Build = &gameplayRecommendationBuild{}
				}
				candidates[rowPos].row.Build.SkillOrder = append([]string{}, tlData.SkillOrder...)
			}
			candidates[rowPos].complete = true
			if firstTimelineMS < 0 {
				firstTimelineMS = tlElapsedMS
			}
			rowsMu.Unlock()
			if len(tlData.SkillOrder) > 0 {
				target.mu.Lock()
				if target.firstSkillAt.IsZero() {
					target.firstSkillAt = p.nowTime()
				}
				target.mu.Unlock()
			}
			publishCompletePrefix()
			return true
		}
		if noteTimelineFailure(tlErr) {
			return false
		}
		// 非限流/非取消的时间线失败（如 404/无数据）：按规范视为该行已完整，立即发布。
		rowsMu.Lock()
		candidates[rowPos].complete = true
		if firstTimelineMS < 0 {
			firstTimelineMS = tlElapsedMS
		}
		rowsMu.Unlock()
		publishCompletePrefix()
		return true
	}

	// 收尾逻辑：写回 slot、同步兼容缓存、触发段位补取/自动续扫/后台预取、记录汇总诊断。
	defer func() {
		tlWG.Wait()
		publishCompletePrefix()

		if hook := p.specialistScanBeforeFinishHook; hook != nil {
			hook()
		}
		now := p.nowTime()
		matches, hasIncompleteRow := completePrefixSnapshot()
		rowsMu.Lock()
		finalBgStopped := bgStoppedByQuota
		final_unlocked_single := unlocked_single_stop
		finalTimelineMissed := timelineMissed || hasIncompleteRow
		finalRateReset := rateLimitedReset
		totalCandidateCount := len(candidates)
		finalOnRoleCount := countOnRoleCandidatesLocked()
		rowsMu.Unlock()

		ranksPending := false
		if len(matches) > 0 {
			opponentRanks.waitWithTimeout(specialistOpponentRankSoftWait)
			opponentRanks.applyReady(matches)
			if opponentRanks.hasMissing(matches) {
				ranksPending = true
			}
		}

		var needRankTail bool
		var needAutoResume bool
		var autoResumeAt time.Time
		var finalOutcome specialistOutcome
		var diskSaveRows []gameplayRecommendationRune
		var diskSavePUUID string
		var nextFlight *specialistPlayerFlight
		var nextScanCtx context.Context
		var nextScanCancel context.CancelFunc

		target.mu.Lock()
		// 还有对局没扫，或已扫到的行因额度或取消缺时间线，都算没扫完。
		// 当已达到单人 20 场或全目标 40 场详情上限，或已跨过前 10 场深度查找并命中至少 1 场同位置样本时，视为本轮扫描已达停止边界。
		detailCapReached := detailReadsThisPlayer >= specialistPlayerDetailCap || target.detailReads >= specialistTargetSwapDetailCap
		deepFallbackSatisfied := (finalOnRoleCount > 0 && detailReadsThisPlayer >= specialistRuneMatchScanMax) || (len(matches) > 0 && detailCapReached)
		hasRemainingWork := finalTimelineMissed || (!detailCapReached && !deepFallbackSatisfied && finalOnRoleCount < specialistRunePerPlayerMax && (!matchIDsLoaded || nextMatchIdx < len(matchIDs)))
		promotedAfterBgStop := finalBgStopped && !target.retired && !flight.background.Load() && !flight.abandoned && scanCtx.Err() == nil && !p.specialistClosed.Load()
		restartAfterAbandoned := !promotedAfterBgStop && !target.retired && flight.restartRequested && !p.specialistClosed.Load()
		if promotedAfterBgStop || restartAfterAbandoned {
			// 在同一临界区内无缝衔接到新一轮前台扫描：保留已发布的完整行和续扫位置，不落 idle 也不重复请求已扫对局。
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
				done:             make(chan struct{}),
				keepAlive:        flight.keepAlive || restartAfterAbandoned,
				cancel:           nextScanCancel,
				requestStartedAt: reqStart,
			}
			nextFlight.background.Store(false)
			nextFlight.locked.Store(flight.locked.Load())
			nextFlight.dwell_refill.Store(flight.dwell_refill.Load())
			nextFlight.enemyChampionID.Store(flight.enemyChampionID.Load())
			slot.flight = nextFlight
			slot.state = specialistPlayerStateScanning
			slot.offRoleRefining = false
			slot.waitUntil = time.Time{}
			if promotedAfterBgStop {
				flight.continuedTo = nextFlight
			}
			slot.broadcastLocked()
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
		wasOffRoleRefining := slot.offRoleRefining
		was_low_refilling := slot.low_quota_refilling
		slot.offRoleRefining = false
		slot.low_quota_refilling = false
		has_scan_progress := accountLoaded || matchIDsLoaded || len(matches) > 0 || totalCandidateCount > 0 || len(prefetchedMatches) > 0 || len(consumedMatchIDs) > 0
		// 收尾优先判断「因额度停下且没扫完且不足上限」，避免把只扫到一部分的结果误标成 ready 并缓存 30 分钟；
		// 若前台仅在异位秒出后后台补找同位置阶段触发限流，则直接保留已展示的异位样本并优雅收敛为 ready，不回退到等待骨架。
		incompleteByQuota := (finalBgStopped || failures.isRateLimited()) && hasRemainingWork && !(wasOffRoleRefining && len(matches) > 0 && finalOnRoleCount == 0 && !finalBgStopped)
		incompleteByCancel := (scanCtx.Err() != nil || flight.stopAfterBatch.Load()) && hasRemainingWork
		incomplete_by_unlocked_single := !incompleteByQuota && !incompleteByCancel && final_unlocked_single && !flight.locked.Load() && hasRemainingWork && len(matches) > 0
		if incompleteByQuota && finalBgStopped {
			// 后台预取达到 70 次上限停下：仅保留已发布的完整行，并保存续扫位置，保持 idle（不能标为 ready），用户点开立即续扫。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			slot.resume = buildResume()
			slot.unlocked_single_paused = false
			slot.state = specialistPlayerStateIdle
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.expiresAt = time.Time{}
			slot.ranksPending = ranksPending
			finalOutcome = specialistOutcomeSuccess
		} else if incompleteByQuota && failures.isRateLimited() {
			// 前台（或后台遇 429）因额度停下且未扫完：仅保留已发布的完整行和续扫位置，设为 waiting 并按恢复时刻自动续扫。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			slot.resume = buildResume()
			slot.unlocked_single_paused = false
			resetAt := failures.quotaResetAt()
			if resetAt.IsZero() {
				resetAt = finalRateReset
			}
			if !resetAt.After(now) {
				qview := p.specialist_route_quota(p.clusterHost(), now, false)
				// 仅当当前实际线路 120s 窗口剩余额度确实触及预留线时才等待窗口重置；额度充足时按 1s 快速续扫。
				if qview.effective_rem <= specialistVisibleSkillReserve && qview.snap.resetAt.After(now) {
					resetAt = qview.snap.resetAt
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
			needAutoResume = !flight.background.Load() && p.is_strictly_active_specialist_target(target.key) && target.active_player_idx == playerIndex
			autoResumeAt = resetAt
			finalOutcome = specialistOutcomeRateLimited
		} else if incomplete_by_unlocked_single {
			// R350 P2：未锁定英雄时，不论剩余多少额度，先取 1 条完整行（含加点）立即显示后停下，不出尾部骨架、不启动后台自动续扫，
			// 且绝不把 1 条暂停结果当成完整缓存（不写 7 天磁盘缓存或 6 小时内存缓存）；保留续扫游标待锁定或停留达标静默补齐到 3 条。
			slot.runes = cloneSpecialistRunes(matches)
			slot.resume = buildResume()
			slot.unlocked_single_paused = true
			slot.low_quota_paused = false
			slot.state = specialistPlayerStateReady
			slot.waitUntil = time.Time{}
			slot.outcome = specialistOutcomeSuccess
			slot.expiresAt = now.Add(specialistRunePartialCacheTTL)
			slot.ranksPending = ranksPending
			finalOutcome = specialistOutcomeSuccess
		} else if incompleteByCancel {
			// 被切走英雄或切换选手取消且尚未扫完：保存已有完整行和续扫位置（含已读账号/列表/游标），切回时从上次位置继续。
			if len(matches) > 0 {
				slot.runes = cloneSpecialistRunes(matches)
			}
			if has_scan_progress {
				slot.resume = buildResume()
			} else {
				slot.resume = nil
			}
			if !flight.locked.Load() && len(matches) > 0 && slot.resume != nil {
				// 未锁定停留补齐途中切走时，已拿到的完整行保留 ready 即时可看，切回并满足补齐或锁定条件时继续从游标续扫。
				slot.unlocked_single_paused = true
				slot.state = specialistPlayerStateReady
				slot.expiresAt = now.Add(specialistRunePartialCacheTTL)
			} else {
				slot.unlocked_single_paused = false
				slot.state = specialistPlayerStateIdle
				slot.expiresAt = time.Time{}
			}
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.ranksPending = ranksPending
			finalOutcome = specialistOutcomeSuccess
		} else if len(matches) > 0 {
			slot.runes = cloneSpecialistRunes(matches)
			slot.resume = nil
			slot.unlocked_single_paused = false
			slot.low_quota_paused = false
			slot.state = specialistPlayerStateReady
			slot.outcome = specialistOutcomeSuccess
			slot.waitUntil = time.Time{}
			slot.ranksPending = ranksPending
			ttl := specialistRuneCacheTTL
			if len(matches) < specialistRunePerPlayerMax {
				ttl = specialistRunePartialCacheTTL
			}
			if ranksPending {
				// 缺段位时绝不缓存 6 小时；剩余额度 < 40 时延后后台段位补取，把额度优先留给详情与时间线。
				ttl = min(ttl, specialistRuneMissingRankTTL)
				if !slot.rankRetryOn && p.canQuerySpecialistOpponentRank(now) {
					needRankTail = true
					slot.rankRetryOn = true
				}
			}
			slot.expiresAt = now.Add(ttl)
			diskSaveRows = cloneSpecialistRunes(matches)
			diskSavePUUID = slot.puuid
			if !target.quotaWaitStart.IsZero() {
				target.quotaWaitTotal += now.Sub(target.quotaWaitStart)
				target.quotaWaitStart = time.Time{}
			}
			finalOutcome = specialistOutcomeSuccess
		} else if finalBgStopped {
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
				resetAt = finalRateReset
			}
			if !resetAt.After(now) {
				qview := p.specialist_route_quota(p.clusterHost(), now, false)
				// 仅当当前实际线路 120s 窗口剩余额度确实触及预留线时才等待窗口重置；额度充足时按 1s 快速续扫。
				if qview.effective_rem <= specialistVisibleSkillReserve && qview.snap.resetAt.After(now) {
					resetAt = qview.snap.resetAt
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
			needAutoResume = !flight.background.Load() && p.is_strictly_active_specialist_target(target.key) && target.active_player_idx == playerIndex
			autoResumeAt = resetAt
			finalOutcome = specialistOutcomeRateLimited
		} else if scanCtx.Err() != nil {
			// 被切走英雄取消且尚未拿到完整行：若有已读取的账号/对局游标同样保留续扫进度，不写失败缓存，回到 idle 便于切回继续。
			if has_scan_progress {
				slot.resume = buildResume()
			} else {
				slot.resume = nil
			}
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
				// R345 P6-2c + R346 P4：仅当前 20 场详情完全无该英雄合格对局且全目标换人合计未达 40 场上限时，
				// 才从排行榜前 10 候选中自动切到下一位未试过的选手顶替当前槽位；触顶立即停止并标空剔除页签。
				if target.exhaustedPlayers == nil {
					target.exhaustedPlayers = make(map[string]bool)
				}
				if pKey := specialistPlayerIdentityKey(slot.meta); pKey != "#" {
					target.exhaustedPlayers[pKey] = true
				}
				if target.detailReads < specialistTargetSwapDetailCap && !target.retired && !p.specialistClosed.Load() && p.isSpecialistTargetActive(target.key) {
					if replacement, hasReplacement := target.pickReplacementCandidateLocked(playerIndex); hasReplacement {
						slot.meta = replacement
						slot.puuid = ""
						slot.knownMatchIDs = nil
						slot.knownMatchIDsCount = 0
						slot.knownMatchIDsAt = time.Time{}
						slot.runes = nil
						slot.sameMatchupRunes = nil
						slot.resume = nil
						slot.firstRowAt = time.Time{}
						slot.offRoleRefining = false
						slot.ranksPending = false
						slot.rankRetryOn = false
						slot.outcome = specialistOutcomeSuccess
						slot.waitUntil = time.Time{}
						slot.expiresAt = time.Time{}
						activeCtx := target.ensureActiveContextLocked()
						nextScanCtx, nextScanCancel = context.WithCancel(activeCtx)
						nextFlight = &specialistPlayerFlight{
							done:             make(chan struct{}),
							isRetry:          flight.isRetry,
							keepAlive:        flight.keepAlive,
							cancel:           nextScanCancel,
							requestStartedAt: reqStart,
						}
						nextFlight.background.Store(flight.background.Load())
						nextFlight.locked.Store(flight.locked.Load())
						nextFlight.dwell_refill.Store(flight.dwell_refill.Load())
						nextFlight.enemyChampionID.Store(flight.enemyChampionID.Load())
						slot.flight = nextFlight
						slot.state = specialistPlayerStateScanning
						slot.revision++
						flight.continuedTo = nextFlight
						slot.broadcastLocked()
						target.mu.Unlock()
						goSafe("specialist-player-scan-replace", func() {
							defer nextScanCancel()
							p.runSpecialistPlayerScan(nextScanCtx, target, playerIndex, nextFlight)
						})
						close(flight.done)
						return
					}
				}
				slot.state = specialistPlayerStateEmpty
				slot.outcome = specialistOutcomeNoPositionSample
				slot.expiresAt = now.Add(specialistRuneEmptyCacheTTL)
				slot.revision++
			} else {
				slot.state = specialistPlayerStateFailed
				slot.outcome = outcome
				ttl := specialistRuneNegativeCacheTTL
				qview := p.specialist_route_quota(p.clusterHost(), now, false)
				if qview.snap.resetAt.After(now) && qview.snap.resetAt.Sub(now) < ttl {
					ttl = qview.snap.resetAt.Sub(now)
				}
				slot.expiresAt = now.Add(ttl)
			}
		}
		// 若异位秒出后的后台同位置补齐或低额度静默补齐在此刻收敛，推进 revision 以唤醒等待收敛的 since 长轮询。
		if wasOffRoleRefining || was_low_refilling {
			slot.revision++
		}
		slot.broadcastLocked()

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
			if s.resume != nil || s.unlocked_single_paused || s.state == specialistPlayerStateWaiting || s.state == specialistPlayerStateScanning || (s.state == specialistPlayerStateIdle && len(s.runes) > 0) {
				anyIncomplete = true
			}
		}

		if needAutoResume {
			p.scheduleSpecialistAutoResumeLocked(target, autoResumeAt)
		}
		// 仅在已锁定完整模式下后台预取其他选手；未锁定轻扫绝不触发其他选手预取。
		if !flight.background.Load() && flight.locked.Load() && slot.state == specialistPlayerStateReady && p.isSpecialistTargetActive(target.key) {
			p.maybeStartSpecialistBackgroundPrefetchLocked(target)
		}

		firstSkillMS := int64(-1)
		if !target.firstSkillAt.IsZero() && !target.startedAt.IsZero() {
			firstSkillMS = max(0, target.firstSkillAt.Sub(target.startedAt).Milliseconds())
		}
		firstRowMS := int64(-1)
		if !slot.firstRowAt.IsZero() {
			firstRowMS = max(0, slot.firstRowAt.Sub(reqStart).Milliseconds())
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

		if len(diskSaveRows) > 0 {
			p.writeSpecialistRowsDisk(championID, position, specialistPlayerIdentityKey(player), diskSavePUUID, diskSaveRows, ranksPending, now)
		}

		if needRankTail {
			goSafe("specialist-opponent-ranks-tail", func() {
				p.finishAndRetryOpponentRanks(target, playerIndex, opponentRanks)
			})
		}

		if !flight.background.Load() {
			doneNow := p.nowTime()
			done_view := p.specialist_route_quota(p.clusterHost(), doneNow, false)
			rowsMu.Lock()
			diagFirstDetailMS := firstDetailMS
			if diagFirstDetailMS < 0 {
				diagFirstDetailMS = firstDetailAnyMS
			}
			diagFirstTimelineMS := firstTimelineMS
			rowsMu.Unlock()
			p.recordSpecialistDiagnostic(map[string]any{
				"event":            "specialist_quota_summary",
				"champion_id":      championID,
				"position":         position,
				"requests_used":    requestsUsed,
				"quota_remaining":  done_view.effective_rem,
				"quota_route":      done_view.route,
				"direct_remaining": done_view.direct_remaining,
				"relay_remaining":  done_view.relay_remaining,
				"first_skill_ms":   firstSkillMS,
				"wait_quota_ms":    waitQuotaMS,
			})
			p.recordSpecialistDiagnostic(map[string]any{
				"event":             "specialist_runes_done",
				"champion_id":       championID,
				"position":          position,
				"player_index":      playerIndex,
				"runes_returned":    len(matches),
				"outcome":           finalOutcome,
				"duration_ms":       doneNow.Sub(started).Milliseconds(),
				"first_row_ms":      firstRowMS,
				"total_ms":          max(0, doneNow.Sub(reqStart).Milliseconds()),
				"leaderboard_ms":    leaderboardMS,
				"account_ms":        accountMS,
				"ids_ms":            idsMS,
				"first_detail_ms":   diagFirstDetailMS,
				"first_timeline_ms": diagFirstTimelineMS,
				"disk_hit":          false,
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
		rowsMu.Lock()
		bgStoppedByQuota = false
		timelineMissed = false
		rowsMu.Unlock()

		// 时间线优先：续扫时若已有候选行在上轮停在时间线之前，优先补齐该行加点（不重复请求对局详情）。
		rowsMu.Lock()
		candidateCount := len(candidates)
		rowsMu.Unlock()
		if candidateCount > 0 {
			for rowPos := 0; rowPos < candidateCount; rowPos++ {
				rowsMu.Lock()
				st := candidates[rowPos]
				alreadyComplete := st.complete
				mID := st.row.runeMatchID
				pID := st.row.runeParticipantID
				rowsMu.Unlock()
				if alreadyComplete {
					continue
				}
				if scanCtx.Err() != nil {
					rowsMu.Lock()
					timelineMissed = true
					rowsMu.Unlock()
					break
				}
				tl_cached := p.has_cached_specialist_timeline(mID)
				isBg := flight.background.Load()
				var tl_ticket *specialist_quota_reservation
				if !tl_cached {
					var okQuota bool
					okQuota, _, tl_ticket = p.reserve_specialist_timeline_quota_ticket(p.clusterHost(), p.nowTime(), isBg)
					if !okQuota {
						rowsMu.Lock()
						bgStoppedByQuota = true
						timelineMissed = true
						rowsMu.Unlock()
						break
					}
				}
				okRow := fetchTimelineForRow(rowPos, mID, pID)
				if tl_ticket != nil {
					tl_ticket.release(1)
				}
				if !okRow {
					break
				}
			}
			// 加点因额度或取消没补上时不再往下扫新对局；期间被提升为前台则立刻重来。
			rowsMu.Lock()
			missed := timelineMissed
			bgStopped := bgStoppedByQuota
			rowsMu.Unlock()
			if missed {
				if bgStopped && !flight.background.Load() {
					continue
				}
				return
			}
		}

		if !accountLoaded {
			target.mu.Lock()
			targetCapped := target.detailReads >= specialistTargetSwapDetailCap
			target.mu.Unlock()
			if targetCapped {
				return
			}
			// 步骤 1：获取账号 puuid（7 天磁盘缓存命中时不消耗额度）。
			if !p.hasCachedSpecialistAccount(scanCtx, player.Name, player.Tagline) && !checkScanQuota() {
				rowsMu.Lock()
				bgStopped := bgStoppedByQuota
				rowsMu.Unlock()
				if bgStopped && !flight.background.Load() {
					continue
				}
				return
			}
			accStart := p.nowTime()
			accountCtx, accountCancel := specialistStepContext(scanCtx, specialistAccountTimeout)
			accountCtx = withRiotAccountTTL(accountCtx, specialistAccountCacheTTL)
			accountCtx = context.WithValue(accountCtx, riotPassiveAccountLookupKey{}, true)
			var err error
			account, err = p.accountByRiotID(accountCtx, player.Name, player.Tagline)
			accountCancel()
			accountMS = max(0, p.nowTime().Sub(accStart).Milliseconds())
			if err != nil {
				recordFailure("account", err)
				return
			}
			accountLoaded = true
			target.mu.Lock()
			slot.puuid = account.PUUID
			target.mu.Unlock()
		}

		if !matchIDsLoaded {
			// 步骤 2：获取近期排位对局列表（优先复用 30 分钟内已扫描汇总）。
			var summaries []specialistMatchSummary
			summaries, summaryHit = p.specialistRecentSummaries(account.PUUID, p.nowTime())
			matchIDs = specialistSummaryCandidates(summaries, championID, position)
			focusEnemy := flight.enemyChampionID.Load()
			useExpandedIDs := flight.locked.Load() && focusEnemy > 0
			if !summaryHit {
				// R345 P6-2a + R337 P3 + R350 P2：已锁定单次 /ids 拉取 50 场，未锁定保持 30 场；
				// 优先复用 30 分钟内已查到过的同选手排位对局列表（跨英雄/跨线路共用），避免重复请求 /ids。
				wantIDCount := specialistRuneMatchIDCount
				if flight.locked.Load() {
					wantIDCount = specialistRuneSameMatchupIDCount
				}
				rawMatchIDs, cached_ids_hit := p.lookup_specialist_ranked_ids(account.PUUID, wantIDCount, p.nowTime())
				if !cached_ids_hit {
					if !checkScanQuota() {
						rowsMu.Lock()
						bgStopped := bgStoppedByQuota
						rowsMu.Unlock()
						if bgStopped && !flight.background.Load() {
							continue
						}
						return
					}
					idsStart := p.nowTime()
					idsCtx, idsCancel := specialistStepContext(scanCtx, specialistMatchIDsTimeout)
					if account.PUUID != "" {
						idsCtx = context.WithValue(idsCtx, riotLookupIdentityKey{}, riotLookupIdentity{
							name:  player.Name,
							tag:   player.Tagline,
							puuid: account.PUUID,
							scope: account.scope,
						})
					}
					var err error
					rawMatchIDs, err = p.matchIDsFiltered(idsCtx, account.PUUID, 0, wantIDCount, 420, "ranked")
					idsCancel()
					idsMS = max(0, p.nowTime().Sub(idsStart).Milliseconds())
					if err != nil {
						recordFailure("match_ids", err)
						return
					}
					p.cache_specialist_ranked_ids(account.PUUID, rawMatchIDs, wantIDCount, p.nowTime())
				}
				target.mu.Lock()
				slot.knownMatchIDs = append([]string(nil), rawMatchIDs...)
				slot.knownMatchIDsCount = wantIDCount
				slot.knownMatchIDsAt = p.nowTime()
				target.mu.Unlock()
				matchIDs = append([]string(nil), rawMatchIDs...)
				if useExpandedIDs {
					// 先从 50 场对局中反查本地小索引命中的同对位场次并置前（最多 2 场），不阻塞首行且优先出同对位。
					indexedSame := p.findSpecialistIndexedSameMatchupMatches(rawMatchIDs, account.PUUID, championID, position, focusEnemy)
					if len(indexedSame) > specialistSameMatchupPerPlayerMax {
						indexedSame = indexedSame[:specialistSameMatchupPerPlayerMax]
					}
					if len(indexedSame) > 0 {
						matchIDs = prependUniqueMatchIDs(indexedSame, matchIDs)
					}
				}
			} else {
				// 命中 30 分钟常规摘要缓存时，若同位置无候选则一并收集该英雄任意位置候选，保障异位回退不断链。
				if len(matchIDs) == 0 {
					matchIDs = specialistSummaryAnyPositionCandidates(summaries, championID)
				}
				if useExpandedIDs {
					// 即使命中 30 分钟常规摘要缓存，也优先把本地已知同对位索引置前。
					target.mu.Lock()
					knownIDs := append([]string(nil), slot.knownMatchIDs...)
					target.mu.Unlock()
					if len(knownIDs) == 0 {
						knownIDs = matchIDs
					}
					indexedSame := p.findSpecialistIndexedSameMatchupMatches(knownIDs, account.PUUID, championID, position, focusEnemy)
					if len(indexedSame) > specialistSameMatchupPerPlayerMax {
						indexedSame = indexedSame[:specialistSameMatchupPerPlayerMax]
					}
					if len(indexedSame) > 0 {
						matchIDs = prependUniqueMatchIDs(indexedSame, matchIDs)
					}
				}
			}
			freshSummaries = make([]specialistMatchSummary, 0, len(matchIDs))
			matchIDsLoaded = true
		}

		// 步骤 3（R347 P4）：固定并发度 3 的流式对局详情流水线（废除 batchWG.Wait() 整批等待瓶颈）。
		// 任一场详情先返回且合格立即拉取该场时间线并发布，同时保持单人 20 场、全目标 40 场、
		// 未锁定取消止损、限流续扫不重拉已读 ID、首局时间线独占带宽与最终稳定排序的全部护栏。
		type specialistStreamResult struct {
			seqIdx       int
			matchID      string
			targetBudget bool
			match        *riotMatch
			err          error
		}

		// enqueueCandidateTimeline 统一创建候选行并立即启动时间线拉取（不阻塞流式详情调度循环）；
		// 第 1 场合格对局独占带宽单飞，后续合格对局在各自时间线协程内软等首局独占窗后再发出网络请求。
		enqueueCandidateTimeline := func(seqIdx int, match *riotMatch, matchID string, participant riotParticipant, opponent riotParticipant, positionKey string) (stopStream bool) {
			rowsMu.Lock()
			rowPos := len(candidates)
			rowsMu.Unlock()
			runeRow, ok := specialistRuneFromParticipant(championID, championName, player, match, participant, rowPos)
			if !ok {
				return false
			}
			runeRow.PlayerIndex = playerIndex
			runeRow.Position = positionKey
			runeRow.Key = fmt.Sprintf("specialist-%d", playerIndex*specialistRunePerPlayerMax+rowPos)
			if opponent.ChampionID > 0 {
				runeRow.OpponentChampionID = opponent.ChampionID
				runeRow.OpponentChampionName = p.specialistChampionName(opponent.ChampionID)
				runeRow.OpponentPlayerName = firstNonEmpty(strings.TrimSpace(opponent.RiotIDGameName), strings.TrimSpace(opponent.SummonerName))
				runeRow.OpponentTagLine = strings.TrimSpace(opponent.RiotIDTagline)
				runeRow.opponentPUUID = strings.TrimSpace(opponent.PUUID)
			}

			rowsMu.Lock()
			candidates = append(candidates, &specialistRowState{row: runeRow, complete: false, seqIdx: seqIdx})
			rowsMu.Unlock()
			// R347 P4：剩余额度 < 40 时延后对手段位查询，优先保对局详情与时间线。
			if p.canQuerySpecialistOpponentRank(p.nowTime()) {
				opponentRanks.add(runeRow.opponentPUUID)
			}

			// 未锁定轻扫在客户端断开后，不再发起新的网络时间线请求，当前在途结束即止损。
			if flight.stopAfterBatch.Load() && validRiotMatchID(matchID) && participant.ParticipantID > 0 {
				scanComplete = false
				return true
			}

			// 时间线优先 + R338 首局时间线独占软等待窗（非阻塞流式版）：
			// 第 1 场合格对局创建 firstTLDone 立即单飞；后续合格对局的时间线协程先等待 firstTLDone 或软窗超时再发 HTTP 请求，
			// 既保持首局时间线独占带宽不抢流，又不阻塞流式详情调度继续接收/补发其他场次。
			tl_cached := p.has_cached_specialist_timeline(matchID)
			tlBg := flight.background.Load()
			okTLQuota := true
			var tl_ticket *specialist_quota_reservation
			if !tl_cached {
				okTLQuota, _, tl_ticket = p.reserve_specialist_timeline_quota_ticket(p.clusterHost(), p.nowTime(), tlBg)
			}
			if okTLQuota {
				capturedPos := rowPos
				capturedMatchID := matchID
				capturedPartID := participant.ParticipantID
				captured_tl_ticket := tl_ticket
				isFirstExclusive := !firstRowExclusiveDone && validRiotMatchID(capturedMatchID) && capturedPartID > 0
				var ownDone chan struct{}
				var waitForFirst chan struct{}
				var waitSince time.Time
				if isFirstExclusive {
					firstRowExclusiveDone = true
					ownDone = make(chan struct{})
					firstTLDone = ownDone
					firstTLStartedAt = p.nowTime()
				} else if firstTLDone != nil && validRiotMatchID(capturedMatchID) && capturedPartID > 0 {
					waitForFirst = firstTLDone
					waitSince = firstTLStartedAt
				}
				exclusiveWindow := p.firstTimelineExclusiveWait()
				tlWG.Add(1)
				go func() {
					defer recoverPanic("specialist_runes.parallelTimeline")
					defer tlWG.Done()
					if captured_tl_ticket != nil {
						defer captured_tl_ticket.release(1)
					}
					if ownDone != nil {
						defer close(ownDone)
					}
					if waitForFirst != nil {
						rem := exclusiveWindow - p.nowTime().Sub(waitSince)
						if rem > 0 {
							timer := time.NewTimer(rem)
							select {
							case <-waitForFirst:
								timer.Stop()
							case <-timer.C:
							case <-scanCtx.Done():
								timer.Stop()
							}
						}
					}
					fetchTimelineForRow(capturedPos, capturedMatchID, capturedPartID)
				}()
				return false
			}
			rowsMu.Lock()
			bgStoppedByQuota = true
			timelineMissed = true
			rowsMu.Unlock()
			return true
		}

		// shouldIndexSkip 判断本地小索引命中的对局是否可直接跳过（不计入 20/40 详情上限）：
		// - Excluded（重开/极短局）直接跳过；
		// - 非目标英雄直接跳过；
		// - 同英雄异位对局：若已有同位置或异位样本则跳过，否则保留首场用于立即展示。
		shouldIndexSkip := func(idxEntry specialistMatchIndexEntry, onRoleCount int) bool {
			if idxEntry.Excluded {
				return true
			}
			if idxEntry.ChampionID != championID {
				return true
			}
			if position != "" && idxEntry.Position != position {
				return onRoleCount > 0 || offRoleCandidateAdded
			}
			return false
		}

		markConsumed := func(mid string) {
			if consumedMatchIDs == nil {
				consumedMatchIDs = make(map[string]bool)
			}
			consumedMatchIDs[mid] = true
		}

		detailPhaseStart := p.nowTime()
		dispatchIdx := nextMatchIdx
		settledIdx := make(map[int]bool)
		advanceFrontier := func() {
			for settledIdx[nextMatchIdx] {
				delete(settledIdx, nextMatchIdx)
				nextMatchIdx++
			}
		}

		inFlight := make(map[int]bool, specialistMatchConcurrency)
		resultCh := make(chan specialistStreamResult, specialistMatchConcurrency)
		stopDispatch := false
		// hardRateLimited 表示已收到上游 429 或窗口剩余额度已归零，此时连预留时间线也不可用，已在途成功详情暂存待续扫；
		// 若仅前台触及 10 次可见行预留线（remaining>0），已在途 200 返回的合格对局仍须立即消费并走预留额度拉取时间线。
		hardRateLimited := false

		// processMatchDetail 消费单场已返回的对局详情；合格对局立即启动时间线并发布。
		processMatchDetail := func(seqIdx int, mid string, match *riotMatch, detailErr error, targetBudget bool) {
			if detailErr != nil {
				if errors.Is(detailErr, context.Canceled) {
					if targetBudget {
						target.mu.Lock()
						target.releaseTargetDetailBudgetLocked(1)
						target.mu.Unlock()
					}
					scanComplete = false
					return
				}
				recordFailure("match_detail", detailErr)
				consecutiveDetailFailures++
				scanComplete = false
				if failures.isRateLimited() {
					if targetBudget {
						target.mu.Lock()
						target.releaseTargetDetailBudgetLocked(1)
						target.mu.Unlock()
					}
					hardRateLimited = true
					stopDispatch = true
					return
				}
				if targetBudget {
					detailReadsThisPlayer++
				}
				settledIdx[seqIdx] = true
				advanceFrontier()
				if consecutiveDetailFailures >= specialistMatchFailureLimit {
					stopDispatch = true
				}
				return
			}

			consecutiveDetailFailures = 0
			if targetBudget {
				detailReadsThisPlayer++
			}
			markConsumed(mid)
			settledIdx[seqIdx] = true
			advanceFrontier()

			elapsedDetailMS := max(0, p.nowTime().Sub(detailPhaseStart).Milliseconds())
			rowsMu.Lock()
			if firstDetailAnyMS < 0 {
				firstDetailAnyMS = elapsedDetailMS
			}
			rowsMu.Unlock()

			participant, found := specialistParticipant(match, account.PUUID)
			if !found {
				recordFailure("match_participant", errors.New("Riot match detail is missing the requested participant"))
				scanComplete = false
				return
			}
			positionKey := canonicalSpecialistPosition(riotPositionKey(participant))
			opponent := specialistOpponent(match, participant, positionKey)
			// R345 P6-3 + R346 P4：过滤重开、提前投降及极短局（< 5 分钟），记入小索引排除标记并继续往后补取。
			if isSpecialistExcludedShortOrRemakeMatch(match) {
				p.storeSpecialistMatchIndexEntry(mid, account.PUUID, participant.ChampionID, positionKey, opponent.ChampionID, true)
				freshSummaries = append(freshSummaries, specialistMatchSummary{
					matchID:            mid,
					championID:         participant.ChampionID,
					position:           positionKey,
					opponentChampionID: opponent.ChampionID,
					gameCreated:        match.Info.GameCreation,
					excluded:           true,
				})
				return
			}
			// 写入对局小索引（含对位英雄 ID，有条数上限），供下次切换英雄过滤与同对位反查。
			p.storeSpecialistMatchIndexEntry(mid, account.PUUID, participant.ChampionID, positionKey, opponent.ChampionID, false)
			freshSummaries = append(freshSummaries, specialistMatchSummary{
				matchID:            mid,
				championID:         participant.ChampionID,
				position:           positionKey,
				opponentChampionID: opponent.ChampionID,
				gameCreated:        match.Info.GameCreation,
			})
			if participant.ChampionID != championID {
				probedWithoutMatch++
				return
			}
			if position != "" && positionKey != position {
				probedWithoutMatch++
				// R346 P4：前 10 场（或尚未找到任何样本时）一旦发现同英雄异位合格对局，立即拉取时间线并发布展示，
				// 同时继续在剩余额度内（最多 20 场）后台查找同位置合格对局。
				rowsMu.Lock()
				curOnRole := countOnRoleCandidatesLocked()
				rowsMu.Unlock()
				if curOnRole == 0 && !offRoleCandidateAdded {
					offRoleCandidateAdded = true
					rowsMu.Lock()
					if firstDetailMS < 0 {
						firstDetailMS = elapsedDetailMS
					}
					rowsMu.Unlock()
					if enqueueCandidateTimeline(seqIdx, match, mid, participant, opponent, positionKey) {
						stopDispatch = true
					}
				}
				return
			}

			// 同位置合格对局：立即拉取时间线并排在异位对局之前发布。
			rowsMu.Lock()
			if firstDetailMS < 0 {
				firstDetailMS = elapsedDetailMS
			}
			rowsMu.Unlock()
			if enqueueCandidateTimeline(seqIdx, match, mid, participant, opponent, positionKey) {
				stopDispatch = true
			}
		}

		type pendingDispatch struct {
			seqIdx  int
			matchID string
			cached  bool
		}

		// dispatchAvailable 补满当前可用并发槽（已锁定或停留补齐时最多 3 个在途详情请求；未锁定初始扫描不论剩余多少额度一律并发 1 且只取 1 条完整行即停）。
		dispatchAvailable := func() {
			for !stopDispatch && dispatchIdx < len(matchIDs) {
				single_row_mode := false
				if !flight.locked.Load() && !flight.background.Load() {
					if !flight.dwell_refill.Load() {
						single_row_mode = true
					} else {
						best_rem, _ := p.max_available_specialist_quota(p.clusterHost(), p.nowTime())
						if best_rem < specialistOpponentRankMinRemaining {
							single_row_mode = true
						}
					}
				}

				rowsMu.Lock()
				onRoleCount := countOnRoleCandidatesLocked()
				total_cand := len(candidates)
				cur_pub := publishedCount
				stoppedBg := bgStoppedByQuota
				missedTL := timelineMissed
				rowsMu.Unlock()

				if single_row_mode && (cur_pub >= 1 || total_cand >= 1) {
					rowsMu.Lock()
					unlocked_single_stop = true
					rowsMu.Unlock()
					stopDispatch = true
					return
				}
				if onRoleCount >= specialistRunePerPlayerMax {
					stopDispatch = true
					return
				}
				if detailReadsThisPlayer >= specialistRuneMatchScanMax && onRoleCount > 0 {
					stopDispatch = true
					return
				}
				if detailReadsThisPlayer+len(inFlight) >= specialistPlayerDetailCap {
					return
				}
				if scanCtx.Err() != nil || flight.stopAfterBatch.Load() || stoppedBg || missedTL || failures.isRateLimited() {
					scanComplete = false
					stopDispatch = true
					return
				}
				if consecutiveDetailFailures >= specialistMatchFailureLimit {
					scanComplete = false
					stopDispatch = true
					return
				}

				// 先免费消化队首的已消费项、本地小索引跳过项与上次续扫保留的预取详情（均不占用并发 3 与 20/40 预算）。
				consumedFree := false
				for dispatchIdx < len(matchIDs) {
					mid := matchIDs[dispatchIdx]
					if consumedMatchIDs != nil && consumedMatchIDs[mid] {
						settledIdx[dispatchIdx] = true
						dispatchIdx++
						advanceFrontier()
						consumedFree = true
						continue
					}
					if idxEntry, ok := p.lookupSpecialistMatchIndex(mid, account.PUUID); ok && shouldIndexSkip(idxEntry, onRoleCount) {
						freshSummaries = append(freshSummaries, specialistMatchSummary{
							matchID:    mid,
							championID: idxEntry.ChampionID,
							position:   idxEntry.Position,
							excluded:   idxEntry.Excluded,
						})
						if !idxEntry.Excluded {
							probedWithoutMatch++
						}
						markConsumed(mid)
						settledIdx[dispatchIdx] = true
						dispatchIdx++
						advanceFrontier()
						consumedFree = true
						continue
					}
					if prefetchedMatches != nil {
						if m, ok := prefetchedMatches[mid]; ok && m != nil {
							delete(prefetchedMatches, mid)
							seqIdx := dispatchIdx
							dispatchIdx++
							processMatchDetail(seqIdx, mid, m, nil, false)
							consumedFree = true
							break
						}
					}
					break
				}
				if consumedFree {
					continue
				}
				if dispatchIdx >= len(matchIDs) {
					return
				}

				// 计算当前允许的总在途详情上限（<=3，并受单人 20 场、全目标 40 场、连续失败与剩余所需同位置数约束）。
				playerRemaining := specialistPlayerDetailCap - (detailReadsThisPlayer + len(inFlight))
				target.mu.Lock()
				targetRemaining := specialistTargetSwapDetailCap - target.detailReads
				target.mu.Unlock()
				if playerRemaining <= 0 || targetRemaining <= 0 {
					return
				}
				conc_cap := specialistMatchConcurrency
				if single_row_mode {
					conc_cap = 1
				}
				maxTotalInFlight := min(conc_cap, specialistMatchFailureLimit-consecutiveDetailFailures)
				if single_row_mode {
					maxTotalInFlight = min(maxTotalInFlight, 1-total_cand)
				} else if onRoleCount > 0 {
					maxTotalInFlight = min(maxTotalInFlight, specialistRunePerPlayerMax-onRoleCount)
					if detailReadsThisPlayer < specialistRuneMatchScanMax {
						maxTotalInFlight = min(maxTotalInFlight, specialistRuneMatchScanMax-detailReadsThisPlayer)
					}
				}
				slotsToFill := min(maxTotalInFlight-len(inFlight), playerRemaining, targetRemaining)
				if slotsToFill <= 0 {
					return
				}

				// 后台预取若已有在途请求且剩余额度紧张，先等在途返回再决策，避免把时间线预留额度全拆给详情。
				isBg := flight.background.Load()
				if isBg && len(inFlight) > 0 {
					qview := p.specialist_route_quota(p.clusterHost(), p.nowTime(), true)
					if specialistBgPrefetchStopAt-qview.effective_used <= 2*len(inFlight)+1 {
						return
					}
				}

				// 收集本次要派发的真实详情项（穿插其间的索引跳过项不占预算）。
				toLaunch := make([]pendingDispatch, 0, slotsToFill)
				uncachedWant := 0
				scanPos := dispatchIdx
				for scanPos < len(matchIDs) && len(toLaunch) < slotsToFill {
					mid := matchIDs[scanPos]
					if consumedMatchIDs != nil && consumedMatchIDs[mid] {
						settledIdx[scanPos] = true
						scanPos++
						continue
					}
					if idxEntry, ok := p.lookupSpecialistMatchIndex(mid, account.PUUID); ok && shouldIndexSkip(idxEntry, onRoleCount) {
						freshSummaries = append(freshSummaries, specialistMatchSummary{
							matchID:    mid,
							championID: idxEntry.ChampionID,
							position:   idxEntry.Position,
							excluded:   idxEntry.Excluded,
						})
						if !idxEntry.Excluded {
							probedWithoutMatch++
						}
						markConsumed(mid)
						settledIdx[scanPos] = true
						scanPos++
						continue
					}
					if prefetchedMatches != nil {
						if _, ok := prefetchedMatches[mid]; ok {
							break
						}
					}
					cached := p.hasCachedSpecialistMatch(mid)
					if !cached {
						uncachedWant++
					}
					toLaunch = append(toLaunch, pendingDispatch{
						seqIdx:  scanPos,
						matchID: mid,
						cached:  cached,
					})
					scanPos++
				}
				advanceFrontier()
				if len(toLaunch) == 0 {
					dispatchIdx = scanPos
					continue
				}

				// 原子预占全目标 40 场详情预算。
				target.mu.Lock()
				reservedTargetBudget := target.reserveTargetDetailBudgetLocked(len(toLaunch))
				target.mu.Unlock()
				if reservedTargetBudget == 0 {
					stopDispatch = true
					return
				}

				// 一次性为本轮补槽按「额度来源 + host」预占 Riot 扫描额度，保证释放精确归还原归属且绝不重复释放。
				granted := 0
				var scan_ticket *specialist_quota_reservation
				if uncachedWant > 0 {
					wantQuota := min(uncachedWant, reservedTargetBudget)
					if wantQuota > 0 {
						var snap riotQuotaSnapshot
						granted, snap, scan_ticket = p.reserve_specialist_scan_quota_ticket(p.clusterHost(), p.nowTime(), wantQuota, isBg)
						if granted == 0 {
							target.mu.Lock()
							target.releaseTargetDetailBudgetLocked(reservedTargetBudget)
							target.mu.Unlock()
							scanComplete = false
							stopDispatch = true
							if isBg {
								rowsMu.Lock()
								bgStoppedByQuota = true
								rowsMu.Unlock()
							} else {
								if snap.remaining <= 0 {
									hardRateLimited = true
								}
								rowsMu.Lock()
								rateLimitedReset = laterTime(rateLimitedReset, snap.resetAt)
								rowsMu.Unlock()
								failures.recordWithReset(errThrottled, snap.resetAt)
							}
							return
						}
					}
				}

				usedGranted := 0
				usedTargetBudget := 0
				launched := 0
				for _, task := range toLaunch {
					if usedTargetBudget >= reservedTargetBudget {
						break
					}
					reservedQuota := false
					if !task.cached {
						if usedGranted >= granted {
							break
						}
						reservedQuota = true
						usedGranted++
					}
					usedTargetBudget++
					launched++
					inFlight[task.seqIdx] = true
					dispatchIdx = task.seqIdx + 1

					capturedTask := task
					capturedReserved := reservedQuota
					captured_scan_ticket := scan_ticket
					go func() {
						defer recoverPanic("specialist_runes.streamMatchDetail")
						if capturedReserved && captured_scan_ticket != nil {
							defer captured_scan_ticket.release(1)
						}
						stepCtx, cancelStep := specialistStepContext(scanCtx, specialistMatchDetailTimeout)
						m, detailErr := p.matchByID(stepCtx, capturedTask.matchID)
						cancelStep()
						resultCh <- specialistStreamResult{
							seqIdx:       capturedTask.seqIdx,
							matchID:      capturedTask.matchID,
							targetBudget: true,
							match:        m,
							err:          detailErr,
						}
					}()
				}
				if granted > usedGranted && scan_ticket != nil {
					scan_ticket.release(granted - usedGranted)
				}
				if reservedTargetBudget > usedTargetBudget {
					target.mu.Lock()
					target.releaseTargetDetailBudgetLocked(reservedTargetBudget - usedTargetBudget)
					target.mu.Unlock()
				}
				if launched == 0 {
					scanComplete = false
					stopDispatch = true
					return
				}
				// 已发起新任务，等待任意在途完成或下轮循环再检视槽位。
				return
			}
		}

		for {
			dispatchAvailable()
			if len(inFlight) == 0 {
				break
			}
			// 阻塞等待任一场详情先返回，随后非阻塞取出同时就绪的通道项按原顺序稳定消费。
			firstRes := <-resultCh
			readyBatch := make([]specialistStreamResult, 1, specialistMatchConcurrency)
			readyBatch[0] = firstRes
			for len(readyBatch) < len(inFlight) {
				select {
				case extra := <-resultCh:
					readyBatch = append(readyBatch, extra)
				default:
					goto drained
				}
			}
		drained:
			if len(readyBatch) > 1 {
				sort.Slice(readyBatch, func(i, j int) bool {
					return readyBatch[i].seqIdx < readyBatch[j].seqIdx
				})
			}

			for _, res := range readyBatch {
				delete(inFlight, res.seqIdx)
				// 若已因上游 429/零额度、后台70或取消止损，将收尾返回的成功详情存入 prefetchedMatches 供续扫零重复复用，失败则归还目标预算。
				// 若仅前台触及 10 次可见行预留线（remaining>0），已在途 200 返回的合格详情继续走 processMatchDetail 并用预留额度拉时间线。
				if stopDispatch && (hardRateLimited || bgStoppedByQuota || scanCtx.Err() != nil || flight.stopAfterBatch.Load()) {
					if res.err == nil && res.match != nil {
						if prefetchedMatches == nil {
							prefetchedMatches = make(map[string]*riotMatch)
						}
						prefetchedMatches[res.matchID] = res.match
						if res.targetBudget {
							detailReadsThisPlayer++
						}
					} else if res.targetBudget {
						target.mu.Lock()
						target.releaseTargetDetailBudgetLocked(1)
						target.mu.Unlock()
					}
					continue
				}
				processMatchDetail(res.seqIdx, res.matchID, res.match, res.err, res.targetBudget)
			}
		}

		// 等待本轮所有在途时间线完成并发布完整行。
		tlWG.Wait()
		publishCompletePrefix()

		if !flight.locked.Load() && !flight.background.Load() {
			rowsMu.Lock()
			if !flight.dwell_refill.Load() && publishedCount >= 1 {
				unlocked_single_stop = true
			} else if flight.dwell_refill.Load() && publishedCount >= 1 {
				best_rem, _ := p.max_available_specialist_quota(p.clusterHost(), p.nowTime())
				if best_rem < specialistOpponentRankMinRemaining {
					unlocked_single_stop = true
				}
			}
			rowsMu.Unlock()
		}

		rowsMu.Lock()
		bgStopped := bgStoppedByQuota
		missed := timelineMissed
		onRoleTotal := countOnRoleCandidatesLocked()
		rowsMu.Unlock()

		// 若刚因后台 70 阈值停下，但此时已被前台并入提升为前台，则继续扫完剩余对局。
		target.mu.Lock()
		underTargetCap := target.detailReads < specialistTargetSwapDetailCap
		target.mu.Unlock()
		if bgStopped && !flight.background.Load() && scanCtx.Err() == nil && (missed || (onRoleTotal < specialistRunePerPlayerMax && detailReadsThisPlayer < specialistPlayerDetailCap && underTargetCap && nextMatchIdx < len(matchIDs))) {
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
	pinned_ctx := riotPinnedIdentityContext(ctx)
	key := riotAccountMemoryKey(pinned_ctx, gameName, tagLine)
	p.accountMu.Lock()
	cached, ok := p.accountCache[key]
	p.accountMu.Unlock()
	if ok && cached.err == nil && now.Before(cached.expiresAt) {
		return true
	}
	id_disk := p.ensure_identity_disk()
	if id_disk != nil {
		identity := "account:" + strings.ToLower(gameName+"#"+tagLine)
		disk_key := p.identityContextKey(pinned_ctx, identity)
		id_disk.mu.Lock()
		mem_entry, mem_ok := id_disk.entries[disk_key]
		id_disk.mu.Unlock()
		if mem_ok && id_disk.cacheNow().Before(mem_entry.ExpiresAt) {
			return true
		}
		if entry, err := id_disk.readDisk(disk_key); err == nil && id_disk.cacheNow().Before(entry.ExpiresAt) {
			return true
		}
		if _, shared_ok := p.lookup_shared_key_account_disk(pinned_ctx, identity); shared_ok {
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

// has_cached_specialist_timeline 检查指定对局的时间线加点/出门装是否已存在于本地内存或磁盘缓存，命中时无需预占 Riot 时间线额度。
func (p *riotProvider) has_cached_specialist_timeline(match_id string) bool {
	if p == nil || !validRiotMatchID(match_id) {
		return false
	}
	p.specialistMu.Lock()
	cache := p.starterCache
	p.specialistMu.Unlock()
	if cache == nil {
		return false
	}
	key := runeStarterCacheKey(match_id)
	cache.mu.Lock()
	entry, ok := cache.entries[key]
	cache.mu.Unlock()
	if ok && cache.cacheNow().Before(entry.ExpiresAt) {
		return true
	}
	if disk_entry, err := cache.readDisk(key); err == nil && cache.cacheNow().Before(disk_entry.ExpiresAt) {
		return true
	}
	return false
}

// lookup_specialist_ranked_ids 复用 30 分钟内已获取过的同选手排位对局列表，避免跨英雄或续扫时重复请求 /ids。
func (p *riotProvider) lookup_specialist_ranked_ids(puuid string, want_count int, now time.Time) ([]string, bool) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" || want_count <= 0 {
		return nil, false
	}
	root := p.root_riot_provider()
	root.specialistMu.Lock()
	defer root.specialistMu.Unlock()
	if root.specialist_ranked_ids == nil {
		return nil, false
	}
	pruneTTLCache(root.specialist_ranked_ids, now, 256, func(v specialist_ranked_ids_cache_entry) time.Time { return v.expires_at })
	entry, ok := root.specialist_ranked_ids[puuid]
	if !ok || !now.Before(entry.expires_at) {
		delete(root.specialist_ranked_ids, puuid)
		return nil, false
	}
	// 当已缓存请求条数 >= 本次所需条数，或返回条数少于当时请求条数（代表选手历史总排位不足该数量）时可直接复用。
	if entry.requested_count < want_count && len(entry.ids) >= entry.requested_count {
		return nil, false
	}
	limit := min(len(entry.ids), want_count)
	return append([]string(nil), entry.ids[:limit]...), true
}

func (p *riotProvider) cache_specialist_ranked_ids(puuid string, ids []string, requested_count int, fetched_at time.Time) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" || requested_count <= 0 {
		return
	}
	root := p.root_riot_provider()
	root.specialistMu.Lock()
	defer root.specialistMu.Unlock()
	if root.specialist_ranked_ids == nil {
		root.specialist_ranked_ids = make(map[string]specialist_ranked_ids_cache_entry)
	}
	if prev, ok := root.specialist_ranked_ids[puuid]; ok && fetched_at.Before(prev.expires_at) && len(prev.ids) > len(ids) && prev.requested_count > requested_count {
		return
	}
	root.specialist_ranked_ids[puuid] = specialist_ranked_ids_cache_entry{
		expires_at:      fetched_at.Add(specialistRecentSummaryTTL),
		requested_count: requested_count,
		ids:             append([]string(nil), ids...),
	}
	pruneTTLCache(root.specialist_ranked_ids, fetched_at, 256, func(v specialist_ranked_ids_cache_entry) time.Time { return v.expires_at })
}

// maybeStartSpecialistBackgroundPrefetchLocked 在 120s 窗口已用 < 60 时，
// 启动单协程按顺序一位一位后台预取当前目标尚未扫描的选手，达到 70 立即停止。
func (p *riotProvider) maybeStartSpecialistBackgroundPrefetchLocked(target *specialistTargetState) {
	if p.specialistClosed.Load() || target.retired || target.bgRunning {
		return
	}
	hasIdle := false
	prefetchCap := min(specialistRunePlayerLimit, len(target.players))
	for i := 0; i < prefetchCap; i++ {
		s := target.players[i]
		if s.state == specialistPlayerStateIdle && s.flight == nil {
			hasIdle = true
			break
		}
	}
	if !hasIdle {
		return
	}
	qview_start := p.specialist_route_quota(p.clusterHost(), p.nowTime(), true)
	if qview_start.effective_used >= specialistBgPrefetchStartMax {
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
			qview_loop := p.specialist_route_quota(p.clusterHost(), p.nowTime(), true)
			if qview_loop.effective_used >= specialistBgPrefetchStopAt {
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
			limit := min(specialistRunePlayerLimit, len(target.players))
			for i := 0; i < limit; i++ {
				s := target.players[i]
				if s.state == specialistPlayerStateIdle && s.flight == nil {
					nextIdx = i
					scanCtx, scanCancel = context.WithCancel(activeCtx)
					flight = &specialistPlayerFlight{
						done:      make(chan struct{}),
						keepAlive: true,
						cancel:    scanCancel,
					}
					flight.background.Store(true)
					flight.locked.Store(true)
					flight.enemyChampionID.Store(target.activeEnemy)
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
		// R349 P1：只续当前活跃英雄下当前正在查看的选手，绝不给已离开的英雄或已切走的选手补扫。
		if p.specialistClosed.Load() || !p.is_strictly_active_specialist_target(target.key) {
			return
		}
		target.mu.Lock()
		target.resumeTimer = nil
		target.resumeAt = time.Time{}
		if p.specialistClosed.Load() || target.retired {
			target.mu.Unlock()
			return
		}
		focus_idx := target.active_player_idx
		if focus_idx < 0 || focus_idx >= len(target.players) {
			target.mu.Unlock()
			return
		}
		s := target.players[focus_idx]
		if s.state != specialistPlayerStateWaiting || s.flight != nil {
			target.mu.Unlock()
			return
		}
		is_locked := target.active_locked
		if s.low_quota_paused && !is_locked {
			best_rem, next_rec := p.max_available_specialist_quota(p.clusterHost(), p.nowTime())
			if best_rem < specialistOpponentRankMinRemaining {
				if !next_rec.After(p.nowTime()) {
					next_rec = p.nowTime().Add(5 * time.Second)
				}
				s.waitUntil = next_rec
				s.expiresAt = next_rec
				p.scheduleSpecialistAutoResumeLocked(target, next_rec)
				target.mu.Unlock()
				return
			}
		}
		was_low := s.low_quota_paused
		s.low_quota_paused = false
		activeCtx := target.ensureActiveContextLocked()
		scanCtx, scanCancel := context.WithCancel(activeCtx)
		flight := &specialistPlayerFlight{
			done:      make(chan struct{}),
			keepAlive: true,
			cancel:    scanCancel,
		}
		flight.background.Store(false)
		flight.locked.Store(is_locked)
		if is_locked && target.activeEnemy > 0 {
			flight.enemyChampionID.Store(target.activeEnemy)
		}
		s.flight = flight
		s.state = specialistPlayerStateScanning
		s.low_quota_refilling = was_low && len(s.runes) > 0
		s.waitUntil = time.Time{}
		playerIdx := focus_idx
		goSafe("specialist-auto-resume", func() {
			defer scanCancel()
			p.runSpecialistPlayerScan(scanCtx, target, playerIdx, flight)
		})
		target.mu.Unlock()
	})
}

// stopUnlockedSpecialistFlightIfOrphaned 在未锁定（locked=0）请求尚未挂载 waiter 前即取消时，
// 若目标槽位仍有无等待者的未锁定在途扫描，立即触发止损标记并取消上下文，避免孤儿扫描继续拉取后续对局。
func (p *riotProvider) stopUnlockedSpecialistFlightIfOrphaned(championID int64, position string, playerIndex int) {
	if p == nil || championID <= 0 {
		return
	}
	key := specialistRuneKey(championID, position)
	p.specialistMu.Lock()
	target := p.specialistTargets[key]
	p.specialistMu.Unlock()
	if target == nil {
		return
	}
	var cancelFn context.CancelFunc
	target.mu.Lock()
	if playerIndex < 0 {
		playerIndex = 0
	}
	if playerIndex < len(target.players) {
		fl := target.players[playerIndex].flight
		if fl != nil && !fl.locked.Load() && fl.waiters == 0 && !fl.abandoned && fl.cancel != nil {
			fl.abandoned = true
			fl.stopAfterBatch.Store(true)
			cancelFn = fl.cancel
		}
	}
	target.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
}

// canQuerySpecialistOpponentRank 检查当前实际使用线路上 kr 平台主机（platformHost）的 120 秒窗口剩余可用额度是否 >= 40；
// 对手段位走 kr 主机，与 asia 是独立桶，低于 40 时延后对手段位查询。
func (p *riotProvider) canQuerySpecialistOpponentRank(now time.Time) bool {
	if p == nil {
		return false
	}
	view := p.specialist_route_quota(p.platformHost(), now, false)
	return view.effective_rem >= specialistOpponentRankMinRemaining
}

// startSpecialistDiskRefreshLocked 在磁盘行缓存命中并立显后，启动后台静默查新协程：
// 只检查比本地已缓存对局更新的对局，有新合格对局才增量插入、递增 revision 并更新磁盘；无新对局则保持不变并收敛 backgroundPending。
func (p *riotProvider) startSpecialistDiskRefreshLocked(target *specialistTargetState, playerIndex int, slot *specialistPlayerSlot, locked bool, enemyID int64) {
	if p == nil || target == nil || slot == nil || p.specialistClosed.Load() || target.retired || slot.diskRefreshRunning {
		return
	}
	activeCtx := target.ensureActiveContextLocked()
	slot.diskRefreshRunning = true
	player := slot.meta
	championID := target.championID
	championName := target.championName
	position := target.position
	knownPUUID := strings.TrimSpace(slot.puuid)
	existingRows := cloneSpecialistRunes(slot.runes)
	goSafe("specialist-disk-refresh", func() {
		p.runSpecialistDiskRefresh(activeCtx, target, playerIndex, player, championID, championName, position, knownPUUID, existingRows, locked, enemyID)
	})
}

func (p *riotProvider) runSpecialistDiskRefresh(
	activeCtx context.Context,
	target *specialistTargetState,
	playerIndex int,
	player championTopPlayer,
	championID int64,
	championName string,
	position string,
	knownPUUID string,
	existingRows []gameplayRecommendationRune,
	locked bool,
	enemyID int64,
) {
	defer func() {
		target.mu.Lock()
		if playerIndex >= 0 && playerIndex < len(target.players) {
			slot := target.players[playerIndex]
			slot.diskRefreshRunning = false
			slot.broadcastLocked()
		}
		target.mu.Unlock()
	}()

	if p == nil || p.specialistClosed.Load() || activeCtx.Err() != nil || !p.isSpecialistTargetActive(target.key) {
		return
	}
	if strings.TrimSpace(player.Name) == "" || strings.TrimSpace(player.Tagline) == "" {
		return
	}

	existingMatchIDs := make(map[string]bool, len(existingRows))
	for _, r := range existingRows {
		if mid := strings.TrimSpace(r.runeMatchID); mid != "" {
			existingMatchIDs[mid] = true
		}
	}

	// 若当前实际线路剩余额度紧张（<= 10 次可见行预留），静默放弃查新，不扰动已有行。
	qview := p.specialist_route_quota(p.clusterHost(), p.nowTime(), false)
	if qview.snap.limit > specialistVisibleSkillReserve && qview.effective_rem <= specialistVisibleSkillReserve {
		return
	}

	puuid := knownPUUID
	if puuid == "" {
		accCtx, accCancel := specialistStepContext(activeCtx, specialistAccountTimeout)
		accCtx = withRiotAccountTTL(accCtx, specialistAccountCacheTTL)
		accCtx = context.WithValue(accCtx, riotPassiveAccountLookupKey{}, true)
		acc, err := p.accountByRiotID(accCtx, player.Name, player.Tagline)
		accCancel()
		if err != nil || strings.TrimSpace(acc.PUUID) == "" || activeCtx.Err() != nil {
			return
		}
		puuid = strings.TrimSpace(acc.PUUID)
		target.mu.Lock()
		if playerIndex >= 0 && playerIndex < len(target.players) && target.players[playerIndex].puuid == "" {
			target.players[playerIndex].puuid = puuid
		}
		target.mu.Unlock()
	}

	idsCtx, idsCancel := specialistStepContext(activeCtx, specialistMatchIDsTimeout)
	rawIDs, err := p.matchIDsFiltered(idsCtx, puuid, 0, specialistRuneMatchIDCount, 420, "ranked")
	idsCancel()
	if err != nil || len(rawIDs) == 0 || activeCtx.Err() != nil {
		return
	}
	p.cache_specialist_ranked_ids(puuid, rawIDs, specialistRuneMatchIDCount, p.nowTime())

	// 只检查排在已缓存对局之前的新对局 ID（遇到任一已缓存 matchID 即停止，最多查前 specialistRuneMatchScanMax 场）。
	newIDs := make([]string, 0, specialistRunePerPlayerMax)
	for _, rawID := range rawIDs {
		mid := strings.TrimSpace(rawID)
		if mid == "" {
			continue
		}
		if existingMatchIDs[mid] {
			break
		}
		newIDs = append(newIDs, mid)
		if len(newIDs) >= specialistRuneMatchScanMax {
			break
		}
	}
	if len(newIDs) == 0 {
		return
	}

	var addedRows []gameplayRecommendationRune
	nextKeySeq := len(existingRows)
	for _, mid := range newIDs {
		if activeCtx.Err() != nil || p.specialistClosed.Load() || !p.isSpecialistTargetActive(target.key) {
			break
		}
		if len(addedRows) >= specialistRunePerPlayerMax {
			break
		}
		if idxEntry, ok := p.lookupSpecialistMatchIndex(mid, puuid); ok {
			if idxEntry.Excluded || idxEntry.ChampionID != championID || (position != "" && idxEntry.Position != position) {
				continue
			}
		}
		// 遵守当前实际使用线路额度预留，不打满窗口。
		cur_view := p.specialist_route_quota(p.clusterHost(), p.nowTime(), false)
		if cur_view.snap.limit > specialistVisibleSkillReserve && cur_view.effective_rem <= specialistVisibleSkillReserve {
			break
		}
		detailCtx, detailCancel := specialistStepContext(activeCtx, specialistMatchDetailTimeout)
		m, detailErr := p.matchByID(detailCtx, mid)
		detailCancel()
		if detailErr != nil || m == nil {
			if errors.Is(detailErr, errThrottled) || specialistErrorKind(detailErr) == "rate-limit" {
				break
			}
			continue
		}
		part, found := specialistParticipant(m, puuid)
		if !found {
			continue
		}
		posKey := canonicalSpecialistPosition(riotPositionKey(part))
		opp := specialistOpponent(m, part, posKey)
		if isSpecialistExcludedShortOrRemakeMatch(m) {
			p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, true)
			continue
		}
		p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, false)
		if part.ChampionID != championID || (position != "" && posKey != position) {
			continue
		}
		runeRow, ok := specialistRuneFromParticipant(championID, championName, player, m, part, nextKeySeq)
		if !ok {
			continue
		}
		runeRow.PlayerIndex = playerIndex
		runeRow.Position = posKey
		runeRow.Key = fmt.Sprintf("specialist-%d-new-%d", playerIndex*specialistRunePerPlayerMax+nextKeySeq, m.Info.GameCreation)
		nextKeySeq++
		if opp.ChampionID > 0 {
			runeRow.OpponentChampionID = opp.ChampionID
			runeRow.OpponentChampionName = p.specialistChampionName(opp.ChampionID)
			runeRow.OpponentPlayerName = firstNonEmpty(strings.TrimSpace(opp.RiotIDGameName), strings.TrimSpace(opp.SummonerName))
			runeRow.OpponentTagLine = strings.TrimSpace(opp.RiotIDTagline)
			runeRow.opponentPUUID = strings.TrimSpace(opp.PUUID)
		}
		if validRiotMatchID(mid) && part.ParticipantID > 0 {
			tlCtx, tlCancel := context.WithTimeout(activeCtx, specialistTimelineTimeout)
			tlCtx = withRiotQueueLimit(tlCtx, specialistTimelineTimeout)
			tlData, tlErr := p.specialistMatchTimeline(tlCtx, mid, part.ParticipantID)
			tlCancel()
			if tlErr == nil {
				runeRow.StarterItemIDs = append([]int64{}, tlData.StarterItemIDs...)
				if len(tlData.SkillOrder) > 0 {
					if runeRow.Build == nil {
						runeRow.Build = &gameplayRecommendationBuild{}
					}
					runeRow.Build.SkillOrder = append([]string{}, tlData.SkillOrder...)
				}
			} else if errors.Is(tlErr, errThrottled) || specialistErrorKind(tlErr) == "rate-limit" || activeCtx.Err() != nil {
				break
			}
		}
		runeRow.TimelineSettled = true
		if p.opponentRankScore != nil && runeRow.opponentPUUID != "" && p.canQuerySpecialistOpponentRank(p.nowTime()) {
			rankCtx, rankCancel := context.WithTimeout(activeCtx, specialistOpponentRankSoftWait)
			entry := p.opponentRankScore(rankCtx, runeRow.opponentPUUID)
			rankCancel()
			if entry.known {
				runeRow.OpponentTier = entry.tier
				runeRow.OpponentDivision = entry.division
				if entry.winRateKnown {
					wr := entry.winRate
					runeRow.OpponentWinRate = &wr
				}
			}
		}
		addedRows = append(addedRows, runeRow)
	}

	if len(addedRows) == 0 {
		return
	}

	now := p.nowTime()
	var mergedToDisk []gameplayRecommendationRune
	var ranksPending bool
	target.mu.Lock()
	if playerIndex >= 0 && playerIndex < len(target.players) && !target.retired {
		slot := target.players[playerIndex]
		byMatch := make(map[string]bool, len(slot.runes)+len(addedRows))
		combined := make([]gameplayRecommendationRune, 0, len(slot.runes)+len(addedRows))
		for _, r := range cloneSpecialistRunes(slot.runes) {
			if id := strings.TrimSpace(r.runeMatchID); id != "" {
				byMatch[id] = true
			}
			combined = append(combined, r)
		}
		inserted := 0
		for _, r := range addedRows {
			id := strings.TrimSpace(r.runeMatchID)
			if id != "" && byMatch[id] {
				continue
			}
			if id != "" {
				byMatch[id] = true
			}
			combined = append(combined, r)
			inserted++
		}
		if inserted > 0 {
			focusEnemy := enemyID
			if !locked {
				focusEnemy = 0
			}
			sort.SliceStable(combined, func(i, j int) bool {
				if position != "" {
					iOnRole := canonicalSpecialistPosition(combined[i].Position) == position
					jOnRole := canonicalSpecialistPosition(combined[j].Position) == position
					if iOnRole != jOnRole {
						return iOnRole
					}
				}
				if focusEnemy > 0 {
					iSame := combined[i].OpponentChampionID == focusEnemy
					jSame := combined[j].OpponentChampionID == focusEnemy
					if iSame != jSame {
						return iSame
					}
				}
				return combined[i].PlayedAt > combined[j].PlayedAt
			})
			if len(combined) > specialistRunePerPlayerMax {
				combined = combined[:specialistRunePerPlayerMax]
			}
			slot.runes = combined
			slot.ranksPending = len(collectMissingOpponentRankPUUIDs(combined)) > 0
			ranksPending = slot.ranksPending
			slot.revision++
			mergedToDisk = cloneSpecialistRunes(combined)
		}
	}
	target.mu.Unlock()

	if len(mergedToDisk) > 0 {
		p.writeSpecialistRowsDisk(championID, position, specialistPlayerIdentityKey(player), puuid, mergedToDisk, ranksPending, now)
	}
}

// triggerMissingRanksRetryLocked 当命中缓存但仍有行缺段位时，触发一次异步补取。
func (p *riotProvider) triggerMissingRanksRetryLocked(target *specialistTargetState, playerIndex int, slot *specialistPlayerSlot) {
	if p.specialistClosed.Load() || slot.rankRetryOn || !slot.ranksPending || p.opponentRankScore == nil || !p.canQuerySpecialistOpponentRank(p.nowTime()) {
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
	if len(missing) > 0 && p.opponentRankScore != nil && !p.specialistClosed.Load() && p.canQuerySpecialistOpponentRank(p.nowTime()) {
		retryBatch := newSpecialistOpponentRankBatch(context.Background(), p.opponentRankScore)
		for _, puuid := range missing {
			retryBatch.add(puuid)
		}
		retryBatch.wait.Wait()
		applyAndCheck(retryBatch)
	}

	// 同步刷新兼容缓存 p.specialistCache 及本地行磁盘缓存；目标存在未扫完选手时绝不写入长缓存。
	target.mu.Lock()
	var updatedSlotRows []gameplayRecommendationRune
	var updatedSlotPlayer championTopPlayer
	var updatedSlotPUUID string
	var updatedSlotRanksPending bool
	var updatedSlotReady bool
	if playerIndex >= 0 && playerIndex < len(target.players) {
		s := target.players[playerIndex]
		if s.state == specialistPlayerStateReady && !s.unlocked_single_paused && s.resume == nil && len(s.runes) > 0 {
			updatedSlotReady = true
			updatedSlotRows = cloneSpecialistRunes(s.runes)
			updatedSlotPlayer = s.meta
			updatedSlotPUUID = s.puuid
			updatedSlotRanksPending = s.ranksPending
		}
	}
	champID := target.championID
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
		if s.resume != nil || s.unlocked_single_paused || s.state == specialistPlayerStateWaiting || s.state == specialistPlayerStateScanning || (s.state == specialistPlayerStateIdle && len(s.runes) > 0) {
			anyIncomplete = true
		}
	}
	pos := target.position
	key := target.key
	target.mu.Unlock()

	if updatedSlotReady && !p.specialistClosed.Load() {
		p.writeSpecialistRowsDisk(champID, pos, specialistPlayerIdentityKey(updatedSlotPlayer), updatedSlotPUUID, updatedSlotRows, updatedSlotRanksPending, p.nowTime())
	}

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
		view := p.specialist_route_quota(p.clusterHost(), now, false)
		// 仅在当前实际使用线路的长窗口额度确实耗尽至预留线以内时返回窗口结束时刻，避免误等 2 分钟。
		if view.effective_rem <= specialistVisibleSkillReserve && view.snap.resetAt.After(now) {
			return view.snap.resetAt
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
	if p.specialistFlights[key] == flight && outcome != specialistOutcomeCanceled && (len(result) > 0 || outcome == specialistOutcomeNoPositionSample || outcome == specialistOutcomeRateLimited || outcome == specialistOutcomeTimeout) {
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
	case "timeout":
		f.timedOut = true
	case "canceled":
		f.canceled = true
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
		if errors.Is(ctxErr, context.Canceled) {
			return specialistOutcomeCanceled
		}
		return specialistOutcomeNoPositionSample
	}
	f.mu.Lock()
	timedOut, canceled, throttled, failed := f.timedOut, f.canceled, f.throttled, f.failed
	f.mu.Unlock()
	// 主动取消（前端切英雄/切页断开）一律判 canceled，绝不误判为 upstream-timeout。
	if errors.Is(ctxErr, context.Canceled) {
		return specialistOutcomeCanceled
	}
	// 额度不足永远优先归类为 rate-limited，绝不记成 upstream-timeout。
	if throttled {
		return specialistOutcomeRateLimited
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) || timedOut {
		return specialistOutcomeTimeout
	}
	if canceled && !failed {
		return specialistOutcomeCanceled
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
		if summary.excluded {
			continue
		}
		if summary.championID == championID && canonicalSpecialistPosition(summary.position) == position && strings.TrimSpace(summary.matchID) != "" {
			result = append(result, summary.matchID)
		}
	}
	return result
}

func specialistSummaryAnyPositionCandidates(summaries []specialistMatchSummary, championID int64) []string {
	result := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		if summary.excluded {
			continue
		}
		if summary.championID == championID && strings.TrimSpace(summary.matchID) != "" {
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
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	value := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(value, "timeout") || strings.Contains(value, "deadline") {
		return "timeout"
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

// prependUniqueMatchIDs 将优先对局 ID（如本地小索引直接命中的同对位场次）置前并与后续列表去重合并。
func prependUniqueMatchIDs(front, rest []string) []string {
	out := make([]string, 0, len(front)+len(rest))
	seen := make(map[string]struct{}, len(front)+len(rest))
	appendUnique := func(ids []string) {
		for _, raw := range ids {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	appendUnique(front)
	appendUnique(rest)
	return out
}

// specialistOPGGMatchSummary 表示从 OP.GG 公开对局摘要提取出的最小预筛结构（不消耗 Riot 额度）。
type specialistOPGGMatchSummary struct {
	CreatedAtMS       int64
	EndedAtMS         int64
	GameLengthSeconds int64
	ChampionID        int64
	Position          string
	OpponentChampID   int64
	EnemyChampionIDs  []int64
	HasRankedOrdinal  bool
	RankedOrdinal     int
}

// specialistOPGGPreScreenFunc 允许单测在 riotProvider 上注入自定义 OP.GG 预筛实现以隔离外网并验证闭环。
type specialistOPGGPreScreenFunc func(ctx context.Context, player championTopPlayer, championID int64, position string) ([]specialistOPGGMatchSummary, error)

var specialistOPGGPreScreenHooks sync.Map // map[*riotProvider]specialistOPGGPreScreenFunc

// setSpecialistOPGGPreScreenFetcher 为指定 riotProvider 注入（或传入 nil 清除）OP.GG 零额度预筛测试 hook。
func (p *riotProvider) setSpecialistOPGGPreScreenFetcher(fn specialistOPGGPreScreenFunc) {
	if p == nil {
		return
	}
	if fn == nil {
		specialistOPGGPreScreenHooks.Delete(p)
		return
	}
	specialistOPGGPreScreenHooks.Store(p, fn)
}

type specialistOPGGPreScreenCacheEntry struct {
	fetchedAt time.Time
	summaries []specialistOPGGMatchSummary
}

type specialistOPGGMCPLeaderboardCacheEntry struct {
	fetchedAt   time.Time
	summonerIDs map[string]string // lower(game_name#tagline) -> summoner_id
}

var (
	specialistOPGGCacheMu    sync.Mutex
	specialistOPGGCache      = map[*riotProvider]map[string]specialistOPGGPreScreenCacheEntry{}
	specialistOPGGMCPCacheMu sync.Mutex
	specialistOPGGMCPCache   = map[*riotProvider]map[int64]specialistOPGGMCPLeaderboardCacheEntry{}
)

func clearSpecialistOPGGPreScreenCache(p *riotProvider) {
	if p == nil {
		return
	}
	specialistOPGGCacheMu.Lock()
	delete(specialistOPGGCache, p)
	specialistOPGGCacheMu.Unlock()
	specialistOPGGMCPCacheMu.Lock()
	delete(specialistOPGGMCPCache, p)
	specialistOPGGMCPCacheMu.Unlock()
}

func (p *riotProvider) lookupCachedSpecialistOPGGSummaries(playerKey string, now time.Time) ([]specialistOPGGMatchSummary, bool) {
	if p == nil || playerKey == "" {
		return nil, false
	}
	specialistOPGGCacheMu.Lock()
	defer specialistOPGGCacheMu.Unlock()
	bucket := specialistOPGGCache[p]
	if bucket == nil {
		return nil, false
	}
	entry, ok := bucket[playerKey]
	if !ok || now.Sub(entry.fetchedAt) >= specialistOPGGPreScreenCacheTTL {
		if ok {
			delete(bucket, playerKey)
		}
		return nil, false
	}
	return cloneSpecialistOPGGSummaries(entry.summaries), true
}

func (p *riotProvider) storeCachedSpecialistOPGGSummaries(playerKey string, summaries []specialistOPGGMatchSummary, now time.Time) {
	if p == nil || playerKey == "" {
		return
	}
	specialistOPGGCacheMu.Lock()
	defer specialistOPGGCacheMu.Unlock()
	bucket := specialistOPGGCache[p]
	if bucket == nil {
		bucket = make(map[string]specialistOPGGPreScreenCacheEntry)
		specialistOPGGCache[p] = bucket
	}
	if _, exists := bucket[playerKey]; !exists && len(bucket) >= specialistOPGGPreScreenCacheMax {
		oldestKey := ""
		oldestAt := now
		for k, v := range bucket {
			if oldestKey == "" || v.fetchedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.fetchedAt
			}
		}
		if oldestKey != "" {
			delete(bucket, oldestKey)
		}
	}
	bucket[playerKey] = specialistOPGGPreScreenCacheEntry{
		fetchedAt: now,
		summaries: cloneSpecialistOPGGSummaries(summaries),
	}
}

func cloneSpecialistOPGGSummaries(src []specialistOPGGMatchSummary) []specialistOPGGMatchSummary {
	if len(src) == 0 {
		return nil
	}
	out := make([]specialistOPGGMatchSummary, len(src))
	copy(out, src)
	for i := range out {
		if len(src[i].EnemyChampionIDs) > 0 {
			out[i].EnemyChampionIDs = append([]int64(nil), src[i].EnemyChampionIDs...)
		}
	}
	return out
}

// readSpecialistOPGGPlayerPage 复用 championProvider 的公开 HTTP 通道读取 OP.GG 公开召唤师页与对局摘要：
// 严格不携带 Cookie、不跟随跳转、不发送任何本机账号凭据，并受 featureGateOPGG 与离线测试 Transport 约束。
func (p *riotProvider) readSpecialistOPGGPlayerPage(ctx context.Context, gameName, tagLine, method, action string, body []byte) ([]byte, error) {
	if p == nil || p.champions == nil || !p.champions.featureGates.enabled(featureGateOPGG) {
		return nil, errors.New("opgg-prescreen-disabled")
	}
	baseClient := p.champions.httpClient()
	if baseClient == nil {
		return nil, errors.New("opgg-prescreen-no-client")
	}
	endpoint := "https://" + opggPageHost + "/zh-cn/lol/summoners/kr/" + url.PathEscape(strings.TrimSpace(gameName)+"-"+strings.TrimSpace(tagLine))
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Cache-Control", "no-cache")
	if action != "" {
		req.Header.Set("Next-Action", action)
		req.Header.Set("Accept", "text/x-component")
		req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	}
	client := *baseClient
	client.Jar = nil
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return errors.New("opgg-profile-redirect") }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &riotStatusError{message: fmt.Sprintf("OP.GG profile HTTP %d", resp.StatusCode), status: resp.StatusCode}
	}
	return readLimited(resp.Body, opggGamesResponseMax)
}

func opggAnyInt64(value any) int64 {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0
		}
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func opggAnyString(value any) string {
	s, _ := value.(string)
	return strings.TrimSpace(s)
}

func opggParseTimestampMS(value any) (int64, string) {
	switch v := value.(type) {
	case string:
		raw := strings.TrimSpace(v)
		if raw == "" {
			return 0, ""
		}
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed.UnixMilli(), raw
		}
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return parsed.UnixMilli(), raw
		}
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return normalizeEpochMillis(n), ""
		}
	default:
		if n := opggAnyInt64(value); n > 0 {
			return normalizeEpochMillis(n), ""
		}
	}
	return 0, ""
}

func opggTeamIdentity(node map[string]any) string {
	if node == nil {
		return ""
	}
	if key := opggAnyString(node["team_key"]); key != "" {
		return strings.ToUpper(key)
	}
	if key := opggAnyString(node["teamKey"]); key != "" {
		return strings.ToUpper(key)
	}
	if id := opggAnyInt64(node["team_id"]); id > 0 {
		return strconv.FormatInt(id, 10)
	}
	if id := opggAnyInt64(node["teamId"]); id > 0 {
		return strconv.FormatInt(id, 10)
	}
	return ""
}

func opggParticipantChampionID(node map[string]any) int64 {
	if node == nil {
		return 0
	}
	if id := opggAnyInt64(node["champion_id"]); id > 0 {
		return id
	}
	return opggAnyInt64(node["championId"])
}

func opggParticipantPosition(node map[string]any) string {
	if node == nil {
		return ""
	}
	pos := opggAnyString(node["position"])
	if pos == "" {
		pos = opggAnyString(node["lane"])
	}
	return canonicalSpecialistPosition(pos)
}

func opggParticipantPUUID(node map[string]any) string {
	if node == nil {
		return ""
	}
	if id := opggAnyString(node["puuid"]); id != "" {
		return id
	}
	if summoner, ok := node["summoner"].(map[string]any); ok {
		if id := opggAnyString(summoner["puuid"]); id != "" {
			return id
		}
	}
	return ""
}

// parseOPGGMatchSummaries 兼容解析 OP.GG Next.js Flight 流与纯 JSON 格式的对局列表，
// 提取每场单双排的开局/结束时间、时长、己方英雄/分路及敌方对位/阵容英雄；格式异常时返回错误供静默降级。
func parseOPGGMatchSummaries(data []byte, profileID string, startOrdinal int) ([]specialistOPGGMatchSummary, string, int, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, "", startOrdinal, errors.New("opgg-summaries-empty")
	}
	var (
		rows     []any
		flight   *opggPlayerPage
		usePlane bool
	)
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var plain any
		if err := json.Unmarshal(trimmed, &plain); err != nil {
			return nil, "", startOrdinal, err
		}
		switch v := plain.(type) {
		case map[string]any:
			rawRows, ok := v["data"].([]any)
			if !ok {
				return nil, "", startOrdinal, errors.New("opgg-summaries-json-data")
			}
			rows = rawRows
			usePlane = true
		case []any:
			rows = v
			usePlane = true
		default:
			return nil, "", startOrdinal, errors.New("opgg-summaries-json-shape")
		}
	} else {
		flight = &opggPlayerPage{rows: map[string]any{}}
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			id, raw, ok := bytes.Cut(line, []byte(":"))
			var value any
			if ok && json.Unmarshal(raw, &value) == nil {
				flight.rows[string(id)] = value
			}
		}
		root, _ := flight.rows["0"].(map[string]any)
		action, _ := root["a"].(string)
		if !strings.HasPrefix(action, "$@") {
			return nil, "", startOrdinal, errors.New("opgg-summaries-action")
		}
		payload, _ := flight.rows[strings.TrimPrefix(action, "$@")].(map[string]any)
		rawRows, ok := payload["data"].([]any)
		if !ok || len(rawRows) > 100 {
			return nil, "", startOrdinal, errors.New("opgg-summaries-data")
		}
		rows = rawRows
	}
	if len(rows) > 100 {
		return nil, "", startOrdinal, errors.New("opgg-summaries-too-many")
	}

	summaries := make([]specialistOPGGMatchSummary, 0, len(rows))
	cursor := ""
	ordinal := startOrdinal
	for _, rawValue := range rows {
		node, ok := rawValue.(map[string]any)
		if !ok {
			continue
		}
		resolvedNode := node
		if !usePlane && flight != nil {
			selected := map[string]any{
				"created_at":           node["created_at"],
				"ended_at":             node["ended_at"],
				"game_length":          node["game_length"],
				"game_length_second":   node["game_length_second"],
				"game_type":            node["game_type"],
				"queue_id":             node["queue_id"],
				"queue_info":           node["queue_info"],
				"myData":               node["myData"],
				"my_data":              node["my_data"],
				"champion_id":          node["champion_id"],
				"championId":           node["championId"],
				"position":             node["position"],
				"opponent_champion_id": node["opponent_champion_id"],
				"opponentChampionId":   node["opponentChampionId"],
				"enemy_champion_ids":   node["enemy_champion_ids"],
				"enemyChampionIds":     node["enemyChampionIds"],
				"participants":         node["participants"],
			}
			budget := 4000
			resolved, err := flight.resolve(selected, 0, &budget)
			if err != nil {
				continue
			}
			resolvedMap, ok := resolved.(map[string]any)
			if !ok {
				continue
			}
			resolvedNode = resolvedMap
		}

		createdMS, createdCursor := opggParseTimestampMS(resolvedNode["created_at"])
		endedMS, endedCursor := opggParseTimestampMS(resolvedNode["ended_at"])
		if createdCursor != "" {
			cursor = createdCursor
		} else if endedCursor != "" {
			cursor = endedCursor
		}
		durationSec := opggAnyInt64(resolvedNode["game_length_second"])
		if durationSec <= 0 {
			durationSec = opggAnyInt64(resolvedNode["game_length"])
		}
		if (createdMS <= 0 && endedMS <= 0) || durationSec <= 0 {
			continue
		}

		// 若显式标明非单双排队列（如大乱斗/灵活组排/斗魂），跳过不计入单双排顺位。
		gameType := strings.ToUpper(opggAnyString(resolvedNode["game_type"]))
		if gameType == "" {
			if qi, ok := resolvedNode["queue_info"].(map[string]any); ok {
				gameType = strings.ToUpper(opggAnyString(qi["game_type"]))
			}
		}
		if gameType != "" && gameType != "SOLORANKED" && gameType != "TOTAL" {
			continue
		}
		if qid := opggAnyInt64(resolvedNode["queue_id"]); qid > 0 && qid != 420 {
			continue
		}

		var subjectMap map[string]any
		if m, ok := resolvedNode["myData"].(map[string]any); ok {
			subjectMap = m
		} else if m, ok := resolvedNode["my_data"].(map[string]any); ok {
			subjectMap = m
		}
		subjectChamp := opggParticipantChampionID(subjectMap)
		if subjectChamp <= 0 {
			subjectChamp = opggParticipantChampionID(resolvedNode)
		}
		subjectPos := opggParticipantPosition(subjectMap)
		if subjectPos == "" {
			subjectPos = opggParticipantPosition(resolvedNode)
		}
		subjectTeam := opggTeamIdentity(subjectMap)

		opponentChamp := opggAnyInt64(resolvedNode["opponent_champion_id"])
		if opponentChamp <= 0 {
			opponentChamp = opggAnyInt64(resolvedNode["opponentChampionId"])
		}
		enemySet := map[int64]struct{}{}
		enemyIDs := make([]int64, 0, 5)
		addEnemy := func(cid int64) {
			if cid <= 0 {
				return
			}
			if _, exists := enemySet[cid]; exists {
				return
			}
			enemySet[cid] = struct{}{}
			enemyIDs = append(enemyIDs, cid)
		}
		for _, field := range []string{"enemy_champion_ids", "enemyChampionIds"} {
			if rawList, ok := resolvedNode[field].([]any); ok {
				for _, item := range rawList {
					addEnemy(opggAnyInt64(item))
				}
			}
		}

		if parts, ok := resolvedNode["participants"].([]any); ok && len(parts) > 0 {
			partMaps := make([]map[string]any, 0, len(parts))
			for _, rawPart := range parts {
				if pm, ok := rawPart.(map[string]any); ok {
					partMaps = append(partMaps, pm)
				}
			}
			// 若 myData 未给出主体信息，优先按 OP.GG profileID 反查主体参与者。
			if subjectChamp <= 0 || subjectTeam == "" {
				for _, pm := range partMaps {
					if profileID != "" && opggParticipantPUUID(pm) == profileID {
						if subjectChamp <= 0 {
							subjectChamp = opggParticipantChampionID(pm)
						}
						if subjectPos == "" {
							subjectPos = opggParticipantPosition(pm)
						}
						if subjectTeam == "" {
							subjectTeam = opggTeamIdentity(pm)
						}
						break
					}
				}
			}
			if subjectTeam == "" && subjectChamp > 0 {
				for _, pm := range partMaps {
					if opggParticipantChampionID(pm) == subjectChamp {
						if subjectPos == "" {
							subjectPos = opggParticipantPosition(pm)
						}
						subjectTeam = opggTeamIdentity(pm)
						break
					}
				}
			}
			if subjectTeam != "" {
				for _, pm := range partMaps {
					team := opggTeamIdentity(pm)
					if team == "" || team == subjectTeam {
						continue
					}
					cid := opggParticipantChampionID(pm)
					addEnemy(cid)
					if opponentChamp <= 0 && subjectPos != "" && opggParticipantPosition(pm) == subjectPos && cid > 0 {
						opponentChamp = cid
					}
				}
			}
		}

		if opponentChamp > 0 {
			addEnemy(opponentChamp)
		}
		summaries = append(summaries, specialistOPGGMatchSummary{
			CreatedAtMS:       createdMS,
			EndedAtMS:         endedMS,
			GameLengthSeconds: durationSec,
			ChampionID:        subjectChamp,
			Position:          subjectPos,
			OpponentChampID:   opponentChamp,
			EnemyChampionIDs:  enemyIDs,
			HasRankedOrdinal:  true,
			RankedOrdinal:     ordinal,
		})
		ordinal++
	}
	if len(rows) < opggGamesPageSize {
		cursor = ""
	}
	return summaries, cursor, ordinal, nil
}

// specialistOPGGMCPChampionKey 统一复用 opgg_mcp.go 的 173 英雄校准映射表将英雄 ID 转换为 OP.GG MCP 枚举名，
// 消除双表漂移；若为未来新英雄则回退读取 championMeta 并走同一套规范转换。
func (p *riotProvider) specialistOPGGMCPChampionKey(championID int64) string {
	if name := championIDToOPGGMCPName(championID); name != "" {
		return name
	}
	if p != nil && p.champions != nil && championID > 0 {
		p.champions.mu.Lock()
		meta := p.champions.championMeta[int(championID)]
		p.champions.mu.Unlock()
		raw := strings.TrimSpace(meta.Key)
		if raw == "" {
			raw = strings.TrimSpace(meta.Slug)
		}
		if raw != "" {
			return dataDragonKeyToOPGGMCPName(raw)
		}
	}
	return ""
}

// splitCompactDSLArgs 切分 OP.GG MCP 紧凑类构造语法中括号内的顶层逗号分隔参数，
// 正确忽略字符串字面量与嵌套括号/中括号/花括号中的逗号。
func splitCompactDSLArgs(raw string) []string {
	var args []string
	var cur strings.Builder
	parenDepth, bracketDepth, braceDepth := 0, 0, 0
	var quote byte
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			cur.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
			cur.WriteByte(ch)
		case '(':
			parenDepth++
			cur.WriteByte(ch)
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			cur.WriteByte(ch)
		case '[':
			bracketDepth++
			cur.WriteByte(ch)
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
			cur.WriteByte(ch)
		case '{':
			braceDepth++
			cur.WriteByte(ch)
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
			cur.WriteByte(ch)
		case ',':
			if parenDepth == 0 && bracketDepth == 0 && braceDepth == 0 {
				args = append(args, strings.TrimSpace(cur.String()))
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" || len(args) > 0 {
		args = append(args, tail)
	}
	return args
}

func unquoteCompactDSLValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "null") || strings.EqualFold(s, "none") {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if unquoted, err := strconv.Unquote(s); err == nil {
			return strings.TrimSpace(unquoted)
		}
		return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s[1:len(s)-1], `\"`, `"`), `\\`, `\`))
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s[1:len(s)-1], `\'`, `'`), `\\`, `\`))
	}
	return s
}

func isDSLIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
}

// parseOPGGMCPChampionLeaderboardSummoners 解析 OP.GG MCP lol_list_champion_leaderboard 文本载荷，
// 优先支持紧凑类构造 DSL（class Summoner: id,summoner_id,...,game_name,tagline,... + Summoner(...)），
// 同时兼容标准 JSON 兜底，返回 lower(game_name#tagline) -> summoner_id 映射。
func parseOPGGMCPChampionLeaderboardSummoners(text string) map[string]string {
	result := make(map[string]string)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return result
	}

	// 1. 解析 class Summoner: 字段定义（缺省回退默认字段下标 summoner_id=1, game_name=4, tagline=5）。
	idxSummonerID, idxGameName, idxTagLine := 1, 4, 5
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "class ") {
			continue
		}
		header, fieldsRaw, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		className := strings.TrimSpace(strings.TrimPrefix(header, "class "))
		if !strings.EqualFold(className, "Summoner") {
			continue
		}
		idxSummonerID, idxGameName, idxTagLine = -1, -1, -1
		for idx, field := range strings.Split(fieldsRaw, ",") {
			switch strings.ToLower(strings.TrimSpace(field)) {
			case "summoner_id", "summonerid":
				idxSummonerID = idx
			case "game_name", "gamename":
				idxGameName = idx
			case "tagline", "tag_line":
				idxTagLine = idx
			}
		}
		break
	}

	// 2. 扫描所有 Summoner(...) 构造调用提取 summoner_id 与 Riot ID。
	if idxSummonerID >= 0 && idxGameName >= 0 && idxTagLine >= 0 {
		const token = "Summoner("
		pos := 0
		for pos < len(trimmed) {
			found := strings.Index(trimmed[pos:], token)
			if found < 0 {
				break
			}
			start := pos + found
			if start > 0 && isDSLIdentChar(trimmed[start-1]) {
				pos = start + len(token)
				continue
			}
			argsStart := start + len(token)
			depth := 1
			var quote byte
			escaped := false
			end := -1
			for i := argsStart; i < len(trimmed); i++ {
				ch := trimmed[i]
				if quote != 0 {
					if escaped {
						escaped = false
						continue
					}
					if ch == '\\' {
						escaped = true
						continue
					}
					if ch == quote {
						quote = 0
					}
					continue
				}
				switch ch {
				case '"', '\'':
					quote = ch
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						end = i
					}
				}
				if end >= 0 {
					break
				}
			}
			if end < 0 {
				break
			}
			args := splitCompactDSLArgs(trimmed[argsStart:end])
			maxIdx := max(idxSummonerID, max(idxGameName, idxTagLine))
			if len(args) > maxIdx {
				sid := unquoteCompactDSLValue(args[idxSummonerID])
				gname := unquoteCompactDSLValue(args[idxGameName])
				tag := unquoteCompactDSLValue(args[idxTagLine])
				if sid != "" && gname != "" && tag != "" {
					key := strings.ToLower(gname + "#" + tag)
					if _, exists := result[key]; !exists {
						result[key] = sid
					}
				}
			}
			pos = end + 1
		}
	}
	if len(result) > 0 {
		return result
	}

	// 3. 标准 JSON 兜底解析。
	var plain any
	if json.Unmarshal([]byte(trimmed), &plain) == nil {
		walkOPGGPage(plain, 0, func(node map[string]any) {
			sid := firstNonEmpty(opggAnyString(node["summoner_id"]), opggAnyString(node["summonerId"]))
			gname := firstNonEmpty(opggAnyString(node["game_name"]), opggAnyString(node["gameName"]))
			tag := firstNonEmpty(opggAnyString(node["tagline"]), opggAnyString(node["tagLine"]), opggAnyString(node["tag_line"]))
			if sid != "" && gname != "" && tag != "" {
				key := strings.ToLower(gname + "#" + tag)
				if _, exists := result[key]; !exists {
					result[key] = sid
				}
			}
		})
	}
	return result
}

func (p *riotProvider) lookupCachedOPGGMCPSummoners(championID int64, now time.Time) (map[string]string, bool) {
	if p == nil || championID <= 0 {
		return nil, false
	}
	specialistOPGGMCPCacheMu.Lock()
	defer specialistOPGGMCPCacheMu.Unlock()
	bucket := specialistOPGGMCPCache[p]
	if bucket == nil {
		return nil, false
	}
	entry, ok := bucket[championID]
	if !ok || now.Sub(entry.fetchedAt) >= specialistOPGGPreScreenCacheTTL {
		if ok {
			delete(bucket, championID)
		}
		return nil, false
	}
	cloned := make(map[string]string, len(entry.summonerIDs))
	for k, v := range entry.summonerIDs {
		cloned[k] = v
	}
	return cloned, true
}

func (p *riotProvider) storeCachedOPGGMCPSummoners(championID int64, summoners map[string]string, now time.Time) {
	if p == nil || championID <= 0 || len(summoners) == 0 {
		return
	}
	specialistOPGGMCPCacheMu.Lock()
	defer specialistOPGGMCPCacheMu.Unlock()
	bucket := specialistOPGGMCPCache[p]
	if bucket == nil {
		bucket = make(map[int64]specialistOPGGMCPLeaderboardCacheEntry)
		specialistOPGGMCPCache[p] = bucket
	}
	if _, exists := bucket[championID]; !exists && len(bucket) >= specialistOPGGPreScreenCacheMax {
		var oldestID int64
		oldestAt := now
		for k, v := range bucket {
			if oldestID == 0 || v.fetchedAt.Before(oldestAt) {
				oldestID = k
				oldestAt = v.fetchedAt
			}
		}
		if oldestID != 0 {
			delete(bucket, oldestID)
		}
	}
	cloned := make(map[string]string, len(summoners))
	for k, v := range summoners {
		cloned[k] = v
	}
	bucket[championID] = specialistOPGGMCPLeaderboardCacheEntry{
		fetchedAt:   now,
		summonerIDs: cloned,
	}
}

// fetchSpecialistOPGGMCPLeaderboardSummoners 通过公开 OP.GG MCP（POST https://mcp-api.op.gg/mcp）
// 拉取指定英雄韩服专家榜的 summoner_id 映射（不发任何本机凭据/Cookie，遵守 featureGateOPGG 与离线测试 Transport）。
func (p *riotProvider) fetchSpecialistOPGGMCPLeaderboardSummoners(ctx context.Context, championID int64) (map[string]string, error) {
	if p == nil || p.champions == nil || !p.champions.featureGates.enabled(featureGateOPGG) {
		return nil, errors.New("opgg-mcp-disabled")
	}
	now := p.nowTime()
	if cached, ok := p.lookupCachedOPGGMCPSummoners(championID, now); ok {
		return cached, nil
	}
	champKey := p.specialistOPGGMCPChampionKey(championID)
	if champKey == "" {
		return nil, errors.New("opgg-mcp-empty-champion")
	}
	baseClient := p.champions.httpClient()
	if baseClient == nil {
		return nil, errors.New("opgg-mcp-no-client")
	}
	reqBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "lol_list_champion_leaderboard",
			"arguments": map[string]any{
				"champion": champKey,
				"region":   "KR",
			},
		},
	})
	if err != nil {
		return nil, err
	}
	endpoint := "https://" + opggMCPHost + "/mcp"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	client := *baseClient
	client.Jar = nil
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return errors.New("opgg-mcp-redirect") }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &riotStatusError{message: fmt.Sprintf("OP.GG MCP HTTP %d", resp.StatusCode), status: resp.StatusCode}
	}
	raw, err := readLimited(resp.Body, opggGamesResponseMax)
	if err != nil {
		return nil, err
	}

	type mcpContentItem struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type mcpEnvelope struct {
		Result struct {
			Content []mcpContentItem `json:"content"`
		} `json:"result"`
	}
	parseEnvelope := func(payload []byte) (mcpEnvelope, bool) {
		var env mcpEnvelope
		if json.Unmarshal(payload, &env) == nil && len(env.Result.Content) > 0 {
			return env, true
		}
		return mcpEnvelope{}, false
	}

	var env mcpEnvelope
	var ok bool
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		env, ok = parseEnvelope(trimmed)
	}
	if !ok {
		// 兼容 Streamable HTTP / SSE 返回的 data: {...} 行。
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			if parsed, matched := parseEnvelope(payload); matched {
				env, ok = parsed, true
				break
			}
		}
	}
	if !ok {
		return nil, errors.New("opgg-mcp-invalid-envelope")
	}

	merged := make(map[string]string)
	for _, item := range env.Result.Content {
		if strings.TrimSpace(item.Text) == "" {
			continue
		}
		for k, v := range parseOPGGMCPChampionLeaderboardSummoners(item.Text) {
			if _, exists := merged[k]; !exists {
				merged[k] = v
			}
		}
	}
	if len(merged) == 0 {
		return nil, errors.New("opgg-mcp-no-summoners")
	}
	p.storeCachedOPGGMCPSummoners(championID, merged, p.nowTime())
	return merged, nil
}

// parseOPGGSummonerChampionGames 解析 lol-api-summoner.op.gg 按英雄过滤的单双排对局 JSON，
// 跳过重开局，按 summoner_id 识别选手自身并提取时间、时长、己方分路及敌方对位/阵容英雄。
func parseOPGGSummonerChampionGames(data []byte, summonerID string, championID int64) ([]specialistOPGGMatchSummary, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("opgg-summoner-games-empty")
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, err
	}
	if len(payload.Data) == 0 {
		return nil, nil
	}
	if len(payload.Data) > 100 {
		payload.Data = payload.Data[:100]
	}

	summaries := make([]specialistOPGGMatchSummary, 0, len(payload.Data))
	for _, game := range payload.Data {
		if remake, ok := game["is_remake"].(bool); ok && remake {
			continue
		}
		createdMS, _ := opggParseTimestampMS(game["created_at"])
		endedMS, _ := opggParseTimestampMS(game["ended_at"])
		durationSec := opggAnyInt64(game["game_length_second"])
		if durationSec <= 0 {
			durationSec = opggAnyInt64(game["game_length"])
		}
		if (createdMS <= 0 && endedMS <= 0) || durationSec <= 0 {
			continue
		}
		if endedMS <= 0 && createdMS > 0 {
			endedMS = createdMS + durationSec*1000
		}

		rawParts, _ := game["participants"].([]any)
		if len(rawParts) == 0 {
			continue
		}
		partMaps := make([]map[string]any, 0, len(rawParts))
		for _, item := range rawParts {
			if pm, ok := item.(map[string]any); ok {
				partMaps = append(partMaps, pm)
			}
		}

		var subjectMap map[string]any
		for _, pm := range partMaps {
			partSID := opggAnyString(pm["summoner_id"])
			if partSID == "" {
				if sumObj, ok := pm["summoner"].(map[string]any); ok {
					partSID = firstNonEmpty(opggAnyString(sumObj["summoner_id"]), opggAnyString(sumObj["summonerId"]))
				}
			}
			if summonerID != "" && partSID == summonerID {
				subjectMap = pm
				break
			}
		}
		if subjectMap == nil && championID > 0 {
			for _, pm := range partMaps {
				if opggParticipantChampionID(pm) == championID {
					subjectMap = pm
					break
				}
			}
		}
		if subjectMap == nil {
			continue
		}

		subjectChamp := opggParticipantChampionID(subjectMap)
		subjectPos := opggParticipantPosition(subjectMap)
		subjectTeam := opggTeamIdentity(subjectMap)
		if subjectChamp <= 0 || subjectTeam == "" {
			continue
		}

		var opponentChamp int64
		enemySet := make(map[int64]struct{}, 5)
		enemyIDs := make([]int64, 0, 5)
		for _, pm := range partMaps {
			team := opggTeamIdentity(pm)
			if team == "" || team == subjectTeam {
				continue
			}
			cid := opggParticipantChampionID(pm)
			if cid <= 0 {
				continue
			}
			if _, dup := enemySet[cid]; !dup {
				enemySet[cid] = struct{}{}
				enemyIDs = append(enemyIDs, cid)
			}
			if opponentChamp <= 0 && subjectPos != "" && opggParticipantPosition(pm) == subjectPos {
				opponentChamp = cid
			}
		}

		summaries = append(summaries, specialistOPGGMatchSummary{
			CreatedAtMS:       createdMS,
			EndedAtMS:         endedMS,
			GameLengthSeconds: durationSec,
			ChampionID:        subjectChamp,
			Position:          subjectPos,
			OpponentChampID:   opponentChamp,
			EnemyChampionIDs:  enemyIDs,
			// 按英雄过滤的专场对局并非全排位连续序列，不启用 RankedOrdinal 猜测，交由时间单调二分精准定位。
			HasRankedOrdinal: false,
		})
	}
	return summaries, nil
}

// fetchSpecialistOPGGChampionGamesViaMCP 优先走 OP.GG MCP（拿 summoner_id）+ lol-api-summoner.op.gg
// 按英雄过滤的单双排专场接口（100% 目标英雄，0 Riot 额度、0 本机凭据/Cookie）。
func (p *riotProvider) fetchSpecialistOPGGChampionGamesViaMCP(ctx context.Context, player championTopPlayer, championID int64) ([]specialistOPGGMatchSummary, error) {
	if p == nil || p.champions == nil || !p.champions.featureGates.enabled(featureGateOPGG) {
		return nil, errors.New("opgg-summoner-disabled")
	}
	summoners, err := p.fetchSpecialistOPGGMCPLeaderboardSummoners(ctx, championID)
	if err != nil {
		return nil, err
	}
	playerKey := strings.ToLower(strings.TrimSpace(player.Name) + "#" + strings.TrimSpace(player.Tagline))
	summonerID := strings.TrimSpace(summoners[playerKey])
	if summonerID == "" {
		return nil, errors.New("opgg-mcp-player-not-found")
	}
	baseClient := p.champions.httpClient()
	if baseClient == nil {
		return nil, errors.New("opgg-summoner-no-client")
	}
	endpoint := "https://" + opggSummonerHost + "/api/kr/summoners/" + url.PathEscape(summonerID) +
		"/games?game_type=SOLORANKED&champion=" + strconv.FormatInt(championID, 10) + "&limit=20"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")

	client := *baseClient
	client.Jar = nil
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return errors.New("opgg-summoner-redirect") }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &riotStatusError{message: fmt.Sprintf("OP.GG summoner games HTTP %d", resp.StatusCode), status: resp.StatusCode}
	}
	raw, err := readLimited(resp.Body, opggGamesResponseMax)
	if err != nil {
		return nil, err
	}
	return parseOPGGSummonerChampionGames(raw, summonerID, championID)
}

// fetchSpecialistOPGGMatchSummaries 通过零 Riot 额度的 OP.GG 公开通道（或单测注入 hook）拉取候选绝活哥对局摘要；
// 优先走 OP.GG MCP + lol-api-summoner.op.gg 按英雄专场接口，失败或解析异常时静默回退原 opgg_player_page.go 通道，绝不阻塞主流程。
func (p *riotProvider) fetchSpecialistOPGGMatchSummaries(ctx context.Context, player championTopPlayer, championID int64, position string) []specialistOPGGMatchSummary {
	if p == nil || p.specialistClosed.Load() || ctx.Err() != nil {
		return nil
	}
	if strings.TrimSpace(player.Name) == "" || strings.TrimSpace(player.Tagline) == "" {
		return nil
	}
	if rawHook, ok := specialistOPGGPreScreenHooks.Load(p); ok {
		if fn, valid := rawHook.(specialistOPGGPreScreenFunc); valid && fn != nil {
			rows, err := fn(ctx, player, championID, canonicalSpecialistPosition(position))
			if err != nil {
				return nil
			}
			return cloneSpecialistOPGGSummaries(rows)
		}
	}
	playerKey := fmt.Sprintf("%s#%s|%d", strings.ToLower(strings.TrimSpace(player.Name)), strings.ToLower(strings.TrimSpace(player.Tagline)), championID)
	now := p.nowTime()
	if cached, ok := p.lookupCachedSpecialistOPGGSummaries(playerKey, now); ok {
		return cached
	}
	if p.champions == nil || !p.champions.featureGates.enabled(featureGateOPGG) {
		return nil
	}

	opggCtx, cancel := context.WithTimeout(ctx, specialistOPGGPreScreenTimeout)
	defer cancel()

	// 通道 1（优先）：OP.GG MCP 拿 summoner_id + lol-api-summoner.op.gg 按英雄专场 JSON。
	if mcpGames, mcpErr := p.fetchSpecialistOPGGChampionGamesViaMCP(opggCtx, player, championID); mcpErr == nil && len(mcpGames) > 0 {
		p.storeCachedSpecialistOPGGSummaries(playerKey, mcpGames, p.nowTime())
		return mcpGames
	}
	if opggCtx.Err() != nil {
		return nil
	}

	// 通道 2（回退）：原 OP.GG 公开召唤师页 + Next.js Server Action。
	ref := gameplayReference{Region: riotRegionKR, GameName: strings.TrimSpace(player.Name), TagLine: strings.TrimSpace(player.Tagline)}
	pageData, err := p.readSpecialistOPGGPlayerPage(opggCtx, ref.GameName, ref.TagLine, http.MethodGet, "", nil)
	if err != nil {
		return nil
	}
	profile, err := parseOPGGPlayerPage(pageData, ref)
	if err != nil || strings.TrimSpace(profile.puuid) == "" {
		return nil
	}

	allSummaries := make([]specialistOPGGMatchSummary, 0, opggGamesPageSize*specialistOPGGPreScreenMaxPages)
	cursor := ""
	ordinal := 0
	for page := 0; page < specialistOPGGPreScreenMaxPages; page++ {
		if opggCtx.Err() != nil {
			break
		}
		body, _ := json.Marshal([]opggGamesRequest{{
			Locale:   "zh-cn",
			Region:   opggPlatform(riotRegionKR),
			PUUID:    profile.puuid,
			GameType: "TOTAL",
			EndedAt:  cursor,
			Champion: "",
		}})
		gamesData, fetchErr := p.readSpecialistOPGGPlayerPage(opggCtx, ref.GameName, ref.TagLine, http.MethodPost, opggGamesAction, body)
		if fetchErr != nil {
			break
		}
		parsed, nextCursor, nextOrdinal, parseErr := parseOPGGMatchSummaries(gamesData, profile.puuid, ordinal)
		if parseErr != nil {
			break
		}
		allSummaries = append(allSummaries, parsed...)
		ordinal = nextOrdinal
		if nextCursor == "" || nextCursor == cursor {
			break
		}
		cursor = nextCursor
	}
	if len(allSummaries) == 0 {
		return nil
	}
	p.storeCachedSpecialistOPGGSummaries(playerKey, allSummaries, p.nowTime())
	return allSummaries
}

// opggSummaryMatchesTarget 判断一条 OP.GG 公开摘要是否满足「使用目标英雄（与分路）且敌方对位或敌方阵容包含 enemy」。
func opggSummaryMatchesTarget(summary specialistOPGGMatchSummary, championID int64, position string, enemyChampionID int64) bool {
	if championID <= 0 || enemyChampionID <= 0 {
		return false
	}
	if summary.ChampionID != championID {
		return false
	}
	canonicalPos := canonicalSpecialistPosition(position)
	if canonicalPos != "" && summary.Position != "" && canonicalSpecialistPosition(summary.Position) != canonicalPos {
		return false
	}
	if summary.CreatedAtMS <= 0 && summary.EndedAtMS <= 0 {
		return false
	}
	if summary.GameLengthSeconds < specialistMinValidMatchDurationSeconds {
		return false
	}
	if summary.OpponentChampID == enemyChampionID {
		return true
	}
	return slices.Contains(summary.EnemyChampionIDs, enemyChampionID)
}

// riotMatchMatchesOPGGSummary 将一条 Riot 对局的时间戳与时长与 OP.GG 预筛窗口比对：
// 返回 matched=true 表示命中该窗口；否则 cmp > 0 表示 Riot 对局更新（需向更老下标搜索），cmp < 0 表示 Riot 对局更老。
func riotMatchMatchesOPGGSummary(match *riotMatch, summary specialistOPGGMatchSummary) (bool, int) {
	if match == nil {
		return false, 0
	}
	durSec := match.Info.GameDuration
	if durSec > 100000 {
		durSec /= 1000
	}
	createMS := normalizeEpochMillis(match.Info.GameCreation)
	startMS := normalizeEpochMillis(match.Info.GameStartTimestamp)
	endMS := normalizeEpochMillis(match.Info.GameEndTimestamp)
	if endMS == 0 && startMS > 0 && durSec > 0 {
		endMS = startMS + durSec*1000
	} else if endMS == 0 && createMS > 0 && durSec > 0 {
		endMS = createMS + durSec*1000
	}
	riotTimes := make([]int64, 0, 3)
	for _, t := range []int64{endMS, startMS, createMS} {
		if t > 0 {
			riotTimes = append(riotTimes, t)
		}
	}
	opggTimes := make([]int64, 0, 2)
	if summary.EndedAtMS > 0 {
		opggTimes = append(opggTimes, normalizeEpochMillis(summary.EndedAtMS))
	}
	if summary.CreatedAtMS > 0 {
		opggTimes = append(opggTimes, normalizeEpochMillis(summary.CreatedAtMS))
	}
	if len(riotTimes) == 0 || len(opggTimes) == 0 {
		return false, 0
	}

	minGap := int64(math.MaxInt64)
	bestDiff := int64(0)
	for _, rt := range riotTimes {
		for _, ot := range opggTimes {
			diff := rt - ot
			absDiff := diff
			if absDiff < 0 {
				absDiff = -absDiff
			}
			if absDiff < minGap {
				minGap = absDiff
				bestDiff = diff
			}
		}
	}

	durationOK := true
	if summary.GameLengthSeconds > 0 && durSec > 0 {
		spanGap := durSec - summary.GameLengthSeconds
		if spanGap < 0 {
			spanGap = -spanGap
		}
		durationOK = spanGap <= opggGamesSpanSlack
	}
	if minGap <= opggGamesTimeSlack && durationOK {
		return true, 0
	}
	if minGap <= opggGamesTimeSlack {
		return false, 0
	}
	if bestDiff > 0 {
		return false, 1
	}
	return false, -1
}

// lookupCachedSpecialistMatch 仅查询本机内存与磁盘已缓存的 Riot 对局，绝不发起任何外部请求。
func (p *riotProvider) lookupCachedSpecialistMatch(matchID string) *riotMatch {
	matchID = strings.TrimSpace(matchID)
	if p == nil || matchID == "" {
		return nil
	}
	p.cacheMu.Lock()
	cached := p.matchCache[matchID]
	p.cacheMu.Unlock()
	if cached != nil {
		return cached
	}
	if p.matchDisk != nil && validRiotMatchID(matchID) {
		if entry, err := p.matchDisk.readDisk("riot-match-v4|" + matchID); err == nil {
			var m riotMatch
			if json.Unmarshal(entry.Data, &m) == nil && validRiotMatchContents(&m, matchID) {
				return &m
			}
		}
	}
	return nil
}

// canRunSameMatchupRiotFallback 检查当前实际使用线路 120 秒窗口是否满足 OP.GG 无线索时的 Riot 安全余量兜底门槛。
func (p *riotProvider) canRunSameMatchupRiotFallback(host string, now time.Time) bool {
	if p == nil {
		return false
	}
	view := p.specialist_route_quota(host, now, true)
	if view.effective_used >= specialistSameMatchupRiotFallbackMaxUsed {
		return false
	}
	if view.effective_used >= specialistSameMatchupBgStartMax {
		return false
	}
	if view.snap.limit > specialistVisibleSkillReserve && view.effective_rem <= specialistVisibleSkillReserve {
		return false
	}
	return true
}

// canStartSameMatchupBgScan 检查当前实际使用线路 120 秒窗口是否允许启动/继续后台同对位深扫。
func (p *riotProvider) canStartSameMatchupBgScan(host string, now time.Time) (bool, riotQuotaSnapshot) {
	if p == nil {
		return false, riotQuotaSnapshot{}
	}
	view := p.specialist_route_quota(host, now, true)
	if view.effective_used >= specialistSameMatchupBgStartMax {
		return false, view.snap
	}
	if view.snap.limit > specialistVisibleSkillReserve && view.effective_rem <= specialistVisibleSkillReserve {
		return false, view.snap
	}
	return true, view.snap
}

// reserveSameMatchupBgQuota 保留兼容签名，内部复用按来源+host 原子隔离的预占逻辑。
func (p *riotProvider) reserveSameMatchupBgQuota(host string, now time.Time) (bool, riotQuotaSnapshot, *riotProvider) {
	ok, snap, ticket := p.reserve_same_matchup_bg_quota_ticket(host, now)
	if !ok || ticket == nil {
		return false, snap, nil
	}
	return true, snap, ticket.owner
}

// reserve_same_matchup_bg_quota_ticket 按当前实际额度来源与目标 host 为后台同对位深扫原子预占 1 次额度并返回释放票据。
func (p *riotProvider) reserve_same_matchup_bg_quota_ticket(host string, now time.Time) (bool, riotQuotaSnapshot, *specialist_quota_reservation) {
	if p == nil {
		return false, riotQuotaSnapshot{}, nil
	}
	view := p.specialist_route_quota(host, now, true)
	owner := view.owner
	if owner == nil {
		owner = p
	}
	gate, source_key := owner.host_admission_gate(host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		owner.pull_shared_host_rate_under_gate(source_key, host, now)
	}
	peer_reserved := owner.total_source_specialist_reserved_for_host(host, owner)

	owner.limitMu.Lock()
	snap := owner.riotAppQuotaSnapshotLocked(host, now)
	own_reserved := owner.specialist_reserved_by_host[host]
	total_res := own_reserved + peer_reserved
	effective_used := snap.used + total_res
	effective_rem := max(0, snap.remaining-total_res)
	if effective_used >= specialistSameMatchupBgStopAt {
		owner.limitMu.Unlock()
		return false, snap, nil
	}
	if snap.limit > specialistVisibleSkillReserve && effective_rem <= specialistVisibleSkillReserve {
		owner.limitMu.Unlock()
		return false, snap, nil
	}
	owner.add_specialist_reserved_for_host_locked(host, 1)
	owner.limitMu.Unlock()
	return true, snap, &specialist_quota_reservation{
		owner:     owner,
		host:      host,
		remaining: 1,
	}
}

func countSlotSameMatchupLocked(slot *specialistPlayerSlot, enemyChampionID int64) int {
	if slot == nil || enemyChampionID <= 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(slot.runes)+len(slot.sameMatchupRunes[enemyChampionID]))
	add := func(row gameplayRecommendationRune) {
		if row.OpponentChampionID != enemyChampionID {
			return
		}
		id := strings.TrimSpace(row.runeMatchID)
		if id == "" {
			id = fmt.Sprintf("%s|%d", row.Key, row.PlayedAt)
		}
		seen[id] = struct{}{}
	}
	for _, r := range slot.runes {
		add(r)
	}
	for _, r := range slot.sameMatchupRunes[enemyChampionID] {
		add(r)
	}
	return len(seen)
}

func slotHasMatchLocked(slot *specialistPlayerSlot, matchID string, enemyChampionID int64) bool {
	if slot == nil || strings.TrimSpace(matchID) == "" {
		return false
	}
	for _, r := range slot.runes {
		if r.runeMatchID == matchID {
			return true
		}
	}
	for _, r := range slot.sameMatchupRunes[enemyChampionID] {
		if r.runeMatchID == matchID {
			return true
		}
	}
	return false
}

// maybeStartSpecialistSameMatchupScanLocked 在 locked=true && enemy>0 时异步启动同对位扩展查找通道。
// 严格遵守 120s 窗口已用 < 55 启动阈值，超阈值时仅登记恢复时刻自动续扫而不消耗任何额度。
func (p *riotProvider) maybeStartSpecialistSameMatchupScanLocked(target *specialistTargetState, enemyChampionID int64, focusPlayerIdx int) {
	if p == nil || target == nil || p.specialistClosed.Load() || target.retired || enemyChampionID <= 0 {
		return
	}
	if len(target.players) == 0 {
		return
	}
	if target.sameMatchup == nil {
		target.sameMatchup = make(map[int64]*specialistSameMatchupState)
	}
	sm := target.sameMatchup[enemyChampionID]
	if sm == nil {
		sm = &specialistSameMatchupState{
			enemyChampionID: enemyChampionID,
			fetchedByPlayer: make(map[int]int),
			opggChecked:     make(map[int]bool),
			opggSummaries:   make(map[int][]specialistOPGGMatchSummary),
			probedMatches:   make(map[int]map[string]bool),
		}
		target.sameMatchup[enemyChampionID] = sm
	}
	if sm.running || sm.done {
		return
	}
	if sm.fetchedTotal >= specialistSameMatchupTargetMax {
		sm.done = true
		return
	}
	canStart, snap := p.canStartSameMatchupBgScan(p.clusterHost(), p.nowTime())
	if !canStart {
		p.scheduleSameMatchupAutoResumeLocked(target, sm, snap.resetAt, focusPlayerIdx)
		return
	}
	activeCtx := target.ensureActiveContextLocked()
	sm.running = true
	sm.waitUntil = time.Time{}
	if sm.resumeTimer != nil {
		sm.resumeTimer.Stop()
		sm.resumeTimer = nil
	}
	goSafe("specialist-same-matchup-scan", func() {
		p.runSpecialistSameMatchupScan(activeCtx, target, sm, focusPlayerIdx)
	})
}

func (p *riotProvider) scheduleSameMatchupAutoResumeLocked(target *specialistTargetState, sm *specialistSameMatchupState, resumeAt time.Time, focusPlayerIdx int) {
	if p == nil || target == nil || sm == nil || p.specialistClosed.Load() || target.retired || sm.done {
		return
	}
	now := p.nowTime()
	if !resumeAt.After(now) {
		resumeAt = now.Add(50 * time.Millisecond)
	}
	if sm.resumeTimer != nil && !sm.waitUntil.IsZero() && !resumeAt.Before(sm.waitUntil) {
		return
	}
	if sm.resumeTimer != nil {
		sm.resumeTimer.Stop()
	}
	delay := resumeAt.Sub(now)
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	sm.waitUntil = resumeAt
	enemyID := sm.enemyChampionID
	sm.resumeTimer = time.AfterFunc(delay, func() {
		defer recoverPanic("specialist_runes.sameMatchupAutoResume")
		if p.specialistClosed.Load() || !p.isSpecialistTargetActive(target.key) {
			return
		}
		target.mu.Lock()
		sm.resumeTimer = nil
		sm.waitUntil = time.Time{}
		if !target.retired && target.activeEnemy == enemyID {
			p.maybeStartSpecialistSameMatchupScanLocked(target, enemyID, focusPlayerIdx)
		}
		target.mu.Unlock()
	})
}

// runSpecialistSameMatchupScan 执行后台同对位扩展查找：
//  1. 零 Riot 额度 OP.GG 预筛可与前台常规扫描并行，绝不阻塞或争抢首屏第一行返回；
//  2. 等待当前选中选手至少发布首行或结束本轮扫描后，再依次对榜单前 min(5, len(players)) 名候选选手执行：
//     a. 本地 specialist_match_index 直接命中反查；
//     b. 本地已缓存 Riot 对局检查；
//     c. OP.GG 预筛时间/时长窗口 + 序号对齐与单调二分定位 KR_matchId；
//  3. 严守每选手最多补拉 2 局、全目标最多补拉 3 局，以及 120s 窗口 < 65 暂停与 10 次可见行预留护栏。
func (p *riotProvider) runSpecialistSameMatchupScan(scanCtx context.Context, target *specialistTargetState, sm *specialistSameMatchupState, focusPlayerIdx int) {
	pausedByQuota := false
	var pauseResetAt time.Time
	completedAll := false
	enemyID := sm.enemyChampionID

	defer func() {
		target.mu.Lock()
		sm.running = false
		if completedAll || sm.fetchedTotal >= specialistSameMatchupTargetMax {
			sm.done = true
			sm.waitUntil = time.Time{}
		} else if pausedByQuota && scanCtx.Err() == nil && !target.retired && !p.specialistClosed.Load() && p.isSpecialistTargetActive(target.key) {
			p.scheduleSameMatchupAutoResumeLocked(target, sm, pauseResetAt, focusPlayerIdx)
		}
		// R338 P1：深扫结束或暂停状态变化时推进槽位修订号并唤醒所有长轮询，确保前端干净收敛到 Pending:false，绝不死循环。
		for _, s := range target.players {
			s.revision++
			s.broadcastLocked()
		}
		target.mu.Unlock()
	}()

	target.mu.Lock()
	championID := target.championID
	championName := target.championName
	position := target.position
	counter := target.counter
	if counter == nil {
		counter = &specialistQuotaCounter{}
		target.counter = counter
	}
	candidateLimit := min(specialistSameMatchupCandidateLimit, len(target.players))
	candidateMetas := make([]championTopPlayer, candidateLimit)
	for i := 0; i < candidateLimit; i++ {
		candidateMetas[i] = target.players[i].meta
	}
	target.mu.Unlock()

	if candidateLimit == 0 || championID <= 0 || enemyID <= 0 {
		completedAll = true
		return
	}
	scanCtx = withSpecialistQuotaCounter(scanCtx, counter)

	// 按「当前选中选手优先，其余按榜单顺序」排列候选选手。
	playerOrder := make([]int, 0, candidateLimit)
	if focusPlayerIdx >= 0 && focusPlayerIdx < candidateLimit {
		playerOrder = append(playerOrder, focusPlayerIdx)
	}
	for i := 0; i < candidateLimit; i++ {
		if i != focusPlayerIdx {
			playerOrder = append(playerOrder, i)
		}
	}

	// 阶段 1：零 Riot 额度 OP.GG 预筛先为当前选中选手跑完，与前台扫描并行，完全不争抢 Riot 额度。
	preScreenPlayer := func(idx int) []specialistOPGGMatchSummary {
		target.mu.Lock()
		checked := sm.opggChecked[idx]
		cached := cloneSpecialistOPGGSummaries(sm.opggSummaries[idx])
		target.mu.Unlock()
		if checked {
			return cached
		}
		summaries := p.fetchSpecialistOPGGMatchSummaries(scanCtx, candidateMetas[idx], championID, position)
		target.mu.Lock()
		if scanCtx.Err() == nil {
			sm.opggChecked[idx] = true
			sm.opggSummaries[idx] = cloneSpecialistOPGGSummaries(summaries)
		}
		target.mu.Unlock()
		return summaries
	}
	if len(playerOrder) > 0 {
		_ = preScreenPlayer(playerOrder[0])
	}

	// 阶段 2：等待前台选中选手至少发布首行或完成扫描，确保同对位 Riot 请求绝不阻塞首屏第一行。
	for {
		target.mu.Lock()
		if target.retired || p.specialistClosed.Load() {
			target.mu.Unlock()
			return
		}
		if focusPlayerIdx < 0 || focusPlayerIdx >= len(target.players) {
			target.mu.Unlock()
			break
		}
		focusSlot := target.players[focusPlayerIdx]
		if focusSlot.flight == nil || !focusSlot.firstRowAt.IsZero() || len(focusSlot.runes) > 0 {
			target.mu.Unlock()
			break
		}
		notifyCh := focusSlot.notifyChanLocked()
		flightDone := focusSlot.flight.done
		target.mu.Unlock()
		select {
		case <-notifyCh:
		case <-flightDone:
		case <-scanCtx.Done():
			return
		}
	}

	// commitMatch 校验并补齐时间线后将同对位完整行写入 slot.sameMatchupRunes，同时更新索引与修订号。
	commitMatch := func(idx int, slot *specialistPlayerSlot, puuid string, matchID string, match *riotMatch) (added bool, quotaPause bool, resetAt time.Time) {
		if match == nil {
			return false, false, time.Time{}
		}
		participant, found := specialistParticipant(match, puuid)
		if !found {
			return false, false, time.Time{}
		}
		posKey := canonicalSpecialistPosition(riotPositionKey(participant))
		opp := specialistOpponent(match, participant, posKey)
		// R345 P6-3：同对位通道同样过滤重开、提前投降与极短局（< 5 分钟），记入排除索引后跳过。
		if isSpecialistExcludedShortOrRemakeMatch(match) {
			p.storeSpecialistMatchIndexEntry(matchID, puuid, participant.ChampionID, posKey, opp.ChampionID, true)
			return false, false, time.Time{}
		}
		// 无论是否命中同对位，都把对位英雄 ID 写入本地小索引供后续直接命中。
		p.storeSpecialistMatchIndexEntry(matchID, puuid, participant.ChampionID, posKey, opp.ChampionID, false)
		if participant.ChampionID != championID || posKey != position || opp.ChampionID != enemyID {
			return false, false, time.Time{}
		}

		target.mu.Lock()
		if slotHasMatchLocked(slot, matchID, enemyID) {
			target.mu.Unlock()
			return false, false, time.Time{}
		}
		if sm.fetchedTotal >= specialistSameMatchupTargetMax || sm.fetchedByPlayer[idx] >= specialistSameMatchupPerPlayerMax {
			target.mu.Unlock()
			return false, false, time.Time{}
		}
		meta := slot.meta
		rowSeq := len(slot.sameMatchupRunes[enemyID])
		target.mu.Unlock()

		runeRow, ok := specialistRuneFromParticipant(championID, championName, meta, match, participant, rowSeq)
		if !ok {
			return false, false, time.Time{}
		}
		runeRow.PlayerIndex = idx
		runeRow.Position = posKey
		runeRow.Key = fmt.Sprintf("specialist-sm-%d-%d-%d", idx, enemyID, rowSeq)
		runeRow.OpponentChampionID = opp.ChampionID
		runeRow.OpponentChampionName = p.specialistChampionName(opp.ChampionID)
		runeRow.OpponentPlayerName = firstNonEmpty(strings.TrimSpace(opp.RiotIDGameName), strings.TrimSpace(opp.SummonerName))
		runeRow.OpponentTagLine = strings.TrimSpace(opp.RiotIDTagline)
		runeRow.opponentPUUID = strings.TrimSpace(opp.PUUID)

		// 拉取时间线以保证同对位行带齐出门装与加点（遵守 65 停止护栏）。
		if validRiotMatchID(matchID) && participant.ParticipantID > 0 {
			okQuota, snap, sm_tl_ticket := p.reserve_same_matchup_bg_quota_ticket(p.clusterHost(), p.nowTime())
			if !okQuota {
				return false, true, snap.resetAt
			}
			tlCtx, tlCancel := context.WithTimeout(scanCtx, specialistTimelineTimeout)
			tlCtx = withRiotQueueLimit(tlCtx, specialistTimelineTimeout)
			tlData, tlErr := p.specialistMatchTimeline(tlCtx, matchID, participant.ParticipantID)
			tlCancel()
			sm_tl_ticket.release(1)
			if tlErr != nil {
				if scanCtx.Err() != nil {
					return false, false, time.Time{}
				}
				if errors.Is(tlErr, errThrottled) || specialistErrorKind(tlErr) == "rate-limit" {
					return false, true, p.extractQuotaResetAt(tlErr, p.nowTime())
				}
				// 明确无时间线/404 时按既有规范标 TimelineSettled=true 发布。
			} else {
				runeRow.StarterItemIDs = append([]int64{}, tlData.StarterItemIDs...)
				if len(tlData.SkillOrder) > 0 {
					if runeRow.Build == nil {
						runeRow.Build = &gameplayRecommendationBuild{}
					}
					runeRow.Build.SkillOrder = append([]string{}, tlData.SkillOrder...)
				}
			}
		}
		runeRow.TimelineSettled = true

		// 尽力在短超时内补全对手段位（剩余额度 < 40 时延后以优先保详情与时间线），失败不阻塞同对位发布。
		if p.opponentRankScore != nil && runeRow.opponentPUUID != "" && p.canQuerySpecialistOpponentRank(p.nowTime()) {
			rankCtx, rankCancel := context.WithTimeout(scanCtx, specialistOpponentRankSoftWait)
			entry := p.opponentRankScore(rankCtx, runeRow.opponentPUUID)
			rankCancel()
			if entry.known {
				runeRow.OpponentTier = entry.tier
				runeRow.OpponentDivision = entry.division
				if entry.winRateKnown {
					wr := entry.winRate
					runeRow.OpponentWinRate = &wr
				}
			}
		}

		target.mu.Lock()
		if slotHasMatchLocked(slot, matchID, enemyID) || sm.fetchedTotal >= specialistSameMatchupTargetMax || sm.fetchedByPlayer[idx] >= specialistSameMatchupPerPlayerMax {
			target.mu.Unlock()
			return false, false, time.Time{}
		}
		if slot.sameMatchupRunes == nil {
			slot.sameMatchupRunes = make(map[int64][]gameplayRecommendationRune)
		}
		slot.sameMatchupRunes[enemyID] = append(slot.sameMatchupRunes[enemyID], runeRow)
		sm.fetchedByPlayer[idx]++
		sm.fetchedTotal++
		// 同步推进本槽位与其余槽位（含当前关注选手）的修订号并广播，确保任意页签的长轮询都能立即收到跨选手同对位新行。
		for _, s := range target.players {
			s.revision++
			s.broadcastLocked()
		}
		target.mu.Unlock()
		return true, false, time.Time{}
	}

	// fetchMatchWithGuard 按缓存优先 + 65 额度护栏读取单场对局详情。
	fetchMatchWithGuard := func(matchID string) (*riotMatch, bool, time.Time, error) {
		if cached := p.lookupCachedSpecialistMatch(matchID); cached != nil {
			return cached, false, time.Time{}, nil
		}
		okQuota, snap, sm_detail_ticket := p.reserve_same_matchup_bg_quota_ticket(p.clusterHost(), p.nowTime())
		if !okQuota {
			return nil, true, snap.resetAt, nil
		}
		stepCtx, cancelStep := specialistStepContext(scanCtx, specialistMatchDetailTimeout)
		m, err := p.matchByID(stepCtx, matchID)
		cancelStep()
		sm_detail_ticket.release(1)
		if err != nil {
			if errors.Is(err, errThrottled) || specialistErrorKind(err) == "rate-limit" {
				return nil, true, p.extractQuotaResetAt(err, p.nowTime()), err
			}
			return nil, false, time.Time{}, err
		}
		return m, false, time.Time{}, nil
	}

	// 阶段 3：逐位检查候选选手，遵守每选手最多 2 局、全目标最多 3 局；同时记录前 3 位是否获得 OP.GG 同对位线索。
	opggFoundClueInTop3 := false
	for _, idx := range playerOrder {
		if scanCtx.Err() != nil || p.specialistClosed.Load() || !p.isSpecialistTargetActive(target.key) {
			return
		}
		target.mu.Lock()
		if target.retired || idx >= len(target.players) {
			target.mu.Unlock()
			return
		}
		slot := target.players[idx]
		totalFetched := sm.fetchedTotal
		playerFetched := sm.fetchedByPlayer[idx]
		existingSame := countSlotSameMatchupLocked(slot, enemyID)
		puuid := slot.puuid
		knownIDs := append([]string(nil), slot.knownMatchIDs...)
		knownCount := slot.knownMatchIDsCount
		knownAt := slot.knownMatchIDsAt
		meta := slot.meta
		target.mu.Unlock()

		if totalFetched >= specialistSameMatchupTargetMax {
			completedAll = true
			return
		}
		playerCapLeft := specialistSameMatchupPerPlayerMax - max(playerFetched, existingSame)
		targetCapLeft := specialistSameMatchupTargetMax - totalFetched
		needForPlayer := min(playerCapLeft, targetCapLeft)
		if needForPlayer <= 0 {
			continue
		}
		if strings.TrimSpace(meta.Name) == "" || strings.TrimSpace(meta.Tagline) == "" {
			continue
		}

		// 3.1 获取账号 PUUID（优先复用已有 slot.puuid 或 7 天缓存）。
		if puuid == "" {
			cachedAcc := p.hasCachedSpecialistAccount(scanCtx, meta.Name, meta.Tagline)
			var sm_acc_ticket *specialist_quota_reservation
			if !cachedAcc {
				var okQuota bool
				var snap riotQuotaSnapshot
				okQuota, snap, sm_acc_ticket = p.reserve_same_matchup_bg_quota_ticket(p.clusterHost(), p.nowTime())
				if !okQuota {
					pausedByQuota = true
					pauseResetAt = snap.resetAt
					return
				}
			}
			accCtx, accCancel := specialistStepContext(scanCtx, specialistAccountTimeout)
			accCtx = withRiotAccountTTL(accCtx, specialistAccountCacheTTL)
			accCtx = context.WithValue(accCtx, riotPassiveAccountLookupKey{}, true)
			acc, accErr := p.accountByRiotID(accCtx, meta.Name, meta.Tagline)
			accCancel()
			if sm_acc_ticket != nil {
				sm_acc_ticket.release(1)
			}
			if accErr != nil {
				if scanCtx.Err() != nil {
					return
				}
				if errors.Is(accErr, errThrottled) || specialistErrorKind(accErr) == "rate-limit" {
					pausedByQuota = true
					pauseResetAt = p.extractQuotaResetAt(accErr, p.nowTime())
					return
				}
				continue
			}
			puuid = acc.PUUID
			target.mu.Lock()
			slot.puuid = puuid
			target.mu.Unlock()
		}

		// 3.2 获取近期 50 场排位 matchIDs（若前台已按 count=50 拉取且在有效期内则直接复用，0 重复请求）。
		now := p.nowTime()
		if len(knownIDs) == 0 || knownCount < specialistRuneSameMatchupIDCount || now.Sub(knownAt) >= specialistRecentSummaryTTL {
			okQuota, snap, sm_ids_ticket := p.reserve_same_matchup_bg_quota_ticket(p.clusterHost(), now)
			if !okQuota {
				pausedByQuota = true
				pauseResetAt = snap.resetAt
				return
			}
			idsCtx, idsCancel := specialistStepContext(scanCtx, specialistMatchIDsTimeout)
			fetchedIDs, idsErr := p.matchIDsFiltered(idsCtx, puuid, 0, specialistRuneSameMatchupIDCount, 420, "ranked")
			idsCancel()
			sm_ids_ticket.release(1)
			if idsErr != nil {
				if scanCtx.Err() != nil {
					return
				}
				if errors.Is(idsErr, errThrottled) || specialistErrorKind(idsErr) == "rate-limit" {
					pausedByQuota = true
					pauseResetAt = p.extractQuotaResetAt(idsErr, p.nowTime())
					return
				}
				continue
			}
			knownIDs = fetchedIDs
			target.mu.Lock()
			slot.knownMatchIDs = append([]string(nil), fetchedIDs...)
			slot.knownMatchIDsCount = specialistRuneSameMatchupIDCount
			slot.knownMatchIDsAt = p.nowTime()
			target.mu.Unlock()
		}
		if len(knownIDs) == 0 {
			continue
		}

		// 3.3 优先消费本地 specialist_match_index 直接命中的同对位 matchID。
		indexedHits := p.findSpecialistIndexedSameMatchupMatches(knownIDs, puuid, championID, position, enemyID)
		for _, mid := range indexedHits {
			if needForPlayer <= 0 || scanCtx.Err() != nil {
				break
			}
			target.mu.Lock()
			already := slotHasMatchLocked(slot, mid, enemyID)
			target.mu.Unlock()
			if already {
				continue
			}
			m, qPause, resetAt, fetchErr := fetchMatchWithGuard(mid)
			if qPause {
				pausedByQuota = true
				pauseResetAt = resetAt
				return
			}
			if fetchErr != nil || m == nil {
				continue
			}
			added, tlPause, tlReset := commitMatch(idx, slot, puuid, mid, m)
			if tlPause {
				pausedByQuota = true
				pauseResetAt = tlReset
				return
			}
			if added {
				needForPlayer--
			}
		}
		if needForPlayer <= 0 {
			continue
		}

		// 3.4 零额度扫描本地已缓存 Riot 对局（内存/磁盘），直接补全漏记索引的同对位局。
		cachedByID := make(map[string]*riotMatch, 16)
		for _, mid := range knownIDs {
			m := p.lookupCachedSpecialistMatch(mid)
			if m == nil {
				continue
			}
			cachedByID[mid] = m
			if needForPlayer <= 0 {
				continue
			}
			target.mu.Lock()
			already := slotHasMatchLocked(slot, mid, enemyID)
			target.mu.Unlock()
			if already {
				continue
			}
			part, ok := specialistParticipant(m, puuid)
			if !ok {
				continue
			}
			posKey := canonicalSpecialistPosition(riotPositionKey(part))
			opp := specialistOpponent(m, part, posKey)
			if isSpecialistExcludedShortOrRemakeMatch(m) {
				p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, true)
				continue
			}
			p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, false)
			if part.ChampionID == championID && posKey == position && opp.ChampionID == enemyID {
				added, tlPause, tlReset := commitMatch(idx, slot, puuid, mid, m)
				if tlPause {
					pausedByQuota = true
					pauseResetAt = tlReset
					return
				}
				if added {
					needForPlayer--
				}
			}
		}
		if needForPlayer <= 0 {
			continue
		}

		// 3.5 零 Riot 额度 OP.GG 预筛 → 通过序号对齐与单调二分定位目标 KR_matchId 并精准补拉。
		allOPGG := preScreenPlayer(idx)
		if len(allOPGG) == 0 {
			continue
		}
		// 借助已缓存的锚点对局估算 OP.GG 单双排列表与 Riot /ids 列表的下标偏移，力争首探命中。
		ordinalOffset := 0
		hasOrdinalOffset := false
		for j := 0; j < len(knownIDs) && !hasOrdinalOffset; j++ {
			anchorMatch := cachedByID[knownIDs[j]]
			if anchorMatch == nil {
				continue
			}
			for _, g := range allOPGG {
				if !g.HasRankedOrdinal {
					continue
				}
				if matched, _ := riotMatchMatchesOPGGSummary(anchorMatch, g); matched {
					ordinalOffset = j - g.RankedOrdinal
					hasOrdinalOffset = true
					break
				}
			}
		}

		opggTargets := make([]specialistOPGGMatchSummary, 0, 4)
		for _, g := range allOPGG {
			if opggSummaryMatchesTarget(g, championID, position, enemyID) {
				opggTargets = append(opggTargets, g)
			}
		}
		if len(opggTargets) == 0 {
			continue
		}
		if idx < specialistRunePlayerLimit {
			opggFoundClueInTop3 = true
		}

		for _, opggTarget := range opggTargets {
			if needForPlayer <= 0 || scanCtx.Err() != nil {
				break
			}
			lo, hi := 0, len(knownIDs)-1
			var directMatchID string
			var directMatch *riotMatch

			// 先用全部已知缓存锚点收紧 [lo, hi] 搜索区间，不消耗任何额度。
			for i, mid := range knownIDs {
				m := cachedByID[mid]
				if m == nil {
					continue
				}
				matched, cmp := riotMatchMatchesOPGGSummary(m, opggTarget)
				if matched {
					directMatchID = mid
					directMatch = m
					break
				}
				if cmp > 0 && i+1 > lo {
					lo = i + 1
				} else if cmp < 0 && i-1 < hi {
					hi = i - 1
				}
			}

			if directMatch != nil {
				added, tlPause, tlReset := commitMatch(idx, slot, puuid, directMatchID, directMatch)
				if tlPause {
					pausedByQuota = true
					pauseResetAt = tlReset
					return
				}
				if added {
					needForPlayer--
				}
				continue
			}

			// 有序二分探测：优先尝试 OP.GG 序号偏移猜测位，未命中再按时间单调性二分缩小范围。
			guessIdx := -1
			if opggTarget.HasRankedOrdinal {
				candidate := opggTarget.RankedOrdinal
				if hasOrdinalOffset {
					candidate += ordinalOffset
				}
				if candidate >= lo && candidate <= hi {
					guessIdx = candidate
				}
			}

			probeVisited := make(map[int]bool, specialistSameMatchupProbeMaxPerEntry)
			fetchErrors := 0
			for probe := 0; probe < specialistSameMatchupProbeMaxPerEntry && lo <= hi && needForPlayer > 0 && scanCtx.Err() == nil; probe++ {
				probeIdx := (lo + hi) / 2
				if probe == 0 && guessIdx >= lo && guessIdx <= hi {
					probeIdx = guessIdx
				}
				if probeVisited[probeIdx] {
					break
				}
				probeVisited[probeIdx] = true

				mid := knownIDs[probeIdx]
				target.mu.Lock()
				if sm.probedMatches[idx] == nil {
					sm.probedMatches[idx] = make(map[string]bool)
				}
				alreadyProbed := sm.probedMatches[idx][mid]
				target.mu.Unlock()

				m := cachedByID[mid]
				if m == nil {
					if alreadyProbed {
						m = p.lookupCachedSpecialistMatch(mid)
					}
				}
				if m == nil {
					var qPause bool
					var resetAt time.Time
					var fetchErr error
					m, qPause, resetAt, fetchErr = fetchMatchWithGuard(mid)
					if qPause {
						pausedByQuota = true
						pauseResetAt = resetAt
						return
					}
					if fetchErr != nil || m == nil {
						fetchErrors++
						if fetchErrors >= 2 {
							break
						}
						lo = probeIdx + 1
						continue
					}
					cachedByID[mid] = m
					target.mu.Lock()
					sm.probedMatches[idx][mid] = true
					target.mu.Unlock()
				}

				// 每拉取一场详情都立刻记录其对位英雄到小索引，重开/极短局记入排除标记。
				if part, ok := specialistParticipant(m, puuid); ok {
					posKey := canonicalSpecialistPosition(riotPositionKey(part))
					opp := specialistOpponent(m, part, posKey)
					p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, isSpecialistExcludedShortOrRemakeMatch(m))
				}

				matched, cmp := riotMatchMatchesOPGGSummary(m, opggTarget)
				if matched {
					added, tlPause, tlReset := commitMatch(idx, slot, puuid, mid, m)
					if tlPause {
						pausedByQuota = true
						pauseResetAt = tlReset
						return
					}
					if added {
						needForPlayer--
					}
					break
				}

				// 若探测途中意外命中真实同对位对局，顺手收录以免浪费本次 Riot 详情额度。
				if part, ok := specialistParticipant(m, puuid); ok {
					posKey := canonicalSpecialistPosition(riotPositionKey(part))
					opp := specialistOpponent(m, part, posKey)
					if part.ChampionID == championID && posKey == position && opp.ChampionID == enemyID {
						added, tlPause, tlReset := commitMatch(idx, slot, puuid, mid, m)
						if tlPause {
							pausedByQuota = true
							pauseResetAt = tlReset
							return
						}
						if added {
							needForPlayer--
						}
					}
				}

				if cmp > 0 {
					lo = probeIdx + 1
				} else if cmp < 0 {
					hi = probeIdx - 1
				} else {
					// 时间戳落入同一 180 秒容差窗但时长不匹配：检查相邻两场后结束本次定位。
					for _, neighbor := range []int{probeIdx - 1, probeIdx + 1} {
						if neighbor < lo || neighbor > hi || probeVisited[neighbor] || needForPlayer <= 0 {
							continue
						}
						probeVisited[neighbor] = true
						nMid := knownIDs[neighbor]
						nm := cachedByID[nMid]
						if nm == nil {
							var qPause bool
							var resetAt time.Time
							var fetchErr error
							nm, qPause, resetAt, fetchErr = fetchMatchWithGuard(nMid)
							if qPause {
								pausedByQuota = true
								pauseResetAt = resetAt
								return
							}
							if fetchErr != nil || nm == nil {
								continue
							}
							cachedByID[nMid] = nm
							target.mu.Lock()
							sm.probedMatches[idx][nMid] = true
							target.mu.Unlock()
						}
						if nMatched, _ := riotMatchMatchesOPGGSummary(nm, opggTarget); nMatched {
							added, tlPause, tlReset := commitMatch(idx, slot, puuid, nMid, nm)
							if tlPause {
								pausedByQuota = true
								pauseResetAt = tlReset
								return
							}
							if added {
								needForPlayer--
							}
							break
						}
					}
					break
				}
			}
		}
	}

	// 阶段 4（R338 P1 Riot 安全余量兜底）：
	// 若 OP.GG 预筛对前 3 位选手均未返回任何同对位线索，且当前 Riot 120s 窗口已用 < 45 次，
	// 按序对尚未扫描的第 2、3 位选手（下标 1、2）各探查前 3 场排位详情，每场回写含 OpponentChampionID 的小索引，
	// 命中同对位即补拉时间线并置顶；严格受 55/65 护栏与 10 次可见行预留约束。
	if !opggFoundClueInTop3 && scanCtx.Err() == nil && !p.specialistClosed.Load() && p.isSpecialistTargetActive(target.key) {
		for _, idx := range []int{1, 2} {
			if scanCtx.Err() != nil || p.specialistClosed.Load() || !p.isSpecialistTargetActive(target.key) {
				return
			}
			if !p.canRunSameMatchupRiotFallback(p.clusterHost(), p.nowTime()) {
				break
			}
			target.mu.Lock()
			if target.retired || idx >= len(target.players) || sm.fetchedTotal >= specialistSameMatchupTargetMax {
				target.mu.Unlock()
				break
			}
			slot := target.players[idx]
			// 仅探查尚未扫描完成的第 2、3 位选手（已有常规行或已进入 ready/empty/failed 的跳过；若刚被后台预取启动且尚无行，依赖 matchByID single-flight 零重复探查前 3 场）。
			if len(slot.runes) > 0 || (slot.state != specialistPlayerStateIdle && slot.state != specialistPlayerStateScanning) {
				target.mu.Unlock()
				continue
			}
			existingSame := countSlotSameMatchupLocked(slot, enemyID)
			playerCapLeft := specialistSameMatchupPerPlayerMax - max(sm.fetchedByPlayer[idx], existingSame)
			targetCapLeft := specialistSameMatchupTargetMax - sm.fetchedTotal
			needForPlayer := min(playerCapLeft, targetCapLeft)
			puuid := slot.puuid
			knownIDs := append([]string(nil), slot.knownMatchIDs...)
			target.mu.Unlock()
			if needForPlayer <= 0 || puuid == "" || len(knownIDs) == 0 {
				continue
			}
			probeLimit := min(specialistSameMatchupRiotFallbackProbes, len(knownIDs))
			for j := 0; j < probeLimit && needForPlayer > 0 && scanCtx.Err() == nil; j++ {
				mid := knownIDs[j]
				target.mu.Lock()
				alreadyHas := slotHasMatchLocked(slot, mid, enemyID)
				if sm.probedMatches[idx] == nil {
					sm.probedMatches[idx] = make(map[string]bool)
				}
				alreadyProbed := sm.probedMatches[idx][mid]
				target.mu.Unlock()
				if alreadyHas || alreadyProbed {
					continue
				}
				// 已有含对位英雄的小索引且不匹配当前同对位时直接跳过，节省额度。
				if idxEntry, ok := p.lookupSpecialistMatchIndex(mid, puuid); ok && idxEntry.OpponentChampionID > 0 {
					if idxEntry.ChampionID != championID || idxEntry.Position != position || idxEntry.OpponentChampionID != enemyID {
						continue
					}
				}
				m, qPause, resetAt, fetchErr := fetchMatchWithGuard(mid)
				if qPause {
					pausedByQuota = true
					pauseResetAt = resetAt
					return
				}
				if fetchErr != nil || m == nil {
					continue
				}
				target.mu.Lock()
				sm.probedMatches[idx][mid] = true
				target.mu.Unlock()
				if part, ok := specialistParticipant(m, puuid); ok {
					posKey := canonicalSpecialistPosition(riotPositionKey(part))
					opp := specialistOpponent(m, part, posKey)
					excluded := isSpecialistExcludedShortOrRemakeMatch(m)
					p.storeSpecialistMatchIndexEntry(mid, puuid, part.ChampionID, posKey, opp.ChampionID, excluded)
					if !excluded && part.ChampionID == championID && posKey == position && opp.ChampionID == enemyID {
						added, tlPause, tlReset := commitMatch(idx, slot, puuid, mid, m)
						if tlPause {
							pausedByQuota = true
							pauseResetAt = tlReset
							return
						}
						if added {
							needForPlayer--
						}
					}
				}
			}
		}
	}

	completedAll = true
}
