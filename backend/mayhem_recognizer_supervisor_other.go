//go:build !windows

package main

import "os/exec"

// R325 W3 T11：非 Windows 平台子进程启动配置与 Job Object 桩（W3-contracts.md M5）。

func configureMayhemSubprocessCmd(_ *exec.Cmd) {}

func attachMayhemSubprocessJob(_ int) (func(), error) {
	return func() {}, nil
}
