//go:build windows

package spellinput

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	winSeeMaskNoCloseProcess      uint32 = 0x00000040
	winErrorCancelled             uint32 = 1223
	winPipeBufSize                uint32 = 16384
	winPipeRejectRemoteClients    uint32 = 0x00000008
	winACLSizeInformation         uint32 = 2
	winAccessAllowedACEType       uint8  = 0
	winSM_SWAPBUTTON              int32  = 23
	winCreateWaitableTimerHighRes uint32 = 0x00000002
	winTimerAllAccess             uint32 = 0x001F0003
	winProcessPerMonitorDPIAware  uint32 = 2
	winDefaultElevatedTimeout            = 30 * time.Second
	winDefaultConnectTimeout             = 6 * time.Second
)

var (
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modUser32   = windows.NewLazySystemDLL("user32.dll")
	modShell32  = windows.NewLazySystemDLL("shell32.dll")
	modAdvapi32 = windows.NewLazySystemDLL("advapi32.dll")
	modShcore   = windows.NewLazySystemDLL("shcore.dll")

	procCreateNamedPipeW            = modKernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe            = modKernel32.NewProc("ConnectNamedPipe")
	procGetNamedPipeClientProcessId = modKernel32.NewProc("GetNamedPipeClientProcessId")
	procGetNamedPipeServerProcessId = modKernel32.NewProc("GetNamedPipeServerProcessId")
	procCancelIoEx                  = modKernel32.NewProc("CancelIoEx")
	procQueryPerformanceCounter     = modKernel32.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFrequency   = modKernel32.NewProc("QueryPerformanceFrequency")
	procCreateWaitableTimerExW      = modKernel32.NewProc("CreateWaitableTimerExW")
	procCreateWaitableTimerW        = modKernel32.NewProc("CreateWaitableTimerW")
	procSetWaitableTimer            = modKernel32.NewProc("SetWaitableTimer")

	procGetAsyncKeyState          = modUser32.NewProc("GetAsyncKeyState")
	procGetCursorPos              = modUser32.NewProc("GetCursorPos")
	procGetSystemMetrics          = modUser32.NewProc("GetSystemMetrics")
	procGetForegroundWindow       = modUser32.NewProc("GetForegroundWindow")
	procIsWindow                  = modUser32.NewProc("IsWindow")
	procGetWindowThreadProcessId  = modUser32.NewProc("GetWindowThreadProcessId")
	procSetProcessDpiAwarenessCtx = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDpiAwareness    = modShcore.NewProc("SetProcessDpiAwareness")
	procShellExecuteExW           = modShell32.NewProc("ShellExecuteExW")
	procGetAclInformation         = modAdvapi32.NewProc("GetAclInformation")
	procGetAce                    = modAdvapi32.NewProc("GetAce")
)

type winPoint struct {
	X int32
	Y int32
}

type winACLSizeInfo struct {
	AceCount      uint32
	AclBytesInUse uint32
	AclBytesFree  uint32
}

type winAccessAllowedACEHeader struct {
	AceType  uint8
	AceFlags uint8
	AceSize  uint16
	Mask     uint32
	SidStart uint32
}

type winShellExecuteInfo struct {
	CbSize       uint32
	FMask        uint32
	Hwnd         uintptr
	LpVerb       *uint16
	LpFile       *uint16
	LpParameters *uint16
	LpDirectory  *uint16
	NShow        int32
	HInstApp     uintptr
	LpIDList     uintptr
	LpClass      *uint16
	HkeyClass    uintptr
	DwHotKey     uint32
	HIconMonitor uintptr
	HProcess     windows.Handle
}

// EnablePerMonitorDPIAwarenessV2 将当前进程设置为每显示器 DPI 感知 V2，使鼠标坐标直接对应物理像素。
func EnablePerMonitorDPIAwarenessV2() {
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
	if procSetProcessDpiAwarenessCtx.Find() == nil {
		r1, _, _ := procSetProcessDpiAwarenessCtx.Call(^uintptr(3))
		if r1 != 0 {
			return
		}
	}
	if procSetProcessDpiAwareness.Find() == nil {
		_, _, _ = procSetProcessDpiAwareness.Call(uintptr(winProcessPerMonitorDPIAware))
	}
}

// QPC 读取高精度单调时钟计数与每秒频率（QueryPerformanceCounter / QueryPerformanceFrequency）。
func QPC() (int64, int64) {
	var now, freq int64
	_, _, _ = procQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&now)))
	_, _, _ = procQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq)))
	return now, freq
}

// HighResWaiter 封装 Windows 高精度可等待定时器，避免忙等并支持 ctx 取消。
type HighResWaiter struct {
	timer     windows.Handle
	cancelEvt windows.Handle
}

// NewHighResWaiter 创建高精度可等待定时器（失败时回退普通可等待定时器）。
func NewHighResWaiter() (*HighResWaiter, error) {
	var timer windows.Handle
	if procCreateWaitableTimerExW.Find() == nil {
		r1, _, _ := procCreateWaitableTimerExW.Call(
			0,
			0,
			uintptr(winCreateWaitableTimerHighRes),
			uintptr(winTimerAllAccess),
		)
		timer = windows.Handle(r1)
	}
	if timer == 0 {
		r1, _, err := procCreateWaitableTimerW.Call(0, 1, 0)
		if r1 == 0 {
			if err != nil {
				return nil, err
			}
			return nil, errors.New("CreateWaitableTimerW failed")
		}
		timer = windows.Handle(r1)
	}
	cancel_evt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(timer)
		return nil, err
	}
	return &HighResWaiter{timer: timer, cancelEvt: cancel_evt}, nil
}

// Wait 等待指定时长或直到 ctx 取消。
func (w *HighResWaiter) Wait(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if d <= 0 {
		return nil
	}
	due_time := -(d.Nanoseconds() / 100)
	if due_time == 0 {
		due_time = -1
	}
	_ = windows.ResetEvent(w.cancelEvt)
	r1, _, call_err := procSetWaitableTimer.Call(
		uintptr(w.timer),
		uintptr(unsafe.Pointer(&due_time)),
		0,
		0,
		0,
		0,
	)
	if r1 == 0 {
		if call_err != nil {
			return call_err
		}
		return errors.New("SetWaitableTimer failed")
	}

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(w.cancelEvt)
		case <-stop:
		}
	}()

	wait_res, wait_err := windows.WaitForMultipleObjects([]windows.Handle{w.timer, w.cancelEvt}, false, windows.INFINITE)
	if wait_res == windows.WAIT_OBJECT_0 {
		return nil
	}
	if wait_res == windows.WAIT_OBJECT_0+1 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	if wait_err != nil {
		return wait_err
	}
	return errors.New("WaitForMultipleObjects failed")
}

// Close 释放定时器与事件句柄。
func (w *HighResWaiter) Close() {
	if w == nil {
		return
	}
	if w.timer != 0 {
		_ = windows.CloseHandle(w.timer)
		w.timer = 0
	}
	if w.cancelEvt != 0 {
		_ = windows.CloseHandle(w.cancelEvt)
		w.cancelEvt = 0
	}
}

// WindowsPollDeps 基于 Win32 只读窗口/按键接口实现 PollDeps。
// 严格遵守红线：绝不对游戏进程调用 OpenProcess，不注入，不装钩子，不发输入。
type WindowsPollDeps struct {
	GamePID  uint32
	GameHWND uintptr
	waiter   *HighResWaiter
}

// NewWindowsPollDeps 创建 Windows 轮询依赖实例。
func NewWindowsPollDeps(game_pid uint32, game_hwnd uintptr) (*WindowsPollDeps, error) {
	waiter, err := NewHighResWaiter()
	if err != nil {
		return nil, err
	}
	return &WindowsPollDeps{
		GamePID:  game_pid,
		GameHWND: game_hwnd,
		waiter:   waiter,
	}, nil
}

// Close 释放内部可等待定时器。
func (d *WindowsPollDeps) Close() {
	if d != nil && d.waiter != nil {
		d.waiter.Close()
	}
}

func (d *WindowsPollDeps) KeyState(vk int) uint16 {
	// 仅允许读取 Tab、鼠标左键、鼠标右键。
	if vk != VKTab && vk != VKLeftButton && vk != VKRightButton {
		return 0
	}
	r1, _, _ := procGetAsyncKeyState.Call(uintptr(vk))
	return uint16(r1)
}

func (d *WindowsPollDeps) CursorPos() (int, int, bool) {
	var pt winPoint
	r1, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if r1 == 0 {
		return 0, 0, false
	}
	return int(pt.X), int(pt.Y), true
}

func (d *WindowsPollDeps) ButtonsSwapped() bool {
	r1, _, _ := procGetSystemMetrics.Call(uintptr(winSM_SWAPBUTTON))
	return r1 != 0
}

func (d *WindowsPollDeps) IsGameWindowAlive() bool {
	if d.GameHWND == 0 {
		return false
	}
	r1, _, _ := procIsWindow.Call(d.GameHWND)
	if r1 == 0 {
		return false
	}
	if d.GamePID != 0 {
		var pid uint32
		_, _, _ = procGetWindowThreadProcessId.Call(d.GameHWND, uintptr(unsafe.Pointer(&pid)))
		if pid != 0 && pid != d.GamePID {
			return false
		}
	}
	return true
}

func (d *WindowsPollDeps) IsGameForeground() bool {
	fg, _, _ := procGetForegroundWindow.Call()
	if fg == 0 {
		return false
	}
	if d.GameHWND != 0 && fg == d.GameHWND {
		return true
	}
	if d.GamePID != 0 {
		var pid uint32
		_, _, _ = procGetWindowThreadProcessId.Call(fg, uintptr(unsafe.Pointer(&pid)))
		return pid == d.GamePID
	}
	return false
}

func (d *WindowsPollDeps) QPC() (int64, int64) {
	return QPC()
}

func (d *WindowsPollDeps) Wait(ctx context.Context, dur time.Duration) error {
	return d.waiter.Wait(ctx, dur)
}

// ProgramFilesDir 返回 64 位 %ProgramFiles% 目录。
func ProgramFilesDir() (string, error) {
	if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); pf != "" {
		return filepath.Clean(pf), nil
	}
	return `C:\Program Files`, nil
}

// SchtasksPath 返回系统目录下 schtasks.exe 的绝对路径。
func SchtasksPath() string {
	if sys_dir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sys_dir) != "" {
		return filepath.Join(sys_dir, "schtasks.exe")
	}
	return "schtasks.exe"
}

// QueryCurrentUserSID 查询当前进程所属用户的 SID。
func QueryCurrentUserSID() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// QueryCurrentProcessElevated 判断当前进程是否已处于管理员提权状态。
func QueryCurrentProcessElevated() (bool, bool) {
	token := windows.GetCurrentProcessToken()
	return token.IsElevated(), true
}

// QueryProcessUserSID 查询指定 PID 进程所属的用户 SID（仅用于校验父进程 loot-service.exe）。
func QueryProcessUserSID(pid uint32) (string, error) {
	if pid == 0 {
		return "", errors.New("zero pid")
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(proc)

	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
		return "", err
	}
	defer tok.Close()

	user, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// QueryProcessImagePath 查询指定 PID 进程的可执行映像完整路径（仅用于校验父进程或助手自身，绝不用于游戏进程）。
func QueryProcessImagePath(pid uint32) string {
	if pid == 0 {
		return ""
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(proc)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(proc, 0, &buf[0], &size); err != nil || size == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:size])
}

// QueryInstalledAppDirs 从当前用户注册表卸载项读取 Deep Legends 的安装目录列表。
func QueryInstalledAppDirs() []string {
	var dirs []string
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		key, err := registry.OpenKey(registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.READ|view)
		if err != nil {
			continue
		}
		names, _ := key.ReadSubKeyNames(-1)
		for _, name := range names {
			entry, open_err := registry.OpenKey(key, name, registry.QUERY_VALUE|view)
			if open_err != nil {
				continue
			}
			display_name, _, _ := entry.GetStringValue("DisplayName")
			location, _, _ := entry.GetStringValue("InstallLocation")
			entry.Close()
			if strings.EqualFold(strings.TrimSpace(display_name), "Deep Legends") && strings.TrimSpace(location) != "" {
				dirs = append(dirs, location)
			}
		}
		key.Close()
	}
	return dirs
}

// IsReparsePoint 检查 Windows 路径是否为重解析点（含目录联接点 junction 与符号链接）。
func IsReparsePoint(path string) (bool, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false, err
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// BuildCurrentUserPipeSecurityAttributes 构造仅允许当前用户完全访问的受保护 DACL 安全属性。
func BuildCurrentUserPipeSecurityAttributes() (*windows.SecurityAttributes, error) {
	sid_str, err := QueryCurrentUserSID()
	if err != nil || sid_str == "" {
		return nil, errors.New("empty current user sid")
	}
	sddl := "D:P(A;;GA;;;" + sid_str + ")"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
		InheritHandle:      0,
	}, nil
}

// SetAdminOnlyWritableACL 为目录或副本文件显式设置受保护 DACL（不依赖继承）：
// SYSTEM 与 Administrators 完全控制，Users 仅只读执行。
func SetAdminOnlyWritableACL(target_path string) error {
	sddl := "D:P(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)(A;OICI;GXGR;;;BU)"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		if err != nil {
			return err
		}
		return errors.New("empty DACL in admin security descriptor")
	}
	return windows.SetNamedSecurityInfo(
		target_path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
}

// VerifyHelperDirAdminOnlyWritable 读取目录 DACL 并校验不允许任何非管理员 SID 写入。
func VerifyHelperDirAdminOnlyWritable(dir_path string) bool {
	if strings.TrimSpace(dir_path) == "" {
		return false
	}
	if reparse, err := IsReparsePoint(dir_path); err != nil || reparse {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(dir_path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	var info winACLSizeInfo
	r1, _, _ := procGetAclInformation.Call(
		uintptr(unsafe.Pointer(dacl)),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
		uintptr(winACLSizeInformation),
	)
	if r1 == 0 || info.AceCount == 0 {
		return false
	}
	entries := make([]ACLEntry, 0, info.AceCount)
	for i := uint32(0); i < info.AceCount; i++ {
		var hdr *winAccessAllowedACEHeader
		ok, _, _ := procGetAce.Call(
			uintptr(unsafe.Pointer(dacl)),
			uintptr(i),
			uintptr(unsafe.Pointer(&hdr)),
		)
		if ok == 0 || hdr == nil {
			return false
		}
		if hdr.AceType != winAccessAllowedACEType {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&hdr.SidStart))
		entries = append(entries, ACLEntry{
			TrusteeSID: sid.String(),
			AccessMask: hdr.Mask,
			IsAllow:    true,
		})
	}
	return IsHelperDirDACLTrusted(entries)
}

// CreateNamedPipeServer 创建仅允许当前用户访问且拒绝远程连接的单实例异步命名管道服务端句柄。
func CreateNamedPipeServer(pipe_short_name string) (windows.Handle, error) {
	if !ValidatePipeName(pipe_short_name) {
		return windows.InvalidHandle, errors.New("invalid spell input pipe name")
	}
	sa, err := BuildCurrentUserPipeSecurityAttributes()
	if err != nil {
		return windows.InvalidHandle, err
	}
	full_path := `\\.\pipe\` + pipe_short_name
	path_ptr, err := windows.UTF16PtrFromString(full_path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	open_mode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED | windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	pipe_mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | winPipeRejectRemoteClients)
	r1, _, call_err := procCreateNamedPipeW.Call(
		uintptr(unsafe.Pointer(path_ptr)),
		uintptr(open_mode),
		uintptr(pipe_mode),
		1,
		uintptr(winPipeBufSize),
		uintptr(winPipeBufSize),
		0,
		uintptr(unsafe.Pointer(sa)),
	)
	h := windows.Handle(r1)
	if h == windows.InvalidHandle || h == 0 {
		if call_err != nil {
			return windows.InvalidHandle, call_err
		}
		return windows.InvalidHandle, errors.New("CreateNamedPipeW failed")
	}
	return h, nil
}

// ConnectNamedPipeClient 在助手进程中连接父进程创建的命名管道。
func ConnectNamedPipeClient(pipe_short_name string) (windows.Handle, error) {
	if !ValidatePipeName(pipe_short_name) {
		return windows.InvalidHandle, errors.New("invalid spell input pipe name")
	}
	full_path := `\\.\pipe\` + pipe_short_name
	path_ptr, err := windows.UTF16PtrFromString(full_path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	h, err := windows.CreateFile(
		path_ptr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil || h == windows.InvalidHandle {
		if err != nil {
			return windows.InvalidHandle, err
		}
		return windows.InvalidHandle, errors.New("CreateFile pipe failed")
	}
	return h, nil
}

// GetNamedPipeClientPID 查询连入命名管道服务端的客户端进程 PID。
func GetNamedPipeClientPID(pipe windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, err := procGetNamedPipeClientProcessId.Call(uintptr(pipe), uintptr(unsafe.Pointer(&pid)))
	if r1 == 0 {
		return 0, err
	}
	return pid, nil
}

// GetNamedPipeServerPID 查询命名管道客户端所连接的服务端进程 PID。
func GetNamedPipeServerPID(pipe windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, err := procGetNamedPipeServerProcessId.Call(uintptr(pipe), uintptr(unsafe.Pointer(&pid)))
	if r1 == 0 {
		return 0, err
	}
	return pid, nil
}

// WaitNamedPipeConnected 使用异步重叠 I/O 等待助手连入管道，响应 ctx 取消与超时。
func WaitNamedPipeConnected(ctx context.Context, pipe windows.Handle, timeout time.Duration) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)

	ov := windows.Overlapped{HEvent: ev}
	r1, _, call_err := procConnectNamedPipe.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
	if r1 == 0 {
		errno, _ := call_err.(syscall.Errno)
		switch errno {
		case windows.ERROR_PIPE_CONNECTED:
			return nil
		case windows.ERROR_IO_PENDING:
		default:
			return call_err
		}
	}

	cancel_ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_, _, _ = procCancelIoEx.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
		return err
	}
	defer windows.CloseHandle(cancel_ev)

	stop_watch := make(chan struct{})
	defer close(stop_watch)
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(cancel_ev)
		case <-stop_watch:
		}
	}()

	wait_ms := uint32(timeout.Milliseconds())
	if wait_ms == 0 {
		wait_ms = uint32(winDefaultConnectTimeout.Milliseconds())
	}
	wait_res, wait_err := windows.WaitForMultipleObjects([]windows.Handle{ev, cancel_ev}, false, wait_ms)
	if wait_res == windows.WAIT_OBJECT_0 {
		var transferred uint32
		if ov_err := windows.GetOverlappedResult(pipe, &ov, &transferred, false); ov_err != nil {
			return ov_err
		}
		return nil
	}
	_, _, _ = procCancelIoEx.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
	if wait_res == windows.WAIT_OBJECT_0+1 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	if wait_res == uint32(windows.WAIT_TIMEOUT) {
		return errors.New("timed out waiting for spell input helper pipe connection")
	}
	if wait_err != nil {
		return wait_err
	}
	return errors.New("WaitForMultipleObjects failed while waiting for spell input helper")
}

// OverlappedPipeConn 将异步 Windows 命名管道句柄包装为可随时 Close 中断阻塞 I/O 的 io.ReadWriteCloser。
type OverlappedPipeConn struct {
	mu     sync.Mutex
	handle windows.Handle
	closed bool
	ioWG   sync.WaitGroup
}

// NewOverlappedPipeConn 包装异步命名管道句柄。
func NewOverlappedPipeConn(h windows.Handle) *OverlappedPipeConn {
	return &OverlappedPipeConn{handle: h}
}

func (c *OverlappedPipeConn) acquireHandle() (windows.Handle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.handle == windows.InvalidHandle || c.handle == 0 {
		return windows.InvalidHandle, os.ErrClosed
	}
	c.ioWG.Add(1)
	return c.handle, nil
}

func (c *OverlappedPipeConn) Read(p []byte) (int, error) {
	h, err := c.acquireHandle()
	if err != nil {
		return 0, err
	}
	defer c.ioWG.Done()

	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	// Overlapped 与 done 在堆上分配，并在内核完成异步 I/O 前保持 p、ov、done 存活。
	ov := new(windows.Overlapped)
	ov.HEvent = ev
	done := new(uint32)
	defer func() {
		runtime.KeepAlive(p)
		runtime.KeepAlive(ov)
		runtime.KeepAlive(done)
	}()

	read_err := windows.ReadFile(h, p, done, ov)
	if read_err == nil {
		return int(*done), nil
	}
	if errors.Is(read_err, windows.ERROR_IO_PENDING) {
		// 阻塞等待内核真正完成（包括 Close 触发 CancelIoEx 后的中止完成）再返回。
		if ov_err := windows.GetOverlappedResult(h, ov, done, true); ov_err != nil {
			if errors.Is(ov_err, windows.ERROR_BROKEN_PIPE) ||
				errors.Is(ov_err, windows.ERROR_PIPE_NOT_CONNECTED) ||
				errors.Is(ov_err, windows.ERROR_OPERATION_ABORTED) {
				return 0, os.ErrClosed
			}
			return 0, ov_err
		}
		return int(*done), nil
	}
	if errors.Is(read_err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(read_err, windows.ERROR_PIPE_NOT_CONNECTED) ||
		errors.Is(read_err, windows.ERROR_OPERATION_ABORTED) {
		return 0, os.ErrClosed
	}
	return 0, read_err
}

func (c *OverlappedPipeConn) Write(p []byte) (int, error) {
	h, err := c.acquireHandle()
	if err != nil {
		return 0, err
	}
	defer c.ioWG.Done()

	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	// Overlapped 与 done 在堆上分配，并在内核完成异步 I/O 前保持 p、ov、done 存活。
	ov := new(windows.Overlapped)
	ov.HEvent = ev
	done := new(uint32)
	defer func() {
		runtime.KeepAlive(p)
		runtime.KeepAlive(ov)
		runtime.KeepAlive(done)
	}()

	write_err := windows.WriteFile(h, p, done, ov)
	if write_err == nil {
		return int(*done), nil
	}
	if errors.Is(write_err, windows.ERROR_IO_PENDING) {
		// 阻塞等待内核真正完成（包括 Close 触发 CancelIoEx 后的中止完成）再返回。
		if ov_err := windows.GetOverlappedResult(h, ov, done, true); ov_err != nil {
			if errors.Is(ov_err, windows.ERROR_OPERATION_ABORTED) {
				return 0, os.ErrClosed
			}
			return 0, ov_err
		}
		return int(*done), nil
	}
	if errors.Is(write_err, windows.ERROR_OPERATION_ABORTED) {
		return 0, os.ErrClosed
	}
	return 0, write_err
}

func (c *OverlappedPipeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	h := c.handle
	c.handle = windows.InvalidHandle
	c.mu.Unlock()

	if h != windows.InvalidHandle && h != 0 {
		// 先取消在途异步 I/O，等所有 Read/Write 的 GetOverlappedResult 返回后再关闭句柄。
		// Read/Write 可能刚取到句柄、还没发起 I/O，单次取消会漏掉它，所以要反复取消直到全部返回。
		idle := make(chan struct{})
		go func() {
			c.ioWG.Wait()
			close(idle)
		}()
		for waiting := true; waiting; {
			_, _, _ = procCancelIoEx.Call(uintptr(h), 0)
			select {
			case <-idle:
				waiting = false
			case <-time.After(5 * time.Millisecond):
			}
		}
		return windows.CloseHandle(h)
	}
	return nil
}

// WriteCurrentUserRestrictedFile 使用仅允许当前用户访问的 ACL 写入会话文件。
func WriteCurrentUserRestrictedFile(target_path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target_path), 0700); err != nil {
		return err
	}
	sa, err := BuildCurrentUserPipeSecurityAttributes()
	if err != nil {
		return err
	}
	_ = os.Remove(target_path)
	path_ptr, err := windows.UTF16PtrFromString(target_path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(
		path_ptr,
		windows.GENERIC_WRITE,
		0,
		sa,
		windows.CREATE_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var written uint32
	if err := windows.WriteFile(h, data, &written, nil); err != nil {
		return err
	}
	if int(written) != len(data) {
		return errors.New("short write on spell input session file")
	}
	return nil
}

// QueryTaskXML 查询指定计划任务的 XML（不弹窗口）。
func QueryTaskXML(task_name string) (xml_text string, exists bool, err error) {
	cmd := exec.Command(SchtasksPath(), "/Query", "/TN", task_name, "/XML")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, run_err := cmd.Output()
	if run_err != nil {
		return "", false, nil
	}
	return DecodeTaskXMLBytes(out), true, nil
}

// EndTask 静默结束正在运行的本应用计划任务实例（忽略未运行等错误）。
func EndTask(ctx context.Context, task_name string) {
	if !strings.HasPrefix(task_name, TaskNamePrefix) {
		return
	}
	base_ctx := ctx
	if base_ctx == nil || base_ctx.Err() != nil {
		base_ctx = context.Background()
	}
	end_ctx, cancel := context.WithTimeout(base_ctx, 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(end_ctx, SchtasksPath(), "/End", "/TN", task_name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	_ = cmd.Run()
}

// RunTask 通过 schtasks /Run 启动已安装的计划任务（绝不触发 UAC）。
func RunTask(ctx context.Context, task_name string) error {
	if !strings.HasPrefix(task_name, TaskNamePrefix) {
		return errors.New("invalid spell input task name")
	}
	EndTask(ctx, task_name)
	cmd := exec.CommandContext(ctx, SchtasksPath(), "/Run", "/TN", task_name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}

// RunElevatedCommandWait 通过 ShellExecuteExW("runas") 提权执行命令并等待结束；
// 用户在 UAC 确认框点「否」（ERROR_CANCELLED=1223）时返回 cancelled=true, err=nil。
func RunElevatedCommandWait(ctx context.Context, exe_path string, args_str string, timeout time.Duration) (cancelled bool, exit_code uint32, err error) {
	verb_ptr, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return false, 0, err
	}
	file_ptr, err := windows.UTF16PtrFromString(exe_path)
	if err != nil {
		return false, 0, err
	}
	params_ptr, err := windows.UTF16PtrFromString(args_str)
	if err != nil {
		return false, 0, err
	}
	dir_ptr, err := windows.UTF16PtrFromString(filepath.Dir(exe_path))
	if err != nil {
		return false, 0, err
	}
	sei := winShellExecuteInfo{
		CbSize:       uint32(unsafe.Sizeof(winShellExecuteInfo{})),
		FMask:        winSeeMaskNoCloseProcess,
		LpVerb:       verb_ptr,
		LpFile:       file_ptr,
		LpParameters: params_ptr,
		LpDirectory:  dir_ptr,
		NShow:        windows.SW_HIDE,
	}
	r1, _, call_err := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r1 == 0 {
		if errno, ok := call_err.(syscall.Errno); ok && uint32(errno) == winErrorCancelled {
			return true, 0, nil
		}
		if call_err != nil {
			return false, 0, call_err
		}
		return false, 0, errors.New("ShellExecuteExW runas failed")
	}
	if sei.HProcess == 0 {
		return false, 0, errors.New("ShellExecuteExW returned empty process handle")
	}
	defer windows.CloseHandle(sei.HProcess)

	cancel_ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, 0, err
	}
	defer windows.CloseHandle(cancel_ev)

	stop_watch := make(chan struct{})
	defer close(stop_watch)
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(cancel_ev)
		case <-stop_watch:
		}
	}()

	wait_ms := uint32(timeout.Milliseconds())
	if wait_ms == 0 {
		wait_ms = uint32(winDefaultElevatedTimeout.Milliseconds())
	}
	wait_res, wait_err := windows.WaitForMultipleObjects([]windows.Handle{sei.HProcess, cancel_ev}, false, wait_ms)
	if wait_res == windows.WAIT_OBJECT_0 {
		var code uint32
		if code_err := windows.GetExitCodeProcess(sei.HProcess, &code); code_err != nil {
			return false, 0, code_err
		}
		return false, code, nil
	}
	if wait_res == windows.WAIT_OBJECT_0+1 {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		return false, 0, context.Canceled
	}
	if wait_res == uint32(windows.WAIT_TIMEOUT) {
		return false, 0, errors.New("elevated command timed out")
	}
	if wait_err != nil {
		return false, 0, wait_err
	}
	return false, 0, errors.New("WaitForMultipleObjects failed for elevated command")
}

// CopyFileAtomic 将源文件原子复制到目标路径。
func CopyFileAtomic(src_path, dst_path string) error {
	src, err := os.Open(src_path)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp_path := dst_path + ".tmp"
	_ = os.Remove(tmp_path)
	dst, err := os.OpenFile(tmp_path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	_, copy_err := io.Copy(dst, src)
	close_err := dst.Close()
	if copy_err != nil {
		_ = os.Remove(tmp_path)
		return copy_err
	}
	if close_err != nil {
		_ = os.Remove(tmp_path)
		return close_err
	}
	_ = os.Remove(dst_path)
	if err := os.Rename(tmp_path, dst_path); err != nil {
		_ = os.Remove(tmp_path)
		return err
	}
	return nil
}

// InstallHelperAndTask 在提权上下文中执行安装：
// 1. 创建 %ProgramFiles%\DeepLegends\SpellInputHelper\<ProtocolVersion> 并设置管理员只写受保护 DACL；
// 2. 原子复制助手二进制并设置只写 ACL；
// 3. 安全清理旧协议版本子目录中的已知文件（不跟随联接点、不递归删未知文件）；
// 4. 注册计划任务 DeepLegendsSpellInputHelper-<SID>（ExecutionTimeLimit=PT0S）。
func InstallHelperAndTask(source_exe string) error {
	src := strings.TrimSpace(source_exe)
	if src == "" {
		return errors.New("empty helper source path")
	}
	sid, err := QueryCurrentUserSID()
	if err != nil {
		return err
	}
	task_name, err := TaskNameForSID(sid)
	if err != nil {
		return err
	}
	pf, err := ProgramFilesDir()
	if err != nil {
		return err
	}
	helper_root, err := HelperRootDir(pf)
	if err != nil {
		return err
	}
	target_exe, err := HelperCopyPath(pf, ProtocolVersion)
	if err != nil {
		return err
	}
	version_dir := filepath.Dir(target_exe)

	if err := os.MkdirAll(version_dir, 0755); err != nil {
		return err
	}
	if err := SetAdminOnlyWritableACL(helper_root); err != nil {
		return err
	}
	if err := SetAdminOnlyWritableACL(version_dir); err != nil {
		return err
	}
	if err := CopyFileAtomic(src, target_exe); err != nil {
		return err
	}
	if err := SetAdminOnlyWritableACL(target_exe); err != nil {
		return err
	}

	// 清理旧协议版本子目录中本程序已知文件，仅删除空目录，绝不跟随联接点或误删未知文件。
	cur_ver := strconv.Itoa(ProtocolVersion)
	if entries, read_err := os.ReadDir(helper_root); read_err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if name == cur_ver || !isAllASCIIUint(name) {
				continue
			}
			old_dir := filepath.Join(helper_root, name)
			if reparse, rerr := IsReparsePoint(old_dir); rerr != nil || reparse {
				continue
			}
			for _, known := range KnownHelperFilenames() {
				fp := filepath.Join(old_dir, known)
				if reparse, rerr := IsReparsePoint(fp); rerr == nil && !reparse {
					_ = os.Remove(fp)
				}
			}
			_ = os.Remove(old_dir)
		}
	}

	xml_bytes, _, err := BuildTaskXML(sid, target_exe)
	if err != nil {
		return err
	}
	tmp_xml, err := os.CreateTemp("", "dl-si-task-*.xml")
	if err != nil {
		return err
	}
	tmp_path := tmp_xml.Name()
	defer os.Remove(tmp_path)
	if _, err := tmp_xml.Write(xml_bytes); err != nil {
		_ = tmp_xml.Close()
		return err
	}
	if err := tmp_xml.Close(); err != nil {
		return err
	}

	cmd := exec.Command(SchtasksPath(), "/Create", "/F", "/TN", task_name, "/XML", tmp_path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("schtasks /Create failed: %w", err)
	}
	return nil
}

// UninstallHelperAndTask 在提权上下文中只删除当前用户的计划任务与管理员副本目录中已知文件。
func UninstallHelperAndTask() error {
	if sid, err := QueryCurrentUserSID(); err == nil {
		if task_name, name_err := TaskNameForSID(sid); name_err == nil {
			EndTask(context.Background(), task_name)
			cmd := exec.Command(SchtasksPath(), "/Delete", "/F", "/TN", task_name)
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			_ = cmd.Run()
		}
	}
	if pf, err := ProgramFilesDir(); err == nil {
		if helper_root, root_err := HelperRootDir(pf); root_err == nil {
			_ = SafeRemoveHelperRoot(helper_root, IsReparsePoint)
		}
	}
	return nil
}

// NeedsUninstall 非提权检查当前用户的计划任务或管理员副本目录是否存在。
func NeedsUninstall() bool {
	if sid, err := QueryCurrentUserSID(); err == nil {
		if task_name, name_err := TaskNameForSID(sid); name_err == nil {
			if _, exists, qerr := QueryTaskXML(task_name); qerr == nil && exists {
				return true
			}
		}
	}
	if pf, err := ProgramFilesDir(); err == nil {
		if helper_root, root_err := HelperRootDir(pf); root_err == nil {
			if _, serr := os.Lstat(helper_root); serr == nil {
				return true
			}
		}
	}
	return false
}
