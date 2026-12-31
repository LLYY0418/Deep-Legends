//go:build windows

package main

import (
	"image"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// R325 W3 T11 / R327 T32：Windows 游戏窗口客户区小区域内存截屏实现（BitBlt 主路径 + 连续黑屏时 PrintWindow 试探）。
// 安全红线（W3-contracts.md M4/M5）：
// 1. 仅使用只读 Toolhelp32 进程名快照与窗口只读 API 定位游戏客户区，严禁对游戏进程打开句柄、读内存或注入；
// 2. 仅截取游戏客户区内卡片上半区小区域 ROI，像素严格留在内存 DIB 缓冲，绝不落盘、绝不进日志；
// 3. 缓存经校验的游戏窗口句柄与低频显示器/QUNS 元数据，并在 Idle 期使用顶部窄带快检、Active 3 槽期裁剪至 3 槽带。

const (
	mayhemSRCCOPY             = 0x00CC0020
	mayhemDIBRGBColors        = 0
	mayhemBIRGB               = 0
	mayhemPWClientOnly        = 0x00000001
	mayhemPWRenderFullContent = 0x00000002
)

var (
	mayhemGdi32          = windows.NewLazySystemDLL("gdi32.dll")
	mayhemGetDC          = mayhemUser32.NewProc("GetDC")
	mayhemReleaseDC      = mayhemUser32.NewProc("ReleaseDC")
	mayhemPrintWindow    = mayhemUser32.NewProc("PrintWindow")
	mayhemCreateCompatDC = mayhemGdi32.NewProc("CreateCompatibleDC")
	mayhemDeleteDC       = mayhemGdi32.NewProc("DeleteDC")
	mayhemSelectObject   = mayhemGdi32.NewProc("SelectObject")
	mayhemDeleteObject   = mayhemGdi32.NewProc("DeleteObject")
	mayhemBitBlt         = mayhemGdi32.NewProc("BitBlt")
	mayhemCreateDIBSect  = mayhemGdi32.NewProc("CreateDIBSection")
)

type mayhemBitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type mayhemBitmapInfo struct {
	BmiHeader mayhemBitmapInfoHeader
	BmiColors [1]uint32
}

// mayhemWindowsDIB 维护单个可复用的 32bpp top-down DIBSection 与像素拷贝缓冲，避免在顶带与完整带之间频繁重建 GDI 对象。
type mayhemWindowsDIB struct {
	memDC      uintptr
	dibBitmap  uintptr
	prevBitmap uintptr
	dibBits    unsafe.Pointer
	mayhemDIBPixelStore
}

// releaseNative 仅释放原生 GDI 句柄并清空 dibBits，不改动 pixelBuffer 以便普通路径按需复用容量。
func (d *mayhemWindowsDIB) releaseNative() {
	if d.memDC != 0 && d.prevBitmap != 0 {
		mayhemSelectObject.Call(d.memDC, d.prevBitmap)
		d.prevBitmap = 0
	}
	if d.dibBitmap != 0 {
		mayhemDeleteObject.Call(d.dibBitmap)
		d.dibBitmap = 0
	}
	if d.memDC != 0 {
		mayhemDeleteDC.Call(d.memDC)
		d.memDC = 0
	}
	d.dibBits = nil
}

func (d *mayhemWindowsDIB) release() {
	d.releaseNative()
	d.mayhemDIBPixelStore.release()
}

// createNative 创建新的 32bpp top-down DIBSection 并选入兼容内存 DC；任意步骤失败时自动清理已创建的 GDI 对象。
func (d *mayhemWindowsDIB) createNative(screenDC uintptr, w, h int) bool {
	memDC, _, _ := mayhemCreateCompatDC.Call(screenDC)
	if memDC == 0 {
		return false
	}
	info := mayhemBitmapInfo{
		BmiHeader: mayhemBitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(mayhemBitmapInfoHeader{})),
			BiWidth:       int32(w),
			BiHeight:      -int32(h), // 负高度表示 top-down BGRA，直接对齐 MayhemPixelBGRA
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: mayhemBIRGB,
		},
	}
	var bits unsafe.Pointer
	bmp, _, _ := mayhemCreateDIBSect.Call(
		memDC,
		uintptr(unsafe.Pointer(&info)),
		mayhemDIBRGBColors,
		uintptr(unsafe.Pointer(&bits)),
		0,
		0,
	)
	if bmp == 0 || bits == nil {
		if bmp != 0 {
			mayhemDeleteObject.Call(bmp)
		}
		mayhemDeleteDC.Call(memDC)
		return false
	}
	prev, _, _ := mayhemSelectObject.Call(memDC, bmp)
	if prev == 0 {
		mayhemDeleteObject.Call(bmp)
		mayhemDeleteDC.Call(memDC)
		return false
	}
	d.memDC = memDC
	d.dibBitmap = bmp
	d.prevBitmap = prev
	d.dibBits = bits
	return true
}

func (d *mayhemWindowsDIB) ensureInternal(screenDC uintptr, w, h int, withPixelBuffer bool) bool {
	hasNative := d.memDC != 0 && d.dibBitmap != 0 && d.dibBits != nil
	return d.mayhemDIBPixelStore.ensureManagedDIB(
		hasNative,
		w,
		h,
		withPixelBuffer,
		d.releaseNative,
		func(nw, nh int) bool {
			return d.createNative(screenDC, nw, nh)
		},
	)
}

// ensure 维护原生 DIBSection 与可复用 Go 侧 pixelBuffer，保持 Mayhem 截屏路径兼容。
func (d *mayhemWindowsDIB) ensure(screenDC uintptr, w, h int) bool {
	return d.ensureInternal(screenDC, w, h, true)
}

// ensureNativeOnly 仅维护原生 DIBSection，不申请也不保留 Go 侧 pixelBuffer，供直接读写 dibBits 的计时器路径使用。
func (d *mayhemWindowsDIB) ensureNativeOnly(screenDC uintptr, w, h int) bool {
	return d.ensureInternal(screenDC, w, h, false)
}

type windowsMayhemCapturer struct {
	mu sync.Mutex

	// 双槽复用 DIB：probeDIB 专供 Idle 顶带快检，fullDIB 专供完整/3槽截屏带，避免切换时反复重建 GDI 对象。
	probeDIB mayhemWindowsDIB
	fullDIB  mayhemWindowsDIB

	hwndCache mayhemGameWindowCache
	metaCache mayhemGameMetaCache
	hint      mayhemCaptureHint
	backend   mayhemCaptureBackendState
}

func newNativeMayhemCapturer() MayhemFrameCapturer {
	return &windowsMayhemCapturer{
		hint:    mayhemCaptureHint{Phase: MayhemPhaseIdle},
		backend: mayhemCaptureBackendState{engineName: "bitblt"},
	}
}

func (c *windowsMayhemCapturer) EngineName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.backend.engineName == "" {
		return "bitblt"
	}
	return c.backend.engineName
}

func (c *windowsMayhemCapturer) SetCaptureHint(hint mayhemCaptureHint) {
	c.mu.Lock()
	c.hint = hint
	c.mu.Unlock()
}

func (c *windowsMayhemCapturer) currentHint() mayhemCaptureHint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hint
}

func (c *windowsMayhemCapturer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probeDIB.release()
	c.fullDIB.release()
	c.hwndCache.reset()
	c.metaCache.reset()
}

// mayhemInspectGameHWND 在调用方已切换的 DPI 上下文内，对单个游戏窗口句柄执行 O(1) 只读校验并读取客户区物理矩形。
func mayhemInspectGameHWND(hwnd uintptr, expectedPID uint32, expectedPIDs map[uint32]bool, expectedClass string) (uint32, string, mayhemGameWindowCacheState, MayhemWindowRect) {
	if hwnd == 0 {
		return 0, "", mayhemGameWindowCacheState{}, MayhemWindowRect{}
	}
	alive, _, _ := mayhemIsWindow.Call(hwnd)
	if alive == 0 {
		return 0, "", mayhemGameWindowCacheState{Alive: false}, MayhemWindowRect{}
	}
	pid := mayhemWindowPID(hwnd)
	pidMatch := false
	if expectedPID != 0 {
		pidMatch = pid == expectedPID
	} else {
		pidMatch = pid != 0 && expectedPIDs[pid]
	}
	if !pidMatch {
		return pid, "", mayhemGameWindowCacheState{Alive: true, PIDMatch: false}, MayhemWindowRect{}
	}
	className := mayhemWindowClassName(hwnd)
	classMatch := expectedClass == "" || strings.EqualFold(strings.TrimSpace(className), strings.TrimSpace(expectedClass))
	if !classMatch {
		return pid, className, mayhemGameWindowCacheState{Alive: true, PIDMatch: true, ClassMatch: false}, MayhemWindowRect{}
	}
	visible, _, _ := mayhemVisible.Call(hwnd)
	iconic, _, _ := mayhemIconic.Call(hwnd)
	var phys MayhemWindowRect
	rectOK := false
	if iconic == 0 {
		phys, rectOK = mayhemQueryClientRect(hwnd)
	}
	hasValidClientArea := rectOK && phys.W >= mayhemGameWindowMinClientW && phys.H >= mayhemGameWindowMinClientH
	return pid, className, mayhemGameWindowCacheState{
		Alive:         true,
		PIDMatch:      true,
		ClassMatch:    true,
		Visible:       visible != 0,
		Minimized:     iconic != 0,
		HasClientArea: hasValidClientArea,
	}, phys
}

// mayhemBuildGameWindowForCapture 结合低频缓存的显示器 DPI 与 QUNS 状态组装游戏窗口元信息，减少每帧高开销系统调用。
func mayhemBuildGameWindowForCapture(now time.Time, hwnd uintptr, state mayhemGameWindowCacheState, phys MayhemWindowRect, meta *mayhemGameMetaCache) MayhemGameWindow {
	fg, _, _ := mayhemGetFG.Call()
	isFG := fg == hwnd
	var monRect MayhemWindowRect
	var rawDPI uint32
	if meta != nil {
		monRect, rawDPI = meta.queryMonitor(now, hwnd, phys, func() (MayhemWindowRect, uint32, bool) {
			return mayhemQueryMonitorInfo(hwnd)
		})
	} else {
		monRect, rawDPI, _ = mayhemQueryMonitorInfo(hwnd)
	}
	dpi, scale := normalizeMayhemDPI(rawDPI)
	styleRaw, _, _ := mayhemWinLong.Call(hwnd, mayhemGWLStyle)
	exStyleRaw, _, _ := mayhemWinLong.Call(hwnd, mayhemGWLExStyle)

	var d3dExclusive, qunsKnown bool
	if meta != nil {
		d3dExclusive, qunsKnown = meta.queryQUNS(now, hwnd, isFG, mayhemQueryD3DFullscreen)
	} else {
		d3dExclusive, qunsKnown = mayhemQueryD3DFullscreen()
	}
	mode, modeRaw, exclusive, heuristic := ClassifyMayhemGameWindowMode(
		phys,
		monRect,
		uint32(styleRaw),
		uint32(exStyleRaw),
		state.Minimized,
		isFG,
		d3dExclusive,
		qunsKnown,
	)
	return MayhemGameWindow{
		Found:               true,
		Visible:             state.Visible,
		Minimized:           state.Minimized,
		Foreground:          isFG,
		DPI:                 dpi,
		ScaleFactor:         scale,
		ClientRect:          phys,
		MonitorRect:         monRect,
		WindowMode:          mode,
		WindowModeRaw:       modeRaw,
		ExclusiveFullscreen: exclusive,
		QUNSKnown:           qunsKnown,
		ExclusiveHeuristic:  heuristic,
	}
}

// locateGameWindowCached 优先命中已校验游戏窗口句柄缓存（零 Toolhelp32 快照、零顶层窗口枚举），失效时自动重查。
func locateGameWindowCached(now time.Time, cache *mayhemGameWindowCache, meta *mayhemGameMetaCache) (hwnd uintptr, gameWin MayhemGameWindow, ok bool) {
	if cache == nil {
		var tmp mayhemGameWindowCache
		cache = &tmp
	}
	var resolvedWin MayhemGameWindow
	var resolvedOK bool

	resolvedHWND, _, _, found := cache.resolve(
		func(cachedHWND uintptr, cachedPID uint32, _ string) (mayhemGameWindowCacheState, bool) {
			var state mayhemGameWindowCacheState
			withPerMonitorDPIContext(func() {
				var phys MayhemWindowRect
				// 缓存校验严格限定 RiotWindowClass 主窗类名，杜绝辅助窗留存缓存。
				_, _, state, phys = mayhemInspectGameHWND(cachedHWND, cachedPID, nil, mayhemGameWindowMainClass)
				if !shouldInvalidateMayhemGameHWNDCache(state) {
					resolvedWin = mayhemBuildGameWindowForCapture(now, cachedHWND, state, phys, meta)
					resolvedOK = true
				}
			})
			return state, true
		},
		func() (uintptr, uint32, string, mayhemGameWindowCacheState, bool) {
			pids, foundPID := mayhemProcessIDSet("League of Legends.exe")
			if !foundPID {
				return 0, 0, "", mayhemGameWindowCacheState{}, false
			}
			var locatedHWND uintptr
			var locatedPID uint32
			var locatedClass string
			var state mayhemGameWindowCacheState
			located := false
			withPerMonitorDPIContext(func() {
				h := mayhemLocateWindow(mayhemGameWindowMainClass, pids, false)
				if h == 0 {
					return
				}
				var phys MayhemWindowRect
				locatedPID, locatedClass, state, phys = mayhemInspectGameHWND(h, 0, pids, "")
				if !state.Alive || !state.PIDMatch {
					return
				}
				// requireClass=false 兜底命中的非 RiotWindowClass 辅助窗仅作当帧使用，明确标为 ClassMatch=false 禁止入缓存。
				state.ClassMatch = isMayhemGameMainWindowClass(locatedClass)
				locatedHWND = h
				resolvedWin = mayhemBuildGameWindowForCapture(now, h, state, phys, meta)
				resolvedOK = true
				located = true
			})
			return locatedHWND, locatedPID, locatedClass, state, located
		},
	)
	if !found || !resolvedOK {
		return 0, MayhemGameWindow{}, false
	}
	return resolvedHWND, resolvedWin, true
}

var (
	mayhemDefaultGameHWNDCache mayhemGameWindowCache
	mayhemDefaultGameMetaCache mayhemGameMetaCache
)

// locateGameWindowForCapture 保留原有入口签名，内部复用包级只读句柄与元数据缓存。
func locateGameWindowForCapture() (hwnd uintptr, gameWin MayhemGameWindow, ok bool) {
	return locateGameWindowCached(time.Now(), &mayhemDefaultGameHWNDCache, &mayhemDefaultGameMetaCache)
}

func (c *windowsMayhemCapturer) Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	start := time.Now()
	elapsedMs := func() float64 {
		return float64(time.Since(start).Microseconds()) / 1000.0
	}

	hwnd, gameWin, ok := locateGameWindowCached(start, &c.hwndCache, &c.metaCache)
	if !ok || !gameWin.Found {
		return MayhemCapturedFrame{CaptureEngine: c.EngineName(), CaptureMs: elapsedMs()}, false, nil
	}
	gameRect := MayhemRecognizerRect{
		X: gameWin.ClientRect.X,
		Y: gameWin.ClientRect.Y,
		W: gameWin.ClientRect.W,
		H: gameWin.ClientRect.H,
	}
	frameMeta := MayhemCapturedFrame{
		GameRect:      gameRect,
		DPIScale:      gameWin.ScaleFactor,
		WindowMode:    gameWin.WindowMode,
		WindowFound:   true,
		Minimized:     gameWin.Minimized,
		Foreground:    gameWin.Foreground,
		CaptureEngine: c.EngineName(),
	}
	if !gameWin.Visible || gameWin.Minimized || !gameWin.ClientRect.Valid() {
		frameMeta.CaptureMs = elapsedMs()
		return frameMeta, false, nil
	}

	hint := c.currentHint()

	c.mu.Lock()
	defer c.mu.Unlock()

	selectDIB := func(useProbeDIB bool) *mayhemWindowsDIB {
		if useProbeDIB {
			return &c.probeDIB
		}
		return &c.fullDIB
	}

	capRes := c.backend.captureWithOpsResult(
		gameRect,
		gameWin.ExclusiveFullscreen,
		hint,
		geom,
		func(targetBand image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool) {
			return c.captureViaBitBltLocked(gameRect, targetBand, selectDIB(useProbeDIB))
		},
		func(targetBand image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool) {
			return c.captureViaPrintWindowLocked(hwnd, gameRect, targetBand, selectDIB(useProbeDIB))
		},
	)
	if !capRes.captured {
		frameMeta.CaptureEngine = capRes.usedEngine
		frameMeta.CaptureMs = elapsedMs()
		return frameMeta, false, nil
	}

	frameMeta.View = capRes.view
	frameMeta.ProbeSkipped = capRes.probeSkipped
	frameMeta.ProbeHit = capRes.probeHit
	frameMeta.ProbeCardCount = capRes.probeCardCount
	frameMeta.CaptureEngine = capRes.usedEngine
	frameMeta.CaptureMs = elapsedMs()
	return frameMeta, true, nil
}

func (c *windowsMayhemCapturer) captureViaBitBltLocked(gameRect MayhemRecognizerRect, band image.Rectangle, dib *mayhemWindowsDIB) (MayhemPixelView, bool) {
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return MayhemPixelView{}, false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	w, h := band.Dx(), band.Dy()
	if !dib.ensure(screenDC, w, h) {
		return MayhemPixelView{}, false
	}
	srcX := gameRect.X + band.Min.X
	srcY := gameRect.Y + band.Min.Y
	ok, _, _ := mayhemBitBlt.Call(
		dib.memDC,
		0,
		0,
		uintptr(w),
		uintptr(h),
		screenDC,
		uintptr(srcX),
		uintptr(srcY),
		mayhemSRCCOPY,
	)
	if ok == 0 {
		return MayhemPixelView{}, false
	}
	needBytes, lenOK := dib.ensurePixelBufferLen(w, h)
	if !lenOK {
		return MayhemPixelView{}, false
	}
	srcSlice := unsafe.Slice((*byte)(dib.dibBits), needBytes)
	return dib.copyBitBltBytes(srcSlice, band)
}

// captureViaPrintWindowLocked 仅在 BitBlt 连续黑屏时按需调用，截取游戏客户区后立刻只保留 band ROI 并释放临时客户区 DIB。
func (c *windowsMayhemCapturer) captureViaPrintWindowLocked(hwnd uintptr, gameRect MayhemRecognizerRect, band image.Rectangle, dib *mayhemWindowsDIB) (MayhemPixelView, bool) {
	if hwnd == 0 || gameRect.W <= 0 || gameRect.H <= 0 || gameRect.W > 8192 || gameRect.H > 4320 {
		return MayhemPixelView{}, false
	}
	if mayhemPrintWindow.Find() != nil {
		return MayhemPixelView{}, false
	}
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return MayhemPixelView{}, false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	fullDC, _, _ := mayhemCreateCompatDC.Call(screenDC)
	if fullDC == 0 {
		return MayhemPixelView{}, false
	}
	defer mayhemDeleteDC.Call(fullDC)

	info := mayhemBitmapInfo{
		BmiHeader: mayhemBitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(mayhemBitmapInfoHeader{})),
			BiWidth:       int32(gameRect.W),
			BiHeight:      -int32(gameRect.H),
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: mayhemBIRGB,
		},
	}
	var fullBits unsafe.Pointer
	fullBmp, _, _ := mayhemCreateDIBSect.Call(
		fullDC,
		uintptr(unsafe.Pointer(&info)),
		mayhemDIBRGBColors,
		uintptr(unsafe.Pointer(&fullBits)),
		0,
		0,
	)
	if fullBmp == 0 || fullBits == nil {
		if fullBmp != 0 {
			mayhemDeleteObject.Call(fullBmp)
		}
		return MayhemPixelView{}, false
	}
	defer mayhemDeleteObject.Call(fullBmp)

	prev, _, _ := mayhemSelectObject.Call(fullDC, fullBmp)
	if prev == 0 {
		return MayhemPixelView{}, false
	}
	defer mayhemSelectObject.Call(fullDC, prev)

	ok, _, _ := mayhemPrintWindow.Call(hwnd, fullDC, mayhemPWClientOnly|mayhemPWRenderFullContent)
	if ok == 0 {
		return MayhemPixelView{}, false
	}

	fullStride := gameRect.W * 4
	fullSlice := unsafe.Slice((*byte)(fullBits), gameRect.H*fullStride)
	return dib.copyPrintWindowROI(fullSlice, gameRect.W, gameRect.H, band)
}
