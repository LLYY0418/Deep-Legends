package main

import (
	"image"
	"math"
	"sync"
	"time"
)

// R325 W3 T10：海克斯选卡识别状态机、单槽刷新防抖（≤0.1s 清旧、停稳 ≤0.25s 出新）、诊断事件与性能指标聚合。
// 设计目标：零大缓冲保存（单槽仅保留 16x16 图标 + 16x8 标题共 384B 缩略快照）、纯逻辑跨平台、确定性可测。

// MayhemRecognizerPhase 表示识别状态机主阶段。
type MayhemRecognizerPhase uint8

const (
	MayhemPhaseIdle      MayhemRecognizerPhase = iota // 等待选卡面板出现
	MayhemPhaseAppearing                              // 门禁首次命中，等待连续确认
	MayhemPhaseActive                                 // 选卡面板可见，逐槽跟踪识别与刷新
)

func (p MayhemRecognizerPhase) String() string {
	switch p {
	case MayhemPhaseIdle:
		return "idle"
	case MayhemPhaseAppearing:
		return "appearing"
	case MayhemPhaseActive:
		return "active"
	default:
		return "unknown"
	}
}

// MayhemEngineConfig 集中配置状态机防抖、帧差阈值与自我保护参数。
type MayhemEngineConfig struct {
	AppearConfirmFrames    int              // 连续命中门禁确认面板出现的帧数（默认 2）
	DisappearConfirmFrames int              // 连续未命中门禁确认面板消失的帧数（默认 2）
	RerollStableFrames     int              // 刷新后动画停稳需连续满足稳态的帧数（默认 2）
	RerollIconMAD          float64          // 单槽触发刷新清空的图标区帧差门槛
	RerollTitleMAD         float64          // 单槽触发刷新清空的标题区帧差门槛（无 Tooltip 时）
	RerollTitleHamming     int              // 单槽触发刷新清空的标题指纹汉明距离门槛
	StableIconMAD          float64          // 判定图标已停稳的最大帧差
	StableTitleMAD         float64          // 判定标题已停稳的最大帧差
	IdlePollInterval       time.Duration    // 等待期建议采样间隔（300ms）
	ActivePollInterval     time.Duration    // 选卡期建议采样间隔（80ms）
	SlowFrameBudgetMs      float64          // 单帧识别耗时触发自保护降频的门槛（50ms）
	SlowFrameConsecutive   int              // 连续超预算帧数触发降频
	BlackFramePauseCount   int              // 连续黑屏帧数进入低频保护
	MinGameTimeSec         float64          // 2999 辅助门控：避开开局过场动画（1.0s）
	UnknownRetryInterval   time.Duration    // 非遮挡 unknown 槽自动重试间隔（默认 250ms）
	UnknownMaxRetries      int              // 非遮挡 unknown 槽自动重试次数上限（默认 5）
	Now                    func() time.Time // 可选时钟函数（nil 时默认 time.Now），供离线时序测试注入确定性单调时钟
}

// DefaultMayhemEngineConfig 返回符合方案 §2.3/§2.4 与工单 R1 的默认状态机配置。
func DefaultMayhemEngineConfig() MayhemEngineConfig {
	return MayhemEngineConfig{
		AppearConfirmFrames:    2,
		DisappearConfirmFrames: 2,
		RerollStableFrames:     2,
		RerollIconMAD:          18.0,
		RerollTitleMAD:         18.0,
		RerollTitleHamming:     42,
		StableIconMAD:          5.5,
		StableTitleMAD:         7.0,
		IdlePollInterval:       300 * time.Millisecond,
		ActivePollInterval:     80 * time.Millisecond,
		SlowFrameBudgetMs:      50.0,
		SlowFrameConsecutive:   3,
		BlackFramePauseCount:   10,
		MinGameTimeSec:         1.0,
		UnknownRetryInterval:   250 * time.Millisecond,
		UnknownMaxRetries:      5,
	}
}

const (
	// mayhemPendingRoundCheckStableGrayMaxFrames 与 mayhemPendingRoundCheckStableGrayMaxWindow 限制全槽已停稳但处于灰区时的复核窗口：
	// 缩窄至 5 帧且 <=400ms 快速收敛落定当前轮，避免已停稳卡组被闷屏 1 秒以上。
	mayhemPendingRoundCheckStableGrayMaxFrames = 5
	mayhemPendingRoundCheckStableGrayMaxWindow = 400 * time.Millisecond
	// mayhemPendingRoundCheckMaxFrames 与 mayhemPendingRoundCheckMaxWindow 仅用于含 loading 淡入动画帧的复核窗口：
	// 给足 1000ms 等待，避免 55-60ms 轮询下棱彩淡入（~770ms）提前超时锁死旧轮次。
	mayhemPendingRoundCheckMaxFrames = 12
	mayhemPendingRoundCheckMaxWindow = 1000 * time.Millisecond
	// mayhemSettledSnapStableFrames 要求已稳定槽连续稳定达到该帧数后才更新 settled* 基准快照，
	// 避免收起慢淡出重复帧污染挂起快照。
	mayhemSettledSnapStableFrames = 3
	// mayhemSettledDarkenGuardLuma 与 mayhemPanelDarkenSlotLuma 防止整体变暗/淡出帧覆盖清晰的 settled* 基准快照。
	mayhemSettledDarkenGuardLuma = 8.0
	mayhemPanelDarkenSlotLuma    = 6.0
	// mayhemMultiSlotSurgeConfirmFrames 要求多槽（>=2）同时剧变连续达到确认帧数才触发重随，
	// 屏蔽游戏原生收起/关闭前 1~2 帧淡出位移过渡帧对 prevIconThumb、lastTitleFP 与稳态快照的污染。
	mayhemMultiSlotSurgeConfirmFrames = 3
	// mayhemMaxBinarizedOCRPerFrame 限制单帧最多追加 1 次白底黑字二值化兜底 OCR，防止多槽同时未命中击穿单帧耗时预算。
	mayhemMaxBinarizedOCRPerFrame = 1
)

type mayhemSlotTracker struct {
	state                 MayhemRecognizerSlotState
	hasPrevIcon           bool
	prevIconThumb         [mayhemIconVecLen]uint8 // 256B
	hasPrevTitle          bool
	prevTitleThumb        [128]uint8 // 16x8 = 128B
	lastTitleFP           MayhemTitleFingerprint
	prevTooltipBlk        bool
	hasSettledSnap        bool
	settledState          MayhemRecognizerSlotState
	settledHasIcon        bool
	settledIconThumb      [mayhemIconVecLen]uint8
	settledHasTitle       bool
	settledTitleThumb     [128]uint8
	settledTitleFP        MayhemTitleFingerprint
	rerolling             bool
	rerollStartedAt       time.Time
	stabilizedAt          time.Time
	stableStreak          int
	steadySnapStreak      int
	unknownRetries        int
	unknownMicroBurstUsed bool
	lastRetryAt           time.Time
	binarizedTried        bool
	binarizedTriedFP      MayhemTitleFingerprint
	lastOCRBinarized      bool
}

func (tr *mayhemSlotTracker) captureSettledSnapshot(
	iconThumb [mayhemIconVecLen]uint8,
	iconOK bool,
	titleThumb [128]uint8,
	titleOK bool,
) {
	if tr.rerolling || tr.state.Status == MayhemSlotStatusLoading {
		return
	}
	tr.hasSettledSnap = true
	tr.settledState = tr.state
	if iconOK {
		tr.settledIconThumb = iconThumb
		tr.settledHasIcon = true
	} else if tr.hasPrevIcon && !tr.settledHasIcon {
		tr.settledIconThumb = tr.prevIconThumb
		tr.settledHasIcon = true
	}
	if titleOK {
		tr.settledTitleThumb = titleThumb
		tr.settledHasTitle = true
	} else if tr.hasPrevTitle && !tr.settledHasTitle {
		tr.settledTitleThumb = tr.prevTitleThumb
		tr.settledHasTitle = true
	}
	if tr.lastTitleFP.Valid {
		tr.settledTitleFP = tr.lastTitleFP
	}
}

type mayhemSuspendedSlot struct {
	state          MayhemRecognizerSlotState
	hasPrevIcon    bool
	prevIconThumb  [mayhemIconVecLen]uint8
	hasPrevTitle   bool
	prevTitleThumb [128]uint8
	lastTitleFP    MayhemTitleFingerprint
}

// mayhemSuspendedRound 保存游戏原生「收起海克斯卡片」时的本轮快照，用于区分再次展开同一轮与真正进入下一轮。
type mayhemSuspendedRound struct {
	valid     bool
	round     int
	cardCount int
	rarity    string
	slots     [4]mayhemSuspendedSlot
}

type mayhemSuspendDecision uint8

const (
	mayhemSuspendNone mayhemSuspendDecision = iota
	mayhemSuspendResume
	mayhemSuspendAdvance
	mayhemSuspendUncertain
)

// MayhemFrameInput 封装单帧识别所需的全部输入（时间戳显式注入以支持离线确定性时序回放）。
type MayhemFrameInput struct {
	View      MayhemPixelView
	GameRect  MayhemRecognizerRect
	DPIScale  float64
	Timestamp time.Time
	CaptureMs float64 // 上游截屏耗时（供 metrics 统计）
}

// MayhemStepOutput 汇总单帧处理后向外发射的协议事件与调试信息。
type MayhemStepOutput struct {
	Gate             MayhemGateResult
	StateEvents      []MayhemRecognizerStateEvent
	DiagEvents       []MayhemRecognizerDiagEvent
	TitleCacheEvents []MayhemRecognizerTitleCacheEvent
	RecognizeMs      float64
}

// MayhemRecognizerEngine 是 R325 局内海克斯识别纯逻辑核心，串联几何、门禁、三层匹配与轮次状态机。
// 所有导出方法均受 mu 互斥保护，可供 stdin 命令协程、截屏定时协程与指标上报协程并发安全调用。
type MayhemRecognizerEngine struct {
	mu        sync.Mutex
	geomCfg   MayhemGeometryTable
	gateCfg   MayhemGateConfig
	engineCfg MayhemEngineConfig

	matcher    *MayhemCatalogMatcher
	titleCache *MayhemTitleCache
	ocr        MayhemTitleOCR
	metrics    *MayhemMetricsCollector
	nowFn      func() time.Time

	// 会话与设置状态（由 stdin 命令更新）。
	gameIDHash  string
	championID  int
	patch       string
	overlayEmit bool
	settings    MayhemRecognizerSettings
	hasGameTick bool
	gameTimeSec float64
	playerLevel int
	gameMode    string
	stopped     bool

	// 轮次与面板状态机。
	phase                      MayhemRecognizerPhase
	seq                        int64
	completedRounds            int
	currentRound               int
	activeCardCount            int
	activeRarity               string
	activeGameRect             MayhemRecognizerRect
	appearStreak               int
	appearFirstAt              time.Time
	lastFrameAt                time.Time
	absentStreak               int
	roundObserved              bool
	suspended                  mayhemSuspendedRound
	pendingRoundCheck          bool
	pendingRoundFrames         int
	pendingRoundStartedAt      time.Time
	pendingStableGrayFrames    int
	pendingStableGrayStartedAt time.Time
	appearEmitted              bool
	multiSlotSurgeStreak       int
	slots                      [4]mayhemSlotTracker

	// 自我保护降频状态。
	slowStreak  int
	blackStreak int
	throttled   bool
}

// NewMayhemRecognizerEngine 构造纯逻辑识别引擎。
func NewMayhemRecognizerEngine(
	matcher *MayhemCatalogMatcher,
	titleCache *MayhemTitleCache,
	ocr MayhemTitleOCR,
	geomCfg *MayhemGeometryTable,
	gateCfg *MayhemGateConfig,
	engineCfg *MayhemEngineConfig,
) *MayhemRecognizerEngine {
	if matcher == nil {
		matcher = NewMayhemCatalogMatcher(nil, nil)
	}
	if titleCache == nil {
		titleCache = NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	}
	gTbl := DefaultMayhemGeometryTable()
	if geomCfg != nil {
		gTbl = *geomCfg
	}
	gtCfg := DefaultMayhemGateConfig()
	if gateCfg != nil {
		gtCfg = *gateCfg
	}
	enCfg := DefaultMayhemEngineConfig()
	if engineCfg != nil {
		enCfg = *engineCfg
	}
	nowFn := enCfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &MayhemRecognizerEngine{
		geomCfg:    gTbl,
		gateCfg:    gtCfg,
		engineCfg:  enCfg,
		matcher:    matcher,
		titleCache: titleCache,
		ocr:        ocr,
		metrics:    NewMayhemMetricsCollector(),
		nowFn:      nowFn,
		settings: MayhemRecognizerSettings{
			AugmentCards:   true,
			RecommendBadge: true,
			StyleFitHint:   true,
		},
	}
}

// Phase 返回状态机当前阶段。
func (e *MayhemRecognizerEngine) Phase() MayhemRecognizerPhase {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.phase
}

// CurrentRound 返回当前或下一轮海克斯选卡轮次（从 1 开始）。
func (e *MayhemRecognizerEngine) CurrentRound() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.phase == MayhemPhaseActive {
		return e.currentRound
	}
	if e.suspended.valid && e.suspended.round > 0 {
		return e.suspended.round
	}
	return e.completedRounds + 1
}

// CompletedRounds 返回已完成并关闭的选卡轮次数。
func (e *MayhemRecognizerEngine) CompletedRounds() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.completedRounds
}

// SuggestedPollInterval 返回当前状态及自我保护机制下的推荐截屏采样间隔。
func (e *MayhemRecognizerEngine) SuggestedPollInterval() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || !e.settings.AugmentCards {
		return e.engineCfg.IdlePollInterval
	}
	if e.blackStreak >= e.engineCfg.BlackFramePauseCount {
		return time.Second
	}
	base := e.engineCfg.IdlePollInterval
	if e.phase == MayhemPhaseAppearing || e.phase == MayhemPhaseActive {
		base = e.engineCfg.ActivePollInterval
	}
	if e.throttled {
		return base * 2
	}
	return base
}

// HandleCommand 处理来自主后端 stdin 的单条协议命令，并返回可能触发的立即状态事件（例如关开关立即隐藏）。
func (e *MayhemRecognizerEngine) HandleCommand(cmd MayhemRecognizerCommand) []MayhemRecognizerStateEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch cmd.Cmd {
	case MayhemCmdInitCatalog:
		if len(cmd.Catalog) > 0 || cmd.Replace {
			e.matcher.LoadCatalog(cmd.Catalog, cmd.Replace)
		}
		if len(cmd.TitleCache) > 0 || cmd.Replace {
			e.titleCache.ImportEntries(cmd.TitleCache, cmd.Replace)
		}
	case MayhemCmdStart:
		e.resetSession()
		e.gameIDHash = cmd.GameIDHash
		e.championID = cmd.ChampionID
		e.patch = cmd.Patch
		e.overlayEmit = cmd.OverlayEmit
		if cmd.Settings != nil {
			e.settings = *cmd.Settings
		}
		e.stopped = false
	case MayhemCmdGameTick:
		e.hasGameTick = true
		e.gameTimeSec = cmd.GameTimeSec
		e.playerLevel = cmd.Level
		e.gameMode = cmd.GameMode
	case MayhemCmdSettings:
		if cmd.Settings != nil {
			wasEnabled := e.settings.AugmentCards
			e.settings = *cmd.Settings
			if wasEnabled && !e.settings.AugmentCards && e.phase == MayhemPhaseActive {
				e.suspendActiveRound()
				ev := e.emitDisappearState()
				e.resetRoundOnly()
				return []MayhemRecognizerStateEvent{ev}
			}
		}
	case MayhemCmdStop:
		e.stopped = true
		if e.phase == MayhemPhaseActive {
			ev := e.emitDisappearState()
			e.resetSession()
			return []MayhemRecognizerStateEvent{ev}
		}
		e.resetSession()
	}
	return nil
}

func (e *MayhemRecognizerEngine) resetSession() {
	e.resetRoundOnly()
	e.suspended = mayhemSuspendedRound{}
	e.completedRounds = 0
	e.currentRound = 0
	e.hasGameTick = false
	e.gameTimeSec = 0
	e.playerLevel = 0
	e.gameMode = ""
	e.slowStreak = 0
	e.blackStreak = 0
	e.throttled = false
}

func (e *MayhemRecognizerEngine) clearPendingRoundCheck() {
	e.pendingRoundCheck = false
	e.pendingRoundFrames = 0
	e.pendingRoundStartedAt = time.Time{}
	e.pendingStableGrayFrames = 0
	e.pendingStableGrayStartedAt = time.Time{}
}

func (e *MayhemRecognizerEngine) resetRoundOnly() {
	e.phase = MayhemPhaseIdle
	e.activeCardCount = 0
	e.activeRarity = ""
	e.appearStreak = 0
	e.appearFirstAt = time.Time{}
	e.lastFrameAt = time.Time{}
	e.absentStreak = 0
	e.roundObserved = false
	e.appearEmitted = false
	e.clearPendingRoundCheck()
	e.multiSlotSurgeStreak = 0
	for i := range e.slots {
		e.slots[i] = mayhemSlotTracker{}
	}
}

// suspendActiveRound 将当前活跃轮稳定快照保存到挂起态而不递增 completedRounds；
// 优先采用最近稳态基准快照以隔离收起淡出/位移过渡帧污染，若同一轮闪展开未落稳即再次收起则保留原已识别槽位。
func (e *MayhemRecognizerEngine) suspendActiveRound() {
	if e.activeCardCount <= 0 || e.currentRound <= 0 {
		return
	}
	if e.pendingRoundCheck && e.suspended.valid {
		// 入场复核尚未落定即再次收起：保留原挂起稳态快照不被灰区/淡入过渡帧污染。
		return
	}
	sameSuspended := e.suspended.valid && e.suspended.round == e.currentRound && e.suspended.cardCount == e.activeCardCount
	next := mayhemSuspendedRound{
		valid:     true,
		round:     e.currentRound,
		cardCount: e.activeCardCount,
		rarity:    e.activeRarity,
	}
	if sameSuspended && (next.rarity == "" || next.rarity == MayhemRarityUnknown) && e.suspended.rarity != "" {
		next.rarity = e.suspended.rarity
	}
	for i := 0; i < e.activeCardCount && i < len(e.slots); i++ {
		tr := &e.slots[i]
		prev := e.suspended.slots[i]
		if sameSuspended && tr.state.Status == MayhemSlotStatusLoading && prev.state.Status == MayhemSlotStatusReady {
			next.slots[i] = prev
			continue
		}
		snap := mayhemSuspendedSlot{
			state:          tr.state,
			hasPrevIcon:    tr.hasPrevIcon,
			prevIconThumb:  tr.prevIconThumb,
			hasPrevTitle:   tr.hasPrevTitle,
			prevTitleThumb: tr.prevTitleThumb,
			lastTitleFP:    tr.lastTitleFP,
		}
		if tr.hasSettledSnap {
			// 挂起期间优先保留稳态时的基准像素快照与标题指纹，防止收起前的淡出或烟雾帧污染下一次展开比对。
			if !tr.rerolling && tr.state.Status == MayhemSlotStatusLoading && tr.settledState.Status != MayhemSlotStatusLoading {
				snap.state = tr.settledState
			}
			if tr.settledHasIcon {
				snap.hasPrevIcon = true
				snap.prevIconThumb = tr.settledIconThumb
			}
			if tr.settledHasTitle {
				snap.hasPrevTitle = true
				snap.prevTitleThumb = tr.settledTitleThumb
			}
			if tr.settledTitleFP.Valid {
				snap.lastTitleFP = tr.settledTitleFP
			}
		}
		if sameSuspended {
			if !snap.hasPrevIcon && prev.hasPrevIcon {
				snap.hasPrevIcon = true
				snap.prevIconThumb = prev.prevIconThumb
			}
			if !snap.hasPrevTitle && prev.hasPrevTitle {
				snap.hasPrevTitle = true
				snap.prevTitleThumb = prev.prevTitleThumb
			}
			if !snap.lastTitleFP.Valid && prev.lastTitleFP.Valid {
				snap.lastTitleFP = prev.lastTitleFP
			}
		}
		next.slots[i] = snap
	}
	e.suspended = next
}

// classifySuspendedResume 对比当前帧卡组与挂起轮次快照，判定「同一轮展开 / 真正进入下一轮 / 判据不确定」。
// 仅在「确定不同」时计入不匹配，模糊灰区一律归为不确定（宁可不自增），交由后续有限窗口稳定帧复核。
func (e *MayhemRecognizerEngine) classifySuspendedResume(
	gate MayhemGateResult,
	curIcons *[4][mayhemIconVecLen]uint8,
	curIconOK *[4]bool,
	curFPs *[4]MayhemTitleFingerprint,
	curStable *[4]bool,
) (decision mayhemSuspendDecision, slotMatched [4]bool, slotDefinitelyChanged [4]bool) {
	if !e.suspended.valid || e.suspended.round <= 0 {
		return mayhemSuspendNone, slotMatched, slotDefinitelyChanged
	}
	if gate.CardCount != e.suspended.cardCount {
		return mayhemSuspendAdvance, slotMatched, slotDefinitelyChanged
	}
	titleDiffLimit := e.engineCfg.RerollTitleHamming
	if titleDiffLimit <= 34 {
		titleDiffLimit = 42
	}
	iconDiffLimit := e.engineCfg.RerollIconMAD
	if iconDiffLimit <= 10.0 {
		iconDiffLimit = 18.0
	}
	rarityDefinitelyDifferent := e.suspended.rarity != "" && e.suspended.rarity != MayhemRarityUnknown &&
		gate.Rarity != "" && gate.Rarity != MayhemRarityUnknown &&
		gate.Rarity != e.suspended.rarity

	matchedCount := 0
	mismatchedStableCount := 0
	for i := 0; i < gate.CardCount && i < len(e.suspended.slots); i++ {
		prev := &e.suspended.slots[i]
		tooltipBlk := i < len(gate.TooltipBlocked) && gate.TooltipBlocked[i]
		titleDist := -1
		if !tooltipBlk && curFPs[i].Valid && prev.lastTitleFP.Valid {
			titleDist = MayhemTitleFingerprintDistance(curFPs[i], prev.lastTitleFP)
		}
		iconMAD := -1.0
		if curIconOK[i] && prev.hasPrevIcon {
			iconMAD = thumbMAD256(&curIcons[i], &prev.prevIconThumb)
		}
		iconMatched := iconMAD >= 0 && iconMAD <= 10.0
		iconDefinitelyDifferent := iconMAD >= iconDiffLimit
		titleMatched := titleDist >= 0 && titleDist <= 34
		titleDefinitelyDifferent := titleDist >= 0 && titleDist > titleDiffLimit
		definitelyChanged := iconDefinitelyDifferent || titleDefinitelyDifferent
		slotDefinitelyChanged[i] = definitelyChanged

		// 当两轮稀有度均已知且明确变化（如银->金）时，不再仅凭无标题佐证的共享图标判为同卡。
		slotSame := !definitelyChanged &&
			(titleMatched || (iconMatched && !rarityDefinitelyDifferent))
		if slotSame {
			slotMatched[i] = true
			matchedCount++
			continue
		}
		// 仅「确定不同」的稳定槽才计入不匹配；灰区（如 10 < iconMAD < 18 且标题未明确不同）不计入不匹配。
		if curStable[i] && definitelyChanged {
			mismatchedStableCount++
		}
	}

	minMatch := mayhemMaxInt(1, gate.CardCount-1)
	if matchedCount >= minMatch {
		return mayhemSuspendResume, slotMatched, slotDefinitelyChanged
	}
	if mismatchedStableCount >= 2 {
		return mayhemSuspendAdvance, slotMatched, slotDefinitelyChanged
	}
	if rarityDefinitelyDifferent && matchedCount == 0 && mismatchedStableCount >= 1 {
		return mayhemSuspendAdvance, slotMatched, slotDefinitelyChanged
	}
	return mayhemSuspendUncertain, slotMatched, slotDefinitelyChanged
}

// FlushMetrics 输出统计周期内的 §3.1 metrics 事件并重置窗口样本。
func (e *MayhemRecognizerEngine) FlushMetrics(windowMs int64, cpuPct, workingSetMB float64) MayhemRecognizerMetricsEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.metrics.Flush(windowMs, cpuPct, workingSetMB)
}

// now 返回当前时刻；若测试通过 MayhemEngineConfig.Now 注入确定性时钟则走注入函数。
func (e *MayhemRecognizerEngine) now() time.Time {
	if e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

// ProcessFrame 处理单帧截图并推进状态机，返回产生的状态变更与诊断事件。
func (e *MayhemRecognizerEngine) ProcessFrame(in MayhemFrameInput) MayhemStepOutput {
	e.mu.Lock()
	defer e.mu.Unlock()

	startWall := e.now()
	var out MayhemStepOutput

	if e.stopped || !e.settings.AugmentCards {
		return out
	}
	// 2999 辅助门控：若已收到游戏时间且仍处于开局前 1 秒过场动画，直接跳过门禁防误触发。
	if e.hasGameTick && e.gameTimeSec < e.engineCfg.MinGameTimeSec {
		return out
	}
	ts := in.Timestamp
	if ts.IsZero() {
		ts = startWall
	}

	if in.CaptureMs >= 0 {
		e.metrics.RecordCapture(in.CaptureMs)
	}

	gate := EvaluateMayhemGate(in.View, in.GameRect, in.DPIScale, &e.geomCfg, &e.gateCfg)
	out.Gate = gate

	if gate.BlackFrame {
		e.metrics.RecordBlackFrame()
		e.blackStreak++
		if e.blackStreak == e.engineCfg.BlackFramePauseCount {
			e.metrics.RecordThrottled()
		}
		switch e.phase {
		case MayhemPhaseAppearing:
			// 出现确认中断于黑屏，放弃未确认计数，防止跨黑屏误拼连续帧。
			e.resetRoundOnly()
		case MayhemPhaseActive:
			// 活跃期连续黑屏达到消失确认门槛时挂起当前轮并发射 disappear，不递增 completedRounds，切屏回来可恢复同一轮。
			e.absentStreak++
			disappearThreshold := mayhemMaxInt(1, e.engineCfg.DisappearConfirmFrames)
			if e.absentStreak >= disappearThreshold {
				if e.appearEmitted {
					if !e.roundObserved {
						out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
					}
					e.suspendActiveRound()
					out.StateEvents = append(out.StateEvents, e.emitDisappearState())
				} else {
					e.suspendActiveRound()
				}
				e.resetRoundOnly()
			}
		}
		e.finishFrameMetrics(startWall, &out)
		return out
	}
	e.blackStreak = 0

	switch e.phase {
	case MayhemPhaseIdle:
		if gate.Present {
			e.phase = MayhemPhaseAppearing
			e.appearStreak = 1
			e.appearFirstAt = ts
			e.activeCardCount = gate.CardCount
			e.activeRarity = gate.Rarity
			e.activeGameRect = in.GameRect
			e.snapshotSlotThumbs(in.View, gate.Layout, gate.TooltipBlocked)
			if e.engineCfg.AppearConfirmFrames <= 1 {
				e.enterActive(in, gate, ts, &out)
			}
		}

	case MayhemPhaseAppearing:
		if !gate.Present || gate.CardCount != e.activeCardCount {
			if gate.Present {
				// 槽数跳变：以新槽数重新计数。
				e.appearStreak = 1
				e.appearFirstAt = ts
				e.activeCardCount = gate.CardCount
				e.activeRarity = gate.Rarity
				e.activeGameRect = in.GameRect
				e.snapshotSlotThumbs(in.View, gate.Layout, gate.TooltipBlocked)
			} else {
				e.resetRoundOnly()
			}
			break
		}
		e.appearStreak++
		if gate.Rarity != MayhemRarityUnknown {
			e.activeRarity = gate.Rarity
		}
		e.activeGameRect = in.GameRect
		if e.appearStreak >= e.engineCfg.AppearConfirmFrames {
			e.enterActive(in, gate, ts, &out)
		} else {
			e.snapshotSlotThumbs(in.View, gate.Layout, gate.TooltipBlocked)
		}

	case MayhemPhaseActive:
		e.stepActive(in, gate, ts, startWall, &out)
	}

	e.finishFrameMetrics(startWall, &out)
	return out
}

func (e *MayhemRecognizerEngine) finishFrameMetrics(startWall time.Time, out *MayhemStepOutput) {
	elapsed := e.now().Sub(startWall)
	if elapsed < 0 {
		elapsed = 0
	}
	elapsedMs := float64(elapsed.Microseconds()) / 1000.0
	out.RecognizeMs = elapsedMs
	e.metrics.RecordRecognize(elapsedMs)
	if elapsedMs > e.engineCfg.SlowFrameBudgetMs {
		e.slowStreak++
		if e.slowStreak >= e.engineCfg.SlowFrameConsecutive && !e.throttled {
			e.throttled = true
			e.metrics.RecordThrottled()
		}
	} else {
		e.slowStreak = 0
		if e.throttled {
			e.throttled = false
		}
	}
}

func (e *MayhemRecognizerEngine) enterActive(in MayhemFrameInput, gate MayhemGateResult, ts time.Time, out *MayhemStepOutput) {
	e.phase = MayhemPhaseActive
	e.activeCardCount = gate.CardCount
	if gate.Rarity != MayhemRarityUnknown {
		e.activeRarity = gate.Rarity
	} else if e.activeRarity == "" {
		e.activeRarity = MayhemRarityUnknown
	}
	e.activeGameRect = in.GameRect
	e.absentStreak = 0
	e.clearPendingRoundCheck()
	e.multiSlotSurgeStreak = 0

	// 预先采样本帧各槽图标、标题缩略图、稳态标记与标题指纹，用于判定收起恢复 vs 真正下一轮。
	var curIcons [4][mayhemIconVecLen]uint8
	var curIconOK [4]bool
	var curTitles [4][128]uint8
	var curTitleOK [4]bool
	var curFPs [4]MayhemTitleFingerprint
	var curStable [4]bool
	var curTooltipBlk [4]bool

	for i := 0; i < gate.CardCount; i++ {
		tr := &e.slots[i]
		iconThumb, iconOK := ExtractMayhemIconVector(in.View, gate.Layout.Slots[i].IconRect)
		titleThumb, titleOK := extractMayhemTitleThumb16x8(in.View, gate.Layout.Slots[i].TitleRect)
		tooltipBlk := i < len(gate.TooltipBlocked) && gate.TooltipBlocked[i]

		iconMAD := 0.0
		if tr.hasPrevIcon && iconOK {
			iconMAD = thumbMAD256(&tr.prevIconThumb, &iconThumb)
		}
		titleMAD := 0.0
		if tr.hasPrevTitle && titleOK {
			titleMAD = thumbMAD128(&tr.prevTitleThumb, &titleThumb)
		}
		slotPassed := i < len(gate.SlotMetrics) && gate.SlotMetrics[i].Passed
		stable := slotPassed && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tooltipBlk || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)

		curIcons[i] = iconThumb
		curIconOK[i] = iconOK
		curTitles[i] = titleThumb
		curTitleOK[i] = titleOK
		curTooltipBlk[i] = tooltipBlk
		curStable[i] = stable
		if !tooltipBlk {
			curFPs[i] = ComputeMayhemTitleFingerprint(in.View, gate.Layout.Slots[i].TitleRect)
		}
	}

	var resumedFrom mayhemSuspendedRound
	var slotMatched [4]bool
	var slotDefinitelyChanged [4]bool
	resuming := false

	if e.suspended.valid {
		decision, matched, defChanged := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable)
		switch decision {
		case mayhemSuspendResume:
			resuming = true
			resumedFrom = e.suspended
			slotMatched = matched
			slotDefinitelyChanged = defChanged
			e.currentRound = e.suspended.round
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendAdvance:
			e.completedRounds++
			e.currentRound = e.completedRounds + 1
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendUncertain:
			// 画面未稳定或落入模糊灰区时宁可不自增，保留 suspended 在有限窗口内复核。
			e.currentRound = e.suspended.round
			e.pendingRoundCheck = true
			e.pendingRoundFrames = 0
			e.pendingRoundStartedAt = ts
			allStableAtEnter := gate.CardCount > 0
			for i := 0; i < gate.CardCount; i++ {
				if !curStable[i] {
					allStableAtEnter = false
					break
				}
			}
			if allStableAtEnter {
				e.pendingStableGrayStartedAt = ts
			}
		default:
			e.currentRound = e.completedRounds + 1
		}
	} else {
		e.currentRound = e.completedRounds + 1
	}

	anyReady := false
	frameBinarizedCalls := 0
	var learnedCacheEntries []MayhemTitleCacheEntry
	for i := 0; i < gate.CardCount; i++ {
		tr := &e.slots[i]
		tr.steadySnapStreak = 0
		tr.unknownRetries = 0
		tr.unknownMicroBurstUsed = false
		tr.lastRetryAt = time.Time{}
		tr.binarizedTried = false
		tr.binarizedTriedFP = MayhemTitleFingerprint{}
		tr.lastOCRBinarized = false
		tr.hasSettledSnap = false
		tr.settledHasIcon = false
		tr.settledHasTitle = false
		tr.settledTitleFP = MayhemTitleFingerprint{}
		tr.state = MayhemRecognizerSlotState{
			Slot:   i,
			Status: MayhemSlotStatusLoading,
			Method: MayhemMethodNone,
		}
		tooltipBlk := curTooltipBlk[i]

		// 同一轮展开恢复：已 ready 且像素重合、或在 2/3 恢复时落入灰区但无明确变化的槽位，
		// 直接沿用原识别结果与指纹，跳过重新识别与额外 OCR，防止灰区误识。
		restoreReady := resuming &&
			resumedFrom.slots[i].state.Status == MayhemSlotStatusReady &&
			resumedFrom.slots[i].state.AugmentID >= mayhemMinAugmentID &&
			(slotMatched[i] || !slotDefinitelyChanged[i])
		if restoreReady {
			restored := resumedFrom.slots[i].state
			restored.Slot = i
			restored.ElapsedMs = 0
			restored.TooltipBlocked = tooltipBlk
			tr.state = restored
			if slotMatched[i] && curFPs[i].Valid {
				tr.lastTitleFP = curFPs[i]
			} else if resumedFrom.slots[i].lastTitleFP.Valid {
				tr.lastTitleFP = resumedFrom.slots[i].lastTitleFP
			} else if curFPs[i].Valid {
				tr.lastTitleFP = curFPs[i]
			}
			// 灰区未明确变化槽优先沿用挂起时的清晰基准快照，避免灰区暗图污染 settled*。
			snapIcon, snapIconOK := curIcons[i], curIconOK[i]
			if (!slotMatched[i] || !snapIconOK) && resumedFrom.slots[i].hasPrevIcon {
				snapIcon, snapIconOK = resumedFrom.slots[i].prevIconThumb, true
			}
			snapTitle, snapTitleOK := curTitles[i], curTitleOK[i]
			if (!slotMatched[i] || !snapTitleOK) && resumedFrom.slots[i].hasPrevTitle {
				snapTitle, snapTitleOK = resumedFrom.slots[i].prevTitleThumb, true
			}
			tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
			anyReady = true
		} else if e.pendingRoundCheck && e.suspended.valid && i < len(e.suspended.slots) && e.suspended.slots[i].state.Status == MayhemSlotStatusReady {
			// uncertain 首帧把原挂起 ready 槽保留成 loading，防止灰区瞬时误识覆写旧结果并等待 pendingRoundCheck 落定。
			tr.state.TooltipBlocked = tooltipBlk
			tr.stableStreak = 0
		} else if curStable[i] {
			ocrStrategy := mayhemOCRStrategyRawOnly
			if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
				ocrStrategy = mayhemOCRStrategyRawThenBinarized
			}
			learned, binCalled := e.recognizeAndUpdateSlotWithStrategy(i, in.View, gate.Layout.Slots[i], tooltipBlk, ts, ocrStrategy)
			if binCalled {
				frameBinarizedCalls++
			}
			if learned != nil {
				learnedCacheEntries = append(learnedCacheEntries, *learned)
			}
			if tr.state.Status == MayhemSlotStatusReady {
				anyReady = true
			}
			tr.captureSettledSnapshot(curIcons[i], curIconOK[i], curTitles[i], curTitleOK[i])
		} else {
			tr.state.TooltipBlocked = tooltipBlk
			tr.stableStreak = 0
		}
		if curIconOK[i] {
			tr.prevIconThumb = curIcons[i]
			tr.hasPrevIcon = true
		}
		if curTitleOK[i] {
			tr.prevTitleThumb = curTitles[i]
			tr.hasPrevTitle = true
		}
		tr.prevTooltipBlk = tooltipBlk
	}

	e.lastFrameAt = ts
	e.appendLearnedTitleCache(learnedCacheEntries, out)

	if e.pendingRoundCheck {
		// uncertain 复核期间不向 Hub 推送旧轮 loading，避免新一轮淡入期间闪现上一轮旧卡。
		e.appearEmitted = false
		return
	}

	readyMs := int64(0)
	if anyReady && !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
		readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
	}
	ev := e.buildStateEvent(true, MayhemTriggerAppear, 0, readyMs)
	e.appearEmitted = true
	out.StateEvents = append(out.StateEvents, ev)
	if e.allSlotsSettled() {
		out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerAppear, 0, readyMs))
		e.roundObserved = true
	}
}

func (e *MayhemRecognizerEngine) stepActive(in MayhemFrameInput, gate MayhemGateResult, ts time.Time, startWall time.Time, out *MayhemStepOutput) {
	if !gate.Present {
		e.absentStreak++
		disappearThreshold := mayhemMaxInt(1, e.engineCfg.DisappearConfirmFrames)
		if e.absentStreak >= disappearThreshold {
			if e.appearEmitted {
				if !e.roundObserved {
					out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
				}
				// 卡片消失但尚未确认已选择时仅挂起当前轮，严禁在此递增 completedRounds。
				e.suspendActiveRound()
				out.StateEvents = append(out.StateEvents, e.emitDisappearState())
			} else {
				e.suspendActiveRound()
			}
			e.resetRoundOnly()
		}
		return
	}
	e.absentStreak = 0
	e.activeGameRect = in.GameRect
	if gate.Rarity != MayhemRarityUnknown && e.activeRarity == MayhemRarityUnknown {
		e.activeRarity = gate.Rarity
	}

	// 若活跃期间槽数发生变化（如 3 卡与 4 卡之间直接切换），若此前已向下游推过 appear，
	// 须先挂起旧轮并补发 emitDisappearState()，再清空旧布局槽位追踪快照并以新卡组重入。
	if gate.CardCount != e.activeCardCount {
		if e.appearEmitted {
			if !e.roundObserved {
				out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
			}
			e.suspendActiveRound()
			out.StateEvents = append(out.StateEvents, e.emitDisappearState())
		}
		e.resetRoundOnly()
		e.appearFirstAt = ts
		e.enterActive(in, gate, ts, out)
		return
	}

	var clearedAny bool
	var clearMs int64
	var rerollReadyAny bool
	var rerollReadyMs int64
	var updatedAny bool
	var resolvedReady bool
	var learnedCacheEntries []MayhemTitleCacheEntry
	var curIcons [4][mayhemIconVecLen]uint8
	var curIconOK [4]bool
	var curTitles [4][128]uint8
	var curTitleOK [4]bool
	var curFPs [4]MayhemTitleFingerprint
	var curStable [4]bool
	var slotPassed [4]bool
	var tooltipBlk [4]bool
	var iconMADs [4]float64
	var titleMADs [4]float64
	var slotWillReroll [4]bool
	var slotDarkening [4]bool
	changedStableSlots := 0
	darkeningSlots := 0
	wasPendingThisFrame := e.pendingRoundCheck

	// 预扫描各槽缩略图、帧差、整体变暗与稳态标记，以便识别多槽同步淡出过渡帧并在识别前完成挂起轮次复核。
	for i := 0; i < e.activeCardCount; i++ {
		tr := &e.slots[i]
		slotLayout := gate.Layout.Slots[i]
		slotPassed[i] = i < len(gate.SlotMetrics) && gate.SlotMetrics[i].Passed
		tooltipBlk[i] = i < len(gate.TooltipBlocked) && gate.TooltipBlocked[i]

		iconThumb, iconOK := ExtractMayhemIconVector(in.View, slotLayout.IconRect)
		titleThumb, titleOK := extractMayhemTitleThumb16x8(in.View, slotLayout.TitleRect)

		iconMAD := 0.0
		if tr.hasPrevIcon && iconOK {
			iconMAD = thumbMAD256(&tr.prevIconThumb, &iconThumb)
		}
		titleMAD := 0.0
		if tr.hasPrevTitle && titleOK {
			titleMAD = thumbMAD128(&tr.prevTitleThumb, &titleThumb)
		}
		curIcons[i] = iconThumb
		curIconOK[i] = iconOK
		curTitles[i] = titleThumb
		curTitleOK[i] = titleOK
		iconMADs[i] = iconMAD
		titleMADs[i] = titleMAD
		curStable[i] = slotPassed[i] && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tooltipBlk[i] || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)
		if tr.hasSettledSnap && tr.settledHasIcon && iconOK {
			lumaDrop := thumbMeanLuma256(&tr.settledIconThumb) - thumbMeanLuma256(&iconThumb)
			if lumaDrop >= mayhemSettledDarkenGuardLuma {
				slotDarkening[i] = true
			}
			if lumaDrop >= mayhemPanelDarkenSlotLuma {
				darkeningSlots++
			}
		}
		if e.pendingRoundCheck && !tooltipBlk[i] {
			curFPs[i] = ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
		}

		if !tr.rerolling && tr.state.Status != MayhemSlotStatusLoading {
			iconChanged := iconOK && tr.hasPrevIcon && iconMAD >= e.engineCfg.RerollIconMAD
			// 补充参照 settled* 累计帧差检测慢渐变单槽重随（排除变暗淡出与静止帧防误触）。
			if !iconChanged && iconOK && tr.hasSettledSnap && tr.settledHasIcon && !curStable[i] && !slotDarkening[i] {
				if thumbMAD256(&tr.settledIconThumb, &iconThumb) >= e.engineCfg.RerollIconMAD {
					iconChanged = true
				}
			}
			titleChanged := false
			if !tooltipBlk[i] && !tr.prevTooltipBlk && titleOK && tr.hasPrevTitle && titleMAD >= e.engineCfg.RerollTitleMAD {
				curFP := curFPs[i]
				if !e.pendingRoundCheck {
					curFP = ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
				}
				if !curFP.Valid {
					// 标题亮字被刷新烟雾吞没或清空
					titleChanged = true
				} else if tr.lastTitleFP.Valid && MayhemTitleFingerprintDistance(tr.lastTitleFP, curFP) >= e.engineCfg.RerollTitleHamming {
					titleChanged = true
				}
			}
			if iconChanged || titleChanged {
				slotWillReroll[i] = true
				changedStableSlots++
			}
		}
	}
	panelDarkening := darkeningSlots >= 2

	// 单帧内 >= 2 个已稳定槽同时爆发高帧差多为原生收起/淡出过渡帧（真实重随一次只改 1 张卡）；
	// 仅在活跃轮已落定（!e.pendingRoundCheck）时启用多槽突变拦截，防止收起淡出帧误发 reroll 或污染快照；
	// pendingRoundCheck 期间原挂起快照保存在 e.suspended 中，多槽同时切入清晰图多为过渡结束进入新一轮，不得吞掉或拖延。
	multiSlotSurge := false
	if !e.pendingRoundCheck && changedStableSlots >= 2 {
		e.multiSlotSurgeStreak++
		if e.multiSlotSurgeStreak < mayhemMultiSlotSurgeConfirmFrames {
			multiSlotSurge = true
		}
	} else {
		e.multiSlotSurgeStreak = 0
	}

	// 单槽真重随判定：精确要求仅 1 槽触发重随且其余所有槽均已落稳非 loading/非 rerolling，
	// 避免把过渡期 1 槽停稳或全槽切入清晰新一轮误当单槽重随而取消 pendingRoundCheck 吞掉第 2 轮。
	isSingleSlotTrueReroll := false
	if !multiSlotSurge && changedStableSlots == 1 {
		otherSlotsSteady := true
		for i := 0; i < e.activeCardCount; i++ {
			if slotWillReroll[i] {
				continue
			}
			if e.slots[i].rerolling || e.slots[i].state.Status == MayhemSlotStatusLoading || !curStable[i] {
				otherSlotsSteady = false
				break
			}
		}
		isSingleSlotTrueReroll = otherSlotsSteady
	}

	// 若入场首帧未稳定或落入灰区导致轮次待复核：
	// - 先执行 classifySuspendedResume：明确命中 resume/advance 立即落定；
	// - 延迟 resume 时恢复所有匹配以及灰区无明确变化的原 ready 槽（防止灰区误识）；
	// - 仍 uncertain 时：
	//   * 若发生单槽真重随，先对未重随且原挂起为合法 ready（未明确变化）的槽恢复 ready，再取消复核落定当前轮；
	//   * 若全槽已停稳仅处于灰区，缩窄等待至 4-6 帧且 <=400ms 快速收敛；
	//   * 1s（1000ms）等待窗口仅留给仍含 loading 动画帧的淡入过程。
	var restoredInPending [4]bool
	if e.pendingRoundCheck {
		if !e.suspended.valid {
			e.clearPendingRoundCheck()
		} else {
			decision, slotMatched, slotDefinitelyChanged := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable)
			switch decision {
			case mayhemSuspendResume:
				for i := 0; i < e.activeCardCount && i < len(e.suspended.slots); i++ {
					tr := &e.slots[i]
					prev := &e.suspended.slots[i]
					restoreReady := prev.state.Status == MayhemSlotStatusReady &&
						prev.state.AugmentID >= mayhemMinAugmentID &&
						(slotMatched[i] || !slotDefinitelyChanged[i])
					if restoreReady {
						restored := prev.state
						restored.Slot = i
						restored.ElapsedMs = 0
						restored.TooltipBlocked = tooltipBlk[i]
						tr.state = restored
						tr.rerolling = false
						tr.stableStreak = 0
						tr.steadySnapStreak = 0
						tr.unknownRetries = 0
						tr.unknownMicroBurstUsed = false
						tr.lastRetryAt = time.Time{}
						tr.binarizedTried = false
						tr.binarizedTriedFP = MayhemTitleFingerprint{}
						tr.lastOCRBinarized = false
						if slotMatched[i] && curFPs[i].Valid {
							tr.lastTitleFP = curFPs[i]
						} else if prev.lastTitleFP.Valid {
							tr.lastTitleFP = prev.lastTitleFP
						} else if curFPs[i].Valid {
							tr.lastTitleFP = curFPs[i]
						}
						snapIcon, snapIconOK := curIcons[i], curIconOK[i]
						if (!slotMatched[i] || !snapIconOK) && prev.hasPrevIcon {
							snapIcon, snapIconOK = prev.prevIconThumb, true
						}
						snapTitle, snapTitleOK := curTitles[i], curTitleOK[i]
						if (!slotMatched[i] || !snapTitleOK) && prev.hasPrevTitle {
							snapTitle, snapTitleOK = prev.prevTitleThumb, true
						}
						tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
						restoredInPending[i] = true
						updatedAny = true
					} else if !slotMatched[i] && tr.state.Status != MayhemSlotStatusLoading {
						// 2/3 匹配中明确变化或原非 ready 的槽重设为 loading 以重新识别清晰卡面。
						tr.state = MayhemRecognizerSlotState{
							Slot:           i,
							Status:         MayhemSlotStatusLoading,
							Method:         MayhemMethodNone,
							TooltipBlocked: tooltipBlk[i],
						}
						tr.rerolling = false
						tr.stableStreak = 0
						tr.steadySnapStreak = 0
						tr.unknownRetries = 0
						tr.unknownMicroBurstUsed = false
						tr.lastRetryAt = time.Time{}
						tr.binarizedTried = false
						tr.binarizedTriedFP = MayhemTitleFingerprint{}
						tr.lastOCRBinarized = false
						tr.hasSettledSnap = false
						if curStable[i] {
							tr.stableStreak = mayhemMaxInt(0, e.engineCfg.RerollStableFrames-1)
							tr.stabilizedAt = ts
						}
					}
				}
				e.suspended = mayhemSuspendedRound{}
				e.clearPendingRoundCheck()
				updatedAny = true
			case mayhemSuspendAdvance:
				e.completedRounds++
				e.currentRound = e.completedRounds + 1
				e.suspended = mayhemSuspendedRound{}
				e.clearPendingRoundCheck()
				updatedAny = true
				for i := 0; i < e.activeCardCount; i++ {
					tr := &e.slots[i]
					tr.state = MayhemRecognizerSlotState{
						Slot:           i,
						Status:         MayhemSlotStatusLoading,
						Method:         MayhemMethodNone,
						TooltipBlocked: tooltipBlk[i],
					}
					tr.rerolling = false
					tr.steadySnapStreak = 0
					tr.unknownRetries = 0
					tr.unknownMicroBurstUsed = false
					tr.lastRetryAt = time.Time{}
					tr.binarizedTried = false
					tr.binarizedTriedFP = MayhemTitleFingerprint{}
					tr.lastOCRBinarized = false
					tr.hasSettledSnap = false
					tr.settledHasIcon = false
					tr.settledHasTitle = false
					tr.settledTitleFP = MayhemTitleFingerprint{}
					if curStable[i] {
						tr.stableStreak = mayhemMaxInt(0, e.engineCfg.RerollStableFrames-1)
						tr.stabilizedAt = ts
					} else {
						tr.stableStreak = 0
						tr.stabilizedAt = time.Time{}
					}
				}
			default:
				if isSingleSlotTrueReroll {
					// 单槽真重随确定留在当前轮：未重随且原挂起为合法 ready（未明确变化）的槽立即恢复原 ready，
					// 防止 Reroll 帧把没有重随的已 ready 槽退化成 unknown。
					for i := 0; i < e.activeCardCount && i < len(e.suspended.slots); i++ {
						if slotWillReroll[i] {
							continue
						}
						tr := &e.slots[i]
						prev := &e.suspended.slots[i]
						// 与延迟 resume（L1104）保持一致：只要未重随且未明确变化，无条件恢复原挂起合法 ready，
						// 同时修复灰区首帧退化为 unknown 或误识为错误 ready ID 的情况。
						if prev.state.Status == MayhemSlotStatusReady && prev.state.AugmentID >= mayhemMinAugmentID &&
							!slotDefinitelyChanged[i] {
							restored := prev.state
							restored.Slot = i
							restored.ElapsedMs = 0
							restored.TooltipBlocked = tooltipBlk[i]
							tr.state = restored
							tr.rerolling = false
							tr.stableStreak = 0
							tr.steadySnapStreak = 0
							tr.unknownRetries = 0
							tr.unknownMicroBurstUsed = false
							tr.lastRetryAt = time.Time{}
							tr.binarizedTried = false
							tr.binarizedTriedFP = MayhemTitleFingerprint{}
							tr.lastOCRBinarized = false
							if prev.lastTitleFP.Valid {
								tr.lastTitleFP = prev.lastTitleFP
							} else if curFPs[i].Valid {
								tr.lastTitleFP = curFPs[i]
							}
							snapIcon, snapIconOK := curIcons[i], curIconOK[i]
							if prev.hasPrevIcon {
								snapIcon, snapIconOK = prev.prevIconThumb, true
							}
							snapTitle, snapTitleOK := curTitles[i], curTitleOK[i]
							if prev.hasPrevTitle {
								snapTitle, snapTitleOK = prev.prevTitleThumb, true
							}
							tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
							restoredInPending[i] = true
						}
					}
					e.suspended = mayhemSuspendedRound{}
					e.clearPendingRoundCheck()
				} else {
					// 区分「仍有 loading 淡入动画帧」与「全槽已停稳但处于灰区」：
					// 全槽停稳灰区缩到 4-6 帧且 <=400ms 快速收敛，1000ms 等待只给 loading 动画帧。
					isLoadingAnimFrame := false
					allCurStable := e.activeCardCount > 0
					for i := 0; i < e.activeCardCount; i++ {
						if e.slots[i].state.Status == MayhemSlotStatusLoading && !curStable[i] {
							isLoadingAnimFrame = true
						}
						if !curStable[i] || e.slots[i].rerolling {
							allCurStable = false
						}
					}
					elapsed := time.Duration(0)
					if !e.pendingRoundStartedAt.IsZero() && ts.After(e.pendingRoundStartedAt) {
						elapsed = ts.Sub(e.pendingRoundStartedAt)
					}
					timedOut := false
					if isLoadingAnimFrame {
						e.pendingStableGrayFrames = 0
						e.pendingStableGrayStartedAt = time.Time{}
						timedOut = elapsed >= mayhemPendingRoundCheckMaxWindow
					} else {
						e.pendingRoundFrames++
						if allCurStable {
							if e.pendingStableGrayStartedAt.IsZero() {
								e.pendingStableGrayStartedAt = ts
							}
							e.pendingStableGrayFrames++
							grayElapsed := time.Duration(0)
							if ts.After(e.pendingStableGrayStartedAt) {
								grayElapsed = ts.Sub(e.pendingStableGrayStartedAt)
							}
							if e.pendingStableGrayFrames >= mayhemPendingRoundCheckStableGrayMaxFrames ||
								(e.pendingStableGrayFrames >= 2 && grayElapsed >= mayhemPendingRoundCheckStableGrayMaxWindow) {
								timedOut = true
							}
						} else {
							e.pendingStableGrayFrames = 0
							e.pendingStableGrayStartedAt = time.Time{}
							if (e.pendingRoundFrames >= mayhemPendingRoundCheckStableGrayMaxFrames+1 && elapsed >= mayhemPendingRoundCheckStableGrayMaxWindow) ||
								elapsed >= mayhemPendingRoundCheckMaxWindow {
								timedOut = true
							}
						}
					}
					if timedOut {
						e.suspended = mayhemSuspendedRound{}
						e.clearPendingRoundCheck()
						updatedAny = true
					}
				}
			}
		}
	}

	frameBinarizedCalls := 0
	for i := 0; i < e.activeCardCount; i++ {
		tr := &e.slots[i]
		slotLayout := gate.Layout.Slots[i]
		iconThumb := curIcons[i]
		iconOK := curIconOK[i]
		titleThumb := curTitles[i]
		titleOK := curTitleOK[i]
		iconMAD := iconMADs[i]
		titleMAD := titleMADs[i]
		passed := slotPassed[i]
		tBlk := tooltipBlk[i]

		if restoredInPending[i] {
			if iconOK {
				tr.prevIconThumb = iconThumb
				tr.hasPrevIcon = true
			}
			if titleOK {
				tr.prevTitleThumb = titleThumb
				tr.hasPrevTitle = true
			}
			tr.prevTooltipBlk = tBlk
			continue
		}

		// 除 multiSlotSurge 拦截帧外，其余帧均正常更新 prevIconThumb/prevTitleThumb，
		// 彻底分离相邻帧运动检测与挂起快照防污染（挂起快照防污染只靠 settled*），避免 (5.5, 18.0) 持久变化导致 curStable 死锁。
		updatePrevThumbs := !multiSlotSurge

		// 1. 已稳定槽位：检测单槽刷新（浓烟爆发或标题突变），同一帧立刻清旧（≤0.1s 硬指标）。
		if !tr.rerolling && tr.state.Status != MayhemSlotStatusLoading {
			if !multiSlotSurge && slotWillReroll[i] {
				tr.rerolling = true
				tr.rerollStartedAt = ts
				tr.stabilizedAt = time.Time{}
				tr.stableStreak = 0
				tr.steadySnapStreak = 0
				tr.unknownRetries = 0
				tr.unknownMicroBurstUsed = false
				tr.lastRetryAt = time.Time{}
				tr.binarizedTried = false
				tr.binarizedTriedFP = MayhemTitleFingerprint{}
				tr.lastOCRBinarized = false
				tr.lastTitleFP = MayhemTitleFingerprint{}
				tr.state = MayhemRecognizerSlotState{
					Slot:           i,
					Status:         MayhemSlotStatusLoading,
					AugmentID:      0,
					Method:         MayhemMethodNone,
					Confidence:     0,
					ElapsedMs:      0,
					TooltipBlocked: tBlk,
				}
				clearedAny = true
				// 实测从上一帧旧卡有效观测到本帧清旧完成的真实耗时（帧采样间隔 + 本帧处理耗时）。
				frameElapsed := e.now().Sub(startWall)
				if frameElapsed < 0 {
					frameElapsed = 0
				}
				var clearDur time.Duration
				if !e.lastFrameAt.IsZero() && ts.After(e.lastFrameAt) {
					clearDur = ts.Sub(e.lastFrameAt) + frameElapsed
				} else {
					clearDur = frameElapsed
				}
				measuredClearMs := clearDur.Milliseconds()
				if measuredClearMs == 0 && clearDur > 0 {
					measuredClearMs = 1
				}
				if measuredClearMs > clearMs {
					clearMs = measuredClearMs
				}
			} else if !multiSlotSurge && tr.state.Status == MayhemSlotStatusUnknown && tr.state.TooltipBlocked && !tBlk && passed && iconMAD <= e.engineCfg.StableIconMAD && (tr.prevTooltipBlk || titleMAD <= e.engineCfg.StableTitleMAD) {
				// 中央 Tooltip 移开当帧即自动补识此前被遮挡的碰撞槽（移开首帧放宽 titleMAD 避免多延迟 1 帧）。
				tr.unknownRetries = 0
				tr.unknownMicroBurstUsed = false
				tr.lastRetryAt = time.Time{}
				tr.binarizedTried = false
				tr.binarizedTriedFP = MayhemTitleFingerprint{}
				tr.lastOCRBinarized = false
				ocrStrategy := mayhemOCRStrategyRawOnly
				if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
					ocrStrategy = mayhemOCRStrategyRawThenBinarized
				}
				learned, binCalled := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, false, ts, ocrStrategy)
				if binCalled {
					frameBinarizedCalls++
				}
				if learned != nil {
					learnedCacheEntries = append(learnedCacheEntries, *learned)
				}
				if tr.state.Status == MayhemSlotStatusReady {
					resolvedReady = true
				}
				tr.steadySnapStreak = 0
				tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
				updatedAny = true
			} else if !multiSlotSurge && !wasPendingThisFrame && !e.pendingRoundCheck && tr.state.Status == MayhemSlotStatusUnknown && !tr.state.TooltipBlocked && !tBlk && curStable[i] {
				// 非 Tooltip 遮挡的 unknown 槽：按 250ms 间隔自动重试，单槽总重试次数硬性封顶 UnknownMaxRetries（默认 5 次）；
				// pendingRoundCheck 复核期间不触发自动重试、不消耗 unknownRetries 预算；
				// 画面微变最多提前跳过 1 次 250ms 冷却但共用同一上限，静止重试按奇偶交替 BinarizedOnly / RawOnly（单槽严格仅 1 次 OCR）。
				maxRetries := e.engineCfg.UnknownMaxRetries
				retryInterval := e.engineCfg.UnknownRetryInterval
				if retryInterval <= 0 {
					retryInterval = 250 * time.Millisecond
				}
				intervalElapsed := tr.lastRetryAt.IsZero() || ts.Sub(tr.lastRetryAt) >= retryInterval
				microChanged := iconMAD > 1.5 || (titleOK && titleMAD > 1.5)
				allowMicroBurst := microChanged && !tr.unknownMicroBurstUsed && tr.unknownRetries > 0
				if maxRetries > 0 && tr.unknownRetries < maxRetries && (intervalElapsed || allowMicroBurst) {
					if !intervalElapsed && allowMicroBurst {
						tr.unknownMicroBurstUsed = true
					}
					tr.unknownRetries++
					retryStrategy := mayhemOCRStrategyRawOnly
					curRetryFP := curFPs[i]
					if !curRetryFP.Valid {
						curRetryFP = ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
					}
					fpChanged := !tr.binarizedTried || !tr.binarizedTriedFP.Valid ||
						(curRetryFP.Valid && MayhemTitleFingerprintDistance(curRetryFP, tr.binarizedTriedFP) > 8)
					if _, hasBin := e.ocr.(MayhemBinarizedTitleOCR); hasBin {
						// 尚未无报错完成二值化或标题指纹明显变化时优先补试 BinarizedOnly；
						// 静止帧已无报错跑过二值化时按奇偶交替使用 RawOnly / BinarizedOnly，避免永久放弃二值化。
						if fpChanged || !tr.lastOCRBinarized {
							retryStrategy = mayhemOCRStrategyBinarizedOnly
						} else {
							retryStrategy = mayhemOCRStrategyRawOnly
						}
					}
					learned, binCalled := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, false, ts, retryStrategy)
					if binCalled {
						frameBinarizedCalls++
					}
					if learned != nil {
						learnedCacheEntries = append(learnedCacheEntries, *learned)
					}
					if tr.state.Status == MayhemSlotStatusReady {
						resolvedReady = true
						updatedAny = true
						tr.steadySnapStreak = 0
						tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
					}
				}
				if tr.state.Status != MayhemSlotStatusReady {
					tr.steadySnapStreak++
					if tr.steadySnapStreak >= mayhemSettledSnapStableFrames && !slotDarkening[i] && !panelDarkening {
						tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
					}
				}
			} else if !multiSlotSurge && curStable[i] {
				// 更新 settled* 基准快照前要求连续多帧稳定，且禁止在单槽或整体变暗（淡出）时覆盖原清晰快照。
				tr.steadySnapStreak++
				if tr.steadySnapStreak >= mayhemSettledSnapStableFrames && !slotDarkening[i] && !panelDarkening {
					tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
				}
			} else {
				tr.steadySnapStreak = 0
			}
		} else {
			// 2. 正在刷新/加载中的槽位：判定动画停稳，连续稳态后只重识该槽（≤0.25s 出新）。
			isSteady := passed && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tBlk || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)
			if isSteady {
				if tr.stableStreak == 0 {
					tr.stabilizedAt = ts
				}
				tr.stableStreak++
				if tr.stableStreak >= e.engineCfg.RerollStableFrames {
					ocrStrategy := mayhemOCRStrategyRawOnly
					if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
						ocrStrategy = mayhemOCRStrategyRawThenBinarized
					}
					learned, binCalled := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, tBlk, ts, ocrStrategy)
					if binCalled {
						frameBinarizedCalls++
					}
					if learned != nil {
						learnedCacheEntries = append(learnedCacheEntries, *learned)
					}
					wasReroll := tr.rerolling
					tr.rerolling = false
					tr.steadySnapStreak = 0
					tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
					if wasReroll {
						rerollReadyAny = true
						if !tr.stabilizedAt.IsZero() && !ts.Before(tr.stabilizedAt) {
							d := ts.Sub(tr.stabilizedAt).Milliseconds() + tr.state.ElapsedMs
							if d > rerollReadyMs {
								rerollReadyMs = d
							}
						}
					} else {
						updatedAny = true
					}
				}
			} else {
				tr.stableStreak = 0
				tr.stabilizedAt = time.Time{}
			}
		}

		if updatePrevThumbs {
			if iconOK {
				tr.prevIconThumb = iconThumb
				tr.hasPrevIcon = true
			}
			if titleOK {
				tr.prevTitleThumb = titleThumb
				tr.hasPrevTitle = true
			}
			tr.prevTooltipBlk = tBlk
		}
	}

	e.lastFrameAt = ts
	e.appendLearnedTitleCache(learnedCacheEntries, out)

	if e.pendingRoundCheck {
		// uncertain 复核尚未落定前不向 Hub 推旧轮的 loading 或灰区中间态，避免闪现上一轮旧卡。
		return
	}

	if !e.appearEmitted {
		// pendingRoundCheck 在本帧刚落定：单槽真重随走 reroll，其余（resume/advance/timeout）补发真正的 appear 首帧。
		e.appearEmitted = true
		if clearedAny {
			out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerReroll, clearMs, rerollReadyMs))
			if rerollReadyAny {
				out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerReroll, clearMs, rerollReadyMs))
				e.roundObserved = true
			}
			return
		}
		readyMs := int64(0)
		if e.anySlotReady() && !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
			readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
		}
		out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerAppear, 0, readyMs))
		if e.allSlotsSettled() && !e.roundObserved {
			out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerAppear, 0, readyMs))
			e.roundObserved = true
		}
		return
	}

	if clearedAny && rerollReadyAny {
		// 并发场景：同一帧中一槽刚触发刷新清旧、另一槽刚停稳出新，同时携带 clearMs 与 readyMs 且补发观察日志。
		out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerReroll, clearMs, rerollReadyMs))
		out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerReroll, clearMs, rerollReadyMs))
		e.roundObserved = true
	} else if clearedAny {
		out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerReroll, clearMs, 0))
		if resolvedReady && (e.allSlotsSettled() || e.roundObserved) {
			readyMs := int64(0)
			if !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
				readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
			}
			out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerUpdate, clearMs, readyMs))
			e.roundObserved = true
		}
	} else if rerollReadyAny {
		out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerReroll, 0, rerollReadyMs))
		out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerReroll, 0, rerollReadyMs))
		e.roundObserved = true
	} else if updatedAny {
		readyMs := int64(0)
		if !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
			readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
		}
		out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerUpdate, 0, readyMs))
		if resolvedReady {
			// Tooltip 移开补识或非遮挡 unknown 自动重试成功变为 ready：所有槽落稳或本轮此前已上报过时，必须补发 trigger="update" 观察日志。
			if e.allSlotsSettled() || e.roundObserved {
				out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerUpdate, 0, readyMs))
				e.roundObserved = true
			}
		} else if e.allSlotsSettled() && !e.roundObserved {
			out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerAppear, 0, readyMs))
			e.roundObserved = true
		}
	}
}

func (e *MayhemRecognizerEngine) recognizeAndUpdateSlotWithStrategy(
	slotIdx int,
	view MayhemPixelView,
	slotLayout MayhemCardLayout,
	tooltipBlk bool,
	ts time.Time,
	ocrStrategy mayhemOCRStrategy,
) (*MayhemTitleCacheEntry, bool) {
	t0 := e.now()
	rec := e.matcher.recognizeSlotWithOCRStrategy(view, slotLayout, e.activeRarity, tooltipBlk, e.titleCache, e.ocr, ocrStrategy)
	slotDur := e.now().Sub(t0)
	if slotDur < 0 {
		slotDur = 0
	}
	elapsedMs := slotDur.Milliseconds()

	tr := &e.slots[slotIdx]
	tr.state = MayhemRecognizerSlotState{
		Slot:           slotIdx,
		Status:         rec.Status,
		AugmentID:      rec.AugmentID,
		Method:         rec.Method,
		Confidence:     rec.Confidence,
		ElapsedMs:      elapsedMs,
		TooltipBlocked: rec.TooltipBlocked,
	}
	if rec.Status == MayhemSlotStatusReady {
		tr.unknownRetries = 0
		tr.unknownMicroBurstUsed = false
		tr.lastRetryAt = time.Time{}
		tr.binarizedTried = false
		tr.binarizedTriedFP = MayhemTitleFingerprint{}
		tr.lastOCRBinarized = false
	} else if rec.Status == MayhemSlotStatusUnknown && !rec.TooltipBlocked {
		tr.lastRetryAt = ts
		if rec.BinarizedTried {
			// 仅在二值化 OCR 无报错完成时才置 binarizedTried=true；超时或报错时不置位以保留优先二值化重试机会。
			tr.binarizedTried = true
			tr.binarizedTriedFP = rec.TitleFP
			tr.lastOCRBinarized = true
		} else {
			tr.lastOCRBinarized = false
		}
	}
	if rec.TitleFP.Valid {
		tr.lastTitleFP = rec.TitleFP
	}
	e.metrics.RecordHit(rec.Method)
	return rec.LearnedTitleCache, rec.BinarizedCalled
}

func (e *MayhemRecognizerEngine) appendLearnedTitleCache(entries []MayhemTitleCacheEntry, out *MayhemStepOutput) {
	if len(entries) == 0 {
		return
	}
	out.TitleCacheEvents = append(out.TitleCacheEvents, MayhemRecognizerTitleCacheEvent{
		Type:    MayhemMsgTitleCache,
		Replace: false,
		Entries: entries,
	})
}

func (e *MayhemRecognizerEngine) snapshotSlotThumbs(view MayhemPixelView, layout MayhemPanelLayout, tooltipBlocked []bool) {
	for i := 0; i < layout.CardCount && i < len(e.slots); i++ {
		if v, ok := ExtractMayhemIconVector(view, layout.Slots[i].IconRect); ok {
			e.slots[i].prevIconThumb = v
			e.slots[i].hasPrevIcon = true
		}
		if t, ok := extractMayhemTitleThumb16x8(view, layout.Slots[i].TitleRect); ok {
			e.slots[i].prevTitleThumb = t
			e.slots[i].hasPrevTitle = true
		}
		if i < len(tooltipBlocked) {
			e.slots[i].prevTooltipBlk = tooltipBlocked[i]
		}
	}
}

func (e *MayhemRecognizerEngine) anySlotReady() bool {
	for i := 0; i < e.activeCardCount; i++ {
		if e.slots[i].state.Status == MayhemSlotStatusReady {
			return true
		}
	}
	return false
}

func (e *MayhemRecognizerEngine) allSlotsSettled() bool {
	if e.activeCardCount == 0 {
		return false
	}
	for i := 0; i < e.activeCardCount; i++ {
		st := e.slots[i].state
		if st.Status == MayhemSlotStatusLoading {
			return false
		}
		// 仍被中央 Tooltip 遮挡导致 unknown 的槽位不算落稳，待移开补识或面板消失前兜底上报。
		if st.Status == MayhemSlotStatusUnknown && st.TooltipBlocked {
			return false
		}
	}
	return true
}

func (e *MayhemRecognizerEngine) buildStateEvent(visible bool, trigger string, clearMs, readyMs int64) MayhemRecognizerStateEvent {
	e.seq++
	slots := make([]MayhemRecognizerSlotState, e.activeCardCount)
	for i := 0; i < e.activeCardCount; i++ {
		slots[i] = e.slots[i].state
	}
	return MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       e.seq,
		Visible:   visible,
		Trigger:   trigger,
		Round:     e.currentRound,
		Rarity:    e.activeRarity,
		CardCount: e.activeCardCount,
		GameRect:  e.activeGameRect,
		Slots:     slots,
		ClearMs:   clearMs,
		ReadyMs:   readyMs,
	}
}

func (e *MayhemRecognizerEngine) emitDisappearState() MayhemRecognizerStateEvent {
	e.seq++
	return MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       e.seq,
		Visible:   false,
		Trigger:   MayhemTriggerDisappear,
		Round:     e.currentRound,
		Rarity:    e.activeRarity,
		CardCount: 0,
		GameRect:  e.activeGameRect,
		Slots:     []MayhemRecognizerSlotState{},
		ClearMs:   0,
		ReadyMs:   0,
	}
}

// buildRoundDiagEvent 构造完全脱敏的 mayhem_augment_round_observed 诊断事件（不含截屏像素、长文本与账号标识）。
func (e *MayhemRecognizerEngine) buildRoundDiagEvent(trigger string, clearMs, readyMs int64) MayhemRecognizerDiagEvent {
	slots := make([]MayhemRecognizerDiagSlot, e.activeCardCount)
	for i := 0; i < e.activeCardCount; i++ {
		s := e.slots[i].state
		slots[i] = MayhemRecognizerDiagSlot{
			Slot:           s.Slot,
			Method:         s.Method,
			AugmentID:      s.AugmentID,
			Confidence:     s.Confidence,
			ElapsedMs:      s.ElapsedMs,
			TooltipBlocked: s.TooltipBlocked,
		}
	}
	return MayhemRecognizerDiagEvent{
		Type:  MayhemMsgDiag,
		Event: "mayhem_augment_round_observed",
		Payload: map[string]any{
			"game_id_hash": e.gameIDHash,
			"champion_id":  e.championID,
			"round":        e.currentRound,
			"trigger":      trigger,
			"card_count":   e.activeCardCount,
			"rarity":       e.activeRarity,
			"clear_ms":     clearMs,
			"ready_ms":     readyMs,
			"slots":        slots,
		},
	}
}

// extractMayhemTitleThumb16x8 将标题 ROI 压缩为 16x8 灰度缩略图（128B，零堆分配）用于帧差计算。
func extractMayhemTitleThumb16x8(view MayhemPixelView, rect image.Rectangle) ([128]uint8, bool) {
	var out [128]uint8
	r := rect.Intersect(view.Bounds)
	if r.Dx() < 8 || r.Dy() < 4 || view.Empty() {
		return out, false
	}
	const cols, rows = 16, 8
	bw := float64(r.Dx()) / float64(cols)
	bh := float64(r.Dy()) / float64(rows)
	cellStepX := mayhemMaxInt(1, int(bw)/3)
	cellStepY := mayhemMaxInt(1, int(bh)/2)
	for gy := 0; gy < rows; gy++ {
		y0 := r.Min.Y + int(math.Floor(float64(gy)*bh))
		y1 := r.Min.Y + int(math.Ceil(float64(gy+1)*bh))
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > r.Max.Y {
			y1 = r.Max.Y
		}
		for gx := 0; gx < cols; gx++ {
			x0 := r.Min.X + int(math.Floor(float64(gx)*bw))
			x1 := r.Min.X + int(math.Ceil(float64(gx+1)*bw))
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > r.Max.X {
				x1 = r.Max.X
			}
			var sum float64
			var cnt int
			for y := y0; y < y1; y += cellStepY {
				for x := x0; x < x1; x += cellStepX {
					sum += view.pixelLumaInline(x, y)
					cnt++
				}
			}
			if cnt > 0 {
				out[gy*cols+gx] = uint8(mayhemMinInt(255, mayhemMaxInt(0, mayhemRoundInt(sum/float64(cnt)))))
			}
		}
	}
	return out, true
}

func thumbMAD256(a, b *[256]uint8) float64 {
	var sum int
	for i := 0; i < 256; i++ {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / 256.0
}

func thumbMeanLuma256(a *[256]uint8) float64 {
	var sum int
	for i := 0; i < 256; i++ {
		sum += int(a[i])
	}
	return float64(sum) / 256.0
}

func thumbMAD128(a, b *[128]uint8) float64 {
	var sum int
	for i := 0; i < 128; i++ {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / 128.0
}

const mayhemMetricsRingSize = 512

// MayhemMetricsCollector 使用定长环形数组统计窗口内的耗时分位数与命中数，保证长时运行内存零累积且并发安全。
type MayhemMetricsCollector struct {
	mu             sync.Mutex
	capRing        [mayhemMetricsRingSize]float64
	capLen         int
	capPos         int
	recRing        [mayhemMetricsRingSize]float64
	recLen         int
	recPos         int
	hits           MayhemRecognizerHits
	blackFrames    int
	throttledCount int
}

// NewMayhemMetricsCollector 构造零扩容指标聚合器。
func NewMayhemMetricsCollector() *MayhemMetricsCollector {
	return &MayhemMetricsCollector{}
}

func (m *MayhemMetricsCollector) RecordCapture(ms float64) {
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capRing[m.capPos] = ms
	m.capPos = (m.capPos + 1) % mayhemMetricsRingSize
	if m.capLen < mayhemMetricsRingSize {
		m.capLen++
	}
}

func (m *MayhemMetricsCollector) RecordRecognize(ms float64) {
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recRing[m.recPos] = ms
	m.recPos = (m.recPos + 1) % mayhemMetricsRingSize
	if m.recLen < mayhemMetricsRingSize {
		m.recLen++
	}
}

func (m *MayhemMetricsCollector) RecordHit(method string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch method {
	case MayhemMethodIcon:
		m.hits.Icon++
	case MayhemMethodCache:
		m.hits.Cache++
	case MayhemMethodOCR:
		m.hits.OCR++
	default:
		m.hits.Unknown++
	}
}

func (m *MayhemMetricsCollector) RecordBlackFrame() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blackFrames++
}

func (m *MayhemMetricsCollector) RecordThrottled() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.throttledCount++
}

// Flush 计算当前窗口 P50/P95 指标并重置窗口累计器。
func (m *MayhemMetricsCollector) Flush(windowMs int64, cpuPct, workingSetMB float64) MayhemRecognizerMetricsEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	capP50, capP95 := ringPercentiles(&m.capRing, m.capLen)
	recP50, recP95 := ringPercentiles(&m.recRing, m.recLen)
	ev := MayhemRecognizerMetricsEvent{
		Type:           MayhemMsgMetrics,
		WindowMs:       windowMs,
		CaptureP50Ms:   roundMetric2(capP50),
		CaptureP95Ms:   roundMetric2(capP95),
		RecognizeP50Ms: roundMetric2(recP50),
		RecognizeP95Ms: roundMetric2(recP95),
		Hits:           m.hits,
		BlackFrames:    m.blackFrames,
		CPUPct:         roundMetric2(cpuPct),
		WorkingSetMB:   roundMetric2(workingSetMB),
		ThrottledCount: m.throttledCount,
	}
	m.capLen, m.capPos = 0, 0
	m.recLen, m.recPos = 0, 0
	m.hits = MayhemRecognizerHits{}
	m.blackFrames = 0
	m.throttledCount = 0
	return ev
}

func ringPercentiles(ring *[mayhemMetricsRingSize]float64, n int) (p50, p95 float64) {
	if n <= 0 {
		return 0, 0
	}
	var sorted [mayhemMetricsRingSize]float64
	copy(sorted[:n], ring[:n])
	insertionSortFloat64(sorted[:n])
	idx50 := (n - 1) * 50 / 100
	idx95 := int(math.Ceil(0.95*float64(n))) - 1
	if idx95 < 0 {
		idx95 = 0
	}
	if idx95 >= n {
		idx95 = n - 1
	}
	return sorted[idx50], sorted[idx95]
}

func roundMetric2(v float64) float64 {
	return math.Round(v*100) / 100
}
