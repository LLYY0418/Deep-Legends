//go:build windows

package main

import (
	"bytes"
	"fmt"
	"image"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const (
	grGDIObjects  = 0
	grUserObjects = 1
)

// Go 的主线程退不掉，窗口协程碰巧落在上面时会永久留下一个 USER 对象（全进程最多一个，不随开关次数增长）。
// 把主协程钉在主线程上，窗口协程就只会用到能真正退出的线程，下面才能要求「一个都不许多」。
func init() { runtime.LockOSThread() }

var stGetGuiResources = mayhemUser32.NewProc("GetGuiResources")

func currentProcessGUIHandles() (gdi, user uint32) {
	hProc := windows.CurrentProcess()
	g, _, _ := stGetGuiResources.Call(uintptr(hProc), grGDIObjects)
	u, _, _ := stGetGuiResources.Call(uintptr(hProc), grUserObjects)
	return uint32(g), uint32(u)
}

// settledProcessGUIHandles 等窗口线程真正退出后再取数：Close 返回时线程可能还差最后一步没退。
// 取窗口期内的最小值；真正的泄漏不会自己降回去，断言仍是「一个都不许多」。
func settledProcessGUIHandles(wantGDI, wantUser uint32) (gdi, user uint32) {
	gdi, user = currentProcessGUIHandles()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline) && (gdi > wantGDI || user > wantUser); {
		time.Sleep(20 * time.Millisecond)
		g, u := currentProcessGUIHandles()
		gdi, user = min(gdi, g), min(user, u)
	}
	return gdi, user
}

func TestSpellTimerWindowsOverlayHandleLeak(t *testing.T) {
	// 每个碰过 user32 的系统线程都会带一个 USER 对象；测试协程换线程会让计数跟着涨，所以固定在一个线程上量。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	rasterizer := newNativeSpellTimerTextRasterizer()
	if closer, ok := rasterizer.(interface{ Close() }); ok {
		defer closer.Close()
	}

	// 预热一次窗口类注册与 GDI 初始化，避免首次静态初始化计入句柄增长
	warm := newNativeSpellTimerOverlay()
	firstRender := time.Now()
	frame := renderSpellTimerOverlay(
		spellTimerPanel{cx: 1280, line: 406.4, s: 1.0},
		false, 2560, 1440,
		[]spellTimerRowCard{{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 520, Latest: 520, State: spellTimerCooling, Progress: 0.4, Remaining: 200},
			},
		}},
		nil,
		rasterizer,
	)
	if frame == nil {
		t.Fatalf("expected non-nil frame")
	}
	t.Logf("首次 GDI 绘制耗时 %s", time.Since(firstRender))
	warm.Show(image.Pt(0, 0), frame)
	time.Sleep(30 * time.Millisecond)
	warm.Hide()
	warm.Close()

	baseGDI, baseUser := settledProcessGUIHandles(0, 0)

	for i := 0; i < 30; i++ {
		ov := newNativeSpellTimerOverlay()
		ov.Show(image.Pt(0, 0), frame)
		time.Sleep(20 * time.Millisecond)
		ov.Hide()
		time.Sleep(10 * time.Millisecond)
		ov.Close()
	}

	afterGDI, afterUser := settledProcessGUIHandles(baseGDI, baseUser)
	if afterGDI > baseGDI {
		t.Fatalf("GDI handles leaked: before=%d after=%d", baseGDI, afterGDI)
	}
	if afterUser > baseUser {
		t.Fatalf("USER handles leaked: before=%d after=%d", baseUser, afterUser)
	}
}

func TestSpellTimerWindowsRasterizerCacheAndClose(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// 预热一次静态 GDI 初始化
	warm := newNativeSpellTimerTextRasterizer().(*windowsSpellTimerTextRasterizer)
	_, _, _ = warm.Rasterize("08:40", spellTimerTextStyle{SizePx: 18, Bold: true, Monospace: true})
	warm.Close()

	baseGDI, baseUser := settledProcessGUIHandles(0, 0)

	rast := newNativeSpellTimerTextRasterizer().(*windowsSpellTimerTextRasterizer)
	style := spellTimerTextStyle{SizePx: 18, Bold: true, Monospace: true}

	tCold := time.Now()
	a1, w1, h1 := rast.Rasterize("08:40", style)
	coldDur := time.Since(tCold)
	if len(a1) == 0 || w1 <= 0 || h1 <= 0 {
		t.Fatalf("expected non-empty rasterized alpha: w=%d h=%d len=%d", w1, h1, len(a1))
	}

	tWarm := time.Now()
	a2, w2, h2 := rast.Rasterize("08:40", style)
	warmDur := time.Since(tWarm)
	if w1 != w2 || h1 != h2 || !bytes.Equal(a1, a2) {
		t.Fatalf("cached rasterize mismatch: (%d,%d) vs (%d,%d)", w1, h1, w2, h2)
	}
	mw, mh := rast.Measure("08:40", style)
	if mw != w1 || mh != h1 {
		t.Fatalf("measure mismatch after rasterize: (%d,%d) vs (%d,%d)", mw, mh, w1, h1)
	}
	t.Logf("GDI Rasterize 冷=%s 热=%s", coldDur, warmDur)

	// 验证字体与光栅缓存有界淘汰不越界且不泄漏句柄
	for i := 0; i < spellTimerGDIMaxFontCache+4; i++ {
		st := spellTimerTextStyle{SizePx: 10 + i, Bold: i%2 == 0, Monospace: false}
		_, _, _ = rast.Rasterize(fmt.Sprintf("T%d", i), st)
	}
	rast.mu.Lock()
	fontCount := len(rast.fonts)
	rasterCount := len(rast.rasterCache)
	rast.mu.Unlock()
	if fontCount > spellTimerGDIMaxFontCache {
		t.Fatalf("font cache exceeded bound: %d > %d", fontCount, spellTimerGDIMaxFontCache)
	}
	if rasterCount > spellTimerGDIMaxRasterCache {
		t.Fatalf("raster cache exceeded bound: %d > %d", rasterCount, spellTimerGDIMaxRasterCache)
	}

	// 幂等 Close 且 Close 后调用不再分配 GDI 句柄
	rast.Close()
	rast.Close()
	if a, w, h := rast.Rasterize("08:40", style); a != nil || w != 0 || h != 0 {
		t.Fatalf("closed rasterizer should return empty result")
	}

	afterGDI, afterUser := settledProcessGUIHandles(baseGDI, baseUser)
	if afterGDI > baseGDI {
		t.Fatalf("GDI handles leaked after rasterizer Close: before=%d after=%d", baseGDI, afterGDI)
	}
	if afterUser > baseUser {
		t.Fatalf("USER handles leaked after rasterizer Close: before=%d after=%d", baseUser, afterUser)
	}
}
