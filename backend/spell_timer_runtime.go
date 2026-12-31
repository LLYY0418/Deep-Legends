package main

import (
	"context"
	"errors"
	"image"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	spellTimerPlayerListRetryInterval  = 3 * time.Second
	spellTimerWindowProbeInterval      = 1 * time.Second
	spellTimerClickAPITimeout          = 800 * time.Millisecond
	spellTimerRedrawInterval           = 1 * time.Second
	spellTimerClockSyncInterval        = 10 * time.Second
	spellTimerRestartCooldown          = 5 * time.Second
	spellTimerMaxHelperRestarts        = 2
	spellTimerFaceRetryInterval        = 5 * time.Second
	spellTimerFaceRetryMax             = 3
	spellTimerDragTrackInterval        = 115 * time.Millisecond // 拖动跟踪小图节拍（<= 8.7 次/秒，严格 <= 10 次/秒）
	spellTimerDragLowFreqInterval      = 360 * time.Millisecond // 稳定/未动时低频缺口小图检查节拍（<= 2.8 次/秒，严格 <= 3 次/秒）
	spellTimerDragSettleChecks         = 2                      // 连续稳定帧数达到后停下精校正并切入低频检查
	spellTimerDragIdleMaxChecks        = 4                      // 触发后若一直未移动，达到次数后切入低频检查
	spellTimerWindowRebindConfirmTicks = 2                      // 前台切到另一游戏窗口连续核对一致次数
	spellTimerWindowRebindCooldown     = 30 * time.Second       // 窗口重绑最小间隔
	spellTimerNoSignalFirstSec         = 15                     // 游戏在前台累计未收到 Tab 首次自愈阈值（秒）
	spellTimerNoSignalRepeatSec        = 30                     // 后续无信号自愈间隔（秒）
	spellTimerNoSignalMaxRestarts      = 3                      // 本局无信号自愈上限次数
)

// spellTimerMovableOverlay 为支持仅移动窗口位置而不重画位图的可选浮层接口。
type spellTimerMovableOverlay interface {
	Move(screenPos image.Point)
}

var (
	spellTimerNotchConfirmDelays = [3]time.Duration{
		30 * time.Millisecond,
		80 * time.Millisecond,
		160 * time.Millisecond,
	}
	spellTimerInitialLocateDelays = [4]time.Duration{
		50 * time.Millisecond,
		150 * time.Millisecond,
		350 * time.Millisecond,
		700 * time.Millisecond,
	}
	spellTimerHelperRestartBackoffs = [3]time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
	}
	spellTimerDefaultRetryIntervals = [4]time.Duration{
		5 * time.Second,
		15 * time.Second,
		30 * time.Second,
		60 * time.Second,
	}
)

// spellTimerEnemyRef 在英雄目录未热身时保留 LCU 会话里的原始英雄 ID 与玩家引用（含 puuid / obfuscatedPuuid）。
// 仅用于星界洞悉内存缓存匹配，绝不写入诊断日志。
type spellTimerEnemyRef struct {
	ChampionID int64
	PlayerRefs []string
}

// spellTimerSessionMeta 描述一次允许计时的对局元数据（由 LCU 会话与客户端类型汇总）。
type spellTimerSessionMeta struct {
	GameID                 int64
	QueueID                int64
	MapID                  int
	GameMode               string
	Elevated               bool // 国服 isTencentClient -> true；外服 -> false
	Region                 string
	SelfPUUID              string
	SelfTeamID             int64
	SelfIdentityCandidates []string
	EnemyChampionIDs       map[string]int64
	EnemyPlayerRefs        map[string][]string
	EnemyRosterMeta        []spellTimerEnemyRef
}

// spellTimerRuntimeDeps 允许在跨平台单元测试中完整注入所有外部依赖（时钟、截图、浮层、按键源、2999 接口等）。
type spellTimerRuntimeDeps struct {
	Supported              func() bool
	Now                    func() time.Time
	QPC                    func() (int64, int64)
	LiveClient             spellTimerLiveClient
	FetchSessionMeta       func(ctx context.Context) *spellTimerSessionMeta
	NewCapturer            func() spellTimerCapturer
	NewOverlay             func() spellTimerOverlay
	NewRasterizer          func() spellTimerTextRasterizer
	StartInput             func(ctx context.Context, o spellInputOptions) (spellInputSource, error)
	QueryTaskState         func() spellInputTaskState
	InstallTask            func(ctx context.Context) error
	LoadChampionFace       func(championKey string, championID int64) ([]float32, bool)
	LoadSpellIcon          func(spellKey string) (*MayhemPixelView, bool)
	LoadSpellBaseCooldowns func(ctx context.Context) map[string]float64
	LoadUltimateSpec       func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool)
	LoadUltimateIcon       func(ctx context.Context, spec spellTimerUltimateSpec) (*MayhemPixelView, bool)
	LoadHasteCatalog       func(ctx context.Context) *spellTimerHasteCatalog
	LookupChampionID       func(championKey string) int64
	LookupChampionIDByName func(championName string) int64
	FetchSpectatorCosmic   func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic
	FetchSpectatorPerks    func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerEnemyPerks
	LookupCachedCosmic     func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string)
	LookupCachedPerks      func(playerRefs []string, championID, primaryStyleID, subStyleID int64) spellTimerEnemyPerks
	RecordDiagnostic       func(event map[string]any)
	RunLowPriority         func(fn func())

	// 可选定时参数覆盖（为 0 时使用工单默认常量，便于单元测试加速）
	PlayerListRetryInterval time.Duration
	WindowProbeInterval     time.Duration
	ClickAPITimeout         time.Duration
	RedrawInterval          time.Duration
	ClockSyncInterval       time.Duration
	RestartCooldown         time.Duration
	FaceRetryInterval       time.Duration
	DragTrackInterval       time.Duration
	DragLowFreqInterval     time.Duration
	NotchConfirmDelays      []time.Duration
	InitialLocateDelays     []time.Duration
	HelperRestartBackoffs   []time.Duration
	RetryIntervals          []time.Duration
	WindowRebindCooldown    time.Duration
	NoSignalFirstSec        int
	NoSignalRepeatSec       int
	NoSignalMaxRestarts     int
	EquipRefreshInterval    time.Duration
}

func (d *spellTimerRuntimeDeps) fillDefaults() {
	if d.Supported == nil {
		d.Supported = func() bool { return runtime.GOOS == "windows" }
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.QPC == nil {
		d.QPC = spellInputQPC
	}
	if d.NewCapturer == nil {
		d.NewCapturer = newNativeSpellTimerCapturer
	}
	if d.NewOverlay == nil {
		d.NewOverlay = newNativeSpellTimerOverlay
	}
	if d.NewRasterizer == nil {
		d.NewRasterizer = newNativeSpellTimerTextRasterizer
	}
	if d.StartInput == nil {
		d.StartInput = startSpellInput
	}
	if d.QueryTaskState == nil {
		d.QueryTaskState = querySpellInputTask
	}
	if d.InstallTask == nil {
		d.InstallTask = installSpellInputTask
	}
	if d.RecordDiagnostic == nil {
		d.RecordDiagnostic = func(map[string]any) {}
	}
	if d.RunLowPriority == nil {
		d.RunLowPriority = withSpellTimerLowPriorityThread
	}
	if d.PlayerListRetryInterval <= 0 {
		d.PlayerListRetryInterval = spellTimerPlayerListRetryInterval
	}
	if d.WindowProbeInterval <= 0 {
		d.WindowProbeInterval = spellTimerWindowProbeInterval
	}
	if d.ClickAPITimeout <= 0 {
		d.ClickAPITimeout = spellTimerClickAPITimeout
	}
	if d.RedrawInterval <= 0 {
		d.RedrawInterval = spellTimerRedrawInterval
	}
	if d.ClockSyncInterval <= 0 {
		d.ClockSyncInterval = spellTimerClockSyncInterval
	}
	if d.RestartCooldown <= 0 {
		d.RestartCooldown = spellTimerRestartCooldown
	}
	if d.FaceRetryInterval <= 0 {
		d.FaceRetryInterval = spellTimerFaceRetryInterval
	}
	if d.DragTrackInterval <= 0 {
		d.DragTrackInterval = spellTimerDragTrackInterval
	}
	if d.DragLowFreqInterval <= 0 {
		d.DragLowFreqInterval = spellTimerDragLowFreqInterval
	}
	if len(d.NotchConfirmDelays) == 0 {
		d.NotchConfirmDelays = spellTimerNotchConfirmDelays[:]
	}
	if len(d.InitialLocateDelays) == 0 {
		d.InitialLocateDelays = spellTimerInitialLocateDelays[:]
	}
	if len(d.HelperRestartBackoffs) == 0 {
		d.HelperRestartBackoffs = spellTimerHelperRestartBackoffs[:]
	}
	if len(d.RetryIntervals) == 0 {
		d.RetryIntervals = spellTimerDefaultRetryIntervals[:]
	}
	if d.WindowRebindCooldown <= 0 {
		d.WindowRebindCooldown = spellTimerWindowRebindCooldown
	}
	if d.NoSignalFirstSec <= 0 {
		d.NoSignalFirstSec = spellTimerNoSignalFirstSec
	}
	if d.NoSignalRepeatSec <= 0 {
		d.NoSignalRepeatSec = spellTimerNoSignalRepeatSec
	}
	if d.NoSignalMaxRestarts <= 0 {
		d.NoSignalMaxRestarts = spellTimerNoSignalMaxRestarts
	}
}

// spellTimerScreenToClient 将全局屏幕物理坐标转换为游戏客户区相对物理坐标（支持非零原点与副屏负坐标）。
func spellTimerScreenToClient(screenX, screenY int, clientRC MayhemWindowRect) (float64, float64) {
	return float64(screenX - clientRC.X), float64(screenY - clientRC.Y)
}

// spellTimerPreservedState 在同一局因 max-restarts-reached 退出后暂存已记录的计时器与敌人编号，供重试成功后沿用。
type spellTimerPreservedState struct {
	gameID           int64
	tracker          *spellTimerTracker
	selfTeam         string
	enemies          []spellTimerLivePlayer
	enemyChampionIDs []int64
}

// spellTimerSessionDiagKey 用于对每局进入活动阶段上报的 spell_timer_session 做同局同结果去重。
type spellTimerSessionDiagKey struct {
	gameID  int64
	started bool
	reason  string
}

// spellTimerManager 管理敌方技能计时开关、对局阶段状态、活动会话、定时重试与管理员确认单飞锁。
type spellTimerManager struct {
	deps spellTimerRuntimeDeps

	mu                 sync.Mutex
	enabled            bool
	equipmentEnabled   bool
	phase              string
	phaseEpoch         uint64
	connected          bool
	isForeignClient    bool
	helperNeedsConfirm bool
	installBusy        bool
	active             *spellTimerSession
	lastMeta           *spellTimerSessionMeta
	nextSessionSeq     uint64
	cooldownUntil      time.Time
	cooldownGameID     int64
	lastSessionDiag    spellTimerSessionDiagKey
	hasLastSessionDiag bool

	retryTimer     *time.Timer
	retrySeq       uint64
	retryAttempt   int
	retryReason    string
	retryGameID    int64
	retryEpoch     uint64
	preservedState *spellTimerPreservedState

	settingMu sync.Mutex // 独立串行锁：保护两开关的检查/持久化/应用，锁顺序 installMu -> settingMu -> mu
	installMu sync.Mutex
}

// evaluateSessionPolicyLocked 统一判断当前是否允许建立技能计时会话（首次启动、失败重试、断线重连共用）。
func (m *spellTimerManager) evaluateSessionPolicyLocked(meta *spellTimerSessionMeta) (allowed bool, reason string) {
	if !m.deps.Supported() {
		return false, "unsupported-os"
	}
	if !m.enabled {
		return false, "disabled"
	}
	if m.helperNeedsConfirm {
		return false, "needs-confirm"
	}
	if meta == nil {
		return false, "meta-failed"
	}
	return spellTimerQueuePolicy(meta.QueueID, meta.MapID, meta.GameMode)
}

// buildSessionDiagLocked 构造每局一次性的 spell_timer_session 诊断，同一局同一结果只记一次。
func (m *spellTimerManager) buildSessionDiagLocked(meta *spellTimerSessionMeta, started bool, reason string) map[string]any {
	var gameID, queueID int64
	var mapID int
	var gameMode string
	if meta != nil {
		gameID = meta.GameID
		queueID = meta.QueueID
		mapID = meta.MapID
		gameMode = meta.GameMode
	}
	key := spellTimerSessionDiagKey{
		gameID:  gameID,
		started: started,
		reason:  reason,
	}
	if m.hasLastSessionDiag && m.lastSessionDiag == key {
		return nil
	}
	m.lastSessionDiag = key
	m.hasLastSessionDiag = true
	return map[string]any{
		"event":     "spell_timer_session",
		"queue_id":  queueID,
		"map_id":    mapID,
		"game_mode": gameMode,
		"started":   started,
		"reason":    reason,
	}
}

func newSpellTimerManager(deps spellTimerRuntimeDeps) *spellTimerManager {
	deps.fillDefaults()
	return &spellTimerManager{
		deps: deps,
	}
}

func (m *spellTimerManager) emitRetryDiag(attempt int, reason, result string) {
	if attempt <= 0 || reason == "" {
		return
	}
	m.deps.RecordDiagnostic(map[string]any{
		"event":   "spell_timer_retry",
		"attempt": attempt,
		"reason":  reason,
		"result":  result,
	})
}

func (m *spellTimerManager) retryDelayLocked(attempt int) time.Duration {
	intervals := m.deps.RetryIntervals
	if len(intervals) == 0 {
		intervals = spellTimerDefaultRetryIntervals[:]
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(intervals) {
		idx = len(intervals) - 1
	}
	if intervals[idx] < 0 {
		return 0
	}
	return intervals[idx]
}

// cancelRetryLocked 取消已排程的重试定时器；若 recordCanceled 为 true 且有进行中的重试，返回待记录的 canceled 诊断事件。
func (m *spellTimerManager) cancelRetryLocked(recordCanceled bool) map[string]any {
	var diag map[string]any
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
	if recordCanceled && m.retryAttempt > 0 && m.retryReason != "" {
		diag = map[string]any{
			"event":   "spell_timer_retry",
			"attempt": m.retryAttempt,
			"reason":  m.retryReason,
			"result":  "canceled",
		}
	}
	m.retrySeq++
	m.retryAttempt = 0
	m.retryReason = ""
	m.retryGameID = 0
	m.retryEpoch = 0
	return diag
}

func (m *spellTimerManager) scheduleRetryLocked(attempt int, reason string, gameID int64, epoch uint64) {
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
	m.retrySeq++
	seq := m.retrySeq
	m.retryAttempt = attempt
	m.retryReason = reason
	m.retryGameID = gameID
	m.retryEpoch = epoch
	delay := m.retryDelayLocked(attempt)
	m.retryTimer = time.AfterFunc(delay, func() {
		defer recoverPanic("spell_timer.retry_timer")
		m.onRetryTimer(seq, attempt, reason, gameID, epoch)
	})
}

func (m *spellTimerManager) onRetryTimer(seq uint64, attempt int, reason string, gameID int64, epoch uint64) {
	if reason == "session-meta-failed" {
		m.onSessionMetaRetryTimer(seq, attempt, reason, epoch)
		return
	}

	m.mu.Lock()
	if seq != m.retrySeq {
		m.mu.Unlock()
		return
	}
	m.retryTimer = nil
	m.retrySeq++
	allowed, _ := m.evaluateSessionPolicyLocked(m.lastMeta)
	canStart := epoch == m.retryEpoch &&
		isSpellTimerActivePhase(m.phase) &&
		m.active == nil &&
		m.lastMeta != nil &&
		m.lastMeta.GameID == gameID &&
		allowed
	if !canStart {
		m.retryAttempt = 0
		m.retryReason = ""
		m.retryGameID = 0
		m.retryEpoch = 0
		m.mu.Unlock()
		m.emitRetryDiag(attempt, reason, "canceled")
		return
	}
	// 重试到点必须能真正启动，不被旧的 RestartCooldown 挡住。
	m.cooldownUntil = time.Time{}
	m.cooldownGameID = 0
	var preserved *spellTimerPreservedState
	if m.preservedState != nil && m.preservedState.gameID == m.lastMeta.GameID {
		preserved = m.preservedState
	}
	// 本次重试交给会话上报结果，管理器不再保留，避免同一次重试记两条诊断。
	m.retryAttempt = 0
	m.retryReason = ""
	m.retryGameID = 0
	m.retryEpoch = 0
	m.startSessionLocked(*m.lastMeta, attempt, reason, preserved)
	m.mu.Unlock()
}

func (m *spellTimerManager) onSessionMetaRetryTimer(seq uint64, attempt int, reason string, epoch uint64) {
	m.mu.Lock()
	if seq != m.retrySeq {
		m.mu.Unlock()
		return
	}
	m.retryTimer = nil
	canFetch := epoch == m.retryEpoch &&
		m.enabled &&
		m.deps.Supported() &&
		isSpellTimerActivePhase(m.phase) &&
		m.active == nil &&
		m.lastMeta == nil &&
		!m.helperNeedsConfirm
	if !canFetch {
		m.retrySeq++
		m.retryAttempt = 0
		m.retryReason = ""
		m.retryGameID = 0
		m.retryEpoch = 0
		m.mu.Unlock()
		m.emitRetryDiag(attempt, reason, "canceled")
		return
	}
	fetchMeta := m.deps.FetchSessionMeta
	m.mu.Unlock()

	var meta *spellTimerSessionMeta
	if fetchMeta != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		meta = fetchMeta(ctx)
		cancel()
	}

	m.mu.Lock()
	if seq != m.retrySeq {
		m.mu.Unlock()
		return
	}
	stillValid := epoch == m.retryEpoch &&
		m.enabled &&
		m.deps.Supported() &&
		isSpellTimerActivePhase(m.phase) &&
		m.active == nil &&
		!m.helperNeedsConfirm
	if !stillValid {
		m.retrySeq++
		m.retryAttempt = 0
		m.retryReason = ""
		m.retryGameID = 0
		m.retryEpoch = 0
		m.mu.Unlock()
		m.emitRetryDiag(attempt, reason, "canceled")
		return
	}
	if meta == nil {
		m.scheduleRetryLocked(attempt+1, reason, 0, epoch)
		m.mu.Unlock()
		m.emitRetryDiag(attempt, reason, "failed")
		return
	}
	copied := *meta
	m.lastMeta = &copied
	allowed, policyReason := m.evaluateSessionPolicyLocked(m.lastMeta)
	if !allowed {
		sessionDiag := m.buildSessionDiagLocked(m.lastMeta, false, policyReason)
		m.retrySeq++
		m.retryAttempt = 0
		m.retryReason = ""
		m.retryGameID = 0
		m.retryEpoch = 0
		m.mu.Unlock()
		if sessionDiag != nil {
			m.deps.RecordDiagnostic(sessionDiag)
		}
		m.emitRetryDiag(attempt, reason, "canceled")
		return
	}
	sessionDiag := m.buildSessionDiagLocked(m.lastMeta, true, "started")
	m.retrySeq++
	m.retryAttempt = 0
	m.retryReason = ""
	m.retryGameID = 0
	m.retryEpoch = 0
	m.cooldownUntil = time.Time{}
	m.cooldownGameID = 0
	var preserved *spellTimerPreservedState
	if m.preservedState != nil && m.preservedState.gameID == m.lastMeta.GameID {
		preserved = m.preservedState
	}
	m.startSessionLocked(*m.lastMeta, 0, "", preserved)
	m.mu.Unlock()
	if sessionDiag != nil {
		m.deps.RecordDiagnostic(sessionDiag)
	}
	m.emitRetryDiag(attempt, reason, "started")
}

func (m *spellTimerManager) SetEnabledFlag(enabled bool) {
	var cancelDiag map[string]any
	m.mu.Lock()
	m.enabled = enabled
	if !enabled {
		cancelDiag = m.cancelRetryLocked(true)
		m.preservedState = nil
		m.stopSessionLocked("disabled")
	}
	m.mu.Unlock()
	if cancelDiag != nil {
		m.deps.RecordDiagnostic(cancelDiag)
	}
}

func (m *spellTimerManager) IsEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *spellTimerManager) CurrentPhase() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.phase
}

func (m *spellTimerManager) NextPhaseEpoch() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phaseEpoch++
	return m.phaseEpoch
}

func (m *spellTimerManager) MarkConnected() {
	m.mu.Lock()
	m.connected = true
	m.mu.Unlock()
}

func (m *spellTimerManager) HasActiveSession() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

// SetClientContextWithEpoch 仅在代次未变更且仍处于连接状态时写入区服判断，防止迟到结果覆盖已断开状态。
func (m *spellTimerManager) SetClientContextWithEpoch(epoch uint64, connected, isForeign bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if epoch != m.phaseEpoch || !m.connected {
		return false
	}
	m.connected = connected
	m.isForeignClient = isForeign
	return true
}

func (m *spellTimerManager) SetClientContext(connected, isForeign bool) {
	var cancelDiag map[string]any
	m.mu.Lock()
	m.connected = connected
	m.isForeignClient = isForeign
	if !connected {
		m.phaseEpoch++
		m.phase = ""
		m.lastMeta = nil
		m.hasLastSessionDiag = false
		m.cooldownUntil = time.Time{}
		m.cooldownGameID = 0
		m.preservedState = nil
		cancelDiag = m.cancelRetryLocked(true)
		m.stopSessionLocked("disconnected")
	}
	m.mu.Unlock()
	if cancelDiag != nil {
		m.deps.RecordDiagnostic(cancelDiag)
	}
}

func (m *spellTimerManager) MarkNeedsConfirm() {
	var cancelDiag map[string]any
	m.mu.Lock()
	m.helperNeedsConfirm = true
	cancelDiag = m.cancelRetryLocked(true)
	m.mu.Unlock()
	if cancelDiag != nil {
		m.deps.RecordDiagnostic(cancelDiag)
	}
}

func (m *spellTimerManager) ClearNeedsConfirm() {
	m.mu.Lock()
	m.helperNeedsConfirm = false
	m.cooldownUntil = time.Time{}
	m.mu.Unlock()
}

func isSpellTimerConfirmBlockedPhase(phase string) bool {
	switch strings.TrimSpace(phase) {
	case "GameStart", "InProgress", "Reconnect":
		return true
	default:
		return false
	}
}

func isSpellTimerActivePhase(phase string) bool {
	switch strings.TrimSpace(phase) {
	case "InProgress", "Reconnect":
		return true
	default:
		return false
	}
}

// HandlePhase 更新对局阶段（同步调用自动推进单调代次）。
func (m *spellTimerManager) HandlePhase(phase string, meta *spellTimerSessionMeta) {
	m.mu.Lock()
	m.phaseEpoch++
	epoch := m.phaseEpoch
	diags := m.handlePhaseLocked(epoch, phase, meta)
	m.mu.Unlock()
	for _, d := range diags {
		m.deps.RecordDiagnostic(d)
	}
}

// HandlePhaseWithEpoch 按单调代次更新对局阶段；若异步查询期间代次已变化则直接丢弃。
func (m *spellTimerManager) HandlePhaseWithEpoch(epoch uint64, phase string, meta *spellTimerSessionMeta) {
	m.mu.Lock()
	if epoch != m.phaseEpoch {
		m.mu.Unlock()
		return
	}
	diags := m.handlePhaseLocked(epoch, phase, meta)
	m.mu.Unlock()
	for _, d := range diags {
		m.deps.RecordDiagnostic(d)
	}
}

func (m *spellTimerManager) handlePhaseLocked(epoch uint64, phase string, meta *spellTimerSessionMeta) []map[string]any {
	var diags []map[string]any
	addDiag := func(d map[string]any) {
		if d != nil {
			diags = append(diags, d)
		}
	}

	m.phase = strings.TrimSpace(phase)
	if !isSpellTimerActivePhase(m.phase) {
		m.lastMeta = nil
		m.hasLastSessionDiag = false
		m.cooldownUntil = time.Time{}
		m.cooldownGameID = 0
		m.preservedState = nil
		addDiag(m.cancelRetryLocked(true))
		m.stopSessionLocked("phase-left:" + m.phase)
		return diags
	}
	if meta != nil {
		if m.lastMeta != nil && meta.GameID != 0 && m.lastMeta.GameID != 0 && meta.GameID != m.lastMeta.GameID {
			// 换局：取消旧局重试并清空旧局保留状态与一次性会话诊断标记
			addDiag(m.cancelRetryLocked(true))
			m.preservedState = nil
			m.cooldownUntil = time.Time{}
			m.cooldownGameID = 0
			m.hasLastSessionDiag = false
		} else if m.preservedState != nil && meta.GameID != 0 && m.preservedState.gameID != meta.GameID {
			m.preservedState = nil
		}
		copied := *meta
		m.lastMeta = &copied
	}

	allowed, policyReason := m.evaluateSessionPolicyLocked(m.lastMeta)
	if !allowed {
		addDiag(m.buildSessionDiagLocked(m.lastMeta, false, policyReason))
		switch policyReason {
		case "meta-failed":
			// session 读取失败（meta 为 nil）：按同样重试节奏重读，直到成功或离开对局
			if m.active == nil {
				m.scheduleRetryLocked(1, "session-meta-failed", 0, epoch)
			}
		case "map-unsupported", "entertainment-mode":
			addDiag(m.cancelRetryLocked(true))
			m.preservedState = nil
			m.stopSessionLocked("queue-not-allowed")
		default:
			addDiag(m.cancelRetryLocked(true))
		}
		return diags
	}

	// 同一 gameId 已有运行中的会话时不重复重启
	if m.active != nil && m.active.meta.GameID == m.lastMeta.GameID && m.lastMeta.GameID != 0 {
		addDiag(m.buildSessionDiagLocked(m.lastMeta, true, "started"))
		addDiag(m.cancelRetryLocked(true))
		return diags
	}
	if m.active != nil && m.lastMeta.GameID == 0 {
		addDiag(m.buildSessionDiagLocked(m.lastMeta, true, "started"))
		addDiag(m.cancelRetryLocked(true))
		return diags
	}
	// 若同局刚因异常退出处于冷却期，跳过阶段事件触发的快速重开（定时重试不受冷却期限制）
	if m.cooldownGameID == m.lastMeta.GameID && !m.cooldownUntil.IsZero() && m.deps.Now().Before(m.cooldownUntil) {
		return diags
	}
	addDiag(m.buildSessionDiagLocked(m.lastMeta, true, "started"))
	addDiag(m.cancelRetryLocked(true))
	var preserved *spellTimerPreservedState
	if m.preservedState != nil && m.preservedState.gameID == m.lastMeta.GameID {
		preserved = m.preservedState
	}
	m.startSessionLocked(*m.lastMeta, 0, "", preserved)
	return diags
}

// TryStartIfInGame 在 InProgress 期间中途打开开关或补确认后尝试立即建立会话（前提：允许队列且无需弹窗）。
func (m *spellTimerManager) TryStartIfInGame() {
	var diags []map[string]any
	m.mu.Lock()
	if !isSpellTimerActivePhase(m.phase) || m.lastMeta == nil {
		m.mu.Unlock()
		return
	}
	allowed, policyReason := m.evaluateSessionPolicyLocked(m.lastMeta)
	if !allowed {
		if d := m.buildSessionDiagLocked(m.lastMeta, false, policyReason); d != nil {
			diags = append(diags, d)
		}
		m.mu.Unlock()
		for _, d := range diags {
			m.deps.RecordDiagnostic(d)
		}
		return
	}
	if m.active != nil {
		m.mu.Unlock()
		return
	}
	if m.cooldownGameID == m.lastMeta.GameID && !m.cooldownUntil.IsZero() && m.deps.Now().Before(m.cooldownUntil) {
		m.mu.Unlock()
		return
	}
	if d := m.buildSessionDiagLocked(m.lastMeta, true, "started"); d != nil {
		diags = append(diags, d)
	}
	if d := m.cancelRetryLocked(true); d != nil {
		diags = append(diags, d)
	}
	var preserved *spellTimerPreservedState
	if m.preservedState != nil && m.preservedState.gameID == m.lastMeta.GameID {
		preserved = m.preservedState
	}
	m.startSessionLocked(*m.lastMeta, 0, "", preserved)
	m.mu.Unlock()
	for _, d := range diags {
		m.deps.RecordDiagnostic(d)
	}
}

// onSessionInputStarted 在会话成功建立按键源后由会话回调（不得持 s.mu），清除重试和暂存状态并上报重试成功诊断。
func (m *spellTimerManager) onSessionInputStarted(s *spellTimerSession) {
	var retryDiag map[string]any
	m.mu.Lock()
	if m.active == s {
		s.inputStarted = true
		m.cooldownUntil = time.Time{}
		m.cooldownGameID = 0
		m.preservedState = nil
		if s.fromRetryAttempt > 0 && !s.retryReported {
			s.retryReported = true
			retryDiag = map[string]any{
				"event":   "spell_timer_retry",
				"attempt": s.fromRetryAttempt,
				"reason":  s.fromRetryReason,
				"result":  "started",
			}
			if m.retryTimer == nil {
				m.retryAttempt = 0
				m.retryReason = ""
				m.retryGameID = 0
				m.retryEpoch = 0
			}
		}
	}
	m.mu.Unlock()
	if retryDiag != nil {
		m.deps.RecordDiagnostic(retryDiag)
	}
}

// onSessionFinished 由会话 cleanup 调用（不得持 s.mu），仅当 m.active == s 时置空并按结束原因决定是否进入定时重试。
func (m *spellTimerManager) onSessionFinished(s *spellTimerSession, reason string, failureExit bool, preserved *spellTimerPreservedState) {
	var diags []map[string]any
	m.mu.Lock()
	if s.fromRetryAttempt > 0 && !s.retryReported {
		s.retryReported = true
		result := "canceled"
		if reason == "start-failed" || reason == "max-restarts-reached" || reason == "not-installed" {
			result = "failed"
		}
		diags = append(diags, map[string]any{
			"event":   "spell_timer_retry",
			"attempt": s.fromRetryAttempt,
			"reason":  s.fromRetryReason,
			"result":  result,
		})
	}
	if m.active == s {
		m.active = nil
		if failureExit {
			m.cooldownGameID = s.meta.GameID
			m.cooldownUntil = m.deps.Now().Add(m.deps.RestartCooldown)
		}
		if reason == "max-restarts-reached" && preserved != nil && preserved.tracker != nil {
			m.preservedState = preserved
		}
		retryable := reason == "start-failed" || reason == "max-restarts-reached"
		policyAllowed, _ := m.evaluateSessionPolicyLocked(m.lastMeta)
		canRetry := retryable &&
			isSpellTimerActivePhase(m.phase) &&
			m.lastMeta != nil &&
			m.lastMeta.GameID == s.meta.GameID &&
			policyAllowed
		if canRetry {
			nextAttempt := 1
			if s.fromRetryAttempt > 0 && !s.inputStarted {
				nextAttempt = s.fromRetryAttempt + 1
			}
			m.scheduleRetryLocked(nextAttempt, reason, s.meta.GameID, m.phaseEpoch)
		} else {
			if d := m.cancelRetryLocked(true); d != nil {
				diags = append(diags, d)
			}
			if reason != "max-restarts-reached" {
				m.preservedState = nil
			}
		}
	}
	m.mu.Unlock()
	for _, d := range diags {
		m.deps.RecordDiagnostic(d)
	}
}

func (m *spellTimerManager) Stop(reason string) {
	m.mu.Lock()
	cancelDiag := m.cancelRetryLocked(true)
	m.preservedState = nil
	s := m.detachSessionLocked()
	m.mu.Unlock()
	if cancelDiag != nil {
		m.deps.RecordDiagnostic(cancelDiag)
	}
	if s != nil {
		s.stop(reason)
	}
}

func (m *spellTimerManager) stopSessionLocked(reason string) {
	s := m.detachSessionLocked()
	if s != nil {
		go func(sess *spellTimerSession, stopReason string) {
			defer recoverPanic("spell_timer.session_stop")
			sess.stop(stopReason)
		}(s, reason)
	}
}

func (m *spellTimerManager) detachSessionLocked() *spellTimerSession {
	s := m.active
	m.active = nil
	return s
}

func (m *spellTimerManager) startSessionLocked(meta spellTimerSessionMeta, retryAttempt int, retryReason string, preserved *spellTimerPreservedState) {
	if old := m.active; old != nil {
		go func(prev *spellTimerSession) {
			defer recoverPanic("spell_timer.session_replace_stop")
			prev.stop("replaced")
		}(old)
	}
	m.nextSessionSeq++
	ctx, cancel := context.WithCancel(context.Background())
	s := &spellTimerSession{
		seq:              m.nextSessionSeq,
		manager:          m,
		deps:             m.deps,
		meta:             meta,
		fromRetryAttempt: retryAttempt,
		fromRetryReason:  retryReason,
		preserved:        preserved,
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		clickWorkerDone:  make(chan struct{}),
		clickNotify:      make(chan struct{}, 1),
		inputActionCh:    make(chan spellTimerInputAction, 2),
		startedAt:        m.deps.Now(),
		spellIcons:       make(map[string]*MayhemPixelView),
		missingIcons:     make(map[string]bool),
		equip:            newSpellTimerEquipmentRuntime(m.equipmentEnabled),
	}
	m.active = s
	go func() {
		defer recoverPanic("spell_timer.session_run")
		s.run()
	}()
}

// spellTimerInputAction 表示由 1Hz 维护节拍请求主事件循环串行执行的输入源切换动作（避免并发操作 s.input）。
type spellTimerInputAction struct {
	kind   string // "rebind" | "no-signal"
	target spellTimerWindowInfo
}

// spellTimerSession 代表单场召唤师峡谷/训练模式对局的完整计时会话。
// 锁顺序规范：overlayMu 永远先于 mu；manager.mu 永远不与 mu 嵌套持有。
type spellTimerSession struct {
	seq              uint64
	manager          *spellTimerManager
	deps             spellTimerRuntimeDeps
	meta             spellTimerSessionMeta
	fromRetryAttempt int                       // >0 表示由管理器第几次重试启动
	fromRetryReason  string                    // 触发本次重试的原因
	preserved        *spellTimerPreservedState // 同局 max-restarts-reached 后沿用的计时状态
	inputStarted     bool                      // 仅在 manager.mu 下读写：本次会话是否已成功建立按键源
	retryReported    bool                      // 仅在 manager.mu 下读写：本次重试结果是否已上报诊断
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	clickWorkerDone  chan struct{}
	clickNotify      chan struct{}
	inputActionCh    chan spellTimerInputAction
	faceRetryWG      sync.WaitGroup
	equipWG          sync.WaitGroup
	stopOnce         sync.Once
	startedAt        time.Time

	overlayMu sync.Mutex
	mu        sync.Mutex

	stopReason            string
	failureExit           bool
	capturer              spellTimerCapturer
	overlay               spellTimerOverlay
	rasterizer            spellTimerTextRasterizer
	input                 spellInputSource
	inputGen              uint64 // 输入源代次，切源即递增以丢弃旧源迟到事件
	boundHWND             uintptr
	boundPID              uint32
	restartingInput       bool
	pendingRebindHWND     uintptr
	pendingRebindPID      uint32
	pendingRebindStreak   int
	lastWindowRebindAt    time.Time
	lastNoSignalFGSec     int
	tracker               *spellTimerTracker
	selfTeam              string
	enemies               []spellTimerLivePlayer
	enemyChampionIDs      []int64
	enemyTemplates        []spellTimerEnemy
	spellIcons            map[string]*MayhemPixelView
	missingIcons          map[string]bool
	hasteCatalog          *spellTimerHasteCatalog
	ultSpecs              map[int64]spellTimerUltimateSpec
	lastEventTabSeq       uint64
	lastCalibTabSeq       uint64
	layout                spellTimerLayout
	notchOffsetX          float64 // 校准后 panel.cx - notch.cx，保证缺口小图校正误差 <= 1px
	notchOffsetY          float64 // 校准后 panel.line - notch.line
	calibrated            bool
	locating              bool
	lastClientRect        MayhemWindowRect
	hasLastKnownPanel     bool
	lastKnownPanel        spellTimerPanel
	lastKnownClientW      int
	lastKnownClientH      int
	tabDown               bool
	tabSeq                uint64
	overlayVisible        bool
	renderer              *spellTimerRenderer
	lastShownFrame        *spellTimerOverlayFrame
	lastShownOrigin       image.Point
	lastShownPanel        spellTimerPanel
	lastOverlayPos        image.Point
	trackSeq              uint64
	activeTrackTab        uint64
	trackStopCh           chan struct{}
	panelDragging         bool
	pendingClicks         []spellInputEvent
	clickQueue            []spellInputEvent
	baseGameTime          float64
	baseQPC               int64
	qpcFreq               int64
	hasBaseTime           bool
	helperRestarts        int
	locateAttempts        int
	locateSuccesses       int
	clickTotal            int
	clickRecorded         int
	clickCanceled         int
	captureCount          int
	captureTotalMs        int64
	capturePeakPixelBytes int64
	redrawCount           int
	redrawTotalMs         int64
	tabCount              int
	hasFirstTab           bool
	firstTabMs            int64
	clickEvents           int
	clickMiss             int
	fgMatchSec            int
	fgOtherSec            int
	windowRebinds         int
	noSignalRestarts      int
	overlayShows          int
	overlayShowFailed     int
	equip                 spellTimerEquipmentRuntime
}

// stopPanelTrackingLocked 立即终止正在运行的面板拖动跟踪并清空拖动标志（需持 s.mu）。
func (s *spellTimerSession) stopPanelTrackingLocked() {
	s.trackSeq++
	s.activeTrackTab = 0
	s.panelDragging = false
	if s.trackStopCh != nil {
		close(s.trackStopCh)
		s.trackStopCh = nil
	}
}

// pruneAndHasActiveTimersLocked 清理已到达最晚就绪时间的技能记录（含相对计时）并返回是否仍有未就绪计时（需持 s.mu）。
func (s *spellTimerSession) pruneAndHasActiveTimersLocked() bool {
	if s.tracker == nil {
		return false
	}
	s.tracker.PruneExpiredAt(s.currentGameTimeLocked(), s.currentMonoSecLocked())
	return s.tracker.HasAny()
}

func (s *spellTimerSession) currentMonoSecLocked() float64 {
	nowQPC, freq := s.deps.QPC()
	if freq <= 0 {
		freq = s.qpcFreq
	}
	if freq <= 0 {
		freq = 1_000_000
	}
	return float64(nowQPC) / float64(freq)
}

func (s *spellTimerSession) applyGameTimeCalibrationLocked(gameTime float64, midQPC int64) int {
	if gameTime < 0 {
		gameTime = 0
	}
	s.baseGameTime = gameTime
	s.baseQPC = midQPC
	s.hasBaseTime = true
	if s.tracker == nil {
		return 0
	}
	freq := float64(s.qpcFreq)
	if freq <= 0 {
		freq = 1_000_000
	}
	return s.tracker.ResolveGameTime(gameTime, float64(midQPC)/freq)
}

func spellTimerHitKindString(k spellTimerHitKind) string {
	switch k {
	case spellTimerHitUltimate:
		return "ultimate"
	case spellTimerHitQuest:
		return "quest_teleport"
	default:
		return "summoner"
	}
}

// hideTimerOverlay 仅隐藏敌方技能计时卡浮层，不关闭独立的 Tab 装备价值穿透窗；
// 若装备价值窗口仍可见则保持面板拖动跟踪不中断（严格遵守 overlayMu -> mu）。
func (s *spellTimerSession) hideTimerOverlay() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.overlayVisible = false
	if !s.hasEquipmentOverlayVisibleLocked() {
		s.stopPanelTrackingLocked()
	}
	ov := s.overlay
	s.mu.Unlock()
	if ov != nil {
		ov.Hide()
	}
	s.overlayMu.Unlock()
}

// hideOverlay 统一持 overlayMu -> mu 隐藏全部浮层（计时卡与四块装备价值窗）、取消在途装备请求并停止面板拖动跟踪。
func (s *spellTimerSession) hideOverlay() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.overlayVisible = false
	s.cancelEquipFetchLocked()
	s.stopPanelTrackingLocked()
	ov := s.overlay
	equipHideOvs, equipHideCount := s.collectEquipmentHideOverlaysLocked()
	s.mu.Unlock()
	if ov != nil {
		ov.Hide()
	}
	for i := 0; i < equipHideCount; i++ {
		equipHideOvs[i].Hide()
	}
	s.overlayMu.Unlock()
}

func (s *spellTimerSession) stop(reason string) {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopReason = reason
		inp := s.input
		s.tabDown = false
		s.tabSeq++
		s.pendingClicks = nil
		s.mu.Unlock()

		s.hideOverlay()
		s.cancel()
		if inp != nil {
			_ = inp.Close()
		}
		<-s.done
	})
}

func (s *spellTimerSession) run() {
	completed := false
	defer close(s.done)
	defer s.cleanup()
	defer func() {
		if !completed {
			s.mu.Lock()
			s.failureExit = true
			if s.stopReason == "" {
				s.stopReason = "panic"
			}
			s.mu.Unlock()
		}
	}()
	defer recoverPanic("spell_timer.session_run")

	// 启动单一有序点击处理协程（会话结束时必退出；异常时取消会话 ctx 让主循环收尾）
	go func() {
		workerCompleted := false
		defer close(s.clickWorkerDone)
		defer func() {
			if !workerCompleted {
				s.mu.Lock()
				s.failureExit = true
				if s.stopReason == "" {
					s.stopReason = "click-worker-panic"
				}
				s.mu.Unlock()
				s.cancel()
			}
		}()
		defer recoverPanic("spell_timer.click_worker")
		s.runClickWorker()
		workerCompleted = true
	}()

	if s.deps.LiveClient == nil {
		completed = true
		return
	}

	// 1. 轮询 /liveclientdata/playerlist 直到成功（加载画面期间静默重试，不刷错误日志）
	selfTeam, enemies, allies, ok := s.waitForEnemyRoster()
	if !ok {
		completed = true
		return
	}
	s.mu.Lock()
	s.selfTeam = selfTeam
	s.equip.allies = allies
	s.mu.Unlock()
	s.prepareEnemyAssets(enemies)

	// 2. 启动星界洞悉来源查询（外服一次 spectator-v5；国服只读内存缓存）
	s.resolveInitialCosmic(enemies)

	// 3. 在锁外建立截图器与浮层对象，避免外部回调异常时持锁导致恢复清理死锁
	capr := s.deps.NewCapturer()
	ov := s.deps.NewOverlay()
	rast := s.deps.NewRasterizer()
	_, freq := s.deps.QPC()
	if freq <= 0 {
		freq = 1_000_000
	}
	s.mu.Lock()
	s.capturer = capr
	s.overlay = ov
	s.rasterizer = rast
	s.qpcFreq = freq
	s.mu.Unlock()

	// 4. 启动按键源（先等待有效游戏窗口句柄；意外断开按 1/2/4s 退避最多重启 2 次）
	if !s.startInputSource() {
		completed = true
		return
	}

	// 4.5 会话就绪时异步校准一次对局时间，并记录一次 gamestats 是否可读的探测诊断（不阻塞启动、不加新轮询）
	go func() {
		defer recoverPanic("spell_timer.gamestats_probe")
		s.probeGameTimeAtStart()
	}()

	// 5. 启动后台定时维护协程（每秒重画可见浮层、10 秒校对局时间）
	go func() {
		defer recoverPanic("spell_timer.maintenance")
		s.runPeriodicMaintenance()
	}()

	// 6. 主事件循环：消费按键事件与 1Hz 维护协程投递的输入源重绑/无信号自愈动作
	for {
		s.mu.Lock()
		inp := s.input
		curGen := s.inputGen
		s.mu.Unlock()
		if inp == nil {
			completed = true
			return
		}
		select {
		case <-s.ctx.Done():
			completed = true
			return
		case act := <-s.inputActionCh:
			if !s.handleInputAction(act) {
				completed = true
				return
			}
			continue
		case ev, open := <-inp.Events():
			if !open || ev.Kind == "closed" {
				if s.ctx.Err() != nil {
					completed = true
					return
				}
				select {
				case act := <-s.inputActionCh:
					if !s.handleInputAction(act) {
						completed = true
						return
					}
					continue
				default:
				}
				if !s.handleHelperDisconnected() {
					completed = true
					return
				}
				continue
			}
			s.handleInputEvent(ev, curGen)
		}
	}
}

func (s *spellTimerSession) cleanup() {
	// 先取消 ctx，并在 s.mu 锁内置单向关停位 equip.closed、递增代次、取消在途装备任务，再解锁等待协程退出；
	// 期间禁止设置重启、旧校验回写和窗口复活，并与锁内 equipWG.Add 彻底消除 WaitGroup 竞态。
	s.cancel()
	s.mu.Lock()
	s.equip.closed = true
	s.equip.gen++
	s.cancelEquipFetchLocked()
	s.equip.rowVerifyInFlight = false
	s.equip.rowVerifyToken++
	s.mu.Unlock()
	<-s.clickWorkerDone
	s.faceRetryWG.Wait()
	s.equipWG.Wait()

	// 统一在 overlayMu 保护下隐藏并释放浮层（含独立装备穿透窗），再释放输入源、截图器与光栅器
	s.overlayMu.Lock()
	s.mu.Lock()
	inp := s.input
	s.input = nil
	ov := s.overlay
	s.overlay = nil
	s.overlayVisible = false
	s.cancelEquipFetchLocked()
	s.equip.gen++
	equipOvs, equipOvCount := s.collectAndResetEquipmentOverlaysLocked()
	equipRend := s.equip.renderer
	s.equip.renderer = nil
	s.equip.hasSnapshot = false
	s.equip.hasRendered = false
	s.equip.snapshot = spellTimerEquipmentSnapshot{}
	s.equip.allies = nil
	s.equip.allyTemplates = nil
	s.equip.allyAssetsLoaded = false
	s.equip.allyRows = spellTimerEquipUnknownRows
	s.equip.allyRowsValid = false
	s.equip.allyRowsNeedVerify = false
	s.equip.enemyRowsNeedVerify = false
	s.equip.enemyRowsTrusted = false
	s.equip.focusLostHold = false
	s.stopPanelTrackingLocked()
	capr := s.capturer
	s.capturer = nil
	rast := s.rasterizer
	s.rasterizer = nil
	rend := s.renderer
	s.renderer = nil
	s.lastShownFrame = nil
	s.lastShownOrigin = image.Point{}
	reason := s.stopReason
	if reason == "" {
		reason = "ended"
	}
	failureExit := s.failureExit
	var preserved *spellTimerPreservedState
	if reason == "max-restarts-reached" && s.tracker != nil && len(s.enemies) > 0 {
		preserved = &spellTimerPreservedState{
			gameID:           s.meta.GameID,
			tracker:          s.tracker,
			selfTeam:         s.selfTeam,
			enemies:          append([]spellTimerLivePlayer(nil), s.enemies...),
			enemyChampionIDs: append([]int64(nil), s.enemyChampionIDs...),
		}
	}
	firstTabMs := int64(-1)
	if s.hasFirstTab {
		firstTabMs = s.firstTabMs
	}
	equipPillCachePeakBytes := s.equip.pillCachePeakBytes
	summary := map[string]any{
		"event":                              "spell_timer_summary",
		"queue_id":                           s.meta.QueueID,
		"map_id":                             s.meta.MapID,
		"elevated":                           s.meta.Elevated,
		"duration_ms":                        s.deps.Now().Sub(s.startedAt).Milliseconds(),
		"locate_attempts":                    s.locateAttempts,
		"locate_successes":                   s.locateSuccesses,
		"clicks":                             s.clickTotal,
		"recorded":                           s.clickRecorded,
		"canceled":                           s.clickCanceled,
		"helper_restarts":                    s.helperRestarts,
		"captures":                           s.captureCount,
		"capture_total_ms":                   s.captureTotalMs,
		"capture_peak_pixel_bytes":           s.capturePeakPixelBytes,
		"redraws":                            s.redrawCount,
		"redraw_total_ms":                    s.redrawTotalMs,
		"tab_count":                          s.tabCount,
		"first_tab_ms":                       firstTabMs,
		"click_events":                       s.clickEvents,
		"click_miss":                         s.clickMiss,
		"fg_match_sec":                       s.fgMatchSec,
		"fg_other_sec":                       s.fgOtherSec,
		"window_rebinds":                     s.windowRebinds,
		"no_signal_restarts":                 s.noSignalRestarts,
		"overlay_shows":                      s.overlayShows,
		"overlay_show_failed":                s.overlayShowFailed,
		"equip_fetches":                      s.equip.fetchCount,
		"equip_renders":                      s.equip.renderCount,
		"equip_shows":                        s.equip.showCount,
		"equip_show_failed":                  s.equip.showFailedCount,
		"equip_moves":                        s.equip.moveCount,
		"equip_static_reuses":                s.equip.staticReuseCount,
		"equip_strip_captures":               s.equip.stripCaptures,
		"equip_submitted_pixels_peak_bytes":  s.equip.submittedPixelsPeakBytes,
		"equip_submitted_pixels_total_bytes": s.equip.submittedPixelsTotalBytes,
		"equip_pill_cache_peak_bytes":        equipPillCachePeakBytes,
		"reason":                             reason,
	}
	s.mu.Unlock()
	if ov != nil {
		ov.Hide()
		ov.Close()
	}
	for i := 0; i < equipOvCount; i++ {
		equipOvs[i].Hide()
		equipOvs[i].Close()
	}
	s.overlayMu.Unlock()

	if inp != nil {
		_ = inp.Close()
	}
	if capr != nil {
		capr.Close()
	}
	if closer, ok := rast.(interface{ Close() }); ok && rast != nil {
		closer.Close()
	}
	if rend != nil {
		rend.Reset()
	}
	if equipRend != nil {
		// 清理前在 s.mu / overlayMu 之外兜底核对一次模板保留字节峰值，防止 Reset 先行清空。
		if curBytes := equipRend.pillCacheRetainedBytes(); curBytes > equipPillCachePeakBytes {
			equipPillCachePeakBytes = curBytes
			summary["equip_pill_cache_peak_bytes"] = equipPillCachePeakBytes
		}
		equipRend.Reset()
	}

	// 不持 s.mu，通知 manager 仅当 m.active == s 时释放占位并按结束原因决定是否重试
	if s.manager != nil {
		s.manager.onSessionFinished(s, reason, failureExit, preserved)
	}

	s.deps.RecordDiagnostic(summary)
}

func (s *spellTimerSession) waitForEnemyRoster() (string, []spellTimerLivePlayer, []spellTimerLivePlayer, bool) {
	for {
		reqCtx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
		players, err := s.deps.LiveClient.FetchPlayerList(reqCtx)
		cancel()
		if (err != nil || len(players) == 0) && s.ctx.Err() == nil {
			if allClient, ok := s.deps.LiveClient.(spellTimerAllGameDataClient); ok && allClient != nil {
				allCtx, allCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				allData, allErr := allClient.FetchAllGameData(allCtx)
				allCancel()
				if allErr == nil && allData.HasPlayers && len(allData.Players) > 0 {
					players, err = allData.Players, nil
				}
			}
		}
		if err == nil && len(players) > 0 {
			selfTeam, enemies := selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, "")
			if len(enemies) == 0 {
				nameCtx, nameCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				activeName, _ := s.deps.LiveClient.FetchActivePlayerName(nameCtx)
				nameCancel()
				selfTeam, enemies = selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, activeName)
			}
			if selfTeam != "" && len(enemies) > 0 {
				allies := selectSpellTimerAllies(players, selfTeam)
				return selfTeam, enemies, allies, true
			}
		}

		timer := time.NewTimer(s.deps.PlayerListRetryInterval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return "", nil, nil, false
		case <-timer.C:
		}
	}
}

// waitForValidGameWindow 按 WindowProbeInterval 轮询直到拿到可见且客户区有效的游戏窗口句柄（绝不接受隐藏或 0 尺寸窗口）。
func (s *spellTimerSession) waitForValidGameWindow() (spellTimerWindowInfo, bool) {
	for {
		s.mu.Lock()
		capr := s.capturer
		s.mu.Unlock()
		if capr == nil {
			return spellTimerWindowInfo{}, false
		}
		if info, ok := capr.ProbeWindow(); ok && info.Found && info.HWND != 0 && !info.Minimized && info.ClientRect.W > 0 && info.ClientRect.H > 0 {
			return info, true
		}
		timer := time.NewTimer(s.deps.WindowProbeInterval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return spellTimerWindowInfo{}, false
		case <-timer.C:
		}
	}
}

func (s *spellTimerSession) prepareEnemyAssets(enemies []spellTimerLivePlayer) {
	// 同局 max-restarts-reached 后重试：若能与旧会话的敌方英雄列表对齐，沿用旧 tracker 与敌人编号，保留已有计时。
	var reusedTracker *spellTimerTracker
	if s.preserved != nil && s.preserved.tracker != nil && len(s.preserved.enemies) == len(enemies) && len(enemies) > 0 {
		byChamp := make(map[string]spellTimerLivePlayer, len(enemies))
		for _, p := range enemies {
			byChamp[strings.ToLower(p.ChampionKey)] = p
		}
		aligned := make([]spellTimerLivePlayer, len(enemies))
		// 英雄名为空或重复时无法确认谁是谁，不沿用旧编号。
		_, hasEmpty := byChamp[""]
		matchedAll := !hasEmpty && len(byChamp) == len(enemies)
		for i, oldEnemy := range s.preserved.enemies {
			updated, ok := byChamp[strings.ToLower(oldEnemy.ChampionKey)]
			if !ok {
				matchedAll = false
				break
			}
			aligned[i] = updated
		}
		if matchedAll {
			enemies = aligned
			reusedTracker = s.preserved.tracker
		}
	}

	tracked := make([]spellTimerTrackedEnemy, len(enemies))
	templates := make([]spellTimerEnemy, len(enemies))
	iconCache := make(map[string]*MayhemPixelView)
	missingReported := make(map[string]bool)

	getSpellIcon := func(rawSpell string) *MayhemPixelView {
		assetKey := extractSpellTimerSpellAssetKey(rawSpell)
		if assetKey == "" {
			return nil
		}
		if v, ok := iconCache[assetKey]; ok {
			return v
		}
		if s.deps.LoadSpellIcon != nil {
			if v, ok := s.deps.LoadSpellIcon(assetKey); ok && v != nil {
				iconCache[assetKey] = v
				return v
			}
		}
		if !missingReported[assetKey] {
			missingReported[assetKey] = true
			s.deps.RecordDiagnostic(map[string]any{
				"event": "spell_timer_icon_missing",
				"spell": assetKey,
			})
		}
		return nil
	}

	resolutions := resolveSpellTimerEnemyChampionIDs(enemies, s.meta, s.deps.LookupChampionID, s.deps.LookupChampionIDByName)
	// 统计敌方重复英雄（自定义/训练/盲选可能出现同一英雄多名敌人），确保第 2 个起也能解析出 championID 以加载头像与大招规格。
	champKeyCount := make(map[string]int, len(enemies))
	resolvedIDByKey := make(map[string]int64, len(enemies))
	for i, p := range enemies {
		lk := strings.ToLower(strings.TrimSpace(p.ChampionKey))
		if lk != "" {
			champKeyCount[lk]++
			if resolutions[i].ID > 0 && resolvedIDByKey[lk] == 0 {
				resolvedIDByKey[lk] = resolutions[i].ID
			}
		}
	}
	champIDs := make([]int64, len(enemies))
	var missingIndices []int

	for i, p := range enemies {
		tracked[i] = toSpellTimerTrackedEnemy(i, p)
		champID := resolutions[i].ID
		if champID <= 0 {
			lk := strings.ToLower(strings.TrimSpace(p.ChampionKey))
			if lk != "" && champKeyCount[lk] > 1 {
				if id := resolvedIDByKey[lk]; id > 0 {
					champID = id
				} else if id := s.meta.EnemyChampionIDs[lk]; id > 0 {
					champID = id
				} else if s.deps.LookupChampionID != nil {
					champID = s.deps.LookupChampionID(p.ChampionKey)
				}
				if champID <= 0 && strings.TrimSpace(p.ChampionName) != "" {
					if s.deps.LookupChampionIDByName != nil {
						champID = s.deps.LookupChampionIDByName(p.ChampionName)
					}
					if champID <= 0 {
						champID = lookupBundledChampionIDByName(p.ChampionName)
					}
				}
			}
		}
		champIDs[i] = champID
		failStep := ""
		if s.deps.LoadChampionFace == nil {
			failStep = "no_loader"
		} else if face, ok := s.deps.LoadChampionFace(p.ChampionKey, champID); ok && len(face) > 0 {
			templates[i].face = face
		} else if champID <= 0 {
			failStep = "resolve_id"
		} else {
			failStep = "load_face"
		}
		if len(templates[i].face) == 0 {
			missingIndices = append(missingIndices, i)
			s.recordFaceMissingDiag(champID, p, failStep, false, 0)
		}
		templates[i].icons[0] = getSpellIcon(p.RawSpells[0])
		templates[i].icons[1] = getSpellIcon(p.RawSpells[1])
	}

	var tracker *spellTimerTracker
	if reusedTracker != nil {
		tracker = reusedTracker
		for i := range tracked {
			tracker.UpdateEnemy(0, tracked[i])
		}
	} else {
		tracker = newSpellTimerTracker(tracked)
	}
	if s.deps.LoadSpellBaseCooldowns != nil {
		if base := s.deps.LoadSpellBaseCooldowns(s.ctx); len(base) > 0 {
			tracker.SetBaseCooldowns(base)
		}
	}
	hasteCat := defaultSpellTimerHasteCatalog()
	if s.deps.LoadHasteCatalog != nil {
		if loaded := s.deps.LoadHasteCatalog(s.ctx); loaded != nil {
			hasteCat = loaded
		}
	}
	tracker.SetHasteCatalog(hasteCat)

	// 预加载传送图标（供上路任务传送 NCC 识别与渲染使用）
	if _, hasTP := iconCache["SummonerTeleport"]; !hasTP && s.deps.LoadSpellIcon != nil {
		if v, ok := s.deps.LoadSpellIcon("SummonerTeleport"); ok && v != nil {
			iconCache["SummonerTeleport"] = v
		}
	}

	// 预加载敌方大招冷却规格与图标（按 championID 缓存）
	ultSpecs := make(map[int64]spellTimerUltimateSpec, len(enemies))
	for i, cid := range champIDs {
		if cid <= 0 {
			continue
		}
		var spec spellTimerUltimateSpec
		var hasSpec bool
		if s.deps.LoadUltimateSpec != nil {
			spec, hasSpec = s.deps.LoadUltimateSpec(s.ctx, cid)
		}
		if hasSpec {
			ultSpecs[cid] = spec
			if s.deps.LoadUltimateIcon != nil && spec.IconPath != "" {
				if v, ok := s.deps.LoadUltimateIcon(s.ctx, spec); ok && v != nil {
					iconCache[spellTimerUltimateIconKey(cid)] = v
				}
			}
		}
		tracker.SetEnemyChampionInfo(i, cid, spec, hasSpec)
	}

	s.mu.Lock()
	s.enemies = enemies
	s.enemyChampionIDs = champIDs
	s.enemyTemplates = templates
	s.tracker = tracker
	s.spellIcons = iconCache
	s.missingIcons = missingReported
	s.hasteCatalog = hasteCat
	s.ultSpecs = ultSpecs
	s.mu.Unlock()

	if len(missingIndices) > 0 && s.deps.LoadChampionFace != nil {
		s.faceRetryWG.Add(1)
		go func(indices []int) {
			defer s.faceRetryWG.Done()
			defer recoverPanic("spell_timer.face_retry")
			s.retryMissingEnemyFaces(indices)
		}(missingIndices)
	}
}

func (s *spellTimerSession) recordFaceMissingDiag(champID int64, p spellTimerLivePlayer, step string, final bool, retries int) {
	s.deps.RecordDiagnostic(map[string]any{
		"event":             "spell_timer_face_missing",
		"champion_id":       champID,
		"raw_champion_name": truncateSpellTimerDiagString(p.RawChampionName, 80),
		"champion_name":     truncateSpellTimerDiagString(p.ChampionName, 80),
		"step":              step,
		"final":             final,
		"retries":           retries,
	})
}

// retryMissingEnemyFaces 开局后对缺失头像模板的敌人按间隔重试 3 次，成功后复制切片替换对应项。
func (s *spellTimerSession) retryMissingEnemyFaces(initialMissing []int) {
	pending := make(map[int]bool, len(initialMissing))
	for _, idx := range initialMissing {
		pending[idx] = true
	}
	lastStep := make(map[int]string, len(initialMissing))

	for attempt := 1; attempt <= spellTimerFaceRetryMax; attempt++ {
		timer := time.NewTimer(s.deps.FaceRetryInterval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		s.mu.Lock()
		enemies := append([]spellTimerLivePlayer(nil), s.enemies...)
		champIDs := append([]int64(nil), s.enemyChampionIDs...)
		templates := append([]spellTimerEnemy(nil), s.enemyTemplates...)
		s.mu.Unlock()

		if len(enemies) == 0 {
			return
		}

		// 若存在尚未解析出 ID 的敌人，重新跑一次统一解析（保留已有 ID 不变，且不重复分配）
		needResolve := false
		for idx := range pending {
			if idx < len(champIDs) && champIDs[idx] <= 0 {
				needResolve = true
				break
			}
		}
		updatedIDs := make(map[int]int64)
		if needResolve {
			resolutions := resolveSpellTimerEnemyChampionIDs(enemies, s.meta, s.deps.LookupChampionID, s.deps.LookupChampionIDByName)
			used := make(map[int64]bool, len(champIDs))
			for _, id := range champIDs {
				if id > 0 {
					used[id] = true
				}
			}
			for idx := range pending {
				if idx < len(champIDs) && champIDs[idx] <= 0 && idx < len(resolutions) {
					if cand := resolutions[idx].ID; cand > 0 && !used[cand] {
						used[cand] = true
						champIDs[idx] = cand
						updatedIDs[idx] = cand
					}
				}
			}
		}

		loadedFaces := make(map[int][]float32)
		for idx := range pending {
			if idx < 0 || idx >= len(enemies) || idx >= len(templates) {
				delete(pending, idx)
				continue
			}
			if len(templates[idx].face) > 0 {
				delete(pending, idx)
				continue
			}
			cid := int64(0)
			if idx < len(champIDs) {
				cid = champIDs[idx]
			}
			if face, ok := s.deps.LoadChampionFace(enemies[idx].ChampionKey, cid); ok && len(face) > 0 {
				loadedFaces[idx] = face
				delete(pending, idx)
			} else if cid <= 0 {
				lastStep[idx] = "resolve_id"
			} else {
				lastStep[idx] = "load_face"
			}
		}

		if len(loadedFaces) > 0 || len(updatedIDs) > 0 {
			s.mu.Lock()
			if len(loadedFaces) > 0 && len(s.enemyTemplates) > 0 {
				// 复制切片再替换对应项，避免与并发读取旧切片的协程产生数据竞争
				nextTemplates := append([]spellTimerEnemy(nil), s.enemyTemplates...)
				for idx, face := range loadedFaces {
					if idx >= 0 && idx < len(nextTemplates) {
						nextTemplates[idx].face = face
					}
				}
				s.enemyTemplates = nextTemplates
			}
			if len(updatedIDs) > 0 && len(s.enemyChampionIDs) > 0 {
				nextIDs := append([]int64(nil), s.enemyChampionIDs...)
				for idx, cid := range updatedIDs {
					if idx >= 0 && idx < len(nextIDs) {
						nextIDs[idx] = cid
					}
				}
				s.enemyChampionIDs = nextIDs
			}
			s.mu.Unlock()
		}

		if len(pending) == 0 {
			return
		}
	}

	if s.ctx.Err() != nil {
		return
	}

	s.mu.Lock()
	enemies := append([]spellTimerLivePlayer(nil), s.enemies...)
	champIDs := append([]int64(nil), s.enemyChampionIDs...)
	s.mu.Unlock()
	for idx := range pending {
		if idx < 0 || idx >= len(enemies) {
			continue
		}
		cid := int64(0)
		if idx < len(champIDs) {
			cid = champIDs[idx]
		}
		step := lastStep[idx]
		if step == "" {
			if cid <= 0 {
				step = "resolve_id"
			} else {
				step = "load_face"
			}
		}
		s.recordFaceMissingDiag(cid, enemies[idx], step, true, spellTimerFaceRetryMax)
	}
}

func (s *spellTimerSession) resolveEnemyPlayerRefs(championKey string, champID int64) []string {
	key := strings.ToLower(strings.TrimSpace(championKey))
	var refs []string
	seen := make(map[string]bool)
	add := func(list []string) {
		for _, r := range list {
			r = strings.TrimSpace(r)
			if r != "" && !seen[r] {
				seen[r] = true
				refs = append(refs, r)
			}
		}
	}
	if key != "" {
		add(s.meta.EnemyPlayerRefs[key])
	}
	if champID > 0 {
		for _, ref := range s.meta.EnemyRosterMeta {
			if ref.ChampionID == champID {
				add(ref.PlayerRefs)
			}
		}
	}
	return refs
}

// ensureEnemyChampionIDs 返回与 prepareEnemyAssets 共用的英雄 ID 解析结果；若尚未解析则用同一流程解析并缓存。
func (s *spellTimerSession) ensureEnemyChampionIDs(enemies []spellTimerLivePlayer) []int64 {
	s.mu.Lock()
	if len(s.enemyChampionIDs) == len(enemies) && len(enemies) > 0 {
		out := append([]int64(nil), s.enemyChampionIDs...)
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	resolutions := resolveSpellTimerEnemyChampionIDs(enemies, s.meta, s.deps.LookupChampionID, s.deps.LookupChampionIDByName)
	ids := make([]int64, len(resolutions))
	for i, r := range resolutions {
		ids[i] = r.ID
	}
	s.mu.Lock()
	if len(s.enemyChampionIDs) != len(enemies) {
		s.enemyChampionIDs = append([]int64(nil), ids...)
	} else {
		ids = append([]int64(nil), s.enemyChampionIDs...)
	}
	s.mu.Unlock()
	return ids
}

func (s *spellTimerSession) resolveInitialCosmic(enemies []spellTimerLivePlayer) {
	champIDs := s.ensureEnemyChampionIDs(enemies)

	// 外服：后台请求一次 spectator-v5，拿完整 perkIds 一并确认所有符文与属性碎片；失败静默不重试
	if !s.meta.Elevated && s.meta.Region != "" && s.meta.SelfPUUID != "" {
		if s.deps.FetchSpectatorPerks != nil {
			go func(ids []int64) {
				defer recoverPanic("spell_timer.spectator_perks")
				reqCtx, cancel := context.WithTimeout(s.ctx, 6*time.Second)
				defer cancel()
				byChamp := s.deps.FetchSpectatorPerks(reqCtx, s.meta.Region, s.meta.SelfPUUID, s.meta.SelfTeamID)
				if len(byChamp) == 0 || s.ctx.Err() != nil {
					return
				}
				s.mu.Lock()
				tracker := s.tracker
				s.mu.Unlock()
				if tracker == nil {
					return
				}
				for i := range enemies {
					if i >= len(ids) || ids[i] <= 0 {
						continue
					}
					if perks, ok := byChamp[ids[i]]; ok {
						tracker.SetEnemyPerks(i, perks)
					}
				}
			}(champIDs)
			return
		}
		if s.deps.FetchSpectatorCosmic != nil {
			go func(ids []int64) {
				defer recoverPanic("spell_timer.spectator_cosmic")
				reqCtx, cancel := context.WithTimeout(s.ctx, 6*time.Second)
				defer cancel()
				byChamp := s.deps.FetchSpectatorCosmic(reqCtx, s.meta.Region, s.meta.SelfPUUID, s.meta.SelfTeamID)
				if len(byChamp) == 0 || s.ctx.Err() != nil {
					return
				}
				s.mu.Lock()
				tracker := s.tracker
				s.mu.Unlock()
				if tracker == nil {
					return
				}
				for i := range enemies {
					if i >= len(ids) || ids[i] <= 0 {
						continue
					}
					if c, ok := byChamp[ids[i]]; ok && c != spellTimerCosmicUnknown {
						tracker.SetCosmic(i, c, "spectator")
					}
				}
			}(champIDs)
			return
		}
	}

	// 国服：只读内存里已有的近期战绩缓存（同英雄、同主副系），绝不发新请求
	if s.meta.Elevated {
		s.mu.Lock()
		tracker := s.tracker
		s.mu.Unlock()
		if tracker == nil {
			return
		}
		for i, p := range enemies {
			if i >= len(champIDs) || champIDs[i] <= 0 {
				continue
			}
			champID := champIDs[i]
			refs := s.resolveEnemyPlayerRefs(p.ChampionKey, champID)
			if len(refs) == 0 {
				continue
			}
			if s.deps.LookupCachedPerks != nil {
				if perks := s.deps.LookupCachedPerks(refs, champID, int64(p.PrimaryRuneTree), int64(p.SecondaryTree)); perks.Source != "" {
					tracker.SetEnemyPerks(i, perks)
				}
				continue
			}
			if s.deps.LookupCachedCosmic != nil {
				if c, src := s.deps.LookupCachedCosmic(refs, champID, int64(p.PrimaryRuneTree), int64(p.SecondaryTree)); c == spellTimerCosmicYes {
					tracker.SetCosmic(i, c, src)
				}
			}
		}
	}
}

func (s *spellTimerSession) startInputSource() bool {
	winInfo, ok := s.waitForValidGameWindow()
	if !ok {
		return false
	}

	opts := spellInputOptions{
		Elevated: s.meta.Elevated,
		GamePID:  winInfo.PID,
		GameHWND: winInfo.HWND,
	}

	mode := "direct"
	if opts.Elevated {
		mode = "elevated"
	}
	t0 := s.deps.Now()
	src, err := s.deps.StartInput(s.ctx, opts)
	elapsedMs := s.deps.Now().Sub(t0).Milliseconds()
	if err != nil {
		if s.ctx.Err() != nil {
			return false
		}
		reason := "start-failed"
		if errors.Is(err, errSpellInputNotInstalled) {
			reason = "not-installed"
			// 对局中绝不弹窗，仅标记需要重新确认
			s.manager.MarkNeedsConfirm()
		}
		s.mu.Lock()
		s.failureExit = true
		s.stopReason = reason
		s.mu.Unlock()
		s.deps.RecordDiagnostic(map[string]any{
			"event":       "spell_timer_helper",
			"mode":        mode,
			"duration_ms": elapsedMs,
			"result":      "failed",
			"reason":      reason,
		})
		return false
	}

	s.deps.RecordDiagnostic(map[string]any{
		"event":       "spell_timer_helper",
		"mode":        mode,
		"duration_ms": elapsedMs,
		"result":      "ok",
	})
	s.mu.Lock()
	s.input = src
	s.inputGen++
	s.boundHWND = winInfo.HWND
	s.boundPID = winInfo.PID
	s.mu.Unlock()
	if s.manager != nil {
		s.manager.onSessionInputStarted(s)
	}
	return true
}

// countActiveTimersLocked 统计当前 tracker 中尚未过期的活跃计时条目数（需持 s.mu）。
func (s *spellTimerSession) countActiveTimersLocked() int {
	if s.tracker == nil {
		return 0
	}
	now := s.currentGameTimeLocked()
	nowMono := s.currentMonoSecLocked()
	s.tracker.PruneExpiredAt(now, nowMono)
	views := s.tracker.SnapshotAt(now, nowMono)
	total := 0
	for _, v := range views {
		total += len(v.Spells)
	}
	return total
}

// drainAndCloseInputSource 完全关闭旧输入源并排空其缓冲通道中的迟到事件。
func drainAndCloseInputSource(oldInp spellInputSource) {
	if oldInp == nil {
		return
	}
	_ = oldInp.Close()
	ch := oldInp.Events()
	if ch == nil {
		return
	}
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// startInputSourceForWindowWithoutQuota 按指定窗口启动新输入源（不消耗 helperRestarts 额度、不触发 needs-confirm）。
func (s *spellTimerSession) startInputSourceForWindowWithoutQuota(winInfo spellTimerWindowInfo) (spellInputSource, error) {
	opts := spellInputOptions{
		Elevated: s.meta.Elevated,
		GamePID:  winInfo.PID,
		GameHWND: winInfo.HWND,
	}
	return s.deps.StartInput(s.ctx, opts)
}

// recoverInputSourceWithoutQuota 在重绑或无信号自愈重启临时失败时，在不消耗异常退出额度和不触发 needs-confirm 的前提下恢复有效输入源。
func (s *spellTimerSession) recoverInputSourceWithoutQuota(fallbackWin spellTimerWindowInfo) bool {
	for attempt := 0; s.ctx.Err() == nil; attempt++ {
		if attempt > 0 {
			wait := s.deps.WindowProbeInterval
			if wait <= 0 {
				wait = time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
		target := fallbackWin
		if target.HWND == 0 || attempt > 0 {
			winInfo, ok := s.waitForValidGameWindow()
			if !ok {
				return false
			}
			target = winInfo
		}
		src, err := s.startInputSourceForWindowWithoutQuota(target)
		if err != nil {
			if s.ctx.Err() != nil {
				return false
			}
			continue
		}
		s.mu.Lock()
		s.input = src
		s.inputGen++
		s.boundHWND = target.HWND
		s.boundPID = target.PID
		s.mu.Unlock()
		return true
	}
	return false
}

// handleInputAction 由主事件循环串行处理窗口重绑与无信号自愈：
// 严格遵循「先完全关闭旧输入源 -> 清空旧句柄（重绑时）-> 启动新输入源」，不占异常退出 2 次额度、不触发 needs-confirm、不清空计时记录。
func (s *spellTimerSession) handleInputAction(act spellTimerInputAction) bool {
	defer func() {
		s.mu.Lock()
		s.restartingInput = false
		s.mu.Unlock()
	}()

	switch act.kind {
	case "rebind":
		s.mu.Lock()
		if !s.lastWindowRebindAt.IsZero() && s.deps.Now().Sub(s.lastWindowRebindAt) < s.deps.WindowRebindCooldown {
			s.mu.Unlock()
			return true
		}
		s.inputGen++
		oldInp := s.input
		s.input = nil
		capr := s.capturer
		s.tabDown = false
		s.tabSeq++
		s.pendingClicks = nil
		s.clickQueue = nil
		s.calibrated = false
		s.hasLastKnownPanel = false
		s.lastClientRect = MayhemWindowRect{}
		s.equip.gen++
		s.cancelEquipFetchLocked()
		s.resetEquipRowVerifyLocked()
		s.invalidateEquipmentBindingsLocked(true)
		s.pendingRebindHWND = 0
		s.pendingRebindPID = 0
		s.pendingRebindStreak = 0
		preservedTimers := s.countActiveTimersLocked()
		s.mu.Unlock()

		s.hideOverlay()
		drainAndCloseInputSource(oldInp)
		if inv, ok := capr.(spellTimerWindowCacheInvalidator); ok && inv != nil {
			inv.InvalidateWindowCache()
		}

		target := act.target
		src, err := s.startInputSourceForWindowWithoutQuota(target)
		if err != nil {
			if s.ctx.Err() != nil {
				return false
			}
			return s.recoverInputSourceWithoutQuota(spellTimerWindowInfo{})
		}
		s.mu.Lock()
		s.input = src
		s.inputGen++
		s.boundHWND = target.HWND
		s.boundPID = target.PID
		s.lastClientRect = target.ClientRect
		s.windowRebinds++
		rebindCount := s.windowRebinds
		s.lastWindowRebindAt = s.deps.Now()
		s.mu.Unlock()

		// 脱敏诊断：绝不记录 HWND 句柄值
		if s.deps.RecordDiagnostic != nil {
			s.deps.RecordDiagnostic(map[string]any{
				"event":            "spell_timer_window_rebind",
				"reason":           "foreground-window-changed",
				"rebind_count":     rebindCount,
				"preserved_timers": preservedTimers,
			})
		}
		return true

	case "no-signal":
		s.mu.Lock()
		if s.tabCount > 0 || s.noSignalRestarts >= s.deps.NoSignalMaxRestarts {
			s.mu.Unlock()
			return true
		}
		s.inputGen++
		oldInp := s.input
		s.input = nil
		capr := s.capturer
		s.tabDown = false
		s.tabSeq++
		s.pendingClicks = nil
		s.clickQueue = nil
		s.equip.gen++
		s.cancelEquipFetchLocked()
		s.resetEquipRowVerifyLocked()
		target := spellTimerWindowInfo{
			Found:      s.boundHWND != 0,
			HWND:       s.boundHWND,
			PID:        s.boundPID,
			ClientRect: s.lastClientRect,
		}
		fgSec := s.fgMatchSec
		s.mu.Unlock()

		s.hideOverlay()
		drainAndCloseInputSource(oldInp)

		if capr != nil {
			if probed, ok := capr.ProbeWindow(); ok && probed.Found && probed.HWND != 0 && !probed.Minimized && probed.ClientRect.W > 0 && probed.ClientRect.H > 0 {
				target = probed
			}
		}
		if target.HWND == 0 {
			winInfo, ok := s.waitForValidGameWindow()
			if !ok {
				return false
			}
			target = winInfo
		}

		src, err := s.startInputSourceForWindowWithoutQuota(target)
		if err != nil {
			if s.ctx.Err() != nil {
				return false
			}
			s.mu.Lock()
			s.noSignalRestarts++
			restartCount := s.noSignalRestarts
			s.lastNoSignalFGSec = fgSec
			s.mu.Unlock()
			if s.deps.RecordDiagnostic != nil {
				s.deps.RecordDiagnostic(map[string]any{
					"event":         "spell_timer_no_signal_restart",
					"restart_count": restartCount,
					"fg_match_sec":  fgSec,
					"result":        "failed",
				})
			}
			return s.recoverInputSourceWithoutQuota(spellTimerWindowInfo{})
		}
		s.mu.Lock()
		s.input = src
		s.inputGen++
		s.boundHWND = target.HWND
		s.boundPID = target.PID
		s.noSignalRestarts++
		restartCount := s.noSignalRestarts
		s.lastNoSignalFGSec = fgSec
		s.mu.Unlock()

		// 脱敏诊断：绝不记录 HWND 句柄值
		if s.deps.RecordDiagnostic != nil {
			s.deps.RecordDiagnostic(map[string]any{
				"event":         "spell_timer_no_signal_restart",
				"restart_count": restartCount,
				"fg_match_sec":  fgSec,
			})
		}
		return true
	}
	return true
}

func (s *spellTimerSession) handleHelperDisconnected() bool {
	s.mu.Lock()
	s.tabDown = false
	s.tabSeq++
	s.pendingClicks = nil
	s.equip.gen++
	s.cancelEquipFetchLocked()
	s.resetEquipRowVerifyLocked()
	oldInp := s.input
	s.input = nil
	if s.helperRestarts >= spellTimerMaxHelperRestarts {
		restarts := s.helperRestarts
		s.failureExit = true
		s.stopReason = "max-restarts-reached"
		s.mu.Unlock()
		s.hideOverlay()
		if oldInp != nil {
			_ = oldInp.Close()
		}
		s.deps.RecordDiagnostic(map[string]any{
			"event":    "spell_timer_helper",
			"result":   "stopped",
			"reason":   "max-restarts-reached",
			"restarts": restarts,
		})
		return false
	}
	backoffIdx := s.helperRestarts
	s.helperRestarts++
	s.mu.Unlock()

	s.hideOverlay()
	if oldInp != nil {
		_ = oldInp.Close()
	}

	// 重启前按 1/2/4s 退避，避免窗口重建期间快速耗尽额度
	if len(s.deps.HelperRestartBackoffs) > 0 {
		if backoffIdx >= len(s.deps.HelperRestartBackoffs) {
			backoffIdx = len(s.deps.HelperRestartBackoffs) - 1
		}
		wait := s.deps.HelperRestartBackoffs[backoffIdx]
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
	}
	return s.startInputSource()
}

func (s *spellTimerSession) handleInputEvent(ev spellInputEvent, evGen uint64) {
	s.mu.Lock()
	genMatch := evGen == s.inputGen
	s.mu.Unlock()
	if !genMatch {
		return
	}
	switch ev.Kind {
	case "tab":
		if ev.Down {
			s.onTabDown()
		} else {
			s.onTabUp()
		}
	case "click":
		s.onClickWithGen(ev, evGen)
	}
}

func (s *spellTimerSession) onTabDown() {
	var firstTabDiag map[string]any
	s.mu.Lock()
	s.tabCount++
	if !s.hasFirstTab {
		ms := s.now().Sub(s.startedAt).Milliseconds()
		if ms < 0 {
			ms = 0
		}
		s.hasFirstTab = true
		s.firstTabMs = ms
		firstTabDiag = map[string]any{
			"event":              "spell_timer_first_tab",
			"first_tab_ms":       ms,
			"window_rebinds":     s.windowRebinds,
			"no_signal_restarts": s.noSignalRestarts,
		}
	}
	s.tabDown = true
	s.tabSeq++
	s.equip.focusLostHold = false
	seq := s.tabSeq
	s.pendingClicks = nil
	calibrated := s.calibrated
	tracker := s.tracker
	capr := s.capturer
	lastRC := s.lastClientRect
	s.mu.Unlock()

	if firstTabDiag != nil && s.deps.RecordDiagnostic != nil {
		s.deps.RecordDiagnostic(firstTabDiag)
	}

	if tracker == nil {
		return
	}

	// P3：仅在按下 Tab 时读一次 /liveclientdata/eventdata（海克斯龙、终极猎人、公理圆弧），不加任何定时轮询
	s.triggerEventDataOnTabDown(seq)
	// P1：每次按下 Tab 时异步校准一次对局时间，读到后立即回填无对局时间的相对计时并刷新浮层
	s.triggerGameTimeCalibrationOnTabDown(seq)

	// 检查窗口尺寸/位置是否变化：仅位置变化时更新原点；尺寸变化时要求重新校准
	if calibrated && capr != nil {
		if info, ok := capr.ProbeWindow(); ok && info.Found && info.ClientRect.W > 0 && info.ClientRect.H > 0 {
			if lastRC.W > 0 && (info.ClientRect.W != lastRC.W || info.ClientRect.H != lastRC.H) {
				s.mu.Lock()
				s.calibrated = false
				s.hasLastKnownPanel = false
				s.invalidateEquipmentBindingsLocked(true)
				calibrated = false
				s.mu.Unlock()
			} else if info.ClientRect != lastRC {
				s.mu.Lock()
				s.lastClientRect = info.ClientRect
				s.mu.Unlock()
			}
		}
	}

	if !calibrated {
		// 首次开 Tab（或需要重新校准）：在低优先级锁定线程尝试定位；
		// 若已有旧定位正在退出，旧定位退出前会自动检测最新 tabSeq 并续接，不会漏定位。
		s.mu.Lock()
		if s.locating {
			s.mu.Unlock()
			return
		}
		s.locating = true
		s.mu.Unlock()
		go func(startSeq uint64) {
			defer func() {
				s.mu.Lock()
				s.locating = false
				s.mu.Unlock()
			}()
			defer recoverPanic("spell_timer.initial_locate")
			s.runInitialLocate(startSeq)
		}(seq)
		return
	}

	// 已校准后再次开 Tab：先清理已到最晚就绪时间的记录；无计时记录、无未认出行且未开启装备价值时什么都不做、不截图
	s.mu.Lock()
	hasUnknown := countSpellTimerKnownRows(s.layout.rows) < len(s.enemies)
	hasAny := s.pruneAndHasActiveTimersLocked()
	equipOn := s.equip.enabled
	s.mu.Unlock()
	if !hasAny && !hasUnknown && !equipOn {
		return
	}

	// 有记录时立刻按已校准（或本局记住的新）位置显示浮层；装备价值开启时独立触发展示与限速单飞刷新；
	// 有记录、有未认出行或开启装备价值时启动 30/80/160ms 三次缺口小图确认。
	if hasAny {
		s.renderAndShowOverlay()
	}
	if equipOn {
		s.onEquipmentTabDown(seq)
	}
	go func(confirmSeq uint64) {
		defer recoverPanic("spell_timer.notch_confirm")
		s.runNotchConfirmation(confirmSeq)
	}(seq)
}

func (s *spellTimerSession) onTabUp() {
	s.mu.Lock()
	s.tabDown = false
	s.tabSeq++
	s.equip.focusLostHold = false
	s.equip.gen++
	s.pendingClicks = nil
	s.cancelEquipFetchLocked()
	s.equip.rowVerifyInFlight = false
	s.equip.rowVerifyToken++
	s.stopPanelTrackingLocked()
	s.mu.Unlock()

	s.hideOverlay()
}

func (s *spellTimerSession) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

// captureClientRect 统一包装截图调用并累计截图次数、总耗时（毫秒）与成功截图最大有效像素字节。
func (s *spellTimerSession) captureClientRect(capr spellTimerCapturer, rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool, int64) {
	t0 := s.now()
	view, clientRC, ok := capr.CaptureClientRect(rect)
	elapsedMs := s.now().Sub(t0).Milliseconds()
	if elapsedMs < 0 {
		elapsedMs = 0
	}
	var validPixelBytes int64
	if ok && !view.Empty() {
		validPixelBytes = mayhemPixelViewValidBytes(view)
	}
	s.mu.Lock()
	s.captureCount++
	s.captureTotalMs += elapsedMs
	if validPixelBytes > s.capturePeakPixelBytes {
		s.capturePeakPixelBytes = validPixelBytes
	}
	s.mu.Unlock()
	return view, clientRC, ok, elapsedMs
}

// spellTimerPanelCaptureRect 计算首次开 Tab 阶段 2/3 或全客户区重定位时的截图矩形。
// 玩家可将 Tab 面板拖动到客户区任意位置（如上移 200px、下移 250px 或左右 600px），必须覆盖整个客户区。
func spellTimerPanelCaptureRect(clientW, clientH int) image.Rectangle {
	if clientW <= 0 || clientH <= 0 {
		return image.Rectangle{}
	}
	return image.Rect(0, 0, clientW, clientH)
}

// spellTimerPanelLocalCaptureRect 计算首次开 Tab 阶段 1（局部主缩放）的紧凑截屏区域：
// 优先围绕本局上次成功位置 hint，否则围绕默认面板位置；面积严格不超过 0.13.28 基准区域（1560u × 600u）。
func spellTimerPanelLocalCaptureRect(clientW, clientH int, hint *spellTimerPanel) image.Rectangle {
	if clientW <= 0 || clientH <= 0 {
		return image.Rectangle{}
	}
	s0 := float64(clientH) / spellTimerRefH
	cx := float64(clientW) / 2
	line := spellTimerLineY * s0
	s := s0
	if hint != nil && hint.s > 0 {
		cx = hint.cx
		line = hint.line
		s = hint.s
	}
	// 覆盖左侧敌方技能图标(-707.2u)到右侧敌方头像(+154.4u)及合理偏移余量，
	// 基准面积 1280u × 590u = 755,200 u²（约为 0.13.28 区域 936,000 u² 的 80.7%）。
	leftSpan := 760 * s
	rightSpan := 520 * s
	topSpan := 40 * s
	bottomSpan := 550 * s
	// 若已校准缩放大于 s0，按 0.13.28 基准面积上限收紧右侧额外空白，确保截画面积绝不超出 0.13.28。
	maxArea := 1560 * s0 * 600 * s0
	curW := leftSpan + rightSpan
	curH := topSpan + bottomSpan
	if curW*curH > maxArea && curH > 0 {
		maxW := maxArea / curH
		minRight := 180 * s
		if maxW-leftSpan >= minRight {
			rightSpan = maxW - leftSpan
		} else {
			ratio := math.Sqrt(maxArea / (curW * curH))
			leftSpan *= ratio
			rightSpan *= ratio
			topSpan *= ratio
			bottomSpan *= ratio
		}
	}
	x0 := int(math.Floor(cx - leftSpan))
	x1 := int(math.Ceil(cx + rightSpan))
	y0 := int(math.Floor(line - topSpan))
	y1 := int(math.Ceil(line + bottomSpan))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// spellTimerNotchConfirmRect 计算缺口小图确认区域（约 84u x 31u）。
func spellTimerNotchConfirmRect(p spellTimerPanel, clientW, clientH int) image.Rectangle {
	x0 := int(math.Floor(p.cx - 42*p.s))
	x1 := int(math.Ceil(p.cx + 42*p.s))
	y0 := int(math.Floor(p.line - 6*p.s))
	y1 := int(math.Ceil(p.line + 25*p.s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// spellTimerNotchTrackRect 计算拖动跟踪期间的紧凑缺口小图（仅占客户区约 2%~3% 面积，兼顾高速拖动）。
func spellTimerNotchTrackRect(p spellTimerPanel, clientW, clientH int) image.Rectangle {
	if clientW <= 0 || clientH <= 0 || p.s <= 0 {
		return image.Rectangle{}
	}
	x0 := int(math.Floor(p.cx - 185*p.s))
	x1 := int(math.Ceil(p.cx + 185*p.s))
	y0 := int(math.Floor(p.line - 115*p.s))
	y1 := int(math.Ceil(p.line + 135*p.s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// spellTimerNotchExpandRect 计算缺口丢失后在旧位置附近的扩大局部查找小图（面积远小于全客户区）。
func spellTimerNotchExpandRect(p spellTimerPanel, clientW, clientH int) image.Rectangle {
	if clientW <= 0 || clientH <= 0 || p.s <= 0 {
		return image.Rectangle{}
	}
	x0 := int(math.Floor(p.cx - 320*p.s))
	x1 := int(math.Ceil(p.cx + 320*p.s))
	y0 := int(math.Floor(p.line - 240*p.s))
	y1 := int(math.Ceil(p.line + 260*p.s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// isPointInSpellTimerPanel 判断客户区坐标是否落在 Tab 面板区域内（含标题栏与边框，用于识别拖动意图）。
func isPointInSpellTimerPanel(p spellTimerPanel, x, y float64) bool {
	if p.s <= 0 {
		return false
	}
	u := (x - p.cx) / p.s
	v := (y - p.line) / p.s
	return u >= -820 && u <= 820 && v >= -150 && v <= 600
}

// measureSpellTimerNotchOffset 计算已自校准面板中心与纯缺口匹配结果之间的刚体偏移，确保后续缺口跟踪误差 <= 1px。
func measureSpellTimerNotchOffset(view MayhemPixelView, panel spellTimerPanel) (float64, float64) {
	if view.Empty() || panel.s <= 0 {
		return 0, 0
	}
	score, np := findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(panel.s), panel.cx, panel.line, panel.s, 4)
	if score < spellTimerNotchMin {
		return 0, 0
	}
	ox, oy := panel.cx-np.cx, panel.line-np.line
	if math.Abs(ox) > 4*panel.s || math.Abs(oy) > 4*panel.s {
		return 0, 0
	}
	return ox, oy
}

func applySpellTimerNotchOffset(raw spellTimerPanel, ox, oy float64) spellTimerPanel {
	return spellTimerPanel{
		cx:   raw.cx + ox,
		line: raw.line + oy,
		s:    raw.s,
	}
}

// spellTimerEnemyStripCaptureRect 计算敌方 5 行「技能图标 + 头像」竖条的客户区截图矩形（左右侧通用，四周至少留 5u 且满足图标 3px 比对余量，再裁到客户区）。
func spellTimerEnemyStripCaptureRect(p spellTimerPanel, left bool, clientW, clientH int) image.Rectangle {
	if clientW <= 0 || clientH <= 0 || p.s <= 0 {
		return image.Rectangle{}
	}
	minU := spellTimerIconRightX
	maxU := spellTimerFaceRightX + spellTimerFaceSize/2
	if left {
		minU = spellTimerIconLeftX
		maxU = spellTimerFaceLeftX + spellTimerFaceSize/2
	}
	minV := math.Min(spellTimerIconTopY, spellTimerFaceY-spellTimerFaceSize/2)
	maxV := math.Max(spellTimerIconLowY+spellTimerIconSize, spellTimerFaceY+spellTimerFaceSize/2) + 4*spellTimerRowPitch
	padPx := math.Max(5*p.s, spellTimerAssignIconPad+2)
	x0 := int(math.Floor(p.cx + minU*p.s - padPx))
	x1 := int(math.Ceil(p.cx + maxU*p.s + padPx))
	y0 := int(math.Floor(p.line + minV*p.s - padPx))
	y1 := int(math.Ceil(p.line + maxV*p.s + padPx))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// countSpellTimerKnownRows 统计已认出的行数（非 -1）。
func countSpellTimerKnownRows(rows [5]int) int {
	n := 0
	for _, e := range rows {
		if e >= 0 {
			n++
		}
	}
	return n
}

// fillSpellTimerUnknownRows 仅在联合结果与已认出行完全无矛盾时，将 -1 行补填，已认出的行绝不改动。
func fillSpellTimerUnknownRows(cur [5]int, joint [5]int) ([5]int, bool) {
	knownEnemyRow := make(map[int]int, 5)
	for r, e := range cur {
		if e >= 0 {
			knownEnemyRow[e] = r
		}
	}
	for r, e := range joint {
		if e < 0 {
			continue
		}
		if cur[r] >= 0 && cur[r] != e {
			return cur, false
		}
		if prevRow, exists := knownEnemyRow[e]; exists && prevRow != r {
			return cur, false
		}
	}
	next := cur
	changed := false
	for r, e := range joint {
		if cur[r] < 0 && e >= 0 {
			if _, exists := knownEnemyRow[e]; exists {
				return cur, false
			}
			next[r] = e
			knownEnemyRow[e] = r
			changed = true
		}
	}
	if !changed {
		return cur, false
	}
	return next, true
}

// runInitialLocate 在低优先级锁定线程里按 50/150/350/700ms 尝试定位面板：
// 成功即停并补判暂存点击；若期间 Tab 松开又重按，旧轮退出后自动续接当前仍按住的 tabSeq。
func (s *spellTimerSession) runInitialLocate(initialSeq uint64) {
	s.deps.RunLowPriority(func() {
		seq := initialSeq
		for {
			s.mu.Lock()
			if s.ctx.Err() != nil || s.calibrated || !s.tabDown || s.tabSeq != seq {
				// 检查是否已有新的 Tab 按下等待定位
				if s.ctx.Err() == nil && !s.calibrated && s.tabDown && s.tabSeq != seq {
					seq = s.tabSeq
					s.mu.Unlock()
					continue
				}
				s.locating = false
				s.mu.Unlock()
				return
			}
			capr := s.capturer
			templates := s.enemyTemplates
			s.locateAttempts++ // 每次按住 Tab 只记一次尝试/失败
			s.mu.Unlock()

			if capr == nil || len(templates) == 0 {
				s.mu.Lock()
				s.locating = false
				s.mu.Unlock()
				return
			}

			var (
				lastReason       = "locate-failed"
				lastCapMs        int64
				aborted          bool
				succeeded        bool
				prevDelay        time.Duration
				usedMultiScale   bool
				localScans       int
				fullPrimaryScans int
				multiScaleRuns   int
			)

			shouldCancel := func() bool {
				if s.ctx.Err() != nil {
					return true
				}
				s.mu.Lock()
				still := s.tabDown && s.tabSeq == seq && !s.calibrated
				s.mu.Unlock()
				return !still
			}

			delays := s.deps.InitialLocateDelays
			for attemptIdx, targetDelay := range delays {
				wait := targetDelay - prevDelay
				prevDelay = targetDelay
				if wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-s.ctx.Done():
						timer.Stop()
						aborted = true
					case <-timer.C:
					}
				}
				if aborted || shouldCancel() {
					aborted = true
					break
				}

				winInfo, ok := capr.ProbeWindow()
				if !ok || !winInfo.Found || winInfo.ClientRect.W <= 0 || winInfo.ClientRect.H <= 0 {
					lastReason = "window-unavailable"
					continue
				}

				// 取出本局上次成功位置（客户区尺寸未变时作为阶段 1 局部查找中心）
				var hint *spellTimerPanel
				s.mu.Lock()
				if s.hasLastKnownPanel &&
					s.lastKnownClientW == winInfo.ClientRect.W &&
					s.lastKnownClientH == winInfo.ClientRect.H {
					p := s.lastKnownPanel
					hint = &p
				}
				s.mu.Unlock()

				var (
					layout    spellTimerLayout
					stats     spellTimerLocateStats
					found     bool
					foundView MayhemPixelView
					foundRC   MayhemWindowRect
				)

				// 阶段 1：仅截取默认位置或本局上次成功位置附近的紧凑区域，只用主要缩放。
				localRect := spellTimerPanelLocalCaptureRect(winInfo.ClientRect.W, winInfo.ClientRect.H, hint)
				if !localRect.Empty() {
					localView, clientRC, capOK, capMs := s.captureClientRect(capr, localRect)
					lastCapMs = capMs
					if shouldCancel() {
						aborted = true
						break
					}
					if capOK && !localView.Empty() {
						lo, st, okLocal := locateSpellTimerPanelWithOptions(localView, clientRC.W, clientRC.H, hint, templates, spellTimerLocateOptions{
							AllowFullFrame:  false,
							AllowMultiScale: false,
							ShouldCancel:    shouldCancel,
						})
						localScans += st.LocalScans
						if st.Canceled {
							aborted = true
							break
						}
						if okLocal {
							layout, stats, found = lo, st, true
							foundView, foundRC = localView, clientRC
						}
					}
				}

				// 级间取消检查：阶段 1 未命中时，若 Tab 已松开立即停止，绝不再截全画面。
				if !found && shouldCancel() {
					aborted = true
					break
				}

				// 阶段 2（全画面主缩放）+ 阶段 3（全画面多档缩放，仅本次按住 Tab 的最后一次尝试最多执行一次）。
				if !found {
					fullRect := spellTimerPanelCaptureRect(winInfo.ClientRect.W, winInfo.ClientRect.H)
					fullView, clientRC, capOK, capMs := s.captureClientRect(capr, fullRect)
					lastCapMs = capMs
					if shouldCancel() {
						aborted = true
						break
					}
					if !capOK || fullView.Empty() {
						lastReason = "capture-failed"
						continue
					}

					allowMulti := attemptIdx == len(delays)-1 && !usedMultiScale
					lo, st, okFull := locateSpellTimerPanelWithOptions(fullView, clientRC.W, clientRC.H, hint, templates, spellTimerLocateOptions{
						SkipLocal:       true,
						AllowFullFrame:  true,
						AllowMultiScale: allowMulti,
						ShouldCancel:    shouldCancel,
					})
					fullPrimaryScans += st.FullPrimaryScan
					if st.MultiScaleCount > 0 {
						usedMultiScale = true
						multiScaleRuns++
					}
					if st.Canceled {
						aborted = true
						break
					}
					if !okFull {
						lastReason = "locate-failed"
						continue
					}
					layout, stats, found = lo, st, true
					foundView, foundRC = fullView, clientRC
				}

				side := "right"
				if layout.left {
					side = "left"
				}
				notchOX, notchOY := measureSpellTimerNotchOffset(foundView, layout.panel)

				// 原子切换 calibrated=true 并将暂存点击按原序压入 clickQueue 头部，保证严格先于后续到达的点击
				s.mu.Lock()
				s.layout = layout
				s.notchOffsetX = notchOX
				s.notchOffsetY = notchOY
				s.calibrated = true
				s.lastClientRect = foundRC
				s.hasLastKnownPanel = true
				s.lastKnownPanel = layout.panel
				s.lastKnownClientW = foundRC.W
				s.lastKnownClientH = foundRC.H
				s.locateSuccesses++
				if len(s.pendingClicks) > 0 {
					s.clickQueue = append(s.clickQueue, s.pendingClicks...)
					s.pendingClicks = nil
					s.signalClickWorkerLocked()
				}
				sameTab := s.tabDown && s.tabSeq == seq
				hasAny := s.pruneAndHasActiveTimersLocked()
				equipOn := s.equip.enabled
				s.mu.Unlock()

				s.deps.RecordDiagnostic(map[string]any{
					"event":              "spell_timer_locate",
					"ok":                 true,
					"notch_score":        math.Round(stats.NotchScore*1000) / 1000,
					"scale":              math.Round(layout.panel.s*1000) / 1000,
					"icons":              stats.Icons,
					"residual":           math.Round(stats.Residual*1000) / 1000,
					"side":               side,
					"face_min":           math.Round(stats.FaceMin*1000) / 1000,
					"missing_faces":      stats.MissingFaces,
					"capture_ms":         lastCapMs,
					"local_scans":        localScans,
					"full_primary_scans": fullPrimaryScans,
					"multi_scale_runs":   multiScaleRuns,
				})

				if sameTab && hasAny {
					s.renderAndShowOverlay()
				}
				if equipOn {
					// 免费复用首次定位截图匹配己方 5 行（0 额外截图），仅开启装备价值时执行。
					s.matchAllyRowsFromView(foundView, layout)
					if sameTab {
						s.onEquipmentTabDown(seq)
					}
				}
				// 免费复用首次定位截图读取上路本带传送的任务图标亮暗状态（0 额外截图）
				s.refreshTopNativeTPQuestFromView(foundView, layout)
				succeeded = true
				break
			}

			if succeeded {
				s.mu.Lock()
				s.locating = false
				s.mu.Unlock()
				return
			}

			if !aborted {
				// 全部尝试均失败且未切走：清空本次暂存点击并记一次失败诊断
				s.mu.Lock()
				if s.tabSeq == seq {
					s.pendingClicks = nil
				}
				s.mu.Unlock()
				s.deps.RecordDiagnostic(map[string]any{
					"event":              "spell_timer_locate",
					"ok":                 false,
					"reason":             lastReason,
					"capture_ms":         lastCapMs,
					"local_scans":        localScans,
					"full_primary_scans": fullPrimaryScans,
					"multi_scale_runs":   multiScaleRuns,
				})
			}

			// 若本轮中断或失败时用户已经重新按下了新的 Tab，无缝续接新 seq
			s.mu.Lock()
			if s.ctx.Err() == nil && !s.calibrated && s.tabDown && s.tabSeq != seq {
				seq = s.tabSeq
				s.mu.Unlock()
				continue
			}
			s.locating = false
			s.mu.Unlock()
			return
		}
	})
}

func (s *spellTimerSession) runNotchConfirmation(seq uint64) {
	s.deps.RunLowPriority(func() {
		prevDelay := time.Duration(0)
		for _, targetDelay := range s.deps.NotchConfirmDelays {
			wait := targetDelay - prevDelay
			prevDelay = targetDelay
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-s.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}

			s.mu.Lock()
			if !s.tabDown || s.tabSeq != seq || !s.calibrated {
				s.mu.Unlock()
				return
			}
			hasUnknown := countSpellTimerKnownRows(s.layout.rows) < len(s.enemies)
			hasAny := s.pruneAndHasActiveTimersLocked()
			equipOn := s.equip.enabled
			if !hasAny && !hasUnknown && !equipOn {
				s.mu.Unlock()
				s.hideOverlay()
				return
			}
			panel := s.layout.panel
			ox, oy := s.notchOffsetX, s.notchOffsetY
			lastRC := s.lastClientRect
			capr := s.capturer
			s.mu.Unlock()

			if capr == nil {
				return
			}
			rect := spellTimerNotchConfirmRect(panel, lastRC.W, lastRC.H)
			view, clientRC, ok, _ := s.captureClientRect(capr, rect)
			if !ok || view.Empty() || clientRC.W != lastRC.W || clientRC.H != lastRC.H {
				continue
			}
			score, rawP := findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(panel.s), panel.cx-ox, panel.line-oy, panel.s, 4)
			if score >= spellTimerNotchMin {
				newPanel := applySpellTimerNotchOffset(rawP, ox, oy)
				if math.Hypot(newPanel.cx-panel.cx, newPanel.line-panel.line) > 1.5 {
					s.mu.Lock()
					if s.tabDown && s.tabSeq == seq && s.calibrated {
						s.layout.panel = newPanel
						s.lastClientRect = clientRC
					}
					s.mu.Unlock()
					s.alignOverlayAfterSettle(newPanel)
				}
				// 一次通过即停；若仍有未认出的 -1 行则顺便截一次竖条补认（仅填 -1 行，不动已认出行）
				s.tryFillUnknownRowsAfterNotch(seq)
				return
			}
		}

		// 旧位置 ±4u 三次未通过：记录丢失并在同一次按住 Tab 内依次扩大局部、全客户区重新寻找。
		s.mu.Lock()
		stillSame := s.tabDown && s.tabSeq == seq && s.calibrated
		s.mu.Unlock()
		if !stillSame {
			return
		}
		lostAt := s.now()
		realLostAt := time.Now()
		s.deps.RecordDiagnostic(map[string]any{
			"event":  "spell_timer_panel_track",
			"action": "lost",
			"source": "notch_confirm",
		})

		if newPanel, found := s.relocatePanelInHold(seq, "notch_confirm", lostAt, realLostAt); found {
			s.alignOverlayAfterSettle(newPanel)
			s.tryFillUnknownRowsAfterNotch(seq)
			return
		}

		// 扩大局部与全客户区都找不到（确认面板未打开）：隐藏浮层并标记需要重新校准。
		s.mu.Lock()
		sameSeq := s.tabSeq == seq
		if sameSeq {
			s.calibrated = false
			s.invalidateEquipmentBindingsLocked(true)
		}
		s.mu.Unlock()
		if sameSeq {
			s.hideOverlay()
		}
	})
}

// relocatePanelInHold 在同一次按住 Tab 内重新查找面板位置：先在旧位置附近扩大局部查找，再查整个客户区。
func (s *spellTimerSession) relocatePanelInHold(seq uint64, source string, lostAt, realLostAt time.Time) (spellTimerPanel, bool) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.tabDown || s.tabSeq != seq || !s.calibrated {
		s.mu.Unlock()
		return spellTimerPanel{}, false
	}
	oldPanel := s.layout.panel
	ox, oy := s.notchOffsetX, s.notchOffsetY
	lastRC := s.lastClientRect
	capr := s.capturer
	templates := s.enemyTemplates
	s.mu.Unlock()

	if capr == nil || lastRC.W <= 0 || lastRC.H <= 0 {
		return spellTimerPanel{}, false
	}

	calcDurMs := func() int64 {
		d1 := s.now().Sub(lostAt).Milliseconds()
		d2 := time.Since(realLostAt).Milliseconds()
		if d2 > d1 {
			d1 = d2
		}
		if d1 < 0 {
			return 0
		}
		return d1
	}

	// 第 1 级：旧位置附近扩大局部查找（仅截小图，不扫全客户区）。
	expRect := spellTimerNotchExpandRect(oldPanel, lastRC.W, lastRC.H)
	if !expRect.Empty() {
		view, clientRC, ok, _ := s.captureClientRect(capr, expRect)
		if ok && !view.Empty() && clientRC.W == lastRC.W && clientRC.H == lastRC.H {
			score, rawP := findSpellTimerPanelWide(view, view.Bounds, []float64{oldPanel.s})
			if score >= spellTimerNotchMin {
				newPanel := applySpellTimerNotchOffset(rawP, ox, oy)
				if newPanel.cx > 0 && newPanel.cx < float64(clientRC.W) && newPanel.line > 0 && newPanel.line < float64(clientRC.H) {
					s.mu.Lock()
					stillValid := s.tabDown && s.tabSeq == seq && s.calibrated
					if stillValid {
						s.layout.panel = newPanel
						s.lastClientRect = clientRC
						s.hasLastKnownPanel = true
						s.lastKnownPanel = newPanel
						s.lastKnownClientW = clientRC.W
						s.lastKnownClientH = clientRC.H
						if s.equip.enabled {
							s.invalidateEquipmentBindingsLocked(false)
						}
					}
					s.mu.Unlock()
					if !stillValid {
						return spellTimerPanel{}, false
					}
					s.deps.RecordDiagnostic(map[string]any{
						"event":       "spell_timer_panel_track",
						"action":      "relocated",
						"source":      source,
						"scope":       "local",
						"dx":          math.Round((newPanel.cx-oldPanel.cx)*10) / 10,
						"dy":          math.Round((newPanel.line-oldPanel.line)*10) / 10,
						"duration_ms": calcDurMs(),
						"notch_score": math.Round(score*1000) / 1000,
					})
					return newPanel, true
				}
			}
		}
	}

	// 再次确认仍在同一次按住 Tab 内，再进行第 2 级全客户区主缩放查找（支持级间早停）。
	shouldCancel := func() bool {
		if s.ctx.Err() != nil {
			return true
		}
		s.mu.Lock()
		still := s.tabDown && s.tabSeq == seq && s.calibrated
		s.mu.Unlock()
		return !still
	}
	if shouldCancel() {
		return spellTimerPanel{}, false
	}

	// 第 2 级：全客户区主缩放查找，并通过完整面板校验（头像 + 图标自校准）防止未开面板误认。
	fullRect := spellTimerPanelCaptureRect(lastRC.W, lastRC.H)
	view, clientRC, ok, _ := s.captureClientRect(capr, fullRect)
	if !ok || view.Empty() || clientRC.W != lastRC.W || clientRC.H != lastRC.H || shouldCancel() {
		return spellTimerPanel{}, false
	}

	if len(templates) > 0 {
		hint := oldPanel
		newLayout, stats, found := locateSpellTimerPanelWithOptions(view, clientRC.W, clientRC.H, &hint, templates, spellTimerLocateOptions{
			SkipLocal:       true,
			AllowFullFrame:  true,
			AllowMultiScale: false,
			ShouldCancel:    shouldCancel,
		})
		if !found {
			return spellTimerPanel{}, false
		}
		newOX, newOY := measureSpellTimerNotchOffset(view, newLayout.panel)
		s.mu.Lock()
		stillValid := s.tabDown && s.tabSeq == seq && s.calibrated
		if stillValid {
			s.layout.panel = newLayout.panel
			s.layout.left = newLayout.left
			s.notchOffsetX = newOX
			s.notchOffsetY = newOY
			s.lastClientRect = clientRC
			s.hasLastKnownPanel = true
			s.lastKnownPanel = newLayout.panel
			s.lastKnownClientW = clientRC.W
			s.lastKnownClientH = clientRC.H
			if countSpellTimerKnownRows(newLayout.rows) >= countSpellTimerKnownRows(s.layout.rows) {
				s.layout.rows = newLayout.rows
			} else if filled, changed := fillSpellTimerUnknownRows(s.layout.rows, newLayout.rows); changed {
				s.layout.rows = filled
			}
			if s.equip.enabled {
				s.invalidateEquipmentBindingsLocked(true)
			}
		}
		equipOn := stillValid && s.equip.enabled
		s.mu.Unlock()
		if !stillValid {
			return spellTimerPanel{}, false
		}
		if equipOn {
			s.matchAllyRowsFromView(view, newLayout)
		}
		s.deps.RecordDiagnostic(map[string]any{
			"event":       "spell_timer_panel_track",
			"action":      "relocated",
			"source":      source,
			"scope":       "full",
			"dx":          math.Round((newLayout.panel.cx-oldPanel.cx)*10) / 10,
			"dy":          math.Round((newLayout.panel.line-oldPanel.line)*10) / 10,
			"duration_ms": calcDurMs(),
			"notch_score": math.Round(stats.NotchScore*1000) / 1000,
		})
		return newLayout.panel, true
	}

	score, rawP := findSpellTimerPanelWide(view, view.Bounds, []float64{oldPanel.s})
	if score < spellTimerNotchMin {
		return spellTimerPanel{}, false
	}
	newPanel := applySpellTimerNotchOffset(rawP, ox, oy)
	s.mu.Lock()
	stillValid := s.tabDown && s.tabSeq == seq && s.calibrated
	if stillValid {
		s.layout.panel = newPanel
		s.lastClientRect = clientRC
	}
	s.mu.Unlock()
	if !stillValid {
		return spellTimerPanel{}, false
	}
	s.deps.RecordDiagnostic(map[string]any{
		"event":       "spell_timer_panel_track",
		"action":      "relocated",
		"source":      source,
		"scope":       "full",
		"dx":          math.Round((newPanel.cx-oldPanel.cx)*10) / 10,
		"dy":          math.Round((newPanel.line-oldPanel.line)*10) / 10,
		"duration_ms": calcDurMs(),
		"notch_score": math.Round(score*1000) / 1000,
	})
	return newPanel, true
}

// startDragFollow 在按住 Tab 且有记录或开启装备价值时启动面板拖动小图跟踪（同一次按住 Tab 最多运行一个实例）。
func (s *spellTimerSession) startDragFollow(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.tabDown || s.tabSeq != seq || !s.calibrated {
		s.mu.Unlock()
		return
	}
	if !s.pruneAndHasActiveTimersLocked() && !s.equip.enabled {
		s.mu.Unlock()
		return
	}
	if s.trackStopCh != nil && s.activeTrackTab == seq {
		s.mu.Unlock()
		return
	}
	if s.trackStopCh != nil {
		close(s.trackStopCh)
	}
	stopCh := make(chan struct{})
	s.trackSeq++
	tSeq := s.trackSeq
	s.activeTrackTab = seq
	s.trackStopCh = stopCh
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			if s.trackSeq == tSeq {
				s.panelDragging = false
				s.activeTrackTab = 0
				if s.trackStopCh == stopCh {
					s.trackStopCh = nil
				}
			}
			s.mu.Unlock()
		}()
		defer recoverPanic("spell_timer.drag_follow")
		s.runDragFollow(seq, tSeq, stopCh)
	}()
}

// runDragFollow 拖动期间按 <= 10 次/秒的节拍只截紧凑小图跟踪缺口：
// 移动中仅调用 Move 平移窗口不重画内容；稳定或初始未动后不退出，切入低频缺口小图检查（<= 3 次/秒），
// 一旦发现缺口移动或离开旧位立即恢复高频跟随；松开 Tab、无未就绪计时或窗口失焦时立即停止。
func (s *spellTimerSession) runDragFollow(seq, tSeq uint64, stopCh <-chan struct{}) {
	s.deps.RunLowPriority(func() {
		activeInterval := s.deps.DragTrackInterval
		if activeInterval <= 0 {
			activeInterval = spellTimerDragTrackInterval
		}
		lowFreqInterval := s.deps.DragLowFreqInterval
		if lowFreqInterval <= 0 {
			lowFreqInterval = spellTimerDragLowFreqInterval
		}

		s.mu.Lock()
		if !s.tabDown || s.tabSeq != seq || s.trackSeq != tSeq || !s.calibrated {
			s.mu.Unlock()
			return
		}
		startPanel := s.layout.panel
		s.mu.Unlock()

		startClock := s.now()
		realStart := time.Now()
		var lastRealTick time.Time
		lowFreq := false
		moved := false
		stableChecks := 0
		idleChecks := 0
		trackCaptures := 0
		moveCount := 0

		for {
			// 用真实墙钟执行节拍限流：高频期 <= 10 次/秒，低频检查期 <= 3 次/秒（不受测试假时钟影响）。
			if !lastRealTick.IsZero() {
				curInterval := activeInterval
				if lowFreq {
					curInterval = lowFreqInterval
				}
				wait := curInterval - time.Since(lastRealTick)
				if wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-s.ctx.Done():
						timer.Stop()
						return
					case <-stopCh:
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}

			s.mu.Lock()
			if s.ctx.Err() != nil || !s.tabDown || s.tabSeq != seq || s.trackSeq != tSeq || !s.calibrated {
				s.mu.Unlock()
				return
			}
			if !s.pruneAndHasActiveTimersLocked() && !s.equip.enabled {
				s.mu.Unlock()
				s.hideOverlay()
				return
			}
			curPanel := s.layout.panel
			ox, oy := s.notchOffsetX, s.notchOffsetY
			lastRC := s.lastClientRect
			capr := s.capturer
			s.mu.Unlock()

			if capr == nil || lastRC.W <= 0 || lastRC.H <= 0 {
				return
			}

			// 截屏前检查游戏窗口是否仍为前台焦点：失焦、最小化或窗口关闭立即隐藏浮层并停止跟踪。
			if info, ok := capr.ProbeWindow(); !ok || !info.Found || info.Minimized || !info.Foreground {
				s.hideOverlay()
				return
			} else if info.ClientRect.W > 0 && info.ClientRect.H > 0 {
				if info.ClientRect.W != lastRC.W || info.ClientRect.H != lastRC.H {
					s.mu.Lock()
					if s.tabSeq == seq {
						s.calibrated = false
						s.hasLastKnownPanel = false
					}
					s.mu.Unlock()
					s.hideOverlay()
					return
				}
				if info.ClientRect != lastRC {
					lastRC = info.ClientRect
					s.mu.Lock()
					if s.tabSeq == seq {
						s.lastClientRect = lastRC
					}
					s.mu.Unlock()
				}
			}

			// 低频检查期与停下精校正期仅截旧位紧凑缺口小图，绝不反复扫整屏。
			useConfirm := lowFreq || (moved && stableChecks >= 1)
			var rect image.Rectangle
			if useConfirm {
				rect = spellTimerNotchConfirmRect(curPanel, lastRC.W, lastRC.H)
			} else {
				rect = spellTimerNotchTrackRect(curPanel, lastRC.W, lastRC.H)
			}
			if rect.Empty() {
				return
			}

			lastRealTick = time.Now()
			view, clientRC, ok, _ := s.captureClientRect(capr, rect)
			trackCaptures++
			if !ok || view.Empty() {
				if !lowFreq {
					idleChecks++
					if idleChecks >= spellTimerDragIdleMaxChecks {
						lowFreq = true
						idleChecks = 0
						s.mu.Lock()
						if s.trackSeq == tSeq {
							s.panelDragging = false
						}
						s.mu.Unlock()
					}
				}
				continue
			}
			if clientRC.W != lastRC.W || clientRC.H != lastRC.H {
				s.mu.Lock()
				if s.tabSeq == seq {
					s.calibrated = false
					s.hasLastKnownPanel = false
				}
				s.mu.Unlock()
				s.hideOverlay()
				return
			}

			var score float64
			var rawP spellTimerPanel
			if useConfirm {
				score, rawP = findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(curPanel.s), curPanel.cx-ox, curPanel.line-oy, curPanel.s, 4)
			} else {
				score, rawP = findSpellTimerPanelWide(view, view.Bounds, []float64{curPanel.s})
			}

			if score >= spellTimerNotchMin {
				newPanel := applySpellTimerNotchOffset(rawP, ox, oy)
				stepDist := math.Hypot(newPanel.cx-curPanel.cx, newPanel.line-curPanel.line)
				if stepDist > 1.5 {
					if lowFreq {
						// 低频检查发现缺口移动：立即恢复高频跟随节拍并重记本段拖动统计。
						startPanel = curPanel
						startClock = s.now()
						realStart = time.Now()
						trackCaptures = 1
						moveCount = 0
					}
					lowFreq = false
					moved = true
					stableChecks = 0
					idleChecks = 0
					s.mu.Lock()
					if !s.tabDown || s.tabSeq != seq || s.trackSeq != tSeq || !s.calibrated {
						s.mu.Unlock()
						return
					}
					s.panelDragging = true
					s.layout.panel = newPanel
					s.lastClientRect = clientRC
					s.hasLastKnownPanel = true
					s.lastKnownPanel = newPanel
					s.lastKnownClientW = clientRC.W
					s.lastKnownClientH = clientRC.H
					s.mu.Unlock()

					// 拖动中仅移动窗口位置，绝不重画位图内容。
					movedTimer := s.moveOverlayToPanel(newPanel)
					movedEquip := s.moveEquipmentOverlaysToPanel(newPanel)
					if movedTimer || movedEquip {
						moveCount++
					}
					continue
				}

				if lowFreq {
					// 低频待命期缺口未移动，维持低频检查。
					continue
				}

				if !moved {
					idleChecks++
					if idleChecks >= spellTimerDragIdleMaxChecks {
						// 初始按住未移动：不再退出，切入低频缺口小图检查等待后续拖动。
						lowFreq = true
						idleChecks = 0
						s.mu.Lock()
						if s.trackSeq == tSeq {
							s.panelDragging = false
						}
						s.mu.Unlock()
					}
					continue
				}

				// 拖动后连续稳定：更新亚像素精校正位置，达标后对齐浮层并切入低频检查（不再退出）。
				stableChecks++
				s.mu.Lock()
				stillValid := s.tabDown && s.tabSeq == seq && s.trackSeq == tSeq && s.calibrated
				if stillValid {
					s.layout.panel = newPanel
					s.lastClientRect = clientRC
					s.hasLastKnownPanel = true
					s.lastKnownPanel = newPanel
					s.lastKnownClientW = clientRC.W
					s.lastKnownClientH = clientRC.H
				}
				s.mu.Unlock()
				if !stillValid {
					return
				}
				if stableChecks >= spellTimerDragSettleChecks {
					s.mu.Lock()
					if s.trackSeq == tSeq {
						s.panelDragging = false
					}
					s.mu.Unlock()
					s.alignOverlayAfterSettle(newPanel)

					durMs := s.now().Sub(startClock).Milliseconds()
					if realMs := time.Since(realStart).Milliseconds(); realMs > durMs {
						durMs = realMs
					}
					if durMs < 0 {
						durMs = 0
					}
					s.deps.RecordDiagnostic(map[string]any{
						"event":       "spell_timer_panel_track",
						"action":      "settled",
						"dx":          math.Round((newPanel.cx-startPanel.cx)*10) / 10,
						"dy":          math.Round((newPanel.line-startPanel.line)*10) / 10,
						"duration_ms": durMs,
						"captures":    trackCaptures,
						"moves":       moveCount,
					})

					// 切入低频缺口小图检查，支持同一次按住 Tab 停顿后继续拖动。
					lowFreq = true
					moved = false
					stableChecks = 0
					idleChecks = 0
					startPanel = newPanel
				}
				continue
			}

			// 低频检查或精校正时发现缺口移出 ±4u：立即恢复高频跟随，下一拍用追踪小图（或按需重定位）找回。
			if useConfirm {
				if lowFreq {
					startPanel = curPanel
					startClock = s.now()
					realStart = time.Now()
					trackCaptures = 1
					moveCount = 0
				}
				lowFreq = false
				moved = true
				stableChecks = 0
				idleChecks = 0
				s.mu.Lock()
				if s.trackSeq == tSeq {
					s.panelDragging = true
				}
				s.mu.Unlock()
				continue
			}

			// 紧凑追踪小图丢目标（如极速甩动）：记丢失并在同一次按住 Tab 内扩大局部再查全客户区。
			lostAt := s.now()
			realLostAt := time.Now()
			s.deps.RecordDiagnostic(map[string]any{
				"event":  "spell_timer_panel_track",
				"action": "lost",
				"source": "drag_track",
			})
			relocatedPanel, found := s.relocatePanelInHold(seq, "drag_track", lostAt, realLostAt)
			if !found {
				s.mu.Lock()
				sameSeq := s.tabSeq == seq
				if sameSeq {
					s.calibrated = false
				}
				s.mu.Unlock()
				if sameSeq {
					s.hideOverlay()
				}
				return
			}
			lowFreq = false
			moved = true
			stableChecks = 0
			idleChecks = 0
			s.mu.Lock()
			if s.tabDown && s.tabSeq == seq && s.trackSeq == tSeq {
				s.panelDragging = true
			}
			s.mu.Unlock()
			movedTimer := s.moveOverlayToPanel(relocatedPanel)
			movedEquip := s.moveEquipmentOverlaysToPanel(relocatedPanel)
			if movedTimer || movedEquip {
				moveCount++
			}
		}
	})
}

// moveOverlayToPanel 仅移动已显示浮层窗口的屏幕位置，不触发渲染与 Show（严格保持 overlayMu -> mu 锁顺序）。
func (s *spellTimerSession) moveOverlayToPanel(panel spellTimerPanel) bool {
	s.overlayMu.Lock()
	s.mu.Lock()
	if !s.tabDown || !s.calibrated || !s.overlayVisible || s.overlay == nil || s.lastShownFrame == nil {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		return false
	}
	ov := s.overlay
	mover, canMove := ov.(spellTimerMovableOverlay)
	if !canMove {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		s.renderAndShowOverlay()
		return true
	}
	frame := s.lastShownFrame
	clientRC := s.lastClientRect
	dx := int(math.Round(panel.cx - s.lastShownPanel.cx))
	dy := int(math.Round(panel.line - s.lastShownPanel.line))
	pos := image.Pt(clientRC.X+frame.Rect.Min.X+dx, clientRC.Y+frame.Rect.Min.Y+dy)
	// 夹在游戏客户区内，避免浮层移出窗口边界
	if clientRC.W >= frame.Width {
		if pos.X < clientRC.X {
			pos.X = clientRC.X
		}
		if maxX := clientRC.X + clientRC.W - frame.Width; pos.X > maxX {
			pos.X = maxX
		}
	}
	if clientRC.H >= frame.Height {
		if pos.Y < clientRC.Y {
			pos.Y = clientRC.Y
		}
		if maxY := clientRC.Y + clientRC.H - frame.Height; pos.Y > maxY {
			pos.Y = maxY
		}
	}
	if pos == s.lastOverlayPos {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		return false
	}
	s.lastOverlayPos = pos
	s.mu.Unlock()

	mover.Move(pos)
	s.overlayMu.Unlock()
	return true
}

// alignOverlayAfterSettle 在停下校正或同次按 Tab 重定位后，将浮层对齐到精确面板位置（尺寸不变时仅 Move 不重画）。
func (s *spellTimerSession) alignOverlayAfterSettle(panel spellTimerPanel) {
	s.mu.Lock()
	if !s.tabDown || !s.calibrated || s.tracker == nil || s.overlay == nil {
		s.mu.Unlock()
		return
	}
	now := s.currentGameTimeLocked()
	nowMono := s.currentMonoSecLocked()
	s.tracker.PruneExpiredAt(now, nowMono)
	layout := s.layout
	layout.panel = panel
	clientRC := s.lastClientRect
	tracker := s.tracker
	equipOn := s.equip.enabled
	s.mu.Unlock()

	views := tracker.SnapshotAt(now, nowMono)
	if len(views) == 0 {
		s.hideTimerOverlay()
		if equipOn {
			s.renderAndShowCurrentEquipmentOverlays()
		}
		return
	}
	viewByEnemy := make(map[int]spellTimerEnemyView, len(views))
	for _, v := range views {
		viewByEnemy[v.EnemyID] = v
	}
	cards := make([]spellTimerRowCard, 0, len(views))
	for row, enemyID := range layout.rows {
		if enemyID < 0 {
			continue
		}
		if v, ok := viewByEnemy[enemyID]; ok && len(v.Spells) > 0 {
			cards = append(cards, spellTimerRowCard{Row: row, Spells: v.Spells})
		}
	}
	placements := computeSpellTimerCardRects(panel, layout.left, clientRC.W, clientRC.H, cards)
	if len(placements) == 0 {
		s.hideTimerOverlay()
		if equipOn {
			s.renderAndShowCurrentEquipmentOverlays()
		}
		return
	}
	var wantBounds image.Rectangle
	for i, pl := range placements {
		if i == 0 {
			wantBounds = pl.Rect
		} else {
			wantBounds = wantBounds.Union(pl.Rect)
		}
	}

	s.overlayMu.Lock()
	s.mu.Lock()
	stillValid := s.tabDown && s.calibrated && s.overlay != nil
	if !stillValid {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		return
	}
	ov := s.overlay
	mover, canMove := ov.(spellTimerMovableOverlay)
	if s.overlayVisible && canMove && s.lastShownFrame != nil && wantBounds.Size() == s.lastShownFrame.Rect.Size() {
		exactPos := image.Pt(s.lastClientRect.X+wantBounds.Min.X, s.lastClientRect.Y+wantBounds.Min.Y)
		moved := exactPos != s.lastOverlayPos
		if moved {
			s.lastOverlayPos = exactPos
		}
		s.mu.Unlock()
		if moved {
			mover.Move(exactPos)
		}
		s.overlayMu.Unlock()
		if equipOn {
			s.renderAndShowCurrentEquipmentOverlays()
		}
		return
	}
	s.mu.Unlock()
	s.overlayMu.Unlock()

	s.renderAndShowOverlay()
	if equipOn {
		s.renderAndShowCurrentEquipmentOverlays()
	}
}

// tryFillUnknownRowsAfterNotch 在缺口确认通过后，若存在未认出的敌人行，截一次竖条补认（只填 -1 行，不改动已认出的行）。
func (s *spellTimerSession) tryFillUnknownRowsAfterNotch(seq uint64) {
	s.mu.Lock()
	if !s.tabDown || s.tabSeq != seq || !s.calibrated || countSpellTimerKnownRows(s.layout.rows) >= len(s.enemies) {
		s.mu.Unlock()
		return
	}
	panel := s.layout.panel
	left := s.layout.left
	lastRC := s.lastClientRect
	capr := s.capturer
	templates := s.enemyTemplates
	enemyCount := len(s.enemies)
	s.mu.Unlock()

	if capr == nil || len(templates) == 0 || enemyCount == 0 {
		return
	}
	rect := spellTimerEnemyStripCaptureRect(panel, left, lastRC.W, lastRC.H)
	view, clientRC, ok, _ := s.captureClientRect(capr, rect)
	if !ok || view.Empty() || clientRC.W != lastRC.W || clientRC.H != lastRC.H {
		return
	}
	scores := scoreSpellTimerRows(view, panel, left, templates)
	jointRows, _ := assignSpellTimerRowsJoint(scores, enemyCount)

	s.mu.Lock()
	if !s.calibrated || s.layout.panel != panel || s.layout.left != left {
		s.mu.Unlock()
		return
	}
	nextRows, changed := fillSpellTimerUnknownRows(s.layout.rows, jointRows)
	if changed {
		s.layout.rows = nextRows
	}
	shouldRender := changed && s.tabDown && s.tabSeq == seq && s.pruneAndHasActiveTimersLocked()
	s.mu.Unlock()

	if shouldRender {
		s.renderAndShowOverlay()
	}
}

func (s *spellTimerSession) signalClickWorkerLocked() {
	select {
	case s.clickNotify <- struct{}{}:
	default:
	}
}

func (s *spellTimerSession) onClick(ev spellInputEvent) {
	s.mu.Lock()
	gen := s.inputGen
	s.mu.Unlock()
	s.onClickWithGen(ev, gen)
}

func (s *spellTimerSession) onClickWithGen(ev spellInputEvent, evGen uint64) {
	s.mu.Lock()
	if evGen != s.inputGen {
		s.mu.Unlock()
		return
	}
	s.clickEvents++
	if !s.calibrated {
		if s.locating && s.tabDown {
			// 首次开 Tab 定位尝试期间的点击：暂存并在定位成功后按序优先补判
			s.pendingClicks = append(s.pendingClicks, ev)
		} else {
			s.clickMiss++
		}
		s.mu.Unlock()
		return
	}
	s.clickQueue = append(s.clickQueue, ev)
	s.signalClickWorkerLocked()
	s.mu.Unlock()
}

// runClickWorker 单 goroutine 顺序消费 clickQueue，保证左键/右键及连续点击提交到 tracker 严格有序。
func (s *spellTimerSession) runClickWorker() {
	for {
		s.mu.Lock()
		if len(s.clickQueue) > 0 {
			ev := s.clickQueue[0]
			s.clickQueue = s.clickQueue[1:]
			s.mu.Unlock()
			if s.ctx.Err() != nil {
				return
			}
			s.processClickQueued(ev)
			continue
		}
		s.mu.Unlock()

		select {
		case <-s.ctx.Done():
			return
		case <-s.clickNotify:
		}
	}
}

func (s *spellTimerSession) processClickQueued(ev spellInputEvent) {
	s.mu.Lock()
	if !s.calibrated || s.tracker == nil {
		s.mu.Unlock()
		return
	}
	layout := s.layout
	clientRC := s.lastClientRect
	capr := s.capturer
	s.mu.Unlock()

	// 窗口移动后获取最新的客户区位置，统一用 spellTimerScreenToClient 换算
	if capr != nil {
		if info, ok := capr.ProbeWindow(); ok && info.Found && info.ClientRect.W > 0 && info.ClientRect.H > 0 {
			if info.ClientRect.W == clientRC.W && info.ClientRect.H == clientRC.H {
				if info.ClientRect != clientRC {
					clientRC = info.ClientRect
					s.mu.Lock()
					s.lastClientRect = clientRC
					s.mu.Unlock()
				}
			}
		}
	}

	clientX, clientY := spellTimerScreenToClient(ev.X, ev.Y, clientRC)
	hitKind, row, slot, hit := hitSpellTimerTarget(layout.panel, layout.left, clientX, clientY)
	if !hit {
		s.mu.Lock()
		s.clickMiss++
		tabDown := s.tabDown
		seq := s.tabSeq
		hasActive := false
		panel := s.layout.panel
		inPanel := ev.Button == "left" && tabDown && isPointInSpellTimerPanel(panel, clientX, clientY)
		if inPanel {
			hasActive = s.pruneAndHasActiveTimersLocked() || s.equip.enabled
			if s.equip.enabled {
				// 面板内左键点击/拖拽可能换位，分侧标记下次低频核验行顺序并废弃失配绑定。
				s.invalidateEquipmentBindingsLocked(false)
			}
		}
		s.mu.Unlock()
		// 按住 Tab 且有记录或开启装备价值时，左键点在面板非图标区域可能是开始拖动 Tab 面板，启动小图跟随。
		if inPanel && hasActive {
			s.startDragFollow(seq)
		}
		return
	}

	s.mu.Lock()
	s.clickTotal++
	s.mu.Unlock()

	s.processHitTargetClick(ev, layout, clientRC, hitKind, row, slot)
}

// safeFetchGameStats 包装 FetchGameStats 并捕获异常，确保 panic 时不会把零值 GameTime 当成功写入。
func (s *spellTimerSession) safeFetchGameStats(ctx context.Context) (st spellTimerGameStats, sentQPC, recvQPC int64, durMs int64, err error) {
	t0 := s.deps.Now()
	err = errors.New("gamestats panic")
	defer func() {
		if r := recover(); r != nil {
			durMs = s.deps.Now().Sub(t0).Milliseconds()
			if durMs < 0 {
				durMs = 0
			}
			err = &spellTimerLiveAPIError{
				Endpoint:   "gamestats",
				Stage:      "read",
				DurationMs: durMs,
				Err:        errors.New("gamestats panic recovered"),
			}
		}
	}()
	sent, _ := s.deps.QPC()
	got, fetchErr := s.deps.LiveClient.FetchGameStats(ctx)
	recv, _ := s.deps.QPC()
	durMs = s.deps.Now().Sub(t0).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	return got, sent, recv, durMs, fetchErr
}

// safeFetchPlayerList 包装 FetchPlayerList 并捕获异常。
func (s *spellTimerSession) safeFetchPlayerList(ctx context.Context) (players []spellTimerLivePlayer, durMs int64, err error) {
	t0 := s.deps.Now()
	err = errors.New("playerlist panic")
	defer func() {
		if r := recover(); r != nil {
			durMs = s.deps.Now().Sub(t0).Milliseconds()
			if durMs < 0 {
				durMs = 0
			}
			err = &spellTimerLiveAPIError{
				Endpoint:   "playerlist",
				Stage:      "read",
				DurationMs: durMs,
				Err:        errors.New("playerlist panic recovered"),
			}
		}
	}()
	got, fetchErr := s.deps.LiveClient.FetchPlayerList(ctx)
	durMs = s.deps.Now().Sub(t0).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	return got, durMs, fetchErr
}

// safeFetchAllGameData 包装可选的 FetchAllGameData 兜底接口并捕获异常。
func (s *spellTimerSession) safeFetchAllGameData(ctx context.Context, client spellTimerAllGameDataClient) (all spellTimerAllGameData, sentQPC, recvQPC int64, durMs int64, err error) {
	t0 := s.deps.Now()
	err = errors.New("allgamedata panic")
	defer func() {
		if r := recover(); r != nil {
			durMs = s.deps.Now().Sub(t0).Milliseconds()
			if durMs < 0 {
				durMs = 0
			}
			err = &spellTimerLiveAPIError{
				Endpoint:   "allgamedata",
				Stage:      "read",
				DurationMs: durMs,
				Err:        errors.New("allgamedata panic recovered"),
			}
		}
	}()
	sent, _ := s.deps.QPC()
	got, fetchErr := client.FetchAllGameData(ctx)
	recv, _ := s.deps.QPC()
	durMs = s.deps.Now().Sub(t0).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	return got, sent, recv, durMs, fetchErr
}

// probeGameTimeAtStart 会话开始时探测一次 gamestats 是否可读并校准对局时间（不加轮询）。
func (s *spellTimerSession) probeGameTimeAtStart() {
	if s.ctx.Err() != nil || s.deps.LiveClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
	st, sent, recv, durMs, err := s.safeFetchGameStats(ctx)
	cancel()
	if s.ctx.Err() != nil {
		return
	}
	if err == nil {
		s.mu.Lock()
		resolved := s.applyGameTimeCalibrationLocked(st.GameTime, (sent+recv)/2)
		shouldRender := resolved > 0 && s.tabDown && s.calibrated
		s.mu.Unlock()
		s.deps.RecordDiagnostic(map[string]any{
			"event":       "spell_timer_gamestats_probe",
			"ok":          true,
			"duration_ms": durMs,
		})
		if shouldRender {
			s.renderAndShowOverlay()
		}
		return
	}

	errDiag := spellTimerLiveAPIErrorDiag("gamestats", 1, durMs, err)
	s.deps.RecordDiagnostic(errDiag)
	probeDiag := map[string]any{
		"event":       "spell_timer_gamestats_probe",
		"ok":          false,
		"stage":       errDiag["stage"],
		"http_status": errDiag["http_status"],
		"duration_ms": errDiag["duration_ms"],
	}
	if f, ok := errDiag["field"]; ok {
		probeDiag["field"] = f
	}
	if ft, ok := errDiag["field_type"]; ok {
		probeDiag["field_type"] = ft
	}
	s.deps.RecordDiagnostic(probeDiag)
}

// triggerGameTimeCalibrationOnTabDown 每次按下 Tab 异步校准一次对局时间；
// 若当前存在无对局时间的相对计时记录，读到后立即回填换算成就绪时刻、重算传送 10:00 规则并刷新浮层。
func (s *spellTimerSession) triggerGameTimeCalibrationOnTabDown(seq uint64) {
	if s.deps.LiveClient == nil {
		return
	}
	s.mu.Lock()
	if s.lastCalibTabSeq == seq {
		s.mu.Unlock()
		return
	}
	s.lastCalibTabSeq = seq
	s.mu.Unlock()

	go func(tabSeq uint64) {
		defer recoverPanic("spell_timer.tab_clock_calib")
		ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
		st, sent, recv, durMs, err := s.safeFetchGameStats(ctx)
		cancel()
		if s.ctx.Err() != nil {
			return
		}

		var (
			gotTime    bool
			gameTime   float64
			midQPC     int64
			allPlayers []spellTimerLivePlayer
		)
		if err == nil {
			gotTime = true
			gameTime = st.GameTime
			midQPC = (sent + recv) / 2
		} else {
			s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("gamestats", 1, durMs, err))
			if allClient, ok := s.deps.LiveClient.(spellTimerAllGameDataClient); ok && allClient != nil {
				allCtx, allCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				allData, aSent, aRecv, aDurMs, aErr := s.safeFetchAllGameData(allCtx, allClient)
				allCancel()
				if s.ctx.Err() != nil {
					return
				}
				if aErr != nil {
					s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("allgamedata", 1, aDurMs, aErr))
				} else {
					if allData.HasGameTime {
						gotTime = true
						gameTime = allData.GameStats.GameTime
						midQPC = (aSent + aRecv) / 2
					}
					if allData.HasPlayers {
						allPlayers = allData.Players
					}
				}
			}
		}

		if len(allPlayers) > 0 {
			syncNow := 0.0
			if gotTime {
				syncNow = gameTime
			}
			s.syncEnemiesFromPlayerList(syncNow, allPlayers)
		}
		if !gotTime || s.ctx.Err() != nil {
			return
		}

		s.mu.Lock()
		resolved := s.applyGameTimeCalibrationLocked(gameTime, midQPC)
		shouldRender := resolved > 0 && s.tabDown && s.calibrated
		s.mu.Unlock()
		if shouldRender {
			s.renderAndShowOverlay()
		}
	}(seq)
}

// triggerEventDataOnTabDown 仅在每次按下 Tab 时低优先级读取一次 /liveclientdata/eventdata，绝不轮询、绝不阻塞点击读取。
func (s *spellTimerSession) triggerEventDataOnTabDown(seq uint64) {
	evClient, ok := s.deps.LiveClient.(spellTimerEventDataClient)
	if !ok || evClient == nil {
		return
	}
	s.mu.Lock()
	if s.lastEventTabSeq == seq {
		s.mu.Unlock()
		return
	}
	s.lastEventTabSeq = seq
	s.mu.Unlock()

	go func(tabSeq uint64) {
		defer recoverPanic("spell_timer.tab_eventdata")
		s.deps.RunLowPriority(func() {
			t0 := s.deps.Now()
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			events, err := evClient.FetchEventData(ctx)
			cancel()
			durMs := s.deps.Now().Sub(t0).Milliseconds()
			if s.ctx.Err() != nil {
				return
			}
			if err != nil {
				s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("eventdata", 1, durMs, err))
				return
			}
			s.mu.Lock()
			selfTeam := s.selfTeam
			players := append([]spellTimerLivePlayer(nil), s.enemies...)
			tracker := s.tracker
			tabStillDown := s.tabDown && s.tabSeq == tabSeq
			overlayVisible := s.overlayVisible
			s.mu.Unlock()
			if tracker == nil || len(players) == 0 {
				return
			}
			// 合并己方列表（若需要完整队伍匹配，enemies 均属敌方，直接用 enemies 识别敌方事件）
			summary := summarizeSpellTimerEvents(events, players, selfTeam)
			tracker.UpdateEventSummary(summary)
			if tabStillDown && overlayVisible {
				s.renderAndShowOverlay()
			}
		})
	}(seq)
}

// refreshTopNativeTPQuestFromView 从已有截图中免费读取上路本带传送敌人的任务图标是否点亮（0 额外截图）。
func (s *spellTimerSession) refreshTopNativeTPQuestFromView(view MayhemPixelView, layout spellTimerLayout) {
	if view.Empty() {
		return
	}
	s.mu.Lock()
	enemies := append([]spellTimerLivePlayer(nil), s.enemies...)
	tracker := s.tracker
	s.mu.Unlock()
	if tracker == nil || len(enemies) == 0 {
		return
	}
	for row, enemyID := range layout.rows {
		if enemyID < 0 || enemyID >= len(enemies) {
			continue
		}
		p := enemies[enemyID]
		if !strings.EqualFold(p.Position, "TOP") {
			continue
		}
		if p.Spells[0] != "SummonerTeleport" && p.Spells[1] != "SummonerTeleport" {
			continue
		}
		res := inspectSpellTimerQuestIcon(view, layout.panel, layout.left, row, nil)
		if res.Valid {
			if res.IsLit {
				tracker.SetEnemyTopQuestLit(enemyID, spellTimerTriYes)
			} else {
				tracker.SetEnemyTopQuestLit(enemyID, spellTimerTriNo)
			}
		}
	}
}

// ensureEnemyUltimateSpecLocked 确保敌人已加载大招规格与大招图标（按 championID 缓存）。
func (s *spellTimerSession) ensureEnemyUltimateSpec(enemyID int, champID int64) {
	if champID <= 0 || s.deps.LoadUltimateSpec == nil {
		return
	}
	s.mu.Lock()
	if s.ultSpecs != nil {
		if _, exists := s.ultSpecs[champID]; exists {
			s.mu.Unlock()
			return
		}
	}
	tracker := s.tracker
	s.mu.Unlock()

	spec, ok := s.deps.LoadUltimateSpec(s.ctx, champID)
	if !ok {
		return
	}
	var icon *MayhemPixelView
	if s.deps.LoadUltimateIcon != nil && spec.IconPath != "" {
		if v, okIcon := s.deps.LoadUltimateIcon(s.ctx, spec); okIcon && v != nil {
			icon = v
		}
	}
	s.mu.Lock()
	if s.ultSpecs == nil {
		s.ultSpecs = make(map[int64]spellTimerUltimateSpec)
	}
	s.ultSpecs[champID] = spec
	if icon != nil {
		s.setSpellIconLocked(spellTimerUltimateIconKey(champID), icon)
	}
	s.mu.Unlock()
	if tracker != nil {
		tracker.SetEnemyChampionInfo(enemyID, champID, spec, true)
	}
}

// setSpellIconLocked 在持 s.mu 时以写时复制发布单个技能/大招图标，绝不原地写已发布 map，
// 保证渲染读路径无复制并发安全读取，同时保留其他并发加载结果并避免无变化时的重复分配。
func (s *spellTimerSession) setSpellIconLocked(key string, icon *MayhemPixelView) {
	if key == "" || icon == nil {
		return
	}
	if cur, ok := s.spellIcons[key]; ok && cur == icon {
		return
	}
	next := make(map[string]*MayhemPixelView, len(s.spellIcons)+1)
	for k, v := range s.spellIcons {
		next[k] = v
	}
	next[key] = icon
	s.spellIcons = next
}

// mergeSpellIconsIfAbsentLocked 在持 s.mu 时以写时复制合入尚不存在的图标缓存项；
// 若全部键已存在则零分配直接返回，确保旧快照不被原地修改且不丢失其他并发加载结果。
func (s *spellTimerSession) mergeSpellIconsIfAbsentLocked(updates map[string]*MayhemPixelView) {
	if len(updates) == 0 {
		return
	}
	addCount := 0
	for k, v := range updates {
		if k == "" || v == nil {
			continue
		}
		if _, exists := s.spellIcons[k]; !exists {
			addCount++
		}
	}
	if addCount == 0 {
		return
	}
	next := make(map[string]*MayhemPixelView, len(s.spellIcons)+addCount)
	for k, v := range s.spellIcons {
		next[k] = v
	}
	for k, v := range updates {
		if k == "" || v == nil {
			continue
		}
		if _, exists := next[k]; !exists {
			next[k] = v
		}
	}
	s.spellIcons = next
}

func (s *spellTimerSession) processHitClick(ev spellInputEvent, layout spellTimerLayout, clientRC MayhemWindowRect, row, slot int) {
	s.processHitTargetClick(ev, layout, clientRC, spellTimerHitSummoner, row, slot)
}

func (s *spellTimerSession) processHitTargetClick(ev spellInputEvent, layout spellTimerLayout, clientRC MayhemWindowRect, hitKind spellTimerHitKind, row, slot int) {
	apiStart := s.deps.Now()

	// 点了就算：立刻以点击 QPC（缺失时取当前 QPC）定准点击时刻，绝不因 2999 接口失败丢弃点击。
	clickQPC := ev.ClickQPC
	if clickQPC <= 0 {
		clickQPC, _ = s.deps.QPC()
	}
	tabQPC := ev.TabQPC
	if tabQPC <= 0 {
		tabQPC = clickQPC
	}

	// 并行请求 gamestats、playerlist，并在低优先级线程截敌方 5 行「技能图标 + 头像」竖条计算整张得分表。
	// 预先将 statsErr / playersErr 置为未完成错误，保证协程异常恢复时绝不把零值当成功写入记录。
	var (
		wg            sync.WaitGroup
		stats         spellTimerGameStats
		statsSentQPC  int64
		statsRecvQPC  int64
		statsErr      = errors.New("gamestats unfinished")
		players       []spellTimerLivePlayer
		playersErr    = errors.New("playerlist unfinished")
		faceCaptureMs int64
		stripView     MayhemPixelView
		hasStripView  bool
		stripScores   spellTimerRowScores
		hasStripScore bool
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_stats")
		for attempt := 1; attempt <= 2; attempt++ {
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			st, sent, recv, durMs, err := s.safeFetchGameStats(ctx)
			cancel()
			if err == nil {
				stats, statsSentQPC, statsRecvQPC, statsErr = st, sent, recv, nil
				return
			}
			statsErr = err
			if s.ctx.Err() != nil {
				return
			}
			s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("gamestats", attempt, durMs, err))
		}
	}()

	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_players")
		for attempt := 1; attempt <= 2; attempt++ {
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			pl, durMs, err := s.safeFetchPlayerList(ctx)
			cancel()
			if err == nil {
				players, playersErr = pl, nil
				return
			}
			playersErr = err
			if s.ctx.Err() != nil {
				return
			}
			s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("playerlist", attempt, durMs, err))
		}
	}()

	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_strip")
		s.deps.RunLowPriority(func() {
			s.mu.Lock()
			capr := s.capturer
			templates := s.enemyTemplates
			s.mu.Unlock()
			if capr == nil {
				return
			}
			rect := spellTimerEnemyStripCaptureRect(layout.panel, layout.left, clientRC.W, clientRC.H)
			view, _, ok, capMs := s.captureClientRect(capr, rect)
			faceCaptureMs = capMs
			if !ok || view.Empty() {
				return
			}
			stripView = view
			hasStripView = true
			if len(templates) > 0 {
				stripScores = scoreSpellTimerRows(view, layout.panel, layout.left, templates)
				hasStripScore = true
			}
		})
	}()

	wg.Wait()

	// 会话已结束或已换局：直接丢弃迟到响应
	if s.ctx.Err() != nil {
		return
	}

	timeSource := ""
	playersSource := ""
	if statsErr == nil {
		timeSource = "gamestats"
	}
	if playersErr == nil && len(players) > 0 {
		playersSource = "playerlist"
	}

	// 兜底：若 gamestats 或 playerlist 任一失败，仅读一次 allgamedata 并同时复用于时间与玩家信息
	if (timeSource == "" || playersSource == "") && s.ctx.Err() == nil {
		if allClient, ok := s.deps.LiveClient.(spellTimerAllGameDataClient); ok && allClient != nil {
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			allData, aSent, aRecv, aDurMs, aErr := s.safeFetchAllGameData(ctx, allClient)
			cancel()
			if s.ctx.Err() != nil {
				return
			}
			if aErr != nil {
				s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("allgamedata", 1, aDurMs, aErr))
			} else {
				if timeSource == "" && allData.HasGameTime {
					stats = allData.GameStats
					statsSentQPC = aSent
					statsRecvQPC = aRecv
					statsErr = nil
					timeSource = "allgamedata"
				}
				if playersSource == "" && allData.HasPlayers && len(allData.Players) > 0 {
					players = allData.Players
					playersErr = nil
					playersSource = "allgamedata"
				}
			}
		}
	}

	if playersSource == "" {
		playersSource = "cached"
	}
	apiMs := s.deps.Now().Sub(apiStart).Milliseconds()
	if apiMs < 0 {
		apiMs = 0
	}

	s.mu.Lock()
	freq := float64(s.qpcFreq)
	if freq <= 0 {
		freq = 1_000_000
	}
	clickSec := float64(clickQPC) / freq
	tabSec := float64(tabQPC) / freq

	var (
		tClick      float64
		tTab        float64
		hasGameTime bool
	)
	if timeSource == "gamestats" || timeSource == "allgamedata" {
		sentSec := float64(statsSentQPC) / freq
		recvSec := float64(statsRecvQPC) / freq
		tClick = spellTimerClickGameTime(stats.GameTime, sentSec, recvSec, clickSec)
		tTab = spellTimerClickGameTime(stats.GameTime, sentSec, recvSec, tabSec)
		if tClick < 0 {
			tClick = 0
		}
		if tTab < 0 {
			tTab = 0
		}
		hasGameTime = true
		s.applyGameTimeCalibrationLocked(stats.GameTime, (statsSentQPC+statsRecvQPC)/2)
	} else if s.hasBaseTime {
		timeSource = "calibrated"
		tClick = s.baseGameTime + float64(clickQPC-s.baseQPC)/freq
		tTab = s.baseGameTime + float64(tabQPC-s.baseQPC)/freq
		if tClick < 0 {
			tClick = 0
		}
		if tTab < 0 {
			tTab = 0
		}
		hasGameTime = true
	} else {
		timeSource = "none"
		hasGameTime = false
	}

	// 先通过联合分配更新行映射（仅在全部认清且待改行未被遮挡时生效），再决定点的是哪个敌人；绝不只改被点的那一行
	rowsChanged := false
	if hasStripScore && len(s.enemies) > 0 {
		if nextRows, changed := updateSpellTimerRowsOnClick(s.layout.rows, stripScores, len(s.enemies)); changed {
			s.layout.rows = nextRows
			rowsChanged = true
		}
	}
	knownRows := countSpellTimerKnownRows(s.layout.rows)
	enemyID := s.layout.rows[row]
	champID := int64(0)
	if enemyID >= 0 && enemyID < len(s.enemyChampionIDs) {
		champID = s.enemyChampionIDs[enemyID]
	}
	tracker := s.tracker
	s.mu.Unlock()

	hitKindStr := spellTimerHitKindString(hitKind)

	if tracker == nil || enemyID < 0 {
		if enemyID < 0 {
			s.deps.RecordDiagnostic(map[string]any{
				"event":          "spell_timer_click",
				"hit_kind":       hitKindStr,
				"time_source":    timeSource,
				"players_source": playersSource,
				"row":            row,
				"slot":           slot,
				"champion_id":    int64(0),
				"rows_changed":   rowsChanged,
				"known_rows":     knownRows,
				"api_ms":         apiMs,
				"capture_ms":     faceCaptureMs,
				"result":         "row-unknown",
			})
		}
		return
	}

	// 仅在读到新鲜玩家列表时刷新敌方装备/等级/技能；否则沿用本局缓存快照
	if playersSource == "playerlist" || playersSource == "allgamedata" {
		s.syncEnemiesFromPlayerList(tClick, players)
	}

	// 复用本次点击已截取的 stripView 读取上路本带传送的任务图标亮暗状态（0 额外截图）
	if hasStripView {
		s.mu.Lock()
		curLayout := s.layout
		s.mu.Unlock()
		s.refreshTopNativeTPQuestFromView(stripView, curLayout)
	}

	s.mu.Lock()
	var enemyPlayer spellTimerLivePlayer
	if enemyID >= 0 && enemyID < len(s.enemies) {
		enemyPlayer = s.enemies[enemyID]
	}
	tpIcon := s.spellIcons["SummonerTeleport"]
	s.mu.Unlock()

	recordSpell := func(raw string) (spellTimerClickOutcome, string) {
		if hasGameTime {
			return tracker.RecordWithReason(enemyID, raw, tTab, tClick, ev.TabQPC)
		}
		return tracker.RecordRelativeWithReason(enemyID, raw, tabSec, clickSec, ev.TabQPC)
	}

	var rawSpell string
	var spellKey string
	var outcome spellTimerClickOutcome
	var rejectReason string
	var questInspect *spellTimerQuestInspectResult

	switch hitKind {
	case spellTimerHitUltimate:
		s.ensureEnemyUltimateSpec(enemyID, champID)
		rawSpell = spellTimerKeyUltimate
		spellKey = spellTimerKeyUltimate
		if ev.Button == "right" {
			outcome = tracker.Cancel(enemyID, rawSpell, ev.TabQPC)
		} else {
			outcome, rejectReason = recordSpell(rawSpell)
		}

	case spellTimerHitQuest:
		rawSpell = spellTimerKeyQuestTeleport
		spellKey = spellTimerKeyQuestTeleport
		if hasStripView {
			res := inspectSpellTimerQuestIcon(stripView, layout.panel, layout.left, row, tpIcon)
			questInspect = &res
		} else {
			res := spellTimerQuestInspectResult{}
			questInspect = &res
		}
		if ev.Button == "right" {
			outcome = tracker.Cancel(enemyID, rawSpell, ev.TabQPC)
		} else {
			isTop := strings.EqualFold(enemyPlayer.Position, "TOP")
			hasNativeTP := enemyPlayer.Spells[0] == "SummonerTeleport" || enemyPlayer.Spells[1] == "SummonerTeleport"
			if !isTop {
				outcome = spellTimerOutcomeUnsupported
				rejectReason = "quest-not-top"
			} else if hasNativeTP {
				outcome = spellTimerOutcomeUnsupported
				rejectReason = "quest-has-native-tp"
			} else if !questInspect.Valid || !questInspect.IsTeleport {
				outcome = spellTimerOutcomeUnsupported
				rejectReason = "quest-not-teleport"
			} else if !questInspect.IsLit {
				outcome = spellTimerOutcomeUnsupported
				rejectReason = "quest-not-lit"
			} else {
				outcome, _ = recordSpell(rawSpell)
			}
		}

	default:
		if slot >= 0 && slot < 2 {
			rawSpell = enemyPlayer.RawSpells[slot]
		}
		if ev.Button == "right" {
			outcome = tracker.Cancel(enemyID, rawSpell, ev.TabQPC)
		} else {
			outcome, _ = recordSpell(rawSpell)
		}
		spellKey, _ = canonicalSpellTimerKey(rawSpell)
	}

	tabToClickMs := int64(math.Round((clickSec - tabSec) * 1000))
	if tabToClickMs < 0 {
		tabToClickMs = 0
	}

	s.mu.Lock()
	switch outcome {
	case spellTimerOutcomeRecorded, spellTimerOutcomeRestarted:
		s.clickRecorded++
	case spellTimerOutcomeCanceled:
		s.clickCanceled++
	}
	tabStillDown := s.tabDown
	s.mu.Unlock()

	resultStr := string(outcome)
	if hitKind == spellTimerHitUltimate && outcome == spellTimerOutcomeUnsupported {
		resultStr = "ult-unsupported"
	}
	clickDiag := map[string]any{
		"event":           "spell_timer_click",
		"hit_kind":        hitKindStr,
		"time_source":     timeSource,
		"players_source":  playersSource,
		"row":             row,
		"slot":            slot,
		"champion_id":     champID,
		"level":           enemyPlayer.Level,
		"rows_changed":    rowsChanged,
		"known_rows":      knownRows,
		"spell":           spellKey,
		"tab_to_click_ms": tabToClickMs,
		"api_ms":          apiMs,
		"capture_ms":      faceCaptureMs,
		"result":          resultStr,
	}
	if rejectReason != "" {
		clickDiag["reason"] = rejectReason
	}
	if questInspect != nil {
		clickDiag["quest_ncc"] = math.Round(questInspect.NCC*10000) / 10000
		clickDiag["quest_chroma_ratio"] = math.Round(questInspect.ChromaRatio*10000) / 10000
		clickDiag["quest_is_tp"] = questInspect.IsTeleport
		clickDiag["quest_is_lit"] = questInspect.IsLit
	}
	if hitKind == spellTimerHitSummoner && outcome == spellTimerOutcomeUnsupported {
		clickDiag["raw_spell"] = truncateSpellTimerRawSpell(rawSpell, 60)
	}
	s.deps.RecordDiagnostic(clickDiag)

	if outcome == spellTimerOutcomeRecorded || outcome == spellTimerOutcomeRestarted {
		if diag, ok := tracker.ReadyDiag(enemyID, spellKey); ok {
			s.deps.RecordDiagnostic(map[string]any{
				"event":          "spell_timer_ready",
				"spell":          diag.Spell,
				"level":          diag.Level,
				"position":       diag.Position,
				"primary_tree":   diag.PrimaryTree,
				"secondary_tree": diag.SecondaryTree,
				"keystone":       diag.Keystone,
				"base_cd":        math.Round(diag.BaseCD*10) / 10,
				"earliest":       math.Round(diag.Earliest*10) / 10,
				"latest":         math.Round(diag.Latest*10) / 10,
				"haste":          diag.Haste,
				"haste_fast":     diag.HasteFast,
				"haste_slow":     diag.HasteSlow,
				"haste_sources":  diag.HasteSources,
				"cosmic_source":  diag.CosmicSource,
				"top_quest_lit":  diag.TopQuestLit,
			})
		}
	}

	if tabStillDown {
		s.mu.Lock()
		hasActive := s.pruneAndHasActiveTimersLocked()
		s.mu.Unlock()
		if hasActive {
			s.renderAndShowOverlay()
		} else {
			// 右键取消最后一张计时卡时仅隐藏计时浮层，保留独立内嵌装备价值窗。
			s.hideTimerOverlay()
		}
	}
}

// truncateSpellTimerRawSpell 按字符数截断原始技能名，避免诊断日志写入过长或非法 UTF-8 片段。
func truncateSpellTimerRawSpell(raw string, maxRunes int) string {
	if maxRunes <= 0 || len(raw) <= maxRunes {
		return raw
	}
	runes := []rune(raw)
	if len(runes) <= maxRunes {
		return raw
	}
	return string(runes[:maxRunes])
}

func (s *spellTimerSession) syncEnemiesFromPlayerList(now float64, players []spellTimerLivePlayer) {
	if len(players) == 0 {
		return
	}

	s.mu.Lock()
	selfTeam := s.selfTeam
	tracker := s.tracker
	if tracker == nil || len(s.enemies) == 0 {
		s.mu.Unlock()
		return
	}

	// 优先沿用会话建立时确定的 selfTeam（兼容 activeplayername 兜底），避免装备和等级失同步
	var latestEnemies []spellTimerLivePlayer
	if selfTeam != "" {
		for _, p := range players {
			if p.Team != "" && p.Team != selfTeam {
				latestEnemies = append(latestEnemies, p)
				if len(latestEnemies) == 5 {
					break
				}
			}
		}
	}
	if len(latestEnemies) == 0 {
		_, latestEnemies = selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, "")
	}
	if len(latestEnemies) == 0 {
		s.mu.Unlock()
		return
	}

	// 按唯一玩家身份优先匹配；若存在重复英雄且身份缺失，则按「英雄键 + 出现序号」独立对齐，避免互相覆盖装备与等级。
	matchedLatest := make([]bool, len(latestEnemies))
	byID := make(map[string]int, len(latestEnemies))
	for j, p := range latestEnemies {
		for _, k := range spellTimerPlayerIdentityKeys(p) {
			if k != "" {
				if _, exists := byID[k]; !exists {
					byID[k] = j
				}
			}
		}
	}
	byChampList := make(map[string][]int, len(latestEnemies))
	for j, p := range latestEnemies {
		lk := strings.ToLower(strings.TrimSpace(p.ChampionKey))
		if lk != "" {
			byChampList[lk] = append(byChampList[lk], j)
		}
	}
	for i := range s.enemies {
		pick := -1
		for _, k := range spellTimerPlayerIdentityKeys(s.enemies[i]) {
			if j, ok := byID[k]; ok && !matchedLatest[j] {
				pick = j
				break
			}
		}
		if pick < 0 {
			lk := strings.ToLower(strings.TrimSpace(s.enemies[i].ChampionKey))
			for _, j := range byChampList[lk] {
				if !matchedLatest[j] {
					pick = j
					break
				}
			}
		}
		if pick >= 0 {
			matchedLatest[pick] = true
			updated := latestEnemies[pick]
			s.enemies[i] = updated
			tracker.UpdateEnemy(now, toSpellTimerTrackedEnemy(i, updated))
		}
	}
	s.mu.Unlock()
}

func (s *spellTimerSession) currentGameTimeLocked() float64 {
	if !s.hasBaseTime {
		return 0
	}
	nowQPC, freq := s.deps.QPC()
	if freq <= 0 {
		freq = s.qpcFreq
	}
	if freq <= 0 {
		return s.baseGameTime
	}
	elapsed := float64(nowQPC-s.baseQPC) / float64(freq)
	if elapsed < 0 {
		elapsed = 0
	}
	return s.baseGameTime + elapsed
}

func (s *spellTimerSession) renderAndShowOverlay() {
	s.mu.Lock()
	if !s.tabDown || !s.calibrated || s.tracker == nil || s.overlay == nil {
		s.mu.Unlock()
		return
	}
	now := s.currentGameTimeLocked()
	nowMono := s.currentMonoSecLocked()
	s.tracker.PruneExpiredAt(now, nowMono)
	layout := s.layout
	clientRC := s.lastClientRect
	icons := s.spellIcons
	rasterizer := s.rasterizer
	if s.renderer == nil {
		s.renderer = newSpellTimerRenderer()
	}
	renderer := s.renderer
	ov := s.overlay
	tracker := s.tracker
	s.mu.Unlock()

	views := tracker.SnapshotAt(now, nowMono)
	if len(views) == 0 {
		s.hideTimerOverlay()
		return
	}
	viewByEnemy := make(map[int]spellTimerEnemyView, len(views))
	for _, v := range views {
		viewByEnemy[v.EnemyID] = v
	}

	cards := make([]spellTimerRowCard, 0, len(views))
	for row, enemyID := range layout.rows {
		if enemyID < 0 {
			continue
		}
		if v, ok := viewByEnemy[enemyID]; ok && len(v.Spells) > 0 {
			cards = append(cards, spellTimerRowCard{
				Row:    row,
				Spells: v.Spells,
			})
		}
	}
	if len(cards) == 0 {
		s.hideTimerOverlay()
		return
	}

	t0 := s.now()
	frame, reused := renderer.Render(layout.panel, layout.left, clientRC.W, clientRC.H, cards, icons, rasterizer)
	if frame == nil {
		s.hideTimerOverlay()
		return
	}

	s.overlayMu.Lock()
	s.mu.Lock()
	stillValid := s.tabDown && s.calibrated && s.overlay == ov
	wasVisible := s.overlayVisible
	lastFrame := s.lastShownFrame
	lastOrigin := s.lastShownOrigin
	if stillValid {
		clientRC = s.lastClientRect
	}
	origin := image.Pt(clientRC.X, clientRC.Y)
	wantPos := origin.Add(frame.Rect.Min)
	// 仅在浮层当前可见、坐标与位置未变且复用同一帧位图时跳过 Show；隐藏再显示或坐标变更仍须重新 Show。
	skipShow := stillValid && wasVisible && reused && lastFrame == frame && lastOrigin == origin && s.lastOverlayPos == wantPos
	if stillValid && !skipShow {
		s.overlayVisible = true
		s.lastShownFrame = frame
		s.lastShownOrigin = origin
		s.lastShownPanel = layout.panel
		s.lastOverlayPos = wantPos
	}
	s.mu.Unlock()
	if stillValid && !skipShow {
		showOK := true
		if ovRes, ok := ov.(spellTimerOverlayWithResult); ok {
			showOK = ovRes.ShowWithResult(origin, frame)
		} else {
			ov.Show(origin, frame)
		}
		elapsedMs := s.now().Sub(t0).Milliseconds()
		if elapsedMs < 0 {
			elapsedMs = 0
		}
		s.mu.Lock()
		if showOK {
			s.overlayShows++
			s.redrawCount++
			s.redrawTotalMs += elapsedMs
		} else {
			s.overlayShowFailed++
			s.overlayVisible = false
			s.lastShownFrame = nil
		}
		s.mu.Unlock()
	}
	s.overlayMu.Unlock()
}

func (s *spellTimerSession) runPeriodicMaintenance() {
	redrawTicker := time.NewTicker(s.deps.RedrawInterval)
	clockTicker := time.NewTicker(s.deps.ClockSyncInterval)
	defer redrawTicker.Stop()
	defer clockTicker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-redrawTicker.C:
			// 先执行只读前台核对（确认失焦时立即取消在途任务、递增代次、失效本次按住并隐藏装备浮层），再决定本拍是否刷新。
			s.onMaintenanceForegroundCheck()

			s.mu.Lock()
			tabDown := s.tabDown
			tabSeq := s.tabSeq
			calibrated := s.calibrated
			visible := s.overlayVisible && tabDown
			dragging := s.panelDragging
			hasAny := s.pruneAndHasActiveTimersLocked()
			equipOn := s.equip.enabled && !s.equip.closed && !s.equip.focusLostHold
			s.mu.Unlock()
			if visible && !hasAny {
				// 全部技能到达最晚就绪时间：仅隐藏计时卡浮层，不关闭独立的内嵌装备价值窗口。
				s.hideTimerOverlay()
			} else if visible && hasAny && !dragging {
				s.renderAndShowOverlay()
			}
			if tabDown && calibrated && equipOn && !dragging {
				s.onEquipmentMaintenanceTick(tabSeq)
			}
		case <-clockTicker.C:
			s.mu.Lock()
			visible := s.overlayVisible && s.tabDown
			hasAny := s.pruneAndHasActiveTimersLocked()
			s.mu.Unlock()
			if visible && hasAny {
				ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				st, sent, recv, durMs, err := s.safeFetchGameStats(ctx)
				cancel()
				var (
					gotTime  bool
					gameTime float64
					midQPC   int64
				)
				if err == nil {
					gotTime = true
					gameTime = st.GameTime
					midQPC = (sent + recv) / 2
				} else if s.ctx.Err() == nil {
					s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("gamestats", 1, durMs, err))
					if allClient, ok := s.deps.LiveClient.(spellTimerAllGameDataClient); ok && allClient != nil {
						allCtx, allCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
						allData, aSent, aRecv, aDurMs, aErr := s.safeFetchAllGameData(allCtx, allClient)
						allCancel()
						if aErr != nil && s.ctx.Err() == nil {
							s.deps.RecordDiagnostic(spellTimerLiveAPIErrorDiag("allgamedata", 1, aDurMs, aErr))
						} else if aErr == nil && allData.HasGameTime {
							gotTime = true
							gameTime = allData.GameStats.GameTime
							midQPC = (aSent + aRecv) / 2
						}
					}
				}
				if gotTime && s.ctx.Err() == nil {
					s.mu.Lock()
					resolved := s.applyGameTimeCalibrationLocked(gameTime, midQPC)
					shouldRender := resolved > 0 && s.tabDown && s.calibrated
					s.mu.Unlock()
					if shouldRender {
						s.renderAndShowOverlay()
					}
				}
			}
		}
	}
}

// onMaintenanceForegroundCheck 复用每秒维护 ticker 执行只读前台核对：
// - 统计 fg_match_sec / fg_other_sec；
// - 前台连续 2 次核对为另一可见有效的 RiotWindowClass 窗口且距上次重绑 >= WindowRebindCooldown 时请求主循环重绑；
// - 前台绑定匹配累计达到 NoSignalFirstSec（之后每 NoSignalRepeatSec，本局最多 NoSignalMaxRestarts 次）仍未收到任何 Tab 时请求无信号重启；
// - 收到首次 Tab 后永不再触发无信号自愈。
func (s *spellTimerSession) onMaintenanceForegroundCheck() {
	s.mu.Lock()
	capr := s.capturer
	boundHWND := s.boundHWND
	boundPID := s.boundPID
	hasInput := s.input != nil
	restarting := s.restartingInput
	actionCh := s.inputActionCh
	s.mu.Unlock()

	if !hasInput || restarting || capr == nil || boundHWND == 0 || actionCh == nil {
		return
	}

	var fgMatch, otherValid bool
	var otherWin spellTimerWindowInfo
	if checker, ok := capr.(spellTimerForegroundChecker); ok {
		fgMatch, otherValid, otherWin = checker.CheckForeground(boundHWND, boundPID)
	} else if info, ok := capr.ProbeWindow(); ok && info.Found && !info.Minimized && info.ClientRect.W > 0 && info.ClientRect.H > 0 {
		if info.Foreground {
			if info.HWND == boundHWND && (boundPID == 0 || info.PID == boundPID) {
				fgMatch = true
			} else if info.HWND != 0 {
				otherValid = true
				otherWin = info
			}
		}
	}

	var action *spellTimerInputAction
	s.mu.Lock()
	if s.restartingInput || s.input == nil || s.boundHWND != boundHWND {
		s.mu.Unlock()
		return
	}
	if fgMatch {
		s.fgMatchSec++
		s.pendingRebindHWND = 0
		s.pendingRebindPID = 0
		s.pendingRebindStreak = 0
		// 仅在本局从未收到 Tab 且未达到无信号自愈上限时检查阈值
		if s.tabCount == 0 && s.noSignalRestarts < s.deps.NoSignalMaxRestarts {
			shouldRestart := false
			if s.noSignalRestarts == 0 {
				shouldRestart = s.fgMatchSec >= s.deps.NoSignalFirstSec
			} else {
				shouldRestart = s.fgMatchSec-s.lastNoSignalFGSec >= s.deps.NoSignalRepeatSec
			}
			if shouldRestart {
				s.restartingInput = true
				action = &spellTimerInputAction{kind: "no-signal"}
			}
		}
	} else {
		s.fgOtherSec++
		needCancelEquip := s.hasEquipmentOverlayVisibleLocked() ||
			(s.tabDown && !s.equip.focusLostHold) ||
			s.equip.fetchInFlight ||
			s.equip.rowVerifyInFlight
		if needCancelEquip {
			// 确认失焦：递增代次、取消在途任务并失效本次按住（含丢 Tab-up），回前台需新按 Tab 才恢复。
			if s.tabDown {
				s.equip.focusLostHold = true
			}
			s.equip.gen++
			s.cancelEquipFetchLocked()
			s.equip.rowVerifyInFlight = false
			s.equip.rowVerifyToken++
			s.mu.Unlock()
			s.hideEquipmentOverlays()
			s.mu.Lock()
			if s.restartingInput || s.input == nil || s.boundHWND != boundHWND {
				s.mu.Unlock()
				return
			}
		}
		if otherValid && otherWin.HWND != 0 && (otherWin.HWND != s.boundHWND || otherWin.PID != s.boundPID) {
			if s.pendingRebindHWND == otherWin.HWND && s.pendingRebindPID == otherWin.PID {
				s.pendingRebindStreak++
			} else {
				s.pendingRebindHWND = otherWin.HWND
				s.pendingRebindPID = otherWin.PID
				s.pendingRebindStreak = 1
			}
			cooldownReady := s.lastWindowRebindAt.IsZero() || s.now().Sub(s.lastWindowRebindAt) >= s.deps.WindowRebindCooldown
			if s.pendingRebindStreak >= spellTimerWindowRebindConfirmTicks && cooldownReady {
				s.restartingInput = true
				s.pendingRebindStreak = 0
				s.pendingRebindHWND = 0
				s.pendingRebindPID = 0
				action = &spellTimerInputAction{kind: "rebind", target: otherWin}
			}
		} else {
			s.pendingRebindHWND = 0
			s.pendingRebindPID = 0
			s.pendingRebindStreak = 0
		}
	}
	s.mu.Unlock()

	if action != nil {
		select {
		case actionCh <- *action:
		default:
			s.mu.Lock()
			s.restartingInput = false
			s.mu.Unlock()
		}
	}
}
