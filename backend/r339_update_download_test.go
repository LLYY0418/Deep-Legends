package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r339PacedReader 按固定字节速率吐出数据，并在请求取消时立即退出，用于真实并发调度测试。
type r339PacedReader struct {
	ctx        context.Context
	data       []byte
	offset     int
	rate       float64 // B/s
	chunkSize  int
	onFirst    func()
	firstFired bool
}

func (r *r339PacedReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := min(len(p), len(r.data)-r.offset)
	if r.chunkSize > 0 && n > r.chunkSize {
		n = r.chunkSize
	}
	if !r.firstFired {
		r.firstFired = true
		if r.onFirst != nil {
			r.onFirst()
		}
	}
	if r.rate > 0 {
		delay := time.Duration(float64(n) / r.rate * float64(time.Second))
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return 0, r.ctx.Err()
			case <-timer.C:
			}
		}
	}
	copy(p, r.data[r.offset:r.offset+n])
	r.offset += n
	return n, nil
}

func (r *r339PacedReader) Close() error { return nil }

func r339ParseRange(header string, total int64) (start, end int64, ok bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(header, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || s < 0 || s >= total {
		return 0, 0, false
	}
	if parts[1] == "" {
		return s, total - 1, true
	}
	e, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || e < s || e >= total {
		return 0, 0, false
	}
	return s, e, true
}

func r339TestBytes(size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte((i*31 + i/4096) & 0xff)
	}
	return out
}

// TestR339FastScreenAndPrimaryPoolBeatsDeadMirrors 验证 1 条 2MB/s 高速线 + 3 条 1KB/s 死线场景：
// 起步 1 秒内 4 个协程集中跑高速线、总耗时接近纯高速线、死线不抢占正式分片。
func TestR339FastScreenAndPrimaryPoolBeatsDeadMirrors(t *testing.T) {
	data := r339TestBytes(8 << 20) // 8 MiB = 4 个 2 MiB 分片
	asset := r278Asset(data)
	dir := t.TempDir()

	var fastActive atomic.Int32
	var fastMaxActive atomic.Int32
	var fastChunkReqs atomic.Int32
	var deadChunkReqs atomic.Int32

	u := &updateManager{directory: dir}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			return nil, errors.New("missing range")
		}
		length := end - start + 1
		isMainChunk := length > updateRaceProbeBytes
		if r.URL.Host == "fast.test" {
			var body io.ReadCloser
			if isMainChunk {
				fastChunkReqs.Add(1)
				cur := fastActive.Add(1)
				for {
					prev := fastMaxActive.Load()
					if cur <= prev || fastMaxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				// 单个连接限速 ~2 MiB/s，4 协程集中跑高速线总耗时约 ~1.2s~2.5s。
				reader := &r339PacedReader{
					ctx:       r.Context(),
					data:      data[start : end+1],
					rate:      2 << 20,
					chunkSize: 64 << 10,
				}
				body = &r339CloseHookBody{ReadCloser: reader, onClose: func() { fastActive.Add(-1) }}
			} else {
				// 256 KiB 快筛探测以 ~2 MiB/s 返回（约 125ms 读满，落在 350ms 快筛窗内）。
				body = &r339PacedReader{
					ctx:       r.Context(),
					data:      data[start : end+1],
					rate:      2 << 20,
					chunkSize: 32 << 10,
				}
			}
			header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: body}, nil
		}

		// 3 条死线：1 KB/s，且故意秒回首字节验证不会被首字节欺骗。
		if isMainChunk {
			deadChunkReqs.Add(1)
		}
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		body := &r339PacedReader{
			ctx:       r.Context(),
			data:      data[start : end+1],
			rate:      1024,
			chunkSize: 64,
		}
		return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: body}, nil
	})}

	mirrors := []string{
		"https://dead1.test/",
		"https://dead2.test/",
		"https://dead3.test/",
		"https://fast.test/",
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := u.downloadAssetQuick(ctx, asset, mirrors); err != nil {
		t.Fatalf("downloadAssetQuick failed: %v", err)
	}
	elapsed := time.Since(started)

	if elapsed > 4500*time.Millisecond {
		t.Fatalf("高速线下载被死线拖慢: elapsed=%s", elapsed)
	}
	if fastMaxActive.Load() < 4 {
		t.Fatalf("起步 4 个协程未集中跑高速线: max_active=%d", fastMaxActive.Load())
	}
	if fastChunkReqs.Load() < 4 {
		t.Fatalf("高速线正式分片数不足: %d", fastChunkReqs.Load())
	}
	if deadChunkReqs.Load() != 0 {
		t.Fatalf("1KB/s 死线抢占了正式分片: dead_chunk_reqs=%d", deadChunkReqs.Load())
	}
	finalPath := filepath.Join(dir, asset.Name)
	if err := verifyUpdateFile(context.Background(), finalPath, asset); err != nil {
		t.Fatalf("最终文件校验失败: %v", err)
	}
	if _, err := os.Stat(finalPath + ".part"); !os.IsNotExist(err) {
		t.Fatalf("下载完成后残留 .part 文件")
	}
	if _, err := os.Stat(finalPath + ".part.meta"); !os.IsNotExist(err) {
		t.Fatalf("下载完成后残留 .part.meta 文件")
	}
}

type r339CloseHookBody struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (b *r339CloseHookBody) Close() error {
	b.once.Do(b.onClose)
	return b.ReadCloser.Close()
}

// TestR339SideProbeAdmitsSecondaryFastRoute 验证未完成初始探测的次选镜像
// 通过后台单飞 128 KiB 旁路测速进入主力池，而慢线旁路测速后绝不抢主分片。
func TestR339SideProbeAdmitsSecondaryFastRoute(t *testing.T) {
	data := r339TestBytes(12 << 20) // 12 MiB = 6 个分片
	asset := r278Asset(data)
	part := filepath.Join(t.TempDir(), asset.Name+".part")

	var secondarySideProbes atomic.Int32
	var secondaryMainChunks atomic.Int32
	var deadSideProbes atomic.Int32
	var deadMainChunks atomic.Int32

	u := &updateManager{}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			return nil, errors.New("missing range")
		}
		length := end - start + 1
		isSideProbe := start == 0 && length == updateSideProbeBytes
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		switch r.URL.Host {
		case "primary.test":
			body := &r339PacedReader{ctx: r.Context(), data: data[start : end+1], rate: 2 << 20, chunkSize: 64 << 10}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: body}, nil
		case "secondary.test":
			if isSideProbe {
				secondarySideProbes.Add(1)
				return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: io.NopCloser(bytes.NewReader(data[start : end+1]))}, nil
			}
			secondaryMainChunks.Add(1)
			body := &r339PacedReader{ctx: r.Context(), data: data[start : end+1], rate: 8 << 20, chunkSize: 64 << 10}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: body}, nil
		default:
			if isSideProbe {
				deadSideProbes.Add(1)
				// 返回 503 立即暴露为不可用死线
				return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			deadMainChunks.Add(1)
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})}

	// 模拟起步快筛只测出 primary.test（2 MiB/s），secondary.test 与 dead.test 尚未测速。
	race := &updateSourceRace{
		first:   "https://primary.test/",
		sources: []string{"https://primary.test/", "https://secondary.test/", "https://dead.test/"},
		results: map[string]updateSourceProbe{
			"https://primary.test/": {prefix: "https://primary.test/", ok: true, speed: 2 << 20},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := u.downloadSegments(ctx, asset, part, race); err != nil {
		t.Fatalf("downloadSegments failed: %v", err)
	}
	if secondarySideProbes.Load() != 1 {
		t.Fatalf("次选镜像应严格单飞 1 次 128 KiB 旁路测速，实际=%d", secondarySideProbes.Load())
	}
	if secondaryMainChunks.Load() == 0 {
		t.Fatalf("次选高速镜像通过旁路测速后未纳入主力池")
	}
	if deadSideProbes.Load() != 1 {
		t.Fatalf("死线旁路测速应严格单飞 1 次，实际=%d", deadSideProbes.Load())
	}
	if deadMainChunks.Load() != 0 {
		t.Fatalf("死线旁路测速失败后不应分配正式分片，实际=%d", deadMainChunks.Load())
	}
	if err := verifyUpdateFile(context.Background(), part, asset); err != nil {
		t.Fatalf("校验失败: %v", err)
	}
}

// TestR339ExponentialDemoteBackoffAndPermanentBan 验证指数退避（30s -> 90s -> 15m 封禁）、
// 满 3 次降级后不再每 30 秒抢块、demoteStreak 仅在传满 >=512KiB 且 >=150KiB/s 才清零，
// 以及全线隔离时仅挑选历史字节最多的一条恢复试探。
func TestR339ExponentialDemoteBackoffAndPermanentBan(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(base.UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNano.Load()) }
	advance := func(d time.Duration) { nowNano.Add(int64(d)) }

	fast := &updateRoute{prefix: "https://fast.test/", initial: 2 << 20, speed: 2 << 20, bytes: 10 << 20}
	dead := &updateRoute{prefix: "https://dead.test/", initial: 1024, speed: 1024, bytes: 32 << 10}
	mid := &updateRoute{prefix: "https://mid.test/", initial: 512 << 10, speed: 512 << 10, bytes: 4 << 20}

	chunks := []*updateChunk{
		{index: 0, position: 0, end: updateChunkBytes - 1, flights: map[*updateFlight]bool{}},
		{index: 1, position: updateChunkBytes, end: 2*updateChunkBytes - 1, flights: map[*updateFlight]bool{}},
	}
	s := &updateScheduler{
		manager:      &updateManager{},
		clock:        clock,
		asset:        updateAsset{Size: 2 * updateChunkBytes},
		chunks:       chunks,
		routes:       []*updateRoute{dead, fast, mid},
		started:      base,
		lastProgress: base,
	}

	// 第 1 次降级 -> 隔离 30s
	f1 := &updateFlight{chunk: chunks[0], source: dead, started: clock(), cancel: func() {}}
	chunks[0].flights[f1] = true
	dead.active++
	s.finish(f1, errors.New("network reset"))
	if dead.demoteStreak != 1 || dead.demotedUntil.Sub(clock()) != 30*time.Second {
		t.Fatalf("第 1 次降级退避错误: streak=%d backoff=%s", dead.demoteStreak, dead.demotedUntil.Sub(clock()))
	}

	// 推进 25 秒（小于 30s），验证不会像旧逻辑那样在 20 秒抢块
	advance(25 * time.Second)
	s.lastProgress = clock()
	claimed, _ := s.claim(context.Background())
	if claimed == nil || claimed.source == dead {
		t.Fatalf("隔离期内死线被错误分配: %#v", claimed)
	}
	claimed.cancel()
	s.finish(claimed, context.Canceled)

	// 推进到第 31 秒，模拟死线发生第 2 次降级 -> 隔离 90s
	advance(6 * time.Second)
	f2 := &updateFlight{chunk: chunks[0], source: dead, started: clock(), cancel: func() {}}
	chunks[0].flights[f2] = true
	dead.active++
	s.finish(f2, errors.New("connection timeout"))
	if dead.demoteStreak != 2 || dead.demotedUntil.Sub(clock()) != 90*time.Second {
		t.Fatalf("第 2 次降级退避错误: streak=%d backoff=%s", dead.demoteStreak, dead.demotedUntil.Sub(clock()))
	}

	// 验证传满不足 512 KiB（即使速率很高）或速率不足 150 KiB/s 都不能清零 demoteStreak
	advance(1 * time.Second)
	fSmall := &updateFlight{chunk: chunks[0], source: dead, bytes: 256 << 10, started: clock().Add(-500 * time.Millisecond), cancel: func() {}}
	chunks[0].flights[fSmall] = true
	dead.active++
	s.finish(fSmall, nil)
	if dead.demoteStreak != 2 {
		t.Fatalf("不足 512 KiB 不应清零 demoteStreak: got=%d", dead.demoteStreak)
	}

	fSlowOK := &updateFlight{chunk: chunks[0], source: dead, bytes: 512 << 10, started: clock().Add(-10 * time.Second), cancel: func() {}}
	chunks[0].flights[fSlowOK] = true
	dead.active++
	s.finish(fSlowOK, nil)
	if dead.demoteStreak != 2 {
		t.Fatalf("速率低于 150 KiB/s 不应清零 demoteStreak: got=%d", dead.demoteStreak)
	}

	// 第 3 次降级 -> 封禁本轮 15 分钟
	f3 := &updateFlight{chunk: chunks[0], source: dead, started: clock(), cancel: func() {}}
	chunks[0].flights[f3] = true
	dead.active++
	s.finish(f3, errors.New("eof"))
	if dead.demoteStreak != 3 || dead.demotedUntil.Sub(clock()) != 15*time.Minute {
		t.Fatalf("第 3 次降级应封禁 15m: streak=%d backoff=%s", dead.demoteStreak, dead.demotedUntil.Sub(clock()))
	}

	// 之后多次推进 30s / 90s / 5m，死线绝不能再抢块
	for _, step := range []time.Duration{30 * time.Second, 60 * time.Second, 5 * time.Minute} {
		advance(step)
		s.lastProgress = clock()
		fl, _ := s.claim(context.Background())
		if fl == nil {
			t.Fatalf("有健康线时 claim 返回 nil")
		}
		if fl.source == dead {
			t.Fatalf("满 3 次封禁后仍在 %s 抢块", step)
		}
		fl.cancel()
		s.finish(fl, context.Canceled)
	}

	// 当所有线路全部处于隔离时，应仅挑选历史字节最多的一条（fast: 10 MiB）恢复试探
	now := clock()
	fast.demoteStreak = 1
	fast.demotedUntil = now.Add(30 * time.Second)
	mid.demoteStreak = 1
	mid.demotedUntil = now.Add(30 * time.Second)
	s.lastProgress = now
	recovered, _ := s.claim(context.Background())
	if recovered == nil || recovered.source != fast {
		t.Fatalf("全线隔离时未挑选历史字节最多的线路: got=%v", recovered)
	}
	recovered.cancel()

	// 成功稳定传满 >= 512 KiB 且速率 >= 150 KiB/s 后，demoteStreak 清零且解除隔离
	advance(1 * time.Second)
	recovered.bytes = 512 << 10
	s.finish(recovered, nil)
	if fast.demoteStreak != 0 || !fast.demotedUntil.IsZero() {
		t.Fatalf("稳定高速传输后未清零 demoteStreak 或解除隔离: streak=%d until=%v", fast.demoteStreak, fast.demotedUntil)
	}
}

// TestR339MigrationBudgetDecoupledFromHardErrors 验证主动调度迁移与真实错误预算解耦：
// 只要有健康线路在推进总进度，单块多次主动切线迁移不会触发致命失败；真实错误达到上限才失败。
func TestR339MigrationBudgetDecoupledFromHardErrors(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(base.UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNano.Load()) }

	r1 := &updateRoute{prefix: "https://one.test/", initial: 2 << 20}
	r2 := &updateRoute{prefix: "https://two.test/", initial: 2 << 20}
	c := &updateChunk{index: 0, position: 0, end: updateChunkBytes - 1, flights: map[*updateFlight]bool{}}
	s := &updateScheduler{
		manager:      &updateManager{},
		clock:        clock,
		asset:        updateAsset{Size: updateChunkBytes},
		chunks:       []*updateChunk{c},
		routes:       []*updateRoute{r1, r2},
		started:      base,
		lastProgress: base,
	}

	// 连续模拟 20 次主动迁移（远超旧上限 max(4, len(routes)*2)=4），健康线路持续推进进度。
	for i := 0; i < 20; i++ {
		nowNano.Add(int64(time.Second))
		s.lastProgress = clock()
		f, _ := s.claim(context.Background())
		if f == nil {
			t.Fatalf("第 %d 次主动迁移被误判预算耗尽: failure=%v", i+1, s.failure)
		}
		if i%2 == 0 {
			f.stalled = true
		} else {
			f.slow = true
		}
		f.cancel()
		s.finish(f, context.Canceled)
	}
	if c.migrations != 20 || c.hardErrors != 0 {
		t.Fatalf("迁移与错误计数未解耦: migrations=%d hardErrors=%d", c.migrations, c.hardErrors)
	}

	// 真实网络错误上限为 max(8, len(routes)*3)=8，打满后应触发致命失败。
	hardLimit := max(8, len(s.routes)*3)
	for i := 0; i < hardLimit; i++ {
		nowNano.Add(int64(time.Second))
		s.lastProgress = clock()
		f, _ := s.claim(context.Background())
		if f == nil {
			t.Fatalf("第 %d 次真实错误前提前失败: failure=%v", i+1, s.failure)
		}
		f.cancel()
		s.finish(f, errors.New("tcp reset"))
	}
	if c.hardErrors != hardLimit {
		t.Fatalf("hardErrors=%d want %d", c.hardErrors, hardLimit)
	}
	f, _ := s.claim(context.Background())
	if f != nil || s.failure == nil {
		t.Fatalf("达到真实错误上限后未失败: f=%v failure=%v", f, s.failure)
	}
}

// TestR339ChunkCheckpointResumeAfterDisconnect 验证下载到 70% 时全线闪断保留 .part 与 .part.meta，
// 再次调用 downloadAssetQuick 时已完成的 70% 分片 0 重复请求、仅补拉剩余 30%，最终校验通过并清理临时文件。
func TestR339ChunkCheckpointResumeAfterDisconnect(t *testing.T) {
	data := r339TestBytes(20 << 20) // 20 MiB = 10 个 2 MiB 分片
	asset := r278Asset(data)
	dir := t.TempDir()
	part := filepath.Join(dir, asset.Name+".part")
	metaPath := updatePartMetaPath(part)

	var phase atomic.Int32 // 1=第一轮（70%后闪断），2=第二轮（续传剩余30%）
	phase.Store(1)
	var firstRoundChunks atomic.Int32

	var reqMu sync.Mutex
	secondRoundChunks := map[int]int{}

	u := &updateManager{directory: dir}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			if phase.Load() == 1 {
				return nil, errors.New("all connections dropped")
			}
			return r278RangeResponse(r, data)
		}
		length := end - start + 1
		isProbe := start == 0 && length <= updateRaceProbeBytes
		if phase.Load() == 1 {
			if isProbe {
				header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
				return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: io.NopCloser(bytes.NewReader(data[start : end+1]))}, nil
			}
			// 放行前 7 个完整分片（70%），之后模拟全线闪断（包括随后的单流回退）。
			if firstRoundChunks.Add(1) > 7 {
				return nil, errors.New("connection reset by peer")
			}
			header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: io.NopCloser(bytes.NewReader(data[start : end+1]))}, nil
		}

		// 第二轮续传：记录除快筛探测之外所有被请求的分片索引。
		if !isProbe {
			chunkIdx := int(start / updateChunkBytes)
			reqMu.Lock()
			secondRoundChunks[chunkIdx]++
			reqMu.Unlock()
		}
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: io.NopCloser(bytes.NewReader(data[start : end+1]))}, nil
	})}

	mirrors := []string{"https://fast.test/"}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	if err := u.downloadAssetQuick(ctx1, asset, mirrors); err == nil {
		t.Fatalf("第一轮 70%% 闪断预期返回错误，实际成功")
	}

	// 验证 .part 与 .part.meta 完整保留在磁盘，且记录了 7 个已完成分片。
	partInfo, err := os.Stat(part)
	if err != nil || partInfo.Size() != asset.Size {
		t.Fatalf(".part 未保留或尺寸异常: info=%v err=%v", partInfo, err)
	}
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf(".part.meta 未保留: %v", err)
	}
	var savedMeta updatePartMeta
	if err := json.Unmarshal(rawMeta, &savedMeta); err != nil {
		t.Fatalf(".part.meta 解析失败: %v", err)
	}
	doneInFirst := map[int]bool{}
	for idx, done := range savedMeta.CompletedChunks {
		if done {
			doneInFirst[idx] = true
		}
	}
	if len(doneInFirst) != 7 {
		t.Fatalf("期望第一轮持久化 7 个已完成分片（70%%），实际=%d: %v", len(doneInFirst), savedMeta.CompletedChunks)
	}

	// 恢复网络发起第二轮 downloadAssetQuick，验证已完成 70% 分片 0 重复请求，仅补拉剩余 3 块。
	phase.Store(2)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := u.downloadAssetQuick(ctx2, asset, mirrors); err != nil {
		t.Fatalf("第二轮断点续传失败: %v", err)
	}

	reqMu.Lock()
	for idx := range doneInFirst {
		if count := secondRoundChunks[idx]; count > 0 {
			reqMu.Unlock()
			t.Fatalf("已完成分片 %d 在续传时被重复请求 %d 次", idx, count)
		}
	}
	requestedRemaining := len(secondRoundChunks)
	reqMu.Unlock()
	if requestedRemaining != 3 {
		t.Fatalf("期望仅补拉剩余 3 个分片（30%%），实际请求分片数=%d", requestedRemaining)
	}

	finalPath := filepath.Join(dir, asset.Name)
	if err := verifyUpdateFile(context.Background(), finalPath, asset); err != nil {
		t.Fatalf("续传完成后 SHA-256 校验失败: %v", err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("续传完成后未清理 .part")
	}
	if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
		t.Fatalf("续传完成后未清理 .part.meta")
	}
}

// TestR339ResumeSpeedWindowExcludesHistoricalBytes 验证断点续传启动时，
// 实时速度滑窗仅从本次新收字节起算，绝不把历史缓存字节算成瞬时虚高速率。
func TestR339ResumeSpeedWindowExcludesHistoricalBytes(t *testing.T) {
	begin := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	u := &updateManager{}
	s := &updateScheduler{
		manager:      u,
		asset:        updateAsset{Size: 100 << 20},
		started:      begin,
		lastProgress: begin,
		received:     70 << 20, // 历史已复用 70 MiB
		resumedBytes: 70 << 20,
	}
	s.progress.speed(begin, 0)
	// 1 秒后本次新收 2 MiB，实时速率应约为 2 MiB/s，而非 72 MiB/s。
	s.received += 2 << 20
	s.tick(begin.Add(time.Second))
	p := u.Status().Progress
	if p.ReceivedBytes != 72<<20 {
		t.Fatalf("ReceivedBytes=%d want %d", p.ReceivedBytes, 72<<20)
	}
	if p.BytesPerSecond > 3<<20 || p.BytesPerSecond < 1<<20 {
		t.Fatalf("续传速度滑窗混入了历史缓存字节: speed=%.0f B/s", p.BytesPerSecond)
	}
}

// TestR339ChecksumFailureCleansPartAndMetaThenFallsBack 验证损坏字节触发 SHA-256 失败时，
// 自动彻底清除 .part 与 .part.meta 并回退单源从 0 重下成功且目录不残留临时文件。
func TestR339ChecksumFailureCleansPartAndMetaThenFallsBack(t *testing.T) {
	data := r339TestBytes(6 << 20)
	corrupt := bytes.Repeat([]byte{0xEE}, len(data))
	asset := r278Asset(data)
	dir := t.TempDir()
	part := filepath.Join(dir, asset.Name+".part")
	metaPath := updatePartMetaPath(part)

	var serialReqs atomic.Int32
	var sawPartCleanedBeforeFallback atomic.Bool

	u := &updateManager{
		directory: dir,
		diagnostic: func(ev map[string]any) {
			if ev["event"] == "update_download_segment_fallback" && ev["reason"] == "checksum" {
				_, partErr := os.Stat(part)
				_, metaErr := os.Stat(metaPath)
				if os.IsNotExist(partErr) && os.IsNotExist(metaErr) {
					sawPartCleanedBeforeFallback.Store(true)
				}
			}
		},
	}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "" {
			serialReqs.Add(1)
			return r278RangeResponse(r, data)
		}
		// 多线程 Range 请求全部返回损坏字节，触发 verifyUpdateFile 校验失败。
		return r278RangeResponse(r, corrupt)
	})}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := u.downloadAssetQuick(ctx, asset, []string{"https://one.test/"}); err != nil {
		t.Fatalf("校验失败回退重下失败: %v", err)
	}
	if serialReqs.Load() == 0 {
		t.Fatalf("校验失败未回退单源从头重下")
	}
	if !sawPartCleanedBeforeFallback.Load() {
		t.Fatalf("校验失败回退前未彻底清除 .part 与 .part.meta")
	}
	finalPath := filepath.Join(dir, asset.Name)
	if err := verifyUpdateFile(context.Background(), finalPath, asset); err != nil {
		t.Fatalf("最终文件校验失败: %v", err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("完成后残留 .part")
	}
	if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
		t.Fatalf("完成后残留 .part.meta")
	}
}

// r339FallbackClockBody 使用虚拟时钟驱动单流回退测试，避免真实等待 15~25 秒。
type r339FallbackClockBody struct {
	ctx       context.Context
	data      []byte
	clock     *atomic.Int64
	ticks     chan time.Time
	ack       chan struct{}
	chunkSize int
	step      time.Duration
	stallAt   int // 若 >0，在读满该次数后推进 16 秒零字节并阻塞等待取消
	reads     int
}

func (b *r339FallbackClockBody) Read(p []byte) (int, error) {
	if b.stallAt > 0 && b.reads >= b.stallAt {
		now := time.Unix(0, b.clock.Add(int64(16*time.Second)))
		select {
		case b.ticks <- now:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), len(b.data), b.chunkSize)
	b.reads++
	now := time.Unix(0, b.clock.Add(int64(b.step)))
	select {
	case b.ticks <- now:
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	select {
	case <-b.ack:
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	if b.ctx.Err() != nil {
		return 0, b.ctx.Err()
	}
	copy(p, b.data[:n])
	b.data = b.data[n:]
	return n, nil
}

func (b *r339FallbackClockBody) Close() error { return nil }

// TestR339SingleStreamFallbackRelaxedSlowGuardAndPrefixResume 验证单流回退模式：
// 1) 50 KB/s 持续 25 秒不触发旧 150 KB/s 熔断；
// 2) 连续 20s 均值 < 30 KB/s 或 15s 零字节无进展才返回 errUpdateSourceSlow，并带头部连续前缀切下一镜像续传；
// 3) 目标源不支持 Range 返回 200 时从 0 覆写成功。
func TestR339SingleStreamFallbackRelaxedSlowGuardAndPrefixResume(t *testing.T) {
	t.Run("50KBps_sustained_succeeds", func(t *testing.T) {
		data := r339TestBytes(1500 << 10) // 1500 KiB @ 50 KiB/s = 30s
		asset := r278Asset(data)
		dir := t.TempDir()
		part := filepath.Join(dir, asset.Name+".part")

		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).UnixNano())
		ticks := make(chan time.Time)
		ack := make(chan struct{}, 1)

		u := &updateManager{
			directory:     dir,
			downloadClock: func() time.Time { return time.Unix(0, clock.Load()) },
			progressTicks: func() (<-chan time.Time, func()) { return ticks, func() {} },
			notify: func(kind string, _ any) {
				if kind == "update:progress" {
					select {
					case ack <- struct{}{}:
					default:
					}
				}
			},
		}
		u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
			resp := updateResponse(200, nil)
			resp.ContentLength = asset.Size
			// 每次读 25 KiB、步进 500ms => 严格 50 KiB/s（低于旧 150 KB/s，高于新 30 KB/s）。
			resp.Body = &r339FallbackClockBody{
				ctx:       r.Context(),
				data:      data,
				clock:     &clock,
				ticks:     ticks,
				ack:       ack,
				chunkSize: 25 << 10,
				step:      500 * time.Millisecond,
			}
			return resp, nil
		})}

		transfer := updateSourceTransfer{}
		if err := u.downloadSourceFallback(context.Background(), asset, "https://one.test/"+asset.URL, part, true, &transfer); err != nil {
			t.Fatalf("50 KiB/s 单流回退不应误熔断: %v", err)
		}
		if err := verifyUpdateFile(context.Background(), part, asset); err != nil {
			t.Fatalf("文件校验失败: %v", err)
		}
	})

	t.Run("under30KBps_20s_switches_with_prefix_resume", func(t *testing.T) {
		data := r339TestBytes(6 << 20) // 6 MiB = 3 个 2 MiB 分片
		asset := r278Asset(data)
		dir := t.TempDir()
		part := filepath.Join(dir, asset.Name+".part")

		// 预置前 1 块（2 MiB）已完成的分片和元数据，验证单流回退从头部连续前缀 2 MiB 发 Range 续传。
		buf := make([]byte, len(data))
		copy(buf[:updateChunkBytes], data[:updateChunkBytes])
		if err := os.WriteFile(part, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := saveUpdatePartMeta(part, updatePartMeta{
			AssetName:       asset.Name,
			Size:            asset.Size,
			SHA256:          asset.SHA256,
			ChunkBytes:      updateChunkBytes,
			CompletedChunks: []bool{true, false, false},
		}); err != nil {
			t.Fatal(err)
		}

		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).UnixNano())
		ticks := make(chan time.Time)
		ack := make(chan struct{}, 1)
		var firstRange atomic.Value
		var secondRange atomic.Value

		u := &updateManager{
			directory:     dir,
			downloadClock: func() time.Time { return time.Unix(0, clock.Load()) },
			progressTicks: func() (<-chan time.Time, func()) { return ticks, func() {} },
			notify: func(kind string, _ any) {
				if kind == "update:progress" {
					select {
					case ack <- struct{}{}:
					default:
					}
				}
			},
		}
		u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
			start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
			if !ok {
				return updateResponse(503, nil), nil
			}
			// 仅放行单流前缀续传测试（跳过 256KiB 探测和 2MiB 多线程 Range，直接让多线程失败回退）。
			if end != asset.Size-1 {
				return nil, errors.New("segment unavailable")
			}
			if r.URL.Host == "slow.test" {
				firstRange.Store(r.Header.Get("Range"))
				resp := updateResponse(206, nil)
				resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size))
				resp.ContentLength = end - start + 1
				// 10 KiB/s 持续 > 20s -> 触发 errUpdateSourceSlow。
				resp.Body = &r339FallbackClockBody{
					ctx:       r.Context(),
					data:      data[start : end+1],
					clock:     &clock,
					ticks:     ticks,
					ack:       ack,
					chunkSize: 10 << 10,
					step:      time.Second,
				}
				return resp, nil
			}
			secondRange.Store(r.Header.Get("Range"))
			resp := updateResponse(206, data[start:end+1])
			resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size))
			resp.ContentLength = end - start + 1
			return resp, nil
		})}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := u.downloadAssetQuick(ctx, asset, []string{"https://slow.test/", "https://good.test/"}); err != nil {
			t.Fatalf("慢源自动切镜像续传失败: %v", err)
		}
		wantRange := fmt.Sprintf("bytes=%d-", updateChunkBytes)
		if got, _ := firstRange.Load().(string); got != wantRange {
			t.Fatalf("镜像 1 未从 .part.meta 连续前缀续传: got=%q want=%q", got, wantRange)
		}
		if got, _ := secondRange.Load().(string); got != wantRange {
			t.Fatalf("镜像 2 未带已完成前缀续传: got=%q want=%q", got, wantRange)
		}
		if err := verifyUpdateFile(context.Background(), filepath.Join(dir, asset.Name), asset); err != nil {
			t.Fatalf("最终文件校验失败: %v", err)
		}
		if _, err := os.Stat(updatePartMetaPath(part)); !os.IsNotExist(err) {
			t.Fatalf("完成后残留 .part.meta")
		}
	})

	t.Run("15s_zero_progress_switches_and_handles_200_overwrite", func(t *testing.T) {
		data := r339TestBytes(4 << 20)
		asset := r278Asset(data)
		dir := t.TempDir()
		part := filepath.Join(dir, asset.Name+".part")

		// 预置前 1 块已完成，镜像 1 在 15s 零进展后切换镜像 2，且镜像 2 不支持 Range 返回 200 从 0 覆写。
		buf := make([]byte, len(data))
		copy(buf[:updateChunkBytes], data[:updateChunkBytes])
		if err := os.WriteFile(part, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := saveUpdatePartMeta(part, updatePartMeta{
			AssetName:       asset.Name,
			Size:            asset.Size,
			SHA256:          asset.SHA256,
			ChunkBytes:      updateChunkBytes,
			CompletedChunks: []bool{true, false},
		}); err != nil {
			t.Fatal(err)
		}

		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).UnixNano())
		ticks := make(chan time.Time)
		ack := make(chan struct{}, 1)

		u := &updateManager{
			directory:     dir,
			downloadClock: func() time.Time { return time.Unix(0, clock.Load()) },
			progressTicks: func() (<-chan time.Time, func()) { return ticks, func() {} },
			notify: func(kind string, _ any) {
				if kind == "update:progress" {
					select {
					case ack <- struct{}{}:
					default:
					}
				}
			},
		}
		u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "stall.test" {
				start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
				if !ok {
					return updateResponse(503, nil), nil
				}
				resp := updateResponse(206, nil)
				resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size))
				resp.ContentLength = end - start + 1
				resp.Body = &r339FallbackClockBody{
					ctx:       r.Context(),
					data:      data[start : end+1],
					clock:     &clock,
					ticks:     ticks,
					ack:       ack,
					chunkSize: 32 << 10,
					step:      100 * time.Millisecond,
					stallAt:   1,
				}
				return resp, nil
			}
			// 镜像 2 不支持 Range，直接返回 200 全量数据，验证从 0 覆写并校验通过。
			resp := updateResponse(200, data)
			resp.ContentLength = asset.Size
			return resp, nil
		})}

		t1 := updateSourceTransfer{}
		err1 := u.downloadSourceFallback(context.Background(), asset, "https://stall.test/"+asset.URL, part, true, &t1)
		if !errors.Is(err1, errUpdateSourceSlow) {
			t.Fatalf("15s 零字节无进展预期返回 errUpdateSourceSlow，实际=%v", err1)
		}
		t2 := updateSourceTransfer{}
		if err := u.downloadSourceFallback(context.Background(), asset, "https://full200.test/"+asset.URL, part, false, &t2); err != nil {
			t.Fatalf("200 从 0 覆写续传失败: %v", err)
		}
		if err := verifyUpdateFile(context.Background(), part, asset); err != nil {
			t.Fatalf("200 覆写后校验失败: %v", err)
		}
	})
}

// TestR339StartUpdateSourceRaceShortScreenWindow 验证起步快筛窗行为：
// 慢线先发首字节后，最多等 350ms 或任一高速线率先读满 256 KiB 即返回，绝不等待阻塞死线。
func TestR339StartUpdateSourceRaceShortScreenWindow(t *testing.T) {
	data := r339TestBytes(2 << 20)
	asset := r278Asset(data)
	u := &updateManager{}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			return nil, errors.New("missing range")
		}
		length := end - start + 1
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		switch r.URL.Host {
		case "blocked.test":
			<-r.Context().Done()
			return nil, r.Context().Err()
		case "trickle.test":
			// 立即返回首字节，随后极慢滴流。
			body := &r339PacedReader{ctx: r.Context(), data: data[start : end+1], rate: 512, chunkSize: 32}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: body}, nil
		default:
			// 高速线晚 40ms 才响应，但随后瞬间读满 256 KiB，应在 350ms 窗内胜出。
			timer := time.NewTimer(40 * time.Millisecond)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return nil, r.Context().Err()
			case <-timer.C:
			}
			return &http.Response{StatusCode: 206, Header: header, ContentLength: length, Body: io.NopCloser(bytes.NewReader(data[start : end+1]))}, nil
		}
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	race := u.startUpdateSourceRace(ctx, asset, []string{"https://blocked.test/", "https://trickle.test/", "https://fast.test/"})
	defer race.cancel()
	elapsed := time.Since(started)
	if race.first != "https://fast.test/" {
		t.Fatalf("快筛窗未能识别读满 256 KiB 的高速线: first=%s", race.first)
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("快筛窗超出 350ms: elapsed=%s", elapsed)
	}
}
