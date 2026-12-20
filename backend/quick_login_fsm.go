package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// 状态机阶段常量（所有值均为脱敏枚举，安全写入诊断与前端状态）。
const (
	ql_stage_idle                = "idle"
	ql_stage_launching           = "launching"
	ql_stage_waiting_window      = "waiting_window"
	ql_stage_selecting_qq        = "selecting_qq"
	ql_stage_trying_pc_qq        = "trying_pc_qq"
	ql_stage_filling_account     = "filling_account"
	ql_stage_filling_password    = "filling_password"
	ql_stage_submitting_login    = "submitting_login"
	ql_stage_paused_manual_pwd   = "paused_manual_password"
	ql_stage_paused_mobile_auth  = "paused_mobile_auth"
	ql_stage_paused_captcha      = "paused_captcha"
	ql_stage_degraded_uipi       = "degraded_uipi"
	ql_stage_checking_server     = "checking_server"
	ql_stage_opening_server_list = "opening_server_list"
	ql_stage_picking_server      = "picking_server"
	ql_stage_confirming_server   = "confirming_server"
	ql_stage_waiting_league      = "waiting_league"
	ql_stage_done                = "done"
	ql_stage_cancelled           = "cancelled"
	ql_stage_cancelled_silent    = "cancelled_silent"
	ql_stage_failed_auth         = "failed_auth"
	ql_stage_degraded_manual     = "degraded_manual"
	ql_stage_failed              = "failed"
)

// 降级原因常量（用于诊断排障，便于下一轮真机按诊断定向修）。
const (
	ql_degrade_none             = ""
	ql_degrade_uipi_mismatch    = "uipi_elevated_mismatch"
	ql_degrade_password_blocked = "password_input_blocked"
	ql_degrade_ocr_unavailable  = "ocr_unavailable"
	ql_degrade_window_timeout   = "window_timeout"
	ql_degrade_window_closed    = "window_closed"
	ql_degrade_step_timeout     = "step_timeout"
	ql_degrade_server_not_found = "server_not_found"
	ql_degrade_auth_rejected    = "auth_rejected"
	ql_degrade_input_failed     = "input_failed"
	ql_degrade_focus_lost       = "focus_lost"
	ql_degrade_capture_failed   = "capture_failed"
	ql_degrade_pause_timeout    = "pause_timeout"
	ql_degrade_league_timeout   = "league_timeout"
	ql_degrade_unsupported_os   = "unsupported_platform"
)

// quick_login_window_info 描述 TCLS 登录器窗口的实时状态与 UIPI 权限探针结果。
type quick_login_window_info struct {
	found                bool
	visible              bool
	minimized            bool
	foreground           bool
	hwnd                 uintptr
	pid                  uint32
	client_rect          quick_login_rect
	dpi                  uint32
	scale_factor         float64
	self_elevated        bool
	target_elevated      bool
	elevation_known      bool
	elevation_probe_code string
	has_child_popup      bool
}

// quick_login_platform 定义快捷登录状态机依赖的平台能力接口，便于离线全覆盖单测注入假屏幕/假输入。
type quick_login_platform interface {
	platform_supported() bool
	ocr_available() bool
	is_self_elevated() (bool, bool)
	is_tcls_process_alive() (bool, bool)
	launch_tcls(ctx context.Context) (launch_source string, cancelled bool, err error)
	is_league_running() bool
	is_pc_qq_running() bool
	probe_tcls_window() quick_login_window_info
	focus_tcls_window(hwnd uintptr) bool
	capture_tcls_client(win quick_login_window_info) (quick_login_frame, bool)
	ocr_region(ctx context.Context, frame quick_login_frame, region quick_login_rect) (string, []quick_login_ocr_word, error)
	click_client(win quick_login_window_info, client_x, client_y int) error
	clear_focused_input(win quick_login_window_info) error
	type_text_bytes(ctx context.Context, win quick_login_window_info, text []byte, is_secret bool) error
	send_key(win quick_login_window_info, key_name string) error
	notify_refresh()
}

// quick_login_input_method 表示可替换的键盘输入方式（按优先级逐个尝试，并用画面核对）。
type quick_login_input_method string

const (
	ql_input_method_scancode    quick_login_input_method = "scancode"
	ql_input_method_vk_scancode quick_login_input_method = "vk_scancode"
	ql_input_method_unicode     quick_login_input_method = "unicode"
	ql_input_method_wm_char     quick_login_input_method = "wm_char"
)

// default_quick_login_input_methods 定义键盘逐级换法的默认尝试顺序。
var default_quick_login_input_methods = []quick_login_input_method{
	ql_input_method_scancode,
	ql_input_method_vk_scancode,
	ql_input_method_unicode,
	ql_input_method_wm_char,
}

// quick_login_focus_diag 记录单次取得并稳定前台的脱敏诊断数据（绝不记录窗口标题）。
type quick_login_focus_diag struct {
	ok              bool
	attempts        int
	elapsed_ms      int64
	preemptor_image string
}

// quick_login_focus_inspector 为可选平台能力接口，供状态机只读检测前台归属与抢占者进程文件名。
type quick_login_focus_inspector interface {
	is_tcls_foreground(win quick_login_window_info) (foreground bool, fg_zero bool, preemptor_image string)
}

// quick_login_clear_method 表示可替换的输入框清空方式（逐级尝试并截图核对）。
type quick_login_clear_method string

const (
	ql_clear_method_scancode    quick_login_clear_method = "scancode"
	ql_clear_method_vk_scancode quick_login_clear_method = "vk_scancode"
	ql_clear_method_wm_key      quick_login_clear_method = "wm_key"
)

// default_quick_login_clear_methods 定义清空输入框的逐级换法顺序。
var default_quick_login_clear_methods = []quick_login_clear_method{
	ql_clear_method_scancode,
	ql_clear_method_vk_scancode,
	ql_clear_method_wm_key,
}

// quick_login_clear_input_platform 为可选平台能力接口，支持按指定方式清空焦点输入框。
type quick_login_clear_input_platform interface {
	clear_focused_input_with_method(win quick_login_window_info, method quick_login_clear_method) error
}

// quick_login_typed_input_platform 为可选平台能力接口，支持按指定输入方式逐字键入。
type quick_login_typed_input_platform interface {
	type_text_with_method(ctx context.Context, win quick_login_window_info, method quick_login_input_method, text []byte, is_secret bool) error
}

// quick_login_timeouts 控制状态机各阶段超时与轮询间隔，单测可覆写为毫秒级以加速验证。
type quick_login_timeouts struct {
	poll_interval            time.Duration
	action_settle            time.Duration
	password_verify_wait     time.Duration
	launch_window_timeout    time.Duration
	launcher_appear_grace    time.Duration
	step_timeout             time.Duration
	pc_qq_timeout            time.Duration
	pause_timeout            time.Duration
	league_wait_timeout      time.Duration
	focus_retry_timeout      time.Duration
	focus_stable_interval    time.Duration
	focus_resume_stable      time.Duration
	server_name_read_timeout time.Duration
}

func default_quick_login_timeouts() quick_login_timeouts {
	return quick_login_timeouts{
		poll_interval:            280 * time.Millisecond,
		action_settle:            320 * time.Millisecond,
		password_verify_wait:     180 * time.Millisecond,
		launch_window_timeout:    15 * time.Minute,
		launcher_appear_grace:    5 * time.Second,
		step_timeout:             10 * time.Second,
		pc_qq_timeout:            2500 * time.Millisecond,
		pause_timeout:            180 * time.Second,
		league_wait_timeout:      30 * time.Second,
		focus_retry_timeout:      2 * time.Second,
		focus_stable_interval:    40 * time.Millisecond,
		focus_resume_stable:      300 * time.Millisecond,
		server_name_read_timeout: 1200 * time.Millisecond,
	}
}

// quick_login_status 为暴露给前端的运行态快照，绝不包含任何账号、密码或昵称。
type quick_login_status struct {
	RunID           uint64 `json:"run_id"`
	Active          bool   `json:"active"`
	Stage           string `json:"stage"`
	Message         string `json:"message"`
	DegradedReason  string `json:"degraded_reason,omitempty"`
	NeedsUserAction bool   `json:"needs_user_action"`
	CanCancel       bool   `json:"can_cancel"`
	Finished        bool   `json:"finished"`
	Success         bool   `json:"success"`
	TargetServerID  string `json:"target_server_id,omitempty"`
	ElapsedMs       int64  `json:"elapsed_ms"`
}

// quick_login_fsm 封装单次快捷登录运行的纯状态机逻辑。
type quick_login_fsm struct {
	run_id        uint64
	platform      quick_login_platform
	target_server quick_login_server
	timeouts      quick_login_timeouts
	now           func() time.Time
	wait_fn       func(context.Context, time.Duration) bool
	reporter      quick_login_stage_reporter
	in_helper     bool
	helper_launch string

	mu                        sync.Mutex
	started_at                time.Time
	stage_started             time.Time
	status                    quick_login_status
	last_win                  quick_login_window_info
	launch_source             string
	used_pc_qq                bool
	pwd_attempted             bool
	server_list_try           bool
	submitted_or_server_phase bool
	last_focus_diag           quick_login_focus_diag
	focus_resume_count        int
}

func new_quick_login_fsm(
	run_id uint64,
	platform quick_login_platform,
	target_server quick_login_server,
	timeouts quick_login_timeouts,
	on_status func(quick_login_status),
	on_diag func(map[string]any),
) *quick_login_fsm {
	if timeouts.poll_interval <= 0 {
		timeouts = default_quick_login_timeouts()
	}
	defaults := default_quick_login_timeouts()
	if timeouts.focus_retry_timeout <= 0 {
		timeouts.focus_retry_timeout = defaults.focus_retry_timeout
	}
	if timeouts.focus_stable_interval <= 0 {
		timeouts.focus_stable_interval = defaults.focus_stable_interval
	}
	if timeouts.focus_resume_stable <= 0 {
		timeouts.focus_resume_stable = defaults.focus_resume_stable
	}
	if timeouts.server_name_read_timeout <= 0 {
		timeouts.server_name_read_timeout = defaults.server_name_read_timeout
	}
	now := time.Now
	t0 := now()
	return &quick_login_fsm{
		run_id:        run_id,
		platform:      platform,
		target_server: target_server,
		timeouts:      timeouts,
		now:           now,
		reporter: func_quick_login_reporter{
			on_status: on_status,
			on_diag:   on_diag,
		},
		started_at:    t0,
		stage_started: t0,
		status: quick_login_status{
			RunID:          run_id,
			Active:         true,
			Stage:          ql_stage_launching,
			Message:        "正在启动国服客户端…",
			CanCancel:      true,
			TargetServerID: target_server.ID,
		},
	}
}

// set_reporter 注入自定义阶段与诊断上报器（供提权助手模式经命名管道回传使用）。
func (f *quick_login_fsm) set_reporter(reporter quick_login_stage_reporter) {
	f.mu.Lock()
	f.reporter = reporter
	f.mu.Unlock()
}

// apply_remote_status 将提权助手回传的阶段快照同步至主程序状态机并通知上报器。
func (f *quick_login_fsm) apply_remote_status(st quick_login_status) {
	st.RunID = f.run_id
	if st.TargetServerID == "" {
		st.TargetServerID = f.target_server.ID
	}
	f.mu.Lock()
	f.status = st
	rep := f.reporter
	f.mu.Unlock()
	if rep != nil {
		rep.report_stage(st)
	}
}

// set_clock 注入自定义时钟与等待函数（供单测使用虚拟时钟实现零墙钟依赖，生产路径保持真实时钟）。
func (f *quick_login_fsm) set_clock(now_fn func() time.Time, wait_fn func(context.Context, time.Duration) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now_fn != nil {
		f.now = now_fn
		t0 := now_fn()
		f.started_at = t0
		f.stage_started = t0
	}
	f.wait_fn = wait_fn
}

func (f *quick_login_fsm) current_time() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *quick_login_fsm) wait_step(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	if f.wait_fn != nil {
		return f.wait_fn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (f *quick_login_fsm) set_stage(stage, message, degraded_reason string, needs_user, active, finished, success bool) {
	now := f.current_time()
	f.mu.Lock()
	prev_stage := f.status.Stage
	prev_stage_ms := now.Sub(f.stage_started).Milliseconds()
	if prev_stage != stage {
		f.stage_started = now
	}
	next := quick_login_status{
		RunID:           f.run_id,
		Active:          active,
		Stage:           stage,
		Message:         message,
		DegradedReason:  degraded_reason,
		NeedsUserAction: needs_user,
		CanCancel:       active,
		Finished:        finished,
		Success:         success,
		TargetServerID:  f.target_server.ID,
		ElapsedMs:       now.Sub(f.started_at).Milliseconds(),
	}
	f.status = next
	win := f.last_win
	launch_src := f.launch_source
	rep := f.reporter
	f.mu.Unlock()

	if rep != nil {
		rep.report_stage(next)
	}
	if prev_stage != stage || finished {
		f.emit_diag(stage, degraded_reason, prev_stage, prev_stage_ms, next.ElapsedMs, win, launch_src)
	}
}

func (f *quick_login_fsm) emit_diag(stage, degraded_reason, prev_stage string, prev_stage_ms, total_ms int64, win quick_login_window_info, launch_src string) {
	f.mu.Lock()
	rep := f.reporter
	in_helper := f.in_helper
	helper_launch := f.helper_launch
	f.mu.Unlock()
	if rep == nil {
		return
	}
	elevated := win.self_elevated
	if !win.elevation_known && f.platform != nil {
		if self_elev, ok := f.platform.is_self_elevated(); ok {
			elevated = self_elev
		}
	}
	// 严格仅写入非敏感枚举、尺寸、DPI、权限与耗时字段，绝不写入任何账号/密码/昵称/截屏内容。
	ev := map[string]any{
		"event":             "quick_login_stage",
		"stage":             stage,
		"prev_stage":        prev_stage,
		"prev_stage_ms":     prev_stage_ms,
		"elapsed_ms":        total_ms,
		"server_id":         f.target_server.ID,
		"degraded_reason":   degraded_reason,
		"helper":            in_helper,
		"elevated":          elevated,
		"window_w":          win.client_rect.w,
		"window_h":          win.client_rect.h,
		"dpi":               win.dpi,
		"self_elevated":     win.self_elevated,
		"target_elevated":   win.target_elevated,
		"elevation_known":   win.elevation_known,
		"elevated_mismatch": win.elevation_known && win.target_elevated && !win.self_elevated,
		"ocr_available":     f.platform != nil && f.platform.ocr_available(),
	}
	if helper_launch == ql_helper_launch_task || helper_launch == ql_helper_launch_runas {
		ev["helper_launch"] = helper_launch
	}
	if win.elevation_probe_code != "" {
		ev["elevation_probe"] = win.elevation_probe_code
	}
	if launch_src != "" {
		ev["launch_source"] = launch_src
	}
	if degraded_reason == ql_degrade_focus_lost {
		f.mu.Lock()
		fd := f.last_focus_diag
		f.mu.Unlock()
		if fd.attempts > 0 {
			ev["focus_attempts"] = fd.attempts
			ev["focus_elapsed_ms"] = fd.elapsed_ms
			if fd.preemptor_image != "" {
				ev["focus_preemptor"] = fd.preemptor_image
			}
		}
	}
	rep.report_diag(ev)
}

func (f *quick_login_fsm) emit_custom_diag(ev map[string]any) {
	f.mu.Lock()
	rep := f.reporter
	in_helper := f.in_helper
	helper_launch := f.helper_launch
	f.mu.Unlock()
	if rep == nil || ev == nil {
		return
	}
	ev["helper"] = in_helper
	if helper_launch == ql_helper_launch_task || helper_launch == ql_helper_launch_runas {
		ev["helper_launch"] = helper_launch
	}
	rep.report_diag(ev)
}

func (f *quick_login_fsm) mark_post_submit_or_server_phase() {
	f.mu.Lock()
	f.submitted_or_server_phase = true
	f.mu.Unlock()
}

func (f *quick_login_fsm) is_post_submit_or_server_phase() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submitted_or_server_phase
}

func (f *quick_login_fsm) snapshot() quick_login_status {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.status
	if st.Active {
		st.ElapsedMs = f.current_time().Sub(f.started_at).Milliseconds()
	}
	return st
}

// set_silent_cancelled 进入静默终态（用于 UAC 1223 拒绝或登录器进程全部退出），前端恢复未登录状态不弹提示。
func (f *quick_login_fsm) set_silent_cancelled() quick_login_status {
	f.set_stage(ql_stage_cancelled_silent, "", ql_degrade_none, false, false, true, false)
	return f.snapshot()
}

// should_use_elevated_helper 判断当前是否应通过提权助手执行快捷登录：
//  1. 已在助手内、平台不支持提权助手或本程序已提权时，维持进程内流程；
//  2. 本程序未提权时：若登录器已运行且确认未提权，维持进程内流程；
//     否则（登录器未运行，或登录器已提权，或无法确认目标未提权）一律走提权助手，用户只需确认一次 UAC。
func (f *quick_login_fsm) should_use_elevated_helper(existing quick_login_window_info) (quick_login_helper_capable, bool) {
	if f.in_helper || f.platform == nil {
		return nil, false
	}
	helper_cap, ok := f.platform.(quick_login_helper_capable)
	if !ok || !helper_cap.can_run_elevated_helper() {
		return nil, false
	}
	self_elev, self_known := f.platform.is_self_elevated()
	if !self_known || self_elev {
		return nil, false
	}
	if existing.found && existing.elevation_known && !existing.target_elevated {
		return nil, false
	}
	return helper_cap, true
}

// run_via_elevated_helper 委托提权助手进程运行完整状态机，并将助手回传的阶段和诊断透明同步到主程序。
func (f *quick_login_fsm) run_via_elevated_helper(ctx context.Context, helper_cap quick_login_helper_capable, secret *quick_login_secret_bytes) quick_login_status {
	f.set_stage(ql_stage_launching, "正在启动国服客户端…", ql_degrade_none, false, true, false, false)
	bridge := func_quick_login_reporter{
		on_status: func(st quick_login_status) {
			f.apply_remote_status(st)
		},
		on_diag: func(ev map[string]any) {
			f.mu.Lock()
			rep := f.reporter
			f.mu.Unlock()
			if rep != nil {
				rep.report_diag(ev)
			}
		},
	}
	cancelled, final_status, err := helper_cap.run_elevated_helper(ctx, f.run_id, f.target_server, secret, f.timeouts, bridge)
	if ctx.Err() != nil {
		f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
		return f.snapshot()
	}
	if cancelled {
		return f.set_silent_cancelled()
	}
	if err != nil {
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return f.snapshot()
		}
		f.set_stage(ql_stage_failed, "启动提权助手失败，请手动打开客户端", ql_degrade_none, false, false, true, false)
		return f.snapshot()
	}
	if final_status.Finished {
		f.apply_remote_status(final_status)
		return f.snapshot()
	}
	if f.platform.is_league_running() {
		f.platform.notify_refresh()
		f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
		return f.snapshot()
	}
	return f.set_silent_cancelled()
}

// run 执行完整快捷登录状态机；传入的 secret 会在函数退出时（无论成功、降级或取消）立刻清零。
func (f *quick_login_fsm) run(ctx context.Context, secret *quick_login_secret_bytes) quick_login_status {
	if secret != nil {
		defer secret.clear_all()
	}
	if f.platform == nil || !f.platform.platform_supported() {
		f.set_stage(ql_stage_degraded_manual, "当前系统不支持自动登录，请手动打开客户端", ql_degrade_unsupported_os, true, false, true, false)
		return f.snapshot()
	}
	if f.platform.is_league_running() {
		f.platform.notify_refresh()
		f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
		return f.snapshot()
	}

	// 1. 探测现有 TCLS 窗口；若当前未提权且需要提权助手，直接委托提权助手执行全流程（只弹一次 UAC）。
	existing := f.platform.probe_tcls_window()
	if helper_cap, use_helper := f.should_use_elevated_helper(existing); use_helper {
		return f.run_via_elevated_helper(ctx, helper_cap, secret)
	}

	// 若登录器尚未打开则拉起 TCLS；已打开则直接复用到后续步骤。
	if !existing.found {
		f.set_stage(ql_stage_launching, "正在启动国服客户端…", ql_degrade_none, false, true, false, false)
		launch_src, cancelled, err := f.platform.launch_tcls(ctx)
		f.mu.Lock()
		f.launch_source = launch_src
		f.mu.Unlock()
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
		if cancelled {
			// UAC 被拒（1223）静默恢复为未登录状态，不弹任何提示。
			return f.set_silent_cancelled()
		}
		if err != nil {
			if errors.Is(err, err_quick_login_untrusted_target) {
				// 提权助手校验拒绝所有候选目标：记录脱敏原因并静默恢复为未登录，不弹提示。
				f.set_stage(ql_stage_cancelled_silent, "", ql_degrade_helper_launch_untrusted_target, false, false, true, false)
				return f.snapshot()
			}
			f.set_stage(ql_stage_failed, err.Error(), ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
	}

	// 2. 等待 TCLS 窗口出现并进行 UIPI 权限自检。
	f.set_stage(ql_stage_waiting_window, "等待登录器就绪…", ql_degrade_none, false, true, false, false)
	win, ok := f.wait_for_tcls_window(ctx)
	if !ok {
		return f.snapshot()
	}

	// UIPI 自检：目标进程已提权而本软件未提权时，优先尝试提权助手；用户拒绝则静默结束，
	// 不支持助手时维持原有只读降级等待。
	if win.elevation_known && win.target_elevated && !win.self_elevated {
		if !f.in_helper {
			if helper_cap, can_help := f.platform.(quick_login_helper_capable); can_help && helper_cap.can_run_elevated_helper() {
				return f.run_via_elevated_helper(ctx, helper_cap, secret)
			}
		}
		f.set_stage(ql_stage_degraded_uipi, "登录器以管理员权限运行，请在登录器窗口手动完成登录", ql_degrade_uipi_mismatch, true, true, false, false)
		return f.wait_until_league_or_cancel(ctx, ql_degrade_uipi_mismatch)
	}

	// OCR 可用性自检：缺中文 OCR 语言包时无法确认页面与大区，不乱点，直接降级提示手动完成。
	if !f.platform.ocr_available() {
		f.platform.focus_tcls_window(win.hwnd)
		f.set_stage(ql_stage_degraded_manual, "系统缺少中文识别组件，请在登录器手动完成登录", ql_degrade_ocr_unavailable, true, false, true, false)
		return f.snapshot()
	}

	// 3. 登录阶段循环（首页 → PC QQ 快速登录/账密输入 → 验证码/手 Q 暂停自动续跑 → 进入大区页）。
	win, ok = f.run_login_phase(ctx, secret, win)
	if !ok {
		return f.snapshot()
	}
	// 登录已完成，立刻清零内存中的账号密码，大区阶段不再保留凭据。
	if secret != nil {
		secret.clear_all()
	}

	// 4. 大区选择阶段（当前大区 == 目标则直接点确认选择；否则点服务器列表选大区再确认）。
	if !f.run_server_phase(ctx, win) {
		return f.snapshot()
	}

	// 5. 等待游戏大厅进程 LeagueClient.exe 启动并退场。
	return f.wait_league_after_confirm(ctx)
}

func (f *quick_login_fsm) wait_for_tcls_window(ctx context.Context) (quick_login_window_info, bool) {
	now := f.current_time()
	deadline := now.Add(f.timeouts.launch_window_timeout)
	grace := f.timeouts.launcher_appear_grace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	grace_deadline := now.Add(grace)
	saw_launcher_process := false

	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return quick_login_window_info{}, false
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return quick_login_window_info{}, false
		}
		win := f.platform.probe_tcls_window()
		if win.found && win.client_rect.valid() {
			f.mu.Lock()
			f.last_win = win
			f.mu.Unlock()
			return win, true
		}
		if alive, known := f.platform.is_tcls_process_alive(); known {
			if alive {
				saw_launcher_process = true
			} else if saw_launcher_process || !f.current_time().Before(grace_deadline) {
				if f.platform.is_league_running() {
					f.platform.notify_refresh()
					f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
					return quick_login_window_info{}, false
				}
				f.set_silent_cancelled()
				return quick_login_window_info{}, false
			}
		}
		if !f.current_time().Before(deadline) {
			f.set_stage(ql_stage_degraded_manual, "未检测到登录器窗口，请手动完成登录", ql_degrade_window_timeout, true, false, true, false)
			return quick_login_window_info{}, false
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return quick_login_window_info{}, false
		}
	}
}

func (f *quick_login_fsm) wait_until_league_or_cancel(ctx context.Context, degrade_reason string) quick_login_status {
	deadline := f.current_time().Add(f.timeouts.pause_timeout)
	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return f.snapshot()
		}
		if !f.current_time().Before(deadline) {
			f.set_stage(ql_stage_degraded_manual, "等待手动登录超时，请继续在登录器完成", degrade_reason, true, false, true, false)
			return f.snapshot()
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
	}
}

// inspect_login_screen 对当前帧做白卡/大区页/侧栏联合识别。
func (f *quick_login_fsm) inspect_login_screen(ctx context.Context, win quick_login_window_info, frame quick_login_frame) (quick_login_screen_kind, string, []quick_login_ocr_word) {
	// 1. 最高优先级：居中亮白弹窗或独立安全验证子弹窗（手机 QQ 一键认证 / 图形验证码）。
	modal := detect_white_modal(frame)
	if modal.detected || win.has_child_popup {
		modal_roi := tcls_roi_white_modal_ocr.to_client_rect(frame.width, frame.height)
		modal_text, modal_words, _ := f.platform.ocr_region(ctx, frame, modal_roi)
		return classify_white_modal_ocr(modal_text), modal_text, modal_words
	}

	// 2. 检查是否已进入大区选择页（右侧出现「确认选择」或「服务器列表」）。
	server_roi := tcls_roi_server_page_ocr.to_client_rect(frame.width, frame.height)
	server_text, server_words, _ := f.platform.ocr_region(ctx, frame, server_roi)
	if ocr_text_contains_any(server_text, "确认选择", "服务器列表") {
		return screen_server_select, server_text, server_words
	}

	// 3. 检查右侧登录边栏（首页 / 账密页 / 快速登录页 / 错误提示）。
	sidebar_roi := tcls_roi_right_sidebar.to_client_rect(frame.width, frame.height)
	sidebar_text, sidebar_words, _ := f.platform.ocr_region(ctx, frame, sidebar_roi)
	kind := classify_sidebar_ocr(sidebar_text)
	return kind, sidebar_text, sidebar_words
}

// refresh_tcls_window_or_exit 统一刷新 TCLS 窗口状态；窗口消失时：
// 1. 游戏大厅已启动 → 直接成功；
// 2. 已提交登录或已进入大区/确认阶段 → 转入 wait_league_after_confirm 等待游戏客户端，超时才提示；
// 3. 更早阶段用户主动关窗 → 静默恢复成未登录状态，不显示错误。
func (f *quick_login_fsm) refresh_tcls_window_or_exit(ctx context.Context, prev quick_login_window_info) (quick_login_window_info, bool) {
	cur_win := f.platform.probe_tcls_window()
	if !cur_win.found {
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return cur_win, false
		}
		if f.is_post_submit_or_server_phase() {
			f.wait_league_after_confirm(ctx)
			return cur_win, false
		}
		f.set_silent_cancelled()
		return cur_win, false
	}
	if cur_win.client_rect.valid() {
		f.mu.Lock()
		f.last_win = cur_win
		f.mu.Unlock()
		return cur_win, true
	}
	return prev, true
}

// ensure_stable_focus 取得并稳定 TCLS 前台焦点：
// 最多在 focus_retry_timeout（约 2 秒）内重试，要求连续两次间隔约 40ms 校验都属于登录器进程才算成功；
// 前台句柄为 0 视为窗口切换中继续等待；记录尝试次数、耗时与抢占者进程文件名（绝不记标题）。
func (f *quick_login_fsm) ensure_stable_focus(ctx context.Context, win quick_login_window_info) bool {
	start := f.current_time()
	retry_budget := f.timeouts.focus_retry_timeout
	if retry_budget <= 0 {
		retry_budget = 2 * time.Second
	}
	stable_gap := f.timeouts.focus_stable_interval
	if stable_gap <= 0 {
		stable_gap = 40 * time.Millisecond
	}
	deadline := start.Add(retry_budget)
	inspector, has_inspector := f.platform.(quick_login_focus_inspector)

	attempts := 0
	last_preemptor := ""

	for {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		attempts++
		first_ok := false
		fg_zero := false
		if has_inspector {
			fg_ok, is_zero, preemptor := inspector.is_tcls_foreground(win)
			if preemptor != "" {
				last_preemptor = preemptor
			}
			if fg_ok {
				first_ok = true
			} else if is_zero {
				fg_zero = true
			} else {
				_ = f.platform.focus_tcls_window(win.hwnd)
				fg_ok2, is_zero2, preemptor2 := inspector.is_tcls_foreground(win)
				if preemptor2 != "" {
					last_preemptor = preemptor2
				}
				first_ok = fg_ok2
				fg_zero = is_zero2
			}
		} else {
			first_ok = f.platform.focus_tcls_window(win.hwnd)
		}

		if first_ok {
			if !f.wait_step(ctx, stable_gap) {
				return false
			}
			second_ok := false
			if has_inspector {
				fg_ok2, is_zero2, preemptor2 := inspector.is_tcls_foreground(win)
				if preemptor2 != "" {
					last_preemptor = preemptor2
				}
				second_ok = fg_ok2
				fg_zero = is_zero2
			} else {
				second_ok = f.platform.focus_tcls_window(win.hwnd)
			}
			if second_ok {
				diag := quick_login_focus_diag{
					ok:              true,
					attempts:        attempts,
					elapsed_ms:      f.current_time().Sub(start).Milliseconds(),
					preemptor_image: last_preemptor,
				}
				f.mu.Lock()
				f.last_focus_diag = diag
				f.mu.Unlock()
				if attempts > 1 {
					ev := map[string]any{
						"event":            "quick_login_focus",
						"focus_ok":         true,
						"focus_attempts":   diag.attempts,
						"focus_elapsed_ms": diag.elapsed_ms,
					}
					if diag.preemptor_image != "" {
						ev["focus_preemptor"] = diag.preemptor_image
					}
					f.emit_custom_diag(ev)
				}
				return true
			}
		}

		if !f.current_time().Before(deadline) {
			diag := quick_login_focus_diag{
				ok:              false,
				attempts:        attempts,
				elapsed_ms:      f.current_time().Sub(start).Milliseconds(),
				preemptor_image: last_preemptor,
			}
			f.mu.Lock()
			f.last_focus_diag = diag
			f.mu.Unlock()
			ev := map[string]any{
				"event":            "quick_login_focus",
				"focus_ok":         false,
				"focus_attempts":   diag.attempts,
				"focus_elapsed_ms": diag.elapsed_ms,
			}
			if diag.preemptor_image != "" {
				ev["focus_preemptor"] = diag.preemptor_image
			}
			f.emit_custom_diag(ev)
			return false
		}

		retry_wait := stable_gap
		if !fg_zero && retry_wait < 50*time.Millisecond && retry_budget >= 500*time.Millisecond {
			retry_wait = 50 * time.Millisecond
		}
		if !f.wait_step(ctx, retry_wait) {
			return false
		}
	}
}

// click_with_focus_retry 点击前确保焦点稳定，若点击途中失焦则重新取得稳定焦点后重试（最多 3 次）。
func (f *quick_login_fsm) click_with_focus_retry(ctx context.Context, win quick_login_window_info, cx, cy int) error {
	for attempt := 0; attempt < 3; attempt++ {
		if !f.ensure_stable_focus(ctx, win) {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return err_quick_login_focus_lost
		}
		err := f.platform.click_client(win, cx, cy)
		if err == nil {
			return nil
		}
		if !errors.Is(err, err_quick_login_focus_lost) {
			return err
		}
	}
	return err_quick_login_focus_lost
}

func (f *quick_login_fsm) clear_with_method(win quick_login_window_info, method quick_login_clear_method) error {
	if cp, ok := f.platform.(quick_login_clear_input_platform); ok {
		return cp.clear_focused_input_with_method(win, method)
	}
	return f.platform.clear_focused_input(win)
}

// ensure_input_box_cleared_with_fallback 逐级尝试清空方式（scancode → vk_scancode → wm_key），
// 每次清空后按证据复核是否为空：
//   - 密码框：检测到圆点（dot_count>=1）→ 非空；无圆点且 OCR 成功返回空或占位文字 → 空（亮边框、占位字、光标不单独判非空）；
//   - 账号框：OCR 成功且为空或占位文字 → 空；OCR 读到非占位字母/数字 → 非空；
//   - OCR 调用失败（ocr_err != nil）：严禁把失败当作空，改用加大内缩后的像素检查（非光标亮像素 < 10 才判空）；
//   - 所有清法试完仍无法确认为空：写入脱敏 clear_failed 诊断并立即中止，绝不继续键入或提交。
func (f *quick_login_fsm) ensure_input_box_cleared_with_fallback(
	ctx context.Context,
	win quick_login_window_info,
	box quick_login_rect,
	is_account bool,
) (cleared bool, baseline quick_login_box_ink, res_code cred_submit_result) {
	check_empty := func() (bool, quick_login_box_ink, bool) {
		frame, ok := f.platform.capture_tcls_client(win)
		if !ok || !frame.valid() {
			return false, quick_login_box_ink{}, false
		}
		blobs := analyze_input_box_blobs(frame, box)
		if !blobs.valid {
			return false, quick_login_box_ink{}, false
		}
		ink := quick_login_box_ink{
			valid:          true,
			total_pixels:   blobs.total_pixels,
			bright_pixels:  blobs.non_caret_bright_pixels,
			bg_median_luma: blobs.bg_median_luma,
		}
		ocr_text, _, ocr_err := f.platform.ocr_region(ctx, frame, box)
		if !is_account {
			// 密码框：只要检测到至少 1 个圆点即明确非空
			if blobs.dot_count >= 1 {
				return false, ink, true
			}
			// 无圆点且 OCR 调用成功：为空或命中占位文字即判为空，亮边框/占位字/光标不单独判非空；
			// 同时将基线亮像素归零，避免占位文字消失后圆点总像素少于占位文字导致前后增量误判。
			if ocr_err == nil {
				if strings.TrimSpace(ocr_text) == "" || is_input_placeholder_ocr(ocr_text) {
					ink.bright_pixels = 0
					return true, ink, true
				}
				return false, ink, true
			}
			// OCR 调用失败：绝不当作空，使用加大内缩的非光标亮像素判定
			return blobs.non_caret_bright_pixels < 10, ink, true
		}

		// 账号框：优先依据 OCR 成功结果区分空/占位与真实字母数字
		if ocr_err == nil {
			if strings.TrimSpace(ocr_text) == "" || is_input_placeholder_ocr(ocr_text) {
				return true, ink, true
			}
			if has_non_placeholder_alnum(ocr_text) {
				return false, ink, true
			}
			return true, ink, true
		}
		// OCR 调用失败：绝不当作空，使用加大内缩的非光标亮像素判定
		return blobs.non_caret_bright_pixels < 10, ink, true
	}

	for _, method := range default_quick_login_clear_methods {
		if err := f.clear_with_method(win, method); err != nil {
			if errors.Is(err, err_quick_login_focus_lost) {
				return false, quick_login_box_ink{}, cred_submit_focus_lost
			}
			// 清空方式本身失败时继续尝试下一种清空方式
		}
		if !f.wait_step(ctx, 50*time.Millisecond) {
			return false, quick_login_box_ink{}, cred_submit_cancelled
		}
		is_empty, ink, valid := check_empty()
		if valid && is_empty {
			return true, ink, cred_submit_ok
		}
	}

	field_name := "password"
	fail_res := cred_submit_password_blocked
	if is_account {
		field_name = "account"
		fail_res = cred_submit_account_clear_failed
	}
	f.emit_custom_diag(map[string]any{
		"event":        "quick_login_input",
		"field":        field_name,
		"clear_failed": true,
		"ok":           false,
	})
	return false, quick_login_box_ink{}, fail_res
}

func (f *quick_login_fsm) type_with_method(ctx context.Context, win quick_login_window_info, method quick_login_input_method, text []byte, is_secret bool) error {
	if tp, ok := f.platform.(quick_login_typed_input_platform); ok {
		return tp.type_text_with_method(ctx, win, method, text, is_secret)
	}
	return f.platform.type_text_bytes(ctx, win, text, is_secret)
}

func build_ordered_input_methods(preferred quick_login_input_method) []quick_login_input_method {
	out := make([]quick_login_input_method, 0, len(default_quick_login_input_methods))
	if preferred != "" {
		out = append(out, preferred)
	}
	for _, m := range default_quick_login_input_methods {
		if m != preferred {
			out = append(out, m)
		}
	}
	return out
}

// wait_for_focus_resume 在 2 秒焦点恢复重试耗尽后进入可续跑暂停态（原因仍为 focus_lost）：
// 期间不点击、不输入、不抢焦点；检测到前台回到登录器并持续稳定约 300ms 后返回 true 从当前步骤重来；
// 超过 pause_timeout 才落终态 fail_focus_lost，取消与断管立即生效。
func (f *quick_login_fsm) wait_for_focus_resume(ctx context.Context, win quick_login_window_info) (bool, quick_login_window_info) {
	f.mu.Lock()
	f.focus_resume_count++
	resume_cnt := f.focus_resume_count
	f.mu.Unlock()
	if resume_cnt > 5 {
		f.fail_focus_lost()
		return false, win
	}

	f.set_stage(ql_stage_degraded_manual, "登录器失去前台焦点，切回登录器窗口后自动继续", ql_degrade_focus_lost, true, true, false, false)
	pause_deadline := f.current_time().Add(f.timeouts.pause_timeout)
	stable_need := f.timeouts.focus_resume_stable
	if stable_need <= 0 {
		stable_need = 300 * time.Millisecond
	}
	inspector, has_inspector := f.platform.(quick_login_focus_inspector)
	var fg_since time.Time

	for {
		if ctx != nil && ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false, win
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return false, win
		}
		var win_alive bool
		win, win_alive = f.refresh_tcls_window_or_exit(ctx, win)
		if !win_alive {
			return false, win
		}

		fg_ok := false
		if has_inspector {
			fg_ok, _, _ = inspector.is_tcls_foreground(win)
		} else {
			fg_ok = win.foreground && !win.minimized
		}

		now := f.current_time()
		if fg_ok {
			if fg_since.IsZero() {
				fg_since = now
			} else if now.Sub(fg_since) >= stable_need {
				return true, win
			}
		} else {
			fg_since = time.Time{}
		}

		if !now.Before(pause_deadline) {
			f.fail_focus_lost()
			return false, win
		}

		step := f.timeouts.poll_interval
		if !fg_since.IsZero() && step > 100*time.Millisecond {
			step = 100 * time.Millisecond
		}
		if !f.wait_step(ctx, step) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false, win
		}
	}
}

// fail_focus_lost 在检测到登录器焦点暂停超时或超过最大续跑次数时落终态并降级为手动登录。
func (f *quick_login_fsm) fail_focus_lost() {
	f.set_stage(ql_stage_degraded_manual, "登录器失去前台焦点，已停止自动操作，请手动完成登录", ql_degrade_focus_lost, true, false, true, false)
}

// run_login_phase 执行登录器首页选 QQ 登录、PC QQ 免密优先尝试、账密填写与验证码/手 Q 暂停自动续跑。
func (f *quick_login_fsm) run_login_phase(ctx context.Context, secret *quick_login_secret_bytes, win quick_login_window_info) (quick_login_window_info, bool) {
	now := f.current_time()
	step_deadline := now.Add(f.timeouts.step_timeout)
	ready_deadline := now.Add(f.timeouts.launch_window_timeout)
	seen_login_ui := false
	qq_click_attempts := 0
	pc_qq_tried := false
	credentials_submitted := false
	in_pause := false
	pause_deadline := time.Time{}

	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return win, false
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return win, false
		}

		if !seen_login_ui && qq_click_attempts == 0 && !credentials_submitted && !in_pause {
			cur_win := f.platform.probe_tcls_window()
			if !cur_win.found {
				if f.platform.is_league_running() {
					f.platform.notify_refresh()
					f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
					return cur_win, false
				}
				if alive, known := f.platform.is_tcls_process_alive(); known {
					if !alive {
						f.set_silent_cancelled()
						return cur_win, false
					}
					// 登录器或更新程序仍存活（例如更新完毕重启主窗），持续等待最长 ready_deadline。
					if !f.current_time().Before(ready_deadline) {
						f.set_stage(ql_stage_degraded_manual, "未检测到登录器窗口，请手动完成登录", ql_degrade_window_timeout, true, false, true, false)
						return cur_win, false
					}
					if f.snapshot().Stage != ql_stage_waiting_window {
						f.set_stage(ql_stage_waiting_window, "等待登录器就绪…", ql_degrade_none, false, true, false, false)
					}
					step_deadline = f.current_time().Add(f.timeouts.step_timeout)
					if !f.wait_step(ctx, f.timeouts.poll_interval) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return cur_win, false
					}
					continue
				}
				f.set_silent_cancelled()
				return cur_win, false
			}
			if cur_win.client_rect.valid() {
				f.mu.Lock()
				f.last_win = cur_win
				f.mu.Unlock()
				win = cur_win
			}
		} else {
			var win_alive bool
			win, win_alive = f.refresh_tcls_window_or_exit(ctx, win)
			if !win_alive {
				return win, false
			}
		}

		// 若尚未处于人工暂停态且窗口最小化或不在前台，尝试置顶以便截屏识别
		if !in_pause && (win.minimized || !win.foreground) {
			_ = f.platform.focus_tcls_window(win.hwnd)
		}

		frame, cap_ok := f.platform.capture_tcls_client(win)
		if !cap_ok || !frame.valid() {
			if !seen_login_ui && qq_click_attempts == 0 && !credentials_submitted && !in_pause {
				if alive, known := f.platform.is_tcls_process_alive(); known && alive && f.current_time().Before(ready_deadline) {
					if f.snapshot().Stage != ql_stage_waiting_window {
						f.set_stage(ql_stage_waiting_window, "等待登录器就绪…", ql_degrade_none, false, true, false, false)
					}
					step_deadline = f.current_time().Add(f.timeouts.step_timeout)
					if !f.wait_step(ctx, f.timeouts.poll_interval) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return win, false
					}
					continue
				}
			}
			if !f.current_time().Before(step_deadline) && !in_pause {
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_degraded_manual, "无法读取登录器画面，请手动完成登录", ql_degrade_capture_failed, true, false, true, false)
				return win, false
			}
			if !f.wait_step(ctx, f.timeouts.poll_interval) {
				f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
				return win, false
			}
			continue
		}

		kind, _, words := f.inspect_login_screen(ctx, win, frame)
		if kind != screen_unknown {
			seen_login_ui = true
		} else if !seen_login_ui && qq_click_attempts == 0 && !credentials_submitted && !in_pause {
			// 登录器窗口已出但画面尚未进入登录页（如正在下载更新/校验资源），持续等待不计入 step_timeout。
			if alive, known := f.platform.is_tcls_process_alive(); !known || alive {
				if !f.current_time().Before(ready_deadline) {
					f.platform.focus_tcls_window(win.hwnd)
					f.set_stage(ql_stage_degraded_manual, "未检测到登录界面，请手动完成登录", ql_degrade_window_timeout, true, false, true, false)
					return win, false
				}
				if f.snapshot().Stage != ql_stage_waiting_window {
					f.set_stage(ql_stage_waiting_window, "等待登录器就绪…", ql_degrade_none, false, true, false, false)
				}
				step_deadline = f.current_time().Add(f.timeouts.step_timeout)
				if !f.wait_step(ctx, f.timeouts.poll_interval) {
					f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
					return win, false
				}
				continue
			}
			f.set_silent_cancelled()
			return win, false
		}

		switch kind {
		case screen_server_select:
			// 已进入大区选择页（包含从手机 QQ 认证 / 图形验证码 / 手动输入密码自动恢复！）
			f.mark_post_submit_or_server_phase()
			return win, true

		case screen_auth_error:
			// 明确认证错误立刻终止，绝不重试以防锁号
			f.platform.focus_tcls_window(win.hwnd)
			f.set_stage(ql_stage_failed_auth, "账号或密码有误，请检查后重试", ql_degrade_auth_rejected, true, false, true, false)
			return win, false

		case screen_mobile_auth:
			if f.snapshot().Stage != ql_stage_paused_mobile_auth {
				// 仅在刚检测到时置顶登录窗一次，之后完全冻结输入不打扰用户；进入新认证步骤时刷新暂停等待时限
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_paused_mobile_auth, "请在手机 QQ 确认登录，完成后自动继续", ql_degrade_none, true, true, false, false)
				in_pause = true
				pause_deadline = f.current_time().Add(f.timeouts.pause_timeout)
			}

		case screen_captcha:
			if f.snapshot().Stage != ql_stage_paused_captcha {
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_paused_captcha, "请在登录器完成图形验证，完成后自动继续", ql_degrade_none, true, true, false, false)
				in_pause = true
				pause_deadline = f.current_time().Add(f.timeouts.pause_timeout)
			}

		case screen_home:
			if in_pause {
				// 人工暂停期间不主动发输入，静待变化或超时
				break
			}
			// 点击「QQ登录」后需确认画面已离开首页，未离开则重新取得焦点再点，最多 3 次。
			if qq_click_attempts < 3 {
				f.set_stage(ql_stage_selecting_qq, "正在选择 QQ 登录…", ql_degrade_none, false, true, false, false)
				cx, cy := norm_point_to_client(frame.width, frame.height, 0.895, 0.415)
				if rect, found := find_ocr_phrase_rect(words, "qq登录"); found {
					cx, cy = rect.center()
				}
				if err := f.click_with_focus_retry(ctx, win, cx, cy); err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return win, false
					}
					if errors.Is(err, err_quick_login_focus_lost) {
						var resumed bool
						resumed, win = f.wait_for_focus_resume(ctx, win)
						if !resumed {
							return win, false
						}
						step_deadline = f.current_time().Add(f.timeouts.step_timeout)
						continue
					}
					f.platform.focus_tcls_window(win.hwnd)
					f.set_stage(ql_stage_degraded_manual, "无法点击 QQ 登录，请手动完成登录", ql_degrade_input_failed, true, false, true, false)
					return win, false
				}
				qq_click_attempts++
				step_deadline = f.current_time().Add(f.timeouts.step_timeout)
				if !f.wait_step(ctx, f.timeouts.action_settle) {
					f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
					return win, false
				}
				continue
			}

		case screen_pc_qq_quick:
			if in_pause {
				break
			}
			// 若当前已在 PC QQ 快速登录页，扫描列表是否包含目标 QQ 账号（内存比对，不落日志）
			if !credentials_submitted && secret != nil {
				if acct_rect, matched := find_ocr_account_rect(words, secret.account); matched {
					f.set_stage(ql_stage_submitting_login, "已匹配本机 QQ，正在一键登录…", ql_degrade_none, false, true, false, false)
					ax, ay := acct_rect.center()
					if err := f.click_with_focus_retry(ctx, win, ax, ay); err == nil {
						f.used_pc_qq = true
						credentials_submitted = true
						f.mark_post_submit_or_server_phase()
						step_deadline = f.current_time().Add(f.timeouts.step_timeout)
						if !f.wait_step(ctx, f.timeouts.action_settle) {
							f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
							return win, false
						}
						continue
					} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return win, false
					} else if errors.Is(err, err_quick_login_focus_lost) {
						var resumed bool
						resumed, win = f.wait_for_focus_resume(ctx, win)
						if !resumed {
							return win, false
						}
						step_deadline = f.current_time().Add(f.timeouts.step_timeout)
						continue
					}
				}
				// 列表里未找到目标账号：点「切换至帐号密码登录」回退到账密页
				if back_rect, found := find_ocr_phrase_rect(words, "切换至帐号密码", "切换至账号密码", "帐号密码登录", "账号密码登录"); found {
					bx, by := back_rect.center()
					if err := f.click_with_focus_retry(ctx, win, bx, by); errors.Is(err, err_quick_login_focus_lost) {
						var resumed bool
						resumed, win = f.wait_for_focus_resume(ctx, win)
						if !resumed {
							return win, false
						}
						step_deadline = f.current_time().Add(f.timeouts.step_timeout)
						continue
					} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return win, false
					}
					pc_qq_tried = true
					step_deadline = f.current_time().Add(f.timeouts.step_timeout)
					if !f.wait_step(ctx, f.timeouts.action_settle) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return win, false
					}
					continue
				}
			}

		case screen_credentials:
			if in_pause {
				// 正在等待用户手动输入密码（或刚离开白卡）：静默等待进入认证或大区页
				break
			}
			if !credentials_submitted {
				// 优先尝试本机 PC QQ 快速登录（仅当检测到本机 PC QQ 运行且页面有「切换至快速登录」按钮）
				if !pc_qq_tried && f.platform.is_pc_qq_running() && secret != nil {
					if quick_rect, found := find_ocr_phrase_rect(words, "切换至快速登录", "快速登录"); found {
						pc_qq_tried = true
						quick_ok, focus_lost := f.try_pc_qq_quick_login(ctx, win, quick_rect, secret.account)
						if focus_lost {
							var resumed bool
							resumed, win = f.wait_for_focus_resume(ctx, win)
							if !resumed {
								return win, false
							}
							step_deadline = f.current_time().Add(f.timeouts.step_timeout)
							continue
						}
						if quick_ok {
							f.used_pc_qq = true
							credentials_submitted = true
							f.mark_post_submit_or_server_phase()
							step_deadline = f.current_time().Add(f.timeouts.step_timeout)
							continue
						}
						// 未命中目标账号，已切回账密页，刷新一帧再继续填写账密
						step_deadline = f.current_time().Add(f.timeouts.step_timeout)
						continue
					}
				}

				// 走账密填写路径（填完密码后必须截图验证非空，失败绝不提交并降级暂停；失焦进入可续跑暂停态）
				res := f.fill_credentials_and_submit(ctx, win, frame, words, secret)
				switch res {
				case cred_submit_ok:
					credentials_submitted = true
					step_deadline = f.current_time().Add(f.timeouts.step_timeout)
					continue
				case cred_submit_focus_lost:
					var resumed bool
					resumed, win = f.wait_for_focus_resume(ctx, win)
					if !resumed {
						return win, false
					}
					step_deadline = f.current_time().Add(f.timeouts.step_timeout)
					continue
				case cred_submit_account_clear_failed:
					f.platform.focus_tcls_window(win.hwnd)
					f.set_stage(ql_stage_paused_manual_pwd, "请在登录器手动完成登录，完成后自动选大区", ql_degrade_input_failed, true, true, false, false)
					in_pause = true
					pause_deadline = f.current_time().Add(f.timeouts.pause_timeout)
				case cred_submit_password_blocked:
					// D3 硬约束：密码框验证仍为空，绝不重试，置顶并提示手动输入密码，之后自动接管选大区！
					f.platform.focus_tcls_window(win.hwnd)
					f.set_stage(ql_stage_paused_manual_pwd, "请手动输入密码并登录，完成后自动选大区", ql_degrade_password_blocked, true, true, false, false)
					in_pause = true
					pause_deadline = f.current_time().Add(f.timeouts.pause_timeout)
				case cred_submit_cancelled:
					f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
					return win, false
				case cred_submit_failed:
					f.platform.focus_tcls_window(win.hwnd)
					f.set_stage(ql_stage_degraded_manual, "自动填写失败，请在登录器手动完成登录", ql_degrade_input_failed, true, false, true, false)
					return win, false
				}
			}
		}

		// 检查超时
		if in_pause {
			if !f.current_time().Before(pause_deadline) {
				f.set_stage(ql_stage_degraded_manual, "等待验证超时，请继续手动完成登录", ql_degrade_pause_timeout, true, false, true, false)
				return win, false
			}
		} else {
			if !f.current_time().Before(step_deadline) {
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_degraded_manual, "登录器响应超时，请手动完成登录", ql_degrade_step_timeout, true, false, true, false)
				return win, false
			}
		}

		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return win, false
		}
	}
}

// try_pc_qq_quick_login 尝试点「切换至快速登录」，并在短超时内扫描是否出现目标 QQ 号；
// 返回 (是否免密登录成功, 是否因失焦中止)。
func (f *quick_login_fsm) try_pc_qq_quick_login(ctx context.Context, win quick_login_window_info, switch_rect quick_login_rect, account_bytes []byte) (bool, bool) {
	f.set_stage(ql_stage_trying_pc_qq, "正在检查本机 QQ 快速登录…", ql_degrade_none, false, true, false, false)
	sx, sy := switch_rect.center()
	if err := f.click_with_focus_retry(ctx, win, sx, sy); err != nil {
		return false, errors.Is(err, err_quick_login_focus_lost)
	}
	deadline := f.current_time().Add(f.timeouts.pc_qq_timeout)
	var last_words []quick_login_ocr_word
	for f.current_time().Before(deadline) {
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			return false, false
		}
		frame, ok := f.platform.capture_tcls_client(win)
		if !ok || !frame.valid() {
			continue
		}
		sidebar_roi := tcls_roi_right_sidebar.to_client_rect(frame.width, frame.height)
		_, words, err := f.platform.ocr_region(ctx, frame, sidebar_roi)
		if err != nil {
			continue
		}
		last_words = words
		if acct_rect, matched := find_ocr_account_rect(words, account_bytes); matched {
			f.set_stage(ql_stage_submitting_login, "已匹配本机 QQ，正在一键登录…", ql_degrade_none, false, true, false, false)
			ax, ay := acct_rect.center()
			if err := f.click_with_focus_retry(ctx, win, ax, ay); err == nil {
				_ = f.wait_step(ctx, f.timeouts.action_settle)
				return true, false
			} else if errors.Is(err, err_quick_login_focus_lost) {
				return false, true
			}
			return false, false
		}
	}
	// 快速登录未命中目标账号，切回账密页
	if back_rect, found := find_ocr_phrase_rect(last_words, "切换至帐号密码", "切换至账号密码", "帐号密码登录", "账号密码登录"); found {
		bx, by := back_rect.center()
		if err := f.click_with_focus_retry(ctx, win, bx, by); errors.Is(err, err_quick_login_focus_lost) {
			return false, true
		}
		_ = f.wait_step(ctx, f.timeouts.action_settle)
	}
	return false, false
}

type cred_submit_result int

const (
	cred_submit_ok cred_submit_result = iota
	cred_submit_password_blocked
	cred_submit_account_clear_failed
	cred_submit_focus_lost
	cred_submit_cancelled
	cred_submit_failed
)

// resolve_credential_boxes 结合 OCR 标签定位与归一化兜底，计算账号框、密码框、协议复选框与登录按钮位置。
func resolve_credential_boxes(frame quick_login_frame, words []quick_login_ocr_word) (acct_box, pwd_box, agree_box quick_login_rect, login_x, login_y int) {
	acct_box = tcls_roi_account_box.to_client_rect(frame.width, frame.height)
	pwd_box = tcls_roi_password_box.to_client_rect(frame.width, frame.height)
	agree_box = tcls_roi_agree_box.to_client_rect(frame.width, frame.height)
	login_x, login_y = norm_point_to_client(frame.width, frame.height, 0.895, 0.747)

	// 若 OCR 定位到「QQ帐号」/「QQ账号」标签，微调账号框纵向位置
	if lbl, ok := find_ocr_phrase_rect(words, "qq帐号", "qq账号"); ok {
		box_h := max_int(26, int(float64(frame.height)*0.040))
		acct_box = quick_login_rect{
			x: acct_box.x,
			y: lbl.y + lbl.h + max_int(4, int(float64(frame.height)*0.006)),
			w: acct_box.w,
			h: box_h,
		}.clamp_to_bounds(frame.width, frame.height)
	}
	// 若 OCR 定位到「QQ密码」标签，微调密码框纵向位置
	if lbl, ok := find_ocr_phrase_rect(words, "qq密码"); ok {
		box_h := max_int(26, int(float64(frame.height)*0.040))
		pwd_box = quick_login_rect{
			x: pwd_box.x,
			y: lbl.y + lbl.h + max_int(4, int(float64(frame.height)*0.006)),
			w: pwd_box.w,
			h: box_h,
		}.clamp_to_bounds(frame.width, frame.height)
	}
	// 若 OCR 定位到「进入游戏」按钮，直接使用其词框中心
	if btn, ok := find_ocr_phrase_rect(words, "进入游戏"); ok {
		login_x, login_y = btn.center()
	}
	return acct_box, pwd_box, agree_box, login_x, login_y
}

// fill_credentials_and_submit 填写 QQ 账号与密码，并按逐级换法 + 画面核对验证输入生效：
//  1. 账号框先 OCR 校验，已与保存账号完全一致则跳过填写；否则逐级尝试输入方式并核对 OCR 或画面变化；
//  2. 密码框优先采用账号框验证有效的方式，每次换法前确认清空，输入后核对亮像素增量与圆点数；
//  3. 打字途中失焦立即停手、重新取得焦点后从清空该框开始重来，重试耗尽才返回 focus_lost；
//  4. 仅当密码核对通过才补勾协议并点击「进入游戏」一次；全部方式失败进入 paused_manual_pwd，绝不提交登录。
func (f *quick_login_fsm) fill_credentials_and_submit(ctx context.Context, win quick_login_window_info, frame quick_login_frame, words []quick_login_ocr_word, secret *quick_login_secret_bytes) cred_submit_result {
	if secret == nil || len(secret.account) == 0 || len(secret.password) == 0 {
		return cred_submit_password_blocked
	}
	acct_box, pwd_box, agree_box, login_x, login_y := resolve_credential_boxes(frame, words)

	// 1. 账号框处理：先 OCR 核对是否已与保存账号完全一致，一致则直接跳过填写。
	f.set_stage(ql_stage_filling_account, "正在填写 QQ 账号…", ql_degrade_none, false, true, false, false)
	var preferred_method quick_login_input_method
	acct_already_ok := false
	if existing_acct_text, _, ocr_err := f.platform.ocr_region(ctx, frame, acct_box); ocr_err == nil {
		if account_ocr_matches(existing_acct_text, secret.account) {
			acct_already_ok = true
			f.emit_custom_diag(map[string]any{
				"event":   "quick_login_input",
				"field":   "account",
				"skipped": true,
				"ok":      true,
			})
		}
	}

	if !acct_already_ok {
		acct_ok := false
		for _, method := range default_quick_login_input_methods {
			verified, res_code := f.try_fill_account_with_method(ctx, win, acct_box, method, secret.account)
			if res_code == cred_submit_cancelled || res_code == cred_submit_focus_lost || res_code == cred_submit_password_blocked || res_code == cred_submit_account_clear_failed {
				return res_code
			}
			f.emit_custom_diag(map[string]any{
				"event":  "quick_login_input",
				"field":  "account",
				"method": string(method),
				"ok":     verified,
			})
			if verified {
				preferred_method = method
				acct_ok = true
				break
			}
		}
		if !acct_ok {
			return cred_submit_failed
		}
	}

	// 2. 密码框处理：优先采用账号框验证有效的方式，逐级尝试；每次换法前逐级清空并核对为空，核对亮像素与圆点数。
	f.set_stage(ql_stage_filling_password, "正在填写 QQ 密码…", ql_degrade_none, false, true, false, false)
	f.pwd_attempted = true
	ordered_methods := build_ordered_input_methods(preferred_method)
	pwd_verified := false
	var after_frame quick_login_frame
	var verified_before_ink quick_login_box_ink

	for _, method := range ordered_methods {
		verified, dots_match, before_ink, captured_after, res_code := f.try_fill_password_with_method(ctx, win, pwd_box, method, secret.password)
		if res_code == cred_submit_cancelled || res_code == cred_submit_focus_lost || res_code == cred_submit_password_blocked {
			return res_code
		}
		f.emit_custom_diag(map[string]any{
			"event":      "quick_login_input",
			"field":      "password",
			"method":     string(method),
			"ok":         verified,
			"dots_match": dots_match,
		})
		if verified {
			pwd_verified = true
			after_frame = captured_after
			verified_before_ink = before_ink
			break
		}
	}

	if !pwd_verified {
		return cred_submit_password_blocked
	}

	// 提交前最后一道关：核对密码框圆点数可靠时必须等于密码长度；不可靠时须满足明显非空判定。
	if !after_frame.valid() {
		return cred_submit_password_blocked
	}
	final_ink := measure_password_box_ink(after_frame, pwd_box)
	final_non_empty := verify_password_box_non_empty(verified_before_ink, final_ink)
	final_dots, final_dots_reliable := count_password_dots(after_frame, pwd_box)
	if final_dots_reliable {
		if final_dots != utf8.RuneCount(secret.password) || final_ink.bright_pixels < 10 {
			return cred_submit_password_blocked
		}
	} else if !final_non_empty {
		return cred_submit_password_blocked
	}

	// 3. 确认协议勾选框已勾选（未勾选时补勾一次），随后仅点击「进入游戏」提交一次。
	f.set_stage(ql_stage_submitting_login, "正在登录…", ql_degrade_none, false, true, false, false)
	if !detect_checkbox_checked(after_frame, agree_box) {
		gx, gy := agree_box.center()
		if err := f.click_with_focus_retry(ctx, win, gx, gy); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return cred_submit_cancelled
			}
			if errors.Is(err, err_quick_login_focus_lost) {
				return cred_submit_focus_lost
			}
			return cred_submit_failed
		}
		if !f.wait_step(ctx, 80*time.Millisecond) {
			return cred_submit_cancelled
		}
	}
	if err := f.click_with_focus_retry(ctx, win, login_x, login_y); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cred_submit_cancelled
		}
		if errors.Is(err, err_quick_login_focus_lost) {
			return cred_submit_focus_lost
		}
		return cred_submit_failed
	}
	f.mark_post_submit_or_server_phase()
	if !f.wait_step(ctx, f.timeouts.action_settle) {
		return cred_submit_cancelled
	}
	return cred_submit_ok
}

// try_fill_account_with_method 使用指定方式逐级清空并填写账号框，并用 OCR 或画面变化核对；
// 若全部清空方式试完仍确认非空，立即返回 cred_submit_password_blocked 中止，严禁追加输入；
// 若打字途中失焦，立即停手、重新取得焦点后从清空该框开始重来（最多重试 2 次）。
func (f *quick_login_fsm) try_fill_account_with_method(
	ctx context.Context,
	win quick_login_window_info,
	acct_box quick_login_rect,
	method quick_login_input_method,
	account []byte,
) (bool, cred_submit_result) {
	ax, ay := acct_box.center()
	for focus_try := 0; focus_try < 3; focus_try++ {
		if err := f.click_with_focus_retry(ctx, win, ax, ay); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return false, cred_submit_cancelled
			}
			if errors.Is(err, err_quick_login_focus_lost) {
				return false, cred_submit_focus_lost
			}
			return false, cred_submit_failed
		}
		if !f.wait_step(ctx, 80*time.Millisecond) {
			return false, cred_submit_cancelled
		}
		cleared, cleared_ink, clear_res := f.ensure_input_box_cleared_with_fallback(ctx, win, acct_box, true)
		if clear_res == cred_submit_focus_lost {
			continue
		}
		if clear_res == cred_submit_cancelled {
			return false, cred_submit_cancelled
		}
		if !cleared {
			return false, clear_res
		}

		type_err := f.type_with_method(ctx, win, method, account, false)
		if type_err != nil {
			if errors.Is(type_err, context.Canceled) || errors.Is(type_err, context.DeadlineExceeded) {
				return false, cred_submit_cancelled
			}
			if errors.Is(type_err, err_quick_login_focus_lost) {
				// 打字过程中失焦：立即停手，下一轮重新取得焦点并从清空账号框开始重来
				continue
			}
			return false, cred_submit_failed
		}
		if !f.wait_step(ctx, 100*time.Millisecond) {
			return false, cred_submit_cancelled
		}

		after_frame, ok_after := f.platform.capture_tcls_client(win)
		if !ok_after || !after_frame.valid() {
			return false, cred_submit_ok
		}
		after_text, _, ocr_err := f.platform.ocr_region(ctx, after_frame, acct_box)
		if ocr_err == nil && account_ocr_matches(after_text, account) {
			return true, cred_submit_ok
		}
		// OCR 读不出时，至少要求账号区域相对清空后有明显画面变化（且排除纯光标与占位文字）
		if ocr_err != nil || is_input_placeholder_ocr(after_text) {
			vis_empty, vis_valid := is_input_box_visually_empty(after_frame, acct_box)
			after_ink := measure_password_box_ink(after_frame, acct_box)
			if vis_valid && !vis_empty && verify_password_box_non_empty(cleared_ink, after_ink) {
				return true, cred_submit_ok
			}
		}
		return false, cred_submit_ok
	}
	return false, cred_submit_focus_lost
}

// try_fill_password_with_method 使用指定方式逐级清空并确认密码框为空后输入密码，并用亮像素增量与圆点连通域计数核对；
// 若所有清空方式试完仍确认非空，立即中止返回 cred_submit_password_blocked，绝不追加键入或提交；
// 若打字途中失焦，立即停手、重新取得焦点后从清空密码框开始重来（最多重试 2 次）。
func (f *quick_login_fsm) try_fill_password_with_method(
	ctx context.Context,
	win quick_login_window_info,
	pwd_box quick_login_rect,
	method quick_login_input_method,
	password []byte,
) (bool, bool, quick_login_box_ink, quick_login_frame, cred_submit_result) {
	px, py := pwd_box.center()
	expected_len := utf8.RuneCount(password)

	for focus_try := 0; focus_try < 3; focus_try++ {
		if err := f.click_with_focus_retry(ctx, win, px, py); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_cancelled
			}
			if errors.Is(err, err_quick_login_focus_lost) {
				return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_focus_lost
			}
			return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_password_blocked
		}
		if !f.wait_step(ctx, 80*time.Millisecond) {
			return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_cancelled
		}
		// 逐级清空并核对密码框为空（过滤闪烁光标与占位提示），清不掉则严禁继续键入
		cleared, before_ink, clear_res := f.ensure_input_box_cleared_with_fallback(ctx, win, pwd_box, false)
		if clear_res == cred_submit_focus_lost {
			continue
		}
		if clear_res == cred_submit_cancelled {
			return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_cancelled
		}
		if !cleared {
			return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_password_blocked
		}

		type_err := f.type_with_method(ctx, win, method, password, true)
		if type_err != nil {
			if errors.Is(type_err, context.Canceled) || errors.Is(type_err, context.DeadlineExceeded) {
				return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_cancelled
			}
			if errors.Is(type_err, err_quick_login_focus_lost) {
				// 打字过程中失焦：立即停手，下一轮重新取得焦点并从清空密码框开始重来
				continue
			}
			// 当前输入方式被拦截时返回未通过，让上层继续尝试下一种输入方式
			return false, false, before_ink, quick_login_frame{}, cred_submit_ok
		}
		if !f.wait_step(ctx, f.timeouts.password_verify_wait) {
			return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_cancelled
		}

		after_frame, ok_after := f.platform.capture_tcls_client(win)
		if !ok_after || !after_frame.valid() {
			return false, false, before_ink, quick_login_frame{}, cred_submit_ok
		}
		after_ink := measure_password_box_ink(after_frame, pwd_box)
		non_empty := verify_password_box_non_empty(before_ink, after_ink)
		dot_count, dots_reliable := count_password_dots(after_frame, pwd_box)
		dots_match := dots_reliable && dot_count == expected_len
		// 能数清圆点时必须与密码长度一致；数不清时沿用明显非空判定
		verified := non_empty && (!dots_reliable || dots_match)
		return verified, dots_match, before_ink, after_frame, cred_submit_ok
	}
	return false, false, quick_login_box_ink{}, quick_login_frame{}, cred_submit_focus_lost
}

// run_server_phase 在大区选择页核对当前大区：已是目标则直接点「确认选择」，否则进「服务器列表」切区并确认。
func (f *quick_login_fsm) run_server_phase(ctx context.Context, win quick_login_window_info) bool {
	f.mark_post_submit_or_server_phase()
	f.set_stage(ql_stage_checking_server, "正在核对目标大区…", ql_degrade_none, false, true, false, false)
	entered_at := f.current_time()
	deadline := entered_at.Add(f.timeouts.step_timeout)
	read_timeout := f.timeouts.server_name_read_timeout
	if read_timeout <= 0 {
		read_timeout = 1200 * time.Millisecond
	}
	list_fallback_at := entered_at.Add(read_timeout)

	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return false
		}
		var win_alive bool
		win, win_alive = f.refresh_tcls_window_or_exit(ctx, win)
		if !win_alive {
			return false
		}
		frame, ok := f.platform.capture_tcls_client(win)
		if !ok || !frame.valid() {
			if !f.current_time().Before(deadline) {
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_degraded_manual, "未识别到大区界面，请手动选择大区", ql_degrade_capture_failed, true, false, true, false)
				return false
			}
			if !f.wait_step(ctx, f.timeouts.poll_interval) {
				f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
				return false
			}
			continue
		}

		// 读取大区名称区域与大区页按钮区域
		name_roi := tcls_roi_server_name_ocr.to_client_rect(frame.width, frame.height)
		name_text, _, _ := f.platform.ocr_region(ctx, frame, name_roi)
		page_roi := tcls_roi_server_page_ocr.to_client_rect(frame.width, frame.height)
		page_text, page_words, _ := f.platform.ocr_region(ctx, frame, page_roi)

		current_srv, srv_known := match_quick_login_server_text(name_text)
		if !srv_known {
			current_srv, srv_known = match_quick_login_server_text(page_text)
		}
		// 艺术字大区名初次读不出时，对大区名区域做 2 倍放大+二值化再识别一次提高命中率
		if !srv_known {
			if enh_frame, enh_roi := upscale_and_binarize_roi(frame, name_roi); enh_frame.valid() && enh_roi.valid() {
				if enh_text, _, enh_err := f.platform.ocr_region(ctx, enh_frame, enh_roi); enh_err == nil {
					current_srv, srv_known = match_quick_login_server_text(enh_text)
				}
			}
		}

		// 1. 当前大区正是目标大区 → 直接点「确认选择」进入游戏！
		if srv_known && current_srv.ID == f.target_server.ID {
			return f.click_confirm_server(ctx, win, frame, page_words)
		}

		// 2. 当前大区不是目标大区（且界面可见「服务器列表」按钮）→ 切区路径！
		list_btn, has_list_btn := find_ocr_phrase_rect(page_words, "服务器列表")
		if srv_known && current_srv.ID != f.target_server.ID {
			if !has_list_btn {
				lx, ly := norm_point_to_client(frame.width, frame.height, 0.915, 0.900)
				list_btn = quick_login_rect{x: lx - 10, y: ly - 10, w: 20, h: 20}
			}
			return f.pick_server_from_list(ctx, win, list_btn)
		}

		// 3. 进入大区页约 1.2 秒仍读不出大区名但可见「服务器列表」→ 立即进列表选目标大区，绝不盲点确认
		if has_list_btn && !f.current_time().Before(list_fallback_at) {
			return f.pick_server_from_list(ctx, win, list_btn)
		}

		if !f.current_time().Before(deadline) {
			f.platform.focus_tcls_window(win.hwnd)
			f.set_stage(ql_stage_degraded_manual, "未识别到当前大区，请手动选择并进入游戏", ql_degrade_server_not_found, true, false, true, false)
			return false
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
	}
}

// pick_server_from_list 点击「服务器列表」，使用 WinRT OCR 词框定位目标大区（含按需切换分组 Tab），选完后点「确认选择」。
func (f *quick_login_fsm) pick_server_from_list(ctx context.Context, win quick_login_window_info, list_btn quick_login_rect) bool {
	f.set_stage(ql_stage_opening_server_list, "正在打开服务器列表…", ql_degrade_none, false, true, false, false)
	lx, ly := list_btn.center()
	for {
		err := f.click_with_focus_retry(ctx, win, lx, ly)
		if err == nil {
			break
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
		if errors.Is(err, err_quick_login_focus_lost) {
			var resumed bool
			resumed, win = f.wait_for_focus_resume(ctx, win)
			if !resumed {
				return false
			}
			continue
		}
		f.set_stage(ql_stage_degraded_manual, "无法打开服务器列表，请手动选择大区", ql_degrade_input_failed, true, false, true, false)
		return false
	}
	if !f.wait_step(ctx, f.timeouts.action_settle) {
		f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
		return false
	}

	f.set_stage(ql_stage_picking_server, "正在查找目标大区："+f.target_server.Name, ql_degrade_none, false, true, false, false)
	target_names := quick_login_server_match_names(f.target_server)
	tab_keywords := quick_login_server_tab_keywords(f.target_server)
	tried_tabs := map[string]bool{}
	deadline := f.current_time().Add(f.timeouts.step_timeout)

	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return false
		}
		var win_alive bool
		win, win_alive = f.refresh_tcls_window_or_exit(ctx, win)
		if !win_alive {
			return false
		}
		frame, ok := f.platform.capture_tcls_client(win)
		if !ok || !frame.valid() {
			if !f.current_time().Before(deadline) {
				f.platform.focus_tcls_window(win.hwnd)
				f.set_stage(ql_stage_degraded_manual, "未识别到目标大区，请手动选择并进入游戏", ql_degrade_server_not_found, true, false, true, false)
				return false
			}
			if !f.wait_step(ctx, f.timeouts.poll_interval) {
				f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
				return false
			}
			continue
		}

		list_roi := tcls_roi_server_list_ocr.to_client_rect(frame.width, frame.height)
		_, words, err := f.platform.ocr_region(ctx, frame, list_roi)
		if err == nil {
			// 在当前列表直接寻找目标大区词框
			if target_rect, found := find_ocr_phrase_rect(words, target_names...); found {
				tx, ty := target_rect.center()
				if click_err := f.click_with_focus_retry(ctx, win, tx, ty); click_err != nil {
					if errors.Is(click_err, context.Canceled) || errors.Is(click_err, context.DeadlineExceeded) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return false
					}
					if errors.Is(click_err, err_quick_login_focus_lost) {
						var resumed bool
						resumed, win = f.wait_for_focus_resume(ctx, win)
						if !resumed {
							return false
						}
						deadline = f.current_time().Add(f.timeouts.step_timeout)
						continue
					}
					f.set_stage(ql_stage_degraded_manual, "点击目标大区失败，请手动完成", ql_degrade_input_failed, true, false, true, false)
					return false
				}
				if !f.wait_step(ctx, f.timeouts.action_settle) {
					f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
					return false
				}
				return f.wait_and_confirm_after_pick(ctx, win)
			}

			// 首屏未命中时，按目标大区所属分类 Tab 逐个切换后重扫
			switched_tab := false
			for _, tab_kw := range tab_keywords {
				if tried_tabs[tab_kw] {
					continue
				}
				if tab_rect, found := find_ocr_phrase_rect(words, tab_kw); found {
					tried_tabs[tab_kw] = true
					tab_x, tab_y := tab_rect.center()
					if click_err := f.click_with_focus_retry(ctx, win, tab_x, tab_y); errors.Is(click_err, err_quick_login_focus_lost) {
						delete(tried_tabs, tab_kw)
						var resumed bool
						resumed, win = f.wait_for_focus_resume(ctx, win)
						if !resumed {
							return false
						}
						switched_tab = true
						break
					} else if errors.Is(click_err, context.Canceled) || errors.Is(click_err, context.DeadlineExceeded) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return false
					}
					switched_tab = true
					if !f.wait_step(ctx, f.timeouts.action_settle) {
						f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
						return false
					}
					break
				}
			}
			if switched_tab {
				// 切换分类 Tab 后重置扫描超时，避免切完 Tab 尚未重扫即超时
				deadline = f.current_time().Add(f.timeouts.step_timeout)
				continue
			}
		}

		if !f.current_time().Before(deadline) {
			f.platform.focus_tcls_window(win.hwnd)
			f.set_stage(ql_stage_degraded_manual, "未找到目标大区，请手动选择并进入游戏", ql_degrade_server_not_found, true, false, true, false)
			return false
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
	}
}

// wait_and_confirm_after_pick 在点击服务器列表中的目标大区后，自动查找并点击「确认选择」或「进入游戏」。
// 同时兼容点击「确定」先关闭列表回到大区轮盘页、再点「确认选择」的两步交互。
func (f *quick_login_fsm) wait_and_confirm_after_pick(ctx context.Context, win quick_login_window_info) bool {
	deadline := f.current_time().Add(f.timeouts.step_timeout)
	clicked_intermediate_ok := false
	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return false
		}
		var win_alive bool
		win, win_alive = f.refresh_tcls_window_or_exit(ctx, win)
		if !win_alive {
			return false
		}
		frame, ok := f.platform.capture_tcls_client(win)
		if ok && frame.valid() {
			full_roi := quick_login_rect{x: 0, y: 0, w: frame.width, h: frame.height}
			_, words, err := f.platform.ocr_region(ctx, frame, full_roi)
			if err == nil {
				if confirm_rect, found := find_ocr_phrase_rect(words, "确认选择", "进入游戏"); found {
					return f.click_confirm_rect(ctx, win, confirm_rect)
				}
				if !clicked_intermediate_ok {
					if ok_rect, found := find_ocr_phrase_rect(words, "确定"); found {
						clicked_intermediate_ok = true
						ox, oy := ok_rect.center()
						if click_err := f.click_with_focus_retry(ctx, win, ox, oy); errors.Is(click_err, err_quick_login_focus_lost) {
							clicked_intermediate_ok = false
							var resumed bool
							resumed, win = f.wait_for_focus_resume(ctx, win)
							if !resumed {
								return false
							}
							deadline = f.current_time().Add(f.timeouts.step_timeout)
							continue
						} else if errors.Is(click_err, context.Canceled) || errors.Is(click_err, context.DeadlineExceeded) {
							f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
							return false
						}
						if !f.wait_step(ctx, f.timeouts.action_settle) {
							f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
							return false
						}
						continue
					}
				}
			}
		}
		if !f.current_time().Before(deadline) {
			if clicked_intermediate_ok {
				// 点完「确定」后若列表已直接启动游戏，转交后续等待大厅逻辑
				return true
			}
			f.platform.focus_tcls_window(win.hwnd)
			f.set_stage(ql_stage_degraded_manual, "已选定大区，请手动点击确认进入游戏", ql_degrade_step_timeout, true, false, true, false)
			return false
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
	}
}

func (f *quick_login_fsm) click_confirm_server(ctx context.Context, win quick_login_window_info, frame quick_login_frame, page_words []quick_login_ocr_word) bool {
	confirm_rect, found := find_ocr_phrase_rect(page_words, "确认选择", "进入游戏")
	if !found {
		cx, cy := norm_point_to_client(frame.width, frame.height, 0.710, 0.815)
		confirm_rect = quick_login_rect{x: cx - 10, y: cy - 10, w: 20, h: 20}
	}
	return f.click_confirm_rect(ctx, win, confirm_rect)
}

// click_confirm_rect 点击「确认选择」，若点击后页面未变化（仍可见确认选择且登录器未关、大厅未起）最多再点 2 次。
func (f *quick_login_fsm) click_confirm_rect(ctx context.Context, win quick_login_window_info, rect quick_login_rect) bool {
	f.set_stage(ql_stage_confirming_server, "正在确认进入："+f.target_server.Name, ql_degrade_none, false, true, false, false)
	cx, cy := rect.center()
	for attempt := 0; attempt < 3; attempt++ {
		if err := f.click_with_focus_retry(ctx, win, cx, cy); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
				return false
			}
			if errors.Is(err, err_quick_login_focus_lost) {
				var resumed bool
				resumed, win = f.wait_for_focus_resume(ctx, win)
				if !resumed {
					return false
				}
				attempt--
				continue
			}
			f.set_stage(ql_stage_degraded_manual, "点击确认选择失败，请手动进入游戏", ql_degrade_input_failed, true, false, true, false)
			return false
		}
		if !f.wait_step(ctx, f.timeouts.action_settle) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return false
		}
		if f.platform.is_league_running() {
			return true
		}
		cur_win := f.platform.probe_tcls_window()
		if !cur_win.found {
			// 登录器窗口已关闭，交由 wait_league_after_confirm 等待客户端启动
			return true
		}
		if attempt < 2 {
			if after_frame, ok := f.platform.capture_tcls_client(cur_win); ok && after_frame.valid() {
				page_roi := tcls_roi_server_page_ocr.to_client_rect(after_frame.width, after_frame.height)
				page_text, _, ocr_err := f.platform.ocr_region(ctx, after_frame, page_roi)
				if ocr_err != nil || !ocr_text_contains_any(page_text, "确认选择") {
					return true
				}
			} else {
				return true
			}
		}
	}
	return true
}

func (f *quick_login_fsm) wait_league_after_confirm(ctx context.Context) quick_login_status {
	f.set_stage(ql_stage_waiting_league, "正在进入游戏大厅…", ql_degrade_none, false, true, false, false)
	deadline := f.current_time().Add(f.timeouts.league_wait_timeout)
	for {
		if ctx.Err() != nil {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
		if f.platform.is_league_running() {
			f.platform.notify_refresh()
			f.set_stage(ql_stage_done, "已进入游戏大厅", ql_degrade_none, false, false, true, true)
			return f.snapshot()
		}
		if !f.current_time().Before(deadline) {
			f.set_stage(ql_stage_degraded_manual, "等待游戏大厅启动超时，请查看登录器状态", ql_degrade_league_timeout, true, false, true, false)
			return f.snapshot()
		}
		if !f.wait_step(ctx, f.timeouts.poll_interval) {
			f.set_stage(ql_stage_cancelled, "已取消快捷登录", ql_degrade_none, false, false, true, false)
			return f.snapshot()
		}
	}
}

// err_quick_login_busy 表示已有快捷登录任务运行中。
var err_quick_login_busy = errors.New("快捷登录正在进行中")

// err_quick_login_focus_lost 表示键鼠操作前/过程中检测到 TCLS 登录器已失去前台焦点。
var err_quick_login_focus_lost = errors.New("登录器已失去前台焦点")

// err_quick_login_scancode_unmapped 表示字符尚未发出任何按键即无法映射为硬件扫描码，可安全回退 Unicode。
var err_quick_login_scancode_unmapped = errors.New("字符无法映射为硬件扫描码")

// err_quick_login_send_input_blocked 表示 SendInput 调用被系统或安全控件阻断，绝不再回退 Unicode 重发。
var err_quick_login_send_input_blocked = errors.New("SendInput 被系统或安全控件阻断")

// dispatch_ascii_or_unicode_rune 对可打印 ASCII 优先走硬件扫描码；
// 仅当返回 err_quick_login_scancode_unmapped（尚未发出任何按键）时才回退 Unicode；
// 若返回 err_quick_login_send_input_blocked 或其他错误，立即中止返回，避免已发出部分按键后重复输入。
func dispatch_ascii_or_unicode_rune(r rune, try_scancode func(rune) error, try_unicode func(rune) error) error {
	if r >= 0x20 && r <= 0x7E {
		err := try_scancode(r)
		if err == nil {
			return nil
		}
		if !errors.Is(err, err_quick_login_scancode_unmapped) {
			return err
		}
	}
	return try_unicode(r)
}

// send_modifier_chord 分步按下修饰键与主键，并用 defer 保证任何失败路径均释放修饰键，防止卡键。
func send_modifier_chord(
	mod_down func() bool,
	mod_up func() bool,
	key_down func() bool,
	key_up func() bool,
	hold_fn func(),
) error {
	if !mod_down() {
		return err_quick_login_send_input_blocked
	}
	defer func() {
		_ = mod_up()
	}()
	if !key_down() {
		return err_quick_login_send_input_blocked
	}
	if hold_fn != nil {
		hold_fn()
	}
	if !key_up() {
		return err_quick_login_send_input_blocked
	}
	return nil
}

// cursor_within_tolerance 判断当前物理光标坐标与目标屏幕坐标偏差是否在允许像素阈值内。
func cursor_within_tolerance(cur_x, cur_y, target_x, target_y, max_delta int) bool {
	dx := cur_x - target_x
	if dx < 0 {
		dx = -dx
	}
	dy := cur_y - target_y
	if dy < 0 {
		dy = -dy
	}
	return dx <= max_delta && dy <= max_delta
}

// send_wm_char_sequence 逐字发送 WM_CHAR，每字发送前均执行焦点控件复核（有效、句柄未变且属登录器 PID）。
func send_wm_char_sequence(
	ctx context.Context,
	text []byte,
	verify_focus func() error,
	send_rune func(rune) error,
	wait_between func(context.Context) error,
) error {
	for offset := 0; offset < len(text); {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err := verify_focus(); err != nil {
			return err
		}
		r, size := utf8.DecodeRune(text[offset:])
		if size <= 0 {
			break
		}
		offset += size
		if err := send_rune(r); err != nil {
			return err
		}
		if wait_between != nil {
			if err := wait_between(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}
