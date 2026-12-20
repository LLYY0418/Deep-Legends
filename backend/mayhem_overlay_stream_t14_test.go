package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestT14MayhemWindowForegroundOwnerClassification 验证前台归属分类纯函数与客户端 PID 集合缓存逻辑：
// 客户端主窗 / 同进程子窗 / LeagueClient 兄弟进程均归为 client；叠加窗归为 overlay；空句柄归为 none；其他窗口（含本软件主窗口）归为 other。
func TestT14MayhemWindowForegroundOwnerClassification(t *testing.T) {
	clientPIDs := map[uint32]bool{1001: true, 1002: true}

	cases := []struct {
		name      string
		hwnd      uintptr
		fg        uintptr
		clientPID uint32
		fgPID     uint32
		isOverlay bool
		wantFG    bool
		wantOwner string
	}{
		{
			name:      "客户端主窗在前台",
			hwnd:      0x100,
			fg:        0x100,
			clientPID: 1001,
			fgPID:     0,
			wantFG:    true,
			wantOwner: MayhemForegroundOwnerClient,
		},
		{
			name:      "客户端同进程其他弹窗在前台",
			hwnd:      0x100,
			fg:        0x101,
			clientPID: 1001,
			fgPID:     1001,
			wantFG:    true,
			wantOwner: MayhemForegroundOwnerClient,
		},
		{
			name:      "LeagueClient 兄弟进程窗口在前台",
			hwnd:      0x100,
			fg:        0x102,
			clientPID: 1001,
			fgPID:     1002,
			wantFG:    true,
			wantOwner: MayhemForegroundOwnerClient,
		},
		{
			name:      "本软件不可激活叠加窗",
			hwnd:      0x100,
			fg:        0x200,
			clientPID: 1001,
			fgPID:     2001,
			isOverlay: true,
			wantFG:    false,
			wantOwner: MayhemForegroundOwnerOverlay,
		},
		{
			name:      "切换瞬间前台句柄为空",
			hwnd:      0x100,
			fg:        0,
			clientPID: 1001,
			fgPID:     0,
			wantFG:    false,
			wantOwner: MayhemForegroundOwnerNone,
		},
		{
			name:      "本软件主窗口或其他应用在前台",
			hwnd:      0x100,
			fg:        0x300,
			clientPID: 1001,
			fgPID:     3001,
			wantFG:    false,
			wantOwner: MayhemForegroundOwnerOther,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotFG, gotOwner := classifyMayhemClientForegroundOwner(tc.hwnd, tc.fg, tc.clientPID, tc.fgPID, clientPIDs, tc.isOverlay)
			if gotFG != tc.wantFG || gotOwner != tc.wantOwner {
				t.Fatalf("classifyMayhemClientForegroundOwner() = (%v, %q), want (%v, %q)", gotFG, gotOwner, tc.wantFG, tc.wantOwner)
			}
		})
	}

	// 验证向后兼容：未填 ForegroundOwner 时按 Foreground 布尔值回退为 client / other。
	if got := normalizeMayhemClientForegroundOwner(MayhemClientWindow{Foreground: true}); got != MayhemForegroundOwnerClient {
		t.Fatalf("legacy Foreground=true should normalize to client, got %q", got)
	}
	if got := normalizeMayhemClientForegroundOwner(MayhemClientWindow{Foreground: false}); got != MayhemForegroundOwnerOther {
		t.Fatalf("legacy Foreground=false should normalize to other, got %q", got)
	}

	// 验证句柄缓存同步维护 clientPIDs 并在失效时清空。
	var cache mayhemClientWindowCache
	visibleMain := mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, HasClientArea: true}
	if !cache.storeIfCacheable(0x100, 1001, visibleMain) {
		t.Fatalf("expected cache store success")
	}
	cache.setClientPIDsIfMatch(0x100, map[uint32]bool{1001: true, 1002: true})
	snap := cache.snapshotClientPIDs()
	if !snap[1001] || !snap[1002] {
		t.Fatalf("expected cached clientPIDs to include 1001 and 1002, got %+v", snap)
	}
	cache.invalidateIfMatch(0x100, 1001)
	if snapAfter := cache.snapshotClientPIDs(); len(snapAfter) != 0 {
		t.Fatalf("expected clientPIDs cleared after invalidate, got %+v", snapAfter)
	}
}

// TestT14ChampSelectOverlayHideSyncAndDiagnostics 验证选人浮层前台撤下同步与诊断字段：
// 1. 前台变「其他」→ 同一次探测即发 hide，记录 hide_reason=foreground_other、foreground_loss_to_hide_ms=0；
// 2. 句柄为空 <200ms 不闪且不刷日志，>=200ms 撤下并记录 hide_reason=foreground_none_timeout、foreground_loss_to_hide_ms=220；
// 3. 客户端进程其他窗口或叠加窗在前台仍保持显示不撤下；
// 4. 客户端不可见/关闭/最小化当次立即撤下。
func TestT14ChampSelectOverlayHideSyncAndDiagnostics(t *testing.T) {
	a := r175App(t)
	hub := a.mayhemOverlayHub()

	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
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
	curOK := true

	sub := newMayhemOverlaySubscriber()
	lite := champSelectLiteFromSession(newR325T13SampleChampSession(941401))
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
		return curWin, curOK
	}
	hub.cache.hasLite = true
	hub.cache.lite = lite
	hub.cache.flowConfirmed = true
	hub.cache.flowSession = newR325T13MayhemFlow(941401)
	hub.mu.Unlock()

	// 1. 初始显示
	hub.publishChampSelectWithWindowProbe(1)
	if frames := sub.drain(); len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"champ-select"`) {
		t.Fatalf("expected initial champ-select frame, got %d", len(frames))
	}

	// 2. 前台变为本软件叠加窗（overlay）→ 保持显示不撤下
	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerOverlay
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	if frames := sub.drain(); len(frames) != 0 {
		t.Fatalf("overlay foreground must not hide overlay, got %s", string(frames[0]))
	}

	// 3. 前台变「其他」（如浏览器或本软件主窗口）→ 同一次探测立即发 hide
	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerOther
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	frames := sub.drain()
	if len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"hide"`) || strings.Contains(string(frames[0]), `"destroy":true`) {
		t.Fatalf("foreground=other must emit soft hide immediately on same probe, got %v", frames)
	}

	diags := readT02OverlayDecisionDiagnostics(t, a)
	if len(diags) == 0 {
		t.Fatalf("expected decision diagnostic on foreground=other hide")
	}
	lastDiag := diags[len(diags)-1]
	winMap, _ := lastDiag["window"].(map[string]any)
	if lastDiag["reason"] != "window_unusable" || winMap["hide_reason"] != "foreground_other" || winMap["foreground_loss_to_hide_ms"] != float64(0) {
		t.Fatalf("unexpected diagnostic for foreground=other hide: %+v", lastDiag)
	}

	// 4. 恢复客户端前台显示，再测试句柄为空（none）：<200ms 不撤下也不刷日志，>=200ms 撤下并记录耗时
	advance(10 * time.Second)
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()
	diagCountBeforeNone := len(readT02OverlayDecisionDiagnostics(t, a))

	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerNone
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	advance(50 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	advance(100 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	if got := sub.drain(); len(got) != 0 {
		t.Fatalf("null foreground <200ms must not hide, got %s", string(got[0]))
	}
	if gotCount := len(readT02OverlayDecisionDiagnostics(t, a)); gotCount != diagCountBeforeNone {
		t.Fatalf("null foreground grace window must not spam diagnostics: before=%d after=%d", diagCountBeforeNone, gotCount)
	}

	// 推进到 220ms（>= 200ms）→ 撤下并写入超时诊断
	advance(70 * time.Millisecond)
	hub.publishChampSelectWithWindowProbe(1)
	frames = sub.drain()
	if len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"hide"`) {
		t.Fatalf("null foreground >=200ms must emit soft hide, got %v", frames)
	}
	diags = readT02OverlayDecisionDiagnostics(t, a)
	lastDiag = diags[len(diags)-1]
	winMap, _ = lastDiag["window"].(map[string]any)
	if winMap["hide_reason"] != "foreground_none_timeout" || winMap["foreground_loss_to_hide_ms"] != float64(220) {
		t.Fatalf("expected foreground_none_timeout with 220ms, got %+v", lastDiag)
	}

	// 5. 恢复显示后，客户端窗口不可见/关闭 → 当次立即撤下
	advance(10 * time.Second)
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()

	winMu.Lock()
	curWin.Visible = false
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerNone
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	if got := sub.drain(); len(got) != 1 || !strings.Contains(string(got[0]), `"type":"hide"`) {
		t.Fatalf("invisible client window must hide immediately, got %v", got)
	}
}

// TestT14PhaseLeaveHidesImmediatelyWithoutWaitingForProbeOrNetwork 验证对局阶段离开选人（GameStart/InProgress/Lobby）
// 时无需等待正在阻塞的窗口探测或任何网络请求，订阅者立即收到 hide(destroy:true)。
func TestT14PhaseLeaveHidesImmediatelyWithoutWaitingForProbeOrNetwork(t *testing.T) {
	for _, phase := range []string{"GameStart", "InProgress", "Lobby"} {
		t.Run(phase, func(t *testing.T) {
			a := r175App(t)
			var netCalls atomic.Int32
			client := &LCUClient{
				baseURL: "https://127.0.0.1:29999",
				token:   "t14-phase-leave",
				http: &http.Client{
					Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						netCalls.Add(1)
						return r325JSONResp(http.StatusInternalServerError, `{}`), nil
					}),
				},
			}
			a.lcu = client
			a.connected = true

			hub := a.mayhemOverlayHub()
			probeEntered := make(chan struct{}, 1)
			releaseProbe := make(chan struct{})
			var blockProbe atomic.Bool

			sub := newMayhemOverlaySubscriber()
			lite := champSelectLiteFromSession(newR325T13SampleChampSession(941402))
			hub.mu.Lock()
			hub.subscribers[sub] = struct{}{}
			hub.inChampSelect = true
			hub.evalSeq = 1
			hub.pollInterval = 15 * time.Millisecond
			hub.visiblePollInterval = 15 * time.Millisecond
			hub.probeClientWindow = func() (MayhemClientWindow, bool) {
				if blockProbe.Load() {
					select {
					case probeEntered <- struct{}{}:
					default:
					}
					<-releaseProbe
				}
				return MayhemClientWindow{
					Found:           true,
					Visible:         true,
					Foreground:      true,
					ForegroundOwner: MayhemForegroundOwnerClient,
					ScaleFactor:     1.0,
					ClientRect:      MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900},
				}, true
			}
			hub.cache.hasLite = true
			hub.cache.lite = lite
			hub.cache.flowConfirmed = true
			hub.cache.flowSession = newR325T13MayhemFlow(941402)
			hub.mu.Unlock()

			// 先显示并启动轮询，随后让下一次探测阻塞住
			hub.publishChampSelectWithWindowProbe(1)
			_ = sub.drain()
			select { // 清掉首帧留下的通知信号
			case <-sub.notify:
			default:
			}
			blockProbe.Store(true)
			hub.ensureWindowPoller()
			select {
			case <-probeEntered:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for poller probe to start")
			}

			// 在探测阻塞期间切走阶段：即使 releaseProbe 未放行，订阅者也必须立刻收到 destroy:true
			doneLeave := make(chan struct{})
			go func() {
				hub.handleAppEvent(context.Background(), "gameflow:"+phase)
				close(doneLeave)
			}()

			select {
			case <-sub.notify:
			case <-time.After(300 * time.Millisecond):
				close(releaseProbe)
				t.Fatalf("phase leave (%s) must enqueue hide immediately without waiting for blocked window probe", phase)
			}
			frames := sub.drain()
			if len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"hide"`) || !strings.Contains(string(frames[0]), `"destroy":true`) {
				close(releaseProbe)
				t.Fatalf("expected immediate hide destroy:true on phase %s, got %v", phase, frames)
			}
			if netCalls.Load() != 0 {
				close(releaseProbe)
				t.Fatalf("phase leave (%s) must not trigger network requests, got %d", phase, netCalls.Load())
			}

			close(releaseProbe)
			select {
			case <-doneLeave:
			case <-time.After(time.Second):
				t.Fatalf("leaveChampSelect did not finish after probe unblocked")
			}
		})
	}
}

// TestT14ResumeForegroundUsesCacheWithoutSkeletonOrRefetch 验证切走再回到客户端后：
// 立即重新显示、沿用缓存不重新拉取洞察与流派数据、不闪骨架（loading=false）。
func TestT14ResumeForegroundUsesCacheWithoutSkeletonOrRefetch(t *testing.T) {
	a := r175App(t)
	const gameID int64 = 941403
	session := newR325T13SampleChampSession(gameID)
	flow := newR325T13MayhemFlow(gameID)

	client := &LCUClient{
		baseURL: "https://127.0.0.1:29999",
		token:   "t14-resume-cache",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					return r325JSONResp(http.StatusOK, `"ChampSelect"`), nil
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
	var styleCalls atomic.Int32
	var winMu sync.Mutex
	curWin := MayhemClientWindow{
		Found:           true,
		Visible:         true,
		Foreground:      true,
		ForegroundOwner: MayhemForegroundOwnerClient,
		ScaleFactor:     1.0,
		ClientRect:      MayhemWindowRect{X: 100, Y: 100, W: 1600, H: 900},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.pollInterval = 40 * time.Millisecond
	hub.visiblePollInterval = 20 * time.Millisecond
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		winMu.Lock()
		defer winMu.Unlock()
		return curWin, true
	}
	hub.loadInsightFn = func(_ context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
		insightCalls.Add(1)
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(_ context.Context, champID int) (MayhemStylesResult, error) {
		styleCalls.Add(1)
		return newR325T13SampleStyles(champID), nil
	}
	hub.mu.Unlock()

	sub, _, _, _, accepted := hub.subscribe()
	if !accepted {
		t.Fatalf("subscribe rejected")
	}
	defer hub.unsubscribe(sub)
	hub.triggerSync(true) // 与 SSE 入口首个订阅者的行为一致

	// 等待首次完整非骨架帧落地
	deadline := time.Now().Add(2 * time.Second)
	var readyMsg MayhemOverlayChampSelectMessage
	ready := false
	for time.Now().Before(deadline) {
		for _, raw := range sub.drain() {
			var m MayhemOverlayChampSelectMessage
			if json.Unmarshal(raw, &m) == nil && m.Type == mayhemOverlayTargetChampSelect && !m.Loading && m.Insight != nil {
				readyMsg = m
				ready = true
			}
		}
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready || !readyMsg.Visible {
		t.Fatalf("expected initial ready champ-select frame")
	}
	if insightCalls.Load() != 1 || styleCalls.Load() != 1 {
		t.Fatalf("expected 1 insight and 1 style call initially, got insight=%d styles=%d", insightCalls.Load(), styleCalls.Load())
	}

	// 切到其他窗口 → 等待轮询发出 soft hide
	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerOther
	winMu.Unlock()

	deadline = time.Now().Add(time.Second)
	gotHide := false
	for time.Now().Before(deadline) {
		for _, raw := range sub.drain() {
			if strings.Contains(string(raw), `"type":"hide"`) {
				gotHide = true
			}
		}
		if gotHide {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gotHide {
		t.Fatalf("expected hide after switching to other window")
	}

	// 切回客户端 → 立即恢复显示，且不闪骨架、不重新拉取数据
	winMu.Lock()
	curWin.Foreground = true
	curWin.ForegroundOwner = MayhemForegroundOwnerClient
	winMu.Unlock()

	deadline = time.Now().Add(time.Second)
	var resumedMsg MayhemOverlayChampSelectMessage
	resumed := false
	for time.Now().Before(deadline) {
		for _, raw := range sub.drain() {
			var m MayhemOverlayChampSelectMessage
			if json.Unmarshal(raw, &m) == nil && m.Type == mayhemOverlayTargetChampSelect {
				if m.Loading {
					t.Fatalf("resumed frame must not flash skeleton (loading=true): %s", string(raw))
				}
				resumedMsg = m
				resumed = true
			}
		}
		if resumed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !resumed || !resumedMsg.Visible || resumedMsg.Insight == nil || len(resumedMsg.Styles) == 0 {
		t.Fatalf("expected resumed champ-select frame with cached insight & styles, got %+v", resumedMsg)
	}
	if insightCalls.Load() != 1 || styleCalls.Load() != 1 {
		t.Fatalf("resuming foreground must reuse cache without refetch, got insight=%d styles=%d", insightCalls.Load(), styleCalls.Load())
	}
}

// TestT14WindowPollIntervalAdaptsToVisibility 验证窗口轮询间隔随浮层显示状态动态切换：
// 默认值已显示为 50ms、未显示为 150ms；实际轮询速率在已显示态显著高于未显示态。
func TestT14WindowPollIntervalAdaptsToVisibility(t *testing.T) {
	a := r175App(t)
	hub := a.mayhemOverlayHub()

	// 1. 验证默认配置下未显示 150ms、已显示 50ms
	if got := hub.currentWindowPollInterval(); got != 150*time.Millisecond {
		t.Fatalf("default hidden poll interval = %v, want 150ms", got)
	}
	hub.mu.Lock()
	hub.cache.activeVisible = true
	hub.mu.Unlock()
	if got := hub.currentWindowPollInterval(); got != 50*time.Millisecond {
		t.Fatalf("default visible poll interval = %v, want 50ms", got)
	}
	hub.mu.Lock()
	hub.cache.activeVisible = false
	hub.mu.Unlock()

	// 2. 验证运行中轮询器按显示状态动态切换速率
	var probeCount atomic.Int32
	var winMu sync.Mutex
	curWin := MayhemClientWindow{
		Found:           true,
		Visible:         true,
		Foreground:      true,
		ForegroundOwner: MayhemForegroundOwnerClient,
		ScaleFactor:     1.0,
		ClientRect:      MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900},
	}

	sub := newMayhemOverlaySubscriber()
	lite := champSelectLiteFromSession(newR325T13SampleChampSession(941404))
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.inChampSelect = true
	hub.evalSeq = 1
	hub.pollInterval = 250 * time.Millisecond
	hub.visiblePollInterval = 20 * time.Millisecond
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		probeCount.Add(1)
		winMu.Lock()
		defer winMu.Unlock()
		return curWin, true
	}
	hub.cache.hasLite = true
	hub.cache.lite = lite
	hub.cache.flowConfirmed = true
	hub.cache.flowSession = newR325T13MayhemFlow(941404)
	hub.mu.Unlock()

	// 先进入可见态并启动轮询，在 300ms 窗口内应有多次探测（Windows 时钟粒度下也有约 9 次）
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()
	probeCount.Store(0)
	hub.ensureWindowPoller()
	defer hub.hideAndStopChampSelect(true, false)

	time.Sleep(300 * time.Millisecond)
	visibleProbes := probeCount.Load()
	if visibleProbes < 4 {
		t.Fatalf("expected frequent polling (~20ms) while overlay is visible, got only %d probes in 300ms", visibleProbes)
	}

	// 切到其他窗口隐藏浮层 → 轮询立即切回 250ms 慢速，接下来 300ms 内应显著减少（1-2 次）
	winMu.Lock()
	curWin.Foreground = false
	curWin.ForegroundOwner = MayhemForegroundOwnerOther
	winMu.Unlock()
	hub.publishChampSelectWithWindowProbe(1)
	_ = sub.drain()

	time.Sleep(50 * time.Millisecond) // 让切换前残留的 tick 先走完
	probeCount.Store(0)
	time.Sleep(300 * time.Millisecond)
	hiddenProbes := probeCount.Load()
	if hiddenProbes >= visibleProbes || hiddenProbes > 3 {
		t.Fatalf("expected slower polling (~250ms) while overlay is hidden, got hidden=%d visible=%d", hiddenProbes, visibleProbes)
	}
}
