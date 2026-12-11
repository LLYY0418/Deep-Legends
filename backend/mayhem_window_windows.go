//go:build windows

package main

import (
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	mayhemGWLStyle     = ^uintptr(15) // GWL_STYLE (-16)
	mayhemGWLExStyle   = ^uintptr(19) // GWL_EXSTYLE (-20)
	mayhemGWHWNDNext   = 2
	mayhemMonitorNear  = 2 // MONITOR_DEFAULTTONEAREST
	mayhemMDTEffective = 0 // MDT_EFFECTIVE_DPI

	// SHQueryUserNotificationState 返回值：当前前台存在 Direct3D 独占全屏应用。
	mayhemQUNSRunningD3DFullScreen uint32 = 3

	// DPI_AWARENESS_CONTEXT 伪句柄常量（Win10 1607+）。
	mayhemDPIContextPerMonitorAware   = ^uintptr(2) // (DPI_AWARENESS_CONTEXT)-3
	mayhemDPIContextPerMonitorAwareV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
)

var (
	mayhemUser32   = windows.NewLazySystemDLL("user32.dll")
	mayhemShcore   = windows.NewLazySystemDLL("shcore.dll")
	mayhemShell32  = windows.NewLazySystemDLL("shell32.dll")
	mayhemFindWin  = mayhemUser32.NewProc("FindWindowW")
	mayhemTopWin   = mayhemUser32.NewProc("GetTopWindow")
	mayhemNextWin  = mayhemUser32.NewProc("GetWindow")
	mayhemGetClass = mayhemUser32.NewProc("GetClassNameW")
	mayhemGetPID   = mayhemUser32.NewProc("GetWindowThreadProcessId")
	mayhemGetFG    = mayhemUser32.NewProc("GetForegroundWindow")
	mayhemVisible  = mayhemUser32.NewProc("IsWindowVisible")
	mayhemIsWindow = mayhemUser32.NewProc("IsWindow")
	mayhemIconic   = mayhemUser32.NewProc("IsIconic")
	mayhemClientRC = mayhemUser32.NewProc("GetClientRect")
	mayhemToScreen = mayhemUser32.NewProc("ClientToScreen")
	mayhemWinLong  = mayhemUser32.NewProc("GetWindowLongW")
	mayhemMonFrom  = mayhemUser32.NewProc("MonitorFromWindow")
	mayhemMonInfo  = mayhemUser32.NewProc("GetMonitorInfoW")
	mayhemWinDPI   = mayhemUser32.NewProc("GetDpiForWindow")
	mayhemSetThDPI = mayhemUser32.NewProc("SetThreadDpiAwarenessContext")
	mayhemMonDPI   = mayhemShcore.NewProc("GetDpiForMonitor")
	mayhemQUNS     = mayhemShell32.NewProc("SHQueryUserNotificationState")
)

type mayhemWinRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type mayhemWinPoint struct {
	X int32
	Y int32
}

type mayhemWinMonitorInfo struct {
	CbSize    uint32
	RcMonitor mayhemWinRect
	RcWork    mayhemWinRect
	DwFlags   uint32
}

// withPerMonitorDPIContext 在当前 OS 线程上临时切换到 Per-Monitor DPI Aware V2（退回 V1），
// 确保 GetClientRect/ClientToScreen/GetDpiForWindow/GetMonitorInfoW 返回真实物理像素与有效 DPI，
// 退出时恢复原线程 DPI 上下文，不对进程产生全局副作用。
func withPerMonitorDPIContext(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var prev uintptr
	if mayhemSetThDPI.Find() == nil {
		prev, _, _ = mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAwareV2)
		if prev == 0 {
			prev, _, _ = mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAware)
		}
		if prev != 0 {
			defer mayhemSetThDPI.Call(prev)
		}
	}
	fn()
}

// mayhemProcessIDSet 通过只读 Toolhelp32 进程名快照收集指定进程名的 PID 集合。
// 严格不调用 OpenProcess，也不读取命令行或进程内存。
func mayhemProcessIDSet(processNames ...string) (map[uint32]bool, bool) {
	snapshot, err := nativeProcessSnapshot(false, processNames...)
	if err != nil || len(snapshot.ProcessIDs) == 0 {
		return nil, false
	}
	out := make(map[uint32]bool, len(snapshot.ProcessIDs))
	for _, pid := range snapshot.ProcessIDs {
		if pid != 0 {
			out[pid] = true
		}
	}
	return out, len(out) > 0
}

func mayhemWindowPID(hwnd uintptr) uint32 {
	var pid uint32
	mayhemGetPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid
}

func mayhemWindowClassName(hwnd uintptr) string {
	var buf [128]uint16
	n, _, _ := mayhemGetClass.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	if int(n) > len(buf) {
		n = uintptr(len(buf))
	}
	return windows.UTF16ToString(buf[:n])
}

func mayhemFindWindowByClass(className string) uintptr {
	ptr, err := windows.UTF16PtrFromString(className)
	if err != nil {
		return 0
	}
	hwnd, _, _ := mayhemFindWin.Call(uintptr(unsafe.Pointer(ptr)), 0)
	return hwnd
}

// mayhemLocateWindow 按 Z 序只读定位属于目标 PID 集合且优先匹配指定类名的顶层窗口。
// 使用 GetTopWindow + GetWindow(GW_HWNDNEXT) 遍历并设 4096 步上限（mayhemLocateWindowMaxSteps），零 syscall.NewCallback 分配；
// 优先返回可见且客户区非空的顶层主窗，避免误命中 0x0 隐藏辅助窗口。
func mayhemLocateWindow(preferredClass string, pids map[uint32]bool, requireClass bool) uintptr {
	if len(pids) == 0 {
		return 0
	}
	hasArea := func(hwnd uintptr) bool {
		var rc mayhemWinRect
		if ok, _, _ := mayhemClientRC.Call(hwnd, uintptr(unsafe.Pointer(&rc))); ok == 0 {
			return false
		}
		return (rc.Right-rc.Left) > 0 && (rc.Bottom-rc.Top) > 0
	}

	var fallbackPreferredIconic uintptr
	var fallbackPreferredHidden uintptr
	if preferredClass != "" {
		if direct := mayhemFindWindowByClass(preferredClass); direct != 0 && pids[mayhemWindowPID(direct)] {
			visible, _, _ := mayhemVisible.Call(direct)
			iconic, _, _ := mayhemIconic.Call(direct)
			if visible != 0 && iconic == 0 && hasArea(direct) {
				return direct
			}
			if iconic != 0 {
				fallbackPreferredIconic = direct
			} else {
				fallbackPreferredHidden = direct
			}
		}
	}

	var fallbackVisibleAny uintptr
	var fallbackIconicAny uintptr

	hwnd, _, _ := mayhemTopWin.Call(0)
	visited := make(map[uintptr]bool, 128)
	for step := 0; hwnd != 0 && step < mayhemLocateWindowMaxSteps; step++ {
		if visited[hwnd] {
			break
		}
		visited[hwnd] = true
		if pids[mayhemWindowPID(hwnd)] {
			visible, _, _ := mayhemVisible.Call(hwnd)
			iconic, _, _ := mayhemIconic.Call(hwnd)
			classMatch := preferredClass != "" && strings.EqualFold(mayhemWindowClassName(hwnd), preferredClass)
			if classMatch {
				if visible != 0 && iconic == 0 && hasArea(hwnd) {
					return hwnd
				}
				if iconic != 0 && fallbackPreferredIconic == 0 {
					fallbackPreferredIconic = hwnd
				} else if fallbackPreferredHidden == 0 {
					fallbackPreferredHidden = hwnd
				}
			} else if !requireClass {
				if visible != 0 && iconic == 0 && hasArea(hwnd) && fallbackVisibleAny == 0 {
					fallbackVisibleAny = hwnd
				} else if iconic != 0 && fallbackIconicAny == 0 {
					fallbackIconicAny = hwnd
				}
			}
		}
		hwnd, _, _ = mayhemNextWin.Call(hwnd, mayhemGWHWNDNext)
	}

	if fallbackPreferredIconic != 0 {
		return fallbackPreferredIconic
	}
	if !requireClass {
		if fallbackVisibleAny != 0 {
			return fallbackVisibleAny
		}
		if fallbackIconicAny != 0 {
			return fallbackIconicAny
		}
	}
	return fallbackPreferredHidden
}

func mayhemQueryClientRect(hwnd uintptr) (MayhemWindowRect, bool) {
	var rc mayhemWinRect
	ok, _, _ := mayhemClientRC.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	if ok == 0 {
		return MayhemWindowRect{}, false
	}
	w := int(rc.Right - rc.Left)
	h := int(rc.Bottom - rc.Top)
	if w <= 0 || h <= 0 {
		return MayhemWindowRect{}, false
	}
	pt := mayhemWinPoint{X: rc.Left, Y: rc.Top}
	ok, _, _ = mayhemToScreen.Call(hwnd, uintptr(unsafe.Pointer(&pt)))
	if ok == 0 {
		return MayhemWindowRect{}, false
	}
	return MayhemWindowRect{X: int(pt.X), Y: int(pt.Y), W: w, H: h}, true
}

// mayhemQueryMonitorInfo 只读查询窗口所在显示器的物理像素矩形与有效 DPI。
// 优先通过 GetDpiForMonitor(MDT_EFFECTIVE_DPI) 读取窗口所在显示器 DPI，
// 若 shcore 不可用或返回非法值，再回退至 GetDpiForWindow 与标准 96 DPI。
func mayhemQueryMonitorInfo(hwnd uintptr) (MayhemWindowRect, uint32, bool) {
	var monRect MayhemWindowRect
	var monDPI uint32
	hasMon := false
	if mon, _, _ := mayhemMonFrom.Call(hwnd, mayhemMonitorNear); mon != 0 {
		info := mayhemWinMonitorInfo{CbSize: uint32(unsafe.Sizeof(mayhemWinMonitorInfo{}))}
		if ok, _, _ := mayhemMonInfo.Call(mon, uintptr(unsafe.Pointer(&info))); ok != 0 {
			rect := MayhemWindowRect{
				X: int(info.RcMonitor.Left),
				Y: int(info.RcMonitor.Top),
				W: int(info.RcMonitor.Right - info.RcMonitor.Left),
				H: int(info.RcMonitor.Bottom - info.RcMonitor.Top),
			}
			if rect.Valid() {
				monRect = rect
				hasMon = true
			}
		}
		if mayhemMonDPI.Find() == nil {
			var dpiX, dpiY uint32
			hr, _, _ := mayhemMonDPI.Call(mon, mayhemMDTEffective, uintptr(unsafe.Pointer(&dpiX)), uintptr(unsafe.Pointer(&dpiY)))
			if hr == 0 && dpiX >= 48 && dpiX <= 960 {
				monDPI = dpiX
			}
		}
	}
	if monDPI == 0 && mayhemWinDPI.Find() == nil {
		if raw, _, _ := mayhemWinDPI.Call(hwnd); raw >= 48 && raw <= 960 {
			monDPI = uint32(raw)
		}
	}
	if monDPI == 0 {
		monDPI = MayhemStandardDPI
	}
	return monRect, monDPI, hasMon
}

// mayhemQueryD3DFullscreen 只读查询 Windows Shell 用户通知状态，返回 (是否 D3D 独占全屏, SHQUNS 结果是否明确可用)。
// 仅当 SHQueryUserNotificationState 存在且返回 S_OK (hr == 0) 时 qunsKnown 为 true。
func mayhemQueryD3DFullscreen() (d3dExclusive bool, qunsKnown bool) {
	if mayhemQUNS.Find() != nil {
		return false, false
	}
	var state uint32
	hr, _, _ := mayhemQUNS.Call(uintptr(unsafe.Pointer(&state)))
	if hr != 0 {
		return false, false
	}
	return state == mayhemQUNSRunningD3DFullScreen, true
}

// mayhemClientHWNDCache 缓存已定位的客户端主窗口句柄（R326 T22）。
// 选人叠加期间窗口几何每 150ms 复核一次，复用句柄可避免每轮重建 Toolhelp32 进程快照与遍历 Z 序。
var mayhemClientHWNDCache struct {
	mu   sync.Mutex
	hwnd uintptr
}

func mayhemStoreClientHWND(hwnd uintptr) {
	mayhemClientHWNDCache.mu.Lock()
	mayhemClientHWNDCache.hwnd = hwnd
	mayhemClientHWNDCache.mu.Unlock()
}

// mayhemCachedClientHWND 返回仍然有效的缓存句柄：窗口仍存在且类名仍为 RCLIENT；否则清空缓存返回 0。
func mayhemCachedClientHWND() uintptr {
	mayhemClientHWNDCache.mu.Lock()
	hwnd := mayhemClientHWNDCache.hwnd
	mayhemClientHWNDCache.mu.Unlock()
	if hwnd == 0 {
		return 0
	}
	if alive, _, _ := mayhemIsWindow.Call(hwnd); alive != 0 && strings.EqualFold(mayhemWindowClassName(hwnd), "RCLIENT") {
		return hwnd
	}
	mayhemStoreClientHWND(0)
	return 0
}

func nativeProbeLeagueClientWindow() (MayhemClientWindow, bool) {
	cached := mayhemCachedClientHWND()
	var pids map[uint32]bool
	if cached == 0 {
		var ok bool
		pids, ok = mayhemProcessIDSet("LeagueClientUx.exe", "LeagueClient.exe")
		if !ok {
			return MayhemClientWindow{}, false
		}
	}
	var result MayhemClientWindow
	found := false
	withPerMonitorDPIContext(func() {
		hwnd := cached
		if hwnd == 0 {
			hwnd = mayhemLocateWindow("RCLIENT", pids, true)
			if hwnd == 0 {
				return
			}
			mayhemStoreClientHWND(hwnd)
		}
		visible, _, _ := mayhemVisible.Call(hwnd)
		iconic, _, _ := mayhemIconic.Call(hwnd)
		fg, _, _ := mayhemGetFG.Call()
		monRect, rawDPI, _ := mayhemQueryMonitorInfo(hwnd)
		dpi, scale := normalizeMayhemDPI(rawDPI)

		result = MayhemClientWindow{
			Found:       true,
			Visible:     visible != 0,
			Minimized:   iconic != 0,
			Foreground:  fg == hwnd,
			DPI:         dpi,
			ScaleFactor: scale,
			MonitorRect: monRect,
		}
		if iconic == 0 {
			if phys, rectOK := mayhemQueryClientRect(hwnd); rectOK {
				dip, dipScale := ScaleMayhemRectToDIPOnMonitor(phys, monRect, dpi)
				result.ClientRect = phys
				result.ClientRectDip = dip
				result.ScaleFactor = dipScale
			}
		}
		found = true
	})
	return result, found
}

func nativeProbeLeagueGameWindow() (MayhemGameWindow, bool) {
	// 严格仅使用 Toolhelp32 进程名快照，绝不对游戏进程调用 OpenProcess。
	pids, ok := mayhemProcessIDSet("League of Legends.exe")
	if !ok {
		return MayhemGameWindow{}, false
	}
	var result MayhemGameWindow
	found := false
	withPerMonitorDPIContext(func() {
		hwnd := mayhemLocateWindow("RiotWindowClass", pids, false)
		if hwnd == 0 {
			return
		}
		visible, _, _ := mayhemVisible.Call(hwnd)
		iconic, _, _ := mayhemIconic.Call(hwnd)
		fg, _, _ := mayhemGetFG.Call()
		monRect, rawDPI, _ := mayhemQueryMonitorInfo(hwnd)
		dpi, scale := normalizeMayhemDPI(rawDPI)
		styleRaw, _, _ := mayhemWinLong.Call(hwnd, mayhemGWLStyle)
		exStyleRaw, _, _ := mayhemWinLong.Call(hwnd, mayhemGWLExStyle)

		var phys MayhemWindowRect
		var dip MayhemWindowRect
		if iconic == 0 {
			if rect, rectOK := mayhemQueryClientRect(hwnd); rectOK {
				phys = rect
				dip, scale = ScaleMayhemRectToDIPOnMonitor(phys, monRect, dpi)
			}
		}
		d3dExclusive, qunsKnown := mayhemQueryD3DFullscreen()
		mode, modeRaw, exclusive, heuristic := ClassifyMayhemGameWindowMode(
			phys,
			monRect,
			uint32(styleRaw),
			uint32(exStyleRaw),
			iconic != 0,
			fg == hwnd,
			d3dExclusive,
			qunsKnown,
		)

		result = MayhemGameWindow{
			Found:               true,
			Visible:             visible != 0,
			Minimized:           iconic != 0,
			Foreground:          fg == hwnd,
			DPI:                 dpi,
			ScaleFactor:         scale,
			ClientRect:          phys,
			ClientRectDip:       dip,
			MonitorRect:         monRect,
			WindowMode:          mode,
			WindowModeRaw:       modeRaw,
			ExclusiveFullscreen: exclusive,
			QUNSKnown:           qunsKnown,
			ExclusiveHeuristic:  heuristic,
		}
		found = true
	})
	return result, found
}
