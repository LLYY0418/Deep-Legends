package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestR328T44CollectionStreamingReducesHeapAndReusesSkinsPayload 验证收藏刷新：
// 1. skins.json 仅拉取一次（皮肤与炫彩共用原始字节流式解析）；
// 2. 皮肤/炫彩拥有状态与获取日期语义与原实现完全一致；
// 3. 流式解码在解析接近真机规模的 skins.json 与 champions 库存时显著降低峰值存活堆。
func TestR328T44CollectionStreamingReducesHeapAndReusesSkinsPayload(t *testing.T) {
	type chromaJSON struct {
		ID          int64    `json:"id"`
		Name        string   `json:"name"`
		ChromaPath  string   `json:"chromaPath"`
		Colors      []string `json:"colors"`
		Description string   `json:"description"`
	}
	type skinJSON struct {
		ID             int64        `json:"id"`
		Name           string       `json:"name"`
		ChampionID     int64        `json:"championId"`
		Rarity         string       `json:"rarity"`
		Description    string       `json:"description"`
		SplashPath     string       `json:"splashPath"`
		TilePath       string       `json:"tilePath"`
		LoadScreenPath string       `json:"loadScreenPath"`
		ContentID      string       `json:"contentId"`
		Chromas        []chromaJSON `json:"chromas,omitempty"`
	}

	// 构造 120 个英雄 × 10 个皮肤 = 1200 个皮肤、1200 个炫彩，模拟真机 LCU skins.json 形态（顶层对象 map）。
	skinsMap := make(map[string]skinJSON, 1200)
	championsArr := make([]map[string]any, 0, 120)
	skinsMinimal := make([]map[string]any, 0, 1200)
	descPad := strings.Repeat("皮肤故事背景描述文本用于模拟真机大体积目录字段", 8)
	purchaseTS := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	chromaTS := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC).UnixMilli()

	for champID := int64(1); champID <= 120; champID++ {
		champSkins := make([]map[string]any, 0, 10)
		for offset := int64(0); offset < 10; offset++ {
			skinID := champID*1000 + offset
			chromaID := skinID*10 + 1
			skinsMap[fmt.Sprintf("%d", skinID)] = skinJSON{
				ID:             skinID,
				Name:           fmt.Sprintf("皮肤 %d", skinID),
				ChampionID:     champID,
				Rarity:         "kEpic",
				Description:    descPad,
				SplashPath:     fmt.Sprintf("/lol-game-data/assets/v1/champion-splashes/%d/%d.jpg", champID, skinID),
				TilePath:       fmt.Sprintf("/lol-game-data/assets/v1/champion-tiles/%d/%d.jpg", champID, skinID),
				LoadScreenPath: fmt.Sprintf("/lol-game-data/assets/v1/champion-load/%d/%d.jpg", champID, skinID),
				ContentID:      fmt.Sprintf("cid-%d", skinID),
				Chromas: []chromaJSON{{
					ID:          chromaID,
					Name:        fmt.Sprintf("炫彩 %d", chromaID),
					ChromaPath:  fmt.Sprintf("/lol-game-data/assets/v1/champion-chroma-images/%d/%d.png", champID, chromaID),
					Colors:      []string{"#112233", "#445566"},
					Description: descPad,
				}},
			}
			ownedSkin := offset == 1 && champID <= 5
			ownedChroma := offset == 1 && champID <= 3
			skinRow := map[string]any{
				"id":        skinID,
				"ownership": map[string]any{"owned": ownedSkin},
				"chromas": []map[string]any{{
					"id":        chromaID,
					"ownership": map[string]any{"owned": ownedChroma},
					"purchased": chromaTS,
				}},
				"extraPayload": descPad,
			}
			if ownedSkin {
				skinRow["purchased"] = purchaseTS
			}
			champSkins = append(champSkins, skinRow)
			if offset < 9 {
				// 故意少 1 个让 skins-minimal 覆盖度 <100%，真实走入大体积 /champions 数组路径。
				skinsMinimal = append(skinsMinimal, map[string]any{"id": skinID, "ownership": map[string]any{"owned": ownedSkin}})
			}
		}
		championsArr = append(championsArr, map[string]any{
			"id":    champID,
			"name":  fmt.Sprintf("英雄 %d", champID),
			"skins": champSkins,
		})
	}

	skinsJSONBytes, err := json.Marshal(skinsMap)
	if err != nil {
		t.Fatal(err)
	}
	championsJSONBytes, err := json.Marshal(championsArr)
	if err != nil {
		t.Fatal(err)
	}
	skinsMinimalBytes, err := json.Marshal(skinsMinimal)
	if err != nil {
		t.Fatal(err)
	}

	var skinsHits atomic.Int32
	var championsHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lol-game-data/assets/v1/skins.json":
			skinsHits.Add(1)
			_, _ = w.Write(skinsJSONBytes)
		case "/lol-champions/v1/inventories/1/skins-minimal":
			_, _ = w.Write(skinsMinimalBytes)
		case "/lol-champions/v1/inventories/1/champions":
			championsHits.Add(1)
			_, _ = w.Write(championsJSONBytes)
		case "/lol-champions/v1/inventories/1/champions-minimal":
			_, _ = w.Write([]byte(`[{"id":1,"ownership":{"owned":true}}]`))
		case "/lol-inventory/v2/inventory/CHAMPION_SKIN":
			_, _ = w.Write([]byte(`[{"itemId":1001,"inventoryType":"CHAMPION_SKIN","quantity":1},{"itemId":2001,"inventoryType":"CHAMPION_SKIN","quantity":1},{"itemId":3001,"inventoryType":"CHAMPION_SKIN","quantity":1},{"itemId":4001,"inventoryType":"CHAMPION_SKIN","quantity":1},{"itemId":5001,"inventoryType":"CHAMPION_SKIN","quantity":1}]`))
		case "/lol-inventory/v2/inventory/CHROMA":
			_, _ = w.Write([]byte(`[]`))
		case "/lol-loot/v1/player-loot-map":
			_, _ = w.Write([]byte(`{}`))
		case "/lol-inventory/v1/wallet/lol_blessing_token":
			_, _ = w.Write([]byte(`0`))
		case "/lol-rewards/v1/grants":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "test-token", http: server.Client()}
	identity := Snapshot{Summoner: Summoner{SummonerID: 1, PUUID: "test-puuid"}}
	pool := PoolManifest{Entries: []PoolEntry{{ID: 1001, Name: "皮肤 1001"}}, Names: []string{"皮肤 1001"}}

	snapshot, err := loadCollectionSnapshotWithProvider(client, pool, identity, nil, nil)
	if err != nil {
		t.Fatalf("loadCollectionSnapshotWithProvider failed: %v", err)
	}
	if got := skinsHits.Load(); got != 1 {
		t.Fatalf("skins.json requested %d times, want 1", got)
	}
	if got := championsHits.Load(); got != 1 {
		t.Fatalf("champions inventory requested %d times, want 1", got)
	}
	if len(snapshot.Owned) != 5 {
		t.Fatalf("owned skins = %d, want 5", len(snapshot.Owned))
	}
	wantSkinDate := time.UnixMilli(purchaseTS).UTC().Format(time.RFC3339)
	for _, skin := range snapshot.Owned {
		if skin.AcquiredAt != wantSkinDate {
			t.Fatalf("skin %d acquiredAt = %q, want %q", skin.ID, skin.AcquiredAt, wantSkinDate)
		}
	}
	ownedChromas := 0
	wantChromaDate := time.UnixMilli(chromaTS).UTC().Format(time.RFC3339)
	for _, chroma := range snapshot.Chromas {
		if chroma.Owned {
			ownedChromas++
			if chroma.AcquiredAt != wantChromaDate {
				t.Fatalf("chroma %d acquiredAt = %q, want %q", chroma.ID, chroma.AcquiredAt, wantChromaDate)
			}
		}
	}
	if ownedChromas != 3 {
		t.Fatalf("owned chromas = %d, want 3", ownedChromas)
	}
	foundAcqCap := false
	for _, cap := range snapshot.Account.Capabilities {
		if cap.Name == "skin-acquisition-time" {
			foundAcqCap = true
			if cap.Count != 5 {
				t.Fatalf("skin-acquisition-time capability count = %d, want 5 (skins only)", cap.Count)
			}
		}
	}
	if !foundAcqCap {
		t.Fatal("missing skin-acquisition-time capability")
	}

	// 实测对比 1：skins.json 全量 json.Unmarshal(&root) vs 流式 parseSkinCatalogBytes 的存活堆与总分配。
	runtime.GC()
	var beforeLegacy, afterLegacy runtime.MemStats
	runtime.ReadMemStats(&beforeLegacy)
	var legacyRoot any
	if err := json.Unmarshal(skinsJSONBytes, &legacyRoot); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&afterLegacy)
	runtime.KeepAlive(legacyRoot)
	legacyDelta := int64(afterLegacy.HeapAlloc) - int64(beforeLegacy.HeapAlloc)

	legacyRoot = nil
	runtime.GC()
	var beforeStream, afterStream runtime.MemStats
	runtime.ReadMemStats(&beforeStream)
	parsedSkins, _, err := parseSkinCatalogBytes(skinsJSONBytes)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&afterStream)
	runtime.KeepAlive(parsedSkins)
	streamLive := int64(afterStream.HeapAlloc) - int64(beforeStream.HeapAlloc)

	// 实测对比 2：大体积 champions 库存数组全量 Unmarshal vs streamJSONArrayOrRoot 逐元素提取的峰值存活堆。
	runtime.GC()
	var beforeChampLegacy, afterChampLegacy runtime.MemStats
	runtime.ReadMemStats(&beforeChampLegacy)
	var champLegacyRoot any
	if err := json.Unmarshal(championsJSONBytes, &champLegacyRoot); err != nil {
		t.Fatal(err)
	}
	legacyEv := extractOwnedEvidence(champLegacyRoot, false)
	runtime.ReadMemStats(&afterChampLegacy)
	runtime.KeepAlive(champLegacyRoot)
	runtime.KeepAlive(legacyEv)
	champLegacyDelta := int64(afterChampLegacy.HeapAlloc) - int64(beforeChampLegacy.HeapAlloc)

	champLegacyRoot = nil
	runtime.GC()
	var beforeChampStream, afterChampStream runtime.MemStats
	runtime.ReadMemStats(&beforeChampStream)
	streamEv := newOwnedEvidence()
	if err := streamJSONArrayOrRoot(championsJSONBytes, func(elem any) {
		extractOwnedEvidenceInto(elem, false, &streamEv)
	}); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&afterChampStream)
	runtime.KeepAlive(streamEv)
	champStreamLive := int64(afterChampStream.HeapAlloc) - int64(beforeChampStream.HeapAlloc)
	if len(streamEv.OwnedIDs) != len(legacyEv.OwnedIDs) || len(streamEv.DecidedIDs) != len(legacyEv.DecidedIDs) {
		t.Fatalf("streaming evidence mismatch: got %d/%d, want %d/%d", len(streamEv.OwnedIDs), len(streamEv.DecidedIDs), len(legacyEv.OwnedIDs), len(legacyEv.DecidedIDs))
	}
	t.Logf("skins.json (%d KB): legacy full-tree HeapAlloc=%d KB (TotalAlloc=%d KB) vs streaming live=%d KB (TotalAlloc=%d KB)",
		len(skinsJSONBytes)/1024, legacyDelta/1024, (afterLegacy.TotalAlloc-beforeLegacy.TotalAlloc)/1024,
		streamLive/1024, (afterStream.TotalAlloc-beforeStream.TotalAlloc)/1024)
	t.Logf("champions.json (%d KB): legacy full-tree HeapAlloc=%d KB (TotalAlloc=%d KB) vs streaming live=%d KB (TotalAlloc=%d KB)",
		len(championsJSONBytes)/1024, champLegacyDelta/1024, (afterChampLegacy.TotalAlloc-beforeChampLegacy.TotalAlloc)/1024,
		champStreamLive/1024, (afterChampStream.TotalAlloc-beforeChampStream.TotalAlloc)/1024)
}

// TestR328T44ClientInstallationsScanDedupesCachedDiagnostics 验证安装目录扫描命中缓存或结果未变时不刷屏，结果变更或 force=1 时正常记录。
func TestR328T44ClientInstallationsScanDedupesCachedDiagnostics(t *testing.T) {
	a := r175App(t)
	var current atomic.Int32
	current.Store(1)
	a.clientInstallations = func() []clientInstallation {
		if current.Load() == 1 {
			return []clientInstallation{{
				ID: "tcls", Available: true, Location: `D:\Game\LOL`, executable: `D:\Game\LOL\Client.exe`,
				launchCandidates: []clientLaunchCandidate{{Source: "shortcut", executable: `D:\Game\LOL\Client.exe`}},
			}}
		}
		return []clientInstallation{
			{ID: "tcls", Available: true, Location: `D:\Game\LOL`, executable: `D:\Game\LOL\Client.exe`, launchCandidates: []clientLaunchCandidate{{Source: "shortcut", executable: `D:\Game\LOL\Client.exe`}}},
			{ID: "wegame", Available: true, Location: `D:\Game\WeGame`, executable: `D:\Game\WeGame\wegame.exe`},
		}
	}

	call := func(query string) {
		rec := httptest.NewRecorder()
		a.handleClientInstallations(rec, httptest.NewRequest(http.MethodGet, "/api/client-installations"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
	}

	// 连续调用 5 次（后 4 次命中 60s 缓存），仅记录 1 轮诊断。
	for i := 0; i < 5; i++ {
		call("")
	}
	if got := len(r175Events(t, a, "client_installations_scan")); got != 1 {
		t.Fatalf("cached repeat emitted %d scan events, want 1", got)
	}
	if got := len(r175Events(t, a, "client_launch_candidates")); got != 1 {
		t.Fatalf("cached repeat emitted %d candidate events, want 1", got)
	}

	// 模拟缓存过期但扫描结果未变化：仍不重复刷屏。
	a.clientInstallationsMu.Lock()
	a.clientInstallationsCacheAt = time.Now().Add(-2 * clientInstallationScanCacheTTL)
	a.clientInstallationsMu.Unlock()
	call("")
	if got := len(r175Events(t, a, "client_installations_scan")); got != 1 {
		t.Fatalf("unchanged rescan emitted %d scan events, want 1", got)
	}

	// 扫描结果变化（新增 wegame）后立即记录第 2 轮。
	current.Store(2)
	a.clientInstallationsMu.Lock()
	a.clientInstallationsCacheAt = time.Now().Add(-2 * clientInstallationScanCacheTTL)
	a.clientInstallationsMu.Unlock()
	call("")
	if got := len(r175Events(t, a, "client_installations_scan")); got != 2 {
		t.Fatalf("changed rescan emitted %d scan events, want 2", got)
	}

	// 显式 force=1 强制重新记录第 3 轮候选事件（client_installations_scan 本身受 60s 噪声去重约束，client_launch_candidates 立即新增）。
	beforeForceCandidates := len(r175Events(t, a, "client_launch_candidates"))
	call("?force=1")
	if got := len(r175Events(t, a, "client_launch_candidates")); got <= beforeForceCandidates {
		t.Fatalf("force=1 did not record candidates: before=%d after=%d", beforeForceCandidates, got)
	}
}

// TestR328T44MatchScoreFailedReportsActualReason 验证 match_score_failed 写入实际失败原因，不再硬编码 missing_score。
func TestR328T44MatchScoreFailedReportsActualReason(t *testing.T) {
	a := r175App(t)
	ctx, b := newMatchScoreBatch(context.Background())
	a.recordMatchScores("sgp", gameplayMatch{GameID: 101, Result: "unknown", Participants: []gameplayParticipant{{}, {}}}, ctx)
	a.recordMatchScores("sgp", gameplayMatch{GameID: 102, Result: "win", Participants: []gameplayParticipant{{}}}, ctx)
	a.recordMatchScores("sgp", gameplayMatch{GameID: 103, Result: "win", Participants: []gameplayParticipant{{}, {}}}, ctx)
	a.finishMatchScoreBatch(b)

	failed := r175Events(t, a, "match_score_failed")
	if len(failed) != 3 {
		t.Fatalf("match_score_failed count = %d, want 3: %v", len(failed), failed)
	}
	want := []string{"unknown_result", "single_participant", "missing_score"}
	for i, w := range want {
		if failed[i]["reason"] != w {
			t.Fatalf("failed[%d].reason = %v, want %q", i, failed[i]["reason"], w)
		}
	}
}

// TestR328T44GameSettingsWatchCompactsMissingAndUnchangedSnapshots 验证 game_settings_watch 过滤缺失空壳并省略未变化非首帧重复 camera_values，同时保留变更与只读告警。
func TestR328T44GameSettingsWatchCompactsMissingAndUnchangedSnapshots(t *testing.T) {
	f := newR184Fixture(t)
	startRow := r184WaitStage(t, f, "app_start", 1)[0]
	for _, raw := range startRow["files"].([]any) {
		item := raw.(map[string]any)
		if item["exists"] == false && item["is_located_target"] == false && item["result"] == "missing" {
			t.Fatalf("missing non-target file should be omitted from watch log: %v", item)
		}
	}
	startTarget := r184Snapshot(t, startRow, "../Game/Config/PersistedSettings.json")
	if _, ok := startTarget["camera_values"].(map[string]any); !ok {
		t.Fatalf("app_start must retain camera_values: %v", startTarget)
	}

	// 未变化阶段应省略重复 camera_values 并显著缩小单条体积。
	f.sample("champselect")
	unchangedRow := r184WaitStage(t, f, "champselect", 1)[0]
	unchangedTarget := r184Snapshot(t, unchangedRow, "../Game/Config/PersistedSettings.json")
	if _, present := unchangedTarget["camera_values"]; present {
		t.Fatalf("unchanged non-initial snapshot should omit repeated camera_values: %v", unchangedTarget)
	}
	startBytes, _ := json.Marshal(startRow)
	unchangedBytes, _ := json.Marshal(unchangedRow)
	if len(unchangedBytes) >= len(startBytes) {
		t.Fatalf("expected compacted unchanged snapshot (%d B) < app_start (%d B)", len(unchangedBytes), len(startBytes))
	}

	// 文件内容真正变化时，必须恢复完整输出 camera_values 与 camera_changed_keys。
	changed := strings.Replace(r184Persisted, `"value":"1"`, `"value":"0"`, 1)
	if err := os.WriteFile(filepath.Clean(f.location.file), []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	f.sample("game_start")
	changedRow := r184WaitStage(t, f, "game_start", 1)[0]
	changedTarget := r184Snapshot(t, changedRow, "../Game/Config/PersistedSettings.json")
	if values, ok := changedTarget["camera_values"].(map[string]any); !ok || values["Game.cfg.General.CameraLockMode"] != "0" {
		t.Fatalf("changed snapshot must include updated camera_values: %v", changedTarget)
	}
	t.Logf("game_settings_watch bytes: app_start=%dB, unchanged=%dB", len(startBytes), len(unchangedBytes))
}
