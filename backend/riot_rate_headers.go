package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// riot_rate_window_gen_seq 为每个新建立或已轮换的限流窗口分配全局单调递增代次，
// 确保发送前失败回退只能作用于原始窗口代次，跨窗口轮换后绝不误扣新窗口。
var riot_rate_window_gen_seq atomic.Uint64

func next_riot_rate_window_gen() uint64 {
	return riot_rate_window_gen_seq.Add(1)
}

// Riot quotas are regional. Method limits additionally belong to an endpoint
// family, never to an individual PUUID or match ID.
type riotRateScopeKey struct{}
type riotRateScope struct{ host, method string }
type riotRateWindow struct {
	limit, used      int
	server_confirmed int
	generation       uint64
	reset            time.Time
}
type riot_wait_window_ref struct {
	period     time.Duration
	generation uint64
}
type riotRateBucket struct {
	windows  map[time.Duration]*riotRateWindow
	cooldown time.Time
}
type riotHostRate struct {
	app            riotRateBucket
	methods        map[string]*riotRateBucket
	appFromHeaders bool
}

func riotRequestRateScope(host, requestPath string) riotRateScope {
	method := riotDiagnosticPath(requestPath)
	if strings.HasPrefix(requestPath, "/lol/match/v5/matches/") && !strings.HasPrefix(requestPath, "/lol/match/v5/matches/by-puuid/") {
		method = "/lol/match/v5/matches/[id]"
		if strings.HasSuffix(requestPath, "/timeline") {
			method += "/timeline"
		}
	}
	return riotRateScope{host, method}
}

func parseRiotRatePairs(raw string) map[time.Duration]int {
	pairs := make(map[time.Duration]int)
	for _, part := range strings.Split(raw, ",") {
		values := strings.Split(strings.TrimSpace(part), ":")
		if len(values) != 2 {
			continue
		}
		value, e1 := strconv.Atoi(values[0])
		seconds, e2 := strconv.Atoi(values[1])
		if e1 == nil && e2 == nil && value >= 0 && seconds > 0 && seconds <= 86400 {
			pairs[time.Duration(seconds)*time.Second] = value
		}
	}
	return pairs
}

func (p *riotProvider) riotRateNow() time.Time {
	if p.limitNow != nil {
		return p.limitNow()
	}
	if p.direct_peer != nil && p.direct_peer.limitNow != nil {
		return p.direct_peer.limitNow()
	}
	if root := p.root_riot_provider(); root != nil && root != p && root.limitNow != nil {
		return root.limitNow()
	}
	return time.Now()
}

// Call under limitMu. Unknown headers retain the conservative legacy limiter.
func (p *riotProvider) scopedRiotDelay(ctx context.Context, now time.Time, consume, background bool) (time.Duration, bool) {
	delay, scoped, _, _ := p.scoped_riot_delay_with_refs(ctx, now, consume, background)
	return delay, scoped
}

// scoped_riot_delay_with_refs 在 limitMu 下计算并可选扣减窗口额度，同时返回本次实际扣减的
// app 与 method 窗口代次列表，供发送前失败时精确回退。
func (p *riotProvider) scoped_riot_delay_with_refs(ctx context.Context, now time.Time, consume, background bool) (time.Duration, bool, []riot_wait_window_ref, []riot_wait_window_ref) {
	scope, ok := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	host := p.rateHosts[scope.host]
	if !ok || host == nil {
		return 0, false, nil, nil
	}
	method_bucket := host.methods[scope.method]
	buckets := []*riotRateBucket{&host.app}
	if method_bucket != nil {
		buckets = append(buckets, method_bucket)
	}
	var delay time.Duration
	for _, bucket := range buckets {
		delay = max(delay, bucket.cooldown.Sub(now))
		for period, window := range bucket.windows {
			if window == nil {
				continue
			}
			if !now.Before(window.reset) {
				window.used = 0
				window.server_confirmed = 0
				window.generation = next_riot_rate_window_gen()
				window.reset = now.Add(period)
			} else if window.generation == 0 {
				window.generation = next_riot_rate_window_gen()
			}
			limit := window.limit
			if background && period >= time.Minute {
				limit = max(1, limit*7/10+1)
			}
			if window.used >= limit {
				delay = max(delay, window.reset.Sub(now))
			}
		}
	}
	var app_refs []riot_wait_window_ref
	var method_refs []riot_wait_window_ref
	if delay <= 0 && consume {
		for period, window := range host.app.windows {
			if window == nil {
				continue
			}
			window.used++
			app_refs = append(app_refs, riot_wait_window_ref{
				period:     period,
				generation: window.generation,
			})
		}
		if method_bucket != nil {
			for period, window := range method_bucket.windows {
				if window == nil {
					continue
				}
				window.used++
				method_refs = append(method_refs, riot_wait_window_ref{
					period:     period,
					generation: window.generation,
				})
			}
		}
	}
	return max(0, delay), true, app_refs, method_refs
}

func (p *riotProvider) beginRiotRateRequest(scope riotRateScope) {
	p.limitMu.Lock()
	if p.rateFlights == nil {
		p.rateFlights = make(map[riotRateScope]int)
	}
	p.rateFlights[scope]++
	now := p.riotRateNow()
	p.limitMu.Unlock()
	p.note_route_attempt_sent(scope.host, now)
}

func (p *riotProvider) note_route_attempt_sent(host string, now time.Time) {
	if p == nil || host == "" {
		return
	}
	root := p.root_riot_provider()
	route_label := "direct"
	if p.is_relay_instance {
		route_label = "relay"
	}
	obs_key := route_label + "|" + host
	root.shared_quota_mu.Lock()
	if root.route_rate_obs == nil {
		root.route_rate_obs = make(map[string]riot_route_rate_observation)
	}
	obs := root.route_rate_obs[obs_key]
	if !obs.window_reset.IsZero() && !now.Before(obs.window_reset) {
		obs = riot_route_rate_observation{}
	}
	obs.own_sent++
	root.route_rate_obs[obs_key] = obs
	root.shared_quota_mu.Unlock()
}

// unnote_route_attempt_sent 在请求确证未发出（发送前拨号/DNS/TLS 失败）时撤回本线路自发计数，
// 下限不低于最近一次响应头确认时的 own_sent_at_header。
func (p *riotProvider) unnote_route_attempt_sent(host string, now time.Time) {
	if p == nil || host == "" {
		return
	}
	root := p.root_riot_provider()
	route_label := "direct"
	if p.is_relay_instance {
		route_label = "relay"
	}
	obs_key := route_label + "|" + host
	root.shared_quota_mu.Lock()
	if root.route_rate_obs != nil {
		if obs, ok := root.route_rate_obs[obs_key]; ok {
			if obs.window_reset.IsZero() || now.Before(obs.window_reset) {
				if obs.own_sent > obs.own_sent_at_header {
					obs.own_sent--
					root.route_rate_obs[obs_key] = obs
				}
			}
		}
	}
	root.shared_quota_mu.Unlock()
}

func (p *riotProvider) observe_cross_route_rate_headers(host string, limits, counts map[time.Duration]int, status int, now time.Time) {
	if p == nil || host == "" {
		return
	}
	root := p.root_riot_provider()
	var chosen_period time.Duration
	var count_val, limit_val int
	for period, limit := range limits {
		if period >= time.Minute && period > chosen_period {
			chosen_period = period
			limit_val = limit
			count_val = counts[period]
		}
	}
	if chosen_period > 0 && limit_val > 0 && count_val > 0 {
		this_route := "direct"
		other_route := "relay"
		if p.is_relay_instance {
			this_route = "relay"
			other_route = "direct"
		}
		this_key := this_route + "|" + host
		other_key := other_route + "|" + host

		root.shared_quota_mu.Lock()
		if root.route_rate_obs == nil {
			root.route_rate_obs = make(map[string]riot_route_rate_observation)
		}
		if root.last_route_by_host == nil {
			root.last_route_by_host = make(map[string]string)
		}
		prev_this := root.route_rate_obs[this_key]
		if !prev_this.window_reset.IsZero() && !now.Before(prev_this.window_reset) {
			prev_this = riot_route_rate_observation{own_sent: 1}
		}
		other_obs := root.route_rate_obs[other_key]
		other_valid := other_obs.last_count > 0 && now.Before(other_obs.window_reset) && now.Sub(other_obs.observed_at) < chosen_period
		last_route := root.last_route_by_host[host]

		own_delta := max(1, prev_this.own_sent-prev_this.own_sent_at_header)
		if last_route == other_route && other_valid {
			// 切换线路后的响应头计数延续了另一条线路之前的计数（显著超出本线路自身已发增量），判定两边共用同一份 Key 额度。
			if count_val >= other_obs.last_count+1 && count_val > prev_this.last_count+own_delta {
				root.detected_shared_relay_key.Store(true)
				root.disproved_shared_relay_key.Store(false)
			} else if other_obs.last_count >= 5 && count_val <= own_delta && now.Sub(other_obs.observed_at) < 5*time.Second {
				root.disproved_shared_relay_key.Store(true)
			}
		}
		win_reset := prev_this.window_reset
		if win_reset.IsZero() || !now.Before(win_reset) {
			if root.detected_shared_relay_key.Load() && other_valid {
				win_reset = other_obs.window_reset
			} else {
				win_reset = now.Add(chosen_period)
			}
		}
		prev_this.last_count = count_val
		prev_this.last_limit = limit_val
		prev_this.own_sent_at_header = prev_this.own_sent
		prev_this.observed_at = now
		prev_this.window_reset = win_reset
		root.route_rate_obs[this_key] = prev_this
		root.last_route_by_host[host] = this_route
		root.shared_quota_mu.Unlock()
	}

	// 无论共享或独立额度模式，按「额度来源 + host」同步给同来源成员（如独立模式下同直连 Key 的 kr/jp1，或共享模式下全家族）。
	p.mirror_host_quota_to_peer(host, now)
	if p.is_relay_instance {
		if status == http.StatusTooManyRequests || (limit_val > 0 && limit_val-count_val < specialistOpponentRankMinRemaining) {
			p.direct_provider_for_platform().maybe_trigger_background_direct_probe(host)
		}
	}
}

// Incorporate server-observed usage without lowering reservations made by
// concurrent requests. A server window's phase isn't provided; waiting a whole
// period from first observation is conservative and avoids guessing its reset.
func (p *riotProvider) observeRiotRate(scope riotRateScope, header http.Header, status int) {
	p.limitMu.Lock()
	var diagnostic map[string]any
	var post_limits, post_counts map[time.Duration]int
	var post_now time.Time
	defer func() {
		p.limitMu.Unlock()
		if !post_now.IsZero() {
			p.observe_cross_route_rate_headers(scope.host, post_limits, post_counts, status, post_now)
		}
		if diagnostic != nil && p.champions != nil && p.champions.diag != nil {
			p.champions.diag(diagnostic)
		}
	}()
	if p.rateFlights != nil {
		p.rateFlights[scope] = max(0, p.rateFlights[scope]-1)
	}
	now := p.riotRateNow()
	limits := parseRiotRatePairs(header.Get("X-App-Rate-Limit"))
	for period, limit := range limits {
		if limit <= 0 {
			delete(limits, period)
		}
	}
	appFromHeaders := len(limits) > 0
	host := p.rateHosts[scope.host]
	before := riotRatePolicy(host, scope.method)
	if host == nil && (len(limits) > 0 || status == http.StatusTooManyRequests) {
		if p.rateHosts == nil {
			p.rateHosts = make(map[string]*riotHostRate)
		}
		host = &riotHostRate{methods: make(map[string]*riotRateBucket)}
		p.rateHosts[scope.host] = host
		// Header-less 429s still need a bounded regional admission budget.
		if len(limits) == 0 {
			limits = map[time.Duration]int{time.Second: 15, 2 * time.Minute: 90}
		}
	}
	if host == nil {
		return
	}
	if appFromHeaders {
		host.appFromHeaders = true
	}
	inFlight := 0
	for pending, count := range p.rateFlights {
		if pending.host == scope.host {
			inFlight += count
		}
	}
	update := func(bucket *riotRateBucket, limits, counts map[time.Duration]int, pending int) {
		if bucket.windows == nil {
			bucket.windows = make(map[time.Duration]*riotRateWindow)
		}
		for period, limit := range limits {
			if limit <= 0 {
				continue
			}
			prev_window := bucket.windows[period]
			window := prev_window
			cold_start_create := prev_window == nil
			if window == nil || !now.Before(window.reset) {
				window = &riotRateWindow{
					generation: next_riot_rate_window_gen(),
					reset:      now.Add(period),
				}
				bucket.windows[period] = window
			} else if window.generation == 0 {
				window.generation = next_riot_rate_window_gen()
			}
			window.limit = limit
			confirmed := counts[period]
			if confirmed > window.server_confirmed {
				window.server_confirmed = confirmed
			}
			// 冷启动首次建立窗口时，在途请求尚走旧式滑动窗口未预扣进新窗口，保守计入 pending；
			// 窗口已存在或刚轮换时，本窗口所有并发在途请求已在准入阶段预扣进 window.used，
			// 绝不再把服务端已计入的并发请求重复叠加 pending，也不把旧窗口挂起请求算进新窗口。
			observed := confirmed
			if cold_start_create {
				observed = confirmed + pending
			}
			window.used = max(window.used, observed)
		}
	}
	app_counts := parseRiotRatePairs(header.Get("X-App-Rate-Limit-Count"))
	post_limits, post_counts, post_now = limits, app_counts, now
	update(&host.app, limits, app_counts, inFlight)
	methodLimits := parseRiotRatePairs(header.Get("X-Method-Rate-Limit"))
	if len(methodLimits) > 0 && host.methods[scope.method] == nil {
		host.methods[scope.method] = &riotRateBucket{}
	}
	if method := host.methods[scope.method]; method != nil {
		update(method, methodLimits, parseRiotRatePairs(header.Get("X-Method-Rate-Limit-Count")), p.rateFlights[scope])
	}
	if after := riotRatePolicy(host, scope.method); after != before && (appFromHeaders || len(methodLimits) > 0) {
		diagnostic = map[string]any{"event": "riot_rate_policy", "host": scope.host, "path": scope.method, "policy": after}
	}
	if status == http.StatusTooManyRequests {
		seconds, err := strconv.Atoi(header.Get("Retry-After"))
		if err != nil || seconds <= 0 || seconds > 86400 {
			seconds = 3
		}
		bucket := &host.app
		if header.Get("X-Rate-Limit-Type") == "method" {
			if host.methods[scope.method] == nil {
				host.methods[scope.method] = &riotRateBucket{}
			}
			bucket = host.methods[scope.method]
		}
		until := now.Add(time.Duration(seconds) * time.Second)
		if until.After(bucket.cooldown) {
			bucket.cooldown = until
		}
	}
}

// Limits only, no account identifiers, credentials, or request bodies.
func riotRatePolicy(host *riotHostRate, method string) string {
	if host == nil {
		return ""
	}
	policy := map[string]map[string]int{}
	for name, bucket := range map[string]*riotRateBucket{"app": &host.app, "method": host.methods[method]} {
		if bucket == nil {
			continue
		}
		limits := map[string]int{}
		for period, window := range bucket.windows {
			limits[strconv.Itoa(int(period.Seconds()))] = window.limit
		}
		policy[name] = limits
	}
	raw, _ := json.Marshal(policy)
	return string(raw)
}

func (p *riotProvider) riotQuotaDiagnostic(ctx context.Context, seconds int) map[string]any {
	p.limitMu.Lock()
	defer p.limitMu.Unlock()
	scope, _ := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	event := map[string]any{"event": "riot_local_rate_limited", "retry_after_seconds": seconds, "host": scope.host, "path": scope.method, "upstream_429": false}
	host := p.rateHosts[scope.host]
	if host == nil {
		event["source"] = "fallback"
		return event
	}
	event["source"] = "fallback"
	if host.appFromHeaders {
		event["source"] = "response-headers"
	}
	windows := []map[string]any{}
	for name, bucket := range map[string]*riotRateBucket{"app": &host.app, "method": host.methods[scope.method]} {
		if bucket == nil {
			continue
		}
		for period, window := range bucket.windows {
			windows = append(windows, map[string]any{"scope": name, "period_seconds": int(period.Seconds()), "limit": window.limit, "reserved": window.used})
		}
	}
	event["windows"] = windows
	return event
}
