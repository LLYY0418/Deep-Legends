package main

// riot_api.go 通过 Riot Games 官方开发者 API 查询韩服（KR）玩家的
// 生涯、段位、熟练度与最近战绩，并复用 gameplay.go 的聚合与匿名引用
// 机制，让韩服玩家在总览页获得与国服玩家一致的展示。
//
// 官方 API 不覆盖国服（腾讯运营的服务器不在 Riot 公开平台列表中），
// 国服玩家仍然只能通过本机已登录的客户端查询。
//
// 请求只发往固定的 Riot 官方域名，只携带 API Key 与被查询的 Riot ID，
// 不附带本机账号、Cookie 或客户端令牌；网络代理设置与“英雄数据网络”共用。

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// Runtime credentials: environment → user-saved Key → built-in relay → none.
// Legacy cipher helpers remain for old private-version upgrade migration and
// the embedded-key build gate. Embedded credentials are no longer a runtime
// fallback; public packages must still contain no embedded Key.
// ============================================================================
var riotAPIKeyCipher = ""

var riotAPIKey = ""

var errRiotKeyMissing = errors.New("未配置 Riot Key")

// riotCipherKey 由分散的固定片段派生解密密钥；仅用于混淆，见上方说明。
func riotCipherKey() []byte {
	parts := []string{"deep", "legends", "hexcore", "loot", "kr-riot-channel", "v1"}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return sum[:]
}

func encryptRiotKey(plain string) (string, error) {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return "", errors.New("key 不能为空")
	}
	block, err := aes.NewCipher(riotCipherKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptRiotKeyCipher(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(riotCipherKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) <= gcm.NonceSize() {
		return "", errors.New("riot key 密文长度无效")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("riot key 密文无法解密，请用 -encrypt-riot-key 重新生成")
	}
	return string(plain), nil
}

var riotEmbeddedKey = sync.OnceValue(func() string {
	if riotAPIKeyCipher != "" {
		if plain, err := decryptRiotKeyCipher(riotAPIKeyCipher); err == nil {
			return strings.TrimSpace(plain)
		}
	}
	return strings.TrimSpace(riotAPIKey)
})

const (
	riotRegionKR    = "kr"
	riotResponseMax = 4 << 20
	// 对局时间线包含逐帧事件（击杀伤害明细等），体积远大于常规接口。
	riotTimelineResponseMax = 16 << 20
	riotMatchCacheMax       = 600
)

var errRiotNotFound = errors.New("riot: not found")
var errThrottled = errors.New("riot: throttled")

type riotQueueDeadlineKey struct{}

// 允许调用方指定账号 puuid 缓存 TTL（例如绝活哥存盘 7 天）。
type riotAccountTTLKey struct{}

// 用于统计单次绝活哥会话实际发出的上游 Riot 请求次数（命中缓存不计入）。
type specialistQuotaCounterKey struct{}
type specialistQuotaCounter struct {
	requests atomic.Int64
}

func withSpecialistQuotaCounter(ctx context.Context, counter *specialistQuotaCounter) context.Context {
	if counter == nil {
		return ctx
	}
	return context.WithValue(ctx, specialistQuotaCounterKey{}, counter)
}

func specialistQuotaCounterFromContext(ctx context.Context) *specialistQuotaCounter {
	counter, _ := ctx.Value(specialistQuotaCounterKey{}).(*specialistQuotaCounter)
	return counter
}

func withRiotAccountTTL(ctx context.Context, ttl time.Duration) context.Context {
	if ttl <= 0 {
		return ctx
	}
	return context.WithValue(ctx, riotAccountTTLKey{}, ttl)
}

func riotAccountTTLFromContext(ctx context.Context) time.Duration {
	if ttl, ok := ctx.Value(riotAccountTTLKey{}).(time.Duration); ok && ttl > 0 {
		return ttl
	}
	return 24 * time.Hour
}

type riotQuotaSnapshot struct {
	used      int
	limit     int
	remaining int
	resetAt   time.Time
}

// riot_route_rate_observation 记录单条线路在指定主机上的最近一次响应头限流计数与本线路自发请求数，用于检测跨线路共用 Key。
type riot_route_rate_observation struct {
	last_count         int
	last_limit         int
	own_sent           int
	own_sent_at_header int
	observed_at        time.Time
	window_reset       time.Time
}

// specialist_quota_view 汇总绝活哥当前实际会使用线路的额度快照与直连/中转双端剩余额度。
type specialist_quota_view struct {
	route            string
	owner            *riotProvider
	snap             riotQuotaSnapshot
	effective_used   int
	effective_rem    int
	direct_remaining int
	relay_remaining  int
}

const (
	riot_shared_key_auto      = 0
	riot_shared_key_different = 1
	riot_shared_key_same      = 2
)

// riotAppQuotaSnapshot 返回指定 host 在长窗口（>=60s，通常 120s）下的已用/上限/剩余额度与恢复时刻。
func (p *riotProvider) riotAppQuotaSnapshot(host string, now time.Time) riotQuotaSnapshot {
	if p == nil {
		return riotQuotaSnapshot{limit: 100, remaining: 100}
	}
	p.limitMu.Lock()
	defer p.limitMu.Unlock()
	return p.riotAppQuotaSnapshotLocked(host, now)
}

func (p *riotProvider) riotAppQuotaSnapshotLocked(host string, now time.Time) riotQuotaSnapshot {
	if now.IsZero() {
		now = p.riotRateNow()
	}
	if hr := p.rateHosts[host]; hr != nil {
		var chosen *riotRateWindow
		var chosenPeriod time.Duration
		for period, w := range hr.app.windows {
			if period >= time.Minute && period > chosenPeriod {
				chosenPeriod = period
				chosen = w
			}
		}
		if chosen == nil {
			for period, w := range hr.app.windows {
				if period > time.Second && period > chosenPeriod {
					chosenPeriod = period
					chosen = w
				}
			}
		}
		if chosen == nil {
			for period, w := range hr.app.windows {
				if period > chosenPeriod {
					chosenPeriod = period
					chosen = w
				}
			}
		}
		if chosen != nil {
			used := chosen.used
			reset := chosen.reset
			if !now.Before(reset) {
				used = 0
				reset = now.Add(chosenPeriod)
			}
			remaining := max(0, chosen.limit-used)
			if now.Before(hr.app.cooldown) {
				if hr.app.cooldown.After(reset) {
					reset = hr.app.cooldown
				}
				remaining = 0
			}
			return riotQuotaSnapshot{used: used, limit: chosen.limit, remaining: remaining, resetAt: reset}
		}
		if now.Before(hr.app.cooldown) {
			return riotQuotaSnapshot{used: 100, limit: 100, remaining: 0, resetAt: hr.app.cooldown}
		}
	}
	p.longWindow = pruneTimestamps(p.longWindow, now.Add(-2*time.Minute))
	used := len(p.longWindow)
	const defaultLimit = 90
	reset := now.Add(2 * time.Minute)
	if len(p.longWindow) > 0 {
		reset = p.longWindow[0].Add(2 * time.Minute)
	}
	// 无响应头冷启动时，同时合并同额度来源在同 host 的冷启动滑动窗口用量（Leaf Lock，不违反锁顺序）。
	if host != "" {
		if cold_win := p.cold_host_window_existing(p.quota_source_key(), host); cold_win != nil {
			cold_used, cold_reset := cold_win.long_snapshot(now, 2*time.Minute)
			if cold_used > used {
				used = cold_used
				if !cold_reset.IsZero() {
					reset = cold_reset
				}
			}
		}
	}
	return riotQuotaSnapshot{
		used:      used,
		limit:     defaultLimit,
		remaining: max(0, defaultLimit-used),
		resetAt:   reset,
	}
}

// specialist_quota_reservation 绑定单次绝活哥临时预占的原归属（原 provider 与目标 host），
// 保证释放精确归还到原归属，且取消或异常重入调用时至多释放一次、绝不重复扣减。
type specialist_quota_reservation struct {
	owner     *riotProvider
	host      string
	mu        sync.Mutex
	remaining int
}

// release 释放最多 count 次预占额度并返回实际释放量；已归零时重复调用为无操作。
func (r *specialist_quota_reservation) release(count int) int {
	if r == nil || r.owner == nil || count <= 0 {
		return 0
	}
	r.mu.Lock()
	to_release := min(count, r.remaining)
	r.remaining -= to_release
	r.mu.Unlock()
	if to_release > 0 {
		r.owner.release_specialist_quota_for_host(r.host, to_release)
	}
	return to_release
}

// release_all 一次性释放该票据尚未归还的全部预占额度。
func (r *specialist_quota_reservation) release_all() int {
	if r == nil || r.owner == nil {
		return 0
	}
	r.mu.Lock()
	to_release := r.remaining
	r.remaining = 0
	r.mu.Unlock()
	if to_release > 0 {
		r.owner.release_specialist_quota_for_host(r.host, to_release)
	}
	return to_release
}

// add_specialist_reserved_for_host_locked 在持有 p.limitMu 下增加指定 host 的临时预占，
// 并同步维护兼容汇总字段 specialistReserved 与 specialist_reserved_atomic。
func (p *riotProvider) add_specialist_reserved_for_host_locked(host string, count int) {
	if p == nil || count <= 0 {
		return
	}
	if p.specialist_reserved_by_host == nil {
		p.specialist_reserved_by_host = make(map[string]int)
	}
	p.specialist_reserved_by_host[host] += count
	p.specialistReserved += count
	p.specialist_reserved_atomic.Store(int64(p.specialistReserved))
}

// release_specialist_quota_for_host 精确归还指定 host 的临时预占额度，绝不跨主机扣减或扣成负数。
func (p *riotProvider) release_specialist_quota_for_host(host string, count int) {
	if p == nil || count <= 0 {
		return
	}
	p.limitMu.Lock()
	if p.specialist_reserved_by_host != nil {
		// 已启用按主机分域预占账本时，若目标主机无余额直接解锁返回，绝不穿透到旧汇总扣减误伤其他主机。
		if cur := p.specialist_reserved_by_host[host]; cur > 0 {
			dec := min(cur, count)
			if cur-dec == 0 {
				delete(p.specialist_reserved_by_host, host)
			} else {
				p.specialist_reserved_by_host[host] = cur - dec
			}
			total := 0
			for _, v := range p.specialist_reserved_by_host {
				total += v
			}
			p.specialistReserved = total
			p.specialist_reserved_atomic.Store(int64(total))
		}
		p.limitMu.Unlock()
		return
	}
	p.specialistReserved = max(0, p.specialistReserved-count)
	p.specialist_reserved_atomic.Store(int64(p.specialistReserved))
	p.limitMu.Unlock()
}

// reserveSpecialistScanQuota 在并行发起对局详情前预占额度，确保不突破前台预留 10 次与后台 70 次停止边界。
func (p *riotProvider) reserveSpecialistScanQuota(host string, now time.Time, want int, background bool) (int, riotQuotaSnapshot) {
	granted, snap, _ := p.reserve_specialist_scan_quota_ticket(host, now, want, background)
	return granted, snap
}

// reserve_specialist_scan_quota_with_owner 保留兼容签名，内部复用按来源+host 原子隔离的预占逻辑。
func (p *riotProvider) reserve_specialist_scan_quota_with_owner(host string, now time.Time, want int, background bool) (int, riotQuotaSnapshot, *riotProvider) {
	granted, snap, ticket := p.reserve_specialist_scan_quota_ticket(host, now, want, background)
	if ticket == nil {
		return granted, snap, nil
	}
	return granted, snap, ticket.owner
}

// reserve_specialist_scan_quota_ticket 按当前实际额度来源与目标 host 原子预占扫描额度，
// 并返回绑定原归属的票据以便精确释放且防止重复释放。
func (p *riotProvider) reserve_specialist_scan_quota_ticket(host string, now time.Time, want int, background bool) (int, riotQuotaSnapshot, *specialist_quota_reservation) {
	if p == nil || want <= 0 {
		return 0, riotQuotaSnapshot{limit: 100, remaining: 100}, nil
	}
	view := p.specialist_route_quota(host, now, background)
	owner := view.owner
	if owner == nil {
		owner = p
	}
	can_overflow_other := p.has_healthy_alternate_quota_route(view.route, host, now, background)

	gate, source_key := owner.host_admission_gate(host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		owner.pull_shared_host_rate_under_gate(source_key, host, now)
	}
	peer_reserved := owner.total_source_specialist_reserved_for_host(host, owner)

	owner.limitMu.Lock()
	snap := owner.riotAppQuotaSnapshotLocked(host, now)
	if owner.is_relay_instance && (riotRelays.unavailable() || riotRelays.requestErrorFor(host, "", owner.region()) != nil) {
		snap.remaining = 0
	}
	own_reserved := owner.specialist_reserved_by_host[host]
	total_reserved := own_reserved + peer_reserved
	effective_used := snap.used + total_reserved
	effective_remaining := max(0, snap.remaining-total_reserved)
	var granted int
	if background {
		avail := max(0, specialistBgPrefetchStopAt-effective_used)
		if avail > 0 {
			// 后台无独立时间线预留额度，按可用额度的一半（至少 1）控制单批详情数，保证命中后有额度立刻取时间线。
			detail_avail := 1
			if avail > 1 {
				detail_avail = avail / 2
			}
			granted = min(want, detail_avail)
		}
	} else if snap.limit > specialistVisibleSkillReserve && !can_overflow_other {
		avail := max(0, effective_remaining-specialistVisibleSkillReserve)
		granted = min(want, avail)
	} else {
		granted = want
	}
	if granted > 0 {
		owner.add_specialist_reserved_for_host_locked(host, granted)
	}
	owner.limitMu.Unlock()
	if granted <= 0 {
		return 0, snap, nil
	}
	return granted, snap, &specialist_quota_reservation{
		owner:     owner,
		host:      host,
		remaining: granted,
	}
}

// reserveSpecialistTimelineQuota 为时间线请求预占 1 次额度（前台允许使用预留的 10 次，后台遵守 70 次上限）。
func (p *riotProvider) reserveSpecialistTimelineQuota(host string, now time.Time, background bool) (bool, riotQuotaSnapshot) {
	ok, snap, _ := p.reserve_specialist_timeline_quota_ticket(host, now, background)
	return ok, snap
}

// reserve_specialist_timeline_quota_with_owner 保留兼容签名，内部复用按来源+host 原子隔离的预占逻辑。
func (p *riotProvider) reserve_specialist_timeline_quota_with_owner(host string, now time.Time, background bool) (bool, riotQuotaSnapshot, *riotProvider) {
	ok, snap, ticket := p.reserve_specialist_timeline_quota_ticket(host, now, background)
	if !ok || ticket == nil {
		return false, snap, nil
	}
	return true, snap, ticket.owner
}

// reserve_specialist_timeline_quota_ticket 按当前实际额度来源与目标 host 为时间线原子预占 1 次额度并返回释放票据。
func (p *riotProvider) reserve_specialist_timeline_quota_ticket(host string, now time.Time, background bool) (bool, riotQuotaSnapshot, *specialist_quota_reservation) {
	if p == nil {
		return false, riotQuotaSnapshot{}, nil
	}
	view := p.specialist_route_quota(host, now, background)
	owner := view.owner
	if owner == nil {
		owner = p
	}
	gate, source_key := owner.host_admission_gate(host)
	if gate != nil {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		owner.pull_shared_host_rate_under_gate(source_key, host, now)
	}
	peer_reserved := owner.total_source_specialist_reserved_for_host(host, owner)

	owner.limitMu.Lock()
	snap := owner.riotAppQuotaSnapshotLocked(host, now)
	own_reserved := owner.specialist_reserved_by_host[host]
	if background && snap.used+own_reserved+peer_reserved >= specialistBgPrefetchStopAt {
		owner.limitMu.Unlock()
		return false, snap, nil
	}
	owner.add_specialist_reserved_for_host_locked(host, 1)
	owner.limitMu.Unlock()
	return true, snap, &specialist_quota_reservation{
		owner:     owner,
		host:      host,
		remaining: 1,
	}
}

// releaseSpecialistQuota 兼容旧调用方释放指定次数的临时预占（新调用方请优先使用票据 release 精确归还到原 host）。
func (p *riotProvider) releaseSpecialistQuota(count int) {
	if p == nil || count <= 0 {
		return
	}
	p.limitMu.Lock()
	rem := count
	for h, cur := range p.specialist_reserved_by_host {
		if rem <= 0 {
			break
		}
		dec := min(cur, rem)
		if cur-dec == 0 {
			delete(p.specialist_reserved_by_host, h)
		} else {
			p.specialist_reserved_by_host[h] = cur - dec
		}
		rem -= dec
	}
	total := 0
	for _, v := range p.specialist_reserved_by_host {
		total += v
	}
	if len(p.specialist_reserved_by_host) == 0 {
		p.specialistReserved = max(0, p.specialistReserved-count)
	} else {
		p.specialistReserved = total
	}
	p.specialist_reserved_atomic.Store(int64(p.specialistReserved))
	p.limitMu.Unlock()
}

type riotAccountCacheEntry struct {
	account   riotAccount
	err       error
	expiresAt time.Time
	failures  int
}

type riotAccountFlight struct {
	priority *riotFlightPriority
	done     chan struct{}
	account  riotAccount
	err      error
}

type riotMatchFlight struct {
	priority   *riotFlightPriority
	done       chan struct{}
	match      *riotMatch
	err        error
	generation uint64
}

type riot_shared_host_rate struct {
	windows      map[time.Duration]riotRateWindow
	cooldown     time.Time
	from_headers bool
	last_writer  *riotProvider
}

// riot_host_gate 为每个「额度来源 + host」提供独立的原子准入锁，
// 确保同源同主机的检查与预扣原子执行且绝不阻塞不同主机或独立额度来源。
type riot_host_gate struct {
	mu sync.Mutex
}

// riot_cold_host_window 为无响应头冷启动场景维护按「额度来源 + host」共享的滑动窗口，
// 内部 mu 为叶子锁（不嵌套任何其他锁），支持安全快照读取与原子准入/精确回退。
type riot_cold_host_window struct {
	mu        sync.Mutex
	short_ts  []time.Time
	short_ids []uint64
	long_ts   []time.Time
	long_ids  []uint64
}

func (w *riot_cold_host_window) long_snapshot(now time.Time, long_period time.Duration) (int, time.Time) {
	if w == nil {
		return 0, time.Time{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.long_ts, w.long_ids = prune_timestamps_with_ids(w.long_ts, w.long_ids, now.Add(-long_period))
	if len(w.long_ts) == 0 {
		return 0, time.Time{}
	}
	return len(w.long_ts), w.long_ts[0].Add(long_period)
}

type riotProvider struct {
	root_provider     *riotProvider
	direct_peer       *riotProvider
	is_relay_instance bool
	puuidState        *riotPUUIDState
	foreground        *riotForegroundState
	relayProvider     *riotProvider
	platform          string
	platformMu        sync.Mutex
	platforms         map[string]*riotProvider
	matchDisk         *championDataCache
	identityDisk      *championDataCache
	matchConcurrency  int
	limitNow          func() time.Time
	limitSleep        func(context.Context, time.Duration) error
	champions         *championProvider

	pageReserved                int
	specialistReserved          int
	specialist_reserved_atomic  atomic.Int64
	specialist_reserved_by_host map[string]int
	host_gates_mu               sync.Mutex
	host_gates                  map[string]*riot_host_gate
	cold_host_windows           map[string]*riot_cold_host_window
	shared_quota_mu             sync.Mutex
	shared_relay_key_mode       int
	detected_shared_relay_key   atomic.Bool
	disproved_shared_relay_key  atomic.Bool
	route_rate_obs              map[string]riot_route_rate_observation
	last_route_by_host          map[string]string
	shared_host_rates           map[string]riot_shared_host_rate
	limitMu                     sync.Mutex
	limitQueue                  []*riotLimitWaiter
	shortWindow                 []time.Time
	short_window_ids            []uint64
	longWindow                  []time.Time
	long_window_ids             []uint64
	rateHosts                   map[string]*riotHostRate
	rateFlights                 map[riotRateScope]int
	quotaOverflowWindows        map[string]time.Time // diagnostic dedup, never a sticky route

	cacheMu          sync.Mutex
	matchCache       map[string]*riotMatch
	matchOrder       []string
	matchFlights     map[string]*riotMatchFlight
	matchGeneration  uint64
	accountRefreshes sync.Map
	accountMu        sync.Mutex
	accountCache     map[string]riotAccountCacheEntry
	accountFlights   map[string]*riotAccountFlight

	specialistMu                   sync.Mutex
	specialistCache                map[string]specialistRuneCacheEntry
	specialistFlights              map[string]*specialistRuneFlight
	specialistTargets              map[string]*specialistTargetState
	specialistRecent               map[string]specialistRecentSummaryCacheEntry
	specialist_ranked_ids          map[string]specialist_ranked_ids_cache_entry
	specialistSlots                chan struct{}
	specialistBoards               specialistLeaderboardCache
	specialistMatchIdx             *championDataCache
	specialistActiveMu             sync.Mutex
	specialistActiveKey            string
	specialistClosed               atomic.Bool
	specialistScanBeforeFinishHook func()
	opponentRankScore              func(context.Context, string) rankScoreEntry
	starterCache                   *championDataCache
	starterFailures                map[string]starterFailureRecord
	starterPrefetches              map[string]specialistStarterPrefetch
	starterNow                     func() time.Time
}

type riotOverviewCostTrackerKey struct{}

type riotOverviewCostTracker struct {
	profileQuotaError  error
	mu                 sync.Mutex
	rateLimitedCount   int
	matchesFailed      int
	firstErrorKind     string
	accountErrorKind   string
	queueWait          time.Duration
	matchesFromMemory  int
	matchesFromNetwork int
	matchesFromDisk    int
	inFlight           int
	peakInFlight       int
}

func (t *riotOverviewCostTracker) recordAccountFailure(err error) {
	if t == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	kind := championProviderErrorKind(err)
	if errors.Is(err, errRiotKeyMissing) {
		kind = "riot_key_missing"
	}
	if errors.Is(err, errRiotRelayUnavailable) {
		kind = "riot_relay_unavailable"
	}
	t.mu.Lock()
	t.accountErrorKind = kind
	t.mu.Unlock()
}

func (t *riotOverviewCostTracker) accountFailureSnapshot() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.accountErrorKind
}

func (t *riotOverviewCostTracker) recordMatchFailure(err error) {
	if t == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	t.mu.Lock()
	t.matchesFailed++
	if t.firstErrorKind == "" {
		t.firstErrorKind = championProviderErrorKind(err)
	}
	t.mu.Unlock()
}

func (t *riotOverviewCostTracker) recordRateLimit() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.rateLimitedCount++
	t.mu.Unlock()
}

func (t *riotOverviewCostTracker) rateLimitCount() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rateLimitedCount
}

func (t *riotOverviewCostTracker) matchFailureSnapshot() (int, string) {
	if t == nil {
		return 0, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.matchesFailed, t.firstErrorKind
}

func riotOverviewCostTrackerFromContext(ctx context.Context) *riotOverviewCostTracker {
	tracker, _ := ctx.Value(riotOverviewCostTrackerKey{}).(*riotOverviewCostTracker)
	return tracker
}

func newRiotProvider(champions *championProvider) *riotProvider {
	return newRiotProviderWithCaches(champions, newRiotMatchDiskCache(champions), newRiotIdentityCache(champions))
}

// Scoped/relay providers reuse disk owners; their creation under platformMu
// must only allocate memory, never recreate or inspect cache directories.
func newRiotProviderWithCaches(champions *championProvider, matchDisk, identityDisk *championDataCache) *riotProvider {
	return &riotProvider{
		puuidState: &riotPUUIDState{recoveries: make(map[string]*riotPUUIDRecovery)}, foreground: &riotForegroundState{}, matchConcurrency: configuredRiotMatchConcurrency(), matchDisk: matchDisk, identityDisk: identityDisk,
		champions: champions, matchCache: make(map[string]*riotMatch), accountCache: make(map[string]riotAccountCacheEntry), accountFlights: make(map[string]*riotAccountFlight),
		specialistCache: make(map[string]specialistRuneCacheEntry), specialistFlights: make(map[string]*specialistRuneFlight), specialistTargets: make(map[string]*specialistTargetState), specialistRecent: make(map[string]specialistRecentSummaryCacheEntry), specialist_ranked_ids: make(map[string]specialist_ranked_ids_cache_entry), specialistSlots: make(chan struct{}, specialistRunePlayerLimit),
	}
}

func (p *riotProvider) riot_rate_sleep() func(context.Context, time.Duration) error {
	if p != nil {
		if p.limitSleep != nil {
			return p.limitSleep
		}
		if p.direct_peer != nil && p.direct_peer.limitSleep != nil {
			return p.direct_peer.limitSleep
		}
		if root := p.root_riot_provider(); root != nil && root.limitSleep != nil {
			return root.limitSleep
		}
	}
	return waitRiotDelay
}

func riotKeyConfigured() bool { return riotKeySource() != "none" }

var riot_legacy_slot_seq atomic.Uint64

// wait uses Riot response quotas when available, retaining conservative defaults
// until the server advertises the key's actual regional and method limits.
func (p *riotProvider) wait(ctx context.Context) error {
	_, err := p.wait_with_reservation(ctx)
	return err
}

// wait_with_reservation 在完成限流准入与预扣的同时返回精确预扣票据，
// 使发送前确证失败（解析/拨号/TLS 握手失败等）时可按原始归属与窗口代次精准回退。
func (p *riotProvider) wait_with_reservation(ctx context.Context) (reservation *riot_wait_reservation, resultErr error) {
	defer func() { resultErr = riotInternalWaitError(resultErr) }()
	defer startRiotTimingProbe(ctx, "limiter_admission")()
	scope, _ := ctx.Value(riotRateScopeKey{}).(riotRateScope)
	if isRiotBackground(ctx) {
		if err := p.waitForRiotForeground(ctx); err != nil {
			return nil, err
		}
		// 后台准入同样走来源+host 门锁与冷启动窗口并返回完整预扣票据，确保发送前失败可精准回退。
		return p.admit_riot_background_with_reservation(ctx)
	}
	// Inspect before the FIFO as well as at its head: foreground overflow
	// must not join a long local-quota wait owned by another request.
	if p.is_relay_instance {
		if p.try_relay_to_direct_quota_overflow(ctx) {
			return nil, err_riot_relay_to_direct_overflow
		}
	} else if p.tryRiotQuotaOverflow(ctx) {
		return nil, errRiotQuotaOverflow
	}
	if limit, ok := ctx.Value(riotSingleWaitKey{}).(time.Duration); ok {
		ctx = withRiotQueueLimit(ctx, limit)
	}
	queueDone := startRiotTimingProbe(ctx, "limiter_queue")
	release, err := p.enterRiotLimitQueue(ctx)
	queueDone()
	if err != nil {
		if p.is_relay_instance {
			if scope.host != "" {
				p.maybe_trigger_background_direct_probe(scope.host)
			}
			if p.try_relay_to_direct_quota_overflow(ctx) {
				return nil, err_riot_relay_to_direct_overflow
			}
		}
		return nil, err
	}
	defer release()
	const (
		shortLimit  = 15
		shortPeriod = time.Second
		longLimit   = 90
		longPeriod  = 2 * time.Minute
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.is_relay_instance {
			if p.try_relay_to_direct_quota_overflow(ctx) {
				return nil, err_riot_relay_to_direct_overflow
			}
		} else if p.tryRiotQuotaOverflow(ctx) {
			return nil, errRiotQuotaOverflow
		}
		gate, source_key := p.host_admission_gate(scope.host)
		if gate != nil {
			// 按「额度来源 + host」原子化检查与预扣，锁内仅做纯内存操作，绝不等待网络或定时器。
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
		sleep, scoped, app_refs, method_refs := p.scoped_riot_delay_with_refs(ctx, now, true, false)
		if scoped && sleep == 0 {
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
			if p.is_relay_instance && scope.host != "" {
				p.maybe_trigger_background_direct_probe(scope.host)
			}
			return res, nil
		}
		if !scoped {
			p.shortWindow, p.short_window_ids = prune_timestamps_with_ids(p.shortWindow, p.short_window_ids, now.Add(-shortPeriod))
			p.longWindow, p.long_window_ids = prune_timestamps_with_ids(p.longWindow, p.long_window_ids, now.Add(-longPeriod))
			var cold_win *riot_cold_host_window
			var cold_short_len, cold_long_len int
			var cold_short_oldest, cold_long_oldest time.Time
			if gate != nil && scope.host != "" {
				cold_win = p.cold_host_window_ensure(source_key, scope.host)
				cold_win.mu.Lock()
				cold_win.short_ts, cold_win.short_ids = prune_timestamps_with_ids(cold_win.short_ts, cold_win.short_ids, now.Add(-shortPeriod))
				cold_win.long_ts, cold_win.long_ids = prune_timestamps_with_ids(cold_win.long_ts, cold_win.long_ids, now.Add(-longPeriod))
				cold_short_len = len(cold_win.short_ts)
				cold_long_len = len(cold_win.long_ts)
				if cold_short_len > 0 {
					cold_short_oldest = cold_win.short_ts[0]
				}
				if cold_long_len > 0 {
					cold_long_oldest = cold_win.long_ts[0]
				}
				cold_win.mu.Unlock()
			}
			if len(p.shortWindow) < shortLimit && cold_short_len < shortLimit && len(p.longWindow) < longLimit && cold_long_len < longLimit {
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
				if p.is_relay_instance && scope.host != "" {
					p.maybe_trigger_background_direct_probe(scope.host)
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

			if len(p.shortWindow) >= shortLimit {
				sleep = p.shortWindow[0].Add(shortPeriod).Sub(now)
			}
			if cold_short_len >= shortLimit && !cold_short_oldest.IsZero() {
				if wait := cold_short_oldest.Add(shortPeriod).Sub(now); wait > sleep {
					sleep = wait
				}
			}
			if len(p.longWindow) >= longLimit {
				if wait := p.longWindow[0].Add(longPeriod).Sub(now); wait > sleep {
					sleep = wait
				}
			}
			if cold_long_len >= longLimit && !cold_long_oldest.IsZero() {
				if wait := cold_long_oldest.Add(longPeriod).Sub(now); wait > sleep {
					sleep = wait
				}
			}
		}
		p.limitMu.Unlock()
		if gate != nil {
			gate.mu.Unlock()
		}
		if p.is_relay_instance {
			if scope.host != "" {
				p.maybe_trigger_background_direct_probe(scope.host)
			}
			if p.try_relay_to_direct_quota_overflow(ctx) {
				return nil, err_riot_relay_to_direct_overflow
			}
		}
		if sleep < 50*time.Millisecond {
			sleep = 50 * time.Millisecond
		}
		// A local budget wait longer than the entire request cannot succeed.
		// Report the quota recovery, rather than timing out identity resolution
		// and then caching that timeout as though the account lookup had failed.
		if deadline, ok := riotQueueDeadline(ctx); ok && sleep >= time.Until(deadline) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			seconds := int(math.Ceil(sleep.Seconds()))
			riotOverviewCostTrackerFromContext(ctx).recordRateLimit()
			if p.champions != nil && p.champions.diag != nil {
				p.champions.diag(p.riotQuotaDiagnostic(ctx, seconds))
			}
			return nil, fmt.Errorf("%w: %w", errThrottled, &riotStatusError{status: http.StatusTooManyRequests, retryAfter: seconds, message: fmt.Sprintf("%s查询额度正在恢复，请约 %d 秒后重试；已加载的战绩仍可查看", riotRegionLabel(p.region()), seconds)})
		}
		queuedAt := time.Now()
		sleepFn := p.riot_rate_sleep()
		rateDone := startRiotTimingProbe(ctx, "rate_wait")
		err := sleepFn(ctx, sleep)
		rateDone()
		if tracker := riotOverviewCostTrackerFromContext(ctx); tracker != nil {
			tracker.mu.Lock()
			tracker.queueWait += time.Since(queuedAt)
			tracker.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
	}
}

func withRiotQueueLimit(ctx context.Context, limit time.Duration) context.Context {
	if limit <= 0 {
		return ctx
	}
	return context.WithValue(ctx, riotQueueDeadlineKey{}, time.Now().Add(limit))
}

func waitRiotDelay(ctx context.Context, delay time.Duration) error {
	if limit, ok := ctx.Value(riotSingleWaitKey{}).(time.Duration); ok && delay > limit {
		return errThrottled
	}
	if deadline, ok := ctx.Value(riotQueueDeadlineKey{}).(time.Time); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errThrottled
		}
		if delay > remaining {
			timer := time.NewTimer(remaining)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return errThrottled
			}
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func pruneTimestamps(window []time.Time, cutoff time.Time) []time.Time {
	index := 0
	for index < len(window) && window[index].Before(cutoff) {
		index++
	}
	return append(window[:0], window[index:]...)
}

// align_legacy_window_ids 确保旧式滑动窗口的时间戳切片与槽位 ID 切片等长（兼容外部直接写入 shortWindow/longWindow 的历史测试）。
func align_legacy_window_ids(window []time.Time, ids []uint64) []uint64 {
	if len(ids) == len(window) {
		return ids
	}
	if len(ids) > len(window) {
		return ids[len(ids)-len(window):]
	}
	padded := make([]uint64, len(window))
	copy(padded[len(window)-len(ids):], ids)
	return padded
}

func prune_timestamps_with_ids(window []time.Time, ids []uint64, cutoff time.Time) ([]time.Time, []uint64) {
	ids = align_legacy_window_ids(window, ids)
	index := 0
	for index < len(window) && window[index].Before(cutoff) {
		index++
	}
	return append(window[:0], window[index:]...), append(ids[:0], ids[index:]...)
}

// remove_legacy_window_slot 仅删除本次预扣对应的唯一槽位，绝不盲目截断队尾误删其他请求的时间戳。
func remove_legacy_window_slot(window []time.Time, ids []uint64, target_id uint64, target_ts time.Time) ([]time.Time, []uint64) {
	if len(window) == 0 {
		return window, nil
	}
	ids = align_legacy_window_ids(window, ids)
	if target_id != 0 {
		for idx, id := range ids {
			if id == target_id {
				window = append(window[:idx], window[idx+1:]...)
				ids = append(ids[:idx], ids[idx+1:]...)
				return window, ids
			}
		}
		return window, ids
	}
	if !target_ts.IsZero() {
		for idx, ts := range window {
			if ids[idx] == 0 && ts.Equal(target_ts) {
				window = append(window[:idx], window[idx+1:]...)
				ids = append(ids[:idx], ids[idx+1:]...)
				return window, ids
			}
		}
	}
	return window, ids
}

// riot_send_trace 记录单次 HTTP 发送生命周期，区分「确证发送前失败」与「已建连/已写出/状态不明」。
type riot_send_trace struct {
	got_conn       atomic.Bool
	wrote_any      atomic.Bool
	got_first_byte atomic.Bool
	dns_failed     atomic.Bool
	connect_failed atomic.Bool
	tls_failed     atomic.Bool
}

// is_proven_pre_send_error 仅在能正面证明请求尚未向远端写出任何字节（解析、拨号、代理连接或 TLS 握手前失败），
// 且非取消、非超时、未建连、未写出、未收到首字节时返回 true；其余送达状态不明的场景一律保守计账。
func is_proven_pre_send_error(parent_ctx, attempt_ctx context.Context, err error, trace *riot_send_trace) bool {
	if err == nil {
		return false
	}
	if (parent_ctx != nil && parent_ctx.Err() != nil) || (attempt_ctx != nil && attempt_ctx.Err() != nil) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if trace != nil && (trace.got_conn.Load() || trace.wrote_any.Load() || trace.got_first_byte.Load()) {
		return false
	}
	var net_err net.Error
	if errors.As(err, &net_err) && net_err.Timeout() {
		return false
	}
	if trace != nil && (trace.dns_failed.Load() || trace.connect_failed.Load() || trace.tls_failed.Load()) {
		return true
	}
	var dns_err *net.DNSError
	if errors.As(err, &dns_err) {
		return true
	}
	var proxy_err *proxyConnectionError
	if errors.As(err, &proxy_err) {
		return true
	}
	var op_err *net.OpError
	if errors.As(err, &op_err) {
		switch op_err.Op {
		case "dial", "proxyconnect", "socks connect":
			return true
		}
	}
	var cert_verify_err *tls.CertificateVerificationError
	if errors.As(err, &cert_verify_err) {
		return true
	}
	var record_hdr_err tls.RecordHeaderError
	if errors.As(err, &record_hdr_err) {
		return true
	}
	var unknown_auth x509.UnknownAuthorityError
	if errors.As(err, &unknown_auth) {
		return true
	}
	var host_err x509.HostnameError
	if errors.As(err, &host_err) {
		return true
	}
	var cert_invalid x509.CertificateInvalidError
	if errors.As(err, &cert_invalid) {
		return true
	}
	var sys_roots x509.SystemRootsError
	if errors.As(err, &sys_roots) {
		return true
	}
	return false
}

func (p *riotProvider) get(ctx context.Context, host, requestPath string, query url.Values, out any) error {
	return p.getLimited(ctx, host, requestPath, query, out, riotResponseMax)
}

// getLimited 与 get 相同，但允许调用方指定响应大小上限；对局时间线
// （timeline）包含逐帧事件，体积可达数 MB，需要比常规接口更大的额度。
func (p *riotProvider) getLimitedRoute(ctx context.Context, host, requestPath string, query url.Values, out any, responseMax int64) error {
	return p.get_limited_route_tracked(ctx, host, requestPath, query, out, responseMax, nil)
}

// get_limited_route_tracked 在保留 getLimitedRoute 原签名的前提下，通过栈上 bool 指针向非固定 embedded 外层
// 反馈是否仍由外层负责直连记账；一旦实际走中转或本地配额溢出内部转发中转，立刻置为 false。
func (p *riotProvider) get_limited_route_tracked(ctx context.Context, host, requestPath string, query url.Values, out any, responseMax int64, outer_direct_accounting *bool) error {
	disable_outer_direct_accounting := func() {
		if outer_direct_accounting != nil {
			*outer_direct_accounting = false
		}
	}
	ctx = context.WithValue(ctx, riotRequestPathKey{}, riotPathShape(requestPath))
	key, source := riotRequestCredential(ctx)
	if source == "relay" {
		disable_outer_direct_accounting()
	}
	if key == "" && source != "relay" {
		return errRiotKeyMissing
	}
	if source == "embedded" && ctx.Value(riotAuthProbeKey{}) == nil {
		riotUserKeys.mu.Lock()
		reprobe := riotUserKeys.embeddedRejected
		riotUserKeys.mu.Unlock()
		if reprobe && !p.confirmRiotCredential(ctx, key, source) {
			return &riotStatusError{message: "Riot 服务冷却中", status: 403}
		}
	}
	if event := riotSameCredentialDiagnostic(key, riotEmbeddedKey(), source); event != nil {
		p.routeRecord(event)
	}
	scope := riotRequestRateScope(host, requestPath)
	ctx = context.WithValue(ctx, riotRateScopeKey{}, scope)
	if _, source := riotRequestCredential(ctx); source == "relay" {
		if entries := riotRelays.entries(p.detailConcurrency()); entries != nil {
			// 未绑定线路在重读阶段切为中转候选时，关闭外层直连记账。
			disable_outer_direct_accounting()
			return p.getCandidateRelay(ctx, entries, host, requestPath, query, out, responseMax)
		}
	}
	networkAttempts := 0
	networkAttemptLimit := 2
	attemptLimit := 3
	if fallback, _ := ctx.Value(riotFallbackAttemptKey{}).(bool); fallback {
		networkAttemptLimit = 1
		attemptLimit = 1
	}
	for attempt := 0; attempt < attemptLimit; attempt++ {
		key, source := riotRequestCredential(ctx)
		if source == "none" {
			return errRiotKeyMissing
		}
		// requestPath 已由调用方用 url.PathEscape 逐段转义，这里必须按
		// 字符串拼接后交给 http.NewRequest 解析；若赋值给 url.URL.Path，
		// 序列化时 % 会被二次转义，带空格或韩文的 Riot ID 会全部 404。
		endpoint := "https://" + host + requestPath
		relay := ""
		if source == "relay" {
			// 循环内重读凭据实际切为中转路由时，关闭外层直连记账。
			disable_outer_direct_accounting()
			var err error
			relay, err = p.relayOrigin(ctx)
			if err != nil {
				return err
			}
			endpoint, err = riotRelayEndpoint(relay, host, requestPath)
			if err != nil {
				return err
			}
			if err := riotRelays.requestErrorFor(host, requestPath, p.region()); err != nil {
				p.maybe_trigger_background_direct_probe(host)
				account_boundary, _ := ctx.Value(riotAccountRouteBoundaryKey{}).(bool)
				if !account_boundary && p.can_overflow_relay_to_direct(ctx, host, p.riotRateNow()) {
					return p.direct_fallback_from_relay(ctx, host, requestPath, query, out, responseMax)
				}
				if account_boundary && p.can_overflow_relay_to_direct(ctx, host, p.riotRateNow()) {
					return err_riot_relay_to_direct_overflow
				}
				return err
			}
		}
		if encoded := query.Encode(); encoded != "" {
			endpoint += "?" + encoded
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		if source == "relay" {
			request.Header.Set("X-Riot-Platform", p.region())
		}
		if source != "relay" {
			request.Header.Set("X-Riot-Token", key)
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("User-Agent", "Deep-Legends/"+version)
		client := riotHTTPClientWithoutRedirects(p.champions.httpClient())
		// Reserve quota only after building the request, immediately before I/O.
		queuedAt := time.Now()
		wait_res, err := p.wait_with_reservation(ctx)
		if err != nil {
			accountBoundary, _ := ctx.Value(riotAccountRouteBoundaryKey{}).(bool)
			if errors.Is(err, errRiotQuotaOverflow) && !accountBoundary {
				// 本地配额溢出已在此处内部转发中转，外层不得再按直连成功/失败记账或重复转发。
				disable_outer_direct_accounting()
				return p.relayFallback(ctx, host, requestPath, query, out, responseMax)
			}
			if errors.Is(err, err_riot_relay_to_direct_overflow) && !accountBoundary {
				return p.direct_fallback_from_relay(ctx, host, requestPath, query, out, responseMax)
			}
			return err
		}
		queuedDuration := time.Since(queuedAt)
		// A different player/provider may have discovered a shared cooldown
		// while this request was waiting for admission. Recheck before I/O.
		if source == "relay" {
			if err := riotRelays.requestErrorFor(host, requestPath, p.region()); err != nil {
				// 尚未进入网络发送，安全回退本次预扣。
				wait_res.rollback()
				p.maybe_trigger_background_direct_probe(host)
				account_boundary, _ := ctx.Value(riotAccountRouteBoundaryKey{}).(bool)
				if !account_boundary && p.can_overflow_relay_to_direct(ctx, host, p.riotRateNow()) {
					return p.direct_fallback_from_relay(ctx, host, requestPath, query, out, responseMax)
				}
				if account_boundary && p.can_overflow_relay_to_direct(ctx, host, p.riotRateNow()) {
					return err_riot_relay_to_direct_overflow
				}
				return err
			}
		}
		tracker := riotOverviewCostTrackerFromContext(ctx)
		isDetail := host == p.clusterHost() && strings.HasPrefix(requestPath, "/lol/match/v5/matches/"+strings.ToUpper(p.region())+"_") && !strings.HasSuffix(requestPath, "/timeline")
		if isDetail {
			tracker.detailInFlight(1)
		}
		if cost := proRefreshCostFromContext(ctx); cost != nil {
			cost.requests.Add(1)
		}
		if counter := specialistQuotaCounterFromContext(ctx); counter != nil {
			counter.requests.Add(1)
		}
		p.beginRiotRateRequest(scope)
		requestedAt := time.Now()
		var responseTTFB atomic.Int64
		var send_trace riot_send_trace
		attemptContext, cancelAttempt := context.WithTimeout(withNetworkTrace(ctx), riotAttemptBudget(requestPath))
		request = request.WithContext(attemptContext)
		{
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
				DNSDone: func(info httptrace.DNSDoneInfo) {
					if info.Err != nil {
						send_trace.dns_failed.Store(true)
					}
				},
				ConnectDone: func(_, _ string, err error) {
					if err != nil {
						send_trace.connect_failed.Store(true)
					}
				},
				TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
					if err != nil {
						send_trace.tls_failed.Store(true)
					}
				},
				GotConn: func(_ httptrace.GotConnInfo) {
					send_trace.got_conn.Store(true)
				},
				WroteHeaderField: func(_ string, _ []string) {
					send_trace.wrote_any.Store(true)
				},
				WroteHeaders: func() {
					send_trace.wrote_any.Store(true)
				},
				WroteRequest: func(_ httptrace.WroteRequestInfo) {
					send_trace.wrote_any.Store(true)
				},
				GotFirstResponseByte: func() {
					send_trace.got_first_byte.Store(true)
					elapsed := time.Since(requestedAt)
					responseTTFB.Store(int64(elapsed))
					if source == "relay" {
						riotRelays.recordTTFB(elapsed)
					} else {
						riotRelays.recordTTFB(elapsed, "direct")
					}
				},
			}))
		}
		response, err := client.Do(request)
		entry := "direct"
		if source == "relay" {
			entry = "A"
		}
		if err != nil {
			riotRequestEvent(p.champions.diag, attemptContext, map[bool]string{true: "relay", false: "direct"}[source == "relay"], riotRelayRequestCategory(requestPath), entry, 0, time.Duration(responseTTFB.Load()), time.Since(requestedAt), queuedDuration, 0, attempt+1)
		}
		if err != nil {
			pre_send_failed := source != "relay" && is_proven_pre_send_error(ctx, attemptContext, err, &send_trace)
			cancelAttempt()
			p.observeRiotRate(scope, nil, 0)
			if pre_send_failed {
				if wait_res.rollback() {
					p.unnote_route_attempt_sent(scope.host, p.riotRateNow())
					if counter := specialistQuotaCounterFromContext(ctx); counter != nil {
						counter.requests.Add(-1)
					}
				}
			}
			if source == "relay" {
				riotRelays.recordBusinessRequest("network", 0, riotRelayRequestCategory(requestPath), p.champions.diag, "A", requestedAt, time.Duration(responseTTFB.Load()))
			} else {
				riotRelays.recordBusinessRequest("network", 0, riotRelayRequestCategory(requestPath), p.champions.diag, "direct", requestedAt, time.Duration(responseTTFB.Load()))
			}
			if isDetail {
				tracker.detailInFlight(-1)
			}
			if source == "relay" && ctx.Err() == nil {
				riotRelays.failed(relay)
				networkAttempts++
				if networkAttempts < networkAttemptLimit {
					if delayErr := waitRiotDelay(ctx, 500*time.Millisecond); delayErr != nil {
						return delayErr
					}
					continue
				}
				return fmt.Errorf("%w: %w", errRiotRelayUnavailable, err)
			}
			if source == "relay" {
				return ctx.Err()
			}
			if source != "embedded" && strings.HasSuffix(requestPath, "/ids") && attempt < 1 && ctx.Err() == nil {
				if delayErr := waitRiotDelay(ctx, 500*time.Millisecond); delayErr != nil {
					return delayErr
				}
				continue
			}
			return fmt.Errorf("无法连接 Riot 官方接口（可在设置中调整“英雄数据网络”代理）：%w", err)
		}
		if source == "relay" && response.StatusCode == http.StatusTooManyRequests {
			// Shared relay cooldowns must not poison a subsequently saved user
			// key's direct-Riot limiter, or widen a method/service/IP limit.
			p.observeRiotRate(scope, nil, 0)
		} else {
			p.observeRiotRate(scope, response.Header, response.StatusCode)
		}
		body, readErr := readLimited(response.Body, responseMax)
		if readErr != nil {
			if trace, ok := attemptContext.Value(networkTraceKey{}).(*networkTrace); ok {
				trace.stage = "body"
			}
		}
		riotRequestEvent(p.champions.diag, attemptContext, map[bool]string{true: "relay", false: "direct"}[source == "relay"], riotRelayRequestCategory(requestPath), entry, response.StatusCode, time.Duration(responseTTFB.Load()), time.Since(requestedAt), queuedDuration, len(body), attempt+1)
		if source == "embedded" {
			p.observeEmbeddedQuota(response.Header, response.StatusCode, ctx)
		}
		response.Body.Close()
		cancelAttempt()
		if isDetail {
			tracker.detailInFlight(-1)
		}
		if source != "relay" {
			riotRelays.recordBusinessRequest("", response.StatusCode, riotRelayRequestCategory(requestPath), p.champions.diag, "direct", requestedAt, time.Duration(responseTTFB.Load()))
		}
		if source == "relay" {
			failure := ""
			switch {
			// Preserve R208 quota-page detection before normal Riot status
			// classification: an HTML/1027 relay page is not a Riot 404.
			case riotRelayQuotaResponse(response.Header, body):
				failure = "quota_exhausted"
			case readErr != nil:
				failure = "network"
			case response.StatusCode == http.StatusOK && !json.Valid(body):
				failure = "invalid_json"
			case response.StatusCode == http.StatusNotFound:
				failure = "not_found"
			case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
				failure = "auth"
			case response.StatusCode >= 500:
				failure = "upstream"
			case response.StatusCode >= 400 && response.StatusCode != http.StatusTooManyRequests:
				failure = "http"
			}
			riotRelays.recordBusinessRequest(failure, response.StatusCode, riotRelayRequestCategory(requestPath), p.champions.diag, "A", requestedAt, time.Duration(responseTTFB.Load()))
			if failure == "quota_exhausted" {
				riotRelays.quotaExhausted(relay)
				if p.champions.diag != nil {
					p.champions.diag(map[string]any{"event": "riot_relay_probe", "result": "quota_exhausted", "duration_ms": time.Since(requestedAt).Milliseconds(), "http_status": response.StatusCode})
				}
				return errRiotRelayQuotaExhausted
			}
		}
		// A completed HTTP response proves the relay is reachable. Auth,
		// quota and upstream HTTP errors must not trip the network breaker.
		if source == "relay" {
			if readErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				riotRelays.failed(relay)
				networkAttempts++
				if networkAttempts < networkAttemptLimit {
					if delayErr := waitRiotDelay(ctx, 500*time.Millisecond); delayErr != nil {
						return delayErr
					}
					continue
				}
				return errRiotRelayUnavailable
			}
			riotRelays.succeeded(relay)
		}
		switch response.StatusCode {
		case http.StatusOK:
			riotUserKeys.observe(request.Header.Get("X-Riot-Token"), response.StatusCode)
			if readErr != nil {
				return fmt.Errorf("无法连接 Riot 官方接口：%w", readErr)
			}
			if err := json.Unmarshal(body, out); err != nil {
				if source == "relay" {
					return errRiotRelayUnavailable
				}
				return errors.New("Riot 接口返回的数据无法解析，可能接口已变更")
			}
			if source == "relay" {
				riotRelays.succeeded(relay)
			}
			return nil
		case http.StatusNotFound:
			return errRiotNotFound
		case http.StatusUnauthorized, http.StatusForbidden:
			if source == "relay" {
				return errRiotRelayUnavailable
			}
			if ctx.Value(riotAuthProbeKey{}) == nil {
				p.confirmRiotCredential(ctx, key, source)
			}
			return &riotStatusError{message: "Riot 请求被拒绝", status: response.StatusCode}
		case http.StatusTooManyRequests:
			retryAfter := time.Duration(riotRetryAfter(response.Header.Get("Retry-After"), time.Now(), 3)) * time.Second
			cooldown := ""
			if source == "relay" {
				var seconds int
				cooldown, seconds = riotRelayCooldown(response.Header)
				retryAfter = time.Duration(seconds) * time.Second
				riotRelays.observeCooldown(host, requestPath, cooldown, seconds, p.region())
				p.maybe_trigger_background_direct_probe(host)
				account_boundary, _ := ctx.Value(riotAccountRouteBoundaryKey{}).(bool)
				if (cooldown == "application" || cooldown == "ip") && p.can_overflow_relay_to_direct(ctx, host, p.riotRateNow()) {
					if account_boundary {
						return err_riot_relay_to_direct_overflow
					}
					return p.direct_fallback_from_relay(ctx, host, requestPath, query, out, responseMax)
				}
			}
			rioTracker := riotOverviewCostTrackerFromContext(ctx)
			rioTracker.recordRateLimit()
			if p.champions != nil && p.champions.diag != nil {
				p.champions.diag(map[string]any{
					"event": "riot_rate_limited", "host": host, "path": riotDiagnosticPath(requestPath),
					"retry_after_ms": retryAfter.Milliseconds(), "attempt": attempt + 1,
				})
			}
			quotaError := &riotStatusError{message: "Riot 接口限流中（HTTP 429），请稍后重试", status: http.StatusTooManyRequests, retryAfter: int(retryAfter / time.Second), relayCooldown: cooldown}
			if source == "embedded" || cooldown == "application" || cooldown == "ip" {
				return quotaError
			}
			deadline, bounded := ctx.Deadline()
			if attempt == attemptLimit-1 || retryAfter > 30*time.Second || bounded && time.Until(deadline) <= retryAfter {
				return quotaError
			}
			if err := waitRiotDelay(ctx, retryAfter); err != nil {
				if errors.Is(err, errThrottled) {
					return fmt.Errorf("%w: %w", errThrottled, quotaError)
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return quotaError
				}
				return err
			}
		default:
			if source == "relay" && response.StatusCode >= 500 {
				return errRiotRelayUnavailable
			}
			return &riotStatusError{message: fmt.Sprintf("Riot 接口返回 HTTP %d", response.StatusCode), status: response.StatusCode, puuidMismatch: response.StatusCode == 400 && strings.Contains(strings.ToLower(string(body)), "decrypt")}
		}
	}
	return &riotStatusError{message: "Riot 接口限流中（HTTP 429），请稍后重试", status: http.StatusTooManyRequests}
}

// Keep route categories, never identity path arguments, in quota diagnostics.
func riotDiagnosticPath(requestPath string) string {
	parts := strings.Split(requestPath, "/")
	for i, part := range parts {
		switch part {
		case "by-puuid", "by-riot-id", "by-summoner", "by-account":
			return strings.Join(parts[:i+1], "/") + "/[redacted]"
		}
	}
	return requestPath
}

// riotStatusError 携带面向用户的中文提示与对应的 HTTP 状态码。
type riotStatusError struct {
	retryAfter    int
	message       string
	status        int
	relayCooldown string
	puuidMismatch bool
}

func (e *riotStatusError) Error() string { return e.message }

func riotNotFoundError(format string, args ...any) error {
	return &riotStatusError{message: fmt.Sprintf(format, args...), status: http.StatusNotFound}
}

func riotErrorStatus(err error) int {
	if errors.Is(err, errRiotRelayUnavailable) {
		return http.StatusServiceUnavailable
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status
	}
	if errors.Is(err, errRiotNotFound) {
		return http.StatusNotFound
	}
	return http.StatusBadGateway
}

/* ---------- Riot API 数据结构（只保留项目需要的字段） ---------- */

type riotAccount struct {
	scope    string
	PUUID    string `json:"puuid"`
	GameName string `json:"gameName"`
	TagLine  string `json:"tagLine"`
}

type riotSummoner struct {
	PUUID         string `json:"puuid"`
	ProfileIconID int64  `json:"profileIconId"`
	SummonerLevel int64  `json:"summonerLevel"`
}

type riotLeagueEntry struct {
	QueueType    string `json:"queueType"`
	Tier         string `json:"tier"`
	Rank         string `json:"rank"`
	LeaguePoints int    `json:"leaguePoints"`
	Wins         int    `json:"wins"`
	Losses       int    `json:"losses"`
}

type riotMasteryEntry = ChampionMastery

type riotPerkSelections struct {
	Description string `json:"description"`
	Style       int64  `json:"style"`
	Selections  []struct {
		Perk int64  `json:"perk"`
		Var1 *int64 `json:"var1"`
		Var2 *int64 `json:"var2"`
		Var3 *int64 `json:"var3"`
	} `json:"selections"`
}

type riotParticipant struct {
	scoreMissing   map[string]bool
	ParticipantID  int64  `json:"participantId"`
	TeamID         int64  `json:"teamId"`
	PUUID          string `json:"puuid"`
	RiotIDGameName string `json:"riotIdGameName"`
	RiotIDTagline  string `json:"riotIdTagline"`
	SummonerName   string `json:"summonerName"`
	ProfileIcon    int64  `json:"profileIcon"`
	ChampionID     int64  `json:"championId"`
	ChampLevel     int    `json:"champLevel"`
	Summoner1ID    int64  `json:"summoner1Id"`
	Summoner2ID    int64  `json:"summoner2Id"`
	// 国服 SGP 的 SUMMARY 在部分版本沿用旧字段名；兼容两种响应。
	Spell1ID                       int64             `json:"spell1Id"`
	Spell2ID                       int64             `json:"spell2Id"`
	Item0                          int64             `json:"item0"`
	Item1                          int64             `json:"item1"`
	Item2                          int64             `json:"item2"`
	Item3                          int64             `json:"item3"`
	Item4                          int64             `json:"item4"`
	Item5                          int64             `json:"item5"`
	Item6                          int64             `json:"item6"`
	TeamPosition                   string            `json:"teamPosition"`
	IndividualPosition             string            `json:"individualPosition"`
	Kills                          int               `json:"kills"`
	Deaths                         int               `json:"deaths"`
	Assists                        int               `json:"assists"`
	TotalMinionsKilled             int               `json:"totalMinionsKilled"`
	NeutralMinionsKilled           int               `json:"neutralMinionsKilled"`
	GoldEarned                     int               `json:"goldEarned"`
	TotalDamageDealtToChampions    int               `json:"totalDamageDealtToChampions"`
	PhysicalDamageDealtToChampions *lenientInt       `json:"physicalDamageDealtToChampions,omitempty"`
	MagicDamageDealtToChampions    *lenientInt       `json:"magicDamageDealtToChampions,omitempty"`
	TrueDamageDealtToChampions     *lenientInt       `json:"trueDamageDealtToChampions,omitempty"`
	TotalDamageTaken               *lenientInt       `json:"totalDamageTaken"`
	VisionScore                    int               `json:"visionScore"`
	WardsPlaced                    int               `json:"wardsPlaced"`
	WardsKilled                    int               `json:"wardsKilled"`
	DamageSelfMitigated            *lenientInt       `json:"damageSelfMitigated"`
	TotalHealsOnTeammates          *lenientInt       `json:"totalHealsOnTeammates"`
	TotalDamageShieldedOnTeammates *lenientInt       `json:"totalDamageShieldedOnTeammates"`
	TimeCCingOthers                *lenientInt       `json:"timeCCingOthers"`
	DamageDealtToBuildings         *lenientInt       `json:"damageDealtToBuildings"`
	TurretTakedowns                *lenientInt       `json:"turretTakedowns"`
	DoubleKills                    *lenientInt       `json:"doubleKills"`
	TripleKills                    *lenientInt       `json:"tripleKills"`
	QuadraKills                    *lenientInt       `json:"quadraKills"`
	PentaKills                     *lenientInt       `json:"pentaKills"`
	TotalHeal                      *lenientInt       `json:"totalHeal"`
	DamageDealtToTurrets           *lenientInt       `json:"damageDealtToTurrets"`
	Challenges                     lenientChallenges `json:"challenges"`
	VisionWardsBoughtInGame        *lenientInt       `json:"visionWardsBoughtInGame"`
	GameEndedInEarlySurrender      bool              `json:"gameEndedInEarlySurrender"`
	GameEndedInSurrender           bool              `json:"gameEndedInSurrender"`
	Win                            bool              `json:"win"`
	LargestMultiKill               int               `json:"largestMultiKill"`
	// 斗魂竞技场：多支小队同场，playerSubteamId 标记所属小队，
	// subteamPlacement 是该小队的最终名次。
	PlayerSubteamID  int64 `json:"playerSubteamId"`
	SubteamPlacement int   `json:"subteamPlacement"`
	// 斗魂竞技场的海克斯强化（最多 6 个，0 表示空位）。
	PlayerAugment1 int64 `json:"playerAugment1"`
	PlayerAugment2 int64 `json:"playerAugment2"`
	PlayerAugment3 int64 `json:"playerAugment3"`
	PlayerAugment4 int64 `json:"playerAugment4"`
	PlayerAugment5 int64 `json:"playerAugment5"`
	PlayerAugment6 int64 `json:"playerAugment6"`
	Perks          struct {
		StatPerks struct {
			Offense int64 `json:"offense"`
			Flex    int64 `json:"flex"`
			Defense int64 `json:"defense"`
		} `json:"statPerks"`
		Styles []riotPerkSelections `json:"styles"`
	} `json:"perks"`
}

type riotTeam struct {
	TeamID     int64 `json:"teamId"`
	Win        bool  `json:"win"`
	Objectives struct {
		Baron struct {
			Kills int `json:"kills"`
		} `json:"baron"`
		Dragon struct {
			Kills int `json:"kills"`
		} `json:"dragon"`
		Inhibitor struct {
			Kills int `json:"kills"`
		} `json:"inhibitor"`
		Tower struct {
			Kills int `json:"kills"`
		} `json:"tower"`
	} `json:"objectives"`
}

// riotMatchInfo 是 Match-V5 风格的单场对局数据；Riot 官方接口与
// 国服 SGP 网关（见 sgp_api.go）返回的结构一致，双方共用同一套转换逻辑。
type riotMatchInfo struct {
	PerkStatsStale     bool              `json:"-"`
	GameID             int64             `json:"gameId"`
	GameCreation       int64             `json:"gameCreation"`
	GameStartTimestamp int64             `json:"gameStartTimestamp"`
	GameDuration       int64             `json:"gameDuration"`
	GameEndTimestamp   int64             `json:"gameEndTimestamp"`
	QueueID            int64             `json:"queueId"`
	GameMode           string            `json:"gameMode"`
	GameType           string            `json:"gameType"`
	MapID              int64             `json:"mapId"`
	Participants       []riotParticipant `json:"participants"`
	Teams              []riotTeam        `json:"teams"`
}

type riotMatch struct {
	Metadata struct {
		MatchID string `json:"matchId"`
	} `json:"metadata"`
	Info riotMatchInfo `json:"info"`
}

/* ---------- 端点封装 ---------- */

func (p *riotProvider) accountByRiotID(ctx context.Context, gameName, tagLine string) (riotAccount, error) {
	ctx = riotPinnedIdentityContext(ctx)
	_, initial_source := riotRequestCredential(ctx)
	initial_route, _ := ctx.Value(riotRouteKey{}).(string)
	var start_epoch uint64
	var started_at time.Time
	if initial_source == "embedded" && initial_route == "direct" {
		start_epoch, started_at = riotUserKeys.begin_direct_attempt()
	}
	account, err := p.accountByRiotIDPinned(ctx, gameName, tagLine)
	if errors.Is(err, errRiotQuotaOverflow) {
		// Retry outside both account and public-identity cache flights. The
		// relay key, persisted identity, and returned scope then agree.
		ctx = context.WithValue(ctx, riot_route_switched_key{}, true)
		ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
		account, err = p.accountByRiotIDPinned(ctx, gameName, tagLine)
	} else if errors.Is(err, err_riot_relay_to_direct_overflow) {
		if direct_key, direct_source, ok := riotUserKeys.direct_credential_if_healthy(p.riotRateNow()); ok {
			ctx = context.WithValue(ctx, riot_route_switched_key{}, true)
			ctx = context.WithValue(ctx, riotRouteKey{}, "direct")
			ctx = context.WithValue(ctx, riotPinnedCredentialKey{}, riotPinnedCredential{key: direct_key, source: direct_source})
			account, err = p.accountByRiotIDPinned(ctx, gameName, tagLine)
		}
	}
	// Relay forwards this same regional Account-V1 endpoint. A direct
	// not-found result is authoritative and is already negative-cached.
	_, source := riotRequestCredential(ctx)
	cur_route, _ := ctx.Value(riotRouteKey{}).(string)
	if initial_source == "embedded" && initial_route == "direct" && cur_route == "direct" && (err == nil || errors.Is(err, errRiotNotFound)) {
		riotUserKeys.note_direct_network_success()
	}
	if err != nil && !errors.Is(err, errRiotNotFound) && source == "embedded" && ctx.Err() == nil {
		var status *riotStatusError
		fallback := !errors.As(err, &status)
		if fallback && cur_route == "direct" && strings.Contains(err.Error(), "无法连接 Riot") {
			riotUserKeys.note_direct_network_failure(start_epoch, started_at)
		}
		if status != nil {
			riotUserKeys.mu.Lock()
			rejected := riotUserKeys.embeddedRejected
			now_auth := riotUserKeys.authNowLocked()
			riotUserKeys.mu.Unlock()
			if status.status == 429 {
				if !p.is_relay_sharing_quota() && riotRelayRecentlyHealthy() && riotRelayMedianFastEnough() {
					fallback = true
					riotUserKeys.mu.Lock()
					setEmbeddedRouteCooldownLocked(riotUserKeys, now_auth.Add(time.Duration(status.retryAfter)*time.Second), riotRouteReasonRateLimit)
					riotUserKeys.mu.Unlock()
				} else {
					fallback = false
					if !errors.Is(err, errThrottled) {
						err = fmt.Errorf("%w: %w", errThrottled, status)
					}
				}
			} else {
				fallback = (status.status == 401 || status.status == 403) && rejected
			}
		}
		if fallback {
			ctx = context.WithValue(ctx, riot_route_switched_key{}, true)
			ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
			account, err = p.accountByRiotIDPinned(ctx, gameName, tagLine)
		}
	}
	if err == nil && account.PUUID != "" {
		p.ensure_account_persisted_on_disk(ctx, gameName, tagLine, account)
	}
	account.scope = riotCredentialScope(ctx)
	return account, err
}
func (p *riotProvider) accountByRiotIDPinned(ctx context.Context, gameName, tagLine string) (riotAccount, error) {
	ctx = context.WithValue(ctx, riotAccountRouteBoundaryKey{}, true)
	for {
		account, err := p.loadRiotAccountFlight(ctx, gameName, tagLine)
		if retry, waitErr := awaitRiotFlightHandoff(ctx, err); retry {
			if waitErr != nil {
				return riotAccount{}, waitErr
			}
			continue
		}
		return account, err
	}
}

func (p *riotProvider) loadRiotAccountFlight(ctx context.Context, gameName, tagLine string) (riotAccount, error) {
	ctx = riotPinnedIdentityContext(ctx)
	key := riotAccountMemoryKey(ctx, gameName, tagLine)
	now := time.Now()
	p.accountMu.Lock()
	previousFailures := p.accountCache[key].failures
	pruneTTLCache(p.accountCache, now, 512, func(v riotAccountCacheEntry) time.Time { return v.expiresAt })
	if cached, ok := p.accountCache[key]; ok && now.Before(cached.expiresAt) {
		p.accountMu.Unlock()
		if cached.err == nil && cached.account.PUUID != "" {
			p.ensure_account_persisted_on_disk(ctx, gameName, tagLine, cached.account)
		}
		return cached.account, cached.err
	}
	if flight := p.accountFlights[key]; flight != nil {
		if promoteRiotFlight(ctx, flight.priority) {
			defer close(flight.priority.done)
		}
		done := flight.done
		p.accountMu.Unlock()
		select {
		case <-done:
			if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
				return p.accountByRiotIDPinned(ctx, gameName, tagLine)
			}
			return flight.account, flight.err
		case <-ctx.Done():
			return riotAccount{}, ctx.Err()
		}
	}
	ctx, priority := newRiotFlightPriority(ctx)
	defer finishRiotFlight(priority)
	flight := &riotAccountFlight{done: make(chan struct{}), priority: priority}
	p.accountFlights[key] = flight
	p.accountMu.Unlock()

	account, err := p.fetchAccountByRiotID(ctx, gameName, tagLine)
	err = riotFlightResultError(ctx, err)
	entry := riotAccountCacheEntry{account: account, err: err}
	completedAt := time.Now()
	if err == nil {
		entry.expiresAt = completedAt.Add(riotAccountTTLFromContext(ctx))
	} else if errors.Is(err, errRiotNotFound) {
		entry.failures = previousFailures + 1
		backoff := 30 * time.Second
		if entry.failures > 1 {
			backoff = 60 * time.Second
		}
		entry.expiresAt = completedAt.Add(backoff)
	}
	p.accountMu.Lock()
	if p.accountFlights[key] == flight {
		if !entry.expiresAt.IsZero() {
			p.accountCache[key] = entry
			pruneTTLCache(p.accountCache, completedAt, 512, func(v riotAccountCacheEntry) time.Time { return v.expiresAt })
		} else {
			delete(p.accountCache, key)
		}
		delete(p.accountFlights, key)
	}
	flight.account, flight.err = account, err
	close(flight.done)
	p.accountMu.Unlock()
	return account, err
}

func (p *riotProvider) fetchAccountByRiotID(ctx context.Context, gameName, tagLine string) (riotAccount, error) {
	var account riotAccount
	identity := "account:" + strings.ToLower(gameName+"#"+tagLine)
	id_disk := p.ensure_identity_disk()
	diskHit := false
	if id_disk != nil {
		disk_key := p.identityContextKey(ctx, identity)
		id_disk.mu.Lock()
		mem_entry, mem_ok := id_disk.entries[disk_key]
		id_disk.mu.Unlock()
		if mem_ok && id_disk.cacheNow().Before(mem_entry.ExpiresAt) {
			diskHit = true
		} else if entry, err := id_disk.readDisk(disk_key); err == nil && id_disk.cacheNow().Before(entry.ExpiresAt) {
			diskHit = true
		} else if shared_acc, ok := p.lookup_shared_key_account_disk(ctx, identity); ok {
			// 已确认直连与中转共用同一个 Riot Key 时，加密 PUUID 完全一致，直接复用并写入当前作用域避免重复请求。
			p.ensure_account_persisted_on_disk(ctx, gameName, tagLine, shared_acc)
			return shared_acc, nil
		}
	}
	path := "/riot/account/v1/accounts/by-riot-id/" + url.PathEscape(gameName) + "/" + url.PathEscape(tagLine)
	err := p.cachedPublicIdentity(ctx, identity, riotAccountTTLFromContext(ctx), &account, func(ctx context.Context) error {
		if err := p.get(ctx, p.accountHost(), path, nil, &account); err != nil {
			return err
		}
		if account.PUUID == "" {
			return errRiotNotFound
		}
		return nil
	})
	if err == nil && account.PUUID != "" {
		p.ensure_account_persisted_on_disk(ctx, gameName, tagLine, account)
	}
	if err == nil && diskHit && ctx.Value(riotPassiveAccountLookupKey{}) == nil {
		p.refreshPersistedAccount(ctx, identity, path)
	}
	return account, err
}

// ensure_identity_disk 确保在测试或延迟挂载 champion cache 时也能按需取得现有身份磁盘缓存。
func (p *riotProvider) ensure_identity_disk() *championDataCache {
	if p == nil {
		return nil
	}
	root := p.root_riot_provider()
	if root.identityDisk != nil {
		if p.identityDisk == nil {
			p.identityDisk = root.identityDisk
		}
		return root.identityDisk
	}
	return p.identityDisk
}

// ensure_account_persisted_on_disk 确保查到的账号 PUUID 若尚未写入身份磁盘缓存则落盘保存，后续直接复用不重查。
func (p *riotProvider) ensure_account_persisted_on_disk(ctx context.Context, game_name, tag_line string, account riotAccount) {
	id_disk := p.ensure_identity_disk()
	if id_disk == nil || strings.TrimSpace(account.PUUID) == "" || strings.TrimSpace(game_name) == "" || strings.TrimSpace(tag_line) == "" {
		return
	}
	pinned_ctx := riotPinnedIdentityContext(ctx)
	identity := "account:" + strings.ToLower(strings.TrimSpace(game_name)+"#"+strings.TrimSpace(tag_line))
	disk_key := p.identityContextKey(pinned_ctx, identity)
	now := id_disk.cacheNow()

	id_disk.mu.Lock()
	if existing, ok := id_disk.entries[disk_key]; ok && now.Before(existing.ExpiresAt) {
		id_disk.mu.Unlock()
		return
	}
	id_disk.mu.Unlock()

	if disk_entry, err := id_disk.readDisk(disk_key); err == nil && now.Before(disk_entry.ExpiresAt) {
		id_disk.mu.Lock()
		id_disk.storeMemoryLocked(disk_key, disk_entry)
		id_disk.mu.Unlock()
		return
	}

	to_save := riotAccount{
		PUUID:    account.PUUID,
		GameName: firstNonEmpty(strings.TrimSpace(account.GameName), strings.TrimSpace(game_name)),
		TagLine:  firstNonEmpty(strings.TrimSpace(account.TagLine), strings.TrimSpace(tag_line)),
	}
	raw, err := json.Marshal(to_save)
	if err != nil {
		return
	}
	ttl := riotAccountTTLFromContext(ctx)
	sum := sha256.Sum256(raw)
	env := championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        disk_key,
		FetchedAt:  now,
		ExpiresAt:  now.Add(ttl),
		StaleUntil: now.Add(ttl),
		Hash:       hex.EncodeToString(sum[:]),
		Data:       raw,
	}
	id_disk.mu.Lock()
	id_disk.storeMemoryLocked(disk_key, env)
	id_disk.mu.Unlock()
	id_disk.enqueueDiskWrite(env)
}

// lookup_shared_key_account_disk 在已确认直连与中转共用同一把 Key 时，跨配对作用域查找已落盘的相同 PUUID。
func (p *riotProvider) lookup_shared_key_account_disk(ctx context.Context, identity string) (riotAccount, bool) {
	if p == nil || !p.is_relay_sharing_quota() {
		return riotAccount{}, false
	}
	id_disk := p.ensure_identity_disk()
	if id_disk == nil {
		return riotAccount{}, false
	}
	var alt_ctx context.Context
	cur_scope := riotCredentialScope(ctx)
	if cur_scope == "relay" {
		emb := riotEmbeddedKey()
		if emb == "" {
			return riotAccount{}, false
		}
		alt_ctx = context.WithValue(ctx, riotRouteKey{}, "direct")
		alt_ctx = context.WithValue(alt_ctx, riotPinnedCredentialKey{}, riotPinnedCredential{key: emb, source: "embedded"})
	} else {
		alt_ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
	}
	alt_key := p.identityContextKey(alt_ctx, identity)
	now := id_disk.cacheNow()

	var raw []byte
	id_disk.mu.Lock()
	if mem, ok := id_disk.entries[alt_key]; ok && now.Before(mem.ExpiresAt) {
		raw = append([]byte(nil), mem.Data...)
	}
	id_disk.mu.Unlock()
	if len(raw) == 0 {
		if disk_entry, err := id_disk.readDisk(alt_key); err == nil && now.Before(disk_entry.ExpiresAt) {
			raw = disk_entry.Data
		}
	}
	if len(raw) == 0 {
		return riotAccount{}, false
	}
	var acc riotAccount
	if json.Unmarshal(raw, &acc) != nil || strings.TrimSpace(acc.PUUID) == "" {
		return riotAccount{}, false
	}
	return acc, true
}

// Only reviewed pro seeds call this stable-identity lookup.
func (p *riotProvider) fetchAccountByPUUID(ctx context.Context, puuid string) (riotAccount, error) {
	var account riotAccount
	err := p.cachedPublicIdentity(ctx, "account-by-puuid:"+puuid, 6*time.Hour, &account, func(ctx context.Context) error {
		if err := p.get(ctx, p.accountHost(), "/riot/account/v1/accounts/by-puuid/"+url.PathEscape(puuid), nil, &account); err != nil {
			return err
		}
		if account.PUUID != puuid || account.GameName == "" || account.TagLine == "" {
			return errRiotNotFound
		}
		return nil
	})
	return account, err
}

func (p *riotProvider) summonerByPUUID(ctx context.Context, puuid string) (riotSummoner, error) {
	var summoner riotSummoner
	err := p.cachedPublicIdentity(ctx, "summoner:"+puuid, 10*time.Minute, &summoner, func(ctx context.Context) error {
		return p.get(ctx, p.platformHost(), "/lol/summoner/v4/summoners/by-puuid/"+url.PathEscape(puuid), nil, &summoner)
	})
	return summoner, err
}

func (p *riotProvider) leagueEntries(ctx context.Context, puuid string) ([]riotLeagueEntry, error) {
	var entries []riotLeagueEntry
	err := p.cachedPublicIdentity(ctx, "ranks:"+puuid, 10*time.Minute, &entries, func(ctx context.Context) error {
		err := p.get(ctx, p.platformHost(), "/lol/league/v4/entries/by-puuid/"+url.PathEscape(puuid), nil, &entries)
		if err == nil {
			p.observeProSeedRank(puuid, entries)
		}
		return err
	})
	return entries, err
}

func (p *riotProvider) topMasteries(ctx context.Context, puuid string, count int) ([]riotMasteryEntry, error) {
	var entries []riotMasteryEntry
	query := url.Values{"count": {strconv.Itoa(count)}}
	err := p.cachedPublicIdentity(ctx, "mastery:"+puuid+"|"+query.Encode(), 30*time.Minute, &entries, func(ctx context.Context) error {
		return p.get(ctx, p.platformHost(), "/lol/champion-mastery/v4/champion-masteries/by-puuid/"+url.PathEscape(puuid)+"/top", query, &entries)
	})
	return entries, err
}

func (p *riotProvider) matchIDs(ctx context.Context, puuid string, start, count int) ([]string, error) {
	return p.matchIDsFiltered(ctx, puuid, start, count, 0, "")
}

func (p *riotProvider) matchIDsFiltered(ctx context.Context, puuid string, start, count int, queueID int64, matchType string) ([]string, error) {
	var ids []string
	query := url.Values{"start": {strconv.Itoa(start)}, "count": {strconv.Itoa(count)}}
	if span, ok := ctx.Value(riotHistoryTimeRangeKey{}).(riotHistoryTimeRange); ok && span.Start > 0 {
		query.Set("startTime", strconv.FormatInt(span.Start, 10))
		if span.End > 0 {
			query.Set("endTime", strconv.FormatInt(span.End, 10))
		}
	}
	if queueID > 0 {
		query.Set("queue", strconv.FormatInt(queueID, 10))
	}
	if strings.TrimSpace(matchType) != "" {
		query.Set("type", strings.TrimSpace(matchType))
	}
	load := func(ctx context.Context) error {
		return p.get(ctx, p.clusterHost(), "/lol/match/v5/matches/by-puuid/"+url.PathEscape(puuid)+"/ids", query, &ids)
	}
	if overviewFreshHistory(ctx) {
		err := load(ctx)
		return ids, err
	}
	err := p.cachedPublicIdentity(ctx, "matchIDs:"+puuid+"|"+query.Encode(), time.Minute, &ids, load)
	return ids, err
}

// matchByID 带进程内缓存：对局 JSON 一旦生成就不会变化，翻页或
// 查看同场其他玩家时直接命中，显著节省官方接口配额。
func (p *riotProvider) matchByID(ctx context.Context, matchID string) (*riotMatch, error) {
	match, _, err := p.matchByIDWithCache(ctx, matchID)
	return match, err
}

func (p *riotProvider) matchByIDWithCache(ctx context.Context, matchID string) (*riotMatch, string, error) {
	return p.matchByIDWithCacheMode(ctx, matchID, false)
}

func (p *riotProvider) matchByIDWithCacheMode(ctx context.Context, matchID string, refresh bool) (*riotMatch, string, error) {
	for {
		result, status, err := p.loadRiotMatchFlight(ctx, matchID, refresh)
		if retry, waitErr := awaitRiotFlightHandoff(ctx, err); retry {
			if waitErr != nil {
				return nil, status, waitErr
			}
			continue
		}
		return result, status, err
	}
}

func (p *riotProvider) loadRiotMatchFlight(ctx context.Context, matchID string, refresh bool) (result *riotMatch, status string, resultErr error) {
	defer startRiotTimingProbe(ctx, "detail_cache")()
	defer func() {
		tracker, _ := ctx.Value(riotOverviewCostTrackerKey{}).(*riotOverviewCostTracker)
		if tracker == nil || resultErr != nil {
			return
		}
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		switch status {
		case "hit":
			tracker.matchesFromMemory++
		case "disk":
			tracker.matchesFromDisk++
		case "miss":
			tracker.matchesFromNetwork++
		}
	}()
	cacheLockDone := startRiotTimingProbe(ctx, "detail_cache_lock")
	p.cacheMu.Lock()
	cacheLockDone()
	if cached, ok := p.matchCache[matchID]; ok && (!refresh || !cached.Info.PerkStatsStale) {
		p.touchMatchLocked(matchID)
		generation := p.matchGeneration
		ticket := p.matchDiskTicket("riot-match-v4|" + matchID)
		p.cacheMu.Unlock()
		p.enqueueRiotMatchDisk(ctx, ticket, generation, nil, nil, nil)
		return cached, "hit", nil
	}
	if flight := p.matchFlights[matchID]; flight != nil && flight.generation == p.matchGeneration {
		if promoteRiotFlight(ctx, flight.priority) {
			defer close(flight.priority.done)
		}
		p.cacheMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, "miss", ctx.Err()
		case <-flight.done:
			p.cacheMu.Lock()
			cleared := flight.generation != p.matchGeneration
			p.cacheMu.Unlock()
			if cleared && ctx.Err() == nil {
				return p.matchByIDWithCacheMode(ctx, matchID, refresh)
			}
			// A departing leader must not poison another caller's live request.
			if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
				return p.matchByIDWithCacheMode(ctx, matchID, refresh)
			}
			if refresh && flight.err == nil && flight.match != nil && flight.match.Info.PerkStatsStale {
				return p.matchByIDWithCacheMode(ctx, matchID, true)
			}
			return flight.match, "hit", flight.err
		}
	}
	if p.matchFlights == nil {
		p.matchFlights = make(map[string]*riotMatchFlight)
	}
	ctx, priority := newRiotFlightPriority(ctx)
	defer finishRiotFlight(priority)
	flight := &riotMatchFlight{done: make(chan struct{}), generation: p.matchGeneration, priority: priority}
	p.matchFlights[matchID] = flight
	p.cacheMu.Unlock()
	defer func() {
		p.cacheMu.Lock()
		resultErr = riotFlightResultError(ctx, resultErr)
		flight.match, flight.err = result, resultErr
		if p.matchFlights[matchID] == flight {
			delete(p.matchFlights, matchID)
		}
		close(flight.done)
		p.cacheMu.Unlock()
	}()
	var match riotMatch
	status = "miss"
	key := "riot-match-v4|" + matchID
	if p.matchDisk != nil && validRiotMatchID(matchID) {
		if entry, err := p.matchDisk.readDisk(key); err == nil {
			if json.Unmarshal(entry.Data, &match) == nil && validRiotMatchContents(&match, matchID) {
				status = "disk"
			} else {
				p.discardRiotMatchDisk(key)
			}
		}
	}
	if status != "disk" {
		match = riotMatch{}
		if err := p.get(ctx, p.clusterHost(), "/lol/match/v5/matches/"+url.PathEscape(matchID), nil, &match); err != nil {
			return nil, "miss", err
		}
		if !validRiotMatchContents(&match, matchID) {
			return nil, "miss", errors.New("Riot 战绩详情缺少必要字段，可能接口已变更")
		}
	}
	storeLockDone := startRiotTimingProbe(ctx, "detail_store_lock")
	p.cacheMu.Lock()
	storeLockDone()
	// Successful details survive ordinary caller cancellation (R100). Only a
	// promoted background leader yields its result to the foreground flight.
	var diskTicket cacheDiskTicket
	store := false
	if flight.generation == p.matchGeneration && (flight.priority == nil || !flight.priority.promoted) {
		p.storeMatchLocked(matchID, &match)
		diskTicket = p.matchDiskTicket(key)
		store = true
	}
	p.cacheMu.Unlock()
	if store && validRiotMatchID(matchID) {
		var write *riotMatch
		if status != "disk" {
			write = &match
		}
		p.enqueueRiotMatchDisk(ctx, diskTicket, flight.generation, flight.priority, flight.done, write)
	}
	return &match, status, nil
}

// matchTimeline 读取单场对局的时间线（装备路线与技能加点用）。
// 韩服对局的 matchID 由 "KR_" + gameId 构成。
func (p *riotProvider) matchTimeline(ctx context.Context, matchID string) ([]timelineFrame, error) {
	ctx = context.WithValue(ctx, riotRequestSourceKey{}, "timeline")
	var timeline lcuGameTimeline
	if err := p.getLimited(ctx, p.clusterHost(), "/lol/match/v5/matches/"+url.PathEscape(matchID)+"/timeline", nil, &timeline, riotTimelineResponseMax); err != nil {
		return nil, err
	}
	frames := timeline.frames()
	if len(frames) == 0 {
		return nil, errors.New("Riot 未返回该对局的时间线")
	}
	return frames, nil
}

/* ---------- 数据映射 ---------- */

// riotLaneKeyValue 把单个位置字段规范化成 top/jungle/middle/bottom/utility。
// 空串、"Invalid" 之类无法识别的取值一律返回空串，含义是「这个字段没有给出
// 位置」——调用方必须把空串当证据缺失处理，不能把它当成某一条具体分路。
func riotLaneKeyValue(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "TOP":
		return "top"
	case "JUNGLE":
		return "jungle"
	case "MIDDLE", "MID":
		return "middle"
	case "BOTTOM":
		return "bottom"
	case "UTILITY", "SUPPORT":
		return "utility"
	}
	return ""
}

func riotPositionKey(participant riotParticipant) string {
	// 保持改动前的语义：只有 teamPosition 的**原始值**为空（含纯空白）才回退到
	// individualPosition。teamPosition 是非空但无效的值（例如 "Invalid"）时
	// **不回退**，直接返回空串——这是历史行为，不能顺手改掉。
	position := strings.ToUpper(strings.TrimSpace(participant.TeamPosition))
	if position == "" {
		position = strings.ToUpper(strings.TrimSpace(participant.IndividualPosition))
	}
	return riotLaneKeyValue(position)
}

// ---------------------------------------------------------------------------
// 「补位」标签：R119 引入，R121 P1-1 起**默认关闭**
//
// 口径现状（务必如实理解，不要当成已证实的事实）：Riot match-v5 的
// teamPosition 与 individualPosition **都是游戏服务器按对局中的实际表现推算
// 出来的「这名玩家最可能打的位置」**——individualPosition 是孤立地看这名玩家
// 时的最佳猜测，teamPosition 是再加上「每队各有一个上单、一个打野、一个中单……」
// 约束后的最佳猜测，官方一般建议用 teamPosition。文档没有任何一处说这两个字段
// 记录了大厅选位，也没有说它们记录了是否被补位。
//
// 所以下面这条规则**并不能检测补位**：它找出的是「孤立推算认不出位置、但加上
// 队伍约束后被分到某一路」的玩家。这类人更可能是提前退出、挂机、极端打法，或者
// 撞上 Riot 已知的数据缺失（developer-relations issue #554：JP1 排位约 0.9% 的
// 对局 individualPosition=INVALID 且 teamPosition 为空）。
//
// R121 真机探测在 LCU champ-select myTeam 中找到了直接的 isAutofilled，
// 仅供实时对局使用；这里仍是 match-v5 的历史对局推断，不与直接字段混用。
//
// 在真机对照证明候选对应真实补位之前，
// autofillLabelGate 保持 false：界面不出标签，但候选计算与诊断计数照常运行，
// 用来收集真机数据。
// ---------------------------------------------------------------------------

// autofillLabelGate 是「补位」标签的总开关，默认关闭（R121 P1-1）。
// 打开的前置条件：真机对照证明「individualPosition 缺失」确实对应真实补位。
// 用变量而不是常量，是为了让测试能翻转它、验证「打开」这条路径（对抗变异要求）。
var autofillLabelGate = false

const (
	// autofillMinIndividualCoveragePercent 是整场覆盖率护栏：有效
	// individualPosition 的覆盖率低于该值就整场降级。R121 P2-2 之前只要求
	// 「任意 1 人有值」，实测一场里只有 1 人带个人位置时，其余 9 人会被全部误标。
	autofillMinIndividualCoveragePercent = 90
	// autofillMaxFlaggedPercent 是第二道护栏：一局里候选占比超过该值就整场降级。
	// 同一局多人补位是可能的，但 10 人里 9 个几乎一定是数据问题。当前覆盖率护栏
	// 更严（≥90% 覆盖意味着最多 10% 候选），这条一般轮不到触发；保留它是为了
	// 将来放宽覆盖率时不会立刻出现大面积误标。
	autofillMaxFlaggedPercent = 30
)

// autofillCoverageInsufficient 报告有效个人位置的覆盖率是否低于门槛。
func autofillCoverageInsufficient(known, total int) bool {
	if total <= 0 {
		return true
	}
	return known*100 < total*autofillMinIndividualCoveragePercent
}

// autofillFlagRatioExcessive 报告候选占比是否高到只能解释成数据问题。
func autofillFlagRatioExcessive(flagged, total int) bool {
	if total <= 0 {
		return false
	}
	return flagged*100 > total*autofillMaxFlaggedPercent
}

// riotAutofillCandidates 是纯计算：**不看总开关**，永远按数据形状算出候选，
// 第二个返回值说明这一场到底有没有拿到可用的位置证据。诊断计数走这一条，
// 所以开关关闭期间仍然能收集真机数据（R121 P1-1 的明确要求）。
//
// 范围门禁：只在召唤师峡谷的单双排（420）与灵活组排（440）里计算，其余队列
// 一律 false——海克斯大乱斗等模式没有可用于此规则的位置字段。
func riotAutofillCandidates(info *riotMatchInfo) ([]bool, bool) {
	if info == nil || len(info.Participants) == 0 {
		return nil, false
	}
	total := len(info.Participants)
	flags := make([]bool, total)
	if !seasonClassicRankedQueue(info.QueueID) {
		return flags, false
	}
	individualKnown, teamKnown := 0, 0
	for _, raw := range info.Participants {
		if riotLaneKeyValue(raw.IndividualPosition) != "" {
			individualKnown++
		}
		if riotLaneKeyValue(raw.TeamPosition) != "" {
			teamKnown++
		}
	}
	// 整场护栏一（覆盖率）：响应残缺或只拿到半场数据时，缺失的人会被成片误标，
	// 因此宁可整场不出标签，并把 evidence 置为 false 供诊断计数。
	if teamKnown == 0 || autofillCoverageInsufficient(individualKnown, total) {
		return flags, false
	}
	flagged := 0
	for index, raw := range info.Participants {
		// 这名玩家连最终分路都没有（Riot issue #554 的形状）：那是数据缺失，
		// 不是补位证据，跳过。去掉这一句会让这类玩家被误标（R121 P2-1）。
		if riotLaneKeyValue(raw.TeamPosition) == "" {
			continue
		}
		if riotLaneKeyValue(raw.IndividualPosition) == "" {
			flags[index] = true
			flagged++
		}
	}
	// 整场护栏二（候选占比）。
	if autofillFlagRatioExcessive(flagged, total) {
		for index := range flags {
			flags[index] = false
		}
		return flags, false
	}
	return flags, true
}

// riotAutofillFlags 是对外口径：总开关关闭时一律全 false、evidence=false，
// JSON 里不会出现 autofill 键（omitempty 保证既有响应逐字节不变）。
// 只有它参与界面标签；诊断计数一律走 riotAutofillCandidates。
func riotAutofillFlags(info *riotMatchInfo) ([]bool, bool) {
	if !autofillLabelGate {
		if info == nil {
			return nil, false
		}
		return make([]bool, len(info.Participants)), false
	}
	return riotAutofillCandidates(info)
}

func riotMatchDurationSeconds(info *riotMatchInfo) int64 {
	duration := info.GameDuration
	// 2021 年中之前的对局 gameDuration 单位是毫秒（无 gameEndTimestamp 字段）。
	if info.GameEndTimestamp == 0 && duration > 20000 {
		duration /= 1000
	}
	return duration
}

func riotMatchInfoIsRemake(info *riotMatchInfo) bool {
	if info == nil {
		return false
	}
	explicitRemake := false
	surrendered := false
	hasWinner := false
	for _, participant := range info.Participants {
		explicitRemake = explicitRemake || participant.GameEndedInEarlySurrender
		surrendered = surrendered || participant.GameEndedInSurrender
		hasWinner = hasWinner || participant.Win
	}
	for _, team := range info.Teams {
		hasWinner = hasWinner || team.Win
	}
	return isRemakeGame(explicitRemake, surrendered, riotMatchDurationSeconds(info), info.QueueID, info.GameMode, info.GameType, hasWinner)
}

func riotConvertMatch(match *riotMatch, subjectPUUID string, names map[int64]string, catalogs ...map[int64]string) gameplayMatch {
	var labels map[int64]string
	if len(catalogs) > 0 {
		labels = catalogs[0]
	}
	region := riotPlatform(strings.SplitN(match.Metadata.MatchID, "_", 2)[0])
	if region == "" {
		region = riotRegionKR
	}
	return convertRiotMatchInfo(&match.Info, subjectPUUID, names, labels, region, "")
}

// convertRiotMatchInfo 把 Match-V5 风格的对局转换为界面模型；region 标注
// 韩服，serverID 标注国服子服务器，两者共同进入后端匿名引用作用域。
func convertRiotMatchInfo(info *riotMatchInfo, subjectPUUID string, names map[int64]string, queueLabels map[int64]string, region, serverID string) gameplayMatch {
	duration := riotMatchDurationSeconds(info)
	createdAt := normalizeEpochMillis(info.GameCreation)
	if createdAt <= 0 && info.GameEndTimestamp > 0 {
		// 个别对局缺少 gameCreation：用结束时间倒推开局时间兜底。
		createdAt = normalizeEpochMillis(info.GameEndTimestamp) - duration*1000
	}
	remake := riotMatchInfoIsRemake(info)
	label := queueLabel(info.QueueID, info.GameMode, queueLabels)
	// R127 P1-c.2：把 gameStartTimestamp / gameEndTimestamp 一起带下去。之前只传
	// gameCreation（房间创建时间），韩服平均段位拿它去对 OP.GG 的记录，23 场一场
	// 都对不上。缺少结束时间时用开局时间 + 时长兜底，不编造数据。
	startedAt := normalizeEpochMillis(info.GameStartTimestamp)
	endedAt := normalizeEpochMillis(info.GameEndTimestamp)
	if endedAt <= 0 && startedAt > 0 && duration > 0 {
		endedAt = startedAt + duration*1000
	}
	result := gameplayMatch{
		PerkStatsStale: info.PerkStatsStale,
		GameID:         info.GameID,
		CreatedAt:      createdAt,
		Duration:       duration,
		StartedAt:      startedAt,
		EndedAt:        endedAt,
		QueueID:        info.QueueID,
		QueueLabel:     label,
		ModeGroup:      queueModeGroupForLabel(info.QueueID, info.GameMode, info.MapID, label),
		GameMode:       info.GameMode,
		GameType:       info.GameType,
		MapID:          info.MapID,
	}
	if remake {
		result.Result = "remake"
	}
	autofillFlags, _ := riotAutofillFlags(info)
	for participantIndex, raw := range info.Participants {
		name := strings.TrimSpace(raw.RiotIDGameName)
		if name == "" {
			name = strings.TrimSpace(raw.SummonerName)
		}
		hidden := name == ""
		if hidden {
			name = "隐藏玩家"
		}
		perkIDs := make([]int64, 0, 9)
		perkStats := riotParticipantPerkStats(raw, info.PerkStatsStale)
		var primaryStyle, subStyle int64
		for index, style := range raw.Perks.Styles {
			if index == 0 || strings.EqualFold(style.Description, "primaryStyle") {
				if primaryStyle == 0 {
					primaryStyle = style.Style
				}
			} else if subStyle == 0 {
				subStyle = style.Style
			}
			for _, selection := range style.Selections {
				if selection.Perk > 0 {
					perkIDs = append(perkIDs, selection.Perk)
				}
			}
		}
		for _, statPerk := range []int64{raw.Perks.StatPerks.Offense, raw.Perks.StatPerks.Flex, raw.Perks.StatPerks.Defense} {
			if statPerk > 0 {
				perkIDs = append(perkIDs, statPerk)
			}
		}
		cs := raw.TotalMinionsKilled + raw.NeutralMinionsKilled
		augments := make([]int64, 0, 6)
		for _, augment := range []int64{raw.PlayerAugment1, raw.PlayerAugment2, raw.PlayerAugment3, raw.PlayerAugment4, raw.PlayerAugment5, raw.PlayerAugment6} {
			if augment > 0 {
				augments = append(augments, augment)
			}
		}
		reference := normalizeGameplayReference(gameplayReference{
			PlayerRef: raw.PUUID, GameName: raw.RiotIDGameName, TagLine: raw.RiotIDTagline,
			DisplayName: raw.SummonerName, ProfileIconID: raw.ProfileIcon, Region: region, ServerID: serverID,
		})
		spell1ID, spell2ID := raw.Summoner1ID, raw.Summoner2ID
		if spell1ID == 0 {
			spell1ID = raw.Spell1ID
		}
		if spell2ID == 0 {
			spell2ID = raw.Spell2ID
		}
		participant := gameplayParticipant{
			ParticipantID: raw.ParticipantID, TeamID: raw.TeamID, PlayerRef: reference.PlayerRef,
			DisplayName: name, GameName: raw.RiotIDGameName, TagLine: raw.RiotIDTagline, ProfileIconID: raw.ProfileIcon,
			ChampionID: raw.ChampionID, ChampionName: championName(names, raw.ChampionID), ChampionLevel: raw.ChampLevel,
			Spell1ID: spell1ID, Spell2ID: spell2ID, PrimaryStyleID: primaryStyle, SubStyleID: subStyle,
			PerkIDs: perkIDs, PerkStats: perkStats, ItemIDs: itemSlots(raw.Item0, raw.Item1, raw.Item2, raw.Item3, raw.Item4, raw.Item5, raw.Item6),
			Position: riotPositionKey(raw),
			Autofill: participantIndex < len(autofillFlags) && autofillFlags[participantIndex],
			Kills:    raw.Kills, Deaths: raw.Deaths, Assists: raw.Assists,
			KDA: ratio(raw.Kills+raw.Assists, raw.Deaths), CS: cs,
			LaneCS: raw.TotalMinionsKilled, JungleCS: raw.NeutralMinionsKilled, CSPerMinute: perMinute(cs, duration),
			Gold: raw.GoldEarned, Damage: raw.TotalDamageDealtToChampions, DamageTaken: historyIntValue(raw.TotalDamageTaken),
			VisionScore: raw.VisionScore, WardsPlaced: raw.WardsPlaced, WardsKilled: raw.WardsKilled,
			ControlWardsBought: historyIntValue(raw.VisionWardsBoughtInGame),
			Win:                raw.Win, Hidden: hidden, MultiKill: raw.LargestMultiKill, scoreMissing: raw.scoreMissing,
			DamageSelfMitigated:            historyIntValue(raw.DamageSelfMitigated),
			TotalHealsOnTeammates:          historyIntValue(raw.TotalHealsOnTeammates),
			TotalDamageShieldedOnTeammates: historyIntValue(raw.TotalDamageShieldedOnTeammates),
			TimeCCingOthers:                historyIntValue(raw.TimeCCingOthers),
			DamageDealtToBuildings:         historyIntValue(raw.DamageDealtToBuildings),
			TurretTakedowns:                historyIntValue(raw.TurretTakedowns),
			DoubleKills:                    historyIntValue(raw.DoubleKills),
			TripleKills:                    historyIntValue(raw.TripleKills),
			QuadraKills:                    historyIntValue(raw.QuadraKills),
			PentaKills:                     historyIntValue(raw.PentaKills),
			TotalHeal:                      historyIntValue(raw.TotalHeal),
			DamageDealtToTurrets:           historyIntValue(raw.DamageDealtToTurrets),
			SoloKills:                      historyIntValue(raw.Challenges.SoloKills),
			KnockEnemyIntoTeamAndKill:      historyIntValue(raw.Challenges.KnockEnemyIntoTeamAndKill),
			KillsNearEnemyTurret:           historyIntValue(raw.Challenges.KillsNearEnemyTurret),
			KillsUnderOwnTurret:            historyIntValue(raw.Challenges.KillsUnderOwnTurret),
			MaxCsAdvantageOnLaneOpponent:   historyIntValue(raw.Challenges.MaxCsAdvantageOnLaneOpponent),
			DragonTakedowns:                historyIntValue(raw.Challenges.DragonTakedowns), BaronTakedowns: historyIntValue(raw.Challenges.BaronTakedowns), RiftHeraldTakedowns: historyIntValue(raw.Challenges.RiftHeraldTakedowns),
			SubteamID: raw.PlayerSubteamID, Placement: raw.SubteamPlacement, AugmentIDs: augments, reference: reference,
		}
		result.Participants = append(result.Participants, participant)
		if subjectPUUID != "" && raw.PUUID == subjectPUUID {
			result.SubjectParticipantID = raw.ParticipantID
			if remake {
				continue
			} else if raw.Win {
				result.Result = "win"
			} else {
				result.Result = "loss"
			}
		}
	}
	if result.Result == "" {
		result.Result = "unknown"
	}
	teamByID := make(map[int64]gameplayTeam)
	for _, raw := range info.Teams {
		teamByID[raw.TeamID] = gameplayTeam{
			TeamID: raw.TeamID, Win: raw.Win,
			TowerKills: raw.Objectives.Tower.Kills, DragonKills: raw.Objectives.Dragon.Kills,
			BaronKills: raw.Objectives.Baron.Kills, InhibitorKills: raw.Objectives.Inhibitor.Kills,
		}
	}
	for _, participant := range result.Participants {
		team := teamByID[participant.TeamID]
		team.TeamID = participant.TeamID
		team.Kills += participant.Kills
		team.Gold += participant.Gold
		team.Damage += participant.Damage
		if participant.DamageTaken != nil {
			team.DamageTaken += *participant.DamageTaken
		}
		team.VisionScore += participant.VisionScore
		team.CS += participant.CS
		teamByID[participant.TeamID] = team
	}
	for _, team := range teamByID {
		result.Teams = append(result.Teams, team)
	}
	sort.Slice(result.Teams, func(i, j int) bool { return result.Teams[i].TeamID < result.Teams[j].TeamID })
	applyArenaResults(&result)
	applyMatchScores(&result)
	return result
}

/* ---------- 总览装配 ---------- */

// riotChampionNames 合并 Data Dragon 中文英雄目录与本机客户端目录，
// 未连接客户端时仍能显示中文英雄名。
func (a *app) riotChampionNames(ctx context.Context) map[int64]string {
	names := a.riot.champions.championNamesZH(ctx)
	for id, name := range a.championNames() {
		names[id] = name
	}
	return names
}

func (a *app) loadRiotOverview(ctx context.Context, reference gameplayReference, begIndex, count int, filters ...string) (gameplayOverview, error) {
	if batch, _ := ctx.Value(matchScoreBatchKey{}).(*matchScoreBatch); batch == nil {
		var own *matchScoreBatch
		ctx, own = newMatchScoreBatch(ctx)
		defer a.finishMatchScoreBatch(own)
	}
	matchFilter := riotOverviewFilter(filters)
	if a.riot == nil {
		return gameplayOverview{}, errors.New("Riot 查询通道未初始化")
	}
	bounded, cancel := context.WithTimeout(ctx, 24500*time.Millisecond)
	defer cancel()
	ctx = bounded
	provider := a.riot.forPlatform(reference.Region)
	if !isRiotBackground(ctx) {
		done := beginRiotForeground(provider)
		defer done()
	}
	ctx = withRiotPlatform(ctx, provider.region())
	ctx = withRiotSingleWaitLimit(ctx, 5*time.Second)
	semaphore := make(chan struct{}, provider.detailConcurrency())
	ctx = context.WithValue(ctx, riotDetailSlotsKey{}, semaphore)
	started := time.Now()
	tracker := &riotOverviewCostTracker{}
	ctx = context.WithValue(ctx, riotOverviewCostTrackerKey{}, tracker)
	matchesRequested, matchesLoaded := 0, 0
	var profileWait sync.WaitGroup
	defer func() {
		waitRiotProfile(ctx, &profileWait)
		if provider.champions == nil || provider.champions.diag == nil {
			return
		}
		matchesFailed, firstErrorKind := tracker.matchFailureSnapshot()
		provider.champions.diag(map[string]any{
			"event": "riot_overview_cost", "cancel_reason": riotCancelReason(ctx), "duration_ms": time.Since(started).Milliseconds(),
			"matches_requested": matchesRequested, "matches_loaded": matchesLoaded,
			"matches_failed": matchesFailed, "first_error_kind": firstErrorKind,
			"error_kind":         tracker.accountFailureSnapshot(),
			"rate_limited_count": tracker.rateLimitCount(),
			"limiter_queue_ms":   tracker.queueWait.Milliseconds(), "matches_from_disk": tracker.matchesFromDisk,
			"matches_from_memory": tracker.matchesFromMemory, "matches_from_network": tracker.matchesFromNetwork,
			"details_inflight_peak": tracker.peakInFlight, "detail_concurrency": provider.detailConcurrency(),
		})
	}()
	phases := overviewPhasesFromContext(ctx)
	phaseStarted := time.Now()
	puuid := strings.TrimSpace(reference.PlayerRef)
	if reference.OPGGIdentity {
		puuid = ""
		reference.PlayerRef, reference.AlternatePlayerRef = "", ""
		reference.OPGGIdentity = false
	}
	if begIndex > 0 {
		release, err := provider.reserveOverviewPage(ctx, count)
		if err != nil {
			return gameplayOverview{}, err
		}
		defer release()
	}
	gameName := strings.TrimSpace(reference.GameName)
	tagLine := strings.TrimSpace(reference.TagLine)
	resolvedScope := reference.RiotCredentialScope
	if puuid == "" {
		lookupCtx := riotPinnedIdentityContext(ctx)
		resolvedScope = riotCredentialScope(lookupCtx)
		var account riotAccount
		err := errRiotNotFound
		if tagLine != "" {
			account, err = provider.accountByRiotID(lookupCtx, gameName, tagLine)
		}
		if !reference.ExactRiotID && errors.Is(err, errRiotNotFound) {
			// 编号错误或玩家改过名时，Riot 的精确查询会直接 404，而 OP.GG
			// 按名称模糊搜索仍能找到人。这里用 OP.GG 自动补全接口纠正
			// 编号后重查一次，让搜索体验与 OP.GG 一致。
			if corrected, ok := a.opggResolveRiotID(ctx, gameName); ok && !strings.EqualFold(corrected.TagLine, tagLine) {
				account, err = provider.accountByRiotID(lookupCtx, corrected.GameName, corrected.TagLine)
			}
		}
		if errors.Is(err, errRiotNotFound) {
			if tagLine == "" {
				tracker.recordAccountFailure(err)
				return gameplayOverview{}, riotNotFoundError("没有找到玩家「%s」：请补全 # 后的编号，或核对名称拼写", gameName)
			}
			tracker.recordAccountFailure(err)
			return gameplayOverview{}, riotNotFoundError("没有找到 Riot ID「%s#%s」：编号可能不对，请核对后重试", gameName, tagLine)
		}
		if err != nil {
			tracker.recordAccountFailure(err)
			return gameplayOverview{}, err
		}
		puuid = account.PUUID
		resolvedScope = account.scope
		gameName = account.GameName
		tagLine = account.TagLine
	}
	ctx = context.WithValue(ctx, riotLookupIdentityKey{}, riotLookupIdentity{gameName, tagLine, puuid, resolvedScope})
	if overviewHeadProbe(ctx) {
		ids, err := provider.matchIDsForOverview(ctx, puuid, 0, 5, matchFilter)
		if err != nil {
			return gameplayOverview{}, err
		}
		names, labels := a.riotChampionNames(ctx), a.riotQueueLabels(ctx)
		matches := make([]gameplayMatch, 0, len(ids))
		for _, id := range ids {
			detail, err := provider.matchByID(ctx, id)
			if err != nil {
				return gameplayOverview{}, err
			}
			match := riotConvertMatch(detail, riotMatchSubjectPUUID(detail, puuid, gameName, tagLine), names, labels)
			a.recordMatchScores("riot", match, ctx)
			if !isCustomGameplayMatch(match) {
				matches = append(matches, match)
			}
		}
		response := gameplayOverview{Matches: matches, Pagination: riotOverviewPagination(0, len(ids), 5, matchFilter)}
		a.publicizeOverviewReferences(&response)
		return response, nil
	}

	phases.markSpan("account", phaseStarted, time.Now())
	cardReference := mergeGameplayReferences(gameplayReference{PlayerRef: puuid, GameName: gameName, TagLine: tagLine, Region: provider.region()}, reference)
	cardPlayer := Summoner{PUUID: puuid, GameName: gameName, TagLine: tagLine, ProfileIconID: reference.ProfileIconID, SummonerLevel: reference.SummonerLevel}
	phaseStarted = time.Now()
	capabilities := make([]EndpointCapability, 0, 5)
	// Once the account is known these reads are independent. In particular,
	// restart hits should not serialize match IDs behind public metadata.
	summonerReady, ranksReady, masteriesReady := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var summoner riotSummoner
	var names, queueLabels map[int64]string
	var ids []string
	var summonerErr, idsErr error
	var identityReads, championNamesRead sync.WaitGroup
	identityReads.Add(1)
	profileWait.Add(1)
	championNamesRead.Add(1)
	defer championNamesRead.Wait()
	go func() {
		defer a.recoverPanic("riot_api.loadRiotOverview.1")
		defer close(summonerReady)

		defer profileWait.Done()
		started := time.Now()
		summoner, summonerErr = provider.summonerByPUUID(ctx, puuid)
		if summonerErr == nil && begIndex == 0 {
			profile := cardPlayer
			profile.ProfileIconID = summoner.ProfileIconID
			profile.SummonerLevel = summoner.SummonerLevel
			a.publishOverviewCards(ctx, profile, cardReference, false, nil, nil, EndpointCapability{Name: "summoner", State: capabilityAvailable, Count: 1})
		}
		phases.markSpan("summoner", started, time.Now())
	}()
	go func() {
		defer a.recoverPanic("riot_api.loadRiotOverview.2")

		defer championNamesRead.Done()
		started := time.Now()
		names = a.riotChampionNames(ctx)
		queueLabels = a.riotQueueLabels(ctx)
		phases.markSpan("champion_names", started, time.Now())
	}()
	go func() {
		defer a.recoverPanic("riot_api.loadRiotOverview.3")

		defer identityReads.Done()
		started := time.Now()
		ids, idsErr = provider.matchIDsForOverview(ctx, puuid, begIndex, count, matchFilter)
		if idsErr == nil && begIndex == 0 && matchFilter == "all" {
			recordOverviewAllHistory(ctx, ids)
		}
		phases.markSpan("matchIDs", started, time.Now())
	}()
	// Ranks/masteries need only the resolved account, not the match ID list.
	// Launch them now so a slow history request cannot delay the profile header.
	var ranks []gameplayRank
	var rankCapability EndpointCapability
	var masteries []gameplayMastery
	var masteryCapability EndpointCapability
	var historicalRanks []gameplayHistoricalRank
	if begIndex == 0 {
		profileWait.Add(2)
		go func() {
			defer a.recoverPanic("riot_api.loadRiotOverview.4")
			defer close(ranksReady)

			defer profileWait.Done()
			started := time.Now()
			ranks, rankCapability = provider.loadRiotRanks(ctx, puuid)
			a.publishOverviewCards(ctx, cardPlayer, cardReference, false, ranks, nil, rankCapability)
			phases.markSpan("ranks", started, time.Now())
		}()
		go func() {
			defer a.recoverPanic("riot_api.loadRiotOverview.5")
			defer close(masteriesReady)

			defer profileWait.Done()
			started := time.Now()
			championNamesRead.Wait()
			masteries, masteryCapability = provider.loadRiotMasteries(ctx, puuid, names)
			a.publishOverviewCards(ctx, cardPlayer, cardReference, false, nil, masteries, masteryCapability)
			phases.markSpan("mastery", started, time.Now())
		}()
	}
	if begIndex == 0 && !strings.EqualFold(strings.TrimSpace(reference.Privacy), "PRIVATE") {
		a.startOPGGHistoricalRanks(cardReference, gameName, tagLine, puuid, reference.Privacy)
	}
	identityReads.Wait()
	reference = mergeGameplayReferences(gameplayReference{PlayerRef: puuid, GameName: gameName, TagLine: tagLine, Region: provider.region()}, reference)
	err := idsErr
	if err != nil && !errors.Is(err, errRiotNotFound) {
		return gameplayOverview{}, err
	}
	matchesRequested = len(ids)
	if begIndex == 0 {
		if !strings.EqualFold(strings.TrimSpace(reference.Privacy), "PRIVATE") {
			started := time.Now()
			historicalRanks = a.cachedOPGGHistoricalRanks(puuid, provider.region())
			// R127 P1-c.4：与总览并行预热 OP.GG 对局列表，平均段位不再等卡片
			// 渲染完、滚动到可见才开始取（那一次要 1.5–3.6 秒）。
			a.startOPGGGameTiers(gameName, tagLine, puuid, provider.region())
			phases.markSpan("opgg-historical", started, time.Now())
		}
	}
	matches := make([]gameplayMatch, 0, len(ids))
	loadedDetails := 0
	var loadMu sync.Mutex
	var wait sync.WaitGroup
	detailsStarted := time.Now()
	details := make([]*riotMatch, len(ids))
	progress, _ := ctx.Value(riotOverviewProgressKey{}).(func(gameplayOverview))
	cardProgress, _ := ctx.Value(localOverviewCardsProgressKey{}).(func(gameplayOverview))
	type detailResult struct {
		index  int
		detail *riotMatch
		err    error
	}
	completedDetails := make(chan detailResult, len(ids))
	var detailLoadErr error
	publishPartial := func(cardOnly ...bool) {
		if progress == nil && cardProgress == nil {
			return
		}
		championNamesRead.Wait()
		loadMu.Lock()
		ready := append([]*riotMatch(nil), details...)
		loadMu.Unlock()
		partial := gameplayOverview{Player: gameplayPlayer{PlayerRef: puuid, DisplayName: gameName, GameName: gameName, TagLine: tagLine, ProfileIconID: reference.ProfileIconID, SummonerLevel: reference.SummonerLevel, Region: provider.region(), reference: reference}, Pagination: riotOverviewPagination(begIndex, len(ids), count, matchFilter)}
		partial.Matches = make([]gameplayMatch, 0, len(ready))
		partial.ProfilePending = true
		select {
		case <-summonerReady:
			if summonerErr == nil {
				partial.Player.ProfileIconID = summoner.ProfileIconID
				partial.Player.SummonerLevel = summoner.SummonerLevel
				partial.ProfilePending = false
			}
		default:
		}
		select {
		case <-ranksReady:
			partial.Ranks = ranks
			partial.Capabilities = append(partial.Capabilities, rankCapability)
		default:
		}
		select {
		case <-masteriesReady:
			partial.Masteries = masteries
			partial.Capabilities = append(partial.Capabilities, masteryCapability)
		default:
		}
		for _, detail := range ready {
			if detail != nil {
				a.checkArenaRiotMatchTruth(detail)
				match := riotConvertMatch(detail, riotMatchSubjectPUUID(detail, puuid, gameName, tagLine), names, queueLabels)
				a.recordMatchScores("riot", match, ctx)
				if !isCustomGameplayMatch(match) {
					partial.Matches = append(partial.Matches, match)
				}
			}
		}
		partial.HistoryRequested, partial.HistoryLoaded = len(ids), len(partial.Matches)
		partial.Pagination.Partial = partial.HistoryLoaded < len(ids)
		deriveRiotOverviewStats(&partial, puuid, names, provider.region())
		a.completeOverviewBackground(&partial, puuid)

		a.publicizeOverviewReferences(&partial)
		if len(cardOnly) > 0 && cardOnly[0] {
			if cardProgress != nil {
				cardProgress(partial)
			}
		} else if progress != nil {
			progress(partial)
		}
	}
	// All workers remain cancellable; admission follows the newest-first ID order.
	admission := make([]chan struct{}, len(ids)+1)
	for i := range admission {
		admission[i] = make(chan struct{})
	}
	close(admission[0])
	for index := range ids {
		wait.Add(1)
		go func(index int) {
			defer a.recoverPanic("riot_api.loadRiotOverview.6")
			defer wait.Done()
			result := detailResult{index: index}
			defer func() { completedDetails <- result }()
			select {
			case <-admission[index]:
			case <-ctx.Done():
				return
			}
			select {
			case semaphore <- struct{}{}:
				close(admission[index+1])
			case <-ctx.Done():
				return
			}
			defer func() { <-semaphore }()
			detailDone := startRiotTimingProbe(ctx, "detail_worker")
			result.detail, _, result.err = provider.matchByIDWithCache(ctx, ids[index])
			detailDone()
		}(index)
	}
	previewLoaded := 0
	firstMatchSent := false
	cardLoaded := 0
	for range ids {
		result := <-completedDetails
		loadMu.Lock()
		if result.err != nil {
			tracker.recordMatchFailure(result.err)
			if detailLoadErr == nil || riotErrorStatus(detailLoadErr) == http.StatusTooManyRequests {
				detailLoadErr = result.err
			}
		} else if result.detail != nil {
			details[result.index] = result.detail
			loadedDetails++
		}
		loaded := loadedDetails
		loadMu.Unlock()
		if loaded > 0 && !firstMatchSent {
			publishPartial(true)
			firstMatchSent = true
			cardLoaded = loaded
		}
		if loaded > cardLoaded {
			publishPartial(true)
			cardLoaded = loaded
		}
		if loaded > previewLoaded && (loaded >= 5 && (previewLoaded == 0 || loaded-previewLoaded >= 2) || loaded == len(ids)) {
			publishPartial()
			previewLoaded = loaded
		}
	}
	wait.Wait()
	if progress != nil && (detailLoadErr != nil || ctx.Err() != nil) {
		publishPartial()
	}
	phases.markSpan("details", detailsStarted, time.Now())
	matchesLoaded = loadedDetails
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && detailLoadErr != nil && riotErrorStatus(detailLoadErr) == http.StatusTooManyRequests {
			return gameplayOverview{}, detailLoadErr
		}
		return gameplayOverview{}, ctx.Err()
	}
	waitRiotProfile(ctx, &profileWait)
	publishPartial() // Flush metadata even when the final frame becomes an error.
	if errors.Is(summonerErr, errRiotNotFound) {
		return gameplayOverview{}, riotNotFoundError("「%s#%s」不在%s（该 Riot ID 属于其他大区）", gameName, tagLine, riotRegionLabel(provider.region()))
	}
	if summonerErr != nil {
		return gameplayOverview{}, summonerErr
	}
	capabilities = append(capabilities, EndpointCapability{Name: "summoner", Path: "riot: /lol/summoner/v4/summoners/by-puuid", State: capabilityAvailable, Count: 1})
	reference.ProfileIconID, reference.SummonerLevel = summoner.ProfileIconID, summoner.SummonerLevel
	championNamesRead.Wait()
	for _, detail := range details {
		if detail == nil {
			continue
		}
		a.checkArenaRiotMatchTruth(detail)
		match := riotConvertMatch(detail, riotMatchSubjectPUUID(detail, puuid, gameName, tagLine), names, queueLabels)
		a.recordMatchScores("riot", match, ctx)

		if !isCustomGameplayMatch(match) {
			matches = append(matches, match)
		}
	}
	perkInfos := make([]*riotMatchInfo, 0, len(details))
	for _, detail := range details {
		if detail != nil {
			perkInfos = append(perkInfos, &detail.Info)
		}
	}
	a.recordRiotPerkDiagnostics("riot", perkInfos, puuid, 0)
	modes := map[string]int{}
	maxItems := 0
	for _, match := range matches {
		modes[match.ModeGroup]++
		for _, player := range match.Participants {
			n := 0
			for _, id := range player.ItemIDs {
				if id > 0 {
					n++
				}
			}
			maxItems = max(maxItems, n)
		}
	}
	a.recordDiagnostic(map[string]any{"event": "riot_matches_summary", "matches": len(matches), "modes": modes, "max_items": maxItems})
	historyCapability := EndpointCapability{Name: "match-history", Path: "riot: /lol/match/v5/matches/by-puuid", State: capabilityAvailable, Count: len(ids)}
	if err != nil {
		historyCapability.State = capabilityUnsupported
		historyCapability.Detail = "Riot 未返回该玩家的战绩列表"
	}
	capabilities = append(capabilities, historyCapability)
	detailCapability := EndpointCapability{Name: "match-details", Path: "riot: /lol/match/v5/matches/{matchId}", Count: loadedDetails}
	switch {
	case len(ids) == 0 || loadedDetails == len(ids):
		detailCapability.State = capabilityAvailable
	case loadedDetails > 0:
		detailCapability.State = capabilityFailed
		detailCapability.Detail = "部分对局详情暂不可用，已保留可核验的场次"
	default:
		detailCapability.State = capabilityFailed
		detailCapability.Detail = "对局详情读取失败，请稍后重试"
	}
	capabilities = append(capabilities, detailCapability)
	response := gameplayOverview{
		Player: gameplayPlayer{
			PlayerRef: puuid, DisplayName: gameName, GameName: gameName, TagLine: tagLine,
			ProfileIconID: summoner.ProfileIconID, SummonerLevel: summoner.SummonerLevel,
			Region: provider.region(), Hidden: gameName == "", PrivateHistory: strings.EqualFold(strings.TrimSpace(reference.Privacy), "PRIVATE"),
			IsCurrent: false, reference: reference,
		},
		Matches:      matches,
		Capabilities: capabilities,
		// Count 使用服务器返回的 ID 数（个别对局详情读取失败时 matches 会
		// 少于 ids），保证前端推进下一页偏移量时不会与本页重叠。
		Pagination: riotOverviewPagination(begIndex, len(ids), count, matchFilter),
	}

	if begIndex > 0 {
		a.publicizeOverviewReferences(&response)
		if progress != nil {
			return response, detailLoadErr
		}
		return response, nil
	}
	waitRiotProfile(ctx, &profileWait)
	if progress != nil && tracker.profileQuotaError != nil {
		publishPartial()
		if detailLoadErr != nil && riotErrorStatus(detailLoadErr) != http.StatusTooManyRequests {
			return response, detailLoadErr
		}
		return response, tracker.profileQuotaError
	}
	if ctx.Err() != nil {
		return gameplayOverview{}, ctx.Err()
	}
	capabilities = append(capabilities, rankCapability)
	capabilities = append(capabilities, masteryCapability)
	// 汇总统计基于当前已读取的这一页战绩：Riot Personal Key 配额有限，
	// 不像本机客户端那样一次拉取 100 场样本。
	capabilities = append(capabilities, EndpointCapability{Name: "seven-day-history", Path: "riot: 复用本页战绩样本", State: capabilityAvailable, Count: len(matches), Detail: fmt.Sprintf("基于最近 %d 场计算 30 天排位与活跃时段", len(matches))})
	response.Ranks = ranks
	if latest := a.cachedOPGGHistoricalRanks(puuid, provider.region()); len(latest) > 0 {
		historicalRanks = latest
	}
	response.HistoricalRanks = historicalRanks
	response.Masteries = masteries
	// 韩服拿不到客户端个人主页背景（Riot API 无此字段），退回最高熟练度英雄原画。
	a.completeOverviewBackground(&response, puuid)
	response.Capabilities = capabilities
	response.HistoryRequested, response.HistoryLoaded = len(ids), len(matches)
	response.Pagination.Partial = loadedDetails < len(ids)
	deriveRiotOverviewStats(&response, puuid, names, provider.region())
	// Never crawl a KR season in the background: it shares the foreground Riot budget.
	response.SeasonStatsProgress = seasonStatsProgress{Unavailable: true, Message: "近期战绩样本（非本赛季汇总）"}
	// 韩服路径没有海克斯大乱斗队列（ARAMKit 只收录国服），所以只产出
	// 单双排 / 灵活组排两个页签，行为与 R116-E 之前一致。
	a.publicizeOverviewReferences(&response)
	if progress != nil {
		return response, detailLoadErr
	}
	return response, nil
}

// opggSearchAction 是 OP.GG 站内搜索（Next.js Server Action）的动作标识，
// 抓包自 op.gg 首页搜索框。该值随 OP.GG 前端发版可能变化；失效时下方
// 解析不到结果会静默降级，只影响“编号纠错”这一增强能力，不影响精确查询。
const opggSearchAction = "402c9587dc35c9a189a48efae20bebb24826369a95"

// opggResolveRiotID 用 OP.GG 的召唤师自动补全按名称查找韩服玩家，
// 返回其当前的完整 Riot ID（真实编号）。旧的 lol-web-api.op.gg 域名在
// 部分网络环境不可达，这里改走 op.gg 主域名的 Server Action（与网页
// 搜索框同源），失败时静默降级，不影响原有的精确查询流程。
func (a *app) opggResolveRiotID(ctx context.Context, gameName string) (riotAccount, bool) {
	if a.champions == nil || strings.TrimSpace(gameName) == "" {
		return riotAccount{}, false
	}
	searchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, err := json.Marshal([]map[string]string{{"region": opggPlatform(riotContextPlatform(ctx)), "value": gameName, "locale": "zh-cn"}})
	if err != nil {
		return riotAccount{}, false
	}
	request, err := http.NewRequestWithContext(searchCtx, http.MethodPost, "https://op.gg/zh-cn", bytes.NewReader(body))
	if err != nil {
		return riotAccount{}, false
	}
	request.Header.Set("Next-Action", opggSearchAction)
	request.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	request.Header.Set("Accept", "text/x-component")
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36")
	response, err := a.champions.httpClient().Do(request)
	if err != nil {
		return riotAccount{}, false
	}
	data, readErr := readLimited(response.Body, 1<<20)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || readErr != nil {
		return riotAccount{}, false
	}
	candidates := opggParseSearchResult(data)
	if len(candidates) == 0 {
		return riotAccount{}, false
	}
	normalized := strings.ToLower(strings.TrimSpace(gameName))
	for _, entry := range candidates {
		if strings.ToLower(strings.TrimSpace(entry.GameName)) == normalized && strings.TrimSpace(entry.TagLine) != "" {
			return riotAccount{GameName: strings.TrimSpace(entry.GameName), TagLine: strings.TrimSpace(entry.TagLine)}, true
		}
	}
	// 没有完全同名的结果时，若只返回一名候选则采用（OP.GG 已做前缀匹配）。
	if len(candidates) == 1 && strings.TrimSpace(candidates[0].TagLine) != "" {
		return riotAccount{GameName: strings.TrimSpace(candidates[0].GameName), TagLine: strings.TrimSpace(candidates[0].TagLine)}, true
	}
	return riotAccount{}, false
}

// opggParseSearchResult 解析 Server Action 的 text/x-component 流：
// 每行形如 “<id>:<JSON>”，召唤师结果在带 "summoners" 键的那一行。
func opggParseSearchResult(data []byte) []riotAccount {
	for _, line := range strings.Split(string(data), "\n") {
		colon := strings.Index(line, ":")
		if colon <= 0 || !strings.Contains(line, `"summoners"`) {
			continue
		}
		var payload struct {
			Summoners []struct {
				GameName string `json:"gameName"`
				Tagline  string `json:"tagline"`
			} `json:"summoners"`
		}
		if json.Unmarshal([]byte(line[colon+1:]), &payload) != nil {
			continue
		}
		accounts := make([]riotAccount, 0, len(payload.Summoners))
		for _, entry := range payload.Summoners {
			accounts = append(accounts, riotAccount{GameName: entry.GameName, TagLine: entry.Tagline})
		}
		return accounts
	}
	return nil
}

func (p *riotProvider) loadRiotRanks(ctx context.Context, puuid string) ([]gameplayRank, EndpointCapability) {
	capability := EndpointCapability{Name: "ranked-stats", Path: "riot: /lol/league/v4/entries/by-puuid"}
	entries, err := p.leagueEntries(ctx, puuid)
	if err != nil && riotErrorStatus(err) == http.StatusTooManyRequests {
		if tracker, ok := ctx.Value(riotOverviewCostTrackerKey{}).(*riotOverviewCostTracker); ok {
			tracker.mu.Lock()
			tracker.profileQuotaError = err
			tracker.mu.Unlock()
		}
	}
	if isCancellation(err) {
		capability.State = capabilityCanceled
		return nil, capability
	}
	if err != nil && !errors.Is(err, errRiotNotFound) {
		capability.State = capabilityFailed
		capability.Detail = err.Error()
		return nil, capability
	}
	ranks := make([]gameplayRank, 0, 2)
	for _, entry := range entries {
		if entry.QueueType != "RANKED_SOLO_5x5" && entry.QueueType != "RANKED_FLEX_SR" {
			continue
		}
		label := "单排/双排"
		if entry.QueueType == "RANKED_FLEX_SR" {
			label = "灵活组排"
		}
		total := entry.Wins + entry.Losses
		winRate := 0
		if total > 0 {
			winRate = int(math.Round(float64(entry.Wins) * 100 / float64(total)))
		}
		ranks = append(ranks, gameplayRank{
			QueueType: entry.QueueType, QueueLabel: label,
			Tier: strings.ToLower(entry.Tier), Division: entry.Rank,
			LeaguePoints: entry.LeaguePoints, Wins: entry.Wins, Losses: entry.Losses, WinRate: winRate,
		})
	}
	capability.State = capabilityAvailable
	capability.Count = len(ranks)
	return ranks, capability
}

func (p *riotProvider) loadRiotMasteries(ctx context.Context, puuid string, names map[int64]string) ([]gameplayMastery, EndpointCapability) {
	capability := EndpointCapability{Name: "champion-mastery", Path: "riot: /lol/champion-mastery/v4/by-puuid/top"}
	entries, err := p.topMasteries(ctx, puuid, 6)
	if err != nil && riotErrorStatus(err) == http.StatusTooManyRequests {
		if tracker, ok := ctx.Value(riotOverviewCostTrackerKey{}).(*riotOverviewCostTracker); ok {
			tracker.mu.Lock()
			tracker.profileQuotaError = err
			tracker.mu.Unlock()
		}
	}
	if isCancellation(err) {
		capability.State = capabilityCanceled
		return nil, capability
	}
	if err != nil && !errors.Is(err, errRiotNotFound) {
		capability.State = capabilityFailed
		capability.Detail = err.Error()
		return nil, capability
	}
	source := make(map[int64]ChampionMastery, len(entries))
	for _, entry := range entries {
		source[entry.ChampionID] = ChampionMastery{ChampionID: entry.ChampionID, ChampionLevel: entry.ChampionLevel, ChampionPoints: entry.ChampionPoints, LastPlayTime: entry.LastPlayTime}
	}
	capability.State = capabilityAvailable
	capability.Count = len(source)
	return normalizeMasteries(source, names, 6), capability
}

/* ---------- championProvider 复用访问器 ---------- */

func (p *championProvider) httpClient() *http.Client {
	p.clientMu.RLock()
	defer p.clientMu.RUnlock()
	return p.client
}

// championNamesZH 返回 championId → 中文名映射；目录未加载时尝试
// 加载一次（带磁盘缓存），失败则返回空映射并由调用方降级显示。
func (p *championProvider) championNamesZH(ctx context.Context) map[int64]string {
	p.mu.Lock()
	loaded := len(p.championMeta) > 0 || time.Now().Before(p.catalogNamesFailUntil)
	flight := p.catalogNamesFlight
	leader := !loaded && flight == nil
	if leader {
		flight = make(chan struct{})
		p.catalogNamesFlight = flight
	}
	p.mu.Unlock()
	if leader {
		loadContext, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := p.loadCatalog(loadContext)
		cancel()
		p.mu.Lock()
		if err != nil && ctx.Err() == nil {
			p.catalogNamesFailUntil = time.Now().Add(time.Minute)
		}
		p.catalogNamesFlight = nil
		close(flight)
		p.mu.Unlock()
	} else if !loaded && flight != nil {
		select {
		case <-flight:
		case <-ctx.Done():
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	result := make(map[int64]string, len(p.championMeta))
	for id, meta := range p.championMeta {
		if meta.NameZH != "" {
			result[int64(id)] = meta.NameZH
		}
	}
	return result
}

// Preserve a useful backoff hint through the local API without exposing keys.
type riotHTTPError struct {
	Error         string `json:"error"`
	Kind          string `json:"kind"`
	RetryAfter    int    `json:"retryAfter,omitempty"`
	CooldownScope string `json:"cooldownScope,omitempty"`
}

func riotHTTPErrorBody(err error, regions ...string) riotHTTPError {
	body := riotHTTPError{Error: err.Error(), Kind: "http"}
	var proxyErr *proxyConnectionError
	if errors.As(err, &proxyErr) {
		body.Error = proxyErr.Error()
	} else if strings.Contains(err.Error(), "无法连接 Riot") || networkErrorStage(err) != "headers" || strings.Contains(err.Error(), "https://") || strings.Contains(err.Error(), "dial tcp") || strings.Contains(err.Error(), "proxyconnect") {
		body.Error = "无法连接 Riot 官方接口，请检查网络后重试"
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) {
		body.RetryAfter = statusErr.retryAfter
		body.CooldownScope = statusErr.relayCooldown
	}
	if riotErrorStatus(err) == http.StatusTooManyRequests {
		body.Kind = "rate-limited"
		body.RetryAfter = max(1, body.RetryAfter)
	}
	var internal *riotInternalWaitTimeout
	if errors.As(err, &internal) {
		body.Kind = "internal-wait"
		body.Error = "查询调度等待超时，请重试；已加载的战绩仍可查看"
	} else if errors.Is(err, context.DeadlineExceeded) {
		label := "外服"
		if len(regions) > 0 && isRiotRegion(regions[0]) {
			label = riotRegionLabel(regions[0])
		}
		body.Error = label + "数据读取超时，请稍后重试"
	}
	if errors.Is(err, errRiotRelayQuotaExhausted) {
		body.Kind = "quota_exhausted"
	}
	return body
}
func writeRiotHTTPError(w http.ResponseWriter, err error, regions ...string) {
	body := riotHTTPErrorBody(err, regions...)
	if body.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(body.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(riotErrorStatus(err))
	_ = json.NewEncoder(w).Encode(body)
}

func (a *app) riotQueueLabels(ctx context.Context) map[int64]string {
	a.mu.RLock()
	client, connected := a.lcu, a.clientSessionConnectedLocked()
	a.mu.RUnlock()
	if !connected || client == nil {
		return nil
	}
	return loadQueueLabelsContext(ctx, client)
}

func (p *riotProvider) storeMatchLocked(matchID string, match *riotMatch) {
	if p.matchCache == nil {
		p.matchCache = make(map[string]*riotMatch)
	}
	p.touchMatchLocked(matchID)
	p.matchCache[matchID] = match
	for len(p.matchOrder) > riotMatchCacheMax {
		delete(p.matchCache, p.matchOrder[0])
		p.matchOrder = p.matchOrder[1:]
	}
}

func (p *riotProvider) touchMatchLocked(matchID string) {
	for i, id := range p.matchOrder {
		if id == matchID {
			p.matchOrder = append(p.matchOrder[:i], p.matchOrder[i+1:]...)
			break
		}
	}
	p.matchOrder = append(p.matchOrder, matchID)
}
