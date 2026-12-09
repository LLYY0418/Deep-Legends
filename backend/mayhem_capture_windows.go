//go:build windows

package main

import (
	"image"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// R325 W3 T11：Windows 游戏窗口客户区小区域内存截屏实现（BitBlt 主路径 + 连续黑屏时 PrintWindow 试探）。
// 安全红线（W3-contracts.md M4/M5）：
// 1. 仅使用只读 Toolhelp32 进程名快照与窗口只读 API 定位游戏客户区，严禁对游戏进程调用 OpenProcess、读内存或注入；
// 2. 仅截取游戏客户区内卡片上半区小区域 ROI，像素严格留在内存 DIB 缓冲，绝不落盘、绝不进日志。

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

type windowsMayhemCapturer struct {
	mu sync.Mutex

	// 复用的 ROI 内存 DC 与 32bpp top-down DIBSection（仅在尺寸变化或关闭时重建，零每帧堆分配）。
	memDC       uintptr
	dibBitmap   uintptr
	prevBitmap  uintptr
	dibBits     unsafe.Pointer
	dibW        int
	dibH        int
	pixelBuffer []byte

	engineName        string
	blackStreak       int
	preferPrintWindow bool
	printWindowProbed int
}

func newNativeMayhemCapturer() MayhemFrameCapturer {
	return &windowsMayhemCapturer{
		engineName: "bitblt",
	}
}

func (c *windowsMayhemCapturer) EngineName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.engineName
}

func (c *windowsMayhemCapturer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseDIBLocked()
	c.pixelBuffer = nil
}

func (c *windowsMayhemCapturer) releaseDIBLocked() {
	if c.memDC != 0 && c.prevBitmap != 0 {
		mayhemSelectObject.Call(c.memDC, c.prevBitmap)
		c.prevBitmap = 0
	}
	if c.dibBitmap != 0 {
		mayhemDeleteObject.Call(c.dibBitmap)
		c.dibBitmap = 0
	}
	if c.memDC != 0 {
		mayhemDeleteDC.Call(c.memDC)
		c.memDC = 0
	}
	c.dibBits = nil
	c.dibW = 0
	c.dibH = 0
}

func (c *windowsMayhemCapturer) ensureDIBLocked(screenDC uintptr, w, h int) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	if c.memDC != 0 && c.dibBitmap != 0 && c.dibBits != nil && c.dibW == w && c.dibH == h {
		return true
	}
	c.releaseDIBLocked()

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
	c.memDC = memDC
	c.dibBitmap = bmp
	c.prevBitmap = prev
	c.dibBits = bits
	c.dibW = w
	c.dibH = h
	needBytes := w * h * 4
	if cap(c.pixelBuffer) < needBytes {
		c.pixelBuffer = make([]byte, needBytes)
	} else {
		c.pixelBuffer = c.pixelBuffer[:needBytes]
	}
	return true
}

// locateGameWindowForCapture 只读定位英雄联盟游戏窗口句柄与客户区物理矩形，绝不打开游戏进程句柄。
func locateGameWindowForCapture() (hwnd uintptr, gameWin MayhemGameWindow, ok bool) {
	pids, foundPID := mayhemProcessIDSet("League of Legends.exe")
	if !foundPID {
		return 0, MayhemGameWindow{}, false
	}
	withPerMonitorDPIContext(func() {
		h := mayhemLocateWindow("RiotWindowClass", pids, false)
		if h == 0 {
			return
		}
		visible, _, _ := mayhemVisible.Call(h)
		iconic, _, _ := mayhemIconic.Call(h)
		fg, _, _ := mayhemGetFG.Call()
		monRect, rawDPI, _ := mayhemQueryMonitorInfo(h)
		dpi, scale := normalizeMayhemDPI(rawDPI)
		styleRaw, _, _ := mayhemWinLong.Call(h, mayhemGWLStyle)
		exStyleRaw, _, _ := mayhemWinLong.Call(h, mayhemGWLExStyle)

		var phys MayhemWindowRect
		if iconic == 0 {
			if rect, rectOK := mayhemQueryClientRect(h); rectOK {
				phys = rect
			}
		}
		d3dExclusive, qunsKnown := mayhemQueryD3DFullscreen()
		mode, modeRaw, exclusive, heuristic := ClassifyMayhemGameWindowMode(
			phys,
			monRect,
			uint32(styleRaw),
			uint32(exStyleRaw),
			iconic != 0,
			fg == h,
			d3dExclusive,
			qunsKnown,
		)
		hwnd = h
		gameWin = MayhemGameWindow{
			Found:               true,
			Visible:             visible != 0,
			Minimized:           iconic != 0,
			Foreground:          fg == h,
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
		ok = true
	})
	return hwnd, gameWin, ok
}

func (c *windowsMayhemCapturer) Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	start := time.Now()
	hwnd, gameWin, ok := locateGameWindowForCapture()
	if !ok || !gameWin.Found {
		return MayhemCapturedFrame{}, false, nil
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
		return frameMeta, false, nil
	}
	band, bandOK := ComputeMayhemCaptureUnionBand(gameRect, geom)
	if !bandOK {
		return frameMeta, false, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var capturedOK bool
	usedEngine := "bitblt"
	if c.preferPrintWindow {
		if c.captureViaPrintWindowLocked(hwnd, gameRect, band) {
			capturedOK = true
			usedEngine = "printwindow"
		} else {
			c.preferPrintWindow = false
		}
	}
	if !capturedOK {
		capturedOK = c.captureViaBitBltLocked(gameRect, band)
		usedEngine = "bitblt"
	}
	if !capturedOK {
		return frameMeta, false, nil
	}

	view := MayhemPixelView{
		Pix:    c.pixelBuffer,
		Stride: band.Dx() * 4,
		Format: MayhemPixelBGRA,
		Bounds: band,
	}

	// BitBlt 连续黑屏时自动试探 PrintWindow(PW_CLIENTONLY|PW_RENDERFULLCONTENT)，仅在确实拿到非黑画面时切换。
	if usedEngine == "bitblt" {
		if mayhemViewIsMostlyBlack(view) {
			c.blackStreak++
			if c.blackStreak%mayhemPrintWindowProbeEvery == 0 && !gameWin.ExclusiveFullscreen {
				c.printWindowProbed++
				if c.captureViaPrintWindowLocked(hwnd, gameRect, band) {
					altView := MayhemPixelView{
						Pix:    c.pixelBuffer,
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
	frameMeta.CaptureMs = float64(time.Since(start).Microseconds()) / 1000.0
	return frameMeta, true, nil
}

func (c *windowsMayhemCapturer) captureViaBitBltLocked(gameRect MayhemRecognizerRect, band image.Rectangle) bool {
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	w, h := band.Dx(), band.Dy()
	if !c.ensureDIBLocked(screenDC, w, h) {
		return false
	}
	srcX := gameRect.X + band.Min.X
	srcY := gameRect.Y + band.Min.Y
	ok, _, _ := mayhemBitBlt.Call(
		c.memDC,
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
	srcSlice := unsafe.Slice((*byte)(c.dibBits), n)
	copy(c.pixelBuffer[:n], srcSlice)
	return true
}

// captureViaPrintWindowLocked 仅在 BitBlt 连续黑屏时按需调用，截取游戏客户区后立刻只保留 band ROI 并释放临时客户区 DIB。
func (c *windowsMayhemCapturer) captureViaPrintWindowLocked(hwnd uintptr, gameRect MayhemRecognizerRect, band image.Rectangle) bool {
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
	if cap(c.pixelBuffer) < needBytes {
		c.pixelBuffer = make([]byte, needBytes)
	} else {
		c.pixelBuffer = c.pixelBuffer[:needBytes]
	}

	fullSlice := unsafe.Slice((*byte)(fullBits), gameRect.H*fullStride)
	for row := 0; row < roiH; row++ {
		srcOff := (band.Min.Y+row)*fullStride + band.Min.X*4
		dstOff := row * roiStride
		copy(c.pixelBuffer[dstOff:dstOff+roiStride], fullSlice[srcOff:srcOff+roiStride])
	}
	return true
}
