package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 测试用虚构凭据常量（严禁使用任何真实 QQ 号或昵称）。
const (
	test_fake_qq_account  = "100008899"
	test_fake_qq_password = "FakeTestPassword#2026"
)

// make_solid_frame 生成纯色 BGRA 内存测试帧。
func make_solid_frame(w, h int, b, g, r byte) quick_login_frame {
	buf := make([]byte, w*h*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i] = b
		buf[i+1] = g
		buf[i+2] = r
		buf[i+3] = 255
	}
	return quick_login_frame{width: w, height: h, bgra: buf, capture_engine: "fake"}
}

// paint_rect_frame 在帧指定区域内涂色，供测试白卡弹窗与密码掩码圆点使用。
func paint_rect_frame(frame *quick_login_frame, rect quick_login_rect, b, g, r byte) {
	clamped := rect.clamp_to_bounds(frame.width, frame.height)
	stride := frame.width * 4
	for y := clamped.y; y < clamped.y+clamped.h; y++ {
		for x := clamped.x; x < clamped.x+clamped.w; x++ {
			off := y*stride + x*4
			frame.bgra[off] = b
			frame.bgra[off+1] = g
			frame.bgra[off+2] = r
			frame.bgra[off+3] = 255
		}
	}
}

// paint_password_dots 在密码框内绘制模拟掩码圆点（亮白像素），自动适配框宽避免长密码溢出。
func paint_password_dots(frame *quick_login_frame, box quick_login_rect, count int) {
	if count <= 0 || !box.valid() {
		return
	}
	inner := compute_input_box_inner_rect(frame.width, frame.height, box)
	if !inner.valid() {
		return
	}
	avail_w := inner.w - max_int(8, inner.h/4) - 4
	step := 10
	dot_w := 5
	if count*step > avail_w && avail_w > 0 {
		step = avail_w / count
		if step < 4 {
			step = 4
		}
		if dot_w > step-2 {
			dot_w = step - 2
		}
		if dot_w < 2 {
			dot_w = 2
		}
	}
	cy := inner.y + inner.h/2
	start_x := inner.x + 2
	for i := 0; i < count; i++ {
		dx := start_x + i*step
		paint_rect_frame(frame, quick_login_rect{x: dx, y: cy - dot_w/2, w: dot_w, h: dot_w}, 240, 240, 240)
	}
}

// fake_quick_login_clock 提供可注入的虚拟时钟与同步等待推进钩子，
// 让所有状态机单测完全脱离真实墙钟与宿主机 CPU 负载，100% 确定性运行。
type fake_quick_login_clock struct {
	mu      sync.Mutex
	current time.Time
	on_wait func(d time.Duration, now time.Time)
}

func new_fake_quick_login_clock() *fake_quick_login_clock {
	return &fake_quick_login_clock{
		current: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
	}
}

func (c *fake_quick_login_clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *fake_quick_login_clock) wait(ctx context.Context, d time.Duration) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	c.current = c.current.Add(d)
	cur := c.current
	cb := c.on_wait
	c.mu.Unlock()
	if cb != nil {
		cb(d, cur)
	}
	return ctx == nil || ctx.Err() == nil
}

func attach_fake_clock(fsm *quick_login_fsm) *fake_quick_login_clock {
	clk := new_fake_quick_login_clock()
	fsm.set_clock(clk.now, clk.wait)
	return clk
}

// wait_channel_signal 在给定安全上限内等待事件通道（仅作死锁兜底，正常在微秒级返回）。
func wait_channel_signal[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("等待事件超时（疑似死锁）: %s", desc)
		var zero T
		return zero
	}
}

// fast_test_timeouts 返回单测专用超时配置：短轮询间隔加速执行，同时保留充足步骤余量避免高负载宿主机假超时。
func fast_test_timeouts() quick_login_timeouts {
	return quick_login_timeouts{
		poll_interval:            5 * time.Millisecond,
		action_settle:            5 * time.Millisecond,
		password_verify_wait:     5 * time.Millisecond,
		launch_window_timeout:    30 * time.Second,
		step_timeout:             30 * time.Second,
		pc_qq_timeout:            200 * time.Millisecond,
		pause_timeout:            30 * time.Second,
		league_wait_timeout:      30 * time.Second,
		focus_retry_timeout:      50 * time.Millisecond,
		focus_stable_interval:    2 * time.Millisecond,
		focus_resume_stable:      15 * time.Millisecond,
		server_name_read_timeout: 1200 * time.Millisecond,
	}
}

// fake_quick_login_platform 注入假屏幕、假 OCR 与假输入，完整验证状态机全部路径。
type fake_quick_login_platform struct {
	mu sync.Mutex

	supported             bool
	ocr_ok                bool
	league_running        bool
	pc_qq_running         bool
	launch_source         string
	launch_cancelled      bool
	launch_err            error
	launch_calls          int
	focus_calls           int
	refresh_calls         int
	password_type_cnt     int
	account_type_cnt      int
	clear_calls           int
	clicks                [][2]int
	typed_secrets_len     []int
	typed_account         string
	method_calls          []quick_login_input_method
	window                quick_login_window_info
	frame                 quick_login_frame
	ocr_handler           func(region quick_login_rect) (string, []quick_login_ocr_word, error)
	on_click              func(p *fake_quick_login_platform, x, y int)
	on_clear              func(p *fake_quick_login_platform) error
	on_clear_method       func(p *fake_quick_login_platform, method quick_login_clear_method) error
	clear_methods_called  []quick_login_clear_method
	on_type               func(ctx context.Context, p *fake_quick_login_platform, text []byte, is_secret bool) error
	on_type_method        func(ctx context.Context, p *fake_quick_login_platform, method quick_login_input_method, text []byte, is_secret bool) error
	on_launch             func(p *fake_quick_login_platform)
	on_focus              func(p *fake_quick_login_platform) bool
	on_focus_inspect      func(p *fake_quick_login_platform) (bool, bool, string)
	on_probe              func(p *fake_quick_login_platform) quick_login_window_info
	on_close              func(p *fake_quick_login_platform)
	close_calls           int
	self_elevated_val     bool
	self_elevated_known   bool
	tcls_process_alive_fn func(p *fake_quick_login_platform) (bool, bool)
	helper_enabled        bool
	helper_calls          int
	on_run_helper         func(ctx context.Context, run_id uint64, srv quick_login_server, secret *quick_login_secret_bytes, timeouts quick_login_timeouts, reporter quick_login_stage_reporter) (bool, quick_login_status, error)
}

func new_fake_quick_login_platform() *fake_quick_login_platform {
	f := make_solid_frame(1280, 800, 24, 20, 16)
	// 默认协议勾选框已打勾
	paint_rect_frame(&f, tcls_roi_agree_box.to_client_rect(1280, 800), 210, 210, 220)
	return &fake_quick_login_platform{
		supported:     true,
		ocr_ok:        true,
		launch_source: "tcls",
		window: quick_login_window_info{
			found:                true,
			visible:              true,
			foreground:           true,
			hwnd:                 0x1234,
			pid:                  4321,
			client_rect:          quick_login_rect{x: 100, y: 100, w: 1280, h: 800},
			dpi:                  96,
			scale_factor:         1.0,
			self_elevated:        false,
			target_elevated:      false,
			elevation_known:      true,
			elevation_probe_code: "token_elevation",
		},
		frame: f,
	}
}

func (p *fake_quick_login_platform) platform_supported() bool { return p.supported }
func (p *fake_quick_login_platform) ocr_available() bool      { return p.ocr_ok }

func (p *fake_quick_login_platform) is_self_elevated() (bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self_elevated_val, p.self_elevated_known
}

func (p *fake_quick_login_platform) is_tcls_process_alive() (bool, bool) {
	p.mu.Lock()
	fn := p.tcls_process_alive_fn
	p.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	return true, true
}

func (p *fake_quick_login_platform) can_run_elevated_helper() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.helper_enabled
}

func (p *fake_quick_login_platform) run_elevated_helper(
	ctx context.Context,
	run_id uint64,
	target_server quick_login_server,
	secret *quick_login_secret_bytes,
	timeouts quick_login_timeouts,
	reporter quick_login_stage_reporter,
) (bool, quick_login_status, error) {
	p.mu.Lock()
	p.helper_calls++
	cb := p.on_run_helper
	p.mu.Unlock()
	if cb != nil {
		return cb(ctx, run_id, target_server, secret, timeouts, reporter)
	}
	return false, quick_login_status{}, errors.New("fake helper runner not configured")
}

func (p *fake_quick_login_platform) launch_tcls(_ context.Context) (string, bool, error) {
	p.mu.Lock()
	p.launch_calls++
	cb := p.on_launch
	src, cancelled, err := p.launch_source, p.launch_cancelled, p.launch_err
	p.mu.Unlock()
	if cb != nil {
		cb(p)
	}
	return src, cancelled, err
}

func (p *fake_quick_login_platform) is_league_running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.league_running
}

func (p *fake_quick_login_platform) is_pc_qq_running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pc_qq_running
}

func (p *fake_quick_login_platform) probe_tcls_window() quick_login_window_info {
	p.mu.Lock()
	cb := p.on_probe
	win := p.window
	p.mu.Unlock()
	if cb != nil {
		return cb(p)
	}
	return win
}

func (p *fake_quick_login_platform) focus_tcls_window(_ uintptr) bool {
	p.mu.Lock()
	p.focus_calls++
	cb := p.on_focus
	p.mu.Unlock()
	if cb != nil {
		return cb(p)
	}
	p.mu.Lock()
	p.window.foreground = true
	p.window.minimized = false
	p.mu.Unlock()
	return true
}

func (p *fake_quick_login_platform) capture_tcls_client(_ quick_login_window_info) (quick_login_frame, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.frame.valid() {
		return quick_login_frame{}, false
	}
	cp := make([]byte, len(p.frame.bgra))
	copy(cp, p.frame.bgra)
	return quick_login_frame{
		width:          p.frame.width,
		height:         p.frame.height,
		bgra:           cp,
		capture_engine: p.frame.capture_engine,
	}, true
}

func (p *fake_quick_login_platform) ocr_region(_ context.Context, _ quick_login_frame, region quick_login_rect) (string, []quick_login_ocr_word, error) {
	p.mu.Lock()
	fn := p.ocr_handler
	p.mu.Unlock()
	if fn == nil {
		return "", nil, nil
	}
	return fn(region)
}

func (p *fake_quick_login_platform) click_client(_ quick_login_window_info, x, y int) error {
	p.mu.Lock()
	p.clicks = append(p.clicks, [2]int{x, y})
	cb := p.on_click
	p.mu.Unlock()
	if cb != nil {
		cb(p, x, y)
	}
	return nil
}

func (p *fake_quick_login_platform) is_tcls_foreground(_ quick_login_window_info) (bool, bool, string) {
	p.mu.Lock()
	cb := p.on_focus_inspect
	on_focus := p.on_focus
	p.mu.Unlock()
	if cb != nil {
		return cb(p)
	}
	if on_focus != nil {
		return on_focus(p), false, ""
	}
	return true, false, ""
}

func (p *fake_quick_login_platform) clear_focused_input(win quick_login_window_info) error {
	return p.clear_focused_input_with_method(win, ql_clear_method_scancode)
}

func (p *fake_quick_login_platform) clear_focused_input_with_method(_ quick_login_window_info, method quick_login_clear_method) error {
	p.mu.Lock()
	p.clear_calls++
	p.clear_methods_called = append(p.clear_methods_called, method)
	cb_m := p.on_clear_method
	cb := p.on_clear
	p.mu.Unlock()
	if cb_m != nil {
		return cb_m(p, method)
	}
	if cb != nil {
		return cb(p)
	}
	return nil
}

func (p *fake_quick_login_platform) type_text_bytes(ctx context.Context, win quick_login_window_info, text []byte, is_secret bool) error {
	return p.type_text_with_method(ctx, win, ql_input_method_scancode, text, is_secret)
}

func (p *fake_quick_login_platform) type_text_with_method(ctx context.Context, _ quick_login_window_info, method quick_login_input_method, text []byte, is_secret bool) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	p.mu.Lock()
	p.method_calls = append(p.method_calls, method)
	if is_secret {
		p.password_type_cnt++
		p.typed_secrets_len = append(p.typed_secrets_len, len(text))
	} else {
		p.account_type_cnt++
	}
	cb_m := p.on_type_method
	cb := p.on_type
	p.mu.Unlock()
	var err error
	if cb_m != nil {
		err = cb_m(ctx, p, method, text, is_secret)
	} else if cb != nil {
		err = cb(ctx, p, text, is_secret)
	}
	if err == nil && !is_secret {
		p.mu.Lock()
		p.typed_account = string(text)
		p.mu.Unlock()
	}
	return err
}

func (p *fake_quick_login_platform) close() {
	p.mu.Lock()
	p.close_calls++
	cb := p.on_close
	p.mu.Unlock()
	if cb != nil {
		cb(p)
	}
}

func (p *fake_quick_login_platform) send_key(_ quick_login_window_info, _ string) error { return nil }

func (p *fake_quick_login_platform) notify_refresh() {
	p.mu.Lock()
	p.refresh_calls++
	p.mu.Unlock()
}

func Test_QuickLogin_servers_catalog_and_fuzzy_match(t *testing.T) {
	servers := all_quick_login_servers()
	if len(servers) != 29 {
		t.Fatalf("内置物理大区数量 = %d, 期望 29", len(servers))
	}
	seen := map[string]bool{}
	for _, srv := range servers {
		if srv.ID == "" || srv.Name == "" || srv.Group == "" {
			t.Fatalf("大区定义不完整: %+v", srv)
		}
		if seen[srv.ID] {
			t.Fatalf("大区 ID 重复: %s", srv.ID)
		}
		seen[srv.ID] = true
	}
	// 精确、别名与单字 OCR 噪声容错
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"黑色玫瑰", "hn10"},
		{"网速良好 黑色玫瑰 (46ms)", "hn10"},
		{"教育网", "edu1"},
		{"黑色玫魂", "hn10"}, // 单字 OCR 容错
		{"峡谷之巅", "bg2"},
	} {
		got, ok := match_quick_login_server_text(tc.raw)
		if !ok || got.ID != tc.want {
			t.Fatalf("match(%q) = (%v, %v), want %s", tc.raw, got.ID, ok, tc.want)
		}
	}
}

func Test_QuickLogin_store_encrypt_decrypt_clear_and_manual_mode(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	ql := load_quick_login_store(store)

	// 1. 首次默认 unset，不创建凭据文件
	pub := ql.public_config()
	if pub.Mode != quick_login_mode_unset || pub.Enabled || pub.HasCredential {
		t.Fatalf("初始配置异常: %+v", pub)
	}

	// 2. 用户点「自己登录」：只落盘偏好，绝不创建凭据文件
	pub, err := ql.save_config(quick_login_save_request{Mode: quick_login_mode_manual})
	if err != nil {
		t.Fatal(err)
	}
	if pub.Mode != quick_login_mode_manual || pub.Enabled || pub.HasCredential {
		t.Fatalf("自己登录模式状态异常: %+v", pub)
	}
	if _, stat_err := os.Stat(filepath.Join(store.root, quick_login_cred_file)); !os.IsNotExist(stat_err) {
		t.Fatalf("选择自己登录不应创建凭据文件: %v", stat_err)
	}

	// 3. 保存凭据与大区
	pub, err = ql.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Enabled || !pub.HasCredential || pub.TargetServerID != "hn10" || pub.TargetServerName != "黑色玫瑰" {
		t.Fatalf("保存后脱敏配置异常: %+v", pub)
	}
	// 脱敏视图严禁包含明文账号或密码
	pub_json, _ := json.Marshal(pub)
	if strings.Contains(string(pub_json), test_fake_qq_account) || strings.Contains(string(pub_json), test_fake_qq_password) {
		t.Fatalf("脱敏配置接口泄露明文凭据: %s", pub_json)
	}
	if !strings.HasPrefix(pub.AccountMasked, "10") || !strings.HasSuffix(pub.AccountMasked, "99") || !strings.Contains(pub.AccountMasked, "*") {
		t.Fatalf("账号掩码格式异常: %q", pub.AccountMasked)
	}

	// 4. 磁盘文件必须为 0600 且不含明文密码/账号
	cred_path := filepath.Join(store.root, quick_login_cred_file)
	raw_cred, err := os.ReadFile(cred_path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw_cred, []byte(test_fake_qq_password)) || bytes.Contains(raw_cred, []byte(test_fake_qq_account)) {
		t.Fatal("磁盘凭据文件包含明文账号或密码")
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cred_path)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("凭据文件权限 = %o, 期望 0600", info.Mode().Perm())
		}
	}

	// 5. 执行期一次性解密并校验内存清零
	secret, srv, err := ql.load_secret_for_run()
	if err != nil {
		t.Fatal(err)
	}
	if srv.ID != "hn10" || string(secret.account) != test_fake_qq_account || string(secret.password) != test_fake_qq_password {
		t.Fatalf("解密结果不匹配: srv=%+v", srv)
	}
	acct_ref := secret.account
	pwd_ref := secret.password
	secret.clear_all()
	for i, b := range acct_ref {
		if b != 0 {
			t.Fatalf("账号字节切片下标 %d 未清零", i)
		}
	}
	for i, b := range pwd_ref {
		if b != 0 {
			t.Fatalf("密码字节切片下标 %d 未清零", i)
		}
	}

	// 6. 修改目标大区且 keep_password=true 时保留原加密凭据
	pub, err = ql.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		KeepPassword:   true,
		TargetServerID: "wt2",
	})
	if err != nil || pub.TargetServerID != "wt2" || !pub.Enabled {
		t.Fatalf("仅改大区失败: pub=%+v err=%v", pub, err)
	}

	// 7. 清除凭据后磁盘删除且不可再解密
	pub, err = ql.clear_credentials()
	if err != nil {
		t.Fatal(err)
	}
	if pub.HasCredential || pub.Enabled || pub.AccountMasked != "" {
		t.Fatalf("清除凭据后状态未复位: %+v", pub)
	}
	if _, stat_err := os.Stat(cred_path); !os.IsNotExist(stat_err) {
		t.Fatalf("清除凭据后文件仍存在: %v", stat_err)
	}
	if _, _, err := ql.load_secret_for_run(); err == nil {
		t.Fatal("清除凭据后不应还能解密")
	}

	// 8. 损坏或符号链接凭据文件必须被拒绝
	if err := os.WriteFile(cred_path, []byte("corrupted-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	ql_reloaded := load_quick_login_store(store)
	ql_reloaded.config.Mode = quick_login_mode_auto
	ql_reloaded.config.TargetServerID = "hn10"
	if _, _, err := ql_reloaded.load_secret_for_run(); err == nil {
		t.Fatal("损坏的凭据文件应拒绝解密")
	}
	if runtime.GOOS != "windows" {
		_ = os.Remove(cred_path)
		dummy := filepath.Join(store.root, "dummy.txt")
		_ = os.WriteFile(dummy, []byte("abc"), 0o600)
		if err := os.Symlink(dummy, cred_path); err == nil {
			if quick_login_cred_file_valid(store) {
				t.Fatal("符号链接凭据文件必须被拒绝")
			}
		}
	}
}

func Test_QuickLogin_vision_detectors_and_phrase_merge(t *testing.T) {
	// 1. 暗色画面不应误判白卡
	dark := make_solid_frame(1280, 800, 20, 18, 15)
	if detect_white_modal(dark).detected {
		t.Fatal("纯暗画面误判为白卡")
	}
	// 2. 完整居中白卡（手 Q 认证）应命中
	modal_frame := make_solid_frame(1280, 800, 20, 18, 15)
	paint_rect_frame(&modal_frame, tcls_roi_white_modal_full.to_client_rect(1280, 800), 255, 255, 255)
	if !detect_white_modal(modal_frame).detected {
		t.Fatal("居中白卡未检出")
	}
	// 3. 六图选一验证码：仅顶部标题带纯白、下方彩色图片偏暗，也应检出
	captcha_frame := make_solid_frame(1280, 800, 20, 18, 15)
	paint_rect_frame(&captcha_frame, tcls_roi_white_modal_header.to_client_rect(1280, 800), 250, 250, 250)
	if !detect_white_modal(captcha_frame).detected {
		t.Fatal("六图选一顶部白带未检出")
	}
	// 4. 密码框掩码点非空验证：有掩码点返回 true，无变化返回 false
	pwd_box := tcls_roi_password_box.to_client_rect(1280, 800)
	before_ink := measure_password_box_ink(dark, pwd_box)
	if verify_password_box_non_empty(before_ink, before_ink) {
		t.Fatal("空密码框不应通过非空验证")
	}
	filled := make_solid_frame(1280, 800, 20, 18, 15)
	paint_password_dots(&filled, pwd_box, 8)
	after_ink := measure_password_box_ink(filled, pwd_box)
	if !verify_password_box_non_empty(before_ink, after_ink) {
		t.Fatalf("已填掩码点未通过验证: before=%+v after=%+v", before_ink, after_ink)
	}
	// 5. WinRT 中文单字词框合并定位
	words := []quick_login_ocr_word{
		{text: "黑", rect: quick_login_rect{x: 300, y: 200, w: 20, h: 24}},
		{text: "色", rect: quick_login_rect{x: 322, y: 201, w: 20, h: 24}},
		{text: "玫", rect: quick_login_rect{x: 344, y: 199, w: 20, h: 24}},
		{text: "瑰", rect: quick_login_rect{x: 366, y: 200, w: 20, h: 24}},
	}
	merged, ok := find_ocr_phrase_rect(words, "黑色玫瑰")
	if !ok || merged.x != 300 || merged.w != 86 {
		t.Fatalf("单字词框合并失败: merged=%+v ok=%v", merged, ok)
	}
}

// Test_QuickLogin_fsm_full_flow_same_server 覆盖：正常全流程（当前大区已是目标大区，直接点确认选择进入游戏）。
func Test_QuickLogin_fsm_full_flow_same_server(t *testing.T) {
	p := new_fake_quick_login_platform()
	p.window.found = false // 先未打开，测试启动流程
	stage_screen := "none"

	p.on_launch = func(fp *fake_quick_login_platform) {
		fp.mu.Lock()
		fp.window.found = true
		stage_screen = "home"
		fp.mu.Unlock()
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := stage_screen
		p.mu.Unlock()
		switch cur {
		case "home":
			if region.x > 900 {
				return "QQ登录 微信登录", []quick_login_ocr_word{
					{text: "QQ", rect: quick_login_rect{x: 1110, y: 320, w: 28, h: 24}},
					{text: "登录", rect: quick_login_rect{x: 1140, y: 320, w: 40, h: 24}},
					{text: "微信登录", rect: quick_login_rect{x: 1110, y: 400, w: 70, h: 24}},
				}, nil
			}
		case "credentials":
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				p.mu.Lock()
				acct := p.typed_account
				p.mu.Unlock()
				return acct, nil, nil
			}
			if region.x > 900 {
				return "QQ登录 QQ帐号 QQ密码 记住账号 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		case "server":
			if region.y >= 440 {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
					{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
					{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
				}, nil
			}
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			// 模拟密码框真实收到输入并绘制与长度一致的掩码圆点
			paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		switch stage_screen {
		case "home":
			if x > 1050 && y >= 300 && y <= 360 {
				stage_screen = "credentials"
			}
		case "credentials":
			if x > 1050 && y >= 570 && y <= 630 {
				stage_screen = "server"
			}
		case "server":
			// 确认选择按钮附近点击后拉起游戏大厅
			if x >= 840 && x <= 980 && y >= 620 && y <= 680 {
				fp.league_running = true
			}
		}
	}

	target, _ := find_quick_login_server("hn10")
	// 使用互斥锁同步诊断回调写入，满足捕获写入审计与并发安全要求。
	var diag_mu sync.Mutex
	var diags []map[string]any
	fsm := new_quick_login_fsm(1, p, target, fast_test_timeouts(), nil, func(ev map[string]any) {
		diag_mu.Lock()
		diags = append(diags, ev)
		diag_mu.Unlock()
	})
	attach_fake_clock(fsm)
	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("正常同大区全流程失败: %+v", st)
	}
	if p.launch_calls != 1 || p.account_type_cnt != 1 || p.password_type_cnt != 1 || p.refresh_calls == 0 {
		t.Fatalf("交互计数异常: launch=%d acct=%d pwd=%d refresh=%d", p.launch_calls, p.account_type_cnt, p.password_type_cnt, p.refresh_calls)
	}
	// 确认诊断日志完整且绝不泄露任何账号或密码
	diag_mu.Lock()
	diag_raw, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if strings.Contains(string(diag_raw), test_fake_qq_account) || strings.Contains(string(diag_raw), test_fake_qq_password) {
		t.Fatalf("诊断日志泄露敏感信息: %s", diag_raw)
	}
	if !strings.Contains(string(diag_raw), `"window_w":1280`) || !strings.Contains(string(diag_raw), `"dpi":96`) || !strings.Contains(string(diag_raw), `"elevated_mismatch":false`) {
		t.Fatalf("诊断日志缺少窗口/DPI/权限字段: %s", diag_raw)
	}
}

// Test_QuickLogin_fsm_switch_server_with_tab 覆盖：当前大区不是目标 → 点服务器列表 → 切网通 Tab → 选目标大区 → 确认选择。
func Test_QuickLogin_fsm_switch_server_with_tab(t *testing.T) {
	p := new_fake_quick_login_platform()
	screen := "server_wheel"
	list_tab := "电信"

	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur, tab := screen, list_tab
		p.mu.Unlock()
		switch cur {
		case "server_wheel":
			return "艾欧尼亚 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "艾欧尼亚", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		case "server_list":
			if tab == "电信" {
				return "电信 网通 艾欧尼亚 黑色玫瑰", []quick_login_ocr_word{
					{text: "电信", rect: quick_login_rect{x: 180, y: 140, w: 50, h: 24}},
					{text: "网通", rect: quick_login_rect{x: 260, y: 140, w: 50, h: 24}},
					{text: "艾欧尼亚", rect: quick_login_rect{x: 200, y: 260, w: 90, h: 26}},
					{text: "黑色玫瑰", rect: quick_login_rect{x: 340, y: 260, w: 90, h: 26}},
				}, nil
			}
			return "电信 网通 比尔吉沃特 德玛西亚", []quick_login_ocr_word{
				{text: "电信", rect: quick_login_rect{x: 180, y: 140, w: 50, h: 24}},
				{text: "网通", rect: quick_login_rect{x: 260, y: 140, w: 50, h: 24}},
				{text: "德", rect: quick_login_rect{x: 340, y: 260, w: 20, h: 24}},
				{text: "玛", rect: quick_login_rect{x: 362, y: 260, w: 20, h: 24}},
				{text: "西", rect: quick_login_rect{x: 384, y: 260, w: 20, h: 24}},
				{text: "亚", rect: quick_login_rect{x: 406, y: 260, w: 20, h: 24}},
			}, nil
		case "picked_confirm":
			return "德玛西亚 确认选择", []quick_login_ocr_word{
				{text: "德玛西亚", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		switch screen {
		case "server_wheel":
			if x >= 1100 && y >= 690 {
				screen = "server_list"
			}
		case "server_list":
			if list_tab == "电信" && x >= 250 && x <= 320 && y >= 130 && y <= 170 {
				list_tab = "网通"
				return
			}
			if list_tab == "网通" && x >= 330 && x <= 440 && y >= 250 && y <= 290 {
				screen = "picked_confirm"
			}
		case "picked_confirm":
			if x >= 850 && x <= 970 && y >= 625 && y <= 675 {
				fp.league_running = true
			}
		}
	}

	target, _ := find_quick_login_server("wt2") // 德玛西亚（网通）
	fsm := new_quick_login_fsm(2, p, target, fast_test_timeouts(), nil, nil)
	attach_fake_clock(fsm)
	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("跨网通切大区流程失败: %+v", st)
	}
}

// Test_QuickLogin_fsm_captcha_and_mobile_auth_pause_then_resume 覆盖：
// 先图形验证码暂停（不自动作答）→ 再手机 QQ 一键认证暂停 → 用户完成后自动继续选大区。
func Test_QuickLogin_fsm_captcha_and_mobile_auth_pause_then_resume(t *testing.T) {
	// 显式标注平台指针类型，便于静态捕获审计识别 p.mu 互斥锁同步。
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	screen := "credentials"
	captcha_clicks_before := 0
	mobile_clicks_before := 0
	var seen_stages []string
	var stage_mu sync.Mutex

	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := screen
		acct := p.typed_account
		p.mu.Unlock()
		switch cur {
		case "credentials":
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return acct, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		case "captcha":
			return "安全验证 请选出图片中的内容", nil, nil
		case "mobile_auth":
			return "手机QQ一键认证 当前登录存在安全风险，请在手机QQ确认登录", nil, nil
		case "server":
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if screen == "credentials" && x > 1050 && y >= 570 {
			screen = "captcha"
			paint_rect_frame(&fp.frame, tcls_roi_white_modal_header.to_client_rect(1280, 800), 255, 255, 255)
			return
		}
		if screen == "server" && x >= 850 && y >= 625 {
			fp.league_running = true
		}
	}

	target, _ := find_quick_login_server("hn10")
	pause_phase := ""
	pause_ticks := 0
	fsm := new_quick_login_fsm(3, p, target, fast_test_timeouts(), func(st quick_login_status) {
		stage_mu.Lock()
		seen_stages = append(seen_stages, st.Stage)
		stage_mu.Unlock()

		if st.Stage == ql_stage_paused_captcha {
			p.mu.Lock()
			captcha_clicks_before = len(p.clicks)
			pause_phase = "captcha"
			pause_ticks = 0
			p.mu.Unlock()
		}
		if st.Stage == ql_stage_paused_mobile_auth {
			p.mu.Lock()
			mobile_clicks_before = len(p.clicks)
			pause_phase = "mobile_auth"
			pause_ticks = 0
			p.mu.Unlock()
		}
	}, nil)
	// 通过虚拟时钟的同步等待回调推进验证完成事件，彻底消除异步定时器在截屏与 OCR 之间撕裂画面的竞态与墙钟负载依赖。
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch pause_phase {
		case "captcha":
			pause_ticks++
			if pause_ticks >= 2 {
				if len(p.clicks) != captcha_clicks_before {
					t.Errorf("图形验证暂停期间违规发送点击: before=%d now=%d", captcha_clicks_before, len(p.clicks))
				}
				screen = "mobile_auth"
				paint_rect_frame(&p.frame, tcls_roi_white_modal_full.to_client_rect(1280, 800), 255, 255, 255)
				pause_phase = ""
			}
		case "mobile_auth":
			pause_ticks++
			if pause_ticks >= 2 {
				if len(p.clicks) != mobile_clicks_before {
					t.Errorf("手机认证暂停期间违规发送点击: before=%d now=%d", mobile_clicks_before, len(p.clicks))
				}
				screen = "server"
				p.frame = make_solid_frame(1280, 800, 24, 20, 16)
				pause_phase = ""
			}
		}
	}

	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("验证码+手机认证暂停恢复失败: st=%+v stages=%v", st, seen_stages)
	}
	joined := strings.Join(seen_stages, ",")
	if !strings.Contains(joined, ql_stage_paused_captcha) || !strings.Contains(joined, ql_stage_paused_mobile_auth) {
		t.Fatalf("未经历双暂停阶段: %v", seen_stages)
	}
	if captcha_clicks_before != mobile_clicks_before {
		t.Fatalf("暂停等待验证期间违规发送了点击: before=%d after=%d", captcha_clicks_before, mobile_clicks_before)
	}
}

// Test_QuickLogin_fsm_uipi_degradation 覆盖：目标提权而本软件未提权 → 不发任何输入、记录诊断并降级等待。
func Test_QuickLogin_fsm_uipi_degradation(t *testing.T) {
	// 显式标注平台指针类型，便于静态捕获审计识别 p.mu 互斥锁同步。
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	p.window.self_elevated = false
	p.window.target_elevated = true
	p.window.elevation_known = true
	p.window.elevation_probe_code = "open_token_denied"

	// 使用互斥锁与原子变量同步回调状态，避免裸写捕获变量。
	var diag_mu sync.Mutex
	var diags []map[string]any
	var saw_uipi atomic.Bool
	var uipi_ticks atomic.Int32
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(4, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_degraded_uipi {
			saw_uipi.Store(true)
		}
	}, func(ev map[string]any) {
		diag_mu.Lock()
		diags = append(diags, ev)
		diag_mu.Unlock()
	})
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		if !saw_uipi.Load() {
			return
		}
		if uipi_ticks.Add(1) >= 2 {
			p.mu.Lock()
			p.league_running = true
			p.mu.Unlock()
		}
	}

	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !saw_uipi.Load() {
		t.Fatal("未进入 UIPI 降级状态")
	}
	if len(p.clicks) != 0 || p.account_type_cnt != 0 || p.password_type_cnt != 0 {
		t.Fatalf("UIPI 不匹配时严禁发送任何键鼠输入: clicks=%d acct=%d pwd=%d", len(p.clicks), p.account_type_cnt, p.password_type_cnt)
	}
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("用户手动登录后未正常退场: %+v", st)
	}
	diag_mu.Lock()
	raw, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if !strings.Contains(string(raw), `"elevated_mismatch":true`) || !strings.Contains(string(raw), ql_degrade_uipi_mismatch) {
		t.Fatalf("UIPI 诊断记录缺失: %s", raw)
	}
}

// Test_QuickLogin_fsm_password_blocked_degrades_without_retry_then_picks_server 覆盖：
// 密码框全部输入方式均被拦截（截图验证仍空）→ 从不提交登录、置顶提示手动输密 → 用户登录后自动接管选大区！
func Test_QuickLogin_fsm_password_blocked_degrades_without_retry_then_picks_server(t *testing.T) {
	// 显式标注平台指针类型，便于静态捕获审计识别 p.mu 互斥锁同步。
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	screen := "credentials"
	var login_clicked atomic.Bool
	// on_type 故意不绘制任何掩码圆点，模拟腾讯安全控件拦截全部密码输入方式
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := screen
		acct := p.typed_account
		p.mu.Unlock()
		switch cur {
		case "credentials":
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return acct, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		case "server":
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if screen == "credentials" && x >= 1090 && y >= 575 {
			login_clicked.Store(true)
		}
		if screen == "server" && x >= 850 && y >= 625 {
			fp.league_running = true
		}
	}

	// 使用原子变量同步回调中的降级标志与等待计数。
	var saw_manual_pwd atomic.Bool
	var manual_pwd_ticks atomic.Int32
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(5, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_paused_manual_pwd {
			saw_manual_pwd.Store(true)
			if st.DegradedReason != ql_degrade_password_blocked {
				t.Errorf("降级原因错误: %q", st.DegradedReason)
			}
		}
	}, nil)
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		if !saw_manual_pwd.Load() {
			return
		}
		if manual_pwd_ticks.Add(1) == 2 {
			// 模拟用户手动输入密码并登录后进入大区页
			p.mu.Lock()
			screen = "server"
			p.mu.Unlock()
		}
	}

	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !saw_manual_pwd.Load() {
		t.Fatal("密码框为空时未降级到手动输入密码态")
	}
	if p.password_type_cnt != len(default_quick_login_input_methods) {
		t.Fatalf("应依次尝试全部 %d 种输入方式后降级，实际 = %d", len(default_quick_login_input_methods), p.password_type_cnt)
	}
	if login_clicked.Load() {
		t.Fatal("密码全部方式失败时绝不允许点击提交登录")
	}
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("用户手动输密登录后未自动接管选区完成: %+v", st)
	}
}

// Test_QuickLogin_fsm_pc_qq_fast_path 覆盖：本机 PC QQ 在线且列表命中目标账号时免密一键登录。
func Test_QuickLogin_fsm_pc_qq_fast_path(t *testing.T) {
	p := new_fake_quick_login_platform()
	p.pc_qq_running = true
	screen := "credentials"

	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := screen
		p.mu.Unlock()
		switch cur {
		case "credentials":
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏 切换至快速登录", []quick_login_ocr_word{
					{text: "切换至快速登录", rect: quick_login_rect{x: 1090, y: 640, w: 110, h: 24}},
				}, nil
			}
		case "pc_qq_list":
			if region.x > 900 {
				return "快速登录 切换至帐号密码登录 " + test_fake_qq_account, []quick_login_ocr_word{
					{text: test_fake_qq_account, rect: quick_login_rect{x: 1100, y: 460, w: 96, h: 24}},
					{text: "切换至帐号密码登录", rect: quick_login_rect{x: 1090, y: 640, w: 120, h: 24}},
				}, nil
			}
		case "server":
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		switch screen {
		case "credentials":
			if y >= 630 && y <= 670 {
				screen = "pc_qq_list"
			}
		case "pc_qq_list":
			if y >= 450 && y <= 490 {
				screen = "server"
			}
		case "server":
			if x >= 850 && y >= 625 {
				fp.league_running = true
			}
		}
	}

	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(6, p, target, fast_test_timeouts(), nil, nil)
	attach_fake_clock(fsm)
	secret := &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)}
	st := fsm.run(context.Background(), secret)
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("PC QQ 快速登录路径失败: %+v", st)
	}
	if p.password_type_cnt != 0 {
		t.Fatalf("PC QQ 免密命中后不应再输入密码: %d", p.password_type_cnt)
	}
}

// Test_QuickLogin_fsm_timeout_and_cancel 覆盖：窗口/步骤超时降级与用户主动取消。
func Test_QuickLogin_fsm_timeout_and_cancel(t *testing.T) {
	// 1. 窗口等待超时降级（显式收紧窗口等待超时至 80ms 以快速触发）
	p1 := new_fake_quick_login_platform()
	p1.window.found = false
	target, _ := find_quick_login_server("hn10")
	short_timeouts := fast_test_timeouts()
	short_timeouts.launch_window_timeout = 80 * time.Millisecond
	short_timeouts.step_timeout = 150 * time.Millisecond
	fsm1 := new_quick_login_fsm(7, p1, target, short_timeouts, nil, nil)
	attach_fake_clock(fsm1)
	st1 := fsm1.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st1.Stage != ql_stage_degraded_manual || st1.DegradedReason != ql_degrade_window_timeout || len(p1.clicks) != 0 {
		t.Fatalf("窗口超时降级异常: st=%+v clicks=%d", st1, len(p1.clicks))
	}

	// 2. 暂停中用户取消
	p2 := new_fake_quick_login_platform()
	paint_rect_frame(&p2.frame, tcls_roi_white_modal_full.to_client_rect(1280, 800), 255, 255, 255)
	p2.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
		return "手机QQ一键认证", nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	fsm2 := new_quick_login_fsm(8, p2, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_paused_mobile_auth {
			cancel()
		}
	}, nil)
	attach_fake_clock(fsm2)
	st2 := fsm2.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st2.Stage != ql_stage_cancelled || st2.Active || !st2.Finished {
		t.Fatalf("用户取消状态异常: %+v", st2)
	}

	// 3. 认证错误（密码错误）立刻停止，绝不重试
	p3 := new_fake_quick_login_platform()
	p3.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
		return "您输入的帐号或密码不正确", nil, nil
	}
	fsm3 := new_quick_login_fsm(9, p3, target, fast_test_timeouts(), nil, nil)
	attach_fake_clock(fsm3)
	st3 := fsm3.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st3.Stage != ql_stage_failed_auth || st3.DegradedReason != ql_degrade_auth_rejected || p3.password_type_cnt != 0 {
		t.Fatalf("认证错误未立即停止: st=%+v pwd_cnt=%d", st3, p3.password_type_cnt)
	}

	// 4. 服务器列表里找不到目标大区时停在当前步并降级提示，不乱点
	p4 := new_fake_quick_login_platform()
	screen4 := "wheel"
	p4.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
		p4.mu.Lock()
		cur := screen4
		p4.mu.Unlock()
		if cur == "wheel" {
			return "艾欧尼亚 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "艾欧尼亚", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "电信 艾欧尼亚 祖安", []quick_login_ocr_word{
			{text: "艾欧尼亚", rect: quick_login_rect{x: 200, y: 260, w: 90, h: 26}},
		}, nil
	}
	p4.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		if screen4 == "wheel" && x >= 1100 && y >= 690 {
			screen4 = "list"
		}
		fp.mu.Unlock()
	}
	target4, _ := find_quick_login_server("bg2") // 峡谷之巅
	fsm4 := new_quick_login_fsm(10, p4, target4, short_timeouts, nil, nil)
	attach_fake_clock(fsm4)
	st4 := fsm4.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st4.Stage != ql_stage_degraded_manual || st4.DegradedReason != ql_degrade_server_not_found {
		t.Fatalf("大区未找到未正确降级: %+v", st4)
	}

	// 5. OCR 组件不可用时降级提示手动登录，不盲点
	p5 := new_fake_quick_login_platform()
	p5.ocr_ok = false
	fsm5 := new_quick_login_fsm(11, p5, target, fast_test_timeouts(), nil, nil)
	attach_fake_clock(fsm5)
	st5 := fsm5.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st5.Stage != ql_stage_degraded_manual || st5.DegradedReason != ql_degrade_ocr_unavailable || len(p5.clicks) != 0 {
		t.Fatalf("OCR 不可用未安全降级: st=%+v clicks=%d", st5, len(p5.clicks))
	}
}

// Test_QuickLogin_http_api_and_manual_optout_and_privacy 覆盖：HTTP 接口鉴权、脱敏、自己登录不干预与隐私声明一致性。
func Test_QuickLogin_http_api_and_manual_optout_and_privacy(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "test-token"}

	// 1. 选择「自己登录」后调用 /api/quick-login/start 必须被拒绝（不干预）
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/quick-login/config", strings.NewReader(`{"mode":"manual"}`))
	a.handle_quick_login_config(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save manual status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	a.handle_quick_login_start(rec, httptest.NewRequest(http.MethodPost, "/api/quick-login/start", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("自己登录模式下 start 应返回 400，实际 %d", rec.Code)
	}

	// 2. /api/quick-login/start 严禁接收密码等未知字段
	rec = httptest.NewRecorder()
	a.handle_quick_login_start(rec, httptest.NewRequest(http.MethodPost, "/api/quick-login/start", strings.NewReader(`{"password":"leak"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("start 未知字段应返回 400，实际 %d", rec.Code)
	}

	// 3. 保存配置后 GET /api/quick-login/config 只返回脱敏信息，DELETE 彻底清除
	save_body := `{"mode":"auto","account":"` + test_fake_qq_account + `","password":"` + test_fake_qq_password + `","target_server_id":"hn10"}`
	rec = httptest.NewRecorder()
	a.handle_quick_login_config(rec, httptest.NewRequest(http.MethodPost, "/api/quick-login/config", strings.NewReader(save_body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("save auto status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), test_fake_qq_account) || strings.Contains(rec.Body.String(), test_fake_qq_password) {
		t.Fatalf("POST config 响应泄露明文: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	a.handle_quick_login_config(rec, httptest.NewRequest(http.MethodGet, "/api/quick-login/config", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), test_fake_qq_account) || strings.Contains(rec.Body.String(), test_fake_qq_password) {
		t.Fatalf("GET config 异常或泄露明文: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. DELETE 清除凭据
	rec = httptest.NewRecorder()
	a.handle_quick_login_credentials(rec, httptest.NewRequest(http.MethodDelete, "/api/quick-login/credentials", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE credentials status=%d", rec.Code)
	}
	var after_del quick_login_public_config
	if err := json.Unmarshal(rec.Body.Bytes(), &after_del); err != nil || after_del.HasCredential || after_del.Enabled {
		t.Fatalf("清除后响应异常: %+v err=%v", after_del, err)
	}

	// 5. /api/privacy 必须同步声明快捷登录本地 DPAPI 加密与「自己登录」不落盘边界
	rec = httptest.NewRecorder()
	a.handlePrivacy(rec, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	privacy_body := rec.Body.String()
	for _, want := range []string{"quick-login-cred.dat", "DPAPI", "自己登录", "清零内存"} {
		if !strings.Contains(privacy_body, want) {
			t.Fatalf("/api/privacy 缺少快捷登录声明关键词 %q", want)
		}
	}
}

// Test_QuickLogin_fsm_focus_lost_aborts_without_typing_elsewhere 回归测试 #1：
// 1. 置顶失败（focus_tcls_window=false）立即按 focus_lost 中止，绝不输入账号或密码；
// 2. 输密途中失焦（err_quick_login_focus_lost）立即中止并写 focus_lost 诊断，绝不点击进入游戏或重试。
func Test_QuickLogin_fsm_focus_lost_aborts_without_typing_elsewhere(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	cred_ocr := func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		if region.x > 900 {
			return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
				{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
				{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
				{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
			}, nil
		}
		return "", nil, nil
	}

	// 子场景 A：置顶返回 false，零点击零按键直接按 focus_lost 降级
	p1 := new_fake_quick_login_platform()
	p1.ocr_handler = cred_ocr
	p1.on_focus = func(_ *fake_quick_login_platform) bool { return false }
	// 使用互斥锁同步诊断日志切片写入。
	var diags1_mu sync.Mutex
	var diags1 []map[string]any
	fsm1 := new_quick_login_fsm(21, p1, target, fast_test_timeouts(), nil, func(ev map[string]any) {
		diags1_mu.Lock()
		diags1 = append(diags1, ev)
		diags1_mu.Unlock()
	})
	attach_fake_clock(fsm1)
	st1 := fsm1.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st1.Stage != ql_stage_degraded_manual || st1.DegradedReason != ql_degrade_focus_lost {
		t.Fatalf("置顶失败未按 focus_lost 降级: %+v", st1)
	}
	if len(p1.clicks) != 0 || p1.account_type_cnt != 0 || p1.password_type_cnt != 0 {
		t.Fatalf("失焦时绝不应发任何键鼠: clicks=%d acct=%d pwd=%d", len(p1.clicks), p1.account_type_cnt, p1.password_type_cnt)
	}

	// 子场景 B：密码输入过程中窗口持续失焦，暂停超时后按 focus_lost 降级且绝不点击登录按钮、不误判为 password_input_blocked
	p2 := new_fake_quick_login_platform()
	var p2_lost atomic.Bool
	p2.on_focus_inspect = func(_ *fake_quick_login_platform) (bool, bool, string) {
		if p2_lost.Load() {
			return false, false, "other.exe"
		}
		return true, false, ""
	}
	p2.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		if region.x > 900 && region.h <= 60 {
			if region.y >= 360 {
				return "", nil, nil
			}
			p2.mu.Lock()
			acct := p2.typed_account
			p2.mu.Unlock()
			return acct, nil, nil
		}
		return cred_ocr(region)
	}
	p2.on_type = func(_ context.Context, _ *fake_quick_login_platform, _ []byte, is_secret bool) error {
		if is_secret {
			p2_lost.Store(true)
			return err_quick_login_focus_lost
		}
		return nil
	}
	// 使用互斥锁同步诊断日志切片写入。
	var diags2_mu sync.Mutex
	var diags2 []map[string]any
	fsm2 := new_quick_login_fsm(22, p2, target, fast_test_timeouts(), nil, func(ev map[string]any) {
		diags2_mu.Lock()
		diags2 = append(diags2, ev)
		diags2_mu.Unlock()
	})
	attach_fake_clock(fsm2)
	st2 := fsm2.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if st2.Stage != ql_stage_degraded_manual || st2.DegradedReason != ql_degrade_focus_lost {
		t.Fatalf("输密途中失焦未按 focus_lost 降级: %+v", st2)
	}
	if p2.password_type_cnt > 3 {
		t.Fatalf("输密途中持续失焦应在有限重试后中止，password_type_cnt=%d", p2.password_type_cnt)
	}
	diags2_mu.Lock()
	raw_diag, _ := json.Marshal(diags2)
	diags2_mu.Unlock()
	if !strings.Contains(string(raw_diag), `"degraded_reason":"focus_lost"`) {
		t.Fatalf("诊断未记录 focus_lost: %s", raw_diag)
	}
}

// Test_QuickLogin_ocr_init_panic_does_not_deadlock 回归测试 #2a：
// OCR 初始化协程发生 panic 时，defer close(init_done) 必须立即解除等待返回 false，绝不永久死锁。
func Test_QuickLogin_ocr_init_panic_does_not_deadlock(t *testing.T) {
	done := make(chan bool, 1)
	go func() {
		defer recoverPanic("test.ocr_init_wait")
		ok := start_quick_login_init_worker("test.quick_login_ocr_panic", func(_ func(bool)) {
			panic("simulated winrt init panic")
		})
		done <- ok
	}()
	ok := wait_channel_signal(t, done, "OCR 初始化 panic 后 init_done 解除阻塞")
	if ok {
		t.Fatal("初始化 panic 时应返回 available=false")
	}
}

// Test_QuickLogin_controller_run_panic_releases_busy_and_clears_state 回归测试 #2b：
// fsm.run 发生 panic 后，defer 必须回写失败终态、清空 active_fsm、释放平台并解除 busy 锁，允许后续重新启动。
func Test_QuickLogin_controller_run_panic_releases_busy_and_clears_state(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "test-token"}
	ctrl := a.ensure_quick_login()
	ctrl.timeouts = fast_test_timeouts()
	if _, err := ctrl.store.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	}); err != nil {
		t.Fatal(err)
	}

	first_plat := new_fake_quick_login_platform()
	first_plat.on_probe = func(_ *fake_quick_login_platform) quick_login_window_info {
		panic("simulated fsm run panic")
	}
	second_plat := new_fake_quick_login_platform()
	second_plat.league_running = true

	var call_mu sync.Mutex
	calls := 0
	ctrl.platform_factory = func(_ *app) quick_login_platform {
		call_mu.Lock()
		calls++
		cur := calls
		call_mu.Unlock()
		if cur == 1 {
			return first_plat
		}
		return second_plat
	}
	defer_done := make(chan uint64, 4)
	ctrl.on_run_defer_done = func(run_id uint64) {
		defer_done <- run_id
	}

	if _, err := ctrl.start(a); err != nil {
		t.Fatalf("第一次 start 失败: %v", err)
	}
	// 通过事件通道精确等待第一次运行 panic 被 defer 清理并落入终态，避免依赖墙钟轮询。
	if finished_id := wait_channel_signal(t, defer_done, "Run 1 panic defer 收尾"); finished_id != 1 {
		t.Fatalf("期望 Run 1 收尾，实际 run_id=%d", finished_id)
	}
	after_panic := ctrl.current_status()
	if after_panic.Active || !after_panic.Finished || after_panic.Stage != ql_stage_failed {
		t.Fatalf("panic 后终态异常: %+v", after_panic)
	}
	first_plat.mu.Lock()
	first_closes := first_plat.close_calls
	first_plat.mu.Unlock()
	if first_closes != 1 {
		t.Fatalf("panic 后未释放平台资源: close_calls=%d", first_closes)
	}

	// 验证不再卡死 busy，第二次 start 能顺利启动并进入 done
	if _, err := ctrl.start(a); err != nil {
		t.Fatalf("panic 后再次 start 仍被 busy 阻塞: %v", err)
	}
	if finished_id := wait_channel_signal(t, defer_done, "Run 2 恢复运行收尾"); finished_id != 2 {
		t.Fatalf("期望 Run 2 收尾，实际 run_id=%d", finished_id)
	}
	st := ctrl.current_status()
	if st.Active || !st.Finished || !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("第二次恢复运行结果异常: %+v", st)
	}
}

// Test_QuickLogin_fsm_server_phase_window_closed_exits_immediately 回归测试 #3（T12 E 更新）：
// 大区选择阶段若登录器窗口关闭，应转入等待游戏客户端（wait_league_after_confirm），
// 客户端未启动则在 league_wait_timeout 后提示 league_timeout，不再误报 window_closed。
func Test_QuickLogin_fsm_server_phase_window_closed_exits_immediately(t *testing.T) {
	p := new_fake_quick_login_platform()
	screen := "wheel"
	p.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := screen
		p.mu.Unlock()
		if cur == "wheel" {
			return "艾欧尼亚 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "艾欧尼亚", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "电信 艾欧尼亚", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		if screen == "wheel" && x >= 1100 && y >= 690 {
			screen = "list"
			// 点开服务器列表后模拟登录器窗口关闭
			fp.window.found = false
		}
		fp.mu.Unlock()
	}

	to := fast_test_timeouts()
	to.league_wait_timeout = 500 * time.Millisecond
	target, _ := find_quick_login_server("hn10")
	var saw_waiting_league atomic.Bool
	fsm := new_quick_login_fsm(23, p, target, to, func(st quick_login_status) {
		if st.Stage == ql_stage_waiting_league {
			saw_waiting_league.Store(true)
		}
	}, nil)
	attach_fake_clock(fsm)
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if !saw_waiting_league.Load() {
		t.Fatal("大区阶段关窗未转入 waiting_league")
	}
	if st.Stage != ql_stage_degraded_manual || st.DegradedReason != ql_degrade_league_timeout {
		t.Fatalf("大区阶段关窗等待超时应报 league_timeout: %+v", st)
	}
}

// Test_QuickLogin_newLocalUIMux_requires_token_401 建议测试 #6a：
// 经真实 newLocalUIMux 访问全部 7 个快捷登录接口，无本地令牌必须全部返回 401，带合法令牌放行。
func Test_QuickLogin_newLocalUIMux_requires_token_401(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "unit-secret-token"}
	mux := a.newLocalUIMux(embedded)

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/quick-login/config", ""},
		{http.MethodPost, "/api/quick-login/config", `{"mode":"manual"}`},
		{http.MethodGet, "/api/quick-login/credentials", ""},
		{http.MethodDelete, "/api/quick-login/credentials", ""},
		{http.MethodPost, "/api/quick-login/start", `{}`},
		{http.MethodPost, "/api/quick-login/cancel", ""},
		{http.MethodGet, "/api/quick-login/status", ""},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("无 token 访问 %s %s 返回 %d，期望 401", rt.method, rt.path, rec.Code)
		}
	}

	// 带合法 X-Local-Token 正常返回 200
	for _, path := range []string{"/api/quick-login/config", "/api/quick-login/status"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Local-Token", "unit-secret-token")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("带 token 访问 GET %s 返回 %d，期望 200", path, rec.Code)
		}
	}
}

// Test_QuickLogin_concurrent_start_and_cancel_reentrancy 建议测试 #6b：
// 平台初始化阻塞期间不持有 c.mu（current_status/cancel_active 不死锁），并发 start 仅放行一次，取消后可再次启动。
func Test_QuickLogin_concurrent_start_and_cancel_reentrancy(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "test-token"}
	ctrl := a.ensure_quick_login()
	ctrl.timeouts = fast_test_timeouts()
	if _, err := ctrl.store.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	}); err != nil {
		t.Fatal(err)
	}

	entered_factory := make(chan struct{})
	release_factory := make(chan struct{})
	defer_done := make(chan uint64, 4)
	ctrl.on_run_defer_done = func(run_id uint64) {
		defer_done <- run_id
	}
	var factory_once sync.Once
	ctrl.platform_factory = func(_ *app) quick_login_platform {
		factory_once.Do(func() { close(entered_factory) })
		<-release_factory
		p := new_fake_quick_login_platform()
		// 停留在白卡等待，便于验证取消
		paint_rect_frame(&p.frame, tcls_roi_white_modal_full.to_client_rect(1280, 800), 255, 255, 255)
		p.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
			return "手机QQ一键认证", nil, nil
		}
		return p
	}

	const workers = 6
	err_ch := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer recoverPanic("test.concurrent_start")
			_, err := ctrl.start(a)
			err_ch <- err
		}()
	}

	// 等首个请求进入平台工厂，此时 c.mu 必须已释放：current_status() 必须立刻返回不阻塞
	wait_channel_signal(t, entered_factory, "首个请求进入平台工厂")
	status_done := make(chan struct{})
	go func() {
		defer recoverPanic("test.status_probe")
		_ = ctrl.current_status()
		close(status_done)
	}()
	wait_channel_signal(t, status_done, "平台初始化期间 current_status 不阻塞")

	// 放行工厂并收齐并发结果
	close(release_factory)
	started_ok := 0
	busy_count := 0
	for i := 0; i < workers; i++ {
		err := <-err_ch
		if err == nil {
			started_ok++
		} else if err == err_quick_login_busy {
			busy_count++
		} else {
			t.Fatalf("并发 start 返回意外错误: %v", err)
		}
	}
	if started_ok != 1 || busy_count != workers-1 {
		t.Fatalf("并发重入结果异常: started_ok=%d busy=%d", started_ok, busy_count)
	}

	// 取消后事件驱动等待首轮协程完全收尾，再验证允许重新启动并完成
	_ = ctrl.cancel_active()
	wait_channel_signal(t, defer_done, "取消后首轮运行 defer 收尾")
	ctrl.platform_factory = func(_ *app) quick_login_platform {
		p := new_fake_quick_login_platform()
		p.league_running = true
		return p
	}
	if _, err := ctrl.start(a); err != nil {
		t.Fatalf("取消后再次 start 失败: %v", err)
	}
	wait_channel_signal(t, defer_done, "重开后第二轮运行 defer 收尾")
	if st := ctrl.current_status(); !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("取消后重启终态异常: %+v", st)
	}
}

// Test_QuickLogin_starting_reservation_status_and_old_defer_isolation 返工 2 回归测试 #1：
// 1. 预占 c.starting 期间立即清理非活跃旧 active_fsm 并写入 launching/Active:true 快照，并发 start()/current_status() 绝不返回旧终态；
// 2. 旧 fsm 的 defer 晚到时绝不覆盖新状态，也绝不误清属于新 run_id 的 active_cancel；
// 3. 预占后在交接前失败（如切换手动/读密失败），defer 必须回滚恢复旧快照并释放 starting 槽位。
func Test_QuickLogin_starting_reservation_status_and_old_defer_isolation(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "test-token"}
	ctrl := a.ensure_quick_login()
	ctrl.timeouts = fast_test_timeouts()
	if _, err := ctrl.store.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1：迅速进入 done 终态，但在 defer 的 platform.close() 处挂起，复现「旧 fsm 已非活跃但 defer 尚未拿锁清理」窗口。
	run1_in_defer := make(chan struct{})
	release_run1_defer := make(chan struct{})
	run1_defer_done := make(chan uint64, 2)
	ctrl.on_run_defer_done = func(run_id uint64) {
		run1_defer_done <- run_id
	}
	plat1 := new_fake_quick_login_platform()
	plat1.league_running = true
	plat1.on_close = func(_ *fake_quick_login_platform) {
		close(run1_in_defer)
		<-release_run1_defer
	}

	// Run 2：在 platform_factory 阻塞，保持 c.starting=true 预占窗口。
	run2_in_factory := make(chan struct{})
	release_run2_factory := make(chan struct{})
	var factory_calls int32
	ctrl.platform_factory = func(_ *app) quick_login_platform {
		if atomic.AddInt32(&factory_calls, 1) == 1 {
			return plat1
		}
		close(run2_in_factory)
		<-release_run2_factory
		p := new_fake_quick_login_platform()
		p.league_running = true
		return p
	}

	if _, err := ctrl.start(a); err != nil {
		t.Fatalf("Run 1 start 失败: %v", err)
	}
	wait_channel_signal(t, run1_in_defer, "Run 1 进入 defer")

	// 启动 Run 2，等待其进入 platform_factory 预占区间
	run2_done := make(chan error, 1)
	go func() {
		defer recoverPanic("test.rework2_run2")
		_, err := ctrl.start(a)
		run2_done <- err
	}()
	wait_channel_signal(t, run2_in_factory, "Run 2 进入 platform_factory")

	// 断言 A：预占期间 current_status 与并发 start(Run 3) 均返回 Run 2 的 launching/Active:true，而非 Run 1 的 done 终态。
	cur := ctrl.current_status()
	if !cur.Active || cur.Stage != ql_stage_launching || cur.RunID != 2 {
		t.Fatalf("预占期间 current_status 误读旧终态: %+v", cur)
	}
	busy_st, busy_err := ctrl.start(a)
	if !errors.Is(busy_err, err_quick_login_busy) {
		t.Fatalf("并发 Run 3 期望 err_quick_login_busy，实际 %v", busy_err)
	}
	if !busy_st.Active || busy_st.Stage != ql_stage_launching || busy_st.RunID != 2 {
		t.Fatalf("并发 Run 3 返回了旧终态而非新 launching 快照: %+v", busy_st)
	}

	// 断言 B：放行旧 Run 1 的 defer 并精确等待其执行完毕，确认既不篡改 Run 2 状态也不误清 Run 2 的 active_cancel。
	close(release_run1_defer)
	if finished_id := wait_channel_signal(t, run1_defer_done, "旧 Run 1 defer 执行完毕"); finished_id != 1 {
		t.Fatalf("期望旧 Run 1 defer 结束，实际 run_id=%d", finished_id)
	}
	ctrl.mu.Lock()
	cancel_owner := ctrl.active_cancel_run_id
	has_cancel := ctrl.active_cancel != nil
	snap_after_old_defer := ctrl.last_status
	ctrl.mu.Unlock()
	if !has_cancel || cancel_owner != 2 {
		t.Fatalf("旧 fsm defer 误清了新 run 的 active_cancel: has_cancel=%v owner=%d", has_cancel, cancel_owner)
	}
	if !snap_after_old_defer.Active || snap_after_old_defer.Stage != ql_stage_launching || snap_after_old_defer.RunID != 2 {
		t.Fatalf("旧 fsm defer 污染了新 run 快照: %+v", snap_after_old_defer)
	}

	// 取消 Run 2 并放行工厂，确认 cancel 仍有效且 Run 2 干净落入 cancelled 终态
	_ = ctrl.cancel_active()
	close(release_run2_factory)
	if err := wait_channel_signal(t, run2_done, "Run 2 取消退出"); err != nil {
		t.Fatalf("Run 2 取消收尾异常: %v", err)
	}
	prev_terminal := ctrl.current_status()
	if prev_terminal.Active || prev_terminal.Stage != ql_stage_cancelled {
		t.Fatalf("Run 2 取消后终态异常: %+v", prev_terminal)
	}

	// 断言 C：切为 manual 导致 load_secret_for_run 失败时，失败 defer 必须回滚恢复 prev_status 且释放 starting
	if _, err := ctrl.store.save_config(quick_login_save_request{Mode: quick_login_mode_manual}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.start(a); err == nil {
		t.Fatal("manual 模式下 start 应当返回错误")
	}
	restored := ctrl.current_status()
	if restored != prev_terminal {
		t.Fatalf("预占失败未还原旧状态快照: got=%+v want=%+v", restored, prev_terminal)
	}
}

// Test_QuickLogin_handoff_cancelled_does_not_spawn_goroutine 返工 2 回归测试 #2：
// 若取消信号恰好在交接拿锁窗口内到达，start() 拿到 c.mu 后补查 run_ctx.Err() 必须立刻退出，绝不拉起后台协程。
func Test_QuickLogin_handoff_cancelled_does_not_spawn_goroutine(t *testing.T) {
	store := &localStore{root: t.TempDir()}
	a := &app{storage: store, token: "test-token"}
	ctrl := a.ensure_quick_login()
	ctrl.timeouts = fast_test_timeouts()
	if _, err := ctrl.store.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	}); err != nil {
		t.Fatal(err)
	}

	var fsm_ran int32
	var defer_ran int32
	plat := new_fake_quick_login_platform()
	plat.on_launch = func(_ *fake_quick_login_platform) { atomic.AddInt32(&fsm_ran, 1) }
	plat.on_probe = func(fp *fake_quick_login_platform) quick_login_window_info {
		atomic.AddInt32(&fsm_ran, 1)
		return fp.window
	}
	ctrl.platform_factory = func(_ *app) quick_login_platform {
		return plat
	}
	// 通过交接拿锁前钩子确定性触发取消，无需 sleep/抢锁竞态，在任意 CPU 核数下都精准命中交接锁内补查 run_ctx.Err() 分支。
	// 使用原子布尔记录钩子命中状态，避免回调裸写捕获变量。
	var hook_hit atomic.Bool
	ctrl.on_before_handoff_lock = func() {
		hook_hit.Store(true)
		_ = ctrl.cancel_active()
	}
	ctrl.on_run_defer_done = func(_ uint64) {
		atomic.AddInt32(&defer_ran, 1)
	}

	st, err := ctrl.start(a)
	if err != nil {
		t.Fatalf("交接取消路径不应返回 error: %v", err)
	}
	if !hook_hit.Load() {
		t.Fatal("未命中交接拿锁前钩子")
	}
	if st.Stage != ql_stage_cancelled || st.Active || !st.Finished {
		t.Fatalf("交接取消后状态异常: %+v", st)
	}
	runtime.Gosched()
	if atomic.LoadInt32(&fsm_ran) != 0 || atomic.LoadInt32(&defer_ran) != 0 {
		t.Fatalf("已取消任务仍在交接后拉起了后台协程，fsm_ran=%d defer_ran=%d", atomic.LoadInt32(&fsm_ran), atomic.LoadInt32(&defer_ran))
	}
	plat.mu.Lock()
	closed := plat.close_calls
	plat.mu.Unlock()
	if closed != 1 {
		t.Fatalf("交接取消后未释放平台资源: close_calls=%d", closed)
	}
	if cur := ctrl.current_status(); cur.Active || cur.Stage != ql_stage_cancelled {
		t.Fatalf("交接取消后控制器状态未收敛为 cancelled: %+v", cur)
	}
}

// Test_QuickLogin_scancode_blocked_aborts_without_unicode_repeat 返工 2 回归测试 #4：
// 1. dispatch_ascii_or_unicode_rune 仅在无法映射扫描码时回退 Unicode；遇到 SendInput 被阻断时绝不回退 Unicode 重复输入；
// 2. 状态机在密码输入遇到 err_quick_login_send_input_blocked 时直接降级为 password_input_blocked，不重试。
func Test_QuickLogin_scancode_blocked_aborts_without_unicode_repeat(t *testing.T) {
	// 1. 无法映射扫描码（尚未发出任何按键）：允许回退 Unicode
	// 使用原子计数统计 Unicode 回退回调调用次数。
	var unicode_calls atomic.Int32
	if err := dispatch_ascii_or_unicode_rune(
		'A',
		func(_ rune) error { return err_quick_login_scancode_unmapped },
		func(_ rune) error { unicode_calls.Add(1); return nil },
	); err != nil || unicode_calls.Load() != 1 {
		t.Fatalf("无法映射扫描码时应回退 Unicode 一次: err=%v unicode_calls=%d", err, unicode_calls.Load())
	}

	// 2. SendInput 被阻断（可能已发出部分按键）：绝不回退 Unicode 重复输入，原样返回阻断错误
	unicode_calls.Store(0)
	err := dispatch_ascii_or_unicode_rune(
		'A',
		func(_ rune) error { return err_quick_login_send_input_blocked },
		func(_ rune) error { unicode_calls.Add(1); return nil },
	)
	if !errors.Is(err, err_quick_login_send_input_blocked) || unicode_calls.Load() != 0 {
		t.Fatalf("SendInput 阻断时严禁回退 Unicode: err=%v unicode_calls=%d", err, unicode_calls.Load())
	}

	// 3. 状态机端到端：全部密码输入方式均返回 err_quick_login_send_input_blocked 时降级为 password_input_blocked 且不提交登录
	// 显式标注平台指针类型，便于静态捕获审计识别 p.mu 互斥锁同步。
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	screen := "credentials"
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		p.mu.Lock()
		cur := screen
		acct := p.typed_account
		p.mu.Unlock()
		if cur == "credentials" && region.x > 900 && region.h <= 60 {
			if region.y >= 360 {
				return "", nil, nil
			}
			return acct, nil, nil
		}
		if cur == "credentials" && region.x > 900 {
			return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
				{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
				{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
				{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
			}, nil
		}
		if cur == "server" {
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, _ *fake_quick_login_platform, _ []byte, is_secret bool) error {
		if is_secret {
			return err_quick_login_send_input_blocked
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if screen == "server" && x >= 850 && y >= 625 {
			fp.league_running = true
		}
	}

	// 使用原子变量同步回调中的阻断标志与等待计数。
	var saw_blocked atomic.Bool
	var blocked_ticks atomic.Int32
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(24, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_paused_manual_pwd && st.DegradedReason == ql_degrade_password_blocked {
			saw_blocked.Store(true)
		}
	}, nil)
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		if !saw_blocked.Load() {
			return
		}
		if blocked_ticks.Add(1) == 2 {
			p.mu.Lock()
			screen = "server"
			p.mu.Unlock()
		}
	}
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if !saw_blocked.Load() || p.password_type_cnt != len(default_quick_login_input_methods) {
		t.Fatalf("SendInput 阻断未在耗尽全部方式后降级为 password_input_blocked: saw_blocked=%v pwd_cnt=%d", saw_blocked.Load(), p.password_type_cnt)
	}
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("手动完成登录后未自动完成选区: %+v", st)
	}
}

// Test_QuickLogin_credentials_reveal_for_settings_dialog 覆盖设置弹窗预填接口：
// 需令牌、返回明文账号密码字段、Cache-Control: no-store、无凭据时 has_credential=false，且本地诊断文件不含明文。
func Test_QuickLogin_credentials_reveal_for_settings_dialog(t *testing.T) {
	root := t.TempDir()
	store := &localStore{root: root}
	a := &app{storage: store, token: "unit-secret-token"}
	mux := a.newLocalUIMux(embedded)

	get := func(with_token bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/quick-login/credentials", nil)
		if with_token {
			req.Header.Set("X-Local-Token", "unit-secret-token")
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := get(false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 读取凭据返回 %d，期望 401", rec.Code)
	}

	rec := get(true)
	if rec.Code != http.StatusOK {
		t.Fatalf("无凭据时读取返回 %d body=%s", rec.Code, rec.Body.String())
	}
	var empty quick_login_credentials_view
	if err := json.Unmarshal(rec.Body.Bytes(), &empty); err != nil || empty.HasCredential || empty.Account != "" || empty.Password != "" {
		t.Fatalf("无凭据时响应异常: %+v err=%v", empty, err)
	}

	if _, err := a.ensure_quick_login().store.save_config(quick_login_save_request{
		Mode:           quick_login_mode_auto,
		Account:        test_fake_qq_account,
		Password:       test_fake_qq_password,
		TargetServerID: "hn10",
	}); err != nil {
		t.Fatal(err)
	}

	rec = get(true)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取凭据返回 %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q，期望 no-store", got)
	}
	var fields map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 || fields["has_credential"] != true || fields["account"] != test_fake_qq_account || fields["password"] != test_fake_qq_password {
		t.Fatalf("凭据响应字段异常: %v", fields)
	}

	// 诊断与本地其他文件（加密凭据文件除外）不得出现明文账号或密码。
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walk_err error) error {
		if walk_err != nil || d.IsDir() || d.Name() == quick_login_cred_file {
			return walk_err
		}
		raw, read_err := os.ReadFile(path)
		if read_err != nil {
			return read_err
		}
		if strings.Contains(string(raw), test_fake_qq_account) || strings.Contains(string(raw), test_fake_qq_password) {
			t.Fatalf("本地文件 %s 泄露明文凭据", d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Test_QuickLogin_t12_focus_recovery_and_mid_type_restart 覆盖 T12 A：
// 1. 首次失焦（含前台句柄为 0 切换中）后恢复稳定前台 → 继续完成，诊断记录尝试次数与抢占者进程文件名；
// 2. 打字途中失焦 → 立即停手、重新取得焦点后从清空该框开始重来并成功完成。
func Test_QuickLogin_t12_focus_recovery_and_mid_type_restart(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	var screen_mu sync.Mutex
	screen := "home"
	var inspect_calls atomic.Int32
	var pwd_focus_lost_once atomic.Bool

	p.on_focus_inspect = func(_ *fake_quick_login_platform) (bool, bool, string) {
		n := inspect_calls.Add(1)
		switch n {
		case 1:
			// 首次检测到被其他进程抢占（仅记进程文件名）
			return false, false, "explorer.exe"
		case 2:
			// 句柄为 0 视为窗口切换中继续等待
			return false, true, ""
		default:
			return true, false, ""
		}
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		switch cur {
		case "home":
			if region.x > 900 {
				return "QQ登录 微信登录", []quick_login_ocr_word{
					{text: "QQ登录", rect: quick_login_rect{x: 1110, y: 320, w: 68, h: 24}},
					{text: "微信登录", rect: quick_login_rect{x: 1110, y: 400, w: 70, h: 24}},
				}, nil
			}
		case "credentials":
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				p.mu.Lock()
				acct := p.typed_account
				p.mu.Unlock()
				return acct, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		case "server":
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			if pwd_focus_lost_once.CompareAndSwap(false, true) {
				// 首次输密码途中失焦：必须停手、重取焦点、清空该框并重来
				return err_quick_login_focus_lost
			}
			fp.mu.Lock()
			paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		switch cur {
		case "home":
			if x > 1050 && y >= 300 && y <= 360 {
				screen_mu.Lock()
				screen = "credentials"
				screen_mu.Unlock()
			}
		case "credentials":
			if x > 1050 && y >= 570 && y <= 630 {
				screen_mu.Lock()
				screen = "server"
				screen_mu.Unlock()
			}
		case "server":
			if x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}
	}

	var diag_mu sync.Mutex
	var diags []map[string]any
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(301, p, target, fast_test_timeouts(), nil, func(ev map[string]any) {
		diag_mu.Lock()
		diags = append(diags, ev)
		diag_mu.Unlock()
	})
	attach_fake_clock(fsm)
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("失焦恢复与打字中途重来未成功: %+v", st)
	}
	if p.password_type_cnt != 2 {
		t.Fatalf("打字中途失焦应清空重来一次，password_type_cnt=%d", p.password_type_cnt)
	}
	if p.clear_calls < 3 {
		t.Fatalf("打字中途失焦后未重新清空输入框，clear_calls=%d", p.clear_calls)
	}
	diag_mu.Lock()
	raw_diag, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if !strings.Contains(string(raw_diag), `"focus_preemptor":"explorer.exe"`) {
		t.Fatalf("焦点恢复诊断未记录抢占者进程文件名: %s", raw_diag)
	}
}

// Test_QuickLogin_t12_input_method_fallback_and_dot_mismatch 覆盖 T12 C：
// 1. 方式①(scancode)无效、方式②(vk_scancode)有效 → 密码框优先用方式②并完成；
// 2. 密码圆点数与密码长度不符 → 清空换下一种方式，直到圆点数一致才提交；
// 3. 诊断只含方式名、成功/失败、dots_match 布尔值，绝不含账号、密码或长度。
func Test_QuickLogin_t12_input_method_fallback_and_dot_mismatch(t *testing.T) {
	t.Run("method1_fail_method2_succeeds", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		var screen_mu sync.Mutex
		screen := "credentials"
		var pwd_methods_mu sync.Mutex
		var pwd_methods []quick_login_input_method

		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" {
				if region.x > 900 && region.h <= 60 {
					if region.y >= 360 {
						return "", nil, nil
					}
					p.mu.Lock()
					acct := p.typed_account
					p.mu.Unlock()
					return acct, nil, nil
				}
				if region.x > 900 {
					return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
						{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
						{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
						{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
					}, nil
				}
			}
			if cur == "server" {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
					{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_type_method = func(_ context.Context, fp *fake_quick_login_platform, method quick_login_input_method, text []byte, is_secret bool) error {
			if is_secret {
				pwd_methods_mu.Lock()
				pwd_methods = append(pwd_methods, method)
				pwd_methods_mu.Unlock()
			}
			// 方式①(scancode)被静默丢弃；方式②(vk_scancode)真实生效
			if method == ql_input_method_scancode {
				if !is_secret {
					return errors.New("scancode dropped")
				}
				return nil
			}
			if is_secret && method == ql_input_method_vk_scancode {
				fp.mu.Lock()
				paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
				fp.mu.Unlock()
			}
			return nil
		}
		p.on_click = func(fp *fake_quick_login_platform, x, y int) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" && x > 1050 && y >= 570 {
				screen_mu.Lock()
				screen = "server"
				screen_mu.Unlock()
			} else if cur == "server" && x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}

		target, _ := find_quick_login_server("hn10")
		fsm := new_quick_login_fsm(302, p, target, fast_test_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("方式①无效②有效未完成: %+v", st)
		}
		pwd_methods_mu.Lock()
		first_pwd := ""
		if len(pwd_methods) > 0 {
			first_pwd = string(pwd_methods[0])
		}
		pwd_methods_mu.Unlock()
		if first_pwd != string(ql_input_method_vk_scancode) {
			t.Fatalf("账号框验证有效的方式②应被密码框优先采用，实际首个密码方式=%q", first_pwd)
		}
	})

	t.Run("dot_count_mismatch_clears_and_switches_method", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		var screen_mu sync.Mutex
		screen := "credentials"
		pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}

		p.on_clear = func(fp *fake_quick_login_platform) error {
			fp.mu.Lock()
			// 模拟清空密码框（恢复暗底）
			paint_rect_frame(&fp.frame, pwd_box, 24, 20, 16)
			fp.mu.Unlock()
			return nil
		}
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" {
				if region.x > 900 && region.h <= 60 {
					if region.y >= 360 {
						return "", nil, nil
					}
					return test_fake_qq_account, nil, nil
				}
				if region.x > 900 {
					return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
						{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
						{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
						{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
					}, nil
				}
			}
			if cur == "server" {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
					{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_type_method = func(_ context.Context, fp *fake_quick_login_platform, method quick_login_input_method, text []byte, is_secret bool) error {
			if !is_secret {
				return nil
			}
			fp.mu.Lock()
			defer fp.mu.Unlock()
			if method == ql_input_method_scancode {
				// 方式①漏字符：只画出 5 个圆点，与密码长度不符
				paint_password_dots(&fp.frame, pwd_box, 5)
				return nil
			}
			if method == ql_input_method_vk_scancode {
				// 方式②完整输入：圆点数与密码长度一致
				paint_password_dots(&fp.frame, pwd_box, len(text))
				return nil
			}
			return nil
		}
		p.on_click = func(fp *fake_quick_login_platform, x, y int) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" && x > 1050 && y >= 570 {
				screen_mu.Lock()
				screen = "server"
				screen_mu.Unlock()
			} else if cur == "server" && x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}

		var diag_mu sync.Mutex
		var diags []map[string]any
		target, _ := find_quick_login_server("hn10")
		fsm := new_quick_login_fsm(303, p, target, fast_test_timeouts(), nil, func(ev map[string]any) {
			diag_mu.Lock()
			diags = append(diags, ev)
			diag_mu.Unlock()
		})
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("ShortPwd12!")})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("圆点数不符换法未完成: %+v", st)
		}
		if p.account_type_cnt != 0 {
			t.Fatalf("账号已一致应跳过填写，account_type_cnt=%d", p.account_type_cnt)
		}
		if p.password_type_cnt != 2 {
			t.Fatalf("圆点数不符应清空换方式②，password_type_cnt=%d", p.password_type_cnt)
		}
		diag_mu.Lock()
		raw_diag, _ := json.Marshal(diags)
		diag_mu.Unlock()
		diag_str := string(raw_diag)
		if !strings.Contains(diag_str, `"skipped":true`) || !strings.Contains(diag_str, `"dots_match":false`) || !strings.Contains(diag_str, `"dots_match":true`) {
			t.Fatalf("诊断缺少跳过账号或圆点核对布尔字段: %s", diag_str)
		}
		if strings.Contains(diag_str, "ShortPwd12!") || strings.Contains(diag_str, test_fake_qq_account) {
			t.Fatalf("诊断泄露账号或密码: %s", diag_str)
		}
	})
}

// Test_QuickLogin_t12_single_submit_and_auth_error_no_retry 覆盖 T12 C：
// 登录只提交一次，认证失败立即进入 failed_auth 绝不重试。
func Test_QuickLogin_t12_single_submit_and_auth_error_no_retry(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	var screen_mu sync.Mutex
	screen := "credentials"
	var submit_clicks atomic.Int32

	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		if cur == "credentials" {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		}
		if cur == "auth_error" {
			return "账号或密码不正确", nil, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(_ *fake_quick_login_platform, x, y int) {
		if x > 1050 && y >= 570 {
			submit_clicks.Add(1)
			screen_mu.Lock()
			screen = "auth_error"
			screen_mu.Unlock()
		}
	}

	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(304, p, target, fast_test_timeouts(), nil, nil)
	attach_fake_clock(fsm)
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("WrongPwd!1")})
	if st.Stage != ql_stage_failed_auth || st.DegradedReason != ql_degrade_auth_rejected {
		t.Fatalf("认证失败应立即中止为 failed_auth: %+v", st)
	}
	if submit_clicks.Load() != 1 || p.password_type_cnt != 1 {
		t.Fatalf("登录应仅提交一次且认证失败绝不重试: submit=%d pwd=%d", submit_clicks.Load(), p.password_type_cnt)
	}
}

// Test_QuickLogin_t12_server_name_unreadable_opens_list_in_1200ms 覆盖 T12 D：
// 进入大区页后约 1.2 秒读不出艺术字大区名 → 立刻打开「服务器列表」（不再等 5 秒），绝不盲点确认选择。
func Test_QuickLogin_t12_server_name_unreadable_opens_list_in_1200ms(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	var screen_mu sync.Mutex
	screen := "wheel"
	var confirm_clicked_on_wheel atomic.Bool

	p.ocr_handler = func(_ quick_login_rect) (string, []quick_login_ocr_word, error) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		switch cur {
		case "wheel":
			// 仅返回「确认选择」「服务器列表」，故意读不出艺术字大区名
			return "确认选择 服务器列表", []quick_login_ocr_word{
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				{text: "服务器列表", rect: quick_login_rect{x: 1120, y: 705, w: 96, h: 26}},
			}, nil
		case "list":
			return "电信 黑色玫瑰", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 320, y: 260, w: 110, h: 26}},
			}, nil
		case "confirm":
			return "确认选择", []quick_login_ocr_word{
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		switch cur {
		case "wheel":
			if x >= 850 && x <= 970 && y >= 625 && y <= 675 {
				confirm_clicked_on_wheel.Store(true)
			}
			if x >= 1100 && y >= 690 {
				screen_mu.Lock()
				screen = "list"
				screen_mu.Unlock()
			}
		case "list":
			if x >= 300 && x <= 450 && y >= 240 && y <= 300 {
				screen_mu.Lock()
				screen = "confirm"
				screen_mu.Unlock()
			}
		case "confirm":
			if x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}
	}

	to := fast_test_timeouts()
	to.step_timeout = 10 * time.Second
	to.server_name_read_timeout = 1200 * time.Millisecond
	target, _ := find_quick_login_server("hn10")
	var opened_list_at_ms atomic.Int64
	fsm := new_quick_login_fsm(305, p, target, to, func(st quick_login_status) {
		if st.Stage == ql_stage_opening_server_list {
			opened_list_at_ms.Store(st.ElapsedMs)
		}
	}, nil)
	attach_fake_clock(fsm)
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte(test_fake_qq_password)})
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("大区名读不出快速进列表失败: %+v", st)
	}
	if confirm_clicked_on_wheel.Load() {
		t.Fatal("未确认是目标大区前绝不允许盲点确认选择")
	}
	ms := opened_list_at_ms.Load()
	if ms < 1200 || ms >= 2000 {
		t.Fatalf("大区名读不出应在约 1200ms 进入服务器列表（不应等 5s），实际=%dms", ms)
	}
}

// Test_QuickLogin_t12_window_close_post_submit_vs_early 覆盖 T12 E：
// 1. 提交登录后登录器窗口关闭 → 转入 waiting_league 等待游戏客户端启动并成功；
// 2. 更早阶段（首页）用户主动关窗 → 静默恢复 cancelled_silent，不显示错误。
func Test_QuickLogin_t12_window_close_post_submit_vs_early(t *testing.T) {
	target, _ := find_quick_login_server("hn10")

	t.Run("post_submit_window_close_waits_league_and_succeeds", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
			if is_secret {
				fp.mu.Lock()
				paint_password_dots(&fp.frame, quick_login_rect{x: 1043, y: 387, w: 201, h: 32}, len(text))
				fp.mu.Unlock()
			}
			return nil
		}
		p.on_click = func(fp *fake_quick_login_platform, x, y int) {
			if x > 1050 && y >= 570 {
				// 提交登录后登录器窗口关闭，游戏客户端稍后才启动
				fp.mu.Lock()
				fp.window.found = false
				fp.mu.Unlock()
			}
		}

		var saw_waiting atomic.Bool
		var wait_ticks atomic.Int32
		fsm := new_quick_login_fsm(306, p, target, fast_test_timeouts(), func(st quick_login_status) {
			if st.Stage == ql_stage_waiting_league {
				saw_waiting.Store(true)
			}
		}, nil)
		clk := attach_fake_clock(fsm)
		clk.on_wait = func(_ time.Duration, _ time.Time) {
			if saw_waiting.Load() && wait_ticks.Add(1) == 3 {
				p.mu.Lock()
				p.league_running = true
				p.mu.Unlock()
			}
		}
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !saw_waiting.Load() || !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("提交后关窗应转入 waiting_league 并等待客户端成功: saw_waiting=%v st=%+v", saw_waiting.Load(), st)
		}
	})

	t.Run("early_window_close_is_silent", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		p.tcls_process_alive_fn = func(_ *fake_quick_login_platform) (bool, bool) { return false, true }
		var seen_home atomic.Bool
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if region.x > 900 {
				seen_home.Store(true)
				return "QQ登录 微信登录", []quick_login_ocr_word{
					{text: "QQ登录", rect: quick_login_rect{x: 1110, y: 320, w: 68, h: 24}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_click = func(fp *fake_quick_login_platform, _, _ int) {
			// 首页阶段用户主动关闭登录器窗口
			fp.mu.Lock()
			fp.window.found = false
			fp.mu.Unlock()
		}
		fsm := new_quick_login_fsm(307, p, target, fast_test_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !seen_home.Load() || st.Stage != ql_stage_cancelled_silent || st.Message != "" {
			t.Fatalf("早期阶段关窗应静默恢复未登录状态: %+v", st)
		}
	})
}

// Test_QuickLogin_t12_rework_clear_fallback_caret_and_boundary 覆盖返工项 1、3、5、7：
// 1. 密码框旧字符清不掉时尝试全部清空方式后立即中止（不键入、不提交、进入 paused_manual_password）；
// 2. 空框仅有闪烁光标（含高 DPI 3px 宽光标）及占位提示文字时判定为空并正常完成；
// 3. Ctrl+A 中 A 键失败时 defer 必定释放 Ctrl；
// 4. wm_char 途中焦点控件句柄变化时立即停止，不发剩余字符；
// 5. 末尾圆点贴近识别区右边界时标记为不可靠（reliable=false），且光标偏差 >3px 校验返回 false。
func Test_QuickLogin_t12_rework_clear_fallback_caret_and_boundary(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}

	t.Run("unclearable_old_dots_aborts_without_typing_or_submit", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		// 预先在密码框绘制残留旧圆点，且所有清空方式均不清除
		paint_password_dots(&p.frame, pwd_box, 4)
		var login_clicked atomic.Bool

		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_click = func(_ *fake_quick_login_platform, x, y int) {
			if x > 1050 && y >= 570 {
				login_clicked.Store(true)
			}
		}

		var saw_paused atomic.Bool
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fsm := new_quick_login_fsm(401, p, target, fast_test_timeouts(), func(st quick_login_status) {
			if st.Stage == ql_stage_paused_manual_pwd {
				saw_paused.Store(true)
				cancel()
			}
		}, nil)
		attach_fake_clock(fsm)
		_ = fsm.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !saw_paused.Load() {
			t.Fatal("清不掉旧字符时未进入 paused_manual_password")
		}
		if p.password_type_cnt != 0 {
			t.Fatalf("清不掉旧字符时严禁继续键入密码，实际 password_type_cnt=%d", p.password_type_cnt)
		}
		if login_clicked.Load() {
			t.Fatal("清不掉旧字符时严禁点击提交登录")
		}
		p.mu.Lock()
		got_clear_methods := append([]quick_login_clear_method(nil), p.clear_methods_called...)
		p.mu.Unlock()
		if len(got_clear_methods) != len(default_quick_login_clear_methods) {
			t.Fatalf("应逐级尝试全部 %d 种清空方式，实际=%v", len(default_quick_login_clear_methods), got_clear_methods)
		}
	})

	t.Run("empty_box_with_blinking_caret_and_placeholder_proceeds", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		var screen_mu sync.Mutex
		screen := "credentials"
		// 在空密码框中绘制高亮闪烁竖线光标（宽 2px、高 16px，面积 32 > 10）
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x + 18, y: pwd_box.y + 8, w: 2, h: 16}, 245, 245, 245)

		if empty, valid := is_input_box_visually_empty(p.frame, pwd_box); !valid || !empty {
			t.Fatalf("仅含闪烁光标的空密码框应判为空: empty=%v valid=%v", empty, valid)
		}
		// 高 DPI（box 高 64px，inner.h ≈ 40px，3px 宽光标）也应被过滤判为空
		hidpi_frame := make_solid_frame(2560, 1600, 24, 20, 16)
		hidpi_box := quick_login_rect{x: 2080, y: 770, w: 400, h: 64}
		paint_rect_frame(&hidpi_frame, quick_login_rect{x: hidpi_box.x + 36, y: hidpi_box.y + 16, w: 3, h: 30}, 245, 245, 245)
		if empty, valid := is_input_box_visually_empty(hidpi_frame, hidpi_box); !valid || !empty {
			t.Fatalf("高 DPI 3px 宽闪烁光标的空框应判为空: empty=%v valid=%v", empty, valid)
		}
		if !is_input_placeholder_ocr("请输入QQ账号") {
			t.Fatal("占位提示文字应被识别为占位符而非已输入内容")
		}

		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" {
				if region.x > 900 && region.h <= 60 {
					if region.y >= 360 {
						return "", nil, nil
					}
					p.mu.Lock()
					acct := p.typed_account
					p.mu.Unlock()
					if acct == "" {
						return "请输入QQ账号", nil, nil
					}
					return acct, nil, nil
				}
				if region.x > 900 {
					return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
						{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
						{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
						{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
					}, nil
				}
			}
			if cur == "server" {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
					{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
			if is_secret {
				fp.mu.Lock()
				// 模拟真实输入：光标随输入右移到末尾圆点之后，不与首圆点重叠
				paint_rect_frame(&fp.frame, pwd_box, 24, 20, 16)
				paint_password_dots(&fp.frame, pwd_box, len(text))
				paint_rect_frame(&fp.frame, quick_login_rect{x: pwd_box.x + 128, y: pwd_box.y + 8, w: 2, h: 16}, 245, 245, 245)
				fp.mu.Unlock()
			}
			return nil
		}
		p.on_click = func(fp *fake_quick_login_platform, x, y int) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" && x > 1050 && y >= 570 {
				screen_mu.Lock()
				screen = "server"
				screen_mu.Unlock()
			} else if cur == "server" && x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}

		fsm := new_quick_login_fsm(402, p, target, fast_test_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("仅含闪烁光标与占位文字的空框应正常完成登录: %+v", st)
		}
	})

	t.Run("ctrl_released_when_key_a_fails", func(t *testing.T) {
		var ctrl_up_calls atomic.Int32
		err := send_modifier_chord(
			func() bool { return true },
			func() bool { ctrl_up_calls.Add(1); return true },
			func() bool { return false }, // 模拟 A 键按下失败
			func() bool { return true },
			nil,
		)
		if !errors.Is(err, err_quick_login_send_input_blocked) {
			t.Fatalf("A 键失败应返回阻断错误，实际=%v", err)
		}
		if ctrl_up_calls.Load() != 1 {
			t.Fatalf("A 键失败时必须通过 defer 释放 Ctrl，实际 ctrl_up_calls=%d", ctrl_up_calls.Load())
		}
	})

	t.Run("wm_char_stops_when_focus_control_changes_mid_type", func(t *testing.T) {
		var sent_mu sync.Mutex
		var sent []rune
		var checks atomic.Int32
		err := send_wm_char_sequence(
			context.Background(),
			[]byte("abcdef"),
			func() error {
				if checks.Add(1) == 3 {
					// 第 3 个字符前焦点控件句柄变更
					return err_quick_login_focus_lost
				}
				return nil
			},
			func(r rune) error {
				sent_mu.Lock()
				sent = append(sent, r)
				sent_mu.Unlock()
				return nil
			},
			nil,
		)
		if !errors.Is(err, err_quick_login_focus_lost) {
			t.Fatalf("焦点控件中途变化应返回 focus_lost，实际=%v", err)
		}
		sent_mu.Lock()
		got_sent := string(sent)
		sent_mu.Unlock()
		if got_sent != "ab" {
			t.Fatalf("焦点控件变化后应立即停止，不应发剩余字符，实际发送=%q", got_sent)
		}
	})

	t.Run("right_edge_dot_marked_unreliable_and_cursor_tolerance", func(t *testing.T) {
		f := make_solid_frame(1280, 800, 24, 20, 16)
		// 在采样区右边缘附近绘制圆点（模拟长密码截断或滚动）
		inner := compute_input_box_inner_rect(1280, 800, pwd_box)
		cy := inner.y + inner.h/2
		// 先画 3 个普通圆点，再在贴近 inner 右边界处画第 4 个圆点
		paint_password_dots(&f, pwd_box, 3)
		right_dot_x := inner.x + inner.w - 6
		paint_rect_frame(&f, quick_login_rect{x: right_dot_x, y: cy - 2, w: 5, h: 5}, 240, 240, 240)
		if cnt, reliable := count_password_dots(f, pwd_box); reliable {
			t.Fatalf("贴近右边界的圆点必须标记为不可靠，实际 cnt=%d reliable=%v", cnt, reliable)
		}

		if !cursor_within_tolerance(103, 200, 100, 200, 3) {
			t.Fatal("3px 内应判定为对齐")
		}
		if cursor_within_tolerance(104, 200, 100, 200, 3) {
			t.Fatal("超过 3px 应判定为未对齐")
		}
	})
}

// Test_QuickLogin_r2_focus_pause_resume_clears_and_submits_once 覆盖返工 2 项 1：
// 失焦 2s 重试耗尽 → 进入可续跑暂停态（期间无点击无输入）→ 焦点回归稳定 300ms → 清空重输 → 只提交一次并完成。
func Test_QuickLogin_r2_focus_pause_resume_clears_and_submits_once(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}
	var screen_mu sync.Mutex
	screen := "credentials"
	var fg_lost atomic.Bool
	var lost_once atomic.Bool
	var paused_seen atomic.Bool
	var pause_ticks atomic.Int32
	var clicks_during_pause atomic.Int32
	var types_during_pause atomic.Int32
	var submit_clicks atomic.Int32

	p.on_focus_inspect = func(_ *fake_quick_login_platform) (bool, bool, string) {
		if fg_lost.Load() {
			return false, false, "other.exe"
		}
		return true, false, ""
	}
	p.on_clear = func(fp *fake_quick_login_platform) error {
		fp.mu.Lock()
		paint_rect_frame(&fp.frame, pwd_box, 24, 20, 16)
		fp.mu.Unlock()
		return nil
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		if cur == "credentials" {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		}
		if cur == "server" {
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if paused_seen.Load() && fg_lost.Load() {
			types_during_pause.Add(1)
		}
		if is_secret {
			if lost_once.CompareAndSwap(false, true) {
				// 首次输密时画出半截圆点并失焦，耗尽 2s 恢复进入暂停态
				fp.mu.Lock()
				paint_password_dots(&fp.frame, pwd_box, 3)
				fp.mu.Unlock()
				fg_lost.Store(true)
				return err_quick_login_focus_lost
			}
			fp.mu.Lock()
			paint_password_dots(&fp.frame, pwd_box, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		if paused_seen.Load() && fg_lost.Load() {
			clicks_during_pause.Add(1)
		}
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		if cur == "credentials" && x > 1050 && y >= 570 {
			submit_clicks.Add(1)
			screen_mu.Lock()
			screen = "server"
			screen_mu.Unlock()
		} else if cur == "server" && x >= 850 && y >= 625 {
			fp.mu.Lock()
			fp.league_running = true
			fp.mu.Unlock()
		}
	}

	to := fast_test_timeouts()
	to.focus_resume_stable = 300 * time.Millisecond
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(501, p, target, to, func(st quick_login_status) {
		if st.DegradedReason == ql_degrade_focus_lost && st.Active && !st.Finished {
			paused_seen.Store(true)
		}
	}, nil)
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		if paused_seen.Load() && fg_lost.Load() {
			if pause_ticks.Add(1) >= 3 {
				// 模拟用户切回登录器窗口
				fg_lost.Store(false)
			}
		}
	}
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
	if !paused_seen.Load() {
		t.Fatal("失焦重试耗尽未进入可续跑暂停态")
	}
	if clicks_during_pause.Load() != 0 || types_during_pause.Load() != 0 {
		t.Fatalf("暂停期间严禁点击或输入: clicks=%d types=%d", clicks_during_pause.Load(), types_during_pause.Load())
	}
	if !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("焦点回归后未自动清空重输并完成: %+v", st)
	}
	if submit_clicks.Load() != 1 {
		t.Fatalf("登录应仅提交一次，实际=%d", submit_clicks.Load())
	}
	if p.clear_calls < 2 {
		t.Fatalf("续跑时必须重新清空输入框，clear_calls=%d", p.clear_calls)
	}
}

// Test_QuickLogin_r2_post_submit_focus_loss_resume_no_resubmit 覆盖返工 2 项 1：
// 已提交登录后在大区页发生失焦暂停再回归 → 继续完成选大区，绝不再提交登录。
func Test_QuickLogin_r2_post_submit_focus_loss_resume_no_resubmit(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}
	var screen_mu sync.Mutex
	screen := "credentials"
	var fg_lost atomic.Bool
	var server_lost_once atomic.Bool
	var paused_seen atomic.Bool
	var pause_ticks atomic.Int32
	var submit_clicks atomic.Int32

	p.on_focus_inspect = func(_ *fake_quick_login_platform) (bool, bool, string) {
		if fg_lost.Load() {
			return false, false, "other.exe"
		}
		return true, false, ""
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		if cur == "credentials" {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 360 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
		}
		if cur == "server" {
			if server_lost_once.CompareAndSwap(false, true) {
				fg_lost.Store(true)
			}
			return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
				{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
				{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			paint_password_dots(&fp.frame, pwd_box, len(text))
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(fp *fake_quick_login_platform, x, y int) {
		screen_mu.Lock()
		cur := screen
		screen_mu.Unlock()
		if cur == "credentials" && x > 1050 && y >= 570 {
			submit_clicks.Add(1)
			screen_mu.Lock()
			screen = "server"
			screen_mu.Unlock()
		} else if cur == "server" && x >= 850 && y >= 625 {
			fp.mu.Lock()
			fp.league_running = true
			fp.mu.Unlock()
		}
	}

	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(502, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.DegradedReason == ql_degrade_focus_lost && st.Active && !st.Finished {
			paused_seen.Store(true)
		}
	}, nil)
	clk := attach_fake_clock(fsm)
	clk.on_wait = func(_ time.Duration, _ time.Time) {
		if paused_seen.Load() && fg_lost.Load() {
			if pause_ticks.Add(1) >= 2 {
				fg_lost.Store(false)
			}
		}
	}
	st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
	if !paused_seen.Load() || !st.Success || st.Stage != ql_stage_done {
		t.Fatalf("已提交后大区页失焦回归未完成: paused=%v st=%+v", paused_seen.Load(), st)
	}
	if submit_clicks.Load() != 1 || p.password_type_cnt != 1 {
		t.Fatalf("已提交后失焦回归严禁再次提交或重输密码: submit=%d pwd=%d", submit_clicks.Load(), p.password_type_cnt)
	}
}

// Test_QuickLogin_r2_focus_pause_cancel_stops_immediately 覆盖返工 2 项 1：
// 失焦暂停中取消立即停止且零输入。
func Test_QuickLogin_r2_focus_pause_cancel_stops_immediately(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	p.on_focus_inspect = func(_ *fake_quick_login_platform) (bool, bool, string) {
		return false, false, "other.exe"
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		if region.x > 900 {
			return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
				{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
				{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
				{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
			}, nil
		}
		return "", nil, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var paused_seen atomic.Bool
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(503, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.DegradedReason == ql_degrade_focus_lost && st.Active && !st.Finished {
			paused_seen.Store(true)
			cancel()
		}
	}, nil)
	attach_fake_clock(fsm)
	st := fsm.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
	if !paused_seen.Load() || st.Stage != ql_stage_cancelled {
		t.Fatalf("暂停中取消未立即停止: paused=%v st=%+v", paused_seen.Load(), st)
	}
	if len(p.clicks) != 0 || p.account_type_cnt != 0 || p.password_type_cnt != 0 {
		t.Fatalf("暂停中取消应零点击零输入: clicks=%d acct=%d pwd=%d", len(p.clicks), p.account_type_cnt, p.password_type_cnt)
	}
}

// Test_QuickLogin_r2_empty_pwd_box_with_bright_border_and_placeholder 覆盖返工 2 项 2、6：
// 1. 密码空框带亮边框 + 中亮占位文字（luma>=105）→ 判空并正常继续完成；
// 2. 残留 1 个圆点 → 判非空，清不掉则绝不键入、绝不提交。
func Test_QuickLogin_r2_empty_pwd_box_with_bright_border_and_placeholder(t *testing.T) {
	target, _ := find_quick_login_server("hn10")
	pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}

	t.Run("bright_border_and_placeholder_treated_as_empty", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		var screen_mu sync.Mutex
		screen := "credentials"
		var pwd_typed atomic.Bool

		// 1. 给密码框四边画 3px 亮金色边框
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x, y: pwd_box.y, w: pwd_box.w, h: 3}, 80, 190, 230)
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x, y: pwd_box.y + pwd_box.h - 3, w: pwd_box.w, h: 3}, 80, 190, 230)
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x, y: pwd_box.y, w: 3, h: pwd_box.h}, 80, 190, 230)
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x + pwd_box.w - 3, y: pwd_box.y, w: 3, h: pwd_box.h}, 80, 190, 230)
		// 2. 在框内画一条中亮灰占位文字宽色块（luma=125 >= 105，模拟中亮占位提示字）
		paint_rect_frame(&p.frame, quick_login_rect{x: pwd_box.x + 24, y: pwd_box.y + 12, w: 60, h: 8}, 125, 125, 125)

		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" {
				if region.x > 900 && region.h <= 60 {
					// 账号框已一致；密码框在未输入前返回占位文字
					if region.y >= 370 {
						if !pwd_typed.Load() {
							return "请输入QQ密码", nil, nil
						}
						return "", nil, nil
					}
					return test_fake_qq_account, nil, nil
				}
				if region.x > 900 {
					return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
						{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
						{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
						{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
					}, nil
				}
			}
			if cur == "server" {
				return "黑色玫瑰 确认选择 服务器列表", []quick_login_ocr_word{
					{text: "黑色玫瑰", rect: quick_login_rect{x: 820, y: 500, w: 120, h: 36}},
					{text: "确认选择", rect: quick_login_rect{x: 860, y: 635, w: 100, h: 32}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_type = func(_ context.Context, fp *fake_quick_login_platform, text []byte, is_secret bool) error {
			if is_secret {
				pwd_typed.Store(true)
				fp.mu.Lock()
				// 真实输入后占位字消失，出现真实高亮密码圆点
				paint_rect_frame(&fp.frame, pwd_box, 24, 20, 16)
				paint_password_dots(&fp.frame, pwd_box, len(text))
				fp.mu.Unlock()
			}
			return nil
		}
		p.on_click = func(fp *fake_quick_login_platform, x, y int) {
			screen_mu.Lock()
			cur := screen
			screen_mu.Unlock()
			if cur == "credentials" && x > 1050 && y >= 570 {
				screen_mu.Lock()
				screen = "server"
				screen_mu.Unlock()
			} else if cur == "server" && x >= 850 && y >= 625 {
				fp.mu.Lock()
				fp.league_running = true
				fp.mu.Unlock()
			}
		}

		fsm := new_quick_login_fsm(504, p, target, fast_test_timeouts(), nil, nil)
		attach_fake_clock(fsm)
		st := fsm.run(context.Background(), &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !st.Success || st.Stage != ql_stage_done {
			t.Fatalf("带亮边框与占位文字的空密码框应判空并正常完成: %+v", st)
		}
	})

	t.Run("single_residual_dot_is_non_empty", func(t *testing.T) {
		var p *fake_quick_login_platform = new_fake_quick_login_platform()
		paint_password_dots(&p.frame, pwd_box, 1)
		var login_clicked atomic.Bool
		p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
			if region.x > 900 && region.h <= 60 {
				if region.y >= 370 {
					return "", nil, nil
				}
				return test_fake_qq_account, nil, nil
			}
			if region.x > 900 {
				return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
					{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
					{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
					{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
				}, nil
			}
			return "", nil, nil
		}
		p.on_click = func(_ *fake_quick_login_platform, x, y int) {
			if x > 1050 && y >= 570 {
				login_clicked.Store(true)
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var saw_paused atomic.Bool
		fsm := new_quick_login_fsm(505, p, target, fast_test_timeouts(), func(st quick_login_status) {
			if st.Stage == ql_stage_paused_manual_pwd {
				saw_paused.Store(true)
				cancel()
			}
		}, nil)
		attach_fake_clock(fsm)
		_ = fsm.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
		if !saw_paused.Load() || p.password_type_cnt != 0 || login_clicked.Load() {
			t.Fatalf("残留 1 个圆点必须判非空并中止: paused=%v pwd_cnt=%d login_clicked=%v", saw_paused.Load(), p.password_type_cnt, login_clicked.Load())
		}
	})
}

// Test_QuickLogin_r2_account_ocr_fail_and_pixel_non_empty_stops 覆盖返工 2 项 2、5：
// 账号框 OCR 调用失败（非返回空）且像素非空 → 停下不输入不提交，诊断含 field=account 与 clear_failed=true。
func Test_QuickLogin_r2_account_ocr_fail_and_pixel_non_empty_stops(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	acct_box := quick_login_rect{x: 1043, y: 322, w: 179, h: 32}
	// 在账号框内绘制残留亮像素（清不掉）
	paint_password_dots(&p.frame, acct_box, 5)
	var login_clicked atomic.Bool

	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		if region.x > 900 && region.h <= 60 {
			// 账号框 OCR 调用失败，绝不得当作空
			return "", nil, errors.New("ocr engine failed")
		}
		if region.x > 900 {
			return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
				{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
				{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
				{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_click = func(_ *fake_quick_login_platform, x, y int) {
		if x > 1050 && y >= 570 {
			login_clicked.Store(true)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var diag_mu sync.Mutex
	var diags []map[string]any
	var saw_paused atomic.Bool
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(506, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_paused_manual_pwd {
			saw_paused.Store(true)
			cancel()
		}
	}, func(ev map[string]any) {
		diag_mu.Lock()
		diags = append(diags, ev)
		diag_mu.Unlock()
	})
	attach_fake_clock(fsm)
	_ = fsm.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
	if !saw_paused.Load() || p.account_type_cnt != 0 || p.password_type_cnt != 0 || login_clicked.Load() {
		t.Fatalf("账号框 OCR 失败且像素非空应停下不输入不提交: paused=%v acct=%d pwd=%d login=%v", saw_paused.Load(), p.account_type_cnt, p.password_type_cnt, login_clicked.Load())
	}
	diag_mu.Lock()
	raw_diag, _ := json.Marshal(diags)
	diag_mu.Unlock()
	if !strings.Contains(string(raw_diag), `"field":"account"`) || !strings.Contains(string(raw_diag), `"clear_failed":true`) {
		t.Fatalf("账号框清空失败诊断缺少 field=account 或 clear_failed=true: %s", raw_diag)
	}
}

// Test_QuickLogin_r2_dot_count_mismatch_never_submits 覆盖返工 2 项 2：
// 密码圆点数可靠但不等于密码长度 → 所有方式均不通过，绝不提交登录。
func Test_QuickLogin_r2_dot_count_mismatch_never_submits(t *testing.T) {
	var p *fake_quick_login_platform = new_fake_quick_login_platform()
	pwd_box := quick_login_rect{x: 1043, y: 387, w: 201, h: 32}
	var login_clicked atomic.Bool

	p.on_clear = func(fp *fake_quick_login_platform) error {
		fp.mu.Lock()
		paint_rect_frame(&fp.frame, pwd_box, 24, 20, 16)
		fp.mu.Unlock()
		return nil
	}
	p.ocr_handler = func(region quick_login_rect) (string, []quick_login_ocr_word, error) {
		if region.x > 900 && region.h <= 60 {
			if region.y >= 370 {
				return "", nil, nil
			}
			return test_fake_qq_account, nil, nil
		}
		if region.x > 900 {
			return "QQ帐号 QQ密码 进入游戏", []quick_login_ocr_word{
				{text: "QQ帐号", rect: quick_login_rect{x: 1045, y: 300, w: 60, h: 18}},
				{text: "QQ密码", rect: quick_login_rect{x: 1045, y: 365, w: 60, h: 18}},
				{text: "进入游戏", rect: quick_login_rect{x: 1100, y: 585, w: 80, h: 30}},
			}, nil
		}
		return "", nil, nil
	}
	p.on_type = func(_ context.Context, fp *fake_quick_login_platform, _ []byte, is_secret bool) error {
		if is_secret {
			fp.mu.Lock()
			// 密码长 10，始终只画出 4 个清晰圆点
			paint_password_dots(&fp.frame, pwd_box, 4)
			fp.mu.Unlock()
		}
		return nil
	}
	p.on_click = func(_ *fake_quick_login_platform, x, y int) {
		if x > 1050 && y >= 570 {
			login_clicked.Store(true)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var saw_paused atomic.Bool
	target, _ := find_quick_login_server("hn10")
	fsm := new_quick_login_fsm(507, p, target, fast_test_timeouts(), func(st quick_login_status) {
		if st.Stage == ql_stage_paused_manual_pwd {
			saw_paused.Store(true)
			cancel()
		}
	}, nil)
	attach_fake_clock(fsm)
	_ = fsm.run(ctx, &quick_login_secret_bytes{account: []byte(test_fake_qq_account), password: []byte("GoodPwd123")})
	if !saw_paused.Load() || login_clicked.Load() {
		t.Fatalf("圆点数不等于密码长度时绝不允许提交: paused=%v login_clicked=%v", saw_paused.Load(), login_clicked.Load())
	}
}

// 掩码圆点残留（粘连、靠右边界）即使 OCR 返回空串也必须判为有残留；边框与工字形指针不得误判。
func Test_QuickLogin_r3_password_residue_evidence(t *testing.T) {
	box := quick_login_rect{x: 1045, y: 369, w: 201, h: 30}
	inner := compute_input_box_inner_rect(1282, 768, box)
	if inner.x-box.x > 12 {
		t.Fatalf("左内缩 %d 会裁掉首个圆点", inner.x-box.x)
	}
	mid := inner.y + inner.h/2
	cases := []struct {
		name    string
		rects   []quick_login_rect
		residue bool
	}{
		{"空框", nil, false},
		{"单个圆点", []quick_login_rect{{x: box.x + 16, y: mid - 3, w: 7, h: 7}}, true},
		{"粘连圆点", []quick_login_rect{{x: box.x + 16, y: mid - 3, w: 60, h: 7}}, true},
		{"圆点贴右边界", []quick_login_rect{{x: inner.x + inner.w - 7, y: mid - 3, w: 7, h: 7}}, true},
		{"亮边框线", []quick_login_rect{{x: box.x, y: inner.y, w: box.w, h: 2}}, false},
		{"工字形指针", []quick_login_rect{
			{x: 1140, y: inner.y, w: 13, h: 1}, {x: 1145, y: inner.y, w: 3, h: inner.h},
			{x: 1140, y: inner.y + inner.h - 1, w: 13, h: 1}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame := make_solid_frame(1282, 768, 20, 20, 20)
			for _, r := range tc.rects {
				paint_rect_frame(&frame, r, 220, 220, 220)
			}
			if got := analyze_input_box_blobs(frame, box); !got.valid || got.has_residue_blob != tc.residue {
				t.Fatalf("残留判定应为 %v，实际 %+v", tc.residue, got)
			}
		})
	}
}
