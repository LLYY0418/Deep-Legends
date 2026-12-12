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

	// 连续黑屏达到阈值后低频试探 PrintWindow，避免每帧分配客户区临时缓冲。
	mayhemPrintWindowProbeEvery = 5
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
	memDC       uintptr
	dibBitmap   uintptr
	prevBitmap  uintptr
	dibBits     unsafe.Pointer
	dibW        int
	dibH        int
	pixelBuffer []byte
}

func (d *mayhemWindowsDIB) release() {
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
	d.dibW = 0
	d.dibH = 0
	d.pixelBuffer = nil
}

func (d *mayhemWindowsDIB) ensure(screenDC uintptr, w, h int) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	if d.memDC != 0 && d.dibBitmap != 0 && d.dibBits != nil && d.dibW == w && d.dibH == h {
		return true
	}
	// 仅释放旧 GDI 句柄，保留 pixelBuffer 容量按需复用以减少堆分配。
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
	d.dibW = 0
	d.dibH = 0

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
	d.dibW = w
	d.dibH = h
	needBytes := w * h * 4
	if cap(d.pixelBuffer) < needBytes {
		d.pixelBuffer = make([]byte, needBytes)
	} else {
		d.pixelBuffer = d.pixelBuffer[:needBytes]
	}
	return true
}

type windowsMayhemCapturer struct {
	mu sync.Mutex

	// 双槽复用 DIB：probeDIB 专供 Idle 顶带快检，fullDIB 专供完整/3槽截屏带，避免切换时反复重建 GDI 对象。
	probeDIB mayhemWindowsDIB
	fullDIB  mayhemWindowsDIB

	hwndCache mayhemGameWindowCache
	metaCache mayhemGameMetaCache
	hint      mayhemCaptureHint

	engineName        string
	blackStreak       int
	preferPrintWindow bool
	printWindowProbed int
}

func newNativeMayhemCapturer() MayhemFrameCapturer {
	return &windowsMayhemCapturer{
		engineName: "bitblt",
		hint:       mayhemCaptureHint{Phase: MayhemPhaseIdle},
	}
}

func (c *windowsMayhemCapturer) EngineName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.engineName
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
	return pid, className, mayhemGameWindowCacheState{
		Alive:         true,
		PIDMatch:      true,
		ClassMatch:    true,
		Visible:       visible != 0,
		Minimized:     iconic != 0,
		HasClientArea: rectOK,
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
		func(cachedHWND uintptr, cachedPID uint32, cachedClass string) (mayhemGameWindowCacheState, bool) {
			var state mayhemGameWindowCacheState
			withPerMonitorDPIContext(func() {
				var phys MayhemWindowRect
				_, _, state, phys = mayhemInspectGameHWND(cachedHWND, cachedPID, nil, cachedClass)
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
				h := mayhemLocateWindow("RiotWindowClass", pids, false)
				if h == 0 {
					return
				}
				var phys MayhemWindowRect
				locatedPID, locatedClass, state, phys = mayhemInspectGameHWND(h, 0, pids, "")
				if !state.Alive || !state.PIDMatch {
					return
				}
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
	band, isProbe, bandOK := selectMayhemCaptureBand(gameRect, hint, geom)
	if !bandOK {
		frameMeta.CaptureMs = elapsedMs()
		return frameMeta, false, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	captureBand := func(targetBand image.Rectangle, dib *mayhemWindowsDIB) (MayhemPixelView, string, bool) {
		var capturedOK bool
		usedEngine := "bitblt"
		if c.preferPrintWindow {
			if c.captureViaPrintWindowLocked(hwnd, gameRect, targetBand, dib) {
				capturedOK = true
				usedEngine = "printwindow"
			} else {
				c.preferPrintWindow = false
			}
		}
		if !capturedOK {
			capturedOK = c.captureViaBitBltLocked(gameRect, targetBand, dib)
			usedEngine = "bitblt"
		}
		if !capturedOK {
			return MayhemPixelView{}, usedEngine, false
		}
		return MayhemPixelView{
			Pix:    dib.pixelBuffer,
			Stride: targetBand.Dx() * 4,
			Format: MayhemPixelBGRA,
			Bounds: targetBand,
		}, usedEngine, true
	}

	activeDIB := &c.fullDIB
	if isProbe {
		activeDIB = &c.probeDIB
	}
	view, usedEngine, capturedOK := captureBand(band, activeDIB)
	if !capturedOK {
		frameMeta.CaptureMs = elapsedMs()
		return frameMeta, false, nil
	}

	// Idle 顶带命中疑似高亮卡框时，同帧立即补截完整 3/4 槽并集带，零额外延迟进入 Appearing。
	if isProbe && !mayhemViewIsMostlyBlack(view) && mayhemProbeBandMayHaveCards(view, gameRect, geom, hint.GateCfg) {
		if fullBand, fullOK := ComputeMayhemCaptureUnionBand(gameRect, geom); fullOK {
			if fullView, fullEngine, fullCapOK := captureBand(fullBand, &c.fullDIB); fullCapOK {
				band = fullBand
				activeDIB = &c.fullDIB
				view = fullView
				usedEngine = fullEngine
			}
		}
	}

	// BitBlt 连续黑屏时自动试探 PrintWindow(PW_CLIENTONLY|PW_RENDERFULLCONTENT)，仅在确实拿到非黑画面时切换。
	if usedEngine == "bitblt" {
		if mayhemViewIsMostlyBlack(view) {
			c.blackStreak++
			if c.blackStreak%mayhemPrintWindowProbeEvery == 0 && !gameWin.ExclusiveFullscreen {
				c.printWindowProbed++
				if c.captureViaPrintWindowLocked(hwnd, gameRect, band, activeDIB) {
					altView := MayhemPixelView{
						Pix:    activeDIB.pixelBuffer,
						Stride: band.Dx() * 4,
						Format: MayhemPixelBGRA,
						Bounds: band,
					}
					if !mayhemViewIsMostlyBlack(altView) {
						c.preferPrintWindow = true
						c.blackStreak = 0
						usedEngine = "printwindow"
						view = altView
					}
				}
			}
		} else {
			c.blackStreak = 0
		}
	} else if mayhemViewIsMostlyBlack(view) {
		c.blackStreak++
		if c.blackStreak >= mayhemPrintWindowProbeEvery {
			c.preferPrintWindow = false
		}
	} else {
		c.blackStreak = 0
	}

	c.engineName = usedEngine
	frameMeta.View = view
	frameMeta.CaptureEngine = usedEngine
	frameMeta.CaptureMs = elapsedMs()
	return frameMeta, true, nil
}

func (c *windowsMayhemCapturer) captureViaBitBltLocked(gameRect MayhemRecognizerRect, band image.Rectangle, dib *mayhemWindowsDIB) bool {
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	w, h := band.Dx(), band.Dy()
	if !dib.ensure(screenDC, w, h) {
		return false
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
		return false
	}
	n := w * h * 4
	srcSlice := unsafe.Slice((*byte)(dib.dibBits), n)
	copy(dib.pixelBuffer[:n], srcSlice)
	return true
}

// captureViaPrintWindowLocked 仅在 BitBlt 连续黑屏时按需调用，截取游戏客户区后立刻只保留 band ROI 并释放临时客户区 DIB。
func (c *windowsMayhemCapturer) captureViaPrintWindowLocked(hwnd uintptr, gameRect MayhemRecognizerRect, band image.Rectangle, dib *mayhemWindowsDIB) bool {
	if hwnd == 0 || gameRect.W <= 0 || gameRect.H <= 0 || gameRect.W > 8192 || gameRect.H > 4320 {
		return false
	}
	if mayhemPrintWindow.Find() != nil {
		return false
	}
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	fullDC, _, _ := mayhemCreateCompatDC.Call(screenDC)
	if fullDC == 0 {
		return false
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
		return false
	}
	defer mayhemDeleteObject.Call(fullBmp)

	prev, _, _ := mayhemSelectObject.Call(fullDC, fullBmp)
	if prev == 0 {
		return false
	}
	defer mayhemSelectObject.Call(fullDC, prev)

	ok, _, _ := mayhemPrintWindow.Call(hwnd, fullDC, mayhemPWClientOnly|mayhemPWRenderFullContent)
	if ok == 0 {
		return false
	}

	fullStride := gameRect.W * 4
	roiW, roiH := band.Dx(), band.Dy()
	roiStride := roiW * 4
	needBytes := roiH * roiStride
	if cap(dib.pixelBuffer) < needBytes {
		dib.pixelBuffer = make([]byte, needBytes)
	} else {
		dib.pixelBuffer = dib.pixelBuffer[:needBytes]
	}

	fullSlice := unsafe.Slice((*byte)(fullBits), gameRect.H*fullStride)
	for row := 0; row < roiH; row++ {
		srcOff := (band.Min.Y+row)*fullStride + band.Min.X*4
		dstOff := row * roiStride
		copy(dib.pixelBuffer[dstOff:dstOff+roiStride], fullSlice[srcOff:srcOff+roiStride])
	}
	return true
}
