//go:build windows

package main

import (
	"image"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// spellTimerOverlay 抽象敌方技能计时浮层窗口（原生 Win32 分层窗口或测试替身）。
type spellTimerOverlay interface {
	Show(clientOrigin image.Point, frame *spellTimerOverlayFrame)
	Hide()
	Close()
}

const (
	stWSExLayered     = 0x00080000
	stWSExTransparent = 0x00000020
	stWSExNoActivate  = 0x08000000
	stWSExToolWindow  = 0x00000080
	stWSExTopMost     = 0x00000008
	stWSPopup         = 0x80000000

	stSWHide           = 0
	stSWShowNoActivate = 4
	stULWAlpha         = 0x00000002
	stACSrcOver        = 0x00
	stACSrcAlpha       = 0x01

	stWMAppShow  = 0x8001
	stWMAppHide  = 0x8002
	stWMAppClose = 0x8003
	stWMDestroy  = 0x0002

	stFWNormal          = 400
	stFWBold            = 700
	stDefaultCharset    = 1
	stOutDefaultPrecis  = 0
	stClipDefaultPrecis = 0
	stAntialiasedQual   = 4
	stDefaultPitch      = 0
	stTransparentBkMode = 1
	stDTNoPrefix        = 0x00000800
	stDTSingleLine      = 0x00000020
)

var (
	stKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	stGetModuleHandleW     = stKernel32.NewProc("GetModuleHandleW")
	stRegisterClassExW     = mayhemUser32.NewProc("RegisterClassExW")
	stCreateWindowExW      = mayhemUser32.NewProc("CreateWindowExW")
	stDestroyWindow        = mayhemUser32.NewProc("DestroyWindow")
	stDefWindowProcW       = mayhemUser32.NewProc("DefWindowProcW")
	stShowWindow           = mayhemUser32.NewProc("ShowWindow")
	stUpdateLayeredWindow  = mayhemUser32.NewProc("UpdateLayeredWindow")
	stGetMessageW          = mayhemUser32.NewProc("GetMessageW")
	stTranslateMessage     = mayhemUser32.NewProc("TranslateMessage")
	stDispatchMessageW     = mayhemUser32.NewProc("DispatchMessageW")
	stPostMessageW         = mayhemUser32.NewProc("PostMessageW")
	stPostQuitMessage      = mayhemUser32.NewProc("PostQuitMessage")
	stDrawTextW            = mayhemUser32.NewProc("DrawTextW")
	stCreateFontW          = mayhemGdi32.NewProc("CreateFontW")
	stSetTextColor         = mayhemGdi32.NewProc("SetTextColor")
	stSetBkMode            = mayhemGdi32.NewProc("SetBkMode")
	stGetTextExtentPoint32 = mayhemGdi32.NewProc("GetTextExtentPoint32W")
)

type stWndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type stPoint struct {
	X int32
	Y int32
}

type stSize struct {
	CX int32
	CY int32
}

type stRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type stBlendFunction struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

type stMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      stPoint
}

var (
	stOverlayClassOnce sync.Once
	stOverlayClassErr  error
	stOverlayClassName = windows.StringToUTF16Ptr("DeepLegendsSpellTimerOverlay")
	stOverlayWndProc   = syscall.NewCallback(spellTimerOverlayWndProc)
)

func spellTimerOverlayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == stWMDestroy {
		stPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := stDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func ensureSpellTimerOverlayClass() error {
	stOverlayClassOnce.Do(func() {
		hInst, _, _ := stGetModuleHandleW.Call(0)
		cls := stWndClassExW{
			CbSize:        uint32(unsafe.Sizeof(stWndClassExW{})),
			LpfnWndProc:   stOverlayWndProc,
			HInstance:     hInst,
			LpszClassName: stOverlayClassName,
		}
		atom, _, err := stRegisterClassExW.Call(uintptr(unsafe.Pointer(&cls)))
		if atom == 0 && err != nil && err != windows.ERROR_CLASS_ALREADY_EXISTS {
			stOverlayClassErr = err
		}
	})
	return stOverlayClassErr
}

type stPendingFrame struct {
	origin image.Point
	frame  *spellTimerOverlayFrame
}

// windowsSpellTimerOverlay 在独立锁定 OS 线程里维护原生 Win32 分层置顶窗口。
// 第一次 Show 时才创建窗口，Hide 时仅 SW_HIDE，Close 时销毁全部窗口/DC/位图并等待线程退出。
type windowsSpellTimerOverlay struct {
	mu      sync.Mutex
	started bool
	closed  bool
	hwnd    uintptr
	done    chan struct{}
	pending *stPendingFrame
}

func newNativeSpellTimerOverlay() spellTimerOverlay {
	return &windowsSpellTimerOverlay{}
}

func (o *windowsSpellTimerOverlay) ensureStartedLocked() bool {
	if o.closed {
		return false
	}
	if o.started {
		return o.hwnd != 0
	}
	if err := ensureSpellTimerOverlayClass(); err != nil {
		return false
	}
	ready := make(chan uintptr, 1)
	done := make(chan struct{})
	o.started = true
	o.done = done

	go func() {
		sentReady := false
		defer close(done)
		defer func() {
			if !sentReady {
				select {
				case ready <- 0:
				default:
				}
			}
		}()
		defer recoverPanic("spell_timer.overlay_window")
		o.runWindowThread(ready, &sentReady)
	}()
	hwnd := <-ready
	o.hwnd = hwnd
	if hwnd == 0 {
		o.started = false
		<-done
		o.done = nil
		return false
	}
	return true
}

func (o *windowsSpellTimerOverlay) runWindowThread(ready chan<- uintptr, sentReady *bool) {
	// 故意不解锁：协程结束时 Go 会连同系统线程一起退出，线程名下的 USER 对象随之释放，
	// 不会留在线程池里随每局开关浮层累积。
	runtime.LockOSThread()

	// 在创建窗口或执行任何坐标/分层绘制调用前切换为 PER_MONITOR_AWARE_V2（API 不存在时静默降级）。
	if mayhemSetThDPI.Find() == nil {
		prev, _, _ := mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAwareV2)
		if prev == 0 {
			prev, _, _ = mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAware)
		}
		if prev != 0 {
			defer mayhemSetThDPI.Call(prev)
		}
	}

	hInst, _, _ := stGetModuleHandleW.Call(0)
	exStyle := uintptr(stWSExLayered | stWSExTransparent | stWSExNoActivate | stWSExToolWindow | stWSExTopMost)
	hwnd, _, _ := stCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(stOverlayClassName)),
		0,
		uintptr(stWSPopup),
		0, 0, 1, 1,
		0, 0, hInst, 0,
	)
	ready <- hwnd
	*sentReady = true
	if hwnd == 0 {
		return
	}

	var dib mayhemWindowsDIB
	visible := false
	defer dib.release()

	var m stMsg
	for {
		ret, _, _ := stGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		switch m.Message {
		case stWMAppShow:
			o.mu.Lock()
			pf := o.pending
			o.pending = nil
			o.mu.Unlock()
			if pf != nil && pf.frame != nil && pf.frame.Width > 0 && pf.frame.Height > 0 && len(pf.frame.BGRA) >= pf.frame.Width*pf.frame.Height*4 {
				if applySpellTimerLayeredFrame(hwnd, &dib, pf.origin, pf.frame) {
					if !visible {
						stShowWindow.Call(hwnd, stSWShowNoActivate)
						visible = true
					}
				}
			}
		case stWMAppHide:
			if visible {
				stShowWindow.Call(hwnd, stSWHide)
				visible = false
			}
		case stWMAppClose:
			if visible {
				stShowWindow.Call(hwnd, stSWHide)
				visible = false
			}
			dib.release()
			stDestroyWindow.Call(hwnd)
		default:
			stTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			stDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}
}

func applySpellTimerLayeredFrame(hwnd uintptr, dib *mayhemWindowsDIB, origin image.Point, frame *spellTimerOverlayFrame) bool {
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return false
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	if !dib.ensure(screenDC, frame.Width, frame.Height) {
		return false
	}
	dst := unsafe.Slice((*byte)(dib.dibBits), frame.Width*frame.Height*4)
	copy(dst, frame.BGRA[:frame.Width*frame.Height*4])

	dstPt := stPoint{
		X: int32(origin.X + frame.Rect.Min.X),
		Y: int32(origin.Y + frame.Rect.Min.Y),
	}
	size := stSize{
		CX: int32(frame.Width),
		CY: int32(frame.Height),
	}
	srcPt := stPoint{X: 0, Y: 0}
	blend := stBlendFunction{
		BlendOp:             stACSrcOver,
		BlendFlags:          0,
		SourceConstantAlpha: 255,
		AlphaFormat:         stACSrcAlpha,
	}
	r1, _, _ := stUpdateLayeredWindow.Call(
		hwnd,
		screenDC,
		uintptr(unsafe.Pointer(&dstPt)),
		uintptr(unsafe.Pointer(&size)),
		dib.memDC,
		uintptr(unsafe.Pointer(&srcPt)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		stULWAlpha,
	)
	return r1 != 0
}

func (o *windowsSpellTimerOverlay) Show(clientOrigin image.Point, frame *spellTimerOverlayFrame) {
	if frame == nil || frame.Width <= 0 || frame.Height <= 0 {
		o.Hide()
		return
	}
	o.mu.Lock()
	if !o.ensureStartedLocked() {
		o.mu.Unlock()
		return
	}
	o.pending = &stPendingFrame{origin: clientOrigin, frame: frame}
	hwnd := o.hwnd
	o.mu.Unlock()

	stPostMessageW.Call(hwnd, stWMAppShow, 0, 0)
}

func (o *windowsSpellTimerOverlay) Hide() {
	o.mu.Lock()
	hwnd := o.hwnd
	o.pending = nil
	o.mu.Unlock()
	if hwnd != 0 {
		stPostMessageW.Call(hwnd, stWMAppHide, 0, 0)
	}
}

func (o *windowsSpellTimerOverlay) Close() {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.closed = true
	hwnd := o.hwnd
	done := o.done
	o.hwnd = 0
	o.pending = nil
	o.mu.Unlock()

	if hwnd != 0 {
		stPostMessageW.Call(hwnd, stWMAppClose, 0, 0)
	}
	if done != nil {
		<-done
	}
}

// windowsSpellTimerTextRasterizer 使用 GDI Microsoft YaHei UI 在白字黑底 DIB 上绘制文字并提取亮度作为 alpha。
type windowsSpellTimerTextRasterizer struct {
	mu  sync.Mutex
	dib mayhemWindowsDIB
}

func newNativeSpellTimerTextRasterizer() spellTimerTextRasterizer {
	return &windowsSpellTimerTextRasterizer{}
}

func (r *windowsSpellTimerTextRasterizer) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dib.release()
}

func createSpellTimerGDIFont(style spellTimerTextStyle) uintptr {
	size := style.SizePx
	if size < 8 {
		size = 8
	}
	weight := uintptr(stFWNormal)
	if style.Bold {
		weight = uintptr(stFWBold)
	}
	face := windows.StringToUTF16Ptr("Microsoft YaHei UI")
	font, _, _ := stCreateFontW.Call(
		uintptr(^uintptr(size)+1), // -size 表示像素高度
		0, 0, 0,
		weight,
		0, 0, 0,
		stDefaultCharset,
		stOutDefaultPrecis,
		stClipDefaultPrecis,
		stAntialiasedQual,
		stDefaultPitch,
		uintptr(unsafe.Pointer(face)),
	)
	return font
}

func measureSpellTimerGDIText(dc uintptr, text string) (int, int) {
	u16, err := windows.UTF16FromString(text)
	if err != nil || len(u16) <= 1 {
		return 0, 0
	}
	var sz stSize
	stGetTextExtentPoint32.Call(dc, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&sz)))
	return int(sz.CX), int(sz.CY)
}

func (r *windowsSpellTimerTextRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	if text == "" {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return 0, 0
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	memDC, _, _ := mayhemCreateCompatDC.Call(screenDC)
	if memDC == 0 {
		return 0, 0
	}
	defer mayhemDeleteDC.Call(memDC)

	font := createSpellTimerGDIFont(style)
	if font == 0 {
		return 0, 0
	}
	defer mayhemDeleteObject.Call(font)

	prevFont, _, _ := mayhemSelectObject.Call(memDC, font)
	defer mayhemSelectObject.Call(memDC, prevFont)

	if !style.Monospace {
		return measureSpellTimerGDIText(memDC, text)
	}
	digitW, maxH := measureSpellTimerGDIText(memDC, "8")
	totalW := 0
	for _, ch := range text {
		cw, chH := measureSpellTimerGDIText(memDC, string(ch))
		if ch >= '0' && ch <= '9' && cw < digitW {
			cw = digitW
		}
		totalW += cw
		if chH > maxH {
			maxH = chH
		}
	}
	return totalW, maxH
}

func (r *windowsSpellTimerTextRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	if text == "" {
		return nil, 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	font := createSpellTimerGDIFont(style)
	if font == 0 {
		return nil, 0, 0
	}
	defer mayhemDeleteObject.Call(font)

	// 先在 1x1 或现有 DIB DC 上量尺寸
	if !r.dib.ensure(screenDC, max(r.dib.dibW, 1), max(r.dib.dibH, 1)) {
		return nil, 0, 0
	}
	prevFont, _, _ := mayhemSelectObject.Call(r.dib.memDC, font)
	digitW, maxH := measureSpellTimerGDIText(r.dib.memDC, "8")
	var w, h int
	if !style.Monospace {
		w, h = measureSpellTimerGDIText(r.dib.memDC, text)
	} else {
		h = maxH
		for _, ch := range text {
			cw, chH := measureSpellTimerGDIText(r.dib.memDC, string(ch))
			if ch >= '0' && ch <= '9' && cw < digitW {
				cw = digitW
			}
			w += cw
			if chH > h {
				h = chH
			}
		}
	}
	mayhemSelectObject.Call(r.dib.memDC, prevFont)

	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	if !r.dib.ensure(screenDC, w, h) {
		return nil, 0, 0
	}
	// 清黑底
	bits := unsafe.Slice((*byte)(r.dib.dibBits), w*h*4)
	clear(bits)

	prevFont, _, _ = mayhemSelectObject.Call(r.dib.memDC, font)
	defer mayhemSelectObject.Call(r.dib.memDC, prevFont)

	stSetBkMode.Call(r.dib.memDC, stTransparentBkMode)
	stSetTextColor.Call(r.dib.memDC, 0x00FFFFFF)

	if !style.Monospace {
		u16, err := windows.UTF16FromString(text)
		if err != nil || len(u16) <= 1 {
			return nil, 0, 0
		}
		rc := stRect{Left: 0, Top: 0, Right: int32(w), Bottom: int32(h)}
		stDrawTextW.Call(r.dib.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&rc)), stDTSingleLine|stDTNoPrefix)
	} else {
		curX := 0
		for _, ch := range text {
			s := string(ch)
			cw, _ := measureSpellTimerGDIText(r.dib.memDC, s)
			cellW := cw
			if ch >= '0' && ch <= '9' && cellW < digitW {
				cellW = digitW
			}
			offsetX := (cellW - cw) / 2
			u16, err := windows.UTF16FromString(s)
			if err == nil && len(u16) > 1 {
				rc := stRect{Left: int32(curX + offsetX), Top: 0, Right: int32(curX + cellW), Bottom: int32(h)}
				stDrawTextW.Call(r.dib.memDC, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&rc)), stDTSingleLine|stDTNoPrefix)
			}
			curX += cellW
		}
	}

	alpha := make([]byte, w*h)
	for i := 0; i < w*h; i++ {
		off := i * 4
		// 白字黑底取亮度作 alpha
		v := (int(bits[off]) + int(bits[off+1]) + int(bits[off+2])) / 3
		alpha[i] = uint8(v)
	}
	return alpha, w, h
}
