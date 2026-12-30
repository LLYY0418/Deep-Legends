package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type riotRequestPathKey struct{}
type riotRequestSourceKey struct{}
type riotAuthProbeKey struct{}
type riotRouteKey struct{}
type riotPinnedCredentialKey struct{}
type riotPinnedCredential struct{ key, source string }
type riotFallbackAttemptKey struct{}

// riot_route_switched_key 标记单个请求已完成一次线路切换，禁止在直连与中转之间来回跳。
type riot_route_switched_key struct{}

// Preserve deadline identity for cancellation/handoff while keeping scheduler
// timeouts distinct from an HTTP attempt that actually reached the network.
type riotInternalWaitTimeout struct{ cause error }

func (e *riotInternalWaitTimeout) Error() string { return "Riot internal scheduling wait timed out" }
func (e *riotInternalWaitTimeout) Unwrap() error { return e.cause }
func riotInternalWaitError(err error) error {
	var internal *riotInternalWaitTimeout
	if errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &internal) {
		return &riotInternalWaitTimeout{cause: err}
	}
	return err
}

var errRiotQuotaOverflow = errors.New("Riot local application quota overflow")
var err_riot_relay_to_direct_overflow = errors.New("Riot relay local quota overflow to direct")

func (p *riotProvider) root_riot_provider() *riotProvider {
	cur := p
	for cur != nil && cur.root_provider != nil {
		cur = cur.root_provider
	}
	return cur
}

// direct_provider_for_platform 返回当前大区对应的直连 provider（绝不把外服中转退回到 kr 根实例）。
func (p *riotProvider) direct_provider_for_platform() *riotProvider {
	if p == nil || !p.is_relay_instance {
		return p
	}
	if p.direct_peer != nil {
		return p.direct_peer
	}
	root := p.root_riot_provider()
	if root == nil {
		return p
	}
	return root.forPlatform(p.region())
}

// ensure_relay_provider 为当前大区返回专属中转 provider，保留发起请求的 platform（X-Riot-Platform、限流标识、身份缓存与对局前缀）。
func (p *riotProvider) ensure_relay_provider() *riotProvider {
	if p == nil {
		return nil
	}
	if p.is_relay_instance {
		return p
	}
	root := p.root_riot_provider()
	p.platformMu.Lock()
	if p.relayProvider != nil {
		relay := p.relayProvider
		p.platformMu.Unlock()
		return relay
	}
	relay := newRiotProviderWithCaches(p.champions, p.matchDisk, p.identityDisk)
	relay.is_relay_instance = true
	relay.root_provider = root
	relay.direct_peer = p
	relay.platform = p.region()
	relay.foreground = p.foreground
	relay.puuidState = p.puuidState
	relay.limitNow = p.limitNow
	if relay.limitNow == nil && root != nil {
		relay.limitNow = root.limitNow
	}
	relay.limitSleep = p.limitSleep
	if relay.limitSleep == nil && root != nil {
		relay.limitSleep = root.limitSleep
	}
	p.relayProvider = relay
	p.platformMu.Unlock()
	relay.seed_shared_host_rates_from_root()
	return relay
}

// collect_family_providers 收集同一根实例下的全部大区直连与中转子实例。
func (p *riotProvider) collect_family_providers() []*riotProvider {
	root := p.root_riot_provider()
	if root == nil {
		return nil
	}
	root.platformMu.Lock()
	directs := make([]*riotProvider, 0, 1+len(root.platforms))
	directs = append(directs, root)
	for _, sp := range root.platforms {
		if sp != nil {
			directs = append(directs, sp)
		}
	}
	root.platformMu.Unlock()

	all := make([]*riotProvider, 0, len(directs)*2)
	for _, dp := range directs {
		all = append(all, dp)
		dp.platformMu.Lock()
		rp := dp.relayProvider
		dp.platformMu.Unlock()
		if rp != nil {
			all = append(all, rp)
		}
	}
	return all
}

func (p *riotProvider) total_family_specialist_reserved_excluding(exclude *riotProvider) int {
	total := 0
	for _, member := range p.collect_family_providers() {
		if member != nil && member != exclude {
			total += int(member.specialist_reserved_atomic.Load())
		}
	}
	return total
}

// quota_source_key 返回当前 provider 所属的额度来源分组：
// 共享额度模式下全家族共用 "shared"；独立额度模式下直连与中转分别归属 "direct" 与 "relay"。
func (p *riotProvider) quota_source_key() string {
	if p == nil {
		return "direct"
	}
	if p.is_relay_sharing_quota() {
		return "shared"
	}
	if p.is_relay_instance {
		return "relay"
	}
	return "direct"
}

// quota_source_members 返回与当前 provider 共用同一额度来源的全部家族成员（共享模式全家族，独立模式同线路全大区）。
func (p *riotProvider) quota_source_members() []*riotProvider {
	return p.quota_source_members_by_key(p.quota_source_key())
}

func (p *riotProvider) quota_source_members_by_key(source_key string) []*riotProvider {
	if p == nil {
		return nil
	}
	all := p.collect_family_providers()
	if source_key == "shared" {
		return all
	}
	want_relay := source_key == "relay"
	members := make([]*riotProvider, 0, len(all))
	for _, member := range all {
		if member != nil && member.is_relay_instance == want_relay {
			members = append(members, member)
		}
	}
	return members
}

func (p *riotProvider) host_admission_gate_by_source(source_key, host string) *riot_host_gate {
	if p == nil || host == "" {
		return nil
	}
	root := p.root_riot_provider()
	if root == nil {
		return nil
	}
	if source_key == "" {
		source_key = p.quota_source_key()
	}
	gate_key := source_key + "|" + host
	root.host_gates_mu.Lock()
	if root.host_gates == nil {
		root.host_gates = make(map[string]*riot_host_gate)
	}
	gate := root.host_gates[gate_key]
	if gate == nil {
		gate = &riot_host_gate{}
		root.host_gates[gate_key] = gate
	}
	root.host_gates_mu.Unlock()
	return gate
}

func (p *riotProvider) host_admission_gate(host string) (*riot_host_gate, string) {
	if p == nil || host == "" {
		return nil, ""
	}
	source_key := p.quota_source_key()
	return p.host_admission_gate_by_source(source_key, host), source_key
}

func (p *riotProvider) cold_host_window_existing(source_key, host string) *riot_cold_host_window {
	if p == nil || host == "" {
		return nil
	}
	root := p.root_riot_provider()
	if root == nil {
		return nil
	}
	if source_key == "" {
		source_key = p.quota_source_key()
	}
	win_key := source_key + "|" + host
	root.host_gates_mu.Lock()
	win := root.cold_host_windows[win_key]
	root.host_gates_mu.Unlock()
	return win
}

func (p *riotProvider) cold_host_window_ensure(source_key, host string) *riot_cold_host_window {
	if p == nil || host == "" {
		return nil
	}
	root := p.root_riot_provider()
	if root == nil {
		return nil
	}
	if source_key == "" {
		source_key = p.quota_source_key()
	}
	win_key := source_key + "|" + host
	root.host_gates_mu.Lock()
	if root.cold_host_windows == nil {
		root.cold_host_windows = make(map[string]*riot_cold_host_window)
	}
	win := root.cold_host_windows[win_key]
	if win == nil {
		win = &riot_cold_host_window{}
		root.cold_host_windows[win_key] = win
	}
	root.host_gates_mu.Unlock()
	return win
}

// specialist_reserved_for_host 读取单个 provider 在指定目标 host 上的临时预占次数。
func (p *riotProvider) specialist_reserved_for_host(host string) int {
	if p == nil || host == "" {
		return 0
	}
	p.limitMu.Lock()
	n := p.specialist_reserved_by_host[host]
	p.limitMu.Unlock()
	return n
}

// total_source_specialist_reserved_for_host 按「同一额度来源 + 同一目标 host」汇总绝活哥临时预占，
// 不同主机或独立额度来源互不干扰。
func (p *riotProvider) total_source_specialist_reserved_for_host(host string, exclude *riotProvider) int {
	if p == nil || host == "" {
		return 0
	}
	total := 0
	for _, member := range p.quota_source_members() {
		if member != nil && member != exclude {
			total += member.specialist_reserved_for_host(host)
		}
	}
	return total
}

func is_production_default_relay() bool {
	origins := configuredRiotRelays()
	return len(origins) == 1 && origins[0] == "https://riot.yinxiaobia.net"
}

// is_relay_sharing_quota 判断当前直连与中转是否共用同一份 Riot 应用额度账本：
// 本地已核实正式内置 Key 与生产中转（riot.yinxiaobia.net）共用同一把 Key；
// 其他配置（如自定义测试中转或用户个人 Key）按 X-App-Rate-Limit-Count 切换后是否延续计数动态识别共用。
func (p *riotProvider) is_relay_sharing_quota() bool {
	if p == nil {
		return false
	}
	root := p.root_riot_provider()
	if root.shared_relay_key_mode == riot_shared_key_same {
		return true
	}
	if root.shared_relay_key_mode == riot_shared_key_different {
		return false
	}
	if root.detected_shared_relay_key.Load() {
		return true
	}
	if root.disproved_shared_relay_key.Load() {
		return false
	}
	_, source := riotUserKeys.effective()
	return source == "embedded" && is_production_default_relay()
}

// sync_shared_quota_peer_if_needed 在直连与中转共用同一把 Key 时，将本 provider 刚更新的主机额度同步到配对 provider。
// 若提供了本次预扣票据，会在共享窗口与本实例代次对齐后同步更新票据的 app_refs 代次，确保后续回退精准命中同一代次。
func (p *riotProvider) sync_shared_quota_peer_if_needed(ctx context.Context, now time.Time, res ...*riot_wait_reservation) {
	if p == nil || !p.is_relay_sharing_quota() {
		return
	}
	scope, ok := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	if !ok || scope.host == "" {
		return
	}
	merged_gens := p.mirror_host_quota_to_peer(scope.host, now)
	if len(res) > 0 && res[0] != nil && len(merged_gens) > 0 {
		for idx := range res[0].app_refs {
			if gen, exists := merged_gens[res[0].app_refs[idx].period]; exists && gen != 0 {
				res[0].app_refs[idx].generation = gen
			}
		}
	}
}

// riot_wait_reservation 记录单次 wait_with_reservation 预扣的精确归属（原实例、额度来源、主机、方法、
// 窗口代次或旧式滑动窗口槽位 ID），确保仅在确证发送前失败时精确回退，且至多回退一次。
type riot_wait_reservation struct {
	owner          *riotProvider
	root           *riotProvider
	source_key     string
	host           string
	method         string
	shared         bool
	legacy         bool
	legacy_slot_id uint64
	legacy_ts      time.Time
	app_refs       []riot_wait_window_ref
	method_refs    []riot_wait_window_ref
	rolled_back    atomic.Bool
}

// rollback_bucket_window_refs 在持有对应锁的前提下，仅针对同代次且未轮换的窗口减 1，
// 且绝不低于服务端响应头已确认的使用量下限 server_confirmed。
func rollback_bucket_window_refs(bucket *riotRateBucket, refs []riot_wait_window_ref, now time.Time) {
	if bucket == nil || len(refs) == 0 {
		return
	}
	for _, ref := range refs {
		w := bucket.windows[ref.period]
		if w == nil || !now.Before(w.reset) {
			continue
		}
		if ref.generation == 0 || w.generation != ref.generation {
			continue
		}
		if w.used > w.server_confirmed && w.used > 0 {
			w.used--
		}
	}
}

// rollback 在请求确证未发出（发送前失败）时在同源同主机原子锁内精确撤回本次预扣，返回是否实际执行了回退。
// 每次预扣至多回退一次，绝不遍历无关实例误删其他主机或旧式滑动窗口队尾。
func (r *riot_wait_reservation) rollback() bool {
	if r == nil || r.owner == nil {
		return false
	}
	if !r.rolled_back.CompareAndSwap(false, true) {
		return false
	}
	now := r.owner.riotRateNow()
	source_key := r.source_key
	if source_key == "" {
		if r.shared {
			source_key = "shared"
		} else if r.owner.is_relay_instance {
			source_key = "relay"
		} else {
			source_key = "direct"
		}
	}
	gate := r.owner.host_admission_gate_by_source(source_key, r.host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
	}
	if r.legacy {
		r.owner.limitMu.Lock()
		r.owner.shortWindow, r.owner.short_window_ids = remove_legacy_window_slot(r.owner.shortWindow, r.owner.short_window_ids, r.legacy_slot_id, r.legacy_ts)
		r.owner.longWindow, r.owner.long_window_ids = remove_legacy_window_slot(r.owner.longWindow, r.owner.long_window_ids, r.legacy_slot_id, r.legacy_ts)
		r.owner.limitMu.Unlock()
		if r.host != "" {
			if cold_win := r.owner.cold_host_window_existing(source_key, r.host); cold_win != nil {
				cold_win.mu.Lock()
				cold_win.short_ts, cold_win.short_ids = remove_legacy_window_slot(cold_win.short_ts, cold_win.short_ids, r.legacy_slot_id, r.legacy_ts)
				cold_win.long_ts, cold_win.long_ids = remove_legacy_window_slot(cold_win.long_ts, cold_win.long_ids, r.legacy_slot_id, r.legacy_ts)
				cold_win.mu.Unlock()
			}
		}
		return true
	}
	if r.host == "" {
		return true
	}
	if r.root != nil && len(r.app_refs) > 0 {
		rate_key := source_key + "|" + r.host
		r.root.shared_quota_mu.Lock()
		if snap, ok := r.root.shared_host_rates[rate_key]; ok {
			for _, ref := range r.app_refs {
				w, exists := snap.windows[ref.period]
				if !exists || !now.Before(w.reset) {
					continue
				}
				if ref.generation == 0 || w.generation != ref.generation {
					continue
				}
				if w.used > w.server_confirmed && w.used > 0 {
					w.used--
					snap.windows[ref.period] = w
				}
			}
			r.root.shared_host_rates[rate_key] = snap
		}
		r.root.shared_quota_mu.Unlock()
	}

	r.owner.limitMu.Lock()
	if hr := r.owner.rateHosts[r.host]; hr != nil {
		rollback_bucket_window_refs(&hr.app, r.app_refs, now)
		if mb := hr.methods[r.method]; mb != nil {
			rollback_bucket_window_refs(mb, r.method_refs, now)
		}
	}
	r.owner.limitMu.Unlock()

	if r.root == nil || len(r.app_refs) == 0 {
		return true
	}
	for _, member := range r.owner.quota_source_members_by_key(source_key) {
		if member == nil || member == r.owner {
			continue
		}
		member.limitMu.Lock()
		// 只回退确实存在同一 host 桶且代次一致的同来源成员，绝不触碰没有该 host 桶的实例或其旧式滑动窗口。
		if hr := member.rateHosts[r.host]; hr != nil {
			rollback_bucket_window_refs(&hr.app, r.app_refs, now)
		}
		member.limitMu.Unlock()
	}
	return true
}

func apply_shared_host_rate_locked(dst *riotProvider, host string, snap riot_shared_host_rate, now time.Time) {
	if dst.rateHosts == nil {
		dst.rateHosts = make(map[string]*riotHostRate)
	}
	dst_hr := dst.rateHosts[host]
	if dst_hr == nil {
		dst_hr = &riotHostRate{methods: make(map[string]*riotRateBucket)}
		dst.rateHosts[host] = dst_hr
	}
	if snap.from_headers {
		dst_hr.appFromHeaders = true
	}
	if snap.cooldown.After(dst_hr.app.cooldown) {
		dst_hr.app.cooldown = snap.cooldown
	}
	if len(snap.windows) > 0 {
		if dst_hr.app.windows == nil {
			dst_hr.app.windows = make(map[time.Duration]*riotRateWindow, len(snap.windows))
		}
		for period, src_w := range snap.windows {
			dst_w := dst_hr.app.windows[period]
			if dst_w == nil || !now.Before(dst_w.reset) {
				cp := src_w
				if cp.generation == 0 {
					cp.generation = next_riot_rate_window_gen()
				}
				dst_hr.app.windows[period] = &cp
			} else {
				dst_w.limit = src_w.limit
				if src_w.generation != 0 {
					dst_w.generation = src_w.generation
				}
				if src_w.server_confirmed > dst_w.server_confirmed {
					dst_w.server_confirmed = src_w.server_confirmed
				}
				if src_w.used > dst_w.used {
					dst_w.used = src_w.used
				}
				if dst_w.used < dst_w.server_confirmed {
					dst_w.used = dst_w.server_confirmed
				}
				if src_w.reset.After(dst_w.reset) {
					dst_w.reset = src_w.reset
				}
			}
		}
	}
}

// seed_shared_host_rates_from_root 为新创建的大区/中转实例初始化同一额度来源下已有的主机账本（不同主机、独立来源互不影响）。
func (p *riotProvider) seed_shared_host_rates_from_root() {
	if p == nil {
		return
	}
	root := p.root_riot_provider()
	if root == nil {
		return
	}
	source_prefix := p.quota_source_key() + "|"
	root.shared_quota_mu.Lock()
	if len(root.shared_host_rates) == 0 {
		root.shared_quota_mu.Unlock()
		return
	}
	copied := make(map[string]riot_shared_host_rate)
	for rate_key, snap := range root.shared_host_rates {
		if !strings.HasPrefix(rate_key, source_prefix) {
			continue
		}
		h := strings.TrimPrefix(rate_key, source_prefix)
		win_copy := make(map[time.Duration]riotRateWindow, len(snap.windows))
		for per, w := range snap.windows {
			win_copy[per] = w
		}
		copied[h] = riot_shared_host_rate{
			windows:      win_copy,
			cooldown:     snap.cooldown,
			from_headers: snap.from_headers,
		}
	}
	root.shared_quota_mu.Unlock()
	if len(copied) == 0 {
		return
	}

	now := p.riotRateNow()
	p.limitMu.Lock()
	for h, snap := range copied {
		apply_shared_host_rate_locked(p, h, snap, now)
	}
	p.limitMu.Unlock()
}

// pull_shared_host_rate_under_gate 在持有同源同主机 gate.mu 下，将共享权威账本同步到当前实例，
// 确保原子检查前看到同源其他大区或线路刚完成的预扣。
func (p *riotProvider) pull_shared_host_rate_under_gate(source_key, host string, now time.Time) {
	if p == nil || host == "" {
		return
	}
	root := p.root_riot_provider()
	if root == nil {
		return
	}
	rate_key := source_key + "|" + host
	root.shared_quota_mu.Lock()
	snap, ok := root.shared_host_rates[rate_key]
	// 若最近写入者就是当前实例自身，说明无其他同源成员写入更新，保留当前实例自身状态（兼容单测直接覆写 rateHosts）。
	if !ok || snap.last_writer == p {
		root.shared_quota_mu.Unlock()
		return
	}
	win_copy := make(map[time.Duration]riotRateWindow, len(snap.windows))
	for per, w := range snap.windows {
		win_copy[per] = w
	}
	copied := riot_shared_host_rate{
		windows:      win_copy,
		cooldown:     snap.cooldown,
		from_headers: snap.from_headers,
	}
	root.shared_quota_mu.Unlock()

	p.limitMu.Lock()
	apply_shared_host_rate_locked(p, host, copied, now)
	p.limitMu.Unlock()
}

// merge_shared_windows_into 将 src 窗口合并到 dst，保留有效窗口代次、最大已用与最大服务端已确认下限。
func merge_shared_windows_into(dst map[time.Duration]riotRateWindow, src map[time.Duration]riotRateWindow, now time.Time) {
	for per, sw := range src {
		if !now.Before(sw.reset) {
			continue
		}
		if mw, ok := dst[per]; ok && now.Before(mw.reset) {
			mw.limit = sw.limit
			if mw.generation == 0 {
				mw.generation = sw.generation
			}
			if sw.server_confirmed > mw.server_confirmed {
				mw.server_confirmed = sw.server_confirmed
			}
			if sw.used > mw.used {
				mw.used = sw.used
			}
			if mw.used < mw.server_confirmed {
				mw.used = mw.server_confirmed
			}
			if sw.reset.After(mw.reset) {
				mw.reset = sw.reset
			}
			dst[per] = mw
		} else {
			if sw.generation == 0 {
				sw.generation = next_riot_rate_window_gen()
			}
			dst[per] = sw
		}
	}
}

// sync_source_host_quota_under_gate 在已持有同源同主机 gate.mu 下，将当前实例的 host 窗口合并进
// root.shared_host_rates[source_key+"|"+host] 并同步至同额度来源全部成员（不同主机、独立来源互不影响）。
func (p *riotProvider) sync_source_host_quota_under_gate(source_key, host string, now time.Time) map[time.Duration]uint64 {
	if p == nil || host == "" {
		return nil
	}
	root := p.root_riot_provider()
	if root == nil {
		return nil
	}
	if source_key == "" {
		source_key = p.quota_source_key()
	}
	p.limitMu.Lock()
	src_hr := p.rateHosts[host]
	if src_hr == nil {
		p.limitMu.Unlock()
		return nil
	}
	copied_windows := make(map[time.Duration]riotRateWindow, len(src_hr.app.windows))
	for period, win := range src_hr.app.windows {
		if win != nil {
			if win.generation == 0 {
				win.generation = next_riot_rate_window_gen()
			}
			copied_windows[period] = *win
		}
	}
	snap := riot_shared_host_rate{
		windows:      copied_windows,
		cooldown:     src_hr.app.cooldown,
		from_headers: src_hr.appFromHeaders,
	}
	p.limitMu.Unlock()

	rate_key := source_key + "|" + host
	root.shared_quota_mu.Lock()
	if root.shared_host_rates == nil {
		root.shared_host_rates = make(map[string]riot_shared_host_rate)
	}
	merged_wins := make(map[time.Duration]riotRateWindow, len(copied_windows))
	merged_cd := snap.cooldown
	merged_from_headers := snap.from_headers
	absorb_prev := func(key string) {
		prev, exists := root.shared_host_rates[key]
		if !exists {
			return
		}
		merge_shared_windows_into(merged_wins, prev.windows, now)
		if prev.cooldown.After(merged_cd) {
			merged_cd = prev.cooldown
		}
		merged_from_headers = merged_from_headers || prev.from_headers
	}
	absorb_prev(rate_key)
	// 若运行中由独立模式动态识别为共享 Key，一并吸收此前直连与中转在同 host 上记录的窗口状态。
	if source_key == "shared" {
		absorb_prev("direct|" + host)
		absorb_prev("relay|" + host)
	}
	merge_shared_windows_into(merged_wins, copied_windows, now)

	merged_snap := riot_shared_host_rate{
		windows:      merged_wins,
		cooldown:     merged_cd,
		from_headers: merged_from_headers,
		last_writer:  p,
	}
	root.shared_host_rates[rate_key] = merged_snap
	merged_gens := make(map[time.Duration]uint64, len(merged_wins))
	for per, mw := range merged_wins {
		merged_gens[per] = mw.generation
	}
	root.shared_quota_mu.Unlock()

	for _, member := range p.quota_source_members_by_key(source_key) {
		if member == nil {
			continue
		}
		member.limitMu.Lock()
		apply_shared_host_rate_locked(member, host, merged_snap, now)
		member.limitMu.Unlock()
	}
	return merged_gens
}

// mirror_host_quota_to_peer 按「额度来源 + 主机（host）」在原子门锁下将刚更新的应用额度同步到同来源全部成员；
// 不同主机、独立额度来源互不影响。返回该 host 合并后的各周期统一窗口代次，供调用方对齐本次预扣票据。
func (p *riotProvider) mirror_host_quota_to_peer(host string, now time.Time) map[time.Duration]uint64 {
	if p == nil || host == "" {
		return nil
	}
	gate, source_key := p.host_admission_gate(host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
	}
	return p.sync_source_host_quota_under_gate(source_key, host, now)
}

// can_overflow_relay_to_direct 判断中转额度用满时能否单次切回直连：
// 必须满足「未切换过、非共用 Key、直连未 401/403/429/网络停用、且直连在当前主机有可用额度」。
func (p *riotProvider) can_overflow_relay_to_direct(ctx context.Context, host string, now time.Time) bool {
	if p == nil || ctx.Err() != nil {
		return false
	}
	if switched, _ := ctx.Value(riot_route_switched_key{}).(bool); switched {
		return false
	}
	if fallback, _ := ctx.Value(riotFallbackAttemptKey{}).(bool); fallback {
		return false
	}
	direct_prov := p.direct_provider_for_platform()
	if direct_prov.is_relay_sharing_quota() {
		return false
	}
	if now.IsZero() {
		now = direct_prov.riotRateNow()
	}
	if _, _, ok := riotUserKeys.direct_credential_if_healthy(now); !ok {
		return false
	}
	direct_host_reserved := direct_prov.total_source_specialist_reserved_for_host(host, nil)
	direct_prov.limitMu.Lock()
	defer direct_prov.limitMu.Unlock()
	snap := direct_prov.riotAppQuotaSnapshotLocked(host, now)
	if snap.remaining-direct_host_reserved <= 0 {
		return false
	}
	if delay, scoped := direct_prov.scopedRiotDelay(ctx, now, false, isRiotBackground(ctx)); scoped && delay > 0 {
		return false
	}
	return true
}

func (p *riotProvider) try_relay_to_direct_quota_overflow(ctx context.Context) bool {
	if p == nil || !p.is_relay_instance || ctx.Err() != nil {
		return false
	}
	scope, ok := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	if !ok || scope.host == "" {
		return false
	}
	now := p.riotRateNow()
	p.limitMu.Lock()
	relay_exhausted := false
	if hr := p.rateHosts[scope.host]; hr != nil {
		if now.Before(hr.app.cooldown) {
			relay_exhausted = true
		} else {
			for period, win := range hr.app.windows {
				if period >= time.Minute && win.used >= win.limit && now.Before(win.reset) {
					relay_exhausted = true
					break
				}
			}
		}
	} else if len(p.longWindow) >= 90 && now.Before(p.longWindow[0].Add(2*time.Minute)) {
		relay_exhausted = true
	}
	p.limitMu.Unlock()
	if !relay_exhausted {
		return false
	}
	p.maybe_trigger_background_direct_probe(scope.host)
	return p.can_overflow_relay_to_direct(ctx, scope.host, now)
}

func (p *riotProvider) should_switch_exhausted_relay_to_direct(ctx context.Context, host string) bool {
	if p == nil {
		return false
	}
	direct_prov := p.direct_provider_for_platform()
	now := direct_prov.riotRateNow()
	relay := direct_prov.ensure_relay_provider()
	relay_snap := relay.riotAppQuotaSnapshot(host, now)
	relay_full := relay_snap.remaining <= 0 || riotRelays.requestErrorFor(host, "", direct_prov.region()) != nil
	if relay_snap.remaining < specialistOpponentRankMinRemaining || relay_full {
		direct_prov.maybe_trigger_background_direct_probe(host)
	}
	if !relay_full {
		return false
	}
	return direct_prov.can_overflow_relay_to_direct(ctx, host, now)
}

func (p *riotProvider) direct_fallback_from_relay(ctx context.Context, host, path string, query url.Values, out any, max_bytes int64) error {
	direct_prov := p.direct_provider_for_platform()
	now := direct_prov.riotRateNow()
	direct_key, direct_source, ok := riotUserKeys.direct_credential_if_healthy(now)
	if !ok {
		return errThrottled
	}
	direct_prov.routeRecord(map[string]any{
		"event":           "riot_route_switch",
		"from":            "relay",
		"to":              "direct",
		"reason":          "relay-quota-overflow",
		"source":          direct_source,
		"same_credential": false,
	})
	direct_ctx := context.WithValue(ctx, riot_route_switched_key{}, true)
	direct_ctx = context.WithValue(direct_ctx, riotFallbackAttemptKey{}, true)
	direct_ctx = context.WithValue(direct_ctx, riotRouteKey{}, "direct")
	direct_ctx = context.WithValue(direct_ctx, riotPinnedCredentialKey{}, riotPinnedCredential{key: direct_key, source: direct_source})
	return direct_prov.getScopedPUUID(direct_ctx, host, path, query, out, max_bytes)
}

// maybe_trigger_background_direct_probe 在直连因网络故障停用期间，当中转剩余额度 < 40 或中转本地额度已满时，
// 在后台单飞探测一次直连（超时最多 3 秒，两次探测至少间隔 10 秒），成功立即恢复直连，绝不阻塞当前业务请求。
func (p *riotProvider) maybe_trigger_background_direct_probe(host string) {
	if p == nil {
		return
	}
	direct_prov := p.direct_provider_for_platform()
	if direct_prov.champions == nil {
		return
	}
	s := riotUserKeys
	s.mu.Lock()
	now := s.authNowLocked()
	emb_key := riotEmbeddedKey()
	has_user_or_env := strings.TrimSpace(s.key) != ""
	if emb_key == "" || has_user_or_env || (s.embeddedRejected && now.Before(s.authUntil)) {
		s.mu.Unlock()
		return
	}
	cooling, reason, _ := embeddedRouteCooldownLocked(s, now)
	net_disabled := (cooling && reason == riotRouteReasonNetwork) || s.networkFailures >= 3
	if !net_disabled || s.probing || (!s.last_probe_at.IsZero() && now.Sub(s.last_probe_at) < 10*time.Second) {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	if host == "" {
		host = direct_prov.clusterHost()
	}
	relay := direct_prov.ensure_relay_provider()
	relay_snap := relay.riotAppQuotaSnapshot(host, now)
	relay_rem := max(0, relay_snap.remaining-relay.total_source_specialist_reserved_for_host(host, nil))
	relay_err := riotRelays.requestErrorFor(host, "", direct_prov.region())
	if relay_rem >= specialistOpponentRankMinRemaining && relay_err == nil {
		return
	}

	s.mu.Lock()
	now = s.authNowLocked()
	cooling, reason, _ = embeddedRouteCooldownLocked(s, now)
	net_disabled = (cooling && reason == riotRouteReasonNetwork) || s.networkFailures >= 3
	if !net_disabled || s.probing || (!s.last_probe_at.IsZero() && now.Sub(s.last_probe_at) < 10*time.Second) {
		s.mu.Unlock()
		return
	}
	s.probing = true
	s.last_probe_at = now
	probe_done := make(chan struct{})
	s.probe_done = probe_done
	s.mu.Unlock()

	probe_host := direct_prov.platformHost()
	goSafe("riot-direct-bg-probe", func() {
		defer close(probe_done)
		probe_ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probe_url := "https://" + probe_host + "/lol/status/v4/platform-data"
		req, req_err := http.NewRequestWithContext(probe_ctx, http.MethodGet, probe_url, nil)
		var probe_ok bool
		if req_err == nil {
			req.Header.Set("X-Riot-Token", emb_key)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "Deep-Legends/"+version)
			scope := riotRequestRateScope(probe_host, "/lol/status/v4/platform-data")
			direct_prov.beginRiotRateRequest(scope)
			resp, do_err := riotHTTPClientWithoutRedirects(direct_prov.champions.httpClient()).Do(req)
			if do_err != nil {
				direct_prov.observeRiotRate(scope, nil, 0)
			} else {
				direct_prov.observeRiotRate(scope, resp.Header, resp.StatusCode)
				_, _ = readLimited(resp.Body, 64<<10)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusTooManyRequests {
					probe_ok = true
				}
			}
		}
		s.mu.Lock()
		s.probing = false
		if probe_ok {
			was_disabled := s.networkFailures > 0
			s.networkFailures = 0
			s.network_disable_count = 0
			s.last_network_failure_at = time.Time{}
			setEmbeddedRouteCooldownLocked(s, time.Time{}, "")
			s.mu.Unlock()
			if was_disabled {
				direct_prov.routeRecord(map[string]any{"event": "riot_route_switch", "from": "relay", "to": "direct", "reason": "probe_recovered"})
			}
			return
		}
		// 提前后台探测失败时不提前放大正在进行中的 30s/60s 冷却；仅当原冷却已到期时推进到下一档递增停用。
		cur_t := s.authNowLocked()
		still_cooling, _, _ := embeddedRouteCooldownLocked(s, cur_t)
		if !still_cooling && s.networkFailures >= 3 {
			s.network_disable_count++
			setEmbeddedRouteCooldownLocked(s, cur_t.Add(direct_network_cooldown_duration(s.network_disable_count)), riotRouteReasonNetwork)
		}
		s.mu.Unlock()
	})
}

func (p *riotProvider) has_seeded_root_limiter_bucket(host string) bool {
	if p == nil {
		return false
	}
	direct_prov := p.direct_provider_for_platform()
	direct_prov.platformMu.Lock()
	has_relay_prov := direct_prov.relayProvider != nil
	direct_prov.platformMu.Unlock()
	if has_relay_prov {
		return false
	}
	direct_prov.limitMu.Lock()
	defer direct_prov.limitMu.Unlock()
	return direct_prov.rateHosts[host] != nil || len(direct_prov.longWindow) > 0 || len(direct_prov.shortWindow) > 0
}

// specialist_route_quota 计算当前实际会使用的线路及直连/中转双端剩余额度。
func (p *riotProvider) specialist_route_quota(host string, now time.Time, background bool) specialist_quota_view {
	if p == nil {
		snap := riotQuotaSnapshot{limit: 100, remaining: 100}
		return specialist_quota_view{route: "direct", snap: snap, effective_rem: 100, direct_remaining: 100}
	}
	direct_prov := p.direct_provider_for_platform()
	root := p.root_riot_provider()
	if host == "" {
		host = direct_prov.clusterHost()
	}
	if now.IsZero() {
		now = direct_prov.riotRateNow()
	}
	direct_prov.platformMu.Lock()
	has_existing_relay_prov := direct_prov.relayProvider != nil
	direct_prov.platformMu.Unlock()
	has_seeded_root_bucket := direct_prov.has_seeded_root_limiter_bucket(host)

	direct_configured := riotUserKeys.has_configured_direct_credential(now)
	// 兼容未挂载 champions 客户端或未配置凭据但直接在根 provider 预置了 rateHosts 的纯内存单测。
	if !direct_configured && !has_existing_relay_prov && (direct_prov.champions == nil || has_seeded_root_bucket) {
		direct_configured = true
	}
	_, _, direct_healthy := riotUserKeys.direct_credential_if_healthy(now)
	direct_snap := direct_prov.riotAppQuotaSnapshot(host, now)
	direct_res := direct_prov.total_source_specialist_reserved_for_host(host, nil)

	relay_configured := len(configuredRiotRelays()) > 0 && direct_prov.champions != nil
	var relay_prov *riotProvider
	var relay_snap riotQuotaSnapshot
	relay_res := 0
	relay_healthy := false
	if relay_configured {
		relay_prov = direct_prov.ensure_relay_provider()
		relay_snap = relay_prov.riotAppQuotaSnapshot(host, now)
		relay_res = relay_prov.total_source_specialist_reserved_for_host(host, nil)
		if !riotRelays.unavailable() && riotRelays.requestErrorFor(host, "", direct_prov.region()) == nil {
			relay_healthy = true
		} else {
			relay_snap.remaining = 0
		}
	}

	shared := root.is_relay_sharing_quota()
	direct_rem_diag := 0
	relay_rem_diag := 0
	total_host_res := direct_res
	if shared {
		// 共享模式下 direct_res 已按同一额度来源汇总本 host 的全家族（直连+中转）预占，绝不混入其他 host。
		base_rem := direct_snap.remaining
		if relay_configured && (!direct_configured || relay_snap.remaining < base_rem) {
			base_rem = relay_snap.remaining
		}
		combined_rem := max(0, base_rem-total_host_res)
		if direct_configured {
			direct_rem_diag = combined_rem
		}
		if relay_configured {
			relay_rem_diag = combined_rem
		}
	} else {
		if direct_configured {
			direct_rem_diag = max(0, direct_snap.remaining-direct_res)
		}
		if relay_configured {
			relay_rem_diag = max(0, relay_snap.remaining-relay_res)
		}
	}

	_, eff_source := riotUserKeys.effective()
	active_route := "direct"
	if p.is_relay_instance && !shared && relay_prov != nil {
		// 显式通过独立额度中转实例发起预占或查询时，归属保留在该中转来源上。
		active_route = "relay"
	} else {
		switch eff_source {
		case "relay":
			if relay_configured && (has_existing_relay_prov || !has_seeded_root_bucket) {
				active_route = "relay"
			}
		case "embedded":
			riotUserKeys.mu.Lock()
			cooling, reason, _ := embeddedRouteCooldownLocked(riotUserKeys, now)
			net_tripped := riotUserKeys.networkFailures >= 3
			probing := riotUserKeys.probing
			riotUserKeys.mu.Unlock()
			if cooling {
				if reason == riotRouteReasonNetwork {
					active_route = "relay"
				} else if reason == riotRouteReasonRateLimit && !shared && riotRelayRecentlyHealthy() && riotRelayMedianFastEnough() {
					active_route = "relay"
				}
			} else if net_tripped && probing {
				active_route = "relay"
			}
		}

		if active_route == "direct" && !background && !shared && (eff_source == "user" || eff_source == "embedded") {
			if direct_snap.remaining <= 0 && relay_healthy && riotRelayRecentlyHealthy() && riotRelayMedianFastEnough() && relay_rem_diag > 0 {
				active_route = "relay"
			}
		} else if active_route == "relay" && !shared && relay_rem_diag <= 0 && direct_healthy && direct_rem_diag > 0 {
			active_route = "direct"
		}
	}

	if active_route == "relay" && relay_prov != nil {
		if relay_rem_diag < specialistOpponentRankMinRemaining {
			direct_prov.maybe_trigger_background_direct_probe(host)
		}
		used := relay_snap.used + relay_res
		if shared {
			used = max(direct_snap.used, relay_snap.used) + total_host_res
		}
		return specialist_quota_view{
			route:            "relay",
			owner:            relay_prov,
			snap:             relay_snap,
			effective_used:   used,
			effective_rem:    relay_rem_diag,
			direct_remaining: direct_rem_diag,
			relay_remaining:  relay_rem_diag,
		}
	}
	used := direct_snap.used + direct_res
	if shared {
		used = max(direct_snap.used, relay_snap.used) + total_host_res
	}
	return specialist_quota_view{
		route:            "direct",
		owner:            direct_prov,
		snap:             direct_snap,
		effective_used:   used,
		effective_rem:    direct_rem_diag,
		direct_remaining: direct_rem_diag,
		relay_remaining:  relay_rem_diag,
	}
}

func (p *riotProvider) effective_specialist_quota_snapshot(host string, now time.Time) riotQuotaSnapshot {
	view := p.specialist_route_quota(host, now, false)
	snap := view.snap
	snap.remaining = view.effective_rem
	snap.used = view.effective_used
	return snap
}

func (p *riotProvider) has_healthy_alternate_quota_route(current_route, host string, now time.Time, background bool) bool {
	if p == nil || background || p.is_relay_sharing_quota() {
		return false
	}
	direct_prov := p.direct_provider_for_platform()
	if current_route == "direct" {
		_, src := riotUserKeys.effective()
		if src != "user" && src != "embedded" {
			return false
		}
		if !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() || riotRelays.unavailable() || riotRelays.requestErrorFor(host, "", direct_prov.region()) != nil {
			return false
		}
		relay := direct_prov.ensure_relay_provider()
		rsnap := relay.riotAppQuotaSnapshot(host, now)
		return rsnap.remaining-relay.total_source_specialist_reserved_for_host(host, nil) > specialistVisibleSkillReserve
	}
	if _, _, ok := riotUserKeys.direct_credential_if_healthy(now); !ok {
		return false
	}
	dsnap := direct_prov.riotAppQuotaSnapshot(host, now)
	return dsnap.remaining-direct_prov.total_source_specialist_reserved_for_host(host, nil) > specialistVisibleSkillReserve
}

// max_available_specialist_quota 返回当前所有可用线路中剩余额度最多的一条线路的剩余次数与预计恢复到 >=40 的最早时刻。
func (p *riotProvider) max_available_specialist_quota(host string, now time.Time) (int, time.Time) {
	if p == nil {
		return 100, time.Time{}
	}
	direct_prov := p.direct_provider_for_platform()
	if host == "" {
		host = direct_prov.clusterHost()
	}
	if now.IsZero() {
		now = direct_prov.riotRateNow()
	}
	view := direct_prov.specialist_route_quota(host, now, false)
	if direct_prov.is_relay_sharing_quota() {
		return view.effective_rem, view.snap.resetAt
	}
	best_rem := view.effective_rem
	earliest_recover := view.snap.resetAt
	_, _, direct_healthy := riotUserKeys.direct_credential_if_healthy(now)
	if direct_healthy && view.direct_remaining > best_rem {
		best_rem = view.direct_remaining
	} else if !direct_healthy && view.direct_remaining >= specialistOpponentRankMinRemaining {
		riotUserKeys.mu.Lock()
		cooling, reason, _ := embeddedRouteCooldownLocked(riotUserKeys, now)
		until := riotUserKeys.routeUntil
		riotUserKeys.mu.Unlock()
		if cooling && reason == riotRouteReasonNetwork && until.After(now) && (earliest_recover.IsZero() || until.Before(earliest_recover)) {
			earliest_recover = until
		}
	}
	_, src := riotUserKeys.effective()
	relay_usable := len(configuredRiotRelays()) > 0 && !riotRelays.unavailable() && riotRelays.requestErrorFor(host, "", direct_prov.region()) == nil
	if relay_usable && (src == "relay" || !direct_healthy || ((src == "user" || src == "embedded") && riotRelayRecentlyHealthy() && riotRelayMedianFastEnough())) {
		if view.relay_remaining > best_rem {
			best_rem = view.relay_remaining
		}
		relay_snap := direct_prov.ensure_relay_provider().riotAppQuotaSnapshot(host, now)
		if relay_snap.resetAt.After(now) && (earliest_recover.IsZero() || relay_snap.resetAt.Before(earliest_recover)) {
			earliest_recover = relay_snap.resetAt
		}
	}
	return best_rem, earliest_recover
}

// A route decision, not a reservation. It never consumes local tokens and never
// installs a sticky relay cooldown, so the first recovered request goes direct.
func (p *riotProvider) tryRiotQuotaOverflow(ctx context.Context) bool {
	if p == nil || p.is_relay_instance || p.is_relay_sharing_quota() {
		return false
	}
	if switched, _ := ctx.Value(riot_route_switched_key{}).(bool); switched {
		return false
	}
	if fallback, _ := ctx.Value(riotFallbackAttemptKey{}).(bool); fallback {
		return false
	}
	_, source := riotRequestCredential(ctx)
	if ctx.Err() != nil || isRiotBackground(ctx) || source != "user" && source != "embedded" {
		return false
	}
	scope, ok := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	if !ok {
		return false
	}
	p.limitMu.Lock()
	now := p.riotRateNow()
	var until time.Time
	if host := p.rateHosts[scope.host]; host != nil && !now.Before(host.app.cooldown) {
		for period, window := range host.app.windows {
			if period >= time.Minute && window.used >= window.limit && now.Before(window.reset) && window.reset.After(until) {
				until = window.reset
			}
		}
	} else if host == nil && len(p.longWindow) >= 90 {
		// Conservative pre-header budget is also a local application window.
		reset := p.longWindow[0].Add(2 * time.Minute)
		if now.Before(reset) {
			until = reset
		}
	}
	p.limitMu.Unlock()
	if until.IsZero() || !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() {
		return false
	}
	relay := p.ensure_relay_provider()
	if relay != nil {
		relay_snap := relay.riotAppQuotaSnapshot(scope.host, now)
		if relay_snap.remaining <= 0 {
			return false
		}
	}
	p.limitMu.Lock()
	if p.quotaOverflowWindows == nil {
		p.quotaOverflowWindows = make(map[string]time.Time)
	}
	for host, reset := range p.quotaOverflowWindows {
		if !now.Before(reset) {
			delete(p.quotaOverflowWindows, host)
		}
	}
	emit := !p.quotaOverflowWindows[scope.host].Equal(until)
	p.quotaOverflowWindows[scope.host] = until
	p.limitMu.Unlock()
	if emit {
		// The relay uses its own server-side Secret. No direct token is forwarded.
		p.routeRecord(map[string]any{"event": "riot_route_switch", "from": "direct", "to": "relay", "reason": "quota-overflow", "source": source, "same_credential": false})
	}
	return true
}

func riotRelayRecentlyHealthy() bool {
	s := riotRelays
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	if s.active == "" || s.lastSuccess.IsZero() || now.Sub(s.lastSuccess) >= 10*time.Minute || s.requestErrorLocked() != nil {
		return false
	}
	origins := configuredRiotRelays()
	return s.config == strings.Join(origins, "\n") && len(origins) > 0
}

// 仅当中转独立近期滚动窗口（10 分钟内、最多 20 个样本）已有至少 3 个样本
// 且中位首字节耗时严格低于 1.5 秒时，才允许额度溢出改走中转。
func riotRelayMedianFastEnough() bool {
	const (
		minSamples    = 3
		maxMedianCost = 1500 * time.Millisecond
	)
	riotRelays.mu.Lock()
	defer riotRelays.mu.Unlock()
	now := riotRelays.nowLocked()
	riotRelays.pruneRecentRelayTTFBLocked(now)
	if len(riotRelays.recentTTFB) < minSamples {
		return false
	}
	recent := make([]float64, len(riotRelays.recentTTFB))
	for i, sample := range riotRelays.recentTTFB {
		recent[i] = sample.ttfbMS
	}
	sort.Float64s(recent)
	median := time.Duration(recent[len(recent)/2] * float64(time.Millisecond))
	return median < maxMedianCost
}

type riotForegroundState struct {
	sync.Mutex
	active           int
	resumeAt         time.Time
	now              func() time.Time
	visibilityKnown  bool
	directoryVisible bool
}

func (s *riotForegroundState) nowLocked() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func beginRiotForeground(p *riotProvider) func() {
	if p.foreground == nil {
		return func() {}
	}
	riotForeground := p.foreground
	riotForeground.Lock()
	riotForeground.active++
	riotForeground.Unlock()
	return func() {
		riotForeground.Lock()
		riotForeground.active--
		if riotForeground.active == 0 {
			riotForeground.resumeAt = riotForeground.nowLocked().Add(5 * time.Second)
		}
		riotForeground.Unlock()
	}
}
func (p *riotProvider) waitForRiotForeground(ctx context.Context) error {
	defer startRiotTimingProbe(ctx, "foreground_wait")()
	if p.foreground == nil {
		return nil
	}
	riotForeground := p.foreground
	proOwned := ctx.Value(proBackgroundGateKey{}) != nil
	bounded := isRiotBackground(ctx) && !proOwned
	riotForeground.Lock()
	yieldUntil := riotForeground.nowLocked().Add(3 * time.Second)
	riotForeground.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return riotInternalWaitError(err)
		}
		riotForeground.Lock()
		active, until := riotForeground.active, riotForeground.resumeAt
		now := riotForeground.nowLocked()
		hidden := proOwned && riotForeground.visibilityKnown && !riotForeground.directoryVisible
		riotForeground.Unlock()
		// Overview verification is low priority, not directory-owned. After a
		// bounded yield it continues through the stricter background limiter.
		if bounded && !hidden && !now.Before(yieldUntil) {
			return nil
		}
		if !hidden && active == 0 && !now.Before(until) {
			return nil
		}
		delay := 100 * time.Millisecond
		if !hidden && active == 0 {
			delay = until.Sub(now)
		}
		if bounded {
			delay = min(delay, yieldUntil.Sub(now))
		}
		wait := waitRiotDelay
		if controlled, ok := ctx.Value(riotForegroundWaitKey{}).(func(context.Context, time.Duration) error); ok {
			wait = controlled
		}
		if err := wait(ctx, delay); err != nil {
			return riotInternalWaitError(err)
		}
	}
}
func riotRequestCredential(ctx context.Context) (string, string) {
	if route, _ := ctx.Value(riotRouteKey{}).(string); route == "relay" {
		return "", "relay"
	}
	if credential, ok := ctx.Value(riotPinnedCredentialKey{}).(riotPinnedCredential); ok {
		return credential.key, credential.source
	}
	return riotUserKeys.effective()
}
func riotCancelReason(ctx context.Context) string {
	if cause := context.Cause(ctx); cause != nil && cause.Error() == "superseded" {
		return "superseded"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	if ctx.Err() != nil {
		return "tab_closed"
	}
	return ""
}
func riotRequestEvent(record func(map[string]any), ctx context.Context, route, category, entry string, status int, ttfb, total, queued time.Duration, bytes int, attempt int) {
	if record == nil {
		return
	}
	// Platform health and spectator lookups share the summoner control bucket.
	if category == "other" || category == "spectator" {
		category = "summoner"
	}
	proxy, stage := "none", ""
	if trace, ok := ctx.Value(networkTraceKey{}).(*networkTrace); ok {
		proxy, stage = trace.proxy, trace.stage
	}
	shape, _ := ctx.Value(riotRequestPathKey{}).(string)
	source, _ := ctx.Value(riotRequestSourceKey{}).(string)
	if source == "" {
		source = "overview"
	}
	record(map[string]any{"path_shape": shape, "source": source, "proxy": proxy, "error_stage": stage, "event": "riot_request", "route": route, "category": category, "entry": entry, "status": status, "ttfb_ms": ttfb.Milliseconds(), "total_ms": total.Milliseconds(), "bytes": bytes, "queued_ms": queued.Milliseconds(), "attempt": attempt, "cancelled": ctx.Err() != nil, "cancel_reason": riotCancelReason(ctx), "foreground": !isRiotBackground(ctx)})
}
func (p *riotProvider) routeRecord(event map[string]any) {
	if p.champions != nil && p.champions.diag != nil {
		p.champions.diag(event)
	}
}
func (p *riotProvider) relayFallback(ctx context.Context, host, path string, query url.Values, out any, max int64) error {
	relay := p.ensure_relay_provider()
	p.maybe_trigger_background_direct_probe(host)
	if p.should_switch_exhausted_relay_to_direct(ctx, host) {
		return p.direct_fallback_from_relay(ctx, host, path, query, out, max)
	}
	ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
	ctx = context.WithValue(ctx, riotFallbackAttemptKey{}, true)
	ctx = context.WithValue(ctx, riot_route_switched_key{}, true)
	return relay.getScopedPUUID(ctx, host, path, query, out, max)
}

const (
	riotRouteReasonRateLimit = "rate-limit"
	riotRouteReasonNetwork   = "network"
)

var (
	riotRouteReasonsMu sync.Mutex
	riotRouteReasons   = map[*riotKeyStore]string{}
)

// embeddedRouteCooldownLocked 返回当前内置 Key 是否处于真实冷却期、冷却原因和剩余时长。
// 严格排除 80% 额度遥测提示（routeUntil == quotaWindowAt + 120s）。调用方必须已持有 s.mu。
func embeddedRouteCooldownLocked(s *riotKeyStore, now time.Time) (bool, string, time.Duration) {
	if s == nil || s.routeUntil.IsZero() || !now.Before(s.routeUntil) {
		return false, "", 0
	}
	quotaHint := !s.quotaWindowAt.IsZero() && s.routeUntil.Equal(s.quotaWindowAt.Add(120*time.Second))
	if quotaHint {
		return false, "", 0
	}
	riotRouteReasonsMu.Lock()
	reason := riotRouteReasons[s]
	riotRouteReasonsMu.Unlock()
	if reason == "" {
		if s.networkFailures >= 3 {
			reason = riotRouteReasonNetwork
		} else {
			reason = riotRouteReasonRateLimit
		}
	}
	return true, reason, s.routeUntil.Sub(now)
}

func setEmbeddedRouteCooldownLocked(s *riotKeyStore, until time.Time, reason string) {
	s.routeUntil = until
	riotRouteReasonsMu.Lock()
	if until.IsZero() || reason == "" {
		delete(riotRouteReasons, s)
	} else {
		for k := range riotRouteReasons {
			if k != s && k != riotUserKeys {
				delete(riotRouteReasons, k)
			}
		}
		riotRouteReasons[s] = reason
	}
	riotRouteReasonsMu.Unlock()
}

func embeddedRateLimitCooldownError(remaining time.Duration) error {
	seconds := max(1, int(math.Ceil(remaining.Seconds())))
	return fmt.Errorf("%w: %w", errThrottled, &riotStatusError{
		status:     http.StatusTooManyRequests,
		retryAfter: seconds,
		message:    fmt.Sprintf("韩服查询额度正在恢复，请约 %d 秒后重试；已加载的战绩仍可查看", seconds),
	})
}

func (p *riotProvider) getLimited(ctx context.Context, host, path string, query url.Values, out any, max int64) error {
	if route, _ := ctx.Value(riotRouteKey{}).(string); route != "" {
		if route == "relay" {
			if p.should_switch_exhausted_relay_to_direct(ctx, host) {
				return p.direct_fallback_from_relay(ctx, host, path, query, out, max)
			}
			// Explicit identity retries keep their cache owner but must use the
			// relay's admission state, not the exhausted direct credential bucket.
			relay := p.ensure_relay_provider()
			p.maybe_trigger_background_direct_probe(host)
			return relay.getScopedPUUID(ctx, host, path, query, out, max)
		}
		// pinned 上下文在真正 429 冷却且中转不达标时，不能绕过冷却直接打上游，本地直接拒绝。
		_, source := riotRequestCredential(ctx)
		if source == "embedded" && !isRiotBackground(ctx) {
			s := riotUserKeys
			s.mu.Lock()
			cooling, reason, remaining := embeddedRouteCooldownLocked(s, s.authNowLocked())
			s.mu.Unlock()
			if cooling && reason == riotRouteReasonRateLimit {
				if p.is_relay_sharing_quota() || !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() {
					return embeddedRateLimitCooldownError(remaining)
				}
			}
		}
		return p.getScopedPUUID(ctx, host, path, query, out, max)
	}
	_, source := riotUserKeys.effective()
	if source == "relay" {
		if p.has_seeded_root_limiter_bucket(host) {
			return p.getScopedPUUID(ctx, host, path, query, out, max)
		}
		if p.should_switch_exhausted_relay_to_direct(ctx, host) {
			return p.direct_fallback_from_relay(ctx, host, path, query, out, max)
		}
		relay := p.ensure_relay_provider()
		return relay.getScopedPUUID(ctx, host, path, query, out, max)
	}
	if source != "embedded" {
		return p.getScopedPUUID(ctx, host, path, query, out, max)
	}
	if isRiotBackground(ctx) {
		// Background jobs retain local low-priority admission; only interactive
		// work may overflow an exhausted application window to the relay.
		return p.getScopedPUUID(ctx, host, path, query, out, max)
	}
	s := riotUserKeys
	s.mu.Lock()
	now_t := s.authNowLocked()
	cooldown, cooldownReason, cooldownRemaining := embeddedRouteCooldownLocked(s, now_t)
	probe := s.networkFailures >= 3 && !cooldown
	s.mu.Unlock()
	if cooldown {
		if cooldownReason == riotRouteReasonRateLimit {
			// 真正 429 冷却期内每次都复查中转健康与速度（共用同一 Key 时中转同样无额外额度）；不达标则本地拒绝。
			if p.is_relay_sharing_quota() || !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() {
				return embeddedRateLimitCooldownError(cooldownRemaining)
			}
		} else if cooldownReason == riotRouteReasonNetwork {
			p.maybe_trigger_background_direct_probe(host)
		}
		return p.relayFallback(ctx, host, path, query, out, max)
	}
	if probe {
		s.mu.Lock()
		if s.probing {
			s.mu.Unlock()
			return p.relayFallback(ctx, host, path, query, out, max)
		}
		s.probing = true
		s.last_probe_at = s.authNowLocked()
		s.mu.Unlock()
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		probe_direct_ctx := context.WithValue(probeCtx, riotRouteKey{}, "direct")
		probe_direct_ctx = context.WithValue(probe_direct_ctx, riot_route_switched_key{}, true)
		var status any
		err := p.getLimitedRoute(probe_direct_ctx, p.platformHost(), "/lol/status/v4/platform-data", nil, &status, max)
		cancel()
		s.mu.Lock()
		s.probing = false
		if err == nil {
			s.networkFailures = 0
			s.network_disable_count = 0
			s.last_network_failure_at = time.Time{}
			setEmbeddedRouteCooldownLocked(s, time.Time{}, "")
		} else {
			s.network_disable_count++
			cur_now := s.authNowLocked()
			setEmbeddedRouteCooldownLocked(s, cur_now.Add(direct_network_cooldown_duration(s.network_disable_count)), riotRouteReasonNetwork)
		}
		s.mu.Unlock()
		if err != nil {
			return p.relayFallback(ctx, host, path, query, out, max)
		}
		p.routeRecord(map[string]any{"event": "riot_route_switch", "from": "relay", "to": "direct", "reason": "probe_recovered"})
	}
	start_epoch, started_at := s.begin_direct_attempt()
	outer_direct_accounting := true
	err := p.get_scoped_puuid_tracked(ctx, host, path, query, out, max, &outer_direct_accounting)
	if !outer_direct_accounting {
		// 身份解析阶段错误、内层已切实际中转或本地配额溢出内部转发中转，均原样返回，避免误清零熔断或重复记账/中转。
		return err
	}
	// Local quota is not an upstream rejection. Admission already checked
	// relay health; do not let the legacy embedded 429 fallback bypass it.
	if errors.Is(err, errThrottled) {
		return err
	}
	var status *riotStatusError
	if errors.As(err, &status) {
		if status.puuidMismatch {
			return p.relayFallback(ctx, host, path, query, out, max)
		}
		if status.status == 401 || status.status == 403 {
			s.mu.Lock()
			rejected := s.embeddedRejected
			s.mu.Unlock()
			if !rejected {
				return err
			}
			return p.relayFallback(ctx, host, path, query, out, max)
		}
		if status.status == 429 {
			if p.is_relay_sharing_quota() || !riotRelayRecentlyHealthy() || !riotRelayMedianFastEnough() {
				return fmt.Errorf("%w: %w", errThrottled, status)
			}
			s.mu.Lock()
			setEmbeddedRouteCooldownLocked(s, s.authNowLocked().Add(time.Duration(status.retryAfter)*time.Second), riotRouteReasonRateLimit)
			s.mu.Unlock()
			p.routeRecord(map[string]any{"event": "riot_quota_guard", "priority": riotPriority(ctx), "action": "relay", "window_s": status.retryAfter})
			return p.relayFallback(ctx, host, path, query, out, max)
		}
		return err
	}
	if err == nil || errors.Is(err, errRiotNotFound) {
		s.note_direct_network_success()
		return err
	}
	if ctx.Err() != nil {
		return err
	}
	var internal *riotInternalWaitTimeout
	if errors.As(err, &internal) {
		return err
	}
	// Only network/read failures switch routes; successful error responses retain their meaning.
	if !strings.Contains(err.Error(), "无法连接 Riot") && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return err
	}
	s.note_direct_network_failure(start_epoch, started_at)
	p.routeRecord(map[string]any{"event": "riot_route_switch", "from": "direct", "to": "relay", "reason": "network"})
	return p.relayFallback(ctx, host, path, query, out, max)
}
func (p *riotProvider) observeEmbeddedQuota(header http.Header, status int, contexts ...context.Context) {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	_, source := riotUserKeys.effective()
	if source != "embedded" {
		return
	}
	limit := 100
	for _, pair := range strings.Split(header.Get("X-App-Rate-Limit"), ",") {
		parts := strings.Split(strings.TrimSpace(pair), ":")
		if len(parts) == 2 && parts[1] == "120" {
			if n, _ := strconv.Atoi(parts[0]); n > 0 {
				limit = n
			}
		}
	}
	for _, pair := range strings.Split(header.Get("X-App-Rate-Limit-Count"), ",") {
		parts := strings.Split(strings.TrimSpace(pair), ":")
		if len(parts) != 2 || parts[1] != "120" {
			continue
		}
		count, _ := strconv.Atoi(parts[0])
		riotUserKeys.mu.Lock()
		if riotUserKeys.quotaWindowAt.IsZero() || time.Since(riotUserKeys.quotaWindowAt) >= 120*time.Second {
			riotUserKeys.quotaWindowAt = time.Now()
		}
		until := riotUserKeys.quotaWindowAt.Add(120 * time.Second)
		wait := time.Until(until)
		relay, direct := riotRouteMedianCosts()
		nearQuota := count*5 >= limit*4
		if nearQuota {
			riotUserKeys.routeUntil = until
		}
		riotUserKeys.mu.Unlock()
		if count*5 >= limit*4 {
			p.routeRecord(map[string]any{"event": "riot_quota_guard", "priority": riotPriority(ctx), "count": count, "limit": limit, "window_s": 120, "action": "local-admission", "wait_ms": wait.Milliseconds(), "relay_median_ms": relay.Milliseconds(), "direct_median_ms": direct.Milliseconds()})
		}
	}

}

func riotAttemptBudget(path string) time.Duration {
	if strings.HasSuffix(path, "/ids") {
		return 8 * time.Second
	}
	return 15 * time.Second
}

func riotRouteMedianCosts() (time.Duration, time.Duration) {
	riotRelays.mu.Lock()
	defer riotRelays.mu.Unlock()
	median := func(label string, fallback time.Duration) time.Duration {
		entry := riotRelays.entrySummaries[label]
		if entry == nil || len(entry.TTFBMillis) < 3 {
			return fallback
		}
		values := append([]float64(nil), entry.TTFBMillis[max(0, len(entry.TTFBMillis)-20):]...)
		sort.Float64s(values)
		return time.Duration(values[len(values)/2] * float64(time.Millisecond))
	}
	return median("A", 8*time.Second), median("direct", 500*time.Millisecond)
}

func riotPriority(ctx context.Context) string {
	if isRiotBackground(ctx) {
		return "background"
	}
	return "foreground"
}
