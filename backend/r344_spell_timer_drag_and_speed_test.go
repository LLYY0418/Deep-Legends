package main

import (
	"context"
	"image"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r344SetWindowForeground 动态切换测试截图器的前台焦点状态，用于验证失焦立即停止跟踪。
func r344SetWindowForeground(capr *r343CroppingCapturer, fg bool) {
	capr.mu.Lock()
	capr.winInfo.Foreground = fg
	capr.mu.Unlock()
}

// r344MaxCapturesInWindow 统计截图记录在任意 window 时长滑窗内的最大次数。
func r344MaxCapturesInWindow(recs []r343TimedCaptureRecord, window time.Duration) int {
	maxCount := 0
	for i := range recs {
		count := 0
		for j := i; j < len(recs); j++ {
			if recs[j].At.Sub(recs[i].At) < window {
				count++
			}
		}
		if count > maxCount {
			maxCount = count
		}
	}
	return maxCount
}

// r344ExpectPanelAndOverlayWithin3px 计算期望浮层坐标，校验面板与浮层位置误差均 <= 3px。
func r344ExpectPanelAndOverlayWithin3px(
	t *testing.T,
	sess *spellTimerSession,
	ov *r343TrackingOverlay,
	wantPanel spellTimerPanel,
	clientW, clientH int,
	origin image.Point,
	timeout time.Duration,
	desc string,
) {
	t.Helper()
	wantCards := computeSpellTimerCardRects(wantPanel, false, clientW, clientH, []spellTimerRowCard{{
		Row:    0,
		Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling}},
	}})
	wantPos := origin.Add(wantCards[0].Rect.Min)

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		vis, _, _, _, pos, _ := ov.Snapshot()
		sess.mu.Lock()
		p := sess.layout.panel
		sess.mu.Unlock()
		if vis &&
			math.Abs(float64(pos.X-wantPos.X)) <= 3 &&
			math.Abs(float64(pos.Y-wantPos.Y)) <= 3 &&
			math.Abs(p.cx-wantPanel.cx) <= 3 &&
			math.Abs(p.line-wantPanel.line) <= 3 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	vis, _, moves, hides, pos, _ := ov.Snapshot()
	sess.mu.Lock()
	p := sess.layout.panel
	sess.mu.Unlock()
	t.Fatalf("%s 超时：vis=%v moves=%d hides=%d gotPos=%v wantPos=%v gotPanel=(%.1f,%.1f) wantPanel=(%.1f,%.1f)",
		desc, vis, moves, hides, pos, wantPos, p.cx, p.line, wantPanel.cx, wantPanel.line)
}

// r344PrepareRecordedTabHold 建立会话、完成首次校准并记录第 0 行第 0 个技能，保持按住 Tab 且浮层可见。
func r344PrepareRecordedTabHold(
	t *testing.T,
	fx spellTimerFixture,
	origin image.Point,
) (*spellTimerSession, *fakeSpellTimerClock, *r343CroppingCapturer, *r343TrackingOverlay, *fakeSpellInputSource, int, int, spellTimerPanel, int64) {
	t.Helper()
	baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
	_, sess, clk, _, capr, ov, inp, _ := newR343TestSession(t, fx, baseView, clientW, clientH, origin)

	qpc0, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	waitSpellTimerCondition(t, 3*time.Second, "initial calibrated", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.calibrated
	})
	ix0, iy0 := spellTimerIconXY(basePanel, false, 0, 0)
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: origin.X + int(math.Round(ix0+12*basePanel.s)), Y: origin.Y + int(math.Round(iy0+12*basePanel.s)),
		ClickQPC: qpc0, TabQPC: qpc0,
	})
	waitSpellTimerCondition(t, 2*time.Second, "overlay visible", func() bool {
		vis, _, _, _, _, frame := ov.Snapshot()
		return vis && frame != nil
	})
	return sess, clk, capr, ov, inp, clientW, clientH, basePanel, qpc0
}

// TestR344P4DragPauseResumeAndHoldBeforeDrag 覆盖 P4 全部拖动轨迹：
// 连续拖、停 300ms 再拖、停 600ms 再拖、停 3 秒再拖、按住 700ms 再拖、快速甩动；
// 验证最终误差 <= 3px，以及跟随期 <= 10次/秒、停顿低频期 <= 3次/秒且仅截小图。
func TestR344P4DragPauseResumeAndHoldBeforeDrag(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0] // open-08-before.jpg
	origin := image.Pt(80, 40)

	// 预先构建常用平移视图，避免子测试在计时循环内做整图拷贝
	type shiftView struct {
		view  MayhemPixelView
		panel spellTimerPanel
	}
	shiftsToBuild := [][2]int{
		{40, -25},
		{80, -50},
		{115, -70},
		{160, -100},
		{200, -125},
		{240, -150},
		{180, -90},
		{550, 140},
	}
	views := make(map[[2]int]shiftView, len(shiftsToBuild))
	var clientW, clientH int
	for _, off := range shiftsToBuild {
		v, cw, ch, p := buildR343TranslatedClientView(t, fx, off[0], off[1])
		views[off] = shiftView{view: v, panel: p}
		clientW, clientH = cw, ch
	}
	fullArea := clientW * clientH

	t.Run("continuous_drag", func(t *testing.T) {
		t.Parallel()
		sess, clk, capr, ov, inp, cw, ch, basePanel, qpc0 := r344PrepareRecordedTabHold(t, fx, origin)
		_, showsBefore, _, hidesBefore, _, _ := ov.Snapshot()
		capStart := capr.Count()

		qpcDrag, _ := clk.QPC()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpcDrag, TabQPC: qpc0,
		})
		for _, off := range [][2]int{{40, -25}, {80, -50}, {115, -70}, {160, -100}, {240, -150}} {
			capr.SetView(views[off].view)
			time.Sleep(120 * time.Millisecond)
		}
		r344ExpectPanelAndOverlayWithin3px(t, sess, ov, views[[2]int{240, -150}].panel, cw, ch, origin, 3*time.Second, "continuous drag")

		vis, showsAfter, movesAfter, hidesAfter, _, _ := ov.Snapshot()
		if !vis || hidesAfter != hidesBefore || movesAfter == 0 || showsAfter != showsBefore {
			t.Fatalf("连续拖动应仅 Move 不重画不闪烁：vis=%v hides %d->%d shows %d->%d moves=%d",
				vis, hidesBefore, hidesAfter, showsBefore, showsAfter, movesAfter)
		}
		recs := capr.Records()[capStart:]
		if maxRate := r344MaxCapturesInWindow(recs, time.Second); maxRate > 10 {
			t.Fatalf("跟随期 1 秒内截图 %d 次，超过 10 次上限", maxRate)
		}
		for _, r := range recs {
			if r.Rect.Dx()*r.Rect.Dy() > fullArea/4 {
				t.Fatalf("跟随期不应截大图：%v", r.Rect)
			}
		}
	})

	runPauseThenDrag := func(t *testing.T, pauseDur time.Duration, checkLowFreq bool) {
		t.Helper()
		sess, clk, capr, ov, inp, cw, ch, basePanel, qpc0 := r344PrepareRecordedTabHold(t, fx, origin)

		qpcDrag, _ := clk.QPC()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpcDrag, TabQPC: qpc0,
		})

		// 第一段拖到 (115, -70)
		_, showsLeg1Before, movesLeg1Before, hidesLeg1Before, _, _ := ov.Snapshot()
		for _, off := range [][2]int{{40, -25}, {80, -50}, {115, -70}} {
			capr.SetView(views[off].view)
			time.Sleep(120 * time.Millisecond)
		}
		r344ExpectPanelAndOverlayWithin3px(t, sess, ov, views[[2]int{115, -70}].panel, cw, ch, origin, 3*time.Second, "first leg (115,-70)")
		vis1, showsLeg1After, movesLeg1After, hidesLeg1After, _, _ := ov.Snapshot()
		if !vis1 || hidesLeg1After != hidesLeg1Before || movesLeg1After <= movesLeg1Before || showsLeg1After != showsLeg1Before {
			t.Fatalf("第一段拖动应仅 Move 不重画不闪烁：vis=%v hides %d->%d shows %d->%d moves %d->%d",
				vis1, hidesLeg1Before, hidesLeg1After, showsLeg1Before, showsLeg1After, movesLeg1Before, movesLeg1After)
		}

		// 停顿等待；长停顿检查低频速率 <= 3次/秒 且仅截紧凑缺口小图
		var pauseStartIdx int
		if checkLowFreq {
			// 等待高频稳定帧完成后进入低频期
			time.Sleep(300 * time.Millisecond)
			pauseStartIdx = capr.Count()
		}
		time.Sleep(pauseDur)
		if checkLowFreq {
			lowRecs := capr.Records()[pauseStartIdx:]
			if len(lowRecs) == 0 {
				t.Fatalf("停顿 %s 期间应保持低频缺口小图检查，实际 0 次", pauseDur)
			}
			if maxLow := r344MaxCapturesInWindow(lowRecs, time.Second); maxLow > 3 {
				t.Fatalf("停顿低频期 1 秒内截图 %d 次，超过 3 次上限", maxLow)
			}
			confirmMaxArea := spellTimerNotchConfirmRect(views[[2]int{115, -70}].panel, cw, ch)
			limitArea := confirmMaxArea.Dx()*confirmMaxArea.Dy() + 512
			for _, r := range lowRecs {
				area := r.Rect.Dx() * r.Rect.Dy()
				if area > limitArea {
					t.Fatalf("停顿低频期只应截紧凑缺口小图（<=%d px），实际 %v（%d px）", limitArea, r.Rect, area)
				}
			}
		}

		// 第二段继续拖到 (240, -150)（同一次按住 Tab，不再次点击）
		_, showsLeg2Before, movesLeg2Before, hidesLeg2Before, _, _ := ov.Snapshot()
		capLeg2Start := capr.Count()
		for _, off := range [][2]int{{160, -100}, {200, -125}, {240, -150}} {
			capr.SetView(views[off].view)
			time.Sleep(120 * time.Millisecond)
		}
		r344ExpectPanelAndOverlayWithin3px(t, sess, ov, views[[2]int{240, -150}].panel, cw, ch, origin, 3*time.Second, "second leg (240,-150)")

		vis, showsLeg2After, movesLeg2After, hidesLeg2After, _, _ := ov.Snapshot()
		if !vis || hidesLeg2After != hidesLeg2Before || movesLeg2After <= movesLeg2Before || showsLeg2After != showsLeg2Before {
			t.Fatalf("第二段续拖应仅 Move 不重画不闪烁：vis=%v hides %d->%d shows %d->%d moves %d->%d",
				vis, hidesLeg2Before, hidesLeg2After, showsLeg2Before, showsLeg2After, movesLeg2Before, movesLeg2After)
		}
		leg2Recs := capr.Records()[capLeg2Start:]
		if maxRate := r344MaxCapturesInWindow(leg2Recs, time.Second); maxRate > 10 {
			t.Fatalf("续拖高频期 1 秒内截图 %d 次，超过 10 次上限", maxRate)
		}
	}

	t.Run("pause_300ms_then_drag", func(t *testing.T) {
		t.Parallel()
		runPauseThenDrag(t, 300*time.Millisecond, false)
	})

	t.Run("pause_600ms_then_drag", func(t *testing.T) {
		t.Parallel()
		runPauseThenDrag(t, 600*time.Millisecond, false)
	})

	t.Run("pause_3s_then_drag", func(t *testing.T) {
		t.Parallel()
		runPauseThenDrag(t, 3*time.Second, true)
	})

	t.Run("hold_700ms_then_drag", func(t *testing.T) {
		t.Parallel()
		sess, clk, capr, ov, inp, cw, ch, basePanel, qpc0 := r344PrepareRecordedTabHold(t, fx, origin)
		_, showsBefore, _, hidesBefore, _, _ := ov.Snapshot()

		// 点击面板空白处，按住 700ms 不动后再开始拖动
		qpcDrag, _ := clk.QPC()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpcDrag, TabQPC: qpc0,
		})
		time.Sleep(700 * time.Millisecond)

		capMoveStart := capr.Count()
		for _, off := range [][2]int{{80, -50}, {180, -90}} {
			capr.SetView(views[off].view)
			time.Sleep(125 * time.Millisecond)
		}
		r344ExpectPanelAndOverlayWithin3px(t, sess, ov, views[[2]int{180, -90}].panel, cw, ch, origin, 3*time.Second, "hold 700ms then drag")

		vis, showsAfter, movesAfter, hidesAfter, _, _ := ov.Snapshot()
		if !vis || hidesAfter != hidesBefore || movesAfter == 0 || showsAfter != showsBefore {
			t.Fatalf("按住 700ms 后拖动应仅 Move 不重画不闪烁：vis=%v hides %d->%d shows %d->%d moves=%d",
				vis, hidesBefore, hidesAfter, showsBefore, showsAfter, movesAfter)
		}
		if maxRate := r344MaxCapturesInWindow(capr.Records()[capMoveStart:], time.Second); maxRate > 10 {
			t.Fatalf("拖动恢复高频期 1 秒内截图超过 10 次：%d", maxRate)
		}
	})

	t.Run("fast_fling_after_pause", func(t *testing.T) {
		t.Parallel()
		sess, clk, capr, ov, inp, cw, ch, basePanel, qpc0 := r344PrepareRecordedTabHold(t, fx, origin)

		qpcDrag, _ := clk.QPC()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpcDrag, TabQPC: qpc0,
		})
		// 先等进入低频期，再直接瞬间甩飞到 (+550, +140)
		time.Sleep(600 * time.Millisecond)
		capr.SetView(views[[2]int{550, 140}].view)

		r344ExpectPanelAndOverlayWithin3px(t, sess, ov, views[[2]int{550, 140}].panel, cw, ch, origin, 4*time.Second, "fast fling (550,140)")
	})
}

// TestR344P4ZeroCaptureAndImmediateStopGuards 验证 P4 零截图与立即停止边界：
// 1) 未点面板空白处、无计时、未开 Tab 时零截图；
// 2) 低频检查期间松开 Tab、窗口失焦时立即停止检查且后续 0 截图。
func TestR344P4ZeroCaptureAndImmediateStopGuards(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0]
	origin := image.Pt(60, 30)

	t.Run("zero_capture_when_no_panel_click_or_no_timer_or_tab_up", func(t *testing.T) {
		baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
		_, sess, clk, _, capr, ov, inp, _ := newR343TestSession(t, fx, baseView, clientW, clientH, origin)

		// 首次校准
		qpc0, _ := clk.QPC()
		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
		waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return sess.calibrated
		})
		inp.Send(spellInputEvent{Kind: "tab", Down: false})
		time.Sleep(30 * time.Millisecond)

		// 场景 A：无计时 + 点面板空白处 -> 0 截图
		capBefore := capr.Count()
		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpc0, TabQPC: qpc0,
		})
		time.Sleep(450 * time.Millisecond)
		if capr.Count() != capBefore {
			t.Fatalf("无计时即使点面板空白处也不应截图：%d -> %d", capBefore, capr.Count())
		}

		// 场景 B：有计时但没开 Tab 点空白处 -> 0 截图
		ix0, iy0 := spellTimerIconXY(basePanel, false, 0, 0)
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(ix0+12*basePanel.s)), Y: origin.Y + int(math.Round(iy0+12*basePanel.s)),
			ClickQPC: qpc0, TabQPC: qpc0,
		})
		waitSpellTimerCondition(t, 2*time.Second, "timer recorded", func() bool {
			vis, _, _, _, _, _ := ov.Snapshot()
			return vis
		})
		inp.Send(spellInputEvent{Kind: "tab", Down: false})
		waitSpellTimerCondition(t, 2*time.Second, "hidden on tab up", func() bool {
			vis, _, _, _, _, _ := ov.Snapshot()
			return !vis
		})
		time.Sleep(40 * time.Millisecond)
		capTabClosed := capr.Count()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpc0, TabQPC: qpc0,
		})
		time.Sleep(450 * time.Millisecond)
		if capr.Count() != capTabClosed {
			t.Fatalf("未开 Tab 时点面板空白处不应截图：%d -> %d", capTabClosed, capr.Count())
		}

		// 场景 C：有计时 + 按住 Tab 但没点面板空白处 -> 只有 1 次缺口确认，随后 0 截图
		capStatic := capr.Count()
		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
		waitSpellTimerCondition(t, 1*time.Second, "single confirm", func() bool {
			return capr.Count() >= capStatic+1
		})
		time.Sleep(500 * time.Millisecond)
		if capr.Count() != capStatic+1 {
			t.Fatalf("未点面板空白处时只应截 1 次缺口确认，实际=%d", capr.Count()-capStatic)
		}
	})

	t.Run("stop_immediately_on_window_blur_during_low_freq", func(t *testing.T) {
		sess, clk, capr, ov, inp, _, _, basePanel, qpc0 := r344PrepareRecordedTabHold(t, fx, origin)

		// 点面板空白处进入低频检查
		qpcDrag, _ := clk.QPC()
		inp.Send(spellInputEvent{
			Kind: "click", Button: "left",
			X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
			ClickQPC: qpcDrag, TabQPC: qpc0,
		})
		// 等探测进入低频检查阶段
		time.Sleep(600 * time.Millisecond)

		// 模拟窗口失焦（Foreground = false），不发送 tab up，验证跟踪协程自己立即停止并隐藏浮层
		r344SetWindowForeground(capr, false)
		waitSpellTimerCondition(t, 1500*time.Millisecond, "overlay hidden on blur", func() bool {
			vis, _, _, _, _, _ := ov.Snapshot()
			sess.mu.Lock()
			tracking := sess.trackStopCh != nil
			sess.mu.Unlock()
			return !vis && !tracking
		})

		capAfterBlur := capr.Count()
		time.Sleep(800 * time.Millisecond)
		if capr.Count() != capAfterBlur {
			t.Fatalf("窗口失焦后必须停止所有截图：%d -> %d", capAfterBlur, capr.Count())
		}
	})
}

// r344HookedCapturer 支持在指定截图回调中注入取消动作（如模拟松开 Tab）并记录所有截屏矩形。
type r344HookedCapturer struct {
	mu       sync.Mutex
	winInfo  spellTimerWindowInfo
	view     MayhemPixelView
	records  []r343TimedCaptureRecord
	onCap    func(idx int, rect image.Rectangle)
	capCount atomic.Int32
}

func (c *r344HookedCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.winInfo, c.winInfo.Found
}

func (c *r344HookedCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	idx := int(c.capCount.Add(1)) - 1
	c.mu.Lock()
	c.records = append(c.records, r343TimedCaptureRecord{Rect: rect, At: time.Now()})
	win := c.winInfo
	view := c.view
	cb := c.onCap
	c.mu.Unlock()

	if cb != nil {
		cb(idx, rect)
	}
	if view.Empty() {
		return MayhemPixelView{}, win.ClientRect, false
	}
	sub := r343CropPixelView(view, rect)
	if sub.Empty() {
		return MayhemPixelView{}, win.ClientRect, false
	}
	return sub, win.ClientRect, true
}

func (c *r344HookedCapturer) Close() {}

func (c *r344HookedCapturer) Records() []r343TimedCaptureRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]r343TimedCaptureRecord, len(c.records))
	copy(out, c.records)
	return out
}

// TestR344P5StagedLocateAreaAndCancelBetweenStages 验证 P5 端到端分级截图与早停：
// 1) 无面板时，每次尝试先截面积 <= 0.13.28 区域的局部图，再截全客户区（4 次尝试共 4 次局部 + 4 次全画面）；
// 2) 阶段 1 局部截图后立即松开 Tab，绝不再发起阶段 2 全画面截图；
// 3) 面板位于默认位置附近时，仅阶段 1 局部图即命中，全画面截图为 0 次。
func TestR344P5StagedLocateAreaAndCancelBetweenStages(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0]
	const clientW = 2880
	clientH := fx.ClientHeight
	s0 := float64(clientH) / spellTimerRefH
	// 0.13.28 基准区域面积：1560u x 600u
	area01328 := int(math.Ceil(1560*s0)) * int(math.Ceil(600*s0))
	fullArea := clientW * clientH

	// 构造无面板 2880x1800 纯背景
	bgPix := loadR343TiledBackground(t, clientW, clientH)
	emptyCanvas := image.NewRGBA(image.Rect(0, 0, clientW, clientH))
	copy(emptyCanvas.Pix, bgPix)
	noPanelView := NewMayhemPixelViewFromImage(emptyCanvas, image.Point{})

	icon := spellTimerTestIcons(t)
	newSession := func(t *testing.T, capr spellTimerCapturer, delays []time.Duration) (*spellTimerSession, *fakeSpellInputSource, func() []map[string]any) {
		t.Helper()
		clk := newFakeSpellTimerClock()
		live := &fakeSpellTimerLiveClient{
			stats:   spellTimerGameStats{GameTime: 100.0, GameMode: "CLASSIC", MapNumber: 11},
			players: buildR343FixturePlayers(fx),
			clock:   clk,
		}
		ov := &r343TrackingOverlay{}
		inp := newFakeSpellInputSource()
		var diagMu sync.Mutex
		var diags []map[string]any
		mgr := newSpellTimerManager(spellTimerRuntimeDeps{
			Supported:     func() bool { return true },
			Now:           clk.Now,
			QPC:           clk.QPC,
			LiveClient:    live,
			NewCapturer:   func() spellTimerCapturer { return capr },
			NewOverlay:    func() spellTimerOverlay { return ov },
			NewRasterizer: func() spellTimerTextRasterizer { return spellTimerFakeRasterizer{} },
			StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
				return inp, nil
			},
			QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
			LoadChampionFace: func(championKey string, _ int64) ([]float32, bool) {
				return spellTimerTestFace(t, championKey), true
			},
			LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
				return icon(spellKey), true
			},
			RecordDiagnostic: func(ev map[string]any) {
				diagMu.Lock()
				diags = append(diags, ev)
				diagMu.Unlock()
			},
			RunLowPriority:          func(fn func()) { fn() },
			PlayerListRetryInterval: 5 * time.Millisecond,
			WindowProbeInterval:     5 * time.Millisecond,
			RedrawInterval:          5 * time.Second,
			ClockSyncInterval:       30 * time.Second,
			InitialLocateDelays:     delays,
		})
		t.Cleanup(func() { mgr.Stop("test-cleanup") })
		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
			GameID: 34405, QueueID: 420, MapID: 11, GameMode: "CLASSIC",
			SelfIdentityCandidates: []string{"Self#CN1"},
		})
		waitSpellTimerCondition(t, 3*time.Second, "session ready", func() bool {
			mgr.mu.Lock()
			s := mgr.active
			mgr.mu.Unlock()
			if s == nil {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.tracker != nil && s.input != nil
		})
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		return s, inp, func() []map[string]any {
			diagMu.Lock()
			defer diagMu.Unlock()
			out := make([]map[string]any, len(diags))
			copy(out, diags)
			return out
		}
	}

	t.Run("no_panel_uses_local_then_full_and_limits_multiscale_to_once", func(t *testing.T) {
		capr := &r344HookedCapturer{
			winInfo: spellTimerWindowInfo{
				Found: true, Foreground: true, HWND: 34401,
				ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
			},
			view: noPanelView,
		}
		_, inp, readDiags := newSession(t, capr, []time.Duration{0, 5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond})

		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 100})
		// -race 下 2880x1800 四次定位加一次多档扫描可能超过 15s，给足确定性等待上限
		waitSpellTimerCondition(t, 45*time.Second, "locate failed diag emitted", func() bool {
			for _, d := range readDiags() {
				if d["event"] == "spell_timer_locate" && d["ok"] == false {
					return true
				}
			}
			return false
		})
		var failDiag map[string]any
		for _, d := range readDiags() {
			if d["event"] == "spell_timer_locate" && d["ok"] == false {
				failDiag = d
				break
			}
		}

		recs := capr.Records()
		if len(recs) != 8 {
			t.Fatalf("4 次失败尝试应每次先截局部再截全画面（共 8 次截图），实际 %d 次：%v", len(recs), recs)
		}
		for i := 0; i < 4; i++ {
			localArea := recs[2*i].Rect.Dx() * recs[2*i].Rect.Dy()
			fullRecArea := recs[2*i+1].Rect.Dx() * recs[2*i+1].Rect.Dy()
			if localArea > area01328 {
				t.Fatalf("第 %d 次尝试阶段 1 局部截图面积(%d) 超过 0.13.28 区域(%d)：%v", i+1, localArea, area01328, recs[2*i].Rect)
			}
			if fullRecArea < fullArea*9/10 {
				t.Fatalf("第 %d 次尝试阶段 2 应查全客户区，实际：%v", i+1, recs[2*i+1].Rect)
			}
		}
		if failDiag["local_scans"] != 4 || failDiag["full_primary_scans"] != 4 || failDiag["multi_scale_runs"] != 1 {
			t.Fatalf("分级扫描次数与多档缩放上限不符：got local=%v full_primary=%v multi_scale_runs=%v (want 4/4/1)",
				failDiag["local_scans"], failDiag["full_primary_scans"], failDiag["multi_scale_runs"])
		}
	})

	t.Run("tab_up_after_stage1_stops_before_stage2", func(t *testing.T) {
		var inpRef atomic.Pointer[fakeSpellInputSource]
		cap1Done := make(chan struct{})
		var cap1Once sync.Once
		capr := &r344HookedCapturer{
			winInfo: spellTimerWindowInfo{
				Found: true, Foreground: true, HWND: 34402,
				ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
			},
			view: noPanelView,
			onCap: func(idx int, rect image.Rectangle) {
				if idx == 0 {
					if inp := inpRef.Load(); inp != nil {
						inp.Send(spellInputEvent{Kind: "tab", Down: false})
						time.Sleep(20 * time.Millisecond)
					}
					cap1Once.Do(func() { close(cap1Done) })
				}
			},
		}
		sess, inp, _ := newSession(t, capr, []time.Duration{0, 10 * time.Millisecond})
		inpRef.Store(inp)

		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 200})
		select {
		case <-cap1Done:
		case <-time.After(3 * time.Second):
			t.Fatal("等待阶段 1 截图超时")
		}
		waitSpellTimerCondition(t, 5*time.Second, "locate stopped after tab up", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return !sess.locating && !sess.tabDown
		})
		recs := capr.Records()
		if len(recs) != 1 {
			t.Fatalf("阶段 1 截图后松开 Tab 应立即停止，不应触发阶段 2 全画面截图，实际截了 %d 次：%v", len(recs), recs)
		}
		if recs[0].Rect.Dx()*recs[0].Rect.Dy() > area01328 {
			t.Fatalf("阶段 1 截图面积超过 0.13.28 基准：%v", recs[0].Rect)
		}
	})

	t.Run("default_position_panel_hits_in_stage1_without_full_capture", func(t *testing.T) {
		defaultView, cw, ch, _ := buildR343TranslatedClientView(t, fx, 0, 0)
		capr := &r344HookedCapturer{
			winInfo: spellTimerWindowInfo{
				Found: true, Foreground: true, HWND: 34403,
				ClientRect: MayhemWindowRect{X: 0, Y: 0, W: cw, H: ch},
			},
			view: defaultView,
		}
		sess, inp, _ := newSession(t, capr, []time.Duration{0, 10 * time.Millisecond})

		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 300})
		waitSpellTimerCondition(t, 3*time.Second, "calibrated in stage 1", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return sess.calibrated
		})
		recs := capr.Records()
		if len(recs) != 1 {
			t.Fatalf("默认位置面板应在阶段 1 一次命中，实际截图 %d 次：%v", len(recs), recs)
		}
		if recs[0].Rect.Dx()*recs[0].Rect.Dy() > area01328 {
			t.Fatalf("阶段 1 截图面积(%d) 超过 0.13.28 区域(%d)：%v", recs[0].Rect.Dx()*recs[0].Rect.Dy(), area01328, recs[0].Rect)
		}
	})

	t.Run("last_known_shifted_panel_hits_in_stage1_on_relocate", func(t *testing.T) {
		shiftedView, cw, ch, shiftedPanel := buildR343TranslatedClientView(t, fx, 500, 160)
		capr := &r344HookedCapturer{
			winInfo: spellTimerWindowInfo{
				Found: true, Foreground: true, HWND: 34404,
				ClientRect: MayhemWindowRect{X: 0, Y: 0, W: cw, H: ch},
			},
			view: shiftedView,
		}
		sess, inp, _ := newSession(t, capr, []time.Duration{0, 10 * time.Millisecond})

		// 第一次：位于 (500, 160)，阶段 1 偏离后由阶段 2 全画面主缩放命中，并记住本局上次成功位置
		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 400})
		waitSpellTimerCondition(t, 15*time.Second, "initial shifted calibrated", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return sess.calibrated
		})
		inp.Send(spellInputEvent{Kind: "tab", Down: false})
		waitSpellTimerCondition(t, 2*time.Second, "tab up", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return !sess.tabDown
		})

		// 模拟需要重新校准（但窗口尺寸未变），再次按 Tab 时阶段 1 应直接围绕上次成功位置一次命中，不截全画面
		sess.mu.Lock()
		sess.calibrated = false
		sess.mu.Unlock()
		capBefore := len(capr.Records())

		inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 500})
		waitSpellTimerCondition(t, 3*time.Second, "re-calibrated in stage 1 at last known pos", func() bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return sess.calibrated
		})
		recs := capr.Records()[capBefore:]
		if len(recs) != 1 {
			t.Fatalf("已有本局上次成功位置时应在阶段 1 一次命中，实际截图 %d 次：%v", len(recs), recs)
		}
		if recs[0].Rect.Dx()*recs[0].Rect.Dy() > area01328 {
			t.Fatalf("阶段 1 局部截图面积超出 0.13.28 基准：%v", recs[0].Rect)
		}
		sess.mu.Lock()
		gotP := sess.layout.panel
		sess.mu.Unlock()
		if math.Abs(gotP.cx-shiftedPanel.cx) > 3 || math.Abs(gotP.line-shiftedPanel.line) > 3 {
			t.Fatalf("阶段 1 命中位置偏差超过 3px：got=(%.1f,%.1f) want=(%.1f,%.1f)", gotP.cx, gotP.line, shiftedPanel.cx, shiftedPanel.line)
		}
	})
}

// TestR344P5LocateOptionsDeterministicScaleCountsAndCancel 用确定性指标（扫描次数、缩放档数、取消早停）验证 P5 核心算法。
func TestR344P5LocateOptionsDeterministicScaleCountsAndCancel(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0]
	enemies := buildR343FixtureEnemies(t, fx)
	const clientW = 2880
	clientH := fx.ClientHeight

	bgPix := loadR343TiledBackground(t, clientW, clientH)
	emptyCanvas := image.NewRGBA(image.Rect(0, 0, clientW, clientH))
	copy(emptyCanvas.Pix, bgPix)
	noPanelView := NewMayhemPixelViewFromImage(emptyCanvas, image.Point{})

	// 1. 阶段 1（局部主缩放）：不扫全画面，不跑多档缩放
	localRect := spellTimerPanelLocalCaptureRect(clientW, clientH, nil)
	localView := r343CropPixelView(noPanelView, localRect)
	_, st1, ok1 := locateSpellTimerPanelWithOptions(localView, clientW, clientH, nil, enemies, spellTimerLocateOptions{
		AllowFullFrame:  false,
		AllowMultiScale: false,
	})
	if ok1 || st1.LocalScans != 1 || st1.FullPrimaryScan != 0 || st1.MultiScaleCount != 0 {
		t.Fatalf("阶段 1 统计不符：ok=%v stats=%+v", ok1, st1)
	}

	// 2. 阶段 2（全画面主缩放）：跳过局部重复扫描，只扫 1 次全画面主缩放，0 档多缩放
	_, st2, ok2 := locateSpellTimerPanelWithOptions(noPanelView, clientW, clientH, nil, enemies, spellTimerLocateOptions{
		SkipLocal:       true,
		AllowFullFrame:  true,
		AllowMultiScale: false,
	})
	if ok2 || st2.LocalScans != 0 || st2.FullPrimaryScan != 1 || st2.MultiScaleCount != 0 {
		t.Fatalf("阶段 2 统计不符：ok=%v stats=%+v", ok2, st2)
	}

	// 3. 阶段 3（全画面多档缩放）：主缩放 1 次 + 其余 12 档多缩放（不重复主缩放）
	_, st3, ok3 := locateSpellTimerPanelWithOptions(noPanelView, clientW, clientH, nil, enemies, spellTimerLocateOptions{
		SkipLocal:       true,
		AllowFullFrame:  true,
		AllowMultiScale: true,
	})
	if ok3 || st3.FullPrimaryScan != 1 || st3.MultiScaleCount != 12 {
		t.Fatalf("阶段 3 统计不符：ok=%v stats=%+v (want FullPrimaryScan=1, MultiScaleCount=12)", ok3, st3)
	}

	// 4. 多档缩放循环内取消：在阶段 3 刚跑几档后触发 ShouldCancel，必须立刻早停，不能跑完 12 档
	var checks atomic.Int32
	_, stCancel, okCancel := locateSpellTimerPanelWithOptions(noPanelView, clientW, clientH, nil, enemies, spellTimerLocateOptions{
		SkipLocal:       true,
		AllowFullFrame:  true,
		AllowMultiScale: true,
		ShouldCancel: func() bool {
			// 允许阶段 2 与阶段 3 前 2 档，随后立即模拟松开 Tab
			return checks.Add(1) > 8
		},
	})
	if okCancel || !stCancel.Canceled || stCancel.MultiScaleCount >= 12 {
		t.Fatalf("多档缩放循环内取消未早停：ok=%v stats=%+v (checks=%d)", okCancel, stCancel, checks.Load())
	}
}
