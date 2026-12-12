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

func TestT31WritePathsForceRefreshInstallDirOnChange(t *testing.T) {
	// 构造带动态 /data-store/v1/install-dir 返回值的模拟 LCU 服务与客户端，便于先预热旧目录缓存再切换为新目录。
	newDynamicLCU := func(t *testing.T, initialDir string, region string, port int, extra http.HandlerFunc) (*LCUClient, func(string), *atomic.Int32) {
		t.Helper()
		var mu sync.Mutex
		currentDir := initialDir
		var reads atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/data-store/v1/install-dir" {
				reads.Add(1)
				mu.Lock()
				dir := currentDir
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(dir)
				return
			}
			if extra != nil {
				extra(w, r)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(server.Close)
		client := &LCUClient{
			baseURL:       server.URL,
			port:          port,
			token:         "t31-write-refresh",
			http:          server.Client(),
			region:        region,
			platformProbe: true,
		}
		setDir := func(next string) {
			mu.Lock()
			currentDir = next
			mu.Unlock()
		}
		return client, setDir, &reads
	}

	t.Run("recommended-item-set", func(t *testing.T) {
		makeTencentInstall := func(t *testing.T) (string, string) {
			t.Helper()
			root := t.TempDir()
			clientDir := filepath.Join(root, "LeagueClient")
			gameDir := filepath.Join(root, "Game")
			for _, d := range []string{clientDir, gameDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(gameDir, "League of Legends.exe"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			return clientDir, gameDir
		}
		oldClientDir, oldGameDir := makeTencentInstall(t)
		newClientDir, newGameDir := makeTencentInstall(t)

		client, setDir, reads := newDynamicLCU(t, oldClientDir, "TENCENT", 22001, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/lol-item-sets/v1/item-sets/") {
				_ = json.NewEncoder(w).Encode(map[string]any{"itemSets": []any{}})
				return
			}
			http.NotFound(w, r)
		})

		// 1. 只读路径先预热缓存为旧安装目录，并验证二次只读命中缓存。
		if loc, err := locateGameSettings(context.Background(), client); err != nil || loc.installRoot != oldClientDir {
			t.Fatalf("warm cache failed: loc=%+v err=%v", loc, err)
		}
		if _, err := locateGameSettings(context.Background(), client); err != nil || reads.Load() != 1 {
			t.Fatalf("expected cache hit before switch: reads=%d err=%v", reads.Load(), err)
		}

		// 2. 安装目录切换为新目录后执行出装方案写盘：必须强制刷新并落盘到新目录，旧目录不得被写入。
		setDir(newClientDir)
		uid, _, stats, err := applyRecommendedItemSet(
			context.Background(),
			client,
			Summoner{SummonerID: 7, AccountID: 12},
			gameplayItemSetApplyRequest{ChampionID: 13, Position: "middle"},
			nil,
			nil,
		)
		if err != nil || uid != recommendedItemSetUID || stats.Storage != "recommended-file" {
			t.Fatalf("applyRecommendedItemSet failed: uid=%s stats=%+v err=%v", uid, stats, err)
		}
		if reads.Load() != 2 {
			t.Fatalf("install-dir reads = %d, want 2 (1 warm + 1 forced before write)", reads.Load())
		}
		newFile := filepath.Join(newGameDir, "Config", "Global", "Recommended", recommendedItemSetUID+".json")
		oldFile := filepath.Join(oldGameDir, "Config", "Global", "Recommended", recommendedItemSetUID+".json")
		if _, err := os.Stat(newFile); err != nil {
			t.Fatalf("expected recommended file in new install dir: %v", err)
		}
		if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
			t.Fatalf("stale cached install dir must not be written: err=%v", err)
		}
		// 写盘强刷后，后续只读调用应命中刷新后的新缓存，不增加 LCU 请求。
		if loc, err := locateGameSettings(context.Background(), client); err != nil || loc.installRoot != newClientDir || reads.Load() != 2 {
			t.Fatalf("cache should be updated after write refresh: loc=%+v reads=%d err=%v", loc, reads.Load(), err)
		}
	})

	t.Run("mayhem-item-sets-write-and-locate", func(t *testing.T) {
		oldInstallRoot, oldRecDir := newR325MayhemInstallDir(t)
		newInstallRoot, newRecDir := newR325MayhemInstallDir(t)
		thirdInstallRoot, _ := newR325MayhemInstallDir(t)

		client, setDir, reads := newDynamicLCU(t, oldInstallRoot, "", 22002, nil)
		provider, _, _ := newR325ARAMKitProvider(t, nil)
		application := &app{
			champions: provider,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
		}
		t.Cleanup(application.resetMayhemAutoItemSets)

		// 1. 预热缓存为旧目录。
		if loc, err := locateGameSettings(context.Background(), client); err != nil || loc.installRoot != oldInstallRoot || reads.Load() != 1 {
			t.Fatalf("warm cache failed: loc=%+v reads=%d err=%v", loc, reads.Load(), err)
		}

		// 2. 切换为新目录后写入海斗出装方案：必须强制刷新并落盘到新目录，旧目录不得产生文件。
		setDir(newInstallRoot)
		resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{mayhemItemSetKindTopWinRate}, "manual", nil)
		if err != nil || status != http.StatusOK || len(resp.Written) != 1 {
			t.Fatalf("applyMayhemItemSets failed: status=%d resp=%+v err=%v", status, resp, err)
		}
		if reads.Load() != 2 {
			t.Fatalf("install-dir reads = %d, want 2 (1 warm + 1 forced before write)", reads.Load())
		}
		fileName := mayhemItemSetUID(145, mayhemItemSetKindTopWinRate) + ".json"
		if _, err := os.Stat(filepath.Join(newRecDir, fileName)); err != nil {
			t.Fatalf("expected mayhem item set in new install dir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(oldRecDir, fileName)); !os.IsNotExist(err) {
			t.Fatalf("stale cached install dir must not be written: err=%v", err)
		}

		// 3. 再次切换目录后验证清扫与清空出装方案共用的 locateMayhemGameSettingsReadOnly 也强制刷新。
		setDir(thirdInstallRoot)
		loc, err := locateMayhemGameSettingsReadOnly(context.Background(), client)
		if err != nil || loc.installRoot != thirdInstallRoot || reads.Load() != 3 {
			t.Fatalf("locateMayhemGameSettingsReadOnly should force refresh: loc=%+v reads=%d err=%v", loc, reads.Load(), err)
		}
	})

	t.Run("camera-mode", func(t *testing.T) {
		setupConfigDir := func(t *testing.T) (string, string, string) {
			t.Helper()
			root := t.TempDir()
			cfgDir := filepath.Join(root, "Config")
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			persisted := filepath.Join(cfgDir, "PersistedSettings.json")
			gameCfg := filepath.Join(cfgDir, "game.cfg")
			if err := os.WriteFile(persisted, []byte(r198JSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(gameCfg, []byte(r198INI), 0o600); err != nil {
				t.Fatal(err)
			}
			return root, persisted, gameCfg
		}
		oldRoot, oldPersisted, oldGameCfg := setupConfigDir(t)
		newRoot, newPersisted, newGameCfg := setupConfigDir(t)

		client, setDir, reads := newDynamicLCU(t, oldRoot, "", 22003, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				_ = json.NewEncoder(w).Encode("ChampSelect")
			case "/lol-game-settings/v1/game-settings":
				_ = json.NewEncoder(w).Encode(map[string]any{"General": map[string]any{"CameraMode": 0}})
			default:
				http.NotFound(w, r)
			}
		})
		a := &app{
			storage:              &localStore{root: t.TempDir()},
			connected:            true,
			lcu:                  client,
			cameraProcessRunning: func() (bool, error) { return false, nil },
		}
		if err := a.saveGameSettingsPreference("free"); err != nil {
			t.Fatal(err)
		}

		// 1. 预热缓存为旧目录。
		if loc, err := locateGameSettings(context.Background(), client); err != nil || loc.installRoot != oldRoot || reads.Load() != 1 {
			t.Fatalf("warm cache failed: loc=%+v reads=%d err=%v", loc, reads.Load(), err)
		}

		// 2. 切换为新目录后执行镜头模式写盘：必须刷新并修改新目录配置文件，旧目录文件保持原值。
		setDir(newRoot)
		a.applyGameCameraMode(context.Background(), client, "champselect", nil)
		if reads.Load() != 2 {
			t.Fatalf("install-dir reads = %d, want 2 (1 warm + 1 forced before camera write)", reads.Load())
		}
		oldJSON, err := os.ReadFile(oldPersisted)
		if err != nil {
			t.Fatal(err)
		}
		oldINI, err := os.ReadFile(oldGameCfg)
		if err != nil {
			t.Fatal(err)
		}
		newJSON, err := os.ReadFile(newPersisted)
		if err != nil {
			t.Fatal(err)
		}
		newINI, err := os.ReadFile(newGameCfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(oldJSON) != r198JSON || string(oldINI) != r198INI {
			t.Fatal("stale cached camera config files must not be modified")
		}
		if !strings.Contains(string(newJSON), `"name":"CameraMode", "value":"0"`) || !strings.Contains(string(newINI), "CameraMode = 0") {
			t.Fatalf("new camera config files not updated: json=%s ini=%s", string(newJSON), string(newINI))
		}
	})

	t.Run("borderless-window-mode", func(t *testing.T) {
		setupConfigDir := func(t *testing.T) (string, string, string) {
			t.Helper()
			root := t.TempDir()
			cfgDir := filepath.Join(root, "Config")
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			persisted := filepath.Join(cfgDir, "PersistedSettings.json")
			gameCfg := filepath.Join(cfgDir, "game.cfg")
			if err := os.WriteFile(persisted, []byte(r325WindowModeJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(gameCfg, []byte(r325WindowModeINI), 0o600); err != nil {
				t.Fatal(err)
			}
			return root, persisted, gameCfg
		}
		oldRoot, oldPersisted, oldGameCfg := setupConfigDir(t)
		newRoot, newPersisted, newGameCfg := setupConfigDir(t)

		client, setDir, reads := newDynamicLCU(t, oldRoot, "", 22004, nil)

		// 1. 预热缓存为旧目录。
		if loc, err := locateGameSettings(context.Background(), client); err != nil || loc.installRoot != oldRoot || reads.Load() != 1 {
			t.Fatalf("warm cache failed: loc=%+v reads=%d err=%v", loc, reads.Load(), err)
		}

		// 2. 切换为新目录后执行切无边框本地同步：必须刷新并修改新目录配置文件，旧目录文件保持原值。
		setDir(newRoot)
		if res := syncMayhemBorderlessDiskFiles(context.Background(), client, func() bool { return true }); res != "ok" {
			t.Fatalf("syncMayhemBorderlessDiskFiles result = %q, want ok", res)
		}
		if reads.Load() != 2 {
			t.Fatalf("install-dir reads = %d, want 2 (1 warm + 1 forced before borderless write)", reads.Load())
		}
		oldJSON, err := os.ReadFile(oldPersisted)
		if err != nil {
			t.Fatal(err)
		}
		oldINI, err := os.ReadFile(oldGameCfg)
		if err != nil {
			t.Fatal(err)
		}
		newJSON, err := os.ReadFile(newPersisted)
		if err != nil {
			t.Fatal(err)
		}
		newINI, err := os.ReadFile(newGameCfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(oldJSON) != r325WindowModeJSON || string(oldINI) != r325WindowModeINI {
			t.Fatal("stale cached window mode config files must not be modified")
		}
		if !strings.Contains(string(newJSON), `"name":"WindowMode", "value":"2"`) || !strings.Contains(string(newINI), "WindowMode = 2") {
			t.Fatalf("new window mode config files not updated: json=%s ini=%s", string(newJSON), string(newINI))
		}
	})
}
