package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type updateSourceRace struct {
	mu       sync.Mutex
	first    string
	sources  []string
	results  map[string]updateSourceProbe
	inFlight map[string]bool // 正在后台执行初始快筛探测的线路，避免调度器重复发旁路测速
	cancel   context.CancelFunc
}

func (r *updateSourceRace) resultsReady() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.results[r.first].speed > 0
}
func (r *updateSourceRace) ordered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.sources...)
	sort.SliceStable(out, func(i, j int) bool { return r.results[out[i]].speed > r.results[out[j]].speed })
	firstSpeed := r.results[r.first].speed
	if firstSpeed == 0 || len(out) > 0 && r.results[out[0]].speed < 2*firstSpeed {
		return updatePreferredSources(out, r.first)
	}
	return out
}
func (u *updateManager) startUpdateSourceRace(parent context.Context, asset updateAsset, sources []string) *updateSourceRace {
	ctx, cancel := context.WithCancel(parent)
	r := &updateSourceRace{
		sources:  append([]string(nil), sources...),
		results:  map[string]updateSourceProbe{},
		inFlight: map[string]bool{},
		cancel:   cancel,
	}
	if len(sources) == 0 {
		return r
	}
	probeLimit := min(asset.Size, updateRaceProbeBytes)
	first := make(chan string, len(sources))
	probeFull := make(chan string, len(sources))
	done := make(chan struct{}, len(sources))
	started := time.Now()
	for _, prefix := range sources {
		prefix := prefix
		r.mu.Lock()
		r.inFlight[prefix] = true
		r.mu.Unlock()
		goSafe("update-first-byte", func() {
			defer func() {
				r.mu.Lock()
				delete(r.inFlight, prefix)
				r.mu.Unlock()
				done <- struct{}{}
			}()
			probeCtx, stop := context.WithTimeout(ctx, updateProbeTimeout)
			defer stop()
			req, err := http.NewRequestWithContext(probeCtx, "GET", prefix+asset.URL, nil)
			if err != nil {
				return
			}
			if probeLimit > 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", probeLimit-1))
			}
			req.Header.Set("Accept-Encoding", "identity")
			resp, err := u.client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 && resp.StatusCode != 206 {
				return
			}
			buf := make([]byte, 32<<10)
			n, readErr := resp.Body.Read(buf)
			if n <= 0 {
				return
			}
			first <- prefix
			count := int64(n)
			if readErr == nil && count < probeLimit {
				remaining := probeLimit - count
				more, _ := io.Copy(io.Discard, io.LimitReader(updateContextReader{probeCtx, resp.Body}, max(int64(0), remaining)))
				count += more
			}
			duration := time.Since(started)
			completedProbe := probeLimit <= 0 || count >= probeLimit
			probe := updateSourceProbe{prefix: prefix, ok: completedProbe, speed: float64(count) / max(.001, duration.Seconds())}
			r.mu.Lock()
			r.results[prefix] = probe
			r.mu.Unlock()
			u.recordUpdateCheck(map[string]any{"event": "update_download_probe", "mirror_prefix": updateDiagnosticMirrorPrefix(prefix), "bytes": count, "duration_ms": duration.Milliseconds(), "speed_kbps": probe.speed / 1024, "ok": completedProbe})
			if completedProbe {
				probeFull <- prefix
			}
		})
	}
	waitTimer := time.NewTimer(2 * time.Second)
	defer waitTimer.Stop()
	var screenTimer *time.Timer
	var screenC <-chan time.Time
	defer func() {
		if screenTimer != nil {
			screenTimer.Stop()
		}
	}()
	firstSeen := false
	completed := 0
	for {
		select {
		case prefix := <-probeFull:
			// 任一线路率先读满 256 KiB 立即返回，不等待阻塞死线。
			if !firstSeen {
				u.recordUpdateCheck(map[string]any{"event": "update_download_first_byte", "first_byte_ms": time.Since(started).Milliseconds(), "predownload": u.predownloadActive(), "mirror_prefix": updateDiagnosticMirrorPrefix(prefix)})
			}
			r.first = prefix
			return r
		case prefix := <-first:
			if !firstSeen {
				firstSeen = true
				r.first = prefix
				waitTimer.Stop()
				// 收到首个响应字节后最多再给 350ms 短窗筛选吞吐，避免低速线仅靠首字节抢占全部协程。
				screenTimer = time.NewTimer(updateRaceScreenWindow)
				screenC = screenTimer.C
				u.recordUpdateCheck(map[string]any{"event": "update_download_first_byte", "first_byte_ms": time.Since(started).Milliseconds(), "predownload": u.predownloadActive(), "mirror_prefix": updateDiagnosticMirrorPrefix(prefix)})
			}
		case <-screenC:
			// 350ms 快筛窗到点立刻放行，并在已有探测结果中挑选最快线路作为首选。
			r.mu.Lock()
			bestPrefix := r.first
			bestSpeed := r.results[bestPrefix].speed
			for _, prefix := range sources {
				if sp := r.results[prefix].speed; sp > bestSpeed {
					bestPrefix, bestSpeed = prefix, sp
				}
			}
			r.mu.Unlock()
			r.first = bestPrefix
			return r
		case <-done:
			completed++
			if completed == len(sources) {
				if r.first == "" {
					r.first = sources[0]
				}
				return r
			}
		case <-waitTimer.C:
			if !firstSeen {
				r.first = sources[0]
				return r
			}
		case <-parent.Done():
			return r
		}
	}
}
func (u *updateManager) predownloadActive() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.predownloading
}
func (u *updateManager) yieldPredownload(ctx context.Context) error {
	if !u.predownloadActive() || u.foregroundBusy == nil || !u.foregroundBusy() {
		return nil
	}
	return waitContext(ctx, 100*time.Millisecond)
}

// Fixed-size shared work gives fast workers more chunks and permits tail races.
func (u *updateManager) downloadSegments(ctx context.Context, asset updateAsset, part string, race *updateSourceRace) error {
	return u.downloadSharedChunks(ctx, asset, part, race)
}
func (u *updateManager) downloadSegment(parent context.Context, file *os.File, asset updateAsset, prefix string, start, end int64, progress func(int64)) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	idle := time.AfterFunc(8*time.Second, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, "GET", prefix+asset.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := u.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	expected := fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)
	if resp.StatusCode != 206 || resp.Header.Get("Content-Range") != expected || resp.ContentLength >= 0 && resp.ContentLength != end-start+1 {
		return errors.New("range unavailable")
	}
	position := start
	buf := make([]byte, 64<<10)
	for position <= end {
		if err = u.yieldPredownload(ctx); err != nil {
			return err
		}
		n, readErr := resp.Body.Read(buf[:min(int64(len(buf)), end-position+1)])
		if n > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			written, e := file.WriteAt(buf[:n], position)
			if e != nil {
				return e
			}
			position += int64(written)
			progress(int64(written))
			idle.Reset(8 * time.Second)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && position > end {
				return nil
			}
			return readErr
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}
func (u *updateManager) downloadAssetQuick(ctx context.Context, asset updateAsset, mirrors []string) error {
	var race *updateSourceRace
	for {
		probeCtx, release, err := u.beginUpdateGameWork(ctx)
		if err != nil {
			return err
		}
		race = u.startUpdateSourceRace(probeCtx, asset, mirrors)
		if errors.Is(context.Cause(probeCtx), errUpdateGamePaused) {
			race.cancel()
			release()
			continue
		}
		defer release()
		defer race.cancel()
		break
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	u.mu.Lock()
	u.status.Progress.SelectingSource = false
	u.mu.Unlock()
	u.publish()
	part := filepath.Join(u.directory, asset.Name+".part")
	started := time.Now()
	if asset.Size >= 4<<20 {
		err := u.downloadSegments(ctx, asset, part, race)
		if err == nil {
			if err = os.Rename(part, filepath.Join(u.directory, asset.Name)); err == nil {
				_ = os.Remove(updatePartMetaPath(part))
				u.rememberVerifiedUpdateFile(filepath.Join(u.directory, asset.Name), asset)
				u.rememberUpdateSource(race.first)
				return nil
			}
		}
		if ctx.Err() != nil {
			// 取消或超时严禁删除已下好的分片与元数据，保留给下次重试断点续传。
			return ctx.Err()
		}
		if errors.Is(err, errUpdateChecksum) {
			// 校验和不匹配必须彻底删除脏 .part 与 .part.meta，再回退单源干净重下。
			removeUpdatePartFiles(part)
			u.recordUpdateCheck(map[string]any{"event": "update_download_segment_fallback", "segments": 4, "reason": "checksum", "predownload": u.predownloadActive()})
		} else {
			// 网络断流/超时等非校验错误严禁删盘，保留 .part 与 .part.meta 供前缀续传或重试复用。
			u.recordUpdateCheck(map[string]any{"event": "update_download_segment_fallback", "segments": 4, "reason": diagnosticErrorKind(err), "predownload": u.predownloadActive()})
		}
	}
	sources := updatePreferredSources(race.ordered(), race.first)
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		checksumFailed := false
		for i, prefix := range sources {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			transfer := updateSourceTransfer{}
			last = u.downloadSourceFallback(ctx, asset, prefix+asset.URL, part, i+1 < len(sources), &transfer)
			if last == nil {
				if last = os.Rename(part, filepath.Join(u.directory, asset.Name)); last == nil {
					_ = os.Remove(updatePartMetaPath(part))
					u.rememberVerifiedUpdateFile(filepath.Join(u.directory, asset.Name), asset)
					u.rememberUpdateSource(prefix)
					u.recordUpdateCheck(map[string]any{"event": "update_download_finished", "duration_ms": time.Since(started).Milliseconds(), "segments": 1, "predownload": u.predownloadActive()})
					return nil
				}
			}
			if errors.Is(last, errUpdateChecksum) {
				removeUpdatePartFiles(part)
				checksumFailed = true
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if i+1 < len(sources) {
				reason := "error"
				if errors.Is(last, errUpdateSourceSlow) {
					reason = "slow"
				}
				u.recordUpdateCheck(map[string]any{
					"event":      "update_download_source_switched",
					"from":       updateDiagnosticMirrorPrefix(prefix),
					"to":         updateDiagnosticMirrorPrefix(sources[i+1]),
					"reason":     reason,
					"speed_kbps": transfer.speed / 1024,
				})
			}
		}
		if !checksumFailed {
			break
		}
	}
	if last == nil {
		last = errors.New("no download source")
	}
	return last
}

type updatePredownloadReader struct {
	manager *updateManager
	ctx     context.Context
	body    io.Reader
}

func (r updatePredownloadReader) Read(p []byte) (int, error) {
	if err := r.manager.yieldPredownload(r.ctx); err != nil {
		return 0, err
	}
	return r.body.Read(p[:min(len(p), 64<<10)])
}
