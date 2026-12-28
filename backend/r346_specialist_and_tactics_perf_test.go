package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR346P4SpecialistOffRoleImmediateDisplayAndCap20 验证 R346 P4-1/2：
// 前 10 场内一旦在首批并发 3 场中发现同英雄异位合格对局，立即拉取时间线并发布展示（标出实际位置与 offRole=true，pending=false），
// 不必等扫完 20/50 场；后台继续在剩余额度内查找同位置，最多读 20 场详情后干净收敛。
func TestR346P4SpecialistOffRoleImmediateDisplayAndCap20(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()

	matchIDs := make([]string, 50)
	for i := range matchIDs {
		matchIDs[i] = fmt.Sprintf("KR_3461%03d", i+1)
	}
	var detailCalls atomic.Int32
	var idsCalls atomic.Int32
	batch2Gate := make(chan struct{})
	var releaseOnce sync.Once
	releaseBatch2 := func() { releaseOnce.Do(func() { close(batch2Gate) }) }
	t.Cleanup(releaseBatch2)

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "OffFast", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "200", WinRate: 60},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-offfast","gameName":"OffFast","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			idsCalls.Add(1)
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			// 阻塞第 4 场及以后的详情，证明首批 3 场返回后异位对局即可立即发布展示。
			if mid != "KR_3461001" && mid != "KR_3461002" && mid != "KR_3461003" {
				select {
				case <-batch2Gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			detailCalls.Add(1)
			if mid == "KR_3461002" {
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-offfast", champID, 5, "jungle", baseMS-time.Hour.Milliseconds(), 1850, true, false))
			}
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-offfast", 1, 99, "mid", baseMS, 1800, true, false))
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
		return rankScoreEntry{known: true, tier: "challenger"}
	}

	type runeRespItem struct {
		Position string `json:"position"`
		OffRole  bool   `json:"offRole"`
	}
	type respPayload struct {
		Players            []specialistPlayerView `json:"players"`
		Runes              []runeRespItem         `json:"runes"`
		Pending            bool                   `json:"pending"`
		SameMatchupPending bool                   `json:"sameMatchupPending"`
		Revision           int64                  `json:"revision"`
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

	// 启动渐进扫描，然后通过 since=0 长轮询等待首批异位发布。
	_ = doReq("championId=64&position=mid&progressive=1&player=0&locked=1")
	firstDone := make(chan respPayload, 1)
	go func() {
		firstDone <- doReq("championId=64&position=mid&progressive=1&complete=1&player=0&locked=1&since=0")
	}()

	var first respPayload
	select {
	case first = <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("off-role match in first 3 details did not publish immediately while batch 2 was gated (details=%d)", detailCalls.Load())
	}

	if len(first.Runes) != 1 || first.Runes[0].Position != "jungle" || !first.Runes[0].OffRole {
		t.Fatalf("expected immediate off-role jungle rune, got %+v", first.Runes)
	}
	if first.Pending {
		t.Fatalf("off-role immediate display must keep pending=false (no tail skeleton), got pending=true")
	}
	if !first.SameMatchupPending {
		t.Fatalf("expected background refinement signal (sameMatchupPending=true) while searching remaining quota")
	}
	if got := detailCalls.Load(); got > 3 {
		t.Fatalf("expected immediate display within first 3 details, got %d", got)
	}

	// 放行后续批次，长轮询应收敛到 pending=false & sameMatchupPending=false，且总详情 <= 20、/ids 仅 1 次。
	releaseBatch2()
	curRev := first.Revision
	var final respPayload
	for round := 0; round < 10; round++ {
		resp := doReq(fmt.Sprintf("championId=64&position=mid&progressive=1&complete=1&player=0&locked=1&since=%d", curRev))
		final = resp
		if resp.Pending {
			t.Fatalf("round %d regressed pending=true while off-role already shown", round)
		}
		if resp.Revision > curRev {
			curRev = resp.Revision
		}
		if !resp.Pending && !resp.SameMatchupPending {
			break
		}
	}
	if final.Pending || final.SameMatchupPending {
		t.Fatalf("expected convergence pending=false sameMatchupPending=false, got %+v", final)
	}
	if got := detailCalls.Load(); got > 20 {
		t.Fatalf("total detail calls = %d, want <= 20", got)
	}
	if idsCalls.Load() != 1 {
		t.Fatalf("/ids calls = %d, want 1", idsCalls.Load())
	}
	t.Logf("R346 P4 off-role immediate: detail_calls=%d ids_calls=%d", detailCalls.Load(), idsCalls.Load())
}

// TestR346P4SpecialistOnRoleFoundAt15PrependsWithoutSkeleton 验证 R346 P4-1/2：
// 第 2 场为异位（时间更新）、第 15 场为同位置（时间更旧）：
// 1. 首批即显示异位且 pending=false；
// 2. 10 场之后仍以并发 3 扫描；
// 3. 第 15 场找到同位置后插入排在异位前面，且全程不再出现 pending=true 骨架屏，总详情 <= 20。
func TestR346P4SpecialistOnRoleFoundAt15PrependsWithoutSkeleton(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()

	matchIDs := make([]string, 50)
	for i := range matchIDs {
		matchIDs[i] = fmt.Sprintf("KR_3462%03d", i+1)
	}
	var detailCalls atomic.Int32
	var post10InFlight, post10MaxInFlight atomic.Int32
	post10Both := make(chan struct{})
	var post10Once sync.Once
	batch2Gate := make(chan struct{})
	var releaseOnce sync.Once
	releaseBatch2 := func() { releaseOnce.Do(func() { close(batch2Gate) }) }
	t.Cleanup(releaseBatch2)

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "OnRole15", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1450 LP", Games: "210", WinRate: 61},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-on15","gameName":"OnRole15","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if mid != "KR_3462001" && mid != "KR_3462002" && mid != "KR_3462003" {
				select {
				case <-batch2Gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			// 统计第 13~15 场的并行度，验证 10 场之后不再退化为串行 1。
			if mid == "KR_3462013" || mid == "KR_3462014" || mid == "KR_3462015" {
				cur := post10InFlight.Add(1)
				for {
					prev := post10MaxInFlight.Load()
					if cur <= prev || post10MaxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur >= 2 {
					post10Once.Do(func() { close(post10Both) })
				}
				select {
				case <-post10Both:
				case <-time.After(150 * time.Millisecond):
				}
				post10InFlight.Add(-1)
			}
			detailCalls.Add(1)
			switch mid {
			case "KR_3462002":
				// 异位且对局时间更新（baseMS - 1h）
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-on15", champID, 5, "jungle", baseMS-time.Hour.Milliseconds(), 1850, true, false))
			case "KR_3462015":
				// 同位置且对局时间更旧（baseMS - 15h），仍必须插到异位前面。
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-on15", champID, 103, "mid", baseMS-15*time.Hour.Milliseconds(), 1900, true, false))
			default:
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-on15", 1, 99, "mid", baseMS, 1800, true, false))
			}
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
		return rankScoreEntry{known: true, tier: "challenger"}
	}

	type runeRespItem struct {
		Key      string `json:"key"`
		Position string `json:"position"`
		OffRole  bool   `json:"offRole"`
	}
	type respPayload struct {
		Runes              []runeRespItem `json:"runes"`
		Pending            bool           `json:"pending"`
		SameMatchupPending bool           `json:"sameMatchupPending"`
		Revision           int64          `json:"revision"`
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

	_ = doReq("championId=64&position=mid&progressive=1&player=0&locked=1")
	first := doReq("championId=64&position=mid&progressive=1&complete=1&player=0&locked=1&since=0")
	if len(first.Runes) != 1 || first.Runes[0].Position != "jungle" || !first.Runes[0].OffRole || first.Pending {
		t.Fatalf("unexpected immediate off-role snapshot: %+v", first)
	}
	offRoleKey := first.Runes[0].Key

	releaseBatch2()
	curRev := first.Revision
	var final respPayload
	for round := 0; round < 10; round++ {
		resp := doReq(fmt.Sprintf("championId=64&position=mid&progressive=1&complete=1&player=0&locked=1&since=%d", curRev))
		final = resp
		if resp.Pending {
			t.Fatalf("round %d showed pending=true after off-role was already displayed", round)
		}
		if resp.Revision > curRev {
			curRev = resp.Revision
		}
		if !resp.Pending && !resp.SameMatchupPending {
			break
		}
	}
	if len(final.Runes) != 2 {
		t.Fatalf("expected 2 runes (on-role prepended ahead of off-role), got %+v", final.Runes)
	}
	if final.Runes[0].Position != "mid" || final.Runes[0].OffRole {
		t.Fatalf("expected on-role mid rune first, got %+v", final.Runes)
	}
	if final.Runes[1].Position != "jungle" || !final.Runes[1].OffRole || final.Runes[1].Key != offRoleKey {
		t.Fatalf("expected existing off-role jungle rune second with stable key %q, got %+v", offRoleKey, final.Runes)
	}
	if post10MaxInFlight.Load() < 2 {
		t.Fatalf("expected post-10 concurrency >= 2 (concurrency=3), got maxInFlight=%d", post10MaxInFlight.Load())
	}
	if got := detailCalls.Load(); got > 20 {
		t.Fatalf("expected total detail calls <= 20, got %d", got)
	}
	t.Logf("R346 P4 on-role@15: detail_calls=%d post10_max_in_flight=%d", detailCalls.Load(), post10MaxInFlight.Load())
}

// TestR346P4SpecialistTenEmptyPlayersCap40AndNoEmptyTabs 验证 R346 P4-2/3：
// 1. 榜单 10 位选手均未玩过目标英雄时，换人合计总详情严格 <= 40，不触发限流风暴，且空选手不显示页签（保持空态）；
// 2. 部分选手有样本、部分选手触顶为空时，仅保留有样本的选手页签，空选手从 players 列表中剔除。
func TestR346P4SpecialistTenEmptyPlayersCap40AndNoEmptyTabs(t *testing.T) {
	t.Run("all_10_empty_stops_at_40_and_hides_empty_tabs", func(t *testing.T) {
		t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
		const champID int64 = 64
		baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()

		board := make([]championTopPlayer, 10)
		for i := 0; i < 10; i++ {
			board[i] = championTopPlayer{
				Name:    fmt.Sprintf("EmptyTenP%d", i),
				Tagline: "KR1",
				Tier:    "CHALLENGER 1",
				LP:      fmt.Sprintf("%d LP", 1500-i*20),
				Games:   "150",
				WinRate: 58,
			}
		}
		var detailCalls atomic.Int32
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggMCPHost:
				return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(board...))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/riot/account/v1/accounts/by-riot-id/"), "/")
				name := parts[0]
				return specialistTestResponse(r, http.StatusOK, fmt.Sprintf(`{"puuid":"puuid-%s","gameName":%q,"tagLine":"KR1"}`, name, name))
			case strings.HasSuffix(r.URL.Path, "/ids"):
				puuid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/lol/match/v5/matches/by-puuid/"), "/ids")
				ids := make([]string, 50)
				for i := range ids {
					ids[i] = fmt.Sprintf("KR_%s_%02d", puuid, i+1)
				}
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
				detailCalls.Add(1)
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				puuid := strings.TrimPrefix(mid[:strings.LastIndex(mid, "_")], "KR_")
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, puuid, 1, 99, "mid", baseMS, 1800, true, false))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "LeeSin", Slug: "leesin", NameZH: "李青"}
		p.champions.mu.Unlock()

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1&player=0&locked=1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Players []specialistPlayerView       `json:"players"`
			Runes   []gameplayRecommendationRune `json:"runes"`
			Reason  string                       `json:"reason"`
			Pending bool                         `json:"pending"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if got := detailCalls.Load(); got == 0 || got > 40 {
			t.Fatalf("10 empty players total detail calls = %d, want in (0, 40]", got)
		}
		if len(resp.Runes) != 0 {
			t.Fatalf("expected 0 runes for 10 empty players, got %d", len(resp.Runes))
		}
		if len(resp.Players) != 0 {
			t.Fatalf("expected 0 empty player tabs when all players exhausted, got %+v", resp.Players)
		}
		if resp.Pending {
			t.Fatalf("expected pending=false after exhaustion")
		}
		t.Logf("R346 P4 10-empty-players: detail_calls=%d players_tabs=%d", detailCalls.Load(), len(resp.Players))
	})

	t.Run("mixed_ready_and_empty_hides_only_empty_player_tab", func(t *testing.T) {
		t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
		const champID int64 = 64
		baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggMCPHost:
				return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "GoodP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1500 LP", Games: "200", WinRate: 62},
					championTopPlayer{Name: "EmptyP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "180", WinRate: 58},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/GoodP0/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-good-p0","gameName":"GoodP0","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/EmptyP1/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-empty-p1","gameName":"EmptyP1","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				if strings.Contains(r.URL.Path, "puuid-good-p0") {
					return specialistTestResponse(r, http.StatusOK, `["KR_G0_1","KR_G0_2"]`)
				}
				return specialistTestResponse(r, http.StatusOK, `["KR_E1_1","KR_E1_2","KR_E1_3"]`)
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_G0_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-good-p0", champID, 103, "mid", baseMS, 1800, true, false))
			case strings.Contains(r.URL.Path, "/matches/KR_E1_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-empty-p1", 1, 99, "mid", baseMS, 1800, true, false))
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
			return rankScoreEntry{known: true, tier: "challenger"}
		}

		// 隔离后台预取，分别主动扫描 P0（有样本）和 P1（无样本）。
		target := p.getOrCreateSpecialistTarget(specialistRuneKey(champID, "mid"), champID, "leesin", "李青", "mid")
		target.mu.Lock()
		target.bgRunning = true
		target.mu.Unlock()

		rec0 := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec0, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1&player=0&locked=1", nil))
		rec1 := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1&player=1&locked=1", nil))

		var resp struct {
			Players []specialistPlayerView `json:"players"`
		}
		if err := json.Unmarshal(rec1.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Players) != 1 || resp.Players[0].PlayerName != "GoodP0" {
			t.Fatalf("expected only GoodP0 tab after EmptyP1 exhausted, got %+v", resp.Players)
		}
	})
}

// TestR346P4SpecialistLocalIndexSkipsNonTargetWithoutCountingCap 验证 R346 P4-2：
// 本地小索引中已知非目标英雄或 Excluded 的对局直接跳过，不计入单人 20 场上限，也不计入换人 40 场总上限。
func TestR346P4SpecialistLocalIndexSkipsNonTargetWithoutCountingCap(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()

	matchIDs := make([]string, 50)
	for i := range matchIDs {
		matchIDs[i] = fmt.Sprintf("KR_3463%03d", i+1)
	}
	var detailCalls atomic.Int32
	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "IdxSkip", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "200", WinRate: 60},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-idxskip","gameName":"IdxSkip","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			detailCalls.Add(1)
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			// 第 35 场（跳过前 17 场本地索引后的第 18 场真实详情）才是目标英雄 64 同位置合格对局。
			if mid == "KR_3463035" {
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-idxskip", champID, 103, "mid", baseMS, 1850, true, false))
			}
			return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-idxskip", 1, 99, "mid", baseMS, 1800, true, false))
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
		return rankScoreEntry{known: true, tier: "challenger"}
	}

	// 预置前 15 场为其他英雄(1)，第 16~17 场为目标英雄但 Excluded=true（重开/极短局）。
	for i := 0; i < 15; i++ {
		p.storeSpecialistMatchIndexEntry(matchIDs[i], "puuid-idxskip", 1, "mid", 99, false)
	}
	p.storeSpecialistMatchIndexEntry(matchIDs[15], "puuid-idxskip", champID, "mid", 99, true)
	p.storeSpecialistMatchIndexEntry(matchIDs[16], "puuid-idxskip", champID, "mid", 99, true)

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1&player=0&locked=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Runes []gameplayRecommendationRune `json:"runes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Runes) != 1 {
		t.Fatalf("expected match #35 found after 17 local-index skips (only 18 real detail reads), got runes=%d details=%d", len(resp.Runes), detailCalls.Load())
	}
	if got := detailCalls.Load(); got > 20 {
		t.Fatalf("real detail calls = %d, want <= 20 (indexed skips must not consume cap)", got)
	}
	t.Logf("R346 P4 index-skip: skipped=17 real_detail_calls=%d", detailCalls.Load())
}

// TestR346P4SpecialistFiltersRemakeEarlySurrenderAndShortInOffRoleAndOnRole 验证 R346 P4-4：
// 异位秒出与同位置补齐均严格过滤重开、提前投降与 <5m 极短局。
func TestR346P4SpecialistFiltersRemakeEarlySurrenderAndShortInOffRoleAndOnRole(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r346-test")
	const champID int64 = 64
	baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	matchIDs := make([]string, 16)
	for i := range matchIDs {
		matchIDs[i] = fmt.Sprintf("KR_3464%03d", i+1)
	}

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggMCPHost:
			return specialistTestResponse(r, http.StatusServiceUnavailable, `{}`)
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "FilterAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "200", WinRate: 60},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-filter","gameName":"FilterAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(matchIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			switch mid {
			case "KR_3464001":
				// 异位提前投降重开 -> 过滤
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", champID, 5, "jungle", baseMS, 180, true, true))
			case "KR_3464002":
				// 异位 <300s 极短局 -> 过滤
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", champID, 5, "jungle", baseMS-time.Hour.Milliseconds(), 240, true, false))
			case "KR_3464003":
				// 合格异位局 -> 秒出
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", champID, 5, "jungle", baseMS-2*time.Hour.Milliseconds(), 1800, true, false))
			case "KR_3464013":
				// 同位置 <300s 极短局 -> 过滤
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", champID, 103, "mid", baseMS-12*time.Hour.Milliseconds(), 210, true, false))
			case "KR_3464014":
				// 合格同位置局 -> 插到异位前面
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", champID, 103, "mid", baseMS-13*time.Hour.Milliseconds(), 1900, true, false))
			default:
				return specialistTestResponse(r, http.StatusOK, r345MatchBody(mid, "puuid-filter", 1, 99, "mid", baseMS, 1800, true, false))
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
		Progressive: true,
		Complete:    true,
		HasLocked:   true,
		Locked:      true,
	})
	if len(res.Runes) != 2 {
		t.Fatalf("expected 2 valid runes (on-role #14 + off-role #3), got %d: %+v", len(res.Runes), res.Runes)
	}
	if res.Runes[0].runeMatchID != "KR_3464014" || res.Runes[0].Position != "mid" {
		t.Fatalf("expected valid on-role KR_3464014 first, got %+v", res.Runes[0])
	}
	if res.Runes[1].runeMatchID != "KR_3464003" || res.Runes[1].Position != "jungle" {
		t.Fatalf("expected valid off-role KR_3464003 second, got %+v", res.Runes[1])
	}
}

// legacyLookupCachedPlayerChampionDamageForTest 保留改造前逐人遍历并反复 json.Unmarshal 全部缓存的基线实现，
// 用于 512 场 × 10 人结果 100% 一致性核对与真实耗时基准对比。
func legacyLookupCachedPlayerChampionDamageForTest(a *app, playerRef string, championID int64) (playerChampionRealDamage, bool) {
	playerRef = strings.TrimSpace(playerRef)
	if a == nil || playerRef == "" || championID <= 0 {
		return playerChampionRealDamage{}, false
	}
	type sample struct {
		gameID    int64
		createdAt int64
		phys      int
		magic     int
		trueDmg   int
	}
	seenGames := make(map[int64]bool, 32)
	samples := make([]sample, 0, 20)
	addSample := func(gameID, createdAt, duration int64, earlySurrender bool, phys, magic, trueDmg *int) {
		if earlySurrender || (duration > 0 && duration < remakeFallbackMaxDurationSeconds) || phys == nil || magic == nil || trueDmg == nil {
			return
		}
		p, m, td := *phys, *magic, *trueDmg
		if p < 0 || m < 0 || td < 0 || p+m+td <= 0 {
			return
		}
		if gameID > 0 {
			if seenGames[gameID] {
				return
			}
			seenGames[gameID] = true
		}
		samples = append(samples, sample{gameID: gameID, createdAt: createdAt, phys: p, magic: m, trueDmg: td})
	}
	parseRaw := func(raw []byte) {
		var payload struct {
			GameID                    int64 `json:"gameId"`
			GameCreation              int64 `json:"gameCreation"`
			GameDuration              int64 `json:"gameDuration"`
			GameEndTimestamp          int64 `json:"gameEndTimestamp"`
			GameEndedInEarlySurrender bool  `json:"gameEndedInEarlySurrender"`
			ParticipantIdentities     []struct {
				ParticipantID int64 `json:"participantId"`
				Player        struct {
					PUUID string `json:"puuid"`
				} `json:"player"`
			} `json:"participantIdentities"`
			Participants []struct {
				ParticipantID                  int64  `json:"participantId"`
				PUUID                          string `json:"puuid"`
				ChampionID                     int64  `json:"championId"`
				GameEndedInEarlySurrender      bool   `json:"gameEndedInEarlySurrender"`
				PhysicalDamageDealtToChampions *int   `json:"physicalDamageDealtToChampions"`
				MagicDamageDealtToChampions    *int   `json:"magicDamageDealtToChampions"`
				TrueDamageDealtToChampions     *int   `json:"trueDamageDealtToChampions"`
				Stats                          *struct {
					GameEndedInEarlySurrender      bool `json:"gameEndedInEarlySurrender"`
					PhysicalDamageDealtToChampions *int `json:"physicalDamageDealtToChampions"`
					MagicDamageDealtToChampions    *int `json:"magicDamageDealtToChampions"`
					TrueDamageDealtToChampions     *int `json:"trueDamageDealtToChampions"`
				} `json:"stats"`
			} `json:"participants"`
			Info *struct {
				GameID           int64 `json:"gameId"`
				GameCreation     int64 `json:"gameCreation"`
				GameDuration     int64 `json:"gameDuration"`
				GameEndTimestamp int64 `json:"gameEndTimestamp"`
				Participants     []struct {
					PUUID                          string `json:"puuid"`
					ChampionID                     int64  `json:"championId"`
					GameEndedInEarlySurrender      bool   `json:"gameEndedInEarlySurrender"`
					PhysicalDamageDealtToChampions *int   `json:"physicalDamageDealtToChampions"`
					MagicDamageDealtToChampions    *int   `json:"magicDamageDealtToChampions"`
					TrueDamageDealtToChampions     *int   `json:"trueDamageDealtToChampions"`
				} `json:"participants"`
			} `json:"info"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			return
		}
		if payload.Info != nil && len(payload.Info.Participants) > 0 {
			dur := payload.Info.GameDuration
			if payload.Info.GameEndTimestamp == 0 && dur > 20000 {
				dur /= 1000
			}
			earlyAny := false
			for _, part := range payload.Info.Participants {
				if part.GameEndedInEarlySurrender {
					earlyAny = true
					break
				}
			}
			for _, part := range payload.Info.Participants {
				if strings.EqualFold(strings.TrimSpace(part.PUUID), playerRef) && part.ChampionID == championID {
					addSample(payload.Info.GameID, payload.Info.GameCreation, dur, earlyAny, part.PhysicalDamageDealtToChampions, part.MagicDamageDealtToChampions, part.TrueDamageDealtToChampions)
					return
				}
			}
			return
		}
		idToPUUID := make(map[int64]string, len(payload.ParticipantIdentities))
		for _, ident := range payload.ParticipantIdentities {
			if ident.ParticipantID > 0 && strings.TrimSpace(ident.Player.PUUID) != "" {
				idToPUUID[ident.ParticipantID] = strings.TrimSpace(ident.Player.PUUID)
			}
		}
		dur := payload.GameDuration
		if payload.GameEndTimestamp == 0 && dur > 20000 {
			dur /= 1000
		}
		earlyAny := payload.GameEndedInEarlySurrender
		for _, part := range payload.Participants {
			if part.GameEndedInEarlySurrender || (part.Stats != nil && part.Stats.GameEndedInEarlySurrender) {
				earlyAny = true
				break
			}
		}
		for _, part := range payload.Participants {
			if part.ChampionID != championID {
				continue
			}
			pRef := strings.TrimSpace(part.PUUID)
			if pRef == "" && part.ParticipantID > 0 {
				pRef = idToPUUID[part.ParticipantID]
			}
			if !strings.EqualFold(pRef, playerRef) {
				continue
			}
			phys, magic, trueDmg := part.PhysicalDamageDealtToChampions, part.MagicDamageDealtToChampions, part.TrueDamageDealtToChampions
			if phys == nil && magic == nil && trueDmg == nil && part.Stats != nil {
				phys = part.Stats.PhysicalDamageDealtToChampions
				magic = part.Stats.MagicDamageDealtToChampions
				trueDmg = part.Stats.TrueDamageDealtToChampions
			}
			addSample(payload.GameID, payload.GameCreation, dur, earlyAny, phys, magic, trueDmg)
			return
		}
	}
	a.historyGamesMu.Lock()
	mainHistory := a.historyGames
	a.historyGamesMu.Unlock()
	if mainHistory != nil {
		mainHistory.mu.Lock()
		rawList := make([][]byte, 0, len(mainHistory.entries))
		for _, elem := range mainHistory.entries {
			val := elem.Value.(historyGameValue)
			if len(val.data) > 0 {
				rawList = append(rawList, val.data)
			}
		}
		mainHistory.mu.Unlock()
		for _, raw := range rawList {
			parseRaw(raw)
		}
	}
	if a.riot != nil && a.riot.matchDisk != nil {
		disk := a.riot.matchDisk
		disk.mu.Lock()
		rawList := make([][]byte, 0, len(disk.entries))
		for _, env := range disk.entries {
			if len(env.Data) > 0 {
				rawList = append(rawList, env.Data)
			}
		}
		disk.mu.Unlock()
		for _, raw := range rawList {
			parseRaw(raw)
		}
	}
	if len(samples) < tacticsMinRealDamageGames {
		return playerChampionRealDamage{}, false
	}
	// 与生产保持完全一致的排序与截断
	for i := 0; i < len(samples); i++ {
		for j := i + 1; j < len(samples); j++ {
			if samples[j].createdAt > samples[i].createdAt || (samples[j].createdAt == samples[i].createdAt && samples[j].gameID > samples[i].gameID) {
				samples[i], samples[j] = samples[j], samples[i]
			}
		}
	}
	if len(samples) > tacticsMaxRealDamageGames {
		samples = samples[:tacticsMaxRealDamageGames]
	}
	var sumP, sumM, sumT float64
	for _, s := range samples {
		sumP += float64(s.phys)
		sumM += float64(s.magic)
		sumT += float64(s.trueDmg)
	}
	n := float64(len(samples))
	return playerChampionRealDamage{
		PhysicalAvg: sumP / n,
		MagicAvg:    sumM / n,
		TrueAvg:     sumT / n,
		Games:       len(samples),
	}, true
}

// buildR346RealisticCachedMatchJSON 构造与真实 SGP/Riot 战绩体积与字段结构相当的 10 人对局 JSON（含符文、装备、伤害、补刀等字段）。
func buildR346RealisticCachedMatchJSON(gameID int64, createdAtMS int64, players []gameplayLivePlayer, idx int) []byte {
	participants := make([]map[string]any, 0, 10)
	for slot := 0; slot < 10; slot++ {
		pl := players[slot]
		phys := 8000 + (idx%7)*900 + slot*650
		magic := 6000 + (idx%5)*1100 + (9-slot)*700
		trueDmg := 900 + (idx%4)*250 + slot*120
		// 让第 0 号玩家（图奇）表现为 AP 图奇，验证真实伤害占比显著覆盖固定表。
		if slot == 0 {
			phys = 2200 + (idx%5)*100
			magic = 19500 + (idx%6)*400
			trueDmg = 1800 + (idx%3)*150
		}
		teamID := 100
		if !pl.IsAlly {
			teamID = 200
		}
		participants = append(participants, map[string]any{
			"participantId":                  slot + 1,
			"puuid":                          pl.PlayerRef,
			"riotIdGameName":                 fmt.Sprintf("Player%d", slot),
			"riotIdTagline":                  "KR1",
			"teamId":                         teamID,
			"championId":                     pl.ChampionID,
			"teamPosition":                   strings.ToUpper(pl.Position),
			"win":                            (idx+slot)%2 == 0,
			"kills":                          5 + slot%4,
			"deaths":                         3 + idx%3,
			"assists":                        7 + slot%5,
			"totalMinionsKilled":             180 + idx%35,
			"goldEarned":                     12500 + slot*400,
			"item0":                          3089,
			"item1":                          3157,
			"item2":                          3020,
			"item3":                          3135,
			"item4":                          4645,
			"item5":                          1058,
			"item6":                          3363,
			"summoner1Id":                    4,
			"summoner2Id":                    14,
			"totalDamageDealtToChampions":    phys + magic + trueDmg,
			"physicalDamageDealtToChampions": phys,
			"magicDamageDealtToChampions":    magic,
			"trueDamageDealtToChampions":     trueDmg,
			"gameEndedInEarlySurrender":      false,
			"perks": map[string]any{
				"styles": []map[string]any{
					{"description": "primaryStyle", "style": 8000, "selections": []map[string]any{{"perk": 8005, "var1": 420, "var2": 180, "var3": 0}, {"perk": 8009, "var1": 600}, {"perk": 9104, "var1": 12}, {"perk": 8014, "var1": 510}}},
					{"description": "subStyle", "style": 8100, "selections": []map[string]any{{"perk": 8143, "var1": 310}, {"perk": 8135, "var1": 220}}},
				},
				"statPerks": map[string]any{"offense": 5008, "flex": 5008, "defense": 5001},
			},
		})
	}
	payload := map[string]any{
		"gameId":             gameID,
		"gameCreation":       createdAtMS,
		"gameStartTimestamp": createdAtMS,
		"gameDuration":       int64(1820 + (idx%15)*30),
		"gameEndTimestamp":   createdAtMS + int64(1820+(idx%15)*30)*1000,
		"queueId":            420,
		"gameMode":           "CLASSIC",
		"gameType":           "MATCHED_GAME",
		"mapId":              11,
		"platformId":         "HN1",
		"participants":       participants,
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// TestR346P6TeamCompCachedDamageSinglePassAndBoundedIndex 验证 R346 P6：
// 1. 512 场真实形状缓存对局 × 10 名玩家：新单遍扫描+小索引与旧逐人重解结果 100% 一致；
// 2. 首次耗时 < 1/5 旧耗时，第二次命中索引耗时 <= 10ms，零额外网络请求；
// 3. 缓存淘汰/刷新联动清理小索引，超出 2048 容量上限自动淘汰，多协程并发安全。
func TestR346P6TeamCompCachedDamageSinglePassAndBoundedIndex(t *testing.T) {
	a, provider, _ := newR338TestApp(t, nil, nil)
	a.historyGames = newHistoryGameCache()
	a.riot = newRiotProviderWithCaches(provider, newRiotMatchDiskCache(provider), nil)
	defer a.riot.closeSpecialistState()

	allyIDs := []int64{29, 64, 103, 86, 16}
	enemyIDs := []int64{81, 121, 238, 516, 89}
	livePlayers := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-a0"}, IsAlly: true, ChampionID: 29, Position: "adc"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-a1"}, IsAlly: true, ChampionID: 64, Position: "jungle"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-a2"}, IsAlly: true, ChampionID: 103, Position: "mid"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-a3"}, IsAlly: true, ChampionID: 86, Position: "top"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-a4"}, IsAlly: true, ChampionID: 16, Position: "support"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-e0"}, IsAlly: false, ChampionID: 81, Position: "adc"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-e1"}, IsAlly: false, ChampionID: 121, Position: "jungle"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-e2"}, IsAlly: false, ChampionID: 238, Position: "mid"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-e3"}, IsAlly: false, ChampionID: 516, Position: "top"},
		{gameplayPlayer: gameplayPlayer{PlayerRef: "puuid-r346-e4"}, IsAlly: false, ChampionID: 89, Position: "support"},
	}
	a.liveSnapshots.mu.Lock()
	a.liveSnapshots.response = gameplayLiveResponse{Phase: "InProgress", Players: livePlayers}
	a.liveSnapshots.mu.Unlock()

	nowMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	const totalMatches = 512
	for i := 0; i < totalMatches; i++ {
		gid := int64(3460001 + i)
		raw := buildR346RealisticCachedMatchJSON(gid, nowMS-int64(i)*1800_000, livePlayers, i)
		a.historyGames.put(historyGameValue{
			key:      historyGameKey(dataSourceSGP, "HN1", gid),
			data:     raw,
			complete: true,
		})
	}

	// 1. 测量旧逐人重复扫描 + json.Unmarshal 基线耗时与输出。
	allySnap, enemySnap := a.snapshotLiveTeamDamageHints()
	allyMembers := buildTeamDamageMembers(allyIDs, 29, "adc", allySnap)
	enemyMembers := buildTeamDamageMembers(enemyIDs, 81, "adc", enemySnap)

	runtime.GC()
	oldStart := time.Now()
	oldAnalysis := analyzeTeamCompWithMembers(allyMembers, enemyMembers, func(ref string, cid int64) (playerChampionRealDamage, bool) {
		return legacyLookupCachedPlayerChampionDamageForTest(a, ref, cid)
	})
	oldDur := time.Since(oldStart)

	// 2. 测量新单遍扫描 + 小索引首次（冷索引）耗时与输出。
	runtime.GC()
	newFirstStart := time.Now()
	newFirstAnalysis := a.analyzeTeamCompForApp(29, 81, "adc", allyIDs, enemyIDs)
	newFirstDur := time.Since(newFirstStart)

	// 3. 测量新单遍扫描 + 小索引第二次（热索引）耗时与输出。
	runtime.GC()
	newSecondStart := time.Now()
	newSecondAnalysis := a.analyzeTeamCompForApp(29, 81, "adc", allyIDs, enemyIDs)
	newSecondDur := time.Since(newSecondStart)

	t.Logf("R346 P6 512x10 benchmark: old=%v new_first=%v (ratio=%.2fx) new_second=%v",
		oldDur, newFirstDur, float64(oldDur)/float64(max(1, newFirstDur)), newSecondDur)

	oldJSON, _ := json.Marshal(oldAnalysis)
	firstJSON, _ := json.Marshal(newFirstAnalysis)
	secondJSON, _ := json.Marshal(newSecondAnalysis)
	if string(firstJSON) != string(oldJSON) {
		t.Fatalf("new first analysis differs from legacy:\nold: %s\nnew: %s", oldJSON, firstJSON)
	}
	if string(secondJSON) != string(oldJSON) {
		t.Fatalf("new second analysis differs from legacy:\nold: %s\nnew: %s", oldJSON, secondJSON)
	}

	// 性能验收门槛：首次 < 1/5 旧耗时，第二次 <= 10ms。
	if newFirstDur*5 >= oldDur {
		t.Fatalf("new first pass too slow: new_first=%v, want < 1/5 of old=%v (threshold %v)", newFirstDur, oldDur, oldDur/5)
	}
	if newSecondDur > 10*time.Millisecond {
		t.Fatalf("new second pass (warm index) too slow: %v, want <= 10ms", newSecondDur)
	}

	// 4. 校验小索引淘汰联动：向满载 512 的 historyGames 再写入 10 场新对局淘汰最旧 10 场后，小索引同步清理对应条目。
	evictedKeys := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		evictedKeys = append(evictedKeys, historyGameKey(dataSourceSGP, "HN1", int64(3460001+i)))
		gid := int64(3469001 + i)
		raw := buildR346RealisticCachedMatchJSON(gid, nowMS+int64(i+1)*1800_000, livePlayers, i)
		a.historyGames.put(historyGameValue{
			key:      historyGameKey(dataSourceSGP, "HN1", gid),
			data:     raw,
			complete: true,
		})
	}
	_ = a.analyzeTeamCompForApp(29, 81, "adc", allyIDs, enemyIDs)
	scope := cachedMatchDamageScopeKey("hist", a.historyGames)
	for _, k := range evictedKeys {
		if globalCachedMatchDamageIndex.hasKey(scope, k) {
			t.Fatalf("evicted match key %q was not purged from cachedMatchDamageIndex", k)
		}
	}

	// 5. 校验小索引容量上限（<= 2048）与多协程并发安全。
	idx := newCachedMatchDamageIndex(cachedMatchDamageIndexMax)
	for i := 0; i < cachedMatchDamageIndexMax+300; i++ {
		idx.put("cap-scope", fmt.Sprintf("k-%d", i), cachedMatchDamageFingerprint{dataLen: 10}, cachedMatchDamageRecord{gameID: int64(i + 1)})
	}
	if gotCapLen := idx.len(); gotCapLen > cachedMatchDamageIndexMax {
		t.Fatalf("damage index exceeded max entries: %d > %d", gotCapLen, cachedMatchDamageIndexMax)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 5; r++ {
				_ = a.analyzeTeamCompForApp(29, 81, "adc", allyIDs, enemyIDs)
			}
		}()
	}
	wg.Wait()
}
