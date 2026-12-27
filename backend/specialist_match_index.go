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

// specialistMatchIndexEntry 记录某场对局中指定选手的英雄、分路与对位英雄，
// 用于下次扫描同一选手时跳过非目标英雄/分路及重开/极短局的对局详情请求，并支持本地反查同对位对局。
type specialistMatchIndexEntry struct {
	ChampionID         int64  `json:"championId"`
	Position           string `json:"position"`
	OpponentChampionID int64  `json:"opponentChampionId,omitempty"`
	Excluded           bool   `json:"excluded,omitempty"` // 重开、提前投降或时长过短的对局，跳过推荐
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

// lookupSpecialistMatchIndex 查询 (matchID, puuid) 对应的英雄、分路与对位英雄小索引。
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
	if entry.OpponentChampionID < 0 {
		entry.OpponentChampionID = 0
	}
	return entry, true
}

// storeSpecialistMatchIndex 将 (matchID, puuid) 的英雄与分路写入本地小索引（保留已记录的对位英雄 ID）。
func (p *riotProvider) storeSpecialistMatchIndex(matchID, puuid string, championID int64, position string) {
	p.storeSpecialistMatchIndexWithOpponent(matchID, puuid, championID, position, 0)
}

// storeSpecialistMatchIndexWithOpponent 将 (matchID, puuid) 的英雄、分路与对位英雄 ID 写入本地小索引；
// 当本次未提供有效 opponentChampionID 时，若已有同英雄同分路的正值对位记录则予以保留，避免覆盖补写结果。
func (p *riotProvider) storeSpecialistMatchIndexWithOpponent(matchID, puuid string, championID int64, position string, opponentChampionID int64) {
	p.storeSpecialistMatchIndexEntry(matchID, puuid, championID, position, opponentChampionID, false)
}

// storeSpecialistMatchIndexEntry 将对局的英雄、分路、对位英雄及重开/极短排除标记写入本地小索引。
func (p *riotProvider) storeSpecialistMatchIndexEntry(matchID, puuid string, championID int64, position string, opponentChampionID int64, excluded bool) {
	matchID = strings.TrimSpace(matchID)
	puuid = strings.TrimSpace(puuid)
	if matchID == "" || puuid == "" || championID <= 0 {
		return
	}
	cache := p.specialistMatchIndexCache()
	if cache == nil {
		return
	}
	canonicalPos := canonicalSpecialistPosition(position)
	if opponentChampionID < 0 {
		opponentChampionID = 0
	}
	if existing, ok := p.lookupSpecialistMatchIndex(matchID, puuid); ok {
		if opponentChampionID == 0 && existing.ChampionID == championID && existing.Position == canonicalPos && existing.OpponentChampionID > 0 {
			opponentChampionID = existing.OpponentChampionID
		}
		if existing.Excluded {
			excluded = true
		}
	}
	data, err := json.Marshal(specialistMatchIndexEntry{
		ChampionID:         championID,
		Position:           canonicalPos,
		OpponentChampionID: opponentChampionID,
		Excluded:           excluded,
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

// findSpecialistIndexedSameMatchupMatches 从给定对局 ID 列表中反查本地小索引，
// 返回指定选手使用目标英雄与分路、且对位目标敌方英雄的对局 ID 列表（保持原序并去重）。
func (p *riotProvider) findSpecialistIndexedSameMatchupMatches(matchIDs []string, puuid string, championID int64, position string, enemyChampionID int64) []string {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" || championID <= 0 || enemyChampionID <= 0 || len(matchIDs) == 0 {
		return nil
	}
	canonicalPos := canonicalSpecialistPosition(position)
	seen := make(map[string]struct{}, len(matchIDs))
	matched := make([]string, 0, 4)
	for _, rawID := range matchIDs {
		mid := strings.TrimSpace(rawID)
		if mid == "" {
			continue
		}
		if _, dup := seen[mid]; dup {
			continue
		}
		seen[mid] = struct{}{}
		entry, ok := p.lookupSpecialistMatchIndex(mid, puuid)
		if !ok || entry.Excluded {
			continue
		}
		if entry.ChampionID != championID || entry.OpponentChampionID != enemyChampionID {
			continue
		}
		if canonicalPos != "" && entry.Position != canonicalPos {
			continue
		}
		matched = append(matched, mid)
	}
	return matched
}
