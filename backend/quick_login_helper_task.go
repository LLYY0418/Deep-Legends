package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	// 提权助手协议版本：仅当管道协议、会话文件格式、任务策略或助手行为变化时递增。
	// 主程序升级但协议版本不变时直接复用管理员目录中的已安装副本，无需再次 UAC。
	quick_login_helper_protocol_version = 2
	// 计划任务名前缀（卸载时按此前缀批量清理全部用户的同名任务）。
	ql_helper_task_name_prefix = "DeepLegendsQuickLoginHelper-"
	// 管理员目录中助手副本相对 %ProgramFiles% 的固定根目录。
	ql_helper_program_files_subdir = `DeepLegends\QuickLoginHelper`
	// 管理员目录中助手副本固定文件名。
	ql_helper_copy_filename = "helper.exe"
	// 计划任务动作固定参数（绝不含凭据或动态路径）。
	ql_helper_task_arg = "--quick-login-helper-task"
	// 会话文件名（存于 %LOCALAPPDATA%\LOLLootAssistant，仅含管道名与父 PID，不含凭据）。
	ql_helper_session_filename = "quick-login-helper-session.json"
	// 会话文件有效期上限（30 秒）。
	ql_helper_session_max_age = 30 * time.Second
	// 允许的最大系统时钟轻微回拨容差（5 秒）。
	ql_helper_session_future_skew = 5 * time.Second
	// 诊断字段 helper_launch 的合法枚举值。
	ql_helper_launch_task  = "task"
	ql_helper_launch_runas = "runas"
	// 不可信目录拒绝原因常量。
	ql_degrade_helper_untrusted_location = "helper_untrusted_location"
)

// 不可信目录错误（触发父进程回退 runas）。
var err_helper_untrusted_location = errors.New(ql_degrade_helper_untrusted_location)

// quick_login_helper_session_file 保存计划任务启动助手所需的一次性握手参数，绝不包含任何账号或密码。
type quick_login_helper_session_file struct {
	Version   int    `json:"v"`
	PipeName  string `json:"pipe_name"`
	ParentPID uint32 `json:"parent_pid"`
	CreatedAt int64  `json:"created_at_unix_ms"`
}

// helper_acl_entry 描述单条目录 DACL 允许项，用于跨平台可单测的管理员写权限校验。
type helper_acl_entry struct {
	trustee_sid string
	access_mask uint32
	is_allow    bool
}

// Windows 文件/目录写与权限修改掩码位集合（任一位被非管理员持有均视为不可信目录）。
const ql_acl_write_mask uint32 = 0x00000002 | // FILE_WRITE_DATA / FILE_ADD_FILE
	0x00000004 | // FILE_APPEND_DATA / FILE_ADD_SUBDIRECTORY
	0x00000010 | // FILE_WRITE_EA
	0x00000040 | // FILE_DELETE_CHILD
	0x00000100 | // FILE_WRITE_ATTRIBUTES
	0x00010000 | // DELETE
	0x00040000 | // WRITE_DAC
	0x00080000 | // WRITE_OWNER
	0x10000000 | // GENERIC_ALL
	0x40000000 // GENERIC_WRITE

// quick_login_task_backend 抽象 Windows 计划任务与管理员副本目录管理能力，便于 macOS 离线单测。
type quick_login_task_backend interface {
	current_user_sid() (string, error)
	current_executable_path() (string, error)
	program_files_dir() (string, error)
	file_exists(path string) bool
	query_task_xml(task_name string) (xml_text string, exists bool, err error)
	install_helper_and_register_task(ctx context.Context, task_name, source_exe, target_helper_exe string, xml_utf16_le []byte) (cancelled bool, err error)
	run_task(ctx context.Context, task_name string) error
	delete_task_and_helper_dir(ctx context.Context, task_name, helper_root_dir string) (cancelled bool, err error)
}

// quick_login_helper_root_dir 返回管理员只写根目录：%ProgramFiles%\DeepLegends\QuickLoginHelper。
func quick_login_helper_root_dir(program_files string) (string, error) {
	base := normalize_windows_path(program_files)
	if base == "" {
		return "", errors.New("ProgramFiles directory is empty")
	}
	return strings.TrimRight(base, `\`) + `\` + ql_helper_program_files_subdir, nil
}

// quick_login_helper_copy_path 返回指定协议版本的助手副本路径：%ProgramFiles%\DeepLegends\QuickLoginHelper\<ver>\helper.exe。
func quick_login_helper_copy_path(program_files string, protocol_version int) (string, error) {
	if protocol_version <= 0 {
		return "", errors.New("invalid helper protocol version")
	}
	root, err := quick_login_helper_root_dir(program_files)
	if err != nil {
		return "", err
	}
	return root + `\` + strconv.Itoa(protocol_version) + `\` + ql_helper_copy_filename, nil
}

// normalize_windows_path 统一 Windows 风格反斜杠与首尾空白/引号。
func normalize_windows_path(p string) string {
	trimmed := strings.TrimSpace(strings.Trim(p, `"`))
	if trimmed == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(trimmed, "/", `\`)
	for strings.Contains(cleaned, `\\`) {
		// 仅合并普通路径中重复的反斜杠（不破坏 UNC 或 \\.\pipe\，此处只用于普通本地文件路径）。
		if strings.HasPrefix(cleaned, `\\`) {
			rest := strings.ReplaceAll(cleaned[2:], `\\`, `\`)
			cleaned = `\\` + rest
			break
		}
		cleaned = strings.ReplaceAll(cleaned, `\\`, `\`)
	}
	if len(cleaned) > 3 {
		cleaned = strings.TrimRight(cleaned, `\`)
	}
	return cleaned
}

// is_helper_dir_dacl_trusted 校验目录 DACL 是否严格仅允许系统/管理员/TrustedInstaller 写入；
// 只要存在任意非管理员 SID 持有写/改/删权限或 DACL 为空，均判定为不可信。
func is_helper_dir_dacl_trusted(aces []helper_acl_entry) bool {
	if len(aces) == 0 {
		return false
	}
	has_admin_or_system := false
	for _, ace := range aces {
		if !ace.is_allow {
			continue
		}
		sid := strings.ToUpper(strings.TrimSpace(ace.trustee_sid))
		is_trusted_writer := sid == "S-1-5-18" || // LOCAL_SYSTEM
			sid == "S-1-5-32-544" || // BUILTIN\Administrators
			sid == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" // TrustedInstaller
		if is_trusted_writer {
			has_admin_or_system = true
			continue
		}
		if ace.access_mask&ql_acl_write_mask != 0 {
			return false
		}
	}
	return has_admin_or_system
}

// is_path_within_dir 判断 file_path 是否严格位于 base_dir 之下（防前缀误匹配与 .. 穿越）。
func is_path_within_dir(file_path, base_dir string) bool {
	fp := normalize_windows_path(file_path)
	bd := normalize_windows_path(base_dir)
	if fp == "" || bd == "" || strings.Contains(fp, "..") || strings.Contains(bd, "..") {
		return false
	}
	prefix := strings.TrimRight(bd, `\`) + `\`
	if len(fp) <= len(prefix) {
		return false
	}
	return strings.EqualFold(fp[:len(prefix)], prefix)
}

// is_trusted_parent_executable 校验计划任务助手的父进程映像路径是否位于当前用户安装目录下，
// 且父进程与助手为同一用户 SID（绝不要求父进程与管理员目录中的 helper.exe 同路径）。
func is_trusted_parent_executable(parent_exe, parent_sid, helper_sid, local_app_data string, installed_dirs []string) bool {
	if strings.TrimSpace(parent_sid) == "" || strings.TrimSpace(helper_sid) == "" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(parent_sid), strings.TrimSpace(helper_sid)) {
		return false
	}
	norm_exe := normalize_windows_path(parent_exe)
	if norm_exe == "" || !strings.HasSuffix(strings.ToLower(norm_exe), ".exe") {
		return false
	}

	candidates := make([]string, 0, len(installed_dirs)+1)
	for _, dir := range installed_dirs {
		if norm_dir := normalize_windows_path(dir); norm_dir != "" {
			candidates = append(candidates, norm_dir)
		}
	}
	if lad := normalize_windows_path(local_app_data); lad != "" {
		candidates = append(candidates, strings.TrimRight(lad, `\`)+`\Programs\Deep Legends`)
	}
	for _, dir := range candidates {
		if is_path_within_dir(norm_exe, dir) {
			return true
		}
	}
	return false
}

// quick_login_task_name_for_sid 根据当前用户 SID 生成固定计划任务名。
func quick_login_task_name_for_sid(sid string) (string, error) {
	cleaned := strings.TrimSpace(sid)
	if cleaned == "" {
		return "", errors.New("empty user sid")
	}
	var b strings.Builder
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		is_alnum := (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '-'
		if !is_alnum {
			return "", errors.New("invalid character in user sid")
		}
		b.WriteByte(ch)
	}
	return ql_helper_task_name_prefix + b.String(), nil
}

// build_quick_login_task_xml 生成 Windows Task Scheduler 1.2 规范的任务 XML（UTF-16LE 带 BOM），
// 严格设置 RunLevel=HighestAvailable、LogonType=InteractiveToken、仅当前用户 SID，动作指向管理员副本且不含任何凭据。
func build_quick_login_task_xml(user_sid, helper_copy_exe string) ([]byte, string, error) {
	if _, err := quick_login_task_name_for_sid(user_sid); err != nil {
		return nil, "", err
	}
	exe_clean := strings.TrimSpace(helper_copy_exe)
	if exe_clean == "" {
		return nil, "", errors.New("empty helper copy path")
	}
	escaped_sid := xml_escape_text(strings.TrimSpace(user_sid))
	escaped_exe := xml_escape_text(exe_clean)
	escaped_arg := xml_escape_text(ql_helper_task_arg)

	xml_str := `<?xml version="1.0" encoding="UTF-16"?>` + "\r\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\r\n" +
		`  <RegistrationInfo>` + "\r\n" +
		`    <Description>Deep Legends Quick Login Helper</Description>` + "\r\n" +
		`  </RegistrationInfo>` + "\r\n" +
		`  <Triggers />` + "\r\n" +
		`  <Principals>` + "\r\n" +
		`    <Principal id="Author">` + "\r\n" +
		`      <UserId>` + escaped_sid + `</UserId>` + "\r\n" +
		`      <LogonType>InteractiveToken</LogonType>` + "\r\n" +
		`      <RunLevel>HighestAvailable</RunLevel>` + "\r\n" +
		`    </Principal>` + "\r\n" +
		`  </Principals>` + "\r\n" +
		`  <Settings>` + "\r\n" +
		`    <MultipleInstancesPolicy>StopExisting</MultipleInstancesPolicy>` + "\r\n" +
		`    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>` + "\r\n" +
		`    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>` + "\r\n" +
		`    <AllowHardTerminate>true</AllowHardTerminate>` + "\r\n" +
		`    <StartWhenAvailable>false</StartWhenAvailable>` + "\r\n" +
		`    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>` + "\r\n" +
		`    <AllowStartOnDemand>true</AllowStartOnDemand>` + "\r\n" +
		`    <Enabled>true</Enabled>` + "\r\n" +
		`    <Hidden>false</Hidden>` + "\r\n" +
		`    <ExecutionTimeLimit>PT30M</ExecutionTimeLimit>` + "\r\n" +
		`    <Priority>7</Priority>` + "\r\n" +
		`  </Settings>` + "\r\n" +
		`  <Actions Context="Author">` + "\r\n" +
		`    <Exec>` + "\r\n" +
		`      <Command>` + escaped_exe + `</Command>` + "\r\n" +
		`      <Arguments>` + escaped_arg + `</Arguments>` + "\r\n" +
		`    </Exec>` + "\r\n" +
		`  </Actions>` + "\r\n" +
		`</Task>` + "\r\n"

	return encode_utf16le_with_bom(xml_str), xml_str, nil
}

func xml_escape_text(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func encode_utf16le_with_bom(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(units)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, u := range units {
		out[2+i*2] = byte(u)
		out[2+i*2+1] = byte(u >> 8)
	}
	return out
}

// parsed_quick_login_task_xml 用于从 schtasks /Query /XML 输出中提取动作路径、参数、实例策略和权限配置。
type parsed_quick_login_task_xml struct {
	Principals struct {
		Principal []struct {
			UserID    string `xml:"UserId"`
			LogonType string `xml:"LogonType"`
			RunLevel  string `xml:"RunLevel"`
		} `xml:"Principal"`
	} `xml:"Principals"`
	Settings struct {
		MultipleInstancesPolicy string `xml:"MultipleInstancesPolicy"`
	} `xml:"Settings"`
	Actions struct {
		Exec []struct {
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:"Exec"`
	} `xml:"Actions"`
}

// decode_task_xml_bytes 兼容 UTF-16LE（带 BOM）与 UTF-8 的任务 XML 解码。
func decode_task_xml_bytes(raw []byte) string {
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		u16 := make([]uint16, 0, (len(raw)-2)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			u16 = append(u16, uint16(raw[i])|uint16(raw[i+1])<<8)
		}
		return string(utf16.Decode(u16))
	}
	return strings.TrimPrefix(string(raw), "\xEF\xBB\xBF")
}

// extract_task_xml_exec 解析任务 XML 的动作命令、参数与提权属性。
func extract_task_xml_exec(xml_text string) (command, arguments, run_level, logon_type string, ok bool) {
	cleaned := strings.TrimSpace(xml_text)
	cleaned = strings.Replace(cleaned, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	cleaned = strings.Replace(cleaned, `encoding="utf-16"`, `encoding="UTF-8"`, 1)
	var parsed parsed_quick_login_task_xml
	if err := xml.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return "", "", "", "", false
	}
	if len(parsed.Actions.Exec) == 0 {
		return "", "", "", "", false
	}
	cmd := strings.TrimSpace(strings.Trim(parsed.Actions.Exec[0].Command, `"`))
	args := strings.TrimSpace(parsed.Actions.Exec[0].Arguments)
	if len(parsed.Principals.Principal) > 0 {
		run_level = strings.TrimSpace(parsed.Principals.Principal[0].RunLevel)
		logon_type = strings.TrimSpace(parsed.Principals.Principal[0].LogonType)
	}
	return cmd, args, run_level, logon_type, cmd != ""
}

// same_executable_path 忽略大小写和冗余分隔符比对两个可执行文件路径是否指向同一文件。
func same_executable_path(a, b string) bool {
	na := normalize_windows_path(a)
	nb := normalize_windows_path(b)
	if na == "" || nb == "" {
		return false
	}
	return strings.EqualFold(na, nb)
}

// task_matches_helper_copy 判断已注册计划任务的动作路径是否精确指向当前协议版本的管理员目录副本，
// 且多实例策略已采用 StopExisting。
func task_matches_helper_copy(xml_text, expected_helper_exe string) bool {
	cmd, args, run_level, logon_type, ok := extract_task_xml_exec(xml_text)
	if !ok {
		return false
	}
	if !same_executable_path(cmd, expected_helper_exe) {
		return false
	}
	if args != ql_helper_task_arg {
		return false
	}
	if run_level != "" && !strings.EqualFold(run_level, "HighestAvailable") {
		return false
	}
	if logon_type != "" && !strings.EqualFold(logon_type, "InteractiveToken") {
		return false
	}
	cleaned := strings.TrimSpace(xml_text)
	cleaned = strings.Replace(cleaned, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	cleaned = strings.Replace(cleaned, `encoding="utf-16"`, `encoding="UTF-8"`, 1)
	var parsed parsed_quick_login_task_xml
	if err := xml.Unmarshal([]byte(cleaned), &parsed); err == nil {
		policy := strings.TrimSpace(parsed.Settings.MultipleInstancesPolicy)
		if policy != "" && !strings.EqualFold(policy, "StopExisting") {
			return false
		}
	}
	return true
}

// ensure_quick_login_helper_task_for_version 确保当前用户的提权计划任务已存在、指向指定协议版本的
// 管理员只写副本路径且副本文件存在；仅在任务缺失、副本缺失或协议版本变更时才经一次 runas 重新复制并注册。
func ensure_quick_login_helper_task_for_version(
	ctx context.Context,
	backend quick_login_task_backend,
	protocol_version int,
) (task_name string, registered_now bool, cancelled bool, err error) {
	if backend == nil {
		return "", false, false, errors.New("task backend unavailable")
	}
	sid, err := backend.current_user_sid()
	if err != nil {
		return "", false, false, err
	}
	task_name, err = quick_login_task_name_for_sid(sid)
	if err != nil {
		return "", false, false, err
	}
	program_files, err := backend.program_files_dir()
	if err != nil {
		return "", false, false, err
	}
	expected_helper_exe, err := quick_login_helper_copy_path(program_files, protocol_version)
	if err != nil {
		return "", false, false, err
	}

	existing_xml, exists, q_err := backend.query_task_xml(task_name)
	if q_err == nil && exists && backend.file_exists(expected_helper_exe) && task_matches_helper_copy(existing_xml, expected_helper_exe) {
		return task_name, false, false, nil
	}

	source_exe, err := backend.current_executable_path()
	if err != nil {
		return "", false, false, err
	}
	xml_bytes, _, err := build_quick_login_task_xml(sid, expected_helper_exe)
	if err != nil {
		return "", false, false, err
	}
	cancelled, reg_err := backend.install_helper_and_register_task(ctx, task_name, source_exe, expected_helper_exe, xml_bytes)
	if cancelled {
		return task_name, false, true, nil
	}
	if reg_err != nil {
		return task_name, false, false, reg_err
	}
	return task_name, true, false, nil
}

// ensure_quick_login_helper_task 使用当前 quick_login_helper_protocol_version 确保计划任务与管理员副本就绪。
func ensure_quick_login_helper_task(ctx context.Context, backend quick_login_task_backend) (task_name string, registered_now bool, cancelled bool, err error) {
	return ensure_quick_login_helper_task_for_version(ctx, backend, quick_login_helper_protocol_version)
}

// delete_quick_login_helper_task 删除当前用户的快捷登录计划任务并清理管理员副本目录（若均不存在则直接返回）。
func delete_quick_login_helper_task(ctx context.Context, backend quick_login_task_backend) (cancelled bool, err error) {
	if backend == nil {
		return false, nil
	}
	sid, err := backend.current_user_sid()
	if err != nil {
		return false, err
	}
	task_name, err := quick_login_task_name_for_sid(sid)
	if err != nil {
		return false, err
	}
	helper_root := ""
	if pf, pf_err := backend.program_files_dir(); pf_err == nil {
		helper_root, _ = quick_login_helper_root_dir(pf)
	}
	_, exists, q_err := backend.query_task_xml(task_name)
	root_exists := helper_root != "" && backend.file_exists(helper_root)
	if q_err == nil && !exists && !root_exists {
		return false, nil
	}
	return backend.delete_task_and_helper_dir(ctx, task_name, helper_root)
}

// quick_login_helper_session_path 返回本程序在 %LOCALAPPDATA% 下的会话文件路径。
func quick_login_helper_session_path(local_app_data string) (string, error) {
	base := strings.TrimSpace(local_app_data)
	if base == "" {
		base = strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	}
	if base == "" {
		return "", errors.New("LOCALAPPDATA is not set")
	}
	return filepath.Join(base, "LOLLootAssistant", ql_helper_session_filename), nil
}

// encode_helper_session_file 序列化一次性会话文件（仅含管道名、父 PID 与时间戳，绝不含凭据）。
func encode_helper_session_file(pipe_name string, parent_pid uint32, now time.Time) ([]byte, error) {
	if !validate_quick_login_pipe_name(pipe_name) {
		return nil, errors.New("invalid pipe name for session file")
	}
	if parent_pid == 0 {
		return nil, errors.New("parent pid is zero")
	}
	payload := quick_login_helper_session_file{
		Version:   1,
		PipeName:  pipe_name,
		ParentPID: parent_pid,
		CreatedAt: now.UnixMilli(),
	}
	return json.Marshal(payload)
}

// read_and_consume_helper_session_file 读取会话文件后立即删除，并严格校验字段合法性与 30 秒时效。
func read_and_consume_helper_session_file(session_path string, now time.Time) (quick_login_helper_session_file, error) {
	if strings.TrimSpace(session_path) == "" {
		return quick_login_helper_session_file{}, errors.New("empty session path")
	}
	defer os.Remove(session_path)

	info, err := os.Lstat(session_path)
	if err != nil {
		return quick_login_helper_session_file{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return quick_login_helper_session_file{}, errors.New("session file is not a regular file")
	}
	if info.Size() <= 0 || info.Size() > 2048 {
		return quick_login_helper_session_file{}, errors.New("session file size out of range")
	}
	raw, err := os.ReadFile(session_path)
	if err != nil {
		return quick_login_helper_session_file{}, err
	}
	var sess quick_login_helper_session_file
	if err := json.Unmarshal(raw, &sess); err != nil {
		return quick_login_helper_session_file{}, err
	}
	if sess.Version != 1 || !validate_quick_login_pipe_name(sess.PipeName) || sess.ParentPID == 0 || sess.CreatedAt <= 0 {
		return quick_login_helper_session_file{}, errors.New("invalid session file payload")
	}
	created := time.UnixMilli(sess.CreatedAt)
	age := now.Sub(created)
	if age < -ql_helper_session_future_skew || age > ql_helper_session_max_age {
		return quick_login_helper_session_file{}, errors.New("helper session file expired")
	}
	return sess, nil
}

// quick_login_task_ender 为可选任务后端接口，用于在回退 runas 前直接结束计划任务旧实例。
type quick_login_task_ender interface {
	end_task(ctx context.Context, task_name string)
}

// quick_login_task_failure 携带计划任务失败阶段与脱敏错误类别，用于回退 runas 时写入诊断（绝不含路径与用户名）。
// 当 no_fallback 为 true（已向助手发出 start 凭据之后发生失败）时，严禁回退 runas 或自动重跑。
type quick_login_task_failure struct {
	stage       string
	category    string
	no_fallback bool
	err         error
}

func (e *quick_login_task_failure) Error() string {
	if e == nil {
		return ""
	}
	if e.err != nil {
		return e.stage + ": " + e.err.Error()
	}
	return e.stage + ": " + e.category
}

func (e *quick_login_task_failure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func wrap_task_failure(stage string, err error) error {
	if err == nil {
		return nil
	}
	var existing *quick_login_task_failure
	if errors.As(err, &existing) {
		return err
	}
	return &quick_login_task_failure{
		stage:    stage,
		category: classify_task_error_category(err),
		err:      err,
	}
}

func wrap_task_failure_no_fallback(stage string, err error) error {
	if err == nil {
		return nil
	}
	var existing *quick_login_task_failure
	if errors.As(err, &existing) {
		existing.no_fallback = true
		return err
	}
	return &quick_login_task_failure{
		stage:       stage,
		category:    classify_task_error_category(err),
		no_fallback: true,
		err:         err,
	}
}

// classify_task_error_category 将底层错误归一为脱敏错误类别枚举，绝不透出包含用户名的路径或原始报错文本。
func classify_task_error_category(err error) string {
	if err == nil {
		return "none"
	}
	if errors.Is(err, err_helper_untrusted_location) {
		return ql_degrade_helper_untrusted_location
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timed out") || strings.Contains(lower, "timeout"):
		return "timeout"
	case strings.Contains(lower, "access is denied") || strings.Contains(lower, "access denied") || strings.Contains(lower, "permission"):
		return "access_denied"
	case strings.Contains(lower, "not found") || strings.Contains(lower, "cannot find"):
		return "not_found"
	case strings.Contains(lower, "untrusted"):
		return "untrusted"
	case strings.Contains(lower, "pid") || strings.Contains(lower, "mismatch"):
		return "peer_verify_failed"
	case strings.Contains(lower, "pipe") || strings.Contains(lower, "eof") || strings.Contains(lower, "closed"):
		return "pipe_error"
	case strings.Contains(lower, "exit status") || strings.Contains(lower, "exited with code"):
		return "exec_failed"
	default:
		return "unknown"
	}
}

// run_helper_with_task_fallback 按 D4 安全加固策略启动提权助手：
//  1. 优先确保计划任务存在且指向当前协议版本的管理员目录副本，随后经计划任务免 UAC 启动；
//  2. 若安装副本/注册任务时用户拒绝 UAC（1223），直接静默取消不再重复弹框；
//  3. 只要已向助手发出 start（no_fallback=true），之后任何失败严禁回退 runas 或自动重跑，直接返回失败由用户决定；
//  4. 仅在确定尚未发送 start 时（安装失败、启动失败、连接超时、校验失败、助手回报 reject）先结束旧任务实例，
//     上报脱敏失败阶段与错误类别后回退 runas。
func run_helper_with_task_fallback(
	ctx context.Context,
	backend quick_login_task_backend,
	run_via_task func(ctx context.Context, task_name string) (quick_login_status, error),
	run_via_runas func(ctx context.Context) (cancelled bool, final_status quick_login_status, err error),
	on_task_fallback ...func(stage, category string),
) (launch_mode string, cancelled bool, final_status quick_login_status, err error) {
	notify_fallback := func(stage, category string) {
		for _, fn := range on_task_fallback {
			if fn != nil {
				fn(stage, category)
			}
		}
	}

	if backend != nil && run_via_task != nil {
		task_name, _, reg_cancelled, ensure_err := ensure_quick_login_helper_task(ctx, backend)
		if reg_cancelled {
			return ql_helper_launch_task, true, quick_login_status{}, nil
		}
		if ensure_err != nil {
			notify_fallback("ensure_task", classify_task_error_category(ensure_err))
		} else if task_name != "" {
			st, task_err := run_via_task(ctx, task_name)
			if task_err == nil {
				return ql_helper_launch_task, false, st, nil
			}
			if ctx.Err() != nil {
				return ql_helper_launch_task, false, st, ctx.Err()
			}
			var tf *quick_login_task_failure
			if errors.As(task_err, &tf) {
				if tf.no_fallback {
					return ql_helper_launch_task, false, st, task_err
				}
				if ender, ok := backend.(quick_login_task_ender); ok {
					ender.end_task(ctx, task_name)
				}
				notify_fallback(tf.stage, tf.category)
			} else {
				if ender, ok := backend.(quick_login_task_ender); ok {
					ender.end_task(ctx, task_name)
				}
				notify_fallback("run_task", classify_task_error_category(task_err))
			}
		}
	}
	if run_via_runas == nil {
		return ql_helper_launch_runas, false, quick_login_status{}, errors.New("runas fallback unavailable")
	}
	runas_cancelled, st, runas_err := run_via_runas(ctx)
	return ql_helper_launch_runas, runas_cancelled, st, runas_err
}
