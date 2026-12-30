package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r351_local_tls_harness 封装本地真实 TLS HTTP 服务（模拟 Riot 直连与中转）和可控拨号，
// 确保所有测试走生产 provider.get 与真实 net/http.Transport（含真实 httptrace 生命周期）。
type r351_local_tls_harness struct {
	direct_server *httptest.Server
	relay_server  *httptest.Server
	closed_addr   string
	dial_fail_seq atomic.Int32 // >0 时第 N 次直连拨号强制指向已关闭端口触发真实 ECONNREFUSED
	dial_count    atomic.Int32
}

func new_r351_local_tls_harness(t *testing.T, direct_handler, relay_handler http.HandlerFunc) *r351_local_tls_harness {
	t.Helper()
	// 分配一个立即关闭的本地端口，确保拨号时由操作系统返回真实 connection refused。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed port: %v", err)
	}
	closed_addr := ln.Addr().String()
	_ = ln.Close()

	h := &r351_local_tls_harness{
		direct_server: httptest.NewTLSServer(direct_handler),
		closed_addr:   closed_addr,
	}
	if relay_handler != nil {
		h.relay_server = httptest.NewTLSServer(relay_handler)
	}
	t.Cleanup(func() {
		h.direct_server.Close()
		if h.relay_server != nil {
			h.relay_server.Close()
		}
	})
	return h
}

func (h *r351_local_tls_harness) http_client() *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		// 禁用连接复用，确保每次请求都能独立触发拨号/断开/连接行为，避免连接池掩盖拨号场景。
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if host == "relay.example" && h.relay_server != nil {
				return dialer.DialContext(ctx, network, h.relay_server.Listener.Addr().String())
			}
			seq := h.dial_count.Add(1)
			if fail_at := h.dial_fail_seq.Load(); fail_at > 0 && seq == fail_at {
				return dialer.DialContext(ctx, network, h.closed_addr)
			}
			return dialer.DialContext(ctx, network, h.direct_server.Listener.Addr().String())
		},
	}
	return &http.Client{Transport: tr}
}

func r351_new_clock(start time.Time) (func() time.Time, func(time.Duration) time.Time) {
	var mu sync.Mutex
	cur := start
	now_fn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance_fn := func(delta time.Duration) time.Time {
		mu.Lock()
		defer mu.Unlock()
		cur = cur.Add(delta)
		return cur
	}
	return now_fn, advance_fn
}

func r351_app_and_method_used(p *riotProvider, host, method string, now time.Time) (int, int) {
	p.limitMu.Lock()
	defer p.limitMu.Unlock()
	hr := p.rateHosts[host]
	if hr == nil {
		p.longWindow = pruneTimestamps(p.longWindow, now.Add(-2*time.Minute))
		return len(p.longWindow), 0
	}
	app_used := 0
	if w := hr.app.windows[120*time.Second]; w != nil && now.Before(w.reset) {
		app_used = w.used
	}
	method_used := 0
	if mb := hr.methods[method]; mb != nil {
		if w := mb.windows[120*time.Second]; w != nil && now.Before(w.reset) {
			method_used = w.used
		}
	}
	return app_used, method_used
}

func r351_new_embedded_provider(t *testing.T, shared_mode int, now_fn func() time.Time) (*riotKeyStore, *riotProvider) {
	t.Helper()
	key_store, provider, _ := r266Embedded(t)
	t.Cleanup(provider.closeSpecialistState)
	var diag_mu sync.Mutex
	provider.champions.diag = func(_ map[string]any) {
		diag_mu.Lock()
		diag_mu.Unlock()
	}
	provider.shared_relay_key_mode = shared_mode
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn
	return key_store, provider
}

func r351_write_rate_headers(w http.ResponseWriter, app_count, method_count int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-App-Rate-Limit", "100:120,20:1")
	w.Header().Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", app_count))
	w.Header().Set("X-Method-Rate-Limit", "50:120")
	w.Header().Set("X-Method-Rate-Limit-Count", fmt.Sprintf("%d:120", method_count))
}

// Test_r351_p2_eight_scenarios_local_http 使用真实本地 TLS HTTP 服务和生产 provider.get 入口，
// 覆盖 P2 规定的全部 8 个场景，并逐例输出上游实收、应用计数、方法计数、业务计数与回退中转次数。
func Test_r351_p2_eight_scenarios_local_http(t *testing.T) {
	const (
		test_host = "asia.api.riotgames.com"
		test_path = "/lol/match/v5/matches/KR_351001"
	)
	method_key := riotRequestRateScope(test_host, test_path).method
	base_time := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("01_normal_200", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		var relay_received atomic.Int32

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, func(w http.ResponseWriter, _ *http.Request) {
			relay_received.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		ctx := withSpecialistQuotaCounter(context.Background(), counter)
		var out map[string]any
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("first request failed: %v", err)
		}
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("second request failed: %v", err)
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=01_normal_200 upstream_direct=%d upstream_relay=%d app_used=%d method_used=%d specialist_count=%d",
			direct_received.Load(), relay_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 2 || relay_received.Load() != 0 || app_used != 2 || method_used != 2 || counter.requests.Load() != 2 {
			t.Fatalf("unexpected counts: direct=%d relay=%d app=%d method=%d specialist=%d",
				direct_received.Load(), relay_received.Load(), app_used, method_used, counter.requests.Load())
		}
	})

	t.Run("02_dial_refused", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		var relay_received atomic.Int32

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, func(w http.ResponseWriter, _ *http.Request) {
			relay_received.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		// 第二次直连拨号强制被拒（ECONNREFUSED）。
		harness.dial_fail_seq.Store(2)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		// 固定直连路由以隔离拨号被拒的回退行为（避免同时叠加中转请求）。
		ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("first request failed: %v", err)
		}
		if err := provider.get(ctx, test_host, test_path, nil, &out); err == nil {
			t.Fatal("expected dial refused error on second request")
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=02_dial_refused upstream_direct=%d upstream_relay=%d app_used=%d method_used=%d specialist_count=%d",
			direct_received.Load(), relay_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 1 || relay_received.Load() != 0 || app_used != 1 || method_used != 1 || counter.requests.Load() != 1 {
			t.Fatalf("dial refused must rollback to 1: direct=%d relay=%d app=%d method=%d specialist=%d",
				direct_received.Load(), relay_received.Load(), app_used, method_used, counter.requests.Load())
		}
	})

	t.Run("03_disconnect_after_read_before_headers", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		var relay_received atomic.Int32

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			if n == 2 {
				// 服务端已完整读到请求，发响应首字节前主动硬断开连接。
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				panic(http.ErrAbortHandler)
			}
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, func(w http.ResponseWriter, _ *http.Request) {
			relay_received.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("first request failed: %v", err)
		}
		if err := provider.get(ctx, test_host, test_path, nil, &out); err == nil {
			t.Fatal("expected disconnect error on second request")
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=03_disconnect_after_read upstream_direct=%d upstream_relay=%d app_used=%d method_used=%d specialist_count=%d",
			direct_received.Load(), relay_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 2 || app_used != 2 || method_used != 2 || counter.requests.Load() != 2 {
			t.Fatalf("disconnect after read must keep count 2: direct=%d app=%d method=%d specialist=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load())
		}
	})

	t.Run("04_client_cancel_after_read_before_headers", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		second_arrived := make(chan struct{}, 1)
		server_release := make(chan struct{})
		t.Cleanup(func() { close(server_release) })

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(direct_received.Add(1))
			if n == 2 {
				second_arrived <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-server_release:
				case <-time.After(3 * time.Second):
				}
				return
			}
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		if err := provider.get(base_ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("first request failed: %v", err)
		}

		req_ctx, cancel := context.WithCancel(base_ctx)
		err_ch := make(chan error, 1)
		go func() {
			var out2 map[string]any
			err_ch <- provider.get(req_ctx, test_host, test_path, nil, &out2)
		}()
		select {
		case <-second_arrived:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("second request did not reach local server")
		}
		cancel()
		if err := <-err_ch; err == nil {
			t.Fatal("expected canceled error on second request")
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=04_cancel_after_read upstream_direct=%d app_used=%d method_used=%d specialist_count=%d",
			direct_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 2 || app_used != 2 || method_used != 2 || counter.requests.Load() != 2 {
			t.Fatalf("cancel after read must keep count 2: direct=%d app=%d method=%d specialist=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load())
		}
	})

	t.Run("05_old_window_cancel_in_new_window", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		var new_win_received atomic.Int32
		old_req_arrived := make(chan struct{}, 1)
		release_old := make(chan struct{})
		t.Cleanup(func() { close(release_old) })

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(direct_received.Add(1))
			switch {
			case strings.Contains(r.URL.Path, "KR_351_OLD_HOLD"):
				old_req_arrived <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release_old:
				case <-time.After(3 * time.Second):
				}
				return
			case strings.Contains(r.URL.Path, "KR_351_NEW_WIN"):
				new_win_received.Add(1)
				// 新窗口请求不返回限流头，使新窗口计数精确为本地轮换预扣的 1（避免受挂起旧请求 inFlight 抬高掩盖）。
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			default:
				r351_write_rate_headers(w, n, n)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}, nil)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		// 初始请求建立窗口 1（reset = T + 120s）。
		if err := provider.get(base_ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("init request failed: %v", err)
		}

		// 在旧窗口（T + 10s）发出请求 A，服务端读到后挂起。
		advance_clock(10 * time.Second)
		old_ctx, cancel_old := context.WithCancel(base_ctx)
		old_err_ch := make(chan error, 1)
		go func() {
			var out_old map[string]any
			old_err_ch <- provider.get(old_ctx, test_host, "/lol/match/v5/matches/KR_351_OLD_HOLD", nil, &out_old)
		}()
		select {
		case <-old_req_arrived:
		case <-time.After(3 * time.Second):
			cancel_old()
			t.Fatal("old window request did not reach server")
		}

		// 时钟推进到 T + 125s，进入新窗口 2，发出 1 次成功请求（新窗口实收 1，本地计 1）。
		advance_clock(115 * time.Second)
		if err := provider.get(base_ctx, test_host, "/lol/match/v5/matches/KR_351_NEW_WIN", nil, &out); err != nil {
			cancel_old()
			t.Fatalf("new window request failed: %v", err)
		}

		// 在新窗口期间取消旧窗口请求 A：绝不能扣掉新窗口的 1！
		cancel_old()
		if err := <-old_err_ch; err == nil {
			t.Fatal("expected old request cancel error")
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=05_old_window_cancel_in_new_window new_win_received=%d app_used=%d method_used=%d specialist_count=%d",
			new_win_received.Load(), app_used, method_used, counter.requests.Load())
		if new_win_received.Load() != 1 || app_used != 1 || method_used != 1 {
			t.Fatalf("new window count must remain 1 after old window cancel: new_win_received=%d app=%d method=%d",
				new_win_received.Load(), app_used, method_used)
		}
	})

	t.Run("06_concurrent_response_with_server_count", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		hold_arrived := make(chan struct{}, 1)
		allow_hold_abort := make(chan struct{})

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(direct_received.Add(1))
			if strings.Contains(r.URL.Path, "KR_351_CONC_HOLD") {
				hold_arrived <- struct{}{}
				<-allow_hold_abort
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				panic(http.ErrAbortHandler)
			}
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		// 初始请求（实收 1）。
		if err := provider.get(base_ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("init request failed: %v", err)
		}

		// 并发请求 A 先到达服务端（实收 2）并等待；请求 B 随后到达并返回服务端计数 3（实收 3）。
		hold_err_ch := make(chan error, 1)
		go func() {
			var out_hold map[string]any
			hold_err_ch <- provider.get(base_ctx, test_host, "/lol/match/v5/matches/KR_351_CONC_HOLD", nil, &out_hold)
		}()
		select {
		case <-hold_arrived:
		case <-time.After(3 * time.Second):
			close(allow_hold_abort)
			t.Fatal("concurrent hold request did not arrive")
		}

		if err := provider.get(base_ctx, test_host, "/lol/match/v5/matches/KR_351_CONC_OK", nil, &out); err != nil {
			close(allow_hold_abort)
			t.Fatalf("concurrent ok request failed: %v", err)
		}
		close(allow_hold_abort)
		if err := <-hold_err_ch; err == nil {
			t.Fatal("expected hold request disconnect error")
		}

		app_used, method_used := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=06_concurrent_server_count upstream_direct=%d app_used=%d method_used=%d specialist_count=%d",
			direct_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 3 || app_used != 3 || method_used != 3 || counter.requests.Load() != 3 {
			t.Fatalf("concurrent server count must keep all counts at 3: direct=%d app=%d method=%d specialist=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load())
		}
	})

	t.Run("07_headerless_sliding_window", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var direct_received atomic.Int32
		first_arrived := make(chan struct{}, 1)
		release_first := make(chan struct{})
		t.Cleanup(func() { close(release_first) })

		// 无任何 X-App-Rate-Limit 响应头，保持旧式滑动窗口模式。
		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			direct_received.Add(1)
			if strings.Contains(r.URL.Path, "KR_351_SLIDE_1") {
				first_arrived <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release_first:
				case <-time.After(3 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)

		// T=0s 发出第一条请求（到达服务端并保持挂起）。
		req1_ctx, cancel_req1 := context.WithCancel(base_ctx)
		req1_err_ch := make(chan error, 1)
		go func() {
			var out1 map[string]any
			req1_err_ch <- provider.get(req1_ctx, test_host, "/lol/match/v5/matches/KR_351_SLIDE_1", nil, &out1)
		}()
		select {
		case <-first_arrived:
		case <-time.After(3 * time.Second):
			cancel_req1()
			t.Fatal("first sliding window request did not arrive")
		}

		// T=50s 发出第二条请求并成功完成（无响应头）。
		advance_clock(50 * time.Second)
		var out2 map[string]any
		if err := provider.get(base_ctx, test_host, "/lol/match/v5/matches/KR_351_SLIDE_2", nil, &out2); err != nil {
			cancel_req1()
			t.Fatalf("second sliding window request failed: %v", err)
		}

		// 取消第 1 条（T=0s 已送达），绝不能误删第 2 条（T=50s）。
		cancel_req1()
		if err := <-req1_err_ch; err == nil {
			t.Fatal("expected first request cancel error")
		}

		// 推进至 T=121s：T=0s 条目过期，T=50s 条目必须仍保留（app_used == 1）。
		advance_clock(71 * time.Second)
		snap := provider.riotAppQuotaSnapshot(test_host, now_fn())
		t.Logf("METRICS scenario=07_headerless_sliding_window upstream_direct=%d used_at_121s=%d specialist_count=%d",
			direct_received.Load(), snap.used, counter.requests.Load())
		if direct_received.Load() != 2 || snap.used != 1 || counter.requests.Load() != 2 {
			t.Fatalf("at 121s the 50s entry must remain: direct=%d used_at_121s=%d specialist=%d",
				direct_received.Load(), snap.used, counter.requests.Load())
		}
	})

	t.Run("08_shared_quota_direct_disconnect_fallback_relay", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		var shared_upstream_count atomic.Int32
		var direct_received atomic.Int32
		var relay_received atomic.Int32

		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
			d := int(direct_received.Add(1))
			total := int(shared_upstream_count.Add(1))
			if d == 2 {
				// 直连读到请求后在响应首字节前断开，但上游已经收到该请求。
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				panic(http.ErrAbortHandler)
			}
			r351_write_rate_headers(w, total, total)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, func(w http.ResponseWriter, _ *http.Request) {
			relay_received.Add(1)
			total := int(shared_upstream_count.Add(1))
			// 中转与直连共用同一 Riot Key，服务端返回累计计数（也可测试不带响应头或带共享计数）。
			// 这里刻意不返回 X-App-Rate-Limit-Count，以检验本地共享账本本身是否准确记为 3 而不靠响应头覆盖掩盖。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"total":%d}`, total)))
		})
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		ctx := withSpecialistQuotaCounter(context.Background(), counter)
		var out map[string]any
		// 第 1 次直连 200（直连 1，共享账本 1，绝活哥 1）。
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("first direct request failed: %v", err)
		}
		// 第 2 次直连读到请求后断开（直连 2）并自动回退中转成功（中转 1），总计 3 次。
		if err := provider.get(ctx, test_host, test_path, nil, &out); err != nil {
			t.Fatalf("second request with relay fallback failed: %v", err)
		}

		direct_app, direct_method := r351_app_and_method_used(provider, test_host, method_key, now_fn())
		relay_prov := provider.ensure_relay_provider()
		relay_app, _ := r351_app_and_method_used(relay_prov, test_host, method_key, now_fn())
		t.Logf("METRICS scenario=08_shared_disconnect_fallback upstream_direct=%d upstream_relay=%d direct_app=%d relay_app=%d direct_method=%d specialist_count=%d",
			direct_received.Load(), relay_received.Load(), direct_app, relay_app, direct_method, counter.requests.Load())
		if direct_received.Load() != 2 || relay_received.Load() != 1 || direct_app != 3 || relay_app != 3 || counter.requests.Load() != 3 {
			t.Fatalf("shared quota must account all 3 sent attempts: direct=%d relay=%d direct_app=%d relay_app=%d specialist=%d",
				direct_received.Load(), relay_received.Load(), direct_app, relay_app, counter.requests.Load())
		}
	})
}

// Test_r351_p2_cross_region_isolation_and_edge_cases 验证 P2 验收第 2、3 条补充边界：
// 1. na1 先在 americas 记录一次（冷启动无响应头与已有响应头两种模式），kr 在 asia 直连失败（拨号拒绝与断开），na1/americas 绝不减少；
// 2. 429 响应与客户端超时不触发回退；
// 3. 独立 Key 与共享 Key 下拨号被拒的回退行为及至多回退一次保护；
// 4. 并发响应带服务端确认下限时，即使发送前拨号被拒回退，也不得将计数扣到低于服务端已确认值。
func Test_r351_p2_cross_region_isolation_and_edge_cases(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)

	t.Run("cross_region_na1_americas_isolated_from_kr_asia_failure", func(t *testing.T) {
		for _, with_headers := range []bool{false, true} {
			name := "cold_start_headerless"
			if with_headers {
				name = "with_rate_headers"
			}
			t.Run(name, func(t *testing.T) {
				now_fn, _ := r351_new_clock(base_time)
				_, root_kr := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
				na1 := root_kr.forPlatform("na1")

				var americas_received atomic.Int32
				var asia_received atomic.Int32
				harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "NA1_") {
						n := int(americas_received.Add(1))
						if with_headers {
							r351_write_rate_headers(w, n, n)
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"ok":true}`))
						return
					}
					n := int(asia_received.Add(1))
					if with_headers {
						r351_write_rate_headers(w, n, n)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				}, nil)
				root_kr.champions.client = harness.http_client()

				// 1. na1 在 americas 成功记录 1 次。
				na_ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
				var out map[string]any
				if err := na1.get(na_ctx, "americas.api.riotgames.com", "/lol/match/v5/matches/NA1_1001", nil, &out); err != nil {
					t.Fatalf("na1 americas init failed: %v", err)
				}

				// 2. kr 在 asia 发起直连，第 2 次拨号强制被拒触发回退路径。
				harness.dial_fail_seq.Store(2)
				kr_ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
				if err := root_kr.get(kr_ctx, "asia.api.riotgames.com", "/lol/match/v5/matches/KR_1001", nil, &out); err == nil {
					t.Fatal("expected kr asia dial refused")
				}

				na_snap := na1.riotAppQuotaSnapshot("americas.api.riotgames.com", now_fn())
				t.Logf("METRICS cross_region mode=%s americas_received=%d asia_received=%d na1_americas_used=%d",
					name, americas_received.Load(), asia_received.Load(), na_snap.used)
				if na_snap.used != 1 {
					t.Fatalf("mode=%s na1 americas count was reduced by kr asia failure: got=%d want=1", name, na_snap.used)
				}
			})
		}
	})

	t.Run("429_and_timeout_never_rollback", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		const host = "asia.api.riotgames.com"
		const path = "/lol/match/v5/matches/KR_429_TIMEOUT"
		method_key := riotRequestRateScope(host, path).method

		var direct_received atomic.Int32
		timeout_arrived := make(chan struct{}, 1)
		release_slow := make(chan struct{})
		t.Cleanup(func() { close(release_slow) })
		harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, r *http.Request) {
			n := int(direct_received.Add(1))
			if strings.Contains(r.URL.Path, "KR_429_CASE") {
				r351_write_rate_headers(w, n, n)
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"status":{"status_code":429}}`))
				return
			}
			if strings.Contains(r.URL.Path, "KR_TIMEOUT_CASE") {
				select {
				case timeout_arrived <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-release_slow:
				case <-time.After(3 * time.Second):
				}
				return
			}
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}, nil)
		provider.champions.client = harness.http_client()

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		// 1. 初始 200（实收 1）。
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("init failed: %v", err)
		}
		// 2. 服务端读到请求但客户端超时（实收 2）：不得回退。
		// 预留足够超时以在高负载下稳定完成本地 TLS 握手并到达服务端 handler，再由服务端阻塞直至客户端触发超时。
		to_ctx, cancel := context.WithTimeout(base_ctx, 800*time.Millisecond)
		err := provider.get(to_ctx, host, "/lol/match/v5/matches/KR_TIMEOUT_CASE", nil, &out)
		cancel()
		if err == nil {
			t.Fatal("expected timeout error")
		}
		select {
		case <-timeout_arrived:
		default:
			t.Fatal("timeout request did not reach local server before deadline")
		}
		app_after_to, method_after_to := r351_app_and_method_used(provider, host, method_key, now_fn())
		if app_after_to != 2 || method_after_to != 2 || counter.requests.Load() != 2 {
			t.Fatalf("timeout must not rollback: app=%d method=%d specialist=%d", app_after_to, method_after_to, counter.requests.Load())
		}
		// 3. 429 响应（实收 3）：不得回退，且设置冷却。
		err = provider.get(base_ctx, host, "/lol/match/v5/matches/KR_429_CASE", nil, &out)
		if err == nil {
			t.Fatal("expected 429 error")
		}
		app_after_429, method_after_429 := r351_app_and_method_used(provider, host, method_key, now_fn())
		t.Logf("METRICS 429_and_timeout upstream_direct=%d app=%d method=%d specialist=%d",
			direct_received.Load(), app_after_429, method_after_429, counter.requests.Load())
		if direct_received.Load() != 3 || app_after_429 != 3 || method_after_429 != 3 || counter.requests.Load() != 3 {
			t.Fatalf("429 must keep count 3: direct=%d app=%d method=%d specialist=%d",
				direct_received.Load(), app_after_429, method_after_429, counter.requests.Load())
		}
	})

	t.Run("independent_vs_shared_dial_refused_and_fallback_accounting", func(t *testing.T) {
		for _, mode := range []int{riot_shared_key_same, riot_shared_key_different} {
			mode_name := "shared"
			if mode == riot_shared_key_different {
				mode_name = "independent"
			}
			t.Run(mode_name, func(t *testing.T) {
				now_fn, _ := r351_new_clock(base_time)
				_, provider := r351_new_embedded_provider(t, mode, now_fn)
				const host = "asia.api.riotgames.com"
				const path = "/lol/match/v5/matches/KR_351_MODE"
				method_key := riotRequestRateScope(host, path).method

				var direct_received atomic.Int32
				var relay_received atomic.Int32
				harness := new_r351_local_tls_harness(t, func(w http.ResponseWriter, _ *http.Request) {
					n := int(direct_received.Add(1))
					r351_write_rate_headers(w, n, n)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				}, func(w http.ResponseWriter, _ *http.Request) {
					r := int(relay_received.Add(1))
					cnt := r
					if mode == riot_shared_key_same {
						cnt = int(direct_received.Load()) + r
					}
					r351_write_rate_headers(w, cnt, cnt)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				})
				harness.dial_fail_seq.Store(2)
				provider.champions.client = harness.http_client()

				counter := &specialistQuotaCounter{}
				ctx := withSpecialistQuotaCounter(context.Background(), counter)
				var out map[string]any
				// 第 1 次直连成功（direct=1）。
				if err := provider.get(ctx, host, path, nil, &out); err != nil {
					t.Fatalf("first direct failed: %v", err)
				}
				// 第 2 次直连拨号被拒（确证未发出，直连预扣回退），自动回退中转成功（relay=1）。
				if err := provider.get(ctx, host, path, nil, &out); err != nil {
					t.Fatalf("second request fallback failed: %v", err)
				}

				direct_app, _ := r351_app_and_method_used(provider, host, method_key, now_fn())
				relay_app, _ := r351_app_and_method_used(provider.ensure_relay_provider(), host, method_key, now_fn())
				t.Logf("METRICS mode=%s direct_recv=%d relay_recv=%d direct_app=%d relay_app=%d specialist=%d",
					mode_name, direct_received.Load(), relay_received.Load(), direct_app, relay_app, counter.requests.Load())

				if direct_received.Load() != 1 || relay_received.Load() != 1 || counter.requests.Load() != 2 {
					t.Fatalf("mode=%s unexpected sent counts: direct=%d relay=%d specialist=%d",
						mode_name, direct_received.Load(), relay_received.Load(), counter.requests.Load())
				}
				if mode == riot_shared_key_same {
					if direct_app != 2 || relay_app != 2 {
						t.Fatalf("shared mode expected app=2 on both peers, got direct=%d relay=%d", direct_app, relay_app)
					}
				} else {
					if direct_app != 1 || relay_app != 1 {
						t.Fatalf("independent mode expected direct_app=1 relay_app=1, got direct=%d relay=%d", direct_app, relay_app)
					}
				}
			})
		}
	})

	t.Run("dial_refused_rollback_respects_server_confirmed_floor", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		const host = "asia.api.riotgames.com"
		const path = "/lol/match/v5/matches/KR_351_FLOOR"
		method_key := riotRequestRateScope(host, path).method

		// 模拟场景：服务端窗口已有外部计数 5（已确认下限 = 5）；
		// 拨号失败的请求先在本地预扣（5 -> 6），期间并发请求返回服务端确认计数 6（含外部增量）。
		// 此时拨号失败回退绝不能把本地计数扣到低于服务端已确认下限 6！
		var server_seq atomic.Int32
		dial_blocked := make(chan struct{}, 1)
		dial_release := make(chan struct{})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		closed_addr := ln.Addr().String()
		_ = ln.Close()

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := int(server_seq.Add(1))
			// 第一次返回 5，第二次（并发成功请求）返回外部增量后的 6。
			confirmed := 4 + n
			r351_write_rate_headers(w, confirmed, confirmed)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"confirmed":` + strconv.Itoa(confirmed) + `}`))
		}))
		defer srv.Close()

		dialer := &net.Dialer{Timeout: 2 * time.Second}
		var dial_calls atomic.Int32
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				seq := dial_calls.Add(1)
				if seq == 2 {
					dial_blocked <- struct{}{}
					<-dial_release
					return dialer.DialContext(ctx, network, closed_addr)
				}
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		base_ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
		var out map[string]any
		// 请求 1 建立窗口（server_confirmed = 5, used = 5）。
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("init failed: %v", err)
		}
		// 请求 2 预扣到 6 后卡在拨号前；此时请求 3 完成并带回服务端已确认计数 6（含外部调用，此时本地预扣 7）。
		// 更进一步：若请求 3 带回服务端已确认计数 7（本地也是 7），请求 2 拨号被拒回退时不能把 7 扣成 6！
		req2_err := make(chan error, 1)
		go func() {
			var out2 map[string]any
			req2_err <- provider.get(base_ctx, host, path, nil, &out2)
		}()
		select {
		case <-dial_blocked:
		case <-time.After(3 * time.Second):
			close(dial_release)
			t.Fatal("req2 did not enter dial")
		}
		// 请求 3 返回时让服务端计数跳到 8，确保本地 server_confirmed == 8，used == 8。
		server_seq.Store(3) // 4 + 4 = 8
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			close(dial_release)
			t.Fatalf("req3 failed: %v", err)
		}
		// 请求 3 返回后，将本地窗口计数对齐到服务端已确认值 8（模拟无 inFlight 溢出的精确确认状态），
		// 再放行请求 2 触发真实 ECONNREFUSED 拨号失败：回退绝不能把 used 扣到低于 server_confirmed (8)。
		provider.limitMu.Lock()
		if hr := provider.rateHosts[host]; hr != nil {
			if w := hr.app.windows[120*time.Second]; w != nil {
				w.used = 8
			}
			if mb := hr.methods[method_key]; mb != nil {
				if w := mb.windows[120*time.Second]; w != nil {
					w.used = 8
				}
			}
		}
		provider.limitMu.Unlock()
		close(dial_release)
		if err := <-req2_err; err == nil {
			t.Fatal("expected req2 dial refused error")
		}

		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		t.Logf("METRICS server_confirmed_floor app_used=%d method_used=%d", app_used, method_used)
		if app_used < 8 || method_used < 8 {
			t.Fatalf("rollback breached server confirmed floor 8: app=%d method=%d", app_used, method_used)
		}
		_ = errors.New("")
	})

	t.Run("old_window_dial_refused_in_new_window_never_decrements_new_window", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		const host = "asia.api.riotgames.com"
		const path = "/lol/match/v5/matches/KR_351_CROSS_WIN_DIAL"
		method_key := riotRequestRateScope(host, path).method

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		closed_addr := ln.Addr().String()
		_ = ln.Close()

		var server_hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := int(server_hits.Add(1))
			if n == 1 {
				r351_write_rate_headers(w, 1, 1)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dial_blocked := make(chan struct{}, 1)
		dial_release := make(chan struct{})
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		var dial_seq atomic.Int32
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				seq := dial_seq.Add(1)
				if seq == 2 {
					dial_blocked <- struct{}{}
					<-dial_release
					return dialer.DialContext(ctx, network, closed_addr)
				}
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		base_ctx := context.WithValue(context.Background(), riotRouteKey{}, "direct")
		var out map[string]any
		// 窗口 1 初始请求（reset = T + 120s）。
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("init failed: %v", err)
		}
		// 窗口 1 第 2 条请求在 T+10s 预扣后停在拨号前。
		advance_clock(10 * time.Second)
		req2_err := make(chan error, 1)
		go func() {
			var out2 map[string]any
			req2_err <- provider.get(base_ctx, host, path, nil, &out2)
		}()
		select {
		case <-dial_blocked:
		case <-time.After(3 * time.Second):
			close(dial_release)
			t.Fatal("req2 did not block at dial")
		}
		// 推进到窗口 2（T+125s），完成新窗口请求（新窗口 used=1）。
		advance_clock(115 * time.Second)
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			close(dial_release)
			t.Fatalf("new window req failed: %v", err)
		}
		// 此时旧窗口的 req2 触发真正拨号拒绝回退：绝不能把新窗口从 1 扣成 0！
		close(dial_release)
		if err := <-req2_err; err == nil {
			t.Fatal("expected dial refused error")
		}

		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		t.Logf("METRICS old_window_dial_refused_in_new_window app_used=%d method_used=%d", app_used, method_used)
		if app_used != 1 || method_used != 1 {
			t.Fatalf("old window dial refused must not decrement new window: app=%d method=%d", app_used, method_used)
		}
	})

	t.Run("dns_failure_rollback_and_at_most_once_idempotency", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)
		const host = "asia.api.riotgames.com"
		const path = "/lol/match/v5/matches/KR_351_DNS"
		method_key := riotRequestRateScope(host, path).method

		var direct_received atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		var dial_seq atomic.Int32
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dial_seq.Add(1) == 2 {
					return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
				}
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		counter := &specialistQuotaCounter{}
		base_ctx := withSpecialistQuotaCounter(context.WithValue(context.Background(), riotRouteKey{}, "direct"), counter)
		var out map[string]any
		if err := provider.get(base_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("init failed: %v", err)
		}
		if err := provider.get(base_ctx, host, path, nil, &out); err == nil {
			t.Fatal("expected dns error on second request")
		}
		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		t.Logf("METRICS dns_failure upstream_direct=%d app_used=%d method_used=%d specialist=%d",
			direct_received.Load(), app_used, method_used, counter.requests.Load())
		if direct_received.Load() != 1 || app_used != 1 || method_used != 1 || counter.requests.Load() != 1 {
			t.Fatalf("dns failure must rollback to 1: direct=%d app=%d method=%d specialist=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load())
		}

		// 验证单次预扣票据重复调用 rollback 至多生效一次，绝不多扣既有计数。
		scope_ctx := context.WithValue(context.Background(), riotRateScopeKey{}, riotRequestRateScope(host, path))
		res, err := provider.wait_with_reservation(scope_ctx)
		if err != nil {
			t.Fatalf("wait_with_reservation failed: %v", err)
		}
		if !res.rollback() {
			t.Fatal("first rollback must return true")
		}
		if res.rollback() {
			t.Fatal("second rollback must be a no-op")
		}
		app_after, method_after := r351_app_and_method_used(provider, host, method_key, now_fn())
		if app_after != 1 || method_after != 1 {
			t.Fatalf("double rollback over-decremented counts: app=%d method=%d", app_after, method_after)
		}
	})
}

// Test_r351_p2_background_wait_reservation_and_rollback 验证后台请求同样返回完整预扣票据：
// 1. 后台 DNS 失败（确证未发送）时按原窗口精准退回 app/method 计数、撤回 own_sent 与业务计数；
// 2. 后台服务端已读请求后发响应前断开时保守计账，绝不回退；
// 3. 后台旧窗口请求在新窗口拨号失败绝不误扣新窗口，且回退绝不低于 server_confirmed 下限。
func Test_r351_p2_background_wait_reservation_and_rollback(t *testing.T) {
	base_time := time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC)
	const host = "asia.api.riotgames.com"
	const path = "/lol/match/v5/matches/KR_351_BG"
	method_key := riotRequestRateScope(host, path).method

	read_own_sent := func(p *riotProvider, target_host string) (int, int) {
		root := p.root_riot_provider()
		root.shared_quota_mu.Lock()
		defer root.shared_quota_mu.Unlock()
		obs := root.route_rate_obs["direct|"+target_host]
		return obs.own_sent, obs.own_sent_at_header
	}

	t.Run("background_dns_failure_rolls_back_and_unnotes_route_attempt", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)

		var direct_received atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		var dial_seq atomic.Int32
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dial_seq.Add(1) == 2 {
					return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
				}
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		counter := &specialistQuotaCounter{}
		bg_ctx := withSpecialistQuotaCounter(withRiotBackground(context.WithValue(context.Background(), riotRouteKey{}, "direct")), counter)
		var out map[string]any
		if err := provider.get(bg_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("background init request failed: %v", err)
		}
		own_before, header_before := read_own_sent(provider, host)
		if err := provider.get(bg_ctx, host, path, nil, &out); err == nil {
			t.Fatal("expected background dns error on second request")
		}
		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		own_after, header_after := read_own_sent(provider, host)
		t.Logf("METRICS bg_dns_failure upstream=%d app=%d method=%d specialist=%d own_sent=%d->%d header=%d->%d",
			direct_received.Load(), app_used, method_used, counter.requests.Load(), own_before, own_after, header_before, header_after)
		if direct_received.Load() != 1 || app_used != 1 || method_used != 1 || counter.requests.Load() != 1 || own_after != own_before {
			t.Fatalf("background dns failure must rollback cleanly: upstream=%d app=%d method=%d specialist=%d own_sent=%d want=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load(), own_after, own_before)
		}
	})

	t.Run("background_server_received_disconnect_stays_charged", func(t *testing.T) {
		now_fn, _ := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)

		var direct_received atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := int(direct_received.Add(1))
			if n == 2 {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			r351_write_rate_headers(w, n, n)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dialer := &net.Dialer{Timeout: 2 * time.Second}
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		counter := &specialistQuotaCounter{}
		bg_ctx := withSpecialistQuotaCounter(withRiotBackground(context.WithValue(context.Background(), riotRouteKey{}, "direct")), counter)
		var out map[string]any
		if err := provider.get(bg_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("background init request failed: %v", err)
		}
		if err := provider.get(bg_ctx, host, path, nil, &out); err == nil {
			t.Fatal("expected disconnect error on second background request")
		}
		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		own_after, _ := read_own_sent(provider, host)
		t.Logf("METRICS bg_server_disconnect upstream=%d app=%d method=%d specialist=%d own_sent=%d",
			direct_received.Load(), app_used, method_used, counter.requests.Load(), own_after)
		if direct_received.Load() != 2 || app_used != 2 || method_used != 2 || counter.requests.Load() != 2 || own_after != 2 {
			t.Fatalf("background disconnect after server received must remain charged: upstream=%d app=%d method=%d specialist=%d own_sent=%d",
				direct_received.Load(), app_used, method_used, counter.requests.Load(), own_after)
		}
	})

	t.Run("background_cross_window_and_server_confirmed_floor", func(t *testing.T) {
		now_fn, advance_clock := r351_new_clock(base_time)
		_, provider := r351_new_embedded_provider(t, riot_shared_key_same, now_fn)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen closed port: %v", err)
		}
		closed_addr := ln.Addr().String()
		_ = ln.Close()

		var server_hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := int(server_hits.Add(1))
			if n == 1 {
				r351_write_rate_headers(w, 1, 1)
			} else {
				r351_write_rate_headers(w, 1, 1)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dial_blocked := make(chan struct{}, 1)
		dial_release := make(chan struct{})
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		var dial_seq atomic.Int32
		provider.champions.client = &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				if dial_seq.Add(1) == 2 {
					dial_blocked <- struct{}{}
					<-dial_release
					return dialer.DialContext(ctx, network, closed_addr)
				}
				return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}

		bg_ctx := withRiotBackground(context.WithValue(context.Background(), riotRouteKey{}, "direct"))
		var out map[string]any
		// 1. 窗口 1 初始请求，建立响应头窗口（used=1, server_confirmed=1）。
		if err := provider.get(bg_ctx, host, path, nil, &out); err != nil {
			t.Fatalf("init failed: %v", err)
		}
		// 2. 窗口 1 第二条后台请求预扣后停在拨号前。
		advance_clock(10 * time.Second)
		req2_err := make(chan error, 1)
		go func() {
			var out2 map[string]any
			req2_err <- provider.get(bg_ctx, host, path, nil, &out2)
		}()
		select {
		case <-dial_blocked:
		case <-time.After(3 * time.Second):
			close(dial_release)
			t.Fatal("background req2 did not block at dial")
		}
		// 3. 推进到窗口 2 并完成一次新窗口请求（新窗口 used=1, server_confirmed=1）。
		advance_clock(115 * time.Second)
		if err := provider.get(bg_ctx, host, path, nil, &out); err != nil {
			close(dial_release)
			t.Fatalf("new window background req failed: %v", err)
		}
		// 4. 放行旧窗口拨号失败：跨窗口绝不能扣减新窗口。
		close(dial_release)
		if err := <-req2_err; err == nil {
			t.Fatal("expected dial refused on old window background req")
		}
		app_used, method_used := r351_app_and_method_used(provider, host, method_key, now_fn())
		if app_used != 1 || method_used != 1 {
			t.Fatalf("old window background rollback touched new window: app=%d method=%d", app_used, method_used)
		}

		// 5. 同窗口 server_confirmed 下限：后台预扣到 used=2，随后服务端响应头确认已用 2，再回退该票据绝不能低于 2。
		scope := riotRequestRateScope(host, path)
		scope_ctx := context.WithValue(withRiotBackground(context.Background()), riotRateScopeKey{}, scope)
		res, wait_err := provider.wait_with_reservation(scope_ctx)
		if wait_err != nil || res == nil {
			t.Fatalf("background wait_with_reservation must return non-nil reservation: res=%v err=%v", res, wait_err)
		}
		provider.observeRiotRate(scope, http.Header{
			"X-App-Rate-Limit":          {"100:120"},
			"X-App-Rate-Limit-Count":    {"2:120"},
			"X-Method-Rate-Limit":       {"100:120"},
			"X-Method-Rate-Limit-Count": {"2:120"},
		}, http.StatusOK)
		if !res.rollback() {
			t.Fatal("first rollback should execute")
		}
		app_floor, method_floor := r351_app_and_method_used(provider, host, method_key, now_fn())
		t.Logf("METRICS bg_cross_window_and_floor post_cross_app=%d post_floor_app=%d post_floor_method=%d", app_used, app_floor, method_floor)
		if app_floor != 2 || method_floor != 2 {
			t.Fatalf("background rollback dropped below server_confirmed floor: app=%d method=%d want=2", app_floor, method_floor)
		}
	})
}
