package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// r327ClearFakeLCU 为清空出装方案测试提供线程安全的模拟客户端。
type r327ClearFakeLCU struct {
	mu            sync.Mutex
	installRoot   string
	installStatus int
	itemSetDoc    map[string]any
	itemSetStatus int
	putCalls      int
	getCalls      map[string]int
}

func newR327ClearFakeLCU(installRoot string, doc map[string]any) *r327ClearFakeLCU {
	return &r327ClearFakeLCU{
		installRoot: installRoot,
		itemSetDoc:  doc,
		getCalls:    map[string]int{},
	}
}

func (f *r327ClearFakeLCU) client() *LCUClient {
	return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.Method == http.MethodGet {
			f.getCalls[req.URL.Path]++
		}
		switch {
		case req.URL.Path == "/data-store/v1/install-dir":
			if f.installStatus != 0 {
				return r325JSONResponse(f.installStatus, map[string]string{"message": "install-dir failed"}), nil
			}
			return r325JSONResponse(http.StatusOK, f.installRoot), nil
		case strings.HasPrefix(req.URL.Path, "/lol-item-sets/v1/item-sets/") && strings.HasSuffix(req.URL.Path, "/sets"):
			if f.itemSetStatus != 0 {
				return r325JSONResponse(f.itemSetStatus, map[string]string{"message": "item-sets failed"}), nil
			}
			if req.Method == http.MethodGet {
				if f.itemSetDoc == nil {
					return r325JSONResponse(http.StatusNotFound, map[string]string{"message": "not found"}), nil
				}
				return r325JSONResponse(http.StatusOK, f.itemSetDoc), nil
			}
			if req.Method == http.MethodPut {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return r325JSONResponse(http.StatusBadRequest, map[string]string{"message": "read error"}), nil
				}
				var next map[string]any
				if err := json.Unmarshal(body, &next); err != nil {
					return r325JSONResponse(http.StatusBadRequest, map[string]string{"message": "invalid json"}), nil
				}
				f.itemSetDoc = next
				f.putCalls++
				return r325JSONResponse(http.StatusNoContent, nil), nil
			}
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
}

func (f *r327ClearFakeLCU) snapshot() (int, map[string]any, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.Marshal(f.itemSetDoc)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return f.putCalls, doc, f.getCalls["/data-store/v1/install-dir"]
}

func r327CopyFixture(t *testing.T, dir, fixtureSubdir, fixtureName, targetName string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", fixtureSubdir, fixtureName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, targetName)
	if err := os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

func r327NewApp(t *testing.T, client *LCUClient, storeDir string, summoner Summoner) *app {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(storeDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	application := &app{
		storage:   trackTestStore(t, &localStore{root: storeDir}),
		connected: client != nil,
		lcu:       client,
		summoner:  summoner,
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	return application
}

func r327PostFacadeClearItemSets(a *app) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.handleFacadeApply(rec, httptest.NewRequest(http.MethodPost, "/api/facade/apply", strings.NewReader(`{"action":"clear-item-sets"}`)))
	return rec
}

func TestR327ClearItemSetsRemovesOnlyDeepLegendsAndPreservesOthers(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	champRecDir := filepath.Join(installRoot, "Config", "Champions", "Ryze", "Recommended")

	// 1. 磁盘应删除的本应用方案（共 5 个 .json + 1 个 .bak）：
	//    - 清单内海斗方案（deep-legends-mayhem-145-topWinRate）
	//    - 清单外海斗残留（deep-legends-mayhem-236-topGames）
	//    - R71/R298 v2 推荐文件 + .bak
	//    - Global 下旧版 v1（含 other 位置）
	//    - Champions/Ryze 下旧版 v1（middle 位置）
	trackedMayhem := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	untrackedMayhem := filepath.Join(recDir, "deep-legends-mayhem-236-topGames.json")
	if err := os.WriteFile(untrackedMayhem, []byte(`{"uid":"deep-legends-mayhem-236-topGames","title":"强攻+神射手 56.2%","type":"global","map":"any","mode":"any","blocks":[{"type":"核心出装","items":[{"id":"3031","count":1}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	v2File := r327CopyFixture(t, recDir, "mayhem-sweep", "r298-recommended.json", "deep-legends-v2-recommended.json")
	v2Backup := r327CopyFixture(t, recDir, "mayhem-sweep", "r298-recommended.json", "deep-legends-v2-recommended.json.bak")
	globalLegacyV1 := r327CopyFixture(t, recDir, "item-set-clear", "legacy-v1-other.json", "legacy-v1-other.json")
	champLegacyV1 := r327CopyFixture(t, champRecDir, "item-set-clear", "legacy-v1-middle.json", "legacy-v1-middle.json")

	// 2. 磁盘必须保留的非本应用方案：
	//    - 玩家自建方案
	//    - 仅标题和 startedFrom 含 DL 的玩家方案
	//    - 第三方 OP.GG/Akari 方案
	//    - 伪造前缀带额外后缀的方案
	//    - 文件名像海斗方案但内容被玩家替换为非本应用 UID 的文件
	//    - Champions/Ryze 下玩家自建方案
	userCustom := r327CopyFixture(t, recDir, "mayhem-sweep", "user-custom-set.json", "user-custom-set.json")
	playerTitleDL := r327CopyFixture(t, recDir, "item-set-clear", "player-title-dl-only.json", "player-title-dl-only.json")
	thirdPartyOPGG := r327CopyFixture(t, recDir, "item-set-clear", "third-party-opgg.json", "third-party-opgg.json")
	spoofedSuffix := filepath.Join(recDir, "prefix-spoof.json")
	if err := os.WriteFile(spoofedSuffix, []byte(`{"uid":"deep-legends-v1-103-middle-user","title":"玩家自定义","blocks":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	spoofedFilename := r327CopyFixture(t, recDir, "item-set-clear", "spoofed-filename-player.json", "deep-legends-mayhem-145-topGames.json")
	champPlayer := r327CopyFixture(t, champRecDir, "mayhem-sweep", "user-custom-set.json", "my-ryze.json")

	// 3. LCU 账号装备方案（2 个本应用 v1 + 3 个必须保留的方案）。
	lcuDoc := map[string]any{
		"accountId": float64(7001),
		"timestamp": float64(1700000000),
		"itemSets": []any{
			map[string]any{"uid": "deep-legends-v1-13-middle", "title": "DL · 中路", "startedFrom": "DL", "blocks": []any{}},
			map[string]any{"uid": "deep-legends-v1-236-other", "title": "DL · 通用", "startedFrom": "DL", "blocks": []any{}},
			map[string]any{"uid": "user-lcu-custom", "title": "我的排位出装", "customExtra": true, "blocks": []any{}},
			map[string]any{"uid": "private-dl-title", "title": "[DL] 自建", "startedFrom": "DL", "blocks": []any{}},
			map[string]any{"uid": "akari1-13-ranked-kr-all-top-16.17", "title": "OP.GG", "blocks": []any{}},
		},
	}

	fake := newR327ClearFakeLCU(installRoot, lcuDoc)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 327, AccountID: 7001, PUUID: "puuid-r327-secret"})

	// 写入归属清单：包含存在的海斗文件、已不存在的旧条目、同名但已被玩家改内容的条目。
	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	trackedBytes, err := os.ReadFile(trackedMayhem)
	if err != nil {
		t.Fatal(err)
	}
	manifest := newEmptyMayhemManifest()
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(trackedBytes))
	manifest.record(resolvedRecDir, "deep-legends-mayhem-99-topGames.json", "deep-legends-mayhem-99-topGames", 99, mayhemItemSetKindTopGames, mayhemSHA256Hex([]byte("missing")))
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topGames.json", "deep-legends-mayhem-145-topGames", 145, mayhemItemSetKindTopGames, mayhemSHA256Hex([]byte("old-before-player-replaced")))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()

	rec := r327PostFacadeClearItemSets(a)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp facadeState
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
	}
	if resp.ClearedItemSets == nil {
		t.Fatalf("missing clearedItemSets in response: %s", rec.Body.String())
	}
	if resp.ClearedItemSets.Removed != 7 || resp.ClearedItemSets.DiskRemoved != 5 || resp.ClearedItemSets.LCURemoved != 2 || resp.ClearedItemSets.ManifestCleared != 3 {
		t.Fatalf("clearedItemSets = %+v, want removed=7 disk=5 lcu=2 manifest=3", *resp.ClearedItemSets)
	}

	// 验证所有本应用文件均被删除。
	for _, removedPath := range []string{trackedMayhem, untrackedMayhem, v2File, v2Backup, globalLegacyV1, champLegacyV1} {
		if r326Exists(removedPath) {
			t.Fatalf("expected Deep Legends file to be removed: %s", removedPath)
		}
	}
	// 验证所有非本应用文件全部保留。
	for _, keptPath := range []string{userCustom, playerTitleDL, thirdPartyOPGG, spoofedSuffix, spoofedFilename, champPlayer} {
		if !r326Exists(keptPath) {
			t.Fatalf("expected non-Deep-Legends file to be preserved: %s", keptPath)
		}
	}

	// 验证 LCU 仅移除 2 条本应用 v1，完整保留 3 条非本应用方案。
	putCalls, finalDoc, _ := fake.snapshot()
	if putCalls != 1 {
		t.Fatalf("LCU PUT calls = %d, want 1", putCalls)
	}
	rawSets, _ := finalDoc["itemSets"].([]any)
	if len(rawSets) != 3 {
		t.Fatalf("remaining LCU itemSets len = %d, want 3: %#v", len(rawSets), rawSets)
	}
	keptUIDs := make([]string, 0, len(rawSets))
	for _, entry := range rawSets {
		obj, _ := entry.(map[string]any)
		keptUIDs = append(keptUIDs, anyString(obj, "uid"))
		if anyString(obj, "uid") == "user-lcu-custom" && obj["customExtra"] != true {
			t.Fatalf("player LCU item set lost custom field: %#v", obj)
		}
	}
	wantUIDs := []string{"user-lcu-custom", "private-dl-title", "akari1-13-ranked-kr-all-top-16.17"}
	for i, want := range wantUIDs {
		if keptUIDs[i] != want {
			t.Fatalf("kept LCU UIDs = %v, want %v", keptUIDs, wantUIDs)
		}
	}

	// 验证归属清单已清空且后续局末清扫不再报错或访问安装目录。
	if a.hasMayhemManagedEntries() {
		t.Fatal("归属清单应当已清空")
	}
	_, _, installCallsBefore := fake.snapshot()
	sweepRes := a.sweepMayhemManagedItemSets(context.Background(), fake.client(), mayhemSweepReasonGameEnd, time.Now())
	_, _, installCallsAfter := fake.snapshot()
	if sweepRes.failed != 0 || sweepRes.removed != 0 || installCallsAfter != installCallsBefore {
		t.Fatalf("局末清扫应零 IO 无报错: sweep=%+v installCalls=%d->%d", sweepRes, installCallsBefore, installCallsAfter)
	}

	// 验证诊断日志记录统计计数且无隐私泄露。
	logData, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logData)
	for _, want := range []string{`"event":"facade_apply"`, `"action":"clear-item-sets"`, `"result":"ok"`, `"item_sets_removed":7`, `"item_sets_disk_removed":5`, `"item_sets_lcu_removed":2`, `"item_sets_manifest_cleared":3`} {
		if !strings.Contains(logText, want) {
			t.Fatalf("diagnostic missing %s: %s", want, logText)
		}
	}
	for _, forbidden := range []string{"puuid-r327-secret", "我的排位出装", "小蜜蜂", installRoot} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("diagnostic leaked %q: %s", forbidden, logText)
		}
	}
}

func TestR327ClearItemSetsSyncsManifestWhenRecommendedDirMissingAndClearsInMemoryCache(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	// 不创建 Config/Global/Recommended 目录，只写归属清单和进程内已写缓存。
	lcuDoc := map[string]any{
		"accountId": float64(7002),
		"itemSets": []any{
			map[string]any{"uid": "user-only", "title": "玩家方案", "blocks": []any{}},
		},
	}
	fake := newR327ClearFakeLCU(installRoot, lcuDoc)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 328, AccountID: 7002, PUUID: "puuid-r327-2"})

	resolvedGame, err := filepath.EvalSymlinks(installRoot)
	if err != nil {
		t.Fatal(err)
	}
	expectedRecDir := filepath.Join(resolvedGame, "Config", "Global", "Recommended")
	manifest := newEmptyMayhemManifest()
	manifest.record(expectedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex([]byte("gone-1")))
	manifest.record(expectedRecDir, "deep-legends-mayhem-145-topGames.json", "deep-legends-mayhem-145-topGames", 145, mayhemItemSetKindTopGames, mayhemSHA256Hex([]byte("gone-2")))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()

	// 写入进程内去重记录，验证清空后会被重置。
	state := a.mayhemAutoState()
	state.mu.Lock()
	rec := newMayhemAutoGameRecord()
	rec.appliedChamps[145] = true
	rec.appliedKinds[145] = map[string]bool{mayhemItemSetKindTopWinRate: true}
	rec.writtenChamps[145] = true
	rec.recordWrittenTitleLocked(145, mayhemItemSetKindTopWinRate, "旧标题", "26.21")
	state.games[mayhemAutoCompositeKey("puuid:puuid-r327-2", "game:999")] = rec
	state.mu.Unlock()

	respRec := r327PostFacadeClearItemSets(a)
	if respRec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", respRec.Code, respRec.Body.String())
	}
	var resp facadeState
	if err := json.Unmarshal(respRec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ClearedItemSets == nil || resp.ClearedItemSets.Removed != 0 || resp.ClearedItemSets.ManifestCleared != 2 {
		t.Fatalf("clearedItemSets = %+v, want removed=0 manifestCleared=2", resp.ClearedItemSets)
	}
	if r326Exists(recDir) {
		t.Fatal("清空操作不得新建不存在的 Recommended 目录")
	}
	if a.hasMayhemManagedEntries() {
		t.Fatal("目录不存在时归属清单也必须同步清空")
	}
	written, _, pending := a.lookupMayhemWritten("puuid:puuid-r327-2", "game:999", 145, []string{mayhemItemSetKindTopWinRate})
	if len(written) != 0 || len(pending) != 1 {
		t.Fatalf("进程内去重缓存应被重置: written=%v pending=%v", written, pending)
	}
	putCalls, _, _ := fake.snapshot()
	if putCalls != 0 {
		t.Fatalf("无待删 LCU 方案时不应发起 PUT，实际 putCalls=%d", putCalls)
	}
}

func TestR327ClearItemSetsClientUnavailableErrors(t *testing.T) {
	t.Run("客户端未运行或未连接", func(t *testing.T) {
		storeDir := t.TempDir()
		a := r327NewApp(t, nil, storeDir, Summoner{})
		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "未连接英雄联盟客户端") {
			t.Fatalf("status=%d body=%q, want 409 未连接英雄联盟客户端", rec.Code, rec.Body.String())
		}
	})

	t.Run("客户端已连接但未登录账号", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		keep := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		fake := newR327ClearFakeLCU(installRoot, nil)
		a := r327NewApp(t, fake.client(), t.TempDir(), Summoner{SummonerID: 0})
		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "尚未登录") {
			t.Fatalf("status=%d body=%q, want 409 尚未登录提示", rec.Code, rec.Body.String())
		}
		if !r326Exists(keep) {
			t.Fatal("未登录报错时不得修改磁盘文件")
		}
	})

	t.Run("安装目录定位失败返回409且不崩溃", func(t *testing.T) {
		installRoot, _ := newR325MayhemInstallDir(t)
		fake := newR327ClearFakeLCU(installRoot, nil)
		fake.mu.Lock()
		fake.installStatus = http.StatusInternalServerError
		fake.mu.Unlock()
		a := r327NewApp(t, fake.client(), t.TempDir(), Summoner{SummonerID: 329, AccountID: 7003})
		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d body=%q, want 409", rec.Code, rec.Body.String())
		}
	})

	t.Run("LCU方案文档404视为0条不报错", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		orphan := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		fake := newR327ClearFakeLCU(installRoot, nil) // nil 返回 404
		a := r327NewApp(t, fake.client(), t.TempDir(), Summoner{SummonerID: 330, AccountID: 7004})
		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
		var resp facadeState
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.ClearedItemSets == nil || resp.ClearedItemSets.Removed != 1 || resp.ClearedItemSets.LCURemoved != 0 {
			t.Fatalf("clearedItemSets = %+v, want removed=1 lcu=0", resp.ClearedItemSets)
		}
		if r326Exists(orphan) {
			t.Fatal("磁盘方案应当已被删除")
		}
	})

	t.Run("LCU方案接口500报错不吞错且已删磁盘清单已同步", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		orphan := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		fake := newR327ClearFakeLCU(installRoot, nil)
		fake.mu.Lock()
		fake.itemSetStatus = http.StatusInternalServerError
		fake.mu.Unlock()
		storeDir := t.TempDir()
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 331, AccountID: 7005})

		resolvedRecDir, err := filepath.EvalSymlinks(recDir)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(orphan)
		manifest := newEmptyMayhemManifest()
		manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(raw))
		a.itemSetMu.Lock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.itemSetMu.Unlock()
			t.Fatal(err)
		}
		a.itemSetMu.Unlock()

		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
		}
		if r326Exists(orphan) {
			t.Fatal("已完成的磁盘清理不应回退")
		}
		if a.hasMayhemManagedEntries() {
			t.Fatal("已删文件对应的归属清单条目应当已同步移除")
		}
	})
}

func TestR327ClearItemSetsSymlinkAndPartialFailureSafety(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside-target.json")
	if err := os.WriteFile(outsideFile, []byte(`{"uid":"deep-legends-v2-recommended","title":"outside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outsideFile, filepath.Join(recDir, "symlink-trap.json")); err != nil {
			t.Fatal(err)
		}
	}

	okFile := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	failFile := filepath.Join(recDir, "deep-legends-mayhem-236-topGames.json")
	if err := os.WriteFile(failFile, []byte(`{"uid":"deep-legends-mayhem-236-topGames","title":"locked"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	okRaw, _ := os.ReadFile(okFile)
	failRaw, _ := os.ReadFile(failFile)
	fake := newR327ClearFakeLCU(installRoot, nil)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 332, AccountID: 7006})
	manifest := newEmptyMayhemManifest()
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(okRaw))
	manifest.record(resolvedRecDir, "deep-legends-mayhem-236-topGames.json", "deep-legends-mayhem-236-topGames", 236, mayhemItemSetKindTopGames, mayhemSHA256Hex(failRaw))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()

	origRemove := clearItemSetRemoveFile
	t.Cleanup(func() { clearItemSetRemoveFile = origRemove })
	clearItemSetRemoveFile = func(root *os.Root, name string) error {
		if name == "deep-legends-mayhem-236-topGames.json" {
			return errors.New("busy")
		}
		return origRemove(root, name)
	}

	rec := r327PostFacadeClearItemSets(a)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502 on partial remove failure", rec.Code, rec.Body.String())
	}
	if !r326Exists(outsideFile) {
		t.Fatal("符号链接目标文件绝不能被删除")
	}
	if r326Exists(okFile) {
		t.Fatal("正常文件应当已被删除")
	}
	if !r326Exists(failFile) {
		t.Fatal("删除失败的文件仍应在磁盘")
	}

	// 验证清单精确移除成功项、保留失败项。
	a.itemSetMu.Lock()
	afterManifest := a.loadMayhemManifestLocked()
	a.itemSetMu.Unlock()
	if _, exists := afterManifest.lookup(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json"); exists {
		t.Fatal("已成功删除的条目应从归属清单移除")
	}
	if _, exists := afterManifest.lookup(resolvedRecDir, "deep-legends-mayhem-236-topGames.json"); !exists {
		t.Fatal("删除失败的条目应保留在归属清单中")
	}
}

func TestR327ClearItemSetsRouteRequiresAuth(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	orphan := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	fake := newR327ClearFakeLCU(installRoot, nil)
	a := r327NewApp(t, fake.client(), t.TempDir(), Summoner{SummonerID: 333, AccountID: 7007})
	a.token = "secret-session-token"

	mux := a.newLocalUIMux(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/facade/apply", strings.NewReader(`{"action":"clear-item-sets"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d, want 401", rec.Code)
	}
	if !r326Exists(orphan) {
		t.Fatal("未鉴权请求不得删除任何文件")
	}
}
