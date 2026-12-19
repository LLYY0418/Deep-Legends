package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	// 计划任务名前缀（卸载时按此前缀批量清理全部用户的同名任务）。
	ql_helper_task_name_prefix = "DeepLegendsQuickLoginHelper-"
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
)

// quick_login_helper_session_file 保存计划任务启动助手所需的一次性握手参数，绝不包含任何账号或密码。
type quick_login_helper_session_file struct {
	Version   int    `json:"v"`
	PipeName  string `json:"pipe_name"`
	ParentPID uint32 `json:"parent_pid"`
	CreatedAt int64  `json:"created_at_unix_ms"`
}

// quick_login_task_backend 抽象 Windows 计划任务注册/查询/启动/删除能力，便于 macOS 离线全覆盖单测。
type quick_login_task_backend interface {
	current_user_sid() (string, error)
	current_executable_path() (string, error)
	query_task_xml(task_name string) (xml_text string, exists bool, err error)
	register_task_elevated(ctx context.Context, task_name string, xml_utf16_le []byte) (cancelled bool, err error)
	run_task(ctx context.Context, task_name string) error
	delete_task(ctx context.Context, task_name string) (cancelled bool, err error)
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
// 严格设置 RunLevel=HighestAvailable、LogonType=InteractiveToken、仅当前用户 SID，动作不含任何凭据。
func build_quick_login_task_xml(user_sid, exe_path string) ([]byte, string, error) {
	if _, err := quick_login_task_name_for_sid(user_sid); err != nil {
		return nil, "", err
	}
	exe_clean := strings.TrimSpace(exe_path)
	if exe_clean == "" {
		return nil, "", errors.New("empty executable path")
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
		`    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>` + "\r\n" +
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

// parsed_quick_login_task_xml 用于从 schtasks /Query /XML 输出中提取动作路径、参数和权限配置。
type parsed_quick_login_task_xml struct {
	Principals struct {
		Principal []struct {
			UserID    string `xml:"UserId"`
			LogonType string `xml:"LogonType"`
			RunLevel  string `xml:"RunLevel"`
		} `xml:"Principal"`
	} `xml:"Principals"`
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
	// Go encoding/xml 默认仅支持 UTF-8 声明，解析前剥离 encoding="UTF-16" 声明。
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
	ca := strings.TrimSpace(strings.Trim(a, `"`))
	cb := strings.TrimSpace(strings.Trim(b, `"`))
	if ca == "" || cb == "" {
		return false
	}
	na := strings.ReplaceAll(filepath.Clean(ca), "/", `\`)
	nb := strings.ReplaceAll(filepath.Clean(cb), "/", `\`)
	return strings.EqualFold(na, nb)
}

// task_matches_current_exe 判断已注册计划任务的动作路径、参数与提权配置是否与当前程序一致。
func task_matches_current_exe(xml_text, current_exe string) bool {
	cmd, args, run_level, logon_type, ok := extract_task_xml_exec(xml_text)
	if !ok {
		return false
	}
	if !same_executable_path(cmd, current_exe) {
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
	return true
}

// ensure_quick_login_helper_task 确保当前用户的提权计划任务已存在且动作路径指向当前 exe；
// 若任务不存在或升级后 exe 路径发生变化，触发一次 runas 重新注册。
func ensure_quick_login_helper_task(ctx context.Context, backend quick_login_task_backend) (task_name string, registered_now bool, cancelled bool, err error) {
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
	exe_path, err := backend.current_executable_path()
	if err != nil {
		return "", false, false, err
	}

	existing_xml, exists, q_err := backend.query_task_xml(task_name)
	if q_err == nil && exists && task_matches_current_exe(existing_xml, exe_path) {
		return task_name, false, false, nil
	}

	xml_bytes, _, err := build_quick_login_task_xml(sid, exe_path)
	if err != nil {
		return "", false, false, err
	}
	cancelled, reg_err := backend.register_task_elevated(ctx, task_name, xml_bytes)
	if cancelled {
		return task_name, false, true, nil
	}
	if reg_err != nil {
		return task_name, false, false, reg_err
	}
	return task_name, true, false, nil
}

// delete_quick_login_helper_task 删除当前用户的快捷登录提权计划任务（若不存在则视为成功）。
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
	_, exists, q_err := backend.query_task_xml(task_name)
	if q_err == nil && !exists {
		return false, nil
	}
	return backend.delete_task(ctx, task_name)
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

// run_helper_with_task_fallback 按 D4 策略启动提权助手：
// 1. 优先确保计划任务存在且路径匹配，随后通过计划任务免重复 UAC 启动；
// 2. 若注册任务时用户拒绝 UAC（1223），直接静默取消不再重复弹框；
// 3. 若计划任务注册失败、启动失败或未能连入管道，自动退回原 runas 方案。
func run_helper_with_task_fallback(
	ctx context.Context,
	backend quick_login_task_backend,
	run_via_task func(ctx context.Context, task_name string) (quick_login_status, error),
	run_via_runas func(ctx context.Context) (cancelled bool, final_status quick_login_status, err error),
) (launch_mode string, cancelled bool, final_status quick_login_status, err error) {
	if backend != nil && run_via_task != nil {
		task_name, _, reg_cancelled, ensure_err := ensure_quick_login_helper_task(ctx, backend)
		if reg_cancelled {
			return ql_helper_launch_task, true, quick_login_status{}, nil
		}
		if ensure_err == nil && task_name != "" {
			st, task_err := run_via_task(ctx, task_name)
			if task_err == nil {
				return ql_helper_launch_task, false, st, nil
			}
			// 若在任务执行期间主程序已主动取消，不再回退弹 UAC。
			if ctx.Err() != nil {
				return ql_helper_launch_task, false, st, ctx.Err()
			}
		}
	}
	if run_via_runas == nil {
		return ql_helper_launch_runas, false, quick_login_status{}, errors.New("runas fallback unavailable")
	}
	runas_cancelled, st, runas_err := run_via_runas(ctx)
	return ql_helper_launch_runas, runas_cancelled, st, runas_err
}
