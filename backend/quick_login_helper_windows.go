//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ql_see_mask_nocloseprocess uint32 = 0x00000040
	ql_error_cancelled         uint32 = 1223
	ql_pipe_buf_size           uint32 = 65536
)

var (
	ql_shell32                   = windows.NewLazySystemDLL("shell32.dll")
	ql_proc_shell_execute_ex     = ql_shell32.NewProc("ShellExecuteExW")
	ql_proc_get_pipe_client_pid  = ql_kernel32.NewProc("GetNamedPipeClientProcessId")
	ql_proc_get_pipe_server_pid  = ql_kernel32.NewProc("GetNamedPipeServerProcessId")
	ql_proc_cancel_io_ex         = ql_kernel32.NewProc("CancelIoEx")
	ql_proc_connect_named_pipe   = ql_kernel32.NewProc("ConnectNamedPipe")
	ql_proc_create_named_pipe    = ql_kernel32.NewProc("CreateNamedPipeW")
)

// win_shell_execute_info 对应 Win32 SHELLEXECUTEINFOW 结构布局。
type win_shell_execute_info struct {
	cb_size        uint32
	f_mask         uint32
	hwnd           uintptr
	lp_verb        *uint16
	lp_file        *uint16
	lp_parameters  *uint16
	lp_directory   *uint16
	n_show         int32
	h_inst_app     uintptr
	lp_id_list     uintptr
	lp_class       *uint16
	hkey_class     uintptr
	dw_hot_key     uint32
	h_icon_monitor uintptr
	h_process      windows.Handle
}

// build_current_user_pipe_security_attributes 构造仅允许当前用户完全访问的命名管道安全属性。
func build_current_user_pipe_security_attributes() (*windows.SecurityAttributes, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid_str := user.User.Sid.String()
	if sid_str == "" {
		return nil, errors.New("empty current user sid")
	}
	// 受保护 DACL，仅允许当前用户 SID 拥有 GENERIC_ALL 权限。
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

// create_quick_login_named_pipe 创建仅允许当前用户访问的单实例异步命名管道服务端句柄。
func create_quick_login_named_pipe(pipe_short_name string) (windows.Handle, error) {
	if !validate_quick_login_pipe_name(pipe_short_name) {
		return windows.InvalidHandle, errors.New("invalid quick login pipe name")
	}
	sa, err := build_current_user_pipe_security_attributes()
	if err != nil {
		return windows.InvalidHandle, err
	}
	full_path := `\\.\pipe\` + pipe_short_name
	path_ptr, err := windows.UTF16PtrFromString(full_path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	open_mode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED | windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	pipe_mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT)
	r1, _, call_err := ql_proc_create_named_pipe.Call(
		uintptr(unsafe.Pointer(path_ptr)),
		uintptr(open_mode),
		uintptr(pipe_mode),
		1,
		uintptr(ql_pipe_buf_size),
		uintptr(ql_pipe_buf_size),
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

// get_named_pipe_client_pid 查询连接到命名管道服务端的客户端进程 PID。
func get_named_pipe_client_pid(pipe windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, err := ql_proc_get_pipe_client_pid.Call(uintptr(pipe), uintptr(unsafe.Pointer(&pid)))
	if r1 == 0 {
		return 0, err
	}
	return pid, nil
}

// get_named_pipe_server_pid 查询命名管道客户端所连接的服务端进程 PID。
func get_named_pipe_server_pid(pipe windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, err := ql_proc_get_pipe_server_pid.Call(uintptr(pipe), uintptr(unsafe.Pointer(&pid)))
	if r1 == 0 {
		return 0, err
	}
	return pid, nil
}

// launch_elevated_helper_process 通过 ShellExecuteExW("runas") 启动本程序的提权助手模式，
// 仅传递管道短名与父进程 PID，绝不在命令行中传递任何账号或密码。
func launch_elevated_helper_process(pipe_short_name string, parent_pid uint32) (windows.Handle, uint32, bool, error) {
	exe_path, err := os.Executable()
	if err != nil || strings.TrimSpace(exe_path) == "" {
		return 0, 0, false, errors.New("cannot resolve current executable path")
	}
	verb_ptr, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return 0, 0, false, err
	}
	file_ptr, err := windows.UTF16PtrFromString(exe_path)
	if err != nil {
		return 0, 0, false, err
	}
	args_str := fmt.Sprintf("--quick-login-helper=%s --quick-login-helper-parent-pid=%d", pipe_short_name, parent_pid)
	params_ptr, err := windows.UTF16PtrFromString(args_str)
	if err != nil {
		return 0, 0, false, err
	}
	dir_ptr, err := windows.UTF16PtrFromString(filepath.Dir(exe_path))
	if err != nil {
		return 0, 0, false, err
	}

	sei := win_shell_execute_info{
		cb_size:       uint32(unsafe.Sizeof(win_shell_execute_info{})),
		f_mask:        ql_see_mask_nocloseprocess,
		lp_verb:       verb_ptr,
		lp_file:       file_ptr,
		lp_parameters: params_ptr,
		lp_directory:  dir_ptr,
		n_show:        windows.SW_HIDE,
	}
	r1, _, call_err := ql_proc_shell_execute_ex.Call(uintptr(unsafe.Pointer(&sei)))
	if r1 == 0 {
		if errno, ok := call_err.(syscall.Errno); ok && uint32(errno) == ql_error_cancelled {
			return 0, 0, true, nil
		}
		if call_err != nil {
			return 0, 0, false, call_err
		}
		return 0, 0, false, errors.New("ShellExecuteExW runas failed")
	}
	if sei.h_process == 0 {
		return 0, 0, false, errors.New("ShellExecuteExW returned empty process handle")
	}
	helper_pid, pid_err := windows.GetProcessId(sei.h_process)
	if pid_err != nil || helper_pid == 0 {
		_ = windows.CloseHandle(sei.h_process)
		return 0, 0, false, errors.New("GetProcessId for helper failed")
	}
	return sei.h_process, helper_pid, false, nil
}

// wait_named_pipe_client_connected 使用异步重叠 I/O 等待提权助手连入管道，
// 同时响应 ctx 取消、助手进程提前退出和超时。
func wait_named_pipe_client_connected(ctx context.Context, pipe windows.Handle, helper_proc windows.Handle, timeout time.Duration) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)

	ov := windows.Overlapped{HEvent: ev}
	r1, _, call_err := ql_proc_connect_named_pipe.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
	if r1 == 0 {
		errno, _ := call_err.(syscall.Errno)
		switch errno {
		case windows.ERROR_PIPE_CONNECTED:
			return nil
		case windows.ERROR_IO_PENDING:
			// 正常异步等待
		default:
			return call_err
		}
	}

	cancel_ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_, _, _ = ql_proc_cancel_io_ex.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
		return err
	}
	defer windows.CloseHandle(cancel_ev)

	stop_watch := make(chan struct{})
	defer close(stop_watch)
	go func() {
		defer recoverPanic("quick_login_helper.wait_connect_cancel")
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(cancel_ev)
		case <-stop_watch:
		}
	}()

	handles := []windows.Handle{ev, cancel_ev}
	if helper_proc != 0 {
		handles = append(handles, helper_proc)
	}
	wait_ms := uint32(timeout.Milliseconds())
	if wait_ms == 0 {
		wait_ms = uint32(ql_helper_connect_timeout.Milliseconds())
	}
	wait_res, wait_err := windows.WaitForMultipleObjects(handles, false, wait_ms)
	if wait_res == windows.WAIT_OBJECT_0 {
		var transferred uint32
		if ov_err := windows.GetOverlappedResult(pipe, &ov, &transferred, false); ov_err != nil {
			return ov_err
		}
		return nil
	}
	_, _, _ = ql_proc_cancel_io_ex.Call(uintptr(pipe), uintptr(unsafe.Pointer(&ov)))
	if wait_res == windows.WAIT_OBJECT_0+1 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	if len(handles) > 2 && wait_res == windows.WAIT_OBJECT_0+2 {
		return errors.New("elevated helper exited before connecting")
	}
	if wait_res == uint32(windows.WAIT_TIMEOUT) {
		return errors.New("timed out waiting for elevated helper pipe connection")
	}
	if wait_err != nil {
		return wait_err
	}
	return errors.New("WaitForMultipleObjects failed while waiting for helper")
}

// win_overlapped_pipe_conn 将异步 Windows 命名管道句柄包装为支持随时 Close 中断的 io.ReadWriteCloser。
type win_overlapped_pipe_conn struct {
	mu     sync.Mutex
	handle windows.Handle
	closed bool
}

func new_win_overlapped_pipe_conn(h windows.Handle) *win_overlapped_pipe_conn {
	return &win_overlapped_pipe_conn{handle: h}
}

func (c *win_overlapped_pipe_conn) current_handle() (windows.Handle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.handle == windows.InvalidHandle || c.handle == 0 {
		return windows.InvalidHandle, os.ErrClosed
	}
	return c.handle, nil
}

func (c *win_overlapped_pipe_conn) Read(p []byte) (int, error) {
	h, err := c.current_handle()
	if err != nil {
		return 0, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	ov := windows.Overlapped{HEvent: ev}
	var done uint32
	read_err := windows.ReadFile(h, p, &done, &ov)
	if read_err == nil {
		return int(done), nil
	}
	if errors.Is(read_err, windows.ERROR_IO_PENDING) {
		if ov_err := windows.GetOverlappedResult(h, &ov, &done, true); ov_err != nil {
			if errors.Is(ov_err, windows.ERROR_BROKEN_PIPE) || errors.Is(ov_err, windows.ERROR_PIPE_NOT_CONNECTED) {
				return 0, os.ErrClosed
			}
			return 0, ov_err
		}
		return int(done), nil
	}
	if errors.Is(read_err, windows.ERROR_BROKEN_PIPE) || errors.Is(read_err, windows.ERROR_PIPE_NOT_CONNECTED) {
		return 0, os.ErrClosed
	}
	return 0, read_err
}

func (c *win_overlapped_pipe_conn) Write(p []byte) (int, error) {
	h, err := c.current_handle()
	if err != nil {
		return 0, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	ov := windows.Overlapped{HEvent: ev}
	var done uint32
	write_err := windows.WriteFile(h, p, &done, &ov)
	if write_err == nil {
		return int(done), nil
	}
	if errors.Is(write_err, windows.ERROR_IO_PENDING) {
		if ov_err := windows.GetOverlappedResult(h, &ov, &done, true); ov_err != nil {
			return 0, ov_err
		}
		return int(done), nil
	}
	return 0, write_err
}

func (c *win_overlapped_pipe_conn) Close() error {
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
		_, _, _ = ql_proc_cancel_io_ex.Call(uintptr(h), 0)
		return windows.CloseHandle(h)
	}
	return nil
}

// can_run_elevated_helper 表明 Windows 平台支持启动提权助手进程。
func (p *windows_quick_login_platform) can_run_elevated_helper() bool {
	return true
}

// run_elevated_helper 在主程序中创建仅当前用户可访问的命名管道、拉起提权助手、
// 校验对端 PID，随后通过管道收发凭据、阶段与诊断事件。
func (p *windows_quick_login_platform) run_elevated_helper(
	ctx context.Context,
	run_id uint64,
	target_server quick_login_server,
	secret *quick_login_secret_bytes,
	timeouts quick_login_timeouts,
	reporter quick_login_stage_reporter,
) (bool, quick_login_status, error) {
	pipe_name, err := generate_quick_login_pipe_name()
	if err != nil {
		return false, quick_login_status{}, err
	}
	pipe_handle, err := create_quick_login_named_pipe(pipe_name)
	if err != nil {
		return false, quick_login_status{}, err
	}

	parent_pid := uint32(os.Getpid())
	helper_proc, helper_pid, cancelled, launch_err := launch_elevated_helper_process(pipe_name, parent_pid)
	if cancelled {
		_ = windows.CloseHandle(pipe_handle)
		return true, quick_login_status{}, nil
	}
	if launch_err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return false, quick_login_status{}, launch_err
	}
	defer windows.CloseHandle(helper_proc)

	if err := wait_named_pipe_client_connected(ctx, pipe_handle, helper_proc, ql_helper_connect_timeout); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return false, quick_login_status{}, err
	}

	client_pid, pid_err := get_named_pipe_client_pid(pipe_handle)
	if pid_err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return false, quick_login_status{}, pid_err
	}
	if err := validate_pipe_peer_pid(client_pid, helper_pid); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return false, quick_login_status{}, err
	}

	conn := new_win_overlapped_pipe_conn(pipe_handle)
	final_status, _, sess_err := run_quick_login_parent_session(
		ctx,
		conn,
		run_id,
		target_server,
		secret,
		timeouts,
		reporter,
		p.notify_refresh,
	)
	return false, final_status, sess_err
}

// run_quick_login_helper_process 为 Windows 提权助手进程主入口：
// 校验管道名与父进程 PID，连接命名管道后校验服务端 PID，随后运行快捷登录状态机。
func run_quick_login_helper_process(pipe_short_name string, expected_parent_pid uint32) int {
	if !validate_quick_login_pipe_name(pipe_short_name) || expected_parent_pid == 0 {
		return 2
	}
	full_path := `\\.\pipe\` + pipe_short_name
	path_ptr, err := windows.UTF16PtrFromString(full_path)
	if err != nil {
		return 2
	}
	pipe_handle, err := windows.CreateFile(
		path_ptr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil || pipe_handle == windows.InvalidHandle {
		return 3
	}

	server_pid, pid_err := get_named_pipe_server_pid(pipe_handle)
	if pid_err != nil || validate_pipe_peer_pid(server_pid, expected_parent_pid) != nil {
		_ = windows.CloseHandle(pipe_handle)
		return 4
	}

	conn := new_win_overlapped_pipe_conn(pipe_handle)
	helper_app := &app{}
	err = run_quick_login_helper_session(context.Background(), conn, func() quick_login_platform {
		return new_native_quick_login_platform(helper_app)
	})
	if err != nil {
		return 5
	}
	return 0
}
