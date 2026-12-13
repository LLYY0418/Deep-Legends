package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// TestR325T14bWasRetryingWithoutPrewarmCleansUpOverlayAndCache 验证在无 prewarm 标记（hasMayhemInGamePrewarm()==false）时，
// 识别子进程崩溃处于 Backoff/Failed（inst==nil）期间离局或关闭开关，仍能纯靠 wasRetrying 分支销毁叠加窗并清空缓存。
func TestR325T14bWasRetryingWithoutPrewarmCleansUpOverlayAndCache(t *testing.T) {
	cases := []struct {
		name        string
		maxRestarts int
		backoff     time.Duration
		crashCount  int
		wantState   string
		exitReason  string
	}{
		{
			name:        "backoff_leave_match_without_prewarm",
			maxRestarts: 3,
			backoff:     30 * time.Second,
			crashCount:  1,
			wantState:   MayhemRecognizerStateBackoff,
			exitReason:  "phase-endofgame",
		},
		{
			name:        "failed_settings_disabled_without_prewarm",
			maxRestarts: 1,
			backoff:     10 * time.Millisecond,
			crashCount:  2,
			wantState:   MayhemRecognizerStateFailed,
			exitReason:  "settings-disabled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(mayhemInGameOverlayInternalEnv, "")
			SetMayhemInGameStateHandler(nil)
			defer SetMayhemInGameStateHandler(nil)
			defer RegisterMayhemRuntimeStatusProvider(nil)

			a, _ := r325T11NewTestApp(t)
			a.token = "r325-t14b-no-prewarm-token"

			// 模拟 LCU 游戏流尚停留在 GameStart，使进局启动阶段跳过 prewarm，
			// 且推帧时尚无 SSE 订阅者，从而保持 hasMayhemInGamePrewarm()==false。
			a.gameplayFlow.mu.Lock()
			a.gameplayFlow.client = &LCUClient{}
			a.gameplayFlow.phase = "GameStart"
			a.gameplayFlow.mu.Unlock()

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

			var (
				mu        sync.Mutex
				shouldRun = true
				reason    = "mayhem-in-progress"
			)
			procStarted := make(chan *r325T11FakePipeProc, 4)
			sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
				OverlayEmit:      true,
				SyncPollInterval: time.Hour,
				GameTickInterval: time.Hour,
				BaseBackoff:      tc.backoff,
				MaxBackoff:       tc.backoff,
				MaxRestarts:      tc.maxRestarts,
				BuildCatalog:     func(_ context.Context) []MayhemCatalogEntry { return nil },
				EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
					mu.Lock()
					run, rsn := shouldRun, reason
					mu.Unlock()
					return MayhemRecognizerMatchDecision{
						ShouldRun:  run,
						Reason:     rsn,
						GameID:     20261213,
						GameIDHash: "t14bnoprewarm",
						ChampionID: 145,
						Patch:      "16.23",
						SessionKey: "game:20261213",
						Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
					}
				},
				StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
					proc := newR325T11FakePipeProc(8820)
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

			// 1. 首个子进程就绪并推一帧可见状态（此时无 SSE 订阅者，写入英雄缓存与 lastInGameFrame，但不设置 prewarm）。
			var proc *r325T11FakePipeProc
			select {
			case proc = <-procStarted:
			case <-time.After(2 * time.Second):
				t.Fatalf("expected fake proc started")
			}
			if err := WriteMayhemRecognizerLine(proc.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: 8820, CaptureEngine: "bitblt"}); err != nil {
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
			r325T11WaitCondition(t, 2*time.Second, "hero cache and lastInGameFrame populated", func() bool {
				hub.mu.Lock()
				ok := len(hub.inGameHeroCache) > 0 && len(hub.cache.lastInGameFrame) > 0 && hub.cache.inGameVisible
				hub.mu.Unlock()
				return ok
			})

			// 2. 触发子进程崩溃进入目标退避/失败态（崩溃软隐藏后保留英雄缓存与最新帧快照）。
			proc.finish(errors.New("crash-1"))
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
			r325T11WaitCondition(t, 2*time.Second, "soft-hide cleared inGameVisible while keeping cache", func() bool {
				hub.mu.Lock()
				ok := !hub.cache.inGameVisible && len(hub.inGameHeroCache) > 0 && len(hub.cache.lastInGameFrame) > 0
				hub.mu.Unlock()
				return ok
			})

			// 3. 退避/失败态下建立 SSE 订阅，核实 hasMayhemInGamePrewarm()==false（确保后续清理只能经由 wasRetrying 触发）。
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

			if a.hasMayhemInGamePrewarm() {
				t.Fatalf("precondition failed: expected hasMayhemInGamePrewarm()==false before exit")
			}

			// 4. 在 inst==nil 且无 prewarm 状态下离局或关闭开关：必须经由 wasRetrying 补发 destroy:true 并清空缓存。
			mu.Lock()
			shouldRun = false
			reason = tc.exitReason
			mu.Unlock()
			sup.TriggerSync()

			waitR325T13SSEFrame(t, frames, 1500*time.Millisecond, func(f r325T13SSEFrame) bool {
				return strings.Contains(f.Data, `"type":"hide"`) && strings.Contains(f.Data, `"destroy":true`)
			})
			r325T11WaitCondition(t, 2*time.Second, "supervisor transitions to off", func() bool {
				return sup.RecognizerState() == MayhemRecognizerStateOff
			})

			hub.mu.Lock()
			cacheEmpty := len(hub.inGameHeroCache) == 0 && len(hub.cache.lastInGameFrame) == 0 && !hub.cache.inGameVisible
			hub.mu.Unlock()
			if !cacheEmpty {
				t.Fatalf("expected %s exit without prewarm to clear inGameHeroCache and lastInGameFrame", tc.name)
			}

			sseCancel()
			_ = resp.Body.Close()
			r325T11WaitCondition(t, 2*time.Second, "hub subscribers cleaned up", func() bool {
				return hub.subscriberCount() == 0
			})
		})
	}
}
