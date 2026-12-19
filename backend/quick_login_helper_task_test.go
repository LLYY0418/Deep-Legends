package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fake_quick_login_task_backend 模拟 Windows 计划任务后端，供 macOS 离线单测使用。
type fake_quick_login_task_backend struct {
	mu               sync.Mutex
	sid              string
	exe_path         string
	tasks            map[string]string
	register_calls   int
	run_calls        int
	delete_calls     int
	register_cancel  bool
	register_err     error
	run_err          error
	delete_cancel    bool
	delete_err       error
	last_registered  string
}

func new_fake_quick_login_task_backend(sid, exe_path string) *fake_quick_login_task_backend {
	return &fake_quick_login_task_backend{
		sid:      sid,
		exe_path: exe_path,
		tasks:    map[string]string{},
	}
}

func (b *fake_quick_login_task_backend) current_user_sid() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sid, nil
}

func (b *fake_quick_login_task_backend) current_executable_path() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exe_path, nil
}

func (b *fake_quick_login_task_backend) query_task_xml(task_name string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	xml_text, ok := b.tasks[task_name]
	return xml_text, ok, nil
}

func (b *fake_quick_login_task_backend) register_task_elevated(_ context.Context, task_name string, xml_utf16_le []byte) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.register_calls++
	if b.register_cancel {
		return true, nil
	}
	if b.register_err != nil {
		return false, b.register_err
	}
	decoded := decode_task_xml_bytes(xml_utf16_le)
	b.tasks[task_name] = decoded
	b.last_registered = decoded
	return false, nil
}

func (b *fake_quick_login_task_backend) run_task(_ context.Context, task_name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.run_calls++
	if b.run_err != nil {
		return b.run_err
	}
	if _, ok := b.tasks[task_name]; !ok {
		return errors.New("task not found")
	}
	return nil
}

func (b *fake_quick_login_task_backend) delete_task(_ context.Context, task_name string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delete_calls++
	if b.delete_cancel {
		return true, nil
	}
	if b.delete_err != nil {
		return false, b.delete_err
	}
	delete(b.tasks, task_name)
	return false, nil
}

// Test_QuickLogin_task_xml_generation 验证任务 XML 的 RunLevel、LogonType、动作路径、参数与零凭据约束。
func Test_QuickLogin_task_xml_generation(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	exe := `C:\Program Files\Deep Legends & Co\deep-legends.exe`

	task_name, err := quick_login_task_name_for_sid(sid)
	if err != nil {
		t.Fatalf("生成任务名失败: %v", err)
	}
	if task_name != "DeepLegendsQuickLoginHelper-S-1-5-21-1000-2000-3000-1001" {
		t.Fatalf("任务名不符合预期: %s", task_name)
	}

	raw_utf16, xml_str, err := build_quick_login_task_xml(sid, exe)
	if err != nil {
		t.Fatalf("生成任务 XML 失败: %v", err)
	}
	if len(raw_utf16) < 2 || raw_utf16[0] != 0xFF || raw_utf16[1] != 0xFE {
		t.Fatal("任务 XML 必须使用 UTF-16LE BOM 编码")
	}
	decoded := decode_task_xml_bytes(raw_utf16)
	if decoded != xml_str {
		t.Fatal("UTF-16LE 解码内容与原始 XML 不一致")
	}

	cmd, args, run_level, logon_type, ok := extract_task_xml_exec(decoded)
	if !ok {
		t.Fatalf("解析任务 XML 失败: %s", decoded)
	}
	if cmd != exe {
		t.Fatalf("动作路径不匹配: got=%q want=%q", cmd, exe)
	}
	if args != ql_helper_task_arg {
		t.Fatalf("动作参数不匹配: got=%q want=%q", args, ql_helper_task_arg)
	}
	if run_level != "HighestAvailable" {
		t.Fatalf("RunLevel 必须为 HighestAvailable，实际=%q", run_level)
	}
	if logon_type != "InteractiveToken" {
		t.Fatalf("LogonType 必须为 InteractiveToken，实际=%q", logon_type)
	}
	if strings.Contains(decoded, test_fake_qq_account) || strings.Contains(decoded, test_fake_qq_password) || strings.Contains(decoded, "--quick-login-helper=") {
		t.Fatalf("任务 XML 不得包含凭据或一次性管道参数: %s", decoded)
	}
}

// Test_QuickLogin_task_reregisters_on_exe_path_change 验证升级后 exe 路径变化会触发重新注册，路径不变则跳过注册。
func Test_QuickLogin_task_reregisters_on_exe_path_change(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	old_exe := `C:\Users\tester\AppData\Local\Programs\DeepLegends\v1\deep-legends.exe`
	new_exe := `C:\Users\tester\AppData\Local\Programs\DeepLegends\v2\deep-legends.exe`

	backend := new_fake_quick_login_task_backend(sid, old_exe)

	// 1. 首次不存在 → 注册
	name1, reg1, cancelled1, err := ensure_quick_login_helper_task(context.Background(), backend)
	if err != nil || cancelled1 || !reg1 || name1 == "" {
		t.Fatalf("首次注册失败: name=%q reg=%v cancelled=%v err=%v", name1, reg1, cancelled1, err)
	}
	if backend.register_calls != 1 {
		t.Fatalf("首次应注册 1 次，实际 %d", backend.register_calls)
	}

	// 2. 路径未变 → 不重复注册（零 UAC）
	_, reg2, cancelled2, err := ensure_quick_login_helper_task(context.Background(), backend)
	if err != nil || cancelled2 || reg2 {
		t.Fatalf("路径未变不应重复注册: reg=%v cancelled=%v err=%v", reg2, cancelled2, err)
	}
	if backend.register_calls != 1 {
		t.Fatalf("路径未变时 register_calls 应仍为 1，实际 %d", backend.register_calls)
	}

	// 3. 升级后 exe 路径变化 → 触发重新注册
	backend.mu.Lock()
	backend.exe_path = new_exe
	backend.mu.Unlock()
	_, reg3, cancelled3, err := ensure_quick_login_helper_task(context.Background(), backend)
	if err != nil || cancelled3 || !reg3 {
		t.Fatalf("路径变化后应重新注册: reg=%v cancelled=%v err=%v", reg3, cancelled3, err)
	}
	if backend.register_calls != 2 {
		t.Fatalf("路径变化后 register_calls 应为 2，实际 %d", backend.register_calls)
	}
	if !task_matches_current_exe(backend.last_registered, new_exe) {
		t.Fatalf("重注册后的任务 XML 未更新到新路径: %s", backend.last_registered)
	}
}

// Test_QuickLogin_task_fallback_to_runas_and_diag 验证任务失败回退 runas、1223 静默与 helper_launch 诊断字段。
func Test_QuickLogin_task_fallback_to_runas_and_diag(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	exe := `C:\Program Files\DeepLegends\deep-legends.exe`

	t.Run("task_run_failure_falls_back_to_runas", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe)
		runas_called := 0
		mode, cancelled, st, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(_ context.Context, _ string) (quick_login_status, error) {
				return quick_login_status{}, errors.New("schtasks run failed")
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called++
				return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
			},
		)
		if err != nil || cancelled || mode != ql_helper_launch_runas || runas_called != 1 || !st.Success {
			t.Fatalf("任务运行失败应回退 runas: mode=%q cancelled=%v runas_called=%d st=%+v err=%v", mode, cancelled, runas_called, st, err)
		}
	})

	t.Run("task_register_uac_cancelled_does_not_fallback_to_second_uac", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe)
		backend.register_cancel = true
		runas_called := 0
		mode, cancelled, _, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(_ context.Context, _ string) (quick_login_status, error) {
				t.Fatal("注册被拒时不应继续运行任务")
				return quick_login_status{}, nil
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called++
				return false, quick_login_status{}, nil
			},
		)
		if err != nil || !cancelled || mode != ql_helper_launch_task || runas_called != 0 {
			t.Fatalf("注册 UAC 被拒应静默取消且不再二次弹 runas: mode=%q cancelled=%v runas_called=%d err=%v", mode, cancelled, runas_called, err)
		}
	})

	t.Run("helper_launch_diag_propagated_over_pipe", func(t *testing.T) {
		target, _ := find_quick_login_server("hn10")
		for _, want_mode := range []string{ql_helper_launch_task, ql_helper_launch_runas} {
			parent_conn, helper_conn := net.Pipe()
			helper_done := make(chan error, 1)
			go func() {
				helper_done <- run_quick_login_helper_session(context.Background(), helper_conn, func() quick_login_platform {
					return make_full_login_fake_platform(true)
				})
			}()
			var diag_mu sync.Mutex
			var diags []map[string]any
			rep := func_quick_login_reporter{
				on_diag: func(ev map[string]any) {
					diag_mu.Lock()
					diags = append(diags, ev)
					diag_mu.Unlock()
				},
			}
			st, ok, err := run_quick_login_parent_session(
				context.Background(),
				parent_conn,
				501,
				target,
				&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
				fast_test_timeouts(),
				rep,
				nil,
				want_mode,
			)
			<-helper_done
			if err != nil || !ok || !st.Success {
				t.Fatalf("管道会话(%s)失败: ok=%v st=%+v err=%v", want_mode, ok, st, err)
			}
			diag_mu.Lock()
			raw, _ := json.Marshal(diags)
			diag_mu.Unlock()
			if !strings.Contains(string(raw), `"helper_launch":"`+want_mode+`"`) {
				t.Fatalf("诊断缺少 helper_launch=%s: %s", want_mode, raw)
			}
			if strings.Contains(string(raw), test_fake_qq_password) || strings.Contains(string(raw), test_fake_qq_account) {
				t.Fatalf("诊断泄露凭据: %s", raw)
			}
		}
	})
}

// Test_QuickLogin_helper_session_file_ttl_and_consume 验证会话文件 ≤30s 通过、>30s 过期拒绝、读取即删除且不含凭据。
func Test_QuickLogin_helper_session_file_ttl_and_consume(t *testing.T) {
	tmp_dir := t.TempDir()
	sess_path, err := quick_login_helper_session_path(tmp_dir)
	if err != nil {
		t.Fatalf("计算会话路径失败: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(sess_path), 0700); err != nil {
		t.Fatal(err)
	}

	pipe_name, err := generate_quick_login_pipe_name()
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)

	// 1. 合法 10s 内会话文件：读取成功且立即删除，内容不含凭据
	raw, err := encode_helper_session_file(pipe_name, 4321, t0)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("password")) || bytes.Contains(raw, []byte("account")) {
		t.Fatalf("会话文件不得包含任何凭据字段: %s", raw)
	}
	if err := os.WriteFile(sess_path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := read_and_consume_helper_session_file(sess_path, t0.Add(10*time.Second))
	if err != nil {
		t.Fatalf("10s 内会话文件应有效: %v", err)
	}
	if got.PipeName != pipe_name || got.ParentPID != 4321 {
		t.Fatalf("会话文件解析不匹配: %+v", got)
	}
	if _, stat_err := os.Stat(sess_path); !os.IsNotExist(stat_err) {
		t.Fatal("会话文件读取后必须立即删除")
	}

	// 2. 超过 30s 过期会话文件：严格拒绝且仍立即删除
	if err := os.WriteFile(sess_path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := read_and_consume_helper_session_file(sess_path, t0.Add(31*time.Second)); err == nil {
		t.Fatal("超过 30s 的会话文件必须拒绝")
	}
	if _, stat_err := os.Stat(sess_path); !os.IsNotExist(stat_err) {
		t.Fatal("过期会话文件拒绝后也必须立即删除")
	}

	// 3. 同路径比对校验（忽略大小写与斜杠，不同路径拒绝）
	if !same_executable_path(`C:\Program Files\DeepLegends\app.exe`, `c:/Program Files/DeepLegends/app.exe`) {
		t.Fatal("同一路径应匹配")
	}
	if same_executable_path(`C:\Program Files\DeepLegends\app.exe`, `C:\Temp\evil.exe`) {
		t.Fatal("不同路径必须拒绝")
	}
}

// Test_QuickLogin_api_toggle_and_clear_manage_helper_task 验证开启快捷登录触发注册、关闭开关和删除账号触发删除计划任务。
func Test_QuickLogin_api_toggle_and_clear_manage_helper_task(t *testing.T) {
	store_dir := t.TempDir()
	storage := &localStore{root: store_dir}
	a := &app{storage: storage}
	ctrl := a.ensure_quick_login()

	var ensure_cnt atomic.Int32
	var delete_cnt atomic.Int32
	ctrl.on_ensure_helper_task = func(_ context.Context) (bool, error) {
		ensure_cnt.Add(1)
		return false, nil
	}
	ctrl.on_delete_helper_task = func(_ context.Context) (bool, error) {
		delete_cnt.Add(1)
		return true, nil // 模拟用户拒绝 UAC 删除，仍应静默成功
	}

	// 1. 首次保存为 auto → 触发注册
	body1, _ := json.Marshal(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	})
	rec1 := httptest.NewRecorder()
	a.handle_quick_login_config(rec1, httptest.NewRequest(http.MethodPost, "/api/quick-login/config", bytes.NewReader(body1)))
	if rec1.Code != http.StatusOK || ensure_cnt.Load() != 1 || delete_cnt.Load() != 0 {
		t.Fatalf("首次开启快捷登录应触发 1 次任务注册: code=%d ensure=%d delete=%d", rec1.Code, ensure_cnt.Load(), delete_cnt.Load())
	}

	// 2. 关闭开关（切回 manual）→ 触发删除计划任务（即使 UAC 拒绝也静默返回 200）
	body2, _ := json.Marshal(quick_login_save_request{Mode: quick_login_mode_manual})
	rec2 := httptest.NewRecorder()
	a.handle_quick_login_config(rec2, httptest.NewRequest(http.MethodPost, "/api/quick-login/config", bytes.NewReader(body2)))
	if rec2.Code != http.StatusOK || delete_cnt.Load() != 1 {
		t.Fatalf("关闭快捷登录开关应触发删除计划任务: code=%d delete=%d", rec2.Code, delete_cnt.Load())
	}

	// 3. 删除已保存账号 → 触发删除计划任务
	rec3 := httptest.NewRecorder()
	a.handle_quick_login_credentials(rec3, httptest.NewRequest(http.MethodDelete, "/api/quick-login/credentials", nil))
	if rec3.Code != http.StatusOK || delete_cnt.Load() != 2 {
		t.Fatalf("清除已保存账号应触发删除计划任务: code=%d delete=%d", rec3.Code, delete_cnt.Load())
	}
}
