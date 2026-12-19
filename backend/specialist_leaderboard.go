package main

import (
	"context"
	"strings"
	"sync"
	"time"
)

// The specialist leaderboard is the OP.GG champion leaderboard (Korean server)
// for one lane. Diagnostics showed it costs 1.7-2.8s on every cold specialist
// request, so it is cached per (region, champion, lane) for 30 minutes with a
// single shared flight, and champion select warms the local player's lane as
// soon as a champion is hovered or picked.
const (
	specialistLeaderboardRegion          = "kr"
	specialistLeaderboardTTL             = 30 * time.Minute
	specialistLeaderboardPrefetchTimeout = 15 * time.Second
	specialistLeaderboardPrefetchRepeat  = time.Minute
	specialistLeaderboardCacheMax        = 128
)

type specialistLeaderboardEntry struct {
	rows       []championTopPlayer
	expiresAt  time.Time
	prefetched bool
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
}

func specialistLeaderboardKey(slug, position string) string {
	return specialistLeaderboardRegion + "|" + strings.ToLower(strings.TrimSpace(slug)) + "|" + canonicalSpecialistPosition(position)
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
func (p *riotProvider) specialistLeaderboard(ctx context.Context, slug, position string, prefetch bool) ([]championTopPlayer, specialistLeaderboardLookup) {
	c := &p.specialistBoards
	key := specialistLeaderboardKey(slug, position)
	c.mu.Lock()
	c.initLocked()
	now := c.clock()
	pruneTTLCache(c.entries, now, specialistLeaderboardCacheMax, func(v specialistLeaderboardEntry) time.Time { return v.expiresAt })
	if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
		rows := cloneChampionTopPlayers(entry.rows)
		c.mu.Unlock()
		return rows, specialistLeaderboardLookup{CacheHit: true, PrefetchHit: entry.prefetched}
	}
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
		c.mu.Lock()
		flight.rows = cloneChampionTopPlayers(rows)
		if len(rows) > 0 {
			c.entries[key] = specialistLeaderboardEntry{rows: cloneChampionTopPlayers(rows), expiresAt: c.clock().Add(specialistLeaderboardTTL), prefetched: prefetch}
		}
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
		close(flight.done)
		c.mu.Unlock()
	}()
	rows = p.loadSpecialistLeaderboardRows(ctx, slug, position)
	return cloneChampionTopPlayers(rows), specialistLeaderboardLookup{}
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
