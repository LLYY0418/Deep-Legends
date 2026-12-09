//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// R325 W3 T11：Windows 子进程低优先级隐藏启动属性与 Job Object 防孤儿绑定。
// 遵循 W3-contracts.md M5 与方案 §2.4：
// - 使用 BELOW_NORMAL_PRIORITY_CLASS | CREATE_NO_WINDOW（不启用 EcoQoS）；
// - 仅对自身拉起的识别子进程 PID（loot-service.exe --mayhem-recognizer）绑定 KILL_ON_JOB_CLOSE，绝不触碰游戏进程。

func configureMayhemSubprocessCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.BELOW_NORMAL_PRIORITY_CLASS | windows.CREATE_NO_WINDOW,
	}
}

func attachMayhemSubprocessJob(childPID int) (func(), error) {
	if childPID <= 0 {
		return func() {}, nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return func() {}, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return func() {}, err
	}

	// 严格仅针对本监管器自身刚启动的子进程 PID 获取句柄并加入 Job Object，随后立即关闭进程句柄。
	procHandle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(childPID))
	if err != nil {
		_ = windows.CloseHandle(job)
		return func() {}, err
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	_ = windows.CloseHandle(procHandle)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return func() {}, assignErr
	}
	return func() {
		_ = windows.CloseHandle(job)
	}, nil
}
