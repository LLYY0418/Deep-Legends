package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// 命名管道短名前缀，用于防路径注入校验。
	ql_helper_pipe_prefix = "deep-legends-ql-"
	// 管道单条 JSON 消息体积上限（64 KiB）。
	ql_helper_max_line_bytes = 64 * 1024
	// 主程序等待提权助手连接命名管道的默认超时。
	ql_helper_connect_timeout = 30 * time.Second
)

// 命名管道消息类型常量。
const (
	ql_pipe_msg_ready   = "ready"
	ql_pipe_msg_reject  = "reject"
	ql_pipe_msg_start   = "start"
	ql_pipe_msg_cancel  = "cancel"
	ql_pipe_msg_stage   = "stage"
	ql_pipe_msg_diag    = "diag"
	ql_pipe_msg_refresh = "refresh"
	ql_pipe_msg_done    = "done"
)

// quick_login_stage_reporter 定义快捷登录状态机阶段切换与诊断上报抽象，
// 让进程内模式与提权助手模式共用同一套 quick_login_fsm 逻辑。
type quick_login_stage_reporter interface {
	report_stage(st quick_login_status)
	report_diag(ev map[string]any)
}

type func_quick_login_reporter struct {
	on_status func(quick_login_status)
	on_diag   func(map[string]any)
}

func (r func_quick_login_reporter) report_stage(st quick_login_status) {
	if r.on_status != nil {
		r.on_status(st)
	}
}

func (r func_quick_login_reporter) report_diag(ev map[string]any) {
	if r.on_diag != nil {
		r.on_diag(ev)
	}
}

// quick_login_helper_capable 表示平台支持通过提权助手进程执行快捷登录。
type quick_login_helper_capable interface {
	can_run_elevated_helper() bool
	run_elevated_helper(
		ctx context.Context,
		run_id uint64,
		target_server quick_login_server,
		secret *quick_login_secret_bytes,
		timeouts quick_login_timeouts,
		reporter quick_login_stage_reporter,
	) (cancelled bool, final_status quick_login_status, err error)
}

// quick_login_helper_timeouts_wire 为通过命名管道传递给助手的超时配置（毫秒）。
type quick_login_helper_timeouts_wire struct {
	PollIntervalMs          int64 `json:"poll_interval_ms,omitempty"`
	ActionSettleMs          int64 `json:"action_settle_ms,omitempty"`
	PasswordVerifyWaitMs    int64 `json:"password_verify_wait_ms,omitempty"`
	LaunchWindowTimeoutMs   int64 `json:"launch_window_timeout_ms,omitempty"`
	LauncherAppearGraceMs   int64 `json:"launcher_appear_grace_ms,omitempty"`
	StepTimeoutMs           int64 `json:"step_timeout_ms,omitempty"`
	PCQQTimeoutMs           int64 `json:"pc_qq_timeout_ms,omitempty"`
	PauseTimeoutMs          int64 `json:"pause_timeout_ms,omitempty"`
	LeagueWaitTimeoutMs     int64 `json:"league_wait_timeout_ms,omitempty"`
	FocusRetryTimeoutMs     int64 `json:"focus_retry_timeout_ms,omitempty"`
	FocusStableIntervalMs   int64 `json:"focus_stable_interval_ms,omitempty"`
	FocusResumeStableMs     int64 `json:"focus_resume_stable_ms,omitempty"`
	ServerNameReadTimeoutMs int64 `json:"server_name_read_timeout_ms,omitempty"`
}

func encode_helper_timeouts(t quick_login_timeouts) *quick_login_helper_timeouts_wire {
	return &quick_login_helper_timeouts_wire{
		PollIntervalMs:          t.poll_interval.Milliseconds(),
		ActionSettleMs:          t.action_settle.Milliseconds(),
		PasswordVerifyWaitMs:    t.password_verify_wait.Milliseconds(),
		LaunchWindowTimeoutMs:   t.launch_window_timeout.Milliseconds(),
		LauncherAppearGraceMs:   t.launcher_appear_grace.Milliseconds(),
		StepTimeoutMs:           t.step_timeout.Milliseconds(),
		PCQQTimeoutMs:           t.pc_qq_timeout.Milliseconds(),
		PauseTimeoutMs:          t.pause_timeout.Milliseconds(),
		LeagueWaitTimeoutMs:     t.league_wait_timeout.Milliseconds(),
		FocusRetryTimeoutMs:     t.focus_retry_timeout.Milliseconds(),
		FocusStableIntervalMs:   t.focus_stable_interval.Milliseconds(),
		FocusResumeStableMs:     t.focus_resume_stable.Milliseconds(),
		ServerNameReadTimeoutMs: t.server_name_read_timeout.Milliseconds(),
	}
}

func decode_helper_timeouts(w *quick_login_helper_timeouts_wire) quick_login_timeouts {
	out := default_quick_login_timeouts()
	if w == nil {
		return out
	}
	if w.PollIntervalMs > 0 {
		out.poll_interval = time.Duration(w.PollIntervalMs) * time.Millisecond
	}
	if w.ActionSettleMs > 0 {
		out.action_settle = time.Duration(w.ActionSettleMs) * time.Millisecond
	}
	if w.PasswordVerifyWaitMs > 0 {
		out.password_verify_wait = time.Duration(w.PasswordVerifyWaitMs) * time.Millisecond
	}
	if w.LaunchWindowTimeoutMs > 0 {
		out.launch_window_timeout = time.Duration(w.LaunchWindowTimeoutMs) * time.Millisecond
	}
	if w.LauncherAppearGraceMs > 0 {
		out.launcher_appear_grace = time.Duration(w.LauncherAppearGraceMs) * time.Millisecond
	}
	if w.StepTimeoutMs > 0 {
		out.step_timeout = time.Duration(w.StepTimeoutMs) * time.Millisecond
	}
	if w.PCQQTimeoutMs > 0 {
		out.pc_qq_timeout = time.Duration(w.PCQQTimeoutMs) * time.Millisecond
	}
	if w.PauseTimeoutMs > 0 {
		out.pause_timeout = time.Duration(w.PauseTimeoutMs) * time.Millisecond
	}
	if w.LeagueWaitTimeoutMs > 0 {
		out.league_wait_timeout = time.Duration(w.LeagueWaitTimeoutMs) * time.Millisecond
	}
	if w.FocusRetryTimeoutMs > 0 {
		out.focus_retry_timeout = time.Duration(w.FocusRetryTimeoutMs) * time.Millisecond
	}
	if w.FocusStableIntervalMs > 0 {
		out.focus_stable_interval = time.Duration(w.FocusStableIntervalMs) * time.Millisecond
	}
	if w.FocusResumeStableMs > 0 {
		out.focus_resume_stable = time.Duration(w.FocusResumeStableMs) * time.Millisecond
	}
	if w.ServerNameReadTimeoutMs > 0 {
		out.server_name_read_timeout = time.Duration(w.ServerNameReadTimeoutMs) * time.Millisecond
	}
	return out
}

// quick_login_pipe_message 定义主程序与提权助手之间的 NDJSON 通信协议。
// Account 与 Password 仅在 start 消息中经本机受限命名管道传输一次，绝不落盘或写入日志。
type quick_login_pipe_message struct {
	Type           string                            `json:"type"`
	Reason         string                            `json:"reason,omitempty"`
	RunID          uint64                            `json:"run_id,omitempty"`
	TargetServerID string                            `json:"target_server_id,omitempty"`
	HelperLaunch   string                            `json:"helper_launch,omitempty"`
	Account        []byte                            `json:"account,omitempty"`
	Password       []byte                            `json:"password,omitempty"`
	Timeouts       *quick_login_helper_timeouts_wire `json:"timeouts,omitempty"`
	Status         *quick_login_status               `json:"status,omitempty"`
	Diag           map[string]any                    `json:"diag,omitempty"`
}

// clear_secret 立刻清零消息中的凭据字节切片。
func (m *quick_login_pipe_message) clear_secret() {
	if m == nil {
		return
	}
	clear(m.Account)
	clear(m.Password)
	m.Account = nil
	m.Password = nil
}

// generate_quick_login_pipe_name 生成含 128 位密码学随机串的本机命名管道短名。
func generate_quick_login_pipe_name() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return ql_helper_pipe_prefix + hex.EncodeToString(raw[:]), nil
}

// validate_quick_login_pipe_name 校验管道短名格式，防止路径穿越或伪造管道名。
func validate_quick_login_pipe_name(name string) bool {
	if !strings.HasPrefix(name, ql_helper_pipe_prefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, ql_helper_pipe_prefix)
	if len(suffix) < 16 || len(suffix) > 64 {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		ch := suffix[i]
		is_digit := ch >= '0' && ch <= '9'
		is_lower := ch >= 'a' && ch <= 'f'
		if !is_digit && !is_lower {
			return false
		}
	}
	return true
}

// validate_pipe_peer_pid 校验命名管道对端进程 PID 是否与预期一致。
func validate_pipe_peer_pid(actual_pid, expected_pid uint32) error {
	if expected_pid == 0 {
		return errors.New("expected peer pid is zero")
	}
	if actual_pid == 0 {
		return errors.New("actual peer pid is zero")
	}
	if actual_pid != expected_pid {
		return errors.New("pipe peer pid mismatch")
	}
	return nil
}

// quick_login_pipe_writer 提供线程安全的 NDJSON 写入器，写完敏感字节后立即清零序列化缓冲区。
type quick_login_pipe_writer struct {
	mu sync.Mutex
	w  io.Writer
}

func new_quick_login_pipe_writer(w io.Writer) *quick_login_pipe_writer {
	return &quick_login_pipe_writer{w: w}
}

func (pw *quick_login_pipe_writer) write_msg(msg *quick_login_pipe_message) error {
	if pw == nil || pw.w == nil || msg == nil {
		return errors.New("pipe writer unavailable")
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	defer clear(raw)
	if len(raw) > ql_helper_max_line_bytes {
		return errors.New("pipe message exceeds size limit")
	}
	buf := make([]byte, len(raw)+1)
	defer clear(buf)
	copy(buf, raw)
	buf[len(raw)] = '\n'

	pw.mu.Lock()
	defer pw.mu.Unlock()
	_, err = pw.w.Write(buf)
	return err
}

// read_quick_login_pipe_msg 从带长度限制的缓冲读取器中解析单条 NDJSON 消息，并立刻清零原始行缓冲。
func read_quick_login_pipe_msg(br *bufio.Reader) (*quick_login_pipe_message, error) {
	line, err := br.ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		clear(line)
		return nil, err
	}
	defer clear(line)
	if len(line) > ql_helper_max_line_bytes+1 {
		return nil, errors.New("pipe line exceeds size limit")
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, errors.New("empty pipe message")
	}
	var msg quick_login_pipe_message
	if dec_err := json.Unmarshal(trimmed, &msg); dec_err != nil {
		return nil, dec_err
	}
	if msg.Type == "" {
		msg.clear_secret()
		return nil, errors.New("pipe message missing type")
	}
	return &msg, nil
}

// pipe_quick_login_reporter 将助手进程内 FSM 的阶段切换和诊断事件经管道回传主程序。
type pipe_quick_login_reporter struct {
	writer *quick_login_pipe_writer
}

func (r *pipe_quick_login_reporter) report_stage(st quick_login_status) {
	st_copy := st
	_ = r.writer.write_msg(&quick_login_pipe_message{
		Type:   ql_pipe_msg_stage,
		Status: &st_copy,
	})
}

func (r *pipe_quick_login_reporter) report_diag(ev map[string]any) {
	_ = r.writer.write_msg(&quick_login_pipe_message{
		Type: ql_pipe_msg_diag,
		Diag: ev,
	})
}

// helper_refresh_platform_wrapper 在助手端包装平台实例，转发 notify_refresh 及可选的焦点探测与分方式键入能力。
type helper_refresh_platform_wrapper struct {
	quick_login_platform
	on_refresh func()
}

func (w *helper_refresh_platform_wrapper) notify_refresh() {
	if w.on_refresh != nil {
		w.on_refresh()
	}
	if w.quick_login_platform != nil {
		w.quick_login_platform.notify_refresh()
	}
}

func (w *helper_refresh_platform_wrapper) is_tcls_foreground(win quick_login_window_info) (bool, bool, string) {
	if ins, ok := w.quick_login_platform.(quick_login_focus_inspector); ok {
		return ins.is_tcls_foreground(win)
	}
	return w.quick_login_platform != nil && w.quick_login_platform.focus_tcls_window(win.hwnd), false, ""
}

func (w *helper_refresh_platform_wrapper) clear_focused_input_with_method(win quick_login_window_info, method quick_login_clear_method) error {
	if cp, ok := w.quick_login_platform.(quick_login_clear_input_platform); ok {
		return cp.clear_focused_input_with_method(win, method)
	}
	if w.quick_login_platform == nil {
		return errors.New("platform unavailable")
	}
	return w.quick_login_platform.clear_focused_input(win)
}

func (w *helper_refresh_platform_wrapper) type_text_with_method(ctx context.Context, win quick_login_window_info, method quick_login_input_method, text []byte, is_secret bool) error {
	if tp, ok := w.quick_login_platform.(quick_login_typed_input_platform); ok {
		return tp.type_text_with_method(ctx, win, method, text, is_secret)
	}
	if w.quick_login_platform == nil {
		return errors.New("platform unavailable")
	}
	return w.quick_login_platform.type_text_bytes(ctx, win, text, is_secret)
}

// reject_quick_login_helper_session 在助手自检失败（例如自身目录可被非管理员写入）时，
// 在接收任何凭据之前向父进程回报拒绝原因并立即关闭管道退出。
func reject_quick_login_helper_session(conn io.ReadWriteCloser, reason string) error {
	if conn == nil {
		return errors.New("helper pipe connection is nil")
	}
	defer conn.Close()
	pw := new_quick_login_pipe_writer(conn)
	return pw.write_msg(&quick_login_pipe_message{
		Type:   ql_pipe_msg_reject,
		Reason: reason,
	})
}

// run_quick_login_helper_session 在助手进程中运行单次管道会话：
// 1. 先向父进程发送 ready 握手（确保自检通过前父进程不会发送凭据）；
// 2. 读取 start 消息（含目标大区与一次性凭据）；
// 3. 启动后台协程监听 cancel 或管道断开（主程序退出/取消/断管均立刻触发 run_cancel 与可选 on_abort 2 秒兜底退出）；
// 4. 复用 quick_login_fsm 全流程并通过 pipe_quick_login_reporter 实时回传 stage/diag；
// 5. 正常完成后先将 done 送达父进程再标记完成并关闭管道，避免被兜底定时器误杀。
func run_quick_login_helper_session(
	ctx context.Context,
	conn io.ReadWriteCloser,
	platform_factory func() quick_login_platform,
	on_abort ...func(),
) error {
	if conn == nil {
		return errors.New("helper pipe connection is nil")
	}
	defer conn.Close()

	br := bufio.NewReaderSize(conn, 8192)
	pw := new_quick_login_pipe_writer(conn)

	if err := pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_ready}); err != nil {
		return err
	}

	// 若父进程在握手后失联未发送 start，5 秒内主动关闭管道避免助手进程僵死。
	start_received := make(chan struct{})
	go func() {
		defer recoverPanic("quick_login_helper.start_handshake_timeout")
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-start_received:
		case <-ctx.Done():
			_ = conn.Close()
		case <-timer.C:
			_ = conn.Close()
		}
	}()

	start_msg, err := read_quick_login_pipe_msg(br)
	close(start_received)
	if err != nil {
		return err
	}
	defer start_msg.clear_secret()
	if start_msg.Type != ql_pipe_msg_start {
		return errors.New("expected start message")
	}

	target_server, ok := find_quick_login_server(start_msg.TargetServerID)
	if !ok {
		return errors.New("invalid target server id")
	}

	// 将凭据拷贝到独立切片，随后立即清零 start_msg。
	acct := make([]byte, len(start_msg.Account))
	copy(acct, start_msg.Account)
	pwd := make([]byte, len(start_msg.Password))
	copy(pwd, start_msg.Password)
	start_msg.clear_secret()
	secret := &quick_login_secret_bytes{account: acct, password: pwd}
	defer secret.clear_all()

	timeouts := decode_helper_timeouts(start_msg.Timeouts)

	if platform_factory == nil {
		return errors.New("helper platform factory is nil")
	}
	base_platform := platform_factory()
	if closer, ok := base_platform.(interface{ close() }); ok {
		defer closer.close()
	}
	reporter := &pipe_quick_login_reporter{writer: pw}
	if reject_hook, ok := base_platform.(interface {
		set_trust_reject_reporter(func(source, file_name, reason string))
	}); ok {
		launch_mode := start_msg.HelperLaunch
		reject_hook.set_trust_reject_reporter(func(source, file_name, reason string) {
			ev := map[string]any{
				"event":           "quick_login_stage",
				"stage":           ql_stage_launching,
				"degraded_reason": ql_degrade_helper_launch_untrusted_target,
				"reject_reason":   reason,
				"file_name":       file_name,
				"launch_source":   source,
				"helper":          true,
			}
			if launch_mode == ql_helper_launch_task || launch_mode == ql_helper_launch_runas {
				ev["helper_launch"] = launch_mode
			}
			reporter.report_diag(ev)
		})
	}
	wrapped_platform := &helper_refresh_platform_wrapper{
		quick_login_platform: base_platform,
		on_refresh: func() {
			_ = pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_refresh})
		},
	}

	run_ctx, run_cancel := context.WithCancel(ctx)
	defer run_cancel()

	var session_done atomic.Bool
	trigger_abort := func() {
		for _, fn := range on_abort {
			if fn != nil {
				fn()
			}
		}
	}

	// 监听主程序发来的 cancel 指令或管道意外断开，立即中止状态机并触发 2 秒兜底退出回调。
	go func() {
		defer recoverPanic("quick_login_helper.watch_parent")
		for {
			msg, read_err := read_quick_login_pipe_msg(br)
			if read_err != nil {
				if !session_done.Load() {
					run_cancel()
					trigger_abort()
				}
				return
			}
			msg.clear_secret()
			if msg.Type == ql_pipe_msg_cancel {
				run_cancel()
				trigger_abort()
				return
			}
		}
	}()

	fsm := new_quick_login_fsm(start_msg.RunID, wrapped_platform, target_server, timeouts, nil, nil)
	fsm.in_helper = true
	if start_msg.HelperLaunch == ql_helper_launch_task || start_msg.HelperLaunch == ql_helper_launch_runas {
		fsm.helper_launch = start_msg.HelperLaunch
	}
	fsm.set_reporter(reporter)

	final_status := fsm.run(run_ctx, secret)
	final_copy := final_status
	// 先标记正常完成再写出 done，消除父进程读到 done 立刻关管导致 watch_parent 误触发 abort 的竞态；
	// 即使 write_msg 失败也会立即返回并退出助手进程，不会永久驻留。
	session_done.Store(true)
	if err := pw.write_msg(&quick_login_pipe_message{
		Type:   ql_pipe_msg_done,
		Status: &final_copy,
	}); err != nil {
		return err
	}
	return nil
}

// run_quick_login_parent_session 在主程序侧通过已校验对端 PID 的管道与提权助手通信：
// 发送 start（含一次性凭据），持续接收 stage/diag/refresh 直到 done 或管道断开；
// 若 ctx 被取消则向助手发送 cancel 并关闭管道。
func run_quick_login_parent_session(
	ctx context.Context,
	conn io.ReadWriteCloser,
	run_id uint64,
	target_server quick_login_server,
	secret *quick_login_secret_bytes,
	timeouts quick_login_timeouts,
	reporter quick_login_stage_reporter,
	on_refresh func(),
	helper_launch ...string,
) (quick_login_status, bool, error) {
	if conn == nil {
		return quick_login_status{}, false, errors.New("parent pipe connection is nil")
	}
	defer conn.Close()

	pw := new_quick_login_pipe_writer(conn)
	br := bufio.NewReaderSize(conn, 8192)

	launch_mode := ""
	if len(helper_launch) > 0 {
		launch_mode = helper_launch[0]
	}

	// 先等待助手自检通过并回报 ready，确认可信后才发送含凭据的 start 消息；
	// 若助手回报 reject（如 helper_untrusted_location），绝不发送凭据并立即返回错误触发回退。
	hello_msg, hello_err := read_quick_login_pipe_msg(br)
	if hello_err != nil {
		return quick_login_status{}, false, hello_err
	}
	hello_msg.clear_secret()
	if hello_msg.Type == ql_pipe_msg_reject {
		reason := strings.TrimSpace(hello_msg.Reason)
		if reason == "" {
			reason = "helper_rejected"
		}
		if reporter != nil {
			ev := map[string]any{
				"event":           "quick_login_stage",
				"stage":           ql_stage_launching,
				"degraded_reason": reason,
				"helper":          true,
			}
			if launch_mode == ql_helper_launch_task || launch_mode == ql_helper_launch_runas {
				ev["helper_launch"] = launch_mode
			}
			reporter.report_diag(ev)
		}
		if reason == ql_degrade_helper_untrusted_location {
			return quick_login_status{}, false, err_helper_untrusted_location
		}
		return quick_login_status{}, false, errors.New(reason)
	}
	if hello_msg.Type != ql_pipe_msg_ready {
		return quick_login_status{}, false, errors.New("unexpected helper handshake message")
	}

	var acct_copy, pwd_copy []byte
	if secret != nil {
		acct_copy = make([]byte, len(secret.account))
		copy(acct_copy, secret.account)
		pwd_copy = make([]byte, len(secret.password))
		copy(pwd_copy, secret.password)
	}
	start_msg := &quick_login_pipe_message{
		Type:           ql_pipe_msg_start,
		RunID:          run_id,
		TargetServerID: target_server.ID,
		HelperLaunch:   launch_mode,
		Account:        acct_copy,
		Password:       pwd_copy,
		Timeouts:       encode_helper_timeouts(timeouts),
	}
	write_err := pw.write_msg(start_msg)
	start_msg.clear_secret()
	if write_err != nil {
		// start 写入发生异常时无法排除对端已收到凭据的可能，保守标记 no_fallback 严禁回退 runas。
		return quick_login_status{}, false, wrap_task_failure_no_fallback("send_start", write_err)
	}

	// 监听 ctx 取消，向助手发送 cancel 并主动关闭连接以唤醒阻塞读。
	stop_watch := make(chan struct{})
	defer close(stop_watch)
	go func() {
		defer recoverPanic("quick_login_parent.watch_cancel")
		select {
		case <-ctx.Done():
			_ = pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_cancel})
			_ = conn.Close()
		case <-stop_watch:
		}
	}()

	var last_status quick_login_status
	has_done := false
	for {
		msg, err := read_quick_login_pipe_msg(br)
		if err != nil {
			if has_done {
				return last_status, true, nil
			}
			if ctx.Err() != nil {
				return last_status, false, ctx.Err()
			}
			// start 已发出后发生任何管道断开/异常，一律标记 no_fallback，严禁回退 runas 造成双助手或二次提交。
			return last_status, false, wrap_task_failure_no_fallback("session_after_start", err)
		}
		msg.clear_secret()
		switch msg.Type {
		case ql_pipe_msg_stage:
			if msg.Status != nil {
				last_status = *msg.Status
				if reporter != nil {
					reporter.report_stage(*msg.Status)
				}
			}
		case ql_pipe_msg_diag:
			if msg.Diag != nil && reporter != nil {
				reporter.report_diag(msg.Diag)
			}
		case ql_pipe_msg_refresh:
			if on_refresh != nil {
				on_refresh()
			}
		case ql_pipe_msg_done:
			if msg.Status != nil {
				last_status = *msg.Status
				has_done = true
				return last_status, true, nil
			}
		}
	}
}
