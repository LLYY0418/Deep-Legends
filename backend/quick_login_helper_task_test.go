package main

import (
	"bufio"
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

// fake_quick_login_task_backend 模拟 Windows 计划任务与管理员目录后端，供 macOS 离线单测使用。
type fake_quick_login_task_backend struct {
	mu               sync.Mutex
	sid              string
	exe_path         string
	program_files    string
	files            map[string]bool
	tasks            map[string]string
	register_calls   int
	run_calls        int
	end_calls        int
	delete_calls     int
	on_end           func(task_name string)
	register_cancel  bool
	register_err     error
	run_err          error
	delete_cancel    bool
	delete_err       error
	last_registered  string
	last_target_exe  string
	last_deleted_dir string
}

func new_fake_quick_login_task_backend(sid, exe_path, program_files string) *fake_quick_login_task_backend {
	return &fake_quick_login_task_backend{
		sid:           sid,
		exe_path:      exe_path,
		program_files: program_files,
		files:         map[string]bool{},
		tasks:         map[string]string{},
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

func (b *fake_quick_login_task_backend) program_files_dir() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.program_files, nil
}

func (b *fake_quick_login_task_backend) file_exists(path string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.files[strings.ToLower(normalize_windows_path(path))]
}

func (b *fake_quick_login_task_backend) query_task_xml(task_name string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	xml_text, ok := b.tasks[task_name]
	return xml_text, ok, nil
}

func (b *fake_quick_login_task_backend) install_helper_and_register_task(
	_ context.Context,
	task_name, _, target_helper_exe string,
	xml_utf16_le []byte,
) (bool, error) {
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
	b.last_target_exe = target_helper_exe
	b.files[strings.ToLower(normalize_windows_path(target_helper_exe))] = true
	if root, err := quick_login_helper_root_dir(b.program_files); err == nil {
		b.files[strings.ToLower(normalize_windows_path(root))] = true
	}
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

func (b *fake_quick_login_task_backend) end_task(_ context.Context, task_name string) {
	b.mu.Lock()
	b.end_calls++
	cb := b.on_end
	b.mu.Unlock()
	if cb != nil {
		cb(task_name)
	}
}

func (b *fake_quick_login_task_backend) delete_task_and_helper_dir(_ context.Context, task_name, helper_root_dir string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delete_calls++
	b.last_deleted_dir = helper_root_dir
	if b.delete_cancel {
		return true, nil
	}
	if b.delete_err != nil {
		return false, b.delete_err
	}
	delete(b.tasks, task_name)
	b.files = map[string]bool{}
	return false, nil
}

// Test_QuickLogin_task_xml_points_to_program_files_copy 验证任务 XML 动作路径必须位于 ProgramFiles 副本目录，
// 绝不位于用户可写的 LOCALAPPDATA 目录，且包含 RunLevel=HighestAvailable、LogonType=InteractiveToken 且不含凭据。
func Test_QuickLogin_task_xml_points_to_program_files_copy(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	local_exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\resources\backend.exe`
	program_files := `C:\Program Files`
	backend := new_fake_quick_login_task_backend(sid, local_exe, program_files)

	task_name, reg_now, cancelled, err := ensure_quick_login_helper_task(context.Background(), backend)
	if err != nil || cancelled || !reg_now {
		t.Fatalf("首次安装副本并注册任务失败: task=%q reg=%v cancelled=%v err=%v", task_name, reg_now, cancelled, err)
	}
	cmd, args, run_level, logon_type, ok := extract_task_xml_exec(backend.last_registered)
	if !ok {
		t.Fatalf("解析任务 XML 失败: %s", backend.last_registered)
	}
	want_copy, _ := quick_login_helper_copy_path(program_files, quick_login_helper_protocol_version)
	if !same_executable_path(cmd, want_copy) {
		t.Fatalf("任务动作必须指向 ProgramFiles 管理员副本 %q，实际 %q", want_copy, cmd)
	}
	if strings.Contains(strings.ToLower(cmd), `\appdata\local\`) {
		t.Fatalf("任务动作路径严禁指向 LOCALAPPDATA 可写目录: %q", cmd)
	}
	if args != ql_helper_task_arg || run_level != "HighestAvailable" || logon_type != "InteractiveToken" {
		t.Fatalf("任务 XML 关键属性异常: args=%q run_level=%q logon_type=%q", args, run_level, logon_type)
	}
	if strings.Contains(backend.last_registered, test_fake_qq_account) || strings.Contains(backend.last_registered, test_fake_qq_password) {
		t.Fatal("任务 XML 不得包含任何凭据")
	}
}

// Test_QuickLogin_task_version_gating 验证：
// 1. 协议版本相同 + 主程序路径变化（升级）→ 不重注册（零 UAC）；
// 2. 协议版本变化 → 重新复制副本并注册新版本路径。
func Test_QuickLogin_task_version_gating(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	old_exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\v1\backend.exe`
	new_exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\v2\backend.exe`
	program_files := `C:\Program Files`
	backend := new_fake_quick_login_task_backend(sid, old_exe, program_files)

	// 1. 首次注册协议版本 1
	_, reg1, cancelled1, err := ensure_quick_login_helper_task_for_version(context.Background(), backend, 1)
	if err != nil || cancelled1 || !reg1 || backend.register_calls != 1 {
		t.Fatalf("版本 1 首次注册失败: reg=%v cancelled=%v calls=%d err=%v", reg1, cancelled1, backend.register_calls, err)
	}

	// 2. 主程序升级换了路径，但协议版本仍为 1 → 绝不重注册
	backend.mu.Lock()
	backend.exe_path = new_exe
	backend.mu.Unlock()
	_, reg2, cancelled2, err := ensure_quick_login_helper_task_for_version(context.Background(), backend, 1)
	if err != nil || cancelled2 || reg2 || backend.register_calls != 1 {
		t.Fatalf("协议版本相同且主程序路径变化时不应重注册: reg=%v cancelled=%v calls=%d err=%v", reg2, cancelled2, backend.register_calls, err)
	}

	// 3. 协议版本升级为 2 → 触发重新复制与注册
	_, reg3, cancelled3, err := ensure_quick_login_helper_task_for_version(context.Background(), backend, 2)
	if err != nil || cancelled3 || !reg3 || backend.register_calls != 2 {
		t.Fatalf("协议版本升级后应重新注册: reg=%v cancelled=%v calls=%d err=%v", reg3, cancelled3, backend.register_calls, err)
	}
	want_v2, _ := quick_login_helper_copy_path(program_files, 2)
	if !task_matches_helper_copy(backend.last_registered, want_v2) {
		t.Fatalf("重注册后的任务未指向协议版本 2 副本 %q: %s", want_v2, backend.last_registered)
	}
}

// Test_QuickLogin_helper_untrusted_location_rejected_and_falls_back 验证：
// 1. 目录 DACL 允许非管理员写入时严格判定不可信；
// 2. 助手回报 helper_untrusted_location 时父进程不发送凭据、记录诊断并自动回退 runas。
func Test_QuickLogin_helper_untrusted_location_rejected_and_falls_back(t *testing.T) {
	// 1. DACL 判定单测
	trusted_aces := []helper_acl_entry{
		{trustee_sid: "S-1-5-18", access_mask: 0x10000000, is_allow: true},     // SYSTEM GA
		{trustee_sid: "S-1-5-32-544", access_mask: 0x10000000, is_allow: true}, // Administrators GA
		{trustee_sid: "S-1-5-32-545", access_mask: 0x001200A9, is_allow: true}, // Users RX (只读执行)
	}
	if !is_helper_dir_dacl_trusted(trusted_aces) {
		t.Fatal("仅 SYSTEM/Administrators 可写、Users 只读执行的目录应判定为可信")
	}
	untrusted_user_write := append([]helper_acl_entry{}, trusted_aces...)
	untrusted_user_write = append(untrusted_user_write, helper_acl_entry{
		trustee_sid: "S-1-5-21-1000-2000-3000-1001",
		access_mask: 0x00000002, // FILE_WRITE_DATA
		is_allow:    true,
	})
	if is_helper_dir_dacl_trusted(untrusted_user_write) {
		t.Fatal("允许普通用户写入的目录必须拒绝")
	}
	untrusted_everyone := []helper_acl_entry{
		{trustee_sid: "S-1-5-32-544", access_mask: 0x10000000, is_allow: true},
		{trustee_sid: "S-1-1-0", access_mask: 0x40000000, is_allow: true}, // Everyone GENERIC_WRITE
	}
	if is_helper_dir_dacl_trusted(untrusted_everyone) {
		t.Fatal("允许 Everyone 写入的目录必须拒绝")
	}
	if is_helper_dir_dacl_trusted(nil) {
		t.Fatal("空 DACL 必须拒绝")
	}

	// 2. 管道握手拒绝 + 回退 runas 联调
	sid := "S-1-5-21-1000-2000-3000-1001"
	backend := new_fake_quick_login_task_backend(sid, `C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`, `C:\Program Files`)
	target, _ := find_quick_login_server("hn10")
	var diag_mu sync.Mutex
	var diags []map[string]any
	rep := func_quick_login_reporter{
		on_diag: func(ev map[string]any) {
			diag_mu.Lock()
			diags = append(diags, ev)
			diag_mu.Unlock()
		},
	}

	var runas_called atomic.Int32
	mode, cancelled, st, err := run_helper_with_task_fallback(
		context.Background(),
		backend,
		func(ctx context.Context, _ string) (quick_login_status, error) {
			parent_conn, helper_conn := net.Pipe()
			go func() {
				_ = reject_quick_login_helper_session(helper_conn, ql_degrade_helper_untrusted_location)
			}()
			got_st, _, sess_err := run_quick_login_parent_session(
				ctx,
				parent_conn,
				601,
				target,
				&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
				fast_test_timeouts(),
				rep,
				nil,
				ql_helper_launch_task,
			)
			if !errors.Is(sess_err, err_helper_untrusted_location) {
				t.Errorf("期望 err_helper_untrusted_location，实际 %v", sess_err)
			}
			return got_st, sess_err
		},
		func(_ context.Context) (bool, quick_login_status, error) {
			runas_called.Add(1)
			return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
		},
	)
	if err != nil || cancelled || mode != ql_helper_launch_runas || runas_called.Load() != 1 || !st.Success {
		t.Fatalf("不可信目录拒绝后应回退 runas: mode=%q cancelled=%v runas_called=%d st=%+v err=%v", mode, cancelled, runas_called.Load(), st, err)
	}
	diag_mu.Lock()
	raw, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if !strings.Contains(string(raw), ql_degrade_helper_untrusted_location) {
		t.Fatalf("诊断未记录 helper_untrusted_location: %s", raw)
	}
	if strings.Contains(string(raw), test_fake_qq_password) || strings.Contains(string(raw), test_fake_qq_account) {
		t.Fatalf("诊断泄露凭据: %s", raw)
	}
}

// Test_QuickLogin_trusted_parent_executable_validation 验证父进程安装目录路径校验与同用户 SID 校验。
func Test_QuickLogin_trusted_parent_executable_validation(t *testing.T) {
	user_sid := "S-1-5-21-1000-2000-3000-1001"
	other_sid := "S-1-5-21-1000-2000-3000-1002"
	local_app_data := `C:\Users\tester\AppData\Local`
	custom_install := `D:\Games\Deep Legends`

	// 1. 默认用户安装目录下的主程序 + 同 SID → 通过
	if !is_trusted_parent_executable(
		`C:\Users\tester\AppData\Local\Programs\Deep Legends\resources\backend.exe`,
		user_sid, user_sid, local_app_data, nil,
	) {
		t.Fatal("默认用户安装目录下的主程序应通过校验")
	}
	// 2. 注册表自定义安装目录下的主程序 + 同 SID → 通过
	if !is_trusted_parent_executable(
		`D:\Games\Deep Legends\backend.exe`,
		user_sid, user_sid, local_app_data, []string{custom_install},
	) {
		t.Fatal("自定义安装目录下的主程序应通过校验")
	}
	// 3. 不同用户 SID → 拒绝
	if is_trusted_parent_executable(
		`C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`,
		other_sid, user_sid, local_app_data, nil,
	) {
		t.Fatal("不同用户 SID 的父进程必须拒绝")
	}
	// 4. 非安装目录的恶意程序或目录穿越 → 拒绝
	for _, bad_exe := range []string{
		`C:\Users\tester\Downloads\evil.exe`,
		`C:\Users\tester\AppData\Local\Programs\Deep LegendsEvil\backend.exe`,
		`C:\Users\tester\AppData\Local\Programs\Deep Legends\..\evil.exe`,
		`C:\Program Files\DeepLegends\QuickLoginHelper\1\helper.exe`,
	} {
		if is_trusted_parent_executable(bad_exe, user_sid, user_sid, local_app_data, []string{custom_install}) {
			t.Fatalf("非用户安装目录父进程必须拒绝: %q", bad_exe)
		}
	}
}

// Test_QuickLogin_task_fallback_to_runas_and_diag 验证任务失败回退 runas、1223 静默与 helper_launch 诊断字段。
func Test_QuickLogin_task_fallback_to_runas_and_diag(t *testing.T) {
	sid := "S-1-5-21-1000-2000-3000-1001"
	exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`

	t.Run("task_run_failure_falls_back_to_runas", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe, `C:\Program Files`)
		var runas_called atomic.Int32
		mode, cancelled, st, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(_ context.Context, _ string) (quick_login_status, error) {
				return quick_login_status{}, errors.New("schtasks run failed")
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called.Add(1)
				return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
			},
		)
		if err != nil || cancelled || mode != ql_helper_launch_runas || runas_called.Load() != 1 || !st.Success {
			t.Fatalf("任务运行失败应回退 runas: mode=%q cancelled=%v runas_called=%d st=%+v err=%v", mode, cancelled, runas_called.Load(), st, err)
		}
	})

	t.Run("task_register_uac_cancelled_does_not_fallback_to_second_uac", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe, `C:\Program Files`)
		backend.register_cancel = true
		var runas_called atomic.Int32
		mode, cancelled, _, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(_ context.Context, _ string) (quick_login_status, error) {
				t.Fatal("注册被拒时不应继续运行任务")
				return quick_login_status{}, nil
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called.Add(1)
				return false, quick_login_status{}, nil
			},
		)
		if err != nil || !cancelled || mode != ql_helper_launch_task || runas_called.Load() != 0 {
			t.Fatalf("注册 UAC 被拒应静默取消且不再二次弹 runas: mode=%q cancelled=%v runas_called=%d err=%v", mode, cancelled, runas_called.Load(), err)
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

	// 超过 30s 过期会话文件：严格拒绝且立即删除
	if err := os.WriteFile(sess_path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := read_and_consume_helper_session_file(sess_path, t0.Add(31*time.Second)); err == nil {
		t.Fatal("超过 30s 的会话文件必须拒绝")
	}
	if _, stat_err := os.Stat(sess_path); !os.IsNotExist(stat_err) {
		t.Fatal("过期会话文件拒绝后也必须立即删除")
	}
}

// Test_QuickLogin_api_toggle_and_clear_manage_helper_task 验证开启快捷登录触发注册、关闭开关和删除账号触发删除计划任务及管理员目录。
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
		return true, nil
	}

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

	body2, _ := json.Marshal(quick_login_save_request{Mode: quick_login_mode_manual})
	rec2 := httptest.NewRecorder()
	a.handle_quick_login_config(rec2, httptest.NewRequest(http.MethodPost, "/api/quick-login/config", bytes.NewReader(body2)))
	if rec2.Code != http.StatusOK || delete_cnt.Load() != 1 {
		t.Fatalf("关闭快捷登录开关应触发删除计划任务与副本目录: code=%d delete=%d", rec2.Code, delete_cnt.Load())
	}

	rec3 := httptest.NewRecorder()
	a.handle_quick_login_credentials(rec3, httptest.NewRequest(http.MethodDelete, "/api/quick-login/credentials", nil))
	if rec3.Code != http.StatusOK || delete_cnt.Load() != 2 {
		t.Fatalf("清除已保存账号应触发删除计划任务与副本目录: code=%d delete=%d", rec3.Code, delete_cnt.Load())
	}

	// 验证 delete_quick_login_helper_task 会把 ProgramFiles\DeepLegends\QuickLoginHelper 一并传入清理
	backend := new_fake_quick_login_task_backend("S-1-5-21-1000-2000-3000-1001", `C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`, `C:\Program Files`)
	_, _, _, _ = ensure_quick_login_helper_task(context.Background(), backend)
	cancelled, err := delete_quick_login_helper_task(context.Background(), backend)
	if err != nil || cancelled || backend.delete_calls != 1 {
		t.Fatalf("删除任务与副本目录失败: cancelled=%v calls=%d err=%v", cancelled, backend.delete_calls, err)
	}
	if !same_executable_path(backend.last_deleted_dir, `C:\Program Files\DeepLegends\QuickLoginHelper`) {
		t.Fatalf("未传递管理员副本根目录进行删除: %q", backend.last_deleted_dir)
	}
}

// Test_QuickLogin_t12_task_stop_existing_protocol_v2_and_fallback_diag 覆盖 T12 F、G：
// 1. 协议版本已升为 2，新生成的任务 XML 使用 MultipleInstancesPolicy=StopExisting；
// 2. 旧版 IgnoreNew 任务 XML 不通过 task_matches_helper_copy，确保触发升级重注册；
// 3. schtasks 运行中状态识别（英文 Running / 中文 正在运行）；
// 4. 任务失败回退 runas 时，回调上报脱敏的 stage 与 category，绝不透出包含用户名的路径。
func Test_QuickLogin_t12_task_stop_existing_protocol_v2_and_fallback_diag(t *testing.T) {
	if quick_login_helper_protocol_version != 2 {
		t.Fatalf("协议版本应为 2，实际=%d", quick_login_helper_protocol_version)
	}
	sid := "S-1-5-21-1000-2000-3000-1001"
	v2_exe := `C:\Program Files\DeepLegends\QuickLoginHelper\2\helper.exe`
	_, xml_str, err := build_quick_login_task_xml(sid, v2_exe)
	if err != nil {
		t.Fatalf("生成任务 XML 失败: %v", err)
	}
	if !strings.Contains(xml_str, "<MultipleInstancesPolicy>StopExisting</MultipleInstancesPolicy>") {
		t.Fatalf("任务 XML 未设置 StopExisting: %s", xml_str)
	}
	if !task_matches_helper_copy(xml_str, v2_exe) {
		t.Fatal("合法 v2 StopExisting XML 未通过校验")
	}
	legacy_xml := strings.Replace(xml_str, "StopExisting", "IgnoreNew", 1)
	if task_matches_helper_copy(legacy_xml, v2_exe) {
		t.Fatal("旧 IgnoreNew 策略 XML 不应通过校验")
	}

	backend := new_fake_quick_login_task_backend(sid, `C:\Users\secret_alice\AppData\Local\Programs\Deep Legends\backend.exe`, `C:\Program Files`)
	var diag_mu sync.Mutex
	var got_stage, got_cat string
	var order_mu sync.Mutex
	var order []string
	backend.on_end = func(_ string) {
		order_mu.Lock()
		order = append(order, "end_task")
		order_mu.Unlock()
	}
	// 模拟连接超时后关闭旧管道，确保迟到旧助手连不上且回退 runas 前先结束旧任务
	parent_conn, late_helper_conn := net.Pipe()
	mode, cancelled, st, err := run_helper_with_task_fallback(
		context.Background(),
		backend,
		func(_ context.Context, _ string) (quick_login_status, error) {
			_ = parent_conn.Close()
			return quick_login_status{}, wrap_task_failure("connect_pipe", errors.New(`timed out waiting for C:\Users\secret_alice\helper.exe`))
		},
		func(_ context.Context) (bool, quick_login_status, error) {
			order_mu.Lock()
			order = append(order, "runas")
			order_mu.Unlock()
			return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
		},
		func(stage, category string) {
			diag_mu.Lock()
			got_stage = stage
			got_cat = category
			diag_mu.Unlock()
		},
	)
	if err != nil || cancelled || mode != ql_helper_launch_runas || !st.Success {
		t.Fatalf("回退 runas 异常: mode=%q cancelled=%v st=%+v err=%v", mode, cancelled, st, err)
	}
	// 迟到旧助手向已关闭旧管道发 ready 必须被拒，无法拿到凭据
	pw_late := new_quick_login_pipe_writer(late_helper_conn)
	if write_err := pw_late.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_ready}); write_err == nil {
		t.Fatal("旧管道关闭后迟到助手不应能写入消息")
	}
	_ = late_helper_conn.Close()

	order_mu.Lock()
	got_order := strings.Join(order, "->")
	order_mu.Unlock()
	if got_order != "end_task->runas" {
		t.Fatalf("连接超时回退 runas 前必须先结束旧任务，实际顺序=%q", got_order)
	}
	diag_mu.Lock()
	s, c := got_stage, got_cat
	diag_mu.Unlock()
	if s != "connect_pipe" || c != "timeout" {
		t.Fatalf("回退诊断阶段/类别错误: stage=%q category=%q", s, c)
	}
	if strings.Contains(s+c, "secret_alice") || strings.Contains(s+c, `C:\`) {
		t.Fatalf("回退诊断泄露路径或用户名: stage=%q category=%q", s, c)
	}
}

// Test_QuickLogin_t12_rework_no_fallback_after_start_and_abort_watchdog 覆盖返工项 2、4：
// 1. 已向助手发出 start（凭据已送出）后管道断开，严禁回退 runas 或自动重跑；
// 2. 助手收到 cancel 与父端断管均触发 2 秒兜底退出回调；正常完成时先送达 done 且不触发兜底退出误杀。
func Test_QuickLogin_t12_rework_no_fallback_after_start_and_abort_watchdog(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	sid := "S-1-5-21-1000-2000-3000-1001"
	exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`

	t.Run("disconnect_after_start_never_falls_back_to_runas", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe, `C:\Program Files`)
		var runas_called atomic.Int32

		mode, cancelled, _, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(ctx context.Context, _ string) (quick_login_status, error) {
				parent_conn, helper_conn := net.Pipe()
				// 助手端发 ready，读走 start 后立即断管，模拟已拿到凭据后中途异常
				go func() {
					defer helper_conn.Close()
					pw := new_quick_login_pipe_writer(helper_conn)
					_ = pw.write_msg(&quick_login_pipe_message{Type: ql_pipe_msg_ready})
					br := bufio.NewReader(helper_conn)
					msg, rerr := read_quick_login_pipe_msg(br)
					if rerr == nil {
						msg.clear_secret()
					}
				}()
				st, _, sess_err := run_quick_login_parent_session(
					ctx,
					parent_conn,
					601,
					target,
					&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
					fast_test_timeouts(),
					nil,
					nil,
					ql_helper_launch_task,
				)
				return st, sess_err
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called.Add(1)
				return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
			},
		)
		if err == nil {
			t.Fatal("已发 start 后管道断开应返回失败错误")
		}
		if runas_called.Load() != 0 {
			t.Fatalf("已发 start 后严禁回退 runas，实际 runas_called=%d", runas_called.Load())
		}
		if cancelled || mode != ql_helper_launch_task {
			t.Fatalf("结果状态异常: mode=%q cancelled=%v", mode, cancelled)
		}
	})

	t.Run("cancel_and_disconnect_arm_abort_watchdog_normal_does_not", func(t *testing.T) {
		// 1. 收到 cancel 触发 on_abort
		parent1, helper1 := net.Pipe()
		ctx1, cancel1 := context.WithCancel(context.Background())
		var abort1 atomic.Int32
		done1 := make(chan error, 1)
		go func() {
			done1 <- run_quick_login_helper_session(context.Background(), helper1, func() quick_login_platform {
				var p *fake_quick_login_platform = new_fake_quick_login_platform()
				p.window.found = false
				return p
			}, func() { abort1.Add(1) })
		}()
		_, _, _ = run_quick_login_parent_session(
			ctx1,
			parent1,
			602,
			target,
			&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
			fast_test_timeouts(),
			func_quick_login_reporter{
				on_status: func(st quick_login_status) {
					if st.Stage == ql_stage_waiting_window {
						cancel1()
					}
				},
			},
			nil,
		)
		wait_channel_signal(t, done1, "cancel 路径助手应退出")
		if abort1.Load() == 0 {
			t.Fatal("收到 cancel 时必须触发 2 秒兜底退出回调")
		}

		// 2. 父端断管触发 on_abort
		parent2, helper2 := net.Pipe()
		var abort2 atomic.Int32
		done2 := make(chan error, 1)
		go func() {
			done2 <- run_quick_login_helper_session(context.Background(), helper2, func() quick_login_platform {
				var p *fake_quick_login_platform = new_fake_quick_login_platform()
				p.window.found = false
				return p
			}, func() { abort2.Add(1) })
		}()
		br2 := bufio.NewReader(parent2)
		_, _ = read_quick_login_pipe_msg(br2)
		pw2 := new_quick_login_pipe_writer(parent2)
		_ = pw2.write_msg(&quick_login_pipe_message{
			Type:           ql_pipe_msg_start,
			RunID:          603,
			TargetServerID: target.ID,
			Account:        []byte(test_fake_qq_account),
			Password:       []byte(test_fake_qq_password),
			Timeouts:       encode_helper_timeouts(fast_test_timeouts()),
		})
		_ = parent2.Close()
		wait_channel_signal(t, done2, "断管路径助手应退出")
		if abort2.Load() == 0 {
			t.Fatal("父端主动断管时必须触发 2 秒兜底退出回调")
		}

		// 3. 正常完成：done 先送达父进程且绝不触发 on_abort 误杀
		parent3, helper3 := net.Pipe()
		var abort3 atomic.Int32
		done3 := make(chan error, 1)
		go func() {
			done3 <- run_quick_login_helper_session(context.Background(), helper3, func() quick_login_platform {
				return make_full_login_fake_platform(true)
			}, func() { abort3.Add(1) })
		}()
		st3, got_done3, err3 := run_quick_login_parent_session(
			context.Background(),
			parent3,
			604,
			target,
			&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
			fast_test_timeouts(),
			nil,
			nil,
			ql_helper_launch_task,
		)
		wait_channel_signal(t, done3, "正常完成路径助手应退出")
		if err3 != nil || !got_done3 || !st3.Success {
			t.Fatalf("正常完成路径结果未正确送达父进程: got_done=%v st=%+v err=%v", got_done3, st3, err3)
		}
		if abort3.Load() != 0 {
			t.Fatalf("正常完成路径绝不应触发异常兜底退出，abort3=%d", abort3.Load())
		}
	})
}

// failing_write_after_ready_conn 模拟读完 ready 后、写入 start 报错的管道连接。
type failing_write_after_ready_conn struct {
	reader *strings.Reader
}

func (c *failing_write_after_ready_conn) Read(p []byte) (int, error) { return c.reader.Read(p) }
func (c *failing_write_after_ready_conn) Write(_ []byte) (int, error) {
	return 0, errors.New("broken pipe on start write")
}
func (c *failing_write_after_ready_conn) Close() error { return nil }

// Test_QuickLogin_r2_done_immediate_close_and_send_start_no_fallback 覆盖返工 2 项 3、4：
// 1. done 写出后父端立刻关闭管道，连续多轮均不触发 on_abort（消除 session_done 竞态）；
// 2. send_start 写管道失败返回 no_fallback，绝不回退 runas。
func Test_QuickLogin_r2_done_immediate_close_and_send_start_no_fallback(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	sid := "S-1-5-21-1000-2000-3000-1001"
	exe := `C:\Users\tester\AppData\Local\Programs\Deep Legends\backend.exe`

	t.Run("done_immediate_close_never_triggers_abort", func(t *testing.T) {
		for round := 0; round < 10; round++ {
			parent_conn, helper_conn := net.Pipe()
			var abort_cnt atomic.Int32
			done_ch := make(chan error, 1)
			go func() {
				done_ch <- run_quick_login_helper_session(context.Background(), helper_conn, func() quick_login_platform {
					var p *fake_quick_login_platform = new_fake_quick_login_platform()
					p.league_running = true
					return p
				}, func() { abort_cnt.Add(1) })
			}()

			br := bufio.NewReader(parent_conn)
			_, _ = read_quick_login_pipe_msg(br)
			pw := new_quick_login_pipe_writer(parent_conn)
			_ = pw.write_msg(&quick_login_pipe_message{
				Type:           ql_pipe_msg_start,
				RunID:          uint64(700 + round),
				TargetServerID: target.ID,
				Account:        []byte(test_fake_qq_account),
				Password:       []byte(test_fake_qq_password),
				Timeouts:       encode_helper_timeouts(fast_test_timeouts()),
			})
			// 读到 done 立刻关闭父端管道
			for {
				m, rerr := read_quick_login_pipe_msg(br)
				if rerr != nil {
					break
				}
				if m.Type == ql_pipe_msg_done {
					_ = parent_conn.Close()
					break
				}
			}
			wait_channel_signal(t, done_ch, "助手应正常退出")
			if abort_cnt.Load() != 0 {
				t.Fatalf("第 %d 轮 done 写出后父端立刻关管误触发 abort: %d", round, abort_cnt.Load())
			}
		}
	})

	t.Run("send_start_write_error_never_falls_back_to_runas", func(t *testing.T) {
		backend := new_fake_quick_login_task_backend(sid, exe, `C:\Program Files`)
		var runas_called atomic.Int32
		mode, cancelled, _, err := run_helper_with_task_fallback(
			context.Background(),
			backend,
			func(ctx context.Context, _ string) (quick_login_status, error) {
				conn := &failing_write_after_ready_conn{
					reader: strings.NewReader(`{"type":"ready"}` + "\n"),
				}
				st, _, sess_err := run_quick_login_parent_session(
					ctx,
					conn,
					750,
					target,
					&quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)},
					fast_test_timeouts(),
					nil,
					nil,
					ql_helper_launch_task,
				)
				return st, sess_err
			},
			func(_ context.Context) (bool, quick_login_status, error) {
				runas_called.Add(1)
				return false, quick_login_status{Stage: ql_stage_done, Finished: true, Success: true}, nil
			},
		)
		if err == nil {
			t.Fatal("send_start 写失败应返回错误")
		}
		if runas_called.Load() != 0 {
			t.Fatalf("send_start 写失败严禁回退 runas，实际 runas_called=%d", runas_called.Load())
		}
		if cancelled || mode != ql_helper_launch_task {
			t.Fatalf("结果状态异常: mode=%q cancelled=%v", mode, cancelled)
		}
	})
}
