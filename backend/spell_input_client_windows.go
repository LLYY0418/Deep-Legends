//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"lol-loot-assistant/spellinput"
)

const (
	spellInputInstallTimeout     = 30 * time.Second
	spellInputTaskConnectTimeout = 6 * time.Second
)

var spellInputInstallMu sync.Mutex

type windowsSpellInputTaskBackend struct{}

func (b *windowsSpellInputTaskBackend) queryTaskState() spellInputTaskState {
	sid, err := spellinput.QueryCurrentUserSID()
	if err != nil {
		return spellInputTaskMissing
	}
	task_name, err := spellinput.TaskNameForSID(sid)
	if err != nil {
		return spellInputTaskMissing
	}
	pf, err := spellinput.ProgramFilesDir()
	if err != nil {
		return spellInputTaskMissing
	}
	expected_copy, err := spellinput.HelperCopyPath(pf, spellinput.ProtocolVersion)
	if err != nil {
		return spellInputTaskMissing
	}
	xml_text, exists, qerr := spellinput.QueryTaskXML(task_name)
	if qerr != nil {
		return spellInputTaskMissing
	}
	_, stat_err := os.Stat(expected_copy)
	copy_exists := stat_err == nil
	return spellInputTaskState(spellinput.EvaluateTaskState(xml_text, exists, copy_exists, expected_copy))
}

// installTask 是唯一会弹出系统管理员确认（UAC）的地方：
// 提权启动前严格核对随包分发的 spell-input-helper.exe SHA-256 哈希，不符立即拒绝。
func (b *windowsSpellInputTaskBackend) installTask(ctx context.Context) error {
	spellInputInstallMu.Lock()
	defer spellInputInstallMu.Unlock()

	helper_exe, err := resolveBundledSpellInputHelperPath()
	if err != nil {
		return err
	}
	if err := verifySpellInputHelperBinary(helper_exe, spellInputHelperSHA256, buildFingerprint); err != nil {
		return err
	}

	if self_elev, ok := spellinput.QueryCurrentProcessElevated(); ok && self_elev {
		return spellinput.InstallHelperAndTask(helper_exe)
	}

	cancelled, exit_code, run_err := spellinput.RunElevatedCommandWait(ctx, helper_exe, "--install", spellInputInstallTimeout)
	if cancelled {
		return errSpellInputDeclined
	}
	if run_err != nil {
		return run_err
	}
	if exit_code != 0 {
		return fmt.Errorf("spell input helper install exited with code %d", exit_code)
	}
	return nil
}

func (b *windowsSpellInputTaskBackend) openElevatedPipe(ctx context.Context, _ spellInputOptions) (io.ReadWriteCloser, error) {
	sid, err := spellinput.QueryCurrentUserSID()
	if err != nil {
		return nil, err
	}
	task_name, err := spellinput.TaskNameForSID(sid)
	if err != nil {
		return nil, err
	}
	pipe_name, err := spellinput.GeneratePipeName()
	if err != nil {
		return nil, err
	}
	pipe_handle, err := spellinput.CreateNamedPipeServer(pipe_name)
	if err != nil {
		return nil, err
	}

	parent_pid := uint32(os.Getpid())
	session_path, err := spellinput.SessionPath(os.Getenv("LOCALAPPDATA"))
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return nil, err
	}
	session_bytes, err := spellinput.EncodeSessionFile(pipe_name, parent_pid, time.Now())
	if err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return nil, err
	}
	if err := spellinput.WriteCurrentUserRestrictedFile(session_path, session_bytes); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return nil, err
	}
	defer os.Remove(session_path)

	if err := spellinput.RunTask(ctx, task_name); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		return nil, err
	}

	if err := spellinput.WaitNamedPipeConnected(ctx, pipe_handle, spellInputTaskConnectTimeout); err != nil {
		_ = windows.CloseHandle(pipe_handle)
		spellinput.EndTask(ctx, task_name)
		return nil, err
	}

	client_pid, pid_err := spellinput.GetNamedPipeClientPID(pipe_handle)
	if pid_err != nil || client_pid == 0 || client_pid == parent_pid {
		_ = windows.CloseHandle(pipe_handle)
		spellinput.EndTask(ctx, task_name)
		return nil, errors.New("invalid spell input helper client pid")
	}
	// 若普通权限父进程可读出子进程路径，强制核对必须位于管理员副本目录下；
	// 当读取高权限子进程路径被拒时，由子进程侧自检目录 ACL 与父进程身份。
	if pf, pf_err := spellinput.ProgramFilesDir(); pf_err == nil {
		if expected_copy, copy_err := spellinput.HelperCopyPath(pf, spellinput.ProtocolVersion); copy_err == nil {
			if client_exe := strings.TrimSpace(spellinput.QueryProcessImagePath(client_pid)); client_exe != "" && !spellinput.SameExecutablePath(client_exe, expected_copy) {
				_ = windows.CloseHandle(pipe_handle)
				spellinput.EndTask(ctx, task_name)
				return nil, errors.New("spell input helper client executable mismatch")
			}
		}
	}

	return spellinput.NewOverlappedPipeConn(pipe_handle), nil
}

func querySpellInputTask() spellInputTaskState {
	return querySpellInputTaskWith(&windowsSpellInputTaskBackend{})
}

func installSpellInputTask(ctx context.Context) error {
	return installSpellInputTaskWith(ctx, &windowsSpellInputTaskBackend{})
}

func startSpellInput(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
	if !o.Elevated {
		deps, err := spellinput.NewWindowsPollDeps(o.GamePID, o.GameHWND)
		if err != nil {
			return nil, err
		}
		return startWindowsLocalSpellInputSource(ctx, deps, deps.Close), nil
	}
	return startElevatedSpellInputWith(ctx, &windowsSpellInputTaskBackend{}, o)
}

// startWindowsLocalSpellInputSource 在独立锁定线程并切换为 PER_MONITOR_AWARE_V2 后运行外服直采轮询，
// 确保 GetCursorPos 返回物理像素坐标，与高 DPI 下的截图和面板坐标系一致。
func startWindowsLocalSpellInputSource(ctx context.Context, deps spellinput.PollDeps, cleanup func()) spellInputSource {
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
		defer recoverPanic("spell_input.win_local_poller")
		withPerMonitorDPIContext(func() {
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
