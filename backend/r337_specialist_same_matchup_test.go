package main

import (
	"context"
	"encoding/json"
	"errors"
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

// r337MatchBody 构造带自定义开局时间戳、时长、分路与对位敌方英雄的韩服测试对局 JSON。
func r337MatchBody(matchID, puuid string, championID, enemyChampionID int64, position string, createdAtMS, durationSec int64) string {
	riotPos := "MIDDLE"
	switch canonicalSpecialistPosition(position) {
	case "top":
		riotPos = "TOP"
	case "jungle":
		riotPos = "JUNGLE"
	case "adc":
		riotPos = "BOTTOM"
	case "support":
		riotPos = "UTILITY"
	}
	primarySelections := []map[string]any{{"perk": 8005}, {"perk": 8009}, {"perk": 9104}, {"perk": 8014}}
	secondarySelections := []map[string]any{{"perk": 8143}, {"perk": 8135}}
	styles := []map[string]any{
		{"description": "primaryStyle", "style": 8000, "selections": primarySelections},
		{"description": "subStyle", "style": 8100, "selections": secondarySelections},
	}
	statPerks := map[string]any{"offense": 5008, "flex": 5008, "defense": 5001}
	payload, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"matchId": matchID},
		"info": map[string]any{
			"gameId":             createdAtMS / 1000,
			"gameCreation":       createdAtMS,
			"gameStartTimestamp": createdAtMS,
			"gameEndTimestamp":   createdAtMS + durationSec*1000,
			"gameDuration":       durationSec,
			"queueId":            420,
			"gameMode":           "CLASSIC",
			"gameType":           "MATCHED_GAME",
			"participants": []map[string]any{
				{
					"participantId": 1,
					"puuid":         puuid,
					"teamId":        100,
					"championId":    championID,
					"win":           true,
					"teamPosition":  riotPos,
					"item0":         3153,
					"perks":         map[string]any{"styles": styles, "statPerks": statPerks},
				},
				{
					"participantId":  2,
					"puuid":          "opp-" + matchID,
					"teamId":         200,
					"championId":     enemyChampionID,
					"teamPosition":   riotPos,
					"riotIdGameName": "LaneEnemy",
					"riotIdTagline":  "KR1",
				},
			},
		},
	})
	return string(payload)
}

// TestR337SpecialistMatchIndexOpponentCompatAndLookup 验证本地小索引的 OpponentChampionID 读写兼容、补写保护与反查能力。
func TestR337SpecialistMatchIndexOpponentCompatAndLookup(t *testing.T) {
	dir := t.TempDir()
	ch1 := newChampionProvider()
	ch1.cache = newChampionDataCache(&localStore{root: dir})
	p1 := newRiotProvider(ch1)
	defer p1.closeSpecialistState()

	// 1. 直接写入旧版格式 JSON（不含 opponentChampionId），验证自然反序列化为 0。
	cache := p1.specialistMatchIndexCache()
	legacyKey := specialistMatchIndexKey("KR_LEGACY_1", "puuid-compat")
	legacyData := []byte(`{"championId":157,"position":"mid"}`)
	now := p1.nowTime()
	legacyEnv := championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        legacyKey,
		FetchedAt:  now,
		ExpiresAt:  now.Add(specialistMatchIndexTTL),
		StaleUntil: now.Add(specialistMatchIndexTTL),
		Data:       legacyData,
	}
	cache.mu.Lock()
	cache.storeMemoryLocked(legacyKey, legacyEnv)
	cache.mu.Unlock()
	_ = cache.writeDisk(legacyEnv)

	gotLegacy, ok := p1.lookupSpecialistMatchIndex("KR_LEGACY_1", "puuid-compat")
	if !ok || gotLegacy.ChampionID != 157 || gotLegacy.Position != "mid" || gotLegacy.OpponentChampionID != 0 {
		t.Fatalf("legacy entry mismatch: ok=%v entry=%+v", ok, gotLegacy)
	}

	// 2. 补写对位英雄 ID 后可读出，且旧签名 storeSpecialistMatchIndex 不会将已有正值覆盖回 0。
	p1.storeSpecialistMatchIndexWithOpponent("KR_LEGACY_1", "puuid-compat", 157, "MIDDLE", 238)
	gotUpdated, ok := p1.lookupSpecialistMatchIndex("KR_LEGACY_1", "puuid-compat")
	if !ok || gotUpdated.OpponentChampionID != 238 || gotUpdated.Position != "mid" {
		t.Fatalf("backfilled entry mismatch: ok=%v entry=%+v", ok, gotUpdated)
	}
	p1.storeSpecialistMatchIndex("KR_LEGACY_1", "puuid-compat", 157, "mid")
	gotPreserved, ok := p1.lookupSpecialistMatchIndex("KR_LEGACY_1", "puuid-compat")
	if !ok || gotPreserved.OpponentChampionID != 238 {
		t.Fatalf("legacy store should preserve opponentChampionId=238, got ok=%v entry=%+v", ok, gotPreserved)
	}

	// 3. 写入多条混合记录并验证本地反查保持原序、去重且精确匹配英雄+分路+对位。
	p1.storeSpecialistMatchIndexWithOpponent("KR_WRONG_CHAMP", "puuid-compat", 99, "mid", 238)
	p1.storeSpecialistMatchIndexWithOpponent("KR_WRONG_LANE", "puuid-compat", 157, "top", 238)
	p1.storeSpecialistMatchIndexWithOpponent("KR_WRONG_ENEMY", "puuid-compat", 157, "mid", 103)
	p1.storeSpecialistMatchIndexWithOpponent("KR_HIT_2", "puuid-compat", 157, "mid", 238)
	r274Flush(t, p1.specialistMatchIndexCache())

	// 跨实例磁盘重读验证持久化的 opponentChampionId。
	ch2 := newChampionProvider()
	ch2.cache = newChampionDataCache(&localStore{root: dir})
	p2 := newRiotProvider(ch2)
	defer p2.closeSpecialistState()
	r274Flush(t, p2.specialistMatchIndexCache())

	hits := p2.findSpecialistIndexedSameMatchupMatches(
		[]string{"KR_WRONG_CHAMP", "KR_WRONG_LANE", "KR_WRONG_ENEMY", "KR_LEGACY_1", "KR_HIT_2", "KR_LEGACY_1"},
		"puuid-compat", 157, "mid", 238,
	)
	if len(hits) != 2 || hits[0] != "KR_LEGACY_1" || hits[1] != "KR_HIT_2" {
		t.Fatalf("findSpecialistIndexedSameMatchupMatches = %v, want [KR_LEGACY_1 KR_HIT_2]", hits)
	}
}

// TestR337SpecialistUnlockedLightScanAndCancelStopLoss 验证：
// 1. locked=0 轻扫只扫当前选中选手，不预取第 2/3 位选手、不触发 OP.GG 预筛或同对位深扫、/ids 不扩容到 50；
// 2. locked=0 客户端断开连接（ctx.Done）且无其他等待者时，即使此前 progressive=1 置过 keepAlive，也在当前批结束即止损不再发起后续批次；
// 3. 省略 locked 参数时保持旧行为（视同 locked=true）。
func TestR337SpecialistUnlockedLightScanAndCancelStopLoss(t *testing.T) {
	t.Run("unlocked_no_prefetch_and_no_same_matchup", func(t *testing.T) {
		const champID int64 = 157
		var p1AccCalls, p2AccCalls, opggHookCalls atomic.Int32
		var observedIDCount atomic.Int64

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "HoverP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "200", WinRate: 60},
					championTopPlayer{Name: "HoverP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "180", WinRate: 59},
					championTopPlayer{Name: "HoverP2", Tagline: "KR1", Tier: "GRANDMASTER 1", LP: "900 LP", Games: "160", WinRate: 58},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/HoverP0/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-hp0","gameName":"HoverP0","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/HoverP1/"):
				p1AccCalls.Add(1)
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-hp1","gameName":"HoverP1","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/HoverP2/"):
				p2AccCalls.Add(1)
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-hp2","gameName":"HoverP2","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				if c, err := strconv.ParseInt(r.URL.Query().Get("count"), 10, 64); err == nil {
					observedIDCount.Store(c)
				}
				return specialistTestResponse(r, http.StatusOK, `["KR_H0_1","KR_H0_2"]`)
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_H0_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-hp0", champID, 103, "mid", 1_750_000_000_000, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "master", division: "I"}
		}
		p.setSpecialistOPGGPreScreenFetcher(func(_ context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
			opggHookCalls.Add(1)
			return nil, nil
		})

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0&locked=0&enemy=238", nil))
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
		if resp.Pending || len(resp.Runes) != 1 || len(resp.Players) != 3 {
			t.Fatalf("unexpected unlocked response: pending=%v runes=%d players=%d", resp.Pending, len(resp.Runes), len(resp.Players))
		}
		if observedIDCount.Load() != specialistRuneMatchIDCount {
			t.Fatalf("unlocked /ids count=%d, want %d (must not expand to 50)", observedIDCount.Load(), specialistRuneMatchIDCount)
		}
		// 稍作等待确认后台不会预取第 2/3 位选手或启动同对位深扫。
		time.Sleep(80 * time.Millisecond)
		if p1AccCalls.Load() != 0 || p2AccCalls.Load() != 0 {
			t.Fatalf("locked=0 must not prefetch other players: p1=%d p2=%d", p1AccCalls.Load(), p2AccCalls.Load())
		}
		if opggHookCalls.Load() != 0 {
			t.Fatalf("locked=0 must not invoke OP.GG same-matchup pre-screen: calls=%d", opggHookCalls.Load())
		}
	})

	t.Run("unlocked_cancel_stops_after_current_batch", func(t *testing.T) {
		const champID int64 = 238
		var batch1Entered, detailCalls, batch2Calls atomic.Int32
		batch1Gate := make(chan struct{})
		batch1Ready := make(chan struct{})
		var readyOnce sync.Once

		// 前 3 局非目标英雄（批次 1），第 4~6 局是目标英雄（批次 2，取消后绝不能发起）。
		ids := []string{"KR_SL_1", "KR_SL_2", "KR_SL_3", "KR_SL_4", "KR_SL_5", "KR_SL_6"}
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "StopAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "150", WinRate: 58},
					championTopPlayer{Name: "OtherAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "950 LP", Games: "140", WinRate: 57},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/StopAce/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-sl","gameName":"StopAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				raw, _ := json.Marshal(ids)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_SL_"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				detailCalls.Add(1)
				if mid == "KR_SL_1" || mid == "KR_SL_2" || mid == "KR_SL_3" {
					if batch1Entered.Add(1) >= 1 {
						readyOnce.Do(func() { close(batch1Ready) })
					}
					// 模拟未锁定并发 1 首场正在等待上游返回（即使取消也先走完当前在途响应，以验证后续场次被止损阻断）。
					<-batch1Gate
					return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-sl", 999, 103, "mid", 1_750_000_000_000, 1800))
				}
				batch2Calls.Add(1)
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-sl", champID, 103, "mid", 1_750_000_000_000, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "zed", NameZH: "劫"}
		p.champions.mu.Unlock()

		// 先按前端真实顺序发一次 progressive=1&locked=0（这会把 flight.keepAlive 置 true）。
		recInit := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(recInit, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&player=0&locked=0", nil))
		if recInit.Code != http.StatusOK {
			t.Fatalf("init status=%d", recInit.Code)
		}

		// 再发起长轮询 complete=1&since=0&locked=0，并等待批次 1 全部进入。
		reqCtx, cancelReq := context.WithCancel(context.Background())
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet,
				"/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&complete=1&since=0&player=0&locked=0", nil).WithContext(reqCtx)
			a.handleGameplaySpecialistRunes(rec, req)
		}()

		select {
		case <-batch1Ready:
		case <-time.After(3 * time.Second):
			close(batch1Gate)
			t.Fatal("batch 1 did not enter")
		}

		// 等待长轮询协程真正挂载到共享 flight waiter 后再触发取消，消除高负载下 cancelReq 抢跑于 poll 启动的时序竞争。
		p.specialistMu.Lock()
		target := p.specialistTargets[specialistRuneKey(champID, "mid")]
		p.specialistMu.Unlock()
		r281WaitUntil(t, "unlocked long-poll mounted waiter", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			return len(target.players) > 0 && target.players[0].flight != nil && target.players[0].flight.waiters > 0
		})

		// 客户端切换预选英雄断开连接。
		cancelReq()
		select {
		case <-pollDone:
		case <-time.After(3 * time.Second):
			close(batch1Gate)
			t.Fatal("canceled unlocked poll did not return")
		}

		// 放行批次 1 后，验证扫描协程立刻结束且不请求批次 2。
		close(batch1Gate)
		r281WaitUntil(t, "unlocked scan stops cleanly after batch 1", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			return target.players[0].flight == nil
		})
		if batch2Calls.Load() != 0 {
			t.Fatalf("unlocked canceled scan must stop before batch 2, got batch2Calls=%d totalDetail=%d", batch2Calls.Load(), detailCalls.Load())
		}
		if detailCalls.Load() > 1 {
			t.Fatalf("expected at most 1 detail call under unlocked concurrency=1, got %d", detailCalls.Load())
		}
	})

	t.Run("omitted_locked_defaults_to_locked_true", func(t *testing.T) {
		const champID int64 = 103
		var p1Prefetched atomic.Int32
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "CompatP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "120", WinRate: 60},
					championTopPlayer{Name: "CompatP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "950 LP", Games: "110", WinRate: 59},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/CompatP0/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-cp0","gameName":"CompatP0","tagLine":"KR1"}`)
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/CompatP1/"):
				p1Prefetched.Add(1)
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-cp1","gameName":"CompatP1","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				if strings.Contains(r.URL.Path, "puuid-cp0") {
					return specialistTestResponse(r, http.StatusOK, `["KR_CP0_1"]`)
				}
				return specialistTestResponse(r, http.StatusOK, `["KR_CP1_1"]`)
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_CP"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				puuid := "puuid-cp0"
				if strings.Contains(mid, "CP1") {
					puuid = "puuid-cp1"
				}
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, puuid, champID, 157, "mid", 1_750_000_000_000, 1700))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})
		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "ahri", NameZH: "阿狸"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "master", division: "I"}
		}

		// 省略 locked 参数，预期仍触发第 2 位选手的后台预取（保持旧契约兼容）。
		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=103&position=mid&progressive=1&complete=1&player=0", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d", rec.Code)
		}
		r281WaitUntil(t, "omitted locked triggers legacy bg prefetch", func() bool {
			return p1Prefetched.Load() > 0
		})
	})
}

// TestR337SpecialistSameMatchupLocalIndexHitAndPinning 验证场景 A：
// 本地小索引已命中较旧的同对位 matchId（位于 50 场列表深处）→ locked=1&enemy=X 时优先拉取并置顶排第 1 行，
// 准确填充 hasSameMatchup=true 与 sameMatchupCount>=1；enemy=0 时保持原时间倒序且不带同对位标记。
func TestR337SpecialistSameMatchupLocalIndexHitAndPinning(t *testing.T) {
	const (
		champID int64 = 157
		enemyID int64 = 238
	)
	baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	allIDs := make([]string, 50)
	for i := 0; i < 50; i++ {
		allIDs[i] = fmt.Sprintf("KR_33700%02d", i+1)
	}
	const sameMatchID = "KR_3370030"
	var observedIDCount atomic.Int64

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "IndexAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "260", WinRate: 63},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/IndexAce/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-idx","gameName":"IndexAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			if c, err := strconv.ParseInt(r.URL.Query().Get("count"), 10, 64); err == nil {
				observedIDCount.Store(c)
			}
			raw, _ := json.Marshal(allIDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_33700"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33700"))
			createdAt := baseTime - int64(num)*int64(time.Hour/time.Millisecond)
			opp := int64(103) // 默认非同对位（阿狸）
			if mid == sameMatchID {
				opp = enemyID // 第 30 局为较旧的同对位（劫）
			}
			return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-idx", champID, opp, "mid", createdAt, 1800))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
	p.champions.championMeta[int(enemyID)] = championMetadata{ID: int(enemyID), Slug: "zed", NameZH: "劫"}
	p.champions.mu.Unlock()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "challenger", division: ""}
	}
	// 预先在本地小索引写入第 30 局的同对位索引。
	p.storeSpecialistMatchIndexWithOpponent(sameMatchID, "puuid-idx", champID, "mid", enemyID)

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238", nil))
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
	if observedIDCount.Load() != specialistRuneSameMatchupIDCount {
		t.Fatalf("locked=1&enemy>0 /ids count=%d, want %d", observedIDCount.Load(), specialistRuneSameMatchupIDCount)
	}
	if len(resp.Runes) == 0 || resp.Runes[0].OpponentChampionID != enemyID {
		t.Fatalf("expected same-matchup row pinned at index 0 with opp=%d, got runes=%+v", enemyID, resp.Runes)
	}
	if resp.Runes[0].Build == nil || len(resp.Runes[0].Build.SkillOrder) == 0 || len(resp.Runes[0].StarterItemIDs) == 0 {
		t.Fatalf("pinned local-index same-matchup row must include timeline skillOrder and starterItemIds: %+v", resp.Runes[0])
	}
	if len(resp.Runes) > specialistSameMatchupVisibleMaxRows {
		t.Fatalf("expected at most %d rows per player, got %d", specialistSameMatchupVisibleMaxRows, len(resp.Runes))
	}
	if len(resp.Players) != 1 || !resp.Players[0].HasSameMatchup || resp.Players[0].SameMatchupCount < 1 {
		t.Fatalf("expected player 0 hasSameMatchup=true sameMatchupCount>=1, got %+v", resp.Players)
	}

	// enemy=0 时不应出现同对位标记字段。
	recPlain := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recPlain, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&player=0&locked=1", nil))
	if strings.Contains(recPlain.Body.String(), "hasSameMatchup") || strings.Contains(recPlain.Body.String(), "sameMatchupCount") {
		t.Fatalf("enemy=0 response should omit same-matchup fields, got %s", recPlain.Body.String())
	}
}

// TestR337SpecialistSameMatchupOPGGPreScreenAndCaps 验证场景 B：
// 使用本地 httptest 模拟 OP.GG 公开召唤师页与对局摘要 Server Action（零 Riot 额度）→
// 精准匹配时间/时长窗口补拉 Riot 详情与时间线，验证 count=50、每选手最多 2 局、全目标最多 3 局、
// 单选手最多 4 行置顶排序及 OpponentChampionID 自动回写本地小索引。
func TestR337SpecialistSameMatchupOPGGPreScreenAndCaps(t *testing.T) {
	const (
		champID int64 = 157
		enemyID int64 = 238
	)
	baseTime := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)

	// 构造两位选手各 50 场排位（使用合法数字格式 KR_<digits> 以走通完整时间线链路）：
	// P0 在 22/34/45 场有 3 局同对位，P1 在 20/32 场有 2 局同对位。
	p0IDs := make([]string, 50)
	p1IDs := make([]string, 50)
	for i := 0; i < 50; i++ {
		p0IDs[i] = fmt.Sprintf("KR_33710%02d", i+1)
		p1IDs[i] = fmt.Sprintf("KR_33720%02d", i+1)
	}
	matchTimeForIndex := func(idx int) time.Time {
		return baseTime.Add(-time.Duration(idx+1) * time.Hour)
	}
	durationForIndex := func(idx int) int64 {
		return int64(1500 + idx*17)
	}

	var opggReqs atomic.Int32
	var opggCredLeak atomic.Bool
	// 本地 httptest 模拟 OP.GG 召唤师页与 opggGamesAction 响应。
	opggServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opggReqs.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Riot-Token") != "" {
			opggCredLeak.Store(true)
		}
		isP0 := strings.Contains(r.URL.Path, "OpggP0-KR1")
		isP1 := strings.Contains(r.URL.Path, "OpggP1-KR1")
		if !isP0 && !isP1 {
			http.NotFound(w, r)
			return
		}
		name, profileID := "OpggP0", strings.Repeat("a", 48)
		sameIndices := []int{21, 33, 44} // 0-based: KR_B0_22, KR_B0_34, KR_B0_45
		if isP1 {
			name, profileID = "OpggP1", strings.Repeat("b", 48)
			sameIndices = []int{19, 31} // 0-based: KR_B1_20, KR_B1_32
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, r112ProfilePage(name, "KR1", profileID))
			return
		}
		if r.Header.Get("Next-Action") != opggGamesAction {
			http.Error(w, "missing action", http.StatusBadRequest)
			return
		}
		// 返回包含锚点（第 0 场）与目标同对位场的 OP.GG 对局摘要（带 ended_at 与 game_length_second）。
		rows := make([]map[string]any, 0, len(sameIndices)+1)
		anchorStart := matchTimeForIndex(0)
		anchorDur := durationForIndex(0)
		rows = append(rows, map[string]any{
			"created_at":         anchorStart.Format(time.RFC3339),
			"ended_at":           anchorStart.Add(time.Duration(anchorDur) * time.Second).Format(time.RFC3339),
			"game_length_second": anchorDur,
			"game_type":          "SOLORANKED",
			"myData":             map[string]any{"champion_id": champID, "position": "MID", "team_key": "BLUE"},
			"participants": []map[string]any{
				{"champion_id": champID, "position": "MID", "team_key": "BLUE"},
				{"champion_id": 103, "position": "MID", "team_key": "RED"},
			},
		})
		for _, idx := range sameIndices {
			st := matchTimeForIndex(idx)
			dur := durationForIndex(idx)
			rows = append(rows, map[string]any{
				"created_at":         st.Format(time.RFC3339),
				"ended_at":           st.Add(time.Duration(dur) * time.Second).Format(time.RFC3339),
				"game_length_second": dur,
				"game_type":          "SOLORANKED",
				"myData":             map[string]any{"champion_id": champID, "position": "MID", "team_key": "BLUE"},
				"participants": []map[string]any{
					{"champion_id": champID, "position": "MID", "team_key": "BLUE"},
					{"champion_id": enemyID, "position": "MID", "team_key": "RED"},
				},
			})
		}
		encoded, _ := json.Marshal(map[string]any{"data": rows})
		_, _ = io.WriteString(w, "0:{\"a\":\"$@1\"}\n1:"+string(encoded)+"\n")
	}))
	defer opggServer.Close()
	opggParsed, err := url.Parse(opggServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	var p0IDCount, p1IDCount atomic.Int64
	var p0DetailCalls, fetchedB0Extra, fetchedB1Extra atomic.Int32

	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == opggPageHost && strings.Contains(r.URL.Path, "/summoners/") {
			cloned := r.Clone(r.Context())
			cloned.URL.Scheme = opggParsed.Scheme
			cloned.URL.Host = opggParsed.Host
			cloned.Host = opggParsed.Host
			cloned.RequestURI = ""
			return opggServer.Client().Do(cloned)
		}
		if r.URL.Host == opggPageHost {
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "OpggP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "300", WinRate: 64},
				championTopPlayer{Name: "OpggP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "250", WinRate: 61},
			))
		}
		switch {
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/OpggP0/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-b0","gameName":"OpggP0","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/OpggP1/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-b1","gameName":"OpggP1","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			c, _ := strconv.ParseInt(r.URL.Query().Get("count"), 10, 64)
			if strings.Contains(r.URL.Path, "puuid-b0") {
				p0IDCount.Store(c)
				raw, _ := json.Marshal(p0IDs)
				return specialistTestResponse(r, http.StatusOK, string(raw))
			}
			p1IDCount.Store(c)
			raw, _ := json.Marshal(p1IDs)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_33710") || strings.Contains(r.URL.Path, "/matches/KR_33720"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if mid == "KR_3371045" {
				fetchedB0Extra.Add(1)
			} else if mid == "KR_3372032" {
				fetchedB1Extra.Add(1)
			}
			isP0 := strings.HasPrefix(mid, "KR_33710")
			puuid := "puuid-b1"
			prefix := "KR_33720"
			if isP0 {
				puuid = "puuid-b0"
				prefix = "KR_33710"
				p0DetailCalls.Add(1)
			}
			num, _ := strconv.Atoi(strings.TrimPrefix(mid, prefix))
			idx := num - 1
			opp := int64(103)
			if (isP0 && (idx == 21 || idx == 33 || idx == 44)) || (!isP0 && (idx == 19 || idx == 31)) {
				opp = enemyID
			}
			st := matchTimeForIndex(idx).UnixMilli()
			dur := durationForIndex(idx)
			return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, puuid, champID, opp, "mid", st, dur))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
	p.champions.championMeta[int(enemyID)] = championMetadata{ID: int(enemyID), Slug: "zed", NameZH: "劫"}
	p.champions.mu.Unlock()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "challenger", division: ""}
	}

	// 前台请求应迅速返回 P0 常规行，不被 OP.GG 预筛或跨选手同对位深扫阻塞。
	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	p.specialistMu.Lock()
	target := p.specialistTargets[specialistRuneKey(champID, "mid")]
	p.specialistMu.Unlock()
	r281WaitUntil(t, "same-matchup OP.GG scan finishes", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		sm := target.sameMatchup[enemyID]
		return sm != nil && !sm.running && sm.done
	})

	if opggCredLeak.Load() {
		t.Fatal("OP.GG pre-screen request leaked Cookie or Riot token")
	}
	if opggReqs.Load() < 2 {
		t.Fatalf("expected OP.GG httptest server to handle profile + games requests, got %d", opggReqs.Load())
	}
	if p0IDCount.Load() != specialistRuneSameMatchupIDCount || p1IDCount.Load() != specialistRuneSameMatchupIDCount {
		t.Fatalf("expected /ids count=50 for both players, got p0=%d p1=%d", p0IDCount.Load(), p1IDCount.Load())
	}
	if p0DetailCalls.Load() >= 25 {
		t.Fatalf("OP.GG precision lookup should not brute-force 50 matches, got p0DetailCalls=%d", p0DetailCalls.Load())
	}

	// 再次读取视图，核对双置顶契约与每选手 2 局 / 全目标 3 局硬上限。
	recAfter := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recAfter, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&player=0&locked=1&enemy=238", nil))
	if recAfter.Code != http.StatusOK {
		t.Fatalf("after status=%d", recAfter.Code)
	}
	var after struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
	}
	if err := json.Unmarshal(recAfter.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Players) < 2 {
		t.Fatalf("expected 2 players, got %+v", after.Players)
	}
	if !after.Players[0].HasSameMatchup || after.Players[0].SameMatchupCount != 2 {
		t.Fatalf("player 0 want hasSameMatchup=true sameMatchupCount=2 (per-player cap), got %+v", after.Players[0])
	}
	if !after.Players[1].HasSameMatchup || after.Players[1].SameMatchupCount != 1 {
		t.Fatalf("player 1 want hasSameMatchup=true sameMatchupCount=1 (target cap 3 = 2+1), got %+v", after.Players[1])
	}

	// 验证 P0 返回最多 4 行，且前 2 行为同对位并按 PlayedAt 倒序排列，后 2 行为常规最新行。
	var p0Rows []gameplayRecommendationRune
	for _, r := range after.Runes {
		if r.PlayerIndex == 0 {
			p0Rows = append(p0Rows, r)
		}
	}
	if len(p0Rows) != specialistSameMatchupVisibleMaxRows {
		t.Fatalf("expected P0 visible rows = %d, got %d", specialistSameMatchupVisibleMaxRows, len(p0Rows))
	}
	if p0Rows[0].OpponentChampionID != enemyID || p0Rows[1].OpponentChampionID != enemyID {
		t.Fatalf("P0 first 2 rows must be same-matchup, got opp0=%d opp1=%d", p0Rows[0].OpponentChampionID, p0Rows[1].OpponentChampionID)
	}
	if p0Rows[0].PlayedAt <= p0Rows[1].PlayedAt {
		t.Fatalf("P0 same-matchup rows must be sorted by playedAt desc: %d <= %d", p0Rows[0].PlayedAt, p0Rows[1].PlayedAt)
	}
	if p0Rows[2].OpponentChampionID == enemyID || p0Rows[3].OpponentChampionID == enemyID {
		t.Fatalf("P0 rows 2..3 should be regular rows, got opp2=%d opp3=%d", p0Rows[2].OpponentChampionID, p0Rows[3].OpponentChampionID)
	}
	if p0Rows[0].Build == nil || len(p0Rows[0].Build.SkillOrder) == 0 {
		t.Fatalf("same-matchup row must include timeline skillOrder: %+v", p0Rows[0])
	}

	// 验证同对位拉取到的详情已回写本地 specialist_match_index。
	for _, tc := range []struct {
		mid   string
		puuid string
	}{
		{"KR_3371022", "puuid-b0"},
		{"KR_3371034", "puuid-b0"},
		{"KR_3372020", "puuid-b1"},
	} {
		idxEntry, ok := p.lookupSpecialistMatchIndex(tc.mid, tc.puuid)
		if !ok || idxEntry.ChampionID != champID || idxEntry.OpponentChampionID != enemyID {
			t.Fatalf("expected match index backfilled for %s: ok=%v entry=%+v", tc.mid, ok, idxEntry)
		}
	}
	// 确认第 4 局（KR_3372032）及 P0 第 3 局（KR_3371045）未被补拉（每选手上限 2、全目标上限 3）。
	if fetchedB0Extra.Load() != 0 || fetchedB1Extra.Load() != 0 {
		t.Fatalf("cap exceeded: KR_3371045=%d KR_3372032=%d (want both 0)", fetchedB0Extra.Load(), fetchedB1Extra.Load())
	}
}

// TestR337SpecialistSameMatchupOPGGDegradesSilently 验证场景 C：
// OP.GG 预筛报错、返回 500 或异常格式时必须静默降级，绝不报错或阻塞常规首行返回。
func TestR337SpecialistSameMatchupOPGGDegradesSilently(t *testing.T) {
	cases := []struct {
		name     string
		opggMode string
	}{
		{"http_500", "http500"},
		{"malformed_body", "malformed"},
		{"hook_error", "hook_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const champID int64 = 157
			rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == opggPageHost && strings.Contains(r.URL.Path, "/summoners/") {
					if tc.opggMode == "http500" {
						return specialistTestResponse(r, http.StatusInternalServerError, "upstream boom")
					}
					return specialistTestResponse(r, http.StatusOK, "not-valid-next-flight-or-json{{{")
				}
				switch {
				case r.URL.Host == opggPageHost:
					return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
						championTopPlayer{Name: "DegAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "200", WinRate: 60},
					))
				case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
					return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-deg","gameName":"DegAce","tagLine":"KR1"}`)
				case strings.HasSuffix(r.URL.Path, "/ids"):
					return specialistTestResponse(r, http.StatusOK, `["KR_DEG_1","KR_DEG_2"]`)
				case strings.HasSuffix(r.URL.Path, "/timeline"):
					return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
				case strings.Contains(r.URL.Path, "/matches/KR_DEG_"):
					mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-deg", champID, 103, "mid", 1_750_000_000_000, 1750))
				default:
					return specialistTestResponse(r, http.StatusNotFound, `{}`)
				}
			})

			a, p := r334SpecialistApp(t, rt)
			defer p.closeSpecialistState()
			p.champions.mu.Lock()
			p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
			p.champions.mu.Unlock()
			p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
				return rankScoreEntry{known: true, tier: "master", division: "I"}
			}
			if tc.opggMode == "hook_error" {
				p.setSpecialistOPGGPreScreenFetcher(func(_ context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
					return nil, errors.New("opgg format changed")
				})
			}

			rec := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
				"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0&locked=1&enemy=238", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Runes   []gameplayRecommendationRune `json:"runes"`
				Pending bool                         `json:"pending"`
				Reason  string                       `json:"reason"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			// R338 契约：同对位深扫仍在运行时 Pending 可为 true，常规 2 局立即可用且无错误原因；待同对位深扫收敛后 Pending 必须归 false。
			if resp.Reason != "" || len(resp.Runes) != 2 {
				t.Fatalf("expected silent degrade with 2 regular rows, got pending=%v reason=%q runes=%d", resp.Pending, resp.Reason, len(resp.Runes))
			}

			p.specialistMu.Lock()
			target := p.specialistTargets[specialistRuneKey(champID, "mid")]
			p.specialistMu.Unlock()
			r281WaitUntil(t, "degraded same-matchup scan settles", func() bool {
				target.mu.Lock()
				defer target.mu.Unlock()
				sm := target.sameMatchup[238]
				return sm != nil && !sm.running && sm.done
			})

			recFinal := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(recFinal, httptest.NewRequest(http.MethodGet,
				"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&player=0&locked=1&enemy=238", nil))
			if recFinal.Code != http.StatusOK {
				t.Fatalf("final status=%d body=%s", recFinal.Code, recFinal.Body.String())
			}
			var finalResp struct {
				Runes   []gameplayRecommendationRune `json:"runes"`
				Pending bool                         `json:"pending"`
				Reason  string                       `json:"reason"`
			}
			if err := json.Unmarshal(recFinal.Body.Bytes(), &finalResp); err != nil {
				t.Fatal(err)
			}
			if finalResp.Pending || finalResp.Reason != "" || len(finalResp.Runes) != 2 {
				t.Fatalf("expected settled silent degrade pending=false with 2 regular rows, got pending=%v reason=%q runes=%d", finalResp.Pending, finalResp.Reason, len(finalResp.Runes))
			}
		})
	}
}

// TestR337SpecialistSameMatchupQuotaGuardrails55And65 验证场景 D：
// 1. 120s 窗口已用达到 55 时，后台同对位深扫绝不启动；
// 2. 窗口从 <55 启动后，一旦已用达到 65 立即暂停等待恢复，不继续拉取、不挤占 10 次可见行预留额度。
func TestR337SpecialistSameMatchupQuotaGuardrails55And65(t *testing.T) {
	const (
		champID int64 = 157
		enemyID int64 = 238
	)
	baseTime := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	setupReadyTarget := func(t *testing.T, initialUsed int, onDetail func(*http.Request, *http.Response) *http.Response) (*riotProvider, *specialistTargetState, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		var detailCalls, timelineCalls, opggCalls atomic.Int32
		ids := make([]string, 50)
		for i := 0; i < 50; i++ {
			ids[i] = fmt.Sprintf("KR_33730%02d", i+1)
		}
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == opggPageHost {
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "QuotaAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "200", WinRate: 62},
				))
			}
			switch {
			case strings.Contains(r.URL.Path, "/matches/KR_33730") && !strings.HasSuffix(r.URL.Path, "/timeline"):
				detailCalls.Add(1)
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				num, _ := strconv.Atoi(strings.TrimPrefix(mid, "KR_33730"))
				idx := num - 1
				opp := int64(103)
				if idx == 20 || idx == 35 {
					opp = enemyID
				}
				st := baseTime.Add(-time.Duration(idx+1) * time.Hour).UnixMilli()
				resp, err := specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-qa", champID, opp, "mid", st, 1800))
				if onDetail != nil && resp != nil {
					resp = onDetail(r, resp)
				}
				return resp, err
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				timelineCalls.Add(1)
				resp, err := specialistTestResponse(r, http.StatusOK, r334TestTimeline)
				return resp, err
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		_, p := r334SpecialistApp(t, rt)
		t.Cleanup(func() { p.closeSpecialistState() })
		p.setSpecialistOPGGPreScreenFetcher(func(_ context.Context, _ championTopPlayer, _ int64, _ string) ([]specialistOPGGMatchSummary, error) {
			opggCalls.Add(1)
			return []specialistOPGGMatchSummary{
				{
					CreatedAtMS:       baseTime.Add(-21 * time.Hour).UnixMilli(),
					GameLengthSeconds: 1800,
					ChampionID:        champID,
					Position:          "mid",
					OpponentChampID:   enemyID,
					HasRankedOrdinal:  true,
					RankedOrdinal:     20,
				},
				{
					CreatedAtMS:       baseTime.Add(-36 * time.Hour).UnixMilli(),
					GameLengthSeconds: 1800,
					ChampionID:        champID,
					Position:          "mid",
					OpponentChampID:   enemyID,
					HasRankedOrdinal:  true,
					RankedOrdinal:     35,
				},
			}, nil
		})

		// 预置 120s 窗口额度与已就绪的 P0 槽位（带 50 个 knownMatchIDs）。
		p.limitMu.Lock()
		p.rateHosts = map[string]*riotHostRate{
			p.clusterHost(): {
				app: riotRateBucket{
					windows: map[time.Duration]*riotRateWindow{
						120 * time.Second: {limit: 100, used: initialUsed, reset: time.Now().Add(60 * time.Second)},
					},
				},
			},
		}
		p.limitMu.Unlock()

		key := specialistRuneKey(champID, "mid")
		target := p.getOrCreateSpecialistTarget(key, champID, "yasuo", "亚索", "mid")
		target.mu.Lock()
		target.boardLoaded = true
		target.boardExpires = time.Now().Add(time.Hour)
		target.activeEnemy = enemyID
		target.players = []*specialistPlayerSlot{
			{
				meta:               championTopPlayer{Name: "QuotaAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "200", WinRate: 62},
				state:              specialistPlayerStateReady,
				expiresAt:          time.Now().Add(time.Hour),
				puuid:              "puuid-qa",
				knownMatchIDs:      ids,
				knownMatchIDsCount: 50,
				knownMatchIDsAt:    time.Now(),
				runes: []gameplayRecommendationRune{
					{Key: "specialist-0", ChampionID: champID, OpponentChampionID: 103, PlayedAt: baseTime.UnixMilli(), runeMatchID: "KR_3373001", TimelineSettled: true},
				},
			},
		}
		target.mu.Unlock()
		return p, target, &detailCalls, &timelineCalls, &opggCalls
	}

	t.Run("used_55_blocks_same_matchup_start", func(t *testing.T) {
		p, target, detailCalls, timelineCalls, opggCalls := setupReadyTarget(t, 55, nil)
		res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex:     0,
			Progressive:     true,
			EnemyChampionID: enemyID,
			HasLocked:       true,
			Locked:          true,
		})
		if len(res.Runes) != 1 {
			t.Fatalf("foreground ready row should still return: got %d", len(res.Runes))
		}
		time.Sleep(60 * time.Millisecond)
		target.mu.Lock()
		sm := target.sameMatchup[enemyID]
		running := sm != nil && sm.running
		hasTimer := sm != nil && sm.resumeTimer != nil
		target.mu.Unlock()
		if running || opggCalls.Load() != 0 || detailCalls.Load() != 0 || timelineCalls.Load() != 0 {
			t.Fatalf("used=55 must not start same-matchup scan: running=%v opgg=%d detail=%d timeline=%d", running, opggCalls.Load(), detailCalls.Load(), timelineCalls.Load())
		}
		if !hasTimer {
			t.Fatal("used=55 should schedule auto-resume timer for window reset")
		}
	})

	t.Run("used_hits_65_pauses_immediately", func(t *testing.T) {
		p, target, detailCalls, timelineCalls, _ := setupReadyTarget(t, 50, func(_ *http.Request, resp *http.Response) *http.Response {
			// 第 1 次详情响应头将 120s 窗口直接推到 65，触发 65 停止护栏（连后续时间线都不应再发）。
			resp.Header.Set("X-App-Rate-Limit", "100:120")
			resp.Header.Set("X-App-Rate-Limit-Count", "65:120")
			return resp
		})
		_ = p.requestSpecialistRunesWithOptions(context.Background(), champID, "yasuo", "亚索", "mid", specialistRunesRequestOptions{
			PlayerIndex:     0,
			Progressive:     true,
			EnemyChampionID: enemyID,
			HasLocked:       true,
			Locked:          true,
		})
		r281WaitUntil(t, "same-matchup scan pauses cleanly at 65", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			sm := target.sameMatchup[enemyID]
			return sm != nil && !sm.running && sm.resumeTimer != nil
		})
		target.mu.Lock()
		sm := target.sameMatchup[enemyID]
		done := sm.done
		target.mu.Unlock()
		if done {
			t.Fatal("paused scan at 65 must not be marked done")
		}
		if detailCalls.Load() != 1 || timelineCalls.Load() != 0 {
			t.Fatalf("expected 1 detail call and 0 timeline calls after hitting 65, got detail=%d timeline=%d", detailCalls.Load(), timelineCalls.Load())
		}
		// 确认 10 次可见行预留额度毫发无损（剩余 35 > 10）。
		snap := p.riotAppQuotaSnapshot(p.clusterHost(), p.nowTime())
		if snap.remaining <= specialistVisibleSkillReserve {
			t.Fatalf("same-matchup scan encroached on visible reserve: remaining=%d reserve=%d", snap.remaining, specialistVisibleSkillReserve)
		}
	})
}

// TestR337ClientDiagnosticHoverDebouncedAndPrivacyDisclosure 验证：
// 1. handleClientDiagnostic 接收 champselect_hover_debounced（settled/locked/summary）返回 204 并写入脱敏数值日志；
// 2. 非法 reason 或未知身份字段（如 puuid）返回 400；
// 3. /api/privacy 的 specialist-match-index 存储声明已同步包含「对位英雄 ID」。
func TestR337ClientDiagnosticHoverDebouncedAndPrivacyDisclosure(t *testing.T) {
	a := r175App(t)

	for _, reason := range []string{"settled", "locked", "summary"} {
		body := fmt.Sprintf(`{"event":"champselect_hover_debounced","reason":%q,"count":4,"gameId":987654321,"championId":157}`, reason)
		rec := httptest.NewRecorder()
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("reason=%s expected 204, got %d body=%s", reason, rec.Code, rec.Body.String())
		}
	}

	// 非法 reason 拒收 400。
	recBadReason := httptest.NewRecorder()
	a.handleClientDiagnostic(recBadReason, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client",
		strings.NewReader(`{"event":"champselect_hover_debounced","reason":"unknown","count":1}`)))
	if recBadReason.Code != http.StatusBadRequest {
		t.Fatalf("invalid reason expected 400, got %d", recBadReason.Code)
	}

	// 含未知身份字段（如 puuid）必须拒收 400。
	recIdentity := httptest.NewRecorder()
	a.handleClientDiagnostic(recIdentity, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client",
		strings.NewReader(`{"event":"champselect_hover_debounced","reason":"settled","count":1,"puuid":"secret-id"}`)))
	if recIdentity.Code != http.StatusBadRequest {
		t.Fatalf("identity field expected 400, got %d", recIdentity.Code)
	}

	events := r175Events(t, a, "champselect_hover_debounced")
	if len(events) != 3 {
		t.Fatalf("expected 3 recorded champselect_hover_debounced events, got %d", len(events))
	}
	for _, ev := range events {
		if ev["count"] != float64(4) || ev["game_id"] != float64(987654321) || ev["champion_id"] != float64(157) {
			t.Fatalf("unexpected diagnostic payload: %+v", ev)
		}
		if _, leaked := ev["puuid"]; leaked {
			t.Fatalf("diagnostic leaked identity field: %+v", ev)
		}
	}

	// 校验 /api/privacy 中的 specialist-match-index 说明同步包含「对位英雄 ID」。
	recPrivacy := httptest.NewRecorder()
	a.handlePrivacy(recPrivacy, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	if recPrivacy.Code != http.StatusOK {
		t.Fatalf("privacy status=%d", recPrivacy.Code)
	}
	var privacyResp struct {
		Stores []string `json:"stores"`
	}
	if err := json.Unmarshal(recPrivacy.Body.Bytes(), &privacyResp); err != nil {
		t.Fatal(err)
	}
	foundMatchIndexStore := false
	for _, line := range privacyResp.Stores {
		if strings.Contains(line, "specialist-match-index") {
			foundMatchIndexStore = true
			if !strings.Contains(line, "对位英雄 ID") {
				t.Fatalf("specialist-match-index privacy disclosure missing 对位英雄 ID: %s", line)
			}
		}
	}
	if !foundMatchIndexStore {
		t.Fatal("privacy stores missing specialist-match-index")
	}
}
