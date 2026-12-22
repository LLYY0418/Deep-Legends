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
	spellTimerPlayerListRetryInterval = 3 * time.Second
	spellTimerWindowProbeInterval     = 1 * time.Second
	spellTimerClickAPITimeout         = 800 * time.Millisecond
	spellTimerRedrawInterval          = 1 * time.Second
	spellTimerClockSyncInterval       = 10 * time.Second
	spellTimerBootsPollInterval       = 15 * time.Second
	spellTimerRestartCooldown         = 5 * time.Second
	spellTimerMaxHelperRestarts       = 2
)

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
	NewCapturer            func() spellTimerCapturer
	NewOverlay             func() spellTimerOverlay
	NewRasterizer          func() spellTimerTextRasterizer
	StartInput             func(ctx context.Context, o spellInputOptions) (spellInputSource, error)
	QueryTaskState         func() spellInputTaskState
	InstallTask            func(ctx context.Context) error
	LoadChampionFace       func(championKey string, championID int64) ([]float32, bool)
	LoadSpellIcon          func(spellKey string) (*MayhemPixelView, bool)
	LoadSpellBaseCooldowns func(ctx context.Context) map[string]float64
	LookupChampionID       func(championKey string) int64
	FetchSpectatorCosmic   func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic
	LookupCachedCosmic     func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string)
	RecordDiagnostic       func(event map[string]any)
	RunLowPriority         func(fn func())

	// 可选定时参数覆盖（为 0 时使用工单默认常量，便于单元测试加速）
	PlayerListRetryInterval time.Duration
	WindowProbeInterval     time.Duration
	ClickAPITimeout         time.Duration
	RedrawInterval          time.Duration
	ClockSyncInterval       time.Duration
	BootsPollInterval       time.Duration
	RestartCooldown         time.Duration
	NotchConfirmDelays      []time.Duration
	InitialLocateDelays     []time.Duration
	HelperRestartBackoffs   []time.Duration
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
	if d.BootsPollInterval <= 0 {
		d.BootsPollInterval = spellTimerBootsPollInterval
	}
	if d.RestartCooldown <= 0 {
		d.RestartCooldown = spellTimerRestartCooldown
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
}

// spellTimerScreenToClient 将全局屏幕物理坐标转换为游戏客户区相对物理坐标（支持非零原点与副屏负坐标）。
func spellTimerScreenToClient(screenX, screenY int, clientRC MayhemWindowRect) (float64, float64) {
	return float64(screenX - clientRC.X), float64(screenY - clientRC.Y)
}

// spellTimerManager 管理敌方技能计时开关、对局阶段状态、活动会话与管理员确认单飞锁。
type spellTimerManager struct {
	deps spellTimerRuntimeDeps

	mu                 sync.Mutex
	enabled            bool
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

	installMu sync.Mutex
}

func newSpellTimerManager(deps spellTimerRuntimeDeps) *spellTimerManager {
	deps.fillDefaults()
	return &spellTimerManager{
		deps: deps,
	}
}

func (m *spellTimerManager) SetEnabledFlag(enabled bool) {
	m.mu.Lock()
	m.enabled = enabled
	if !enabled {
		m.stopSessionLocked("disabled")
	}
	m.mu.Unlock()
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
	m.mu.Lock()
	m.connected = connected
	m.isForeignClient = isForeign
	if !connected {
		m.phaseEpoch++
		m.phase = ""
		m.lastMeta = nil
		m.cooldownUntil = time.Time{}
		m.cooldownGameID = 0
		m.stopSessionLocked("disconnected")
	}
	m.mu.Unlock()
}

func (m *spellTimerManager) MarkNeedsConfirm() {
	m.mu.Lock()
	m.helperNeedsConfirm = true
	m.mu.Unlock()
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
	m.handlePhaseLocked(epoch, phase, meta)
	m.mu.Unlock()
}

// HandlePhaseWithEpoch 按单调代次更新对局阶段；若异步查询期间代次已变化则直接丢弃。
func (m *spellTimerManager) HandlePhaseWithEpoch(epoch uint64, phase string, meta *spellTimerSessionMeta) {
	m.mu.Lock()
	if epoch != m.phaseEpoch {
		m.mu.Unlock()
		return
	}
	m.handlePhaseLocked(epoch, phase, meta)
	m.mu.Unlock()
}

func (m *spellTimerManager) handlePhaseLocked(_ uint64, phase string, meta *spellTimerSessionMeta) {
	m.phase = strings.TrimSpace(phase)
	if !isSpellTimerActivePhase(m.phase) {
		m.lastMeta = nil
		m.cooldownUntil = time.Time{}
		m.cooldownGameID = 0
		m.stopSessionLocked("phase-left:" + m.phase)
		return
	}
	if meta != nil {
		copied := *meta
		m.lastMeta = &copied
	}
	if !m.enabled || !m.deps.Supported() {
		return
	}
	if m.lastMeta == nil {
		return
	}
	if !spellTimerQueueAllowed(m.lastMeta.QueueID, m.lastMeta.MapID, m.lastMeta.GameMode) {
		m.stopSessionLocked("queue-not-allowed")
		return
	}
	// 同一 gameId 已有运行中的会话时不重复重启
	if m.active != nil && m.active.meta.GameID == m.lastMeta.GameID && m.lastMeta.GameID != 0 {
		return
	}
	if m.active != nil && m.lastMeta.GameID == 0 {
		return
	}
	// 若同局刚因异常退出处于冷却期，跳过快速重开
	if m.cooldownGameID == m.lastMeta.GameID && !m.cooldownUntil.IsZero() && m.deps.Now().Before(m.cooldownUntil) {
		return
	}
	m.startSessionLocked(*m.lastMeta)
}

// TryStartIfInGame 在 InProgress 期间中途打开开关或补确认后尝试立即建立会话（前提：允许队列且无需弹窗）。
func (m *spellTimerManager) TryStartIfInGame() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.enabled || !m.deps.Supported() || !isSpellTimerActivePhase(m.phase) || m.lastMeta == nil {
		return
	}
	if !spellTimerQueueAllowed(m.lastMeta.QueueID, m.lastMeta.MapID, m.lastMeta.GameMode) {
		return
	}
	if m.active != nil {
		return
	}
	if m.cooldownGameID == m.lastMeta.GameID && !m.cooldownUntil.IsZero() && m.deps.Now().Before(m.cooldownUntil) {
		return
	}
	m.startSessionLocked(*m.lastMeta)
}

// onSessionFinished 由会话 cleanup 调用（不得持 s.mu），仅当 m.active == s 时置空并按需设置冷却。
func (m *spellTimerManager) onSessionFinished(s *spellTimerSession, failureExit bool) {
	m.mu.Lock()
	if m.active == s {
		m.active = nil
		if failureExit {
			m.cooldownGameID = s.meta.GameID
			m.cooldownUntil = m.deps.Now().Add(m.deps.RestartCooldown)
		}
	}
	m.mu.Unlock()
}

func (m *spellTimerManager) Stop(reason string) {
	m.mu.Lock()
	s := m.detachSessionLocked()
	m.mu.Unlock()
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

func (m *spellTimerManager) startSessionLocked(meta spellTimerSessionMeta) {
	if old := m.active; old != nil {
		go func(prev *spellTimerSession) {
			defer recoverPanic("spell_timer.session_replace_stop")
			prev.stop("replaced")
		}(old)
	}
	m.nextSessionSeq++
	ctx, cancel := context.WithCancel(context.Background())
	s := &spellTimerSession{
		seq:             m.nextSessionSeq,
		manager:         m,
		deps:            m.deps,
		meta:            meta,
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
		clickWorkerDone: make(chan struct{}),
		clickNotify:     make(chan struct{}, 1),
		startedAt:       m.deps.Now(),
		spellIcons:      make(map[string]*MayhemPixelView),
		missingIcons:    make(map[string]bool),
	}
	m.active = s
	go func() {
		defer recoverPanic("spell_timer.session_run")
		s.run()
	}()
}

// spellTimerSession 代表单场召唤师峡谷/训练模式对局的完整计时会话。
// 锁顺序规范：overlayMu 永远先于 mu；manager.mu 永远不与 mu 嵌套持有。
type spellTimerSession struct {
	seq             uint64
	manager         *spellTimerManager
	deps            spellTimerRuntimeDeps
	meta            spellTimerSessionMeta
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	clickWorkerDone chan struct{}
	clickNotify     chan struct{}
	stopOnce        sync.Once
	startedAt       time.Time

	overlayMu sync.Mutex
	mu        sync.Mutex

	stopReason      string
	failureExit     bool
	capturer        spellTimerCapturer
	overlay         spellTimerOverlay
	rasterizer      spellTimerTextRasterizer
	input           spellInputSource
	tracker         *spellTimerTracker
	selfTeam        string
	enemies         []spellTimerLivePlayer
	enemyTemplates  []spellTimerEnemy
	spellIcons      map[string]*MayhemPixelView
	missingIcons    map[string]bool
	layout          spellTimerLayout
	calibrated      bool
	locating        bool
	lastClientRect  MayhemWindowRect
	tabDown         bool
	tabSeq          uint64
	overlayVisible  bool
	pendingClicks   []spellInputEvent
	clickQueue      []spellInputEvent
	baseGameTime    float64
	baseQPC         int64
	qpcFreq         int64
	hasBaseTime     bool
	helperRestarts  int
	locateAttempts  int
	locateSuccesses int
	clickTotal      int
	clickRecorded   int
	clickCanceled   int
}

// hideOverlay 统一持 overlayMu -> mu 隐藏浮层并同步更新 overlayVisible，防止 Tab 松开后迟到 Show 残留。
func (s *spellTimerSession) hideOverlay() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.overlayVisible = false
	ov := s.overlay
	s.mu.Unlock()
	if ov != nil {
		ov.Hide()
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
	selfTeam, enemies, ok := s.waitForEnemyRoster()
	if !ok {
		completed = true
		return
	}
	s.mu.Lock()
	s.selfTeam = selfTeam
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

	// 5. 启动后台定时维护协程（每秒重画可见浮层、10 秒校对局时间、15 秒查鞋子）
	go func() {
		defer recoverPanic("spell_timer.maintenance")
		s.runPeriodicMaintenance()
	}()

	// 6. 主事件循环：消费按键事件
	for {
		s.mu.Lock()
		inp := s.input
		s.mu.Unlock()
		if inp == nil {
			completed = true
			return
		}
		select {
		case <-s.ctx.Done():
			completed = true
			return
		case ev, open := <-inp.Events():
			if !open || ev.Kind == "closed" {
				if s.ctx.Err() != nil {
					completed = true
					return
				}
				if !s.handleHelperDisconnected() {
					completed = true
					return
				}
				continue
			}
			s.handleInputEvent(ev)
		}
	}
}

func (s *spellTimerSession) cleanup() {
	// 确保 ctx 取消，等待点击处理协程退出后再释放所有资源
	s.cancel()
	<-s.clickWorkerDone

	// 统一在 overlayMu 保护下隐藏并释放浮层，再释放输入源、截图器与光栅器
	s.overlayMu.Lock()
	s.mu.Lock()
	inp := s.input
	s.input = nil
	ov := s.overlay
	s.overlay = nil
	s.overlayVisible = false
	capr := s.capturer
	s.capturer = nil
	rast := s.rasterizer
	s.rasterizer = nil
	reason := s.stopReason
	if reason == "" {
		reason = "ended"
	}
	failureExit := s.failureExit
	summary := map[string]any{
		"event":            "spell_timer_summary",
		"queue_id":         s.meta.QueueID,
		"map_id":           s.meta.MapID,
		"elevated":         s.meta.Elevated,
		"duration_ms":      s.deps.Now().Sub(s.startedAt).Milliseconds(),
		"locate_attempts":  s.locateAttempts,
		"locate_successes": s.locateSuccesses,
		"clicks":           s.clickTotal,
		"recorded":         s.clickRecorded,
		"canceled":         s.clickCanceled,
		"helper_restarts":  s.helperRestarts,
		"reason":           reason,
	}
	s.mu.Unlock()
	if ov != nil {
		ov.Hide()
		ov.Close()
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

	// 不持 s.mu，通知 manager 仅当 m.active == s 时释放占位并按需进入重开冷却
	if s.manager != nil {
		s.manager.onSessionFinished(s, failureExit)
	}

	s.deps.RecordDiagnostic(summary)
}

func (s *spellTimerSession) waitForEnemyRoster() (string, []spellTimerLivePlayer, bool) {
	for {
		reqCtx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
		players, err := s.deps.LiveClient.FetchPlayerList(reqCtx)
		cancel()
		if err == nil && len(players) > 0 {
			selfTeam, enemies := selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, "")
			if len(enemies) == 0 {
				nameCtx, nameCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				activeName, _ := s.deps.LiveClient.FetchActivePlayerName(nameCtx)
				nameCancel()
				selfTeam, enemies = selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, activeName)
			}
			if selfTeam != "" && len(enemies) > 0 {
				return selfTeam, enemies, true
			}
		}

		timer := time.NewTimer(s.deps.PlayerListRetryInterval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return "", nil, false
		case <-timer.C:
		}
	}
}

// waitForValidGameWindow 按 WindowProbeInterval 轮询直到拿到有效游戏窗口句柄（HWND != 0），会话结束即停。
func (s *spellTimerSession) waitForValidGameWindow() (spellTimerWindowInfo, bool) {
	for {
		s.mu.Lock()
		capr := s.capturer
		s.mu.Unlock()
		if capr == nil {
			return spellTimerWindowInfo{}, false
		}
		if info, ok := capr.ProbeWindow(); ok && info.Found && info.HWND != 0 {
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

	for i, p := range enemies {
		tracked[i] = toSpellTimerTrackedEnemy(i, p)
		champID := s.resolveEnemyChampionID(p.ChampionKey)
		if s.deps.LoadChampionFace != nil {
			if face, ok := s.deps.LoadChampionFace(p.ChampionKey, champID); ok {
				templates[i].face = face
			}
		}
		templates[i].icons[0] = getSpellIcon(p.RawSpells[0])
		templates[i].icons[1] = getSpellIcon(p.RawSpells[1])
	}

	tracker := newSpellTimerTracker(tracked)
	if s.deps.LoadSpellBaseCooldowns != nil {
		if base := s.deps.LoadSpellBaseCooldowns(s.ctx); len(base) > 0 {
			tracker.SetBaseCooldowns(base)
		}
	}

	s.mu.Lock()
	s.enemies = enemies
	s.enemyTemplates = templates
	s.tracker = tracker
	s.spellIcons = iconCache
	s.missingIcons = missingReported
	s.mu.Unlock()
}

func (s *spellTimerSession) resolveEnemyChampionID(championKey string) int64 {
	key := strings.ToLower(strings.TrimSpace(championKey))
	if key == "" {
		return 0
	}
	if id := s.meta.EnemyChampionIDs[key]; id > 0 {
		return id
	}
	if s.deps.LookupChampionID != nil {
		if id := s.deps.LookupChampionID(championKey); id > 0 {
			return id
		}
	}
	return 0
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

func (s *spellTimerSession) resolveInitialCosmic(enemies []spellTimerLivePlayer) {
	// 外服：后台请求一次 spectator-v5，失败静默不重试
	if !s.meta.Elevated && s.deps.FetchSpectatorCosmic != nil && s.meta.Region != "" && s.meta.SelfPUUID != "" {
		go func() {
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
			for i, p := range enemies {
				champID := s.resolveEnemyChampionID(p.ChampionKey)
				if champID <= 0 {
					continue
				}
				if c, ok := byChamp[champID]; ok && c != spellTimerCosmicUnknown {
					tracker.SetCosmic(i, c, "spectator")
				}
			}
		}()
		return
	}

	// 国服：只读内存里已有的近期战绩缓存，绝不发新请求
	if s.meta.Elevated && s.deps.LookupCachedCosmic != nil {
		s.mu.Lock()
		tracker := s.tracker
		s.mu.Unlock()
		if tracker == nil {
			return
		}
		for i, p := range enemies {
			champID := s.resolveEnemyChampionID(p.ChampionKey)
			refs := s.resolveEnemyPlayerRefs(p.ChampionKey, champID)
			if champID <= 0 || len(refs) == 0 {
				continue
			}
			if c, src := s.deps.LookupCachedCosmic(refs, champID, int64(p.PrimaryRuneTree), int64(p.SecondaryTree)); c == spellTimerCosmicYes {
				tracker.SetCosmic(i, c, src)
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
	s.mu.Unlock()
	return true
}

func (s *spellTimerSession) handleHelperDisconnected() bool {
	s.mu.Lock()
	s.tabDown = false
	s.tabSeq++
	s.pendingClicks = nil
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

func (s *spellTimerSession) handleInputEvent(ev spellInputEvent) {
	switch ev.Kind {
	case "tab":
		if ev.Down {
			s.onTabDown()
		} else {
			s.onTabUp()
		}
	case "click":
		s.onClick(ev)
	}
}

func (s *spellTimerSession) onTabDown() {
	s.mu.Lock()
	s.tabDown = true
	s.tabSeq++
	seq := s.tabSeq
	s.pendingClicks = nil
	calibrated := s.calibrated
	tracker := s.tracker
	capr := s.capturer
	lastRC := s.lastClientRect
	s.mu.Unlock()

	if tracker == nil {
		return
	}

	// 检查窗口尺寸/位置是否变化：仅位置变化时更新原点；尺寸变化时要求重新校准
	if calibrated && capr != nil {
		if info, ok := capr.ProbeWindow(); ok && info.Found && info.ClientRect.W > 0 && info.ClientRect.H > 0 {
			if lastRC.W > 0 && (info.ClientRect.W != lastRC.W || info.ClientRect.H != lastRC.H) {
				s.mu.Lock()
				s.calibrated = false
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

	// 已校准后再次开 Tab：没有任何记录时什么都不做、不截图
	if !tracker.HasAny() {
		return
	}

	// 有记录：立刻按已校准位置显示浮层，并启动 30/80/160ms 三次缺口小图确认
	s.renderAndShowOverlay()
	go func(confirmSeq uint64) {
		defer recoverPanic("spell_timer.notch_confirm")
		s.runNotchConfirmation(confirmSeq)
	}(seq)
}

func (s *spellTimerSession) onTabUp() {
	s.mu.Lock()
	s.tabDown = false
	s.tabSeq++
	s.pendingClicks = nil
	s.mu.Unlock()

	s.hideOverlay()
}

// spellTimerPanelCaptureRect 计算首次开 Tab 截面板的客户区矩形（覆盖面板中线、左右两队头像与技能图标）。
func spellTimerPanelCaptureRect(clientW, clientH int) image.Rectangle {
	if clientW <= 0 || clientH <= 0 {
		return image.Rectangle{}
	}
	s := float64(clientH) / spellTimerRefH
	cx := float64(clientW) / 2
	line := spellTimerLineY * s
	x0 := int(math.Floor(cx - 780*s))
	x1 := int(math.Ceil(cx + 780*s))
	y0 := int(math.Floor(line - 40*s))
	y1 := int(math.Ceil(line + 560*s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// spellTimerNotchConfirmRect 计算缺口小图确认区域（约 80u x 29u）。
func spellTimerNotchConfirmRect(p spellTimerPanel, clientW, clientH int) image.Rectangle {
	x0 := int(math.Floor(p.cx - 42*p.s))
	x1 := int(math.Ceil(p.cx + 42*p.s))
	y0 := int(math.Floor(p.line - 6*p.s))
	y1 := int(math.Ceil(p.line + 25*p.s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// spellTimerRowFaceCaptureRect 计算点击时单行头像核对的小图区域。
func spellTimerRowFaceCaptureRect(p spellTimerPanel, left bool, row, clientW, clientH int) image.Rectangle {
	x := spellTimerFaceRightX
	if left {
		x = spellTimerFaceLeftX
	}
	fx := p.cx + x*p.s
	fy := p.line + (spellTimerFaceY+spellTimerRowPitch*float64(row))*p.s
	half := (spellTimerFaceSize/2 + 6) * p.s
	return image.Rect(
		int(math.Floor(fx-half)),
		int(math.Floor(fy-half)),
		int(math.Ceil(fx+half)),
		int(math.Ceil(fy+half)),
	).Intersect(image.Rect(0, 0, clientW, clientH))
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
				lastReason = "locate-failed"
				lastCapMs  int64
				aborted    bool
				succeeded  bool
				prevDelay  time.Duration
			)

			for _, targetDelay := range s.deps.InitialLocateDelays {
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
				if aborted {
					break
				}

				s.mu.Lock()
				stillSame := s.tabDown && s.tabSeq == seq && !s.calibrated
				s.mu.Unlock()
				if !stillSame {
					aborted = true
					break
				}

				winInfo, ok := capr.ProbeWindow()
				if !ok || !winInfo.Found || winInfo.ClientRect.W <= 0 || winInfo.ClientRect.H <= 0 {
					lastReason = "window-unavailable"
					continue
				}
				capRect := spellTimerPanelCaptureRect(winInfo.ClientRect.W, winInfo.ClientRect.H)
				t0 := s.deps.Now()
				view, clientRC, capOK := capr.CaptureClientRect(capRect)
				lastCapMs = s.deps.Now().Sub(t0).Milliseconds()
				if !capOK || view.Empty() {
					lastReason = "capture-failed"
					continue
				}

				// 截图后再次确认仍处于同一次按住
				s.mu.Lock()
				stillSame = s.tabDown && s.tabSeq == seq && !s.calibrated
				s.mu.Unlock()
				if !stillSame {
					aborted = true
					break
				}

				layout, stats, found := locateSpellTimerPanelWithStats(view, clientRC.W, clientRC.H, nil, templates)
				if !found {
					lastReason = "locate-failed"
					continue
				}

				side := "right"
				if layout.left {
					side = "left"
				}

				// 原子切换 calibrated=true 并将暂存点击按原序压入 clickQueue 头部，保证严格先于后续到达的点击
				s.mu.Lock()
				s.layout = layout
				s.calibrated = true
				s.lastClientRect = clientRC
				s.locateSuccesses++
				if len(s.pendingClicks) > 0 {
					s.clickQueue = append(s.clickQueue, s.pendingClicks...)
					s.pendingClicks = nil
					s.signalClickWorkerLocked()
				}
				sameTab := s.tabDown && s.tabSeq == seq
				hasAny := s.tracker != nil && s.tracker.HasAny()
				s.mu.Unlock()

				s.deps.RecordDiagnostic(map[string]any{
					"event":       "spell_timer_locate",
					"ok":          true,
					"notch_score": math.Round(stats.NotchScore*1000) / 1000,
					"scale":       math.Round(layout.panel.s*1000) / 1000,
					"icons":       stats.Icons,
					"residual":    math.Round(stats.Residual*1000) / 1000,
					"side":        side,
					"face_min":    math.Round(stats.FaceMin*1000) / 1000,
					"capture_ms":  lastCapMs,
				})

				if sameTab && hasAny {
					s.renderAndShowOverlay()
				}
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
					"event":      "spell_timer_locate",
					"ok":         false,
					"reason":     lastReason,
					"capture_ms": lastCapMs,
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
			panel := s.layout.panel
			lastRC := s.lastClientRect
			capr := s.capturer
			s.mu.Unlock()

			if capr == nil {
				return
			}
			rect := spellTimerNotchConfirmRect(panel, lastRC.W, lastRC.H)
			view, clientRC, ok := capr.CaptureClientRect(rect)
			if !ok || view.Empty() || clientRC.W != lastRC.W || clientRC.H != lastRC.H {
				continue
			}
			score, _ := findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(panel.s), panel.cx, panel.line, panel.s, 4)
			if score >= spellTimerNotchMin {
				// 一次通过即停
				return
			}
		}

		// 三次都不过：立刻隐藏浮层并标记需要重新校准
		s.mu.Lock()
		sameSeq := s.tabSeq == seq
		if sameSeq {
			s.calibrated = false
		}
		s.mu.Unlock()
		if sameSeq {
			s.hideOverlay()
		}
	})
}

func (s *spellTimerSession) signalClickWorkerLocked() {
	select {
	case s.clickNotify <- struct{}{}:
	default:
	}
}

func (s *spellTimerSession) onClick(ev spellInputEvent) {
	s.mu.Lock()
	if !s.calibrated {
		if s.locating && s.tabDown {
			// 首次开 Tab 定位尝试期间的点击：暂存并在定位成功后按序优先补判
			s.pendingClicks = append(s.pendingClicks, ev)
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
	row, slot, hit := hitSpellTimerIcon(layout.panel, layout.left, clientX, clientY)
	if !hit {
		return
	}

	s.mu.Lock()
	s.clickTotal++
	s.mu.Unlock()

	s.processHitClick(ev, layout, clientRC, row, slot)
}

func (s *spellTimerSession) processHitClick(ev spellInputEvent, layout spellTimerLayout, clientRC MayhemWindowRect, row, slot int) {
	apiStart := s.deps.Now()

	// 并行请求 gamestats、playerlist 并截这一行头像小图核对是否换行。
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
		matchedEnemy  = -1
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_stats")
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			sent, _ := s.deps.QPC()
			st, err := s.deps.LiveClient.FetchGameStats(ctx)
			recv, _ := s.deps.QPC()
			cancel()
			if err == nil {
				stats, statsSentQPC, statsRecvQPC, statsErr = st, sent, recv, nil
				return
			}
			statsErr = err
			if s.ctx.Err() != nil {
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_players")
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
			pl, err := s.deps.LiveClient.FetchPlayerList(ctx)
			cancel()
			if err == nil {
				players, playersErr = pl, nil
				return
			}
			playersErr = err
			if s.ctx.Err() != nil {
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer recoverPanic("spell_timer.click_face")
		s.mu.Lock()
		capr := s.capturer
		templates := s.enemyTemplates
		s.mu.Unlock()
		if capr == nil || len(templates) == 0 {
			return
		}
		t0 := s.deps.Now()
		rect := spellTimerRowFaceCaptureRect(layout.panel, layout.left, row, clientRC.W, clientRC.H)
		view, _, ok := capr.CaptureClientRect(rect)
		faceCaptureMs = s.deps.Now().Sub(t0).Milliseconds()
		if !ok || view.Empty() {
			return
		}
		cands := make([][]float32, len(templates))
		for i := range templates {
			cands[i] = templates[i].face
		}
		scores := spellTimerFaceScores(view, layout.panel, layout.left, row, cands)
		best, second := -1, -1
		for i := range scores {
			if best < 0 || scores[i] > scores[best] {
				best, second = i, best
			} else if second < 0 || scores[i] > scores[second] {
				second = i
			}
		}
		if best >= 0 && scores[best] >= spellTimerFaceMin && (second < 0 || scores[best]-scores[second] >= spellTimerFaceLead) {
			matchedEnemy = best
		}
	}()

	wg.Wait()
	apiMs := s.deps.Now().Sub(apiStart).Milliseconds()

	// 会话已结束或已换局：直接丢弃迟到响应
	if s.ctx.Err() != nil {
		return
	}
	if statsErr != nil || playersErr != nil {
		s.deps.RecordDiagnostic(map[string]any{
			"event":      "spell_timer_click",
			"row":        row,
			"slot":       slot,
			"api_ms":     apiMs,
			"capture_ms": faceCaptureMs,
			"result":     "api-failed",
		})
		return
	}

	s.mu.Lock()
	freq := float64(s.qpcFreq)
	if freq <= 0 {
		freq = 1_000_000
	}
	sentSec := float64(statsSentQPC) / freq
	recvSec := float64(statsRecvQPC) / freq
	clickSec := float64(ev.ClickQPC) / freq
	tabSec := float64(ev.TabQPC) / freq
	tClick := spellTimerClickGameTime(stats.GameTime, sentSec, recvSec, clickSec)
	tTab := spellTimerClickGameTime(stats.GameTime, sentSec, recvSec, tabSec)
	if tClick < 0 {
		tClick = 0
	}
	if tTab < 0 {
		tTab = 0
	}
	s.baseGameTime = stats.GameTime
	s.baseQPC = (statsSentQPC + statsRecvQPC) / 2
	s.hasBaseTime = true

	// 决定这一行对应的敌人下标：若头像明确识别为另一个敌人则更新行映射，否则沿用原行映射
	enemyID := s.layout.rows[row]
	if matchedEnemy >= 0 && matchedEnemy < len(s.enemies) {
		if matchedEnemy != enemyID {
			for r := range s.layout.rows {
				if s.layout.rows[r] == matchedEnemy {
					s.layout.rows[r] = enemyID
				}
			}
			s.layout.rows[row] = matchedEnemy
		}
		enemyID = matchedEnemy
	}
	tracker := s.tracker
	s.mu.Unlock()

	if tracker == nil || enemyID < 0 {
		return
	}

	// 用最新的 playerlist 刷新敌方装备/等级/技能
	s.syncEnemiesFromPlayerList(tClick, players)

	s.mu.Lock()
	var rawSpell string
	if enemyID >= 0 && enemyID < len(s.enemies) && slot >= 0 && slot < 2 {
		rawSpell = s.enemies[enemyID].RawSpells[slot]
	}
	s.mu.Unlock()

	var outcome spellTimerClickOutcome
	if ev.Button == "right" {
		outcome = tracker.Cancel(enemyID, rawSpell)
	} else {
		outcome = tracker.Record(enemyID, rawSpell, tTab, tClick)
	}

	spellKey, _ := canonicalSpellTimerKey(rawSpell)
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

	s.deps.RecordDiagnostic(map[string]any{
		"event":           "spell_timer_click",
		"row":             row,
		"slot":            slot,
		"spell":           spellKey,
		"tab_to_click_ms": tabToClickMs,
		"api_ms":          apiMs,
		"capture_ms":      faceCaptureMs,
		"result":          string(outcome),
	})

	if outcome == spellTimerOutcomeRecorded || outcome == spellTimerOutcomeRestarted {
		for _, view := range tracker.Snapshot(tClick) {
			if view.EnemyID != enemyID {
				continue
			}
			for _, sp := range view.Spells {
				if sp.Key == spellKey {
					s.deps.RecordDiagnostic(map[string]any{
						"event":         "spell_timer_ready",
						"spell":         sp.Key,
						"earliest":      math.Round(sp.Earliest*10) / 10,
						"latest":        math.Round(sp.Latest*10) / 10,
						"haste":         sp.Haste,
						"cosmic_source": sp.CosmicSource,
					})
					break
				}
			}
		}
	}

	if tabStillDown {
		if tracker.HasAny() {
			s.renderAndShowOverlay()
		} else {
			s.hideOverlay()
		}
	}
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

	byChamp := make(map[string]spellTimerLivePlayer, len(latestEnemies))
	for _, p := range latestEnemies {
		byChamp[strings.ToLower(p.ChampionKey)] = p
	}
	for i := range s.enemies {
		if updated, ok := byChamp[strings.ToLower(s.enemies[i].ChampionKey)]; ok {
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
	layout := s.layout
	clientRC := s.lastClientRect
	icons := s.spellIcons
	rasterizer := s.rasterizer
	ov := s.overlay
	tracker := s.tracker
	s.mu.Unlock()

	views := tracker.Snapshot(now)
	if len(views) == 0 {
		s.hideOverlay()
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
		s.hideOverlay()
		return
	}

	frame := renderSpellTimerOverlay(layout.panel, layout.left, clientRC.W, clientRC.H, cards, icons, rasterizer)
	if frame == nil {
		return
	}

	s.overlayMu.Lock()
	s.mu.Lock()
	stillValid := s.tabDown && s.calibrated && s.overlay == ov
	if stillValid {
		s.overlayVisible = true
		clientRC = s.lastClientRect
	}
	s.mu.Unlock()
	if stillValid {
		ov.Show(image.Pt(clientRC.X, clientRC.Y), frame)
	}
	s.overlayMu.Unlock()
}

func (s *spellTimerSession) runPeriodicMaintenance() {
	redrawTicker := time.NewTicker(s.deps.RedrawInterval)
	clockTicker := time.NewTicker(s.deps.ClockSyncInterval)
	bootsTicker := time.NewTicker(s.deps.BootsPollInterval)
	defer redrawTicker.Stop()
	defer clockTicker.Stop()
	defer bootsTicker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-redrawTicker.C:
			s.mu.Lock()
			visible := s.overlayVisible && s.tabDown
			hasAny := s.tracker != nil && s.tracker.HasAny()
			s.mu.Unlock()
			if visible && hasAny {
				s.renderAndShowOverlay()
			}
		case <-clockTicker.C:
			s.mu.Lock()
			visible := s.overlayVisible && s.tabDown
			hasAny := s.tracker != nil && s.tracker.HasAny()
			s.mu.Unlock()
			if visible && hasAny {
				ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				sent, _ := s.deps.QPC()
				st, err := s.deps.LiveClient.FetchGameStats(ctx)
				recv, _ := s.deps.QPC()
				cancel()
				if err == nil && s.ctx.Err() == nil {
					s.mu.Lock()
					s.baseGameTime = st.GameTime
					s.baseQPC = (sent + recv) / 2
					s.hasBaseTime = true
					s.mu.Unlock()
				}
			}
		case <-bootsTicker.C:
			s.mu.Lock()
			hasAny := s.tracker != nil && s.tracker.HasAny()
			now := s.currentGameTimeLocked()
			s.mu.Unlock()
			if hasAny {
				ctx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				players, err := s.deps.LiveClient.FetchPlayerList(ctx)
				cancel()
				if err == nil && s.ctx.Err() == nil {
					s.syncEnemiesFromPlayerList(now, players)
				}
			}
		}
	}
}
