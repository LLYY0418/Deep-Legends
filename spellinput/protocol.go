package spellinput

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// ProtocolVersion 为管理员助手协议版本。
	// 仅当管道协议、会话文件格式、任务策略或助手行为变化时递增；
	// 主程序平时升级但协议版本不变时直接复用管理员目录中的已安装副本，不触发 UAC。
	ProtocolVersion = 1

	// TaskNamePrefix 为计划任务名前缀，与旧版 DeepLegendsQuickLoginHelper- 严格隔离。
	TaskNamePrefix = "DeepLegendsSpellInputHelper-"
	// ProgramFilesSubdir 为管理员只写副本目录相对 %ProgramFiles% 的固定子路径。
	ProgramFilesSubdir = `DeepLegends\SpellInputHelper`
	// HelperCopyFilename 为管理员目录中助手副本的固定文件名。
	HelperCopyFilename = "spell-input-helper.exe"
	// HelperCopyTempFilename 为原子替换时使用的临时文件名。
	HelperCopyTempFilename = "spell-input-helper.exe.tmp"
	// TaskArgServe 为计划任务动作固定参数，绝不含动态路径或敏感信息。
	TaskArgServe = "--serve"

	// PipePrefix 为本机命名管道短名前缀，用于防路径注入校验。
	PipePrefix = "deep-legends-si-"
	// MaxLineBytes 为命名管道单条 NDJSON 消息字节上限，防恶意超长消息耗尽内存。
	MaxLineBytes = 4096

	// SessionDirName 与 SessionFilename 为 %LOCALAPPDATA% 下的一次性握手会话文件位置。
	SessionDirName  = "LOLLootAssistant"
	SessionFilename = "spell-input-helper-session.json"
	// SessionMaxAge 为会话文件有效期上限（30 秒）。
	SessionMaxAge = 30 * time.Second
	// SessionFutureSkew 为允许的系统时钟轻微回拨容差（5 秒）。
	SessionFutureSkew = 5 * time.Second
)

// 命名管道消息类型常量。
const (
	MsgReady  = "ready"
	MsgReject = "reject"
	MsgStart  = "start"
	MsgStop   = "stop"
	MsgTab    = "tab"
	MsgClick  = "click"
)

// 助手自检拒绝原因常量。
const (
	RejectUntrustedLocation = "helper_untrusted_location"
	RejectUntrustedParent   = "helper_untrusted_parent"
	RejectProtocolMismatch  = "helper_protocol_mismatch"
)

// ErrUnsupported 表示当前平台不支持 Windows 提权助手能力。
var ErrUnsupported = errors.New("spell input helper unsupported on this platform")

// PipeMessage 定义主程序与管理员助手之间的 NDJSON 通信协议。
type PipeMessage struct {
	Type            string `json:"type"`
	ProtocolVersion int    `json:"protocol_version,omitempty"`
	Reason          string `json:"reason,omitempty"`
	GamePID         uint32 `json:"game_pid,omitempty"`
	GameHWND        uint64 `json:"game_hwnd,omitempty"`
	Down            bool   `json:"down,omitempty"`
	Button          string `json:"button,omitempty"`
	X               int    `json:"x,omitempty"`
	Y               int    `json:"y,omitempty"`
	ClickQPC        int64  `json:"click_qpc,omitempty"`
	TabQPC          int64  `json:"tab_qpc,omitempty"`
}

// ValidatePipeMessage 校验单条协议消息的字段合法性，拒绝非法类型或非法按键名。
func ValidatePipeMessage(msg *PipeMessage) error {
	if msg == nil {
		return errors.New("nil pipe message")
	}
	switch msg.Type {
	case MsgReady, MsgReject, MsgStop:
		return nil
	case MsgStart:
		if msg.ProtocolVersion != ProtocolVersion {
			return errors.New("protocol version mismatch")
		}
		if msg.GameHWND == 0 {
			return errors.New("start message missing game_hwnd")
		}
		return nil
	case MsgTab:
		return nil
	case MsgClick:
		if msg.Button != "left" && msg.Button != "right" {
			return errors.New("invalid click button")
		}
		return nil
	default:
		return errors.New("unknown pipe message type")
	}
}

// GeneratePipeName 生成含 128 位密码学随机串的本机命名管道短名。
func GeneratePipeName() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return PipePrefix + hex.EncodeToString(raw[:]), nil
}

// ValidatePipeName 校验命名管道短名格式，防止路径穿越或伪造管道名。
func ValidatePipeName(name string) bool {
	if !strings.HasPrefix(name, PipePrefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, PipePrefix)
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

// ValidatePipePeerPID 校验命名管道对端进程 PID 是否与预期一致。
func ValidatePipePeerPID(actual_pid, expected_pid uint32) error {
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

// PipeWriter 提供线程安全的 NDJSON 写入器，强制检查单条消息长度上限。
type PipeWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// NewPipeWriter 创建管道消息写入器。
func NewPipeWriter(w io.Writer) *PipeWriter {
	return &PipeWriter{w: w}
}

// WriteMsg 序列化并写入单条 NDJSON 消息。
func (pw *PipeWriter) WriteMsg(msg *PipeMessage) error {
	if pw == nil || pw.w == nil || msg == nil {
		return errors.New("pipe writer unavailable")
	}
	if err := ValidatePipeMessage(msg); err != nil {
		return err
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(raw) > MaxLineBytes {
		return errors.New("pipe message exceeds size limit")
	}
	buf := make([]byte, len(raw)+1)
	copy(buf, raw)
	buf[len(raw)] = '\n'

	pw.mu.Lock()
	defer pw.mu.Unlock()
	_, err = pw.w.Write(buf)
	return err
}

// ReadPipeMessage 从带长度上限的读取器解析单条 NDJSON 消息。
// 超过 MaxLineBytes 立即拒绝，绝不把恶意超长行全部读入内存。
func ReadPipeMessage(br *bufio.Reader) (*PipeMessage, error) {
	if br == nil {
		return nil, errors.New("pipe reader unavailable")
	}
	line, err := readBoundedLine(br, MaxLineBytes+1)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, errors.New("empty pipe message")
	}
	if len(trimmed) > MaxLineBytes {
		return nil, errors.New("pipe message exceeds size limit")
	}
	var msg PipeMessage
	if dec_err := json.Unmarshal(trimmed, &msg); dec_err != nil {
		return nil, dec_err
	}
	if err := ValidatePipeMessage(&msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// readBoundedLine 读取以 '\n' 结尾的单行，最多读取 max_bytes 字节；超出上限立即报错返回。
func readBoundedLine(br *bufio.Reader, max_bytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > max_bytes {
			return nil, errors.New("pipe line exceeds size limit")
		}
		buf = append(buf, frag...)
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return buf, nil
		}
		return nil, err
	}
}

// SHA256File 计算指定文件的 SHA-256（小写十六进制）。
func SHA256File(file_path string) (string, error) {
	f, err := os.Open(file_path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyFileSHA256 核对文件的 SHA-256 是否与预期十六进制摘要一致。
func VerifyFileSHA256(file_path, expected_hex string) error {
	expected := strings.ToLower(strings.TrimSpace(expected_hex))
	if len(expected) != 64 {
		return errors.New("invalid expected sha256 digest")
	}
	for i := 0; i < len(expected); i++ {
		ch := expected[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return errors.New("invalid hex character in expected sha256 digest")
		}
	}
	actual, err := SHA256File(file_path)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return errors.New("spell input helper sha256 mismatch")
	}
	return nil
}
