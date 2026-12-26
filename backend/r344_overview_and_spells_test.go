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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var r344ForbiddenMatchesOnlyKeys = []string{
	"player",
	"ranks",
	"masteries",
	"recentRanked",
	"overall",
	"championStats",
	"positions",
	"ability",
	"rankedQueues",
	"activityHours",
	"recentPlayers",
	"historicalRanks",
	"rankMilestones",
}

func r344AssertNoForbiddenMatchesOnlyKeys(t *testing.T, payload map[string]any, raw string) {
	t.Helper()
	for _, key := range r344ForbiddenMatchesOnlyKeys {
		if _, exists := payload[key]; exists {
			t.Fatalf("matches-only payload must not contain key %q, body=%s", key, raw)
		}
	}
}

func r344MakeSGPGameJSON(targetPUUID string, gameID int64, win bool) map[string]any {
	participants := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		puuid := fmt.Sprintf("r344sgp%041d", i+1)
		if i == 0 {
			puuid = targetPUUID
		}
		teamID := int64(100)
		if i >= 5 {
			teamID = 200
		}
		pWin := win
		if teamID == 200 {
			pWin = !win
		}
		participants = append(participants, map[string]any{
			"participantId": i + 1,
			"teamId":        teamID,
			"puuid":         puuid,
			"championId":    13 + i,
			"win":           pWin,
			"kills":         7,
			"deaths":        2,
			"assists":       8,
		})
	}
	return map[string]any{
		"gameId":       gameID,
		"queueId":      420,
		"gameMode":     "CLASSIC",
		"mapId":        11,
		"gameCreation": time.Now().Add(-time.Duration(2000-gameID) * time.Minute).UnixMilli(),
		"gameDuration": 1800,
		"participants": participants,
	}
}

func r344MakeRiotMatch(puuid, matchID string, gameID int64, win bool) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"matchId": matchID, "participants": []string{puuid}},
		"info": map[string]any{
			"gameId":       gameID,
			"queueId":      420,
			"gameMode":     "CLASSIC",
			"mapId":        11,
			"gameCreation": time.Now().Add(-time.Duration(3000-gameID) * time.Minute).UnixMilli(),
			"gameDuration": 1800,
			"participants": []map[string]any{{
				"puuid":          puuid,
				"riotIdGameName": "KRPlayer",
				"riotIdTagline":  "KR1",
				"teamId":         100,
				"championId":     103,
				"win":            win,
				"kills":          9,
				"deaths":         1,
				"assists":        5,
			}},
		},
	}
}

func r344GameIDsFromMatches(t *testing.T, rawMatches any) []int64 {
	t.Helper()
	items, ok := rawMatches.([]any)
	if !ok {
		t.Fatalf("matches is not []any: %#v", rawMatches)
	}
	out := make([]int64, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("match item is not object: %#v", item)
		}
		gid, ok := m["gameId"].(float64)
		if !ok {
			t.Fatalf("match gameId missing: %#v", m)
		}
		out = append(out, int64(gid))
	}
	return out
}

func r344BuildSGPFixture(t *testing.T, initialIDs []int64, failOnCountGT5 *atomic.Bool) (*app, *sgpProvider, string, string, *sync.Mutex, *[]int64, *[]int) {
	t.Helper()
	otherPUUID := strings.Repeat("d", 48)
	selfPUUID := strings.Repeat("c", 48)
	var mu sync.Mutex
	upstreamGames := append([]int64(nil), initialIDs...)
	var requestedCounts []int

	sgpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/match-history-query/"):
			start, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			tag := r.URL.Query().Get("tag")
			if tag == "" {
				requestedCounts = append(requestedCounts, count)
			}
			if failOnCountGT5 != nil && failOnCountGT5.Load() && count > 5 {
				http.Error(w, "sgp backfill error", http.StatusInternalServerError)
				return
			}
			ids := append([]int64(nil), upstreamGames...)
			end := start + count
			if end > len(ids) {
				end = len(ids)
			}
			if start > len(ids) {
				start = len(ids)
			}
			games := make([]map[string]any, 0, end-start)
			for _, id := range ids[start:end] {
				games = append(games, map[string]any{"json": r344MakeSGPGameJSON(otherPUUID, id, id%2 == 0)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"games": games})
		case strings.Contains(r.URL.Path, "/summoner-ledge/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"puuid": otherPUUID, "name": "国服测试玩家", "profileIconId": 1, "level": 120, "privacy": "PUBLIC",
			}})
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"queues": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sgpServer.Close)

	lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-game-queues/v1/queues":
			_, _ = w.Write([]byte(`[{"id":420,"name":"单双排","shortName":"单双排"}]`))
		case strings.Contains(r.URL.Path, "/champion-mastery"):
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/lol-match-history/v1/products/lol/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"games": map[string]any{
					"games": []map[string]any{{
						"gameId":       1020,
						"queueId":      420,
						"gameMode":     "CLASSIC",
						"mapId":        11,
						"gameCreation": time.Now().Add(-10 * time.Minute).UnixMilli(),
						"gameDuration": 1800,
						"participants": []map[string]any{{
							"participantId": 1,
							"teamId":        100,
							"championId":    13,
							"stats":         map[string]any{"win": true, "kills": 5, "deaths": 1, "assists": 6},
						}},
						"participantIdentities": []map[string]any{{
							"participantId": 1,
							"player":        map[string]any{"puuid": otherPUUID, "gameName": "国服测试玩家", "tagLine": "2222"},
						}},
					}},
				},
			})
		case strings.Contains(r.URL.Path, "/lol-match-history/v1/games/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gameId":       1020,
				"queueId":      420,
				"gameMode":     "CLASSIC",
				"mapId":        11,
				"gameCreation": time.Now().Add(-10 * time.Minute).UnixMilli(),
				"gameDuration": 1800,
				"participants": []map[string]any{{
					"participantId": 1,
					"teamId":        100,
					"championId":    13,
					"stats":         map[string]any{"win": true, "kills": 5, "deaths": 1, "assists": 6},
				}},
				"participantIdentities": []map[string]any{{
					"participantId": 1,
					"player":        map[string]any{"puuid": otherPUUID, "gameName": "国服测试玩家", "tagLine": "2222"},
				}},
			})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(lcuServer.Close)

	client := &LCUClient{baseURL: lcuServer.URL, token: "fixture", http: lcuServer.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
	provider := newSGPProvider()
	provider.http = sgpServer.Client()
	provider.serverBases["HN1"] = sgpServer.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent-token", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess-token", time.Now(), client

	a := r175App(t)
	a.connected = true
	a.lcu = client
	a.summoner = Summoner{PUUID: selfPUUID, GameName: "本人", TagLine: "1111"}
	a.sgp = provider
	a.overviewQueries = newOverviewQueryCache()
	waitGameplaySeasonJobsBeforeCleanup(t, a)

	publicRef := a.registerGameplayReferenceDetails(gameplayReference{PlayerRef: otherPUUID, GameName: "国服测试玩家", TagLine: "2222", ServerID: "HN1"})
	return a, provider, otherPUUID, publicRef, &mu, &upstreamGames, &requestedCounts
}

func r344BuildRiotFixture(t *testing.T, initialIDs []string, failIDsCountGT5 *atomic.Bool) (*app, string, string, *sync.Mutex, *[]string, *map[string]int, *int, *[]int) {
	t.Helper()
	puuid := strings.Repeat("r", 48)
	var mu sync.Mutex
	matchIDs := append([]string(nil), initialIDs...)
	detailCalls := map[string]int{}
	idsCalls := 0
	var idsCounts []int

	transport := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		var body []byte
		switch {
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/by-puuid/"):
			idsCalls++
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			idsCounts = append(idsCounts, count)
			if failIDsCountGT5 != nil && failIDsCountGT5.Load() && count > 5 {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":{"message":"internal error","status_code":500}}`)),
					Request:    r,
				}, nil
			}
			out := append([]string(nil), matchIDs...)
			if start > len(out) {
				start = len(out)
			}
			end := start + count
			if count <= 0 || end > len(out) {
				end = len(out)
			}
			body, _ = json.Marshal(out[start:end])
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/KR_"):
			id := filepath.Base(r.URL.Path)
			detailCalls[id]++
			num, _ := strconv.ParseInt(strings.TrimPrefix(id, "KR_"), 10, 64)
			body, _ = json.Marshal(r344MakeRiotMatch(puuid, id, num, num%2 == 0))
		case strings.Contains(r.URL.Path, "/riot/account/v1/accounts/by-riot-id/"):
			body = []byte(`{"puuid":"` + puuid + `","gameName":"KRPlayer","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/lol/summoner/v4/summoners/by-puuid/"):
			body = []byte(`{"puuid":"` + puuid + `","profileIconId":1,"summonerLevel":100}`)
		case strings.Contains(r.URL.Path, "/lol/league/v4/entries/by-puuid/"):
			body = []byte(`[]`)
		case strings.Contains(r.URL.Path, "/lol/champion-mastery/v4/"):
			body = []byte(`[]`)
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    r,
		}, nil
	})

	t.Setenv("RIOT_API_KEY", "RGAPI-test-r344")
	a := r175App(t)
	a.overviewQueries = newOverviewQueryCache()
	champions := newChampionProvider()
	champions.clientMu.Lock()
	champions.client = &http.Client{Transport: transport}
	champions.clientMu.Unlock()
	a.champions = champions
	a.riot = newRiotProvider(champions)

	publicRef := a.registerGameplayReferenceDetails(gameplayReference{
		PlayerRef: puuid, GameName: "KRPlayer", TagLine: "KR1", Region: "kr",
	})
	return a, puuid, publicRef, &mu, &matchIDs, &detailCalls, &idsCalls, &idsCounts
}

// TestR344P1HistoryHeadScopeDistinguishesFullAndMatchesOnly 验证 P1：
// 外服有新局返回完整概览(headScope=full 且名字与统计非空/非0)，外服无新局、国服 unchanged 与国服兜底返回 matches-only 且不输出任何玩家与统计零值字段。
func TestR344P1HistoryHeadScopeDistinguishesFullAndMatchesOnly(t *testing.T) {
	t.Run("riot new match returns full headScope with recomputed stats and player", func(t *testing.T) {
		a, _, publicRef, mu, matchIDs, detailCalls, _, _ := r344BuildRiotFixture(t, []string{"KR_2002", "KR_2001"}, nil)

		recInit := httptest.NewRecorder()
		a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))))
		if recInit.Code != http.StatusOK {
			t.Fatalf("initial riot overview status=%d body=%s", recInit.Code, recInit.Body.String())
		}

		// 上游新增 1 局 KR_2003。
		mu.Lock()
		*matchIDs = []string{"KR_2003", "KR_2002", "KR_2001"}
		*detailCalls = map[string]int{}
		mu.Unlock()

		recHead := httptest.NewRecorder()
		a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
		if recHead.Code != http.StatusOK {
			t.Fatalf("riot history-head status=%d body=%s", recHead.Code, recHead.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(recHead.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp["headScope"] != "full" {
			t.Fatalf("headScope = %#v, want \"full\"; body=%s", resp["headScope"], recHead.Body.String())
		}
		if resp["checkedLatest"] != true || resp["unchanged"] == true || resp["newMatchesCount"] != float64(1) {
			t.Fatalf("metadata mismatch: checkedLatest=%v unchanged=%v newMatchesCount=%v", resp["checkedLatest"], resp["unchanged"], resp["newMatchesCount"])
		}
		playerObj, _ := resp["player"].(map[string]any)
		if name, _ := playerObj["displayName"].(string); strings.TrimSpace(name) == "" {
			t.Fatalf("player.displayName should not be empty, got %#v", playerObj)
		}
		overallObj, _ := resp["overall"].(map[string]any)
		if overallObj["games"] != float64(3) {
			t.Fatalf("overall.games = %#v, want 3", overallObj["games"])
		}
		recentRankedObj, _ := resp["recentRanked"].(map[string]any)
		if recentRankedObj["games"] != float64(3) {
			t.Fatalf("recentRanked.games = %#v, want 3", recentRankedObj["games"])
		}
		gids := r344GameIDsFromMatches(t, resp["matches"])
		if len(gids) != 3 || gids[0] != 2003 || gids[1] != 2002 || gids[2] != 2001 {
			t.Fatalf("matches gameIds = %v, want [2003 2002 2001]", gids)
		}
		mu.Lock()
		if (*detailCalls)["KR_2003"] != 1 || (*detailCalls)["KR_2002"] != 0 || (*detailCalls)["KR_2001"] != 0 {
			mu.Unlock()
			t.Fatalf("riot detail calls = %v, want only KR_2003=1", *detailCalls)
		}
		*detailCalls = map[string]int{}
		mu.Unlock()

		// 无新局再次调用 history-head 应返回 matches-only 且不包含任何零值玩家/统计字段，且 0 次详情拉取。
		recSame := httptest.NewRecorder()
		a.handleGameplayHistoryHead(recSame, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
		if recSame.Code != http.StatusOK {
			t.Fatalf("riot unchanged history-head status=%d body=%s", recSame.Code, recSame.Body.String())
		}
		var sameResp map[string]any
		if err := json.Unmarshal(recSame.Body.Bytes(), &sameResp); err != nil {
			t.Fatal(err)
		}
		if sameResp["headScope"] != "matches-only" || sameResp["unchanged"] != true {
			t.Fatalf("unchanged riot headScope=%#v unchanged=%#v, want matches-only / true", sameResp["headScope"], sameResp["unchanged"])
		}
		r344AssertNoForbiddenMatchesOnlyKeys(t, sameResp, recSame.Body.String())
		mu.Lock()
		if len(*detailCalls) != 0 {
			mu.Unlock()
			t.Fatalf("unchanged riot history-head should not fetch details, got %v", *detailCalls)
		}
		mu.Unlock()
	})

	t.Run("sgp unchanged returns matches-only without zero player or stats", func(t *testing.T) {
		initial := make([]int64, 0, 20)
		for id := int64(1020); id >= 1001; id-- {
			initial = append(initial, id)
		}
		a, _, _, publicRef, _, _, _ := r344BuildSGPFixture(t, initial, nil)

		recInit := httptest.NewRecorder()
		a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
		if recInit.Code != http.StatusOK {
			t.Fatalf("sgp initial overview status=%d", recInit.Code)
		}
		if err := r281AwaitSeasonJobs(a, "r344 p1 sgp unchanged", 1); err != nil {
			t.Fatal(err)
		}

		recHead := httptest.NewRecorder()
		a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, publicRef))))
		if recHead.Code != http.StatusOK {
			t.Fatalf("sgp unchanged history-head status=%d body=%s", recHead.Code, recHead.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(recHead.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp["headScope"] != "matches-only" || resp["unchanged"] != true || resp["checkedLatest"] != true {
			t.Fatalf("sgp unchanged headScope=%#v unchanged=%#v checkedLatest=%#v", resp["headScope"], resp["unchanged"], resp["checkedLatest"])
		}
		r344AssertNoForbiddenMatchesOnlyKeys(t, resp, recHead.Body.String())
	})

	t.Run("sgp fallback branch returns matches-only without zero player or stats", func(t *testing.T) {
		a, _, _, publicRef, _, _, _ := r344BuildSGPFixture(t, []int64{1020}, nil)
		// 置空 sgp，强制走 loadGameplayOverviewHeadProbe 末尾兜底分支。
		a.sgp = nil

		recHead := httptest.NewRecorder()
		a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, publicRef))))
		if recHead.Code != http.StatusOK {
			t.Fatalf("sgp fallback history-head status=%d body=%s", recHead.Code, recHead.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(recHead.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp["headScope"] != "matches-only" || resp["checkedLatest"] != true {
			t.Fatalf("sgp fallback headScope=%#v checkedLatest=%#v, body=%s", resp["headScope"], resp["checkedLatest"], recHead.Body.String())
		}
		r344AssertNoForbiddenMatchesOnlyKeys(t, resp, recHead.Body.String())
	})
}

// TestR344P2HistoryHeadOverFiveNewMatchesContinuousAndSafeCache 验证 P2：
// 国服与外服新增 1、5、6、8、25 局时列表连续无断档无重复、统计一致；无新局请求数不增；未接上失败时绝不污染缓存或刷新时间。
func TestR344P2HistoryHeadOverFiveNewMatchesContinuousAndSafeCache(t *testing.T) {
	deltas := []int{1, 5, 6, 8, 25}

	t.Run("sgp", func(t *testing.T) {
		for _, delta := range deltas {
			delta := delta
			t.Run(fmt.Sprintf("new_%d", delta), func(t *testing.T) {
				initial := make([]int64, 0, 20)
				for id := int64(1020); id >= 1001; id-- {
					initial = append(initial, id)
				}
				a, provider, otherPUUID, publicRef, mu, upstreamGames, requestedCounts := r344BuildSGPFixture(t, initial, nil)

				recInit := httptest.NewRecorder()
				a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
					strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
				if recInit.Code != http.StatusOK {
					t.Fatalf("init status=%d", recInit.Code)
				}
				if err := r281AwaitSeasonJobs(a, "r344 p2 sgp", 1); err != nil {
					t.Fatal(err)
				}

				// 回拨 SGP 缓存为 4 分钟前，并清理 2 秒 overviewQueries 快照。
				provider.mu.Lock()
				for k, entry := range provider.historyCache {
					entry.at = time.Now().Add(-4 * time.Minute)
					provider.historyCache[k] = entry
				}
				provider.mu.Unlock()
				a.invalidateOverviewPlayer(otherPUUID)

				// 上游无新局时验证仅 1 次 5 局轻量探针。
				if delta == 1 {
					mu.Lock()
					*requestedCounts = nil
					mu.Unlock()
					recNoChange := httptest.NewRecorder()
					a.handleGameplayHistoryHead(recNoChange, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
						strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, publicRef))))
					if recNoChange.Code != http.StatusOK {
						t.Fatalf("no-change status=%d", recNoChange.Code)
					}
					mu.Lock()
					gotCounts := append([]int(nil), (*requestedCounts)...)
					mu.Unlock()
					if len(gotCounts) != 1 || gotCounts[0] != 5 {
						t.Fatalf("unchanged sgp probe requests = %v, want [5]", gotCounts)
					}
				}

				// 上游新增 delta 局：1020+delta .. 1021。
				mu.Lock()
				additions := make([]int64, 0, delta)
				for id := int64(1020 + delta); id >= 1021; id-- {
					additions = append(additions, id)
				}
				*upstreamGames = append(additions, *upstreamGames...)
				*requestedCounts = nil
				mu.Unlock()

				recHead := httptest.NewRecorder()
				a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
					strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, publicRef))))
				if recHead.Code != http.StatusOK {
					t.Fatalf("sgp delta=%d history-head status=%d body=%s", delta, recHead.Code, recHead.Body.String())
				}
				var resp map[string]any
				if err := json.Unmarshal(recHead.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp["headScope"] != "full" || resp["checkedLatest"] != true || resp["unchanged"] == true {
					t.Fatalf("sgp delta=%d metadata mismatch: headScope=%v checkedLatest=%v unchanged=%v", delta, resp["headScope"], resp["checkedLatest"], resp["unchanged"])
				}
				if playerObj, _ := resp["player"].(map[string]any); strings.TrimSpace(fmt.Sprint(playerObj["displayName"])) == "" {
					t.Fatalf("sgp delta=%d full headScope missing player.displayName: %#v", delta, playerObj)
				}
				if delta >= 5 && resp["replaceMatches"] != true {
					t.Fatalf("sgp delta=%d expected replaceMatches=true, got %#v", delta, resp["replaceMatches"])
				}

				wantTop := int64(1020 + delta)
				gids := r344GameIDsFromMatches(t, resp["matches"])
				if len(gids) != 20 {
					t.Fatalf("sgp delta=%d matches len=%d, want 20; ids=%v", delta, len(gids), gids)
				}
				wantWins := 0
				for i, gid := range gids {
					wantID := wantTop - int64(i)
					if gid != wantID {
						t.Fatalf("sgp delta=%d matches[%d]=%d, want %d (continuous without gap/dup); all=%v", delta, i, gid, wantID, gids)
					}
					if gid%2 == 0 {
						wantWins++
					}
				}
				overall, _ := resp["overall"].(map[string]any)
				recentRanked, _ := resp["recentRanked"].(map[string]any)
				if overall["games"] != float64(20) || overall["wins"] != float64(wantWins) {
					t.Fatalf("sgp delta=%d overall = %#v, want games=20 wins=%d", delta, overall, wantWins)
				}
				if recentRanked["games"] != float64(20) || recentRanked["wins"] != float64(wantWins) {
					t.Fatalf("sgp delta=%d recentRanked = %#v, want games=20 wins=%d", delta, recentRanked, wantWins)
				}

				// 重开页签走缓存不应再打 SGP 且保持完全一致的连续 20 局。
				a.invalidateOverviewPlayer(otherPUUID)
				mu.Lock()
				*requestedCounts = nil
				mu.Unlock()
				recCache := httptest.NewRecorder()
				a.handleGameplayOverview(recCache, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
					strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
				if recCache.Code != http.StatusOK {
					t.Fatalf("sgp delta=%d cached reload status=%d", delta, recCache.Code)
				}
				var cachedResp map[string]any
				_ = json.Unmarshal(recCache.Body.Bytes(), &cachedResp)
				cachedIDs := r344GameIDsFromMatches(t, cachedResp["matches"])
				if len(cachedIDs) != 20 || cachedIDs[0] != wantTop || cachedIDs[19] != wantTop-19 {
					t.Fatalf("sgp delta=%d cached reload ids=%v, want [%d..%d]", delta, cachedIDs, wantTop, wantTop-19)
				}
				mu.Lock()
				if len(*requestedCounts) != 0 {
					mu.Unlock()
					t.Fatalf("sgp delta=%d cached reload hit SGP: %v", delta, *requestedCounts)
				}
				mu.Unlock()
			})
		}

		t.Run("unverified_backfill_failure_does_not_pollute_or_refresh_cache", func(t *testing.T) {
			initial := make([]int64, 0, 20)
			for id := int64(1020); id >= 1001; id-- {
				initial = append(initial, id)
			}
			var failBackfill atomic.Bool
			a, provider, otherPUUID, publicRef, mu, upstreamGames, _ := r344BuildSGPFixture(t, initial, &failBackfill)

			recInit := httptest.NewRecorder()
			a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
			if recInit.Code != http.StatusOK {
				t.Fatalf("init status=%d", recInit.Code)
			}
			if err := r281AwaitSeasonJobs(a, "r344 p2 sgp failure guard", 1); err != nil {
				t.Fatal(err)
			}

			oldAt := time.Now().Add(-4 * time.Minute).Truncate(time.Millisecond)
			pageKey := sgpHistoryPageCacheKey("HN1", otherPUUID, 0, 20, nil)
			provider.mu.Lock()
			entry := provider.historyCache[pageKey]
			entry.at = oldAt
			provider.historyCache[pageKey] = entry
			provider.mu.Unlock()
			a.invalidateOverviewPlayer(otherPUUID)

			// 上游新增 8 局，并让补拉整页失败。
			mu.Lock()
			additions := make([]int64, 0, 8)
			for id := int64(1028); id >= 1021; id-- {
				additions = append(additions, id)
			}
			*upstreamGames = append(additions, *upstreamGames...)
			mu.Unlock()
			failBackfill.Store(true)

			_, probeErr := provider.probeLatestHistoryOn(context.Background(), a.lcu, "HN1", otherPUUID, 5, nil)
			if probeErr == nil {
				t.Fatalf("expected error when unverified backfill fails, got nil")
			}

			provider.mu.Lock()
			afterEntry, exists := provider.historyCache[pageKey]
			provider.mu.Unlock()
			if !exists {
				t.Fatalf("old SGP cache entry unexpectedly deleted")
			}
			if !afterEntry.at.Equal(oldAt) {
				t.Fatalf("cache timestamp refreshed on unverified failure: got %v, want %v", afterEntry.at, oldAt)
			}
			if len(afterEntry.gameIDs) != 20 || afterEntry.gameIDs[0] != 1020 || afterEntry.gameIDs[19] != 1001 {
				t.Fatalf("cache gameIDs polluted on unverified failure: got %v, want [1020..1001]", afterEntry.gameIDs)
			}
		})
	})

	t.Run("riot", func(t *testing.T) {
		for _, delta := range deltas {
			delta := delta
			t.Run(fmt.Sprintf("new_%d", delta), func(t *testing.T) {
				initial := make([]string, 0, 20)
				for id := int64(2020); id >= 2001; id-- {
					initial = append(initial, fmt.Sprintf("KR_%d", id))
				}
				a, _, publicRef, mu, matchIDs, detailCalls, idsCalls, idsCounts := r344BuildRiotFixture(t, initial, nil)

				recInit := httptest.NewRecorder()
				a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
					strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))))
				if recInit.Code != http.StatusOK {
					t.Fatalf("riot init status=%d body=%s", recInit.Code, recInit.Body.String())
				}

				if delta == 1 {
					mu.Lock()
					*detailCalls = map[string]int{}
					*idsCalls = 0
					*idsCounts = nil
					mu.Unlock()
					recNoChange := httptest.NewRecorder()
					a.handleGameplayHistoryHead(recNoChange, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
						strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
					if recNoChange.Code != http.StatusOK {
						t.Fatalf("riot no-change status=%d", recNoChange.Code)
					}
					mu.Lock()
					gotIDsCalls := *idsCalls
					gotIDsCounts := append([]int(nil), (*idsCounts)...)
					gotDetails := len(*detailCalls)
					mu.Unlock()
					if gotIDsCalls != 1 || len(gotIDsCounts) != 1 || gotIDsCounts[0] != 5 || gotDetails != 0 {
						t.Fatalf("riot unchanged probe calls: idsCalls=%d counts=%v details=%d, want 1/[5]/0", gotIDsCalls, gotIDsCounts, gotDetails)
					}
				}

				mu.Lock()
				additions := make([]string, 0, delta)
				for id := int64(2020 + delta); id >= 2021; id-- {
					additions = append(additions, fmt.Sprintf("KR_%d", id))
				}
				*matchIDs = append(additions, *matchIDs...)
				*detailCalls = map[string]int{}
				*idsCalls = 0
				*idsCounts = nil
				mu.Unlock()

				recHead := httptest.NewRecorder()
				a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
					strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
				if recHead.Code != http.StatusOK {
					t.Fatalf("riot delta=%d history-head status=%d body=%s", delta, recHead.Code, recHead.Body.String())
				}
				var resp map[string]any
				if err := json.Unmarshal(recHead.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp["headScope"] != "full" || resp["checkedLatest"] != true || resp["unchanged"] == true {
					t.Fatalf("riot delta=%d metadata mismatch: headScope=%v checkedLatest=%v unchanged=%v", delta, resp["headScope"], resp["checkedLatest"], resp["unchanged"])
				}
				if delta >= 5 && resp["replaceMatches"] != true {
					t.Fatalf("riot delta=%d expected replaceMatches=true, got %#v", delta, resp["replaceMatches"])
				}

				wantTop := int64(2020 + delta)
				gids := r344GameIDsFromMatches(t, resp["matches"])
				if len(gids) != 20 {
					t.Fatalf("riot delta=%d matches len=%d, want 20; ids=%v", delta, len(gids), gids)
				}
				wantWins := 0
				for i, gid := range gids {
					wantID := wantTop - int64(i)
					if gid != wantID {
						t.Fatalf("riot delta=%d matches[%d]=%d, want %d (continuous without gap/dup); all=%v", delta, i, gid, wantID, gids)
					}
					if gid%2 == 0 {
						wantWins++
					}
				}
				overall, _ := resp["overall"].(map[string]any)
				recentRanked, _ := resp["recentRanked"].(map[string]any)
				if overall["games"] != float64(20) || overall["wins"] != float64(wantWins) {
					t.Fatalf("riot delta=%d overall = %#v, want games=20 wins=%d", delta, overall, wantWins)
				}
				if recentRanked["games"] != float64(20) || recentRanked["wins"] != float64(wantWins) {
					t.Fatalf("riot delta=%d recentRanked = %#v, want games=20 wins=%d", delta, recentRanked, wantWins)
				}
				// 确认只拉取了新增对局的详情，已缓存旧局(<=2020)零重拉。
				mu.Lock()
				for id, count := range *detailCalls {
					num := parseRiotMatchGameID(id)
					if num <= 2020 {
						mu.Unlock()
						t.Fatalf("riot delta=%d refetched cached old match %s (count=%d)", delta, id, count)
					}
				}
				wantNewFetched := delta
				if wantNewFetched > 20 {
					wantNewFetched = 20
				}
				if len(*detailCalls) != wantNewFetched {
					mu.Unlock()
					t.Fatalf("riot delta=%d fetched %d new details, want %d: %v", delta, len(*detailCalls), wantNewFetched, *detailCalls)
				}
				mu.Unlock()
			})
		}

		t.Run("unverified_backfill_failure_does_not_pollute_or_refresh_cache", func(t *testing.T) {
			initial := make([]string, 0, 20)
			for id := int64(2020); id >= 2001; id-- {
				initial = append(initial, fmt.Sprintf("KR_%d", id))
			}
			var failBackfill atomic.Bool
			a, _, publicRef, mu, matchIDs, _, _, _ := r344BuildRiotFixture(t, initial, &failBackfill)

			recInit := httptest.NewRecorder()
			a.handleGameplayOverview(recInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))))
			if recInit.Code != http.StatusOK {
				t.Fatalf("riot init status=%d", recInit.Code)
			}

			oldAt := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
			a.overviewQueries.mu.Lock()
			var snapKey string
			for k, el := range a.overviewQueries.entries {
				item := el.Value.(overviewQueryCacheItem)
				item.entry.at = oldAt
				el.Value = item
				snapKey = k
			}
			a.overviewQueries.mu.Unlock()
			if snapKey == "" {
				t.Fatalf("expected cached riot overview snapshot")
			}

			mu.Lock()
			additions := make([]string, 0, 8)
			for id := int64(2028); id >= 2021; id-- {
				additions = append(additions, fmt.Sprintf("KR_%d", id))
			}
			*matchIDs = append(additions, *matchIDs...)
			mu.Unlock()
			failBackfill.Store(true)

			recHead := httptest.NewRecorder()
			a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
			if recHead.Code == http.StatusOK {
				t.Fatalf("expected error status when riot backfill fails, got 200 body=%s", recHead.Body.String())
			}

			a.overviewQueries.mu.Lock()
			el, exists := a.overviewQueries.entries[snapKey]
			var afterEntry overviewQueryCacheEntry
			if exists {
				afterEntry = el.Value.(overviewQueryCacheItem).entry
			}
			a.overviewQueries.mu.Unlock()
			if !exists {
				t.Fatalf("old riot overview cache entry unexpectedly removed on backfill failure")
			}
			if !afterEntry.at.Equal(oldAt) {
				t.Fatalf("riot cache timestamp refreshed on backfill failure: got %v, want %v", afterEntry.at, oldAt)
			}
			if len(afterEntry.response.Matches) != 20 || afterEntry.response.Matches[0].GameID != 2020 || afterEntry.response.Matches[19].GameID != 2001 {
				t.Fatalf("riot cache matches polluted on backfill failure: len=%d first=%d", len(afterEntry.response.Matches), afterEntry.response.Matches[0].GameID)
			}
		})
	})
}

// TestR344P6SummonerSpellSyncPollingRetryAndEarlyExit 验证 P6：
// 延迟 0/50/150/400/1000ms 更新会话全部只写 1 次并成功；首次写入被忽略时等满 1.5s 重写 1 次成功；
// 始终不生效返回精确错误文案；离开选人阶段或 ctx 取消立即停止。
func TestR344P6SummonerSpellSyncPollingRetryAndEarlyExit(t *testing.T) {
	t.Run("delayed_session_updates_succeed_with_single_patch", func(t *testing.T) {
		delays := []time.Duration{
			0,
			50 * time.Millisecond,
			150 * time.Millisecond,
			400 * time.Millisecond,
			1000 * time.Millisecond,
		}
		for _, delay := range delays {
			delay := delay
			t.Run(fmt.Sprintf("delay_%dms", delay.Milliseconds()), func(t *testing.T) {
				t.Parallel()
				var mu sync.Mutex
				patchCount := 0
				var patchAt time.Time
				var target1, target2 int64
				var cur1, cur2 int64 = 14, 4

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					switch r.Method + " " + r.URL.Path {
					case "GET /lol-gameflow/v1/gameflow-phase":
						_, _ = w.Write([]byte(`"ChampSelect"`))
					case "PATCH /lol-champ-select/v1/session/my-selection":
						var body struct {
							Spell1ID int64 `json:"spell1Id"`
							Spell2ID int64 `json:"spell2Id"`
						}
						_ = json.NewDecoder(r.Body).Decode(&body)
						patchCount++
						patchAt = time.Now()
						target1, target2 = body.Spell1ID, body.Spell2ID
						if delay == 0 {
							cur1, cur2 = target1, target2
						}
						_, _ = w.Write([]byte(`{}`))
					case "GET /lol-champ-select/v1/session":
						if patchCount > 0 && time.Since(patchAt) >= delay {
							cur1, cur2 = target1, target2
						}
						_, _ = fmt.Fprintf(w, `{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":%d,"spell2Id":%d}]}`, cur1, cur2)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
				res := syncAppliedSummonerSpells(context.Background(), client, 4, 14)

				mu.Lock()
				gotPatches := patchCount
				mu.Unlock()
				if !res.synced || res.retried || gotPatches != 1 || res.readback != [2]int64{4, 14} || res.errMsg != "" {
					t.Fatalf("delay=%v result=%+v patches=%d, want synced=true retried=false patches=1 readback=[4 14]", delay, res, gotPatches)
				}
			})
		}
	})

	t.Run("first_patch_ignored_retries_after_1500ms_and_succeeds", func(t *testing.T) {
		var mu sync.Mutex
		patchCount := 0
		var secondPatchAt time.Time
		var cur1, cur2 int64 = 14, 4
		var target1, target2 int64

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch r.Method + " " + r.URL.Path {
			case "GET /lol-gameflow/v1/gameflow-phase":
				_, _ = w.Write([]byte(`"ChampSelect"`))
			case "PATCH /lol-champ-select/v1/session/my-selection":
				var body struct {
					Spell1ID int64 `json:"spell1Id"`
					Spell2ID int64 `json:"spell2Id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				patchCount++
				if patchCount >= 2 {
					secondPatchAt = time.Now()
					target1, target2 = body.Spell1ID, body.Spell2ID
				}
				_, _ = w.Write([]byte(`{}`))
			case "GET /lol-champ-select/v1/session":
				if patchCount >= 2 && time.Since(secondPatchAt) >= 50*time.Millisecond {
					cur1, cur2 = target1, target2
				}
				_, _ = fmt.Fprintf(w, `{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":%d,"spell2Id":%d}]}`, cur1, cur2)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
		started := time.Now()
		res := syncAppliedSummonerSpells(context.Background(), client, 4, 14)
		elapsed := time.Since(started)

		mu.Lock()
		gotPatches := patchCount
		mu.Unlock()
		if !res.synced || !res.retried || gotPatches != 2 {
			t.Fatalf("retry result=%+v patches=%d, want synced=true retried=true patches=2", res, gotPatches)
		}
		if elapsed < 1400*time.Millisecond {
			t.Fatalf("expected wait ~1.5s before retrying first ignored patch, elapsed=%v", elapsed)
		}
	})

	t.Run("persistent_failure_returns_exact_error_message", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		var patchCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /lol-gameflow/v1/gameflow-phase":
				_, _ = w.Write([]byte(`"ChampSelect"`))
			case "GET /lol-champ-select/v1/session":
				_, _ = w.Write([]byte(`{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":14,"spell2Id":4}]}`))
			case "GET /lol-perks/v1/pages":
				_, _ = w.Write([]byte(`[]`))
			case "GET /lol-perks/v1/inventory":
				_, _ = w.Write([]byte(`{"canAddCustomPage":true}`))
			case "POST /lol-perks/v1/pages/":
				_, _ = w.Write([]byte(`{"id":7}`))
			case "PUT /lol-perks/v1/pages/7", "PUT /lol-perks/v1/currentpage":
				_, _ = w.Write([]byte(`{}`))
			case "PATCH /lol-champ-select/v1/session/my-selection":
				patchCount.Add(1)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		store := trackTestStore(t, &localStore{root: root})
		a := &app{connected: true, lcu: &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}, storage: store}
		a.autoConfig.keys = summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(0), loaded: true}
		body := `{"championName":"李青","source":"OPGG","championId":64,"primaryStyleId":8000,"subStyleId":8100,"selectedPerkIds":[8001,8002,8003,8004,8101,8102,5001,5008,5011],"spell1Id":14,"spell2Id":4}`
		rec := httptest.NewRecorder()
		a.handleGameplayRuneApply(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/runes/apply", strings.NewReader(body)))
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || resp["spellApplied"] != false || resp["spellSynced"] != false {
			t.Fatalf("status=%d resp=%#v", rec.Code, resp)
		}
		if resp["spellError"] != "符文已应用，召唤师技能未能同步" {
			t.Fatalf("spellError = %#v, want \"符文已应用，召唤师技能未能同步\"", resp["spellError"])
		}
		if patchCount.Load() != 2 {
			t.Fatalf("patchCount = %d, want 2", patchCount.Load())
		}
	})

	t.Run("stops_immediately_on_404_missing_slot_phase_change_or_ctx_cancel", func(t *testing.T) {
		cases := []struct {
			name string
			mode string
		}{
			{name: "session_404", mode: "404"},
			{name: "missing_local_slot", mode: "no_slot"},
			{name: "phase_left_champ_select", mode: "phase_left"},
			{name: "ctx_canceled", mode: "cancel"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var patchCount atomic.Int32
				var reads atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "PATCH /lol-champ-select/v1/session/my-selection":
						patchCount.Add(1)
						_, _ = w.Write([]byte(`{}`))
					case "GET /lol-gameflow/v1/gameflow-phase":
						if tc.mode == "phase_left" && reads.Load() >= 1 {
							_, _ = w.Write([]byte(`"InProgress"`))
							return
						}
						_, _ = w.Write([]byte(`"ChampSelect"`))
					case "GET /lol-champ-select/v1/session":
						n := reads.Add(1)
						switch tc.mode {
						case "404":
							http.NotFound(w, r)
						case "no_slot":
							_, _ = w.Write([]byte(`{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[]}`))
						case "phase_left", "cancel":
							_ = n
							_, _ = w.Write([]byte(`{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":14,"spell2Id":4}]}`))
						}
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				ctx := context.Background()
				if tc.mode == "cancel" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 150*time.Millisecond)
					defer cancel()
				}
				client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
				started := time.Now()
				res := syncAppliedSummonerSpells(ctx, client, 4, 14)
				elapsed := time.Since(started)

				if res.synced {
					t.Fatalf("mode=%s unexpectedly synced", tc.mode)
				}
				if patchCount.Load() != 1 {
					t.Fatalf("mode=%s patchCount=%d, want 1 (must not retry after leaving/canceling)", tc.mode, patchCount.Load())
				}
				if elapsed > 600*time.Millisecond {
					t.Fatalf("mode=%s did not stop immediately: elapsed=%v", tc.mode, elapsed)
				}
			})
		}
	})
}

// TestR344P8OverviewReturnsActualHistoryFetchedAtMs 验证 P8：
// 首次从上游拉取返回接近当前时间的 historyFetchedAtMs，旧缓存返回原始抓取时间且不被读取时间覆盖。
func TestR344P8OverviewReturnsActualHistoryFetchedAtMs(t *testing.T) {
	t.Run("sgp_fresh_and_4min_old_cache", func(t *testing.T) {
		initial := make([]int64, 0, 20)
		for id := int64(1020); id >= 1001; id-- {
			initial = append(initial, id)
		}
		a, provider, otherPUUID, publicRef, _, _, _ := r344BuildSGPFixture(t, initial, nil)

		beforeMs := time.Now().UnixMilli()
		recFirst := httptest.NewRecorder()
		a.handleGameplayOverview(recFirst, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
		afterMs := time.Now().UnixMilli()
		if recFirst.Code != http.StatusOK {
			t.Fatalf("first status=%d body=%s", recFirst.Code, recFirst.Body.String())
		}
		var first map[string]any
		_ = json.Unmarshal(recFirst.Body.Bytes(), &first)
		firstFetched, _ := first["historyFetchedAtMs"].(float64)
		if int64(firstFetched) < beforeMs-1000 || int64(firstFetched) > afterMs+1000 {
			t.Fatalf("first historyFetchedAtMs = %v, want within [%d, %d]", first["historyFetchedAtMs"], beforeMs, afterMs)
		}
		if err := r281AwaitSeasonJobs(a, "r344 p8 sgp", 1); err != nil {
			t.Fatal(err)
		}

		// 回拨 SGP 缓存页到 4 分钟前，清除 2 秒 overviewQueries。
		fourMinAgo := time.Now().Add(-4 * time.Minute)
		provider.mu.Lock()
		for k, entry := range provider.historyCache {
			entry.at = fourMinAgo
			provider.historyCache[k] = entry
		}
		provider.mu.Unlock()
		a.invalidateOverviewPlayer(otherPUUID)

		recOld := httptest.NewRecorder()
		a.handleGameplayOverview(recOld, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
		if recOld.Code != http.StatusOK {
			t.Fatalf("old cache status=%d", recOld.Code)
		}
		var oldResp map[string]any
		_ = json.Unmarshal(recOld.Body.Bytes(), &oldResp)
		oldFetched, _ := oldResp["historyFetchedAtMs"].(float64)
		diff := int64(oldFetched) - fourMinAgo.UnixMilli()
		if diff < -1000 || diff > 1000 {
			t.Fatalf("4-min cached historyFetchedAtMs = %v, want ~%d (diff=%dms)", oldResp["historyFetchedAtMs"], fourMinAgo.UnixMilli(), diff)
		}

		// 紧接着命中 2 秒 overviewQueries 缓存，同样必须保持 4 分钟前的抓取时间。
		recMem := httptest.NewRecorder()
		a.handleGameplayOverview(recMem, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))))
		if recMem.Code != http.StatusOK {
			t.Fatalf("mem cache status=%d", recMem.Code)
		}
		var memResp map[string]any
		_ = json.Unmarshal(recMem.Body.Bytes(), &memResp)
		if memResp["historyFetchedAtMs"] != oldResp["historyFetchedAtMs"] {
			t.Fatalf("overviewQueries hit overwrote historyFetchedAtMs: got %v, want %v", memResp["historyFetchedAtMs"], oldResp["historyFetchedAtMs"])
		}
	})

	t.Run("riot_fresh_and_old_cache", func(t *testing.T) {
		a, _, publicRef, _, _, _, _, _ := r344BuildRiotFixture(t, []string{"KR_2002", "KR_2001"}, nil)

		beforeMs := time.Now().UnixMilli()
		recFirst := httptest.NewRecorder()
		a.handleGameplayOverview(recFirst, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))))
		afterMs := time.Now().UnixMilli()
		if recFirst.Code != http.StatusOK {
			t.Fatalf("riot first status=%d body=%s", recFirst.Code, recFirst.Body.String())
		}
		var first map[string]any
		_ = json.Unmarshal(recFirst.Body.Bytes(), &first)
		firstFetched, _ := first["historyFetchedAtMs"].(float64)
		if int64(firstFetched) < beforeMs-1000 || int64(firstFetched) > afterMs+1000 {
			t.Fatalf("riot first historyFetchedAtMs = %v, want within [%d, %d]", first["historyFetchedAtMs"], beforeMs, afterMs)
		}

		// 回拨 Riot overviewQueries 缓存时间为 30 秒前（仍在 1 分钟 TTL 内），断言返回原始抓取时间不被读取时间覆盖。
		thirtySecAgo := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
		a.overviewQueries.mu.Lock()
		for _, el := range a.overviewQueries.entries {
			item := el.Value.(overviewQueryCacheItem)
			item.entry.at = thirtySecAgo
			el.Value = item
		}
		a.overviewQueries.mu.Unlock()

		recCached := httptest.NewRecorder()
		a.handleGameplayOverview(recCached, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))))
		if recCached.Code != http.StatusOK {
			t.Fatalf("riot cached status=%d", recCached.Code)
		}
		var cached map[string]any
		_ = json.Unmarshal(recCached.Body.Bytes(), &cached)
		cachedFetched, ok := cached["historyFetchedAtMs"].(float64)
		if !ok || int64(cachedFetched) != thirtySecAgo.UnixMilli() {
			t.Fatalf("riot cached historyFetchedAtMs = %v, want %d", cached["historyFetchedAtMs"], thirtySecAgo.UnixMilli())
		}
	})
}

// TestR344P1RealBackendJSONFeedsFrontendProbeOverviewHead 用后端 handleGameplayHistoryHead
// 真实返回的 JSON 直接喂给前端 gameplay.js 的 probeOverviewHead，覆盖外服有新局、国服 unchanged
// 但页签较旧、国服兜底三种场景，端到端断言玩家名、近期排位与总计不会被覆盖为空或 0。
func TestR344P1RealBackendJSONFeedsFrontendProbeOverviewHead(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary required for P1 Go->JS end-to-end verification: %v", err)
	}

	// 场景 1：外服玩家页已有 2 局，上游新增 1 局，取后端真实返回的 history-head JSON。
	riotApp, _, riotRef, riotMu, riotIDs, _, _, _ := r344BuildRiotFixture(t, []string{"KR_2002", "KR_2001"}, nil)
	recRiotInit := httptest.NewRecorder()
	riotApp.handleGameplayOverview(recRiotInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
		strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, riotRef))))
	if recRiotInit.Code != http.StatusOK {
		t.Fatalf("riot init status=%d body=%s", recRiotInit.Code, recRiotInit.Body.String())
	}
	riotMu.Lock()
	*riotIDs = append([]string{"KR_2003"}, (*riotIDs)...)
	riotMu.Unlock()
	recRiotHead := httptest.NewRecorder()
	riotApp.handleGameplayHistoryHead(recRiotHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
		strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"matchFilter":"all","freshHistory":true}`, riotRef))))
	if recRiotHead.Code != http.StatusOK {
		t.Fatalf("riot history-head status=%d body=%s", recRiotHead.Code, recRiotHead.Body.String())
	}

	// 场景 2：国服后端缓存已含 1021（unchanged=true），但前端页签较旧仅含 1020/1019，取后端真实 JSON。
	cnApp, _, _, cnRef, _, _, _ := r344BuildSGPFixture(t, []int64{1021, 1020, 1019}, nil)
	recCNInit := httptest.NewRecorder()
	cnApp.handleGameplayOverview(recCNInit, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
		strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, cnRef))))
	if recCNInit.Code != http.StatusOK {
		t.Fatalf("cn init status=%d body=%s", recCNInit.Code, recCNInit.Body.String())
	}
	recCNUnchanged := httptest.NewRecorder()
	cnApp.handleGameplayHistoryHead(recCNUnchanged, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
		strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, cnRef))))
	if recCNUnchanged.Code != http.StatusOK {
		t.Fatalf("cn unchanged history-head status=%d body=%s", recCNUnchanged.Code, recCNUnchanged.Body.String())
	}

	// 场景 3：国服 SGP 不可用走 LCU 末尾兜底分支，取后端真实 JSON。
	cnApp.sgp = nil
	recCNFallback := httptest.NewRecorder()
	cnApp.handleGameplayHistoryHead(recCNFallback, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
		strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, cnRef))))
	if recCNFallback.Code != http.StatusOK {
		t.Fatalf("cn fallback history-head status=%d body=%s", recCNFallback.Code, recCNFallback.Body.String())
	}

	wireInput, err := json.Marshal(map[string]json.RawMessage{
		"riotNewMatch":     json.RawMessage(recRiotHead.Body.Bytes()),
		"cnUnchangedOlder": json.RawMessage(recCNUnchanged.Body.Bytes()),
		"cnFallback":       json.RawMessage(recCNFallback.Body.Bytes()),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 通过真实 Node 编译 gameplay.js 的 probeOverviewHead 并直接喂入上述 3 份后端真实 JSON。
	jsDriver := `
const fs = require("node:fs");
const path = require("node:path");
const assert = require("node:assert/strict");
const { compile } = require(path.resolve("web/r188-harness.cjs"));
const gameplaySrc = fs.readFileSync(path.resolve("web/gameplay.js"), "utf8");
const payloads = JSON.parse(fs.readFileSync(0, "utf8"));

async function runCase(name, payload, initialTab) {
  const state = { destroyed: false, overviewHeadProbeAt: new Map() };
  const flushed = [];
  const fn = compile(gameplaySrc, ["overviewHeadProbeKey", "probeOverviewHead"], {
    state,
    window: { reportFlowDiagnostic() {} },
    document: { getElementById: () => null },
    riotTab: (tab) => Boolean(tab.region),
    tabServerID: (tab) => tab.serverId || "",
    tabReady: () => true,
    historyServiceState: () => null,
    overviewContainer: () => null,
    computeOverviewStreak: () => ({ kind: "win", count: 1 }),
    flushOverviewBatch: (_tab, kinds) => flushed.push(kinds),
    renderFilteredMatchView: () => {},
    loadOverview: async () => true,
    api: async (url) => {
      assert.equal(url, "/api/gameplay/history-head");
      return payload;
    },
  });
  await fn.probeOverviewHead(initialTab, "head-probe");
  return { tab: initialTab, flushed };
}

(async () => {
  // 1) 外服有新局：完整概览返回，名字非空，统计重算为 3 场，插入 2003
  const r1 = await runCase("riotNewMatch", payloads.riotNewMatch, {
    key: "riot-tab",
    playerRef: "p-riot",
    region: "kr",
    matchFilter: "all",
    overviewRequestToken: 1,
    data: {
      player: { playerRef: "p-riot", region: "kr", displayName: "KRPlayer", gameName: "KRPlayer", tagLine: "KR1" },
      recentRanked: { games: 2, wins: 1, losses: 1 },
      overall: { games: 2, wins: 1, losses: 1 },
      matches: [{ gameId: 2002 }, { gameId: 2001 }],
      pagination: { begIndex: 0, count: 2, hasMore: false },
    },
  });
  assert.equal(payloads.riotNewMatch.headScope, "full");
  assert.equal(r1.tab.data.player.displayName, "KRPlayer");
  assert.equal(r1.tab.data.recentRanked.games, 3);
  assert.equal(r1.tab.data.overall.games, 3);
  assert.equal(r1.tab.data.matches[0].gameId, 2003);
  assert.equal(r1.tab.data.matches.length, 3);

  // 2) 国服 unchanged=true 但页签较旧：后端 matches-only 含 1021，前端插入 1021 且绝不把名字与统计清 0
  const r2 = await runCase("cnUnchangedOlder", payloads.cnUnchangedOlder, {
    key: "cn-old-tab",
    playerRef: "p-cn",
    serverId: "HN1",
    matchFilter: "all",
    overviewRequestToken: 1,
    data: {
      player: { playerRef: "p-cn", displayName: "国服测试玩家", gameName: "国服测试玩家" },
      recentRanked: { games: 2, wins: 1, losses: 1 },
      overall: { games: 2, wins: 1, losses: 1 },
      matches: [{ gameId: 1020 }, { gameId: 1019 }],
      pagination: { begIndex: 0, count: 2, hasMore: false },
    },
  });
  assert.equal(payloads.cnUnchangedOlder.headScope, "matches-only");
  assert.equal(payloads.cnUnchangedOlder.unchanged, true);
  assert.equal(r2.tab.data.player.displayName, "国服测试玩家");
  assert.equal(r2.tab.data.recentRanked.games, 2);
  assert.equal(r2.tab.data.overall.games, 2);
  assert.equal(r2.tab.data.matches[0].gameId, 1021);
  assert.equal(r2.tab.data.matches.length, 3);

  // 3) 国服末尾兜底分支：后端 matches-only，前端绝不把名字与统计清 0
  const r3 = await runCase("cnFallback", payloads.cnFallback, {
    key: "cn-fallback-tab",
    playerRef: "p-cn",
    serverId: "HN1",
    matchFilter: "all",
    overviewRequestToken: 1,
    data: {
      player: { playerRef: "p-cn", displayName: "国服兜底玩家", gameName: "国服兜底玩家" },
      recentRanked: { games: 2, wins: 2, losses: 0 },
      overall: { games: 2, wins: 2, losses: 0 },
      matches: [{ gameId: 1020 }, { gameId: 1019 }],
      pagination: { begIndex: 0, count: 2, hasMore: false },
    },
  });
  assert.equal(payloads.cnFallback.headScope, "matches-only");
  assert.equal(r3.tab.data.player.displayName, "国服兜底玩家");
  assert.equal(r3.tab.data.recentRanked.games, 2);
  assert.equal(r3.tab.data.overall.games, 2);
  console.log("R344_P1_GO_TO_JS_E2E_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", jsDriver)
	cmd.Stdin = bytes.NewReader(wireInput)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "R344_P1_GO_TO_JS_E2E_OK") {
		t.Fatalf("P1 Go->JS end-to-end failed: err=%v out=%s\nwire=%s", runErr, string(out), string(wireInput))
	}
}
