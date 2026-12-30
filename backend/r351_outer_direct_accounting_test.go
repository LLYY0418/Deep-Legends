package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// new_r351_outer_accounting_fixture 构造离线的非固定 embedded 路由测试夹具，使用可控模拟时钟与合成传输层。
func new_r351_outer_accounting_fixture(t *testing.T) (*riotKeyStore, *riotProvider, func() time.Time, func(time.Duration)) {
	t.Helper()
	key_store, provider, _ := r266Embedded(t)
	defer func() {
		// 仅确保初始化阶段不留脏状态；完整清理交给调用方或 t.Cleanup。
	}()
	t.Cleanup(func() {
		provider.closeSpecialistState()
	})
	provider.shared_relay_key_mode = riot_shared_key_different

	var clock_mu sync.Mutex
	cur_clock := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_clock
	}
	advance_clock := func(delta time.Duration) {
		clock_mu.Lock()
		cur_clock = cur_clock.Add(delta)
		clock_mu.Unlock()
	}
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn
	riotRelays.mu.Lock()
	riotRelays.lastSuccess = cur_clock
	riotRelays.mu.Unlock()
	for _, sample := range []time.Duration{100 * time.Millisecond, 120 * time.Millisecond, 140 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}
	_ = provider.ensure_relay_provider()
	return key_store, provider, now_fn, advance_clock
}

// trip_r351_direct_failures 经真实 provider.get 路径制造 count 次独立直连失败（每次回退中转成功），
// 返回前核对 networkFailures 精确等于 count。
func trip_r351_direct_failures(t *testing.T, key_store *riotKeyStore, provider *riotProvider, now_fn func() time.Time, count int) {
	t.Helper()
	for i := 1; i <= count; i++ {
		var out map[string]any
		err := provider.get(context.Background(), provider.clusterHost(), fmt.Sprintf("/lol/match/v5/matches/KR_PREFAIL_%d", i), nil, &out)
		if err != nil {
			t.Fatalf("预置第 %d 次直连失败回退中转失败: %v", i, err)
		}
	}
	key_store.mu.Lock()
	got_nf := key_store.networkFailures
	cooling, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if got_nf != count {
		t.Fatalf("预置失败后期望 networkFailures=%d，实际=%d (cooling=%v)", count, got_nf, cooling)
	}
}

// Test_r351_outer_direct_accounting_identity_resolve_relay_keeps_circuit 验证：
// 连续 2 次独立直连失败后，第 3 次经非固定 embedded 路径触发身份解析直连失败并转中转成功（含 200 与 404），
// 外层不得把已转中转的成功/404 误记为直连恢复而清零熔断，且后续请求保持熔断直接走中转。
func Test_r351_outer_direct_accounting_identity_resolve_relay_keeps_circuit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		relay_notfound bool
	}{
		{name: "relay_200_keeps_circuit", relay_notfound: false},
		{name: "relay_404_keeps_circuit", relay_notfound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

			var direct_hits atomic.Int32
			var relay_account_hits atomic.Int32
			var relay_entries_hits atomic.Int32
			var direct_after_trip atomic.Int32
			var after_trip_phase atomic.Bool

			provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
				is_relay := req.URL.Host == "relay.example"
				if !is_relay {
					direct_hits.Add(1)
					if after_trip_phase.Load() {
						direct_after_trip.Add(1)
					}
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				}
				switch {
				case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
					return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
				case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
					relay_account_hits.Add(1)
					return r206RelayResponse(http.StatusOK, []byte(`{"puuid":"relay-puuid-r351","gameName":"SynthR351","tagLine":"KR1"}`)), nil
				case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
					relay_entries_hits.Add(1)
					if tc.relay_notfound {
						return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
					}
					return r206RelayResponse(http.StatusOK, []byte(`[{"queueType":"RANKED_SOLO_5x5","tier":"MASTER","rank":"I"}]`)), nil
				default:
					return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
				}
			})}

			trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

			// 构造 scope 不匹配的身份上下文，强制 getScopedPUUID 走 accountByRiotID 重解析。
			ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
				name:  "SynthR351",
				tag:   "KR1",
				puuid: "stale-relay-puuid",
				scope: "relay",
			})
			var entries []riotLeagueEntry
			err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/stale-relay-puuid", nil, &entries)
			if tc.relay_notfound {
				if !errors.Is(err, errRiotNotFound) {
					t.Fatalf("期望原样返回 errRiotNotFound，实际=%v", err)
				}
			} else if err != nil {
				t.Fatalf("期望中转成功返回 nil，实际=%v", err)
			}

			key_store.mu.Lock()
			nf := key_store.networkFailures
			cooling, reason, rem := embeddedRouteCooldownLocked(key_store, now_fn())
			key_store.mu.Unlock()
			if nf != 3 || !cooling || reason != riotRouteReasonNetwork || rem != 30*time.Second {
				t.Fatalf("身份解析直连失败转中转后应保持 30s 熔断且不清零，实际 nf=%d cooling=%v reason=%s rem=%v",
					nf, cooling, reason, rem)
			}
			if relay_account_hits.Load() != 1 || relay_entries_hits.Load() != 1 {
				t.Fatalf("中转请求计数异常: account=%d entries=%d", relay_account_hits.Load(), relay_entries_hits.Load())
			}

			// 后续新请求必须因保持熔断直接走中转，不得再次尝试直连。
			after_trip_phase.Store(true)
			var follow_out map[string]any
			if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_AFTER_TRIP", nil, &follow_out); err != nil {
				t.Fatalf("熔断保持期间后续请求走中转失败: %v", err)
			}
			if direct_after_trip.Load() != 0 {
				t.Fatalf("熔断保持期间不应再尝试直连，实际 direct_after_trip=%d", direct_after_trip.Load())
			}
		})
	}
}

// Test_r351_outer_direct_accounting_relay_failure_no_duplicate 验证：
// 1. 身份解析直连失败转中转成功后，实际中转请求失败时，外层不得重复记直连失败，也不得再次 relayFallback；
// 2. 身份解析阶段直连与中转双双失败时，外层原样返回错误，不得重复记直连失败或再发 by-puuid 中转请求。
func Test_r351_outer_direct_accounting_relay_failure_no_duplicate(t *testing.T) {
	t.Run("relay_after_identity_fail_no_duplicate", func(t *testing.T) {
		key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

		var relay_entries_hits atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			is_relay := req.URL.Host == "relay.example"
			if !is_relay {
				return nil, r349_new_direct_dns_failure(req.URL.Hostname())
			}
			switch {
			case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				return r206RelayResponse(http.StatusOK, []byte(`{"puuid":"relay-puuid-fail","gameName":"SynthFail","tagLine":"KR1"}`)), nil
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
				relay_entries_hits.Add(1)
				return nil, errors.New("synthetic relay transport down")
			default:
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			}
		})}

		trip_r351_direct_failures(t, key_store, provider, now_fn, 1)

		ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
			name:  "SynthFail",
			tag:   "KR1",
			puuid: "stale-puuid-fail",
			scope: "relay",
		})
		var entries []riotLeagueEntry
		err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/stale-puuid-fail", nil, &entries)
		if !errors.Is(err, errRiotRelayUnavailable) {
			t.Fatalf("期望原样返回 errRiotRelayUnavailable，实际=%v", err)
		}

		key_store.mu.Lock()
		nf := key_store.networkFailures
		cooling, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if nf != 2 || cooling {
			t.Fatalf("身份解析记 1 次失败后中转失败不得重复记直连失败，期望 nf=2 cooling=false，实际 nf=%d cooling=%v", nf, cooling)
		}
		// 中转自身最多 2 次网络尝试；若外层错误再次 relayFallback 会多出额外尝试。
		if relay_entries_hits.Load() > 2 {
			t.Fatalf("中转失败不应被外层重复 relayFallback，期望 entries 中转尝试 <=2，实际=%d", relay_entries_hits.Load())
		}
	})

	t.Run("identity_resolve_both_fail_no_duplicate", func(t *testing.T) {
		key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

		var relay_entries_hits atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			is_relay := req.URL.Host == "relay.example"
			if !is_relay {
				return nil, r349_new_direct_dns_failure(req.URL.Hostname())
			}
			switch {
			case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				return nil, errors.New("synthetic relay account down")
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
				relay_entries_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
			default:
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			}
		})}

		trip_r351_direct_failures(t, key_store, provider, now_fn, 1)

		ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
			name:  "SynthBothFail",
			tag:   "KR1",
			puuid: "stale-puuid-both",
			scope: "relay",
		})
		var entries []riotLeagueEntry
		err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/stale-puuid-both", nil, &entries)
		if err == nil {
			t.Fatal("身份解析直连与中转双双失败应返回错误")
		}
		key_store.mu.Lock()
		nf := key_store.networkFailures
		cooling, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if nf != 2 || cooling {
			t.Fatalf("身份解析阶段错误不得重复记直连失败，期望 nf=2 cooling=false，实际 nf=%d cooling=%v", nf, cooling)
		}
		if relay_entries_hits.Load() != 0 {
			t.Fatalf("身份解析阶段失败后外层不得再发 by-puuid 中转请求，实际=%d", relay_entries_hits.Load())
		}
	})
}

// Test_r351_outer_direct_accounting_quota_overflow_and_true_direct 验证：
// 1. 本地配额溢出（errRiotQuotaOverflow）在 getLimitedRoute 内部转中转时，成功/404 不清零直连失败计数，失败不重复降级；
// 2. 真正直连成功（200）与真正直连 404（errRiotNotFound）保留原有清零直连失败计数的行为。
func Test_r351_outer_direct_accounting_quota_overflow_and_true_direct(t *testing.T) {
	t.Run("quota_overflow_relay_ok_and_fail", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			relay_mode string // "ok" | "404" | "fail"
		}{
			{name: "overflow_relay_200", relay_mode: "ok"},
			{name: "overflow_relay_404", relay_mode: "404"},
			{name: "overflow_relay_fail", relay_mode: "fail"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

				var direct_overflow_hits atomic.Int32
				var relay_overflow_hits atomic.Int32
				var in_overflow_phase atomic.Bool
				provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
					is_relay := req.URL.Host == "relay.example"
					if !is_relay {
						if in_overflow_phase.Load() {
							direct_overflow_hits.Add(1)
						}
						return nil, r349_new_direct_dns_failure(req.URL.Hostname())
					}
					if strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_") {
						return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
					}
					relay_overflow_hits.Add(1)
					switch tc.relay_mode {
					case "404":
						return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
					case "fail":
						return nil, errors.New("synthetic overflow relay down")
					default:
						return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
					}
				})}

				trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

				// 将直连 clusterHost 2 分钟应用窗口置满，触发 wait_with_reservation 返回 errRiotQuotaOverflow。
				scope := riotRequestRateScope(provider.clusterHost(), "/lol/match/v5/matches/KR_OVERFLOW")
				header := http.Header{}
				header.Set("X-App-Rate-Limit", "100:120,20:1")
				header.Set("X-App-Rate-Limit-Count", "100:120,1:1")
				provider.observeRiotRate(scope, header, http.StatusOK)

				in_overflow_phase.Store(true)
				var out map[string]any
				err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_OVERFLOW", nil, &out)
				switch tc.relay_mode {
				case "ok":
					if err != nil {
						t.Fatalf("配额溢出转中转 200 应返回 nil，实际=%v", err)
					}
				case "404":
					if !errors.Is(err, errRiotNotFound) {
						t.Fatalf("配额溢出转中转 404 应返回 errRiotNotFound，实际=%v", err)
					}
				case "fail":
					if !errors.Is(err, errRiotRelayUnavailable) {
						t.Fatalf("配额溢出转中转失败应返回 errRiotRelayUnavailable，实际=%v", err)
					}
				}

				key_store.mu.Lock()
				nf := key_store.networkFailures
				cooling, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
				key_store.mu.Unlock()
				if nf != 2 || cooling {
					t.Fatalf("配额溢出内部转中转（%s）不得清零也不得追加直连失败，期望 nf=2 cooling=false，实际 nf=%d cooling=%v",
						tc.relay_mode, nf, cooling)
				}
				if direct_overflow_hits.Load() != 0 {
					t.Fatalf("配额溢出阶段不应发出直连请求，实际=%d", direct_overflow_hits.Load())
				}
				if tc.relay_mode == "fail" && relay_overflow_hits.Load() > 1 {
					// fallbackAttempt 仅允许 1 次中转尝试；若外层再次 relayFallback 会变成 >=2 次。
					t.Fatalf("配额溢出中转失败不得被外层重复 relayFallback，实际中转请求=%d", relay_overflow_hits.Load())
				}
			})
		}
	})

	t.Run("true_direct_200_and_404_clear_failures", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			status   int
			want_err error
		}{
			{name: "direct_200_clears", status: http.StatusOK, want_err: nil},
			{name: "direct_404_clears", status: http.StatusNotFound, want_err: errRiotNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

				var allow_direct atomic.Bool
				provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == "relay.example" {
						return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
					}
					if !allow_direct.Load() {
						return nil, r349_new_direct_dns_failure(req.URL.Hostname())
					}
					return r206RelayResponse(tc.status, []byte(`{"ok":true}`)), nil
				})}

				trip_r351_direct_failures(t, key_store, provider, now_fn, 2)
				allow_direct.Store(true)

				var out map[string]any
				err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_TRUE_DIRECT", nil, &out)
				if !errors.Is(err, tc.want_err) {
					t.Fatalf("真正直连返回错误不符合预期: got=%v want=%v", err, tc.want_err)
				}
				key_store.mu.Lock()
				nf := key_store.networkFailures
				key_store.mu.Unlock()
				if nf != 0 {
					t.Fatalf("真正直连（%s）应清零 networkFailures，实际=%d", tc.name, nf)
				}
			})
		}
	})
}

// Test_r351_outer_direct_accounting_recover_puuid_paths 验证：
// 初始身份 scope 匹配，旧身份的 by-puuid 直连返回含 decrypt 的 400 进入 recoverPUUID 后：
// 1. 恢复账号直连失败转中转成功、随后用刷新后的合成身份走中转成功时，保持 30s 熔断不清零；
// 2. 恢复账号直连与中转双双失败时，不重复记直连失败，也不再发 by-puuid 中转请求；
// 3. 恢复账号转中转成功后业务中转失败时，使用刷新后的合成身份且不重复转发或重复记失败。
func Test_r351_outer_direct_accounting_recover_puuid_paths(t *testing.T) {
	t.Run("recover_account_relay_ok_keeps_circuit", func(t *testing.T) {
		key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

		const stale_puuid = "stale-direct-puuid-rec-ok"
		const fresh_puuid = "recovered-relay-puuid-ok"
		var direct_stale_hits atomic.Int32
		var direct_account_hits atomic.Int32
		var relay_account_hits atomic.Int32
		var relay_recovered_entries_hits atomic.Int32
		var relay_stale_entries_hits atomic.Int32
		var direct_after_trip atomic.Int32
		var after_trip_phase atomic.Bool

		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			is_relay := req.URL.Host == "relay.example"
			if !is_relay {
				if after_trip_phase.Load() {
					direct_after_trip.Add(1)
				}
				switch {
				case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+stale_puuid):
					direct_stale_hits.Add(1)
					return r206RelayResponse(http.StatusBadRequest, []byte(`{"status":{"message":"Exception decrypting `+stale_puuid+`","status_code":400}}`)), nil
				case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
					direct_account_hits.Add(1)
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				default:
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				}
			}
			switch {
			case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				relay_account_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`{"puuid":"`+fresh_puuid+`","gameName":"SynthRecOk","tagLine":"KR1"}`)), nil
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+fresh_puuid):
				relay_recovered_entries_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`[{"queueType":"RANKED_SOLO_5x5","tier":"MASTER","rank":"I"}]`)), nil
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+stale_puuid):
				relay_stale_entries_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
			default:
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			}
		})}

		trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

		matched_scope := riotCredentialScope(context.Background())
		ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
			name:  "SynthRecOk",
			tag:   "KR1",
			puuid: stale_puuid,
			scope: matched_scope,
		})
		var entries []riotLeagueEntry
		if err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/"+stale_puuid, nil, &entries); err != nil {
			t.Fatalf("recoverPUUID 转中转成功期望返回 nil，实际=%v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("期望返回 1 条段位记录，实际=%d", len(entries))
		}
		if direct_stale_hits.Load() != 1 || direct_account_hits.Load() != 1 || relay_account_hits.Load() != 1 {
			t.Fatalf("恢复链路调用次数异常: direct_stale=%d direct_account=%d relay_account=%d",
				direct_stale_hits.Load(), direct_account_hits.Load(), relay_account_hits.Load())
		}
		if relay_recovered_entries_hits.Load() != 1 || relay_stale_entries_hits.Load() != 0 {
			t.Fatalf("恢复后应使用刷新合成身份走中转: recovered_entries=%d stale_entries=%d",
				relay_recovered_entries_hits.Load(), relay_stale_entries_hits.Load())
		}

		key_store.mu.Lock()
		nf := key_store.networkFailures
		cooling, reason, rem := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if nf != 3 || !cooling || reason != riotRouteReasonNetwork || rem != 30*time.Second {
			t.Fatalf("recoverPUUID 转中转成功后应保持 30s 熔断且不清零，实际 nf=%d cooling=%v reason=%s rem=%v",
				nf, cooling, reason, rem)
		}

		after_trip_phase.Store(true)
		var follow_out map[string]any
		if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_AFTER_RECOVER", nil, &follow_out); err != nil {
			t.Fatalf("熔断保持期间后续请求走中转失败: %v", err)
		}
		if direct_after_trip.Load() != 0 {
			t.Fatalf("熔断保持期间不应再尝试直连，实际 direct_after_trip=%d", direct_after_trip.Load())
		}
	})

	t.Run("recover_account_both_fail_no_duplicate", func(t *testing.T) {
		key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

		const stale_puuid = "stale-direct-puuid-rec-both"
		var direct_stale_hits atomic.Int32
		var direct_account_hits atomic.Int32
		var relay_account_hits atomic.Int32
		var relay_entries_hits atomic.Int32

		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			is_relay := req.URL.Host == "relay.example"
			if !is_relay {
				switch {
				case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+stale_puuid):
					direct_stale_hits.Add(1)
					return r206RelayResponse(http.StatusBadRequest, []byte(`{"status":{"message":"Exception decrypting `+stale_puuid+`","status_code":400}}`)), nil
				case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
					direct_account_hits.Add(1)
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				default:
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				}
			}
			switch {
			case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				relay_account_hits.Add(1)
				return nil, errors.New("synthetic relay recover account down")
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
				relay_entries_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
			default:
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			}
		})}

		trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

		matched_scope := riotCredentialScope(context.Background())
		ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
			name:  "SynthRecBothFail",
			tag:   "KR1",
			puuid: stale_puuid,
			scope: matched_scope,
		})
		var entries []riotLeagueEntry
		err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/"+stale_puuid, nil, &entries)
		if !errors.Is(err, errRiotRelayUnavailable) {
			t.Fatalf("恢复账号两路失败期望返回 errRiotRelayUnavailable，实际=%v", err)
		}
		if direct_stale_hits.Load() != 1 || direct_account_hits.Load() != 1 || relay_account_hits.Load() < 1 || relay_account_hits.Load() > 2 {
			t.Fatalf("恢复账号两路失败调用次数异常: direct_stale=%d direct_account=%d relay_account=%d",
				direct_stale_hits.Load(), direct_account_hits.Load(), relay_account_hits.Load())
		}
		if relay_entries_hits.Load() != 0 {
			t.Fatalf("恢复账号失败后不得再发 by-puuid 中转请求，实际=%d", relay_entries_hits.Load())
		}

		key_store.mu.Lock()
		nf := key_store.networkFailures
		cooling, reason, rem := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if nf != 3 || !cooling || reason != riotRouteReasonNetwork || rem != 30*time.Second {
			t.Fatalf("恢复账号两路失败后应保持 3 次失败与 30s 熔断且不重复记账，实际 nf=%d cooling=%v reason=%s rem=%v",
				nf, cooling, reason, rem)
		}
	})

	t.Run("recover_ok_then_business_relay_fail_no_duplicate", func(t *testing.T) {
		key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)

		const stale_puuid = "stale-direct-puuid-rec-bizfail"
		const fresh_puuid = "recovered-relay-puuid-bizfail"
		var direct_stale_hits atomic.Int32
		var direct_account_hits atomic.Int32
		var relay_account_hits atomic.Int32
		var relay_recovered_entries_hits atomic.Int32
		var relay_stale_entries_hits atomic.Int32

		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			is_relay := req.URL.Host == "relay.example"
			if !is_relay {
				switch {
				case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+stale_puuid):
					direct_stale_hits.Add(1)
					return r206RelayResponse(http.StatusBadRequest, []byte(`{"status":{"message":"Exception decrypting `+stale_puuid+`","status_code":400}}`)), nil
				case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
					direct_account_hits.Add(1)
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				default:
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				}
			}
			switch {
			case strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_"):
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				relay_account_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`{"puuid":"`+fresh_puuid+`","gameName":"SynthRecBizFail","tagLine":"KR1"}`)), nil
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+fresh_puuid):
				relay_recovered_entries_hits.Add(1)
				return nil, errors.New("synthetic relay recovered entries down")
			case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"+stale_puuid):
				relay_stale_entries_hits.Add(1)
				return r206RelayResponse(http.StatusOK, []byte(`[]`)), nil
			default:
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			}
		})}

		trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

		matched_scope := riotCredentialScope(context.Background())
		ctx := context.WithValue(context.Background(), riotLookupIdentityKey{}, riotLookupIdentity{
			name:  "SynthRecBizFail",
			tag:   "KR1",
			puuid: stale_puuid,
			scope: matched_scope,
		})
		var entries []riotLeagueEntry
		err := provider.get(ctx, provider.platformHost(), "/lol/league/v4/entries/by-puuid/"+stale_puuid, nil, &entries)
		if !errors.Is(err, errRiotRelayUnavailable) {
			t.Fatalf("恢复后业务中转失败期望返回 errRiotRelayUnavailable，实际=%v", err)
		}
		if direct_stale_hits.Load() != 1 || direct_account_hits.Load() != 1 || relay_account_hits.Load() != 1 {
			t.Fatalf("恢复后业务中转失败调用次数异常: direct_stale=%d direct_account=%d relay_account=%d",
				direct_stale_hits.Load(), direct_account_hits.Load(), relay_account_hits.Load())
		}
		if relay_recovered_entries_hits.Load() < 1 || relay_recovered_entries_hits.Load() > 2 || relay_stale_entries_hits.Load() != 0 {
			t.Fatalf("恢复后业务中转应仅用刷新合成身份且不被外层重复 relayFallback: recovered=%d stale=%d",
				relay_recovered_entries_hits.Load(), relay_stale_entries_hits.Load())
		}

		key_store.mu.Lock()
		nf := key_store.networkFailures
		cooling, reason, rem := embeddedRouteCooldownLocked(key_store, now_fn())
		key_store.mu.Unlock()
		if nf != 3 || !cooling || reason != riotRouteReasonNetwork || rem != 30*time.Second {
			t.Fatalf("恢复后业务中转失败应保持 3 次失败与 30s 熔断且不重复记账，实际 nf=%d cooling=%v reason=%s rem=%v",
				nf, cooling, reason, rem)
		}
	})
}

// r351_delayed_relay_route_ctx 仅在测试局部包装 context.Value，
// 在对 riotRouteKey{} 的第 switch_on_read 次读取起返回 "relay"，
// 确定性复现未绑定线路进入 get_limited_route_tracked 后、重读凭据切为 relay 的中途切换。
type r351_delayed_relay_route_ctx struct {
	context.Context
	switch_on_read int32
	route_reads    atomic.Int32
}

func (c *r351_delayed_relay_route_ctx) Value(key any) any {
	if _, ok := key.(riotRouteKey); ok {
		if c.route_reads.Add(1) >= c.switch_on_read {
			return "relay"
		}
		return ""
	}
	return c.Context.Value(key)
}

// Test_r351_outer_direct_accounting_midflight_route_switch 验证：
// 未绑定线路绕过初始 relay 保护后，若在 get_limited_route_tracked 重读阶段（进入 getCandidateRelay 前
// 或重试循环内实际使用 relay 时）切为 relay，外层不得将中转成功误记为直连恢复，也不得对中转失败重复记账/转发。
func Test_r351_outer_direct_accounting_midflight_route_switch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		switch_on_read int32
		use_candidates bool
		relay_fail     bool
	}{
		{name: "candidate_relay_switch_200", switch_on_read: 3, use_candidates: true, relay_fail: false},
		{name: "candidate_relay_switch_fail", switch_on_read: 3, use_candidates: true, relay_fail: true},
		{name: "loop_relay_switch_200", switch_on_read: 4, use_candidates: false, relay_fail: false},
		{name: "loop_relay_switch_fail", switch_on_read: 4, use_candidates: false, relay_fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key_store, provider, now_fn, _ := new_r351_outer_accounting_fixture(t)
			if tc.use_candidates {
				t.Setenv("DEEP_LEGENDS_RELAY_ENTRIES", `{"mode":"auto","preferred":"A","entries":[{"label":"A","hostname":"relay-a.example"},{"label":"B1","hostname":"relay-b.example"}]}`)
			} else {
				t.Setenv("DEEP_LEGENDS_RELAY_ENTRIES", "")
			}

			var in_midflight_phase atomic.Bool
			var direct_midflight_hits atomic.Int32
			var relay_midflight_hits atomic.Int32

			provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
				is_relay := req.URL.Host == "relay.example" || req.URL.Host == "relay-a.example" || req.URL.Host == "relay-b.example"
				if !is_relay {
					if in_midflight_phase.Load() {
						direct_midflight_hits.Add(1)
					}
					return nil, r349_new_direct_dns_failure(req.URL.Hostname())
				}
				if strings.Contains(req.URL.Path, "/matches/KR_PREFAIL_") {
					return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
				}
				if in_midflight_phase.Load() && strings.Contains(req.URL.Path, "/matches/KR_MIDFLIGHT_") {
					relay_midflight_hits.Add(1)
					if tc.relay_fail {
						return nil, errors.New("synthetic midflight relay down")
					}
					return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
				}
				return r206RelayResponse(http.StatusOK, []byte(`{"ok":true}`)), nil
			})}

			trip_r351_direct_failures(t, key_store, provider, now_fn, 2)

			in_midflight_phase.Store(true)
			wrapped_ctx := &r351_delayed_relay_route_ctx{
				Context:        context.Background(),
				switch_on_read: tc.switch_on_read,
			}
			var out map[string]any
			err := provider.get(wrapped_ctx, provider.clusterHost(), "/lol/match/v5/matches/KR_MIDFLIGHT_"+tc.name, nil, &out)
			if tc.relay_fail {
				if !errors.Is(err, errRiotRelayUnavailable) {
					t.Fatalf("中途切中转失败期望返回 errRiotRelayUnavailable，实际=%v", err)
				}
			} else if err != nil {
				t.Fatalf("中途切中转成功期望返回 nil，实际=%v", err)
			}

			if wrapped_ctx.route_reads.Load() < tc.switch_on_read {
				t.Fatalf("未触发预期阶段的线路重读: reads=%d want>=%d", wrapped_ctx.route_reads.Load(), tc.switch_on_read)
			}
			if direct_midflight_hits.Load() != 0 {
				t.Fatalf("中途切中转阶段不应发出直连请求，实际=%d", direct_midflight_hits.Load())
			}
			if tc.relay_fail {
				if relay_midflight_hits.Load() < 1 || relay_midflight_hits.Load() > 2 {
					t.Fatalf("中途切中转失败不得被外层重复 relayFallback，期望中转请求 1..2，实际=%d", relay_midflight_hits.Load())
				}
			} else if relay_midflight_hits.Load() != 1 {
				t.Fatalf("中途切中转成功期望命中 1 次中转请求，实际=%d", relay_midflight_hits.Load())
			}

			key_store.mu.Lock()
			nf := key_store.networkFailures
			cooling, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
			key_store.mu.Unlock()
			if nf != 2 || cooling {
				t.Fatalf("中途切中转（%s）不得清零也不得追加直连失败，期望 nf=2 cooling=false，实际 nf=%d cooling=%v",
					tc.name, nf, cooling)
			}
		})
	}
}
