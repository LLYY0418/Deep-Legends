//go:build windows

package spellinput

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsNamedPipeRoundTripAndPIDCheck(t *testing.T) {
	pipe_name, err := GeneratePipeName()
	if err != nil {
		t.Fatalf("GeneratePipeName: %v", err)
	}
	server_h, err := CreateNamedPipeServer(pipe_name)
	if err != nil {
		t.Fatalf("CreateNamedPipeServer: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client_err_ch := make(chan error, 1)
	go func() {
		ch, cerr := ConnectNamedPipeClient(pipe_name)
		if cerr != nil {
			client_err_ch <- cerr
			return
		}
		conn := NewOverlappedPipeConn(ch)
		defer conn.Close()
		spid, perr := GetNamedPipeServerPID(ch)
		if perr != nil {
			client_err_ch <- perr
			return
		}
		if err := ValidatePipePeerPID(spid, uint32(os.Getpid())); err != nil {
			client_err_ch <- err
			return
		}
		pw := NewPipeWriter(conn)
		client_err_ch <- pw.WriteMsg(&PipeMessage{Type: MsgReady})
	}()

	if err := WaitNamedPipeConnected(ctx, server_h, 3*time.Second); err != nil {
		t.Fatalf("WaitNamedPipeConnected: %v", err)
	}
	sconn := NewOverlappedPipeConn(server_h)
	defer sconn.Close()

	cpid, err := GetNamedPipeClientPID(server_h)
	if err != nil || ValidatePipePeerPID(cpid, uint32(os.Getpid())) != nil {
		t.Fatalf("GetNamedPipeClientPID = (%d, %v)", cpid, err)
	}
	msg, err := ReadPipeMessage(bufio.NewReader(sconn))
	if err != nil || msg.Type != MsgReady {
		t.Fatalf("ReadPipeMessage = (%+v, %v)", msg, err)
	}
	if cerr := <-client_err_ch; cerr != nil {
		t.Fatalf("client error: %v", cerr)
	}
}

// 关闭要能取消在途的读取并及时返回，包括读取刚拿到句柄、还没发起 I/O 的时刻。
func TestWindowsNamedPipeCloseCancelsConcurrentRead(t *testing.T) {
	for i := 0; i < 20; i++ {
		pipe_name, err := GeneratePipeName()
		if err != nil {
			t.Fatalf("GeneratePipeName: %v", err)
		}
		server_h, err := CreateNamedPipeServer(pipe_name)
		if err != nil {
			t.Fatalf("CreateNamedPipeServer: %v", err)
		}
		client_ch := make(chan *OverlappedPipeConn, 1)
		go func() {
			ch, cerr := ConnectNamedPipeClient(pipe_name)
			if cerr != nil {
				client_ch <- nil
				return
			}
			client_ch <- NewOverlappedPipeConn(ch)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = WaitNamedPipeConnected(ctx, server_h, 3*time.Second)
		cancel()
		sconn := NewOverlappedPipeConn(server_h)
		cconn := <-client_ch
		if err != nil || cconn == nil {
			t.Fatalf("连接失败: %v", err)
		}

		read_done := make(chan error, 1)
		go func() {
			_, rerr := sconn.Read(make([]byte, 64))
			read_done <- rerr
		}()
		// 一半轮次立即关闭，一半等读取挂起后再关闭。
		if i%2 == 1 {
			time.Sleep(10 * time.Millisecond)
		}
		close_done := make(chan struct{})
		go func() {
			_ = sconn.Close()
			close(close_done)
		}()
		select {
		case <-close_done:
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 轮 Close 没有返回", i)
		}
		if rerr := <-read_done; !errors.Is(rerr, os.ErrClosed) {
			t.Fatalf("第 %d 轮读取应以已关闭结束: %v", i, rerr)
		}
		_ = cconn.Close()
	}
}

func TestWindowsHighResWaiterAndQPC(t *testing.T) {
	now1, freq := QPC()
	if freq <= 0 || now1 <= 0 {
		t.Fatalf("unexpected QPC: now=%d freq=%d", now1, freq)
	}
	w, err := NewHighResWaiter()
	if err != nil {
		t.Fatalf("NewHighResWaiter: %v", err)
	}
	defer w.Close()

	if err := w.Wait(context.Background(), 5*time.Millisecond); err != nil {
		t.Fatalf("Wait 5ms: %v", err)
	}
	now2, _ := QPC()
	if now2 < now1 {
		t.Fatalf("QPC went backwards: %d -> %d", now1, now2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Wait(ctx, time.Second); err == nil {
		t.Fatal("expected cancelled Wait to return error")
	}
}

func TestWindowsRestrictedSessionFileAndReparseCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, SessionFilename)
	if err := WriteCurrentUserRestrictedFile(path, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteCurrentUserRestrictedFile: %v", err)
	}
	reparse, err := IsReparsePoint(path)
	if err != nil || reparse {
		t.Fatalf("regular file should not be reparse point: reparse=%v err=%v", reparse, err)
	}
}
