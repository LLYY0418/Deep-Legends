package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lol-loot-assistant/spellinput"
)

// spellInputHelperSHA256 由构建脚本经 -X main.spellInputHelperSHA256=<64位小写hex> 注入；
// 空值仅允许在开发构建（buildFingerprint == "" || buildFingerprint == "dev"）中使用。
var spellInputHelperSHA256 = ""

// spellInputEvent 为后端消费的原始召唤师技能计时输入事件。
// Kind: "tab" | "click" | "closed"; Button: "left" | "right"。
type spellInputEvent struct {
	Kind     string
	Down     bool
	Button   string
	X, Y     int
	ClickQPC int64
	TabQPC   int64
}

// spellInputSource 表示一个运行中的输入采集源（本进程内轮询或提权助手命名管道）。
type spellInputSource interface {
	Events() <-chan spellInputEvent
	Close() error
}

// spellInputTaskState 表示管理员助手计划任务的安装状态。
type spellInputTaskState string

const (
	spellInputTaskReady       spellInputTaskState = spellinput.TaskStateReady
	spellInputTaskMissing     spellInputTaskState = spellinput.TaskStateMissing
	spellInputTaskOutdated    spellInputTaskState = spellinput.TaskStateOutdated
	spellInputTaskUnsupported spellInputTaskState = spellinput.TaskStateUnsupported
)

var (
	// errSpellInputDeclined 表示用户在系统管理员确认框（UAC）中点了「否」。
	errSpellInputDeclined = errors.New("spell input admin confirmation declined")
	// errSpellInputNotInstalled 表示管理员助手计划任务缺失、副本丢失或协议已过期，对局中绝不弹窗。
	errSpellInputNotInstalled = errors.New("spell input helper task not installed")
)

// spellInputOptions 描述一次对局的输入采集参数。
type spellInputOptions struct {
	Elevated bool
	GamePID  uint32
	GameHWND uintptr
}

const (
	spellInputEventBufferSize      = 64
	spellInputHandshakeReadTimeout = 5 * time.Second
)

// spellInputEventBus 为无阻塞事件通道：通道满时丢弃最旧事件，绝不阻塞轮询或管道读取。
type spellInputEventBus struct {
	mu     sync.Mutex
	ch     chan spellInputEvent
	closed bool
}

func newSpellInputEventBus(capacity int) *spellInputEventBus {
	if capacity <= 0 {
		capacity = spellInputEventBufferSize
	}
	return &spellInputEventBus{
		ch: make(chan spellInputEvent, capacity),
	}
}

func (b *spellInputEventBus) publish(ev spellInputEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	select {
	case b.ch <- ev:
	default:
		// 通道已满：丢弃最旧一条，再放入新事件。
		select {
		case <-b.ch:
		default:
		}
		select {
		case b.ch <- ev:
		default:
		}
	}
}

func (b *spellInputEventBus) closeWithEvent() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	// 确保结束事件能够送达消费者。
	ev := spellInputEvent{Kind: "closed"}
	select {
	case b.ch <- ev:
	default:
		select {
		case <-b.ch:
		default:
		}
		select {
		case b.ch <- ev:
		default:
		}
	}
	close(b.ch)
}

func (b *spellInputEventBus) events() <-chan spellInputEvent {
	return b.ch
}

// verifySpellInputHelperBinary 在提权启动 spell-input-helper.exe 之前强制核对 SHA-256：
// - 非空 expected_sha256 时必须精确匹配；
// - 空值仅允许开发构建（fingerprint 为空或 "dev"），正式构建为空时直接拒绝。
func verifySpellInputHelperBinary(helper_path, expected_sha256, fingerprint string) error {
	if strings.TrimSpace(helper_path) == "" {
		return errors.New("spell input helper path is empty")
	}
	info, err := os.Lstat(helper_path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("spell input helper is not a regular file")
	}
	expected := strings.TrimSpace(expected_sha256)
	if expected == "" {
		fp := strings.TrimSpace(fingerprint)
		if fp == "" || fp == "dev" {
			return nil
		}
		return errors.New("spell input helper sha256 missing in release build")
	}
	return spellinput.VerifyFileSHA256(helper_path, expected)
}

// resolveBundledSpellInputHelperPath 返回与 loot-service.exe 同目录的 spell-input-helper.exe 路径。
func resolveBundledSpellInputHelperPath() (string, error) {
	self_exe, err := os.Executable()
	if err != nil || strings.TrimSpace(self_exe) == "" {
		return "", errors.New("cannot resolve backend executable path")
	}
	return filepath.Join(filepath.Dir(self_exe), spellinput.HelperCopyFilename), nil
}

// spellInputTaskBackend 抽象计划任务查询、安装与连接能力，便于跨平台离线测试。
type spellInputTaskBackend interface {
	queryTaskState() spellInputTaskState
	installTask(ctx context.Context) error
	openElevatedPipe(ctx context.Context, o spellInputOptions) (io.ReadWriteCloser, error)
}

func querySpellInputTaskWith(backend spellInputTaskBackend) spellInputTaskState {
	if backend == nil {
		return spellInputTaskUnsupported
	}
	return backend.queryTaskState()
}

func installSpellInputTaskWith(ctx context.Context, backend spellInputTaskBackend) error {
	if backend == nil {
		return spellinput.ErrUnsupported
	}
	return backend.installTask(ctx)
}

// startLocalSpellInputSource 启动本进程内非提权轮询源（外服使用）。
func startLocalSpellInputSource(ctx context.Context, deps spellinput.PollDeps, cleanup func()) spellInputSource {
	bus := newSpellInputEventBus(spellInputEventBufferSize)
	run_ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer bus.closeWithEvent()
		defer func() {
			if cleanup != nil {
				cleanup()
			}
		}()
		defer recoverPanic("spell_input.local_poller")
		_ = spellinput.RunPoller(run_ctx, deps, func(ev spellinput.Event) {
			bus.publish(spellInputEvent{
				Kind:     ev.Kind,
				Down:     ev.Down,
				Button:   ev.Button,
				X:        ev.X,
				Y:        ev.Y,
				ClickQPC: ev.ClickQPC,
				TabQPC:   ev.TabQPC,
			})
		})
	}()

	return &funcSpellInputSource{
		bus: bus,
		closeFn: func() error {
			cancel()
			<-done
			return nil
		},
	}
}

// startElevatedSpellInputWith 通过已安装的计划任务启动提权助手并建立命名管道会话。
// 任务缺失或过期时直接返回 errSpellInputNotInstalled，绝不触发 UAC 弹窗。
func startElevatedSpellInputWith(ctx context.Context, backend spellInputTaskBackend, o spellInputOptions) (spellInputSource, error) {
	if backend == nil {
		return nil, spellinput.ErrUnsupported
	}
	if state := backend.queryTaskState(); state != spellInputTaskReady {
		if state == spellInputTaskUnsupported {
			return nil, spellinput.ErrUnsupported
		}
		return nil, errSpellInputNotInstalled
	}
	conn, err := backend.openElevatedPipe(ctx, o)
	if err != nil {
		return nil, err
	}
	return startPipeSpellInputSession(ctx, conn, o)
}

// startPipeSpellInputSession 在已校验对端 PID 的管道连接上完成握手并持续转发助手事件。
func startPipeSpellInputSession(ctx context.Context, conn io.ReadWriteCloser, o spellInputOptions) (spellInputSource, error) {
	if conn == nil {
		return nil, errors.New("spell input pipe connection is nil")
	}
	br := bufio.NewReaderSize(conn, spellinput.MaxLineBytes+64)
	pw := spellinput.NewPipeWriter(conn)

	// 限时等待助手发送 ready（或 reject）。
	hello_done := make(chan struct{})
	go func() {
		defer recoverPanic("spell_input.pipe_handshake")
		timer := time.NewTimer(spellInputHandshakeReadTimeout)
		defer timer.Stop()
		select {
		case <-hello_done:
		case <-ctx.Done():
			_ = conn.Close()
		case <-timer.C:
			_ = conn.Close()
		}
	}()
	hello, err := spellinput.ReadPipeMessage(br)
	close(hello_done)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if hello.Type == spellinput.MsgReject {
		_ = conn.Close()
		reason := strings.TrimSpace(hello.Reason)
		if reason == "" {
			reason = "helper_rejected"
		}
		return nil, errors.New(reason)
	}
	if hello.Type != spellinput.MsgReady {
		_ = conn.Close()
		return nil, errors.New("unexpected helper handshake message")
	}
	if hello.ProtocolVersion != 0 && hello.ProtocolVersion != spellinput.ProtocolVersion {
		_ = conn.Close()
		return nil, errSpellInputNotInstalled
	}

	if err := pw.WriteMsg(&spellinput.PipeMessage{
		Type:            spellinput.MsgStart,
		ProtocolVersion: spellinput.ProtocolVersion,
		GamePID:         o.GamePID,
		GameHWND:        uint64(o.GameHWND),
	}); err != nil {
		_ = conn.Close()
		return nil, err
	}

	bus := newSpellInputEventBus(spellInputEventBufferSize)
	run_ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	var close_once sync.Once
	close_pipe := func() {
		close_once.Do(func() {
			_ = pw.WriteMsg(&spellinput.PipeMessage{Type: spellinput.MsgStop})
			_ = conn.Close()
		})
	}

	go func() {
		defer recoverPanic("spell_input.pipe_cancel")
		select {
		case <-run_ctx.Done():
			close_pipe()
		case <-done:
		}
	}()

	go func() {
		defer close(done)
		defer bus.closeWithEvent()
		defer close_pipe()
		defer recoverPanic("spell_input.pipe_reader")
		for {
			msg, rerr := spellinput.ReadPipeMessage(br)
			if rerr != nil {
				return
			}
			switch msg.Type {
			case spellinput.MsgTab:
				bus.publish(spellInputEvent{
					Kind:   "tab",
					Down:   msg.Down,
					TabQPC: msg.TabQPC,
				})
			case spellinput.MsgClick:
				bus.publish(spellInputEvent{
					Kind:     "click",
					Button:   msg.Button,
					X:        msg.X,
					Y:        msg.Y,
					ClickQPC: msg.ClickQPC,
					TabQPC:   msg.TabQPC,
				})
			}
		}
	}()

	return &funcSpellInputSource{
		bus: bus,
		closeFn: func() error {
			cancel()
			close_pipe()
			<-done
			return nil
		},
	}, nil
}

type funcSpellInputSource struct {
	bus     *spellInputEventBus
	once    sync.Once
	closeFn func() error
}

func (s *funcSpellInputSource) Events() <-chan spellInputEvent {
	return s.bus.events()
}

func (s *funcSpellInputSource) Close() error {
	var err error
	s.once.Do(func() {
		if s.closeFn != nil {
			err = s.closeFn()
		}
	})
	return err
}

// spellInputQPC 返回当前单调时钟计数与每秒频率。
func spellInputQPC() (int64, int64) {
	return spellinput.QPC()
}
