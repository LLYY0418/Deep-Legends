package main

import (
	"errors"
	"image"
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

	// 5. Idle 连续慢抓帧占空比自保护：连超 3 帧 40ms 抓帧自动放宽至 320ms（≤12.5% 占空比），保证整体 CPU 不升反降。
	d1 := pacer.nextDelay(180*time.Millisecond, 40*time.Millisecond, MayhemPhaseIdle, 40.0, true, true)
	d2 := pacer.nextDelay(180*time.Millisecond, 40*time.Millisecond, MayhemPhaseIdle, 40.0, true, true)
	d3 := pacer.nextDelay(180*time.Millisecond, 40*time.Millisecond, MayhemPhaseIdle, 40.0, true, true)
	if d1 != 140*time.Millisecond || d2 != 140*time.Millisecond {
		t.Fatalf("前两帧慢抓帧不应提前退避: d1=%v d2=%v", d1, d2)
	}
	if d3 != 280*time.Millisecond {
		t.Fatalf("第 3 帧连续慢抓帧应触发占空比退避至有效 320ms(扣40ms=280ms), got %v", d3)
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
	hints        []mayhemCaptureHint
	captureTimes []time.Time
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
	now := time.Now()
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
	c.captureTimes = append(c.captureTimes, now)
	c.mu.Unlock()

	if work > 0 {
		time.Sleep(work)
	}
	return f, !f.View.Empty() || f.WindowFound, nil
}

func (c *hintedTimedMayhemCapturer) Close() {}

func (c *hintedTimedMayhemCapturer) snapshot() ([]mayhemCaptureHint, []time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hints := append([]mayhemCaptureHint(nil), c.hints...)
	times := append([]time.Time(nil), c.captureTimes...)
	return hints, times
}

func TestR327T32SubprocessLoopDeductsElapsedPassesHintsAndRecordsCaptureMs(t *testing.T) {
	rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	frameCards := paintPatternedCardSlots(rect, "old")
	vec0, ok0 := ExtractMayhemIconVector(frameCards, lay.Slots[0].IconRect)
	if !ok0 {
		t.Fatal("extract icon vector failed")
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

	capStub := &hintedTimedMayhemCapturer{
		perFrameWork: 22 * time.Millisecond,
		doneCh:       make(chan struct{}),
		frames: []MayhemCapturedFrame{
			makeCardFrame(21.5), // 1: Idle -> Appearing
			makeCardFrame(22.0), // 2: Appearing -> Active (3 slots)
			makeCardFrame(21.8), // 3: Active (3 slots) -> hint 应携带 Active + 3
			makeCardFrame(22.2), // 4: Active (3 slots)
			makeBlankFrame(8.5), // 5: Active absentStreak=1
			makeBlankFrame(8.2), // 6: Active -> Disappear -> Idle
			makeBlankFrame(7.9), // 7: Idle -> hint 应切回 Idle
		},
	}

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.IdlePollInterval = 60 * time.Millisecond
	engCfg.ActivePollInterval = 55 * time.Millisecond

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
			PID:             5232,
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
	hints, capTimes := capStub.snapshot()
	if len(hints) < 7 {
		t.Fatalf("应收到至少 7 次 CaptureHint，实际=%d", len(hints))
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
	lastHint := hints[6]
	if lastHint.Phase != MayhemPhaseIdle || lastHint.ActiveCardCount != 0 {
		t.Fatalf("面板消失后应切回 Idle 提示，got %+v", lastHint)
	}

	// 验证 Active 期扣时生效：目标 55ms、每帧工作 22ms，实际相邻帧间隔应远小于未扣时的 77ms（留宽松 CI 抖动边界）。
	if len(capTimes) >= 4 {
		activeGap := capTimes[3].Sub(capTimes[2])
		// 若未扣时则为 22 + 55 = 77ms+；扣时后理想为 ~55ms。这里验证它落在合理区间 [40ms, 74ms]。
		if activeGap < 40*time.Millisecond || activeGap >= 75*time.Millisecond {
			t.Fatalf("Active 期扣时后有效间隔=%v，预期贴近 55ms 且低于未扣时的 77ms", activeGap)
		}
	}

	// 验证 CaptureMs 同时进入 round_observed 诊断事件与最终 metrics 事件。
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
}
