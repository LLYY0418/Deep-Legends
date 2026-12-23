package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
		// 编号要足够长：日志里有随机的 run_id 和时间戳，短数字会碰巧出现而被误判为泄露。
		const summonerID = 903310472915
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: summonerID, AccountID: 7005})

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
		if !strings.Contains(rec.Body.String(), "客户端出装方案读取失败") || strings.Contains(rec.Body.String(), "LCU GET") || strings.Contains(rec.Body.String(), strconv.Itoa(summonerID)) {
			t.Fatalf("LCU 500 响应应返回脱敏中文错误，实际 body=%q", rec.Body.String())
		}
		if r326Exists(orphan) {
			t.Fatal("已完成的磁盘清理不应回退")
		}
		if a.hasMayhemManagedEntries() {
			t.Fatal("已删文件对应的归属清单条目应当已同步移除")
		}
		logData, err := a.storage.readDiagnosticLog()
		if err != nil {
			t.Fatal(err)
		}
		logText := string(logData)
		for _, want := range []string{`"action":"clear-item-sets"`, `"result":"failed"`, `"status_code":500`, `"item_sets_removed":1`, `"item_sets_disk_removed":1`, `"item_sets_lcu_removed":0`, `"item_sets_manifest_cleared":1`, `"reason":"客户端出装方案读取失败，请重试"`} {
			if !strings.Contains(logText, want) {
				t.Fatalf("失败诊断日志缺少 %s: %s", want, logText)
			}
		}
		for _, forbidden := range []string{"/lol-item-sets/", strconv.Itoa(summonerID), installRoot} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("失败诊断日志泄露 %q: %s", forbidden, logText)
			}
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

func r327RecordAutoWritten(a *app, accountKey, gameKey string, entries []clearMayhemTarget) {
	state := a.mayhemAutoState()
	state.mu.Lock()
	defer state.mu.Unlock()
	rec := newMayhemAutoGameRecord()
	byChamp := map[int]int{}
	for _, target := range entries {
		if rec.appliedKinds[target.championID] == nil {
			rec.appliedKinds[target.championID] = map[string]bool{}
		}
		rec.appliedKinds[target.championID][target.kind] = true
		rec.writtenChamps[target.championID] = true
		rec.recordWrittenTitleLocked(target.championID, target.kind, fmt.Sprintf("标题-%d-%s", target.championID, target.kind), "26.21")
		byChamp[target.championID]++
	}
	for champID, count := range byChamp {
		if count >= 2 {
			rec.appliedChamps[champID] = true
		}
	}
	state.games[mayhemAutoCompositeKey(accountKey, gameKey)] = rec
}

func TestR327ClearItemSetsPreservesManifestAndCacheOnScanAbort(t *testing.T) {
	const (
		accountKey = "puuid:puuid-r327-abort"
		gameKey    = "game:1001"
	)

	t.Run("目录校验失败保留清单与缓存", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		storeDir := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(recDir), 0o755); err != nil {
			t.Fatal(err)
		}
		// 用普通文件占据 Global/Recommended，使 verifyLocalDirComponent 报错。
		if err := os.WriteFile(recDir, []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}

		lcuDoc := map[string]any{
			"accountId": float64(7101),
			"itemSets": []any{
				map[string]any{"uid": "deep-legends-v1-13-middle", "title": "DL", "blocks": []any{}},
			},
		}
		fake := newR327ClearFakeLCU(installRoot, lcuDoc)
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 401, AccountID: 7101, PUUID: "puuid-r327-abort"})

		resolvedGame, err := filepath.EvalSymlinks(installRoot)
		if err != nil {
			t.Fatal(err)
		}
		expectedRecDir := filepath.Join(resolvedGame, "Config", "Global", "Recommended")
		manifest := newEmptyMayhemManifest()
		manifest.record(expectedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex([]byte("a")))
		a.itemSetMu.Lock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.itemSetMu.Unlock()
			t.Fatal(err)
		}
		a.itemSetMu.Unlock()
		r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "推荐目录不是安全的本地文件夹") {
			t.Fatalf("body=%q, want 中文目录校验错误", rec.Body.String())
		}
		a.itemSetMu.Lock()
		after := a.loadMayhemManifestLocked()
		a.itemSetMu.Unlock()
		if _, exists := after.lookup(expectedRecDir, "deep-legends-mayhem-145-topWinRate.json"); !exists {
			t.Fatal("目录校验失败时归属清单绝不能被清空")
		}
		written, _, pending := a.lookupMayhemWritten(accountKey, gameKey, 145, []string{mayhemItemSetKindTopWinRate})
		if len(written) != 1 || len(pending) != 0 {
			t.Fatalf("目录校验失败时内存缓存必须保留: written=%v pending=%v", written, pending)
		}
		putCalls, _, _ := fake.snapshot()
		if putCalls != 0 {
			t.Fatalf("目录校验中止后不应修改 LCU，实际 putCalls=%d", putCalls)
		}
	})

	t.Run("OpenRoot或目录不可读失败保留清单与缓存", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("Windows 或 root 环境不支持通过目录权限 0000 模拟 OpenRoot/读目录失败")
		}
		installRoot, recDir := newR325MayhemInstallDir(t)
		storeDir := t.TempDir()
		f1 := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		raw1, _ := os.ReadFile(f1)
		resolvedRecDir, err := filepath.EvalSymlinks(recDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(recDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(recDir, 0o755) })

		lcuDoc := map[string]any{
			"accountId": float64(7102),
			"itemSets": []any{
				map[string]any{"uid": "deep-legends-v1-13-middle", "title": "DL", "blocks": []any{}},
			},
		}
		fake := newR327ClearFakeLCU(installRoot, lcuDoc)
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 402, AccountID: 7102, PUUID: "puuid-r327-abort"})

		manifest := newEmptyMayhemManifest()
		manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(raw1))
		a.itemSetMu.Lock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.itemSetMu.Unlock()
			t.Fatal(err)
		}
		a.itemSetMu.Unlock()
		r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "permission denied") || strings.Contains(rec.Body.String(), installRoot) {
			t.Fatalf("不应透传底层路径错误: body=%q", rec.Body.String())
		}
		a.itemSetMu.Lock()
		after := a.loadMayhemManifestLocked()
		a.itemSetMu.Unlock()
		if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json"); !exists {
			t.Fatal("OpenRoot/读目录失败时归属清单绝不能被清空")
		}
		written, _, pending := a.lookupMayhemWritten(accountKey, gameKey, 145, []string{mayhemItemSetKindTopWinRate})
		if len(written) != 1 || len(pending) != 0 {
			t.Fatalf("OpenRoot/读目录失败时内存缓存必须保留: written=%v pending=%v", written, pending)
		}
		putCalls, _, _ := fake.snapshot()
		if putCalls != 0 {
			t.Fatalf("目录打开中止后不应修改 LCU，实际 putCalls=%d", putCalls)
		}
	})

	t.Run("超256项保留清单与缓存并跳出外层循环", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		storeDir := t.TempDir()
		f1 := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		raw1, _ := os.ReadFile(f1)
		for i := 0; i < 256; i++ {
			p := filepath.Join(recDir, fmt.Sprintf("extra-%03d.txt", i))
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		champRecDir := filepath.Join(installRoot, "Config", "Champions", "Ryze", "Recommended")
		champFile := r327CopyFixture(t, champRecDir, "item-set-clear", "legacy-v1-middle.json", "legacy-v1-middle.json")

		resolvedRecDir, err := filepath.EvalSymlinks(recDir)
		if err != nil {
			t.Fatal(err)
		}
		fake := newR327ClearFakeLCU(installRoot, nil)
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 403, AccountID: 7103, PUUID: "puuid-r327-abort"})
		manifest := newEmptyMayhemManifest()
		manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(raw1))
		a.itemSetMu.Lock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.itemSetMu.Unlock()
			t.Fatal(err)
		}
		a.itemSetMu.Unlock()
		r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

		rec := r327PostFacadeClearItemSets(a)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "推荐目录文件过多") {
			t.Fatalf("status=%d body=%q, want 502 推荐目录文件过多", rec.Code, rec.Body.String())
		}
		a.itemSetMu.Lock()
		after := a.loadMayhemManifestLocked()
		a.itemSetMu.Unlock()
		if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json"); !exists {
			t.Fatal("超 256 项中止时归属清单绝不能被清空")
		}
		written, _, _ := a.lookupMayhemWritten(accountKey, gameKey, 145, []string{mayhemItemSetKindTopWinRate})
		if len(written) != 1 {
			t.Fatalf("超 256 项中止时内存缓存必须保留: written=%v", written)
		}
		if !r326Exists(champFile) {
			t.Fatal("超 256 项触发中止后应立即跳出外层 targets 循环，不得继续删除后续英雄目录")
		}
	})

	t.Run("ctx提前取消保留清单与缓存", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		storeDir := t.TempDir()
		f1 := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
		raw1, _ := os.ReadFile(f1)
		resolvedRecDir, err := filepath.EvalSymlinks(recDir)
		if err != nil {
			t.Fatal(err)
		}
		fake := newR327ClearFakeLCU(installRoot, nil)
		a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 404, AccountID: 7104, PUUID: "puuid-r327-abort"})
		manifest := newEmptyMayhemManifest()
		manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(raw1))
		a.itemSetMu.Lock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.itemSetMu.Unlock()
			t.Fatal(err)
		}
		a.itemSetMu.Unlock()
		r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/facade/apply", strings.NewReader(`{"action":"clear-item-sets"}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		a.handleFacadeApply(rec, req)
		if rec.Code != http.StatusConflict && rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
		}
		if !r326Exists(f1) {
			t.Fatal("ctx 已取消时不得删除文件")
		}
		a.itemSetMu.Lock()
		after := a.loadMayhemManifestLocked()
		a.itemSetMu.Unlock()
		if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json"); !exists {
			t.Fatal("ctx 取消时归属清单绝不能被清空")
		}
		written, _, _ := a.lookupMayhemWritten(accountKey, gameKey, 145, []string{mayhemItemSetKindTopWinRate})
		if len(written) != 1 {
			t.Fatalf("ctx 取消时内存缓存必须保留: written=%v", written)
		}
	})

	// 公共辅助：验证在 Global 目录删掉第 1 个文件后触发中止（ctx/guard/verifyDirChain）时，
	// 仅移除确已删除条目的清单与缓存，未扫描条目与旧清单条目保留，且立即跳出外层 targets 循环不再删 Champions。
	for _, tc := range []struct {
		name           string
		trigger        func(t *testing.T, installRoot string, a *app, cancel context.CancelFunc)
		wantStatus     int
		wantErrContain string
	}{
		{
			name: "中途verifyDirChain失败仅移除已删条目并跳出外层循环",
			trigger: func(t *testing.T, installRoot string, _ *app, _ context.CancelFunc) {
				if err := os.Remove(filepath.Join(installRoot, "League of Legends.exe")); err != nil {
					t.Errorf("remove exe: %v", err)
				}
			},
			wantStatus:     http.StatusBadGateway,
			wantErrContain: "游戏安装目录已变化",
		},
		{
			name: "中途guard切号仅移除已删条目并跳出外层循环",
			trigger: func(_ *testing.T, _ string, a *app, _ context.CancelFunc) {
				a.mu.Lock()
				a.summoner.SummonerID = 99999
				a.mu.Unlock()
			},
			wantStatus:     http.StatusConflict,
			wantErrContain: "客户端登录账号已变化",
		},
		{
			name: "中途ctx取消仅移除已删条目并跳出外层循环",
			trigger: func(_ *testing.T, _ string, _ *app, cancel context.CancelFunc) {
				cancel()
			},
			wantStatus:     http.StatusBadGateway,
			wantErrContain: "已取消清空出装方案",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			storeDir := t.TempDir()
			f1 := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
			f2 := filepath.Join(recDir, "deep-legends-mayhem-236-topGames.json")
			if err := os.WriteFile(f2, []byte(`{"uid":"deep-legends-mayhem-236-topGames","title":"强攻","blocks":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			champRecDir := filepath.Join(installRoot, "Config", "Champions", "Ryze", "Recommended")
			champFile := r327CopyFixture(t, champRecDir, "item-set-clear", "legacy-v1-middle.json", "legacy-v1-middle.json")

			resolvedRecDir, err := filepath.EvalSymlinks(recDir)
			if err != nil {
				t.Fatal(err)
			}
			raw1, _ := os.ReadFile(f1)
			raw2, _ := os.ReadFile(f2)

			lcuDoc := map[string]any{
				"accountId": float64(7105),
				"itemSets": []any{
					map[string]any{"uid": "deep-legends-v1-13-middle", "title": "DL", "blocks": []any{}},
				},
			}
			fake := newR327ClearFakeLCU(installRoot, lcuDoc)
			a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 405, AccountID: 7105, PUUID: "puuid-r327-abort"})

			manifest := newEmptyMayhemManifest()
			manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(raw1))
			manifest.record(resolvedRecDir, "deep-legends-mayhem-236-topGames.json", "deep-legends-mayhem-236-topGames", 236, mayhemItemSetKindTopGames, mayhemSHA256Hex(raw2))
			// 额外记录一条磁盘上不存在的旧清单项，验证 incomplete 模式下不会按差集清空它。
			manifest.record(resolvedRecDir, "deep-legends-mayhem-99-topGames.json", "deep-legends-mayhem-99-topGames", 99, mayhemItemSetKindTopGames, mayhemSHA256Hex([]byte("unscanned")))
			a.itemSetMu.Lock()
			if err := a.saveMayhemManifestLocked(manifest); err != nil {
				a.itemSetMu.Unlock()
				t.Fatal(err)
			}
			a.itemSetMu.Unlock()
			r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{
				{145, mayhemItemSetKindTopWinRate},
				{236, mayhemItemSetKindTopGames},
				{99, mayhemItemSetKindTopGames},
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var mu sync.Mutex
			var removedFirstName string
			var removeCount atomic.Int32
			origRemove := clearItemSetRemoveFile
			t.Cleanup(func() { clearItemSetRemoveFile = origRemove })
			clearItemSetRemoveFile = func(root *os.Root, name string) error {
				err := origRemove(root, name)
				if err == nil && removeCount.Add(1) == 1 {
					mu.Lock()
					removedFirstName = name
					mu.Unlock()
					tc.trigger(t, installRoot, a, cancel)
				}
				return err
			}

			req := httptest.NewRequest(http.MethodPost, "/api/facade/apply", strings.NewReader(`{"action":"clear-item-sets"}`)).WithContext(ctx)
			rec := httptest.NewRecorder()
			a.handleFacadeApply(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d body=%q, want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			if !strings.Contains(rec.Body.String(), tc.wantErrContain) {
				t.Fatalf("body=%q, want contain %q", rec.Body.String(), tc.wantErrContain)
			}

			mu.Lock()
			firstRemoved := removedFirstName
			mu.Unlock()
			if firstRemoved == "" {
				t.Fatal("预期至少删除了第 1 个受管文件后再触发中止")
			}

			secondName := "deep-legends-mayhem-236-topGames.json"
			firstTarget := clearMayhemTarget{145, mayhemItemSetKindTopWinRate}
			secondTarget := clearMayhemTarget{236, mayhemItemSetKindTopGames}
			if firstRemoved == secondName {
				secondName = "deep-legends-mayhem-145-topWinRate.json"
				firstTarget, secondTarget = secondTarget, firstTarget
			}

			// 验证：确已删除的第 1 项移出清单与缓存；未扫描的第 2 项与第 3 项清单与缓存全部保留。
			a.itemSetMu.Lock()
			after := a.loadMayhemManifestLocked()
			a.itemSetMu.Unlock()
			if _, exists := after.lookup(resolvedRecDir, firstRemoved); exists {
				t.Fatalf("确已删除的文件 %s 应从归属清单移除", firstRemoved)
			}
			if _, exists := after.lookup(resolvedRecDir, secondName); !exists {
				t.Fatalf("中止后未删除的文件 %s 必须保留在归属清单", secondName)
			}
			if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-99-topGames.json"); !exists {
				t.Fatal("扫描未完成（incomplete）时不得按差集清空其余清单条目")
			}

			w1, _, p1 := a.lookupMayhemWritten(accountKey, gameKey, firstTarget.championID, []string{firstTarget.kind})
			if len(w1) != 0 || len(p1) != 1 {
				t.Fatalf("已删项 %+v 的内存缓存应精准清除: written=%v pending=%v", firstTarget, w1, p1)
			}
			w2, _, _ := a.lookupMayhemWritten(accountKey, gameKey, secondTarget.championID, []string{secondTarget.kind})
			if len(w2) != 1 {
				t.Fatalf("未删项 %+v 的内存缓存必须保留: written=%v", secondTarget, w2)
			}
			w3, _, _ := a.lookupMayhemWritten(accountKey, gameKey, 99, []string{mayhemItemSetKindTopGames})
			if len(w3) != 1 {
				t.Fatalf("未完成扫描时其余缓存条目必须保留: written=%v", w3)
			}

			// 验证中止级错误已立即跳出外层 targets 循环，未触碰 Champions 子目录与 LCU。
			if !r326Exists(champFile) {
				t.Fatal("中止级错误后必须立即跳出外层 targets 循环，不得继续删除 Champions 子目录")
			}
			putCalls, _, _ := fake.snapshot()
			if putCalls != 0 {
				t.Fatalf("中止级错误后不应执行 LCU 清理，实际 putCalls=%d", putCalls)
			}
		})
	}
}

func TestR327ClearItemSetsPartialRemovePreciselyClearsCachePerChampionKind(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()

	// 同英雄 145 有两个流派（topWinRate 成功删、topGames 删除失败），另有一个英雄 236（成功删）。
	ok145 := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	fail145 := filepath.Join(recDir, "deep-legends-mayhem-145-topGames.json")
	if err := os.WriteFile(fail145, []byte(`{"uid":"deep-legends-mayhem-145-topGames","title":"常用","blocks":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ok236 := filepath.Join(recDir, "deep-legends-mayhem-236-topGames.json")
	if err := os.WriteFile(ok236, []byte(`{"uid":"deep-legends-mayhem-236-topGames","title":"强攻","blocks":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	rawOk145, _ := os.ReadFile(ok145)
	rawFail145, _ := os.ReadFile(fail145)
	rawOk236, _ := os.ReadFile(ok236)

	const (
		accountKey = "puuid:puuid-r327-partial-cache"
		gameKey    = "game:2001"
	)
	fake := newR327ClearFakeLCU(installRoot, nil)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 406, AccountID: 7106, PUUID: "puuid-r327-partial-cache"})

	manifest := newEmptyMayhemManifest()
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(rawOk145))
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topGames.json", "deep-legends-mayhem-145-topGames", 145, mayhemItemSetKindTopGames, mayhemSHA256Hex(rawFail145))
	manifest.record(resolvedRecDir, "deep-legends-mayhem-236-topGames.json", "deep-legends-mayhem-236-topGames", 236, mayhemItemSetKindTopGames, mayhemSHA256Hex(rawOk236))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()

	r327RecordAutoWritten(a, accountKey, gameKey, []clearMayhemTarget{
		{145, mayhemItemSetKindTopWinRate},
		{145, mayhemItemSetKindTopGames},
		{236, mayhemItemSetKindTopGames},
	})

	origRemove := clearItemSetRemoveFile
	t.Cleanup(func() { clearItemSetRemoveFile = origRemove })
	clearItemSetRemoveFile = func(root *os.Root, name string) error {
		if name == "deep-legends-mayhem-145-topGames.json" {
			return errors.New("busy")
		}
		return origRemove(root, name)
	}

	rec := r327PostFacadeClearItemSets(a)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
	}

	// 验证清单：已删 2 项移除，失败 1 项保留。
	a.itemSetMu.Lock()
	after := a.loadMayhemManifestLocked()
	a.itemSetMu.Unlock()
	if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json"); exists {
		t.Fatal("145 topWinRate 应从清单移除")
	}
	if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-236-topGames.json"); exists {
		t.Fatal("236 topGames 应从清单移除")
	}
	if _, exists := after.lookup(resolvedRecDir, "deep-legends-mayhem-145-topGames.json"); !exists {
		t.Fatal("删除失败的 145 topGames 应保留在清单")
	}

	// 验证内存缓存：按 (championID, kind) 精准清除已删项、保留失败项，绝不因单文件失败漏清。
	written145, _, pending145 := a.lookupMayhemWritten(accountKey, gameKey, 145, []string{mayhemItemSetKindTopWinRate, mayhemItemSetKindTopGames})
	if len(written145) != 1 || written145[0].Kind != mayhemItemSetKindTopGames || len(pending145) != 1 || pending145[0] != mayhemItemSetKindTopWinRate {
		t.Fatalf("145 缓存应精准移除 topWinRate 并保留 topGames: written=%+v pending=%v", written145, pending145)
	}
	written236, _, pending236 := a.lookupMayhemWritten(accountKey, gameKey, 236, []string{mayhemItemSetKindTopGames})
	if len(written236) != 0 || len(pending236) != 1 {
		t.Fatalf("236 缓存应精准清除: written=%+v pending=%v", written236, pending236)
	}
	state := a.existingMayhemAutoState()
	state.mu.Lock()
	gameRec := state.games[mayhemAutoCompositeKey(accountKey, gameKey)]
	applied145 := gameRec.appliedChamps[145]
	writtenChamp236 := gameRec.writtenChamps[236]
	state.mu.Unlock()
	if applied145 {
		t.Fatal("145 已有 kind 被删除，appliedChamps[145] 必须清除以允许重新写入")
	}
	if writtenChamp236 {
		t.Fatal("236 全部 kind 已删除，writtenChamps[236] 必须清除")
	}
}

func TestR327ClearItemSetsWindowsCaseInsensitiveManifestKeys(t *testing.T) {
	if got := normalizeClearItemSetFileKeyForOS("DEEP-LEGENDS-MAYHEM-236-TOPGAMES.JSON", "windows"); got != "deep-legends-mayhem-236-topgames.json" {
		t.Fatalf("windows normalized key = %q", got)
	}
	if got := normalizeClearItemSetFileKeyForOS("DEEP-LEGENDS-MAYHEM-236-TOPGAMES.JSON", "linux"); got != "DEEP-LEGENDS-MAYHEM-236-TOPGAMES.JSON" {
		t.Fatalf("linux normalized key = %q", got)
	}

	storeDir := t.TempDir()
	a := r327NewApp(t, nil, storeDir, Summoner{})
	recDir := filepath.Join(t.TempDir(), "Config", "Global", "Recommended")

	seedManifest := func() {
		manifest := newEmptyMayhemManifest()
		manifest.record(recDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex([]byte("1")))
		manifest.record(recDir, "deep-legends-mayhem-236-topGames.json", "deep-legends-mayhem-236-topGames", 236, mayhemItemSetKindTopGames, mayhemSHA256Hex([]byte("2")))
		a.itemSetMu.Lock()
		defer a.itemSetMu.Unlock()
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			t.Fatal(err)
		}
	}

	// Windows completed 模式：磁盘大写文件名失败后，清单内驼峰文件名必须被保留，另一条被移除。
	seedManifest()
	failedWin := map[string]bool{
		normalizeClearItemSetFileKeyForOS("DEEP-LEGENDS-MAYHEM-236-TOPGAMES.JSON", "windows"): true,
	}
	a.itemSetMu.Lock()
	cleared, targets, err := a.syncMayhemManifestAfterClearForOSLocked(recDir, clearGlobalDirCompleted, nil, failedWin, "windows")
	afterWin := a.loadMayhemManifestLocked()
	a.itemSetMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if cleared != 1 || !targets[clearMayhemTarget{145, mayhemItemSetKindTopWinRate}] {
		t.Fatalf("windows completed cleared=%d targets=%+v", cleared, targets)
	}
	if _, exists := afterWin.lookup(recDir, "deep-legends-mayhem-236-topGames.json"); !exists {
		t.Fatal("Windows 大小写差异下的删除失败条目必须保留在归属清单中")
	}
	if _, exists := afterWin.lookup(recDir, "deep-legends-mayhem-145-topWinRate.json"); exists {
		t.Fatal("非失败条目应从归属清单移除")
	}

	// Windows incomplete 模式：仅移除 removedGlobalFiles 中大小写不敏感匹配的条目。
	seedManifest()
	removedWin := map[string]bool{
		normalizeClearItemSetFileKeyForOS("DEEP-LEGENDS-MAYHEM-145-TOPWINRATE.JSON", "windows"): true,
	}
	a.itemSetMu.Lock()
	clearedInc, targetsInc, err := a.syncMayhemManifestAfterClearForOSLocked(recDir, clearGlobalDirIncomplete, removedWin, nil, "windows")
	afterInc := a.loadMayhemManifestLocked()
	a.itemSetMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if clearedInc != 1 || !targetsInc[clearMayhemTarget{145, mayhemItemSetKindTopWinRate}] {
		t.Fatalf("windows incomplete cleared=%d targets=%+v", clearedInc, targetsInc)
	}
	if _, exists := afterInc.lookup(recDir, "deep-legends-mayhem-145-topWinRate.json"); exists {
		t.Fatal("Windows incomplete 模式下已删条目（忽略大小写）应移除")
	}
	if _, exists := afterInc.lookup(recDir, "deep-legends-mayhem-236-topGames.json"); !exists {
		t.Fatal("Windows incomplete 模式下未删条目必须保留")
	}

	// Linux 大小写敏感模式：不同大小写的失败键不应误匹配。
	seedManifest()
	failedLinux := map[string]bool{
		normalizeClearItemSetFileKeyForOS("DEEP-LEGENDS-MAYHEM-236-TOPGAMES.JSON", "linux"): true,
	}
	a.itemSetMu.Lock()
	clearedLinux, _, err := a.syncMayhemManifestAfterClearForOSLocked(recDir, clearGlobalDirCompleted, nil, failedLinux, "linux")
	a.itemSetMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if clearedLinux != 2 {
		t.Fatalf("linux 大小写敏感模式下不应将大写键匹配到驼峰条目，cleared=%d want 2", clearedLinux)
	}
}

func TestR327ClearItemSetsUnreadableNonAppFileDoesNotBlockLCUAndRedactsLogs(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("Windows 或 root 环境不支持通过文件权限 0000 模拟不可读文件")
	}
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()

	appFile := r327CopyFixture(t, recDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	appRaw, _ := os.ReadFile(appFile)
	unreadableFile := r327CopyFixture(t, recDir, "mayhem-sweep", "user-custom-set.json", "player-locked-secret.json")
	if err := os.Chmod(unreadableFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableFile, 0o600) })

	lcuDoc := map[string]any{
		"accountId": float64(7107),
		"itemSets": []any{
			map[string]any{"uid": "deep-legends-v1-13-middle", "title": "DL · 中路", "blocks": []any{}},
			map[string]any{"uid": "user-lcu-custom", "title": "玩家方案", "blocks": []any{}},
		},
	}
	fake := newR327ClearFakeLCU(installRoot, lcuDoc)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 407, AccountID: 7107, PUUID: "puuid-r327-unreadable"})

	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	manifest := newEmptyMayhemManifest()
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(appRaw))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()
	r327RecordAutoWritten(a, "puuid:puuid-r327-unreadable", "game:3001", []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

	rec := r327PostFacadeClearItemSets(a)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%q, want 502", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "部分出装方案文件读取失败") {
		t.Fatalf("返回给界面的错误应为中文提示，实际 body=%q", body)
	}
	for _, forbidden := range []string{"permission denied", "open ", installRoot, "player-locked-secret.json"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("不应向界面透传底层路径/英文错误 %q: body=%q", forbidden, body)
		}
	}

	// 验证磁盘本应用文件已删、不可读玩家文件保留、归属清单与缓存已精准清理。
	if r326Exists(appFile) {
		t.Fatal("本应用磁盘文件应当已被删除")
	}
	if !r326Exists(unreadableFile) {
		t.Fatal("不可读的非本应用文件必须保留")
	}
	if a.hasMayhemManagedEntries() {
		t.Fatal("已删本应用文件的归属清单应同步移除")
	}
	written, _, pending := a.lookupMayhemWritten("puuid:puuid-r327-unreadable", "game:3001", 145, []string{mayhemItemSetKindTopWinRate})
	if len(written) != 0 || len(pending) != 1 {
		t.Fatalf("已删本应用文件的内存缓存应同步清除: written=%v pending=%v", written, pending)
	}

	// 验证单文件可恢复读错误不阻断 LCU 清理。
	putCalls, finalDoc, _ := fake.snapshot()
	if putCalls != 1 {
		t.Fatalf("单文件读错误不应阻断 LCU 清理，实际 putCalls=%d want 1", putCalls)
	}
	remainingSets, _ := finalDoc["itemSets"].([]any)
	if len(remainingSets) != 1 {
		t.Fatalf("LCU 应只保留 1 条玩家方案，实际 %#v", remainingSets)
	}

	// 验证失败诊断日志包含 item_sets_* 计数与脱敏中文 reason，且不泄露路径/用户名。
	logData, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logData)
	for _, want := range []string{
		`"event":"facade_apply"`,
		`"action":"clear-item-sets"`,
		`"result":"failed"`,
		`"item_sets_removed":2`,
		`"item_sets_disk_removed":1`,
		`"item_sets_lcu_removed":1`,
		`"item_sets_manifest_cleared":1`,
		`"reason":"部分出装方案文件读取失败，请检查文件占用或目录权限"`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("失败诊断日志缺少 %s: %s", want, logText)
		}
	}
	for _, forbidden := range []string{installRoot, "permission denied", "player-locked-secret.json", "puuid-r327-unreadable"} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("失败诊断日志泄露 %q: %s", forbidden, logText)
		}
	}
}

func TestR327ClearItemSetsDiagnosticReasonRedaction(t *testing.T) {
	pathErr := &os.PathError{
		Op:   "open",
		Path: `/Users/alice/Riot Games/League of Legends/Config/Global/Recommended/player.json`,
		Err:  os.ErrPermission,
	}
	gotPOSIX := safeClearItemSetDiagnosticReason(pathErr)
	if strings.Contains(gotPOSIX, "alice") || strings.Contains(gotPOSIX, "player.json") {
		t.Fatalf("POSIX 路径未脱敏: %q", gotPOSIX)
	}

	winErr := errors.New(`open C:\Users\Bob\Games\League\Config\Global\Recommended\my-set.json: access is denied`)
	gotWin := safeClearItemSetDiagnosticReason(winErr)
	if strings.Contains(gotWin, "Bob") || strings.Contains(gotWin, "my-set.json") {
		t.Fatalf("Windows 路径未脱敏: %q", gotWin)
	}

	urlErr := errors.New("request https://127.0.0.1:2999/lol-item-sets/v1/item-sets/12345/sets failed")
	gotURL := safeClearItemSetDiagnosticReason(urlErr)
	if !strings.Contains(gotURL, "https://127.0.0.1:2999/…") || strings.Contains(gotURL, "12345") {
		t.Fatalf("URL 脱敏异常: %q", gotURL)
	}
}

func TestR327ClearItemSetsDeletesPlayerEditedAppSetPerD4AndKeepsSweepProtected(t *testing.T) {
	// 1. 先验证 R326 局末自动清扫仍按原规则保护玩家手改过（SHA 变、UID 未变）的海斗方案。
	sweepInstallRoot, sweepRecDir := newR325MayhemInstallDir(t)
	sweepFile := r327CopyFixture(t, sweepRecDir, "item-set-clear", "mayhem-untracked-orphan.json", "deep-legends-mayhem-145-topWinRate.json")
	origBytes, err := os.ReadFile(sweepFile)
	if err != nil {
		t.Fatal(err)
	}
	editedContent := []byte(`{"uid":"deep-legends-mayhem-145-topWinRate","title":"玩家手改后的海斗出装","type":"global","map":"any","mode":"any","blocks":[{"type":"自改装备","items":[{"id":"3089","count":1}]}]}`)
	if err := os.WriteFile(sweepFile, editedContent, 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedSweepRecDir, err := filepath.EvalSymlinks(sweepRecDir)
	if err != nil {
		t.Fatal(err)
	}
	sweepFake := newR327ClearFakeLCU(sweepInstallRoot, nil)
	sweepApp := r327NewApp(t, sweepFake.client(), t.TempDir(), Summoner{SummonerID: 408, AccountID: 7108, PUUID: "puuid-r327-d4-sweep"})
	sweepManifest := newEmptyMayhemManifest()
	sweepManifest.record(resolvedSweepRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(origBytes))
	sweepApp.itemSetMu.Lock()
	if err := sweepApp.saveMayhemManifestLocked(sweepManifest); err != nil {
		sweepApp.itemSetMu.Unlock()
		t.Fatal(err)
	}
	sweepApp.itemSetMu.Unlock()

	sweepRes := sweepApp.sweepMayhemManagedItemSets(context.Background(), sweepFake.client(), mayhemSweepReasonGameEnd, time.Now())
	if sweepRes.removed != 0 || !r326Exists(sweepFile) {
		t.Fatalf("局末自动清扫必须继续保护手改文件: sweepRes=%+v exists=%v", sweepRes, r326Exists(sweepFile))
	}

	// 2. 验证主控决定 D4：手动「清空出装方案」时，清单内被玩家手改过（SHA 变、UID 未变）的本应用方案照样删除，
	//    同时同步移除归属清单与内存缓存；而 UID 被改为非本应用的同名文件仍必须保留。
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	editedAppFile := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(editedAppFile, editedContent, 0o600); err != nil {
		t.Fatal(err)
	}
	spoofedNonApp := r327CopyFixture(t, recDir, "item-set-clear", "spoofed-filename-player.json", "deep-legends-mayhem-145-topGames.json")

	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	fake := newR327ClearFakeLCU(installRoot, nil)
	a := r327NewApp(t, fake.client(), storeDir, Summoner{SummonerID: 409, AccountID: 7109, PUUID: "puuid-r327-d4-manual"})
	manifest := newEmptyMayhemManifest()
	// 清单记录的是手改前的旧 SHA-256，与磁盘当前内容不同，但文件内 UID 仍是 deep-legends-mayhem-145-topWinRate。
	manifest.record(resolvedRecDir, "deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topWinRate", 145, mayhemItemSetKindTopWinRate, mayhemSHA256Hex(origBytes))
	a.itemSetMu.Lock()
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.itemSetMu.Unlock()
		t.Fatal(err)
	}
	a.itemSetMu.Unlock()
	r327RecordAutoWritten(a, "puuid:puuid-r327-d4-manual", "game:4001", []clearMayhemTarget{{145, mayhemItemSetKindTopWinRate}})

	rec := r327PostFacadeClearItemSets(a)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var resp facadeState
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ClearedItemSets == nil || resp.ClearedItemSets.Removed != 1 || resp.ClearedItemSets.DiskRemoved != 1 || resp.ClearedItemSets.ManifestCleared != 1 {
		t.Fatalf("clearedItemSets = %+v, want removed=1 disk=1 manifest=1", resp.ClearedItemSets)
	}
	if r326Exists(editedAppFile) {
		t.Fatal("按 D4 决定：手动清空时，手改过内容但 UID 未变的本应用方案必须照样删除")
	}
	if !r326Exists(spoofedNonApp) {
		t.Fatal("UID 已被改为非本应用的文件必须保留")
	}
	if a.hasMayhemManagedEntries() {
		t.Fatal("手动清空后归属清单应同步清空")
	}
	written, _, pending := a.lookupMayhemWritten("puuid:puuid-r327-d4-manual", "game:4001", 145, []string{mayhemItemSetKindTopWinRate})
	if len(written) != 0 || len(pending) != 1 {
		t.Fatalf("手动清空后内存缓存应同步清除: written=%v pending=%v", written, pending)
	}
}

func TestR327ClearItemSetsLCUReadbackUsesJSONNumberPrecision(t *testing.T) {
	// 9007199254740993 与 9007199254740992 在 float64 下相等，但在 json.Number 下不等。
	// 若回读解码未使用 UseNumber()，下方篡改会被误判为相等；启用 UseNumber() 后可精准检出变化。
	const (
		initialDoc = `{"accountId":7110,"itemSets":[{"uid":"deep-legends-v1-13-middle","title":"DL","blocks":[]},{"uid":"user-big-int","title":"保留","bigInt":9007199254740993,"blocks":[]}]}`
		mutatedDoc = `{"accountId":7110,"itemSets":[{"uid":"user-big-int","title":"保留","bigInt":9007199254740992,"blocks":[]}]}`
	)
	var getCount atomic.Int32
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			n := getCount.Add(1)
			payload := initialDoc
			if n >= 3 {
				payload = mutatedDoc
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		}
		if req.Method == http.MethodPut {
			_, _ = io.ReadAll(req.Body)
			return r325JSONResponse(http.StatusNoContent, nil), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})

	_, err := clearDeepLegendsLCUItemSets(context.Background(), client, Summoner{SummonerID: 410, AccountID: 7110}, nil)
	if err == nil || !strings.Contains(err.Error(), "出装方案清理后集合发生变化") {
		t.Fatalf("期望 UseNumber() 精准检出大整数末位变化，实际 err=%v", err)
	}
}
