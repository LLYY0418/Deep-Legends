//go:build windows

package main

import (
	"image"
	"runtime"
	"strings"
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

// spellTimerWindowCacheInvalidator 允许在窗口重绑时丢弃截图器缓存的旧句柄。
type spellTimerWindowCacheInvalidator interface {
	InvalidateWindowCache()
}

// spellTimerForegroundChecker 提供低开销只读前台窗口核对，用于 1Hz 窗口重绑与无信号自愈。
type spellTimerForegroundChecker interface {
	CheckForeground(boundHWND uintptr, boundPID uint32) (fgMatch bool, otherValid bool, other spellTimerWindowInfo)
}

// windowsSpellTimerCapturer 复用 mayhem_capture_windows.go / mayhem_window_windows.go 的 DIB、BitBlt 与 DPI 能力。
// 严格红线：不调用 OpenProcess、不调用 PrintWindow、仅对客户区需要的矩形做屏幕 DC BitBlt。
type windowsSpellTimerCapturer struct {
	mu               sync.Mutex
	dib              mayhemWindowsDIB
	cachedHWND       uintptr
	cachedPID        uint32
	lastClientRC     MayhemWindowRect
	isGameProcessPID func(uint32) bool // 测试可注入以放行当前测试进程 PID；为 nil 时查 Toolhelp32 League of Legends.exe
}

func newNativeSpellTimerCapturer() spellTimerCapturer {
	return &windowsSpellTimerCapturer{}
}

// InvalidateWindowCache 清空已缓存的游戏窗口句柄，强制下次探测重新按优先级选择有效窗口。
func (c *windowsSpellTimerCapturer) InvalidateWindowCache() {
	c.mu.Lock()
	c.cachedHWND = 0
	c.cachedPID = 0
	c.lastClientRC = MayhemWindowRect{}
	c.mu.Unlock()
}

// CheckForeground 执行 1Hz 只读前台核对：
// 当 GetForegroundWindow() == boundHWND 时仅做句柄比较立即返回，不做 Toolhelp32 进程快照、不截图。
func (c *windowsSpellTimerCapturer) CheckForeground(boundHWND uintptr, boundPID uint32) (fgMatch bool, otherValid bool, other spellTimerWindowInfo) {
	fg, _, _ := mayhemGetFG.Call()
	if boundHWND != 0 && fg == boundHWND {
		return true, false, spellTimerWindowInfo{}
	}
	if fg == 0 {
		return false, false, spellTimerWindowInfo{}
	}
	// 非 RiotWindowClass 前台窗口（桌面、浏览器等）在此直接短路，绝不做进程快照。
	if !strings.EqualFold(strings.TrimSpace(mayhemWindowClassName(fg)), "RiotWindowClass") {
		return false, false, spellTimerWindowInfo{}
	}
	visible, _, _ := mayhemVisible.Call(fg)
	iconic, _, _ := mayhemIconic.Call(fg)
	if visible == 0 || iconic != 0 {
		return false, false, spellTimerWindowInfo{}
	}
	fgPID := mayhemWindowPID(fg)
	if fgPID == 0 {
		return false, false, spellTimerWindowInfo{}
	}
	pidOK := false
	if c.isGameProcessPID != nil {
		pidOK = c.isGameProcessPID(fgPID)
	} else {
		if pids, ok := mayhemProcessIDSet("League of Legends.exe"); ok && pids[fgPID] {
			pidOK = true
		}
	}
	if !pidOK {
		return false, false, spellTimerWindowInfo{}
	}
	var phys MayhemWindowRect
	rectOK := false
	withPerMonitorDPIContext(func() {
		phys, rectOK = mayhemQueryClientRect(fg)
	})
	if !rectOK || phys.W <= 0 || phys.H <= 0 {
		return false, false, spellTimerWindowInfo{}
	}
	return false, true, spellTimerWindowInfo{
		Found:      true,
		Foreground: true,
		Minimized:  false,
		PID:        fgPID,
		HWND:       fg,
		ClientRect: phys,
	}
}

func (c *windowsSpellTimerCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probeWindowLocked()
}

// inspectValidSpellTimerWindowLocked 在已切 DPI 上下文内校验单个句柄是否为可见且客户区有效的 RiotWindowClass 窗口。
func (c *windowsSpellTimerCapturer) inspectValidWindow(hwnd uintptr, expectedPID uint32, pidMatchFn func(uint32) bool) (spellTimerWindowInfo, bool) {
	if hwnd == 0 {
		return spellTimerWindowInfo{}, false
	}
	alive, _, _ := mayhemIsWindow.Call(hwnd)
	if alive == 0 {
		return spellTimerWindowInfo{}, false
	}
	pid := mayhemWindowPID(hwnd)
	if pid == 0 {
		return spellTimerWindowInfo{}, false
	}
	if expectedPID != 0 {
		if pid != expectedPID {
			return spellTimerWindowInfo{}, false
		}
	} else if pidMatchFn != nil && !pidMatchFn(pid) {
		return spellTimerWindowInfo{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(mayhemWindowClassName(hwnd)), "RiotWindowClass") {
		return spellTimerWindowInfo{}, false
	}
	visible, _, _ := mayhemVisible.Call(hwnd)
	iconic, _, _ := mayhemIconic.Call(hwnd)
	// 隐藏或最小化窗口绝不作为有效窗口返回
	if visible == 0 || iconic != 0 {
		return spellTimerWindowInfo{}, false
	}
	phys, rectOK := mayhemQueryClientRect(hwnd)
	// 0 尺寸或无效客户区绝不作为有效窗口返回
	if !rectOK || phys.W <= 0 || phys.H <= 0 {
		return spellTimerWindowInfo{}, false
	}
	fg, _, _ := mayhemGetFG.Call()
	return spellTimerWindowInfo{
		Found:      true,
		Foreground: fg == hwnd,
		Minimized:  false,
		PID:        pid,
		HWND:       hwnd,
		ClientRect: phys,
	}, true
}

func (c *windowsSpellTimerCapturer) probeWindowLocked() (spellTimerWindowInfo, bool) {
	var info spellTimerWindowInfo
	found := false

	// 快速路径：校验已缓存的 HWND；一旦变为不可见、最小化或 0 尺寸立即作废并转入重查。
	if c.cachedHWND != 0 {
		withPerMonitorDPIContext(func() {
			if validInfo, ok := c.inspectValidWindow(c.cachedHWND, c.cachedPID, nil); ok {
				info = validInfo
				found = true
			}
		})
		if found {
			return info, true
		}
		c.cachedHWND = 0
		c.cachedPID = 0
	}

	// 冷路径：枚举属于游戏进程的 RiotWindowClass 窗口，按「前台且可见有效 > 可见且客户区有效」择优。
	var pidMatchFn func(uint32) bool
	if c.isGameProcessPID != nil {
		pidMatchFn = c.isGameProcessPID
	} else {
		pids, ok := mayhemProcessIDSet("League of Legends.exe")
		if !ok {
			return spellTimerWindowInfo{}, false
		}
		pidMatchFn = func(pid uint32) bool { return pids[pid] }
	}

	withPerMonitorDPIContext(func() {
		// 优先级 1：前台窗口本身就是可见且客户区有效的 RiotWindowClass 窗口
		fg, _, _ := mayhemGetFG.Call()
		if fg != 0 {
			if fgInfo, ok := c.inspectValidWindow(fg, 0, pidMatchFn); ok {
				c.cachedHWND = fgInfo.HWND
				c.cachedPID = fgInfo.PID
				info = fgInfo
				found = true
				return
			}
		}

		// 优先级 2：按 Z 序查找可见且客户区有效的 RiotWindowClass 窗口（跳过隐藏/最小化/0尺寸窗口）
		hwnd, _, _ := mayhemTopWin.Call(0)
		visited := make(map[uintptr]bool, 64)
		for step := 0; hwnd != 0 && step < mayhemLocateWindowMaxSteps; step++ {
			if visited[hwnd] {
				break
			}
			visited[hwnd] = true
			if candInfo, ok := c.inspectValidWindow(hwnd, 0, pidMatchFn); ok {
				c.cachedHWND = candInfo.HWND
				c.cachedPID = candInfo.PID
				info = candInfo
				found = true
				return
			}
			hwnd, _, _ = mayhemNextWin.Call(hwnd, mayhemGWHWNDNext)
		}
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

		// 计时器抓屏仅读取原生 dibBits 并拷贝到下方独立 pix，无需 Go 侧 pixelBuffer 冗余缓冲。
		if !c.dib.ensureNativeOnly(screenDC, w, h) {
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
