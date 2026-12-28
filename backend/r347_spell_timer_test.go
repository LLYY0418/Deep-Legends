package main

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lol-loot-assistant/spellinput"
)

// r347DiagCollector 线程安全收集诊断事件，满足 testcaptureguard 同步约束。
type r347DiagCollector struct {
	mu     sync.Mutex
	events []map[string]any
}

func (c *r347DiagCollector) Record(ev map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copied := make(map[string]any, len(ev))
	for k, v := range ev {
		copied[k] = v
	}
	c.events = append(c.events, copied)
}

func (c *r347DiagCollector) Filter(name string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, ev := range c.events {
		if ev["event"] == name {
			out = append(out, ev)
		}
	}
	return out
}

func (c *r347DiagCollector) All() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]map[string]any, len(c.events))
	copy(out, c.events)
	return out
}

// r347Capturer 支持前台窗口动态切换、缓存作废计数与真实区域裁剪，用于验证 P2 窗口重绑与无信号自愈。
type r347Capturer struct {
	mu              sync.Mutex
	winInfo         spellTimerWindowInfo
	fgMatch         bool
	otherValid      bool
	otherWin        spellTimerWindowInfo
	view            MayhemPixelView
	invalidateCount int
	checkFGCalls    int
	probeCalls      int
}

func (c *r347Capturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probeCalls++
	return c.winInfo, c.winInfo.Found
}

func (c *r347Capturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.view.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	sub := cropSpellTimerView(c.view, rect)
	if sub.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	return sub, c.winInfo.ClientRect, true
}

func (c *r347Capturer) Close() {}

func (c *r347Capturer) InvalidateWindowCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidateCount++
}

func (c *r347Capturer) CheckForeground(boundHWND uintptr, boundPID uint32) (bool, bool, spellTimerWindowInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkFGCalls++
	if c.otherValid && c.otherWin.HWND != 0 && (c.otherWin.HWND != boundHWND || c.otherWin.PID != boundPID) {
		return false, true, c.otherWin
	}
	if c.fgMatch && boundHWND != 0 && c.winInfo.HWND == boundHWND {
		return true, false, spellTimerWindowInfo{}
	}
	return false, false, spellTimerWindowInfo{}
}

func (c *r347Capturer) SetForegroundOther(other spellTimerWindowInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fgMatch = false
	c.otherValid = true
	c.otherWin = other
}

func (c *r347Capturer) SwitchBoundWindow(win spellTimerWindowInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.winInfo = win
	c.fgMatch = true
	c.otherValid = false
	c.otherWin = spellTimerWindowInfo{}
}

func (c *r347Capturer) InvalidateCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.invalidateCount
}

// r347ResultOverlay 支持模拟 ShowWithResult 成功/失败以验证 overlay_shows 与 overlay_show_failed 统计。
type r347ResultOverlay struct {
	mu       sync.Mutex
	failNext int
	shows    int
	hides    int
	visible  bool
	lastPos  image.Point
}

func (o *r347ResultOverlay) Show(origin image.Point, frame *spellTimerOverlayFrame) {
	_ = o.ShowWithResult(origin, frame)
}

func (o *r347ResultOverlay) ShowWithResult(origin image.Point, frame *spellTimerOverlayFrame) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failNext > 0 {
		o.failNext--
		o.visible = false
		return false
	}
	o.shows++
	o.visible = true
	if frame != nil {
		o.lastPos = origin.Add(frame.Rect.Min)
	}
	return true
}

func (o *r347ResultOverlay) Hide() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hides++
	o.visible = false
}

func (o *r347ResultOverlay) Close() {}

func (o *r347ResultOverlay) ShowCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.shows
}

// r347InputSource 可控假输入源，记录关闭状态并支持测试在关闭瞬间发送迟到事件。
type r347InputSource struct {
	mu     sync.Mutex
	ch     chan spellInputEvent
	closed bool
}

func newR347InputSource() *r347InputSource {
	return &r347InputSource{ch: make(chan spellInputEvent, 32)}
}

func (s *r347InputSource) Events() <-chan spellInputEvent { return s.ch }

func (s *r347InputSource) Send(ev spellInputEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.ch <- ev
}

func (s *r347InputSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	close(s.ch)
	return nil
}

func (s *r347InputSource) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// r347WaitUntil 轮询条件直到满足或超时。
func r347WaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待条件超时: %s", desc)
}

func TestR347SpellTimerQueuePolicyAllRiftNonEntertainment(t *testing.T) {
	allowedCases := []struct {
		name     string
		queueID  int64
		mapID    int
		gameMode string
	}{
		{"匹配征召400", 400, 11, "CLASSIC"},
		{"单双排420", 420, 11, "CLASSIC"},
		{"盲选430", 430, 11, "CLASSIC"},
		{"灵活组排440", 440, 11, "CLASSIC"},
		{"快速模式480-SWIFTPLAY", 480, 11, "SWIFTPLAY"},
		{"快速匹配490", 490, 11, "CLASSIC"},
		{"峡谷冠军杯赛700", 700, 11, "CLASSIC"},
		{"人机820", 820, 11, "CLASSIC"},
		{"人机830", 830, 11, "CLASSIC"},
		{"人机870", 870, 11, "CLASSIC"},
		{"人机890", 890, 11, "CLASSIC"},
		{"自定义3100", 3100, 11, "CLASSIC"},
		{"自定义3110", 3110, 11, "CLASSIC"},
		{"自定义3120", 3120, 11, "CLASSIC"},
		{"自定义3130", 3130, 11, "CLASSIC"},
		{"训练3140", 3140, 11, "PRACTICETOOL"},
		{"未知队列0-CLASSIC", 0, 11, "CLASSIC"},
		{"未知队列负1-CLASSIC", -1, 11, "CLASSIC"},
		{"未来普通队列99999", 99999, 11, "CLASSIC"},
		{"新手教程TUTORIAL", 0, 11, "TUTORIAL"},
		{"新手教程TUTORIAL_MODULE_1", 2000, 11, "TUTORIAL_MODULE_1"},
	}
	for _, tc := range allowedCases {
		ok, reason := spellTimerQueuePolicy(tc.queueID, tc.mapID, tc.gameMode)
		if !ok || reason != "started" {
			t.Errorf("%s: got (%v, %q), want (true, \"started\")", tc.name, ok, reason)
		}
		if !spellTimerQueueAllowed(tc.queueID, tc.mapID, tc.gameMode) {
			t.Errorf("%s: spellTimerQueueAllowed should be true", tc.name)
		}
	}

	blockedCases := []struct {
		name       string
		queueID    int64
		mapID      int
		gameMode   string
		wantReason string
	}{
		{"无限火力900", 900, 11, "URF", "entertainment-mode"},
		{"无限火力900伪报CLASSIC", 900, 11, "CLASSIC", "entertainment-mode"},
		{"无限火力1900", 1900, 11, "URF", "entertainment-mode"},
		{"末日人机950伪报CLASSIC", 950, 11, "CLASSIC", "entertainment-mode"},
		{"末日人机960伪报CLASSIC", 960, 11, "CLASSIC", "entertainment-mode"},
		{"RUBY-4210伪报CLASSIC", 4210, 11, "CLASSIC", "entertainment-mode"},
		{"RUBY-4260伪报CLASSIC", 4260, 11, "CLASSIC", "entertainment-mode"},
		{"自定义开URF", 3130, 11, "URF", "entertainment-mode"},
		{"自定义开ARURF", 3100, 11, "ARURF", "entertainment-mode"},
		{"自定义开克隆ONEFORALL", 3130, 11, "ONEFORALL", "entertainment-mode"},
		{"自定义开终极魔典ULTBOOK", 3130, 11, "ULTBOOK", "entertainment-mode"},
		{"峡谷空mode", 0, 11, "", "entertainment-mode"},
		{"大乱斗450-map12", 450, 12, "ARAM", "map-unsupported"},
		{"斗魂竞技场1700-map30", 1700, 30, "CHERRY", "map-unsupported"},
		{"极限闪击1300-map21", 1300, 21, "NEXUSBLITZ", "map-unsupported"},
		{"地图0不支持", 420, 0, "CLASSIC", "map-unsupported"},
	}
	for _, tc := range blockedCases {
		ok, reason := spellTimerQueuePolicy(tc.queueID, tc.mapID, tc.gameMode)
		if ok || reason != tc.wantReason {
			t.Errorf("%s: got (%v, %q), want (false, %q)", tc.name, ok, reason, tc.wantReason)
		}
		if spellTimerQueueAllowed(tc.queueID, tc.mapID, tc.gameMode) {
			t.Errorf("%s: spellTimerQueueAllowed should be false", tc.name)
		}
	}
}

func TestR347SpellTimerSessionDiagOnceAndAllReasons(t *testing.T) {
	var supported atomic.Bool
	supported.Store(true)
	diags := &r347DiagCollector{}

	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "CLASSIC", GameTime: 100, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
	}

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return supported.Load() },
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &r347Capturer{
				winInfo: spellTimerWindowInfo{Found: true, Foreground: true, HWND: 1001, PID: 10, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
				fgMatch: true,
			}
		},
		NewOverlay: func() spellTimerOverlay { return &r347ResultOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return newR347InputSource(), nil
		},
		RecordDiagnostic: diags.Record,
		RetryIntervals:   []time.Duration{time.Hour},
	})
	defer mgr.Stop("test-done")

	// 1. disabled
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 1, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})
	// 重复同局同结果应去重
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 1, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})

	// 2. unsupported-os
	supported.Store(false)
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 2, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})
	supported.Store(true)

	// 3. needs-confirm
	mgr.MarkNeedsConfirm()
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 3, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})
	mgr.ClearNeedsConfirm()

	// 4. meta-failed
	mgr.HandlePhase("EndOfGame", nil)
	mgr.HandlePhase("InProgress", nil)
	mgr.HandlePhase("InProgress", nil) // 去重

	// 5. map-unsupported
	mgr.HandlePhase("EndOfGame", nil)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5, QueueID: 450, MapID: 12, GameMode: "ARAM"})

	// 6. entertainment-mode
	mgr.HandlePhase("EndOfGame", nil)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 6, QueueID: 950, MapID: 11, GameMode: "CLASSIC"})

	// 7. started（含 Reconnect -> InProgress 去重）
	mgr.HandlePhase("EndOfGame", nil)
	meta7 := &spellTimerSessionMeta{
		GameID:                 7,
		QueueID:                3130,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Self#CN1"},
	}
	mgr.HandlePhase("Reconnect", meta7)
	mgr.HandlePhase("InProgress", meta7)
	r347WaitUntil(t, 2*time.Second, "会话启动", func() bool { return mgr.HasActiveSession() })

	sessions := diags.Filter("spell_timer_session")
	reasonCounts := make(map[string]int)
	for _, ev := range sessions {
		r, _ := ev["reason"].(string)
		reasonCounts[r]++
		if _, hasQ := ev["queue_id"]; !hasQ {
			t.Errorf("spell_timer_session missing queue_id: %+v", ev)
		}
		if _, hasM := ev["map_id"]; !hasM {
			t.Errorf("spell_timer_session missing map_id: %+v", ev)
		}
		if _, hasG := ev["game_mode"]; !hasG {
			t.Errorf("spell_timer_session missing game_mode: %+v", ev)
		}
		started, _ := ev["started"].(bool)
		if (r == "started") != started {
			t.Errorf("spell_timer_session started=%v mismatch reason=%q", started, r)
		}
	}
	for _, want := range []string{"disabled", "unsupported-os", "needs-confirm", "meta-failed", "map-unsupported", "entertainment-mode", "started"} {
		if reasonCounts[want] != 1 {
			t.Errorf("reason %q count = %d, want 1 (all=%+v)", want, reasonCounts[want], sessions)
		}
	}
}

func TestR347SpellTimerDuplicateChampionsLocateAndClick(t *testing.T) {
	// 合成面板：前两行均为加里奥（重复英雄，且相同技能 Flash + Teleport），模拟自定义/训练模式 2 个重复英雄。
	rawView, rawPanel, es := spellTimerAssignFixture(t, "seen-01.png")
	const clientW, clientH = 2880, 1800
	origin := image.Pt(
		int(math.Round(float64(clientW)/2-rawPanel.cx)),
		int(math.Round(spellTimerLineY*(float64(clientH)/spellTimerRefH)-rawPanel.line)),
	)
	baseView := shiftSpellTimerViewOrigin(rawView, origin)
	panel := spellTimerPanel{
		cx:   rawPanel.cx + float64(origin.X),
		line: rawPanel.line + float64(origin.Y),
		s:    rawPanel.s,
	}

	// 把第 0 行像素复制到第 1 行，构造两行完全相同的加里奥
	img := cloneSpellTimerRGBA(baseView)
	minU := spellTimerIconRightX - 6
	maxU := spellTimerFaceRightX + spellTimerFaceSize/2 + 6
	x0 := int(math.Floor(panel.cx + minU*panel.s))
	x1 := int(math.Ceil(panel.cx + maxU*panel.s))
	h := int(math.Round(spellTimerRowPitch * panel.s))
	y0 := int(math.Round(panel.line + 15*panel.s))
	y1 := int(math.Round(panel.line + (15+spellTimerRowPitch)*panel.s))
	dstRect := image.Rect(x0, y1, x1, y1+h).Intersect(img.Bounds())
	draw.Draw(img, dstRect, img, image.Pt(dstRect.Min.X, y0+(dstRect.Min.Y-y1)), draw.Src)
	dupView := NewMayhemPixelViewFromImage(img, img.Bounds().Min)

	// 仅 2 个敌人，都是加里奥且技能完全相同（测试不足 5 人 + 重复英雄）
	dupEnemies := []spellTimerEnemy{es[0], es[0]}
	hint := spellTimerPanel{panel.cx, panel.line, panel.s}
	layout, ok := locateSpellTimerPanel(dupView, clientW, clientH, &hint, dupEnemies)
	if !ok {
		t.Fatalf("2 名重复英雄定位失败")
	}
	if layout.rows[0] < 0 || layout.rows[1] < 0 || layout.rows[0] == layout.rows[1] {
		t.Fatalf("2 名重复英雄应各自独立分配到第 0/1 行，实际 rows=%v", layout.rows)
	}
}

func TestR347SpellTimerWindowRebindPreservesTimersAndNoQuota(t *testing.T) {
	rawView, rawPanel, _ := spellTimerAssignFixture(t, "unseen-01.png")
	const clientW, clientH = 2880, 1800
	origin := image.Pt(
		int(math.Round(float64(clientW)/2-rawPanel.cx)),
		int(math.Round(spellTimerLineY*(float64(clientH)/spellTimerRefH)-rawPanel.line)),
	)
	view := shiftSpellTimerViewOrigin(rawView, origin)
	panel := spellTimerPanel{
		cx:   rawPanel.cx + float64(origin.X),
		line: rawPanel.line + float64(origin.Y),
		s:    rawPanel.s,
	}

	clk := newFakeSpellTimerClock()
	diags := &r347DiagCollector{}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "CLASSIC", GameTime: 240, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}

	win1 := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x1111, PID: 100, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH}}
	win2 := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x2222, PID: 200, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH}}

	capr := &r347Capturer{winInfo: win1, fgMatch: true, view: view}
	ov := &r347ResultOverlay{}

	var srcMu sync.Mutex
	var srcs []*r347InputSource
	var startedOpts []spellInputOptions

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return capr
		},
		NewOverlay: func() spellTimerOverlay { return ov },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			src := newR347InputSource()
			srcMu.Lock()
			srcs = append(srcs, src)
			startedOpts = append(startedOpts, o)
			srcMu.Unlock()
			return src, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID))
			if !ok {
				return nil, false
			}
			f, err := buildSpellTimerFaceTemplate(b)
			if err != nil {
				return nil, false
			}
			return f, true
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return loadSpellTimerTestIconByKey(t, spellKey)
		},
		RecordDiagnostic:     diags.Record,
		RedrawInterval:       15 * time.Millisecond,
		WindowProbeInterval:  10 * time.Millisecond,
		InitialLocateDelays:  []time.Duration{0},
		NotchConfirmDelays:   []time.Duration{5 * time.Millisecond},
		WindowRebindCooldown: 30 * time.Second,
		NoSignalFirstSec:     1000, // 本用例只测重绑
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 34701,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Self#CN1"},
		EnemyChampionIDs: map[string]int64{
			"galio": 3, "nasus": 75, "malphite": 54, "lucian": 236, "seraphine": 147,
		},
	})

	r347WaitUntil(t, 2*time.Second, "首个输入源启动", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 1
	})

	srcMu.Lock()
	src1 := srcs[0]
	srcMu.Unlock()

	// 在旧窗口按下 Tab 并点击第 0 行闪现
	tabQPC, _ := clk.QPC()
	src1.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: tabQPC})
	r347WaitUntil(t, 2*time.Second, "首次定位成功", func() bool {
		for _, ev := range diags.Filter("spell_timer_locate") {
			if ok, _ := ev["ok"].(bool); ok {
				return true
			}
		}
		return false
	})

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	c := spellTimerIconSize * panel.s / 2
	clickQPC, _ := clk.QPC()
	src1.Send(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ix + c)), Y: int(math.Round(iy + c)), ClickQPC: clickQPC, TabQPC: tabQPC})
	r347WaitUntil(t, 2*time.Second, "旧窗口首击记录成功", func() bool {
		for _, ev := range diags.Filter("spell_timer_click") {
			if ev["result"] == "recorded" {
				return true
			}
		}
		return false
	})
	src1.Send(spellInputEvent{Kind: "tab", Down: false, TabQPC: clickQPC})

	// 切换前台到新游戏窗口，连续两次核对触发重绑
	capr.SetForegroundOther(win2)
	r347WaitUntil(t, 2*time.Second, "触发窗口重绑启动第二个输入源", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 2
	})
	capr.SwitchBoundWindow(win2)

	if !src1.IsClosed() {
		t.Fatalf("重绑后旧输入源必须完全关闭")
	}
	if capr.InvalidateCount() < 1 {
		t.Fatalf("重绑必须调用截图器 InvalidateWindowCache，实际=%d", capr.InvalidateCount())
	}

	srcMu.Lock()
	opt2 := startedOpts[1]
	src2 := srcs[1]
	srcMu.Unlock()
	if opt2.GameHWND != win2.HWND || opt2.GamePID != win2.PID {
		t.Fatalf("新输入源绑定窗口错误: got (%x, %d), want (%x, %d)", opt2.GameHWND, opt2.GamePID, win2.HWND, win2.PID)
	}

	// 检查重绑诊断不含句柄值，且保留计时 >= 1
	rebindDiags := diags.Filter("spell_timer_window_rebind")
	if len(rebindDiags) != 1 {
		t.Fatalf("期望 1 条 spell_timer_window_rebind，实际 %d", len(rebindDiags))
	}
	if _, leaked := rebindDiags[0]["hwnd"]; leaked {
		t.Fatalf("重绑诊断严禁记录 hwnd 句柄值: %+v", rebindDiags[0])
	}
	if preserved, _ := rebindDiags[0]["preserved_timers"].(int); preserved < 1 {
		t.Fatalf("重绑必须保留已有计时记录，preserved_timers=%v", rebindDiags[0]["preserved_timers"])
	}

	// 在新窗口再次按 Tab 并点击第 1 行闪现，确认重新定位成功且旧计时与新计时均保留
	tab2QPC, _ := clk.QPC()
	src2.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: tab2QPC})
	r347WaitUntil(t, 2*time.Second, "重绑后重新定位成功", func() bool {
		cnt := 0
		for _, ev := range diags.Filter("spell_timer_locate") {
			if ok, _ := ev["ok"].(bool); ok {
				cnt++
			}
		}
		return cnt >= 2
	})
	ix1, iy1 := spellTimerIconXY(panel, false, 1, 0)
	click2QPC, _ := clk.QPC()
	src2.Send(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ix1 + c)), Y: int(math.Round(iy1 + c)), ClickQPC: click2QPC, TabQPC: tab2QPC})
	r347WaitUntil(t, 2*time.Second, "新窗口点击记录成功", func() bool {
		cnt := 0
		for _, ev := range diags.Filter("spell_timer_click") {
			if ev["result"] == "recorded" {
				cnt++
			}
		}
		return cnt >= 2
	})

	// 确认不消耗 helperRestarts、不触发 needs-confirm
	if st := mgr.Status(); st.State == "needs-confirm" {
		t.Fatalf("窗口重绑不应触发 needs-confirm: %+v", st)
	}
	mgr.Stop("test-end")
	summaries := diags.Filter("spell_timer_summary")
	if len(summaries) != 1 {
		t.Fatalf("期望 1 条 summary，实际 %d", len(summaries))
	}
	sum := summaries[0]
	if hr, _ := sum["helper_restarts"].(int); hr != 0 {
		t.Errorf("窗口重绑不应消耗 helper_restarts，实际=%d", hr)
	}
	if wr, _ := sum["window_rebinds"].(int); wr != 1 {
		t.Errorf("window_rebinds = %v, want 1", sum["window_rebinds"])
	}
}

func TestR347SpellTimerNoSignalSelfHealAndMaxThreeCap(t *testing.T) {
	diags := &r347DiagCollector{}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "CLASSIC", GameTime: 120, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
	}
	win := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x3333, PID: 300, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}
	capr := &r347Capturer{winInfo: win, fgMatch: true}

	var srcMu sync.Mutex
	var srcs []*r347InputSource

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return &r347ResultOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			src := newR347InputSource()
			srcMu.Lock()
			srcs = append(srcs, src)
			srcMu.Unlock()
			return src, nil
		},
		RecordDiagnostic:    diags.Record,
		RedrawInterval:      5 * time.Millisecond,
		WindowProbeInterval: 5 * time.Millisecond,
		NoSignalFirstSec:    3, // 加速：3 tick 相当于 15s
		NoSignalRepeatSec:   6, // 加速：6 tick 相当于 30s
		NoSignalMaxRestarts: 3, // 本局最多 3 次
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 34702,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Self#CN1"},
	})

	// 等累计 3 次无信号重启完成（初始 1 + 3 次自愈 = 共 4 个输入源）
	r347WaitUntil(t, 2*time.Second, "触发 3 次无信号重启", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 4
	})

	// 再继续空跑超过两轮间隔（相当于 2 分钟不按 Tab），断言不超过 3 次无信号重启
	time.Sleep(120 * time.Millisecond)
	srcMu.Lock()
	totalStarts := len(srcs)
	oldClosed := srcs[0].IsClosed() && srcs[1].IsClosed() && srcs[2].IsClosed()
	lastSrc := srcs[3]
	srcMu.Unlock()

	if totalStarts != 4 {
		t.Fatalf("无信号自愈最多重启 3 次（共 4 个输入源），实际=%d", totalStarts)
	}
	if !oldClosed {
		t.Fatalf("无信号自愈重启前必须完全关闭旧输入源")
	}

	// 之后收到首次 Tab，应立即记 spell_timer_first_tab
	lastSrc.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: 100})
	r347WaitUntil(t, 2*time.Second, "记录首次 Tab 诊断", func() bool {
		return len(diags.Filter("spell_timer_first_tab")) == 1
	})

	mgr.Stop("test-end")

	nsDiags := diags.Filter("spell_timer_no_signal_restart")
	if len(nsDiags) != 3 {
		t.Fatalf("期望 3 条 spell_timer_no_signal_restart，实际 %d", len(nsDiags))
	}
	for _, d := range nsDiags {
		if _, leaked := d["hwnd"]; leaked {
			t.Fatalf("无信号重启诊断严禁记录 hwnd: %+v", d)
		}
	}

	summaries := diags.Filter("spell_timer_summary")
	if len(summaries) != 1 {
		t.Fatalf("期望 1 条 summary，实际 %d", len(summaries))
	}
	sum := summaries[0]
	if hr, _ := sum["helper_restarts"].(int); hr != 0 {
		t.Errorf("无信号重启不应消耗 helper_restarts，实际=%d", hr)
	}
	if nsr, _ := sum["no_signal_restarts"].(int); nsr != 3 {
		t.Errorf("no_signal_restarts = %v, want 3", sum["no_signal_restarts"])
	}
	if tc, _ := sum["tab_count"].(int); tc != 1 {
		t.Errorf("tab_count = %v, want 1", sum["tab_count"])
	}
}

func TestR347SpellTimerTabAlreadyHeldAndOverlayFailSummaryFields(t *testing.T) {
	rawView, rawPanel, _ := spellTimerAssignFixture(t, "unseen-01.png")
	const clientW, clientH = 2880, 1800
	origin := image.Pt(
		int(math.Round(float64(clientW)/2-rawPanel.cx)),
		int(math.Round(spellTimerLineY*(float64(clientH)/spellTimerRefH)-rawPanel.line)),
	)
	view := shiftSpellTimerViewOrigin(rawView, origin)
	panel := spellTimerPanel{
		cx:   rawPanel.cx + float64(origin.X),
		line: rawPanel.line + float64(origin.Y),
		s:    rawPanel.s,
	}

	clk := newFakeSpellTimerClock()
	diags := &r347DiagCollector{}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "CLASSIC", GameTime: 300, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}
	win := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x4444, PID: 400, ClientRect: MayhemWindowRect{W: clientW, H: clientH}}
	capr := &r347Capturer{winInfo: win, fgMatch: true, view: view}
	// 让第 1 次 ShowWithResult 失败，第 2 次成功，验证 overlay_show_failed=1 与 overlay_shows>=1
	ov := &r347ResultOverlay{failNext: 1}

	var srcMu sync.Mutex
	var activeSrc *r347InputSource

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		Now:         clk.Now,
		QPC:         clk.QPC,
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return ov },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			// 启动瞬间 Tab 已处于按下状态
			src := newR347InputSource()
			qpc, _ := clk.QPC()
			src.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc})
			srcMu.Lock()
			activeSrc = src
			srcMu.Unlock()
			return src, nil
		},
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID))
			if !ok {
				return nil, false
			}
			f, err := buildSpellTimerFaceTemplate(b)
			if err != nil {
				return nil, false
			}
			return f, true
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return loadSpellTimerTestIconByKey(t, spellKey)
		},
		RecordDiagnostic:    diags.Record,
		RedrawInterval:      20 * time.Millisecond,
		WindowProbeInterval: 10 * time.Millisecond,
		InitialLocateDelays: []time.Duration{0},
		NoSignalFirstSec:    1000,
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 34703,
		QueueID:                3140,
		MapID:                  11,
		GameMode:               "PRACTICETOOL",
		SelfIdentityCandidates: []string{"Self#CN1"},
		EnemyChampionIDs: map[string]int64{
			"galio": 3, "nasus": 75, "malphite": 54, "lucian": 236, "seraphine": 147,
		},
	})

	// 启动时 Tab 已按住 -> 自动定位成功且记录 spell_timer_first_tab
	r347WaitUntil(t, 2*time.Second, "启动时Tab已按住定位成功", func() bool {
		return len(diags.Filter("spell_timer_locate")) >= 1 && len(diags.Filter("spell_timer_first_tab")) == 1
	})

	srcMu.Lock()
	src := activeSrc
	srcMu.Unlock()

	// 发送 1 次未命中空白处的点击（计 click_miss）+ 2 次命中技能点击（首次 Show 失败，二次 Show 成功）
	qpc1, _ := clk.QPC()
	src.Send(spellInputEvent{Kind: "click", Button: "left", X: 5, Y: 5, ClickQPC: qpc1, TabQPC: qpc1})

	ix0, iy0 := spellTimerIconXY(panel, false, 0, 0)
	ix1, iy1 := spellTimerIconXY(panel, false, 0, 1)
	c := spellTimerIconSize * panel.s / 2
	src.Send(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ix0 + c)), Y: int(math.Round(iy0 + c)), ClickQPC: qpc1, TabQPC: qpc1})
	src.Send(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ix1 + c)), Y: int(math.Round(iy1 + c)), ClickQPC: qpc1, TabQPC: qpc1})

	r347WaitUntil(t, 2*time.Second, "两次点击均记录成功且第二次浮层展示成功", func() bool {
		cnt := 0
		for _, ev := range diags.Filter("spell_timer_click") {
			if ev["result"] == "recorded" {
				cnt++
			}
		}
		return cnt >= 2 && ov.ShowCount() >= 1
	})

	mgr.Stop("test-end")

	summaries := diags.Filter("spell_timer_summary")
	if len(summaries) != 1 {
		t.Fatalf("期望 1 条 summary，实际 %d", len(summaries))
	}
	sum := summaries[0]
	requiredFields := []string{
		"tab_count", "first_tab_ms", "click_events", "click_miss",
		"fg_match_sec", "fg_other_sec", "window_rebinds", "no_signal_restarts",
		"overlay_shows", "overlay_show_failed",
	}
	for _, f := range requiredFields {
		if _, ok := sum[f]; !ok {
			t.Errorf("spell_timer_summary 缺少字段 %q: %+v", f, sum)
		}
	}
	if ce, _ := sum["click_events"].(int); ce != 3 {
		t.Errorf("click_events = %v, want 3", sum["click_events"])
	}
	if cm, _ := sum["click_miss"].(int); cm != 1 {
		t.Errorf("click_miss = %v, want 1", sum["click_miss"])
	}
	if osf, _ := sum["overlay_show_failed"].(int); osf != 1 {
		t.Errorf("overlay_show_failed = %v, want 1", sum["overlay_show_failed"])
	}
	if osOk, _ := sum["overlay_shows"].(int); osOk < 1 {
		t.Errorf("overlay_shows = %v, want >= 1", sum["overlay_shows"])
	}
}

type r347HeldTabPollDeps struct {
	mu    sync.Mutex
	calls int
}

func (d *r347HeldTabPollDeps) KeyState(vk int) uint16 {
	if vk == spellinput.VKTab {
		return 0x8000
	}
	return 0
}
func (d *r347HeldTabPollDeps) CursorPos() (int, int, bool) { return 0, 0, true }
func (d *r347HeldTabPollDeps) ButtonsSwapped() bool        { return false }
func (d *r347HeldTabPollDeps) IsGameForeground() bool      { return true }
func (d *r347HeldTabPollDeps) IsGameWindowAlive() bool     { return true }
func (d *r347HeldTabPollDeps) QPC() (int64, int64)         { return 1000, 1_000_000 }
func (d *r347HeldTabPollDeps) Wait(ctx context.Context, _ time.Duration) error {
	d.mu.Lock()
	d.calls++
	c := d.calls
	d.mu.Unlock()
	if c >= 2 {
		return context.Canceled
	}
	return ctx.Err()
}

func TestR347SpellInputPollerTabHeldAtStartEmitsTabDown(t *testing.T) {
	var mu sync.Mutex
	var events []spellinput.Event
	_ = spellinput.RunPoller(context.Background(), &r347HeldTabPollDeps{}, func(ev spellinput.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	mu.Lock()
	got := append([]spellinput.Event(nil), events...)
	mu.Unlock()
	if len(got) == 0 || got[0].Kind != "tab" || !got[0].Down {
		t.Fatalf("轮询器启动时 Tab 已按住应立即发出 tab down，实际 events=%+v", got)
	}
}

func TestR347SpellTimerWindowRebindCooldownAndLateEventDrop(t *testing.T) {
	clk := newFakeSpellTimerClock()
	diags := &r347DiagCollector{}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "CLASSIC", GameTime: 180, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}
	win1 := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x1001, PID: 10, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}
	win2 := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x1002, PID: 20, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}
	win3 := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x1003, PID: 30, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}
	capr := &r347Capturer{winInfo: win1, fgMatch: true}

	var srcMu sync.Mutex
	var srcs []*r347InputSource

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:      func() bool { return true },
		Now:            clk.Now,
		QPC:            clk.QPC,
		LiveClient:     live,
		NewCapturer:    func() spellTimerCapturer { return capr },
		NewOverlay:     func() spellTimerOverlay { return &r347ResultOverlay{} },
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			src := newR347InputSource()
			srcMu.Lock()
			srcs = append(srcs, src)
			srcMu.Unlock()
			return src, nil
		},
		RecordDiagnostic:     diags.Record,
		RedrawInterval:       10 * time.Millisecond,
		WindowProbeInterval:  5 * time.Millisecond,
		WindowRebindCooldown: 30 * time.Second,
		NoSignalFirstSec:     10000,
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 34704,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Self#CN1"},
	})
	r347WaitUntil(t, 2*time.Second, "首个源启动", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 1
	})

	// 第一次重绑到 win2
	capr.SetForegroundOther(win2)
	r347WaitUntil(t, 2*time.Second, "第一次重绑到 win2", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 2
	})
	// 验证旧源已关闭且冷却期内切到 win3 不会立刻触发第二次重绑
	capr.SetForegroundOther(win3)
	time.Sleep(60 * time.Millisecond)
	srcMu.Lock()
	countDuringCooldown := len(srcs)
	src1Closed := srcs[0].IsClosed()
	srcMu.Unlock()
	if !src1Closed {
		t.Fatalf("重绑后旧源必须关闭")
	}
	if countDuringCooldown != 2 {
		t.Fatalf("30s 冷却期内不应再次重绑，实际启动源数量=%d", countDuringCooldown)
	}

	// 推进时钟 31 秒后应触发第二次重绑到 win3
	clk.Advance(31 * time.Second)
	r347WaitUntil(t, 2*time.Second, "冷却期过后第二次重绑到 win3", func() bool {
		srcMu.Lock()
		defer srcMu.Unlock()
		return len(srcs) == 3
	})
	mgr.Stop("test-end")
}

func TestR347SpellTimerForegroundCheckFastPathLatency(t *testing.T) {
	win := spellTimerWindowInfo{Found: true, Foreground: true, HWND: 0x5555, PID: 500, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}
	capr := &r347Capturer{winInfo: win, fgMatch: true}
	s := &spellTimerSession{
		capturer:      capr,
		input:         newR347InputSource(),
		inputActionCh: make(chan spellTimerInputAction, 2),
		boundHWND:     win.HWND,
		boundPID:      win.PID,
		tabCount:      1,
		deps: spellTimerRuntimeDeps{
			Now:                 time.Now,
			NoSignalFirstSec:    15,
			NoSignalRepeatSec:   30,
			NoSignalMaxRestarts: 3,
		},
	}
	const iters = 10000
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		s.onMaintenanceForegroundCheck()
	}
	perCall := time.Since(t0) / iters
	t.Logf("1Hz 前台一致核对单次耗时（含锁与 CheckForeground）: %v (%d 次平均)", perCall, iters)
	if perCall > 100*time.Microsecond {
		t.Fatalf("前台一致核对过慢: %v", perCall)
	}
}

// TestR347SpellTimerUnseenScaled1024x768All15Targets 验证将 unseen-01.png 缩放到 1024x768 CI 分辨率后，
// 面板定位、10 个召唤师技能与 5 个大招圆点均能准确命中并记录（为 Windows CI E2E 提前实证）。
func TestR347SpellTimerUnseenScaled1024x768All15Targets(t *testing.T) {
	rawView, rawPanel, es := spellTimerAssignFixture(t, "unseen-01.png")
	const winW, winH = 1024, 768
	targetS := float64(winH) / spellTimerRefH
	ratio := targetS / rawPanel.s
	dstCX := float64(winW) / 2
	dstLine := spellTimerLineY * targetS

	// 双线性缩放绘制到 1024x768 客户区图像（与 Windows E2E 渲染窗口内容一致）
	canvas := image.NewRGBA(image.Rect(0, 0, winW, winH))
	srcB := rawView.Bounds
	for y := 0; y < winH; y++ {
		sy := rawPanel.line + (float64(y)-dstLine)/ratio
		iy := int(math.Floor(sy))
		fy := sy - float64(iy)
		if iy < srcB.Min.Y || iy+1 >= srcB.Max.Y {
			continue
		}
		for x := 0; x < winW; x++ {
			sx := rawPanel.cx + (float64(x)-dstCX)/ratio
			ix := int(math.Floor(sx))
			fx := sx - float64(ix)
			if ix < srcB.Min.X || ix+1 >= srcB.Max.X {
				continue
			}
			r00, g00, b00, _ := rawView.PixelRGB(ix, iy)
			r10, g10, b10, _ := rawView.PixelRGB(ix+1, iy)
			r01, g01, b01, _ := rawView.PixelRGB(ix, iy+1)
			r11, g11, b11, _ := rawView.PixelRGB(ix+1, iy+1)
			lerp := func(c00, c10, c01, c11 uint8) uint8 {
				top := float64(c00)*(1-fx) + float64(c10)*fx
				bot := float64(c01)*(1-fx) + float64(c11)*fx
				return uint8(math.Round(top*(1-fy) + bot*fy))
			}
			off := y*canvas.Stride + x*4
			canvas.Pix[off+0] = lerp(r00, r10, r01, r11)
			canvas.Pix[off+1] = lerp(g00, g10, g01, g11)
			canvas.Pix[off+2] = lerp(b00, b10, b01, b11)
			canvas.Pix[off+3] = 255
		}
	}
	scaledView := NewMayhemPixelViewFromImage(canvas, image.Point{})
	layout, stats, ok := locateSpellTimerPanelWithStats(scaledView, winW, winH, nil, es)
	if !ok {
		t.Fatalf("1024x768 缩放图定位失败: stats=%+v", stats)
	}
	if layout.rows != [5]int{0, 1, 2, 3, 4} {
		t.Fatalf("1024x768 行映射错误: got %v, want [0 1 2 3 4]", layout.rows)
	}
	// 验证 10 个召唤师技能 + 5 个大招圆点全部准确命中
	for r := 0; r < 5; r++ {
		for slot := 0; slot < 2; slot++ {
			ix, iy := spellTimerIconXY(layout.panel, layout.left, r, slot)
			c := spellTimerIconSize * layout.panel.s / 2
			k, hr, hs, hit := hitSpellTimerTarget(layout.panel, layout.left, ix+c, iy+c)
			if !hit || k != spellTimerHitSummoner || hr != r || hs != slot {
				t.Fatalf("row=%d slot=%d 未命中召唤师技能: (%v,%d,%d,%v)", r, slot, k, hr, hs, hit)
			}
		}
		ux, uy := spellTimerUltDotCenter(layout.panel, layout.left, r)
		k, hr, _, hit := hitSpellTimerTarget(layout.panel, layout.left, ux, uy)
		if !hit || k != spellTimerHitUltimate || hr != r {
			t.Fatalf("row=%d 未命中大招圆点: (%v,%d,%v)", r, k, hr, hit)
		}
	}
	t.Logf("1024x768 缩放定位成功: notch=%.3f icons=%d residual=%.2f scale=%.4f", stats.NotchScore, stats.Icons, stats.Residual, layout.panel.s)
}
