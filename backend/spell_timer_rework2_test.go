package main

import (
	"bytes"
	"context"
	"image"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newSpellTimerTestLCUServer(t *testing.T, region string, gameID int64, onReq func(path string)) (*httptest.Server, *LCUClient) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/riotclient/region-locale":
			_, _ = w.Write([]byte(`{"region":"` + region + `"}`))
		case "/lol-rso-auth/v1/authorization/userinfo":
			_, _ = w.Write([]byte(`{}`))
		case "/lol-login/v1/session":
			_, _ = w.Write([]byte(`{}`))
		case "/lol-gameflow/v1/session":
			_, _ = w.Write([]byte(`{"gameData":{"gameId":` + formatInt64(gameID) + `,"queue":{"id":420,"mapId":11,"gameMode":"CLASSIC"},"teamOne":[{"championId":103,"puuid":"self-puuid"}],"teamTwo":[{"championId":99,"puuid":"enemy-puuid"}]},"map":{"id":11,"gameMode":"CLASSIC"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}
	return srv, client
}

// TestSpellTimerRework2NoLCURequestsOutsideActivePhaseOrDisabled 验证：
// 1) ChampSelect 等非活动阶段，开关开和关都是 0 个 LCU 请求；
// 2) InProgress 阶段开关关是 0 个 LCU 请求；
// 3) 开关开 + InProgress 会判断区服并读 session。
func TestSpellTimerRework2NoLCURequestsOutsideActivePhaseOrDisabled(t *testing.T) {
	var reqCount atomic.Int32
	var sessionHits atomic.Int32
	var regionHits atomic.Int32
	_, client := newSpellTimerTestLCUServer(t, "TENCENT", 7001, func(p string) {
		reqCount.Add(1)
		if p == "/lol-gameflow/v1/session" {
			sessionHits.Add(1)
		}
		if p == "/riotclient/region-locale" {
			regionHits.Add(1)
		}
	})

	a := &app{
		lcu:      client,
		summoner: Summoner{PUUID: "self-puuid", GameName: "Me", TagLine: "CN1"},
	}
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		LiveClient: &fakeSpellTimerLiveClient{
			players: []spellTimerLivePlayer{
				{RiotID: "Me#CN1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#CN1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			},
		},
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 1001, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	a.spellTimer = mgr
	defer mgr.Stop("test-done")

	// 1. 开关关闭：ChampSelect / Lobby / InProgress 均为 0 个 LCU 请求
	mgr.SetEnabledFlag(false)
	a.notifySpellTimerPhase(client, "Lobby")
	a.notifySpellTimerPhase(client, "ChampSelect")
	a.notifySpellTimerPhase(client, "InProgress")
	time.Sleep(30 * time.Millisecond)
	if got := reqCount.Load(); got != 0 {
		t.Fatalf("expected 0 LCU requests when disabled across phases, got %d", got)
	}

	// 2. 开关开启但处于非活动阶段（ChampSelect / Lobby / None）：仍为 0 个 LCU 请求
	mgr.SetEnabledFlag(true)
	a.notifySpellTimerPhase(client, "Lobby")
	a.notifySpellTimerPhase(client, "ChampSelect")
	a.notifySpellTimerPhase(client, "None")
	time.Sleep(30 * time.Millisecond)
	if got := reqCount.Load(); got != 0 {
		t.Fatalf("expected 0 LCU requests in non-active phases even when enabled, got %d", got)
	}

	// 3. 开关开启 + InProgress：判断区服并读取 session，启动会话
	a.notifySpellTimerPhase(client, "InProgress")
	waitSpellTimerCondition(t, 2*time.Second, "region & session queried and session started", func() bool {
		return regionHits.Load() >= 1 && sessionHits.Load() >= 1 && mgr.HasActiveSession()
	})
}

// TestSpellTimerRework2EnableMidGameStartsSingleSession 验证对局中途打开开关（外服、国服任务已就绪各一例）都能建立且只建立一个会话。
func TestSpellTimerRework2EnableMidGameStartsSingleSession(t *testing.T) {
	cases := []struct {
		name      string
		region    string
		taskState spellInputTaskState
		wantElev  bool
	}{
		{name: "foreign_client", region: "KR", taskState: spellInputTaskMissing, wantElev: false},
		{name: "tencent_task_ready", region: "TENCENT", taskState: spellInputTaskReady, wantElev: true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, client := newSpellTimerTestLCUServer(t, tc.region, int64(7100+i), nil)
			var startCalls atomic.Int32
			var lastElev atomic.Bool
			store := &localStore{root: t.TempDir()}

			a := &app{
				storage:  store,
				lcu:      client,
				summoner: Summoner{PUUID: "self-puuid", GameName: "Me", TagLine: "KR1"},
			}
			mgr := newSpellTimerManager(spellTimerRuntimeDeps{
				Supported: func() bool { return true },
				LiveClient: &fakeSpellTimerLiveClient{
					players: []spellTimerLivePlayer{
						{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
						{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
					},
				},
				NewCapturer: func() spellTimerCapturer {
					return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 1002, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
				},
				NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
				StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
					startCalls.Add(1)
					lastElev.Store(o.Elevated)
					return newFakeSpellInputSource(), nil
				},
				QueryTaskState:          func() spellInputTaskState { return tc.taskState },
				PlayerListRetryInterval: 5 * time.Millisecond,
				WindowProbeInterval:     5 * time.Millisecond,
			})
			a.spellTimer = mgr
			defer mgr.Stop("test-done")

			// 先在开关关闭时进入 InProgress（不查 session、不建会话）
			a.notifySpellTimerPhase(client, "InProgress")
			if mgr.HasActiveSession() {
				t.Fatalf("session must not start while disabled")
			}

			// 对局中途打开开关
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/spell-timer/enabled", bytes.NewBufferString(`{"enabled":true}`))
			a.handleSpellTimerEnabled(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("enable mid-game status=%d body=%s", rec.Code, rec.Body.String())
			}

			waitSpellTimerCondition(t, 2*time.Second, "single session started mid-game", func() bool {
				return startCalls.Load() == 1 && mgr.HasActiveSession()
			})
			time.Sleep(30 * time.Millisecond)
			if startCalls.Load() != 1 {
				t.Fatalf("expected exactly 1 session started, got %d", startCalls.Load())
			}
			if lastElev.Load() != tc.wantElev {
				t.Fatalf("elevated=%v, want %v", lastElev.Load(), tc.wantElev)
			}
		})
	}
}

// TestSpellTimerRework2LateRegionAfterDisconnectIgnored 验证断开后迟到的区服结果不会覆盖断开状态或改回已连接。
func TestSpellTimerRework2LateRegionAfterDisconnectIgnored(t *testing.T) {
	regionEntered := make(chan struct{})
	releaseRegion := make(chan struct{})
	var sessionHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/riotclient/region-locale":
			close(regionEntered)
			<-releaseRegion
			_, _ = w.Write([]byte(`{"region":"KR"}`))
		case "/lol-gameflow/v1/session":
			sessionHits.Add(1)
			_, _ = w.Write([]byte(`{"gameData":{"gameId":7200,"queue":{"id":420,"mapId":11,"gameMode":"CLASSIC"}},"map":{"id":11,"gameMode":"CLASSIC"}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	client := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}

	a := &app{lcu: client}
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:      func() bool { return true },
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
	})
	mgr.SetEnabledFlag(true)
	a.spellTimer = mgr

	// 触发 InProgress，阻塞在区服查询上
	a.notifySpellTimerPhase(client, "InProgress")
	<-regionEntered

	// 在区服查询返回前断开连接
	a.notifySpellTimerPhase(nil, "")
	close(releaseRegion)
	time.Sleep(40 * time.Millisecond)

	mgr.mu.Lock()
	connected := mgr.connected
	isForeign := mgr.isForeignClient
	phase := mgr.phase
	mgr.mu.Unlock()
	if connected || isForeign || phase != "" {
		t.Fatalf("late region result polluted disconnected state: connected=%v isForeign=%v phase=%q", connected, isForeign, phase)
	}
	if sessionHits.Load() != 0 {
		t.Fatalf("late region after disconnect must not query session, got %d", sessionHits.Load())
	}
}

type panicLiveClient struct {
	fakeSpellTimerLiveClient
	panicOnStats atomic.Bool
}

func (p *panicLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	if p.panicOnStats.Load() {
		panic("injected gamestats panic")
	}
	return p.fakeSpellTimerLiveClient.FetchGameStats(ctx)
}

// TestSpellTimerRework2ClickStatsPanicDoesNotRecord 验证点击请求协程 panic 恢复后绝不把零值 GameTime 当作有效 gamestats，
// 按 R346 P1「点了就算」安全降级为无对局时间（time_source="none"）相对计时，且会话不崩溃。
func TestSpellTimerRework2ClickStatsPanicDoesNotRecord(t *testing.T) {
	clk := newFakeSpellTimerClock()
	live := &panicLiveClient{
		fakeSpellTimerLiveClient: fakeSpellTimerLiveClient{
			stats: spellTimerGameStats{GameTime: 200.0},
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			},
			clock: clk,
		},
	}
	live.panicOnStats.Store(true)

	var diagMu sync.Mutex
	var clickRecordedNone int
	inp := newFakeSpellInputSource()
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 1003, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		RecordDiagnostic: func(ev map[string]any) {
			if ev["event"] == "spell_timer_click" && ev["result"] == "recorded" && ev["time_source"] == "none" {
				diagMu.Lock()
				clickRecordedNone++
				diagMu.Unlock()
			}
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 7301, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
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
	sess.layout = spellTimerLayout{panel: panel, rows: [5]int{0, -1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess.mu.Unlock()

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ix + 10), Y: int(iy + 10), ClickQPC: qpc, TabQPC: qpc})

	waitSpellTimerCondition(t, 2*time.Second, "panic click degraded to time_source=none", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		return clickRecordedNone == 1
	})
	snaps := sess.tracker.SnapshotAt(0, float64(qpc)/1_000_000)
	if len(snaps) != 1 || len(snaps[0].Spells) != 1 || !snaps[0].Spells[0].TimeUnknown {
		t.Fatalf("click stats panic must degrade to relative timer (TimeUnknown=true), got %+v", snaps)
	}
}

// TestSpellTimerRework2InitialLocatePanicResetsLocatingAndRetries 验证首次定位 panic 后 s.locating 复位，再次按 Tab 可成功定位。
func TestSpellTimerRework2InitialLocatePanicResetsLocatingAndRetries(t *testing.T) {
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
	clientRC := MayhemWindowRect{X: 40, Y: 20, W: clientW, H: fx.ClientHeight}

	var capCalls atomic.Int32
	capr := &callbackCapturer{
		probeFn: func() (spellTimerWindowInfo, bool) {
			return spellTimerWindowInfo{Found: true, Foreground: true, HWND: 1004, ClientRect: clientRC}, true
		},
		captureFn: func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
			if capCalls.Add(1) == 1 {
				panic("injected locate capture panic")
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
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 7302, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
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

	// 第 1 次按 Tab 触发 panic，等待 locating 自动复位为 false
	inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "locating reset after panic", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return capCalls.Load() >= 1 && !s.locating
	})

	// 第 2 次按 Tab 应能正常完成定位
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "second tab calibrated after previous panic", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calibrated
	})
}

// TestSpellTimerRework2RunAndClickWorkerPanicClearsActive 验证 run 或点击 worker 发生 panic 后会话能正常收尾、m.active 清空并进入冷却。
func TestSpellTimerRework2RunAndClickWorkerPanicClearsActive(t *testing.T) {
	// 1. session.run 内发生 panic（通过 NewCapturer 注入）
	clk := newFakeSpellTimerClock()
	mgr1 := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		Now:       clk.Now,
		QPC:       clk.QPC,
		LiveClient: &fakeSpellTimerLiveClient{
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
			},
		},
		NewCapturer: func() spellTimerCapturer {
			panic("injected run panic")
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		RestartCooldown:         5 * time.Second,
	})
	mgr1.SetEnabledFlag(true)
	mgr1.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 7303, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "active cleared after run panic", func() bool {
		mgr1.mu.Lock()
		defer mgr1.mu.Unlock()
		return mgr1.active == nil && !mgr1.cooldownUntil.IsZero()
	})

	// 2. click worker 内发生 panic（通过 ProbeWindow 注入）
	var panicOnProbe atomic.Bool
	inp := newFakeSpellInputSource()
	capr := &callbackCapturer{
		probeFn: func() (spellTimerWindowInfo, bool) {
			if panicOnProbe.Load() {
				panic("injected click worker panic")
			}
			return spellTimerWindowInfo{Found: true, HWND: 1005, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}, true
		},
	}
	mgr2 := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		Now:       clk.Now,
		QPC:       clk.QPC,
		LiveClient: &fakeSpellTimerLiveClient{
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			},
		},
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RestartCooldown:         5 * time.Second,
	})
	mgr2.SetEnabledFlag(true)
	mgr2.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 7304, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	waitSpellTimerCondition(t, 2*time.Second, "session2 ready", func() bool {
		mgr2.mu.Lock()
		s := mgr2.active
		mgr2.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil && s.input != nil
	})

	mgr2.mu.Lock()
	sess2 := mgr2.active
	mgr2.mu.Unlock()
	sess2.mu.Lock()
	sess2.calibrated = true
	sess2.layout = spellTimerLayout{panel: spellTimerPanel{cx: 960, line: 300, s: 1.0}, rows: [5]int{0, -1, -1, -1, -1}}
	sess2.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess2.mu.Unlock()

	panicOnProbe.Store(true)
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: 980, Y: 330, ClickQPC: 10_000_000, TabQPC: 10_000_000})

	waitSpellTimerCondition(t, 2*time.Second, "session exited and active cleared after click worker panic", func() bool {
		mgr2.mu.Lock()
		defer mgr2.mu.Unlock()
		return mgr2.active == nil && !mgr2.cooldownUntil.IsZero()
	})

	// 确认测试文件未使用 strings 外的冗余依赖
	_ = strings.TrimSpace("")
}
