package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"lol-loot-assistant/spellinput"
)

type fakeSpellInputBackend struct {
	state      spellInputTaskState
	installErr error
	openErr    error
	openConn   io.ReadWriteCloser
	installCnt atomic.Int32
	openCnt    atomic.Int32
}

func (f *fakeSpellInputBackend) queryTaskState() spellInputTaskState {
	return f.state
}

func (f *fakeSpellInputBackend) installTask(context.Context) error {
	f.installCnt.Add(1)
	return f.installErr
}

func (f *fakeSpellInputBackend) openElevatedPipe(context.Context, spellInputOptions) (io.ReadWriteCloser, error) {
	f.openCnt.Add(1)
	if f.openErr != nil {
		return nil, f.openErr
	}
	return f.openConn, nil
}

func TestSpellInputVerifyHelperBinarySHA256(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, spellinput.HelperCopyFilename)
	data := []byte("helper-exe-bytes")
	if err := os.WriteFile(bin, data, 0600); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	sum := sha256.Sum256(data)
	valid_hex := hex.EncodeToString(sum[:])

	// 1. 哈希匹配 → 放行。
	if err := verifySpellInputHelperBinary(bin, valid_hex, "abc123def456"); err != nil {
		t.Fatalf("matching sha256 should pass: %v", err)
	}
	// 2. 哈希不符 → 拒绝。
	if err := verifySpellInputHelperBinary(bin, strings.Repeat("a", 64), "abc123def456"); err == nil {
		t.Fatal("mismatched sha256 must be rejected")
	}
	// 3. 正式构建空哈希 → 拒绝。
	if err := verifySpellInputHelperBinary(bin, "", "abc123def456"); err == nil {
		t.Fatal("empty sha256 in release build must be rejected")
	}
	// 4. 开发构建（dev）空哈希 → 允许。
	if err := verifySpellInputHelperBinary(bin, "", "dev"); err != nil {
		t.Fatalf("empty sha256 in dev build should be allowed: %v", err)
	}
}

func TestSpellInputInstallDeclinedAndTaskStates(t *testing.T) {
	// 用户在系统确认点「否」→ 返回 errSpellInputDeclined。
	b := &fakeSpellInputBackend{state: spellInputTaskMissing, installErr: errSpellInputDeclined}
	if err := installSpellInputTaskWith(context.Background(), b); !errors.Is(err, errSpellInputDeclined) {
		t.Fatalf("got %v, want errSpellInputDeclined", err)
	}

	// 对局中任务丢失（missing）→ 返回 errSpellInputNotInstalled，绝不触发安装/弹窗。
	if _, err := startElevatedSpellInputWith(context.Background(), b, spellInputOptions{Elevated: true, GameHWND: 1}); !errors.Is(err, errSpellInputNotInstalled) {
		t.Fatalf("missing task got %v, want errSpellInputNotInstalled", err)
	}
	if b.openCnt.Load() != 0 {
		t.Fatal("must not open pipe when task is missing")
	}

	// 协议升级（outdated）→ 返回 errSpellInputNotInstalled，绝不弹窗。
	b.state = spellInputTaskOutdated
	if querySpellInputTaskWith(b) != spellInputTaskOutdated {
		t.Fatalf("expected outdated state")
	}
	if _, err := startElevatedSpellInputWith(context.Background(), b, spellInputOptions{Elevated: true, GameHWND: 1}); !errors.Is(err, errSpellInputNotInstalled) {
		t.Fatalf("outdated task got %v, want errSpellInputNotInstalled", err)
	}
}

func TestSpellInputPipeSessionForwardsAndHandlesDisconnect(t *testing.T) {
	parent_conn, helper_conn := net.Pipe()
	defer helper_conn.Close()

	// 模拟助手侧：发 ready → 读 start → 发 tab + click → 断开管道。
	helper_done := make(chan error, 1)
	go func() {
		pw := spellinput.NewPipeWriter(helper_conn)
		br := bufio.NewReader(helper_conn)
		if err := pw.WriteMsg(&spellinput.PipeMessage{Type: spellinput.MsgReady, ProtocolVersion: spellinput.ProtocolVersion}); err != nil {
			helper_done <- err
			return
		}
		start, err := spellinput.ReadPipeMessage(br)
		if err != nil || start.Type != spellinput.MsgStart || start.GamePID != 77 || start.GameHWND != 99 {
			helper_done <- errors.New("unexpected start")
			return
		}
		_ = pw.WriteMsg(&spellinput.PipeMessage{Type: spellinput.MsgTab, Down: true, TabQPC: 100})
		_ = pw.WriteMsg(&spellinput.PipeMessage{Type: spellinput.MsgClick, Button: "right", X: 200, Y: 300, ClickQPC: 150, TabQPC: 100})
		_ = helper_conn.Close()
		helper_done <- nil
	}()

	b := &fakeSpellInputBackend{state: spellInputTaskReady, openConn: parent_conn}
	src, err := startElevatedSpellInputWith(context.Background(), b, spellInputOptions{Elevated: true, GamePID: 77, GameHWND: 99})
	if err != nil {
		t.Fatalf("startElevatedSpellInputWith: %v", err)
	}
	defer src.Close()

	var got []spellInputEvent
	for ev := range src.Events() {
		got = append(got, ev)
	}
	if herr := <-helper_done; herr != nil {
		t.Fatalf("helper err: %v", herr)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 events (tab, click, closed), got %d: %+v", len(got), got)
	}
	if got[0].Kind != "tab" || !got[0].Down || got[0].TabQPC != 100 {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Kind != "click" || got[1].Button != "right" || got[1].X != 200 || got[1].Y != 300 {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Kind != "closed" {
		t.Fatalf("got[2] = %+v, want closed", got[2])
	}
}

func TestSpellInputEventBusDropsOldestWhenFull(t *testing.T) {
	bus := newSpellInputEventBus(2)
	bus.publish(spellInputEvent{Kind: "click", X: 1})
	bus.publish(spellInputEvent{Kind: "click", X: 2})
	// 第 3 条写入时不得阻塞，并丢弃最旧的 X=1。
	bus.publish(spellInputEvent{Kind: "click", X: 3})
	bus.closeWithEvent()

	var xs []int
	var saw_closed bool
	for ev := range bus.events() {
		if ev.Kind == "click" {
			xs = append(xs, ev.X)
		} else if ev.Kind == "closed" {
			saw_closed = true
		}
	}
	if !saw_closed {
		t.Fatal("expected closed event")
	}
	if len(xs) == 0 || xs[len(xs)-1] != 3 {
		t.Fatalf("expected newest event X=3 to be retained, got xs=%v", xs)
	}
}
