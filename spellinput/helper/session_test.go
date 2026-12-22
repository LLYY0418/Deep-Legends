package main

import (
	"bufio"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"lol-loot-assistant/spellinput"
)

type stubHelperPollDeps struct {
	step  atomic.Int32
	alive atomic.Bool
}

func (s *stubHelperPollDeps) KeyState(vk int) uint16 {
	n := s.step.Load()
	if vk == spellinput.VKTab && n >= 1 {
		return 0x8000
	}
	if vk == spellinput.VKLeftButton && n == 2 {
		return 0x0001
	}
	return 0
}
func (s *stubHelperPollDeps) CursorPos() (int, int, bool) { return 888, 444, true }
func (s *stubHelperPollDeps) ButtonsSwapped() bool        { return false }
func (s *stubHelperPollDeps) IsGameForeground() bool      { return true }
func (s *stubHelperPollDeps) IsGameWindowAlive() bool     { return s.alive.Load() }
func (s *stubHelperPollDeps) QPC() (int64, int64)         { return int64(s.step.Load()+1) * 1000, 10_000_000 }
func (s *stubHelperPollDeps) Wait(ctx context.Context, _ time.Duration) error {
	s.step.Add(1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Millisecond):
		return nil
	}
}

func TestHelperSessionForwardsEventsAndStopsOnPipeClose(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()

	deps := &stubHelperPollDeps{}
	deps.alive.Store(true)

	var aborted atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- runHelperSession(context.Background(), client, func(uint32, uintptr) (spellinput.PollDeps, func(), error) {
			return deps, nil, nil
		}, func() {
			aborted.Store(true)
		})
	}()

	br := bufio.NewReader(server)
	pw := spellinput.NewPipeWriter(server)

	// 1. 先收到 ready。
	ready, err := spellinput.ReadPipeMessage(br)
	if err != nil || ready.Type != spellinput.MsgReady || ready.ProtocolVersion != spellinput.ProtocolVersion {
		t.Fatalf("ready = (%+v, %v)", ready, err)
	}
	// 2. 父进程发送 start。
	if err := pw.WriteMsg(&spellinput.PipeMessage{
		Type:            spellinput.MsgStart,
		ProtocolVersion: spellinput.ProtocolVersion,
		GamePID:         1234,
		GameHWND:        0x1234,
	}); err != nil {
		t.Fatalf("write start: %v", err)
	}
	// 3. 收到 tab down 和 click。
	m1, err := spellinput.ReadPipeMessage(br)
	if err != nil || m1.Type != spellinput.MsgTab || !m1.Down {
		t.Fatalf("m1 = (%+v, %v)", m1, err)
	}
	m2, err := spellinput.ReadPipeMessage(br)
	if err != nil || m2.Type != spellinput.MsgClick || m2.Button != "left" || m2.X != 888 || m2.Y != 444 {
		t.Fatalf("m2 = (%+v, %v)", m2, err)
	}

	// 4. 模拟管道断开，助手必须立即退出并触发 abort 回调。
	_ = server.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHelperSession returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper session did not exit after pipe disconnect")
	}
	if !aborted.Load() {
		t.Fatal("expected abort callback on unexpected pipe disconnect")
	}
}

func TestHelperSessionExitsWhenParentKilled(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()

	deps := &stubHelperPollDeps{}
	deps.alive.Store(true)

	parent_ctx, kill_parent := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runHelperSession(parent_ctx, client, func(uint32, uintptr) (spellinput.PollDeps, func(), error) {
			return deps, nil, nil
		}, nil)
	}()

	br := bufio.NewReader(server)
	pw := spellinput.NewPipeWriter(server)
	if _, err := spellinput.ReadPipeMessage(br); err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if err := pw.WriteMsg(&spellinput.PipeMessage{
		Type:            spellinput.MsgStart,
		ProtocolVersion: spellinput.ProtocolVersion,
		GamePID:         1234,
		GameHWND:        0x1234,
	}); err != nil {
		t.Fatalf("write start: %v", err)
	}

	// 模拟父进程被杀（WaitForSingleObject 返回 → 取消 session_ctx）。
	kill_parent()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("helper session did not exit when parent context was cancelled")
	}
}
