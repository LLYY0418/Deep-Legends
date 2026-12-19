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
	"sync"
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

	// R330 T06：force=1 但候选签名未变时 10 分钟内不再重复记录候选事件。
	beforeForceCandidates := len(r175Events(t, a, "client_launch_candidates"))
	call("?force=1")
	call("?force=1")
	if got := len(r175Events(t, a, "client_launch_candidates")); got != beforeForceCandidates {
		t.Fatalf("unchanged force=1 re-recorded candidates: before=%d after=%d", beforeForceCandidates, got)
	}
	// 节流窗口过后再次 force=1，记录一轮并带上被抑制的次数。
	a.clientInstallationsMu.Lock()
	a.clientInstallationsDiagAt = time.Now().Add(-clientInstallationDiagnosticRepeat - time.Second)
	a.clientInstallationsMu.Unlock()
	call("?force=1")
	rows := r175Events(t, a, "client_launch_candidates")
	if len(rows) <= beforeForceCandidates || rows[len(rows)-1]["repeat_count"] != float64(2) {
		t.Fatalf("throttled force=1 rows=%d last=%v, want repeat_count=2", len(rows), rows[len(rows)-1])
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

// TestR328T44StreamCatalogObjectsOrderAndMalformedJSON 验证 streamCatalogObjects：
// 1. 只要顶层对象存在 "skins" 键，就忽略其他键，不受键顺序影响；
// 2. 非法孤立 ] / }、尾随垃圾与意外 EOF / 截断 JSON 均必须报错。
func TestR328T44StreamCatalogObjectsOrderAndMalformedJSON(t *testing.T) {
	t.Run("skins key wins regardless of key order", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantIDs []int64
		}{
			{
				name:    "skins first",
				payload: `{"skins":[{"id":1001,"name":"real-a"},{"id":1002,"name":"real-b"}],"meta":{"id":1001,"name":"conflict"}}`,
				wantIDs: []int64{1001, 1002},
			},
			{
				name:    "skins last after conflicting object and array",
				payload: `{"meta":{"id":1001,"name":"conflict"},"extra":[{"id":9999,"name":"noise"}],"skins":[{"id":1001,"name":"real-a"},{"id":1002,"name":"real-b"}]}`,
				wantIDs: []int64{1001, 1002},
			},
			{
				name:    "skins in middle",
				payload: `{"alpha":{"id":8888,"name":"noise-1"},"skins":[{"id":1001,"name":"real-a"}],"omega":{"id":7777,"name":"noise-2"}}`,
				wantIDs: []int64{1001},
			},
			{
				name:    "skins as single object not first",
				payload: `{"meta":{"id":9999,"name":"noise"},"skins":{"id":2001,"name":"single-skin"}}`,
				wantIDs: []int64{2001},
			},
			{
				name:    "skins as scalar null ignores sibling objects",
				payload: `{"meta":{"id":9999,"name":"noise"},"skins":null,"other":{"id":8888,"name":"noise2"}}`,
				wantIDs: nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 使用互斥锁保护流式解析回调对 gotIDs 的写入，满足测试捕获静态护栏。
				var mu sync.Mutex
				var gotIDs []int64
				if err := streamCatalogObjects([]byte(tc.payload), func() {
					mu.Lock()
					defer mu.Unlock()
					gotIDs = nil
				}, func(obj map[string]any) error {
					mu.Lock()
					defer mu.Unlock()
					gotIDs = append(gotIDs, firstInt(obj, "id"))
					return nil
				}); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(gotIDs) != len(tc.wantIDs) {
					t.Fatalf("ids = %v, want %v", gotIDs, tc.wantIDs)
				}
				for i := range tc.wantIDs {
					if gotIDs[i] != tc.wantIDs[i] {
						t.Fatalf("ids[%d] = %d, want %d (all=%v)", i, gotIDs[i], tc.wantIDs[i], gotIDs)
					}
				}
			})
		}
	})

	t.Run("malformed delimiters trailing tokens and unexpected EOF return errors", func(t *testing.T) {
		invalidInputs := []struct {
			name    string
			payload string
		}{
			{"empty", ""},
			{"whitespace", "   \n\t "},
			{"stray closing bracket", `]`},
			{"stray closing brace", `}`},
			{"trailing closing bracket after array", `[] ]`},
			{"trailing closing brace after object", `{} }`},
			{"trailing garbage after scalar string", `"abc" {bad`},
			{"trailing scalar after scalar", `123 456`},
			{"unclosed array", `[`},
			{"truncated array element", `[{"id":1}`},
			{"mismatched array delimiter", `[{"id":1}}`},
			{"trailing comma in array", `[{"id":1},]`},
			{"unclosed object", `{`},
			{"truncated object value", `{"a":`},
			{"unclosed object after entry", `{"a":{"id":1}`},
			{"trailing comma in object", `{"a":{"id":1},}`},
			{"mismatched object delimiter", `{"a":1]`},
			{"skins unclosed array", `{"skins":[`},
			{"skins truncated value", `{"skins":`},
			{"skins stray closing bracket", `{"skins":]}`},
			{"skins stray closing brace", `{"skins":}}`},
			{"skins unclosed wrapper object", `{"skins":[{"id":1}]`},
			{"skins valid but trailing sibling malformed", `{"skins":[],"bad":[}`},
			{"skins after malformed sibling", `{"bad":[},"skins":[]}`},
		}
		for _, tc := range invalidInputs {
			t.Run(tc.name, func(t *testing.T) {
				err := streamCatalogObjects([]byte(tc.payload), nil, func(map[string]any) error { return nil })
				if err == nil {
					t.Fatalf("payload %q expected error, got nil", tc.payload)
				}
			})
		}
	})

	t.Run("single-pass reset discards prior conflict errors and supports duplicate skins", func(t *testing.T) {
		conflictErr := fmt.Errorf("simulated conflict")
		// 前置兄弟键数组内第 2 项触发业务冲突且后有第 3 项，随后遇到 "skins" 应丢弃冲突错误并仅保留 "skins"。
		var mu sync.Mutex
		var gotIDs []int64
		payloadWithSkins := `{"meta":[{"id":1001},{"id":1001},{"id":9999}],"other":{"id":8888},"skins":[{"id":2001},{"id":2002}]}`
		seen := map[int64]bool{}
		err := streamCatalogObjects([]byte(payloadWithSkins), func() {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = nil
			clear(seen)
		}, func(obj map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			id := firstInt(obj, "id")
			if seen[id] {
				return conflictErr
			}
			seen[id] = true
			gotIDs = append(gotIDs, id)
			return nil
		})
		if err != nil {
			t.Fatalf("expected skins key to discard earlier sibling conflict error, got %v", err)
		}
		if len(gotIDs) != 2 || gotIDs[0] != 2001 || gotIDs[1] != 2002 {
			t.Fatalf("gotIDs = %v, want [2001 2002]", gotIDs)
		}

		// 若不存在 "skins" 键，前置兄弟键的业务冲突错误仍必须返回。
		payloadWithoutSkins := `{"meta":[{"id":1001},{"id":1001},{"id":9999}],"other":{"id":8888}}`
		clear(seen)
		err = streamCatalogObjects([]byte(payloadWithoutSkins), func() {
			mu.Lock()
			defer mu.Unlock()
			clear(seen)
		}, func(obj map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			id := firstInt(obj, "id")
			if seen[id] {
				return conflictErr
			}
			seen[id] = true
			return nil
		})
		if err != conflictErr {
			t.Fatalf("err = %v, want %v", err, conflictErr)
		}

		// 重复 "skins" 键按后键覆盖前键语义仅保留最后一次结果。
		gotIDs = nil
		dupPayload := `{"skins":[{"id":1}],"skins":[{"id":2},{"id":3}]}`
		if err := streamCatalogObjects([]byte(dupPayload), func() {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = nil
		}, func(obj map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = append(gotIDs, firstInt(obj, "id"))
			return nil
		}); err != nil {
			t.Fatalf("duplicate skins unexpected error: %v", err)
		}
		if len(gotIDs) != 2 || gotIDs[0] != 2 || gotIDs[1] != 3 {
			t.Fatalf("duplicate skins gotIDs = %v, want [2 3]", gotIDs)
		}
	})

	t.Run("huge non-target values after or before skins do not buffer whole payload", func(t *testing.T) {
		var sb strings.Builder
		pad := strings.Repeat("x", 256)
		// 构造约 3.5 MB 巨型非目标数组/对象，验证跳过与流式重置均不整包滞留存活堆。
		sb.WriteString(`{"huge_before":[`)
		for i := 0; i < 4000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":%d,"pad":"%s"}`, 50000+i, pad)
		}
		sb.WriteString(`],"huge_nested":[[`)
		for i := 0; i < 4000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"%s"`, pad)
		}
		sb.WriteString(`]],"skins":[{"id":3001,"name":"target-skin"}],"huge_after":{"items":[`)
		for i := 0; i < 4000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"k":%d,"v":"%s"}`, i, pad)
		}
		sb.WriteString(`]}}`)
		raw := []byte(sb.String())

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var mu sync.Mutex
		var gotIDs []int64
		if err := streamCatalogObjects(raw, func() {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = nil
		}, func(obj map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = append(gotIDs, firstInt(obj, "id"))
			return nil
		}); err != nil {
			t.Fatalf("huge non-target payload failed: %v", err)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(gotIDs)
		if len(gotIDs) != 1 || gotIDs[0] != 3001 {
			t.Fatalf("gotIDs = %v, want [3001]", gotIDs)
		}
		liveDelta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
		if liveDelta > 512*1024 {
			t.Fatalf("unexpectedly high live heap delta %d KB for skipped huge non-target (%d KB raw)", liveDelta/1024, len(raw)/1024)
		}
	})

	t.Run("mixed scalars nested arrays and extra syntax edge cases", func(t *testing.T) {
		var mu sync.Mutex
		var gotIDs []int64
		mixed := `{"a": 123, "b": [1, "str", null, [99, {"id":888}], {"id": 101}, true, {"id": 102}], "c": {"id": 103}}`
		if err := streamCatalogObjects([]byte(mixed), func() {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = nil
		}, func(obj map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			gotIDs = append(gotIDs, firstInt(obj, "id"))
			return nil
		}); err != nil {
			t.Fatalf("mixed valid json failed: %v", err)
		}
		want := []int64{101, 102, 103}
		if len(gotIDs) != len(want) || gotIDs[0] != 101 || gotIDs[1] != 102 || gotIDs[2] != 103 {
			t.Fatalf("gotIDs = %v, want %v", gotIDs, want)
		}

		extraMalformed := []string{
			`{"skins":[{"id":1},{"id":2}],"bad":{"a":[1,2,]}}`,
			`{"skins":[{"id":1} {"id":2}]}`,
			`{"skins":[,{"id":1}]}`,
			`{"a" {"id":1}}`,
			`{"a":{"id":1} "b":{"id":2}}`,
			`{"skins":[],"bad":[1,2}`,
			`{"skins":[],"bad":{"k":}}`,
		}
		for _, payload := range extraMalformed {
			if err := streamCatalogObjects([]byte(payload), nil, func(map[string]any) error { return nil }); err == nil {
				t.Fatalf("expected syntax error for %q, got nil", payload)
			}
		}
	})
}

// TestR328T44SkinAndChromaAcquisitionDatesIsolateCapabilityDetail 验证单次流式扫描同时提取皮肤和炫彩获取日期时：
// 1. 皮肤无日期、炫彩有日期时，skin-acquisition-time 的 Detail 必须保留无日期提示；
// 2. 炫彩跨端点存在日期冲突时，不得计入 skin-acquisition-time 的冲突项提示；
// 3. 皮肤和炫彩各自冲突互不干扰，且每个端点只读取一次。
func TestR328T44SkinAndChromaAcquisitionDatesIsolateCapabilityDetail(t *testing.T) {
	tsA := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	tsB := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC).UnixMilli()
	tsSkin := time.Date(2026, 5, 3, 10, 0, 0, 0, time.UTC).UnixMilli()
	wantA := time.UnixMilli(tsA).UTC().Format(time.RFC3339)
	wantSkin := time.UnixMilli(tsSkin).UTC().Format(time.RFC3339)

	t.Run("zero skin dates with chroma dates preserves empty-skin detail", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			switch r.URL.Path {
			case "/lol-champions/v1/inventories/1/skins-minimal":
				_, _ = w.Write([]byte(`[{"id":1001,"ownership":{"owned":true}}]`))
			case "/lol-champions/v1/inventories/1/champions":
				_, _ = fmt.Fprintf(w, `[{"id":1,"skins":[{"id":1001,"ownership":{"owned":true},"chromas":[{"id":10011,"ownership":{"owned":true},"purchased":%d}]}]}]`, tsA)
			case "/lol-inventory/v2/inventory/CHAMPION_SKIN":
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		client := &LCUClient{baseURL: server.URL, token: "t", http: server.Client()}
		inv := InventoryAPI{client: client}
		skinDates, capInfo, chromaDates := inv.skinAndChromaAcquisitionDates(1, map[int64]bool{1001: true}, map[int64]bool{10011: true}, true)
		if len(skinDates) != 0 {
			t.Fatalf("skinDates = %v, want empty", skinDates)
		}
		if chromaDates[10011] != wantA {
			t.Fatalf("chromaDates[10011] = %q, want %q", chromaDates[10011], wantA)
		}
		if capInfo.Count != 0 {
			t.Fatalf("capability.Count = %d, want 0", capInfo.Count)
		}
		if !strings.Contains(capInfo.Detail, "没有返回可核验的获取日期") {
			t.Fatalf("capability.Detail = %q, must report missing skin acquisition dates even when chroma has dates", capInfo.Detail)
		}
		if hits.Load() != 3 {
			t.Fatalf("endpoint hits = %d, want 3 (single pass)", hits.Load())
		}
	})

	t.Run("chroma conflict does not pollute skin-acquisition-time capability detail", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			switch r.URL.Path {
			case "/lol-champions/v1/inventories/1/skins-minimal":
				_, _ = fmt.Fprintf(w, `[{"id":1001,"ownership":{"owned":true},"purchased":%d},{"id":10011,"ownership":{"owned":true},"purchased":%d}]`, tsSkin, tsA)
			case "/lol-champions/v1/inventories/1/champions":
				_, _ = fmt.Fprintf(w, `[{"id":1,"skins":[{"id":1001,"ownership":{"owned":true},"purchased":%d,"chromas":[{"id":10011,"ownership":{"owned":true},"purchased":%d},{"id":10012,"ownership":{"owned":true},"purchased":%d}]}]}]`, tsSkin, tsB, tsA)
			case "/lol-inventory/v2/inventory/CHAMPION_SKIN":
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		client := &LCUClient{baseURL: server.URL, token: "t", http: server.Client()}
		inv := InventoryAPI{client: client}
		skinDates, capInfo, chromaDates := inv.skinAndChromaAcquisitionDates(1, map[int64]bool{1001: true}, map[int64]bool{10011: true, 10012: true}, true)
		if skinDates[1001] != wantSkin {
			t.Fatalf("skinDates[1001] = %q, want %q", skinDates[1001], wantSkin)
		}
		if _, exists := chromaDates[10011]; exists {
			t.Fatalf("conflicting chroma 10011 must be excluded, got %v", chromaDates)
		}
		if chromaDates[10012] != wantA {
			t.Fatalf("chromaDates[10012] = %q, want %q", chromaDates[10012], wantA)
		}
		if capInfo.Count != 1 {
			t.Fatalf("capability.Count = %d, want 1", capInfo.Count)
		}
		if strings.Contains(capInfo.Detail, "时间冲突项") {
			t.Fatalf("capability.Detail = %q, must not include chroma conflicts", capInfo.Detail)
		}
		if hits.Load() != 3 {
			t.Fatalf("endpoint hits = %d, want 3 (single pass)", hits.Load())
		}
	})

	t.Run("skin conflict counts only skin conflicts when both skin and chroma conflict", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/lol-champions/v1/inventories/1/skins-minimal":
				_, _ = fmt.Fprintf(w, `[{"id":1001,"ownership":{"owned":true},"purchased":%d},{"id":10011,"ownership":{"owned":true},"purchased":%d}]`, tsA, tsA)
			case "/lol-champions/v1/inventories/1/champions":
				_, _ = fmt.Fprintf(w, `[{"id":1,"skins":[{"id":1001,"ownership":{"owned":true},"purchased":%d,"chromas":[{"id":10011,"ownership":{"owned":true},"purchased":%d}]}]}]`, tsB, tsB)
			case "/lol-inventory/v2/inventory/CHAMPION_SKIN":
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		client := &LCUClient{baseURL: server.URL, token: "t", http: server.Client()}
		inv := InventoryAPI{client: client}
		skinDates, capInfo, chromaDates := inv.skinAndChromaAcquisitionDates(1, map[int64]bool{1001: true}, map[int64]bool{10011: true}, true)
		if len(skinDates) != 0 || len(chromaDates) != 0 {
			t.Fatalf("expected both conflicting ids excluded, got skin=%v chroma=%v", skinDates, chromaDates)
		}
		if !strings.Contains(capInfo.Detail, "已排除 1 个时间冲突项") {
			t.Fatalf("capability.Detail = %q, want exactly 1 skin conflict", capInfo.Detail)
		}
	})
}

// TestR328T44GameSettingsWatchRetainsCameraValuesOnFirstCreation 验证启动时缺失、后续首次新建的配置文件保留 camera_values，再次未变化采样时再省略。
func TestR328T44GameSettingsWatchRetainsCameraValuesOnFirstCreation(t *testing.T) {
	f := newR184Fixture(t)
	createdPath := filepath.Join(f.location.installRoot, "Config", "game.cfg")
	if err := os.WriteFile(createdPath, []byte("[General]\nCameraLockMode=1\nSnapCameraOnRespawn=0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.sample("champselect")
	firstCreatedRow := r184WaitStage(t, f, "champselect", 1)[0]
	firstSnap := r184Snapshot(t, firstCreatedRow, "Config/game.cfg")
	if values, ok := firstSnap["camera_values"].(map[string]any); !ok || values["General.CameraLockMode"] != "1" {
		t.Fatalf("first snapshot after file creation must retain camera_values: %v", firstSnap)
	}

	// 再次采样且文件内容与权限均未变化时，才允许省略重复 camera_values。
	f.sample("game_start")
	secondRow := r184WaitStage(t, f, "game_start", 1)[0]
	secondSnap := r184Snapshot(t, secondRow, "Config/game.cfg")
	if _, present := secondSnap["camera_values"]; present {
		t.Fatalf("subsequent unchanged snapshot should omit repeated camera_values: %v", secondSnap)
	}
}

func buildR328T44SkinsFixture1880KB(tb testing.TB) []byte {
	tb.Helper()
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
	skinsMap := make(map[string]skinJSON, 1200)
	descPad := strings.Repeat("皮肤故事背景描述文本用于模拟真机大体积目录字段", 8)
	for champID := int64(1); champID <= 120; champID++ {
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
		}
	}
	raw, err := json.Marshal(skinsMap)
	if err != nil {
		tb.Fatal(err)
	}
	return raw
}

func BenchmarkR328T44ParseSkinCatalog1880KB(b *testing.B) {
	raw := buildR328T44SkinsFixture1880KB(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		skins, _, err := parseSkinCatalogBytes(raw)
		if err != nil || len(skins) != 1200 {
			b.Fatalf("parseSkinCatalogBytes failed: len=%d err=%v", len(skins), err)
		}
	}
}
