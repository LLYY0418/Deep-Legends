package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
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

// Test_QuickLogin_trust_signer_whitelist_and_diag_sanitization 验证：
// 1. 白名单主体 Shenzhen Tencent Computer Systems Company Limited 通过；
// 2. 带有前后缀的相似主体名被拒；
// 3. 超长且带换行/控制字符的主体名在诊断原因中最多保留 3 条，每条不超过 80 个 rune 且无控制字符。
func Test_QuickLogin_trust_signer_whitelist_and_diag_sanitization(t *testing.T) {
	tencent_sys_exe := `C:\WeGameApps\英雄联盟\TCLS\Client.exe`
	similar_suffix_exe := `C:\Fake1\Client.exe`
	similar_prefix_exe := `C:\Fake2\Client.exe`
	long_ctrl_exe := `C:\Fake3\Client.exe`

	long_ascii := "Fake\nSigner\r\tName\x00" + strings.Repeat("A", 120)
	long_cjk := "伪造\n签名\x1b主体" + strings.Repeat("测", 95)
	third_ctrl := "Third\r\nEntry\x7f"
	fourth_extra := "FourthShouldBeDropped"

	verifier := &fake_signature_verifier{
		results: map[string]struct {
			valid   bool
			signers []string
			err     error
		}{
			tencent_sys_exe:    {valid: true, signers: []string{"Shenzhen Tencent Computer Systems Company Limited"}},
			similar_suffix_exe: {valid: true, signers: []string{"Shenzhen Tencent Computer Systems Company Limited Evil"}},
			similar_prefix_exe: {valid: true, signers: []string{"Evil Shenzhen Tencent Computer Systems Company Limited"}},
			long_ctrl_exe:      {valid: true, signers: []string{long_ascii, long_cjk, third_ctrl, fourth_extra}},
		},
	}

	if ok, reason := verify_helper_launch_target(tencent_sys_exe, verifier); !ok || reason != "" {
		t.Fatalf("白名单主体 Shenzhen Tencent Computer Systems Company Limited 应通过: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(similar_suffix_exe, verifier); ok || !strings.HasPrefix(reason, "signer_not_tencent:") {
		t.Fatalf("后缀相似主体名必须被拒: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := verify_helper_launch_target(similar_prefix_exe, verifier); ok || !strings.HasPrefix(reason, "signer_not_tencent:") {
		t.Fatalf("前缀相似主体名必须被拒: ok=%v reason=%q", ok, reason)
	}

	ok, reason := verify_helper_launch_target(long_ctrl_exe, verifier)
	if ok || !strings.HasPrefix(reason, "signer_not_tencent:") {
		t.Fatalf("超长非白名单主体名必须被拒: ok=%v reason=%q", ok, reason)
	}
	diag_body := strings.TrimPrefix(reason, "signer_not_tencent:")
	parts := strings.Split(diag_body, "|")
	if len(parts) != 3 {
		t.Fatalf("诊断主体最多保留 3 条，实际 %d 条: %q", len(parts), diag_body)
	}
	if strings.Contains(diag_body, fourth_extra) {
		t.Fatalf("第 4 条主体名不应出现在诊断中: %q", diag_body)
	}
	for idx, item := range parts {
		if n := utf8.RuneCountInString(item); n > 80 {
			t.Fatalf("第 %d 条诊断主体超过 80 rune (%d): %q", idx, n, item)
		}
		for _, r := range item {
			if unicode.IsControl(r) {
				t.Fatalf("第 %d 条诊断主体包含控制字符 %U: %q", idx, r, item)
			}
		}
	}
	if utf8.RuneCountInString(parts[0]) != 80 || utf8.RuneCountInString(parts[1]) != 80 {
		t.Fatalf("超长诊断主体应按 rune 截断到 80，实际长度 %d / %d", utf8.RuneCountInString(parts[0]), utf8.RuneCountInString(parts[1]))
	}
	if parts[2] != "ThirdEntry" {
		t.Fatalf("第 3 条控制字符清理结果不符合预期: %q", parts[2])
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
