package main

import (
	"errors"
	"image"
	"image/color"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR327T32PollPacerSubtractsFrameElapsedAndMeetsActiveTarget(t *testing.T) {
	// 1. 子进程默认配置采用 T32 目标节拍（Idle 180ms / Active 55ms），且不修改引擎全局默认值。
	procCfg := defaultMayhemProcEngineConfig()
	if procCfg.IdlePollInterval != 180*time.Millisecond || procCfg.ActivePollInterval != 55*time.Millisecond {
		t.Fatalf("子进程默认节拍不符目标: idle=%v active=%v", procCfg.IdlePollInterval, procCfg.ActivePollInterval)
	}
	engDef := DefaultMayhemEngineConfig()
	if engDef.IdlePollInterval != 300*time.Millisecond || engDef.ActivePollInterval != 80*time.Millisecond {
		t.Fatalf("引擎包级默认配置不应被篡改: idle=%v active=%v", engDef.IdlePollInterval, engDef.ActivePollInterval)
	}

	// 2. Active 节拍扣除帧处理耗时，使有效间隔稳定达到 55ms 目标。
	var pacer mayhemPollPacer
	if got := pacer.nextDelay(55*time.Millisecond, 20*time.Millisecond, MayhemPhaseActive, 18.0, true, true); got != 35*time.Millisecond {
		t.Fatalf("Active 55ms 扣除 20ms 应等待 35ms, got %v", got)
	}
	if got := pacer.nextDelay(55*time.Millisecond, 44*time.Millisecond, MayhemPhaseActive, 42.0, true, true); got != 11*time.Millisecond {
		t.Fatalf("Active 55ms 扣除 44ms 应等待 11ms, got %v", got)
	}
	// 帧耗时超预算时保底 10ms，防止忙等打满 CPU。
	if got := pacer.nextDelay(55*time.Millisecond, 70*time.Millisecond, MayhemPhaseActive, 68.0, true, true); got != 10*time.Millisecond {
		t.Fatalf("Active 超预算应保底 10ms, got %v", got)
	}

	// 3. Idle 正常轻探针快速抓帧：扣除耗时后有效间隔 180ms。
	if got := pacer.nextDelay(180*time.Millisecond, 12*time.Millisecond, MayhemPhaseIdle, 10.0, true, true); got != 168*time.Millisecond {
		t.Fatalf("Idle 180ms 扣除 12ms 应等待 168ms, got %v", got)
	}

	// 4. 无三选一且窗口未找到/最小化：自动拉长至 300ms 降低空转 CPU。
	if got := pacer.nextDelay(180*time.Millisecond, 5*time.Millisecond, MayhemPhaseIdle, 4.0, false, false); got != 295*time.Millisecond {
		t.Fatalf("未找到窗口时 Idle 应保持 300ms 低频(扣5ms=295ms), got %v", got)
	}
	if got := pacer.nextDelay(180*time.Millisecond, 10*time.Millisecond, MayhemPhaseIdle, 8.0, false, true); got != 290*time.Millisecond {
		t.Fatalf("窗口最小化时 Idle 应保持 300ms 低频(扣10ms=290ms), got %v", got)
	}

	// 5. Idle 连续慢抓帧占空比自保护（R329 T59 校准：乘数 4.5、上限 220ms）：
	// 35–40ms 2.8K 常规顶带抓帧保持 180ms 原设计，连超 3 帧 50ms 慢抓帧自动放宽至 220ms（扣50ms=170ms），保证整体 CPU 不升反降。
	d1 := pacer.nextDelay(180*time.Millisecond, 50*time.Millisecond, MayhemPhaseIdle, 50.0, true, true)
	d2 := pacer.nextDelay(180*time.Millisecond, 50*time.Millisecond, MayhemPhaseIdle, 50.0, true, true)
	d3 := pacer.nextDelay(180*time.Millisecond, 50*time.Millisecond, MayhemPhaseIdle, 50.0, true, true)
	if d1 != 130*time.Millisecond || d2 != 130*time.Millisecond {
		t.Fatalf("前两帧慢抓帧不应提前退避: d1=%v d2=%v", d1, d2)
	}
	if d3 != 170*time.Millisecond {
		t.Fatalf("第 3 帧连续慢抓帧应触发占空比退避至有效 220ms(扣50ms=170ms), got %v", d3)
	}

	// 6. 一旦检测到面板出现（Appearing/Active），立即退出 Idle 占空比退避并全速恢复 55ms 目标。
	if got := pacer.nextDelay(55*time.Millisecond, 25*time.Millisecond, MayhemPhaseAppearing, 24.0, true, true); got != 30*time.Millisecond {
		t.Fatalf("进入 Appearing 应立即恢复 55ms 扣时节拍(扣25ms=30ms), got %v", got)
	}
	// 退回 Idle 后连续慢帧计数已清零，正常恢复 180ms。
	if got := pacer.nextDelay(180*time.Millisecond, 10*time.Millisecond, MayhemPhaseIdle, 9.0, true, true); got != 170*time.Millisecond {
		t.Fatalf("恢复快速抓帧后 Idle 应回到 180ms 有效间隔(扣10ms=170ms), got %v", got)
	}
}

type hintedTimedMayhemCapturer struct {
	mu           sync.Mutex
	frames       []MayhemCapturedFrame
	idx          int
	perFrameWork time.Duration
	advanceClock func(time.Duration)
	hints        []mayhemCaptureHint
	doneCh       chan struct{}
	closed       bool
}

func (c *hintedTimedMayhemCapturer) EngineName() string { return "bitblt" }

func (c *hintedTimedMayhemCapturer) SetCaptureHint(hint mayhemCaptureHint) {
	c.mu.Lock()
	c.hints = append(c.hints, hint)
	c.mu.Unlock()
}

func (c *hintedTimedMayhemCapturer) Capture(_ *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	c.mu.Lock()
	if c.idx >= len(c.frames) {
		if !c.closed && c.doneCh != nil {
			c.closed = true
			close(c.doneCh)
		}
		c.mu.Unlock()
		return MayhemCapturedFrame{CaptureEngine: "bitblt"}, false, nil
	}
	f := c.frames[c.idx]
	c.idx++
	work := c.perFrameWork
	adv := c.advanceClock
	c.mu.Unlock()

	if work > 0 && adv != nil {
		adv(work)
	}
	return f, !f.View.Empty() || f.WindowFound, nil
}

func (c *hintedTimedMayhemCapturer) Close() {}

func (c *hintedTimedMayhemCapturer) snapshotHints() []mayhemCaptureHint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]mayhemCaptureHint(nil), c.hints...)
}

type recordedPollDelay struct {
	phase   MayhemRecognizerPhase
	elapsed time.Duration
	delay   time.Duration
}

func TestR327T32SubprocessLoopDeductsElapsedPassesHintsAndRecordsCaptureMs(t *testing.T) {
	rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	frameCards := paintPatternedCardSlots(rect, "old")
	vec0, ok0 := ExtractMayhemIconVector(frameCards, lay.Slots[0].IconRect)
	if !ok0 {
		t.Fatal("extract icon vector failed")
	}

	makeProbeSkippedFrame := func(capMs float64) MayhemCapturedFrame {
		return MayhemCapturedFrame{
			// 刻意留空 View：若未跳过 EvaluateMayhemGate，引擎会判为 BlackFrame 并累计 BlackFrames > 0。
			View:          MayhemPixelView{},
			GameRect:      rect,
			DPIScale:      1.5,
			WindowMode:    MayhemWindowModeBorderless,
			CaptureMs:     capMs,
			CaptureEngine: "bitblt",
			WindowFound:   true,
			Foreground:    true,
			ProbeSkipped:  true,
		}
	}
	makeCardFrame := func(capMs float64) MayhemCapturedFrame {
		return MayhemCapturedFrame{
			View:          frameCards,
			GameRect:      rect,
			DPIScale:      1.5,
			WindowMode:    MayhemWindowModeBorderless,
			CaptureMs:     capMs,
			CaptureEngine: "bitblt",
			WindowFound:   true,
			Foreground:    true,
		}
	}
	// 非黑均匀战场画面帧用于触发正常 !gate.Present 消失回到 Idle。
	battleImg := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	for i := 0; i < len(battleImg.Pix); i += 4 {
		battleImg.Pix[i], battleImg.Pix[i+1], battleImg.Pix[i+2], battleImg.Pix[i+3] = 56, 62, 70, 255
	}
	blankView := NewMayhemPixelViewFromImage(battleImg, image.Point{})
	makeBlankFrame := func(capMs float64) MayhemCapturedFrame {
		return MayhemCapturedFrame{
			View:          blankView,
			GameRect:      rect,
			DPIScale:      1.5,
			WindowMode:    MayhemWindowModeBorderless,
			CaptureMs:     capMs,
			CaptureEngine: "bitblt",
			WindowFound:   true,
			Foreground:    true,
		}
	}

	// 使用确定性虚拟单调时钟替代真实 time.Sleep，彻底避免 Windows 15.6ms 时钟粒度导致的偶发抖动失败。
	var clockNs atomic.Int64
	clockNs.Store(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC).UnixNano())
	virtualNow := func() time.Time {
		return time.Unix(0, clockNs.Load()).UTC()
	}
	advanceClock := func(d time.Duration) {
		clockNs.Add(int64(d))
	}

	capStub := &hintedTimedMayhemCapturer{
		perFrameWork: 22 * time.Millisecond,
		advanceClock: advanceClock,
		doneCh:       make(chan struct{}),
		frames: []MayhemCapturedFrame{
			makeProbeSkippedFrame(3.2), // 0: Idle 顶带快检未命中（跳过 EvaluateMayhemGate，不判黑屏但记 capture_ms）
			makeCardFrame(21.5),        // 1: Idle -> Appearing
			makeCardFrame(22.0),        // 2: Appearing -> Active (3 slots)
			makeCardFrame(21.8),        // 3: Active (3 slots) -> hint 应携带 Active + 3
			makeCardFrame(22.2),        // 4: Active (3 slots)
			makeBlankFrame(8.5),        // 5: Active absentStreak=1
			makeBlankFrame(8.2),        // 6: Active -> Disappear -> Idle
			makeProbeSkippedFrame(3.5), // 7: Idle -> hint 应切回 Idle 且再次跳过门禁重扫
		},
	}

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.IdlePollInterval = 60 * time.Millisecond
	engCfg.ActivePollInterval = 55 * time.Millisecond
	engCfg.Now = virtualNow

	var (
		delaysMu       sync.Mutex
		recordedDelays []recordedPollDelay
	)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	var exitCode atomic.Int32
	procDone := make(chan struct{})
	go func() {
		defer close(procDone)
		code := runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
			Capturer:        capStub,
			OCR:             &fakeMayhemOCR{available: false},
			EngineCfg:       &engCfg,
			MetricsInterval: time.Hour,
			Now:             virtualNow,
			PID:             5232,
			onPollDelay: func(phase MayhemRecognizerPhase, elapsed, delay time.Duration) {
				delaysMu.Lock()
				recordedDelays = append(recordedDelays, recordedPollDelay{
					phase:   phase,
					elapsed: elapsed,
					delay:   delay,
				})
				delaysMu.Unlock()
			},
		})
		exitCode.Store(int32(code))
		_ = outW.Close()
	}()

	reader := NewMayhemRecognizerLineReader(outR)
	if _, err := reader.ReadMessage(); err != nil {
		t.Fatalf("read ready: %v", err)
	}
	catLines, err := EncodeMayhemInitCatalogCommands([]MayhemCatalogEntry{
		{ID: 1001, Name: "终极循环往复", Rarity: MayhemRarityGold, IconVec: vec0[:]},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range catLines {
		if _, err := inW.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		Seq:         1,
		GameIDHash:  "t32gamehash",
		ChampionID:  61,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
	}); err != nil {
		t.Fatal(err)
	}

	var (
		msgsMu      sync.Mutex
		diagEvents  []MayhemRecognizerDiagEvent
		metricsEvts []MayhemRecognizerMetricsEvent
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			msg, rErr := reader.ReadMessage()
			if errors.Is(rErr, io.EOF) {
				return
			}
			if rErr != nil {
				return
			}
			msgsMu.Lock()
			if msg.Type == MayhemMsgDiag && msg.Diag != nil {
				diagEvents = append(diagEvents, *msg.Diag)
			}
			if msg.Type == MayhemMsgMetrics && msg.Metrics != nil {
				metricsEvts = append(metricsEvts, *msg.Metrics)
			}
			msgsMu.Unlock()
		}
	}()

	select {
	case <-capStub.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("等待脚本化截屏帧耗尽超时")
	}

	_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "t32-done"})
	_ = inW.Close()
	<-procDone
	<-readDone

	if exitCode.Load() != 0 {
		t.Fatalf("subprocess exit code = %d, want 0", exitCode.Load())
	}

	// 验证 CaptureHint 正确在 Idle -> Active(3) -> Idle 之间切换。
	hints := capStub.snapshotHints()
	if len(hints) < 8 {
		t.Fatalf("应收到至少 8 次 CaptureHint，实际=%d", len(hints))
	}
	if hints[0].Phase != MayhemPhaseIdle || hints[0].ActiveCardCount != 0 {
		t.Fatalf("首帧应为 Idle 提示，got %+v", hints[0])
	}
	sawActive3 := false
	for _, h := range hints {
		if h.Phase == MayhemPhaseActive && h.ActiveCardCount == 3 {
			sawActive3 = true
			break
		}
	}
	if !sawActive3 {
		t.Fatalf("进入 3 槽 Active 后应传递 ActiveCardCount=3 裁剪提示，实际 hints=%+v", hints)
	}
	lastHint := hints[7]
	if lastHint.Phase != MayhemPhaseIdle || lastHint.ActiveCardCount != 0 {
		t.Fatalf("面板消失后应切回 Idle 提示，got %+v", lastHint)
	}

	// 验证基于可控虚拟时钟的精确扣时：Active 目标 55ms、单帧工作 22ms，实际排程等待时长必须严格等于 33ms（零墙钟抖动）。
	delaysMu.Lock()
	delays := append([]recordedPollDelay(nil), recordedDelays...)
	delaysMu.Unlock()
	sawActiveDeducted := false
	sawIdleDeducted := false
	for _, d := range delays {
		if d.phase == MayhemPhaseActive && d.elapsed == 22*time.Millisecond {
			if d.delay != 33*time.Millisecond {
				t.Fatalf("Active 期扣时后等待时长=%v，期望精确 33ms (55ms-22ms)", d.delay)
			}
			sawActiveDeducted = true
		}
		if d.phase == MayhemPhaseIdle && d.elapsed == 22*time.Millisecond && d.delay == 38*time.Millisecond {
			sawIdleDeducted = true
		}
	}
	if !sawActiveDeducted {
		t.Fatalf("未观测到 Active 期 22ms 扣时样本: %+v", delays)
	}
	if !sawIdleDeducted {
		t.Fatalf("未观测到 Idle 期 22ms 扣时样本(60ms-22ms=38ms): %+v", delays)
	}

	// 验证 CaptureMs 同时进入 round_observed 诊断事件与最终 metrics 事件，且 ProbeSkipped 帧绝不触发黑屏误判。
	msgsMu.Lock()
	diags := append([]MayhemRecognizerDiagEvent(nil), diagEvents...)
	metrics := append([]MayhemRecognizerMetricsEvent(nil), metricsEvts...)
	msgsMu.Unlock()

	sawRoundCaptureMs := false
	for _, d := range diags {
		if d.Event == "mayhem_augment_round_observed" {
			if raw, ok := d.Payload["capture_ms"].(float64); ok && raw > 0 {
				sawRoundCaptureMs = true
			}
		}
	}
	if !sawRoundCaptureMs {
		t.Fatalf("mayhem_augment_round_observed 诊断事件缺少有效 capture_ms: %+v", diags)
	}
	if len(metrics) == 0 || metrics[0].CaptureP50Ms <= 0 {
		t.Fatalf("metrics 应汇总正数 captureP50Ms: %+v", metrics)
	}
	if metrics[0].BlackFrames != 0 {
		t.Fatalf("ProbeSkipped 帧已跳过 EvaluateMayhemGate，绝不应累加 BlackFrames: %+v", metrics[0])
	}
}

type backendCaptureScriptStep struct {
	bitbltFrame         MayhemPixelView
	printWindowFrame    MayhemPixelView
	exclusiveFullscreen bool
	captureMs           float64
	captureWork         time.Duration
	recognizeWork       time.Duration
}

type backendCaptureRecord struct {
	hint             mayhemCaptureHint
	probeSkipped     bool
	usedEngine       string
	bands            []image.Rectangle
	preferPWAfter    bool
	blackStreakAfter int
}

// backendDrivenMayhemCapturer 将真实 mayhemCaptureBackendState.captureWithOps 接入识别子进程循环，
// 用于端到端验证 ForceFullBand 提示如何驱动截屏器跳过 ProbeSkipped 并解锁引擎降频状态。
type backendDrivenMayhemCapturer struct {
	mu      sync.Mutex
	rect    MayhemRecognizerRect
	backend mayhemCaptureBackendState
	hint    mayhemCaptureHint
	steps   []backendCaptureScriptStep
	idx     int
	records []backendCaptureRecord

	advanceClock            func(time.Duration)
	pendingRecognizeAdvance *atomic.Int64
	engineFrameStarted      *atomic.Bool
	doneCh                  chan struct{}
	closed                  bool
}

func (c *backendDrivenMayhemCapturer) EngineName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.backend.engineName == "" {
		return "bitblt"
	}
	return c.backend.engineName
}

func (c *backendDrivenMayhemCapturer) SetCaptureHint(hint mayhemCaptureHint) {
	c.mu.Lock()
	c.hint = hint
	c.mu.Unlock()
}

func (c *backendDrivenMayhemCapturer) Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	c.mu.Lock()
	if c.idx >= len(c.steps) {
		if !c.closed && c.doneCh != nil {
			c.closed = true
			close(c.doneCh)
		}
		engineName := c.backend.engineName
		c.mu.Unlock()
		return MayhemCapturedFrame{CaptureEngine: engineName}, false, nil
	}
	step := c.steps[c.idx]
	c.idx++
	hint := c.hint
	rect := c.rect
	adv := c.advanceClock
	pendingAdv := c.pendingRecognizeAdvance
	frameStarted := c.engineFrameStarted

	var bandsMu sync.Mutex
	var seenBands []image.Rectangle
	cropRect := func(full MayhemPixelView, band image.Rectangle) (MayhemPixelView, bool) {
		if full.Empty() {
			return MayhemPixelView{}, false
		}
		img := image.NewNRGBA(image.Rect(0, 0, band.Dx(), band.Dy()))
		for y := band.Min.Y; y < band.Max.Y; y++ {
			for x := band.Min.X; x < band.Max.X; x++ {
				r, g, b, ok := full.PixelRGB(x, y)
				if ok {
					img.SetNRGBA(x-band.Min.X, y-band.Min.Y, color.NRGBA{R: r, G: g, B: b, A: 255})
				}
			}
		}
		return NewMayhemPixelViewFromImage(img, band.Min), true
	}

	view, usedEngine, probeSkipped, ok := c.backend.captureWithOps(
		rect,
		step.exclusiveFullscreen,
		hint,
		geom,
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			bandsMu.Lock()
			seenBands = append(seenBands, band)
			bandsMu.Unlock()
			return cropRect(step.bitbltFrame, band)
		},
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			bandsMu.Lock()
			seenBands = append(seenBands, band)
			bandsMu.Unlock()
			return cropRect(step.printWindowFrame, band)
		},
	)
	bandsMu.Lock()
	bandsCopy := append([]image.Rectangle(nil), seenBands...)
	bandsMu.Unlock()
	c.records = append(c.records, backendCaptureRecord{
		hint:             hint,
		probeSkipped:     probeSkipped,
		usedEngine:       usedEngine,
		bands:            bandsCopy,
		preferPWAfter:    c.backend.preferPrintWindow,
		blackStreakAfter: c.backend.blackStreak,
	})
	c.mu.Unlock()

	if step.captureWork > 0 && adv != nil {
		adv(step.captureWork)
	}
	if pendingAdv != nil && frameStarted != nil {
		frameStarted.Store(false)
		pendingAdv.Store(int64(step.recognizeWork))
	}

	return MayhemCapturedFrame{
		View:          view,
		GameRect:      rect,
		DPIScale:      1.0,
		WindowMode:    MayhemWindowModeBorderless,
		CaptureMs:     step.captureMs,
		CaptureEngine: usedEngine,
		WindowFound:   true,
		Foreground:    true,
		ProbeSkipped:  probeSkipped,
	}, ok, nil
}

func (c *backendDrivenMayhemCapturer) Close() {}

func (c *backendDrivenMayhemCapturer) snapshotRecords() []backendCaptureRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]backendCaptureRecord(nil), c.records...)
}

func TestR327T32ForceFullBandUnlocksIdleThrottlingBackTo180ms(t *testing.T) {
	rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	fullBand, okFull := ComputeMayhemCaptureUnionBand(rect, nil)
	probeBand, okProbe := ComputeMayhemCaptureProbeBand(rect, nil)
	if !okFull || !okProbe {
		t.Fatalf("计算截屏带失败: full=%v probe=%v", okFull, okProbe)
	}

	makeUniformFullFrame := func(r, g, b uint8) MayhemPixelView {
		img := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, 255
		}
		return NewMayhemPixelViewFromImage(img, image.Point{})
	}

	blackFrame := makeUniformFullFrame(0, 0, 0)
	// RGB(6,6,6) 亮度为 6.0，精确落在截屏器判黑阈值(4.0)与引擎判黑阈值(8.0)之间，用于复现黑屏淡入阈值差。
	dimFadeFrame := makeUniformFullFrame(6, 6, 6)
	brightIdleFrame := makeUniformFullFrame(64, 70, 82)
	cardFrame := paintPatternedCardSlots(rect, "old")

	runScenario := func(
		t *testing.T,
		initialBackend mayhemCaptureBackendState,
		engCfg MayhemEngineConfig,
		steps []backendCaptureScriptStep,
	) ([]backendCaptureRecord, []recordedPollDelay) {
		t.Helper()

		var clockNs atomic.Int64
		clockNs.Store(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC).UnixNano())
		virtualNow := func() time.Time {
			return time.Unix(0, clockNs.Load()).UTC()
		}
		advanceClock := func(d time.Duration) {
			clockNs.Add(int64(d))
		}
		var pendingRecognizeAdvance atomic.Int64
		var engineFrameStarted atomic.Bool
		// 仅在 ProcessFrame 内按脚本推进识别耗时，使单帧耗时与节拍扣时完全确定、零墙钟抖动。
		engCfg.Now = func() time.Time {
			if pendingRecognizeAdvance.Load() > 0 {
				if engineFrameStarted.CompareAndSwap(false, true) {
					return virtualNow()
				}
				if adv := pendingRecognizeAdvance.Swap(0); adv > 0 {
					advanceClock(time.Duration(adv))
				}
			}
			return virtualNow()
		}

		capStub := &backendDrivenMayhemCapturer{
			rect:                    rect,
			backend:                 initialBackend,
			steps:                   steps,
			advanceClock:            advanceClock,
			pendingRecognizeAdvance: &pendingRecognizeAdvance,
			engineFrameStarted:      &engineFrameStarted,
			doneCh:                  make(chan struct{}),
		}

		var (
			delaysMu       sync.Mutex
			recordedDelays []recordedPollDelay
		)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()

		var exitCode atomic.Int32
		procDone := make(chan struct{})
		go func() {
			defer close(procDone)
			code := runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        capStub,
				OCR:             &fakeMayhemOCR{available: false},
				EngineCfg:       &engCfg,
				MetricsInterval: time.Hour,
				Now:             virtualNow,
				PID:             5233,
				onPollDelay: func(phase MayhemRecognizerPhase, elapsed, delay time.Duration) {
					delaysMu.Lock()
					recordedDelays = append(recordedDelays, recordedPollDelay{
						phase:   phase,
						elapsed: elapsed,
						delay:   delay,
					})
					delaysMu.Unlock()
				},
			})
			exitCode.Store(int32(code))
			_ = outW.Close()
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		if _, err := reader.ReadMessage(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:         MayhemCmdStart,
			Seq:         1,
			GameIDHash:  "t32unlock",
			ChampionID:  61,
			OverlayEmit: true,
			Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		}); err != nil {
			t.Fatal(err)
		}

		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				if _, err := reader.ReadMessage(); err != nil {
					return
				}
			}
		}()

		select {
		case <-capStub.doneCh:
		case <-time.After(15 * time.Second):
			t.Fatal("等待脚本化帧耗尽超时")
		}

		_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "t32-unlock-done"})
		_ = inW.Close()
		<-procDone
		<-readDone

		if exitCode.Load() != 0 {
			t.Fatalf("subprocess exit code = %d, want 0", exitCode.Load())
		}

		delaysMu.Lock()
		delays := append([]recordedPollDelay(nil), recordedDelays...)
		delaysMu.Unlock()
		return capStub.snapshotRecords(), delays
	}

	t.Run("黑屏淡入阈值差(4<luma<=8)触发ForceFullBand解锁1000ms回到180ms", func(t *testing.T) {
		engCfg := defaultMayhemProcEngineConfig()
		if engCfg.IdlePollInterval != 180*time.Millisecond || engCfg.BlackFramePauseCount != 15 || engCfg.BlackFrameHeavyPauseCount != 30 {
			t.Fatalf("前置默认配置不符预期: idle=%v blackPause=%d heavy=%d", engCfg.IdlePollInterval, engCfg.BlackFramePauseCount, engCfg.BlackFrameHeavyPauseCount)
		}
		// 保留该子测试聚焦 1000ms 黑屏降频解锁链路（R329 T59 分级阈值本身由 TestR329T59* 单独全量验证）。
		engCfg.BlackFramePauseCount = 10
		engCfg.BlackFrameHeavyPauseCount = 10
		engCfg.BlackFrameMildPauseInterval = 0

		var steps []backendCaptureScriptStep
		// 帧 0..9：连续 10 帧全黑（exclusiveFullscreen=true 避免 PrintWindow 切换），引擎进入 1000ms 降频态。
		for i := 0; i < 10; i++ {
			steps = append(steps, backendCaptureScriptStep{
				bitbltFrame:         blackFrame,
				exclusiveFullscreen: true,
				captureMs:           4.0,
				captureWork:         10 * time.Millisecond,
			})
		}
		// 帧 10：暗灰淡入帧 RGB(6,6,6)，截屏器均值 6.0>4.0 清零 s.blackStreak，但引擎 maxLuma 6.0<=8.0 仍判黑维持 1000ms。
		steps = append(steps, backendCaptureScriptStep{
			bitbltFrame:         dimFadeFrame,
			exclusiveFullscreen: true,
			captureMs:           4.0,
			captureWork:         10 * time.Millisecond,
		})
		// 帧 11：恢复正常明亮画面，截屏器 s.blackStreak=0 但 proc 必须下发 ForceFullBand=true 强制完整带解锁回 180ms。
		steps = append(steps, backendCaptureScriptStep{
			bitbltFrame:         brightIdleFrame,
			exclusiveFullscreen: true,
			captureMs:           4.0,
			captureWork:         10 * time.Millisecond,
		})
		// 帧 12：解锁后下一帧正常明亮画面应自动关闭 ForceFullBand 并恢复轻量 ProbeSkipped，稳态保持 180ms。
		steps = append(steps, backendCaptureScriptStep{
			bitbltFrame:         brightIdleFrame,
			exclusiveFullscreen: true,
			captureMs:           3.0,
			captureWork:         10 * time.Millisecond,
		})

		records, delays := runScenario(t, mayhemCaptureBackendState{engineName: "bitblt"}, engCfg, steps)
		if len(records) != len(steps) || len(delays) < len(steps) {
			t.Fatalf("采样记录不足: records=%d delays=%d want=%d", len(records), len(delays), len(steps))
		}

		// 验证第 10 帧进入 1000ms 降频（1000ms - 10ms = 990ms）。
		if got := delays[9].delay + delays[9].elapsed; got != time.Second {
			t.Fatalf("第 10 帧全黑应进入 1000ms 降频: got effective=%v (%+v)", got, delays[9])
		}
		// 验证暗灰淡入帧清零了截屏器 blackStreak，但引擎仍锁在 1000ms。
		if records[10].blackStreakAfter != 0 {
			t.Fatalf("暗灰淡入帧(luma=6)应清零截屏器 blackStreak，实际=%d", records[10].blackStreakAfter)
		}
		if got := delays[10].delay + delays[10].elapsed; got != time.Second {
			t.Fatalf("暗灰淡入帧引擎仍应处于 1000ms 降频: got effective=%v (%+v)", got, delays[10])
		}
		// 关键验证：明亮首帧必须下发 ForceFullBand=true、强制截完整带不跳过门禁，且节拍立即解锁回 180ms。
		if !records[11].hint.ForceFullBand || records[11].probeSkipped {
			t.Fatalf("暗灰淡入后的明亮首帧必须 ForceFullBand=true 且不跳过门禁: %+v", records[11])
		}
		if len(records[11].bands) != 1 || records[11].bands[0] != fullBand {
			t.Fatalf("解锁帧应直接单次截取完整并集带: bands=%v want=%v", records[11].bands, fullBand)
		}
		if got := delays[11].delay + delays[11].elapsed; got != 180*time.Millisecond {
			t.Fatalf("解锁帧结束后应立即回到 180ms 节拍: got effective=%v (%+v)", got, delays[11])
		}
		// 稳态验证：解锁后的下一帧必须恢复轻量 ProbeSkipped 并维持 180ms 节拍。
		if records[12].hint.ForceFullBand || !records[12].probeSkipped {
			t.Fatalf("解锁后的稳态明亮帧应关闭 ForceFullBand 并恢复 ProbeSkipped: %+v", records[12])
		}
		if len(records[12].bands) != 1 || records[12].bands[0] != probeBand {
			t.Fatalf("稳态明亮帧应恢复顶带快检: bands=%v want=%v", records[12].bands, probeBand)
		}
		if got := delays[12].delay + delays[12].elapsed; got != 180*time.Millisecond {
			t.Fatalf("恢复 ProbeSkipped 后应维持 180ms 节拍: got effective=%v (%+v)", got, delays[12])
		}
	})

	t.Run("PrintWindow连黑5帧清零blackStreak触发ForceFullBand解锁1000ms回到180ms", func(t *testing.T) {
		engCfg := defaultMayhemProcEngineConfig()
		// 将引擎黑屏降频门槛对齐到 PrintWindow 连黑退出阈值(5)，纯正隔离 PrintWindow 归零路径（零阈值差依赖）。
		engCfg.BlackFramePauseCount = mayhemPrintWindowProbeEvery
		engCfg.BlackFrameHeavyPauseCount = mayhemPrintWindowProbeEvery
		engCfg.BlackFrameMildPauseInterval = 0

		var steps []backendCaptureScriptStep
		// 帧 0..4：处于 preferPrintWindow=true 下连续 5 帧全黑，第 5 帧同时把 s.preferPrintWindow/s.blackStreak 清零并让引擎进入 1000ms。
		for i := 0; i < mayhemPrintWindowProbeEvery; i++ {
			steps = append(steps, backendCaptureScriptStep{
				bitbltFrame:      blackFrame,
				printWindowFrame: blackFrame,
				captureMs:        4.0,
				captureWork:      10 * time.Millisecond,
			})
		}
		// 帧 5：无需暗灰过渡，直接恢复明亮画面；截屏器已退出 PrintWindow 且 blackStreak=0，依靠 ForceFullBand=true 强制完整带解锁。
		steps = append(steps, backendCaptureScriptStep{
			bitbltFrame:      brightIdleFrame,
			printWindowFrame: brightIdleFrame,
			captureMs:        4.0,
			captureWork:      10 * time.Millisecond,
		})
		// 帧 6：解锁后恢复轻量 ProbeSkipped 且保持 180ms 节拍。
		steps = append(steps, backendCaptureScriptStep{
			bitbltFrame:      brightIdleFrame,
			printWindowFrame: brightIdleFrame,
			captureMs:        3.0,
			captureWork:      10 * time.Millisecond,
		})

		records, delays := runScenario(
			t,
			mayhemCaptureBackendState{engineName: "printwindow", preferPrintWindow: true},
			engCfg,
			steps,
		)
		if len(records) != len(steps) || len(delays) < len(steps) {
			t.Fatalf("采样记录不足: records=%d delays=%d want=%d", len(records), len(delays), len(steps))
		}

		// 验证第 5 帧退出 PrintWindow 并清零 s.blackStreak，同时引擎已进入 1000ms 降频。
		if records[4].preferPWAfter || records[4].blackStreakAfter != 0 {
			t.Fatalf("PrintWindow 连黑 5 帧后应退出 preferPrintWindow 并清零 blackStreak: %+v", records[4])
		}
		if got := delays[4].delay + delays[4].elapsed; got != time.Second {
			t.Fatalf("第 5 帧全黑后引擎应进入 1000ms 降频: got effective=%v (%+v)", got, delays[4])
		}
		// 关键验证：第 6 帧明亮首帧强制完整带解锁，立即回到 180ms 节拍。
		if !records[5].hint.ForceFullBand || records[5].probeSkipped || records[5].usedEngine != "bitblt" {
			t.Fatalf("PrintWindow 退回清零后的明亮首帧必须 ForceFullBand=true 且切回 bitblt 完整带: %+v", records[5])
		}
		if len(records[5].bands) != 1 || records[5].bands[0] != fullBand {
			t.Fatalf("解锁帧应直接单次截取完整并集带: bands=%v want=%v", records[5].bands, fullBand)
		}
		if got := delays[5].delay + delays[5].elapsed; got != 180*time.Millisecond {
			t.Fatalf("解锁帧结束后应立即回到 180ms 节拍: got effective=%v (%+v)", got, delays[5])
		}
		// 稳态验证：第 7 帧自动恢复轻量 ProbeSkipped 并维持 180ms 节拍。
		if records[6].hint.ForceFullBand || !records[6].probeSkipped {
			t.Fatalf("解锁后的稳态明亮帧应关闭 ForceFullBand 并恢复 ProbeSkipped: %+v", records[6])
		}
		if len(records[6].bands) != 1 || records[6].bands[0] != probeBand {
			t.Fatalf("稳态明亮帧应恢复顶带快检: bands=%v want=%v", records[6].bands, probeBand)
		}
		if got := delays[6].delay + delays[6].elapsed; got != 180*time.Millisecond {
			t.Fatalf("恢复 ProbeSkipped 后应维持 180ms 节拍: got effective=%v (%+v)", got, delays[6])
		}
	})

	t.Run("Active慢帧降频360ms退回Idle触发ForceFullBand解锁回到180ms", func(t *testing.T) {
		engCfg := defaultMayhemProcEngineConfig()
		if engCfg.IdlePollInterval != 180*time.Millisecond || engCfg.ActivePollInterval != 55*time.Millisecond {
			t.Fatalf("前置默认配置不符预期: idle=%v active=%v", engCfg.IdlePollInterval, engCfg.ActivePollInterval)
		}

		steps := []backendCaptureScriptStep{
			// 帧 0..1：两帧合成 3 槽选卡帧进入 Active。
			{bitbltFrame: cardFrame, captureMs: 4.0, captureWork: 10 * time.Millisecond},
			{bitbltFrame: cardFrame, captureMs: 4.0, captureWork: 10 * time.Millisecond},
			// 帧 2..4：Active 连续 3 帧慢识别(60ms > 50ms 预算)，触发 engine.throttled=true；CaptureMs 仅 4ms 排除 pacer 退避。
			{bitbltFrame: cardFrame, captureMs: 4.0, recognizeWork: 60 * time.Millisecond},
			{bitbltFrame: cardFrame, captureMs: 4.0, recognizeWork: 60 * time.Millisecond},
			{bitbltFrame: cardFrame, captureMs: 4.0, recognizeWork: 60 * time.Millisecond},
			// 帧 5..6：选卡消失退回 Idle（仍处于慢帧高负载期），使引擎带着 throttled=true 回到 Idle -> 360ms。
			{bitbltFrame: brightIdleFrame, captureMs: 4.0, recognizeWork: 60 * time.Millisecond},
			{bitbltFrame: brightIdleFrame, captureMs: 4.0, recognizeWork: 60 * time.Millisecond},
			// 帧 7：负载恢复正常（快帧），此时无黑屏但 Idle SuggestedPollInterval=360ms > 180ms，必须 ForceFullBand=true 解锁回 180ms。
			{bitbltFrame: brightIdleFrame, captureMs: 4.0, captureWork: 10 * time.Millisecond},
			// 帧 8：解锁后的稳态明亮帧恢复 ProbeSkipped，节拍保持 180ms。
			{bitbltFrame: brightIdleFrame, captureMs: 3.0, captureWork: 10 * time.Millisecond},
		}

		records, delays := runScenario(t, mayhemCaptureBackendState{engineName: "bitblt"}, engCfg, steps)
		if len(records) != len(steps) || len(delays) < len(steps) {
			t.Fatalf("采样记录不足: records=%d delays=%d want=%d", len(records), len(delays), len(steps))
		}

		// 验证第 7 帧（索引 6）已回到 Idle 且处于 360ms 慢帧降频态（180ms * 2 = 360ms）。
		if delays[6].phase != MayhemPhaseIdle {
			t.Fatalf("帧 6 消失后应回到 Idle，实际 phase=%v", delays[6].phase)
		}
		if got := delays[6].delay + delays[6].elapsed; got != 360*time.Millisecond {
			t.Fatalf("带着 engine.throttled 回到 Idle 时应处于 360ms 降频: got effective=%v (%+v)", got, delays[6])
		}
		// 关键验证：帧 7 尽管非黑且截屏器 blackStreak=0，仍必须靠 SuggestedPollInterval>IdlePollInterval 触发 ForceFullBand=true 并解除 360ms 慢帧降频。
		// R329 T59 启用 SuspendedIdlePollInterval=100ms 后，刚收起 20s 窗内解锁立即进入 100ms 顶带快检（不再卡死在 360ms）。
		wantUnlocked := engCfg.IdlePollInterval
		if engCfg.SuspendedIdlePollInterval > 0 && engCfg.SuspendedIdlePollInterval < wantUnlocked {
			wantUnlocked = engCfg.SuspendedIdlePollInterval
		}
		if !records[7].hint.ForceFullBand || records[7].probeSkipped {
			t.Fatalf("Idle 360ms 降频恢复首帧必须 ForceFullBand=true 且不跳过门禁: %+v", records[7])
		}
		if len(records[7].bands) != 1 || records[7].bands[0] != fullBand {
			t.Fatalf("慢帧降频解锁帧应直接单次截取完整并集带: bands=%v want=%v", records[7].bands, fullBand)
		}
		if got := delays[7].delay + delays[7].elapsed; got != wantUnlocked {
			t.Fatalf("快帧消费后应立即解除 throttled 并回到 %v 节拍: got effective=%v (%+v)", wantUnlocked, got, delays[7])
		}
		// 稳态验证：帧 8 自动关闭 ForceFullBand 并恢复轻量 ProbeSkipped，节拍维持解锁后的预期间隔。
		if records[8].hint.ForceFullBand || !records[8].probeSkipped {
			t.Fatalf("解锁后的稳态 Idle 帧应关闭 ForceFullBand 并恢复 ProbeSkipped: %+v", records[8])
		}
		if len(records[8].bands) != 1 || records[8].bands[0] != probeBand {
			t.Fatalf("稳态 Idle 帧应恢复顶带快检: bands=%v want=%v", records[8].bands, probeBand)
		}
		if got := delays[8].delay + delays[8].elapsed; got != wantUnlocked {
			t.Fatalf("恢复 ProbeSkipped 后应维持 %v 节拍: got effective=%v (%+v)", wantUnlocked, got, delays[8])
		}
	})
}
