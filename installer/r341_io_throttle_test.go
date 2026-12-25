package main

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestR341InstallByteSamplerThrottlesAndSkipsTempAfterUninstallDone(t *testing.T) {
	sampler := installByteSampler{stride: installByteSampleStride}
	var extractedReads, copiedReads atomic.Int32
	var currentExtracted, currentCopied atomic.Int64
	currentExtracted.Store(100)
	currentCopied.Store(50)

	readExtracted := func() int64 {
		extractedReads.Add(1)
		return currentExtracted.Load()
	}
	readCopied := func() int64 {
		copiedReads.Add(1)
		return currentCopied.Load()
	}

	// 前 6 个 250ms tick（共 1.5s）中，只在第 0、3 个 tick 扫描磁盘，其余复用缓存值。
	for tick := 0; tick < 6; tick++ {
		if tick == 1 {
			currentExtracted.Store(400)
			currentCopied.Store(200)
		}
		gotExtracted, gotCopied := sampler.sample(false, readExtracted, readCopied)
		if tick < 3 {
			if gotExtracted != 100 || gotCopied != 50 {
				t.Fatalf("tick %d = (%d, %d), want cached (100, 50)", tick, gotExtracted, gotCopied)
			}
		} else {
			if gotExtracted != 400 || gotCopied != 200 {
				t.Fatalf("tick %d = (%d, %d), want refreshed (400, 200)", tick, gotExtracted, gotCopied)
			}
		}
	}
	if extractedReads.Load() != 2 || copiedReads.Load() != 2 {
		t.Fatalf("reads = (extracted=%d, copied=%d), want (2, 2)", extractedReads.Load(), copiedReads.Load())
	}

	// 升级模式直写目标目录场景：首次采样 extracted==0 后进入 uninstall_old_done，后续扫描必须跳过 temporaryDir。
	upgradeSampler := installByteSampler{stride: installByteSampleStride}
	var upExtReads, upCopyReads atomic.Int32
	var upCopied atomic.Int64
	upCopied.Store(128)
	for tick := 0; tick < 9; tick++ {
		if tick == 3 {
			upCopied.Store(512)
		}
		if tick == 6 {
			upCopied.Store(1024)
		}
		skip := tick >= 3
		gotExt, gotCopy := upgradeSampler.sample(
			skip,
			func() int64 { upExtReads.Add(1); return 0 },
			func() int64 { upCopyReads.Add(1); return upCopied.Load() },
		)
		if gotExt != 0 {
			t.Fatalf("tick %d extracted = %d, want 0", tick, gotExt)
		}
		if tick == 6 && gotCopy != 1024 {
			t.Fatalf("tick %d copied = %d, want 1024", tick, gotCopy)
		}
	}
	if upExtReads.Load() != 1 || upCopyReads.Load() != 3 {
		t.Fatalf("upgrade skip reads = (extracted=%d, copied=%d), want (1, 3)", upExtReads.Load(), upCopyReads.Load())
	}
}

func TestR341InstallProgressTickerPreservedAndSmooth(t *testing.T) {
	raw, err := os.ReadFile("install_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "time.NewTicker(250 * time.Millisecond)") {
		t.Fatal("install_windows.go must preserve 250ms UI progress ticker")
	}

	// 验证节流复用旧字节期间，进度模型依靠时间平滑模型持续单调递增而非停滞。
	base := time.Unix(1000, 0)
	model := upgradeProgressModel{installedBytes: 10000}
	stages := map[string]int64{"uninstall_old_done": base.UnixMilli()}
	sampler := installByteSampler{stride: installByteSampleStride}
	last := 0
	for tick := 0; tick < 20; tick++ {
		ext, copied := sampler.sample(true, func() int64 { return 0 }, func() int64 { return 0 })
		msg := model.update(stages, ext, copied, base.Add(time.Duration(tick)*250*time.Millisecond))
		if msg.Percent < last {
			t.Fatalf("tick %d regressed: %d < %d", tick, msg.Percent, last)
		}
		last = msg.Percent
	}
	if last <= 25 {
		t.Fatalf("throttled upgrade progress stalled at %d", last)
	}
}
