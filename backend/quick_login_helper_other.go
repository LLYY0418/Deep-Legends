//go:build !windows

package main

import "context"

// run_quick_login_helper_process 为非 Windows 平台提供提权助手入口编译桩。
func run_quick_login_helper_process(_ string, _ uint32) int {
	return 1
}

// run_quick_login_helper_task_process 为非 Windows 平台提供计划任务助手入口编译桩。
func run_quick_login_helper_task_process() int {
	return 1
}

// run_quick_login_helper_install_task_process 为非 Windows 平台提供安装管理员副本与任务入口编译桩。
func run_quick_login_helper_install_task_process(_, _, _ string) int {
	return 1
}

// run_quick_login_helper_uninstall_task_process 为非 Windows 平台提供卸载任务与管理员副本入口编译桩。
func run_quick_login_helper_uninstall_task_process(_ string) int {
	return 1
}

// ensure_native_quick_login_helper_task 在非 Windows 平台为空操作。
func ensure_native_quick_login_helper_task(_ context.Context) (bool, error) {
	return false, nil
}

// delete_native_quick_login_helper_task 在非 Windows 平台为空操作。
func delete_native_quick_login_helper_task(_ context.Context) (bool, error) {
	return false, nil
}
