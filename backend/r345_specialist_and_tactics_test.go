package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r345MatchBody 构造带自定义时长与提前投降标记的 Riot 对局 JSON，供 R345 P6 测试复用。
func r345MatchBody(matchID, puuid string, championID, enemyChampID int64, pos string, createdAtMS, durationSec int64, win, earlySurrender bool) string {
	teamPos := "MIDDLE"
	switch canonicalSpecialistPosition(pos) {
	case "top":
		teamPos = "TOP"
	case "jungle":
		teamPos = "JUNGLE"
	case "adc":
		teamPos = "BOTTOM"
	case "support":
		teamPos = "UTILITY"
	}
	if enemyChampID <= 0 {
		enemyChampID = 99
	}
	payload, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"matchId": matchID},
		"info": map[string]any{
			"gameId":             1001,
			"gameCreation":       createdAtMS,
			"gameStartTimestamp": createdAtMS,
			"gameDuration":       durationSec,
			"gameEndTimestamp":   createdAtMS + durationSec*1000,
			"queueId":            420,
			"gameMode":           "CLASSIC",
			"gameType":           "MATCHED_GAME",
			"participants": []map[string]any{
				{
					"participantId":             1,
					"puuid":                     puuid,
					"teamId":                    100,
					"championId":                championID,
					"win":                       win,
					"teamPosition":              teamPos,
					"individualPosition":        teamPos,
					"summoner1Id":               4,
					"summoner2Id":               14,
					"item0":                     3089,
					"gameEndedInEarlySurrender": earlySurrender,
					"perks": map[string]any{
						"styles": []map[string]any{
							{"description": "primaryStyle", "style": 8000, "selections": []map[string]any{{"perk": 8005}, {"perk": 8009}, {"perk": 9104}, {"perk": 8014}}},
							{"description": "subStyle", "style": 8100, "selections": []map[string]any{{"perk": 8143}, {"perk": 8135}}},
						},
						"statPerks": map[string]any{"offense": 5008, "flex": 5008, "defense": 5001},
					},
				},
				{
					"participantId":             2,
					"puuid":                     "opp-" + matchID,
					"teamId":                    200,
					"championId":                enemyChampID,
					"win":                       !win,
					"teamPosition":              teamPos,
					"individualPosition":        teamPos,
					"riotIdGameName":            "LaneRival",
					"riotIdTagline":             "KR1",
					"gameEndedInEarlySurrender": earlySurrender,
				},
			},
		},
	})
	return string(payload)
}

// TestR345P6SpecialistPendingSplitSameMatchupPending 验证 R345 P6-1：
// 1. 当前玩家常规对局已就绪、但后台同对位扫描仍在跑时，pending 必须为 false，sameMatchupPending 必须为 true，且玩家 state 为 ready；
// 2. 同对位扫描完成（无论找到同对位结果还是无结果）后，长轮询收敛为 pending=false 且 sameMatchupPending=false。
func TestR345P6SpecialistPendingSplitSameMatchupPending(t *testing.T) {
	t.Run("same_matchup_running_splits_pending_and_same_matchup_pending", func(t *testing.T) {
		const (
			champID int64 = 112
			enemyID int64 = 238
		)
		baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		p0IDs := []string{"KR_3451001", "KR_3451002", "KR_3451003"}
		p1IDs := []string{"KR_3451101", "KR_3451102"}

		gate := make(chan struct{})
		entered := make(chan struct{}, 1)
		var gateOnce sync.Once
		release := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(release)

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggMCPHost:
				return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "SplitP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "200", WinRate: 62},
					championTopPlayer{Name: "SplitP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "180", WinRate: 60},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/SplitP0/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-split-p0","gameName":"SplitP0","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/SplitP1/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-split-p1","gameName":"SplitP1","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				if strings.Contains(r.URL.Path, "puuid-split-p0") {
					raw, _ := json.Marshal(p0IDs)
					return specialistTestResponse(r, http.StatusOK, string(raw))
				}
				raw, _ := json.Marshal(p1IDs)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_34510"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-split-p0", champID, 103, "mid", baseTime.UnixMilli(), 1800, true, false))
			case strings.Contains(r.URL.Path, "/matches/KR_34511"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-split-p1", champID, 103, "mid", baseTime.UnixMilli(), 1800, true, false))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Viktor", Slug: "viktor", NameZH: "维克托"}
		p.champions.championMeta[int(enemyID)] = championMetadata{ID: int(enemyID), Key: "Zed", Slug: "zed", NameZH: "劫"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger"}
		}
		p.setSpecialistOPGGPreScreenFetcher(func(ctx context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, nil
		})

		type respPayload struct {
			Players            []specialistPlayerView       `json:"players"`
			Runes              []gameplayRecommendationRune `json:"runes"`
			Pending            bool                         `json:"pending"`
			SameMatchupPending bool                         `json:"sameMatchupPending"`
			Revision           int64                        `json:"revision"`
			Reason             string                       `json:"reason"`
		}
		doReq := func(q string) respPayload {
			rec := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?"+q, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("query=%s status=%d body=%s", q, rec.Code, rec.Body.String())
			}
			var out respPayload
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}

		// P0 自身 3 局已经扫完 ready，但后台同对位扫描仍在门控等待。
		rInit := doReq("championId=112&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238")
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("same-matchup pre-screen did not start")
		}
		if len(rInit.Runes) < 3 {
			t.Fatalf("expected >=3 regular runes for P0, got %d", len(rInit.Runes))
		}
		if rInit.Players[0].State != specialistPlayerStateReady {
			t.Fatalf("expected P0 state=ready, got %q", rInit.Players[0].State)
		}
		if rInit.Pending {
			t.Fatalf("P0 is already ready; pending MUST be false while only same-matchup scan runs (got pending=true)")
		}
		if !rInit.SameMatchupPending {
			t.Fatalf("expected sameMatchupPending=true while background same-matchup scan runs")
		}

		// 放行同对位扫描（无同对位结果）→ 长轮询应收敛至 pending=false, sameMatchupPending=false。
		doneCh := make(chan respPayload, 1)
		go func(startSince int64) {
			cur := startSince
			var last respPayload
			for round := 0; round < 10; round++ {
				resp := doReq(fmt.Sprintf("championId=112&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238&since=%d", cur))
				last = resp
				if resp.Revision > cur {
					cur = resp.Revision
				}
				if !resp.Pending && !resp.SameMatchupPending {
					break
				}
			}
			doneCh <- last
		}(rInit.Revision)
		release()

		select {
		case final := <-doneCh:
			if final.Pending || final.SameMatchupPending {
				t.Fatalf("expected final pending=false and sameMatchupPending=false, got pending=%v sameMatchupPending=%v", final.Pending, final.SameMatchupPending)
			}
			if final.Players[0].State != specialistPlayerStateReady || final.Players[0].HasSameMatchup {
				t.Fatalf("unexpected final player state for no-result same-matchup: %+v", final.Players[0])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("same-matchup scan did not converge to sameMatchupPending=false")
		}
	})
}

// TestR345P6SpecialistFallbackFiftyMatchesSamePosition 验证 R345 P6-2a：
// 最近 10 场均无目标英雄样本，但在已拿到的 50 个对局 ID 的第 16 场有该英雄该位置合格对局：
// 必须继续查到第 16 场返回样本，且找到就停，绝不把后面 34 场全拉完。
func TestR345P6SpecialistFallbackFiftyMatchesSamePosition(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r345-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()

	matchIDs := make([]string, 50)
	for i := 0; i < 50; i++ {
		matchIDs[i] = fmt.Sprintf("KR_3452%03d", i+1)
	}
	var detailCalls atomic.Int32
	var seenCountParam atomic.Value

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "Deep50", Tagline: "KR1", Tier: "MASTER 1", LP: "300 LP", Games: "150", WinRate: 58},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-deep50","gameName":"Deep50","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			seenCountParam.Store(r.URL.Query().Get("count"))
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			detailCalls.Add(1)
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			// 前 15 场都是其他英雄(1)；第 16 场(KR_3452016) 才是目标英雄 64 的上路合格对局。
			cid := int64(1)
			if mid == "KR_3452016" {
				cid = champID
			}
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-deep50", cid, 99, "top", baseMS, 1800, true, false))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "LeeSin", Slug: "leesin", NameZH: "李青"}
	p.champions.mu.Unlock()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry { return rankScoreEntry{known: true, tier: "master"} }

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=top&progressive=1&complete=1&player=0", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Runes []struct {
			Position string `json:"position"`
			OffRole  bool   `json:"offRole"`
		} `json:"runes"`
		Players []specialistPlayerView `json:"players"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Runes) != 1 {
		t.Fatalf("expected 1 rune found at match #16 within 50 IDs, got %d (details=%d)", len(resp.Runes), detailCalls.Load())
	}
	if resp.Runes[0].Position != "top" || resp.Runes[0].OffRole {
		t.Fatalf("expected on-role top rune with offRole=false, got %+v", resp.Runes[0])
	}
	if gotCount, _ := seenCountParam.Load().(string); gotCount != "50" {
		t.Fatalf("match IDs request count = %q, want 50", gotCount)
	}
	// R346 P4 + R347 P4：10 场后保持全程并发 3 流式扫描，第 16 场命中即止损（流式并发 3 下在途补槽最多不超过单人 20 场上限，绝不拉完后面 30 场）。
	if calls := detailCalls.Load(); calls < 16 || calls > specialistPlayerDetailCap {
		t.Fatalf("expected detail calls to stop at #16 within player cap (16..%d), got %d", specialistPlayerDetailCap, calls)
	}
}

// TestR345P6SpecialistFallbackAnyPositionMarksPositionAndOffRole 验证 R345 P6-2b：
// 50 场里该英雄在目标位置无合格对局，但该英雄在另一位置（jungle）有合格对局：
// 必须回退到该英雄任意位置的最新合格对局，明确标出实际位置并带 offRole=true。
func TestR345P6SpecialistFallbackAnyPositionMarksPositionAndOffRole(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r345-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()

	matchIDs := make([]string, 15)
	for i := 0; i < 15; i++ {
		matchIDs[i] = fmt.Sprintf("KR_3453%03d", i+1)
	}
	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "OffRoleAce", Tagline: "KR1", Tier: "MASTER 1", LP: "300 LP", Games: "150", WinRate: 58},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-offrole","gameName":"OffRoleAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			// 第 8 场是目标英雄 64 在 jungle 位置的合格对局；其余场次均为其他英雄。
			if mid == "KR_3453008" {
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-offrole", champID, 5, "jungle", baseMS-8*time.Hour.Milliseconds(), 1850, true, false))
			}
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-offrole", 1, 99, "top", baseMS, 1800, true, false))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "LeeSin", Slug: "leesin", NameZH: "李青"}
	p.champions.mu.Unlock()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry { return rankScoreEntry{known: true, tier: "master"} }

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=top&progressive=1&complete=1&player=0", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Runes []struct {
			Position string `json:"position"`
			OffRole  bool   `json:"offRole"`
		} `json:"runes"`
		Players []specialistPlayerView `json:"players"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Runes) != 1 {
		t.Fatalf("expected 1 off-role fallback rune, got %d (body=%s)", len(resp.Runes), rec.Body.String())
	}
	if resp.Runes[0].Position != "jungle" || !resp.Runes[0].OffRole {
		t.Fatalf("expected off-role position=jungle with offRole=true, got %+v", resp.Runes[0])
	}
	if len(resp.Players) == 0 || resp.Players[0].State != specialistPlayerStateReady {
		t.Fatalf("expected player 0 state=ready on off-role fallback, got %+v", resp.Players)
	}
}

// TestR345P6SpecialistFallbackTop10NextPlayerReplacement 验证 R345 P6-2c：
// 首位选手 50 场里没有任何目标英雄合格对局时，自动从排行榜前 10 候选里切到下一位未试过的选手（第 4 位 P3）顶替展示，不留空页签。
func TestR345P6SpecialistFallbackTop10NextPlayerReplacement(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r345-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "EmptyP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1500 LP", Games: "200", WinRate: 60},
				championTopPlayer{Name: "BoardP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "190", WinRate: 59},
				championTopPlayer{Name: "BoardP2", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "180", WinRate: 58},
				championTopPlayer{Name: "BackupP3", Tagline: "KR1", Tier: "GRANDMASTER 1", LP: "1200 LP", Games: "170", WinRate: 57},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/EmptyP0/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-empty-p0","gameName":"EmptyP0","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/BackupP3/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-backup-p3","gameName":"BackupP3","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/BoardP1/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-board-p1","gameName":"BoardP1","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/BoardP2/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-board-p2","gameName":"BoardP2","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			if strings.Contains(r.URL.Path, "puuid-empty-p0") {
				return specialistTestResponse(r, http.StatusOK, `["KR_3454001","KR_3454002","KR_3454003"]`)
			}
			return specialistTestResponse(r, http.StatusOK, `["KR_3454101","KR_3454102"]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_34540"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			// EmptyP0 全部都是其他英雄(1)，没有任何 64 样本。
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-empty-p0", 1, 99, "mid", baseMS, 1800, true, false))
		case strings.Contains(r.URL.Path, "/matches/KR_34541"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-backup-p3", champID, 103, "mid", baseMS, 1800, true, false))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "LeeSin", Slug: "leesin", NameZH: "李青"}
	p.champions.mu.Unlock()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "grandmaster"}
	}

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1&player=0", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Players) < 3 {
		t.Fatalf("expected 3 player slots, got %+v", resp.Players)
	}
	if resp.Players[0].PlayerName != "BackupP3" || resp.Players[0].State != specialistPlayerStateReady {
		t.Fatalf("expected slot 0 replaced by BackupP3(ready), got %+v", resp.Players[0])
	}
	if len(resp.Runes) == 0 || resp.Runes[0].PlayerName != "BackupP3" {
		t.Fatalf("expected runes from replacement BackupP3, got %+v", resp.Runes)
	}
}

// TestR345P6SpecialistFiltersRemakeEarlySurrenderAndShortGames 验证 R345 P6-3：
// 常规扫描与同对位扫描都必须过滤 remake / earlySurrender / 时长过短(<5分钟)的对局，并往后取合格局补齐。
func TestR345P6SpecialistFiltersRemakeEarlySurrenderAndShortGames(t *testing.T) {
	t.Run("regular_scan_skips_remake_and_short_games_and_backfills", func(t *testing.T) {
		t.Setenv("RIOT_API_KEY", "RGAPI-r345-test")
		const champID int64 = 64
		baseMS := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()
		matchIDs := []string{"KR_3455001", "KR_3455002", "KR_3455003", "KR_3455004", "KR_3455005"}

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggMCPHost:
				return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "NoRemake", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "200", WinRate: 60},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-noremake","gameName":"NoRemake","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(matchIDs)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				switch mid {
				case "KR_3455001":
					// 提前投降重开局
					return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-noremake", champID, 103, "mid", baseMS, 185, true, true))
				case "KR_3455002":
					// 未标 earlySurrender 但时长仅 240s (<300s) 的极短局
					return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-noremake", champID, 103, "mid", baseMS-time.Hour.Milliseconds(), 240, true, false))
				case "KR_3455003":
					return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-noremake", champID, 103, "mid", baseMS-2*time.Hour.Milliseconds(), 1800, true, false))
				case "KR_3455004":
					return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-noremake", champID, 112, "mid", baseMS-3*time.Hour.Milliseconds(), 1920, false, false))
				default:
					return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-noremake", champID, 238, "mid", baseMS-4*time.Hour.Milliseconds(), 1750, true, false))
				}
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		_, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger"}
		}

		res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "leesin", "李青", "mid", specialistRunesRequestOptions{
			PlayerIndex: 0,
			Complete:    true,
		})
		if len(res.Runes) != 3 {
			t.Fatalf("expected 3 valid backfilled runes skipping remake & short game, got %d: %+v", len(res.Runes), res.Runes)
		}
		for _, row := range res.Runes {
			if row.Result == "remake" || row.runeMatchID == "KR_3455001" || row.runeMatchID == "KR_3455002" {
				t.Fatalf("remake or short game leaked into recommendations: %+v", row)
			}
		}
	})

	t.Run("same_matchup_scan_skips_remake_and_short_games", func(t *testing.T) {
		t.Setenv("RIOT_API_KEY", "RGAPI-r345-test")
		const (
			champID int64 = 112
			enemyID int64 = 238
		)
		baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		p0IDs := []string{"KR_3456001", "KR_3456002", "KR_3456003", "KR_3456004", "KR_3456005"}

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_3456004"):
				// 同对位但为 210 秒重开局 -> 必须被过滤
				return specialistTestResponse(r, http.StatusOK, r345MatchBody("KR_3456004", "puuid-sm-remake", champID, enemyID, "mid", baseTime.Add(-4*time.Hour).UnixMilli(), 210, true, true))
			case strings.Contains(r.URL.Path, "/matches/KR_3456005"):
				// 正常 1850 秒同对位局 -> 应收录
				return specialistTestResponse(r, http.StatusOK, r345MatchBody("KR_3456005", "puuid-sm-remake", champID, enemyID, "mid", baseTime.Add(-5*time.Hour).UnixMilli(), 1850, true, false))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		_, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger"}
		}

		// 预置两个同对位索引（一个指向重开局 004，一个指向正常局 005），验证同对位通道跳过 004 只收录 005。
		p.storeSpecialistMatchIndexWithOpponent("KR_3456004", "puuid-sm-remake", champID, "mid", enemyID)
		p.storeSpecialistMatchIndexWithOpponent("KR_3456005", "puuid-sm-remake", champID, "mid", enemyID)
		p.setSpecialistOPGGPreScreenFetcher(func(_ context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
			return nil, nil
		})

		key := specialistRuneKey(champID, "mid")
		target := p.getOrCreateSpecialistTarget(key, champID, "viktor", "维克托", "mid")
		target.mu.Lock()
		target.boardLoaded = true
		target.boardExpires = time.Now().Add(time.Hour)
		target.activeEnemy = enemyID
		target.bgRunning = true
		target.players = []*specialistPlayerSlot{{
			meta:               championTopPlayer{Name: "SmRemake", Tagline: "KR1", Games: "200", WinRate: 60},
			state:              specialistPlayerStateReady,
			expiresAt:          time.Now().Add(time.Hour),
			puuid:              "puuid-sm-remake",
			knownMatchIDs:      p0IDs,
			knownMatchIDsCount: 50,
			knownMatchIDsAt:    time.Now(),
			runes: []gameplayRecommendationRune{
				{Key: "specialist-0", ChampionID: champID, OpponentChampionID: 103, PlayedAt: baseTime.UnixMilli(), runeMatchID: "KR_3456001", TimelineSettled: true},
			},
		}}
		target.mu.Unlock()

		_ = p.requestSpecialistRunesWithOptions(context.Background(), champID, "viktor", "维克托", "mid", specialistRunesRequestOptions{
			PlayerIndex:     0,
			Progressive:     true,
			EnemyChampionID: enemyID,
			HasLocked:       true,
			Locked:          true,
		})
		r281WaitUntil(t, "same-matchup remake filter settles", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			sm := target.sameMatchup[enemyID]
			return sm != nil && !sm.running && sm.done
		})

		target.mu.Lock()
		smRows := cloneSpecialistRunes(target.players[0].sameMatchupRunes[enemyID])
		target.mu.Unlock()
		if len(smRows) != 1 || smRows[0].runeMatchID != "KR_3456005" {
			t.Fatalf("expected only normal same-matchup KR_3456005 (skipping remake KR_3456004), got %+v", smRows)
		}
	})
}

// TestR345P11NoDataNeverClaimsEvenAndMinMatchupGames30 验证 R345 P11-1 与 P11-2：
//  1. LaneAdvantage / SoloKillAdvantage 默认值和无法识别名字时为空串("")，绝不默认填 "even"；
//  2. 对位样本 < 30 场或胜率为 0 时，不用于下优劣/均势结论（CombatTips 不得输出「对位势均力敌」「占优」「偏弱势」），
//     但 WinRate 与 Games 仍保留返回供展示。
func TestR345P11NoDataNeverClaimsEvenAndMinMatchupGames30(t *testing.T) {
	provider := newChampionProvider()
	if got := resolveAdvantageSide("", provider, 103, 112); got != "" {
		t.Fatalf("empty advantage label = %q, want empty string", got)
	}
	if got := resolveAdvantageSide("NotARealChampionXYZ", provider, 103, 112); got != "" {
		t.Fatalf("unrecognized advantage label = %q, want empty string", got)
	}
	// 直接复现用例：buildTacticsCombatTips("even", "even", 0, 0, ...) 绝不得输出「对位势均力敌」「占优」「偏弱势」。
	for _, tip := range buildTacticsCombatTips("even", "even", 0, 0, 112, nil) {
		for _, forbidden := range []string{"对位势均力敌", "占优", "偏弱势", "对线弱势"} {
			if strings.Contains(tip, forbidden) {
				t.Fatalf("buildTacticsCombatTips(even,even,0,0) must not emit %q, got tip %q", forbidden, tip)
			}
		}
	}
	for _, tip := range buildTacticsCombatTips("self", "self", 58.0, 29, 112, nil) {
		for _, forbidden := range []string{"对位势均力敌", "占优", "偏弱势", "对线弱势"} {
			if strings.Contains(tip, forbidden) {
				t.Fatalf("buildTacticsCombatTips(games=29<30) must not emit %q, got tip %q", forbidden, tip)
			}
		}
	}

	// 场景 A：对位样本仅 18 场 (<30)，MCP 返回了优势方与 66.7% 胜率 → 保留 WinRate/Games，但不得下优势/均势结论。
	mcpLowSample := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rpcReq struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &rpcReq)
		if rpcReq.Params.Name == "lol_get_champion_synergies" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": `{"data":{"synergies":[]}}`}}},
			})
			return
		}
		guideJSON := `{
			"data": {
				"counters": [{"champion_id": 112, "champion_name": "Viktor", "play": 18, "win": 12}],
				"lane_advantage_champion": "Ahri",
				"lane_solo_kill_advantage_champion": "EVEN"
			}
		}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
		})
	}
	aLow, _, _ := newR338TestApp(t, nil, mcpLowSample)
	recLow := httptest.NewRecorder()
	aLow.handleGameplayTactics(recLow, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid", nil))
	if recLow.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recLow.Code, recLow.Body.String())
	}
	var respLow tacticsResponse
	if err := json.Unmarshal(recLow.Body.Bytes(), &respLow); err != nil {
		t.Fatal(err)
	}
	if respLow.Matchup == nil {
		t.Fatal("expected non-nil matchup")
	}
	if respLow.Matchup.Games != 18 || respLow.Matchup.WinRate != 66.7 {
		t.Fatalf("low-sample matchup must preserve WinRate/Games for display, got %.1f/%d", respLow.Matchup.WinRate, respLow.Matchup.Games)
	}
	if respLow.Matchup.LaneAdvantage != "" || respLow.Matchup.SoloKillAdvantage != "" {
		t.Fatalf("games<30 must leave LaneAdvantage/SoloKillAdvantage empty, got lane=%q solo=%q", respLow.Matchup.LaneAdvantage, respLow.Matchup.SoloKillAdvantage)
	}
	for _, tip := range respLow.Matchup.CombatTips {
		for _, forbidden := range []string{"对位势均力敌", "占优", "偏弱势", "对线弱势"} {
			if strings.Contains(tip, forbidden) {
				t.Fatalf("games<30 combatTips must not contain %q, got %v", forbidden, respLow.Matchup.CombatTips)
			}
		}
	}

	// 场景 B：MCP 失败且无任何对位数据时（games=0, winRate=0），不得输出「对位势均力敌」且 Lane/Solo 必须为空。
	aEmpty, _, mcpEmpty := newR338TestApp(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mcpEmpty.matchupTimeout = 100 * time.Millisecond
	recEmpty := httptest.NewRecorder()
	aEmpty.handleGameplayTactics(recEmpty, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("empty status=%d", recEmpty.Code)
	}
	var respEmpty tacticsResponse
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &respEmpty); err != nil {
		t.Fatal(err)
	}
	if respEmpty.Matchup == nil {
		t.Fatal("expected non-nil fallback matchup")
	}
	if respEmpty.Matchup.LaneAdvantage != "" || respEmpty.Matchup.SoloKillAdvantage != "" {
		t.Fatalf("no-data fallback must leave advantages empty, got %q/%q", respEmpty.Matchup.LaneAdvantage, respEmpty.Matchup.SoloKillAdvantage)
	}
	for _, tip := range respEmpty.Matchup.CombatTips {
		if strings.Contains(tip, "对位势均力敌") || strings.Contains(tip, "占优") || strings.Contains(tip, "偏弱势") {
			t.Fatalf("no-data combatTips must not claim even/advantage, got %v", respEmpty.Matchup.CombatTips)
		}
	}
}

// TestR345P11BootsRequireRealBuildPresenceAndThreshold 验证 R345 P11-3：
// 1. 金克丝只有攻速鞋 3006(900 场, 95%) 时，即使敌方物理 80%+，绝不把 3047 插到第 1；
// 2. 铁板靴 3047 存在但样本不足(<30 场)或选用率过低(<5%)时，绝不提到第 1；
// 3. 铁板靴 3047 / 水银靴 3111 在真实出装里存在且达标(>=30 场且 >=5% 选用率)时，才提到第 1。
func TestR345P11BootsRequireRealBuildPresenceAndThreshold(t *testing.T) {
	heavyAD := analyzeTeamComp([]int64{222}, []int64{157, 238, 119, 266, 64}).Enemy
	if heavyAD.Damage.Physical < 78 {
		t.Fatalf("test setup expected heavy AD >=78%%, got %+v", heavyAD.Damage)
	}
	heavyAPCC := analyzeTeamComp([]int64{103}, []int64{32, 127, 89, 57, 99}).Enemy

	// 1. 复现用例：只有攻速鞋 3006(900 场, 95%) → 绝不硬插 3047。
	jinxBoots := []tacticsItemRecommendation{{ItemIDs: []int64{3006}, WinRate: 52.0, PickRate: 95.0, Games: 900}}
	gotJinx := overlayEnemyBootRules(jinxBoots, heavyAD)
	if len(gotJinx) != 1 || gotJinx[0].ItemIDs[0] != 3006 {
		t.Fatalf("Jinx with only 3006 must NOT get 3047 prepended, got %+v", gotJinx)
	}

	// 2. 存在 3047 但仅 12 场 / 1.5% 选用率（不达标）→ 绝不提到第 1。
	lowSampleBoots := []tacticsItemRecommendation{
		{ItemIDs: []int64{3006}, WinRate: 52.0, PickRate: 95.0, Games: 900},
		{ItemIDs: []int64{3047}, WinRate: 51.0, PickRate: 1.5, Games: 12},
	}
	gotLow := overlayEnemyBootRules(lowSampleBoots, heavyAD)
	if len(gotLow) == 0 || gotLow[0].ItemIDs[0] != 3006 {
		t.Fatalf("low-sample 3047 must NOT be promoted to #1, got %+v", gotLow)
	}

	// 3. 真实出装里存在 3047 且达标(180 场, 18.0%) → 提到第 1 并标 对抗重物伤。
	qualifiedADBoots := []tacticsItemRecommendation{
		{ItemIDs: []int64{3006}, WinRate: 51.0, PickRate: 70.0, Games: 700},
		{ItemIDs: []int64{3047}, WinRate: 53.2, PickRate: 18.0, Games: 180},
	}
	gotQualAD := overlayEnemyBootRules(qualifiedADBoots, heavyAD)
	if len(gotQualAD) == 0 || gotQualAD[0].ItemIDs[0] != itemPlatedSteelcaps || gotQualAD[0].Tag != "对抗重物伤" {
		t.Fatalf("qualified 3047 should be promoted to #1, got %+v", gotQualAD)
	}

	// 4. 水银靴 3111 同样遵守真实出装约束：没有 3111 不硬插，达标 3111 才提到第 1。
	onlySorc := []tacticsItemRecommendation{{ItemIDs: []int64{3020}, WinRate: 52.0, PickRate: 92.0, Games: 800}}
	if gotNoMerc := overlayEnemyBootRules(onlySorc, heavyAPCC); len(gotNoMerc) != 1 || gotNoMerc[0].ItemIDs[0] != 3020 {
		t.Fatalf("champion without 3111 must NOT get Mercury's Treads prepended, got %+v", gotNoMerc)
	}
	qualMerc := []tacticsItemRecommendation{
		{ItemIDs: []int64{3020}, WinRate: 51.0, PickRate: 75.0, Games: 600},
		{ItemIDs: []int64{3111}, WinRate: 53.0, PickRate: 15.0, Games: 120},
	}
	if gotMerc := overlayEnemyBootRules(qualMerc, heavyAPCC); len(gotMerc) == 0 || gotMerc[0].ItemIDs[0] != itemMercurysTreads {
		t.Fatalf("qualified 3111 should be promoted to #1, got %+v", gotMerc)
	}
}

// TestR345P11SituationalItemsOnlyFromRealBuildData 验证 R345 P11-4：
// 针对装备只从该英雄该位置真实出装数据（core、fourth、fifth、sixth）里筛选符合用途的装备，没有就不显示：
// - 金克丝(222) 不推荐破败(3153)；
// - 索拉卡(16) 不推荐兰德里(6653) + 虚空(3135)；
// - 劫(238) 不推荐斯特拉克(3053)。
func TestR345P11SituationalItemsOnlyFromRealBuildData(t *testing.T) {
	// 敌方同时具备：>=2 坦克(赛恩14, 奥恩516)、>=2 强回复(剑魔266, 贝蕾亚233)、>=2 突进(剑魔266, 贝蕾亚233)
	enemyQuery := "14,516,266,233,119"

	runCase := func(t *testing.T, champID int64, pos string, coreIDs []int64, depthItems map[int][]int64) tacticsResponse {
		t.Helper()
		coreJSON, _ := json.Marshal([]map[string]any{{"ids": coreIDs, "play": 500, "win": 270, "pick_rate": 0.6}})
		guideText := fmt.Sprintf(`{"data":{"counters":[{"champion_id":119,"champion_name":"Draven","play":400,"win":210}],"core_items":%s,"boots":[{"ids":[3006],"play":900,"win":470,"pick_rate":0.95}]}}`, string(coreJSON))
		mcpHandler := func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var rpcReq struct {
				Params struct {
					Name string `json:"name"`
				} `json:"params"`
			}
			_ = json.Unmarshal(body, &rpcReq)
			text := guideText
			if rpcReq.Params.Name == "lol_get_champion_synergies" {
				text = `{"data":{"synergies":[]}}`
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": text}}},
			})
		}
		a, provider, _ := newR338TestApp(t, nil, mcpHandler)
		if len(depthItems) > 0 {
			// 注入 OP.GG 4/5/6 件真实出装缓存（v3|opgg-depth|...），验证针对装备可从 fourth/fifth/sixth 提取。
			slug := strings.ToLower(championOPGGSlug(bundledChampionDataDragonKeys[champID]))
			var parts []string
			for _, d := range []int{4, 5, 6} {
				rows := make([]map[string]any, 0, len(depthItems[d]))
				for _, id := range depthItems[d] {
					rows = append(rows, map[string]any{"ids": []int64{id}, "play": 300, "win": 162, "pick_rate": 0.25})
				}
				if len(rows) > 0 {
					b, _ := json.Marshal(rows)
					parts = append(parts, fmt.Sprintf(`"depth_%d_item_rows":%s`, d, string(b)))
				}
			}
			rawDepth := []byte("{" + strings.Join(parts, ",") + "}")
			now := time.Now()
			depthKey := opggDepthCacheKey(slug, pos, "emerald_plus", "16.24", now)
			provider.cache.mu.Lock()
			provider.cache.entries[depthKey] = championCacheEnvelope{
				Schema: championCacheSchema, Key: depthKey, FetchedAt: now, ExpiresAt: now.Add(time.Hour), StaleUntil: now.Add(2 * time.Hour), Data: rawDepth,
			}
			provider.cache.mu.Unlock()
		}

		reqURL := fmt.Sprintf("/api/gameplay/tactics?championId=%d&enemyChampionId=119&position=%s&enemyChampionIds=%s", champID, pos, enemyQuery)
		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. 金克丝(222)：真实出装只有暴击装+多米尼克(3036)+守护天使(3026)，没有破败(3153) → 绝不推荐破败。
	jinxResp := runCase(t, 222, "adc", []int64{3032, 3031, 3085}, map[int][]int64{4: {3036}, 5: {3026}})
	jinxIDs := flattenSituationalItemIDs(jinxResp.Matchup.SituationalItems)
	if jinxIDs[itemBladeOfRuinedKing] {
		t.Fatalf("Jinx(222) must NOT recommend BORK(3153), got %+v", jinxResp.Matchup.SituationalItems)
	}
	if !jinxIDs[itemLordDominiksRegards] || !jinxIDs[itemGuardianAngel] {
		t.Fatalf("Jinx(222) should recommend real build items 3036 & 3026, got %+v", jinxResp.Matchup.SituationalItems)
	}

	// 2. 索拉卡(16)：真实出装只有软辅装，没有兰德里(6653)与虚空(3135) → 绝不推荐兰德里+虚空。
	sorakaResp := runCase(t, 16, "support", []int64{6617, 3107, 3504}, map[int][]int64{4: {3222}})
	sorakaIDs := flattenSituationalItemIDs(sorakaResp.Matchup.SituationalItems)
	if sorakaIDs[itemLiandrysTorment] || sorakaIDs[itemVoidStaff] {
		t.Fatalf("Soraka(16) must NOT recommend Liandry(6653) or Void Staff(3135), got %+v", sorakaResp.Matchup.SituationalItems)
	}

	// 3. 劫(238)：真实出装只有穿甲装+赛瑞尔达(6694)+夜之锋刃(3814)，没有斯特拉克(3053) → 绝不推荐斯特拉克。
	zedResp := runCase(t, 238, "mid", []int64{3142, 6694, 6696}, map[int][]int64{4: {3814}})
	zedIDs := flattenSituationalItemIDs(zedResp.Matchup.SituationalItems)
	if zedIDs[itemSteraksGage] {
		t.Fatalf("Zed(238) must NOT recommend Sterak(3053), got %+v", zedResp.Matchup.SituationalItems)
	}
	if !zedIDs[3814] {
		t.Fatalf("Zed(238) should recommend real defensive item Edge of Night(3814), got %+v", zedResp.Matchup.SituationalItems)
	}
}

// TestR345P11TeamDamageRealHistoryFirstAndSupportDownweight 验证 R345 P11-5：
// 1. 优先从本机已下载缓存的战绩里读取该玩家该英雄最近对局的真实物理/法术/真实伤害（至少 5 场且字段存在），按实际总伤害占比加权计算，不新增网络请求；
// 2. 无足够真实战绩（<5 场或无字段）时回退内置固定表，且按位置降低辅助(support)权重，不再五人等权平均。
func TestR345P11TeamDamageRealHistoryFirstAndSupportDownweight(t *testing.T) {
	t.Run("real_cached_damage_overrides_fixed_table_when_5_plus_games", func(t *testing.T) {
		a, _, _ := newR338TestApp(t, nil, nil)
		a.historyGames = newHistoryGameCache()

		// 当前实时快照：我方 ADC 图奇(29, 默认固定表 78% 物伤) + 辅助索拉卡(16)。
		a.liveSnapshots.mu.Lock()
		a.liveSnapshots.response = gameplayLiveResponse{
			Phase: "InProgress",
			Players: []gameplayLivePlayer{
				{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-ap-twitch"}, IsAlly: true, ChampionID: 29, Position: "adc"},
				{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-soraka"}, IsAlly: true, ChampionID: 16, Position: "support"},
			},
		}
		a.liveSnapshots.mu.Unlock()

		// 写入 5 场本机缓存战绩：该玩家玩 AP 图奇，每场 2000 物理 / 18000 法术 / 2000 真实（总 22000）；
		// 索拉卡每场 500 物理 / 4500 法术 / 0 真实（总 5000）。
		nowMS := time.Now().UnixMilli()
		for i := 0; i < 5; i++ {
			rawGame, _ := json.Marshal(map[string]any{
				"gameId":       int64(90001 + i),
				"gameCreation": nowMS - int64(i)*3600_000,
				"gameDuration": int64(1800),
				"participants": []map[string]any{
					{
						"puuid":                          "puuid-ap-twitch",
						"championId":                     29,
						"physicalDamageDealtToChampions": 2000,
						"magicDamageDealtToChampions":    18000,
						"trueDamageDealtToChampions":     2000,
					},
					{
						"puuid":                          "puuid-soraka",
						"championId":                     16,
						"physicalDamageDealtToChampions": 500,
						"magicDamageDealtToChampions":    4500,
						"trueDamageDealtToChampions":     0,
					},
				},
			})
			a.historyGames.put(historyGameValue{
				key:      historyGameKey(dataSourceSGP, "HN1", int64(90001+i)),
				data:     rawGame,
				complete: true,
			})
		}

		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=29&position=adc&allyChampionIds=29,16", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.TeamAnalysis == nil {
			t.Fatal("expected TeamAnalysis")
		}
		// 实际总伤害 = (2000+500)=2500 物 / (18000+4500)=22500 法 / 2000 真 → 法伤应约 83%（固定表会把图奇算成 78% 物伤，导致整体物伤 ~43%！）
		if resp.TeamAnalysis.Ally.Damage.Magic < 75 {
			t.Fatalf("expected AP Twitch real cached history to drive magic >= 75%%, got %+v", resp.TeamAnalysis.Ally.Damage)
		}
		if resp.TeamAnalysis.Ally.Damage.Physical > 20 {
			t.Fatalf("expected AP Twitch real cached history physical <= 20%%, got %+v", resp.TeamAnalysis.Ally.Damage)
		}
	})

	t.Run("fewer_than_5_cached_games_falls_back_to_fixed_table", func(t *testing.T) {
		a, _, _ := newR338TestApp(t, nil, nil)
		a.historyGames = newHistoryGameCache()
		a.liveSnapshots.mu.Lock()
		a.liveSnapshots.response = gameplayLiveResponse{
			Phase: "InProgress",
			Players: []gameplayLivePlayer{
				{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-ap-twitch-4"}, IsAlly: true, ChampionID: 29, Position: "adc"},
			},
		}
		a.liveSnapshots.mu.Unlock()
		nowMS := time.Now().UnixMilli()
		for i := 0; i < 4; i++ {
			rawGame, _ := json.Marshal(map[string]any{
				"gameId":       int64(91001 + i),
				"gameCreation": nowMS - int64(i)*3600_000,
				"gameDuration": int64(1800),
				"participants": []map[string]any{{
					"puuid":                          "puuid-ap-twitch-4",
					"championId":                     29,
					"physicalDamageDealtToChampions": 1000,
					"magicDamageDealtToChampions":    19000,
					"trueDamageDealtToChampions":     0,
				}},
			})
			a.historyGames.put(historyGameValue{key: historyGameKey(dataSourceSGP, "HN1", int64(91001+i)), data: rawGame, complete: true})
		}
		analysis := a.analyzeTeamCompForApp(29, 0, "adc", []int64{29}, nil)
		// 仅 4 场 (<5) → 回退固定表，图奇物理伤害占比应回到 78%。
		if analysis.Ally.Damage.Physical != 78 {
			t.Fatalf("4 cached games (<5) must fallback to fixed table (78%% physical), got %+v", analysis.Ally.Damage)
		}
	})

	t.Run("riot_participant_roundtrip_putSGP_and_matchDisk_preserves_damage_fields", func(t *testing.T) {
		a, provider, _ := newR338TestApp(t, nil, nil)
		a.historyGames = newHistoryGameCache()
		a.riot = newRiotProviderWithCaches(provider, newRiotMatchDiskCache(provider), nil)
		defer a.riot.closeSpecialistState()

		a.liveSnapshots.mu.Lock()
		a.liveSnapshots.response = gameplayLiveResponse{
			Phase: "InProgress",
			Players: []gameplayLivePlayer{
				{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-sgp-ap"}, IsAlly: true, ChampionID: 29, Position: "adc"},
				{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-riot-ad"}, IsAlly: false, ChampionID: 81, Position: "adc"},
			},
		}
		a.liveSnapshots.mu.Unlock()

		nowMS := time.Now().UnixMilli()
		// 1. 通过标准 riotMatchInfo 反序列化 + historyGameCache.putSGP 落缓存，验证三类伤害字段经 struct 序列化后不丢失。
		for i := 0; i < 5; i++ {
			rawSGP := fmt.Sprintf(`{"gameId":%d,"gameCreation":%d,"gameDuration":1800,"participants":[{"participantId":1,"puuid":"puuid-sgp-ap","championId":29,"physicalDamageDealtToChampions":1500,"magicDamageDealtToChampions":17500,"trueDamageDealtToChampions":1000}]}`,
				95001+i, nowMS-int64(i)*3600_000)
			var info riotMatchInfo
			if err := json.Unmarshal([]byte(rawSGP), &info); err != nil {
				t.Fatalf("unmarshal riotMatchInfo err = %v", err)
			}
			a.historyGames.putSGP("HN1", &info)
		}
		// 2. 通过标准 riotMatch 反序列化 + persistRiotMatch 落盘并回读进 matchDisk 内存缓存，验证三类伤害字段完整可读。
		for i := 0; i < 5; i++ {
			mid := fmt.Sprintf("KR_%d", 96001+i)
			rawRiot := fmt.Sprintf(`{"metadata":{"matchId":%q},"info":{"gameId":%d,"gameCreation":%d,"gameDuration":1900,"participants":[{"participantId":1,"puuid":"puuid-riot-ad","championId":81,"physicalDamageDealtToChampions":2000,"magicDamageDealtToChampions":16000,"trueDamageDealtToChampions":2000}]}}`,
				mid, 96001+i, nowMS-int64(i)*3600_000)
			var m riotMatch
			if err := json.Unmarshal([]byte(rawRiot), &m); err != nil {
				t.Fatalf("unmarshal riotMatch err = %v", err)
			}
			key := "riot-match-v4|" + mid
			a.riot.persistRiotMatch(key, &m)
			env, err := a.riot.matchDisk.readDisk(key)
			if err != nil {
				t.Fatalf("readDisk(%s) err = %v", key, err)
			}
			a.riot.matchDisk.mu.Lock()
			a.riot.matchDisk.storeMemoryLocked(key, env)
			a.riot.matchDisk.mu.Unlock()
		}

		analysis := a.analyzeTeamCompForApp(29, 81, "adc", []int64{29}, []int64{81})
		if analysis.Ally.Damage.Magic < 80 {
			t.Fatalf("expected putSGP roundtrip AP Twitch magic >= 80%%, got %+v", analysis.Ally.Damage)
		}
		if analysis.Enemy.Damage.Magic < 75 {
			t.Fatalf("expected persistRiotMatch roundtrip AP Ezreal magic >= 75%%, got %+v", analysis.Enemy.Damage)
		}
	})

	t.Run("table_fallback_downweights_support", func(t *testing.T) {
		// 4 个纯物伤主力：盖伦(86, 74%)、盲僧(64, 84%)、劫(238, 92%)、金克丝(222, 94%) + 1 个纯法伤辅助索拉卡(16, 8% 物 / 90% 法)。
		// 五人等权平均物伤 = (74+84+92+94+8)/5 = 70.4% (< 75%)；
		// 辅助降权 (0.45) 后物伤 = (74+84+92+94+8*0.45)/4.45 = 78.1% (>= 77%)！
		summary := summarizeTeamSide([]int64{86, 64, 238, 222, 16})
		if summary.Damage.Physical < 76 {
			t.Fatalf("support downweight should keep 4-AD + Soraka physical >= 76%% (not equal-weight ~70%%), got %+v", summary.Damage)
		}
	})

	t.Run("lcu_participant_json_roundtrip_preserves_damage_fields", func(t *testing.T) {
		// 验证生产 LCU/SGP JSON 反序列化到 lcuParticipant.Stats 并重新序列化后，三类伤害字段完整保留供 P11-5 缓存读取。
		raw := []byte(`{"championId":81,"participantId":1,"teamId":100,"stats":{"totalDamageDealtToChampions":26000,"physicalDamageDealtToChampions":5200,"magicDamageDealtToChampions":19500,"trueDamageDealtToChampions":1300}}`)
		var part lcuParticipant
		if err := json.Unmarshal(raw, &part); err != nil {
			t.Fatalf("unmarshal lcuParticipant: %v", err)
		}
		phys := historyIntValue(part.Stats.PhysicalDamageDealtToChampions)
		magic := historyIntValue(part.Stats.MagicDamageDealtToChampions)
		trueDmg := historyIntValue(part.Stats.TrueDamageDealtToChampions)
		if phys == nil || *phys != 5200 || magic == nil || *magic != 19500 || trueDmg == nil || *trueDmg != 1300 {
			t.Fatalf("lcuParticipant.Stats lost damage breakdown fields: %+v", part.Stats)
		}
		roundtrip, err := json.Marshal(part)
		if err != nil {
			t.Fatalf("marshal lcuParticipant: %v", err)
		}
		if !strings.Contains(string(roundtrip), `"physicalDamageDealtToChampions":5200`) ||
			!strings.Contains(string(roundtrip), `"magicDamageDealtToChampions":19500`) ||
			!strings.Contains(string(roundtrip), `"trueDamageDealtToChampions":1300`) {
			t.Fatalf("lcuParticipant roundtrip JSON missing damage breakdown: %s", string(roundtrip))
		}
	})
}

// TestR345P11UnrecordedChampionSkippedAndFullRosterCoverage 验证 R345 P11-6：
// 1. 固定表未收录的英雄不再按 50/50 计入，改为直接跳过不参与比例计算；
// 2. 当前版本全部内置英雄（bundledChampionNames / bundledChampionDataDragonKeys / championLanePriors）均已收录进 championCombatProfiles。
func TestR345P11UnrecordedChampionSkippedAndFullRosterCoverage(t *testing.T) {
	// 1. 未收录英雄 99999 必须跳过，不能把金克丝(94/4/2) 稀释成 72/27/1。
	jinxOnly := summarizeTeamSide([]int64{222})
	jinxPlusUnknown := summarizeTeamSide([]int64{222, 99999})
	if jinxPlusUnknown.Damage != jinxOnly.Damage {
		t.Fatalf("unrecorded champion 99999 diluted damage split: withUnknown=%+v vs jinxOnly=%+v", jinxPlusUnknown.Damage, jinxOnly.Damage)
	}
	unknownOnly := summarizeTeamSide([]int64{99999})
	if unknownOnly.Damage.Physical != 0 || unknownOnly.Damage.Magic != 0 || unknownOnly.Damage.True != 0 {
		t.Fatalf("only unrecorded champion must yield 0/0/0 (not 50/50), got %+v", unknownOnly.Damage)
	}

	// 2. 遍历全部内置英雄全集，确保无一遗漏。
	allIDs := map[int64]string{}
	for id, name := range bundledChampionNames() {
		allIDs[id] = name
	}
	for id, key := range bundledChampionDataDragonKeys {
		if allIDs[id] == "" {
			allIDs[id] = key
		}
	}
	for id := range championLanePriors {
		if allIDs[id] == "" {
			allIDs[id] = strconv.FormatInt(id, 10)
		}
	}
	for id, label := range allIDs {
		prof, ok := championCombatProfileFor(id)
		if !ok {
			t.Errorf("championCombatProfiles 缺少内置英雄 %d (%s)", id, label)
			continue
		}
		if prof.PhysicalPct < 0 || prof.MagicPct < 0 || prof.TruePct < 0 || prof.PhysicalPct+prof.MagicPct+prof.TruePct != 100 {
			t.Errorf("英雄 %d (%s) 伤害配置非法: %+v", id, label, prof)
		}
	}

	_ = url.Values{}
}
