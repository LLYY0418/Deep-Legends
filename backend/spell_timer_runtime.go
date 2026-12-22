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
	spellTimerClickAPITimeout         = 800 * time.Millisecond
	spellTimerRedrawInterval          = 1 * time.Second
	spellTimerClockSyncInterval       = 10 * time.Second
	spellTimerBootsPollInterval       = 15 * time.Second
	spellTimerMaxHelperRestarts       = 2
)

var spellTimerNotchConfirmDelays = [3]time.Duration{
	30 * time.Millisecond,
	80 * time.Millisecond,
	160 * time.Millisecond,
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
	FetchSpectatorCosmic   func(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic
	LookupCachedCosmic     func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string)
	RecordDiagnostic       func(event map[string]any)
	RunLowPriority         func(fn func())

	// 可选定时参数覆盖（为 0 时使用工单默认常量，便于单元测试加速）
	PlayerListRetryInterval time.Duration
	ClickAPITimeout         time.Duration
	RedrawInterval          time.Duration
	ClockSyncInterval       time.Duration
	BootsPollInterval       time.Duration
	NotchConfirmDelays      []time.Duration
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
	if len(d.NotchConfirmDelays) == 0 {
		d.NotchConfirmDelays = spellTimerNotchConfirmDelays[:]
	}
}

// spellTimerManager 管理敌方技能计时开关、对局阶段状态、活动会话与管理员确认单飞锁。
type spellTimerManager struct {
	deps spellTimerRuntimeDeps

	mu                 sync.Mutex
	enabled            bool
	phase              string
	connected          bool
	isForeignClient    bool
	helperNeedsConfirm bool
	installBusy        bool
	active             *spellTimerSession
	lastMeta           *spellTimerSessionMeta
	nextSessionSeq     uint64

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

func (m *spellTimerManager) SetClientContext(connected, isForeign bool) {
	m.mu.Lock()
	m.connected = connected
	m.isForeignClient = isForeign
	if !connected {
		m.phase = ""
		m.lastMeta = nil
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

// HandlePhase 更新对局阶段；只有「开关开启 + InProgress/Reconnect + 队列允许」才建立会话。
// 同一 gameId 只有一个会话，重复 InProgress 不重启；阶段离开立即停止会话。
func (m *spellTimerManager) HandlePhase(phase string, meta *spellTimerSessionMeta) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.phase = strings.TrimSpace(phase)
	if !isSpellTimerActivePhase(m.phase) {
		m.lastMeta = nil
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
	// 同一 gameId 不重复重启
	if m.active != nil && m.active.meta.GameID == m.lastMeta.GameID && m.lastMeta.GameID != 0 {
		return
	}
	if m.active != nil && m.lastMeta.GameID == 0 {
		return
	}
	m.startSessionLocked(*m.lastMeta)
}

// TryStartIfInGame 在 InProgress 期间中途打开开关时尝试立即建立会话（前提：允许队列且无需弹窗）。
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
	m.startSessionLocked(*m.lastMeta)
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
		go s.stop(reason)
	}
}

func (m *spellTimerManager) detachSessionLocked() *spellTimerSession {
	s := m.active
	m.active = nil
	return s
}

func (m *spellTimerManager) startSessionLocked(meta spellTimerSessionMeta) {
	if old := m.active; old != nil {
		go old.stop("replaced")
	}
	m.nextSessionSeq++
	ctx, cancel := context.WithCancel(context.Background())
	s := &spellTimerSession{
		seq:        m.nextSessionSeq,
		manager:    m,
		deps:       m.deps,
		meta:       meta,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		startedAt:  m.deps.Now(),
		spellIcons: make(map[string]*MayhemPixelView),
	}
	m.active = s
	go s.run()
}

// spellTimerSession 代表单场召唤师峡谷/训练模式对局的完整计时会话。
type spellTimerSession struct {
	seq       uint64
	manager   *spellTimerManager
	deps      spellTimerRuntimeDeps
	meta      spellTimerSessionMeta
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	stopOnce  sync.Once
	startedAt time.Time

	mu              sync.Mutex
	overlayMu       sync.Mutex
	stopReason      string
	capturer        spellTimerCapturer
	overlay         spellTimerOverlay
	rasterizer      spellTimerTextRasterizer
	input           spellInputSource
	tracker         *spellTimerTracker
	enemies         []spellTimerLivePlayer
	enemyTemplates  []spellTimerEnemy
	spellIcons      map[string]*MayhemPixelView
	layout          spellTimerLayout
	calibrated      bool
	locating        bool
	lastClientRect  MayhemWindowRect
	tabDown         bool
	tabSeq          uint64
	overlayVisible  bool
	pendingClicks   []spellInputEvent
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

func (s *spellTimerSession) hideOverlayLockedOrSafe(ov spellTimerOverlay) {
	if ov == nil {
		return
	}
	s.overlayMu.Lock()
	ov.Hide()
	s.overlayMu.Unlock()
}

func (s *spellTimerSession) stop(reason string) {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopReason = reason
		inp := s.input
		ov := s.overlay
		s.overlayVisible = false
		s.tabDown = false
		s.tabSeq++
		s.mu.Unlock()

		s.hideOverlayLockedOrSafe(ov)
		s.cancel()
		if inp != nil {
			_ = inp.Close()
		}
		<-s.done
	})
}

func (s *spellTimerSession) run() {
	defer close(s.done)
	defer s.cleanup()

	if s.deps.LiveClient == nil {
		return
	}

	// 1. 轮询 /liveclientdata/playerlist 直到成功（加载画面期间静默重试，不刷错误日志）
	enemies, ok := s.waitForEnemyRoster()
	if !ok {
		return
	}
	s.prepareEnemyAssets(enemies)

	// 2. 启动星界洞悉来源查询（外服一次 spectator-v5；国服只读内存缓存）
	s.resolveInitialCosmic(enemies)

	// 3. 建立截图器与浮层对象（注意：浮层窗口直到第一次有记录时才实际创建）
	s.mu.Lock()
	s.capturer = s.deps.NewCapturer()
	s.overlay = s.deps.NewOverlay()
	s.rasterizer = s.deps.NewRasterizer()
	_, s.qpcFreq = s.deps.QPC()
	if s.qpcFreq <= 0 {
		s.qpcFreq = 1_000_000
	}
	s.mu.Unlock()

	// 4. 启动按键源（含最多 2 次意外断开重启）
	if !s.startInputSource() {
		return
	}

	// 5. 启动后台定时维护协程（每秒重画可见浮层、10 秒校对局时间、15 秒查鞋子）
	go s.runPeriodicMaintenance()

	// 6. 主事件循环：消费按键事件
	for {
		s.mu.Lock()
		inp := s.input
		s.mu.Unlock()
		if inp == nil {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case ev, open := <-inp.Events():
			if !open || ev.Kind == "closed" {
				if s.ctx.Err() != nil {
					return
				}
				if !s.handleHelperDisconnected() {
					return
				}
				continue
			}
			s.handleInputEvent(ev)
		}
	}
}

func (s *spellTimerSession) cleanup() {
	s.mu.Lock()
	inp := s.input
	s.input = nil
	ov := s.overlay
	s.overlay = nil
	capr := s.capturer
	s.capturer = nil
	rast := s.rasterizer
	s.rasterizer = nil
	reason := s.stopReason
	if reason == "" {
		reason = "ended"
	}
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

	if inp != nil {
		_ = inp.Close()
	}
	if ov != nil {
		ov.Hide()
		ov.Close()
	}
	if capr != nil {
		capr.Close()
	}
	if closer, ok := rast.(interface{ Close() }); ok && rast != nil {
		closer.Close()
	}

	s.deps.RecordDiagnostic(summary)
}

func (s *spellTimerSession) waitForEnemyRoster() ([]spellTimerLivePlayer, bool) {
	for {
		reqCtx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
		players, err := s.deps.LiveClient.FetchPlayerList(reqCtx)
		cancel()
		if err == nil && len(players) > 0 {
			_, enemies := selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, "")
			if len(enemies) == 0 {
				nameCtx, nameCancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
				activeName, _ := s.deps.LiveClient.FetchActivePlayerName(nameCtx)
				nameCancel()
				_, enemies = selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, activeName)
			}
			if len(enemies) > 0 {
				return enemies, true
			}
		}

		timer := time.NewTimer(s.deps.PlayerListRetryInterval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
	}
}

func (s *spellTimerSession) prepareEnemyAssets(enemies []spellTimerLivePlayer) {
	tracked := make([]spellTimerTrackedEnemy, len(enemies))
	templates := make([]spellTimerEnemy, len(enemies))
	iconCache := make(map[string]*MayhemPixelView)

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
		return nil
	}

	for i, p := range enemies {
		tracked[i] = toSpellTimerTrackedEnemy(i, p)
		champID := s.meta.EnemyChampionIDs[strings.ToLower(p.ChampionKey)]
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
	s.mu.Unlock()
}

func (s *spellTimerSession) resolveInitialCosmic(enemies []spellTimerLivePlayer) {
	// 外服：后台请求一次 spectator-v5，失败静默不重试
	if !s.meta.Elevated && s.deps.FetchSpectatorCosmic != nil && s.meta.Region != "" && s.meta.SelfPUUID != "" {
		go func() {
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
				champID := s.meta.EnemyChampionIDs[strings.ToLower(p.ChampionKey)]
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
			key := strings.ToLower(p.ChampionKey)
			champID := s.meta.EnemyChampionIDs[key]
			refs := s.meta.EnemyPlayerRefs[key]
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
	s.mu.Lock()
	capr := s.capturer
	s.mu.Unlock()

	var opts spellInputOptions
	opts.Elevated = s.meta.Elevated
	if capr != nil {
		if winInfo, ok := capr.ProbeWindow(); ok && winInfo.Found {
			opts.GamePID = winInfo.PID
			opts.GameHWND = winInfo.HWND
		}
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
	s.overlayVisible = false
	ov := s.overlay
	oldInp := s.input
	s.input = nil
	if s.helperRestarts >= spellTimerMaxHelperRestarts {
		restarts := s.helperRestarts
		s.mu.Unlock()
		if ov != nil {
			ov.Hide()
		}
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
	s.helperRestarts++
	s.mu.Unlock()

	if ov != nil {
		ov.Hide()
	}
	if oldInp != nil {
		_ = oldInp.Close()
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

	// 检查窗口尺寸/位置是否变化：变化后要求重新校准
	if calibrated && capr != nil {
		if info, ok := capr.ProbeWindow(); ok && info.Found {
			if info.ClientRect != lastRC && lastRC.W > 0 {
				s.mu.Lock()
				s.calibrated = false
				calibrated = false
				s.mu.Unlock()
			}
		}
	}

	if !calibrated {
		// 首次开 Tab（或需要重新校准）：在低优先级锁定线程截面板定位，不阻塞按键循环
		s.mu.Lock()
		if s.locating {
			s.mu.Unlock()
			return
		}
		s.locating = true
		s.mu.Unlock()
		go s.runInitialLocate(seq)
		return
	}

	// 已校准后再次开 Tab：没有任何记录时什么都不做、不截图
	if !tracker.HasAny() {
		return
	}

	// 有记录：立刻按已校准位置显示浮层，并启动 30/80/160ms 三次缺口小图确认
	s.renderAndShowOverlay()
	go s.runNotchConfirmation(seq)
}

func (s *spellTimerSession) onTabUp() {
	s.mu.Lock()
	s.tabDown = false
	s.tabSeq++
	s.pendingClicks = nil
	s.overlayVisible = false
	ov := s.overlay
	s.mu.Unlock()

	s.hideOverlayLockedOrSafe(ov)
}

// panelCaptureRect 计算首次开 Tab 截面板的客户区矩形（覆盖面板中线、左右两队头像与技能图标）。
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

// notchConfirmRect 计算缺口小图确认区域（约 80u x 29u）。
func spellTimerNotchConfirmRect(p spellTimerPanel, clientW, clientH int) image.Rectangle {
	x0 := int(math.Floor(p.cx - 42*p.s))
	x1 := int(math.Ceil(p.cx + 42*p.s))
	y0 := int(math.Floor(p.line - 6*p.s))
	y1 := int(math.Ceil(p.line + 25*p.s))
	return image.Rect(x0, y0, x1, y1).Intersect(image.Rect(0, 0, clientW, clientH))
}

// rowFaceCaptureRect 计算点击时单行头像核对的小图区域。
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

func (s *spellTimerSession) runInitialLocate(seq uint64) {
	s.deps.RunLowPriority(func() {
		defer func() {
			s.mu.Lock()
			s.locating = false
			s.mu.Unlock()
		}()

		s.mu.Lock()
		if !s.tabDown || s.tabSeq != seq {
			s.mu.Unlock()
			return
		}
		capr := s.capturer
		templates := s.enemyTemplates
		s.locateAttempts++
		s.mu.Unlock()

		if capr == nil || len(templates) == 0 {
			return
		}
		winInfo, ok := capr.ProbeWindow()
		if !ok || !winInfo.Found || winInfo.ClientRect.W <= 0 || winInfo.ClientRect.H <= 0 {
			return
		}
		capRect := spellTimerPanelCaptureRect(winInfo.ClientRect.W, winInfo.ClientRect.H)
		t0 := s.deps.Now()
		view, clientRC, capOK := capr.CaptureClientRect(capRect)
		capMs := s.deps.Now().Sub(t0).Milliseconds()
		if !capOK || view.Empty() {
			s.deps.RecordDiagnostic(map[string]any{
				"event":      "spell_timer_locate",
				"ok":         false,
				"reason":     "capture-failed",
				"capture_ms": capMs,
			})
			return
		}

		// 若截图期间 Tab 已松开，放弃本次
		s.mu.Lock()
		stillSameTab := s.tabDown && s.tabSeq == seq
		s.mu.Unlock()
		if !stillSameTab {
			return
		}

		layout, found := locateSpellTimerPanel(view, clientRC.W, clientRC.H, nil, templates)
		side := "right"
		if layout.left {
			side = "left"
		}
		if !found {
			s.mu.Lock()
			s.pendingClicks = nil
			s.mu.Unlock()
			s.deps.RecordDiagnostic(map[string]any{
				"event":      "spell_timer_locate",
				"ok":         false,
				"reason":     "locate-failed",
				"capture_ms": capMs,
			})
			return
		}

		// 计算诊断用的缺口分、头像最低分
		notchScore, _ := findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(layout.panel.s), layout.panel.cx, layout.panel.line, layout.panel.s, 4)
		faceMin := 1.0
		cands := make([][]float32, len(templates))
		for i := range templates {
			cands[i] = templates[i].face
		}
		for r, e := range layout.rows {
			if e >= 0 && e < len(cands) {
				scores := spellTimerFaceScores(view, layout.panel, layout.left, r, cands)
				if e < len(scores) && scores[e] < faceMin {
					faceMin = scores[e]
				}
			}
		}

		s.mu.Lock()
		s.layout = layout
		s.calibrated = true
		s.lastClientRect = clientRC
		s.locateSuccesses++
		queued := append([]spellInputEvent(nil), s.pendingClicks...)
		s.pendingClicks = nil
		sameTab := s.tabDown && s.tabSeq == seq
		hasAny := s.tracker != nil && s.tracker.HasAny()
		s.mu.Unlock()

		s.deps.RecordDiagnostic(map[string]any{
			"event":       "spell_timer_locate",
			"ok":          true,
			"notch_score": math.Round(notchScore*1000) / 1000,
			"scale":       math.Round(layout.panel.s*1000) / 1000,
			"side":        side,
			"face_min":    math.Round(faceMin*1000) / 1000,
			"capture_ms":  capMs,
		})

		// 补判首次开 Tab 期间到达的点击
		for _, ev := range queued {
			s.dispatchClick(ev)
		}
		if sameTab && hasAny {
			s.renderAndShowOverlay()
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
			if !ok || view.Empty() || clientRC != lastRC {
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
		if s.tabSeq == seq {
			s.calibrated = false
			s.overlayVisible = false
			ov := s.overlay
			s.mu.Unlock()
			s.hideOverlayLockedOrSafe(ov)
			return
		}
		s.mu.Unlock()
	})
}

func (s *spellTimerSession) onClick(ev spellInputEvent) {
	s.mu.Lock()
	if !s.calibrated {
		if s.locating && s.tabDown {
			// 首次开 Tab 正在定位时点击：暂存并在定位完成后补判
			s.pendingClicks = append(s.pendingClicks, ev)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	s.dispatchClick(ev)
}

func (s *spellTimerSession) dispatchClick(ev spellInputEvent) {
	s.mu.Lock()
	if !s.calibrated || s.tracker == nil {
		s.mu.Unlock()
		return
	}
	layout := s.layout
	clientRC := s.lastClientRect
	s.mu.Unlock()

	// 先判格：不在图标上直接丢弃，不截图、不请求
	row, slot, hit := hitSpellTimerIcon(layout.panel, layout.left, float64(ev.X), float64(ev.Y))
	if !hit {
		return
	}

	s.mu.Lock()
	s.clickTotal++
	s.mu.Unlock()

	go s.processHitClick(ev, layout, clientRC, row, slot)
}

func (s *spellTimerSession) processHitClick(ev spellInputEvent, layout spellTimerLayout, clientRC MayhemWindowRect, row, slot int) {
	apiStart := s.deps.Now()

	// 并行请求 gamestats、playerlist 并截这一行头像小图核对是否换行
	var (
		wg            sync.WaitGroup
		stats         spellTimerGameStats
		statsSentQPC  int64
		statsRecvQPC  int64
		statsErr      error
		players       []spellTimerLivePlayer
		playersErr    error
		faceCaptureMs int64
		matchedEnemy  = -1
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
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
			// 若旧行里别处指向了 matchedEnemy，交换以保持唯一性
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
			s.mu.Lock()
			s.overlayVisible = false
			ov := s.overlay
			s.mu.Unlock()
			if ov != nil {
				ov.Hide()
			}
		}
	}
}

func (s *spellTimerSession) syncEnemiesFromPlayerList(now float64, players []spellTimerLivePlayer) {
	if len(players) == 0 {
		return
	}
	_, latestEnemies := selectSpellTimerEnemies(players, s.meta.SelfIdentityCandidates, "")
	if len(latestEnemies) == 0 {
		return
	}

	s.mu.Lock()
	tracker := s.tracker
	if tracker == nil || len(s.enemies) == 0 {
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
		s.mu.Lock()
		s.overlayVisible = false
		s.mu.Unlock()
		ov.Hide()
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
		s.mu.Lock()
		s.overlayVisible = false
		s.mu.Unlock()
		ov.Hide()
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
