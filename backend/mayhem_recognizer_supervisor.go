package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// R325 W3 T11：主后端识别子进程监管器。
// 职责：
// 1. 仅在海克斯大乱斗对局进行中（InProgress/Reconnect）且用户开启海斗助手卡片开关时启动子进程；
// 2. 离开对局、非海斗、关闭设置、2999 GameEnd 或应用退出时停止并 Wait 回收，不留僵尸；
// 3. 崩溃按指数退避重启并设次数上限，stdout 超长行/非法行丢弃不崩溃；
// 4. 经 stdin init_catalog 下发内存词典/图标模板与已有标题指纹缓存（零临时文件），
//    消费 stdout title_cache 经 writeLocalStoreFile 落盘到 mayhem-title-fingerprints.json；
// 5. overlayEmit=false 时仅记录 D12 脱敏限频日志，生产启动默认经 SetMayhemInGameStateHandler 接通 SSE；
// 6. 经 RegisterMayhemRuntimeStatusProvider 将实时识别器状态接入 GET /api/mayhem/runtime-state。

const (
	MayhemRecognizerStateStarting = "starting"
	MayhemRecognizerStateRunning  = "running"
	MayhemRecognizerStateBackoff  = "backoff"
	MayhemRecognizerStateFailed   = "failed"

	MayhemOverlayModeOverlay = "overlay"

	mayhemTitleCacheFileName = "mayhem-title-fingerprints.json"

	defaultMayhemSupervisorBaseBackoff         = 1 * time.Second
	defaultMayhemSupervisorMaxBackoff          = 30 * time.Second
	defaultMayhemSupervisorMaxRestarts         = 5
	defaultMayhemSupervisorHealthResetWindow   = 60 * time.Second
	defaultMayhemSupervisorStopGraceTimeout    = 800 * time.Millisecond
	defaultMayhemSupervisorStdinQueueSize      = 32
	defaultMayhemSupervisorStdinWriteTimeout   = 1500 * time.Millisecond
	defaultMayhemSupervisorSyncPollInterval    = 1 * time.Second
	defaultMayhemSupervisorGameTickInterval    = 2 * time.Second
	defaultMayhemSupervisorRoundDiagMaxPerMin  = 60
	defaultMayhemSupervisorProtocolErrInterval = 10 * time.Second
	defaultMayhemSupervisorSessionCacheTTL     = 5 * time.Second
	defaultMayhemSupervisorMaxLCUIconFetch     = 64
	defaultMayhemSupervisorMaxDiagStringBytes  = 128
)

// MayhemInGameStateUpdate 封装局内选卡识别状态及会话上下文，供 T13 overlay-stream SSE 后续接入。
// overlayEmit=false 时监管器仅写脱敏诊断日志。
type MayhemInGameStateUpdate struct {
	GameIDHash  string                     `json:"gameIdHash"`
	ChampionID  int                        `json:"championId"`
	Patch       string                     `json:"patch"`
	WindowMode  string                     `json:"windowMode"`
	DPIScale    float64                    `json:"dpiScale,omitempty"`
	Foreground  *bool                      `json:"foreground,omitempty"`
	PlayerLevel int                        `json:"playerLevel,omitempty"`
	OverlayEmit bool                       `json:"overlayEmit"`
	Settings    MayhemRecognizerSettings   `json:"settings"`
	State       MayhemRecognizerStateEvent `json:"state"`
}

// MayhemInGameStateHandler 是 T13 局内叠加窗 SSE 的进程内回调签名。
type MayhemInGameStateHandler func(update MayhemInGameStateUpdate)

var (
	mayhemInGameStateHandlerMu sync.RWMutex
	mayhemInGameStateHandler   MayhemInGameStateHandler
)

// SetMayhemInGameStateHandler 注册（传 nil 清除）局内识别状态进程内回调；默认不注册。
// 回调仅在监管器开启 overlayEmit 时生效。
func SetMayhemInGameStateHandler(fn MayhemInGameStateHandler) {
	mayhemInGameStateHandlerMu.Lock()
	mayhemInGameStateHandler = fn
	mayhemInGameStateHandlerMu.Unlock()
}

func currentMayhemInGameStateHandler() MayhemInGameStateHandler {
	mayhemInGameStateHandlerMu.RLock()
	fn := mayhemInGameStateHandler
	mayhemInGameStateHandlerMu.RUnlock()
	return fn
}

// MayhemRecognizerProcess 抽象子进程管道与回收生命周期，便于单测注入假子进程/内存管道。
type MayhemRecognizerProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	PID() int
	Kill() error
	Wait() error
}

// MayhemRecognizerMatchDecision 描述当前时刻是否应运行海斗识别子进程的判定结果。
type MayhemRecognizerMatchDecision struct {
	ShouldRun     bool
	Reason        string
	GameID        int64
	GameIDHash    string
	ChampionID    int
	Patch         string
	Settings      MayhemRecognizerSettings
	WindowMode    string
	DPIScale      float64
	Foreground    *bool
	GameRect      *MayhemWindowRect
	ClientRectDip *MayhemWindowRect
	SessionKey    string
}

// MayhemRecognizerSupervisorConfig 集中配置监管器的退避、限频与可测试依赖。
type MayhemRecognizerSupervisorConfig struct {
	OverlayEmit         bool // 生产启动从 mayhemInGameOverlayConfig 读取。
	BaseBackoff         time.Duration
	MaxBackoff          time.Duration
	MaxRestarts         int
	HealthResetWindow   time.Duration
	StopGraceTimeout    time.Duration
	StdinQueueSize      int
	StdinWriteTimeout   time.Duration
	SyncPollInterval    time.Duration
	GameTickInterval    time.Duration
	RoundDiagMaxPerMin  int
	ProtocolErrInterval time.Duration
	StartProcess        func(ctx context.Context) (MayhemRecognizerProcess, error)
	BuildCatalog        func(ctx context.Context) []MayhemCatalogEntry
	EvaluateMatch       func(ctx context.Context) MayhemRecognizerMatchDecision
	Now                 func() time.Time
}

var (
	errMayhemStdinQueueFull    = errors.New("mayhem recognizer stdin queue full")
	errMayhemStdinWriteTimeout = errors.New("mayhem recognizer stdin write timeout")
)

type runningMayhemSubprocess struct {
	id   uint64
	proc MayhemRecognizerProcess

	stdinQueueMu     sync.Mutex
	stdinCh          chan []byte
	stdinQueueClosed bool
	pendingStopLine  []byte

	closeStdinOnce sync.Once
	killOnce       sync.Once
	stopNotifyOnce sync.Once
	stopNotifyCh   chan struct{}

	unhealthyOnce   sync.Once
	unhealthy       atomic.Bool
	unhealthyReason atomic.Value

	doneCh           chan struct{}
	writerDoneCh     chan struct{}
	waitErr          error
	exited           atomic.Bool
	stopRequested    atomic.Bool
	readyReceived    atomic.Bool
	finalHideEmitted atomic.Bool
	startedAt        time.Time
}

func newRunningMayhemSubprocess(id uint64, proc MayhemRecognizerProcess, queueSize int, startedAt time.Time) *runningMayhemSubprocess {
	if queueSize <= 0 {
		queueSize = defaultMayhemSupervisorStdinQueueSize
	}
	return &runningMayhemSubprocess{
		id:           id,
		proc:         proc,
		stdinCh:      make(chan []byte, queueSize),
		stopNotifyCh: make(chan struct{}),
		doneCh:       make(chan struct{}),
		writerDoneCh: make(chan struct{}),
		startedAt:    startedAt,
	}
}

// enqueueLine 将单行协议字节非阻塞放入子进程有界写队列；队列满返回 errMayhemStdinQueueFull，绝不阻塞监管主循环。
func (r *runningMayhemSubprocess) enqueueLine(line []byte) error {
	if len(line) == 0 {
		return nil
	}
	r.stdinQueueMu.Lock()
	defer r.stdinQueueMu.Unlock()
	if r.stdinQueueClosed || r.unhealthy.Load() {
		return io.ErrClosedPipe
	}
	select {
	case r.stdinCh <- line:
		return nil
	default:
		return errMayhemStdinQueueFull
	}
}

func (r *runningMayhemSubprocess) enqueueCommand(cmd MayhemRecognizerCommand) error {
	line, err := EncodeMayhemRecognizerLine(cmd)
	if err != nil {
		return err
	}
	return r.enqueueLine(line)
}

// requestStopWrite 标记停机并关闭普通写队列，令专用写协程发送 stop 命令后关闭 stdin。
func (r *runningMayhemSubprocess) requestStopWrite(stopLine []byte) {
	r.stdinQueueMu.Lock()
	if r.stdinQueueClosed {
		r.stdinQueueMu.Unlock()
		return
	}
	r.stdinQueueClosed = true
	r.pendingStopLine = stopLine
	close(r.stdinCh)
	r.stdinQueueMu.Unlock()
}

// abortWriteQueue 立即中止写队列并丢弃未发出的 stop 缓存，供子进程崩溃或强杀路径使用。
func (r *runningMayhemSubprocess) abortWriteQueue() {
	r.stdinQueueMu.Lock()
	if !r.stdinQueueClosed {
		r.stdinQueueClosed = true
		r.pendingStopLine = nil
		close(r.stdinCh)
	} else {
		r.pendingStopLine = nil
	}
	r.stdinQueueMu.Unlock()
}

// notifyStopping 标记主动停机并解除退出事件投递阻塞。
func (r *runningMayhemSubprocess) notifyStopping() {
	r.stopRequested.Store(true)
	r.stopNotifyOnce.Do(func() {
		close(r.stopNotifyCh)
	})
}

func (r *runningMayhemSubprocess) closeStdin() {
	r.closeStdinOnce.Do(func() {
		if r.proc != nil && r.proc.Stdin() != nil {
			_ = r.proc.Stdin().Close()
		}
	})
}

func (r *runningMayhemSubprocess) killProcess() {
	r.killOnce.Do(func() {
		if r.exited.Load() || r.proc == nil {
			return
		}
		_ = r.proc.Kill()
	})
}

// markUnhealthyAndKill 将失活子进程标记为不可用并立即关闭 stdin 管道且强杀进程，打断阻塞中的写入。
func (r *runningMayhemSubprocess) markUnhealthyAndKill(reason string) bool {
	triggered := false
	r.unhealthyOnce.Do(func() {
		triggered = true
		r.unhealthy.Store(true)
		r.unhealthyReason.Store(reason)
		r.abortWriteQueue()
		r.closeStdin()
		r.killProcess()
	})
	return triggered
}

// writeLineWithTimeout 在专用写协程内执行带超时看门狗的单次 stdin 写入；超时回调会关管道并强杀以解除阻塞。
func (r *runningMayhemSubprocess) writeLineWithTimeout(line []byte, timeout time.Duration, onTimeout func()) error {
	if r.proc == nil || r.proc.Stdin() == nil {
		return io.ErrClosedPipe
	}
	var (
		mu           sync.Mutex
		finished     bool
		timedOut     bool
		callbackDone chan struct{}
		timer        *time.Timer
	)
	if timeout > 0 {
		callbackDone = make(chan struct{})
		timer = time.AfterFunc(timeout, func() {
			defer close(callbackDone)
			defer recoverPanic("mayhem_recognizer_supervisor.stdin_timeout")
			mu.Lock()
			if finished {
				mu.Unlock()
				return
			}
			timedOut = true
			mu.Unlock()
			if onTimeout != nil {
				onTimeout()
			}
		})
	}
	_, err := r.proc.Stdin().Write(line)
	mu.Lock()
	finished = true
	wasTimedOut := timedOut
	mu.Unlock()
	if timer != nil && !timer.Stop() {
		<-callbackDone
	}
	if wasTimedOut {
		return errMayhemStdinWriteTimeout
	}
	return err
}

type mayhemProcExitEvent struct {
	inst *runningMayhemSubprocess
	err  error
}

type mayhemDiagLimiter struct {
	mu                 sync.Mutex
	maxPerMin          int
	protocolErrGap     time.Duration
	windowStart        time.Time
	windowCount        int
	droppedDiagTotal   int
	lastProtocolErrAt  time.Time
	droppedStdoutLines int
}

func newMayhemDiagLimiter(maxPerMin int, protocolErrGap time.Duration) *mayhemDiagLimiter {
	if maxPerMin <= 0 {
		maxPerMin = defaultMayhemSupervisorRoundDiagMaxPerMin
	}
	if protocolErrGap <= 0 {
		protocolErrGap = defaultMayhemSupervisorProtocolErrInterval
	}
	return &mayhemDiagLimiter{
		maxPerMin:      maxPerMin,
		protocolErrGap: protocolErrGap,
	}
}

func (l *mayhemDiagLimiter) allowRoundDiag(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= time.Minute {
		l.windowStart = now
		l.windowCount = 0
	}
	if l.windowCount >= l.maxPerMin {
		l.droppedDiagTotal++
		return false
	}
	l.windowCount++
	return true
}

func (l *mayhemDiagLimiter) recordDroppedStdoutLine(now time.Time) (shouldLog bool, total int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.droppedStdoutLines++
	if l.lastProtocolErrAt.IsZero() || now.Sub(l.lastProtocolErrAt) >= l.protocolErrGap {
		l.lastProtocolErrAt = now
		return true, l.droppedStdoutLines
	}
	return false, l.droppedStdoutLines
}

func (l *mayhemDiagLimiter) snapshotDrops() (diagDrops, stdoutDrops int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.droppedDiagTotal, l.droppedStdoutLines
}

type mayhemFlowCacheEntry struct {
	client     *LCUClient
	phase      string
	checkedAt  time.Time
	confirmed  bool
	gameID     int64
	championID int
}

// MayhemRecognizerSupervisor 监管海克斯大乱斗识别子进程的完整生命周期与落盘/诊断闭环。
type MayhemRecognizerSupervisor struct {
	app               *app
	cfg               MayhemRecognizerSupervisorConfig
	overlayEmitSource string

	mu              sync.RWMutex
	state           string
	overlayEmit     bool
	restartCount    int
	exhaustedKey    string
	activeDecision  MayhemRecognizerMatchDecision
	activeInst      *runningMayhemSubprocess
	lastSettings    MayhemRecognizerSettings
	lastWindowMode  string
	lastKnownGameID int64
	lastPlayerLevel int
	liveGameEnded   bool
	liveEndedGameID int64
	nextInstID      uint64

	// LCU gameflow 会话判定短缓存（减少重复只读 GET）。
	flowCacheMu sync.Mutex
	flowCache   mayhemFlowCacheEntry

	// 词典内存缓存（零临时文件）。
	catalogMu      sync.Mutex
	catalogClient  *LCUClient
	catalogEntries []MayhemCatalogEntry

	// 主后端统一持有的标题指纹缓存与串行落盘锁。
	titleCacheWriteMu sync.Mutex
	titleCache        *MayhemTitleCache
	titleCacheLoaded  bool

	limiter *mayhemDiagLimiter

	// 协调主循环通道与退出同步。
	lifecycleMu sync.Mutex
	started     bool
	stopped     bool
	loopCancel  context.CancelFunc
	loopDone    chan struct{}
	syncCh      chan struct{}
	exitCh      chan mayhemProcExitEvent
	stopReason  atomic.Value
}

// NewMayhemRecognizerSupervisor 创建主后端识别子进程监管器。
func NewMayhemRecognizerSupervisor(a *app, cfg *MayhemRecognizerSupervisorConfig) *MayhemRecognizerSupervisor {
	var c MayhemRecognizerSupervisorConfig
	if cfg != nil {
		c = *cfg
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = defaultMayhemSupervisorBaseBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = defaultMayhemSupervisorMaxBackoff
	}
	if c.MaxRestarts <= 0 {
		c.MaxRestarts = defaultMayhemSupervisorMaxRestarts
	}
	if c.HealthResetWindow <= 0 {
		c.HealthResetWindow = defaultMayhemSupervisorHealthResetWindow
	}
	if c.StopGraceTimeout <= 0 {
		c.StopGraceTimeout = defaultMayhemSupervisorStopGraceTimeout
	}
	if c.StdinQueueSize <= 0 {
		c.StdinQueueSize = defaultMayhemSupervisorStdinQueueSize
	}
	if c.StdinWriteTimeout <= 0 {
		c.StdinWriteTimeout = defaultMayhemSupervisorStdinWriteTimeout
	}
	if c.SyncPollInterval <= 0 {
		c.SyncPollInterval = defaultMayhemSupervisorSyncPollInterval
	}
	if c.GameTickInterval <= 0 {
		c.GameTickInterval = defaultMayhemSupervisorGameTickInterval
	}
	if c.RoundDiagMaxPerMin <= 0 {
		c.RoundDiagMaxPerMin = defaultMayhemSupervisorRoundDiagMaxPerMin
	}
	if c.ProtocolErrInterval <= 0 {
		c.ProtocolErrInterval = defaultMayhemSupervisorProtocolErrInterval
	}
	if c.Now == nil {
		c.Now = time.Now
	}

	s := &MayhemRecognizerSupervisor{
		app:               a,
		cfg:               c,
		overlayEmitSource: "config",
		state:             MayhemRecognizerStateOff,
		overlayEmit:       c.OverlayEmit,
		titleCache:        NewMayhemTitleCache(MayhemTitleCacheMaxEntries),
		limiter:           newMayhemDiagLimiter(c.RoundDiagMaxPerMin, c.ProtocolErrInterval),
		syncCh:            make(chan struct{}, 1),
		exitCh:            make(chan mayhemProcExitEvent, 8),
	}
	if s.cfg.StartProcess == nil {
		s.cfg.StartProcess = s.startNativeSubprocess
	}
	if s.cfg.BuildCatalog == nil {
		s.cfg.BuildCatalog = s.buildMemoryCatalog
	}
	if s.cfg.EvaluateMatch == nil {
		s.cfg.EvaluateMatch = s.evaluateMatchDefault
	}
	return s
}

// RecognizerState 返回当前识别子进程运行状态（off/starting/running/backoff/failed）。
func (s *MayhemRecognizerSupervisor) RecognizerState() string {
	if s == nil {
		return MayhemRecognizerStateOff
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state == "" {
		return MayhemRecognizerStateOff
	}
	return s.state
}

// OverlayMode 返回当前叠加模式。
func (s *MayhemRecognizerSupervisor) OverlayMode() string {
	if s == nil {
		return MayhemOverlayModeLogOnly
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.overlayEmit {
		return MayhemOverlayModeOverlay
	}
	return MayhemOverlayModeLogOnly
}

// setOverlayEmit 同步更新监管器的局内叠加输出开关（由 T14 内部开关接通辅助调用）。
func (s *MayhemRecognizerSupervisor) setOverlayEmit(enabled bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.overlayEmit = enabled
	s.mu.Unlock()
}

// Start 启动监管主循环（幂等）。
func (s *MayhemRecognizerSupervisor) Start(parentCtx context.Context) {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	if s.started {
		s.lifecycleMu.Unlock()
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	s.started = true
	s.stopped = false
	s.loopCancel = cancel
	s.loopDone = make(chan struct{})
	s.lifecycleMu.Unlock()

	go func() {
		defer recoverPanic("mayhem_recognizer_supervisor.loop")
		defer close(s.loopDone)
		s.runLoop(ctx)
	}()
	s.TriggerSync()
}

// Stop 同步停止监管器与运行中的识别子进程，等待子进程彻底回收，绝不留僵尸。
func (s *MayhemRecognizerSupervisor) Stop(reason string) {
	if s == nil {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "stopped"
	}
	s.stopReason.Store(reason)

	s.lifecycleMu.Lock()
	if !s.started {
		s.stopped = true
		s.lifecycleMu.Unlock()
		s.setState(MayhemRecognizerStateOff)
		return
	}
	cancel := s.loopCancel
	done := s.loopDone
	s.stopped = true
	s.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// TriggerSync 立即唤醒监管循环复核对局与设置状态（非阻塞）。
func (s *MayhemRecognizerSupervisor) TriggerSync() {
	if s == nil {
		return
	}
	select {
	case s.syncCh <- struct{}{}:
	default:
	}
}

func (s *MayhemRecognizerSupervisor) setState(next string) {
	s.mu.Lock()
	s.state = next
	s.mu.Unlock()
}

func (s *MayhemRecognizerSupervisor) runLoop(ctx context.Context) {
	syncTicker := time.NewTicker(s.cfg.SyncPollInterval)
	defer syncTicker.Stop()

	gameTickTicker := time.NewTicker(s.cfg.GameTickInterval)
	defer gameTickTicker.Stop()

	var backoffTimer *time.Timer
	var backoffCh <-chan time.Time
	clearBackoffTimer := func() {
		if backoffTimer != nil {
			if !backoffTimer.Stop() {
				select {
				case <-backoffTimer.C:
				default:
				}
			}
			backoffTimer = nil
			backoffCh = nil
		}
	}
	defer clearBackoffTimer()

	scheduleBackoff := func(delay time.Duration) {
		clearBackoffTimer()
		backoffTimer = time.NewTimer(delay)
		backoffCh = backoffTimer.C
	}

	defer func() {
		reason, _ := s.stopReason.Load().(string)
		if reason == "" {
			reason = "app-shutdown"
		}
		s.stopActiveProcess(reason)
		s.setState(MayhemRecognizerStateOff)
	}()

	var retryPending bool

	reconcile := func() {
		if ctx.Err() != nil {
			return
		}
		// 判定前先采样局内会话代际号，若耗时判定/建词典/拉起子进程期间发生离局或关开关，立即拦截过时 prewarm。
		startEpoch := uint64(0)
		if s.app != nil {
			startEpoch = s.app.mayhemInGameSessionEpoch()
		}
		decision := s.cfg.EvaluateMatch(ctx)

		s.mu.Lock()
		inst := s.activeInst
		prevDecision := s.activeDecision
		exhaustedKey := s.exhaustedKey
		s.mu.Unlock()

		if !decision.ShouldRun {
			clearBackoffTimer()
			// 关闭设置或离开对局/换局时重置崩溃上限标记，使下次开启或新对局可重新启动。
			s.mu.Lock()
			wasRetrying := inst == nil && (s.state == MayhemRecognizerStateBackoff || s.state == MayhemRecognizerStateFailed || retryPending)
			overlayEmit := s.overlayEmit
			if decision.Reason == "settings-disabled" || (decision.SessionKey != "" && decision.SessionKey != exhaustedKey) || decision.SessionKey == "" {
				s.restartCount = 0
				s.exhaustedKey = ""
			}
			s.mu.Unlock()
			if inst != nil {
				s.stopActiveProcess(decision.Reason)
			} else if overlayEmit && s.app != nil && (wasRetrying || s.app.hasMayhemInGamePrewarm()) {
				// 子进程崩溃退避/失败期间或仅发过进局 prewarm 后离局/关开关时，同样触发一次局内叠加窗销毁与缓存清理。
				s.app.HideMayhemInGameOverlay(true)
			}
			// 离局清理完成后清空旧对局 SessionKey，避免下一局进局命中换局分支多发一条冗余 destroy:true。
			s.mu.Lock()
			if s.activeInst == nil {
				s.activeDecision.SessionKey = ""
			}
			s.mu.Unlock()
			s.setState(MayhemRecognizerStateOff)
			return
		}

		// 若换了新对局，先停旧进程（或清理退避期残留预建窗与缓存）并清零旧对局的崩溃计数。
		if decision.SessionKey != "" && prevDecision.SessionKey != "" && decision.SessionKey != prevDecision.SessionKey {
			clearBackoffTimer()
			s.mu.RLock()
			overlayEmit := s.overlayEmit
			s.mu.RUnlock()
			if inst != nil {
				s.stopActiveProcess("new-game")
				inst = nil
			} else if overlayEmit && s.app != nil {
				s.app.HideMayhemInGameOverlay(true)
			}
			s.mu.Lock()
			s.restartCount = 0
			s.exhaustedKey = ""
			s.mu.Unlock()
			// 换局清理本身会递增局内会话代际号，需为新局重新采样基准代际号。
			if s.app != nil {
				startEpoch = s.app.mayhemInGameSessionEpoch()
			}
		}

		// 已运行中的子进程：如果局部子开关变化（recommendBadge / styleFitHint），热下发 settings 不重启。
		if inst != nil {
			s.mu.Lock()
			changedSettings := s.lastSettings != decision.Settings
			if changedSettings {
				s.lastSettings = decision.Settings
			}
			s.activeDecision = decision
			if decision.WindowMode != "" {
				s.lastWindowMode = decision.WindowMode
			}
			s.mu.Unlock()
			if changedSettings {
				settingsCopy := decision.Settings
				if err := inst.enqueueCommand(MayhemRecognizerCommand{
					Cmd:      MayhemCmdSettings,
					Settings: &settingsCopy,
				}); errors.Is(err, errMayhemStdinQueueFull) {
					s.markSubprocessStdinUnhealthy(inst, "stdin-queue-full")
				}
			}
			// 幂等补发进局预热：本局已成功发过时 O(1) 返回；仅在进局时尚无订阅者或断线重连清缓存后补发恰好一次。
			s.prewarmInGameOverlay(ctx, decision, startEpoch)
			return
		}

		// 检查是否处于崩溃退避等待或已达重试上限。
		s.mu.RLock()
		curState := s.state
		isExhausted := s.exhaustedKey != "" && s.exhaustedKey == decision.SessionKey
		s.mu.RUnlock()
		if isExhausted {
			s.setState(MayhemRecognizerStateFailed)
			return
		}
		if curState == MayhemRecognizerStateBackoff && backoffTimer != nil {
			return
		}

		// 启动新的识别子进程。
		if err := s.launchProcess(ctx, decision, startEpoch); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.handleStartOrCrashFailure(decision, "start-failed", err, scheduleBackoff)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-s.syncCh:
			reconcile()

		case <-syncTicker.C:
			reconcile()

		case <-backoffCh:
			clearBackoffTimer()
			s.setState(MayhemRecognizerStateOff)
			// 退避到期先置 Off 再复核：保留单次退避标志，防止此时已离局或关开关导致漏清叠加窗与缓存。
			retryPending = true
			reconcile()
			retryPending = false

		case <-gameTickTicker.C:
			s.pollLiveClientGameTick(ctx)

		case ev := <-s.exitCh:
			s.handleProcessExit(ev, scheduleBackoff, clearBackoffTimer)
		}
	}
}

func (s *MayhemRecognizerSupervisor) launchProcess(ctx context.Context, decision MayhemRecognizerMatchDecision, startEpoch uint64) error {
	s.ensureTitleCacheLoaded()
	catalog := s.cfg.BuildCatalog(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cacheEntries := s.titleCache.ExportEntries()
	initLines, err := EncodeMayhemInitCatalogCommands(catalog, cacheEntries)
	if err != nil {
		return err
	}

	proc, err := s.cfg.StartProcess(ctx)
	if err != nil {
		return err
	}

	// 初始化入队容量取下限，确保极端小 StdinQueueSize 或多片 init_catalog + start 突发命令必能一次性入队，
	// 避免子进程在 COM/OCR 初始化尚未启动 stdin 读协程前触发误杀重启循环。
	queueSize := s.cfg.StdinQueueSize
	if minQueueSize := len(initLines) + 4; queueSize < minQueueSize {
		queueSize = minQueueSize
	}

	s.mu.Lock()
	s.nextInstID++
	inst := newRunningMayhemSubprocess(s.nextInstID, proc, queueSize, s.cfg.Now())
	s.activeInst = inst
	prevGameIDHash := s.activeDecision.GameIDHash
	s.activeDecision = decision
	s.lastSettings = decision.Settings
	s.lastWindowMode = decision.WindowMode
	if s.lastKnownGameID != decision.GameID || prevGameIDHash != decision.GameIDHash {
		s.lastPlayerLevel = 0
	}
	s.lastKnownGameID = decision.GameID
	s.state = MayhemRecognizerStateStarting
	overlayEmit := s.overlayEmit
	s.mu.Unlock()

	// 先起 stdout 读取与 Wait 回收协程，以及专用异步 stdin 写协程，确保 runLoop 永不阻塞于子进程管道 I/O。
	go func() {
		defer recoverPanic("mayhem_recognizer_supervisor.stdout_wait")
		s.consumeStdoutAndWait(ctx, inst)
	}()
	go func() {
		defer recoverPanic("mayhem_recognizer_supervisor.stdin_writer")
		s.runStdinWriter(inst)
	}()

	// 按 M2 将 init_catalog 分片与 start 命令投递进有界异步写队列（零临时文件，绝不阻塞主循环）。
	abortLaunch := func(reason string, writeErr error) error {
		inst.markUnhealthyAndKill(reason)
		s.stopSpecificProcess(inst, reason)
		s.mu.Lock()
		if s.activeInst == inst {
			s.activeInst = nil
		}
		s.mu.Unlock()
		return writeErr
	}
	for _, rawLine := range initLines {
		if err := inst.enqueueLine(rawLine); err != nil {
			return abortLaunch("init-catalog-queue-full", err)
		}
	}
	settingsCopy := decision.Settings
	startCmd := MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		Seq:         int64(inst.id),
		GameIDHash:  decision.GameIDHash,
		ChampionID:  decision.ChampionID,
		Patch:       decision.Patch,
		OverlayEmit: overlayEmit,
		Settings:    &settingsCopy,
	}
	if err := inst.enqueueCommand(startCmd); err != nil {
		return abortLaunch("start-queue-full", err)
	}

	// R329 T59：去除 len(s.syncCh) == 0 阻断，避免无关同步信号拖延首轮 prewarm；
	// prewarmInGameOverlay 内部仍完整保留 ctx、开关、flowPhase 与 expectedEpoch 四重防幽灵窗守卫。
	if overlayEmit && ctx.Err() == nil {
		s.prewarmInGameOverlay(ctx, decision, startEpoch)
	}

	s.recordLifecycleDiag("start", "ok", decision.GameIDHash, decision.ChampionID, map[string]any{
		"templates":           len(catalog),
		"title_cache_len":     len(cacheEntries),
		"overlay_emit":        overlayEmit,
		"overlay_emit_source": s.overlayEmitSource,
	})
	return nil
}

// prewarmInGameOverlay 将本局预热请求转发给叠加窗 Hub（按 SessionKey 去重，严格校验 ctx/开关/阶段/离局代际号）。
func (s *MayhemRecognizerSupervisor) prewarmInGameOverlay(ctx context.Context, decision MayhemRecognizerMatchDecision, expectedEpoch uint64) {
	if s == nil || s.app == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	s.mu.RLock()
	overlayEmit := s.overlayEmit
	s.mu.RUnlock()
	if !overlayEmit || !s.app.mayhemAssistEnabled("augmentCards") {
		return
	}
	// 当真实 LCU 连接已存在且阶段已切离局内（非 InProgress/Reconnect）时，拒绝发出过时 prewarm。
	s.app.gameplayFlow.mu.Lock()
	flowClient := s.app.gameplayFlow.client
	flowPhase := strings.TrimSpace(s.app.gameplayFlow.phase)
	s.app.gameplayFlow.mu.Unlock()
	if flowClient != nil && flowPhase != "InProgress" && flowPhase != "Reconnect" {
		return
	}
	if s.app.mayhemInGameSessionEpoch() != expectedEpoch {
		return
	}
	sessionKey := strings.TrimSpace(decision.SessionKey)
	if sessionKey == "" {
		sessionKey = strings.TrimSpace(decision.GameIDHash)
	}
	s.app.PrewarmMayhemInGameOverlay(MayhemInGamePrewarmRequest{
		SessionKey:           sessionKey,
		GameRect:             decision.GameRect,
		ClientRectDip:        decision.ClientRectDip,
		DPIScale:             sanitizeMayhemDPIScale(decision.DPIScale),
		CheckSessionEpoch:    true,
		ExpectedSessionEpoch: expectedEpoch,
	})
}

// runStdinWriter 是单个子进程唯一的 stdin 写入协程，顺序消费有界队列并在写超时/失败时判失活走 Kill 路径。
func (s *MayhemRecognizerSupervisor) runStdinWriter(inst *runningMayhemSubprocess) {
	defer close(inst.writerDoneCh)
	defer inst.closeStdin()

	writeTimeout := s.cfg.StdinWriteTimeout
	for line := range inst.stdinCh {
		if inst.stopRequested.Load() || inst.unhealthy.Load() || inst.exited.Load() {
			continue
		}
		err := inst.writeLineWithTimeout(line, writeTimeout, func() {
			if inst.stopRequested.Load() {
				inst.closeStdin()
				inst.killProcess()
				return
			}
			s.markSubprocessStdinUnhealthy(inst, "stdin-write-timeout")
		})
		if err != nil {
			if !inst.stopRequested.Load() && !inst.exited.Load() {
				if errors.Is(err, errMayhemStdinWriteTimeout) {
					s.markSubprocessStdinUnhealthy(inst, "stdin-write-timeout")
				} else {
					s.markSubprocessStdinUnhealthy(inst, "stdin-write-failed")
				}
			}
			return
		}
	}

	inst.stdinQueueMu.Lock()
	stopLine := inst.pendingStopLine
	inst.pendingStopLine = nil
	inst.stdinQueueMu.Unlock()

	if len(stopLine) == 0 || inst.unhealthy.Load() || inst.exited.Load() {
		return
	}
	stopWriteTimeout := s.cfg.StopGraceTimeout
	if stopWriteTimeout <= 0 || (writeTimeout > 0 && writeTimeout < stopWriteTimeout) {
		stopWriteTimeout = writeTimeout
	}
	_ = inst.writeLineWithTimeout(stopLine, stopWriteTimeout, func() {
		inst.closeStdin()
		inst.killProcess()
	})
}

func (s *MayhemRecognizerSupervisor) markSubprocessStdinUnhealthy(inst *runningMayhemSubprocess, reason string) {
	if inst == nil {
		return
	}
	if !inst.markUnhealthyAndKill(reason) {
		return
	}
	s.mu.RLock()
	decision := s.activeDecision
	s.mu.RUnlock()
	s.recordLifecycleDiag("stdin_unhealthy", reason, decision.GameIDHash, decision.ChampionID, nil)
}

func (s *MayhemRecognizerSupervisor) consumeStdoutAndWait(loopCtx context.Context, inst *runningMayhemSubprocess) {
	defer close(inst.doneCh)
	defer func() {
		inst.exited.Store(true)
		inst.abortWriteQueue()
		inst.closeStdin()
	}()
	if inst.proc != nil && inst.proc.Stdout() != nil {
		reader := NewMayhemRecognizerLineReader(inst.proc.Stdout())
		for {
			line, err := reader.ReadLine()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				if errors.Is(err, ErrMayhemRecognizerLineTooLong) {
					s.recordDroppedStdoutLine("line_too_long")
					continue
				}
				break
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			msg, decErr := DecodeMayhemRecognizerMessage(line)
			if decErr != nil {
				s.recordDroppedStdoutLine("invalid_message")
				continue
			}
			s.handleSubprocessMessage(inst, msg)
		}
		_ = inst.proc.Stdout().Close()
	}

	// 严格在 stdout 读到 EOF 之后调用 Wait()，避免 os/exec 管道关闭竞态并确保零僵尸回收。
	if inst.proc != nil {
		inst.waitErr = inst.proc.Wait()
	}
	inst.exited.Store(true)
	inst.abortWriteQueue()
	inst.closeStdin()

	// 非主动停机退出时可靠投递退出事件至 runLoop（响应 stopNotifyCh 与 loopCtx.Done()，运行期不丢事件、关停期不泄漏协程）。
	if !inst.stopRequested.Load() {
		select {
		case s.exitCh <- mayhemProcExitEvent{inst: inst, err: inst.waitErr}:
		case <-inst.stopNotifyCh:
		case <-loopCtx.Done():
		}
	}
}

func (s *MayhemRecognizerSupervisor) handleSubprocessMessage(inst *runningMayhemSubprocess, msg MayhemRecognizerMessage) {
	s.mu.RLock()
	isCurrent := s.activeInst == inst
	decision := s.activeDecision
	overlayEmit := s.overlayEmit
	settings := s.lastSettings
	windowMode := s.lastWindowMode
	s.mu.RUnlock()

	if !isCurrent {
		return
	}

	switch msg.Type {
	case MayhemMsgReady:
		if msg.Ready == nil {
			return
		}
		inst.readyReceived.Store(true)
		if !inst.stopRequested.Load() {
			s.mu.Lock()
			if s.activeInst == inst {
				s.state = MayhemRecognizerStateRunning
			}
			s.mu.Unlock()
		}
		s.recordLifecycleDiag("ready", "ok", decision.GameIDHash, decision.ChampionID, map[string]any{
			"capture_engine":   truncateMayhemDiagString(msg.Ready.CaptureEngine),
			"ocr_zh_available": msg.Ready.OCRZhAvailable,
			"templates":        msg.Ready.Templates,
		})

	case MayhemMsgState:
		if msg.State == nil {
			return
		}
		// overlayEmit=false 时只写诊断日志。
		if !overlayEmit {
			return
		}
		// 停机宽限期内拦截可见态推送，仅放行子进程临终主动发出的 Visible:false 并标记隐藏已发。
		if inst.stopRequested.Load() {
			if msg.State.Visible {
				return
			}
			if !inst.finalHideEmitted.CompareAndSwap(false, true) {
				return
			}
		}
		if handler := currentMayhemInGameStateHandler(); handler != nil {
			// 透传识别子进程已采集的 dpiScale 与 foreground，缺省或非法（超出 [0.5, 4]）一律回退监管器结果或归零（0）。
			stateCopy := *msg.State
			stateCopy.DPIScale = sanitizeMayhemDPIScale(stateCopy.DPIScale)
			dpiScale := stateCopy.DPIScale
			if dpiScale == 0 {
				dpiScale = sanitizeMayhemDPIScale(decision.DPIScale)
			}
			foreground := cloneMayhemBoolPtr(msg.State.Foreground)
			if foreground == nil {
				foreground = cloneMayhemBoolPtr(decision.Foreground)
			}
			playerLevel := stateCopy.PlayerLevel
			if playerLevel <= 0 {
				s.mu.RLock()
				playerLevel = s.lastPlayerLevel
				s.mu.RUnlock()
			}
			stateCopy.PlayerLevel = playerLevel
			handler(MayhemInGameStateUpdate{
				GameIDHash:  decision.GameIDHash,
				ChampionID:  decision.ChampionID,
				Patch:       decision.Patch,
				WindowMode:  windowMode,
				DPIScale:    dpiScale,
				Foreground:  foreground,
				PlayerLevel: playerLevel,
				OverlayEmit: true,
				Settings:    settings,
				State:       stateCopy,
			})
		}

	case MayhemMsgDiag:
		if msg.Diag == nil {
			return
		}
		s.handleSubprocessDiag(*msg.Diag, decision)

	case MayhemMsgMetrics:
		if msg.Metrics == nil {
			return
		}
		s.handleSubprocessMetrics(*msg.Metrics, decision, windowMode)

	case MayhemMsgTitleCache:
		if msg.TitleCache == nil {
			return
		}
		s.handleSubprocessTitleCache(*msg.TitleCache)
	}
}

func (s *MayhemRecognizerSupervisor) handleSubprocessDiag(ev MayhemRecognizerDiagEvent, decision MayhemRecognizerMatchDecision) {
	now := s.cfg.Now()
	eventName := truncateMayhemDiagString(ev.Event)
	if eventName == "" {
		return
	}
	if (eventName == "mayhem_augment_round_observed" || eventName == "mayhem_page_classified") && !s.limiter.allowRoundDiag(now) {
		return
	}
	sanitized, ok := sanitizeMayhemDiagPayload(ev.Payload)
	if !ok {
		return
	}
	sanitized["event"] = eventName
	if rawHash, exists := sanitized["game_id_hash"]; !exists || strings.TrimSpace(fmt.Sprint(rawHash)) == "" {
		if decision.GameIDHash != "" {
			sanitized["game_id_hash"] = decision.GameIDHash
		}
	}
	// T11-5：进局或重连初期子进程启动时若本人 ChampionID 尚未就绪（0），由主后端最新会话判定回填。
	if int64FromAny(sanitized["champion_id"]) <= 0 && decision.ChampionID > 0 {
		sanitized["champion_id"] = decision.ChampionID
	}
	if wm, ok := sanitized["window_mode"].(string); ok && wm != "" {
		s.mu.Lock()
		s.lastWindowMode = wm
		s.mu.Unlock()
	}
	s.recordDiagnostic(sanitized)
}

func (s *MayhemRecognizerSupervisor) handleSubprocessMetrics(ev MayhemRecognizerMetricsEvent, decision MayhemRecognizerMatchDecision, windowMode string) {
	diagDrops, stdoutDrops := s.limiter.snapshotDrops()
	if windowMode == "" {
		windowMode = MayhemWindowModeUnknown
	}
	s.recordDiagnostic(map[string]any{
		"event":                "mayhem_recognizer_metrics",
		"game_id_hash":         decision.GameIDHash,
		"champion_id":          decision.ChampionID,
		"window_mode":          windowMode,
		"window_ms":            ev.WindowMs,
		"capture_p50_ms":       ev.CaptureP50Ms,
		"capture_p95_ms":       ev.CaptureP95Ms,
		"recognize_p50_ms":     ev.RecognizeP50Ms,
		"recognize_p95_ms":     ev.RecognizeP95Ms,
		"hits_icon":            ev.Hits.Icon,
		"hits_cache":           ev.Hits.Cache,
		"hits_ocr":             ev.Hits.OCR,
		"hits_unknown":         ev.Hits.Unknown,
		"black_frames":         ev.BlackFrames,
		"cpu_pct":              ev.CPUPct,
		"working_set_mb":       ev.WorkingSetMB,
		"throttled_count":      ev.ThrottledCount,
		"dropped_diag_count":   diagDrops,
		"dropped_stdout_lines": stdoutDrops,
	})
}

func (s *MayhemRecognizerSupervisor) handleSubprocessTitleCache(ev MayhemRecognizerTitleCacheEvent) {
	s.titleCacheWriteMu.Lock()
	defer s.titleCacheWriteMu.Unlock()

	if !s.titleCacheLoaded {
		s.loadTitleCacheLocked()
	}
	// 过滤掉斗魂竞技场（ID < 1000）的脏条目，防止子进程异常数据写入持久化缓存。
	filtered := make([]MayhemTitleCacheEntry, 0, len(ev.Entries))
	for _, entry := range ev.Entries {
		if entry.AugmentID >= mayhemMinAugmentID {
			filtered = append(filtered, entry)
		}
	}
	if !ev.Replace && len(filtered) == 0 {
		return
	}
	s.titleCache.ImportEntries(filtered, ev.Replace)
	s.persistTitleCacheLocked()
}

func (s *MayhemRecognizerSupervisor) persistTitleCacheLocked() {
	if s.app == nil || s.app.storage == nil {
		return
	}
	raw, err := marshalBoundedMayhemTitleCache(s.titleCache)
	if err != nil {
		return
	}
	// 全文件唯一落盘调用点，与 backend/quality_test.go privacyStoreWriteCallPins 精确对齐。
	if err := writeLocalStoreFile(s.app.storage, mayhemTitleCacheFileName, raw); err != nil {
		s.recordDiagnostic(map[string]any{
			"event":  "mayhem_title_cache_persist_failed",
			"reason": safeDiagnosticReason(err),
		})
	}
}

func (s *MayhemRecognizerSupervisor) ensureTitleCacheLoaded() {
	s.titleCacheWriteMu.Lock()
	defer s.titleCacheWriteMu.Unlock()
	if !s.titleCacheLoaded {
		s.loadTitleCacheLocked()
	}
}

func (s *MayhemRecognizerSupervisor) loadTitleCacheLocked() {
	s.titleCacheLoaded = true
	if s.app == nil || s.app.storage == nil {
		return
	}
	raw, err := readLocalStoreFile(s.app.storage, mayhemTitleCacheFileName)
	if err != nil || len(raw) == 0 {
		return
	}
	// 检测历史磁盘缓存中是否存在 ID < 1000 的斗魂竞技场脏条目；
	// UnmarshalJSON -> ImportEntries 会自动过滤丢弃脏条目，发现脏条目时立即重写清洗磁盘文件。
	hasLegacyDirty := false
	if len(raw) <= MayhemTitleCacheMaxBytes {
		var payload struct {
			Entries []MayhemTitleCacheEntry `json:"entries"`
		}
		if json.Unmarshal(raw, &payload) == nil {
			for _, e := range payload.Entries {
				if e.AugmentID < mayhemMinAugmentID {
					hasLegacyDirty = true
					break
				}
			}
		}
	}
	if err := s.titleCache.UnmarshalJSON(raw); err == nil && hasLegacyDirty {
		s.persistTitleCacheLocked()
	}
}

// marshalBoundedMayhemTitleCache 序列化标题指纹缓存并保证字节数严格 ≤ 128 KiB（超限时淘汰最旧条目）。
func marshalBoundedMayhemTitleCache(cache *MayhemTitleCache) ([]byte, error) {
	if cache == nil {
		return nil, errors.New("nil title cache")
	}
	if raw, err := cache.MarshalJSON(); err == nil {
		return raw, nil
	}
	entries := cache.ExportEntries()
	for len(entries) > 0 {
		drop := len(entries) / 8
		if drop < 1 {
			drop = 1
		}
		entries = entries[drop:]
		trimmed := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
		trimmed.ImportEntries(entries, true)
		if raw, err := trimmed.MarshalJSON(); err == nil {
			cache.ImportEntries(entries, true)
			return raw, nil
		}
	}
	cache.ImportEntries(nil, true)
	return cache.MarshalJSON()
}

// emitOverlayHideFallback 在 overlayEmit=true 时于停机/崩溃/退出路径补发恰好一次 Visible:false 隐藏兜底事件。
func (s *MayhemRecognizerSupervisor) emitOverlayHideFallback(
	inst *runningMayhemSubprocess,
	decision MayhemRecognizerMatchDecision,
	overlayEmit bool,
	settings MayhemRecognizerSettings,
	windowMode string,
) {
	if !overlayEmit || inst == nil {
		return
	}
	if !inst.finalHideEmitted.CompareAndSwap(false, true) {
		return
	}
	handler := currentMayhemInGameStateHandler()
	if handler == nil {
		return
	}
	if windowMode == "" {
		windowMode = MayhemWindowModeUnknown
	}
	handler(MayhemInGameStateUpdate{
		GameIDHash:  decision.GameIDHash,
		ChampionID:  decision.ChampionID,
		Patch:       decision.Patch,
		WindowMode:  windowMode,
		OverlayEmit: true,
		Settings:    settings,
		State: MayhemRecognizerStateEvent{
			Type:    MayhemMsgState,
			Visible: false,
			Trigger: MayhemTriggerDisappear,
		},
	})
}

func (s *MayhemRecognizerSupervisor) stopActiveProcess(reason string) {
	s.mu.Lock()
	inst := s.activeInst
	s.mu.Unlock()
	if inst == nil {
		return
	}
	// T11-2：先发 stop 并在有限宽限期内保留 activeInst，确保子进程临终刷出的 metrics/diag/title_cache 被完整消费。
	s.stopSpecificProcess(inst, reason)

	s.mu.Lock()
	if s.activeInst == inst {
		s.activeInst = nil
		s.lastPlayerLevel = 0
	}
	decision := s.activeDecision
	overlayEmit := s.overlayEmit
	settings := s.lastSettings
	windowMode := s.lastWindowMode
	s.mu.Unlock()

	s.emitOverlayHideFallback(inst, decision, overlayEmit, settings, windowMode)
	// T14：识别子进程停机代表离开对局、换局、关闭设置或应用退出，overlayEmit=true 时同步销毁局内叠加窗并清理缓存。
	if overlayEmit && s.app != nil {
		s.app.HideMayhemInGameOverlay(true)
	}
	s.recordLifecycleDiag("stop", reason, decision.GameIDHash, decision.ChampionID, nil)
}

func (s *MayhemRecognizerSupervisor) stopSpecificProcess(inst *runningMayhemSubprocess, reason string) {
	if inst == nil {
		return
	}
	inst.notifyStopping()

	if !inst.unhealthy.Load() {
		stopLine, err := EncodeMayhemRecognizerLine(MayhemRecognizerCommand{
			Cmd:    MayhemCmdStop,
			Reason: reason,
		})
		if err == nil {
			inst.requestStopWrite(stopLine)
		} else {
			inst.abortWriteQueue()
			inst.closeStdin()
		}
	} else {
		inst.abortWriteQueue()
		inst.closeStdin()
		inst.killProcess()
	}

	// 先在有限宽限期内等待子进程消费 stop、刷出临终指标并优雅退出；超时立即关闭管道、强杀并等待 Wait 回收。
	graceTimeout := s.cfg.StopGraceTimeout
	if inst.unhealthy.Load() {
		graceTimeout = 0
	}
	exited := false
	if graceTimeout > 0 {
		grace := time.NewTimer(graceTimeout)
		select {
		case <-inst.doneCh:
			grace.Stop()
			exited = true
		case <-grace.C:
		}
	} else {
		select {
		case <-inst.doneCh:
			exited = true
		default:
		}
	}

	if !exited {
		inst.abortWriteQueue()
		inst.closeStdin()
		inst.killProcess()

		killWait := time.NewTimer(2 * time.Second)
		select {
		case <-inst.doneCh:
		case <-killWait.C:
		}
		killWait.Stop()
	}

	// 确保专用 stdin 写协程也已彻底退出，避免任何 goroutine 泄漏。
	writerWait := time.NewTimer(500 * time.Millisecond)
	select {
	case <-inst.writerDoneCh:
	case <-writerWait.C:
	}
	writerWait.Stop()
}

func (s *MayhemRecognizerSupervisor) handleProcessExit(
	ev mayhemProcExitEvent,
	scheduleBackoff func(time.Duration),
	clearBackoff func(),
) {
	if ev.inst == nil {
		return
	}
	s.mu.Lock()
	if s.activeInst != ev.inst {
		s.mu.Unlock()
		return
	}
	s.activeInst = nil
	decision := s.activeDecision
	overlayEmit := s.overlayEmit
	settings := s.lastSettings
	windowMode := s.lastWindowMode
	s.mu.Unlock()

	writerWait := time.NewTimer(200 * time.Millisecond)
	select {
	case <-ev.inst.writerDoneCh:
	case <-writerWait.C:
	}
	writerWait.Stop()

	// T11-2：overlayEmit=true 时，子进程崩溃或意外退出同样回调一次 Visible:false 隐藏兜底。
	s.emitOverlayHideFallback(ev.inst, decision, overlayEmit, settings, windowMode)

	if ev.inst.stopRequested.Load() {
		clearBackoff()
		s.setState(MayhemRecognizerStateOff)
		return
	}

	// 若子进程曾稳定存活超过健康窗口且非 stdin 失活，清零之前的连续崩溃计数。
	if ev.inst.readyReceived.Load() && !ev.inst.unhealthy.Load() && s.cfg.Now().Sub(ev.inst.startedAt) >= s.cfg.HealthResetWindow {
		s.mu.Lock()
		s.restartCount = 0
		s.mu.Unlock()
	}

	exitErr := ev.err
	if ev.inst.unhealthy.Load() {
		if reason, _ := ev.inst.unhealthyReason.Load().(string); reason != "" {
			if exitErr != nil {
				exitErr = fmt.Errorf("%s: %w", reason, exitErr)
			} else {
				exitErr = errors.New(reason)
			}
		}
	}
	s.handleStartOrCrashFailure(decision, "crash", exitErr, scheduleBackoff)
}

func (s *MayhemRecognizerSupervisor) handleStartOrCrashFailure(
	decision MayhemRecognizerMatchDecision,
	action string,
	err error,
	scheduleBackoff func(time.Duration),
) {
	s.mu.Lock()
	s.restartCount++
	count := s.restartCount
	if count > s.cfg.MaxRestarts {
		s.state = MayhemRecognizerStateFailed
		s.exhaustedKey = decision.SessionKey
		s.mu.Unlock()
		s.recordLifecycleDiag("restart_exhausted", safeDiagnosticReason(err), decision.GameIDHash, decision.ChampionID, map[string]any{
			"restart_count": count,
			"max_restarts":  s.cfg.MaxRestarts,
		})
		return
	}
	delay := s.computeBackoffDelay(count)
	s.state = MayhemRecognizerStateBackoff
	s.mu.Unlock()

	s.recordLifecycleDiag(action, safeDiagnosticReason(err), decision.GameIDHash, decision.ChampionID, map[string]any{
		"restart_count": count,
		"max_restarts":  s.cfg.MaxRestarts,
		"backoff_ms":    delay.Milliseconds(),
	})
	scheduleBackoff(delay)
}

func (s *MayhemRecognizerSupervisor) computeBackoffDelay(attempt int) time.Duration {
	if attempt <= 1 {
		return s.cfg.BaseBackoff
	}
	delay := s.cfg.BaseBackoff
	for i := 1; i < attempt; i++ {
		if delay >= s.cfg.MaxBackoff/2 {
			return s.cfg.MaxBackoff
		}
		delay *= 2
	}
	if delay > s.cfg.MaxBackoff {
		return s.cfg.MaxBackoff
	}
	return delay
}

func (s *MayhemRecognizerSupervisor) pollLiveClientGameTick(ctx context.Context) {
	s.mu.RLock()
	inst := s.activeInst
	gameID := s.lastKnownGameID
	s.mu.RUnlock()
	if inst == nil || s.app == nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	raw, status, err := s.app.fetchLiveClientAllGameData(reqCtx)
	if err != nil || status != http.StatusOK || len(raw) == 0 {
		return
	}
	var payload struct {
		ActivePlayer struct {
			Level int `json:"level"`
		} `json:"activePlayer"`
		GameData struct {
			GameMode string  `json:"gameMode"`
			GameTime float64 `json:"gameTime"`
		} `json:"gameData"`
		Events struct {
			Events []struct {
				EventName string `json:"EventName"`
			} `json:"Events"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	for _, ev := range payload.Events.Events {
		if strings.EqualFold(strings.TrimSpace(ev.EventName), "GameEnd") {
			s.mu.Lock()
			s.liveGameEnded = true
			s.liveEndedGameID = gameID
			s.mu.Unlock()
			s.stopActiveProcess("live-game-end")
			s.setState(MayhemRecognizerStateOff)
			return
		}
	}
	gameTime := payload.GameData.GameTime
	if gameTime < 0 {
		gameTime = 0
	}
	level := payload.ActivePlayer.Level
	if level < 0 {
		level = 0
	}
	// R331 T13 返工：异步 HTTP 返回后加锁校验实例与局号归属，换局或停机后的迟到响应直接丢弃且不再下发 GameTick。
	s.mu.Lock()
	sameGame := s.activeInst == inst && s.lastKnownGameID == gameID
	if sameGame && level > 0 {
		s.lastPlayerLevel = level
	}
	s.mu.Unlock()
	if !sameGame {
		return
	}
	if err := inst.enqueueCommand(MayhemRecognizerCommand{
		Cmd:         MayhemCmdGameTick,
		GameTimeSec: gameTime,
		Level:       level,
		GameMode:    strings.TrimSpace(payload.GameData.GameMode),
	}); errors.Is(err, errMayhemStdinQueueFull) {
		s.markSubprocessStdinUnhealthy(inst, "stdin-queue-full")
	}
}

func (s *MayhemRecognizerSupervisor) evaluateMatchDefault(ctx context.Context) MayhemRecognizerMatchDecision {
	if s.app == nil {
		return MayhemRecognizerMatchDecision{ShouldRun: false, Reason: "no-app"}
	}
	uiSettings := s.app.mayhemAssistSettings()
	recSettings := MayhemRecognizerSettings{
		AugmentCards:   uiSettings.Effective("augmentCards"),
		RecommendBadge: uiSettings.Effective("recommendBadge"),
		StyleFitHint:   uiSettings.Effective("styleFitHint"),
	}
	if !recSettings.AugmentCards {
		return MayhemRecognizerMatchDecision{
			ShouldRun: false,
			Reason:    "settings-disabled",
			Settings:  recSettings,
		}
	}

	s.app.gameplayFlow.mu.Lock()
	phase := strings.TrimSpace(s.app.gameplayFlow.phase)
	flowClient := s.app.gameplayFlow.client
	s.app.gameplayFlow.mu.Unlock()

	client, _, clientErr := s.app.gameplayClient()
	if clientErr != nil || client == nil {
		// LCU 断连兜底：若此前已在海斗对局运行中且游戏进程仍存活、未收到 GameEnd，则保持运行；游戏退出立即停机。
		s.mu.RLock()
		prev := s.activeDecision
		wasActive := s.activeInst != nil
		liveEnded := s.liveGameEnded && s.liveEndedGameID == prev.GameID
		s.mu.RUnlock()
		if wasActive && !liveEnded {
			if running, err := mayhemGameProcessRunningFn(); err == nil && running {
				prev.Settings = recSettings
				return prev
			}
			return MayhemRecognizerMatchDecision{ShouldRun: false, Reason: "game-exited", Settings: recSettings}
		}
		return MayhemRecognizerMatchDecision{ShouldRun: false, Reason: "client-disconnected", Settings: recSettings}
	}

	// 仅在真正进入游戏画面后（InProgress / Reconnect）启动识别子进程；选人、大厅、结算一律不启动。
	if flowClient != client || (phase != "InProgress" && phase != "Reconnect") {
		return MayhemRecognizerMatchDecision{
			ShouldRun: false,
			Reason:    "phase-" + strings.ToLower(firstNonEmpty(phase, "none")),
			Settings:  recSettings,
		}
	}

	confirmed, gameID, champID := s.confirmMayhemSession(ctx, client, phase)
	if !confirmed {
		return MayhemRecognizerMatchDecision{
			ShouldRun: false,
			Reason:    "not-mayhem",
			Settings:  recSettings,
		}
	}

	s.mu.RLock()
	liveEnded := s.liveGameEnded && s.liveEndedGameID == gameID
	s.mu.RUnlock()
	if liveEnded {
		return MayhemRecognizerMatchDecision{
			ShouldRun: false,
			Reason:    "live-game-end",
			Settings:  recSettings,
		}
	}

	patch := strings.TrimSpace(client.cachedGameVersion())
	if patch == "" {
		s.app.mu.RLock()
		patch = strings.TrimSpace(s.app.assetClientVersion)
		s.app.mu.RUnlock()
	}

	windowMode := MayhemWindowModeUnknown
	var (
		dpiScale      float64
		foreground    *bool
		gameRect      *MayhemWindowRect
		clientRectDip *MayhemWindowRect
	)
	if win, ok := ProbeLeagueGameWindow(); ok && win.Found {
		if win.WindowMode != "" {
			windowMode = win.WindowMode
		}
		if validMayhemDPIScale(win.ScaleFactor) {
			dpiScale = win.ScaleFactor
		}
		fg := win.Visible && !win.Minimized && win.Foreground
		foreground = &fg
		if win.ClientRect.Valid() {
			r := win.ClientRect
			gameRect = &r
		}
		if win.ClientRectDip.Valid() {
			d := win.ClientRectDip
			clientRectDip = &d
		}
	}

	sessionKey := fmt.Sprintf("game:%d", gameID)
	if gameID <= 0 {
		sessionKey = fmt.Sprintf("client:%p:phase:%s", client, phase)
	}
	return MayhemRecognizerMatchDecision{
		ShouldRun:     true,
		Reason:        "mayhem-in-progress",
		GameID:        gameID,
		GameIDHash:    diagnosticGameIDHash(gameID),
		ChampionID:    champID,
		Patch:         patch,
		Settings:      recSettings,
		WindowMode:    windowMode,
		DPIScale:      dpiScale,
		Foreground:    foreground,
		GameRect:      gameRect,
		ClientRectDip: clientRectDip,
		SessionKey:    sessionKey,
	}
}

func (s *MayhemRecognizerSupervisor) confirmMayhemSession(ctx context.Context, client *LCUClient, phase string) (confirmed bool, gameID int64, champID int) {
	now := s.cfg.Now()
	s.flowCacheMu.Lock()
	cached := s.flowCache
	if cached.client == client && cached.phase == phase && !cached.checkedAt.IsZero() && now.Sub(cached.checkedAt) < defaultMayhemSupervisorSessionCacheTTL {
		s.flowCacheMu.Unlock()
		return cached.confirmed, cached.gameID, cached.championID
	}
	s.flowCacheMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	var flow lcuGameflowSession
	if err := client.RequestJSON(reqCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
		return false, 0, 0
	}
	isMayhem := isConfirmedMayhemAutoMatch(flow, 0)
	current, _ := s.app.currentMayhemAccountKey()
	selfChamp := int(mayhemGameflowSelfChampion(flow, current))

	s.flowCacheMu.Lock()
	s.flowCache = mayhemFlowCacheEntry{
		client:     client,
		phase:      phase,
		checkedAt:  now,
		confirmed:  isMayhem,
		gameID:     flow.GameData.GameID,
		championID: selfChamp,
	}
	s.flowCacheMu.Unlock()

	if isMayhem {
		s.mu.Lock()
		if s.liveEndedGameID != flow.GameData.GameID {
			s.liveGameEnded = false
		}
		s.mu.Unlock()
	}
	return isMayhem, flow.GameData.GameID, selfChamp
}

// buildMemoryCatalog 在内存中组装海克斯词典与 16x16 图标向量（内置包为主，LCU 新版条目为补充，零临时文件）。
func (s *MayhemRecognizerSupervisor) buildMemoryCatalog(ctx context.Context) []MayhemCatalogEntry {
	var client *LCUClient
	if s.app != nil {
		client, _, _ = s.app.gameplayClient()
	}

	s.catalogMu.Lock()
	if len(s.catalogEntries) > 0 && s.catalogClient == client {
		out := cloneMayhemCatalogEntries(s.catalogEntries)
		s.catalogMu.Unlock()
		return out
	}
	s.catalogMu.Unlock()

	entries := BuildBundledMayhemCatalog()

	// 若 LCU 已连接，仅补充海斗命名空间（ID >= 1000）的新增或缺失图标向量条目，过滤斗魂竞技场旧条目避免同名冲突与配额耗尽。
	if client != nil {
		if lcuAugs, err := loadGameplayAugmentsFromClient(client); err == nil && len(lcuAugs) > 0 {
			iconDeadline := time.Now().Add(2500 * time.Millisecond)
			entries = mergeLCUMayhemCatalog(
				entries,
				lcuAugs,
				defaultMayhemSupervisorMaxLCUIconFetch,
				func(primary, fallback string) ([]byte, bool) {
					if !time.Now().Before(iconDeadline) || ctx.Err() != nil {
						return nil, false
					}
					return fetchMayhemIconVecFromLCU(client, primary, fallback)
				},
			)
		}
	}

	s.catalogMu.Lock()
	s.catalogClient = client
	s.catalogEntries = cloneMayhemCatalogEntries(entries)
	s.catalogMu.Unlock()
	return entries
}

// mergeLCUMayhemCatalog 将 LCU cherry-augments 合并到内置海斗词典：
//  1. 严格过滤 ID < 1000 的斗魂竞技场（Arena）旧海克斯，防止制造同名冲突及吃光图标配额；
//  2. 分两轮在 maxIconFetch 配额内拉取图标向量：第 1 轮优先补齐内置海斗词典已收录但缺图标的条目（如 3081 命运之武器），
//     第 2 轮再为 LCU 新增海斗条目拉取图标，避免冷门/活动新条目抢光配额导致在池卡缺图。
func mergeLCUMayhemCatalog(
	bundled []MayhemCatalogEntry,
	lcuAugs []gameplayAugment,
	maxIconFetch int,
	fetchIcon func(primary, fallback string) ([]byte, bool),
) []MayhemCatalogEntry {
	entries := cloneMayhemCatalogEntries(bundled)
	indexByID := make(map[int64]int, len(entries))
	for i, e := range entries {
		indexByID[e.ID] = i
	}
	fetchedIcons := 0

	// 第 1 轮：先更新内置已收录条目的缺失稀有度与缺失图标向量。
	newAugs := make([]gameplayAugment, 0, len(lcuAugs))
	for _, aug := range lcuAugs {
		// 海斗海克斯 ID 全部 >= 1000；ID < 1000 属于斗魂竞技场，存在大量同名同图双胞胎，严禁混入；
		// 同时过滤名称命中属性锻造器/碎片的非海克斯条目，防止 LCU 资源更新污染词典。
		if aug.ID < mayhemMinAugmentID || strings.TrimSpace(aug.Name) == "" || IsMayhemForgeTitleText(aug.Name) {
			continue
		}
		idx, exists := indexByID[aug.ID]
		if !exists {
			newAugs = append(newAugs, aug)
			continue
		}
		if entries[idx].Rarity == MayhemRarityUnknown {
			if norm := NormalizeMayhemRarity(aug.Rarity); norm != MayhemRarityUnknown {
				entries[idx].Rarity = norm
			}
		}
		if entries[idx].IconKey == "" {
			if ik := normalizeMayhemIconKey(aug.IconPath); ik != "" {
				entries[idx].IconKey = ik
			} else if ik := normalizeMayhemIconKey(aug.FallbackIconPath); ik != "" {
				entries[idx].IconKey = ik
			}
		}
		if len(entries[idx].IconVec) == 0 && fetchIcon != nil && fetchedIcons < maxIconFetch {
			if vec, ok := fetchIcon(aug.IconPath, aug.FallbackIconPath); ok {
				entries[idx].IconVec = vec
				fetchedIcons++
			}
		}
	}

	// 第 2 轮：追加 LCU 新增海斗条目，并在剩余配额内拉取图标。
	for _, aug := range newAugs {
		if _, exists := indexByID[aug.ID]; exists {
			continue
		}
		iconKey := normalizeMayhemIconKey(aug.IconPath)
		if iconKey == "" {
			iconKey = normalizeMayhemIconKey(aug.FallbackIconPath)
		}
		entry := MayhemCatalogEntry{
			ID:      aug.ID,
			Name:    strings.TrimSpace(aug.Name),
			Rarity:  NormalizeMayhemRarity(aug.Rarity),
			IconKey: iconKey,
		}
		if fetchIcon != nil && fetchedIcons < maxIconFetch {
			if vec, ok := fetchIcon(aug.IconPath, aug.FallbackIconPath); ok {
				entry.IconVec = vec
				fetchedIcons++
			}
		}
		// 若 LCU 新增条目有图标而内置海斗词典存在 16 位哈希键缺图条目（如 3081），
		// 不应仅因 LCU 路径 basename 与 OPGG 哈希键文本不同就跳过复核；用 lcu: 前缀标记来源空间以供精确判断。
		if len(entry.IconVec) > 0 && entry.IconKey != "" && !strings.HasPrefix(entry.IconKey, "bundled:") {
			entry.IconKey = "lcu:" + entry.IconKey
		}
		indexByID[aug.ID] = len(entries)
		entries = append(entries, entry)
	}
	return entries
}

func cloneMayhemCatalogEntries(src []MayhemCatalogEntry) []MayhemCatalogEntry {
	out := make([]MayhemCatalogEntry, len(src))
	for i, e := range src {
		out[i] = e
		if len(e.IconVec) > 0 {
			out[i].IconVec = append([]byte(nil), e.IconVec...)
		}
	}
	return out
}

func fetchMayhemIconVecFromLCU(client *LCUClient, primary, fallback string) ([]byte, bool) {
	if client == nil {
		return nil, false
	}
	for _, assetPath := range []string{primary, fallback} {
		assetPath = sanitizeAssetPath(assetPath)
		if assetPath == "" {
			continue
		}
		raw, err := client.GetBytes(assetPath)
		if err != nil || len(raw) == 0 || len(raw) > 2<<20 {
			continue
		}
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		vec := ExtractMayhemIconVectorFromImage(img)
		return append([]byte(nil), vec[:]...), true
	}
	return nil, false
}

func (s *MayhemRecognizerSupervisor) recordDroppedStdoutLine(reason string) {
	shouldLog, total := s.limiter.recordDroppedStdoutLine(s.cfg.Now())
	if !shouldLog {
		return
	}
	s.recordDiagnostic(map[string]any{
		"event":         "mayhem_recognizer_protocol_error",
		"direction":     "stdout",
		"reason":        reason,
		"dropped_lines": total,
	})
}

func (s *MayhemRecognizerSupervisor) recordLifecycleDiag(action, reason, gameIDHash string, championID int, extra map[string]any) {
	ev := map[string]any{
		"event":        "mayhem_recognizer_lifecycle",
		"action":       action,
		"reason":       truncateMayhemDiagString(reason),
		"game_id_hash": gameIDHash,
		"champion_id":  championID,
	}
	for k, v := range extra {
		ev[k] = v
	}
	s.recordDiagnostic(ev)
}

func (s *MayhemRecognizerSupervisor) recordDiagnostic(event map[string]any) {
	if s.app == nil || len(event) == 0 {
		return
	}
	s.app.recordDiagnostic(event)
}

// sanitizeMayhemDiagPayload 强拦截任何敏感标识与像素大字段，确保 D12 日志定长脱敏。
func sanitizeMayhemDiagPayload(src map[string]any) (map[string]any, bool) {
	if src == nil {
		return map[string]any{}, true
	}
	if findForbiddenMayhemDiagKey(src) != "" {
		return nil, false
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		lk := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(k, "_", ""), "-", ""))
		if strings.Contains(lk, "pixel") || strings.Contains(lk, "bitmap") || strings.Contains(lk, "image") ||
			strings.Contains(lk, "png") || strings.Contains(lk, "bgra") || strings.Contains(lk, "rgba") ||
			strings.Contains(lk, "rawbytes") || strings.Contains(lk, "framedata") {
			return nil, false
		}
		if k == "slots" {
			out[k] = sanitizeMayhemDiagSlots(v)
			continue
		}
		switch val := v.(type) {
		case string:
			out[k] = truncateMayhemDiagString(val)
		case float64, int, int64, bool:
			out[k] = val
		}
	}
	return out, true
}

func sanitizeMayhemDiagSlots(raw any) []map[string]any {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	limit := len(list)
	if limit > 4 {
		limit = 4
	}
	out := make([]map[string]any, 0, limit)
	for i := 0; i < limit; i++ {
		m, ok := list[i].(map[string]any)
		if !ok {
			continue
		}
		item := map[string]any{
			"slot":            int64FromAny(m["slot"]),
			"method":          truncateMayhemDiagString(fmt.Sprint(m["method"])),
			"augment_id":      int64FromAny(m["augment_id"]),
			"elapsed_ms":      int64FromAny(m["elapsed_ms"]),
			"tooltip_blocked": m["tooltip_blocked"] == true,
		}
		if conf, ok := m["confidence"].(float64); ok {
			item["confidence"] = conf
		}
		out = append(out, item)
	}
	return out
}

func truncateMayhemDiagString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= defaultMayhemSupervisorMaxDiagStringBytes {
		return s
	}
	return s[:defaultMayhemSupervisorMaxDiagStringBytes]
}

// osMayhemRecognizerProcess 封装真实的 loot-service.exe --mayhem-recognizer 子进程。
type osMayhemRecognizerProcess struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	jobCleanup func()
	waitOnce   sync.Once
	waitErr    error
}

func (p *osMayhemRecognizerProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *osMayhemRecognizerProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *osMayhemRecognizerProcess) Kill() error {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}
func (p *osMayhemRecognizerProcess) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}
func (p *osMayhemRecognizerProcess) Wait() error {
	p.waitOnce.Do(func() {
		if p.cmd != nil {
			p.waitErr = p.cmd.Wait()
		}
		if p.jobCleanup != nil {
			p.jobCleanup()
			p.jobCleanup = nil
		}
	})
	return p.waitErr
}

func (s *MayhemRecognizerSupervisor) startNativeSubprocess(_ context.Context) (MayhemRecognizerProcess, error) {
	exePath, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// 不使用 CommandContext 直接粗暴杀进程，而是由监管器先发 stop 优雅退出再超时 Kill + Wait，确保指标与资源有序清理。
	cmd := exec.Command(exePath, "--mayhem-recognizer")
	configureMayhemSubprocessCmd(cmd)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, err
	}
	jobCleanup, _ := attachMayhemSubprocessJob(cmd.Process.Pid)
	return &osMayhemRecognizerProcess{
		cmd:        cmd,
		stdin:      stdinPipe,
		stdout:     stdoutPipe,
		jobCleanup: jobCleanup,
	}, nil
}

// startMayhemRecognizerSupervisor 在主后端初始化并启动海斗识别监管器，同时注册 runtime-state 实时状态提供者。
func (a *app) startMayhemRecognizerSupervisor(ctx context.Context) {
	if a == nil {
		return
	}
	overlayEnabled, source := mayhemInGameOverlayConfig()
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{OverlayEmit: overlayEnabled})
	sup.overlayEmitSource = source
	a.mayhemRecognizer = sup
	a.configureMayhemInGameOverlay(overlayEnabled)
	sup.recordLifecycleDiag("configure_overlay", "ok", "", 0, map[string]any{
		"overlay_emit":        overlayEnabled,
		"overlay_emit_source": source,
	})
	RegisterMayhemRuntimeStatusProvider(func(target *app) (string, string) {
		if target == nil || target.mayhemRecognizer == nil {
			return "", ""
		}
		return target.mayhemRecognizer.RecognizerState(), target.mayhemRecognizer.OverlayMode()
	})
	sup.Start(ctx)
}

// stopMayhemRecognizerSupervisor 同步停止并回收海斗识别子进程（用于应用退出或服务关闭）。
func (a *app) stopMayhemRecognizerSupervisor(reason string) {
	if a == nil || a.mayhemRecognizer == nil {
		return
	}
	a.mayhemRecognizer.Stop(reason)
	a.configureMayhemInGameOverlay(false)
}

// notifyMayhemRecognizerSync 在设置开关变更后即时唤醒监管器，无需修改 ui_preferences.go。
func (a *app) notifyMayhemRecognizerSync() {
	if a == nil || a.mayhemRecognizer == nil {
		return
	}
	a.mayhemRecognizer.TriggerSync()
}

// handleUIPreferencesWithMayhemSync 包装 POST /api/ui-preferences，在保存完成后立即同步海斗识别子进程启停状态。
func (a *app) handleUIPreferencesWithMayhemSync(w http.ResponseWriter, r *http.Request) {
	a.handleUIPreferences(w, r)
	a.notifyMayhemRecognizerSync()
}
