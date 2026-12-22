package spellinput

import (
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

// SessionFile 保存计划任务启动助手所需的一次性握手参数（仅含管道名、父 PID 与时间戳）。
type SessionFile struct {
	Version   int    `json:"v"`
	PipeName  string `json:"pipe_name"`
	ParentPID uint32 `json:"parent_pid"`
	CreatedAt int64  `json:"created_at_unix_ms"`
}

// ACLEntry 描述单条目录 DACL 允许项，用于跨平台可单测的管理员写权限校验。
type ACLEntry struct {
	TrusteeSID string
	AccessMask uint32
	IsAllow    bool
}

// ACLWriteMask 为 Windows 文件/目录写与权限修改掩码位集合（任一位被非管理员持有均视为不可信目录）。
const ACLWriteMask uint32 = 0x00000002 | // FILE_WRITE_DATA / FILE_ADD_FILE
	0x00000004 | // FILE_APPEND_DATA / FILE_ADD_SUBDIRECTORY
	0x00000010 | // FILE_WRITE_EA
	0x00000040 | // FILE_DELETE_CHILD
	0x00000100 | // FILE_WRITE_ATTRIBUTES
	0x00010000 | // DELETE
	0x00040000 | // WRITE_DAC
	0x00080000 | // WRITE_OWNER
	0x10000000 | // GENERIC_ALL
	0x40000000 // GENERIC_WRITE

// 计划任务状态枚举字符串常量。
const (
	TaskStateReady       = "ready"
	TaskStateMissing     = "missing"
	TaskStateOutdated    = "outdated"
	TaskStateUnsupported = "unsupported"
)

// HelperRootDir 返回管理员只写根目录：%ProgramFiles%\DeepLegends\SpellInputHelper。
func HelperRootDir(program_files string) (string, error) {
	base := NormalizeWindowsPath(program_files)
	if base == "" {
		return "", errors.New("ProgramFiles directory is empty")
	}
	return strings.TrimRight(base, `\`) + `\` + ProgramFilesSubdir, nil
}

// HelperVersionDir 返回指定协议版本的管理员副本目录：%ProgramFiles%\DeepLegends\SpellInputHelper\<ver>。
func HelperVersionDir(program_files string, protocol_version int) (string, error) {
	if protocol_version <= 0 {
		return "", errors.New("invalid helper protocol version")
	}
	root, err := HelperRootDir(program_files)
	if err != nil {
		return "", err
	}
	return root + `\` + strconv.Itoa(protocol_version), nil
}

// HelperCopyPath 返回指定协议版本的助手副本路径：%ProgramFiles%\DeepLegends\SpellInputHelper\<ver>\spell-input-helper.exe。
func HelperCopyPath(program_files string, protocol_version int) (string, error) {
	ver_dir, err := HelperVersionDir(program_files, protocol_version)
	if err != nil {
		return "", err
	}
	return ver_dir + `\` + HelperCopyFilename, nil
}

// NormalizeWindowsPath 统一 Windows 风格反斜杠与首尾空白/引号。
func NormalizeWindowsPath(p string) string {
	trimmed := strings.TrimSpace(strings.Trim(p, `"`))
	if trimmed == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(trimmed, "/", `\`)
	for strings.Contains(cleaned, `\\`) {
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

// SameExecutablePath 忽略大小写与冗余分隔符比对两个可执行文件路径是否指向同一文件。
func SameExecutablePath(a, b string) bool {
	na := NormalizeWindowsPath(a)
	nb := NormalizeWindowsPath(b)
	if na == "" || nb == "" {
		return false
	}
	return strings.EqualFold(na, nb)
}

// IsPathWithinDir 判断 file_path 是否严格位于 base_dir 之下（防前缀误匹配与 .. 穿越）。
func IsPathWithinDir(file_path, base_dir string) bool {
	fp := NormalizeWindowsPath(file_path)
	bd := NormalizeWindowsPath(base_dir)
	if fp == "" || bd == "" || strings.Contains(fp, "..") || strings.Contains(bd, "..") {
		return false
	}
	prefix := strings.TrimRight(bd, `\`) + `\`
	if len(fp) <= len(prefix) {
		return false
	}
	return strings.EqualFold(fp[:len(prefix)], prefix)
}

// IsHelperDirDACLTrusted 校验目录 DACL 是否严格仅允许 SYSTEM/Administrators/TrustedInstaller 写入；
// 只要存在任意非管理员 SID 持有写/改/删权限或 DACL 为空，均判定为不可信。
func IsHelperDirDACLTrusted(aces []ACLEntry) bool {
	if len(aces) == 0 {
		return false
	}
	has_admin_or_system := false
	for _, ace := range aces {
		if !ace.IsAllow {
			continue
		}
		sid := strings.ToUpper(strings.TrimSpace(ace.TrusteeSID))
		is_trusted_writer := sid == "S-1-5-18" || // LOCAL_SYSTEM
			sid == "S-1-5-32-544" || // BUILTIN\Administrators
			sid == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" // TrustedInstaller
		if is_trusted_writer {
			has_admin_or_system = true
			continue
		}
		if ace.AccessMask&ACLWriteMask != 0 {
			return false
		}
	}
	return has_admin_or_system
}

// IsTrustedParentExecutable 校验计划任务助手的父进程映像路径是否位于当前用户安装目录下，
// 且父进程与助手为同一用户 SID。
func IsTrustedParentExecutable(parent_exe, parent_sid, helper_sid, local_app_data string, installed_dirs []string) bool {
	if strings.TrimSpace(parent_sid) == "" || strings.TrimSpace(helper_sid) == "" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(parent_sid), strings.TrimSpace(helper_sid)) {
		return false
	}
	norm_exe := NormalizeWindowsPath(parent_exe)
	if norm_exe == "" || !strings.HasSuffix(strings.ToLower(norm_exe), ".exe") {
		return false
	}

	candidates := make([]string, 0, len(installed_dirs)+1)
	for _, dir := range installed_dirs {
		if norm_dir := NormalizeWindowsPath(dir); norm_dir != "" {
			candidates = append(candidates, norm_dir)
		}
	}
	if lad := NormalizeWindowsPath(local_app_data); lad != "" {
		candidates = append(candidates, strings.TrimRight(lad, `\`)+`\Programs\Deep Legends`)
	}
	for _, dir := range candidates {
		if IsPathWithinDir(norm_exe, dir) {
			return true
		}
	}
	return false
}

// TaskNameForSID 根据当前用户 SID 生成固定计划任务名：DeepLegendsSpellInputHelper-<SID>。
func TaskNameForSID(sid string) (string, error) {
	cleaned := strings.TrimSpace(sid)
	if cleaned == "" {
		return "", errors.New("empty user sid")
	}
	var b strings.Builder
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		is_valid := (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '-'
		if !is_valid {
			return "", errors.New("invalid character in user sid")
		}
		b.WriteByte(ch)
	}
	return TaskNamePrefix + b.String(), nil
}

// BuildTaskXML 生成 Windows Task Scheduler 1.2 规范的任务 XML（UTF-16LE 带 BOM）。
// 严格设置 RunLevel=HighestAvailable、LogonType=InteractiveToken、仅当前用户 SID、
// ExecutionTimeLimit=PT0S（一局超过 30 分钟不退出）、MultipleInstancesPolicy=StopExisting。
func BuildTaskXML(user_sid, helper_copy_exe string) ([]byte, string, error) {
	if _, err := TaskNameForSID(user_sid); err != nil {
		return nil, "", err
	}
	exe_clean := strings.TrimSpace(helper_copy_exe)
	if exe_clean == "" {
		return nil, "", errors.New("empty helper copy path")
	}
	escaped_sid := xmlEscapeText(strings.TrimSpace(user_sid))
	escaped_exe := xmlEscapeText(exe_clean)
	escaped_arg := xmlEscapeText(TaskArgServe)

	xml_str := `<?xml version="1.0" encoding="UTF-16"?>` + "\r\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\r\n" +
		`  <RegistrationInfo>` + "\r\n" +
		`    <Description>Deep Legends Spell Input Helper</Description>` + "\r\n" +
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
		`    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>` + "\r\n" +
		`    <Priority>7</Priority>` + "\r\n" +
		`  </Settings>` + "\r\n" +
		`  <Actions Context="Author">` + "\r\n" +
		`    <Exec>` + "\r\n" +
		`      <Command>` + escaped_exe + `</Command>` + "\r\n" +
		`      <Arguments>` + escaped_arg + `</Arguments>` + "\r\n" +
		`    </Exec>` + "\r\n" +
		`  </Actions>` + "\r\n" +
		`</Task>` + "\r\n"

	return encodeUTF16LEWithBOM(xml_str), xml_str, nil
}

func xmlEscapeText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func encodeUTF16LEWithBOM(s string) []byte {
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

// DecodeTaskXMLBytes 兼容 UTF-16LE（带 BOM）与 UTF-8 的任务 XML 解码。
func DecodeTaskXMLBytes(raw []byte) string {
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		u16 := make([]uint16, 0, (len(raw)-2)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			u16 = append(u16, uint16(raw[i])|uint16(raw[i+1])<<8)
		}
		return string(utf16.Decode(u16))
	}
	return strings.TrimPrefix(string(raw), "\xEF\xBB\xBF")
}

type parsedTaskXML struct {
	Principals struct {
		Principal []struct {
			UserID    string `xml:"UserId"`
			LogonType string `xml:"LogonType"`
			RunLevel  string `xml:"RunLevel"`
		} `xml:"Principal"`
	} `xml:"Principals"`
	Settings struct {
		MultipleInstancesPolicy string `xml:"MultipleInstancesPolicy"`
		ExecutionTimeLimit      string `xml:"ExecutionTimeLimit"`
	} `xml:"Settings"`
	Actions struct {
		Exec []struct {
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:"Exec"`
	} `xml:"Actions"`
}

// TaskMatchesCurrentConfig 判断任务 XML 是否精确匹配当前协议版本的副本路径、参数及策略。
func TaskMatchesCurrentConfig(xml_text, expected_helper_exe string) bool {
	cleaned := strings.TrimSpace(xml_text)
	cleaned = strings.Replace(cleaned, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	cleaned = strings.Replace(cleaned, `encoding="utf-16"`, `encoding="UTF-8"`, 1)
	var parsed parsedTaskXML
	if err := xml.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return false
	}
	if len(parsed.Actions.Exec) == 0 {
		return false
	}
	cmd := strings.TrimSpace(strings.Trim(parsed.Actions.Exec[0].Command, `"`))
	args := strings.TrimSpace(parsed.Actions.Exec[0].Arguments)
	if !SameExecutablePath(cmd, expected_helper_exe) {
		return false
	}
	if args != TaskArgServe {
		return false
	}
	if len(parsed.Principals.Principal) > 0 {
		run_level := strings.TrimSpace(parsed.Principals.Principal[0].RunLevel)
		logon_type := strings.TrimSpace(parsed.Principals.Principal[0].LogonType)
		if run_level != "" && !strings.EqualFold(run_level, "HighestAvailable") {
			return false
		}
		if logon_type != "" && !strings.EqualFold(logon_type, "InteractiveToken") {
			return false
		}
	}
	policy := strings.TrimSpace(parsed.Settings.MultipleInstancesPolicy)
	if policy != "" && !strings.EqualFold(policy, "StopExisting") {
		return false
	}
	limit := strings.TrimSpace(parsed.Settings.ExecutionTimeLimit)
	if !strings.EqualFold(limit, "PT0S") {
		return false
	}
	return true
}

// EvaluateTaskState 综合任务存在性、任务 XML 配置与副本文件存在性，返回 ready / missing / outdated。
func EvaluateTaskState(xml_text string, task_exists bool, copy_exists bool, expected_helper_exe string) string {
	if !task_exists {
		return TaskStateMissing
	}
	if !TaskMatchesCurrentConfig(xml_text, expected_helper_exe) {
		return TaskStateOutdated
	}
	if !copy_exists {
		return TaskStateMissing
	}
	return TaskStateReady
}

// SessionPath 返回本程序在 %LOCALAPPDATA% 下的会话文件路径。
func SessionPath(local_app_data string) (string, error) {
	base := strings.TrimSpace(local_app_data)
	if base == "" {
		base = strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	}
	if base == "" {
		return "", errors.New("LOCALAPPDATA is not set")
	}
	return filepath.Join(base, SessionDirName, SessionFilename), nil
}

// EncodeSessionFile 序列化一次性握手会话文件。
func EncodeSessionFile(pipe_name string, parent_pid uint32, now time.Time) ([]byte, error) {
	if !ValidatePipeName(pipe_name) {
		return nil, errors.New("invalid pipe name for session file")
	}
	if parent_pid == 0 {
		return nil, errors.New("parent pid is zero")
	}
	payload := SessionFile{
		Version:   ProtocolVersion,
		PipeName:  pipe_name,
		ParentPID: parent_pid,
		CreatedAt: now.UnixMilli(),
	}
	return json.Marshal(payload)
}

// ReadAndConsumeSessionFile 读取会话文件后立即删除，并严格校验字段合法性与 30 秒时效。
func ReadAndConsumeSessionFile(session_path string, now time.Time) (SessionFile, error) {
	if strings.TrimSpace(session_path) == "" {
		return SessionFile{}, errors.New("empty session path")
	}
	defer os.Remove(session_path)

	info, err := os.Lstat(session_path)
	if err != nil {
		return SessionFile{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return SessionFile{}, errors.New("session file is not a regular file")
	}
	if info.Size() <= 0 || info.Size() > 2048 {
		return SessionFile{}, errors.New("session file size out of range")
	}
	raw, err := os.ReadFile(session_path)
	if err != nil {
		return SessionFile{}, err
	}
	var sess SessionFile
	if err := json.Unmarshal(raw, &sess); err != nil {
		return SessionFile{}, err
	}
	if sess.Version != ProtocolVersion || !ValidatePipeName(sess.PipeName) || sess.ParentPID == 0 || sess.CreatedAt <= 0 {
		return SessionFile{}, errors.New("invalid session file payload")
	}
	created := time.UnixMilli(sess.CreatedAt)
	age := now.Sub(created)
	if age < -SessionFutureSkew || age > SessionMaxAge {
		return SessionFile{}, errors.New("helper session file expired")
	}
	return sess, nil
}

// KnownHelperFilenames 返回允许卸载程序在版本子目录中删除的已知文件名集合。
func KnownHelperFilenames() []string {
	return []string{HelperCopyFilename, HelperCopyTempFilename}
}

// SafeRemoveHelperRoot 安全清理 %ProgramFiles%\DeepLegends\SpellInputHelper 目录：
// 1. 绝不跟随符号链接或 Windows 目录联接点（重解析点）；
// 2. 仅删除纯数字协议版本子目录中本程序已知的文件（spell-input-helper.exe / .tmp）；
// 3. 子目录与根目录仅在为空时删除，绝不递归删除未知文件或目录。
func SafeRemoveHelperRoot(helper_root string, is_reparse_point func(path string) (bool, error)) error {
	root := strings.TrimSpace(helper_root)
	if root == "" {
		return nil
	}
	if is_reparse_point == nil {
		is_reparse_point = defaultIsReparsePoint
	}
	info, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	if reparse, err := is_reparse_point(root); err != nil || reparse {
		return nil
	}

	known_files := make(map[string]bool)
	for _, name := range KnownHelperFilenames() {
		known_files[strings.ToLower(name)] = true
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		child_path := filepath.Join(root, name)
		child_info, lerr := os.Lstat(child_path)
		if lerr != nil {
			continue
		}
		// 绝不跟随符号链接或联接点。
		if child_info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if reparse, rerr := is_reparse_point(child_path); rerr != nil || reparse {
			continue
		}
		// 仅处理纯数字协议版本子目录（如 "1"、"2"）。
		if !child_info.IsDir() || !isAllASCIIUint(name) {
			continue
		}
		sub_entries, serr := os.ReadDir(child_path)
		if serr != nil {
			continue
		}
		for _, sub := range sub_entries {
			if !known_files[strings.ToLower(sub.Name())] {
				continue
			}
			file_path := filepath.Join(child_path, sub.Name())
			finfo, ferr := os.Lstat(file_path)
			if ferr != nil || finfo.IsDir() || finfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if reparse, rerr := is_reparse_point(file_path); rerr != nil || reparse {
				continue
			}
			_ = os.Remove(file_path)
		}
		// 只有子目录完全为空时 os.Remove 才会成功；含未知文件时自动保留。
		_ = os.Remove(child_path)
	}

	// 仅在根目录为空时删除；若成功，顺便尝试单层删除空的 DeepLegends 父目录。
	if err := os.Remove(root); err == nil {
		parent := filepath.Dir(root)
		if strings.EqualFold(filepath.Base(parent), "DeepLegends") {
			if pinfo, perr := os.Lstat(parent); perr == nil && pinfo.IsDir() && pinfo.Mode()&os.ModeSymlink == 0 {
				if reparse, rerr := is_reparse_point(parent); rerr == nil && !reparse {
					_ = os.Remove(parent)
				}
			}
		}
	}
	return nil
}

func defaultIsReparsePoint(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSymlink != 0, nil
}

func isAllASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
