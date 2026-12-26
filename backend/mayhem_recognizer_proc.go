package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// R325 W3 T11：识别子进程模式入口与主循环（loot-service.exe --mayhem-recognizer）。
// 遵循 W3-contracts.md M1–M5：
// - 复用单一后端二进制入口，不初始化 localStore/奖池/HTTP 服务，子进程零写盘；
// - stdin/stdout 严格使用 ≤256 KiB UTF-8 JSONL，超长/畸形行丢弃不崩溃；
// - 收到 stop 或 stdin EOF（父进程退出/崩溃）时立即干净退出，防止孤儿进程。

// 包级注册 --mayhem-recognizer，避免修改 main() 中受 riot_key_test.go 守卫保护的前缀，且不引入 init()。
var mayhemRecognizerFlag = flag.Bool("mayhem-recognizer", false, "run as isolated mayhem augment recognizer subprocess")

const (
	defaultMayhemProcMetricsInterval  = 60 * time.Second
	defaultMayhemProcErrorLogInterval = 10 * time.Second

	// R327 T32 / R328 T40 / R329 T59：子进程默认有效采样节拍与保护参数：
	// - Idle 保持 180ms 并校准占空比退避（4.5x / 上限 220ms），使 2.8K 顶带截屏（~35ms）不再被永久锁在 400ms；
	// - 收起挂起后 20s 窗口启用 100ms 顶带快检并跳过占空比退避，压低收起重展延迟至 ≤250ms；
	// - Active 与顶带命中热跟拍窗口统一采用 55ms 短间隔，流光散去后单帧命中门禁。
	defaultMayhemProcIdlePollInterval          = 180 * time.Millisecond
	defaultMayhemProcSuspendedIdlePollInterval = 100 * time.Millisecond
	defaultMayhemProcActivePollInterval        = 55 * time.Millisecond
	defaultMayhemProcMinPollDelay              = 10 * time.Millisecond
	defaultMayhemProcNoWindowPollDelay         = 300 * time.Millisecond
	defaultMayhemProcMaxIdleBackoff            = 220 * time.Millisecond
	defaultMayhemProcSlowCaptureMs             = 25.0
	defaultMayhemProcSlowCaptureStreak         = 3
	defaultMayhemProcIdleDutyMultiplier        = 4.5

	// R329 T59：顶带命中热跟拍窗口（流光期门禁未通过时切 55ms 单次完整带跟拍，连续 2 帧未命中即退出防 CPU 上涨）。
	defaultMayhemProcHotFollowWindow    = 850 * time.Millisecond
	defaultMayhemProcHotFollowMaxFrames = 15
	defaultMayhemProcHotFollowMaxMisses = 2
	defaultMayhemProcHotFollowCooldown  = 1500 * time.Millisecond

	// R329 T59：黑屏保护分级阈值（15–29 帧用 400ms，≥30 帧才到 1000ms），避免开局加载 10–11 帧黑屏误入 1s 休眠。
	defaultMayhemProcBlackMildPauseCount    = 15
	defaultMayhemProcBlackMildPauseInterval = 400 * time.Millisecond
	defaultMayhemProcBlackHeavyPauseCount   = 30

	// R329 T59：WinRT 中文 OCR 真预热内存样本尺寸（128×48 白底黑字 4 个标准汉字点阵笔画）。
	mayhemOCRWarmupWidth  = 128
	mayhemOCRWarmupHeight = 48
)

// defaultMayhemProcEngineConfig 构造子进程默认状态机配置，在不改动引擎默认值的前提下启用 T32/T40/T59 生产节拍与分级黑屏保护。
func defaultMayhemProcEngineConfig() MayhemEngineConfig {
	cfg := DefaultMayhemEngineConfig()
	cfg.IdlePollInterval = defaultMayhemProcIdlePollInterval
	cfg.SuspendedIdlePollInterval = defaultMayhemProcSuspendedIdlePollInterval
	cfg.ActivePollInterval = defaultMayhemProcActivePollInterval
	cfg.BlackFramePauseCount = defaultMayhemProcBlackMildPauseCount
	cfg.BlackFrameMildPauseInterval = defaultMayhemProcBlackMildPauseInterval
	cfg.BlackFrameHeavyPauseCount = defaultMayhemProcBlackHeavyPauseCount
	cfg.StrongSignalFastEnter = true
	return cfg
}

// buildMayhemOCRWarmupBGRA 生成 128×48 白底黑字高对比中文笔画点阵（中/王/日/大）的 BGRA 内存图像，
// 供进局异步预热 WinRT OCR 真正加载中文识别权重，消除纯黑空图短路导致首轮首槽 70ms 冷启动延迟。
func buildMayhemOCRWarmupBGRA() ([]byte, int, int) {
	const w, h = mayhemOCRWarmupWidth, mayhemOCRWarmupHeight
	bgra := make([]byte, w*h*4)
	for i := 0; i < len(bgra); i += 4 {
		bgra[i+0] = 255
		bgra[i+1] = 255
		bgra[i+2] = 255
		bgra[i+3] = 255
	}
	fillRect := func(x0, y0, x1, y1 int) {
		if x0 < 0 {
			x0 = 0
		}
		if y0 < 0 {
			y0 = 0
		}
		if x1 > w {
			x1 = w
		}
		if y1 > h {
			y1 = h
		}
		for y := y0; y < y1; y++ {
			rowOff := y * w * 4
			for x := x0; x < x1; x++ {
				off := rowOff + x*4
				bgra[off+0] = 16
				bgra[off+1] = 16
				bgra[off+2] = 16
				bgra[off+3] = 255
			}
		}
	}
	// 字 1：「中」（x=12..32, y=10..38）
	fillRect(21, 10, 24, 38) // 中竖
	fillRect(13, 16, 32, 19) // 口上横
	fillRect(13, 27, 32, 30) // 口下横
	fillRect(13, 16, 16, 30) // 口左竖
	fillRect(29, 16, 32, 30) // 口右竖

	// 字 2：「王」（x=40..60, y=10..38）
	fillRect(41, 12, 60, 15) // 上横
	fillRect(43, 22, 58, 25) // 中横
	fillRect(40, 33, 61, 36) // 下横
	fillRect(49, 12, 52, 36) // 中竖

	// 字 3：「日」（x=68..88, y=10..38）
	fillRect(70, 12, 86, 15) // 上横
	fillRect(70, 22, 86, 25) // 中横
	fillRect(70, 33, 86, 36) // 下横
	fillRect(70, 12, 73, 36) // 左竖
	fillRect(83, 12, 86, 36) // 右竖

	// 字 4：「大」（x=96..118, y=10..38）
	fillRect(97, 19, 117, 22) // 横
	fillRect(106, 10, 109, 25)
	for step := 0; step < 13; step++ {
		y := 24 + step
		lx := 106 - step*9/12
		rx := 107 + step*9/12
		fillRect(lx-1, y, lx+2, y+2) // 撇
		fillRect(rx-1, y, rx+2, y+2) // 捺
	}
	return bgra, w, h
}

// mayhemPollPacerOpts 封装单帧节拍计算所需的完整上下文（含热跟拍、降频禁入与收起快检跳过退避标记）。
type mayhemPollPacerOpts struct {
	target           time.Duration
	frameElapsed     time.Duration
	phase            MayhemRecognizerPhase
	captureMs        float64
	captured         bool
	windowFound      bool
	now              time.Time
	activeTarget     time.Duration
	probeHit         bool
	probeCardCount   int
	skipIdleBackoff  bool
	disableHotFollow bool
}

// mayhemPollPacer 根据目标节拍、本帧实际耗时、顶带热跟拍与 Idle 期抓帧占空比计算下一帧等待时间：
// - 扣除本帧截屏+识别耗时，使 Active/热跟拍有效周期贴近目标值（约 55ms）；
// - Idle 顶带命中疑似卡框时开启有界热跟拍窗口（≤850ms / 15 帧，连丢 2 帧即退），彻底消除流光期 400ms 踏空；
// - 无三选一时若窗口未就绪或连续慢抓帧，自动温和放宽 Idle 周期（最高 220ms）压低 CPU 占空比，收起 20s 窗口跳过退避；
// - 下限保底 10ms（或极小测试目标值）防止抓帧超预算时进入忙等打满 CPU。
type mayhemPollPacer struct {
	slowCaptureStreak      int
	hotFollowActive        bool
	hotFollowUntil         time.Time
	hotFollowFramesLeft    int
	hotFollowMissStreak    int
	hotFollowCardCount     int
	hotFollowCooldownUntil time.Time
	lastEffectiveTarget    time.Duration
}

func (p *mayhemPollPacer) clearHotFollow(clearCooldown bool) {
	p.hotFollowActive = false
	p.hotFollowUntil = time.Time{}
	p.hotFollowFramesLeft = 0
	p.hotFollowMissStreak = 0
	p.hotFollowCardCount = 0
	if clearCooldown {
		p.hotFollowCooldownUntil = time.Time{}
	}
}

func (p *mayhemPollPacer) nextDelay(
	target time.Duration,
	frameElapsed time.Duration,
	phase MayhemRecognizerPhase,
	captureMs float64,
	captured bool,
	windowFound bool,
) time.Duration {
	return p.nextDelayWithOptions(mayhemPollPacerOpts{
		target:       target,
		frameElapsed: frameElapsed,
		phase:        phase,
		captureMs:    captureMs,
		captured:     captured,
		windowFound:  windowFound,
	})
}

func (p *mayhemPollPacer) nextDelayWithOptions(opts mayhemPollPacerOpts) time.Duration {
	frameElapsed := opts.frameElapsed
	if frameElapsed < 0 {
		frameElapsed = 0
	}
	target := opts.target
	minDelay := defaultMayhemProcMinPollDelay
	if target > 0 && target < minDelay {
		minDelay = target
	}
	if target < minDelay {
		target = minDelay
	}

	effectiveTarget := target
	if opts.phase == MayhemPhaseIdle {
		if !opts.windowFound || !opts.captured {
			p.slowCaptureStreak = 0
			p.clearHotFollow(false)
			// 仅对生产级 Idle 节拍拉长未找到窗口/最小化时的空转间隔，不拖慢单测的短间隔配置。
			if target >= 50*time.Millisecond && effectiveTarget < defaultMayhemProcNoWindowPollDelay {
				effectiveTarget = defaultMayhemProcNoWindowPollDelay
			}
		} else {
			// 顶带命中热跟拍状态流转（黑屏保护、慢帧自保护降频与锻造器静默期间一律禁入热跟拍）。
			hotFollowDisabled := opts.disableHotFollow || target >= defaultMayhemProcBlackMildPauseInterval
			if hotFollowDisabled {
				p.clearHotFollow(false)
			} else if p.hotFollowActive {
				p.hotFollowFramesLeft--
				exhausted := p.hotFollowFramesLeft <= 0 ||
					(!p.hotFollowUntil.IsZero() && !opts.now.IsZero() && !opts.now.Before(p.hotFollowUntil))
				if opts.probeHit {
					p.hotFollowMissStreak = 0
					if opts.probeCardCount == 4 {
						p.hotFollowCardCount = 4
					} else if p.hotFollowCardCount == 0 && opts.probeCardCount == 3 {
						p.hotFollowCardCount = 3
					}
				} else {
					p.hotFollowMissStreak++
				}
				if exhausted {
					// 帧数或时间窗口耗尽退出一律写入冷却，避免末帧恰逢单帧 miss 时清冷却绕过保护。
					p.clearHotFollow(false)
					if !opts.now.IsZero() {
						p.hotFollowCooldownUntil = opts.now.Add(defaultMayhemProcHotFollowCooldown)
					}
				} else if !opts.probeHit && p.hotFollowMissStreak >= defaultMayhemProcHotFollowMaxMisses {
					// 仅窗口未耗尽且连续丢失 MaxMisses 帧提前退出时清冷却。
					p.clearHotFollow(true)
				}
			} else if opts.probeHit {
				inCooldown := !p.hotFollowCooldownUntil.IsZero() && !opts.now.IsZero() && opts.now.Before(p.hotFollowCooldownUntil)
				if !inCooldown {
					p.hotFollowActive = true
					if !opts.now.IsZero() {
						p.hotFollowUntil = opts.now.Add(defaultMayhemProcHotFollowWindow)
					}
					p.hotFollowFramesLeft = defaultMayhemProcHotFollowMaxFrames
					p.hotFollowMissStreak = 0
					p.hotFollowCardCount = opts.probeCardCount
					p.slowCaptureStreak = 0
				}
			} else {
				p.hotFollowCooldownUntil = time.Time{}
			}

			if p.hotFollowActive {
				p.slowCaptureStreak = 0
				hotTarget := opts.activeTarget
				if hotTarget <= 0 {
					hotTarget = defaultMayhemProcActivePollInterval
				}
				if hotTarget < effectiveTarget {
					effectiveTarget = hotTarget
				}
			} else if opts.skipIdleBackoff {
				// 收起后 20s 快检窗口（SuspendedIdlePollInterval）内跳过占空比退避，维持 ≤100ms 采样。
				p.slowCaptureStreak = 0
			} else {
				if opts.captureMs >= defaultMayhemProcSlowCaptureMs {
					p.slowCaptureStreak++
				} else {
					p.slowCaptureStreak = 0
				}
				if p.slowCaptureStreak >= defaultMayhemProcSlowCaptureStreak && target >= 50*time.Millisecond {
					dutyTarget := time.Duration(opts.captureMs * defaultMayhemProcIdleDutyMultiplier * float64(time.Millisecond))
					if dutyTarget > defaultMayhemProcMaxIdleBackoff {
						dutyTarget = defaultMayhemProcMaxIdleBackoff
					}
					if dutyTarget > effectiveTarget {
						effectiveTarget = dutyTarget
					}
				}
			}
		}
	} else {
		// 选卡出现/活跃期立即退出 Idle 占空比退避与热跟拍窗口，优先保障清旧与出新响应速度。
		p.slowCaptureStreak = 0
		p.clearHotFollow(true)
	}

	p.lastEffectiveTarget = effectiveTarget
	delay := effectiveTarget - frameElapsed
	if delay < minDelay {
		delay = minDelay
	}
	return delay
}

// MayhemRecognizerProcConfig 允许测试注入假截屏器、假 OCR、时钟与指标窗口间隔。
type MayhemRecognizerProcConfig struct {
	Capturer        MayhemFrameCapturer
	OCR             MayhemTitleOCR
	GeomCfg         *MayhemGeometryTable
	GateCfg         *MayhemGateConfig
	EngineCfg       *MayhemEngineConfig
	MetricsInterval time.Duration
	Now             func() time.Time
	PID             int

	// 仅包内单测注入：观测每帧扣时后传给定时器的真实等待时长，避免依赖脆弱的 time.Sleep 墙钟区间断言。
	onPollDelay func(phase MayhemRecognizerPhase, elapsed, delay time.Duration)
}

// MayhemWarmableTitleOCR 为支持进局异步预热的 OCR 可选扩展接口（仅 Windows WinRT OCR 实现）。
// WinRT Windows.Media.Ocr 首次 RecognizeAsync 会触发语言模型冷加载；进局时异步预热一次空图可避免首帧等待冷启动。
type MayhemWarmableTitleOCR interface {
	Warmup(ctx context.Context) error
}

const (
	mayhemOCRDefaultRecognizeTimeout = 220 * time.Millisecond
	mayhemOCRDefaultWarmupTimeout    = 2 * time.Second
)

var (
	errMayhemOCRClosed           = errors.New("winrt ocr closed")
	errMayhemOCRQueueTimeout     = errors.New("winrt ocr queue timeout")
	errMayhemOCRRecognizeTimeout = errors.New("winrt ocr recognize timeout")
	errMayhemOCRWarmupPreempted  = errors.New("winrt ocr warmup preempted")
	errMayhemOCRWarmupTimeout    = errors.New("winrt ocr warmup timeout")
)

type mayhemOCRWorkItem struct {
	bgra    []byte
	width   int
	height  int
	timeout time.Duration
	ctx     context.Context
	reply   chan mayhemOCRWorkResult
}

type mayhemOCRWorkResult struct {
	text string
	err  error
}

type mayhemOCRRunFunc func(ctx context.Context, stopCh <-chan struct{}, item mayhemOCRWorkItem) (string, error)

// mayhemOCRWorker 为单线程 COM/OCR worker 提供跨平台可测的优先级调度、抢占取消与快速关停队列：
// 1. 真实识别请求优先级严格高于预热：真实请求到来立即抢占取消正在执行的预热并丢弃队列中的预热；
// 2. stopCh 优先级最高：任何 select 选中请求后立即复核 stopCh，确保 stopCh 与 reqCh 同时就绪时绝不多处理一条请求；
// 3. Close() 关闭 stopCh 并取消当前在途任务的 ctx，确保在 StopGraceTimeout(800ms) 内快速退出；
// 4. Warmup 受 warmupOnce 保护，每个 worker 生命周期至多预热一次，失败或被抢占后绝不重试。
type mayhemOCRWorker struct {
	recognizeCh chan mayhemOCRWorkItem
	warmupCh    chan mayhemOCRWorkItem
	stopCh      chan struct{}
	doneCh      chan struct{}

	closeOnce  sync.Once
	finishOnce sync.Once
	warmupOnce sync.Once
	warmupErr  error

	realSeen    atomic.Bool
	realPending atomic.Int32

	stateMu            sync.Mutex
	closed             bool
	activeCancel       context.CancelFunc
	activeWarmupCancel context.CancelFunc
}

func newMayhemOCRWorker() *mayhemOCRWorker {
	return &mayhemOCRWorker{
		recognizeCh: make(chan mayhemOCRWorkItem, 2),
		warmupCh:    make(chan mayhemOCRWorkItem, 1),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
}

func (w *mayhemOCRWorker) isStopped() bool {
	if w == nil {
		return true
	}
	select {
	case <-w.stopCh:
		return true
	default:
		return false
	}
}

func (w *mayhemOCRWorker) shouldDropWarmup() bool {
	return w.realSeen.Load() || w.realPending.Load() > 0 || len(w.recognizeCh) > 0
}

func (w *mayhemOCRWorker) replyItem(item mayhemOCRWorkItem, res mayhemOCRWorkResult) {
	if item.reply == nil {
		return
	}
	select {
	case item.reply <- res:
	default:
	}
}

func (w *mayhemOCRWorker) finish() {
	if w == nil {
		return
	}
	w.finishOnce.Do(func() {
		close(w.doneCh)
	})
}

func (w *mayhemOCRWorker) preemptWarmup() {
	if w == nil {
		return
	}
	w.stateMu.Lock()
	cancel := w.activeWarmupCancel
	w.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	// 非阻塞排空尚未被 worker 取走的预热任务，立即解除 Warmup 调用方阻塞。
	select {
	case dropped := <-w.warmupCh:
		w.replyItem(dropped, mayhemOCRWorkResult{err: errMayhemOCRWarmupPreempted})
	default:
	}
}

func (w *mayhemOCRWorker) runLoop(runFn mayhemOCRRunFunc) {
	defer w.finish()
	if w == nil || runFn == nil {
		return
	}
	for {
		// 优先级 0：循环顶部先非阻塞检查 stopCh。
		if w.isStopped() {
			return
		}
		// 优先级 1：先非阻塞检查真实识别队列，保证真实识别永远优先于预热。
		select {
		case <-w.stopCh:
			return
		case req := <-w.recognizeCh:
			// stopCh 与 recognizeCh 同时就绪时复核 stopCh，绝不多处理一条请求。
			if w.isStopped() {
				w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
				return
			}
			if !w.execRecognizeItem(req, runFn) {
				return
			}
			continue
		default:
		}
		// 阻塞等待：同时监听 stopCh、recognizeCh 与低优先级 warmupCh。
		select {
		case <-w.stopCh:
			return
		case req := <-w.recognizeCh:
			if w.isStopped() {
				w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
				return
			}
			if !w.execRecognizeItem(req, runFn) {
				return
			}
		case req := <-w.warmupCh:
			if w.isStopped() {
				w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
				return
			}
			if w.shouldDropWarmup() {
				w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRWarmupPreempted})
				continue
			}
			if !w.execWarmupItem(req, runFn) {
				return
			}
		}
	}
}

func (w *mayhemOCRWorker) execRecognizeItem(req mayhemOCRWorkItem, runFn mayhemOCRRunFunc) bool {
	if w.isStopped() {
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		// 排队期间已超时的废请求直接丢弃，不占用单线程 COM worker。
		w.replyItem(req, mayhemOCRWorkResult{err: parentCtx.Err()})
		return true
	}
	execCtx, execCancel := context.WithCancel(parentCtx)
	w.stateMu.Lock()
	if w.closed {
		w.stateMu.Unlock()
		execCancel()
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	w.activeCancel = execCancel
	w.stateMu.Unlock()

	text, err := runFn(execCtx, w.stopCh, req)

	w.stateMu.Lock()
	w.activeCancel = nil
	stopped := w.closed
	w.stateMu.Unlock()
	execCancel()

	if stopped {
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	w.replyItem(req, mayhemOCRWorkResult{text: text, err: err})
	return true
}

func (w *mayhemOCRWorker) execWarmupItem(req mayhemOCRWorkItem, runFn mayhemOCRRunFunc) bool {
	if w.isStopped() {
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	if w.shouldDropWarmup() {
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRWarmupPreempted})
		return true
	}
	parentCtx := req.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		w.replyItem(req, mayhemOCRWorkResult{err: parentCtx.Err()})
		return true
	}
	execCtx, execCancel := context.WithCancel(parentCtx)
	w.stateMu.Lock()
	if w.closed {
		w.stateMu.Unlock()
		execCancel()
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	if w.shouldDropWarmup() {
		w.stateMu.Unlock()
		execCancel()
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRWarmupPreempted})
		return true
	}
	w.activeCancel = execCancel
	w.activeWarmupCancel = execCancel
	w.stateMu.Unlock()

	text, err := runFn(execCtx, w.stopCh, req)

	w.stateMu.Lock()
	w.activeCancel = nil
	w.activeWarmupCancel = nil
	stopped := w.closed
	w.stateMu.Unlock()
	execCancel()

	if stopped {
		w.replyItem(req, mayhemOCRWorkResult{err: errMayhemOCRClosed})
		return false
	}
	if err != nil && w.shouldDropWarmup() && errors.Is(err, context.Canceled) {
		err = errMayhemOCRWarmupPreempted
	}
	w.replyItem(req, mayhemOCRWorkResult{text: text, err: err})
	return true
}

func (w *mayhemOCRWorker) Recognize(ctx context.Context, bgra []byte, width, height int, timeout time.Duration) (string, error) {
	if w == nil || w.isStopped() {
		return "", errMayhemOCRClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = mayhemOCRDefaultRecognizeTimeout
	}
	// 标记真实识别到达并立即抢占取消在途或排队中的预热，保证绝不被预热阻塞。
	w.realSeen.Store(true)
	w.realPending.Add(1)
	defer w.realPending.Add(-1)
	w.preemptWarmup()

	reqCtx, reqCancel := context.WithTimeout(ctx, timeout)
	defer reqCancel()

	item := mayhemOCRWorkItem{
		bgra:    bgra,
		width:   width,
		height:  height,
		timeout: timeout,
		ctx:     reqCtx,
		reply:   make(chan mayhemOCRWorkResult, 1),
	}

	if w.isStopped() {
		return "", errMayhemOCRClosed
	}
	select {
	case <-w.stopCh:
		return "", errMayhemOCRClosed
	case <-reqCtx.Done():
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return "", errMayhemOCRQueueTimeout
		}
		return "", reqCtx.Err()
	case w.recognizeCh <- item:
	}

	select {
	case resp := <-item.reply:
		return resp.text, resp.err
	case <-w.stopCh:
		return "", errMayhemOCRClosed
	case <-reqCtx.Done():
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return "", errMayhemOCRRecognizeTimeout
		}
		return "", reqCtx.Err()
	}
}

func (w *mayhemOCRWorker) Warmup(ctx context.Context, bgra []byte, width, height int, timeout time.Duration) error {
	if w == nil {
		return errMayhemOCRClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = mayhemOCRDefaultWarmupTimeout
	}
	w.warmupOnce.Do(func() {
		if w.isStopped() {
			w.warmupErr = errMayhemOCRClosed
			return
		}
		if w.shouldDropWarmup() {
			w.warmupErr = errMayhemOCRWarmupPreempted
			return
		}
		warmCtx, warmCancel := context.WithTimeout(ctx, timeout)
		defer warmCancel()

		item := mayhemOCRWorkItem{
			bgra:    bgra,
			width:   width,
			height:  height,
			timeout: timeout,
			ctx:     warmCtx,
			reply:   make(chan mayhemOCRWorkResult, 1),
		}
		select {
		case <-w.stopCh:
			w.warmupErr = errMayhemOCRClosed
			return
		case <-warmCtx.Done():
			if errors.Is(warmCtx.Err(), context.DeadlineExceeded) {
				w.warmupErr = errMayhemOCRWarmupTimeout
			} else {
				w.warmupErr = warmCtx.Err()
			}
			return
		case w.warmupCh <- item:
		}
		if w.shouldDropWarmup() {
			w.preemptWarmup()
		}

		select {
		case resp := <-item.reply:
			w.warmupErr = resp.err
		case <-w.stopCh:
			w.warmupErr = errMayhemOCRClosed
		case <-warmCtx.Done():
			if errors.Is(warmCtx.Err(), context.DeadlineExceeded) {
				w.warmupErr = errMayhemOCRWarmupTimeout
			} else {
				w.warmupErr = warmCtx.Err()
			}
		}
	})
	return w.warmupErr
}

func (w *mayhemOCRWorker) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.stateMu.Lock()
		w.closed = true
		activeCancel := w.activeCancel
		close(w.stopCh)
		w.stateMu.Unlock()
		if activeCancel != nil {
			activeCancel()
		}
		<-w.doneCh
	})
}

type mayhemJSONLWriter struct {
	mu     sync.Mutex
	bw     *bufio.Writer
	closed bool
}

func newMayhemJSONLWriter(w io.Writer) *mayhemJSONLWriter {
	return &mayhemJSONLWriter{bw: bufio.NewWriterSize(w, 16*1024)}
}

func (w *mayhemJSONLWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
}

func (w *mayhemJSONLWriter) writeObject(v any) error {
	line, err := EncodeMayhemRecognizerLine(v)
	if err != nil {
		return err
	}
	return w.writeRawLine(line)
}

func (w *mayhemJSONLWriter) writeRawLine(line []byte) error {
	if len(line) == 0 || len(line) > MayhemRecognizerMaxLineBytes {
		return ErrMayhemRecognizerLineTooLong
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return io.ErrClosedPipe
	}
	if _, err := w.bw.Write(line); err != nil {
		return err
	}
	return w.bw.Flush()
}

type mayhemProcStdinItem struct {
	cmd       MayhemRecognizerCommand
	errKind   string
	eof       bool
	readError bool
}

// mayhemRoundLogTracker 维护单轮定长时序摘要，补齐 D12 要求的 unknown 计数、分辨率、窗口模式、
// 以及完整出现/刷新（含 clearMs 与出新耗时）/消失时序日志，确保长时运行内存零增长。
type mayhemRoundLogTracker struct {
	gameIDHash        string
	championID        int
	active            bool
	round             int
	rarity            string
	cardCount         int
	appearAt          time.Time
	firstReadyMs      int64
	rerollCount       int
	pendingClearMs    int64
	maxClearMs        int64
	maxReadyMs        int64
	disappearDiagSent bool
	lastSlots         [4]MayhemRecognizerDiagSlot
	lastSlotCount     int

	lastResolution    string
	lastWidth         int
	lastHeight        int
	lastWindowMode    string
	lastDPIScale      float64
	lastCaptureEngine string
	lastCaptureMs     float64

	// R329 T59：首现全链路时序锚点（仅在内存中记录脱敏时间戳与最近 Idle 轮询间隔）。
	probeFirstHitAt time.Time
	gateFirstAt     time.Time
	lastIdlePollMs  int64

	// 记录最近发出的可见状态与窗口元数据，用于在选卡活跃期间窗口前后台切换或跨屏换 DPI 时及时补发增量 update。
	lastEmittedState *MayhemRecognizerStateEvent
	hasEmittedFG     bool
	lastEmittedFG    bool
	lastEmittedDPI   float64
	lastEmittedRect  MayhemRecognizerRect
}

func (t *mayhemRoundLogTracker) resetSession(gameIDHash string, championID int) {
	t.gameIDHash = gameIDHash
	t.championID = championID
	t.lastIdlePollMs = 0
	t.resetRound()
}

func (t *mayhemRoundLogTracker) resetRound() {
	t.active = false
	t.round = 0
	t.rarity = MayhemRarityUnknown
	t.cardCount = 0
	t.appearAt = time.Time{}
	t.firstReadyMs = 0
	t.rerollCount = 0
	t.pendingClearMs = 0
	t.maxClearMs = 0
	t.maxReadyMs = 0
	t.disappearDiagSent = false
	t.lastSlotCount = 0
	t.probeFirstHitAt = time.Time{}
	t.gateFirstAt = time.Time{}
	t.lastEmittedState = nil
	t.hasEmittedFG = false
	t.lastEmittedFG = false
	t.lastEmittedDPI = 0
	t.lastEmittedRect = MayhemRecognizerRect{}
}

func (t *mayhemRoundLogTracker) updateFrameContext(frame MayhemCapturedFrame) {
	if frame.GameRect.W > 0 && frame.GameRect.H > 0 {
		t.lastWidth = frame.GameRect.W
		t.lastHeight = frame.GameRect.H
		t.lastResolution = fmt.Sprintf("%dx%d", frame.GameRect.W, frame.GameRect.H)
	}
	if frame.WindowMode != "" {
		t.lastWindowMode = frame.WindowMode
	}
	if validMayhemDPIScale(frame.DPIScale) {
		t.lastDPIScale = math.Round(frame.DPIScale*100) / 100
	}
	if frame.CaptureEngine != "" {
		t.lastCaptureEngine = frame.CaptureEngine
	}
	if frame.CaptureMs > 0 {
		t.lastCaptureMs = roundMetric2(frame.CaptureMs)
	}
}

func (t *mayhemRoundLogTracker) saveSlotsFromState(slots []MayhemRecognizerSlotState) {
	n := len(slots)
	if n > len(t.lastSlots) {
		n = len(t.lastSlots)
	}
	for i := 0; i < n; i++ {
		s := slots[i]
		prev := t.lastSlots[i]
		slotDiag := MayhemRecognizerDiagSlot{
			Slot:           s.Slot,
			Status:         s.Status,
			Method:         s.Method,
			AugmentID:      s.AugmentID,
			Confidence:     s.Confidence,
			ElapsedMs:      s.ElapsedMs,
			TooltipBlocked: s.TooltipBlocked,
		}
		// 若槽位仍处于未识别状态，保留最近一次诊断事件记录的脱敏诊断详情，防止 disappear 补发丢失。
		if s.Status == MayhemSlotStatusUnknown && prev.Slot == s.Slot && prev.Status == MayhemSlotStatusUnknown {
			slotDiag.Reason = prev.Reason
			slotDiag.TopIconScore = prev.TopIconScore
			slotDiag.TopIconCandidateID = prev.TopIconCandidateID
			slotDiag.OCRTextRead = prev.OCRTextRead
			slotDiag.TopNameSimilarity = prev.TopNameSimilarity
			slotDiag.TopNameCandidateID = prev.TopNameCandidateID
		}
		t.lastSlots[i] = slotDiag
	}
	t.lastSlotCount = n
}

func countUnknownDiagSlots(slots []MayhemRecognizerDiagSlot) int {
	cnt := 0
	for _, s := range slots {
		if s.Method == MayhemMethodUnknown || s.Method == MayhemMethodNone || s.AugmentID <= 0 {
			cnt++
		}
	}
	return cnt
}

func countUnknownPayloadSlots(raw any) int {
	switch xs := raw.(type) {
	case []MayhemRecognizerDiagSlot:
		return countUnknownDiagSlots(xs)
	case []any:
		cnt := 0
		for _, item := range xs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			method, _ := m["method"].(string)
			augID := int64(0)
			switch v := m["augment_id"].(type) {
			case int64:
				augID = v
			case int:
				augID = int64(v)
			case float64:
				augID = int64(v)
			}
			if method == MayhemMethodUnknown || method == MayhemMethodNone || augID <= 0 {
				cnt++
			}
		}
		return cnt
	default:
		return 0
	}
}

func (t *mayhemRoundLogTracker) observeState(ev MayhemRecognizerStateEvent, now time.Time) {
	if ev.GameRect.W > 0 && ev.GameRect.H > 0 {
		t.lastWidth = ev.GameRect.W
		t.lastHeight = ev.GameRect.H
		t.lastResolution = fmt.Sprintf("%dx%d", ev.GameRect.W, ev.GameRect.H)
	}
	switch ev.Trigger {
	case MayhemTriggerAppear:
		// 保留本次出现链已记录的顶带/门禁锚点，待紧随其后的 enrichRoundDiag 写出 probe_to_emit_ms / gate_to_emit_ms。
		savedProbeHitAt := t.probeFirstHitAt
		savedGateFirstAt := t.gateFirstAt
		t.resetRound()
		t.probeFirstHitAt = savedProbeHitAt
		t.gateFirstAt = savedGateFirstAt
		t.active = true
		t.round = ev.Round
		t.rarity = ev.Rarity
		t.cardCount = ev.CardCount
		t.appearAt = now
		t.firstReadyMs = ev.ReadyMs
		if ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		t.saveSlotsFromState(ev.Slots)
	case MayhemTriggerReroll:
		if !t.active {
			t.active = true
			t.round = ev.Round
			t.appearAt = now
		}
		if ev.Rarity != "" && ev.Rarity != MayhemRarityUnknown {
			t.rarity = ev.Rarity
		}
		if ev.CardCount > 0 {
			t.cardCount = ev.CardCount
		}
		if ev.ClearMs > 0 {
			t.rerollCount++
			t.pendingClearMs = ev.ClearMs
			if ev.ClearMs > t.maxClearMs {
				t.maxClearMs = ev.ClearMs
			}
		} else if ev.ReadyMs > 0 && t.pendingClearMs == 0 {
			// R328 D17：已硬锁槽重随采用零 loading 原子切卡（ClearMs=0），须在此计入重随次数。
			t.rerollCount++
		}
		if ev.ReadyMs > 0 && ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		if len(ev.Slots) > 0 {
			t.saveSlotsFromState(ev.Slots)
		}
	case MayhemTriggerUpdate:
		if ev.Rarity != "" && ev.Rarity != MayhemRarityUnknown {
			t.rarity = ev.Rarity
		}
		if ev.CardCount > 0 {
			t.cardCount = ev.CardCount
		}
		if ev.ReadyMs > 0 && t.firstReadyMs == 0 {
			t.firstReadyMs = ev.ReadyMs
		}
		if ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		if len(ev.Slots) > 0 {
			t.saveSlotsFromState(ev.Slots)
		}
	}
	if ev.Visible {
		cp := ev
		cp.Slots = append([]MayhemRecognizerSlotState(nil), ev.Slots...)
		cp.Foreground = cloneMayhemBoolPtr(ev.Foreground)
		cp.DPIScale = sanitizeMayhemDPIScale(ev.DPIScale)
		t.lastEmittedState = &cp
		if ev.Foreground != nil {
			t.hasEmittedFG = true
			t.lastEmittedFG = *ev.Foreground
		}
		if validMayhemDPIScale(ev.DPIScale) {
			t.lastEmittedDPI = ev.DPIScale
		}
		if ev.GameRect.W > 0 && ev.GameRect.H > 0 {
			t.lastEmittedRect = ev.GameRect
		}
	} else {
		t.lastEmittedState = nil
		t.hasEmittedFG = false
	}
}

// attachFrameWindowMetaToStateEvents 将当帧截屏已获取的 DPI 缩放倍率与游戏窗前台状态附着到待发状态事件上。
// 非法或超范围（非 [0.5, 4]）的 DPI 缩放倍率一律归一化为 0（未知）。
func attachFrameWindowMetaToStateEvents(events []MayhemRecognizerStateEvent, frame MayhemCapturedFrame, fallbackDPI float64) {
	if len(events) == 0 {
		return
	}
	dpiScale := sanitizeMayhemDPIScale(frame.DPIScale)
	if dpiScale == 0 {
		dpiScale = sanitizeMayhemDPIScale(fallbackDPI)
	}
	for i := range events {
		if !validMayhemDPIScale(events[i].DPIScale) {
			events[i].DPIScale = dpiScale
		}
		if frame.WindowFound && events[i].Foreground == nil {
			fg := frame.Foreground && !frame.Minimized
			events[i].Foreground = &fg
		}
	}
}

// buildWindowMetaUpdateIfChanged 在选卡活跃期卡面未变但游戏窗口前后台、DPI 或客户区矩形变化时，
// 构造一条轻量 update 事件同步至主后端与 Electron 叠加窗，避免 Alt+Tab 或拖屏后窗口残留/错位。
func (t *mayhemRoundLogTracker) buildWindowMetaUpdateIfChanged(frame MayhemCapturedFrame) (MayhemRecognizerStateEvent, bool) {
	if !t.active || t.lastEmittedState == nil || !frame.WindowFound {
		return MayhemRecognizerStateEvent{}, false
	}
	curFG := frame.Foreground && !frame.Minimized
	fgChanged := !t.hasEmittedFG || curFG != t.lastEmittedFG

	curDPI := sanitizeMayhemDPIScale(frame.DPIScale)
	if curDPI == 0 {
		curDPI = sanitizeMayhemDPIScale(t.lastEmittedDPI)
	}
	dpiChanged := curDPI > 0 && math.Abs(curDPI-t.lastEmittedDPI) > 1e-3

	curRect := t.lastEmittedRect
	rectChanged := false
	if frame.GameRect.W > 0 && frame.GameRect.H > 0 {
		curRect = frame.GameRect
		rectChanged = curRect != t.lastEmittedRect
	}

	if !fgChanged && !dpiChanged && !rectChanged {
		return MayhemRecognizerStateEvent{}, false
	}

	ev := *t.lastEmittedState
	ev.Trigger = MayhemTriggerUpdate
	ev.ClearMs = 0
	ev.ReadyMs = 0
	ev.Slots = append([]MayhemRecognizerSlotState(nil), t.lastEmittedState.Slots...)
	ev.GameRect = curRect
	ev.DPIScale = curDPI
	fgCopy := curFG
	ev.Foreground = &fgCopy
	return ev, true
}

func (t *mayhemRoundLogTracker) enrichRoundDiag(ev MayhemRecognizerDiagEvent, now time.Time) MayhemRecognizerDiagEvent {
	if ev.Event == "mayhem_page_classified" && ev.Payload != nil {
		// 为脱敏页面分类诊断（如 page=forge）补充窗口分辨率与模式元数据，方便真机排查。
		payload := make(map[string]any, len(ev.Payload)+6)
		for k, v := range ev.Payload {
			payload[k] = v
		}
		if t.lastResolution != "" {
			payload["resolution"] = t.lastResolution
			payload["width"] = t.lastWidth
			payload["height"] = t.lastHeight
		}
		if t.lastWindowMode != "" {
			payload["window_mode"] = t.lastWindowMode
		} else {
			payload["window_mode"] = MayhemWindowModeUnknown
		}
		if validMayhemDPIScale(t.lastDPIScale) {
			payload["dpi_scale"] = t.lastDPIScale
		}
		ev.Payload = payload
		return ev
	}
	if ev.Event != "mayhem_augment_round_observed" || ev.Payload == nil {
		return ev
	}
	payload := make(map[string]any, len(ev.Payload)+14)
	for k, v := range ev.Payload {
		payload[k] = v
	}
	// 同步引擎刚发出的槽位诊断详情（含 R343 P10-2 未识别诊断字段），供后续 disappear 补发完整保留。
	if diagSlots, ok := payload["slots"].([]MayhemRecognizerDiagSlot); ok && len(diagSlots) > 0 {
		n := len(diagSlots)
		if n > len(t.lastSlots) {
			n = len(t.lastSlots)
		}
		for i := 0; i < n; i++ {
			t.lastSlots[i] = diagSlots[i]
		}
		t.lastSlotCount = n
	}
	trigger, _ := payload["trigger"].(string)
	if trigger == MayhemTriggerAppear {
		// R329 T59：补齐含流光盲区与发射帧截屏+OCR 在内的首现全链路脱敏耗时指标。
		if t.lastIdlePollMs > 0 {
			payload["idle_poll_ms"] = t.lastIdlePollMs
		} else {
			payload["idle_poll_ms"] = int64(0)
		}
		gateToEmitMs := int64FromAny(payload["gate_to_emit_ms"])
		if !t.gateFirstAt.IsZero() && !now.Before(t.gateFirstAt) {
			if d := now.Sub(t.gateFirstAt).Milliseconds(); d > gateToEmitMs {
				gateToEmitMs = d
			}
		}
		payload["gate_to_emit_ms"] = gateToEmitMs

		probeToEmitMs := gateToEmitMs
		if !t.probeFirstHitAt.IsZero() && !now.Before(t.probeFirstHitAt) {
			if d := now.Sub(t.probeFirstHitAt).Milliseconds(); d > probeToEmitMs {
				probeToEmitMs = d
			}
		}
		payload["probe_to_emit_ms"] = probeToEmitMs

		fadeWaitMs := int64FromAny(payload["fade_wait_ms"])
		if !t.probeFirstHitAt.IsZero() && !t.gateFirstAt.IsZero() && t.gateFirstAt.After(t.probeFirstHitAt) {
			fadeWaitMs += t.gateFirstAt.Sub(t.probeFirstHitAt).Milliseconds()
		}
		payload["fade_wait_ms"] = fadeWaitMs
	}
	if trigger == MayhemTriggerReroll {
		curClear := int64FromAny(payload["clear_ms"])
		if curClear == 0 && t.pendingClearMs > 0 {
			payload["clear_ms"] = t.pendingClearMs
			t.pendingClearMs = 0
		} else if curClear > 0 {
			if curClear > t.maxClearMs {
				t.maxClearMs = curClear
			}
			t.pendingClearMs = 0
		}
	}
	if trigger == MayhemTriggerDisappear {
		t.disappearDiagSent = true
		if !t.appearAt.IsZero() && now.After(t.appearAt) {
			payload["duration_ms"] = now.Sub(t.appearAt).Milliseconds()
		}
		if int64FromAny(payload["clear_ms"]) == 0 && t.maxClearMs > 0 {
			payload["clear_ms"] = t.maxClearMs
		}
		if int64FromAny(payload["ready_ms"]) == 0 && t.firstReadyMs > 0 {
			payload["ready_ms"] = t.firstReadyMs
		}
	}
	payload["unknown_count"] = countUnknownPayloadSlots(payload["slots"])
	payload["reroll_count"] = t.rerollCount
	payload["max_clear_ms"] = t.maxClearMs
	payload["max_ready_ms"] = t.maxReadyMs
	if t.lastResolution != "" {
		payload["resolution"] = t.lastResolution
		payload["width"] = t.lastWidth
		payload["height"] = t.lastHeight
	}
	if t.lastWindowMode != "" {
		payload["window_mode"] = t.lastWindowMode
	} else {
		payload["window_mode"] = MayhemWindowModeUnknown
	}
	if validMayhemDPIScale(t.lastDPIScale) {
		payload["dpi_scale"] = t.lastDPIScale
	}
	if t.lastCaptureEngine != "" {
		payload["capture_engine"] = t.lastCaptureEngine
	}
	if t.lastCaptureMs > 0 {
		payload["capture_ms"] = t.lastCaptureMs
	}
	ev.Payload = payload
	return ev
}

// finishRoundOnDisappear 在面板正常选完关闭且引擎未额外发射 disappear diag 时，补齐一条定长轮次结束时序日志。
func (t *mayhemRoundLogTracker) finishRoundOnDisappear(ev MayhemRecognizerStateEvent, now time.Time) *MayhemRecognizerDiagEvent {
	if ev.Trigger != MayhemTriggerDisappear {
		return nil
	}
	defer t.resetRound()
	if t.disappearDiagSent || !t.active {
		return nil
	}
	slots := make([]MayhemRecognizerDiagSlot, t.lastSlotCount)
	copy(slots, t.lastSlots[:t.lastSlotCount])
	durationMs := int64(0)
	if !t.appearAt.IsZero() && now.After(t.appearAt) {
		durationMs = now.Sub(t.appearAt).Milliseconds()
	}
	clearMs := t.pendingClearMs
	if clearMs == 0 {
		clearMs = t.maxClearMs
	}
	windowMode := t.lastWindowMode
	if windowMode == "" {
		windowMode = MayhemWindowModeUnknown
	}
	payload := map[string]any{
		"game_id_hash":  t.gameIDHash,
		"champion_id":   t.championID,
		"page":          MayhemPageAugment,
		"round":         t.round,
		"trigger":       MayhemTriggerDisappear,
		"card_count":    t.cardCount,
		"rarity":        t.rarity,
		"clear_ms":      clearMs,
		"ready_ms":      t.firstReadyMs,
		"max_clear_ms":  t.maxClearMs,
		"max_ready_ms":  t.maxReadyMs,
		"duration_ms":   durationMs,
		"reroll_count":  t.rerollCount,
		"unknown_count": countUnknownDiagSlots(slots),
		"window_mode":   windowMode,
		"slots":         slots,
	}
	if t.lastResolution != "" {
		payload["resolution"] = t.lastResolution
		payload["width"] = t.lastWidth
		payload["height"] = t.lastHeight
	}
	if validMayhemDPIScale(t.lastDPIScale) {
		payload["dpi_scale"] = t.lastDPIScale
	}
	if t.lastCaptureEngine != "" {
		payload["capture_engine"] = t.lastCaptureEngine
	}
	if t.lastCaptureMs > 0 {
		payload["capture_ms"] = t.lastCaptureMs
	}
	return &MayhemRecognizerDiagEvent{
		Type:    MayhemMsgDiag,
		Event:   "mayhem_augment_round_observed",
		Payload: payload,
	}
}

func int64FromAny(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

// runMayhemRecognizerProcess 执行识别子进程主循环：仅使用内存与 stdin/stdout 管道，绝不写磁盘文件。
func runMayhemRecognizerProcess(stdin io.Reader, stdout io.Writer, cfg *MayhemRecognizerProcConfig) int {
	var c MayhemRecognizerProcConfig
	if cfg != nil {
		c = *cfg
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MetricsInterval <= 0 {
		c.MetricsInterval = defaultMayhemProcMetricsInterval
	}
	if c.PID <= 0 {
		c.PID = os.Getpid()
	}

	capturer := c.Capturer
	if capturer == nil {
		capturer = newPlatformMayhemCapturer()
	}
	if capturer != nil {
		defer capturer.Close()
	}

	ocr := c.OCR
	if ocr == nil {
		ocr = newPlatformMayhemOCR()
	}
	if closer, ok := ocr.(io.Closer); ok && closer != nil {
		defer closer.Close()
	} else if voidCloser, ok := ocr.(interface{ Close() }); ok && voidCloser != nil {
		defer voidCloser.Close()
	}

	matcher := NewMayhemCatalogMatcher(nil, nil)
	titleCache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	engineCfg := c.EngineCfg
	if engineCfg == nil {
		defCfg := defaultMayhemProcEngineConfig()
		engineCfg = &defCfg
	}
	engine := NewMayhemRecognizerEngine(matcher, titleCache, ocr, c.GeomCfg, c.GateCfg, engineCfg)
	writer := newMayhemJSONLWriter(stdout)

	procCtx, procCancel := context.WithCancel(context.Background())
	var (
		ocrWarmupStarted bool
		warmupDone       chan struct{}
	)
	// 按 LIFO 顺序收尾：先取消预热上下文并封锁 stdout 写入（杜绝返回后并发写），再短等预热协程退出，最后释放 OCR/截屏资源。
	defer func() {
		if warmupDone != nil {
			waitTimer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-warmupDone:
			case <-waitTimer.C:
			}
			waitTimer.Stop()
		}
	}()
	defer func() {
		procCancel()
		writer.close()
	}()

	engineName := "stub"
	if capturer != nil && capturer.EngineName() != "" {
		engineName = capturer.EngineName()
	}
	ocrAvailable := ocr != nil && ocr.Available()

	// 启动完成立即发送 ready 握手消息，使主后端获知子进程 PID 与平台截屏/OCR 能力。
	if err := writer.writeObject(MayhemRecognizerReadyEvent{
		Type:           MayhemMsgReady,
		PID:            c.PID,
		CaptureEngine:  engineName,
		OCRZhAvailable: ocrAvailable,
		Templates:      matcher.TemplateCount(),
	}); err != nil {
		return 1
	}

	cmdCh := make(chan mayhemProcStdinItem, 32)
	go func() {
		defer recoverPanic("mayhem_recognizer_proc.stdin")
		defer close(cmdCh)
		reader := NewMayhemRecognizerLineReader(stdin)
		for {
			line, err := reader.ReadLine()
			if err != nil {
				if errors.Is(err, io.EOF) {
					cmdCh <- mayhemProcStdinItem{eof: true}
					return
				}
				if errors.Is(err, ErrMayhemRecognizerLineTooLong) {
					cmdCh <- mayhemProcStdinItem{errKind: "line_too_long"}
					continue
				}
				cmdCh <- mayhemProcStdinItem{readError: true}
				return
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			cmd, decErr := DecodeMayhemRecognizerCommand(line)
			if decErr != nil {
				cmdCh <- mayhemProcStdinItem{errKind: "invalid_command"}
				continue
			}
			cmdCh <- mayhemProcStdinItem{cmd: cmd}
			if cmd.Cmd == MayhemCmdStop {
				return
			}
		}
	}()

	var tracker mayhemRoundLogTracker
	tracker.lastCaptureEngine = engineName
	var pacer mayhemPollPacer
	hintedCapturer, _ := capturer.(mayhemHintedCapturer)

	var (
		started            bool
		hasMetricsSample   bool
		engineBlackPending bool
		droppedStdinCount  int
		lastErrorDiagAt    time.Time
		metricsWindowStart = c.Now()
		prevCPU, prevCPUOK = mayhemProcessCPUTime()
		pollTimer          = time.NewTimer(time.Hour)
		metricsTicker      = time.NewTicker(c.MetricsInterval)
		lastReportedEngine = engineName
	)
	if !pollTimer.Stop() {
		select {
		case <-pollTimer.C:
		default:
		}
	}
	defer pollTimer.Stop()
	defer metricsTicker.Stop()

	resetPollTimer := func(delay time.Duration) {
		if !started {
			return
		}
		if delay <= 0 {
			delay = defaultMayhemProcMinPollDelay
		}
		if !pollTimer.Stop() {
			select {
			case <-pollTimer.C:
			default:
			}
		}
		pollTimer.Reset(delay)
	}

	emitStepOutput := func(out MayhemStepOutput, now time.Time) bool {
		// 先观察所有状态更新本轮上下文，保证后续 diag 能补齐 clearMs 与分辨率/窗口模式。
		for _, st := range out.StateEvents {
			tracker.observeState(st, now)
		}
		for _, dg := range out.DiagEvents {
			enriched := tracker.enrichRoundDiag(dg, now)
			if err := writer.writeObject(enriched); err != nil {
				return false
			}
		}
		for _, st := range out.StateEvents {
			if err := writer.writeObject(st); err != nil {
				return false
			}
			if extraDiag := tracker.finishRoundOnDisappear(st, now); extraDiag != nil {
				if err := writer.writeObject(*extraDiag); err != nil {
					return false
				}
			}
		}
		for _, tc := range out.TitleCacheEvents {
			lines, err := EncodeMayhemTitleCacheEvents(tc.Entries, tc.Replace)
			if err != nil {
				continue
			}
			for _, rawLine := range lines {
				if err := writer.writeRawLine(rawLine); err != nil {
					return false
				}
			}
		}
		return true
	}

	flushMetrics := func(now time.Time) bool {
		windowMs := now.Sub(metricsWindowStart).Milliseconds()
		if windowMs <= 0 {
			windowMs = 1
		}
		cpuPct := 0.0
		if curCPU, ok := mayhemProcessCPUTime(); ok {
			if prevCPUOK && curCPU >= prevCPU {
				wall := now.Sub(metricsWindowStart)
				if wall > 0 {
					cpuPct = float64(curCPU-prevCPU) / float64(wall) * 100.0
					maxPct := float64(runtime.NumCPU()) * 100.0
					if cpuPct > maxPct {
						cpuPct = maxPct
					}
				}
			}
			prevCPU, prevCPUOK = curCPU, true
		}
		workingSetMB := currentMayhemWorkingSetMB()
		metricsEv := engine.FlushMetrics(windowMs, cpuPct, workingSetMB)
		metricsWindowStart = now
		hasMetricsSample = false
		return writer.writeObject(metricsEv) == nil
	}

	emitStdinErrorDiag := func(reason string, now time.Time) {
		droppedStdinCount++
		if !lastErrorDiagAt.IsZero() && now.Sub(lastErrorDiagAt) < defaultMayhemProcErrorLogInterval {
			return
		}
		lastErrorDiagAt = now
		_ = writer.writeObject(MayhemRecognizerDiagEvent{
			Type:  MayhemMsgDiag,
			Event: "mayhem_recognizer_protocol_error",
			Payload: map[string]any{
				"direction":     "stdin",
				"reason":        reason,
				"dropped_lines": droppedStdinCount,
			},
		})
	}

	for {
		select {
		case item, ok := <-cmdCh:
			now := c.Now()
			if !ok || item.eof || item.readError {
				if hasMetricsSample {
					_ = flushMetrics(now)
				}
				return 0
			}
			if item.errKind != "" {
				emitStdinErrorDiag(item.errKind, now)
				continue
			}
			cmd := item.cmd
			stateEvents := engine.HandleCommand(cmd)
			switch cmd.Cmd {
			case MayhemCmdStart:
				started = true
				engineBlackPending = false
				tracker.resetSession(cmd.GameIDHash, cmd.ChampionID)
				pacer = mayhemPollPacer{}
				metricsWindowStart = now
				// 进局时异步预热一次 Windows WinRT OCR 引擎（仅实现 MayhemWarmableTitleOCR 时触发），消除首帧模型冷启动耗时。
				// 预热失败不影响后续正式识别，仅写入一条脱敏诊断日志。
				if !ocrWarmupStarted && ocr != nil && ocr.Available() {
					if warmable, ok := ocr.(MayhemWarmableTitleOCR); ok && warmable != nil {
						ocrWarmupStarted = true
						gameHash := cmd.GameIDHash
						doneCh := make(chan struct{})
						warmupDone = doneCh
						go func() {
							defer recoverPanic("mayhem_recognizer_proc.ocr_warmup")
							defer close(doneCh)
							startAt := c.Now()
							warmErr := warmable.Warmup(procCtx)
							if procCtx.Err() != nil {
								return
							}
							elapsedMs := c.Now().Sub(startAt).Milliseconds()
							if elapsedMs < 0 {
								elapsedMs = 0
							}
							payload := map[string]any{
								"game_id_hash": gameHash,
								"ok":           warmErr == nil,
								"elapsed_ms":   elapsedMs,
							}
							if warmErr != nil {
								payload["reason"] = safeDiagnosticReason(warmErr)
							}
							_ = writer.writeObject(MayhemRecognizerDiagEvent{
								Type:    MayhemMsgDiag,
								Event:   "mayhem_ocr_warmup",
								Payload: payload,
							})
						}()
					}
				}
				resetPollTimer(pacer.nextDelay(engine.SuggestedPollInterval(), 0, engine.Phase(), 0, true, true))
			case MayhemCmdSettings:
				if len(stateEvents) > 0 {
					if !emitStepOutput(MayhemStepOutput{StateEvents: stateEvents}, now) {
						return 1
					}
				}
				resetPollTimer(pacer.nextDelay(engine.SuggestedPollInterval(), 0, engine.Phase(), 0, true, true))
			case MayhemCmdStop:
				if len(stateEvents) > 0 {
					_ = emitStepOutput(MayhemStepOutput{StateEvents: stateEvents}, now)
				}
				if hasMetricsSample {
					_ = flushMetrics(now)
				}
				return 0
			}

		case <-pollTimer.C:
			if !started {
				continue
			}
			frameStart := c.Now()
			var (
				frame    MayhemCapturedFrame
				captured bool
				capErr   error
			)
			if capturer != nil {
				phaseBefore := engine.Phase()
				forgeSuppressedBefore := engine.IsForgeSuppressed()
				throttledOrBlackBefore := engine.IsThrottledOrBlackPaused()
				if hintedCapturer != nil {
					activeCards := 0
					if phaseBefore == MayhemPhaseActive && tracker.active {
						activeCards = tracker.cardCount
					}
					// 当上一帧引擎仍判定黑屏、或 Idle 处于锻造器静默/黑屏/慢帧降频保护态时，
					// 强制走 3/4 并集带单次截屏（candidateCards 置 0），既避免同帧双 BitBlt 也防漏检 4 卡页；
					// 常规顶带命中热跟拍窗口则保持按命中槽数（3 卡宽/4 卡宽）单次截屏。
					nonHotForceFull := engineBlackPending ||
						(phaseBefore == MayhemPhaseIdle && (forgeSuppressedBefore || throttledOrBlackBefore || engine.SuggestedPollInterval() > engineCfg.IdlePollInterval))
					hotFollowForceFull := phaseBefore == MayhemPhaseIdle && pacer.hotFollowActive && !nonHotForceFull
					forceFullBand := nonHotForceFull || hotFollowForceFull
					candidateCards := 0
					if nonHotForceFull {
						candidateCards = 0
					} else if hotFollowForceFull {
						candidateCards = pacer.hotFollowCardCount
					} else if phaseBefore == MayhemPhaseAppearing {
						candidateCards = engine.CandidateCardCount()
					}
					hintedCapturer.SetCaptureHint(mayhemCaptureHint{
						Phase:              phaseBefore,
						ActiveCardCount:    activeCards,
						CandidateCardCount: candidateCards,
						GateCfg:            c.GateCfg,
						ForceFullBand:      forceFullBand,
					})
				}
				frame, captured, capErr = capturer.Capture(c.GeomCfg)
				if frame.WindowFound || frame.CaptureEngine != "" || frame.CaptureMs > 0 {
					tracker.updateFrameContext(frame)
				}
				if frame.CaptureEngine != "" && frame.CaptureEngine != lastReportedEngine {
					lastReportedEngine = frame.CaptureEngine
					_ = writer.writeObject(MayhemRecognizerDiagEvent{
						Type:  MayhemMsgDiag,
						Event: "mayhem_recognizer_capture_switched",
						Payload: map[string]any{
							"game_id_hash":   tracker.gameIDHash,
							"capture_engine": frame.CaptureEngine,
							"window_mode":    frame.WindowMode,
						},
					})
				}
				if capErr == nil && captured {
					hasMetricsSample = true
					if frame.ProbeSkipped {
						// Idle 顶带快检已确认非黑无卡，跳过 EvaluateMayhemGate 重扫，仅登记截屏耗时指标。
						if engine.metrics != nil && frame.CaptureMs >= 0 {
							engine.metrics.RecordCapture(frame.CaptureMs)
						}
					} else {
						out := engine.ProcessFrame(MayhemFrameInput{
							View:      frame.View,
							GameRect:  frame.GameRect,
							DPIScale:  sanitizeMayhemDPIScale(frame.DPIScale),
							Timestamp: frameStart,
							CaptureMs: frame.CaptureMs,
						})
						// 锻造器静默期间不写 probeFirstHitAt/gateFirstAt，防止后续真实海克斯首现的 probe_to_emit_ms 虚高。
						if phaseBefore == MayhemPhaseIdle && !engine.IsForgeSuppressed() {
							if frame.ProbeHit && tracker.probeFirstHitAt.IsZero() {
								tracker.probeFirstHitAt = frameStart
							}
							if out.Gate.Present {
								if tracker.gateFirstAt.IsZero() {
									tracker.gateFirstAt = frameStart
								}
								if tracker.probeFirstHitAt.IsZero() {
									tracker.probeFirstHitAt = frameStart
								}
							}
						}
						engineBlackPending = out.Gate.BlackFrame
						attachFrameWindowMetaToStateEvents(out.StateEvents, frame, tracker.lastDPIScale)
						if len(out.StateEvents) == 0 && engine.Phase() == MayhemPhaseActive {
							if metaEv, changed := tracker.buildWindowMetaUpdateIfChanged(frame); changed {
								out.StateEvents = append(out.StateEvents, metaEv)
							}
						}
						emitNow := c.Now()
						if !emitStepOutput(out, emitNow) {
							return 1
						}
					}
				} else if engine.Phase() != MayhemPhaseIdle {
					// 选卡期间游戏窗最小化或不可见时推进一次空帧，及时发射 disappear 避免残留。
					out := engine.ProcessFrame(MayhemFrameInput{
						GameRect:  frame.GameRect,
						DPIScale:  sanitizeMayhemDPIScale(frame.DPIScale),
						Timestamp: frameStart,
						CaptureMs: -1,
					})
					engineBlackPending = out.Gate.BlackFrame
					attachFrameWindowMetaToStateEvents(out.StateEvents, frame, tracker.lastDPIScale)
					if !emitStepOutput(out, c.Now()) {
						return 1
					}
				}
			}
			nowAfter := c.Now()
			frameElapsed := nowAfter.Sub(frameStart)
			phaseAfter := engine.Phase()
			forgeSuppressedAfter := engine.IsForgeSuppressed()
			nextDelay := pacer.nextDelayWithOptions(mayhemPollPacerOpts{
				target:           engine.SuggestedPollInterval(),
				frameElapsed:     frameElapsed,
				phase:            phaseAfter,
				captureMs:        frame.CaptureMs,
				captured:         capErr == nil && captured,
				windowFound:      frame.WindowFound,
				now:              nowAfter,
				activeTarget:     engineCfg.ActivePollInterval,
				probeHit:         frame.ProbeHit,
				probeCardCount:   frame.ProbeCardCount,
				skipIdleBackoff:  engine.IsSuspendedFastIdleActive(),
				disableHotFollow: forgeSuppressedAfter || engine.IsThrottledOrBlackPaused(),
			})
			if forgeSuppressedAfter || (phaseAfter == MayhemPhaseIdle && !pacer.hotFollowActive) {
				tracker.probeFirstHitAt = time.Time{}
				tracker.gateFirstAt = time.Time{}
				if phaseAfter == MayhemPhaseIdle && pacer.lastEffectiveTarget > 0 {
					tracker.lastIdlePollMs = pacer.lastEffectiveTarget.Milliseconds()
				}
			}
			if c.onPollDelay != nil {
				c.onPollDelay(phaseAfter, frameElapsed, nextDelay)
			}
			resetPollTimer(nextDelay)

		case <-metricsTicker.C:
			if !started {
				continue
			}
			now := c.Now()
			if !flushMetrics(now) {
				return 1
			}
		}
	}
}

func currentMayhemWorkingSetMB() float64 {
	if wsBytes, ok := processWorkingSet(); ok && wsBytes > 0 {
		return math.Round((float64(wsBytes)/(1024*1024))*100) / 100
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return math.Round((float64(m.Sys)/(1024*1024))*100) / 100
}
