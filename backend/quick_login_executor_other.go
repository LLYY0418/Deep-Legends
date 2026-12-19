//go:build !windows

package main

import (
	"context"
	"errors"
)

// stub_quick_login_platform 为非 Windows 平台提供安全的编译桩，状态机自动优雅降级。
type stub_quick_login_platform struct{}

func new_native_quick_login_platform(_ *app) quick_login_platform {
	return &stub_quick_login_platform{}
}

func (s *stub_quick_login_platform) platform_supported() bool        { return false }
func (s *stub_quick_login_platform) ocr_available() bool             { return false }
func (s *stub_quick_login_platform) is_self_elevated() (bool, bool)  { return false, false }
func (s *stub_quick_login_platform) is_tcls_process_alive() (bool, bool) {
	return false, false
}
func (s *stub_quick_login_platform) launch_tcls(_ context.Context) (string, bool, error) {
	return "", false, errors.New("当前系统不支持自动启动国服登录器")
}
func (s *stub_quick_login_platform) is_league_running() bool { return false }
func (s *stub_quick_login_platform) is_pc_qq_running() bool  { return false }
func (s *stub_quick_login_platform) probe_tcls_window() quick_login_window_info {
	return quick_login_window_info{}
}
func (s *stub_quick_login_platform) focus_tcls_window(_ uintptr) bool { return false }
func (s *stub_quick_login_platform) capture_tcls_client(_ quick_login_window_info) (quick_login_frame, bool) {
	return quick_login_frame{}, false
}
func (s *stub_quick_login_platform) ocr_region(_ context.Context, _ quick_login_frame, _ quick_login_rect) (string, []quick_login_ocr_word, error) {
	return "", nil, errors.New("当前系统不支持文字识别")
}
func (s *stub_quick_login_platform) click_client(_ quick_login_window_info, _, _ int) error {
	return errors.New("当前系统不支持窗口交互")
}
func (s *stub_quick_login_platform) clear_focused_input(_ quick_login_window_info) error {
	return errors.New("当前系统不支持窗口交互")
}
func (s *stub_quick_login_platform) type_text_bytes(_ context.Context, _ quick_login_window_info, _ []byte, _ bool) error {
	return errors.New("当前系统不支持窗口交互")
}
func (s *stub_quick_login_platform) send_key(_ quick_login_window_info, _ string) error {
	return errors.New("当前系统不支持窗口交互")
}
func (s *stub_quick_login_platform) notify_refresh() {}
