//go:build windows

package main

import (
	"image"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// spellTimerOverlay 抽象敌方技能计时浮层窗口（原生 Win32 分层窗口或测试替身）。
type spellTimerOverlay interface {
	Show(clientOrigin image.Point, frame *spellTimerOverlayFrame)
	Hide()
	Close()
}

// spellTimerOverlayWithResult 为支持返回展示结果的可选浮层接口，用于统计成功与失败次数。
type spellTimerOverlayWithResult interface {
	ShowWithResult(clientOrigin image.Point, frame *spellTimerOverlayFrame) bool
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
	stWMAppMove  = 0x8004
	stWMDestroy  = 0x0002

	stSWPNoSize     = 0x0001
	stSWPNoZOrder   = 0x0004
	stSWPNoActivate = 0x0010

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
	stSetWindowPos         = mayhemUser32.NewProc("SetWindowPos")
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
	result chan bool // 可选：向 ShowWithResult 同步回传本次 UpdateLayeredWindow 提交结果
}

func notifyPendingOverlayResult(pf *stPendingFrame, ok bool) {
	if pf == nil || pf.result == nil {
		return
	}
	select {
	case pf.result <- ok:
	default:
	}
}

// windowsSpellTimerOverlay 在独立锁定 OS 线程里维护原生 Win32 分层置顶窗口。
// 第一次 Show 时才创建窗口，Hide 时仅 SW_HIDE，Close 时销毁全部窗口/DC/位图并等待线程退出。
// 当窗口创建失败或 UpdateLayeredWindow 返回 0 时，自动销毁重建一次浮层窗口并重试。
type windowsSpellTimerOverlay struct {
	mu             sync.Mutex
	started        bool
	closed         bool
	hwnd           uintptr
	done           chan struct{}
	pending        *stPendingFrame
	pendingMove    *image.Point
	createWindowFn func() uintptr
	applyFrameFn   func(hwnd uintptr, dib *mayhemWindowsDIB, origin image.Point, frame *spellTimerOverlayFrame) bool
}

func newNativeSpellTimerOverlay() spellTimerOverlay {
	return &windowsSpellTimerOverlay{}
}

// WindowHandle 返回当前原生浮层窗口句柄（仅用于诊断或 Windows 端到端测试校验可见性与坐标）。
func (o *windowsSpellTimerOverlay) WindowHandle() uintptr {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hwnd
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

	var hwnd uintptr
	if o.createWindowFn != nil {
		hwnd = o.createWindowFn()
	} else {
		hInst, _, _ := stGetModuleHandleW.Call(0)
		exStyle := uintptr(stWSExLayered | stWSExTransparent | stWSExNoActivate | stWSExToolWindow | stWSExTopMost)
		hwnd, _, _ = stCreateWindowExW.Call(
			exStyle,
			uintptr(unsafe.Pointer(stOverlayClassName)),
			0,
			uintptr(stWSPopup),
			0, 0, 1, 1,
			0, 0, hInst, 0,
		)
	}
	ready <- hwnd
	*sentReady = true
	if hwnd == 0 {
		return
	}

	var dib mayhemWindowsDIB
	visible := false
	defer dib.release()
	defer func() {
		o.mu.Lock()
		pf := o.pending
		o.pending = nil
		o.mu.Unlock()
		notifyPendingOverlayResult(pf, false)
	}()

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
			applyFn := o.applyFrameFn
			o.mu.Unlock()
			if pf != nil && pf.frame != nil && pf.frame.Width > 0 && pf.frame.Height > 0 && len(pf.frame.BGRA) >= pf.frame.Width*pf.frame.Height*4 {
				ok := false
				if applyFn != nil {
					ok = applyFn(hwnd, &dib, pf.origin, pf.frame)
				} else {
					ok = applySpellTimerLayeredFrame(hwnd, &dib, pf.origin, pf.frame)
				}
				if ok {
					if !visible {
						stShowWindow.Call(hwnd, stSWShowNoActivate)
						visible = true
					}
				}
				notifyPendingOverlayResult(pf, ok)
			} else {
				notifyPendingOverlayResult(pf, false)
			}
		case stWMAppMove:
			// 拖动过程中仅移动窗口左上角，不重新拷贝像素或提交位图，避免闪烁与额外重绘。
			o.mu.Lock()
			pt := o.pendingMove
			o.pendingMove = nil
			o.mu.Unlock()
			if pt != nil && visible {
				stSetWindowPos.Call(
					hwnd,
					0,
					uintptr(int32(pt.X)),
					uintptr(int32(pt.Y)),
					0, 0,
					stSWPNoSize|stSWPNoZOrder|stSWPNoActivate,
				)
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

	// 分层浮层仅写入原生 dibBits 供 UpdateLayeredWindow 提交，无需 Go 侧 pixelBuffer。
	if !dib.ensureNativeOnly(screenDC, frame.Width, frame.Height) {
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
	_ = o.ShowWithResult(clientOrigin, frame)
}

// ShowWithResult 提交分层位图并显示浮层；当窗口创建失败或 UpdateLayeredWindow 返回 0 时销毁重建窗口重试一次。
func (o *windowsSpellTimerOverlay) ShowWithResult(clientOrigin image.Point, frame *spellTimerOverlayFrame) bool {
	if frame == nil || frame.Width <= 0 || frame.Height <= 0 {
		o.Hide()
		return true
	}
	for attempt := 0; attempt < 2; attempt++ {
		if o.showOnce(clientOrigin, frame) {
			return true
		}
		if attempt == 0 {
			o.recreateWindow()
		}
	}
	return false
}

func (o *windowsSpellTimerOverlay) showOnce(clientOrigin image.Point, frame *spellTimerOverlayFrame) bool {
	o.mu.Lock()
	if !o.ensureStartedLocked() {
		o.mu.Unlock()
		return false
	}
	prevPending := o.pending
	resCh := make(chan bool, 1)
	o.pending = &stPendingFrame{origin: clientOrigin, frame: frame, result: resCh}
	o.pendingMove = nil
	hwnd := o.hwnd
	done := o.done
	o.mu.Unlock()

	notifyPendingOverlayResult(prevPending, false)

	posted, _, _ := stPostMessageW.Call(hwnd, stWMAppShow, 0, 0)
	if posted == 0 {
		o.mu.Lock()
		if o.pending != nil && o.pending.result == resCh {
			o.pending = nil
		}
		o.mu.Unlock()
		return false
	}

	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case ok := <-resCh:
		return ok
	case <-done:
		return false
	case <-timer.C:
		return false
	}
}

// recreateWindow 销毁当前浮层窗口并等待窗口线程完全退出（释放 GDI/USER 句柄），但不置 closed 以便立即重建。
func (o *windowsSpellTimerOverlay) recreateWindow() {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	hwnd := o.hwnd
	done := o.done
	prevPending := o.pending
	o.hwnd = 0
	o.done = nil
	o.started = false
	o.pending = nil
	o.pendingMove = nil
	o.mu.Unlock()

	notifyPendingOverlayResult(prevPending, false)
	if hwnd != 0 {
		stPostMessageW.Call(hwnd, stWMAppClose, 0, 0)
	}
	if done != nil {
		<-done
	}
}

// Move 仅移动已显示分层窗口的屏幕左上角位置，不重画位图内容。
func (o *windowsSpellTimerOverlay) Move(screenPos image.Point) {
	o.mu.Lock()
	if o.closed || !o.started || o.hwnd == 0 {
		o.mu.Unlock()
		return
	}
	pt := screenPos
	o.pendingMove = &pt
	hwnd := o.hwnd
	o.mu.Unlock()

	stPostMessageW.Call(hwnd, stWMAppMove, 0, 0)
}

func (o *windowsSpellTimerOverlay) Hide() {
	o.mu.Lock()
	hwnd := o.hwnd
	prevPending := o.pending
	o.pending = nil
	o.pendingMove = nil
	o.mu.Unlock()
	notifyPendingOverlayResult(prevPending, false)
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
	prevPending := o.pending
	o.hwnd = 0
	o.done = nil
	o.started = false
	o.pending = nil
	o.pendingMove = nil
	o.mu.Unlock()

	notifyPendingOverlayResult(prevPending, false)
	if hwnd != 0 {
		stPostMessageW.Call(hwnd, stWMAppClose, 0, 0)
	}
	if done != nil {
		<-done
	}
}

const (
	spellTimerGDIMaxFontCache    = 32
	spellTimerGDIMaxMeasureCache = 512
	spellTimerGDIMaxRasterCache  = 256
)

type spellTimerGDIFontKey struct {
	sizePx int
	bold   bool
}

type spellTimerGDITextKey struct {
	text      string
	sizePx    int
	bold      bool
	monospace bool
}

type spellTimerGDIMeasureEntry struct {
	w int
	h int
}

type spellTimerGDIRasterEntry struct {
	alpha []byte
	w     int
	h     int
}

// windowsSpellTimerTextRasterizer 使用 GDI Microsoft YaHei UI 在白字黑底 DIB 上绘制文字并提取亮度作为 alpha。
// 会话内按字号/字重缓存 HFONT，按「文字+样式」缓存测量与 alpha 结果，并设上限；Close 时释放全部 GDI 对象。
type windowsSpellTimerTextRasterizer struct {
	mu           sync.Mutex
	closed       bool
	dib          mayhemWindowsDIB
	measureDC    uintptr
	fonts        map[spellTimerGDIFontKey]uintptr
	fontOrder    []spellTimerGDIFontKey
	measureCache map[spellTimerGDITextKey]spellTimerGDIMeasureEntry
	measureOrder []spellTimerGDITextKey
	rasterCache  map[spellTimerGDITextKey]spellTimerGDIRasterEntry
	rasterOrder  []spellTimerGDITextKey
}

func newNativeSpellTimerTextRasterizer() spellTimerTextRasterizer {
	return &windowsSpellTimerTextRasterizer{}
}

func normalizeSpellTimerTextStyle(style spellTimerTextStyle) spellTimerTextStyle {
	if style.SizePx < 8 {
		style.SizePx = 8
	}
	return style
}

func (r *windowsSpellTimerTextRasterizer) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.dib.release()
	if r.measureDC != 0 {
		mayhemDeleteDC.Call(r.measureDC)
		r.measureDC = 0
	}
	for _, font := range r.fonts {
		if font != 0 {
			mayhemDeleteObject.Call(font)
		}
	}
	r.fonts = nil
	r.fontOrder = nil
	r.measureCache = nil
	r.measureOrder = nil
	r.rasterCache = nil
	r.rasterOrder = nil
}

func createSpellTimerGDIFont(style spellTimerTextStyle) uintptr {
	style = normalizeSpellTimerTextStyle(style)
	size := style.SizePx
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

func (r *windowsSpellTimerTextRasterizer) getOrCreateFontLocked(style spellTimerTextStyle) uintptr {
	key := spellTimerGDIFontKey{sizePx: style.SizePx, bold: style.Bold}
	if r.fonts != nil {
		if font, ok := r.fonts[key]; ok && font != 0 {
			return font
		}
	}
	font := createSpellTimerGDIFont(style)
	if font == 0 {
		return 0
	}
	if r.fonts == nil {
		r.fonts = make(map[spellTimerGDIFontKey]uintptr, 8)
	}
	for len(r.fonts) >= spellTimerGDIMaxFontCache && len(r.fontOrder) > 0 {
		evictKey := r.fontOrder[0]
		r.fontOrder = r.fontOrder[1:]
		if oldFont, ok := r.fonts[evictKey]; ok {
			if oldFont != 0 {
				mayhemDeleteObject.Call(oldFont)
			}
			delete(r.fonts, evictKey)
		}
	}
	r.fonts[key] = font
	r.fontOrder = append(r.fontOrder, key)
	return font
}

func (r *windowsSpellTimerTextRasterizer) ensureMeasureDCLocked(screenDC uintptr) uintptr {
	if r.measureDC != 0 {
		return r.measureDC
	}
	dc, _, _ := mayhemCreateCompatDC.Call(screenDC)
	r.measureDC = dc
	return dc
}

func (r *windowsSpellTimerTextRasterizer) putMeasureCacheLocked(key spellTimerGDITextKey, w, h int) {
	if r.measureCache == nil {
		r.measureCache = make(map[spellTimerGDITextKey]spellTimerGDIMeasureEntry, 64)
	}
	if _, exists := r.measureCache[key]; exists {
		r.measureCache[key] = spellTimerGDIMeasureEntry{w: w, h: h}
		return
	}
	for len(r.measureCache) >= spellTimerGDIMaxMeasureCache && len(r.measureOrder) > 0 {
		evictKey := r.measureOrder[0]
		r.measureOrder = r.measureOrder[1:]
		delete(r.measureCache, evictKey)
	}
	r.measureCache[key] = spellTimerGDIMeasureEntry{w: w, h: h}
	r.measureOrder = append(r.measureOrder, key)
}

func (r *windowsSpellTimerTextRasterizer) putRasterCacheLocked(key spellTimerGDITextKey, alpha []byte, w, h int) {
	if r.rasterCache == nil {
		r.rasterCache = make(map[spellTimerGDITextKey]spellTimerGDIRasterEntry, 64)
	}
	if _, exists := r.rasterCache[key]; exists {
		r.rasterCache[key] = spellTimerGDIRasterEntry{alpha: alpha, w: w, h: h}
		return
	}
	for len(r.rasterCache) >= spellTimerGDIMaxRasterCache && len(r.rasterOrder) > 0 {
		evictKey := r.rasterOrder[0]
		r.rasterOrder = r.rasterOrder[1:]
		delete(r.rasterCache, evictKey)
	}
	r.rasterCache[key] = spellTimerGDIRasterEntry{alpha: alpha, w: w, h: h}
	r.rasterOrder = append(r.rasterOrder, key)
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

func measureSpellTimerGDITextWithStyle(dc uintptr, text string, style spellTimerTextStyle) (w, h, digitW int) {
	if !style.Monospace {
		w, h = measureSpellTimerGDIText(dc, text)
		return w, h, 0
	}
	digitW, maxH := measureSpellTimerGDIText(dc, "8")
	totalW := 0
	for _, ch := range text {
		cw, chH := measureSpellTimerGDIText(dc, string(ch))
		if ch >= '0' && ch <= '9' && cw < digitW {
			cw = digitW
		}
		totalW += cw
		if chH > maxH {
			maxH = chH
		}
	}
	return totalW, maxH, digitW
}

func (r *windowsSpellTimerTextRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	if text == "" {
		return 0, 0
	}
	style = normalizeSpellTimerTextStyle(style)
	key := spellTimerGDITextKey{
		text:      text,
		sizePx:    style.SizePx,
		bold:      style.Bold,
		monospace: style.Monospace,
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, 0
	}
	if entry, ok := r.measureCache[key]; ok {
		return entry.w, entry.h
	}

	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return 0, 0
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	memDC := r.ensureMeasureDCLocked(screenDC)
	if memDC == 0 {
		return 0, 0
	}
	font := r.getOrCreateFontLocked(style)
	if font == 0 {
		return 0, 0
	}

	prevFont, _, _ := mayhemSelectObject.Call(memDC, font)
	defer mayhemSelectObject.Call(memDC, prevFont)

	w, h, _ := measureSpellTimerGDITextWithStyle(memDC, text, style)
	r.putMeasureCacheLocked(key, w, h)
	return w, h
}

func (r *windowsSpellTimerTextRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	if text == "" {
		return nil, 0, 0
	}
	style = normalizeSpellTimerTextStyle(style)
	key := spellTimerGDITextKey{
		text:      text,
		sizePx:    style.SizePx,
		bold:      style.Bold,
		monospace: style.Monospace,
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, 0, 0
	}
	if entry, ok := r.rasterCache[key]; ok {
		return entry.alpha, entry.w, entry.h
	}

	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	font := r.getOrCreateFontLocked(style)
	if font == 0 {
		return nil, 0, 0
	}

	memDC := r.ensureMeasureDCLocked(screenDC)
	if memDC == 0 {
		return nil, 0, 0
	}
	prevMeasureFont, _, _ := mayhemSelectObject.Call(memDC, font)
	w, h, digitW := measureSpellTimerGDITextWithStyle(memDC, text, style)
	mayhemSelectObject.Call(memDC, prevMeasureFont)
	r.putMeasureCacheLocked(key, w, h)

	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}

	// DIB 按最大所需宽高递增复用，避免每次文字尺寸变化重建位图，读取时按 dibW stride 逐像素对齐。
	// 文字光栅化仅读写原生 dibBits 并提取独立 alpha 切片，无需 Go 侧 pixelBuffer。
	needW := max(r.dib.dibW, w)
	needH := max(r.dib.dibH, h)
	if !r.dib.ensureNativeOnly(screenDC, needW, needH) {
		return nil, 0, 0
	}
	dibW := r.dib.dibW
	bits := unsafe.Slice((*byte)(r.dib.dibBits), dibW*r.dib.dibH*4)
	for y := 0; y < h; y++ {
		rowStart := y * dibW * 4
		clear(bits[rowStart : rowStart+w*4])
	}

	prevFont, _, _ := mayhemSelectObject.Call(r.dib.memDC, font)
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
	for y := 0; y < h; y++ {
		rowOff := y * dibW * 4
		alphaOff := y * w
		for x := 0; x < w; x++ {
			off := rowOff + x*4
			// 白字黑底取亮度作 alpha
			v := (int(bits[off]) + int(bits[off+1]) + int(bits[off+2])) / 3
			alpha[alphaOff+x] = uint8(v)
		}
	}
	r.putRasterCacheLocked(key, alpha, w, h)
	return alpha, w, h
}
