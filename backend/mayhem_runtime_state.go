package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MayhemRecognizerStateOff 表示识别子进程未运行（T9 默认占位值，待 T11 接入运行态提供者）。
	MayhemRecognizerStateOff = "off"
	// MayhemOverlayModeLogOnly 表示第一版局内识别只写日志模式。
	MayhemOverlayModeLogOnly = "log-only"
)

// MayhemRuntimeState 对应 GET /api/mayhem/runtime-state 的响应结构（W3 §3.2）。
type MayhemRuntimeState struct {
	WindowMode          string `json:"windowMode"`
	WindowModeRaw       int    `json:"windowModeRaw"`
	ExclusiveFullscreen bool   `json:"exclusiveFullscreen"`
	RecognizerState     string `json:"recognizerState"`
	OverlayMode         string `json:"overlayMode"`
}

// MayhemWindowModeBorderlessResponse 对应 POST /api/mayhem/window-mode/borderless 的响应结构（W3 §3.2）。
type MayhemWindowModeBorderlessResponse struct {
	WindowMode        string `json:"windowMode"`
	WindowModeRaw     int    `json:"windowModeRaw"`
	EffectiveNextGame bool   `json:"effectiveNextGame"`
	Saved             bool   `json:"saved"`
}

// MayhemRuntimeStatusProvider 由 T11 识别子进程监管器注册，用于向 runtime-state 注入实时识别器与叠加模式状态。
// 若返回空字符串，将自动回退为默认占位值（"off" / "log-only"）。
type MayhemRuntimeStatusProvider func(a *app) (recognizerState, overlayMode string)

var (
	mayhemRuntimeStatusMu       sync.RWMutex
	mayhemRuntimeStatusProvider MayhemRuntimeStatusProvider

	// 仅使用只读 Toolhelp32 进程名快照检测游戏进程，严禁调用 OpenProcess 或 gameCameraProcessRunning。
	mayhemGameProcessRunningFn = nativeLeagueGameProcessRunning

	// 授权副作用校验默认委托给 app.licenseSideEffect，支持单元测试验证 403 错误路径。
	mayhemLicenseSideEffectFn = func(a *app, ctx context.Context) error {
		return a.licenseSideEffect(ctx)
	}
)

// RegisterMayhemRuntimeStatusProvider 注册（传 nil 则清除）T11 运行状态提供者。
func RegisterMayhemRuntimeStatusProvider(fn MayhemRuntimeStatusProvider) {
	mayhemRuntimeStatusMu.Lock()
	mayhemRuntimeStatusProvider = fn
	mayhemRuntimeStatusMu.Unlock()
}

func currentMayhemRecognizerAndOverlay(a *app) (string, string) {
	mayhemRuntimeStatusMu.RLock()
	provider := mayhemRuntimeStatusProvider
	mayhemRuntimeStatusMu.RUnlock()

	recognizerState := MayhemRecognizerStateOff
	overlayMode := MayhemOverlayModeLogOnly
	if provider != nil {
		if rState, oMode := provider(a); strings.TrimSpace(rState) != "" || strings.TrimSpace(oMode) != "" {
			if s := strings.TrimSpace(rState); s != "" {
				recognizerState = s
			}
			if m := strings.TrimSpace(oMode); m != "" {
				overlayMode = m
			}
		}
	}
	return recognizerState, overlayMode
}

// windowModeSetting 从 decodeLCUSettings 结果中提取 General.WindowMode 的节名、键名与原始值。
func windowModeSetting(lcu map[string]map[string]any) (string, string, any, bool) {
	for section, fields := range lcu {
		if !strings.EqualFold(section, "General") {
			continue
		}
		if value, ok := fields["WindowMode"]; ok {
			if _, scalarOK := settingRawValue(value); scalarOK {
				return section, "WindowMode", value, true
			}
		}
		for name, value := range fields {
			if strings.EqualFold(name, "WindowMode") {
				if _, scalarOK := settingRawValue(value); scalarOK {
					return section, name, value, true
				}
			}
		}
	}
	return "", "", nil, false
}

// DetectMayhemWindowModeFromLCU 只读查询 LCU /lol-game-settings/v1/game-settings 中的 General.WindowMode。
// 不会执行任何写入；请求失败或字段缺失/无效时返回 ok=false。
func DetectMayhemWindowModeFromLCU(ctx context.Context, client *LCUClient) (string, int, bool) {
	if client == nil {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	var payload json.RawMessage
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-game-settings/v1/game-settings", nil, &payload); err != nil {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	_, _, val, ok := windowModeSetting(decodeLCUSettings(payload))
	if !ok {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	text, ok := settingRawValue(val)
	if !ok {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	raw, ok := ParseMayhemWindowModeRaw(text)
	if !ok {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	return MayhemWindowModeFromRaw(raw), raw, true
}

// CurrentMayhemRuntimeState 聚合当前海斗助手窗口模式与运行态：
// 优先以 LCU General.WindowMode 为权威配置值，未连接或缺失时回退至只读 Win32 游戏窗口探测。
func (a *app) CurrentMayhemRuntimeState(ctx context.Context) MayhemRuntimeState {
	recognizerState, overlayMode := currentMayhemRecognizerAndOverlay(a)
	state := MayhemRuntimeState{
		WindowMode:          MayhemWindowModeUnknown,
		WindowModeRaw:       MayhemWindowModeRawUnknown,
		ExclusiveFullscreen: false,
		RecognizerState:     recognizerState,
		OverlayMode:         overlayMode,
	}

	if client, _, err := a.gameplayClient(); err == nil && client != nil {
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		mode, raw, ok := DetectMayhemWindowModeFromLCU(readCtx, client)
		cancel()
		if ok {
			state.WindowMode = mode
			state.WindowModeRaw = raw
			state.ExclusiveFullscreen = raw == MayhemWindowModeRawFullscreen
			return state
		}
	}

	if gameWin, ok := ProbeLeagueGameWindow(); ok && gameWin.WindowMode != MayhemWindowModeUnknown {
		state.WindowMode = gameWin.WindowMode
		state.WindowModeRaw = gameWin.WindowModeRaw
		state.ExclusiveFullscreen = gameWin.ExclusiveFullscreen
	}
	return state
}

// handleMayhemRuntimeState 处理 GET /api/mayhem/runtime-state（只读，供懒加载 mayhem-live.js 按需读取）。
func (a *app) handleMayhemRuntimeState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeMayhemJSONError(w, http.StatusMethodNotAllowed, "methodNotAllowed")
		return
	}
	respondJSON(w, a.CurrentMayhemRuntimeState(r.Context()))
}

func isMayhemInGamePhase(phase string) bool {
	switch strings.TrimSpace(phase) {
	case "InProgress", "Reconnect", "GameStart":
		return true
	default:
		return false
	}
}

func decodeMayhemEmptyJSONObject(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, 4096)
	defer limited.Close()
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var empty struct{}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&empty); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing tokens")
	}
	return nil
}

// handleMayhemWindowModeBorderless 处理 POST /api/mayhem/window-mode/borderless。
// 严格仅由用户在对局页显式点击触发，绝不接入任何阶段监听或后台自动触发器。
func (a *app) handleMayhemWindowModeBorderless(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeMayhemJSONError(w, http.StatusMethodNotAllowed, "methodNotAllowed")
		return
	}
	if err := decodeMayhemEmptyJSONObject(w, r); err != nil {
		writeMayhemJSONError(w, http.StatusBadRequest, "invalidRequest")
		return
	}
	if mayhemLicenseSideEffectFn(a, r.Context()) != nil {
		a.recordDiagnostic(map[string]any{
			"event":  "mayhem_window_mode_borderless",
			"result": "license_invalid",
		})
		writeMayhemJSONError(w, http.StatusForbidden, "licenseInvalid")
		return
	}

	client, _, err := a.gameplayClient()
	if err != nil || client == nil {
		a.recordDiagnostic(map[string]any{
			"event":  "mayhem_window_mode_borderless",
			"result": "client_unavailable",
		})
		writeMayhemJSONError(w, http.StatusConflict, "clientUnavailable")
		return
	}

	a.gameSettingsWriteMu.Lock()
	defer a.gameSettingsWriteMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if mayhemLicenseSideEffectFn(a, ctx) != nil {
		a.recordDiagnostic(map[string]any{
			"event":  "mayhem_window_mode_borderless",
			"result": "license_invalid",
		})
		writeMayhemJSONError(w, http.StatusForbidden, "licenseInvalid")
		return
	}
	latestClient, _, latestErr := a.gameplayClient()
	if latestErr != nil || latestClient != client {
		a.recordDiagnostic(map[string]any{
			"event":  "mayhem_window_mode_borderless",
			"result": "client_unavailable",
		})
		writeMayhemJSONError(w, http.StatusConflict, "clientUnavailable")
		return
	}

	stillConnected := func() bool {
		if ctx.Err() != nil || mayhemLicenseSideEffectFn(a, ctx) != nil {
			return false
		}
		cur, _, curErr := a.gameplayClient()
		return curErr == nil && cur == client
	}

	event := map[string]any{
		"event":                "mayhem_window_mode_borderless",
		"result":               "failed",
		"lcu_before":           "unknown",
		"lcu_after":            "unknown",
		"save_called":          false,
		"save_result":          "",
		"effective_next_game":  false,
		"in_game_phase":        false,
		"game_process_running": false,
		"file_result":          "unchanged",
		"file_skipped":         "",
	}
	defer func() { a.recordDiagnostic(event) }()

	// 步骤 1：读取 LCU 当前游戏设置，定位 General.WindowMode 并保留原值类型。
	var payload json.RawMessage
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-game-settings/v1/game-settings", nil, &payload); err != nil {
		event["result"] = "lcu_read_failed"
		writeMayhemJSONError(w, http.StatusBadGateway, "lcuReadFailed")
		return
	}
	targetText := strconv.Itoa(MayhemWindowModeRawBorderless)
	section, name, oldVal, exists := windowModeSetting(decodeLCUSettings(payload))
	if exists {
		if rawText, ok := settingRawValue(oldVal); ok {
			if parsed, ok := ParseMayhemWindowModeRaw(rawText); ok {
				event["lcu_before"] = strconv.Itoa(parsed)
				event["lcu_after"] = strconv.Itoa(parsed)
			}
		}
	} else {
		section = "General"
		name = "WindowMode"
	}

	saved := true
	if exists && settingMatches(targetText, oldVal) {
		// LCU 已为无边框（2），跳过无意义 PATCH。
		event["lcu_after"] = targetText
	} else {
		var replacement any = json.Number(targetText)
		if exists {
			converted, ok := settingFromFile(targetText, oldVal)
			if !ok {
				event["result"] = "lcu_unsupported_type"
				writeMayhemJSONError(w, http.StatusBadGateway, "lcuPatchFailed")
				return
			}
			replacement = converted
		}
		if !stillConnected() {
			event["result"] = "client_unavailable"
			writeMayhemJSONError(w, http.StatusConflict, "clientUnavailable")
			return
		}
		// 步骤 2：仅发送单字段 PATCH，严禁整包覆盖其他设置。
		patch := map[string]map[string]any{section: {name: replacement}}
		if err := client.RequestJSON(ctx, http.MethodPatch, "/lol-game-settings/v1/game-settings", patch, nil); err != nil {
			event["result"] = "lcu_patch_failed"
			writeMayhemJSONError(w, http.StatusBadGateway, "lcuPatchFailed")
			return
		}
		// 步骤 3：回读校验，确认 LCU 侧 General.WindowMode 确实已变为 2。
		var verified json.RawMessage
		if err := client.RequestJSON(ctx, http.MethodGet, "/lol-game-settings/v1/game-settings", nil, &verified); err != nil {
			event["result"] = "lcu_verify_failed"
			writeMayhemJSONError(w, http.StatusBadGateway, "lcuVerifyFailed")
			return
		}
		_, _, actual, verifiedExists := windowModeSetting(decodeLCUSettings(verified))
		if verifiedExists {
			if rawText, ok := settingRawValue(actual); ok {
				if parsed, ok := ParseMayhemWindowModeRaw(rawText); ok {
					event["lcu_after"] = strconv.Itoa(parsed)
				}
			}
		}
		if !verifiedExists || !settingMatches(targetText, actual) {
			event["result"] = "lcu_verify_failed"
			writeMayhemJSONError(w, http.StatusBadGateway, "lcuVerifyFailed")
			return
		}
		// 步骤 4：复用 saveLCUGameSettings 通知 LCU 持久化保存。
		called, saveResult, saveErr := saveLCUGameSettings(ctx, client, stillConnected)
		event["save_called"] = called
		event["save_result"] = saveResult
		if saveErr != nil {
			event["result"] = "lcu_save_failed"
			writeMayhemJSONError(w, http.StatusBadGateway, "lcuSaveFailed")
			return
		}
		saved = saveResult != "unsupported"
	}

	// 步骤 5：判定当前是否处于对局中或游戏进程运行中；局内严禁改写本地磁盘配置文件。
	var phase string
	phaseKnown := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase) == nil
	inGamePhase := phaseKnown && isMayhemInGamePhase(phase)
	procRunning, procErr := mayhemGameProcessRunningFn()
	gameRunning := procErr == nil && procRunning
	effectiveNextGame := inGamePhase || gameRunning

	event["in_game_phase"] = inGamePhase
	event["game_process_running"] = gameRunning
	event["effective_next_game"] = effectiveNextGame

	switch {
	case inGamePhase:
		event["file_skipped"] = "in_game"
	case gameRunning:
		event["file_skipped"] = "game_running"
	case procErr != nil:
		event["file_skipped"] = "process_check_unavailable"
	case !phaseKnown:
		event["file_skipped"] = "phase_unknown"
	default:
		// 仅在明确确认不在局内且游戏进程未运行时，尝试同步未锁定的本地配置文件。
		fileResult := syncMayhemBorderlessDiskFiles(ctx, client, func() bool {
			if !stillConnected() {
				return false
			}
			active, err := mayhemGameProcessRunningFn()
			return err == nil && !active
		})
		event["file_result"] = fileResult
		if fileResult == "read_only" {
			event["file_skipped"] = "read_only"
		}
	}

	event["result"] = "ok"
	respondJSON(w, MayhemWindowModeBorderlessResponse{
		WindowMode:        MayhemWindowModeBorderless,
		WindowModeRaw:     MayhemWindowModeRawBorderless,
		EffectiveNextGame: effectiveNextGame,
		Saved:             saved,
	})
}

// syncMayhemBorderlessDiskFiles 在游戏未运行时同步 PersistedSettings.json 与 game.cfg 中的 General.WindowMode 为 2。
// 复用 locateGameSettings / safeSettingsFile / settingsWatchNoSymlinks；遇只读锁定直接跳过，绝不强行解除只读属性。
func syncMayhemBorderlessDiskFiles(ctx context.Context, client *LCUClient, safeToWrite func() bool) string {
	if !safeToWrite() {
		return "unchanged"
	}
	location, err := locateGameSettings(ctx, client)
	if err != nil {
		return "not_found"
	}
	results := map[string]bool{}
	for _, name := range []string{"PersistedSettings.json", "game.cfg"} {
		fileLoc := location
		fileLoc.file = filepath.Join(location.configRoot, name)
		res := applyWindowModeFileNoUnlock(fileLoc, MayhemWindowModeRawBorderless, safeToWrite)
		results[res] = true
	}
	for _, order := range []string{"write_failed", "read_only", "not_found", "ok", "unchanged"} {
		if results[order] {
			return order
		}
	}
	return "unchanged"
}

// applyWindowModeFileNoUnlock 对单个设置文件执行单值原子替换与回读校验；若文件为只读锁定则直接跳过返回 read_only。
func applyWindowModeFileNoUnlock(location settingsLocation, target int, safeToWrite func() bool) string {
	if !settingsWatchNoSymlinks(location, location.file) {
		return "write_failed"
	}
	file, info, err := safeSettingsFile(location)
	if os.IsNotExist(err) {
		return "not_found"
	}
	if err != nil || info.Size() > 256<<10 {
		return "write_failed"
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "write_failed"
	}
	next, _, err := replaceWindowModeBytes(data, strings.EqualFold(filepath.Ext(file), ".json"), target)
	if err != nil {
		return "write_failed"
	}
	if bytes.Equal(data, next) {
		return "unchanged"
	}
	// 只读锁定时明确跳过，绝不强行解除用户设置的只读属性。
	if gameSettingsReadOnly(file, info) {
		return "read_only"
	}
	if !safeToWrite() {
		return "write_failed"
	}
	temp, err := os.CreateTemp(filepath.Dir(file), ".deep-legends-window-mode-*")
	if err != nil {
		return "write_failed"
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		_ = temp.Close()
		return "write_failed"
	}
	if _, err := temp.Write(next); err != nil {
		_ = temp.Close()
		return "write_failed"
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "write_failed"
	}
	if err := temp.Close(); err != nil {
		return "write_failed"
	}

	// 原子替换前二次校验链接路径、文件身份、只读状态与原文未变更。
	if !safeToWrite() {
		return "write_failed"
	}
	_, current, err := safeSettingsFile(location)
	stable, readErr := os.ReadFile(file)
	if err != nil || readErr != nil || !settingsWatchNoSymlinks(location, location.file) || !os.SameFile(info, current) || gameSettingsReadOnly(file, current) || !bytes.Equal(stable, data) {
		return "write_failed"
	}
	if os.Rename(tempName, file) != nil {
		return "write_failed"
	}
	verified, readErr := os.ReadFile(file)
	if readErr != nil || !settingsWatchNoSymlinks(location, location.file) || !bytes.Equal(verified, next) {
		return "write_failed"
	}
	return "ok"
}

func windowModeJSONValueSpan(root *cameraJSONSpan) (*cameraJSONSpan, error) {
	var found []*cameraJSONSpan
	var walk func(*cameraJSONSpan, string)
	walk = func(n *cameraJSONSpan, prefix string) {
		if n.object != nil {
			if nameNode := n.object["name"]; nameNode != nil {
				name, _ := nameNode.value.(string)
				if strings.EqualFold(name, "Game.cfg") || strings.EqualFold(name, "Input.ini") {
					prefix = name
				} else {
					prefix = strings.Trim(prefix+"."+name, ".")
				}
				if value := n.object["value"]; value != nil {
					if strings.EqualFold(prefix, "Game.cfg.General.WindowMode") || strings.EqualFold(prefix, "General.WindowMode") {
						found = append(found, value)
					}
					return
				}
			}
			for key, child := range n.object {
				if key == "name" || key == "description" {
					continue
				}
				path := strings.Trim(prefix+"."+key, ".")
				if key == "files" || key == "sections" || key == "settings" {
					path = prefix
				}
				if (strings.EqualFold(path, "Game.cfg.General.WindowMode") || strings.EqualFold(path, "General.WindowMode")) && child.object == nil && child.array == nil {
					found = append(found, child)
				} else {
					walk(child, path)
				}
			}
		}
		for _, child := range n.array {
			walk(child, prefix)
		}
	}
	walk(root, "")
	if len(found) != 1 {
		return nil, errors.New("window mode setting missing or ambiguous")
	}
	return found[0], nil
}

// replaceWindowModeBytes 仅替换 PersistedSettings.json 或 game.cfg 中的 General.WindowMode 单值，
// 完整保留其余所有字节（缩进、CRLF、注释与其它配置项）。
func replaceWindowModeBytes(data []byte, isJSON bool, target int) ([]byte, string, error) {
	if target < MayhemWindowModeRawFullscreen || target > MayhemWindowModeRawBorderless {
		return nil, "", errors.New("invalid target window mode")
	}
	start, end := -1, -1
	before := ""
	replacement := strconv.Itoa(target)
	if isJSON {
		tree, err := cameraJSONTree(data)
		if err != nil {
			return nil, "", err
		}
		node, err := windowModeJSONValueSpan(tree)
		if err != nil {
			return nil, "", err
		}
		start, end = node.start, node.end
		switch value := node.value.(type) {
		case string:
			before = value
			quoted, _ := json.Marshal(replacement)
			replacement = string(quoted)
		case json.Number:
			before = string(value)
		default:
			return nil, "", errors.New("window mode setting is not numeric")
		}
	} else {
		section := ""
		offset := 0
		for _, line := range strings.SplitAfter(string(data), "\n") {
			trimmed := strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
			if strings.HasPrefix(trimmed, "[") && strings.Contains(trimmed, "]") {
				section = strings.TrimSpace(strings.SplitN(trimmed[1:], "]", 2)[0])
			}
			if strings.EqualFold(section, "General") {
				equal := strings.IndexByte(line, '=')
				if equal >= 0 && strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(line[:equal], "\ufeff")), "WindowMode") {
					if start >= 0 {
						return nil, "", errors.New("duplicate window mode setting")
					}
					left := equal + 1
					for left < len(line) && (line[left] == ' ' || line[left] == '\t') {
						left++
					}
					right := left
					for right < len(line) && line[right] >= '0' && line[right] <= '9' {
						right++
					}
					remainder := strings.TrimSpace(line[right:])
					if right == left || (remainder != "" && !strings.HasPrefix(remainder, ";") && !strings.HasPrefix(remainder, "#")) {
						return nil, "", errors.New("invalid window mode value")
					}
					start, end = offset+left, offset+right
					before = line[left:right]
				}
			}
			offset += len(line)
		}
	}
	parsedBefore, ok := ParseMayhemWindowModeRaw(before)
	if start < 0 || !ok {
		return nil, "", errors.New("window mode value unavailable")
	}
	out := append([]byte(nil), data[:start]...)
	out = append(out, []byte(replacement)...)
	out = append(out, data[end:]...)
	return out, strconv.Itoa(parsedBefore), nil
}
