package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The specialist leaderboard is the OP.GG champion leaderboard (Korean server)
// for one lane. Diagnostics showed it costs 1.7-2.8s on every cold specialist
// request, so it is cached per (region, champion, lane) for 30 minutes fresh
// and up to 7 days on disk (stale-while-revalidate with async background
// refresh), with a single shared flight, and champion select warms the local
// player's lane as soon as a champion is hovered or picked.
const (
	specialistLeaderboardRegion          = "kr"
	specialistLeaderboardTTL             = 30 * time.Minute
	specialistLeaderboardDiskStaleTTL    = 7 * 24 * time.Hour
	specialistLeaderboardPrefetchTimeout = 15 * time.Second
	specialistLeaderboardFlightTimeout   = 25 * time.Second
	specialistLeaderboardPrefetchRepeat  = time.Minute
	specialistLeaderboardCacheMax        = 128
	specialistLeaderboardDiskMaxEntries  = 128
	specialistLeaderboardDiskMaxBytes    = 2 << 20
	specialistLeaderboardRowLimit        = 10

	// 常用英雄名单静默预热：进入大厅/选人闲置 3 秒后，单协程按 500ms 间隔串行预热熟练度前 6 英雄主分路。
	specialistIdlePrewarmDelay    = 3 * time.Second
	specialistIdlePrewarmInterval = 500 * time.Millisecond
	specialistIdlePrewarmLimit    = 6
	specialistIdlePrewarmRepeat   = 30 * time.Minute

	// 选人未锁定悬停预取去抖时长：快速滑过多个英雄时取消前序定时器与在途悬停请求，只预取最后停稳的英雄。
	specialistHoverPrefetchDebounce = 450 * time.Millisecond
)

type specialistLeaderboardEntry struct {
	rows       []championTopPlayer
	fetchedAt  time.Time
	expiresAt  time.Time
	staleUntil time.Time
	prefetched bool
}

type specialistLeaderboardDiskRecord struct {
	Rows      []championTopPlayer `json:"rows"`
	FetchedAt time.Time           `json:"fetchedAt"`
}

type specialistLeaderboardFlight struct {
	done     chan struct{}
	rows     []championTopPlayer
	prefetch bool
	// waiters 记录当前等待该在途名单请求的调用方计数；归零且非后台刷新时立即取消上游 HTTP 请求。
	waiters  int
	cancel   context.CancelFunc
	canceled bool
}

type specialistLeaderboardCache struct {
	mu      sync.Mutex
	entries map[string]specialistLeaderboardEntry
	flights map[string]*specialistLeaderboardFlight
	disk    *championDataCache
	// recentPrefetch suppresses repeated champion-select prefetch goroutines
	// while the same champion and lane keep producing session events.
	recentPrefetch map[string]time.Time
	// now and load are replaced by tests; production uses wall time and OP.GG.
	now  func() time.Time
	load func(ctx context.Context, slug, position string) []championTopPlayer

	// 常用英雄名单静默预热控制状态（与 riotProvider 同生命周期，退出时统一回收）。
	idleMu                    sync.Mutex
	idleTimer                 *time.Timer
	idleCancel                context.CancelFunc
	idleRunning               bool
	idlePhase                 string
	idleSuppressedChampSelect bool
	idleLastDoneKey           string
	idleLastDoneAt            time.Time
	idleDelay                 time.Duration
	idleInterval              time.Duration

	// 选人未锁定悬停预取互斥去抖与取消控制状态。
	hoverMu     sync.Mutex
	hoverTimer  *time.Timer
	hoverCancel context.CancelFunc
	hoverSeq    uint64
	hoverTarget string
	hoverDelay  time.Duration

	// R347 P4：已完成绝活哥行本地磁盘持久化句柄（按 provider 隔离，不污染全局变量）。
	rowsDiskMu sync.Mutex
	rowsDisk   *specialistRowsDiskStore
}

type specialistLeaderboardLookup struct {
	CacheHit    bool
	PrefetchHit bool
	Joined      bool
	StaleHit    bool
}

func specialistLeaderboardKey(slug, position string) string {
	return specialistLeaderboardRegion + "|" + strings.ToLower(strings.TrimSpace(slug)) + "|" + canonicalSpecialistPosition(position)
}

func specialistLeaderboardDiskKey(key string) string {
	return "specialist-leaderboard-v1|" + key
}

func capSpecialistLeaderboardRows(rows []championTopPlayer) []championTopPlayer {
	if len(rows) > specialistLeaderboardRowLimit {
		rows = rows[:specialistLeaderboardRowLimit]
	}
	return cloneChampionTopPlayers(rows)
}

func (c *specialistLeaderboardCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *specialistLeaderboardCache) initLocked() {
	if c.entries == nil {
		c.entries = make(map[string]specialistLeaderboardEntry)
	}
	if c.flights == nil {
		c.flights = make(map[string]*specialistLeaderboardFlight)
	}
	if c.recentPrefetch == nil {
		c.recentPrefetch = make(map[string]time.Time)
	}
}

func (p *riotProvider) specialistLeaderboardDiskCache() *championDataCache {
	if p == nil {
		return nil
	}
	c := &p.specialistBoards
	c.mu.Lock()
	disk := c.disk
	c.mu.Unlock()
	if disk != nil {
		return disk
	}
	var store *localStore
	if p.champions != nil && p.champions.cache != nil && p.champions.cache.dir != "" {
		store = &localStore{root: filepath.Dir(p.champions.cache.dir)}
	}
	if store == nil {
		return nil
	}
	prepared := newPublicBinaryCache(store, "specialist-leaderboard", specialistLeaderboardDiskMaxEntries, specialistLeaderboardDiskMaxBytes)
	c.mu.Lock()
	if c.disk == nil {
		c.disk = prepared
	}
	disk = c.disk
	c.mu.Unlock()
	return disk
}

func (p *riotProvider) readSpecialistLeaderboardDisk(key string, now time.Time) ([]championTopPlayer, time.Time, bool) {
	disk := p.specialistLeaderboardDiskCache()
	if disk == nil {
		return nil, time.Time{}, false
	}
	env, err := disk.readDisk(specialistLeaderboardDiskKey(key))
	if err != nil || len(env.Data) == 0 {
		return nil, time.Time{}, false
	}
	var record specialistLeaderboardDiskRecord
	if err := json.Unmarshal(env.Data, &record); err != nil || len(record.Rows) == 0 {
		return nil, time.Time{}, false
	}
	fetchedAt := record.FetchedAt
	if fetchedAt.IsZero() {
		fetchedAt = env.FetchedAt
	}
	if fetchedAt.IsZero() || !now.Before(fetchedAt.Add(specialistLeaderboardDiskStaleTTL)) {
		return nil, time.Time{}, false
	}
	return capSpecialistLeaderboardRows(record.Rows), fetchedAt, true
}

func (p *riotProvider) writeSpecialistLeaderboardDisk(key string, rows []championTopPlayer, fetchedAt time.Time) {
	if len(rows) == 0 {
		// 空名单和失败结果不写盘。
		return
	}
	disk := p.specialistLeaderboardDiskCache()
	if disk == nil || disk.dir == "" {
		return
	}
	bounded := capSpecialistLeaderboardRows(rows)
	data, err := json.Marshal(specialistLeaderboardDiskRecord{
		Rows:      bounded,
		FetchedAt: fetchedAt,
	})
	if err != nil {
		return
	}
	diskKey := specialistLeaderboardDiskKey(key)
	sum := sha256.Sum256(data)
	envelope := championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        diskKey,
		FetchedAt:  fetchedAt,
		ExpiresAt:  fetchedAt.Add(specialistLeaderboardTTL),
		StaleUntil: fetchedAt.Add(specialistLeaderboardDiskStaleTTL),
		Hash:       hex.EncodeToString(sum[:]),
		Data:       data,
	}
	disk.mu.Lock()
	disk.storeMemoryLocked(diskKey, envelope)
	disk.mu.Unlock()
	_ = disk.writeDisk(envelope)
}

func (p *riotProvider) triggerSpecialistLeaderboardAsyncRefresh(key, slug, position string) {
	if p == nil || p.specialistClosed.Load() {
		return
	}
	c := &p.specialistBoards
	c.mu.Lock()
	c.initLocked()
	if c.flights[key] != nil {
		c.mu.Unlock()
		return
	}
	flightCtx, flightCancel := context.WithTimeout(context.Background(), specialistLeaderboardPrefetchTimeout)
	flight := &specialistLeaderboardFlight{
		done:     make(chan struct{}),
		prefetch: true,
		waiters:  1, // 后台异步刷新自身持有一份常驻计数，不被临时加入后取消的外部调用误杀。
		cancel:   flightCancel,
	}
	c.flights[key] = flight
	c.mu.Unlock()

	goSafe("specialist-leaderboard-refresh", func() {
		defer flightCancel()
		rows := p.loadSpecialistLeaderboardRows(flightCtx, slug, position)
		var bounded []championTopPlayer
		var fetchedAt time.Time
		c.mu.Lock()
		flight.rows = capSpecialistLeaderboardRows(rows)
		if len(rows) > 0 {
			bounded = capSpecialistLeaderboardRows(rows)
			fetchedAt = c.clock()
			c.entries[key] = specialistLeaderboardEntry{
				rows:       bounded,
				fetchedAt:  fetchedAt,
				expiresAt:  fetchedAt.Add(specialistLeaderboardTTL),
				staleUntil: fetchedAt.Add(specialistLeaderboardDiskStaleTTL),
				prefetched: true,
			}
			pruneTTLCache(c.entries, fetchedAt, specialistLeaderboardCacheMax, func(v specialistLeaderboardEntry) time.Time { return v.staleUntil })
		}
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
		c.mu.Unlock()
		if len(bounded) > 0 {
			p.writeSpecialistLeaderboardDisk(key, bounded, fetchedAt)
		}
		close(flight.done)
	})
}

func (p *riotProvider) loadSpecialistLeaderboardRows(ctx context.Context, slug, position string) []championTopPlayer {
	if load := p.specialistBoards.load; load != nil {
		return load(ctx, slug, position)
	}
	if p.champions == nil {
		return nil
	}
	// 主通道优先走 OP.GG MCP lol_list_champion_leaderboard（响应 <12KB、按英雄共享 30m 内存缓存），
	// 并顺手写入 GameName#TagLine -> SummonerID 缓存供后续 locked=1 同对位预筛 0ms 命中；
	// 失败、空榜或超时时无缝回退原有网页抓取通道。
	if championID := championIDByOPGGSlug(p.champions, slug); championID > 0 {
		mcpClient := opggMCPClientForProvider(p.champions)
		if res, err := mcpClient.fetchChampionLeaderboard(ctx, championID); err == nil && len(res.Players) > 0 {
			if len(res.SummonerIDs) > 0 {
				p.storeCachedOPGGMCPSummoners(championID, res.SummonerIDs, p.nowTime())
			}
			return capSpecialistLeaderboardRows(res.Players)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return p.champions.loadTopPlayersForPosition(ctx, slug, position)
}

// specialistLeaderboard returns the cached lane leaderboard or joins/starts
// the single shared OP.GG load. Only non-empty results are cached so a
// transient OP.GG failure does not pin an empty board for half an hour.
// When disk cache is enabled, entries within 7 days are served immediately
// and refreshed asynchronously in the background once past the 30-minute TTL.
func (p *riotProvider) specialistLeaderboard(ctx context.Context, slug, position string, prefetch bool) ([]championTopPlayer, specialistLeaderboardLookup) {
	c := &p.specialistBoards
	key := specialistLeaderboardKey(slug, position)
	hasDisk := p.specialistLeaderboardDiskCache() != nil

	c.mu.Lock()
	c.initLocked()
	now := c.clock()
	pruneTTLCache(c.entries, now, specialistLeaderboardCacheMax, func(v specialistLeaderboardEntry) time.Time {
		if hasDisk && !v.staleUntil.IsZero() {
			return v.staleUntil
		}
		return v.expiresAt
	})
	if entry, ok := c.entries[key]; ok {
		if now.Before(entry.expiresAt) {
			rows := cloneChampionTopPlayers(entry.rows)
			c.mu.Unlock()
			return rows, specialistLeaderboardLookup{CacheHit: true, PrefetchHit: entry.prefetched}
		}
		if hasDisk && !entry.staleUntil.IsZero() && now.Before(entry.staleUntil) {
			rows := cloneChampionTopPlayers(entry.rows)
			c.mu.Unlock()
			p.triggerSpecialistLeaderboardAsyncRefresh(key, slug, position)
			return rows, specialistLeaderboardLookup{CacheHit: true, PrefetchHit: entry.prefetched, StaleHit: true}
		}
	}
	c.mu.Unlock()

	// 内存未命中（如冷启动）时查本地有界磁盘缓存：7 天内旧名单直接使用，超过 30 分钟后台异步刷新。
	if hasDisk {
		if diskRows, fetchedAt, ok := p.readSpecialistLeaderboardDisk(key, now); ok {
			expiresAt := fetchedAt.Add(specialistLeaderboardTTL)
			staleUntil := fetchedAt.Add(specialistLeaderboardDiskStaleTTL)
			c.mu.Lock()
			c.initLocked()
			c.entries[key] = specialistLeaderboardEntry{
				rows:       cloneChampionTopPlayers(diskRows),
				fetchedAt:  fetchedAt,
				expiresAt:  expiresAt,
				staleUntil: staleUntil,
			}
			pruneTTLCache(c.entries, now, specialistLeaderboardCacheMax, func(v specialistLeaderboardEntry) time.Time { return v.staleUntil })
			c.mu.Unlock()
			stale := !now.Before(expiresAt)
			if stale {
				p.triggerSpecialistLeaderboardAsyncRefresh(key, slug, position)
			}
			return cloneChampionTopPlayers(diskRows), specialistLeaderboardLookup{CacheHit: true, StaleHit: stale}
		}
	}

	if ctx.Err() != nil {
		return nil, specialistLeaderboardLookup{}
	}

	// 支持引用计数 waiters 的 single-flight：仅当最后一个等待者取消且无其他等待者时，才取消在途上游 HTTP 请求。
	for {
		c.mu.Lock()
		c.initLocked()
		if existing := c.flights[key]; existing != nil {
			existing.waiters++
			done := existing.done
			joinedPrefetch := existing.prefetch
			c.mu.Unlock()
			select {
			case <-done:
				c.mu.Lock()
				if existing.waiters > 0 {
					existing.waiters--
				}
				wasCanceled := existing.canceled
				rows := cloneChampionTopPlayers(existing.rows)
				c.mu.Unlock()
				if wasCanceled && ctx.Err() == nil {
					// 旧 flight 在并发边界被前序等待者取消而当前请求仍有效，重新发起一次。
					continue
				}
				return rows, specialistLeaderboardLookup{Joined: true, PrefetchHit: joinedPrefetch}
			case <-ctx.Done():
				var cancelUpstream context.CancelFunc
				c.mu.Lock()
				if existing.waiters > 0 {
					existing.waiters--
				}
				if existing.waiters == 0 && !existing.canceled && existing.cancel != nil {
					existing.canceled = true
					cancelUpstream = existing.cancel
					if c.flights[key] == existing {
						delete(c.flights, key)
					}
				}
				c.mu.Unlock()
				if cancelUpstream != nil {
					cancelUpstream()
				}
				return nil, specialistLeaderboardLookup{Joined: true, PrefetchHit: joinedPrefetch}
			}
		}

		flightCtx, flightCancel := context.WithTimeout(context.Background(), specialistLeaderboardFlightTimeout)
		flight := &specialistLeaderboardFlight{
			done:     make(chan struct{}),
			prefetch: prefetch,
			waiters:  1,
			cancel:   flightCancel,
		}
		c.flights[key] = flight
		c.mu.Unlock()

		goSafe("specialist-leaderboard-load", func() {
			defer flightCancel()
			rows := p.loadSpecialistLeaderboardRows(flightCtx, slug, position)
			var bounded []championTopPlayer
			var fetchedAt time.Time
			c.mu.Lock()
			bounded = capSpecialistLeaderboardRows(rows)
			flight.rows = cloneChampionTopPlayers(bounded)
			if len(bounded) > 0 {
				fetchedAt = c.clock()
				c.entries[key] = specialistLeaderboardEntry{
					rows:       cloneChampionTopPlayers(bounded),
					fetchedAt:  fetchedAt,
					expiresAt:  fetchedAt.Add(specialistLeaderboardTTL),
					staleUntil: fetchedAt.Add(specialistLeaderboardDiskStaleTTL),
					prefetched: prefetch,
				}
			}
			if c.flights[key] == flight {
				delete(c.flights, key)
			}
			c.mu.Unlock()
			// 先完成 7 天磁盘缓存落盘再关闭 flight.done，确保同步调用返回时冷启动磁盘缓存已就绪。
			if len(bounded) > 0 {
				p.writeSpecialistLeaderboardDisk(key, bounded, fetchedAt)
			}
			close(flight.done)
		})

		select {
		case <-flight.done:
			c.mu.Lock()
			if flight.waiters > 0 {
				flight.waiters--
			}
			rows := cloneChampionTopPlayers(flight.rows)
			c.mu.Unlock()
			return rows, specialistLeaderboardLookup{}
		case <-ctx.Done():
			var cancelUpstream context.CancelFunc
			c.mu.Lock()
			if flight.waiters > 0 {
				flight.waiters--
			}
			if flight.waiters == 0 && !flight.canceled && flight.cancel != nil {
				flight.canceled = true
				cancelUpstream = flight.cancel
				if c.flights[key] == flight {
					delete(c.flights, key)
				}
			}
			c.mu.Unlock()
			if cancelUpstream != nil {
				cancelUpstream()
			}
			return nil, specialistLeaderboardLookup{}
		}
	}
}

// prefetchSpecialistLeaderboard warms one lane in the background under its own
// deadline. It returns false when the board is fresh, already loading, or was
// requested within the last minute.
func (p *riotProvider) prefetchSpecialistLeaderboard(slug, position, source string) bool {
	return p.prefetchSpecialistLeaderboardWithContext(context.Background(), slug, position, source)
}

// prefetchSpecialistLeaderboardWithContext 在给定父上下文下异步预热专家榜，便于未锁定悬停切英雄时立即取消在途请求。
func (p *riotProvider) prefetchSpecialistLeaderboardWithContext(parentCtx context.Context, slug, position, source string) bool {
	if p == nil || strings.TrimSpace(slug) == "" || canonicalSpecialistPosition(position) == "" {
		return false
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return false
	}
	c := &p.specialistBoards
	key := specialistLeaderboardKey(slug, position)
	c.mu.Lock()
	c.initLocked()
	now := c.clock()
	if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return false
	}
	if c.flights[key] != nil {
		c.mu.Unlock()
		return false
	}
	if last, ok := c.recentPrefetch[key]; ok && now.Sub(last) < specialistLeaderboardPrefetchRepeat {
		c.mu.Unlock()
		return false
	}
	pruneTTLCache(c.recentPrefetch, now, specialistLeaderboardCacheMax, func(v time.Time) time.Time { return v.Add(specialistLeaderboardPrefetchRepeat) })
	c.recentPrefetch[key] = now
	c.mu.Unlock()
	go func() {
		defer recoverPanic("specialist_runes.prefetchLeaderboard")
		ctx, cancel := context.WithTimeout(parentCtx, specialistLeaderboardPrefetchTimeout)
		defer cancel()
		started := time.Now()
		rows, lookup := p.specialistLeaderboard(ctx, slug, position, true)
		p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_leaderboard_prefetch", "source": source, "champion": strings.ToLower(strings.TrimSpace(slug)),
			"position": canonicalSpecialistPosition(position), "players": len(rows), "cache_hit": lookup.CacheHit, "joined": lookup.Joined, "duration_ms": time.Since(started).Milliseconds()})
	}()
	return true
}

// cancelSpecialistHoverPrefetch 停止未锁定悬停去抖定时器并取消上一个未锁定在途预取上下文。
func (p *riotProvider) cancelSpecialistHoverPrefetch() {
	if p == nil {
		return
	}
	c := &p.specialistBoards
	c.hoverMu.Lock()
	c.hoverSeq++
	c.hoverTarget = ""
	if c.hoverTimer != nil {
		c.hoverTimer.Stop()
		c.hoverTimer = nil
	}
	cancel := c.hoverCancel
	c.hoverCancel = nil
	c.hoverMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// isLocalChampSelectPickLocked 判断本地玩家当前选人是否已正式锁定（而非仅预选/悬停）：
// 1. session.Actions 中本地 cellId 的 pick 动作 completed==true 且 championId>0；
// 2. 或 timer.phase=="FINALIZATION" 且本地玩家已有 ChampionID>0。
func isLocalChampSelectPickLocked(session lcuChampSelectSession) bool {
	if session.LocalPlayerCellID == nil {
		return false
	}
	localCell := *session.LocalPlayerCellID
	for _, group := range session.Actions {
		for _, action := range group {
			if action.ActorCellID == localCell && strings.EqualFold(action.Type, "pick") && action.Completed && action.ChampionID > 0 {
				return true
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(session.Timer.Phase), "FINALIZATION") {
		for _, player := range session.MyTeam {
			if player.CellID != nil && *player.CellID == localCell && player.ChampionID > 0 {
				return true
			}
		}
	}
	return false
}

// prefetchSpecialistForChampSelect 根据选人锁定态决定预取策略：
// 已锁定时立即后台预取；未锁定（悬停/预选）时走 450ms 单飞互斥去抖并在切英雄时取消前序定时器与在途请求，杜绝连接池风暴。
func (a *app) prefetchSpecialistForChampSelect(session lcuChampSelectSession) {
	if a == nil || a.riot == nil || a.riot.champions == nil || session.LocalPlayerCellID == nil || !riotKeyConfigured() {
		return
	}
	championID, position := specialistChampSelectTarget(session)
	if championID <= 0 {
		return
	}
	// 用户已在选人界面主动点选/预选英雄，立即暂停闲置静默预热，让路前台连接池。
	a.pauseSpecialistIdlePrewarm(true)
	if position == "" {
		return
	}
	if isLocalChampSelectPickLocked(session) {
		a.riot.cancelSpecialistHoverPrefetch()
		a.goSafe("specialist.leaderboard-prefetch", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			metadata, err := a.riot.champions.championMetadataByID(ctx, int(championID))
			if err != nil || strings.TrimSpace(metadata.Slug) == "" {
				return
			}
			a.riot.prefetchSpecialistLeaderboard(metadata.Slug, position, "champ-select")
		})
		return
	}

	// 未锁定仅悬停/预选：使用单个互斥可取消定时器（450ms 去抖），换英雄立即停旧定时器并取消前序悬停在途预取。
	c := &a.riot.specialistBoards
	targetKey := specialistRuneKey(championID, position)
	var prevCancel context.CancelFunc
	c.hoverMu.Lock()
	if c.hoverTarget == targetKey && (c.hoverTimer != nil || c.hoverCancel != nil) {
		c.hoverMu.Unlock()
		return
	}
	if c.hoverTimer != nil {
		c.hoverTimer.Stop()
		c.hoverTimer = nil
	}
	prevCancel = c.hoverCancel
	c.hoverCancel = nil
	c.hoverSeq++
	seq := c.hoverSeq
	c.hoverTarget = targetKey
	delay := c.hoverDelay
	if delay <= 0 {
		delay = specialistHoverPrefetchDebounce
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		defer recoverPanic("specialist_leaderboard.hoverPrefetchTimer")
		if a.riot == nil || a.riot.specialistClosed.Load() {
			return
		}
		c.hoverMu.Lock()
		if c.hoverSeq != seq || c.hoverTimer != timer {
			c.hoverMu.Unlock()
			return
		}
		c.hoverTimer = nil
		hoverCtx, hoverCancel := context.WithTimeout(context.Background(), specialistLeaderboardPrefetchTimeout)
		c.hoverCancel = hoverCancel
		c.hoverMu.Unlock()

		a.goSafe("specialist.leaderboard-hover-prefetch", func() {
			defer func() {
				hoverCancel()
				c.hoverMu.Lock()
				if c.hoverSeq == seq {
					c.hoverCancel = nil
				}
				c.hoverMu.Unlock()
			}()
			metaCtx, metaCancel := context.WithTimeout(hoverCtx, 3*time.Second)
			metadata, err := a.riot.champions.championMetadataByID(metaCtx, int(championID))
			metaCancel()
			if err != nil || strings.TrimSpace(metadata.Slug) == "" || hoverCtx.Err() != nil {
				return
			}
			started := time.Now()
			rows, lookup := a.riot.specialistLeaderboard(hoverCtx, metadata.Slug, position, true)
			a.riot.recordSpecialistDiagnostic(map[string]any{
				"event":       "specialist_leaderboard_prefetch",
				"source":      "champ-select-hover",
				"champion":    strings.ToLower(strings.TrimSpace(metadata.Slug)),
				"position":    canonicalSpecialistPosition(position),
				"players":     len(rows),
				"cache_hit":   lookup.CacheHit,
				"joined":      lookup.Joined,
				"duration_ms": time.Since(started).Milliseconds(),
			})
		})
	})
	c.hoverTimer = timer
	c.hoverMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// hasSpecialistLeaderboardCached24h 检查该 (slug, position) 专家榜是否已命中内存或 7 天磁盘缓存，
// 供常用英雄闲置静默预热直接跳过已有缓存，避免无效网络请求。
func (p *riotProvider) hasSpecialistLeaderboardCached24h(slug, position string) bool {
	if p == nil || strings.TrimSpace(slug) == "" || canonicalSpecialistPosition(position) == "" {
		return false
	}
	c := &p.specialistBoards
	key := specialistLeaderboardKey(slug, position)
	now := c.clock()
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if ok {
		if now.Before(entry.expiresAt) {
			return true
		}
		if !entry.staleUntil.IsZero() && now.Before(entry.staleUntil) {
			return true
		}
	}
	if _, _, ok := p.readSpecialistLeaderboardDisk(key, now); ok {
		return true
	}
	return false
}

// stopSpecialistIdlePrewarm 停止并清理闲置预热与未锁定悬停去抖定时器和在途上下文，供程序/测试退出时调用。
func (p *riotProvider) stopSpecialistIdlePrewarm() {
	if p == nil {
		return
	}
	p.cancelSpecialistHoverPrefetch()
	c := &p.specialistBoards
	c.idleMu.Lock()
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	cancel := c.idleCancel
	c.idleCancel = nil
	c.idleRunning = false
	c.idleMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// pauseSpecialistIdlePrewarm 暂停/取消当前常用英雄闲置预热（让路前台绝活哥请求或选人点击）。
// suppressInChampSelect 为 true 时在本轮选人结束前不再被阶段轮询重新唤醒。
func (a *app) pauseSpecialistIdlePrewarm(suppressInChampSelect bool) {
	if a == nil || a.riot == nil {
		return
	}
	c := &a.riot.specialistBoards
	c.idleMu.Lock()
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	cancel := c.idleCancel
	c.idleCancel = nil
	c.idleRunning = false
	if suppressInChampSelect {
		c.idleSuppressedChampSelect = true
	}
	c.idleMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// observeSpecialistIdlePrewarmPhase 观察客户端阶段并在进入大厅/选人闲置满 3 秒后触发常用英雄专家榜静默预热。
// 离开空闲阶段（如进入对局）时自动取消闲置预热；本轮选人中已被前台暂停后不再被阶段轮询重启。
func (a *app) observeSpecialistIdlePrewarmPhase(phase string) {
	if a == nil || a.riot == nil || a.riot.specialistClosed.Load() || !riotKeyConfigured() {
		return
	}
	phase = strings.TrimSpace(phase)
	isIdlePhase := phase == "Lobby" || phase == "ChampSelect" || phase == "None"
	c := &a.riot.specialistBoards
	c.idleMu.Lock()
	prevPhase := c.idlePhase
	c.idlePhase = phase
	if !isIdlePhase {
		c.idleSuppressedChampSelect = false
		if c.idleTimer != nil {
			c.idleTimer.Stop()
			c.idleTimer = nil
		}
		cancel := c.idleCancel
		c.idleCancel = nil
		c.idleRunning = false
		c.idleMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	// 离开选人回到大厅时解除选人抑制标记；仍停留在选人且已被前台暂停时保持让路。
	if phase != "ChampSelect" {
		c.idleSuppressedChampSelect = false
	} else if c.idleSuppressedChampSelect {
		c.idleMu.Unlock()
		return
	}
	// 已在等待闲置计时或正在预热时，同阶段轮询不重复重置定时器。
	if c.idleRunning || c.idleTimer != nil {
		c.idleMu.Unlock()
		return
	}
	// 同一阶段本轮刚完整预热过且未超时，不重复触发。
	if prevPhase == phase && c.idleLastDoneKey != "" && c.clock().Sub(c.idleLastDoneAt) < specialistIdlePrewarmRepeat {
		c.idleMu.Unlock()
		return
	}
	delay := c.idleDelay
	if delay <= 0 {
		delay = specialistIdlePrewarmDelay
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		defer recoverPanic("specialist_leaderboard.idlePrewarmTimer")
		if a.riot == nil || a.riot.specialistClosed.Load() {
			return
		}
		c.idleMu.Lock()
		if c.idleTimer != timer {
			c.idleMu.Unlock()
			return
		}
		c.idleTimer = nil
		if c.idleRunning || (c.idlePhase == "ChampSelect" && c.idleSuppressedChampSelect) {
			c.idleMu.Unlock()
			return
		}
		idleCtx, idleCancel := context.WithCancel(context.Background())
		c.idleCancel = idleCancel
		c.idleRunning = true
		c.idleMu.Unlock()

		a.goSafe("specialist.idle-prewarm", func() {
			defer func() {
				idleCancel()
				c.idleMu.Lock()
				if c.idleRunning {
					c.idleRunning = false
					c.idleCancel = nil
				}
				c.idleMu.Unlock()
			}()
			a.runSpecialistIdlePrewarm(idleCtx)
		})
	})
	c.idleTimer = timer
	c.idleMu.Unlock()
}

// collectLocalTopMasteryChampions 读取本机已缓存（或本机 LCU 现有熟练度接口）的当前召唤师最高熟练度前 6 英雄，
// 纯本机读取，绝对消耗 0 Riot API 额度。
func (a *app) collectLocalTopMasteryChampions(ctx context.Context, limit int) ([]int64, string) {
	if a == nil || limit <= 0 {
		return nil, ""
	}
	a.mu.RLock()
	puuid := strings.TrimSpace(a.summoner.PUUID)
	lcuClient := a.lcu
	connected := a.clientSessionConnectedLocked()
	cached := make(map[int64]ChampionMastery, len(a.masteries))
	for id, m := range a.masteries {
		cached[id] = m
	}
	a.mu.RUnlock()

	if len(cached) == 0 && connected && lcuClient != nil && puuid != "" {
		lcuCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		rows, capState := NewChampionMasteryAPI(lcuClient).AllContext(lcuCtx, puuid)
		cancel()
		if capState.State == capabilityAvailable && len(rows) > 0 {
			cached = rows
		}
	}
	if len(cached) == 0 {
		return nil, puuid
	}
	items := make([]ChampionMastery, 0, len(cached))
	for id, row := range cached {
		if row.ChampionID <= 0 {
			row.ChampionID = id
		}
		if row.ChampionID <= 0 {
			continue
		}
		items = append(items, row)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ChampionPoints != items[j].ChampionPoints {
			return items[i].ChampionPoints > items[j].ChampionPoints
		}
		if items[i].ChampionLevel != items[j].ChampionLevel {
			return items[i].ChampionLevel > items[j].ChampionLevel
		}
		return items[i].ChampionID < items[j].ChampionID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	out := make([]int64, 0, len(items))
	for _, item := range items {
		out = append(out, item.ChampionID)
	}
	return out, puuid
}

// runSpecialistIdlePrewarm 执行单协程低速串行预热（每次 1 个、间隔 500ms、0 Riot 额度）：
// 读取本机最高熟练度前 6 英雄，按 championPrimaryLane 静默预热 OP.GG 专家榜并落盘 24h，已命中本地 24h 缓存直接跳过。
func (a *app) runSpecialistIdlePrewarm(ctx context.Context) int {
	if a == nil || a.riot == nil || a.riot.champions == nil || a.riot.specialistClosed.Load() || ctx.Err() != nil {
		return 0
	}
	topIDs, puuid := a.collectLocalTopMasteryChampions(ctx, specialistIdlePrewarmLimit)
	if len(topIDs) == 0 || ctx.Err() != nil {
		return 0
	}
	c := &a.riot.specialistBoards
	c.idleMu.Lock()
	interval := c.idleInterval
	c.idleMu.Unlock()
	if interval <= 0 {
		interval = specialistIdlePrewarmInterval
	}

	warmed := 0
	needGap := false
	completedAll := true
	for _, champID := range topIDs {
		if ctx.Err() != nil || a.riot.specialistClosed.Load() {
			completedAll = false
			break
		}
		lane := championPrimaryLane(champID)
		if lane == "" {
			continue
		}
		metaCtx, metaCancel := context.WithTimeout(ctx, 3*time.Second)
		meta, err := a.riot.champions.championMetadataByID(metaCtx, int(champID))
		metaCancel()
		if err != nil || strings.TrimSpace(meta.Slug) == "" {
			continue
		}
		// 已命中本地 24h 内存/磁盘缓存直接跳过，不发网络请求。
		if a.riot.hasSpecialistLeaderboardCached24h(meta.Slug, lane) {
			continue
		}
		if needGap {
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				completedAll = false
				return warmed
			case <-timer.C:
			}
		}
		if ctx.Err() != nil || a.riot.specialistClosed.Load() {
			completedAll = false
			break
		}
		reqCtx, reqCancel := context.WithTimeout(ctx, specialistLeaderboardPrefetchTimeout)
		rows, lookup := a.riot.specialistLeaderboard(reqCtx, meta.Slug, lane, true)
		reqCancel()
		if ctx.Err() != nil {
			completedAll = false
			break
		}
		if !lookup.CacheHit {
			needGap = true
		}
		if len(rows) > 0 {
			warmed++
		}
	}
	if completedAll && ctx.Err() == nil {
		c.idleMu.Lock()
		c.idleLastDoneKey = puuid
		c.idleLastDoneAt = c.clock()
		c.idleMu.Unlock()
	}
	return warmed
}

func specialistChampSelectTarget(session lcuChampSelectSession) (int64, string) {
	if session.LocalPlayerCellID == nil {
		return 0, ""
	}
	for _, player := range session.MyTeam {
		if player.CellID == nil || *player.CellID != *session.LocalPlayerCellID {
			continue
		}
		championID := player.ChampionID
		if championID <= 0 {
			championID = player.ChampionPickIntent
		}
		position, err := normalizeOPGGPosition(player.AssignedPosition)
		if err != nil {
			return 0, ""
		}
		return championID, position
	}
	return 0, ""
}
