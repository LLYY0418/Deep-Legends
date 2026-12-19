package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// fake_signature_verifier 供单测注入不同文件的签名校验结果。
type fake_signature_verifier struct {
	results map[string]struct {
		valid   bool
		signers []string
		err     error
	}
}

func (f *fake_signature_verifier) verify_file_signature(exe_path string) (bool, []string, error) {
	if r, ok := f.results[exe_path]; ok {
		return r.valid, r.signers, r.err
	}
	return false, nil, errors.New("unsigned")
}

// Test_QuickLogin_trust_signature_and_filename_whitelist 验证：
// 1. 腾讯签名白名单（大小写与空格宽松比较）通过；
// 2. 未签名与非腾讯签名均被拒绝；
// 3. 文件名不在白名单（非 Client.exe）直接被拒绝。
func Test_QuickLogin_trust_signature_and_filename_whitelist(t *testing.T) {
	tencent_ok_1 := `C:\WeGameApps\英雄联盟\TCLS\Client.exe`
	tencent_ok_2 := `D:\Games\LOL\Launcher\client.exe`
	unsigned_exe := `C:\Users\alice\AppData\Local\Temp\Client.exe`
	other_signer_exe := `C:\Evil\Client.exe`
	bad_filename_exe := `C:\WeGameApps\英雄联盟\TCLS\evil.exe`

	verifier := &fake_signature_verifier{
		results: map[string]struct {
			valid   bool
			signers []string
			err     error
		}{
			tencent_ok_1:     {valid: true, signers: []string{"Tencent Technology (Shenzhen) Company Limited"}},
			tencent_ok_2:     {valid: true, signers: []string{"  tencent technology(shenzhen) company   limited  "}},
			unsigned_exe:     {valid: false, signers: nil, err: errors.New("no signature")},
			other_signer_exe: {valid: true, signers: []string{"Evil Corp Ltd", "Contoso"}},
			bad_filename_exe: {valid: true, signers: []string{"Tencent Technology (Shenzhen) Company Limited"}},
		},
	}

	if ok, reason := verify_helper_launch_target(tencent_ok_1, verifier); !ok || reason != "" {
		t.Fatalf("腾讯签名 Client.exe 应通过: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(tencent_ok_2, verifier); !ok || reason != "" {
		t.Fatalf("大小写/空格宽松匹配的腾讯签名应通过: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(unsigned_exe, verifier); ok || reason != "signature_invalid" {
		t.Fatalf("未签名 exe 必须拒绝: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(other_signer_exe, verifier); ok || reason != "signer_not_tencent:Evil Corp Ltd|Contoso" {
		t.Fatalf("非腾讯签名 exe 必须拒绝: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(bad_filename_exe, verifier); ok || reason != "filename_not_allowed" {
		t.Fatalf("非白名单文件名必须拒绝: ok=%v reason=%q", ok, reason)
	}

	// 验证候选过滤：跳过非法候选并只上报脱敏的 source + file_name，最终选中腾讯签名候选
	candidates := []clientLaunchCandidate{
		{Source: "shortcut", executable: bad_filename_exe},
		{Source: "registry", executable: other_signer_exe},
		{Source: "tcls", executable: tencent_ok_1},
	}
	var rejects_mu sync.Mutex
	var rejects []string
	chosen, chosen_path, ok := select_trusted_tcls_candidate(candidates, nil, verifier, func(source, file_name, reason string) {
		if strings.Contains(file_name, `\`) || strings.Contains(file_name, ":") {
			t.Errorf("拒绝诊断中的 file_name 必须脱敏不含路径: %q", file_name)
		}
		rejects_mu.Lock()
		rejects = append(rejects, source+":"+file_name+":"+reason)
		rejects_mu.Unlock()
	})
	if !ok || chosen_path != tencent_ok_1 || chosen.Source != "tcls" || chosen.shortcut != "" {
		t.Fatalf("应跳过非法候选并选中腾讯签名候选: ok=%v path=%q chosen=%+v", ok, chosen_path, chosen)
	}
	rejects_mu.Lock()
	defer rejects_mu.Unlock()
	if len(rejects) != 2 || rejects[0] != "shortcut:evil.exe:filename_not_allowed" || rejects[1] != "registry:Client.exe:signer_not_tencent:Evil Corp Ltd|Contoso" {
		t.Fatalf("拒绝脱敏记录不符合预期: %v", rejects)
	}
}

// Test_QuickLogin_untrusted_target_all_rejected_silent_terminal 验证：
// 所有候选均未通过签名/文件名校验时，状态机静默恢复为未登录状态（不弹提示），并在诊断中记录 helper_launch_untrusted_target。
func Test_QuickLogin_untrusted_target_all_rejected_silent_terminal(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	p.window.found = false
	p.launch_err = err_quick_login_untrusted_target

	var diag_mu sync.Mutex
	var diags []map[string]any
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(701, p, target, fast_test_timeouts(), nil, func(ev map[string]any) {
		diag_mu.Lock()
		diags = append(diags, ev)
		diag_mu.Unlock()
	})
	fsm.in_helper = true
	fsm.helper_launch = ql_helper_launch_task

	st := fsm.run(context.Background(), &quick_login_secret_bytes{
		account:  []byte(test_fake_qq_account),
		password: []byte(test_fake_qq_password),
	})
	if st.Stage != ql_stage_cancelled_silent || !st.Finished || st.Active || st.Success || st.NeedsUserAction || st.Message != "" {
		t.Fatalf("全部候选不可信时应进入静默终态（无提示）: %+v", st)
	}
	if st.DegradedReason != ql_degrade_helper_launch_untrusted_target {
		t.Fatalf("终态 DegradedReason 应为 %q，实际 %q", ql_degrade_helper_launch_untrusted_target, st.DegradedReason)
	}
	diag_mu.Lock()
	raw, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if !strings.Contains(string(raw), ql_degrade_helper_launch_untrusted_target) {
		t.Fatalf("诊断未记录 helper_launch_untrusted_target: %s", raw)
	}
	if strings.Contains(string(raw), test_fake_qq_account) || strings.Contains(string(raw), test_fake_qq_password) {
		t.Fatalf("诊断泄露凭据: %s", raw)
	}
}

// Test_QuickLogin_helper_protocol_contains_no_path_fields 断言管道协议与会话文件结构体均不含任何可执行路径字段，
// 确保提权助手绝不接受来自父进程或命令行的待启动路径。
func Test_QuickLogin_helper_protocol_contains_no_path_fields(t *testing.T) {
	forbidden := []string{"path", "exe", "command", "cmd", "dir", "shortcut", "candidate", "binary"}
	for _, typ := range []reflect.Type{
		reflect.TypeOf(quick_login_pipe_message{}),
		reflect.TypeOf(quick_login_helper_session_file{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name_l := strings.ToLower(f.Name)
			tag_l := strings.ToLower(f.Tag.Get("json"))
			for _, kw := range forbidden {
				if strings.Contains(name_l, kw) || strings.Contains(tag_l, kw) {
					t.Fatalf("结构体 %s 字段 %s (json=%q) 不得包含路径相关字段 %q", typ.Name(), f.Name, tag_l, kw)
				}
			}
		}
	}
}
