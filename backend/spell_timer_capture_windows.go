//go:build windows

package main

import (
	"image"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	stCapKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	stCapGetCurrentThread  = stCapKernel32.NewProc("GetCurrentThread")
	stCapSetThreadPriority = stCapKernel32.NewProc("SetThreadPriority")
)

const stThreadPriorityBelowNormal = ^uintptr(0) // -1 (THREAD_PRIORITY_BELOW_NORMAL)

// withSpellTimerLowPriorityThread 在锁定 OS 线程、设置 PER_MONITOR_AWARE_V2 并将优先级降为 BELOW_NORMAL 后执行 fn，
// 避免首次开 Tab 截面板与模板匹配影响游戏或按键采集线程，并保证物理像素坐标一致。
func withSpellTimerLowPriorityThread(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if mayhemSetThDPI.Find() == nil {
		prev, _, _ := mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAwareV2)
		if prev == 0 {
			prev, _, _ = mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAware)
		}
		if prev != 0 {
			defer mayhemSetThDPI.Call(prev)
		}
	}
	hThread, _, _ := stCapGetCurrentThread.Call()
	if hThread != 0 {
		stCapSetThreadPriority.Call(hThread, stThreadPriorityBelowNormal)
		defer stCapSetThreadPriority.Call(hThread, 0) // THREAD_PRIORITY_NORMAL
	}
	fn()
}

// spellTimerWindowInfo 描述游戏窗口的只读状态与客户区物理矩形。
type spellTimerWindowInfo struct {
	Found      bool
	Foreground bool
	Minimized  bool
	PID        uint32
	HWND       uintptr
	ClientRect MayhemWindowRect
}

// spellTimerCapturer 抽象游戏窗口探测与客户区局部截图，便于跨平台注入假实现测试。
type spellTimerCapturer interface {
	ProbeWindow() (spellTimerWindowInfo, bool)
	CaptureClientRect(rect image.Rectangle) (view MayhemPixelView, clientRect MayhemWindowRect, ok bool)
	Close()
}

// windowsSpellTimerCapturer 复用 mayhem_capture_windows.go / mayhem_window_windows.go 的 DIB、BitBlt 与 DPI 能力。
// 严格红线：不调用 OpenProcess、不调用 PrintWindow、仅对客户区需要的矩形做屏幕 DC BitBlt。
type windowsSpellTimerCapturer struct {
	mu           sync.Mutex
	dib          mayhemWindowsDIB
	cachedHWND   uintptr
	cachedPID    uint32
	lastClientRC MayhemWindowRect
}

func newNativeSpellTimerCapturer() spellTimerCapturer {
	return &windowsSpellTimerCapturer{}
}

func (c *windowsSpellTimerCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probeWindowLocked()
}

func (c *windowsSpellTimerCapturer) probeWindowLocked() (spellTimerWindowInfo, bool) {
	var info spellTimerWindowInfo
	found := false

	// 快速路径：校验已缓存的 HWND（O(1) 只读检查）
	if c.cachedHWND != 0 {
		withPerMonitorDPIContext(func() {
			pid, _, state, phys := mayhemInspectGameHWND(c.cachedHWND, c.cachedPID, nil, "RiotWindowClass")
			if state.Alive && state.PIDMatch && state.ClassMatch {
				fg, _, _ := mayhemGetFG.Call()
				info = spellTimerWindowInfo{
					Found:      true,
					Foreground: fg == c.cachedHWND,
					Minimized:  state.Minimized,
					PID:        pid,
					HWND:       c.cachedHWND,
					ClientRect: phys,
				}
				found = true
			}
		})
		if found {
			return info, true
		}
		c.cachedHWND = 0
		c.cachedPID = 0
	}

	// 冷路径：通过 Toolhelp32 进程名快照定位游戏主窗口（不调用 OpenProcess）
	pids, ok := mayhemProcessIDSet("League of Legends.exe")
	if !ok {
		return spellTimerWindowInfo{}, false
	}
	withPerMonitorDPIContext(func() {
		hwnd := mayhemLocateWindow("RiotWindowClass", pids, false)
		if hwnd == 0 {
			return
		}
		pid, _, state, phys := mayhemInspectGameHWND(hwnd, 0, pids, "RiotWindowClass")
		if !state.Alive || !state.PIDMatch || !state.ClassMatch {
			return
		}
		fg, _, _ := mayhemGetFG.Call()
		c.cachedHWND = hwnd
		c.cachedPID = pid
		info = spellTimerWindowInfo{
			Found:      true,
			Foreground: fg == hwnd,
			Minimized:  state.Minimized,
			PID:        pid,
			HWND:       hwnd,
			ClientRect: phys,
		}
		found = true
	})
	return info, found
}

// CaptureClientRect 仅截取游戏客户区内指定的 rect 区域（物理像素），使用屏幕 DC BitBlt，绝不使用 PrintWindow。
// 若窗口不可用、全黑或客户区尺寸/位置异常，返回 ok=false。
func (c *windowsSpellTimerCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	info, ok := c.probeWindowLocked()
	if !ok || !info.Found || info.Minimized || info.ClientRect.W <= 0 || info.ClientRect.H <= 0 {
		return MayhemPixelView{}, MayhemWindowRect{}, false
	}

	clientBounds := image.Rect(0, 0, info.ClientRect.W, info.ClientRect.H)
	crop := rect.Intersect(clientBounds)
	if crop.Empty() {
		return MayhemPixelView{}, info.ClientRect, false
	}

	w, h := crop.Dx(), crop.Dy()
	var view MayhemPixelView
	captured := false

	withPerMonitorDPIContext(func() {
		screenDC, _, _ := mayhemGetDC.Call(0)
		if screenDC == 0 {
			return
		}
		defer mayhemReleaseDC.Call(0, screenDC)

		if !c.dib.ensure(screenDC, w, h) {
			return
		}
		srcX := info.ClientRect.X + crop.Min.X
		srcY := info.ClientRect.Y + crop.Min.Y
		r1, _, _ := mayhemBitBlt.Call(
			c.dib.memDC,
			0, 0,
			uintptr(w), uintptr(h),
			screenDC,
			uintptr(srcX), uintptr(srcY),
			mayhemSRCCOPY,
		)
		if r1 == 0 {
			return
		}

		// 拷贝到独立缓冲，避免复用 DIB 时污染调用方持有的像素视图
		byteLen := w * h * 4
		src := unsafe.Slice((*byte)(c.dib.dibBits), byteLen)
		pix := make([]byte, byteLen)
		copy(pix, src)

		if spellTimerPixelsAllBlack(pix) {
			return
		}
		view = MayhemPixelView{
			Pix:    pix,
			Stride: w * 4,
			Format: MayhemPixelBGRA,
			Bounds: crop,
		}
		captured = true
	})

	if !captured {
		return MayhemPixelView{}, info.ClientRect, false
	}
	c.lastClientRC = info.ClientRect
	return view, info.ClientRect, true
}

func (c *windowsSpellTimerCapturer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dib.release()
	c.cachedHWND = 0
	c.cachedPID = 0
	c.lastClientRC = MayhemWindowRect{}
}

// spellTimerPixelsAllBlack 判断 BGRA 截图是否全黑（按失败处理）。
func spellTimerPixelsAllBlack(bgra []byte) bool {
	if len(bgra) < 4 {
		return true
	}
	for i := 0; i+2 < len(bgra); i += 4 {
		if bgra[i] != 0 || bgra[i+1] != 0 || bgra[i+2] != 0 {
			return false
		}
	}
	return true
}
