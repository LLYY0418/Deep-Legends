//go:build windows

package main

import (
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
