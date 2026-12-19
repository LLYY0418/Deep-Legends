//go:build windows

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func uninstall_schtasks_path() string {
	if sys_dir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sys_dir) != "" {
		return filepath.Join(sys_dir, "schtasks.exe")
	}
	return "schtasks.exe"
}

// cleanupQuickLoginHelperTasks 在卸载时按前缀批量删除 DeepLegendsQuickLoginHelper-* 计划任务。
func cleanupQuickLoginHelperTasks() {
	schtasks := uninstall_schtasks_path()
	cleanup_quick_login_helper_tasks_with(
		func() (string, error) {
			cmd := exec.Command(schtasks, "/Query", "/FO", "CSV", "/NH")
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			out, err := cmd.Output()
			return string(out), err
		},
		func(task_name string) error {
			cmd := exec.Command(schtasks, "/Delete", "/F", "/TN", task_name)
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			return cmd.Run()
		},
	)
}
