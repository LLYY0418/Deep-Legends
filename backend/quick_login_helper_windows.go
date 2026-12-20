//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	ql_see_mask_nocloseprocess    uint32 = 0x00000040
	ql_error_cancelled            uint32 = 1223
	ql_pipe_buf_size              uint32 = 65536
	ql_pipe_reject_remote_clients uint32 = 0x00000008
	ql_acl_size_information       uint32 = 2
	ql_access_allowed_ace_type    uint8  = 0
	ql_task_connect_timeout              = 6 * time.Second
	ql_schtasks_elevated_timeout         = 30 * time.Second
	ql_helper_exit_watchdog              = 2 * time.Second
)

var (
	ql_shell32                  = windows.NewLazySystemDLL("shell32.dll")
	ql_advapi32                 = windows.NewLazySystemDLL("advapi32.dll")
	ql_proc_shell_execute_ex    = ql_shell32.NewProc("ShellExecuteExW")
	ql_proc_get_pipe_client_pid = ql_kernel32.NewProc("GetNamedPipeClientProcessId")
	ql_proc_get_pipe_server_pid = ql_kernel32.NewProc("GetNamedPipeServerProcessId")
	ql_proc_cancel_io_ex        = ql_kernel32.NewProc("CancelIoEx")
	ql_proc_connect_named_pipe  = ql_kernel32.NewProc("ConnectNamedPipe")
	ql_proc_create_named_pipe   = ql_kernel32.NewProc("CreateNamedPipeW")
	ql_proc_get_acl_information = ql_advapi32.NewProc("GetAclInformation")
	ql_proc_get_ace             = ql_advapi32.NewProc("GetAce")
)

// win_acl_size_information 对应 Win32 ACL_SIZE_INFORMATION。
type win_acl_size_information struct {
	ace_count        uint32
	acl_bytes_in_use uint32
	acl_bytes_free   uint32
}

// win_access_allowed_ace_header 对应 Win32 ACCESS_ALLOWED_ACE 头部（SidStart 紧随 Mask）。
type win_access_allowed_ace_header struct {
	ace_type  uint8
	ace_flags uint8
	ace_size  uint16
	mask      uint32
	sid_start uint32
}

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
		func(fail_stage, fail_category string) {
			if reporter != nil {
				reporter.report_diag(map[string]any{
					"event":              "quick_login_task_fallback",
					"task_fail_stage":    fail_stage,
					"task_fail_category": fail_category,
					"helper_launch":      ql_helper_launch_runas,
				})
			}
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
		return quick_login_status{}, wrap_task_failure("create_pipe", err)
	}
	pipe_handle, err := create_quick_login_named_pipe(pipe_name)
	if err != nil {
		return quick_login_status{}, wrap_task_failure("create_pipe", err)
	}

	parent_pid := uint32(os.Getpid())
	session_path, err := quick_login_helper_session_path(os.Getenv("LOCALAPPDATA"))
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, wrap_task_failure("write_session", err)
	}
	session_bytes, err := encode_helper_session_file(pipe_name, parent_pid, time.Now())
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, wrap_task_failure("write_session", err)
	}
	if err := write_current_user_restricted_file(session_path, session_bytes); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, wrap_task_failure("write_session", err)
	}
	defer os.Remove(session_path)

	if err := backend.run_task(ctx, task_name); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return quick_login_status{}, wrap_task_failure("run_task", err)
	}

	if err := wait_named_pipe_client_connected(ctx, pipe_handle, 0, ql_task_connect_timeout); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		_ = os.Remove(session_path)
		backend.end_task(ctx, task_name)
		return quick_login_status{}, wrap_task_failure("connect_pipe", err)
	}

	client_pid, pid_err := get_named_pipe_client_pid(pipe_handle)
	if pid_err != nil || client_pid == 0 || client_pid == parent_pid {
		_ = windows.CloseHandle(pipe_handle)
		_ = os.Remove(session_path)
		backend.end_task(ctx, task_name)
		return quick_login_status{}, wrap_task_failure("verify_peer", errors.New("invalid helper client pid for scheduled task"))
	}
	// 校验客户端若可读出路径，必须位于管理员副本目录下（未提权父进程读取高权限子进程路径被拒时，由子进程侧强校验自身目录 ACL 与父进程身份）。
	if pf, pf_err := backend.program_files_dir(); pf_err == nil {
		if expected_copy, copy_err := quick_login_helper_copy_path(pf, quick_login_helper_protocol_version); copy_err == nil {
			if client_exe := strings.TrimSpace(windowsProcessImagePath(client_pid)); client_exe != "" && !same_executable_path(client_exe, expected_copy) {
				_ = windows.CloseHandle(pipe_handle)
				_ = os.Remove(session_path)
				backend.end_task(ctx, task_name)
				return quick_login_status{}, wrap_task_failure("verify_peer", errors.New("scheduled task client executable mismatch"))
			}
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
	if sess_err != nil {
		// 若 sess_err 已是 session_after_start（no_fallback=true），wrap_task_failure 原样保留，绝不回退 runas；
		// 若是握手/reject 阶段失败（尚未发出 start），先结束旧任务再允许回退 runas。
		wrapped := wrap_task_failure("handshake", sess_err)
		var tf *quick_login_task_failure
		if !errors.As(wrapped, &tf) || !tf.no_fallback {
			backend.end_task(ctx, task_name)
		}
		return final_status, wrapped
	}
	return final_status, nil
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
// 1. 读取并立即删除一次性会话文件，校验时效≤30s；
// 2. 连接命名管道并校验服务端 PID；
// 3. 校验自身所在目录 ACL 不允许非管理员写入，不通过则回报 helper_untrusted_location 并拒绝运行；
// 4. 校验父进程映像路径位于当前用户安装目录且父进程 SID 与助手为同一用户 SID；
// 5. 全部通过后发送 ready 接收凭据并运行状态机。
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
	return run_quick_login_helper_process_verified(pipe_short_name, expected_parent_pid, false)
}

func run_quick_login_helper_process_verified(pipe_short_name string, expected_parent_pid uint32, is_task_mode bool) int {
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

	self_exe, exe_err := os.Executable()
	if exe_err != nil || strings.TrimSpace(self_exe) == "" {
		_ = conn.Close()
		return 4
	}

	if is_task_mode {
		// 校验助手自身所在目录 ACL 不允许非管理员写入，否则回报 helper_untrusted_location 并拒绝运行。
		if !verify_helper_dir_admin_only_writable(filepath.Dir(self_exe)) {
			_ = reject_quick_login_helper_session(conn, ql_degrade_helper_untrusted_location)
			return 6
		}
		// 校验父进程映像路径位于当前用户安装目录且与助手为同一用户 SID。
		parent_exe := strings.TrimSpace(windowsProcessImagePath(server_pid))
		parent_sid, psid_err := query_process_user_sid(server_pid)
		self_sid, ssid_err := query_current_user_sid()
		if psid_err != nil || ssid_err != nil || !is_trusted_parent_executable(
			parent_exe,
			parent_sid,
			self_sid,
			os.Getenv("LOCALAPPDATA"),
			query_installed_app_dirs(),
		) {
			_ = reject_quick_login_helper_session(conn, "helper_untrusted_parent")
			return 4
		}
	} else {
		// runas 回退模式：父进程为当前用户启动的同一主程序 exe，且同一用户 SID。
		parent_exe := strings.TrimSpace(windowsProcessImagePath(server_pid))
		parent_sid, psid_err := query_process_user_sid(server_pid)
		self_sid, ssid_err := query_current_user_sid()
		if psid_err != nil || ssid_err != nil || !strings.EqualFold(parent_sid, self_sid) || !same_executable_path(parent_exe, self_exe) {
			_ = conn.Close()
			return 4
		}
	}

	// cancel、断管、父进程退出三条异常/中止路径共用 2 秒兜底退出定时器；
	// 正常完成路径由 run_quick_login_helper_session 先把 done 送达父进程后再正常返回，绝不被提前误杀。
	var watchdog_once sync.Once
	arm_abort_watchdog := func() {
		watchdog_once.Do(func() {
			time.AfterFunc(ql_helper_exit_watchdog, func() {
				os.Exit(0)
			})
		})
	}

	session_ctx, session_cancel := context.WithCancel(context.Background())
	defer session_cancel()
	if parent_proc, open_err := windows.OpenProcess(windows.SYNCHRONIZE, false, server_pid); open_err == nil {
		go func() {
			defer recoverPanic("quick_login_helper.watch_parent_exit")
			defer windows.CloseHandle(parent_proc)
			_, _ = windows.WaitForSingleObject(parent_proc, windows.INFINITE)
			session_cancel()
			_ = conn.Close()
			arm_abort_watchdog()
		}()
	}

	helper_app := &app{}
	err = run_quick_login_helper_session(session_ctx, conn, func() quick_login_platform {
		return new_helper_quick_login_platform(helper_app)
	}, arm_abort_watchdog)
	if err != nil {
		return 5
	}
	return 0
}

func query_current_user_sid() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// query_process_user_sid 查询指定 PID 进程所属的用户 SID。
func query_process_user_sid(pid uint32) (string, error) {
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

// query_installed_app_dirs 从当前用户注册表卸载项读取 Deep Legends 的安装目录列表。
func query_installed_app_dirs() []string {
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

// set_admin_only_writable_acl 显式设置受保护 DACL（不依赖继承）：
// SYSTEM 与 Administrators 完全控制，Users 仅只读执行。
func set_admin_only_writable_acl(target_path string) error {
	sddl := "D:P(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)(A;OICI;GXGR;;;BU)"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, defaulted, err := sd.DACL()
	if err != nil || dacl == nil {
		if err != nil {
			return err
		}
		return errors.New("empty DACL in admin security descriptor")
	}
	_ = defaulted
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

// verify_helper_dir_admin_only_writable 读取目录 DACL 并校验不允许任何非管理员 SID 写入。
func verify_helper_dir_admin_only_writable(dir_path string) bool {
	if strings.TrimSpace(dir_path) == "" {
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
	var info win_acl_size_information
	r1, _, _ := ql_proc_get_acl_information.Call(
		uintptr(unsafe.Pointer(dacl)),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
		uintptr(ql_acl_size_information),
	)
	if r1 == 0 || info.ace_count == 0 {
		return false
	}
	entries := make([]helper_acl_entry, 0, info.ace_count)
	for i := uint32(0); i < info.ace_count; i++ {
		var hdr *win_access_allowed_ace_header
		ok, _, _ := ql_proc_get_ace.Call(
			uintptr(unsafe.Pointer(dacl)),
			uintptr(i),
			uintptr(unsafe.Pointer(&hdr)),
		)
		if ok == 0 || hdr == nil {
			return false
		}
		if hdr.ace_type != ql_access_allowed_ace_type {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&hdr.sid_start))
		entries = append(entries, helper_acl_entry{
			trustee_sid: sid.String(),
			access_mask: hdr.mask,
			is_allow:    true,
		})
	}
	return is_helper_dir_dacl_trusted(entries)
}

// copy_file_atomic 将源文件原子复制到目标路径。
func copy_file_atomic(src_path, dst_path string) error {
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

// run_quick_login_helper_install_task_process 在一次 UAC 提权进程内完成：
// 创建 %ProgramFiles%\DeepLegends\QuickLoginHelper\<ver>、显式设置管理员只写 ACL、
// 复制 helper.exe、清理旧版本目录并注册计划任务。
func run_quick_login_helper_install_task_process(task_name, source_exe, xml_path string) int {
	if !strings.HasPrefix(task_name, ql_helper_task_name_prefix) || source_exe == "" || xml_path == "" {
		return 2
	}
	pf, err := windows_program_files_dir()
	if err != nil {
		return 3
	}
	helper_root, err := quick_login_helper_root_dir(pf)
	if err != nil {
		return 3
	}
	target_exe, err := quick_login_helper_copy_path(pf, quick_login_helper_protocol_version)
	if err != nil {
		return 3
	}
	version_dir := filepath.Dir(target_exe)
	if err := os.MkdirAll(version_dir, 0755); err != nil {
		return 4
	}
	if err := set_admin_only_writable_acl(helper_root); err != nil {
		return 5
	}
	if err := set_admin_only_writable_acl(version_dir); err != nil {
		return 5
	}
	if err := copy_file_atomic(source_exe, target_exe); err != nil {
		return 6
	}
	if err := set_admin_only_writable_acl(target_exe); err != nil {
		return 7
	}
	// 删除旧协议版本子目录，仅保留当前协议版本目录。
	cur_ver_name := strconv.Itoa(quick_login_helper_protocol_version)
	if entries, read_err := os.ReadDir(helper_root); read_err == nil {
		for _, entry := range entries {
			if entry.Name() != cur_ver_name {
				_ = os.RemoveAll(filepath.Join(helper_root, entry.Name()))
			}
		}
	}

	cmd := exec.Command(windows_schtasks_path(), "/Create", "/F", "/TN", task_name, "/XML", xml_path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		return 8
	}
	return 0
}

// run_quick_login_helper_uninstall_task_process 在一次 UAC 提权进程内删除计划任务与管理员副本目录。
func run_quick_login_helper_uninstall_task_process(task_name string) int {
	if strings.HasPrefix(task_name, ql_helper_task_name_prefix) {
		cmd := exec.Command(windows_schtasks_path(), "/Delete", "/F", "/TN", task_name)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		_ = cmd.Run()
	}
	if pf, err := windows_program_files_dir(); err == nil {
		if helper_root, root_err := quick_login_helper_root_dir(pf); root_err == nil {
			_ = os.RemoveAll(helper_root)
		}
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

// windows_quick_login_task_backend 实现基于管理员副本目录与 schtasks.exe 的 Windows 计划任务管理。
type windows_quick_login_task_backend struct{}

func windows_program_files_dir() (string, error) {
	if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); pf != "" {
		return filepath.Clean(pf), nil
	}
	return `C:\Program Files`, nil
}

func (b *windows_quick_login_task_backend) current_user_sid() (string, error) {
	return query_current_user_sid()
}

func (b *windows_quick_login_task_backend) current_executable_path() (string, error) {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "", errors.New("cannot resolve current executable path")
	}
	return filepath.Clean(exe), nil
}

func (b *windows_quick_login_task_backend) program_files_dir() (string, error) {
	return windows_program_files_dir()
}

func (b *windows_quick_login_task_backend) file_exists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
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

func (b *windows_quick_login_task_backend) install_helper_and_register_task(
	ctx context.Context,
	task_name, source_exe, _ string,
	xml_utf16_le []byte,
) (bool, error) {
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

	if self_elev, ok := query_current_process_elevated(); ok && self_elev {
		if code := run_quick_login_helper_install_task_process(task_name, source_exe, tmp_path); code != 0 {
			return false, fmt.Errorf("install helper task exited with code %d", code)
		}
		return false, nil
	}
	args_str := fmt.Sprintf(
		`--quick-login-helper-install-task --quick-login-helper-task-name=%s --quick-login-helper-source=%s --quick-login-helper-xml=%s`,
		windows.EscapeArg(task_name),
		windows.EscapeArg(source_exe),
		windows.EscapeArg(tmp_path),
	)
	cancelled, code, run_err := run_elevated_command_wait(ctx, source_exe, args_str, ql_schtasks_elevated_timeout)
	if cancelled {
		return true, nil
	}
	if run_err != nil {
		return false, run_err
	}
	if code != 0 {
		return false, fmt.Errorf("elevated helper task install exited with code %d", code)
	}
	return false, nil
}

// end_task 直接对本应用的计划任务执行 schtasks /End，不依赖任何本地化输出文本；
// 忽略「未在运行」等错误，限时 1.5 秒且不阻塞主流程。
func (b *windows_quick_login_task_backend) end_task(ctx context.Context, task_name string) {
	if !strings.HasPrefix(task_name, ql_helper_task_name_prefix) {
		return
	}
	base_ctx := ctx
	if base_ctx == nil || base_ctx.Err() != nil {
		base_ctx = context.Background()
	}
	end_ctx, end_cancel := context.WithTimeout(base_ctx, 1500*time.Millisecond)
	defer end_cancel()
	end_cmd := exec.CommandContext(end_ctx, windows_schtasks_path(), "/End", "/TN", task_name)
	end_cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := end_cmd.Run(); err == nil {
		_ = wait_quick_login_ctx_delay(base_ctx, 150*time.Millisecond)
	}
}

func (b *windows_quick_login_task_backend) run_task(ctx context.Context, task_name string) error {
	b.end_task(ctx, task_name)
	cmd := exec.CommandContext(ctx, windows_schtasks_path(), "/Run", "/TN", task_name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}

func (b *windows_quick_login_task_backend) delete_task_and_helper_dir(ctx context.Context, task_name, _ string) (bool, error) {
	if self_elev, ok := query_current_process_elevated(); ok && self_elev {
		_ = run_quick_login_helper_uninstall_task_process(task_name)
		return false, nil
	}
	self_exe, err := os.Executable()
	if err != nil || strings.TrimSpace(self_exe) == "" {
		return false, errors.New("cannot resolve executable for task uninstall")
	}
	args_str := fmt.Sprintf(
		`--quick-login-helper-uninstall-task --quick-login-helper-task-name=%s`,
		windows.EscapeArg(task_name),
	)
	cancelled, code, run_err := run_elevated_command_wait(ctx, self_exe, args_str, ql_schtasks_elevated_timeout)
	if cancelled {
		return true, nil
	}
	if run_err != nil {
		return false, run_err
	}
	if code != 0 {
		return false, fmt.Errorf("elevated helper task uninstall exited with code %d", code)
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
