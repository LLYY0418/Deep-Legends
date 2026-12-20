package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Test_QuickLogin_helper_pipe_protocol_roundtrip 验证命名管道 NDJSON 协议编解码、管道名格式校验与凭据清零。
func Test_QuickLogin_helper_pipe_protocol_roundtrip(t *testing.T) {
	pipe_name, err := generate_quick_login_pipe_name()
	if err != nil {
		t.Fatalf("生成管道名失败: %v", err)
	}
	if !validate_quick_login_pipe_name(pipe_name) {
		t.Fatalf("生成的管道名未通过校验: %s", pipe_name)
	}
	for _, bad := range []string{"", "other-pipe-1234567890abcdef", "deep-legends-ql-short", `deep-legends-ql-..\escape`, "deep-legends-ql-ABCDEF0123456789"} {
		if validate_quick_login_pipe_name(bad) {
			t.Fatalf("非法管道名不应通过校验: %q", bad)
		}
	}

	var buf bytes.Buffer
	pw := new_quick_login_pipe_writer(&buf)
	orig := &quick_login_pipe_message{
		Type:           ql_pipe_msg_start,
		RunID:          42,
		TargetServerID: "hn10",
		Account:        []byte(test_fake_qq_account),
		Password:       []byte(test_fake_qq_password),
		Timeouts:       encode_helper_timeouts(fast_test_timeouts()),
	}
	if err := pw.write_msg(orig); err != nil {
		t.Fatalf("写入 start 消息失败: %v", err)
	}
	stage_st := quick_login_status{RunID: 42, Active: true, Stage: ql_stage_filling_account, Message: "正在填写 QQ 账号…"}
	if err := pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_stage, Status: &stage_st}); err != nil {
		t.Fatalf("写入 stage 消息失败: %v", err)
	}
	if err := pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_diag, Diag: map[string]any{"event": "quick_login_stage", "helper": true}}); err != nil {
		t.Fatalf("写入 diag 消息失败: %v", err)
	}
	if err := pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_cancel}); err != nil {
		t.Fatalf("写入 cancel 消息失败: %v", err)
	}

	br := bufio.NewReader(&buf)
	m1, err := read_quick_login_pipe_msg(br)
	if err != nil {
		t.Fatalf("读取 start 失败: %v", err)
	}
	if m1.Type != ql_pipe_msg_start || m1.RunID != 42 || m1.TargetServerID != "hn10" || string(m1.Account) != test_fake_qq_account || string(m1.Password) != test_fake_qq_password {
		t.Fatalf("start 消息解码不匹配: %+v", m1)
	}
	acct_ref := m1.Account
	pwd_ref := m1.Password
	m1.clear_secret()
	for _, b := range acct_ref {
		if b != 0 {
			t.Fatal("clear_secret 未清零账号字节")
		}
	}
	for _, b := range pwd_ref {
		if b != 0 {
			t.Fatal("clear_secret 未清零密码字节")
		}
	}

	m2, err := read_quick_login_pipe_msg(br)
	if err != nil || m2.Type != ql_pipe_msg_stage || m2.Status == nil || m2.Status.Stage != ql_stage_filling_account {
		t.Fatalf("stage 消息解码失败: msg=%+v err=%v", m2, err)
	}
	m3, err := read_quick_login_pipe_msg(br)
	if err != nil || m3.Type != ql_pipe_msg_diag || m3.Diag["helper"] != true {
		t.Fatalf("diag 消息解码失败: msg=%+v err=%v", m3, err)
	}
	m4, err := read_quick_login_pipe_msg(br)
	if err != nil || m4.Type != ql_pipe_msg_cancel {
		t.Fatalf("cancel 消息解码失败: msg=%+v err=%v", m4, err)
	}

	// 缺 type 的消息应被拒绝
	bad_br := bufio.NewReader(strings.NewReader("{}\n"))
	if _, err := read_quick_login_pipe_msg(bad_br); err == nil {
		t.Fatal("缺少 type 的消息应返回错误")
	}
}

// Test_QuickLogin_helper_peer_pid_validation 验证管道两端 PID 校验失败时严格拒绝。
func Test_QuickLogin_helper_peer_pid_validation(t *testing.T) {
	if err := validate_pipe_peer_pid(1234, 1234); err != nil {
		t.Fatalf("相同 PID 应通过校验: %v", err)
	}
	for _, tc := range [][2]uint32{{0, 1234}, {1234, 0}, {1234, 5678}} {
		if err := validate_pipe_peer_pid(tc[0], tc[1]); err == nil {
			t.Fatalf("PID 校验应拒绝 actual=%d expected=%d", tc[0], tc[1])
		}
	}
}

// make_full_login_fake_platform 构造可跑通登录→选大区→进大厅的假平台（用于验证助手端真实复用 FSM）。
func make_full_login_fake_platform(elevated bool) *fake_quick_login_platform {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	p.self_elevated_val = elevated
	p.self_elevated_known = true
	p.window.self_elevated = elevated
	p.window.target_elevated = true
	p.window.elevation_known = true
	p.window.found = false

	var phase atomic.Int32 // 0=未启动 1=首页 2=账密页 3=大区页
	p.on_launch = func(fp *fake_quick_login_platform) {
		fp.mu.Lock()
		fp.window.found = true
		fp.mu.Unlock()
		phase.Store(1)
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		switch phase.Load() {
		case 1:
			if region.x > 800 && region.y < 400 {
				return "QQ登录", []quick_login_ocr_word{{text: "QQ登录", rect: quick_login_rect{x: 1100, y: 330, w: 90, h: 30}}}, nil
			}
		case 2:
			if region.x > 800 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				p.mu.Lock()
				acct := p.typed_account
				p.mu.Unlock()
				return acct, nil, nil
			}
			if region.x > 800 && region.y < 400 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1050, y: 290, w: 70, h: 20}},
					{text: "QQ密码", rect: quick_login_rect{x: 1050, y: 355, w: 70, h: 20}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 90, h: 30}},
				}, nil
			}
		case 3:
			if region.y > 400 {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 510, w: 100, h: 28}},
					{text: "确认选择", rect: quick_login_rect{x: 870, y: 640, w: 100, h: 32}},
					{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 710, w: 90, h: 26}},
				}, nil
			}
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			pwd_box := tcls_roi_password_box.to_client_rect(1280, 800)
			paint_password_dots(&fp.frame, pwd_box, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		switch phase.Load() {
		case 1:
			phase.Store(2)
		case 2:
			if y > 550 {
				phase.Store(3)
			}
		case 3:
			if x >= 850 && x <= 990 && y >= 620 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}
	}
	return p
}

// Test_QuickLogin_helper_branch_selection 覆盖 AC1：
// 1. 未提权 + 登录器未运行 → 走提权助手，阶段推进到登录输入直至完成，诊断含 helper=true；
// 2. 未提权 + 登录器已运行且已提权 → 走提权助手；
// 3. 未提权 + 登录器已运行且未提权 → 维持进程内流程（不走助手）；
// 4. 本程序已提权 + 登录器未运行 → 维持进程内流程（helper=false）。
func Test_QuickLogin_helper_branch_selection(t *testing.T) {
	target, _ := find_quick_login_server("hn10")

	// 场景 1：未提权 + 登录器未运行 → 走助手，经管道驱动真实 FSM 推进到登录输入并完成
	t.Run("unprivileged_not_running_uses_helper", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = false
		p.self_elevated_val = false
		p.self_elevated_known = true
		p.helper_enabled = true

		p.on_run_helper = func(
			ctx context.Context,
			run_id uint64,
			srv quick_login_server,
			secret *quick_login_secret_bytes,
			timeouts quick_login_timeouts,
			reporter quick_login_stage_reporter,
		) (bool, quick_login_status, error) {
			parent_conn, helper_conn := net.Pipe()
			helper_done := make(chan error, 1)
			go func() {
				helper_done <- run_quick_login_helper_session(ctx, helper_conn, func() quick_login_platform {
					return make_full_login_fake_platform(true)
				})
			}()
			final_st, _, err := run_quick_login_parent_session(ctx, parent_conn, run_id, srv, secret, timeouts, reporter, p.notify_refresh)
			<-helper_done
			return false, final_st, err
		}

		var mu sync.Mutex
		var stages []string
		var diags []map[string]any
		fsm := new_quick_login_fsm(101, p, target, fast_test_timeouts(), func(st quick_login_status) {
			mu.Lock()
			stages = append(stages, st.Stage)
			mu.Unlock()
		}, func(ev map[string]any) {
			mu.Lock()
			diags = append(diags, ev)
			mu.Unlock()
		})

		st := fsm.run(context.Background(), &quick_login_secret_bytes{
			account:  []byte(test_fake_qq_account),
			password: []byte(test_fake_qq_password),
		})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("未提权走提权助手应登录成功: %+v", st)
		}
		if p.helper_calls != 1 {
			t.Fatalf("应调用提权助手 1 次，实际 %d", p.helper_calls)
		}
		mu.Lock()
		joined_stages := strings.Join(stages, ",")
		raw_diags, _ := json.Marshal(diags)
		mu.Unlock()
		if !strings.Contains(joined_stages, ql_stage_filling_account) || !strings.Contains(joined_stages, ql_stage_filling_password) {
			t.Fatalf("助手阶段未推进到登录输入: %s", joined_stages)
		}
		if !strings.Contains(string(raw_diags), `"helper":true`) {
			t.Fatalf("诊断事件应标记 helper=true: %s", raw_diags)
		}
		// AC4 顺带校验：诊断与状态均不得含测试账号或密码
		if strings.Contains(string(raw_diags), test_fake_qq_password) || strings.Contains(string(raw_diags), test_fake_qq_account) {
			t.Fatalf("诊断输出泄露敏感凭据: %s", raw_diags)
		}
	})

	// 场景 2：未提权 + 登录器已运行且已提权 → 走助手
	t.Run("unprivileged_existing_elevated_uses_helper", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = true
		p.window.self_elevated = false
		p.window.target_elevated = true
		p.window.elevation_known = true
		p.self_elevated_val = false
		p.self_elevated_known = true
		p.helper_enabled = true
		p.on_run_helper = func(_ context.Context, run_id uint64, srv quick_login_server, _ *quick_login_secret_bytes, _ quick_login_timeouts, _ quick_login_stage_reporter) (bool, quick_login_status, error) {
			return false, quick_login_status{RunID: run_id, Stage: ql_stage_done, Finished: true, Success: true, TargetServerID: srv.ID}, nil
		}
		fsm := new_quick_login_fsm(102, p, target, fast_test_timeouts(), nil, nil)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if p.helper_calls != 1 || !st.Success {
			t.Fatalf("登录器已提权时应走提权助手: helper_calls=%d st=%+v", p.helper_calls, st)
		}
	})

	// 场景 3：未提权 + 登录器已运行且未提权 → 不走助手
	t.Run("unprivileged_existing_standard_stays_in_process", func(t *testing.T) {
		var p *fake_quick_login_platform = make_full_login_fake_platform(false)
		p.window.found = true
		p.window.target_elevated = false
		p.window.elevation_known = true
		p.helper_enabled = true
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if region.y > 400 {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 510, w: 100, h: 28}},
					{text: "确认选择", rect: quick_login_rect{x: 870, y: 640, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_click = func(fp *fake_quick_login_platform, _, _ int) {
			fp.mu.Lock()
			fp.league_running = true
			fp.mu.Unlock()
		}
		fsm := new_quick_login_fsm(103, p, target, fast_test_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if p.helper_calls != 0 || !st.Success {
			t.Fatalf("双方未提权时不应走提权助手: helper_calls=%d st=%+v", p.helper_calls, st)
		}
	})

	// 场景 4：本程序已提权 + 登录器未运行 → 不走助手，诊断 helper=false
	t.Run("self_elevated_stays_in_process", func(t *testing.T) {
		var p *fake_quick_login_platform = make_full_login_fake_platform(true)
		p.helper_enabled = true
		var diag_mu sync.Mutex
		var diags []map[string]any
		fsm := new_quick_login_fsm(104, p, target, fast_test_timeouts(), nil, func(ev map[string]any) {
			diag_mu.Lock()
			diags = append(diags, ev)
			diag_mu.Unlock()
		})
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if p.helper_calls != 0 || !st.Success {
			t.Fatalf("本程序已提权时不应走提权助手: helper_calls=%d st=%+v", p.helper_calls, st)
		}
		diag_mu.Lock()
		raw, _ := json.Marshal(diags)
		diag_mu.Unlock()
		if !strings.Contains(string(raw), `"helper":false`) || !strings.Contains(string(raw), `"elevated":true`) {
			t.Fatalf("进程内已提权诊断字段异常: %s", raw)
		}
	})
}

// Test_QuickLogin_uac_1223_silent_terminal 覆盖 AC2：
// 启动助手 1223、拉起登录器 1223、UIPI 触发助手 1223 均进入静默终态，不弹提示。
func Test_QuickLogin_uac_1223_silent_terminal(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	assert_silent := func(t *testing.T, st quick_login_status) {
		t.Helper()
		if st.Stage != ql_stage_cancelled_silent || !st.Finished || st.Active || st.Success || st.NeedsUserAction || st.Message != "" {
			t.Fatalf("期望静默终态 (stage=cancelled_silent, finished=true, active=false, message='', needs_user=false)，实际: %+v", st)
		}
	}

	// 1. 启动提权助手 UAC 被拒（1223）
	t.Run("helper_uac_cancelled", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = false
		p.self_elevated_val = false
		p.self_elevated_known = true
		p.helper_enabled = true
		p.on_run_helper = func(_ context.Context, _ uint64, _ quick_login_server, _ *quick_login_secret_bytes, _ quick_login_timeouts, _ quick_login_stage_reporter) (bool, quick_login_status, error) {
			return true, quick_login_status{}, nil
		}
		fsm := new_quick_login_fsm(201, p, target, fast_test_timeouts(), nil, nil)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		assert_silent(t, st)
	})

	// 2. 拉起登录器 UAC 被拒（1223）
	t.Run("launch_tcls_uac_cancelled", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = false
		p.launch_cancelled = true
		fsm := new_quick_login_fsm(202, p, target, fast_test_timeouts(), nil, nil)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		assert_silent(t, st)
	})

	// 3. 进程内拉起后命中 UIPI 不匹配，尝试提权助手被拒 → 静默结束，不提示手动登录
	t.Run("uipi_fallback_helper_cancelled_silent", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = true
		p.window.self_elevated = false
		p.window.target_elevated = true
		p.window.elevation_known = true
		p.self_elevated_known = false // 让入口先走进程内，随后在 UIPI 处触发助手
		p.helper_enabled = true
		p.on_run_helper = func(_ context.Context, _ uint64, _ quick_login_server, _ *quick_login_secret_bytes, _ quick_login_timeouts, _ quick_login_stage_reporter) (bool, quick_login_status, error) {
			return true, quick_login_status{}, nil
		}
		var saw_uipi_msg atomic.Bool
		fsm := new_quick_login_fsm(203, p, target, fast_test_timeouts(), func(st quick_login_status) {
			if strings.Contains(st.Message, "手动完成登录") {
				saw_uipi_msg.Store(true)
			}
		}, nil)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		assert_silent(t, st)
		if saw_uipi_msg.Load() {
			t.Fatal("UIPI 不匹配且提权助手被拒时不得提示手动完成登录")
		}
	})
}

// Test_QuickLogin_wait_launcher_15min_and_exit_silent 覆盖 AC3：
// 使用假时钟验证 10 分钟仍等待、15 分钟超时结束、更新界面不报 step_timeout、进程全部退出静默结束。
func Test_QuickLogin_wait_launcher_15min_and_exit_silent(t *testing.T) {
	target, _ := find_quick_login_server("hn10")

	// 1. 登录器进程存活 10 分钟未出窗口仍在等（文案「等待登录器就绪…」），15 分钟后超时结束
	t.Run("alive_10min_still_waiting_15min_timeout", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = false
		p.tcls_process_alive_fn = func(_ *fake_quick_login_platform) (bool, bool) {
			return true, true
		}

		timeouts := default_quick_login_timeouts()
		timeouts.poll_interval = 30 * time.Second // 假时钟大步进加速 15 分钟验证

		var saw_waiting_msg atomic.Bool
		var checked_10min atomic.Bool
		fsm := new_quick_login_fsm(301, p, target, timeouts, func(st quick_login_status) {
			if st.Stage == ql_stage_waiting_window && st.Message == "等待登录器就绪…" {
				saw_waiting_msg.Store(true)
			}
		}, nil)
		clk := attach_fake_clock(fsm)
		start_time := clk.now()
		clk.on_wait = func(_ time.Duration, cur time.Time) {
			if cur.Sub(start_time) >= 10*time.Minute && cur.Sub(start_time) < 11*time.Minute {
				st := fsm.snapshot()
				if st.Active && st.Stage == ql_stage_waiting_window {
					checked_10min.Store(true)
				}
			}
		}

		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if !saw_waiting_msg.Load() {
			t.Fatal("等待阶段应显示文案「等待登录器就绪…」")
		}
		if !checked_10min.Load() {
			t.Fatal("登录器存活 10 分钟时应仍处于 waiting_window 等待状态")
		}
		if st.Stage != ql_stage_degraded_manual || st.DegradedReason != ql_degrade_window_timeout {
			t.Fatalf("15 分钟后应按 window_timeout 降级结束，实际: %+v", st)
		}
		if st.ElapsedMs < int64((15 * time.Minute).Milliseconds()) {
			t.Fatalf("等待时长不足 15 分钟: %dms", st.ElapsedMs)
		}
	})

	// 2. 窗口已出但画面为更新进度（screen_unknown）持续 10 分钟，不报 step_timeout，就绪后自动完成
	t.Run("updating_screen_waits_past_step_timeout_then_continues", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.tcls_process_alive_fn = func(_ *fake_quick_login_platform) (bool, bool) {
			return true, true
		}
		var ready atomic.Bool
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if !ready.Load() {
				// 模拟更新进度条画面（未识别出登录页）
				return "正在下载更新 45%", nil, nil
			}
			if region.y > 400 {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 510, w: 100, h: 28}},
					{text: "确认选择", rect: quick_login_rect{x: 870, y: 640, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_click = func(fp *fake_quick_login_platform, _, _ int) {
			fp.mu.Lock()
			fp.league_running = true
			fp.mu.Unlock()
		}

		timeouts := default_quick_login_timeouts()
		timeouts.poll_interval = 30 * time.Second
		timeouts.step_timeout = 10 * time.Second // 故意保持 10s step_timeout，验证不被更新等待耗尽

		fsm := new_quick_login_fsm(302, p, target, timeouts, nil, nil)
		clk := attach_fake_clock(fsm)
		start_time := clk.now()
		clk.on_wait = func(_ time.Duration, cur time.Time) {
			if cur.Sub(start_time) >= 10*time.Minute {
				ready.Store(true)
			}
		}

		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("更新 10 分钟后出现登录页应继续完成，不得报 step_timeout: %+v", st)
		}
	})

	// 3. 登录器进程全部退出 → 静默结束
	t.Run("launcher_process_exits_silently", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.window.found = false
		var ticks atomic.Int32
		p.tcls_process_alive_fn = func(_ *fake_quick_login_platform) (bool, bool) {
			// 前两次存活，第三次全部退出
			return ticks.Add(1) <= 2, true
		}

		fsm := new_quick_login_fsm(303, p, target, default_quick_login_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if st.Stage != ql_stage_cancelled_silent || !st.Finished || st.Active || st.Message != "" || st.NeedsUserAction {
			t.Fatalf("登录器进程全部退出应静默结束，实际: %+v", st)
		}
	})
}

// Test_QuickLogin_helper_session_cancel_and_disconnect 验证主程序取消与主程序断开时助手立即退出。
func Test_QuickLogin_helper_session_cancel_and_disconnect(t *testing.T) {
	target, _ := find_quick_login_server("hn10")

	t.Run("parent_cancel_stops_helper", func(t *testing.T) {
		parent_conn, helper_conn := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())

		var entered_wait atomic.Bool
		helper_done := make(chan error, 1)
		go func() {
			helper_done <- run_quick_login_helper_session(context.Background(), helper_conn, func() quick_login_platform {
				var p *fake_quick_login_platform = new_fake_quick_login_platform()
				p.window.found = false
				p.tcls_process_alive_fn = func(_ *fake_quick_login_platform) (bool, bool) {
					entered_wait.Store(true)
					return true, true
				}
				return p
			})
		}()

		rep := func_quick_login_reporter{
			on_status: func(st quick_login_status) {
				if st.Stage == ql_stage_waiting_window {
					cancel()
				}
			},
		}
		_, _, _ = run_quick_login_parent_session(
			ctx,
			parent_conn,
			401,
			target,
			&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
			fast_test_timeouts(),
			rep,
			nil,
		)
		wait_channel_signal(t, helper_done, "助手应在收到 cancel 后退出")
	})

	t.Run("parent_disconnect_stops_helper", func(t *testing.T) {
		parent_conn, helper_conn := net.Pipe()
		helper_done := make(chan error, 1)
		go func() {
			helper_done <- run_quick_login_helper_session(context.Background(), helper_conn, func() quick_login_platform {
				var p *fake_quick_login_platform = new_fake_quick_login_platform()
				p.window.found = false
				return p
			})
		}()

		// 读取助手发来的 ready 握手后写入 start，再直接关闭父端模拟主程序意外退出
		br := bufio.NewReader(parent_conn)
		_, _ = read_quick_login_pipe_msg(br)
		pw := new_quick_login_pipe_writer(parent_conn)
		_ = pw.write_msg(&quick_login_pipe_message{
			Type:           ql_pipe_msg_start,
			RunID:          402,
			TargetServerID: target.ID,
			Account:        []byte(test_fake_qq_account),
			Password:       []byte(test_fake_qq_password),
			Timeouts:       encode_helper_timeouts(fast_test_timeouts()),
		})
		_ = parent_conn.Close()
		wait_channel_signal(t, helper_done, "助手应在检测到管道断开后自行退出")
	})
}
