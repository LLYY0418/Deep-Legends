package main

import (
	"image"
	"image/color"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR327T32GameWindowHWNDCacheHitInvalidateAndRefetch(t *testing.T) {
	t.Run("准入与失效规则", func(t *testing.T) {
		cases := []struct {
			name      string
			state     mayhemGameWindowCacheState
			cacheable bool
		}{
			{
				name:      "可见非空主窗允许缓存",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true},
				cacheable: true,
			},
			{
				name:      "最小化主窗客户区为0仍保留缓存",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: true, HasClientArea: false},
				cacheable: true,
			},
			{
				name:      "最小化但不可见的隐藏窗禁止入缓存",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: false, Minimized: true, HasClientArea: false},
				cacheable: false,
			},
			{
				name:      "0x0隐藏辅助窗禁止入缓存",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: false, Minimized: false, HasClientArea: false},
				cacheable: false,
			},
			{
				name:      "不可见且未最小化触发失效",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: false, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "非最小化客户区为0触发失效",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: false},
				cacheable: false,
			},
			{
				name:      "句柄已销毁触发失效",
				state:     mayhemGameWindowCacheState{Alive: false, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "PID变更触发失效",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: false, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "类名变更触发失效",
				state:     mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: false, Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
		}
		for _, tc := range cases {
			if got := isMayhemGameWindowCacheable(tc.state); got != tc.cacheable {
				t.Fatalf("%s: isMayhemGameWindowCacheable=%v, want %v", tc.name, got, tc.cacheable)
			}
			if got := shouldInvalidateMayhemGameHWNDCache(tc.state); got != !tc.cacheable {
				t.Fatalf("%s: shouldInvalidateMayhemGameHWNDCache=%v, want %v", tc.name, got, !tc.cacheable)
			}
		}
	})

	t.Run("命中缓存跳过全量查找_失效时清空并重查", func(t *testing.T) {
		var cache mayhemGameWindowCache
		visibleMain := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true}
		minimizedMain := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: true, HasClientArea: false}
		hiddenAux := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: false, Minimized: false, HasClientArea: false}

		var locateCalls atomic.Int32
		var inspectCalls atomic.Int32

		// 1. 首次查到 0x0 隐藏辅助窗：返回成功但绝不写入缓存。
		hwnd, _, fromCache, ok := cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{}, false
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0x1001, 5001, "RiotWindowClass", hiddenAux, true
			},
		)
		if !ok || fromCache || hwnd != 0x1001 || locateCalls.Load() != 1 || inspectCalls.Load() != 0 {
			t.Fatalf("隐藏窗初次定位异常: hwnd=%#x fromCache=%v ok=%v locate=%d inspect=%d", hwnd, fromCache, ok, locateCalls.Load(), inspectCalls.Load())
		}
		if gotH, gotP, _ := cache.load(); gotH != 0 || gotP != 0 {
			t.Fatalf("0x0 隐藏窗不得写入缓存: hwnd=%#x pid=%d", gotH, gotP)
		}

		// 2. 游戏主窗就绪：定位并写入缓存。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{}, false
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0x2002, 5002, "RiotWindowClass", visibleMain, true
			},
		)
		if !ok || fromCache || hwnd != 0x2002 || locateCalls.Load() != 2 {
			t.Fatalf("可见主窗定位异常: hwnd=%#x fromCache=%v ok=%v locate=%d", hwnd, fromCache, ok, locateCalls.Load())
		}

		// 3. 连续稳态帧命中缓存：仅走 O(1) inspect，不再触发全量 locate。
		for i := 0; i < 3; i++ {
			hwnd, _, fromCache, ok = cache.resolve(
				func(h uintptr, p uint32, cls string) (mayhemGameWindowCacheState, bool) {
					inspectCalls.Add(1)
					if h != 0x2002 || p != 5002 || cls != "RiotWindowClass" {
						return mayhemGameWindowCacheState{}, false
					}
					return visibleMain, true
				},
				func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
					locateCalls.Add(1)
					return 0, 0, "", mayhemGameWindowCacheState{}, false
				},
			)
			if !ok || !fromCache || hwnd != 0x2002 {
				t.Fatalf("第 %d 次稳态帧应命中缓存: hwnd=%#x fromCache=%v ok=%v", i, hwnd, fromCache, ok)
			}
		}
		if locateCalls.Load() != 2 || inspectCalls.Load() != 3 {
			t.Fatalf("稳态帧不应调用 locate: locate=%d inspect=%d", locateCalls.Load(), inspectCalls.Load())
		}

		// 4. 游戏最小化：保持缓存命中不重查。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return minimizedMain, true
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0, 0, "", mayhemGameWindowCacheState{}, false
			},
		)
		if !ok || !fromCache || hwnd != 0x2002 || locateCalls.Load() != 2 {
			t.Fatalf("最小化应保持缓存命中: hwnd=%#x fromCache=%v ok=%v locate=%d", hwnd, fromCache, ok, locateCalls.Load())
		}

		// 5. 模拟三种失效（窗口销毁 / PID 变更 / 类名变更）：自动清空缓存并重新查到新 HWND。
		invalidations := []struct {
			name     string
			badState mayhemGameWindowCacheState
			nextHWND uintptr
			nextPID  uint32
		}{
			{
				name:     "窗口已销毁",
				badState: mayhemGameWindowCacheState{Alive: false, PIDMatch: true, ClassMatch: true},
				nextHWND: 0x3003,
				nextPID:  5003,
			},
			{
				name:     "PID不匹配",
				badState: mayhemGameWindowCacheState{Alive: true, PIDMatch: false, ClassMatch: true},
				nextHWND: 0x4004,
				nextPID:  5004,
			},
			{
				name:     "类名不匹配",
				badState: mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: false},
				nextHWND: 0x5005,
				nextPID:  5005,
			},
		}
		for _, ic := range invalidations {
			var reloc atomic.Bool
			hwnd, _, fromCache, ok = cache.resolve(
				func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
					return ic.badState, true
				},
				func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
					reloc.Store(true)
					locateCalls.Add(1)
					return ic.nextHWND, ic.nextPID, "RiotWindowClass", visibleMain, true
				},
			)
			if !ok || fromCache || !reloc.Load() || hwnd != ic.nextHWND {
				t.Fatalf("%s 应触发失效重查: hwnd=%#x fromCache=%v reloc=%v ok=%v", ic.name, hwnd, fromCache, reloc.Load(), ok)
			}
			if gotH, gotP, _ := cache.load(); gotH != ic.nextHWND || gotP != ic.nextPID {
				t.Fatalf("%s 重查后缓存未更新: got=(%#x,%d) want=(%#x,%d)", ic.name, gotH, gotP, ic.nextHWND, ic.nextPID)
			}
		}

		st := cache.stats()
		if st.Hits != 4 || st.Invalidations != 3 || st.Misses != 5 {
			t.Fatalf("缓存统计不符预期: %+v", st)
		}

		// 6. reset 清空句柄后下次必须重新 locate。
		cache.reset()
		if gotH, _, _ := cache.load(); gotH != 0 {
			t.Fatalf("reset 后应清空句柄, got=%#x", gotH)
		}
	})

	t.Run("requireClass_false兜底命中的非RiotWindowClass辅助窗不入缓存且不锁死", func(t *testing.T) {
		var cache mayhemGameWindowCache
		// 即使辅助窗可见、客户区有效且调用方未清零 ClassMatch，storeIfCacheable 仍须因非 RiotWindowClass 拒绝写入缓存。
		auxVisible := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true}
		auxMarkedNonMain := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: false, Visible: true, Minimized: false, HasClientArea: true}
		mainVisible := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, Minimized: false, HasClientArea: true}

		var locateCalls atomic.Int32
		var inspectCalls atomic.Int32

		// 第 1 帧：游戏启动瞬间兜底找到非 RiotWindowClass 辅助窗（Chrome_WidgetWin_1），当帧可用但绝不入缓存。
		hwnd, _, fromCache, ok := cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{}, false
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0xA001, 8001, "Chrome_WidgetWin_1", auxVisible, true
			},
		)
		if !ok || fromCache || hwnd != 0xA001 || locateCalls.Load() != 1 || inspectCalls.Load() != 0 {
			t.Fatalf("辅助窗当帧定位异常: hwnd=%#x fromCache=%v ok=%v locate=%d inspect=%d", hwnd, fromCache, ok, locateCalls.Load(), inspectCalls.Load())
		}
		if gotH, gotP, gotC := cache.load(); gotH != 0 || gotP != 0 || gotC != "" {
			t.Fatalf("非 RiotWindowClass 辅助窗不得写入缓存: hwnd=%#x pid=%d class=%q", gotH, gotP, gotC)
		}

		// 第 2 帧：另一种空类名/辅助类名且 ClassMatch=false 的窗口，同样不入缓存。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{}, false
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0xA002, 8001, "LeagueAuxHelper", auxMarkedNonMain, true
			},
		)
		if !ok || fromCache || hwnd != 0xA002 || locateCalls.Load() != 2 || inspectCalls.Load() != 0 {
			t.Fatalf("第2帧辅助窗应重新触发 locate 且不命中缓存: hwnd=%#x fromCache=%v locate=%d inspect=%d", hwnd, fromCache, locateCalls.Load(), inspectCalls.Load())
		}
		if gotH, _, _ := cache.load(); gotH != 0 {
			t.Fatalf("第2帧辅助窗不得写入缓存: hwnd=%#x", gotH)
		}

		// 第 3 帧：RiotWindowClass 主窗出现，立即切回主窗并写入缓存；第 4 帧命中缓存不再 locate。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{}, false
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0xB001, 8001, "RiotWindowClass", mainVisible, true
			},
		)
		if !ok || fromCache || hwnd != 0xB001 || locateCalls.Load() != 3 {
			t.Fatalf("RiotWindowClass 主窗就绪后应立即切回: hwnd=%#x fromCache=%v ok=%v locate=%d", hwnd, fromCache, ok, locateCalls.Load())
		}
		hwnd, _, fromCache, ok = cache.resolve(
			func(h uintptr, p uint32, cls string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				if h != 0xB001 || p != 8001 || !isMayhemGameMainWindowClass(cls) {
					return mayhemGameWindowCacheState{}, false
				}
				return mainVisible, true
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0, 0, "", mayhemGameWindowCacheState{}, false
			},
		)
		if !ok || !fromCache || hwnd != 0xB001 || locateCalls.Load() != 3 || inspectCalls.Load() != 1 {
			t.Fatalf("RiotWindowClass 主窗入缓存后下帧应命中缓存: hwnd=%#x fromCache=%v locate=%d inspect=%d", hwnd, fromCache, locateCalls.Load(), inspectCalls.Load())
		}

		// 第 5 帧：若已缓存主窗变为最小化且不可见，必须立即失效重查。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
				inspectCalls.Add(1)
				return mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: false, Minimized: true, HasClientArea: false}, true
			},
			func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0xB002, 8002, "RiotWindowClass", mainVisible, true
			},
		)
		if !ok || fromCache || hwnd != 0xB002 || locateCalls.Load() != 4 {
			t.Fatalf("最小化且不可见时应触发缓存失效重查: hwnd=%#x fromCache=%v ok=%v locate=%d", hwnd, fromCache, ok, locateCalls.Load())
		}
	})

	t.Run("并发访问无数据竞争", func(t *testing.T) {
		var cache mayhemGameWindowCache
		visibleMain := mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: true, Visible: true, HasClientArea: true}
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					_, _, _, _ = cache.resolve(
						func(uintptr, uint32, string) (mayhemGameWindowCacheState, bool) {
							if (i+id)%7 == 0 {
								return mayhemGameWindowCacheState{Alive: false}, true
							}
							return visibleMain, true
						},
						func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
							return uintptr(0x6000 + id), uint32(7000 + id), "RiotWindowClass", visibleMain, true
						},
					)
					_ = cache.stats()
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestR327T32GameMetaCacheQUNSAndMonitorThrottling(t *testing.T) {
	meta := &mayhemGameMetaCache{ttl: 2 * time.Second}
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	var qunsCalls atomic.Int32
	fetchQUNS := func() (bool, bool) {
		qunsCalls.Add(1)
		return false, true
	}

	// 同 HWND + 同前台态 2s 内命中缓存。
	meta.queryQUNS(t0, 0x100, true, fetchQUNS)
	meta.queryQUNS(t0.Add(500*time.Millisecond), 0x100, true, fetchQUNS)
	meta.queryQUNS(t0.Add(1900*time.Millisecond), 0x100, true, fetchQUNS)
	if qunsCalls.Load() != 1 {
		t.Fatalf("QUNS 2s 内应命中缓存，实际调用=%d", qunsCalls.Load())
	}
	// 前台状态切换立即重查。
	meta.queryQUNS(t0.Add(1950*time.Millisecond), 0x100, false, fetchQUNS)
	if qunsCalls.Load() != 2 {
		t.Fatalf("前台状态变化应立即重查 QUNS，实际调用=%d", qunsCalls.Load())
	}
	// 超过 TTL 立即重查。
	meta.queryQUNS(t0.Add(4*time.Second), 0x100, false, fetchQUNS)
	if qunsCalls.Load() != 3 {
		t.Fatalf("超过 TTL 应重查 QUNS，实际调用=%d", qunsCalls.Load())
	}

	var monCalls atomic.Int32
	rectA := MayhemWindowRect{X: 0, Y: 0, W: 2880, H: 1800}
	rectB := MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}
	fetchMon := func() (MayhemWindowRect, uint32, bool) {
		monCalls.Add(1)
		return rectA, 144, true
	}

	// 同 HWND + 同客户区 2s 内命中缓存。
	_, dpi := meta.queryMonitor(t0, 0x100, rectA, fetchMon)
	_, dpi2 := meta.queryMonitor(t0.Add(1*time.Second), 0x100, rectA, fetchMon)
	if dpi != 144 || dpi2 != 144 || monCalls.Load() != 1 {
		t.Fatalf("MonitorInfo 2s 内应命中缓存: dpi=%d/%d calls=%d", dpi, dpi2, monCalls.Load())
	}
	// 客户区尺寸变化立即重查。
	meta.queryMonitor(t0.Add(1200*time.Millisecond), 0x100, rectB, fetchMon)
	if monCalls.Load() != 2 {
		t.Fatalf("窗口尺寸变化应立即重查 MonitorInfo，实际调用=%d", monCalls.Load())
	}
	// reset 后重新查询。
	meta.reset()
	meta.queryMonitor(t0.Add(1300*time.Millisecond), 0x100, rectB, fetchMon)
	if monCalls.Load() != 3 {
		t.Fatalf("reset 后应重查 MonitorInfo，实际调用=%d", monCalls.Load())
	}
}

func TestR327T32CaptureBandCroppingAndProbeUpgrade(t *testing.T) {
	rects := []MayhemRecognizerRect{
		{X: 0, Y: 0, W: 1024, H: 768},  // 4:3
		{X: 0, Y: 0, W: 1280, H: 720},  // 16:9 720p
		{X: 0, Y: 0, W: 1920, H: 1080}, // 16:9 1080p
		{X: 0, Y: 0, W: 2878, H: 1798}, // 16:10 高分屏
		{X: 0, Y: 0, W: 3440, H: 1440}, // 21:9 带鱼屏
	}

	cropToRect := func(full MayhemPixelView, target image.Rectangle) MayhemPixelView {
		img := image.NewNRGBA(image.Rect(0, 0, target.Dx(), target.Dy()))
		for y := target.Min.Y; y < target.Max.Y; y++ {
			for x := target.Min.X; x < target.Max.X; x++ {
				r, g, b, ok := full.PixelRGB(x, y)
				if ok {
					img.SetNRGBA(x-target.Min.X, y-target.Min.Y, color.NRGBA{R: r, G: g, B: b, A: 255})
				}
			}
		}
		return NewMayhemPixelViewFromImage(img, target.Min)
	}

	for _, rc := range rects {
		unionBand, ok := ComputeMayhemCaptureUnionBand(rc, nil)
		if !ok {
			t.Fatalf("ComputeMayhemCaptureUnionBand(%+v) failed", rc)
		}
		band3, ok3 := ComputeMayhemCaptureBandForCount(rc, 3, nil)
		if !ok3 {
			t.Fatalf("ComputeMayhemCaptureBandForCount(%+v, 3) failed", rc)
		}
		band4, ok4 := ComputeMayhemCaptureBandForCount(rc, 4, nil)
		if !ok4 {
			t.Fatalf("ComputeMayhemCaptureBandForCount(%+v, 4) failed", rc)
		}
		probeBand, okP := ComputeMayhemCaptureProbeBand(rc, nil)
		if !okP {
			t.Fatalf("ComputeMayhemCaptureProbeBand(%+v) failed", rc)
		}

		clientBounds := image.Rect(0, 0, rc.W, rc.H)
		if !band3.In(clientBounds) || !band4.In(clientBounds) || !probeBand.In(clientBounds) {
			t.Fatalf("裁剪带超出客户区: band3=%v band4=%v probe=%v client=%v", band3, band4, probeBand, clientBounds)
		}

		unionArea := unionBand.Dx() * unionBand.Dy()
		band3Area := band3.Dx() * band3.Dy()
		probeArea := probeBand.Dx() * probeBand.Dy()
		// Active 3 槽裁剪带相比 3/4 并集至少减少 15% 面积（4:3 窄屏因 0.94 宽限收敛幅度略小）。
		if float64(band3Area) >= float64(unionArea)*0.85 {
			t.Fatalf("rc=%+v 3槽带面积未有效收窄: band3=%d union=%d", rc, band3Area, unionArea)
		}
		// Idle 顶带探测区相比完整并集至少减少 75% 面积。
		if float64(probeArea) >= float64(unionArea)*0.25 {
			t.Fatalf("rc=%+v Idle顶带面积未有效收窄: probe=%d union=%d", rc, probeArea, unionArea)
		}

		// 验证 Idle 顶带完整覆盖 3 槽与 4 槽所有 AboveBgRect 与 TopBorderRect。
		for _, count := range []int{3, 4} {
			lay, layOK := ComputeMayhemLayout(rc, count, 1.0, nil)
			if !layOK {
				t.Fatalf("ComputeMayhemLayout(%+v, %d) failed", rc, count)
			}
			for _, slot := range lay.Slots {
				if !slot.AboveBgRect.In(probeBand) || !slot.TopBorderRect.In(probeBand) {
					t.Fatalf("rc=%+v count=%d 顶带未覆盖槽 %d 门禁区域: probe=%v above=%v top=%v", rc, count, slot.Slot, probeBand, slot.AboveBgRect, slot.TopBorderRect)
				}
			}
		}

		// 验证 selectMayhemCaptureBand 与 selectMayhemCaptureBandForMode 各阶段分派（含 4 槽与 skipProbe）。
		bIdle, isProbeIdle, okIdle := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseIdle}, nil)
		if !okIdle || !isProbeIdle || bIdle != probeBand {
			t.Fatalf("Idle 阶段应选择顶带快检: band=%v isProbe=%v ok=%v", bIdle, isProbeIdle, okIdle)
		}
		bIdleSkip, isProbeSkip, okSkip := selectMayhemCaptureBandForMode(rc, mayhemCaptureHint{Phase: MayhemPhaseIdle}, nil, true)
		if !okSkip || isProbeSkip || bIdleSkip != unionBand {
			t.Fatalf("skipProbe=true 时 Idle 应跳过顶带直接选择完整并集带: band=%v isProbe=%v ok=%v", bIdleSkip, isProbeSkip, okSkip)
		}
		bIdleForce, isProbeForce, okForce := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseIdle, ForceFullBand: true}, nil)
		if !okForce || isProbeForce || bIdleForce != unionBand {
			t.Fatalf("ForceFullBand=true 时 Idle 应跳过顶带直接选择完整并集带: band=%v isProbe=%v ok=%v", bIdleForce, isProbeForce, okForce)
		}
		bAct3, isProbeAct3, okAct3 := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseActive, ActiveCardCount: 3}, nil)
		if !okAct3 || isProbeAct3 || bAct3 != band3 {
			t.Fatalf("Active 3 槽阶段应选择 3 槽裁剪带: band=%v isProbe=%v ok=%v", bAct3, isProbeAct3, okAct3)
		}
		bAct4, isProbeAct4, okAct4 := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseActive, ActiveCardCount: 4}, nil)
		if !okAct4 || isProbeAct4 || bAct4 != band4 {
			t.Fatalf("Active 4 槽阶段应选择 4 槽裁剪带: band=%v isProbe=%v ok=%v", bAct4, isProbeAct4, okAct4)
		}
		bApp, isProbeApp, okApp := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseAppearing}, nil)
		if !okApp || isProbeApp || bApp != unionBand {
			t.Fatalf("Appearing 阶段应选择完整并集带: band=%v isProbe=%v ok=%v", bApp, isProbeApp, okApp)
		}

		// 多分辨率验证 Idle 顶带预检：普通均匀战场画面低误报，3/4 槽 × 银/金/棱彩零漏检。
		plainImg := image.NewNRGBA(image.Rect(0, 0, probeBand.Dx(), probeBand.Dy()))
		for i := 0; i < len(plainImg.Pix); i += 4 {
			plainImg.Pix[i], plainImg.Pix[i+1], plainImg.Pix[i+2], plainImg.Pix[i+3] = 48, 52, 60, 255
		}
		plainView := NewMayhemPixelViewFromImage(plainImg, probeBand.Min)
		if mayhemProbeBandMayHaveCards(plainView, rc, nil, nil) {
			t.Fatalf("rc=%+v 普通均匀战场画面不应命中顶带快检", rc)
		}
		for _, count := range []int{3, 4} {
			for _, rarity := range []string{MayhemRaritySilver, MayhemRarityGold, MayhemRarityPrismatic} {
				full := buildSyntheticPanelFrame(rc, count, rarity, false, true, false)
				probeView := cropToRect(full, probeBand)
				if !mayhemProbeBandMayHaveCards(probeView, rc, nil, nil) {
					t.Fatalf("rc=%+v count=%d rarity=%s 合成选卡帧必须命中顶带快检以升级完整带截屏（零漏检）", rc, count, rarity)
				}
			}
		}
	}

	rc := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}

	// 验证极小窗口与未知槽数回退行为，以及空视图快速返回 false。
	if _, ok := ComputeMayhemCaptureBandForCount(MayhemRecognizerRect{W: 160, H: 120}, 3, nil); ok {
		t.Fatal("极小窗口不应返回有效 3 槽裁剪带")
	}
	if _, ok := ComputeMayhemCaptureProbeBand(MayhemRecognizerRect{W: 160, H: 120}, nil); ok {
		t.Fatal("极小窗口不应返回有效 Idle 顶带")
	}
	if bFallback, ok := ComputeMayhemCaptureBandForCount(rc, 0, nil); !ok {
		t.Fatal("槽数未知时应回退到完整并集带")
	} else if u, _ := ComputeMayhemCaptureUnionBand(rc, nil); bFallback != u {
		t.Fatalf("槽数未知回退带不等于并集带: got=%v want=%v", bFallback, u)
	}
	if mayhemProbeBandMayHaveCards(MayhemPixelView{}, rc, nil, nil) {
		t.Fatal("空像素视图不应命中顶带快检")
	}
}

func TestR327T32DIBPixelStoreReuseLargeSmallLargeNoOutOfBoundsPanic(t *testing.T) {
	rc := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	fullBand, okFull := ComputeMayhemCaptureUnionBand(rc, nil)
	band3, ok3 := ComputeMayhemCaptureBandForCount(rc, 3, nil)
	if !okFull || !ok3 {
		t.Fatalf("计算截屏带失败: full=%v band3=%v", okFull, ok3)
	}
	if band3.Dx() >= fullBand.Dx() {
		t.Fatalf("测试前提要求 3 槽窄带宽度小于完整并集带: band3=%v full=%v", band3, fullBand)
	}

	var store mayhemDIBPixelStore

	// 阶段 1（大）：首次 BitBlt 截取 3/4 槽完整并集带，记录 dibW/dibH 与缓冲容量。
	fullW, fullH := fullBand.Dx(), fullBand.Dy()
	fullNeed := fullW * fullH * 4
	bitbltLargeSrc := make([]byte, fullNeed)
	for i := 0; i < len(bitbltLargeSrc); i += 4 {
		bitbltLargeSrc[i], bitbltLargeSrc[i+1], bitbltLargeSrc[i+2], bitbltLargeSrc[i+3] = 80, 90, 100, 255
	}
	// 末尾像素涂上特殊亮度，验证恢复完整长度后底行末像素可读且不越界。
	bitbltLargeSrc[fullNeed-4], bitbltLargeSrc[fullNeed-3], bitbltLargeSrc[fullNeed-2], bitbltLargeSrc[fullNeed-1] = 200, 210, 220, 255

	store.dibW, store.dibH = fullW, fullH
	viewLarge1, ok := store.copyBitBltBytes(bitbltLargeSrc, fullBand)
	if !ok || len(viewLarge1.Pix) != fullNeed || len(viewLarge1.Pix) != viewLarge1.Stride*viewLarge1.Bounds.Dy() {
		t.Fatalf("首次大尺寸 BitBlt 视图异常: ok=%v len=%d want=%d", ok, len(viewLarge1.Pix), fullNeed)
	}
	initialCap := cap(store.pixelBuffer)

	// 阶段 2（小）：模拟 PrintWindow 截取较窄 3 槽带，缩短 pixelBuffer 长度且保持 dibW/dibH 不变。
	fullClientBGRA := make([]byte, rc.W*rc.H*4)
	for i := 0; i < len(fullClientBGRA); i += 4 {
		fullClientBGRA[i], fullClientBGRA[i+1], fullClientBGRA[i+2], fullClientBGRA[i+3] = 40, 50, 60, 255
	}
	viewSmall, ok := store.copyPrintWindowROI(fullClientBGRA, rc.W, rc.H, band3)
	smallNeed := band3.Dx() * band3.Dy() * 4
	if !ok || len(viewSmall.Pix) != smallNeed || len(store.pixelBuffer) != smallNeed {
		t.Fatalf("PrintWindow 窄带视图异常: ok=%v viewLen=%d bufLen=%d want=%d", ok, len(viewSmall.Pix), len(store.pixelBuffer), smallNeed)
	}
	if store.dibW != fullW || store.dibH != fullH {
		t.Fatalf("PrintWindow 不应改动既有 BitBlt DIB 尺寸: got=%dx%d want=%dx%d", store.dibW, store.dibH, fullW, fullH)
	}

	// 阶段 3（大）：切回 BitBlt 截同尺寸完整并集带（命中 dibW==fullW && dibH==fullH 快速路径）。
	// ensurePixelBufferLen 与 copyBitBltBytes 必须恢复完整长度，且复用既有容量零扩容。
	if n, ensureOK := store.ensurePixelBufferLen(fullW, fullH); !ensureOK || n != fullNeed || len(store.pixelBuffer) != fullNeed {
		t.Fatalf("快速路径 ensurePixelBufferLen 未恢复完整长度: ok=%v n=%d len=%d want=%d", ensureOK, n, len(store.pixelBuffer), fullNeed)
	}
	// 再次模拟缩短，单独验证 copyBitBltBytes 本身也能显式写回 pixelBuffer[:fullNeed]。
	store.pixelBuffer = store.pixelBuffer[:smallNeed]
	viewLarge2, ok := store.copyBitBltBytes(bitbltLargeSrc, fullBand)
	if !ok || len(viewLarge2.Pix) != fullNeed || len(viewLarge2.Pix) != viewLarge2.Stride*viewLarge2.Bounds.Dy() {
		t.Fatalf("切回大尺寸 BitBlt 视图长度错误: ok=%v len=%d want=%d", ok, len(viewLarge2.Pix), fullNeed)
	}
	if cap(store.pixelBuffer) != initialCap {
		t.Fatalf("大→小→大复用应零重新分配容量: got=%d want=%d", cap(store.pixelBuffer), initialCap)
	}

	// 实际访问底行末像素（pixelLumaInline 无边界检查）并执行正式门禁，确保零越界 panic 且读到正确像素。
	lastLuma := viewLarge2.pixelLumaInline(fullBand.Max.X-1, fullBand.Max.Y-1)
	if lastLuma < 200.0 {
		t.Fatalf("底行末像素亮度读数异常: got=%.2f, want >= 200", lastLuma)
	}
	gate := EvaluateMayhemGate(viewLarge2, rc, 1.0, nil, nil)
	if gate.BlackFrame {
		t.Fatalf("非黑大尺寸复用帧不应误判黑屏: %+v", gate)
	}

	// 阶段 4（防御）：偏短切片调用 makeMayhemBGRAView 必须被拦截拒绝。
	if _, shortOK := makeMayhemBGRAView(store.pixelBuffer[:smallNeed], fullBand); shortOK {
		t.Fatal("偏短切片不得通过 makeMayhemBGRAView 校验")
	}

	// 阶段 5（扩容）：切换到 2880x1800 更大完整带应安全扩容且不变式成立。
	hiRC := MayhemRecognizerRect{X: 0, Y: 0, W: 2880, H: 1800}
	hiBand, okHi := ComputeMayhemCaptureUnionBand(hiRC, nil)
	if !okHi {
		t.Fatal("ComputeMayhemCaptureUnionBand(2880x1800) failed")
	}
	hiNeed := hiBand.Dx() * hiBand.Dy() * 4
	hiSrc := make([]byte, hiNeed)
	hiSrc[hiNeed-4], hiSrc[hiNeed-3], hiSrc[hiNeed-2], hiSrc[hiNeed-1] = 180, 180, 180, 255
	viewHi, ok := store.copyBitBltBytes(hiSrc, hiBand)
	if !ok || len(viewHi.Pix) != hiNeed || viewHi.pixelLumaInline(hiBand.Max.X-1, hiBand.Max.Y-1) < 170.0 {
		t.Fatalf("切到更大分辨率扩容复用失败: ok=%v len=%d want=%d", ok, len(viewHi.Pix), hiNeed)
	}
}

func TestR327T32CaptureBackendStatePreferPrintWindowProbeSkipAndFullBandBlackCheck(t *testing.T) {
	rc := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	fullBand, _ := ComputeMayhemCaptureUnionBand(rc, nil)
	probeBand, _ := ComputeMayhemCaptureProbeBand(rc, nil)

	makeUniformView := func(band image.Rectangle, r, g, b uint8) MayhemPixelView {
		img := image.NewNRGBA(image.Rect(0, 0, band.Dx(), band.Dy()))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, 255
		}
		return NewMayhemPixelViewFromImage(img, band.Min)
	}
	cropView := func(full MayhemPixelView, band image.Rectangle) MayhemPixelView {
		img := image.NewNRGBA(image.Rect(0, 0, band.Dx(), band.Dy()))
		for y := band.Min.Y; y < band.Max.Y; y++ {
			for x := band.Min.X; x < band.Max.X; x++ {
				r, g, b, ok := full.PixelRGB(x, y)
				if ok {
					img.SetNRGBA(x-band.Min.X, y-band.Min.Y, color.NRGBA{R: r, G: g, B: b, A: 255})
				}
			}
		}
		return NewMayhemPixelViewFromImage(img, band.Min)
	}

	cardFullFrame := buildSyntheticPanelFrame(rc, 3, MayhemRarityGold, false, false, false)

	t.Run("preferPrintWindow时Idle跳过顶带快检直接截完整带_零二次PrintWindow", func(t *testing.T) {
		state := mayhemCaptureBackendState{engineName: "printwindow", preferPrintWindow: true}
		var pwCalls atomic.Int32
		var bitbltCalls atomic.Int32
		var mu sync.Mutex
		var seenBands []image.Rectangle

		view, engine, probeSkipped, ok := state.captureWithOps(
			rc,
			false,
			mayhemCaptureHint{Phase: MayhemPhaseIdle},
			nil,
			func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
				bitbltCalls.Add(1)
				return cropView(cardFullFrame, band), true
			},
			func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
				pwCalls.Add(1)
				mu.Lock()
				seenBands = append(seenBands, band)
				mu.Unlock()
				return cropView(cardFullFrame, band), true
			},
		)
		if !ok || probeSkipped || engine != "printwindow" {
			t.Fatalf("preferPrintWindow 截屏结果异常: ok=%v probeSkipped=%v engine=%s", ok, probeSkipped, engine)
		}
		if pwCalls.Load() != 1 || bitbltCalls.Load() != 0 {
			t.Fatalf("preferPrintWindow 下同帧只应调用 1 次 PrintWindow: pw=%d bitblt=%d", pwCalls.Load(), bitbltCalls.Load())
		}
		mu.Lock()
		gotBand := seenBands[0]
		mu.Unlock()
		if gotBand != fullBand || view.Bounds != fullBand {
			t.Fatalf("preferPrintWindow 应直接截完整并集带而非顶带: got=%v view=%v want=%v", gotBand, view.Bounds, fullBand)
		}
	})

	t.Run("Idle顶带未命中返回ProbeSkipped_不暴露残缺窄带", func(t *testing.T) {
		state := mayhemCaptureBackendState{engineName: "bitblt"}
		var bitbltCalls atomic.Int32

		view, engine, probeSkipped, ok := state.captureWithOps(
			rc,
			false,
			mayhemCaptureHint{Phase: MayhemPhaseIdle},
			nil,
			func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool) {
				bitbltCalls.Add(1)
				if band != probeBand || !useProbeDIB {
					t.Errorf("Idle 无卡帧应仅截顶带并使用 probeDIB: band=%v useProbe=%v", band, useProbeDIB)
				}
				return makeUniformView(band, 52, 58, 66), true
			},
			func(image.Rectangle, bool) (MayhemPixelView, bool) {
				t.Error("普通非黑无卡帧不应调用 PrintWindow")
				return MayhemPixelView{}, false
			},
		)
		if !ok || !probeSkipped || engine != "bitblt" || bitbltCalls.Load() != 1 {
			t.Fatalf("Idle 顶带未命中结果异常: ok=%v probeSkipped=%v engine=%s calls=%d", ok, probeSkipped, engine, bitbltCalls.Load())
		}
		if !view.Empty() || state.blackStreak != 0 {
			t.Fatalf("ProbeSkipped 不应暴露残缺窄带且 blackStreak=0: empty=%v blackStreak=%d", view.Empty(), state.blackStreak)
		}
	})

	t.Run("ForceFullBand为真时即使无黑屏连击也跳过顶带送完整带_复原后切回ProbeSkipped", func(t *testing.T) {
		state := mayhemCaptureBackendState{engineName: "bitblt"}
		var mu sync.Mutex
		var seenBands []image.Rectangle
		var seenProbeFlags []bool

		bitbltOp := func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool) {
			mu.Lock()
			seenBands = append(seenBands, band)
			seenProbeFlags = append(seenProbeFlags, useProbeDIB)
			mu.Unlock()
			return makeUniformView(band, 64, 70, 82), true
		}
		pwOp := func(image.Rectangle, bool) (MayhemPixelView, bool) {
			t.Error("非黑明亮画面不应调用 PrintWindow")
			return MayhemPixelView{}, false
		}

		// 第 1 帧：ForceFullBand=true，必须跳过顶带快检直接返回完整并集带，probeSkipped=false。
		view1, engine1, probeSkipped1, ok1 := state.captureWithOps(
			rc,
			false,
			mayhemCaptureHint{Phase: MayhemPhaseIdle, ForceFullBand: true},
			nil,
			bitbltOp,
			pwOp,
		)
		if !ok1 || probeSkipped1 || engine1 != "bitblt" || view1.Bounds != fullBand {
			t.Fatalf("ForceFullBand=true 应直接返回完整带: ok=%v probeSkipped=%v engine=%s bounds=%v want=%v", ok1, probeSkipped1, engine1, view1.Bounds, fullBand)
		}

		// 第 2 帧：ForceFullBand=false，应立即恢复轻量顶带快检并返回 probeSkipped=true。
		view2, engine2, probeSkipped2, ok2 := state.captureWithOps(
			rc,
			false,
			mayhemCaptureHint{Phase: MayhemPhaseIdle, ForceFullBand: false},
			nil,
			bitbltOp,
			pwOp,
		)
		if !ok2 || !probeSkipped2 || engine2 != "bitblt" || !view2.Empty() {
			t.Fatalf("ForceFullBand=false 应切回顶带快检: ok=%v probeSkipped=%v engine=%s empty=%v", ok2, probeSkipped2, engine2, view2.Empty())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seenBands) != 2 || seenBands[0] != fullBand || seenProbeFlags[0] || seenBands[1] != probeBand || !seenProbeFlags[1] {
			t.Fatalf("截屏带切换序列不符预期: bands=%v probeFlags=%v", seenBands, seenProbeFlags)
		}
	})

	t.Run("顶部约4%窄带局部发黑但完整带非黑_先用完整带复核且不误判黑屏", func(t *testing.T) {
		state := mayhemCaptureBackendState{engineName: "bitblt"}
		var bitbltCalls atomic.Int32
		var pwCalls atomic.Int32

		for i := 0; i < mayhemPrintWindowProbeEvery+1; i++ {
			view, engine, probeSkipped, ok := state.captureWithOps(
				rc,
				false,
				mayhemCaptureHint{Phase: MayhemPhaseIdle},
				nil,
				func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
					bitbltCalls.Add(1)
					if band == probeBand {
						// 顶部 4% 窄带全黑。
						return makeUniformView(band, 0, 0, 0), true
					}
					// 完整带大部分画面明亮非黑。
					return makeUniformView(band, 64, 70, 82), true
				},
				func(image.Rectangle, bool) (MayhemPixelView, bool) {
					pwCalls.Add(1)
					return MayhemPixelView{}, false
				},
			)
			if !ok || probeSkipped || engine != "bitblt" || view.Bounds != fullBand {
				t.Fatalf("第 %d 帧顶带黑复核结果异常: ok=%v probeSkipped=%v engine=%s bounds=%v", i, ok, probeSkipped, engine, view.Bounds)
			}
			if state.blackStreak != 0 || state.preferPrintWindow {
				t.Fatalf("第 %d 帧完整带非黑，严禁累加 blackStreak 或切 PrintWindow: streak=%d preferPW=%v", i, state.blackStreak, state.preferPrintWindow)
			}
		}
		if pwCalls.Load() != 0 {
			t.Fatalf("顶部局部暗黑绝不应误触发 PrintWindow 试探: pwCalls=%d", pwCalls.Load())
		}
		if bitbltCalls.Load() != int32((mayhemPrintWindowProbeEvery+1)*2) {
			t.Fatalf("每帧应先截顶带再以完整带复核: calls=%d", bitbltCalls.Load())
		}
	})

	t.Run("完整带连续5帧全黑触发PrintWindow救回完整带且当帧零延迟可用", func(t *testing.T) {
		state := mayhemCaptureBackendState{engineName: "bitblt"}
		var pwCalls atomic.Int32
		var pwBand image.Rectangle
		var mu sync.Mutex

		for i := 1; i <= mayhemPrintWindowProbeEvery; i++ {
			view, engine, probeSkipped, ok := state.captureWithOps(
				rc,
				false,
				mayhemCaptureHint{Phase: MayhemPhaseIdle},
				nil,
				func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
					return makeUniformView(band, 0, 0, 0), true
				},
				func(band image.Rectangle, _ bool) (MayhemPixelView, bool) {
					pwCalls.Add(1)
					mu.Lock()
					pwBand = band
					mu.Unlock()
					// PrintWindow 救回带海克斯卡片的完整非黑画面。
					return cropView(cardFullFrame, band), true
				},
			)
			if !ok || probeSkipped {
				t.Fatalf("第 %d 帧全黑流转不应 probeSkipped: ok=%v probeSkipped=%v", i, ok, probeSkipped)
			}
			if i < mayhemPrintWindowProbeEvery {
				if engine != "bitblt" || state.blackStreak != i || pwCalls.Load() != 0 {
					t.Fatalf("第 %d 帧应累加完整带黑屏计数: engine=%s streak=%d pw=%d", i, engine, state.blackStreak, pwCalls.Load())
				}
			} else {
				mu.Lock()
				gotPWBand := pwBand
				mu.Unlock()
				if engine != "printwindow" || !state.preferPrintWindow || state.blackStreak != 0 || pwCalls.Load() != 1 {
					t.Fatalf("第 5 帧应切到 printwindow 并清零黑屏计数: engine=%s preferPW=%v streak=%d pw=%d", engine, state.preferPrintWindow, state.blackStreak, pwCalls.Load())
				}
				if gotPWBand != fullBand || view.Bounds != fullBand {
					t.Fatalf("第 5 帧 PrintWindow 救回画面必须直接是完整带，避免白延迟 1 帧: pwBand=%v view=%v want=%v", gotPWBand, view.Bounds, fullBand)
				}
				gate := EvaluateMayhemGate(view, rc, 1.0, nil, nil)
				if gate.BlackFrame || !gate.Present || gate.CardCount != 3 {
					t.Fatalf("第 5 帧救回的完整带应直接通过正式门禁: %+v", gate)
				}
			}
		}
	})
}
