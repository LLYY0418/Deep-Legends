package main

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// TestR327T32FinishInGamePrewarmDedupeGameSwitchAndDestroy 验证第 1 项：
// 1. 进入海斗对局且开关开启时通过 SSE 发出 prewarm（带可选窗口几何/DPI，格式对齐 desktop/mayhem-overlay.cjs）；
// 2. 同局重复同步与子进程崩溃重启不重复发 prewarm；
// 3. 换局先发 destroy:true 再为新局重新发 prewarm；
// 4. 离局、关闭开关（含未曾弹出三选一）发 destroy:true；重新打开开关重新发 prewarm；
// 5. 进局时零订阅者先登记，首个 SSE 连接建立后立即补发一次且后续同局不重发；开关关闭/overlayEmit=false 零发帧。
func TestR327T32FinishInGamePrewarmDedupeGameSwitchAndDestroy(t *testing.T) {
	t.Setenv(mayhemInGameOverlayInternalEnv, "")
	SetMayhemInGameStateHandler(nil)
	defer SetMayhemInGameStateHandler(nil)
	defer RegisterMayhemRuntimeStatusProvider(nil)

	a, _ := r325T11NewTestApp(t)
	a.token = "r327-t32-prewarm-token"
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{}, false
	}
	hub.mu.Unlock()

	var (
		stateMu    sync.Mutex
		shouldRun  = true
		reason     = "mayhem-in-progress"
		gameID     = int64(32701)
		sessionKey = "game:32701"
		dpiScale   = 1.5
		gameRect   = &MayhemWindowRect{X: -2880, Y: 0, W: 2880, H: 1800}
	)
	procStarted := make(chan *r325T11FakePipeProc, 8)
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		OverlayEmit:      true,
		SyncPollInterval: time.Hour,
		GameTickInterval: time.Hour,
		BaseBackoff:      20 * time.Millisecond,
		MaxBackoff:       20 * time.Millisecond,
		MaxRestarts:      3,
		StopGraceTimeout: 300 * time.Millisecond,
		BuildCatalog:     func(_ context.Context) []MayhemCatalogEntry { return nil },
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			ui := a.mayhemAssistSettings()
			if !ui.Effective("augmentCards") {
				return MayhemRecognizerMatchDecision{
					ShouldRun: false,
					Reason:    "settings-disabled",
					Settings:  MayhemRecognizerSettings{AugmentCards: false},
				}
			}
			stateMu.Lock()
			run, rsn, gid, sk, dpi := shouldRun, reason, gameID, sessionKey, dpiScale
			rectCopy := cloneMayhemWindowRectPtr(gameRect)
			stateMu.Unlock()
			fg := true
			return MayhemRecognizerMatchDecision{
				ShouldRun:  run,
				Reason:     rsn,
				GameID:     gid,
				GameIDHash: diagnosticGameIDHash(gid),
				ChampionID: 145,
				Patch:      "16.23",
				WindowMode: MayhemWindowModeBorderless,
				DPIScale:   dpi,
				Foreground: &fg,
				GameRect:   rectCopy,
				SessionKey: sk,
				Settings: MayhemRecognizerSettings{
					AugmentCards:   true,
					RecommendBadge: true,
					StyleFitHint:   true,
				},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			proc := newR325T11FakePipeProc(9327)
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

	var proc1 *r325T11FakePipeProc
	select {
	case proc1 = <-procStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for proc1")
	}

	// 1. 进局即发一次 prewarm，格式严格对齐 desktop/mayhem-overlay.cjs。
	fPrewarm1 := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"prewarm"`)
	})
	var pw1 MayhemOverlayPrewarmMessage
	if err := json.Unmarshal([]byte(fPrewarm1.Data), &pw1); err != nil {
		t.Fatalf("unmarshal prewarm1 failed: %v", err)
	}
	if pw1.Type != "prewarm" || pw1.Target != mayhemOverlayTargetInGame {
		t.Fatalf("prewarm1 type/target = %+v, want prewarm/in-game", pw1)
	}
	if math.Abs(pw1.DPIScale-1.5) > 1e-6 {
		t.Fatalf("prewarm1 dpiScale = %v, want 1.5", pw1.DPIScale)
	}
	if pw1.GameRect == nil || *pw1.GameRect != (MayhemWindowRect{X: -2880, Y: 0, W: 2880, H: 1800}) {
		t.Fatalf("prewarm1 gameRect = %+v, want {-2880 0 2880 1800}", pw1.GameRect)
	}

	// 2. 同局反复 reconcile 同步与子进程崩溃重启，绝不得重复发送 prewarm。
	sup.TriggerSync()
	sup.TriggerSync()
	proc1.finish(errors.New("simulated-crash-same-game"))
	var proc2 *r325T11FakePipeProc
	select {
	case proc2 = <-procStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for restarted proc2")
	}
	_ = proc2
	select {
	case unexpected := <-frames:
		if strings.Contains(unexpected.Data, `"type":"prewarm"`) {
			t.Fatalf("same game sync/restart must not duplicate prewarm, got %s", unexpected.Data)
		}
	case <-time.After(120 * time.Millisecond):
	}

	// 3. 换局（SessionKey 切换）：必须先发 destroy:true，再为新局重新发 prewarm（带新 DPI 1.25）。
	stateMu.Lock()
	gameID = 32702
	sessionKey = "game:32702"
	dpiScale = 1.25
	gameRect = &MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}
	stateMu.Unlock()
	sup.TriggerSync()

	select {
	case <-procStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for new game proc3")
	}

	seenDestroy := false
	seenPrewarm2 := false
	deadline := time.After(2 * time.Second)
	for !seenDestroy || !seenPrewarm2 {
		select {
		case f := <-frames:
			if strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`) {
				if seenPrewarm2 {
					t.Fatalf("destroy:true must arrive before new game's prewarm")
				}
				seenDestroy = true
			} else if strings.Contains(f.Data, `"type":"prewarm"`) {
				var pw2 MayhemOverlayPrewarmMessage
				if err := json.Unmarshal([]byte(f.Data), &pw2); err != nil {
					t.Fatalf("unmarshal prewarm2 failed: %v", err)
				}
				if math.Abs(pw2.DPIScale-1.25) > 1e-6 || pw2.GameRect == nil || pw2.GameRect.W != 1920 {
					t.Fatalf("new game prewarm2 mismatch: %+v", pw2)
				}
				seenPrewarm2 = true
			}
		case <-deadline:
			t.Fatalf("game switch expected destroy:true (%v) then new prewarm (%v)", seenDestroy, seenPrewarm2)
		}
	}

	// 4. 即使未曾弹出过三选一，关闭叠加开关时也必须发出 destroy:true；重新打开开关后重新发 prewarm。
	disabledSettings := defaultMayhemAssistSettings()
	disabledSettings.AugmentCards = false
	setCachedMayhemAssistSettings(a.storage, disabledSettings)
	a.broadcastEvent(`{"type":"mayhem-assist-changed"}`)
	sup.TriggerSync()

	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	r325T11WaitCondition(t, 2*time.Second, "supervisor stops when augmentCards disabled", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateOff
	})

	enabledSettings := defaultMayhemAssistSettings()
	enabledSettings.AugmentCards = true
	setCachedMayhemAssistSettings(a.storage, enabledSettings)
	a.broadcastEvent(`{"type":"mayhem-assist-changed"}`)
	sup.TriggerSync()

	select {
	case <-procStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for proc4 after re-enabling switch")
	}
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"prewarm"`)
	})

	// 5. 离局（!ShouldRun）：必须发 destroy:true 并清空预热状态。
	stateMu.Lock()
	shouldRun = false
	reason = "phase-endofgame"
	stateMu.Unlock()
	sup.TriggerSync()
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	if a.hasMayhemInGamePrewarm() {
		t.Fatalf("leaving game must clear prewarm state")
	}

	// 6. 断开全部订阅者，验证「零订阅者先登记 -> 首个订阅者连上即补发 -> 同局不重发」以及 SetMayhemInGameOverlayEmit(false) 发 destroy:true。
	sseCancel()
	_ = resp.Body.Close()
	r325T11WaitCondition(t, 2*time.Second, "all subscribers disconnected", func() bool {
		return hub.subscriberCount() == 0
	})

	if emitted := a.PrewarmMayhemInGameOverlay(MayhemInGamePrewarmRequest{
		SessionKey: "game:32703",
		GameRect:   &MayhemWindowRect{X: 0, Y: 0, W: 2560, H: 1440},
		DPIScale:   1.25,
	}); emitted {
		t.Fatalf("expected false (queued only) with zero subscribers")
	}
	if !a.hasMayhemInGamePrewarm() {
		t.Fatalf("expected pending prewarm recorded before subscriber connects")
	}

	sseCtx2, sseCancel2 := context.WithCancel(context.Background())
	defer sseCancel2()
	req2, _ := http.NewRequestWithContext(sseCtx2, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req2.Header.Set("X-Local-Token", a.token)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("open SSE2 failed: %v", err)
	}
	defer resp2.Body.Close()
	frames2 := startR325T13SSEReader(resp2.Body)
	waitR325T13SSEFrame(t, frames2, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })
	fLate := waitR325T13SSEFrame(t, frames2, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"prewarm"`)
	})
	var pwLate MayhemOverlayPrewarmMessage
	if err := json.Unmarshal([]byte(fLate.Data), &pwLate); err != nil {
		t.Fatalf("unmarshal late prewarm failed: %v", err)
	}
	if pwLate.GameRect == nil || pwLate.GameRect.W != 2560 || math.Abs(pwLate.DPIScale-1.25) > 1e-6 {
		t.Fatalf("late subscriber prewarm mismatch: %+v", pwLate)
	}
	// 同局再次调用必须去重不重发。
	if dup := a.PrewarmMayhemInGameOverlay(MayhemInGamePrewarmRequest{SessionKey: "game:32703", DPIScale: 1.25}); dup {
		t.Fatalf("duplicate prewarm for game:32703 must return false")
	}
	// 关闭 overlayEmit 开关（仅预热过、从未可见）也必须发 destroy:true。
	a.SetMayhemInGameOverlayEmit(false)
	waitR325T13SSEFrame(t, frames2, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"target":"in-game"`) && strings.Contains(f.Data, `"destroy":true`)
	})
	if a.PrewarmMayhemInGameOverlay(MayhemInGamePrewarmRequest{SessionKey: "game:32704", DPIScale: 1.0}) {
		t.Fatalf("overlayEmit=false must reject prewarm")
	}
}

type inProcMayhemSubprocess struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	pid     int
	done    chan struct{}
}

func startInProcMayhemSubprocess(pid int, cfg *MayhemRecognizerProcConfig) *inProcMayhemSubprocess {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &inProcMayhemSubprocess{
		stdinR:  inR,
		stdinW:  inW,
		stdoutR: outR,
		stdoutW: outW,
		pid:     pid,
		done:    make(chan struct{}),
	}
	go func() {
		defer close(p.done)
		defer outW.Close()
		_ = runMayhemRecognizerProcess(inR, outW, cfg)
	}()
	return p
}

func (p *inProcMayhemSubprocess) Stdin() io.WriteCloser { return p.stdinW }
func (p *inProcMayhemSubprocess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *inProcMayhemSubprocess) PID() int              { return p.pid }
func (p *inProcMayhemSubprocess) Kill() error {
	_ = p.stdinW.Close()
	_ = p.stdinR.Close()
	return nil
}
func (p *inProcMayhemSubprocess) Wait() error {
	<-p.done
	return nil
}

// TestR327T32FinishDPIScaleAndForegroundEndToEnd 验证第 2 项：
// 1. 识别子进程采集的 dpiScale 与 foreground 沿 proc -> supervisor -> Hub -> SSE 完整透传，零同步探窗；
// 2. 选卡活跃期间卡面不变但窗口 Alt+Tab 切后台或拖动到异 DPI 屏幕时，子进程主动补发 update 同步 foreground 与 dpiScale；
// 3. 缺省回退链路（supervisor decision 透传、hub.probeGameWindow 回退、选人态 dpiScale 透传）均正确对齐。
func TestR327T32FinishDPIScaleAndForegroundEndToEnd(t *testing.T) {
	t.Setenv(mayhemInGameOverlayInternalEnv, "")
	SetMayhemInGameStateHandler(nil)
	defer SetMayhemInGameStateHandler(nil)
	defer RegisterMayhemRuntimeStatusProvider(nil)

	sideRect := MayhemRecognizerRect{X: -2880, Y: 0, W: 2880, H: 1800}
	laySide, _ := ComputeMayhemLayout(sideRect, 3, 1.5, nil)
	cardsSide := paintPatternedCardSlots(sideRect, "old")
	vec0, ok0 := ExtractMayhemIconVector(cardsSide, laySide.Slots[0].IconRect)
	if !ok0 {
		t.Fatal("extract icon vector failed")
	}

	mainRect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	cardsMain := paintPatternedCardSlots(mainRect, "old")

	mkFrame := func(rect MayhemRecognizerRect, view MayhemPixelView, dpi float64, fg bool) MayhemCapturedFrame {
		return MayhemCapturedFrame{
			View:          view,
			GameRect:      rect,
			DPIScale:      dpi,
			WindowMode:    MayhemWindowModeBorderless,
			CaptureMs:     4.0,
			CaptureEngine: "bitblt",
			WindowFound:   true,
			Foreground:    fg,
		}
	}

	capStub := &hintedTimedMayhemCapturer{
		doneCh: make(chan struct{}),
		frames: []MayhemCapturedFrame{
			mkFrame(sideRect, cardsSide, 1.5, true),  // 0: Idle -> Appearing (副屏 150% 前台)
			mkFrame(sideRect, cardsSide, 1.5, true),  // 1: Appearing -> Active (emit appear: dpi=1.5, fg=true)
			mkFrame(sideRect, cardsSide, 1.5, false), // 2: Active Alt+Tab 切后台 -> 补发 update(fg=false)
			mkFrame(sideRect, cardsSide, 1.5, false), // 3: 仍在后台 -> 不重复发
			mkFrame(mainRect, cardsMain, 1.25, true), // 4: 切回前台并移到 125% 主屏 -> 补发 update(fg=true, dpi=1.25)
		},
	}

	a, _ := r325T11NewTestApp(t)
	a.token = "r327-t32-dpi-fg-token"

	var probeCalls atomic.Int32
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.heartbeatInterval = time.Hour
	hub.loadInGameHeroFn = func(_ context.Context, champID int) (*mayhemInGameHeroData, error) {
		return &mayhemInGameHeroData{ChampionID: champID, Patch: "16.23", Styles: []MayhemStyle{}}, nil
	}
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		probeCalls.Add(1)
		return MayhemGameWindow{
			Found:       true,
			Visible:     true,
			Foreground:  false, // 刻意与上游不同，验证上游已提供时不触发探窗覆盖
			ScaleFactor: 2.0,
			ClientRect:  MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()

	engCfg := DefaultMayhemEngineConfig()
	engCfg.IdlePollInterval = 10 * time.Millisecond
	engCfg.ActivePollInterval = 10 * time.Millisecond

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		OverlayEmit:      true,
		SyncPollInterval: time.Hour,
		GameTickInterval: time.Hour,
		StopGraceTimeout: 500 * time.Millisecond,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{
				{ID: 1001, Name: "终极循环往复", Rarity: MayhemRarityGold, IconVec: vec0[:]},
			}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				Reason:     "mayhem-in-progress",
				GameID:     32710,
				GameIDHash: "t32dpifg0001",
				ChampionID: 145,
				Patch:      "16.23",
				WindowMode: MayhemWindowModeBorderless,
				DPIScale:   1.5,
				GameRect:   &MayhemWindowRect{X: sideRect.X, Y: sideRect.Y, W: sideRect.W, H: sideRect.H},
				SessionKey: "game:32710",
				Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			return startInProcMayhemSubprocess(9328, &MayhemRecognizerProcConfig{
				Capturer:        capStub,
				OCR:             &fakeMayhemOCR{available: false},
				EngineCfg:       &engCfg,
				MetricsInterval: time.Hour,
				PID:             9328,
			}), nil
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

	// 1. 先收到副屏 150% DPI 的 in-game 前台可见帧。
	f1 := waitR325T13SSEFrame(t, frames, 3*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`) && strings.Contains(f.Data, `"foreground":true`) && strings.Contains(f.Data, `"dpiScale":1.5`)
	})
	var ig1 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f1.Data), &ig1); err != nil {
		t.Fatalf("unmarshal ig1 failed: %v", err)
	}
	if ig1.GameRect == nil || *ig1.GameRect != (MayhemWindowRect{X: -2880, Y: 0, W: 2880, H: 1800}) {
		t.Fatalf("ig1.GameRect = %+v, want {-2880 0 2880 1800}", ig1.GameRect)
	}
	if ig1.OverlayRect == nil || !ig1.OverlayRect.Valid() || ig1.OverlayRect.X >= 0 {
		t.Fatalf("ig1.OverlayRect expected negative side monitor physical coords, got %+v", ig1.OverlayRect)
	}
	if math.Abs(ig1.DPIScale-1.5) > 1e-6 || ig1.Foreground == nil || !*ig1.Foreground {
		t.Fatalf("ig1 dpiScale/foreground mismatch: dpi=%v fg=%v", ig1.DPIScale, ig1.Foreground)
	}

	// 2. 切后台后收到 foreground:false 更新帧。
	f2 := waitR325T13SSEFrame(t, frames, 3*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`) && strings.Contains(f.Data, `"foreground":false`)
	})
	var ig2 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f2.Data), &ig2); err != nil {
		t.Fatalf("unmarshal ig2 failed: %v", err)
	}
	if ig2.Foreground == nil || *ig2.Foreground || math.Abs(ig2.DPIScale-1.5) > 1e-6 {
		t.Fatalf("ig2 expected foreground=false & dpiScale=1.5, got %+v", ig2)
	}

	// 3. 切回前台且切至 125% 主屏后收到 foreground:true, dpiScale:1.25, gameRect:1920x1080。
	f3 := waitR325T13SSEFrame(t, frames, 3*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`) && strings.Contains(f.Data, `"foreground":true`) && strings.Contains(f.Data, `"dpiScale":1.25`)
	})
	var ig3 MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(f3.Data), &ig3); err != nil {
		t.Fatalf("unmarshal ig3 failed: %v", err)
	}
	if ig3.GameRect == nil || *ig3.GameRect != (MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}) {
		t.Fatalf("ig3.GameRect = %+v, want {0 0 1920 1080}", ig3.GameRect)
	}
	if ig3.Foreground == nil || !*ig3.Foreground || math.Abs(ig3.DPIScale-1.25) > 1e-6 {
		t.Fatalf("ig3 expected foreground=true & dpiScale=1.25, got %+v", ig3)
	}
	// 全程由识别器直接透传 dpiScale 与 foreground，不得触发任何同步 probeGameWindow。
	if got := probeCalls.Load(); got != 0 {
		t.Fatalf("expected 0 hub.probeGameWindow calls when recognizer supplies dpiScale & foreground, got %d", got)
	}

	// 4. 验证当子进程未附带 dpiScale/foreground 时由 supervisor decision 透传，以及两者均缺时由 hub.probeGameWindow 回退补齐。
	fgDecision := false
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		GameIDHash:  "t32dpifg0002",
		ChampionID:  145,
		Patch:       "16.23",
		DPIScale:    1.75,
		Foreground:  &fgDecision,
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       10,
			Visible:   true,
			Trigger:   MayhemTriggerAppear,
			Round:     1,
			Rarity:    MayhemRarityGold,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1001}},
		},
	})
	fDec := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`) && strings.Contains(f.Data, `"dpiScale":1.75`)
	})
	var igDec MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(fDec.Data), &igDec); err != nil {
		t.Fatalf("unmarshal igDec failed: %v", err)
	}
	if igDec.Foreground == nil || *igDec.Foreground || math.Abs(igDec.DPIScale-1.75) > 1e-6 {
		t.Fatalf("expected supervisor decision fallback dpiScale=1.75 foreground=false, got %+v", igDec)
	}
	if got := probeCalls.Load(); got != 0 {
		t.Fatalf("supervisor decision supplying dpiScale & foreground must not invoke probeGameWindow, got %d", got)
	}

	// 两者均缺失时回退 hub.probeGameWindow（返回 ScaleFactor=2.0, Foreground=false）。
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
		GameIDHash:  "t32dpifg0003",
		ChampionID:  145,
		Patch:       "16.23",
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       11,
			Visible:   true,
			Trigger:   MayhemTriggerAppear,
			Round:     1,
			Rarity:    MayhemRarityGold,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1001}},
		},
	})
	fProbe := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool {
		return strings.Contains(f.Data, `"type":"in-game"`) && strings.Contains(f.Data, `"dpiScale":2`)
	})
	var igProbe MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(fProbe.Data), &igProbe); err != nil {
		t.Fatalf("unmarshal igProbe failed: %v", err)
	}
	if igProbe.Foreground == nil || *igProbe.Foreground || math.Abs(igProbe.DPIScale-2.0) > 1e-6 || probeCalls.Load() == 0 {
		t.Fatalf("expected hub.probeGameWindow fallback dpiScale=2.0 foreground=false, got %+v calls=%d", igProbe, probeCalls.Load())
	}

	// 5. 验证选人态消息同步透传 dpiScale（且继续严格不传 clientRectDip）。
	csMsg := buildMayhemOverlayChampSelectMessage(
		champSelectLite{},
		MayhemClientWindow{
			Found:       true,
			Visible:     true,
			Foreground:  true,
			ScaleFactor: 1.75,
			ClientRect:  MayhemWindowRect{X: -2560, Y: 0, W: 1600, H: 900},
		},
		MayhemOverlayChampSelectSettings{Roster: true, Panel: true},
		MayhemChampSelectInsight{},
		false,
		nil,
		false,
		false,
	)
	if math.Abs(csMsg.DPIScale-1.75) > 1e-6 || !csMsg.Foreground {
		t.Fatalf("champ-select message expected dpiScale=1.75 foreground=true, got %+v", csMsg)
	}
}

type warmableFakeMayhemOCR struct {
	available   bool
	mu          sync.Mutex
	warmupCalls int
	recCalls    int
	warmupErr   error
	recText     string
	warmupBlock chan struct{}
	warmupStart chan struct{}
}

func (o *warmableFakeMayhemOCR) Available() bool { return o.available }

func (o *warmableFakeMayhemOCR) Warmup(ctx context.Context) error {
	o.mu.Lock()
	o.warmupCalls++
	block := o.warmupBlock
	started := o.warmupStart
	retErr := o.warmupErr
	o.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return retErr
}

func (o *warmableFakeMayhemOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	o.recCalls++
	txt := o.recText
	o.mu.Unlock()
	if txt == "" {
		return MayhemOCRResult{}, nil
	}
	return MayhemOCRResult{Text: txt, Confidence: 0.93}, nil
}

func (o *warmableFakeMayhemOCR) stats() (warmups, recs int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.warmupCalls, o.recCalls
}

// TestR327T32FinishWinRTOCRAsyncWarmupSuccessFailureAndCancel 验证第 3 项：
// 1. 收到 start 时异步触发一次 OCR 预热，不阻塞截屏主循环，并输出脱敏 mayhem_ocr_warmup 诊断日志；
// 2. 预热失败只写诊断日志（ok:false + reason），绝不影响后续正式 OCR 识别；
// 3. 预热进行中收到 stop 时可迅速取消并干净退出（零数据竞争、零阻塞）；
// 4. 默认非 Windows 桩不实现 MayhemWarmableTitleOCR，不触发预热。
func TestR327T32FinishWinRTOCRAsyncWarmupSuccessFailureAndCancel(t *testing.T) {
	// 场景 1：异步预热成功且不阻塞截屏主循环，仅预热一次。
	t.Run("async_success_non_blocking_once", func(t *testing.T) {
		rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
		blockCh := make(chan struct{})
		startCh := make(chan struct{}, 2)
		fakeOCR := &warmableFakeMayhemOCR{
			available:   true,
			warmupBlock: blockCh,
			warmupStart: startCh,
		}
		capDone := make(chan struct{})
		capStub := &hintedTimedMayhemCapturer{
			doneCh: capDone,
			frames: []MayhemCapturedFrame{
				{
					View:          MayhemPixelView{},
					GameRect:      rect,
					DPIScale:      1.0,
					CaptureMs:     2.0,
					CaptureEngine: "bitblt",
					WindowFound:   true,
					Foreground:    true,
					ProbeSkipped:  true,
				},
			},
		}
		engCfg := DefaultMayhemEngineConfig()
		engCfg.IdlePollInterval = 10 * time.Millisecond
		engCfg.ActivePollInterval = 10 * time.Millisecond

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		exitCode := make(chan int, 1)
		go func() {
			defer outW.Close()
			exitCode <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        capStub,
				OCR:             fakeOCR,
				EngineCfg:       &engCfg,
				MetricsInterval: time.Hour,
				PID:             9331,
			})
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		readyMsg, err := reader.ReadMessage()
		if err != nil || readyMsg.Type != MayhemMsgReady || readyMsg.Ready == nil || !readyMsg.Ready.OCRZhAvailable {
			t.Fatalf("unexpected ready message: %+v err=%v", readyMsg, err)
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "warmok0001",
			ChampionID: 145,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		}); err != nil {
			t.Fatal(err)
		}

		// 预热尚未放行时，截屏主循环必须已经正常运行（证明预热为真正异步，不阻塞首帧捕获）。
		select {
		case <-startCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for async OCR warmup start")
		}
		select {
		case <-capDone:
		case <-time.After(2 * time.Second):
			t.Fatal("capture loop was blocked by OCR warmup")
		}

		// 放行预热完成，再重复发送一次 start，验证仅预热一次并收到 mayhem_ocr_warmup(ok=true)。
		close(blockCh)
		_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        2,
			GameIDHash: "warmok0001",
			ChampionID: 145,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})

		warmupDiagCh := make(chan *MayhemRecognizerDiagEvent, 1)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				m, rErr := reader.ReadMessage()
				if rErr != nil {
					return
				}
				if m.Type == MayhemMsgDiag && m.Diag != nil && m.Diag.Event == "mayhem_ocr_warmup" {
					select {
					case warmupDiagCh <- m.Diag:
					default:
					}
					_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "test-done"})
				}
			}
		}()

		select {
		case code := <-exitCode:
			if code != 0 {
				t.Fatalf("proc exit code = %d, want 0", code)
			}
		case <-time.After(3 * time.Second):
			_ = inW.Close()
			t.Fatal("timed out waiting for proc exit")
		}
		<-readDone

		var warmupDiag *MayhemRecognizerDiagEvent
		select {
		case warmupDiag = <-warmupDiagCh:
		default:
		}
		if warmupDiag == nil {
			t.Fatal("expected mayhem_ocr_warmup diagnostic event")
		}
		if warmupDiag.Payload["ok"] != true || warmupDiag.Payload["game_id_hash"] != "warmok0001" {
			t.Fatalf("unexpected warmup diag payload: %+v", warmupDiag.Payload)
		}
		warmups, _ := fakeOCR.stats()
		if warmups != 1 {
			t.Fatalf("expected Warmup called once per subprocess, got %d", warmups)
		}
	})

	// 场景 2：预热失败只写诊断日志，不影响后续正式 OCR 识别。
	t.Run("failure_logs_diag_and_preserves_subsequent_ocr", func(t *testing.T) {
		rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
		lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		frameCards := paintPatternedCardSlots(rect, "old")
		vec0, ok0 := ExtractMayhemIconVector(frameCards, lay.Slots[0].IconRect)
		vec1, ok1 := ExtractMayhemIconVector(frameCards, lay.Slots[1].IconRect)
		if !ok0 || !ok1 {
			t.Fatal("extract icon vectors failed")
		}

		fakeOCR := &warmableFakeMayhemOCR{
			available: true,
			warmupErr: errors.New("OcrEngine async timeout"),
			recText:   "黄金回响",
		}
		mkCardFrame := func() MayhemCapturedFrame {
			return MayhemCapturedFrame{
				View:          frameCards,
				GameRect:      rect,
				DPIScale:      1.0,
				WindowMode:    MayhemWindowModeBorderless,
				CaptureMs:     3.0,
				CaptureEngine: "bitblt",
				WindowFound:   true,
				Foreground:    true,
			}
		}
		capStub := &hintedTimedMayhemCapturer{
			doneCh: make(chan struct{}),
			frames: []MayhemCapturedFrame{
				mkCardFrame(),
				mkCardFrame(),
			},
		}
		engCfg := DefaultMayhemEngineConfig()
		engCfg.IdlePollInterval = 10 * time.Millisecond
		engCfg.ActivePollInterval = 10 * time.Millisecond

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		exitCode := make(chan int, 1)
		go func() {
			defer outW.Close()
			exitCode <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        capStub,
				OCR:             fakeOCR,
				EngineCfg:       &engCfg,
				MetricsInterval: time.Hour,
				PID:             9332,
			})
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		if _, err := reader.ReadMessage(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		// 两条同图标碰撞海克斯迫使槽 1 走 OCR，验证预热失败后正式 OCR 仍完全可用。
		catLines, err := EncodeMayhemInitCatalogCommands([]MayhemCatalogEntry{
			{ID: 1001, Name: "利刃冲锋", Rarity: MayhemRarityGold, IconVec: vec0[:]},
			{ID: 2001, Name: "黄金回响", Rarity: MayhemRarityGold, IconVec: vec1[:]},
			{ID: 2002, Name: "黄金壁垒", Rarity: MayhemRarityGold, IconVec: vec1[:]},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range catLines {
			if _, err := inW.Write(line); err != nil {
				t.Fatal(err)
			}
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "warmfail0001",
			ChampionID: 145,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		}); err != nil {
			t.Fatal(err)
		}

		var (
			mu         sync.Mutex
			warmupDiag *MayhemRecognizerDiagEvent
			ocrMatched bool
		)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			stopped := false
			for {
				m, rErr := reader.ReadMessage()
				if rErr != nil {
					return
				}
				mu.Lock()
				if m.Type == MayhemMsgDiag && m.Diag != nil && m.Diag.Event == "mayhem_ocr_warmup" {
					warmupDiag = m.Diag
				}
				if m.Type == MayhemMsgState && m.State != nil && m.State.Visible {
					for _, slot := range m.State.Slots {
						if slot.Slot == 1 && slot.AugmentID == 2001 && slot.Method == MayhemMethodOCR {
							ocrMatched = true
						}
					}
				}
				bothDone := warmupDiag != nil && ocrMatched
				mu.Unlock()
				if bothDone && !stopped {
					stopped = true
					_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "test-done"})
				}
			}
		}()

		select {
		case code := <-exitCode:
			if code != 0 {
				t.Fatalf("proc exit code = %d, want 0", code)
			}
		case <-time.After(3 * time.Second):
			_ = inW.Close()
			t.Fatal("timed out waiting for proc exit")
		}
		<-readDone

		mu.Lock()
		gotDiag := warmupDiag
		gotMatched := ocrMatched
		mu.Unlock()
		if gotDiag == nil {
			t.Fatal("expected mayhem_ocr_warmup failure diagnostic")
		}
		if gotDiag.Payload["ok"] != false || !strings.Contains(gotDiag.Payload["reason"].(string), "timeout") {
			t.Fatalf("unexpected failure diag payload: %+v", gotDiag.Payload)
		}
		if !gotMatched {
			t.Fatal("expected subsequent OCR recognition to succeed despite warmup failure")
		}
		warmups, recs := fakeOCR.stats()
		if warmups != 1 || recs == 0 {
			t.Fatalf("expected warmups=1 recs>0, got warmups=%d recs=%d", warmups, recs)
		}
	})

	// 场景 3：预热阻塞期间收到 stop，立即取消上下文并在零竞态下干净退出。
	t.Run("stop_cancels_inflight_warmup_cleanly", func(t *testing.T) {
		blockCh := make(chan struct{}) // 永不关闭，强制依赖 ctx.Done() 取消
		startCh := make(chan struct{}, 1)
		fakeOCR := &warmableFakeMayhemOCR{
			available:   true,
			warmupBlock: blockCh,
			warmupStart: startCh,
		}
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		exitCode := make(chan int, 1)
		go func() {
			defer outW.Close()
			exitCode <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        &stubMayhemCapturerForTest{},
				OCR:             fakeOCR,
				MetricsInterval: time.Hour,
				PID:             9333,
			})
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		if _, err := reader.ReadMessage(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "warmcancel01",
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-startCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for warmup start")
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "leave-game"}); err != nil {
			t.Fatal(err)
		}
		// 排空 stdout 防止管道阻塞。
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			for {
				if _, err := reader.ReadMessage(); err != nil {
					return
				}
			}
		}()

		select {
		case code := <-exitCode:
			if code != 0 {
				t.Fatalf("expected clean exit code 0, got %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("stop must cancel in-flight warmup without blocking")
		}
		<-drainDone
	})

	// 场景 4：非 Windows 平台默认 OCR 桩不得实现 MayhemWarmableTitleOCR，确保仅 Windows 执行 WinRT 预热。
	t.Run("non_windows_native_ocr_not_warmable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows native OCR implements MayhemWarmableTitleOCR")
		}
		native := newNativeMayhemOCR()
		if _, ok := native.(MayhemWarmableTitleOCR); ok {
			t.Fatalf("non-windows native OCR %T must not implement MayhemWarmableTitleOCR", native)
		}
	})
}
