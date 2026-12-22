package spellinput

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPipeMessageValidationAndSizeLimit(t *testing.T) {
	// 正常消息编解码。
	var buf bytes.Buffer
	pw := NewPipeWriter(&buf)
	if err := pw.WriteMsg(&PipeMessage{Type: MsgReady}); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	if err := pw.WriteMsg(&PipeMessage{
		Type:     MsgClick,
		Button:   "left",
		X:        100,
		Y:        200,
		ClickQPC: 500,
		TabQPC:   400,
	}); err != nil {
		t.Fatalf("write click: %v", err)
	}
	br := bufio.NewReader(&buf)
	m1, err := ReadPipeMessage(br)
	if err != nil || m1.Type != MsgReady {
		t.Fatalf("read ready got (%+v, %v)", m1, err)
	}
	m2, err := ReadPipeMessage(br)
	if err != nil || m2.Type != MsgClick || m2.Button != "left" || m2.X != 100 || m2.Y != 200 || m2.ClickQPC != 500 || m2.TabQPC != 400 {
		t.Fatalf("read click got (%+v, %v)", m2, err)
	}

	// 恶意/超长消息必须被拒绝。
	oversized := `{"type":"reject","reason":"` + strings.Repeat("A", MaxLineBytes+128) + "\"}\n"
	if _, err := ReadPipeMessage(bufio.NewReader(strings.NewReader(oversized))); err == nil {
		t.Fatal("expected oversized pipe line to be rejected")
	}

	// 无换行符的超长流也必须被拒绝。
	noNewlineOversized := strings.Repeat("B", MaxLineBytes+256)
	if _, err := ReadPipeMessage(bufio.NewReader(strings.NewReader(noNewlineOversized))); err == nil {
		t.Fatal("expected unterminated oversized stream to be rejected")
	}

	// 未知消息类型、非法按键名、错误协议版本都必须被拒绝。
	malicious := []string{
		`{"type":"exec","reason":"calc.exe"}` + "\n",
		`{"type":"click","button":"middle","x":1,"y":2}` + "\n",
		`{"type":"start","protocol_version":999,"game_hwnd":1}` + "\n",
		`{"type":"start","protocol_version":1,"game_hwnd":0}` + "\n",
		`{not-json}` + "\n",
		"\n",
	}
	for _, raw := range malicious {
		if _, err := ReadPipeMessage(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Fatalf("expected malicious message %q to be rejected", raw)
		}
	}
}

func TestPipeNameAndPeerPIDValidation(t *testing.T) {
	name, err := GeneratePipeName()
	if err != nil {
		t.Fatalf("generate pipe name: %v", err)
	}
	if !ValidatePipeName(name) {
		t.Fatalf("generated pipe name %q should be valid", name)
	}
	for _, bad := range []string{"", "deep-legends-ql-0123456789abcdef", PipePrefix + "short", PipePrefix + "../escape0123456789", PipePrefix + "ABCDEF0123456789"} {
		if ValidatePipeName(bad) {
			t.Fatalf("expected %q to be invalid pipe name", bad)
		}
	}
	if err := ValidatePipePeerPID(1234, 1234); err != nil {
		t.Fatalf("same pid should pass: %v", err)
	}
	if err := ValidatePipePeerPID(1234, 5678); err == nil {
		t.Fatal("mismatched pid should fail")
	}
	if err := ValidatePipePeerPID(0, 1234); err == nil {
		t.Fatal("zero actual pid should fail")
	}
}

func TestTaskXMLAndEvaluateTaskState(t *testing.T) {
	sid := "S-1-5-21-100-200-300-1001"
	task_name, err := TaskNameForSID(sid)
	if err != nil {
		t.Fatalf("TaskNameForSID: %v", err)
	}
	if task_name != "DeepLegendsSpellInputHelper-S-1-5-21-100-200-300-1001" {
		t.Fatalf("unexpected task name: %s", task_name)
	}
	if strings.HasPrefix(task_name, "DeepLegendsQuickLoginHelper-") {
		t.Fatal("new task name must not share legacy prefix")
	}

	copy_exe, err := HelperCopyPath(`C:\Program Files`, ProtocolVersion)
	if err != nil {
		t.Fatalf("HelperCopyPath: %v", err)
	}
	if copy_exe != `C:\Program Files\DeepLegends\SpellInputHelper\1\spell-input-helper.exe` {
		t.Fatalf("unexpected copy path: %s", copy_exe)
	}

	xml_bytes, xml_text, err := BuildTaskXML(sid, copy_exe)
	if err != nil {
		t.Fatalf("BuildTaskXML: %v", err)
	}
	if !strings.Contains(xml_text, "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>") {
		t.Fatal("task XML must set ExecutionTimeLimit to PT0S")
	}
	if !strings.Contains(xml_text, "<Arguments>--serve</Arguments>") {
		t.Fatal("task XML must set Arguments to --serve")
	}
	decoded := DecodeTaskXMLBytes(xml_bytes)

	// 正常就绪。
	if st := EvaluateTaskState(decoded, true, true, copy_exe); st != TaskStateReady {
		t.Fatalf("want ready, got %s", st)
	}
	// 任务不存在 → missing。
	if st := EvaluateTaskState("", false, true, copy_exe); st != TaskStateMissing {
		t.Fatalf("want missing when task absent, got %s", st)
	}
	// 副本丢失 → missing。
	if st := EvaluateTaskState(decoded, true, false, copy_exe); st != TaskStateMissing {
		t.Fatalf("want missing when copy absent, got %s", st)
	}
	// 协议升级（期望路径为新版本目录）→ outdated。
	next_ver_exe, _ := HelperCopyPath(`C:\Program Files`, ProtocolVersion+1)
	if st := EvaluateTaskState(decoded, true, true, next_ver_exe); st != TaskStateOutdated {
		t.Fatalf("want outdated on protocol upgrade, got %s", st)
	}
	// 旧 PT30M 任务 XML → outdated。
	old_limit_xml := strings.Replace(decoded, "PT0S", "PT30M", 1)
	if st := EvaluateTaskState(old_limit_xml, true, true, copy_exe); st != TaskStateOutdated {
		t.Fatalf("want outdated when ExecutionTimeLimit is PT30M, got %s", st)
	}
}

func TestDACLAndParentProcessTrustChecks(t *testing.T) {
	// 仅 SYSTEM/Administrators 可写，Users 仅只读执行 → 可信。
	trusted := []ACLEntry{
		{TrusteeSID: "S-1-5-18", AccessMask: 0x10000000, IsAllow: true},
		{TrusteeSID: "S-1-5-32-544", AccessMask: 0x10000000, IsAllow: true},
		{TrusteeSID: "S-1-5-32-545", AccessMask: 0x80000000 | 0x20000000, IsAllow: true},
	}
	if !IsHelperDirDACLTrusted(trusted) {
		t.Fatal("expected admin-only writable DACL to be trusted")
	}
	// 普通用户拥有写权限 → 拒绝。
	untrusted := append(append([]ACLEntry{}, trusted...), ACLEntry{
		TrusteeSID: "S-1-5-21-100-200-300-1001",
		AccessMask: 0x00000002,
		IsAllow:    true,
	})
	if IsHelperDirDACLTrusted(untrusted) {
		t.Fatal("expected non-admin writable DACL to be rejected")
	}
	if IsHelperDirDACLTrusted(nil) {
		t.Fatal("expected empty DACL to be rejected")
	}

	// 父进程路径与 SID 校验。
	sid := "S-1-5-21-100-200-300-1001"
	lad := `C:\Users\alice\AppData\Local`
	valid_parent := `C:\Users\alice\AppData\Local\Programs\Deep Legends\resources\app.asar.unpacked\backend\loot-service.exe`
	if !IsTrustedParentExecutable(valid_parent, sid, sid, lad, nil) {
		t.Fatal("expected parent inside LocalAppData install dir to be trusted")
	}
	if IsTrustedParentExecutable(valid_parent, "S-1-5-21-999", sid, lad, nil) {
		t.Fatal("expected mismatched parent SID to be rejected")
	}
	if IsTrustedParentExecutable(`C:\Users\alice\AppData\Local\Programs\Deep Legends Evil\loot-service.exe`, sid, sid, lad, nil) {
		t.Fatal("expected sibling prefix spoof directory to be rejected")
	}
	if IsTrustedParentExecutable(`C:\Users\alice\AppData\Local\Programs\Deep Legends\..\evil.exe`, sid, sid, lad, nil) {
		t.Fatal("expected path traversal parent to be rejected")
	}
	if !IsTrustedParentExecutable(`D:\Apps\Deep Legends\resources\app.asar.unpacked\backend\loot-service.exe`, sid, sid, lad, []string{`D:\Apps\Deep Legends`}) {
		t.Fatal("expected parent inside registered InstallLocation to be trusted")
	}
}

func TestSessionFileReadAndConsumeAndExpiry(t *testing.T) {
	dir := t.TempDir()
	sess_path := filepath.Join(dir, SessionFilename)
	pipe_name, _ := GeneratePipeName()
	now := time.Unix(1700000000, 0)

	raw, err := EncodeSessionFile(pipe_name, 4242, now)
	if err != nil {
		t.Fatalf("EncodeSessionFile: %v", err)
	}
	if err := os.WriteFile(sess_path, raw, 0600); err != nil {
		t.Fatalf("write session file: %v", err)
	}

	got, err := ReadAndConsumeSessionFile(sess_path, now.Add(10*time.Second))
	if err != nil {
		t.Fatalf("ReadAndConsumeSessionFile: %v", err)
	}
	if got.PipeName != pipe_name || got.ParentPID != 4242 {
		t.Fatalf("unexpected session: %+v", got)
	}
	// 用后即删。
	if _, err := os.Lstat(sess_path); !os.IsNotExist(err) {
		t.Fatalf("session file should be removed after read, err=%v", err)
	}

	// 超过 30 秒过期且同样被删。
	if err := os.WriteFile(sess_path, raw, 0600); err != nil {
		t.Fatalf("rewrite session file: %v", err)
	}
	if _, err := ReadAndConsumeSessionFile(sess_path, now.Add(31*time.Second)); err == nil {
		t.Fatal("expected expired session file to fail")
	}
	if _, err := os.Lstat(sess_path); !os.IsNotExist(err) {
		t.Fatalf("expired session file should also be removed, err=%v", err)
	}
}

func TestVerifyFileSHA256(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "spell-input-helper.exe")
	payload := []byte("synthetic helper binary payload")
	if err := os.WriteFile(bin, payload, 0600); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	sum := sha256.Sum256(payload)
	hex_sum := hex.EncodeToString(sum[:])

	if err := VerifyFileSHA256(bin, hex_sum); err != nil {
		t.Fatalf("expected matching sha256 to pass: %v", err)
	}
	if err := VerifyFileSHA256(bin, strings.ToUpper(hex_sum)); err != nil {
		t.Fatalf("expected uppercase matching sha256 to pass: %v", err)
	}
	if err := VerifyFileSHA256(bin, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected mismatched sha256 to fail")
	}
	if err := VerifyFileSHA256(bin, "not-a-hash"); err == nil {
		t.Fatal("expected malformed sha256 to fail")
	}
}

func TestSafeRemoveHelperRootScopeAndReparseGuard(t *testing.T) {
	// 场景 1：仅含已知版本目录和已知文件 → 全部清空，连带空的 DeepLegends 父目录一并移除。
	base1 := t.TempDir()
	root1 := filepath.Join(base1, "DeepLegends", "SpellInputHelper")
	ver1 := filepath.Join(root1, "1")
	if err := os.MkdirAll(ver1, 0755); err != nil {
		t.Fatalf("mkdir ver1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ver1, HelperCopyFilename), []byte("bin"), 0600); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	if err := SafeRemoveHelperRoot(root1, nil); err != nil {
		t.Fatalf("SafeRemoveHelperRoot: %v", err)
	}
	if _, err := os.Lstat(root1); !os.IsNotExist(err) {
		t.Fatalf("expected root1 to be removed when empty, err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(base1, "DeepLegends")); !os.IsNotExist(err) {
		t.Fatalf("expected empty parent DeepLegends to be removed, err=%v", err)
	}

	// 场景 2：含未知文件与未知目录、以及模拟联接点 → 只删已知文件，绝不删未知内容，绝不跟随联接点。
	base2 := t.TempDir()
	root2 := filepath.Join(base2, "DeepLegends", "SpellInputHelper")
	ver2 := filepath.Join(root2, "1")
	junction_dir := filepath.Join(root2, "2")
	unknown_dir := filepath.Join(root2, "user-notes")
	for _, d := range []string{ver2, junction_dir, unknown_dir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	known_file := filepath.Join(ver2, HelperCopyFilename)
	unknown_file := filepath.Join(ver2, "keep.txt")
	junction_target_file := filepath.Join(junction_dir, HelperCopyFilename)
	unknown_dir_file := filepath.Join(unknown_dir, "memo.txt")
	for _, f := range []string{known_file, unknown_file, junction_target_file, unknown_dir_file} {
		if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}

	reparse_fn := func(p string) (bool, error) {
		return filepath.Clean(p) == filepath.Clean(junction_dir), nil
	}
	if err := SafeRemoveHelperRoot(root2, reparse_fn); err != nil {
		t.Fatalf("SafeRemoveHelperRoot scene2: %v", err)
	}
	if _, err := os.Lstat(known_file); !os.IsNotExist(err) {
		t.Fatalf("known file should be removed")
	}
	// 未知文件、非空目录、联接点内文件都必须完好保留。
	for _, keep := range []string{unknown_file, junction_target_file, unknown_dir_file, root2} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("expected %s to remain untouched: %v", keep, err)
		}
	}
}

type fakePollStep struct {
	fg      bool
	alive   bool
	swapped bool
	x, y    int
	keys    map[int]uint16
}

type fakePollDeps struct {
	steps      []fakePollStep
	step_idx   int
	now_qpc    int64
	freq       int64
	waits      []time.Duration
	key_reads  []int
	virtual_ms int64
}

func (f *fakePollDeps) current() fakePollStep {
	if len(f.steps) == 0 {
		return fakePollStep{}
	}
	if f.step_idx >= len(f.steps) {
		return f.steps[len(f.steps)-1]
	}
	return f.steps[f.step_idx]
}

func (f *fakePollDeps) KeyState(vk int) uint16 {
	f.key_reads = append(f.key_reads, vk)
	st := f.current()
	if st.keys == nil {
		return 0
	}
	val := st.keys[vk]
	// 模拟 Windows GetAsyncKeyState：读取后清除低位 0x0001。
	st.keys[vk] = val &^ 0x0001
	return val
}

func (f *fakePollDeps) CursorPos() (int, int, bool) {
	st := f.current()
	return st.x, st.y, true
}

func (f *fakePollDeps) ButtonsSwapped() bool {
	return f.current().swapped
}

func (f *fakePollDeps) IsGameForeground() bool {
	return f.current().fg
}

func (f *fakePollDeps) IsGameWindowAlive() bool {
	return f.current().alive
}

func (f *fakePollDeps) QPC() (int64, int64) {
	return f.now_qpc, f.freq
}

func (f *fakePollDeps) Wait(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.waits = append(f.waits, d)
	f.virtual_ms += d.Milliseconds()
	f.now_qpc += d.Microseconds() * 10
	f.step_idx++
	if f.step_idx >= len(f.steps) {
		return context.Canceled
	}
	return nil
}

func TestPollerShortClickClearLowBitForegroundLossAndButtonSwap(t *testing.T) {
	deps := &fakePollDeps{
		freq: 10_000_000,
		steps: []fakePollStep{
			// 第 0 步：未按 Tab，每 30ms 只看 Tab；此时鼠标残留旧低位 0x0001。
			{fg: true, alive: true, x: 10, y: 20, keys: map[int]uint16{VKTab: 0, VKLeftButton: 0x0001}},
			// 第 1 步：刚按下 Tab，应清掉鼠标旧低位 0x0001，不产生误点击。
			{fg: true, alive: true, x: 10, y: 20, keys: map[int]uint16{VKTab: 0x8000, VKLeftButton: 0x0001, VKRightButton: 0x0001}},
			// 第 2 步：按住 Tab 时发生短点击（高位 0，低位 0x0001），绝不能丢！
			{fg: true, alive: true, x: 321, y: 654, keys: map[int]uint16{VKTab: 0x8000, VKLeftButton: 0x0001}},
			// 第 3 步：系统交换了左右键，按物理左键应回报逻辑右键，按物理右键应回报逻辑左键。
			{fg: true, alive: true, swapped: true, x: 500, y: 600, keys: map[int]uint16{VKTab: 0x8000, VKLeftButton: 0x8001, VKRightButton: 0x0001}},
			// 第 4 步：失去前台，应立刻按 Tab 松开处理。
			{fg: false, alive: true, keys: map[int]uint16{VKTab: 0x8000}},
		},
	}

	var mu sync.Mutex
	var events []Event
	_ = RunPoller(context.Background(), deps, func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	// 期望事件序列：
	// 0: tab down
	// 1: click left (321, 654) — 短点击命中，且第 1 步的旧低位已被清掉未误报
	// 2: click right (500, 600) — 交换左右键后物理左键→逻辑右键
	// 3: click left (500, 600) — 交换左右键后物理右键→逻辑左键
	// 4: tab up — 失去前台自动松开
	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d: %+v", len(events), events)
	}
	if events[0].Kind != "tab" || !events[0].Down {
		t.Fatalf("event[0] = %+v, want tab down", events[0])
	}
	if events[1].Kind != "click" || events[1].Button != "left" || events[1].X != 321 || events[1].Y != 654 || events[1].TabQPC != events[0].TabQPC {
		t.Fatalf("event[1] = %+v, want short left click", events[1])
	}
	if events[2].Kind != "click" || events[2].Button != "right" || events[3].Kind != "click" || events[3].Button != "left" {
		t.Fatalf("swapped clicks = %+v, %+v", events[2], events[3])
	}
	if events[4].Kind != "tab" || events[4].Down {
		t.Fatalf("event[4] = %+v, want tab up on foreground loss", events[4])
	}
	// 验证轮询节奏：第 0 步未按 Tab 为 30ms，第 1~3 步按住 Tab 为 8ms，第 4 步失去前台恢复 30ms。
	want_waits := []time.Duration{IdlePollInterval, ActivePollInterval, ActivePollInterval, ActivePollInterval, IdlePollInterval}
	if len(deps.waits) != len(want_waits) {
		t.Fatalf("waits = %v, want %v", deps.waits, want_waits)
	}
	for i, w := range want_waits {
		if deps.waits[i] != w {
			t.Fatalf("wait[%d] = %v, want %v", i, deps.waits[i], w)
		}
	}
}

func TestPollerRunsPast30MinutesWithoutExiting(t *testing.T) {
	// 虚拟时钟推进 45 分钟（90000 次 30ms 轮询），期间不得因超时退出，且最后仍能正常响应 Tab+点击。
	const idle_ticks = 90000 // 90000 * 30ms = 2700s = 45 min
	tick := 0
	var now_qpc int64
	var mu sync.Mutex
	var events []Event

	deps := &virtualLongMatchDeps{
		idle_ticks: idle_ticks,
		tick:       &tick,
		now_qpc:    &now_qpc,
	}
	err := RunPoller(context.Background(), deps, func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("poller exited with error: %v", err)
	}
	if deps.elapsed < 45*time.Minute {
		t.Fatalf("expected virtual elapsed >= 45m, got %v", deps.elapsed)
	}
	if len(events) != 3 || events[0].Kind != "tab" || !events[0].Down || events[1].Kind != "click" || events[2].Kind != "tab" || events[2].Down {
		t.Fatalf("expected tab down + click + tab up after 45m, got %+v", events)
	}
}

type virtualLongMatchDeps struct {
	idle_ticks int
	tick       *int
	now_qpc    *int64
	elapsed    time.Duration
}

func (v *virtualLongMatchDeps) KeyState(vk int) uint16 {
	t := *v.tick
	switch {
	case t == v.idle_ticks:
		if vk == VKTab {
			return 0x8000
		}
	case t == v.idle_ticks+1:
		if vk == VKTab {
			return 0x8000
		}
		if vk == VKLeftButton {
			return 0x8001
		}
	}
	return 0
}

func (v *virtualLongMatchDeps) CursorPos() (int, int, bool) { return 400, 300, true }
func (v *virtualLongMatchDeps) ButtonsSwapped() bool        { return false }
func (v *virtualLongMatchDeps) IsGameForeground() bool      { return true }
func (v *virtualLongMatchDeps) IsGameWindowAlive() bool     { return *v.tick <= v.idle_ticks+2 }
func (v *virtualLongMatchDeps) QPC() (int64, int64)         { return *v.now_qpc, 10_000_000 }
func (v *virtualLongMatchDeps) Wait(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	v.elapsed += d
	*v.now_qpc += d.Microseconds() * 10
	*v.tick++
	return nil
}
