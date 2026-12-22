//go:build windows

package main

import (
	"image"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const (
	grGDIObjects  = 0
	grUserObjects = 1
)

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
	rasterizer := newNativeSpellTimerTextRasterizer()
	if closer, ok := rasterizer.(interface{ Close() }); ok {
		defer closer.Close()
	}

	// 预热一次窗口类注册与 GDI 初始化，避免首次静态初始化计入句柄增长
	warm := newNativeSpellTimerOverlay()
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
	warm.Show(image.Pt(0, 0), frame)
	time.Sleep(30 * time.Millisecond)
	warm.Hide()
	warm.Close()

	baseGDI, baseUser := settledProcessGUIHandles(0, 0)

	for i := 0; i < 5; i++ {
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
