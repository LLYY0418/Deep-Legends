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
		{X: 0, Y: 0, W: 1920, H: 1080},
		{X: 0, Y: 0, W: 2878, H: 1798},
		{X: 0, Y: 0, W: 3440, H: 1440},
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
		probeBand, okP := ComputeMayhemCaptureProbeBand(rc, nil)
		if !okP {
			t.Fatalf("ComputeMayhemCaptureProbeBand(%+v) failed", rc)
		}

		clientBounds := image.Rect(0, 0, rc.W, rc.H)
		if !band3.In(clientBounds) || !probeBand.In(clientBounds) {
			t.Fatalf("裁剪带超出客户区: band3=%v probe=%v client=%v", band3, probeBand, clientBounds)
		}

		unionArea := unionBand.Dx() * unionBand.Dy()
		band3Area := band3.Dx() * band3.Dy()
		probeArea := probeBand.Dx() * probeBand.Dy()
		// Active 3 槽裁剪带相比 3/4 并集至少减少 20% 面积。
		if float64(band3Area) >= float64(unionArea)*0.80 {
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

		// 验证 selectMayhemCaptureBand 阶段分派。
		bIdle, isProbeIdle, okIdle := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseIdle}, nil)
		if !okIdle || !isProbeIdle || bIdle != probeBand {
			t.Fatalf("Idle 阶段应选择顶带快检: band=%v isProbe=%v ok=%v", bIdle, isProbeIdle, okIdle)
		}
		bAct3, isProbeAct3, okAct3 := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseActive, ActiveCardCount: 3}, nil)
		if !okAct3 || isProbeAct3 || bAct3 != band3 {
			t.Fatalf("Active 3 槽阶段应选择 3 槽裁剪带: band=%v isProbe=%v ok=%v", bAct3, isProbeAct3, okAct3)
		}
		bApp, isProbeApp, okApp := selectMayhemCaptureBand(rc, mayhemCaptureHint{Phase: MayhemPhaseAppearing}, nil)
		if !okApp || isProbeApp || bApp != unionBand {
			t.Fatalf("Appearing 阶段应选择完整并集带: band=%v isProbe=%v ok=%v", bApp, isProbeApp, okApp)
		}
	}

	// 验证 Idle 顶带预检零漏检（覆盖 3/4 槽与银/金/棱彩）与普通战场低误报。
	rc := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	probeBand, _ := ComputeMayhemCaptureProbeBand(rc, nil)

	cropToProbe := func(full MayhemPixelView) MayhemPixelView {
		img := image.NewNRGBA(image.Rect(0, 0, probeBand.Dx(), probeBand.Dy()))
		for y := probeBand.Min.Y; y < probeBand.Max.Y; y++ {
			for x := probeBand.Min.X; x < probeBand.Max.X; x++ {
				r, g, b, ok := full.PixelRGB(x, y)
				if ok {
					img.SetNRGBA(x-probeBand.Min.X, y-probeBand.Min.Y, color.NRGBA{R: r, G: g, B: b, A: 255})
				}
			}
		}
		return NewMayhemPixelViewFromImage(img, probeBand.Min)
	}

	// 普通均匀灰色战斗画面不应触发完整截屏升级。
	plainImg := image.NewNRGBA(image.Rect(0, 0, probeBand.Dx(), probeBand.Dy()))
	for i := 0; i < len(plainImg.Pix); i += 4 {
		plainImg.Pix[i], plainImg.Pix[i+1], plainImg.Pix[i+2], plainImg.Pix[i+3] = 48, 52, 60, 255
	}
	plainView := NewMayhemPixelViewFromImage(plainImg, probeBand.Min)
	if mayhemProbeBandMayHaveCards(plainView, rc, nil, nil) {
		t.Fatal("普通均匀战场画面不应命中顶带快检")
	}

	for _, count := range []int{3, 4} {
		for _, rarity := range []string{MayhemRaritySilver, MayhemRarityGold, MayhemRarityPrismatic} {
			full := buildSyntheticPanelFrame(rc, count, rarity, false, true, false)
			probeView := cropToProbe(full)
			if !mayhemProbeBandMayHaveCards(probeView, rc, nil, nil) {
				t.Fatalf("count=%d rarity=%s 合成选卡帧必须命中顶带快检以升级完整带截屏（零漏检）", count, rarity)
			}
		}
	}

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
