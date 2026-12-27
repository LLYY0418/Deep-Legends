package main

import (
	"fmt"
	"image"
	"math"
	"strings"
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
	AppearConfirmFrames           int              // 连续命中门禁确认面板出现的帧数（默认 2）
	DisappearConfirmFrames        int              // 连续未命中门禁确认面板消失的帧数（默认 2）
	RerollStableFrames            int              // 刷新后动画停稳需连续满足稳态的帧数（默认 2）
	RerollIconMAD                 float64          // 单槽触发刷新清空的图标区帧差门槛
	RerollTitleMAD                float64          // 单槽触发刷新清空的标题区帧差门槛（无 Tooltip 时）
	RerollTitleHamming            int              // 单槽触发刷新清空的标题指纹汉明距离门槛
	StableIconMAD                 float64          // 判定图标已停稳的最大帧差
	StableTitleMAD                float64          // 判定标题已停稳的最大帧差
	IdlePollInterval              time.Duration    // 等待期建议采样间隔（300ms）
	ActivePollInterval            time.Duration    // 选卡期建议采样间隔（80ms）
	SlowFrameBudgetMs             float64          // 单帧识别耗时触发自保护降频的门槛（50ms）
	SlowFrameConsecutive          int              // 连续超预算帧数触发降频
	BlackFramePauseCount          int              // 连续黑屏帧数进入低频保护（启用分级时为一档阈值，如 15 帧）
	BlackFrameMildPauseInterval   time.Duration    // R329 T59：黑屏一档保护采样间隔（如 400ms，0 表示不分级直接 1000ms）
	BlackFrameHeavyPauseCount     int              // R329 T59：黑屏二档保护（1000ms）连续黑屏帧数阈值（如 30 帧）
	MinGameTimeSec                float64          // 2999 辅助门控：避开开局过场动画（1.0s）
	UnknownRetryInterval          time.Duration    // 非遮挡 unknown 槽自动重试间隔（默认 250ms）
	UnknownMaxRetries             int              // 非遮挡 unknown 槽自动重试次数上限（默认 5）
	LoadingMaxDuration            time.Duration    // 单槽处于 loading 状态的最大允许时长（默认 1500ms），超时强制落地
	StrongSignalFastEnter         bool             // 强信号（门禁全中且识别/恢复明确）允许 Idle 首帧直接进入 Active
	SuspendedIdlePollInterval     time.Duration    // 刚收起挂起后的短窗（20s）Idle 顶带快检间隔（0 表示沿用 IdlePollInterval）
	DialogCoverMaxHoldMs          int              // R332 T18：弹窗全盖且无残余边框时的最长保持时间（默认 60000ms）
	AbsenceUncertainMaxHoldMs     int              // R332 T18：缺席/遮挡证据都弱时的最长保持时间（默认 400ms）
	CardsVisibleNoDialogMaxHoldMs int              // R332 T18 返工 2：无弹窗证据的 cardsVisible 且门禁不通过时的兜底最长保持时间（默认 1500ms）
	Now                           func() time.Time // 可选时钟函数（nil 时默认 time.Now），供离线时序测试注入确定性单调时钟
}

// DefaultMayhemEngineConfig 返回符合方案 §2.3/§2.4 与工单 R1 的默认状态机配置。
func DefaultMayhemEngineConfig() MayhemEngineConfig {
	return MayhemEngineConfig{
		AppearConfirmFrames:           2,
		DisappearConfirmFrames:        2,
		RerollStableFrames:            2,
		RerollIconMAD:                 18.0,
		RerollTitleMAD:                18.0,
		RerollTitleHamming:            42,
		StableIconMAD:                 5.5,
		StableTitleMAD:                7.0,
		IdlePollInterval:              300 * time.Millisecond,
		ActivePollInterval:            80 * time.Millisecond,
		SlowFrameBudgetMs:             50.0,
		SlowFrameConsecutive:          3,
		BlackFramePauseCount:          10,
		MinGameTimeSec:                1.0,
		UnknownRetryInterval:          250 * time.Millisecond,
		UnknownMaxRetries:             5,
		LoadingMaxDuration:            1500 * time.Millisecond,
		DialogCoverMaxHoldMs:          60000,
		AbsenceUncertainMaxHoldMs:     400,
		CardsVisibleNoDialogMaxHoldMs: 1500,
	}
}

const (
	// mayhemDefaultSlotLoadingMaxDuration 限制任意槽位停留在 loading 的最长时长，超时必须落地（ready 或 unknown）。
	mayhemDefaultSlotLoadingMaxDuration = 1500 * time.Millisecond
	// mayhemPendingRoundCheckStableGrayMaxFrames 与 mayhemPendingRoundCheckStableGrayMaxWindow 限制全槽已停稳但处于灰区时的复核窗口：
	// R328 T40：从 5 帧（~277ms）收缩至 2 帧且 <=180ms 快速收敛落定当前轮，显著压低展开闷屏延迟。
	mayhemPendingRoundCheckStableGrayMaxFrames = 2
	mayhemPendingRoundCheckStableGrayMaxWindow = 180 * time.Millisecond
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

	// R328 T40（D17）：按槽位记忆（软锁/硬锁）重随与节流阈值。
	// 实测悬停放大与流光扫过时 ZNCC 仍为 0.91~0.97，真正换卡/重随烟雾 <0.78。
	mayhemHardLockRerollZNCCMax        = 0.78
	mayhemHardLockRerollDivergeFrames  = 2
	mayhemHardLockShadowRetryInterval  = 220 * time.Millisecond
	mayhemHardLockShadowMaxBackoff     = 1500 * time.Millisecond
	mayhemHardLockShadowMaxStaticTries = 5
	// mayhemMaxSoftVerifyOCRPerFrame 限制单帧最多对 1 个缺图混淆风险软锁槽触发标题复核 OCR，
	// 避免多槽同时触发同步 OCR 击穿 50ms 预算，其余软锁槽先即时出卡并在后续帧逐槽异步复核。
	mayhemMaxSoftVerifyOCRPerFrame = 1
	// R328 T47 返工：防线 3a 副标签主动探测每轮次上限与活跃稳态单帧 OCR 预算，
	// 防止全槽 unknown 且副标签读空时每帧无节流重复调用副标签 OCR 击穿 50ms 慢帧预算。
	mayhemMaxSubTagProbeTriesPerRound = 2
	mayhemMaxSteadyFrameOCRCalls      = 2
	mayhemSuspendedFastIdleWindow     = 20 * time.Second

	// R329 T59：次级强信号快通与流光余辉清晰帧试评的暗底/图标清晰度门槛。
	// 仅在卡片暗底已清晰落暗且图标动态范围充足时触发，避开流光未散及低亮度淡入过渡帧。
	mayhemFastAppearMaxDarkLuma       = 25.0
	mayhemFastAppearMinIconRange      = 120.0
	mayhemFastAppearAllClearMinTopSeg = 165.0
	mayhemAfterglowClearMaxIconMAD    = 14.0
	mayhemAfterglowClearMaxDarkLuma   = 24.0
	mayhemAfterglowClearMaxDarkStd    = 12.0
	mayhemAfterglowClearMinIconRange  = 120.0
)

// mayhemHardLockShadowRetryBackoff 计算已锁槽静态偏离影子重试的指数退避间隔（220ms -> 440ms -> 880ms -> 1500ms）。
func mayhemHardLockShadowRetryBackoff(tries int) time.Duration {
	if tries <= 0 {
		return 0
	}
	shift := tries - 1
	if shift > 3 {
		shift = 3
	}
	d := mayhemHardLockShadowRetryInterval << shift
	if d > mayhemHardLockShadowMaxBackoff {
		return mayhemHardLockShadowMaxBackoff
	}
	return d
}

// mayhemSlotLockLevel 表示 D17 按槽位记忆的锁定级别。
type mayhemSlotLockLevel uint8

const (
	mayhemSlotLockNone mayhemSlotLockLevel = iota
	mayhemSlotLockSoft                     // 首次图标子池匹配（未经标题复核或全池缺图标校验），待复核转硬锁
	mayhemSlotLockHard                     // 经 OCR/标题缓存复核，或全池唯一且同稀有度无缺图标冲突；遮挡/悬停/MAD 波动不可清零
)

type mayhemSlotTracker struct {
	state                 MayhemRecognizerSlotState
	lockLevel             mayhemSlotLockLevel
	lockedHasIcon         bool
	lockedIconThumb       [mayhemIconVecLen]uint8
	lockedIconIntUnit     [mayhemIconVecLen]float32
	lockedIconGradUnit    [mayhemIconVecLen]float32
	lockedTitleFP         MayhemTitleFingerprint
	hasVerifiedTitleThumb bool // 稳态帧标题缩略图快筛缓存：已校验与 lockedTitleFP 一致的 16x8 标题缩略图
	verifiedTitleThumb    [128]uint8
	rerollDivergeStreak   int
	lastShadowRetryAt     time.Time
	hasShadowThumb        bool
	lastShadowIconThumb   [mayhemIconVecLen]uint8
	lastShadowTitleThumb  [128]uint8
	shadowStaticTries     int
	lastSoftVerifyAt      time.Time
	softVerifyTries       int
	skipIconOnce          bool // 同图标仅标题偏离重随因 OCR 失败退锁后，后续稳态/重试跳过第 1 层图标匹配防止短暂回锁旧卡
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
	lastForgeTitleHit     bool    // 最近一次识别 OCR 标题是否命中属性锻造器/碎片关键词
	lastOCRNonEmpty       bool    // 最近一次识别 OCR 是否读出非空标题文字
	lastIconBestScore     float64 // 最近一次全池图标最高匹配分
	lastIconBestID        int64   // 最近一次全池图标最高匹配分对应的候选海克斯 ID
	hasLastIconBestScore  bool
	lastTopNameSim        float64                // 最近一次 OCR 名称最高相似度
	lastTopNameID         int64                  // 最近一次 OCR 名称最高相似度对应的候选海克斯 ID
	lastRawOCRText        string                 // 本轮本槽未识别期间最佳/最近原始 OCR 文本（合并诊断）
	lastNormOCRText       string                 // 本轮本槽未识别期间规范化 OCR 文本（合并诊断）
	lastTop5IconCands     []MayhemMatchCandidate // 本轮本槽前 5 个图标候选及得分（合并诊断）
	unrecOCRAttempts      int                    // 本轮本槽累计 OCR 尝试次数（含重试）
	loadingStartedAt      time.Time              // 槽位进入 loading 的首次时间戳（同一次 loading 期间不顺延，用于超时强制落地）
	lastReason            string                 // 最近一次状态落地的脱敏原因码（供诊断日志追踪）
}

// resetSlotDiag 重置单槽最近一次识别的脱敏诊断证据（新轮或重随时清空，避免串帧污染）。
func (tr *mayhemSlotTracker) resetSlotDiag() {
	tr.lastForgeTitleHit = false
	tr.lastOCRNonEmpty = false
	tr.lastIconBestScore = 0
	tr.lastIconBestID = 0
	tr.hasLastIconBestScore = false
	tr.lastTopNameSim = 0
	tr.lastTopNameID = 0
	tr.lastRawOCRText = ""
	tr.lastNormOCRText = ""
	tr.lastTop5IconCands = nil
	tr.unrecOCRAttempts = 0
}

// markLoading 将槽位标记为 loading 并记录首次进入 loading 的时间戳（同一次 loading 期间不顺延）。
func (tr *mayhemSlotTracker) markLoading(slotIdx int, tooltipBlk bool, ts time.Time, reason string) {
	if tr.state.Status != MayhemSlotStatusLoading || tr.loadingStartedAt.IsZero() {
		tr.loadingStartedAt = ts
	}
	tr.lastReason = reason
	tr.state = MayhemRecognizerSlotState{
		Slot:           slotIdx,
		Status:         MayhemSlotStatusLoading,
		AugmentID:      0,
		Method:         MayhemMethodNone,
		Confidence:     0,
		ElapsedMs:      0,
		TooltipBlocked: tooltipBlk,
	}
}

// resolveDiagReason 返回当前槽位的脱敏诊断原因码，缺失时按状态与识别方法兜底推断。
func (tr *mayhemSlotTracker) resolveDiagReason() string {
	if tr.lastReason != "" {
		return tr.lastReason
	}
	switch tr.state.Status {
	case MayhemSlotStatusReady:
		switch tr.state.Method {
		case MayhemMethodIcon:
			return "icon_unique"
		case MayhemMethodCache:
			return "cache_hit"
		case MayhemMethodOCR:
			return "ocr_match"
		default:
			return "ready"
		}
	case MayhemSlotStatusLoading:
		if tr.rerolling {
			return "reroll_loading"
		}
		return "loading"
	default:
		if tr.state.TooltipBlocked {
			return "tooltip_blocked"
		}
		return "unrecognized"
	}
}

func (tr *mayhemSlotTracker) applySlotLock(
	level mayhemSlotLockLevel,
	iconThumb [mayhemIconVecLen]uint8,
	iconOK bool,
	titleFP MayhemTitleFingerprint,
) {
	if level == mayhemSlotLockNone || tr.state.Status != MayhemSlotStatusReady || tr.state.AugmentID < mayhemMinAugmentID {
		tr.clearSlotLock()
		return
	}
	tr.lockLevel = level
	tr.skipIconOnce = false
	tr.rerollDivergeStreak = 0
	tr.lastShadowRetryAt = time.Time{}
	tr.hasShadowThumb = false
	tr.shadowStaticTries = 0
	if level == mayhemSlotLockHard {
		tr.softVerifyTries = 0
	}
	if iconOK {
		if iu, gu, ok := prepareMayhemIconUnitVectors(iconThumb); ok {
			tr.lockedIconThumb = iconThumb
			tr.lockedIconIntUnit = iu
			tr.lockedIconGradUnit = gu
			tr.lockedHasIcon = true
		}
	}
	if titleFP.Valid {
		tr.lockedTitleFP = titleFP
		tr.hasVerifiedTitleThumb = false
	} else if tr.lastTitleFP.Valid && !tr.lockedTitleFP.Valid {
		tr.lockedTitleFP = tr.lastTitleFP
		tr.hasVerifiedTitleThumb = false
	}
}

func (tr *mayhemSlotTracker) clearSlotLock() {
	tr.lockLevel = mayhemSlotLockNone
	tr.lockedHasIcon = false
	tr.lockedTitleFP = MayhemTitleFingerprint{}
	tr.hasVerifiedTitleThumb = false
	tr.rerollDivergeStreak = 0
	tr.lastShadowRetryAt = time.Time{}
	tr.hasShadowThumb = false
	tr.shadowStaticTries = 0
	tr.lastSoftVerifyAt = time.Time{}
	tr.softVerifyTries = 0
}

func (tr *mayhemSlotTracker) restoreLockFromSuspended(
	prev *mayhemSuspendedSlot,
	fallbackIcon [mayhemIconVecLen]uint8,
	fallbackIconOK bool,
	fallbackFP MayhemTitleFingerprint,
) {
	if tr.state.Status != MayhemSlotStatusReady || tr.state.AugmentID < mayhemMinAugmentID {
		tr.clearSlotLock()
		return
	}
	level := prev.lockLevel
	if level == mayhemSlotLockNone {
		level = mayhemSlotLockHard
	}
	tr.lockLevel = level
	tr.skipIconOnce = false
	tr.rerollDivergeStreak = 0
	tr.lastShadowRetryAt = time.Time{}
	tr.hasShadowThumb = false
	tr.shadowStaticTries = 0
	if prev.lockedHasIcon {
		tr.lockedHasIcon = true
		tr.lockedIconThumb = prev.lockedIconThumb
		tr.lockedIconIntUnit = prev.lockedIconIntUnit
		tr.lockedIconGradUnit = prev.lockedIconGradUnit
	} else if fallbackIconOK {
		if iu, gu, ok := prepareMayhemIconUnitVectors(fallbackIcon); ok {
			tr.lockedHasIcon = true
			tr.lockedIconThumb = fallbackIcon
			tr.lockedIconIntUnit = iu
			tr.lockedIconGradUnit = gu
		}
	}
	if prev.lockedTitleFP.Valid {
		tr.lockedTitleFP = prev.lockedTitleFP
	} else if fallbackFP.Valid {
		tr.lockedTitleFP = fallbackFP
	} else if tr.lastTitleFP.Valid {
		tr.lockedTitleFP = tr.lastTitleFP
	}
	tr.hasVerifiedTitleThumb = false
}

// iconZNCCAgainstLocked 计算当前帧图标与该槽锁定时外观的强度+梯度融合 ZNCC 相似度。
func (tr *mayhemSlotTracker) iconZNCCAgainstLocked(iconThumb [mayhemIconVecLen]uint8, iconOK bool) (float64, bool) {
	if !tr.lockedHasIcon || !iconOK {
		return 0, false
	}
	iu, gu, ok := prepareMayhemIconUnitVectors(iconThumb)
	if !ok {
		return 0, false
	}
	return 0.60*dot256Float32(&iu, &tr.lockedIconIntUnit) + 0.40*dot256Float32(&gu, &tr.lockedIconGradUnit), true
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
	state              MayhemRecognizerSlotState
	lockLevel          mayhemSlotLockLevel
	lockedHasIcon      bool
	lockedIconThumb    [mayhemIconVecLen]uint8
	lockedIconIntUnit  [mayhemIconVecLen]float32
	lockedIconGradUnit [mayhemIconVecLen]float32
	lockedTitleFP      MayhemTitleFingerprint
	hasPrevIcon        bool
	prevIconThumb      [mayhemIconVecLen]uint8
	hasPrevTitle       bool
	prevTitleThumb     [128]uint8
	lastTitleFP        MayhemTitleFingerprint
}

// mayhemSuspendedRound 保存游戏原生「收起海克斯卡片」时的本轮快照，用于区分再次展开同一轮与真正进入下一轮。
type mayhemSuspendedRound struct {
	valid       bool
	round       int
	cardCount   int
	rarity      string
	suspendedAt time.Time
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
	gameIDHash     string
	championID     int
	patch          string
	overlayEmit    bool
	settings       MayhemRecognizerSettings
	hasGameTick    bool
	gameTimeSec    float64
	lastGameTickAt time.Time // R329 T59：记录收到 game_tick 时刻，用于 MinGameTimeSec 墙钟外推消除 2s 静态冻结
	playerLevel    int
	gameMode       string
	stopped        bool

	// 轮次与面板状态机。
	phase                      MayhemRecognizerPhase
	seq                        int64
	completedRounds            int
	currentRound               int
	activeCardCount            int
	activeRarity               string
	activeGameRect             MayhemRecognizerRect
	appearStreak               int
	appearFrames               int   // R329 T59：从首次通过门禁至发射 appear 经历的帧数
	appearOCRTotalMs           int64 // R329 T59：首次出现链路内累计 OCR 耗时（ms）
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
	unrecDiagEmittedRound      [4]int    // R345 P7：记录每个槽位最近一次发射 mayhem_slot_unrecognized 的轮次号，同轮同格严格合并为一条
	activeSubTagVerified       bool      // 本轮活跃页已通过副标签非锻造核验，避免后续帧重复 OCR 与防线 4a 误杀
	activeSubTagProbeTries     int       // 本轮活跃期防线 3a 副标签主动探测已消耗轮次
	lastSubTagProbeAt          time.Time // 本轮活跃期最近一次防线 3a 副标签探测时间
	pendingPreSuspendedValid   bool
	pendingPreSuspended        mayhemSuspendedRound
	pendingPreCompleted        int
	pendingPreCurrent          int
	// R331 T13：全槽同时被模态面板（如设置页）遮挡时的隐藏标记与防抖计数（保留已识别结果与轮次，面板关闭后原样恢复）。
	allBlockedHidden bool
	allBlockedStreak int
	// R332 P2 T18：已识别活动轮次遇弹窗遮挡时的外框参考、保持态与脱敏诊断去重状态。
	absenceRef                MayhemAbsenceReference
	absenceRefCapturedAt      time.Time
	absenceHolding            bool
	absenceLastClass          MayhemAbsenceClass
	absenceHoldStartedAt      time.Time
	absenceDialogStartedAt    time.Time
	absenceUncertainStartedAt time.Time
	absenceNoDialogStartedAt  time.Time
	// R331 T13：刚从挂起轮或活跃轮推进新轮时记录旧轮 ID 集合，若全槽识别完成后与旧轮完全相同或最多差 1 张重随，回退误加轮次。
	advancedFromSuspendedValid     bool
	advancedFromSuspendedRound     int
	advancedFromSuspendedCardCount int
	advancedFromSuspendedIDs       []int64

	// 属性锻造器页静默状态（不进入 Active、不污染 D17 按格位记忆与轮次挂起，离开或换页即刻恢复海克斯识别）。
	forgeSuppressed  bool
	forgeCardCount   int
	forgeRarity      string
	forgeSlotIcons   [4][mayhemIconVecLen]uint8
	forgeSlotIconOK  [4]bool
	forgeSlotTitles  [4][128]uint8
	forgeSlotTitleOK [4]bool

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

// CandidateCardCount 返回 Appearing 或 Active 阶段已识别的候选槽数（3 或 4），Idle 时返回 0。
func (e *MayhemRecognizerEngine) CandidateCardCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if (e.phase == MayhemPhaseAppearing || e.phase == MayhemPhaseActive) && (e.activeCardCount == 3 || e.activeCardCount == 4) {
		return e.activeCardCount
	}
	return 0
}

// IsForgeSuppressed 判断引擎当前是否正处于属性锻造器静默期（供子进程禁用热跟拍与避免双采）。
func (e *MayhemRecognizerEngine) IsForgeSuppressed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.forgeSuppressed
}

// IsThrottledOrBlackPaused 判断引擎当前是否处于慢帧自保护降频（throttled）或黑屏分级保护暂停期。
func (e *MayhemRecognizerEngine) IsThrottledOrBlackPaused() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || !e.settings.AugmentCards {
		return false
	}
	if e.throttled {
		return true
	}
	return e.engineCfg.BlackFramePauseCount > 0 && e.blackStreak >= e.engineCfg.BlackFramePauseCount
}

// IsSuspendedFastIdleActive 判断当前是否处于收起挂起后的 20s 顶带快检窗口内（供 pacer 跳过 Idle 占空比退避）。
func (e *MayhemRecognizerEngine) IsSuspendedFastIdleActive() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || !e.settings.AugmentCards || e.phase != MayhemPhaseIdle || e.throttled {
		return false
	}
	if e.engineCfg.BlackFramePauseCount > 0 && e.blackStreak >= e.engineCfg.BlackFramePauseCount {
		return false
	}
	if !e.suspended.valid || e.engineCfg.SuspendedIdlePollInterval <= 0 || e.engineCfg.SuspendedIdlePollInterval >= e.engineCfg.IdlePollInterval {
		return false
	}
	return e.suspended.suspendedAt.IsZero() || e.now().Sub(e.suspended.suspendedAt) <= mayhemSuspendedFastIdleWindow
}

// SuggestedPollInterval 返回当前状态及自我保护机制下的推荐截屏采样间隔。
func (e *MayhemRecognizerEngine) SuggestedPollInterval() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || !e.settings.AugmentCards {
		return e.engineCfg.IdlePollInterval
	}
	if e.engineCfg.BlackFramePauseCount > 0 && e.blackStreak >= e.engineCfg.BlackFramePauseCount {
		if e.engineCfg.BlackFrameMildPauseInterval > 0 &&
			e.engineCfg.BlackFrameHeavyPauseCount > e.engineCfg.BlackFramePauseCount &&
			e.blackStreak < e.engineCfg.BlackFrameHeavyPauseCount {
			return e.engineCfg.BlackFrameMildPauseInterval
		}
		return time.Second
	}
	base := e.engineCfg.IdlePollInterval
	if e.phase == MayhemPhaseAppearing || e.phase == MayhemPhaseActive {
		base = e.engineCfg.ActivePollInterval
	} else if !e.throttled && e.suspended.valid && e.engineCfg.SuspendedIdlePollInterval > 0 && e.engineCfg.SuspendedIdlePollInterval < base {
		// 玩家主动收起选卡后的 20s 短窗内（非慢帧降频期），提高顶带快检频率压低再次展开延迟；超时或降频时回落常规 Idle 节拍。
		if e.suspended.suspendedAt.IsZero() || e.now().Sub(e.suspended.suspendedAt) <= mayhemSuspendedFastIdleWindow {
			base = e.engineCfg.SuspendedIdlePollInterval
		}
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
		e.lastGameTickAt = e.now()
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
	e.clearForgeSuppressed()
	e.suspended = mayhemSuspendedRound{}
	e.completedRounds = 0
	e.currentRound = 0
	e.unrecDiagEmittedRound = [4]int{}
	e.clearAdvancedFromSuspended()
	e.hasGameTick = false
	e.gameTimeSec = 0
	e.lastGameTickAt = time.Time{}
	e.playerLevel = 0
	e.gameMode = ""
	e.slowStreak = 0
	e.blackStreak = 0
	e.throttled = false
}

func (e *MayhemRecognizerEngine) clearForgeSuppressed() {
	e.forgeSuppressed = false
	e.forgeCardCount = 0
	e.forgeRarity = ""
	for i := range e.forgeSlotIconOK {
		e.forgeSlotIconOK[i] = false
		e.forgeSlotTitleOK[i] = false
	}
}

func (e *MayhemRecognizerEngine) clearPendingRoundCheck() {
	e.pendingRoundCheck = false
	e.pendingRoundFrames = 0
	e.pendingRoundStartedAt = time.Time{}
	e.pendingStableGrayFrames = 0
	e.pendingStableGrayStartedAt = time.Time{}
	e.pendingPreSuspendedValid = false
	e.pendingPreSuspended = mayhemSuspendedRound{}
	e.pendingPreCompleted = 0
	e.pendingPreCurrent = 0
}

func (e *MayhemRecognizerEngine) resetRoundOnly() {
	e.phase = MayhemPhaseIdle
	e.activeCardCount = 0
	e.activeRarity = ""
	e.appearStreak = 0
	e.appearFrames = 0
	e.appearOCRTotalMs = 0
	e.appearFirstAt = time.Time{}
	e.lastFrameAt = time.Time{}
	e.absentStreak = 0
	e.roundObserved = false
	e.appearEmitted = false
	e.allBlockedHidden = false
	e.allBlockedStreak = 0
	e.absenceRef = MayhemAbsenceReference{}
	e.absenceRefCapturedAt = time.Time{}
	e.absenceHolding = false
	e.absenceLastClass = ""
	e.absenceHoldStartedAt = time.Time{}
	e.absenceDialogStartedAt = time.Time{}
	e.absenceUncertainStartedAt = time.Time{}
	e.absenceNoDialogStartedAt = time.Time{}
	e.clearAdvancedFromSuspended()
	e.activeSubTagVerified = false
	e.activeSubTagProbeTries = 0
	e.lastSubTagProbeAt = time.Time{}
	e.clearPendingRoundCheck()
	e.multiSlotSurgeStreak = 0
	for i := range e.slots {
		e.slots[i] = mayhemSlotTracker{}
	}
}

// enterForgeSuppressed 在判定当前面板为属性锻造器页时彻底清空本轮槽位追踪与 D17 锁定状态、
// 进入静默态防重复 OCR/日志，并发射强制真隐藏事件与脱敏页面类型诊断日志（page=forge）。
func (e *MayhemRecognizerEngine) enterForgeSuppressed(
	view MayhemPixelView,
	gate MayhemGateResult,
	cls MayhemPageClassification,
	out *MayhemStepOutput,
) {
	forgeRect := e.activeGameRect
	if gate.Layout.GameRect.W > 0 && gate.Layout.GameRect.H > 0 {
		forgeRect = gate.Layout.GameRect
	}
	// 优先采用当前帧门禁给出的有效新稀有度，避免活跃海克斯无空屏直切锻造器时误存旧稀有度致下帧静默失效。
	forgeRarity := gate.Rarity
	if forgeRarity == "" || forgeRarity == MayhemRarityUnknown {
		forgeRarity = e.activeRarity
	}
	e.resetRoundOnly()
	e.forgeSuppressed = true
	e.forgeCardCount = gate.CardCount
	e.forgeRarity = forgeRarity
	for i := 0; i < gate.CardCount && i < len(e.forgeSlotIcons); i++ {
		if v, ok := ExtractMayhemIconVector(view, gate.Layout.Slots[i].IconRect); ok {
			e.forgeSlotIcons[i] = v
			e.forgeSlotIconOK[i] = true
		} else {
			e.forgeSlotIconOK[i] = false
		}
		if t, ok := extractMayhemTitleThumb16x8(view, gate.Layout.Slots[i].TitleRect); ok {
			e.forgeSlotTitles[i] = t
			e.forgeSlotTitleOK[i] = true
		} else {
			e.forgeSlotTitleOK[i] = false
		}
	}
	out.StateEvents = append(out.StateEvents, e.emitForgeHideState(forgeRect, forgeRarity))
	out.DiagEvents = append(out.DiagEvents, e.buildForgePageDiagEvent(gate.CardCount, forgeRarity, cls))
}

// isSameForgePageFrame 判断当前帧是否仍停留在同一属性锻造器页（槽数、稀有度一致且未发生 >=2 槽大帧差切页）。
func (e *MayhemRecognizerEngine) isSameForgePageFrame(view MayhemPixelView, gate MayhemGateResult) bool {
	if !e.forgeSuppressed || !gate.Present || gate.CardCount != e.forgeCardCount {
		return false
	}
	if gate.Rarity != MayhemRarityUnknown && e.forgeRarity != "" && e.forgeRarity != MayhemRarityUnknown && gate.Rarity != e.forgeRarity {
		return false
	}
	changedSlots := 0
	for i := 0; i < gate.CardCount && i < len(e.forgeSlotIcons); i++ {
		slotChanged := false
		if e.forgeSlotIconOK[i] {
			if v, ok := ExtractMayhemIconVector(view, gate.Layout.Slots[i].IconRect); ok {
				if thumbMAD256(&e.forgeSlotIcons[i], &v) >= e.engineCfg.RerollIconMAD {
					slotChanged = true
				}
			}
		}
		if !slotChanged && e.forgeSlotTitleOK[i] {
			if t, ok := extractMayhemTitleThumb16x8(view, gate.Layout.Slots[i].TitleRect); ok {
				if thumbMAD128(&e.forgeSlotTitles[i], &t) >= e.engineCfg.RerollTitleMAD {
					slotChanged = true
				}
			}
		}
		if slotChanged {
			changedSlots++
		}
	}
	return changedSlots < 2
}

// buildPageSignalsFromSlots 从当前引擎各槽追踪状态提取脱敏的页面分类信号。
func (e *MayhemRecognizerEngine) buildPageSignalsFromSlots(cardCount int, tooltipBlk []bool) [4]mayhemSlotPageSignal {
	var sigs [4]mayhemSlotPageSignal
	for i := 0; i < cardCount && i < len(e.slots); i++ {
		tr := &e.slots[i]
		tBlk := tr.state.TooltipBlocked
		if i < len(tooltipBlk) {
			tBlk = tooltipBlk[i]
		}
		evaluated := tr.state.Status != MayhemSlotStatusLoading
		ready := tr.state.Status == MayhemSlotStatusReady && tr.state.AugmentID >= mayhemMinAugmentID
		titleVerified := ready && (tr.state.Method == MayhemMethodOCR || tr.state.Method == MayhemMethodCache)
		sigs[i] = mayhemSlotPageSignal{
			Evaluated:        evaluated,
			TooltipBlocked:   tBlk,
			Ready:            ready,
			TitleVerified:    titleVerified,
			ForgeTitleHit:    tr.lastForgeTitleHit,
			OCRNonEmpty:      tr.lastOCRNonEmpty,
			BinarizedTried:   tr.binarizedTried,
			IconBestScore:    tr.lastIconBestScore,
			HasIconBestScore: tr.hasLastIconBestScore,
		}
	}
	return sigs
}

// subTagProbe3aControl 综合每轮次数上限、UnknownRetryInterval 节流与单帧 OCR 预算，决定本帧是否允许执行防线 3a 副标签探测。
func (e *MayhemRecognizerEngine) subTagProbe3aControl(ts time.Time, frameOCRCalls int, allowExceedFrameBudget bool, ignoreVerified bool) (disable bool, limit int) {
	if (!ignoreVerified && e.activeSubTagVerified) || e.activeSubTagProbeTries >= mayhemMaxSubTagProbeTriesPerRound {
		return true, 0
	}
	retryInterval := e.engineCfg.UnknownRetryInterval
	if retryInterval <= 0 {
		retryInterval = 250 * time.Millisecond
	}
	if !e.lastSubTagProbeAt.IsZero() && ts.Sub(e.lastSubTagProbeAt) < retryInterval {
		return true, 0
	}
	if allowExceedFrameBudget {
		return false, 2
	}
	rem := mayhemMaxSteadyFrameOCRCalls - frameOCRCalls
	if rem <= 0 {
		return true, 0
	}
	if rem > 2 {
		rem = 2
	}
	return false, rem
}

// recordSubTagProbe3a 将整页分类额外消耗的 OCR 计入当帧预算，并在防线 3a 实际调用副标签 OCR 时递增本轮计数与时间戳。
func (e *MayhemRecognizerEngine) recordSubTagProbe3a(cls MayhemPageClassification, ts time.Time, frameOCRCalls *int) {
	if frameOCRCalls != nil {
		*frameOCRCalls += cls.ExtraOCRCalls
	}
	if cls.SubTagProbe3aCalls > 0 {
		e.activeSubTagProbeTries++
		e.lastSubTagProbeAt = ts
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
		valid:       true,
		round:       e.currentRound,
		cardCount:   e.activeCardCount,
		rarity:      e.activeRarity,
		suspendedAt: e.now(),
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
			state:              tr.state,
			lockLevel:          tr.lockLevel,
			lockedHasIcon:      tr.lockedHasIcon,
			lockedIconThumb:    tr.lockedIconThumb,
			lockedIconIntUnit:  tr.lockedIconIntUnit,
			lockedIconGradUnit: tr.lockedIconGradUnit,
			lockedTitleFP:      tr.lockedTitleFP,
			hasPrevIcon:        tr.hasPrevIcon,
			prevIconThumb:      tr.prevIconThumb,
			hasPrevTitle:       tr.hasPrevTitle,
			prevTitleThumb:     tr.prevTitleThumb,
			lastTitleFP:        tr.lastTitleFP,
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
		// 若已锁定槽在遮挡/偏离状态下直接被收起，强制沿用锁定时清晰图标与指纹，杜绝设置面板遮挡帧污染挂起基准。
		if tr.lockLevel != mayhemSlotLockNone && tr.lockedHasIcon && (!snap.hasPrevIcon || tr.rerollDivergeStreak > 0) {
			snap.hasPrevIcon = true
			snap.prevIconThumb = tr.lockedIconThumb
		}
		if tr.lockLevel != mayhemSlotLockNone && tr.lockedTitleFP.Valid && (!snap.lastTitleFP.Valid || tr.rerollDivergeStreak > 0) {
			snap.lastTitleFP = tr.lockedTitleFP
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
// R329 T59：明确换品质且无一槽匹配旧轮时直接推进；同品质且 >=2 槽明确不同并满足清晰暗底（curFastClear）时亦直接推进，消除跨轮闷屏。
func (e *MayhemRecognizerEngine) classifySuspendedResume(
	gate MayhemGateResult,
	curIcons *[4][mayhemIconVecLen]uint8,
	curIconOK *[4]bool,
	curFPs *[4]MayhemTitleFingerprint,
	curStable *[4]bool,
	curFastClear *[4]bool,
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
	iconMatchedCount := 0
	definitelyChangedCount := 0
	mismatchedStableCount := 0
	mismatchedClearCount := 0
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
		// R331 T13：当标题指纹已明确命中且同品质时，不允许仅因亮度/流光漂移的原始 iconMAD 否决同卡恢复。
		definitelyChanged := titleDefinitelyDifferent || (iconDefinitelyDifferent && (!titleMatched || rarityDefinitelyDifferent))
		slotDefinitelyChanged[i] = definitelyChanged
		if iconMatched {
			iconMatchedCount++
		}
		if definitelyChanged {
			definitelyChangedCount++
		}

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
			mismatchedClearCount++
		} else if curFastClear != nil && curFastClear[i] && definitelyChanged {
			mismatchedClearCount++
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
		// 稳定帧明确换品质且至少 1 槽已稳定变更（即使另两槽共享旧图标且无标题佐证）时推进新轮。
		return mayhemSuspendAdvance, slotMatched, slotDefinitelyChanged
	}
	if rarityDefinitelyDifferent && matchedCount == 0 && iconMatchedCount == 0 && definitelyChangedCount >= 1 {
		// R329 T59：明确换品质且无一槽匹配（含无一槽 iconMatched），且至少 1 槽明确变更时直接推进，
		// 避免流光末期 curStable=false 退入 1s 闷屏复核，同时防止同卡重展首帧误判品质+标题遮挡时误推进轮次；
		// 若随后分类为属性锻造器页，enterActive 的 savedSuspended 回滚机制仍保障无损还原旧轮。
		return mayhemSuspendAdvance, slotMatched, slotDefinitelyChanged
	}
	if matchedCount == 0 && mismatchedClearCount >= 2 {
		// R329 T59：同品质但至少 2 槽与挂起轮明确不同且当前帧本身已达高清晰暗底（余辉散尽），直接推进新轮。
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
	// 2999 辅助门控：若已收到游戏时间，结合墙钟外推有效对局时间，避开开局前 1 秒过场动画并消除 2s 静态 game_tick 冻结。
	if e.hasGameTick && e.engineCfg.MinGameTimeSec > 0 {
		effectiveGameTime := e.gameTimeSec
		if !e.lastGameTickAt.IsZero() && startWall.After(e.lastGameTickAt) {
			effectiveGameTime += startWall.Sub(e.lastGameTickAt).Seconds()
		}
		if effectiveGameTime < e.engineCfg.MinGameTimeSec {
			return out
		}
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
		e.clearForgeSuppressed()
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
					e.flushUnrecognizedSlotDiags(&out)
					if !e.roundObserved {
						out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
					}
					e.suspendActiveRound()
					out.StateEvents = append(out.StateEvents, e.emitDisappearState())
				} else if e.pendingPreSuspendedValid {
					// 淡入暂缓或入场复核尚未发射 appear 即黑屏消失：无损回滚至入场前状态，避免全 loading 污染挂起快照。
					e.suspended = e.pendingPreSuspended
					e.completedRounds = e.pendingPreCompleted
					e.currentRound = e.pendingPreCurrent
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
		if e.forgeSuppressed {
			if !gate.Present {
				// 离开属性锻造器页：立即清空静默状态，保证紧接着弹出海克斯页时毫秒级正常识别。
				e.clearForgeSuppressed()
				break
			}
			if e.isSameForgePageFrame(in.View, gate) {
				// 仍停留在同一锻造器页：保持完全静默、零 OCR 开销且绝不弹出叠加层。
				break
			}
			// 画面已切变至新卡组（如无空屏直接切回海克斯或连续弹第二张锻造器）：解除静默重新判定。
			e.clearForgeSuppressed()
		}
		if gate.Present {
			e.phase = MayhemPhaseAppearing
			e.appearStreak = 1
			e.appearFrames = 1
			e.appearOCRTotalMs = 0
			e.appearFirstAt = ts
			e.activeCardCount = gate.CardCount
			e.activeRarity = gate.Rarity
			e.activeGameRect = in.GameRect
			e.snapshotSlotThumbs(in.View, gate.Layout, gate.TooltipBlocked)
			if e.engineCfg.AppearConfirmFrames <= 1 || (e.engineCfg.StrongSignalFastEnter && e.isStrongAppearSignal(in.View, gate)) {
				e.enterActive(in, gate, ts, &out)
			}
		}

	case MayhemPhaseAppearing:
		if !gate.Present || gate.CardCount != e.activeCardCount {
			if gate.Present {
				// 槽数跳变：以新槽数重新计数。
				e.appearStreak = 1
				e.appearFrames = 1
				e.appearOCRTotalMs = 0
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
		e.appearFrames++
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

// isStrongAppearSignal 判定 Idle 首帧是否满足「门禁满贯 + 识别/恢复明确」强信号：
// 仅在启用 StrongSignalFastEnter 时调用，不触发 OCR（纯像素/模板/缓存微秒级判定），
// 满足条件时允许跳过第 2 帧确认直接入场，压低出现延迟同时维持抗误报能力。
func (e *MayhemRecognizerEngine) isStrongAppearSignal(view MayhemPixelView, gate MayhemGateResult) bool {
	if !gate.Present || gate.CardCount < 3 || gate.CardCount > 4 {
		return false
	}
	if allSlotsTooltipBlocked(gate.CardCount, gate.TooltipBlocked) {
		return false
	}
	if gate.SlotHits != gate.CardCount || gate.GapDarkHits != len(gate.Layout.GapTopRects) {
		return false
	}
	if gate.Rarity == "" || gate.Rarity == MayhemRarityUnknown {
		return false
	}

	var curIcons [4][mayhemIconVecLen]uint8
	var curIconOK [4]bool
	var curFPs [4]MayhemTitleFingerprint
	var curStable [4]bool
	for i := 0; i < gate.CardCount; i++ {
		iconThumb, iconOK := ExtractMayhemIconVector(view, gate.Layout.Slots[i].IconRect)
		curIcons[i] = iconThumb
		curIconOK[i] = iconOK
		slotPassed := i < len(gate.SlotMetrics) && gate.SlotMetrics[i].Passed
		curStable[i] = slotPassed && iconOK
		tooltipBlk := i < len(gate.TooltipBlocked) && gate.TooltipBlocked[i]
		if !tooltipBlk {
			curFPs[i] = ComputeMayhemTitleFingerprint(view, gate.Layout.Slots[i].TitleRect)
		}
	}

	// 1. 刚收起挂起后再次展开同一轮：直接与挂起稳态快照比对，命中明确恢复立即直入。
	if e.suspended.valid && e.suspended.cardCount == gate.CardCount {
		decision, _, _ := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable, nil)
		if decision == mayhemSuspendResume {
			return true
		}
	}

	// 2. 全新弹出清晰卡组：
	//    (a) 主条件：至少 2 槽经模板匹配或严格标题缓存直接命中不同的合法海克斯 ID；
	//    (b) R329 T59 次级快通：无挂起旧轮冲突且至少 1 槽全池唯一硬锁图标或严格标题缓存命中时，
	//        若全部槽均满足满亮度顶框与清晰暗底（TopSegMin >= 165 排除 75% 淡入过渡帧，DarkMedLuma <= 25 && IconRange >= 120 排除流光未散），
	//        允许 1 硬锁图标 + 2 OCR 清晰卡组首帧直入（入场后仍完整执行槽位识别与 classifyMayhemPage 四层锻造器裁决）。
	seenIDs := make(map[int64]struct{}, gate.CardCount)
	strongHits := 0
	hardStrongHits := 0
	var slotStrongHit [4]bool
	strictHamming := 16
	strictAspect := 2
	if e.matcher != nil {
		strictHamming = mayhemMinInt(16, e.matcher.cfg.TitleCacheMaxHamming)
		strictAspect = mayhemMinInt(2, e.matcher.cfg.TitleCacheMaxAspectD)
	}
	for i := 0; i < gate.CardCount; i++ {
		if !curIconOK[i] {
			continue
		}
		var hitID int64
		hardHit := false
		if e.matcher != nil {
			iconRes := e.matcher.MatchIcon(curIcons[i], gate.Rarity)
			if iconRes.Unique && iconRes.Best.AugmentID >= mayhemMinAugmentID &&
				(iconRes.FullPoolUnique || iconRes.Best.Score >= 0.84) {
				hitID = iconRes.Best.AugmentID
				hardHit = iconRes.FullPoolUnique
			}
		}
		if hitID == 0 && e.titleCache != nil && curFPs[i].Valid {
			if id, _, hit := e.titleCache.Lookup(curFPs[i], gate.Rarity, nil, strictHamming, strictAspect); hit && id >= mayhemMinAugmentID {
				hitID = id
				hardHit = true
			}
		}
		if hitID >= mayhemMinAugmentID {
			if _, dup := seenIDs[hitID]; !dup {
				seenIDs[hitID] = struct{}{}
				strongHits++
				if hardHit {
					hardStrongHits++
				}
				slotStrongHit[i] = true
			}
		}
	}
	if strongHits >= 2 {
		return true
	}
	if hardStrongHits >= 1 && !e.suspended.valid && len(gate.SlotMetrics) >= gate.CardCount {
		allFullClear := true
		for i := 0; i < gate.CardCount; i++ {
			m := gate.SlotMetrics[i]
			if !m.Passed || !curIconOK[i] || m.TooltipBlock || m.TopSegMin < mayhemFastAppearAllClearMinTopSeg {
				allFullClear = false
				break
			}
			if slotStrongHit[i] {
				continue
			}
			if m.DarkMedLuma > mayhemFastAppearMaxDarkLuma || m.IconRange < mayhemFastAppearMinIconRange {
				allFullClear = false
				break
			}
		}
		if allFullClear {
			return true
		}
	}
	return false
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
	e.activeSubTagVerified = false
	e.activeSubTagProbeTries = 0
	e.lastSubTagProbeAt = time.Time{}
	e.clearPendingRoundCheck()
	e.multiSlotSurgeStreak = 0
	e.allBlockedHidden = false
	e.allBlockedStreak = 0
	e.absenceRef = MayhemAbsenceReference{}
	e.absenceRefCapturedAt = time.Time{}
	e.absenceHolding = false
	e.absenceLastClass = ""
	e.absenceHoldStartedAt = time.Time{}
	e.absenceDialogStartedAt = time.Time{}
	e.absenceUncertainStartedAt = time.Time{}
	e.absenceNoDialogStartedAt = time.Time{}

	// 预先采样本帧各槽图标、标题缩略图、稳态标记与标题指纹，用于判定收起恢复 vs 真正下一轮。
	var curIcons [4][mayhemIconVecLen]uint8
	var curIconOK [4]bool
	var curTitles [4][128]uint8
	var curTitleOK [4]bool
	var curFPs [4]MayhemTitleFingerprint
	var curStable [4]bool
	var curAfterglowClear [4]bool
	var curTooltipBlk [4]bool
	anyTrueStable := false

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
		if stable {
			anyTrueStable = true
		}
		if !tooltipBlk {
			curFPs[i] = ComputeMayhemTitleFingerprint(in.View, gate.Layout.Slots[i].TitleRect)
		}
		// R329 T59：前帧尚带流光余辉致 iconMAD 落在 (5.5, 14.0]，但当前帧本身已满足高清晰暗底与有效标题特征时，
		// 允许按清晰帧立即试评并完整走 classifyMayhemPage；仅当识别出合法海克斯且非锻造器时才发射 appear。
		if !stable && e.engineCfg.StrongSignalFastEnter && slotPassed && iconOK &&
			tr.hasPrevIcon && iconMAD > e.engineCfg.StableIconMAD && iconMAD <= mayhemAfterglowClearMaxIconMAD &&
			i < len(gate.SlotMetrics) {
			sm := gate.SlotMetrics[i]
			if sm.DarkMedLuma <= mayhemAfterglowClearMaxDarkLuma &&
				sm.DarkMedStd <= mayhemAfterglowClearMaxDarkStd &&
				sm.IconRange >= mayhemAfterglowClearMinIconRange &&
				(tooltipBlk || curFPs[i].Valid) {
				curAfterglowClear[i] = true
			}
		}
	}

	var resumedFrom mayhemSuspendedRound
	var slotMatched [4]bool
	var slotDefinitelyChanged [4]bool
	resuming := false
	// 备份进入 Active 前的挂起快照与轮次计数：若本帧被判定为属性锻造器页，须无损回滚以免污染轮次与挂起态。
	savedSuspended := e.suspended
	savedCompleted := e.completedRounds
	savedCurrent := e.currentRound

	if e.suspended.valid {
		decision, matched, defChanged := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable, &curAfterglowClear)
		switch decision {
		case mayhemSuspendResume:
			resuming = true
			resumedFrom = e.suspended
			slotMatched = matched
			slotDefinitelyChanged = defChanged
			e.currentRound = e.suspended.round
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendAdvance:
			e.recordAdvancedFromSuspendedRound(savedSuspended)
			e.completedRounds++
			e.currentRound = e.completedRounds + 1
			e.suspended = mayhemSuspendedRound{}
		case mayhemSuspendUncertain:
			// 画面未稳定或落入模糊灰区时宁可不自增，保留 suspended 在有限窗口内复核。
			e.currentRound = e.suspended.round
			e.pendingRoundCheck = true
			e.pendingRoundFrames = 0
			e.pendingRoundStartedAt = ts
			e.pendingPreSuspendedValid = true
			e.pendingPreSuspended = savedSuspended
			e.pendingPreCompleted = savedCompleted
			e.pendingPreCurrent = savedCurrent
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
	frameOCRCalls := 0
	type enterEvalSlot struct {
		evaluated           bool
		rec                 MayhemSlotRecognitionResult
		lockLevel           mayhemSlotLockLevel
		softVerifyOCRCalled bool
		elapsedMs           int64
	}
	var enterEvals [4]enterEvalSlot
	var learnedCacheEntries []MayhemTitleCacheEntry
	for i := 0; i < gate.CardCount; i++ {
		tr := &e.slots[i]
		tr.clearSlotLock()
		tr.skipIconOnce = false
		tr.steadySnapStreak = 0
		tr.unknownRetries = 0
		tr.unknownMicroBurstUsed = false
		tr.lastRetryAt = time.Time{}
		tr.binarizedTried = false
		tr.binarizedTriedFP = MayhemTitleFingerprint{}
		tr.lastOCRBinarized = false
		tr.resetSlotDiag()
		tr.hasSettledSnap = false
		tr.settledHasIcon = false
		tr.settledHasTitle = false
		tr.settledTitleFP = MayhemTitleFingerprint{}
		tooltipBlk := curTooltipBlk[i]
		tr.markLoading(i, tooltipBlk, ts, "appear_loading")

		// 同一轮展开恢复：已 ready 且像素重合、或在 2/3 恢复时落入灰区但无明确变化的槽位，
		// 直接沿用原识别结果、锁定记忆与指纹，跳过重新识别与额外 OCR，防止灰区误识。
		restoreReady := resuming &&
			resumedFrom.slots[i].state.Status == MayhemSlotStatusReady &&
			resumedFrom.slots[i].state.AugmentID >= mayhemMinAugmentID &&
			(slotMatched[i] || !slotDefinitelyChanged[i])
		if restoreReady {
			restored := resumedFrom.slots[i].state
			restored.Slot = i
			restored.ElapsedMs = 0
			restored.TooltipBlocked = false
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
			tr.restoreLockFromSuspended(&resumedFrom.slots[i], snapIcon, snapIconOK, tr.lastTitleFP)
			tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
			anyReady = true
		} else if e.pendingRoundCheck && e.suspended.valid && i < len(e.suspended.slots) && e.suspended.slots[i].state.Status == MayhemSlotStatusReady {
			// uncertain 首帧把原挂起 ready 槽保留成 loading，防止灰区瞬时误识覆写旧结果并等待 pendingRoundCheck 落定。
			tr.state.TooltipBlocked = tooltipBlk
			tr.stableStreak = 0
		} else if curStable[i] || curAfterglowClear[i] {
			// 阶段 1：先执行基础识别（唯一硬锁、零 OCR 标题缓存与普通碰撞槽 OCR），暂缓软锁同步 OCR，
			// 使本帧所有普通碰撞槽先统计出实际消耗的 frameOCRCalls，再与软锁复核共享全局单帧 OCR 预算。
			ocrStrategy := mayhemOCRStrategyRawOnly
			if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
				ocrStrategy = mayhemOCRStrategyRawThenBinarized
			}
			t0 := e.now()
			rec, lockLevel, binCalled, softVerifyOCRCalled := e.evaluateSlotCandidate(in.View, gate.Layout.Slots[i], mayhemSlotEvalOpts{
				rarity:                   e.activeRarity,
				tooltipBlk:               tooltipBlk,
				ocrStrategy:              ocrStrategy,
				allowSyncSoftVerifyOCR:   false,
				allowUnknownHexForceSync: false,
			})
			slotDur := e.now().Sub(t0)
			if slotDur < 0 {
				slotDur = 0
			}
			if binCalled {
				frameBinarizedCalls++
			}
			frameOCRCalls += rec.OCRCalls
			if rec.OCRCalls > 0 {
				e.appearOCRTotalMs += slotDur.Milliseconds()
			}
			enterEvals[i] = enterEvalSlot{
				evaluated:           true,
				rec:                 rec,
				lockLevel:           lockLevel,
				softVerifyOCRCalled: softVerifyOCRCalled,
				elapsedMs:           slotDur.Milliseconds(),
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

	// 阶段 2：在同帧普通碰撞槽统计完 frameOCRCalls 后，按共享全局单帧预算对未遮挡软锁槽做同步复核；
	// 优先处理高危未知映射（无内置 IconKey / LCU 动态条目遇同稀有度 16 位哈希缺图，防首帧错卡闪现），
	// 标准软锁槽仅在 frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame 时同步复核（RawOnly 最多 1 次 OCR），否则推迟到下一帧异步复核。
	if !e.pendingRoundCheck && e.ocr != nil && e.ocr.Available() {
		runEnterSoftVerify := func(i int, forceUnknownHex bool) {
			ev := &enterEvals[i]
			if !ev.evaluated || ev.lockLevel != mayhemSlotLockSoft || curTooltipBlk[i] {
				return
			}
			if forceUnknownHex {
				if !ev.rec.IconUnknownHexMissingRisk {
					return
				}
			} else if ev.rec.IconUnknownHexMissingRisk || frameOCRCalls >= mayhemMaxSoftVerifyOCRPerFrame {
				return
			}
			verifyStrategy := mayhemOCRStrategyRawOnly
			if forceUnknownHex && frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
				verifyStrategy = mayhemOCRStrategyRawThenBinarized
			}
			t0 := e.now()
			titleRec := e.matcher.recognizeSlotByTitleOnly(in.View, gate.Layout.Slots[i], e.activeRarity, false, e.titleCache, e.ocr, verifyStrategy, ev.rec.AugmentID, nil)
			verifyDur := e.now().Sub(t0)
			if verifyDur > 0 {
				ev.elapsedMs += verifyDur.Milliseconds()
				if titleRec.OCRCalls > 0 {
					e.appearOCRTotalMs += verifyDur.Milliseconds()
				}
			}
			if titleRec.BinarizedCalled {
				frameBinarizedCalls++
			}
			ev.rec.OCRCalls += titleRec.OCRCalls
			frameOCRCalls += titleRec.OCRCalls
			if titleRec.OCRNonEmpty {
				ev.rec.OCRNonEmpty = true
			}
			if titleRec.ForgeTitleHit {
				ev.rec.ForgeTitleHit = true
				ev.rec.Status = MayhemSlotStatusUnknown
				ev.rec.AugmentID = 0
				ev.rec.Method = MayhemMethodUnknown
				ev.rec.Confidence = 0
				ev.lockLevel = mayhemSlotLockNone
			}
			if titleRec.OCRCalls > 0 {
				ev.softVerifyOCRCalled = true
			}
			if !titleRec.ForgeTitleHit && titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID {
				ev.rec.AugmentID = titleRec.AugmentID
				ev.rec.Method = titleRec.Method
				ev.rec.Confidence = titleRec.Confidence
				if titleRec.TitleFP.Valid {
					ev.rec.TitleFP = titleRec.TitleFP
				}
				if titleRec.LearnedTitleCache != nil {
					ev.rec.LearnedTitleCache = titleRec.LearnedTitleCache
				}
				ev.lockLevel = mayhemSlotLockHard
			}
		}
		for i := 0; i < gate.CardCount; i++ {
			runEnterSoftVerify(i, true)
		}
		for i := 0; i < gate.CardCount; i++ {
			runEnterSoftVerify(i, false)
		}
	}

	for i := 0; i < gate.CardCount; i++ {
		if !enterEvals[i].evaluated {
			continue
		}
		ev := enterEvals[i]
		tr := &e.slots[i]
		learned := e.applySlotRecognitionResult(i, ev.rec, ev.lockLevel, ev.softVerifyOCRCalled, ev.elapsedMs, curIcons[i], curIconOK[i], ts, !e.pendingRoundCheck)
		if learned != nil {
			learnedCacheEntries = append(learnedCacheEntries, *learned)
		}
		if tr.state.Status == MayhemSlotStatusReady {
			anyReady = true
		}
		tr.captureSettledSnapshot(curIcons[i], curIconOK[i], curTitles[i], curTitleOK[i])
	}

	if !e.pendingRoundCheck {
		if dupLearned, _ := e.resolveDuplicateSlotIDs(in.View, gate, &curIcons, &curIconOK, &curTitles, &curTitleOK, &curTooltipBlk, ts, &frameBinarizedCalls); len(dupLearned) > 0 {
			learnedCacheEntries = append(learnedCacheEntries, dupLearned...)
		}
		e.maybeRollbackMisadvancedRound()
		anyReady = e.anySlotReady()
	}

	if e.pendingRoundCheck {
		e.lastFrameAt = ts
		e.appendLearnedTitleCache(learnedCacheEntries, out)
		// uncertain 复核期间不向 Hub 推送旧轮 loading，避免新一轮淡入期间闪现上一轮旧卡。
		e.appearEmitted = false
		return
	}

	// 发射 appear 前执行整页分类：
	// - 若所有槽位在入场首帧仍处于 loading（如淡入动画未停稳），暂缓发射 appear 骨架屏并保存回滚快照，
	//   待画面停稳完成首次识别与页面分类后再决定发射 appear 或无损回滚进 forgeSuppressed，杜绝锻造器页淡入闪现。
	// - 若判定为属性锻造器页，回滚轮次与挂起快照、丢弃学习缓存与按格位锁定，直接走真隐藏并记录 page=forge。
	if !resuming {
		// R331 T13：刚出现时全部槽处于 loading，或已加载词典且全部槽处于 loading/TooltipBlocked（无一槽 ready 且无未遮挡 unknown），
		// 暂缓发射 appear，避免瞬时弹出「未识别」或加载骨架；若全槽均为 TooltipBlocked 则同步标记 allBlockedHidden。
		allLoading := e.activeCardCount > 0
		for i := 0; i < e.activeCardCount; i++ {
			if e.slots[i].state.Status != MayhemSlotStatusLoading {
				allLoading = false
				break
			}
		}
		catalogLoaded := e.matcher != nil && e.matcher.CatalogSize() > 0
		if allLoading || (catalogLoaded && e.allSlotsLoadingOrBlocked()) {
			if catalogLoaded && allSlotsTooltipBlocked(gate.CardCount, gate.TooltipBlocked) && !anyReady {
				e.allBlockedHidden = true
			}
			e.pendingPreSuspendedValid = true
			e.pendingPreSuspended = savedSuspended
			e.pendingPreCompleted = savedCompleted
			e.pendingPreCurrent = savedCurrent
			e.appearEmitted = false
			e.lastFrameAt = ts
			e.appendLearnedTitleCache(learnedCacheEntries, out)
			return
		}
		disable3a, limit3a := e.subTagProbe3aControl(ts, frameOCRCalls, true, false)
		clsStart := e.now()
		pageCls := classifyMayhemPage(mayhemPageClassifyInput{
			View:                 in.View,
			Gate:                 gate,
			Rarity:               e.activeRarity,
			CatalogLoaded:        e.matcher != nil && e.matcher.CatalogSize() > 0,
			AlreadyVerifiedAug:   e.activeSubTagVerified,
			DisableSubTagProbe3a: disable3a,
			SubTagProbe3aLimit:   limit3a,
			OCR:                  e.ocr,
			Matcher:              e.matcher,
			Slots:                e.buildPageSignalsFromSlots(gate.CardCount, gate.TooltipBlocked),
		})
		if clsDur := e.now().Sub(clsStart); clsDur > 0 && pageCls.ExtraOCRCalls > 0 {
			e.appearOCRTotalMs += clsDur.Milliseconds()
		}
		e.recordSubTagProbe3a(pageCls, ts, &frameOCRCalls)
		if pageCls.Page == MayhemPageForge {
			e.suspended = savedSuspended
			e.completedRounds = savedCompleted
			e.currentRound = savedCurrent
			e.enterForgeSuppressed(in.View, gate, pageCls, out)
			e.lastFrameAt = ts
			return
		}
		if pageCls.SubTagCheckedNonForge {
			e.activeSubTagVerified = true
		}
		// R329 T59 余辉清晰帧试评安全门：若所有槽仅凭余辉试评（尚无真正稳定帧）且未识别出任何合法海克斯，
		// 复原试评槽回 loading 并走 R328 T47 暂缓，绝不抢发全 unknown 骨架。
		if !anyTrueStable && !anyReady {
			for i := 0; i < gate.CardCount; i++ {
				if curAfterglowClear[i] {
					tr := &e.slots[i]
					tr.clearSlotLock()
					tr.markLoading(i, curTooltipBlk[i], ts, "afterglow_loading")
					tr.stableStreak = 0
					tr.steadySnapStreak = 0
					tr.hasSettledSnap = false
				}
			}
			e.pendingPreSuspendedValid = true
			e.pendingPreSuspended = savedSuspended
			e.pendingPreCompleted = savedCompleted
			e.pendingPreCurrent = savedCurrent
			e.appearEmitted = false
			e.lastFrameAt = ts
			e.appendLearnedTitleCache(learnedCacheEntries, out)
			return
		}
	}

	e.lastFrameAt = ts
	e.appendLearnedTitleCache(learnedCacheEntries, out)

	readyMs := int64(0)
	if anyReady && !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
		readyMs = ts.Sub(e.appearFirstAt).Milliseconds()
	}
	ev := e.buildStateEvent(true, MayhemTriggerAppear, 0, readyMs)
	e.appearEmitted = true
	e.maybeRefreshAbsenceReference(in.View, gate, ts)
	out.StateEvents = append(out.StateEvents, ev)
	if e.allSlotsSettled() {
		out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerAppear, 0, readyMs))
		e.roundObserved = true
		for i := 0; i < e.activeCardCount; i++ {
			e.maybeEmitUnrecognizedSlotDiag(i, false, out)
		}
	}
}

// anySlotTooltipBlocked 判断是否存在任意单槽被 Tooltip 或弹窗遮挡。
func anySlotTooltipBlocked(cardCount int, blocked []bool) bool {
	for i := 0; i < cardCount && i < len(blocked); i++ {
		if blocked[i] {
			return true
		}
	}
	return false
}

// maybeRefreshAbsenceReference 在良好帧（已发布且至少一槽识别成功、无单槽 tooltip 遮挡）按需刷新外框缩小参考。
func (e *MayhemRecognizerEngine) maybeRefreshAbsenceReference(view MayhemPixelView, gate MayhemGateResult, ts time.Time) {
	if !e.appearEmitted || !e.anySlotReady() || !gate.Present {
		return
	}
	if anySlotTooltipBlocked(gate.CardCount, gate.TooltipBlocked) {
		return
	}
	if e.absenceRef.Valid && e.absenceRef.Layout.CardCount == gate.CardCount &&
		!e.absenceRefCapturedAt.IsZero() && ts.Sub(e.absenceRefCapturedAt) < 500*time.Millisecond {
		return
	}
	if ref := CaptureMayhemAbsenceReference(view, gate.Layout); ref.Valid {
		e.absenceRef = ref
		e.absenceRefCapturedAt = ts
	}
}

// emitAbsenceDiag 只在 absence 分类变化时记录一条脱敏诊断事件（含持续毫秒）。
func (e *MayhemRecognizerEngine) emitAbsenceDiag(class string, durMs int64, res *MayhemAbsenceResult, out *MayhemStepOutput) {
	if out == nil {
		return
	}
	payload := map[string]any{
		"class":       class,
		"duration_ms": durMs,
		"round":       e.currentRound,
	}
	if res != nil {
		payload["border_hits"] = res.BorderHits
		payload["border_avail"] = res.BorderAvail
		payload["dark_flat_ratio"] = math.Round(res.DarkFlatRatio*1000) / 1000
		payload["has_dialog_line"] = res.HasDialogLine
	}
	out.DiagEvents = append(out.DiagEvents, MayhemRecognizerDiagEvent{
		Type:    MayhemMsgDiag,
		Event:   "mayhem_absence_classified",
		Payload: payload,
	})
}

// handleAbsenceHold 在已识别活动轮次遇门禁不通过或全槽被挡时判定是否继续保持叠加层显示。
// 返回 true 表示保持当前轮与已发布数据（不发 disappear、不 suspend、不重识别）。
func (e *MayhemRecognizerEngine) handleAbsenceHold(res MayhemAbsenceResult, gatePresent bool, ts time.Time, out *MayhemStepOutput) bool {
	dialogMaxMs := e.engineCfg.DialogCoverMaxHoldMs
	if dialogMaxMs <= 0 {
		dialogMaxMs = 60000
	}
	uncertainMaxMs := e.engineCfg.AbsenceUncertainMaxHoldMs
	if uncertainMaxMs <= 0 {
		uncertainMaxMs = 400
	}
	noDialogMaxMs := e.engineCfg.CardsVisibleNoDialogMaxHoldMs
	if noDialogMaxMs <= 0 {
		noDialogMaxMs = 1500
	}

	effectiveClass := res.Class
	hold := false

	switch res.Class {
	case MayhemAbsenceCardsVisible:
		e.absenceDialogStartedAt = time.Time{}
		e.absenceUncertainStartedAt = time.Time{}
		hasDialogEvidence := res.HasDialogLine || res.DarkFlatRatio >= 0.35
		if !gatePresent && !hasDialogEvidence {
			// 返工 2 时限兜底：无任何弹窗证据且门禁一直不通过的 cardsVisible 超过 1500ms 后按 cardsGone 隐藏。
			if e.absenceNoDialogStartedAt.IsZero() {
				e.absenceNoDialogStartedAt = ts
			}
			if ts.Sub(e.absenceNoDialogStartedAt) <= time.Duration(noDialogMaxMs)*time.Millisecond {
				hold = true
			} else {
				effectiveClass = MayhemAbsenceCardsGone
			}
		} else {
			e.absenceNoDialogStartedAt = time.Time{}
			hold = true
		}
	case MayhemAbsenceDialogCovering:
		if e.absenceDialogStartedAt.IsZero() {
			e.absenceDialogStartedAt = ts
		}
		e.absenceUncertainStartedAt = time.Time{}
		e.absenceNoDialogStartedAt = time.Time{}
		if ts.Sub(e.absenceDialogStartedAt) <= time.Duration(dialogMaxMs)*time.Millisecond {
			hold = true
		} else {
			effectiveClass = MayhemAbsenceCardsGone
		}
	case MayhemAbsenceUncertain:
		if e.absenceUncertainStartedAt.IsZero() {
			e.absenceUncertainStartedAt = ts
		}
		e.absenceNoDialogStartedAt = time.Time{}
		if ts.Sub(e.absenceUncertainStartedAt) <= time.Duration(uncertainMaxMs)*time.Millisecond {
			hold = true
		} else {
			effectiveClass = MayhemAbsenceCardsGone
		}
	default:
		effectiveClass = MayhemAbsenceCardsGone
	}

	if hold {
		if !e.absenceHolding {
			e.absenceHolding = true
			e.absenceHoldStartedAt = ts
		}
		if e.absenceLastClass != effectiveClass {
			durMs := int64(0)
			if !e.absenceHoldStartedAt.IsZero() && ts.After(e.absenceHoldStartedAt) {
				durMs = ts.Sub(e.absenceHoldStartedAt).Milliseconds()
			}
			e.emitAbsenceDiag(string(effectiveClass), durMs, &res, out)
			e.absenceLastClass = effectiveClass
		}
		e.absentStreak = 0
		e.allBlockedStreak = 0
		return true
	}

	if e.absenceHolding || e.absenceLastClass != MayhemAbsenceCardsGone {
		durMs := int64(0)
		if !e.absenceHoldStartedAt.IsZero() && ts.After(e.absenceHoldStartedAt) {
			durMs = ts.Sub(e.absenceHoldStartedAt).Milliseconds()
		}
		if e.absenceLastClass != MayhemAbsenceCardsGone {
			e.emitAbsenceDiag(string(MayhemAbsenceCardsGone), durMs, &res, out)
			e.absenceLastClass = MayhemAbsenceCardsGone
		}
		e.absenceHolding = false
		e.absenceHoldStartedAt = time.Time{}
		// 注意：超时回落时保留 absenceDialogStartedAt / absenceUncertainStartedAt，
		// 避免后续确认帧重新计时导致无限保持；仅在真正恢复正常帧或重置轮次时清零。
	}
	return false
}

// recoverFromAbsenceHold 在弹窗移开、门禁恢复正常时收尾遮挡保持态并记录一次恢复诊断（不重播 appear）。
func (e *MayhemRecognizerEngine) recoverFromAbsenceHold(ts time.Time, out *MayhemStepOutput) {
	if !e.absenceHolding && e.absenceLastClass == "" {
		return
	}
	if e.absenceHolding {
		durMs := int64(0)
		if !e.absenceHoldStartedAt.IsZero() && ts.After(e.absenceHoldStartedAt) {
			durMs = ts.Sub(e.absenceHoldStartedAt).Milliseconds()
		}
		e.emitAbsenceDiag("recovered", durMs, nil, out)
	}
	e.absenceHolding = false
	e.absenceLastClass = ""
	e.absenceHoldStartedAt = time.Time{}
	e.absenceDialogStartedAt = time.Time{}
	e.absenceUncertainStartedAt = time.Time{}
	e.absenceNoDialogStartedAt = time.Time{}
}

func (e *MayhemRecognizerEngine) stepActive(in MayhemFrameInput, gate MayhemGateResult, ts time.Time, startWall time.Time, out *MayhemStepOutput) {
	if !gate.Present {
		// R332 P2 T18：仅在已有一轮识别成功过的活动轮次中，通过纯函数区分「弹窗遮挡」与「卡片真实消失」。
		if e.appearEmitted && e.anySlotReady() && e.absenceRef.Valid {
			absRes := classifyMayhemAbsence(in.View, e.absenceRef.Layout, &e.absenceRef)
			if e.handleAbsenceHold(absRes, false, ts, out) {
				e.lastFrameAt = ts
				return
			}
		}
		e.absentStreak++
		disappearThreshold := mayhemMaxInt(1, e.engineCfg.DisappearConfirmFrames)
		if e.absentStreak >= disappearThreshold {
			if e.allBlockedHidden {
				// R331 T13：整面被挡期间已隐藏叠加层，若面板在遮挡下关闭：
				// - 已展示过：挂起原已识别槽位（未被遮挡帧覆盖），不重复发 disappear；
				// - 未展示过且保留了入场前挂起快照：无损恢复挂起快照与轮次，避免丢快照或永久虚增轮次。
				if e.appearEmitted {
					e.suspendActiveRound()
				} else if e.pendingPreSuspendedValid {
					e.suspended = e.pendingPreSuspended
					e.completedRounds = e.pendingPreCompleted
					e.currentRound = e.pendingPreCurrent
				}
				e.resetRoundOnly()
				return
			}
			if e.appearEmitted {
				e.flushUnrecognizedSlotDiags(out)
				if !e.roundObserved {
					out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
				}
				// 卡片消失但尚未确认已选择时仅挂起当前轮，严禁在此递增 completedRounds。
				e.suspendActiveRound()
				out.StateEvents = append(out.StateEvents, e.emitDisappearState())
			} else if e.pendingPreSuspendedValid {
				// 淡入暂缓或入场复核尚未发射 appear 即消失：无损恢复入场前挂起快照与轮次。
				e.suspended = e.pendingPreSuspended
				e.completedRounds = e.pendingPreCompleted
				e.currentRound = e.pendingPreCurrent
			} else {
				e.suspendActiveRound()
			}
			e.resetRoundOnly()
		}
		return
	}
	e.absentStreak = 0
	if !e.appearEmitted {
		e.appearFrames++
	}
	e.activeGameRect = in.GameRect
	if gate.Rarity != MayhemRarityUnknown && e.activeRarity == MayhemRarityUnknown {
		e.activeRarity = gate.Rarity
	}

	// 若活跃期间槽数发生变化（如 3 卡与 4 卡之间直接切换），若此前已向下游推过 appear，
	// 须先挂起旧轮并补发 emitDisappearState()，再清空旧布局槽位追踪快照并以新卡组重入。
	if gate.CardCount != e.activeCardCount {
		if e.appearEmitted {
			e.flushUnrecognizedSlotDiags(out)
			if !e.roundObserved {
				out.DiagEvents = append(out.DiagEvents, e.buildRoundDiagEvent(MayhemTriggerDisappear, 0, 0))
			}
			e.suspendActiveRound()
			out.StateEvents = append(out.StateEvents, e.emitDisappearState())
		} else if e.pendingPreSuspendedValid {
			e.suspended = e.pendingPreSuspended
			e.completedRounds = e.pendingPreCompleted
			e.currentRound = e.pendingPreCurrent
		}
		e.resetRoundOnly()
		e.appearFirstAt = ts
		e.enterActive(in, gate, ts, out)
		return
	}

	// R331 T13 / R332 P2 T18：活跃期全部槽同时 TooltipBlocked（例如游戏设置页盖住整面）：
	// - 未显示过且已加载词典且无任何已就绪槽 -> 静默不下发叠加层（绝不弹未识别），面板关闭后再走正常 enterActive 识别；
	// - 已显示且已识别过 -> 调用 classifyMayhemAbsence：若仍见卡片边框或被弹窗盖住，保持当前轮与已发布数据继续显示，
	//   不发 disappear、不重识别、不改槽；弹窗关闭后直接延续不重播 appear。
	if !e.pendingRoundCheck && e.matcher != nil && e.matcher.CatalogSize() > 0 && allSlotsTooltipBlocked(e.activeCardCount, gate.TooltipBlocked) {
		e.allBlockedStreak++
		if !e.appearEmitted {
			if !e.anySlotReady() {
				e.allBlockedHidden = true
				e.lastFrameAt = ts
				return
			}
		} else {
			if e.anySlotReady() {
				refLayout := gate.Layout
				if e.absenceRef.Valid {
					refLayout = e.absenceRef.Layout
				}
				absRes := classifyMayhemAbsence(in.View, refLayout, &e.absenceRef)
				if e.handleAbsenceHold(absRes, true, ts, out) {
					e.lastFrameAt = ts
					return
				}
			}
			hideThreshold := mayhemMaxInt(1, e.engineCfg.DisappearConfirmFrames)
			if !e.allBlockedHidden && e.allBlockedStreak >= hideThreshold {
				e.allBlockedHidden = true
				out.StateEvents = append(out.StateEvents, e.emitDisappearState())
			}
			if e.allBlockedHidden {
				e.lastFrameAt = ts
				return
			}
		}
	} else {
		e.allBlockedStreak = 0
		if e.absenceHolding || e.absenceLastClass != "" {
			e.recoverFromAbsenceHold(ts, out)
		}
		if e.allBlockedHidden {
			e.allBlockedHidden = false
			if !e.appearEmitted {
				if e.pendingPreSuspendedValid {
					e.suspended = e.pendingPreSuspended
					e.completedRounds = e.pendingPreCompleted
					e.currentRound = e.pendingPreCurrent
					e.pendingPreSuspendedValid = false
				}
				e.appearFirstAt = ts
				e.enterActive(in, gate, ts, out)
				return
			}
			// 面板关闭恢复：刷新帧差基线避免首帧误判重随，并立即补发 appear 恢复原卡数据。
			e.snapshotSlotThumbs(in.View, gate.Layout, gate.TooltipBlocked)
			e.lastFrameAt = ts
			out.StateEvents = append(out.StateEvents, e.buildStateEvent(true, MayhemTriggerAppear, 0, 0))
			return
		}
		e.maybeRefreshAbsenceReference(in.View, gate, ts)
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
	// 必须在 pendingRoundCheck 分支（可能调用 clearPendingRoundCheck）之前采样入场前回滚快照，
	// 确保复核落定当帧或首帧淡入停稳当帧若判为属性锻造器页，能无损回滚 completedRounds 与 suspended。
	savedPendingPreValid := e.pendingPreSuspendedValid
	savedPendingPreSuspended := e.pendingPreSuspended
	savedPendingPreCompleted := e.pendingPreCompleted
	savedPendingPreCurrent := e.pendingPreCurrent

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

		if !tr.rerolling && tr.state.Status != MayhemSlotStatusLoading && (tr.lockLevel == mayhemSlotLockNone || (wasPendingThisFrame && !e.appearEmitted)) {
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
			decision, slotMatched, slotDefinitelyChanged := e.classifySuspendedResume(gate, &curIcons, &curIconOK, &curFPs, &curStable, nil)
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
						restored.TooltipBlocked = false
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
						tr.restoreLockFromSuspended(prev, snapIcon, snapIconOK, tr.lastTitleFP)
						tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
						restoredInPending[i] = true
						updatedAny = true
					} else if !slotMatched[i] && tr.state.Status != MayhemSlotStatusLoading {
						// 2/3 匹配中明确变化或原非 ready 的槽重设为 loading 以重新识别清晰卡面。
						tr.clearSlotLock()
						tr.markLoading(i, tooltipBlk[i], ts, "resume_changed_loading")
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
				e.recordAdvancedFromSuspendedRound(e.suspended)
				e.completedRounds++
				e.currentRound = e.completedRounds + 1
				e.suspended = mayhemSuspendedRound{}
				e.clearPendingRoundCheck()
				updatedAny = true
				for i := 0; i < e.activeCardCount; i++ {
					tr := &e.slots[i]
					tr.clearSlotLock()
					tr.markLoading(i, tooltipBlk[i], ts, "advance_loading")
					tr.rerolling = false
					tr.steadySnapStreak = 0
					tr.unknownRetries = 0
					tr.unknownMicroBurstUsed = false
					tr.lastRetryAt = time.Time{}
					tr.binarizedTried = false
					tr.binarizedTriedFP = MayhemTitleFingerprint{}
					tr.lastOCRBinarized = false
					tr.resetSlotDiag()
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
						// 与延迟 resume 保持一致：只要未重随且未明确变化，无条件恢复原挂起合法 ready，
						// 同时修复灰区首帧退化为 unknown 或误识为错误 ready ID 的情况。
						if prev.state.Status == MayhemSlotStatusReady && prev.state.AugmentID >= mayhemMinAugmentID &&
							!slotDefinitelyChanged[i] {
							restored := prev.state
							restored.Slot = i
							restored.ElapsedMs = 0
							restored.TooltipBlocked = false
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
							tr.restoreLockFromSuspended(prev, snapIcon, snapIconOK, tr.lastTitleFP)
							tr.captureSettledSnapshot(snapIcon, snapIconOK, snapTitle, snapTitleOK)
							restoredInPending[i] = true
						}
					}
					e.suspended = mayhemSuspendedRound{}
					e.clearPendingRoundCheck()
				} else {
					// 区分「仍有 loading 淡入动画帧」与「全槽已停稳但处于灰区」：
					// R328 T40：全槽停稳灰区缩到 <=2 帧且 <=180ms 快速收敛，1000ms 等待只给 loading 动画帧。
					isLoadingAnimFrame := false
					allCurStable := e.activeCardCount > 0
					for i := 0; i < e.activeCardCount; i++ {
						if e.slots[i].state.Status == MayhemSlotStatusLoading && !curStable[i] {
							isLoadingAnimFrame = true
						}
						if !curStable[i] || e.slots[i].rerolling || e.slots[i].state.Status == MayhemSlotStatusLoading {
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
							// 仍有槽位处于 loading 或画面正在切换过渡（!allCurStable）时，不得用短灰区窗口强行超时，
							// 避免新一轮清晰卡刚切入的第 1 帧被提前清掉 suspended 吞掉第 2 轮。
							if elapsed >= mayhemPendingRoundCheckMaxWindow {
								timedOut = true
							}
						}
					}
					if timedOut {
						e.suspended = mayhemSuspendedRound{}
						e.clearPendingRoundCheck()
						// 超时落定后为已识别出合法 Ready 的槽补齐 D17 锁定状态。
						for i := 0; i < e.activeCardCount; i++ {
							tr := &e.slots[i]
							if tr.lockLevel == mayhemSlotLockNone && tr.state.Status == MayhemSlotStatusReady && tr.state.AugmentID >= mayhemMinAugmentID {
								lvl := mayhemSlotLockSoft
								if tr.state.Method == MayhemMethodOCR || tr.state.Method == MayhemMethodCache {
									lvl = mayhemSlotLockHard
								}
								tr.applySlotLock(lvl, curIcons[i], curIconOK[i], tr.lastTitleFP)
							}
						}
						updatedAny = true
					}
				}
			}
		}
	}

	type shadowSwapCandidate struct {
		valid               bool
		rec                 MayhemSlotRecognitionResult
		lockLevel           mayhemSlotLockLevel
		softVerifyOCRCalled bool
		elapsedMs           int64
	}
	var shadowSwaps [4]shadowSwapCandidate
	var shadowSignals [4]mayhemSlotPageSignal
	shadowSwappedCount := 0
	shadowEvalCount := 0
	hadReadyBeforeStep := e.anySlotReady()
	anyForgeHitThisFrame := false
	var slotIconDiverged [4]bool
	var slotTitleDiverged [4]bool
	var slotDiverged [4]bool
	divergedCount := 0

	// 预计算全部已锁槽本帧的偏离状态：
	// 1) 用于区分单槽真重随（divergedCount == 1）与多槽遮挡/可见期换轮（divergedCount >= 2）；
	// 2) 用于影子识别 excludeIDs 仅排除未偏离的已锁槽，避免可见期新一轮误排除邻槽旧卡；
	// 3) 可见期 >=2 槽同时偏离且门禁给出有效新稀有度时，影子识别直接采用新稀有度以支持跨稀有度换轮。
	if !e.pendingRoundCheck {
		for i := 0; i < e.activeCardCount; i++ {
			if restoredInPending[i] {
				continue
			}
			tr := &e.slots[i]
			if tr.lockLevel == mayhemSlotLockNone {
				continue
			}
			if zncc, ok := tr.iconZNCCAgainstLocked(curIcons[i], curIconOK[i]); ok && zncc < mayhemHardLockRerollZNCCMax {
				slotIconDiverged[i] = true
			}
			if !slotIconDiverged[i] && !tooltipBlk[i] && slotPassed[i] && curStable[i] && tr.lockedTitleFP.Valid {
				// 稳态帧快筛：若当前标题 16x8 缩略图与已校验一致的锁定标题缩略图均差 <= 1.0，跳过冗余全像素 dHash 计算。
				if !(tr.hasVerifiedTitleThumb && curTitleOK[i] && thumbNearIdentical128(&tr.verifiedTitleThumb, &curTitles[i])) {
					fp := curFPs[i]
					if !fp.Valid {
						fp = ComputeMayhemTitleFingerprint(in.View, gate.Layout.Slots[i].TitleRect)
						curFPs[i] = fp
					}
					if fp.Valid {
						if MayhemTitleFingerprintDistance(tr.lockedTitleFP, fp) >= e.engineCfg.RerollTitleHamming {
							slotTitleDiverged[i] = true
						} else if curTitleOK[i] {
							tr.verifiedTitleThumb = curTitles[i]
							tr.hasVerifiedTitleThumb = true
						}
					}
				}
			}
			if slotIconDiverged[i] || slotTitleDiverged[i] {
				slotDiverged[i] = true
				divergedCount++
			}
		}
	}
	shadowRarity := e.activeRarity
	if divergedCount >= 2 && gate.Rarity != MayhemRarityUnknown {
		shadowRarity = gate.Rarity
	}

	frameBinarizedCalls := 0
	frameOCRCalls := 0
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

		// 0. D17 按槽位记忆保护：已软锁/硬锁槽位绝不因遮挡、悬停放大、设置面板或 MAD 波动清成 loading/unknown；
		// 仅在相对锁定时外观连续 >=2 帧显著偏离（ZNCC < 0.78 或清晰稳态标题汉明距达标）且影子识别出不同有效 ID 时原子替换；
		// 若确认单槽真重随但因 OCR 失败/遮挡暂无法识出新卡，退出旧锁转单槽 loading/重试，绝不退回旧卡冒充新卡。
		if tr.lockLevel != mayhemSlotLockNone && !e.pendingRoundCheck {
			diverged := slotDiverged[i]
			if diverged {
				tr.rerollDivergeStreak++
				if tr.rerollDivergeStreak == 1 {
					tr.rerollStartedAt = ts
					tr.stabilizedAt = time.Time{}
				}
				if tr.prevTooltipBlk && !tBlk {
					// 标题遮挡刚解除：重置影子静态重试计数与退避，立即补试识别。
					tr.shadowStaticTries = 0
					tr.lastShadowRetryAt = time.Time{}
				}
				if curStable[i] {
					if tr.stabilizedAt.IsZero() {
						if !e.lastFrameAt.IsZero() && ts.After(e.lastFrameAt) {
							tr.stabilizedAt = e.lastFrameAt
						} else {
							tr.stabilizedAt = ts
						}
					}
					if tr.rerollDivergeStreak >= mayhemHardLockRerollDivergeFrames {
						sameStaticThumb := tr.hasShadowThumb && iconOK &&
							thumbMAD256(&tr.lastShadowIconThumb, &iconThumb) < 2.0 &&
							(!titleOK || thumbMAD128(&tr.lastShadowTitleThumb, &titleThumb) < 2.0)
						if !sameStaticThumb {
							tr.shadowStaticTries = 0
						}
						backoff := mayhemHardLockShadowRetryBackoff(tr.shadowStaticTries)
						if backoff < mayhemHardLockShadowRetryInterval {
							backoff = mayhemHardLockShadowRetryInterval
						}
						intervalElapsed := tr.lastShadowRetryAt.IsZero() || ts.Sub(tr.lastShadowRetryAt) >= backoff
						allowRetry := (!sameStaticThumb || tr.shadowStaticTries < mayhemHardLockShadowMaxStaticTries) &&
							(intervalElapsed || iconMAD > 5.0 || tr.lastShadowRetryAt.IsZero())
						if allowRetry {
							tr.lastShadowRetryAt = ts
							if iconOK {
								tr.lastShadowIconThumb = iconThumb
								tr.hasShadowThumb = true
							}
							if titleOK {
								tr.lastShadowTitleThumb = titleThumb
							}
							if !tBlk {
								// 标题被遮挡时不消耗静态重试上限，待遮挡移开后仍可重试。
								tr.shadowStaticTries++
							}

							// 仅排除未偏离的其他已锁定槽占用的 ID，避免可见期新一轮把邻槽旧卡误排除。
							var excludeIDs []int64
							for j := 0; j < e.activeCardCount; j++ {
								if j == i || slotDiverged[j] {
									continue
								}
								if e.slots[j].lockLevel != mayhemSlotLockNone && e.slots[j].state.AugmentID >= mayhemMinAugmentID {
									excludeIDs = append(excludeIDs, e.slots[j].state.AugmentID)
								}
							}
							ocrStrategy := mayhemOCRStrategyRawOnly
							if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
								ocrStrategy = mayhemOCRStrategyRawThenBinarized
							}
							t0 := e.now()
							var (
								candRec             MayhemSlotRecognitionResult
								candLock            mayhemSlotLockLevel
								binCalled           bool
								softVerifyOCRCalled bool
							)
							if slotTitleDiverged[i] && !slotIconDiverged[i] && !tBlk {
								// 图标未变但无遮挡稳态标题指纹已显著偏离（共享图标或同图缺图卡单槽重随）：
								// 必须跳过第 1 层图标匹配，直接走严格标题缓存/OCR 裁决，避免图标层把原锁定卡原样短路返回。
								candRec = e.matcher.recognizeSlotByTitleOnly(in.View, slotLayout, shadowRarity, false, e.titleCache, e.ocr, ocrStrategy, 0, excludeIDs)
								binCalled = candRec.BinarizedCalled
								if candRec.Status == MayhemSlotStatusReady && candRec.AugmentID >= mayhemMinAugmentID {
									candLock = mayhemSlotLockHard
								}
							} else {
								candRec, candLock, binCalled, softVerifyOCRCalled = e.evaluateSlotCandidate(in.View, slotLayout, mayhemSlotEvalOpts{
									rarity:                   shadowRarity,
									tooltipBlk:               tBlk,
									ocrStrategy:              ocrStrategy,
									excludeIDs:               excludeIDs,
									allowSyncSoftVerifyOCR:   frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame,
									allowUnknownHexForceSync: true,
								})
							}
							candDur := e.now().Sub(t0)
							if candDur < 0 {
								candDur = 0
							}
							if binCalled {
								frameBinarizedCalls++
							}
							frameOCRCalls += candRec.OCRCalls
							shadowEvalCount++
							if candRec.ForgeTitleHit {
								anyForgeHitThisFrame = true
							}
							if candRec.LearnedTitleCache != nil {
								learnedCacheEntries = append(learnedCacheEntries, *candRec.LearnedTitleCache)
							}
							// 影子换卡高置信门槛：
							// - 全池无缺图风险唯一命中（>=0.78）直接硬锁换卡；
							// - 全池唯一高分但存在缺图风险（IconFullPoolRawUnique && >=0.85）先 SoftLock 原子换卡，再由后续帧单槽异步 OCR 复核；
							// - 防止设置面板半透明低分遮挡误命中其他模板导致错换。
							hasOCR := e.ocr != nil && e.ocr.Available()
							highConfIconSwap := candRec.Method == MayhemMethodIcon &&
								((candRec.IconFullPoolUnique && candRec.Confidence >= 0.78) ||
									(candRec.IconFullPoolRawUnique && candRec.Confidence >= 0.85) ||
									(!hasOCR && !tBlk && passed && candRec.IconFullPoolMargin >= e.matcher.cfg.IconUniqueMinMargin && candRec.Confidence >= 0.84))
							qualifiedSwap := candRec.Status == MayhemSlotStatusReady &&
								candRec.AugmentID >= mayhemMinAugmentID &&
								candRec.AugmentID != tr.state.AugmentID &&
								(candRec.Method == MayhemMethodOCR || candRec.Method == MayhemMethodCache || highConfIconSwap)
							shadowReady := qualifiedSwap || (candRec.Status == MayhemSlotStatusReady && candRec.AugmentID >= mayhemMinAugmentID && candRec.AugmentID == tr.state.AugmentID)
							shadowSignals[i] = mayhemSlotPageSignal{
								Evaluated:        true,
								TooltipBlocked:   tBlk,
								Ready:            shadowReady,
								TitleVerified:    shadowReady && (candRec.Method == MayhemMethodOCR || candRec.Method == MayhemMethodCache),
								ForgeTitleHit:    candRec.ForgeTitleHit,
								OCRNonEmpty:      candRec.OCRNonEmpty,
								BinarizedTried:   candRec.BinarizedTried,
								IconBestScore:    candRec.IconBestScore,
								HasIconBestScore: candRec.IconBestScore > 0,
							}
							if qualifiedSwap {
								shadowSwaps[i] = shadowSwapCandidate{
									valid:               true,
									rec:                 candRec,
									lockLevel:           candLock,
									softVerifyOCRCalled: softVerifyOCRCalled,
									elapsedMs:           candDur.Milliseconds(),
								}
								shadowSwappedCount++
							} else if candRec.Status == MayhemSlotStatusReady && candRec.AugmentID == tr.state.AugmentID {
								// 影子识别再次确认为原锁定卡本身（如画质/标题微小抖动误触发偏离）：保持原锁不退锁。
								tr.rerollDivergeStreak = 0
								tr.shadowStaticTries = 0
							} else if divergedCount == 1 && !multiSlotSurge && passed && (!tBlk || candRec.IconBestScore >= 0.70) {
								// 单槽真重随（其余槽仍紧锁原卡、本槽门禁通过且已连续偏离停稳），但因 OCR 失败/共享图标碰撞或临时标题遮挡未能产出新 ID：
								// 退出旧卡锁定转为单槽 loading 并交由未锁槽重试/遮挡解除自动补识链路接管，绝不继续用旧卡冒充新卡。
								// 若是由同图标仅标题偏离触发的退锁，置 skipIconOnce 防止未锁稳态路径经图标层短暂回锁旧卡。
								tr.clearSlotLock()
								tr.skipIconOnce = slotTitleDiverged[i] && !slotIconDiverged[i]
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
								tr.resetSlotDiag()
								tr.lastTitleFP = MayhemTitleFingerprint{}
								tr.markLoading(i, tBlk, ts, "reroll_loading")
								clearedAny = true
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
							}
						}
					}
				} else {
					tr.stabilizedAt = time.Time{}
				}
				tr.steadySnapStreak = 0
			} else {
				tr.rerollDivergeStreak = 0
				tr.rerollStartedAt = time.Time{}
				tr.stabilizedAt = time.Time{}
				tr.shadowStaticTries = 0
				tr.hasShadowThumb = false

				// 若槽位在标题遮挡下靠图标硬锁/软锁（lockedTitleFP 尚未记录），在首次无遮挡稳态帧补录标题指纹，
				// 确保后续单槽重随为共享图标的新卡时可通过标题指纹汉明距及时感知换卡。
				if !tBlk && passed && curStable[i] && !multiSlotSurge && !tr.lockedTitleFP.Valid {
					fp := curFPs[i]
					if !fp.Valid {
						fp = ComputeMayhemTitleFingerprint(in.View, slotLayout.TitleRect)
						curFPs[i] = fp
					}
					if fp.Valid {
						tr.lockedTitleFP = fp
						tr.lastTitleFP = fp
						if titleOK {
							tr.verifiedTitleThumb = titleThumb
							tr.hasVerifiedTitleThumb = true
						}
					}
				}

				if tr.prevTooltipBlk && !tBlk {
					// 标题遮挡解除时重置软锁复核退避，确保遮挡期软锁槽在解除首帧即可复核。
					tr.softVerifyTries = 0
					tr.lastSoftVerifyAt = time.Time{}
				}

				// 软锁槽在无遮挡稳态帧按单槽异步 OCR 预算自动走标题缓存/OCR 复核，复核成功即升级为硬锁（如纠偏缺图标同图卡 1391->3081）。
				if tr.lockLevel == mayhemSlotLockSoft && !tBlk && curStable[i] && !multiSlotSurge &&
					(e.titleCache != nil || (e.ocr != nil && e.ocr.Available())) && tr.softVerifyTries < 3 {
					verifyInterval := e.engineCfg.UnknownRetryInterval
					if verifyInterval <= 0 {
						verifyInterval = 250 * time.Millisecond
					}
					if tr.lastSoftVerifyAt.IsZero() || ts.Sub(tr.lastSoftVerifyAt) >= verifyInterval {
						var excludeIDs []int64
						for j := 0; j < e.activeCardCount; j++ {
							if j != i && e.slots[j].lockLevel == mayhemSlotLockHard && e.slots[j].state.AugmentID >= mayhemMinAugmentID {
								excludeIDs = append(excludeIDs, e.slots[j].state.AugmentID)
							}
						}
						// 先做零 OCR 的严格标题缓存查表；未命中时仅在本帧单槽异步 OCR 预算内触发 OCR。
						var titleRec MayhemSlotRecognitionResult
						didVerifyAttempt := false
						if e.titleCache != nil {
							titleRec = e.matcher.recognizeSlotByTitleOnly(in.View, slotLayout, e.activeRarity, false, e.titleCache, nil, mayhemOCRStrategyRawOnly, tr.state.AugmentID, excludeIDs)
						}
						if titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID {
							didVerifyAttempt = true
						} else if e.ocr != nil && e.ocr.Available() && frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame {
							ocrStrategy := mayhemOCRStrategyRawOnly
							if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
								ocrStrategy = mayhemOCRStrategyRawThenBinarized
							}
							titleRec = e.matcher.recognizeSlotByTitleOnly(in.View, slotLayout, e.activeRarity, false, e.titleCache, e.ocr, ocrStrategy, tr.state.AugmentID, excludeIDs)
							frameOCRCalls += titleRec.OCRCalls
							if titleRec.BinarizedCalled {
								frameBinarizedCalls++
							}
							didVerifyAttempt = true
						}
						if didVerifyAttempt {
							tr.lastSoftVerifyAt = ts
							tr.softVerifyTries++
							if titleRec.OCRNonEmpty {
								tr.lastOCRNonEmpty = true
							}
							if titleRec.ForgeTitleHit {
								tr.lastForgeTitleHit = true
								anyForgeHitThisFrame = true
								// 软锁异步复核读出锻造器/碎片卡名：立刻清掉错误软锁以便整页分类拦截。
								tr.clearSlotLock()
								tr.state.Status = MayhemSlotStatusUnknown
								tr.state.AugmentID = 0
								tr.state.Method = MayhemMethodUnknown
								tr.state.Confidence = 0
							}
							if titleRec.LearnedTitleCache != nil {
								learnedCacheEntries = append(learnedCacheEntries, *titleRec.LearnedTitleCache)
							}
							if !titleRec.ForgeTitleHit && titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID {
								changedID := titleRec.AugmentID != tr.state.AugmentID
								tr.state.AugmentID = titleRec.AugmentID
								tr.state.Method = titleRec.Method
								tr.state.Confidence = titleRec.Confidence
								tr.state.TooltipBlocked = false
								if titleRec.TitleFP.Valid {
									tr.lastTitleFP = titleRec.TitleFP
								}
								tr.applySlotLock(mayhemSlotLockHard, iconThumb, iconOK, tr.lastTitleFP)
								tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
								e.metrics.RecordHit(titleRec.Method)
								if changedID {
									updatedAny = true
									resolvedReady = true
								}
							}
						}
					}
				}

				if !multiSlotSurge && curStable[i] {
					tr.steadySnapStreak++
					if tr.steadySnapStreak >= mayhemSettledSnapStableFrames && !slotDarkening[i] && !panelDarkening {
						tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
					}
				} else {
					tr.steadySnapStreak = 0
				}
			}
		} else if !tr.rerolling && tr.state.Status != MayhemSlotStatusLoading {
			// 1. 未锁稳定槽位：检测单槽刷新（浓烟爆发或标题突变），同一帧立刻清旧（≤0.1s 硬指标）。
			if !multiSlotSurge && slotWillReroll[i] {
				if e.appearEmitted && tr.state.Status == MayhemSlotStatusUnknown {
					e.maybeEmitUnrecognizedSlotDiag(i, true, out)
				}
				tr.clearSlotLock()
				tr.skipIconOnce = false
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
				tr.resetSlotDiag()
				tr.lastTitleFP = MayhemTitleFingerprint{}
				tr.markLoading(i, tBlk, ts, "reroll_loading")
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
				if tr.skipIconOnce && iconMAD > e.engineCfg.StableIconMAD {
					tr.skipIconOnce = false
				}
				learned, binCalled, ocrCalls := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, false, iconThumb, iconOK, ts, ocrStrategy, !e.pendingRoundCheck, frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame, tr.skipIconOnce)
				if binCalled {
					frameBinarizedCalls++
				}
				frameOCRCalls += ocrCalls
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
					if _, hasProf := e.ocr.(MayhemProfiledTitleOCR); hasProf {
						// 支持多参数预处理重试时，跨帧重试依次轮换不同预处理参数，持续提升短标题召回。
						retryStrategy = mayhemOCRStrategyBinarizedOnly
					} else if _, hasBin := e.ocr.(MayhemBinarizedTitleOCR); hasBin {
						// 尚未无报错完成二值化或标题指纹明显变化时优先补试 BinarizedOnly；
						// 静止帧已无报错跑过二值化时按奇偶交替使用 RawOnly / BinarizedOnly，避免永久放弃二值化。
						if fpChanged || !tr.lastOCRBinarized {
							retryStrategy = mayhemOCRStrategyBinarizedOnly
						} else {
							retryStrategy = mayhemOCRStrategyRawOnly
						}
					}
					if tr.skipIconOnce && iconMAD > e.engineCfg.StableIconMAD {
						tr.skipIconOnce = false
					}
					learned, binCalled, ocrCalls := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, false, iconThumb, iconOK, ts, retryStrategy, !e.pendingRoundCheck, frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame, tr.skipIconOnce)
					if binCalled {
						frameBinarizedCalls++
					}
					frameOCRCalls += ocrCalls
					if learned != nil {
						learnedCacheEntries = append(learnedCacheEntries, *learned)
					}
					if tr.state.Status == MayhemSlotStatusReady {
						resolvedReady = true
						updatedAny = true
						tr.steadySnapStreak = 0
						tr.captureSettledSnapshot(iconThumb, iconOK, titleThumb, titleOK)
					} else if e.appearEmitted {
						e.maybeEmitUnrecognizedSlotDiag(i, false, out)
					}
				} else if e.appearEmitted && tr.state.Status == MayhemSlotStatusUnknown {
					e.maybeEmitUnrecognizedSlotDiag(i, false, out)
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
			// 2. 正在刷新/加载中的槽位：判定动画停稳，连续稳态后只重识该槽（≤0.25s 出新）；
			// 若因卡面特效/徽标闪烁导致长时间无法停稳，达到 LoadingMaxDuration（默认 1.5s）后强制执行一次最终落地，
			// 有高置信结果则落地 ready，否则落地 unknown，杜绝无限 loading。
			if tr.loadingStartedAt.IsZero() {
				tr.loadingStartedAt = ts
			}
			loadingMaxDur := e.engineCfg.LoadingMaxDuration
			if loadingMaxDur <= 0 {
				loadingMaxDur = mayhemDefaultSlotLoadingMaxDuration
			}
			loadingTimedOut := !ts.Before(tr.loadingStartedAt) && ts.Sub(tr.loadingStartedAt) >= loadingMaxDur

			isSteady := passed && iconOK && iconMAD <= e.engineCfg.StableIconMAD && (tBlk || tr.prevTooltipBlk || !titleOK || titleMAD <= e.engineCfg.StableTitleMAD)
			if isSteady {
				if tr.stableStreak == 0 {
					tr.stabilizedAt = ts
				}
				tr.stableStreak++
			} else {
				tr.stableStreak = 0
				tr.stabilizedAt = time.Time{}
			}
			needStableFrames := e.engineCfg.RerollStableFrames
			if !tr.rerolling && !e.appearEmitted && !e.pendingRoundCheck {
				// 入场首帧淡入全 loading 暂缓期：isSteady 表明当前帧与上一帧已连续 2 帧一致停稳，
				// 无需套用单槽重随烟雾的 2 次稳态计数（3 帧），停稳当帧立即识别并分类，确保真海克斯出现不晚于改前。
				needStableFrames = 1
			}
			if (isSteady && tr.stableStreak >= needStableFrames) || loadingTimedOut {
				ocrStrategy := mayhemOCRStrategyRawOnly
				if frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
					ocrStrategy = mayhemOCRStrategyRawThenBinarized
				}
				if tr.skipIconOnce && iconMAD > e.engineCfg.StableIconMAD {
					tr.skipIconOnce = false
				}
				var tSlot time.Time
				if !e.appearEmitted {
					tSlot = e.now()
				}
				learned, binCalled, ocrCalls := e.recognizeAndUpdateSlotWithStrategy(i, in.View, slotLayout, tBlk, iconThumb, iconOK, ts, ocrStrategy, !e.pendingRoundCheck, frameOCRCalls < mayhemMaxSoftVerifyOCRPerFrame, tr.skipIconOnce)
				if !e.appearEmitted && ocrCalls > 0 {
					if slotDur := e.now().Sub(tSlot); slotDur > 0 {
						e.appearOCRTotalMs += slotDur.Milliseconds()
					}
				}
				if binCalled {
					frameBinarizedCalls++
				}
				frameOCRCalls += ocrCalls
				if learned != nil {
					learnedCacheEntries = append(learnedCacheEntries, *learned)
				}
				// 超时强制落地安全门：若超时触发且未能拿到高置信合法结果，明确落地为 unknown，绝不继续悬停 loading。
				if loadingTimedOut && !(isSteady && tr.stableStreak >= needStableFrames) {
					if tr.state.Status == MayhemSlotStatusReady && tr.state.AugmentID >= mayhemMinAugmentID && tr.state.Confidence >= mayhemInGameGuardMinConfidence {
						tr.lastReason = "loading_timeout_ready"
					} else {
						tr.clearSlotLock()
						tr.state = MayhemRecognizerSlotState{
							Slot:           i,
							Status:         MayhemSlotStatusUnknown,
							AugmentID:      0,
							Method:         MayhemMethodUnknown,
							Confidence:     0,
							ElapsedMs:      tr.state.ElapsedMs,
							TooltipBlocked: tBlk,
						}
						tr.lastReason = "loading_timeout_unknown"
					}
				}
				tr.loadingStartedAt = time.Time{}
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

	// 活跃海克斯页无空屏直接切入属性锻造器页检测：
	// 当 >=2 个已锁槽偏离且影子识别已产出评估时，必须在提交 shadowSwaps 写入 D17 记忆前完成整页锻造器裁决，
	// 防止单槽图标撞图绕过拦截污染 D17 按格位记忆、挂起快照并向前端推送假卡。
	shadowSubTagVerified := false
	if !e.pendingRoundCheck && divergedCount >= 2 && shadowEvalCount > 0 {
		shadowDisable3a, shadowLimit3a := e.subTagProbe3aControl(ts, frameOCRCalls, true, true)
		shadowCls := classifyMayhemPage(mayhemPageClassifyInput{
			View:                 in.View,
			Gate:                 gate,
			Rarity:               shadowRarity,
			CatalogLoaded:        e.matcher != nil && e.matcher.CatalogSize() > 0,
			AlreadyVerifiedAug:   false,
			DisableSubTagProbe3a: shadowDisable3a,
			SubTagProbe3aLimit:   shadowLimit3a,
			OCR:                  e.ocr,
			Matcher:              e.matcher,
			Slots:                shadowSignals,
		})
		e.recordSubTagProbe3a(shadowCls, ts, &frameOCRCalls)
		if shadowCls.Page == MayhemPageForge {
			if hadReadyBeforeStep {
				e.suspendActiveRound()
			}
			e.enterForgeSuppressed(in.View, gate, shadowCls, out)
			e.lastFrameAt = ts
			return
		}
		shadowSubTagVerified = shadowCls.SubTagCheckedNonForge
	}

	// 原子提交已锁定槽的影子重识别换卡结果：
	// - 1 槽换新：单槽重随，只更新该槽，不经过 loading/unknown 回退；
	// - >=2 槽同帧换新：可见期直接进入新一轮（按 D11 递增轮次并清挂起），其他偏离未换新槽清锁待补识。
	if shadowSwappedCount > 0 {
		if shadowSwappedCount >= 2 {
			if e.appearEmitted {
				e.flushUnrecognizedSlotDiags(out)
			}
			e.completedRounds++
			e.currentRound = e.completedRounds + 1
			if gate.Rarity != MayhemRarityUnknown {
				e.activeRarity = gate.Rarity
			}
			e.suspended = mayhemSuspendedRound{}
			e.clearPendingRoundCheck()
			e.roundObserved = false
			e.activeSubTagVerified = shadowSubTagVerified
			e.activeSubTagProbeTries = 0
			e.lastSubTagProbeAt = time.Time{}
			// R332 T18 返工：可见期直接换轮那一刻立即作废旧参考并清零兜底计时；
			// 仅当无任何单槽 tooltip 遮挡时立即重采，有任一单槽遮挡时留待下一无遮挡帧再采。
			e.absenceRef = MayhemAbsenceReference{}
			e.absenceRefCapturedAt = time.Time{}
			e.absenceNoDialogStartedAt = time.Time{}
			if gate.Present && !anySlotTooltipBlocked(gate.CardCount, gate.TooltipBlocked) {
				if ref := CaptureMayhemAbsenceReference(in.View, gate.Layout); ref.Valid {
					e.absenceRef = ref
					e.absenceRefCapturedAt = ts
				}
			}
		}
		for i := 0; i < e.activeCardCount; i++ {
			tr := &e.slots[i]
			if shadowSwaps[i].valid {
				sw := shadowSwaps[i]
				tr.state = MayhemRecognizerSlotState{
					Slot:           i,
					Status:         sw.rec.Status,
					AugmentID:      sw.rec.AugmentID,
					Method:         sw.rec.Method,
					Confidence:     sw.rec.Confidence,
					ElapsedMs:      sw.elapsedMs,
					TooltipBlocked: false,
				}
				if sw.rec.TitleFP.Valid {
					tr.lastTitleFP = sw.rec.TitleFP
				}
				tr.applySlotLock(sw.lockLevel, curIcons[i], curIconOK[i], tr.lastTitleFP)
				if sw.lockLevel == mayhemSlotLockSoft {
					tr.softVerifyTries = 0
					if sw.softVerifyOCRCalled || sw.rec.OCRCalls > 0 {
						tr.lastSoftVerifyAt = ts
					} else {
						tr.lastSoftVerifyAt = time.Time{}
					}
				}
				tr.rerolling = false
				tr.steadySnapStreak = 0
				tr.unknownRetries = 0
				tr.unknownMicroBurstUsed = false
				tr.lastRetryAt = time.Time{}
				tr.binarizedTried = false
				tr.binarizedTriedFP = MayhemTitleFingerprint{}
				tr.lastOCRBinarized = false
				tr.captureSettledSnapshot(curIcons[i], curIconOK[i], curTitles[i], curTitleOK[i])
				e.metrics.RecordHit(sw.rec.Method)
				rerollReadyAny = true
				if !tr.stabilizedAt.IsZero() && !ts.Before(tr.stabilizedAt) {
					d := ts.Sub(tr.stabilizedAt).Milliseconds() + sw.elapsedMs
					if d > rerollReadyMs {
						rerollReadyMs = d
					}
				}
				tr.stabilizedAt = time.Time{}
				tr.rerollStartedAt = time.Time{}
			} else if shadowSwappedCount >= 2 && slotDiverged[i] {
				// 新一轮中本帧尚未产出新有效 ID 但明显偏离的槽，清旧锁让下帧按新轮重新识别。
				tr.clearSlotLock()
				tr.skipIconOnce = false
				tr.markLoading(i, tooltipBlk[i], ts, "new_round_loading")
				tr.rerolling = false
				tr.stableStreak = 0
				tr.steadySnapStreak = 0
				tr.hasSettledSnap = false
			}
		}
	}

	if !e.pendingRoundCheck {
		if dupLearned, dupChanged := e.resolveDuplicateSlotIDs(in.View, gate, &curIcons, &curIconOK, &curTitles, &curTitleOK, &tooltipBlk, ts, &frameBinarizedCalls); len(dupLearned) > 0 || dupChanged {
			if len(dupLearned) > 0 {
				learnedCacheEntries = append(learnedCacheEntries, dupLearned...)
			}
			if dupChanged {
				updatedAny = true
			}
		}
		if e.maybeRollbackMisadvancedRound() {
			updatedAny = true
		}
	}

	if e.pendingRoundCheck {
		e.lastFrameAt = ts
		e.appendLearnedTitleCache(learnedCacheEntries, out)
		// uncertain 复核尚未落定前不向 Hub 推旧轮的 loading 或灰区中间态，避免闪现上一轮旧卡。
		return
	}

	// 若尚未发射 appear 且全部槽仍处于 loading 或 TooltipBlocked（淡入动画或瞬时遮挡尚未解除），
	// 在有限窗口内继续暂缓 appear，待至少 1 槽停稳评估后再决定发射 appear 或无损回滚进 forgeSuppressed。
	if !e.appearEmitted {
		allLoading := e.activeCardCount > 0
		for i := 0; i < e.activeCardCount; i++ {
			if e.slots[i].state.Status != MayhemSlotStatusLoading {
				allLoading = false
				break
			}
		}
		if allLoading || (!wasPendingThisFrame && e.matcher != nil && e.matcher.CatalogSize() > 0 && e.allSlotsLoadingOrBlocked()) {
			fadeWaitElapsed := time.Duration(0)
			if !e.appearFirstAt.IsZero() && ts.After(e.appearFirstAt) {
				fadeWaitElapsed = ts.Sub(e.appearFirstAt)
			}
			if fadeWaitElapsed < mayhemPendingRoundCheckMaxWindow {
				e.lastFrameAt = ts
				e.appendLearnedTitleCache(learnedCacheEntries, out)
				return
			}
		}
	}

	// 活跃期整页锻造器复核：覆盖首帧淡入 loading 后停稳、pendingRoundCheck 落定或软锁异步复核发现锻造器的场景。
	// 防线 3a 副标签探测严格受每轮上限、UnknownRetryInterval 节流与单帧 OCR 预算约束，避免全槽 unknown 稳态页每帧高频 OCR。
	if !e.appearEmitted || updatedAny || anyForgeHitThisFrame || (!hadReadyBeforeStep && !e.anySlotReady()) {
		for i := 0; i < e.activeCardCount; i++ {
			if e.slots[i].lastForgeTitleHit {
				anyForgeHitThisFrame = true
				break
			}
		}
		if !e.appearEmitted || anyForgeHitThisFrame || !e.anySlotReady() || (e.activeRarity == MayhemRaritySilver && !e.activeSubTagVerified) {
			disable3a, limit3a := e.subTagProbe3aControl(ts, frameOCRCalls, !e.appearEmitted, false)
			var clsStart time.Time
			if !e.appearEmitted {
				clsStart = e.now()
			}
			pageCls := classifyMayhemPage(mayhemPageClassifyInput{
				View:                 in.View,
				Gate:                 gate,
				Rarity:               e.activeRarity,
				CatalogLoaded:        e.matcher != nil && e.matcher.CatalogSize() > 0,
				AlreadyVerifiedAug:   e.activeSubTagVerified,
				DisableSubTagProbe3a: disable3a,
				SubTagProbe3aLimit:   limit3a,
				OCR:                  e.ocr,
				Matcher:              e.matcher,
				Slots:                e.buildPageSignalsFromSlots(e.activeCardCount, gate.TooltipBlocked),
			})
			if !e.appearEmitted && pageCls.ExtraOCRCalls > 0 {
				if clsDur := e.now().Sub(clsStart); clsDur > 0 {
					e.appearOCRTotalMs += clsDur.Milliseconds()
				}
			}
			e.recordSubTagProbe3a(pageCls, ts, &frameOCRCalls)
			if pageCls.Page == MayhemPageForge {
				if !e.appearEmitted && savedPendingPreValid {
					// pendingRoundCheck 刚解除或淡入暂缓停稳即判锻造器：无损恢复进入复核前的挂起快照与轮次。
					e.suspended = savedPendingPreSuspended
					e.completedRounds = savedPendingPreCompleted
					e.currentRound = savedPendingPreCurrent
				} else if hadReadyBeforeStep && e.appearEmitted {
					// 此前已确认展示过真实海克斯：仅保留原挂起状态，不把锻造器槽写入挂起快照。
				}
				e.enterForgeSuppressed(in.View, gate, pageCls, out)
				e.lastFrameAt = ts
				return
			}
			if pageCls.SubTagCheckedNonForge {
				e.activeSubTagVerified = true
			}
		}
	}

	e.lastFrameAt = ts
	e.appendLearnedTitleCache(learnedCacheEntries, out)

	if !e.appearEmitted {
		// pendingRoundCheck 或淡入暂缓在本帧刚落定：单槽真重随走 reroll，其余（resume/advance/timeout/稳态分类通过）补发真正的 appear 首帧。
		e.appearEmitted = true
		e.maybeRefreshAbsenceReference(in.View, gate, ts)
		e.pendingPreSuspendedValid = false
		e.pendingPreSuspended = mayhemSuspendedRound{}
		e.pendingPreCompleted = 0
		e.pendingPreCurrent = 0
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
			for i := 0; i < e.activeCardCount; i++ {
				e.maybeEmitUnrecognizedSlotDiag(i, false, out)
			}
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

type mayhemSlotEvalOpts struct {
	rarity                   string
	tooltipBlk               bool
	ocrStrategy              mayhemOCRStrategy
	retryProfileIdx          int
	excludeIDs               []int64
	allowSyncSoftVerifyOCR   bool
	allowUnknownHexForceSync bool
	skipIconMatch            bool
}

// evaluateSlotCandidate 对单张卡片执行三层识别，并在无缺图风险全池唯一时直接硬锁；
// 若存在缺图混淆风险（FullPoolUnique=false），先做零 OCR 严格标题缓存查表，未命中时仅在单帧全局 OCR 预算允许（allowSyncSoftVerifyOCR）
// 下同步复核 1 次（标准软锁默认 RawOnly 避免双次 OCR 阻塞首帧），超预算或受遮挡时直接以 SoftLock 即时出卡并交由后续无遮挡帧按单槽异步复核。
// 返回的 rec.OCRCalls 始终准确累加本槽所有阶段触发的实际 OCR 调用次数（含失败的软锁复核与排除碰撞复核）。
// 若 excludeIDs 非空且首次命中在排除列表中，自动改走标题复核破除碰撞；若 skipIconMatch 为 true，跳过第 1 层图标直走标题识别。
func (e *MayhemRecognizerEngine) evaluateSlotCandidate(
	view MayhemPixelView,
	slotLayout MayhemCardLayout,
	opts mayhemSlotEvalOpts,
) (MayhemSlotRecognitionResult, mayhemSlotLockLevel, bool, bool) {
	if opts.skipIconMatch {
		if opts.tooltipBlk {
			return MayhemSlotRecognitionResult{
				Status:         MayhemSlotStatusUnknown,
				Method:         MayhemMethodUnknown,
				TooltipBlocked: true,
			}, mayhemSlotLockNone, false, false
		}
		titleRec := e.matcher.recognizeSlotByTitleOnly(view, slotLayout, opts.rarity, false, e.titleCache, e.ocr, opts.ocrStrategy, 0, opts.excludeIDs)
		lockLevel := mayhemSlotLockNone
		if titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID {
			lockLevel = mayhemSlotLockHard
		}
		return titleRec, lockLevel, titleRec.BinarizedCalled, false
	}

	rec := e.matcher.recognizeSlotWithOCRStrategyOpts(view, slotLayout, opts.rarity, opts.tooltipBlk, e.titleCache, e.ocr, opts.ocrStrategy, opts.retryProfileIdx, e.now)
	binCalled := rec.BinarizedCalled
	softVerifyOCRCalled := false
	lockLevel := mayhemSlotLockNone

	isExcluded := func(id int64) bool {
		for _, ex := range opts.excludeIDs {
			if ex == id {
				return true
			}
		}
		return false
	}

	if rec.Status == MayhemSlotStatusReady && rec.AugmentID >= mayhemMinAugmentID {
		if isExcluded(rec.AugmentID) {
			if !opts.tooltipBlk {
				prevOCRCalls := rec.OCRCalls
				titleRec := e.matcher.recognizeSlotByTitleOnly(view, slotLayout, opts.rarity, false, e.titleCache, e.ocr, opts.ocrStrategy, 0, opts.excludeIDs)
				binCalled = binCalled || titleRec.BinarizedCalled
				if titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID && !isExcluded(titleRec.AugmentID) {
					titleRec.OCRCalls += prevOCRCalls
					return titleRec, mayhemSlotLockHard, binCalled, softVerifyOCRCalled
				}
				rec.OCRCalls += titleRec.OCRCalls
				if titleRec.OCRNonEmpty {
					rec.OCRNonEmpty = true
				}
				if titleRec.TopNameSimilarity > rec.TopNameSimilarity || (titleRec.TopNameSimilarity == rec.TopNameSimilarity && rec.TopNameCandidateID == 0 && titleRec.TopNameCandidateID > 0) {
					rec.TopNameSimilarity = titleRec.TopNameSimilarity
					rec.TopNameCandidateID = titleRec.TopNameCandidateID
				}
			}
			// 与同组既有槽冲突且标题无法破除碰撞：降级 unknown，绝不产出重复 ID。
			rec.Status = MayhemSlotStatusUnknown
			rec.AugmentID = 0
			rec.Method = MayhemMethodUnknown
			rec.Confidence = 0
			rec.Reason = "duplicate_slot_conflict"
			return rec, mayhemSlotLockNone, binCalled, softVerifyOCRCalled
		}

		if rec.Method == MayhemMethodOCR || rec.Method == MayhemMethodCache || rec.IconFullPoolUnique {
			lockLevel = mayhemSlotLockHard
		} else {
			// D17 软锁：存在可能混淆的缺图条目或仅子池唯一。
			// 1) 先查严格标题缓存（<0.1ms，零 OCR），已学过的卡直接零开销升级硬锁；
			// 2) 未命中缓存时，仅当本帧全局 OCR 预算未耗尽（或属高危未知哈希缺图映射）才同步 OCR 复核；超预算则直接 SoftLock 即时出卡，下一帧再异步复核。
			lockLevel = mayhemSlotLockSoft
			if !opts.tooltipBlk {
				cacheHit := false
				if e.titleCache != nil {
					cacheRec := e.matcher.recognizeSlotByTitleOnly(view, slotLayout, opts.rarity, false, e.titleCache, nil, mayhemOCRStrategyRawOnly, rec.AugmentID, opts.excludeIDs)
					if cacheRec.Status == MayhemSlotStatusReady && cacheRec.AugmentID >= mayhemMinAugmentID && !isExcluded(cacheRec.AugmentID) {
						rec.AugmentID = cacheRec.AugmentID
						rec.Method = cacheRec.Method
						rec.Confidence = cacheRec.Confidence
						if cacheRec.TitleFP.Valid {
							rec.TitleFP = cacheRec.TitleFP
						}
						lockLevel = mayhemSlotLockHard
						cacheHit = true
					}
				}
				forceUnknownHex := opts.allowUnknownHexForceSync && rec.IconUnknownHexMissingRisk
				if !cacheHit && (opts.allowSyncSoftVerifyOCR || forceUnknownHex) && e.ocr != nil && e.ocr.Available() {
					verifyStrategy := mayhemOCRStrategyRawOnly
					if forceUnknownHex {
						verifyStrategy = opts.ocrStrategy
					}
					titleRec := e.matcher.recognizeSlotByTitleOnly(view, slotLayout, opts.rarity, false, e.titleCache, e.ocr, verifyStrategy, rec.AugmentID, opts.excludeIDs)
					binCalled = binCalled || titleRec.BinarizedCalled
					rec.OCRCalls += titleRec.OCRCalls
					if titleRec.OCRNonEmpty {
						rec.OCRNonEmpty = true
					}
					if titleRec.TopNameSimilarity > rec.TopNameSimilarity || (titleRec.TopNameSimilarity == rec.TopNameSimilarity && rec.TopNameCandidateID == 0 && titleRec.TopNameCandidateID > 0) {
						rec.TopNameSimilarity = titleRec.TopNameSimilarity
						rec.TopNameCandidateID = titleRec.TopNameCandidateID
					}
					if titleRec.ForgeTitleHit {
						rec.ForgeTitleHit = true
						rec.Status = MayhemSlotStatusUnknown
						rec.AugmentID = 0
						rec.Method = MayhemMethodUnknown
						rec.Confidence = 0
						lockLevel = mayhemSlotLockNone
					}
					if titleRec.OCRCalls > 0 {
						softVerifyOCRCalled = true
					}
					if !titleRec.ForgeTitleHit && titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID && !isExcluded(titleRec.AugmentID) {
						rec.AugmentID = titleRec.AugmentID
						rec.Method = titleRec.Method
						rec.Confidence = titleRec.Confidence
						if titleRec.TitleFP.Valid {
							rec.TitleFP = titleRec.TitleFP
						}
						if titleRec.LearnedTitleCache != nil {
							rec.LearnedTitleCache = titleRec.LearnedTitleCache
						}
						lockLevel = mayhemSlotLockHard
					}
				}
			}
		}
	}
	return rec, lockLevel, binCalled, softVerifyOCRCalled
}

func (e *MayhemRecognizerEngine) applySlotRecognitionResult(
	slotIdx int,
	rec MayhemSlotRecognitionResult,
	lockLevel mayhemSlotLockLevel,
	softVerifyOCRCalled bool,
	elapsedMs int64,
	iconThumb [mayhemIconVecLen]uint8,
	iconOK bool,
	ts time.Time,
	allowLock bool,
) *MayhemTitleCacheEntry {
	tr := &e.slots[slotIdx]
	tr.lastForgeTitleHit = rec.ForgeTitleHit
	if rec.Status == MayhemSlotStatusReady && rec.AugmentID >= mayhemMinAugmentID {
		tr.lastOCRNonEmpty = rec.OCRNonEmpty
	} else if rec.OCRNonEmpty {
		tr.lastOCRNonEmpty = true
	} else if rec.TooltipBlocked {
		tr.lastOCRNonEmpty = false
	}
	if rec.IconBestScore > 0 || rec.IconBestCandidateID > 0 {
		tr.lastIconBestScore = rec.IconBestScore
		tr.lastIconBestID = rec.IconBestCandidateID
		tr.hasLastIconBestScore = rec.IconBestScore > 0
	}
	if len(rec.Top5IconCandidates) > 0 {
		tr.lastTop5IconCands = append(tr.lastTop5IconCands[:0], rec.Top5IconCandidates...)
	}
	if rec.OCRCalls > 0 {
		tr.unrecOCRAttempts += rec.OCRCalls
	}
	if rec.RawOCRText != "" && (tr.lastRawOCRText == "" || rec.TopNameSimilarity >= tr.lastTopNameSim) {
		tr.lastRawOCRText = rec.RawOCRText
		tr.lastNormOCRText = rec.NormOCRText
	}
	if rec.TopNameSimilarity > tr.lastTopNameSim || (rec.TopNameSimilarity == tr.lastTopNameSim && tr.lastTopNameID == 0 && rec.TopNameCandidateID > 0) {
		tr.lastTopNameSim = rec.TopNameSimilarity
		tr.lastTopNameID = rec.TopNameCandidateID
	} else if rec.Status == MayhemSlotStatusReady && rec.AugmentID >= mayhemMinAugmentID {
		tr.lastTopNameSim = rec.TopNameSimilarity
		tr.lastTopNameID = rec.TopNameCandidateID
	}
	tr.state = MayhemRecognizerSlotState{
		Slot:           slotIdx,
		Status:         rec.Status,
		AugmentID:      rec.AugmentID,
		Method:         rec.Method,
		Confidence:     rec.Confidence,
		ElapsedMs:      elapsedMs,
		TooltipBlocked: rec.TooltipBlocked,
	}
	if rec.Status != MayhemSlotStatusLoading {
		tr.loadingStartedAt = time.Time{}
	}
	if rec.Reason != "" {
		tr.lastReason = rec.Reason
	} else {
		tr.lastReason = ""
	}
	if rec.TitleFP.Valid {
		tr.lastTitleFP = rec.TitleFP
	}
	if rec.Status == MayhemSlotStatusReady && rec.AugmentID >= mayhemMinAugmentID {
		tr.skipIconOnce = false
		tr.unknownRetries = 0
		tr.unknownMicroBurstUsed = false
		tr.lastRetryAt = time.Time{}
		tr.binarizedTried = false
		tr.binarizedTriedFP = MayhemTitleFingerprint{}
		tr.lastOCRBinarized = false
		if allowLock {
			tr.state.TooltipBlocked = false
			tr.applySlotLock(lockLevel, iconThumb, iconOK, tr.lastTitleFP)
			if lockLevel == mayhemSlotLockSoft {
				if softVerifyOCRCalled || rec.OCRCalls > 0 {
					// 本帧已实际尝试过 OCR 复核但未确认，进入间隔退避；若因预算延后则保持零值，下一无遮挡稳态帧即刻异步复核。
					tr.lastSoftVerifyAt = ts
				} else {
					tr.lastSoftVerifyAt = time.Time{}
				}
			}
		}
	} else if rec.Status == MayhemSlotStatusUnknown && !rec.TooltipBlocked {
		tr.clearSlotLock()
		tr.lastRetryAt = ts
		if rec.BinarizedTried {
			// 仅在二值化 OCR 无报错完成时才置 binarizedTried=true；超时或报错时不置位以保留优先二值化重试机会。
			tr.binarizedTried = true
			tr.binarizedTriedFP = rec.TitleFP
			tr.lastOCRBinarized = true
		} else {
			tr.lastOCRBinarized = false
		}
	} else {
		tr.clearSlotLock()
	}
	e.metrics.RecordHit(rec.Method)
	return rec.LearnedTitleCache
}

func (e *MayhemRecognizerEngine) recognizeAndUpdateSlotWithStrategy(
	slotIdx int,
	view MayhemPixelView,
	slotLayout MayhemCardLayout,
	tooltipBlk bool,
	iconThumb [mayhemIconVecLen]uint8,
	iconOK bool,
	ts time.Time,
	ocrStrategy mayhemOCRStrategy,
	allowLock bool,
	allowSyncSoftVerifyOCR bool,
	skipIconMatch bool,
) (*MayhemTitleCacheEntry, bool, int) {
	t0 := e.now()
	retryIdx := 0
	if slotIdx >= 0 && slotIdx < len(e.slots) && e.slots[slotIdx].unknownRetries > 0 {
		retryIdx = e.slots[slotIdx].unknownRetries - 1
	}
	rec, lockLevel, binCalled, softVerifyOCRCalled := e.evaluateSlotCandidate(view, slotLayout, mayhemSlotEvalOpts{
		rarity:                   e.activeRarity,
		tooltipBlk:               tooltipBlk,
		ocrStrategy:              ocrStrategy,
		retryProfileIdx:          retryIdx,
		allowSyncSoftVerifyOCR:   allowSyncSoftVerifyOCR,
		allowUnknownHexForceSync: true,
		skipIconMatch:            skipIconMatch,
	})
	slotDur := e.now().Sub(t0)
	if slotDur < 0 {
		slotDur = 0
	}
	learned := e.applySlotRecognitionResult(slotIdx, rec, lockLevel, softVerifyOCRCalled, slotDur.Milliseconds(), iconThumb, iconOK, ts, allowLock)
	return learned, binCalled, rec.OCRCalls
}

// resolveDuplicateSlotIDs 校验同组槽位绝不出现重复 AugmentID（D17 & 需求 2）：
// 先以 4 槽内双循环零分配快路径检测是否存在重复，无重复直接返回；
// 发现重复时按硬锁 > 标题确认 > 置信度选出主槽，其余冲突槽走标题复核破除碰撞，无法区分则降级为 unknown。
func (e *MayhemRecognizerEngine) resolveDuplicateSlotIDs(
	view MayhemPixelView,
	gate MayhemGateResult,
	curIcons *[4][mayhemIconVecLen]uint8,
	curIconOK *[4]bool,
	curTitles *[4][128]uint8,
	curTitleOK *[4]bool,
	curTooltipBlk *[4]bool,
	ts time.Time,
	frameBinarizedCalls *int,
) ([]MayhemTitleCacheEntry, bool) {
	if e.activeCardCount <= 1 {
		return nil, false
	}
	hasDup := false
	for i := 0; i < e.activeCardCount && !hasDup; i++ {
		si := e.slots[i].state
		if si.Status != MayhemSlotStatusReady || si.AugmentID < mayhemMinAugmentID {
			continue
		}
		for j := i + 1; j < e.activeCardCount; j++ {
			sj := e.slots[j].state
			if sj.Status == MayhemSlotStatusReady && sj.AugmentID == si.AugmentID {
				hasDup = true
				break
			}
		}
	}
	if !hasDup {
		return nil, false
	}
	groups := make(map[int64][]int, e.activeCardCount)
	for i := 0; i < e.activeCardCount; i++ {
		st := e.slots[i].state
		if st.Status == MayhemSlotStatusReady && st.AugmentID >= mayhemMinAugmentID {
			groups[st.AugmentID] = append(groups[st.AugmentID], i)
		}
	}

	slotPriority := func(idx int) int {
		tr := &e.slots[idx]
		p := 0
		if tr.lockLevel == mayhemSlotLockHard {
			p += 100
		} else if tr.lockLevel == mayhemSlotLockSoft {
			p += 30
		}
		switch tr.state.Method {
		case MayhemMethodOCR:
			p += 40
		case MayhemMethodCache:
			p += 30
		case MayhemMethodIcon:
			p += 10
		}
		return p
	}

	var learned []MayhemTitleCacheEntry
	changed := false

	// 按槽位顺序确定性处理每个冲突组。
	handled := make(map[int64]bool, len(groups))
	for i := 0; i < e.activeCardCount; i++ {
		dupID := e.slots[i].state.AugmentID
		if e.slots[i].state.Status != MayhemSlotStatusReady || dupID < mayhemMinAugmentID || handled[dupID] {
			continue
		}
		idxs := groups[dupID]
		if len(idxs) < 2 {
			continue
		}
		handled[dupID] = true

		// 选出最可信的保留槽 keeper。
		keeper := idxs[0]
		for _, idx := range idxs[1:] {
			kp := slotPriority(keeper)
			ip := slotPriority(idx)
			if ip > kp || (ip == kp && e.slots[idx].state.Confidence > e.slots[keeper].state.Confidence) {
				keeper = idx
			}
		}

		// 若 keeper 自身也是软锁（如两张同图卡首次都软锁成同一 ID），先对 keeper 跑标题复核以确认真实归属。
		if e.slots[keeper].lockLevel != mayhemSlotLockHard && !curTooltipBlk[keeper] &&
			(e.titleCache != nil || (e.ocr != nil && e.ocr.Available())) {
			ocrStrategy := mayhemOCRStrategyRawOnly
			if *frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
				ocrStrategy = mayhemOCRStrategyRawThenBinarized
			}
			tRec := e.matcher.recognizeSlotByTitleOnly(view, gate.Layout.Slots[keeper], e.activeRarity, false, e.titleCache, e.ocr, ocrStrategy, dupID, nil)
			if tRec.BinarizedCalled {
				*frameBinarizedCalls++
			}
			if tRec.LearnedTitleCache != nil {
				learned = append(learned, *tRec.LearnedTitleCache)
			}
			if tRec.Status == MayhemSlotStatusReady && tRec.AugmentID >= mayhemMinAugmentID {
				ktr := &e.slots[keeper]
				if tRec.AugmentID != ktr.state.AugmentID {
					changed = true
				}
				ktr.state.AugmentID = tRec.AugmentID
				ktr.state.Method = tRec.Method
				ktr.state.Confidence = tRec.Confidence
				ktr.state.TooltipBlocked = false
				if tRec.TitleFP.Valid {
					ktr.lastTitleFP = tRec.TitleFP
				}
				ktr.applySlotLock(mayhemSlotLockHard, curIcons[keeper], curIconOK[keeper], ktr.lastTitleFP)
				ktr.captureSettledSnapshot(curIcons[keeper], curIconOK[keeper], curTitles[keeper], curTitleOK[keeper])
			}
		}

		// 对同组其余冲突槽强制走标题复核并排除当前组已占用 ID；仍冲突则降级为 unknown。
		for _, idx := range idxs {
			if idx == keeper {
				continue
			}
			tr := &e.slots[idx]
			if tr.state.AugmentID != e.slots[keeper].state.AugmentID {
				// keeper 刚通过标题复核改成了别的 ID，冲突已自然解除。
				continue
			}
			var excludeIDs []int64
			for j := 0; j < e.activeCardCount; j++ {
				if j != idx && e.slots[j].state.Status == MayhemSlotStatusReady && e.slots[j].state.AugmentID >= mayhemMinAugmentID {
					excludeIDs = append(excludeIDs, e.slots[j].state.AugmentID)
				}
			}
			resolved := false
			if !curTooltipBlk[idx] && (e.titleCache != nil || (e.ocr != nil && e.ocr.Available())) {
				ocrStrategy := mayhemOCRStrategyRawOnly
				if *frameBinarizedCalls < mayhemMaxBinarizedOCRPerFrame {
					ocrStrategy = mayhemOCRStrategyRawThenBinarized
				}
				tRec := e.matcher.recognizeSlotByTitleOnly(view, gate.Layout.Slots[idx], e.activeRarity, false, e.titleCache, e.ocr, ocrStrategy, 0, excludeIDs)
				if tRec.BinarizedCalled {
					*frameBinarizedCalls++
				}
				if tRec.LearnedTitleCache != nil {
					learned = append(learned, *tRec.LearnedTitleCache)
				}
				if tRec.Status == MayhemSlotStatusReady && tRec.AugmentID >= mayhemMinAugmentID {
					tr.state.AugmentID = tRec.AugmentID
					tr.state.Method = tRec.Method
					tr.state.Confidence = tRec.Confidence
					tr.state.TooltipBlocked = false
					if tRec.TitleFP.Valid {
						tr.lastTitleFP = tRec.TitleFP
					}
					tr.applySlotLock(mayhemSlotLockHard, curIcons[idx], curIconOK[idx], tr.lastTitleFP)
					tr.captureSettledSnapshot(curIcons[idx], curIconOK[idx], curTitles[idx], curTitleOK[idx])
					resolved = true
					changed = true
				}
			}
			if !resolved {
				tr.clearSlotLock()
				tr.state = MayhemRecognizerSlotState{
					Slot:           idx,
					Status:         MayhemSlotStatusUnknown,
					AugmentID:      0,
					Method:         MayhemMethodUnknown,
					Confidence:     0,
					ElapsedMs:      0,
					TooltipBlocked: curTooltipBlk[idx],
				}
				tr.lastReason = "duplicate_slot_unresolved"
				tr.lastRetryAt = ts
				changed = true
			}
		}
	}

	// 终极兜底防线：确保任意两槽绝不同 ID（防止复核出另一个现存槽的 ID）。
	used := make(map[int64]int, e.activeCardCount)
	for i := 0; i < e.activeCardCount; i++ {
		st := e.slots[i].state
		if st.Status != MayhemSlotStatusReady || st.AugmentID < mayhemMinAugmentID {
			continue
		}
		if prevIdx, exists := used[st.AugmentID]; exists {
			dropIdx := i
			if slotPriority(i) > slotPriority(prevIdx) {
				dropIdx = prevIdx
				used[st.AugmentID] = i
			}
			dtr := &e.slots[dropIdx]
			dtr.clearSlotLock()
			dtr.state = MayhemRecognizerSlotState{
				Slot:           dropIdx,
				Status:         MayhemSlotStatusUnknown,
				AugmentID:      0,
				Method:         MayhemMethodUnknown,
				Confidence:     0,
				TooltipBlocked: curTooltipBlk[dropIdx],
			}
			dtr.lastReason = "duplicate_slot_dropped"
			dtr.lastRetryAt = ts
			changed = true
		} else {
			used[st.AugmentID] = i
		}
	}
	return learned, changed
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

func allSlotsTooltipBlocked(cardCount int, tooltipBlocked []bool) bool {
	if cardCount <= 0 || len(tooltipBlocked) < cardCount {
		return false
	}
	for i := 0; i < cardCount; i++ {
		if !tooltipBlocked[i] {
			return false
		}
	}
	return true
}

func (e *MayhemRecognizerEngine) allSlotsLoadingOrBlocked() bool {
	if e.activeCardCount <= 0 {
		return false
	}
	for i := 0; i < e.activeCardCount; i++ {
		st := e.slots[i].state
		if st.Status == MayhemSlotStatusLoading {
			continue
		}
		if st.Status == MayhemSlotStatusUnknown && st.TooltipBlocked {
			continue
		}
		return false
	}
	return true
}

func (e *MayhemRecognizerEngine) clearAdvancedFromSuspended() {
	e.advancedFromSuspendedValid = false
	e.advancedFromSuspendedRound = 0
	e.advancedFromSuspendedCardCount = 0
	e.advancedFromSuspendedIDs = nil
}

func (e *MayhemRecognizerEngine) recordAdvancedFromSuspendedRound(prev mayhemSuspendedRound) {
	e.clearAdvancedFromSuspended()
	if !prev.valid || prev.round <= 0 || prev.cardCount <= 0 {
		return
	}
	ids := make([]int64, 0, prev.cardCount)
	for i := 0; i < prev.cardCount && i < len(prev.slots); i++ {
		st := prev.slots[i].state
		if st.Status != MayhemSlotStatusReady || st.AugmentID < mayhemMinAugmentID {
			return
		}
		ids = append(ids, st.AugmentID)
	}
	if len(ids) != prev.cardCount {
		return
	}
	// R331 T13 返工：按槽位顺序保存，避免无序集合把「新一轮跨槽位出现旧卡」或重复 ID 误判为同轮回退。
	e.advancedFromSuspendedValid = true
	e.advancedFromSuspendedRound = prev.round
	e.advancedFromSuspendedCardCount = prev.cardCount
	e.advancedFromSuspendedIDs = ids
}

// maybeRollbackMisadvancedRound 在新卡组全部槽位识别完成后按槽位逐一比对 ID：
// 仅当与刚挂起的旧轮同槽位完全相同（或同位置最多换 1 张重随卡）时，回退误加的轮次。
func (e *MayhemRecognizerEngine) maybeRollbackMisadvancedRound() bool {
	if !e.advancedFromSuspendedValid || e.activeCardCount <= 0 {
		return false
	}
	curIDs := make([]int64, 0, e.activeCardCount)
	for i := 0; i < e.activeCardCount && i < len(e.slots); i++ {
		st := e.slots[i].state
		if st.Status != MayhemSlotStatusReady || st.AugmentID < mayhemMinAugmentID {
			return false
		}
		curIDs = append(curIDs, st.AugmentID)
	}
	prevRound := e.advancedFromSuspendedRound
	prevCount := e.advancedFromSuspendedCardCount
	prevIDs := e.advancedFromSuspendedIDs
	e.clearAdvancedFromSuspended()
	if e.activeCardCount != prevCount || len(curIDs) != len(prevIDs) || prevRound <= 0 {
		return false
	}
	diffCount := 0
	for i := range curIDs {
		if curIDs[i] != prevIDs[i] {
			diffCount++
		}
	}
	if diffCount <= 1 && e.currentRound > prevRound {
		e.currentRound = prevRound
		e.completedRounds = mayhemMaxInt(0, prevRound-1)
		return true
	}
	return false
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
		Type:        MayhemMsgState,
		Seq:         e.seq,
		Visible:     visible,
		Trigger:     trigger,
		Page:        MayhemPageAugment,
		Round:       e.currentRound,
		PlayerLevel: e.playerLevel,
		Rarity:      e.activeRarity,
		CardCount:   e.activeCardCount,
		GameRect:    e.activeGameRect,
		Slots:       slots,
		ClearMs:     clearMs,
		ReadyMs:     readyMs,
	}
}

func (e *MayhemRecognizerEngine) emitDisappearState() MayhemRecognizerStateEvent {
	e.seq++
	return MayhemRecognizerStateEvent{
		Type:        MayhemMsgState,
		Seq:         e.seq,
		Visible:     false,
		Trigger:     MayhemTriggerDisappear,
		Page:        MayhemPageAugment,
		Round:       e.currentRound,
		PlayerLevel: e.playerLevel,
		Rarity:      e.activeRarity,
		CardCount:   0,
		GameRect:    e.activeGameRect,
		Slots:       []MayhemRecognizerSlotState{},
		ClearMs:     0,
		ReadyMs:     0,
	}
}

// emitForgeHideState 在识别到属性锻造器页时发出强制真隐藏状态事件，通知主后端与桌面端走真正 hide 而非软隐藏或未识别。
func (e *MayhemRecognizerEngine) emitForgeHideState(gameRect MayhemRecognizerRect, rarity string) MayhemRecognizerStateEvent {
	e.seq++
	return MayhemRecognizerStateEvent{
		Type:            MayhemMsgState,
		Seq:             e.seq,
		Visible:         false,
		Trigger:         MayhemTriggerDisappear,
		Page:            MayhemPageForge,
		ForceNativeHide: true,
		Round:           e.currentRound,
		Rarity:          rarity,
		CardCount:       0,
		GameRect:        gameRect,
		Slots:           []MayhemRecognizerSlotState{},
		ClearMs:         0,
		ReadyMs:         0,
	}
}

// buildForgePageDiagEvent 构造完全脱敏的页面分类诊断事件（page=forge），便于真机诊断文件核对且不含像素或文本原文。
func (e *MayhemRecognizerEngine) buildForgePageDiagEvent(cardCount int, rarity string, cls MayhemPageClassification) MayhemRecognizerDiagEvent {
	reason := cls.Reason
	if reason == "" {
		reason = "forge_detected"
	}
	return MayhemRecognizerDiagEvent{
		Type:  MayhemMsgDiag,
		Event: "mayhem_page_classified",
		Payload: map[string]any{
			"game_id_hash":     e.gameIDHash,
			"champion_id":      e.championID,
			"page":             MayhemPageForge,
			"reason":           reason,
			"card_count":       cardCount,
			"rarity":           rarity,
			"forge_title_hits": cls.ForgeTitleHits,
			"subtag_hit":       cls.SubTagHit,
			"ocr_non_empty":    cls.OCRNonEmptyCount,
			"ready_count":      cls.ReadyCount,
		},
	}
}

// buildRoundDiagEvent 构造完全脱敏的 mayhem_augment_round_observed 诊断事件（不含截屏像素、长文本与账号标识）。
func (e *MayhemRecognizerEngine) buildRoundDiagEvent(trigger string, clearMs, readyMs int64) MayhemRecognizerDiagEvent {
	slots := make([]MayhemRecognizerDiagSlot, e.activeCardCount)
	for i := 0; i < e.activeCardCount; i++ {
		tr := &e.slots[i]
		s := tr.state
		diagSlot := MayhemRecognizerDiagSlot{
			Slot:           s.Slot,
			Status:         s.Status,
			Reason:         tr.resolveDiagReason(),
			Method:         s.Method,
			AugmentID:      s.AugmentID,
			Confidence:     s.Confidence,
			ElapsedMs:      s.ElapsedMs,
			TooltipBlocked: s.TooltipBlocked,
		}
		// R343 P10-2：槽位未识别（unknown）时补全脱敏诊断指标（原因、图标最高分及候选 ID、OCR 是否有字、名称最高相似度及候选 ID），绝不保存截图。
		if s.Status == MayhemSlotStatusUnknown || (s.Status != MayhemSlotStatusReady && s.Status != MayhemSlotStatusLoading) {
			iconScore := roundConfidence(clamp01(tr.lastIconBestScore))
			iconCandID := tr.lastIconBestID
			ocrRead := tr.lastOCRNonEmpty
			nameSim := roundConfidence(clamp01(tr.lastTopNameSim))
			nameCandID := tr.lastTopNameID
			diagSlot.TopIconScore = &iconScore
			diagSlot.TopIconCandidateID = &iconCandID
			diagSlot.OCRTextRead = &ocrRead
			diagSlot.TopNameSimilarity = &nameSim
			diagSlot.TopNameCandidateID = &nameCandID
		}
		slots[i] = diagSlot
	}
	payload := map[string]any{
		"game_id_hash": e.gameIDHash,
		"champion_id":  e.championID,
		"page":         MayhemPageAugment,
		"round":        e.currentRound,
		"trigger":      trigger,
		"card_count":   e.activeCardCount,
		"rarity":       e.activeRarity,
		"clear_ms":     clearMs,
		"ready_ms":     readyMs,
		"slots":        slots,
	}
	if trigger == MayhemTriggerAppear {
		// R329 T59：补齐首现全链路脱敏延迟诊断字段；子进程 tracker 会在此基础上补齐流光前段（probe_to_emit_ms / idle_poll_ms）。
		fadeWaitMs := int64(0)
		if !e.appearFirstAt.IsZero() && e.lastFrameAt.After(e.appearFirstAt) {
			fadeWaitMs = e.lastFrameAt.Sub(e.appearFirstAt).Milliseconds()
		}
		gateToEmitMs := fadeWaitMs
		if !e.appearFirstAt.IsZero() {
			if wall := e.now().Sub(e.appearFirstAt).Milliseconds(); wall > gateToEmitMs {
				gateToEmitMs = wall
			}
		}
		appearFrames := e.appearFrames
		if appearFrames <= 0 {
			appearFrames = 1
		}
		payload["probe_to_emit_ms"] = gateToEmitMs
		payload["gate_to_emit_ms"] = gateToEmitMs
		payload["fade_wait_ms"] = fadeWaitMs
		payload["ocr_total_ms"] = e.appearOCRTotalMs
		payload["appear_frames"] = appearFrames
	}
	return MayhemRecognizerDiagEvent{
		Type:    MayhemMsgDiag,
		Event:   "mayhem_augment_round_observed",
		Payload: payload,
	}
}

// MayhemDiagIconCandidate 为未识别诊断事件中上报的单个图标候选（ID + 得分）。
type MayhemDiagIconCandidate struct {
	AugmentID int64   `json:"augment_id"`
	Score     float64 `json:"score"`
}

func sanitizeMayhemDiagOCRText(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r < 0x20 {
			b.WriteByte(' ')
			continue
		}
		if maxBytes > 0 && b.Len()+len(string(r)) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// buildUnrecognizedSlotDiagEvent 构造同轮同格合并后的未识别诊断事件（含原始/规范化识别文字、失败原因与前 5 图标候选及得分）。
func (e *MayhemRecognizerEngine) buildUnrecognizedSlotDiagEvent(slotIdx int) MayhemRecognizerDiagEvent {
	tr := &e.slots[slotIdx]
	rawText := sanitizeMayhemDiagOCRText(tr.lastRawOCRText, 64)
	normText := sanitizeMayhemDiagOCRText(tr.lastNormOCRText, 64)
	top5 := make([]MayhemDiagIconCandidate, 0, mayhemMinInt(5, len(tr.lastTop5IconCands)))
	summaryParts := make([]string, 0, mayhemMinInt(5, len(tr.lastTop5IconCands)))
	for i, c := range tr.lastTop5IconCands {
		if i >= 5 {
			break
		}
		sc := roundConfidence(clamp01(c.Score))
		top5 = append(top5, MayhemDiagIconCandidate{
			AugmentID: c.AugmentID,
			Score:     sc,
		})
		summaryParts = append(summaryParts, fmt.Sprintf("%d:%.3f", c.AugmentID, sc))
	}
	return MayhemRecognizerDiagEvent{
		Type:  MayhemMsgDiag,
		Event: "mayhem_slot_unrecognized",
		Payload: map[string]any{
			"game_id_hash":         e.gameIDHash,
			"champion_id":          e.championID,
			"round":                e.currentRound,
			"slot":                 slotIdx,
			"rarity":               e.activeRarity,
			"raw_ocr_text":         rawText,
			"norm_ocr_text":        normText,
			"reason":               tr.resolveDiagReason(),
			"ocr_attempts":         tr.unrecOCRAttempts,
			"retry_count":          tr.unknownRetries,
			"top5_icon_candidates": top5,
			"top5_icon_summary":    strings.Join(summaryParts, ","),
		},
	}
}

// maybeEmitUnrecognizedSlotDiag 在重试耗尽或强制收口时，对同一轮同一格至多发射一条合并后的未识别诊断记录。
// 仅在词典已加载且槽位非 Tooltip 遮挡时上报，避免无词典状态或纯遮挡场景产生无效噪音。
func (e *MayhemRecognizerEngine) maybeEmitUnrecognizedSlotDiag(slotIdx int, forceFlush bool, out *MayhemStepOutput) {
	if out == nil || slotIdx < 0 || slotIdx >= e.activeCardCount || e.currentRound <= 0 {
		return
	}
	if e.matcher == nil || e.matcher.CatalogSize() == 0 {
		return
	}
	tr := &e.slots[slotIdx]
	if tr.state.Status != MayhemSlotStatusUnknown || tr.state.TooltipBlocked {
		return
	}
	if e.unrecDiagEmittedRound[slotIdx] == e.currentRound {
		return
	}
	if !forceFlush {
		if e.engineCfg.UnknownMaxRetries > 0 && tr.unknownRetries < e.engineCfg.UnknownMaxRetries {
			return
		}
	}
	e.unrecDiagEmittedRound[slotIdx] = e.currentRound
	out.DiagEvents = append(out.DiagEvents, e.buildUnrecognizedSlotDiagEvent(slotIdx))
}

// flushUnrecognizedSlotDiags 在本轮结束（消失/换轮）前将仍未识别且尚未上报的槽位合并收口为单条诊断记录。
func (e *MayhemRecognizerEngine) flushUnrecognizedSlotDiags(out *MayhemStepOutput) {
	for i := 0; i < e.activeCardCount; i++ {
		e.maybeEmitUnrecognizedSlotDiag(i, true, out)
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
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return out, false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	cellStepX := mayhemMaxInt(1, int(bw)/3)
	cellStepY := mayhemMaxInt(1, int(bh)/2)
	var xs0, xs1 [cols]int
	for gx := 0; gx < cols; gx++ {
		x0 := r.Min.X + int(math.Floor(float64(gx)*bw))
		x1 := r.Min.X + int(math.Ceil(float64(gx+1)*bw))
		if x1 <= x0 {
			x1 = x0 + 1
		}
		if x1 > r.Max.X {
			x1 = r.Max.X
		}
		xs0[gx] = (x0 - minX) * 4
		xs1[gx] = (x1 - minX) * 4
	}
	stepBytesX := cellStepX * 4
	rowEnd := (r.Max.X - minX) * 4
	for gy := 0; gy < rows; gy++ {
		y0 := r.Min.Y + int(math.Floor(float64(gy)*bh))
		y1 := r.Min.Y + int(math.Ceil(float64(gy+1)*bh))
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > r.Max.Y {
			y1 = r.Max.Y
		}
		rowIdxBase := gy * cols
		for gx := 0; gx < cols; gx++ {
			ox0, ox1 := xs0[gx], xs1[gx]
			sum := 0
			cnt := 0
			for y := y0; y < y1; y += cellStepY {
				rowBase := (y - minY) * stride
				row := pix[rowBase : rowBase+rowEnd]
				for ox := ox0; ox < ox1; ox += stepBytesX {
					sum += 299*int(row[ox+rOff]) + 587*int(row[ox+1]) + 114*int(row[ox+bOff])
					cnt++
				}
			}
			if cnt > 0 {
				out[rowIdxBase+gx] = uint8(mayhemMinInt(255, mayhemMaxInt(0, mayhemRoundInt(float64(sum)/float64(cnt*1000)))))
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

// thumbNearIdentical128 判定两张 16x8 标题缩略图几乎一致：均差 <= 1.0 且任一格差 <= 10，
// 防止「同图标、仅个别笔画不同」的新标题被均值稀释后误判为未变。
func thumbNearIdentical128(a, b *[128]uint8) bool {
	sum := 0
	for i := 0; i < 128; i++ {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		if d > 10 {
			return false
		}
		sum += d
	}
	return sum <= 128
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
