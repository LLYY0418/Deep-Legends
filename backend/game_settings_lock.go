package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"weak"
)

type cachedInstallDirEntry struct {
	client      weak.Pointer[LCUClient]
	baseURL     string
	port        int
	installRoot string
}

// 按客户端连接缓存 /data-store/v1/install-dir 返回的安装根目录，避免同一连接内反复触发 300-460ms 慢查询；
// 连接切换、客户端重启（新 *LCUClient 或 baseURL/port 变更）时缓存自动失效，且弱引用不阻碍 GC。
var installDirCache struct {
	mu      sync.Mutex
	entries []cachedInstallDirEntry
}

func installDirClientIdentity(client *LCUClient) (string, int) {
	client.mu.RLock()
	baseURL, port := client.baseURL, client.port
	client.mu.RUnlock()
	return baseURL, port
}

func loadCachedInstallRoot(client *LCUClient) (string, bool) {
	if client == nil {
		return "", false
	}
	baseURL, port := installDirClientIdentity(client)
	installDirCache.mu.Lock()
	defer installDirCache.mu.Unlock()
	for _, entry := range installDirCache.entries {
		if entry.client.Value() == client && entry.baseURL == baseURL && entry.port == port {
			return entry.installRoot, true
		}
	}
	return "", false
}

func storeCachedInstallRoot(client *LCUClient, installRoot string) {
	if client == nil || installRoot == "" {
		return
	}
	baseURL, port := installDirClientIdentity(client)
	installDirCache.mu.Lock()
	defer installDirCache.mu.Unlock()
	kept := installDirCache.entries[:0]
	for _, existing := range installDirCache.entries {
		v := existing.client.Value()
		if v == nil || v == client {
			continue
		}
		kept = append(kept, existing)
	}
	if len(kept) >= 8 {
		kept = kept[len(kept)-7:]
	}
	installDirCache.entries = append(kept, cachedInstallDirEntry{
		client:      weak.Make(client),
		baseURL:     baseURL,
		port:        port,
		installRoot: installRoot,
	})
}

type rigStatus struct {
	CameraMode     string `json:"cameraMode"`
	Connected      bool   `json:"connected"`
	Region         string `json:"region,omitempty"`
	Platform       string `json:"platform,omitempty"`
	InstallRoot    string `json:"installRoot,omitempty"`
	ConfigRoot     string `json:"configRoot,omitempty"`
	SettingsFile   string `json:"settingsFile,omitempty"`
	SettingsKnown  bool   `json:"settingsKnown"`
	SettingsLocked bool   `json:"settingsLocked"`
	UXState        string `json:"uxState,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type settingsLocation struct {
	installRoot string
	configRoot  string
	file        string
	allowedRoot string
}

var errUnsafeSettingsFile = errors.New("设置文件不可安全操作")

// locateGameSettings 定位客户端设置目录，默认复用当前连接缓存（仅限只读路径使用）；
// 任何往客户端目录写文件、删文件或改权限的路径必须调用 locateGameSettingsWithRefresh(ctx, client, true) 强制刷新。
func locateGameSettings(ctx context.Context, client *LCUClient) (settingsLocation, error) {
	return locateGameSettingsWithRefresh(ctx, client, false)
}

func locateGameSettingsWithRefresh(ctx context.Context, client *LCUClient, forceRefresh bool) (settingsLocation, error) {
	if client == nil {
		return settingsLocation{}, errors.New("未连接英雄联盟客户端")
	}
	installRoot := ""
	if !forceRefresh {
		installRoot, _ = loadCachedInstallRoot(client)
	}
	if installRoot == "" {
		var payload any
		if err := client.RequestJSON(ctx, http.MethodGet, "/data-store/v1/install-dir", nil, &payload); err != nil {
			return settingsLocation{}, errors.New("无法定位安装目录")
		}
		switch typed := payload.(type) {
		case string:
			installRoot = strings.TrimSpace(typed)
		case map[string]any:
			installRoot = anyString(typed, "installDir", "path", "directory")
		}
		if installRoot == "" {
			return settingsLocation{}, errors.New("无法定位安装目录")
		}
		installRoot = filepath.Clean(installRoot)
		storeCachedInstallRoot(client, installRoot)
	}
	// 根据当前最新的 region 实时计算配置路径，避免连接初期 region 尚未探测完成时锁死旧路径。
	region, _ := client.platformInfo()
	configRoot := filepath.Join(installRoot, "Config")
	allowedRoot := installRoot
	if strings.EqualFold(region, "TENCENT") {
		allowedRoot = filepath.Clean(filepath.Join(installRoot, ".."))
		configRoot = filepath.Join(allowedRoot, "Game", "Config")
	}
	location := settingsLocation{
		installRoot: installRoot,
		configRoot:  filepath.Clean(configRoot),
		file:        filepath.Clean(filepath.Join(configRoot, "PersistedSettings.json")),
		allowedRoot: filepath.Clean(allowedRoot),
	}
	if !pathWithin(location.allowedRoot, location.file) {
		return settingsLocation{}, errors.New("设置文件路径超出客户端安装目录")
	}
	return location, nil
}

func pathWithin(root, target string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil || relative == ".." || filepath.IsAbs(relative) {
		return false
	}
	return !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func safeSettingsFile(location settingsLocation) (string, os.FileInfo, error) {
	if !pathWithin(location.allowedRoot, location.file) {
		return "", nil, errUnsafeSettingsFile
	}
	entry, err := os.Lstat(location.file)
	if err != nil {
		return "", nil, err
	}
	if !entry.Mode().IsRegular() || entry.Mode()&os.ModeSymlink != 0 {
		return "", nil, errUnsafeSettingsFile
	}
	resolvedRoot, err := filepath.EvalSymlinks(location.allowedRoot)
	if err != nil {
		return "", nil, err
	}
	resolvedFile, err := filepath.EvalSymlinks(location.file)
	if err != nil {
		return "", nil, err
	}
	if !pathWithin(resolvedRoot, resolvedFile) {
		return "", nil, errUnsafeSettingsFile
	}
	info, err := os.Stat(resolvedFile)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errUnsafeSettingsFile
	}
	return resolvedFile, info, nil
}

func readRigStatus(ctx context.Context, client *LCUClient) rigStatus {
	return readRigStatusWithRefresh(ctx, client, false)
}

func readRigStatusWithRefresh(ctx context.Context, client *LCUClient, forceRefresh bool) rigStatus {
	status := rigStatus{}
	if client == nil {
		status.Reason = "未连接英雄联盟客户端"
		return status
	}
	status.Connected = true
	status.Region, status.Platform = client.platformInfo()
	location, err := locateGameSettingsWithRefresh(ctx, client, forceRefresh)
	if err != nil {
		status.Reason = err.Error()
	} else {
		status.InstallRoot = location.installRoot
		status.ConfigRoot = location.configRoot
		status.SettingsFile = location.file
		_, info, statErr := safeSettingsFile(location)
		if statErr == nil {
			status.SettingsKnown = true
			status.SettingsLocked = gameSettingsReadOnly(location.file, info)
		} else if !errors.Is(statErr, errUnsafeSettingsFile) {
			status.Reason = "设置文件尚未生成或无法读取"
		} else {
			status.Reason = "设置文件不是可操作的普通文件"
		}
	}
	var ux any
	if err := client.RequestJSON(ctx, http.MethodGet, "/riotclient/ux-state", nil, &ux); err == nil {
		switch typed := ux.(type) {
		case string:
			status.UXState = strings.TrimSpace(typed)
		case map[string]any:
			status.UXState = anyString(typed, "state", "phase")
		}
	}
	return status
}

func (a *app) handleRigStatus(w http.ResponseWriter, r *http.Request) {
	client, _, err := a.gameplayClient()
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "rig_status_read", "result": "not-connected", "settings_locked": false, "path_kind": ""})
		respondJSON(w, rigStatus{Reason: "未连接英雄联盟客户端", CameraMode: a.cameraModePreference()})
		return
	}
	// 只读状态查询默认复用当前连接的安装目录缓存；显式传入 refresh 参数时按需强制刷新。
	refreshParam := strings.TrimSpace(r.URL.Query().Get("refresh"))
	forceRefresh := refreshParam == "1" || strings.EqualFold(refreshParam, "true")
	status := readRigStatusWithRefresh(r.Context(), client, forceRefresh)
	status.CameraMode = a.cameraModePreference()
	result := "ok"
	if status.InstallRoot == "" {
		result = "locate-failed"
	}
	a.recordDiagnostic(map[string]any{"event": "rig_status_read", "result": result, "settings_locked": status.SettingsLocked, "path_kind": settingsWatchPathKind(settingsLocation{installRoot: status.InstallRoot}, status.SettingsFile)})
	respondJSON(w, status)
}

func (a *app) handleSettingsLock(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Locked bool `json:"locked"`
	}
	if err := decodeJSONRequest(r, &request, 4096); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client, _, err := a.gameplayClient()
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "not-connected", "settings_locked": false, "path_kind": ""})
		http.Error(w, "未连接英雄联盟客户端", http.StatusConflict)
		return
	}
	// 修改设置文件只读权限前先强制刷新安装目录，避免写文件前使用缓存路径。
	location, err := locateGameSettingsWithRefresh(r.Context(), client, true)
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "locate-failed", "settings_locked": false, "path_kind": ""})
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	resolvedFile, infoBefore, err := safeSettingsFile(location)
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "unsafe-file", "settings_locked": false, "path_kind": settingsWatchPathKind(location, location.file)})
		http.Error(w, "设置文件不可安全操作", http.StatusUnprocessableEntity)
		return
	}
	beforeLocked := gameSettingsReadOnly(resolvedFile, infoBefore)
	mode := os.FileMode(0o644)
	if request.Locked {
		mode = 0o444
	}
	if a.licenseSideEffect(r.Context()) != nil {
		http.Error(w, "软件授权已失效", http.StatusForbidden)
		return
	}
	if err := os.Chmod(resolvedFile, mode); err != nil {
		a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "failed", "settings_locked": beforeLocked, "path_kind": settingsWatchPathKind(location, location.file)})
		http.Error(w, "无法修改设置文件只读状态", http.StatusServiceUnavailable)
		return
	}
	// 修改只读权限后强制新鲜核实一次安装目录与文件状态，同时刷新缓存。
	status := readRigStatusWithRefresh(r.Context(), client, true)
	status.CameraMode = a.cameraModePreference()
	// Do not report success if the filesystem did not retain the requested state.
	if !status.SettingsKnown || status.SettingsLocked != request.Locked {
		a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "verify-failed", "settings_locked": status.SettingsLocked, "path_kind": settingsWatchPathKind(location, location.file)})
		http.Error(w, "设置文件只读状态未生效或无法确认，请刷新后重试", http.StatusServiceUnavailable)
		return
	}
	a.recordDiagnostic(map[string]any{"event": "rig_maintenance", "action": "settings-lock", "result": "ok", "settings_locked": status.SettingsLocked, "path_kind": settingsWatchPathKind(location, location.file)})
	a.queueSettingsLockSnapshot(client, location, beforeLocked)
	respondJSON(w, status)
}
