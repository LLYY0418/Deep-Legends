package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"lol-loot-assistant/spellinput"
)

const helperStartHandshakeTimeout = 5 * time.Second

// rejectHelperSession 在自检失败（例如自身目录 ACL 不可信或父进程不可信）时向父进程回报原因并关闭管道。
func rejectHelperSession(conn io.ReadWriteCloser, reason string) error {
	if conn == nil {
		return errors.New("helper pipe connection is nil")
	}
	defer conn.Close()
	pw := spellinput.NewPipeWriter(conn)
	return pw.WriteMsg(&spellinput.PipeMessage{
		Type:   spellinput.MsgReject,
		Reason: reason,
	})
}

// runHelperSession 在管理员助手进程中运行单次管道会话：
// 1. 发送 ready 握手；
// 2. 在 5 秒内读取 start（含协议版本、GamePID、GameHWND）；
// 3. 后台监听父进程发来的 stop 指令或管道断开，立即取消轮询；
// 4. 运行轮询状态机并通过管道实时发送 tab / click 事件，直到任一退出条件触发。
func runHelperSession(
	ctx context.Context,
	conn io.ReadWriteCloser,
	deps_factory func(game_pid uint32, game_hwnd uintptr) (spellinput.PollDeps, func(), error),
	on_abort func(),
) error {
	if conn == nil {
		return errors.New("helper pipe connection is nil")
	}
	if deps_factory == nil {
		_ = conn.Close()
		return errors.New("helper poll deps factory is nil")
	}
	defer conn.Close()

	br := bufio.NewReaderSize(conn, spellinput.MaxLineBytes+64)
	pw := spellinput.NewPipeWriter(conn)

	if err := pw.WriteMsg(&spellinput.PipeMessage{
		Type:            spellinput.MsgReady,
		ProtocolVersion: spellinput.ProtocolVersion,
	}); err != nil {
		return err
	}

	// 若父进程在握手后未及时发送 start，5 秒内主动关闭管道避免助手僵死。
	start_received := make(chan struct{})
	go func() {
		timer := time.NewTimer(helperStartHandshakeTimeout)
		defer timer.Stop()
		select {
		case <-start_received:
		case <-ctx.Done():
			_ = conn.Close()
		case <-timer.C:
			_ = conn.Close()
		}
	}()

	start_msg, err := spellinput.ReadPipeMessage(br)
	close(start_received)
	if err != nil {
		return err
	}
	if start_msg.Type != spellinput.MsgStart {
		return errors.New("expected start message")
	}

	deps, cleanup, err := deps_factory(start_msg.GamePID, uintptr(start_msg.GameHWND))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}

	run_ctx, run_cancel := context.WithCancel(ctx)
	defer run_cancel()

	var stopping atomic.Bool
	trigger_abort := func() {
		if on_abort != nil {
			on_abort()
		}
	}

	// 监听对局结束（stop）或管道断开。
	go func() {
		for {
			msg, read_err := spellinput.ReadPipeMessage(br)
			if read_err != nil {
				if !stopping.Load() {
					run_cancel()
					trigger_abort()
				}
				return
			}
			if msg.Type == spellinput.MsgStop {
				stopping.Store(true)
				run_cancel()
				return
			}
		}
	}()

	_ = spellinput.RunPoller(run_ctx, deps, func(ev spellinput.Event) {
		var msg spellinput.PipeMessage
		switch ev.Kind {
		case "tab":
			msg = spellinput.PipeMessage{
				Type:   spellinput.MsgTab,
				Down:   ev.Down,
				TabQPC: ev.TabQPC,
			}
		case "click":
			msg = spellinput.PipeMessage{
				Type:     spellinput.MsgClick,
				Button:   ev.Button,
				X:        ev.X,
				Y:        ev.Y,
				ClickQPC: ev.ClickQPC,
				TabQPC:   ev.TabQPC,
			}
		default:
			return
		}
		if write_err := pw.WriteMsg(&msg); write_err != nil {
			run_cancel()
			trigger_abort()
		}
	})

	stopping.Store(true)
	return nil
}
