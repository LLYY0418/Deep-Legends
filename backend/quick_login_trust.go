package main

import (
	"errors"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	// 助手启动目标全部未通过文件名/腾讯签名校验时的脱敏诊断原因。
	ql_degrade_helper_launch_untrusted_target = "helper_launch_untrusted_target"
)

// err_quick_login_untrusted_target 表示提权助手拒绝启动所有未通过白名单或腾讯签名的候选目标。
var err_quick_login_untrusted_target = errors.New(ql_degrade_helper_launch_untrusted_target)

// quick_login_signature_verifier 抽象可执行文件 Authenticode 签名校验接口，便于在 macOS 离线单测注入。
type quick_login_signature_verifier interface {
	verify_file_signature(exe_path string) (valid bool, signer_names []string, err error)
}

// is_allowed_tcls_filename 仅允许 client_launcher.go 中 TCLS 候选对应的合法文件名（Client.exe）。
func is_allowed_tcls_filename(exe_path string) bool {
	cleaned := normalize_windows_path(exe_path)
	if cleaned == "" {
		return false
	}
	idx := strings.LastIndex(cleaned, `\`)
	base := cleaned
	if idx >= 0 {
		base = cleaned[idx+1:]
	}
	return strings.EqualFold(strings.TrimSpace(base), "Client.exe")
}

// normalize_signer_name 将证书主题名称转小写并去除所有空白字符，以便宽松比对括号前后空格差异。
func normalize_signer_name(name string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(name)))
	return strings.Join(fields, "")
}

// trusted_tencent_signer_norms 为腾讯官方代码签名主题白名单的标准化集合。
var trusted_tencent_signer_norms = map[string]bool{
	normalize_signer_name("Tencent Technology (Shenzhen) Company Limited"):     true,
	normalize_signer_name("Tencent Technology(Shenzhen) Company Limited"):      true,
	normalize_signer_name("Shenzhen Tencent Computer Systems Company Limited"): true,
}

// is_trusted_tencent_signer 判断提取到的证书 CN/O 主题名列表中是否命中腾讯官方签名白名单。
func is_trusted_tencent_signer(signer_names ...string) bool {
	for _, raw := range signer_names {
		norm := normalize_signer_name(raw)
		if norm != "" && trusted_tencent_signer_norms[norm] {
			return true
		}
	}
	return false
}

// safe_file_basename 提取脱敏后的纯文件名（不含任何目录或用户名路径）。
func safe_file_basename(path string) string {
	cleaned := normalize_windows_path(path)
	if cleaned == "" {
		return ""
	}
	idx := strings.LastIndex(cleaned, `\`)
	if idx >= 0 {
		return cleaned[idx+1:]
	}
	return filepath.Base(cleaned)
}

// sanitize_signer_diag_name 清理单条签名主体诊断文本：移除控制字符，并按 rune 截断到最多 80 个字符。
func sanitize_signer_diag_name(raw string) string {
	const max_runes = 80
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		if count >= max_runes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// verify_helper_launch_target 对单个待启动候选执行「文件名白名单 + Authenticode 有效 + 腾讯签名者」校验。
func verify_helper_launch_target(exe_path string, verifier quick_login_signature_verifier) (bool, string) {
	if !is_allowed_tcls_filename(exe_path) {
		return false, "filename_not_allowed"
	}
	if verifier == nil {
		return false, "verifier_unavailable"
	}
	valid, signers, err := verifier.verify_file_signature(exe_path)
	if err != nil || !valid {
		return false, "signature_invalid"
	}
	if !is_trusted_tencent_signer(signers...) {
		// 签名主体是公开的公司名，不属隐私；带上便于真机诊断时补白名单，
		// 仅保留最多 3 条、移除控制字符并按 rune 截断到 80，不影响白名单判定本身。
		limit := len(signers)
		if limit > 3 {
			limit = 3
		}
		names := make([]string, 0, limit)
		for _, s := range signers[:limit] {
			names = append(names, sanitize_signer_diag_name(s))
		}
		return false, "signer_not_tencent:" + strings.Join(names, "|")
	}
	return true, ""
}

// select_trusted_tcls_candidate 按序校验候选列表，返回首个通过白名单与腾讯签名校验的候选；
// 校验失败的候选通过 on_reject 上报脱敏原因（仅文件名与 source）并跳过。
func select_trusted_tcls_candidate(
	candidates []clientLaunchCandidate,
	resolve_path func(clientLaunchCandidate) string,
	verifier quick_login_signature_verifier,
	on_reject func(source, file_name, reason string),
) (clientLaunchCandidate, string, bool) {
	for _, cand := range candidates {
		exe_path := ""
		if resolve_path != nil {
			exe_path = resolve_path(cand)
		} else {
			exe_path = cand.executable
		}
		if strings.TrimSpace(exe_path) == "" {
			if on_reject != nil {
				on_reject(safeClientLaunchSource(cand.Source), "", "empty_target")
			}
			continue
		}
		ok, reason := verify_helper_launch_target(exe_path, verifier)
		if !ok {
			if on_reject != nil {
				on_reject(safeClientLaunchSource(cand.Source), safe_file_basename(exe_path), reason)
			}
			continue
		}
		resolved := cand
		resolved.executable = exe_path
		resolved.shortcut = ""
		return resolved, exe_path, true
	}
	return clientLaunchCandidate{}, "", false
}
