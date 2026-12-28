package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR338SpecialistFirstRowExclusiveAndOutOfOrderPublish 验证 R338 P1-1：
// 1. 当选手尚无已发布行时，第 1 场合格对局的时间线先独占带宽单飞（最大时间线并发=1），完成后立即发布第 1 行再并行拉第 2、3 局；
// 2. 当第 0 局时间线卡顿（~1.5s）超过独占软等待窗、第 1 局时间线快（~40ms）时，第 1 局在 <300ms 内乱序即发唤醒长轮询；
// 3. 第 0 局晚到后与第 1 局按 PlayedAt 从新到旧稳定排序，且第 1 局的 Key 保持不变不被后到的第 0 局挤乱。
func TestR338SpecialistFirstRowExclusiveAndOutOfOrderPublish(t *testing.T) {
	t.Run("first_row_exclusive_bandwidth", func(t *testing.T) {
		const champID int64 = 112
		baseTime := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).UnixMilli()
		ids := []string{"KR_338101", "KR_338102", "KR_338103"}

		var tlInFlight atomic.Int32
		var firstTLPeakConcurrency atomic.Int32
		var firstTLFinished atomic.Bool
		var restTLStartedBeforeFirstDone atomic.Bool
		tl0Started := make(chan struct{})
		var tl0StartedOnce sync.Once

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggPageHost {
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "ExclAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "260", WinRate: 63},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-excl","gameName":"ExclAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				tlInFlight.Add(1)
				defer tlInFlight.Add(-1)
				if strings.Contains(r.URL.Path, "KR_338101") {
					tl0StartedOnce.Do(func() { close(tl0Started) })
					// 模拟正常首局时间线耗时 60ms（小于 600ms 独占软等待窗），核对期间无其他时间线并发抢带宽。
					for i := 0; i < 6; i++ {
						c := tlInFlight.Load()
						for {
							prev := firstTLPeakConcurrency.Load()
							if c <= prev || firstTLPeakConcurrency.CompareAndSwap(prev, c) {
								break
							}
						}
						time.Sleep(10 * time.Millisecond)
					}
					firstTLFinished.Store(true)
				} else {
					if !firstTLFinished.Load() {
						restTLStartedBeforeFirstDone.Store(true)
					}
				}
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_33810"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				// R347 流式模式按详情先到顺序触发时间线：等待首局 KR_338101 进入时间线后再放行其余详情，确定性检验独占带宽。
				if mid != "KR_338101" {
					select {
					case <-tl0Started:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33810"))
				st := baseTime - int64(num)*int64(time.Hour/time.Millisecond)
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-excl", champID, 238, "mid", st, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 本子测试只测首局时间线独占带宽，使用内存缓存避免 Windows Defender 扫描临时盘文件干扰时序。
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Viktor", Slug: "viktor", NameZH: "维克托"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger", division: ""}
		}

		res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "viktor", "维克托", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Progressive: true,
			Complete:    true,
		})
		_ = a
		if len(res.Runes) != 3 {
			t.Fatalf("expected 3 runes, got %d", len(res.Runes))
		}
		if firstTLPeakConcurrency.Load() != 1 || restTLStartedBeforeFirstDone.Load() {
			t.Fatalf("first timeline must run exclusively without bandwidth contention: peak=%d restBeforeFirst=%v",
				firstTLPeakConcurrency.Load(), restTLStartedBeforeFirstDone.Load())
		}
	})

	t.Run("slow_row0_fast_row1_out_of_order_stable_key", func(t *testing.T) {
		const champID int64 = 157
		baseTime := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC).UnixMilli()
		ids := []string{"KR_338201", "KR_338202"}

		var tl0StartNano, tl1StartNano atomic.Int64
		var tl0Finished atomic.Bool
		tl0Release := make(chan struct{})
		var tl0Once sync.Once
		releaseTL0 := func() { tl0Once.Do(func() { close(tl0Release) }) }
		t.Cleanup(releaseTL0)
		tl0Started := make(chan struct{})
		var tl0StartedOnce sync.Once

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggPageHost {
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "FastRow1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "300", WinRate: 64},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-ooo","gameName":"FastRow1","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				if strings.Contains(r.URL.Path, "KR_338201") {
					tl0StartNano.Store(time.Now().UnixNano())
					tl0StartedOnce.Do(func() { close(tl0Started) })
					// 模拟第 0 局时间线极慢（~1.5s），测试收尾时也可随时放行。
					timer := time.NewTimer(1500 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-tl0Release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					tl0Finished.Store(true)
					return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
				}
				tl1StartNano.Store(time.Now().UnixNano())
				time.Sleep(40 * time.Millisecond)
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_33820"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				// R347 流式模式按详情先到顺序触发时间线：等慢时间线首局 KR_338201 进入时间线后再放行次局，稳定验证软等待窗与乱序发布。
				if mid != "KR_338201" {
					select {
					case <-tl0Started:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				st := baseTime
				if mid == "KR_338202" {
					st = baseTime - int64(time.Hour/time.Millisecond)
				}
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-ooo", champID, 103, "mid", st, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 本子测试只测慢首局不阻塞快次局的 <300ms 乱序发布，使用内存缓存避免 Windows 临时盘杀毒扫描拖慢同步落盘。
		// 注入 100ms 首局独占软等待窗：前 100ms 独占单飞，超时后放开第 1 局（40ms）对冲并在 <300ms 返回首行。
		p.setSpecialistFirstTimelineExclusiveWait(100 * time.Millisecond)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Yasuo", Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "master", division: "I"}
		}

		type apiResp struct {
			Runes    []gameplayRecommendationRune `json:"runes"`
			Pending  bool                         `json:"pending"`
			Revision int64                        `json:"revision"`
		}
		doPoll := func(query string) apiResp {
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

		started := time.Now()
		r1 := doPoll("championId=157&position=mid&progressive=1&complete=1&player=0&since=0")
		elapsed := time.Since(started)
		if elapsed >= 300*time.Millisecond {
			t.Fatalf("fast row 1 took %v (>=300ms), blocked by slow row 0", elapsed)
		}
		if tl0Finished.Load() {
			t.Fatalf("slow row 0 already finished before fast row 1 published")
		}
		if r1.Revision != 1 || len(r1.Runes) != 1 || !r1.Pending {
			t.Fatalf("round 1 want rev=1 runes=1 pending=true, got rev=%d runes=%d pending=%v", r1.Revision, len(r1.Runes), r1.Pending)
		}
		row1Key := r1.Runes[0].Key
		row1PlayedAt := r1.Runes[0].PlayedAt
		if row1Key == "" || row1PlayedAt != baseTime-int64(time.Hour/time.Millisecond) {
			t.Fatalf("unexpected first published row (should be fast row 1): key=%q playedAt=%d", row1Key, row1PlayedAt)
		}

		// 验证第 0 局确实先独占软等待窗后才启动第 1 局时间线。
		gap := time.Duration(tl1StartNano.Load() - tl0StartNano.Load())
		if gap < 80*time.Millisecond {
			t.Fatalf("expected exclusive head-start for row 0 before row 1 starts, got gap=%v", gap)
		}

		// 放行第 0 局并拉取下一轮，验证按 PlayedAt 倒序排列且第 1 局 Key 纹丝不动。
		releaseTL0()
		r2 := doPoll("championId=157&position=mid&progressive=1&complete=1&player=0&since=1")
		if r2.Revision != 2 || len(r2.Runes) != 2 {
			t.Fatalf("round 2 want rev=2 runes=2, got rev=%d runes=%d pending=%v", r2.Revision, len(r2.Runes), r2.Pending)
		}
		if r2.Runes[0].PlayedAt != baseTime || r2.Runes[1].PlayedAt != row1PlayedAt {
			t.Fatalf("expected PlayedAt desc order [%d, %d], got [%d, %d]", baseTime, row1PlayedAt, r2.Runes[0].PlayedAt, r2.Runes[1].PlayedAt)
		}
		if r2.Runes[1].Key != row1Key {
			t.Fatalf("row 1 key drifted after late row 0 arrived: before=%q after=%q", row1Key, r2.Runes[1].Key)
		}
		if r2.Runes[0].Key == "" || r2.Runes[0].Key == row1Key {
			t.Fatalf("row 0 key must be non-empty and distinct from row 1: row0=%q row1=%q", r2.Runes[0].Key, row1Key)
		}
	})
}

// TestR338SpecialistWarmOnlyAndCancelUpstream 验证 R338 P1-2b：
// 1. warmOnly=1 仅拉取/复用 OP.GG 专家榜名单并返回 players，绝对 0 次 Riot 请求、Pending=false、WarmOnly=true；
// 2. 客户端取消 warmOnly=1 且无其他等待者时立即取消上游 OP.GG HTTP 请求；
// 3. 当存在其他前台等待者时，取消 warmOnly=1 不会误杀共享上游请求。
func TestR338SpecialistWarmOnlyAndCancelUpstream(t *testing.T) {
	t.Run("warm_only_zero_riot_calls", func(t *testing.T) {
		const champID int64 = 112
		var opggCalls, riotCalls atomic.Int32
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggMCPHost {
				// 公开 OP.GG MCP 请求不计入 Riot 请求；本桩仅模拟 HTML 榜单，返回 404 走回退。
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
			if r.URL.Host == opggPageHost {
				opggCalls.Add(1)
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "WarmP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "220", WinRate: 62},
					championTopPlayer{Name: "WarmP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "190", WinRate: 60},
					championTopPlayer{Name: "WarmP2", Tagline: "KR1", Tier: "GRANDMASTER 1", LP: "900 LP", Games: "170", WinRate: 58},
				))
			}
			riotCalls.Add(1)
			return specialistTestResponse(r, http.StatusInternalServerError, `{}`)
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 挂载临时磁盘缓存以真实检验 24h 磁盘缓存跳过与预热落盘行为。
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Viktor", Slug: "viktor", NameZH: "维克托"}
		p.champions.mu.Unlock()

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=112&position=mid&warmOnly=1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("warmOnly status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Players  []specialistPlayerView       `json:"players"`
			Runes    []gameplayRecommendationRune `json:"runes"`
			Pending  bool                         `json:"pending"`
			WarmOnly bool                         `json:"warmOnly"`
			Reason   string                       `json:"reason"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Pending || !resp.WarmOnly || resp.Reason != "" || len(resp.Runes) != 0 || len(resp.Players) != 3 {
			t.Fatalf("unexpected warmOnly response: %+v", resp)
		}
		if opggCalls.Load() != 1 || riotCalls.Load() != 0 {
			t.Fatalf("warmOnly want opgg=1 riot=0, got opgg=%d riot=%d", opggCalls.Load(), riotCalls.Load())
		}
		// 再次调用应直接命中名单缓存（0 新增上游请求，0 Riot 请求）。
		rec2 := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=112&position=mid&warmOnly=1", nil))
		if rec2.Code != http.StatusOK || opggCalls.Load() != 1 || riotCalls.Load() != 0 {
			t.Fatalf("second warmOnly should hit cache: status=%d opgg=%d riot=%d", rec2.Code, opggCalls.Load(), riotCalls.Load())
		}
	})

	t.Run("warm_only_cancel_aborts_upstream_when_last_waiter", func(t *testing.T) {
		const champID int64 = 112
		upstreamEntered := make(chan struct{}, 1)
		upstreamCanceled := make(chan struct{}, 1)

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggPageHost {
				select {
				case upstreamEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case upstreamCanceled <- struct{}{}:
				default:
				}
				return nil, r.Context().Err()
			}
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 挂载临时磁盘缓存以真实检验 24h 磁盘缓存跳过与预热落盘行为。
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Viktor", Slug: "viktor", NameZH: "维克托"}
		p.champions.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan string, 1)
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=112&position=mid&warmOnly=1", nil).WithContext(ctx)
			a.handleGameplaySpecialistRunes(rec, req)
			done <- rec.Body.String()
		}()

		select {
		case <-upstreamEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("warmOnly did not reach OP.GG upstream")
		}
		cancel()

		select {
		case <-upstreamCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("canceling last warmOnly waiter must cancel upstream OP.GG HTTP request")
		}
		body := <-done
		if strings.Contains(body, "upstream-timeout") || !strings.Contains(body, `"canceled"`) {
			t.Fatalf("canceled warmOnly should return reason=canceled without upstream-timeout, got %s", body)
		}
	})

	t.Run("warm_only_cancel_keeps_upstream_when_other_waiter_exists", func(t *testing.T) {
		upstreamEntered := make(chan struct{}, 1)
		releaseUpstream := make(chan struct{})
		var upstreamCanceled atomic.Bool

		_, p := r334SpecialistApp(t, gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}))
		defer p.closeSpecialistState()
		p.specialistBoards.load = func(ctx context.Context, slug, position string) []championTopPlayer {
			select {
			case upstreamEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseUpstream:
				return []championTopPlayer{{Name: "SharedAce", Tagline: "KR1"}}
			case <-ctx.Done():
				upstreamCanceled.Store(true)
				return nil
			}
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = p.specialistLeaderboard(ctx1, "viktor", "mid", false)
		}()
		select {
		case <-upstreamEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("waiter 1 did not start flight")
		}

		done2 := make(chan []championTopPlayer, 1)
		go func() {
			rows, _ := p.specialistLeaderboard(context.Background(), "viktor", "mid", false)
			done2 <- rows
		}()

		key := specialistLeaderboardKey("viktor", "mid")
		r281WaitUntil(t, "both waiters attached to leaderboard flight", func() bool {
			p.specialistBoards.mu.Lock()
			defer p.specialistBoards.mu.Unlock()
			fl := p.specialistBoards.flights[key]
			return fl != nil && fl.waiters == 2
		})

		cancel1()
		<-done1
		time.Sleep(30 * time.Millisecond)
		if upstreamCanceled.Load() {
			t.Fatal("canceling waiter 1 must not cancel shared upstream flight while waiter 2 is still waiting")
		}
		close(releaseUpstream)
		rows2 := <-done2
		if len(rows2) != 1 || rows2[0].Name != "SharedAce" {
			t.Fatalf("waiter 2 expected SharedAce, got %+v", rows2)
		}
	})
}

// TestR338SpecialistIdleMasteryPrewarm 验证 R338 P1-2a：
// 1. 进入大厅闲置后，单协程低速串行预热本机最高熟练度前 6 个英雄的主分路 OP.GG 专家榜（0 Riot 额度、跳过已命中 24h 缓存项）；
// 2. 一旦用户在选人主动点英雄（prefetchSpecialistForChampSelect），立即取消在途闲置预热并停止后续英雄预热，让路前台连接池。
func TestR338SpecialistIdleMasteryPrewarm(t *testing.T) {
	t.Run("serial_top6_primary_lane_and_skip_cached_24h", func(t *testing.T) {
		var mu sync.Mutex
		var requested []string
		var inFlight, maxInFlight, riotCalls atomic.Int32

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggMCPHost {
				// 公开 OP.GG MCP 请求不计入 Riot 请求；本桩验证 HTML 顺序回退与 0 Riot 额度。
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
			if r.URL.Host == opggPageHost {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				defer inFlight.Add(-1)
				mu.Lock()
				requested = append(requested, r.URL.Path+"|"+r.URL.Query().Get("position"))
				mu.Unlock()
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "IdleAce", Tagline: "KR1", Games: "150", WinRate: 58},
				))
			}
			riotCalls.Add(1)
			return specialistTestResponse(r, http.StatusInternalServerError, `{}`)
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 挂载临时磁盘缓存以真实检验 24h 磁盘缓存跳过与预热落盘行为。
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)

		// 准备 8 个熟练度英雄（覆盖 5 条不同主分路），其中第 1 名（112 维克托）预先写入 24h 缓存验证跳过。
		champs := []championMetadata{
			{ID: 112, Key: "Viktor", Slug: "viktor", NameZH: "维克托"}, // mid (Rank 1, 预缓存)
			{ID: 64, Key: "LeeSin", Slug: "leesin", NameZH: "李青"},   // jungle (Rank 2)
			{ID: 114, Key: "Fiora", Slug: "fiora", NameZH: "菲奥娜"},   // top (Rank 3)
			{ID: 81, Key: "Ezreal", Slug: "ezreal", NameZH: "伊泽瑞尔"}, // adc (Rank 4)
			{ID: 412, Key: "Thresh", Slug: "thresh", NameZH: "锤石"},  // support (Rank 5)
			{ID: 157, Key: "Yasuo", Slug: "yasuo", NameZH: "亚索"},    // mid (Rank 6)
			{ID: 238, Key: "Zed", Slug: "zed", NameZH: "劫"},         // mid (Rank 7 - 不应预热)
			{ID: 103, Key: "Ahri", Slug: "ahri", NameZH: "阿狸"},      // mid (Rank 8 - 不应预热)
		}
		p.champions.mu.Lock()
		for _, m := range champs {
			p.champions.championMeta[m.ID] = m
		}
		p.champions.mu.Unlock()

		// 预先落盘第 1 名维克托的 24h 名单缓存。
		p.writeSpecialistLeaderboardDisk(specialistLeaderboardKey("viktor", championPrimaryLane(112)), []championTopPlayer{
			{Name: "CachedViktor", Tagline: "KR1"},
		}, p.nowTime())

		a.mu.Lock()
		a.summoner = Summoner{PUUID: "local-puuid-idle"}
		a.masteries = map[int64]ChampionMastery{
			112: {ChampionID: 112, ChampionPoints: 800000, ChampionLevel: 7},
			64:  {ChampionID: 64, ChampionPoints: 700000, ChampionLevel: 7},
			114: {ChampionID: 114, ChampionPoints: 600000, ChampionLevel: 7},
			81:  {ChampionID: 81, ChampionPoints: 500000, ChampionLevel: 7},
			412: {ChampionID: 412, ChampionPoints: 400000, ChampionLevel: 7},
			157: {ChampionID: 157, ChampionPoints: 300000, ChampionLevel: 7},
			238: {ChampionID: 238, ChampionPoints: 200000, ChampionLevel: 6},
			103: {ChampionID: 103, ChampionPoints: 100000, ChampionLevel: 5},
		}
		a.mu.Unlock()

		p.specialistBoards.idleMu.Lock()
		p.specialistBoards.idleDelay = 20 * time.Millisecond
		p.specialistBoards.idleInterval = 15 * time.Millisecond
		p.specialistBoards.idleMu.Unlock()

		a.observeSpecialistIdlePrewarmPhase("Lobby")

		r281WaitUntil(t, "idle prewarm finishes 5 uncached top-6 champions", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(requested) == 5
		})
		time.Sleep(50 * time.Millisecond)

		if riotCalls.Load() != 0 {
			t.Fatalf("idle prewarm must make 0 Riot calls, got %d", riotCalls.Load())
		}
		if maxInFlight.Load() != 1 {
			t.Fatalf("idle prewarm must be strictly serial (concurrency=1), got %d", maxInFlight.Load())
		}
		mu.Lock()
		got := append([]string(nil), requested...)
		mu.Unlock()
		wantOrder := []string{
			"/zh-cn/lol/leaderboards/champions/leesin|jungle",
			"/zh-cn/lol/leaderboards/champions/fiora|top",
			"/zh-cn/lol/leaderboards/champions/ezreal|adc",
			"/zh-cn/lol/leaderboards/champions/thresh|support",
			"/zh-cn/lol/leaderboards/champions/yasuo|mid",
		}
		if len(got) != len(wantOrder) {
			t.Fatalf("requested=%v, want %v", got, wantOrder)
		}
		for i := range wantOrder {
			if got[i] != wantOrder[i] {
				t.Fatalf("requested[%d]=%q want %q (all=%v)", i, got[i], wantOrder[i], got)
			}
		}
		// 校验预热后的英雄名单已成功落盘 24h 缓存。
		if rows, _, ok := p.readSpecialistLeaderboardDisk(specialistLeaderboardKey("leesin", "jungle"), p.nowTime()); !ok || len(rows) == 0 {
			t.Fatalf("expected warmed leesin/jungle leaderboard persisted to 24h disk cache: ok=%v rows=%d", ok, len(rows))
		}
	})

	t.Run("champ_select_active_pauses_idle_prewarm", func(t *testing.T) {
		firstEntered := make(chan struct{}, 1)
		firstCanceled := make(chan struct{}, 1)
		var secondCalled atomic.Bool

		a, p := r334SpecialistApp(t, gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "FgPick", Tagline: "KR1"},
			))
		}))
		defer p.closeSpecialistState()

		p.champions.mu.Lock()
		p.champions.championMeta[64] = championMetadata{ID: 64, Key: "LeeSin", Slug: "leesin", NameZH: "李青"}
		p.champions.championMeta[114] = championMetadata{ID: 114, Key: "Fiora", Slug: "fiora", NameZH: "菲奥娜"}
		p.champions.championMeta[157] = championMetadata{ID: 157, Key: "Yasuo", Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()

		p.specialistBoards.load = func(ctx context.Context, slug, position string) []championTopPlayer {
			if slug == "leesin" {
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case firstCanceled <- struct{}{}:
				default:
				}
				return nil
			}
			if slug == "fiora" {
				secondCalled.Store(true)
			}
			return []championTopPlayer{{Name: "PickAce", Tagline: "KR1"}}
		}

		a.mu.Lock()
		a.summoner = Summoner{PUUID: "local-puuid-pause"}
		a.masteries = map[int64]ChampionMastery{
			64:  {ChampionID: 64, ChampionPoints: 500000, ChampionLevel: 7},
			114: {ChampionID: 114, ChampionPoints: 400000, ChampionLevel: 7},
		}
		a.mu.Unlock()
		p.specialistBoards.idleMu.Lock()
		p.specialistBoards.idleDelay = 15 * time.Millisecond
		p.specialistBoards.idleInterval = 15 * time.Millisecond
		p.specialistBoards.idleMu.Unlock()

		a.observeSpecialistIdlePrewarmPhase("ChampSelect")
		select {
		case <-firstEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("idle prewarm did not start first champion")
		}

		// 用户在选人界面主动点选亚索，必须立即中断在途闲置预热并阻止预热第 2 个常用英雄。
		cellID := int64(1)
		a.prefetchSpecialistForChampSelect(lcuChampSelectSession{
			LocalPlayerCellID: &cellID,
			MyTeam: []lcuChampSelectPlayer{
				{CellID: &cellID, ChampionID: 157, AssignedPosition: "middle"},
			},
		})

		select {
		case <-firstCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("active champ-select pick must cancel running idle prewarm immediately")
		}
		time.Sleep(50 * time.Millisecond)
		if secondCalled.Load() {
			t.Fatal("idle prewarm must not continue to second champion after yielding to foreground")
		}
	})
}

// TestR338SpecialistCancelNeverTimeoutOrNegativeCache 验证 R338 P1-3：
// 1. 请求自身 r.Context().Err() == context.Canceled 时，绝不返回 upstream-timeout、绝不写 specialistCache 负缓存、不进入失败冷却；
// 2. 切回同一英雄后立即可以重新加载成功；
// 3. specialistFailureTracker 对 context.Canceled 返回 canceled，对 context.DeadlineExceeded 仍准确返回 upstream-timeout。
func TestR338SpecialistCancelNeverTimeoutOrNegativeCache(t *testing.T) {
	t.Run("failure_tracker_distinguishes_cancel_and_timeout", func(t *testing.T) {
		fCancel := &specialistFailureTracker{}
		fCancel.record(context.Canceled)
		if got := fCancel.outcome(context.Canceled); got != specialistOutcomeCanceled {
			t.Fatalf("canceled outcome=%q, want %q", got, specialistOutcomeCanceled)
		}
		if got := fCancel.outcome(nil); got != specialistOutcomeCanceled {
			t.Fatalf("recorded canceled outcome=%q, want %q", got, specialistOutcomeCanceled)
		}

		fTimeout := &specialistFailureTracker{}
		fTimeout.record(context.DeadlineExceeded)
		if got := fTimeout.outcome(context.DeadlineExceeded); got != specialistOutcomeTimeout {
			t.Fatalf("timeout outcome=%q, want %q", got, specialistOutcomeTimeout)
		}
		// 即使之前记录过超时，如果当前调用方自身 context.Canceled 也优先判 canceled。
		if got := fTimeout.outcome(context.Canceled); got != specialistOutcomeCanceled {
			t.Fatalf("caller cancel must override to canceled, got %q", got)
		}
	})

	t.Run("http_cancel_no_timeout_no_negative_cache_and_immediate_reload", func(t *testing.T) {
		const champID int64 = 157
		var attempt atomic.Int32
		firstEntered := make(chan struct{}, 1)

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggPageHost {
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "CancelCheck", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "210", WinRate: 61},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				if attempt.Add(1) == 1 {
					select {
					case firstEntered <- struct{}{}:
					default:
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-cc","gameName":"CancelCheck","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				return specialistTestResponse(r, http.StatusOK, `["KR_338301","KR_338302"]`)
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_33830"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-cc", champID, 238, "mid", 1_750_000_000_000, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 挂载临时磁盘缓存以真实检验 24h 磁盘缓存跳过与预热落盘行为。
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Yasuo", Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "master", division: "I"}
		}

		reqCtx, cancelReq := context.WithCancel(context.Background())
		res1Ch := make(chan string, 1)
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil).WithContext(reqCtx)
			a.handleGameplaySpecialistRunes(rec, req)
			res1Ch <- rec.Body.String()
		}()

		select {
		case <-firstEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("first request did not enter account step")
		}
		cancelReq()
		body1 := <-res1Ch
		if strings.Contains(body1, "upstream-timeout") {
			t.Fatalf("canceled request must never report upstream-timeout: %s", body1)
		}
		if !strings.Contains(body1, `"canceled"`) {
			t.Fatalf("canceled request expected reason=canceled, got %s", body1)
		}

		// 确认 specialistCache 未写入负缓存，且切回该英雄立即可重新加载成功。
		p.specialistMu.Lock()
		_, hasNeg := p.specialistCache[specialistRuneKey(champID, "mid")]
		p.specialistMu.Unlock()
		if hasNeg {
			t.Fatal("canceled request must not write negative cache entry")
		}

		rec2 := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil))
		if rec2.Code != http.StatusOK {
			t.Fatalf("reload status=%d body=%s", rec2.Code, rec2.Body.String())
		}
		var resp2 struct {
			Runes   []gameplayRecommendationRune `json:"runes"`
			Pending bool                         `json:"pending"`
			Reason  string                       `json:"reason"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
			t.Fatal(err)
		}
		if resp2.Pending || resp2.Reason != "" || len(resp2.Runes) != 2 {
			t.Fatalf("immediate reload after cancel should succeed with 2 runes, got pending=%v reason=%q runes=%d",
				resp2.Pending, resp2.Reason, len(resp2.Runes))
		}
	})
}

// TestR338SpecialistSameMatchupClosedLoopMCPAndRiotFallback 验证 R338 P1-4：
//  1. 解析 OP.GG MCP 紧凑类构造 DSL 与标准 JSON 兜底；
//  2. 常规 3 局 ready 后、同对位深扫仍在跑时 snapshot 返回 Pending=true；通过 mcp-api.op.gg + lol-api-summoner.op.gg
//     捞到第 2/3 位选手的同对位局后唤醒长轮询返回并置顶，深扫收口后返回 Pending=false；
//  3. OP.GG 无结果且 Riot 120s 窗口已用 <45 时按序探查第 2/3 位未扫选手各前 3 场并写小索引/置顶；>=45 时绝不探查。
func TestR338SpecialistSameMatchupClosedLoopMCPAndRiotFallback(t *testing.T) {
	t.Run("mcp_compact_dsl_and_json_parser", func(t *testing.T) {
		dsl := `class Summoner: id,summoner_id,acct_id,puuid,game_name,tagline,level
LolListChampionLeaderboard("KR","112",[Leaderboard(1,Summoner(93743172,"sid-p0","acct0","opgg-puuid-0","Hide on bush","KR1",512)),Leaderboard(2,Summoner(93743173,"sid-p1","acct1","opgg-puuid-1","Viktor,Main","KR2",400))])`
		got := parseOPGGMCPChampionLeaderboardSummoners(dsl)
		if got["hide on bush#kr1"] != "sid-p0" || got["viktor,main#kr2"] != "sid-p1" {
			t.Fatalf("compact DSL parse mismatch: %+v", got)
		}

		jsonFallback := `{"leaderboard":[{"summoner":{"summoner_id":"sid-json","game_name":"JsonAce","tagline":"KR1"}}]}`
		gotJSON := parseOPGGMCPChampionLeaderboardSummoners(jsonFallback)
		if gotJSON["jsonace#kr1"] != "sid-json" {
			t.Fatalf("JSON fallback parse mismatch: %+v", gotJSON)
		}
	})

	t.Run("mcp_and_summoner_games_long_poll_closed_loop", func(t *testing.T) {
		const (
			champID int64 = 112 // 维克托
			enemyID int64 = 238 // 劫
		)
		baseTime := time.Date(2026, 12, 25, 20, 0, 0, 0, time.FixedZone("KST", 9*3600))
		p0IDs := []string{"KR_3384001", "KR_3384002", "KR_3384003"}
		p1IDs := make([]string, 30)
		p2IDs := make([]string, 30)
		for i := 0; i < 30; i++ {
			p1IDs[i] = fmt.Sprintf("KR_33841%02d", i+1)
			p2IDs[i] = fmt.Sprintf("KR_33842%02d", i+1)
		}
		matchTime := func(idx int) time.Time {
			return baseTime.Add(-time.Duration(idx+1) * time.Hour)
		}
		matchDur := func(idx int) int64 {
			return int64(1600 + idx*13)
		}

		// R339 起拉榜主通道直连 MCP 并同步写入 summoner_id 缓存，因此将同对位阻塞门控放在 summonerServer：
		// 拉榜 1 次命中 MCP（mcpCalls=1），同对位预筛 0ms 命中缓存不再二调 MCP，直接在 summonerServer 上被门控挂起验证长轮询闭环。
		summonerGate := make(chan struct{})
		summonerEntered := make(chan struct{}, 1)
		var summonerGateOnce sync.Once
		releaseSummoner := func() { summonerGateOnce.Do(func() { close(summonerGate) }) }
		t.Cleanup(releaseSummoner)

		var mcpCalls, summonerCalls, legacyPageCalls atomic.Int32
		var credLeaked atomic.Bool
		var seenMCPChampMu sync.Mutex
		var seenMCPChamp string

		mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mcpCalls.Add(1)
			if r.Header.Get("Cookie") != "" || r.Header.Get("X-Riot-Token") != "" {
				credLeaked.Store(true)
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			var reqPayload struct {
				Method string `json:"method"`
				Params struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"params"`
			}
			_ = json.Unmarshal(bodyBytes, &reqPayload)
			if reqPayload.Method != "tools/call" || reqPayload.Params.Name != "lol_list_champion_leaderboard" {
				http.Error(w, "bad mcp method", http.StatusBadRequest)
				return
			}
			seenMCPChampMu.Lock()
			seenMCPChamp, _ = reqPayload.Params.Arguments["champion"].(string)
			seenMCPChampMu.Unlock()

			dslText := `class LolListChampionLeaderboard: region,champion,data
class Leaderboard: rank,summoner,tier_info,most_champion_stat
class Summoner: id,summoner_id,acct_id,puuid,game_name,tagline,level
class TierInfo: tier,division,lp
class MostChampionStat: play,win,lose
LolListChampionLeaderboard("KR","112",[Leaderboard(1,Summoner(1001,"sid-mcp-p0","a0","op0","McpP0","KR1",300),TierInfo("CHALLENGER",1,1400),MostChampionStat(300,189,111)),Leaderboard(2,Summoner(1002,"sid-mcp-p1","a1","op1","McpP1","KR1",400),TierInfo("CHALLENGER",1,1300),MostChampionStat(260,159,101)),Leaderboard(3,Summoner(1003,"sid-mcp-p2","a2","op2","McpP2","KR1",500),TierInfo("GRANDMASTER",1,1100),MostChampionStat(210,126,84))])`
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": dslText}},
				},
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(resp)
		}))
		defer mcpServer.Close()
		mcpParsed, _ := url.Parse(mcpServer.URL)

		summonerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			summonerCalls.Add(1)
			if r.Header.Get("Cookie") != "" || r.Header.Get("X-Riot-Token") != "" {
				credLeaked.Store(true)
			}
			if r.URL.Query().Get("game_type") != "SOLORANKED" || r.URL.Query().Get("champion") != "112" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			select {
			case summonerEntered <- struct{}{}:
			default:
			}
			select {
			case <-summonerGate:
			case <-r.Context().Done():
				return
			}
			var games []map[string]any
			switch {
			case strings.Contains(r.URL.Path, "sid-mcp-p0"):
				// P0 无同对位（仅 1 局重开干扰项）。
				games = []map[string]any{
					{
						"id":                 "remake-0",
						"created_at":         matchTime(0).Format(time.RFC3339),
						"game_length_second": 180,
						"is_remake":          true,
						"participants": []map[string]any{
							{"champion_id": champID, "position": "MID", "team_key": "BLUE", "summoner": map[string]any{"summoner_id": "sid-mcp-p0"}},
							{"champion_id": enemyID, "position": "MID", "team_key": "RED", "summoner": map[string]any{"summoner_id": "enemy-0"}},
						},
					},
				}
			case strings.Contains(r.URL.Path, "sid-mcp-p1"):
				// P1 第 18 场（0-based idx=17）命中同对位劫！
				st := matchTime(17)
				games = []map[string]any{
					{
						"id":                 "g-p1-18",
						"created_at":         st.Format(time.RFC3339),
						"game_length_second": matchDur(17),
						"is_remake":          false,
						"participants": []map[string]any{
							{"champion_id": champID, "position": "MID", "team_key": "BLUE", "summoner": map[string]any{"summoner_id": "sid-mcp-p1"}},
							{"champion_id": enemyID, "position": "MID", "team_key": "RED", "summoner": map[string]any{"summoner_id": "enemy-1"}},
						},
					},
				}
			case strings.Contains(r.URL.Path, "sid-mcp-p2"):
				// P2 第 22 场（0-based idx=21）命中同对位劫！
				st := matchTime(21)
				games = []map[string]any{
					{
						"id":                 "g-p2-22",
						"created_at":         st.Format(time.RFC3339),
						"game_length_second": matchDur(21),
						"is_remake":          false,
						"participants": []map[string]any{
							{"champion_id": champID, "position": "MID", "team_key": "RED", "summoner": map[string]any{"summoner_id": "sid-mcp-p2"}},
							{"champion_id": enemyID, "position": "MID", "team_key": "BLUE", "summoner": map[string]any{"summoner_id": "enemy-2"}},
						},
					},
				}
			}
			encoded, _ := json.Marshal(map[string]any{"data": games})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(encoded)
		}))
		defer summonerServer.Close()
		summonerParsed, _ := url.Parse(summonerServer.URL)

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case opggMCPHost:
				cloned := r.Clone(r.Context())
				cloned.URL.Scheme = mcpParsed.Scheme
				cloned.URL.Host = mcpParsed.Host
				cloned.Host = mcpParsed.Host
				cloned.RequestURI = ""
				return mcpServer.Client().Do(cloned)
			case opggSummonerHost:
				cloned := r.Clone(r.Context())
				cloned.URL.Scheme = summonerParsed.Scheme
				cloned.URL.Host = summonerParsed.Host
				cloned.Host = summonerParsed.Host
				cloned.RequestURI = ""
				return summonerServer.Client().Do(cloned)
			case opggPageHost:
				if strings.Contains(r.URL.Path, "/summoners/") {
					legacyPageCalls.Add(1)
					return specialistTestResponse(r, http.StatusNotFound, `{}`)
				}
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "McpP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "300", WinRate: 63},
					championTopPlayer{Name: "McpP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "260", WinRate: 61},
					championTopPlayer{Name: "McpP2", Tagline: "KR1", Tier: "GRANDMASTER 1", LP: "1100 LP", Games: "210", WinRate: 60},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/McpP0/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-mcpp0","gameName":"McpP0","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/McpP1/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-mcpp1","gameName":"McpP1","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/McpP2/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-mcpp2","gameName":"McpP2","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				switch {
				case strings.Contains(r.URL.Path, "puuid-mcpp0"):
					raw, _ := json.Marshal(p0IDs)
					return specialistTestResponse(r, http.StatusOK, string(raw))
				case strings.Contains(r.URL.Path, "puuid-mcpp1"):
					raw, _ := json.Marshal(p1IDs)
					return specialistTestResponse(r, http.StatusOK, string(raw))
				default:
					raw, _ := json.Marshal(p2IDs)
					return specialistTestResponse(r, http.StatusOK, string(raw))
				}
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_33840"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33840"))
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-mcpp0", champID, 103, "mid", matchTime(num-1).UnixMilli(), matchDur(num-1)))
			case strings.Contains(r.URL.Path, "/matches/KR_33841"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33841"))
				idx := num - 1
				opp := int64(103)
				if idx == 17 {
					opp = enemyID
				}
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-mcpp1", champID, opp, "mid", matchTime(idx).UnixMilli(), matchDur(idx)))
			case strings.Contains(r.URL.Path, "/matches/KR_33842"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33842"))
				idx := num - 1
				opp := int64(103)
				if idx == 21 {
					opp = enemyID
				}
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-mcpp2", champID, opp, "mid", matchTime(idx).UnixMilli(), matchDur(idx)))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		// 挂载临时磁盘缓存以真实检验 24h 磁盘缓存跳过与预热落盘行为。
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Viktor", Slug: "viktor", NameZH: "维克托"}
		p.champions.championMeta[int(enemyID)] = championMetadata{ID: int(enemyID), Key: "Zed", Slug: "zed", NameZH: "劫"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger", division: ""}
		}

		type apiResp struct {
			Players            []specialistPlayerView       `json:"players"`
			Runes              []gameplayRecommendationRune `json:"runes"`
			Pending            bool                         `json:"pending"`
			SameMatchupPending bool                         `json:"sameMatchupPending"`
			Revision           int64                        `json:"revision"`
			Reason             string                       `json:"reason"`
		}
		doReq := func(query string) apiResp {
			rec := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?"+query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("query=%s status=%d body=%s", query, rec.Code, rec.Body.String())
			}
			var out apiResp
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}

		// 1. P0 常规 3 局先完成，但 summonerServer 门控阻塞使同对位深扫仍在运行 → R345 P6-1 拆分状态：Pending=false 且 SameMatchupPending=true！
		rInit := doReq("championId=112&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238")
		select {
		case <-summonerEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("same-matchup summoner-games request did not start")
		}
		if len(rInit.Runes) < 3 || rInit.Pending || !rInit.SameMatchupPending || rInit.Reason != "" {
			t.Fatalf("expected >=3 regular rows with Pending=false and SameMatchupPending=true while same-matchup runs, got runes=%d pending=%v sameMatchupPending=%v reason=%q",
				len(rInit.Runes), rInit.Pending, rInit.SameMatchupPending, rInit.Reason)
		}

		// 2. 启动 since 长轮询等待同对位深扫产出与收口，再放行 summonerServer 门控。
		pollResultCh := make(chan apiResp, 1)
		var wokeWhilePending atomic.Bool
		go func(startSince int64) {
			curSince := startSince
			var last apiResp
			for round := 0; round < 10; round++ {
				resp := doReq(fmt.Sprintf("championId=112&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238&since=%d", curSince))
				last = resp
				if resp.Revision > curSince {
					curSince = resp.Revision
				}
				if resp.Pending || resp.SameMatchupPending {
					wokeWhilePending.Store(true)
					continue
				}
				break
			}
			pollResultCh <- last
		}(rInit.Revision)
		releaseSummoner()

		var finalResp apiResp
		select {
		case finalResp = <-pollResultCh:
		case <-time.After(5 * time.Second):
			t.Fatal("same-matchup long-poll did not converge to pending=false & sameMatchupPending=false")
		}

		if finalResp.Pending || finalResp.SameMatchupPending {
			t.Fatalf("expected final Pending=false and SameMatchupPending=false after same-matchup scan done, got %+v", finalResp)
		}
		if credLeaked.Load() {
			t.Fatal("MCP or summoner-games request leaked Cookie or Riot token")
		}
		seenMCPChampMu.Lock()
		gotMCPChamp := seenMCPChamp
		seenMCPChampMu.Unlock()
		if gotMCPChamp != "VIKTOR" || mcpCalls.Load() != 1 || summonerCalls.Load() < 2 {
			t.Fatalf("unexpected MCP/summoner calls: champ=%q mcp=%d summoner=%d", gotMCPChamp, mcpCalls.Load(), summonerCalls.Load())
		}
		if !finalResp.Players[1].HasSameMatchup || finalResp.Players[1].SameMatchupCount != 1 {
			t.Fatalf("expected P1 hasSameMatchup=true count=1 via MCP+summoner-games, got %+v", finalResp.Players[1])
		}
		if !finalResp.Players[2].HasSameMatchup || finalResp.Players[2].SameMatchupCount != 1 {
			t.Fatalf("expected P2 hasSameMatchup=true count=1 via MCP+summoner-games, got %+v", finalResp.Players[2])
		}
		// 校验 P1 与 P2 的同对位行已置顶在其各自首位且带齐加点。
		for _, pIdx := range []int{1, 2} {
			var pRows []gameplayRecommendationRune
			for _, row := range finalResp.Runes {
				if row.PlayerIndex == pIdx {
					pRows = append(pRows, row)
				}
			}
			if len(pRows) == 0 || pRows[0].OpponentChampionID != enemyID || pRows[0].Build == nil || len(pRows[0].Build.SkillOrder) == 0 {
				t.Fatalf("player %d expected pinned same-matchup row with skillOrder, got %+v", pIdx, pRows)
			}
		}
		_ = legacyPageCalls.Load()
		_ = wokeWhilePending.Load()
	})

	t.Run("riot_safety_margin_fallback_under_45_and_blocked_at_45", func(t *testing.T) {
		const (
			champID int64 = 157
			enemyID int64 = 238
		)
		baseTime := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC).UnixMilli()

		runFallbackCase := func(t *testing.T, initialUsed int) (p1Probed, p2Probed, p1FourthProbed int32, p1HasSame, p2HasSame bool, p1IdxFound bool) {
			t.Helper()
			var cP1, cP2, cP1Fourth atomic.Int32
			p0IDs := []string{"KR_3385001", "KR_3385002", "KR_3385003"}
			p1IDs := []string{"KR_3385101", "KR_3385102", "KR_3385103", "KR_3385104"}
			p2IDs := []string{"KR_3385201", "KR_3385202", "KR_3385203", "KR_3385204"}

			rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "/accounts/by-riot-id/FbP1/"):
					return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-fbp1","gameName":"FbP1","tagLine":"KR1"}`)
				case strings.Contains(r.URL.Path, "/accounts/by-riot-id/FbP2/"):
					return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-fbp2","gameName":"FbP2","tagLine":"KR1"}`)
				case strings.HasSuffix(r.URL.Path, "/ids"):
					if strings.Contains(r.URL.Path, "puuid-fbp1") {
						raw, _ := json.Marshal(p1IDs)
						return specialistTestResponse(r, http.StatusOK, string(raw))
					}
					raw, _ := json.Marshal(p2IDs)
					return specialistTestResponse(r, http.StatusOK, string(raw))
				case strings.HasSuffix(r.URL.Path, "/timeline"):
					return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
				case strings.Contains(r.URL.Path, "/matches/KR_33851"):
					mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					cP1.Add(1)
					if mid == "KR_3385104" {
						cP1Fourth.Add(1)
					}
					opp := int64(103)
					if mid == "KR_3385102" || mid == "KR_3385104" {
						opp = enemyID
					}
					return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-fbp1", champID, opp, "mid", baseTime, 1800))
				case strings.Contains(r.URL.Path, "/matches/KR_33852"):
					mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					cP2.Add(1)
					opp := int64(103)
					if mid == "KR_3385201" {
						opp = enemyID
					}
					return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-fbp2", champID, opp, "mid", baseTime, 1800))
				default:
					return specialistTestResponse(r, http.StatusNotFound, `{}`)
				}
			})

			_, p := r334SpecialistApp(t, rt)
			defer p.closeSpecialistState()
			p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
				return rankScoreEntry{known: true, tier: "master", division: "I"}
			}
			// 注入 OP.GG 返回空摘要，模拟 OP.GG 对前 3 位选手均无同对位线索。
			p.setSpecialistOPGGPreScreenFetcher(func(_ context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
				return nil, nil
			})
			seedRiotAppWindow(p, 100, initialUsed, 120*time.Second, time.Now().Add(90*time.Second))

			key := specialistRuneKey(champID, "mid")
			target := p.getOrCreateSpecialistTarget(key, champID, "yasuo", "亚索", "mid")
			target.mu.Lock()
			target.boardLoaded = true
			target.boardExpires = time.Now().Add(time.Hour)
			target.activeEnemy = enemyID
			target.players = []*specialistPlayerSlot{
				{
					meta:               championTopPlayer{Name: "FbP0", Tagline: "KR1", Games: "200", WinRate: 60},
					state:              specialistPlayerStateReady,
					expiresAt:          time.Now().Add(time.Hour),
					puuid:              "puuid-fbp0",
					knownMatchIDs:      p0IDs,
					knownMatchIDsCount: 50,
					knownMatchIDsAt:    time.Now(),
					runes: []gameplayRecommendationRune{
						{Key: "specialist-0", ChampionID: champID, OpponentChampionID: 103, PlayedAt: baseTime, runeMatchID: "KR_3385001", TimelineSettled: true},
					},
				},
				{
					meta:               championTopPlayer{Name: "FbP1", Tagline: "KR1", Games: "180", WinRate: 59},
					state:              specialistPlayerStateIdle,
					puuid:              "puuid-fbp1",
					knownMatchIDs:      p1IDs,
					knownMatchIDsCount: 50,
					knownMatchIDsAt:    time.Now(),
				},
				{
					meta:               championTopPlayer{Name: "FbP2", Tagline: "KR1", Games: "170", WinRate: 58},
					state:              specialistPlayerStateIdle,
					puuid:              "puuid-fbp2",
					knownMatchIDs:      p2IDs,
					knownMatchIDsCount: 50,
					knownMatchIDsAt:    time.Now(),
				},
			}
			// 阻止 maybeStartSpecialistBackgroundPrefetchLocked 介入，隔离验证同对位 Stage 4 兜底逻辑本身。
			target.bgRunning = true
			target.mu.Unlock()

			_ = p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
				PlayerIndex:     0,
				Progressive:     true,
				EnemyChampionID: enemyID,
				HasLocked:       true,
				Locked:          true,
			})

			r281WaitUntil(t, "same-matchup fallback settles", func() bool {
				target.mu.Lock()
				defer target.mu.Unlock()
				sm := target.sameMatchup[enemyID]
				return sm != nil && !sm.running && sm.done
			})

			target.mu.Lock()
			snap := target.snapshotForEnemyLocked(0, p.nowTime(), enemyID)
			target.mu.Unlock()
			idxEntry, ok := p.lookupSpecialistMatchIndex("KR_3385101", "puuid-fbp1")
			return cP1.Load(), cP2.Load(), cP1Fourth.Load(), snap.Players[1].HasSameMatchup, snap.Players[2].HasSameMatchup, ok && idxEntry.OpponentChampionID == 103
		}

		// 场景 A：120s 窗口已用 10 (<45) → 兜底探查 P1/P2 各前 3 场，命中同对位并回写小索引，绝不探查第 4 场。
		p1Probed, p2Probed, p1Fourth, p1Same, p2Same, p1Idx := runFallbackCase(t, 10)
		if p1Probed != 3 || p2Probed != 3 || p1Fourth != 0 {
			t.Fatalf("fallback under 45 want p1=3 p2=3 p1Fourth=0, got p1=%d p2=%d p1Fourth=%d", p1Probed, p2Probed, p1Fourth)
		}
		if !p1Same || !p2Same || !p1Idx {
			t.Fatalf("fallback under 45 should find same-matchup and backfill index: p1Same=%v p2Same=%v p1Idx=%v", p1Same, p2Same, p1Idx)
		}

		// 场景 B：120s 窗口已用 45 (不满足 <45) → 绝不触发兜底探查。
		p1Probed45, p2Probed45, _, p1Same45, p2Same45, _ := runFallbackCase(t, 45)
		if p1Probed45 != 0 || p2Probed45 != 0 || p1Same45 || p2Same45 {
			t.Fatalf("fallback must be blocked at used=45: p1=%d p2=%d p1Same=%v p2Same=%v", p1Probed45, p2Probed45, p1Same45, p2Same45)
		}
	})
}
