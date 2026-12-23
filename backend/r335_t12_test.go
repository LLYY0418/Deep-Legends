package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newR335T12SpellTimerManager(startCalls *atomic.Int32) *spellTimerManager {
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
			startCalls.Add(1)
			return newFakeSpellInputSource(), nil
		},
		QueryTaskState:          func() spellInputTaskState { return spellInputTaskReady },
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
	})
	mgr.SetEnabledFlag(true)
	return mgr
}

// TestR335T12SpellTimerStartsMidGameWithWatchDisabled 验证 AC1：
// 征召托管总开关与选人功能都关闭时，软件在 InProgress 启动也能通过 primeGameplayState 恰好建立一个计时会话。
func TestR335T12SpellTimerStartsMidGameWithWatchDisabled(t *testing.T) {
	var startCalls atomic.Int32
	var phaseReads atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			phaseReads.Add(1)
			_, _ = w.Write([]byte(`"InProgress"`))
		case "/riotclient/region-locale":
			_, _ = w.Write([]byte(`{"region":"TENCENT"}`))
		case "/lol-rso-auth/v1/authorization/userinfo", "/lol-login/v1/session":
			_, _ = w.Write([]byte(`{}`))
		case "/lol-gameflow/v1/session":
			_, _ = w.Write([]byte(`{"gameData":{"gameId":91201,"queue":{"id":420,"mapId":11,"gameMode":"CLASSIC"},"teamOne":[{"championId":103,"puuid":"self-puuid"}],"teamTwo":[{"championId":99,"puuid":"enemy-puuid"}]},"map":{"id":11,"gameMode":"CLASSIC"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}

	watch := newWatchRunner(nil, nil)
	settings := defaultWatchSettings()
	settings.MasterEnabled = false
	settings.ChampSelect.Enabled = false
	watch.apply(settings)

	mgr := newR335T12SpellTimerManager(&startCalls)
	defer mgr.Stop("test-done")

	a := &app{
		lcu:        client,
		connected:  true,
		watch:      watch,
		spellTimer: mgr,
		summoner:   Summoner{PUUID: "self-puuid", GameName: "Me", TagLine: "CN1"},
	}

	// 征召托管与选人关闭时 primeWatchState 直接返回，不建立计时会话。
	a.primeWatchState(client)
	if phaseReads.Load() != 0 {
		t.Fatalf("primeWatchState should not read phase when watch is disabled, got %d", phaseReads.Load())
	}
	if mgr.HasActiveSession() {
		t.Fatal("session should not exist before primeGameplayState")
	}

	// primeGameplayState 读取 InProgress 后自动通知计时并建立恰好一个会话。
	a.primeGameplayState(context.Background(), client)
	waitSpellTimerCondition(t, 2*time.Second, "mid-game spell timer session started", func() bool {
		return startCalls.Load() == 1 && mgr.HasActiveSession()
	})
	time.Sleep(40 * time.Millisecond)
	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 spell timer session, got %d", got)
	}
}

// TestR335T12SpellTimerPrimeAndEventRaceSingleSession 验证 AC2（部分）：
// 首次读取与阶段事件先后或同时到达时，仍只建立一个会话。
func TestR335T12SpellTimerPrimeAndEventRaceSingleSession(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, a *app, client *LCUClient)
	}{
		{
			name: "prime_then_event_same_phase",
			run: func(t *testing.T, a *app, client *LCUClient) {
				a.primeGameplayState(context.Background(), client)
				a.notifySpellTimerPhase(client, "InProgress")
			},
		},
		{
			name: "event_then_prime_same_phase",
			run: func(t *testing.T, a *app, client *LCUClient) {
				seqBefore := a.currentSpellTimerPhaseSeq()
				a.notifySpellTimerPhase(client, "InProgress")
				a.primeGameplayStateWithSeq(context.Background(), client, seqBefore)
			},
		},
		{
			name: "concurrent_prime_and_event_same_phase",
			run: func(t *testing.T, a *app, client *LCUClient) {
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					a.primeGameplayState(context.Background(), client)
				}()
				go func() {
					defer wg.Done()
					a.notifySpellTimerPhase(client, "InProgress")
				}()
				wg.Wait()
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var startCalls atomic.Int32
			gameID := int64(91210 + i)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/lol-gameflow/v1/gameflow-phase":
					_, _ = w.Write([]byte(`"InProgress"`))
				case "/riotclient/region-locale":
					_, _ = w.Write([]byte(`{"region":"TENCENT"}`))
				case "/lol-rso-auth/v1/authorization/userinfo", "/lol-login/v1/session":
					_, _ = w.Write([]byte(`{}`))
				case "/lol-gameflow/v1/session":
					_, _ = w.Write([]byte(`{"gameData":{"gameId":` + formatInt64(gameID) + `,"queue":{"id":420,"mapId":11,"gameMode":"CLASSIC"},"teamOne":[{"championId":103,"puuid":"self-puuid"}],"teamTwo":[{"championId":99,"puuid":"enemy-puuid"}]},"map":{"id":11,"gameMode":"CLASSIC"}}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			client := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}

			mgr := newR335T12SpellTimerManager(&startCalls)
			defer mgr.Stop("test-done")

			a := &app{
				lcu:        client,
				connected:  true,
				spellTimer: mgr,
				summoner:   Summoner{PUUID: "self-puuid", GameName: "Me", TagLine: "CN1"},
			}

			tc.run(t, a, client)
			waitSpellTimerCondition(t, 2*time.Second, "single session active", func() bool {
				return startCalls.Load() == 1 && mgr.HasActiveSession()
			})
			time.Sleep(50 * time.Millisecond)
			if got := startCalls.Load(); got != 1 {
				t.Fatalf("expected exactly 1 spell timer session, got %d", got)
			}
		})
	}
}

// TestR335T12SpellTimerPrimeStalePhaseDoesNotOverrideEvent 验证 AC2（部分）：
// 首次读取期间事件流推来了新阶段时，首次读取返回的旧阶段不会覆盖新阶段，也不会错误建立会话。
func TestR335T12SpellTimerPrimeStalePhaseDoesNotOverrideEvent(t *testing.T) {
	var startCalls atomic.Int32
	phaseEntered := make(chan struct{})
	releasePhase := make(chan struct{})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			close(phaseEntered)
			<-releasePhase
			_, _ = w.Write([]byte(`"InProgress"`))
		case "/riotclient/region-locale":
			_, _ = w.Write([]byte(`{"region":"TENCENT"}`))
		case "/lol-rso-auth/v1/authorization/userinfo", "/lol-login/v1/session":
			_, _ = w.Write([]byte(`{}`))
		case "/lol-gameflow/v1/session":
			_, _ = w.Write([]byte(`{"gameData":{"gameId":91220,"queue":{"id":420,"mapId":11,"gameMode":"CLASSIC"},"teamOne":[{"championId":103,"puuid":"self-puuid"}],"teamTwo":[{"championId":99,"puuid":"enemy-puuid"}]},"map":{"id":11,"gameMode":"CLASSIC"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}

	mgr := newR335T12SpellTimerManager(&startCalls)
	defer mgr.Stop("test-done")

	a := &app{
		lcu:        client,
		connected:  true,
		spellTimer: mgr,
		summoner:   Summoner{PUUID: "self-puuid", GameName: "Me", TagLine: "CN1"},
	}

	primeDone := make(chan struct{})
	go func() {
		defer close(primeDone)
		a.primeGameplayState(context.Background(), client)
	}()

	<-phaseEntered
	// 首次读取阻塞期间，事件流推来新阶段 EndOfGame。
	a.notifySpellTimerPhase(client, "EndOfGame")
	mgr.mu.Lock()
	epochAfterEvent := mgr.phaseEpoch
	mgr.mu.Unlock()
	close(releasePhase)
	<-primeDone
	time.Sleep(50 * time.Millisecond)

	mgr.mu.Lock()
	epochAfterPrime := mgr.phaseEpoch
	mgr.mu.Unlock()
	if got := mgr.CurrentPhase(); got != "EndOfGame" {
		t.Fatalf("stale prime phase overwrote event phase: got %q, want %q", got, "EndOfGame")
	}
	if epochAfterPrime != epochAfterEvent {
		t.Fatalf("stale prime phase advanced spell timer epoch: got %d, want %d", epochAfterPrime, epochAfterEvent)
	}
	if mgr.HasActiveSession() || startCalls.Load() != 0 {
		t.Fatalf("stale prime phase must not start session: active=%v starts=%d", mgr.HasActiveSession(), startCalls.Load())
	}
}

// TestR335T12SpellTimerPrimeIgnoresStaleClient 验证首次读取返回时若当前连接已切换或断开，不触发计时通知。
func TestR335T12SpellTimerPrimeIgnoresStaleClient(t *testing.T) {
	var startCalls atomic.Int32
	phaseEntered := make(chan struct{})
	releasePhase := make(chan struct{})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			close(phaseEntered)
			<-releasePhase
			_, _ = w.Write([]byte(`"InProgress"`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	oldClient := &LCUClient{baseURL: srv.URL, token: "test-token", http: srv.Client()}
	newClient := &LCUClient{baseURL: srv.URL, token: "other-token", http: srv.Client()}

	mgr := newR335T12SpellTimerManager(&startCalls)
	defer mgr.Stop("test-done")

	a := &app{
		lcu:        oldClient,
		connected:  true,
		spellTimer: mgr,
	}

	primeDone := make(chan struct{})
	go func() {
		defer close(primeDone)
		a.primeGameplayState(context.Background(), oldClient)
	}()

	<-phaseEntered
	a.mu.Lock()
	a.lcu = newClient
	a.mu.Unlock()
	close(releasePhase)
	<-primeDone
	time.Sleep(40 * time.Millisecond)

	if mgr.HasActiveSession() || startCalls.Load() != 0 || mgr.CurrentPhase() != "" {
		t.Fatalf("stale client prime should be ignored: active=%v starts=%d phase=%q", mgr.HasActiveSession(), startCalls.Load(), mgr.CurrentPhase())
	}
}

// 旧连接晚到的阶段事件不能停掉新连接的会话、推进代次，断开后也不能把状态改回已连接。
func TestR335T12SpellTimerIgnoresLateEventFromOldClient(t *testing.T) {
	var startCalls atomic.Int32
	mgr := newR335T12SpellTimerManager(&startCalls)
	defer mgr.Stop("test-done")
	oldClient, newClient := &LCUClient{token: "old"}, &LCUClient{token: "new"}
	a := &app{lcu: newClient, connected: true, spellTimer: mgr}
	a.notifySpellTimerPhase(newClient, "ChampSelect")
	seq := a.currentSpellTimerPhaseSeq()
	a.notifySpellTimerPhase(oldClient, "EndOfGame")
	if got := a.currentSpellTimerPhaseSeq(); got != seq || mgr.CurrentPhase() != "ChampSelect" {
		t.Fatalf("旧连接事件生效了: seq %d→%d phase=%q", seq, got, mgr.CurrentPhase())
	}
	a.mu.Lock()
	a.lcu = nil
	a.mu.Unlock()
	a.notifySpellTimerPhase(nil, "")
	seq, phase := a.currentSpellTimerPhaseSeq(), mgr.CurrentPhase()
	a.notifySpellTimerPhase(newClient, "InProgress")
	if a.currentSpellTimerPhaseSeq() != seq || mgr.CurrentPhase() != phase || startCalls.Load() != 0 {
		t.Fatal("断开后晚到的事件重新激活了计时")
	}
}

// TestR335T12LCUEventOversizeCollectionMarksDirty 验证 AC3：
// 超大的 /lol-champions/v1/inventories/{id}/champions 事件被跳过后照常标记收藏刷新；
// 其他超大事件（无关 URI、空 URI、仅 account 范围、非当前连接、非 oversize）不触发多余刷新。
func TestR335T12LCUEventOversizeCollectionMarksDirty(t *testing.T) {
	t.Run("oversize_champions_event_via_stream_marks_collection_dirty", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			// 构造超过 8MiB 且 uri 位于末尾（字母序 JSON）的 champions 事件，复现真实登录场景。
			oversize := map[string]any{
				"data":      map[string]string{"payload": strings.Repeat("c", 9*1024*1024)},
				"eventType": "Update",
				"uri":       "/lol-champions/v1/inventories/12345/champions",
			}
			if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", oversize}); err != nil {
				return
			}
			after := map[string]any{
				"data":      map[string]any{"ok": true},
				"eventType": "Update",
				"uri":       "/lol-gameflow/v1/gameflow-phase",
			}
			if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", after}); err != nil {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		t.Cleanup(server.Close)

		_, portText, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatal(err)
		}
		client := &LCUClient{port: port, token: "test-token"}
		a := &app{lcu: client, connected: true}
		client.setEventStreamHooks(isObservedLCUEventURI, func(reason, uri string, size int64) {
			a.handleSkippedLCUEvent(client, reason, uri, size)
		})
		defer client.setEventStreamHooks(nil, nil)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		afterSeen := make(chan string, 2)
		errorsSeen := make(chan error, 1)
		go func() {
			errorsSeen <- client.ListenEvents(ctx, nil, func(event LCUEvent) {
				afterSeen <- event.URI
			})
		}()

		select {
		case uri := <-afterSeen:
			if uri != "/lol-gameflow/v1/gameflow-phase" {
				t.Fatalf("unexpected follow-up event uri = %q", uri)
			}
		case err := <-errorsSeen:
			t.Fatalf("event stream dropped on oversize champions event: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for event after oversize champions message")
		}
		cancel()

		a.mu.RLock()
		dirty := a.collectionDirty
		championsAt := a.collectionEventAt["champions"]
		a.mu.RUnlock()
		if !dirty || championsAt.IsZero() {
			t.Fatalf("oversize champions event did not mark collection dirty: dirty=%v championsAt=%v", dirty, championsAt)
		}
	})

	t.Run("other_oversize_events_do_not_trigger_collection_dirty", func(t *testing.T) {
		currentClient := &LCUClient{token: "current"}
		otherClient := &LCUClient{token: "other"}

		cases := []struct {
			name     string
			client   *LCUClient
			shutdown *LCUClient
			reason   string
			uri      string
			want     bool
		}{
			{
				name:   "champions_inventory_collection",
				client: currentClient,
				reason: "oversize",
				uri:    "/lol-champions/v1/inventories/9988/champions",
				want:   true,
			},
			{
				name:   "unrelated_uri",
				client: currentClient,
				reason: "oversize",
				uri:    "/lol-test/v1/oversize",
				want:   false,
			},
			{
				name:   "empty_uri",
				client: currentClient,
				reason: "oversize",
				uri:    "",
				want:   false,
			},
			{
				name:   "account_only_loot_map",
				client: currentClient,
				reason: "oversize",
				uri:    "/lol-loot/v1/player-loot-map/item",
				want:   false,
			},
			{
				name:   "account_only_rewards_grants",
				client: currentClient,
				reason: "oversize",
				uri:    "/lol-rewards/v1/grants/1",
				want:   false,
			},
			{
				name:   "summoner_requires_body",
				client: currentClient,
				reason: "oversize",
				uri:    "/lol-summoner/v1/current-summoner",
				want:   false,
			},
			{
				name:   "stale_client",
				client: otherClient,
				reason: "oversize",
				uri:    "/lol-champions/v1/inventories/9988/champions",
				want:   false,
			},
			{
				name:     "shutdown_client",
				client:   currentClient,
				shutdown: currentClient,
				reason:   "oversize",
				uri:      "/lol-champions/v1/inventories/9988/champions",
				want:     false,
			},
			{
				name:   "filtered_reason_ignored",
				client: currentClient,
				reason: "filtered",
				uri:    "/lol-champions/v1/inventories/9988/champions",
				want:   false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a := &app{
					lcu:            currentClient,
					connected:      true,
					shutdownClient: tc.shutdown,
				}
				a.handleSkippedLCUEvent(tc.client, tc.reason, tc.uri, 9*1024*1024)
				a.mu.RLock()
				got := a.collectionDirty
				a.mu.RUnlock()
				if got != tc.want {
					t.Fatalf("handleSkippedLCUEvent(reason=%q, uri=%q) collectionDirty=%v, want %v", tc.reason, tc.uri, got, tc.want)
				}
			})
		}
	})
}
