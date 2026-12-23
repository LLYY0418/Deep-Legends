package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The specialist leaderboard is the OP.GG champion leaderboard (Korean server)
// for one lane. Diagnostics showed it costs 1.7-2.8s on every cold specialist
// request, so it is cached per (region, champion, lane) for 30 minutes fresh
// and up to 24 hours on disk (stale-while-revalidate with async background
// refresh), with a single shared flight, and champion select warms the local
// player's lane as soon as a champion is hovered or picked.
const (
	specialistLeaderboardRegion          = "kr"
	specialistLeaderboardTTL             = 30 * time.Minute
	specialistLeaderboardDiskStaleTTL    = 24 * time.Hour
	specialistLeaderboardPrefetchTimeout = 15 * time.Second
	specialistLeaderboardPrefetchRepeat  = time.Minute
	specialistLeaderboardCacheMax        = 128
	specialistLeaderboardDiskMaxEntries  = 128
	specialistLeaderboardDiskMaxBytes    = 2 << 20
	specialistLeaderboardRowLimit        = 10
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
	flight := &specialistLeaderboardFlight{done: make(chan struct{}), prefetch: true}
	c.flights[key] = flight
	c.mu.Unlock()

	goSafe("specialist-leaderboard-refresh", func() {
		ctx, cancel := context.WithTimeout(context.Background(), specialistLeaderboardPrefetchTimeout)
		defer cancel()
		rows := p.loadSpecialistLeaderboardRows(ctx, slug, position)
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
		close(flight.done)
		c.mu.Unlock()
		if len(bounded) > 0 {
			p.writeSpecialistLeaderboardDisk(key, bounded, fetchedAt)
		}
	})
}

func (p *riotProvider) loadSpecialistLeaderboardRows(ctx context.Context, slug, position string) []championTopPlayer {
	if load := p.specialistBoards.load; load != nil {
		return load(ctx, slug, position)
	}
	if p.champions == nil {
		return nil
	}
	return p.champions.loadTopPlayersForPosition(ctx, slug, position)
}

// specialistLeaderboard returns the cached lane leaderboard or joins/starts
// the single shared OP.GG load. Only non-empty results are cached so a
// transient OP.GG failure does not pin an empty board for half an hour.
// When disk cache is enabled, entries within 24 hours are served immediately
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

	// 内存未命中（如冷启动）时查本地有界磁盘缓存：24 小时内旧名单直接使用，超过 30 分钟后台异步刷新。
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

	c.mu.Lock()
	c.initLocked()
	if flight := c.flights[key]; flight != nil {
		c.mu.Unlock()
		select {
		case <-flight.done:
			return cloneChampionTopPlayers(flight.rows), specialistLeaderboardLookup{Joined: true, PrefetchHit: flight.prefetch}
		case <-ctx.Done():
			return nil, specialistLeaderboardLookup{Joined: true, PrefetchHit: flight.prefetch}
		}
	}
	flight := &specialistLeaderboardFlight{done: make(chan struct{}), prefetch: prefetch}
	c.flights[key] = flight
	c.mu.Unlock()
	var rows []championTopPlayer
	defer func() {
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
		close(flight.done)
		c.mu.Unlock()
		if len(bounded) > 0 {
			p.writeSpecialistLeaderboardDisk(key, bounded, fetchedAt)
		}
	}()
	rows = p.loadSpecialistLeaderboardRows(ctx, slug, position)
	return capSpecialistLeaderboardRows(rows), specialistLeaderboardLookup{}
}

// prefetchSpecialistLeaderboard warms one lane in the background under its own
// deadline. It returns false when the board is fresh, already loading, or was
// requested within the last minute.
func (p *riotProvider) prefetchSpecialistLeaderboard(slug, position, source string) bool {
	if p == nil || strings.TrimSpace(slug) == "" || canonicalSpecialistPosition(position) == "" {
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
		ctx, cancel := context.WithTimeout(context.Background(), specialistLeaderboardPrefetchTimeout)
		defer cancel()
		started := time.Now()
		rows, lookup := p.specialistLeaderboard(ctx, slug, position, true)
		p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_leaderboard_prefetch", "source": source, "champion": strings.ToLower(strings.TrimSpace(slug)),
			"position": canonicalSpecialistPosition(position), "players": len(rows), "cache_hit": lookup.CacheHit, "joined": lookup.Joined, "duration_ms": time.Since(started).Milliseconds()})
	}()
	return true
}

// prefetchSpecialistForChampSelect warms the local player's assigned-lane
// leaderboard as soon as champion select shows a hovered or picked champion,
// so the later specialist request skips the OP.GG round trip.
func (a *app) prefetchSpecialistForChampSelect(session lcuChampSelectSession) {
	if a == nil || a.riot == nil || a.riot.champions == nil || session.LocalPlayerCellID == nil || !riotKeyConfigured() {
		return
	}
	championID, position := specialistChampSelectTarget(session)
	if championID <= 0 || position == "" {
		return
	}
	a.goSafe("specialist.leaderboard-prefetch", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		metadata, err := a.riot.champions.championMetadataByID(ctx, int(championID))
		if err != nil || strings.TrimSpace(metadata.Slug) == "" {
			return
		}
		a.riot.prefetchSpecialistLeaderboard(metadata.Slug, position, "champ-select")
	})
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
