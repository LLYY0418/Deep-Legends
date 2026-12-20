package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

type r325T13SSEFrame struct {
	Event   string
	Data    string
	Comment string
}

// readR325T13SSEFrames 在独立协程内顺序解析 SSE 帧，局部 flush 仅在同协程同步调用。
func readR325T13SSEFrames(body io.Reader, ch chan<- r325T13SSEFrame) {
	defer close(ch)
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	eventName := ""
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			eventName = ""
			return
		}
		ch <- r325T13SSEFrame{
			Event: eventName,
			Data:  strings.Join(dataLines, "\n"),
		}
		eventName = ""
		dataLines = nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			ch <- r325T13SSEFrame{Comment: strings.TrimPrefix(line, ":")}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	flush()
}

func startR325T13SSEReader(body io.Reader) <-chan r325T13SSEFrame {
	ch := make(chan r325T13SSEFrame, 64)
	go readR325T13SSEFrames(body, ch)
	return ch
}

func waitR325T13SSEFrame(t *testing.T, ch <-chan r325T13SSEFrame, timeout time.Duration, pred func(r325T13SSEFrame) bool) r325T13SSEFrame {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case frame, ok := <-ch:
			if !ok {
				t.Fatalf("SSE 流意外提前结束")
			}
			if pred == nil || pred(frame) {
				return frame
			}
		case <-timer.C:
			t.Fatalf("等待预期 SSE 帧超时（%s）", timeout)
		}
	}
}

func newR325T13MockLCU(t *testing.T, phase string, flow lcuGameflowSession, session lcuChampSelectSession) *LCUClient {
	t.Helper()
	return &LCUClient{
		baseURL: "https://127.0.0.1:29998",
		token:   "r325-t13-lcu-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					raw, _ := json.Marshal(phase)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
					raw, _ := json.Marshal(flow)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
					raw, _ := json.Marshal(session)
					return r325JSONResp(http.StatusOK, string(raw)), nil
				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}
}

func newR325T13MayhemFlow(gameID int64) lcuGameflowSession {
	var flow lcuGameflowSession
	flow.Phase = "ChampSelect"
	flow.GameData.GameID = gameID
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = gameModeKIWI
	flow.GameData.Queue.MapID = 12
	flow.GameData.Queue.Name = "海克斯大乱斗"
	flow.Map.ID = 12
	flow.Map.GameMode = gameModeKIWI
	return flow
}

func newR325T13SampleChampSession(gameID int64) lcuChampSelectSession {
	c0, c1, c2, c3, c4 := int64(0), int64(1), int64(2), int64(3), int64(4)
	return lcuChampSelectSession{
		GameID:            gameID,
		QueueID:           2400,
		LocalPlayerCellID: &c2,
		BenchEnabled:      true,
		BenchChampions: []lcuChampSelectBenchChampion{
			{ChampionID: 103},
			{ChampionID: 45},
		},
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &c0, ChampionID: 238},
			{CellID: &c1, ChampionID: 89},
			{CellID: &c2, ChampionID: 145},
			{CellID: &c3, ChampionID: 63},
			{CellID: &c4, ChampionID: 875},
		},
	}
}

func newR325T13SampleInsight() MayhemChampSelectInsight {
	return MayhemChampSelectInsight{
		Patch: "16.23",
		Champions: map[string]MayhemChampSelectChampion{
			"238": {Tier: "C", WinRate: 0.475, Games: 9000, Rank: 131},
			"89":  {Tier: "A", WinRate: 0.518, Games: 14000, Rank: 41},
			"145": {Tier: "B", WinRate: 0.487, Games: 25000, Rank: 103},
			"63":  {Tier: "OP", WinRate: 0.562, Games: 32000, Rank: 2},
			"875": {Tier: "A", WinRate: 0.524, Games: 18000, Rank: 29},
			"103": {Tier: "A", WinRate: 0.516, Games: 21000, Rank: 45},
			"45":  {Tier: "OP", WinRate: 0.554, Games: 28000, Rank: 1},
		},
		Team: &MayhemTeamStrength{
			Tier:       "A",
			Label:      "较强",
			Percentile: 76.4,
			Score:      0.531,
			Duo: &MayhemDuoSynergy{
				ChampionA: 63,
				ChampionB: 875,
				Delta:     0.031,
			},
		},
		Swaps: []MayhemChampSelectSwap{
			{
				ChampionID: 45,
				Team: MayhemTeamStrength{
					Tier:       "S",
					Label:      "很强",
					Percentile: 89.2,
					Score:      0.564,
				},
			},
		},
	}
}

func newR325T13SampleStyles(champID int) MayhemStylesResult {
	return MayhemStylesResult{
		ChampionID: champID,
		Patch:      "16.23",
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "小蜜蜂+牙仙子+回归基本功",
				WinRate:   0.588,
				Games:     423000,
				CoreItems: []int{6655, 3089, 4645},
				Augments: []MayhemAugmentRef{
					{ID: 1001, Name: "小蜜蜂", IconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png", Core: true},
					{ID: 1002, Name: "牙仙子", IconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fteeth.png", Core: false},
				},
			},
			{
				Kind:      "topGames",
				Name:      "虚幻武器+小蜜蜂",
				WinRate:   0.535,
				Games:     808000,
				CoreItems: []int{6655, 2510, 4645},
				Augments: []MayhemAugmentRef{
					{ID: 1004, Name: "虚幻武器", IconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fether.png", Core: true},
				},
			},
		},
	}
}

type nonFlushWriter struct {
	header http.Header
	code   int
	body   strings.Builder
}

func (w *nonFlushWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *nonFlushWriter) WriteHeader(code int)        { w.code = code }
func (w *nonFlushWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

func TestR325W3T13OverlayStreamRouteAuthAndHeaders(t *testing.T) {
	a := r175App(t)
	a.token = "r325-t13-secret-token"
	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	// 1. 缺 token 与错 token 必须拒绝（401）
	for _, token := range []string{"", "wrong-token"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		if token != "" {
			req.Header.Set("X-Local-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token=%q status = %d, want 401", token, resp.StatusCode)
		}
	}

	// 2. 正确 X-Local-Token 返回 200 SSE + Cache-Control: no-store + ready 握手帧
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("authorized SSE request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		cancel()
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		cancel()
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	frames := startR325T13SSEReader(resp.Body)
	ready := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
	if ready.Data != "ready" {
		cancel()
		t.Fatalf("unexpected initial frame: %+v", ready)
	}
	cancel()

	// 3. 非 GET 方法返回 405，非 Flusher 返回 500
	rec := httptest.NewRecorder()
	a.handleMayhemOverlayStream(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/overlay-stream", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec.Code)
	}
	nf := &nonFlushWriter{}
	a.handleMayhemOverlayStream(nf, httptest.NewRequest(http.MethodGet, "/api/mayhem/overlay-stream", nil))
	if nf.code != http.StatusInternalServerError {
		t.Fatalf("non-flusher status = %d, want 500", nf.code)
	}
}

func TestR325W3T13OverlayStreamConnectionLimitAndCleanup(t *testing.T) {
	a := r175App(t)
	a.token = "r325-t13-limit-token"
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.maxSubscribers = 2
	hub.heartbeatInterval = time.Hour
	hub.mu.Unlock()

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	openStream := func() (*http.Response, context.CancelFunc, <-chan r325T13SSEFrame) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req.Header.Set("X-Local-Token", a.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("open stream failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			cancel()
			t.Fatalf("open stream status = %d, want 200", resp.StatusCode)
		}
		ch := startR325T13SSEReader(resp.Body)
		waitR325T13SSEFrame(t, ch, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
		return resp, cancel, ch
	}

	closeStream := func(resp *http.Response, cancel context.CancelFunc) {
		cancel()
		_ = resp.Body.Close()
	}

	r1, c1, _ := openStream()
	defer closeStream(r1, c1)
	r2, c2, _ := openStream()
	defer closeStream(r2, c2)

	// 第 3 个连接超出上限，必须返回 429 tooManyConnections
	req3, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req3.Header.Set("X-Local-Token", a.token)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("3rd request failed: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body3), "tooManyConnections") {
		t.Fatalf("3rd connection = %d %s, want 429 tooManyConnections", resp3.StatusCode, body3)
	}

	// 关闭第 1 个连接后，新连接可顺利接入
	closeStream(r1, c1)
	deadline := time.Now().Add(4 * time.Second)
	for hub.subscriberCount() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.subscriberCount() != 1 {
		t.Fatalf("subscriberCount after closing 1 = %d, want 1", hub.subscriberCount())
	}

	r4, c4, _ := openStream()
	defer closeStream(r4, c4)
	if hub.subscriberCount() != 2 {
		t.Fatalf("subscriberCount after reconnect = %d, want 2", hub.subscriberCount())
	}

	// 记录当前事件桥接协程的退出信号：unsubscribe 在锁内将 subscribers/bridgeCancel 归零后，
	// 会在锁外取消并等待 bridgeDone 关闭（bridge 退出 defer 先删除 app.eventSubscribers 再 close(done)）。
	// 确定性等待 bridgeDone 关闭后再断言，避免高负载下在异步清理窗口内误判泄漏。
	hub.mu.Lock()
	bridgeDone := hub.bridgeDone
	hub.mu.Unlock()
	if bridgeDone == nil {
		t.Fatal("event bridge was not started for active overlay streams")
	}

	// 断开全部连接：订阅数、eventSubscribers 与后台协程必须彻底清理无泄漏
	closeStream(r2, c2)
	closeStream(r4, c4)

	select {
	case <-bridgeDone:
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for event bridge cleanup (subscribers=%d)", hub.subscriberCount())
	}
	if hub.subscriberCount() != 0 {
		t.Fatalf("subscriberCount after all closed = %d, want 0", hub.subscriberCount())
	}
	hub.mu.Lock()
	bridgeAlive := hub.bridgeCancel != nil
	pollAlive := hub.pollCancel != nil
	hub.mu.Unlock()
	if bridgeAlive || pollAlive {
		t.Fatalf("background goroutines leaked: bridge=%v poll=%v", bridgeAlive, pollAlive)
	}
	a.eventMu.Lock()
	evSubs := len(a.eventSubscribers)
	a.eventMu.Unlock()
	if evSubs != 0 {
		t.Fatalf("app.eventSubscribers leaked: got %d, want 0", evSubs)
	}
}

func TestR325W3T13OverlayStreamHeartbeatAndCoalescing(t *testing.T) {
	// 1. 心跳验证
	a := r175App(t)
	a.token = "r325-t13-hb-token"
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = 25 * time.Millisecond
	hub.mu.Unlock()

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("SSE request failed: %v", err)
	}
	ch := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, ch, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
	hb := waitR325T13SSEFrame(t, ch, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Event == "heartbeat" && f.Data == "ready" })
	if hb.Event != "heartbeat" {
		cancel()
		_ = resp.Body.Close()
		t.Fatalf("missing heartbeat frame")
	}
	cancel()
	_ = resp.Body.Close()

	// 2. 订阅者队列最新态覆盖 + destroy 边界保留（不阻塞、不溢出）
	sub := newMayhemOverlaySubscriber()
	for i := 0; i < 100; i++ {
		sub.enqueue(mayhemOverlayTargetChampSelect, false, []byte(`{"type":"champ-select","seq":`+strings.Repeat("1", 1)+`}`))
	}
	sub.enqueue(mayhemOverlayTargetChampSelect, false, []byte(`{"type":"champ-select","seq":999}`))
	drained := sub.drain()
	if len(drained) != 1 || !strings.Contains(string(drained[0]), `"seq":999`) {
		t.Fatalf("coalesced frames = %q, want single latest frame seq=999", drained)
	}

	// 先发状态、再 destroy、再发新状态：drain 必须按顺序输出 hide(destroy:true) 后再输出新状态
	sub.enqueue(mayhemOverlayTargetChampSelect, false, []byte(`{"type":"champ-select","seq":1}`))
	sub.enqueue(mayhemOverlayTargetChampSelect, true, nil)
	sub.enqueue(mayhemOverlayTargetChampSelect, false, []byte(`{"type":"champ-select","seq":2}`))
	drained = sub.drain()
	if len(drained) != 2 {
		t.Fatalf("destroy+state boundary len = %d, want 2 (%q)", len(drained), drained)
	}
	if !strings.Contains(string(drained[0]), `"destroy":true`) || !strings.Contains(string(drained[1]), `"seq":2`) {
		t.Fatalf("destroy+state order mismatch: %q", drained)
	}
}

func TestR325W3T13OverlayStreamChampSelectLifecycleAndW2Reuse(t *testing.T) {
	a := r175App(t)
	a.token = "r325-t13-cs-token"
	a.summoner = Summoner{PUUID: "test-puuid-1"}
	flow := newR325T13MayhemFlow(9001)
	session := newR325T13SampleChampSession(9001)
	client := newR325T13MockLCU(t, "ChampSelect", flow, session)
	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	// 模拟内存中本局英雄 145 已写入过商店方案
	autoState := a.mayhemAutoState()
	autoState.mu.Lock()
	rec := newMayhemAutoGameRecord()
	rec.writtenChamps[145] = true
	autoState.activeAccountKey = "puuid:test-puuid-1"
	autoState.activeGameKey = "game:9001"
	autoState.games[mayhemAutoCompositeKey("puuid:test-puuid-1", "game:9001")] = rec
	autoState.mu.Unlock()

	var winMu sync.Mutex
	curWin := MayhemClientWindow{
		Found:         true,
		Visible:       true,
		Minimized:     false,
		Foreground:    true,
		DPI:           144,
		ScaleFactor:   1.5,
		ClientRect:    MayhemWindowRect{X: 240, Y: 135, W: 2400, H: 1350}, // 物理像素（16:9）
		ClientRectDip: MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},   // DIP，严禁被 SSE 误传
	}

	var insightCalls atomic.Int32
	var styleCalls atomic.Int32

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.pollInterval = 25 * time.Millisecond
	hub.heartbeatInterval = time.Hour
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		winMu.Lock()
		defer winMu.Unlock()
		return curWin, true
	}
	hub.loadInsightFn = func(_ context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
		insightCalls.Add(1)
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(_ context.Context, championID int) (MayhemStylesResult, error) {
		styleCalls.Add(1)
		return newR325T13SampleStyles(championID), nil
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
		t.Fatalf("SSE request failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)

	// 1. 收到选人快照：核对物理像素 clientRect、W2 数据复用、无玩家敏感标识、已写状态
	// R326 T22：首帧先推几何骨架（loading），数据到位后再推完整帧；这里等待携带洞察的完整帧。
	csFrame := waitR325T13SSEFrame(t, frames, 3*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"champ-select"`) && strings.Contains(f.Data, `"insight"`)
	})
	if strings.Contains(csFrame.Data, "test-puuid-1") || strings.Contains(csFrame.Data, "predictedWinRate") {
		t.Fatalf("SSE payload contains forbidden field: %s", csFrame.Data)
	}
	var msg MayhemOverlayChampSelectMessage
	if err := json.Unmarshal([]byte(csFrame.Data), &msg); err != nil {
		t.Fatalf("unmarshal champ-select failed: %v", err)
	}
	if !msg.Visible || !msg.Foreground || msg.ClientRect == nil {
		t.Fatalf("unexpected visibility/rect: %+v", msg)
	}
	// 严格核对只透传物理像素 ClientRect（2400x1350），不传 DIP（1600x900）
	if *msg.ClientRect != (MayhemWindowRect{X: 240, Y: 135, W: 2400, H: 1350}) {
		t.Fatalf("clientRect = %+v, want physical 2400x1350", *msg.ClientRect)
	}
	if !msg.Settings.Roster || !msg.Settings.Panel {
		t.Fatalf("settings = %+v, want roster=true panel=true", msg.Settings)
	}
	if msg.SelfChampionID != 145 || len(msg.Team) != 5 || len(msg.Bench) != 2 || !msg.BenchEnabled {
		t.Fatalf("roster mismatch: self=%d team=%d bench=%d benchEnabled=%v", msg.SelfChampionID, len(msg.Team), len(msg.Bench), msg.BenchEnabled)
	}
	if !msg.Bench[0].BetterThanSelf || !msg.Bench[1].BetterThanSelf {
		t.Fatalf("expected bench champions > self winRate to have betterThanSelf=true: %+v", msg.Bench)
	}
	if msg.Insight == nil || msg.Insight.Team == nil || msg.Insight.Team.Tier != "A" || msg.Insight.BestSwap == nil || msg.Insight.BestSwap.ChampionID != 45 {
		t.Fatalf("insight mismatch: %+v", msg.Insight)
	}
	if len(msg.Styles) != 2 || msg.Styles[0].Kind != "topWinRate" || msg.Styles[1].Kind != "topGames" {
		t.Fatalf("styles mismatch: %+v", msg.Styles)
	}
	if !msg.ItemSetWritten {
		t.Fatalf("itemSetWritten = false, want true")
	}

	// 2. 窗口移动：应推送新 clientRect，但 W2 loadInsight/loadStyles 复用缓存不重复调用
	winMu.Lock()
	curWin.ClientRect = MayhemWindowRect{X: 300, Y: 150, W: 2400, H: 1350}
	winMu.Unlock()
	movedFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"x":300`)
	})
	var moved MayhemOverlayChampSelectMessage
	if err := json.Unmarshal([]byte(movedFrame.Data), &moved); err != nil {
		t.Fatalf("unmarshal moved failed: %v", err)
	}
	if insightCalls.Load() != 1 || styleCalls.Load() != 1 {
		t.Fatalf("window move should reuse cached W2 insight/styles: insight=%d styles=%d", insightCalls.Load(), styleCalls.Load())
	}

	// 3. 客户端切后台：推 hide(destroy:false)
	winMu.Lock()
	curWin.Foreground = false
	winMu.Unlock()
	hideBg := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`)
	})
	var hideMsg MayhemOverlayHideMessage
	if err := json.Unmarshal([]byte(hideBg.Data), &hideMsg); err != nil {
		t.Fatalf("unmarshal hide failed: %v", err)
	}
	if hideMsg.Target != "champ-select" || hideMsg.Destroy {
		t.Fatalf("background hide = %+v, want champ-select destroy=false", hideMsg)
	}

	// 4. 客户端宽高比异常（超 16:9 ± 0.03）保持隐藏，恢复合规+前台后重新推 visible:true
	winMu.Lock()
	curWin.Foreground = true
	curWin.ClientRect = MayhemWindowRect{X: 0, Y: 0, W: 1000, H: 900}
	winMu.Unlock()
	time.Sleep(60 * time.Millisecond)

	winMu.Lock()
	curWin.ClientRect = MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900}
	winMu.Unlock()
	restored := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"w":1600`)
	})
	if !strings.Contains(restored.Data, `"visible":true`) {
		t.Fatalf("expected visible:true after restore, got %s", restored.Data)
	}

	// 5. 离开选人进入 InProgress：推 hide(target:"champ-select", destroy:true) 并停止窗口轮询
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "InProgress"
	a.gameplayFlow.mu.Unlock()
	a.broadcastEvent("gameflow:InProgress")
	destroyFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	var destroyMsg MayhemOverlayHideMessage
	if err := json.Unmarshal([]byte(destroyFrame.Data), &destroyMsg); err != nil {
		t.Fatalf("unmarshal destroy failed: %v", err)
	}
	if destroyMsg.Target != "champ-select" || !destroyMsg.Destroy {
		t.Fatalf("leave champ-select = %+v, want champ-select destroy=true", destroyMsg)
	}
}

func TestR325W3T13OverlayStreamNonMayhemAndClassicExcluded(t *testing.T) {
	cases := []struct {
		name string
		flow lcuGameflowSession
	}{
		{
			name: "普通大乱斗_ARAM",
			flow: func() lcuGameflowSession {
				var f lcuGameflowSession
				f.Phase = "ChampSelect"
				f.GameData.GameID = 7001
				f.GameData.Queue.ID = 450
				f.GameData.Queue.GameMode = "ARAM"
				f.GameData.Queue.MapID = 12
				f.Map.ID = 12
				f.Map.GameMode = "ARAM"
				return f
			}(),
		},
		{
			name: "海斗经典版_2400_CLASSIC",
			flow: func() lcuGameflowSession {
				var f lcuGameflowSession
				f.Phase = "ChampSelect"
				f.GameData.GameID = 7002
				f.GameData.Queue.ID = 2400
				f.GameData.Queue.GameMode = gameModeARAMMayhemClassic
				f.GameData.Queue.MapID = 12
				f.GameData.Queue.Name = "海克斯大乱斗（经典模式版）"
				f.Map.ID = 12
				f.Map.GameMode = gameModeARAMMayhemClassic
				return f
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := r175App(t)
			a.token = "r325-t13-non-mayhem"
			client := newR325T13MockLCU(t, "ChampSelect", tc.flow, newR325T13SampleChampSession(tc.flow.GameData.GameID))
			a.lcu = client
			a.connected = true
			a.gameplayFlow.client = client
			a.gameplayFlow.phase = "ChampSelect"

			var insightCalls atomic.Int32
			hub := a.mayhemOverlayHub()
			hub.mu.Lock()
			hub.heartbeatInterval = time.Hour
			hub.probeClientWindow = func() (MayhemClientWindow, bool) {
				return MayhemClientWindow{Found: true, Visible: true, Foreground: true, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900}}, true
			}
			hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
				insightCalls.Add(1)
				return newR325T13SampleInsight(), nil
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
				t.Fatalf("SSE failed: %v", err)
			}
			defer resp.Body.Close()
			frames := startR325T13SSEReader(resp.Body)
			waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

			select {
			case extra := <-frames:
				if strings.Contains(extra.Data, `"type":"champ-select"`) {
					t.Fatalf("非海斗模式不得推送 champ-select：%s", extra.Data)
				}
			case <-time.After(150 * time.Millisecond):
			}
			if insightCalls.Load() != 0 {
				t.Fatalf("非海斗模式不得调用选人洞察，got %d", insightCalls.Load())
			}
		})
	}
}

func TestR325W3T13OverlayStreamSettingsSwitchesAndD10Degrade(t *testing.T) {
	a := r175App(t)
	a.token = "r325-t13-switches"
	flow := newR325T13MayhemFlow(9009)
	// 构造卡片选人子集模式（bench 为空、subset 非空）且团队不满 5 人触发 D10 team=null 降级
	c0, c1 := int64(0), int64(1)
	session := lcuChampSelectSession{
		GameID:            9009,
		QueueID:           2400,
		LocalPlayerCellID: &c0,
		BenchEnabled:      false,
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &c0, ChampionID: 145},
			{CellID: &c1, ChampionID: 238},
		},
	}
	client := newR325T13MockLCU(t, "ChampSelect", flow, session)
	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	// 初始仅开 roster、关 panel
	onlyRoster := defaultMayhemAssistSettings()
	onlyRoster.ChampSelectRoster = true
	onlyRoster.ChampSelectPanel = false
	setCachedMayhemAssistSettings(a.storage, onlyRoster)

	var styleCalls atomic.Int32
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.pollInterval = 25 * time.Millisecond
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		return MayhemClientWindow{Found: true, Visible: true, Foreground: true, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900}}, true
	}
	hub.loadInsightFn = func(_ context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
		return MayhemChampSelectInsight{
			Patch: "16.23",
			Champions: map[string]MayhemChampSelectChampion{
				"145": {Tier: "B", WinRate: 0.487, Games: 25000, Rank: 103},
				"238": {Tier: "C", WinRate: 0.475, Games: 9000, Rank: 131},
				"45":  {Tier: "OP", WinRate: 0.554, Games: 28000, Rank: 1},
			},
			Team:  nil, // D10 降级
			Swaps: []MayhemChampSelectSwap{},
		}, nil
	}
	hub.loadStylesFn = func(_ context.Context, championID int) (MayhemStylesResult, error) {
		styleCalls.Add(1)
		return newR325T13SampleStyles(championID), nil
	}
	hub.mu.Unlock()

	// 先通过 champselect-lite 注入含 subsetChampionIds 的事件
	lite := champSelectLiteFromSession(session)
	lite.SubsetChampionIDs = []int64{145, 45}
	lite.Version = 1

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

	rawLite, _ := json.Marshal(lite)
	a.broadcastEvent(string(rawLite))

	frame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"candidateSource":"subset"`) && strings.Contains(f.Data, `"insight"`)
	})
	if !strings.Contains(frame.Data, `"team":null`) {
		t.Fatalf("D10 degrade expected insight.team=null, got %s", frame.Data)
	}
	var msg MayhemOverlayChampSelectMessage
	if err := json.Unmarshal([]byte(frame.Data), &msg); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !msg.Settings.Roster || msg.Settings.Panel {
		t.Fatalf("expected roster=true panel=false, got %+v", msg.Settings)
	}
	if styleCalls.Load() != 0 {
		t.Fatalf("panel=false 时不得拉取流派，got %d", styleCalls.Load())
	}
	if len(msg.Bench) != 1 || msg.Bench[0].ChampionID != 45 {
		t.Fatalf("subset candidates should exclude self(145) and keep 45: %+v", msg.Bench)
	}

	// 关闭总开关 → 立即收到 hide(destroy:true)
	allOff := onlyRoster
	allOff.Enabled = false
	setCachedMayhemAssistSettings(a.storage, allOff)
	a.broadcastEvent(`{"type":"mayhem-assist-changed","mayhemAssist":{"enabled":false}}`)

	hideFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	if !strings.Contains(hideFrame.Data, `"target":"champ-select"`) {
		t.Fatalf("unexpected hide frame: %s", hideFrame.Data)
	}
}

func TestR325W3T13OverlayStreamDisconnectClearsCacheAndReconnectResyncs(t *testing.T) {
	t.Run("断开后离局重连不推过期选人快照", func(t *testing.T) {
		a := r175App(t)
		a.token = "r325-t13-reconnect-leave"

		var lcuMu sync.Mutex
		curPhase := "ChampSelect"
		curFlow := newR325T13MayhemFlow(9501)
		curSession := newR325T13SampleChampSession(9501)

		client := &LCUClient{
			baseURL: "https://127.0.0.1:29998",
			token:   "r325-t13-lcu-token",
			http: &http.Client{
				Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					lcuMu.Lock()
					phase, flow, session := curPhase, curFlow, curSession
					lcuMu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
						raw, _ := json.Marshal(phase)
						return r325JSONResp(http.StatusOK, string(raw)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
						raw, _ := json.Marshal(flow)
						return r325JSONResp(http.StatusOK, string(raw)), nil
					case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
						raw, _ := json.Marshal(session)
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

		var insightCalls atomic.Int32
		hub := a.mayhemOverlayHub()
		hub.mu.Lock()
		hub.heartbeatInterval = time.Hour
		hub.pollInterval = 25 * time.Millisecond
		hub.probeClientWindow = func() (MayhemClientWindow, bool) {
			return MayhemClientWindow{
				Found:      true,
				Visible:    true,
				Foreground: true,
				ClientRect: MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},
			}, true
		}
		hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
			insightCalls.Add(1)
			return newR325T13SampleInsight(), nil
		}
		hub.loadStylesFn = func(_ context.Context, champID int) (MayhemStylesResult, error) {
			return newR325T13SampleStyles(champID), nil
		}
		hub.mu.Unlock()

		webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
		base_mux := a.newLocalUIMux(webFS)
		first_stream_done := make(chan struct{})
		var first_stream_once sync.Once
		// 外包一层以观测首个 SSE 处理函数真正返回，原样透传 ResponseWriter 以保留 http.Flusher。
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/mayhem/overlay-stream" {
				defer first_stream_once.Do(func() { close(first_stream_done) })
			}
			base_mux.ServeHTTP(w, r)
		}))
		defer srv.Close()

		// 1. 首次连接并收到选人快照
		ctx1, cancel1 := context.WithCancel(context.Background())
		req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req1.Header.Set("X-Local-Token", a.token)
		resp1, err := http.DefaultClient.Do(req1)
		if err != nil {
			t.Fatalf("first SSE failed: %v", err)
		}
		frames1 := startR325T13SSEReader(resp1.Body)
		csFrame := waitR325T13SSEFrame(t, frames1, 3*time.Second, func(f r325T13SSEFrame) bool {
			return strings.Contains(f.Data, `"type":"champ-select"`)
		})
		if !strings.Contains(csFrame.Data, `"selfChampionId":145`) {
			t.Fatalf("first frame selfChampionId mismatch: %s", csFrame.Data)
		}

		// 2. 断开最后一个 SSE 连接，等待停桥完成并校验 inChampSelect 与 cache 全部清空
		cancel1()
		_ = resp1.Body.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && hub.subscriberCount() != 0 {
			time.Sleep(10 * time.Millisecond)
		}
		if hub.subscriberCount() != 0 {
			t.Fatalf("expected subscriberCount=0 after disconnect, got %d", hub.subscriberCount())
		}
		// 等待首个 SSE 服务端处理函数真正返回，确保同步 unsubscribe 已等完在途评估后再采样洞察计数。
		select {
		case <-first_stream_done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first SSE handler to return after disconnect")
		}
		hub.mu.Lock()
		staleState := hub.inChampSelect || hub.cache.activeVisible || len(hub.cache.lastChampFrame) > 0 ||
			hub.cache.hasLite || hub.cache.flowChecked || hub.cache.inGameVisible || len(hub.cache.lastInGameFrame) > 0
		hub.mu.Unlock()
		if staleState {
			t.Fatalf("disconnecting last SSE must clear inChampSelect and cache")
		}

		// 3. 断连期间离局回到 Lobby（无 SSE 事件桥接，且刻意让 gameplayFlow.phase 保持旧值 ChampSelect）
		lcuMu.Lock()
		curPhase = "Lobby"
		curFlow.Phase = "Lobby"
		lcuMu.Unlock()
		callsBeforeReconnect := insightCalls.Load()

		// 4. 重连 SSE：仅应收到 ready，绝不闪推旧选人快照，也不触发新洞察计算
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req2.Header.Set("X-Local-Token", a.token)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("reconnect SSE failed: %v", err)
		}
		defer resp2.Body.Close()
		frames2 := startR325T13SSEReader(resp2.Body)
		waitR325T13SSEFrame(t, frames2, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

		select {
		case extra := <-frames2:
			if strings.Contains(extra.Data, `"type":"champ-select"`) {
				t.Fatalf("离局后重连不得闪推旧选人快照：%s", extra.Data)
			}
		case <-time.After(180 * time.Millisecond):
		}
		if insightCalls.Load() != callsBeforeReconnect {
			t.Fatalf("离局后重连不得调用选人洞察：before=%d after=%d", callsBeforeReconnect, insightCalls.Load())
		}
	})

	t.Run("断开后换新局与切非海斗重连按新会话取数不命中旧缓存", func(t *testing.T) {
		a := r175App(t)
		a.token = "r325-t13-reconnect-newgame"

		c0, c1, c2 := int64(0), int64(1), int64(2)
		sessionA := lcuChampSelectSession{
			GameID:            0, // 匹配选人常态 gameId=0
			QueueID:           2400,
			LocalPlayerCellID: &c0,
			BenchEnabled:      true,
			MyTeam: []lcuChampSelectPlayer{
				{CellID: &c0, ChampionID: 145},
				{CellID: &c1, ChampionID: 238},
			},
		}
		sessionB := lcuChampSelectSession{
			GameID:            0, // 新海斗局同样 gameId=0，验证不会命中旧 lite / flowConfirmed
			QueueID:           2400,
			LocalPlayerCellID: &c2,
			BenchEnabled:      true,
			MyTeam: []lcuChampSelectPlayer{
				{CellID: &c1, ChampionID: 89},
				{CellID: &c2, ChampionID: 45},
			},
		}

		var lcuMu sync.Mutex
		curPhase := "ChampSelect"
		curFlow := newR325T13MayhemFlow(0)
		curSession := sessionA

		client := &LCUClient{
			baseURL: "https://127.0.0.1:29998",
			token:   "r325-t13-lcu-token",
			http: &http.Client{
				Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					lcuMu.Lock()
					phase, flow, session := curPhase, curFlow, curSession
					lcuMu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
						raw, _ := json.Marshal(phase)
						return r325JSONResp(http.StatusOK, string(raw)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
						raw, _ := json.Marshal(flow)
						return r325JSONResp(http.StatusOK, string(raw)), nil
					case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
						raw, _ := json.Marshal(session)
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

		hub := a.mayhemOverlayHub()
		hub.mu.Lock()
		hub.heartbeatInterval = time.Hour
		hub.pollInterval = 25 * time.Millisecond
		hub.probeClientWindow = func() (MayhemClientWindow, bool) {
			return MayhemClientWindow{
				Found:      true,
				Visible:    true,
				Foreground: true,
				ClientRect: MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},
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

		// 1. 局 A 连接并收到 145
		ctx1, cancel1 := context.WithCancel(context.Background())
		req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req1.Header.Set("X-Local-Token", a.token)
		resp1, err := http.DefaultClient.Do(req1)
		if err != nil {
			t.Fatalf("SSE game A failed: %v", err)
		}
		frames1 := startR325T13SSEReader(resp1.Body)
		frameA := waitR325T13SSEFrame(t, frames1, 3*time.Second, func(f r325T13SSEFrame) bool {
			return strings.Contains(f.Data, `"type":"champ-select"`)
		})
		if !strings.Contains(frameA.Data, `"selfChampionId":145`) {
			t.Fatalf("game A want selfChampionId=145, got %s", frameA.Data)
		}
		cancel1()
		_ = resp1.Body.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && hub.subscriberCount() != 0 {
			time.Sleep(10 * time.Millisecond)
		}

		// 2. 断连期间换到海斗新局 B（英雄 45），但刻意保留旧的 a.champLite.latest（英雄 145）
		staleLite := champSelectLiteFromSession(sessionA)
		staleLite.Version = 9
		a.champLite.mu.Lock()
		a.champLite.client = client
		a.champLite.latest = staleLite
		a.champLite.mu.Unlock()

		lcuMu.Lock()
		curSession = sessionB
		lcuMu.Unlock()

		ctx2, cancel2 := context.WithCancel(context.Background())
		req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req2.Header.Set("X-Local-Token", a.token)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("SSE game B failed: %v", err)
		}
		frames2 := startR325T13SSEReader(resp2.Body)
		waitR325T13SSEFrame(t, frames2, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
		firstAfterReconnect := waitR325T13SSEFrame(t, frames2, 3*time.Second, func(f r325T13SSEFrame) bool {
			return f.Data != "" && f.Data != "ready"
		})
		if strings.Contains(firstAfterReconnect.Data, `"selfChampionId":145`) {
			t.Fatalf("换局重连首帧不得闪推旧局 145：%s", firstAfterReconnect.Data)
		}
		if !strings.Contains(firstAfterReconnect.Data, `"selfChampionId":45`) {
			t.Fatalf("换局重连首帧应直接推送新局 45，got %s", firstAfterReconnect.Data)
		}
		cancel2()
		_ = resp2.Body.Close()
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && hub.subscriberCount() != 0 {
			time.Sleep(10 * time.Millisecond)
		}

		// 3. 再次断连并切换为普通大乱斗（450 ARAM，同样 gameId=0），重连绝不误显旧面板
		lcuMu.Lock()
		var aramFlow lcuGameflowSession
		aramFlow.Phase = "ChampSelect"
		aramFlow.GameData.GameID = 0
		aramFlow.GameData.Queue.ID = 450
		aramFlow.GameData.Queue.GameMode = "ARAM"
		aramFlow.GameData.Queue.MapID = 12
		aramFlow.Map.ID = 12
		aramFlow.Map.GameMode = "ARAM"
		curFlow = aramFlow
		curSession.QueueID = 450
		lcuMu.Unlock()

		ctx3, cancel3 := context.WithCancel(context.Background())
		defer cancel3()
		req3, _ := http.NewRequestWithContext(ctx3, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
		req3.Header.Set("X-Local-Token", a.token)
		resp3, err := http.DefaultClient.Do(req3)
		if err != nil {
			t.Fatalf("SSE ARAM failed: %v", err)
		}
		defer resp3.Body.Close()
		frames3 := startR325T13SSEReader(resp3.Body)
		waitR325T13SSEFrame(t, frames3, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
		select {
		case extra := <-frames3:
			if strings.Contains(extra.Data, `"type":"champ-select"`) {
				t.Fatalf("切换普通大乱斗后重连不得推送 champ-select：%s", extra.Data)
			}
		case <-time.After(180 * time.Millisecond):
		}
	})
}

func TestR325W3T13OverlayStreamInGameReservedAndOverlayEmitDefaultFalse(t *testing.T) {
	a := r175App(t)
	a.token = "r325-t13-ingame"
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.mu.Unlock()

	// 第一版默认不注册 T11 的全局局内状态回调
	if currentMayhemInGameStateHandler() != nil {
		t.Fatalf("expected default MayhemInGameStateHandler to be nil")
	}

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

	// 1. 验证 T13 适配函数签名与 T11 的 MayhemInGameStateHandler 完全对齐（可直接传给 SetMayhemInGameStateHandler）
	var handler MayhemInGameStateHandler = a.HandleMayhemRecognizerInGameState
	SetMayhemInGameStateHandler(handler)
	defer SetMayhemInGameStateHandler(nil)
	if currentMayhemInGameStateHandler() == nil {
		t.Fatalf("SetMayhemInGameStateHandler did not register adapter")
	}

	// 2. 第一版默认 overlayEmit=false：Publish 与 T13 适配函数绝不推 visible=true 局内帧
	published := a.PublishMayhemInGameOverlayState(MayhemOverlayInGameMessage{
		Visible:   true,
		GameRect:  &MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		CardCount: 3,
	})
	if published {
		t.Fatalf("default overlayEmit=false must reject in-game emit")
	}
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		GameIDHash:  "hash-disabled",
		ChampionID:  145,
		Patch:       "16.23",
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       1,
			Visible:   true,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		},
	})
	select {
	case unexpected := <-frames:
		t.Fatalf("overlayEmit=false emitted unexpected SSE frame: %+v", unexpected)
	case <-time.After(100 * time.Millisecond):
	}

	// 3. 显式开启 overlayEmit=true：直接调用适配函数转换 T11 事件并自动补全物理像素 overlayRect
	a.SetMayhemInGameOverlayEmit(true)
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		GameIDHash:  "hash-enabled",
		ChampionID:  145,
		Patch:       "16.23",
		WindowMode:  MayhemWindowModeBorderless,
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: false, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       2,
			Visible:   true,
			Trigger:   MayhemTriggerAppear,
			Round:     2,
			Rarity:    MayhemRarityGold,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1029},
				{Slot: 1, Status: MayhemSlotStatusLoading, AugmentID: 0},
			},
		},
	})
	inGameFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`)
	})
	var ig MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(inGameFrame.Data), &ig); err != nil {
		t.Fatalf("unmarshal in-game failed: %v", err)
	}
	if ig.OverlayRect == nil || *ig.OverlayRect != (MayhemWindowRect{X: 431, Y: 70, W: 1058, H: 111}) {
		t.Fatalf("overlayRect = %+v, want {431 70 1058 111}", ig.OverlayRect)
	}
	if ig.ChampionID != 145 || ig.ChampionIcon != mayhemOverlayChampionIconURL(145) || ig.Patch != "16.23" {
		t.Fatalf("champion/patch mismatch: %+v", ig)
	}
	if ig.Settings.RecommendBadge || !ig.Settings.StyleFitHint {
		t.Fatalf("settings should respect update.Settings, got %+v", ig.Settings)
	}
	if len(ig.Cards) != 2 || ig.Cards[0].AugmentID != 1029 || ig.Cards[1].Status != MayhemSlotStatusLoading {
		t.Fatalf("cards mismatch: %+v", ig.Cards)
	}

	// 4. T11 事件缺少 ChampionID / Patch / Settings 时，适配函数从 T13/主后端已有数据源自动补齐（经 T11 回调入口触发）
	c0 := int64(0)
	a.champLite.mu.Lock()
	a.champLite.latest = champSelectLite{
		Version:           1,
		LocalPlayerCellID: &c0,
		Cells:             []champSelectLiteCell{{CellID: 0, Team: 100, ChampionID: 63}},
	}
	a.champLite.mu.Unlock()
	a.mu.Lock()
	a.assetClientVersion = "16.24"
	a.mu.Unlock()

	currentMayhemInGameStateHandler()(MayhemInGameStateUpdate{
		OverlayEmit: true,
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       3,
			Visible:   true,
			Round:     3,
			Rarity:    MayhemRarityPrismatic,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2001},
			},
		},
	})
	fallbackFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"round":3`)
	})
	var igFallback MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(fallbackFrame.Data), &igFallback); err != nil {
		t.Fatalf("unmarshal fallback in-game failed: %v", err)
	}
	if igFallback.ChampionID != 63 || igFallback.ChampionIcon != mayhemOverlayChampionIconURL(63) || igFallback.Patch != "16.24" {
		t.Fatalf("fallback champion/patch mismatch: %+v", igFallback)
	}
	if !igFallback.Settings.RecommendBadge || !igFallback.Settings.StyleFitHint {
		t.Fatalf("fallback settings should read mayhemAssistSettings defaults, got %+v", igFallback.Settings)
	}

	// 5. 识别事件转为 Visible=false 时推送 hide(target:"in-game", destroy:false)
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		OverlayEmit: true,
		State: MayhemRecognizerStateEvent{
			Type:    MayhemMsgState,
			Seq:     4,
			Visible: false,
			Trigger: MayhemTriggerDisappear,
		},
	})
	igHideSoft := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":false`)
	})
	if !strings.Contains(igHideSoft.Data, `"type":"hide"`) {
		t.Fatalf("unexpected in-game soft hide: %s", igHideSoft.Data)
	}

	// 6. 先重新推一帧再关回 overlayEmit=false：立即推 hide(target:"in-game", destroy:true)
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		ChampionID:  145,
		OverlayEmit: true,
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       5,
			Visible:   true,
			Round:     4,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		},
	})
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"round":4`)
	})

	a.SetMayhemInGameOverlayEmit(false)
	igHide := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	if !strings.Contains(igHide.Data, `"type":"hide"`) {
		t.Fatalf("unexpected in-game hide: %s", igHide.Data)
	}
}

func TestR325W3T13EmbeddedChampOverlayStaticRoute(t *testing.T) {
	webFS, err := fs.Sub(embedded, "web")
	if err != nil {
		t.Fatalf("fs.Sub(embedded, web) failed: %v", err)
	}
	a := r175App(t)
	a.token = "r325-t13-static"
	handler := securityHeaders(a.newLocalUIMux(webFS))
	for _, targetPath := range []string{"/mayhem-champ-overlay.html", "/mayhem-champ-overlay.js", "/mayhem-champ-overlay.css"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, targetPath, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d), want 200 non-empty", targetPath, rec.Code, rec.Body.Len())
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
			t.Fatalf("GET %s missing strict CSP: %q", targetPath, csp)
		}
	}
}

// TestR325W3T15OverlayStreamStaleWindowProbeIgnored 覆盖 W3-wave2-rereview N-1：
// 1. 选人期内滞后的旧 evalSeq 窗口探测返回 !windowUsable 时，不得覆盖新 evalSeq 的可见状态或误广播 hide；
// 2. 最后一个 SSE 连接断开清空缓存后，滞后返回的 !windowUsable 探测不得回写 lastChampFrame。
func TestR325W3T15OverlayStreamStaleWindowProbeIgnored(t *testing.T) {
	makeReadyHub := func(t *testing.T) (*mayhemOverlayHub, *mayhemOverlaySubscriber) {
		t.Helper()
		a := r175App(t)
		hub := a.mayhemOverlayHub()
		sub := newMayhemOverlaySubscriber()
		session := newR325T13SampleChampSession(9601)
		lite := champSelectLiteFromSession(session)
		hub.mu.Lock()
		hub.subscribers[sub] = struct{}{}
		hub.inChampSelect = true
		hub.evalSeq = 1
		hub.cache = mayhemOverlayChampCache{
			hasLite:       true,
			lite:          lite,
			flowChecked:   true,
			flowConfirmed: true,
			hasInsight:    true,
			insight:       newR325T13SampleInsight(),
			stylesChampID: 145,
			hasStyles:     true,
			styles:        newR325T13SampleStyles(145).Styles,
		}
		hub.mu.Unlock()
		return hub, sub
	}

	t.Run("旧evalSeq滞后不可用探测不覆盖新可见帧也不误广播hide", func(t *testing.T) {
		hub, sub := makeReadyHub(t)

		oldProbeEntered := make(chan struct{})
		releaseOldProbe := make(chan struct{})
		var probeCalls atomic.Int32
		hub.mu.Lock()
		hub.probeClientWindow = func() (MayhemClientWindow, bool) {
			if probeCalls.Add(1) == 1 {
				close(oldProbeEntered)
				<-releaseOldProbe
				return MayhemClientWindow{}, false
			}
			return MayhemClientWindow{
				Found:      true,
				Visible:    true,
				Foreground: true,
				ClientRect: MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},
			}, true
		}
		hub.mu.Unlock()

		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			hub.publishChampSelectWithWindowProbe(1)
		}()
		<-oldProbeEntered

		// 推进至新 evalSeq=2 并立即完成一次可用窗口探测，发布可见选人帧。
		hub.mu.Lock()
		hub.evalSeq = 2
		hub.mu.Unlock()
		hub.publishChampSelectWithWindowProbe(2)

		initialFrames := sub.drain()
		if len(initialFrames) != 1 || !strings.Contains(string(initialFrames[0]), `"type":"champ-select"`) {
			t.Fatalf("expected 1 visible champ-select frame from seq=2, got %d frames", len(initialFrames))
		}

		// 放行滞后的 seq=1 探测（返回 !windowUsable），验证不会覆写 activeVisible/lastChampFrame 或广播 hide。
		close(releaseOldProbe)
		<-oldDone

		hub.mu.Lock()
		activeVisible := hub.cache.activeVisible
		lastFrame := string(hub.cache.lastChampFrame)
		hub.mu.Unlock()
		if !activeVisible || !strings.Contains(lastFrame, `"type":"champ-select"`) {
			t.Fatalf("stale !windowUsable probe clobbered active state: visible=%v lastFrame=%s", activeVisible, lastFrame)
		}
		if extra := sub.drain(); len(extra) != 0 {
			t.Fatalf("stale !windowUsable probe must not broadcast hide, got %d extra frames: %s", len(extra), string(extra[0]))
		}
	})

	t.Run("末连接断开清缓存后滞后不可用探测不回写lastChampFrame", func(t *testing.T) {
		hub, sub := makeReadyHub(t)

		oldProbeEntered := make(chan struct{})
		releaseOldProbe := make(chan struct{})
		hub.mu.Lock()
		hub.probeClientWindow = func() (MayhemClientWindow, bool) {
			close(oldProbeEntered)
			<-releaseOldProbe
			return MayhemClientWindow{}, false
		}
		hub.mu.Unlock()

		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			hub.publishChampSelectWithWindowProbe(1)
		}()
		<-oldProbeEntered

		// 模拟末个 SSE 连接断开并完成缓存归零。
		hub.mu.Lock()
		delete(hub.subscribers, sub)
		hub.evalSeq++
		hub.inChampSelect = false
		hub.cache = mayhemOverlayChampCache{}
		hub.mu.Unlock()

		close(releaseOldProbe)
		<-oldDone

		hub.mu.Lock()
		leakedVisible := hub.cache.activeVisible
		leakedLen := len(hub.cache.lastChampFrame)
		hub.mu.Unlock()
		if leakedVisible || leakedLen > 0 {
			t.Fatalf("stale !windowUsable probe after last disconnect rewrote cache: visible=%v lastFrameLen=%d",
				leakedVisible, leakedLen)
		}
		if extra := sub.drain(); len(extra) != 0 {
			t.Fatalf("disconnected subscriber must receive 0 frames, got %d", len(extra))
		}
	})
}
