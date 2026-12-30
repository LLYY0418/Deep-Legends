package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r351_p3_seed_host_window 为指定 provider（及其同源共享主机账本）精确重置指定 host 的 120s 应用窗口状态。
func r351_p3_seed_host_window(p *riotProvider, host string, limit, used int, reset time.Time) {
	now := p.riotRateNow()
	source_key := p.quota_source_key()
	gate := p.host_admission_gate_by_source(source_key, host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
	}
	root := p.root_riot_provider()
	if root != nil {
		root.shared_quota_mu.Lock()
		if root.shared_host_rates != nil {
			delete(root.shared_host_rates, source_key+"|"+host)
			if source_key == "shared" {
				delete(root.shared_host_rates, "direct|"+host)
				delete(root.shared_host_rates, "relay|"+host)
			}
		}
		root.shared_quota_mu.Unlock()
	}
	gen := next_riot_rate_window_gen()
	for _, member := range p.quota_source_members_by_key(source_key) {
		if member == nil {
			continue
		}
		member.limitMu.Lock()
		if member.rateHosts == nil {
			member.rateHosts = make(map[string]*riotHostRate)
		}
		member.rateHosts[host] = &riotHostRate{
			appFromHeaders: true,
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {
						limit:            limit,
						used:             used,
						server_confirmed: used,
						generation:       gen,
						reset:            reset,
					},
				},
			},
			methods: make(map[string]*riotRateBucket),
		}
		member.limitMu.Unlock()
	}
	p.sync_source_host_quota_under_gate(source_key, host, now)
}

// Test_r351_p3_host_isolated_specialist_reservation_69_70_71 验证 P3.1：
// 1. asia 剩 70 时，americas 预占绝不阻止 asia 的停留补齐；
// 2. 同主机另一大区（jp1）在 asia 预占 1 次后，asia 仅剩 69（阻止停留补齐），释放后回 70（放行）；
// 3. asia 剩 71 时同主机预占 1 次仍剩 70，停留补齐放行；
// 4. 独立额度下另一线路预占、同实例不同主机预占均不互阻。
func Test_r351_p3_host_isolated_specialist_reservation_69_70_71(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)

	t.Run("cross_host_americas_does_not_block_asia_70_and_same_host_jp1_drops_to_69", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		na1 := root_kr.forPlatform("na1")
		jp1 := root_kr.forPlatform("jp1")

		const (
			asia_host     = "asia.api.riotgames.com"
			americas_host = "americas.api.riotgames.com"
			kr_host       = "kr.api.riotgames.com"
		)
		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 30, reset_at)
		r351_p3_seed_host_window(na1, americas_host, 100, 10, reset_at)
		r351_p3_seed_host_window(root_kr, kr_host, 100, 5, reset_at)

		// 1. na1 在 americas 预占 5 次，不应影响 asia 的 70 剩余额度。
		granted_na, _, na_owner := na1.reserve_specialist_scan_quota_with_owner(americas_host, now_fn(), 5, false)
		if granted_na != 5 || na_owner == nil {
			t.Fatalf("expected na1 americas grant=5, got=%d", granted_na)
		}
		asia_rem_after_na, _ := root_kr.max_available_specialist_quota(asia_host, now_fn())
		t.Logf("METRICS p3_host_isolation na1_americas_reserved=%d kr_asia_rem=%d", granted_na, asia_rem_after_na)
		if asia_rem_after_na != 70 {
			t.Fatalf("americas reservation leaked into asia: got asia_rem=%d want=70", asia_rem_after_na)
		}

		// 2. 同实例（root_kr）在 kr 平台主机预占 3 次，也不应影响 asia 主机剩余 70。
		granted_kr_plat, _, kr_plat_owner := root_kr.reserve_specialist_scan_quota_with_owner(kr_host, now_fn(), 3, false)
		if granted_kr_plat != 3 || kr_plat_owner == nil {
			t.Fatalf("expected kr platform grant=3, got=%d", granted_kr_plat)
		}
		asia_rem_after_kr_plat, _ := root_kr.max_available_specialist_quota(asia_host, now_fn())
		t.Logf("METRICS p3_same_instance_diff_host kr_plat_reserved=%d kr_asia_rem=%d", granted_kr_plat, asia_rem_after_kr_plat)
		if asia_rem_after_kr_plat != 70 {
			t.Fatalf("kr platform host reservation leaked into asia host: got asia_rem=%d want=70", asia_rem_after_kr_plat)
		}

		// 3. 同主机另一大区 jp1 在 asia 预占 1 次 -> asia 必须精准降为 69！
		granted_jp, _, jp_owner := jp1.reserve_specialist_scan_quota_with_owner(asia_host, now_fn(), 1, false)
		if granted_jp != 1 || jp_owner == nil {
			t.Fatalf("expected jp1 asia grant=1, got=%d", granted_jp)
		}
		asia_rem_after_jp, _ := root_kr.max_available_specialist_quota(asia_host, now_fn())
		t.Logf("METRICS p3_same_host_other_region jp1_asia_reserved=%d kr_asia_rem=%d", granted_jp, asia_rem_after_jp)
		if asia_rem_after_jp != 69 {
			t.Fatalf("same-host jp1 reservation must drop asia_rem to 69: got=%d", asia_rem_after_jp)
		}

		// 4. jp1 释放后 asia 恢复 70；全部释放后各实例归零。
		jp_owner.releaseSpecialistQuota(1)
		asia_rem_after_jp_rel, _ := root_kr.max_available_specialist_quota(asia_host, now_fn())
		if asia_rem_after_jp_rel != 70 {
			t.Fatalf("after jp1 release asia_rem must recover to 70: got=%d", asia_rem_after_jp_rel)
		}
		na_owner.releaseSpecialistQuota(granted_na)
		kr_plat_owner.releaseSpecialistQuota(granted_kr_plat)
	})

	t.Run("dwell_refill_69_70_71_with_real_specialist_handler", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			asia_used       int
			americas_res    int
			jp1_asia_res    int
			want_refill_row int
		}{
			{name: "asia_70_with_americas_reserved_allows_refill", asia_used: 30, americas_res: 4, jp1_asia_res: 0, want_refill_row: 3},
			{name: "asia_70_minus_jp1_1_is_69_blocks_refill", asia_used: 30, americas_res: 0, jp1_asia_res: 1, want_refill_row: 1},
			{name: "asia_71_minus_jp1_1_is_70_allows_refill", asia_used: 29, americas_res: 0, jp1_asia_res: 1, want_refill_row: 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				now_fn, _ := r351_new_clock(base_time)
				_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
				na1 := root_kr.forPlatform("na1")
				jp1 := root_kr.forPlatform("jp1")

				const (
					champ_id      = 238
					asia_host     = "asia.api.riotgames.com"
					americas_host = "americas.api.riotgames.com"
				)
				root_kr.champions.mu.Lock()
				root_kr.champions.championMeta[int(champ_id)] = championMetadata{ID: int(champ_id), Slug: "zed", NameZH: "劫"}
				root_kr.champions.mu.Unlock()
				match_time := base_time.Add(-1 * time.Hour).UnixMilli()
				root_kr.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == opggMCPHost {
						return specialistTestResponse(req, http.StatusNotFound, `{}`)
					}
					if req.URL.Host == opggPageHost {
						return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(championTopPlayer{Name: "ZedOne", Tagline: "KR1", Tier: "MASTER", Games: "120"}))
					}
					resp_ok := func(body string) (*http.Response, error) {
						r := r206RelayResponse(http.StatusOK, []byte(body))
						r.Header.Set("X-App-Rate-Limit", "100:120,20:1")
						r.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", tc.asia_used))
						return r, nil
					}
					switch {
					case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
						return resp_ok(`{"puuid":"puuid-zed-351","gameName":"ZedOne","tagLine":"KR1"}`)
					case strings.HasSuffix(req.URL.Path, "/ids"):
						return resp_ok(`["KR_3511","KR_3512","KR_3513","KR_3514"]`)
					case strings.HasSuffix(req.URL.Path, "/timeline"):
						return resp_ok(r334TestTimeline)
					case strings.Contains(req.URL.Path, "/matches/KR_351"):
						mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
						return resp_ok(r337MatchBody(mid, "puuid-zed-351", champ_id, 145, "mid", match_time, 1800))
					default:
						return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
					}
				})}

				test_app := r175App(t)
				test_app.riot = root_kr
				test_app.champions = root_kr.champions
				root_kr.champions.diag = test_app.recordDiagnostic

				// 1. 未锁定首显 1 条（unlockedSinglePaused=true）。
				rec1 := httptest.NewRecorder()
				test_app.handleGameplaySpecialistRunes(rec1, httptest.NewRequest(http.MethodGet,
					fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=0&locked=0", champ_id), nil))
				if rec1.Code != http.StatusOK {
					t.Fatalf("first fetch status=%d body=%s", rec1.Code, rec1.Body.String())
				}
				var first_resp struct {
					Runes                []gameplayRecommendationRune `json:"runes"`
					UnlockedSinglePaused bool                         `json:"unlockedSinglePaused"`
				}
				if err := json.Unmarshal(rec1.Body.Bytes(), &first_resp); err != nil {
					t.Fatal(err)
				}
				if len(first_resp.Runes) != 1 || !first_resp.UnlockedSinglePaused {
					t.Fatalf("expected 1 row unlockedSinglePaused=true, got rows=%d paused=%v", len(first_resp.Runes), first_resp.UnlockedSinglePaused)
				}

				// 2. 精确设置 asia 已用量与跨主机/同主机预占，验证停留补齐 refill=1 决策。
				reset_at := base_time.Add(90 * time.Second)
				r351_p3_seed_host_window(root_kr, asia_host, 100, tc.asia_used, reset_at)
				r351_p3_seed_host_window(na1, americas_host, 100, 10, reset_at)

				var na_owner, jp_owner *riotProvider
				if tc.americas_res > 0 {
					_, _, na_owner = na1.reserve_specialist_scan_quota_with_owner(americas_host, now_fn(), tc.americas_res, false)
					defer na_owner.releaseSpecialistQuota(tc.americas_res)
				}
				if tc.jp1_asia_res > 0 {
					_, _, jp_owner = jp1.reserve_specialist_scan_quota_with_owner(asia_host, now_fn(), tc.jp1_asia_res, false)
					defer jp_owner.releaseSpecialistQuota(tc.jp1_asia_res)
				}

				eff_rem, _ := root_kr.max_available_specialist_quota(asia_host, now_fn())
				rec2 := httptest.NewRecorder()
				test_app.handleGameplaySpecialistRunes(rec2, httptest.NewRequest(http.MethodGet,
					fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=0&locked=0&refill=1", champ_id), nil))
				if rec2.Code != http.StatusOK {
					t.Fatalf("refill fetch status=%d body=%s", rec2.Code, rec2.Body.String())
				}
				var refill_resp struct {
					Runes []gameplayRecommendationRune `json:"runes"`
				}
				if err := json.Unmarshal(rec2.Body.Bytes(), &refill_resp); err != nil {
					t.Fatal(err)
				}
				t.Logf("METRICS p3_dwell case=%s eff_rem=%d rows_after_refill=%d want=%d", tc.name, eff_rem, len(refill_resp.Runes), tc.want_refill_row)
				if len(refill_resp.Runes) != tc.want_refill_row {
					t.Fatalf("case=%s eff_rem=%d got rows=%d want=%d", tc.name, eff_rem, len(refill_resp.Runes), tc.want_refill_row)
				}
			})
		}
	})

	t.Run("independent_source_isolation_direct_vs_relay", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_different, now_fn)
		relay_kr := root_kr.ensure_relay_provider()

		const asia_host = "asia.api.riotgames.com"
		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 30, reset_at)
		r351_p3_seed_host_window(relay_kr, asia_host, 100, 30, reset_at)

		// 独立模式下，中转预占 5 次绝不扣减直连的 70 剩余额度。
		granted_relay, _, relay_owner := relay_kr.reserve_specialist_scan_quota_with_owner(asia_host, now_fn(), 5, false)
		if granted_relay != 5 || relay_owner == nil {
			t.Fatalf("expected relay grant=5, got=%d", granted_relay)
		}
		defer relay_owner.releaseSpecialistQuota(granted_relay)

		view := root_kr.specialist_route_quota(asia_host, now_fn(), false)
		t.Logf("METRICS p3_independent_sources direct_rem=%d relay_rem=%d", view.direct_remaining, view.relay_remaining)
		if view.direct_remaining != 70 || view.relay_remaining != 65 {
			t.Fatalf("independent sources mixed: direct_rem=%d(want 70) relay_rem=%d(want 65)", view.direct_remaining, view.relay_remaining)
		}
	})

	t.Run("release_returns_to_origin_and_never_double_releases_across_routes_and_hosts", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_different, now_fn)
		jp1 := root_kr.forPlatform("jp1")
		relay_kr := root_kr.ensure_relay_provider()

		const (
			asia_host = "asia.api.riotgames.com"
			kr_host   = "kr.api.riotgames.com"
		)
		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 30, reset_at)
		r351_p3_seed_host_window(root_kr, kr_host, 100, 20, reset_at)
		r351_p3_seed_host_window(relay_kr, asia_host, 100, 30, reset_at)

		// 1. 同主机跨区（kr + jp1 直连）分别预占 asia 2 次；对 kr 票据并发/重复释放多次，绝不误扣 jp1。
		g_kr, _, kr_ticket := root_kr.reserve_specialist_scan_quota_ticket(asia_host, now_fn(), 2, false)
		g_jp, _, jp_ticket := jp1.reserve_specialist_scan_quota_ticket(asia_host, now_fn(), 2, false)
		g_kr_plat, _, kr_plat_ticket := root_kr.reserve_specialist_scan_quota_ticket(kr_host, now_fn(), 3, false)
		g_relay, _, relay_ticket := relay_kr.reserve_specialist_scan_quota_ticket(asia_host, now_fn(), 2, false)
		if g_kr != 2 || g_jp != 2 || g_kr_plat != 3 || g_relay != 2 {
			t.Fatalf("unexpected grants: kr=%d jp=%d kr_plat=%d relay=%d", g_kr, g_jp, g_kr_plat, g_relay)
		}

		// 并发与重复调用 kr_ticket 释放（模拟取消 + defer + 异常重入）：总实际释放量必须严格等于 2。
		var total_released atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if idx%2 == 0 {
					total_released.Add(int32(kr_ticket.release(1)))
				} else {
					total_released.Add(int32(kr_ticket.release_all()))
				}
			}(i)
		}
		wg.Wait()
		if total_released.Load() != 2 {
			t.Fatalf("kr_ticket double released: total_released=%d want=2", total_released.Load())
		}
		// 此时 jp1 的 asia 预占仍为 2（asia 直连剩 68），root_kr 的 kr 主机预占仍为 3，relay 的 asia 预占仍为 2（relay 剩 68）。
		direct_view := root_kr.specialist_route_quota(asia_host, now_fn(), false)
		kr_plat_view := root_kr.specialist_route_quota(kr_host, now_fn(), false)
		if direct_view.direct_remaining != 68 || direct_view.relay_remaining != 68 || kr_plat_view.direct_remaining != 77 {
			t.Fatalf("origin isolation broken after kr asia release: asia_direct=%d asia_relay=%d kr_plat=%d",
				direct_view.direct_remaining, direct_view.relay_remaining, kr_plat_view.direct_remaining)
		}

		// 全部票据归还后，再次重复释放均返回 0，且双端 specialistReserved 精确归零。
		jp_ticket.release_all()
		kr_plat_ticket.release_all()
		relay_ticket.release_all()
		if jp_ticket.release(1) != 0 || kr_plat_ticket.release(1) != 0 || relay_ticket.release(1) != 0 {
			t.Fatal("subsequent release after release_all must return 0")
		}
		t.Logf("METRICS p3_ticket_idempotency kr_released=%d final_direct_res=%d final_jp_res=%d final_relay_res=%d",
			total_released.Load(), root_kr.specialist_reserved_atomic.Load(), jp1.specialist_reserved_atomic.Load(), relay_kr.specialist_reserved_atomic.Load())
		if root_kr.specialist_reserved_atomic.Load() != 0 || jp1.specialist_reserved_atomic.Load() != 0 || relay_kr.specialist_reserved_atomic.Load() != 0 {
			t.Fatalf("reservation leaked after full release: kr=%d jp=%d relay=%d",
				root_kr.specialist_reserved_atomic.Load(), jp1.specialist_reserved_atomic.Load(), relay_kr.specialist_reserved_atomic.Load())
		}
	})
}

// Test_r351_p3_99_of_100_atomic_admission_barrier 验证 P3.2：
// 在同主机仅剩最后 1 个名额（99/100，及冷启动 89/90）时，用同步屏障让两大区或两线路同时竞争，
// 首次响应返回前严格最多放行 1 次，杜绝双放行。
func Test_r351_p3_99_of_100_atomic_admission_barrier(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 14, 30, 0, 0, time.UTC)
	const (
		asia_host = "asia.api.riotgames.com"
		test_path = "/lol/match/v5/matches/KR_351_LAST_SLOT"
	)

	t.Run("same_host_cross_region_kr_vs_jp1_at_99_of_100", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		jp1 := root_kr.forPlatform("jp1")

		var received_before_release atomic.Int32
		release_server := make(chan struct{})
		first_arrived := make(chan struct{}, 4)

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			received_before_release.Add(1)
			first_arrived <- struct{}{}
			select {
			case <-release_server:
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			r351_write_rate_headers(w, 100, 100)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		root_kr.champions.client = harness.http_client()

		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 99, reset_at)

		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		err_ch := make(chan error, 2)

		run_competitor := func(prov *riotProvider) {
			ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
			ctx = withRiotQueueLimit(ctx, 180*time.Millisecond)
			ready <- struct{}{}
			<-start
			var out map[string]any
			err_ch <- prov.get(ctx, asia_host, test_path, nil, &out)
		}
		go run_competitor(root_kr)
		go run_competitor(jp1)
		<-ready
		<-ready
		close(start)

		// 等待至少 1 个请求到达服务端，并留短窗观测是否出现双放行。
		select {
		case <-first_arrived:
		case <-time.After(3 * time.Second):
			close(release_server)
			t.Fatal("no competitor reached server")
		}
		time.Sleep(240 * time.Millisecond)
		in_flight_before_resp := received_before_release.Load()
		close(release_server)

		err1 := <-err_ch
		err2 := <-err_ch
		ok_count := 0
		throttled_count := 0
		for _, err := range []error{err1, err2} {
			if err == nil {
				ok_count++
			} else if errors.Is(err, errThrottled) {
				throttled_count++
			}
		}
		t.Logf("METRICS p3_99_100_cross_region reached_before_resp=%d ok=%d throttled=%d err1=%v err2=%v",
			in_flight_before_resp, ok_count, throttled_count, err1, err2)
		if in_flight_before_resp != 1 || ok_count != 1 || throttled_count != 1 {
			t.Fatalf("99/100 cross-region barrier must admit exactly 1 before first response: reached=%d ok=%d throttled=%d",
				in_flight_before_resp, ok_count, throttled_count)
		}
	})

	t.Run("shared_key_same_host_direct_vs_relay_at_99_of_100", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		_ = root_kr.ensure_relay_provider()

		var received_before_release atomic.Int32
		release_server := make(chan struct{})
		first_arrived := make(chan struct{}, 4)

		handler := func(w http.ResponseWriter, r *http.Request) {
			received_before_release.Add(1)
			first_arrived <- struct{}{}
			select {
			case <-release_server:
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			r351_write_rate_headers(w, 100, 100)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
		harness := new_r351_local_tls_harness(t, handler, handler)
		root_kr.champions.client = harness.http_client()

		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 99, reset_at)

		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		err_ch := make(chan error, 2)

		run_route := func(route string) {
			ctx := context.WithValue(context.Background(), riotRouteKey{}, route)
			ctx = withRiotQueueLimit(ctx, 180*time.Millisecond)
			ready <- struct{}{}
			<-start
			var out map[string]any
			err_ch <- root_kr.get(ctx, asia_host, test_path, nil, &out)
		}
		go run_route("direct")
		go run_route("relay")
		<-ready
		<-ready
		close(start)

		select {
		case <-first_arrived:
		case <-time.After(3 * time.Second):
			close(release_server)
			t.Fatal("no route reached server")
		}
		time.Sleep(240 * time.Millisecond)
		in_flight_before_resp := received_before_release.Load()
		close(release_server)

		err1 := <-err_ch
		err2 := <-err_ch
		ok_count := 0
		throttled_count := 0
		for _, err := range []error{err1, err2} {
			if err == nil {
				ok_count++
			} else if errors.Is(err, errThrottled) {
				throttled_count++
			}
		}
		t.Logf("METRICS p3_99_100_direct_vs_relay reached_before_resp=%d ok=%d throttled=%d err1=%v err2=%v",
			in_flight_before_resp, ok_count, throttled_count, err1, err2)
		if in_flight_before_resp != 1 || ok_count != 1 || throttled_count != 1 {
			t.Fatalf("99/100 shared direct vs relay must admit exactly 1 before first response: reached=%d ok=%d throttled=%d",
				in_flight_before_resp, ok_count, throttled_count)
		}
	})

	t.Run("headerless_cold_start_same_host_cross_region_at_89_of_90", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		jp1 := root_kr.forPlatform("jp1")

		var received_before_release atomic.Int32
		var hold_phase atomic.Bool
		release_server := make(chan struct{})
		first_arrived := make(chan struct{}, 4)

		// 无任何 X-App-Rate-Limit 响应头，始终保持冷启动滑动窗口模式。
		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			if hold_phase.Load() {
				received_before_release.Add(1)
				first_arrived <- struct{}{}
				select {
				case <-release_server:
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		root_kr.champions.client = harness.http_client()

		// 通过生产准入路径消耗 89 次冷启动额度（每 10 次推进 2 秒避开 15/1s 短窗，停在 89/90）。
		scope := riotRequestRateScope(asia_host, test_path)
		scope_ctx := context.WithValue(context.Background(), riotRateScopeKey{}, scope)
		for i := 0; i < 89; i++ {
			if i > 0 && i%10 == 0 {
				advance_clock(2 * time.Second)
			}
			if _, err := root_kr.wait_with_reservation(scope_ctx); err != nil {
				t.Fatalf("cold start seed %d failed: %v", i, err)
			}
		}
		advance_clock(2 * time.Second)
		hold_phase.Store(true)

		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		err_ch := make(chan error, 2)
		run_competitor := func(prov *riotProvider) {
			ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
			ctx = withRiotQueueLimit(ctx, 180*time.Millisecond)
			ready <- struct{}{}
			<-start
			var out map[string]any
			err_ch <- prov.get(ctx, asia_host, test_path, nil, &out)
		}
		go run_competitor(root_kr)
		go run_competitor(jp1)
		<-ready
		<-ready
		close(start)

		select {
		case <-first_arrived:
		case <-time.After(3 * time.Second):
			close(release_server)
			t.Fatal("no cold-start competitor reached server")
		}
		time.Sleep(240 * time.Millisecond)
		in_flight_before_resp := received_before_release.Load()
		close(release_server)

		err1 := <-err_ch
		err2 := <-err_ch
		ok_count := 0
		throttled_count := 0
		for _, err := range []error{err1, err2} {
			if err == nil {
				ok_count++
			} else if errors.Is(err, errThrottled) {
				throttled_count++
			}
		}
		t.Logf("METRICS p3_cold_start_89_90 reached_before_resp=%d ok=%d throttled=%d err1=%v err2=%v",
			in_flight_before_resp, ok_count, throttled_count, err1, err2)
		if in_flight_before_resp != 1 || ok_count != 1 || throttled_count != 1 {
			t.Fatalf("cold-start 89/90 cross-region must admit exactly 1: reached=%d ok=%d throttled=%d",
				in_flight_before_resp, ok_count, throttled_count)
		}
	})

	t.Run("tight_barrier_99_of_100_cross_region_and_dual_route_no_double_admit", func(t *testing.T) {
		for _, mode := range []string{"cross_region_kr_jp1", "shared_direct_relay"} {
			t.Run(mode, func(t *testing.T) {
				now_fn, _ := r351_new_clock(base_time)
				_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
				var peer *riotProvider
				if mode == "cross_region_kr_jp1" {
					peer = root_kr.forPlatform("jp1")
				} else {
					peer = root_kr.ensure_relay_provider()
				}
				scope := riotRequestRateScope(asia_host, test_path)
				reset_at := base_time.Add(90 * time.Second)
				double_admit_rounds := 0
				const rounds = 40
				for round := 0; round < rounds; round++ {
					r351_p3_seed_host_window(root_kr, asia_host, 100, 99, reset_at)
					// 显式确保 peer 也同步为 99/100，模拟双方均看到 99/100 后同时争抢最后一个名额。
					r351_p3_seed_host_window(peer, asia_host, 100, 99, reset_at)

					ready := make(chan struct{}, 2)
					start := make(chan struct{})
					var admitted atomic.Int32
					var wg sync.WaitGroup
					compete := func(p *riotProvider) {
						defer wg.Done()
						ctx := context.WithValue(context.Background(), riotRateScopeKey{}, scope)
						ctx = withRiotSingleWaitLimit(ctx, time.Millisecond)
						ready <- struct{}{}
						<-start
						if _, err := p.wait_with_reservation(ctx); err == nil {
							admitted.Add(1)
						}
					}
					wg.Add(2)
					go compete(root_kr)
					go compete(peer)
					<-ready
					<-ready
					close(start)
					wg.Wait()

					if got := admitted.Load(); got != 1 {
						double_admit_rounds++
					}
				}
				t.Logf("METRICS p3_tight_barrier mode=%s rounds=%d violation_rounds=%d", mode, rounds, double_admit_rounds)
				if double_admit_rounds > 0 {
					t.Fatalf("mode=%s reproduced double admission in %d/%d rounds at 99/100", mode, double_admit_rounds, rounds)
				}
			})
		}
	})
}

// Test_r351_p3_parallelism_reset_cancel_and_reserves 验证 P3.2 与 P3.3 的并行性、窗口重置、并发取消及前台/技能加点预留。
func Test_r351_p3_parallelism_reset_cancel_and_reserves(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	const (
		asia_host     = "asia.api.riotgames.com"
		americas_host = "americas.api.riotgames.com"
		test_path     = "/lol/match/v5/matches/KR_351_P3"
	)

	t.Run("different_hosts_and_independent_sources_run_in_parallel_without_lock_blocking", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_different, now_fn)
		na1 := root_kr.forPlatform("na1")
		relay_kr := root_kr.ensure_relay_provider()

		asia_sleep_entered := make(chan struct{}, 1)
		release_asia_sleep := make(chan struct{})
		root_kr.limitSleep = func(ctx context.Context, _ time.Duration) error {
			select {
			case asia_sleep_entered <- struct{}{}:
			default:
			}
			select {
			case <-release_asia_sleep:
				return context.Canceled
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
			r351_write_rate_headers(w, 1, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, func(w http.ResponseWriter, _ *http.Request) {
			r351_write_rate_headers(w, 1, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		root_kr.champions.client = harness.http_client()

		reset_at := base_time.Add(90 * time.Second)
		// 让直连 asia 达到 100/100 进入限流等待；americas 与独立中转 asia 保持空闲。
		r351_p3_seed_host_window(root_kr, asia_host, 100, 100, reset_at)
		r351_p3_seed_host_window(na1, americas_host, 100, 5, reset_at)
		r351_p3_seed_host_window(relay_kr, asia_host, 100, 5, reset_at)

		wait_ctx, cancel_wait := context.WithCancel(context.WithValue(context.Background(), riotRouteKey{}, "direct"))
		wait_done := make(chan error, 1)
		go func() {
			var out map[string]any
			wait_done <- root_kr.get(wait_ctx, asia_host, test_path, nil, &out)
		}()
		select {
		case <-asia_sleep_entered:
		case <-time.After(2 * time.Second):
			cancel_wait()
			t.Fatal("asia request did not enter limiter sleep")
		}

		// 1. 不同主机（na1 -> americas）必须立即并行成功，不受 asia 阻塞。
		na_start := time.Now()
		var na_out map[string]any
		na_ctx, na_cancel := context.WithTimeout(context.WithValue(context.Background(), riotRouteKey{}, "direct"), 2*time.Second)
		na_err := na1.get(na_ctx, americas_host, "/lol/match/v5/matches/NA1_351_PAR", nil, &na_out)
		na_cancel()
		if na_err != nil {
			cancel_wait()
			close(release_asia_sleep)
			t.Fatalf("different host americas blocked by asia: %v", na_err)
		}

		// 2. 独立额度来源（relay -> asia）必须立即并行成功，不受直连 asia 阻塞。
		relay_start := time.Now()
		var relay_out map[string]any
		relay_ctx, relay_cancel := context.WithTimeout(context.WithValue(context.Background(), riotRouteKey{}, "relay"), 2*time.Second)
		relay_err := root_kr.get(relay_ctx, asia_host, test_path, nil, &relay_out)
		relay_cancel()
		if relay_err != nil {
			cancel_wait()
			close(release_asia_sleep)
			t.Fatalf("independent relay source blocked by direct asia: %v", relay_err)
		}

		t.Logf("METRICS p3_parallelism na_americas_ms=%d relay_asia_ms=%d", time.Since(na_start).Milliseconds(), time.Since(relay_start).Milliseconds())
		cancel_wait()
		close(release_asia_sleep)
		<-wait_done
	})

	t.Run("window_reset_concurrent_cancel_and_foreground_skill_reserve", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		jp1 := root_kr.forPlatform("jp1")

		reset_at := base_time.Add(90 * time.Second)
		// 1. 保留技能加点预留（最后 10 次）：已用 90/100（剩 10）时，扫描预占返回 0，时间线预占允许放行。
		r351_p3_seed_host_window(root_kr, asia_host, 100, 90, reset_at)
		scan_granted, _, scan_owner := root_kr.reserve_specialist_scan_quota_with_owner(asia_host, now_fn(), 3, false)
		if scan_granted != 0 {
			if scan_owner != nil {
				scan_owner.releaseSpecialistQuota(scan_granted)
			}
			t.Fatalf("foreground scan must preserve last 10 skill reserve: got granted=%d want=0", scan_granted)
		}
		tl_ok, _, tl_owner := root_kr.reserve_specialist_timeline_quota_with_owner(asia_host, now_fn(), false)
		if !tl_ok || tl_owner == nil {
			t.Fatal("foreground timeline must be allowed to use last 10 skill reserve")
		}
		tl_owner.releaseSpecialistQuota(1)

		// 2. 保留前台优先：后台在 >=70% 时让路前台。
		bg_scope_ctx := context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, riotRequestRateScope(asia_host, test_path))
		if err := root_kr.wait(bg_scope_ctx); !errors.Is(err, errThrottled) {
			t.Fatalf("background must yield to foreground at 90/100: got=%v", err)
		}

		// 3. 100/100 下多协程并发取消无死锁、不泄露。
		r351_p3_seed_host_window(root_kr, asia_host, 100, 100, reset_at)
		cancel_ctx, cancel_all := context.WithCancel(context.WithValue(context.Background(), riotRateScopeKey{}, riotRequestRateScope(asia_host, test_path)))
		var cancel_wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			cancel_wg.Add(1)
			prov := root_kr
			if i%2 == 1 {
				prov = jp1
			}
			go func(p *riotProvider) {
				defer cancel_wg.Done()
				_ = p.wait(cancel_ctx)
			}(prov)
		}
		time.Sleep(40 * time.Millisecond)
		cancel_all()
		cancel_wg.Wait()

		// 4. 额度重置：推进时钟超过 90s 窗口后，跨区立刻恢复放行。
		advance_clock(95 * time.Second)
		scope_ctx := context.WithValue(context.Background(), riotRateScopeKey{}, riotRequestRateScope(asia_host, test_path))
		res, err := jp1.wait_with_reservation(scope_ctx)
		if err != nil || res == nil {
			t.Fatalf("after window reset jp1 must be admitted: err=%v", err)
		}
		t.Logf("METRICS p3_reset_cancel_reserves scan_at_90=%d tl_at_90=%v post_reset_admitted=true", scan_granted, tl_ok)
	})
}

// Test_r351_p3_background_gate_cold_start_and_host_release_guard 验证两项审查缺陷回归：
// 1. 前后台及多区共享额度在门锁下竞争最后一个允许名额，绝不重复放行或丢同步；
// 2. 冷启动无响应头时后台共用 cold_host_windows，跨区共享 30% 预留且发送前失败精准回退；
// 3. 队列非空时后台拒绝且绝不扣减任何窗口；
// 4. 重复释放无余额的 host A 绝不穿透扣减 host B 及原子汇总 specialist_reserved_atomic。
func Test_r351_p3_background_gate_cold_start_and_host_release_guard(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	const (
		asia_host     = "asia.api.riotgames.com"
		americas_host = "americas.api.riotgames.com"
		test_path     = "/lol/match/v5/matches/KR_351_BG_P3"
	)

	t.Run("multi_region_background_race_for_last_allowed_slot", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		jp1 := root_kr.forPlatform("jp1")
		tw2 := root_kr.forPlatform("tw2")
		reset_at := base_time.Add(90 * time.Second)

		// 100/120 窗口下后台上限为 max(1, 100*7/10+1) = 71，已用 70 时仅剩最后一个后台允许名额。
		r351_p3_seed_host_window(root_kr, asia_host, 100, 70, reset_at)

		scope := riotRequestRateScope(asia_host, test_path)
		start_barrier := make(chan struct{})
		providers := []*riotProvider{root_kr, jp1, tw2}
		var admitted atomic.Int32
		var throttled atomic.Int32
		var nil_res atomic.Int32
		var cost_skipped atomic.Int64
		var wg sync.WaitGroup
		for _, prov := range providers {
			wg.Add(1)
			go func(p *riotProvider) {
				defer wg.Done()
				ctx, cost := newProRefreshCost(context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope))
				<-start_barrier
				res, err := p.wait_with_reservation(ctx)
				if err == nil {
					admitted.Add(1)
					if res == nil {
						nil_res.Add(1)
					}
				} else if errors.Is(err, errThrottled) {
					throttled.Add(1)
					cost_skipped.Add(cost.skipped.Load())
				} else {
					t.Errorf("unexpected background wait error: %v", err)
				}
			}(prov)
		}
		close(start_barrier)
		wg.Wait()

		kr_used, _ := r351_app_and_method_used(root_kr, asia_host, scope.method, now_fn())
		jp_used, _ := r351_app_and_method_used(jp1, asia_host, scope.method, now_fn())
		t.Logf("METRICS p3_bg_multi_region_last_slot admitted=%d throttled=%d nil_res=%d skipped=%d kr_used=%d jp_used=%d",
			admitted.Load(), throttled.Load(), nil_res.Load(), cost_skipped.Load(), kr_used, jp_used)
		if admitted.Load() != 1 || throttled.Load() != 2 || nil_res.Load() != 0 || cost_skipped.Load() != 2 || kr_used != 71 || jp_used != 71 {
			t.Fatalf("multi-region background race failed: admitted=%d throttled=%d nil_res=%d skipped=%d kr=%d jp=%d",
				admitted.Load(), throttled.Load(), nil_res.Load(), cost_skipped.Load(), kr_used, jp_used)
		}
	})

	t.Run("foreground_and_background_race_at_last_bg_slot_stays_atomic", func(t *testing.T) {
		for round := 0; round < 10; round++ {
			now_fn, _ := r351_new_clock(base_time)
			_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
			jp1 := root_kr.forPlatform("jp1")
			reset_at := base_time.Add(90 * time.Second)
			r351_p3_seed_host_window(root_kr, asia_host, 100, 70, reset_at)

			scope := riotRequestRateScope(asia_host, test_path)
			start_barrier := make(chan struct{})
			var fg_admitted, bg_admitted atomic.Int32
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				ctx := context.WithValue(context.Background(), riotRateScopeKey{}, scope)
				<-start_barrier
				res, err := root_kr.wait_with_reservation(ctx)
				if err != nil || res == nil {
					t.Errorf("round %d foreground wait failed: res=%v err=%v", round, res, err)
					return
				}
				fg_admitted.Add(1)
			}()
			go func() {
				defer wg.Done()
				ctx := context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope)
				<-start_barrier
				res, err := jp1.wait_with_reservation(ctx)
				if err == nil {
					if res == nil {
						t.Errorf("round %d background returned nil reservation", round)
					}
					bg_admitted.Add(1)
				} else if !errors.Is(err, errThrottled) {
					t.Errorf("round %d unexpected background error: %v", round, err)
				}
			}()
			close(start_barrier)
			wg.Wait()

			total_admitted := int(fg_admitted.Load() + bg_admitted.Load())
			kr_used, _ := r351_app_and_method_used(root_kr, asia_host, scope.method, now_fn())
			jp_used, _ := r351_app_and_method_used(jp1, asia_host, scope.method, now_fn())
			if kr_used != 70+total_admitted || jp_used != 70+total_admitted {
				t.Fatalf("round %d fg/bg race lost atomic accounting: fg=%d bg=%d kr_used=%d jp_used=%d want=%d",
					round, fg_admitted.Load(), bg_admitted.Load(), kr_used, jp_used, 70+total_admitted)
			}
		}
	})

	t.Run("background_cold_start_shares_cold_host_window_and_rolls_back", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		jp1 := root_kr.forPlatform("jp1")
		scope := riotRequestRateScope(asia_host, test_path)

		// 无响应头冷启动：通过前台分批写入 64 次到共享冷启动窗口（90*7/10=63，64 次后后台必须让出 30% 预留）。
		for i := 0; i < 64; i++ {
			if i > 0 && i%10 == 0 {
				advance_clock(2 * time.Second)
			}
			fg_ctx := context.WithValue(context.Background(), riotRateScopeKey{}, scope)
			res, err := root_kr.wait_with_reservation(fg_ctx)
			if err != nil || res == nil {
				t.Fatalf("cold start fg #%d failed: %v", i, err)
			}
		}

		// 另一大区 jp1 本身 longWindow 为空，但共享同 host 冷启动窗口已达 64，后台必须被拒绝且跳过计数 +1。
		bg_ctx, bg_cost := newProRefreshCost(context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope))
		if res, err := jp1.wait_with_reservation(bg_ctx); !errors.Is(err, errThrottled) || res != nil {
			t.Fatalf("jp1 background must observe shared cold_host_window 30%% reserve: res=%v err=%v", res, err)
		}
		if bg_cost.skipped.Load() != 1 {
			t.Fatalf("expected skipped=1 on cold start yield, got=%d", bg_cost.skipped.Load())
		}

		// 另测冷启动正常后台预扣返回完整 legacy 票据，且 rollback 精确退回 cold_host_windows。
		now_fn2, _ := r351_new_clock(base_time)
		_, root2 := r351_new_embedded_provider(t, riot_shared_key_same, now_fn2)
		jp2 := root2.forPlatform("jp1")
		bg_ctx2 := context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope)
		res, err := jp2.wait_with_reservation(bg_ctx2)
		if err != nil || res == nil || !res.legacy || res.legacy_slot_id == 0 {
			t.Fatalf("cold start background must return legacy reservation: res=%+v err=%v", res, err)
		}
		cold_win := root2.cold_host_window_existing(jp2.quota_source_key(), asia_host)
		if cold_win == nil {
			t.Fatal("expected cold_host_window to be populated by background admission")
		}
		used_before, _ := cold_win.long_snapshot(now_fn2(), 2*time.Minute)
		if used_before != 1 {
			t.Fatalf("expected cold_host_window used=1 before rollback, got=%d", used_before)
		}
		if !res.rollback() {
			t.Fatal("cold start background rollback must return true")
		}
		used_after, _ := cold_win.long_snapshot(now_fn2(), 2*time.Minute)
		if used_after != 0 {
			t.Fatalf("expected cold_host_window used=0 after rollback, got=%d", used_after)
		}
	})

	t.Run("background_yields_without_consuming_when_queue_non_empty", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		scope := riotRequestRateScope(asia_host, test_path)

		// 1. 有响应头窗口场景：limitQueue 非空时后台直接拒绝，绝不扣减 app/method 窗口。
		r351_p3_seed_host_window(root_kr, asia_host, 100, 10, base_time.Add(90*time.Second))
		root_kr.limitMu.Lock()
		root_kr.limitQueue = []*riotLimitWaiter{{}}
		root_kr.limitMu.Unlock()
		bg_ctx, cost := newProRefreshCost(context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope))
		if res, err := root_kr.wait_with_reservation(bg_ctx); !errors.Is(err, errThrottled) || res != nil {
			t.Fatalf("background must yield when limitQueue is non-empty: res=%v err=%v", res, err)
		}
		used_after, _ := r351_app_and_method_used(root_kr, asia_host, scope.method, now_fn())
		if used_after != 10 || cost.skipped.Load() != 1 {
			t.Fatalf("non-empty queue must not consume scoped quota: used=%d skipped=%d", used_after, cost.skipped.Load())
		}

		// 2. 冷启动无响应头场景：limitQueue 非空时后台拒绝，绝不写入 shortWindow/longWindow/cold_host_windows。
		now_fn2, _ := r351_new_clock(base_time)
		_, root_cold := r351_new_embedded_provider(t, riot_shared_key_same, now_fn2)
		root_cold.limitMu.Lock()
		root_cold.limitQueue = []*riotLimitWaiter{{}}
		root_cold.limitMu.Unlock()
		bg_ctx2, cost2 := newProRefreshCost(context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope))
		if res, err := root_cold.wait_with_reservation(bg_ctx2); !errors.Is(err, errThrottled) || res != nil {
			t.Fatalf("cold start background must yield when limitQueue is non-empty: res=%v err=%v", res, err)
		}
		root_cold.limitMu.Lock()
		short_len, long_len := len(root_cold.shortWindow), len(root_cold.longWindow)
		root_cold.limitMu.Unlock()
		cold_win := root_cold.cold_host_window_existing(root_cold.quota_source_key(), asia_host)
		cold_used := 0
		if cold_win != nil {
			cold_used, _ = cold_win.long_snapshot(now_fn2(), 2*time.Minute)
		}
		if short_len != 0 || long_len != 0 || cold_used != 0 || cost2.skipped.Load() != 1 {
			t.Fatalf("non-empty queue must not consume cold start quota: short=%d long=%d cold=%d skipped=%d",
				short_len, long_len, cold_used, cost2.skipped.Load())
		}
	})

	t.Run("duplicate_release_host_a_does_not_decrement_host_b_or_atomic_total", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		reset_at := base_time.Add(90 * time.Second)
		r351_p3_seed_host_window(root_kr, asia_host, 100, 10, reset_at)
		r351_p3_seed_host_window(root_kr, americas_host, 100, 10, reset_at)

		// 在同实例上分别预占 host A (1) 与 host B (2)，汇总应为 3。
		ga, _, ta := root_kr.reserve_specialist_scan_quota_ticket(asia_host, now_fn(), 1, false)
		gb, _, tb := root_kr.reserve_specialist_scan_quota_ticket(americas_host, now_fn(), 2, false)
		if ga != 1 || gb != 2 || ta == nil || tb == nil {
			t.Fatalf("unexpected grants: ga=%d gb=%d", ga, gb)
		}
		defer tb.release_all()

		// 正常释放 host A 后，host A=0, host B=2, atomic=2。
		if released := ta.release_all(); released != 1 {
			t.Fatalf("expected ta release=1, got=%d", released)
		}
		// 再次直接对已无余额的 host A 与无关 host C 调用 release_specialist_quota_for_host，绝不能穿透扣减 host B 或汇总！
		root_kr.release_specialist_quota_for_host(asia_host, 1)
		root_kr.release_specialist_quota_for_host(asia_host, 5)
		root_kr.release_specialist_quota_for_host("europe.api.riotgames.com", 2)

		root_kr.limitMu.Lock()
		host_a_rem := root_kr.specialist_reserved_by_host[asia_host]
		host_b_rem := root_kr.specialist_reserved_by_host[americas_host]
		total_field := root_kr.specialistReserved
		root_kr.limitMu.Unlock()
		total_atomic := root_kr.specialist_reserved_atomic.Load()
		t.Logf("METRICS p3_duplicate_release_guard host_a=%d host_b=%d total_field=%d total_atomic=%d",
			host_a_rem, host_b_rem, total_field, total_atomic)
		if host_a_rem != 0 || host_b_rem != 2 || total_field != 2 || total_atomic != 2 {
			t.Fatalf("duplicate release of host A corrupted host B or atomic summary: a=%d b=%d field=%d atomic=%d",
				host_a_rem, host_b_rem, total_field, total_atomic)
		}
	})
}
