package main

import (
	"context"
	"encoding/json"
	"image"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSpellTimerReworkScreenToClientNonZeroAndNegativeOrigin 验证非零与副屏负坐标原点及窗口移动后的点击命中与浮层位置。
func TestSpellTimerReworkScreenToClientNonZeroAndNegativeOrigin(t *testing.T) {
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 300.0},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
	}
	// 副屏负坐标原点 (-1920, -120)
	capr := &fakeSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			Foreground: true,
			HWND:       401,
			ClientRect: MayhemWindowRect{X: -1920, Y: -120, W: 1920, H: 1080},
		},
	}
	ov := &fakeSpellTimerOverlay{}
	inp := newFakeSpellInputSource()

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
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5001, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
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
	panel := spellTimerPanel{cx: 960, line: 300, s: 0.75}
	sess.mu.Lock()
	sess.calibrated = true
	sess.tabDown = true
	sess.layout = spellTimerLayout{panel: panel, left: false, rows: [5]int{0, -1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{X: -1920, Y: -120, W: 1920, H: 1080}
	sess.mu.Unlock()

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	// 1. 副屏负坐标点击命中
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: -1920 + int(math.Round(ix+10*panel.s)), Y: -120 + int(math.Round(iy+10*panel.s)),
		ClickQPC: qpc, TabQPC: qpc,
	})
	waitSpellTimerCondition(t, 2*time.Second, "negative origin click recorded", func() bool {
		vis, _, _, _, _ := ov.SnapshotState()
		return vis && sess.tracker.HasAny()
	})
	ov.mu.Lock()
	origin1 := ov.lastOrigin
	ov.mu.Unlock()
	if origin1 != image.Pt(-1920, -120) {
		t.Fatalf("negative origin overlay got %v, want (-1920,-120)", origin1)
	}

	// 2. 窗口移动到非零正坐标 (240, 90)，右键点击新屏幕坐标应成功取消
	capr.mu.Lock()
	capr.winInfo.ClientRect = MayhemWindowRect{X: 240, Y: 90, W: 1920, H: 1080}
	capr.mu.Unlock()
	clk.Advance(2 * time.Second)
	qpc2, _ := clk.QPC()
	inp.Send(spellInputEvent{
		Kind: "click", Button: "right",
		X: 240 + int(math.Round(ix+10*panel.s)), Y: 90 + int(math.Round(iy+10*panel.s)),
		ClickQPC: qpc2, TabQPC: qpc2,
	})
	waitSpellTimerCondition(t, 2*time.Second, "moved window right click canceled", func() bool {
		return !sess.tracker.HasAny()
	})
}

// TestSpellTimerReworkIgniteIconByIDAndMissingDiag 验证点燃（ID=14, SummonerIgnite.png）按 ID 精确找到，缺图标写诊断。
func TestSpellTimerReworkIgniteIconByIDAndMissingDiag(t *testing.T) {
	catalog := []spellTimerSpellCatalogEntry{
		{ID: 1, Name: "净化", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_boost.png"},
		{ID: 3, Name: "虚弱", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_exhaust.png"},
		{ID: 4, Name: "闪现", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_flash.png"},
		{ID: 6, Name: "幽灵疾步", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_haste.png"},
		{ID: 7, Name: "治疗术", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_heal.png"},
		{ID: 11, Name: "惩戒", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_smite.png"},
		{ID: 12, Name: "传送", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_teleport.png"},
		{ID: 14, Name: "引燃", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/SummonerIgnite.png"},
		{ID: 21, Name: "屏障", IconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/SummonerBarrier.png"},
	}

	gotIgnite, ok := resolveSpellTimerSpellIconPath(catalog, "SummonerDot")
	if !ok || gotIgnite != "/lol-game-data/assets/DATA/Spells/Icons2D/SummonerIgnite.png" {
		t.Fatalf("SummonerDot iconPath = (%q, %v), want SummonerIgnite.png", gotIgnite, ok)
	}
	for _, key := range []string{"SummonerBoost", "SummonerExhaust", "SummonerFlash", "SummonerHaste", "SummonerHeal", "SummonerSmite", "SummonerTeleport", "SummonerBarrier"} {
		if p, ok := resolveSpellTimerSpellIconPath(catalog, key); !ok || p == "" {
			t.Fatalf("expected icon path for %s", key)
		}
	}

	// 验证会话加载缺图标时只写一次 spell_timer_icon_missing 诊断
	var diagMu sync.Mutex
	var missingCount int
	s := &spellTimerSession{
		deps: spellTimerRuntimeDeps{
			LoadSpellIcon: func(string) (*MayhemPixelView, bool) { return nil, false },
			RecordDiagnostic: func(ev map[string]any) {
				if ev["event"] == "spell_timer_icon_missing" && ev["spell"] == "SummonerDot" {
					diagMu.Lock()
					missingCount++
					diagMu.Unlock()
				}
			},
		},
	}
	s.prepareEnemyAssets([]spellTimerLivePlayer{
		{ChampionKey: "Lux", RawSpells: [2]string{"SummonerDot", "SummonerFlash"}, Spells: [2]string{"SummonerDot", "SummonerFlash"}},
		{ChampionKey: "Ahri", RawSpells: [2]string{"SummonerDot", "SummonerFlash"}, Spells: [2]string{"SummonerDot", "SummonerFlash"}},
	})
	diagMu.Lock()
	got := missingCount
	diagMu.Unlock()
	if got != 1 {
		t.Fatalf("expected spell_timer_icon_missing diagnostic once for SummonerDot, got %d", got)
	}
}

// TestSpellTimerReworkWaitValidHWNDThenStart 验证游戏窗口句柄先为 0 后有效时等待有效句柄再启动按键源。
func TestSpellTimerReworkWaitValidHWNDThenStart(t *testing.T) {
	var probeCount atomic.Int32
	var startHWND atomic.Uintptr
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
	}
	capr := &callbackCapturer{
		probeFn: func() (spellTimerWindowInfo, bool) {
			if probeCount.Add(1) <= 2 {
				return spellTimerWindowInfo{Found: true, HWND: 0}, true
			}
			return spellTimerWindowInfo{Found: true, HWND: 777, PID: 1234, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}, true
		},
	}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		Now:         clk.Now,
		QPC:         clk.QPC,
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			startHWND.Store(o.GameHWND)
			return inp, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5002, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "StartInput called with valid HWND", func() bool {
		return startHWND.Load() == 777
	})
	if probeCount.Load() < 3 {
		t.Fatalf("expected at least 3 probes before valid HWND, got %d", probeCount.Load())
	}
}

type callbackCapturer struct {
	probeFn   func() (spellTimerWindowInfo, bool)
	captureFn func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool)
}

func (c *callbackCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	if c.probeFn != nil {
		return c.probeFn()
	}
	return spellTimerWindowInfo{}, false
}

func (c *callbackCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	if c.captureFn != nil {
		return c.captureFn(rect)
	}
	return MayhemPixelView{}, MayhemWindowRect{}, false
}

func (c *callbackCapturer) Close() {}

// TestSpellTimerReworkRestartExceededCanRestartAfterCooldown 验证重启超限退出后 m.active 置空，冷却后同局可重开。
func TestSpellTimerReworkRestartExceededCanRestartAfterCooldown(t *testing.T) {
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
	}
	var startCalls atomic.Int32
	var stayOpen atomic.Bool

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 501, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			startCalls.Add(1)
			src := newFakeSpellInputSource()
			if !stayOpen.Load() {
				// 立即模拟助手意外断开
				src.Send(spellInputEvent{Kind: "closed"})
			}
			return src, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RestartCooldown:         5 * time.Second,
		HelperRestartBackoffs:   []time.Duration{2 * time.Millisecond, 2 * time.Millisecond, 2 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	meta := &spellTimerSessionMeta{GameID: 5003, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}}
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", meta)

	// 1 次首次 + 2 次重启 = 3 次，随后退出并置空 m.active
	waitSpellTimerCondition(t, 2*time.Second, "session exited after max restarts and active cleared", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return startCalls.Load() == 3 && mgr.active == nil
	})

	// 冷却期内同局不应立刻重开
	stayOpen.Store(true)
	mgr.HandlePhase("InProgress", meta)
	time.Sleep(20 * time.Millisecond)
	if startCalls.Load() != 3 {
		t.Fatalf("expected restart blocked during cooldown, got startCalls=%d", startCalls.Load())
	}

	// 推进虚拟时钟超过冷却期，同一局应可重新开始
	clk.Advance(6 * time.Second)
	mgr.HandlePhase("InProgress", meta)
	waitSpellTimerCondition(t, 2*time.Second, "same game restarted after cooldown", func() bool {
		return startCalls.Load() == 4
	})
}

// TestSpellTimerReworkLeftThenRightOrderedStress 验证左键后立即右键在慢响应乱序压力下结果始终正确（最终取消）。
func TestSpellTimerReworkLeftThenRightOrderedStress(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var statsReqNum atomic.Int32
	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 250.0},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
		onStatsAfterWait: func() {
			// 奇数次（左键）故意慢 10ms，偶数次（右键）立即返回；单队列保证左键先提交、右键后取消
			if statsReqNum.Add(1)%2 == 1 {
				time.Sleep(10 * time.Millisecond)
			}
		},
	}
	capr := &fakeSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{Found: true, HWND: 601, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
	}
	ov := &fakeSpellTimerOverlay{}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		Now:         clk.Now,
		QPC:         clk.QPC,
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return ov },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5004, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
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
	panel := spellTimerPanel{cx: 960, line: 300, s: 1.0}
	sess.mu.Lock()
	sess.calibrated = true
	sess.tabDown = true
	sess.layout = spellTimerLayout{panel: panel, left: false, rows: [5]int{0, -1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess.mu.Unlock()

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	cx, cy := int(math.Round(ix+10)), int(math.Round(iy+10))

	const rounds = 10
	for i := 0; i < rounds; i++ {
		qpc1, _ := clk.QPC()
		inp.Send(spellInputEvent{Kind: "click", Button: "left", X: cx, Y: cy, ClickQPC: qpc1, TabQPC: qpc1})
		clk.Advance(200 * time.Millisecond)
		qpc2, _ := clk.QPC()
		inp.Send(spellInputEvent{Kind: "click", Button: "right", X: cx, Y: cy, ClickQPC: qpc2, TabQPC: qpc1})
		clk.Advance(1 * time.Second)
	}

	waitSpellTimerCondition(t, 4*time.Second, "all 20 clicks processed", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.clickRecorded == rounds && sess.clickCanceled == rounds
	})
	if sess.tracker.HasAny() {
		t.Fatalf("expected tracker empty after %d left+right pairs, still has records", rounds)
	}
}

// TestSpellTimerReworkActivePlayerNameFallbackBootsUpdate 验证 activeplayername 兜底拿到 selfTeam 后，后续鞋子仍持续更新。
func TestSpellTimerReworkActivePlayerNameFallbackBootsUpdate(t *testing.T) {
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats:      spellTimerGameStats{GameTime: 300.0},
		activeName: "ActualInGameName#CN1",
		players: []spellTimerLivePlayer{
			{RiotID: "ActualInGameName#CN1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "EnemyLux#CN1", Team: "CHAOS", ChampionKey: "Lux", Level: 6, Items: []int{}, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
	}
	capr := &fakeSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{Found: true, HWND: 701, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
	}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		Now:         clk.Now,
		QPC:         clk.QPC,
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	// LCU 名字故意不匹配，强制走 activeplayername 兜底
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5005, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"MismatchedLCU#CN1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session ready via activeplayername", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil && s.input != nil && s.selfTeam == "ORDER"
	})

	mgr.mu.Lock()
	sess := mgr.active
	mgr.mu.Unlock()
	panel := spellTimerPanel{cx: 960, line: 300, s: 1.0}
	sess.mu.Lock()
	sess.calibrated = true
	sess.tabDown = true
	sess.layout = spellTimerLayout{panel: panel, left: false, rows: [5]int{0, -1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess.mu.Unlock()

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ix + 10), Y: int(iy + 10), ClickQPC: qpc, TabQPC: qpc})
	waitSpellTimerCondition(t, 2*time.Second, "flash recorded", func() bool {
		return sess.tracker.HasAny()
	})
	beforeSnap := sess.tracker.Snapshot(300.0)[0].Spells[0]

	// 敌方冷却途中买了明朗之靴 3158：正在走的闪现最早和最晚时间都不变
	live.mu.Lock()
	live.players[1].Items = []int{3158}
	live.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	midSnap := sess.tracker.Snapshot(300.0)[0].Spells[0]
	spellTimerNear(t, "冷却途中买鞋 Earliest 不变", midSnap.Earliest, beforeSnap.Earliest)
	spellTimerNear(t, "冷却途中买鞋 Latest 不变", midSnap.Latest, beforeSnap.Latest)

	// 买鞋后再次点击（通过缓存的 selfTeam 同步 playerlist）：新放技能按 3158 急速计算
	live.mu.Lock()
	live.stats.GameTime = 350.0
	live.mu.Unlock()
	clk.Advance(50 * time.Second)
	qpc2, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ix + 10), Y: int(iy + 10), ClickQPC: qpc2, TabQPC: qpc2})
	waitSpellTimerCondition(t, 2*time.Second, "flash restarted with boots haste", func() bool {
		snaps := sess.tracker.Snapshot(350.0)
		return len(snaps) > 0 && len(snaps[0].Spells) > 0 && snaps[0].Spells[0].Haste == 10
	})
}

// TestSpellTimerReworkPhaseEpochDiscardsStaleAsync 验证单调阶段代次丢弃过期的异步 InProgress 回调。
func TestSpellTimerReworkPhaseEpochDiscardsStaleAsync(t *testing.T) {
	var started atomic.Int32
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		LiveClient: &fakeSpellTimerLiveClient{
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
			},
		},
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 801, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			started.Add(1)
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
	})
	mgr.SetEnabledFlag(true)

	// 模拟 InProgress 拿到 epoch1 后，在异步 session 返回前收到了 EndOfGame
	epoch1 := mgr.NextPhaseEpoch()
	epoch2 := mgr.NextPhaseEpoch()
	mgr.HandlePhaseWithEpoch(epoch2, "EndOfGame", nil)

	// 迟到的 epoch1 回调必须被丢弃
	mgr.HandlePhaseWithEpoch(epoch1, "InProgress", &spellTimerSessionMeta{GameID: 5006, QueueID: 420, MapID: 11, GameMode: "CLASSIC"})
	time.Sleep(25 * time.Millisecond)

	if mgr.CurrentPhase() != "EndOfGame" {
		t.Fatalf("stale epoch overwrote phase to %q", mgr.CurrentPhase())
	}
	if started.Load() != 0 {
		t.Fatalf("stale epoch must not start session, got %d starts", started.Load())
	}
}

// TestSpellTimerReworkFirstLocateRetryAndPendingClick 验证首次按 Tab 前两次定位失败、第三次成功，且暂存点击被补判、只计 1 次尝试。
func TestSpellTimerReworkFirstLocateRetryAndPendingClick(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[0]
	openView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	closedView := loadSpellTimerView(t, "closed-01-before.jpg", image.Pt(0, 0))
	clk := newFakeSpellTimerClock()

	enemies := []spellTimerLivePlayer{{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"}}
	for _, e := range fx.Rows {
		s0, _ := canonicalSpellTimerKey(e.Spells[0])
		s1, _ := canonicalSpellTimerKey(e.Spells[1])
		enemies = append(enemies, spellTimerLivePlayer{
			RiotID: "E_" + e.Champion + "#KR1", Team: "CHAOS", ChampionKey: e.Champion, Level: 9,
			RawSpells: [2]string{e.Spells[0], e.Spells[1]}, Spells: [2]string{s0, s1},
		})
	}
	clientW := openView.Bounds.Max.X + 200
	if clientW < 2560 {
		clientW = 2560
	}
	const ox, oy = 120, 60
	clientRC := MayhemWindowRect{X: ox, Y: oy, W: clientW, H: fx.ClientHeight}

	var capCalls atomic.Int32
	capr := &callbackCapturer{
		probeFn: func() (spellTimerWindowInfo, bool) {
			return spellTimerWindowInfo{Found: true, Foreground: true, HWND: 901, ClientRect: clientRC}, true
		},
		captureFn: func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
			if capCalls.Add(1) <= 2 {
				return closedView, clientRC, true
			}
			return openView, clientRC, true
		},
	}
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameTime: 400.0},
		players: enemies,
		clock:   clk,
	}
	ov := &fakeSpellTimerOverlay{}
	inp := newFakeSpellInputSource()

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
			return newSpellTimerFace(resizeSpellTimer(v, image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy), spellTimerFaceN, spellTimerLuma)), true
		},
		LoadSpellIcon:           func(k string) (*MayhemPixelView, bool) { return icon(k), true },
		RunLowPriority:          func(fn func()) { fn() },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		InitialLocateDelays:     []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond, 90 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5007, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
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

	// 按下 Tab，并在前两次失败期间（尚未 calibrated）就点下第 0 行第 0 个技能
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc})
	waitSpellTimerCondition(t, 2*time.Second, "first failed attempt ran", func() bool {
		return capCalls.Load() >= 1
	})
	expPanel := spellTimerPanel{cx: fx.Expect.Cx, line: fx.Expect.Line, s: fx.Expect.Scale}
	ix, iy := spellTimerIconXY(expPanel, false, 0, 0)
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: ox + int(math.Round(ix+10*expPanel.s)), Y: oy + int(math.Round(iy+10*expPanel.s)),
		ClickQPC: qpc, TabQPC: qpc,
	})

	// 等待第三次成功定位并补判暂存点击
	waitSpellTimerCondition(t, 3*time.Second, "calibrated on 3rd try and pending click recorded", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		cal := s.calibrated
		rec := s.clickRecorded
		s.mu.Unlock()
		return cal && rec == 1
	})

	mgr.mu.Lock()
	s := mgr.active
	mgr.mu.Unlock()
	s.mu.Lock()
	attempts := s.locateAttempts
	s.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("expected single Tab hold to count as 1 locate attempt, got %d", attempts)
	}
}

// TestSpellTimerReworkRelocateWhenTabReleasedAndRepressedDuringLocate 验证定位中松开再按 Tab，旧轮退出后自动续接新 seq 完成定位。
func TestSpellTimerReworkRelocateWhenTabReleasedAndRepressedDuringLocate(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[0]
	openView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	clk := newFakeSpellTimerClock()

	enemies := []spellTimerLivePlayer{{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"}}
	for _, e := range fx.Rows {
		s0, _ := canonicalSpellTimerKey(e.Spells[0])
		s1, _ := canonicalSpellTimerKey(e.Spells[1])
		enemies = append(enemies, spellTimerLivePlayer{
			RiotID: "E_" + e.Champion + "#KR1", Team: "CHAOS", ChampionKey: e.Champion, Level: 9,
			RawSpells: [2]string{e.Spells[0], e.Spells[1]}, Spells: [2]string{s0, s1},
		})
	}
	clientW := openView.Bounds.Max.X + 200
	if clientW < 2560 {
		clientW = 2560
	}
	clientRC := MayhemWindowRect{X: 50, Y: 50, W: clientW, H: fx.ClientHeight}

	firstCapEntered := make(chan struct{})
	releaseFirstCap := make(chan struct{})
	var capCalls atomic.Int32
	capr := &callbackCapturer{
		probeFn: func() (spellTimerWindowInfo, bool) {
			return spellTimerWindowInfo{Found: true, Foreground: true, HWND: 902, ClientRect: clientRC}, true
		},
		captureFn: func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
			if capCalls.Add(1) == 1 {
				close(firstCapEntered)
				<-releaseFirstCap
			}
			return openView, clientRC, true
		},
	}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: &fakeSpellTimerLiveClient{players: enemies},
		NewCapturer: func() spellTimerCapturer {
			return capr
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LoadChampionFace: func(championKey string, _ int64) ([]float32, bool) {
			v := loadSpellTimerView(t, "champion-"+championKey+".png", image.Point{})
			b := v.Bounds
			dx, dy := int(math.Round(float64(b.Dx())*0.05)), int(math.Round(float64(b.Dy())*0.05))
			return newSpellTimerFace(resizeSpellTimer(v, image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy), spellTimerFaceN, spellTimerLuma)), true
		},
		LoadSpellIcon:           func(k string) (*MayhemPixelView, bool) { return icon(k), true },
		RunLowPriority:          func(fn func()) { fn() },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		InitialLocateDelays:     []time.Duration{0, 10 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 5008, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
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

	// 1. 第一次按 Tab 并卡在首次截图里
	inp.Send(spellInputEvent{Kind: "tab", Down: true})
	<-firstCapEntered

	// 2. 定位期间松开 Tab 又重新按住 Tab
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "new tabSeq observed", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tabDown && s.tabSeq >= 3
	})

	// 3. 放行旧截图：旧轮因 seq 过期放弃，但必须自动续接新 seq 完成定位
	close(releaseFirstCap)
	waitSpellTimerCondition(t, 3*time.Second, "re-pressed tab calibrated", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calibrated
	})
}

// TestSpellTimerReworkConcurrentHideShowEndsHidden 验证 Hide/Show 并发竞争下 Tab 松开后最终一定处于隐藏状态。
func TestSpellTimerReworkConcurrentHideShowEndsHidden(t *testing.T) {
	ov := &fakeSpellTimerOverlay{}
	tracker := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Lux", Level: 9, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
	})
	tracker.Record(0, "SummonerFlash", 100, 100, 1000)

	s := &spellTimerSession{
		deps:           spellTimerRuntimeDeps{QPC: func() (int64, int64) { return 10_000_000, 1_000_000 }},
		overlay:        ov,
		rasterizer:     spellTimerFakeRasterizer{},
		tracker:        tracker,
		calibrated:     true,
		tabDown:        true,
		lastClientRect: MayhemWindowRect{X: 100, Y: 50, W: 1920, H: 1080},
		layout:         spellTimerLayout{panel: spellTimerPanel{cx: 960, line: 300, s: 1.0}, rows: [5]int{0, -1, -1, -1, -1}},
		baseGameTime:   100,
		baseQPC:        10_000_000,
		qpcFreq:        1_000_000,
		hasBaseTime:    true,
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				s.renderAndShowOverlay()
			}
		}()
	}
	time.Sleep(2 * time.Millisecond)
	s.onTabUp()
	wg.Wait()

	vis, _, _, _, _ := ov.SnapshotState()
	s.mu.Lock()
	ovFlag := s.overlayVisible
	s.mu.Unlock()
	if vis || ovFlag {
		t.Fatalf("overlay remained visible after TabUp under concurrent Show: vis=%v flag=%v", vis, ovFlag)
	}
}

// TestSpellTimerReworkColdCatalogCosmicLookupAndNoLeak 验证英雄目录未热身时仍能通过原始 championId + obfuscatedPuuid 命中缓存且不进诊断。
func TestSpellTimerReworkColdCatalogCosmicLookupAndNoLeak(t *testing.T) {
	var mu sync.Mutex
	var seenRefs []string
	var diags []map[string]any
	tracker := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Lux", Level: 6, RuneTrees: [2]int{8200, 8300}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
	})
	s := &spellTimerSession{
		ctx:     context.Background(),
		tracker: tracker,
		meta: spellTimerSessionMeta{
			Elevated: true,
			// 模拟冷启动时 EnemyChampionIDs 为空，但 EnemyRosterMeta 保留了原始 championId 和 obfuscatedPuuid
			EnemyChampionIDs: map[string]int64{},
			EnemyPlayerRefs:  map[string][]string{},
			EnemyRosterMeta: []spellTimerEnemyRef{
				{ChampionID: 99, PlayerRefs: []string{"obf-secret-puuid-99"}},
			},
		},
		deps: spellTimerRuntimeDeps{
			LookupChampionID: func(key string) int64 {
				if strings.EqualFold(key, "Lux") {
					return 99
				}
				return 0
			},
			LookupCachedCosmic: func(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
				mu.Lock()
				seenRefs = append([]string(nil), playerRefs...)
				mu.Unlock()
				if championID == 99 && len(playerRefs) == 1 && playerRefs[0] == "obf-secret-puuid-99" {
					return spellTimerCosmicYes, "history"
				}
				return spellTimerCosmicUnknown, ""
			},
			RecordDiagnostic: func(ev map[string]any) {
				mu.Lock()
				diags = append(diags, ev)
				mu.Unlock()
			},
		},
	}

	s.resolveInitialCosmic([]spellTimerLivePlayer{
		{ChampionKey: "Lux", PrimaryRuneTree: 8200, SecondaryTree: 8300},
	})
	tracker.Record(0, "SummonerFlash", 100, 100, 1000)
	views := tracker.Snapshot(100)
	mu.Lock()
	gotRefs := append([]string(nil), seenRefs...)
	raw, _ := json.Marshal(diags)
	mu.Unlock()
	if len(views) != 1 || views[0].Cosmic != spellTimerCosmicYes || views[0].CosmicSource != "history" {
		t.Fatalf("expected cosmic=yes/history via EnemyRosterMeta fallback, got %+v (refs=%v)", views, gotRefs)
	}
	if strings.Contains(string(raw), "obf-secret-puuid-99") {
		t.Fatalf("obfuscatedPuuid leaked into diagnostics")
	}
}
