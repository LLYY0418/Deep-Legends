package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// newR325ChampSelectInsightProvider 复用离线 r325 与 r307 夹具构造可完整执行 loadARAMKitRankings 与 fun-stats 的 provider。
func newR325ChampSelectInsightProvider(t *testing.T, extraFiles map[string][]byte) *championProvider {
	t.Helper()
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"/" + v.ResourcePath + "/zh-CN/resources/champions.json": r307Fixture(t, "champion-identities", nil),
	}
	for k, val := range extraFiles {
		files[k] = val
	}
	p, _, _ := newR325ARAMKitProvider(t, files)
	res := r307Resources(t)
	p.mu.Lock()
	p.championMeta = res.Metadata
	p.mu.Unlock()
	return p
}

func TestR325MayhemChampSelectInsightValidation(t *testing.T) {
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{champions: p}

	invalidQueries := []string{
		"",
		"?self=145",
		"?team=",
		"?team=0",
		"?team=-5",
		"?team=abc",
		"?team=100001",
		"?team=145,,86",
		"?team=145,",
		"?team=,145",
		"?team=145,86,22,117,51,157", // 超过 5 个
		"?team=145&self=-1",
		"?team=145&self=abc",
		"?team=145&self=100001",
		"?team=145&self=145&bench=0",
		"?team=145&self=145&bench=-3",
		"?team=145&self=145&bench=abc",
		"?team=145&self=145&bench=157,,4",
		"?team=145&self=145&bench=157,",
		"?team=145&self=145&bench=1,2,3,4,5,6,7,8,9,10,11", // 超过 10 个
	}
	for _, query := range invalidQueries {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight"+query, nil)
		application.handleMayhemChampSelectInsight(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query=%q status=%d want 400 body=%q", query, rec.Code, rec.Body.String())
		}
	}
}

func TestR325MayhemChampSelectInsightChampionsSwapsAndNoPredictedWinRate(t *testing.T) {
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{champions: p}

	// team 含 22(self, 43.96%) 与 117(49.35%)；bench 含：
	// - 157 (S, 58.90%) 明显更强
	// - 4   (S, 56.80%) 明显更强
	// - 804 (B, 49.53%) 且与队友 117 命中 fun-stats 双人协同 (117, 804, +0.0379)
	// - 7   (D, 43.67%) 弱于 self=22，应被过滤
	// - 99999 无排行数据，不得出现在 champions 中
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=145,86,22,117,51&self=22&bench=157,4,804,7,99999", nil)
	application.handleMayhemChampSelectInsight(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q want no-store", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type=%q want application/json", ct)
	}

	var payload MayhemChampSelectInsight
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Patch != "26.23" {
		t.Fatalf("patch=%q want 26.23", payload.Patch)
	}

	// 校验 champions 覆盖全部有数据的 team + bench ID，且无数据 ID 99999 不出现。
	wantIDs := []string{"145", "86", "22", "117", "51", "157", "4", "804", "7"}
	if len(payload.Champions) != len(wantIDs) {
		t.Fatalf("len(champions)=%d want %d: %+v", len(payload.Champions), len(wantIDs), payload.Champions)
	}
	for _, id := range wantIDs {
		entry, ok := payload.Champions[id]
		if !ok {
			t.Fatalf("missing champion %s in champions map", id)
		}
		if entry.Tier == "" || entry.WinRate <= 0 || entry.WinRate >= 1 || entry.Games <= 0 || entry.Rank <= 0 {
			t.Fatalf("invalid champion entry %s: %+v", id, entry)
		}
	}
	if _, exists := payload.Champions["99999"]; exists {
		t.Fatal("unknown champion 99999 must not appear in champions map")
	}

	// 核对具体夹具数值（157: S, 0.589, 7527282, rank 1；4: rank 2；145: B, 0.4871, 8673596, rank 103；22: rank 171；7: rank 173）。
	yasuo := payload.Champions["157"]
	if yasuo.Tier != "S" || math.Abs(yasuo.WinRate-0.589) > 1e-9 || yasuo.Games != 7527282 || yasuo.Rank != 1 {
		t.Fatalf("unexpected yasuo(157) entry: %+v", yasuo)
	}
	kaisa := payload.Champions["145"]
	if kaisa.Tier != "B" || math.Abs(kaisa.WinRate-0.4871) > 1e-9 || kaisa.Games != 8673596 || kaisa.Rank != 103 {
		t.Fatalf("unexpected kaisa(145) entry: %+v", kaisa)
	}
	if payload.Champions["4"].Rank != 2 || payload.Champions["22"].Rank != 171 || payload.Champions["7"].Rank != 173 {
		t.Fatalf("unexpected ranks: 4=%d 22=%d 7=%d", payload.Champions["4"].Rank, payload.Champions["22"].Rank, payload.Champions["7"].Rank)
	}

	if payload.Team == nil {
		t.Fatal("expected non-nil team strength for complete 5-member team with valid self")
	}

	// 校验 swaps：只含替换 self 后 score > currentTeam.Score 的项（157, 4, 804），严格降序，且不含更弱的 7。
	// 804(49.53%) + duo(117, 804, +3.79%) 对分数加成后，score 高于当前队伍（self=22），应进入 swaps 且附带 Duo。
	if len(payload.Swaps) != 3 {
		t.Fatalf("len(swaps)=%d want 3: %+v", len(payload.Swaps), payload.Swaps)
	}
	found804 := false
	for i, sw := range payload.Swaps {
		if sw.ChampionID == 7 {
			t.Fatal("weaker bench champion 7 must be filtered out of swaps")
		}
		if sw.ChampionID == 99999 {
			t.Fatal("unknown bench champion 99999 without ranking data must not enter swaps")
		}
		if sw.Team.Score <= payload.Team.Score {
			t.Fatalf("swap[%d] champ=%d score=%f <= current=%f", i, sw.ChampionID, sw.Team.Score, payload.Team.Score)
		}
		if i > 0 && payload.Swaps[i-1].Team.Score < sw.Team.Score {
			t.Fatalf("swaps not sorted descending by score: [%d]=%f < [%d]=%f", i-1, payload.Swaps[i-1].Team.Score, i, sw.Team.Score)
		}
		if sw.ChampionID == 804 {
			found804 = true
			if sw.Team.Duo == nil || sw.Team.Duo.ChampionA != 117 || sw.Team.Duo.ChampionB != 804 {
				t.Fatalf("expected swap 804 to carry matched duo (117, 804), got %+v", sw.Team.Duo)
			}
		}
	}
	if !found804 {
		t.Fatalf("expected 804 in swaps, got %+v", payload.Swaps)
	}
	// 157 是榜首(58.9%)，应排在 4(56.8%) 之前。
	if payload.Swaps[0].ChampionID != 157 {
		t.Fatalf("expected top swap to be 157, got %d (%+v)", payload.Swaps[0].ChampionID, payload.Swaps)
	}

	// 校验 team 与 swaps[].team 不含任何预估胜率字段。
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	assertNoWinRateKey := func(label string, obj map[string]any) {
		for k := range obj {
			lower := strings.ToLower(k)
			if strings.Contains(lower, "winrate") || strings.Contains(lower, "win_rate") {
				t.Fatalf("%s must not expose predicted win rate field %q", label, k)
			}
		}
	}
	assertNoWinRateKey("team", raw["team"].(map[string]any))
	for i, item := range raw["swaps"].([]any) {
		m := item.(map[string]any)
		assertNoWinRateKey(fmt.Sprintf("swaps[%d].team", i), m["team"].(map[string]any))
	}
	rawChampions := raw["champions"].(map[string]any)
	yasuoRaw := rawChampions["157"].(map[string]any)
	if gotRank, ok := yasuoRaw["rank"].(float64); !ok || gotRank != 1 {
		t.Fatalf("raw JSON champions[157].rank=%#v want 1", yasuoRaw["rank"])
	}
}

func TestR325MayhemChampSelectInsightSelfZeroAndEdgeCases(t *testing.T) {
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{champions: p}

	t.Run("self为0或省略时team为null且swaps为空数组且champions覆盖team与bench", func(t *testing.T) {
		for _, query := range []string{
			"?team=145,86,22,117,51&self=0&bench=157,4",
			"?team=145,86,22,117,51&bench=157,4",
		} {
			rec := httptest.NewRecorder()
			application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight"+query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("query=%q status=%d body=%s", query, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"team":null`) {
				t.Fatalf("query=%q expected team:null in JSON, got %s", query, body)
			}
			if !strings.Contains(body, `"swaps":[]`) {
				t.Fatalf("query=%q expected empty swaps array in JSON, got %s", query, body)
			}
			var payload MayhemChampSelectInsight
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Team != nil {
				t.Fatalf("query=%q expected nil Team, got %+v", query, payload.Team)
			}
			for _, id := range []string{"145", "86", "22", "117", "51", "157", "4"} {
				if _, ok := payload.Champions[id]; !ok {
					t.Fatalf("query=%q missing champion %s", query, id)
				}
			}
		}
	})

	t.Run("bench全部弱于self或省略时swaps为空数组且不重复输出", func(t *testing.T) {
		rec := httptest.NewRecorder()
		// self=157 榜首，bench 含更弱英雄与重复/已上场英雄，且恰好 10 个元素验证上限边界。
		application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=157,4&self=157&bench=7,84,22,7,157,4,86,64,20,58", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"swaps":[]`) {
			t.Fatalf("expected empty swaps when bench has no stronger swap: %s", rec.Body.String())
		}

		// bench 省略时同样合法。
		recNoBench := httptest.NewRecorder()
		application.handleMayhemChampSelectInsight(recNoBench, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=157&self=157", nil))
		if recNoBench.Code != http.StatusOK || !strings.Contains(recNoBench.Body.String(), `"swaps":[]`) {
			t.Fatalf("omitted bench failed: status=%d body=%s", recNoBench.Code, recNoBench.Body.String())
		}
	})

	t.Run("bench重复强英雄只生成一条swap", func(t *testing.T) {
		rec := httptest.NewRecorder()
		application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=145,86,22,117,51&self=22&bench=157,157,4", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload MayhemChampSelectInsight
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Team == nil {
			t.Fatal("expected non-nil team for complete 5-member team")
		}
		if len(payload.Swaps) != 2 || payload.Swaps[0].ChampionID != 157 || payload.Swaps[1].ChampionID != 4 {
			t.Fatalf("expected deduplicated swaps [157, 4], got %+v", payload.Swaps)
		}
	})
}

func TestR325MayhemChampSelectInsightUpstreamErrors(t *testing.T) {
	t.Run("上游排行失败返回502", func(t *testing.T) {
		offlineProvider := newChampionProvider()
		offlineProvider.client = &http.Client{Transport: r307Transport(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("upstream offline")
		})}
		offlineApp := &app{champions: offlineProvider}

		rec := httptest.NewRecorder()
		offlineApp.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=145,86&self=145&bench=157", nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("upstream failure status=%d want 502", rec.Code)
		}
	})

	t.Run("双人协同拉取失败时降级成功返回200", func(t *testing.T) {
		var versions aramkitVersions
		r325Fixture(t, "versions", &versions)
		v, err := selectARAMKitVersion(versions)
		if err != nil {
			t.Fatal(err)
		}
		p := newR325ChampSelectInsightProvider(t, nil)
		baseTransport := p.client.Transport
		funStatsPath := "/" + v.DataPath + "/stats/all/fun-stats.json"
		p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == funStatsPath {
				return &http.Response{StatusCode: 500, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("err"))}, nil
			}
			return baseTransport.RoundTrip(req)
		})}
		application := &app{champions: p}

		rec := httptest.NewRecorder()
		application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=145,86,22,117,51&self=22&bench=804", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected graceful degradation 200 without fun-stats, got %d body=%s", rec.Code, rec.Body.String())
		}
		var payload MayhemChampSelectInsight
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Team == nil || payload.Team.Duo != nil {
			t.Fatalf("unexpected degraded team result: %+v", payload.Team)
		}
		if len(payload.Swaps) != 1 || payload.Swaps[0].ChampionID != 804 || payload.Swaps[0].Team.Duo != nil {
			t.Fatalf("unexpected degraded swap result: %+v", payload.Swaps)
		}
	})
}

func TestR325MayhemChampSelectInsightUnknownSelfReturnsEmptySwapsAndZeroRank(t *testing.T) {
	t.Run("self缺失排行数据时swaps返回空数组不按50%基准推断", func(t *testing.T) {
		p := newR325ChampSelectInsightProvider(t, nil)
		application := &app{champions: p}

		rec := httptest.NewRecorder()
		// 99999 无排行数据，bench 中的 157(58.9%) 与 4(56.8%) 均大于 50%，但严禁把 99999 当 50% 推断出 swaps。
		application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight?team=99999,86&self=99999&bench=157,4", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"swaps":[]`) {
			t.Fatalf("unknown self must return empty swaps array, got body=%s", rec.Body.String())
		}
		var payload MayhemChampSelectInsight
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Swaps) != 0 {
			t.Fatalf("expected 0 swaps when self lacks ranking data, got %+v", payload.Swaps)
		}
		if _, exists := payload.Champions["99999"]; exists {
			t.Fatal("unknown self 99999 must not appear in champions")
		}
		if payload.Champions["157"].Rank != 1 || payload.Champions["4"].Rank != 2 || payload.Champions["86"].Rank != 164 {
			t.Fatalf("unexpected known champions alongside unknown self: %+v", payload.Champions)
		}
	})

	t.Run("纯函数验证winRates缺失self与无排名数据归一化为0", func(t *testing.T) {
		rows := map[int]championRankingRow{
			101: {ChampionID: 101, Grade: "B", WinRate: 51.0, Play: 1000, Rank: 0},
			102: {ChampionID: 102, Grade: "C", WinRate: 48.0, Play: 1000, Rank: -3},
			157: {ChampionID: 157, Grade: "S", WinRate: 58.9, Play: 5000, Rank: 1},
		}
		// 故意让 winRates 缺失 self(101) 以模拟边界输入。
		winRates := map[int]float64{
			102: 0.48,
			157: 0.589,
		}
		insight := buildMayhemChampSelectInsight("26.23", []int{101, 102}, 101, []int{157}, rows, winRates, nil, nil)
		if len(insight.Swaps) != 0 {
			t.Fatalf("expected empty swaps when winRates[self] is absent, got %+v", insight.Swaps)
		}
		if insight.Champions["101"].Rank != 0 || insight.Champions["102"].Rank != 0 || insight.Champions["157"].Rank != 1 {
			t.Fatalf("unexpected rank normalization: %+v", insight.Champions)
		}
		raw, err := json.Marshal(insight)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"rank":0`) {
			t.Fatalf("expected explicit rank:0 in JSON for missing rank data, got %s", raw)
		}
	})
}

func TestR325MayhemChampSelectInsightTeamDegradesToNull(t *testing.T) {
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{champions: p}

	cases := []struct {
		name          string
		query         string
		wantChampions []string
	}{
		{
			name:          "self为0即使我方5人满编也返回team=null",
			query:         "?team=145,86,22,117,51&self=0&bench=157,4",
			wantChampions: []string{"145", "86", "22", "117", "51", "157", "4"},
		},
		{
			name:          "我方4人缺席1人返回team=null",
			query:         "?team=145,86,22,117&self=145&bench=157",
			wantChampions: []string{"145", "86", "22", "117", "157"},
		},
		{
			name:          "我方仅1人缺席4人返回team=null",
			query:         "?team=145&self=145&bench=157",
			wantChampions: []string{"145", "157"},
		},
		{
			name:          "含重复成员去重后不足5人返回team=null",
			query:         "?team=145,145,86,22,117&self=145&bench=157",
			wantChampions: []string{"145", "86", "22", "117", "157"},
		},
		{
			name:          "我方5人含无排行数据队友返回team=null",
			query:         "?team=145,86,22,117,99999&self=145&bench=157",
			wantChampions: []string{"145", "86", "22", "117", "157"},
		},
		{
			name:          "我方5人含无排行数据self返回team=null",
			query:         "?team=145,86,22,117,99999&self=99999&bench=157",
			wantChampions: []string{"145", "86", "22", "117", "157"},
		},
		{
			name:          "self不在我方阵容中返回team=null",
			query:         "?team=145,86,22,117,51&self=157&bench=4",
			wantChampions: []string{"145", "86", "22", "117", "51", "157", "4"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight"+tc.query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			var raw map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			teamVal, hasTeamKey := raw["team"]
			if !hasTeamKey || teamVal != nil {
				t.Fatalf("expected explicit JSON \"team\":null, got hasKey=%v val=%#v body=%s", hasTeamKey, teamVal, body)
			}
			var payload MayhemChampSelectInsight
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Team != nil {
				t.Fatalf("expected payload.Team == nil, got %+v", payload.Team)
			}
			if len(payload.Swaps) != 0 || !strings.Contains(body, `"swaps":[]`) {
				t.Fatalf("degraded team must return empty swaps array, got %s", body)
			}
			for _, id := range tc.wantChampions {
				if _, ok := payload.Champions[id]; !ok {
					t.Fatalf("expected known champion %s to remain populated, got %+v", id, payload.Champions)
				}
			}
			if _, exists := payload.Champions["99999"]; exists {
				t.Fatal("unknown champion 99999 must not appear in champions")
			}
		})
	}
}

func TestR325MayhemChampSelectInsightRouteAndAuthEndToEnd(t *testing.T) {
	// 通过 main.go 真实路由构建函数 newLocalUIMux 与 localUIHandler 中间件链启动回环 HTTP 服务做端到端测试。
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{
		champions: p,
		token:     "r325-e2e-token",
	}
	listener, err := listenLocalUI("127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	mux := application.newLocalUIMux(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
	})
	srv := &http.Server{Handler: application.localUIHandler(listener, mux)}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Close()

	baseURL := "http://" + listener.Addr().String()
	endpoint := baseURL + "/api/mayhem/champ-select-insight?team=145,86,22,117,51&self=145&bench=157"
	httpClient := &http.Client{}

	t.Run("未鉴权请求被拒绝返回401", func(t *testing.T) {
		resp, err := httpClient.Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status=%d want 401", resp.StatusCode)
		}
	})

	t.Run("错误token被拒绝返回401", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Local-Token", "wrong-token")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong token status=%d want 401", resp.StatusCode)
		}
	})

	t.Run("携带合法X-Local-Token返回200并含team与rank与swaps", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Local-Token", application.token)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("authorized header status=%d want 200 body=%s", resp.StatusCode, body)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control=%q want no-store", got)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options=%q want nosniff", got)
		}
		var payload MayhemChampSelectInsight
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Patch != "26.23" || payload.Champions["157"].Rank != 1 || payload.Champions["145"].Rank != 103 {
			t.Fatalf("unexpected e2e insight payload: %+v", payload)
		}
		if payload.Team == nil || payload.Team.Tier == "" {
			t.Fatalf("expected non-nil team strength for 5-member team, got %+v", payload.Team)
		}
		if len(payload.Swaps) != 1 || payload.Swaps[0].ChampionID != 157 {
			t.Fatalf("unexpected e2e swaps: %+v", payload.Swaps)
		}
	})

	t.Run("携带合法会话Cookie返回200", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "lol_loot_token", Value: application.token})
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("authorized cookie status=%d want 200 body=%s", resp.StatusCode, body)
		}
	})

	t.Run("非GET方法被ServeMux拒绝返回405", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Local-Token", application.token)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST status=%d want 405", resp.StatusCode)
		}
	})
}
