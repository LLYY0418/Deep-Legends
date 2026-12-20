package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func readT02OverlayDecisionDiagnostics(t *testing.T, a *app) []map[string]any {
	t.Helper()
	raw, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatalf("readDiagnosticLog failed: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row map[string]any
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		if row["event"] == "mayhem_champselect_overlay_decision" {
			out = append(out, row)
		}
	}
	return out
}

// TestT02TwoGamesChampSelectOverlayPublishedAfterGameOneEnds 验证连续两局回归：
// 第一局选人（published）→ 对局（InProgress）→ 结束（EndOfGame/Lobby，作废旧 champLite）
// → 第二局选人（第二局 champselect-lite 尚未到达时先收到 gameflow:ChampSelect，且刻意验证即使残留旧 lite 也能恢复），
// 最终第二局浮层稳定 published。
func TestT02TwoGamesChampSelectOverlayPublishedAfterGameOneEnds(t *testing.T) {
	a := r175App(t)
	a.token = "t02-two-games"
	a.summoner = Summoner{PUUID: "puuid-t02-two-games"}

	const (
		game1ID int64 = 910001
		game2ID int64 = 910002
	)
	session1 := newR325T13SampleChampSession(game1ID)
	session2 := newR325T13SampleChampSession(game2ID)
	session2.MyTeam[2].ChampionID = 45 // 第二局自己改为维迦(45)

	var lcuMu sync.Mutex
	curPhase := "ChampSelect"
	curFlow := newR325T13MayhemFlow(game1ID)
	curSession := session1
	session2Ready := false

	client := &LCUClient{
		baseURL: "https://127.0.0.1:29999",
		token:   "t02-lcu-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				lcuMu.Lock()
				phase := curPhase
				flow := curFlow
				sess := curSession
				s2Ready := session2Ready
				lcuMu.Unlock()

				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					raw, _ := json.Marshal(phase)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
					raw, _ := json.Marshal(flow)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
					if flow.GameData.GameID == game2ID && !s2Ready {
						return r325JSONResp(http.StatusNotFound, `{}`), nil
					}
					raw, _ := json.Marshal(sess)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}

	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	// 模拟第一局 champLite 已写入 app.champLite.latest。
	lite1 := champSelectLiteFromSession(session1)
	lite1.Version = 1
	a.champLite.mu.Lock()
	a.champLite.client = client
	a.champLite.latest = lite1
	a.champLite.mu.Unlock()

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.pollInterval = 25 * time.Millisecond
	hub.retryInterval = 20 * time.Millisecond
	hub.heartbeatInterval = time.Hour
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		return MayhemClientWindow{
			Found:       true,
			Visible:     true,
			Foreground:  true,
			ScaleFactor: 1.0,
			ClientRect:  MayhemWindowRect{X: 100, Y: 100, W: 1600, H: 900},
		}, true
	}
	hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(_ context.Context, champID int) (MayhemStylesResult, error) {
		return newR325T13SampleStyles(champID), nil
	}
	hub.mu.Unlock()

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)

	// 1. 第一局选人：收到 selfChampionId=145
	frame1 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"champ-select"`) && strings.Contains(f.Data, `"selfChampionId":145`)
	})
	if !strings.Contains(frame1.Data, `"visible":true`) {
		t.Fatalf("game 1 frame should be visible, got %s", frame1.Data)
	}

	// 2. 第一局进入对局 InProgress → 销毁选人浮层
	lcuMu.Lock()
	curPhase = "InProgress"
	curFlow.Phase = "InProgress"
	lcuMu.Unlock()
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "InProgress"
	a.gameplayFlow.mu.Unlock()
	a.broadcastEvent("gameflow:InProgress")
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
	})

	// 3. 第一局结束 → 回到 Lobby，app.champLite.latest 应被作废
	lcuMu.Lock()
	curPhase = "Lobby"
	curFlow.Phase = "Lobby"
	lcuMu.Unlock()
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "Lobby"
	a.gameplayFlow.mu.Unlock()
	a.broadcastEvent("gameflow:Lobby")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		a.champLite.mu.Lock()
		ver := a.champLite.latest.Version
		a.champLite.mu.Unlock()
		if ver == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.champLite.mu.Lock()
	if a.champLite.latest.Version != 0 {
		a.champLite.mu.Unlock()
		t.Fatalf("game 1 ended to Lobby should invalidate app.champLite.latest, got version=%d", a.champLite.latest.Version)
	}
	a.champLite.mu.Unlock()

	// 4. 第二局进入选人：先收到 gameflow:ChampSelect，此时第二局 champ-select session 尚未到达（返回 404）
	lcuMu.Lock()
	curPhase = "ChampSelect"
	curFlow = newR325T13MayhemFlow(game2ID)
	curSession = session2
	session2Ready = false
	lcuMu.Unlock()
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "ChampSelect"
	a.gameplayFlow.mu.Unlock()
	a.broadcastEvent(`gameflow:{"phase":"ChampSelect","connected":true,"gameId":910002}`)

	// 稍等片刻让首次评估触发 no_lite 并进入定期重试，然后让第二局 session 就绪（不发新的 SSE 事件，纯靠定期重试恢复）
	time.Sleep(60 * time.Millisecond)
	lcuMu.Lock()
	session2Ready = true
	lcuMu.Unlock()

	frame2 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"champ-select"`) && strings.Contains(f.Data, `"selfChampionId":45`)
	})
	if !strings.Contains(frame2.Data, `"visible":true`) {
		t.Fatalf("game 2 frame should be visible, got %s", frame2.Data)
	}

	// 验证诊断包含第二局的 published 且不包含明文 gameId
	diags := readT02OverlayDecisionDiagnostics(t, a)
	game2Hash := diagnosticGameIDHash(game2ID)
	foundGame2Published := false
	for _, ev := range diags {
		if ev["reason"] == "published" && ev["game_id_hash"] == game2Hash {
			foundGame2Published = true
		}
	}
	if !foundGame2Published {
		t.Fatalf("expected published diagnostic for game 2 hash=%s, got %+v", game2Hash, diags)
	}
}

// TestT02GameIDMismatchRetriesInsteadOfLeaving 验证 confirmMayhemMatch 遇到 gameId 不一致时：
// 不直接 leaveChampSelect，而是作废旧 lite 并用 forceRefresh 重新读取 champ-select session 重试；
// 即使首次刷新也滞后，后续定期重试拿到新局 session 后最终 published。
func TestT02GameIDMismatchRetriesInsteadOfLeaving(t *testing.T) {
	a := r175App(t)
	a.token = "t02-mismatch-retry"
	a.summoner = Summoner{PUUID: "puuid-t02-mismatch"}

	const (
		oldGameID int64 = 920001
		newGameID int64 = 920002
	)
	oldSession := newR325T13SampleChampSession(oldGameID)
	newSession := newR325T13SampleChampSession(newGameID)
	newSession.MyTeam[2].ChampionID = 81 // 自己改为伊泽瑞尔(81)
	newFlow := newR325T13MayhemFlow(newGameID)

	var sessionCalls atomic.Int32
	client := &LCUClient{
		baseURL: "https://127.0.0.1:29999",
		token:   "t02-lcu-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					return r325JSONResp(http.StatusOK, `"ChampSelect"`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
					raw, _ := json.Marshal(newFlow)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
					// 第 1 次 forceRefresh 仍返回旧局 session，第 2 次起返回新局 session
					n := sessionCalls.Add(1)
					if n == 1 {
						raw, _ := json.Marshal(oldSession)
						return r325JSONResp(http.StatusOK, string(raw)), nil
					}
					raw, _ := json.Marshal(newSession)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}

	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	// 刻意保留旧局 app.champLite.latest，复现第二局初始读取到旧局 lite 的场景
	staleLite := champSelectLiteFromSession(oldSession)
	staleLite.Version = 7
	a.champLite.mu.Lock()
	a.champLite.client = client
	a.champLite.latest = staleLite
	a.champLite.mu.Unlock()

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.pollInterval = 25 * time.Millisecond
	hub.retryInterval = 20 * time.Millisecond
	hub.heartbeatInterval = time.Hour
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		return MayhemClientWindow{
			Found:       true,
			Visible:     true,
			Foreground:  true,
			ScaleFactor: 1.0,
			ClientRect:  MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900},
		}, true
	}
	hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(_ context.Context, champID int) (MayhemStylesResult, error) {
		return newR325T13SampleStyles(champID), nil
	}
	hub.mu.Unlock()

	sub, _, _, _, accepted := hub.subscribe()
	if !accepted {
		t.Fatalf("subscribe rejected")
	}
	defer hub.unsubscribe(sub)

	// 触发首次评估（不强制刷新，先命中旧 app.champLite.latest → gameId mismatch → forceRefresh 重试 → 定期重试成功）
	hub.handleAppEvent(context.Background(), "gameflow:ChampSelect")

	deadline := time.Now().Add(2 * time.Second)
	var publishedFrame string
	for time.Now().Before(deadline) {
		for _, raw := range sub.drain() {
			s := string(raw)
			if strings.Contains(s, `"type":"hide"`) && strings.Contains(s, `"destroy":true`) {
				t.Fatalf("gameId mismatch during ChampSelect must not leaveChampSelect (destroy:true), got %s", s)
			}
			if strings.Contains(s, `"type":"champ-select"`) && strings.Contains(s, `"selfChampionId":81`) {
				publishedFrame = s
				break
			}
		}
		if publishedFrame != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if publishedFrame == "" {
		t.Fatalf("expected new game champ-select (81) published after retry, sessionCalls=%d", sessionCalls.Load())
	}
	if sessionCalls.Load() < 2 {
		t.Fatalf("expected >=2 session fetches via retry, got %d", sessionCalls.Load())
	}

	diags := readT02OverlayDecisionDiagnostics(t, a)
	hasStale := false
	hasPublished := false
	for _, ev := range diags {
		if ev["reason"] == "stale_lite" {
			hasStale = true
		}
		if ev["reason"] == "published" && ev["game_id_hash"] == diagnosticGameIDHash(newGameID) {
			hasPublished = true
		}
	}
	if !hasStale || !hasPublished {
		t.Fatalf("expected stale_lite and published diagnostics, got %+v", diags)
	}
}

// TestT02ForegroundJitterDoesNotHideOverlay 验证窗口切换瞬间去抖新语义（R331 T14）：
// 已显示状态下仅前台句柄为空（none）持续 < 200ms 时保留浮层不闪；恢复客户端前台后重置计时器；
// 句柄为空持续 >= 200ms 撤下；前台切至「其他」（含本软件主窗口）或最小化则当次探测立即撤下。
func TestT02ForegroundJitterDoesNotHideOverlay(t *testing.T) {
	a := r175App(t)
	hub := a.mayhemOverlayHub()

	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}

	var winMu sync.Mutex
	curWin := MayhemClientWindow{
		Found:           true,
		Visible:         true,
		Minimized:       false,
		Foreground:      true,
		ForegroundOwner: MayhemForegroundOwnerClient,
		ScaleFactor:     1.0,
		ClientRect:      MayhemWindowRect{X: 100, Y: 100, W: 1600, H: 900},
	}

	sub := newMayhemOverlaySubscriber()
	lite := champSelectLiteFromSession(newR325T13SampleChampSession(930001))
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.inChampSelect = true
	hub.evalSeq = 1
	hub.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		winMu.Lock()
		defer winMu.Unlock()
		return curWin, true
	}
	hub.cache.hasLite = true
	hub.cache.lite = lite
	hub.cache.flowConfirmed = true
	hub.cache.flowSession = newR325T13MayhemFlow(930001)
	hub.mu.Unlock()

	// 1. 初始前台可用 → 发布可见帧
	hub.publishChampSelectWithWindowProbe(1)
	frames := sub.drain()
	if len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"champ-select"`) {
		t.Fatalf("expected initial champ-select frame, got %d frames", len(frames))
	}

	// 2. 前台句柄为空（切换瞬间）持续 80ms / 160ms（< 200ms）→ 保留浮层，不发 hide
	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerNone
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	advance(80 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	advance(80 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	if got := sub.drain(); len(got) != 0 {
		t.Fatalf("short null-foreground jitter (<200ms) must not emit hide, got %s", string(got[0]))
	}

	// 3. 前台恢复 → 重置计时器，再次句柄为空 120ms 仍不撤下
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()
	advance(50 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)

	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerNone
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	advance(120 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	if got := sub.drain(); len(got) != 0 {
		t.Fatalf("second short null-foreground jitter after recovery must not emit hide, got %s", string(got[0]))
	}

	// 4. 句柄为空持续达到 >= 200ms → 撤下浮层（hide destroy=false）
	advance(100 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	gotHide := sub.drain()
	if len(gotHide) != 1 || !strings.Contains(string(gotHide[0]), `"type":"hide"`) || strings.Contains(string(gotHide[0]), `"destroy":true`) {
		t.Fatalf("expected soft hide after >=200ms null-foreground loss, got %v", gotHide)
	}

	// 5. 恢复前台再显示，随后切到「其他」窗口 → 当次探测立即撤下（不受 200ms 保护）
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()

	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerOther
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	gotOtherHide := sub.drain()
	if len(gotOtherHide) != 1 || !strings.Contains(string(gotOtherHide[0]), `"type":"hide"`) || strings.Contains(string(gotOtherHide[0]), `"destroy":true`) {
		t.Fatalf("foreground other window must hide immediately on same probe, got %v", gotOtherHide)
	}

	// 6. 恢复前台再显示，随后最小化 → 立即撤下
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()

	winMu.Lock()
	curWin.Minimized = true
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerNone
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	gotMinHide := sub.drain()
	if len(gotMinHide) != 1 || !strings.Contains(string(gotMinHide[0]), `"type":"hide"`) {
		t.Fatalf("minimized window must hide immediately, got %v", gotMinHide)
	}
}

// TestT02NoSubscribersBuffersChampSelectAndReplaysOnConnect 验证订阅者为 0 时不丢弃 ChampSelect 状态，
// 新订阅者连接时自动补发最新选人浮层。
func TestT02NoSubscribersBuffersChampSelectAndReplaysOnConnect(t *testing.T) {
	a := r175App(t)
	a.token = "t02-no-sub-replay"
	a.summoner = Summoner{PUUID: "puuid-t02-nosub"}

	const gameID int64 = 940001
	session := newR325T13SampleChampSession(gameID)
	session.MyTeam[2].ChampionID = 103 // 自己改为阿狸(103)
	flow := newR325T13MayhemFlow(gameID)

	client := &LCUClient{
		baseURL: "https://127.0.0.1:29999",
		token:   "t02-lcu-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					return r325JSONResp(http.StatusOK, `"ChampSelect"`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
					raw, _ := json.Marshal(flow)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
					// 刻意让 LCU session 返回 404，验证补发确实使用了无订阅者期间缓存的 lite
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}
	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.pollInterval = 25 * time.Millisecond
	hub.heartbeatInterval = time.Hour
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		return MayhemClientWindow{
			Found:       true,
			Visible:     true,
			Foreground:  true,
			ScaleFactor: 1.0,
			ClientRect:  MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900},
		}, true
	}
	hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(_ context.Context, champID int) (MayhemStylesResult, error) {
		return newR325T13SampleStyles(champID), nil
	}
	hub.mu.Unlock()

	// 1. 当前 0 订阅者时收到 gameflow:ChampSelect 与 champselect-lite
	lite := champSelectLiteFromSession(session)
	lite.Version = 3
	rawLite, _ := json.Marshal(lite)
	hub.handleAppEvent(context.Background(), `gameflow:{"phase":"ChampSelect","connected":true,"gameId":940001}`)
	hub.handleAppEvent(context.Background(), string(rawLite))

	// 2. 新订阅者连接，应立即补发 selfChampionId=103 的选人浮层
	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)

	replayed := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"champ-select"`) && strings.Contains(f.Data, `"selfChampionId":103`)
	})
	if !strings.Contains(replayed.Data, `"visible":true`) {
		t.Fatalf("expected replayed champ-select visible:true, got %s", replayed.Data)
	}

	diags := readT02OverlayDecisionDiagnostics(t, a)
	hasNoSub := false
	for _, ev := range diags {
		if ev["reason"] == "no_subscribers" {
			hasNoSub = true
		}
	}
	if !hasNoSub {
		t.Fatalf("expected no_subscribers diagnostic, got %+v", diags)
	}
}

// TestT02DecisionDiagnosticFieldsAndThrottle 验证 mayhem_champselect_overlay_decision 诊断字段、隐私脱敏（无明文 gameId）
// 以及连续相同 reason 的 5s 节流与 repeat_count 累计。
func TestT02DecisionDiagnosticFieldsAndThrottle(t *testing.T) {
	a := r175App(t)
	hub := a.mayhemOverlayHub()

	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}
	hub.mu.Lock()
	hub.diagThrottleWindow = 5 * time.Second
	hub.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	hub.mu.Unlock()

	const rawGameID int64 = 987654321
	expectedHash := diagnosticGameIDHash(rawGameID)
	winFlags := &mayhemChampOverlayWindowFlags{
		OK:          true,
		Found:       true,
		Visible:     true,
		Minimized:   false,
		Foreground:  false,
		RectValid:   true,
		AspectValid: true,
	}

	// t=0s: 首次 window_unusable 应立即写入（repeat_count=1）
	hub.recordChampSelectDecision("window_unusable", rawGameID, 2400, winFlags)
	// t=1s, 2s, 3s: 5s 内连续相同 reason 应被节流抑制
	advance(1 * time.Second)
	hub.recordChampSelectDecision("window_unusable", rawGameID, 2400, winFlags)
	advance(1 * time.Second)
	hub.recordChampSelectDecision("window_unusable", rawGameID, 2400, winFlags)
	advance(1 * time.Second)
	hub.recordChampSelectDecision("window_unusable", rawGameID, 2400, winFlags)

	diags := readT02OverlayDecisionDiagnostics(t, a)
	if len(diags) != 1 {
		t.Fatalf("expected 1 throttled diagnostic within 5s window, got %d: %+v", len(diags), diags)
	}
	if diags[0]["reason"] != "window_unusable" || diags[0]["repeat_count"] != float64(1) {
		t.Fatalf("first diag mismatch: %+v", diags[0])
	}
	if diags[0]["game_id_hash"] != expectedHash {
		t.Fatalf("game_id_hash = %v, want %s", diags[0]["game_id_hash"], expectedHash)
	}
	if diags[0]["queue_id"] != float64(2400) {
		t.Fatalf("queue_id = %v, want 2400", diags[0]["queue_id"])
	}
	winMap, ok := diags[0]["window"].(map[string]any)
	if !ok || winMap["found"] != true || winMap["foreground"] != false || winMap["aspect_valid"] != true {
		t.Fatalf("window flags mismatch: %+v", diags[0]["window"])
	}

	// t=5.5s: 超过 5s 窗口后再次触发相同 reason，写入并汇总 repeat_count=4（1+3次被抑制）
	advance(2500 * time.Millisecond)
	hub.recordChampSelectDecision("window_unusable", rawGameID, 2400, winFlags)
	diags = readT02OverlayDecisionDiagnostics(t, a)
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics after 5s window elapsed, got %d", len(diags))
	}
	if diags[1]["repeat_count"] != float64(4) {
		t.Fatalf("second diag repeat_count = %v, want 4", diags[1]["repeat_count"])
	}

	// t=6s: reason 切换为 published，不受 5s 节流拦截，立即写入
	advance(500 * time.Millisecond)
	winFlagsPub := *winFlags
	winFlagsPub.Foreground = true
	hub.recordChampSelectDecision("published", rawGameID, 2400, &winFlagsPub)
	diags = readT02OverlayDecisionDiagnostics(t, a)
	if len(diags) != 3 || diags[2]["reason"] != "published" || diags[2]["repeat_count"] != float64(1) {
		t.Fatalf("expected immediate published diag on reason change, got %+v", diags)
	}

	// 确认日志文件中绝不出现明文 gameId
	rawLog, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatalf("readDiagnosticLog failed: %v", err)
	}
	if strings.Contains(string(rawLog), strconv.FormatInt(rawGameID, 10)) {
		t.Fatalf("diagnostic log leaked raw gameId %d: %s", rawGameID, string(rawLog))
	}
}
