package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func r326FixtureApp(t *testing.T, transport http.RoundTripper) *app {
	t.Helper()
	riot := specialistTestProvider(transport)
	champions := riot.champions
	champions.cache = newChampionDataCache(nil)
	champions.patch = "16.17.1"
	champions.championIDs["ryze"] = 13
	champions.championMeta[13] = championMetadata{ID: 13, Key: "Ryze", Slug: "ryze", NameZH: "瑞兹"}
	return &app{champions: champions, riot: riot}
}

func r326Delay(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestR326RecommendationAndSpecialistColdStart(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	structured, err := os.ReadFile("testdata/r326/ryze-ranked.json")
	if err != nil {
		t.Fatal(err)
	}
	leaderboard := specialistLeaderboardBody(championTopPlayer{Name: "Fixture", Tagline: "KR1", Tier: "MASTER", Games: "84"})
	qqLanes := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：2.1_54.0_0.31_T1_2_87#MID：0.5_50.0_0.3_T4_21_13"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"3157_1_25.89_61.58","fifth_details":"3089_1_26.7_65.45","sixth_details":"3135_1_31.43_63.64"}`)
	var mu sync.Mutex
	requests := map[string]int{}
	startedAt := map[string]time.Time{}
	var inFlight, maxInFlight atomic.Int64
	rankStarted := make(chan struct{})
	rankRelease := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(rankRelease) })
	app := r326FixtureApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		key := path
		var delay time.Duration
		status, body := http.StatusOK, ""
		switch {
		case req.URL.Host == qq101Host:
			switch path {
			case qq101VersionPath:
				delay, body = 160*time.Millisecond, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`
			case qq101RiftPath + "_newlane":
				delay, body = 250*time.Millisecond, string(qqLanes)
			case qq101RiftPath + "_build":
				key += "?" + req.URL.RawQuery
				delay, body = 535*time.Millisecond, string(qqBuild)
			default:
				status, body = http.StatusNotFound, `{}`
			}
		case req.URL.Host == opggChampionHost:
			switch {
			case strings.HasSuffix(path, "/versions"):
				delay, body = 405*time.Millisecond, `{"data":["16.17"]}`
			case strings.HasSuffix(path, "/MID"):
				delay, body = 995*time.Millisecond, string(structured)
			default:
				delay, body = 620*time.Millisecond, string(structured)
			}
		case req.URL.Host == dataDragonHost:
			delay, body = 1300*time.Millisecond, `[]`
		case strings.Contains(path, "/build/"):
			delay, body = 2210*time.Millisecond, `1:["$","div",null,{"children":"no depth rows"}]`
		case strings.Contains(path, "/counters/"):
			delay, status, body = 1980*time.Millisecond, http.StatusBadGateway, `{}`
		case strings.Contains(path, "/leaderboards/"):
			if lane := req.URL.Query().Get("position"); lane != "" {
				key += "?" + lane
				delay = 1840 * time.Millisecond
			} else {
				delay = 930 * time.Millisecond
			}
			body = leaderboard
		case strings.Contains(path, "/accounts/by-riot-id/"):
			delay, body = 2560*time.Millisecond, `{"puuid":"fixture-puuid"}`
		case strings.HasSuffix(path, "/ids"):
			delay, body = 400*time.Millisecond, `["KR_1","KR_2","KR_3","KR_4"]`
		case strings.HasPrefix(path, "/lol/match/v5/matches/"):
			id := strings.TrimPrefix(path, "/lol/match/v5/matches/")
			body = specialistMatchBodyAtPosition(id, "fixture-puuid", 13, "complete", "TOP", true, false)
			body = strings.Replace(body, `"gameCreation":1720000000000`, `"gameCreation":172000000000`+strings.TrimPrefix(id, "KR_"), 1)
			delay = 550 * time.Millisecond
			if id == "KR_2" {
				delay = time.Second
			}
		default:
			status, body = http.StatusNotFound, `{}`
		}
		current := inFlight.Add(1)
		for {
			peak := maxInFlight.Load()
			if current <= peak || maxInFlight.CompareAndSwap(peak, current) {
				break
			}
		}
		defer inFlight.Add(-1)
		mu.Lock()
		requests[key]++
		startedAt[key] = time.Now()
		mu.Unlock()
		if err := r326Delay(req.Context(), delay); err != nil {
			return nil, err
		}
		return specialistTestResponse(req, status, body)
	}))
	app.riot.opponentRankScore = func(ctx context.Context, _ string) rankScoreEntry {
		close(rankStarted)
		select {
		case <-rankRelease:
			return rankScoreEntry{tier: "DIAMOND", division: "II", known: true}
		case <-ctx.Done():
			return rankScoreEntry{}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type handlerResult struct {
		code int
		body []byte
		time time.Duration
	}
	run := func(path string, handler http.HandlerFunc) handlerResult {
		start := time.Now()
		response := httptest.NewRecorder()
		handler(response, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
		return handlerResult{response.Code, response.Body.Bytes(), time.Since(start)}
	}
	results := make(chan handlerResult, 1)
	legacy := "/api/gameplay/specialist-runes?championId=13&position="
	go func() {
		results <- run(legacy+"other&progressive=1&resolvePosition=1&gameMode=PRACTICETOOL&smite=1", app.handleGameplaySpecialistRunes)
	}()
	rec := run("/api/gameplay/recommendations?championId=13&position=other&queueId=3140&gameMode=PRACTICETOOL&mapId=11&spell1Id=11", app.handleGameplayRecommendations)
	var recommendation gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.body, &recommendation); err != nil || rec.code != http.StatusOK {
		t.Fatalf("recommendation status %d: %s, %v", rec.code, rec.body, err)
	}
	// 理论并行耗时约 3.52s（串行约 9-10s）；墙钟上限留出 >=1.5s 抖动余量，并结合下文并发峰值与时间戳重叠证明并行。
	if rec.time > 5500*time.Millisecond || recommendation.Position != "top" || len(recommendation.Recommendations.Build.FourthOptions) != 1 || !recommendation.Recommendations.HasTopPlayers {
		t.Fatalf("recommendation took %v, response=%+v", rec.time, recommendation)
	}
	first := <-results
	var partial struct {
		Runes    []gameplayRecommendationRune
		Position string
		Pending  bool
	}
	// 理论并行耗时约 5.76s（串行约 9.9s）；墙钟上限留出 >=1.5s 抖动余量，避免 -race / CI 偶发抖动误报。
	if err := json.Unmarshal(first.body, &partial); err != nil || first.code != http.StatusOK || first.time > 7500*time.Millisecond ||
		!partial.Pending || partial.Position != "top" || len(partial.Runes) != 1 || partial.Runes[0].OpponentTier != "" {
		t.Fatalf("first runes took %v, status=%d body=%s err=%v", first.time, first.code, first.body, err)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent upstream requests, maxInFlight=%d", maxInFlight.Load())
	}
	t.Logf("recommendation=%v specialist_first=%v", rec.time, first.time)
	select {
	case <-rankStarted:
	case <-ctx.Done():
		t.Fatal("rank enrichment did not start")
	}
	release.Do(func() { close(rankRelease) })
	complete := run(legacy+"top&progressive=1&complete=1", app.handleGameplaySpecialistRunes)
	var final struct {
		Runes   []gameplayRecommendationRune
		Pending bool
	}
	if err := json.Unmarshal(complete.body, &final); err != nil || complete.code != http.StatusOK ||
		final.Pending || len(final.Runes) != 3 || final.Runes[0].OpponentTier != "DIAMOND" ||
		final.Runes[0].PlayedAt != 1720000000001 || final.Runes[1].PlayedAt != 1720000000002 || final.Runes[2].PlayedAt != 1720000000003 {
		t.Fatalf("final status %d: %s, %v", complete.code, complete.body, err)
	}
	existing := run(legacy+"top", app.handleGameplaySpecialistRunes)
	var original []gameplayRecommendationRune
	if err := json.Unmarshal(existing.body, &original); err != nil || !reflect.DeepEqual(final.Runes, original) ||
		!reflect.DeepEqual(final.Runes[0].SelectedPerkIDs, partial.Runes[0].SelectedPerkIDs) {
		t.Fatalf("partial/final/cached runes disagree, legacy=%d %s, err=%v", existing.code, existing.body, err)
	}
	// A single position probe and a single full recommendation. The specialist
	// reuses position data and its positioned leaderboard's warm-up flight.
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{
		"/api/KR/champions/ranked/13/MID", "/api/KR/champions/ranked/13/TOP",
		"/zh-cn/lol/champions/ryze/build/top", "/zh-cn/lol/champions/ryze/counters/top",
		"/zh-cn/lol/leaderboards/champions/ryze", "/zh-cn/lol/leaderboards/champions/ryze?top",
		"/riot/account/v1/accounts/by-riot-id/Fixture/KR1",
	} {
		if requests[path] != 1 {
			t.Errorf("%s requests=%d", path, requests[path])
		}
	}
	for path := range requests {
		if strings.Contains(path, "/build/mid") || strings.Contains(path, "/counters/mid") {
			t.Errorf("position probe unexpectedly fetched %s", path)
		}
	}
	if !startedAt["/zh-cn/lol/leaderboards/champions/ryze"].Before(startedAt["/api/KR/champions/ranked/13/TOP"].Add(620*time.Millisecond)) ||
		!startedAt["/zh-cn/lol/champions/ryze/counters/top"].Before(startedAt["/zh-cn/lol/champions/ryze/build/top"].Add(2210*time.Millisecond)) {
		t.Errorf("top-player and counter loads did not overlap structured detail: %v", startedAt)
	}
	if !startedAt["/zh-cn/lol/leaderboards/champions/ryze?top"].Before(startedAt["/api/KR/champions/ranked/13/TOP"]) ||
		!startedAt["/riot/account/v1/accounts/by-riot-id/Fixture/KR1"].Before(startedAt["/zh-cn/lol/champions/ryze/counters/top"].Add(championCounterPageWait)) ||
		!startedAt["/lol/match/v5/matches/KR_4"].Before(startedAt["/lol/match/v5/matches/KR_2"].Add(time.Second)) {
		t.Errorf("leaderboard, account or rolling match window started too late: %v", startedAt)
	}
}

func TestR326ItemDepthCircuitSkipsAndRecovers(t *testing.T) {
	var timeShift atomic.Int64
	var calls atomic.Int64
	var mode atomic.Int32 // 0=无 depth_ 冷门无样本页，1=正常深度页，2=含 depth_ 字段的结构漂移页
	const (
		modeNoDepthField = 0
		modeValidDepths  = 1
		modeStructural   = 2
	)
	epoch := time.Unix(1_800_000_000, 0)
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		body := `1:["$","div",null,{"children":"no depth rows"}]`
		switch mode.Load() {
		case modeValidDepths:
			body = string(opggItemDepthFixture())
		case modeStructural:
			body = `1:["$","tr","depth_4_item_0",{"metaType":"item","metaId":3157,"children":"changed layout"}]`
		}
		return specialistTestResponse(req, http.StatusOK, body)
	})}
	load := func(champion, lane string) (map[int][]championMetricRow, error) {
		rows, _, err := provider.loadOPGGDepthRows(t.Context(), champion, lane, "emerald_plus", "16.17", epoch)
		return rows, err
	}

	// 1. 超过 3 个不同冷门英雄（及同英雄多分路）均不含 "depth_" 字段，完全不计入熔断，后续热门英雄照常请求。
	coldCases := []struct{ champion, lane string }{
		{"ryze", "adc"}, {"ryze", "support"}, {"ahri", "top"}, {"garen", "mid"}, {"lux", "jungle"}, {"yasuo", "support"},
	}
	for _, tc := range coldCases {
		if _, err := load(tc.champion, tc.lane); !isOPGGDepthParseError(err) {
			t.Fatalf("cold champion %s/%s err=%v", tc.champion, tc.lane, err)
		}
	}
	if calls.Load() != int64(len(coldCases)) || provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatalf("cold champions without depth_ unexpectedly opened circuit: calls=%d", calls.Load())
	}
	// 直接传 structural=false 也不计入熔断。
	for i := 0; i < opggItemDepthBreakerMinConsec+2; i++ {
		if provider.recordOPGGItemDepthParseZero("emerald_plus", "16.17", false) {
			t.Fatalf("structural=false must never open circuit on call %d", i+1)
		}
	}
	mode.Store(modeValidDepths)
	if rows, err := load("jax", "top"); err != nil || len(rows[4]) == 0 || calls.Load() != int64(len(coldCases))+1 {
		t.Fatalf("popular champion should still request normally: rows=%#v err=%v calls=%d", rows, err, calls.Load())
	}

	// 2. 含 "depth_" 的结构漂移：未达 3 次不熔断；网络成功解析清空窗口；超过 10 分钟窗口过期也不累计。
	mode.Store(modeStructural)
	for i := 0; i < opggItemDepthBreakerMinConsec-1; i++ {
		if _, err := load("ryze", "top"); !isOPGGDepthParseError(err) {
			t.Fatalf("structural parse-zero %d err=%v", i+1, err)
		}
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("2 structural parse-zero events should not trip circuit")
	}
	// 网络成功解析出深度行后清空当前失败窗口，避免偶发异常跨请求累积。
	mode.Store(modeValidDepths)
	if rows, err := load("ahri", "mid"); err != nil || len(rows[4]) == 0 {
		t.Fatalf("successful parse should clear window: rows=%#v err=%v", rows, err)
	}
	mode.Store(modeStructural)
	for i := 0; i < opggItemDepthBreakerMinConsec-1; i++ {
		if _, err := load("garen", "top"); !isOPGGDepthParseError(err) {
			t.Fatalf("post-clear structural parse-zero %d err=%v", i+1, err)
		}
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("window was cleared so 2 structural events should not trip circuit")
	}
	// 时间窗过期后旧计数失效，再发生 1 次不触发熔断。
	timeShift.Add(int64(opggItemDepthBreakerWindow + time.Second))
	if _, err := load("lux", "mid"); !isOPGGDepthParseError(err) {
		t.Fatalf("post-window structural parse-zero err=%v", err)
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("expired window should not trip circuit")
	}

	// 3. 10 分钟窗口内累计满 3 次含 "depth_" 结构漂移（lux + yasuo + zed）触发 30 分钟熔断；
	//    熔断期间网络请求全部拦截，且仅在 TTL 到期后恢复。
	if _, err := load("yasuo", "mid"); !isOPGGDepthParseError(err) {
		t.Fatalf("second structural event in window err=%v", err)
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("2 structural events in window should not trip circuit yet")
	}
	if _, err := load("zed", "mid"); !isOPGGDepthParseError(err) {
		t.Fatalf("third structural event in window err=%v", err)
	}
	if !provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("3 structural parse-zero events in window must trip circuit")
	}
	// 清空窗口函数不得提前关闭已经打开的熔断器。
	provider.clearOPGGItemDepthFailureWindow("emerald_plus", "16.17")
	if !provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("clearOPGGItemDepthFailureWindow must not close an already open circuit before TTL")
	}
	beforeOpen := calls.Load()
	if _, err := load("viktor", "mid"); !errors.Is(err, errOPGGItemDepthCircuitOpen) || calls.Load() != beforeOpen {
		t.Fatalf("open circuit must skip network fetch: err=%v calls=%d want=%d", err, calls.Load(), beforeOpen)
	}
	// TTL 到期后自动恢复，网络请求重新放行并写入成功缓存。
	timeShift.Add(int64(opggItemDepthBreakerTTL))
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.17") {
		t.Fatal("circuit should close once TTL expires")
	}
	mode.Store(modeValidDepths)
	recovered, err := load("viktor", "mid")
	if err != nil || len(recovered[4]) == 0 || calls.Load() != beforeOpen+1 {
		t.Fatalf("TTL recovery rows=%#v err=%v calls=%d", recovered, err, calls.Load())
	}
	cached, err := load("viktor", "mid")
	if err != nil || !reflect.DeepEqual(recovered, cached) || calls.Load() != beforeOpen+1 {
		t.Fatalf("success cache changed rows=%#v err=%v calls=%d", cached, err, calls.Load())
	}
}

func TestR326ItemDepthCircuitConcurrentSafe(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = func() time.Time { return epoch }

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				provider.recordOPGGItemDepthParseZero("emerald_plus", "16.17", (worker+i)%3 == 0)
				_ = provider.opggItemDepthCircuitOpen("emerald_plus", "16.17")
				if i%7 == 0 {
					provider.clearOPGGItemDepthFailureWindow("emerald_plus", "16.17")
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestR326SpecialistRunesHandlerPositionSourceUnavailable(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	var riotCalls atomic.Int64
	app := r326FixtureApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "riotgames.com") {
			riotCalls.Add(1)
		}
		return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
	}))
	var diagMu sync.Mutex
	var diagEvents []map[string]any
	app.champions.diag = func(event map[string]any) {
		diagMu.Lock()
		diagEvents = append(diagEvents, event)
		diagMu.Unlock()
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=13&position=other&progressive=1&resolvePosition=1&tier=emerald_plus&gameMode=PRACTICETOOL", nil)
	app.handleGameplaySpecialistRunes(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Reason   string                       `json:"reason"`
		Position string                       `json:"position"`
		Runes    []gameplayRecommendationRune `json:"runes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response %s: %v", rec.Body.String(), err)
	}
	if payload.Reason != "position-source-unavailable" || payload.Position != "" || len(payload.Runes) != 0 {
		t.Fatalf("unexpected response payload: %+v raw=%s", payload, rec.Body.String())
	}
	if riotCalls.Load() != 0 {
		t.Fatalf("position source unavailable must not invoke Riot API, calls=%d", riotCalls.Load())
	}
	diagMu.Lock()
	defer diagMu.Unlock()
	matchedDiag := false
	for _, ev := range diagEvents {
		if ev["event"] == "specialist_runes_handler" && ev["outcome"] == "failed" && ev["reason"] == "position-source-unavailable" {
			matchedDiag = true
			break
		}
	}
	if !matchedDiag {
		t.Fatalf("expected specialist_runes_handler failed/position-source-unavailable diagnostic, got=%v", diagEvents)
	}
}

func TestR326KnownPositionRecommendationSkipsPositionProbe(t *testing.T) {
	structured, err := os.ReadFile("testdata/r326/ryze-ranked.json")
	if err != nil {
		t.Fatal(err)
	}
	leaderboard := specialistLeaderboardBody(championTopPlayer{Name: "Fixture", Tagline: "KR1", Tier: "MASTER", Games: "84"})
	qqLanes := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：2.1_54.0_0.31_T1_2_87#MID：0.5_50.0_0.3_T4_21_13"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"3157_1_25.89_61.58"}`)

	var mu sync.Mutex
	requests := map[string]int{}
	startedAt := map[string]time.Time{}
	finishedAt := map[string]time.Time{}
	app := r326FixtureApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		var delay time.Duration
		status, body := http.StatusOK, ""
		switch {
		case req.URL.Host == qq101Host:
			switch path {
			case qq101VersionPath:
				delay, body = 40*time.Millisecond, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`
			case qq101RiftPath + "_newlane":
				delay, body = 80*time.Millisecond, string(qqLanes)
			case qq101RiftPath + "_build":
				delay, body = 80*time.Millisecond, string(qqBuild)
			default:
				status, body = http.StatusNotFound, `{}`
			}
		case req.URL.Host == opggChampionHost:
			switch {
			case strings.HasSuffix(path, "/versions"):
				delay, body = 30*time.Millisecond, `{"data":["16.17"]}`
			default:
				delay, body = 350*time.Millisecond, string(structured)
			}
		case req.URL.Host == dataDragonHost:
			delay, body = 40*time.Millisecond, `[]`
		case strings.Contains(path, "/build/"):
			delay, body = 40*time.Millisecond, string(opggItemDepthFixture())
		case strings.Contains(path, "/counters/"):
			delay, status, body = 40*time.Millisecond, http.StatusBadGateway, `{}`
		case strings.Contains(path, "/leaderboards/"):
			delay, body = 80*time.Millisecond, leaderboard
		default:
			status, body = http.StatusNotFound, `{}`
		}
		mu.Lock()
		requests[path]++
		if startedAt[path].IsZero() {
			startedAt[path] = time.Now()
		}
		mu.Unlock()
		if err := r326Delay(req.Context(), delay); err != nil {
			return nil, err
		}
		mu.Lock()
		finishedAt[path] = time.Now()
		mu.Unlock()
		return specialistTestResponse(req, status, body)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil)
	app.handleGameplayRecommendations(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("known position recommendation status %d: %s", rec.Code, rec.Body.String())
	}
	var payload gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Position != "top" || payload.Recommendations.PositionSource != "requested" {
		t.Fatalf("position=%q source=%q", payload.Position, payload.Recommendations.PositionSource)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests["/api/KR/champions/ranked/13/MID"] != 0 {
		t.Fatalf("known position unexpectedly probed MID: %v", requests)
	}
	if requests["/api/KR/champions/ranked/13/TOP"] != 1 {
		t.Fatalf("TOP structured requests=%d, want 1", requests["/api/KR/champions/ranked/13/TOP"])
	}
	topDone := finishedAt["/api/KR/champions/ranked/13/TOP"]
	if !startedAt["/zh-cn/lol/leaderboards/champions/ryze"].Before(topDone) {
		t.Fatalf("topPlayers started after TOP structured finished, loadRecommendationPositions still blocked loadDetail")
	}
	if !startedAt[qq101RiftPath+"_build"].Before(topDone) {
		t.Fatalf("qq101 build started after TOP structured finished, loadRecommendationPositions still blocked loadDetail")
	}
}

func TestR326SpecialistClientSkipReasonsWhitelisted(t *testing.T) {
	// 扫描前端实际调用 recordSpecialistRuneClientSkip(...) 的所有 reason 字面量，确保全部在后端白名单中。
	callPattern := regexp.MustCompile(`recordSpecialistRuneClientSkip\(([^,]+),`)
	literalPattern := regexp.MustCompile(`"([a-z0-9-]+)"`)
	found := map[string]bool{}
	for _, rel := range []string{"web/gameplay.js", "web/live-specialist-runes.js"} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		for _, match := range callPattern.FindAllStringSubmatch(string(raw), -1) {
			expr := match[1]
			if _, branches, ok := strings.Cut(expr, "?"); ok {
				expr = branches
			}
			for _, lit := range literalPattern.FindAllStringSubmatch(expr, -1) {
				found[lit[1]] = true
			}
		}
	}
	for _, required := range []string{"module-load-failed", "enrichment-failed"} {
		if !found[required] {
			t.Fatalf("expected frontend skip reason %q not found in scan: %v", required, found)
		}
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	for reason := range found {
		if !specialistRuneClientReasons[reason] {
			t.Errorf("frontend skip reason %q missing from specialistRuneClientReasons", reason)
		}
		rec := httptest.NewRecorder()
		body := `{"event":"specialist_runes_client_skip","reason":"` + reason + `","championId":13,"queueId":420,"position":"top"}`
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Errorf("specialist_runes_client_skip reason=%q status=%d body=%s", reason, rec.Code, rec.Body.String())
		}
	}
}

func TestR326Account404NeverFallsBackToRelay(t *testing.T) {
	_, provider, _ := r266Embedded(t)
	var requests atomic.Int64
	provider.champions.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if req.URL.Host != provider.accountHost() {
			t.Errorf("404 re-routed account lookup to %s", req.URL.Host)
		}
		return specialistTestResponse(req, http.StatusNotFound, `{"status":{"status_code":404}}`)
	})}
	for i := 0; i < 2; i++ {
		if _, err := provider.accountByRiotID(t.Context(), "Fixture", "KR1"); !errors.Is(err, errRiotNotFound) {
			t.Fatalf("request %d error=%v", i, err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("account requests=%d", requests.Load())
	}
}
