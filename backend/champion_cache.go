package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	championDataCacheDirectory = "champion-data"
	retiredYourGGCacheMarker   = "retired-yourgg-cache-v1"
	purgeDiskHostPrefixBytes   = 512
	championCacheSchema        = 1
	championCacheMaxEntry      = 8 << 20
	championCacheMaxEntries    = 256
	championCacheMaxBytes      = 64 << 20
	championMemoryMaxEntries   = 128
	championMemoryMaxBytes     = 32 << 20

	championCacheStateMemory = "memory"
	championCacheStateDisk   = "disk"
	championCacheStateMiss   = "miss"
	championCacheStateStale  = "stale"
	championCacheStateError  = "error"
)

type championCacheEnvelope struct {
	Schema     int       `json:"schema"`
	Key        string    `json:"key"`
	FetchedAt  time.Time `json:"fetchedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	StaleUntil time.Time `json:"staleUntil"`
	Hash       string    `json:"hash"`
	Data       []byte    `json:"data"`
}

type championCacheFlight struct {
	priority    *riotFlightPriority
	done        chan struct{}
	data        []byte
	fetchedAt   time.Time
	state       string
	upstreamErr error
	err         error
}

type championCacheLoadResult struct {
	data        []byte
	fetchedAt   time.Time
	state       string
	upstreamErr error
}

type championDataCache struct {
	now               func() time.Time
	strictDisk        bool
	diskMaxEntries    int
	diskMaxBytes      int64
	memoryMaxEntries  int
	memoryMaxBytes    int
	strictEntries     map[string]binaryDiskEntry
	strictBytes       int64
	readFile          func(string) ([]byte, error)
	beforeDiskIO      func(string)
	dir               string
	mu                sync.Mutex
	entries           map[string]championCacheEnvelope
	order             []string
	bytes             int
	flights           map[string]*championCacheFlight
	diskMu            sync.Mutex
	diskQueue         cacheDiskQueue
	pruneMu           sync.Mutex
	pruneDone         chan struct{}
	lastPrune         time.Time
	writtenSincePrune int64
	migrationErr      error

	mayhemReleaseAfter time.Time                             // guarded by mu
	opggDepthBreakers  map[string]*opggItemDepthBreakerState // guarded by mu
}

func newChampionDataCache(store *localStore) *championDataCache {
	cache := &championDataCache{entries: make(map[string]championCacheEnvelope), flights: make(map[string]*championCacheFlight)}
	if store != nil {
		removeRetiredMayhemCache(store)
		cache.dir = filepath.Join(store.root, championDataCacheDirectory)
		// R341 P1-1：完成标记必须落在 store.root 而非 cacheDir 内，避免干扰纯内存缓存目录断言；
		// 已存在标记时 O(1) 跳过全盘扫描，消除每次启动 LOOT_READY 前的高额磁盘 IO。
		marker := ""
		if store.root != "" {
			marker = filepath.Join(store.root, retiredYourGGCacheMarker)
		}
		if marker != "" {
			if info, err := os.Stat(marker); err == nil && info.Mode().IsRegular() {
				return cache
			}
		}
		cache.migrationErr = cache.purgeDiskHost(yourGGArenaHost)
		if cache.migrationErr == nil && marker != "" {
			if f, err := os.CreateTemp(store.root, ".retired-yourgg-*"); err == nil {
				temp := f.Name()
				_ = f.Close()
				if os.Rename(temp, marker) != nil {
					_ = os.Remove(temp)
				}
			}
		}
	}
	return cache
}

func championCacheKey(host, requestPath, query, accept string) string {
	return "v1|" + host + "|" + requestPath + "|" + query + "|" + accept
}

func opggDetailCacheKey(mode, region string, championID int, position, tier, dataVersion string) string {
	return strings.Join([]string{"v3", "opgg-detail", mode, region, strconv.Itoa(championID), position, tier, dataVersion}, "|")
}

func (c *championDataCache) load(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, loader func(context.Context) ([]byte, error)) ([]byte, error) {
	result, err := c.loadWithStatus(ctx, key, ttl, staleFor, persistDisk, loader)
	return result.data, err
}

func (c *championDataCache) loadWithStatus(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, loader func(context.Context) ([]byte, error)) (championCacheLoadResult, error) {
	return c.loadWithResultTTL(ctx, key, ttl, staleFor, persistDisk, nil, loader)
}

// lookupLocalFallback 只读检索内存或磁盘中仍在 StaleUntil 内的本地缓存（含未过期与 stale），
// 供 Data Dragon 资源超时冷却期间立即走本地兜底，不触发任何网络请求。
func (c *championDataCache) lookupLocalFallback(key string, persistDisk bool) (championCacheLoadResult, bool) {
	if c == nil {
		return championCacheLoadResult{}, false
	}
	now := c.cacheNow()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && len(entry.Data) > 0 && c.freshForMayhemRelease(entry) && now.Before(entry.StaleUntil) {
		c.touchLocked(key)
		state := championCacheStateStale
		if now.Before(entry.ExpiresAt) {
			state = championCacheStateMemory
		}
		data := append([]byte(nil), entry.Data...)
		c.mu.Unlock()
		return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: state}, true
	}
	c.mu.Unlock()
	if !persistDisk || !championCacheDiskAllowed(key) {
		return championCacheLoadResult{}, false
	}
	diskEntry, err := c.readDisk(key)
	if err != nil || len(diskEntry.Data) == 0 {
		return championCacheLoadResult{}, false
	}
	now = c.cacheNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	// 读盘期间可能有并发请求已写入更新的内存副本，二次检查避免旧磁盘数据倒退覆盖内存。
	if entry, ok := c.entries[key]; ok && len(entry.Data) > 0 && c.freshForMayhemRelease(entry) && now.Before(entry.StaleUntil) {
		c.touchLocked(key)
		state := championCacheStateStale
		if now.Before(entry.ExpiresAt) {
			state = championCacheStateMemory
		}
		return championCacheLoadResult{data: append([]byte(nil), entry.Data...), fetchedAt: entry.FetchedAt, state: state}, true
	}
	if !c.freshForMayhemRelease(diskEntry) || !now.Before(diskEntry.StaleUntil) {
		return championCacheLoadResult{}, false
	}
	c.storeMemoryLocked(key, diskEntry)
	state := championCacheStateStale
	if now.Before(diskEntry.ExpiresAt) {
		state = championCacheStateDisk
	}
	return championCacheLoadResult{data: append([]byte(nil), diskEntry.Data...), fetchedAt: diskEntry.FetchedAt, state: state}, true
}

// loadWithStatusSWR 支持 stale-while-revalidate：命中未过期缓存直接返回；
// 若命中已过期但仍在 StaleUntil 内的内存或磁盘缓存，立即返回旧数据并在后台单飞刷新，
// 刷新失败时保留旧缓存且不写负缓存；仅在完全冷启动无缓存时同步加载。
func (c *championDataCache) loadWithStatusSWR(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, bgTimeout time.Duration, loader func(context.Context) ([]byte, error), onRefresh func([]byte, time.Time)) (championCacheLoadResult, error) {
	now := c.cacheNow()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && len(entry.Data) > 0 && c.freshForMayhemRelease(entry) {
		if now.Before(entry.ExpiresAt) {
			c.touchLocked(key)
			data := append([]byte(nil), entry.Data...)
			c.mu.Unlock()
			return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: championCacheStateMemory}, nil
		}
		if now.Before(entry.StaleUntil) {
			c.touchLocked(key)
			data := append([]byte(nil), entry.Data...)
			fetchedAt := entry.FetchedAt
			startRefresh := c.prepareBackgroundRefreshLocked(ctx, key, ttl, staleFor, persistDisk, bgTimeout, loader, onRefresh)
			c.mu.Unlock()
			c.launchBackgroundRefresh(startRefresh)
			return championCacheLoadResult{data: data, fetchedAt: fetchedAt, state: championCacheStateStale}, nil
		}
	}
	c.mu.Unlock()

	var diskEntry championCacheEnvelope
	if persistDisk && championCacheDiskAllowed(key) {
		diskEntry, _ = c.readDisk(key)
	}
	if len(diskEntry.Data) > 0 {
		now = c.cacheNow()
		c.mu.Lock()
		if entry, ok := c.entries[key]; ok && len(entry.Data) > 0 && c.freshForMayhemRelease(entry) {
			if now.Before(entry.ExpiresAt) {
				c.touchLocked(key)
				data := append([]byte(nil), entry.Data...)
				c.mu.Unlock()
				return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: championCacheStateMemory}, nil
			}
			if now.Before(entry.StaleUntil) {
				c.touchLocked(key)
				data := append([]byte(nil), entry.Data...)
				fetchedAt := entry.FetchedAt
				startRefresh := c.prepareBackgroundRefreshLocked(ctx, key, ttl, staleFor, persistDisk, bgTimeout, loader, onRefresh)
				c.mu.Unlock()
				c.launchBackgroundRefresh(startRefresh)
				return championCacheLoadResult{data: data, fetchedAt: fetchedAt, state: championCacheStateStale}, nil
			}
		}
		c.storeMemoryLocked(key, diskEntry)
		if c.freshForMayhemRelease(diskEntry) {
			if now.Before(diskEntry.ExpiresAt) {
				data := append([]byte(nil), diskEntry.Data...)
				c.mu.Unlock()
				return championCacheLoadResult{data: data, fetchedAt: diskEntry.FetchedAt, state: championCacheStateDisk}, nil
			}
			if now.Before(diskEntry.StaleUntil) {
				data := append([]byte(nil), diskEntry.Data...)
				fetchedAt := diskEntry.FetchedAt
				startRefresh := c.prepareBackgroundRefreshLocked(ctx, key, ttl, staleFor, persistDisk, bgTimeout, loader, onRefresh)
				c.mu.Unlock()
				c.launchBackgroundRefresh(startRefresh)
				return championCacheLoadResult{data: data, fetchedAt: fetchedAt, state: championCacheStateStale}, nil
			}
		}
		c.mu.Unlock()
	}
	return c.loadWithStatus(ctx, key, ttl, staleFor, persistDisk, loader)
}

// refreshNow 主动以 singleflight 方式从上游刷新指定缓存键并更新内存与磁盘；
// 刷新失败时绝不覆盖已有缓存，也不写入负缓存。
func (c *championDataCache) refreshNow(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, loader func(context.Context) ([]byte, error)) ([]byte, time.Time, error) {
	if c == nil {
		data, err := loader(ctx)
		if err != nil {
			return nil, time.Time{}, err
		}
		return data, time.Now(), nil
	}
	c.mu.Lock()
	if existing := c.flights[key]; existing != nil {
		done := existing.done
		c.mu.Unlock()
		select {
		case <-done:
			return append([]byte(nil), existing.data...), existing.fetchedAt, existing.err
		case <-ctx.Done():
			return nil, time.Time{}, ctx.Err()
		}
	}
	flight := &championCacheFlight{done: make(chan struct{})}
	c.flights[key] = flight
	c.mu.Unlock()
	// 兜底防 panic 锁死单飞键：任何未正常结算的退出路径都会清理 flight 并唤醒等待者。
	settled := false
	defer func() {
		if settled {
			return
		}
		c.mu.Lock()
		flight.state = championCacheStateError
		if flight.err == nil {
			flight.err = errors.New("champion cache refresh panicked")
			flight.upstreamErr = flight.err
		}
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
		close(flight.done)
		c.mu.Unlock()
	}()

	data, err := loader(ctx)
	if err == nil && len(data) > 0 {
		refreshedAt := c.cacheNow()
		hash := sha256.Sum256(data)
		entry := championCacheEnvelope{
			Schema:     championCacheSchema,
			Key:        key,
			FetchedAt:  refreshedAt,
			ExpiresAt:  refreshedAt.Add(ttl),
			StaleUntil: refreshedAt.Add(ttl + staleFor),
			Hash:       hex.EncodeToString(hash[:]),
			Data:       append([]byte(nil), data...),
		}
		c.mu.Lock()
		c.storeMemoryLocked(key, entry)
		flight.data = append([]byte(nil), data...)
		flight.fetchedAt = refreshedAt
		flight.state = championCacheStateMiss
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
		settled = true
		close(flight.done)
		c.mu.Unlock()
		if persistDisk {
			c.enqueueDiskWrite(entry)
		}
		return data, refreshedAt, nil
	}
	c.mu.Lock()
	flight.state = championCacheStateError
	flight.upstreamErr = err
	flight.err = err
	if c.flights[key] == flight {
		delete(c.flights, key)
	}
	settled = true
	close(flight.done)
	c.mu.Unlock()
	return nil, time.Time{}, err
}

// launchBackgroundRefresh 统一以带 recoverPanic 保护的匿名协程启动后台 SWR 刷新，
// 避免裸具名 goroutine 逃逸 R175 崩溃防护护栏。
func (c *championDataCache) launchBackgroundRefresh(startRefresh func()) {
	if startRefresh == nil {
		return
	}
	go func() {
		defer recoverPanic("champion_cache.swrRefresh")
		startRefresh()
	}()
}

// prepareBackgroundRefreshLocked 须在持有 c.mu 时调用；若该 key 已有在途 flight 则返回 nil，
// 否则登记单飞 flight 并返回解锁后启动的后台刷新闭包。
func (c *championDataCache) prepareBackgroundRefreshLocked(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, bgTimeout time.Duration, loader func(context.Context) ([]byte, error), onRefresh func([]byte, time.Time)) func() {
	if c.flights[key] != nil {
		return nil
	}
	flight := &championCacheFlight{done: make(chan struct{})}
	c.flights[key] = flight
	if bgTimeout <= 0 {
		bgTimeout = 10 * time.Second
	}
	baseCtx := context.WithoutCancel(ctx)
	return func() {
		defer recoverPanic("champion_cache.swrRefresh")
		// 先于 recoverPanic 注册内层 defer（LIFO 先执行），保证 loader panic 时必释放 flight 并唤醒等待者。
		settled := false
		defer func() {
			if settled {
				return
			}
			c.mu.Lock()
			flight.state = championCacheStateError
			if flight.err == nil {
				flight.err = errors.New("champion cache background refresh panicked")
				flight.upstreamErr = flight.err
			}
			if c.flights[key] == flight {
				delete(c.flights, key)
			}
			close(flight.done)
			c.mu.Unlock()
		}()
		bgCtx, cancel := context.WithTimeout(baseCtx, bgTimeout)
		defer cancel()
		data, err := loader(bgCtx)
		if err == nil && len(data) > 0 {
			refreshedAt := c.cacheNow()
			hash := sha256.Sum256(data)
			entry := championCacheEnvelope{
				Schema:     championCacheSchema,
				Key:        key,
				FetchedAt:  refreshedAt,
				ExpiresAt:  refreshedAt.Add(ttl),
				StaleUntil: refreshedAt.Add(ttl + staleFor),
				Hash:       hex.EncodeToString(hash[:]),
				Data:       append([]byte(nil), data...),
			}
			c.mu.Lock()
			c.storeMemoryLocked(key, entry)
			flight.data = append([]byte(nil), data...)
			flight.fetchedAt = refreshedAt
			flight.state = championCacheStateMiss
			if c.flights[key] == flight {
				delete(c.flights, key)
			}
			settled = true
			close(flight.done)
			c.mu.Unlock()
			if persistDisk {
				c.enqueueDiskWrite(entry)
			}
			if onRefresh != nil {
				onRefresh(append([]byte(nil), data...), refreshedAt)
			}
			return
		}
		// 后台刷新失败不覆盖已有旧缓存，也不写入负缓存。
		c.mu.Lock()
		flight.state = championCacheStateError
		flight.upstreamErr = err
		flight.err = err
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
		settled = true
		close(flight.done)
		c.mu.Unlock()
	}
}

func (c *championDataCache) loadWithResultTTL(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, resultTTL func([]byte) time.Duration, loader func(context.Context) ([]byte, error)) (championCacheLoadResult, error) {
	for {
		result, err := c.loadCacheFlight(ctx, key, ttl, staleFor, persistDisk, resultTTL, loader)
		if retry, waitErr := awaitRiotFlightHandoff(ctx, err); retry {
			if waitErr != nil {
				return championCacheLoadResult{state: championCacheStateError}, waitErr
			}
			continue
		}
		return result, err
	}
}

func (c *championDataCache) loadCacheFlight(ctx context.Context, key string, ttl, staleFor time.Duration, persistDisk bool, resultTTL func([]byte) time.Duration, loader func(context.Context) ([]byte, error)) (championCacheLoadResult, error) {
	now := c.cacheNow()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		if now.Before(entry.ExpiresAt) && c.freshForMayhemRelease(entry) {
			c.touchLocked(key)
			data := append([]byte(nil), entry.Data...)
			c.mu.Unlock()
			return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: championCacheStateMemory}, nil
		}
	}
	if flight := c.flights[key]; flight != nil {
		if promoteRiotFlight(ctx, flight.priority) {
			defer close(flight.priority.done)
		}
		done := flight.done
		c.mu.Unlock()
		select {
		case <-done:
			if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
				return c.loadWithResultTTL(ctx, key, ttl, staleFor, persistDisk, resultTTL, loader)
			}
			return championCacheLoadResult{data: append([]byte(nil), flight.data...), fetchedAt: flight.fetchedAt, state: flight.state, upstreamErr: flight.upstreamErr}, flight.err
		case <-ctx.Done():
			return championCacheLoadResult{state: championCacheStateError}, ctx.Err()
		}
	}
	c.mu.Unlock()

	var diskEntry championCacheEnvelope
	if persistDisk && championCacheDiskAllowed(key) {
		diskEntry, _ = c.readDisk(key)
	}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.cacheNow().Before(entry.ExpiresAt) && c.freshForMayhemRelease(entry) {
		c.touchLocked(key)
		data := append([]byte(nil), entry.Data...)
		c.mu.Unlock()
		return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: championCacheStateMemory}, nil
	}
	if existing := c.flights[key]; existing != nil {
		if promoteRiotFlight(ctx, existing.priority) {
			defer close(existing.priority.done)
		}
		done := existing.done
		c.mu.Unlock()
		select {
		case <-done:
			if ctx.Err() == nil && (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) {
				return c.loadWithResultTTL(ctx, key, ttl, staleFor, persistDisk, resultTTL, loader)
			}
			return championCacheLoadResult{data: append([]byte(nil), existing.data...), fetchedAt: existing.fetchedAt, state: existing.state, upstreamErr: existing.upstreamErr}, existing.err
		case <-ctx.Done():
			return championCacheLoadResult{state: championCacheStateError}, ctx.Err()
		}
	}
	if len(diskEntry.Data) > 0 {
		c.storeMemoryLocked(key, diskEntry)
		if now.Before(diskEntry.ExpiresAt) && c.freshForMayhemRelease(diskEntry) {
			data := append([]byte(nil), diskEntry.Data...)
			c.mu.Unlock()
			return championCacheLoadResult{data: data, fetchedAt: diskEntry.FetchedAt, state: championCacheStateDisk}, nil
		}
	}
	stale := c.entries[key]
	var priority *riotFlightPriority
	if enabled, _ := ctx.Value(riotIdentityFlightPriorityKey{}).(bool); enabled {
		ctx, priority = newRiotFlightPriority(ctx)
	}
	defer finishRiotFlight(priority)
	flight := &championCacheFlight{done: make(chan struct{}), priority: priority}
	c.flights[key] = flight
	c.mu.Unlock()

	data, err := loader(ctx)
	err = riotFlightResultError(ctx, err)
	if err == nil && len(data) > 0 {
		if resultTTL != nil {
			ttl = resultTTL(data)
		}
		hash := sha256.Sum256(data)
		entry := championCacheEnvelope{
			Schema: championCacheSchema, Key: key, FetchedAt: now, ExpiresAt: now.Add(ttl),
			StaleUntil: now.Add(ttl + staleFor), Hash: hex.EncodeToString(hash[:]), Data: append([]byte(nil), data...),
		}
		c.mu.Lock()
		c.storeMemoryLocked(key, entry)
		flight.data = append([]byte(nil), data...)
		flight.fetchedAt = entry.FetchedAt
		flight.state = championCacheStateMiss
		delete(c.flights, key)
		close(flight.done)
		c.mu.Unlock()
		if persistDisk {
			c.enqueueDiskWrite(entry)
		}
		return championCacheLoadResult{data: data, fetchedAt: entry.FetchedAt, state: championCacheStateMiss}, nil
	}
	upstreamErr := err
	state := championCacheStateMiss
	fetchedAt := time.Time{}
	if err != nil {
		state = championCacheStateError
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && len(stale.Data) > 0 && now.Before(stale.StaleUntil) {
		data = append([]byte(nil), stale.Data...)
		fetchedAt = stale.FetchedAt
		err = nil
		state = championCacheStateStale
	}
	c.mu.Lock()
	flight.data, flight.fetchedAt, flight.state, flight.upstreamErr, flight.err = append([]byte(nil), data...), fetchedAt, state, upstreamErr, err
	delete(c.flights, key)
	close(flight.done)
	c.mu.Unlock()
	return championCacheLoadResult{data: data, fetchedAt: fetchedAt, state: state, upstreamErr: upstreamErr}, err
}

func (c *championDataCache) touchLocked(key string) {
	for index, current := range c.order {
		if current == key {
			c.order = append(append(c.order[:index], c.order[index+1:]...), key)
			return
		}
	}
	c.order = append(c.order, key)
}

func (c *championDataCache) storeMemoryLocked(key string, entry championCacheEnvelope) {
	if previous, ok := c.entries[key]; ok {
		c.bytes -= len(previous.Data)
	}
	c.entries[key] = entry
	c.bytes += len(entry.Data)
	c.touchLocked(key)
	maxEntries, maxBytes := c.memoryMaxEntries, c.memoryMaxBytes
	if maxEntries <= 0 {
		maxEntries = championMemoryMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = championMemoryMaxBytes
	}
	for len(c.entries) > maxEntries || c.bytes > maxBytes {
		if len(c.order) == 0 {
			break
		}
		oldest := c.order[0]
		c.order = c.order[1:]
		if previous, ok := c.entries[oldest]; ok {
			c.bytes -= len(previous.Data)
			delete(c.entries, oldest)
		}
	}
}

func (c *championDataCache) pathFor(key string) string {
	hash := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(hash[:]) + ".json"
	if strings.HasPrefix(key, "riot-identity-v1|proseed:") {
		name = "proseed-" + name
	}
	return filepath.Join(c.dir, name)
}

func (c *championDataCache) readDisk(key string) (championCacheEnvelope, error) {
	return c.readDiskMode(key, true)
}

// Only the one-time unpublished cache migration uses synchronous cleanup.
// Foreground readers always queue corrupt-file cleanup outside global locks.
func (c *championDataCache) readDiskMode(key string, asyncCleanup bool) (championCacheEnvelope, error) {
	if c.dir == "" || c.diskQueue.unreadable(key) {
		return championCacheEnvelope{}, os.ErrNotExist
	}
	if c.beforeDiskIO != nil {
		c.beforeDiskIO("read")
	}
	path := c.pathFor(key)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > championCacheMaxEntry*2 {
		return championCacheEnvelope{}, errors.New("cache miss")
	}
	data, err := c.readCacheFile(path)
	if err != nil {
		return championCacheEnvelope{}, err
	}
	var entry championCacheEnvelope
	if json.Unmarshal(data, &entry) != nil || entry.Schema != championCacheSchema || entry.Key != key || len(entry.Data) == 0 || len(entry.Data) > championCacheMaxEntry {
		if asyncCleanup {
			c.discardCorruptDisk(key, path, data)
		} else {
			_ = os.Remove(path)
		}
		return championCacheEnvelope{}, errors.New("invalid cache entry")
	}
	hash := sha256.Sum256(entry.Data)
	if entry.Hash != hex.EncodeToString(hash[:]) {
		if asyncCleanup {
			c.discardCorruptDisk(key, path, data)
		} else {
			_ = os.Remove(path)
		}
		return championCacheEnvelope{}, errors.New("invalid cache hash")
	}
	return entry, nil
}

func (c *championDataCache) writeDisk(entry championCacheEnvelope) error {
	return c.writeDiskChecked(entry, nil)
}

func (c *championDataCache) writeDiskChecked(entry championCacheEnvelope, valid func() bool) error {
	// Do not grow a cache whose recovery data could not be classified safely.
	if c.migrationErr != nil {
		return c.migrationErr
	}
	if c.dir == "" || len(entry.Data) > championCacheMaxEntry || !championCacheDiskAllowed(entry.Key) {
		return nil
	}
	writeTicket := c.diskQueue.ticket(entry.Key)
	if c.beforeDiskIO != nil {
		c.beforeDiskIO("write")
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	c.diskMu.Lock()
	if valid != nil && !valid() {
		c.diskMu.Unlock()
		return nil
	}
	if c.strictDisk {
		c.initBinaryDiskIndexLocked()
	}
	err = atomicWriteFile(c.pathFor(entry.Key), data, 0o600)
	if err == nil && c.strictDisk {
		err = c.accountBinaryDiskWriteLocked(c.pathFor(entry.Key), int64(len(data)))
	}
	if err == nil {
		c.diskQueue.readable(writeTicket)
	}
	c.diskMu.Unlock()
	if err != nil {
		return err
	}
	if !c.strictDisk {
		c.scheduleDiskPrune(int64(len(data)))
	}
	return nil
}

// Keep directory maintenance off request latency and coalesce concurrent writers.
func (c *championDataCache) scheduleDiskPrune(written int64) {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	c.writtenSincePrune += written
	if c.migrationErr != nil || c.pruneDone != nil || (c.writtenSincePrune < 8<<20 && time.Since(c.lastPrune) < 5*time.Minute) {
		return
	}
	c.lastPrune, c.writtenSincePrune = time.Now(), 0
	done := make(chan struct{})
	c.pruneDone = done
	go func() {
		defer recoverPanic("champion_cache.scheduleDiskPrune.1")

		_ = c.pruneDisk()
		c.pruneMu.Lock()
		c.pruneDone = nil
		close(done)
		c.pruneMu.Unlock()
	}()
}

func championCacheDiskAllowed(key string) bool {
	if strings.HasPrefix(key, "client-catalog-v1|lcu-versioned|") {
		return true
	}
	if strings.HasPrefix(key, "rune-starters-v1|KR_") || strings.HasPrefix(key, "rune-starters-v2|KR_") || strings.HasPrefix(key, "specialist-match-index-v1|") || strings.HasPrefix(key, "specialist-leaderboard-v1|") {
		return true
	}
	if strings.HasPrefix(key, "public-profile-icon|") || strings.HasPrefix(key, "pro-profile-v1|") || strings.HasPrefix(key, "pro-profile-v2|") {
		return true
	}
	if strings.HasPrefix(key, "public-pro-snapshot-v1|") || strings.HasPrefix(key, "normalized-perks-v1|") || strings.HasPrefix(key, "normalized-perks-v2|") || strings.HasPrefix(key, "normalized-augments-v1|") || strings.HasPrefix(key, "riot-identity-v1|") || publicRiotMatchCacheKey(key) || (strings.HasPrefix(key, "riot-match-tier-v1|") && validRiotMatchID(strings.TrimPrefix(key, "riot-match-tier-v1|"))) || strings.HasPrefix(key, "kr-match-tier-v1|KR_") || strings.HasPrefix(key, "bootstrap|") || strings.HasPrefix(key, "v2|opgg-rsc|") || strings.HasPrefix(key, "v3|opgg-detail|") {
		return true
	}
	for _, host := range []string{dataDragonHost, communityDragonHost, opggChampionHost, opggPageHost, qq101Host} {
		if strings.HasPrefix(key, "v1|"+host+"|") {
			return true
		}
	}
	return false
}

// purgeDiskHost 清理磁盘缓存目录中指定 host 的历史条目。
// R341 P1-1：利用 championCacheEnvelope.Key 位于 JSON 头部的布局，先仅读前 512 字节栈缓冲预检，
// 未命中 host 时立即关闭跳过，避免启动期对数百个无关缓存文件做整文件读取与反序列化。
func (c *championDataCache) purgeDiskHost(host string) error {
	if c.dir == "" || strings.TrimSpace(host) == "" {
		return nil
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	prefix := "v1|" + host + "|"
	hostBytes := []byte(host)
	for _, item := range entries {
		info, infoErr := item.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > championCacheMaxEntry*2 {
			continue
		}
		path := filepath.Join(c.dir, item.Name())
		var data []byte
		if c.readFile != nil {
			var readErr error
			data, readErr = c.readCacheFile(path)
			if readErr != nil {
				return readErr
			}
			head := data
			if len(head) > purgeDiskHostPrefixBytes {
				head = head[:purgeDiskHostPrefixBytes]
			}
			if !bytes.Contains(head, hostBytes) {
				continue
			}
		} else {
			f, openErr := os.Open(path)
			if openErr != nil {
				return openErr
			}
			var head [purgeDiskHostPrefixBytes]byte
			n, readErr := io.ReadFull(f, head[:])
			if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
				_ = f.Close()
				return readErr
			}
			if !bytes.Contains(head[:n], hostBytes) {
				_ = f.Close()
				continue
			}
			if readErr == nil {
				rest, restErr := io.ReadAll(io.LimitReader(f, championCacheMaxEntry*2-int64(n)+1))
				_ = f.Close()
				if restErr != nil {
					return restErr
				}
				data = make([]byte, n+len(rest))
				copy(data, head[:n])
				copy(data[n:], rest)
			} else {
				_ = f.Close()
				data = head[:n]
			}
		}
		var header struct {
			Key string `json:"key"`
		}
		if json.Unmarshal(data, &header) != nil {
			continue
		}
		if strings.HasPrefix(header.Key, prefix) {
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
	}
	return nil
}

func (c *championDataCache) pruneDisk() error {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	return c.pruneDiskLocked()
}

func (c *championDataCache) pruneDiskLocked() error {
	if c.migrationErr != nil {
		return c.migrationErr
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	type diskEntry struct {
		path string
		mod  time.Time
		size int64
	}
	items := make([]diskEntry, 0, len(entries))
	var total int64
	for _, item := range entries {
		info, err := item.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(c.dir, item.Name())
		// Seeded identity records remain protected recovery data.
		// They must not be selected as generic LRU victims based on mtime.
		protected := strings.HasPrefix(item.Name(), "proseed-")
		if protected {
			continue
		}
		items = append(items, diskEntry{path: path, mod: info.ModTime(), size: info.Size()})
		total += info.Size()
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
	maxEntries, maxBytes := c.diskMaxEntries, c.diskMaxBytes
	if maxEntries <= 0 {
		maxEntries = championCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = championCacheMaxBytes
	}
	for len(items) > 0 && (len(items) > maxEntries || total > maxBytes) {
		oldest := items[0]
		items = items[1:]
		if os.Remove(oldest.path) == nil {
			total -= oldest.size
		}
	}
	return nil
}

func championCachePolicy(host, requestPath, accept string) (time.Duration, time.Duration, bool) {
	if strings.HasPrefix(accept, "image/") && allowedChampionHost(host) {
		return 7 * 24 * time.Hour, 30 * 24 * time.Hour, true
	}
	if accept != "application/json" && accept != "text/html,application/xhtml+xml" {
		return 0, 0, false
	}
	if host == dataDragonHost {
		return 24 * time.Hour, 7 * 24 * time.Hour, true
	}
	if host == communityDragonHost {
		return 24 * time.Hour, 7 * 24 * time.Hour, true
	}
	if host == yourGGArenaHost {
		return 20 * time.Minute, 0, false
	}
	if host == qq101Host {
		return 30 * time.Minute, 24 * time.Hour, true
	}
	if host == opggPageHost && requestPath == proLadderPath {
		return 24 * time.Hour, 0, true
	}
	if host == opggPageHost {
		return 30 * time.Minute, 24 * time.Hour, true
	}
	if host != opggChampionHost {
		return 0, 0, false
	}
	if strings.HasSuffix(requestPath, "/versions") {
		return opggVersionCacheTTL, opggVersionStaleTTL, true
	}
	if len(requestPath) > len("/api/KR/champions/ranked/") && (containsChampionDetailPath(requestPath)) {
		return 6 * time.Hour, 24 * time.Hour, true
	}
	return 20 * time.Minute, 24 * time.Hour, true
}

func containsChampionDetailPath(requestPath string) bool {
	parts := 0
	for _, character := range requestPath {
		if character == '/' {
			parts++
		}
	}
	return parts >= 6 || (parts >= 5 && strings.HasPrefix(requestPath, "/api/global/champions/arena/"))
}

func (c *championDataCache) readCacheFile(path string) ([]byte, error) {
	if c.readFile != nil {
		return c.readFile(path)
	}
	return os.ReadFile(path)
}

func (c *championDataCache) cacheNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// lookupReadyOrStale 零阻塞读取新鲜或仍在 StaleUntil 内的缓存（内存优先，其次磁盘），
// 不触发上游 loader 也不等待在途 flight，供 SWR 冷启动检测与软超时旧缓存兜底使用。
func (c *championDataCache) lookupReadyOrStale(key string) ([]byte, time.Time, string, bool) {
	if c == nil {
		return nil, time.Time{}, "", false
	}
	now := c.cacheNow()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && len(entry.Data) > 0 && c.freshForMayhemRelease(entry) {
		if now.Before(entry.ExpiresAt) {
			c.touchLocked(key)
			data := append([]byte(nil), entry.Data...)
			c.mu.Unlock()
			return data, entry.FetchedAt, championCacheStateMemory, true
		}
		if now.Before(entry.StaleUntil) {
			c.touchLocked(key)
			data := append([]byte(nil), entry.Data...)
			c.mu.Unlock()
			return data, entry.FetchedAt, championCacheStateStale, true
		}
	}
	c.mu.Unlock()
	if !championCacheDiskAllowed(key) {
		return nil, time.Time{}, "", false
	}
	entry, err := c.readDisk(key)
	if err != nil || len(entry.Data) == 0 || !c.freshForMayhemRelease(entry) {
		return nil, time.Time{}, "", false
	}
	now = c.cacheNow()
	if now.Before(entry.ExpiresAt) {
		c.mu.Lock()
		c.storeMemoryLocked(key, entry)
		c.mu.Unlock()
		return append([]byte(nil), entry.Data...), entry.FetchedAt, championCacheStateDisk, true
	}
	if now.Before(entry.StaleUntil) {
		c.mu.Lock()
		c.storeMemoryLocked(key, entry)
		c.mu.Unlock()
		return append([]byte(nil), entry.Data...), entry.FetchedAt, championCacheStateStale, true
	}
	return nil, time.Time{}, "", false
}

// lookupReady reads finished cache entries only; it never waits on a flight or
// starts an upstream loader. Used when returning optional prefetched data.
func (c *championDataCache) lookupReady(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.cacheNow().Before(entry.ExpiresAt) {
		c.touchLocked(key)
		data := append([]byte(nil), entry.Data...)
		c.mu.Unlock()
		return data, true
	}
	c.mu.Unlock()
	if !championCacheDiskAllowed(key) {
		return nil, false
	}
	entry, err := c.readDisk(key)
	if err != nil || len(entry.Data) == 0 || !c.cacheNow().Before(entry.ExpiresAt) {
		return nil, false
	}
	c.mu.Lock()
	c.storeMemoryLocked(key, entry)
	c.mu.Unlock()
	return append([]byte(nil), entry.Data...), true
}

func publicRiotMatchCacheKey(key string) bool {
	for _, prefix := range []string{"riot-match-v1|", "riot-match-v2|", "riot-match-v3|", "riot-match-v4|"} {
		if strings.HasPrefix(key, prefix) {
			id := strings.TrimPrefix(key, prefix)
			parts := strings.SplitN(id, "_", 2)
			return len(parts) == 2 && isRiotRegion(parts[0])
		}
	}
	return false
}

func (c *championDataCache) invalidate(key string) {
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		c.bytes -= len(entry.Data)
		delete(c.entries, key)
	}
	for i, value := range c.order {
		if value == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.mu.Unlock()
	c.diskQueue.invalidate(key)
	// All pending tombstones share one required queue slot. Optional writes can
	// drop at capacity, while invalidations remain bounded and cannot be evicted.
	ticket := c.diskQueue.ticket("")
	c.diskQueue.submit(cacheDiskTask{id: "delete-invalidated", ticket: ticket, run: func(valid func() bool) {
		c.diskMu.Lock()
		defer c.diskMu.Unlock()
		if !valid() {
			return
		}
		c.diskQueue.mu.Lock()
		tickets := make([]cacheDiskTicket, 0, len(c.diskQueue.invalid))
		for key := range c.diskQueue.invalid {
			tickets = append(tickets, cacheDiskTicket{c.diskQueue.epoch, c.diskQueue.versions[key], key})
		}
		c.diskQueue.mu.Unlock()
		for _, ticket := range tickets {
			if !c.diskQueue.valid(ticket) {
				continue
			}
			path := c.pathFor(ticket.key)
			if err := os.Remove(path); err == nil || os.IsNotExist(err) {
				c.strictBytes -= c.strictEntries[path].size
				delete(c.strictEntries, path)
				c.diskQueue.readable(ticket)
			}
		}
	}}, true)
}

// A corrupt read may overlap a newer atomic write. Cleanup runs in the disk
// queue and removes only the exact corrupt bytes originally observed.
func (c *championDataCache) discardCorruptDisk(key, path string, observed []byte) {
	ticket := c.diskQueue.ticket(key)
	c.diskQueue.submit(cacheDiskTask{id: "corrupt|" + key, ticket: ticket, run: func(valid func() bool) {
		c.diskMu.Lock()
		defer c.diskMu.Unlock()
		if !valid() {
			return
		}
		current, err := c.readCacheFile(path)
		if err == nil && bytes.Equal(current, observed) {
			if err := os.Remove(path); err == nil {
				c.strictBytes -= c.strictEntries[path].size
				delete(c.strictEntries, path)
			}
		}
	}}, false)
}
