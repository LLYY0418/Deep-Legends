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

type mayhemSlotTracker struct {
	state              MayhemRecognizerSlotState
	hasPrevIcon        bool
	prevIconThumb      [mayhemIconVecLen]uint8 // 256B
	hasPrevTitle       bool
	prevTitleThumb     [128]uint8 // 16x8 = 128B
	lastTitleFP        MayhemTitleFingerprint
	prevTooltipBlk     bool
	rerolling          bool
	rerollStartedAt    time.Time
	stabilizedAt       time.Time
	stableStreak       int
	unknownRetries     int
	unknownMicroResets int
	lastRetryAt        time.Time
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
	valid       bool
	round       int
	cardCount   int
	rarity      string
	playerLevel int
	gameTimeSec float64
	slots       [4]mayhemSuspendedSlot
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
	phase             MayhemRecognizerPhase
	seq               int64
	completedRounds   int
	currentRound      int
	activeCardCount   int
	activeRarity      string
	activeGameRect    MayhemRecognizerRect
	appearStreak      int
	appearFirstAt     time.Time
	lastFrameAt       time.Time
	absentStreak      int
	roundObserved     bool
	suspended         mayhemSuspendedRound
	pendingRoundCheck bool
	slots             [4]mayhemSlotTracker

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

func (e *MayhemRecognizerEngine) resetRoundOnly() {
	e.phase = MayhemPhaseIdle
	e.activeCardCount = 0
	e.activeRarity = ""
	e.appearStreak = 0
	e.appearFirstAt = time.Time{}
	e.lastFrameAt = time.Time{}
	e.absentStreak = 0
	e.roundObserved = false
	e.pendingRoundCheck = false
	for i := range e.slots {
		e.slots[i] = mayhemSlotTracker{}
	}
}

// suspendActiveRound 将当前活跃轮快照保存到挂起态而不递增 completedRounds；
// 若同一轮闪展开未落稳即再次收起，保留此前已识别槽位状态与有效像素签名，防止被 loading 覆盖。
func (e *MayhemRecognizerEngine) suspendActiveRound() {
	if e.activeCardCount <= 0 || e.currentRound <= 0 {
		return
	}
	sameSuspended := e.suspended.valid && e.suspended.round == e.currentRound && e.suspended.cardCount == e.activeCardCount
	next := mayhemSuspendedRound{
		valid:       true,
		round:       e.currentRound,
		cardCount:   e.activeCardCount,
		rarity:      e.activeRarity,
		playerLevel: e.playerLevel,
		gameTimeSec: e.gameTimeSec,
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
// 判据不确定时宁可不自增，交由后续稳定帧再复核。
func (e *MayhemRecognizerEngine) classifySuspendedResume(
	gate MayhemGateResult,
	curIcons *[4][mayhemIconVecLen]uint8,
	curIconOK *[4]bool,
	curFPs *[4]MayhemTitleFingerprint,
	curStable *[4]bool,
) (decision mayhemSuspendDecision, slotMatched [4]bool) {
	if !e.suspended.valid || e.suspended.round <= 0 {
		return mayhemSuspendNone, slotMatched
	}
	if gate.CardCount != e.suspended.cardCount {
		return mayhemSuspendAdvance, slotMatched
	}
	titleDiffLimit := e.engineCfg.RerollTitleHamming
	if titleDiffLimit <= 34 {
		titleDiffLimit = 42
	}
	iconDiffLimit := e.engineCfg.RerollIconMAD
	if iconDiffLimit <= 10.0 {
		iconDiffLimit = 18.0
	}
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

		if !iconDefinitelyDifferent && !titleDefinitelyDifferent && (iconMatched || titleMatched) {
			slotMatched[i] = true
			matchedCount++
			continue
		}
		comparable := iconMAD >= 0 || titleDist >= 0
		if curStable[i] && comparable {
			mismatchedStableCount++
		}
	}

	minMatch := mayhemMaxInt(1, gate.CardCount-1)
	if matchedCount >= minMatch {
		return mayhemSuspendResume, slotMatched
	}
	if mismatchedStableCount >= 2 {
		return mayhemSuspendAdvance, slotMatched
	}
	if e.suspended.rarity != "" && e.suspended.rarity != MayhemRarityUnknown &&
		gate.Rarity != "" && gate.Rarity != MayhemRarityUnknown &&
		gate.Rarity != e.suspended.rarity && matchedCount == 0 && mismatchedStableCount >= 1 {
		return mayhemSuspendAdvance, slotMatched
	}
	return mayhemSuspendUncertain, slotMatched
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
				if !e.roundObserved {
					out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
				}
				e.suspendActiveRound()
				out.StateEvents = append(out.StateEvents, e.emitDisappearState())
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
	e.pendingRoundCheck = false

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
	resuming := false

	if e.suspended.valid {
		decision, matched := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable)
		switch decision {
		case mayhemSuspendResume:
			resuming = true
			resumedFrom = e.suspended
			slotMatched = matched
			e.currentRound = e.suspended.round
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendAdvance:
			e.completedRounds++
			e.currentRound = e.completedRounds + 1
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendUncertain:
			// 画面未稳定、判据不确定时宁可不自增，保留 suspended 交由后续稳定帧复核。
			e.currentRound = e.suspended.round
			e.pendingRoundCheck = true
		default:
			e.currentRound = e.completedRounds + 1
		}
	} else {
		e.currentRound = e.completedRounds + 1
	}

	anyReady := false
	var learnedCacheEntries []MayhemTitleCacheEntry
	for i := 0; i < gate.CardCount; i++ {
		tr := &e.slots[i]
		tr.unknownRetries = 0
		tr.unknownMicroResets = 0
		tr.lastRetryAt = time.Time{}
		tr.state = MayhemRecognizerSlotState{
			Slot:   i,
			Status: MayhemSlotStatusLoading,
			Method: MayhemMethodNone,
		}
		tooltipBlk := curTooltipBlk[i]

		// 同一轮展开恢复：已 ready 且像素重合的槽位直接复用原识别结果与指纹，跳过重新识别与额外 OCR。
		if resuming && slotMatched[i] && resumedFrom.slots[i].state.Status == MayhemSlotStatusReady {
			restored := resumedFrom.slots[i].state
			restored.Slot = i
			restored.ElapsedMs = 0
			restored.TooltipBlocked = tooltipBlk
			tr.state = restored
			if curFPs[i].Valid {
				tr.lastTitleFP = curFPs[i]
			} else if resumedFrom.slots[i].lastTitleFP.Valid {
				tr.lastTitleFP = resumedFrom.slots[i].lastTitleFP
			}
			anyReady = true
		} else if curStable[i] {
			if learned := e.recognizeAndUpdateSlot(i, in.View, gate.Layout.Slots[i], tooltipBlk, ts); learned != nil {
				learnedCacheEntries = append(learnedCacheEntries, *learned)
			}
			if tr.state.Status == MayhemSlotStatusReady {
				anyReady = true
			}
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

	readyMs := int64(0)
	if anyReady && !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
		readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
	}
	ev := e.buildStateEvent(true, MayhemTriggerAppear, 0, readyMs)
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
			if !e.roundObserved {
				out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
			}
			// 卡片消失但尚未确认已选择时仅挂起当前轮，严禁在此递增 completedRounds。
			e.suspendActiveRound()
			out.StateEvents = append(out.StateEvents, e.emitDisappearState())
			e.resetRoundOnly()
		}
		return
	}
	e.absentStreak = 0
	e.activeGameRect = in.GameRect
	if gate.Rarity != MayhemRarityUnknown && e.activeRarity == MayhemRarityUnknown {
		e.activeRarity = gate.Rarity
	}

	// 若活跃期间槽数发生变化（极罕见），先清空旧布局槽位追踪快照与观测标记，再以当前槽数重入。
	if gate.CardCount != e.activeCardCount {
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
	var curFPs [4]MayhemTitleFingerprint
	var curStable [4]bool

	for i := 0; i < e.activeCardCount; i++ {
		tr := &e.slots[i]
		slotLayout := gate.Layout.Slots[i]
		slotPassed := i < len(gate.SlotMetrics) && gate.SlotMetrics[i].Passed
		tooltipBlk := i < len(gate.TooltipBlocked) && gate.TooltipBlocked[i]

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
		curStable[i] = slotPassed && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tooltipBlk || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)
		if e.pendingRoundCheck && !tooltipBlk {
			curFPs[i] = ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
		}

		// 1. 已稳定槽位：检测单槽刷新（浓烟爆发或标题突变），同一帧立刻清旧（≤0.1s 硬指标）。
		if !tr.rerolling && tr.state.Status != MayhemSlotStatusLoading {
			iconChanged := iconOK && tr.hasPrevIcon && iconMAD >= e.engineCfg.RerollIconMAD
			titleChanged := false
			if !tooltipBlk && !tr.prevTooltipBlk && titleOK && tr.hasPrevTitle && titleMAD >= e.engineCfg.RerollTitleMAD {
				curFP := ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
				if !curFP.Valid {
					// 标题亮字被刷新烟雾吞没或清空
					titleChanged = true
				} else if tr.lastTitleFP.Valid && MayhemTitleFingerprintDistance(tr.lastTitleFP, curFP) >= e.engineCfg.RerollTitleHamming {
					titleChanged = true
				}
			}

			if iconChanged || titleChanged {
				tr.rerolling = true
				tr.rerollStartedAt = ts
				tr.stabilizedAt = time.Time{}
				tr.stableStreak = 0
				tr.unknownRetries = 0
				tr.unknownMicroResets = 0
				tr.lastRetryAt = time.Time{}
				tr.lastTitleFP = MayhemTitleFingerprint{}
				tr.state = MayhemRecognizerSlotState{
					Slot:           i,
					Status:         MayhemSlotStatusLoading,
					AugmentID:      0,
					Method:         MayhemMethodNone,
					Confidence:     0,
					ElapsedMs:      0,
					TooltipBlocked: tooltipBlk,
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
			} else if tr.state.Status == MayhemSlotStatusUnknown && tr.state.TooltipBlocked && !tooltipBlk && slotPassed && iconMAD <= e.engineCfg.StableIconMAD && (tr.prevTooltipBlk || titleMAD <= e.engineCfg.StableTitleMAD) {
				// 中央 Tooltip 移开当帧即自动补识此前被遮挡的碰撞槽（移开首帧放宽 titleMAD 避免多延迟 1 帧）。
				tr.unknownRetries = 0
				tr.unknownMicroResets = 0
				tr.lastRetryAt = time.Time{}
				if learned := e.recognizeAndUpdateSlot(i, in.View, slotLayout, false, ts); learned != nil {
					learnedCacheEntries = append(learnedCacheEntries, *learned)
				}
				if tr.state.Status == MayhemSlotStatusReady {
					resolvedReady = true
				}
				updatedAny = true
			} else if tr.state.Status == MayhemSlotStatusUnknown && !tr.state.TooltipBlocked && !tooltipBlk && curStable[i] {
				// 非 Tooltip 遮挡的 unknown 槽：按 250ms 间隔自动重试（最多 5 次）；若画面微变允许额外重置 1 次计数。
				if tr.unknownRetries > 0 && tr.unknownMicroResets == 0 && (iconMAD > 1.5 || (titleOK && titleMAD > 1.5)) {
					tr.unknownRetries = 0
					tr.unknownMicroResets = 1
				}
				maxRetries := e.engineCfg.UnknownMaxRetries
				retryInterval := e.engineCfg.UnknownRetryInterval
				if retryInterval <= 0 {
					retryInterval = 250 * time.Millisecond
				}
				if maxRetries > 0 && tr.unknownRetries < maxRetries && (tr.lastRetryAt.IsZero() || ts.Sub(tr.lastRetryAt) >= retryInterval) {
					tr.unknownRetries++
					if learned := e.recognizeAndUpdateSlot(i, in.View, slotLayout, false, ts); learned != nil {
						learnedCacheEntries = append(learnedCacheEntries, *learned)
					}
					if tr.state.Status == MayhemSlotStatusReady {
						resolvedReady = true
						updatedAny = true
					}
				}
			}
		} else {
			// 2. 正在刷新/加载中的槽位：判定动画停稳，连续稳态后只重识该槽（≤0.25s 出新）。
			isSteady := slotPassed && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tooltipBlk || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)
			if isSteady {
				if tr.stableStreak == 0 {
					tr.stabilizedAt = ts
				}
				tr.stableStreak++
				if tr.stableStreak >= e.engineCfg.RerollStableFrames {
					if learned := e.recognizeAndUpdateSlot(i, in.View, slotLayout, tooltipBlk, ts); learned != nil {
						learnedCacheEntries = append(learnedCacheEntries, *learned)
					}
					wasReroll := tr.rerolling
					tr.rerolling = false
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

		if iconOK {
			tr.prevIconThumb = iconThumb
			tr.hasPrevIcon = true
		}
		if titleOK {
			tr.prevTitleThumb = titleThumb
			tr.hasPrevTitle = true
		}
		tr.prevTooltipBlk = tooltipBlk
	}

	// 若入场首帧未稳定导致轮次待复核，待后续帧稳定后补做一次判定。
	if e.pendingRoundCheck && e.suspended.valid {
		decision, _ := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable)
		switch decision {
		case mayhemSuspendResume:
			e.suspended = mayhemSuspendedRound{}
			e.pendingRoundCheck = false
		case mayhemSuspendAdvance:
			e.completedRounds++
			e.currentRound = e.completedRounds + 1
			e.suspended = mayhemSuspendedRound{}
			e.pendingRoundCheck = false
			updatedAny = true
		}
	}

	e.lastFrameAt = ts
	e.appendLearnedTitleCache(learnedCacheEntries, out)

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

func (e *MayhemRecognizerEngine) recognizeAndUpdateSlot(slotIdx int, view MayhemPixelView, slotLayout MayhemCardLayout, tooltipBlk bool, ts time.Time) *MayhemTitleCacheEntry {
	t0 := e.now()
	rec := e.matcher.RecognizeSlot(view, slotLayout, e.activeRarity, tooltipBlk, e.titleCache, e.ocr)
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
		tr.unknownMicroResets = 0
		tr.lastRetryAt = time.Time{}
	} else if rec.Status == MayhemSlotStatusUnknown && !rec.TooltipBlocked {
		tr.lastRetryAt = ts
	}
	if rec.TitleFP.Valid {
		tr.lastTitleFP = rec.TitleFP
	}
	e.metrics.RecordHit(rec.Method)
	return rec.LearnedTitleCache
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
