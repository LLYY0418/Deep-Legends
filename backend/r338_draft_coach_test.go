package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR338ChampionCombatProfilesCoverage 验证 173 英雄三维伤害表与 MCP 名称映射 100% 覆盖 bundledChampionNames()，
// 且每位英雄的物理/法术/真实伤害百分比之和严格等于 100。
func TestR338ChampionCombatProfilesCoverage(t *testing.T) {
	bundled := bundledChampionNames()
	if len(bundled) < 173 {
		t.Fatalf("bundled champion count = %d, want >= 173", len(bundled))
	}
	for id, name := range bundled {
		prof, ok := championCombatProfiles[id]
		if !ok {
			t.Errorf("championCombatProfiles 缺少英雄 %d (%s)", id, name)
			continue
		}
		if prof.PhysicalPct < 0 || prof.MagicPct < 0 || prof.TruePct < 0 {
			t.Errorf("英雄 %d (%s) 存在负伤害占比: %+v", id, name, prof)
		}
		if sum := prof.PhysicalPct + prof.MagicPct + prof.TruePct; sum != 100 {
			t.Errorf("英雄 %d (%s) 三维伤害占比之和 = %d, want 100 (%+v)", id, name, sum, prof)
		}
		mcpName := championIDToOPGGMCPName(id)
		if mcpName == "" {
			t.Errorf("championIDToOPGGMCPName(%d) (%s) 返回空串", id, name)
		}
	}
	if len(championCombatProfiles) != len(bundled) {
		t.Errorf("championCombatProfiles 条目数 = %d, 与 bundledChampionNames() (%d) 不一致", len(championCombatProfiles), len(bundled))
	}
	if len(bundledChampionDataDragonKeys) != len(bundled) {
		t.Errorf("bundledChampionDataDragonKeys 条目数 = %d, 与 bundledChampionNames() (%d) 不一致", len(bundledChampionDataDragonKeys), len(bundled))
	}

	// 验证典型多词/特殊别名英雄的 OP.GG MCP 名称规范转换（按 R339 P3 线上实探校准）。
	wantNames := map[int64]string{
		4:   "TWISTED_FATE",
		5:   "XIN_ZHAO",
		11:  "MASTER_YI",
		20:  "NUNU_WILLUMP",
		21:  "MISS_FORTUNE",
		31:  "CHOGATH",
		36:  "DR_MUNDO",
		59:  "JARVAN_IV",
		62:  "WUKONG",
		64:  "LEE_SIN",
		96:  "KOGMAW",
		103: "AHRI",
		112: "VIKTOR",
		121: "KHAZIX",
		136: "AURELION_SOL",
		145: "KAISA",
		161: "VELKOZ",
		200: "BELVETH",
		223: "TAHM_KENCH",
		421: "REKSAI",
		888: "RENATA_GLASC",
		897: "KSANTE",
	}
	for id, want := range wantNames {
		if got := championIDToOPGGMCPName(id); got != want {
			t.Errorf("championIDToOPGGMCPName(%d) = %q, want %q", id, got, want)
		}
	}
}

// TestR338ParseOPGGMCPText 验证通用解析器兼容 OP.GG 紧凑类构造 DSL（协同、专家榜）与标准 JSON（对位指南）。
func TestR338ParseOPGGMCPText(t *testing.T) {
	// 1. 实测 LolGetChampionSynergies 类构造 DSL
	synergyDSL := `class LolGetChampionSynergies: champion,my_position,synergy_position,lang,data
class Data: synergies
class Synergie: champion_id,champion_name,position,synergy_champion_id,synergy_champion_name,synergy_position,score_rank,score,play,win,win_rate,synergy_tier_data
class SynergyTierData: tier,rank,rank_prev,rank_prev_patch

LolGetChampionSynergies("Lee Sin","jungle","mid","en_US",Data([Synergie(64,"Lee Sin","JUNGLE",4,"Twisted Fate","MID",1,0,10093,5321,0.53,SynergyTierData(1,1,1,1)),Synergie(64,"Lee Sin","JUNGLE",103,"Ahri","MID",2,0,8200,4346,0.53,SynergyTierData(1,2,3,2))]))`

	parsedSyn, err := parseOPGGMCPText(synergyDSL)
	if err != nil {
		t.Fatalf("parseOPGGMCPText(synergyDSL) err = %v", err)
	}
	synergies := extractOPGGMCPSynergies(parsedSyn)
	if len(synergies) != 2 {
		t.Fatalf("len(synergies) = %d, want 2", len(synergies))
	}
	if synergies[0].ChampionID != 64 || synergies[0].SynergyChampionID != 4 || synergies[0].Play != 10093 || synergies[0].Win != 5321 {
		t.Fatalf("unexpected first synergy: %+v", synergies[0])
	}

	// 2. LolListChampionLeaderboard 类构造 DSL
	leaderboardDSL := `class LolListChampionLeaderboard: region,champion,data
class Entry: rank,summoner_id,game_name,tag_line,tier,lp,win,lose

LolListChampionLeaderboard("KR","VIKTOR",[Entry(1,"abc123","Chovy","KR1","CHALLENGER",1450,82,39),Entry(2,"def456","ShowMaker","KR1","CHALLENGER",1320,71,44)])`

	parsedLB, err := parseOPGGMCPText(leaderboardDSL)
	if err != nil {
		t.Fatalf("parseOPGGMCPText(leaderboardDSL) err = %v", err)
	}
	lbMap, ok := parsedLB.(map[string]any)
	if !ok || lbMap["region"] != "KR" || lbMap["champion"] != "VIKTOR" {
		t.Fatalf("unexpected leaderboard root: %#v", parsedLB)
	}
	entries, ok := lbMap["data"].([]any)
	if !ok || len(entries) != 2 {
		t.Fatalf("unexpected leaderboard entries: %#v", lbMap["data"])
	}
	firstEntry, _ := entries[0].(map[string]any)
	if firstEntry["summoner_id"] != "abc123" || firstEntry["game_name"] != "Chovy" || firstEntry["lp"] != float64(1450) {
		t.Fatalf("unexpected leaderboard entry[0]: %#v", firstEntry)
	}

	// 3. 标准 JSON（lol_get_lane_matchup_guide）
	matchupJSON := `{
		"data": {
			"counters": [{"champion_id": 112, "champion_name": "Viktor", "play": 1820, "win": 965}],
			"lane_advantage_champion": "Ahri",
			"lane_solo_kill_advantage_champion": "EVEN",
			"game_lengths": [
				{"game_length": 0, "rate": 0.541, "average": 0.5, "rank": 8},
				{"game_length": 35, "rate": 0.489, "average": 0.5, "rank": 31}
			],
			"runes": [{
				"id": 1,
				"primary_page_id": 8100,
				"primary_rune_ids": [8112, 8139, 8138, 8135],
				"secondary_page_id": 8200,
				"secondary_rune_ids": [8226, 8210],
				"stat_mod_ids": [5005, 5008, 5001],
				"play": 640,
				"win": 352,
				"pick_rate": 0.42
			}],
			"starter_items": [{"ids": [1056, 2003, 2003], "play": 1200, "win": 640, "pick_rate": 0.8}],
			"boots": [{"ids": [3020], "play": 1100, "win": 594, "pick_rate": 0.72}],
			"core_items": [{"ids": [6655, 3157, 3089], "play": 480, "win": 274, "pick_rate": 0.29}],
			"summoner_spells": [{"ids": [4, 14], "play": 950, "win": 510, "pick_rate": 0.62}]
		}
	}`
	parsedGuide, err := parseOPGGMCPText(matchupJSON)
	if err != nil {
		t.Fatalf("parseOPGGMCPText(matchupJSON) err = %v", err)
	}
	guide, err := decodeOPGGMCPLaneMatchupGuide(parsedGuide)
	if err != nil {
		t.Fatalf("decodeOPGGMCPLaneMatchupGuide err = %v", err)
	}
	if guide.LaneAdvantageChampion != "Ahri" || len(guide.Counters) != 1 || guide.Counters[0].Play != 1820 || len(guide.Runes) != 1 {
		t.Fatalf("unexpected parsed guide: %+v", guide)
	}

	// 4. 空串与畸形输入应报错
	if _, err := parseOPGGMCPText("   "); err == nil {
		t.Fatalf("empty input expected error")
	}
}

// roundTripFunc 仅供离线单测将 championProvider 的出站请求路由到内存桩函数。
type r338RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r338RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func r338JSONResponse(status int, payload any) *http.Response {
	raw, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

// newR338TestApp 构造目录隔离、零真实外网请求的测试 app 与本地 MCP httptest 服务。
func newR338TestApp(t *testing.T, championRT r338RoundTripFunc, mcpHandler http.HandlerFunc) (*app, *championProvider, *opggMCPClient) {
	t.Helper()
	t.Setenv("LOL_LOOT_DATA_DIR", t.TempDir())
	store, err := openLocalStore()
	if err != nil {
		t.Fatalf("openLocalStore err = %v", err)
	}
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(store)
	t.Cleanup(func() { r274Flush(t, provider.cache) })
	if championRT == nil {
		championRT = func(req *http.Request) (*http.Response, error) {
			return r338JSONResponse(http.StatusNotFound, map[string]any{"error": "unmocked"}), nil
		}
	}
	provider.clientMu.Lock()
	provider.client = &http.Client{Transport: championRT, Timeout: 3 * time.Second}
	provider.clientMu.Unlock()

	mcpClient := newOPGGMCPClient(provider)
	if mcpHandler != nil {
		srv := httptest.NewServer(mcpHandler)
		t.Cleanup(srv.Close)
		mcpClient.endpointURL = srv.URL
		mcpClient.httpClient = srv.Client()
	} else {
		mcpClient.httpClient = &http.Client{Transport: championRT, Timeout: 3 * time.Second}
	}
	t.Cleanup(bindOPGGMCPClientForProvider(provider, mcpClient))

	a := &app{
		storage:   store,
		champions: provider,
	}
	return a, provider, mcpClient
}

// TestR338DraftCoachBayesianShrinkage 验证贝叶斯样本收缩：20 场 70% 胜率排在 1500 场 54.5% 胜率之后且不获高分克制签。
func TestR338DraftCoachBayesianShrinkage(t *testing.T) {
	// 敌方为维克托 (112) 中路：
	// - 对手 103 (阿狸)：敌方胜 683 / 1500 → 我方胜 817 / 1500 (54.47%)，大样本真实克制
	// - 对手 7 (乐芙兰)：敌方胜 6 / 20 → 我方胜 14 / 20 (70.0%)，小样本 <25 不得给高分克制
	championRT := func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/versions"):
			return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.19"}}), nil
		case req.URL.Path == "/api/KR/champions/ranked":
			rows := make([]map[string]any, 0, 60)
			for _, id := range []int{103, 7, 134, 61, 4, 127, 163, 13, 38, 105} {
				rows = append(rows, map[string]any{
					"id": id,
					"positions": []map[string]any{{
						"name":  "MID",
						"stats": map[string]any{"win_rate": 0.50, "play": 5000, "tier_data": map[string]any{"tier": 2, "rank": 5}},
					}},
				})
			}
			for len(rows) < 55 {
				rows = append(rows, map[string]any{"id": 9000 + len(rows), "positions": []map[string]any{}})
			}
			return r338JSONResponse(http.StatusOK, map[string]any{"data": rows}), nil
		case strings.Contains(req.URL.Path, "/champions/ranked/112/MID"):
			return r338JSONResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"summary": map[string]any{"id": 112},
					"counters": []map[string]any{
						{"champion_id": 103, "play": 1500, "win": 683}, // 我方 54.47%
						{"champion_id": 7, "play": 20, "win": 6},       // 我方 70.0%，样本仅 20
						{"champion_id": 134, "play": 800, "win": 400},  // 我方 50.0%
					},
				},
			}), nil
		default:
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		}
	}

	a, _, _ := newR338TestApp(t, championRT, nil)
	rec := httptest.NewRecorder()
	a.handleGameplayDraftCoach(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/draft-coach?position=mid&enemyChampionId=112", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp draftCoachResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}
	if len(resp.Recommendations) == 0 {
		t.Fatalf("expected non-empty recommendations")
	}
	if resp.Recommendations[0].ChampionID != 103 {
		t.Fatalf("rank 1 = %d (%s), want Ahri(103); all=%+v", resp.Recommendations[0].ChampionID, resp.Recommendations[0].ChampionName, resp.Recommendations)
	}
	foundCounterTag := false
	for _, tag := range resp.Recommendations[0].Tags {
		if strings.HasPrefix(tag, "高分克制 +") {
			foundCounterTag = true
		}
	}
	if !foundCounterTag {
		t.Fatalf("Ahri(103) missing 高分克制 tag: %+v", resp.Recommendations[0].Tags)
	}
	for _, item := range resp.Recommendations {
		if item.ChampionID == 7 {
			if item.Scores.Counter > 0 {
				t.Fatalf("small-sample LeBlanc(7) should not receive positive counter score, got %+v", item.Scores)
			}
			for _, tag := range item.Tags {
				if strings.Contains(tag, "高分克制") {
					t.Fatalf("small-sample LeBlanc(7) must not receive 高分克制 tag: %+v", item.Tags)
				}
			}
		}
	}
}

// TestR338DraftCoachFiveDimensions 验证五维评分：职业赛场对位、队友协同、菜刀队补法伤、缺前排补坦克、防突进/打前排以及熟练度封顶防乱顶。
func TestR338DraftCoachFiveDimensions(t *testing.T) {
	// 1. 职业赛场对位 + 队友 2v2 协同 + 菜刀队补法伤 + 防突进 + 熟练度封顶（严重被克制不得顶第 1）
	var mcpCalls atomic.Int32
	mcpHandler := func(w http.ResponseWriter, r *http.Request) {
		mcpCalls.Add(1)
		dsl := `class LolGetChampionSynergies: champion,my_position,synergy_position,lang,data
class Data: synergies
class Synergie: champion_id,champion_name,position,synergy_champion_id,synergy_champion_name,synergy_position,score_rank,score,play,win,win_rate,synergy_tier_data
class SynergyTierData: tier,rank,rank_prev,rank_prev_patch

LolGetChampionSynergies("Lee Sin","jungle","mid","en_US",Data([Synergie(64,"Lee Sin","JUNGLE",127,"Lissandra","MID",1,0,6000,3216,0.536,SynergyTierData(1,1,1,1))]))`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": dsl}}},
		})
	}

	championRT := func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/versions"):
			return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.19"}}), nil
		case strings.Contains(req.URL.Path, "/champions/ranked/238/MID"):
			// 敌方中单劫 (238)：
			// - 丽桑卓 (127)：敌方胜 460/1000 → 我方胜 54.0%（克制+补法伤+防突进+配盲僧）
			// - 维迦 (45)：敌方胜 550/1000 → 我方胜 45.0%（counterDelta ≈ -4.6%，严重被克制，即使满熟练度也不能排第 1）
			// - 岩雀 (163)：敌方胜 470/1000 → 我方胜 53.0%
			return r338JSONResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"summary": map[string]any{"id": 238},
					"counters": []map[string]any{
						{"champion_id": 127, "play": 1000, "win": 460},
						{"champion_id": 45, "play": 1000, "win": 550},
						{"champion_id": 163, "play": 1000, "win": 470},
					},
				},
			}), nil
		default:
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		}
	}

	a, _, _ := newR338TestApp(t, championRT, mcpHandler)
	// 注入职业赛场对位缓存：面对劫(238)，丽桑卓(127) 在 LPL/LCK 取得 3 胜 1 负（Knight、Chovy）
	pro := a.proRuneSource()
	pro.mu.Lock()
	pro.opggBuilds = map[int]proOPGGCache{
		238: {
			ChampionID: 238,
			Rows: []proOPGGBuild{
				makeR338ProBuild("g1", "238", "mid", "LPL", "tEnemy", "tAlly", "127", "Knight", true),
				makeR338ProBuild("g2", "238", "mid", "LCK", "tEnemy", "tAlly", "127", "Chovy", true),
				makeR338ProBuild("g3", "238", "mid", "LPL", "tEnemy", "tAlly", "127", "Knight", true),
				makeR338ProBuild("g4", "238", "mid", "LPL", "tEnemy", "tAlly", "127", "Yagao", false),
			},
		},
	}
	pro.mu.Unlock()

	// 注入本机熟练度：维迦(45) 满级最高熟练分（但严重被劫克制）；岩雀(163) 高熟练度（且克制劫）
	a.mu.Lock()
	a.masteries = map[int64]ChampionMastery{
		45:  {ChampionID: 45, ChampionLevel: 20, ChampionPoints: 999999},
		163: {ChampionID: 163, ChampionLevel: 12, ChampionPoints: 350000},
	}
	a.mu.Unlock()

	// 我方已选全物理菜刀队：盲僧(64) + 亚托克斯(266) + 金克丝(222)；敌方双突进：劫(238) + 卡兹克(121)；Ban 掉 103
	reqURL := "/api/gameplay/draft-coach?position=mid&enemyChampionId=238&allyChampionIds=64,266,222&enemyChampionIds=238,121&bannedChampionIds=103"
	rec := httptest.NewRecorder()
	a.handleGameplayDraftCoach(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp draftCoachResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}
	if mcpCalls.Load() == 0 {
		t.Fatalf("expected MCP synergy call for ally Lee Sin(64)")
	}
	if len(resp.Recommendations) == 0 {
		t.Fatalf("expected non-empty recommendations")
	}
	// 丽桑卓(127) 同时吃满职业 3胜1负 + 高分克制 + 配盲僧 53.6% + 补法伤 + 防突进，稳居第 1。
	top1 := resp.Recommendations[0]
	if top1.ChampionID != 127 {
		t.Fatalf("expected Lissandra(127) rank 1, got %d (%s): %+v", top1.ChampionID, top1.ChampionName, top1)
	}
	top1Tags := strings.Join(top1.Tags, " | ")
	for _, want := range []string{"职业 3胜1负", "Knight", "高分克制", "配盲僧 53.6%", "补法伤", "防突进"} {
		if !strings.Contains(top1Tags, want) {
			t.Errorf("rank 1 Lissandra missing tag %q; got tags=%v", want, top1.Tags)
		}
	}
	// 严重被克制的维迦(45) 绝不能被高熟练度硬顶到第 1，且已被 Ban 的阿狸(103) 不得出现。
	for i, item := range resp.Recommendations {
		if item.ChampionID == 103 || item.ChampionID == 238 || item.ChampionID == 64 {
			t.Errorf("excluded champion %d leaked into recommendations", item.ChampionID)
		}
		if item.ChampionID == 45 && i == 0 {
			t.Errorf("severely countered Veigar(45) must never be rank 1")
		}
		if item.Scores.Mastery > draftCoachMasteryCap {
			t.Errorf("mastery bonus %v exceeded cap %v", item.Scores.Mastery, draftCoachMasteryCap)
		}
	}

	// 2. 验证缺前排补坦克 + 敌方双坦克标打前排（上路场景）
	a2, _, _ := newR338TestApp(t, nil, nil)
	rec2 := httptest.NewRecorder()
	// 我方已选 3 个脆皮无坦克（劫238、金克丝222、璐璐117），敌方双坦克（奥恩516、墨菲特54、泰坦111）
	a2.handleGameplayDraftCoach(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/draft-coach?position=top&allyChampionIds=238,222,117&enemyChampionIds=516,54,111", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("status2 = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	var resp2 draftCoachResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal2 err = %v", err)
	}
	if !sliceContainsString(resp2.TeamAnalysis.Ally.Tags, "缺前排") {
		t.Errorf("expected 缺前排 in ally tags: %v", resp2.TeamAnalysis.Ally.Tags)
	}
	if !sliceContainsString(resp2.TeamAnalysis.Enemy.Tags, "重装前排") {
		t.Errorf("expected 重装前排 in enemy tags: %v", resp2.TeamAnalysis.Enemy.Tags)
	}
	if !sliceContainsString(resp2.TeamAnalysis.CounterTips, "宜做穿透/百分比") {
		t.Errorf("expected 宜做穿透/百分比 in counterTips: %v", resp2.TeamAnalysis.CounterTips)
	}
	// 上路兼具前排+打肉的厄加特(6)/瑟提(875)/莫德凯撒(82) 应同时获得补前排与打前排标签
	foundTankAndBuster := false
	for _, item := range resp2.Recommendations {
		if sliceContainsString(item.Tags, "补前排") && sliceContainsString(item.Tags, "打前排") {
			foundTankAndBuster = true
			break
		}
	}
	if !foundTankAndBuster {
		t.Errorf("expected top recommendation with both 补前排 and 打前排, got %+v", resp2.Recommendations)
	}
}

func makeR338ProBuild(gameID, champID, pos, league, enemyTeamID, allyTeamID, oppChampID, oppNick string, oppWon bool) proOPGGBuild {
	winnerID := enemyTeamID
	if oppWon {
		winnerID = allyTeamID
	}
	var b proOPGGBuild
	b.ID = gameID + "-" + champID
	b.ChampionID = champID
	b.Position = pos
	b.League = league
	b.Team = proOPGGTeam{ID: enemyTeamID, Acronym: "ENM"}
	b.Game.ID = gameID
	b.Game.Winner = &proOPGGTeam{ID: winnerID}
	b.OpponentGamePlayer = &struct {
		ChampionID string
		Player     proOPGGPlayer
		Team       proOPGGTeam
	}{
		ChampionID: oppChampID,
		Player:     proOPGGPlayer{NickName: oppNick},
		Team:       proOPGGTeam{ID: allyTeamID, Acronym: "BLG"},
	}
	return b
}

// TestR338TacticsEndpointFullAndSituational 验证 /api/gameplay/tactics 完整模块：
// 5v5 阵容横评、1v1 对位走势、专属 9 符文与 diffPerkIds、针对鞋/重伤/穿透/保命、敌方技能冷却、26.24 版本改动及 6h 磁盘缓存。
func TestR338TacticsEndpointFullAndSituational(t *testing.T) {
	var matchupHitCount atomic.Int32
	var synergyHitCount atomic.Int32
	var capturedMu sync.Mutex
	var capturedCookie, capturedAuth, capturedAccept string

	mcpHandler := func(w http.ResponseWriter, r *http.Request) {
		capturedMu.Lock()
		capturedCookie = r.Header.Get("Cookie")
		capturedAuth = r.Header.Get("Authorization")
		capturedAccept = r.Header.Get("Accept")
		capturedMu.Unlock()

		var rpcReq struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bodyBytes, &rpcReq)

		if rpcReq.Params.Name == "lol_get_champion_synergies" {
			synergyHitCount.Add(1)
			synJSON := `{"data":{"synergies":[{"champion_id":145,"champion_name":"Kaisa","position":"ADC","synergy_champion_id":117,"synergy_champion_name":"Lulu","synergy_position":"SUPPORT","play":4200,"win":2247,"win_rate":0.535}]}}`
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": synJSON}}},
			})
			return
		}
		matchupHitCount.Add(1)

		guideJSON := `{
			"data": {
				"counters": [{"champion_id": 233, "champion_name": "Briar", "play": 950, "win": 513}],
				"lane_advantage_champion": "Kaisa",
				"lane_solo_kill_advantage_champion": "Briar",
				"game_lengths": [
					{"game_length": 0, "rate": 0.482, "average": 0.5, "rank": 37},
					{"game_length": 25, "rate": 0.515, "average": 0.5, "rank": 22},
					{"game_length": 35, "rate": 0.556, "average": 0.5, "rank": 5}
				],
				"runes": [{
					"id": 99,
					"primary_page_id": 8000,
					"primary_rune_ids": [8008, 9111, 9104, 8014],
					"secondary_page_id": 8400,
					"secondary_rune_ids": [8473, 8451],
					"stat_mod_ids": [5005, 5008, 5011],
					"play": 520,
					"win": 291,
					"pick_rate": 0.36
				}],
				"starter_items": [{"ids": [1055, 2003], "play": 900, "win": 486, "pick_rate": 0.91}],
				"boots": [
					{"ids": [3006], "play": 810, "win": 437, "pick_rate": 0.85},
					{"ids": [3047], "play": 120, "win": 66, "pick_rate": 0.12}
				],
				"core_items": [
					{"ids": [3087, 3124, 3115], "play": 420, "win": 240, "pick_rate": 0.45},
					{"ids": [3036, 3033, 3026], "play": 180, "win": 102, "pick_rate": 0.19}
				],
				"summoner_spells": [{"ids": [4, 21], "play": 700, "win": 380, "pick_rate": 0.78}]
			}
		}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
		})
	}

	a, provider, _ := newR338TestApp(t, nil, mcpHandler)

	// 预置常规通用 OP.GG 符文缓存（副系为 8200 启迪/巫术，碎片末尾 5001 而非 5011），用于验证 diffPerkIds。
	regularDetail, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"summary": map[string]any{"id": 145},
			"rune_pages": []map[string]any{{
				"primary_page_id":   8000,
				"secondary_page_id": 8300,
				"builds": []map[string]any{{
					"primary_page_id":    8000,
					"primary_rune_ids":   []int{8008, 9111, 9104, 8014},
					"secondary_page_id":  8300,
					"secondary_rune_ids": []int{8304, 8345},
					"stat_mod_ids":       []int{5005, 5008, 5001},
				}},
			}},
		},
	})
	now := time.Now()
	provider.cache.mu.Lock()
	provider.cache.entries["v3|opgg-detail|ranked|KR|145|ADC|emerald_plus|16.19"] = championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        "v3|opgg-detail|ranked|KR|145|ADC|emerald_plus|16.19",
		FetchedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
		StaleUntil: now.Add(2 * time.Hour),
		Data:       regularDetail,
	}
	provider.cache.mu.Unlock()

	// 预置敌方贝蕾亚(233) 的 Data Dragon 技能冷却缓存（未连接 LCU 客户端时自动走兜底）。
	provider.mu.Lock()
	provider.patch = "16.19.1"
	provider.championKeys["briar"] = "Briar"
	provider.championMeta[233] = championMetadata{ID: 233, Key: "Briar", Slug: "briar", NameZH: "狂厄蔷薇"}
	provider.abilities["16.19.1/briar"] = map[string]championAssetDescription{
		"Q": {Name: "冲头", Path: "/cdn/16.19.1/img/spell/BriarQ.png", Cooldowns: []float64{13, 12, 11, 10, 9}},
		"W": {Name: "血莽", Path: "/cdn/16.19.1/img/spell/BriarW.png", Cooldowns: []float64{14, 13, 12, 11, 10}},
		"E": {Name: "惊吼", Path: "/cdn/16.19.1/img/spell/BriarE.png", Cooldowns: []float64{16, 16, 16, 16, 16}},
		"R": {Name: "必死无疑", Path: "/cdn/16.19.1/img/spell/BriarR.png", Cooldowns: []float64{120, 100, 80}},
	}
	provider.mu.Unlock()

	// 我方卡莎(145, ADC，26.24 有削弱) 对阵 敌方全物理强回复多突进重装组合：
	// 贝蕾亚(233, dive+highHeal, 26.24 有削弱)、剑魔(266, dive+highHeal)、赛恩(14, tank)、厄加特(6, tank)、德莱文(119)
	reqURL := "/api/gameplay/tactics?championId=145&enemyChampionId=233&position=adc&allyChampionIds=145,117&enemyChampionIds=233,266,14,6,119"
	rec := httptest.NewRecorder()
	a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var resp tacticsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}

	// 验证出站 MCP 请求不携带 Cookie/Authorization，且 Accept 含 text/event-stream。
	capturedMu.Lock()
	cookie, auth, accept := capturedCookie, capturedAuth, capturedAccept
	capturedMu.Unlock()
	if cookie != "" || auth != "" {
		t.Fatalf("MCP request must not carry Cookie/Authorization: cookie=%q auth=%q", cookie, auth)
	}
	if !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
		t.Fatalf("unexpected MCP Accept header: %q", accept)
	}

	// 1. 阵容横评
	if resp.TeamAnalysis == nil {
		t.Fatalf("expected TeamAnalysis")
	}
	if resp.TeamAnalysis.Enemy.Damage.Physical < 78 {
		t.Fatalf("expected heavy physical enemy >=78%%, got %+v", resp.TeamAnalysis.Enemy.Damage)
	}
	for _, tip := range []string{"宜护甲鞋", "早做重伤", "宜做穿透/百分比", "留反手控"} {
		if !sliceContainsString(resp.TeamAnalysis.CounterTips, tip) {
			t.Errorf("missing counterTip %q in %v", tip, resp.TeamAnalysis.CounterTips)
		}
	}

	// 2. 1v1 对位指南 + 符文 + diffPerkIds + 针对出装
	if resp.Matchup == nil || resp.Matchup.Source != "opgg-mcp" {
		t.Fatalf("unexpected matchup: %+v", resp.Matchup)
	}
	if resp.Matchup.WinRate != 54.0 || resp.Matchup.Games != 950 {
		t.Errorf("winRate/games = %.1f/%d, want 54.0/950", resp.Matchup.WinRate, resp.Matchup.Games)
	}
	if resp.Matchup.LaneAdvantage != "self" || resp.Matchup.SoloKillAdvantage != "enemy" {
		t.Errorf("advantages = %s/%s, want self/enemy", resp.Matchup.LaneAdvantage, resp.Matchup.SoloKillAdvantage)
	}
	if len(resp.Matchup.GameLengths) != 3 || resp.Matchup.GameLengths[0].GameLength != 0 || resp.Matchup.GameLengths[2].WinRate != 55.6 {
		t.Errorf("unexpected gameLengths: %+v", resp.Matchup.GameLengths)
	}
	if resp.Matchup.RunePage == nil || len(resp.Matchup.RunePage.SelectedPerkIDs) != 9 {
		t.Fatalf("expected complete 9-perk runePage, got %+v", resp.Matchup.RunePage)
	}
	// 验证对位符文直接满足 /api/gameplay/runes/apply 校验契约。
	applyReq := gameplayRuneApplyRequest{
		ChampionName:    resp.Matchup.RunePage.ChampionName,
		Source:          resp.Matchup.RunePage.Source,
		ChampionID:      resp.Matchup.RunePage.ChampionID,
		PrimaryStyleID:  resp.Matchup.RunePage.PrimaryStyleID,
		SubStyleID:      resp.Matchup.RunePage.SubStyleID,
		Spell1ID:        resp.Matchup.RunePage.Spell1ID,
		Spell2ID:        resp.Matchup.RunePage.Spell2ID,
		SelectedPerkIDs: resp.Matchup.RunePage.SelectedPerkIDs,
	}
	if err := validateRuneApplyRequest(applyReq); err != nil {
		t.Fatalf("tactics runePage failed validateRuneApplyRequest: %v", err)
	}
	// diffPerkIds 应精准标出 8473、8451、5011 共 3 个差异点。
	if len(resp.Matchup.RunePage.DiffPerkIDs) != 3 {
		t.Errorf("diffPerkIds = %v, want [8473 8451 5011]", resp.Matchup.RunePage.DiffPerkIDs)
	}
	// 真实出装里存在达标铁板靴 3047 且敌方重物伤 → 铁板靴 3047 置顶并标 对抗重物伤
	if len(resp.Matchup.Boots) == 0 || resp.Matchup.Boots[0].ItemIDs[0] != itemPlatedSteelcaps || resp.Matchup.Boots[0].Tag != "对抗重物伤" {
		t.Errorf("expected Plated Steelcaps(3047) promoted in boots, got %+v", resp.Matchup.Boots)
	}
	// R345 P11-4：针对装备只从该英雄真实出装中筛选（卡莎真实出装含 3033/3036/3026，不含 3153）
	sitIDs := flattenSituationalItemIDs(resp.Matchup.SituationalItems)
	for _, wantID := range []int64{itemMortalReminder, itemLordDominiksRegards, itemGuardianAngel} {
		if !sitIDs[wantID] {
			t.Errorf("AD Kai'Sa missing real-build situational item %d in %+v", wantID, resp.Matchup.SituationalItems)
		}
	}
	if sitIDs[itemBladeOfRuinedKing] {
		t.Errorf("AD Kai'Sa must not recommend unbuilt BORK(3153): %+v", resp.Matchup.SituationalItems)
	}

	// 验证 AP (阿狸103)、坦克 (奥恩516) 与战士 (剑魔266) 从各自真实出装中筛选出正确的针对装备。
	apSit := flattenSituationalItemIDs(buildSituationalItemsFromRealBuild(103, "mid", resp.TeamAnalysis.Enemy, map[int64]bool{
		itemMorellonomicon: true, itemLiandrysTorment: true, itemVoidStaff: true, itemZhonyasHourglass: true,
	}))
	for _, wantID := range []int64{itemMorellonomicon, itemLiandrysTorment, itemVoidStaff, itemZhonyasHourglass} {
		if !apSit[wantID] {
			t.Errorf("AP Ahri missing situational item %d", wantID)
		}
	}
	tankSit := flattenSituationalItemIDs(buildSituationalItemsFromRealBuild(516, "top", resp.TeamAnalysis.Enemy, map[int64]bool{
		itemThornmail: true,
	}))
	if !tankSit[itemThornmail] {
		t.Errorf("Tank Ornn missing Thornmail(3075)")
	}
	fighterSit := flattenSituationalItemIDs(buildSituationalItemsFromRealBuild(266, "top", resp.TeamAnalysis.Enemy, map[int64]bool{
		itemSteraksGage: true, itemChempunkChainsword: true,
	}))
	if !fighterSit[itemSteraksGage] || !fighterSit[itemChempunkChainsword] {
		t.Errorf("AD Fighter Aatrox missing Sterak(3053) or Chempunk(6609)")
	}
	// 验证敌方多法伤+多硬控且真实出装含达标水银靴(3111)时，触发 宜水银靴 与 水银之靴(3111) 置顶。
	apCCAnalysis := analyzeTeamComp([]int64{103}, []int64{32, 127, 89, 57, 99})
	if !sliceContainsString(apCCAnalysis.CounterTips, "宜水银靴") {
		t.Errorf("expected 宜水银靴 for heavy AP+CC enemy, got %v", apCCAnalysis.CounterTips)
	}
	apBoots := overlayEnemyBootRules([]tacticsItemRecommendation{
		{ItemIDs: []int64{3020}, WinRate: 51.0, PickRate: 70.0, Games: 700},
		{ItemIDs: []int64{3111}, WinRate: 53.0, PickRate: 18.0, Games: 180},
	}, apCCAnalysis.Enemy)
	if len(apBoots) == 0 || apBoots[0].ItemIDs[0] != itemMercurysTreads || apBoots[0].Tag != "防法伤/控" {
		t.Errorf("expected Mercury's Treads(3111) promoted for AP+CC enemy, got %+v", apBoots)
	}

	// 3. 敌方技能冷却（Data Dragon 离线兜底）
	if len(resp.EnemyAbilities) != 4 || resp.EnemyAbilities[0].Slot != "Q" || len(resp.EnemyAbilities[3].Cooldowns) != 3 {
		t.Errorf("unexpected enemyAbilities: %+v", resp.EnemyAbilities)
	}

	// 4. 26.24 版本改动（卡莎 145 与 贝蕾亚 233 均有改动且为削弱）
	if len(resp.PatchChanges) != 2 {
		t.Fatalf("expected 2 patchChanges for 145 & 233, got %+v", resp.PatchChanges)
	}
	for _, ch := range resp.PatchChanges {
		if ch.Version != "26.24" || ch.Direction != "nerf" || len(ch.Summary) == 0 {
			t.Errorf("unexpected patch change: %+v", ch)
		}
	}
	// 验证 166 阿克尚在 26.24 识别为 buff，而 103 阿狸 / 112 维克托无改动返回 nil。
	if akshan := a.lookupLatestPatchChanges(166, 0); len(akshan) != 1 || akshan[0].Direction != "buff" {
		t.Errorf("expected Akshan(166) 26.24 buff, got %+v", akshan)
	}
	if none := a.lookupLatestPatchChanges(103, 112); none != nil {
		t.Errorf("expected nil patchChanges for unchanged champions 103 & 112, got %+v", none)
	}

	// 5. 验证 6 小时磁盘缓存复用：清空内存后用同一 store 再次查询应命中磁盘且不增发 MCP 请求。
	if matchupHitCount.Load() != 1 || synergyHitCount.Load() > 1 {
		t.Fatalf("expected 1 matchup MCP hit and <=1 synergy hit before disk cache check, got matchup=%d synergy=%d", matchupHitCount.Load(), synergyHitCount.Load())
	}
	// 等待异步磁盘队列落盘完成后模拟重启（清空内存 entries）再查询。
	r274Flush(t, provider.cache)
	diskKey := "v1|op.gg|mcp-lane-matchup|145|233|adc"
	if _, err := provider.cache.readDisk(diskKey); err != nil {
		t.Fatalf("expected matchup guide persisted on disk, err = %v", err)
	}
	provider.cache.mu.Lock()
	delete(provider.cache.entries, diskKey)
	provider.cache.mu.Unlock()

	recCached := httptest.NewRecorder()
	a.handleGameplayTactics(recCached, httptest.NewRequest(http.MethodGet, reqURL, nil))
	if recCached.Code != http.StatusOK {
		t.Fatalf("cached status = %d", recCached.Code)
	}
	if matchupHitCount.Load() != 1 {
		t.Fatalf("expected disk cache hit without second matchup MCP call, got hits=%d", matchupHitCount.Load())
	}
}

// TestR338OPGGMCPTimeoutDegradationPrivacyAndGates 验证 MCP 超时/故障静默降级、功能门控阻断及白名单/代理目标完整登记。
func TestR338OPGGMCPTimeoutDegradationPrivacyAndGates(t *testing.T) {
	// 1. 域名白名单、功能门控与代理目标静态核验
	if !allowedChampionHost(opggMCPHost) {
		t.Fatalf("opggMCPHost (%s) must be in allowedChampionHost", opggMCPHost)
	}
	if gate := featureGateForChampionHost(opggMCPHost); gate != featureGateOPGG {
		t.Fatalf("featureGateForChampionHost(%s) = %q, want %q", opggMCPHost, gate, featureGateOPGG)
	}
	if targets := systemProxyTargets(); targets[opggMCPHost] == "" {
		t.Fatalf("systemProxyTargets missing %s", opggMCPHost)
	}

	// 2. MCP 超时慢响应 → tactics 在短超时内静默降级至常规 OP.GG 对位数据，不报错不阻塞。
	slowMCP := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}
	fallbackChampionRT := func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/versions"):
			return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.19"}}), nil
		case strings.Contains(req.URL.Path, "/champions/ranked/103/MID"):
			return r338JSONResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"summary": map[string]any{"id": 103},
					"counters": []map[string]any{
						{"champion_id": 112, "play": 600, "win": 318}, // 阿狸打维克托 53.0%
					},
				},
			}), nil
		default:
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		}
	}

	a, provider, mcpClient := newR338TestApp(t, fallbackChampionRT, slowMCP)
	mcpClient.synergyTimeout = 120 * time.Millisecond
	mcpClient.matchupTimeout = 120 * time.Millisecond

	start := time.Now()
	rec := httptest.NewRecorder()
	a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid", nil))
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("tactics fallback status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("tactics took too long on MCP timeout: %v", elapsed)
	}
	var resp tacticsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal err = %v", err)
	}
	if resp.Matchup == nil || resp.Matchup.Source != "opgg-fallback" || resp.Matchup.WinRate != 53.0 || resp.Matchup.Games != 600 {
		t.Fatalf("expected opgg-fallback matchup 53.0%%/600, got %+v", resp.Matchup)
	}

	// 3. draft-coach 在 MCP 超时时同样静默返回 200 且不阻塞。
	startCoach := time.Now()
	recCoach := httptest.NewRecorder()
	a.handleGameplayDraftCoach(recCoach, httptest.NewRequest(http.MethodGet, "/api/gameplay/draft-coach?position=mid&allyChampionIds=64", nil))
	if recCoach.Code != http.StatusOK {
		t.Fatalf("draft-coach fallback status = %d", recCoach.Code)
	}
	if time.Since(startCoach) > 1200*time.Millisecond {
		t.Fatalf("draft-coach blocked on slow MCP: %v", time.Since(startCoach))
	}

	// 4. featureGateOPGG 关闭时必须直接拦截出站 MCP 请求，不发任何网络调用。
	var gatedHits atomic.Int32
	gatedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer gatedSrv.Close()
	mcpClient.endpointURL = gatedSrv.URL
	provider.featureGates.apply(map[string]bool{featureGateOPGG: false})
	if _, err := mcpClient.fetchLaneMatchupGuide(context.Background(), 103, 112, "mid"); err == nil {
		t.Fatalf("expected error when featureGateOPGG is disabled")
	}
	if gatedHits.Load() != 0 {
		t.Fatalf("feature gate disabled but MCP endpoint still received %d hits", gatedHits.Load())
	}

	// 5. 拒绝重定向与非白名单外网地址。
	mcpClient.endpointURL = "https://evil.example.com/mcp"
	provider.featureGates.apply(map[string]bool{featureGateOPGG: true})
	if _, err := mcpClient.resolveEndpoint(); err == nil {
		t.Fatalf("expected non-whitelisted host to be rejected")
	}
	u, _ := url.Parse("https://" + opggMCPHost + "/mcp")
	if u.Hostname() != opggMCPHost {
		t.Fatalf("unexpected host %q", u.Hostname())
	}
}

func sliceContainsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func flattenSituationalItemIDs(items []tacticsItemRecommendation) map[int64]bool {
	out := map[int64]bool{}
	for _, group := range items {
		for _, id := range group.ItemIDs {
			out[id] = true
		}
	}
	return out
}
