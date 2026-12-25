package main

// R341 P1-5：安装与升级进度仍保留 250ms UI 刷新节奏，但递归目录字节统计每 3 个 tick（750ms）才扫描一次，
// 中间 tick 复用上次字节数推进时间平滑模型，降低 NTFS 与 Defender 并发磁盘争用。
const installByteSampleStride = 3

type installByteSampler struct {
	stride        int
	ticks         int
	hasSample     bool
	lastExtracted int64
	lastCopied    int64
}

// sample 按节流步长决定本次是否重扫磁盘；
// 当 skipExtracted 为 true（升级模式已进入 uninstall_old_done 直写目标目录阶段）且上次 extracted 为 0 时，
// 跳过对 temporaryDir 的重复 WalkDir。
func (s *installByteSampler) sample(skipExtracted bool, readExtracted, readCopied func() int64) (int64, int64) {
	stride := s.stride
	if stride <= 0 {
		stride = installByteSampleStride
	}
	shouldScan := !s.hasSample || s.ticks%stride == 0
	s.ticks++
	if !shouldScan {
		return s.lastExtracted, s.lastCopied
	}
	if !(skipExtracted && s.hasSample && s.lastExtracted == 0) && readExtracted != nil {
		s.lastExtracted = readExtracted()
	}
	if readCopied != nil {
		s.lastCopied = readCopied()
	}
	s.hasSample = true
	return s.lastExtracted, s.lastCopied
}
