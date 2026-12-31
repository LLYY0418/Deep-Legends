package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Test_r349_p1_concurrent_failures_and_progressive_backoff 验证：
// 1. 12ms 内 3 个并发请求同时网络失败只计 1 次，直连不能被停用 5 分钟；
// 2. 连续 3 次独立失败才停用直连，且停用时长按 30s -> 60s -> 5min 递增，成功一次即清零。
func Test_r349_p1_concurrent_failures_and_progressive_backoff(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	var diag_mu sync.Mutex
	provider.champions.diag = func(_ map[string]any) {
		diag_mu.Lock()
		diag_mu.Unlock()
	}
	var clock_mu sync.Mutex
	cur_now := time.Date(2026, 12, 29, 14, 15, 37, 496_000_000, time.UTC)
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_now
	}
	advance_clock := func(delta time.Duration) time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		cur_now = cur_now.Add(delta)
		return cur_now
	}
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn

	var direct_ok atomic.Bool
	var direct_hits atomic.Int32
	var relay_hits atomic.Int32
	gate_entered := make(chan struct{}, 3)
	gate_release := make(chan struct{})
	var use_gate atomic.Bool
	use_gate.Store(true)

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "relay.example" {
			relay_hits.Add(1)
			return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
		}
		direct_hits.Add(1)
		if use_gate.Load() {
			gate_entered <- struct{}{}
			<-gate_release
		}
		if !direct_ok.Load() {
			return nil, errors.New("dns lookup failed")
		}
		return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
	})}

	// 阶段 1：12ms 内 3 个并发 league 请求同时 DNS 失败，只应算 1 次失败，不能停用直连。
	var wg sync.WaitGroup
	for idx := 0; idx < 3; idx++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			var entries []riotLeagueEntry
			_ = provider.get(context.Background(), provider.platformHost(), fmt.Sprintf("/lol/league/v4/entries/by-puuid/p-%d", seq), nil, &entries)
		}(idx)
	}
	for idx := 0; idx < 3; idx++ {
		select {
		case <-gate_entered:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent direct requests did not enter transport")
		}
	}
	advance_clock(12 * time.Millisecond)
	close(gate_release)
	wg.Wait()
	use_gate.Store(false)

	key_store.mu.Lock()
	failures_after_burst := key_store.networkFailures
	cooling_after_burst, _, rem_after_burst := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if cooling_after_burst || failures_after_burst != 1 {
		t.Fatalf("12ms concurrent 3 failures must count as 1 without disabling direct: failures=%d cooling=%v remaining=%v",
			failures_after_burst, cooling_after_burst, rem_after_burst)
	}

	// 阶段 2：再发生第 2 次、第 3 次独立失败，才触发首次 30 秒停用（而非 5 分钟）。
	var dummy []riotLeagueEntry
	advance_clock(200 * time.Millisecond)
	_ = provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/ind-2", nil, &dummy)
	key_store.mu.Lock()
	cooling_after_two, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if cooling_after_two {
		t.Fatal("2 independent failures must not disable direct yet")
	}

	advance_clock(200 * time.Millisecond)
	_ = provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/ind-3", nil, &dummy)
	key_store.mu.Lock()
	cooling_first, _, rem_first := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if !cooling_first || rem_first < 25*time.Second || rem_first > 35*time.Second {
		t.Fatalf("first 3 independent failures should disable direct for 30s, got cooling=%v rem=%v", cooling_first, rem_first)
	}

	// 阶段 3：30 秒到期后探测仍失败 -> 递增到 60 秒；60 秒到期后仍失败 -> 递增到 5 分钟。
	advance_clock(31 * time.Second)
	_ = provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/probe-fail-1", nil, &dummy)
	key_store.mu.Lock()
	cooling_second, _, rem_second := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if !cooling_second || rem_second < 55*time.Second || rem_second > 65*time.Second {
		t.Fatalf("second disable should be 60s, got cooling=%v rem=%v", cooling_second, rem_second)
	}

	advance_clock(61 * time.Second)
	_ = provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/probe-fail-2", nil, &dummy)
	key_store.mu.Lock()
	cooling_third, _, rem_third := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if !cooling_third || rem_third < 4*time.Minute+50*time.Second || rem_third > 5*time.Minute+5*time.Second {
		t.Fatalf("third disable should cap at 5m, got cooling=%v rem=%v", cooling_third, rem_third)
	}

	// 阶段 4：恢复成功一次即清零，后续再次连续 3 次独立失败重新从 30 秒开始。
	advance_clock(5*time.Minute + 2*time.Second)
	direct_ok.Store(true)
	if err := provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/recover-ok", nil, &dummy); err != nil {
		t.Fatalf("expected direct recovery to succeed: %v", err)
	}
	direct_ok.Store(false)
	for step := 0; step < 3; step++ {
		advance_clock(200 * time.Millisecond)
		_ = provider.get(context.Background(), provider.platformHost(), fmt.Sprintf("/lol/league/v4/entries/by-puuid/reset-%d", step), nil, &dummy)
	}
	key_store.mu.Lock()
	cooling_reset, _, rem_reset := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if !cooling_reset || rem_reset < 25*time.Second || rem_reset > 35*time.Second {
		t.Fatalf("after one direct success, backoff must reset to 30s, got cooling=%v rem=%v", cooling_reset, rem_reset)
	}
}

// Test_r349_p1_relay_full_direct_idle_recovers_without_long_wait 验证：
// 中转额度用满、直连空闲且网络已恢复时，触发后台直连探测恢复或单次改走直连，下一次请求直接走直连，绝活哥不进入长等待。
func Test_r349_p1_relay_full_direct_idle_recovers_without_long_wait(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	test_app := r175App(t)
	test_app.riot = provider
	test_app.champions = provider.champions
	provider.champions.diag = test_app.recordDiagnostic
	base_now := time.Now()
	for _, sample := range []time.Duration{200 * time.Millisecond, 250 * time.Millisecond, 300 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}

	var direct_network_up atomic.Bool
	var direct_asia_used atomic.Int32
	var relay_asia_used atomic.Int32
	direct_asia_used.Store(14)
	relay_asia_used.Store(99)

	const champ_id int64 = 51
	match_time := base_now.Add(-time.Hour).UnixMilli()
	provider.champions.mu.Lock()
	provider.champions.championMeta[int(champ_id)] = championMetadata{ID: int(champ_id), Slug: "caitlyn", NameZH: "凯特琳"}
	provider.champions.mu.Unlock()
	provider.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "CHALLENGER", division: "I"}
	}

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == opggMCPHost {
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		if req.URL.Host == opggPageHost {
			return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "CaitAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "150", WinRate: 60},
			))
		}
		is_relay := req.URL.Host == "relay.example"
		if !is_relay && !direct_network_up.Load() {
			return nil, errors.New("direct dns failure")
		}
		make_resp := func(body string) *http.Response {
			resp := r206RelayResponse(http.StatusOK, []byte(body))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			if is_relay {
				cnt := relay_asia_used.Add(1)
				resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", cnt))
			} else {
				cnt := direct_asia_used.Add(1)
				resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", cnt))
			}
			return resp
		}
		switch {
		case strings.Contains(req.URL.Path, "/lol/status/v4/platform-data"):
			return r206RelayResponse(http.StatusOK, []byte(`{"id":"KR","maintenances":[],"incidents":[]}`)), nil
		case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
			return make_resp(`{"puuid":"puuid-cait","gameName":"CaitAce","tagLine":"KR1"}`), nil
		case strings.HasSuffix(req.URL.Path, "/ids"):
			return make_resp(`["KR_5101","KR_5102","KR_5103"]`), nil
		case strings.HasSuffix(req.URL.Path, "/timeline"):
			return make_resp(r334TestTimeline), nil
		case strings.Contains(req.URL.Path, "/matches/KR_510"):
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			return make_resp(r337MatchBody(mid, "puuid-cait", champ_id, 222, "adc", match_time, 1800)), nil
		default:
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		}
	})}

	// 先让直连连续 3 次独立失败进入网络停用，并让直连 asia 桶保持 14/100。
	seed_host_window := func(target *riotProvider, host string, used int) {
		target.limitMu.Lock()
		defer target.limitMu.Unlock()
		if target.rateHosts == nil {
			target.rateHosts = make(map[string]*riotHostRate)
		}
		target.rateHosts[host] = &riotHostRate{
			appFromHeaders: true,
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: used, reset: base_now.Add(68 * time.Second)},
				},
			},
		}
	}
	seed_host_window(provider, provider.clusterHost(), 14)

	var dummy_status map[string]any
	for idx := 0; idx < 3; idx++ {
		_ = provider.get(context.Background(), provider.platformHost(), "/lol/status/v4/platform-data", nil, &dummy_status)
		time.Sleep(2 * time.Millisecond)
	}
	key_store.mu.Lock()
	cooling_now, _, _ := embeddedRouteCooldownLocked(key_store, time.Now())
	key_store.mu.Unlock()
	if !cooling_now {
		t.Fatal("expected direct to enter network disable after 3 independent failures")
	}

	// 此时直连网络在底层其实已经恢复，随后中转发出第 100 次请求把中转 asia 桶打满到 100/100。
	direct_network_up.Store(true)
	var ids_out []string
	if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/by-puuid/warmup/ids", nil, &ids_out); err != nil {
		t.Fatalf("expected 100th relay request to succeed: %v", err)
	}

	// 给后台单飞探测留出极短调度窗口（若中转已满时触发了非阻塞后台探测），随后发起绝活哥请求：
	// 期望下一次请求直接走直连完成，WaitSeconds == 0，不进入 68 秒长等待。
	time.Sleep(60 * time.Millisecond)

	started := time.Now()
	rec := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=51&position=adc&progressive=1&complete=1&player=0&locked=1", nil))
	elapsed := time.Since(started)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Runes       []gameplayRecommendationRune `json:"runes"`
		WaitSeconds int                          `json:"waitSeconds"`
		Pending     bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.WaitSeconds > 0 || len(resp.Runes) < 3 || elapsed > 2*time.Second {
		t.Fatalf("expected specialist to recover onto idle direct without long wait, got runes=%d waitSeconds=%d pending=%v elapsed=%v",
			len(resp.Runes), resp.WaitSeconds, resp.Pending, elapsed)
	}
}

// Test_r349_p1_relay_full_direct_still_down_waits_and_bounds_probes 验证：
// 中转用满且直连仍不通时：当前请求不为等探测卡住、不死循环，正常进入限流等待，且后台探测遵守单飞与 10 秒最小间隔。
func Test_r349_p1_relay_full_direct_still_down_waits_and_bounds_probes(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	var diag_mu sync.Mutex
	provider.champions.diag = func(_ map[string]any) {
		diag_mu.Lock()
		diag_mu.Unlock()
	}
	var clock_mu sync.Mutex
	cur_now := time.Now()
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_now
	}
	advance_clock := func(delta time.Duration) {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		cur_now = cur_now.Add(delta)
	}
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn

	var probe_calls atomic.Int32
	var relay_calls atomic.Int32
	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "relay.example" {
			cnt := relay_calls.Add(1)
			resp := r206RelayResponse(http.StatusOK, []byte(`[]`))
			resp.Header.Set("X-App-Rate-Limit", "100:120")
			resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120", 97+cnt))
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
			probe_calls.Add(1)
			time.Sleep(350 * time.Millisecond)
		}
		return nil, errors.New("direct unreachable")
	})}

	// 先触发 3 次独立直连失败使直连进入 30s 停用，同时第 1 次 relay 调用把 relay 推到 100:120 满额。
	for idx := 0; idx < 3; idx++ {
		var out []string
		_ = provider.get(context.Background(), provider.clusterHost(), fmt.Sprintf("/lol/match/v5/matches/by-puuid/init-%d/ids", idx), nil, &out)
		advance_clock(50 * time.Millisecond)
	}

	// 连续快速发起 5 次请求（均在 10 秒内，且带短队列上限）：不能被 350ms 探测卡住，不死循环，探测最多 1 次。
	fast_start := time.Now()
	for idx := 0; idx < 5; idx++ {
		ctx := withRiotQueueLimit(context.Background(), 30*time.Millisecond)
		var out []string
		err := provider.get(ctx, provider.clusterHost(), fmt.Sprintf("/lol/match/v5/matches/by-puuid/full-%d/ids", idx), nil, &out)
		if !errors.Is(err, errThrottled) {
			t.Fatalf("call %d expected errThrottled when relay full and direct down, got %v", idx, err)
		}
	}
	if elapsed := time.Since(fast_start); elapsed > 300*time.Millisecond {
		t.Fatalf("foreground requests blocked waiting for direct probe: elapsed=%v", elapsed)
	}
	time.Sleep(400 * time.Millisecond)
	if got := probe_calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 background probe within 10s interval, got %d", got)
	}

	// 推进时钟 11 秒（仍在 30 秒冷却内），再发起 3 次请求 -> 允许且仅允许再探测 1 次（总计 2 次）。
	advance_clock(11 * time.Second)
	for idx := 0; idx < 3; idx++ {
		ctx := withRiotQueueLimit(context.Background(), 30*time.Millisecond)
		var out []string
		err := provider.get(ctx, provider.clusterHost(), fmt.Sprintf("/lol/match/v5/matches/by-puuid/later-%d/ids", idx), nil, &out)
		if !errors.Is(err, errThrottled) {
			t.Fatalf("later call %d expected errThrottled, got %v", idx, err)
		}
	}
	time.Sleep(400 * time.Millisecond)
	if got := probe_calls.Load(); got != 2 {
		t.Fatalf("expected 2nd probe after 11s interval (total 2), got %d", got)
	}
}

// Test_r349_p1_relay_quota_rules_reserve_low_quota_and_diagnostics 验证：
// 1. 走中转时，specialist_quota_summary 输出 quota_route="relay"、direct_remaining、relay_remaining，且 quota_remaining 为中转真实剩余（绝非直连 86）；
// 2. 走中转且剩余 < 40 且未锁定英雄时：详情并发降为 1，只取 1 条完整行（含加点），Pending=false 无尾部骨架，不写入完整缓存；锁定后从续扫位置补到 3 条且不重复拉已读对局；
// 3. 对手段位按 kr 主机桶独立于 asia 桶判断；切换线路后双端 specialistReserved 均准确归零。
func Test_r349_p1_relay_quota_rules_reserve_low_quota_and_diagnostics(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	test_app := r175App(t)
	test_app.riot = provider
	test_app.champions = provider.champions
	provider.champions.diag = test_app.recordDiagnostic
	base_now := time.Now()
	for _, sample := range []time.Duration{180 * time.Millisecond, 220 * time.Millisecond, 250 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}

	const champ_id int64 = 96
	match_time := base_now.Add(-30 * time.Minute).UnixMilli()
	provider.champions.mu.Lock()
	provider.champions.championMeta[int(champ_id)] = championMetadata{ID: int(champ_id), Slug: "kogmaw", NameZH: "克格莫"}
	provider.champions.mu.Unlock()

	var rank_calls atomic.Int32
	provider.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		rank_calls.Add(1)
		return rankScoreEntry{known: true, tier: "GRANDMASTER", division: "I"}
	}

	var relay_asia_count atomic.Int32
	relay_asia_count.Store(68) // 中转剩余 32 (< 40)，直连保持 14/100 (剩余 86)
	var detail_in_flight atomic.Int32
	var max_detail_in_flight atomic.Int32
	var match_hits sync.Map // matchID -> *atomic.Int32

	count_match_hit := func(mid string) int32 {
		actual, _ := match_hits.LoadOrStore(mid, &atomic.Int32{})
		return actual.(*atomic.Int32).Add(1)
	}

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == opggMCPHost {
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		if req.URL.Host == opggPageHost {
			return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "KogOne", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "210", WinRate: 63},
			))
		}
		if req.URL.Host != "relay.example" {
			return nil, errors.New("direct down during relay quota test")
		}
		wrap_relay := func(body string) (*http.Response, error) {
			used := relay_asia_count.Add(1)
			resp := r206RelayResponse(http.StatusOK, []byte(body))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", used))
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
			return wrap_relay(`{"puuid":"puuid-kog1","gameName":"KogOne","tagLine":"KR1"}`)
		case strings.HasSuffix(req.URL.Path, "/ids"):
			return wrap_relay(`["KR_9601","KR_9602","KR_9603","KR_9604"]`)
		case strings.HasSuffix(req.URL.Path, "/timeline"):
			return wrap_relay(r334TestTimeline)
		case strings.Contains(req.URL.Path, "/matches/KR_960"):
			cur := detail_in_flight.Add(1)
			for {
				prev := max_detail_in_flight.Load()
				if cur <= prev || max_detail_in_flight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			detail_in_flight.Add(-1)
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			count_match_hit(mid)
			cid := champ_id
			if mid == "KR_9601" {
				cid = 999 // 第 1 场非目标英雄，验证并发=1 顺序读到第 2 场目标英雄后即停
			}
			return wrap_relay(r337MatchBody(mid, "puuid-kog1", cid, 145, "adc", match_time, 1850))
		default:
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		}
	})}

	// 直连预置 14/100（剩余 86），并把直连设为网络停用 30s；中转预置 68/100（asia 剩余 32 < 40），但中转 kr 桶空闲（剩余 90 >= 40）。
	provider.limitMu.Lock()
	provider.rateHosts = map[string]*riotHostRate{
		provider.clusterHost(): {
			appFromHeaders: true,
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: 14, reset: base_now.Add(90 * time.Second)},
				},
			},
		},
	}
	provider.limitMu.Unlock()

	key_store.mu.Lock()
	key_store.networkFailures = 3
	setEmbeddedRouteCooldownLocked(key_store, base_now.Add(30*time.Second), riotRouteReasonNetwork)
	key_store.mu.Unlock()

	// 先通过一次中转预热写入 relayProvider 的 68:120 桶状态。
	var warm_ids []string
	_ = provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/by-puuid/seed/ids", nil, &warm_ids)

	// 未锁定请求（locked=0）：中转 asia 剩余 < 40，应并发=1 只取 1 条完整行，Pending=false 不出尾部骨架，且 kr 桶充足故段位正常查！
	rec_unlocked := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec_unlocked, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=96&position=adc&progressive=1&complete=1&player=0&locked=0", nil))
	if rec_unlocked.Code != http.StatusOK {
		t.Fatalf("unlocked status=%d body=%s", rec_unlocked.Code, rec_unlocked.Body.String())
	}
	var unlocked_resp struct {
		Runes             []gameplayRecommendationRune `json:"runes"`
		Pending           bool                         `json:"pending"`
		BackgroundPending bool                         `json:"backgroundPending"`
	}
	if err := json.Unmarshal(rec_unlocked.Body.Bytes(), &unlocked_resp); err != nil {
		t.Fatal(err)
	}
	if len(unlocked_resp.Runes) != 1 || unlocked_resp.Pending {
		t.Fatalf("unlocked low-quota (<40 on relay) should return 1 complete row with pending=false, got rows=%d pending=%v",
			len(unlocked_resp.Runes), unlocked_resp.Pending)
	}
	if unlocked_resp.Runes[0].Build == nil || len(unlocked_resp.Runes[0].Build.SkillOrder) == 0 {
		t.Fatalf("1st row must include complete skill order: %+v", unlocked_resp.Runes[0].Build)
	}
	if got_max_conc := max_detail_in_flight.Load(); got_max_conc != 1 {
		t.Fatalf("unlocked low-quota detail concurrency must drop to 1, got %d", got_max_conc)
	}
	if rank_calls.Load() == 0 {
		t.Fatal("kr platform bucket has >=40 remaining; opponent rank must follow kr bucket rather than asia bucket")
	}

	// 验证不能把只有 1 条的低额度暂停结果当成完整缓存（内存 specialistCache 与 7 天磁盘行缓存均不能写入）。
	provider.specialistMu.Lock()
	_, cached_as_complete := provider.specialistCache[specialistRuneKey(champ_id, "adc")]
	provider.specialistMu.Unlock()
	if cached_as_complete {
		t.Fatal("1-row low-quota paused result must not be cached in specialistCache as complete")
	}
	if _, disk_ok := provider.readSpecialistRowsDisk(champ_id, "adc", "kogone#kr1", time.Now()); disk_ok {
		t.Fatal("1-row low-quota paused result must not be persisted to specialistRowsDisk as complete")
	}

	// 验证诊断字段：quota_route="relay"、direct_remaining=86、relay_remaining 反映中转真实剩余（绝不是 86）。
	summaries := r175Events(t, test_app, "specialist_quota_summary")
	if len(summaries) == 0 {
		t.Fatal("expected specialist_quota_summary event")
	}
	last_summary := summaries[len(summaries)-1]
	if last_summary["quota_route"] != "relay" {
		t.Fatalf("expected quota_route=relay, got %+v", last_summary)
	}
	direct_rem_num, _ := last_summary["direct_remaining"].(float64)
	if int(direct_rem_num) != 86 {
		t.Fatalf("expected direct_remaining=86, got %+v", last_summary)
	}
	relay_rem_num, _ := last_summary["relay_remaining"].(float64)
	quota_rem_num, _ := last_summary["quota_remaining"].(float64)
	relay_rem, quota_rem := int(relay_rem_num), int(quota_rem_num)
	if relay_rem <= 0 || relay_rem >= 40 || quota_rem != relay_rem {
		t.Fatalf("expected quota_remaining == relay_remaining in (0,40), got summary=%+v", last_summary)
	}

	// 玩家锁定该英雄（locked=1）：从上次位置静默补齐到 3 条，且已读过的 KR_KOG_1、KR_KOG_2 不重复发请求。
	rec_locked := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec_locked, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=96&position=adc&progressive=1&complete=1&player=0&locked=1", nil))
	if rec_locked.Code != http.StatusOK {
		t.Fatalf("locked status=%d body=%s", rec_locked.Code, rec_locked.Body.String())
	}
	var locked_resp struct {
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec_locked.Body.Bytes(), &locked_resp); err != nil {
		t.Fatal(err)
	}
	if len(locked_resp.Runes) != 3 || locked_resp.Pending {
		t.Fatalf("locking champion must fill to 3 complete rows, got rows=%d pending=%v", len(locked_resp.Runes), locked_resp.Pending)
	}
	for _, mid := range []string{"KR_9601", "KR_9602", "KR_9603", "KR_9604"} {
		raw, ok := match_hits.Load(mid)
		if !ok || raw.(*atomic.Int32).Load() != 1 {
			hits := int32(0)
			if ok {
				hits = raw.(*atomic.Int32).Load()
			}
			t.Fatalf("match %s hits=%d, want exactly 1 (no duplicate read on resume)", mid, hits)
		}
	}

	// 验证双端预占额度均已归零。
	provider.limitMu.Lock()
	direct_reserved := provider.specialistReserved
	provider.limitMu.Unlock()
	relay_reserved := 0
	if provider.relayProvider != nil {
		provider.relayProvider.limitMu.Lock()
		relay_reserved = provider.relayProvider.specialistReserved
		provider.relayProvider.limitMu.Unlock()
	}
	if direct_reserved != 0 || relay_reserved != 0 {
		t.Fatalf("specialistReserved leaked across route providers: direct=%d relay=%d", direct_reserved, relay_reserved)
	}
}

// Test_r349_p1_same_key_header_continuation_merges_ledger 验证：
// 当响应头 X-App-Rate-Limit-Count 在切换线路后延续另一条线路计数（代表两边共用同一个 Key）时，
// 账本自动合并，中转达到 100/100 后即使直连恢复也不再往直连多发请求。
func Test_r349_p1_same_key_header_continuation_merges_ledger(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	var diag_mu sync.Mutex
	provider.champions.diag = func(_ map[string]any) {
		diag_mu.Lock()
		diag_mu.Unlock()
	}
	for _, sample := range []time.Duration{150 * time.Millisecond, 180 * time.Millisecond, 200 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}

	var shared_used atomic.Int32
	shared_used.Store(13)
	var direct_calls atomic.Int32
	var relay_calls atomic.Int32
	var direct_down atomic.Bool

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		is_relay := req.URL.Host == "relay.example"
		if !is_relay && direct_down.Load() {
			return nil, errors.New("direct temporary network failure")
		}
		if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
			return r206RelayResponse(http.StatusOK, []byte(`{"id":"KR","maintenances":[],"incidents":[]}`)), nil
		}
		if is_relay {
			relay_calls.Add(1)
		} else {
			direct_calls.Add(1)
		}
		cur := shared_used.Add(1)
		if cur > 100 {
			resp_429 := r206RelayResponse(http.StatusTooManyRequests, []byte(`{}`))
			resp_429.Header.Set("Retry-After", "60")
			resp_429.Header.Set("X-Rate-Limit-Type", "application")
			return resp_429, nil
		}
		resp := r206RelayResponse(http.StatusOK, []byte(`[]`))
		resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
		resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", cur))
		return resp, nil
	})}

	// 第 1 步：直连成功 1 次，观察到 14:120。
	var ids []string
	if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/by-puuid/u0/ids", nil, &ids); err != nil {
		t.Fatalf("direct initial call failed: %v", err)
	}

	// 第 2 步：直连断网触发改走中转，中转首次响应返回 15:120（延续直连的 14:120！），随后在中转打满到 100:120。
	direct_down.Store(true)
	for idx := 0; idx < 3; idx++ {
		_ = provider.get(context.Background(), provider.clusterHost(), fmt.Sprintf("/lol/match/v5/matches/by-puuid/net-%d/ids", idx), nil, &ids)
		time.Sleep(2 * time.Millisecond)
	}
	shared_used.Store(99)
	if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/by-puuid/reach-100/ids", nil, &ids); err != nil {
		t.Fatalf("relay 100th shared call failed: %v", err)
	}

	// 第 3 步：此时直连网络已恢复清零，但因两边共用同一份已满 100/100 的额度，不能再向直连或中转发出第 101 次业务请求！
	direct_down.Store(false)
	key_store.mu.Lock()
	key_store.networkFailures = 0
	setEmbeddedRouteCooldownLocked(key_store, time.Time{}, "")
	key_store.mu.Unlock()

	direct_before := direct_calls.Load()
	relay_before := relay_calls.Load()
	ctx_short := withRiotQueueLimit(context.Background(), 30*time.Millisecond)
	err := provider.get(ctx_short, provider.clusterHost(), "/lol/match/v5/matches/by-puuid/over-100/ids", nil, &ids)
	if !errors.Is(err, errThrottled) {
		t.Fatalf("shared exhausted key must throttle locally without extra request, got err=%v", err)
	}
	if direct_calls.Load() != direct_before || relay_calls.Load() != relay_before {
		t.Fatalf("shared key must not send 101st request on either route: direct %d->%d relay %d->%d",
			direct_before, direct_calls.Load(), relay_before, relay_calls.Load())
	}
}

type r349_sim_metrics struct {
	scenario                          string
	first_row_ms_list                 []int64
	avg_first_row_ms                  int64
	p50_first_row_ms                  int64
	p90_first_row_ms                  int64
	max_first_row_ms                  int64
	wait_over_5s_count                int
	never_shown_count                 int
	late_after_4s_count               int
	refill_attempt_count              int
	refill_filled_three_count         int
	total_riot_requests               int64
	asia_requests                     int64
	kr_requests                       int64
	direct_asia_requests              int64
	relay_asia_requests               int64
	direct_kr_requests                int64
	relay_kr_requests                 int64
	asia_charged                      int64
	kr_charged                        int64
	direct_asia_charged               int64
	relay_asia_charged                int64
	direct_kr_charged                 int64
	relay_kr_charged                  int64
	post_recovery_direct_asia_charged int64
	post_recovery_direct_kr_charged   int64
	init_burst_kr_requests            int64
	init_burst_kr_charged             int64
	init_burst_dns_fail_count         int64
	specialist_kr_requests            int64
	specialist_kr_charged             int64
	specialist_dns_fail_count         int64
	asia_429_count                    int64
	kr_429_count                      int64
	kr_status_probe_count             int64
	direct_dns_fail_count             int64
}

type r349_slot_deadline_key struct{}

// r349_new_direct_dns_failure 构造与 Go 标准库拨号 DNS 解析失败一致的真实错误链（net.OpError{Op:"dial", Err:*net.DNSError}），
// 供模拟直连断网阶段使用，避免无类型 errors.New 在 T04 保守回滚规则下被判为送达状态不明。
func r349_new_direct_dns_failure(host string) error {
	if host == "" {
		host = "asia.api.riotgames.com"
	}
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &net.DNSError{
			Err:        "no such host",
			Name:       host,
			IsNotFound: true,
		},
	}
}

// r349_is_visible_within_4s 仅按虚拟时钟判断绝活哥结果是否在当前选手 4 秒可见停留时间窗内到达，
// 不混入宿主墙钟耗时，避免受 CPU 抖动或 -race 干扰；超过 4 秒或晚于切走时刻的迟到结果绝不计入已展示。
func r349_is_visible_within_4s(finished_sim, view_started_sim, slot_end_clock time.Time) bool {
	if finished_sim.Before(view_started_sim) {
		return false
	}
	if finished_sim.Sub(view_started_sim) > 4*time.Second {
		return false
	}
	if finished_sim.After(slot_end_clock) {
		return false
	}
	return true
}

// r349_can_retry_in_4s_slot 仅按虚拟时钟判断限流重试是否严格落在当前选手 4 秒槽位内，
// 拒绝等于或超过切走边界（slot_end_clock）的越界重试。
func r349_can_retry_in_4s_slot(now_sim, view_started_sim, slot_end_clock time.Time, wait_seconds int) (time.Duration, bool) {
	if wait_seconds <= 0 {
		return 0, false
	}
	retry_wait := time.Duration(wait_seconds)*time.Second + 100*time.Millisecond
	retry_at := now_sim.Add(retry_wait)
	if !retry_at.Before(slot_end_clock) {
		return 0, false
	}
	if retry_at.Sub(view_started_sim) >= 4*time.Second {
		return 0, false
	}
	return retry_wait, true
}

// r349_dwell_refill_due_at 按首条完整结果可见时刻（first_shown_sim）计算 5 秒停留补齐到期时间，
// 与生产前端「首显后再开始停留计时」口径保持一致。
func r349_dwell_refill_due_at(first_shown_sim time.Time) time.Time {
	return first_shown_sim.Add(specialist_dwell_refill_delay)
}

// r349_decode_specialist_json 严格核查 HTTP 200 状态码与 JSON 响应解码，不允许静默吞错。
func r349_decode_specialist_json(rec *httptest.ResponseRecorder, dst any) error {
	if rec.Code != http.StatusOK {
		return fmt.Errorf("unexpected status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		return fmt.Errorf("decode specialist json failed: %w body=%s", err, rec.Body.String())
	}
	return nil
}

// run_r349_ten_champions_simulation 模拟用户在 2 分钟（120s）内连续切换 10 个无缓存英雄、每个英雄依次查看 3 位选手（共 30 位，每位停留 4 秒且停留补齐规则照常生效）。
// R350 P2：默认 shared_same_key=true 使用共用单份额度桶（内置 Key 与中转 Key 相同，100/120s）；shared_same_key=false 作为「不同 Key」单独测试组。
func run_r349_ten_champions_simulation(t *testing.T, scenario string, shared_same_key ...bool) r349_sim_metrics {
	t.Helper()
	use_shared_key := true
	if len(shared_same_key) > 0 {
		use_shared_key = shared_same_key[0]
	}
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	if use_shared_key {
		provider.shared_relay_key_mode = riot_shared_key_same
	} else {
		provider.shared_relay_key_mode = riot_shared_key_different
	}

	var clock_mu sync.Mutex
	start_clock := time.Now()
	cur_clock := start_clock
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_clock
	}
	advance_clock := func(delta time.Duration) {
		if delta <= 0 {
			return
		}
		clock_mu.Lock()
		cur_clock = cur_clock.Add(delta)
		clock_mu.Unlock()
	}

	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn
	riotRelays.mu.Lock()
	riotRelays.lastSuccess = start_clock
	riotRelays.mu.Unlock()
	for _, sample := range []time.Duration{120 * time.Millisecond, 140 * time.Millisecond, 160 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}

	prev_embedded_key := riotEmbeddedKey
	if scenario == "relay_only" {
		riotEmbeddedKey = func() string { return "" }
		key_store.mu.Lock()
		key_store.key = ""
		key_store.mu.Unlock()
	}
	defer func() { riotEmbeddedKey = prev_embedded_key }()

	// 受控睡眠：仅按虚拟时钟推进，且严禁跨过当前选手 4 秒切走边界（slot_end_clock）。
	controlled_sleep := func(ctx context.Context, delay time.Duration) error {
		if slot_end, ok := ctx.Value(r349_slot_deadline_key{}).(time.Time); ok && !slot_end.IsZero() {
			if now_fn().Add(delay).After(slot_end) {
				return errThrottled
			}
		}
		if deadline, ok := riotQueueDeadline(ctx); ok && delay >= time.Until(deadline) {
			return errThrottled
		}
		if delay > 4*time.Second {
			return errThrottled
		}
		advance_clock(delay)
		return ctx.Err()
	}
	provider.limitSleep = controlled_sleep
	_ = provider.ensure_relay_provider()

	// 准备 10 个无缓存英雄 × 3 位选手 = 30 位不同选手，每位 5 场排位（第 1、4 场非本英雄，第 2、3、5 场本英雄）。
	type champ_def struct {
		id   int64
		slug string
		name string
	}
	champs := make([]champ_def, 10)
	boards := make(map[string][]championTopPlayer, 10)
	player_matches := make(map[string][]string, 30)
	match_champ := make(map[string]int64, 150)
	match_owner := make(map[string]string, 150)

	provider.champions.mu.Lock()
	for c_idx := 0; c_idx < 10; c_idx++ {
		cid := int64(201 + c_idx)
		slug := fmt.Sprintf("simchamp%d", c_idx)
		name := fmt.Sprintf("测试英雄%d", c_idx)
		champs[c_idx] = champ_def{id: cid, slug: slug, name: name}
		provider.champions.championMeta[int(cid)] = championMetadata{ID: int(cid), Slug: slug, NameZH: name}
		roster := make([]championTopPlayer, 3)
		for p_idx := 0; p_idx < 3; p_idx++ {
			pname := fmt.Sprintf("SimC%dP%d", c_idx, p_idx)
			puuid := fmt.Sprintf("puuid-c%d-p%d", c_idx, p_idx)
			roster[p_idx] = championTopPlayer{Name: pname, Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "120", WinRate: 60}
			mids := make([]string, 5)
			for m_idx := 0; m_idx < 5; m_idx++ {
				mid := fmt.Sprintf("KR_%d", 900000+c_idx*100+p_idx*10+m_idx)
				mids[m_idx] = mid
				match_owner[mid] = puuid
				if m_idx == 0 || m_idx == 3 {
					match_champ[mid] = 999
				} else {
					match_champ[mid] = cid
				}
			}
			player_matches[puuid] = mids
		}
		boards[slug] = roster
	}
	provider.champions.mu.Unlock()

	// 模拟上游两个 120s 窗口桶（direct 与 relay 各自 asia=100/120s、kr=100/120s）。
	type sliding_bucket struct {
		mu     sync.Mutex
		stamps []time.Time
	}
	take_token := func(b *sliding_bucket, limit int) (int, int) {
		b.mu.Lock()
		defer b.mu.Unlock()
		now := now_fn()
		cutoff := now.Add(-120 * time.Second)
		keep := b.stamps[:0]
		for _, ts := range b.stamps {
			if ts.After(cutoff) {
				keep = append(keep, ts)
			}
		}
		b.stamps = keep
		if len(b.stamps) >= limit {
			retry_sec := max(1, int(b.stamps[0].Add(120*time.Second).Sub(now).Seconds())+1)
			return -1, retry_sec
		}
		b.stamps = append(b.stamps, now)
		return len(b.stamps), 0
	}

	direct_asia := &sliding_bucket{}
	direct_kr := &sliding_bucket{}
	relay_asia := &sliding_bucket{}
	relay_kr := &sliding_bucket{}

	var total_riot atomic.Int64
	var total_asia atomic.Int64
	var total_kr atomic.Int64
	var direct_asia_req atomic.Int64
	var relay_asia_req atomic.Int64
	var direct_kr_req atomic.Int64
	var relay_kr_req atomic.Int64
	var asia_charged atomic.Int64
	var kr_charged atomic.Int64
	var direct_asia_charged atomic.Int64
	var relay_asia_charged atomic.Int64
	var direct_kr_charged atomic.Int64
	var relay_kr_charged atomic.Int64
	var post_recovery_direct_asia_charged atomic.Int64
	var post_recovery_direct_kr_charged atomic.Int64
	var init_burst_kr_req atomic.Int64
	var init_burst_kr_charged atomic.Int64
	var init_burst_dns_fails atomic.Int64
	var specialist_kr_req atomic.Int64
	var specialist_kr_charged atomic.Int64
	var specialist_dns_fails atomic.Int64
	var asia_429 atomic.Int64
	var kr_429 atomic.Int64
	var kr_status_probes atomic.Int64
	var direct_dns_fails atomic.Int64
	// 仅针对 direct_down_30s 开局 3 个直连 init-burst 请求的三方屏障，确保同轮并发进入同一 failure_epoch。
	init_burst_entered := make(chan struct{}, 3)
	init_burst_release := make(chan struct{})
	var init_burst_release_once sync.Once
	release_init_burst := func() {
		init_burst_release_once.Do(func() {
			close(init_burst_release)
		})
	}
	match_base_ms := start_clock.Add(-2 * time.Hour).UnixMilli()

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if req.URL.Host == opggMCPHost {
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		if req.URL.Host == opggPageHost {
			for slug, roster := range boards {
				if strings.Contains(req.URL.Path, "/"+slug+"/") || strings.HasSuffix(req.URL.Path, "/"+slug) {
					return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(roster...))
				}
			}
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}

		is_relay := req.URL.Host == "relay.example"
		is_kr_req := strings.HasPrefix(req.URL.Host, "kr.") || strings.Contains(req.URL.Path, "/r/kr/")
		is_init_burst := strings.Contains(req.URL.Path, "init-burst-")
		// 若请求带有当前选手 4 秒槽位截止时刻，禁止发出或推进越界虚拟时间。
		var step_delay time.Duration
		if is_relay {
			if !is_kr_req {
				step_delay = 45 * time.Millisecond
			}
		} else if !is_kr_req {
			step_delay = 20 * time.Millisecond
		}
		if slot_end, ok := req.Context().Value(r349_slot_deadline_key{}).(time.Time); ok && !slot_end.IsZero() {
			cur_sim := now_fn()
			if !cur_sim.Before(slot_end) {
				return nil, context.DeadlineExceeded
			}
			if step_delay > 0 && cur_sim.Add(step_delay).After(slot_end) {
				advance_clock(slot_end.Sub(cur_sim))
				return nil, context.DeadlineExceeded
			}
		}
		// 先基于请求发起时刻判定 30 秒断网窗，避免请求自身延迟跨越 30 秒边界造成误判。
		req_elapsed := now_fn().Sub(start_clock)
		if step_delay > 0 {
			advance_clock(step_delay)
		}
		if is_relay {
			riotRelays.recordTTFB(95 * time.Millisecond)
		}
		if !is_relay && scenario == "direct_down_30s" && req_elapsed < 30*time.Second {
			if is_init_burst {
				// 仅对直连 init-burst 设三方屏障，等待 3 个真实请求全部到达传输层后再统一放行 DNS 错误。
				init_burst_entered <- struct{}{}
				<-init_burst_release
			}
			direct_dns_fails.Add(1)
			if is_init_burst {
				init_burst_dns_fails.Add(1)
			} else {
				specialist_dns_fails.Add(1)
			}
			return nil, r349_new_direct_dns_failure(req.URL.Hostname())
		}

		total_riot.Add(1)
		is_kr_platform := is_kr_req
		var bucket *sliding_bucket
		if use_shared_key {
			if is_kr_platform {
				bucket = direct_kr
			} else {
				bucket = direct_asia
			}
		} else if is_relay {
			if is_kr_platform {
				bucket = relay_kr
			} else {
				bucket = relay_asia
			}
		} else {
			if is_kr_platform {
				bucket = direct_kr
			} else {
				bucket = direct_asia
			}
		}
		if is_kr_platform {
			total_kr.Add(1)
			if is_relay {
				relay_kr_req.Add(1)
			} else {
				direct_kr_req.Add(1)
			}
			if is_init_burst {
				init_burst_kr_req.Add(1)
			} else if !strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
				specialist_kr_req.Add(1)
			}
		} else {
			total_asia.Add(1)
			if is_relay {
				relay_asia_req.Add(1)
			} else {
				direct_asia_req.Add(1)
			}
		}

		if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
			kr_status_probes.Add(1)
			return r206RelayResponse(http.StatusOK, []byte(`{"id":"KR","maintenances":[],"incidents":[]}`)), nil
		}

		count_used, retry_after := take_token(bucket, 100)
		if count_used < 0 {
			if is_kr_platform {
				kr_429.Add(1)
			} else {
				asia_429.Add(1)
			}
			resp_429 := r206RelayResponse(http.StatusTooManyRequests, []byte(`{"status":{"status_code":429}}`))
			resp_429.Header.Set("Retry-After", strconv.Itoa(retry_after))
			resp_429.Header.Set("X-Rate-Limit-Type", "application")
			if is_relay {
				resp_429.Header.Set("X-Relay-Cooldown", "application")
			}
			return resp_429, nil
		}
		// 统计上游实际扣减（实扣）次数，区分主机、直连/中转、init-burst 与 30 秒恢复后直连。
		if is_kr_platform {
			kr_charged.Add(1)
			if is_init_burst {
				init_burst_kr_charged.Add(1)
			} else {
				specialist_kr_charged.Add(1)
			}
			if is_relay {
				relay_kr_charged.Add(1)
			} else {
				direct_kr_charged.Add(1)
				if scenario == "direct_down_30s" && req_elapsed >= 30*time.Second {
					post_recovery_direct_kr_charged.Add(1)
				}
			}
		} else {
			asia_charged.Add(1)
			if is_relay {
				relay_asia_charged.Add(1)
			} else {
				direct_asia_charged.Add(1)
				if scenario == "direct_down_30s" && req_elapsed >= 30*time.Second {
					post_recovery_direct_asia_charged.Add(1)
				}
			}
		}

		make_ok := func(body string) (*http.Response, error) {
			resp := r206RelayResponse(http.StatusOK, []byte(body))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", count_used))
			return resp, nil
		}

		switch {
		case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
			return make_ok(`[{"queueType":"RANKED_SOLO_5x5","tier":"MASTER","rank":"I","leaguePoints":420,"wins":60,"losses":40}]`)
		case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
			parts := strings.Split(req.URL.Path, "/accounts/by-riot-id/")
			seg := strings.Split(parts[1], "/")
			gname := seg[0]
			var c_num, p_num int
			_, _ = fmt.Sscanf(gname, "SimC%dP%d", &c_num, &p_num)
			puuid := fmt.Sprintf("puuid-c%d-p%d", c_num, p_num)
			return make_ok(fmt.Sprintf(`{"puuid":%q,"gameName":%q,"tagLine":"KR1"}`, puuid, gname))
		case strings.HasSuffix(req.URL.Path, "/ids"):
			marker := "/by-puuid/"
			idx := strings.Index(req.URL.Path, marker)
			rest := req.URL.Path[idx+len(marker):]
			puuid := rest[:strings.Index(rest, "/")]
			raw, _ := json.Marshal(player_matches[puuid])
			return make_ok(string(raw))
		case strings.HasSuffix(req.URL.Path, "/timeline"):
			return make_ok(r334TestTimeline)
		case strings.Contains(req.URL.Path, "/matches/KR_900"):
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			owner := match_owner[mid]
			cid := match_champ[mid]
			return make_ok(r337MatchBody(mid, owner, cid, 238, "mid", match_base_ms, 1800))
		default:
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		}
	})}

	test_app := r175App(t)
	test_app.riot = provider
	test_app.champions = provider.champions
	provider.champions.diag = test_app.recordDiagnostic
	provider.opponentRankScore = func(ctx context.Context, puuid string) rankScoreEntry {
		entries, err := provider.leagueEntries(ctx, puuid)
		if err != nil || len(entries) == 0 {
			return rankScoreEntry{}
		}
		return rankScoreEntry{known: true, tier: entries[0].Tier, division: entries[0].Rank}
	}

	// 若为「直连断开 30 秒」，先模拟真机 1229-2230 开局 12ms 内 3 个并发 league 请求同时失败，随后连续出现另外 2 次独立失败触发停用。
	if scenario == "direct_down_30s" {
		var burst_wg sync.WaitGroup
		for idx := 0; idx < 3; idx++ {
			burst_wg.Add(1)
			go func(seq int) {
				defer burst_wg.Done()
				var entries []riotLeagueEntry
				_ = provider.get(context.Background(), provider.platformHost(), fmt.Sprintf("/lol/league/v4/entries/by-puuid/init-burst-%d", seq), nil, &entries)
			}(idx)
		}
		// 等待 3 个开局直连请求全部到达传输层再放行；有限超时必先释放屏障并等待协程退出再报错。
		burst_barrier_timer := time.NewTimer(5 * time.Second)
		for idx := 0; idx < 3; idx++ {
			select {
			case <-init_burst_entered:
			case <-burst_barrier_timer.C:
				release_init_burst()
				burst_wg.Wait()
				t.Fatalf("scenario=%s init-burst 仅到达 %d/3 个并发直连请求即超时", scenario, idx)
			}
		}
		burst_barrier_timer.Stop()
		release_init_burst()
		burst_wg.Wait()

		// 核对同轮 3 次并发失败仅计为 1 次独立失败，且尚未触发直连停用。
		key_store.mu.Lock()
		failures_after_burst := key_store.networkFailures
		cooling_after_burst, cool_reason_after_burst, rem_after_burst := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if cooling_after_burst || failures_after_burst != 1 {
			t.Fatalf("scenario=%s init-burst 并发 3 次失败应只计 1 次且不提前停用直连: failures=%d cooling=%v reason=%s rem=%v",
				scenario, failures_after_burst, cooling_after_burst, cool_reason_after_burst, rem_after_burst)
		}
	}

	metrics := r349_sim_metrics{
		scenario:          scenario,
		first_row_ms_list: make([]int64, 0, 30),
	}

	// 模拟 120 秒内依次查看 10 个英雄 × 3 位选手 = 30 位（平均每位停留 4 秒，纯虚拟时钟计时不混墙钟）。
	for c_idx, ch := range champs {
		for p_idx := 0; p_idx < 3; p_idx++ {
			next_idx := c_idx*3 + p_idx + 1
			slot_end_clock := start_clock.Add(time.Duration(next_idx) * 4 * time.Second)
			view_started_sim := now_fn()
			slot_ctx := context.WithValue(context.Background(), r349_slot_deadline_key{}, slot_end_clock)
			url_str := fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=%d&locked=0", ch.id, p_idx)
			rec := httptest.NewRecorder()
			test_app.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, url_str, nil).WithContext(slot_ctx))

			var resp struct {
				Runes                []gameplayRecommendationRune `json:"runes"`
				WaitSeconds          int                          `json:"waitSeconds"`
				Pending              bool                         `json:"pending"`
				UnlockedSinglePaused bool                         `json:"unlockedSinglePaused"`
			}
			if err := r349_decode_specialist_json(rec, &resp); err != nil {
				t.Fatalf("scenario=%s champ=%d player=%d initial decode: %v", scenario, ch.id, p_idx, err)
			}

			player_rows := 0
			for _, r := range resp.Runes {
				if r.PlayerIndex == p_idx && r.Build != nil && len(r.Build.SkillOrder) > 0 {
					player_rows++
				}
			}
			// 纯虚拟时钟判定重试边界：仅当重试启动时刻严格早于切走边界（slot_end_clock）且槽位上下文约束不会越界时才执行重试。
			if player_rows == 0 && resp.WaitSeconds > 0 {
				if retry_wait, ok := r349_can_retry_in_4s_slot(now_fn(), view_started_sim, slot_end_clock, resp.WaitSeconds); ok {
					advance_clock(retry_wait)
					rec_retry := httptest.NewRecorder()
					test_app.handleGameplaySpecialistRunes(rec_retry, httptest.NewRequest(http.MethodGet, url_str, nil).WithContext(slot_ctx))
					resp = struct {
						Runes                []gameplayRecommendationRune `json:"runes"`
						WaitSeconds          int                          `json:"waitSeconds"`
						Pending              bool                         `json:"pending"`
						UnlockedSinglePaused bool                         `json:"unlockedSinglePaused"`
					}{}
					if err := r349_decode_specialist_json(rec_retry, &resp); err != nil {
						t.Fatalf("scenario=%s champ=%d player=%d retry decode: %v", scenario, ch.id, p_idx, err)
					}
					for _, r := range resp.Runes {
						if r.PlayerIndex == p_idx && r.Build != nil && len(r.Build.SkillOrder) > 0 {
							player_rows++
						}
					}
				}
			}

			finished_sim := now_fn()
			if finished_sim.After(slot_end_clock) {
				t.Fatalf("scenario=%s champ=%d player=%d virtual clock crossed 4s slot boundary: finished=%v slot_end=%v",
					scenario, ch.id, p_idx, finished_sim.Sub(start_clock), slot_end_clock.Sub(start_clock))
			}
			sim_elapsed_ms := finished_sim.Sub(view_started_sim).Milliseconds()
			visible_in_window := player_rows > 0 && r349_is_visible_within_4s(finished_sim, view_started_sim, slot_end_clock)
			if player_rows > 0 && !visible_in_window {
				// 迟到结果在用户 4 秒切走后才到达：绝不计入已展示数，归入未见与迟到统计。
				metrics.late_after_4s_count++
				metrics.never_shown_count++
				if sim_elapsed_ms > 5000 {
					metrics.wait_over_5s_count++
				}
			} else if !visible_in_window {
				metrics.never_shown_count++
				if resp.WaitSeconds >= 5 || sim_elapsed_ms > 5000 {
					metrics.wait_over_5s_count++
				}
			} else {
				// 停留补齐计时必须从首条完整结果可见时刻（first_shown_sim）起算 5 秒，
				// 4 秒停留窗内绝不会触达首显后 5 秒阈值。
				first_shown_sim := finished_sim
				if resp.UnlockedSinglePaused {
					dwell_fire_at := r349_dwell_refill_due_at(first_shown_sim)
					if !dwell_fire_at.After(slot_end_clock) {
						if wait_d := dwell_fire_at.Sub(now_fn()); wait_d > 0 {
							advance_clock(wait_d)
						}
						refill_url := url_str + "&refill=1"
						rec_refill := httptest.NewRecorder()
						test_app.handleGameplaySpecialistRunes(rec_refill, httptest.NewRequest(http.MethodGet, refill_url, nil).WithContext(slot_ctx))
						var refill_resp struct {
							Runes []gameplayRecommendationRune `json:"runes"`
						}
						if err := r349_decode_specialist_json(rec_refill, &refill_resp); err != nil {
							t.Fatalf("scenario=%s champ=%d player=%d refill decode: %v", scenario, ch.id, p_idx, err)
						}
						metrics.refill_attempt_count++
						complete_refill_rows := 0
						for _, r := range refill_resp.Runes {
							if r.PlayerIndex == p_idx && r.Build != nil && len(r.Build.SkillOrder) > 0 {
								complete_refill_rows++
							}
						}
						if complete_refill_rows >= 3 {
							metrics.refill_filled_three_count++
						}
					}
				}
				metrics.first_row_ms_list = append(metrics.first_row_ms_list, sim_elapsed_ms)
				if sim_elapsed_ms > 5000 {
					metrics.wait_over_5s_count++
				}
			}

			// 用户在 120 秒内均匀看 30 位（第 k 位在 k*4s 时刻切入，保证 120s 窗口滑出边界在任意 CPU 负载下 100% 确定）。
			if next_idx < 30 {
				if rem := slot_end_clock.Sub(now_fn()); rem > 0 {
					advance_clock(rem)
				}
			}
			// 给可能触发的后台直连单飞探测一点真实调度时间完成握手。
			time.Sleep(5 * time.Millisecond)
		}
	}

	if len(metrics.first_row_ms_list) > 0 {
		sorted := append([]int64(nil), metrics.first_row_ms_list...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		var sum int64
		for _, val := range sorted {
			sum += val
		}
		metrics.avg_first_row_ms = sum / int64(len(sorted))
		metrics.p50_first_row_ms = sorted[len(sorted)/2]
		metrics.p90_first_row_ms = sorted[(len(sorted)*9)/10]
		metrics.max_first_row_ms = sorted[len(sorted)-1]
	}
	metrics.total_riot_requests = total_riot.Load()
	metrics.asia_requests = total_asia.Load()
	metrics.kr_requests = total_kr.Load()
	metrics.direct_asia_requests = direct_asia_req.Load()
	metrics.relay_asia_requests = relay_asia_req.Load()
	metrics.direct_kr_requests = direct_kr_req.Load()
	metrics.relay_kr_requests = relay_kr_req.Load()
	metrics.asia_charged = asia_charged.Load()
	metrics.kr_charged = kr_charged.Load()
	metrics.direct_asia_charged = direct_asia_charged.Load()
	metrics.relay_asia_charged = relay_asia_charged.Load()
	metrics.direct_kr_charged = direct_kr_charged.Load()
	metrics.relay_kr_charged = relay_kr_charged.Load()
	metrics.post_recovery_direct_asia_charged = post_recovery_direct_asia_charged.Load()
	metrics.post_recovery_direct_kr_charged = post_recovery_direct_kr_charged.Load()
	metrics.init_burst_kr_requests = init_burst_kr_req.Load()
	metrics.init_burst_kr_charged = init_burst_kr_charged.Load()
	metrics.init_burst_dns_fail_count = init_burst_dns_fails.Load()
	metrics.specialist_kr_requests = specialist_kr_req.Load()
	metrics.specialist_kr_charged = specialist_kr_charged.Load()
	metrics.specialist_dns_fail_count = specialist_dns_fails.Load()
	metrics.asia_429_count = asia_429.Load()
	metrics.kr_429_count = kr_429.Load()
	metrics.kr_status_probe_count = kr_status_probes.Load()
	metrics.direct_dns_fail_count = direct_dns_fails.Load()
	// 核对各主机请求数、直连/中转分拆与 init-burst 拆分账目完全闭环。
	if metrics.asia_charged+metrics.asia_429_count != metrics.asia_requests {
		t.Fatalf("scenario=%s asia accounting mismatch: req=%d charged=%d rate429=%d",
			scenario, metrics.asia_requests, metrics.asia_charged, metrics.asia_429_count)
	}
	if metrics.kr_charged+metrics.kr_429_count+metrics.kr_status_probe_count != metrics.kr_requests {
		t.Fatalf("scenario=%s kr accounting mismatch: req=%d charged=%d rate429=%d probes=%d",
			scenario, metrics.kr_requests, metrics.kr_charged, metrics.kr_429_count, metrics.kr_status_probe_count)
	}
	if metrics.direct_asia_charged+metrics.relay_asia_charged != metrics.asia_charged {
		t.Fatalf("scenario=%s asia route split mismatch: total=%d direct=%d relay=%d",
			scenario, metrics.asia_charged, metrics.direct_asia_charged, metrics.relay_asia_charged)
	}
	if metrics.direct_kr_charged+metrics.relay_kr_charged != metrics.kr_charged {
		t.Fatalf("scenario=%s kr route split mismatch: total=%d direct=%d relay=%d",
			scenario, metrics.kr_charged, metrics.direct_kr_charged, metrics.relay_kr_charged)
	}
	if metrics.init_burst_kr_charged+metrics.specialist_kr_charged != metrics.kr_charged {
		t.Fatalf("scenario=%s kr init-burst split mismatch: total=%d init_burst=%d specialist=%d",
			scenario, metrics.kr_charged, metrics.init_burst_kr_charged, metrics.specialist_kr_charged)
	}
	if metrics.init_burst_dns_fail_count+metrics.specialist_dns_fail_count != metrics.direct_dns_fail_count {
		t.Fatalf("scenario=%s dns split mismatch: total=%d init_burst=%d specialist=%d",
			scenario, metrics.direct_dns_fail_count, metrics.init_burst_dns_fail_count, metrics.specialist_dns_fail_count)
	}
	return metrics
}

func Test_r349_p1_ten_champions_three_players_simulation(t *testing.T) {
	// 默认组：共用单份 100/120s 额度（riot_shared_key_same），三种网络下均至少出来 18/30 位。
	for _, sc := range []string{"both_healthy", "direct_down_30s", "relay_only"} {
		t.Run(sc, func(t *testing.T) {
			res := run_r349_ten_champions_simulation(t, sc)
			got_shown := 30 - res.never_shown_count
			t.Logf("R350_SHARED_SIM scenario=%s shown=%d/30 avg_first_ms=%d p50_ms=%d p90_ms=%d max_ms=%d wait_over_5s=%d never_shown=%d late_4s=%d refill_try=%d refill_full3=%d total_req=%d (asia=%d kr=%d) charged(asia=%d[d=%d,r=%d] kr=%d[d=%d,r=%d] spec_kr=%d init_kr=%d) post_rec_d(asia=%d kr=%d) probes=%d rate429(asia=%d kr=%d) dns_err=%d(init=%d spec=%d)",
				res.scenario, got_shown, res.avg_first_row_ms, res.p50_first_row_ms, res.p90_first_row_ms, res.max_first_row_ms,
				res.wait_over_5s_count, res.never_shown_count, res.late_after_4s_count, res.refill_attempt_count, res.refill_filled_three_count,
				res.total_riot_requests, res.asia_requests, res.kr_requests,
				res.asia_charged, res.direct_asia_charged, res.relay_asia_charged,
				res.kr_charged, res.direct_kr_charged, res.relay_kr_charged, res.specialist_kr_charged, res.init_burst_kr_charged,
				res.post_recovery_direct_asia_charged, res.post_recovery_direct_kr_charged, res.kr_status_probe_count,
				res.asia_429_count, res.kr_429_count, res.direct_dns_fail_count, res.init_burst_dns_fail_count, res.specialist_dns_fail_count)
			if res.refill_attempt_count != 0 || res.refill_filled_three_count != 0 {
				t.Fatalf("%s 4s dwell window must not trigger 5s refill, got attempts=%d filled3=%d", sc, res.refill_attempt_count, res.refill_filled_three_count)
			}
			if got_shown < 18 || res.p50_first_row_ms > 350 {
				t.Fatalf("%s shared-quota regression: shown=%d/30 (want >=18) p50_ms=%d wait_over_5s=%d", sc, got_shown, res.p50_first_row_ms, res.wait_over_5s_count)
			}
			// 硬断言：零 429、共享单桶每主机实扣 <= 100。
			if res.asia_429_count != 0 || res.kr_429_count != 0 {
				t.Fatalf("%s shared-quota must produce zero 429, got asia_429=%d kr_429=%d", sc, res.asia_429_count, res.kr_429_count)
			}
			if res.asia_charged <= 0 || res.asia_charged > 100 || res.kr_charged <= 0 || res.kr_charged > 100 {
				t.Fatalf("%s shared single bucket per-host charged out of (0,100]: asia=%d kr=%d", sc, res.asia_charged, res.kr_charged)
			}
			switch sc {
			case "both_healthy":
				if res.direct_dns_fail_count != 0 || res.init_burst_kr_charged != 0 || res.init_burst_dns_fail_count != 0 {
					t.Fatalf("both_healthy shared expected zero dns/init-burst cost, got dns=%d init_kr=%d init_dns=%d",
						res.direct_dns_fail_count, res.init_burst_kr_charged, res.init_burst_dns_fail_count)
				}
				if res.direct_asia_charged <= 0 || res.direct_kr_charged <= 0 {
					t.Fatalf("both_healthy shared expected direct traffic on asia and kr, got d_asia=%d d_kr=%d",
						res.direct_asia_charged, res.direct_kr_charged)
				}
			case "relay_only":
				if res.direct_asia_requests != 0 || res.direct_kr_requests != 0 || res.direct_asia_charged != 0 || res.direct_kr_charged != 0 || res.direct_dns_fail_count != 0 {
					t.Fatalf("relay_only shared must have zero direct traffic, got req(d_asia=%d d_kr=%d) charged(d_asia=%d d_kr=%d) dns=%d",
						res.direct_asia_requests, res.direct_kr_requests, res.direct_asia_charged, res.direct_kr_charged, res.direct_dns_fail_count)
				}
				if res.init_burst_kr_charged != 0 || res.init_burst_dns_fail_count != 0 {
					t.Fatalf("relay_only shared expected zero init-burst cost, got init_kr=%d init_dns=%d",
						res.init_burst_kr_charged, res.init_burst_dns_fail_count)
				}
				if res.relay_asia_charged <= 0 || res.relay_kr_charged <= 0 {
					t.Fatalf("relay_only shared expected relay traffic on asia and kr, got r_asia=%d r_kr=%d",
						res.relay_asia_charged, res.relay_kr_charged)
				}
			case "direct_down_30s":
				if res.init_burst_dns_fail_count != 3 || res.init_burst_kr_charged != 3 || res.specialist_dns_fail_count <= 0 {
					t.Fatalf("direct_down_30s shared expected init_burst(dns=3,kr=3) and specialist_dns>0, got init_dns=%d init_kr=%d spec_dns=%d",
						res.init_burst_dns_fail_count, res.init_burst_kr_charged, res.specialist_dns_fail_count)
				}
				if res.relay_asia_charged <= 0 || res.relay_kr_charged <= 0 {
					t.Fatalf("direct_down_30s shared must fail over to relay during outage, got r_asia=%d r_kr=%d",
						res.relay_asia_charged, res.relay_kr_charged)
				}
				if res.post_recovery_direct_asia_charged <= 0 || res.post_recovery_direct_kr_charged <= 0 {
					t.Fatalf("direct_down_30s shared must resume direct after 30s, got probes=%d post_rec_d_asia=%d post_rec_d_kr=%d",
						res.kr_status_probe_count, res.post_recovery_direct_asia_charged, res.post_recovery_direct_kr_charged)
				}
			}
		})
	}

	// 独立组：「不同 Key」（riot_shared_key_different）各自独立额度桶。
	t.Run("different_keys", func(t *testing.T) {
		for _, sc := range []string{"both_healthy", "direct_down_30s", "relay_only"} {
			res := run_r349_ten_champions_simulation(t, sc, false)
			shown := 30 - res.never_shown_count
			t.Logf("R350_DIFF_KEYS_SIM scenario=%s shown=%d/30 avg_first_ms=%d p50_ms=%d p90_ms=%d max_ms=%d wait_over_5s=%d never_shown=%d late_4s=%d refill_try=%d refill_full3=%d total_req=%d (asia=%d kr=%d) charged(asia=%d[d=%d,r=%d] kr=%d[d=%d,r=%d] spec_kr=%d init_kr=%d) post_rec_d(asia=%d kr=%d) probes=%d rate429(asia=%d kr=%d) dns_err=%d(init=%d spec=%d)",
				res.scenario, shown, res.avg_first_row_ms, res.p50_first_row_ms, res.p90_first_row_ms, res.max_first_row_ms,
				res.wait_over_5s_count, res.never_shown_count, res.late_after_4s_count, res.refill_attempt_count, res.refill_filled_three_count,
				res.total_riot_requests, res.asia_requests, res.kr_requests,
				res.asia_charged, res.direct_asia_charged, res.relay_asia_charged,
				res.kr_charged, res.direct_kr_charged, res.relay_kr_charged, res.specialist_kr_charged, res.init_burst_kr_charged,
				res.post_recovery_direct_asia_charged, res.post_recovery_direct_kr_charged, res.kr_status_probe_count,
				res.asia_429_count, res.kr_429_count, res.direct_dns_fail_count, res.init_burst_dns_fail_count, res.specialist_dns_fail_count)
			if res.refill_attempt_count != 0 || res.refill_filled_three_count != 0 {
				t.Fatalf("%s diff-key 4s dwell window must not trigger 5s refill, got attempts=%d filled3=%d", sc, res.refill_attempt_count, res.refill_filled_three_count)
			}
			// 硬断言：零 429、每个独立额度桶每主机 <= 100。
			if res.asia_429_count != 0 || res.kr_429_count != 0 {
				t.Fatalf("%s diff-key must produce zero 429, got asia_429=%d kr_429=%d", sc, res.asia_429_count, res.kr_429_count)
			}
			if res.direct_asia_charged > 100 || res.relay_asia_charged > 100 || res.direct_kr_charged > 100 || res.relay_kr_charged > 100 {
				t.Fatalf("%s diff-key individual bucket exceeded 100: d_asia=%d r_asia=%d d_kr=%d r_kr=%d",
					sc, res.direct_asia_charged, res.relay_asia_charged, res.direct_kr_charged, res.relay_kr_charged)
			}
			switch sc {
			case "both_healthy":
				if shown < 21 || res.p50_first_row_ms > 350 {
					t.Fatalf("both_healthy diff-key regression: shown=%d/30 p50_ms=%d wait_over_5s=%d", shown, res.p50_first_row_ms, res.wait_over_5s_count)
				}
				// 独立双桶确实分开：总实扣突破单桶 100 上限且直连/中转两桶均被实际使用。
				if res.asia_charged <= 100 || res.direct_asia_charged <= 0 || res.relay_asia_charged <= 0 {
					t.Fatalf("both_healthy diff-key must prove separate dual buckets (>100 combined): total=%d d=%d r=%d",
						res.asia_charged, res.direct_asia_charged, res.relay_asia_charged)
				}
				if res.direct_dns_fail_count != 0 || res.init_burst_kr_charged != 0 || res.init_burst_dns_fail_count != 0 {
					t.Fatalf("both_healthy diff-key expected zero dns/init-burst cost, got dns=%d init_kr=%d init_dns=%d",
						res.direct_dns_fail_count, res.init_burst_kr_charged, res.init_burst_dns_fail_count)
				}
			case "direct_down_30s":
				if shown < 25 || res.never_shown_count > 5 || res.p50_first_row_ms > 350 {
					t.Fatalf("direct_down_30s diff-key regression: shown=%d/30 never_shown=%d p50_ms=%d", shown, res.never_shown_count, res.p50_first_row_ms)
				}
				if res.asia_charged <= 100 || res.direct_asia_charged <= 0 || res.relay_asia_charged <= 0 {
					t.Fatalf("direct_down_30s diff-key must prove separate dual buckets (>100 combined): total=%d d=%d r=%d",
						res.asia_charged, res.direct_asia_charged, res.relay_asia_charged)
				}
				if res.init_burst_dns_fail_count != 3 || res.init_burst_kr_charged != 3 || res.specialist_dns_fail_count <= 0 {
					t.Fatalf("direct_down_30s diff-key expected init_burst(dns=3,kr=3) and specialist_dns>0, got init_dns=%d init_kr=%d spec_dns=%d",
						res.init_burst_dns_fail_count, res.init_burst_kr_charged, res.specialist_dns_fail_count)
				}
				if res.relay_kr_charged <= 0 || res.post_recovery_direct_asia_charged <= 0 || res.post_recovery_direct_kr_charged <= 0 {
					t.Fatalf("direct_down_30s diff-key must fail over to relay then recover direct after 30s, got r_kr=%d probes=%d post_rec_d_asia=%d post_rec_d_kr=%d",
						res.relay_kr_charged, res.kr_status_probe_count, res.post_recovery_direct_asia_charged, res.post_recovery_direct_kr_charged)
				}
			case "relay_only":
				// 明确不同 Key 仅中转门槛 >= 18/30，消除旧版 shown < 12 的矛盾条件。
				if shown < 18 || res.never_shown_count > 12 {
					t.Fatalf("relay_only diff-key expected >=18/30 players shown, got shown=%d never_shown=%d",
						shown, res.never_shown_count)
				}
				if res.direct_asia_requests != 0 || res.direct_kr_requests != 0 || res.direct_asia_charged != 0 || res.direct_kr_charged != 0 || res.direct_dns_fail_count != 0 {
					t.Fatalf("relay_only diff-key must have zero direct traffic, got req(d_asia=%d d_kr=%d) charged(d_asia=%d d_kr=%d) dns=%d",
						res.direct_asia_requests, res.direct_kr_requests, res.direct_asia_charged, res.direct_kr_charged, res.direct_dns_fail_count)
				}
				if res.init_burst_kr_charged != 0 || res.init_burst_dns_fail_count != 0 {
					t.Fatalf("relay_only diff-key expected zero init-burst cost, got init_kr=%d init_dns=%d",
						res.init_burst_kr_charged, res.init_burst_dns_fail_count)
				}
				if res.relay_asia_charged <= 0 || res.relay_kr_charged <= 0 {
					t.Fatalf("relay_only diff-key expected relay traffic on asia and kr, got r_asia=%d r_kr=%d",
						res.relay_asia_charged, res.relay_kr_charged)
				}
			}
		}
	})
}

// Test_r349_p1_ten_champions_validation_guards 固化并验证旧校验盲点防护：
// 1. 模拟直连断网错误为真实 net.OpError{Op:"dial", Err:*net.DNSError}，区别于无法判定未送达的无类型 errors.New；
// 2. 纯虚拟时钟四秒可见时间窗严格拒收迟到结果（>4000ms 或晚于切走槽位）；
// 3. 重试启动严格不得等于或越过 4 秒切走边界；
// 4. 5 秒停留补齐按首条完整结果可见时刻（first_shown_sim）起算；
// 5. JSON 响应解码器严格拒绝非 200 与损坏 JSON。
func Test_r349_p1_ten_champions_validation_guards(t *testing.T) {
	// 1) 真实 DNS 失败类型 vs 旧版无类型文本错误对比
	old_untyped_err := errors.New("direct dns outage first 30s")
	var old_dns *net.DNSError
	var old_op *net.OpError
	if errors.As(old_untyped_err, &old_dns) || errors.As(old_untyped_err, &old_op) {
		t.Fatalf("old untyped error unexpectedly matched net error types: %v", old_untyped_err)
	}
	if stage := networkErrorStage(old_untyped_err); stage == "dns" {
		t.Fatalf("old untyped error unexpectedly classified as dns stage")
	}

	real_dns_err := r349_new_direct_dns_failure("asia.api.riotgames.com")
	var dns_err *net.DNSError
	var op_err *net.OpError
	if !errors.As(real_dns_err, &op_err) || op_err.Op != "dial" {
		t.Fatalf("real dns failure must wrap *net.OpError{Op:\"dial\"}, got %#v", real_dns_err)
	}
	if !errors.As(real_dns_err, &dns_err) || !dns_err.IsNotFound || dns_err.Name != "asia.api.riotgames.com" {
		t.Fatalf("real dns failure must wrap *net.DNSError{IsNotFound:true}, got %#v", real_dns_err)
	}
	if stage := networkErrorStage(real_dns_err); stage != "dns" {
		t.Fatalf("real dns failure must classify as dns stage, got %q", stage)
	}

	// 2) 纯虚拟时钟四秒可见时间窗：4000ms 内可见，4001ms / WaitSeconds=4+100ms 迟到或越过槽位边界均不得计入
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	slot_end := base.Add(4 * time.Second)
	if !r349_is_visible_within_4s(base.Add(3999*time.Millisecond), base, slot_end) {
		t.Fatal("3999ms inside 4s slot must be visible")
	}
	if !r349_is_visible_within_4s(slot_end, base, slot_end) {
		t.Fatal("exact 4000ms boundary inside 4s slot must be visible")
	}
	if r349_is_visible_within_4s(base.Add(4001*time.Millisecond), base, slot_end) {
		t.Fatal("4001ms late arrival must not be counted as visible")
	}
	if r349_is_visible_within_4s(base.Add(4100*time.Millisecond), base, slot_end) {
		t.Fatal("WaitSeconds=4 + 100ms late retry must not be counted as visible")
	}
	if r349_is_visible_within_4s(slot_end.Add(1*time.Millisecond), base, slot_end) {
		t.Fatal("arrival after slot_end_clock must not be counted as visible")
	}
	if r349_is_visible_within_4s(base.Add(-1*time.Millisecond), base, slot_end) {
		t.Fatal("timestamp before view start must not be counted as visible")
	}

	// 3) 重试边界护栏：必须严格早于切走边界（slot_end），等于或越过 4 秒槽位均拒绝重试
	if wait_d, ok := r349_can_retry_in_4s_slot(base.Add(500*time.Millisecond), base, slot_end, 3); !ok || wait_d != 3100*time.Millisecond {
		t.Fatalf("retry landing at 3600ms inside 4s slot must be allowed, got ok=%v wait=%v", ok, wait_d)
	}
	if _, ok := r349_can_retry_in_4s_slot(base.Add(900*time.Millisecond), base, slot_end, 3); ok {
		t.Fatal("retry landing exactly at 4000ms slot_end boundary must be rejected")
	}
	if _, ok := r349_can_retry_in_4s_slot(base, base, slot_end, 4); ok {
		t.Fatal("retry landing at 4100ms past 4s slot must be rejected")
	}
	if _, ok := r349_can_retry_in_4s_slot(base, base, slot_end, 0); ok {
		t.Fatal("non-positive WaitSeconds must not schedule retry")
	}

	// 4) 停留补齐到期时间必须从首显时刻起算：0ms 查看、550ms 首显，则 5550ms 才到期（5200ms 尚未到期）
	first_shown := base.Add(550 * time.Millisecond)
	due_at := r349_dwell_refill_due_at(first_shown)
	if !due_at.Equal(base.Add(5550 * time.Millisecond)) {
		t.Fatalf("dwell refill due time must be first_shown+5s (5550ms), got %v", due_at.Sub(base))
	}
	if !due_at.After(base.Add(5200 * time.Millisecond)) {
		t.Fatal("5200ms after view start (4650ms after first show) must not be due yet")
	}
	if !due_at.After(slot_end) {
		t.Fatal("5s dwell refill from first show must never fall inside a 4s slot")
	}

	// 5) JSON 解码错误与非 200 响应严格报错
	bad_status := httptest.NewRecorder()
	bad_status.WriteHeader(http.StatusInternalServerError)
	_, _ = bad_status.WriteString(`{"runes":[]}`)
	var parsed map[string]any
	if err := r349_decode_specialist_json(bad_status, &parsed); err == nil {
		t.Fatal("expected non-200 status to fail decode check")
	}
	bad_json := httptest.NewRecorder()
	bad_json.WriteHeader(http.StatusOK)
	_, _ = bad_json.WriteString(`{broken-json`)
	if err := r349_decode_specialist_json(bad_json, &parsed); err == nil {
		t.Fatal("expected malformed JSON body to fail decode check")
	}
}

// Test_r349_p1_switch_cancels_old_resumes_only_viewed_and_persists_account_puuid 验证：
// 1. 换英雄或换选手后旧目标立刻停止发新请求，切回未加载完英雄从上次位置继续不重拉；
// 2. 额度恢复时只自动续扫当前正在查看的英雄与选手，不给已离开的英雄或已切走的选手补扫；
// 3. account 查到的 PUUID 未落盘时写入现有身份磁盘缓存，已有即复用不重查；
// 4. 中转满额切直连绝不绕过 401/403/429 停用规则，且单请求最多切换一次不来回跳。
func Test_r349_p1_switch_cancels_old_resumes_only_viewed_and_persists_account_puuid(t *testing.T) {
	t.Run("account_puuid_persists_to_disk_and_reuses", func(t *testing.T) {
		_, provider, _ := r266Embedded(t)
		provider.identityDisk = newPublicBinaryCache(&localStore{root: t.TempDir()}, "riot-identities", 128, 4<<20)
		t.Cleanup(func() {
			r274Flush(t, provider.identityDisk)
			provider.closeSpecialistState()
		})

		var account_http_calls atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/accounts/by-riot-id/") {
				account_http_calls.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`{"puuid":"puuid-persist-1","gameName":"PersistOne","tagLine":"KR1"}`)), nil
			}
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		})}

		// 模拟内存中已有 accountCache 但尚未落盘：调用 accountByRiotID 应触发落盘并在清空内存缓存后直接从磁盘复用。
		ctx_ttl := withRiotAccountTTL(context.Background(), specialistAccountCacheTTL)
		ctx_ttl = context.WithValue(ctx_ttl, riotPassiveAccountLookupKey{}, true)
		pinned := riotPinnedIdentityContext(ctx_ttl)
		mem_key := riotAccountMemoryKey(pinned, "PersistOne", "KR1")
		provider.accountMu.Lock()
		provider.accountCache[mem_key] = riotAccountCacheEntry{
			account:   riotAccount{PUUID: "puuid-persist-1", GameName: "PersistOne", TagLine: "KR1"},
			expiresAt: time.Now().Add(time.Hour),
		}
		provider.accountMu.Unlock()

		acc1, err := provider.accountByRiotID(ctx_ttl, "PersistOne", "KR1")
		if err != nil || acc1.PUUID != "puuid-persist-1" {
			t.Fatalf("first lookup failed: acc=%+v err=%v", acc1, err)
		}
		r274Flush(t, provider.identityDisk)

		// 清空内存 accountCache 与 identityDisk 内存表，验证纯磁盘命中 0 网络请求。
		provider.accountMu.Lock()
		provider.accountCache = make(map[string]riotAccountCacheEntry)
		provider.accountMu.Unlock()
		provider.identityDisk.mu.Lock()
		provider.identityDisk.entries = make(map[string]championCacheEnvelope)
		provider.identityDisk.mu.Unlock()

		acc2, err := provider.accountByRiotID(ctx_ttl, "PersistOne", "KR1")
		if err != nil || acc2.PUUID != "puuid-persist-1" {
			t.Fatalf("disk reuse lookup failed: acc=%+v err=%v", acc2, err)
		}
		if got := account_http_calls.Load(); got != 0 {
			t.Fatalf("expected 0 upstream account HTTP calls after disk persistence, got %d", got)
		}
	})

	t.Run("switch_champion_stops_old_and_resumes_from_cursor_and_auto_resume_only_viewed", func(t *testing.T) {
		_, provider, _ := r266Embedded(t)
		defer provider.closeSpecialistState()

		match_time := time.Now().Add(-time.Hour).UnixMilli()
		provider.champions.mu.Lock()
		provider.champions.championMeta[101] = championMetadata{ID: 101, Slug: "xerath", NameZH: "泽拉斯"}
		provider.champions.championMeta[102] = championMetadata{ID: 102, Slug: "shyvana", NameZH: "希瓦娜"}
		provider.champions.mu.Unlock()
		provider.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "MASTER", division: "I"}
		}

		var detail_hits sync.Map // matchID -> *atomic.Int32
		detail_entered := make(chan struct{}, 4)
		block_first_scan := make(chan struct{})
		var should_block atomic.Bool
		should_block.Store(true)

		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == opggMCPHost {
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
			if req.URL.Host == opggPageHost {
				if strings.Contains(req.URL.Path, "xerath") {
					return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
						championTopPlayer{Name: "XerP0", Tagline: "KR1", Games: "100", WinRate: 58},
						championTopPlayer{Name: "XerP1", Tagline: "KR1", Games: "95", WinRate: 57},
					))
				}
				return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "ShyP0", Tagline: "KR1", Games: "110", WinRate: 59},
				))
			}
			switch {
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				if strings.Contains(req.URL.Path, "XerP0") {
					return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-x0","gameName":"XerP0","tagLine":"KR1"}`)
				}
				if strings.Contains(req.URL.Path, "XerP1") {
					return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-x1","gameName":"XerP1","tagLine":"KR1"}`)
				}
				return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-s0","gameName":"ShyP0","tagLine":"KR1"}`)
			case strings.HasSuffix(req.URL.Path, "/ids"):
				if strings.Contains(req.URL.Path, "puuid-x0") {
					return specialistTestResponse(req, http.StatusOK, `["KR_7101","KR_7102","KR_7103","KR_7104"]`)
				}
				return specialistTestResponse(req, http.StatusOK, `["KR_7201"]`)
			case strings.HasSuffix(req.URL.Path, "/timeline"):
				return specialistTestResponse(req, http.StatusOK, r334TestTimeline)
			case strings.Contains(req.URL.Path, "/matches/KR_7"):
				mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
				cnt_ptr, _ := detail_hits.LoadOrStore(mid, &atomic.Int32{})
				cnt_ptr.(*atomic.Int32).Add(1)
				if mid == "KR_7102" && should_block.Load() {
					detail_entered <- struct{}{}
					select {
					case <-block_first_scan:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				owner := "puuid-x0"
				cid := int64(101)
				if mid == "KR_7101" {
					cid = 999 // 首场非目标英雄，已完成读取；切换取消后再切回不能重拉 KR_7101！
				}
				if mid == "KR_7201" {
					owner = "puuid-s0"
					cid = 102
				}
				return specialistTestResponse(req, http.StatusOK, r337MatchBody(mid, owner, cid, 238, "mid", match_time, 1800))
			default:
				return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
			}
		})}

		test_app := r175App(t)
		test_app.riot = provider
		test_app.champions = provider.champions
		provider.champions.diag = test_app.recordDiagnostic

		// 启动英雄 101（未锁定，低额度 < 40 并发=1 使得 KR_7101 先读完，然后卡在 KR_7102 在途）。
		seedRiotAppWindow(provider, 100, 70, 120*time.Second, time.Now().Add(90*time.Second))
		req_ctx, cancel_req := context.WithCancel(context.Background())
		done_101 := make(chan struct{})
		go func() {
			defer close(done_101)
			req := httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=101&position=mid&progressive=1&complete=1&player=0&locked=0", nil).WithContext(req_ctx)
			test_app.handleGameplaySpecialistRunes(httptest.NewRecorder(), req)
		}()
		select {
		case <-detail_entered:
		case <-time.After(2 * time.Second):
			t.Fatal("KR_7102 detail did not start after KR_7101")
		}

		// 用户切到英雄 102：立即取消英雄 101 的请求，英雄 101 不能继续往后拉 KR_7103 / KR_7104。
		cancel_req()
		should_block.Store(false)
		rec_102 := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_102, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=102&position=mid&progressive=1&complete=1&player=0&locked=0", nil))
		<-done_101
		if _, hit_7103 := detail_hits.Load("KR_7103"); hit_7103 {
			t.Fatal("old champion 101 must stop immediately and not request KR_7103 after switching to 102")
		}

		// 切回之前没加载完的英雄 101：应从上次位置继续，已读完的 KR_7101 绝不重复请求！
		rec_back := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_back, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=101&position=mid&progressive=1&complete=1&player=0&locked=0", nil))
		var back_resp struct {
			Runes []gameplayRecommendationRune `json:"runes"`
		}
		_ = json.Unmarshal(rec_back.Body.Bytes(), &back_resp)
		if len(back_resp.Runes) != 1 {
			t.Fatalf("expected 1 complete row on return to champion 101 under low quota, got %d", len(back_resp.Runes))
		}
		if raw, ok := detail_hits.Load("KR_7101"); !ok || raw.(*atomic.Int32).Load() != 1 {
			t.Fatalf("KR_7101 must be read only once across cancel+return, got %v", raw)
		}
	})

	t.Run("no_bypass_429_401_403_and_max_one_switch_per_request", func(t *testing.T) {
		key_store, provider, _ := r266Embedded(t)
		defer provider.closeSpecialistState()
		var diag_mu sync.Mutex
		provider.champions.diag = func(_ map[string]any) {
			diag_mu.Lock()
			diag_mu.Unlock()
		}
		for _, sample := range []time.Duration{150 * time.Millisecond, 180 * time.Millisecond, 200 * time.Millisecond} {
			riotRelays.recordTTFB(sample)
		}
		var direct_hits atomic.Int32
		var relay_hits atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "relay.example" {
				relay_hits.Add(1)
				resp := r206RelayResponse(http.StatusTooManyRequests, []byte(`{}`))
				resp.Header.Set("Retry-After", "30")
				resp.Header.Set("X-Relay-Cooldown", "application")
				return resp, nil
			}
			direct_hits.Add(1)
			resp := r206RelayResponse(http.StatusTooManyRequests, []byte(`{}`))
			resp.Header.Set("Retry-After", "40")
			return resp, nil
		})}

		// 1) 直连收到真实 429 后改走中转，中转也返回 429：单请求最多切换一次（1 次直连 + 1 次中转），绝不弹回直连！
		var ids []string
		_ = provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/by-puuid/bounce-check/ids", nil, &ids)
		if direct_hits.Load() != 1 || relay_hits.Load() != 1 {
			t.Fatalf("expected at most 1 route switch (direct=1, relay=1), got direct=%d relay=%d", direct_hits.Load(), relay_hits.Load())
		}

		// 2) 此时中转处于 application 429 冷却，且直连也处于真实 429 冷却（或 403 拒绝）：后续请求绝不能借“中转满切直连”绕过直连 429/403！
		ctx_short := withRiotQueueLimit(context.Background(), 30*time.Millisecond)
		_ = provider.get(ctx_short, provider.clusterHost(), "/lol/match/v5/matches/by-puuid/no-bypass-429/ids", nil, &ids)
		if direct_hits.Load() != 1 {
			t.Fatalf("relay full must never bypass direct 429 cooldown: direct_hits=%d", direct_hits.Load())
		}

		key_store.mu.Lock()
		setEmbeddedRouteCooldownLocked(key_store, time.Time{}, "")
		key_store.embeddedRejected = true
		key_store.authUntil = time.Now().Add(10 * time.Minute)
		key_store.mu.Unlock()
		_ = provider.get(ctx_short, provider.clusterHost(), "/lol/match/v5/matches/by-puuid/no-bypass-403/ids", nil, &ids)
		if direct_hits.Load() != 1 {
			t.Fatalf("relay full must never bypass direct 401/403 rejection: direct_hits=%d", direct_hits.Load())
		}
	})
}
