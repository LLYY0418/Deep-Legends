package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const publicImageTimeout = 8 * time.Second

// R127 P1-a.3：远程小图标 8 秒太长。实测 ddragon 150–250ms、communitydragon 正常
// 时 270–650ms，而国内访问 raw.communitydragon.org 经常整张等满超时，一张图就能
// 占住前端图片队列的名额。远程小图标收紧到 3 秒；原画/加载图这类大文件仍保留
// 原来的 8 秒预算，避免为了图标把皮肤原画一起改坏。
const publicRemoteImageTimeout = 3 * time.Second

// R341 P1-4 & R343 P11-2：CommunityDragon 图标源连续超时/5xx/网络错误短熔断参数。
// 连续达到阈值后进入 60s 快速降级窗：
// - 有 DataDragon 等备用源的路径直接快切或收紧超时至 1.2s；没有备用源的图片保持原有超时，不缩到 1.2s；
// - 降级窗口内发生的失败绝不续期 degradedUntil；
// - 同一请求（含重试/多候选）和同一批并发失败只计一次，避免一次抖动瞬间打满计数；
// - 一旦任意一次真实出网请求成功立即清零计数退出降级窗。
const (
	cdragonFastFailThreshold      = 2
	cdragonFastFailWindow         = 60 * time.Second
	cdragonFastFailTimeout        = 1200 * time.Millisecond
	cdragonFastFailCoalesceWindow = 1500 * time.Millisecond
)

type communityDragonFastFailState struct {
	mu                  sync.Mutex
	now                 func() time.Time
	consecutiveFailures int
	degradedUntil       time.Time
	epoch               uint64
	lastCountedEpoch    uint64
	lastFailureAt       time.Time
	countedRequestKeys  map[any]struct{}
}

func (s *communityDragonFastFailState) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// reset 清空短熔断计数、批次标记与降级窗口，供缓存清理或测试重置调用。
func (s *communityDragonFastFailState) reset() {
	s.mu.Lock()
	s.consecutiveFailures = 0
	s.degradedUntil = time.Time{}
	s.epoch = 0
	s.lastCountedEpoch = 0
	s.lastFailureAt = time.Time{}
	s.countedRequestKeys = nil
	s.mu.Unlock()
}

// beginAttempt 在发起一次真实 CommunityDragon 出网尝试前分配并发批次编号，
// 确保同一批同时在途的并发请求失败时只计入一次连续失败。
func (s *communityDragonFastFailState) beginAttempt() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch == 0 {
		s.epoch = 1
	}
	return s.epoch
}

// communityDragonRequestKey 提取同一请求作用域的去重键（共享非空 ctx.Done() 视为同一次请求含重试/多候选）。
func communityDragonRequestKey(ctx context.Context) any {
	if ctx == nil {
		return nil
	}
	done := ctx.Done()
	if done == nil {
		return nil
	}
	return done
}

// isDegraded 返回当前是否处于 CommunityDragon 60s 快速降级窗口内。
func (s *communityDragonFastFailState) isDegraded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degradedUntil.IsZero() {
		return false
	}
	return s.currentTime().Before(s.degradedUntil)
}

// isCommunityDragonFastFailError 判定错误是否属于可触发短熔断的超时、5xx 或传输层网络故障。
func isCommunityDragonFastFailError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errCachedAssetFailure) || errors.Is(err, errCommunityImageCandidatesExhausted) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if status := championUpstreamHTTPStatus(err); status > 0 {
		return status >= 500 && status <= 599
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return strings.Contains(err.Error(), "champion provider unavailable:")
}

// observe 根据一次无批次/请求标识的 CommunityDragon 请求结果更新连续错误状态（兼容既有调用点）。
func (s *communityDragonFastFailState) observe(err error) (entered bool, failures int) {
	return s.observeAttempt(0, nil, err)
}

// observeAttempt 根据一次真实出网的 CommunityDragon 请求结果更新连续错误状态：
// - 成功一次即清零计数退出降级窗；
// - 降级窗口内发生的失败绝不续期 degradedUntil；
// - 同一请求（reqKey）和同一批并发在途/合并窗内的失败只计一次；
// - 连续达到阈值则开启 60s 快速降级窗。
func (s *communityDragonFastFailState) observeAttempt(epoch uint64, reqKey any, err error) (entered bool, failures int) {
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.consecutiveFailures = 0
		s.degradedUntil = time.Time{}
		s.lastFailureAt = time.Time{}
		s.countedRequestKeys = nil
		s.lastCountedEpoch = 0
		s.epoch++
		if s.epoch == 0 {
			s.epoch = 1
		}
		return false, 0
	}
	if !isCommunityDragonFastFailError(err) {
		return false, s.consecutiveFailures
	}
	// R343 P11-2：已处于降级窗口内时不再累加或续期 degradedUntil。
	if !s.degradedUntil.IsZero() {
		if now.Before(s.degradedUntil) {
			return false, s.consecutiveFailures
		}
		// 上一个降级窗口已自然过期，清空旧周期状态后重新计数。
		s.consecutiveFailures = 0
		s.degradedUntil = time.Time{}
		s.lastFailureAt = time.Time{}
		s.countedRequestKeys = nil
	}
	// 同一请求（含多候选扇出与重试）只计一次失败。
	if reqKey != nil && s.countedRequestKeys != nil {
		if _, seen := s.countedRequestKeys[reqKey]; seen {
			return false, s.consecutiveFailures
		}
	}
	// 同一批并发在途尝试只计一次失败。
	if epoch > 0 && epoch <= s.lastCountedEpoch {
		return false, s.consecutiveFailures
	}
	// 同一并发波次合并防抖窗内只计一次失败。
	if !s.lastFailureAt.IsZero() && now.Sub(s.lastFailureAt) < cdragonFastFailCoalesceWindow {
		return false, s.consecutiveFailures
	}

	s.consecutiveFailures++
	s.lastFailureAt = now
	if epoch > 0 {
		s.lastCountedEpoch = epoch
		if s.epoch <= epoch {
			s.epoch = epoch + 1
		}
	} else {
		if s.epoch == 0 {
			s.epoch = 1
		}
		s.lastCountedEpoch = s.epoch
		s.epoch++
	}
	if reqKey != nil {
		if s.countedRequestKeys == nil || len(s.countedRequestKeys) >= 64 {
			s.countedRequestKeys = make(map[any]struct{}, 8)
		}
		s.countedRequestKeys[reqKey] = struct{}{}
	}
	failures = s.consecutiveFailures
	if failures >= cdragonFastFailThreshold {
		s.degradedUntil = now.Add(cdragonFastFailWindow)
		return true, failures
	}
	return false, failures
}

// communityDragonPathHasDataDragonFallback 零网络开销地判断该 CDragon 路径是否具备 DataDragon 精确映射候选。
func communityDragonPathHasDataDragonFallback(requestPath string) bool {
	var relative string
	for _, prefix := range []string{"/latest/plugins/rcp-be-lol-game-data/global/default/", "/latest/game/assets/", "/lol-game-data/assets/"} {
		if value, ok := strings.CutPrefix(requestPath, prefix); ok {
			relative = value
			break
		}
	}
	if relative == "" {
		return false
	}
	championIcon := strings.HasPrefix(relative, "v1/champion-icons/") && strings.HasSuffix(relative, ".png")
	profileIcon := strings.HasPrefix(relative, "v1/profile-icons/") && strings.HasSuffix(relative, ".jpg")
	itemIcon := (strings.HasPrefix(relative, "items/") || strings.HasPrefix(relative, "v1/items/")) && strings.HasSuffix(relative, ".png")
	return championIcon || profileIcon || itemIcon
}

// communityDragonAttemptContextForPath 仅在处于快速降级窗且该图片确实存在备用源时，
// 才将单次 CommunityDragon 尝试超时收敛到 1.2s；没有备用源的图片保持原超时（R343 P11-2）。
func (a *app) communityDragonAttemptContextForPath(ctx context.Context, requestPath string, hasFallback bool) (context.Context, context.CancelFunc, bool) {
	if a == nil || !a.cdragonFastFail.isDegraded() {
		return ctx, func() {}, false
	}
	if !hasFallback && !communityDragonPathHasDataDragonFallback(requestPath) {
		return ctx, func() {}, false
	}
	attemptCtx, cancel := context.WithTimeout(ctx, cdragonFastFailTimeout)
	return attemptCtx, cancel, true
}

// communityDragonAttemptContext 供 serveCommunityDragonImage 等外层无备用源路径调用：
// 有 DataDragon 备用源的路径已在外层快速回退，进入本函数的图片无备用源，保持原超时不缩到 1.2s（R343 P11-2）。
func (a *app) communityDragonAttemptContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	return ctx, func() {}, false
}

// recordCommunityDragonFastFailAttempt 记录带并发批次与请求作用域的真实出网结果，首次进入降级窗时落脱敏诊断日志。
func (a *app) recordCommunityDragonFastFailAttempt(epoch uint64, ctx context.Context, err error) {
	if a == nil {
		return
	}
	if entered, failures := a.cdragonFastFail.observeAttempt(epoch, communityDragonRequestKey(ctx), err); entered {
		a.recordDiagnostic(map[string]any{
			"event":                "cdragon_fast_fail",
			"host":                 communityDragonHost,
			"consecutive_failures": failures,
			"window_seconds":       int(cdragonFastFailWindow / time.Second),
			"timeout_ms":           int(cdragonFastFailTimeout / time.Millisecond),
		})
	}
}

// recordCommunityDragonFastFailResult 记录一次真实出网结果，并在首次进入降级窗口时落一条脱敏诊断日志。
func (a *app) recordCommunityDragonFastFailResult(err error) {
	a.recordCommunityDragonFastFailAttempt(0, nil, err)
}

// hasCachedCommunityDragonAsset 只读检查指定 CDragon 路径是否已命中本地内存或磁盘缓存，
// 供外层回退链路区分本地命中与真实出网，避免缓存命中误清零熔断计数。
func (a *app) hasCachedCommunityDragonAsset(remotePath string) bool {
	if a == nil {
		return false
	}
	a.assetCacheMu.RLock()
	_, inMemory := a.assetCache["cdragon:"+remotePath]
	a.assetCacheMu.RUnlock()
	if inMemory {
		return true
	}
	if a.champions != nil && a.champions.communityImageCache != nil {
		key := championCacheKey(communityDragonHost, remotePath, "", championImageAccept)
		if _, ok := a.champions.communityImageCache.lookupReady(key); ok {
			return true
		}
	}
	return false
}

// largeRemoteArtworkMarkers 标记体积远大于图标的原画与加载图路径。
var largeRemoteArtworkMarkers = []string{"splash", "centered", "loadscreen", "loading/", "/skin/big", "skinanimation"}

func remoteImageBudget(requestPath string) time.Duration {
	lower := strings.ToLower(requestPath)
	for _, marker := range largeRemoteArtworkMarkers {
		if strings.Contains(lower, marker) {
			return publicImageTimeout
		}
	}
	return publicRemoteImageTimeout
}

const championImageAccept = "image/avif,image/webp,image/png,image/jpeg,image/*;q=0.8"

func newPublicBinaryCache(store *localStore, directory string, entries int, bytes int64) *championDataCache {
	c := newChampionDataCache(nil)
	c.strictDisk, c.diskMaxEntries, c.diskMaxBytes = true, entries, bytes
	if store != nil {
		c.dir = filepath.Join(store.root, directory)
		if err := os.MkdirAll(c.dir, 0o700); err != nil {
			c.migrationErr = err
		} else if info, err := os.Lstat(c.dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			c.migrationErr = errors.New("untrusted binary cache directory")
			c.dir = ""
		}
	}
	return c
}

type assetCacheObservationKey struct{}
type assetCacheObservation struct{ state string }

func recordAssetCacheState(ctx context.Context, state string) {
	if observation, _ := ctx.Value(assetCacheObservationKey{}).(*assetCacheObservation); observation != nil {
		observation.state = state
	}
}

func (a *app) loadChampionRemoteAsset(ctx context.Context, p *championProvider, source, host, path string) ([]byte, error) {
	if source == "aramkit" {
		return p.aramkitClient().immutable(ctx, strings.TrimPrefix(path, "/"))
	}
	started := time.Now()
	observation := &assetCacheObservation{state: "memory"}
	ctx = context.WithValue(ctx, assetCacheObservationKey{}, observation)
	data, err := a.loadAssetFromHost(ctx, host, "champion-asset:"+source+":"+host+":"+path, championImageMax, 5*time.Second, func(ctx context.Context) ([]byte, error) {
		observation.state = "miss"
		if host == communityDragonHost {
			// R341 P1-4 & R343 P11-2：处于 60s 快速降级窗时，仅对具备 DataDragon 备用源的路径快切；
			// 没有备用源的图片保持原超时（不缩到 1.2s），同时绑定并发批次与请求作用域实现同批/同请求去重计数。
			hasFallback := communityDragonPathHasDataDragonFallback(path)
			if a.cdragonFastFail.isDegraded() && hasFallback {
				observation.state = "cdragon-degraded"
				return nil, errCachedAssetFailure
			}
			epoch := a.cdragonFastFail.beginAttempt()
			attemptCtx, cancel, _ := a.communityDragonAttemptContextForPath(ctx, path, hasFallback)
			defer cancel()
			fetched, fetchErr := p.fetch(attemptCtx, host, path, nil, championImageMax, championImageAccept)
			a.recordCommunityDragonFastFailAttempt(epoch, ctx, fetchErr)
			return fetched, fetchErr
		}
		return p.fetch(ctx, host, path, nil, championImageMax, championImageAccept)
	})
	if err != nil && observation.state == "memory" {
		observation.state = "negative"
	}
	p.observeAssetFetch(host, observation.state, time.Since(started), err)
	return data, err
}

type assetFetchWindow struct {
	durations       []int64
	hits            map[string]int
	count, failures int
}
type assetFetchStats struct {
	mu      sync.Mutex
	windows map[string]*assetFetchWindow
	timer   *time.Timer
}

// At most 512 latency samples per host/window; counts remain exact even during
// image-heavy scrolling. Export flushes the window, including a lone request.
func (p *championProvider) observeAssetFetch(host, state string, elapsed time.Duration, err error) {
	if p.diag == nil || isCancellation(err) {
		return
	}
	s := &p.assetStats
	s.mu.Lock()
	if s.windows == nil {
		s.windows = make(map[string]*assetFetchWindow)
	}
	w := s.windows[host]
	if w == nil {
		w = &assetFetchWindow{hits: make(map[string]int)}
		s.windows[host] = w
	}
	w.count++
	w.hits[state]++
	if err != nil {
		w.failures++
	}
	if len(w.durations) < 512 {
		w.durations = append(w.durations, elapsed.Microseconds())
	}
	if s.timer == nil {
		s.timer = time.AfterFunc(10*time.Second, p.flushAssetFetch)
	}
	s.mu.Unlock()
}

func (p *championProvider) flushAssetFetch() {
	s := &p.assetStats
	s.mu.Lock()
	windows := s.windows
	s.windows = nil
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()
	for host, w := range windows {
		sort.Slice(w.durations, func(i, j int) bool { return w.durations[i] < w.durations[j] })
		p.diag(map[string]any{"event": "asset_fetch", "host": host, "requests": w.count,
			"cache": w.hits, "hit_rate": float64(w.hits["memory"]+w.hits["disk"]+w.hits["shared"]) / float64(w.count),
			"p50_ms": float64(w.durations[(len(w.durations)-1)*50/100]) / 1000,
			"p90_ms": float64(w.durations[(len(w.durations)-1)*90/100]) / 1000, "failures": w.failures})
	}
}

type imageWarmState struct {
	mu         sync.Mutex
	started    bool
	cancel     context.CancelFunc
	timer      *time.Timer
	generation uint64
	complete   bool
}

// Foreground requests cancel an active prefetch and restart the idle delay.
// Prefetches use exactly the same final versioned URL/cache as visible icons.
func (a *app) scheduleItemIconWarmup(enable bool) {
	p := a.champions
	if p == nil || p.imageCache == nil || p.imageCache.dir == "" || os.Getenv("DEEP_LEGENDS_ITEM_PREWARM") == "0" {
		return
	}
	w := &p.imageWarm
	w.mu.Lock()
	defer w.mu.Unlock()
	w.started = w.started || enable
	if !w.started || w.complete {
		return
	}
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.generation++
	generation := w.generation
	w.timer = time.AfterFunc(3*time.Second, func() {
		w.mu.Lock()
		if generation != w.generation {
			w.mu.Unlock()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		w.cancel = cancel
		w.mu.Unlock()
		err := a.warmRankedItemIcons(ctx)
		w.mu.Lock()
		if generation == w.generation {
			w.cancel = nil
			w.complete = err == nil
		}
		w.mu.Unlock()
		cancel()
	})
}

func rankedItemWarmPaths(descriptions map[string]championAssetDescription, scores map[int]int) []string {
	ids := make([]int, 0, len(scores))
	for id := range scores {
		if descriptions["item/"+strconv.Itoa(id)+".png"].Path != "" {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		if scores[ids[i]] == scores[ids[j]] {
			return ids[i] < ids[j]
		}
		return scores[ids[i]] > scores[ids[j]]
	})
	paths := make([]string, 0, min(120, len(ids)))
	for _, id := range ids[:min(120, len(ids))] {
		paths = append(paths, descriptions["item/"+strconv.Itoa(id)+".png"].Path)
	}
	return paths
}

func (a *app) warmRankedItemIcons(ctx context.Context) error {
	p := a.champions
	// 后台热门装备图标预热标记为 backgroundWarm，避免冷启动超时污染 Data Dragon 全局冷却表。
	descriptions, err := p.loadStaticDescriptions(withDDragonBackgroundWarm(ctx))
	if err != nil {
		return err
	}
	ranking, err := p.loadRanked(ctx, "emerald_plus", "all")
	if err != nil {
		return err
	}
	sort.SliceStable(ranking.Rows, func(i, j int) bool { return ranking.Rows[i].Play > ranking.Rows[j].Play })
	// A bounded sample of the twenty most played ranked champions. Sum observed
	// item appearances (not arbitrary item IDs); no whole-roster build crawl.
	scores := map[int]int{}
	var mu sync.Mutex
	var wait sync.WaitGroup
	slots := make(chan struct{}, 6)
	for _, row := range ranking.Rows[:min(20, len(ranking.Rows))] {
		if ctx.Err() != nil {
			break
		}
		wait.Add(1)
		go func(row championRankingRow) {
			defer a.recoverPanic("champion_images.warmRankedItemIcons.1")

			defer wait.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			_, path, query, err := opggDetailRequest("ranked", row.ChampionID, row.Position, "emerald_plus")
			if err != nil {
				return
			}
			data, err := p.fetch(ctx, opggChampionHost, path, query, championJSONMax, "application/json")
			if err != nil {
				return
			}
			var detail opggStructuredDetail
			if json.Unmarshal(data, &detail) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, rows := range [][]opggMetric{detail.Data.StarterItems, detail.Data.Boots, detail.Data.CoreItems} {
				for _, metric := range rows {
					for _, id := range metric.IDs {
						scores[id] += metric.Play
					}
				}
			}
		}(row)
	}
	wait.Wait()
	for _, path := range rankedItemWarmPaths(descriptions, scores) {
		if ctx.Err() != nil {
			break
		}
		wait.Add(1)
		go func(path string) {
			defer a.recoverPanic("champion_images.warmRankedItemIcons.2")

			defer wait.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			_, _ = a.loadChampionRemoteAsset(ctx, p, "ddragon", dataDragonHost, path)
		}(path)
	}
	wait.Wait()
	return ctx.Err()
}
