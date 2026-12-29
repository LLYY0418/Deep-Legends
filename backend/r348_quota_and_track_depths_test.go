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

// TestR348QuotaResetElapsedUsesOneSecondWhenQuotaSufficient 确定性验证：
// 当 429 的 resetAt 在收尾前已经过去、且 120s 窗口剩余额度充足（remaining > specialistVisibleSkillReserve）时，
// 无论当前选手「已有行」（2458 行分支）还是「0 行」（2534 行分支），都按约 now+1s 续扫，绝不误等整段 120s 窗口；
// 当剩余额度确实不足（remaining <= specialistVisibleSkillReserve）时，必须等待至窗口恢复时刻 snap.resetAt。
func TestR348QuotaResetElapsedUsesOneSecondWhenQuotaSufficient(t *testing.T) {
	seedQuotaWindow := func(p *riotProvider, used, limit int, windowEnd time.Time) {
		p.limitMu.Lock()
		defer p.limitMu.Unlock()
		if p.rateHosts == nil {
			p.rateHosts = map[string]*riotHostRate{}
		}
		p.rateHosts[p.clusterHost()] = &riotHostRate{
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					2 * time.Minute: {
						limit: limit,
						used:  used,
						reset: windowEnd,
					},
				},
			},
		}
	}

	makeCase := func(t *testing.T, withExistingRow bool, quotaInsufficient bool) {
		t.Helper()
		const champID int64 = 157
		base := time.Now().Add(-10 * time.Second).Truncate(time.Second)
		var useRealClock atomic.Bool
		nowFn := func() time.Time {
			if useRealClock.Load() {
				return time.Now()
			}
			return base
		}

		ids := []string{"KR_348100"}
		wantFinalRows := 1
		if withExistingRow {
			ids = []string{"KR_348100", "KR_348101", "KR_348102"}
			wantFinalRows = 3
		}

		windowEnd := base.Add(120 * time.Second)
		var rlFailed atomic.Bool
		timelineEntered := make(chan struct{})
		var timelineOnce sync.Once
		stepFailedLogged := make(chan struct{})
		var stepFailedOnce sync.Once
		var provRef atomic.Pointer[riotProvider]

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggMCPHost {
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
			if r.URL.Host == opggPageHost {
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "QuotaAce", Tagline: "KR1", Games: "200", WinRate: 60},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-q","gameName":"QuotaAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				if withExistingRow {
					// 通知 KR_348100 可以返回 429，等 recordFailure 记完 base+4s 后再推进时钟到 base+10s，
					// 保证既有已完成的完整行（>=1），又有已过期的 429 resetAt（确定命中 2458 行分支）。
					timelineOnce.Do(func() { close(timelineEntered) })
					select {
					case <-stepFailedLogged:
					case <-time.After(3 * time.Second):
					}
					if quotaInsufficient {
						if pr := provRef.Load(); pr != nil {
							seedQuotaWindow(pr, 95, 100, windowEnd)
						}
					}
					useRealClock.Store(true)
				}
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				if mid == "KR_348100" && rlFailed.CompareAndSwap(false, true) {
					if withExistingRow {
						select {
						case <-timelineEntered:
						case <-time.After(3 * time.Second):
						}
					}
					resp, err := specialistTestResponse(r, http.StatusTooManyRequests, `{"status":{"status_code":429}}`)
					resp.Header.Set("Retry-After", "4")
					return resp, err
				}
				body := strings.Replace(
					specialistMatchBody(mid, "puuid-q", champID, "complete", true),
					`"puuid":"puuid-q"`,
					`"participantId":1,"puuid":"puuid-q"`,
					1,
				)
				return specialistTestResponse(r, http.StatusOK, body)
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		_, p := r334SpecialistApp(t, rt)
		provRef.Store(p)
		defer p.closeSpecialistState()
		p.starterNow = nowFn
		p.limitNow = nowFn
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "master", division: "I"}
		}
		origDiag := p.champions.diag
		p.champions.diag = func(event map[string]any) {
			if origDiag != nil {
				origDiag(event)
			}
			if event["event"] == "specialist_runes_step_failed" {
				if !withExistingRow {
					if quotaInsufficient {
						seedQuotaWindow(p, 95, 100, windowEnd)
					}
					useRealClock.Store(true)
				}
				stepFailedOnce.Do(func() { close(stepFailedLogged) })
			}
		}

		// 首轮起步先置为额度充足，保证 withExistingRow 的成功对局能顺利产出至少 1 行，
		// 随后在 429 收尾前按用例决定是否置为额度不足（used=95 -> remaining=5）。
		seedQuotaWindow(p, 5, 100, windowEnd)

		first := p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
		})

		if withExistingRow && len(first.Runes) == 0 {
			t.Fatalf("withExistingRow 分支预期首轮至少产出 1 行，实际 0 行 (wait=%d outcome=%s)", first.WaitSeconds, first.Outcome)
		}
		if !withExistingRow && len(first.Runes) != 0 {
			t.Fatalf("zeroRows 分支预期首轮 0 行，实际 %d 行", len(first.Runes))
		}

		p.specialistMu.Lock()
		target := p.specialistTargets[specialistRuneKey(champID, "mid")]
		p.specialistMu.Unlock()
		if target == nil {
			t.Fatalf("target 不存在")
		}
		target.mu.Lock()
		waitUntil := target.players[0].waitUntil
		state := target.players[0].state
		target.mu.Unlock()

		if state != specialistPlayerStateWaiting {
			t.Fatalf("期望进入 waiting 态，实际 state=%s", state)
		}
		nowAfter := p.nowTime()
		waitDur := waitUntil.Sub(nowAfter)
		if quotaInsufficient {
			// 真正额度不足时必须等到窗口恢复时刻（110s）。
			if !waitUntil.Equal(windowEnd) {
				t.Fatalf("额度确实不足时应等待窗口恢复 %v，实际 waitUntil=%v (waitDur=%v)", windowEnd, waitUntil, waitDur)
			}
			return
		}

		// 额度充足且原 resetAt 已过期时必须走 now + 1s 续扫，绝不能误等 110s。
		if waitDur <= 0 || waitDur > 2*time.Second {
			t.Fatalf("额度充足且限流已过时应约 1s 内续扫，实际 waitDur=%v (waitUntil=%v now=%v windowEnd=%v)", waitDur, waitUntil, nowAfter, windowEnd)
		}
		// 不手工调度，直接验证生产代码约 1s 后自动触发续扫并补齐全部行。
		deadline := time.Now().Add(4 * time.Second)
		var doneCount int
		for time.Now().Before(deadline) {
			target.mu.Lock()
			if target.players[0].state == specialistPlayerStateReady && len(target.players[0].runes) == wantFinalRows {
				doneCount = len(target.players[0].runes)
				target.mu.Unlock()
				break
			}
			target.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		if doneCount != wantFinalRows {
			t.Fatalf("预期约 1s 自动续扫补齐 %d 行，实际 %d 行", wantFinalRows, doneCount)
		}
	}

	t.Run("with_rows_quota_sufficient_resumes_in_1s", func(t *testing.T) {
		makeCase(t, true, false)
	})
	t.Run("with_rows_quota_insufficient_waits_window_reset", func(t *testing.T) {
		makeCase(t, true, true)
	})
	t.Run("zero_rows_quota_sufficient_resumes_in_1s", func(t *testing.T) {
		makeCase(t, false, false)
	})
	t.Run("zero_rows_quota_insufficient_waits_window_reset", func(t *testing.T) {
		makeCase(t, false, true)
	})
}

// TestR348ExtractQuotaResetAtRespectsRemainingQuota 验证 extractQuotaResetAt 在裸 errThrottled 或无 Retry-After 的 429 下：
// 仅当剩余额度确实不足（<= specialistVisibleSkillReserve）才返回长窗口 snap.resetAt，额度充足时返回 now+1s。
func TestR348ExtractQuotaResetAtRespectsRemainingQuota(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	windowEnd := base.Add(116 * time.Second)
	p := &riotProvider{
		rateHosts: map[string]*riotHostRate{},
	}
	setQuota := func(used int) {
		p.limitMu.Lock()
		defer p.limitMu.Unlock()
		p.rateHosts[p.clusterHost()] = &riotHostRate{
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					2 * time.Minute: {limit: 100, used: used, reset: windowEnd},
				},
			},
		}
	}

	// 1. 额度充足（剩余 90 > 10）+ 裸 errThrottled -> 应返回 base+1s，绝不能误返回 116s 后的窗口末。
	setQuota(10)
	if got := p.extractQuotaResetAt(errThrottled, base); !got.Equal(base.Add(time.Second)) {
		t.Fatalf("quota sufficient bare errThrottled = %v (wait=%v), want %v", got, got.Sub(base), base.Add(time.Second))
	}
	if got := p.extractQuotaResetAt(&riotStatusError{status: http.StatusTooManyRequests}, base); !got.Equal(base.Add(time.Second)) {
		t.Fatalf("quota sufficient 429 without retryAfter = %v (wait=%v), want %v", got, got.Sub(base), base.Add(time.Second))
	}

	// 2. 额度充足 + 带明确 Retry-After=4 -> 仍严格遵守 Retry-After=4。
	if got := p.extractQuotaResetAt(&riotStatusError{status: http.StatusTooManyRequests, retryAfter: 4}, base); !got.Equal(base.Add(4 * time.Second)) {
		t.Fatalf("explicit retryAfter=4 = %v, want +4s", got.Sub(base))
	}

	// 3. 额度确实不足（剩余 5 <= 10）+ 裸 errThrottled -> 必须返回长窗口 snap.resetAt。
	setQuota(95)
	if got := p.extractQuotaResetAt(errThrottled, base); !got.Equal(windowEnd) {
		t.Fatalf("quota insufficient bare errThrottled = %v, want windowEnd %v", got, windowEnd)
	}
}

// TestR348TrackDepthsCancelBeforeDoneOnceAndOnPanic 验证 trackDepths：
// 1. 确定性 happens-before：在 cancel 尚未返回前，wait.done 与 entry.done 均不得关闭；放行 cancel 后二者关闭且 cancel 仅执行 1 次；
// 2. 重入提前返回时立即调用 cancel 且只执行一次；
// 3. 协程内发生 panic 时 cancel 仍恰好执行一次，且由 recoverPanic 安全兜底不崩溃。
func TestR348TrackDepthsCancelBeforeDoneOnceAndOnPanic(t *testing.T) {
	t.Run("deterministic_cancel_completes_before_done_closes", func(t *testing.T) {
		entry := &liveRecommendationEnrichment{done: make(chan struct{}), expiresAt: time.Now().Add(time.Minute)}
		ch := make(chan opggItemDepthResult, 1)
		cancelEntered := make(chan struct{})
		releaseCancel := make(chan struct{})
		var cancelCount atomic.Int32
		entry.trackDepths(ch, func() {
			if cancelCount.Add(1) == 1 {
				close(cancelEntered)
				<-releaseCancel
			}
		}, time.Now)

		entry.mu.Lock()
		wait := entry.depthsWait
		entry.mu.Unlock()
		if wait == nil {
			t.Fatalf("depthsWait is nil")
		}

		ch <- opggItemDepthResult{err: nil}
		close(ch)

		select {
		case <-cancelEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("cancel was not invoked")
		}

		// cancel 正在执行尚未返回时，wait.done 与 entry.done 都绝不能已关闭。
		select {
		case <-wait.done:
			close(releaseCancel)
			t.Fatalf("wait.done closed before cancel completed")
		case <-entry.done:
			close(releaseCancel)
			t.Fatalf("entry.done closed before cancel completed")
		default:
		}

		close(releaseCancel)
		select {
		case <-wait.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("wait.done did not close after cancel completed")
		}
		entry.waitDone(context.Background(), 2*time.Second)
		select {
		case <-entry.done:
		default:
			t.Fatalf("entry.done did not close after cancel completed")
		}
		// 稍作等待确认 defer 不会二次调用 cancel。
		time.Sleep(20 * time.Millisecond)
		if got := cancelCount.Load(); got != 1 {
			t.Fatalf("cancelCount=%d, want 1", got)
		}
	})

	t.Run("reentrant_early_return_invokes_cancel_once", func(t *testing.T) {
		entry := &liveRecommendationEnrichment{done: make(chan struct{}), expiresAt: time.Now().Add(time.Minute)}
		ch1 := make(chan opggItemDepthResult, 1)
		ch2 := make(chan opggItemDepthResult, 1)
		var c1, c2 atomic.Int32
		entry.trackDepths(ch1, func() { c1.Add(1) }, time.Now)
		entry.trackDepths(ch2, func() { c2.Add(1) }, time.Now)
		if c2.Load() != 1 {
			t.Fatalf("reentrant cancel count=%d, want 1", c2.Load())
		}
		ch1 <- opggItemDepthResult{}
		close(ch1)
		entry.waitDone(context.Background(), time.Second)
		if c1.Load() != 1 || c2.Load() != 1 {
			t.Fatalf("final cancel counts c1=%d c2=%d, want 1,1", c1.Load(), c2.Load())
		}
	})

	t.Run("panic_inside_goroutine_still_invokes_cancel_once", func(t *testing.T) {
		entry := &liveRecommendationEnrichment{done: make(chan struct{}), expiresAt: time.Now().Add(time.Minute)}
		ch := make(chan opggItemDepthResult, 1)
		var cancelCount atomic.Int32
		canceled := make(chan struct{}, 1)
		entry.trackDepths(ch, func() {
			if cancelCount.Add(1) == 1 {
				canceled <- struct{}{}
			}
		}, func() time.Time {
			panic("injected trackDepths panic")
		})
		ch <- opggItemDepthResult{}
		close(ch)
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatalf("panic path did not invoke cancel")
		}
		time.Sleep(30 * time.Millisecond)
		if got := cancelCount.Load(); got != 1 {
			t.Fatalf("panic path cancelCount=%d, want 1", got)
		}
	})
}
