//go:build windows

package main

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows SendInput 与窗口交互常量（纯用户态，严禁驱动、注入与剪贴板）。
const (
	ql_input_mouse          uint32 = 0
	ql_input_keyboard       uint32 = 1
	ql_mouse_move           uint32 = 0x0001
	ql_mouse_left_down      uint32 = 0x0002
	ql_mouse_left_up        uint32 = 0x0004
	ql_mouse_virtual_desk   uint32 = 0x4000
	ql_mouse_absolute       uint32 = 0x8000
	ql_keyevent_keyup       uint32 = 0x0002
	ql_keyevent_unicode     uint32 = 0x0004
	ql_keyevent_scancode    uint32 = 0x0008
	ql_mapvk_vk_to_vsc      uint32 = 0
	ql_sm_xvirtualscreen           = 76
	ql_sm_yvirtualscreen           = 77
	ql_sm_cxvirtualscreen          = 78
	ql_sm_cyvirtualscreen          = 79
	ql_vk_back              uint16 = 0x08
	ql_vk_tab               uint16 = 0x09
	ql_vk_return            uint16 = 0x0D
	ql_vk_shift             uint16 = 0x10
	ql_vk_control           uint16 = 0x11
	ql_vk_capital           uint16 = 0x14
	ql_vk_escape            uint16 = 0x1B
	ql_vk_a                 uint16 = 0x41
	ql_sw_restore                  = 9
	ql_wm_keydown           uint32 = 0x0100
	ql_wm_keyup             uint32 = 0x0101
	ql_wm_char              uint32 = 0x0102
	ql_em_setsel            uint32 = 0x00B1
	ql_wm_clear             uint32 = 0x0303
	ql_token_elevation_info uint32 = 20 // TokenElevation
)

var (
	ql_user32              = windows.NewLazySystemDLL("user32.dll")
	ql_kernel32            = windows.NewLazySystemDLL("kernel32.dll")
	ql_proc_send_input     = ql_user32.NewProc("SendInput")
	ql_proc_show_window    = ql_user32.NewProc("ShowWindow")
	ql_proc_set_fg         = ql_user32.NewProc("SetForegroundWindow")
	ql_proc_bring_top      = ql_user32.NewProc("BringWindowToTop")
	ql_proc_sys_metrics    = ql_user32.NewProc("GetSystemMetrics")
	ql_proc_get_cursor_pos = ql_user32.NewProc("GetCursorPos")
	ql_proc_vk_key_scan    = ql_user32.NewProc("VkKeyScanW")
	ql_proc_vk_key_scan_ex = ql_user32.NewProc("VkKeyScanExW")
	ql_proc_map_vk         = ql_user32.NewProc("MapVirtualKeyW")
	ql_proc_map_vk_ex      = ql_user32.NewProc("MapVirtualKeyExW")
	ql_proc_get_kbd_layout = ql_user32.NewProc("GetKeyboardLayout")
	ql_proc_get_gui_thread = ql_user32.NewProc("GetGUIThreadInfo")
	ql_proc_post_message   = ql_user32.NewProc("PostMessageW")
	ql_proc_get_keystate   = ql_user32.NewProc("GetKeyState")
	ql_proc_get_kbd_state  = ql_user32.NewProc("GetKeyboardState")
	ql_proc_attach_input   = ql_user32.NewProc("AttachThreadInput")
	ql_proc_get_cur_tid    = ql_kernel32.NewProc("GetCurrentThreadId")
)

// win_point 对应 Win32 POINT 结构布局（8 字节）。
type win_point struct {
	x int32
	y int32
}

// win_rect 对应 Win32 RECT 结构布局（16 字节）。
type win_rect struct {
	left   int32
	top    int32
	right  int32
	bottom int32
}

// win_gui_thread_info 对应 Win32 GUITHREADINFO 结构布局（amd64 为 72 字节，386 为 48 字节）。
type win_gui_thread_info struct {
	cb_size         uint32
	flags           uint32
	hwnd_active     uintptr
	hwnd_focus      uintptr
	hwnd_capture    uintptr
	hwnd_menu_owner uintptr
	hwnd_move_size  uintptr
	hwnd_caret      uintptr
	rc_caret        win_rect
}

// win_mouse_input 对齐 Win32 MOUSEINPUT 结构布局。
type win_mouse_input struct {
	dx         int32
	dy         int32
	mouse_data uint32
	dw_flags   uint32
	time       uint32
	dw_extra   uintptr
}

// win_keybd_input 对齐 Win32 KEYBDINPUT 结构布局。
type win_keybd_input struct {
	w_vk     uint16
	w_scan   uint16
	dw_flags uint32
	time     uint32
	dw_extra uintptr
}

// win_input_mouse 对齐 Win32 INPUT 结构（amd64 为 40 字节，386 为 28 字节）。
type win_input_mouse struct {
	input_type uint32
	mi         win_mouse_input
}

// win_input_keybd 对齐 Win32 INPUT 结构大小（与 win_input_mouse 保持严格同尺寸）。
type win_input_keybd struct {
	input_type uint32
	ki         win_keybd_input
	pad        [unsafe.Sizeof(win_mouse_input{}) - unsafe.Sizeof(win_keybd_input{})]byte
}

// win_token_elevation 对应 Win32 TOKEN_ELEVATION 结构。
type win_token_elevation struct {
	token_is_elevated uint32
}

// windows_quick_login_platform 为国服 TCLS 快捷登录提供 Windows 平台能力，
// 复用现有 Per-Monitor DPI V2、BitBlt/PrintWindow DIB 截屏与 WinRT 中文 OCR。
type windows_quick_login_platform struct {
	owner           *app
	in_helper       bool
	on_trust_reject func(source, file_name, reason string)
	mu              sync.Mutex
	ocr             *quick_login_winrt_ocr
	capture_db      mayhemWindowsDIB
	closed          bool
}

func new_native_quick_login_platform(owner *app) quick_login_platform {
	return &windows_quick_login_platform{
		owner: owner,
		ocr:   new_quick_login_winrt_ocr(),
	}
}

func new_helper_quick_login_platform(owner *app) quick_login_platform {
	return &windows_quick_login_platform{
		owner:     owner,
		in_helper: true,
		ocr:       new_quick_login_winrt_ocr(),
	}
}

func (p *windows_quick_login_platform) set_trust_reject_reporter(fn func(source, file_name, reason string)) {
	p.mu.Lock()
	p.on_trust_reject = fn
	p.mu.Unlock()
}

func (p *windows_quick_login_platform) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	p.capture_db.release()
	if p.ocr != nil {
		p.ocr.close()
		p.ocr = nil
	}
}

func (p *windows_quick_login_platform) platform_supported() bool { return true }

func (p *windows_quick_login_platform) ocr_available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ocr != nil && p.ocr.is_available()
}

// launch_tcls 启动国服纯净登录器：快捷登录优先尝试直启 TCLS\Client.exe 以尽量规避 Launcher 提权/UIPI，
// 若不存在或失败则按序回退至其它候选，并触发既有的开机自启清理与启动诊断。
func (p *windows_quick_login_platform) launch_tcls(ctx context.Context) (string, bool, error) {
	if p.owner == nil {
		return "", false, errors.New("客户端启动服务不可用")
	}
	installation, ok := p.owner.findClientInstallation("tcls")
	if !ok || !installation.Available || !installation.hasLaunchCandidates() {
		return "", false, errors.New("未找到国服英雄联盟客户端，请检查安装位置")
	}
	// 复制候选并将 source=="tcls"（TCLS\Client.exe）排到最前，其次保留原序。
	reordered := installation
	raw_cands := installation.candidates()
	preferred := make([]clientLaunchCandidate, 0, len(raw_cands))
	others := make([]clientLaunchCandidate, 0, len(raw_cands))
	for _, cand := range raw_cands {
		if cand.Source == "tcls" {
			preferred = append(preferred, cand)
		} else {
			others = append(others, cand)
		}
	}
	reordered.launchCandidates = append(preferred, others...)
	if len(reordered.launchCandidates) > 0 {
		reordered.executable = reordered.launchCandidates[0].executable
		reordered.shortcut = reordered.launchCandidates[0].shortcut
	}

	// 提权助手模式下（含 task 与 runas 两条路径），启动任何候选前必须：
	// 1. 仅允许白名单文件名（Client.exe）；
	// 2. 以 FILE_SHARE_READ 锁定文件句柄至启动返回，防 open→verify→launch TOCTOU；
	// 3. 通过 WinVerifyTrust + 腾讯官方签名白名单校验；全部拒绝则返回 err_quick_login_untrusted_target。
	if p.in_helper {
		return p.launch_tcls_verified_in_helper(ctx, reordered)
	}

	result, err := p.owner.launchDetectedClientInstallationContext(ctx, reordered)
	for _, failure := range result.Failures {
		p.owner.recordClientLaunchAttempt("tcls", failure)
	}
	if result.Cancelled {
		p.owner.recordClientLaunch("tcls", "cancelled")
		return result.Source, true, nil
	}
	if err != nil {
		p.owner.recordClientLaunch("tcls", "failed")
		return result.Source, false, errors.New("国服登录器启动失败，请尝试从桌面快捷方式打开")
	}
	p.owner.recordClientLaunchStarted("tcls", result.Source)
	return result.Source, false, nil
}

func (p *windows_quick_login_platform) launch_tcls_verified_in_helper(ctx context.Context, installation clientInstallation) (string, bool, error) {
	candidates := installation.candidates()
	if len(candidates) == 0 {
		return "", false, err_quick_login_untrusted_target
	}
	report_reject := func(source, file_name, reason string) {
		p.mu.Lock()
		cb := p.on_trust_reject
		p.mu.Unlock()
		if cb != nil {
			cb(source, file_name, reason)
		}
	}

	var last_err error
	launched_any_trusted := false
	for _, cand := range candidates {
		safe_src := safeClientLaunchSource(cand.Source)
		exe_path := strings.TrimSpace(cand.executable)
		if exe_path == "" && strings.TrimSpace(cand.shortcut) != "" {
			if resolved, link_err := shellLinkTarget(cand.shortcut); link_err == nil {
				exe_path = strings.TrimSpace(resolved)
			}
		}
		if exe_path == "" {
			report_reject(safe_src, "", "empty_target")
			continue
		}
		if !is_allowed_tcls_filename(exe_path) {
			report_reject(safe_src, safe_file_basename(exe_path), "filename_not_allowed")
			continue
		}
		locked_handle, open_err := open_locked_readonly_exe(exe_path)
		if open_err != nil {
			report_reject(safe_src, safe_file_basename(exe_path), "open_lock_failed")
			continue
		}
		trusted, reject_reason := verify_helper_launch_target(exe_path, windows_handle_signature_verifier{handle: locked_handle})
		if !trusted {
			_ = windows.CloseHandle(locked_handle)
			report_reject(safe_src, safe_file_basename(exe_path), reject_reason)
			continue
		}

		// 已通过签名校验：保持 FILE_SHARE_READ 句柄锁定，直到启动调用返回后再关闭。
		launched_any_trusted = true
		single := installation
		single.executable = exe_path
		single.shortcut = ""
		single.launchCandidates = []clientLaunchCandidate{{
			Source:     safe_src,
			executable: exe_path,
			arguments:  append([]string(nil), cand.arguments...),
		}}
		result, err := p.owner.launchDetectedClientInstallationContext(ctx, single)
		_ = windows.CloseHandle(locked_handle)

		for _, failure := range result.Failures {
			p.owner.recordClientLaunchAttempt("tcls", failure)
		}
		if result.Cancelled {
			p.owner.recordClientLaunch("tcls", "cancelled")
			return result.Source, true, nil
		}
		if err == nil {
			p.owner.recordClientLaunchStarted("tcls", result.Source)
			return result.Source, false, nil
		}
		last_err = err
	}
	if !launched_any_trusted {
		return "", false, err_quick_login_untrusted_target
	}
	p.owner.recordClientLaunch("tcls", "failed")
	if last_err != nil {
		return "", false, errors.New("国服登录器启动失败，请尝试从桌面快捷方式打开")
	}
	return "", false, err_quick_login_untrusted_target
}

func (p *windows_quick_login_platform) is_league_running() bool {
	_, ok := mayhemProcessIDSet("LeagueClient.exe")
	return ok
}

func (p *windows_quick_login_platform) is_pc_qq_running() bool {
	_, ok := mayhemProcessIDSet("QQ.exe", "TIM.exe")
	return ok
}

func (p *windows_quick_login_platform) is_self_elevated() (bool, bool) {
	return query_current_process_elevated()
}

// is_tcls_process_alive 检测国服登录器或其更新程序进程是否仍在运行。
func (p *windows_quick_login_platform) is_tcls_process_alive() (bool, bool) {
	main_pids, popup_pids := p.collect_tcls_process_ids()
	if len(main_pids) > 0 || len(popup_pids) > 0 {
		return true, true
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, false
	}
	defer syscall.CloseHandle(snapshot)

	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	if syscall.Process32First(snapshot, &entry) != nil {
		return false, false
	}
	for {
		exe_name := strings.ToLower(syscall.UTF16ToString(entry.ExeFile[:]))
		switch exe_name {
		case "liveupdate.exe", "tcls_core.exe", "teniodl.exe", "tenio_dl.exe", "lolpatcher.exe":
			return true, true
		case "patcher.exe", "crossproxy.exe":
			raw_img := strings.ToLower(filepath.Clean(windowsProcessImagePath(entry.ProcessID)))
			if strings.Contains(raw_img, `\tcls\`) || strings.Contains(raw_img, `\launcher\`) || strings.Contains(raw_img, `英雄联盟`) || strings.Contains(raw_img, `league of legends`) {
				return true, true
			}
		}
		if syscall.Process32Next(snapshot, &entry) != nil {
			break
		}
	}
	return false, true
}

func (p *windows_quick_login_platform) notify_refresh() {
	if p.owner != nil {
		p.owner.requestRefresh()
	}
}

// collect_tcls_process_ids 只读收集属于 TCLS/Launcher 的 Client.exe PID 及 TASLogin.exe 辅助弹窗 PID。
func (p *windows_quick_login_platform) collect_tcls_process_ids() (main_pids map[uint32]bool, popup_pids map[uint32]bool) {
	main_pids = map[uint32]bool{}
	popup_pids = map[uint32]bool{}

	// 读取已探测到的 TCLS 候选可执行路径用于精确比对（避免误命中无关软件的 Client.exe）
	known_paths := map[string]bool{}
	if p.owner != nil {
		if inst, ok := p.owner.findClientInstallation("tcls"); ok {
			for _, cand := range inst.candidates() {
				target := cand.executable
				if target == "" && cand.shortcut != "" {
					target, _ = shellLinkTarget(cand.shortcut)
				}
				if target != "" {
					known_paths[strings.ToLower(filepath.Clean(target))] = true
				}
			}
		}
	}

	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return main_pids, popup_pids
	}
	defer syscall.CloseHandle(snapshot)

	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	if syscall.Process32First(snapshot, &entry) != nil {
		return main_pids, popup_pids
	}
	unresolved_pids := map[uint32]bool{}
	for {
		exe_name := strings.ToLower(syscall.UTF16ToString(entry.ExeFile[:]))
		switch exe_name {
		case "client.exe":
			raw_img := windowsProcessImagePath(entry.ProcessID)
			clean_img := ""
			if strings.TrimSpace(raw_img) != "" {
				clean_img = strings.ToLower(filepath.Clean(raw_img))
			}
			if is_tcls_client_image(clean_img, known_paths) {
				main_pids[entry.ProcessID] = true
			} else if clean_img == "" {
				unresolved_pids[entry.ProcessID] = true
			}
		case "taslogin.exe":
			popup_pids[entry.ProcessID] = true
		}
		if syscall.Process32Next(snapshot, &entry) != nil {
			break
		}
	}
	// 精确路径命中优先；仅当零精确命中且存在因高权限无法读取镜像路径的 Client.exe 时，
	// 才作为二级兜底纳入（仅用于后续 UIPI 提权自检并安全降级，避免误选其他软件的 Client.exe）。
	if len(main_pids) == 0 && len(unresolved_pids) > 0 {
		for pid := range unresolved_pids {
			main_pids[pid] = true
		}
	}
	return main_pids, popup_pids
}

// is_tcls_client_image 仅对明确匹配已知候选或 TCLS/Launcher 路径的 Client.exe 返回 true，空路径一律返回 false。
func is_tcls_client_image(clean_lower_path string, known_paths map[string]bool) bool {
	if clean_lower_path == "" || clean_lower_path == "." {
		return false
	}
	if known_paths[clean_lower_path] {
		return true
	}
	return strings.HasSuffix(clean_lower_path, `\tcls\client.exe`) || strings.HasSuffix(clean_lower_path, `\launcher\client.exe`)
}

// query_current_process_elevated 查询当前进程是否以管理员权限（Elevated）运行。
func query_current_process_elevated() (bool, bool) {
	token := windows.GetCurrentProcessToken()
	var elev win_token_elevation
	var out_len uint32
	err := windows.GetTokenInformation(token, ql_token_elevation_info, (*byte)(unsafe.Pointer(&elev)), uint32(unsafe.Sizeof(elev)), &out_len)
	if err != nil {
		return false, false
	}
	return elev.token_is_elevated != 0, true
}

// query_target_process_elevated 只读检测登录器目标 PID 是否 Elevated（严禁触碰游戏进程或读写进程内存）。
// 当当前进程为标准权限而目标为 Elevated 时，OpenProcessToken(TOKEN_QUERY) 会返回 ERROR_ACCESS_DENIED，
// 据此可直接识别 UIPI 权限不匹配并安全降级。
func query_target_process_elevated(pid uint32, self_elevated bool) (target_elevated bool, known bool, probe_code string) {
	if pid == 0 {
		return false, false, "zero_pid"
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !self_elevated {
			return true, true, "open_process_denied"
		}
		return false, false, "open_process_err"
	}
	defer windows.CloseHandle(proc)

	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !self_elevated {
			return true, true, "open_token_denied"
		}
		return false, false, "open_token_err"
	}
	defer tok.Close()

	var elev win_token_elevation
	var out_len uint32
	if err := windows.GetTokenInformation(tok, ql_token_elevation_info, (*byte)(unsafe.Pointer(&elev)), uint32(unsafe.Sizeof(elev)), &out_len); err != nil {
		return false, false, "token_info_err"
	}
	return elev.token_is_elevated != 0, true, "token_elevation"
}

// probe_tcls_window 在 Per-Monitor DPI V2 上下文中定位 TCLS 主窗、辅助验证弹窗、物理客户区尺寸与 UIPI 状态。
func (p *windows_quick_login_platform) probe_tcls_window() quick_login_window_info {
	main_pids, popup_pids := p.collect_tcls_process_ids()
	if len(main_pids) == 0 {
		return quick_login_window_info{}
	}

	var result quick_login_window_info
	withPerMonitorDPIContext(func() {
		var best_hwnd uintptr
		var best_pid uint32
		var best_rect MayhemWindowRect
		var best_area int
		var fallback_iconic uintptr
		var fallback_iconic_pid uint32
		visible_windows := 0

		hwnd, _, _ := mayhemTopWin.Call(0)
		visited := make(map[uintptr]bool, 128)
		for step := 0; hwnd != 0 && step < mayhemLocateWindowMaxSteps; step++ {
			if visited[hwnd] {
				break
			}
			visited[hwnd] = true
			pid := mayhemWindowPID(hwnd)
			is_main := main_pids[pid]
			is_popup := popup_pids[pid]
			if is_main || is_popup {
				vis, _, _ := mayhemVisible.Call(hwnd)
				iconic, _, _ := mayhemIconic.Call(hwnd)
				if vis != 0 && iconic == 0 {
					rect, ok := mayhemQueryClientRect(hwnd)
					if ok && rect.W >= 180 && rect.H >= 180 {
						visible_windows++
						area := rect.W * rect.H
						if is_main && rect.W >= 400 && rect.H >= 300 && area > best_area {
							best_hwnd = hwnd
							best_pid = pid
							best_rect = rect
							best_area = area
						}
					}
				} else if is_main && iconic != 0 && fallback_iconic == 0 {
					fallback_iconic = hwnd
					fallback_iconic_pid = pid
				}
			}
			hwnd, _, _ = mayhemNextWin.Call(hwnd, mayhemGWHWNDNext)
		}

		chosen := best_hwnd
		chosen_pid := best_pid
		minimized := false
		if chosen == 0 && fallback_iconic != 0 {
			chosen = fallback_iconic
			chosen_pid = fallback_iconic_pid
			minimized = true
		}
		if chosen == 0 {
			return
		}

		fg, _, _ := mayhemGetFG.Call()
		_, raw_dpi, _ := mayhemQueryMonitorInfo(chosen)
		dpi, scale := normalizeMayhemDPI(raw_dpi)
		self_elev, self_ok := query_current_process_elevated()
		target_elev, target_ok, probe_code := query_target_process_elevated(chosen_pid, self_elev)

		result = quick_login_window_info{
			found:                true,
			visible:              true,
			minimized:            minimized,
			foreground:           fg == chosen,
			hwnd:                 chosen,
			pid:                  chosen_pid,
			client_rect:          quick_login_rect{x: best_rect.X, y: best_rect.Y, w: best_rect.W, h: best_rect.H},
			dpi:                  dpi,
			scale_factor:         scale,
			self_elevated:        self_elev,
			target_elevated:      target_elev,
			elevation_known:      self_ok && target_ok,
			elevation_probe_code: probe_code,
			has_child_popup:      visible_windows > 1,
		}
	})
	return result
}

// verify_tcls_foreground 校验当前系统前台窗口确实属于 TCLS 目标 hwnd 或同 PID 子窗，且目标窗口仍存活未最小化。
func verify_tcls_foreground(win quick_login_window_info) bool {
	if !win.found || win.hwnd == 0 {
		return false
	}
	alive, _, _ := mayhemIsWindow.Call(win.hwnd)
	if alive == 0 {
		return false
	}
	iconic, _, _ := mayhemIconic.Call(win.hwnd)
	if iconic != 0 {
		return false
	}
	fg, _, _ := mayhemGetFG.Call()
	if fg == 0 {
		return false
	}
	if fg == win.hwnd {
		return true
	}
	target_pid := win.pid
	if target_pid == 0 {
		target_pid = mayhemWindowPID(win.hwnd)
	}
	return target_pid != 0 && mayhemWindowPID(fg) == target_pid
}

// is_tcls_foreground 查询当前系统前台状态：返回（是否属于 TCLS、前台句柄是否为 0 切换中、抢占者进程文件名）。
// 严禁读取或记录任何窗口标题，仅提取进程文件名用于脱敏诊断。
func (p *windows_quick_login_platform) is_tcls_foreground(win quick_login_window_info) (bool, bool, string) {
	if !win.found || win.hwnd == 0 {
		return false, false, ""
	}
	alive, _, _ := mayhemIsWindow.Call(win.hwnd)
	if alive == 0 {
		return false, false, ""
	}
	iconic, _, _ := mayhemIconic.Call(win.hwnd)
	if iconic != 0 {
		return false, false, ""
	}
	fg, _, _ := mayhemGetFG.Call()
	if fg == 0 {
		return false, true, ""
	}
	if fg == win.hwnd {
		return true, false, ""
	}
	target_pid := win.pid
	if target_pid == 0 {
		target_pid = mayhemWindowPID(win.hwnd)
	}
	fg_pid := mayhemWindowPID(fg)
	if target_pid != 0 && fg_pid == target_pid {
		return true, false, ""
	}
	if fg_pid != 0 {
		return false, false, safe_file_basename(windowsProcessImagePath(fg_pid))
	}
	return false, false, ""
}

func (p *windows_quick_login_platform) focus_tcls_window(hwnd uintptr) bool {
	if hwnd == 0 {
		return false
	}
	alive, _, _ := mayhemIsWindow.Call(hwnd)
	if alive == 0 {
		return false
	}
	pid := mayhemWindowPID(hwnd)
	target_info := quick_login_window_info{found: true, hwnd: hwnd, pid: pid}
	if verify_tcls_foreground(target_info) {
		return true
	}
	iconic, _, _ := mayhemIconic.Call(hwnd)
	if iconic != 0 {
		ql_proc_show_window.Call(hwnd, ql_sw_restore)
	}
	ql_proc_bring_top.Call(hwnd)
	ql_proc_set_fg.Call(hwnd)
	if verify_tcls_foreground(target_info) {
		return true
	}

	// 常规置顶未生效时，锁线程短暂 AttachThreadInput 到当前前台线程后再次置顶并立即解除绑定。
	fg, _, _ := mayhemGetFG.Call()
	if fg != 0 && fg != hwnd {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		cur_tid, _, _ := ql_proc_get_cur_tid.Call()
		var fg_pid uint32
		fg_tid, _, _ := mayhemGetPID.Call(fg, uintptr(unsafe.Pointer(&fg_pid)))
		if cur_tid != 0 && fg_tid != 0 && cur_tid != fg_tid {
			attached, _, _ := ql_proc_attach_input.Call(cur_tid, fg_tid, 1)
			if attached != 0 {
				defer ql_proc_attach_input.Call(cur_tid, fg_tid, 0)
				ql_proc_bring_top.Call(hwnd)
				ql_proc_set_fg.Call(hwnd)
			}
		}
	}
	return verify_tcls_foreground(target_info)
}

// capture_tcls_client 纯内存截取 TCLS 客户区：BitBlt 为主路径，若遇全黑帧则自动走 PrintWindow 回退。
func (p *windows_quick_login_platform) capture_tcls_client(win quick_login_window_info) (quick_login_frame, bool) {
	if !win.found || win.minimized || !win.client_rect.valid() {
		return quick_login_frame{}, false
	}
	if win.client_rect.w > 8192 || win.client_rect.h > 4320 {
		return quick_login_frame{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return quick_login_frame{}, false
	}

	var frame quick_login_frame
	ok := false
	withPerMonitorDPIContext(func() {
		rect, rect_ok := mayhemQueryClientRect(win.hwnd)
		if !rect_ok || rect.W <= 0 || rect.H <= 0 || rect.W > 8192 || rect.H > 4320 {
			return
		}
		screen_dc, _, _ := mayhemGetDC.Call(0)
		if screen_dc == 0 {
			return
		}
		defer mayhemReleaseDC.Call(0, screen_dc)

		if !p.capture_db.ensure(screen_dc, rect.W, rect.H) {
			return
		}
		need_bytes, len_ok := p.capture_db.ensurePixelBufferLen(rect.W, rect.H)
		if !len_ok {
			return
		}

		// 主路径：BitBlt 直接从桌面合成器读取客户区物理矩形
		engine := "bitblt"
		blt_ok, _, _ := mayhemBitBlt.Call(
			p.capture_db.memDC,
			0, 0,
			uintptr(rect.W), uintptr(rect.H),
			screen_dc,
			uintptr(rect.X), uintptr(rect.Y),
			mayhemSRCCOPY,
		)
		if blt_ok != 0 {
			src := unsafe.Slice((*byte)(p.capture_db.dibBits), need_bytes)
			buf := make([]byte, need_bytes)
			copy(buf, src)
			candidate := quick_login_frame{width: rect.W, height: rect.H, bgra: buf, capture_engine: engine}
			if !is_frame_all_black(candidate) {
				frame = candidate
				ok = true
				return
			}
		}

		// 回退路径：PrintWindow(PW_CLIENTONLY | PW_RENDERFULLCONTENT)
		if mayhemPrintWindow.Find() == nil {
			pw_ok, _, _ := mayhemPrintWindow.Call(win.hwnd, p.capture_db.memDC, mayhemPWClientOnly|mayhemPWRenderFullContent)
			if pw_ok != 0 {
				src := unsafe.Slice((*byte)(p.capture_db.dibBits), need_bytes)
				buf := make([]byte, need_bytes)
				copy(buf, src)
				candidate := quick_login_frame{width: rect.W, height: rect.H, bgra: buf, capture_engine: "printwindow"}
				if !is_frame_all_black(candidate) {
					frame = candidate
					ok = true
					return
				}
			}
		}
	})
	return frame, ok
}

func (p *windows_quick_login_platform) ocr_region(ctx context.Context, frame quick_login_frame, region quick_login_rect) (string, []quick_login_ocr_word, error) {
	p.mu.Lock()
	ocr := p.ocr
	p.mu.Unlock()
	if ocr == nil || !ocr.is_available() {
		return "", nil, errors.New("winrt ocr unavailable")
	}
	return ocr.recognize_region(ctx, frame, region)
}

func (p *windows_quick_login_platform) click_client(win quick_login_window_info, client_x, client_y int) error {
	if !win.found || win.hwnd == 0 {
		return errors.New("target window unavailable")
	}
	if !verify_tcls_foreground(win) {
		return err_quick_login_focus_lost
	}
	var err error
	withPerMonitorDPIContext(func() {
		if !verify_tcls_foreground(win) {
			err = err_quick_login_focus_lost
			return
		}
		rect, ok := mayhemQueryClientRect(win.hwnd)
		if !ok || client_x < 0 || client_y < 0 || client_x >= rect.W || client_y >= rect.H {
			err = errors.New("click coordinates out of client bounds")
			return
		}
		screen_x := rect.X + client_x
		screen_y := rect.Y + client_y

		vx_raw, _, _ := ql_proc_sys_metrics.Call(ql_sm_xvirtualscreen)
		vy_raw, _, _ := ql_proc_sys_metrics.Call(ql_sm_yvirtualscreen)
		vw_raw, _, _ := ql_proc_sys_metrics.Call(ql_sm_cxvirtualscreen)
		vh_raw, _, _ := ql_proc_sys_metrics.Call(ql_sm_cyvirtualscreen)
		vx, vy, vw, vh := int(int32(vx_raw)), int(int32(vy_raw)), int(int32(vw_raw)), int(int32(vh_raw))
		if vw <= 1 || vh <= 1 {
			err = errors.New("virtual desktop metrics unavailable")
			return
		}
		nx := int32(((screen_x-vx)*65535 + (vw-1)/2) / (vw - 1))
		ny := int32(((screen_y-vy)*65535 + (vh-1)/2) / (vh - 1))

		move_ev := win_input_mouse{
			input_type: ql_input_mouse,
			mi: win_mouse_input{
				dx:       nx,
				dy:       ny,
				dw_flags: ql_mouse_move | ql_mouse_absolute | ql_mouse_virtual_desk,
			},
		}
		// 移动后用 GetCursorPos 核对物理光标偏差（≤3 像素），偏了重新移动，最多 3 次；3 次均超限则返回错误不点击。
		cursor_aligned := false
		for move_try := 0; move_try < 3; move_try++ {
			if send_mouse_inputs(move_ev) != 1 {
				err = errors.New("send mouse move blocked")
				return
			}
			time.Sleep(20 * time.Millisecond)
			var pt win_point
			ok_pos, _, _ := ql_proc_get_cursor_pos.Call(uintptr(unsafe.Pointer(&pt)))
			if ok_pos != 0 && cursor_within_tolerance(int(pt.x), int(pt.y), screen_x, screen_y, 3) {
				cursor_aligned = true
				break
			}
		}
		if !cursor_aligned {
			err = errors.New("cursor position verification failed")
			return
		}
		if !verify_tcls_foreground(win) {
			err = err_quick_login_focus_lost
			return
		}

		// 按下与抬起均携带 MOVE|ABSOLUTE|VIRTUALDESK，防止按下瞬间坐标未绑定被远程控制或用户挪偏。
		down_ev := win_input_mouse{
			input_type: ql_input_mouse,
			mi: win_mouse_input{
				dx:       nx,
				dy:       ny,
				dw_flags: ql_mouse_move | ql_mouse_left_down | ql_mouse_absolute | ql_mouse_virtual_desk,
			},
		}
		up_ev := win_input_mouse{
			input_type: ql_input_mouse,
			mi: win_mouse_input{
				dx:       nx,
				dy:       ny,
				dw_flags: ql_mouse_move | ql_mouse_left_up | ql_mouse_absolute | ql_mouse_virtual_desk,
			},
		}
		if send_mouse_inputs(down_ev) != 1 {
			err = errors.New("send mouse down blocked")
			return
		}
		time.Sleep(30 * time.Millisecond)
		if send_mouse_inputs(up_ev) != 1 {
			err = errors.New("send mouse up blocked")
			return
		}
	})
	return err
}

func (p *windows_quick_login_platform) clear_focused_input(win quick_login_window_info) error {
	return p.clear_focused_input_with_method(win, ql_clear_method_scancode)
}

// clear_focused_input_with_method 按指定方式清空焦点输入框（scancode / vk_scancode / wm_key）；
// Ctrl 与 A 分步按下并用 defer 保证任何失败路径都释放 Ctrl，避免系统卡键。
func (p *windows_quick_login_platform) clear_focused_input_with_method(win quick_login_window_info, method quick_login_clear_method) error {
	if !verify_tcls_foreground(win) {
		return err_quick_login_focus_lost
	}
	switch method {
	case ql_clear_method_vk_scancode:
		hkl := query_window_keyboard_layout(win.hwnd)
		ctrl_sc := map_vk_to_scancode_ex(ql_vk_control, hkl)
		a_sc := map_vk_to_scancode_ex(ql_vk_a, hkl)
		back_sc := map_vk_to_scancode_ex(ql_vk_back, hkl)
		if err := send_modifier_chord(
			func() bool { return send_keybd_inputs(make_vk_scancode_key(ql_vk_control, ctrl_sc, false)) == 1 },
			func() bool { return send_keybd_inputs(make_vk_scancode_key(ql_vk_control, ctrl_sc, true)) == 1 },
			func() bool { return send_keybd_inputs(make_vk_scancode_key(ql_vk_a, a_sc, false)) == 1 },
			func() bool { return send_keybd_inputs(make_vk_scancode_key(ql_vk_a, a_sc, true)) == 1 },
			func() { time.Sleep(20 * time.Millisecond) },
		); err != nil {
			return err
		}
		time.Sleep(25 * time.Millisecond)
		if !verify_tcls_foreground(win) {
			return err_quick_login_focus_lost
		}
		if send_keybd_inputs(make_vk_scancode_key(ql_vk_back, back_sc, false), make_vk_scancode_key(ql_vk_back, back_sc, true)) != 2 {
			return errors.New("send vk backspace blocked")
		}
		time.Sleep(25 * time.Millisecond)
		return nil

	case ql_clear_method_wm_key:
		focus_hwnd, err := resolve_tcls_focus_control(win)
		if err != nil {
			return err
		}
		if err := verify_tcls_focus_control_unchanged(win, focus_hwnd); err != nil {
			return err
		}
		// 对已核验归属登录器 PID 的焦点控件发送全选清空与退格消息
		_, _, _ = ql_proc_post_message.Call(focus_hwnd, uintptr(ql_em_setsel), 0, ^uintptr(0))
		_, _, _ = ql_proc_post_message.Call(focus_hwnd, uintptr(ql_wm_clear), 0, 0)
		_, _, _ = ql_proc_post_message.Call(focus_hwnd, uintptr(ql_wm_keydown), uintptr(ql_vk_back), 1)
		_, _, _ = ql_proc_post_message.Call(focus_hwnd, uintptr(ql_wm_keyup), uintptr(ql_vk_back), 1)
		time.Sleep(25 * time.Millisecond)
		return nil

	default:
		ctrl_sc := map_vk_to_scancode(ql_vk_control)
		a_sc := map_vk_to_scancode(ql_vk_a)
		back_sc := map_vk_to_scancode(ql_vk_back)
		if ctrl_sc == 0 || a_sc == 0 || back_sc == 0 {
			return errors.New("scancode unavailable")
		}
		if err := send_modifier_chord(
			func() bool { return send_keybd_inputs(make_scancode_key(ctrl_sc, false)) == 1 },
			func() bool { return send_keybd_inputs(make_scancode_key(ctrl_sc, true)) == 1 },
			func() bool { return send_keybd_inputs(make_scancode_key(a_sc, false)) == 1 },
			func() bool { return send_keybd_inputs(make_scancode_key(a_sc, true)) == 1 },
			func() { time.Sleep(20 * time.Millisecond) },
		); err != nil {
			return err
		}
		time.Sleep(25 * time.Millisecond)
		if !verify_tcls_foreground(win) {
			return err_quick_login_focus_lost
		}
		if send_keybd_inputs(make_scancode_key(back_sc, false), make_scancode_key(back_sc, true)) != 2 {
			return errors.New("send backspace blocked")
		}
		time.Sleep(25 * time.Millisecond)
		return nil
	}
}

// read_live_capslock_state 读取目标前台线程真实的 CapsLock 切换态。
// 选型说明：
//  1. 保留硬件扫描码 KEYEVENTF_SCANCODE（不退化为纯 KEYEVENTF_UNICODE），因腾讯 SafeEdit 控件对扫描码兼容性显著高于 Unicode 事件；
//  2. 无消息循环的后台 Go 线程直接调用 GetKeyState(VK_CAPITAL) 会读到陈旧线程队列缓存，因此锁线程短暂 AttachThreadInput 到前台窗口线程后
//     调用 GetKeyboardState 读取实时 VK_CAPITAL 切换位，读完立即解绑，绝不在 SendInput 期间保持附着。
func read_live_capslock_state(target_hwnd uintptr) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	attached := false
	cur_tid, _, _ := ql_proc_get_cur_tid.Call()
	var target_tid uintptr
	if target_hwnd != 0 {
		var pid uint32
		target_tid, _, _ = mayhemGetPID.Call(target_hwnd, uintptr(unsafe.Pointer(&pid)))
	}
	if cur_tid != 0 && target_tid != 0 && cur_tid != target_tid {
		ok, _, _ := ql_proc_attach_input.Call(cur_tid, target_tid, 1)
		if ok != 0 {
			attached = true
			defer ql_proc_attach_input.Call(cur_tid, target_tid, 0)
		}
	}
	if attached {
		var kbd_state [256]byte
		if ok, _, _ := ql_proc_get_kbd_state.Call(uintptr(unsafe.Pointer(&kbd_state[0]))); ok != 0 {
			return (kbd_state[ql_vk_capital] & 1) != 0
		}
	}
	caps_state, _, _ := ql_proc_get_keystate.Call(uintptr(ql_vk_capital))
	return (uint16(caps_state) & 1) != 0
}

func wait_quick_login_ctx_delay(ctx context.Context, d time.Duration) error {
	if ctx == nil || d <= 0 {
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// type_text_bytes 默认采用硬件扫描码方式逐字输入，委托至 type_text_with_method。
func (p *windows_quick_login_platform) type_text_bytes(ctx context.Context, win quick_login_window_info, text []byte, is_secret bool) error {
	return p.type_text_with_method(ctx, win, ql_input_method_scancode, text, is_secret)
}

// type_text_with_method 按指定输入方式逐字输入（①scancode ②vk_scancode ③unicode ④wm_char）；
// 直接用 utf8.DecodeRune 遍历 []byte（零 string 堆副本），每字前校验 ctx 取消与 TCLS 前台焦点，绝不把密码键入他窗。
func (p *windows_quick_login_platform) type_text_with_method(ctx context.Context, win quick_login_window_info, method quick_login_input_method, text []byte, _ bool) error {
	if len(text) == 0 {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !verify_tcls_foreground(win) {
		return err_quick_login_focus_lost
	}

	var caps_on bool
	var shift_sc uint16
	var hkl uintptr
	var focus_hwnd uintptr

	switch method {
	case ql_input_method_scancode:
		caps_on = read_live_capslock_state(win.hwnd)
		shift_sc = map_vk_to_scancode(ql_vk_shift)
	case ql_input_method_vk_scancode:
		caps_on = read_live_capslock_state(win.hwnd)
		hkl = query_window_keyboard_layout(win.hwnd)
		shift_sc = map_vk_to_scancode_ex(ql_vk_shift, hkl)
	case ql_input_method_unicode:
		// 纯 KEYEVENTF_UNICODE 无需扫描码与 CapsLock 状态
	case ql_input_method_wm_char:
		var err error
		focus_hwnd, err = resolve_tcls_focus_control(win)
		if err != nil {
			return err
		}
		// wm_char 逐字发送前均复核焦点控件仍有效、句柄未变且属于登录器 PID；任一不满足立即停止。
		return send_wm_char_sequence(
			ctx,
			text,
			func() error { return verify_tcls_focus_control_unchanged(win, focus_hwnd) },
			func(r rune) error { return send_wm_char_rune(focus_hwnd, r) },
			func(c context.Context) error { return wait_quick_login_ctx_delay(c, 20*time.Millisecond) },
		)
	default:
		caps_on = read_live_capslock_state(win.hwnd)
		shift_sc = map_vk_to_scancode(ql_vk_shift)
	}

	for offset := 0; offset < len(text); {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if !verify_tcls_foreground(win) {
			return err_quick_login_focus_lost
		}
		r, size := utf8.DecodeRune(text[offset:])
		if size <= 0 {
			break
		}
		offset += size

		var send_err error
		switch method {
		case ql_input_method_vk_scancode:
			send_err = dispatch_ascii_or_unicode_rune(
				r,
				func(ch rune) error { return send_ascii_rune_vk_scancode(ch, caps_on, shift_sc, hkl) },
				send_unicode_rune,
			)
		case ql_input_method_unicode:
			send_err = send_unicode_rune(r)
		default:
			send_err = dispatch_ascii_or_unicode_rune(
				r,
				func(ch rune) error { return send_ascii_rune_scancode(ch, caps_on, shift_sc) },
				send_unicode_rune,
			)
		}
		if send_err != nil {
			return send_err
		}
		if err := wait_quick_login_ctx_delay(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

// query_window_keyboard_layout 获取目标窗口线程的键盘布局句柄 HKL。
func query_window_keyboard_layout(hwnd uintptr) uintptr {
	var pid uint32
	tid, _, _ := mayhemGetPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	hkl, _, _ := ql_proc_get_kbd_layout.Call(tid)
	return hkl
}

func map_vk_to_scancode_ex(vk uint16, hkl uintptr) uint16 {
	if hkl != 0 {
		sc, _, _ := ql_proc_map_vk_ex.Call(uintptr(vk), uintptr(ql_mapvk_vk_to_vsc), hkl)
		if sc != 0 {
			return uint16(sc)
		}
	}
	return map_vk_to_scancode(vk)
}

func make_vk_scancode_key(vk, sc uint16, key_up bool) win_input_keybd {
	var flags uint32
	if key_up {
		flags = ql_keyevent_keyup
	}
	return win_input_keybd{
		input_type: ql_input_keyboard,
		ki: win_keybd_input{
			w_vk:     vk,
			w_scan:   sc,
			dw_flags: flags,
		},
	}
}

// send_ascii_rune_vk_scancode 同时填充 wVk 与 wScan（不设 KEYEVENTF_SCANCODE），使用 VkKeyScanExW/MapVirtualKeyExW 含 Shift。
func send_ascii_rune_vk_scancode(r rune, caps_on bool, shift_sc uint16, hkl uintptr) error {
	var res uintptr
	if hkl != 0 {
		res, _, _ = ql_proc_vk_key_scan_ex.Call(uintptr(uint16(r)), hkl)
	} else {
		res, _, _ = ql_proc_vk_key_scan.Call(uintptr(uint16(r)))
	}
	packed := int16(res)
	if packed == -1 {
		return err_quick_login_scancode_unmapped
	}
	vk := uint16(packed & 0xFF)
	shift_state := byte((packed >> 8) & 0xFF)
	if shift_state&0x06 != 0 {
		return err_quick_login_scancode_unmapped
	}
	need_shift := (shift_state & 0x01) != 0
	if caps_on && ((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
		need_shift = !need_shift
	}
	sc := map_vk_to_scancode_ex(vk, hkl)
	if need_shift {
		if send_keybd_inputs(make_vk_scancode_key(ql_vk_shift, shift_sc, false)) != 1 {
			return err_quick_login_send_input_blocked
		}
		defer func() {
			_ = send_keybd_inputs(make_vk_scancode_key(ql_vk_shift, shift_sc, true))
		}()
	}
	if send_keybd_inputs(make_vk_scancode_key(vk, sc, false)) != 1 {
		return err_quick_login_send_input_blocked
	}
	time.Sleep(12 * time.Millisecond)
	if send_keybd_inputs(make_vk_scancode_key(vk, sc, true)) != 1 {
		return err_quick_login_send_input_blocked
	}
	return nil
}

// resolve_tcls_focus_control 通过 GetGUIThreadInfo 获取前台线程当前焦点控件句柄，并严格校验其归属登录器进程。
func resolve_tcls_focus_control(win quick_login_window_info) (uintptr, error) {
	fg, _, _ := mayhemGetFG.Call()
	if fg == 0 {
		return 0, err_quick_login_focus_lost
	}
	target_pid := win.pid
	if target_pid == 0 {
		target_pid = mayhemWindowPID(win.hwnd)
	}
	var fg_pid uint32
	fg_tid, _, _ := mayhemGetPID.Call(fg, uintptr(unsafe.Pointer(&fg_pid)))
	if target_pid == 0 || fg_pid != target_pid || fg_tid == 0 {
		return 0, err_quick_login_focus_lost
	}
	info := win_gui_thread_info{
		cb_size: uint32(unsafe.Sizeof(win_gui_thread_info{})),
	}
	ok, _, _ := ql_proc_get_gui_thread.Call(fg_tid, uintptr(unsafe.Pointer(&info)))
	if ok == 0 || info.hwnd_focus == 0 {
		return 0, errors.New("gui thread focus control unavailable")
	}
	if mayhemWindowPID(info.hwnd_focus) != target_pid {
		return 0, err_quick_login_focus_lost
	}
	return info.hwnd_focus, nil
}

// verify_tcls_focus_control_unchanged 复核目标焦点控件句柄仍有效、归属登录器 PID 且仍是前台线程当前焦点控件。
func verify_tcls_focus_control_unchanged(win quick_login_window_info, expected_focus uintptr) error {
	if expected_focus == 0 || !verify_tcls_foreground(win) {
		return err_quick_login_focus_lost
	}
	alive, _, _ := mayhemIsWindow.Call(expected_focus)
	if alive == 0 {
		return err_quick_login_focus_lost
	}
	target_pid := win.pid
	if target_pid == 0 {
		target_pid = mayhemWindowPID(win.hwnd)
	}
	if target_pid == 0 || mayhemWindowPID(expected_focus) != target_pid {
		return err_quick_login_focus_lost
	}
	cur_focus, err := resolve_tcls_focus_control(win)
	if err != nil || cur_focus != expected_focus {
		return err_quick_login_focus_lost
	}
	return nil
}

// send_wm_char_rune 向已核验属于登录器进程的焦点控件发送 WM_CHAR 消息。
func send_wm_char_rune(focus_hwnd uintptr, r rune) error {
	units := utf16.Encode([]rune{r})
	for _, u := range units {
		ok, _, _ := ql_proc_post_message.Call(focus_hwnd, uintptr(ql_wm_char), uintptr(u), 1)
		if ok == 0 {
			return err_quick_login_send_input_blocked
		}
	}
	return nil
}

func (p *windows_quick_login_platform) send_key(win quick_login_window_info, key_name string) error {
	if !verify_tcls_foreground(win) {
		return err_quick_login_focus_lost
	}
	var vk uint16
	switch strings.ToLower(strings.TrimSpace(key_name)) {
	case "tab":
		vk = ql_vk_tab
	case "enter", "return":
		vk = ql_vk_return
	case "escape", "esc":
		vk = ql_vk_escape
	default:
		return errors.New("unsupported key")
	}
	sc := map_vk_to_scancode(vk)
	if sc == 0 {
		return errors.New("scancode unavailable")
	}
	if send_keybd_inputs(make_scancode_key(sc, false), make_scancode_key(sc, true)) != 2 {
		return errors.New("send key blocked")
	}
	return nil
}

func map_vk_to_scancode(vk uint16) uint16 {
	sc, _, _ := ql_proc_map_vk.Call(uintptr(vk), uintptr(ql_mapvk_vk_to_vsc))
	return uint16(sc)
}

func make_scancode_key(sc uint16, key_up bool) win_input_keybd {
	flags := ql_keyevent_scancode
	if key_up {
		flags |= ql_keyevent_keyup
	}
	return win_input_keybd{
		input_type: ql_input_keyboard,
		ki: win_keybd_input{
			w_vk:     0,
			w_scan:   sc,
			dw_flags: flags,
		},
	}
}

func send_ascii_rune_scancode(r rune, caps_on bool, shift_sc uint16) error {
	res, _, _ := ql_proc_vk_key_scan.Call(uintptr(uint16(r)))
	packed := int16(res)
	if packed == -1 {
		return err_quick_login_scancode_unmapped
	}
	vk := uint16(packed & 0xFF)
	shift_state := byte((packed >> 8) & 0xFF)
	// 若包含 Ctrl/Alt 修饰则尚未发键，返回 unmapped 交由 Unicode 路径避免误发快捷键
	if shift_state&0x06 != 0 {
		return err_quick_login_scancode_unmapped
	}
	need_shift := (shift_state & 0x01) != 0
	if caps_on && ((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
		need_shift = !need_shift
	}
	sc := map_vk_to_scancode(vk)
	if sc == 0 || (need_shift && shift_sc == 0) {
		return err_quick_login_scancode_unmapped
	}
	// 一旦开始发送 SendInput，任何阻断均返回 err_quick_login_send_input_blocked，严禁回退 Unicode 重复输入。
	if need_shift {
		if send_keybd_inputs(make_scancode_key(shift_sc, false)) != 1 {
			return err_quick_login_send_input_blocked
		}
		defer func() {
			_ = send_keybd_inputs(make_scancode_key(shift_sc, true))
		}()
	}
	if send_keybd_inputs(make_scancode_key(sc, false)) != 1 {
		return err_quick_login_send_input_blocked
	}
	time.Sleep(12 * time.Millisecond)
	if send_keybd_inputs(make_scancode_key(sc, true)) != 1 {
		return err_quick_login_send_input_blocked
	}
	return nil
}

func send_unicode_rune(r rune) error {
	units := utf16.Encode([]rune{r})
	for _, u := range units {
		down := win_input_keybd{
			input_type: ql_input_keyboard,
			ki: win_keybd_input{
				w_vk:     0,
				w_scan:   u,
				dw_flags: ql_keyevent_unicode,
			},
		}
		up := win_input_keybd{
			input_type: ql_input_keyboard,
			ki: win_keybd_input{
				w_vk:     0,
				w_scan:   u,
				dw_flags: ql_keyevent_unicode | ql_keyevent_keyup,
			},
		}
		if send_keybd_inputs(down, up) != 2 {
			return err_quick_login_send_input_blocked
		}
	}
	return nil
}

func send_mouse_inputs(events ...win_input_mouse) uint32 {
	if len(events) == 0 {
		return 0
	}
	sent, _, _ := ql_proc_send_input.Call(
		uintptr(len(events)),
		uintptr(unsafe.Pointer(&events[0])),
		unsafe.Sizeof(events[0]),
	)
	return uint32(sent)
}

func send_keybd_inputs(events ...win_input_keybd) uint32 {
	if len(events) == 0 {
		return 0
	}
	sent, _, _ := ql_proc_send_input.Call(
		uintptr(len(events)),
		uintptr(unsafe.Pointer(&events[0])),
		unsafe.Sizeof(events[0]),
	)
	return uint32(sent)
}
