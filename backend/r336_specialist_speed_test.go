package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR336SpecialistSinceLongPollIncrementalAndCompletePrefix 验证：
// 1. since 参数校验（非法/负数返回 400）与顶层 revision 字段（初值 0，每完成一行 +1）；
// 2. 第一局完成后 complete=1&since=0 立即返回（含出装与加点），连续换轮 waiters 归零不触发 abandoned；
// 3. 3 局依次追加，且后局时间线先完成时不会乱序发布，始终只发布连续完整前缀；
// 4. 时间线明确失败（404）的行视为完整并立即发布；
// 5. 不带 since 的旧请求保持等全部扫完才返回；
// 6. specialist_runes_done 诊断包含 first_row_ms 与 total_ms。
func TestR336SpecialistSinceLongPollIncrementalAndCompletePrefix(t *testing.T) {
	const champID int64 = 157
	matchIDs := []string{"KR_336001", "KR_336002", "KR_336003"}

	tl1Gate := make(chan struct{})
	tl2Gate := make(chan struct{})
	tl3Gate := make(chan struct{})
	tl1Entered := make(chan struct{}, 1)
	tl2Entered := make(chan struct{}, 1)
	tl3Entered := make(chan struct{}, 1)

	var reqMu sync.Mutex
	reqCounts := map[string]int{}
	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == opggMCPHost {
			// 公开 OP.GG MCP 榜单请求不属于 Riot 上游额度请求；该桩仅模拟 HTML 榜单，返回 404 走回退。
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
		if r.URL.Host == opggPageHost {
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "R336Ace", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "300", WinRate: 62},
			))
		}
		reqMu.Lock()
		reqCounts[r.URL.Path]++
		reqMu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-r336-ace","gameName":"R336Ace","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			switch {
			case strings.Contains(r.URL.Path, "KR_336001"):
				select {
				case tl1Entered <- struct{}{}:
				default:
				}
				select {
				case <-tl1Gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "KR_336002"):
				select {
				case tl2Entered <- struct{}{}:
				default:
				}
				select {
				case <-tl2Gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "KR_336003"):
				select {
				case tl3Entered <- struct{}{}:
				default:
				}
				select {
				case <-tl3Gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				// 第 3 局模拟时间线明确失败（404），按规范应视为完整行发布。
				return specialistTestResponse(r, http.StatusNotFound, `{"status":{"status_code":404}}`)
			}
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			body := strings.Replace(
				specialistMatchBody(mid, "puuid-r336-ace", champID, "complete", true),
				`"puuid":"puuid-r336-ace"`,
				`"participantId":1,"puuid":"puuid-r336-ace"`,
				1,
			)
			return specialistTestResponse(r, http.StatusOK, body)
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "master", division: "I", winRate: 58, winRateKnown: true}
	}
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
	p.champions.mu.Unlock()

	var diagMu sync.Mutex
	var doneEvents []map[string]any
	p.champions.diag = func(event map[string]any) {
		if event["event"] == "specialist_runes_done" {
			diagMu.Lock()
			doneEvents = append(doneEvents, event)
			diagMu.Unlock()
		}
	}

	// 1. 非法/负数 since 返回 400。
	for _, bad := range []string{"-1", "abc", "-99"} {
		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&since="+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("since=%s expected 400, got %d", bad, rec.Code)
		}
	}

	type apiResp struct {
		Players  []specialistPlayerView       `json:"players"`
		Runes    []gameplayRecommendationRune `json:"runes"`
		Pending  bool                         `json:"pending"`
		Revision int64                        `json:"revision"`
		Reason   string                       `json:"reason"`
	}
	doReq := func(query string) apiResp {
		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var out apiResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode query=%s: %v", query, err)
		}
		return out
	}

	// 2. 启动长轮询 complete=1&since=0，先放行第 1 局时间线，第 2/3 局仍阻塞。
	firstCh := make(chan apiResp, 1)
	go func() {
		firstCh <- doReq("championId=157&position=mid&progressive=1&complete=1&player=0&since=0")
	}()
	select {
	case <-tl1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timeline 1 did not start")
	}
	close(tl1Gate)

	r1 := <-firstCh
	if r1.Revision != 1 || !r1.Pending || len(r1.Runes) != 1 {
		t.Fatalf("round 1 want revision=1 pending=true runes=1, got rev=%d pending=%v runes=%d", r1.Revision, r1.Pending, len(r1.Runes))
	}
	if r1.Runes[0].Build == nil || len(r1.Runes[0].Build.SkillOrder) == 0 {
		t.Fatalf("round 1 rune must include skillOrder together with items")
	}

	// 确认换轮间隙 waiters=0 不会触发 abandoned 或取消扫描。
	p.specialistMu.Lock()
	target := p.specialistTargets[specialistRuneKey(champID, "mid")]
	p.specialistMu.Unlock()
	target.mu.Lock()
	if target.players[0].flight == nil || target.players[0].flight.abandoned {
		target.mu.Unlock()
		t.Fatalf("flight should remain alive and not abandoned between since polls")
	}
	target.mu.Unlock()

	// 3. R338 乱序即发：放行第 3 局（404 明确失败）先于第 2 局，任意完整行应立即发布（rev=2, rows=2），不再被第 2 局阻塞。
	select {
	case <-tl3Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timeline 3 did not start")
	}
	close(tl3Gate)

	r281WaitUntil(t, "row 3 publishes immediately without waiting for row 2", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return target.players[0].revision == 2 && len(target.players[0].runes) == 2
	})

	// 4. 发起下一轮 complete=1&since=2，放行第 2 局时间线后，第 2 局补齐发布，revision 跳至 3。
	secondCh := make(chan apiResp, 1)
	go func() {
		secondCh <- doReq("championId=157&position=mid&progressive=1&complete=1&player=0&since=2")
	}()
	select {
	case <-tl2Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timeline 2 did not start")
	}
	close(tl2Gate)

	r2 := <-secondCh
	if r2.Revision != 3 || len(r2.Runes) != 3 {
		t.Fatalf("round 2 want revision=3 runes=3, got rev=%d runes=%d pending=%v", r2.Revision, len(r2.Runes), r2.Pending)
	}
	if !r2.Runes[2].TimelineSettled {
		t.Fatal("404 timeline must be marked settled in JSON")
	}
	// 如本轮返回时仍在收尾，再拉一次 since=3 立即拿到 pending=false。
	if r2.Pending {
		r3 := doReq("championId=157&position=mid&progressive=1&complete=1&player=0&since=3")
		if r3.Pending || r3.Revision != 3 || len(r3.Runes) != 3 {
			t.Fatalf("final poll want pending=false rev=3 runes=3, got pending=%v rev=%d runes=%d", r3.Pending, r3.Revision, len(r3.Runes))
		}
	}

	// 5. 验证请求总数不高于 0.13.22（1 account + 1 ids + 3 details + 3 timelines = 8，无任何重复请求）。
	reqMu.Lock()
	totalReqs := 0
	for path, count := range reqCounts {
		totalReqs += count
		if count > 1 {
			reqMu.Unlock()
			t.Fatalf("duplicate upstream request on %s: %d", path, count)
		}
	}
	reqMu.Unlock()
	if totalReqs != 8 {
		t.Fatalf("expected exactly 8 upstream requests (1+1+3+3), got %d", totalReqs)
	}

	// 6. 验证 specialist_runes_done 诊断含 first_row_ms 与 total_ms。
	deadline := time.Now().Add(2 * time.Second)
	var doneEvt map[string]any
	for time.Now().Before(deadline) {
		diagMu.Lock()
		if len(doneEvents) > 0 {
			doneEvt = doneEvents[len(doneEvents)-1]
		}
		diagMu.Unlock()
		if doneEvt != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if doneEvt == nil {
		t.Fatal("missing specialist_runes_done diagnostic")
	}
	firstRowMS, ok1 := doneEvt["first_row_ms"].(int64)
	totalMS, ok2 := doneEvt["total_ms"].(int64)
	if !ok1 || !ok2 || firstRowMS < 0 || totalMS < firstRowMS {
		t.Fatalf("invalid diagnostic timings: first_row_ms=%v total_ms=%v", doneEvt["first_row_ms"], doneEvt["total_ms"])
	}
}

// TestR336SpecialistSinceCancelMarksAbandoned 验证带 since 的长轮询在客户端取消（ctx.Done）时仍正确标记 abandoned 并取消扫描。
func TestR336SpecialistSinceCancelMarksAbandoned(t *testing.T) {
	const champID int64 = 238
	detailEntered := make(chan struct{}, 1)
	detailCanceled := make(chan struct{}, 1)

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "CancelAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "900 LP", Games: "150", WinRate: 59},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-cancel","gameName":"CancelAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			return specialistTestResponse(r, http.StatusOK, `["KR_C_1"]`)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			select {
			case detailEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case detailCanceled <- struct{}{}:
			default:
			}
			return nil, r.Context().Err()
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan specialistRunesResult, 1)
	go func() {
		done <- p.requestSpecialistRunesWithOptions(ctx, champID, "zed", "劫", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
			HasSince:    true,
			Since:       0,
		})
	}()

	select {
	case <-detailEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("match detail did not start")
	}
	cancel()

	select {
	case <-detailCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("canceling since waiter should cancel underlying scan")
	}
	<-done
}

// TestR336SpecialistParallelBatchOrderAndStopBoundaries 验证：
// 1. 分批并行读取并发度 >= 2，且严格按 matchIDs 原序输出结果；
// 2. 6 局无样本止损严格停在第 6 局，绝不多发第 7/8 局请求；
// 3. 连续 3 次详情失败严格停在第 3 次，绝不多发第 4 次请求；
// 4. 切换英雄不会串数据。
func TestR336SpecialistParallelBatchOrderAndStopBoundaries(t *testing.T) {
	t.Run("parallel_preserves_order", func(t *testing.T) {
		const champID int64 = 157
		ids := []string{"KR_336101", "KR_336102", "KR_336103"}
		var inFlight, maxInFlight atomic.Int32
		bothIn := make(chan struct{})
		var once sync.Once

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "OrdAce", Tagline: "KR1", Games: "200", WinRate: 60},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-ord","gameName":"OrdAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur >= 2 {
					once.Do(func() { close(bothIn) })
				}
				// 故意让第 1 局比第 3 局更晚返回，验证输出仍按 matchIDs 原序。
				if mid == "KR_336101" {
					select {
					case <-bothIn:
					case <-time.After(time.Second):
					}
					time.Sleep(30 * time.Millisecond)
				}
				defer inFlight.Add(-1)
				body := strings.Replace(
					specialistMatchBody(mid, "puuid-ord", champID, "complete", true),
					`"puuid":"puuid-ord"`,
					`"participantId":1,"puuid":"puuid-ord"`,
					1,
				)
				return specialistTestResponse(r, http.StatusOK, body)
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		_, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "diamond", division: "I"}
		}

		res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
		})
		if maxInFlight.Load() < 2 {
			t.Fatalf("expected parallel batch concurrency >= 2, got %d", maxInFlight.Load())
		}
		if len(res.Runes) != 3 || res.Revision != 3 {
			t.Fatalf("expected 3 runes rev=3, got %d rev=%d", len(res.Runes), res.Revision)
		}
		for i, wantID := range ids {
			if res.Runes[i].runeMatchID != wantID {
				t.Fatalf("rune[%d] matchID=%q, want %q (order broken)", i, res.Runes[i].runeMatchID, wantID)
			}
		}
	})

	t.Run("stop_at_6_no_sample_boundary", func(t *testing.T) {
		var detailCalls atomic.Int32
		ids := make([]string, 10)
		for i := range ids {
			ids[i] = fmt.Sprintf("KR_NS_%d", i+1)
		}
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "NoSample", Tagline: "KR1", Games: "100", WinRate: 55},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-ns","gameName":"NoSample","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.Contains(r.URL.Path, "/matches/KR_"):
				detailCalls.Add(1)
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				body := specialistMatchBody(mid, "puuid-ns", 999, "complete", true)
				return specialistTestResponse(r, http.StatusOK, body)
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})
		_, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()

		res := p.requestSpecialistRunesWithOptions(context.Background(), 157, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
		})
		if len(res.Runes) != 0 || res.Outcome != specialistOutcomeNoPositionSample {
			t.Fatalf("expected empty no-position-sample, got runes=%d outcome=%q", len(res.Runes), res.Outcome)
		}
		// R345 P6-2a：取消 6 场无样本提前止损，扫完已返回的全部 10 场均无样本后返回 empty。
		if detailCalls.Load() != int32(len(ids)) {
			t.Fatalf("expected %d detail requests scanning all returned IDs, got %d", len(ids), detailCalls.Load())
		}
	})

	t.Run("stop_at_3_consecutive_failures_boundary", func(t *testing.T) {
		var detailCalls atomic.Int32
		ids := []string{"KR_F_1", "KR_F_2", "KR_F_3", "KR_F_4", "KR_F_5"}
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "FailAce", Tagline: "KR1", Games: "100", WinRate: 55},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-fail","gameName":"FailAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.Contains(r.URL.Path, "/matches/KR_"):
				detailCalls.Add(1)
				return specialistTestResponse(r, http.StatusInternalServerError, `{"status":{"status_code":500}}`)
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})
		_, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()

		res := p.requestSpecialistRunesWithOptions(context.Background(), 157, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
		})
		if len(res.Runes) != 0 {
			t.Fatalf("expected 0 runes on consecutive failures, got %d", len(res.Runes))
		}
		if detailCalls.Load() != specialistMatchFailureLimit {
			t.Fatalf("expected exactly %d detail requests at failure boundary, got %d", specialistMatchFailureLimit, detailCalls.Load())
		}
	})
}

// TestR336SpecialistParallelBatchPreservesSuccessAcrossRateLimit 验证：
// 同一并行批次内第 1 局遇 429 限流而第 2/3 局已成功时：
// 保留第 2/3 局结果，额度恢复后仅重试第 1 局，第 2/3 局绝不重复请求，最终按原序返回 3 局。
func TestR336SpecialistParallelBatchPreservesSuccessAcrossRateLimit(t *testing.T) {
	const champID int64 = 157
	ids := []string{"KR_336200", "KR_336201", "KR_336202"}
	var rl0FailedOnce atomic.Bool
	var mu sync.Mutex
	counts := map[string]int{}

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == opggMCPHost {
			// 公开 OP.GG MCP 榜单请求不属于 Riot 上游额度请求；该桩仅模拟 HTML 榜单，返回 404 走回退。
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
		if r.URL.Host == opggPageHost {
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "RLAce", Tagline: "KR1", Games: "200", WinRate: 61},
			))
		}
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-rl","gameName":"RLAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(ids)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if mid == "KR_336200" && rl0FailedOnce.CompareAndSwap(false, true) {
				// Retry-After=4 超过单步 3s 队列等待上限，立即返回限流并进入 waiting 续扫。
				resp, err := specialistTestResponse(r, http.StatusTooManyRequests, `{"status":{"status_code":429}}`)
				resp.Header.Set("Retry-After", "4")
				return resp, err
			}
			body := strings.Replace(
				specialistMatchBody(mid, "puuid-rl", champID, "complete", true),
				`"puuid":"puuid-rl"`,
				`"participantId":1,"puuid":"puuid-rl"`,
				1,
			)
			return specialistTestResponse(r, http.StatusOK, body)
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "master", division: "I"}
	}

	first := p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
		PlayerIndex: 0,
		Progressive: true,
		Complete:    true,
	})
	// R347 P5：流式并发下若同批已先产出 >=1 条合格行再遇 429 进入 waiting，则 Pending=false 且 BackgroundPending=true；0 行时仍保持 Pending=true。
	if first.WaitSeconds <= 0 || (len(first.Runes) == 0 && !first.Pending) || (len(first.Runes) > 0 && (first.Pending || !first.BackgroundPending)) {
		t.Fatalf("expected waiting state after 429 on first match, got pending=%v bgPending=%v runes=%d wait=%d",
			first.Pending, first.BackgroundPending, len(first.Runes), first.WaitSeconds)
	}

	// 等待自动续扫完成（Retry-After=4s 后自动恢复）。
	deadline := time.Now().Add(10 * time.Second)
	var finalRes specialistRunesResult
	for time.Now().Before(deadline) {
		p.specialistMu.Lock()
		target := p.specialistTargets[specialistRuneKey(champID, "mid")]
		p.specialistMu.Unlock()
		if target != nil {
			target.mu.Lock()
			if len(target.players) > 0 && target.players[0].state == specialistPlayerStateReady && len(target.players[0].runes) == 3 {
				finalRes = target.snapshotLocked(0, p.nowTime())
				target.mu.Unlock()
				break
			}
			target.mu.Unlock()
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(finalRes.Runes) != 3 {
		t.Fatalf("expected auto-resume to complete 3 runes, got %d", len(finalRes.Runes))
	}
	for i, wantID := range ids {
		if finalRes.Runes[i].runeMatchID != wantID {
			t.Fatalf("rune[%d] matchID=%q want %q", i, finalRes.Runes[i].runeMatchID, wantID)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if counts["/lol/match/v5/matches/KR_336201"] != 1 || counts["/lol/match/v5/matches/KR_336202"] != 1 {
		t.Fatalf("succeeded batch matches must not be re-requested: KR_336201=%d KR_336202=%d",
			counts["/lol/match/v5/matches/KR_336201"], counts["/lol/match/v5/matches/KR_336202"])
	}
}

// TestR336SpecialistLeaderboardDiskCacheBoundedAndAsyncRefresh 验证：
// 1. 非空名单落盘且条数受 specialistLeaderboardRowLimit 上限约束，空名单/失败不写盘；
// 2. 重启后 30 分钟内直接命中磁盘缓存（0 次上游请求）；
// 3. 超过 30 分钟但在 24 小时内直接使用旧名单，同时后台异步刷新，结果留给下一次使用；
// 4. 超过 24 小时后不再使用旧名单，同步重新拉取。
func TestR336SpecialistLeaderboardDiskCacheBoundedAndAsyncRefresh(t *testing.T) {
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	newProvider := func(load func(context.Context, string, string) []championTopPlayer) *riotProvider {
		cp := newChampionProvider()
		cp.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p := newRiotProvider(cp)
		p.specialistBoards.now = clock
		p.specialistBoards.load = load
		return p
	}

	// 1. 空名单不写盘。
	pEmpty := newProvider(func(context.Context, string, string) []championTopPlayer { return nil })
	defer pEmpty.closeSpecialistState()
	if rows, _ := pEmpty.specialistLeaderboard(context.Background(), "yasuo", "mid", false); len(rows) != 0 {
		t.Fatalf("expected empty rows, got %d", len(rows))
	}
	if _, _, ok := pEmpty.readSpecialistLeaderboardDisk(specialistLeaderboardKey("yasuo", "mid"), clock()); ok {
		t.Fatal("empty leaderboard must not be written to disk")
	}

	// 2. 超过上限（15 条）的非空名单写入磁盘后截断到 specialistLeaderboardRowLimit。
	oversized := make([]championTopPlayer, 15)
	for i := range oversized {
		oversized[i] = championTopPlayer{Name: fmt.Sprintf("OldP%d", i), Tagline: "KR1"}
	}
	var loads1 atomic.Int32
	p1 := newProvider(func(context.Context, string, string) []championTopPlayer {
		loads1.Add(1)
		return oversized
	})
	defer p1.closeSpecialistState()
	rows1, lookup1 := p1.specialistLeaderboard(context.Background(), "yasuo", "mid", false)
	if len(rows1) != specialistLeaderboardRowLimit || lookup1.CacheHit || loads1.Load() != 1 {
		t.Fatalf("cold load rows=%d lookup=%+v loads=%d", len(rows1), lookup1, loads1.Load())
	}

	// 3. 模拟重启：10 分钟后新 provider 直接命中磁盘缓存，0 次上游请求。
	advance(10 * time.Minute)
	var loads2 atomic.Int32
	p2 := newProvider(func(context.Context, string, string) []championTopPlayer {
		loads2.Add(1)
		return []championTopPlayer{{Name: "ShouldNotLoad", Tagline: "KR1"}}
	})
	defer p2.closeSpecialistState()
	rows2, lookup2 := p2.specialistLeaderboard(context.Background(), "yasuo", "mid", false)
	if len(rows2) != specialistLeaderboardRowLimit || rows2[0].Name != "OldP0" || !lookup2.CacheHit || lookup2.StaleHit || loads2.Load() != 0 {
		t.Fatalf("warm disk hit rows=%d first=%q lookup=%+v loads=%d", len(rows2), rows2[0].Name, lookup2, loads2.Load())
	}

	// 4. 推进至 2 小时（>30m, <24h）：新 provider 立即返回旧名单并后台异步刷新，刷新结果留给下一次使用。
	advance(2 * time.Hour)
	refreshDone := make(chan struct{}, 1)
	var loads3 atomic.Int32
	p3 := newProvider(func(context.Context, string, string) []championTopPlayer {
		loads3.Add(1)
		defer func() {
			select {
			case refreshDone <- struct{}{}:
			default:
			}
		}()
		return []championTopPlayer{{Name: "FreshP0", Tagline: "KR1"}}
	})
	defer p3.closeSpecialistState()
	rows3, lookup3 := p3.specialistLeaderboard(context.Background(), "yasuo", "mid", false)
	if len(rows3) == 0 || rows3[0].Name != "OldP0" || !lookup3.CacheHit || !lookup3.StaleHit {
		t.Fatalf("stale disk hit should return old board immediately: first=%v lookup=%+v", rows3, lookup3)
	}
	select {
	case <-refreshDone:
	case <-time.After(3 * time.Second):
		t.Fatal("async background refresh did not run for stale disk leaderboard")
	}
	// 等待后台刷新写入完成，再查一次应拿到新名单。
	deadline := time.Now().Add(2 * time.Second)
	var nextRows []championTopPlayer
	for time.Now().Before(deadline) {
		nextRows, _ = p3.specialistLeaderboard(context.Background(), "yasuo", "mid", false)
		if len(nextRows) == 1 && nextRows[0].Name == "FreshP0" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(nextRows) != 1 || nextRows[0].Name != "FreshP0" {
		t.Fatalf("next lookup after async refresh should see FreshP0, got %+v", nextRows)
	}

	// 5. R347 P4：磁盘榜单旧数据可用期延长至 7 天，推进至 7 天 + 1 小时（>7d）后不再使用旧名单，同步重新拉取。
	advance(7*24*time.Hour + time.Hour)
	var loads4 atomic.Int32
	p4 := newProvider(func(context.Context, string, string) []championTopPlayer {
		loads4.Add(1)
		return []championTopPlayer{{Name: "BrandNew", Tagline: "KR1"}}
	})
	defer p4.closeSpecialistState()
	rows4, lookup4 := p4.specialistLeaderboard(context.Background(), "yasuo", "mid", false)
	if len(rows4) != 1 || rows4[0].Name != "BrandNew" || lookup4.CacheHit || loads4.Load() != 1 {
		t.Fatalf("expired >7d should reload synchronously: rows=%+v lookup=%+v loads=%d", rows4, lookup4, loads4.Load())
	}
}
