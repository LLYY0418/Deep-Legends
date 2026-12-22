package main

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func updateLongPathName(value string) (string, error) {
	input, err := windows.UTF16PtrFromString(value)
	if err != nil {
		return "", err
	}
	buffer := make([]uint16, 260)
	for {
		n, err := windows.GetLongPathName(input, &buffer[0], uint32(len(buffer)))
		if err != nil {
			return "", err
		}
		if n < uint32(len(buffer)) {
			return windows.UTF16ToString(buffer[:n]), nil
		}
		buffer = make([]uint16, int(n)+1)
	}
}

func updateDiskFreeBytes(directory string) (int64, error) {
	path, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return 0, err
	}
	var available, total, free uint64
	err = windows.GetDiskFreeSpaceEx(path, &available, &total, &free)
	return int64(available), err
}
func detectUpdateInstallation() (updateInstallDetection, error) {
	executable, err := os.Executable()
	if err != nil {
		return updateInstallDetection{Result: "no_uninstaller"}, err
	}
	return detectUpdateInstallationAt(updateRootForExecutable(executable), os.Getenv("PORTABLE_EXECUTABLE_FILE") != "" || os.Getenv("PORTABLE_EXECUTABLE_DIR") != ""), nil
}

func detectUpdateInstallationAt(root string, portable bool) updateInstallDetection {
	entries := []updateRegistryInstallation{}
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		parent, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall`, registry.READ|view)
		if err != nil {
			continue
		}
		names, _ := parent.ReadSubKeyNames(-1)
		for _, name := range names {
			key, err := registry.OpenKey(parent, name, registry.QUERY_VALUE|view)
			if err != nil {
				continue
			}
			display, _, _ := key.GetStringValue("DisplayName")
			location, _, _ := key.GetStringValue("InstallLocation")
			key.Close()
			entries = append(entries, updateRegistryInstallation{display, location})
		}
		parent.Close()
	}
	return classifyUpdateInstallation(root, portable, regularFile(filepath.Join(root, "Uninstall Deep Legends.exe")), entries)
}
func installedUpdateDirectory() (string, error) {
	d, err := detectUpdateInstallation()
	return d.directory, err
}
func launchUpdateInstaller(setup, destination string) error {
	return launchUpdateInstallerTimed(setup, destination, nil)
}
func launchUpdateInstallerTimed(setup, destination string, mark func(string)) error {
	d, err := detectUpdateInstallation()
	if err != nil {
		return err
	}
	return launchDetectedUpdateInstaller(setup, destination, d, mark)
}

func launchDetectedUpdateInstaller(setup, destination string, d updateInstallDetection, timing ...func(string)) error {
	if d.Result == "portable_env" {
		return launchPortableUpdateInstaller(setup, destination, timing...)
	}
	if d.Result != "installed" || d.directory == "" {
		return errors.New("安装位置无法确认，请下载完整安装包")
	}
	installed := d.directory
	if !updateInstallationMatches(destination, "Deep Legends", installed, regularFile(filepath.Join(destination, "Uninstall Deep Legends.exe"))) {
		return errors.New("安装位置已变化，请从发布页下载完整安装包")
	}
	return startUpdateInstaller(setup, updateRecoveryCommandLine(updateCommandLine(setup, destination), destination), os.Environ(), timing...)
}

func launchPortableUpdateInstaller(setup, dest string, timing ...func(string)) error {
	expected, err := defaultPortableInstallDirectory()
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(dest), filepath.Clean(expected)) {
		return errors.New("升级安装目录不正确")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Clean(dest), filepath.Clean(updateRootForExecutable(executable))) {
		return errors.New("当前安装目录正在使用，请从发布页安装")
	}
	return startUpdateInstaller(setup, updateRecoveryCommandLine(portableUpdateCommandLine(setup, dest, updateParentPID()), dest), portableUpdateEnvironment(os.Environ()), timing...)
}
func startUpdateInstaller(setup, commandLine string, environment []string, timing ...func(string)) error {
	mark := func(stage string) {
		if len(timing) > 0 && timing[0] != nil {
			timing[0](stage)
		}
	}
	cmd := exec.Command(setup)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: commandLine, HideWindow: true}
	cmd.Env = environment
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	mark("spawn_begin")
	if err = cmd.Start(); err != nil {
		return err
	}
	mark("spawn_returned")
	result := make(chan error, 1)
	goSafe("update-installer-result", func() {
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 256), 4096)
		for scanner.Scan() {
			if scanner.Text() == "DEEP_LEGENDS_UPDATE_STARTED" {
				mark("ack_received")
				result <- nil
				_ = cmd.Wait()
				return
			}
			if scanner.Text() == "DEEP_LEGENDS_UPDATE_FAILED" {
				break
			}
		}
		result <- errors.New("安装程序未启动，请重试或打开发布页")
		_ = cmd.Wait()
	})
	select {
	case err := <-result:
		return err
	case <-time.After(30 * time.Second):
		// This child has not acknowledged readiness. Stop it before a late
		// acknowledgement can create an installer behind a failed status.
		_ = cmd.Process.Kill()
		return errors.New("安装等待超时，请重试或打开发布页")
	}
}

func updateRecoveryCommandLine(command, destination string) string {
	exe := os.Getenv("PORTABLE_EXECUTABLE_FILE")
	if exe == "" {
		exe = filepath.Join(destination, "Deep Legends.exe")
	}
	return command + " --recovery-exe " + quoteUpdateArgument(exe)
}

func updateFileBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// 提取 Windows 系统错误码（数值），用于更新清理诊断。
func updateOSErrorCode(err error) (uint32, bool) {
	var winErr windows.Errno
	if errors.As(err, &winErr) {
		return uint32(winErr), true
	}
	var sysErr syscall.Errno
	if errors.As(err, &sysErr) {
		return uint32(sysErr), true
	}
	return 0, false
}
