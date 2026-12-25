package main

import "sync"

// R341 P1-5：卸载过程保持 200ms UI 进度动画不变，递归目录统计降频为每 4 个 tick（800ms）采样一次，
// 降低与 NSIS RMDir /r 并发删除文件时的 Windows 句柄争用。
const uninstallSnapshotSampleStride = 4

// snapshotUninstallDirectories 使用两个 goroutine 并行统计安装目录与缓存目录体积，
// 缩短卸载确认弹窗前冷磁盘遍历耗时，且保证返回结果与串行统计完全一致。
func snapshotUninstallDirectories(targetDir, dataDir string, measure func(string) directorySnapshot) (baseline, cache directorySnapshot) {
	if measure == nil {
		measure = snapshotDirectory
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		baseline = measure(targetDir)
	}()
	go func() {
		defer wg.Done()
		cache = measure(dataDir)
	}()
	wg.Wait()
	return baseline, cache
}

type uninstallSnapshotSampler struct {
	stride    int
	ticks     int
	hasSample bool
	last      directorySnapshot
}

// newUninstallSnapshotSampler 以卸载启动前已采样的 baseline 初始化节流器，
// 使前 3 个 200ms tick 直接复用初始基线、第 4 个 tick（800ms）再执行首次盘面复查。
func newUninstallSnapshotSampler(initial directorySnapshot) uninstallSnapshotSampler {
	return uninstallSnapshotSampler{
		stride:    uninstallSnapshotSampleStride,
		ticks:     1,
		hasSample: true,
		last:      initial,
	}
}

func (s *uninstallSnapshotSampler) sample(read func() directorySnapshot) directorySnapshot {
	stride := s.stride
	if stride <= 0 {
		stride = uninstallSnapshotSampleStride
	}
	shouldScan := !s.hasSample || s.ticks%stride == 0
	s.ticks++
	if !shouldScan {
		return s.last
	}
	if read != nil {
		s.last = read()
	}
	s.hasSample = true
	return s.last
}
