package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

func setR325AutoWritePreference(t *testing.T, a *app, enabled bool, autoWrite bool) {
	t.Helper()
	if a.storage == nil {
		a.storage = &localStore{root: t.TempDir()}
	}
	prefs := uiPreferences{
		Schema:       1,
		Values:       map[string]string{},
		MayhemAssist: defaultMayhemAssistSettings(),
	}
	prefs.MayhemAssist.Enabled = enabled
	prefs.MayhemAssist.AutoWriteItemSets = autoWrite
	raw, err := json.Marshal(prefs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.storage.root, "ui-preferences.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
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
	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, connected: true, lcu: client}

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
	if len(resp.Written) != 2 || len(resp.Skipped) != 0 {
		t.Fatalf("written=%+v skipped=%+v", resp.Written, resp.Skipped)
	}
	if !strings.Contains(rec.Body.String(), `"skipped":[]`) {
		t.Fatalf("skipped must encode as empty JSON array: %s", rec.Body.String())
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
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, connected: true, lcu: client}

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
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 预置各类文件：
	// 1. 合法的旧英雄助手海斗方案 -> 应被清理
	oldOwnFile := filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")
	if err := os.WriteFile(oldOwnFile, []byte(`{"uid":"deep-legends-mayhem-86-topGames","title":"旧方案","blocks":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. 伪造文件名但 UID 非本助手的他人方案 -> 绝不能删改
	forgedNameFile := filepath.Join(recDir, "deep-legends-mayhem-86-topWinRate.json")
	forgedContent := `{"uid":"user-custom-set","title":"玩家伪造同名方案","blocks":[]}`
	if err := os.WriteFile(forgedNameFile, []byte(forgedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. 普通用户方案（即使带 DL 标记）-> 绝不能删改
	userFile := filepath.Join(recDir, "my-kaisa.json")
	userContent := `{"uid":"private-1","title":"小蜜蜂+牙仙子","startedFrom":"DL","blocks":[]}`
	if err := os.WriteFile(userFile, []byte(userContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4. R298 自配置 / 普通推荐文件 -> 必须互不覆盖
	r298File := filepath.Join(recDir, recommendedItemSetUID+".json")
	r298Content := `{"uid":"deep-legends-v2-recommended","title":"[DL] 卡莎","type":"global","map":"any","mode":"any","blocks":[]}`
	if err := os.WriteFile(r298File, []byte(r298Content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 5. 指向外部目录的符号链接 -> 绝不跟随或删除
	externalFile := filepath.Join(t.TempDir(), "external.json")
	externalContent := `{"uid":"deep-legends-mayhem-77-topGames","title":"外部文件","blocks":[]}`
	if err := os.WriteFile(externalFile, []byte(externalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(recDir, "deep-legends-mayhem-77-topGames.json")
	symlinkCreated := os.Symlink(externalFile, symlinkFile) == nil

	p, _, _ := newR325ARAMKitProvider(t, nil)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})
	application := &app{champions: p, connected: true, lcu: client}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":145}`))
	application.handleMayhemItemSetsApply(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 验证旧英雄合法海斗方案已清理。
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

	// 目标文件名被他人伪造占用时，拒绝覆盖并返回 500，原文件不变。
	hijacked := filepath.Join(recDir, "deep-legends-mayhem-86-topGames.json")
	hijackedContent := `{"uid":"third-party","title":"第三方方案","blocks":[]}`
	if err := os.WriteFile(hijacked, []byte(hijackedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	recHijack := httptest.NewRecorder()
	reqHijack := httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(`{"championId":86,"kinds":["topGames"]}`))
	application.handleMayhemItemSetsApply(recHijack, reqHijack)
	if recHijack.Code != http.StatusInternalServerError {
		t.Fatalf("hijacked target status=%d want 500 body=%s", recHijack.Code, recHijack.Body.String())
	}
	gotHijack, err := os.ReadFile(hijacked)
	if err != nil || string(gotHijack) != hijackedContent {
		t.Fatalf("hijacked foreign file was overwritten: got=%q err=%v", string(gotHijack), err)
	}
}

func TestR325MayhemItemSetsUpstream502AndSingleKindPreservesSibling(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	client := newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" {
			return r325JSONResponse(http.StatusOK, installRoot), nil
		}
		return r325JSONResponse(http.StatusNotFound, nil), nil
	})

	// 1. 上游失败返回 502。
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

	// 2. 分两次写入同英雄的不同 kind，第二次不应删掉第一次写入的兄弟方案。
	p, _, _ := newR325ARAMKitProvider(t, nil)
	application := &app{champions: p, connected: true, lcu: client}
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

	waitIdle := func() {
		t.Helper()
		state := application.mayhemAutoState()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			state.mu.Lock()
			busy := state.processing
			state.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("mayhem auto-write goroutine did not finish in time")
	}

	// 1. 默认设置（autoWriteItemSets=false）：不触发写入，不访问 install-dir。
	rawCS, _ := json.Marshal(cs)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-champ-select/v1/session", Data: rawCS})
	waitIdle()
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
	waitIdle()
	application.runMayhemAutoItemSetPass(context.Background(), client)
	application.runMayhemAutoItemSetPass(context.Background(), client)

	// 切入 GameStart（同 gameId 91001、同英雄 145），仍不重复写。
	mu.Lock()
	phase = "GameStart"
	flow.Phase = "GameStart"
	flow.GameData.TeamOne = []lcuLivePlayer{{PUUID: "self-puuid", SummonerID: 7, ChampionID: 145}}
	mu.Unlock()
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"GameStart"`)})
	waitIdle()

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

	// 6. 同一局切换为新英雄盖伦 86 -> 写一次；再换回卡莎 145 -> 本局卡莎已写过不再重复写。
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

	// 7. 结算 EndOfGame 后开启新一局（queue=0 但 KIWI+map12，新 gameId 91002），卡莎 145 重新允许自动写一次。
	application.observeMayhemAutoItemSetEvent(context.Background(), client, LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"EndOfGame"`)})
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

	// 8. 验证队列 2300 / 3270 均被识别为海斗对局。
	for _, q := range []int64{2300, 2400, 3270} {
		if !isMayhemAutoMatch(q, "", 0) {
			t.Fatalf("queue %d must be recognized as mayhem", q)
		}
	}
	if !isMayhemAutoMatch(0, "KIWI", 12) {
		t.Fatal("KIWI + map 12 must be recognized as mayhem")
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
