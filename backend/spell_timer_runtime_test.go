package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- 测试替身（假时钟、假按键源、假截图、假浮层、假 2999 接口） ---

type fakeSpellTimerClock struct {
	mu   sync.Mutex
	now  time.Time
	qpc  int64
	freq int64
}

func newFakeSpellTimerClock() *fakeSpellTimerClock {
	return &fakeSpellTimerClock{
		now:  time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
		qpc:  10_000_000, // 10.0s
		freq: 1_000_000,  // 1MHz
	}
}

func (c *fakeSpellTimerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeSpellTimerClock) QPC() (int64, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.qpc, c.freq
}

func (c *fakeSpellTimerClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.qpc += int64(d.Seconds() * float64(c.freq))
}

type fakeSpellInputSource struct {
	ch     chan spellInputEvent
	closed atomic.Bool
}

func newFakeSpellInputSource() *fakeSpellInputSource {
	return &fakeSpellInputSource{ch: make(chan spellInputEvent, 32)}
}

func (f *fakeSpellInputSource) Events() <-chan spellInputEvent { return f.ch }
func (f *fakeSpellInputSource) Close() error {
	if f.closed.CompareAndSwap(false, true) {
		close(f.ch)
	}
	return nil
}

func (f *fakeSpellInputSource) Send(ev spellInputEvent) {
	if !f.closed.Load() {
		f.ch <- ev
	}
}

type fakeSpellTimerCapturer struct {
	mu          sync.Mutex
	winInfo     spellTimerWindowInfo
	view        MayhemPixelView
	failCapture bool
	calls       int
	closed      bool
}

func (c *fakeSpellTimerCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.winInfo, c.winInfo.Found
}

func (c *fakeSpellTimerCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.failCapture || c.view.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	return c.view, c.winInfo.ClientRect, true
}

func (c *fakeSpellTimerCapturer) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *fakeSpellTimerCapturer) CallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *fakeSpellTimerCapturer) SetView(v MayhemPixelView) {
	c.mu.Lock()
	c.view = v
	c.mu.Unlock()
}

type fakeSpellTimerOverlay struct {
	mu         sync.Mutex
	visible    bool
	showCount  int
	hideCount  int
	closed     bool
	lastOrigin image.Point
	lastFrame  *spellTimerOverlayFrame
}

func (o *fakeSpellTimerOverlay) Show(origin image.Point, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	o.visible = true
	o.showCount++
	o.lastOrigin = origin
	o.lastFrame = frame
	o.mu.Unlock()
}

func (o *fakeSpellTimerOverlay) Hide() {
	o.mu.Lock()
	o.visible = false
	o.hideCount++
	o.mu.Unlock()
}

func (o *fakeSpellTimerOverlay) Close() {
	o.mu.Lock()
	o.visible = false
	o.closed = true
	o.mu.Unlock()
}

func (o *fakeSpellTimerOverlay) SnapshotState() (visible bool, shows, hides int, closed bool, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.visible, o.showCount, o.hideCount, o.closed, o.lastFrame
}

type fakeSpellTimerLiveClient struct {
	mu               sync.Mutex
	stats            spellTimerGameStats
	players          []spellTimerLivePlayer
	activeName       string
	statsDelay       time.Duration
	statsCalls       int
	playerCalls      int
	activeNameCalls  int
	clock            *fakeSpellTimerClock
	onStatsAfterWait func()
}

func (f *fakeSpellTimerLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	f.mu.Lock()
	f.statsCalls++
	delay := f.statsDelay
	st := f.stats
	clk := f.clock
	cb := f.onStatsAfterWait
	f.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return spellTimerGameStats{}, ctx.Err()
		case <-timer.C:
		}
		if clk != nil {
			clk.Advance(delay)
		}
	}
	if cb != nil {
		cb()
	}
	return st, nil
}

func (f *fakeSpellTimerLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playerCalls++
	out := make([]spellTimerLivePlayer, len(f.players))
	copy(out, f.players)
	return out, nil
}

func (f *fakeSpellTimerLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeNameCalls++
	return f.activeName, nil
}

func waitSpellTimerCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSpellTimerZeroSideEffectsOutsideScopeAndDisabled(t *testing.T) {
	var startInputCalls, captureNewCalls, overlayNewCalls atomic.Int32
	live := &fakeSpellTimerLiveClient{}
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			captureNewCalls.Add(1)
			return &fakeSpellTimerCapturer{}
		},
		NewOverlay: func() spellTimerOverlay {
			overlayNewCalls.Add(1)
			return &fakeSpellTimerOverlay{}
		},
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			startInputCalls.Add(1)
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
	})

	// 1. 开关关闭：即使进入 420 召唤师峡谷，零副作用
	mgr.SetEnabledFlag(false)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 1001, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})
	time.Sleep(30 * time.Millisecond)
	if startInputCalls.Load() != 0 || captureNewCalls.Load() != 0 || overlayNewCalls.Load() != 0 || live.playerCalls != 0 {
		t.Fatalf("expected zero side effects when disabled")
	}

	// 2. 开关开启但范围外（大乱斗 450 / 地图 12）：零副作用
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 1002, QueueID: 450, MapID: 12, GameMode: "ARAM"})
	time.Sleep(30 * time.Millisecond)
	if startInputCalls.Load() != 0 || captureNewCalls.Load() != 0 || overlayNewCalls.Load() != 0 || live.playerCalls != 0 {
		t.Fatalf("expected zero side effects for out-of-scope ARAM game")
	}
}

func TestSpellTimerHelperMissingNoPopupAndNeedsConfirm(t *testing.T) {
	var installCalls atomic.Int32
	live := &fakeSpellTimerLiveClient{
		players: []spellTimerLivePlayer{
			{RiotID: "Me#CN1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "Enemy#CN1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
	}
	var diags []map[string]any
	var diagMu sync.Mutex

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 101, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return nil, errSpellInputNotInstalled
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskMissing },
		InstallTask: func(ctx context.Context) error {
			installCalls.Add(1)
			return nil
		},
		RecordDiagnostic: func(event map[string]any) {
			diagMu.Lock()
			diags = append(diags, event)
			diagMu.Unlock()
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 2001, QueueID: 420, MapID: 11, GameMode: "CLASSIC", Elevated: true,
		SelfIdentityCandidates: []string{"Me#CN1"},
	})

	waitSpellTimerCondition(t, 2*time.Second, "needs-confirm status", func() bool {
		return mgr.Status().State == "needs-confirm"
	})
	if installCalls.Load() != 0 {
		t.Fatalf("helper missing in game must never trigger UAC install, got %d calls", installCalls.Load())
	}
	mgr.Stop("test-done")
}

// TestSpellTimerFullSessionWithRealFixture 使用 T01 夹具里的真实截图走一遍完整会话：
// 首开 Tab 定位 -> 再开 Tab 无记录 0 截图 -> 左键记录 -> 10 秒重复忽略 -> 换行头像核对 ->
// 右键取消 -> 再开 Tab 有记录立即显示 -> 30/80/160ms 三次确认失败隐藏并要求重校准 ->
// 慢返回按点击时刻换算 -> 换局丢弃迟到响应 -> 诊断无玩家名。
func TestSpellTimerFullSessionWithRealFixture(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[0] // open-08-before.jpg
	openView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	closedView := loadSpellTimerView(t, "closed-01-before.jpg", image.Pt(0, 0))
	clk := newFakeSpellTimerClock()

	// 构造与夹具 open-08-before.jpg 完全一致的 5 名敌方玩家
	enemies := make([]spellTimerLivePlayer, 0, len(fx.Rows)+1)
	enemies = append(enemies, spellTimerLivePlayer{
		RiotID: "SecretPlayerName#KR1", SummonerName: "SecretSummonerID", Team: "ORDER", ChampionKey: "Ahri",
	})
	for _, e := range fx.Rows {
		s0, _ := canonicalSpellTimerKey(e.Spells[0])
		s1, _ := canonicalSpellTimerKey(e.Spells[1])
		enemies = append(enemies, spellTimerLivePlayer{
			RiotID:          "Enemy_" + e.Champion + "#KR1",
			Team:            "CHAOS",
			ChampionKey:     e.Champion,
			Level:           9,
			RawSpells:       [2]string{e.Spells[0], e.Spells[1]},
			Spells:          [2]string{s0, s1},
			PrimaryRuneTree: 8200,
			SecondaryTree:   8100,
		})
	}

	clientW := openView.Bounds.Max.X + 200
	if clientW < 2560 {
		clientW = 2560
	}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameTime: 400.0, GameMode: "CLASSIC", MapNumber: 11},
		players: enemies,
		clock:   clk,
	}
	const originX, originY = 320, 180
	capr := &fakeSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			Foreground: true,
			HWND:       202,
			ClientRect: MayhemWindowRect{X: originX, Y: originY, W: clientW, H: fx.ClientHeight},
		},
		view: openView,
	}
	ov := &fakeSpellTimerOverlay{}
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
			v := loadSpellTimerView(t, "champion-"+championKey+".png", image.Point{})
			b := v.Bounds
			dx, dy := int(math.Round(float64(b.Dx())*0.05)), int(math.Round(float64(b.Dy())*0.05))
			crop := image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy)
			return newSpellTimerFace(resizeSpellTimer(v, crop, spellTimerFaceN, spellTimerLuma)), true
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return icon(spellKey), true
		},
		RecordDiagnostic: func(event map[string]any) {
			diagMu.Lock()
			diags = append(diags, event)
			diagMu.Unlock()
		},
		RunLowPriority:          func(fn func()) { fn() },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RedrawInterval:          500 * time.Millisecond,
		ClockSyncInterval:       5 * time.Second,
		InitialLocateDelays:     []time.Duration{0, 10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond},
		NotchConfirmDelays:      []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond},
	})

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 3001, QueueID: 420, MapID: 11, GameMode: "CLASSIC", Elevated: false,
		SelfIdentityCandidates: []string{"SecretPlayerName#KR1"},
	})

	// 等会话就绪（tracker 和 input 都建好）
	waitSpellTimerCondition(t, 3*time.Second, "session ready", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		if mgr.active == nil {
			return false
		}
		mgr.active.mu.Lock()
		defer mgr.active.mu.Unlock()
		return mgr.active.tracker != nil && mgr.active.input != nil
	})

	// 1. 首次开 Tab：截面板并定位成功
	tabQPC, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: tabQPC})
	waitSpellTimerCondition(t, 5*time.Second, "initial locate", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calibrated
	})
	if capr.CallCount() != 1 {
		t.Fatalf("after first Tab open, capture count = %d, want 1", capr.CallCount())
	}

	// 2. 松开 Tab 后再次开 Tab（当前无任何记录）：不截图、不显示浮层
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	time.Sleep(15 * time.Millisecond)
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: tabQPC})
	time.Sleep(30 * time.Millisecond)
	if capr.CallCount() != 1 {
		t.Fatalf("re-opening Tab with no records must not capture, got %d", capr.CallCount())
	}
	if vis, _, _, _, _ := ov.SnapshotState(); vis {
		t.Fatalf("overlay must stay hidden when no records exist")
	}

	// 3. 左键点第 0 行第 0 个技能图标（并模拟 40ms 慢返回，验证仍按点击时刻换算）
	mgr.mu.Lock()
	sess := mgr.active
	mgr.mu.Unlock()
	sess.mu.Lock()
	panel := sess.layout.panel
	leftSide := sess.layout.left
	row0Enemy := sess.layout.rows[0]
	sess.mu.Unlock()

	ix, iy := spellTimerIconXY(panel, leftSide, 0, 0)
	// 点击事件上报的是全局屏幕物理坐标（客户区原点 + 客户区局部坐标）
	clickX, clickY := originX+int(math.Round(ix+10*panel.s)), originY+int(math.Round(iy+10*panel.s))

	live.mu.Lock()
	live.stats = spellTimerGameStats{GameTime: 400.0, GameMode: "CLASSIC", MapNumber: 11}
	live.statsDelay = 30 * time.Millisecond
	live.mu.Unlock()

	clickQPC, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: clickQPC, TabQPC: clickQPC})
	waitSpellTimerCondition(t, 2*time.Second, "first click recorded and overlay shown", func() bool {
		vis, _, _, _, frame := ov.SnapshotState()
		return vis && frame != nil && len(frame.Cards) == 1
	})
	ov.mu.Lock()
	gotOrigin := ov.lastOrigin
	ov.mu.Unlock()
	if gotOrigin != image.Pt(originX, originY) {
		t.Fatalf("overlay clientOrigin = %v, want (%d,%d)", gotOrigin, originX, originY)
	}
	// 验证 0.3 秒内手抖双击被忽略
	clk.Advance(150 * time.Millisecond)
	clickQPC2, _ := clk.QPC()
	live.mu.Lock()
	live.stats.GameTime = 400.15
	live.statsDelay = 0
	live.mu.Unlock()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: clickQPC2, TabQPC: clickQPC})
	waitSpellTimerCondition(t, 2*time.Second, "repeat click diagnostic", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		for _, d := range diags {
			if d["event"] == "spell_timer_click" && d["result"] == "repeat-ignored" {
				return true
			}
		}
		return false
	})

	// 超过 0.3 秒（同一次 Tab 3 秒后）再次左键应立即重新计时（restarted）
	clk.Advance(3 * time.Second)
	clickQPC2b, _ := clk.QPC()
	live.mu.Lock()
	live.stats.GameTime = 403.15
	live.mu.Unlock()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: clickQPC2b, TabQPC: clickQPC})
	waitSpellTimerCondition(t, 2*time.Second, "restarted click diagnostic", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		for _, d := range diags {
			if d["event"] == "spell_timer_click" && d["result"] == "restarted" {
				return true
			}
		}
		return false
	})

	// 4. 换行后头像核对：把第 0 行和第 1 行的画面对调，再点第 0 行图标，验证记到了原第 1 行的敌人身上
	shuffled := buildShuffledRowsView(t, fx, [5]int{1, 0, 2, 3, 4})
	capr.SetView(shuffled)
	clk.Advance(15 * time.Second)
	clickQPC3, _ := clk.QPC()
	live.mu.Lock()
	live.stats.GameTime = 418.0
	live.mu.Unlock()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: clickQPC3, TabQPC: clickQPC3})
	waitSpellTimerCondition(t, 2*time.Second, "row swap detected", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.layout.rows[0] != row0Enemy
	})

	// 5. 松开 Tab：立刻隐藏浮层
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "overlay hidden on tab up", func() bool {
		vis, _, _, _, _ := ov.SnapshotState()
		return !vis
	})

	// 6. 再开 Tab（有记录）但画面换成没开面板的 closedView：先显示，30/80/160ms 三次确认全部失败后隐藏并要求重校准
	capr.SetView(closedView)
	capBefore := capr.CallCount()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: clickQPC3})
	waitSpellTimerCondition(t, 2*time.Second, "notch confirm 3x fail hides overlay and clears calibrated", func() bool {
		sess.mu.Lock()
		cal := sess.calibrated
		sess.mu.Unlock()
		vis, _, _, _, _ := ov.SnapshotState()
		return !cal && !vis && capr.CallCount() >= capBefore+3
	})

	// 7. 右键取消记录（恢复校准与原图后点右键）
	capr.SetView(openView)
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	time.Sleep(10 * time.Millisecond)
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: clickQPC3})
	waitSpellTimerCondition(t, 3*time.Second, "recalibrated", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.calibrated
	})
	inp.Send(spellInputEvent{Kind: "click", Button: "right", X: clickX, Y: clickY, ClickQPC: clickQPC3, TabQPC: clickQPC3})
	waitSpellTimerCondition(t, 2*time.Second, "right click canceled", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		for _, d := range diags {
			if d["event"] == "spell_timer_click" && d["result"] == "canceled" {
				return true
			}
		}
		return false
	})

	// 8. 对局结束（离开阶段）：立刻释放窗口与截图器，并写出 summary 诊断
	mgr.HandlePhase("EndOfGame", nil)
	waitSpellTimerCondition(t, 2*time.Second, "session cleaned up on EndOfGame", func() bool {
		_, _, _, ovClosed, _ := ov.SnapshotState()
		capr.mu.Lock()
		cClosed := capr.closed
		capr.mu.Unlock()
		return ovClosed && cClosed
	})

	// 9. 验证诊断事件完整、locate 含 icons 与 residual、且绝对不包含玩家名 / 召唤师 ID
	diagMu.Lock()
	rawDiag, _ := json.Marshal(diags)
	diagStr := string(rawDiag)
	seenEvents := map[string]bool{}
	var locateOKDiag map[string]any
	for _, d := range diags {
		if ev, ok := d["event"].(string); ok {
			seenEvents[ev] = true
			if ev == "spell_timer_locate" && d["ok"] == true && locateOKDiag == nil {
				locateOKDiag = d
			}
		}
	}
	diagMu.Unlock()

	if locateOKDiag == nil {
		t.Fatalf("expected ok spell_timer_locate diagnostic")
	}
	if iconsVal, ok := locateOKDiag["icons"].(int); !ok || iconsVal <= 0 {
		t.Fatalf("spell_timer_locate missing valid icons count: %+v", locateOKDiag)
	}
	if _, ok := locateOKDiag["residual"].(float64); !ok {
		t.Fatalf("spell_timer_locate missing residual: %+v", locateOKDiag)
	}

	for _, must := range []string{"spell_timer_helper", "spell_timer_locate", "spell_timer_click", "spell_timer_ready", "spell_timer_summary"} {
		if !seenEvents[must] {
			t.Fatalf("missing diagnostic event %q in %v", must, seenEvents)
		}
	}
	for _, forbidden := range []string{"SecretPlayerName", "SecretSummonerID", "Enemy_"} {
		if strings.Contains(diagStr, forbidden) {
			t.Fatalf("diagnostic leaked player identity %q: %s", forbidden, diagStr)
		}
	}
}

func TestSpellTimerDiscardLateResponseAfterGameSwitch(t *testing.T) {
	clk := newFakeSpellTimerClock()
	releaseSlow := make(chan struct{})
	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 200.0},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
		onStatsAfterWait: func() {
			<-releaseSlow
		},
	}

	inp1 := newFakeSpellInputSource()
	inp2 := newFakeSpellInputSource()
	var startCount atomic.Int32

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 101, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			if startCount.Add(1) == 1 {
				return inp1, nil
			}
			return inp2, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
	})

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 4001, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "game 1 ready", func() bool {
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

	// 人工置 calibrated 触发一次正在飞行的点击
	mgr.mu.Lock()
	s1 := mgr.active
	mgr.mu.Unlock()
	s1.mu.Lock()
	s1.calibrated = true
	s1.layout = spellTimerLayout{panel: spellTimerPanel{cx: 960, line: 300, s: 1}, rows: [5]int{0, -1, -1, -1, -1}}
	s1.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	s1.mu.Unlock()

	ix, iy := spellTimerIconXY(s1.layout.panel, false, 0, 0)
	inp1.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ix + 10), Y: int(iy + 10), ClickQPC: 10_000_000, TabQPC: 10_000_000})
	waitSpellTimerCondition(t, 2*time.Second, "game 1 stats called", func() bool {
		live.mu.Lock()
		defer live.mu.Unlock()
		return live.statsCalls >= 1
	})

	// 切换到第 2 局，再放行第 1 局迟到的响应
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 4002, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	close(releaseSlow)
	waitSpellTimerCondition(t, 2*time.Second, "game 2 ready", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil || s.meta.GameID != 4002 {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil
	})
	time.Sleep(30 * time.Millisecond)

	mgr.mu.Lock()
	s2 := mgr.active
	mgr.mu.Unlock()
	s2.mu.Lock()
	s2Tracker := s2.tracker
	s2.mu.Unlock()
	if s2Tracker.HasAny() {
		t.Fatalf("late response from previous game must not pollute new game")
	}
	mgr.Stop("test-done")
}

func TestSpellTimerSettingsPersistenceAndAPI(t *testing.T) {
	store := &localStore{root: t.TempDir()}

	// 1. 旧文件没有 spellTimer 字段时按 false
	if err := writeLocalStoreFile(store, "ui-preferences.json", []byte(`{"schema":1,"values":{"lol-loot-theme":"dark"},"mayhemAssist":{"enabled":false}}`)); err != nil {
		t.Fatalf("seed legacy preferences: %v", err)
	}
	if store.spellTimerSettings().Enabled {
		t.Fatalf("expected spellTimer.enabled=false for legacy file")
	}

	// 2. 打开 spellTimer 后，保存其他偏好不得把 spellTimer.enabled 清掉，且 mayhemAssist 不变
	if err := store.setSpellTimerEnabled(true); err != nil {
		t.Fatalf("setSpellTimerEnabled(true): %v", err)
	}
	a := &app{storage: store}
	body := bytes.NewBufferString(`{"mode":"update","values":{"lol-loot-theme":"light"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/ui-preferences", body)
	rec := httptest.NewRecorder()
	a.handleUIPreferences(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/ui-preferences status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !store.spellTimerSettings().Enabled {
		t.Fatalf("saving other UI preferences cleared spellTimer.enabled")
	}
	if store.mayhemAssistSettings().Enabled {
		t.Fatalf("mayhemAssist.enabled unexpectedly changed")
	}

	// 3. API 测试：declined 返回 200 + declined:true + enabled:false；对局中拒绝；并发只弹一次
	var installCalls atomic.Int32
	var stateMu sync.Mutex
	installGate := make(chan struct{})
	var installErr error
	var taskState spellInputTaskState = spellInputTaskMissing

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		QueryTaskState: func() spellInputTaskState {
			stateMu.Lock()
			defer stateMu.Unlock()
			return taskState
		},
		InstallTask: func(ctx context.Context) error {
			installCalls.Add(1)
			stateMu.Lock()
			gate := installGate
			err := installErr
			stateMu.Unlock()
			if gate != nil {
				<-gate
			}
			return err
		},
	})
	a.spellTimer = mgr

	// 3a. 用户点「否」
	close(installGate)
	stateMu.Lock()
	installGate = nil
	installErr = errSpellInputDeclined
	stateMu.Unlock()
	rec = httptest.NewRecorder()
	a.handleSpellTimerEnabled(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/enabled", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("declined status=%d, want 200", rec.Code)
	}
	var resp spellTimerStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Enabled || !resp.Declined {
		t.Fatalf("expected enabled=false, declined=true, got %+v", resp)
	}

	// 3b. 对局中拒绝弹确认，返回「对局结束后再打开」
	mgr.HandlePhase("InProgress", nil)
	rec = httptest.NewRecorder()
	a.handleSpellTimerEnabled(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/enabled", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "对局结束后再打开") {
		t.Fatalf("expected 409 对局结束后再打开, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	a.handleSpellTimerConfirm(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/confirm", nil))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "对局结束后再打开") {
		t.Fatalf("confirm in game expected 409 对局结束后再打开, got %d %s", rec.Code, rec.Body.String())
	}

	// 3c. 离开对局后并发点击只弹一次确认
	mgr.HandlePhase("Lobby", nil)
	installCalls.Store(0)
	gate2 := make(chan struct{})
	stateMu.Lock()
	installErr = nil
	installGate = gate2
	stateMu.Unlock()
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRecorder()
			a.handleSpellTimerEnabled(r, httptest.NewRequest(http.MethodPost, "/api/spell-timer/enabled", bytes.NewBufferString(`{"enabled":true}`)))
			stateMu.Lock()
			codes[idx] = r.Code
			stateMu.Unlock()
		}(i)
	}
	waitSpellTimerCondition(t, 2*time.Second, "first install started", func() bool {
		return installCalls.Load() == 1
	})
	time.Sleep(20 * time.Millisecond)
	stateMu.Lock()
	taskState = spellInputTaskReady
	stateMu.Unlock()
	close(gate2)
	wg.Wait()
	if installCalls.Load() != 1 {
		t.Fatalf("concurrent enable calls must only prompt once, got %d", installCalls.Load())
	}

	// 3d. 外服客户端打开不需要助手，也不弹确认
	mgr.SetEnabledFlag(false)
	stateMu.Lock()
	taskState = spellInputTaskMissing
	stateMu.Unlock()
	mgr.SetClientContext(true, true)
	installCalls.Store(0)
	rec = httptest.NewRecorder()
	a.handleSpellTimerEnabled(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/enabled", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusOK || installCalls.Load() != 0 {
		t.Fatalf("foreign client should enable without helper install: code=%d installs=%d", rec.Code, installCalls.Load())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Enabled || resp.State != "ready" {
		t.Fatalf("foreign client status = %+v", resp)
	}
}

// TestSpellTimerRuntimeUnsupportedRawSpellDiagnostic 验证 result=unsupported 时诊断携带按字符截断到 60 字符的 raw_spell。
func TestSpellTimerRuntimeUnsupportedRawSpellDiagnostic(t *testing.T) {
	// 1. 单元测试截断辅助函数：ASCII 与多字节 UTF-8 均按字符（rune）截断
	longASCII := strings.Repeat("A", 80)
	if got := truncateSpellTimerRawSpell(longASCII, 60); len([]rune(got)) != 60 || got != strings.Repeat("A", 60) {
		t.Fatalf("ASCII 截断错误：len=%d got=%q", len([]rune(got)), got)
	}
	longUTF8 := strings.Repeat("闪现未知技能名", 12) // 84 个汉字
	gotUTF8 := truncateSpellTimerRawSpell(longUTF8, 60)
	if len([]rune(gotUTF8)) != 60 {
		t.Fatalf("UTF-8 按字符截断长度错误：got=%d want=60", len([]rune(gotUTF8)))
	}
	if !strings.HasPrefix(longUTF8, gotUTF8) {
		t.Fatalf("UTF-8 截断内容不匹配：got=%q", gotUTF8)
	}

	// 2. 端到端验证 processHitClick 遇到 unsupported 技能时写出截断后的 raw_spell
	var diagMu sync.Mutex
	var diags []map[string]any
	clk := newFakeSpellTimerClock()
	rawLong := "GeneratedTip_SummonerSpell_UnknownCustomSpell_" + strings.Repeat("海", 30)
	wantTrunc := truncateSpellTimerRawSpell(rawLong, 60)

	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 300.0, GameMode: "CLASSIC", MapNumber: 11},
		players: []spellTimerLivePlayer{
			{Team: "ORDER", ChampionKey: "Ezreal", SummonerName: "Self#0001"},
			{Team: "CHAOS", ChampionKey: "Lux", Level: 9, RawSpells: [2]string{rawLong, "SummonerFlash"}},
		},
	}
	tracker := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Lux", Level: 9, Spells: [2]string{"", "SummonerFlash"}},
	})
	sess := &spellTimerSession{
		ctx: context.Background(),
		deps: spellTimerRuntimeDeps{
			LiveClient:       live,
			QPC:              clk.QPC,
			Now:              time.Now,
			ClickAPITimeout:  time.Second,
			RunLowPriority:   func(fn func()) { fn() },
			RecordDiagnostic: func(ev map[string]any) { diagMu.Lock(); diags = append(diags, ev); diagMu.Unlock() },
		},
		qpcFreq:          1_000_000,
		selfTeam:         "ORDER",
		enemies:          []spellTimerLivePlayer{{Team: "CHAOS", ChampionKey: "Lux", Level: 9, RawSpells: [2]string{rawLong, "SummonerFlash"}}},
		enemyChampionIDs: []int64{99},
		tracker:          tracker,
		layout:           spellTimerLayout{panel: spellTimerPanel{cx: 960, line: 300, s: 1.0}, rows: [5]int{0, -1, -1, -1, -1}},
	}

	clickQPC, _ := clk.QPC()
	sess.processHitClick(
		spellInputEvent{Kind: "click", Button: "left", ClickQPC: clickQPC, TabQPC: clickQPC},
		sess.layout,
		MayhemWindowRect{W: 1920, H: 1080},
		0, 0,
	)

	diagMu.Lock()
	defer diagMu.Unlock()
	var found map[string]any
	for _, d := range diags {
		if d["event"] == "spell_timer_click" && d["result"] == "unsupported" {
			found = d
			break
		}
	}
	if found == nil {
		t.Fatalf("未收到 unsupported 诊断：%+v", diags)
	}
	gotRaw, ok := found["raw_spell"].(string)
	if !ok || gotRaw != wantTrunc || len([]rune(gotRaw)) != 60 {
		t.Fatalf("raw_spell 诊断字段不对：got=%q (runes=%d) want=%q", gotRaw, len([]rune(gotRaw)), wantTrunc)
	}
}

// 辅助：确保测试图像背景透明/非空 helper（供后续扩展）
var _ = draw.Src
var _ = color.RGBA{}
