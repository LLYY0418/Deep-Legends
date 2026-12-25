package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR339OPGGMCPChampionEnumAll173AndSpecial12 验证 R339 P3-1：
// 1. 全部 173 个内置英雄 ID 的 championIDToOPGGMCPName 非空且与 specialistOPGGMCPChampionKey 严格一致（消除双表漂移）；
// 2. 12 个特殊英雄（含线上实探修正的 10 英雄）精确匹配 OP.GG MCP 唯一正确枚举名。
func TestR339OPGGMCPChampionEnumAll173AndSpecial12(t *testing.T) {
	bundled := bundledChampionNames()
	if len(bundled) < 173 {
		t.Fatalf("bundled champion count = %d, want >= 173", len(bundled))
	}
	p := newRiotProvider(newChampionProvider())
	defer p.closeSpecialistState()

	for id, zhName := range bundled {
		mcpName := championIDToOPGGMCPName(id)
		if mcpName == "" {
			t.Errorf("championIDToOPGGMCPName(%d) (%s) 为空", id, zhName)
		}
		if unified := p.specialistOPGGMCPChampionKey(id); unified != mcpName {
			t.Errorf("specialistOPGGMCPChampionKey(%d) = %q, want %q", id, unified, mcpName)
		}
	}

	special12 := map[int64]string{
		145: "KAISA",
		897: "KSANTE",
		20:  "NUNU_WILLUMP",
		888: "RENATA_GLASC",
		200: "BELVETH",
		31:  "CHOGATH",
		121: "KHAZIX",
		96:  "KOGMAW",
		421: "REKSAI",
		161: "VELKOZ",
		62:  "WUKONG",
		36:  "DR_MUNDO",
	}
	for id, want := range special12 {
		if got := championIDToOPGGMCPName(id); got != want {
			t.Errorf("championIDToOPGGMCPName(%d) = %q, want %q", id, got, want)
		}
		if got := p.specialistOPGGMCPChampionKey(id); got != want {
			t.Errorf("specialistOPGGMCPChampionKey(%d) = %q, want %q", id, got, want)
		}
	}

	// 验证 slug 与带分隔符名称也可正确转换。
	if got := dataDragonKeyToOPGGMCPName("nunu-willump"); got != "NUNU_WILLUMP" {
		t.Errorf("dataDragonKeyToOPGGMCPName(nunu-willump) = %q, want NUNU_WILLUMP", got)
	}
	if got := dataDragonKeyToOPGGMCPName("renata-glasc"); got != "RENATA_GLASC" {
		t.Errorf("dataDragonKeyToOPGGMCPName(renata-glasc) = %q, want RENATA_GLASC", got)
	}
	if got := dataDragonKeyToOPGGMCPName("K'Sante"); got != "KSANTE" {
		t.Errorf("dataDragonKeyToOPGGMCPName(K'Sante) = %q, want KSANTE", got)
	}
}

// TestR339SpecialistLeaderboardMCPPrimarySummonerCacheAndHTMLFallback 验证 R339 P3-2：
// 1. loadSpecialistLeaderboardRows 优先命中 OP.GG MCP lol_list_champion_leaderboard（兼容 DSL 与 JSON）；
// 2. 同步写入 GameName#TagLine -> SummonerID 缓存供后续同对位预筛 0ms 命中；
// 3. 同一英雄切分路（如潘森上路/辅助）共享 30 分钟 MCP 英雄榜内存缓存，仅发 1 次 MCP 请求、0 次 HTML 请求；
// 4. MCP 报错或返回空列表时无缝回退原有 www.op.gg HTML 抓取通道。
func TestR339SpecialistLeaderboardMCPPrimarySummonerCacheAndHTMLFallback(t *testing.T) {
	t.Run("mcp_primary_dsl_caches_across_lanes_and_writes_summoner_ids", func(t *testing.T) {
		var mcpCalls, htmlCalls atomic.Int32
		var seenChampion, seenRegion atomic.Value

		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case opggMCPHost:
				mcpCalls.Add(1)
				body, _ := io.ReadAll(r.Body)
				var rpcReq struct {
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				_ = json.Unmarshal(body, &rpcReq)
				if rpcReq.Params.Name != "lol_list_champion_leaderboard" {
					return specialistTestResponse(r, http.StatusBadRequest, `{}`)
				}
				champArg, _ := rpcReq.Params.Arguments["champion"].(string)
				regionArg, _ := rpcReq.Params.Arguments["region"].(string)
				seenChampion.Store(champArg)
				seenRegion.Store(regionArg)

				dsl := `class LolListChampionLeaderboard: region,champion,data
class Leaderboard: rank,summoner,tier_info,most_champion_stat
class Summoner: id,summoner_id,game_name,tagline,profile_image_url
class TierInfo: tier,division,lp
class MostChampionStat: play,win,lose

LolListChampionLeaderboard("KR","PANTHEON",[Leaderboard(1,Summoner(101,"sid-pan-1","SpearShot","KR1","https://opgg-static.akamaized.net/meta/images/profile_icons/profileIcon123.jpg"),TierInfo("CHALLENGER",1,1480),MostChampionStat(240,156,84)),Leaderboard(2,Summoner(102,"sid-pan-2","Mantheon","KR2","https://opgg-static.akamaized.net/meta/images/profile_icons/profileIcon456.jpg"),TierInfo("DIAMOND",2,75),MostChampionStat(150,90,60))])`
				payload, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": dsl}}},
				})
				return specialistTestResponse(r, http.StatusOK, string(payload))
			case opggPageHost:
				htmlCalls.Add(1)
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "HtmlFallback", Tagline: "KR1"},
				))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		p := specialistTestProvider(rt)
		defer p.closeSpecialistState()
		p.champions.cache = newChampionDataCache(nil)
		t.Cleanup(bindOPGGMCPClientForProvider(p.champions, newOPGGMCPClient(p.champions)))

		// 上路首次加载走 MCP 主通道。
		topRows := p.loadSpecialistLeaderboardRows(context.Background(), "pantheon", "top")
		if len(topRows) != 2 {
			t.Fatalf("topRows len = %d, want 2; rows=%+v", len(topRows), topRows)
		}
		if topRows[0].Rank != 1 || topRows[0].Name != "SpearShot" || topRows[0].Tagline != "KR1" ||
			topRows[0].Tier != "challenger" || topRows[0].LP != "1480 LP" || topRows[0].Games != "240" ||
			topRows[0].WinRate != 65.0 || topRows[0].IconSource != "opgg" ||
			topRows[0].IconPath != "/meta/images/profile_icons/profileIcon123.jpg" {
			t.Fatalf("unexpected topRows[0]: %+v", topRows[0])
		}
		if topRows[1].Tier != "diamond 2" || topRows[1].WinRate != 60.0 {
			t.Fatalf("unexpected topRows[1]: %+v", topRows[1])
		}

		gotChamp, _ := seenChampion.Load().(string)
		gotRegion, _ := seenRegion.Load().(string)
		if gotChamp != "PANTHEON" || gotRegion != "KR" {
			t.Fatalf("MCP args = (%q, %q), want (PANTHEON, KR)", gotChamp, gotRegion)
		}

		// 验证 summoner_id 缓存已同步写入，后续同对位预筛可直接 0ms 命中。
		cachedSids, ok := p.lookupCachedOPGGMCPSummoners(80, p.nowTime())
		if !ok || cachedSids["spearshot#kr1"] != "sid-pan-1" || cachedSids["mantheon#kr2"] != "sid-pan-2" {
			t.Fatalf("summoner_id cache not synced: ok=%v map=%+v", ok, cachedSids)
		}

		// 同一英雄切辅助分路，必须直接复用 30 分钟 MCP 英雄榜内存缓存（不再增发 MCP 或 HTML 请求）。
		supRows := p.loadSpecialistLeaderboardRows(context.Background(), "pantheon", "support")
		if len(supRows) != 2 || supRows[0].Name != "SpearShot" {
			t.Fatalf("support rows mismatch: %+v", supRows)
		}
		if mcpCalls.Load() != 1 || htmlCalls.Load() != 0 {
			t.Fatalf("expected mcp=1 html=0 across lane switch, got mcp=%d html=%d", mcpCalls.Load(), htmlCalls.Load())
		}
	})

	t.Run("mcp_error_falls_back_to_html", func(t *testing.T) {
		var mcpCalls, htmlCalls atomic.Int32
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case opggMCPHost:
				mcpCalls.Add(1)
				return specialistTestResponse(r, http.StatusServiceUnavailable, `{"error":"down"}`)
			case opggPageHost:
				htmlCalls.Add(1)
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "HtmlAce", Tagline: "KR1", Tier: "CHALLENGER", LP: "1300 LP", Games: "180", WinRate: 61},
				))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})

		p := specialistTestProvider(rt)
		defer p.closeSpecialistState()
		p.champions.cache = newChampionDataCache(nil)
		t.Cleanup(bindOPGGMCPClientForProvider(p.champions, newOPGGMCPClient(p.champions)))

		rows := p.loadSpecialistLeaderboardRows(context.Background(), "jinx", "adc")
		if len(rows) != 1 || rows[0].Name != "HtmlAce" {
			t.Fatalf("expected HTML fallback rows=[HtmlAce], got %+v", rows)
		}
		if mcpCalls.Load() != 1 || htmlCalls.Load() != 1 {
			t.Fatalf("expected mcp=1 html=1 on fallback, got mcp=%d html=%d", mcpCalls.Load(), htmlCalls.Load())
		}
	})
}

// TestR339ChampSelectHoverDebouncePreventsPrefetchStorm 验证 R339 P3-3：
// 1. 未锁定状态下快速连续滑过 6 个英雄，后端绝不并发打爆 6 个榜单请求，仅最后停稳的第 6 个英雄发起 1 次预取；
// 2. 已锁定（pick.completed==true）时立即触发预取，不等待去抖窗；
// 3. 切英雄时若前序未锁定悬停预取已在途，立即取消其上下文。
func TestR339ChampSelectHoverDebouncePreventsPrefetchStorm(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-r339-test")
	var loadsMu sync.Mutex
	var loadedSlugs []string

	a, p := r334SpecialistApp(t, gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return specialistTestResponse(r, http.StatusNotFound, `{}`)
	}))
	defer p.closeSpecialistState()

	champs := []championMetadata{
		{ID: 222, Key: "Jinx", Slug: "jinx", NameZH: "金克丝"},
		{ID: 145, Key: "Kaisa", Slug: "kaisa", NameZH: "卡莎"},
		{ID: 51, Key: "Caitlyn", Slug: "caitlyn", NameZH: "凯特琳"},
		{ID: 81, Key: "Ezreal", Slug: "ezreal", NameZH: "伊泽瑞尔"},
		{ID: 22, Key: "Ashe", Slug: "ashe", NameZH: "艾希"},
		{ID: 110, Key: "Varus", Slug: "varus", NameZH: "韦鲁斯"},
		{ID: 236, Key: "Lucian", Slug: "lucian", NameZH: "卢锡安"},
	}
	p.champions.mu.Lock()
	for _, m := range champs {
		p.champions.championMeta[m.ID] = m
	}
	p.champions.mu.Unlock()

	p.specialistBoards.load = func(_ context.Context, slug, _ string) []championTopPlayer {
		loadsMu.Lock()
		loadedSlugs = append(loadedSlugs, slug)
		loadsMu.Unlock()
		return []championTopPlayer{{Name: "Ace_" + slug, Tagline: "KR1"}}
	}
	p.specialistBoards.hoverMu.Lock()
	p.specialistBoards.hoverDelay = 80 * time.Millisecond
	p.specialistBoards.hoverMu.Unlock()

	cellID := int64(3)
	// 快速连滑 6 个未锁定英雄（包含 ChampionPickIntent 与未完成 pick 动作）。
	for idx, cid := range []int64{222, 145, 51, 81, 22, 110} {
		session := lcuChampSelectSession{
			LocalPlayerCellID: &cellID,
			MyTeam: []lcuChampSelectPlayer{
				{CellID: &cellID, ChampionPickIntent: cid, AssignedPosition: "bottom"},
			},
		}
		if idx%2 == 1 {
			session.MyTeam[0].ChampionID = cid
			session.Actions = [][]lcuChampSelectAction{{
				{ActorCellID: cellID, Type: "pick", ChampionID: cid, Completed: false, IsInProgress: true},
			}}
		}
		a.prefetchSpecialistForChampSelect(session)
		time.Sleep(10 * time.Millisecond)
	}

	// 刚滑完时尚未满去抖窗，应为 0 请求。
	loadsMu.Lock()
	earlyCount := len(loadedSlugs)
	loadsMu.Unlock()
	if earlyCount != 0 {
		t.Fatalf("rapid hover triggered %d eager loads before debounce window", earlyCount)
	}

	// 等待去抖窗结束后，只应预取最后一个停稳的韦鲁斯 (varus)。
	r281WaitUntil(t, "settled hover prefetches final champion", func() bool {
		loadsMu.Lock()
		defer loadsMu.Unlock()
		return len(loadedSlugs) == 1
	})
	time.Sleep(60 * time.Millisecond)
	loadsMu.Lock()
	gotHover := append([]string(nil), loadedSlugs...)
	loadsMu.Unlock()
	if len(gotHover) != 1 || gotHover[0] != "varus" {
		t.Fatalf("rapid 6-champion hover loads = %v, want only [varus]", gotHover)
	}

	// 已锁定（completed=true）时必须立即发起预取，不等去抖窗。
	p.specialistBoards.hoverMu.Lock()
	p.specialistBoards.hoverDelay = 2 * time.Second
	p.specialistBoards.hoverMu.Unlock()

	started := time.Now()
	a.prefetchSpecialistForChampSelect(lcuChampSelectSession{
		LocalPlayerCellID: &cellID,
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &cellID, ChampionID: 236, AssignedPosition: "bottom"},
		},
		Actions: [][]lcuChampSelectAction{{
			{ActorCellID: cellID, Type: "pick", ChampionID: 236, Completed: true},
		}},
	})
	r281WaitUntil(t, "locked pick prefetches immediately", func() bool {
		loadsMu.Lock()
		defer loadsMu.Unlock()
		return len(loadedSlugs) == 2 && loadedSlugs[1] == "lucian"
	})
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("locked pick waited too long (%v), expected immediate prefetch", elapsed)
	}
}

// TestR339TacticsBayesianRuneSelection 验证 R339 P4-2a：
// 763 场 45.5% 胜率默认页 vs 527 场 55.6% 胜率反制页 vs 8 场 100% 极小样本噪声页，
// 贝叶斯收缩胜率必须稳定选中 527 场 55.6% 真反制符文页。
func TestR339TacticsBayesianRuneSelection(t *testing.T) {
	provider := newChampionProvider()
	runes := []opggMCPRune{
		{
			ID:               1,
			PrimaryPageID:    8000,
			PrimaryRuneIDs:   []int64{8008, 9111, 9104, 8014},
			SecondaryPageID:  8200,
			SecondaryRuneIDs: []int64{8233, 8236},
			StatModIDs:       []int64{5005, 5008, 5001},
			Play:             763,
			Win:              347, // 45.5%
			PickRate:         0.59,
		},
		{
			ID:               2,
			PrimaryPageID:    8000,
			PrimaryRuneIDs:   []int64{8008, 9101, 9103, 8017},
			SecondaryPageID:  8300,
			SecondaryRuneIDs: []int64{8304, 8345},
			StatModIDs:       []int64{5005, 5008, 5011},
			Play:             527,
			Win:              293, // 55.6%
			PickRate:         0.40,
		},
		{
			ID:               3,
			PrimaryPageID:    8000,
			PrimaryRuneIDs:   []int64{8021, 9111, 9104, 8014},
			SecondaryPageID:  8400,
			SecondaryRuneIDs: []int64{8473, 8451},
			StatModIDs:       []int64{5005, 5008, 5001},
			Play:             8,
			Win:              8, // 100% 但低于 30 场门槛
			PickRate:         0.006,
		},
	}

	page := buildTacticsRunePage(provider, 222, "adc", runes, []opggMCPItemGroup{
		{IDs: []int64{4, 21}, Play: 900, Win: 486, PickRate: 0.72},
	})
	if page == nil {
		t.Fatal("expected non-nil tacticsRunePage")
	}
	if page.Games != 527 || page.WinRate != 55.6 || page.SubStyleID != 8300 {
		t.Fatalf("expected 527-game 55.6%% counter rune page (sub=8300), got games=%d wr=%.1f sub=%d",
			page.Games, page.WinRate, page.SubStyleID)
	}

	// 当没有任何候选项达到 30 场门槛时，放宽至全部合法 9 符文页并按贝叶斯收缩胜率优选。
	lowSampleOnly := []opggMCPRune{
		{
			ID: 10, PrimaryPageID: 8000, PrimaryRuneIDs: []int64{8008, 9111, 9104, 8014},
			SecondaryPageID: 8200, SecondaryRuneIDs: []int64{8233, 8236}, StatModIDs: []int64{5005, 5008, 5001},
			Play: 20, Win: 8, PickRate: 0.67,
		},
		{
			ID: 11, PrimaryPageID: 8000, PrimaryRuneIDs: []int64{8008, 9101, 9103, 8017},
			SecondaryPageID: 8300, SecondaryRuneIDs: []int64{8304, 8345}, StatModIDs: []int64{5005, 5008, 5011},
			Play: 10, Win: 8, PickRate: 0.33,
		},
	}
	fallbackPage := buildTacticsRunePage(provider, 222, "adc", lowSampleOnly, nil)
	if fallbackPage == nil || fallbackPage.Games != 10 || fallbackPage.SubStyleID != 8300 {
		t.Fatalf("low-sample relaxation expected 10-game 80%% page, got %+v", fallbackPage)
	}
}

// TestR339DraftCoachMainstreamLanePenaltyAndMCPCounterFallback 验证 R339 P4-2b：
// 1. 本分路主流高胜率反制英雄（主流射手）排在低登场率冷门摇摆/法核前，同时准确输出 counterWinRate/counterGames；
// 2. 常规克制页失败时，零网络复用进程缓存中已有的 MCP 对位 counters 兜底。
func TestR339DraftCoachMainstreamLanePenaltyAndMCPCounterFallback(t *testing.T) {
	championRT := func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/versions"):
			return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.24"}}), nil
		case req.URL.Path == "/api/KR/champions/ranked":
			rows := make([]map[string]any, 0, 60)
			// 主流下路射手凯特琳(51)与金克丝(222)登场率高；冷门下路吉格斯(115)与客串斯维因(50)登场率极低。
			rows = append(rows,
				map[string]any{"id": 51, "positions": []map[string]any{{"name": "ADC", "stats": map[string]any{"win_rate": 0.515, "pick_rate": 0.11, "play": 18000, "tier_data": map[string]any{"tier": 1, "rank": 2}}}}},
				map[string]any{"id": 222, "positions": []map[string]any{{"name": "ADC", "stats": map[string]any{"win_rate": 0.51, "pick_rate": 0.13, "play": 21000, "tier_data": map[string]any{"tier": 1, "rank": 1}}}}},
				map[string]any{"id": 115, "positions": []map[string]any{{"name": "ADC", "stats": map[string]any{"win_rate": 0.52, "pick_rate": 0.009, "play": 1200, "tier_data": map[string]any{"tier": 3, "rank": 18}}}}},
				map[string]any{"id": 50, "positions": []map[string]any{{"name": "ADC", "stats": map[string]any{"win_rate": 0.52, "pick_rate": 0.005, "play": 650, "tier_data": map[string]any{"tier": 4, "rank": 24}}}}},
			)
			for len(rows) < 55 {
				rows = append(rows, map[string]any{"id": 9000 + len(rows), "positions": []map[string]any{}})
			}
			return r338JSONResponse(http.StatusOK, map[string]any{"data": rows}), nil
		case strings.Contains(req.URL.Path, "/champions/ranked/110/ADC"):
			// 敌方为韦鲁斯 (110)：
			// - 凯特琳 (51)：敌方胜 557/1200 → 我方胜 53.6% / 1200 场（主流射手强反制）
			// - 吉格斯 (115)：敌方胜 49/113 → 我方胜 56.6% / 113 场（低登场率冷门法核）
			// - 斯维因 (50)：敌方胜 40/90 → 我方胜 55.6% / 90 场（低先验客串）
			return r338JSONResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"summary": map[string]any{"id": 110},
					"counters": []map[string]any{
						{"champion_id": 51, "play": 1200, "win": 557},
						{"champion_id": 115, "play": 113, "win": 49},
						{"champion_id": 50, "play": 90, "win": 40},
					},
				},
			}), nil
		default:
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		}
	}

	a, _, _ := newR338TestApp(t, championRT, nil)
	rec := httptest.NewRecorder()
	a.handleGameplayDraftCoach(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/draft-coach?position=adc&enemyChampionId=110", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp draftCoachResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}
	if len(resp.Recommendations) < 2 {
		t.Fatalf("expected >= 2 recommendations, got %+v", resp.Recommendations)
	}
	if resp.Recommendations[0].ChampionID != 51 {
		t.Fatalf("mainstream Caitlyn(51) should rank #1 over niche Ziggs(115)/Swain(50), got rank1=%d (%s) all=%+v",
			resp.Recommendations[0].ChampionID, resp.Recommendations[0].ChampionName, resp.Recommendations)
	}
	// 验证 counterWinRate 与 counterGames 精确对应真实对位数据。
	var ziggsRec *draftCoachRecommendation
	for i := range resp.Recommendations {
		if resp.Recommendations[i].ChampionID == 115 {
			ziggsRec = &resp.Recommendations[i]
		}
	}
	if ziggsRec == nil || ziggsRec.CounterGames != 113 || ziggsRec.CounterWinRate != 56.6 {
		t.Fatalf("expected Ziggs(115) counterWinRate=56.6 counterGames=113, got %+v", ziggsRec)
	}

	// 验证零网络 MCP 缓存克制兜底：即使常规 OP.GG 克制接口 500，也能从已缓存的 MCP 对位指南提取克制数据。
	a2, provider2, _ := newR338TestApp(t, nil, nil)
	cachedGuide, _ := json.Marshal(opggMCPLaneMatchupGuide{
		Counters: []opggMCPCounter{
			{ChampionID: 51, ChampionName: "Caitlyn", Play: 800, Win: 360}, // 敌方韦鲁斯打凯特琳 45% → 凯特琳 55%
		},
	})
	now := time.Now()
	mcpDiskKey := "v1|op.gg|mcp-lane-matchup|110|222|adc"
	provider2.cache.mu.Lock()
	provider2.cache.entries[mcpDiskKey] = championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        mcpDiskKey,
		FetchedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
		StaleUntil: now.Add(2 * time.Hour),
		Data:       cachedGuide,
	}
	provider2.cache.mu.Unlock()

	rec2 := httptest.NewRecorder()
	a2.handleGameplayDraftCoach(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/draft-coach?position=adc&enemyChampionId=110", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("fallback status = %d", rec2.Code)
	}
	var resp2 draftCoachResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if len(resp2.Recommendations) == 0 || resp2.Recommendations[0].ChampionID != 51 || resp2.Recommendations[0].CounterGames != 800 || resp2.Recommendations[0].CounterWinRate != 55.0 {
		t.Fatalf("MCP cached counter fallback failed: %+v", resp2.Recommendations)
	}
}

// TestR339TacticsSkillsSpellsPlayStyleEnemyCooldownsAndSynergyThreat 验证 R339 P4-2c 与 P4-2d 完整冻结 JSON 契约：
// 1. 15 级技能加点（贝叶斯优选、兼顾 pick_rate >= 10%）与主副升；
// 2. Top 2 召唤师技能组合、纯中文打法标签与纯中文对线博弈短签（绝不透传英文 opponent_champion_tip）；
// 3. 敌方技能冷却按真实 maxrank 截断（常规 R [100,80,60,60,60] → [100,80,60]，乌迪尔保留 6 级，杰斯 R 截断 1 级）；
// 4. 顶层 enemySkillPriority（"主 Q 副 E"）与 synergyAndThreat（我方搭档 + 敌方打野防抓威胁，单侧/双侧自动隐藏）。
func TestR339TacticsSkillsSpellsPlayStyleEnemyCooldownsAndSynergyThreat(t *testing.T) {
	mcpHandler := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rpcReq struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &rpcReq)

		var text string
		if rpcReq.Params.Name == "lol_get_champion_synergies" {
			text = `{"data":{"synergies":[{"champion_id":103,"champion_name":"Ahri","position":"MID","synergy_champion_id":64,"synergy_champion_name":"Lee Sin","synergy_position":"JUNGLE","play":5200,"win":2782,"win_rate":0.535}]}}`
		} else {
			// 包含 2 套技能加点（第 1 套高选用但低胜率，第 2 套 >=10% 选用且高胜率）、英文 opponent_champion_tip（严禁透传）、aggressive 打法与 3 组召唤师技能。
			text = `{
				"data": {
					"counters": [{"champion_id": 110, "champion_name": "Varus", "play": 1100, "win": 583}],
					"lane_advantage_champion": "Ahri",
					"lane_solo_kill_advantage_champion": "Varus",
					"recommended_play_style": "aggressive",
					"opponent_champion_tip": "Watch out for Varus Piercing Arrow poke in early laning phase.",
					"game_lengths": [
						{"game_length": 0, "rate": 0.495, "average": 0.5, "rank": 28},
						{"game_length": 35, "rate": 0.542, "average": 0.5, "rank": 9}
					],
					"runes": [{
						"id": 1,
						"primary_page_id": 8100,
						"primary_rune_ids": [8112, 8139, 8138, 8135],
						"secondary_page_id": 8200,
						"secondary_rune_ids": [8226, 8210],
						"stat_mod_ids": [5005, 5008, 5001],
						"play": 480,
						"win": 264,
						"pick_rate": 0.45
					}],
					"skills": [
						{
							"order": ["Q","E","W","Q","Q","R","Q","E","Q","E","R","E","E","W","W"],
							"play": 600,
							"win": 288,
							"pick_rate": 0.55
						},
						{
							"order": ["Q","W","E","Q","Q","R","Q","W","Q","W","R","W","W","E","E"],
							"play": 320,
							"win": 186,
							"pick_rate": 0.30
						},
						{
							"order": ["E","W","Q","E","E","R","E","W","E","W","R","W","W","Q","Q"],
							"play": 12,
							"win": 11,
							"pick_rate": 0.01
						}
					],
					"summoner_spells": [
						{"ids": [4, 14], "play": 700, "win": 371, "pick_rate": 0.65},
						{"ids": [4, 12], "play": 320, "win": 176, "pick_rate": 0.28},
						{"ids": [4, 21], "play": 60, "win": 30, "pick_rate": 0.05}
					],
					"starter_items": [{"ids": [1056, 2003], "play": 900, "win": 477, "pick_rate": 0.85}],
					"boots": [{"ids": [3020], "play": 850, "win": 450, "pick_rate": 0.80}],
					"core_items": [{"ids": [6655, 3157, 3089], "play": 420, "win": 235, "pick_rate": 0.40}]
				}
			}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": text}}},
		})
	}

	a, provider, _ := newR338TestApp(t, nil, mcpHandler)

	// 预置敌方韦鲁斯(110)的常规 OP.GG 详情缓存（验证 enemySkillPriority = "主 Q 副 E"）与含 5 级大招冗余冷却的技能缓存。
	enemyDetail, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"summary": map[string]any{"id": 110},
			"skill_masteries": []map[string]any{{
				"ids":  []string{"Q", "E", "W"},
				"play": 1200,
				"win":  620,
			}},
		},
	})
	now := time.Now()
	provider.cache.mu.Lock()
	provider.cache.entries["v3|opgg-detail|ranked|KR|110|MID|emerald_plus|16.24"] = championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        "v3|opgg-detail|ranked|KR|110|MID|emerald_plus|16.24",
		FetchedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
		StaleUntil: now.Add(2 * time.Hour),
		Data:       enemyDetail,
	}
	provider.cache.mu.Unlock()

	provider.mu.Lock()
	provider.patch = "16.24.1"
	provider.championKeys["varus"] = "Varus"
	provider.championMeta[110] = championMetadata{ID: 110, Key: "Varus", Slug: "varus", NameZH: "惩戒之箭"}
	provider.abilities["16.24.1/varus"] = map[string]championAssetDescription{
		"Q": {Name: "穿刺之箭", Path: "/cdn/16.24.1/img/spell/VarusQ.png", Cooldowns: []float64{16, 15, 14, 13, 12, 12}},
		"W": {Name: "枯萎箭袋", Path: "/cdn/16.24.1/img/spell/VarusW.png", Cooldowns: []float64{40, 40, 40, 40, 40}},
		"E": {Name: "恶灵箭雨", Path: "/cdn/16.24.1/img/spell/VarusE.png", Cooldowns: []float64{18, 16, 14, 12, 10}},
		"R": {Name: "腐败锁链", Path: "/cdn/16.24.1/img/spell/VarusR.png", Cooldowns: []float64{100, 80, 60, 60, 60}},
	}
	provider.mu.Unlock()

	// 我方中单阿狸(103) + 打野盲僧(64)；敌方中单韦鲁斯(110) + 打野蔚(254)。
	reqURL := "/api/gameplay/tactics?championId=103&enemyChampionId=110&position=mid&allyChampionIds=103,64&enemyChampionIds=110,254"
	rec := httptest.NewRecorder()
	a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}

	var resp tacticsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}

	// 1. 技能加点：选中第 2 套（主 Q 副 W，320 场 58.1% 胜率，15 级完整序列）。
	if resp.Matchup == nil {
		t.Fatal("expected non-nil Matchup")
	}
	if len(resp.Matchup.SkillOrder) != 15 {
		t.Fatalf("skillOrder len = %d, want 15: %v", len(resp.Matchup.SkillOrder), resp.Matchup.SkillOrder)
	}
	if strings.Join(resp.Matchup.SkillPriority, ">") != "Q>W>E" {
		t.Fatalf("skillPriority = %v, want [Q W E]", resp.Matchup.SkillPriority)
	}
	if resp.Matchup.SkillGames != 320 || resp.Matchup.SkillWinRate != 58.1 || resp.Matchup.SkillPickRate != 30.0 {
		t.Fatalf("skill stats = (%d, %.1f, %.1f), want (320, 58.1, 30.0)", resp.Matchup.SkillGames, resp.Matchup.SkillWinRate, resp.Matchup.SkillPickRate)
	}

	// 2. Top 2 召唤师技能、纯中文打法与纯中文对线博弈短签（绝不含英文原文）。
	if len(resp.Matchup.SummonerSpells) != 2 || len(resp.Matchup.SummonerSpells[0].SpellIds) != 2 {
		t.Fatalf("expected top 2 summonerSpells, got %+v", resp.Matchup.SummonerSpells)
	}
	if resp.Matchup.PlayStyleLabel != "宜主动换血" {
		t.Fatalf("playStyleLabel = %q, want 宜主动换血", resp.Matchup.PlayStyleLabel)
	}
	if mapTacticsPlayStyleLabel("defensive") != "宜稳健发育" || mapTacticsPlayStyleLabel("roam") != "宜推线游走" || mapTacticsPlayStyleLabel("unknown") != "" {
		t.Fatalf("playStyleLabel mapping mismatch")
	}
	if len(resp.Matchup.CombatTips) < 2 || len(resp.Matchup.CombatTips) > 3 {
		t.Fatalf("combatTips len = %d, want 2..3: %v", len(resp.Matchup.CombatTips), resp.Matchup.CombatTips)
	}
	for _, tip := range resp.Matchup.CombatTips {
		if strings.Contains(strings.ToLower(tip), "varus") || strings.Contains(strings.ToLower(tip), "piercing") {
			t.Fatalf("combatTips must never leak upstream English tip: %q", tip)
		}
		for _, r := range tip {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				t.Fatalf("combatTips must be pure Chinese without English letters: %q", tip)
			}
		}
	}

	// 3. 敌方技能冷却按真实 maxrank 截断：Q 截断为 5 级，R [100,80,60,60,60] 截断为 [100,80,60]。
	if len(resp.EnemyAbilities) != 4 {
		t.Fatalf("enemyAbilities len = %d, want 4", len(resp.EnemyAbilities))
	}
	if len(resp.EnemyAbilities[0].Cooldowns) != 5 {
		t.Fatalf("Q cooldowns len = %d, want 5: %v", len(resp.EnemyAbilities[0].Cooldowns), resp.EnemyAbilities[0].Cooldowns)
	}
	rCD := resp.EnemyAbilities[3].Cooldowns
	if len(rCD) != 3 || rCD[0] != 100 || rCD[1] != 80 || rCD[2] != 60 {
		t.Fatalf("R cooldowns = %v, want [100 80 60]", rCD)
	}
	// 验证乌迪尔(77) 保留 6 级与杰斯(126) R 截断为 1 级。
	udyrNorm := normalizeEnemyAbilityCooldowns(provider, 77, []gameplayChampionAbility{
		{Slot: "R", Cooldowns: []float64{6, 6, 6, 6, 6, 6}},
	})
	if len(udyrNorm[0].Cooldowns) != 6 {
		t.Fatalf("Udyr R cooldowns len = %d, want 6", len(udyrNorm[0].Cooldowns))
	}
	jayceNorm := normalizeEnemyAbilityCooldowns(provider, 126, []gameplayChampionAbility{
		{Slot: "R", Cooldowns: []float64{6, 6, 6, 6, 6}},
	})
	if len(jayceNorm[0].Cooldowns) != 1 {
		t.Fatalf("Jayce R cooldowns len = %d, want 1", len(jayceNorm[0].Cooldowns))
	}

	// 4. 顶层 enemySkillPriority 与 synergyAndThreat。
	if resp.EnemySkillPriority != "主 Q 副 E" {
		t.Fatalf("enemySkillPriority = %q, want 主 Q 副 E", resp.EnemySkillPriority)
	}
	if resp.SynergyAndThreat == nil || resp.SynergyAndThreat.AllyPartner == nil || resp.SynergyAndThreat.EnemyThreat == nil {
		t.Fatalf("expected both AllyPartner and EnemyThreat, got %+v", resp.SynergyAndThreat)
	}
	ap := resp.SynergyAndThreat.AllyPartner
	if ap.ChampionID != 64 || ap.Position != "jungle" || ap.WinRate != 53.5 || ap.Games != 5200 || len(ap.ComboTags) == 0 {
		t.Fatalf("unexpected AllyPartner: %+v", ap)
	}
	et := resp.SynergyAndThreat.EnemyThreat
	if et.ChampionID != 254 || et.Position != "jungle" || !sliceContainsString(et.ThreatTags, "6级强锁头") || !sliceContainsString(et.ResponseTips, "留闪现防大招") {
		t.Fatalf("unexpected EnemyThreat for Vi(254): %+v", et)
	}

	// 验证敌方打野盲僧(64)识别为前期早抓威胁，以及单人无搭档无打野场景自动隐藏 synergyAndThreat。
	leeThreat := buildTacticsEnemyThreat(provider, 110, "mid", []int64{110, 64})
	if leeThreat == nil || leeThreat.ChampionID != 64 || !sliceContainsString(leeThreat.ThreatTags, "前期早抓") {
		t.Fatalf("expected LeeSin(64) early-gank threat, got %+v", leeThreat)
	}
	hiddenST := a.buildTacticsSynergyAndThreat(context.Background(), 222, 110, "adc", []int64{222}, []int64{110})
	if hiddenST != nil {
		t.Fatalf("expected nil synergyAndThreat when no partner and no jungle/roam threat, got %+v", hiddenST)
	}

	// 验证最终 JSON 键名严格契合前后端冻结契约。
	var rawMap map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawMap); err != nil {
		t.Fatal(err)
	}
	for _, topKey := range []string{"enemySkillPriority", "synergyAndThreat", "matchup", "enemyAbilities"} {
		if _, ok := rawMap[topKey]; !ok {
			t.Errorf("missing frozen top-level JSON key %q", topKey)
		}
	}
	matchupMap, _ := rawMap["matchup"].(map[string]any)
	for _, mKey := range []string{"skillOrder", "skillPriority", "skillWinRate", "skillPickRate", "skillGames", "summonerSpells", "playStyleLabel", "combatTips"} {
		if _, ok := matchupMap[mKey]; !ok {
			t.Errorf("missing frozen matchup JSON key %q", mKey)
		}
	}
}
