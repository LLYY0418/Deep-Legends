//go:build windows

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"lol-loot-assistant/spellinput"
)

const helperAbortWatchdog = 2 * time.Second

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		return 2
	}
	switch strings.TrimSpace(args[0]) {
	case "--install":
		return runInstall()
	case "--serve":
		return runServe()
	case "--uninstall":
		return runUninstall()
	case "--needs-uninstall":
		if spellinput.NeedsUninstall() {
			return 0
		}
		return 1
	default:
		return 2
	}
}

func runInstall() int {
	self_exe, err := os.Executable()
	if err != nil || strings.TrimSpace(self_exe) == "" {
		return 2
	}
	if err := spellinput.InstallHelperAndTask(self_exe); err != nil {
		return 3
	}
	return 0
}

func runUninstall() int {
	if err := spellinput.UninstallHelperAndTask(); err != nil {
		return 3
	}
	return 0
}

func runServe() int {
	// 设为每显示器 DPI 感知 V2，确保 GetCursorPos 返回物理像素坐标。
	spellinput.EnablePerMonitorDPIAwarenessV2()

	session_path, err := spellinput.SessionPath(os.Getenv("LOCALAPPDATA"))
	if err != nil {
		return 2
	}
	sess, err := spellinput.ReadAndConsumeSessionFile(session_path, time.Now())
	if err != nil {
		return 2
	}

	pipe_handle, err := spellinput.ConnectNamedPipeClient(sess.PipeName)
	if err != nil {
		return 3
	}
	server_pid, pid_err := spellinput.GetNamedPipeServerPID(pipe_handle)
	if pid_err != nil || spellinput.ValidatePipePeerPID(server_pid, sess.ParentPID) != nil {
		_ = windows.CloseHandle(pipe_handle)
		return 4
	}
	conn := spellinput.NewOverlappedPipeConn(pipe_handle)

	self_exe, exe_err := os.Executable()
	if exe_err != nil || strings.TrimSpace(self_exe) == "" {
		_ = conn.Close()
		return 4
	}

	// 1. 自检自身所在目录 ACL，严禁在非管理员可写目录中运行。
	if !spellinput.VerifyHelperDirAdminOnlyWritable(filepath.Dir(self_exe)) {
		_ = rejectHelperSession(conn, spellinput.RejectUntrustedLocation)
		return 6
	}

	// 2. 校验父进程映像路径位于当前用户安装目录且与助手为同一用户 SID。
	parent_exe := strings.TrimSpace(spellinput.QueryProcessImagePath(server_pid))
	parent_sid, psid_err := spellinput.QueryProcessUserSID(server_pid)
	self_sid, ssid_err := spellinput.QueryCurrentUserSID()
	if psid_err != nil || ssid_err != nil || !spellinput.IsTrustedParentExecutable(
		parent_exe,
		parent_sid,
		self_sid,
		os.Getenv("LOCALAPPDATA"),
		spellinput.QueryInstalledAppDirs(),
	) {
		_ = rejectHelperSession(conn, spellinput.RejectUntrustedParent)
		return 4
	}

	// 3. 监听父进程退出（仅针对父进程 loot-service.exe，绝不对游戏进程 OpenProcess）。
	var watchdog_once sync.Once
	arm_abort_watchdog := func() {
		watchdog_once.Do(func() {
			time.AfterFunc(helperAbortWatchdog, func() {
				os.Exit(0)
			})
		})
	}

	session_ctx, session_cancel := context.WithCancel(context.Background())
	defer session_cancel()
	if parent_proc, open_err := windows.OpenProcess(windows.SYNCHRONIZE, false, server_pid); open_err == nil {
		go func() {
			defer windows.CloseHandle(parent_proc)
			_, _ = windows.WaitForSingleObject(parent_proc, windows.INFINITE)
			session_cancel()
			_ = conn.Close()
			arm_abort_watchdog()
		}()
	}

	err = runHelperSession(session_ctx, conn, func(game_pid uint32, game_hwnd uintptr) (spellinput.PollDeps, func(), error) {
		deps, derr := spellinput.NewWindowsPollDeps(game_pid, game_hwnd)
		if derr != nil {
			return nil, nil, derr
		}
		return deps, deps.Close, nil
	}, arm_abort_watchdog)
	if err != nil {
		return 5
	}
	return 0
}
