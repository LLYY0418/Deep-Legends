package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const updateChunkBytes int64 = 2 << 20

// updatePartMeta 记录分片级持久化断点续传元数据，与 .part 文件配套原子落盘。
type updatePartMeta struct {
	TargetVersion   string `json:"targetVersion,omitempty"`
	AssetName       string `json:"assetName"`
	Size            int64  `json:"size"`
	SHA256          string `json:"sha256"`
	ChunkBytes      int64  `json:"chunkBytes"`
	CompletedChunks []bool `json:"completedChunks"`
}

func updatePartMetaPath(part string) string {
	return part + ".meta"
}

func removeUpdatePartFiles(part string) {
	_ = os.Remove(part)
	_ = os.Remove(updatePartMetaPath(part))
}

func updatePartChunkCount(size, chunkBytes int64) int {
	if size <= 0 || chunkBytes <= 0 {
		return 0
	}
	return int((size + chunkBytes - 1) / chunkBytes)
}

func loadUpdatePartMeta(part string, asset updateAsset, targetVersion string, chunkBytes int64) (*updatePartMeta, bool) {
	info, err := os.Stat(part)
	if err != nil || !info.Mode().IsRegular() || info.Size() != asset.Size {
		return nil, false
	}
	raw, err := os.ReadFile(updatePartMetaPath(part))
	if err != nil {
		return nil, false
	}
	var meta updatePartMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, false
	}
	wantChunks := updatePartChunkCount(asset.Size, chunkBytes)
	if meta.AssetName != asset.Name ||
		meta.Size != asset.Size ||
		!strings.EqualFold(meta.SHA256, asset.SHA256) ||
		meta.ChunkBytes != chunkBytes ||
		len(meta.CompletedChunks) != wantChunks {
		return nil, false
	}
	if targetVersion != "" && meta.TargetVersion != "" && meta.TargetVersion != targetVersion {
		return nil, false
	}
	return &meta, true
}

func saveUpdatePartMeta(part string, meta updatePartMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return atomicWriteFile(updatePartMetaPath(part), raw, 0o600)
}

// updatePartContiguousPrefix 计算 .part.meta 头部连续已完成分片的前缀偏移量，
// 供单流回退发起精确 Range 续传；若元数据文件不存在则返回 hasMeta=false 走原有单流逻辑。
func updatePartContiguousPrefix(part string, asset updateAsset, targetVersion string) (offset int64, meta *updatePartMeta, hasMeta bool) {
	if _, err := os.Stat(updatePartMetaPath(part)); err != nil {
		return 0, nil, false
	}
	loaded, ok := loadUpdatePartMeta(part, asset, targetVersion, updateChunkBytes)
	if !ok {
		return 0, nil, true
	}
	var contiguous int64
	for _, done := range loaded.CompletedChunks {
		if !done {
			break
		}
		contiguous++
	}
	return min(asset.Size, contiguous*loaded.ChunkBytes), loaded, true
}

func (u *updateManager) targetVersionForAsset(asset updateAsset) string {
	if u == nil {
		return ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.manifest != nil && u.manifest.Asset.Name == asset.Name {
		return u.manifest.Version
	}
	return ""
}

type updateChunk struct {
	index         int
	position, end int64 // high water mark shared by all copies; never counts a byte twice
	done, stolen  bool
	migrations    int // 主动调度迁移次数（2s 断流、持续慢速、尾块抢占）
	hardErrors    int // 真实网络或协议错误次数
	flights       map[*updateFlight]bool
}
type updateFlight struct {
	chunk           *updateChunk
	source          *updateRoute
	position, bytes int64
	started         time.Time
	lastProgress    time.Time
	stalled         bool
	window          updateSpeedWindow
	speed           float64
	slowSince       time.Time
	cancel          context.CancelFunc
	slow            bool
}
type updateRoute struct {
	prefix                  string
	initial, speed          float64
	demotedUntil, lastProbe time.Time
	demoteStreak            int // 连续降级次数，用于 30s -> 90s -> 15m 指数退避封禁
	lastProgress, lastStall time.Time
	bytes                   int64
	connectionTime          time.Duration
	connections, active     int
	sideProbing, sideProbed bool // 次选镜像后台单飞 128 KiB 旁路测速状态
}
type updateScheduler struct {
	mu                                   sync.Mutex
	metaMu                               sync.Mutex // 序列化 .part.meta 落盘，不在持有 mu 时做磁盘 IO
	sideProbes                           sync.WaitGroup
	manager                              *updateManager
	race                                 *updateSourceRace
	ctx                                  context.Context
	clock                                func() time.Time
	asset                                updateAsset
	targetVersion                        string
	partPath                             string
	file                                 *os.File
	chunks                               []*updateChunk
	routes                               []*updateRoute
	received                             int64
	resumedBytes                         int64 // 启动复用已完成分片的基线字节，不计入实时滑窗速率
	finished                             int
	started                              time.Time
	progress                             updateSpeedWindow
	demotions, steals, aborted, switches int
	failure                              error
	lastProgress                         time.Time
	maxProgressGap                       time.Duration
	stalledAborts                        int
}

func (r *updateRoute) effectiveSpeed() float64 {
	if r.speed > 0 {
		return r.speed
	}
	return r.initial
}

func (s *updateScheduler) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// demoteRouteLocked 记录连续降级并按指数退避隔离线路（30s -> 90s -> 15m）。
func (s *updateScheduler) demoteRouteLocked(r *updateRoute, now time.Time) time.Duration {
	r.demoteStreak++
	backoff := updateDemoteBackoff(r.demoteStreak)
	r.demotedUntil = now.Add(backoff)
	r.lastProbe = now
	return backoff
}

// bestHealthy 仅在当前未被隔离的健康线路中挑选有效速率最高者。
func (s *updateScheduler) bestHealthy(now time.Time, except *updateRoute) *updateRoute {
	var best *updateRoute
	var score float64
	for _, r := range s.routes {
		if r == except || now.Before(r.demotedUntil) {
			continue
		}
		speed := r.effectiveSpeed()
		if speed <= 0 {
			speed = 1 << 20
		}
		if best == nil || speed > score {
			best, score = r, speed
		}
	}
	return best
}

// All shared accounting and route choices are protected by mu. Each request
// writes a contiguous Range; duplicate tail requests only advance its high water.
func (s *updateScheduler) best(now time.Time, except *updateRoute) *updateRoute {
	if best := s.bestHealthy(now, except); best != nil {
		return best
	}
	// 仅当所有其他线路均处于隔离/失败时，临时挑选历史累计成功字节最多的一条恢复试探。
	var fallback *updateRoute
	for _, r := range s.routes {
		if r == except {
			continue
		}
		if fallback == nil ||
			r.bytes > fallback.bytes ||
			(r.bytes == fallback.bytes && r.demoteStreak < fallback.demoteStreak) ||
			(r.bytes == fallback.bytes && r.demoteStreak == fallback.demoteStreak && r.effectiveSpeed() > fallback.effectiveSpeed()) {
			fallback = r
		}
	}
	return fallback
}

// launchSideProbe 对未完成初始探测的次选镜像发起单飞 128 KiB 旁路测速，
// 不占用 4 个主下载协程，也不锁正式分片；测出高速后自动纳入主力池。
func (s *updateScheduler) launchSideProbe(route *updateRoute) {
	if s.ctx == nil || s.manager == nil || s.manager.client == nil || s.asset.Size <= 0 {
		s.mu.Lock()
		route.sideProbing = false
		s.mu.Unlock()
		return
	}
	s.sideProbes.Add(1)
	goSafe("update-side-probe", func() {
		defer s.sideProbes.Done()
		if s.manager.pausedForGame() || s.ctx.Err() != nil {
			s.mu.Lock()
			route.sideProbing = false
			s.mu.Unlock()
			return
		}
		probeLimit := min(s.asset.Size, updateSideProbeBytes)
		probeCtx, stop := context.WithTimeout(s.ctx, updateSideProbeTimeout)
		defer stop()
		started := time.Now()
		var count int64
		var ok bool
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, route.prefix+s.asset.URL, nil)
		if err == nil {
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", probeLimit-1))
			req.Header.Set("Accept-Encoding", "identity")
			resp, doErr := s.manager.client.Do(req)
			if doErr == nil {
				if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
					count, err = io.Copy(io.Discard, io.LimitReader(updateContextReader{probeCtx, resp.Body}, probeLimit))
					ok = err == nil && count >= probeLimit
				}
				resp.Body.Close()
			}
		}
		duration := time.Since(started)
		speed := float64(count) / max(.001, duration.Seconds())
		s.mu.Lock()
		route.sideProbing = false
		if s.ctx.Err() == nil {
			route.sideProbed = true
			if count > 0 {
				route.initial = speed
			} else if route.initial == 0 {
				// 旁路测速失败时置为极低哨兵值，标记已探测并防止其抢占主力分片。
				route.initial = 1
			}
		}
		s.mu.Unlock()
		s.manager.recordUpdateCheck(map[string]any{
			"event":       "update_download_side_probe",
			"source":      updateDiagnosticMirrorPrefix(route.prefix),
			"bytes":       count,
			"duration_ms": duration.Milliseconds(),
			"speed_kbps":  speed / 1024,
			"ok":          ok,
		})
	})
}

func (s *updateScheduler) persistPartMeta() {
	if s.partPath == "" || s.asset.Size <= 0 || len(s.chunks) == 0 {
		return
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.mu.Lock()
	completed := make([]bool, len(s.chunks))
	for i, c := range s.chunks {
		completed[i] = c.done
	}
	meta := updatePartMeta{
		TargetVersion:   s.targetVersion,
		AssetName:       s.asset.Name,
		Size:            s.asset.Size,
		SHA256:          s.asset.SHA256,
		ChunkBytes:      updateChunkBytes,
		CompletedChunks: completed,
	}
	s.mu.Unlock()
	_ = saveUpdatePartMeta(s.partPath, meta)
}

func (s *updateScheduler) claim(ctx context.Context) (*updateFlight, context.Context) {
	var sideProbeTargets []*updateRoute
	s.mu.Lock()
	now := s.now()
	if s.finished == len(s.chunks) || s.failure != nil || ctx.Err() != nil {
		s.mu.Unlock()
		return nil, nil
	}
	var chunk *updateChunk
	for _, c := range s.chunks {
		if !c.done && len(c.flights) == 0 {
			chunk = c
			break
		}
	}
	raceInFlight := map[string]bool{}
	if s.race != nil {
		s.race.mu.Lock()
		for _, r := range s.routes {
			if measured := s.race.results[r.prefix].speed; measured > 0 {
				r.initial = measured
			}
			if s.race.inFlight[r.prefix] {
				raceInFlight[r.prefix] = true
			}
		}
		s.race.mu.Unlock()
	}
	// 判断是否已有至少一条未隔离的高速线路（>= 256 KiB/s）。
	var fastestHealthySpeed float64
	for _, r := range s.routes {
		if now.Before(r.demotedUntil) {
			continue
		}
		if sp := r.effectiveSpeed(); sp >= updateFastRouteSpeed && sp > fastestHealthySpeed {
			fastestHealthySpeed = sp
		}
	}
	hasFastRoute := fastestHealthySpeed >= updateFastRouteSpeed

	// 挑选主力高速线路：仅在未隔离、>= 256 KiB/s 且 >= 最快线 25% 的线路中按单连接边际吞吐均衡分配。
	pickFastRoute := func(except *updateRoute) *updateRoute {
		var chosen *updateRoute
		var bestScore float64
		floorSpeed := max(updateFastRouteSpeed, fastestHealthySpeed*.25)
		for _, r := range s.routes {
			if r == except || now.Before(r.demotedUntil) {
				continue
			}
			sp := r.effectiveSpeed()
			if sp < floorSpeed {
				continue
			}
			score := sp / float64(r.active+1)
			if chosen == nil || score > bestScore {
				chosen, bestScore = r, score
			}
		}
		return chosen
	}

	var source *updateRoute
	if hasFastRoute {
		source = pickFastRoute(nil)
	}
	if source == nil {
		source = s.best(now, nil)
	}
	if source == nil {
		s.failure = errors.New("no download source")
		s.mu.Unlock()
		return nil, nil
	}
	if chunk == nil {
		// Spare capacity races the slowest remaining tail on the fastest route.
		var slowest *updateFlight
		for _, c := range s.chunks {
			if c.done || c.stolen || len(c.flights) != 1 {
				continue
			}
			for f := range c.flights {
				if now.Sub(f.started) < 250*time.Millisecond {
					continue
				}
				if slowest == nil || f.speed < slowest.speed {
					slowest = f
				}
			}
		}
		if slowest == nil {
			s.mu.Unlock()
			return nil, nil
		}
		chunk = slowest.chunk
		if hasFastRoute {
			if alt := pickFastRoute(slowest.source); alt != nil {
				source = alt
			} else if bestFast := pickFastRoute(nil); bestFast != nil {
				source = bestFast
			}
		} else if source == slowest.source && source.speed == 0 {
			if alternate := s.bestHealthy(now, slowest.source); alternate != nil && alternate.initial >= source.initial {
				source = alternate
			}
		}
		chunk.stolen = true
		chunk.migrations++
		s.steals++
		s.manager.recordUpdateCheck(map[string]any{"event": "update_download_chunk_stolen", "segment": chunk.index, "source": updateDiagnosticMirrorPrefix(source.prefix), "remaining_bytes": chunk.end - chunk.position + 1})
	} else if hasFastRoute {
		// 已有高速主力线时，严禁未探测线路或 <25% 慢线抢占主分片；
		// 未完成初始探测的次选镜像改走后台单飞 128 KiB 旁路测速。
		for _, r := range s.routes {
			if r.initial == 0 && r.speed == 0 && r.connections == 0 && !r.sideProbing && !r.sideProbed && !raceInFlight[r.prefix] && !now.Before(r.demotedUntil) {
				r.sideProbing = true
				sideProbeTargets = append(sideProbeTargets, r)
			}
		}
	} else {
		// 当 race.results 全为空或尚无高速线路时，保持兼容分配：给未隔离且未建连的线路首轮机会。
		for _, r := range s.routes {
			if r.connections == 0 && !now.Before(r.demotedUntil) {
				source = r
				break
			}
		}
	}
	if len(chunk.flights) == 0 {
		hardErrorLimit := max(8, len(s.routes)*3)
		if chunk.hardErrors >= hardErrorLimit {
			s.failure = errors.New("download chunk retry budget exhausted")
			s.mu.Unlock()
			return nil, nil
		}
		if chunk.migrations >= updateChunkMigrationCap {
			s.failure = errors.New("download chunk migration limit exhausted")
			s.mu.Unlock()
			return nil, nil
		}
		if now.Sub(s.lastProgress) >= updateRouteStallProgress && chunk.migrations >= hardErrorLimit {
			s.failure = errors.New("download chunk retry budget exhausted")
			s.mu.Unlock()
			return nil, nil
		}
	}
	source.connections++
	source.active++
	attemptCtx, cancel := context.WithCancel(ctx)
	f := &updateFlight{chunk: chunk, source: source, position: chunk.position, started: now, lastProgress: now, cancel: cancel}
	f.window.speed(now, 0)
	chunk.flights[f] = true
	s.mu.Unlock()
	for _, target := range sideProbeTargets {
		s.launchSideProbe(target)
	}
	return f, attemptCtx
}
func (s *updateScheduler) add(f *updateFlight, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	f.lastProgress = now
	f.source.lastProgress = now
	f.bytes += n
	f.position += n
	f.source.bytes += n
	if f.position > f.chunk.position {
		if gap := now.Sub(s.lastProgress); gap > s.maxProgressGap {
			s.maxProgressGap = gap
		}
		s.lastProgress = now
		s.received += f.position - f.chunk.position
		f.chunk.position = f.position
	}
}
func (s *updateScheduler) finish(f *updateFlight, err error) {
	chunkCompleted := false
	s.mu.Lock()
	now := s.now()
	route, c := f.source, f.chunk
	route.active--
	route.connectionTime += now.Sub(f.started)
	delete(c.flights, f)
	if !c.done && f.position > c.end {
		c.done = true
		s.finished++
		chunkCompleted = true
		for other := range c.flights {
			other.cancel()
		}
	}
	if errors.Is(err, errUpdateGamePaused) {
		s.mu.Unlock()
		if chunkCompleted {
			s.persistPartMeta()
		}
		return
	}
	if err == nil && now.Sub(f.started) > 0 {
		speed := float64(f.bytes) / now.Sub(f.started).Seconds()
		if route.speed == 0 {
			route.speed = speed
		} else {
			route.speed = .5*route.speed + .5*speed
		}
		// 仅当成功稳定传满 >= 512 KiB 且速率 >= 150 KiB/s 才清零连续降级次数并允许恢复。
		if f.bytes >= updateDemoteResetMinBytes && speed >= updateDemoteResetMinSpeed {
			route.demoteStreak = 0
			if !route.demotedUntil.IsZero() {
				best := s.bestHealthy(now, route)
				bestSpeed := route.speed
				if best != nil && best.effectiveSpeed() > 0 {
					bestSpeed = best.effectiveSpeed()
				}
				if route.speed >= 300<<10 || route.speed >= bestSpeed*.5 {
					route.demotedUntil = time.Time{}
					s.manager.recordUpdateCheck(map[string]any{"event": "update_download_source_restored", "source": updateDiagnosticMirrorPrefix(route.prefix), "reason": "reevaluated", "kbps": route.speed / 1024, "best_kbps": bestSpeed / 1024})
				}
			}
		}
	}
	if !c.done {
		if f.stalled || f.slow {
			// 主动调度迁移（2s 断流切线 / 持续慢速切走）计入 migrations，与真实错误预算解耦。
			c.migrations++
		} else if err != nil && ctxErrorFree(err) {
			// 真实网络/协议错误计入 hardErrors，并对线路执行指数退避封禁。
			c.hardErrors++
			backoff := s.demoteRouteLocked(route, now)
			s.switches++
			s.manager.recordUpdateCheck(map[string]any{"event": "update_download_source_demoted", "source": updateDiagnosticMirrorPrefix(route.prefix), "reason": "error", "demote_streak": route.demoteStreak, "backoff_sec": int(backoff.Seconds())})
		} else if err == nil && f.bytes == 0 {
			c.hardErrors++
		}
	}
	s.manager.recordUpdateCheck(map[string]any{"event": "update_download_segment", "segment": c.index, "source": updateDiagnosticMirrorPrefix(route.prefix), "chunk_bytes": f.bytes, "chunk_ms": now.Sub(f.started).Milliseconds(), "chunk_kbps": float64(f.bytes) / math.Max(.001, now.Sub(f.started).Seconds()) / 1024, "switches": s.switches, "predownload": s.manager.predownloadActive()})
	s.mu.Unlock()
	if chunkCompleted {
		s.persistPartMeta()
	}
}
func ctxErrorFree(err error) bool { return !errors.Is(err, context.Canceled) }
func (s *updateScheduler) tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gap := now.Sub(s.lastProgress); gap > s.maxProgressGap {
		s.maxProgressGap = gap
	}
	// A silent connection can migrate without waiting for its five-second rate.
	// A first stall only replaces the connection; a repeated source stall quarantines it.
	for _, c := range s.chunks {
		if c.done {
			continue
		}
		for f := range c.flights {
			if f.stalled || f.slow || now.Sub(f.lastProgress) < 2*time.Second {
				continue
			}
			otherProgress := len(s.routes) == 1
			for _, other := range s.chunks {
				for g := range other.flights {
					if g != f && g.lastProgress.After(f.lastProgress) && now.Sub(g.lastProgress) <= 2*time.Second {
						otherProgress = true
					}
				}
			}
			for _, route := range s.routes {
				if route.lastProgress.After(f.lastProgress) && now.Sub(route.lastProgress) <= 2*time.Second {
					otherProgress = true
				}
			}
			if !otherProgress {
				continue
			}
			f.stalled = true
			s.stalledAborts++
			s.switches++
			if !f.source.lastStall.IsZero() && now.Sub(f.source.lastStall) <= 30*time.Second {
				backoff := s.demoteRouteLocked(f.source, now)
				s.demotions++
				s.manager.recordUpdateCheck(map[string]any{"event": "update_download_source_demoted", "source": updateDiagnosticMirrorPrefix(f.source.prefix), "reason": "stalled", "demote_streak": f.source.demoteStreak, "backoff_sec": int(backoff.Seconds())})
			}
			f.source.lastStall = now
			f.cancel()
		}
	}
	// Update every active connection's five-second rate, including idle periods.
	for _, c := range s.chunks {
		for f := range c.flights {
			f.speed = f.window.speed(now, f.bytes)
		}
	}
	for _, r := range s.routes {
		var total float64
		var count int
		for _, c := range s.chunks {
			for f := range c.flights {
				if f.source == r && now.Sub(f.started) >= 250*time.Millisecond {
					total += f.speed
					count++
				}
			}
		}
		if count > 0 {
			r.speed = total / float64(count)
		}
	}
	for _, c := range s.chunks {
		if c.done {
			continue
		}
		for f := range c.flights {
			best := s.bestHealthy(now, f.source)
			if best == nil || f.slow || f.stalled {
				continue
			}
			bestSpeed := best.effectiveSpeed()
			if now.Sub(f.started) >= time.Second && f.speed < 300<<10 && f.speed < bestSpeed*.25 {
				if f.slowSince.IsZero() {
					f.slowSince = now
				}
				if now.Sub(f.slowSince) >= 3*time.Second {
					f.slow = true
					backoff := s.demoteRouteLocked(f.source, now)
					s.demotions++
					s.aborted++
					s.switches++
					s.manager.recordUpdateCheck(map[string]any{"event": "update_download_source_demoted", "source": updateDiagnosticMirrorPrefix(f.source.prefix), "reason": "sustained-low-throughput", "kbps": f.speed / 1024, "best_kbps": bestSpeed / 1024, "demote_streak": f.source.demoteStreak, "backoff_sec": int(backoff.Seconds())})
					f.cancel()
				}
			} else {
				f.slowSince = time.Time{}
			}
		}
	}
	// 实时速度滑窗仅计入本次新收字节，避免历史续传缓存造成瞬时虚高速率。
	speed := s.progress.speed(now, max(int64(0), s.received-s.resumedBytes))
	eta := int64(0)
	if speed >= 1024 && now.Sub(s.started) >= time.Second && s.asset.Size > s.received {
		eta = int64(math.Ceil(float64(s.asset.Size-s.received) / speed))
	}
	s.manager.mu.Lock()
	s.manager.status.Progress = updateProgress{ReceivedBytes: s.received, TotalBytes: s.asset.Size, BytesPerSecond: speed, ETASeconds: eta}
	s.manager.mu.Unlock()
}
func (u *updateManager) downloadSharedChunks(parent context.Context, asset updateAsset, part string, race *updateSourceRace) error {
	_, release, err := u.beginUpdateGameWork(parent)
	if err != nil {
		return err
	}
	targetVersion := u.targetVersionForAsset(asset)
	meta, resumable := loadUpdatePartMeta(part, asset, targetVersion, updateChunkBytes)
	var file *os.File
	if resumable {
		// 元数据与文件尺寸完全匹配时以读写模式复用已有 .part，严禁 O_TRUNC 清空已下分片。
		file, err = os.OpenFile(part, os.O_RDWR, 0600)
		if err != nil {
			resumable = false
		}
	}
	if !resumable {
		_ = os.Remove(updatePartMetaPath(part))
		file, err = os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
		if err == nil {
			err = file.Truncate(asset.Size)
		}
	}
	release()
	if err != nil {
		if file != nil {
			file.Close()
		}
		return err
	}
	defer file.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s := &updateScheduler{
		manager:       u,
		race:          race,
		ctx:           ctx,
		asset:         asset,
		targetVersion: targetVersion,
		partPath:      part,
		file:          file,
		started:       time.Now(),
	}
	s.lastProgress = s.started
	s.progress.speed(s.started, 0)
	for start := int64(0); start < asset.Size; start += updateChunkBytes {
		idx := len(s.chunks)
		end := min(asset.Size-1, start+updateChunkBytes-1)
		c := &updateChunk{index: idx, position: start, end: end, flights: map[*updateFlight]bool{}}
		if resumable && idx < len(meta.CompletedChunks) && meta.CompletedChunks[idx] {
			c.done = true
			c.position = end + 1
			s.finished++
			chunkSize := end - start + 1
			s.received += chunkSize
			s.resumedBytes += chunkSize
		}
		s.chunks = append(s.chunks, c)
	}
	if resumable && s.resumedBytes > 0 {
		u.recordUpdateCheck(map[string]any{
			"event":          "update_download_resumed",
			"resumed_bytes":  s.resumedBytes,
			"resumed_chunks": s.finished,
			"total_chunks":   len(s.chunks),
			"predownload":    u.predownloadActive(),
		})
	} else {
		s.persistPartMeta()
	}
	race.mu.Lock()
	for _, prefix := range race.sources {
		s.routes = append(s.routes, &updateRoute{prefix: prefix, initial: race.results[prefix].speed})
	}
	race.mu.Unlock()
	var workers sync.WaitGroup
	for i := 0; i < 4; i++ {
		workers.Add(1)
		goSafe("update-shared-chunk", func() {
			defer workers.Done()
			for ctx.Err() == nil {
				workCtx, release, waitErr := u.beginUpdateGameWork(ctx)
				if waitErr != nil {
					return
				}
				f, attemptCtx := s.claim(workCtx)
				if f == nil {
					release()
					s.mu.Lock()
					done := s.finished == len(s.chunks) || s.failure != nil
					s.mu.Unlock()
					if done {
						return
					}
					if waitContext(ctx, 50*time.Millisecond) != nil {
						return
					}
					continue
				}
				// 全线隔离兜底试探单次最多拉 512 KiB，其余字节留在共享队列。
				end := f.chunk.end
				s.mu.Lock()
				if !f.source.demotedUntil.IsZero() && s.now().Before(f.source.demotedUntil) {
					end = min(end, f.position+updateDemoteResetMinBytes-1)
				}
				s.mu.Unlock()
				err := u.downloadSegment(attemptCtx, file, asset, f.source.prefix, f.position, end, func(n int64) { s.add(f, n) })
				if err != nil && errors.Is(context.Cause(workCtx), errUpdateGamePaused) {
					err = errUpdateGamePaused
				}
				f.cancel()
				release()
				s.finish(f, err)
			}
		})
	}
	done := make(chan struct{})
	goSafe("update-shared-join", func() { workers.Wait(); close(done) })
	ticks := time.NewTicker(250 * time.Millisecond)
	defer ticks.Stop()
	for {
		select {
		case <-ticks.C:
			if u.pausedForGame() {
				continue
			}
			s.tick(time.Now())
			u.publish()
		case <-done:
			cancel()
			s.sideProbes.Wait()
			// 无论成功、失败还是取消，退出前先将已写分片和位图刷盘，确保断点续传一致性。
			_ = file.Sync()
			s.persistPartMeta()
			if parent.Err() != nil {
				return parent.Err()
			}
			s.tick(time.Now())
			if s.failure != nil {
				return s.failure
			}
			perSource := make([]map[string]any, 0, len(s.routes))
			for _, r := range s.routes {
				perSource = append(perSource, map[string]any{"source": updateDiagnosticMirrorPrefix(r.prefix), "bytes": r.bytes, "avg_kbps": float64(r.bytes) / math.Max(.001, r.connectionTime.Seconds()) / 1024, "connections": r.connections})
			}
			elapsed := time.Since(s.started)
			u.recordUpdateCheck(map[string]any{"event": "update_download_segments_finished", "segments": 4, "chunks": len(s.chunks), "switches": s.switches, "total_ms": elapsed.Milliseconds(), "avg_kbps": float64(max(int64(0), s.received-s.resumedBytes)) / math.Max(.001, elapsed.Seconds()) / 1024, "resumed_bytes": s.resumedBytes, "per_source": perSource, "demotions": s.demotions, "steals": s.steals, "aborted_slow_chunks": s.aborted, "stalled_aborts": s.stalledAborts, "max_progress_gap_ms": s.maxProgressGap.Milliseconds(), "predownload": u.predownloadActive()})
			return u.withUpdateGameWork(parent, func(ctx context.Context) error {
				if err := verifyUpdateFile(ctx, part, asset); err != nil {
					return err
				}
				_ = os.Remove(updatePartMetaPath(part))
				return nil
			})
		}
	}
}
