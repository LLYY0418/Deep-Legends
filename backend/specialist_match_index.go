package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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

// R347 P4：已完成绝活哥行本地磁盘持久化（按「英雄 + 分路 + 选手」），
// 带显式结构版本号、200 份条数上限、8 MiB 总字节上限、7 天保留期及原子写盘防损坏。
const (
	specialistRowsDiskVersion    = 1
	specialistRowsDiskMaxEntries = 200
	specialistRowsDiskMaxBytes   = 8 << 20
	specialistRowsDiskTTL        = 7 * 24 * time.Hour
)

type specialistDiskRuneItem struct {
	Row               gameplayRecommendationRune `json:"row"`
	OpponentPUUID     string                     `json:"opponentPuuid,omitempty"`
	RuneMatchID       string                     `json:"runeMatchId,omitempty"`
	RuneParticipantID int64                      `json:"runeParticipantId,omitempty"`
}

type specialistRowsDiskRecord struct {
	Version      int                      `json:"version"`
	ChampionID   int64                    `json:"championId"`
	Position     string                   `json:"position"`
	PlayerKey    string                   `json:"playerKey"`
	PUUID        string                   `json:"puuid,omitempty"`
	SavedAt      time.Time                `json:"savedAt"`
	LastUsedAt   time.Time                `json:"lastUsedAt"`
	RanksPending bool                     `json:"ranksPending,omitempty"`
	Rows         []specialistDiskRuneItem `json:"rows"`
}

type specialistRowsDiskSnapshot struct {
	PUUID        string
	SavedAt      time.Time
	RanksPending bool
	Rows         []gameplayRecommendationRune
}

type specialistRowsDiskMeta struct {
	name       string
	size       int64
	savedAt    time.Time
	lastUsedAt time.Time
}

type specialistRowsDiskStore struct {
	mu      sync.Mutex
	dir     string
	indexed bool
	files   map[string]specialistRowsDiskMeta
}

func newSpecialistRowsDiskStore(dir string) *specialistRowsDiskStore {
	return &specialistRowsDiskStore{
		dir:   dir,
		files: make(map[string]specialistRowsDiskMeta),
	}
}

func specialistRowsDiskFileName(championID int64, position, playerKey string) string {
	raw := "specialist-rows-v" + strconv.Itoa(specialistRowsDiskVersion) + "|" +
		strconv.FormatInt(championID, 10) + "|" +
		canonicalSpecialistPosition(position) + "|" +
		strings.ToLower(strings.TrimSpace(playerKey))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (p *riotProvider) specialistRowsDiskStore() *specialistRowsDiskStore {
	if p == nil {
		return nil
	}
	c := &p.specialistBoards
	c.rowsDiskMu.Lock()
	store := c.rowsDisk
	c.rowsDiskMu.Unlock()
	if store != nil {
		return store
	}
	if p.champions == nil || p.champions.cache == nil || p.champions.cache.dir == "" {
		return nil
	}
	rowsDir := filepath.Join(filepath.Dir(p.champions.cache.dir), "specialist-rows")
	prepared := newSpecialistRowsDiskStore(rowsDir)
	c.rowsDiskMu.Lock()
	if c.rowsDisk == nil {
		c.rowsDisk = prepared
	}
	store = c.rowsDisk
	c.rowsDiskMu.Unlock()
	return store
}

func (s *specialistRowsDiskStore) ensureIndexLocked() {
	if s.indexed {
		return
	}
	s.indexed = true
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		info, err := ent.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		mt := info.ModTime()
		s.files[ent.Name()] = specialistRowsDiskMeta{
			name:       ent.Name(),
			size:       info.Size(),
			savedAt:    mt,
			lastUsedAt: mt,
		}
	}
}

func (s *specialistRowsDiskStore) pruneLocked(now time.Time) {
	s.ensureIndexLocked()
	var totalBytes int64
	for name, meta := range s.files {
		if !meta.savedAt.IsZero() && !now.Before(meta.savedAt.Add(specialistRowsDiskTTL)) {
			_ = os.Remove(filepath.Join(s.dir, name))
			delete(s.files, name)
			continue
		}
		totalBytes += meta.size
	}
	if len(s.files) <= specialistRowsDiskMaxEntries && totalBytes <= specialistRowsDiskMaxBytes {
		return
	}
	items := make([]specialistRowsDiskMeta, 0, len(s.files))
	for _, meta := range s.files {
		items = append(items, meta)
	}
	// 按最近使用时间升序淘汰（相同则按写入时间升序、文件名升序确保确定性）。
	sort.Slice(items, func(i, j int) bool {
		ti := items[i].lastUsedAt
		if ti.IsZero() {
			ti = items[i].savedAt
		}
		tj := items[j].lastUsedAt
		if tj.IsZero() {
			tj = items[j].savedAt
		}
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if !items[i].savedAt.Equal(items[j].savedAt) {
			return items[i].savedAt.Before(items[j].savedAt)
		}
		return items[i].name < items[j].name
	})
	for _, meta := range items {
		if len(s.files) <= specialistRowsDiskMaxEntries && totalBytes <= specialistRowsDiskMaxBytes {
			break
		}
		_ = os.Remove(filepath.Join(s.dir, meta.name))
		delete(s.files, meta.name)
		totalBytes -= meta.size
	}
}

// readSpecialistRowsDisk 读取「英雄 + 分路 + 选手」本地持久化符文行：
// 结构版本不匹配、JSON 损坏或超过 7 天保留期均自动作废忽略，命中时刷新最近使用时间。
func (p *riotProvider) readSpecialistRowsDisk(championID int64, position, playerKey string, now time.Time) (specialistRowsDiskSnapshot, bool) {
	playerKey = strings.ToLower(strings.TrimSpace(playerKey))
	position = canonicalSpecialistPosition(position)
	if championID <= 0 || playerKey == "" || playerKey == "#" {
		return specialistRowsDiskSnapshot{}, false
	}
	store := p.specialistRowsDiskStore()
	if store == nil || store.dir == "" {
		return specialistRowsDiskSnapshot{}, false
	}
	name := specialistRowsDiskFileName(championID, position, playerKey)
	path := filepath.Join(store.dir, name)

	store.mu.Lock()
	defer store.mu.Unlock()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > specialistRowsDiskMaxBytes {
		return specialistRowsDiskSnapshot{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return specialistRowsDiskSnapshot{}, false
	}
	var rec specialistRowsDiskRecord
	if err := json.Unmarshal(raw, &rec); err != nil ||
		rec.Version != specialistRowsDiskVersion ||
		rec.ChampionID != championID ||
		canonicalSpecialistPosition(rec.Position) != position ||
		strings.ToLower(strings.TrimSpace(rec.PlayerKey)) != playerKey ||
		len(rec.Rows) == 0 ||
		rec.SavedAt.IsZero() {
		_ = os.Remove(path)
		delete(store.files, name)
		return specialistRowsDiskSnapshot{}, false
	}
	if !now.Before(rec.SavedAt.Add(specialistRowsDiskTTL)) {
		_ = os.Remove(path)
		delete(store.files, name)
		return specialistRowsDiskSnapshot{}, false
	}

	rows := make([]gameplayRecommendationRune, 0, len(rec.Rows))
	for _, item := range rec.Rows {
		row := cloneSpecialistRunes([]gameplayRecommendationRune{item.Row})[0]
		row.TimelineSettled = true
		row.opponentPUUID = strings.TrimSpace(item.OpponentPUUID)
		row.runeMatchID = strings.TrimSpace(item.RuneMatchID)
		row.runeParticipantID = item.RuneParticipantID
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return specialistRowsDiskSnapshot{}, false
	}
	store.ensureIndexLocked()
	store.files[name] = specialistRowsDiskMeta{
		name:       name,
		size:       int64(len(raw)),
		savedAt:    rec.SavedAt,
		lastUsedAt: now,
	}
	_ = os.Chtimes(path, now, now)
	return specialistRowsDiskSnapshot{
		PUUID:        strings.TrimSpace(rec.PUUID),
		SavedAt:      rec.SavedAt,
		RanksPending: rec.RanksPending,
		Rows:         rows,
	}, true
}

// writeSpecialistRowsDisk 原子持久化已完成绝活哥行并执行 7 天过期与 200 份 / 8 MiB 上限淘汰。
func (p *riotProvider) writeSpecialistRowsDisk(championID int64, position, playerKey, puuid string, rows []gameplayRecommendationRune, ranksPending bool, now time.Time) {
	if p == nil || p.specialistClosed.Load() {
		return
	}
	playerKey = strings.ToLower(strings.TrimSpace(playerKey))
	position = canonicalSpecialistPosition(position)
	if championID <= 0 || playerKey == "" || playerKey == "#" || len(rows) == 0 {
		return
	}
	store := p.specialistRowsDiskStore()
	if store == nil || store.dir == "" {
		return
	}
	items := make([]specialistDiskRuneItem, 0, len(rows))
	for _, r := range cloneSpecialistRunes(rows) {
		r.TimelineSettled = true
		items = append(items, specialistDiskRuneItem{
			Row:               r,
			OpponentPUUID:     strings.TrimSpace(r.opponentPUUID),
			RuneMatchID:       strings.TrimSpace(r.runeMatchID),
			RuneParticipantID: r.runeParticipantID,
		})
	}
	rec := specialistRowsDiskRecord{
		Version:      specialistRowsDiskVersion,
		ChampionID:   championID,
		Position:     position,
		PlayerKey:    playerKey,
		PUUID:        strings.TrimSpace(puuid),
		SavedAt:      now,
		LastUsedAt:   now,
		RanksPending: ranksPending,
		Rows:         items,
	}
	data, err := json.Marshal(rec)
	if err != nil || int64(len(data)) > specialistRowsDiskMaxBytes {
		return
	}
	name := specialistRowsDiskFileName(championID, position, playerKey)
	path := filepath.Join(store.dir, name)

	store.mu.Lock()
	defer store.mu.Unlock()
	// 在磁盘互斥锁内二次确认未关闭，彻底阻断清理阶段后的尾随写入。
	if p.specialistClosed.Load() {
		return
	}
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		return
	}
	store.ensureIndexLocked()
	if err := atomicWriteFile(path, data, 0o600); err != nil {
		return
	}
	_ = os.Chtimes(path, now, now)
	store.files[name] = specialistRowsDiskMeta{
		name:       name,
		size:       int64(len(data)),
		savedAt:    now,
		lastUsedAt: now,
	}
	store.pruneLocked(now)
}
