package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// Background work never joins the foreground FIFO: a blocked decorator must
// not own its head while an interactive search is ready to use reserved quota.
type riotBackgroundKey struct{}

func withRiotBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, riotBackgroundKey{}, true)
}
func isRiotBackground(ctx context.Context) bool {
	value, _ := ctx.Value(riotBackgroundKey{}).(bool)
	return value
}
func (p *riotProvider) admitRiotBackground(ctx context.Context) error {
	_, err := p.admit_riot_background_with_reservation(ctx)
	return err
}

// admit_riot_background_with_reservation 与前台共用按「额度来源 + host」隔离的门锁、
// scoped_riot_delay_with_refs 与 cold_host_windows，在保留前台让行、30% 预留、取消与跳过统计的前提下，
// 返回完整预扣票据，使确证发送前失败时可按原窗口精准回退。
func (p *riotProvider) admit_riot_background_with_reservation(ctx context.Context) (*riot_wait_reservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope, _ := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	gate, source_key := p.host_admission_gate(scope.host)
	if gate != nil {
		// 严格保持 gate.mu -> 叶锁顺序，锁内仅做纯内存检查与预扣，绝不等待或执行 I/O。
		gate.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		if gate != nil {
			gate.mu.Unlock()
		}
		return nil, err
	}
	now := p.riotRateNow()
	if gate != nil {
		p.pull_shared_host_rate_under_gate(source_key, scope.host, now)
	}
	p.limitMu.Lock()
	if err := ctx.Err(); err != nil {
		p.limitMu.Unlock()
		if gate != nil {
			gate.mu.Unlock()
		}
		return nil, err
	}
	queue_empty := len(p.limitQueue) == 0
	if delay, scoped, app_refs, method_refs := p.scoped_riot_delay_with_refs(ctx, now, queue_empty, true); scoped {
		if !queue_empty || delay > 0 {
			p.limitMu.Unlock()
			if gate != nil {
				gate.mu.Unlock()
			}
			if cost := proRefreshCostFromContext(ctx); cost != nil {
				cost.skipped.Add(1)
			}
			return nil, fmt.Errorf("%w: background yields to foreground quota", errThrottled)
		}
		p.limitMu.Unlock()
		res := &riot_wait_reservation{
			owner:       p,
			root:        p.root_riot_provider(),
			source_key:  source_key,
			host:        scope.host,
			method:      scope.method,
			shared:      p.is_relay_sharing_quota(),
			app_refs:    app_refs,
			method_refs: method_refs,
		}
		if gate != nil {
			merged_gens := p.sync_source_host_quota_under_gate(source_key, scope.host, now)
			if len(merged_gens) > 0 {
				for idx := range res.app_refs {
					if gen, exists := merged_gens[res.app_refs[idx].period]; exists && gen != 0 {
						res.app_refs[idx].generation = gen
					}
				}
			}
			gate.mu.Unlock()
		}
		return res, nil
	}
	const (
		short_limit  = 15
		short_period = time.Second
		long_limit   = 90
		long_period  = 2 * time.Minute
	)
	p.shortWindow, p.short_window_ids = prune_timestamps_with_ids(p.shortWindow, p.short_window_ids, now.Add(-short_period))
	p.longWindow, p.long_window_ids = prune_timestamps_with_ids(p.longWindow, p.long_window_ids, now.Add(-long_period))
	var cold_win *riot_cold_host_window
	var cold_short_len, cold_long_len int
	if gate != nil && scope.host != "" {
		cold_win = p.cold_host_window_ensure(source_key, scope.host)
		cold_win.mu.Lock()
		cold_win.short_ts, cold_win.short_ids = prune_timestamps_with_ids(cold_win.short_ts, cold_win.short_ids, now.Add(-short_period))
		cold_win.long_ts, cold_win.long_ids = prune_timestamps_with_ids(cold_win.long_ts, cold_win.long_ids, now.Add(-long_period))
		cold_short_len = len(cold_win.short_ts)
		cold_long_len = len(cold_win.long_ts)
		cold_win.mu.Unlock()
	}
	// Reserve the final thirty percent of the shared window for interactive work.
	if !queue_empty || len(p.shortWindow) >= short_limit || cold_short_len >= short_limit || len(p.longWindow)*10 > long_limit*7 || cold_long_len*10 > long_limit*7 {
		p.limitMu.Unlock()
		if gate != nil {
			gate.mu.Unlock()
		}
		if cost := proRefreshCostFromContext(ctx); cost != nil {
			cost.skipped.Add(1)
		}
		return nil, fmt.Errorf("%w: background yields to foreground quota", errThrottled)
	}
	slot_id := riot_legacy_slot_seq.Add(1)
	p.shortWindow = append(p.shortWindow, now)
	p.short_window_ids = append(p.short_window_ids, slot_id)
	p.longWindow = append(p.longWindow, now)
	p.long_window_ids = append(p.long_window_ids, slot_id)
	if cold_win != nil {
		cold_win.mu.Lock()
		cold_win.short_ts = append(cold_win.short_ts, now)
		cold_win.short_ids = append(cold_win.short_ids, slot_id)
		cold_win.long_ts = append(cold_win.long_ts, now)
		cold_win.long_ids = append(cold_win.long_ids, slot_id)
		cold_win.mu.Unlock()
	}
	p.limitMu.Unlock()
	if gate != nil {
		gate.mu.Unlock()
	}
	res := &riot_wait_reservation{
		owner:          p,
		root:           p.root_riot_provider(),
		source_key:     source_key,
		host:           scope.host,
		method:         scope.method,
		shared:         p.is_relay_sharing_quota(),
		legacy:         true,
		legacy_slot_id: slot_id,
		legacy_ts:      now,
	}
	return res, nil
}

type proRefreshCostKey struct{}
type proRefreshCost struct {
	total, refreshed  int
	requests, skipped atomic.Int64
}

func newProRefreshCost(ctx context.Context) (context.Context, *proRefreshCost) {
	cost := new(proRefreshCost)
	return context.WithValue(ctx, proRefreshCostKey{}, cost), cost
}
func proRefreshCostFromContext(ctx context.Context) *proRefreshCost {
	cost, _ := ctx.Value(proRefreshCostKey{}).(*proRefreshCost)
	return cost
}
func (a *app) recordProRefreshCost(event string, cost *proRefreshCost) {
	a.recordDiagnostic(map[string]any{"event": event, "accounts_total": cost.total, "accounts_refreshed": cost.refreshed, "riot_requests": cost.requests.Load(), "skipped_by_budget": cost.skipped.Load()})
}

// Use exact normalized Riot IDs only. No nickname/token/fuzzy identity matching.
func proDirectoryAccounts(groups ...[]opggProTeam) map[string]opggProAccount {
	result := map[string]opggProAccount{}
	for _, teams := range groups {
		for _, team := range teams {
			for _, member := range team.Members {
				for _, row := range member.Summoners {
					at, err := time.Parse(time.RFC3339Nano, proDirectoryRevisionAt(row))
					if row.Source == "seed" || row.PUUID == "" || err != nil || at.IsZero() {
						continue
					}
					if _, valid := normalizeProAccount(row); !valid {
						continue
					}
					result[proLadderAccountKey(row.GameName, row.TagLine)] = row
				}
			}
		}
	}
	return result
}
func (a *app) rememberProSeedAnchor(ctx context.Context, key, puuid string) {
	if a.riot == nil || puuid == "" {
		return
	}
	anchor := struct {
		PUUID           string `json:"puuid"`
		CredentialScope string `json:"credentialScope"`
	}{PUUID: puuid, CredentialScope: "opgg"}
	// The loader only returns the directory's identity; renewing an anchor costs no HTTP.
	_ = a.riot.cachedPublicIdentity(ctx, key, 30*24*time.Hour, &anchor, func(context.Context) error { return nil })
}
func (a *app) rememberProDirectoryAnchors(ctx context.Context, seeds []opggProTeam) {
	for _, team := range seeds {
		for _, member := range team.Members {
			for _, row := range member.Summoners {
				if proDirectoryRevisionAt(row) != "" {
					a.rememberProSeedAnchor(ctx, row.SeedKey, row.PUUID)
				}
			}
		}
	}
}

type proSeedSelectionKey struct{}

func proSeedSelected(ctx context.Context, key string) bool {
	selected, ok := ctx.Value(proSeedSelectionKey{}).(string)
	return !ok || selected == key
}
