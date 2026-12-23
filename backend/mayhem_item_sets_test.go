package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newR325MayhemInstallDir 创建含模拟游戏可执行文件的安装根目录并返回该目录与 Config/Global/Recommended 路径。
func newR325MayhemInstallDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "League of Legends.exe"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(root, "Config", "Global", "Recommended")
}

// newR325MayhemLCUClient 构造用于海斗装备方案测试的模拟 LCU 客户端。
func newR325MayhemLCUClient(handler func(req *http.Request) (*http.Response, error)) *LCUClient {
	return &LCUClient{
		baseURL: "https://127.0.0.1",
		token:   "fixture",
		http:    &http.Client{Transport: gameplayRoundTripFunc(handler)},
	}
}

func r325JSONResponse(status int, payload any) *http.Response {
	b, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

// setR325AutoWritePreference 走与生产一致的 /api/ui-preferences 接口更新海斗开关并刷新内存缓存。
func setR325AutoWritePreference(t *testing.T, a *app, enabled bool, autoWrite bool) {
	t.Helper()
	if a.storage == nil {
		a.storage = &localStore{root: t.TempDir()}
	}
	if a.token == "" {
		a.token = "r325-test-token"
	}
	body, err := json.Marshal(map[string]any{
		"mode":   "update",
		"values": map[string]any{},
		"mayhemAssist": map[string]bool{
			"enabled":           enabled,
			"autoWriteItemSets": autoWrite,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:47391/api/ui-preferences", bytes.NewReader(body))
	req.Header.Set("X-Local-Token", a.token)
	a.authorized(a.handleUIPreferences)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update ui preferences failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func waitR325MayhemIdle(t *testing.T, application *app) {
	t.Helper()
	state := application.mayhemAutoState()
	deadline := time.Now().Add(3 * time.Second)
	// 上一轮收尾到排队的下一轮登记之间会短暂显示空闲，必须连续空闲才算真正结束。
	idle := 0
	for time.Now().Before(deadline) {
		state.mu.Lock()
		busy := state.processingSeq != 0
		state.mu.Unlock()
		if busy {
			idle = 0
		} else if idle++; idle >= 10 {
			state.cleanupWG.Wait()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("mayhem auto-write goroutine did not finish in time")
}

func TestR325MayhemItemSetsApplyValidation400(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	application := &app{champions: p}

	invalidBodies := []struct {
		name string
		body string
	}{
		{"空请求体", ""},
		{"非法JSON", `{bad`},
		{"未知字段", `{"championId":145,"extra":1}`},
		{"尾随多余内容", `{"championId":145}{"championId":86}`},
		{"英雄ID为0", `{"championId":0}`},
		{"英雄ID为负", `{"championId":-1}`},
		{"英雄ID超界", `{"championId":100001}`},
		{"空数组kinds", `{"championId":145,"kinds":[]}`},
		{"null kinds", `{"championId":145,"kinds":null}`},
		{"非数组kinds", `{"championId":145,"kinds":"topWinRate"}`},
		{"未知kind", `{"championId":145,"kinds":["topPickRate"]}`},
		{"空字符串kind", `{"championId":145,"kinds":[""]}`},
		{"大小写不符kind", `{"championId":145,"kinds":["TOPWINRATE"]}`},
		{"合法与未知混用", `{"championId":145,"kinds":["topWinRate","bogus"]}`},
	}

	for _, tc := range invalidBodies {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(tc.body))
			application.handleMayhemItemSetsApply(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("case=%s status=%d want 400 body=%s", tc.name, rec.Code, rec.Body.String())
			}
			var payload map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["error"] != "invalidRequest" {
				t.Fatalf("case=%s body=%s want invalidRequest", tc.name, rec.Body.String())
			}
		})
	}
}

func TestR325MayhemItemSetsApplyClientUnavailable409(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)

	t.Run("客户端未连接返回409", func(t *testing.T) {
		application := &app{champions: p}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
		application.handleMayhemItemSetsApply(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		var payload map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode 409 json: %v body=%s", err, rec.Body.String())
		}
		if payload["error"] != "clientUnavailable" {
			t.Fatalf("409 error=%q want clientUnavailable", payload["error"])
		}
	})

	t.Run("找不到安装目录返回409", func(t *testing.T) {
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusNotFound, map[string]string{"message": "missing"}), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, connected: true, lcu: client}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
		application.handleMayhemItemSetsApply(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		var payload map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["error"] != "clientUnavailable" {
			t.Fatalf("unexpected 409 payload: %v err=%v", payload, err)
		}
	})

	t.Run("安装目录缺少游戏可执行文件返回409", func(t *testing.T) {
		emptyRoot := t.TempDir()
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, emptyRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, connected: true, lcu: client}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
		application.handleMayhemItemSetsApply(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		var payload map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["error"] != "clientUnavailable" {
			t.Fatalf("unexpected 409 payload: %v err=%v", payload, err)
		}
	})
}

func TestR325MayhemItemSetsApplyTwoStylesAndTitles(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, storage: &localStore{root: storeDir}, connected: true, lcu: client}

	// 省略 kinds 应写入 topWinRate 与 topGames 两套独立方案。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
	application.handleMayhemItemSetsApply(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ChampionID != 145 || resp.Patch != "26.23" {
		t.Fatalf("unexpected meta: %+v", resp)
	}
	if len(resp.Written) != 2 || len(resp.Skipped) != 0 || len(resp.Failed) != 0 {
		t.Fatalf("written=%+v skipped=%+v failed=%+v", resp.Written, resp.Skipped, resp.Failed)
	}
	if !strings.Contains(rec.Body.String(), `"skipped":[]`) {
		t.Fatalf("skipped must encode as empty JSON array: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"failed"`) {
		t.Fatalf("failed should be omitted when no failure occurred: %s", rec.Body.String())
	}

	// 校验返回标题与 mayhemItemSetTitle 完全一致且不含 DL 前缀。
	stylesRes, err := p.loadMayhemStyles(context.Background(), 145)
	if err != nil {
		t.Fatal(err)
	}
	wantByKind := map[string]MayhemStyle{}
	for _, st := range stylesRes.Styles {
		wantByKind[st.Kind] = st
	}
	for i, kind := range []string{"topWinRate", "topGames"} {
		if resp.Written[i].Kind != kind {
			t.Fatalf("Written[%d].Kind=%q want %q", i, resp.Written[i].Kind, kind)
		}
		wantTitle := mayhemItemSetTitle(wantByKind[kind], mayhemItemSetMaxTitleRunes)
		if resp.Written[i].Title != wantTitle {
			t.Fatalf("Written[%d].Title=%q want %q", i, resp.Written[i].Title, wantTitle)
		}
		if strings.Contains(resp.Written[i].Title, "DL") {
			t.Fatalf("title must not contain DL prefix: %q", resp.Written[i].Title)
		}

		// 检查磁盘独立文件与内容块。
		uid := mayhemItemSetUID(145, kind)
		raw, err := os.ReadFile(filepath.Join(recDir, uid+".json"))
		if err != nil {
			t.Fatalf("missing written file for %s: %v", kind, err)
		}
		var doc recommendedItemSet
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal %s: %v", uid, err)
		}
		if doc.UID != uid || doc.Title != wantTitle || doc.Type != "global" || doc.Map != "any" || doc.Mode != "any" {
			t.Fatalf("unexpected doc metadata: %+v", doc)
		}
		if !reflect.DeepEqual(doc.AssociatedChampions, []int64{145}) || !reflect.DeepEqual(doc.AssociatedMaps, []int64{12}) {
			t.Fatalf("unexpected associations: champs=%v maps=%v", doc.AssociatedChampions, doc.AssociatedMaps)
		}
		if len(doc.Blocks) != 3 {
			t.Fatalf("blocks len=%d want 3 (出门装/鞋子/核心出装): %+v", len(doc.Blocks), doc.Blocks)
		}
		if doc.Blocks[0].Type != "出门装" || doc.Blocks[1].Type != "鞋子" || doc.Blocks[2].Type != "核心出装" {
			t.Fatalf("unexpected block types: %+v", doc.Blocks)
		}
		if kind == "topWinRate" {
			wantCore := []lcuItemSetItem{{ID: "6655", Count: 1}, {ID: "3089", Count: 1}, {ID: "4645", Count: 1}}
			if !reflect.DeepEqual(doc.Blocks[2].Items, wantCore) {
				t.Fatalf("core items=%+v want %+v", doc.Blocks[2].Items, wantCore)
			}
		}
	}

	// 验证应用数据根目录已生成归属清单文件并记录精确 SHA-256。
	manifestRaw, err := os.ReadFile(filepath.Join(storeDir, mayhemItemSetManifestFile))
	if err != nil {
		t.Fatalf("expected manifest file in app data dir: %v", err)
	}
	var manifest mayhemItemSetManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(manifest.Entries) != 2 {
		t.Fatalf("manifest entries=%d want 2: %+v", len(manifest.Entries), manifest.Entries)
	}

	// 验证出门装重复 ID 累加计数及不可购买升级装备替换（3040 -> 3003）。
	customBlocks := buildMayhemItemSetBlocks(MayhemStyle{
		StarterItems: []int{1052, 1052, 3070, 0},
		Boots:        []int{0, 3020, 3020},
		CoreItems:    []int{3040, 3089},
	})
	wantCustom := []recommendedItemSetBlock{
		{Type: "出门装", Items: []lcuItemSetItem{{ID: "1052", Count: 2}, {ID: "3070", Count: 1}}},
		{Type: "鞋子", Items: []lcuItemSetItem{{ID: "3020", Count: 1}}},
		{Type: "核心出装", Items: []lcuItemSetItem{{ID: "3003", Count: 1}, {ID: "3089", Count: 1}}},
	}
	if !reflect.DeepEqual(customBlocks, wantCustom) {
		t.Fatalf("customBlocks=%+v want %+v", customBlocks, wantCustom)
	}
}

func TestR325MayhemItemSetsApplySkippedNoStyle(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, _ := selectARAMKitVersion(versions)
	detailNoCore := `{"champion":{"id":999,"rank":100,"tier":"C","stats":{"sampleCount":50000,"winRate":0.5,"pickRate":0.05}},"augmentCombinations":[
		{"rank":1,"augmentIds":[3086,2083],"sampleCount":5000,"winRate":0.55},
		{"rank":2,"augmentIds":[1029,1004],"sampleCount":4000,"winRate":0.54}
	]}`
	p, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/999.json": []byte(detailNoCore),
	})
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

	// 盖伦 86 无 >=10000 场组合：仅写入 topGames，topWinRate 进入 skipped(noStyle)。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topWinRate","topGames"]}`))
	application.handleMayhemItemSetsApply(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Written) != 1 || resp.Written[0].Kind != "topGames" {
		t.Fatalf("written=%+v want only topGames", resp.Written)
	}
	if len(resp.Skipped) != 1 || resp.Skipped[0] != (mayhemItemSetSkipped{Kind: "topWinRate", Reason: "noStyle"}) {
		t.Fatalf("skipped=%+v want topWinRate noStyle", resp.Skipped)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
		t.Fatalf("expected topGames file on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topWinRate.json")); !os.IsNotExist(err) {
		t.Fatalf("skipped kind must not create file, err=%v", err)
	}

	// 英雄 999 无任何合格流派：两套均 skipped(noStyle)，且 written 为空数组 []。
	recEmpty := httptest.NewRecorder()
	reqEmpty := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":999}`))
	application.handleMayhemItemSetsApply(recEmpty, reqEmpty)
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	if !strings.Contains(recEmpty.Body.String(), `"written":[]`) {
		t.Fatalf("written must encode as empty JSON array: %s", recEmpty.Body.String())
	}
	var emptyResp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &emptyResp); err != nil {
		t.Fatal(err)
	}
	wantSkipped := []mayhemItemSetSkipped{
		{Kind: "topWinRate", Reason: "noStyle"},
		{Kind: "topGames", Reason: "noStyle"},
	}
	if !reflect.DeepEqual(emptyResp.Skipped, wantSkipped) {
		t.Fatalf("skipped=%+v want %+v", emptyResp.Skipped, wantSkipped)
	}
}

func TestR325MayhemItemSetsOwnershipCleanupAndR298Coexistence(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, storage: &localStore{root: storeDir}, connected: true, lcu: client}

	// 1. 先由助手实际写入旧英雄盖伦 86（合法登记到 manifest，但不属于本局记录，模拟上一局遗留）-> 后续写入卡莎 145 时应被跨英雄清理。
	if _, status, err := application.applyMayhemItemSets(context.Background(), client, 86, []string{"topGames"}, "manual", nil); err != nil || status != http.StatusOK {
		t.Fatalf("seed owned champion 86 failed: status=%d err=%v", status, err)
	}
	oldOwnFile := filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")
	if _, err := os.Stat(oldOwnFile); err != nil {
		t.Fatalf("expected seeded owned file: %v", err)
	}

	// 2. 伪造文件名但 UID 非本助手的他人方案 -> 绝不能删改。
	forgedNameFile := filepath.Join(recDir, "deep-legends-mayhem-86-topWinRate.json")
	forgedContent := `{"uid":"user-custom-set","title":"玩家伪造同名方案","blocks":[]}`
	if err := os.WriteFile(forgedNameFile, []byte(forgedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. 普通用户方案（即使带 DL 标记）-> 绝不能删改。
	userFile := filepath.Join(recDir, "my-kaisa.json")
	userContent := `{"uid":"private-1","title":"小蜜蜂+牙仙子","startedFrom":"DL","blocks":[]}`
	if err := os.WriteFile(userFile, []byte(userContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4. R298 自配置 / 普通推荐文件 -> 必须互不覆盖。
	r298File := filepath.Join(recDir, recommendedItemSetUID+".json")
	r298Content := `{"uid":"deep-legends-v2-recommended","title":"[DL] 卡莎","type":"global","map":"any","mode":"any","blocks":[]}`
	if err := os.WriteFile(r298File, []byte(r298Content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 5. 指向外部目录的符号链接 -> 绝不跟随或删除。
	externalFile := filepath.Join(t.TempDir(), "external.json")
	externalContent := `{"uid":"deep-legends-mayhem-77-topGames","title":"外部文件","blocks":[]}`
	if err := os.WriteFile(externalFile, []byte(externalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(recDir, "deep-legends-mayhem-77-topGames.json")
	symlinkCreated := os.Symlink(externalFile, symlinkFile) == nil

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
	application.handleMayhemItemSetsApply(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 验证旧英雄合法登记且未改动的海斗方案已清理。
	if _, err := os.Stat(oldOwnFile); !os.IsNotExist(err) {
		t.Fatalf("stale owned mayhem file should be removed, err=%v", err)
	}
	// 验证伪造他人方案、用户方案、R298 方案字节级完好无损。
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"forged": {forgedNameFile, forgedContent},
		"user":   {userFile, userContent},
		"r298":   {r298File, r298Content},
	} {
		got, err := os.ReadFile(tc.path)
		if err != nil || string(got) != tc.want {
			t.Fatalf("%s file modified or missing: got=%q err=%v", name, string(got), err)
		}
	}
	if symlinkCreated {
		if _, err := os.Lstat(symlinkFile); err != nil {
			t.Fatalf("symlink entry should not be removed: %v", err)
		}
		gotExt, err := os.ReadFile(externalFile)
		if err != nil || string(gotExt) != externalContent {
			t.Fatalf("external symlink target modified: %q err=%v", string(gotExt), err)
		}
	}

	// 反向验证：R298 写入推荐文件并执行旧方案归档时，不会覆盖或删改海斗方案。
	kaisaTopWRPath := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
	kaisaTopWRBefore, err := os.ReadFile(kaisaTopWRPath)
	if err != nil {
		t.Fatal(err)
	}
	loc := settingsLocation{allowedRoot: installRoot, installRoot: installRoot, configRoot: filepath.Join(installRoot, "Config")}
	if err := writeRecommendedItemSetTraced(loc, r71Recommendation("[DL] 卡莎"), nil, &itemSetWriteTrace{}); err != nil {
		t.Fatalf("R298 write failed: %v", err)
	}
	if archived, err := archiveLegacyRecommendedFiles(context.Background(), loc, 145, nil); err != nil || archived != 0 {
		t.Fatalf("archiveLegacyRecommendedFiles touched mayhem files: archived=%d err=%v", archived, err)
	}
	kaisaTopWRAfter, err := os.ReadFile(kaisaTopWRPath)
	if err != nil || !bytes.Equal(kaisaTopWRBefore, kaisaTopWRAfter) {
		t.Fatalf("R298 flow altered mayhem item set file")
	}

	// 目标文件名被他人伪造占用时，拒绝覆盖并返回 409 conflict + skipped(userModified)，原文件不变。
	hijacked := filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")
	hijackedContent := `{"uid":"third-party","title":"第三方方案","blocks":[]}`
	if err := os.WriteFile(hijacked, []byte(hijackedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	recHijack := httptest.NewRecorder()
	reqHijack := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`))
	application.handleMayhemItemSetsApply(recHijack, reqHijack)
	if recHijack.Code != http.StatusConflict {
		t.Fatalf("hijacked target status=%d want 409 body=%s", recHijack.Code, recHijack.Body.String())
	}
	var conflictResp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recHijack.Body.Bytes(), &conflictResp); err != nil {
		t.Fatalf("decode conflict resp: %v", err)
	}
	if conflictResp.Error != "conflict" {
		t.Fatalf("conflict error=%q want conflict", conflictResp.Error)
	}
	if len(conflictResp.Skipped) != 1 || conflictResp.Skipped[0] != (mayhemItemSetSkipped{Kind: "topGames", Reason: "userModified"}) {
		t.Fatalf("conflict skipped=%+v want topGames userModified", conflictResp.Skipped)
	}
	gotHijack, err := os.ReadFile(hijacked)
	if err != nil || string(gotHijack) != hijackedContent {
		t.Fatalf("hijacked foreign file was overwritten: got=%q err=%v", string(gotHijack), err)
	}
}

// TestR325MayhemItemSetsManifestOwnershipAndConflicts 覆盖问题 1：
// 夹具 1：同名同 UID 但不在 manifest 记录中（用户导入文件）；
// 夹具 2：在 manifest 记录中但内容已被用户修改（保留 UID 的手改文件）。
func TestR325MayhemItemSetsManifestOwnershipAndConflicts(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	storeDir := t.TempDir()
	p, _, _ := newR325ARAMKitProvider(t, nil)

	cell := int64(2)
	cs := lcuChampSelectSession{
		GameID:            94001,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 94001
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, installRoot), nil
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: storeDir},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 101, PUUID: "puuid-manifest-test"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)

	// 夹具 1：同名同 UID 但不在 manifest 记录里的用户导入方案。
	importedPath := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
	importedContent := `{"uid":"deep-legends-mayhem-145-topWinRate","title":"用户导入的同名同UID方案","type":"global","map":"any","mode":"any","blocks":[]}`
	if err := os.WriteFile(importedPath, []byte(importedContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1a. 手动单写冲突的 kind（全部冲突）：返回 409 conflict + skipped(userModified)，原文件不动。
	recAllSingle := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recAllSingle, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topWinRate"]}`)))
	if recAllSingle.Code != http.StatusConflict {
		t.Fatalf("all-conflict single kind status=%d want 409 body=%s", recAllSingle.Code, recAllSingle.Body.String())
	}
	var respAllSingle mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recAllSingle.Body.Bytes(), &respAllSingle); err != nil {
		t.Fatal(err)
	}
	if respAllSingle.Error != "conflict" || len(respAllSingle.Written) != 0 {
		t.Fatalf("unexpected all-conflict resp: %+v", respAllSingle)
	}
	if len(respAllSingle.Skipped) != 1 || respAllSingle.Skipped[0] != (mayhemItemSetSkipped{Kind: "topWinRate", Reason: "userModified"}) {
		t.Fatalf("skipped=%+v want topWinRate userModified", respAllSingle.Skipped)
	}
	if got, err := os.ReadFile(importedPath); err != nil || string(got) != importedContent {
		t.Fatalf("imported same-UID file was modified: got=%q err=%v", string(got), err)
	}

	// 1b. 手动双写（仅部分冲突：topWinRate 冲突、topGames 正常）：
	// 返回 200，冲突项放进 skipped(userModified) 保留原文件，其余未冲突的 topGames 照常写入。
	recPartial := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recPartial, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
	if recPartial.Code != http.StatusOK {
		t.Fatalf("partial-conflict apply status=%d want 200 body=%s", recPartial.Code, recPartial.Body.String())
	}
	var respPartial mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recPartial.Body.Bytes(), &respPartial); err != nil {
		t.Fatal(err)
	}
	if respPartial.Error != "" || len(respPartial.Written) != 1 || respPartial.Written[0].Kind != "topGames" {
		t.Fatalf("partial-conflict written=%+v error=%q want only topGames written", respPartial.Written, respPartial.Error)
	}
	if len(respPartial.Skipped) != 1 || respPartial.Skipped[0] != (mayhemItemSetSkipped{Kind: "topWinRate", Reason: "userModified"}) {
		t.Fatalf("partial-conflict skipped=%+v want topWinRate userModified", respPartial.Skipped)
	}
	if got, err := os.ReadFile(importedPath); err != nil || string(got) != importedContent {
		t.Fatalf("partial-conflict modified imported same-UID file: got=%q err=%v", string(got), err)
	}
	topGamesPath := filepath.Join(recDir, "deep-legends-mayhem-145-topGames.json")
	if _, err := os.Stat(topGamesPath); err != nil {
		t.Fatalf("partial-conflict should write non-conflicting topGames: %v", err)
	}

	// 1c. 自动写入遇部分冲突：直接跳过未登记的 topWinRate（原文件不动），正常更新未冲突的 topGames。
	setR325AutoWritePreference(t, application, true, true)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if got, err := os.ReadFile(importedPath); err != nil || string(got) != importedContent {
		t.Fatalf("auto-write altered unrecorded same-UID file: got=%q err=%v", string(got), err)
	}

	// 夹具 2：记录在 manifest 中但内容被用户手改（仍保留合法 UID）。
	// 模拟进程重启，用新的 app 实例读取同一 storeDir 里的 mayhem-item-sets-manifest.json。
	modifiedContent := `{"uid":"deep-legends-mayhem-145-topGames","title":"玩家手改过的标题","type":"global","map":"any","mode":"any","blocks":[{"type":"自定义","items":[{"id":"3089","count":1}]}]}`
	if err := os.WriteFile(topGamesPath, []byte(modifiedContent), 0o600); err != nil {
		t.Fatal(err)
	}

	restarted := &app{
		champions: p,
		storage:   &localStore{root: storeDir},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 101, PUUID: "puuid-manifest-test"},
	}
	t.Cleanup(restarted.resetMayhemAutoItemSets)

	// 2a. 手动双写且两套全部冲突（topWinRate 未登记 + topGames 已登记但被改）：返回 409 conflict + 两项 skipped(userModified)。
	recAllBoth := httptest.NewRecorder()
	restarted.handleMayhemItemSetsApply(recAllBoth, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
	if recAllBoth.Code != http.StatusConflict {
		t.Fatalf("all-conflict two kinds status=%d want 409 body=%s", recAllBoth.Code, recAllBoth.Body.String())
	}
	var respAllBoth mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recAllBoth.Body.Bytes(), &respAllBoth); err != nil {
		t.Fatal(err)
	}
	wantBothSkipped := []mayhemItemSetSkipped{
		{Kind: "topWinRate", Reason: "userModified"},
		{Kind: "topGames", Reason: "userModified"},
	}
	if respAllBoth.Error != "conflict" || len(respAllBoth.Written) != 0 || !reflect.DeepEqual(respAllBoth.Skipped, wantBothSkipped) {
		t.Fatalf("unexpected both-conflict resp: %+v", respAllBoth)
	}
	if got, err := os.ReadFile(importedPath); err != nil || string(got) != importedContent {
		t.Fatalf("unrecorded file altered on 409: got=%q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(topGamesPath); err != nil || string(got) != modifiedContent {
		t.Fatalf("user-modified file altered on 409: got=%q err=%v", string(got), err)
	}

	// 2b. 手动单写被改文件（全部冲突）：返回 409 conflict + skipped(userModified)，保留手改内容。
	rec2 := httptest.NewRecorder()
	restarted.handleMayhemItemSetsApply(rec2, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topGames"]}`)))
	if rec2.Code != http.StatusConflict {
		t.Fatalf("modified recorded file status=%d want 409 body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 mayhemItemSetsApplyResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.Error != "conflict" || len(resp2.Skipped) != 1 || resp2.Skipped[0] != (mayhemItemSetSkipped{Kind: "topGames", Reason: "userModified"}) {
		t.Fatalf("unexpected modified conflict resp: %+v", resp2)
	}
	if got, err := os.ReadFile(topGamesPath); err != nil || string(got) != modifiedContent {
		t.Fatalf("user-modified file was overwritten: got=%q err=%v", string(got), err)
	}

	// 2c. 移走未登记的 topWinRate 后手动双写（基于“记录里但内容被改”夹具的部分冲突）：
	// 返回 200，topWinRate 照常写入，被改的 topGames 放进 skipped(userModified) 且原内容不动。
	if err := os.Remove(importedPath); err != nil {
		t.Fatal(err)
	}
	recPartialModified := httptest.NewRecorder()
	restarted.handleMayhemItemSetsApply(recPartialModified, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
	if recPartialModified.Code != http.StatusOK {
		t.Fatalf("partial modified conflict status=%d want 200 body=%s", recPartialModified.Code, recPartialModified.Body.String())
	}
	var respPartialMod mayhemItemSetsApplyResponse
	if err := json.Unmarshal(recPartialModified.Body.Bytes(), &respPartialMod); err != nil {
		t.Fatal(err)
	}
	if len(respPartialMod.Written) != 1 || respPartialMod.Written[0].Kind != "topWinRate" {
		t.Fatalf("partial modified written=%+v want topWinRate", respPartialMod.Written)
	}
	if len(respPartialMod.Skipped) != 1 || respPartialMod.Skipped[0] != (mayhemItemSetSkipped{Kind: "topGames", Reason: "userModified"}) {
		t.Fatalf("partial modified skipped=%+v want topGames userModified", respPartialMod.Skipped)
	}
	if got, err := os.ReadFile(topGamesPath); err != nil || string(got) != modifiedContent {
		t.Fatalf("partial modified overwrote user file: got=%q err=%v", string(got), err)
	}

	// 2d. 本局结束（局末统一清扫，不依赖自动写入开关）后再写入另一英雄盖伦 86：
	// 未被修改的助手文件 topWinRate 应被清理，而被用户改过的 topGames 绝不能被删！
	// （同局手动写入已登记进本局记录并受保护，所以跨英雄清理要等到局末才会清掉它。）
	restarted.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"None"`)})
	waitR325MayhemIdle(t, restarted)
	recOther := httptest.NewRecorder()
	restarted.handleMayhemItemSetsApply(recOther, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
	if recOther.Code != http.StatusOK {
		t.Fatalf("apply 86 status=%d body=%s", recOther.Code, recOther.Body.String())
	}
	if _, err := os.Stat(importedPath); !os.IsNotExist(err) {
		t.Fatalf("unmodified owned 145 topWinRate should be cleaned up, err=%v", err)
	}
	if got, err := os.ReadFile(topGamesPath); err != nil || string(got) != modifiedContent {
		t.Fatalf("cleanup removed/altered user-modified file: got=%q err=%v", string(got), err)
	}
}

// TestR325MayhemItemSetsTOCTOUAndSymlinkGuards 覆盖问题 2：
// 符号链接目录逃逸拦截、网络请求后目录替换拦截、首次创建 O_EXCL 竞态不覆盖、替换前身份与摘要核对。
func TestR325MayhemItemSetsTOCTOUAndSymlinkGuards(t *testing.T) {
	t.Run("网络等待期间目录被替换为符号链接逃逸被拦截", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		outsideDir := t.TempDir()
		p, _, _ := newR325ARAMKitProvider(t, nil)
		baseTransport := p.client.Transport
		var swapped atomic.Bool
		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			// 在上游网络请求拉取详情期间，模拟外部把 Recommended 替换成指向 installRoot 外部的符号链接。
			if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && swapped.CompareAndSwap(false, true) {
				if err := os.MkdirAll(filepath.Dir(recDir), 0o755); err != nil {
					return nil, err
				}
				_ = os.RemoveAll(recDir)
				if err := os.Symlink(outsideDir, recDir); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			}
			return baseTransport.RoundTrip(req)
		})}

		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}
		rec := httptest.NewRecorder()
		application.handleMayhemItemSetsApply(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("symlink escape dir status=%d want 500 body=%s", rec.Code, rec.Body.String())
		}
		entries, err := os.ReadDir(outsideDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("must not write into symlink escape directory, found %d files", len(entries))
		}
	})

	t.Run("首次创建O_EXCL拦截并发新文件不覆盖", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

		racedFile := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
		racedContent := `{"uid":"deep-legends-mayhem-145-topWinRate","title":"并发刚创建的用户方案","blocks":[]}`
		// 使用原子计数器记录回调调用次数，避免异步/回调闭包中的非同步捕获写。
		var guardCalls atomic.Int32
		beforeWrite := func() error {
			// 第 1 次在 openVerifiedMayhemDir 前，第 2 次在预检之后、createExclusiveInRoot 之前。
			// 第 3 次恰在临时文件写完、O_EXCL 独占发布前：此时并发插入同名文件。
			if guardCalls.Add(1) == 3 {
				if err := os.WriteFile(racedFile, []byte(racedContent), 0o600); err != nil {
					return err
				}
			}
			return nil
		}

		resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate"}, "manual", beforeWrite)
		if status != http.StatusConflict || err == nil || resp.Error != "conflict" {
			t.Fatalf("O_EXCL race status=%d err=%v resp=%+v want 409 conflict", status, err, resp)
		}
		got, readErr := os.ReadFile(racedFile)
		if readErr != nil || string(got) != racedContent {
			t.Fatalf("O_EXCL failed to preserve raced file: got=%q err=%v", string(got), readErr)
		}
	})

	t.Run("替换前核对文件身份与摘要拦截中途篡改", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

		// 先正常写入一次，登记 manifest。
		if _, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate"}, "manual", nil); err != nil || status != http.StatusOK {
			t.Fatalf("initial apply failed: status=%d err=%v", status, err)
		}

		targetPath := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
		intervenedContent := `{"uid":"deep-legends-mayhem-145-topWinRate","title":"替换前中途插入的编辑","blocks":[]}`
		// 使用原子计数器同步回调次数，满足测试捕获写静态审计。
		var guardCalls atomic.Int32
		beforeWrite := func() error {
			// 第 3 次处于 replaceOwnedInRoot 替换前身份/摘要复核之前：模拟用户此时手改文件。
			if guardCalls.Add(1) == 3 {
				return os.WriteFile(targetPath, []byte(intervenedContent), 0o600)
			}
			return nil
		}

		resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate"}, "manual", beforeWrite)
		if status != http.StatusConflict || err == nil || resp.Error != "conflict" {
			t.Fatalf("replace race status=%d err=%v resp=%+v want 409 conflict", status, err, resp)
		}
		got, readErr := os.ReadFile(targetPath)
		if readErr != nil || string(got) != intervenedContent {
			t.Fatalf("replace race overwrote intervening edit: got=%q err=%v", string(got), readErr)
		}
	})
}

func TestR325MayhemItemSetsUpstream502AndSingleKindPreservesSibling(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})

	// 1. 上游失败返回 502，且绝不提前创建 Config/Global/Recommended 目录。
	offlineProvider := newChampionProvider()
	offlineProvider.client = &http.Client{Transport: r307Transport(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("upstream offline")
	})}
	offlineApp := &app{champions: offlineProvider, connected: true, lcu: client}
	rec502 := httptest.NewRecorder()
	offlineApp.handleMayhemItemSetsApply(rec502, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
	if rec502.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure status=%d want 502 body=%s", rec502.Code, rec502.Body.String())
	}
	if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
		t.Fatalf("upstream 502 must not create Config directory, err=%v", err)
	}

	// 2. 分两次写入同英雄的不同 kind，第二次不应删掉第一次写入的兄弟方案。
	p, _, _ := newR325ARAMKitProvider(t, nil)
	application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}
	rec1 := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(rec1, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topWinRate"]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first apply status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(rec2, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topGames"]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("second apply status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	for _, kind := range []string{"topWinRate", "topGames"} {
		if _, err := os.Stat(filepath.Join(recDir, mayhemItemSetUID(145, kind)+".json")); err != nil {
			t.Fatalf("expected sibling file for %s to remain present: %v", kind, err)
		}
	}
}

// TestR325MayhemItemSetsGuardBeforeDirectoryCreation 覆盖问题 6：
// 落盘拿锁并复核授权之前，绝不创建 Config/Global/Recommended 目录。
func TestR325MayhemItemSetsGuardBeforeDirectoryCreation(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	t.Run("自动写入等待上游期间关闭子开关或总开关后不建目录", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			nextEn    bool
			nextAutoW bool
		}{
			{"关闭autoWriteItemSets子开关", true, false},
			{"关闭enabled总开关", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				installRoot, _ := newR325MayhemInstallDir(t)
				p, _, _ := newR325ARAMKitProvider(t, nil)
				baseTransport := p.client.Transport

				var application *app
				var toggled atomic.Bool
				p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && toggled.CompareAndSwap(false, true) {
						// 模拟用户在拉取上游数据期间关闭了开关。
						setR325AutoWritePreference(t, application, tc.nextEn, tc.nextAutoW)
					}
					return baseTransport.RoundTrip(req)
				})}

				cell := int64(1)
				cs := lcuChampSelectSession{
					GameID:            96001,
					QueueID:           2400,
					LocalPlayerCellID: &cell,
					MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
				}
				flow := lcuGameflowSession{Phase: "ChampSelect"}
				flow.GameData.GameID = 96001
				flow.GameData.Queue.ID = 2400
				flow.GameData.Queue.GameMode = "KIWI"
				flow.GameData.Queue.MapID = 12
				flow.Map.ID = 12
				flow.Map.GameMode = "KIWI"

				client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/lol-gameflow/v1/gameflow-phase":
						return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
					case "/lol-champ-select/v1/session":
						return r325JSONResponse(http.StatusOK, cs), nil
					case "/lol-gameflow/v1/session":
						return r325JSONResponse(http.StatusOK, flow), nil
					case "/data-store/v1/install-dir":
						return r325JSONResponse(http.StatusOK, installRoot), nil
					default:
						return r325JSONResponse(http.StatusNotFound, nil), nil
					}
				})

				application = &app{
					champions: p,
					storage:   &localStore{root: t.TempDir()},
					connected: true,
					lcu:       client,
					summoner:  Summoner{SummonerID: 7, PUUID: "puuid-guard"},
				}
				t.Cleanup(application.resetMayhemAutoItemSets)
				setR325AutoWritePreference(t, application, true, true)

				application.runMayhemAutoItemSetPass(context.Background(), client)

				if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
					t.Fatalf("Config dir must not be created when authorization revoked before lock, err=%v", err)
				}
			})
		}
	})

	t.Run("手动请求拉取上游期间客户端断开不建目录", func(t *testing.T) {
		installRoot, _ := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		baseTransport := p.client.Transport

		var application *app
		var disconnected atomic.Bool
		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && disconnected.CompareAndSwap(false, true) {
				// 显式绑定 app.mu 的互斥锁类型，便于静态捕获审计识别已持排他锁。
				var appMu *sync.RWMutex = &application.mu
				appMu.Lock()
				application.connected = false
				application.lcu = nil
				appMu.Unlock()
			}
			return baseTransport.RoundTrip(req)
		})}
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application = &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

		rec := httptest.NewRecorder()
		application.handleMayhemItemSetsApply(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("disconnected during fetch status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
			t.Fatalf("Config dir must not be created after client disconnect, err=%v", err)
		}
	})
}

// TestR325MayhemItemSetsPartialCommitAndCleanupFailure 覆盖问题 8 与跨平台失败注入：
// 1. 跨平台确定性故障注入（全平台含 Windows 必跑）：部分提交返回 200+written+failed，清理删除失败上报 deleteFailed 与日志；
// 2. POSIX 目录权限位（chmod 0555）真实权限校验：在 Windows 与 root 下跳过。
func TestR325MayhemItemSetsPartialCommitAndCleanupFailure(t *testing.T) {
	t.Run("跨平台确定性注入_第一套成功第二套写盘失败返回200与failed", func(t *testing.T) {
		origWrite := mayhemWriteExclusive
		t.Cleanup(func() { mayhemWriteExclusive = origWrite })

		var tempWrites atomic.Int32
		mayhemWriteExclusive = func(h *mayhemDirHandle, name string, data []byte) error {
			// 第 1 次写临时文件对应第一套 topWinRate，放行；第 2 次对应第二套 topGames，确定性注入失败。
			if strings.HasPrefix(name, ".dl-mayhem-") && tempWrites.Add(1) == 2 {
				return errors.New("injected disk write failure")
			}
			return origWrite(h, name, data)
		}

		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

		resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate", "topGames"}, "manual", nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("deterministic partial commit status=%d err=%v resp=%+v want 200", status, err, resp)
		}
		if len(resp.Written) != 1 || resp.Written[0].Kind != "topWinRate" {
			t.Fatalf("written=%+v want only topWinRate", resp.Written)
		}
		if len(resp.Failed) != 1 || resp.Failed[0] != (mayhemItemSetFailed{Kind: "topGames", Reason: "writeFailed"}) {
			t.Fatalf("failed=%+v want topGames writeFailed", resp.Failed)
		}
		if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); statErr != nil {
			t.Fatalf("first committed file missing: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topGames.json")); !os.IsNotExist(statErr) {
			t.Fatalf("failed second file should not exist, err=%v", statErr)
		}
	})

	t.Run("跨平台确定性注入_删除旧受管文件失败上报deleteFailed与诊断日志", func(t *testing.T) {
		origRemove := mayhemRemoveFile
		t.Cleanup(func() { mayhemRemoveFile = origRemove })

		installRoot, recDir := newR325MayhemInstallDir(t)
		storeDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(storeDir, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		p, _, _ := newR325ARAMKitProvider(t, nil)
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data-store/v1/install-dir" {
				return r325JSONResponse(http.StatusOK, installRoot), nil
			}
			if req.URL.Path == "/lol-gameflow/v1/session" {
				return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
			}
			return r325JSONResponse(http.StatusNotFound, nil), nil
		})
		application := &app{champions: p, storage: &localStore{root: storeDir}, connected: true, lcu: client}

		// 先写入旧英雄盖伦 86。
		if _, status, err := application.applyMayhemItemSets(context.Background(), client, 86, []string{"topGames"}, "manual", nil); err != nil || status != http.StatusOK {
			t.Fatalf("seed 86 failed: status=%d err=%v", status, err)
		}

		// 仅拦截旧英雄 86 方案文件删除，对临时文件放行，确保全平台确定性触发 deleteFailed 分支。
		mayhemRemoveFile = func(h *mayhemDirHandle, name string) error {
			if name == "deep-legends-mayhem-86-topGames.json" {
				return errors.New("injected delete permission error")
			}
			return origRemove(h, name)
		}

		resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate"}, "manual", nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("deterministic cleanup failure status=%d err=%v resp=%+v want 200", status, err, resp)
		}
		if len(resp.Written) != 1 || resp.Written[0].Kind != "topWinRate" {
			t.Fatalf("written=%+v want topWinRate", resp.Written)
		}
		if len(resp.Failed) != 1 || resp.Failed[0] != (mayhemItemSetFailed{Kind: "cleanup", Reason: "deleteFailed"}) {
			t.Fatalf("failed=%+v want cleanup deleteFailed", resp.Failed)
		}
		if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); statErr != nil {
			t.Fatalf("undeleted file should still exist on disk: %v", statErr)
		}
		application.itemSetMu.Lock()
		manifest := application.loadMayhemManifestLocked()
		application.itemSetMu.Unlock()
		resolvedRecDir, _ := filepath.EvalSymlinks(recDir)
		if _, recorded := manifest.lookup(resolvedRecDir, "deep-legends-mayhem-86-topGames.json"); !recorded {
			t.Fatalf("manifest should retain entry for failed delete so future cleanup can retry")
		}
		rawLog, err := application.storage.readDiagnosticLog()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawLog), `"mayhem_item_sets_cleanup_failed"`) {
			t.Fatalf("expected mayhem_item_sets_cleanup_failed diagnostic log entry, got=%s", string(rawLog))
		}
	})

	t.Run("POSIX只读目录权限位实测", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not block writes on Windows or under root")
		}

		t.Run("第一套成功第二套写盘失败返回200并列出written与failed", func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			p, _, _ := newR325ARAMKitProvider(t, nil)
			client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/data-store/v1/install-dir" {
					return r325JSONResponse(http.StatusOK, installRoot), nil
				}
				if req.URL.Path == "/lol-gameflow/v1/session" {
					return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
				}
				return r325JSONResponse(http.StatusNotFound, nil), nil
			})
			application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}
			t.Cleanup(func() { _ = os.Chmod(recDir, 0o755) })

			// 使用原子计数器记录回调调用次数，避免捕获写竞争。
			var guardCalls atomic.Int32
			beforeWrite := func() error {
				// 第 1 次：锁内授权复核；第 2-3 次：第一套 topWinRate 写入前与独占发布前；
				// 第 4 次：第一套已落盘完毕、即将开始写第二套 topGames 前将目录设为只读。
				if guardCalls.Add(1) == 4 {
					return os.Chmod(recDir, 0o555)
				}
				return nil
			}

			resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate", "topGames"}, "manual", beforeWrite)
			if err != nil || status != http.StatusOK {
				t.Fatalf("partial commit status=%d err=%v resp=%+v want 200", status, err, resp)
			}
			if len(resp.Written) != 1 || resp.Written[0].Kind != "topWinRate" {
				t.Fatalf("written=%+v want only topWinRate", resp.Written)
			}
			if len(resp.Failed) != 1 || resp.Failed[0] != (mayhemItemSetFailed{Kind: "topGames", Reason: "writeFailed"}) {
				t.Fatalf("failed=%+v want topGames writeFailed", resp.Failed)
			}
			if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); statErr != nil {
				t.Fatalf("first committed file missing: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topGames.json")); !os.IsNotExist(statErr) {
				t.Fatalf("failed second file should not exist, err=%v", statErr)
			}
		})

		t.Run("删除旧受管文件失败必须上报failed与诊断日志", func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			storeDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(storeDir, "logs"), 0o700); err != nil {
				t.Fatal(err)
			}
			p, _, _ := newR325ARAMKitProvider(t, nil)
			client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/data-store/v1/install-dir" {
					return r325JSONResponse(http.StatusOK, installRoot), nil
				}
				if req.URL.Path == "/lol-gameflow/v1/session" {
					return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
				}
				return r325JSONResponse(http.StatusNotFound, nil), nil
			})
			application := &app{champions: p, storage: &localStore{root: storeDir}, connected: true, lcu: client}
			t.Cleanup(func() { _ = os.Chmod(recDir, 0o755) })

			// 先写入旧英雄盖伦 86。
			if _, status, err := application.applyMayhemItemSets(context.Background(), client, 86, []string{"topGames"}, "manual", nil); err != nil || status != http.StatusOK {
				t.Fatalf("seed 86 failed: status=%d err=%v", status, err)
			}

			// 写入新英雄卡莎 145（单套）：在写完 145 后、清理旧文件 86 前将目录改为只读，触发真实 Remove 权限失败。
			var guardCalls atomic.Int32
			beforeWrite := func() error {
				// 第 1 次：锁内授权；第 2-3 次：写卡莎 topWinRate；第 4 次：清理旧文件 86 删除前。
				if guardCalls.Add(1) == 4 {
					return os.Chmod(recDir, 0o555)
				}
				return nil
			}
			resp, status, err := application.applyMayhemItemSets(context.Background(), client, 145, []string{"topWinRate"}, "manual", beforeWrite)
			_ = os.Chmod(recDir, 0o755)
			if err != nil || status != http.StatusOK {
				t.Fatalf("cleanup failure status=%d err=%v resp=%+v want 200 with failed item", status, err, resp)
			}
			if len(resp.Written) != 1 || resp.Written[0].Kind != "topWinRate" {
				t.Fatalf("written=%+v want topWinRate", resp.Written)
			}
			if len(resp.Failed) != 1 || resp.Failed[0] != (mayhemItemSetFailed{Kind: "cleanup", Reason: "deleteFailed"}) {
				t.Fatalf("failed=%+v want cleanup deleteFailed", resp.Failed)
			}
			// 删除失败的旧文件仍在磁盘且仍保留在 manifest 中。
			if _, statErr := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); statErr != nil {
				t.Fatalf("undeleted file should still exist on disk: %v", statErr)
			}
			application.itemSetMu.Lock()
			manifest := application.loadMayhemManifestLocked()
			application.itemSetMu.Unlock()
			resolvedRecDir, _ := filepath.EvalSymlinks(recDir)
			if _, recorded := manifest.lookup(resolvedRecDir, "deep-legends-mayhem-86-topGames.json"); !recorded {
				t.Fatalf("manifest should retain entry for failed delete so future cleanup can retry")
			}
			// 检查诊断日志已记录清理失败事件。
			rawLog, err := application.storage.readDiagnosticLog()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rawLog), `"mayhem_item_sets_cleanup_failed"`) {
				t.Fatalf("expected mayhem_item_sets_cleanup_failed diagnostic log entry, got=%s", string(rawLog))
			}
		})
	})
}

func TestR325MayhemAutoWriteToggleModeAndOncePerGameChampion(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var mu sync.Mutex
	phase := "ChampSelect"
	cell := int64(3)
	cs := lcuChampSelectSession{
		GameID:            91001,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 91001
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	installDirCalls := 0

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, phase), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			installDirCalls++
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 7, PUUID: "self-puuid"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)

	// 1. 默认设置（autoWriteItemSets=false）：不触发写入，不访问 install-dir。
	rawCS, _ := json.Marshal(cs)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	waitR325MayhemIdle(t, application)
	mu.Lock()
	gotCalls := installDirCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("autoWriteItemSets default off should not write, installDirCalls=%d", gotCalls)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); !os.IsNotExist(err) {
		t.Fatal("should not create item set file when autoWriteItemSets is off")
	}

	// 2. 总开关关闭即使子开关开着也不写入。
	setR325AutoWritePreference(t, application, false, true)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("master switch off should block auto write, installDirCalls=%d", gotCalls)
	}

	// 3. 开启总开关 + autoWriteItemSets，验证非海斗模式全部跳过（含经典海斗 ARAM_MAYHEM_CLASSIC）。
	setR325AutoWritePreference(t, application, true, true)
	nonMayhemCases := []struct {
		name     string
		queueID  int64
		gameMode string
		mapID    int64
	}{
		{"单双排420", 420, "CLASSIC", 11},
		{"普通大乱斗450", 450, "ARAM", 12},
		{"斗魂竞技场1700", 1700, "CHERRY", 30},
		{"经典版海斗", 2400, "ARAM_MAYHEM_CLASSIC", 12},
		{"KIWI非map12", 0, "KIWI", 11},
	}
	for _, tc := range nonMayhemCases {
		mu.Lock()
		cs.QueueID = tc.queueID
		flow.GameData.Queue.ID = tc.queueID
		flow.GameData.Queue.GameMode = tc.gameMode
		flow.GameData.Queue.MapID = tc.mapID
		flow.Map.ID = tc.mapID
		flow.Map.GameMode = tc.gameMode
		mu.Unlock()
		application.runMayhemAutoItemSetPass(context.Background(), client)
	}
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("non-mayhem matches must never auto-write, installDirCalls=%d", gotCalls)
	}

	// 4. 海斗对局（queue 2400），英雄尚未确定（ChampionID=0）时不写。
	mu.Lock()
	cs.QueueID = 2400
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	cs.MyTeam[0].ChampionID = 0
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("unselected champion must not auto-write, installDirCalls=%d", gotCalls)
	}

	// 5. 英雄确定为卡莎 145 后自动写一次；同局反复触发事件/轮询/进入 GameStart 不重复写（每局每英雄 <= 1 次）。
	mu.Lock()
	cs.MyTeam[0].ChampionID = 145
	rawCS, _ = json.Marshal(cs)
	mu.Unlock()
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	waitR325MayhemIdle(t, application)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 切入 GameStart（同 gameId 91001、同英雄 145），仍不重复写。
	mu.Lock()
	phase = "GameStart"
	flow.Phase = "GameStart"
	flow.GameData.TeamOne = []lcuLivePlayer{{PUUID: "self-puuid", SummonerID: 7, ChampionID: 145}}
	mu.Unlock()
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"GameStart"`)})
	waitR325MayhemIdle(t, application)

	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("same game + same champion must write at most once, got installDirCalls=%d", gotCalls)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
		t.Fatalf("missing auto-written topWinRate file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topGames.json")); err != nil {
		t.Fatalf("missing auto-written topGames file: %v", err)
	}

	// 6. 同局 A(145) -> B(86) -> A(145)：写 B 时保留 A 文件，换回 A 不重写且 A 文件仍在磁盘！
	mu.Lock()
	phase = "ChampSelect"
	flow.Phase = "ChampSelect"
	cs.MyTeam[0].ChampionID = 86
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("new champion in same game should write once, installDirCalls=%d", gotCalls)
	}
	// 同局切到 B 后，A 的两个文件与 B 的文件都应保留在磁盘上。
	for _, f := range []string{
		"deep-legends-mayhem-145-topWinRate.json",
		"deep-legends-mayhem-145-topGames.json",
		"deep-legends-mayhem-86-topGames.json",
	} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("same-game swap A->B must preserve %s: %v", f, err)
		}
	}

	mu.Lock()
	cs.MyTeam[0].ChampionID = 145
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("switching back to already-written champion in same game must not exceed once, installDirCalls=%d", gotCalls)
	}
	// 换回 A 后，A 的方案文件仍在磁盘且可正常解析。
	for _, kind := range []string{"topWinRate", "topGames"} {
		raw, err := os.ReadFile(filepath.Join(recDir, mayhemItemSetUID(145, kind)+".json"))
		if err != nil {
			t.Fatalf("after A->B->A switchback, %s file missing: %v", kind, err)
		}
		var doc recommendedItemSet
		if err := json.Unmarshal(raw, &doc); err != nil || doc.UID != mayhemItemSetUID(145, kind) {
			t.Fatalf("after A->B->A switchback, %s invalid: %+v err=%v", kind, doc, err)
		}
	}

	// 7. 结算 EndOfGame 后开启新一局（queue=0 但 KIWI+map12，新 gameId 91002），卡莎 145 重新允许自动写一次，且上局 86 被清理。
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"EndOfGame"`)})
	waitR325MayhemIdle(t, application)
	mu.Lock()
	phase = "ChampSelect"
	cs.GameID = 91002
	cs.QueueID = 0
	cs.MyTeam[0].ChampionID = 145
	flow.GameData.GameID = 91002
	flow.GameData.Queue.ID = 0
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("next mayhem game (KIWI+map12) should auto-write once, installDirCalls=%d", gotCalls)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); !os.IsNotExist(err) {
		t.Fatalf("previous game champion 86 file should be cleaned up after EndOfGame/next game, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
		t.Fatalf("new game champion 145 file missing: %v", err)
	}

	// 8. 验证队列 2300 / 2400 / 3270 仅在模式与地图字段完整时识别为海斗对局；字段缺失时必须拒绝。
	for _, q := range []int64{2300, 2400, 3270} {
		if !isMayhemAutoMatch(q, "KIWI", 12) {
			t.Fatalf("queue %d + KIWI + map 12 must be recognized as mayhem", q)
		}
		if !isMayhemAutoMatch(q, "ARAM_MAYHEM", 12) {
			t.Fatalf("queue %d + ARAM_MAYHEM + map 12 must be recognized as mayhem", q)
		}
		if isMayhemAutoMatch(q, "", 0) || isMayhemAutoMatch(q, "", 12) || isMayhemAutoMatch(q, "KIWI", 0) {
			t.Fatalf("queue %d with missing mode/map must NOT be recognized as mayhem", q)
		}
	}
	if !isMayhemAutoMatch(0, "KIWI", 12) {
		t.Fatal("KIWI + map 12 must be recognized as mayhem")
	}
}

// TestR325MayhemAutoWriteStrictModeAndGameflowFailure 覆盖问题 3：
// gameflow 会话读取失败、2400 共用队列缺少模式/地图字段、或经典版海斗均不得自动写入；字段补全后允许恢复写入。
func TestR325MayhemAutoWriteStrictModeAndGameflowFailure(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var mu sync.Mutex
	flowStatus := http.StatusInternalServerError
	flow := lcuGameflowSession{}
	cell := int64(1)
	cs := lcuChampSelectSession{
		GameID:            93100,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	installDirCalls := 0

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			if flowStatus != http.StatusOK {
				return r325JSONResponse(flowStatus, map[string]string{"message": "unavailable"}), nil
			}
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			installDirCalls++
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 12, PUUID: "puuid-strict-mode"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. gameflow 会话失败（500），即使选人会话提供 queueId=2400 也不写入。
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 2. gameflow 成功但只有 queue=2400，缺少 gameMode 与 mapId（无法排除经典海斗）-> 不写。
	mu.Lock()
	flowStatus = http.StatusOK
	flow = lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 93100
	flow.GameData.Queue.ID = 2400
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 3. 仅有 queue=2400 + mapId=12，仍缺 gameMode -> 不写。
	mu.Lock()
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 4. queue=2400 + gameMode=ARAM_MAYHEM_CLASSIC + mapId=12（经典版海斗）-> 不写。
	mu.Lock()
	flow.GameData.Queue.GameMode = "ARAM_MAYHEM_CLASSIC"
	flow.Map.GameMode = "ARAM_MAYHEM_CLASSIC"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 5. queue=2400 + KIWI + mapId=12 但队列名称明确标为经典模式版 -> 不写。
	mu.Lock()
	flow.GameData.Queue.GameMode = "KIWI"
	flow.Map.GameMode = "KIWI"
	flow.GameData.Queue.Name = "海克斯大乱斗 经典模式版"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 6. queue=3270 但实际是 CHERRY + mapId=30 -> 不写。
	mu.Lock()
	cs.QueueID = 3270
	flow.GameData.Queue.ID = 3270
	flow.GameData.Queue.Name = ""
	flow.GameData.Queue.GameMode = "CHERRY"
	flow.GameData.Queue.MapID = 30
	flow.Map.ID = 30
	flow.Map.GameMode = "CHERRY"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	mu.Lock()
	gotCalls := installDirCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("missing/classic/mismatched gameflow must never write, installDirCalls=%d", gotCalls)
	}

	// 7. 下一次触发时 gameflow 恢复为完整海克斯海斗数据（queue 2400 + KIWI + map 12）-> 正常自动写入！
	mu.Lock()
	cs.QueueID = 2400
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.Name = "海克斯大乱斗"
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	mu.Lock()
	gotCalls = installDirCalls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("once gameflow confirms hextech-aram, expected 1 write, got %d", gotCalls)
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
		t.Fatalf("expected written file after gameflow confirmation: %v", err)
	}
}

// TestR325MayhemAutoWriteSameGameSwapAndDeferredCleanup 覆盖问题 4：
// 同局 A->B->A 换英雄保留本局已写方案，手动为另一英雄写入亦不删本局自动方案，推迟跨英雄清理到对局结束或下一局开始。
func TestR325MayhemAutoWriteSameGameSwapAndDeferredCleanup(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var mu sync.Mutex
	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            95001,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 95001
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 44, PUUID: "puuid-swap"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// A(145) -> B(86) -> 手动再写 B(86) -> 换回 A(145)
	application.runMayhemAutoItemSetPass(context.Background(), client)

	mu.Lock()
	cs.MyTeam[0].ChampionID = 86
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 同局中手动为 B(86) 触发写入，也不应误删本局已自动写入的 A(145)。
	recManual := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recManual, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
	if recManual.Code != http.StatusOK {
		t.Fatalf("manual apply B failed: status=%d body=%s", recManual.Code, recManual.Body.String())
	}

	mu.Lock()
	cs.MyTeam[0].ChampionID = 145
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 检查最终磁盘文件：A(145) 的两套方案与 B(86) 的方案均完整存在。
	for _, f := range []string{
		"deep-legends-mayhem-145-topWinRate.json",
		"deep-legends-mayhem-145-topGames.json",
		"deep-legends-mayhem-86-topGames.json",
	} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("expected file %s to remain present during same game A->B->A: %v", f, err)
		}
	}

	// 进入下一局 95002（无 EndOfGame 直接切新局），选盖伦 86 -> 跨英雄清理应把上局遗留的 145 清掉！
	mu.Lock()
	cs.GameID = 95002
	flow.GameData.GameID = 95002
	cs.MyTeam[0].ChampionID = 86
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)

	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
		t.Fatalf("new game champion 86 file missing: %v", err)
	}
	for _, stale := range []string{
		"deep-legends-mayhem-145-topWinRate.json",
		"deep-legends-mayhem-145-topGames.json",
	} {
		if _, err := os.Stat(filepath.Join(recDir, stale)); !os.IsNotExist(err) {
			t.Fatalf("previous game file %s should be cleaned up on next game start, err=%v", stale, err)
		}
	}

	// 局 2 结束（EndOfGame）-> 自动清理局 2 写入的 86。
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"EndOfGame"`)})
	waitR325MayhemIdle(t, application)
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); !os.IsNotExist(err) {
		t.Fatalf("EndOfGame cleanup should remove finished game file 86, err=%v", err)
	}
}

// TestR325MayhemAutoWriteReconnectDedupCancelAndRetryBackoff 覆盖问题 5：
// 1. 断连并更换客户端实例后，按「账号 puuid/summonerId + gameId + championId」保留去重不重复写；
// 2. 断连取消旧连接飞行中任务避免重复 goroutine；
// 3. 502 瞬时失败不记成功，退避期内不反复打上游，退避后自动重试恢复。
func TestR325MayhemAutoWriteReconnectDedupCancelAndRetryBackoff(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	origBackoff := mayhemAutoRetryBaseBackoff
	mayhemAutoWriteDebounce = 0
	mayhemAutoRetryBaseBackoff = 40 * time.Millisecond
	t.Cleanup(func() {
		mayhemAutoWriteDebounce = origDebounce
		mayhemAutoRetryBaseBackoff = origBackoff
	})

	t.Run("断连换客户端实例保留同账号同局去重且不同账号独立", func(t *testing.T) {
		installRoot, _ := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            97001,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 97001
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		var installDirCalls atomic.Int32
		makeClient := func() *LCUClient {
			return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/lol-gameflow/v1/gameflow-phase":
					return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
				case "/lol-champ-select/v1/session":
					return r325JSONResponse(http.StatusOK, cs), nil
				case "/lol-gameflow/v1/session":
					return r325JSONResponse(http.StatusOK, flow), nil
				case "/data-store/v1/install-dir":
					installDirCalls.Add(1)
					return r325JSONResponse(http.StatusOK, installRoot), nil
				default:
					return r325JSONResponse(http.StatusNotFound, nil), nil
				}
			})
		}

		client1 := makeClient()
		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client1,
			summoner:  Summoner{SummonerID: 701, PUUID: "puuid-account-A"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		// 客户端实例 1 写入一次。
		application.runMayhemAutoItemSetPass(context.Background(), client1)
		if got := installDirCalls.Load(); got != 1 {
			t.Fatalf("first client write calls=%d want 1", got)
		}

		// 模拟客户端断开连接并更换为全新客户端实例 2，仍为同一账号、同一 gameId 与同一英雄。
		application.cancelMayhemAutoItemSetSession()
		client2 := makeClient()
		application.mu.Lock()
		application.lcu = client2
		application.mu.Unlock()

		rawCS, _ := json.Marshal(cs)
		application.observeMayhemAutoItemSetEvent(context.Background(), client2, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
		waitR325MayhemIdle(t, application)
		application.runMayhemAutoItemSetPass(context.Background(), client2)

		if got := installDirCalls.Load(); got != 1 {
			t.Fatalf("reconnect with new client on same account+game+champion must dedup, got calls=%d", got)
		}

		// 切换账号（仅 summonerId 不同的账号 B）再连上同一 gameId -> 不共享账号 A 的去重记录，允许写 1 次。
		application.cancelMayhemAutoItemSetSession()
		client3 := makeClient()
		application.mu.Lock()
		application.lcu = client3
		application.summoner = Summoner{SummonerID: 702}
		application.mu.Unlock()

		application.runMayhemAutoItemSetPass(context.Background(), client3)
		if got := installDirCalls.Load(); got != 2 {
			t.Fatalf("different account should have independent dedup record, got calls=%d want 2", got)
		}
	})

	t.Run("断连立即取消旧连接飞行中任务避免重复goroutine", func(t *testing.T) {
		p, _, _ := newR325ARAMKitProvider(t, nil)
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)

		slowClient := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-req.Context().Done()
			select {
			case canceled <- struct{}{}:
			default:
			}
			return nil, req.Context().Err()
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       slowClient,
			summoner:  Summoner{SummonerID: 703, PUUID: "puuid-cancel"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		application.triggerMayhemAutoItemSet(context.Background(), slowClient)
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("slow client request did not start")
		}

		application.cancelMayhemAutoItemSetSession()
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("cancelMayhemAutoItemSetSession did not cancel in-flight old client task")
		}
	})

	t.Run("502瞬时失败不记成功且退避期内不打上游_退避后重试成功", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		baseTransport := p.client.Transport

		var upstreamFail atomic.Bool
		upstreamFail.Store(true)
		var upstreamDetailCalls atomic.Int32

		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") {
				upstreamDetailCalls.Add(1)
				if upstreamFail.Load() {
					return r325JSONResponse(http.StatusBadGateway, map[string]string{"error": "upstream"}), nil
				}
			}
			return baseTransport.RoundTrip(req)
		})}

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            97501,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 97501
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		var installDirCalls atomic.Int32
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				installDirCalls.Add(1)
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 705, PUUID: "puuid-backoff"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		// 第 1 次尝试遭遇 502：不应写盘也不应记为已写。
		application.runMayhemAutoItemSetPass(context.Background(), client)
		afterFirstAttempt := upstreamDetailCalls.Load()
		if afterFirstAttempt < 1 || installDirCalls.Load() != 1 {
			t.Fatalf("first 502 attempt should hit install-dir(1) and upstream(>=1), got install=%d upstream=%d", installDirCalls.Load(), afterFirstAttempt)
		}
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); !os.IsNotExist(err) {
			t.Fatalf("502 must not create item set file, err=%v", err)
		}

		// 退避期内立刻高频触发：必须被海斗退避窗口挡住，既不打 LCU install-dir 也不打上游。
		rawCS, _ := json.Marshal(cs)
		for i := 0; i < 5; i++ {
			application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
			application.triggerMayhemAutoItemSet(context.Background(), client)
		}
		waitR325MayhemIdle(t, application)
		if got := installDirCalls.Load(); got != 1 {
			t.Fatalf("during backoff window installDirCalls=%d want 1 (must short-circuit)", got)
		}
		if got := upstreamDetailCalls.Load(); got != afterFirstAttempt {
			t.Fatalf("during backoff window upstream calls=%d want %d (no storm)", got, afterFirstAttempt)
		}

		// 退避期结束且上游恢复 200（同步清除 aramkit 自身 2 分钟负缓存以模拟时间推移）：
		// 下一次触发应成功重试并落盘，随后不再重写。
		upstreamFail.Store(false)
		ak := p.aramkitClient()
		ak.mu.Lock()
		ak.retry = map[string]time.Time{}
		ak.mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		application.triggerMayhemAutoItemSet(context.Background(), client)
		waitR325MayhemIdle(t, application)

		afterRecovery := upstreamDetailCalls.Load()
		if afterRecovery <= afterFirstAttempt || installDirCalls.Load() != 2 {
			t.Fatalf("after backoff recovery expected retry call, got install=%d upstream=%d (was %d)", installDirCalls.Load(), afterRecovery, afterFirstAttempt)
		}
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
			t.Fatalf("expected item set file after retry recovery: %v", err)
		}

		// 成功后继续触发，短路不再打上游或 install-dir。
		application.triggerMayhemAutoItemSet(context.Background(), client)
		waitR325MayhemIdle(t, application)
		if got := upstreamDetailCalls.Load(); got != afterRecovery || installDirCalls.Load() != 2 {
			t.Fatalf("after success no more calls expected, got install=%d upstream=%d want 2/%d", installDirCalls.Load(), got, afterRecovery)
		}
	})
}

// TestR325MayhemAutoWriteCacheShortCircuitAndEventReuse 覆盖问题 7：
// 1. 开关走内存缓存，关闭时零磁盘 IO、零 LCU 请求，设置变更即时同步；
// 2. 复用事件里已有的阶段与选人英雄（不发多余 phase/champ-select 请求）；
// 3. 已写过当前 gameId+championId 时每秒选人时钟和重复选人事件直接短路，零 LCU 请求。
func TestR325MayhemAutoWriteCacheShortCircuitAndEventReuse(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, _ := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var phaseCalls, csCalls, flowCalls, installDirCalls atomic.Int32
	cell := int64(2)
	cs := lcuChampSelectSession{
		GameID:            98001,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 98001
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			phaseCalls.Add(1)
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			csCalls.Add(1)
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			flowCalls.Add(1)
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			installDirCalls.Add(1)
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: storeDir},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 88, PUUID: "puuid-cache-test"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)

	// 1. 预热内存缓存为关闭状态，然后故意篡改磁盘文件为 autoWriteItemSets=true：
	// 若走内存缓存（零磁盘 IO），则不会读到磁盘篡改值，保持零 IO、零 LCU 请求。
	setR325AutoWritePreference(t, application, true, false)
	tampered := `{"schema":1,"values":{},"mayhemAssist":{"enabled":true,"autoWriteItemSets":true}}`
	if err := os.WriteFile(filepath.Join(storeDir, "ui-preferences.json"), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	rawCS, _ := json.Marshal(cs)
	for i := 0; i < 20; i++ {
		application.triggerMayhemAutoItemSet(context.Background(), client)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	}
	waitR325MayhemIdle(t, application)
	if phaseCalls.Load() != 0 || csCalls.Load() != 0 || flowCalls.Load() != 0 || installDirCalls.Load() != 0 {
		t.Fatalf("disabled switch must incur 0 LCU calls and 0 disk reads, got phase=%d cs=%d flow=%d install=%d",
			phaseCalls.Load(), csCalls.Load(), flowCalls.Load(), installDirCalls.Load())
	}

	// 2. 通过正式偏好接口开启开关 -> 内存缓存立刻更新生效。
	setR325AutoWritePreference(t, application, true, true)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	waitR325MayhemIdle(t, application)

	// 复用了事件里的 phase="ChampSelect" 和 cs -> phaseCalls 和 csCalls 均应为 0，仅发 1 次 flow 确认海斗模式！
	if phaseCalls.Load() != 0 || csCalls.Load() != 0 {
		t.Fatalf("should reuse event phase and champ-select session, got phaseCalls=%d csCalls=%d", phaseCalls.Load(), csCalls.Load())
	}
	if flowCalls.Load() != 1 || installDirCalls.Load() != 1 {
		t.Fatalf("expected 1 flow check and 1 install-dir write, got flow=%d install=%d", flowCalls.Load(), installDirCalls.Load())
	}

	// 3. 已写过当前 gameId(98001) + championId(145)：
	// 连续模拟 10 次每秒选人时钟 tick 和 10 次重复选人事件 -> 入口直接短路，0 个新增 LCU 请求！
	for i := 0; i < 10; i++ {
		application.triggerMayhemAutoItemSet(context.Background(), client)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	}
	waitR325MayhemIdle(t, application)
	if phaseCalls.Load() != 0 || csCalls.Load() != 0 || flowCalls.Load() != 1 || installDirCalls.Load() != 1 {
		t.Fatalf("already-written game+champion must short-circuit with 0 extra LCU calls, got phase=%d cs=%d flow=%d install=%d",
			phaseCalls.Load(), csCalls.Load(), flowCalls.Load(), installDirCalls.Load())
	}

	// 4. 同局换英雄为 86（事件驱动）：复用事件中的 phase/cs 及同局已确认的 flow，0 次额外探测请求！
	cs.MyTeam[0].ChampionID = 86
	rawCS86, _ := json.Marshal(cs)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS86})
	waitR325MayhemIdle(t, application)
	if phaseCalls.Load() != 0 || csCalls.Load() != 0 || flowCalls.Load() != 1 || installDirCalls.Load() != 2 {
		t.Fatalf("same-game hero switch should reuse cached phase/cs/flow, got phase=%d cs=%d flow=%d install=%d",
			phaseCalls.Load(), csCalls.Load(), flowCalls.Load(), installDirCalls.Load())
	}
}

func TestR325MayhemItemSetsRouteRegistered(t *testing.T) {
	mainSrc, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(mainSrc)
	stylesIdx := strings.Index(text, `mux.HandleFunc("GET /api/mayhem/styles", a.authorized(a.handleMayhemStyles))`)
	applyIdx := strings.Index(text, `mux.HandleFunc("POST /api/mayhem/item-sets/apply", a.authorized(a.handleMayhemItemSetsApply))`)
	if stylesIdx < 0 || applyIdx < 0 {
		t.Fatalf("missing mayhem routes in main.go: stylesIdx=%d applyIdx=%d", stylesIdx, applyIdx)
	}
	if applyIdx <= stylesIdx || applyIdx-stylesIdx > 160 {
		t.Fatalf("POST /api/mayhem/item-sets/apply should be registered right after /api/mayhem/styles")
	}
}

// TestR325MayhemItemSetsManualAutoInterleaveNoDelete 覆盖返工 2 问题 2：
// 手动请求在锁外网络等待期间，若本局自动写入完成另一英雄 A，手动清理拿锁后必须动态合并保护集合，绝不误删 A。
func TestR325MayhemItemSetsManualAutoInterleaveNoDelete(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)
	baseTransport := p.client.Transport

	manualInFetch := make(chan struct{})
	releaseManual := make(chan struct{})
	var blockedOnce atomic.Bool

	p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/champion-details/86.json") && blockedOnce.CompareAndSwap(false, true) {
			close(manualInFetch)
			<-releaseManual
		}
		return baseTransport.RoundTrip(req)
	})}

	cell := int64(1)
	cs := lcuChampSelectSession{
		GameID:            99201,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99201
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 301, PUUID: "puuid-interleave"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 并发启动手动写入盖伦 86，卡在锁外上游网络等待处（此时自动写入尚未开始）。
	manualDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		application.handleMayhemItemSetsApply(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
		manualDone <- rec.Code
	}()

	select {
	case <-manualInFetch:
	case <-time.After(3 * time.Second):
		t.Fatal("manual apply did not reach upstream fetch in time")
	}

	// 2. 在手动请求等待上游期间，并发完成本局海斗英雄卡莎 145 的自动写入。
	application.runMayhemAutoItemSetPass(context.Background(), client)
	for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("auto-written file %s missing before manual resume: %v", f, err)
		}
	}

	// 3. 放行手动请求完成落盘与跨英雄清理。
	close(releaseManual)
	select {
	case code := <-manualDone:
		if code != http.StatusOK {
			t.Fatalf("manual apply status=%d want 200", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual apply did not finish in time")
	}

	// 4. 断言：手动写入的 86 存在，且并发期间自动写入的本局英雄 145 两套文件均完整保留在磁盘上！
	for _, f := range []string{
		"deep-legends-mayhem-86-topGames.json",
		"deep-legends-mayhem-145-topWinRate.json",
		"deep-legends-mayhem-145-topGames.json",
	} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("expected file %s to survive manual/auto interleave: %v", f, err)
		}
	}
}

// TestR325MayhemAutoWriteSessionMismatchAndStaleHintFlow 覆盖返工 2 问题 3：
// 选人 cs 与 gameflow 的非零 GameID / QueueID 必须一致；复用 hint.flow 必须精确匹配 cs.GameID；
// 换局滞留旧海斗 flow 时不得误写非海斗，也不得污染缓存。
func TestR325MayhemAutoWriteSessionMismatchAndStaleHintFlow(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var mu sync.Mutex
	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99302,
		QueueID:           450, // 新局普通 ARAM
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99301 // 滞留的上一局海斗 flow
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	var flowCalls, installDirCalls atomic.Int32
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			flowCalls.Add(1)
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			installDirCalls.Add(1)
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 302, PUUID: "puuid-mismatch"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 收到滞留上一局海斗的 /lol-gameflow/v1/session 事件（hint.flow GameID=99301），而新局选人是普通 ARAM（GameID=99302, Queue=450）。
	rawOldFlow, _ := json.Marshal(flow)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/session", Data: rawOldFlow})
	waitR325MayhemIdle(t, application)
	if installDirCalls.Load() != 0 {
		t.Fatalf("stale hint.flow from previous mayhem game must not write for new ARAM game, calls=%d", installDirCalls.Load())
	}
	state := application.mayhemAutoState()
	state.mu.Lock()
	cachedKey := state.observedFlowGameKey
	state.mu.Unlock()
	if cachedKey == "game:99302" {
		t.Fatalf("new ARAM game must not be cached as confirmed mayhem flow, observedFlowGameKey=%q", cachedKey)
	}

	// 2. 同 GameID 但非零 QueueID 不一致（cs.QueueID=450 vs flow.Queue.ID=2400）：拒绝写入。
	mu.Lock()
	cs.GameID = 99303
	cs.QueueID = 450
	flow.GameData.GameID = 99303
	flow.GameData.Queue.ID = 2400
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if installDirCalls.Load() != 0 {
		t.Fatalf("mismatched non-zero QueueID must not auto-write, calls=%d", installDirCalls.Load())
	}

	// 3. hint.flow 缺少 GameID(0) 时不得直接复用，必须现拉 /lol-gameflow/v1/session 复核（现拉返回普通 ARAM -> 拒绝）。
	mu.Lock()
	cs.GameID = 99304
	cs.QueueID = 2400
	flow.GameData.GameID = 99304
	flow.GameData.Queue.ID = 450
	flow.GameData.Queue.GameMode = "ARAM"
	flow.Map.GameMode = "ARAM"
	mu.Unlock()
	zeroGameFlow := lcuGameflowSession{Phase: "ChampSelect"}
	zeroGameFlow.GameData.Queue.ID = 2400
	zeroGameFlow.GameData.Queue.GameMode = "KIWI"
	zeroGameFlow.GameData.Queue.MapID = 12
	zeroGameFlow.Map.ID = 12
	zeroGameFlow.Map.GameMode = "KIWI"
	beforeFlowCalls := flowCalls.Load()
	application.runMayhemAutoItemSetPassWithHint(context.Background(), client, &mayhemAutoEventHint{
		phase: "ChampSelect",
		cs:    cloneChampSelectSession(cs),
		flow:  &zeroGameFlow,
	}, 0)
	if flowCalls.Load() <= beforeFlowCalls {
		t.Fatalf("hint.flow with zero GameID must not be reused without fetching live flow")
	}
	if installDirCalls.Load() != 0 {
		t.Fatalf("live ARAM flow after ignoring zero-GameID hint must not write, calls=%d", installDirCalls.Load())
	}

	// 4. 随后双方同步为同一局海克斯海斗（GameID=99305, Queue=2400, KIWI, Map=12）：恢复正常写入。
	mu.Lock()
	cs.GameID = 99305
	cs.QueueID = 2400
	flow.GameData.GameID = 99305
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if installDirCalls.Load() != 1 {
		t.Fatalf("synced mayhem match should write once, calls=%d", installDirCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
		t.Fatalf("expected written file once cs and flow match: %v", err)
	}
}

// TestR325MayhemAutoWriteStaleGoroutineCannotResetNewClient 覆盖返工 2 问题 4：
// 断连重连瞬态下旧连接 goroutine 进锁后校验 passCtx、seq 与当前客户端，绝不清空或取消新连接状态。
func TestR325MayhemAutoWriteStaleGoroutineCannotResetNewClient(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client1 := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	client2 := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client2,
		summoner:  Summoner{SummonerID: 304, PUUID: "puuid-reconnect-race"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 模拟已切换到 client2，且 client2 正在运行 seq=2 的任务。
	client2Ctx, client2Cancel := context.WithCancel(context.Background())
	defer client2Cancel()
	state := application.mayhemAutoState()
	state.mu.Lock()
	state.client = client2
	state.processingSeq = 2
	state.generation = 7
	state.cancel = client2Cancel
	state.observedPhase = "ChampSelect"
	state.mu.Unlock()

	// 1. 旧连接 goroutine 携已取消 context 与旧 seq=1 进入：不得干扰 client2。
	canceledOldCtx, cancelOld := context.WithCancel(context.Background())
	cancelOld()
	application.runMayhemAutoItemSetPassWithHint(canceledOldCtx, client1, nil, 1)

	// 2. 旧连接 goroutine 携未取消 context 但过期 seq=1 进入：不得干扰 client2。
	application.runMayhemAutoItemSetPassWithHint(context.Background(), client1, nil, 1)

	// 3. 旧连接同步调用（seq=0）但当前活跃客户端已是 client2：不得干扰 client2。
	application.runMayhemAutoItemSetPassWithHint(context.Background(), client1, nil, 0)

	state.mu.Lock()
	gotClient := state.client
	gotSeq := state.processingSeq
	gotGen := state.generation
	gotPhase := state.observedPhase
	state.mu.Unlock()

	if gotClient != client2 || gotSeq != 2 || gotGen != 7 || gotPhase != "ChampSelect" {
		t.Fatalf("stale client1 goroutine corrupted client2 state: clientMatch=%v seq=%d gen=%d phase=%q",
			gotClient == client2, gotSeq, gotGen, gotPhase)
	}
	if client2Ctx.Err() != nil {
		t.Fatalf("stale client1 goroutine canceled client2 context: %v", client2Ctx.Err())
	}
}

// TestR325MayhemAutoWriteToggleOffAbortNoBackoffImmediateReopen 覆盖返工 2 问题 5：
// 拉取上游期间用户关闭开关触发的主动中止不得落入 retryFailures / 10s 退避，立即重开开关应可立刻写入。
func TestR325MayhemAutoWriteToggleOffAbortNoBackoffImmediateReopen(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	origBackoff := mayhemAutoRetryBaseBackoff
	mayhemAutoWriteDebounce = 0
	mayhemAutoRetryBaseBackoff = 10 * time.Second // 保持真实 10s 长退避，确保绝非靠等待过期通过
	t.Cleanup(func() {
		mayhemAutoWriteDebounce = origDebounce
		mayhemAutoRetryBaseBackoff = origBackoff
	})

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)
	baseTransport := p.client.Transport

	var application *app
	var toggledOff atomic.Bool
	p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && toggledOff.CompareAndSwap(false, true) {
			setR325AutoWritePreference(t, application, true, false)
		}
		return baseTransport.RoundTrip(req)
	})}

	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99501,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99501
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application = &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 305, PUUID: "puuid-abort-reopen"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 第 1 次触发：拉取上游期间用户关开关 -> beforeWrite 主动中止，不写盘、不计失败退避。
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
		t.Fatalf("aborted write must not create Config dir, err=%v", err)
	}
	state := application.mayhemAutoState()
	state.mu.Lock()
	composite := mayhemAutoCompositeKey("puuid:puuid-abort-reopen", "game:99501")
	rec := state.games[composite]
	failures := 0
	hasRetryAfter := false
	if rec != nil {
		failures = rec.retryFailures[145]
		_, hasRetryAfter = rec.retryAfter[145]
	}
	state.mu.Unlock()
	if failures != 0 || hasRetryAfter {
		t.Fatalf("user toggle-off abort must not record backoff: failures=%d hasRetryAfter=%v", failures, hasRetryAfter)
	}

	// 立即重新开启开关并触发（不等待 10s）：必须立刻自动写入成功！
	setR325AutoWritePreference(t, application, true, true)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("immediate reopen after toggle-off abort failed to write %s: %v", f, err)
		}
	}
}

// TestR325MayhemAutoWriteAccountSwitchClearsProtection 覆盖返工 2 问题 6：
// 账号 A 未经 EndOfGame 直接断连换号成账号 B 后，旧账号活跃局保护不得残留，
// 账号 B 无论直接查询保护集合、进入非活跃阶段还是手动写入，均不受账号 A 残留状态阻塞。
func TestR325MayhemAutoWriteAccountSwitchClearsProtection(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99601,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99601
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	makeClient := func() *LCUClient {
		return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})
	}

	clientA := makeClient()
	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       clientA,
		summoner:  Summoner{SummonerID: 3061, PUUID: "puuid-acc-A"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 账号 A 在海斗局自动写入卡莎 145，确认同账号活跃态受保护。
	application.runMayhemAutoItemSetPass(context.Background(), clientA)
	if prot := application.mayhemProtectedChampions(); !prot[145] {
		t.Fatalf("account A active champion 145 should be protected, got=%+v", prot)
	}

	// 2. 账号 A 掉线换号为账号 B（未经历 EndOfGame）。
	application.cancelMayhemAutoItemSetSession()
	clientB := makeClient()
	application.mu.Lock()
	application.lcu = clientB
	application.summoner = Summoner{SummonerID: 3062, PUUID: "puuid-acc-B"}
	application.mu.Unlock()

	// 换号后即时检查保护集合：账号不匹配且未在活跃局，必须返回 nil。
	if prot := application.mayhemProtectedChampions(); len(prot) != 0 {
		t.Fatalf("after switching to account B, old account A protection leaked: %+v", prot)
	}

	// 3. 账号 B 进入非活跃阶段（Lobby）：必须重置 activeGameKey。
	application.observeMayhemAutoItemSetEvent(context.Background(), clientB, LCUEvent{
		URI:  "/lol-gameflow/v1/gameflow-phase",
		Data: json.RawMessage(`"Lobby"`),
	})
	waitR325MayhemIdle(t, application)
	state := application.mayhemAutoState()
	state.mu.Lock()
	gotActiveGameKey := state.activeGameKey
	state.mu.Unlock()
	if gotActiveGameKey != "" {
		t.Fatalf("account B entering Lobby must clear stale activeGameKey, got=%q", gotActiveGameKey)
	}

	// 4. 账号 B 手动写入盖伦 86：账号 A 残留的卡莎 145 受管文件应被正常跨英雄清理。
	recManual := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recManual, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
	if recManual.Code != http.StatusOK {
		t.Fatalf("account B manual apply failed: status=%d body=%s", recManual.Code, recManual.Body.String())
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
		t.Fatalf("account B file missing: %v", err)
	}
	for _, stale := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, stale)); !os.IsNotExist(err) {
			t.Fatalf("stale account A file %s should be cleaned up by account B write, err=%v", stale, err)
		}
	}
}

// TestR325MayhemItemSetsFallbackExclusiveSyncFailureNoResidue 覆盖返工 2 问题 7：
// 硬链接不可用回退到 O_CREATE|O_EXCL 分支时，若 Sync 失败必须同步删除新建目标文件，
// 防止残留未登记文件导致后续永久误判 userModified。
func TestR325MayhemItemSetsFallbackExclusiveSyncFailureNoResidue(t *testing.T) {
	origLink := mayhemLinkFile
	origSync := mayhemSyncFile
	t.Cleanup(func() {
		mayhemLinkFile = origLink
		mayhemSyncFile = origSync
	})

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, storage: &localStore{root: t.TempDir()}, connected: true, lcu: client}

	// 强制硬链接失败，走 O_EXCL 回退分支；第 2 次 Sync（回退直接写目标文件时）注入失败。
	mayhemLinkFile = func(oldname, newname string) error {
		return errors.New("hard links unsupported on filesystem")
	}
	var syncCalls atomic.Int32
	mayhemSyncFile = func(f *os.File) error {
		if syncCalls.Add(1) == 2 {
			return errors.New("injected fallback sync failure")
		}
		return origSync(f)
	}

	recFail := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recFail, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topWinRate"]}`)))
	if recFail.Code != http.StatusInternalServerError {
		t.Fatalf("fallback sync failure status=%d want 500 body=%s", recFail.Code, recFail.Body.String())
	}
	targetPath := filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")
	if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
		t.Fatalf("fallback sync failure must remove partial target file, err=%v", err)
	}

	// 恢复 Sync（仍走硬链接回退分支）再次写入：因未残留脏文件，必须正常写入成功而非 409 userModified！
	mayhemSyncFile = origSync
	recOK := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recOK, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145,"kinds":["topWinRate"]}`)))
	if recOK.Code != http.StatusOK {
		t.Fatalf("retry after cleaned fallback failure status=%d want 200 body=%s", recOK.Code, recOK.Body.String())
	}
	if _, err := os.Stat(targetPath); err != nil {
		t.Fatalf("expected target file after retry on fallback path: %v", err)
	}
}

// TestR325MayhemAutoWriteDebounceAndRecheck 覆盖返工 2 问题 9：
// 使用非零 mayhemAutoWriteDebounce 验证防抖延迟、防抖期间换英雄取消旧任务，以及防抖后二次校验 latestCS。
func TestR325MayhemAutoWriteDebounceAndRecheck(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 50 * time.Millisecond
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	t.Run("防抖到期后二次校验仍为同英雄则写入", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            99901,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99901
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		var csRecheckCalls atomic.Int32
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-champ-select/v1/session":
				csRecheckCalls.Add(1)
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3091, PUUID: "puuid-debounce-ok"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		rawCS, _ := json.Marshal(cs)
		start := time.Now()
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
		waitR325MayhemIdle(t, application)
		elapsed := time.Since(start)

		if elapsed < 35*time.Millisecond {
			t.Fatalf("debounce finished too early (%v), expected >=35ms", elapsed)
		}
		if csRecheckCalls.Load() < 1 {
			t.Fatalf("expected post-debounce /lol-champ-select/v1/session recheck call, got %d", csRecheckCalls.Load())
		}
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
			t.Fatalf("expected written file after debounce recheck: %v", err)
		}
	})

	t.Run("防抖期间换英雄取消旧防抖_仅写最终英雄", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		var mu sync.Mutex
		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            99902,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99902
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			switch req.URL.Path {
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3092, PUUID: "puuid-debounce-swap"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		rawCS145, _ := json.Marshal(cs)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS145})

		time.Sleep(15 * time.Millisecond)
		mu.Lock()
		cs.MyTeam[0].ChampionID = 86
		rawCS86, _ := json.Marshal(cs)
		mu.Unlock()
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS86})

		waitR325MayhemIdle(t, application)
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); !os.IsNotExist(err) {
			t.Fatalf("canceled pre-debounce champion 145 must not be written, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
			t.Fatalf("final debounced champion 86 should be written: %v", err)
		}
	})

	t.Run("防抖后二次校验发现英雄已变则拦截写入", func(t *testing.T) {
		installRoot, _ := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		cell := int64(0)
		eventCS := lcuChampSelectSession{
			GameID:            99903,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		liveCS := lcuChampSelectSession{
			GameID:            99903,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 86}}, // 二次校验时服务端已换成 86
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99903
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		var installDirCalls atomic.Int32
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, liveCS), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				installDirCalls.Add(1)
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3093, PUUID: "puuid-debounce-recheck-changed"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		rawCS, _ := json.Marshal(eventCS)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
		waitR325MayhemIdle(t, application)

		if installDirCalls.Load() != 0 {
			t.Fatalf("post-debounce champion mismatch must abort write, installDirCalls=%d", installDirCalls.Load())
		}
		if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
			t.Fatalf("aborted post-debounce write must not create Config dir, err=%v", err)
		}
	})
}

// TestR325MayhemItemSetsPrivacyManifestAndStateBounds 覆盖返工 2 问题 8：
// 验证隐私声明 stores 包含 mayhem-item-sets-manifest.json，以及 mayhemAutoStates 上限与 reset 清理。
func TestR325MayhemItemSetsPrivacyManifestAndStateBounds(t *testing.T) {
	rec := httptest.NewRecorder()
	(&app{}).handlePrivacy(rec, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("privacy status=%d", rec.Code)
	}
	var privacy struct {
		Stores []string `json:"stores"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &privacy); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(privacy.Stores, "\n")
	for _, want := range []string{"mayhem-item-sets-manifest.json", "SHA-256", "不含账号标识或凭据", "不外发"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("privacy stores missing %q: %#v", want, privacy.Stores)
		}
	}

	// 验证 mayhemAutoStates 存在上限且 resetMayhemAutoItemSets 会从全局表移除条目。
	apps := make([]*app, 0, mayhemAutoMaxStates+10)
	for i := 0; i < mayhemAutoMaxStates+10; i++ {
		a := &app{}
		_ = a.mayhemAutoState()
		apps = append(apps, a)
	}
	mayhemAutoStatesMu.Lock()
	gotLen := len(mayhemAutoStates)
	mayhemAutoStatesMu.Unlock()
	if gotLen > mayhemAutoMaxStates {
		t.Fatalf("mayhemAutoStates len=%d exceeds cap %d", gotLen, mayhemAutoMaxStates)
	}
	for _, a := range apps {
		a.resetMayhemAutoItemSets()
	}
	mayhemAutoStatesMu.Lock()
	for _, a := range apps {
		if _, exists := mayhemAutoStates[a]; exists {
			mayhemAutoStatesMu.Unlock()
			t.Fatalf("resetMayhemAutoItemSets must remove app entry from mayhemAutoStates")
		}
	}
	mayhemAutoStatesMu.Unlock()

	// 验证连续触发 finishMayhemAutoGame 时，前一次清理退出 defer 校验 cleanupGen 不会误取消后一次清理。
	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		if req.URL.Path == "/lol-gameflow/v1/session" {
			return r325JSONResponse(http.StatusOK, r326MayhemFlow("InProgress", 880001)), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 3088, PUUID: "puuid-cleanup-gen"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 先由助手写入盖伦 86（合法登记 manifest），作为第二轮结束清理的目标文件。
	if _, status, err := application.applyMayhemItemSets(context.Background(), client, 86, []string{"topGames"}, "manual", nil); err != nil || status != http.StatusOK {
		t.Fatalf("seed 86 failed: status=%d err=%v", status, err)
	}
	loc := settingsLocation{allowedRoot: installRoot, installRoot: installRoot, configRoot: filepath.Join(installRoot, "Config")}
	state := application.mayhemAutoState()

	// 持住 itemSetMu 让第 1 次结束清理卡在拿锁前，再触发第 2 次结束清理覆盖 cleanupGen。
	application.itemSetMu.Lock()
	state.mu.Lock()
	state.client = client
	state.lastAutoLocation = &loc
	rec1, _ := state.ensureGameRecordLocked("puuid:puuid-cleanup-gen", "game:88001")
	rec1.writtenChamps[145] = true
	state.mu.Unlock()
	application.finishMayhemAutoGame(client, "puuid:puuid-cleanup-gen")

	state.mu.Lock()
	rec2, _ := state.ensureGameRecordLocked("puuid:puuid-cleanup-gen", "game:88002")
	rec2.writtenChamps[86] = true
	state.mu.Unlock()
	application.finishMayhemAutoGame(client, "puuid:puuid-cleanup-gen")
	application.itemSetMu.Unlock()

	state.cleanupWG.Wait()
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); !os.IsNotExist(err) {
		t.Fatalf("second finishMayhemAutoGame cleanup should not be canceled by first cleanup defer, err=%v", err)
	}
}

// TestR325MayhemAutoWriteNetworkCancelNoBackoffImmediateSwapBack 覆盖 T3r3 问题 1：
// 换英雄或断连在网络阶段（locateGameSettings 吞 ctx 错误 / 上游拉取）取消 passCtx 时，
// 不得记入 10s 退避也不得写失败诊断日志，换回原英雄或重连后必须立即可写。
func TestR325MayhemAutoWriteNetworkCancelNoBackoffImmediateSwapBack(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	origBackoff := mayhemAutoRetryBaseBackoff
	mayhemAutoWriteDebounce = 0
	mayhemAutoRetryBaseBackoff = 10 * time.Second
	t.Cleanup(func() {
		mayhemAutoWriteDebounce = origDebounce
		mayhemAutoRetryBaseBackoff = origBackoff
	})

	t.Run("选人换英雄在locate阶段取消不记退避_换回立即可写", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		var mu sync.Mutex
		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            99701,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99701
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		locateEntered := make(chan struct{})
		var blockFirstLocate atomic.Bool
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				mu.Lock()
				snap := cs
				mu.Unlock()
				return r325JSONResponse(http.StatusOK, snap), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				if blockFirstLocate.CompareAndSwap(false, true) {
					close(locateEntered)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3701, PUUID: "puuid-net-cancel-swap"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		// 1. 选 A(145) 触发自动写入并卡在 locateGameSettings (/data-store/v1/install-dir)。
		rawA, _ := json.Marshal(cs)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawA})
		select {
		case <-locateEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("first locateGameSettings call did not start in time")
		}

		// 2. 备战席换人 A(145) -> B(86)：取消 A 的 passCtx 并排队写 B。
		mu.Lock()
		cs.MyTeam = []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 86}}
		rawB, _ := json.Marshal(cs)
		mu.Unlock()
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawB})
		waitR325MayhemIdle(t, application)

		// B 应写入成功，且 A 不得记退避、不得写失败日志。
		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
			t.Fatalf("expected champion B(86) written after swap: %v", err)
		}
		state := application.mayhemAutoState()
		state.mu.Lock()
		rec := state.games[mayhemAutoCompositeKey("puuid:puuid-net-cancel-swap", "game:99701")]
		failuresA := 0
		hasRetryA := false
		if rec != nil {
			failuresA = rec.retryFailures[145]
			_, hasRetryA = rec.retryAfter[145]
		}
		state.mu.Unlock()
		if failuresA != 0 || hasRetryA {
			t.Fatalf("network-canceled champion A(145) must not record backoff: failures=%d hasRetryAfter=%v", failuresA, hasRetryA)
		}
		if rawLog, err := application.storage.readDiagnosticLog(); err == nil && strings.Contains(string(rawLog), `"mayhem_auto_item_sets_failed"`) {
			t.Fatalf("network-canceled pass must not log mayhem_auto_item_sets_failed, got=%s", string(rawLog))
		}

		// 3. 立即换回 A(145)（不等待 10s）：必须立刻写入成功。
		mu.Lock()
		cs.MyTeam = []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}}
		rawABack, _ := json.Marshal(cs)
		mu.Unlock()
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawABack})
		waitR325MayhemIdle(t, application)

		for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
			if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
				t.Fatalf("swapping back to A(145) should write %s immediately without 10s backoff: %v", f, err)
			}
		}
	})

	t.Run("断连在locate阶段取消不记退避_重连立即可写", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            99702,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99702
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		locateEntered := make(chan struct{})
		var blockOnce atomic.Bool
		makeClient := func() *LCUClient {
			return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/lol-gameflow/v1/gameflow-phase":
					return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
				case "/lol-champ-select/v1/session":
					return r325JSONResponse(http.StatusOK, cs), nil
				case "/lol-gameflow/v1/session":
					return r325JSONResponse(http.StatusOK, flow), nil
				case "/data-store/v1/install-dir":
					if blockOnce.CompareAndSwap(false, true) {
						close(locateEntered)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return r325JSONResponse(http.StatusOK, installRoot), nil
				default:
					return r325JSONResponse(http.StatusNotFound, nil), nil
				}
			})
		}

		client1 := makeClient()
		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client1,
			summoner:  Summoner{SummonerID: 3702, PUUID: "puuid-net-cancel-disc"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		rawCS, _ := json.Marshal(cs)
		application.observeMayhemAutoItemSetEvent(context.Background(), client1, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
		select {
		case <-locateEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("locate request did not start in time")
		}

		// 断连取消 passCtx 并推进 generation（locateGameSettings 会吞掉 ctx.Err()）。
		application.cancelMayhemAutoItemSetSession()
		waitR325MayhemIdle(t, application)

		state := application.mayhemAutoState()
		state.mu.Lock()
		rec := state.games[mayhemAutoCompositeKey("puuid:puuid-net-cancel-disc", "game:99702")]
		failures := 0
		hasRetry := false
		if rec != nil {
			failures = rec.retryFailures[145]
			_, hasRetry = rec.retryAfter[145]
		}
		state.mu.Unlock()
		if failures != 0 || hasRetry {
			t.Fatalf("disconnect-canceled locate must not record backoff: failures=%d hasRetryAfter=%v", failures, hasRetry)
		}
		if rawLog, err := application.storage.readDiagnosticLog(); err == nil && strings.Contains(string(rawLog), `"mayhem_auto_item_sets_failed"`) {
			t.Fatalf("disconnect-canceled pass must not log mayhem_auto_item_sets_failed, got=%s", string(rawLog))
		}

		// 立即重连新客户端（不等待 10s 退避），应立刻写入成功。
		client2 := makeClient()
		application.mu.Lock()
		application.lcu = client2
		application.mu.Unlock()
		application.runMayhemAutoItemSetPass(context.Background(), client2)

		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
			t.Fatalf("reconnect after canceled pass should write immediately: %v", err)
		}
	})

	t.Run("上游阶段吞掉ctx错误以及generation变化时均不记退避不写失败日志", func(t *testing.T) {
		installRoot, _ := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		baseTransport := p.client.Transport

		upstreamEntered := make(chan struct{})
		var blockOnce atomic.Bool
		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			if req.Context().Err() != nil {
				return nil, errors.New("upstream transport aborted without wrapping canceled")
			}
			if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && blockOnce.CompareAndSwap(false, true) {
				close(upstreamEntered)
				<-req.Context().Done()
				return nil, errors.New("upstream transport aborted without wrapping canceled")
			}
			return baseTransport.RoundTrip(req)
		})}

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            99703,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 99703
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		var application *app
		var failLocateWithGenBump atomic.Bool
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				if failLocateWithGenBump.Load() {
					// 模拟 passCtx 尚未取消但连接代次 generation 已推进时网络返回普通错误。
					st := application.mayhemAutoState()
					st.mu.Lock()
					st.generation++
					st.mu.Unlock()
					return r325JSONResponse(http.StatusInternalServerError, map[string]string{"error": "transient"}), nil
				}
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application = &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3703, PUUID: "puuid-net-cancel-gen"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		// 1. 上游拉取期间 passCtx 被取消且底层返回未包装 canceled 的错误。
		rawCS, _ := json.Marshal(cs)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
		select {
		case <-upstreamEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream fetch did not start in time")
		}
		application.cancelMayhemAutoItemSetSession()
		waitR325MayhemIdle(t, application)

		// 2. passCtx 未取消但网络出错期间 generation 推进，锁内核对 generation 应拒绝记录退避与失败日志。
		failLocateWithGenBump.Store(true)
		application.runMayhemAutoItemSetPass(context.Background(), client)

		state := application.mayhemAutoState()
		state.mu.Lock()
		rec := state.games[mayhemAutoCompositeKey("puuid:puuid-net-cancel-gen", "game:99703")]
		failures := 0
		hasRetry := false
		if rec != nil {
			failures = rec.retryFailures[145]
			_, hasRetry = rec.retryAfter[145]
		}
		state.mu.Unlock()
		if failures != 0 || hasRetry {
			t.Fatalf("canceled/stale-generation network error must not record backoff: failures=%d hasRetryAfter=%v", failures, hasRetry)
		}
		if rawLog, err := application.storage.readDiagnosticLog(); err == nil && strings.Contains(string(rawLog), `"mayhem_auto_item_sets_failed"`) {
			t.Fatalf("canceled/stale-generation pass must not log mayhem_auto_item_sets_failed, got=%s", string(rawLog))
		}
	})
}

// TestR325MayhemAutoWriteSessionToGameMigrationMidWrite 核实并覆盖 T3r3 问题 4：
// cs 与 flow 的 GameID 初始都为 0 时，若写入中途发生 session:... -> game:... 键迁移，
// defer 必须清理迁移后的 inFlight（不永久阻塞该英雄），且成功写入的 writtenChamps 不得丢失。
func TestR325MayhemAutoWriteSessionToGameMigrationMidWrite(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	t.Run("写入中途session迁移到game键_清理inFlight并保留writtenChamps", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)
		baseTransport := p.client.Transport

		fetchEntered := make(chan struct{})
		releaseFetch := make(chan struct{})
		var blockedOnce atomic.Bool
		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && blockedOnce.CompareAndSwap(false, true) {
				close(fetchEntered)
				<-releaseFetch
			}
			return baseTransport.RoundTrip(req)
		})}

		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            0, // 初始为 0，走 session:2400:0
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 0
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3801, PUUID: "puuid-migrate-mid"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		done := make(chan struct{})
		go func() {
			defer close(done)
			application.runMayhemAutoItemSetPass(context.Background(), client)
		}()

		select {
		case <-fetchEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("pass did not reach upstream fetch")
		}

		// 写入中途真实 GameID 到达，发生 session:2400:0 -> game:99801 迁移。
		accountKey := "puuid:puuid-migrate-mid"
		gameComposite := mayhemAutoCompositeKey(accountKey, "game:99801")
		state := application.mayhemAutoState()
		state.mu.Lock()
		_, migratedComposite := state.ensureGameRecordLocked(accountKey, "game:99801")
		state.mu.Unlock()
		if migratedComposite != gameComposite {
			t.Fatalf("migratedComposite=%q want %q", migratedComposite, gameComposite)
		}

		close(releaseFetch)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("pass did not finish after release")
		}

		state.mu.Lock()
		stillInFlight := state.inFlight[gameComposite][145]
		rec := state.games[gameComposite]
		written145 := rec != nil && rec.writtenChamps[145]
		applied145 := rec != nil && rec.appliedChamps[145]
		state.mu.Unlock()

		if stillInFlight {
			t.Fatalf("migrated inFlight for champion 145 was not cleared by defer")
		}
		if !written145 || !applied145 {
			t.Fatalf("migrated game record lost write status: written=%v applied=%v", written145, applied145)
		}

		// 对局结束时必须依据保留的 writtenChamps 清理 145 的受管文件。
		application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{
			URI:  "/lol-gameflow/v1/gameflow-phase",
			Data: json.RawMessage(`"EndOfGame"`),
		})
		waitR325MayhemIdle(t, application)
		for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
			if _, err := os.Stat(filepath.Join(recDir, f)); !os.IsNotExist(err) {
				t.Fatalf("ended game should clean up migrated written champion file %s, err=%v", f, err)
			}
		}
	})

	t.Run("写入中途session迁移且本次失败取消_inFlight清除后后续可正常写该英雄", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		p, _, _ := newR325ARAMKitProvider(t, nil)

		var mu sync.Mutex
		cell := int64(0)
		cs := lcuChampSelectSession{
			GameID:            0,
			QueueID:           2400,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
		}
		flow := lcuGameflowSession{Phase: "ChampSelect"}
		flow.GameData.GameID = 0
		flow.GameData.Queue.ID = 2400
		flow.GameData.Queue.GameMode = "KIWI"
		flow.GameData.Queue.MapID = 12
		flow.Map.ID = 12
		flow.Map.GameMode = "KIWI"

		locateEntered := make(chan struct{})
		var blockedOnce atomic.Bool
		client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				mu.Lock()
				snap := cs
				mu.Unlock()
				return r325JSONResponse(http.StatusOK, snap), nil
			case "/lol-gameflow/v1/session":
				mu.Lock()
				snap := flow
				mu.Unlock()
				return r325JSONResponse(http.StatusOK, snap), nil
			case "/data-store/v1/install-dir":
				if blockedOnce.CompareAndSwap(false, true) {
					close(locateEntered)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})

		application := &app{
			champions: p,
			storage:   &localStore{root: t.TempDir()},
			connected: true,
			lcu:       client,
			summoner:  Summoner{SummonerID: 3802, PUUID: "puuid-migrate-cancel"},
		}
		t.Cleanup(application.resetMayhemAutoItemSets)
		setR325AutoWritePreference(t, application, true, true)

		pass1Ctx, cancelPass1 := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			application.runMayhemAutoItemSetPass(pass1Ctx, client)
		}()

		select {
		case <-locateEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("pass did not reach locate")
		}

		// 中途收到真实 GameID 99802，将 session:2400:0 迁至 game:99802。
		accountKey := "puuid:puuid-migrate-cancel"
		gameComposite := mayhemAutoCompositeKey(accountKey, "game:99802")
		state := application.mayhemAutoState()
		state.mu.Lock()
		state.ensureGameRecordLocked(accountKey, "game:99802")
		state.mu.Unlock()

		// 第 1 轮通过 passCtx 取消退出。
		cancelPass1()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("canceled pass did not exit")
		}

		state.mu.Lock()
		stillInFlight := state.inFlight[gameComposite][145]
		state.mu.Unlock()
		if stillInFlight {
			t.Fatalf("migrated inFlight for champion 145 was not cleared after pass cancellation")
		}

		// 随后使用真实 GameID 99802 再次自动写入 145：绝不能被残留的 inFlight 永久拦死！
		mu.Lock()
		cs.GameID = 99802
		flow.GameData.GameID = 99802
		mu.Unlock()
		application.runMayhemAutoItemSetPass(context.Background(), client)

		if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
			t.Fatalf("champion 145 should not remain blocked by stale migrated inFlight: %v", err)
		}
	})
}

// TestR325MayhemAutoWriteReconnectWindowPreservesProtection 核实并覆盖 T3r3 问题 5：
// 同账号在活跃海斗局断连重连后、第一次 pass 绑定新 client 之前的空窗期内，
// 保护集合仍应保护本局已自动写入的英雄，手动写入另一英雄不得误删该方案。
func TestR325MayhemAutoWriteReconnectWindowPreservesProtection(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99911,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99911
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	makeClient := func() *LCUClient {
		return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
			case "/lol-champ-select/v1/session":
				return r325JSONResponse(http.StatusOK, cs), nil
			case "/lol-gameflow/v1/session":
				return r325JSONResponse(http.StatusOK, flow), nil
			case "/data-store/v1/install-dir":
				return r325JSONResponse(http.StatusOK, installRoot), nil
			default:
				return r325JSONResponse(http.StatusNotFound, nil), nil
			}
		})
	}

	client1 := makeClient()
	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client1,
		summoner:  Summoner{SummonerID: 3911, PUUID: "puuid-reconnect-window"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 本局自动写入卡莎 145。
	application.runMayhemAutoItemSetPass(context.Background(), client1)
	for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("auto-written %s missing: %v", f, err)
		}
	}

	// 2. 断连并重连到新 client2（同账号），此时尚未跑过任何新 pass（空窗期：state.client==nil, observedPhase==""）。
	application.cancelMayhemAutoItemSetSession()
	client2 := makeClient()
	application.mu.Lock()
	application.lcu = client2
	application.mu.Unlock()

	if prot := application.mayhemProtectedChampions(); !prot[145] {
		t.Fatalf("reconnect window for same account active game should still protect champion 145, got=%+v", prot)
	}

	// 3. 在空窗期手动写入另一英雄盖伦 86：本局已自动写入的卡莎 145 不得被跨英雄清理误删。
	recManual := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recManual, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
	if recManual.Code != http.StatusOK {
		t.Fatalf("manual apply during reconnect window failed: status=%d body=%s", recManual.Code, recManual.Body.String())
	}
	for _, f := range []string{
		"deep-legends-mayhem-86-topGames.json",
		"deep-legends-mayhem-145-topWinRate.json",
		"deep-legends-mayhem-145-topGames.json",
	} {
		if _, err := os.Stat(filepath.Join(recDir, f)); err != nil {
			t.Fatalf("file %s should survive manual write during reconnect window: %v", f, err)
		}
	}

	// 4. 随后对局结束：本局自动写入的 145 与手动写入的 86 都由局末统一清扫删除（手动写入同样登记进本局记录）。
	application.observeMayhemAutoItemSetEvent(context.Background(), client2, LCUEvent{
		URI:  "/lol-gameflow/v1/gameflow-phase",
		Data: json.RawMessage(`"EndOfGame"`),
	})
	waitR325MayhemIdle(t, application)
	for _, f := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, f)); !os.IsNotExist(err) {
			t.Fatalf("ended game should still clean up auto-written %s, err=%v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); !os.IsNotExist(err) {
		t.Fatalf("manual-written 86 should be swept after ended game, err=%v", err)
	}
}

// TestR325MayhemAutoWriteSameQueueGameIDMismatchRejected 覆盖 T3r3 问题 2：
// 单独守住 mayhemChampSelectMatchesFlow 的 GameID 一致性校验：
// 同为 2400 队列时，新局 cs{GameID:N+1, Queue:2400} 遇到滞留的旧海克斯 flow{GameID:N, Queue:2400, KIWI, Map 12}，
// 必须拒绝写入且不得污染 observedFlowGameKey。
func TestR325MayhemAutoWriteSameQueueGameIDMismatchRejected(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	var mu sync.Mutex
	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99311, // N+1：新局（例如经典海斗，同属队列 2400）
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99310 // N：滞留的上一局海克斯海斗 flow
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	var installDirCalls atomic.Int32
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			installDirCalls.Add(1)
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 3921, PUUID: "puuid-same-queue-gameid-mismatch"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 同队列 2400、现拉 flow 本身完整合法（KIWI + Map 12），仅 GameID 不一致（N+1 vs N）：必须拒绝写入。
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if installDirCalls.Load() != 0 {
		t.Fatalf("same-queue GameID mismatch (cs=%d vs flow=%d) must not write, installDirCalls=%d", cs.GameID, flow.GameData.GameID, installDirCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(installRoot, "Config")); !os.IsNotExist(err) {
		t.Fatalf("same-queue GameID mismatch must not create Config dir, err=%v", err)
	}
	state := application.mayhemAutoState()
	state.mu.Lock()
	observedKey := state.observedFlowGameKey
	state.mu.Unlock()
	if observedKey == "game:99311" {
		t.Fatalf("mismatched flow must not be recorded as observedFlowGameKey=%q", observedKey)
	}

	// 2. 当 flow 同步为同一局 GameID=99311 后，其余条件均相同，必须正常写入（证实上述拦截完全由 GameID 守卫完成）。
	mu.Lock()
	flow.GameData.GameID = 99311
	mu.Unlock()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if installDirCalls.Load() != 1 {
		t.Fatalf("synced GameID=99311 should write once, installDirCalls=%d", installDirCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-145-topWinRate.json")); err != nil {
		t.Fatalf("expected written file once GameID matches: %v", err)
	}
}

// TestR325MayhemAutoWriteSameClientStaleSeqCannotCancelActive 覆盖 T3r3 建议 3（同 client 旧 seq / passCtx）：
// 保持同一 client（不触发 gameplayClient()!=client 拦截），单独验证 runMayhemAutoItemSetPassWithHint 锁内对 seq 与 passCtx 的守卫。
func TestR325MayhemAutoWriteSameClientStaleSeqCannotCancelActive(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	var lcuCalls atomic.Int32
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		lcuCalls.Add(1)
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 3931, PUUID: "puuid-same-client-seq"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	state := application.mayhemAutoState()

	t.Run("同client存在新seq任务时_旧seq不得取消activeCtx", func(t *testing.T) {
		lcuCalls.Store(0)
		activeCtx, activeCancel := context.WithCancel(context.Background())
		defer activeCancel()

		state.mu.Lock()
		state.client = client
		state.processingSeq = 2
		state.generation = 7
		state.cancel = activeCancel
		state.cancelGen = 5
		state.mu.Unlock()

		application.runMayhemAutoItemSetPassWithHint(context.Background(), client, nil, 1)

		state.mu.Lock()
		gotSeq := state.processingSeq
		gotCancelGen := state.cancelGen
		state.mu.Unlock()
		if activeCtx.Err() != nil {
			t.Fatalf("stale seq=1 on same client canceled active seq=2 context: %v", activeCtx.Err())
		}
		if gotSeq != 2 || gotCancelGen != 5 || lcuCalls.Load() != 0 {
			t.Fatalf("stale seq=1 mutated same-client state: seq=%d cancelGen=%d lcuCalls=%d", gotSeq, gotCancelGen, lcuCalls.Load())
		}
	})

	t.Run("同client在finish清零processingSeq后_旧seq不得执行pass", func(t *testing.T) {
		lcuCalls.Store(0)
		state.mu.Lock()
		state.client = client
		state.processingSeq = 0
		state.cancel = nil
		state.cancelGen = 5
		state.mu.Unlock()

		application.runMayhemAutoItemSetPassWithHint(context.Background(), client, nil, 1)

		state.mu.Lock()
		gotCancelGen := state.cancelGen
		state.mu.Unlock()
		if gotCancelGen != 5 || lcuCalls.Load() != 0 {
			t.Fatalf("stale seq=1 after finish zeroed processingSeq should be ignored: cancelGen=%d lcuCalls=%d", gotCancelGen, lcuCalls.Load())
		}
	})

	t.Run("同client等待state锁期间parent取消_进锁后passCtx拦截不取消activeCtx", func(t *testing.T) {
		lcuCalls.Store(0)
		activeCtx, activeCancel := context.WithCancel(context.Background())
		defer activeCancel()

		parentCtx, cancelParent := context.WithCancel(context.Background())

		state.mu.Lock()
		state.client = client
		state.processingSeq = 0
		state.cancel = activeCancel
		state.cancelGen = 9

		done := make(chan struct{})
		go func() {
			defer close(done)
			application.runMayhemAutoItemSetPassWithHint(parentCtx, client, nil, 0)
		}()

		// 让子 goroutine 越过入口检查并阻塞在 state.mu.Lock()，随后在锁释放前取消 parentCtx。
		time.Sleep(15 * time.Millisecond)
		cancelParent()
		state.mu.Unlock()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("canceled pass goroutine did not finish in time")
		}

		state.mu.Lock()
		gotCancelGen := state.cancelGen
		state.mu.Unlock()
		if activeCtx.Err() != nil {
			t.Fatalf("canceled pass waiting on state.mu canceled activeCtx: %v", activeCtx.Err())
		}
		if gotCancelGen != 9 || lcuCalls.Load() != 0 {
			t.Fatalf("canceled pass mutated state after acquiring state.mu: cancelGen=%d lcuCalls=%d", gotCancelGen, lcuCalls.Load())
		}
	})
}

// TestR325MayhemAutoWriteSameClientAccountSwitchClearsProtection 覆盖 T3r3 建议 3（同 client 换号）：
// 不调用 cancelMayhemAutoItemSetSession、不替换 client 且保持 ChampSelect 活跃阶段，
// 仅切换 summoner，单独守住 mayhemProtectedChampions 的账号比对逻辑。
func TestR325MayhemAutoWriteSameClientAccountSwitchClearsProtection(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	p, _, _ := newR325ARAMKitProvider(t, nil)

	cell := int64(0)
	cs := lcuChampSelectSession{
		GameID:            99321,
		QueueID:           2400,
		LocalPlayerCellID: &cell,
		MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 145}},
	}
	flow := lcuGameflowSession{Phase: "ChampSelect"}
	flow.GameData.GameID = 99321
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"

	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, "ChampSelect"), nil
		case "/lol-champ-select/v1/session":
			return r325JSONResponse(http.StatusOK, cs), nil
		case "/lol-gameflow/v1/session":
			return r325JSONResponse(http.StatusOK, flow), nil
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})

	application := &app{
		champions: p,
		storage:   &localStore{root: t.TempDir()},
		connected: true,
		lcu:       client,
		summoner:  Summoner{SummonerID: 3941, PUUID: "puuid-same-client-A"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	setR325AutoWritePreference(t, application, true, true)

	// 1. 账号 A 在 client 上自动写入卡莎 145，确认同 client 同账号下 145 受保护。
	application.runMayhemAutoItemSetPass(context.Background(), client)
	state := application.mayhemAutoState()
	state.mu.Lock()
	sameClientBound := state.client == client && state.observedPhase == "ChampSelect"
	state.mu.Unlock()
	if !sameClientBound {
		t.Fatalf("expected state bound to same client in ChampSelect phase")
	}
	if prot := application.mayhemProtectedChampions(); !prot[145] {
		t.Fatalf("account A active champion 145 should be protected, got=%+v", prot)
	}

	// 2. 保持同一个 client 与 ChampSelect 状态不变，仅切换当前登录账号为账号 B。
	application.mu.Lock()
	application.summoner = Summoner{SummonerID: 3942, PUUID: "puuid-same-client-B"}
	application.mu.Unlock()

	if prot := application.mayhemProtectedChampions(); len(prot) != 0 {
		t.Fatalf("same-client account switch must not leak account A protection: %+v", prot)
	}

	// 3. 账号 B 在同一 client 上手动写入盖伦 86，账号 A 的 145 受管文件应被正常跨英雄清理。
	recManual := httptest.NewRecorder()
	application.handleMayhemItemSetsApply(recManual, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`)))
	if recManual.Code != http.StatusOK {
		t.Fatalf("account B manual apply failed: status=%d body=%s", recManual.Code, recManual.Body.String())
	}
	if _, err := os.Stat(filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")); err != nil {
		t.Fatalf("account B file missing: %v", err)
	}
	for _, stale := range []string{"deep-legends-mayhem-145-topWinRate.json", "deep-legends-mayhem-145-topGames.json"} {
		if _, err := os.Stat(filepath.Join(recDir, stale)); !os.IsNotExist(err) {
			t.Fatalf("stale account A file %s should be cleaned up on same-client account switch, err=%v", stale, err)
		}
	}
}
