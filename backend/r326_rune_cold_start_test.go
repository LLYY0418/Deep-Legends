package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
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
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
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
	if rec.time > 4*time.Second || recommendation.Position != "top" || len(recommendation.Recommendations.Build.FourthOptions) != 1 || !recommendation.Recommendations.HasTopPlayers {
		t.Fatalf("recommendation took %v, response=%+v", rec.time, recommendation)
	}
	first := <-results
	var partial struct {
		Runes    []gameplayRecommendationRune
		Position string
		Pending  bool
	}
	if err := json.Unmarshal(first.body, &partial); err != nil || first.code != http.StatusOK || first.time > 6*time.Second ||
		!partial.Pending || partial.Position != "top" || len(partial.Runes) != 1 || partial.Runes[0].OpponentTier != "" {
		t.Fatalf("first runes took %v, status=%d body=%s err=%v", first.time, first.code, first.body, err)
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
	epoch := time.Unix(1_800_000_000, 0)
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `1:["$","div",null,{"children":"no depth rows"}]`
		if calls.Add(1) > 1 {
			body = string(opggItemDepthFixture())
		}
		return specialistTestResponse(req, http.StatusOK, body)
	})}
	load := func(champion, lane string) (map[int][]championMetricRow, error) {
		rows, _, err := provider.loadOPGGDepthRows(t.Context(), champion, lane, "emerald_plus", "16.17", epoch)
		return rows, err
	}
	if _, err := load("ryze", "top"); !isOPGGDepthParseError(err) {
		t.Fatalf("first error = %v", err)
	}
	if _, err := load("jax", "top"); !errors.Is(err, errOPGGItemDepthCircuitOpen) || calls.Load() != 1 {
		t.Fatalf("open circuit err=%v, calls=%d", err, calls.Load())
	}
	timeShift.Store(int64(opggItemDepthBreakerTTL))
	rows, err := load("ryze", "top")
	if err != nil || len(rows[4]) == 0 || calls.Load() != 2 {
		t.Fatalf("recovery rows=%#v err=%v calls=%d", rows, err, calls.Load())
	}
	cached, err := load("ryze", "top")
	if err != nil || !reflect.DeepEqual(rows, cached) || calls.Load() != 2 {
		t.Fatalf("success cache changed rows=%#v err=%v calls=%d", cached, err, calls.Load())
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
