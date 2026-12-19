//go:build !windows

package main

// run_quick_login_helper_process 为非 Windows 平台提供提权助手入口编译桩。
func run_quick_login_helper_process(_ string, _ uint32) int {
	return 1
}
