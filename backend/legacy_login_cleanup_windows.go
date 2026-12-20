//go:build windows

package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const legacy_login_task_cmd_timeout = 5 * time.Second

// legacy_login_schtasks_path 返回系统目录下的 schtasks.exe 绝对路径。
func legacy_login_schtasks_path() string {
	if sys_dir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sys_dir) != "" {
		return filepath.Join(sys_dir, "schtasks.exe")
	}
	return "schtasks.exe"
}

// legacy_login_current_user_sid 查询当前进程所属用户的 SID。
func legacy_login_current_user_sid() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// legacy_login_run_schtasks 以隐藏窗口、不提权、带超时的方式执行 schtasks.exe。
func legacy_login_run_schtasks(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), legacy_login_task_cmd_timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, legacy_login_schtasks_path(), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	return cmd.Run()
}

// cleanup_legacy_login_task 在 Windows 上以非提权、隐藏窗口方式静默清理当前用户的旧版计划任务，
// 绝不触发 UAC 弹窗；任务不存在时不执行删除动作。
func cleanup_legacy_login_task() {
	cleanup_legacy_login_task_with(
		legacy_login_current_user_sid,
		func(task_name string) bool {
			return legacy_login_run_schtasks("/Query", "/TN", task_name) == nil
		},
		func(task_name string) error {
			return legacy_login_run_schtasks("/Delete", "/TN", task_name, "/F")
		},
	)
}
