//go:build windows

package main

import (
	"bytes"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func Test_QuickLogin_windows_input_struct_sizes_dpapi_and_image_filter(t *testing.T) {
	if unsafe.Sizeof(win_input_mouse{}) != unsafe.Sizeof(win_input_keybd{}) {
		t.Fatalf("Win32 INPUT 尺寸不一致: mouse=%d keybd=%d", unsafe.Sizeof(win_input_mouse{}), unsafe.Sizeof(win_input_keybd{}))
	}
	if unsafe.Sizeof(win_point{}) != 8 {
		t.Fatalf("Win32 POINT 尺寸异常: got=%d want=8", unsafe.Sizeof(win_point{}))
	}
	if unsafe.Sizeof(win_rect{}) != 16 {
		t.Fatalf("Win32 RECT 尺寸异常: got=%d want=16", unsafe.Sizeof(win_rect{}))
	}
	want_gui_size := uintptr(24) + 6*unsafe.Sizeof(uintptr(0))
	if unsafe.Sizeof(win_gui_thread_info{}) != want_gui_size {
		t.Fatalf("Win32 GUITHREADINFO 尺寸异常: got=%d want=%d", unsafe.Sizeof(win_gui_thread_info{}), want_gui_size)
	}
	// 空路径不得匹配，精确路径与 TCLS/Launcher 路径匹配
	known := map[string]bool{`d:\custom\client.exe`: true}
	if is_tcls_client_image("", known) || is_tcls_client_image(".", known) {
		t.Fatal("空路径不得一律视为 TCLS 客户端")
	}
	if !is_tcls_client_image(`d:\custom\client.exe`, known) || !is_tcls_client_image(`c:\wegameapps\英雄联盟\tcls\client.exe`, nil) {
		t.Fatal("精确路径或 TCLS 路径未正确命中")
	}
	if is_tcls_client_image(`c:\otherapp\client.exe`, known) {
		t.Fatal("无关路径的 Client.exe 不应命中")
	}

	plain := []byte(`{"v":1,"a":"100008899","p":"FakeWinPwd!2026"}`)
	cipher, err := protect_quick_login_secret(plain)
	if err != nil {
		t.Fatalf("DPAPI 加密失败: %v", err)
	}
	if bytes.Contains(cipher, []byte("FakeWinPwd!2026")) {
		t.Fatal("DPAPI 密文包含明文")
	}
	// 与 Riot Key 无附加熵的 DPAPI 做域分离校验：不得互相解密
	if _, cross_err := unprotectRiotUserKey(cipher); cross_err == nil {
		t.Fatal("快捷登录 DPAPI 密文不应被无附加熵的 Riot Key 通道解密")
	}
	got, err := unprotect_quick_login_secret(cipher)
	if err != nil {
		t.Fatalf("DPAPI 解密失败: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("DPAPI 解密结果与原文不一致")
	}
	clear(got)
}

func Test_QuickLogin_windows_named_pipe_acl_and_pid_check(t *testing.T) {
	sa, err := build_current_user_pipe_security_attributes()
	if err != nil || sa == nil || sa.SecurityDescriptor == nil {
		t.Fatalf("构造当前用户管道安全属性失败: %v", err)
	}
	pipe_name, err := generate_quick_login_pipe_name()
	if err != nil {
		t.Fatalf("生成管道名失败: %v", err)
	}
	server_handle, err := create_quick_login_named_pipe(pipe_name)
	if err != nil {
		t.Fatalf("创建命名管道失败: %v", err)
	}
	defer windows.CloseHandle(server_handle)

	// 校验客户端与服务端 PID 均可正确查询且等于当前测试进程 PID
	full_path, _ := windows.UTF16PtrFromString(`\\.\pipe\` + pipe_name)
	client_handle, err := windows.CreateFile(
		full_path,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		t.Fatalf("连接命名管道失败: %v", err)
	}
	defer windows.CloseHandle(client_handle)

	self_pid := uint32(os.Getpid())
	client_pid, err := get_named_pipe_client_pid(server_handle)
	if err != nil || validate_pipe_peer_pid(client_pid, self_pid) != nil {
		t.Fatalf("服务端校验客户端 PID 失败: pid=%d self=%d err=%v", client_pid, self_pid, err)
	}
	server_pid, err := get_named_pipe_server_pid(client_handle)
	if err != nil || validate_pipe_peer_pid(server_pid, self_pid) != nil {
		t.Fatalf("客户端校验服务端 PID 失败: pid=%d self=%d err=%v", server_pid, self_pid, err)
	}
}
