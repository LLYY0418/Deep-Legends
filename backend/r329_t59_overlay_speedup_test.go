package main

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// R329 T59：海克斯大乱斗三选一叠加层首现提速（≤500ms）全套离线自动化单测。
// 严格仅读取 backend/testdata/ 内脱敏夹具，绝不访问 docs/，绝不含任何玩家昵称。

// r329CropFullView 将完整或局部像素视图裁剪到指定 band 矩形（与真实 BitBlt 区域语义一致）。
func r329CropViewToBand(src MayhemPixelView, band image.Rectangle) (MayhemPixelView, bool) {
	if src.Empty() || band.Empty() {
		return MayhemPixelView{}, false
	}
	img := image.NewNRGBA(image.Rect(0, 0, band.Dx(), band.Dy()))
	for y := band.Min.Y; y < band.Max.Y; y++ {
		for x := band.Min.X; x < band.Max.X; x++ {
			r, g, b, ok := src.PixelRGB(x, y)
			if ok {
				img.SetNRGBA(x-band.Min.X, y-band.Min.Y, color.NRGBA{R: r, G: g, B: b, A: 255})
			}
		}
	}
	return NewMayhemPixelViewFromImage(img, band.Min), true
}

// r329T59CapturerStep 定义离线回放中单帧的画面、模拟抓帧耗时与识别耗时。
type r329T59CapturerStep struct {
	view          MayhemPixelView
	probeCapMs    float64 // 顶带截屏耗时
	fullCapMs     float64 // 完整带截屏耗时
	ocrTitles     map[int]string
	advanceBefore time.Duration // 模拟抓帧前由外部步进的时钟（为空时使用 pacer 真实 delay）
}

type r329T59CaptureLog struct {
	hint           mayhemCaptureHint
	bands          []image.Rectangle
	probeSkipped   bool
	probeHit       bool
	probeCardCount int
	captureMs      float64
}

// r329T59ScriptedCapturer 将真实 mayhemCaptureBackendState.captureWithOpsResult 接入子进程主循环，
// 并按真实截屏次数累加虚拟时钟与 CaptureMs，用于端到端验证热跟拍、3 卡宽单次 BitBlt 与首现全链路耗时指标。
type r329T59ScriptedCapturer struct {
	mu           sync.Mutex
	rect         MayhemRecognizerRect
	backend      mayhemCaptureBackendState
	hint         mayhemCaptureHint
	steps        []r329T59CapturerStep
	idx          int
	logs         []r329T59CaptureLog
	advanceClock func(time.Duration)
	onStep       func(stepIdx int, step r329T59CapturerStep)
	doneCh       chan struct{}
	closed       bool
}

func (c *r329T59ScriptedCapturer) EngineName() string { return "bitblt" }

func (c *r329T59ScriptedCapturer) SetCaptureHint(hint mayhemCaptureHint) {
	c.mu.Lock()
	c.hint = hint
	c.mu.Unlock()
}

func (c *r329T59ScriptedCapturer) Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	c.mu.Lock()
	if c.idx >= len(c.steps) {
		if !c.closed && c.doneCh != nil {
			c.closed = true
			close(c.doneCh)
		}
		c.mu.Unlock()
		return MayhemCapturedFrame{CaptureEngine: "bitblt"}, false, nil
	}
	stepIdx := c.idx
	step := c.steps[c.idx]
	c.idx++
	hint := c.hint
	rect := c.rect
	adv := c.advanceClock
	onStep := c.onStep

	if onStep != nil {
		onStep(stepIdx, step)
	}

	// 使用局部互斥锁同步截屏回调中的区域与耗时记录，避免在已持有 c.mu 时重入。
	var capture_mu sync.Mutex
	var seenBands []image.Rectangle
	var totalCapMs float64
	res := c.backend.captureWithOpsResult(
		rect,
		false,
		hint,
		geom,
		func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool) {
			capture_mu.Lock()
			seenBands = append(seenBands, band)
			if useProbeDIB {
				totalCapMs += step.probeCapMs
			} else {
				totalCapMs += step.fullCapMs
			}
			capture_mu.Unlock()
			return r329CropViewToBand(step.view, band)
		},
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			capture_mu.Lock()
			seenBands = append(seenBands, band)
			totalCapMs += step.fullCapMs
			capture_mu.Unlock()
			return r329CropViewToBand(step.view, band)
		},
	)
	capture_mu.Lock()
	bands_copy := append([]image.Rectangle(nil), seenBands...)
	cap_ms := totalCapMs
	capture_mu.Unlock()
	c.logs = append(c.logs, r329T59CaptureLog{
		hint:           hint,
		bands:          bands_copy,
		probeSkipped:   res.probeSkipped,
		probeHit:       res.probeHit,
		probeCardCount: res.probeCardCount,
		captureMs:      cap_ms,
	})
	c.mu.Unlock()

	if adv != nil && cap_ms > 0 {
		adv(time.Duration(cap_ms * float64(time.Millisecond)))
	}

	return MayhemCapturedFrame{
		View:           res.view,
		GameRect:       rect,
		DPIScale:       1.75,
		WindowMode:     MayhemWindowModeBorderless,
		CaptureMs:      cap_ms,
		CaptureEngine:  res.usedEngine,
		WindowFound:    true,
		Foreground:     true,
		ProbeSkipped:   res.probeSkipped,
		ProbeHit:       res.probeHit,
		ProbeCardCount: res.probeCardCount,
	}, res.captured, nil
}

func (c *r329T59ScriptedCapturer) Close() {}

func (c *r329T59ScriptedCapturer) snapshotLogs() []r329T59CaptureLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]r329T59CaptureLog(nil), c.logs...)
}

// TestR329T59HotFollowAndR325AppearGlowReplay 验收第 1/2/6 项：
// 1. 回放真实 R325 开局流光序列（v1-007.67s -> 007.7s -> 007.83s -> 008.0s -> 008.20s），模拟 2.8K 35ms/55ms 抓帧耗时；
// 2. 验证 35ms 纯 Idle 顶带截屏不再永久锁死 400ms（维持 180ms）；
// 3. 验证流光首帧 probeHit=true 按 3 卡宽升级且立刻进入 55ms 热跟拍；后续热跟拍帧仅单次 3 卡宽 BitBlt（零双采）；
// 4. 验证 probe_to_emit_ms <= 450ms、gate_to_emit_ms > 0、fade_wait_ms > 0、idle_poll_ms == 180、appear_frames >= 1，且 0 次全 loading 骨架；
// 5. 验证顶带误报连续 2 帧未命中时立即退出热跟拍，零常规 CPU 增量。
func TestR329T59HotFollowAndR325AppearGlowReplay(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	byBase := make(map[string]loadedR325Fixture, len(fixtures))
	for _, fx := range fixtures {
		byBase[filepath.Base(fx.item.File)] = fx
	}
	f0, ok0 := byBase["v1-007.67s-appear-0.jpg"]
	f1, ok1 := byBase["v1-007.7s-appear-1.jpg"]
	fMid, okMid := byBase["v1-007.83s-appear-mid.jpg"]
	f2, ok2 := byBase["v1-008.0s-appear-2.jpg"]
	fClear, okClear := byBase["v1-008.20s-tooltip-off.jpg"]
	if !ok0 || !ok1 || !okMid || !ok2 || !okClear {
		t.Fatalf("missing required R325 appear fixtures: 0=%v 1=%v mid=%v 2=%v clear=%v", ok0, ok1, okMid, ok2, okClear)
	}
	rect := f2.item.GameRect
	band3, okBand3 := ComputeMayhemCaptureBandForCount(rect, 3, nil)
	probeBand, okProbe := ComputeMayhemCaptureProbeBand(rect, nil)
	if !okBand3 || !okProbe {
		t.Fatalf("compute capture bands failed: band3=%v probe=%v", okBand3, okProbe)
	}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	t.Run("R325GlowSequenceHotFollowUnder450msAndNoDoubleBitBlt", func(t *testing.T) {
		var clockNs atomic.Int64
		clockNs.Store(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).UnixNano())
		virtualNow := func() time.Time { return time.Unix(0, clockNs.Load()).UTC() }
		advanceClock := func(d time.Duration) { clockNs.Add(int64(d)) }

		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "闪现向前", 1: "黄金回响", 2: "魔能释放"})

		// 在真实时间推进上：每帧结束后把 pacer 返回的 nextDelay 推进进虚拟时钟，精确还原端到端墙钟耗时。
		steps := []r329T59CapturerStep{
			{view: f0.view, probeCapMs: 35, fullCapMs: 55},     // 0: Idle 1 (35ms)
			{view: f0.view, probeCapMs: 35, fullCapMs: 55},     // 1: Idle 2 (35ms)
			{view: f0.view, probeCapMs: 35, fullCapMs: 55},     // 2: Idle 3 (35ms, 3*4.5<180 保持 180ms)
			{view: f0.view, probeCapMs: 35, fullCapMs: 55},     // 3: Idle 4 (35ms, 保持 180ms)
			{view: f1.view, probeCapMs: 35, fullCapMs: 50},     // 4: 流光首帧 probeHit=true(3槽), gate=false -> 切热跟拍 55ms
			{view: fMid.view, probeCapMs: 35, fullCapMs: 50},   // 5: 流光中段 ForceFullBand=true + CandidateCardCount=3 -> 单次 3 卡宽 BitBlt!
			{view: f2.view, probeCapMs: 35, fullCapMs: 50},     // 6: 首次过门禁（含 tooltip）
			{view: fClear.view, probeCapMs: 35, fullCapMs: 50}, // 7: 全清稳定帧
		}

		capStub := &r329T59ScriptedCapturer{
			rect:         rect,
			steps:        steps,
			advanceClock: advanceClock,
			doneCh:       make(chan struct{}),
		}

		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = virtualNow
		// 压缩墙钟等待，仅通过 onPollDelay 推进虚拟时钟与验证真实节拍数值。
		engCfg.IdlePollInterval = defaultMayhemProcIdlePollInterval
		engCfg.ActivePollInterval = defaultMayhemProcActivePollInterval

		// 为了让子进程 pollTimer 不真睡 180ms×4，用短物理间隔？不，8 帧总共只睡 ~0.9s，真实 timer 直接跑也非常快且零作假！
		var (
			delaysMu sync.Mutex
			delays   []recordedPollDelay
		)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		procDone := make(chan int, 1)
		go func() {
			defer outW.Close()
			code := runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        capStub,
				OCR:             ocr,
				EngineCfg:       &engCfg,
				MetricsInterval: time.Hour,
				Now:             virtualNow,
				PID:             5901,
				onPollDelay: func(phase MayhemRecognizerPhase, elapsed, delay time.Duration) {
					delaysMu.Lock()
					delays = append(delays, recordedPollDelay{phase: phase, elapsed: elapsed, delay: delay})
					delaysMu.Unlock()
					// 将本轮排程等待时长同步推进至虚拟时钟，使 probe_to_emit_ms / gate_to_emit_ms 真实包含轮询等待与截屏耗时。
					advanceClock(delay)
				},
			})
			procDone <- code
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		if _, err := reader.ReadMessage(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		catLines, err := EncodeMayhemInitCatalogCommands(BuildBundledMayhemCatalog(), nil)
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
			GameIDHash:  "r329t59glow",
			ChampionID:  222,
			OverlayEmit: true,
			Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		}); err != nil {
			t.Fatal(err)
		}

		var (
			msgsMu sync.Mutex
			states []MayhemRecognizerStateEvent
			diags  []MayhemRecognizerDiagEvent
		)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				msg, rErr := reader.ReadMessage()
				if rErr != nil {
					return
				}
				msgsMu.Lock()
				if msg.Type == MayhemMsgState && msg.State != nil {
					states = append(states, *msg.State)
				}
				if msg.Type == MayhemMsgDiag && msg.Diag != nil {
					diags = append(diags, *msg.Diag)
				}
				msgsMu.Unlock()
			}
		}()

		select {
		case <-capStub.doneCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for R325 glow replay frames")
		}
		_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "done"})
		_ = inW.Close()
		code := <-procDone
		<-readDone
		if code != 0 {
			t.Fatalf("subprocess exited with code=%d, want 0", code)
		}

		logs := capStub.snapshotLogs()
		if len(logs) < len(steps) {
			t.Fatalf("expected >= %d capture logs, got %d", len(steps), len(logs))
		}
		// 1. 校准后的 Idle 退避：连续 4 帧 35ms 顶带截屏应保持 180ms（绝不锁死 400ms）。
		delaysMu.Lock()
		gotDelays := append([]recordedPollDelay(nil), delays...)
		delaysMu.Unlock()
		for i := 0; i < 4; i++ {
			if !logs[i].probeSkipped || len(logs[i].bands) != 1 || logs[i].bands[0] != probeBand {
				t.Fatalf("idle frame %d expected probeSkipped on probeBand, got %+v", i, logs[i])
			}
			eff := gotDelays[i].elapsed + gotDelays[i].delay
			if eff != 180*time.Millisecond {
				t.Fatalf("idle frame %d (35ms capture) should stay 180ms after R329 calibration, got eff=%v (%+v)", i, eff, gotDelays[i])
			}
		}

		// 2. 流光首帧（帧 4）：顶带命中 3 槽，升级时必须使用 3 卡宽 band3（非 4 卡并集带），且 pacer 立刻进入热跟拍（有效周期 <= 95ms，而非 180/400ms）。
		if !logs[4].probeHit || logs[4].probeCardCount != 3 || len(logs[4].bands) != 2 || logs[4].bands[0] != probeBand || logs[4].bands[1] != band3 {
			t.Fatalf("glow frame 4 expected probe->band3 upgrade with probeHit=true(3), got %+v", logs[4])
		}
		// 帧 4 耗时 85ms > 55ms，热跟拍保底等待 10ms（绝不等待 180ms-85ms=95ms 或 400ms-85ms=315ms）。
		if gotDelays[4].delay != 10*time.Millisecond {
			t.Fatalf("glow frame 4 in hot-follow should wait minDelay 10ms (target 55ms), got %+v", gotDelays[4])
		}

		// 3. 流光中段（帧 5）：热跟拍必须置 ForceFullBand=true + CandidateCardCount=3，且同帧严格单次 3 卡宽 BitBlt（消除双 BitBlt）。
		if !logs[5].hint.ForceFullBand || logs[5].hint.CandidateCardCount != 3 {
			t.Fatalf("glow frame 5 expected ForceFullBand=true CandidateCardCount=3, got hint=%+v", logs[5].hint)
		}
		if len(logs[5].bands) != 1 || logs[5].bands[0] != band3 {
			t.Fatalf("glow frame 5 must execute single 3-card BitBlt without double capture, got bands=%v want=[%v]", logs[5].bands, band3)
		}
		if !logs[5].probeHit || gotDelays[5].delay != 10*time.Millisecond {
			t.Fatalf("glow frame 5 should maintain hot-follow (probeHit=true, delay=10ms), got probeHit=%v delay=%+v", logs[5].probeHit, gotDelays[5])
		}

		// 4. 校验首现状态事件无全 loading 骨架，且诊断日志包含全部 6 个新字段并满足 <=450ms 目标。
		msgsMu.Lock()
		gotStates := append([]MayhemRecognizerStateEvent(nil), states...)
		gotDiags := append([]MayhemRecognizerDiagEvent(nil), diags...)
		msgsMu.Unlock()

		var appearState *MayhemRecognizerStateEvent
		for i := range gotStates {
			st := &gotStates[i]
			if st.Visible {
				allLoading := len(st.Slots) > 0
				for _, sl := range st.Slots {
					if sl.Status != MayhemSlotStatusLoading {
						allLoading = false
						break
					}
				}
				if allLoading {
					t.Fatalf("must not flash all-loading skeleton: %+v", st)
				}
				if appearState == nil && st.Trigger == MayhemTriggerAppear {
					appearState = st
				}
			}
		}
		if appearState == nil {
			t.Fatalf("expected visible appear state event, got %+v", gotStates)
		}

		var appearDiag *MayhemRecognizerDiagEvent
		for i := range gotDiags {
			if gotDiags[i].Event == "mayhem_augment_round_observed" && gotDiags[i].Payload["trigger"] == MayhemTriggerAppear {
				appearDiag = &gotDiags[i]
				break
			}
		}
		if appearDiag == nil {
			t.Fatalf("expected mayhem_augment_round_observed(appear) diag, got %+v", gotDiags)
		}
		probeToEmit := int64FromAny(appearDiag.Payload["probe_to_emit_ms"])
		gateToEmit := int64FromAny(appearDiag.Payload["gate_to_emit_ms"])
		fadeWait := int64FromAny(appearDiag.Payload["fade_wait_ms"])
		idlePoll := int64FromAny(appearDiag.Payload["idle_poll_ms"])
		appearFrames := int64FromAny(appearDiag.Payload["appear_frames"])
		if _, hasOCR := appearDiag.Payload["ocr_total_ms"]; !hasOCR {
			t.Fatalf("appear diag missing ocr_total_ms: %+v", appearDiag.Payload)
		}
		if probeToEmit <= 0 || probeToEmit > 450 {
			t.Fatalf("probe_to_emit_ms=%d out of target (0, 450]: payload=%+v", probeToEmit, appearDiag.Payload)
		}
		if gateToEmit <= 0 || gateToEmit > probeToEmit {
			t.Fatalf("gate_to_emit_ms=%d invalid relative to probe_to_emit_ms=%d", gateToEmit, probeToEmit)
		}
		if fadeWait <= 0 {
			t.Fatalf("fade_wait_ms=%d should reflect pre-gate glow wait", fadeWait)
		}
		if idlePoll != 180 {
			t.Fatalf("idle_poll_ms=%d, want 180", idlePoll)
		}
		if appearFrames < 1 {
			t.Fatalf("appear_frames=%d, want >= 1", appearFrames)
		}
		t.Logf("R325 glow replay metrics: probe_to_emit_ms=%d gate_to_emit_ms=%d fade_wait_ms=%d idle_poll_ms=%d appear_frames=%d",
			probeToEmit, gateToEmit, fadeWait, idlePoll, appearFrames)
	})

	t.Run("FalsePositiveProbeHitExitsHotFollowAfterTwoMisses", func(t *testing.T) {
		var pacer mayhemPollPacer
		t0 := time.Date(2026, 12, 14, 12, 10, 0, 0, time.UTC)

		// 帧 0：偶发顶带命中 -> 进入热跟拍（55ms 目标）。
		d0 := pacer.nextDelayWithOptions(mayhemPollPacerOpts{
			target: 180 * time.Millisecond, frameElapsed: 15 * time.Millisecond,
			phase: MayhemPhaseIdle, captureMs: 35, captured: true, windowFound: true,
			now: t0, activeTarget: 55 * time.Millisecond, probeHit: true, probeCardCount: 3,
		})
		if !pacer.hotFollowActive || d0 != 40*time.Millisecond {
			t.Fatalf("expected hot-follow active with 40ms delay, got active=%v delay=%v", pacer.hotFollowActive, d0)
		}
		// 帧 1：顶带第 1 次未命中 -> 仍在热跟拍容忍 1 帧。
		pacer.nextDelayWithOptions(mayhemPollPacerOpts{
			target: 180 * time.Millisecond, frameElapsed: 15 * time.Millisecond,
			phase: MayhemPhaseIdle, captureMs: 35, captured: true, windowFound: true,
			now: t0.Add(55 * time.Millisecond), activeTarget: 55 * time.Millisecond, probeHit: false,
		})
		if !pacer.hotFollowActive {
			t.Fatal("single miss should keep hot-follow active")
		}
		// 帧 2：连续第 2 次未命中 -> 立即退出热跟拍恢复 180ms Idle。
		d2 := pacer.nextDelayWithOptions(mayhemPollPacerOpts{
			target: 180 * time.Millisecond, frameElapsed: 15 * time.Millisecond,
			phase: MayhemPhaseIdle, captureMs: 35, captured: true, windowFound: true,
			now: t0.Add(110 * time.Millisecond), activeTarget: 55 * time.Millisecond, probeHit: false,
		})
		if pacer.hotFollowActive || d2 != 165*time.Millisecond {
			t.Fatalf("two consecutive misses must exit hot-follow to 180ms Idle (165ms delay), got active=%v delay=%v", pacer.hotFollowActive, d2)
		}
	})
}

// TestR329T59Probe3CardVs4CardBandWidthAndSingleBitBlt 验收第 2 项：
// 1. 3 卡面板返回候选 3 且升级按 3 卡宽截屏（面积明显小于 4 卡并集）；
// 2. 4 卡面板（含单槽遮挡 3/4 命中）优先返回候选 4 并升级完整并集带，零 4 选 1 漏检；
// 3. 热跟拍 ForceFullBand=true + CandidateCardCount=3 严格单次 BitBlt 且复用像素检测顶带命中/消失。
func TestR329T59Probe3CardVs4CardBandWidthAndSingleBitBlt(t *testing.T) {
	rc := MayhemRecognizerRect{W: 2880, H: 1800}
	unionBand, _ := ComputeMayhemCaptureUnionBand(rc, nil)
	band3, _ := ComputeMayhemCaptureBandForCount(rc, 3, nil)
	probeBand, _ := ComputeMayhemCaptureProbeBand(rc, nil)

	// 1. 3 卡 × 银/金/棱彩均识别为候选 3，且升级截屏严格采用 3 卡宽 band3。
	for _, rarity := range []string{MayhemRaritySilver, MayhemRarityGold, MayhemRarityPrismatic} {
		full3 := buildSyntheticPanelFrame(rc, 3, rarity, false, false, false)
		probe3, _ := r329CropViewToBand(full3, probeBand)
		if got := mayhemProbeBandCandidateCardCount(probe3, rc, nil, nil); got != 3 {
			t.Fatalf("3-card %s probe candidate=%d, want 3", rarity, got)
		}
		var state mayhemCaptureBackendState
		// 使用互斥锁同步截屏回调中记录的 band 切片。
		var bands_mu sync.Mutex
		var bands []image.Rectangle
		res := state.captureWithOpsResult(
			rc, false, mayhemCaptureHint{Phase: MayhemPhaseIdle}, nil,
			func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
				bands_mu.Lock()
				bands = append(bands, band)
				bands_mu.Unlock()
				return r329CropViewToBand(full3, band)
			},
			func(image.Rectangle, bool) (MayhemPixelView, bool) { return MayhemPixelView{}, false },
		)
		if !res.captured || res.probeSkipped || !res.probeHit || res.probeCardCount != 3 {
			t.Fatalf("3-card %s upgrade result mismatch: %+v", rarity, res)
		}
		bands_mu.Lock()
		got_bands := append([]image.Rectangle(nil), bands...)
		bands_mu.Unlock()
		if len(got_bands) != 2 || got_bands[0] != probeBand || got_bands[1] != band3 || res.view.Bounds != band3 {
			t.Fatalf("3-card %s upgrade should capture band3 (area reduction), got bands=%v bounds=%v", rarity, got_bands, res.view.Bounds)
		}
	}

	// 2. 4 卡（含遮掉第 4 槽外框仅 3/4 槽命中）均优先返回 4 并使用完整并集带，绝不漏检 4 选 1。
	full4 := buildSyntheticPanelFrame(rc, 4, MayhemRarityGold, false, false, false)
	probe4, _ := r329CropViewToBand(full4, probeBand)
	if got := mayhemProbeBandCandidateCardCount(probe4, rc, nil, nil); got != 4 {
		t.Fatalf("4-card full probe candidate=%d, want 4", got)
	}
	// 遮盖第 3 槽（索引 3）顶框模拟单槽遮挡，剩余 3/4 槽命中仍须返回 4。
	lay4, _ := ComputeMayhemLayout(rc, 4, 1.0, nil)
	pix4 := append([]byte(nil), full4.Pix...)
	tb3 := lay4.Slots[3].TopBorderRect
	for y := tb3.Min.Y; y < tb3.Max.Y; y++ {
		for x := tb3.Min.X; x < tb3.Max.X; x++ {
			off := (y-full4.Bounds.Min.Y)*full4.Stride + (x-full4.Bounds.Min.X)*4
			if off >= 0 && off+3 < len(pix4) {
				pix4[off+0], pix4[off+1], pix4[off+2], pix4[off+3] = 20, 20, 20, 255
			}
		}
	}
	full4Partial := MayhemPixelView{Pix: pix4, Stride: full4.Stride, Format: full4.Format, Bounds: full4.Bounds}
	probe4Partial, _ := r329CropViewToBand(full4Partial, probeBand)
	if got := mayhemProbeBandCandidateCardCount(probe4Partial, rc, nil, nil); got != 4 {
		t.Fatalf("4-card 3/4-hit probe candidate=%d, want 4 (no 4-card miss)", got)
	}
	var state4 mayhemCaptureBackendState
	// 使用互斥锁同步 4 卡升级截屏回调记录。
	var bands4_mu sync.Mutex
	var bands4 []image.Rectangle
	res4 := state4.captureWithOpsResult(
		rc, false, mayhemCaptureHint{Phase: MayhemPhaseIdle}, nil,
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			bands4_mu.Lock()
			bands4 = append(bands4, band)
			bands4_mu.Unlock()
			return r329CropViewToBand(full4, band)
		},
		func(image.Rectangle, bool) (MayhemPixelView, bool) { return MayhemPixelView{}, false },
	)
	bands4_mu.Lock()
	got_bands4 := append([]image.Rectangle(nil), bands4...)
	bands4_mu.Unlock()
	if !res4.captured || !res4.probeHit || res4.probeCardCount != 4 || len(got_bands4) != 2 || got_bands4[1] != unionBand {
		t.Fatalf("4-card upgrade should capture unionBand, got res=%+v bands=%v", res4, got_bands4)
	}

	// 3. 热跟拍单次 BitBlt：ForceFullBand=true + CandidateCardCount=3 仅调用 1 次 BitBlt(band3)，同时准确回报顶带命中与消失。
	full3Gold := buildSyntheticPanelFrame(rc, 3, MayhemRarityGold, false, false, false)
	emptyBattleImg := image.NewNRGBA(image.Rect(0, 0, rc.W, rc.H))
	for i := 0; i < len(emptyBattleImg.Pix); i += 4 {
		emptyBattleImg.Pix[i], emptyBattleImg.Pix[i+1], emptyBattleImg.Pix[i+2], emptyBattleImg.Pix[i+3] = 42, 55, 68, 255
	}
	emptyBattle := NewMayhemPixelViewFromImage(emptyBattleImg, image.Point{})
	var stateHot mayhemCaptureBackendState
	// 使用互斥锁同步热跟拍截屏回调记录。
	var hot_bands_mu sync.Mutex
	var hotBands []image.Rectangle
	resHotHit := stateHot.captureWithOpsResult(
		rc, false, mayhemCaptureHint{Phase: MayhemPhaseIdle, ForceFullBand: true, CandidateCardCount: 3}, nil,
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			hot_bands_mu.Lock()
			hotBands = append(hotBands, band)
			hot_bands_mu.Unlock()
			return r329CropViewToBand(full3Gold, band)
		},
		func(image.Rectangle, bool) (MayhemPixelView, bool) { return MayhemPixelView{}, false },
	)
	hot_bands_mu.Lock()
	got_hot_hit := append([]image.Rectangle(nil), hotBands...)
	hotBands = nil
	hot_bands_mu.Unlock()
	if len(got_hot_hit) != 1 || got_hot_hit[0] != band3 || !resHotHit.probeHit || resHotHit.probeCardCount != 3 {
		t.Fatalf("hot-follow card frame expected single band3 BitBlt + probeHit=true(3), got bands=%v hit=%v count=%d", got_hot_hit, resHotHit.probeHit, resHotHit.probeCardCount)
	}
	resHotMiss := stateHot.captureWithOpsResult(
		rc, false, mayhemCaptureHint{Phase: MayhemPhaseIdle, ForceFullBand: true, CandidateCardCount: 3}, nil,
		func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
			hot_bands_mu.Lock()
			hotBands = append(hotBands, band)
			hot_bands_mu.Unlock()
			return r329CropViewToBand(emptyBattle, band)
		},
		func(image.Rectangle, bool) (MayhemPixelView, bool) { return MayhemPixelView{}, false },
	)
	hot_bands_mu.Lock()
	got_hot_miss := append([]image.Rectangle(nil), hotBands...)
	hot_bands_mu.Unlock()
	if len(got_hot_miss) != 1 || got_hot_miss[0] != band3 || resHotMiss.probeHit || resHotMiss.probeCardCount != 0 {
		t.Fatalf("hot-follow empty frame expected single band3 BitBlt + probeHit=false, got bands=%v hit=%v count=%d", got_hot_miss, resHotMiss.probeHit, resHotMiss.probeCardCount)
	}
}

// TestR329T59SecondaryFastEnterAfterglowClearForgeAndLoadingGuards 验收第 3 项：
// 1. 1 图标 + 2 OCR 清晰卡组满足次级强信号快通，首帧直接进入并出 3/3 Ready；
// 2. 流光余辉（Frame 1）→ 清晰帧（Frame 2, iconMAD∈(5.5,14]）立即试评出卡；
// 3. 余辉/清晰帧遇属性锻造器页仍完整跑完 classifyMayhemPage 四层分类，0 次 Visible:true 闪现；
// 4. 余辉试评若全槽 unknown（无 Ready）自动回退 loading 暂缓，0 次空/全 unknown 骨架闪现。
func TestR329T59SecondaryFastEnterAfterglowClearForgeAndLoadingGuards(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 14, 12, 20, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(59001)
	uniqueIcon := r327SynthIconVec(59002)
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "唯一卡甲", Rarity: MayhemRarityGold, IconVec: uniqueIcon},
		{ID: 1102, Name: "碰撞卡乙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1103, Name: "碰撞卡丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
	}
	iconMap := map[int64][]byte{1101: uniqueIcon, 1102: sharedIcon, 1103: sharedIcon}
	crispFrame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, iconMap, nil)

	// 1. 1 图标 + 2 OCR 清晰卡组：首帧即触发次级强信号快通，0 额外确认帧直接发射 3/3 Ready appear。
	t.Run("OneIconTwoOCRFastEnterSingleFrame", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "唯一卡甲", 1: "碰撞卡乙", 2: "碰撞卡丙"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out := eng.ProcessFrame(MayhemFrameInput{View: crispFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if eng.Phase() != MayhemPhaseActive || len(out.StateEvents) != 1 || !out.StateEvents[0].Visible || out.StateEvents[0].Trigger != MayhemTriggerAppear {
			t.Fatalf("1-icon+2-OCR crisp frame should fast-enter on frame 1, phase=%v events=%+v", eng.Phase(), out.StateEvents)
		}
		for i, wantID := range []int64{1101, 1102, 1103} {
			if sl := out.StateEvents[0].Slots[i]; sl.Status != MayhemSlotStatusReady || sl.AugmentID != wantID {
				t.Fatalf("slot %d got %+v, want ready(%d)", i, sl, wantID)
			}
		}
		if len(out.DiagEvents) != 1 || int64FromAny(out.DiagEvents[0].Payload["appear_frames"]) != 1 {
			t.Fatalf("expected appear_frames=1 on fast-enter diag, got %+v", out.DiagEvents)
		}
	})

	// 构造带轻微余辉的 Frame 1（暗带亮度抬升至 30 > 25 避开首帧快通、图标偏移 +10 使与 Frame 2 的 iconMAD≈10 落在 (5.5, 14]）。
	makeAfterglowFrame := func(base MayhemPixelView, l MayhemPanelLayout) MayhemPixelView {
		glow := r327CloneModifySlotROIs(base, l, []int{0, 1, 2}, 10, 0, false)
		pix := append([]byte(nil), glow.Pix...)
		for _, sl := range l.Slots {
			for _, db := range sl.DarkBandRects {
				r := db.Intersect(glow.Bounds)
				for y := r.Min.Y; y < r.Max.Y; y++ {
					for x := r.Min.X; x < r.Max.X; x++ {
						off := (y-glow.Bounds.Min.Y)*glow.Stride + (x-glow.Bounds.Min.X)*4
						pix[off+0], pix[off+1], pix[off+2] = 30, 30, 30
					}
				}
			}
		}
		return MayhemPixelView{Pix: pix, Stride: glow.Stride, Format: glow.Format, Bounds: glow.Bounds}
	}

	// 2. Frame 1 带流光余辉（进 Appearing）→ Frame 2 清晰静止（iconMAD≈10 ∈ (5.5, 14]）：立即试评出卡，无需多等第 3 帧。
	t.Run("AfterglowFrame1ToCrispFrame2EmitsImmediately", func(t *testing.T) {
		glowFrame := makeAfterglowFrame(crispFrame, lay3)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "唯一卡甲", 1: "碰撞卡乙", 2: "碰撞卡丙"})
		// 仅保留碰撞条目，确保 Frame 1 绝不命中图标强信号快通而真实进入 Appearing。
		collidingCat := []MayhemCatalogEntry{
			{ID: 1102, Name: "碰撞卡乙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
			{ID: 1103, Name: "碰撞卡丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
			{ID: 1104, Name: "碰撞卡丁", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		}
		collidingIcons := map[int64][]byte{1102: sharedIcon, 1103: sharedIcon, 1104: sharedIcon}
		crispAllOCR := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1102, 1103, 1104}, collidingIcons, nil)
		glowFrame = makeAfterglowFrame(crispAllOCR, lay3)
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "碰撞卡乙", 1: "碰撞卡丙", 2: "碰撞卡丁"})

		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(collidingCat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out1 := eng.ProcessFrame(MayhemFrameInput{View: glowFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if eng.Phase() != MayhemPhaseAppearing || len(out1.StateEvents) != 0 {
			t.Fatalf("afterglow frame 1 should stay in Appearing without emit, phase=%v events=%+v", eng.Phase(), out1.StateEvents)
		}
		out2 := eng.ProcessFrame(MayhemFrameInput{View: crispAllOCR, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(out2.StateEvents) != 1 || !out2.StateEvents[0].Visible {
			t.Fatalf("crisp frame 2 after afterglow should emit appear immediately on frame 2, phase=%v events=%+v", eng.Phase(), out2.StateEvents)
		}
		for i, wantID := range []int64{1102, 1103, 1104} {
			if sl := out2.StateEvents[0].Slots[i]; sl.Status != MayhemSlotStatusReady || sl.AugmentID != wantID {
				t.Fatalf("slot %d got %+v, want ready(%d)", i, sl, wantID)
			}
		}
	})

	// 3. 余辉/清晰帧遇真实属性锻造器页：完整走 classifyMayhemPage 四层分类，0 次 Visible:true 闪现。
	t.Run("AfterglowToRealForgePageZeroVisibleFlash", func(t *testing.T) {
		manifest, forgeView := loadR328T47ForgeFixture(t)
		fRect := manifest.GameRect
		fLay3, _ := ComputeMayhemLayout(fRect, 3, 1.0, nil)
		glowForge := makeAfterglowFrame(forgeView, fLay3)

		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(fLay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		var states []MayhemRecognizerStateEvent
		for idx, vw := range []MayhemPixelView{glowForge, forgeView, forgeView} {
			out := eng.ProcessFrame(MayhemFrameInput{View: vw, GameRect: fRect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(idx) * 55 * time.Millisecond)})
			states = append(states, out.StateEvents...)
		}
		for _, st := range states {
			if st.Visible {
				t.Fatalf("forge page must never flash Visible=true: %+v", states)
			}
		}
		if len(states) != 1 || states[0].Page != MayhemPageForge || !states[0].ForceNativeHide {
			t.Fatalf("expected single forceNativeHide forge event, got %+v", states)
		}
	})

	// 4. 余辉试评全槽 unknown（无任何 Ready）：回退 loading 暂缓 appear，0 次空/全 unknown 骨架闪现，停稳且识别成功后再发射。
	t.Run("AfterglowTrialAllUnknownDefersWithoutFlash", func(t *testing.T) {
		collidingCat := []MayhemCatalogEntry{
			{ID: 1102, Name: "碰撞卡乙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
			{ID: 1103, Name: "碰撞卡丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
			{ID: 1104, Name: "碰撞卡丁", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		}
		collidingIcons := map[int64][]byte{1102: sharedIcon, 1103: sharedIcon, 1104: sharedIcon}
		crispAllOCR := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1102, 1103, 1104}, collidingIcons, nil)
		glowFrame := makeAfterglowFrame(crispAllOCR, lay3)
		ocr := &r327ScriptedSlotOCR{available: true}
		// 第 2 帧故意返回空 OCR，模拟余辉残影致试评全 unknown。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})

		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(collidingCat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: glowFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		out2 := eng.ProcessFrame(MayhemFrameInput{View: crispAllOCR, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if len(out2.StateEvents) != 0 {
			t.Fatalf("afterglow trial with 0 ready slots must defer appear without flashing unknown/loading skeleton, got %+v", out2.StateEvents)
		}
		// 第 3 帧停稳且 OCR 恢复 -> 正常发出完整 Ready appear。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "碰撞卡乙", 1: "碰撞卡丙", 2: "碰撞卡丁"})
		out3 := eng.ProcessFrame(MayhemFrameInput{View: crispAllOCR, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		if len(out3.StateEvents) != 1 || !out3.StateEvents[0].Visible || out3.StateEvents[0].Slots[0].Status != MayhemSlotStatusReady {
			t.Fatalf("expected clean ready appear once settled on frame 3, got %+v", out3.StateEvents)
		}
	})
}

// TestR329T59SuspendedCrossRoundFastAdvanceAndFastIdleWindow 验收第 1(3)/4 项：
// 1. 跨品质（棱彩→黄金）新回合即使带余辉（curStable=false），无匹配旧槽时立即 advance 不落入 pendingRoundCheck；
// 2. 同品质（黄金→黄金）新回合 >=2 槽明确变更且当前帧清晰暗底（余辉散尽），立即 advance 不落入 pendingRoundCheck；
// 3. 同卡重展保持原轮次零漂移，且收起后 20s 窗口启用 SuspendedIdlePollInterval=100ms 并跳过 Idle 占空比退避。
func TestR329T59SuspendedCrossRoundFastAdvanceAndFastIdleWindow(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 14, 12, 30, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "一轮甲", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6101)},
		{ID: 1102, Name: "一轮乙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6102)},
		{ID: 1103, Name: "一轮丙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6103)},
		{ID: 2101, Name: "二轮甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6201)},
		{ID: 2102, Name: "二轮乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6202)},
		{ID: 2103, Name: "二轮丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6203)},
		{ID: 3101, Name: "三轮甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6301)},
		{ID: 3102, Name: "三轮乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6302)},
		{ID: 3103, Name: "三轮丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(6303)},
	}
	iconMap := map[int64][]byte{}
	for _, c := range catalog {
		iconMap[c.ID] = c.IconVec
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1101, 1102, 1103}, iconMap, nil)
	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2101, 2102, 2103}, iconMap, nil)
	r3View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{3101, 3102, 3103}, iconMap, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRarityGold, false, true)

	makeGlowFrame := func(base MayhemPixelView) MayhemPixelView {
		glow := r327CloneModifySlotROIs(base, lay3, []int{0, 1, 2}, 10, 0, false)
		pix := append([]byte(nil), glow.Pix...)
		for _, sl := range lay3.Slots {
			for _, db := range sl.DarkBandRects {
				r := db.Intersect(glow.Bounds)
				for y := r.Min.Y; y < r.Max.Y; y++ {
					for x := r.Min.X; x < r.Max.X; x++ {
						off := (y-glow.Bounds.Min.Y)*glow.Stride + (x-glow.Bounds.Min.X)*4
						pix[off+0], pix[off+1], pix[off+2] = 30, 30, 30
					}
				}
			}
		}
		return MayhemPixelView{Pix: pix, Stride: glow.Stride, Format: glow.Format, Bounds: glow.Bounds}
	}

	var clockMu sync.Mutex
	curNow := t0
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	engCfg := defaultMayhemProcEngineConfig()
	if engCfg.SuspendedIdlePollInterval != 100*time.Millisecond {
		t.Fatalf("defaultMayhemProcEngineConfig().SuspendedIdlePollInterval=%v, want 100ms", engCfg.SuspendedIdlePollInterval)
	}
	engCfg.Now = getNow
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 第 1 轮（棱彩）出现 -> 收起挂起，验证 20s 窗口启用 100ms 且 pacer 跳过占空比退避。
	eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	setNow(t0.Add(100 * time.Millisecond))
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(155 * time.Millisecond))
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if !eng.IsSuspendedFastIdleActive() || eng.SuggestedPollInterval() != 100*time.Millisecond {
		t.Fatalf("expected suspended fast idle 100ms immediately after collapse, active=%v poll=%v",
			eng.IsSuspendedFastIdleActive(), eng.SuggestedPollInterval())
	}
	var pacer mayhemPollPacer
	for i := 0; i < 5; i++ {
		d := pacer.nextDelayWithOptions(mayhemPollPacerOpts{
			target: eng.SuggestedPollInterval(), frameElapsed: 40 * time.Millisecond,
			phase: MayhemPhaseIdle, captureMs: 40.0, captured: true, windowFound: true,
			now: getNow(), activeTarget: 55 * time.Millisecond, skipIdleBackoff: eng.IsSuspendedFastIdleActive(),
		})
		if d != 60*time.Millisecond {
			t.Fatalf("suspended 20s window frame %d must skip Idle backoff (100ms-40ms=60ms), got %v", i, d)
		}
	}
	// 同卡重展：保持 Round 1 零漂移。
	setNow(t0.Add(500 * time.Millisecond))
	outResume := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if len(outResume.StateEvents) != 1 || outResume.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 {
		t.Fatalf("same-card re-expand must stay round 1, completed=%d events=%+v", eng.CompletedRounds(), outResume.StateEvents)
	}

	// 收起并跨过 20s 窗口后恢复常规 180ms Idle。
	setNow(t0.Add(600 * time.Millisecond))
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(655 * time.Millisecond))
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(22 * time.Second))
	if eng.IsSuspendedFastIdleActive() || eng.SuggestedPollInterval() != 180*time.Millisecond {
		t.Fatalf("after 20s window should return to 180ms Idle, active=%v poll=%v",
			eng.IsSuspendedFastIdleActive(), eng.SuggestedPollInterval())
	}

	// 2. 跨品质（棱彩 → 黄金）带余辉弹出：帧 1 余辉（使用碰撞图标避免首帧直入）进 Appearing，
	// 帧 2 清晰（iconMAD≈10 仍使 curStable=false）直接经 classifySuspendedResume 跨品质分支推进到 Round 2，绝不落入 pendingRoundCheck。
	r2SharedIcon := r327SynthIconVec(6299)
	r3SharedIcon := r327SynthIconVec(6399)
	ocr23 := &r327ScriptedSlotOCR{available: true}
	catalog23 := []MayhemCatalogEntry{
		{ID: 1101, Name: "一轮甲", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6101)},
		{ID: 1102, Name: "一轮乙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6102)},
		{ID: 1103, Name: "一轮丙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(6103)},
		{ID: 2101, Name: "二轮甲", Rarity: MayhemRarityGold, IconVec: r2SharedIcon},
		{ID: 2102, Name: "二轮乙", Rarity: MayhemRarityGold, IconVec: r2SharedIcon},
		{ID: 2103, Name: "二轮丙", Rarity: MayhemRarityGold, IconVec: r2SharedIcon},
		{ID: 3101, Name: "三轮甲", Rarity: MayhemRarityGold, IconVec: r3SharedIcon},
		{ID: 3102, Name: "三轮乙", Rarity: MayhemRarityGold, IconVec: r3SharedIcon},
		{ID: 3103, Name: "三轮丙", Rarity: MayhemRarityGold, IconVec: r3SharedIcon},
	}
	iconMap23 := map[int64][]byte{}
	for _, c := range catalog23 {
		iconMap23[c.ID] = c.IconVec
	}
	r2ViewCol := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2101, 2102, 2103}, iconMap23, nil)
	r3ViewCol := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{3101, 3102, 3103}, iconMap23, nil)

	eng23Cfg := defaultMayhemProcEngineConfig()
	eng23Cfg.Now = getNow
	eng23 := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog23, nil), NewMayhemTitleCache(64), ocr23, nil, nil, &eng23Cfg)
	eng23.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})
	setNow(t0.Add(22*time.Second + 100*time.Millisecond))
	eng23.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(22*time.Second + 200*time.Millisecond))
	eng23.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(22*time.Second + 260*time.Millisecond))
	eng23.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})

	ocr23.setLayoutAndTexts(lay3, map[int]string{0: "二轮甲", 1: "二轮乙", 2: "二轮丙"})
	r2Glow := makeGlowFrame(r2ViewCol)
	setNow(t0.Add(23 * time.Second))
	outR2Pre := eng23.ProcessFrame(MayhemFrameInput{View: r2Glow, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if eng23.Phase() != MayhemPhaseAppearing || len(outR2Pre.StateEvents) != 0 {
		t.Fatalf("r2 glow frame 1 expected Appearing, phase=%v events=%+v", eng23.Phase(), outR2Pre.StateEvents)
	}
	setNow(t0.Add(23*time.Second + 55*time.Millisecond))
	outR2 := eng23.ProcessFrame(MayhemFrameInput{View: r2ViewCol, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if eng23.CompletedRounds() != 1 || eng23.CurrentRound() != 2 || len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 {
		t.Fatalf("cross-rarity new round should fast-advance without pendingRoundCheck: completed=%d current=%d events=%+v",
			eng23.CompletedRounds(), eng23.CurrentRound(), outR2.StateEvents)
	}

	// 3. 收起第 2 轮（黄金）后，同品质第 3 轮（黄金，不同卡）带余辉弹出：帧 2 清晰暗底直接推进到 Round 3。
	setNow(t0.Add(24 * time.Second))
	eng23.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	setNow(t0.Add(24*time.Second + 55*time.Millisecond))
	eng23.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})

	ocr23.setLayoutAndTexts(lay3, map[int]string{0: "三轮甲", 1: "三轮乙", 2: "三轮丙"})
	r3Glow := makeGlowFrame(r3ViewCol)
	setNow(t0.Add(25 * time.Second))
	outR3Pre := eng23.ProcessFrame(MayhemFrameInput{View: r3Glow, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if eng23.Phase() != MayhemPhaseAppearing || len(outR3Pre.StateEvents) != 0 {
		t.Fatalf("r3 glow frame 1 expected Appearing, phase=%v events=%+v", eng23.Phase(), outR3Pre.StateEvents)
	}
	setNow(t0.Add(25*time.Second + 55*time.Millisecond))
	outR3 := eng23.ProcessFrame(MayhemFrameInput{View: r3ViewCol, GameRect: rect, DPIScale: 1.0, Timestamp: getNow()})
	if eng23.CompletedRounds() != 2 || eng23.CurrentRound() != 3 || len(outR3.StateEvents) != 1 || outR3.StateEvents[0].Round != 3 {
		t.Fatalf("same-rarity clear new round should fast-advance to round 3: completed=%d current=%d events=%+v",
			eng23.CompletedRounds(), eng23.CurrentRound(), outR3.StateEvents)
	}
	_ = r2View
	_ = r3View
}

// TestR329T59OCRWarmupBitmapBlackFrameTiersMinGameTimeAndPrewarm 验收第 5 项：
// 1. OCR 真预热图像为 128×48 白底黑字含 4 组高对比中文笔画点阵；
// 2. 黑屏分级保护：1–14 帧保持 180ms 且 throttled_count=0，15–29 帧切 400ms 且 throttled_count=1，≥30 帧切 1000ms；
// 3. MinGameTimeSec 墙钟外推消除 2s 静态 game_tick 冻结；
// 4. launchProcess 去除 len(syncCh)==0 阻断，即使 syncCh 有未消费信号仍及时发出 prewarm。
func TestR329T59OCRWarmupBitmapBlackFrameTiersMinGameTimeAndPrewarm(t *testing.T) {
	t.Run("OCRWarmupBitmapHasHighContrastChineseStrokes", func(t *testing.T) {
		bgra, w, h := buildMayhemOCRWarmupBGRA()
		if w != 128 || h != 48 || len(bgra) != w*h*4 {
			t.Fatalf("unexpected warmup bitmap dimensions: %dx%d len=%d", w, h, len(bgra))
		}
		darkPixels := 0
		brightPixels := 0
		var colBandDark [4]int
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				off := (y*w + x) * 4
				if bgra[off+3] != 255 {
					t.Fatalf("alpha at (%d,%d) = %d, want 255", x, y, bgra[off+3])
				}
				luma := 0.114*float64(bgra[off+0]) + 0.587*float64(bgra[off+1]) + 0.299*float64(bgra[off+2])
				if luma <= 40 {
					darkPixels++
					band := x * 4 / w
					if band >= 0 && band < 4 {
						colBandDark[band]++
					}
				} else if luma >= 240 {
					brightPixels++
				}
			}
		}
		ratio := float64(darkPixels) / float64(w*h)
		if ratio < 0.05 || ratio > 0.35 || brightPixels < w*h/2 {
			t.Fatalf("warmup bitmap contrast/stroke ratio abnormal: dark=%d (%.3f) bright=%d", darkPixels, ratio, brightPixels)
		}
		for i, cnt := range colBandDark {
			if cnt < 40 {
				t.Fatalf("character quadrant %d has too few stroke pixels: %d", i, cnt)
			}
		}
	})

	t.Run("BlackFrameTieredPause15Mild400ms30Heavy1000ms", func(t *testing.T) {
		engCfg := defaultMayhemProcEngineConfig()
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		blackView := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 640, 360)), image.Point{})
		t0 := time.Date(2026, 12, 14, 12, 40, 0, 0, time.UTC)

		// 第 1..14 帧黑屏（覆盖 0.13.15 开局加载 10–11 帧）：保持 180ms，throttled_count == 0。
		for i := 1; i <= 14; i++ {
			eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(i) * 180 * time.Millisecond)})
			if got := eng.SuggestedPollInterval(); got != 180*time.Millisecond {
				t.Fatalf("black frame %d should stay 180ms, got %v", i, got)
			}
		}
		m14 := eng.FlushMetrics(10000, 1.0, 20.0)
		if m14.BlackFrames != 14 || m14.ThrottledCount != 0 {
			t.Fatalf("14 black frames should have throttledCount=0, got %+v", m14)
		}

		// 第 15..29 帧黑屏：一档轻度保护 400ms，throttled_count == 1。
		for i := 15; i <= 29; i++ {
			eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(i) * 180 * time.Millisecond)})
			if got := eng.SuggestedPollInterval(); got != 400*time.Millisecond {
				t.Fatalf("black frame %d should use mild 400ms pause, got %v", i, got)
			}
		}
		m29 := eng.FlushMetrics(10000, 1.0, 20.0)
		if m29.ThrottledCount != 1 {
			t.Fatalf("crossing 15 black frames should record throttledCount=1, got %+v", m29)
		}

		// 第 30 帧黑屏：二档保护 1000ms。
		eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(30 * 180 * time.Millisecond)})
		if got := eng.SuggestedPollInterval(); got != time.Second {
			t.Fatalf("30th black frame should escalate to 1000ms pause, got %v", got)
		}
	})

	t.Run("MinGameTimeSecWallClockExtrapolation", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		panelView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)

		var clockMu sync.Mutex
		curNow := time.Date(2026, 12, 14, 12, 45, 0, 0, time.UTC)
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		}
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 0.4, Level: 3, GameMode: "KIWI"})

		// t0：0.4s < 1.0s 保持门控抑制。
		out0 := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
		if eng.Phase() != MayhemPhaseIdle || out0.Gate.Present {
			t.Fatalf("at 0.4s gate should still be suppressed, phase=%v gate=%+v", eng.Phase(), out0.Gate)
		}
		// 仅推进墙钟 +700ms（无需等待下一次 2s game_tick）：0.4 + 0.7 = 1.1 >= 1.0 立即解除抑制进入 Appearing。
		clockMu.Lock()
		curNow = curNow.Add(700 * time.Millisecond)
		ts1 := curNow
		clockMu.Unlock()
		out1 := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: ts1})
		if eng.Phase() != MayhemPhaseAppearing || !out1.Gate.Present {
			t.Fatalf("wall-clock extrapolated 1.1s >= 1.0s must unblock immediately without waiting 2s tick, phase=%v gate=%+v", eng.Phase(), out1.Gate)
		}
	})

	t.Run("LaunchProcessEmitsPrewarmEvenWhenSyncChPending", func(t *testing.T) {
		t.Setenv(mayhemInGameOverlayInternalEnv, "")
		SetMayhemInGameStateHandler(nil)
		defer SetMayhemInGameStateHandler(nil)
		defer RegisterMayhemRuntimeStatusProvider(nil)

		a, _ := r325T11NewTestApp(t)
		a.token = "r329-t59-prewarm-token"
		hub := a.mayhemOverlayHub()
		hub.mu.Lock()
		hub.heartbeatInterval = time.Hour
		hub.probeGameWindow = func() (MayhemGameWindow, bool) { return MayhemGameWindow{}, false }
		hub.mu.Unlock()

		var sup *MayhemRecognizerSupervisor
		sup = NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:      true,
			SyncPollInterval: time.Hour,
			GameTickInterval: time.Hour,
			StopGraceTimeout: 300 * time.Millisecond,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				// 模拟进局启动期间有无关 TriggerSync 落入 syncCh，launchProcess 不得因此跳过首轮 prewarm。
				sup.TriggerSync()
				return nil
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					Reason:     "mayhem-in-progress",
					GameID:     32959,
					GameIDHash: diagnosticGameIDHash(32959),
					ChampionID: 222,
					Patch:      "16.24",
					DPIScale:   1.75,
					GameRect:   &MayhemWindowRect{X: 0, Y: 0, W: 2880, H: 1800},
					SessionKey: "game:32959",
					Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				proc := newR325T11FakePipeProc(9591)
				go func(p *r325T11FakePipeProc) {
					reader := NewMayhemRecognizerLineReader(p.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil || cmd.Cmd == MayhemCmdStop {
							p.finish(nil)
							return
						}
					}
				}(proc)
				return proc, nil
			},
		})
		a.mayhemRecognizer = sup
		a.configureMayhemInGameOverlay(true)
		defer a.configureMayhemInGameOverlay(false)

		webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
		srv := httptest.NewServer(a.newLocalUIMux(webFS))
		defer srv.Close()

		sseCtx, sseCancel := context.WithCancel(context.Background())
		defer sseCancel()
		req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req.Header.Set("X-Local-Token", a.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("open SSE failed: %v", err)
		}
		defer resp.Body.Close()
		frames := startR325T13SSEReader(resp.Body)
		waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

		supCtx, supCancel := context.WithCancel(context.Background())
		defer func() {
			supCancel()
			sup.Stop("test-done")
		}()
		sup.Start(supCtx)

		fPrewarm := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
			return strings.Contains(f.Data, `"type":"prewarm"`)
		})
		if !strings.Contains(fPrewarm.Data, `"target":"in-game"`) {
			t.Fatalf("unexpected prewarm payload: %s", fPrewarm.Data)
		}
	})
}

// TestR329T59PresentTimingHubFieldsAndClientDiagnosticEndpoint 验收第 6 项下游诊断链路：
// 1. 主后端 HandleMayhemRecognizerInGameState 在 appear 帧透传 stateToSseMs 与 heroCacheHit（update 帧省略防干扰去重）；
// 2. POST /api/diagnostics/client 接收并限幅落盘 mayhem_overlay_present_timing，拒绝未知字段与非法 reason。
func TestR329T59PresentTimingHubFieldsAndClientDiagnosticEndpoint(t *testing.T) {
	t.Run("HubPopulatesStateToSSEMsAndHeroCacheHitOnAppear", func(t *testing.T) {
		a := r175App(t)
		a.SetMayhemInGameOverlayEmit(true)
		hub := a.mayhemOverlayHub()

		var clockMu sync.Mutex
		nowAt := time.Date(2026, 12, 14, 12, 50, 0, 0, time.UTC)
		hub.mu.Lock()
		hub.inGameWarmNow = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			tCur := nowAt
			// 每次调用前进 6ms，验证 stateToSseMs 准确记录接收至适配完成耗时。
			nowAt = nowAt.Add(6 * time.Millisecond)
			return tCur
		}
		if hub.inGameHeroCache == nil {
			hub.inGameHeroCache = make(map[int]*mayhemInGameHeroData)
		}
		hub.inGameHeroCache[222] = &mayhemInGameHeroData{
			ChampionID:      222,
			Patch:           "16.24",
			ChampionWinRate: 0.51,
			AugmentNames:    map[int64]string{1038: "测试海克斯"},
			Stages:          map[int]map[int64]mayhemInGameAugmentStat{1: {1038: {Tier: "S", WinRate: 0.56, Games: 500}}},
		}
		hub.mu.Unlock()

		sub, _, _, _, _ := hub.subscribe()
		defer hub.unsubscribe(sub)

		fg := true
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "t59hubtiming",
			ChampionID:  222,
			Patch:       "16.24",
			DPIScale:    1.75,
			Foreground:  &fg,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:       MayhemMsgState,
				Seq:        1,
				Visible:    true,
				Trigger:    MayhemTriggerAppear,
				Round:      1,
				Rarity:     MayhemRarityGold,
				CardCount:  3,
				GameRect:   MayhemRecognizerRect{W: 2880, H: 1800},
				DPIScale:   1.75,
				Foreground: &fg,
				Slots: []MayhemRecognizerSlotState{
					{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1038, Method: MayhemMethodIcon},
				},
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game SSE message")
		}
		if msg.StateToSSEMs == nil || *msg.StateToSSEMs < 0 {
			t.Fatalf("appear message missing valid stateToSseMs: %+v", msg)
		}
		if msg.HeroCacheHit == nil || !*msg.HeroCacheHit {
			t.Fatalf("appear message expected heroCacheHit=true when cached: %+v", msg.HeroCacheHit)
		}

		// update 帧不携带 stateToSseMs/heroCacheHit，避免干扰前端 IPC payload 去重。
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "t59hubtiming",
			ChampionID:  222,
			Patch:       "16.24",
			DPIScale:    1.75,
			Foreground:  &fg,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:       MayhemMsgState,
				Seq:        2,
				Visible:    true,
				Trigger:    MayhemTriggerUpdate,
				Round:      1,
				Rarity:     MayhemRarityGold,
				CardCount:  3,
				GameRect:   MayhemRecognizerRect{W: 2880, H: 1800},
				DPIScale:   1.75,
				Foreground: &fg,
				Slots: []MayhemRecognizerSlotState{
					{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1038, Method: MayhemMethodIcon},
				},
			},
		})
		msgUpd, okUpd := r327DrainLastInGameMsg(t, sub)
		if !okUpd || msgUpd.StateToSSEMs != nil || msgUpd.HeroCacheHit != nil {
			t.Fatalf("update message should omit appear-only timing fields: ok=%v s2s=%v hch=%v", okUpd, msgUpd.StateToSSEMs, msgUpd.HeroCacheHit)
		}
	})

	t.Run("ClientDiagnosticAcceptsAndSanitizesPresentTiming", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		store := trackTestStore(t, &localStore{root: root})
		a := &app{storage: store}

		rec := httptest.NewRecorder()
		body := `{"event":"mayhem_overlay_present_timing","reason":"presented","state_to_sse_ms":14,"sse_to_present_ms":22,"prewarm_hit":true,"opacity_mode":true,"hero_cache_hit":true}`
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status=%d body=%s, want 204", rec.Code, rec.Body.String())
		}

		// 负值与超大值被限幅到 [0, 60000]。
		recClamp := httptest.NewRecorder()
		bodyClamp := `{"event":"mayhem_overlay_present_timing","reason":"presented","state_to_sse_ms":-5,"sse_to_present_ms":999999,"prewarm_hit":false,"opacity_mode":false,"hero_cache_hit":false}`
		a.handleClientDiagnostic(recClamp, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(bodyClamp)))
		if recClamp.Code != http.StatusNoContent {
			t.Fatalf("clamp status=%d, want 204", recClamp.Code)
		}

		// 未知字段拒绝。
		recBad := httptest.NewRecorder()
		a.handleClientDiagnostic(recBad, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"mayhem_overlay_present_timing","reason":"presented","puuid":"secret"}`)))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("unknown field should return 400, got %d", recBad.Code)
		}

		rows := readDiagnosticEvents(t, store, "mayhem_overlay_present_timing")
		if len(rows) != 2 {
			t.Fatalf("expected 2 diagnostic events, got %d: %+v", len(rows), rows)
		}
		if rows[0]["state_to_sse_ms"] != float64(14) || rows[0]["sse_to_present_ms"] != float64(22) ||
			rows[0]["prewarm_hit"] != true || rows[0]["opacity_mode"] != true || rows[0]["hero_cache_hit"] != true {
			t.Fatalf("first event mismatch: %+v", rows[0])
		}
		if rows[1]["state_to_sse_ms"] != float64(0) || rows[1]["sse_to_present_ms"] != float64(60000) {
			t.Fatalf("second event clamp mismatch: %+v", rows[1])
		}
		raw, _ := json.Marshal(rows)
		if strings.Contains(string(raw), "secret") {
			t.Fatalf("unexpected secret leaked into diagnostics: %s", raw)
		}
	})
}

// TestR329T59Rework1ForgeSuppressedNoHotFollowNoDoubleBitBltAndCleanProbeMetric 回归验证返工项 1 与建议 4：
// 1. 锻造器静默期间（IsForgeSuppressed()==true）绝不触发 55ms 热跟拍（维持 Idle 180ms+）；
// 2. 静默期间单帧仅做 1 次 3/4 并集带 BitBlt（ForceFullBand=true, CandidateCardCount=0），零同帧双采；
// 3. 静默期间不写入 probeFirstHitAt，离开锻造器后紧接着弹出真实海克斯时 probe_to_emit_ms 不被此前停留时长污染。
func TestR329T59Rework1ForgeSuppressedNoHotFollowNoDoubleBitBltAndCleanProbeMetric(t *testing.T) {
	manifest, forgeView := loadR328T47ForgeFixture(t)
	fRect := manifest.GameRect
	fLay3, _ := ComputeMayhemLayout(fRect, 3, 1.0, nil)
	unionBand, okUnion := ComputeMayhemCaptureUnionBand(fRect, nil)
	if !okUnion {
		t.Fatal("compute union band failed")
	}

	emptyImg := image.NewNRGBA(image.Rect(0, 0, fRect.W, fRect.H))
	for i := 0; i < len(emptyImg.Pix); i += 4 {
		emptyImg.Pix[i], emptyImg.Pix[i+1], emptyImg.Pix[i+2], emptyImg.Pix[i+3] = 36, 48, 60, 255
	}
	emptyView := NewMayhemPixelViewFromImage(emptyImg, image.Point{})

	icon1 := r327SynthIconVec(69101)
	icon2 := r327SynthIconVec(69102)
	icon3 := r327SynthIconVec(69103)
	catalog := []MayhemCatalogEntry{
		{ID: 69101, Name: "真海克斯甲", Rarity: MayhemRarityGold, IconVec: icon1},
		{ID: 69102, Name: "真海克斯乙", Rarity: MayhemRarityGold, IconVec: icon2},
		{ID: 69103, Name: "真海克斯丙", Rarity: MayhemRarityGold, IconVec: icon3},
	}
	realAugView := r327BuildCardsPanelFrame(fRect, MayhemRarityGold, []int64{69101, 69102, 69103}, map[int64][]byte{
		69101: icon1, 69102: icon2, 69103: icon3,
	}, nil)

	var clockNs atomic.Int64
	clockNs.Store(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC).UnixNano())
	virtualNow := func() time.Time { return time.Unix(0, clockNs.Load()).UTC() }
	advanceClock := func(d time.Duration) { clockNs.Add(int64(d)) }

	ocr := &r328T47RectAwareOCR{available: true}
	ocr.setLayoutAndTexts(fLay3,
		map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
		map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
	)

	// 帧序：
	// 0: 空屏；1-2: 进入并确认锻造器页（第 2 帧后进入 forgeSuppressed）；
	// 3-6: 连续 4 帧停留锻造器（每帧停 180ms 合计 > 720ms，必须零热跟拍、零双 BitBlt、零 probeFirstHitAt 写入）；
	// 7: 空屏离开锻造器；8-9: 弹出真实海克斯三选一。
	steps := []r329T59CapturerStep{
		{view: emptyView, probeCapMs: 15, fullCapMs: 25},   // 0: idle empty
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 1: forge frame 1 (Appearing)
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 2: forge frame 2 -> enterForgeSuppressed
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 3: forge suppressed stay 1
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 4: forge suppressed stay 2
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 5: forge suppressed stay 3
		{view: forgeView, probeCapMs: 15, fullCapMs: 25},   // 6: forge suppressed stay 4
		{view: emptyView, probeCapMs: 15, fullCapMs: 25},   // 7: leave forge (clearForgeSuppressed)
		{view: realAugView, probeCapMs: 15, fullCapMs: 25}, // 8: real augment fast-enter appear
		{view: realAugView, probeCapMs: 15, fullCapMs: 25}, // 9: real augment active
	}
	capStub := &r329T59ScriptedCapturer{
		rect:         fRect,
		steps:        steps,
		advanceClock: advanceClock,
		doneCh:       make(chan struct{}),
		onStep: func(stepIdx int, _ r329T59CapturerStep) {
			if stepIdx == 8 {
				ocr.setLayoutAndTexts(fLay3,
					map[int]string{0: "真海克斯甲", 1: "真海克斯乙", 2: "真海克斯丙"},
					map[int]string{0: "", 1: "", 2: ""},
				)
			}
		},
	}

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = virtualNow
	engCfg.IdlePollInterval = defaultMayhemProcIdlePollInterval
	engCfg.ActivePollInterval = defaultMayhemProcActivePollInterval

	var (
		delaysMu sync.Mutex
		delays   []recordedPollDelay
	)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	procDone := make(chan int, 1)
	go func() {
		defer outW.Close()
		code := runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
			Capturer:        capStub,
			OCR:             ocr,
			EngineCfg:       &engCfg,
			MetricsInterval: time.Hour,
			Now:             virtualNow,
			PID:             5911,
			onPollDelay: func(phase MayhemRecognizerPhase, elapsed, delay time.Duration) {
				delaysMu.Lock()
				delays = append(delays, recordedPollDelay{phase: phase, elapsed: elapsed, delay: delay})
				delaysMu.Unlock()
				advanceClock(delay)
			},
		})
		procDone <- code
	}()

	reader := NewMayhemRecognizerLineReader(outR)
	if _, err := reader.ReadMessage(); err != nil {
		t.Fatalf("read ready: %v", err)
	}
	catLines, err := EncodeMayhemInitCatalogCommands(catalog, nil)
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
		GameIDHash:  "r329rework1forge",
		ChampionID:  222,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
	}); err != nil {
		t.Fatal(err)
	}

	var (
		msgsMu sync.Mutex
		states []MayhemRecognizerStateEvent
		diags  []MayhemRecognizerDiagEvent
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			msg, rErr := reader.ReadMessage()
			if rErr != nil {
				return
			}
			msgsMu.Lock()
			if msg.Type == MayhemMsgState && msg.State != nil {
				states = append(states, *msg.State)
			}
			if msg.Type == MayhemMsgDiag && msg.Diag != nil {
				diags = append(diags, *msg.Diag)
			}
			msgsMu.Unlock()
		}
	}()

	select {
	case <-capStub.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for forge suppressed replay")
	}
	_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "done"})
	_ = inW.Close()
	code := <-procDone
	<-readDone
	if code != 0 {
		t.Fatalf("subprocess exited with code=%d, want 0", code)
	}

	logs := capStub.snapshotLogs()
	delaysMu.Lock()
	gotDelays := append([]recordedPollDelay(nil), delays...)
	delaysMu.Unlock()
	if len(logs) < len(steps) || len(gotDelays) < len(steps) {
		t.Fatalf("insufficient logs/delays: logs=%d delays=%d", len(logs), len(gotDelays))
	}

	// 帧 3-6 为锻造器静默停留期：必须单次并集带 BitBlt（零双采）、ForceFullBand=true、CandidateCardCount=0，且绝不切到 55ms 热跟拍。
	for i := 3; i <= 6; i++ {
		if !logs[i].hint.ForceFullBand || logs[i].hint.CandidateCardCount != 0 {
			t.Fatalf("forge suppressed frame %d expected ForceFullBand=true CandidateCardCount=0, got hint=%+v", i, logs[i].hint)
		}
		if len(logs[i].bands) != 1 || logs[i].bands[0] != unionBand {
			t.Fatalf("forge suppressed frame %d must do single unionBand BitBlt (no double capture), got bands=%v want=[%v]", i, logs[i].bands, unionBand)
		}
		eff := gotDelays[i].elapsed + gotDelays[i].delay
		if eff < defaultMayhemProcIdlePollInterval {
			t.Fatalf("forge suppressed frame %d must not enter 55ms hot-follow, got eff=%v (%+v)", i, eff, gotDelays[i])
		}
	}

	// 核对锻造器期间发出强制真隐藏且无任何误显，随后真实海克斯正常 appear 且 probe_to_emit_ms 未被锻造器停留时长（>700ms）污染。
	msgsMu.Lock()
	gotStates := append([]MayhemRecognizerStateEvent(nil), states...)
	gotDiags := append([]MayhemRecognizerDiagEvent(nil), diags...)
	msgsMu.Unlock()

	sawForgeHide := false
	sawAugAppear := false
	for _, st := range gotStates {
		if st.Page == MayhemPageForge && st.ForceNativeHide && !st.Visible {
			sawForgeHide = true
		}
		if st.Visible {
			if st.Page == MayhemPageForge {
				t.Fatalf("forge state must never be Visible=true: %+v", st)
			}
			if st.Trigger == MayhemTriggerAppear {
				sawAugAppear = true
			}
		}
	}
	if !sawForgeHide || !sawAugAppear {
		t.Fatalf("expected forge hide and subsequent real augment appear, forgeHide=%v augAppear=%v states=%+v", sawForgeHide, sawAugAppear, gotStates)
	}

	var appearDiag *MayhemRecognizerDiagEvent
	for i := range gotDiags {
		if gotDiags[i].Event == "mayhem_augment_round_observed" && gotDiags[i].Payload["trigger"] == MayhemTriggerAppear {
			appearDiag = &gotDiags[i]
			break
		}
	}
	if appearDiag == nil {
		t.Fatalf("expected appear diag after leaving forge, got %+v", gotDiags)
	}
	probeToEmit := int64FromAny(appearDiag.Payload["probe_to_emit_ms"])
	gateToEmit := int64FromAny(appearDiag.Payload["gate_to_emit_ms"])
	if probeToEmit < 0 || probeToEmit > 150 {
		t.Fatalf("probe_to_emit_ms=%d was polluted by earlier forge stay (want <=150ms), payload=%+v", probeToEmit, appearDiag.Payload)
	}
	if gateToEmit < 0 || gateToEmit > 150 {
		t.Fatalf("gate_to_emit_ms=%d out of range, payload=%+v", gateToEmit, appearDiag.Payload)
	}
}

// TestR329T59Rework1SameCardReexpandMisclassifiedRarityDoesNotAdvance 回归验证返工项 2：
//  1. 同卡重展首帧出现品质误判（如 Prismatic->Gold）+ 标题全遮挡时，即使 matchedCount==0，因存在 iconMatched 且无 definitelyChanged，
//     classifySuspendedResume 必须返回 uncertain 而绝不误推进轮次；次帧品质恢复后无损 Resume 原轮次；
//  2. 同卡重展图标落入灰区（无 iconMatched 但也无 definitelyChanged）+ 品质误判同样返回 uncertain 不推进；
//  3. 真跨品质新轮（无 iconMatched 且至少 1 槽 definitelyChanged，即使 curStable=false）仍立即返回 advance。
func TestR329T59Rework1SameCardReexpandMisclassifiedRarityDoesNotAdvance(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 14, 13, 10, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 7101, Name: "重展卡甲", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(7101)},
		{ID: 7102, Name: "重展卡乙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(7102)},
		{ID: 7103, Name: "重展卡丙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(7103)},
		{ID: 7201, Name: "新轮金甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(7201)},
		{ID: 7202, Name: "新轮金乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(7202)},
		{ID: 7203, Name: "新轮金丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(7203)},
	}
	iconMap := map[int64][]byte{}
	for _, c := range catalog {
		iconMap[c.ID] = c.IconVec
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{7101, 7102, 7103}, iconMap, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRarityPrismatic, false, true)

	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "重展卡甲", 1: "重展卡乙", 2: "重展卡丙"})
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 先建立并收起第 1 轮（Prismatic）。
	eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	if eng.CurrentRound() != 1 || eng.Phase() != MayhemPhaseActive {
		t.Fatalf("round 1 setup failed: round=%d phase=%v", eng.CurrentRound(), eng.Phase())
	}
	for i := 1; i <= 5; i++ {
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(100+i*55) * time.Millisecond)})
	}
	if !eng.suspended.valid || eng.suspended.round != 1 {
		t.Fatalf("expected round 1 suspended, got valid=%v round=%d", eng.suspended.valid, eng.suspended.round)
	}

	var sameIcons [4][mayhemIconVecLen]uint8
	var sameIconOK [4]bool
	for i := 0; i < 3; i++ {
		v, ok := ExtractMayhemIconVector(r1View, lay3.Slots[i].IconRect)
		if !ok {
			t.Fatalf("extract r1 icon %d failed", i)
		}
		sameIcons[i] = v
		sameIconOK[i] = true
	}
	var emptyFPs [4]MayhemTitleFingerprint
	var unstable [4]bool
	var fastClear [4]bool

	// 1. 同卡重展首帧：品质误判为 Gold + 标题全遮挡（TooltipBlocked=true）+ 图标完全一致（iconMatchedCount=3, definitelyChangedCount=0）。
	misclassifiedGate := MayhemGateResult{
		Present:        true,
		CardCount:      3,
		Rarity:         MayhemRarityGold,
		Layout:         lay3,
		TooltipBlocked: []bool{true, true, true},
	}
	decSame, _, _ := eng.classifySuspendedResume(misclassifiedGate, &sameIcons, &sameIconOK, &emptyFPs, &unstable, &fastClear)
	if decSame != mayhemSuspendUncertain {
		t.Fatalf("same-card re-expand with misclassified rarity + occluded titles must return uncertain, got %v", decSame)
	}

	// 2. 同卡重展灰区：品质误判为 Gold + 标题全遮挡 + 图标受流光轻微偏亮（iconMAD≈13，落在 (10,18) 灰区，无 iconMatched 也无 definitelyChanged）。
	var grayIcons [4][mayhemIconVecLen]uint8
	for i := 0; i < 3; i++ {
		for j := 0; j < mayhemIconVecLen; j++ {
			v := int(sameIcons[i][j]) + 13
			if v > 255 {
				v = 255
			}
			grayIcons[i][j] = uint8(v)
		}
	}
	decGray, _, _ := eng.classifySuspendedResume(misclassifiedGate, &grayIcons, &sameIconOK, &emptyFPs, &unstable, &fastClear)
	if decGray != mayhemSuspendUncertain {
		t.Fatalf("same-card re-expand with gray-zone icon + misclassified rarity must return uncertain, got %v", decGray)
	}

	// 3. 端到端验证：先给一帧同卡但被误标为 Gold 且标题区域强高亮遮挡的帧，轮次不得推进；紧接着恢复真 Prismatic 帧，仍恢复第 1 轮。
	miscoloredSame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{7101, 7102, 7103}, iconMap, nil)
	miscoloredSame = r327CloneModifySlotROIs(miscoloredSame, lay3, []int{0, 1, 2}, 0, 180, false)
	eng.ProcessFrame(MayhemFrameInput{View: miscoloredSame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(600 * time.Millisecond)})
	if eng.CurrentRound() != 1 {
		t.Fatalf("misclassified same-card re-expand frame must not advance round, got round=%d", eng.CurrentRound())
	}
	eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(655 * time.Millisecond)})
	outResume := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(710 * time.Millisecond)})
	if eng.CurrentRound() != 1 || eng.Phase() != MayhemPhaseActive {
		t.Fatalf("after true rarity restored, should stay round 1 active, got round=%d phase=%v events=%+v", eng.CurrentRound(), eng.Phase(), outResume.StateEvents)
	}

	// 4. 对比验证：真跨品质新轮（R2 Gold 新图标，无 iconMatched 且 3 槽 definitelyChanged，即使 curStable=false）仍立即返回 advance。
	for i := 1; i <= 5; i++ {
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(800+i*55) * time.Millisecond)})
	}
	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{7201, 7202, 7203}, iconMap, nil)
	var newIcons [4][mayhemIconVecLen]uint8
	var newIconOK [4]bool
	for i := 0; i < 3; i++ {
		v, ok := ExtractMayhemIconVector(r2View, lay3.Slots[i].IconRect)
		if !ok {
			t.Fatalf("extract r2 icon %d failed", i)
		}
		newIcons[i] = v
		newIconOK[i] = true
	}
	decNew, _, _ := eng.classifySuspendedResume(MayhemGateResult{
		Present:   true,
		CardCount: 3,
		Rarity:    MayhemRarityGold,
		Layout:    lay3,
	}, &newIcons, &newIconOK, &emptyFPs, &unstable, &fastClear)
	if decNew != mayhemSuspendAdvance {
		t.Fatalf("true cross-rarity new round with definitelyChanged icons should advance immediately, got %v", decNew)
	}
}

// TestR329T59Rework1SlowFrameThrottledBlocksHotFollow 回归验证返工项 3(A) 与建议 4：
// 当引擎触发慢帧自保护降频（throttled=true, SuggestedPollInterval=360ms < 400ms）时，
// 即使顶带命中（ProbeHit=true）也必须禁止进入 55ms 热跟拍，维持 360ms 慢帧自保护且强制走 3/4 并集带。
func TestR329T59Rework1SlowFrameThrottledBlocksHotFollow(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	var f1 loadedR325Fixture
	found := false
	for _, fx := range fixtures {
		if filepath.Base(fx.item.File) == "v1-007.7s-appear-1.jpg" {
			f1 = fx
			found = true
			break
		}
	}
	if !found {
		t.Fatal("missing v1-007.7s-appear-1.jpg fixture")
	}
	rect := f1.item.GameRect
	unionBand, okUnion := ComputeMayhemCaptureUnionBand(rect, nil)
	if !okUnion {
		t.Fatal("compute union band failed")
	}

	// 1. 直接验证 pacer 在 target=360ms + disableHotFollow=true 时拒绝热跟拍。
	baseTime := time.Date(2026, 12, 14, 13, 20, 0, 0, time.UTC)
	var pacer mayhemPollPacer
	d := pacer.nextDelayWithOptions(mayhemPollPacerOpts{
		target:           360 * time.Millisecond,
		frameElapsed:     30 * time.Millisecond,
		phase:            MayhemPhaseIdle,
		captureMs:        20,
		captured:         true,
		windowFound:      true,
		now:              baseTime,
		activeTarget:     defaultMayhemProcActivePollInterval,
		probeHit:         true,
		probeCardCount:   3,
		disableHotFollow: true,
	})
	if pacer.hotFollowActive || d != 330*time.Millisecond {
		t.Fatalf("throttled 360ms with disableHotFollow=true must not enter hot-follow, active=%v delay=%v want=330ms", pacer.hotFollowActive, d)
	}

	// 2. 端到端验证：在 runMayhemRecognizerProcess 中通过慢帧识别触发 engine.throttled=true（360ms），
	// 随后即便帧顶带命中（f1.view 流光首帧，ProbeHit=true 且 Gate.Present=false），仍不拉回 55ms 热跟拍且走并集带。
	var clockNs atomic.Int64
	clockNs.Store(baseTime.UnixNano())
	// 每次 Now() 推进 12ms，使单帧 ProcessFrame（startWall -> finishFrameMetrics 之间至少 1 次 Now）超 SlowFrameBudgetMs=5ms。
	virtualNow := func() time.Time {
		return time.Unix(0, clockNs.Add(int64(12*time.Millisecond))).UTC()
	}

	steps := []r329T59CapturerStep{
		{view: f1.view, probeCapMs: 5, fullCapMs: 5}, // 0: slow frame 1
		{view: f1.view, probeCapMs: 5, fullCapMs: 5}, // 1: slow frame 2 -> throttled=true (360ms)
		{view: f1.view, probeCapMs: 5, fullCapMs: 5}, // 2: throttled 期间顶带命中 -> 禁入热跟拍且单次并集带
		{view: f1.view, probeCapMs: 5, fullCapMs: 5}, // 3: 维持 360ms
	}
	capStub := &r329T59ScriptedCapturer{
		rect:   rect,
		steps:  steps,
		doneCh: make(chan struct{}),
	}

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = virtualNow
	engCfg.IdlePollInterval = defaultMayhemProcIdlePollInterval // 180ms -> throttled 后为 360ms
	engCfg.ActivePollInterval = defaultMayhemProcActivePollInterval
	engCfg.SlowFrameBudgetMs = 5
	engCfg.SlowFrameConsecutive = 2

	var (
		delaysMu sync.Mutex
		delays   []recordedPollDelay
	)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	procDone := make(chan int, 1)
	go func() {
		defer outW.Close()
		code := runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
			Capturer:        capStub,
			OCR:             &r327ScriptedSlotOCR{available: true},
			EngineCfg:       &engCfg,
			MetricsInterval: time.Hour,
			Now:             virtualNow,
			PID:             5912,
			onPollDelay: func(phase MayhemRecognizerPhase, elapsed, delay time.Duration) {
				delaysMu.Lock()
				delays = append(delays, recordedPollDelay{phase: phase, elapsed: elapsed, delay: delay})
				delaysMu.Unlock()
			},
		})
		procDone <- code
	}()

	reader := NewMayhemRecognizerLineReader(outR)
	if _, err := reader.ReadMessage(); err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		Seq:         1,
		GameIDHash:  "r329rework1throttled",
		ChampionID:  222,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true},
	}); err != nil {
		t.Fatal(err)
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, rErr := reader.ReadMessage(); rErr != nil {
				return
			}
		}
	}()

	select {
	case <-capStub.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for throttled replay")
	}
	_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "done"})
	_ = inW.Close()
	if code := <-procDone; code != 0 {
		t.Fatalf("subprocess exited with code=%d", code)
	}
	<-readDone

	logs := capStub.snapshotLogs()
	delaysMu.Lock()
	gotDelays := append([]recordedPollDelay(nil), delays...)
	delaysMu.Unlock()
	if len(logs) < len(steps) || len(gotDelays) < len(steps) {
		t.Fatalf("insufficient logs/delays: logs=%d delays=%d", len(logs), len(gotDelays))
	}
	// 帧 1 触发 throttled 后，帧 1/2/3 的有效轮询周期均须为 360ms（绝不被 probeHit 拉回 55ms），且帧 2/3 走并集带单次 BitBlt。
	for i := 1; i <= 3; i++ {
		if !logs[i].probeHit {
			t.Fatalf("frame %d expected probeHit=true on glow frame, got %+v", i, logs[i])
		}
		eff := gotDelays[i].elapsed + gotDelays[i].delay
		if eff != 360*time.Millisecond {
			t.Fatalf("throttled frame %d should stay at 360ms even with probeHit=true, got eff=%v (%+v)", i, eff, gotDelays[i])
		}
	}
	for i := 2; i <= 3; i++ {
		if !logs[i].hint.ForceFullBand || logs[i].hint.CandidateCardCount != 0 {
			t.Fatalf("throttled frame %d expected ForceFullBand=true CandidateCardCount=0, got hint=%+v", i, logs[i].hint)
		}
		if len(logs[i].bands) != 1 || logs[i].bands[0] != unionBand {
			t.Fatalf("throttled frame %d expected single unionBand BitBlt, got bands=%v want=[%v]", i, logs[i].bands, unionBand)
		}
	}
}

// TestR329T59Rework1HotFollowExhaustionWritesCooldownAndEarlyMissClearsCooldown 回归验证返工项 3(B)：
// 1. 帧数耗尽（hotFollowFramesLeft<=0）末帧恰逢单帧 miss 时，一律写入 1500ms 冷却，冷却内 probeHit 不重入热跟拍；
// 2. 时间窗口耗尽（now>=hotFollowUntil）末帧恰逢单帧 miss 时，同样一律写入冷却；
// 3. 仅在窗口未耗尽且连续丢失 MaxMisses 帧提前退出时清零冷却，下一帧 probeHit 可立即重入热跟拍。
func TestR329T59Rework1HotFollowExhaustionWritesCooldownAndEarlyMissClearsCooldown(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 13, 30, 0, 0, time.UTC)

	t.Run("FrameExhaustedOnSingleMissWritesCooldown", func(t *testing.T) {
		var p mayhemPollPacer
		now := t0
		// 首帧触发热跟拍（hotFollowFramesLeft = 15）。
		p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		if !p.hotFollowActive {
			t.Fatal("expected hot-follow active after initial probeHit")
		}
		// 跑完前 MaxFrames-1 帧命中（间隔 40ms，总时长 560ms < 850ms 窗口，确保是帧数先耗尽）。
		for i := 0; i < defaultMayhemProcHotFollowMaxFrames-1; i++ {
			now = now.Add(40 * time.Millisecond)
			p.nextDelayWithOptions(mayhemPollPacerOpts{
				target:         180 * time.Millisecond,
				phase:          MayhemPhaseIdle,
				captured:       true,
				windowFound:    true,
				now:            now,
				activeTarget:   55 * time.Millisecond,
				probeHit:       true,
				probeCardCount: 3,
			})
			if !p.hotFollowActive {
				t.Fatalf("hot-follow ended early at step %d", i)
			}
		}
		// 末帧（hotFollowFramesLeft 归 0）恰逢单帧 miss（missStreak=1 < MaxMisses）：必须写冷却！
		now = now.Add(40 * time.Millisecond)
		dExit := p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:       180 * time.Millisecond,
			phase:        MayhemPhaseIdle,
			captured:     true,
			windowFound:  true,
			now:          now,
			activeTarget: 55 * time.Millisecond,
			probeHit:     false,
		})
		if p.hotFollowActive {
			t.Fatal("expected hot-follow exit when frames exhausted")
		}
		if p.hotFollowCooldownUntil != now.Add(defaultMayhemProcHotFollowCooldown) {
			t.Fatalf("frame-exhausted exit on single miss must write cooldown=%v, got %v", now.Add(defaultMayhemProcHotFollowCooldown), p.hotFollowCooldownUntil)
		}
		if dExit != 180*time.Millisecond {
			t.Fatalf("after exhaustion exit expected 180ms Idle delay, got %v", dExit)
		}
		// 冷却期内再次 probeHit 不得重入热跟拍。
		now = now.Add(180 * time.Millisecond)
		dCool := p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		if p.hotFollowActive || dCool != 180*time.Millisecond {
			t.Fatalf("probeHit during cooldown must not re-enter hot-follow, active=%v delay=%v", p.hotFollowActive, dCool)
		}
	})

	t.Run("TimeExhaustedOnSingleMissWritesCooldown", func(t *testing.T) {
		var p mayhemPollPacer
		now := t0
		p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		// 推进至时间窗口耗尽（now == t0 + 850ms，此时 framesLeft 仍充裕）并恰逢单帧 miss。
		now = now.Add(defaultMayhemProcHotFollowWindow)
		p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:       180 * time.Millisecond,
			phase:        MayhemPhaseIdle,
			captured:     true,
			windowFound:  true,
			now:          now,
			activeTarget: 55 * time.Millisecond,
			probeHit:     false,
		})
		if p.hotFollowActive {
			t.Fatal("expected hot-follow exit when time window exhausted")
		}
		if p.hotFollowCooldownUntil != now.Add(defaultMayhemProcHotFollowCooldown) {
			t.Fatalf("time-exhausted exit on single miss must write cooldown=%v, got %v", now.Add(defaultMayhemProcHotFollowCooldown), p.hotFollowCooldownUntil)
		}
		// 冷却期内再次 probeHit 不得重入热跟拍。
		now = now.Add(200 * time.Millisecond)
		p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		if p.hotFollowActive {
			t.Fatal("probeHit during time-exhausted cooldown must not re-enter hot-follow")
		}
	})

	t.Run("EarlyConsecutiveMaxMissesClearsCooldown", func(t *testing.T) {
		var p mayhemPollPacer
		now := t0
		p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		// 窗口未耗尽时连丢 MaxMisses（2 帧）提前退出 -> 必须清冷却。
		for i := 0; i < defaultMayhemProcHotFollowMaxMisses; i++ {
			now = now.Add(55 * time.Millisecond)
			p.nextDelayWithOptions(mayhemPollPacerOpts{
				target:       180 * time.Millisecond,
				phase:        MayhemPhaseIdle,
				captured:     true,
				windowFound:  true,
				now:          now,
				activeTarget: 55 * time.Millisecond,
				probeHit:     false,
			})
		}
		if p.hotFollowActive || !p.hotFollowCooldownUntil.IsZero() {
			t.Fatalf("early MaxMisses exit must clear cooldown, active=%v cooldown=%v", p.hotFollowActive, p.hotFollowCooldownUntil)
		}
		// 紧接着再次 probeHit 应能立即重入 55ms 热跟拍。
		now = now.Add(180 * time.Millisecond)
		dReenter := p.nextDelayWithOptions(mayhemPollPacerOpts{
			target:         180 * time.Millisecond,
			phase:          MayhemPhaseIdle,
			captured:       true,
			windowFound:    true,
			now:            now,
			activeTarget:   55 * time.Millisecond,
			probeHit:       true,
			probeCardCount: 3,
		})
		if !p.hotFollowActive || dReenter != 55*time.Millisecond {
			t.Fatalf("after early MaxMisses exit, next probeHit should re-enter 55ms hot-follow, active=%v delay=%v", p.hotFollowActive, dReenter)
		}
	})
}

// 确保辅助函数不被误报未使用（errors 已在其它测试同包共享，此处保持显式使用）。
var _ = errors.Is
