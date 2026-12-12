package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSettingsLockRejectsUnverifiedResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		locked  bool
		missing bool
	}{
		{name: "lock-reverted", locked: true},
		{name: "unlock-reverted"},
		{name: "lock-file-missing", locked: true, missing: true},
		{name: "unlock-file-missing", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			settingsFile := filepath.Join(base, "Game", "Config", "PersistedSettings.json")
			if err := os.MkdirAll(filepath.Dir(settingsFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsFile, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			// Restore writability before TempDir cleanup, including on Windows.
			t.Cleanup(func() { _ = os.Chmod(settingsFile, 0o600) })
			if !tc.locked {
				if err := os.Chmod(settingsFile, 0o444); err != nil {
					t.Fatal(err)
				}
			}
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data-store/v1/install-dir":
					if reads.Add(1) == 2 {
						// Deterministically undo chmod before the handler reads back
						// the file. No sleeps, global hooks, or production test seams.
						mode := os.FileMode(0o444)
						if tc.locked || tc.missing {
							mode = 0o600
						}
						if err := os.Chmod(settingsFile, mode); err != nil {
							t.Errorf("revert permissions: %v", err)
						}
						if tc.missing {
							if err := os.Remove(settingsFile); err != nil {
								t.Errorf("remove settings: %v", err)
							}
						}
					}
					_ = json.NewEncoder(w).Encode(filepath.Join(base, "LeagueClient"))
				case "/riotclient/ux-state":
					_ = json.NewEncoder(w).Encode("Running")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &LCUClient{baseURL: server.URL, token: "test-token", http: server.Client(), region: "TENCENT", platformProbe: true}
			a := &app{connected: true, lcu: client}
			payload := `{"locked":false}`
			if tc.locked {
				payload = `{"locked":true}`
			}
			recorder := httptest.NewRecorder()
			a.handleSettingsLock(recorder, httptest.NewRequest(http.MethodPost, "/api/rig/settings-lock", strings.NewReader(payload)))
			if reads.Load() != 2 {
				t.Fatalf("install-dir reads = %d, want initial lookup and verification", reads.Load())
			}
			if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "未生效或无法确认") {
				t.Fatalf("unverified state response = %d %s, want 503 verification failure", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestT31LocateGameSettingsCachesPerClientAndInvalidatesOnChange(t *testing.T) {
	base := t.TempDir()
	installDir := filepath.Join(base, "LeagueClient")
	var reads atomic.Int32
	var failNext atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data-store/v1/install-dir":
			reads.Add(1)
			if failNext.Swap(false) {
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(installDir)
		case "/riotclient/ux-state":
			_ = json.NewEncoder(w).Encode("Running")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client1 := &LCUClient{baseURL: server.URL, port: 20001, token: "t1", http: server.Client(), platformProbe: true}

	// 1. 失败结果不得写入缓存，重试成功后再缓存。
	failNext.Store(true)
	if _, err := locateGameSettings(context.Background(), client1); err == nil {
		t.Fatal("expected first install-dir error")
	}
	if reads.Load() != 1 {
		t.Fatalf("reads after error = %d, want 1", reads.Load())
	}

	// 2. 同一客户端连接内连续调用 locateGameSettings 与 readRigStatus 均命中缓存，仅拉取 1 次。
	loc1, err := locateGameSettings(context.Background(), client1)
	if err != nil {
		t.Fatal(err)
	}
	if loc1.configRoot != filepath.Join(installDir, "Config") {
		t.Fatalf("initial configRoot = %s", loc1.configRoot)
	}
	if _, err := locateGameSettings(context.Background(), client1); err != nil {
		t.Fatal(err)
	}
	_ = readRigStatus(context.Background(), client1)
	if reads.Load() != 2 {
		t.Fatalf("cached reads = %d, want 2 (1 failed + 1 cached)", reads.Load())
	}

	// 3. region 后续探测为 TENCENT 时，命中 installRoot 缓存且实时算出 Game/Config 路径。
	client1.mu.Lock()
	client1.region = "TENCENT"
	client1.mu.Unlock()
	locTencent, err := locateGameSettings(context.Background(), client1)
	if err != nil {
		t.Fatal(err)
	}
	if locTencent.configRoot != filepath.Join(base, "Game", "Config") || reads.Load() != 2 {
		t.Fatalf("tencent path=%s reads=%d", locTencent.configRoot, reads.Load())
	}

	// 4. 客户端端口变化或新建客户端连接（重连/重启）时，缓存自动失效并重新查询。
	client1.mu.Lock()
	client1.port = 20002
	client1.mu.Unlock()
	if _, err := locateGameSettings(context.Background(), client1); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 3 {
		t.Fatalf("port change should invalidate cache: reads=%d", reads.Load())
	}

	client2 := &LCUClient{baseURL: server.URL, port: 20003, token: "t2", http: server.Client(), region: "TENCENT", platformProbe: true}
	if _, err := locateGameSettings(context.Background(), client2); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 4 {
		t.Fatalf("new client should miss cache: reads=%d", reads.Load())
	}
	if _, err := locateGameSettings(context.Background(), client2); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 4 {
		t.Fatalf("second read on client2 should hit cache: reads=%d", reads.Load())
	}
}

func TestT31RigStatusUsesCacheAndSettingsLockForcesRefreshBeforeWrite(t *testing.T) {
	base1 := t.TempDir()
	base2 := t.TempDir()
	setupSettings := func(base string) string {
		file := filepath.Join(base, "Game", "Config", "PersistedSettings.json")
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(file, 0o600) })
		return file
	}
	file1 := setupSettings(base1)
	file2 := setupSettings(base2)

	var mu sync.Mutex
	currentInstallDir := filepath.Join(base1, "LeagueClient")
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data-store/v1/install-dir":
			reads.Add(1)
			mu.Lock()
			dir := currentInstallDir
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(dir)
		case "/riotclient/ux-state":
			_ = json.NewEncoder(w).Encode("Running")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, port: 21001, token: "lock-test", http: server.Client(), region: "TENCENT", platformProbe: true}
	a := &app{connected: true, lcu: client}

	// 1. 只读 handleRigStatus 首次拉取并缓存，第二次默认走缓存，带 refresh=1 时按需强制刷新。
	rec1 := httptest.NewRecorder()
	a.handleRigStatus(rec1, httptest.NewRequest(http.MethodGet, "/api/rig/status", nil))
	if rec1.Code != http.StatusOK || reads.Load() != 1 {
		t.Fatalf("first rig status: code=%d reads=%d", rec1.Code, reads.Load())
	}
	rec2 := httptest.NewRecorder()
	a.handleRigStatus(rec2, httptest.NewRequest(http.MethodGet, "/api/rig/status", nil))
	if rec2.Code != http.StatusOK || reads.Load() != 1 {
		t.Fatalf("second rig status should reuse cache: code=%d reads=%d", rec2.Code, reads.Load())
	}
	recRefresh := httptest.NewRecorder()
	a.handleRigStatus(recRefresh, httptest.NewRequest(http.MethodGet, "/api/rig/status?refresh=1", nil))
	if recRefresh.Code != http.StatusOK || reads.Load() != 2 {
		t.Fatalf("rig status with refresh=1 should bypass cache: code=%d reads=%d", recRefresh.Code, reads.Load())
	}

	// 2. 缓存中仍指向 base1；此时服务端返回的新安装目录变为 base2，
	// 调用 handleSettingsLock 必须在写文件前强制刷新（forceRefresh=true）并写后核实，共新增 2 次查询，且锁定的是 file2 而非旧缓存的 file1。
	mu.Lock()
	currentInstallDir = filepath.Join(base2, "LeagueClient")
	mu.Unlock()
	lockRec := httptest.NewRecorder()
	a.handleSettingsLock(lockRec, httptest.NewRequest(http.MethodPost, "/api/rig/settings-lock", strings.NewReader(`{"locked":true}`)))
	if lockRec.Code != http.StatusOK {
		t.Fatalf("settings-lock failed: code=%d body=%s", lockRec.Code, lockRec.Body.String())
	}
	if reads.Load() != 4 {
		t.Fatalf("handleSettingsLock should force refresh before and after chmod: reads=%d, want 4", reads.Load())
	}
	info1, err := os.Stat(file1)
	if err != nil {
		t.Fatal(err)
	}
	info2, err := os.Stat(file2)
	if err != nil {
		t.Fatal(err)
	}
	if gameSettingsReadOnly(file1, info1) {
		t.Fatal("stale cached file1 must not be modified")
	}
	if !gameSettingsReadOnly(file2, info2) {
		t.Fatal("freshly located file2 should be locked read-only")
	}
}
