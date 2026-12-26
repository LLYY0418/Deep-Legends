package main

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r343CropPixelView 按行拷贝快速裁剪子视图，保留客户区坐标与像素格式，避免在 -race 下逐像素循环过慢。
func r343CropPixelView(src MayhemPixelView, rect image.Rectangle) MayhemPixelView {
	r := rect.Intersect(src.Bounds)
	if r.Empty() {
		return MayhemPixelView{}
	}
	w, h := r.Dx(), r.Dy()
	dstStride := w * 4
	pix := make([]byte, dstStride*h)
	srcXOff := (r.Min.X - src.Bounds.Min.X) * 4
	srcYStart := r.Min.Y - src.Bounds.Min.Y
	for y := 0; y < h; y++ {
		sOff := (srcYStart+y)*src.Stride + srcXOff
		copy(pix[y*dstStride:(y+1)*dstStride], src.Pix[sOff:sOff+dstStride])
	}
	return MayhemPixelView{
		Pix:    pix,
		Stride: dstStride,
		Format: src.Format,
		Bounds: r,
	}
}

var (
	r343CanvasBgMu  sync.Mutex
	r343CanvasBgPix []byte
	r343CanvasBgW   int
	r343CanvasBgH   int
)

// loadR343TiledBackground 返回缓存的 2880xclientH 平铺未开面板背景像素，使用互斥锁保证并发安全。
func loadR343TiledBackground(t *testing.T, clientW, clientH int) []byte {
	t.Helper()
	r343CanvasBgMu.Lock()
	defer r343CanvasBgMu.Unlock()
	if r343CanvasBgW == clientW && r343CanvasBgH == clientH && len(r343CanvasBgPix) == clientW*clientH*4 {
		return r343CanvasBgPix
	}
	bgView := loadSpellTimerView(t, "closed-01-before.jpg", image.Point{})
	bg := cloneSpellTimerRGBA(bgView)
	bw, bh := bg.Bounds().Dx(), bg.Bounds().Dy()
	tmp := image.NewRGBA(image.Rect(0, 0, clientW, clientH))
	for y := 0; y < clientH; y += bh {
		for x := 0; x < clientW; x += bw {
			dstRect := image.Rect(x, y, x+bw, y+bh).Intersect(tmp.Bounds())
			draw.Draw(tmp, dstRect, bg, bg.Bounds().Min, draw.Src)
		}
	}
	r343CanvasBgPix = tmp.Pix
	r343CanvasBgW = clientW
	r343CanvasBgH = clientH
	return r343CanvasBgPix
}

// buildR343TranslatedClientView 将真实 Tab 面板夹具平移 (dx, dy) 像素后贴到 2880x1800 客户区画布上，
// 背景使用真实未开面板截图平铺，验证不会因真实游戏背景误认。
func buildR343TranslatedClientView(t *testing.T, fx spellTimerFixture, dx, dy int) (MayhemPixelView, int, int, spellTimerPanel) {
	t.Helper()
	const clientW = 2880
	clientH := fx.ClientHeight
	bgPix := loadR343TiledBackground(t, clientW, clientH)

	canvas := image.NewRGBA(image.Rect(0, 0, clientW, clientH))
	copy(canvas.Pix, bgPix)

	panelView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	panelImg := &image.RGBA{
		Pix:    panelView.Pix,
		Stride: panelView.Stride,
		Rect:   image.Rect(0, 0, panelView.Bounds.Dx(), panelView.Bounds.Dy()),
	}
	targetOrigin := image.Pt(fx.Origin[0]+dx, fx.Origin[1]+dy)
	targetRect := image.Rect(targetOrigin.X, targetOrigin.Y, targetOrigin.X+panelImg.Bounds().Dx(), targetOrigin.Y+panelImg.Bounds().Dy())
	clipped := targetRect.Intersect(canvas.Bounds())
	srcMin := panelImg.Bounds().Min.Add(clipped.Min.Sub(targetRect.Min))
	draw.Draw(canvas, clipped, panelImg, srcMin, draw.Src)

	want := spellTimerPanel{
		cx:   fx.Expect.Cx + float64(dx),
		line: fx.Expect.Line + float64(dy),
		s:    fx.Expect.Scale,
	}
	return NewMayhemPixelViewFromImage(canvas, image.Point{}), clientW, clientH, want
}

func buildR343FixtureEnemies(t *testing.T, fx spellTimerFixture) []spellTimerEnemy {
	t.Helper()
	icon := spellTimerTestIcons(t)
	out := make([]spellTimerEnemy, 0, len(fx.Rows))
	for _, r := range fx.Rows {
		out = append(out, spellTimerEnemy{
			face:  spellTimerTestFace(t, r.Champion),
			icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
		})
	}
	return out
}

func buildR343FixturePlayers(fx spellTimerFixture) []spellTimerLivePlayer {
	players := make([]spellTimerLivePlayer, 0, len(fx.Rows)+1)
	players = append(players, spellTimerLivePlayer{
		RiotID: "Self#CN1", Team: "ORDER", ChampionKey: "Ahri",
	})
	for _, r := range fx.Rows {
		s0, _ := canonicalSpellTimerKey(r.Spells[0])
		s1, _ := canonicalSpellTimerKey(r.Spells[1])
		players = append(players, spellTimerLivePlayer{
			RiotID:          "Enemy_" + r.Champion + "#CN1",
			Team:            "CHAOS",
			ChampionKey:     r.Champion,
			Level:           9,
			RawSpells:       [2]string{r.Spells[0], r.Spells[1]},
			Spells:          [2]string{s0, s1},
			PrimaryRuneTree: 8200,
			SecondaryTree:   8100,
		})
	}
	return players
}

// r343TrackingOverlay 记录 Show / Move / Hide 及最终屏幕坐标，用于验证拖动中只移动不重画、不消失不闪烁。
type r343TrackingOverlay struct {
	mu          sync.Mutex
	visible     bool
	shows       int
	moves       int
	hides       int
	closed      bool
	lastOrigin  image.Point
	lastFrame   *spellTimerOverlayFrame
	screenPos   image.Point
	moveHistory []image.Point
	showHistory []image.Point
}

func (o *r343TrackingOverlay) Show(origin image.Point, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	o.visible = true
	o.shows++
	o.lastOrigin = origin
	o.lastFrame = frame
	if frame != nil {
		pos := origin.Add(frame.Rect.Min)
		o.screenPos = pos
		o.showHistory = append(o.showHistory, pos)
	}
	o.mu.Unlock()
}

func (o *r343TrackingOverlay) Move(screenPos image.Point) {
	o.mu.Lock()
	o.moves++
	o.screenPos = screenPos
	o.moveHistory = append(o.moveHistory, screenPos)
	o.mu.Unlock()
}

func (o *r343TrackingOverlay) Hide() {
	o.mu.Lock()
	o.visible = false
	o.hides++
	o.mu.Unlock()
}

func (o *r343TrackingOverlay) Close() {
	o.mu.Lock()
	o.visible = false
	o.closed = true
	o.mu.Unlock()
}

func (o *r343TrackingOverlay) Snapshot() (visible bool, shows, moves, hides int, pos image.Point, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.visible, o.shows, o.moves, o.hides, o.screenPos, o.lastFrame
}

// r343TimedCaptureRecord 记录每次区域截图的矩形与时间点。
type r343TimedCaptureRecord struct {
	Rect image.Rectangle
	At   time.Time
}

// r343CroppingCapturer 按请求矩形真实裁剪画面，并记录每次截图矩形与时间戳。
type r343CroppingCapturer struct {
	mu      sync.Mutex
	winInfo spellTimerWindowInfo
	view    MayhemPixelView
	records []r343TimedCaptureRecord
	nowFn   func() time.Time
}

func (c *r343CroppingCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.winInfo, c.winInfo.Found
}

func (c *r343CroppingCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := time.Now()
	if c.nowFn != nil {
		at = c.nowFn()
	}
	c.records = append(c.records, r343TimedCaptureRecord{Rect: rect, At: at})
	if c.view.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	sub := r343CropPixelView(c.view, rect)
	if sub.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	return sub, c.winInfo.ClientRect, true
}

func (c *r343CroppingCapturer) Close() {}

func (c *r343CroppingCapturer) SetView(v MayhemPixelView) {
	c.mu.Lock()
	c.view = v
	c.mu.Unlock()
}

func (c *r343CroppingCapturer) Records() []r343TimedCaptureRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]r343TimedCaptureRecord, len(c.records))
	copy(out, c.records)
	return out
}

func (c *r343CroppingCapturer) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.records)
}

func newR343TestSession(
	t *testing.T,
	fx spellTimerFixture,
	initialView MayhemPixelView,
	clientW, clientH int,
	origin image.Point,
) (*spellTimerManager, *spellTimerSession, *fakeSpellTimerClock, *fakeSpellTimerLiveClient, *r343CroppingCapturer, *r343TrackingOverlay, *fakeSpellInputSource, func() []map[string]any) {
	t.Helper()
	icon := spellTimerTestIcons(t)
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameTime: 100.0, GameMode: "CLASSIC", MapNumber: 11},
		players: buildR343FixturePlayers(fx),
		clock:   clk,
	}
	capr := &r343CroppingCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			Foreground: true,
			HWND:       34301,
			ClientRect: MayhemWindowRect{X: origin.X, Y: origin.Y, W: clientW, H: clientH},
		},
		view:  initialView,
		nowFn: time.Now,
	}
	ov := &r343TrackingOverlay{}
	inp := newFakeSpellInputSource()

	var diagMu sync.Mutex
	var diags []map[string]any
	readDiags := func() []map[string]any {
		diagMu.Lock()
		defer diagMu.Unlock()
		out := make([]map[string]any, len(diags))
		copy(out, diags)
		return out
	}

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
			v := loadSpellTimerView(t, "champion-"+championKey+".png", image.Point{})
			b := v.Bounds
			dx, dy := int(math.Round(float64(b.Dx())*0.05)), int(math.Round(float64(b.Dy())*0.05))
			crop := image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy)
			return newSpellTimerFace(resizeSpellTimer(v, crop, spellTimerFaceN, spellTimerLuma)), true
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
		// 隔离定期倒计时重绘，避免 3s 停顿续拖测试在 -race 下恰好撞上 5s 定期刷新
		RedrawInterval:      30 * time.Second,
		ClockSyncInterval:   30 * time.Second,
		InitialLocateDelays: []time.Duration{0, 10 * time.Millisecond},
		NotchConfirmDelays:  []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond},
	})
	t.Cleanup(func() { mgr.Stop("test-cleanup") })

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 34301, QueueID: 420, MapID: 11, GameMode: "CLASSIC", Elevated: false,
		SelfIdentityCandidates: []string{"Self#CN1"},
	})
	waitSpellTimerCondition(t, 3*time.Second, "r343 session ready", func() bool {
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
	sess := mgr.active
	mgr.mu.Unlock()
	return mgr, sess, clk, live, capr, ov, inp, readDiags
}

// TestR343P1TranslatedFixturesLocateAndClosedNoFalsePositive 验证 P1 平移定位：
// 使用真实截图夹具平移左右 ±20/60/300/600px、上 30/60/100/200px、下 60/150/250px、斜向 (200,-120)，
// 通过真实截取范围 spellTimerPanelCaptureRect 后全部能找到且行归属正确；没开面板截图不得误认。
func TestR343P1TranslatedFixturesLocateAndClosedNoFalsePositive(t *testing.T) {
	fixtures := loadSpellTimerFixtures(t)
	fx := fixtures[0] // open-08-before.jpg
	enemies := buildR343FixtureEnemies(t, fx)

	shifts := []struct {
		name   string
		dx, dy int
	}{
		{"left_20", -20, 0},
		{"right_20", 20, 0},
		{"left_60", -60, 0},
		{"right_60", 60, 0},
		{"left_300", -300, 0},
		{"right_300", 300, 0},
		{"left_600", -600, 0},
		{"right_600", 600, 0},
		{"up_30", 0, -30},
		{"up_60", 0, -60},
		{"up_100", 0, -100},
		{"up_200", 0, -200},
		{"down_60", 0, 60},
		{"down_150", 0, 150},
		{"down_250", 0, 250},
		{"diag_200_neg120", 200, -120},
	}

	for _, sh := range shifts {
		t.Run(sh.name, func(t *testing.T) {
			fullView, clientW, clientH, want := buildR343TranslatedClientView(t, fx, sh.dx, sh.dy)
			capRect := spellTimerPanelCaptureRect(clientW, clientH)
			cropped := r343CropPixelView(fullView, capRect)
			got, ok := locateSpellTimerPanel(cropped, clientW, clientH, nil, enemies)
			if !ok {
				t.Fatalf("平移 (%d,%d) 后定位失败（capRect=%v, want=%+v）", sh.dx, sh.dy, capRect, want)
			}
			if got.left {
				t.Fatalf("平移 (%d,%d) 后误判为左侧", sh.dx, sh.dy)
			}
			if math.Abs(got.panel.cx-want.cx) > 3.0 || math.Abs(got.panel.line-want.line) > 3.0 {
				t.Fatalf("平移 (%d,%d) 位置误差超 3px：got=(%.2f,%.2f) want=(%.2f,%.2f)", sh.dx, sh.dy, got.panel.cx, got.panel.line, want.cx, want.line)
			}
			if got.rows != [5]int{0, 1, 2, 3, 4} {
				t.Fatalf("平移 (%d,%d) 行归属错误：got=%v want=[0 1 2 3 4]", sh.dx, sh.dy, got.rows)
			}
		})
	}

	// 验证所有没开面板的真实截图（含铺满客户区）绝不误认
	closedChecked := 0
	for _, cfx := range fixtures {
		if cfx.Kind != "closed" {
			continue
		}
		closedChecked++
		v := loadSpellTimerView(t, cfx.File, image.Pt(cfx.Origin[0], cfx.Origin[1]))
		if got, ok := locateSpellTimerPanel(v, 2880, cfx.ClientHeight, nil, enemies); ok {
			t.Fatalf("未开面板截图 %s 被误认：%+v", cfx.File, got)
		}
	}
	if closedChecked == 0 {
		t.Fatal("未找到 closed 夹具")
	}
}

// TestR343P1RelocateInSameTabHoldLocalThenFullAndRemembered 验证 P1：
// 1) 同一次按住 Tab 内位置变化立即可重新找到，先在旧位置附近扩大局部查找，再查整个客户区；
// 2) 面板新位置记到本局结束，下次按 Tab 直接出现在新位置，点击判定使用同一新位置；
// 3) 诊断记录丢失、重新找到、位移与耗时。
func TestR343P1RelocateInSameTabHoldLocalThenFullAndRemembered(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0] // open-08-before.jpg
	baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
	origin := image.Pt(100, 50)
	_, sess, clk, live, capr, ov, inp, readDiags := newR343TestSession(t, fx, baseView, clientW, clientH, origin)

	// 1. 首次开 Tab 校准，并点击第 0 行第 0 个技能建立记录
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
	waitSpellTimerCondition(t, 2*time.Second, "first timer shown", func() bool {
		vis, _, _, _, _, frame := ov.Snapshot()
		return vis && frame != nil && len(frame.Cards) == 1
	})
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "hidden on tab up", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})

	// 2. 面板小幅移动 (+80, -80)：在同一次按住 Tab 内先扩大局部即找回，不退到全客户区
	localView, _, _, localPanel := buildR343TranslatedClientView(t, fx, 80, -80)
	capr.SetView(localView)
	capBeforeLocal := capr.Count()
	clk.Advance(5 * time.Second)
	qpc1, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc1})

	wantCards := computeSpellTimerCardRects(localPanel, false, clientW, clientH, []spellTimerRowCard{{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling}}}})
	wantPos := origin.Add(wantCards[0].Rect.Min)
	waitSpellTimerCondition(t, 4*time.Second, "relocated locally in same tab hold", func() bool {
		sess.mu.Lock()
		cal := sess.calibrated
		p := sess.layout.panel
		sess.mu.Unlock()
		vis, _, _, _, pos, _ := ov.Snapshot()
		return cal && vis && math.Abs(p.cx-localPanel.cx) <= 3.0 && math.Abs(p.line-localPanel.line) <= 3.0 &&
			math.Abs(float64(pos.X-wantPos.X)) <= 3 && math.Abs(float64(pos.Y-wantPos.Y)) <= 3
	})

	// 核对本次查找截了扩大局部小图，且没有截整张全客户区图
	fullArea := clientW * clientH
	localRecs := capr.Records()[capBeforeLocal:]
	sawExpandedLocal := false
	for _, r := range localRecs {
		area := r.Rect.Dx() * r.Rect.Dy()
		if area >= fullArea*9/10 {
			t.Fatalf("小幅位移 (+80,-80) 应在扩大局部找到，不应退到全客户区截图：%v", r.Rect)
		}
		if r.Rect.Dx() > 150 && r.Rect.Dy() > 80 {
			sawExpandedLocal = true
		}
	}
	if !sawExpandedLocal {
		t.Fatalf("未观察到旧位置附近的扩大局部查找截图：%v", localRecs)
	}

	// 校验浮层最终位置与新面板精确目标误差 <= 3px
	vis, _, _, _, gotPos, _ := ov.Snapshot()
	if !vis {
		t.Fatal("局部找回后浮层应保持可见")
	}
	if math.Abs(float64(gotPos.X-wantPos.X)) > 3 || math.Abs(float64(gotPos.Y-wantPos.Y)) > 3 {
		t.Fatalf("局部找回后浮层位置误差超 3px：got=%v want=%v", gotPos, wantPos)
	}

	// 松开再按，换成大幅位移 (+600, +160)：扩大局部找不到，应退到全客户区在同一次按住 Tab 内找回
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "tab up before full relocate", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})

	farView, _, _, farPanel := buildR343TranslatedClientView(t, fx, 600, 160)
	capr.SetView(farView)
	capBeforeFar := capr.Count()
	clk.Advance(5 * time.Second)
	qpc2, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc2})

	waitSpellTimerCondition(t, 4*time.Second, "relocated via full client in same tab hold", func() bool {
		sess.mu.Lock()
		cal := sess.calibrated
		p := sess.layout.panel
		sess.mu.Unlock()
		vis, _, _, _, _, _ := ov.Snapshot()
		return cal && vis && math.Abs(p.cx-farPanel.cx) <= 3.0 && math.Abs(p.line-farPanel.line) <= 3.0
	})

	// 验证截图顺序：先局部扩大，再全客户区
	farRecs := capr.Records()[capBeforeFar:]
	localIdx, fullIdx := -1, -1
	for i, r := range farRecs {
		area := r.Rect.Dx() * r.Rect.Dy()
		if area >= fullArea*9/10 {
			if fullIdx < 0 {
				fullIdx = i
			}
		} else if r.Rect.Dx() > 150 && r.Rect.Dy() > 80 {
			if localIdx < 0 {
				localIdx = i
			}
		}
	}
	if localIdx < 0 || fullIdx < 0 || localIdx > fullIdx {
		t.Fatalf("应先扩大局部再查全客户区：localIdx=%d fullIdx=%d rects=%v", localIdx, fullIdx, farRecs)
	}

	// 3. 松开后再次按 Tab：直接出现在新位置，且点击判定使用同一个新位置
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "tab up after far relocate", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})

	clk.Advance(5 * time.Second)
	live.mu.Lock()
	live.stats.GameTime = 115.0
	live.mu.Unlock()
	qpc3, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc3})

	wantFarCards := computeSpellTimerCardRects(farPanel, false, clientW, clientH, []spellTimerRowCard{{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling}}}})
	wantFarPos := origin.Add(wantFarCards[0].Rect.Min)
	waitSpellTimerCondition(t, 2*time.Second, "next tab opens directly at remembered new position", func() bool {
		vis, _, _, _, pos, _ := ov.Snapshot()
		return vis && math.Abs(float64(pos.X-wantFarPos.X)) <= 3 && math.Abs(float64(pos.Y-wantFarPos.Y)) <= 3
	})

	// 点击新位置的第 1 行第 0 个技能（Vayne Barrier），应命中并变成 2 张卡
	ix1, iy1 := spellTimerIconXY(farPanel, false, 1, 0)
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: origin.X + int(math.Round(ix1+12*farPanel.s)), Y: origin.Y + int(math.Round(iy1+12*farPanel.s)),
		ClickQPC: qpc3, TabQPC: qpc3,
	})
	waitSpellTimerCondition(t, 2*time.Second, "click at new panel position recorded", func() bool {
		_, _, _, _, _, frame := ov.Snapshot()
		return frame != nil && len(frame.Cards) == 2
	})

	// 4. 校验诊断记录包含丢失、重新找到、位移、耗时
	diags := readDiags()
	var sawLost, sawLocalReloc, sawFullReloc bool
	for _, d := range diags {
		if d["event"] != "spell_timer_panel_track" {
			continue
		}
		switch d["action"] {
		case "lost":
			sawLost = true
		case "relocated":
			_, hasDX := d["dx"]
			_, hasDY := d["dy"]
			_, hasDur := d["duration_ms"]
			if !hasDX || !hasDY || !hasDur {
				t.Fatalf("relocated 诊断缺少位移或耗时字段：%+v", d)
			}
			if d["scope"] == "local" {
				sawLocalReloc = true
			}
			if d["scope"] == "full" {
				sawFullReloc = true
			}
		}
	}
	if !sawLost || !sawLocalReloc || !sawFullReloc {
		t.Fatalf("诊断记录不完整：lost=%v local=%v full=%v diags=%+v", sawLost, sawLocalReloc, sawFullReloc, diags)
	}
}

// TestR343P1DragFollowMovesWithoutRedrawAndSettlesWithin3px 验证 P1 拖动跟随及 R344 P4 低频续跟上限：
// 1) 按住 Tab 拖动面板时，浮层持续移动、不消失、不闪；
// 2) 拖动过程中只移动窗口（Move），不重画内容（Show/redrawCount 不增）；
// 3) 停下后用缺口小图校正，误差 <= 3px，稳定后切入低频缺口小图检查（<= 3次/秒，绝不扫全屏），松开 Tab 立即停止；
// 4) 跟踪期间每秒截图 <= 10 次且只截小图。
func TestR343P1DragFollowMovesWithoutRedrawAndSettlesWithin3px(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0] // open-08-before.jpg
	baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
	origin := image.Pt(80, 40)
	_, sess, clk, _, capr, ov, inp, readDiags := newR343TestSession(t, fx, baseView, clientW, clientH, origin)

	// 1. 首次定位并记录第 0 行第 0 个技能
	qpc0, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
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

	_, showsBefore, _, hidesBefore, _, _ := ov.Snapshot()
	sess.mu.Lock()
	redrawsBefore := sess.redrawCount
	sess.mu.Unlock()
	capStartIdx := capr.Count()

	// 预先准备好拖动轨迹上的多帧视图（避免在测试循环里耗时合成）
	stepOffsets := [][2]int{
		{35, -20},
		{75, -45},
		{115, -70},
		{155, -95},
		{190, -110},
	}
	stepViews := make([]MayhemPixelView, len(stepOffsets))
	var finalPanel spellTimerPanel
	for i, off := range stepOffsets {
		v, _, _, p := buildR343TranslatedClientView(t, fx, off[0], off[1])
		stepViews[i] = v
		finalPanel = p
	}

	// 2. 模拟在 Tab 面板顶部空白栏按下左键开始拖动
	dragStartAt := time.Now()
	dragX := origin.X + int(math.Round(basePanel.cx))
	dragY := origin.Y + int(math.Round(basePanel.line-18*basePanel.s))
	qpcDrag, _ := clk.QPC()
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: dragX, Y: dragY,
		ClickQPC: qpcDrag, TabQPC: qpc0,
	})

	// 每 120ms 推进一帧，模拟约 600ms 的持续拖动，然后停在 finalPanel
	for _, sv := range stepViews {
		capr.SetView(sv)
		time.Sleep(125 * time.Millisecond)
	}

	// 等停下后精校正并输出 settled 诊断（表明跟踪已收敛退出）
	wantFinalCards := computeSpellTimerCardRects(finalPanel, false, clientW, clientH, []spellTimerRowCard{{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling}}}})
	wantFinalPos := origin.Add(wantFinalCards[0].Rect.Min)
	waitSpellTimerCondition(t, 4*time.Second, "overlay followed, settled within 3px and emitted settled diag", func() bool {
		vis, _, moves, _, pos, _ := ov.Snapshot()
		sess.mu.Lock()
		p := sess.layout.panel
		sess.mu.Unlock()
		if !vis || moves == 0 ||
			math.Abs(float64(pos.X-wantFinalPos.X)) > 3 ||
			math.Abs(float64(pos.Y-wantFinalPos.Y)) > 3 ||
			math.Abs(p.cx-finalPanel.cx) > 3 ||
			math.Abs(p.line-finalPanel.line) > 3 {
			return false
		}
		for _, d := range readDiags() {
			if d["event"] == "spell_timer_panel_track" && d["action"] == "settled" {
				return true
			}
		}
		return false
	})

	// 校验：不消失、不闪、拖动期间只移动不重画
	vis, showsAfter, movesAfter, hidesAfter, gotPos, _ := ov.Snapshot()
	sess.mu.Lock()
	redrawsAfter := sess.redrawCount
	sess.mu.Unlock()
	if !vis || hidesAfter != hidesBefore {
		t.Fatalf("拖动期间浮层不应消失或闪烁：vis=%v hides %d->%d", vis, hidesBefore, hidesAfter)
	}
	if movesAfter == 0 {
		t.Fatalf("拖动期间应通过 Move 移动窗口，实际 moves=0")
	}
	if showsAfter != showsBefore || redrawsAfter != redrawsBefore {
		t.Fatalf("拖动期间不应重画内容：shows %d->%d, redraws %d->%d", showsBefore, showsAfter, redrawsBefore, redrawsAfter)
	}
	if math.Abs(float64(gotPos.X-wantFinalPos.X)) > 3 || math.Abs(float64(gotPos.Y-wantFinalPos.Y)) > 3 {
		t.Fatalf("停下后浮层位置误差超 3px：got=%v want=%v", gotPos, wantFinalPos)
	}

	// 校验：跟踪期间全部只截小图，且频率 <= 10 次/秒
	dragDur := time.Since(dragStartAt)
	trackRecs := capr.Records()[capStartIdx:]
	if len(trackRecs) == 0 {
		t.Fatal("拖动跟踪未产生小图截图")
	}
	fullArea := clientW * clientH
	for _, r := range trackRecs {
		area := r.Rect.Dx() * r.Rect.Dy()
		if area > fullArea/4 {
			t.Fatalf("拖动跟踪期间只应截小图，实际截了大图：%v (area=%d, full=%d)", r.Rect, area, fullArea)
		}
	}
	// 检查任意 1 秒滑窗内截图数 <= 10
	for i := range trackRecs {
		inWindow := 0
		for j := i; j < len(trackRecs); j++ {
			if trackRecs[j].At.Sub(trackRecs[i].At) < time.Second {
				inWindow++
			}
		}
		if inWindow > 10 {
			t.Fatalf("跟踪期间 1 秒内截图达到 %d 次，超过 10 次上限（总耗时 %s）", inWindow, dragDur)
		}
	}

	// R344 P4：停下稳定后切入低频缺口小图检查，继续保持按住 Tab 1.1s 内严格 <= 3次/秒且只截紧凑缺口小图。
	capAfterSettle := capr.Count()
	time.Sleep(1100 * time.Millisecond)
	lowFreqRecs := capr.Records()[capAfterSettle:]
	if len(lowFreqRecs) == 0 {
		t.Fatalf("面板停下稳定后应切入低频缺口小图检查，实际 0 次")
	}
	confirmRect := spellTimerNotchConfirmRect(finalPanel, clientW, clientH)
	confirmLimit := confirmRect.Dx()*confirmRect.Dy() + 512
	for i, r := range lowFreqRecs {
		area := r.Rect.Dx() * r.Rect.Dy()
		if area > confirmLimit {
			t.Fatalf("稳定低频期只应截紧凑缺口小图（<=%d px），实际截了 %v（%d px）", confirmLimit, r.Rect, area)
		}
		inWindow := 0
		for j := i; j < len(lowFreqRecs); j++ {
			if lowFreqRecs[j].At.Sub(lowFreqRecs[i].At) < time.Second {
				inWindow++
			}
		}
		if inWindow > 3 {
			t.Fatalf("稳定低频期 1 秒内截图达到 %d 次，超过 3 次上限", inWindow)
		}
	}

	// 校验诊断中记录了拖动位移与耗时
	diags := readDiags()
	sawSettled := false
	for _, d := range diags {
		if d["event"] == "spell_timer_panel_track" && d["action"] == "settled" {
			if _, ok := d["dx"]; !ok {
				t.Fatalf("settled 诊断缺少 dx：%+v", d)
			}
			if _, ok := d["dy"]; !ok {
				t.Fatalf("settled 诊断缺少 dy：%+v", d)
			}
			if _, ok := d["duration_ms"]; !ok {
				t.Fatalf("settled 诊断缺少 duration_ms：%+v", d)
			}
			sawSettled = true
		}
	}
	if !sawSettled {
		t.Fatalf("缺少拖动完成诊断（settled）：%+v", diags)
	}
}

// TestR343P1NoExtraCaptureWhenStaticOrEmptyOrTabUp 验证：
// 面板没动、没有记录、松开 Tab 三种情况下均不增加截图。
func TestR343P1NoExtraCaptureWhenStaticOrEmptyOrTabUp(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0]
	baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
	origin := image.Pt(60, 30)
	_, sess, clk, _, capr, ov, inp, _ := newR343TestSession(t, fx, baseView, clientW, clientH, origin)

	// 1. 首次校准
	qpc0, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.calibrated
	})
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	time.Sleep(20 * time.Millisecond)

	// 2. 没有记录时按住 Tab 保持 300ms：0 额外截图
	capNoRec := capr.Count()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	time.Sleep(300 * time.Millisecond)
	if capr.Count() != capNoRec {
		t.Fatalf("无记录按住 Tab 不应截图：%d -> %d", capNoRec, capr.Count())
	}

	// 3. 记录一条技能后，松开再按 Tab（面板没动）：只截 1 次缺口确认，随后 300ms 内 0 额外截图
	ix0, iy0 := spellTimerIconXY(basePanel, false, 0, 0)
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: origin.X + int(math.Round(ix0+12*basePanel.s)), Y: origin.Y + int(math.Round(iy0+12*basePanel.s)),
		ClickQPC: qpc0, TabQPC: qpc0,
	})
	waitSpellTimerCondition(t, 2*time.Second, "recorded", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return vis
	})
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "hidden", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})

	capStaticBefore := capr.Count()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	waitSpellTimerCondition(t, 1*time.Second, "single notch confirm done", func() bool {
		return capr.Count() >= capStaticBefore+1
	})
	time.Sleep(300 * time.Millisecond)
	if capr.Count() != capStaticBefore+1 {
		t.Fatalf("面板没动时只应截 1 次缺口确认，实际截了 %d 次", capr.Count()-capStaticBefore)
	}

	// 4. 触发拖动跟踪后立刻松开 Tab：必须立即停止截图
	dragX := origin.X + int(math.Round(basePanel.cx))
	dragY := origin.Y + int(math.Round(basePanel.line-18*basePanel.s))
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: dragX, Y: dragY,
		ClickQPC: qpc0, TabQPC: qpc0,
	})
	time.Sleep(20 * time.Millisecond)
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 1*time.Second, "hidden on tab up", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})
	time.Sleep(50 * time.Millisecond)
	capAfterTabUp := capr.Count()
	time.Sleep(350 * time.Millisecond)
	if capr.Count() != capAfterTabUp {
		t.Fatalf("松开 Tab 后不应继续截图：%d -> %d", capAfterTabUp, capr.Count())
	}
}

// TestR343P2ReadyDisappearsRemovesRowHidesOverlayAndRerecords 验证 P2：
// 1) 删除「已就绪」文案和对应绘制；
// 2) 到最晚就绪时间该技能从浮层移除；该行无技能移除整张卡；全部无技能隐藏浮层并停止截图；
// 3) 「可能就绪」保留到最晚时间；
// 4) 消失后再点同一技能，按新记录正常计时。
func TestR343P2ReadyDisappearsRemovesRowHidesOverlayAndRerecords(t *testing.T) {
	// --- 1. 渲染层断言：删除「已就绪」文案和绘制 ---
	readySpell := spellTimerSpellView{Key: "SummonerFlash", Earliest: 300, Latest: 300, State: spellTimerUp, Progress: 1, Remaining: 0}
	pText, _, sText, _ := spellTimerCardTexts(readySpell)
	if strings.Contains(pText, "已就绪") || strings.Contains(sText, "已就绪") {
		t.Fatalf("不应再出现「已就绪」文案：primary=%q secondary=%q", pText, sText)
	}

	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	icons := map[string]*MayhemPixelView{
		"SummonerFlash": makeSolidSpellIcon(color.RGBA{R: 220, G: 200, B: 60, A: 255}, 32),
		"SummonerDot":   makeSolidSpellIcon(color.RGBA{R: 230, G: 90, B: 40, A: 255}, 32),
	}
	// 仅包含已就绪技能的卡片应直接返回 nil
	if frame := renderSpellTimerOverlay(panel, false, 2560, 1440, []spellTimerRowCard{{Row: 0, Spells: []spellTimerSpellView{readySpell}}}, icons, spellTimerFakeRasterizer{}); frame != nil {
		t.Fatalf("全部技能已就绪时应返回 nil 帧，实际 Cards=%d", len(frame.Cards))
	}
	// 同一行 1 个冷却中 + 1 个已就绪 -> 只画 1 技能（高度 46，且无绿色 #5fd99a）
	mixedFrame := renderSpellTimerOverlay(panel, false, 2560, 1440, []spellTimerRowCard{{
		Row: 0,
		Spells: []spellTimerSpellView{
			{Key: "SummonerFlash", Earliest: 520, Latest: 520, State: spellTimerCooling, Progress: 0.3, Remaining: 180},
			readySpell,
		},
	}}, icons, spellTimerFakeRasterizer{})
	if mixedFrame == nil || len(mixedFrame.Cards) != 1 || mixedFrame.Cards[0].Rect.Dy() != 46 {
		t.Fatalf("已就绪技能应从卡片移除并退回单技能高度 46，实际=%+v", mixedFrame)
	}
	greenPx := countMatchingPixels(mixedFrame, mixedFrame.Cards[0].Rect, func(r, g, b, a uint8) bool {
		return a == 255 && r == 0x5f && g == 0xd9 && b == 0x9a
	})
	if greenPx != 0 {
		t.Fatalf("不应再绘制「已就绪」绿色像素，实际=%d", greenPx)
	}

	// --- 2. Tracker + Runtime 端到端验证 ---
	clk := newFakeSpellTimerClock()
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Lux", Level: 9,
			Cosmic:    spellTimerCosmicUnknown,
			RuneTrees: [2]int{8200, 8300}, // 启迪副系，闪现 Earliest=354.24, Latest=400；点燃无星界测试见敌人 1
			Spells:    [2]string{"SummonerFlash", "SummonerDot"},
		},
		{
			ID: 1, Champion: "Vayne", Level: 9,
			Cosmic:    spellTimerCosmicNo,
			RuneTrees: [2]int{8000, 8100},
			Spells:    [2]string{"SummonerBarrier", "SummonerFlash"},
		},
	})

	// t=100 记录：
	// - 敌人 0 闪现（未知星界）：Earliest=354.24, Latest=400
	// - 敌人 0 点燃（未知星界）：Earliest=252.54, Latest=280
	// - 敌人 1 屏障（无星界）：Earliest=280, Latest=280 -> 改为 t=140 放屏障（Latest=320）
	if out := tr.Record(0, "SummonerFlash", 100, 100.5, 1000); out != spellTimerOutcomeRecorded {
		t.Fatalf("record enemy0 flash = %q", out)
	}
	if out := tr.Record(0, "SummonerDot", 100, 100.6, 1000); out != spellTimerOutcomeRecorded {
		t.Fatalf("record enemy0 dot = %q", out)
	}
	if out := tr.Record(1, "SummonerBarrier", 140, 140.5, 2000); out != spellTimerOutcomeRecorded {
		t.Fatalf("record enemy1 barrier = %q", out)
	}

	var curGameTime atomic.Int64
	curGameTime.Store(260) // 260s
	ov := &r343TrackingOverlay{}
	capr := &r343CroppingCapturer{
		winInfo: spellTimerWindowInfo{Found: true, Foreground: true, HWND: 34399, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: 2560, H: 1440}},
	}
	sess := &spellTimerSession{
		ctx: context.Background(),
		deps: spellTimerRuntimeDeps{
			Now: clk.Now,
			QPC: func() (int64, int64) { return curGameTime.Load() * 1_000_000, 1_000_000 },
		},
		capturer:       capr,
		overlay:        ov,
		rasterizer:     spellTimerFakeRasterizer{},
		tracker:        tr,
		enemies:        make([]spellTimerLivePlayer, 2),
		calibrated:     true,
		tabDown:        true,
		hasBaseTime:    true,
		baseGameTime:   0,
		baseQPC:        0,
		qpcFreq:        1_000_000,
		lastClientRect: MayhemWindowRect{X: 0, Y: 0, W: 2560, H: 1440},
		layout: spellTimerLayout{
			panel: panel,
			left:  false,
			rows:  [5]int{0, 1, -1, -1, -1},
		},
	}

	// t=260：敌人 0 点燃处于「可能就绪」（252.54 <= 260 < 280），敌人 0 双技能高 83，敌人 1 单技能高 46
	sess.renderAndShowOverlay()
	vis, _, _, _, _, f260 := ov.Snapshot()
	if !vis || f260 == nil || len(f260.Cards) != 2 || f260.Cards[0].Rect.Dy() != 83 || f260.Cards[1].Rect.Dy() != 46 {
		t.Fatalf("t=260 应显示两张卡（83/46），实际 vis=%v frame=%+v", vis, f260)
	}

	// t=280：敌人 0 点燃到达最晚时间 -> 从浮层移除，敌人 0 退为单技能卡（高 46），敌人 1 仍在
	curGameTime.Store(280)
	sess.renderAndShowOverlay()
	vis, _, _, _, _, f280 := ov.Snapshot()
	if !vis || f280 == nil || len(f280.Cards) != 2 || f280.Cards[0].Rect.Dy() != 46 || f280.Cards[1].Row != 1 {
		t.Fatalf("t=280 点燃到期后敌人 0 应只剩单技能（46），实际 vis=%v cards=%+v", vis, f280)
	}

	// t=320：敌人 1 屏障到达最晚时间 -> 该行无技能，整张卡移除，只剩敌人 0
	curGameTime.Store(320)
	sess.renderAndShowOverlay()
	vis, _, _, _, _, f320 := ov.Snapshot()
	if !vis || f320 == nil || len(f320.Cards) != 1 || f320.Cards[0].Row != 0 {
		t.Fatalf("t=320 敌人 1 无技能后应移除整张卡，只剩行 0，实际 vis=%v cards=%+v", vis, f320)
	}

	// t=380：敌人 0 闪现处于「可能就绪」（354.24 <= 380 < 400）-> 保留显示
	curGameTime.Store(380)
	sess.renderAndShowOverlay()
	vis, _, _, _, _, f380 := ov.Snapshot()
	if !vis || f380 == nil || len(f380.Cards) != 1 {
		t.Fatalf("t=380 闪现「可能就绪」应保留到最晚时间，实际 vis=%v frame=%+v", vis, f380)
	}
	snap380 := tr.Snapshot(380)
	if len(snap380) != 1 || len(snap380[0].Spells) != 1 || snap380[0].Spells[0].State != spellTimerMaybe {
		t.Fatalf("t=380 快照应为可能就绪：%+v", snap380)
	}

	// t=400：敌人 0 闪现到达最晚时间 -> 全部无技能，隐藏浮层且停止截图
	curGameTime.Store(400)
	sess.renderAndShowOverlay()
	vis, _, _, _, _, _ = ov.Snapshot()
	if vis {
		t.Fatal("t=400 全部技能到期后必须隐藏浮层")
	}
	if snap400 := tr.Snapshot(400); len(snap400) != 0 {
		t.Fatalf("t=400 快照应为空，实际 %+v", snap400)
	}
	// 松开再按 Tab：全部到期后不得再截图也不显示浮层
	sess.onTabUp()
	capBeforeReopen := capr.Count()
	sess.onTabDown()
	time.Sleep(40 * time.Millisecond)
	if capr.Count() != capBeforeReopen {
		t.Fatalf("全部技能到期消失后再按 Tab 不应截图：%d -> %d", capBeforeReopen, capr.Count())
	}
	if visNow, _, _, _, _, _ := ov.Snapshot(); visNow {
		t.Fatal("全部技能到期消失后再按 Tab 不应显示浮层")
	}

	// t=405：消失后再点同一技能（敌人 0 闪现），应按新记录正常计时（recorded，Earliest=405+300/1.18, Latest=705）
	curGameTime.Store(405)
	if out := tr.Record(0, "SummonerFlash", 405, 405.5, 5000); out != spellTimerOutcomeRecorded {
		t.Fatalf("消失后再点同一技能应返回 recorded（新记录），实际 %q", out)
	}
	snap405 := tr.Snapshot(405)
	if len(snap405) != 1 || len(snap405[0].Spells) != 1 {
		t.Fatalf("重新记录后快照不对：%+v", snap405)
	}
	spellTimerNear(t, "新记录 Earliest", snap405[0].Spells[0].Earliest, 405+300/1.18)
	spellTimerNear(t, "新记录 Latest", snap405[0].Spells[0].Latest, 705)
	sess.renderAndShowOverlay()
	vis, _, _, _, _, f405 := ov.Snapshot()
	if !vis || f405 == nil || len(f405.Cards) != 1 || f405.Cards[0].Row != 0 {
		t.Fatalf("消失后重新点击应正常重新显示浮层：vis=%v frame=%+v", vis, f405)
	}

	// 启动拖动跟踪后让时间推进到新记录的最晚时间（705s），验证跟踪立即隐藏浮层并停止截图
	sess.deps.fillDefaults()
	sess.mu.Lock()
	curTabSeq := sess.tabSeq
	sess.mu.Unlock()
	sess.startDragFollow(curTabSeq)
	curGameTime.Store(705)
	waitSpellTimerCondition(t, 2*time.Second, "drag tracker hides overlay and stops captures on expiry", func() bool {
		visEnd, _, _, _, _, _ := ov.Snapshot()
		return !visEnd
	})
	capAfterExpiry := capr.Count()
	time.Sleep(300 * time.Millisecond)
	if capr.Count() != capAfterExpiry {
		t.Fatalf("技能全部到期后跟踪协程应已停止截图：%d -> %d", capAfterExpiry, capr.Count())
	}
}
