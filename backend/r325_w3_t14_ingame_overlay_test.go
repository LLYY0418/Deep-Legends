package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// R325 W3 T14：局内卡片叠加页后端接通与端到端测试。
// 覆盖：
// 1. 显式关闭内部开关时零副作用（overlayEmit=false、不注册回调、零请求、零子进程、零窗口/零 SSE 帧）；
// 2. 生产默认接通后经 T11 监管器管道 → 回调 → T13/T14 适配富化 → SSE in-game 完整推送（overlayRect + clientRectDip + 推荐角标 + 流派契合 + 样本不足 + 单卡刷新清旧 + 动态子开关）；
// 3. Visible:false 软隐藏（保留英雄查表缓存）与离开对局（gameflow 离开 / 监管器停机）彻底销毁并清理缓存；
// 4. 离线 ARAMKit 夹具富化、异步预热零阻塞补推以及嵌入静态叠加页路由与 CSP。

func TestR325W3T14InternalSwitchExplicitOffZeroSideEffects(t *testing.T) {
	t.Setenv(mayhemInGameOverlayInternalEnv, "")
	if enabled, source := mayhemInGameOverlayConfig(); !enabled || source != "default" {
		t.Fatalf("blank %s resolved to %v (%s), want true (default)", mayhemInGameOverlayInternalEnv, enabled, source)
	}
	for _, falsy := range []string{"0", "false", "FALSE", "off", "OFF"} {
		t.Setenv(mayhemInGameOverlayInternalEnv, falsy)
		if enabled, source := mayhemInGameOverlayConfig(); enabled || source != "env" {
			t.Fatalf("%s=%q resolved to %v (%s), want false (env)", mayhemInGameOverlayInternalEnv, falsy, enabled, source)
		}
	}
	for _, truthy := range []string{"1", "true", "TRUE", "yes", "on", "no", "random", " off "} {
		t.Setenv(mayhemInGameOverlayInternalEnv, truthy)
		if enabled, source := mayhemInGameOverlayConfig(); !enabled || source != "env" {
			t.Fatalf("%s=%q resolved to %v (%s), want true (env)", mayhemInGameOverlayInternalEnv, truthy, enabled, source)
		}
	}
	// 显式关闭后启动监管器：overlayEmit=false、不注册全局回调、不提前建 hub。
	t.Setenv(mayhemInGameOverlayInternalEnv, "off")
	SetMayhemInGameStateHandler(nil)
	defer SetMayhemInGameStateHandler(nil)
	defer RegisterMayhemRuntimeStatusProvider(nil)

	a := r175App(t)
	a.token = "r325-t14-off-token"
	// 关闭用户海斗助手设置开关，验证零子进程、零请求、零窗口。
	allOff := defaultMayhemAssistSettings()
	allOff.Enabled = false
	setCachedMayhemAssistSettings(a.storage, allOff)

	ctx, cancel := context.WithCancel(context.Background())
	a.startMayhemRecognizerSupervisor(ctx)
	defer func() {
		cancel()
		a.stopMayhemRecognizerSupervisor("test-end")
	}()

	if a.mayhemRecognizer == nil {
		t.Fatalf("expected mayhemRecognizer supervisor initialized")
	}
	if got := a.mayhemRecognizer.OverlayMode(); got != MayhemOverlayModeLogOnly {
		t.Fatalf("OverlayMode = %q, want %q", got, MayhemOverlayModeLogOnly)
	}
	if a.mayhemRecognizer.overlayEmitSource != "env" {
		t.Fatalf("explicit off must record env source")
	}
	if currentMayhemInGameStateHandler() != nil {
		t.Fatalf("explicit off must not register MayhemInGameStateHandler")
	}
	if a.existingMayhemOverlayHub() != nil {
		t.Fatalf("explicit off must not eagerly create mayhemOverlayHub")
	}

	// 3. 即使已连接 SSE，模拟局内识别状态与发布调用也必须零数据请求、零 SSE 帧。
	hub := a.mayhemOverlayHub()
	var heroLoadCalls atomic.Int32
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.loadInGameHeroFn = func(_ context.Context, _ int) (*mayhemInGameHeroData, error) {
		heroLoadCalls.Add(1)
		return &mayhemInGameHeroData{ChampionID: 145}, nil
	}
	hub.mu.Unlock()

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		ChampionID:  145,
		Patch:       "16.23",
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       1,
			Visible:   true,
			Round:     2,
			Rarity:    MayhemRarityGold,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1029},
			},
		},
	})
	if ok := a.PublishMayhemInGameOverlayState(MayhemOverlayInGameMessage{
		Visible:   true,
		GameRect:  &MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		CardCount: 3,
	}); ok {
		t.Fatalf("PublishMayhemInGameOverlayState must return false when switch is off")
	}

	select {
	case unexpected := <-frames:
		t.Fatalf("switch off emitted unexpected SSE frame: %+v", unexpected)
	case <-time.After(120 * time.Millisecond):
	}
	if heroLoadCalls.Load() != 0 {
		t.Fatalf("switch off must trigger 0 hero data requests, got %d", heroLoadCalls.Load())
	}

	// 4. 用户关闭海斗局内卡片设置开关时，即便内部开关打开也不得启动任何识别子进程。
	var startProcCalls atomic.Int32
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		OverlayEmit:      true,
		SyncPollInterval: 30 * time.Millisecond,
		GameTickInterval: time.Hour,
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			startProcCalls.Add(1)
			return newR325T11FakePipeProc(9001), nil
		},
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry { return nil },
	})
	supCtx, supCancel := context.WithCancel(context.Background())
	sup.Start(supCtx)
	time.Sleep(100 * time.Millisecond)
	supCancel()
	sup.Stop("test-done")
	if startProcCalls.Load() != 0 {
		t.Fatalf("augmentCards disabled must spawn 0 subprocesses, got %d", startProcCalls.Load())
	}
}

func TestR325W3T14InternalSwitchDefaultEndToEndCallbackToSSE(t *testing.T) {
	t.Setenv(mayhemInGameOverlayInternalEnv, "")
	if err := os.Unsetenv(mayhemInGameOverlayInternalEnv); err != nil {
		t.Fatal(err)
	}
	SetMayhemInGameStateHandler(nil)
	defer SetMayhemInGameStateHandler(nil)
	defer RegisterMayhemRuntimeStatusProvider(nil)

	a, _ := r325T11NewTestApp(t)
	a.token = "r325-t14-on-token"

	// 1. 验证 startMayhemRecognizerSupervisor 自动读内部开关接通（再停机自动反注册）。
	bootCtx, bootCancel := context.WithCancel(context.Background())
	a.startMayhemRecognizerSupervisor(bootCtx)
	if a.mayhemRecognizer.OverlayMode() != MayhemOverlayModeOverlay {
		t.Fatalf("enabled switch OverlayMode = %q, want overlay", a.mayhemRecognizer.OverlayMode())
	}
	if a.mayhemRecognizer.overlayEmitSource != "default" {
		t.Fatalf("production startup must record default source")
	}
	if currentMayhemInGameStateHandler() == nil {
		t.Fatalf("enabled switch must register MayhemInGameStateHandler")
	}
	bootCancel()
	a.stopMayhemRecognizerSupervisor("reconfigure-for-fake-proc")
	if currentMayhemInGameStateHandler() != nil {
		t.Fatalf("stopMayhemRecognizerSupervisor must unregister handler")
	}

	// 2. 搭建可控识别子进程管道 + 真实 SSE 服务 + 英雄查表与高 DPI 游戏窗探测，验证全链路。
	var (
		mu          sync.Mutex
		shouldRun   = true
		reason      = "mayhem-in-progress"
		activeProcs []*r325T11FakePipeProc
	)
	var heroLoadCalls atomic.Int32
	heroFixture := &mayhemInGameHeroData{
		ChampionID:      145,
		Patch:           "16.23",
		ChampionWinRate: 0.536,
		AugmentNames: map[int64]string{
			1029: "尖端发明家",
			1068: "火上浇油",
			1088: "虚幻武器",
			1099: "小样本测试",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			2: {
				1029: {Tier: "S", WinRate: 0.552, PickRate: 0.124, StageRank: 2, StageTotal: 58, Games: 12000},
				1068: {Tier: "A", WinRate: 0.529, PickRate: 0.068, StageRank: 9, StageTotal: 58, Games: 6840},
				1088: {Tier: "OP", WinRate: 0.564, PickRate: 0.093, StageRank: 1, StageTotal: 58, Games: 9215},
				1099: {Tier: "C", WinRate: 0.610, PickRate: 0.004, StageRank: 50, StageTotal: 58, Games: 320}, // 样本 < 500
			},
		},
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "尖端发明家+火上浇油",
				WinRate:   0.588,
				Games:     42000,
				CoreItems: []int{6672, 3031, 3094},
				Augments: []MayhemAugmentRef{
					{ID: 1029, Name: "尖端发明家", Core: true},
					{ID: 1088, Name: "虚幻武器", Core: false},
				},
			},
			{
				Kind:      "topGames",
				Name:      "火上浇油+影焰",
				WinRate:   0.535,
				Games:     80000,
				CoreItems: []int{3115, 4645},
				Augments: []MayhemAugmentRef{
					{ID: 1068, Name: "火上浇油", Core: true},
				},
			},
		},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.loadInGameHeroFn = func(_ context.Context, champID int) (*mayhemInGameHeroData, error) {
		heroLoadCalls.Add(1)
		if champID == 145 {
			return heroFixture, nil
		}
		return nil, nil
	}
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			DPI:           144,
			ScaleFactor:   1.5,
			ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1280, H: 720},
			WindowMode:    MayhemWindowModeBorderless,
		}, true
	}
	hub.mu.Unlock()

	procStarted := make(chan *r325T11FakePipeProc, 2)
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		OverlayEmit:      true,
		SyncPollInterval: 30 * time.Millisecond,
		GameTickInterval: time.Hour,
		StopGraceTimeout: 300 * time.Millisecond,
		BuildCatalog:     func(_ context.Context) []MayhemCatalogEntry { return nil },
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			mu.Lock()
			run, rsn := shouldRun, reason
			mu.Unlock()
			ui := a.mayhemAssistSettings()
			return MayhemRecognizerMatchDecision{
				ShouldRun:  run,
				Reason:     rsn,
				GameID:     20261209,
				GameIDHash: "a1b2c3d4e5f60708",
				ChampionID: 145,
				Patch:      "16.23",
				WindowMode: MayhemWindowModeBorderless,
				SessionKey: "game:20261209",
				Settings: MayhemRecognizerSettings{
					AugmentCards:   ui.Effective("augmentCards"),
					RecommendBadge: ui.Effective("recommendBadge"),
					StyleFitHint:   ui.Effective("styleFitHint"),
				},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			proc := newR325T11FakePipeProc(7701)
			mu.Lock()
			activeProcs = append(activeProcs, proc)
			mu.Unlock()
			// 消费 stdin 防止阻塞，收到 stop 后优雅关闭 stdout 与退出。
			go func(p *r325T11FakePipeProc) {
				reader := NewMayhemRecognizerLineReader(p.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil {
						p.finish(nil)
						return
					}
					if cmd.Cmd == MayhemCmdStop {
						p.finish(nil)
						return
					}
				}
			}(proc)
			procStarted <- proc
			return proc, nil
		},
	})
	a.mayhemRecognizer = sup
	a.configureMayhemInGameOverlay(true)
	defer a.configureMayhemInGameOverlay(false)

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE failed: %v", err)
	}
	defer resp.Body.Close()
	frames := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

	supCtx, supCancel := context.WithCancel(context.Background())
	defer func() {
		supCancel()
		sup.Stop("test-cleanup")
	}()
	sup.Start(supCtx)

	var proc *r325T11FakePipeProc
	select {
	case proc = <-procStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for fake recognizer process start")
	}

	writeEvent := func(v any) {
		t.Helper()
		if err := WriteMayhemRecognizerLine(proc.stdoutW, v); err != nil {
			t.Fatalf("write fake stdout failed: %v", err)
		}
	}

	writeEvent(MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: 7701, CaptureEngine: "bitblt", Templates: 243})
	r325T11WaitCondition(t, 2*time.Second, "supervisor running", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateRunning
	})

	// 场景 1：模拟第 2 轮三选一出现（2 张样本充足 + 1 张样本不足 <500）。
	writeEvent(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       1,
		Visible:   true,
		Trigger:   MayhemTriggerAppear,
		Round:     2,
		Rarity:    MayhemRarityGold,
		CardCount: 3,
		GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		Slots: []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1029, Method: MayhemMethodIcon, Confidence: 0.96},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1068, Method: MayhemMethodCache, Confidence: 1.0},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1099, Method: MayhemMethodOCR, Confidence: 0.92},
		},
	})

	f1 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`)
	})
	var ig1 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f1.Data), &ig1); err != nil {
		t.Fatalf("unmarshal ig1 failed: %v", err)
	}
	if ig1.OverlayRect == nil || *ig1.OverlayRect != (MayhemWindowRect{X: 431, Y: 70, W: 1058, H: 111}) {
		t.Fatalf("ig1.OverlayRect = %+v, want {431 70 1058 111}", ig1.OverlayRect)
	}
	if ig1.ClientRectDip == nil || *ig1.ClientRectDip != (MayhemWindowRect{X: 0, Y: 0, W: 1280, H: 720}) {
		t.Fatalf("ig1.ClientRectDip = %+v, want {0 0 1280 720}", ig1.ClientRectDip)
	}
	if ig1.Foreground == nil || !*ig1.Foreground {
		t.Fatalf("ig1.Foreground = %v, want true", ig1.Foreground)
	}
	if len(ig1.Cards) != 3 {
		t.Fatalf("ig1 cards len = %d, want 3", len(ig1.Cards))
	}
	// 槽 0 尖端发明家：胜率 55.2%，较均值 +1.6%，契合流派含前 2 件核心装。
	c0 := ig1.Cards[0]
	if c0.Name != "尖端发明家" || c0.Tier != "S" || c0.WinRate == nil || math.Abs(*c0.WinRate-0.552) > 1e-6 ||
		c0.DeltaWinRate == nil || math.Abs(*c0.DeltaWinRate-0.016) > 1e-6 ||
		c0.StageRank != 2 || c0.StageTotal != 58 || c0.Games != 12000 {
		t.Fatalf("card[0] unexpected: %+v", c0)
	}
	if c0.StyleFit == nil || c0.StyleFit.Name != "尖端发明家+火上浇油" || len(c0.StyleFit.CoreItems) != 2 || c0.StyleFit.CoreItems[0] != 6672 {
		t.Fatalf("card[0].StyleFit unexpected: %+v", c0.StyleFit)
	}
	// 槽 1 火上浇油：非推荐，较均值负值。
	c1 := ig1.Cards[1]
	if c1.Recommended || c1.WinRate == nil || math.Abs(*c1.WinRate-0.529) > 1e-6 || c1.DeltaWinRate == nil || *c1.DeltaWinRate >= 0 {
		t.Fatalf("card[1] unexpected: %+v", c1)
	}
	// R328 D16：槽 2（320 场 > 0，原始胜率 61.0%）不再隐藏胜率，界面下发原始胜率，按贝叶斯收缩（m=200）参与推荐排序。
	c2 := ig1.Cards[2]
	if c2.WinRate == nil || math.Abs(*c2.WinRate-0.610) > 1e-6 || c2.Games != 320 || !c2.Recommended || c0.Recommended {
		t.Fatalf("D16: card[2] (320 games, 61.0%%) must emit raw winRate and win shrunk recommendation: c0=%+v c2=%+v", c0, c2)
	}
	if heroLoadCalls.Load() != 1 {
		t.Fatalf("expected hero loader called once and cached, got %d", heroLoadCalls.Load())
	}

	// 场景 2：点击槽 0 刷新 → 槽 0 立即清旧进入 loading；按 D9 有任意槽为 loading 时整组不亮推荐角标，已识别槽 1 照常显示胜率与流派；复用缓存零额外查表。
	writeEvent(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       2,
		Visible:   true,
		Trigger:   MayhemTriggerReroll,
		Round:     2,
		Rarity:    MayhemRarityGold,
		CardCount: 3,
		GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		Slots: []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusLoading, AugmentID: 0},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1068},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1099},
		},
	})
	f2 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"status":"loading"`)
	})
	var ig2 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f2.Data), &ig2); err != nil {
		t.Fatalf("unmarshal ig2 failed: %v", err)
	}
	if ig2.Cards[0].WinRate != nil || ig2.Cards[0].Recommended || ig2.Cards[0].StyleFit != nil {
		t.Fatalf("loading slot must clear all old fields: %+v", ig2.Cards[0])
	}
	if ig2.Cards[1].WinRate == nil || math.Abs(*ig2.Cards[1].WinRate-0.529) > 1e-6 || ig2.Cards[1].StyleFit == nil {
		t.Fatalf("ready slot 1 must keep stats & styleFit while slot 0 is loading: %+v", ig2.Cards[1])
	}
	for _, c := range ig2.Cards {
		if c.Recommended {
			t.Fatalf("D9: no card may show recommended while any slot is loading: %+v", ig2.Cards)
		}
	}
	if heroLoadCalls.Load() != 1 {
		t.Fatalf("reroll must reuse cached hero data, got %d loads", heroLoadCalls.Load())
	}

	// 场景 3（R328 D17 Hub 槽位保护）：槽 0 刷新为虚幻武器（1088），槽 2 已知（1099）但收到异常 unknown →
	// Hub 层拒绝用 unknown 覆盖已知槽 2，自动保留槽 2=1099，避免叠加层闪退成「未识别」。
	writeEvent(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       3,
		Visible:   true,
		Trigger:   MayhemTriggerReroll,
		Round:     2,
		Rarity:    MayhemRarityGold,
		CardCount: 3,
		GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		Slots: []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1088},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1068},
			{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
		},
	})
	f3 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"augmentId":1088`)
	})
	var ig3 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f3.Data), &ig3); err != nil {
		t.Fatalf("unmarshal ig3 failed: %v", err)
	}
	if ig3.Cards[0].Tier != "OP" || ig3.Cards[0].WinRate == nil || ig3.Cards[2].Status != MayhemSlotStatusReady || ig3.Cards[2].AugmentID != 1099 {
		t.Fatalf("D17: Hub slot guard must reject unknown overwrite on known slot 2 (1099): %+v", ig3.Cards)
	}

	// 场景 3b：槽 2 更新为 1029（全部槽大样本 ready）→ 唯一推荐角标落在槽 0 虚幻武器（OP 56.4%）。
	writeEvent(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       4,
		Visible:   true,
		Trigger:   MayhemTriggerUpdate,
		Round:     2,
		Rarity:    MayhemRarityGold,
		CardCount: 3,
		GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		Slots: []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1088},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1068},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1029},
		},
	})
	f3b := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"augmentId":1029`) && strings.Contains(f.Data, `"augmentId":1088`)
	})
	var ig3b MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f3b.Data), &ig3b); err != nil {
		t.Fatalf("unmarshal ig3b failed: %v", err)
	}
	if !ig3b.Cards[0].Recommended || ig3b.Cards[1].Recommended || ig3b.Cards[2].Recommended {
		t.Fatalf("ig3b expected slot 0 recommended once all slots ready: %+v", ig3b.Cards)
	}

	// 场景 4：运行期关闭 recommendBadge 与 styleFitHint → 立即重推无推荐标、无流派契合。
	noHints := defaultMayhemAssistSettings()
	noHints.RecommendBadge = false
	noHints.StyleFitHint = false
	setCachedMayhemAssistSettings(a.storage, noHints)
	a.broadcastEvent(`{"type":"mayhem-assist-changed"}`)
	f4 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"recommendBadge":false`)
	})
	var ig4 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f4.Data), &ig4); err != nil {
		t.Fatalf("unmarshal ig4 failed: %v", err)
	}
	for _, card := range ig4.Cards {
		if card.Recommended || card.StyleFit != nil {
			t.Fatalf("sub-switches off must clear recommended & styleFit: %+v", card)
		}
	}

	// 场景 5：选卡结束 Visible:false → 推送软隐藏 hide(target:"in-game", destroy:false)，且保留英雄缓存。
	writeEvent(MayhemRecognizerStateEvent{
		Type:    MayhemMsgState,
		Seq:     4,
		Visible: false,
		Trigger: MayhemTriggerDisappear,
	})
	fHideSoft := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":false`)
	})
	if !strings.Contains(fHideSoft.Data, `"destroy":false`) {
		t.Fatalf("expected soft hide, got %s", fHideSoft.Data)
	}
	hub.mu.Lock()
	cachedStillExists := len(hub.inGameHeroCache) == 1
	hub.mu.Unlock()
	if !cachedStillExists {
		t.Fatalf("soft hide must retain inGameHeroCache for next round")
	}

	// 场景 6：离开对局（监管器判定离开对局停机）→ 回收子进程、清空英雄缓存并广播 hide(destroy:true)。
	// 按 D10 规则 2，软隐藏后出现不在第 2 轮 deckIDs([1029,1068,1088]) 中的新卡 1099，推进至第 3 轮。
	writeEvent(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Seq:       5,
		Visible:   true,
		Trigger:   MayhemTriggerAppear,
		Round:     3,
		Rarity:    MayhemRarityPrismatic,
		CardCount: 3,
		GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
		Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1099}},
	})
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"round":3`)
	})

	mu.Lock()
	shouldRun = false
	reason = "phase-endofgame"
	mu.Unlock()
	sup.TriggerSync()

	fDestroy := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	if !strings.Contains(fDestroy.Data, `"destroy":true`) {
		t.Fatalf("leaving game must emit destroy:true, got %s", fDestroy.Data)
	}
	r325T11WaitCondition(t, 2*time.Second, "fake subprocess reaped after leaving game", func() bool {
		return proc.waited.Load() && sup.RecognizerState() == MayhemRecognizerStateOff
	})
	hub.mu.Lock()
	cacheCleared := len(hub.inGameHeroCache) == 0 && !hub.cache.inGameVisible && hub.lastInGameUpdate == nil
	hub.mu.Unlock()
	if !cacheCleared {
		t.Fatalf("leaving game must clear inGameHeroCache and inGameVisible state")
	}

	// 场景 7：通过 gameflow:EndOfGame 事件同样触发离局销毁。
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		ChampionID:  145,
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       6,
			Visible:   true,
			Round:     4,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1029}},
		},
	})
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"round":4`)
	})
	a.broadcastEvent("gameflow:EndOfGame")
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
}

func TestR325W3T14LocalAramkitFixtureEnrichmentAndWarmup(t *testing.T) {
	// 基于现有 R325 离线卡莎 145 夹具补充第 2 轮分阶段海克斯表，完整覆盖胜率、较均值、本轮排名与流派契合（零外网）。
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	var detail145 aramkitRawDetail
	r325Fixture(t, "champion-145", &detail145)
	detail145.Augments = aramkitTable{
		All: []aramkitStat{
			{ID: 3086, Rank: 1, Tier: "OP", SampleCount: 45000, WinRate: 0.612, PickRate: 0.145},
			{ID: 1029, Rank: 2, Tier: "S", SampleCount: 38000, WinRate: 0.548, PickRate: 0.118},
		},
		Stages: map[string][]aramkitStat{
			"2": {
				{ID: 3086, Rank: 1, Tier: "OP", SampleCount: 15200, WinRate: 0.618, PickRate: 0.151},
				{ID: 1029, Rank: 2, Tier: "S", SampleCount: 12400, WinRate: 0.551, PickRate: 0.112},
			},
		},
	}
	rawDetail145, err := json.Marshal(detail145)
	if err != nil {
		t.Fatal(err)
	}
	provider, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": rawDetail145,
	})

	hero, err := loadMayhemInGameHeroDataFromProvider(context.Background(), provider, 145, nil)
	if err != nil {
		t.Fatalf("loadMayhemInGameHeroDataFromProvider(145) failed: %v", err)
	}
	if hero.ChampionWinRate <= 0 || len(hero.Stages[2]) == 0 || len(hero.Styles) == 0 {
		t.Fatalf("unexpected hero data from offline fixture: %+v", hero)
	}
	enriched := enrichMayhemInGameCards(
		[]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1029},
		},
		2,
		MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true},
		hero,
		nil,
	)
	if len(enriched) != 2 || enriched[0].WinRate == nil || enriched[0].DeltaWinRate == nil || enriched[0].StageRank != 1 || !enriched[0].Recommended {
		t.Fatalf("fixture enrichment mismatch: %+v", enriched)
	}
	if enriched[0].StyleFit == nil || enriched[0].StyleFit.Name != "小蜜蜂+牙仙子" || len(enriched[0].StyleFit.CoreItems) != 2 || enriched[0].StyleFit.CoreItems[0] != 6655 {
		t.Fatalf("fixture styleFit mismatch: %+v", enriched[0].StyleFit)
	}
	if enriched[1].WinRate == nil || enriched[1].Recommended {
		t.Fatalf("second card should not be recommended: %+v", enriched[1])
	}

	// 验证冷启动异步预热（使用全新未预热的离线夹具 provider）：首帧不阻塞，预热完成后自动补推含流派契合的富化帧，且断开连接无协程泄漏。
	warmProvider, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": rawDetail145,
	})
	a := r175App(t)
	a.token = "r325-t14-warm-token"
	a.champions = warmProvider
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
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

	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		ChampionID:  145,
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       1,
			Visible:   true,
			Round:     2,
			Rarity:    MayhemRarityGold,
			CardCount: 2,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1029},
			},
		},
	})

	enrichedFrame := waitR325T13SSEFrame(t, frames, 3*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"recommended":true`) && strings.Contains(f.Data, `"stageRank":1`) && strings.Contains(f.Data, `"styleFit"`)
	})
	if !strings.Contains(enrichedFrame.Data, `"augmentId":3086`) {
		t.Fatalf("unexpected warmed frame: %s", enrichedFrame.Data)
	}
	cancel()
	_ = resp.Body.Close()
	r325T11WaitCondition(t, 2*time.Second, "hub subscribers cleaned up", func() bool {
		return hub.subscriberCount() == 0
	})
}

func TestR325W3T14EmbeddedAugmentOverlayStaticRoute(t *testing.T) {
	webFS, err := fs.Sub(embedded, "web")
	if err != nil {
		t.Fatalf("fs.Sub(embedded, web) failed: %v", err)
	}
	a := r175App(t)
	a.token = "r325-t14-static"
	handler := securityHeaders(a.newLocalUIMux(webFS))
	for _, targetPath := range []string{"/mayhem-augment-overlay.html", "/mayhem-augment-overlay.js", "/mayhem-augment-overlay.css"} {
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

func TestR325T14bBackoffAndFailedExitCleansUpOverlayAndCache(t *testing.T) {
	cases := []struct {
		name           string
		maxRestarts    int
		backoff        time.Duration
		crashCount     int
		wantState      string
		exitReason     string
		exitViaBackoff bool
	}{
		{
			name:        "backoff_leave_match",
			maxRestarts: 3,
			backoff:     30 * time.Second,
			crashCount:  1,
			wantState:   MayhemRecognizerStateBackoff,
			exitReason:  "phase-endofgame",
		},
		{
			name:        "failed_settings_disabled",
			maxRestarts: 1,
			backoff:     10 * time.Millisecond,
			crashCount:  2,
			wantState:   MayhemRecognizerStateFailed,
			exitReason:  "settings-disabled",
		},
		{
			name:           "backoff_timer_expiry_leave_match",
			maxRestarts:    3,
			backoff:        30 * time.Millisecond,
			crashCount:     1,
			wantState:      MayhemRecognizerStateOff,
			exitReason:     "phase-endofgame",
			exitViaBackoff: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(mayhemInGameOverlayInternalEnv, "")
			SetMayhemInGameStateHandler(nil)
			defer SetMayhemInGameStateHandler(nil)
			defer RegisterMayhemRuntimeStatusProvider(nil)

			a, _ := r325T11NewTestApp(t)
			a.token = "r325-t14b-retry-cleanup-token"

			heroFixture := &mayhemInGameHeroData{
				ChampionID:   145,
				Patch:        "16.23",
				AugmentNames: map[int64]string{3086: "双刀流", 1029: "尖端发明家"},
				Stages: map[int]map[int64]mayhemInGameAugmentStat{
					2: {
						3086: {Tier: "OP", WinRate: 0.618, PickRate: 0.151, StageRank: 1, StageTotal: 58, Games: 15200},
						1029: {Tier: "S", WinRate: 0.551, PickRate: 0.112, StageRank: 2, StageTotal: 58, Games: 12400},
					},
				},
				Styles: []MayhemStyle{{
					Kind:      "topWinRate",
					Name:      "双刀流+尖端发明家",
					WinRate:   0.588,
					Games:     42000,
					CoreItems: []int{6672, 3031},
					Augments:  []MayhemAugmentRef{{ID: 3086, Name: "双刀流", Core: true}},
				}},
			}

			hub := a.mayhemOverlayHub()
			hub.mu.Lock()
			hub.heartbeatInterval = time.Hour
			hub.loadInGameHeroFn = func(_ context.Context, champID int) (*mayhemInGameHeroData, error) {
				if champID == 145 {
					return heroFixture, nil
				}
				return nil, nil
			}
			hub.probeGameWindow = func() (MayhemGameWindow, bool) {
				return MayhemGameWindow{
					Found:         true,
					Visible:       true,
					Foreground:    true,
					DPI:           144,
					ScaleFactor:   1.5,
					ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
					ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1280, H: 720},
					WindowMode:    MayhemWindowModeBorderless,
				}, true
			}
			hub.mu.Unlock()

			webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
			srv := httptest.NewServer(a.newLocalUIMux(webFS))
			defer srv.Close()

			sseCtx, sseCancel := context.WithCancel(context.Background())
			defer sseCancel()
			req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
			req.Header.Set("X-Local-Token", a.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("open SSE failed: %v", err)
			}
			defer resp.Body.Close()
			frames := startR325T13SSEReader(resp.Body)
			waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

			var (
				mu                sync.Mutex
				shouldRun         = true
				reason            = "mayhem-in-progress"
				evalCalls         int
				stateOnSecondEval string
				startProcessCalls atomic.Int32
				sup               *MayhemRecognizerSupervisor
			)
			procStarted := make(chan *r325T11FakePipeProc, 4)
			sup = NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
				OverlayEmit:      true,
				SyncPollInterval: time.Hour,
				GameTickInterval: time.Hour,
				BaseBackoff:      tc.backoff,
				MaxBackoff:       tc.backoff,
				MaxRestarts:      tc.maxRestarts,
				BuildCatalog:     func(_ context.Context) []MayhemCatalogEntry { return nil },
				EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
					mu.Lock()
					evalCalls++
					callIdx := evalCalls
					run, rsn := shouldRun, reason
					mu.Unlock()
					if callIdx == 2 && sup != nil {
						st := sup.RecognizerState()
						mu.Lock()
						stateOnSecondEval = st
						mu.Unlock()
					}
					return MayhemRecognizerMatchDecision{
						ShouldRun:  run,
						Reason:     rsn,
						GameID:     20261212,
						GameIDHash: "t14bretry0001",
						ChampionID: 145,
						Patch:      "16.23",
						SessionKey: "game:20261212",
						Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
					}
				},
				StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
					startProcessCalls.Add(1)
					proc := newR325T11FakePipeProc(8810)
					go func(p *r325T11FakePipeProc) {
						reader := NewMayhemRecognizerLineReader(p.stdinR)
						for {
							cmd, err := reader.ReadCommand()
							if err != nil {
								p.finish(nil)
								return
							}
							if cmd.Cmd == MayhemCmdStop {
								p.finish(nil)
								return
							}
						}
					}(proc)
					procStarted <- proc
					return proc, nil
				},
			})
			a.mayhemRecognizer = sup
			a.configureMayhemInGameOverlay(true)
			defer a.configureMayhemInGameOverlay(false)

			supCtx, supCancel := context.WithCancel(context.Background())
			defer func() {
				supCancel()
				sup.Stop("test-cleanup")
			}()
			sup.Start(supCtx)

			// 1. 首个子进程就绪并推一帧可见数据，填充英雄查表缓存与 lastInGameFrame。
			var proc *r325T11FakePipeProc
			select {
			case proc = <-procStarted:
			case <-time.After(2 * time.Second):
				t.Fatalf("expected fake proc started")
			}
			if err := WriteMayhemRecognizerLine(proc.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: 8810, CaptureEngine: "bitblt"}); err != nil {
				t.Fatal(err)
			}
			if err := WriteMayhemRecognizerLine(proc.stdoutW, MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Seq:       1,
				Visible:   true,
				Trigger:   MayhemTriggerAppear,
				Round:     2,
				Rarity:    MayhemRarityGold,
				CardCount: 2,
				GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
				Slots: []MayhemRecognizerSlotState{
					{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
					{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1029},
				},
			}); err != nil {
				t.Fatal(err)
			}
			waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
				return strings.Contains(f.Data, `"recommended":true`) && strings.Contains(f.Data, `"styleFit"`)
			})

			if tc.exitViaBackoff {
				// 2a. 在不触发 syncCh/syncTicker 的前提下提前置 !ShouldRun，再令子进程崩溃进入短退避；
				// 退避定时器到期先置 Off 再调用 reconcile() 时，仍须销毁叠加窗并清空缓存。
				mu.Lock()
				shouldRun = false
				reason = tc.exitReason
				mu.Unlock()
				proc.finish(errors.New("crash-before-backoff-expiry"))
				// destroy:false 帧可能被随后的 destroy:true 合法折叠，只等最终的 destroy:true。
				waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
					return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
				})
				r325T11WaitCondition(t, 2*time.Second, "supervisor transitions to off", func() bool {
					return sup.RecognizerState() == MayhemRecognizerStateOff
				})
				mu.Lock()
				gotEvalCalls := evalCalls
				gotSecondState := stateOnSecondEval
				mu.Unlock()
				if gotEvalCalls != 2 || gotSecondState != MayhemRecognizerStateOff {
					t.Fatalf("expected reconcile via backoffCh after setState(Off), got evalCalls=%d stateOnSecondEval=%q", gotEvalCalls, gotSecondState)
				}
				if gotStarts := startProcessCalls.Load(); gotStarts != 1 {
					t.Fatalf("expected no restart after backoff expiry with !ShouldRun, got starts=%d", gotStarts)
				}
			} else {
				// 2b. 触发指定次数子进程崩溃，使监管器进入目标重试/失败态（Backoff 或 Failed）。
				proc.finish(errors.New("crash-1"))
				waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
					return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":false`)
				})
				for i := 1; i < tc.crashCount; i++ {
					select {
					case proc = <-procStarted:
					case <-time.After(2 * time.Second):
						t.Fatalf("expected restarted fake proc #%d", i+1)
					}
					proc.finish(errors.New("crash-again"))
				}
				r325T11WaitCondition(t, 2*time.Second, "supervisor enters "+tc.wantState, func() bool {
					return sup.RecognizerState() == tc.wantState
				})

				// 确认崩溃软隐藏阶段仍保留英雄缓存与最新帧快照，尚未被销毁清理。
				hub.mu.Lock()
				hasCachedHero := len(hub.inGameHeroCache) > 0
				hasLastFrame := len(hub.cache.lastInGameFrame) > 0
				hub.mu.Unlock()
				if !hasCachedHero || !hasLastFrame {
					t.Fatalf("expected crash soft-hide to retain cache before exit (hero=%v frame=%v)", hasCachedHero, hasLastFrame)
				}

				// 3. 在无活跃子进程（inst == nil）的退避/失败期间离局或关闭开关：必须销毁叠加窗并清空缓存。
				mu.Lock()
				shouldRun = false
				reason = tc.exitReason
				mu.Unlock()
				sup.TriggerSync()

				waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
					return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
				})
				r325T11WaitCondition(t, 2*time.Second, "supervisor transitions to off", func() bool {
					return sup.RecognizerState() == MayhemRecognizerStateOff
				})
			}

			hub.mu.Lock()
			cacheEmpty := len(hub.inGameHeroCache) == 0 && len(hub.cache.lastInGameFrame) == 0 && !hub.cache.inGameVisible
			hub.mu.Unlock()
			if !cacheEmpty {
				t.Fatalf("expected %s exit to clear inGameHeroCache and lastInGameFrame", tc.name)
			}

			sseCancel()
			_ = resp.Body.Close()
			r325T11WaitCondition(t, 2*time.Second, "hub subscribers cleaned up", func() bool {
				return hub.subscriberCount() == 0
			})
		})
	}
}
