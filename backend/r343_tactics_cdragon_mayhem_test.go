package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR343P8TacticsSkillAndBuildSmallSampleGates 验证 R343 P8：
// 1. 对位技能加点必须 >= 30 场才参与排序，不足 30 场时回退该英雄该位置的常规加点；
// 2. 常规加点也没有时，选场次最多的方案并隐藏胜率与选用率（绝不输出「胜率 100% · 1 场」）；
// 3. skillPriority 必须严格与最终显示的 15 级加点顺序一致，绝不矛盾；
// 4. 出门装、鞋子、核心装与召唤师技能同样禁止个位数场次（< 10 场）带着虚假胜率输出。
func TestR343P8TacticsSkillAndBuildSmallSampleGates(t *testing.T) {
	orderQWE := []string{"Q", "W", "E", "Q", "Q", "R", "Q", "W", "Q", "W", "R", "W", "W", "E", "E"}
	orderQEW := []string{"Q", "E", "W", "Q", "Q", "R", "Q", "E", "Q", "E", "R", "E", "E", "W", "W"}
	orderEWQ := []string{"E", "W", "Q", "E", "E", "R", "E", "W", "E", "W", "R", "W", "W", "Q", "Q"}

	t.Run("skill_mcp_below_30_falls_back_to_regular", func(t *testing.T) {
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		regularDetail, _ := json.Marshal(map[string]any{
			"data": map[string]any{
				"summary": map[string]any{"id": 103},
				"skill_masteries": []map[string]any{{
					"ids":       []string{"Q", "W", "E"},
					"play":      420,
					"win":       227,
					"pick_rate": 0.68,
					"builds": []map[string]any{{
						"order":     orderQWE,
						"play":      420,
						"win":       227,
						"pick_rate": 0.68,
					}},
				}},
			},
		})
		now := time.Now()
		provider.cache.mu.Lock()
		provider.cache.entries["v3|opgg-detail|ranked|KR|103|MID|emerald_plus|16.24"] = championCacheEnvelope{
			Schema:     championCacheSchema,
			Key:        "v3|opgg-detail|ranked|KR|103|MID|emerald_plus|16.24",
			FetchedAt:  now,
			ExpiresAt:  now.Add(time.Hour),
			StaleUntil: now.Add(2 * time.Hour),
			Data:       regularDetail,
		}
		provider.cache.mu.Unlock()

		// 复现真机问题：1 场全胜（14.3% 选用率）经收缩后压过 6 场 50% 方案，但两者均 < 30 场。
		mcpSkills := []opggMCPSkillBuild{
			{Order: orderEWQ, Play: 1, Win: 1, PickRate: 0.143},
			{Order: orderQEW, Play: 6, Win: 3, PickRate: 0.857},
		}
		order, prio, wr, _, games := buildTacticsSkillPlan(provider, 103, "mid", mcpSkills, nil)
		if strings.Join(order, "") != strings.Join(orderQWE, "") {
			t.Fatalf("expected fallback to regular Q>W>E order, got order=%v prio=%v wr=%.1f games=%d", order, prio, wr, games)
		}
		if strings.Join(prio, ">") != "Q>W>E" {
			t.Fatalf("expected priority Q>W>E matching regular order, got %v", prio)
		}
		if games < 30 {
			t.Fatalf("expected regular build games >= 30, got %d (wr=%.1f)", games, wr)
		}
	})

	t.Run("skill_all_below_30_no_regular_picks_most_played_and_hides_rates", func(t *testing.T) {
		provider := newChampionProvider()
		mcpSkills := []opggMCPSkillBuild{
			{Order: orderEWQ, Play: 1, Win: 1, PickRate: 0.143},
			{Order: orderQWE, Play: 12, Win: 5, PickRate: 0.857},
		}
		order, prio, wr, pr, games := buildTacticsSkillPlan(provider, 103, "mid", mcpSkills, nil)
		if strings.Join(order, "") != strings.Join(orderQWE, "") {
			t.Fatalf("expected most-played 12-game order Q>W>E instead of 1-game 100%%, got %v", order)
		}
		if strings.Join(prio, ">") != "Q>W>E" {
			t.Fatalf("expected priority Q>W>E, got %v", prio)
		}
		if wr != 0 || pr != 0 {
			t.Fatalf("expected hidden winRate=0 and pickRate=0 for <30 sample fallback, got wr=%.1f pr=%.1f games=%d", wr, pr, games)
		}
		if games > 0 && games < 10 {
			t.Fatalf("must not expose single-digit games count, got %d", games)
		}
	})

	t.Run("skill_priority_must_match_final_15_level_order", func(t *testing.T) {
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		// 上游 mastery.IDs 声称主 Q 副 E，但实际 15 级加点 order 是主 Q 副 W。
		contradictoryMasteries := []opggMCPSkillMastery{
			{
				IDs:      []string{"Q", "E", "W"},
				Play:     320,
				Win:      176,
				PickRate: 0.60,
				Builds: []opggMCPSkillBuild{
					{Order: orderQWE, Play: 320, Win: 176, PickRate: 0.60},
				},
			},
		}
		order, prio, _, _, _ := buildTacticsSkillPlan(provider, 103, "mid", nil, contradictoryMasteries)
		if len(order) != 15 {
			t.Fatalf("expected 15-level order, got %v", order)
		}
		if strings.Join(prio, ">") != "Q>W>E" {
			t.Fatalf("skillPriority %v contradicts displayed 15-level order (actual Q>W>E)", prio)
		}

		// 当对位只给 6 级且带相反 mastery.IDs，回退常规 15 级加点（主 Q 副 W）后，主副升必须同步更新为 Q>W>E。
		regularDetail, _ := json.Marshal(map[string]any{
			"data": map[string]any{
				"summary": map[string]any{"id": 103},
				"skill_masteries": []map[string]any{{
					"ids":  []string{"Q", "W", "E"},
					"play": 500,
					"win":  265,
					"builds": []map[string]any{{
						"order":     orderQWE,
						"play":      500,
						"win":       265,
						"pick_rate": 0.72,
					}},
				}},
			},
		})
		now := time.Now()
		provider.cache.mu.Lock()
		provider.cache.entries["v3|opgg-detail|ranked|KR|103|MID|emerald_plus|16.24"] = championCacheEnvelope{
			Schema:     championCacheSchema,
			Key:        "v3|opgg-detail|ranked|KR|103|MID|emerald_plus|16.24",
			FetchedAt:  now,
			ExpiresAt:  now.Add(time.Hour),
			StaleUntil: now.Add(2 * time.Hour),
			Data:       regularDetail,
		}
		provider.cache.mu.Unlock()

		shortMasteries := []opggMCPSkillMastery{
			{
				IDs:      []string{"E", "Q", "W"},
				Play:     80,
				Win:      42,
				PickRate: 0.50,
				Builds: []opggMCPSkillBuild{
					{Order: []string{"E", "Q", "W", "E", "E", "R"}, Play: 80, Win: 42, PickRate: 0.50},
				},
			},
		}
		order2, prio2, _, _, _ := buildTacticsSkillPlan(provider, 103, "mid", nil, shortMasteries)
		if strings.Join(order2, "") != strings.Join(orderQWE, "") {
			t.Fatalf("expected 15-level fallback order Q>W>E, got %v", order2)
		}
		if strings.Join(prio2, ">") != "Q>W>E" {
			t.Fatalf("priority %v contradicts fallback 15-level order Q>W>E", prio2)
		}
	})

	t.Run("items_and_spells_reject_single_digit_games_and_fallback", func(t *testing.T) {
		mcpHandler := func(w http.ResponseWriter, r *http.Request) {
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
			// 刻意在出门装、鞋子、核心装与召唤师技能首位塞入个位数场次 100% 胜率噪声。
			guideJSON := `{
				"data": {
					"counters": [{"champion_id": 112, "champion_name": "Viktor", "play": 600, "win": 312}],
					"starter_items": [
						{"ids": [1082, 2031], "play": 2, "win": 2, "pick_rate": 0.05},
						{"ids": [1056, 2003], "play": 480, "win": 254, "pick_rate": 0.85}
					],
					"boots": [
						{"ids": [3158], "play": 3, "win": 3, "pick_rate": 0.04},
						{"ids": [3020], "play": 460, "win": 240, "pick_rate": 0.82}
					],
					"core_items": [
						{"ids": [3118, 4645, 3089], "play": 1, "win": 1, "pick_rate": 0.02},
						{"ids": [6655, 3157, 3089], "play": 210, "win": 118, "pick_rate": 0.45}
					],
					"summoner_spells": [
						{"ids": [4, 3], "play": 1, "win": 1, "pick_rate": 0.143},
						{"ids": [4, 14], "play": 450, "win": 238, "pick_rate": 0.72},
						{"ids": [4, 12], "play": 140, "win": 73, "pick_rate": 0.22}
					]
				}
			}`
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
			})
		}

		a, _, _ := newR338TestApp(t, nil, mcpHandler)
		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Matchup == nil {
			t.Fatal("expected non-nil matchup")
		}
		for _, item := range resp.Matchup.StarterItems {
			if item.Games < 10 {
				t.Fatalf("StarterItems must not include single-digit games item: %+v", resp.Matchup.StarterItems)
			}
		}
		if len(resp.Matchup.StarterItems) == 0 || resp.Matchup.StarterItems[0].ItemIDs[0] != 1056 {
			t.Fatalf("expected 480-game starter [1056 2003], got %+v", resp.Matchup.StarterItems)
		}
		for _, item := range resp.Matchup.Boots {
			if item.Games > 0 && item.Games < 10 {
				t.Fatalf("Boots must not include single-digit games item: %+v", resp.Matchup.Boots)
			}
		}
		if len(resp.Matchup.Boots) == 0 || resp.Matchup.Boots[0].ItemIDs[0] != 3020 {
			t.Fatalf("expected 460-game boots [3020], got %+v", resp.Matchup.Boots)
		}
		for _, item := range resp.Matchup.CoreItems {
			if item.Games < 10 {
				t.Fatalf("CoreItems must not include single-digit games item: %+v", resp.Matchup.CoreItems)
			}
		}
		if len(resp.Matchup.CoreItems) == 0 || resp.Matchup.CoreItems[0].ItemIDs[0] != 6655 {
			t.Fatalf("expected 210-game core [6655 3157 3089], got %+v", resp.Matchup.CoreItems)
		}
		for _, sp := range resp.Matchup.SummonerSpells {
			if sp.Games < 10 {
				t.Fatalf("SummonerSpells must not include single-digit games spell: %+v", resp.Matchup.SummonerSpells)
			}
		}
		if len(resp.Matchup.SummonerSpells) != 2 || resp.Matchup.SummonerSpells[0].SpellIds[1] != 14 {
			t.Fatalf("expected top 2 valid summoner spells without 1-game noise, got %+v", resp.Matchup.SummonerSpells)
		}
	})

	t.Run("items_and_spells_all_single_digit_hide_rates_when_no_regular", func(t *testing.T) {
		tinyItems := []opggMCPItemGroup{
			{IDs: []int64{1082}, Play: 1, Win: 1, PickRate: 0.2},
			{IDs: []int64{1056, 2003}, Play: 6, Win: 3, PickRate: 0.8},
		}
		gotItems := buildTacticsItems(tinyItems, 2)
		if len(gotItems) != 1 || gotItems[0].ItemIDs[0] != 1056 {
			t.Fatalf("expected single most-played fallback item [1056 2003], got %+v", gotItems)
		}
		if gotItems[0].WinRate != 0 || gotItems[0].PickRate != 0 || gotItems[0].Games != 0 {
			t.Fatalf("single-digit item fallback must hide winRate/pickRate/games, got %+v", gotItems[0])
		}

		tinySpells := []opggMCPItemGroup{
			{IDs: []int64{4, 3}, Play: 1, Win: 1, PickRate: 0.2},
			{IDs: []int64{4, 14}, Play: 7, Win: 3, PickRate: 0.8},
		}
		gotSpells := buildTacticsSummonerSpells(tinySpells, 2)
		if len(gotSpells) != 1 || gotSpells[0].SpellIds[1] != 14 {
			t.Fatalf("expected single most-played fallback spell [4 14], got %+v", gotSpells)
		}
		if gotSpells[0].WinRate != 0 || gotSpells[0].PickRate != 0 || gotSpells[0].Games != 0 {
			t.Fatalf("single-digit spell fallback must hide winRate/pickRate/games, got %+v", gotSpells[0])
		}
	})

	t.Run("items_and_spells_all_single_digit_fallback_to_regular_opgg_build", func(t *testing.T) {
		championRT := func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, "/versions"):
				return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.24"}}), nil
			case strings.Contains(req.URL.Path, "/champions/ranked/103/MID"):
				return r338JSONResponse(http.StatusOK, map[string]any{
					"data": map[string]any{
						"summary":         map[string]any{"id": 103},
						"starter_items":   []map[string]any{{"ids": []int{1056, 2003}, "play": 900, "win": 468, "pick_rate": 0.85}},
						"boots":           []map[string]any{{"ids": []int{3020}, "play": 860, "win": 447, "pick_rate": 0.82}},
						"core_items":      []map[string]any{{"ids": []int{6655, 3157, 3089}, "play": 520, "win": 286, "pick_rate": 0.48}},
						"summoner_spells": []map[string]any{{"ids": []int{4, 14}, "play": 780, "win": 405, "pick_rate": 0.74}},
					},
				}), nil
			default:
				return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
			}
		}
		mcpHandler := func(w http.ResponseWriter, r *http.Request) {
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
			// 对位 MCP 出装与召唤师技能全部只有 1 场 100% 胜率噪声。
			guideJSON := `{
				"data": {
					"counters": [{"champion_id": 112, "champion_name": "Viktor", "play": 120, "win": 62}],
					"starter_items": [{"ids": [1082], "play": 1, "win": 1, "pick_rate": 1.0}],
					"boots": [{"ids": [3158], "play": 1, "win": 1, "pick_rate": 1.0}],
					"core_items": [{"ids": [3118, 4645, 3089], "play": 1, "win": 1, "pick_rate": 1.0}],
					"summoner_spells": [{"ids": [4, 3], "play": 1, "win": 1, "pick_rate": 1.0}]
				}
			}`
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
			})
		}

		a, _, _ := newR338TestApp(t, championRT, mcpHandler)
		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Matchup == nil {
			t.Fatal("expected non-nil matchup")
		}
		if len(resp.Matchup.StarterItems) == 0 || resp.Matchup.StarterItems[0].ItemIDs[0] != 1056 || resp.Matchup.StarterItems[0].Games != 900 {
			t.Fatalf("expected regular starter fallback, got %+v", resp.Matchup.StarterItems)
		}
		if len(resp.Matchup.Boots) == 0 || resp.Matchup.Boots[0].ItemIDs[0] != 3020 || resp.Matchup.Boots[0].Games != 860 {
			t.Fatalf("expected regular boots fallback, got %+v", resp.Matchup.Boots)
		}
		if len(resp.Matchup.CoreItems) == 0 || resp.Matchup.CoreItems[0].ItemIDs[0] != 6655 || resp.Matchup.CoreItems[0].Games != 520 {
			t.Fatalf("expected regular core fallback, got %+v", resp.Matchup.CoreItems)
		}
		if len(resp.Matchup.SummonerSpells) == 0 || resp.Matchup.SummonerSpells[0].SpellIds[1] != 14 || resp.Matchup.SummonerSpells[0].Games != 780 {
			t.Fatalf("expected regular summoner spells fallback, got %+v", resp.Matchup.SummonerSpells)
		}
	})
}

// TestR343P11BootRulesMinEnemiesAndCassiopeia 验证 R343 P11-1：
// 1. 敌方已知英雄少于 3 个时，不得附加铁板靴(3047)/水银之靴(3111)针对鞋推荐或「宜护甲鞋/宜水银靴」提示；
// 2. 敌方已知英雄 >= 3 个时，正常按重物伤或高法伤+多硬控推荐针对鞋；
// 3. 魔蛇之拥 卡西奥佩娅（69）无论 MCP 还是降级路径都永远不返回任何鞋子。
func TestR343P11BootRulesMinEnemiesAndCassiopeia(t *testing.T) {
	t.Run("fewer_than_3_enemies_skip_boot_overlay", func(t *testing.T) {
		baseBoots := []tacticsItemRecommendation{{ItemIDs: []int64{3020}, WinRate: 52.0, PickRate: 70.0, Games: 400}}

		// 1 个与 2 个纯物理敌方（亚索 157 / 劫 238，物理占比 > 90%）均 < 3 人，不得补铁板靴。
		for _, enemyIDs := range [][]int64{{157}, {157, 238}} {
			analysis := analyzeTeamComp([]int64{103}, enemyIDs)
			if sliceContainsString(analysis.CounterTips, "宜护甲鞋") {
				t.Fatalf("enemy count %d (<3) must not emit 宜护甲鞋 tip: %v", len(enemyIDs), analysis.CounterTips)
			}
			got := overlayEnemyBootRules(baseBoots, analysis.Enemy)
			if len(got) != 1 || got[0].ItemIDs[0] != 3020 {
				t.Fatalf("enemy count %d (<3) must not overlay Plated Steelcaps, got %+v", len(enemyIDs), got)
			}
			if gotNil := overlayEnemyBootRules(nil, analysis.Enemy); len(gotNil) != 0 {
				t.Fatalf("enemy count %d (<3) with nil boots must remain empty, got %+v", len(enemyIDs), gotNil)
			}
		}

		// 2 个 AP + 硬控敌方（阿木木 32 / 丽桑卓 127）< 3 人，不得补水银靴。
		ap2 := analyzeTeamComp([]int64{103}, []int64{32, 127})
		if sliceContainsString(ap2.CounterTips, "宜水银靴") {
			t.Fatalf("2 AP+CC enemies (<3) must not emit 宜水银靴 tip: %v", ap2.CounterTips)
		}
		if got := overlayEnemyBootRules(baseBoots, ap2.Enemy); len(got) != 1 || got[0].ItemIDs[0] != 3020 {
			t.Fatalf("2 AP+CC enemies (<3) must not overlay Mercury's Treads, got %+v", got)
		}

		// 达到 3 个敌方时：仅当真实出装里存在合格（>=30 场且 >=5%）的 3047/3111 才提至第 1；仅含 [3020] 时绝不硬插。
		ad3 := analyzeTeamComp([]int64{103}, []int64{157, 238, 119})
		if !sliceContainsString(ad3.CounterTips, "宜护甲鞋") {
			t.Fatalf("3 heavy AD enemies must emit 宜护甲鞋 tip, got %v", ad3.CounterTips)
		}
		if got := overlayEnemyBootRules(baseBoots, ad3.Enemy); len(got) != 1 || got[0].ItemIDs[0] != 3020 {
			t.Fatalf("3 heavy AD enemies with only 3020 in real boots must NOT prepend 3047, got %+v", got)
		}
		adBootsWithSteelcaps := []tacticsItemRecommendation{
			{ItemIDs: []int64{3020}, WinRate: 52.0, PickRate: 70.0, Games: 400},
			{ItemIDs: []int64{itemPlatedSteelcaps}, WinRate: 53.0, PickRate: 18.0, Games: 120},
		}
		if got := overlayEnemyBootRules(adBootsWithSteelcaps, ad3.Enemy); len(got) == 0 || got[0].ItemIDs[0] != itemPlatedSteelcaps {
			t.Fatalf("3 heavy AD enemies with qualified Plated Steelcaps(3047) must promote it to #1, got %+v", got)
		}
		ap3 := analyzeTeamComp([]int64{103}, []int64{32, 127, 89})
		if !sliceContainsString(ap3.CounterTips, "宜水银靴") {
			t.Fatalf("3 heavy AP+CC enemies must emit 宜水银靴 tip, got %v", ap3.CounterTips)
		}
		if got := overlayEnemyBootRules(baseBoots, ap3.Enemy); len(got) != 1 || got[0].ItemIDs[0] != 3020 {
			t.Fatalf("3 heavy AP+CC enemies with only 3020 in real boots must NOT prepend 3111, got %+v", got)
		}
		apBootsWithMerc := []tacticsItemRecommendation{
			{ItemIDs: []int64{3020}, WinRate: 52.0, PickRate: 70.0, Games: 400},
			{ItemIDs: []int64{itemMercurysTreads}, WinRate: 53.0, PickRate: 16.0, Games: 110},
		}
		if got := overlayEnemyBootRules(apBootsWithMerc, ap3.Enemy); len(got) == 0 || got[0].ItemIDs[0] != itemMercurysTreads {
			t.Fatalf("3 heavy AP+CC enemies with qualified Mercury's Treads(3111) must promote it to #1, got %+v", got)
		}
	})

	t.Run("cassiopeia_69_never_returns_boots", func(t *testing.T) {
		mcpHandler := func(w http.ResponseWriter, r *http.Request) {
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
			// 即使上游误返回鞋子，蛇女(69)也必须置空 Boots。
			guideJSON := `{
				"data": {
					"counters": [{"champion_id": 157, "champion_name": "Yasuo", "play": 500, "win": 270}],
					"boots": [{"ids": [3020], "play": 300, "win": 160, "pick_rate": 0.6}],
					"starter_items": [{"ids": [1056, 2003], "play": 450, "win": 243, "pick_rate": 0.9}]
				}
			}`
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
			})
		}

		a, _, _ := newR338TestApp(t, nil, mcpHandler)
		reqURL := "/api/gameplay/tactics?championId=69&enemyChampionId=157&position=mid&enemyChampionIds=157,238,119,64,266"
		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Matchup == nil {
			t.Fatal("expected non-nil matchup")
		}
		if len(resp.Matchup.Boots) != 0 {
			t.Fatalf("Cassiopeia(69) must never return boots, got %+v", resp.Matchup.Boots)
		}
		if resp.TeamAnalysis != nil && (sliceContainsString(resp.TeamAnalysis.CounterTips, "宜护甲鞋") || sliceContainsString(resp.TeamAnalysis.CounterTips, "宜水银靴")) {
			t.Fatalf("Cassiopeia(69) must not receive boot counterTips, got %v", resp.TeamAnalysis.CounterTips)
		}

		// MCP 失败降级路径同样不得为蛇女(69)补出鞋子。
		aFB, _, mcpFB := newR338TestApp(t, nil, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		mcpFB.matchupTimeout = 100 * time.Millisecond
		recFB := httptest.NewRecorder()
		aFB.handleGameplayTactics(recFB, httptest.NewRequest(http.MethodGet, reqURL, nil))
		if recFB.Code != http.StatusOK {
			t.Fatalf("fallback status = %d", recFB.Code)
		}
		var respFB tacticsResponse
		if err := json.Unmarshal(recFB.Body.Bytes(), &respFB); err != nil {
			t.Fatal(err)
		}
		if respFB.Matchup == nil || len(respFB.Matchup.Boots) != 0 {
			t.Fatalf("Cassiopeia(69) fallback must never return boots, got %+v", respFB.Matchup)
		}
	})
}

// TestR343P11TacticsMatchupDifferentiatesByTier 验证 R343 P11-4：
// MCP lol_get_lane_matchup_guide 不支持 tier 时，战术页保留 MCP 对位结构，
// 但对位胜率（WinRate）与场次（Games）优先取自按 tier 区分的 OP.GG 对位数据；按 tier 取不到时回退 MCP。
func TestR343P11TacticsMatchupDifferentiatesByTier(t *testing.T) {
	championRT := func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/versions"):
			return r338JSONResponse(http.StatusOK, map[string]any{"data": []string{"16.24"}}), nil
		case strings.Contains(req.URL.Path, "/champions/ranked/103/MID"):
			switch req.URL.Query().Get("tier") {
			case "emerald_plus":
				return r338JSONResponse(http.StatusOK, map[string]any{
					"data": map[string]any{
						"summary":  map[string]any{"id": 103},
						"counters": []map[string]any{{"champion_id": 112, "play": 1200, "win": 636}}, // 53.0%
					},
				}), nil
			case "master_plus":
				return r338JSONResponse(http.StatusOK, map[string]any{
					"data": map[string]any{
						"summary":  map[string]any{"id": 103},
						"counters": []map[string]any{{"champion_id": 112, "play": 200, "win": 94}}, // 47.0%
					},
				}), nil
			case "challenger":
				// 模拟该段位无对应对手样本，验证回退 MCP 胜率与场次。
				return r338JSONResponse(http.StatusOK, map[string]any{
					"data": map[string]any{
						"summary":  map[string]any{"id": 103},
						"counters": []map[string]any{},
					},
				}), nil
			}
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		default:
			return r338JSONResponse(http.StatusNotFound, map[string]any{}), nil
		}
	}

	mcpHandler := func(w http.ResponseWriter, r *http.Request) {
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
		// MCP 始终返回固定 50.0% / 1000 场（不分段位）。
		guideJSON := `{
			"data": {
				"counters": [{"champion_id": 112, "champion_name": "Viktor", "play": 1000, "win": 500}],
				"lane_advantage_champion": "Ahri",
				"game_lengths": [{"game_length": 0, "rate": 0.51, "average": 0.5, "rank": 20}],
				"runes": [{
					"id": 1, "primary_page_id": 8100, "primary_rune_ids": [8112, 8139, 8138, 8135],
					"secondary_page_id": 8200, "secondary_rune_ids": [8226, 8210], "stat_mod_ids": [5005, 5008, 5001],
					"play": 400, "win": 216, "pick_rate": 0.45
				}]
			}
		}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"content": []map[string]any{{"type": "text", "text": guideJSON}}},
		})
	}

	a, _, _ := newR338TestApp(t, championRT, mcpHandler)

	queryTier := func(tier string) tacticsResponse {
		rec := httptest.NewRecorder()
		a.handleGameplayTactics(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/tactics?championId=103&enemyChampionId=112&position=mid&tier="+tier, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("tier=%s status=%d body=%s", tier, rec.Code, rec.Body.String())
		}
		var resp tacticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	emeraldResp := queryTier("emerald_plus")
	masterResp := queryTier("master_plus")
	challengerResp := queryTier("challenger")

	if emeraldResp.Matchup == nil || emeraldResp.Matchup.Source != "opgg-mcp" || emeraldResp.Matchup.RunePage == nil {
		t.Fatalf("emerald_plus must retain MCP structure: %+v", emeraldResp.Matchup)
	}
	if emeraldResp.Matchup.WinRate != 53.0 || emeraldResp.Matchup.Games != 1200 {
		t.Fatalf("emerald_plus expected tier-specific 53.0%%/1200, got %.1f%%/%d", emeraldResp.Matchup.WinRate, emeraldResp.Matchup.Games)
	}
	if masterResp.Matchup == nil || masterResp.Matchup.WinRate != 47.0 || masterResp.Matchup.Games != 200 {
		t.Fatalf("master_plus expected tier-specific 47.0%%/200, got %+v", masterResp.Matchup)
	}
	if challengerResp.Matchup == nil || challengerResp.Matchup.WinRate != 50.0 || challengerResp.Matchup.Games != 1000 {
		t.Fatalf("challenger missing tier counter must fallback to MCP 50.0%%/1000, got %+v", challengerResp.Matchup)
	}
}

// TestR343P11CommunityDragonFastFailRefinements 验证 R343 P11-2 三项精修：
// 1. 没有备用源的图片在降级窗内保持原超时（3s），绝不缩到 1.2s；
// 2. 降级窗口内发生的失败绝不续期 degradedUntil；
// 3. 同一请求（含多候选/重试）与同一批并发失败只计 1 次，不同批次的两次独立失败仍正常触发熔断。
func TestR343P11CommunityDragonFastFailRefinements(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("A", 32))
	ddBytes := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("B", 32))

	newClock := func() (func() time.Time, func(time.Duration)) {
		var mu sync.Mutex
		cur := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		return func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return cur
			}, func(d time.Duration) {
				mu.Lock()
				cur = cur.Add(d)
				mu.Unlock()
			}
	}

	t.Run("no_fallback_keeps_original_timeout_and_window_never_extends", func(t *testing.T) {
		readNow, advance := newClock()
		var mode atomic.Int32 // 0=503, 1=200
		var observedRemainingMS atomic.Int64

		provider := newChampionProvider()
		provider.patch = "16.24.1"
		provider.championMeta[103] = championMetadata{ID: 103, Key: "Ahri"}
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Hostname() {
			case communityDragonHost:
				if dl, ok := req.Context().Deadline(); ok {
					observedRemainingMS.Store(time.Until(dl).Milliseconds())
				}
				if mode.Load() == 1 {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(pngBytes)), Request: req}, nil
				}
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("503")), Request: req}, nil
			case dataDragonHost:
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(ddBytes)), Request: req}, nil
			default:
				return nil, errors.New("unexpected host: " + req.URL.Hostname())
			}
		})}
		a := &app{champions: provider}
		a.cdragonFastFail.now = readNow

		// 两批独立失败进入 60s 降级窗（t=0 与 t=3s -> 应于 t=63s 到期）。
		mode.Store(0)
		_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/batch-1.png")
		advance(3 * time.Second)
		_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/batch-2.png")
		if !a.cdragonFastFail.isDegraded() {
			t.Fatal("two independent failures must enter degraded window")
		}

		// 1. 降级窗内访问无备用源的海克斯图标（包括 /api/image 路径）：不得被缩到 1.2s，必须保留约 3s 原预算。
		observedRemainingMS.Store(0)
		advance(50 * time.Second) // 当前时刻 t=53s，仍在 [3s, 63s] 窗口内
		_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/no-fallback-in-window.png")
		if rem := observedRemainingMS.Load(); rem < 2000 {
			t.Fatalf("no-fallback CDragon image timeout was shortened to %dms in degraded window, want ~3000ms", rem)
		}
		observedRemainingMS.Store(0)
		recImg := httptest.NewRecorder()
		a.handleImage(recImg, httptest.NewRequest(http.MethodGet, "/api/image?source=communitydragon&path=/lol-game-data/assets/assets/ux/kiwi/augments/icons/no_fallback_via_api_image.png", nil))
		if rem := observedRemainingMS.Load(); rem < 2000 {
			t.Fatalf("no-fallback /api/image CDragon timeout was shortened to %dms in degraded window, want ~3000ms", rem)
		}

		// 2. t=53s 发生的失败不得将 degradedUntil 续期到 t=113s；推进至 t=64s 时必须已退出降级窗！
		advance(11 * time.Second) // 当前时刻 t=64s > 63s
		if a.cdragonFastFail.isDegraded() {
			t.Fatal("failure inside degraded window must NOT extend degradedUntil")
		}
	})

	t.Run("concurrent_batch_and_same_request_retries_count_once", func(t *testing.T) {
		readNow, advance := newClock()
		const batchSize = 5
		var arrived atomic.Int32
		release := make(chan struct{})
		var releaseOnce sync.Once

		provider := newChampionProvider()
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "concurrent-") {
				if arrived.Add(1) == batchSize {
					releaseOnce.Do(func() { close(release) })
				}
				select {
				case <-release:
				case <-time.After(2 * time.Second):
				}
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("503")), Request: req}, nil
		})}
		a := &app{champions: provider}
		a.cdragonFastFail.now = readNow

		// A. 5 张图并发同时失败：只能记 1 次失败，不得瞬间触发熔断。
		var wg sync.WaitGroup
		for i := 0; i < batchSize; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				path := "/latest/game/assets/ux/kiwi/augments/icons/concurrent-" + string(rune('a'+idx)) + ".png"
				_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, path)
			}(i)
		}
		wg.Wait()
		if a.cdragonFastFail.isDegraded() {
			t.Fatal("concurrent batch of 5 failures must count as 1 failure and NOT trigger fast-fail window")
		}

		// 再推进时间后发生第 2 批独立失败：此时应正常触发熔断。
		advance(3 * time.Second)
		_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/independent-2.png")
		if !a.cdragonFastFail.isDegraded() {
			t.Fatal("second independent failure batch must trigger fast-fail window")
		}

		// B. 重置后验证同一请求内（共享可取消 ctx 的多候选扇出或跨秒重试）只计 1 次失败。
		a.cdragonFastFail.reset()
		reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = a.loadChampionRemoteAsset(reqCtx, provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/retry-a.png")
		advance(4 * time.Second) // 刻意拉大重试间隔超出任何短防抖窗，验证同一请求仍只计 1 次
		_, _ = a.loadChampionRemoteAsset(reqCtx, provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/retry-b.png")
		if a.cdragonFastFail.isDegraded() {
			t.Fatal("retries within the same request ctx must count as 1 failure only")
		}

		// 通过 handleChampionAsset 单次请求 _large.png（自动扇出多候选全失败），同样只能计 1 次。
		a.cdragonFastFail.reset()
		rec := httptest.NewRecorder()
		a.handleChampionAsset(rec, httptest.NewRequest(http.MethodGet, "/api/champion-asset?source=communitydragon&path=/latest/game/assets/ux/kiwi/augments/icons/fanout_large.png", nil))
		if a.cdragonFastFail.isDegraded() {
			t.Fatal("single handleChampionAsset request fanning out multiple candidates must count as 1 failure only")
		}
	})
}

// TestR343P10MayhemUnrecognizedDiagnosticsWithoutSavingScreenshots 验证 R343 P10-2：
//  1. 海克斯槽位识别失败（unknown/unrecognized）时，mayhem_augment_round_observed 的槽位诊断必须补充：
//     reason、top_icon_score、top_icon_candidate_id、ocr_text_read、top_name_similarity、top_name_candidate_id；
//  2. 涵盖「OCR 读到文字但相似度不足」与「OCR 未读到文字」两种场景；
//  3. 诊断载荷严格脱敏（不含 OCR 原文与像素），且绝不在磁盘保存任何截图文件。
func TestR343P10MayhemUnrecognizedDiagnosticsWithoutSavingScreenshots(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("LOL_LOOT_DATA_DIR", tmpDir)

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	var targetEntry MayhemCatalogEntry
	for _, entry := range catalog {
		if entry.ID >= mayhemMinAugmentID && len(entry.IconVec) == mayhemIconVecLen && len([]rune(entry.Name)) >= 4 {
			targetEntry = entry
			break
		}
	}
	if targetEntry.ID == 0 {
		t.Fatal("failed to locate bundled augment entry with icon vector and >=4 rune name")
	}

	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay, ok := ComputeMayhemLayout(rect, 3, 1.0, nil)
	if !ok {
		t.Fatal("ComputeMayhemLayout failed")
	}

	// 构造带有部分遮挡图标的合成面板帧，使 slot0 图标命中目标候选但分数低于唯一锁门槛（进入 OCR 路径）。
	buildUnrecognizedFrame := func() MayhemPixelView {
		baseView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
		img := image.NewNRGBA(baseView.Bounds)
		copy(img.Pix, baseView.Pix)
		paintIconVecToRect(img, lay.Slots[0].IconRect, targetEntry.IconVec, 0.52)
		// 在标题区涂一小段白色文字块确保标题指纹非空。
		tr := lay.Slots[0].TitleRect
		for y := tr.Min.Y + 6; y < tr.Max.Y-6; y++ {
			for x := tr.Min.X + 20; x < tr.Min.X+110; x += 3 {
				img.SetNRGBA(x, y, color.NRGBA{R: 240, G: 240, B: 240, A: 255})
			}
		}
		return NewMayhemPixelViewFromImage(img, image.Point{})
	}
	frame := buildUnrecognizedFrame()

	// 确认合成槽位确实无法仅靠图标锁死，否则调整验证前提。
	if vec, ok := ExtractMayhemIconVector(frame, lay.Slots[0].IconRect); ok {
		iconRes := matcher.MatchIcon(vec, MayhemRarityGold)
		if iconRes.Unique {
			t.Fatalf("test fixture slot0 icon unexpectedly unique: %+v", iconRes)
		}
	}

	runEngineAndExtractSlot0DiagJSON := func(t *testing.T, ocrText string) map[string]any {
		t.Helper()
		baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
		ocr := &fakeMayhemOCR{
			available: true,
			fn: func(_ MayhemPixelView, r image.Rectangle) (MayhemOCRResult, error) {
				cx := (r.Min.X + r.Max.X) / 2
				if cx >= lay.Slots[0].CardRect.Min.X && cx <= lay.Slots[0].CardRect.Max.X && ocrText != "" {
					return MayhemOCRResult{Text: ocrText, Confidence: 0.85}, nil
				}
				return MayhemOCRResult{}, nil
			},
		}
		eng := NewMayhemRecognizerEngine(matcher, nil, ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "r343-p10-diag",
			ChampionID: 103,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 15.0, Level: 3, GameMode: "KIWI"})

		var observed *MayhemRecognizerDiagEvent
		for step := 0; step < 6; step++ {
			out := eng.ProcessFrame(MayhemFrameInput{
				View:      frame,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: baseTime.Add(time.Duration(step*100) * time.Millisecond),
				CaptureMs: 1.0,
			})
			for i := range out.DiagEvents {
				if out.DiagEvents[i].Event == "mayhem_augment_round_observed" {
					cp := out.DiagEvents[i]
					observed = &cp
				}
			}
		}
		if observed == nil {
			t.Fatal("expected mayhem_augment_round_observed diag event")
		}
		// 经真实 JSONL 编解码链路验证协议合法性与脱敏约束。
		line, err := EncodeMayhemRecognizerLine(*observed)
		if err != nil {
			t.Fatalf("EncodeMayhemRecognizerLine err = %v", err)
		}
		if ocrText != "" && strings.Contains(string(line), ocrText) {
			t.Fatalf("diag payload must NOT leak raw OCR text %q: %s", ocrText, string(line))
		}
		decoded, err := DecodeMayhemRecognizerMessage(line)
		if err != nil || decoded.Diag == nil {
			t.Fatalf("DecodeMayhemRecognizerMessage err = %v", err)
		}
		slotsAny, ok := decoded.Diag.Payload["slots"].([]any)
		if !ok || len(slotsAny) == 0 {
			t.Fatalf("expected slots array in diag payload, got %#v", decoded.Diag.Payload["slots"])
		}
		slot0, ok := slotsAny[0].(map[string]any)
		if !ok {
			t.Fatalf("slot0 diag is not object: %#v", slotsAny[0])
		}
		return slot0
	}

	// 场景 1：OCR 读到了部分匹配文字（取目标名前 2 字 + 无关后缀），但相似度不足以锁定。
	nameRunes := []rune(targetEntry.Name)
	partialText := string(nameRunes[:2]) + "测噪扰"
	slot0Read := runEngineAndExtractSlot0DiagJSON(t, partialText)
	for _, key := range []string{"reason", "top_icon_score", "top_icon_candidate_id", "ocr_text_read", "top_name_similarity", "top_name_candidate_id"} {
		if _, exists := slot0Read[key]; !exists {
			t.Fatalf("unrecognized slot0 diag missing required key %q: %+v", key, slot0Read)
		}
	}
	if reason, _ := slot0Read["reason"].(string); reason == "" {
		t.Fatalf("expected non-empty reason, got %+v", slot0Read)
	}
	if read, ok := slot0Read["ocr_text_read"].(bool); !ok || !read {
		t.Fatalf("expected ocr_text_read=true when OCR returned text, got %#v", slot0Read["ocr_text_read"])
	}
	if score, _ := slot0Read["top_icon_score"].(float64); score <= 0 {
		t.Fatalf("expected top_icon_score > 0, got %#v", slot0Read["top_icon_score"])
	}
	if candID, _ := slot0Read["top_icon_candidate_id"].(float64); int64(candID) <= 0 {
		t.Fatalf("expected top_icon_candidate_id > 0, got %#v", slot0Read["top_icon_candidate_id"])
	}
	if sim, _ := slot0Read["top_name_similarity"].(float64); sim <= 0 {
		t.Fatalf("expected top_name_similarity > 0, got %#v", slot0Read["top_name_similarity"])
	}
	if nameCandID, _ := slot0Read["top_name_candidate_id"].(float64); int64(nameCandID) <= 0 {
		t.Fatalf("expected top_name_candidate_id > 0, got %#v", slot0Read["top_name_candidate_id"])
	}

	// 场景 2：OCR 返回空串（未读到文字），ocr_text_read 必须明确输出 false。
	slot0Empty := runEngineAndExtractSlot0DiagJSON(t, "")
	for _, key := range []string{"reason", "top_icon_score", "top_icon_candidate_id", "ocr_text_read", "top_name_similarity", "top_name_candidate_id"} {
		if _, exists := slot0Empty[key]; !exists {
			t.Fatalf("empty-OCR unrecognized slot0 diag missing required key %q: %+v", key, slot0Empty)
		}
	}
	if read, ok := slot0Empty["ocr_text_read"].(bool); !ok || read {
		t.Fatalf("expected ocr_text_read=false when OCR returned empty, got %#v", slot0Empty["ocr_text_read"])
	}
	if sim, _ := slot0Empty["top_name_similarity"].(float64); sim != 0 {
		t.Fatalf("expected top_name_similarity=0 when OCR empty, got %#v", slot0Empty["top_name_similarity"])
	}

	// 场景 3：严禁向磁盘保存任何截图文件。
	var imageFiles []string
	_ = filepath.WalkDir(tmpDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".bmp" || ext == ".webp" {
			imageFiles = append(imageFiles, path)
		}
		return nil
	})
	if len(imageFiles) > 0 {
		t.Fatalf("must NEVER save screenshot image files on disk, found: %v", imageFiles)
	}

	// 场景 4：验证 mayhemRoundLogTracker 经 enrichDiag + saveSlotsFromState + finishRoundOnDisappear 后完整保留未识别 6 字段。
	var tracker mayhemRoundLogTracker
	tracker.resetSession("r343-p10-tracker", 103)
	now := time.Date(2026, 12, 26, 12, 10, 0, 0, time.UTC)
	iconScore := 0.712
	iconCand := int64(1038)
	ocrRead := true
	nameSim := 0.512
	nameCand := int64(1038)
	appearState := MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Visible:   true,
		Trigger:   MayhemTriggerAppear,
		Round:     1,
		Rarity:    MayhemRarityGold,
		CardCount: 1,
		Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusUnknown, Method: MayhemMethodUnknown}},
	}
	tracker.observeState(appearState, now)
	tracker.enrichRoundDiag(MayhemRecognizerDiagEvent{
		Type:  MayhemMsgDiag,
		Event: "mayhem_augment_round_observed",
		Payload: map[string]any{
			"trigger": MayhemTriggerAppear,
			"slots": []MayhemRecognizerDiagSlot{{
				Slot:               0,
				Status:             MayhemSlotStatusUnknown,
				Reason:             "ocr_low_similarity",
				Method:             MayhemMethodUnknown,
				TopIconScore:       &iconScore,
				TopIconCandidateID: &iconCand,
				OCRTextRead:        &ocrRead,
				TopNameSimilarity:  &nameSim,
				TopNameCandidateID: &nameCand,
			}},
		},
	}, now)
	// 中途状态心跳刷新不应擦除未识别诊断字段。
	tracker.observeState(MayhemRecognizerStateEvent{
		Type:      MayhemMsgState,
		Visible:   true,
		Trigger:   MayhemTriggerUpdate,
		Round:     1,
		Rarity:    MayhemRarityGold,
		CardCount: 1,
		Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusUnknown, Method: MayhemMethodUnknown}},
	}, now.Add(time.Second))
	disappearDiag := tracker.finishRoundOnDisappear(MayhemRecognizerStateEvent{
		Type:    MayhemMsgState,
		Visible: false,
		Trigger: MayhemTriggerDisappear,
		Round:   1,
	}, now.Add(2*time.Second))
	if disappearDiag == nil {
		t.Fatal("expected finishRoundOnDisappear diag event")
	}
	disSlots, ok := disappearDiag.Payload["slots"].([]MayhemRecognizerDiagSlot)
	if !ok || len(disSlots) != 1 || disSlots[0].Reason != "ocr_low_similarity" ||
		disSlots[0].TopIconScore == nil || *disSlots[0].TopIconScore != iconScore ||
		disSlots[0].TopIconCandidateID == nil || *disSlots[0].TopIconCandidateID != iconCand ||
		disSlots[0].OCRTextRead == nil || !*disSlots[0].OCRTextRead ||
		disSlots[0].TopNameSimilarity == nil || *disSlots[0].TopNameSimilarity != nameSim ||
		disSlots[0].TopNameCandidateID == nil || *disSlots[0].TopNameCandidateID != nameCand {
		t.Fatalf("disappear diag lost unrecognized fields: %+v", disSlots)
	}
}
