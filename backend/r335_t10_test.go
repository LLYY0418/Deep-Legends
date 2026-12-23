package main

import (
	"context"
	"errors"
	"image"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR335T10RetryAfterStartFailedSucceeds 验证 start-failed 后定时重试成功（不被 RestartCooldown 挡住）并记录诊断。
func TestR335T10RetryAfterStartFailedSucceeds(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var startCalls atomic.Int32
	var diagMu sync.Mutex
	var diags []map[string]any

	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 120},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
	}

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9001, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			n := startCalls.Add(1)
			if n <= 2 {
				return nil, errors.New("helper start timeout")
			}
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		RecordDiagnostic: func(event map[string]any) {
			diagMu.Lock()
			diags = append(diags, event)
			diagMu.Unlock()
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RestartCooldown:         30 * time.Second, // 故意很大，验证定时重试不被冷却期挡住
		RetryIntervals:          []time.Duration{10 * time.Millisecond, 15 * time.Millisecond, 20 * time.Millisecond, 25 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 91001,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	})

	waitSpellTimerCondition(t, 2*time.Second, "retry succeeded on 3rd start attempt", func() bool {
		if startCalls.Load() < 3 {
			return false
		}
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.input != nil
	})

	// 检查诊断中记录了第 1 次失败、第 2 次成功
	waitSpellTimerCondition(t, 1*time.Second, "retry diagnostics recorded", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		var gotFailed1, gotStarted2 bool
		for _, ev := range diags {
			if ev["event"] != "spell_timer_retry" {
				continue
			}
			if ev["attempt"] == 1 && ev["reason"] == "start-failed" && ev["result"] == "failed" {
				gotFailed1 = true
			}
			if ev["attempt"] == 2 && ev["reason"] == "start-failed" && ev["result"] == "started" {
				gotStarted2 = true
			}
		}
		return gotFailed1 && gotStarted2
	})
}

// TestR335T10RetryAfterMaxRestartsPreservesTracker 验证 max-restarts-reached 后重试成功且已有计时与敌人编号完整保留。
func TestR335T10RetryAfterMaxRestartsPreservesTracker(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var startCalls atomic.Int32
	var firstInp *fakeSpellInputSource
	var inpMu sync.Mutex
	var reverseOrder atomic.Bool

	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 200},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", Level: 6, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			{RiotID: "E2#KR1", Team: "CHAOS", ChampionKey: "Vayne", Level: 6, RawSpells: [2]string{"SummonerFlash", "SummonerBarrier"}, Spells: [2]string{"SummonerFlash", "SummonerBarrier"}},
		},
		clock: clk,
	}

	wrappedLive := &r335T10OrderLiveClient{inner: live, reverseOrder: &reverseOrder}

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: wrappedLive,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9002, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			n := startCalls.Add(1)
			src := newFakeSpellInputSource()
			if n == 1 {
				inpMu.Lock()
				firstInp = src
				inpMu.Unlock()
				return src, nil
			}
			if n <= 3 {
				// 第 2、3 次（会话内 2 次重启）立即断开，触发 max-restarts-reached
				src.Send(spellInputEvent{Kind: "closed"})
				return src, nil
			}
			// 第 4 次（管理器定时重试的新会话）稳定运行
			return src, nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RestartCooldown:         30 * time.Second,
		HelperRestartBackoffs:   []time.Duration{2 * time.Millisecond, 2 * time.Millisecond},
		RetryIntervals:          []time.Duration{15 * time.Millisecond, 20 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 91002,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	})

	waitSpellTimerCondition(t, 2*time.Second, "initial session ready", func() bool {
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

	// 在旧会话中记录敌人 0（Lux）的闪现
	mgr.mu.Lock()
	oldSess := mgr.active
	mgr.mu.Unlock()
	if out := oldSess.tracker.Record(0, "SummonerFlash", 200, 200.5, 1000); out != spellTimerOutcomeRecorded {
		t.Fatalf("record flash on old session = %q", out)
	}
	oldSnap := oldSess.tracker.Snapshot(210)
	if len(oldSnap) != 1 || oldSnap[0].Champion != "Lux" {
		t.Fatalf("unexpected old snapshot: %+v", oldSnap)
	}

	// 故意调换 playerlist 顺序，再触发旧会话断开直至 max-restarts-reached
	reverseOrder.Store(true)
	inpMu.Lock()
	inp1 := firstInp
	inpMu.Unlock()
	inp1.Send(spellInputEvent{Kind: "closed"})

	// 等管理器定时重试启动新会话并连接成功
	waitSpellTimerCondition(t, 3*time.Second, "retried session active after max-restarts-reached", func() bool {
		if startCalls.Load() < 4 {
			return false
		}
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil || s == oldSess {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.input != nil && s.tracker != nil
	})

	mgr.mu.Lock()
	newSess := mgr.active
	mgr.mu.Unlock()
	newSnap := newSess.tracker.Snapshot(210)
	if len(newSnap) != 1 || newSnap[0].EnemyID != 0 || newSnap[0].Champion != "Lux" {
		t.Fatalf("expected preserved timer for enemy 0 (Lux), got %+v", newSnap)
	}
	spellTimerNear(t, "preserved Earliest", newSnap[0].Spells[0].Earliest, oldSnap[0].Spells[0].Earliest)
	spellTimerNear(t, "preserved Latest", newSnap[0].Spells[0].Latest, oldSnap[0].Spells[0].Latest)
}

type r335T10OrderLiveClient struct {
	inner        *fakeSpellTimerLiveClient
	reverseOrder *atomic.Bool
}

func (c *r335T10OrderLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	pl, err := c.inner.FetchPlayerList(ctx)
	if err != nil || !c.reverseOrder.Load() || len(pl) < 3 {
		return pl, err
	}
	out := append([]spellTimerLivePlayer(nil), pl...)
	out[1], out[2] = out[2], out[1]
	return out, nil
}

func (c *r335T10OrderLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	return c.inner.FetchGameStats(ctx)
}

func (c *r335T10OrderLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	return c.inner.FetchActivePlayerName(ctx)
}

// TestR335T10RetryAfterSessionMetaFailedSucceeds 验证 meta 读取失败后按节奏重读并最终启动会话。
func TestR335T10RetryAfterSessionMetaFailedSucceeds(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var fetchCalls atomic.Int32
	var startCalls atomic.Int32
	var diagMu sync.Mutex
	var diags []map[string]any

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		Now:       clk.Now,
		QPC:       clk.QPC,
		LiveClient: &fakeSpellTimerLiveClient{
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
			},
		},
		FetchSessionMeta: func(ctx context.Context) *spellTimerSessionMeta {
			if fetchCalls.Add(1) == 1 {
				return nil // 首次重读仍失败
			}
			return &spellTimerSessionMeta{
				GameID:                 91003,
				QueueID:                420,
				MapID:                  11,
				GameMode:               "CLASSIC",
				SelfIdentityCandidates: []string{"Me#KR1"},
			}
		},
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9003, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			startCalls.Add(1)
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		RecordDiagnostic: func(event map[string]any) {
			diagMu.Lock()
			diags = append(diags, event)
			diagMu.Unlock()
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RetryIntervals:          []time.Duration{10 * time.Millisecond, 15 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	// 首次阶段通知携带 nil meta（模拟 buildSpellTimerSessionMeta 读取失败）
	mgr.HandlePhase("InProgress", nil)

	waitSpellTimerCondition(t, 2*time.Second, "session started after meta retry", func() bool {
		return fetchCalls.Load() == 2 && startCalls.Load() == 1 && mgr.HasActiveSession()
	})

	diagMu.Lock()
	defer diagMu.Unlock()
	var gotFailed1, gotStarted2 bool
	for _, ev := range diags {
		if ev["event"] != "spell_timer_retry" {
			continue
		}
		if ev["attempt"] == 1 && ev["reason"] == "session-meta-failed" && ev["result"] == "failed" {
			gotFailed1 = true
		}
		if ev["attempt"] == 2 && ev["reason"] == "session-meta-failed" && ev["result"] == "started" {
			gotStarted2 = true
		}
	}
	if !gotFailed1 || !gotStarted2 {
		t.Fatalf("expected session-meta-failed attempt1=failed & attempt2=started, got %+v", diags)
	}
}

// TestR335T10NoRetryAndTimerCanceledOnStopConditions 验证 not-installed / 开关关闭 / 离开对局 / 换局 / 队列不允许时不重试且定时器取消。
func TestR335T10NoRetryAndTimerCanceledOnStopConditions(t *testing.T) {
	t.Run("not-installed不重试", func(t *testing.T) {
		var startCalls atomic.Int32
		var installCalls atomic.Int32
		mgr := newSpellTimerManager(spellTimerRuntimeDeps{
			Supported: func() bool { return true },
			LiveClient: &fakeSpellTimerLiveClient{
				players: []spellTimerLivePlayer{
					{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
					{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
				},
			},
			NewCapturer: func() spellTimerCapturer {
				return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9010, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
			},
			NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
			StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
				startCalls.Add(1)
				return nil, errSpellInputNotInstalled
			},
			InstallTask: func(ctx context.Context) error {
				installCalls.Add(1)
				return nil
			},
			QueryTaskState:          func() spellInputTaskState { return spellInputTaskMissing },
			PlayerListRetryInterval: 5 * time.Millisecond,
			WindowProbeInterval:     5 * time.Millisecond,
			RetryIntervals:          []time.Duration{10 * time.Millisecond},
		})
		defer mgr.Stop("test-done")

		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91010, QueueID: 420, MapID: 11, GameMode: "CLASSIC", Elevated: true, SelfIdentityCandidates: []string{"Me#KR1"}})
		waitSpellTimerCondition(t, 2*time.Second, "not-installed exit", func() bool {
			return startCalls.Load() == 1 && !mgr.HasActiveSession()
		})
		time.Sleep(50 * time.Millisecond)
		if startCalls.Load() != 1 {
			t.Fatalf("not-installed must not retry, got startCalls=%d", startCalls.Load())
		}
		if installCalls.Load() != 0 {
			t.Fatalf("must never trigger install in game, got %d", installCalls.Load())
		}
		if st := mgr.Status(); st.State != "needs-confirm" {
			t.Fatalf("expected needs-confirm, got %+v", st)
		}
	})

	cases := []struct {
		name   string
		cancel func(mgr *spellTimerManager)
	}{
		{
			name: "关闭开关取消重试",
			cancel: func(mgr *spellTimerManager) {
				mgr.SetEnabledFlag(false)
			},
		},
		{
			name: "离开对局取消重试",
			cancel: func(mgr *spellTimerManager) {
				mgr.HandlePhase("EndOfGame", nil)
			},
		},
		{
			name: "队列不允许取消重试",
			cancel: func(mgr *spellTimerManager) {
				mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91020, QueueID: 450, MapID: 12, GameMode: "ARAM", SelfIdentityCandidates: []string{"Me#KR1"}})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var startCalls atomic.Int32
			mgr := newSpellTimerManager(spellTimerRuntimeDeps{
				Supported: func() bool { return true },
				LiveClient: &fakeSpellTimerLiveClient{
					players: []spellTimerLivePlayer{
						{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
						{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
					},
				},
				NewCapturer: func() spellTimerCapturer {
					return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9011, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
				},
				NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
				StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
					startCalls.Add(1)
					return nil, errors.New("start failed")
				},
				QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
				PlayerListRetryInterval: 5 * time.Millisecond,
				WindowProbeInterval:     5 * time.Millisecond,
				RetryIntervals:          []time.Duration{40 * time.Millisecond},
			})
			defer mgr.Stop("test-done")

			mgr.SetEnabledFlag(true)
			mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91020, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
			waitSpellTimerCondition(t, 2*time.Second, "retry timer armed", func() bool {
				mgr.mu.Lock()
				defer mgr.mu.Unlock()
				return startCalls.Load() == 1 && mgr.retryTimer != nil
			})

			tc.cancel(mgr)

			mgr.mu.Lock()
			hasTimer := mgr.retryTimer != nil
			mgr.mu.Unlock()
			if hasTimer {
				t.Fatal("expected retry timer canceled immediately")
			}

			time.Sleep(80 * time.Millisecond)
			if startCalls.Load() != 1 {
				t.Fatalf("expected no further retry after cancel, got startCalls=%d", startCalls.Load())
			}
		})
	}

	t.Run("换局取消旧局重试并只启动新局", func(t *testing.T) {
		var game1Starts atomic.Int32
		var game2Starts atomic.Int32
		mgr := newSpellTimerManager(spellTimerRuntimeDeps{
			Supported: func() bool { return true },
			LiveClient: &fakeSpellTimerLiveClient{
				players: []spellTimerLivePlayer{
					{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
					{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
				},
			},
			NewCapturer: func() spellTimerCapturer {
				return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9012, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
			},
			NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
			StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
				if game1Starts.Load() == 0 {
					game1Starts.Add(1)
					return nil, errors.New("game1 start failed")
				}
				game2Starts.Add(1)
				return newFakeSpellInputSource(), nil
			},
			QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
			PlayerListRetryInterval: 5 * time.Millisecond,
			WindowProbeInterval:     5 * time.Millisecond,
			RetryIntervals:          []time.Duration{40 * time.Millisecond},
		})
		defer mgr.Stop("test-done")

		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91031, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
		waitSpellTimerCondition(t, 2*time.Second, "game1 retry armed", func() bool {
			mgr.mu.Lock()
			defer mgr.mu.Unlock()
			return game1Starts.Load() == 1 && mgr.retryTimer != nil
		})

		// 切换到新对局 91032
		mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91032, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
		waitSpellTimerCondition(t, 2*time.Second, "game2 started", func() bool {
			return game2Starts.Load() == 1 && mgr.HasActiveSession()
		})
		time.Sleep(80 * time.Millisecond)
		if game1Starts.Load() != 1 || game2Starts.Load() != 1 {
			t.Fatalf("unexpected starts: game1=%d game2=%d", game1Starts.Load(), game2Starts.Load())
		}
		mgr.mu.Lock()
		activeGameID := mgr.active.meta.GameID
		mgr.mu.Unlock()
		if activeGameID != 91032 {
			t.Fatalf("expected active game 91032, got %d", activeGameID)
		}
	})
}

// TestR335T10RetryAndPhaseEventConcurrentSingleSession 验证重试回调与阶段事件同时到达时严格只有一个会话。
func TestR335T10RetryAndPhaseEventConcurrentSingleSession(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var startCalls atomic.Int32
	meta := &spellTimerSessionMeta{
		GameID:                 91040,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	}

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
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
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9013, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			if startCalls.Add(1) == 1 {
				return nil, errors.New("first start failed")
			}
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RestartCooldown:         1 * time.Millisecond,
		RetryIntervals:          []time.Duration{25 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", meta)
	waitSpellTimerCondition(t, 2*time.Second, "retry scheduled", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return startCalls.Load() == 1 && mgr.retryTimer != nil
	})

	// 推进时钟越过冷却期，在重试即将到点时并发轰炸 HandlePhase("InProgress", meta)
	clk.Advance(10 * time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(20 * time.Millisecond)
			mgr.HandlePhase("InProgress", meta)
		}()
	}
	wg.Wait()

	waitSpellTimerCondition(t, 2*time.Second, "single active session", func() bool {
		return mgr.HasActiveSession() && startCalls.Load() >= 2
	})
	time.Sleep(60 * time.Millisecond)
	if got := startCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 1 retry/phase session (total startCalls=2), got %d", got)
	}
}

// TestR335T10BootsMidCooldownUnchangedAndNoFalseCosmic 验证冷却途中买 3158/3171 最早最晚不变、下次生效且不误认星界洞悉。
func TestR335T10BootsMidCooldownUnchangedAndNoFalseCosmic(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:        0,
			Champion:  "Lux",
			Level:     6,
			Cosmic:    spellTimerCosmicUnknown,
			RuneTrees: [2]int{8200, 8300},
			Spells:    [2]string{"SummonerFlash", "SummonerDot"},
		},
	})

	// t=100 无鞋放闪现：Earliest=100+300/1.18, Latest=400
	tr.Record(0, "SummonerFlash", 100, 100.5, 1000)
	before := tr.Snapshot(150)[0].Spells[0]
	wantEarliest := 100 + 300/1.18
	wantLatest := 400.0
	spellTimerNear(t, "初始 Earliest", before.Earliest, wantEarliest)
	spellTimerNear(t, "初始 Latest", before.Latest, wantLatest)

	// 冷却途中买 3158（+10），再升级到 3171（+20）：正在走的闪现最早和最晚时间都不变
	tr.UpdateEnemy(160, spellTimerTrackedEnemy{
		ID: 0, Champion: "Lux", Level: 7, Items: []int{3158}, RuneTrees: [2]int{8200, 8300},
		Spells: [2]string{"SummonerFlash", "SummonerDot"},
	})
	after3158 := tr.Snapshot(160)[0].Spells[0]
	spellTimerNear(t, "买 3158 后 Earliest 不变", after3158.Earliest, wantEarliest)
	spellTimerNear(t, "买 3158 后 Latest 不变", after3158.Latest, wantLatest)

	tr.UpdateEnemy(200, spellTimerTrackedEnemy{
		ID: 0, Champion: "Lux", Level: 8, Items: []int{3171}, RuneTrees: [2]int{8200, 8300},
		Spells: [2]string{"SummonerFlash", "SummonerDot"},
	})
	after3171 := tr.Snapshot(200)[0].Spells[0]
	spellTimerNear(t, "升 3171 后 Earliest 不变", after3171.Earliest, wantEarliest)
	spellTimerNear(t, "升 3171 后 Latest 不变", after3171.Latest, wantLatest)

	// t=360 再次用闪现（gap=260）：因为期间出现过 3171（+20，300/1.2=250），不能误认成星界洞悉；
	// 且这次新放的闪现必须按当前 3171 急速（+20）计算。
	if out := tr.Record(0, "SummonerFlash", 360, 360.5, 2000); out != spellTimerOutcomeRestarted {
		t.Fatalf("second flash = %q", out)
	}
	snap2 := tr.Snapshot(365)[0]
	if snap2.Cosmic != spellTimerCosmicUnknown {
		t.Fatalf("中途买鞋不能误认成星界洞悉，实际 %v", snap2.Cosmic)
	}
	spellTimerNear(t, "买鞋后再次使用 Earliest", snap2.Spells[0].Earliest, 360+300/1.38)
	spellTimerNear(t, "买鞋后再次使用 Latest", snap2.Spells[0].Latest, 360+300/1.20)
}

// TestR335T10SummaryCaptureAndRedrawStats 验证 spell_timer_summary 包含 captures/capture_total_ms/redraws/redraw_total_ms。
func TestR335T10SummaryCaptureAndRedrawStats(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var diagMu sync.Mutex
	var diags []map[string]any

	live := &fakeSpellTimerLiveClient{
		stats: spellTimerGameStats{GameTime: 250},
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
			{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux", Level: 6, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		},
		clock: clk,
	}

	capr := &r335T10TimingCapturer{
		clk:     clk,
		winInfo: spellTimerWindowInfo{Found: true, HWND: 9020, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
		cost:    7 * time.Millisecond,
	}
	ov := &r335T10TimingOverlay{
		clk:  clk,
		cost: 5 * time.Millisecond,
	}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:   func() bool { return true },
		Now:         clk.Now,
		QPC:         clk.QPC,
		LiveClient:  live,
		NewCapturer: func() spellTimerCapturer { return capr },
		NewOverlay:  func() spellTimerOverlay { return ov },
		// 这里只核对截图与重画的统计；GDI 首次加载字体的耗时由 Windows 浮层测试负责
		NewRasterizer: func() spellTimerTextRasterizer { return spellTimerFakeRasterizer{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		RecordDiagnostic: func(event map[string]any) {
			diagMu.Lock()
			diags = append(diags, event)
			diagMu.Unlock()
		},
		RunLowPriority:          func(fn func()) { fn() },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RedrawInterval:          5 * time.Second,
		ClockSyncInterval:       5 * time.Second,
	})

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 91050,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	})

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

	// 触发一次命中点击：会执行 1 次竖条截图（7ms）+ 1 次浮层重画（5ms）
	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{
		Kind:     "click",
		Button:   "left",
		X:        int(math.Round(ix + 10)),
		Y:        int(math.Round(iy + 10)),
		ClickQPC: qpc,
		TabQPC:   qpc,
	})
	waitSpellTimerCondition(t, 2*time.Second, "click recorded and overlay shown", func() bool {
		return ov.showCount.Load() >= 1
	})

	// 相同帧应跳过重画，保持 1 次 Show
	sess.renderAndShowOverlay()
	if ov.showCount.Load() != 1 {
		t.Fatalf("expected unchanged frame redraw to be skipped, got %d", ov.showCount.Load())
	}

	// 推进时钟使倒计时变化，再手动触发一次重画（5ms），总共 2 次重画
	clk.Advance(2 * time.Second)
	sess.renderAndShowOverlay()
	if ov.showCount.Load() != 2 {
		t.Fatalf("expected 2 redraws, got %d", ov.showCount.Load())
	}

	mgr.Stop("test-done")

	diagMu.Lock()
	defer diagMu.Unlock()
	var summary map[string]any
	for _, ev := range diags {
		if ev["event"] == "spell_timer_summary" {
			summary = ev
		}
	}
	if summary == nil {
		t.Fatal("missing spell_timer_summary diagnostic")
	}
	if captures, ok := summary["captures"].(int); !ok || captures < 1 {
		t.Fatalf("expected captures >= 1, got %#v", summary["captures"])
	}
	if capMs, ok := summary["capture_total_ms"].(int64); !ok || capMs < 7 {
		t.Fatalf("expected capture_total_ms >= 7, got %#v", summary["capture_total_ms"])
	}
	if redraws, ok := summary["redraws"].(int); !ok || redraws != 2 {
		t.Fatalf("expected redraws == 2, got %#v", summary["redraws"])
	}
	if redrawMs, ok := summary["redraw_total_ms"].(int64); !ok || redrawMs < 10 {
		t.Fatalf("expected redraw_total_ms >= 10, got %#v", summary["redraw_total_ms"])
	}
}

type r335T10TimingCapturer struct {
	clk     *fakeSpellTimerClock
	winInfo spellTimerWindowInfo
	cost    time.Duration
}

func (c *r335T10TimingCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	return c.winInfo, true
}

func (c *r335T10TimingCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.clk.Advance(c.cost)
	return MayhemPixelView{}, c.winInfo.ClientRect, false
}

func (c *r335T10TimingCapturer) Close() {}

type r335T10TimingOverlay struct {
	clk       *fakeSpellTimerClock
	cost      time.Duration
	showCount atomic.Int32
}

func (o *r335T10TimingOverlay) Show(clientOrigin image.Point, frame *spellTimerOverlayFrame) {
	o.clk.Advance(o.cost)
	o.showCount.Add(1)
}

func (o *r335T10TimingOverlay) Hide()  {}
func (o *r335T10TimingOverlay) Close() {}

// TestR335T10RetryResultReportedOnce 验证重试会话还没启动成功就被关闭时，同一次重试只记一条结果。
func TestR335T10RetryResultReportedOnce(t *testing.T) {
	clk := newFakeSpellTimerClock()
	var startCalls atomic.Int32
	var diagMu sync.Mutex
	results := map[int][]string{}
	blocked := make(chan struct{})
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported: func() bool { return true },
		Now:       clk.Now,
		QPC:       clk.QPC,
		LiveClient: &fakeSpellTimerLiveClient{
			stats: spellTimerGameStats{GameTime: 120},
			players: []spellTimerLivePlayer{
				{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
				{RiotID: "E1#KR1", Team: "CHAOS", ChampionKey: "Lux"},
			},
			clock: clk,
		},
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{winInfo: spellTimerWindowInfo{Found: true, HWND: 9001, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}}
		},
		NewOverlay: func() spellTimerOverlay { return &fakeSpellTimerOverlay{} },
		StartInput: func(ctx context.Context, _ spellInputOptions) (spellInputSource, error) {
			if startCalls.Add(1) == 1 {
				return nil, errors.New("helper start timeout")
			}
			close(blocked)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		RecordDiagnostic: func(event map[string]any) {
			if event["event"] != "spell_timer_retry" {
				return
			}
			diagMu.Lock()
			defer diagMu.Unlock()
			attempt := event["attempt"].(int)
			results[attempt] = append(results[attempt], event["result"].(string))
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RetryIntervals:          []time.Duration{10 * time.Millisecond},
	})
	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{GameID: 91002, QueueID: 420, MapID: 11, GameMode: "CLASSIC", SelfIdentityCandidates: []string{"Me#KR1"}})
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("重试没有启动")
	}
	mgr.mu.Lock()
	s := mgr.active
	mgr.mu.Unlock()
	if s == nil {
		t.Fatal("重试会话不存在")
	}
	mgr.SetEnabledFlag(false)
	waitSpellTimerCondition(t, 3*time.Second, "retry result reported", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		return len(results[1]) > 0
	})
	<-s.done
	mgr.Stop("test-done")
	diagMu.Lock()
	defer diagMu.Unlock()
	if len(results) != 1 || len(results[1]) != 1 || results[1][0] != "canceled" {
		t.Fatalf("同一次重试应只记一条 canceled: %v", results)
	}
}

// TestR335T10AmbiguousEnemiesDoNotReuseTracker 验证敌方英雄名为空或重复时不沿用旧计时编号。
func TestR335T10AmbiguousEnemiesDoNotReuseTracker(t *testing.T) {
	for name, tc := range map[string]struct {
		keys  [2]string
		reuse bool
	}{
		"各不相同": {[2]string{"Lux", "Vayne"}, true},
		"重复":   {[2]string{"Lux", "Lux"}, false},
		"为空":   {[2]string{"Lux", ""}, false},
	} {
		t.Run(name, func(t *testing.T) {
			enemies := []spellTimerLivePlayer{{ChampionKey: tc.keys[0]}, {ChampionKey: tc.keys[1]}}
			deps := spellTimerRuntimeDeps{}
			deps.fillDefaults()
			old := newSpellTimerTracker([]spellTimerTrackedEnemy{{}, {}})
			s := &spellTimerSession{
				ctx:          context.Background(),
				deps:         deps,
				spellIcons:   map[string]*MayhemPixelView{},
				missingIcons: map[string]bool{},
				preserved:    &spellTimerPreservedState{tracker: old, enemies: enemies},
			}
			s.prepareEnemyAssets(append([]spellTimerLivePlayer(nil), enemies...))
			if got := s.tracker == old; got != tc.reuse {
				t.Fatalf("沿用旧计时=%v，期望 %v", got, tc.reuse)
			}
		})
	}
}
