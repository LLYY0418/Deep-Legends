package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestR325MayhemStylesKaiSaFixture(t *testing.T) {
	p, calls, mu := newR325ARAMKitProvider(t, nil)

	res, err := p.loadMayhemStyles(context.Background(), 145)
	if err != nil {
		t.Fatal(err)
	}
	if res.ChampionID != 145 || res.Patch != "26.23" {
		t.Fatalf("unexpected meta: championId=%d patch=%q", res.ChampionID, res.Patch)
	}
	if len(res.Styles) != 2 {
		t.Fatalf("expected 2 styles (topWinRate + topGames), got %d: %+v", len(res.Styles), res.Styles)
	}

	topWR := res.Styles[0]
	topGames := res.Styles[1]
	if topWR.Kind != "topWinRate" {
		t.Fatalf("Styles[0].Kind=%q want topWinRate", topWR.Kind)
	}
	if topGames.Kind != "topGames" {
		t.Fatalf("Styles[1].Kind=%q want topGames", topGames.Kind)
	}
	if strings.ContainsAny(topWR.Name, "!！。.") || strings.Contains(topWR.Name, " ") {
		t.Fatalf("Styles[0].Name contains trailing punct or spaces: %q", topWR.Name)
	}
	if topWR.Name != "小蜜蜂+牙仙子" {
		t.Fatalf("Styles[0].Name=%q want 小蜜蜂+牙仙子", topWR.Name)
	}
	if len(topWR.Augments) == 0 || len(topWR.Augments) > 3 {
		t.Fatalf("Styles[0].Augments length out of bounds: %d", len(topWR.Augments))
	}
	if !topWR.Augments[0].Core || topWR.Augments[0].ID != 3086 || topWR.Augments[0].Name != "小蜜蜂" {
		t.Fatalf("expected core augment 3086 first without punct, got %+v", topWR.Augments[0])
	}
	if topWR.Augments[1].Core || topWR.Augments[1].ID != 2083 {
		t.Fatalf("expected partner augment 2083 second, got %+v", topWR.Augments[1])
	}
	if !strings.HasPrefix(topWR.Augments[0].IconPath, "/api/champion-asset?source=aramkit&path=") {
		t.Fatalf("unexpected augment iconPath: %q", topWR.Augments[0].IconPath)
	}
	if topWR.WinRate != 0.6556 || topWR.Games != 21631 {
		t.Fatalf("unexpected raw winRate/games: %+v", topWR)
	}
	// 验证出装来自 single-augments 3086 -> ap -> profile[0] ([6655, 3089, 4645], starter [3802], boots 含 3020 不含 0)。
	wantCore := []int{6655, 3089, 4645}
	if !reflect.DeepEqual(topWR.CoreItems, wantCore) {
		t.Fatalf("CoreItems=%v want %v", topWR.CoreItems, wantCore)
	}
	wantStarter := []int{3802}
	if !reflect.DeepEqual(topWR.StarterItems, wantStarter) {
		t.Fatalf("StarterItems=%v want %v", topWR.StarterItems, wantStarter)
	}
	if len(topWR.Boots) == 0 || topWR.Boots[0] != 3020 {
		t.Fatalf("expected real boots starting with 3020, got %v", topWR.Boots)
	}
	for _, bootID := range topWR.Boots {
		if bootID <= 0 {
			t.Fatalf("synthetic no-boots id=0 must be filtered out: %v", topWR.Boots)
		}
	}

	// topGames 必须与 topWinRate 组合不同（卡莎场次最高为 1029+3086 虚幻武器+小蜜蜂，104859 场）。
	if topGames.Name == topWR.Name {
		t.Fatalf("Styles[1] must differ from Styles[0], both %q", topWR.Name)
	}
	if topGames.Name != "小蜜蜂+虚幻武器" || topGames.Games != 104859 {
		t.Fatalf("unexpected Styles[1]: %+v", topGames)
	}

	// candidates 最多 6 个，Kind 为空，且按收缩胜率严格降序。
	if len(res.Candidates) != 6 {
		t.Fatalf("len(Candidates)=%d want 6", len(res.Candidates))
	}
	prevShrunk := 2.0
	for i, cand := range res.Candidates {
		if cand.Kind != "" {
			t.Fatalf("Candidates[%d].Kind=%q want empty", i, cand.Kind)
		}
		if len(cand.Augments) > 3 {
			t.Fatalf("Candidates[%d] has >3 augments", i)
		}
		shrunk := mayhemBayesianWinRate(cand.WinRate, cand.Games, 0.4871, mayhemBayesPriorStrength)
		if shrunk > prevShrunk {
			t.Fatalf("Candidates not sorted by Bayesian shrunk winRate at %d: %f > %f", i, shrunk, prevShrunk)
		}
		prevShrunk = shrunk
	}

	// 验证只按需请求了 145，没有预拉其他英雄。
	mu.Lock()
	defer mu.Unlock()
	for reqPath := range calls {
		if strings.Contains(reqPath, "/champion-details/") && !strings.Contains(reqPath, "/145") {
			t.Fatalf("unexpected prefetch of another champion: %s", reqPath)
		}
	}
}

func TestR325MayhemStylesGarenFixtureAndThresholds(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)

	res, err := p.loadMayhemStyles(context.Background(), 86)
	if err != nil {
		t.Fatal(err)
	}
	// 盖伦前 10 组样本最大只有 5553 < 10000，因此不硬凑 topWinRate，只返回 topGames。
	if len(res.Styles) != 1 {
		t.Fatalf("expected 1 style (topGames only) when no combo >=10000 games, got %d: %+v", len(res.Styles), res.Styles)
	}
	if res.Styles[0].Kind != "topGames" || res.Styles[0].Name != "回归基本功+牙仙子" || res.Styles[0].Games != 5553 {
		t.Fatalf("unexpected Garen topGames style: %+v", res.Styles[0])
	}
	// 验证核心海克斯 1004 对应 crit 出装（6631, 3046, ...）且不包含非核心 [2127, 3049] 或 333 场组合。
	if len(res.Styles[0].CoreItems) != 3 || res.Styles[0].CoreItems[0] != 6631 {
		t.Fatalf("unexpected Garen 1004 coreItems: %v", res.Styles[0].CoreItems)
	}
	for _, cand := range res.Candidates {
		if cand.Games < mayhemStyleMinSample {
			t.Fatalf("candidate below 500 games leaked: %+v", cand)
		}
		if strings.Contains(cand.Name, "大师铸就") {
			t.Fatalf("non-core combo leaked into candidates: %+v", cand)
		}
		if !cand.Augments[0].Core {
			t.Fatalf("core augment must come first: %+v", cand.Augments)
		}
	}
}

func TestR325MayhemStylesAssemblyEdgeCases(t *testing.T) {
	augments := map[string]aramkitResource{
		"100": {Name: "小蜜蜂！！！", Icon: "assets/augment/100.webp"},
		"101": {Name: "牙仙子。", Icon: "assets/augment/101.webp"},
		"102": {Name: "回归基本功!?", Icon: "assets/augment/102.webp"},
		"103": {Name: "虚幻武器...", Icon: "assets/augment/103.webp"},
		"104": {Name: "尤里卡~", Icon: "assets/augment/104.webp"},
	}

	t.Run("贝叶斯收缩抑制小样本且topGames遇同一组合顺延第二", func(t *testing.T) {
		combos := []aramkitRawCombo{
			// 100 出现 4 次 -> 核心
			// 组合 A：样本 600、原始胜率 0.68，但收缩后低于组合 B（且未满 10000 不进 topWinRate）
			{aramkitStat: aramkitStat{SampleCount: 600, WinRate: 0.68}, AugmentIDs: []int{101, 100}},
			// 组合 B：样本 40000、原始胜率 0.65，既是最高胜率也是最高场次！
			{aramkitStat: aramkitStat{SampleCount: 40000, WinRate: 0.65}, AugmentIDs: []int{102, 100}},
			// 组合 C：样本 25000、原始胜率 0.60，应作为 topGames 顺延入选
			{aramkitStat: aramkitStat{SampleCount: 25000, WinRate: 0.60}, AugmentIDs: []int{103, 100}},
			// 组合 D：4 个海克斯，验证核心在前并截断到 <=3 个、名称去末尾标点
			{aramkitStat: aramkitStat{SampleCount: 12000, WinRate: 0.58}, AugmentIDs: []int{104, 101, 100, 103}},
			// 组合 E：499 场 < 500 门槛，过滤
			{aramkitStat: aramkitStat{SampleCount: 499, WinRate: 0.90}, AugmentIDs: []int{104, 100}},
		}
		res := assembleMayhemStyles(145, "26.23", 0.50, combos, augments, nil, nil)
		if len(res.Styles) != 2 {
			t.Fatalf("len(Styles)=%d want 2: %+v", len(res.Styles), res.Styles)
		}
		if res.Styles[0].Kind != "topWinRate" || res.Styles[0].Name != "小蜜蜂+回归基本功" {
			t.Fatalf("unexpected topWinRate: %+v", res.Styles[0])
		}
		// 组合 B 既是 topWinRate 又是场次最高，因此 topGames 顺延到组合 C（25000 场）。
		if res.Styles[1].Kind != "topGames" || res.Styles[1].Name != "小蜜蜂+虚幻武器" || res.Styles[1].Games != 25000 {
			t.Fatalf("topGames did not fall through to 2nd highest games: %+v", res.Styles[1])
		}
		// 候选排序首位应是收缩胜率最高的组合 B，而不是 600 场虚高的组合 A。
		if res.Candidates[0].Name != "小蜜蜂+回归基本功" {
			t.Fatalf("Bayesian shrinkage failed to suppress small sample: first=%+v", res.Candidates[0])
		}
		// 4 海克斯组合应截断为 <=3 个且核心 100 在第一位、无末尾标点。
		foundMulti := false
		for _, cand := range res.Candidates {
			if cand.Games == 12000 {
				foundMulti = true
				if len(cand.Augments) != 3 || cand.Augments[0].ID != 100 || !cand.Augments[0].Core {
					t.Fatalf("multi-augment combo ordering/truncation failed: %+v", cand)
				}
				if cand.Name != "小蜜蜂+尤里卡+牙仙子" {
					t.Fatalf("multi-augment name=%q want 小蜜蜂+尤里卡+牙仙子", cand.Name)
				}
			}
		}
		if !foundMulti {
			t.Fatal("expected 12000-game candidate to be present")
		}
	})

	t.Run("仅有一组合格时不硬凑第二个流派", func(t *testing.T) {
		combos := []aramkitRawCombo{
			{aramkitStat: aramkitStat{SampleCount: 15000, WinRate: 0.62}, AugmentIDs: []int{100, 101}},
			{aramkitStat: aramkitStat{SampleCount: 100, WinRate: 0.60}, AugmentIDs: []int{100, 102}},
			{aramkitStat: aramkitStat{SampleCount: 200, WinRate: 0.59}, AugmentIDs: []int{100, 103}},
		}
		res := assembleMayhemStyles(145, "26.23", 0.50, combos, augments, nil, nil)
		if len(res.Styles) != 1 || res.Styles[0].Kind != "topWinRate" {
			t.Fatalf("expected only 1 style without padding, got %+v", res.Styles)
		}
	})

	t.Run("无核心海克斯返回空数组且不拉single-augments", func(t *testing.T) {
		detailNoCore := `{"champion":{"id":999,"rank":100,"tier":"C","stats":{"sampleCount":50000,"winRate":0.5,"pickRate":0.05}},"augmentCombinations":[
			{"rank":1,"augmentIds":[100,101],"sampleCount":5000,"winRate":0.55},
			{"rank":2,"augmentIds":[102,103],"sampleCount":4000,"winRate":0.54}
		]}`
		var versions aramkitVersions
		r325Fixture(t, "versions", &versions)
		v, _ := selectARAMKitVersion(versions)
		p, calls, mu := newR325ARAMKitProvider(t, map[string][]byte{
			"/" + v.DataPath + "/stats/all/champion-details/999.json": []byte(detailNoCore),
		})
		res, err := p.loadMayhemStyles(context.Background(), 999)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Styles) != 0 || len(res.Candidates) != 0 {
			t.Fatalf("expected empty styles/candidates, got %+v", res)
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"styles":[]`) || !strings.Contains(string(b), `"candidates":[]`) {
			t.Fatalf("expected JSON empty arrays, got %s", string(b))
		}
		mu.Lock()
		defer mu.Unlock()
		if calls["/"+v.DataPath+"/stats/all/champion-details/999-single-augments.json"] != 0 {
			t.Fatal("should not fetch single-augments when no eligible combo exists")
		}
	})
}

func TestR325MayhemItemSetTitle(t *testing.T) {
	style := MayhemStyle{
		Name:    "小蜜蜂+牙仙子+回归基本功",
		WinRate: 0.5884,
	}

	// 1. 宽松：完整输出「组合名 58.8%」，不含 DL 前缀。
	full := mayhemItemSetTitle(style, 24)
	if full != "小蜜蜂+牙仙子+回归基本功 58.8%" {
		t.Fatalf("full title=%q want 小蜜蜂+牙仙子+回归基本功 58.8%%", full)
	}
	if strings.Contains(full, "DL") {
		t.Fatalf("title must not contain DL prefix: %q", full)
	}

	// 2. 去胜率：完整 19 rune > 15，组合名 13 rune <= 15，去掉胜率保留完整组合名。
	noWR := mayhemItemSetTitle(style, 15)
	if noWR != "小蜜蜂+牙仙子+回归基本功" {
		t.Fatalf("no-winrate title=%q want 小蜜蜂+牙仙子+回归基本功", noWR)
	}

	// 3. 截短最后一个海克斯名（末尾加「…」），不截前两个。
	// 「小蜜蜂+牙仙子+」占 8 rune，maxRunes=11 剩余 3 rune -> 「回归…」
	truncated := mayhemItemSetTitle(style, 11)
	if truncated != "小蜜蜂+牙仙子+回归…" {
		t.Fatalf("truncated title=%q want 小蜜蜂+牙仙子+回归…", truncated)
	}
	if utf8.RuneCountInString(truncated) != 11 {
		t.Fatalf("truncated rune length=%d want 11", utf8.RuneCountInString(truncated))
	}

	// 4. 极小 maxRunes（avail == 1 与 avail <= 0）：依然不截断前两个海克斯名。
	if got := mayhemItemSetTitle(style, 9); got != "小蜜蜂+牙仙子+…" {
		t.Fatalf("avail=1 title=%q want 小蜜蜂+牙仙子+…", got)
	}
	if got := mayhemItemSetTitle(style, 6); got != "小蜜蜂+牙仙子…" {
		t.Fatalf("avail<=0 title=%q want 小蜜蜂+牙仙子…", got)
	}

	// 5. 两海克斯组合与仅靠 Augments 拼接的兜底。
	twoStyle := MayhemStyle{
		Augments: []MayhemAugmentRef{{Name: "虚幻武器"}, {Name: "小蜜蜂！！！"}},
		WinRate:  0.535,
	}
	if got := mayhemItemSetTitle(twoStyle, 20); got != "虚幻武器+小蜜蜂 53.5%" {
		t.Fatalf("two-augment title=%q want 虚幻武器+小蜜蜂 53.5%%", got)
	}
}

func TestR325MayhemStylesHTTPHandler(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	application := &app{champions: p}

	// 1. 非法 championId 一律返回 400。
	for _, query := range []string{"", "?championId=", "?championId=abc", "?championId=0", "?championId=-5", "?championId=100001"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/mayhem/styles"+query, nil)
		application.handleMayhemStyles(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query=%q status=%d want 400", query, rec.Code)
		}
	}

	// 2. 正常参数返回 200 及合法 MayhemStylesResult JSON。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/mayhem/styles?championId=145", nil)
	application.handleMayhemStyles(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload MayhemStylesResult
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ChampionID != 145 || len(payload.Styles) != 2 || payload.Styles[0].Kind != "topWinRate" {
		t.Fatalf("unexpected HTTP response payload: %+v", payload)
	}

	// 3. 上游失败时沿用现有 ARAMKit 接口返回 502。
	offlineProvider := newChampionProvider()
	offlineProvider.client = &http.Client{Transport: r307Transport(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("upstream offline")
	})}
	offlineApp := &app{champions: offlineProvider}
	recErr := httptest.NewRecorder()
	offlineApp.handleMayhemStyles(recErr, httptest.NewRequest(http.MethodGet, "/api/mayhem/styles?championId=145", nil))
	if recErr.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure status=%d want 502", recErr.Code)
	}

	// 4. 校验 main.go 已注册路由。
	mainSrc, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainSrc), `mux.HandleFunc("GET /api/mayhem/styles", a.authorized(a.handleMayhemStyles))`) {
		t.Fatal("GET /api/mayhem/styles route not registered in backend/main.go")
	}
}
