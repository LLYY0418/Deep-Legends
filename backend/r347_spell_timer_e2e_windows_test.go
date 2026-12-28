//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"lol-loot-assistant/spellinput"
)

// 本文件为 R347 P3 Windows CI 真实窗口端到端测试：
// - 全程使用真实 Win32 RiotWindowClass 窗口绘制 testdata/spell-timer/unseen-01.png；
// - 全程使用真实本地 TLS 2999 服务、真实原生截图器（newNativeSpellTimerCapturer）、真实原生浮层（newNativeSpellTimerOverlay）、真实原生轮询器（spellinput.RunPoller）；
// - 严禁使用假截图器与假浮层；SendInput 仅存在于本测试文件中，产品代码零调用。

const (
	r347WMPaint         = 0x000F
	r347WMClose         = 0x0010
	r347WSVisible       = 0x10000000
	r347SMCXScreen      = 0
	r347SMCYScreen      = 1
	r347SWShow          = 5
	r347SWHide          = 0
	r347InputMouse      = 0
	r347InputKeyboard   = 1
	r347KeyEventFKeyUp  = 0x0002
	r347MouseEventLDown = 0x0002
	r347MouseEventLUp   = 0x0004
	r347MouseEventRDown = 0x0008
	r347MouseEventRUp   = 0x0010
)

var (
	r347BeginPaint               = mayhemUser32.NewProc("BeginPaint")
	r347EndPaint                 = mayhemUser32.NewProc("EndPaint")
	r347InvalidateRect           = mayhemUser32.NewProc("InvalidateRect")
	r347SetForegroundWindow      = mayhemUser32.NewProc("SetForegroundWindow")
	r347BringWindowToTop         = mayhemUser32.NewProc("BringWindowToTop")
	r347GetSystemMetrics         = mayhemUser32.NewProc("GetSystemMetrics")
	r347GetWindowRect            = mayhemUser32.NewProc("GetWindowRect")
	r347SetCursorPos             = mayhemUser32.NewProc("SetCursorPos")
	r347SendInput                = mayhemUser32.NewProc("SendInput")
	r347GetAsyncKeyState         = mayhemUser32.NewProc("GetAsyncKeyState")
	r347AttachThreadInput        = mayhemUser32.NewProc("AttachThreadInput")
	r347AllowSetForegroundWindow = mayhemUser32.NewProc("AllowSetForegroundWindow")
	r347GetWindowThreadProcessID = mayhemUser32.NewProc("GetWindowThreadProcessId")
	r347GetCurrentThreadID       = stKernel32.NewProc("GetCurrentThreadId")
)

type r347PaintStruct struct {
	Hdc         uintptr
	FErase      int32
	RcPaint     stRect
	FRestore    int32
	FIncUpdate  int32
	RgbReserved [32]byte
}

// r347WinInput 精确对齐 Windows amd64 INPUT 结构体（40 字节）。
type r347WinInput struct {
	Type uint32
	_    uint32
	Data [32]byte
}

type r347KeybdInput struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	_           uint32
	DwExtraInfo uintptr
}

type r347MouseInput struct {
	Dx          int32
	Dy          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	_           uint32
	DwExtraInfo uintptr
}

var (
	r347GameClassMu   sync.Mutex
	r347GameClassDone bool
	r347GameClassErr  error
	r347GameClassName = windows.StringToUTF16Ptr("RiotWindowClass")
)

func ensureR347GameWindowClass() error {
	r347GameClassMu.Lock()
	defer r347GameClassMu.Unlock()
	if r347GameClassDone {
		return r347GameClassErr
	}
	r347GameClassDone = true
	if err := stDefWindowProcW.Find(); err != nil {
		r347GameClassErr = err
		return r347GameClassErr
	}
	hInst, _, _ := stGetModuleHandleW.Call(0)
	// 直接使用原生 user32!DefWindowProcW，不在测试文件新增 Go->Win32 syscall.NewCallback，
	// 画面重绘与销毁在窗口专属线程的 GetMessageW 消息循环内处理。
	cls := stWndClassExW{
		CbSize:        uint32(unsafe.Sizeof(stWndClassExW{})),
		LpfnWndProc:   stDefWindowProcW.Addr(),
		HInstance:     hInst,
		LpszClassName: r347GameClassName,
	}
	atom, _, err := stRegisterClassExW.Call(uintptr(unsafe.Pointer(&cls)))
	if atom == 0 && err != nil && err != windows.ERROR_CLASS_ALREADY_EXISTS {
		r347GameClassErr = err
	}
	return r347GameClassErr
}

// r347E2EGameWindow 管理真实 Win32 RiotWindowClass 顶层窗口及其 DIB 画面缓冲。
type r347E2EGameWindow struct {
	hwnd   uintptr
	pid    uint32
	width  int
	height int
	panel  spellTimerPanel
	done   chan struct{}
	closed atomic.Bool

	dibMu sync.Mutex
	dib   mayhemWindowsDIB
}

func (w *r347E2EGameWindow) paint(hdc uintptr) {
	w.dibMu.Lock()
	defer w.dibMu.Unlock()
	if w.dib.memDC == 0 || w.width <= 0 || w.height <= 0 {
		return
	}
	mayhemBitBlt.Call(
		hdc,
		0, 0,
		uintptr(w.width), uintptr(w.height),
		w.dib.memDC,
		0, 0,
		mayhemSRCCOPY,
	)
}

func (w *r347E2EGameWindow) BringToFront() {
	if w == nil || w.hwnd == 0 {
		return
	}
	// 在 CI 控制台持有前台焦点时通过 AttachThreadInput 辅助可靠切换前台窗口，
	// 确保原生 SetForegroundWindow 与屏幕 DC BitBlt 稳定命中本测试窗口。
	r347AllowSetForegroundWindow.Call(uintptr(0xFFFFFFFF))
	fg, _, _ := mayhemGetFG.Call()
	curTID, _, _ := r347GetCurrentThreadID.Call()
	var fgPID uint32
	var fgTID uintptr
	if fg != 0 && fg != w.hwnd {
		fgTID, _, _ = r347GetWindowThreadProcessID.Call(fg, uintptr(unsafe.Pointer(&fgPID)))
	}
	attached := false
	if fgTID != 0 && curTID != 0 && fgTID != curTID {
		if ok, _, _ := r347AttachThreadInput.Call(curTID, fgTID, 1); ok != 0 {
			attached = true
		}
	}
	stShowWindow.Call(w.hwnd, r347SWShow)
	r347BringWindowToTop.Call(w.hwnd)
	r347SetForegroundWindow.Call(w.hwnd)
	if attached {
		r347AttachThreadInput.Call(curTID, fgTID, 0)
	}
	r347InvalidateRect.Call(w.hwnd, 0, 0)
	if hdc, _, _ := mayhemGetDC.Call(w.hwnd); hdc != 0 {
		w.paint(hdc)
		mayhemReleaseDC.Call(w.hwnd, hdc)
	}
}

func (w *r347E2EGameWindow) SetVisible(visible bool) {
	if w == nil || w.hwnd == 0 {
		return
	}
	if visible {
		stShowWindow.Call(w.hwnd, r347SWShow)
	} else {
		stShowWindow.Call(w.hwnd, r347SWHide)
	}
}

func (w *r347E2EGameWindow) Close() {
	if w == nil || !w.closed.CompareAndSwap(false, true) {
		return
	}
	if w.hwnd != 0 {
		stPostMessageW.Call(w.hwnd, r347WMClose, 0, 0)
	}
	if w.done != nil {
		<-w.done
	}
}

// buildR347ScaledUnseenBGRA 将 unseen-01.png 按目标客户区尺寸双线性缩放为 BGRA 像素缓冲，
// 确保面板缺口居中、金线位于 spellTimerLineY*(winH/1440)，同时返回缩放后的参考面板几何。
func buildR347ScaledUnseenBGRA(t *testing.T, winW, winH int) ([]byte, spellTimerPanel) {
	t.Helper()
	rawView, rawPanel, _ := spellTimerAssignFixture(t, "unseen-01.png")
	targetS := float64(winH) / spellTimerRefH
	ratio := targetS / rawPanel.s
	dstCX := float64(winW) / 2
	dstLine := spellTimerLineY * targetS

	bgra := make([]byte, winW*winH*4)
	// 底色填暗灰（非全黑），避免局部边缘截图触发全黑判断
	for i := 0; i < len(bgra); i += 4 {
		bgra[i+0] = 24
		bgra[i+1] = 20
		bgra[i+2] = 18
		bgra[i+3] = 255
	}
	srcB := rawView.Bounds
	for y := 0; y < winH; y++ {
		sy := rawPanel.line + (float64(y)-dstLine)/ratio
		iy := int(math.Floor(sy))
		fy := sy - float64(iy)
		if iy < srcB.Min.Y || iy+1 >= srcB.Max.Y {
			continue
		}
		for x := 0; x < winW; x++ {
			sx := rawPanel.cx + (float64(x)-dstCX)/ratio
			ix := int(math.Floor(sx))
			fx := sx - float64(ix)
			if ix < srcB.Min.X || ix+1 >= srcB.Max.X {
				continue
			}
			r00, g00, b00, _ := rawView.PixelRGB(ix, iy)
			r10, g10, b10, _ := rawView.PixelRGB(ix+1, iy)
			r01, g01, b01, _ := rawView.PixelRGB(ix, iy+1)
			r11, g11, b11, _ := rawView.PixelRGB(ix+1, iy+1)
			lerp := func(c00, c10, c01, c11 uint8) uint8 {
				top := float64(c00)*(1-fx) + float64(c10)*fx
				bot := float64(c01)*(1-fx) + float64(c11)*fx
				return uint8(math.Round(top*(1-fy) + bot*fy))
			}
			off := (y*winW + x) * 4
			bgra[off+0] = lerp(b00, b10, b01, b11)
			bgra[off+1] = lerp(g00, g10, g01, g11)
			bgra[off+2] = lerp(r00, r10, r01, r11)
			bgra[off+3] = 255
		}
	}
	return bgra, spellTimerPanel{cx: dstCX, line: dstLine, s: targetS}
}

func chooseR347E2EWindowSize() (int, int) {
	var scrWAtom, scrHAtom atomic.Int64
	withPerMonitorDPIContext(func() {
		w, _, _ := r347GetSystemMetrics.Call(r347SMCXScreen)
		h, _, _ := r347GetSystemMetrics.Call(r347SMCYScreen)
		scrWAtom.Store(int64(w))
		scrHAtom.Store(int64(h))
	})
	scrW, scrH := int(scrWAtom.Load()), int(scrHAtom.Load())
	if scrW <= 0 {
		scrW = 1024
	}
	if scrH <= 0 {
		scrH = 768
	}
	winW := min(scrW, 1280)
	winH := min(scrH, 768)
	if winW < 640 {
		winW = scrW
	}
	if winH < 480 {
		winH = scrH
	}
	return winW, winH
}

func newR347E2EGameWindow(t *testing.T, x, y, w, h int, visible bool, bgra []byte, panel spellTimerPanel) *r347E2EGameWindow {
	t.Helper()
	if err := ensureR347GameWindowClass(); err != nil {
		t.Fatalf("注册 RiotWindowClass 失败: %v", err)
	}
	win := &r347E2EGameWindow{
		pid:    uint32(os.Getpid()),
		width:  w,
		height: h,
		panel:  panel,
		done:   make(chan struct{}),
	}
	ready := make(chan uintptr, 1)

	go func() {
		runtime.LockOSThread()
		defer close(win.done)

		if mayhemSetThDPI.Find() == nil {
			prev, _, _ := mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAwareV2)
			if prev == 0 {
				prev, _, _ = mayhemSetThDPI.Call(mayhemDPIContextPerMonitorAware)
			}
			if prev != 0 {
				defer mayhemSetThDPI.Call(prev)
			}
		}

		// 准备窗口 DIB 并写入 unseen-01.png 像素，供 WM_PAINT 真实绘制到屏幕
		if w > 0 && h > 0 && len(bgra) >= w*h*4 {
			screenDC, _, _ := mayhemGetDC.Call(0)
			if screenDC != 0 {
				win.dibMu.Lock()
				if win.dib.ensure(screenDC, w, h) {
					dst := unsafe.Slice((*byte)(win.dib.dibBits), w*h*4)
					copy(dst, bgra[:w*h*4])
				}
				win.dibMu.Unlock()
				mayhemReleaseDC.Call(0, screenDC)
			}
		}
		defer func() {
			win.dibMu.Lock()
			win.dib.release()
			win.dibMu.Unlock()
		}()

		hInst, _, _ := stGetModuleHandleW.Call(0)
		style := uintptr(stWSPopup)
		if visible {
			style |= r347WSVisible
		}
		hwnd, _, _ := stCreateWindowExW.Call(
			0,
			uintptr(unsafe.Pointer(r347GameClassName)),
			0,
			style,
			uintptr(int32(x)), uintptr(int32(y)), uintptr(int32(w)), uintptr(int32(h)),
			0, 0, hInst, 0,
		)
		if hwnd != 0 && visible {
			stShowWindow.Call(hwnd, r347SWShow)
			r347BringWindowToTop.Call(hwnd)
			r347SetForegroundWindow.Call(hwnd)
			r347InvalidateRect.Call(hwnd, 0, 0)
			if hdc, _, _ := mayhemGetDC.Call(hwnd); hdc != 0 {
				win.paint(hdc)
				mayhemReleaseDC.Call(hwnd, hdc)
			}
		}
		ready <- hwnd
		if hwnd == 0 {
			return
		}

		var m stMsg
		for {
			ret, _, _ := stGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(ret) <= 0 {
				break
			}
			switch m.Message {
			case r347WMPaint:
				var ps r347PaintStruct
				if hdc, _, _ := r347BeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps))); hdc != 0 {
					win.paint(hdc)
					r347EndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
				}
				continue
			case r347WMClose:
				stDestroyWindow.Call(hwnd)
				stPostQuitMessage.Call(0)
				continue
			}
			stTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			stDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()

	hwnd := <-ready
	if hwnd == 0 {
		t.Fatalf("创建真实 RiotWindowClass 窗口失败")
	}
	win.hwnd = hwnd
	time.Sleep(40 * time.Millisecond)
	return win
}

// --- 输入注入层：优先真 SendInput，若 CI 桌面不支持则仅替换 KeyState/CursorPos ---

func r347SendKeyboardInput(vk uint16, keyUp bool) {
	var in r347WinInput
	in.Type = r347InputKeyboard
	ki := r347KeybdInput{WVk: vk}
	if keyUp {
		ki.DwFlags = r347KeyEventFKeyUp
	}
	*(*r347KeybdInput)(unsafe.Pointer(&in.Data[0])) = ki
	r347SendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func r347SendMouseClickInput(screenX, screenY int, right bool) {
	withPerMonitorDPIContext(func() {
		r347SetCursorPos.Call(uintptr(int32(screenX)), uintptr(int32(screenY)))
	})
	time.Sleep(8 * time.Millisecond)
	var downFlag, upFlag uint32 = r347MouseEventLDown, r347MouseEventLUp
	if right {
		downFlag, upFlag = r347MouseEventRDown, r347MouseEventRUp
	}
	var inDown, inUp r347WinInput
	inDown.Type = r347InputMouse
	*(*r347MouseInput)(unsafe.Pointer(&inDown.Data[0])) = r347MouseInput{DwFlags: downFlag}
	inUp.Type = r347InputMouse
	*(*r347MouseInput)(unsafe.Pointer(&inUp.Data[0])) = r347MouseInput{DwFlags: upFlag}
	r347SendInput.Call(1, uintptr(unsafe.Pointer(&inDown)), unsafe.Sizeof(inDown))
	time.Sleep(12 * time.Millisecond)
	r347SendInput.Call(1, uintptr(unsafe.Pointer(&inUp)), unsafe.Sizeof(inUp))
}

// r347InputDriver 统一封装测试输入驱动：SendInput 模式直接向系统发真实输入；
// 回退模式仅替换 PollDeps 的 KeyState 与 CursorPos，其余全部走真实 WindowsPollDeps。
type r347InputDriver struct {
	useSendInput bool

	mu        sync.Mutex
	tabDown   bool
	cursorX   int
	cursorY   int
	leftEdge  bool
	rightEdge bool
}

func newR347InputDriver(t *testing.T) *r347InputDriver {
	t.Helper()
	drv := &r347InputDriver{}
	// 探测当前 CI 会话桌面是否接受 SendInput 注入 VK_TAB
	r347SendKeyboardInput(spellinput.VKTab, false)
	accepted := false
	for i := 0; i < 6; i++ {
		st, _, _ := r347GetAsyncKeyState.Call(spellinput.VKTab)
		if (uint16(st) & 0x8000) != 0 {
			accepted = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r347SendKeyboardInput(spellinput.VKTab, true)
	time.Sleep(20 * time.Millisecond)
	// 确认已释放
	stAfter, _, _ := r347GetAsyncKeyState.Call(spellinput.VKTab)
	if accepted && (uint16(stAfter)&0x8000) == 0 {
		drv.useSendInput = true
		t.Logf("input_mode=SendInput")
	} else {
		drv.useSendInput = false
		t.Logf("input_mode=KeyStateCursorPos-fallback")
	}
	return drv
}

func (d *r347InputDriver) SetTab(down bool) {
	if d.useSendInput {
		r347SendKeyboardInput(spellinput.VKTab, !down)
		return
	}
	d.mu.Lock()
	d.tabDown = down
	if !down {
		d.leftEdge = false
		d.rightEdge = false
	}
	d.mu.Unlock()
}

func (d *r347InputDriver) Click(screenX, screenY int, right bool) {
	if d.useSendInput {
		r347SendMouseClickInput(screenX, screenY, right)
		return
	}
	d.mu.Lock()
	d.cursorX = screenX
	d.cursorY = screenY
	if right {
		d.rightEdge = true
	} else {
		d.leftEdge = true
	}
	d.mu.Unlock()
}

func (d *r347InputDriver) Cleanup() {
	if d.useSendInput {
		r347SendKeyboardInput(spellinput.VKTab, true)
	} else {
		d.SetTab(false)
	}
}

// r347WrappedPollDeps 仅在 SendInput 不被 CI 桌面支持时替换 KeyState 与 CursorPos，
// ButtonsSwapped / IsGameForeground / IsGameWindowAlive / QPC / Wait 全部直接调用真实 WindowsPollDeps。
type r347WrappedPollDeps struct {
	*spellinput.WindowsPollDeps
	drv *r347InputDriver
}

func (p *r347WrappedPollDeps) KeyState(vk int) uint16 {
	p.drv.mu.Lock()
	defer p.drv.mu.Unlock()
	switch vk {
	case spellinput.VKTab:
		if p.drv.tabDown {
			return 0x8000
		}
		return 0
	case spellinput.VKLeftButton:
		if p.drv.leftEdge {
			p.drv.leftEdge = false
			return 0x0001
		}
		return 0
	case spellinput.VKRightButton:
		if p.drv.rightEdge {
			p.drv.rightEdge = false
			return 0x0001
		}
		return 0
	}
	return 0
}

func (p *r347WrappedPollDeps) CursorPos() (int, int, bool) {
	p.drv.mu.Lock()
	defer p.drv.mu.Unlock()
	return p.drv.cursorX, p.drv.cursorY, true
}

func (d *r347InputDriver) NewPollDeps(gamePID uint32, gameHWND uintptr) (spellinput.PollDeps, func(), error) {
	realDeps, err := spellinput.NewWindowsPollDeps(gamePID, gameHWND)
	if err != nil {
		return nil, nil, err
	}
	if d.useSendInput {
		return realDeps, realDeps.Close, nil
	}
	return &r347WrappedPollDeps{WindowsPollDeps: realDeps, drv: d}, realDeps.Close, nil
}

// r347RunPipeHelperSession 在测试 goroutine 中运行与 spellinput/helper/session.go 完全一致的真实命名管道协议。
func r347RunPipeHelperSession(
	ctx context.Context,
	conn io.ReadWriteCloser,
	depsFactory func(gamePID uint32, gameHWND uintptr) (spellinput.PollDeps, func(), error),
	silent bool,
) error {
	defer conn.Close()
	br := bufio.NewReaderSize(conn, spellinput.MaxLineBytes+64)
	pw := spellinput.NewPipeWriter(conn)

	if err := pw.WriteMsg(&spellinput.PipeMessage{
		Type:            spellinput.MsgReady,
		ProtocolVersion: spellinput.ProtocolVersion,
	}); err != nil {
		return err
	}

	startMsg, err := spellinput.ReadPipeMessage(br)
	if err != nil {
		return err
	}
	if startMsg.Type != spellinput.MsgStart {
		return errors.New("expected start message")
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	go func() {
		for {
			msg, rerr := spellinput.ReadPipeMessage(br)
			if rerr != nil || msg.Type == spellinput.MsgStop {
				runCancel()
				return
			}
		}
	}()

	// 场景 4 模拟握手成功但永不发送事件的僵死助手
	if silent {
		<-runCtx.Done()
		return nil
	}

	deps, cleanup, err := depsFactory(startMsg.GamePID, uintptr(startMsg.GameHWND))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}

	withPerMonitorDPIContext(func() {
		_ = spellinput.RunPoller(runCtx, deps, func(ev spellinput.Event) {
			var msg spellinput.PipeMessage
			switch ev.Kind {
			case "tab":
				msg = spellinput.PipeMessage{Type: spellinput.MsgTab, Down: ev.Down, TabQPC: ev.TabQPC}
			case "click":
				msg = spellinput.PipeMessage{
					Type:     spellinput.MsgClick,
					Button:   ev.Button,
					X:        ev.X,
					Y:        ev.Y,
					ClickQPC: ev.ClickQPC,
					TabQPC:   ev.TabQPC,
				}
			default:
				return
			}
			if werr := pw.WriteMsg(&msg); werr != nil {
				runCancel()
			}
		})
	})
	return nil
}

// startR347RealNamedPipeInput 建立真实 Windows 命名管道对端：
// 服务端走生产函数 startPipeSpellInputSession，客户端 goroutine 走 r347RunPipeHelperSession。
func startR347RealNamedPipeInput(ctx context.Context, o spellInputOptions, drv *r347InputDriver, silent bool) (spellInputSource, error) {
	pipeName, err := spellinput.GeneratePipeName()
	if err != nil {
		return nil, err
	}
	serverH, err := spellinput.CreateNamedPipeServer(pipeName)
	if err != nil {
		return nil, err
	}

	helperCtx, helperCancel := context.WithCancel(ctx)
	clientErrCh := make(chan error, 1)
	go func() {
		clientH, cerr := spellinput.ConnectNamedPipeClient(pipeName)
		if cerr != nil {
			clientErrCh <- cerr
			return
		}
		clientConn := spellinput.NewOverlappedPipeConn(clientH)
		clientErrCh <- r347RunPipeHelperSession(helperCtx, clientConn, drv.NewPollDeps, silent)
	}()

	if err := spellinput.WaitNamedPipeConnected(ctx, serverH, 5*time.Second); err != nil {
		helperCancel()
		_ = windows.CloseHandle(serverH)
		return nil, err
	}
	serverConn := spellinput.NewOverlappedPipeConn(serverH)
	src, err := startPipeSpellInputSession(ctx, serverConn, o)
	if err != nil {
		helperCancel()
		return nil, err
	}
	return &r347TrackedPipeSource{
		inner:        src,
		helperCancel: helperCancel,
		clientErrCh:  clientErrCh,
	}, nil
}

type r347TrackedPipeSource struct {
	inner        spellInputSource
	helperCancel context.CancelFunc
	clientErrCh  <-chan error
	closeMu      sync.Mutex
	closed       bool
}

func (s *r347TrackedPipeSource) Events() <-chan spellInputEvent { return s.inner.Events() }
func (s *r347TrackedPipeSource) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()

	err := s.inner.Close()
	s.helperCancel()
	select {
	case <-s.clientErrCh:
	case <-time.After(2 * time.Second):
	}
	return err
}

// --- 本地 TLS 2999 模拟服务 ---

type r347E2ELiveServer struct {
	srv          *httptest.Server
	gameStats404 atomic.Bool
	allGame404   atomic.Bool
	gameMode     atomic.Value
}

func newR347E2ELiveServer(t *testing.T, gameMode string) *r347E2ELiveServer {
	t.Helper()
	ls := &r347E2ELiveServer{}
	ls.gameMode.Store(gameMode)

	playerListJSON := func() []byte {
		keys := []string{"Galio", "Nasus", "Malphite", "Lucian", "Seraphine"}
		names := []string{"正义巨像", "沙漠死神", "熔岩巨兽", "圣枪游侠", "星籁歌姬"}
		positions := []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}
		players := []map[string]any{
			{
				"riotId":          "Self#CN1",
				"summonerName":    "Self#CN1",
				"team":            "ORDER",
				"rawChampionName": "game_character_displayname_Ahri",
				"championName":    "九尾妖狐",
				"level":           6,
				"position":        "MIDDLE",
				"items":           []any{},
				"runes": map[string]any{
					"keystone":          map[string]any{"id": 8112},
					"primaryRuneTree":   map[string]any{"id": 8100},
					"secondaryRuneTree": map[string]any{"id": 8200},
				},
				"summonerSpells": map[string]any{
					"summonerSpellOne": map[string]any{"rawDisplayName": "SummonerFlash"},
					"summonerSpellTwo": map[string]any{"rawDisplayName": "SummonerDot"},
				},
			},
		}
		for i := range keys {
			s0 := "Summoner" + spellTimerAssignSpells[i][0]
			s1 := "Summoner" + spellTimerAssignSpells[i][1]
			players = append(players, map[string]any{
				"riotId":          fmt.Sprintf("Enemy%d#CN1", i),
				"summonerName":    fmt.Sprintf("Enemy%d#CN1", i),
				"team":            "CHAOS",
				"rawChampionName": "game_character_displayname_" + keys[i],
				"championName":    names[i],
				"level":           6,
				"position":        positions[i],
				"items":           []any{},
				"runes": map[string]any{
					"keystone":          map[string]any{"id": 8005},
					"primaryRuneTree":   map[string]any{"id": 8000},
					"secondaryRuneTree": map[string]any{"id": 8200},
				},
				"summonerSpells": map[string]any{
					"summonerSpellOne": map[string]any{"rawDisplayName": s0},
					"summonerSpellTwo": map[string]any{"rawDisplayName": s1},
				},
			})
		}
		raw, _ := json.Marshal(players)
		return raw
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/liveclientdata/gamestats", func(w http.ResponseWriter, r *http.Request) {
		if ls.gameStats404.Load() {
			http.NotFound(w, r)
			return
		}
		gm, _ := ls.gameMode.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"gameMode":  gm,
			"gameTime":  420.0,
			"mapName":   "Map11",
			"mapNumber": 11,
		})
	})
	mux.HandleFunc("/liveclientdata/playerlist", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(playerListJSON())
	})
	mux.HandleFunc("/liveclientdata/activeplayername", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`"Self#CN1"`))
	})
	mux.HandleFunc("/liveclientdata/eventdata", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Events":[]}`))
	})
	mux.HandleFunc("/liveclientdata/allgamedata", func(w http.ResponseWriter, r *http.Request) {
		if ls.allGame404.Load() {
			http.NotFound(w, r)
			return
		}
		gm, _ := ls.gameMode.Load().(string)
		var allPlayers []any
		_ = json.Unmarshal(playerListJSON(), &allPlayers)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"gameData": map[string]any{
				"gameMode":  gm,
				"gameTime":  420.0,
				"mapName":   "Map11",
				"mapNumber": 11,
			},
			"allPlayers": allPlayers,
		})
	})

	ls.srv = httptest.NewTLSServer(mux)
	return ls
}

func (s *r347E2ELiveServer) Close() {
	if s != nil && s.srv != nil {
		s.srv.Close()
	}
}

func (s *r347E2ELiveServer) Client() spellTimerLiveClient {
	return &defaultSpellTimerLiveClient{baseURL: s.srv.URL}
}

func newR347NativeCapturerForTestPID() *windowsSpellTimerCapturer {
	selfPID := uint32(os.Getpid())
	capr := newNativeSpellTimerCapturer().(*windowsSpellTimerCapturer)
	capr.isGameProcessPID = func(pid uint32) bool { return pid == selfPID }
	return capr
}

func r347OverlayWindowState(ov *windowsSpellTimerOverlay) (hwnd uintptr, visible bool, rc stRect) {
	if ov == nil {
		return 0, false, stRect{}
	}
	hwnd = ov.WindowHandle()
	if hwnd == 0 {
		return 0, false, stRect{}
	}
	var mu sync.Mutex
	withPerMonitorDPIContext(func() {
		vis, _, _ := mayhemVisible.Call(hwnd)
		var gotRect stRect
		r347GetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&gotRect)))
		mu.Lock()
		visible = vis != 0
		rc = gotRect
		mu.Unlock()
	})
	return hwnd, visible, rc
}

func r347BuildCommonRuntimeDeps(
	t *testing.T,
	liveServer *r347E2ELiveServer,
	diags *r347DiagCollector,
	ovHolder *atomic.Pointer[windowsSpellTimerOverlay],
	startInput func(ctx context.Context, o spellInputOptions) (spellInputSource, error),
) spellTimerRuntimeDeps {
	t.Helper()
	return spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		LiveClient: liveServer.Client(),
		NewCapturer: func() spellTimerCapturer {
			return newR347NativeCapturerForTestPID()
		},
		NewOverlay: func() spellTimerOverlay {
			ov := newNativeSpellTimerOverlay().(*windowsSpellTimerOverlay)
			if ovHolder != nil {
				ovHolder.Store(ov)
			}
			return ov
		},
		NewRasterizer:  newNativeSpellTimerTextRasterizer,
		StartInput:     startInput,
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID))
			if !ok {
				return nil, false
			}
			f, err := buildSpellTimerFaceTemplate(b)
			if err != nil {
				return nil, false
			}
			return f, true
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			return loadSpellTimerTestIconByKey(t, spellKey)
		},
		LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
			return spellTimerUltimateSpec{
				ChampionID: championID,
				Cooldowns:  [3]float64{120, 100, 80},
				Source:     "test-e2e",
			}, true
		},
		RecordDiagnostic:    diags.Record,
		WindowProbeInterval: 50 * time.Millisecond,
		InitialLocateDelays: []time.Duration{20 * time.Millisecond, 80 * time.Millisecond, 180 * time.Millisecond},
		NotchConfirmDelays:  []time.Duration{20 * time.Millisecond, 60 * time.Millisecond},
	}
}

func r347StandardSessionMeta(gameID, queueID int64, mapID int, gameMode string) *spellTimerSessionMeta {
	return &spellTimerSessionMeta{
		GameID:                 gameID,
		QueueID:                queueID,
		MapID:                  mapID,
		GameMode:               gameMode,
		Elevated:               true,
		SelfIdentityCandidates: []string{"Self#CN1"},
		EnemyChampionIDs: map[string]int64{
			"galio": 3, "nasus": 75, "malphite": 54, "lucian": 236, "seraphine": 147,
		},
	}
}

// TestR347WindowsNativeCapturerPriorityAndCheckForegroundLatency 验证原生截图器多窗口择优、
// 隐藏/0尺寸过滤、缓存作废重查，以及真实 Win32 前台一致 1Hz 核对耗时（微秒级）。
func TestR347WindowsNativeCapturerPriorityAndCheckForegroundLatency(t *testing.T) {
	winW, winH := chooseR347E2EWindowSize()
	bgra, panel := buildR347ScaledUnseenBGRA(t, winW, winH)

	// 创建 1 个隐藏 RiotWindowClass 窗口，确认绝不被选中
	hiddenWin := newR347E2EGameWindow(t, 0, 0, 0, 0, false, nil, panel)
	defer hiddenWin.Close()

	capr := newR347NativeCapturerForTestPID()
	defer capr.Close()
	if info, ok := capr.ProbeWindow(); ok && info.Found {
		t.Fatalf("隐藏/0尺寸窗口绝不能返回有效窗口: %+v", info)
	}

	// 创建可见有效窗口并置前
	visWin := newR347E2EGameWindow(t, 0, 0, winW, winH, true, bgra, panel)
	defer visWin.Close()
	visWin.BringToFront()

	info, ok := capr.ProbeWindow()
	if !ok || !info.Found || info.HWND != visWin.hwnd || info.ClientRect.W <= 0 || info.ClientRect.H <= 0 {
		t.Fatalf("应选中可见有效窗口 hwnd=%x，实际 ok=%v info=%+v", visWin.hwnd, ok, info)
	}

	// 实测真实 Win32 CheckForeground 前台一致单次耗时
	fgNow, _, _ := mayhemGetFG.Call()
	if fgNow == visWin.hwnd {
		const iters = 20000
		t0 := time.Now()
		matched := 0
		for i := 0; i < iters; i++ {
			fgMatch, otherValid, _ := capr.CheckForeground(visWin.hwnd, visWin.pid)
			if fgMatch && !otherValid {
				matched++
			}
		}
		perCall := time.Since(t0) / iters
		t.Logf("真实 Win32 CheckForeground 前台一致单次耗时: %v (%d/%d 命中)", perCall, matched, iters)
		if matched != iters {
			t.Fatalf("前台一致命中次数不足: %d/%d", matched, iters)
		}
	} else {
		t.Logf("当前桌面会话未授予 SetForegroundWindow (fg=%x, win=%x)，跳过前台一致微基准", fgNow, visWin.hwnd)
	}

	// 隐藏已缓存窗口后，ProbeWindow 必须立即作废旧缓存且返回 Found=false
	visWin.SetVisible(false)
	time.Sleep(30 * time.Millisecond)
	if info2, ok2 := capr.ProbeWindow(); ok2 && info2.Found {
		t.Fatalf("缓存窗口变为隐藏后应立即作废，实际仍返回 %+v", info2)
	}
}

// TestR347WindowsNativeOverlayRebuildOnFailure 验证原生浮层在创建失败或 UpdateLayeredWindow 返回 0 时自动重建一次并成功，且无句柄泄漏。
func TestR347WindowsNativeOverlayRebuildOnFailure(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	rast := newNativeSpellTimerTextRasterizer()
	if closer, ok := rast.(interface{ Close() }); ok {
		defer closer.Close()
	}
	frame := renderSpellTimerOverlay(
		spellTimerPanel{cx: 512, line: 216, s: 0.5333},
		false, 1024, 768,
		[]spellTimerRowCard{{
			Row:    0,
			Spells: []spellTimerSpellView{{Key: "SummonerFlash", Earliest: 500, Latest: 500, State: spellTimerCooling, Progress: 0.4, Remaining: 180}},
		}},
		nil,
		rast,
	)
	if frame == nil {
		t.Fatalf("渲染测试帧失败")
	}

	// 子场景 A：首次 UpdateLayeredWindow 返回 0，重建窗口后第二次成功
	var applyCalls atomic.Int32
	ov := newNativeSpellTimerOverlay().(*windowsSpellTimerOverlay)
	ov.applyFrameFn = func(hwnd uintptr, dib *mayhemWindowsDIB, origin image.Point, f *spellTimerOverlayFrame) bool {
		if applyCalls.Add(1) == 1 {
			return false
		}
		return applySpellTimerLayeredFrame(hwnd, dib, origin, f)
	}
	if !ov.ShowWithResult(image.Pt(0, 0), frame) {
		t.Fatalf("首次 UpdateLayeredWindow 返回 0 后应重建窗口并第二次成功")
	}
	if applyCalls.Load() != 2 {
		t.Fatalf("期望 applyFrame 调用 2 次，实际 %d", applyCalls.Load())
	}
	ov.Close()

	// 子场景 B：首次创建窗口失败（返回 0），第二次成功
	var createCalls atomic.Int32
	ov2 := newNativeSpellTimerOverlay().(*windowsSpellTimerOverlay)
	ov2.createWindowFn = func() uintptr {
		if createCalls.Add(1) == 1 {
			return 0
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
		return hwnd
	}
	if !ov2.ShowWithResult(image.Pt(0, 0), frame) {
		t.Fatalf("首次创建窗口失败后应重建一次并成功")
	}
	if createCalls.Load() != 2 {
		t.Fatalf("期望 createWindow 调用 2 次，实际 %d", createCalls.Load())
	}
	ov2.Close()
}

// TestR347WindowsRealWindowE2E 覆盖 P3 全部 6 组真实窗口端到端场景（真实 RiotWindowClass + 真实 BitBlt + 真实分层浮层 + 真实命名管道 + 真实本地 TLS 2999）。
func TestR347WindowsRealWindowE2E(t *testing.T) {
	winW, winH := chooseR347E2EWindowSize()
	bgra, panel := buildR347ScaledUnseenBGRA(t, winW, winH)
	drv := newR347InputDriver(t)
	defer drv.Cleanup()

	gameWin := newR347E2EGameWindow(t, 0, 0, winW, winH, true, bgra, panel)
	defer gameWin.Close()
	gameWin.BringToFront()

	// 确认当前桌面确实支持真实窗口前台显示与屏幕 DC BitBlt
	probeCap := newR347NativeCapturerForTestPID()
	winInfo, probeOK := probeCap.ProbeWindow()
	if !probeOK || !winInfo.Found || winInfo.HWND != gameWin.hwnd {
		probeCap.Close()
		t.Fatalf("原生截图器未能探测到真实 RiotWindowClass 窗口: ok=%v info=%+v", probeOK, winInfo)
	}
	if !winInfo.Foreground {
		gameWin.BringToFront()
		time.Sleep(50 * time.Millisecond)
		winInfo, _ = probeCap.ProbeWindow()
	}
	if !winInfo.Foreground {
		probeCap.Close()
		t.Fatalf("当前 Windows 会话桌面未能将真实 RiotWindowClass 窗口置前 (hwnd=%x)", gameWin.hwnd)
	}
	probeView, _, capOK := probeCap.CaptureClientRect(image.Rect(0, 0, winInfo.ClientRect.W, winInfo.ClientRect.H))
	probeCap.Close()
	if !capOK || probeView.Empty() {
		t.Fatalf("当前 Windows 会话屏幕 DC 无法 BitBlt 截取真实窗口画面 (ok=%v empty=%v)", capOK, probeView.Empty())
	}
	t.Logf("真实游戏窗口就绪: clientRect=%+v panel={cx:%.1f line:%.1f s:%.4f}", winInfo.ClientRect, panel.cx, panel.line, panel.s)

	// 场景 1：3130 / 3140 / 870 / 420 / 480(SWIFTPLAY) / queue 0+CLASSIC 全流程，
	// 经真实命名管道 + runHelperSession，点击 5 敌人 10 召唤师技能 + 5 大招圆点全部 recorded、浮层可见位置正确、松 Tab 隐藏。
	t.Run("Scenario1_AllAllowedQueues15ClicksAndRealOverlay", func(t *testing.T) {
		cases := []struct {
			name     string
			queueID  int64
			gameMode string
		}{
			{"Custom3130", 3130, "CLASSIC"},
			{"Practice3140", 3140, "PRACTICETOOL"},
			{"Bots870", 870, "CLASSIC"},
			{"Ranked420", 420, "CLASSIC"},
			{"Swiftplay480", 480, "SWIFTPLAY"},
			{"Unknown0Classic", 0, "CLASSIC"},
		}
		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gameWin.BringToFront()
				liveServer := newR347E2ELiveServer(t, tc.gameMode)
				defer liveServer.Close()

				diags := &r347DiagCollector{}
				var ovPtr atomic.Pointer[windowsSpellTimerOverlay]
				deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, &ovPtr, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
					return startR347RealNamedPipeInput(ctx, o, drv, false)
				})
				deps.NoSignalFirstSec = 1000
				mgr := newSpellTimerManager(deps)
				mgr.SetEnabledFlag(true)
				mgr.HandlePhase("InProgress", r347StandardSessionMeta(int64(5000+idx), tc.queueID, 11, tc.gameMode))

				r347WaitUntil(t, 5*time.Second, "命名管道输入源就绪", func() bool {
					for _, ev := range diags.Filter("spell_timer_helper") {
						if ev["result"] == "ok" {
							return true
						}
					}
					return false
				})

				// 按下 Tab 等待真实 BitBlt 定位面板成功
				drv.SetTab(true)
				defer drv.SetTab(false)
				r347WaitUntil(t, 5*time.Second, "真实截图面板定位成功", func() bool {
					for _, ev := range diags.Filter("spell_timer_locate") {
						if ok, _ := ev["ok"].(bool); ok {
							return true
						}
					}
					return false
				})

				// 依次点击 5 名敌人的 10 个召唤师技能 + 5 个大招圆点（共 15 项）
				clientRC := winInfo.ClientRect
				c := spellTimerIconSize * panel.s / 2
				expectedRecorded := 0
				for r := 0; r < 5; r++ {
					for slot := 0; slot < 2; slot++ {
						ix, iy := spellTimerIconXY(panel, false, r, slot)
						drv.Click(clientRC.X+int(math.Round(ix+c)), clientRC.Y+int(math.Round(iy+c)), false)
						expectedRecorded++
						want := expectedRecorded
						r347WaitUntil(t, 3*time.Second, fmt.Sprintf("row=%d slot=%d recorded", r, slot), func() bool {
							cnt := 0
							for _, ev := range diags.Filter("spell_timer_click") {
								if ev["result"] == "recorded" {
									cnt++
								}
							}
							return cnt >= want
						})
					}
					ux, uy := spellTimerUltDotCenter(panel, false, r)
					drv.Click(clientRC.X+int(math.Round(ux)), clientRC.Y+int(math.Round(uy)), false)
					expectedRecorded++
					want := expectedRecorded
					r347WaitUntil(t, 3*time.Second, fmt.Sprintf("row=%d ultimate recorded", r), func() bool {
						cnt := 0
						for _, ev := range diags.Filter("spell_timer_click") {
							if ev["result"] == "recorded" {
								cnt++
							}
						}
						return cnt >= want
					})
				}

				// 校验真实原生浮层窗口可见且位于游戏客户区正确范围内
				ov := ovPtr.Load()
				r347WaitUntil(t, 3*time.Second, "原生浮层窗口可见", func() bool {
					_, vis, _ := r347OverlayWindowState(ov)
					return vis
				})
				ovHWND, ovVis, ovRC := r347OverlayWindowState(ov)
				if ovHWND == 0 || !ovVis {
					t.Fatalf("原生浮层窗口应可见: hwnd=%x vis=%v", ovHWND, ovVis)
				}
				if int(ovRC.Left) < clientRC.X-4 || int(ovRC.Top) < clientRC.Y-4 ||
					int(ovRC.Right) > clientRC.X+clientRC.W+4 || int(ovRC.Bottom) > clientRC.Y+clientRC.H+4 ||
					ovRC.Right <= ovRC.Left || ovRC.Bottom <= ovRC.Top {
					t.Fatalf("原生浮层位置异常: overlayRect=%+v clientRect=%+v", ovRC, clientRC)
				}

				// 松开 Tab 后原生浮层必须隐藏
				drv.SetTab(false)
				r347WaitUntil(t, 3*time.Second, "松开 Tab 后原生浮层隐藏", func() bool {
					_, vis, _ := r347OverlayWindowState(ov)
					return !vis
				})

				mgr.Stop("scenario1-done")
				t.Logf("%s 通过: 15 项全部 recorded, overlayRect=%+v", tc.name, ovRC)
			})
		}
	})

	// 场景 2：900 URF / 950 / 4210 / 自定义+URF / 大乱斗 不启动并记录准确 spell_timer_session reason
	t.Run("Scenario2_BlockedModesRecordSessionReason", func(t *testing.T) {
		liveServer := newR347E2ELiveServer(t, "CLASSIC")
		defer liveServer.Close()

		diags := &r347DiagCollector{}
		var inputStarts atomic.Int32
		deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, nil, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			inputStarts.Add(1)
			return startR347RealNamedPipeInput(ctx, o, drv, false)
		})
		mgr := newSpellTimerManager(deps)
		defer mgr.Stop("scenario2-done")
		mgr.SetEnabledFlag(true)

		blocked := []struct {
			gameID     int64
			queueID    int64
			mapID      int
			gameMode   string
			wantReason string
		}{
			{6001, 900, 11, "URF", "entertainment-mode"},
			{6002, 950, 11, "CLASSIC", "entertainment-mode"},
			{6003, 4210, 11, "CLASSIC", "entertainment-mode"},
			{6004, 3130, 11, "URF", "entertainment-mode"},
			{6005, 450, 12, "ARAM", "map-unsupported"},
		}
		for _, tc := range blocked {
			mgr.HandlePhase("EndOfGame", nil)
			mgr.HandlePhase("InProgress", r347StandardSessionMeta(tc.gameID, tc.queueID, tc.mapID, tc.gameMode))
			if mgr.HasActiveSession() {
				t.Fatalf("queue=%d map=%d mode=%s 不应启动会话", tc.queueID, tc.mapID, tc.gameMode)
			}
		}
		if inputStarts.Load() != 0 {
			t.Fatalf("被排除模式不应启动输入源，实际=%d", inputStarts.Load())
		}
		sessions := diags.Filter("spell_timer_session")
		if len(sessions) != len(blocked) {
			t.Fatalf("期望 %d 条 spell_timer_session，实际 %d: %+v", len(blocked), len(sessions), sessions)
		}
		for i, tc := range blocked {
			gotReason, _ := sessions[i]["reason"].(string)
			gotStarted, _ := sessions[i]["started"].(bool)
			if gotStarted || gotReason != tc.wantReason {
				t.Errorf("case %d (q=%d map=%d mode=%s): got started=%v reason=%q, want false/%q",
					i, tc.queueID, tc.mapID, tc.gameMode, gotStarted, gotReason, tc.wantReason)
			}
		}
	})

	// 场景 3：会话先绑定旧 RiotWindowClass 窗口并记一个计时，随后创建并置前新 RiotWindowClass 窗口，
	// 断言自动重绑（window_rebinds >= 1）、旧计时保留、新窗口点击正常记录。
	t.Run("Scenario3_WindowRebindPreservesTimerAndNewWindowWorks", func(t *testing.T) {
		gameWin.BringToFront()
		liveServer := newR347E2ELiveServer(t, "CLASSIC")
		defer liveServer.Close()

		diags := &r347DiagCollector{}
		var ovPtr atomic.Pointer[windowsSpellTimerOverlay]
		var pipeCount atomic.Int32
		deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, &ovPtr, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			pipeCount.Add(1)
			return startR347RealNamedPipeInput(ctx, o, drv, false)
		})
		deps.RedrawInterval = 100 * time.Millisecond
		deps.WindowRebindCooldown = 500 * time.Millisecond
		deps.NoSignalFirstSec = 10000

		mgr := newSpellTimerManager(deps)
		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", r347StandardSessionMeta(7001, 420, 11, "CLASSIC"))

		r347WaitUntil(t, 5*time.Second, "首源就绪", func() bool { return pipeCount.Load() == 1 })

		// 在旧窗口按 Tab 定位并点击第 0 行闪现
		drv.SetTab(true)
		r347WaitUntil(t, 5*time.Second, "旧窗口定位成功", func() bool {
			return len(diags.Filter("spell_timer_locate")) >= 1
		})
		c := spellTimerIconSize * panel.s / 2
		ix0, iy0 := spellTimerIconXY(panel, false, 0, 0)
		drv.Click(winInfo.ClientRect.X+int(math.Round(ix0+c)), winInfo.ClientRect.Y+int(math.Round(iy0+c)), false)
		r347WaitUntil(t, 3*time.Second, "旧窗口第 0 行闪现 recorded", func() bool {
			for _, ev := range diags.Filter("spell_timer_click") {
				if ev["result"] == "recorded" {
					return true
				}
			}
			return false
		})
		drv.SetTab(false)
		time.Sleep(60 * time.Millisecond)

		// 创建并置前第二个真实 RiotWindowClass 窗口
		newWin := newR347E2EGameWindow(t, 0, 0, winW, winH, true, bgra, panel)
		defer newWin.Close()
		newWin.BringToFront()

		r347WaitUntil(t, 5*time.Second, "自动重绑到新窗口", func() bool {
			return len(diags.Filter("spell_timer_window_rebind")) >= 1 && pipeCount.Load() >= 2
		})
		rebinds := diags.Filter("spell_timer_window_rebind")
		if preserved, _ := rebinds[0]["preserved_timers"].(int); preserved < 1 {
			t.Fatalf("重绑应保留旧计时，preserved_timers=%v", rebinds[0]["preserved_timers"])
		}

		// 在新窗口按 Tab 重新定位并点击第 1 行闪现，确认记录成功且浮层可见
		drv.SetTab(true)
		defer drv.SetTab(false)
		r347WaitUntil(t, 5*time.Second, "新窗口重定位成功", func() bool {
			okCount := 0
			for _, ev := range diags.Filter("spell_timer_locate") {
				if ok, _ := ev["ok"].(bool); ok {
					okCount++
				}
			}
			return okCount >= 2
		})
		ix1, iy1 := spellTimerIconXY(panel, false, 1, 0)
		drv.Click(int(math.Round(ix1+c)), int(math.Round(iy1+c)), false)
		r347WaitUntil(t, 3*time.Second, "新窗口第 1 行闪现 recorded", func() bool {
			cnt := 0
			for _, ev := range diags.Filter("spell_timer_click") {
				if ev["result"] == "recorded" {
					cnt++
				}
			}
			return cnt >= 2
		})
		drv.SetTab(false)
		mgr.Stop("scenario3-done")

		summaries := diags.Filter("spell_timer_summary")
		if len(summaries) != 1 {
			t.Fatalf("期望 1 条 summary，实际 %d", len(summaries))
		}
		if wr, _ := summaries[0]["window_rebinds"].(int); wr < 1 {
			t.Fatalf("window_rebinds = %v, want >= 1", summaries[0]["window_rebinds"])
		}
	})

	// 场景 4：第一个真实命名管道输入源握手成功但永不送事件，自动触发无信号重启后，第二个真实命名管道输入源正常工作。
	t.Run("Scenario4_SilentFirstPipeAutoRestartsThenWorks", func(t *testing.T) {
		gameWin.BringToFront()
		liveServer := newR347E2ELiveServer(t, "CLASSIC")
		defer liveServer.Close()

		diags := &r347DiagCollector{}
		var ovPtr atomic.Pointer[windowsSpellTimerOverlay]
		var startSeq atomic.Int32
		deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, &ovPtr, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			seq := startSeq.Add(1)
			return startR347RealNamedPipeInput(ctx, o, drv, seq == 1)
		})
		deps.RedrawInterval = 40 * time.Millisecond
		deps.NoSignalFirstSec = 3
		deps.NoSignalRepeatSec = 6
		deps.NoSignalMaxRestarts = 3

		mgr := newSpellTimerManager(deps)
		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", r347StandardSessionMeta(8001, 420, 11, "CLASSIC"))

		r347WaitUntil(t, 5*time.Second, "无信号自愈启动第二个真实命名管道源", func() bool {
			return startSeq.Load() >= 2 && len(diags.Filter("spell_timer_no_signal_restart")) >= 1
		})

		drv.SetTab(true)
		defer drv.SetTab(false)
		r347WaitUntil(t, 5*time.Second, "第二源定位成功", func() bool {
			for _, ev := range diags.Filter("spell_timer_locate") {
				if ok, _ := ev["ok"].(bool); ok {
					return true
				}
			}
			return false
		})
		c := spellTimerIconSize * panel.s / 2
		ix0, iy0 := spellTimerIconXY(panel, false, 0, 0)
		drv.Click(winInfo.ClientRect.X+int(math.Round(ix0+c)), winInfo.ClientRect.Y+int(math.Round(iy0+c)), false)
		r347WaitUntil(t, 3*time.Second, "第二源点击 recorded", func() bool {
			for _, ev := range diags.Filter("spell_timer_click") {
				if ev["result"] == "recorded" {
					return true
				}
			}
			return false
		})
		drv.SetTab(false)
		mgr.Stop("scenario4-done")

		summaries := diags.Filter("spell_timer_summary")
		if len(summaries) != 1 {
			t.Fatalf("期望 1 条 summary，实际 %d", len(summaries))
		}
		if nsr, _ := summaries[0]["no_signal_restarts"].(int); nsr < 1 {
			t.Fatalf("no_signal_restarts = %v, want >= 1", summaries[0]["no_signal_restarts"])
		}
	})

	// 场景 5：加速配置下模拟玩家 2 分钟不按 Tab，无信号重启不超过 3 次，之后按 Tab 与点击正常记录。
	t.Run("Scenario5_TwoMinutesNoTabCappedAtThreeThenWorks", func(t *testing.T) {
		gameWin.BringToFront()
		liveServer := newR347E2ELiveServer(t, "CLASSIC")
		defer liveServer.Close()

		diags := &r347DiagCollector{}
		var ovPtr atomic.Pointer[windowsSpellTimerOverlay]
		var startSeq atomic.Int32
		deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, &ovPtr, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			startSeq.Add(1)
			return startR347RealNamedPipeInput(ctx, o, drv, false)
		})
		// 15ms/tick * 120 tick ≈ 1.8s 模拟完整 2 分钟（120s）不按 Tab
		deps.RedrawInterval = 15 * time.Millisecond
		deps.NoSignalFirstSec = 15
		deps.NoSignalRepeatSec = 30
		deps.NoSignalMaxRestarts = 3

		mgr := newSpellTimerManager(deps)
		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", r347StandardSessionMeta(9001, 420, 11, "CLASSIC"))

		// 等 3 次无信号重启达到上限后再额外跑超过 50 个 tick（覆盖完整 120s+）
		r347WaitUntil(t, 6*time.Second, "达到 3 次无信号重启上限", func() bool {
			return len(diags.Filter("spell_timer_no_signal_restart")) == 3
		})
		time.Sleep(850 * time.Millisecond)

		if got := len(diags.Filter("spell_timer_no_signal_restart")); got != 3 {
			t.Fatalf("2 分钟不按 Tab 无信号重启不应超过 3 次，实际=%d", got)
		}
		if got := startSeq.Load(); got != 4 {
			t.Fatalf("总输入源启动次数应为 4（初始 1 + 自愈 3），实际=%d", got)
		}

		// 2 分钟后玩家按 Tab 与点击仍应完全正常
		drv.SetTab(true)
		defer drv.SetTab(false)
		r347WaitUntil(t, 5*time.Second, "2 分钟后按 Tab 定位成功", func() bool {
			for _, ev := range diags.Filter("spell_timer_locate") {
				if ok, _ := ev["ok"].(bool); ok {
					return true
				}
			}
			return false
		})
		c := spellTimerIconSize * panel.s / 2
		ix0, iy0 := spellTimerIconXY(panel, false, 0, 0)
		drv.Click(winInfo.ClientRect.X+int(math.Round(ix0+c)), winInfo.ClientRect.Y+int(math.Round(iy0+c)), false)
		r347WaitUntil(t, 3*time.Second, "2 分钟后点击 recorded", func() bool {
			for _, ev := range diags.Filter("spell_timer_click") {
				if ev["result"] == "recorded" {
					return true
				}
			}
			return false
		})
		drv.SetTab(false)
		mgr.Stop("scenario5-done")
	})

	// 场景 6：gamestats 恒返回 404（含 allgamedata 404 模拟彻底无对局时间），召唤师技能和大招仍能记录并真实显示原生浮层。
	t.Run("Scenario6_GameStats404StillRecordsAndShowsRealOverlay", func(t *testing.T) {
		gameWin.BringToFront()
		liveServer := newR347E2ELiveServer(t, "CLASSIC")
		liveServer.gameStats404.Store(true)
		liveServer.allGame404.Store(true)
		defer liveServer.Close()

		diags := &r347DiagCollector{}
		var ovPtr atomic.Pointer[windowsSpellTimerOverlay]
		deps := r347BuildCommonRuntimeDeps(t, liveServer, diags, &ovPtr, func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return startR347RealNamedPipeInput(ctx, o, drv, false)
		})
		deps.NoSignalFirstSec = 1000

		mgr := newSpellTimerManager(deps)
		mgr.SetEnabledFlag(true)
		mgr.HandlePhase("InProgress", r347StandardSessionMeta(10001, 420, 11, "CLASSIC"))

		r347WaitUntil(t, 5*time.Second, "输入源就绪", func() bool {
			for _, ev := range diags.Filter("spell_timer_helper") {
				if ev["result"] == "ok" {
					return true
				}
			}
			return false
		})

		drv.SetTab(true)
		defer drv.SetTab(false)
		r347WaitUntil(t, 5*time.Second, "面板定位成功", func() bool {
			for _, ev := range diags.Filter("spell_timer_locate") {
				if ok, _ := ev["ok"].(bool); ok {
					return true
				}
			}
			return false
		})

		c := spellTimerIconSize * panel.s / 2
		ix0, iy0 := spellTimerIconXY(panel, false, 0, 0)
		drv.Click(winInfo.ClientRect.X+int(math.Round(ix0+c)), winInfo.ClientRect.Y+int(math.Round(iy0+c)), false)
		ux0, uy0 := spellTimerUltDotCenter(panel, false, 0)
		drv.Click(winInfo.ClientRect.X+int(math.Round(ux0)), winInfo.ClientRect.Y+int(math.Round(uy0)), false)

		r347WaitUntil(t, 4*time.Second, "gamestats 404 下召唤师技能与大招均 recorded", func() bool {
			hasSum, hasUlt := false, false
			for _, ev := range diags.Filter("spell_timer_click") {
				if ev["result"] != "recorded" {
					continue
				}
				if ev["hit_kind"] == "summoner" {
					hasSum = true
				}
				if ev["hit_kind"] == "ultimate" {
					hasUlt = true
				}
			}
			return hasSum && hasUlt
		})

		ov := ovPtr.Load()
		r347WaitUntil(t, 3*time.Second, "gamestats 404 下原生浮层真实可见", func() bool {
			_, vis, _ := r347OverlayWindowState(ov)
			return vis
		})
		drv.SetTab(false)
		r347WaitUntil(t, 3*time.Second, "松开 Tab 后浮层隐藏", func() bool {
			_, vis, _ := r347OverlayWindowState(ov)
			return !vis
		})
		mgr.Stop("scenario6-done")
	})
}
