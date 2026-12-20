//go:build !windows

package main

// cleanup_legacy_login_task 在非 Windows 平台上无需清理计划任务。
func cleanup_legacy_login_task() {}
