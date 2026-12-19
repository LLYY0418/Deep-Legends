//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ql_see_mask_nocloseprocess     uint32 = 0x00000040
	ql_error_cancelled             uint32 = 1223
	ql_pipe_buf_size               uint32 = 65536
	ql_pipe_reject_remote_clients  uint32 = 0x00000008
	ql_task_connect_timeout               = 15 * time.Second
	ql_schtasks_elevated_timeout          = 30 * time.Second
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
	pipe_mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | ql_pipe_reject_remote_clients)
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

// run_elevated_helper 优先通过当前用户的最高权限计划任务免重复 UAC 启动助手；
// 若计划任务不存在/路径变更则仅弹一次 UAC 重新注册，任务失败则自动退回 runas 方案。
func (p *windows_quick_login_platform) run_elevated_helper(
	ctx context.Context,
	run_id uint64,
	target_server quick_login_server,
	secret *quick_login_secret_bytes,
	timeouts quick_login_timeouts,
	reporter quick_login_stage_reporter,
) (bool, quick_login_status, error) {
	backend := &windows_quick_login_task_backend{}
	_, cancelled, final_status, err := run_helper_with_task_fallback(
		ctx,
		backend,
		func(task_ctx context.Context, task_name string) (quick_login_status, error) {
			return p.run_elevated_helper_via_task(task_ctx, backend, task_name, run_id, target_server, secret, timeouts, reporter)
		},
		func(runas_ctx context.Context) (bool, quick_login_status, error) {
			return p.run_elevated_helper_via_runas(runas_ctx, run_id, target_server, secret, timeouts, reporter)
		},
	)
	return cancelled, final_status, err
}

// run_elevated_helper_via_task 经计划任务启动提权助手：创建管道 → 写当前用户 ACL 会话文件 → schtasks /run → 等待连接并校验对端 PID。
func (p *windows_quick_login_platform) run_elevated_helper_via_task(
	ctx context.Context,
	backend *windows_quick_login_task_backend,
	task_name string,
	run_id uint64,
	target_server quick_login_server,
	secret *quick_login_secret_bytes,
	timeouts quick_login_timeouts,
	reporter quick_login_stage_reporter,
) (quick_login_status, error) {
	pipe_name, err := generate_quick_login_pipe_name()
	if err != nil {
		return quick_login_status{}, err
	}
	pipe_handle, err := create_quick_login_named_pipe(pipe_name)
	if err != nil {
		return quick_login_status{}, err
	}

	parent_pid := uint32(os.Getpid())
	session_path, err := quick_login_helper_session_path(os.Getenv("LOCALAPPDATA"))
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, err
	}
	session_bytes, err := encode_helper_session_file(pipe_name, parent_pid, time.Now())
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, err
	}
	if err := write_current_user_restricted_file(session_path, session_bytes); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, err
	}
	defer os.Remove(session_path)

	if err := backend.run_task(ctx, task_name); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, err
	}

	if err := wait_named_pipe_client_connected(ctx, pipe_handle, 0, ql_task_connect_timeout); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, err
	}

	client_pid, pid_err := get_named_pipe_client_pid(pipe_handle)
	if pid_err != nil || client_pid == 0 || client_pid == parent_pid {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, errors.New("invalid helper client pid for scheduled task")
	}
	// 若能读取对端进程路径，额外确认其与自身 exe 为同一路径（未提权父进程读取高权限子进程路径被拒时，依赖子进程侧双向路径校验）。
	if self_exe, exe_err := os.Executable(); exe_err == nil {
		if client_exe := strings.TrimSpace(windowsProcessImagePath(client_pid)); client_exe != "" && !same_executable_path(client_exe, self_exe) {
			_ = windows.CloseHandle(pipe_handle)
			return quick_login_status{}, errors.New("scheduled task client executable mismatch")
		}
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
		ql_helper_launch_task,
	)
	return final_status, sess_err
}

// run_elevated_helper_via_runas 通过 ShellExecuteExW("runas") 启动提权助手（计划任务不可用时的回退路径）。
func (p *windows_quick_login_platform) run_elevated_helper_via_runas(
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
		ql_helper_launch_runas,
	)
	return false, final_status, sess_err
}

// run_quick_login_helper_task_process 为计划任务启动的提权助手入口：
// 读取并立即删除一次性会话文件，校验时效≤30s、服务端 PID 与父进程映像路径一致后运行状态机。
func run_quick_login_helper_task_process() int {
	session_path, err := quick_login_helper_session_path(os.Getenv("LOCALAPPDATA"))
	if err != nil {
		return 2
	}
	sess, err := read_and_consume_helper_session_file(session_path, time.Now())
	if err != nil {
		return 2
	}
	return run_quick_login_helper_process_verified(sess.PipeName, sess.ParentPID, true)
}

// run_quick_login_helper_process 为 runas 提权助手进程主入口。
func run_quick_login_helper_process(pipe_short_name string, expected_parent_pid uint32) int {
	return run_quick_login_helper_process_verified(pipe_short_name, expected_parent_pid, true)
}

func run_quick_login_helper_process_verified(pipe_short_name string, expected_parent_pid uint32, verify_parent_exe bool) int {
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
	if verify_parent_exe {
		self_exe, exe_err := os.Executable()
		parent_exe := strings.TrimSpace(windowsProcessImagePath(server_pid))
		if exe_err != nil || parent_exe == "" || !same_executable_path(parent_exe, self_exe) {
			_ = windows.CloseHandle(pipe_handle)
			return 4
		}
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

// write_current_user_restricted_file 使用仅允许当前用户访问的 SECURITY_ATTRIBUTES 原子写入会话文件。
func write_current_user_restricted_file(target_path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target_path), 0700); err != nil {
		return err
	}
	sa, err := build_current_user_pipe_security_attributes()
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
		return errors.New("short write on helper session file")
	}
	return nil
}

// windows_quick_login_task_backend 实现基于 schtasks.exe 的 Windows 计划任务管理。
type windows_quick_login_task_backend struct{}

func (b *windows_quick_login_task_backend) current_user_sid() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

func (b *windows_quick_login_task_backend) current_executable_path() (string, error) {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "", errors.New("cannot resolve current executable path")
	}
	return filepath.Clean(exe), nil
}

func windows_schtasks_path() string {
	if sys_dir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sys_dir) != "" {
		return filepath.Join(sys_dir, "schtasks.exe")
	}
	return "schtasks.exe"
}

func (b *windows_quick_login_task_backend) query_task_xml(task_name string) (string, bool, error) {
	cmd := exec.Command(windows_schtasks_path(), "/Query", "/TN", task_name, "/XML")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		return "", false, nil
	}
	return decode_task_xml_bytes(out), true, nil
}

func run_elevated_command_wait(ctx context.Context, exe_path string, args_str string, timeout time.Duration) (cancelled bool, exit_code uint32, err error) {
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
			return true, 0, nil
		}
		if call_err != nil {
			return false, 0, call_err
		}
		return false, 0, errors.New("ShellExecuteExW runas failed")
	}
	if sei.h_process == 0 {
		return false, 0, errors.New("ShellExecuteExW returned empty process handle")
	}
	defer windows.CloseHandle(sei.h_process)

	cancel_ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, 0, err
	}
	defer windows.CloseHandle(cancel_ev)
	stop_watch := make(chan struct{})
	defer close(stop_watch)
	go func() {
		defer recoverPanic("quick_login_task.wait_elevated_cancel")
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(cancel_ev)
		case <-stop_watch:
		}
	}()

	wait_ms := uint32(timeout.Milliseconds())
	if wait_ms == 0 {
		wait_ms = uint32(ql_schtasks_elevated_timeout.Milliseconds())
	}
	wait_res, wait_err := windows.WaitForMultipleObjects([]windows.Handle{sei.h_process, cancel_ev}, false, wait_ms)
	if wait_res == windows.WAIT_OBJECT_0 {
		var code uint32
		if code_err := windows.GetExitCodeProcess(sei.h_process, &code); code_err != nil {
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
		return false, 0, errors.New("elevated schtasks command timed out")
	}
	if wait_err != nil {
		return false, 0, wait_err
	}
	return false, 0, errors.New("WaitForMultipleObjects failed for schtasks")
}

func (b *windows_quick_login_task_backend) register_task_elevated(ctx context.Context, task_name string, xml_utf16_le []byte) (bool, error) {
	tmp_file, err := os.CreateTemp("", "dl-ql-task-*.xml")
	if err != nil {
		return false, err
	}
	tmp_path := tmp_file.Name()
	defer os.Remove(tmp_path)
	if _, err := tmp_file.Write(xml_utf16_le); err != nil {
		_ = tmp_file.Close()
		return false, err
	}
	if err := tmp_file.Close(); err != nil {
		return false, err
	}

	args_str := fmt.Sprintf(`/Create /F /TN %s /XML %s`, windows.EscapeArg(task_name), windows.EscapeArg(tmp_path))
	// 若当前进程已提权，直接执行 schtasks，不再弹 UAC。
	if self_elev, ok := query_current_process_elevated(); ok && self_elev {
		cmd := exec.CommandContext(ctx, windows_schtasks_path(), "/Create", "/F", "/TN", task_name, "/XML", tmp_path)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		return false, cmd.Run()
	}
	cancelled, code, run_err := run_elevated_command_wait(ctx, windows_schtasks_path(), args_str, ql_schtasks_elevated_timeout)
	if cancelled {
		return true, nil
	}
	if run_err != nil {
		return false, run_err
	}
	if code != 0 {
		return false, fmt.Errorf("schtasks create exited with code %d", code)
	}
	return false, nil
}

func (b *windows_quick_login_task_backend) run_task(ctx context.Context, task_name string) error {
	cmd := exec.CommandContext(ctx, windows_schtasks_path(), "/Run", "/TN", task_name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}

func (b *windows_quick_login_task_backend) delete_task(ctx context.Context, task_name string) (bool, error) {
	cmd := exec.CommandContext(ctx, windows_schtasks_path(), "/Delete", "/F", "/TN", task_name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err == nil {
		return false, nil
	}
	if self_elev, ok := query_current_process_elevated(); ok && self_elev {
		return false, errors.New("schtasks delete failed while elevated")
	}
	args_str := fmt.Sprintf(`/Delete /F /TN %s`, windows.EscapeArg(task_name))
	cancelled, code, run_err := run_elevated_command_wait(ctx, windows_schtasks_path(), args_str, ql_schtasks_elevated_timeout)
	if cancelled {
		return true, nil
	}
	if run_err != nil {
		return false, run_err
	}
	if code != 0 {
		return false, fmt.Errorf("schtasks delete exited with code %d", code)
	}
	return false, nil
}

var ql_task_op_mu sync.Mutex

// ensure_native_quick_login_helper_task 在首次开启快捷登录时尝试注册计划任务（仅弹一次 UAC，拒绝则静默）。
func ensure_native_quick_login_helper_task(ctx context.Context) (bool, error) {
	ql_task_op_mu.Lock()
	defer ql_task_op_mu.Unlock()
	_, _, cancelled, err := ensure_quick_login_helper_task(ctx, &windows_quick_login_task_backend{})
	return cancelled, err
}

// delete_native_quick_login_helper_task 在关闭快捷登录或清除凭据时删除计划任务（拒绝则静默）。
func delete_native_quick_login_helper_task(ctx context.Context) (bool, error) {
	ql_task_op_mu.Lock()
	defer ql_task_op_mu.Unlock()
	return delete_quick_login_helper_task(ctx, &windows_quick_login_task_backend{})
}
