package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"
)

const (
	specialistMatchIndexMaxEntries = 2048
	specialistMatchIndexMaxBytes   = 4 << 20
	specialistMatchIndexTTL        = 30 * 24 * time.Hour
)

// specialistMatchIndexEntry 记录某场对局中指定选手的英雄与分路，
// 用于下次扫描同一选手时跳过非目标英雄/分路的对局详情请求。
type specialistMatchIndexEntry struct {
	ChampionID int64  `json:"championId"`
	Position   string `json:"position"`
}

func specialistMatchIndexKey(matchID, puuid string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(matchID) + "|" + strings.TrimSpace(puuid)))
	return "specialist-match-index-v1|" + hex.EncodeToString(sum[:])
}

func (p *riotProvider) specialistMatchIndexCache() *championDataCache {
	if p == nil {
		return nil
	}
	p.specialistMu.Lock()
	cache := p.specialistMatchIdx
	p.specialistMu.Unlock()
	if cache != nil {
		return cache
	}
	var store *localStore
	if p.champions != nil && p.champions.cache != nil && p.champions.cache.dir != "" {
		store = &localStore{root: filepath.Dir(p.champions.cache.dir)}
	}
	prepared := newPublicBinaryCache(store, "specialist-match-index", specialistMatchIndexMaxEntries, specialistMatchIndexMaxBytes)
	p.specialistMu.Lock()
	if p.specialistMatchIdx == nil {
		p.specialistMatchIdx = prepared
	}
	cache = p.specialistMatchIdx
	p.specialistMu.Unlock()
	return cache
}

// lookupSpecialistMatchIndex 查询 (matchID, puuid) 对应的英雄和分路小索引。
func (p *riotProvider) lookupSpecialistMatchIndex(matchID, puuid string) (specialistMatchIndexEntry, bool) {
	matchID = strings.TrimSpace(matchID)
	puuid = strings.TrimSpace(puuid)
	if matchID == "" || puuid == "" {
		return specialistMatchIndexEntry{}, false
	}
	cache := p.specialistMatchIndexCache()
	if cache == nil {
		return specialistMatchIndexEntry{}, false
	}
	raw, ok := cache.lookupReady(specialistMatchIndexKey(matchID, puuid))
	if !ok {
		return specialistMatchIndexEntry{}, false
	}
	var entry specialistMatchIndexEntry
	if err := json.Unmarshal(raw, &entry); err != nil || entry.ChampionID <= 0 {
		return specialistMatchIndexEntry{}, false
	}
	entry.Position = canonicalSpecialistPosition(entry.Position)
	return entry, true
}

// storeSpecialistMatchIndex 将 (matchID, puuid) 的英雄与分路写入本地小索引（跟随 championDataCache 条数上限与清理）。
func (p *riotProvider) storeSpecialistMatchIndex(matchID, puuid string, championID int64, position string) {
	matchID = strings.TrimSpace(matchID)
	puuid = strings.TrimSpace(puuid)
	if matchID == "" || puuid == "" || championID <= 0 {
		return
	}
	cache := p.specialistMatchIndexCache()
	if cache == nil {
		return
	}
	data, err := json.Marshal(specialistMatchIndexEntry{
		ChampionID: championID,
		Position:   canonicalSpecialistPosition(position),
	})
	if err != nil {
		return
	}
	now := p.nowTime()
	key := specialistMatchIndexKey(matchID, puuid)
	sum := sha256.Sum256(data)
	envelope := championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        key,
		FetchedAt:  now,
		ExpiresAt:  now.Add(specialistMatchIndexTTL),
		StaleUntil: now.Add(specialistMatchIndexTTL),
		Hash:       hex.EncodeToString(sum[:]),
		Data:       data,
	}
	cache.mu.Lock()
	cache.storeMemoryLocked(key, envelope)
	cache.mu.Unlock()
	if cache.dir != "" {
		_ = cache.writeDisk(envelope)
	}
}
