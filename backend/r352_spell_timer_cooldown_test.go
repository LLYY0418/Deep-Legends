package main

import (
	"fmt"
	"math"
	"testing"
)

// R352 P2 / P2.1 / P2.2 独立冷却核验测试：
// 所有期望值均使用独立固定常量，不调用生产计算函数回算，不读取外部文件。

func assertR352Near(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s: got %.6f, want %.6f (diff %.6f > tol %.6f)", label, got, want, math.Abs(got-want), tol)
	}
}

// TestR352P2HasteCatalog3171AndEnglishUltimateAbilityHaste 核验：
// 1. 3171 普通技能急速回退值为 20（非 25），召唤师技能急速为 20；
// 2. 英文 "Ultimate Ability Haste" 正确解析为终极技能急速且不混入普通技能急速；
// 3. 人工非默认值夹具验证解析结果不被默认表遮盖；
// 4. 仅穿 3158/3171 时 120s 普通可受急速技能（以无额外加成的 120s 大招验证）为 109.090909 / 100 秒；
// 5. 卡尔玛（43）四级大招与被动减秒按不支持处理，不产生追踪记录。
func TestR352P2HasteCatalog3171AndEnglishUltimateAbilityHaste(t *testing.T) {
	t.Run("fallback_3171_and_3158", func(t *testing.T) {
		def := defaultSpellTimerHasteCatalog()
		assertR352Near(t, "fallback 3158 ability haste", def.AbilityHasteByItem[3158], 10.0, 1e-6)
		assertR352Near(t, "fallback 3158 summoner haste", def.SummonerHasteByItem[3158], 10.0, 1e-6)
		assertR352Near(t, "fallback 3171 ability haste", def.AbilityHasteByItem[3171], 20.0, 1e-6)
		assertR352Near(t, "fallback 3171 summoner haste", def.SummonerHasteByItem[3171], 20.0, 1e-6)
	})

	t.Run("english_ultimate_ability_haste_and_non_default_fixtures", func(t *testing.T) {
		// 使用与回退默认值不同的数值，确保命中真实解析而非默认表遮盖
		enItems := []spellTimerItemCatalogEntry{
			{
				ID:          3158,
				Name:        "Ionian Boots of Lucidity",
				Description: "<mainText><stats><attention>12</attention> Ability Haste<br><attention>45</attention> Move Speed</stats><br><br><passive>Ionian Insight</passive><br>Gain 14 Summoner Spell Haste.<br><br></mainText>",
			},
			{
				ID:          3171,
				Name:        "Crimson Lucidity",
				Description: "<mainText><stats><attention>22</attention> Ability Haste<br><attention>45</attention> Move Speed</stats><br><br><passive>Ionian Insight</passive><br>Gain 24 Summoner Spell Haste.<br><br></mainText>",
			},
			{
				ID:          3118,
				Name:        "Malignance",
				Description: "<mainText><stats><attention>90</attention> Ability Power<br><attention>600</attention> Mana<br><attention>17</attention> Ability Haste</stats><br><br><passive>Scorn</passive><br>Gain 23 Ultimate Ability Haste.<br><br></mainText>",
			},
			{
				ID:          3073,
				Name:        "Experimental Hexplate",
				Description: "<mainText><stats><attention>40</attention> Attack Damage<br><attention>20%</attention> Attack Speed<br><attention>450</attention> Health</stats><br><br><passive>Hexcharged</passive><br>Gain 33 Ultimate Ability Haste.<br><br></mainText>",
			},
			{
				ID:          2512,
				Name:        "Fiendhunter Bolts",
				Description: "<mainText><stats><attention>45%</attention> Attack Speed<br><attention>25%</attention> Critical Strike Chance<br><attention>4%</attention> Move Speed</stats><br><br><passive>Night Vigil</passive><br>Gain 35 Ultimate Ability Haste.<br><br></mainText>",
			},
			{
				ID:          9901,
				Name:        "NoStatsUltimateOnly",
				Description: "Gain 27 Ultimate Ability Haste and 13 Basic Ability Haste.",
			},
		}
		cat := buildSpellTimerHasteCatalog(enItems, nil)
		assertR352Near(t, "EN 3158 AH", cat.AbilityHasteByItem[3158], 12.0, 1e-6)
		assertR352Near(t, "EN 3158 Summoner", cat.SummonerHasteByItem[3158], 14.0, 1e-6)
		assertR352Near(t, "EN 3171 AH", cat.AbilityHasteByItem[3171], 22.0, 1e-6)
		assertR352Near(t, "EN 3171 Summoner", cat.SummonerHasteByItem[3171], 24.0, 1e-6)
		assertR352Near(t, "EN 3118 AH (not mixed)", cat.AbilityHasteByItem[3118], 17.0, 1e-6)
		assertR352Near(t, "EN 3118 Ultimate Ability Haste", cat.UltimateHasteByItem[3118], 23.0, 1e-6)
		assertR352Near(t, "EN 3073 AH must be 0", cat.AbilityHasteByItem[3073], 0.0, 1e-6)
		assertR352Near(t, "EN 3073 Ultimate Ability Haste", cat.UltimateHasteByItem[3073], 33.0, 1e-6)
		assertR352Near(t, "EN 2512 AH must be 0", cat.AbilityHasteByItem[2512], 0.0, 1e-6)
		assertR352Near(t, "EN 2512 Ultimate Ability Haste", cat.UltimateHasteByItem[2512], 35.0, 1e-6)
		assertR352Near(t, "EN 9901 AH must be 0 (exclude Ultimate/Basic)", cat.AbilityHasteByItem[9901], 0.0, 1e-6)
		assertR352Near(t, "EN 9901 Ultimate Ability Haste", cat.UltimateHasteByItem[9901], 27.0, 1e-6)
	})

	t.Run("boots_only_120s_ability_haste", func(t *testing.T) {
		// 基础 120s 普通可受急速影响技能：仅穿 3158(AH=10) -> 109.090909s；仅穿 3171(AH=20) -> 100.0s；星界洞悉不加普通急速
		r3158, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey:        spellTimerKeyUltimate,
			BaseSeconds:     120,
			At:              100,
			Level:           6,
			Position:        "BOTTOM",
			ItemIDs:         []int{3158},
			RuneTrees:       [2]int{8300, 8400},
			Cosmic:          spellTimerCosmicYes,
			ShardHaste:      spellTimerTriNo,
			Transcendence:   spellTimerTriNo,
			JackOfAllTrades: spellTimerTriNo,
			UltimateHunter:  spellTimerTriNo,
		})
		if !ok {
			t.Fatal("120s with 3158 should compute")
		}
		assertR352Near(t, "120s with 3158 earliest", r3158.Earliest-100, 109.090909, 1e-4)
		assertR352Near(t, "120s with 3158 latest", r3158.Latest-100, 109.090909, 1e-4)

		r3171, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey:        spellTimerKeyUltimate,
			BaseSeconds:     120,
			At:              100,
			Level:           6,
			Position:        "BOTTOM",
			ItemIDs:         []int{3171},
			RuneTrees:       [2]int{8300, 8400},
			Cosmic:          spellTimerCosmicYes,
			ShardHaste:      spellTimerTriNo,
			Transcendence:   spellTimerTriNo,
			JackOfAllTrades: spellTimerTriNo,
			UltimateHunter:  spellTimerTriNo,
		})
		if !ok {
			t.Fatal("120s with 3171 should compute")
		}
		assertR352Near(t, "120s with 3171 earliest", r3171.Earliest-100, 100.0, 1e-4)
		assertR352Near(t, "120s with 3171 latest", r3171.Latest-100, 100.0, 1e-4)
	})

	t.Run("karma_4rank_ult_unsupported", func(t *testing.T) {
		// 卡尔玛（43）四级大招 [40, 38, 36, 34] 且有伤害减秒，不能判定精确就绪，按不支持处理
		karmaSpec := spellTimerUltimateSpec{
			ChampionID: 43,
			Cooldowns:  [3]float64{40, 38, 36},
			MaxAmmo:    0,
		}
		for _, lv := range []int{1, 6, 11, 16, 18} {
			if _, reason, ok := classifySpellTimerUltimate(karmaSpec, lv); ok || reason == "" {
				t.Errorf("Karma lv=%d should be unsupported, got ok=%v reason=%q", lv, ok, reason)
			}
		}
		tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
			{
				ID:           0,
				ChampionID:   43,
				Champion:     "Karma",
				Level:        11,
				Position:     "UTILITY",
				Spells:       [2]string{"SummonerFlash", "SummonerHeal"},
				UltimateSpec: karmaSpec,
				HasUltSpec:   true,
			},
		})
		outcome, reason := tr.RecordWithReason(0, spellTimerKeyUltimate, 500, 500.5, 1)
		if outcome != spellTimerOutcomeUnsupported || reason == "" {
			t.Fatalf("Karma Ultimate RecordWithReason = (%v, %q), want unsupported", outcome, reason)
		}
		if tr.HasAny() {
			t.Fatalf("Karma unsupported Ultimate must not create any timer record")
		}
	})
}

// TestR352P21BootsSessionAndMidTier3 核验中路未买鞋、3158->3171->卖鞋会话快照及 3171+星界闪现精确值。
func TestR352P21BootsSessionAndMidTier3(t *testing.T) {
	// 中路未买鞋不能凭中路任务虚加急速
	noBoots, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:    "SummonerFlash",
		BaseSeconds: 300,
		At:          700,
		Level:       11,
		Position:    "MIDDLE",
		ItemIDs:     nil,
		RuneTrees:   [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("mid no boots flash failed")
	}
	assertR352Near(t, "mid no boots flash earliest", noBoots.Earliest-700, 300.0, 1e-6)
	assertR352Near(t, "mid no boots flash latest", noBoots.Latest-700, 300.0, 1e-6)

	// 3171 (+20) + 星界洞悉 (+18) = 38 召唤师技能急速 -> 闪现 217.391304s
	tier3Cosmic, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:    "SummonerFlash",
		BaseSeconds: 300,
		At:          100,
		Level:       11,
		Position:    "MIDDLE",
		ItemIDs:     []int{3171},
		RuneTrees:   [2]int{8200, 8300},
		Cosmic:      spellTimerCosmicYes,
	})
	if !ok {
		t.Fatal("3171 + cosmic flash failed")
	}
	assertR352Near(t, "3171+cosmic flash earliest", tier3Cosmic.Earliest-100, 217.391304, 1e-4)
	assertR352Near(t, "3171+cosmic flash latest", tier3Cosmic.Latest-100, 217.391304, 1e-4)

	// 同一会话：先 3158 -> 施放闪现 -> 升级 3171 -> 施放点燃 -> 卖鞋 -> 再次施放点燃
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:        0,
			Champion:  "Ahri",
			Level:     9,
			Position:  "MIDDLE",
			Items:     []int{3158},
			Spells:    [2]string{"SummonerFlash", "SummonerDot"},
			RuneTrees: [2]int{8100, 8200},
		},
	})
	if out := tr.Record(0, "SummonerFlash", 100, 100.4, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record flash with 3158 = %v", out)
	}
	findSpell := func(now float64, key string) spellTimerSpellView {
		t.Helper()
		for _, e := range tr.Snapshot(now) {
			for _, sp := range e.Spells {
				if sp.Key == key {
					return sp
				}
			}
		}
		t.Fatalf("missing spell %s at %.1f", key, now)
		return spellTimerSpellView{}
	}
	fl1 := findSpell(110, "SummonerFlash")
	assertR352Near(t, "flash with 3158", fl1.Earliest, 100+272.727273, 1e-4)

	// 升级 3171：已记录闪现快照不变；随后施放点燃按 3171 (+20) = 150s
	tr.UpdateEnemy(200, spellTimerTrackedEnemy{
		ID: 0, Champion: "Ahri", Level: 11, Position: "MIDDLE",
		Items: []int{3171}, Spells: [2]string{"SummonerFlash", "SummonerDot"}, RuneTrees: [2]int{8100, 8200},
	})
	flAfterUpgrade := findSpell(205, "SummonerFlash")
	assertR352Near(t, "flash snapshot unchanged after 3171 upgrade", flAfterUpgrade.Earliest, 100+272.727273, 1e-4)
	if out := tr.Record(0, "SummonerDot", 210, 210.4, 2); out != spellTimerOutcomeRecorded {
		t.Fatalf("record ignite with 3171 = %v", out)
	}
	ig1 := findSpell(215, "SummonerDot")
	assertR352Near(t, "ignite with 3171", ig1.Earliest, 210+150.0, 1e-4)

	// 卖鞋：已记录的闪现与点燃快照不变；下一次点燃按 0 急速 = 180s
	tr.UpdateEnemy(250, spellTimerTrackedEnemy{
		ID: 0, Champion: "Ahri", Level: 12, Position: "MIDDLE",
		Items: nil, Spells: [2]string{"SummonerFlash", "SummonerDot"}, RuneTrees: [2]int{8100, 8200},
	})
	igAfterSell := findSpell(260, "SummonerDot")
	assertR352Near(t, "ignite snapshot unchanged after selling boots", igAfterSell.Earliest, 210+150.0, 1e-4)
	if out := tr.Record(0, "SummonerDot", 400, 400.4, 3); out != spellTimerOutcomeRecorded {
		t.Fatalf("record next ignite without boots = %v", out)
	}
	ig2 := findSpell(405, "SummonerDot")
	assertR352Near(t, "next ignite after selling boots", ig2.Earliest, 400+180.0, 1e-4)
}

// TestR352P21TeleportLevelScaleBoundariesAndTails 全面核验传送 1-10 级线性表、10 级后封底 240s、
// 未知等级范围、599.999/600/600.001 边界、8s/7s 落地尾时、跨 10:00 封顶与 9:55 落地、无时钟回填。
func TestR352P21TeleportLevelScaleBoundariesAndTails(t *testing.T) {
	// 1. 强化传送（At >= 600）1-10 级每级 -10，10 级起固定 240，尾时 7s 仅进最晚且不吃急速
	levelCases := []struct {
		level int
		base  float64
	}{
		{1, 330},
		{2, 320},
		{3, 310},
		{4, 300},
		{5, 290},
		{6, 280},
		{7, 270},
		{8, 260},
		{9, 250},
		{10, 240},
		{11, 240},
		{18, 240},
		{20, 240},
	}
	for _, tc := range levelCases {
		r, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: tc.level,
			Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
		})
		if !ok {
			t.Fatalf("TP lv=%d failed", tc.level)
		}
		assertR352Near(t, fmt.Sprintf("unleashed TP lv=%d earliest", tc.level), r.Earliest-700, tc.base, 1e-6)
		assertR352Near(t, fmt.Sprintf("unleashed TP lv=%d latest (+7s)", tc.level), r.Latest-700, tc.base+7.0, 1e-6)
	}

	// 2. 强化传送套用 38 急速（3171 + 星界）：240*100/138 = 173.913043，尾时 7s 不吃急速
	rHaste, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 10,
		Position: "MIDDLE", ItemIDs: []int{3171}, RuneTrees: [2]int{8200, 8300}, Cosmic: spellTimerCosmicYes,
	})
	if !ok {
		t.Fatal("unleashed TP with 38 haste failed")
	}
	assertR352Near(t, "unleashed TP lv10 haste38 earliest", rHaste.Earliest-700, 173.913043, 1e-4)
	assertR352Near(t, "unleashed TP lv10 haste38 latest (tail not hasted)", rHaste.Latest-700, 173.913043+7.0, 1e-4)

	// 3. 未知等级（Level=0）保留完整 1-10 级范围 [240, 330+7]
	rUnkLv, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 0,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("unleashed TP unknown level failed")
	}
	assertR352Near(t, "unknown level TP earliest", rUnkLv.Earliest-700, 240.0, 1e-6)
	assertR352Near(t, "unknown level TP latest", rUnkLv.Latest-700, 337.0, 1e-6)

	// 4. 599.999 / 600.0 / 600.001 边界核验（Lv10 MID）
	// 599.999: 普通传送（8s 上界）跨 600 落地 -> Earliest 封顶 600+240=840，Latest 为 599.999+8+240=847.999
	rPre, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 599.999, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "TP at 599.999 earliest", rPre.Earliest, 840.0, 1e-4)
	assertR352Near(t, "TP at 599.999 latest", rPre.Latest, 847.999, 1e-4)

	// 600.0: 强化传送（7s 上界）-> 840 / 847
	rExact, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 600.0, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "TP at 600.0 earliest", rExact.Earliest, 840.0, 1e-6)
	assertR352Near(t, "TP at 600.0 latest", rExact.Latest, 847.0, 1e-6)

	// 600.001: 强化传送（7s 上界）-> 840.001 / 847.001
	rPost, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 600.001, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "TP at 600.001 earliest", rPost.Earliest, 840.001, 1e-4)
	assertR352Near(t, "TP at 600.001 latest", rPost.Latest, 847.001, 1e-4)

	// 5. 跨 10:00 各类场景：已结束不重启、剩余小于上限不重置、已落地不重复加尾时、9:55 可能跨 10:00 落地、升级时等级不确定
	// 5a) 200s 施放（500/508 就绪 < 600）：不因 600 升级重启
	rExpired, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 200, Level: 6,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "pre-600 expired TP earliest", rExpired.Earliest, 500.0, 1e-6)
	assertR352Near(t, "pre-600 expired TP latest (+8s)", rExpired.Latest, 508.0, 1e-6)

	// 5b) 450s 施放（750/758 < 840）：10:00 剩余 150-158s 未超上限，不重置整段
	rUnderCap, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 450, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "under-cap TP earliest", rUnderCap.Earliest, 750.0, 1e-6)
	assertR352Near(t, "under-cap TP latest", rUnderCap.Latest, 758.0, 1e-6)

	// 5c) 580s 施放（Lv10 MID）：588s 前已落地，10:00 封顶到 840，绝不重复加尾时
	rLandedBefore600, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 580, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "580s lv10 capped earliest", rLandedBefore600.Earliest, 840.0, 1e-6)
	assertR352Near(t, "580s lv10 capped latest (no double tail)", rLandedBefore600.Latest, 840.0, 1e-6)

	// 5d) 9:55 (595s) 施放（Lv10 MID）：可能 600 前落地（840）或 600 后最晚 603 落地（843），不可重复加 8s 变成 848
	r595Lv10, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 595, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "595s lv10 earliest", r595Lv10.Earliest, 840.0, 1e-6)
	assertR352Near(t, "595s lv10 latest (lands at 603)", r595Lv10.Latest, 843.0, 1e-6)

	// 5e) 9:55 (595s) 施放（Lv9 MID）：10:00 时可能已升 10 级（840），也可能仍为 9 级且 603 落地（853）
	r595Lv9, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 595, Level: 9,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "595s lv9 earliest (may hit lv10 by 600)", r595Lv9.Earliest, 840.0, 1e-6)
	assertR352Near(t, "595s lv9 latest (lv9 landing at 603)", r595Lv9.Latest, 853.0, 1e-6)

	// 5f) 9:55 (595s) 施放（等级未知 Level=0）：10:00 封顶不延长普通传送 300s 原冷却，区间为 [600+240, 595+8+300] = [840, 903]
	r595Unk, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 595, Level: 0,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	assertR352Near(t, "595s unknown level earliest", r595Unk.Earliest, 840.0, 1e-6)
	assertR352Near(t, "595s unknown level latest (capped by normal TP 903)", r595Unk.Latest, 903.0, 1e-6)

	// 6. 上路自带传送完成任务先减 30 再套用召唤师急速（Lv10 + 38 急速：210*100/138 = 152.173913）
	rTopLitHaste, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 10,
		Position: "TOP", ItemIDs: []int{3171}, RuneTrees: [2]int{8400, 8300},
		Cosmic: spellTimerCosmicYes, TopQuestLit: spellTimerTriYes,
	})
	assertR352Near(t, "top lit lv10 haste38 earliest", rTopLitHaste.Earliest-700, 152.173913, 1e-4)
	assertR352Near(t, "top lit lv10 haste38 latest", rTopLitHaste.Latest-700, 152.173913+7.0, 1e-4)

	// 7. QuestTeleport：固定 390s，与等级/10分钟/减30无关，尾时 7s，吃召唤师急速
	for _, tc := range []struct {
		at    float64
		level int
		lit   spellTimerTriState
	}{
		{300, 1, spellTimerTriYes},
		{700, 10, spellTimerTriYes},
		{1200, 20, spellTimerTriNo},
	} {
		rq, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyQuestTeleport, BaseSeconds: 390, At: tc.at, Level: tc.level,
			Position: "TOP", ItemIDs: []int{3171}, RuneTrees: [2]int{8400, 8300},
			Cosmic: spellTimerCosmicYes, TopQuestLit: tc.lit,
		})
		if !ok {
			t.Fatalf("QuestTeleport at=%.0f lv=%d failed", tc.at, tc.level)
		}
		// 390 * 100 / 138 = 282.608696
		assertR352Near(t, fmt.Sprintf("QuestTP at=%.0f lv=%d earliest", tc.at, tc.level), rq.Earliest-tc.at, 282.608696, 1e-4)
		assertR352Near(t, fmt.Sprintf("QuestTP at=%.0f lv=%d latest", tc.at, tc.level), rq.Latest-tc.at, 282.608696+7.0, 1e-4)
	}
}

// TestR352P22AllNineClassicSummonerSpells 逐项复验 16.24.1 召唤师峡谷全部 9 个 CLASSIC 召唤师技能：
// 7 个常规技能在急速 0/10/18/20/28/38 与星界未知下的独立固定期望、等级与任务无关性、
// 惩戒排除、海克斯闪现排除、启封的秘籍不推断星界、非适用急速不缩短冷却。
func TestR352P22AllNineClassicSummonerSpells(t *testing.T) {
	// 7 个常规技能（闪现 300；疾跑/治疗/净化/虚弱 240；屏障/点燃 180）
	// 独立固定期望表（精确到小数点后 6 位，不使用生产公式计算）
	type spellCase struct {
		rawKey string
		canon  string
		base   float64
		want   map[int]float64 // haste -> expected seconds
	}
	want300 := map[int]float64{
		0:  300.000000,
		10: 272.727273,
		18: 254.237288,
		20: 250.000000,
		28: 234.375000,
		38: 217.391304,
	}
	want240 := map[int]float64{
		0:  240.000000,
		10: 218.181818,
		18: 203.389831,
		20: 200.000000,
		28: 187.500000,
		38: 173.913043,
	}
	want180 := map[int]float64{
		0:  180.000000,
		10: 163.636364,
		18: 152.542373,
		20: 150.000000,
		28: 140.625000,
		38: 130.434783,
	}
	sevenSpells := []spellCase{
		{"GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "SummonerFlash", 300, want300},
		{"GeneratedTip_SummonerSpell_SummonerHaste_DisplayName", "SummonerHaste", 240, want240},
		{"GeneratedTip_SummonerSpell_SummonerHeal_DisplayName", "SummonerHeal", 240, want240},
		{"GeneratedTip_SummonerSpell_SummonerBoost_DisplayName", "SummonerBoost", 240, want240},
		{"GeneratedTip_SummonerSpell_SummonerExhaust_DisplayName", "SummonerExhaust", 240, want240},
		{"GeneratedTip_SummonerSpell_SummonerBarrier_DisplayName", "SummonerBarrier", 180, want180},
		{"GeneratedTip_SummonerSpell_SummonerDot_DisplayName", "SummonerDot", 180, want180},
	}

	hasteConfigs := []struct {
		name      string
		haste     int
		items     []int
		runeTrees [2]int
		cosmic    spellTimerCosmic
	}{
		{"haste_0", 0, nil, [2]int{8000, 8400}, spellTimerCosmicNo},
		{"haste_10_3158", 10, []int{3158}, [2]int{8000, 8400}, spellTimerCosmicNo},
		{"haste_18_cosmic", 18, nil, [2]int{8000, 8300}, spellTimerCosmicYes},
		{"haste_20_3171", 20, []int{3171}, [2]int{8000, 8400}, spellTimerCosmicNo},
		{"haste_28_3158_cosmic", 28, []int{3158}, [2]int{8000, 8300}, spellTimerCosmicYes},
		{"haste_38_3171_cosmic", 38, []int{3171}, [2]int{8000, 8300}, spellTimerCosmicYes},
	}

	for _, sc := range sevenSpells {
		t.Run(sc.canon, func(t *testing.T) {
			gotKey, ok := canonicalSpellTimerKey(sc.rawKey)
			if !ok || gotKey != sc.canon {
				t.Fatalf("canonicalSpellTimerKey(%q) = (%q, %v), want (%q, true)", sc.rawKey, gotKey, ok, sc.canon)
			}

			// 6 档确定急速逐项核验（走完整 tracker.Record 链路）
			for _, hc := range hasteConfigs {
				tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
					{
						ID:        0,
						Champion:  "Lux",
						Level:     10,
						Position:  "MIDDLE",
						Items:     hc.items,
						Spells:    [2]string{sc.canon, "SummonerFlash"},
						RuneTrees: hc.runeTrees,
						Cosmic:    hc.cosmic,
					},
				})
				if out := tr.Record(0, sc.rawKey, 200, 200.5, 1); out != spellTimerOutcomeRecorded {
					t.Fatalf("%s %s Record = %v", sc.canon, hc.name, out)
				}
				snaps := tr.Snapshot(205)
				if len(snaps) != 1 || len(snaps[0].Spells) != 1 {
					t.Fatalf("%s %s unexpected snapshot: %+v", sc.canon, hc.name, snaps)
				}
				sp := snaps[0].Spells[0]
				wantSec := sc.want[hc.haste]
				assertR352Near(t, fmt.Sprintf("%s %s earliest", sc.canon, hc.name), sp.Earliest-200, wantSec, 1e-4)
				assertR352Near(t, fmt.Sprintf("%s %s latest", sc.canon, hc.name), sp.Latest-200, wantSec, 1e-4)
			}

			// 星界洞悉未知（带启迪系 + 3171）：最早按 38 急速，最晚按 20 急速
			rUnk, ok := computeSpellTimerReady(spellTimerCast{
				SpellKey: sc.canon, BaseSeconds: sc.base, At: 200, Level: 10,
				ItemIDs: []int{3171}, RuneTrees: [2]int{8200, 8300}, Cosmic: spellTimerCosmicUnknown,
			})
			if !ok {
				t.Fatalf("%s cosmic unknown failed", sc.canon)
			}
			assertR352Near(t, sc.canon+" cosmic unknown earliest", rUnk.Earliest-200, sc.want[38], 1e-4)
			assertR352Near(t, sc.canon+" cosmic unknown latest", rUnk.Latest-200, sc.want[20], 1e-4)

			// 等级 1/9/10/18/20、任务状态、普通技能急速装备（黑切3071/公理圆弧6696/残疫3118）不得改变前七项冷却
			for _, lv := range []int{1, 9, 10, 18, 20} {
				for _, lit := range []spellTimerTriState{spellTimerTriNo, spellTimerTriYes, spellTimerTriUnknown} {
					rInv, ok := computeSpellTimerReady(spellTimerCast{
						SpellKey:    sc.canon,
						BaseSeconds: sc.base,
						At:          700,
						Level:       lv,
						Position:    "TOP",
						ItemIDs:     []int{3071, 6696, 3118, 3073}, // 全部是普通/终极急速，非召唤师急速
						RuneTrees:   [2]int{8100, 8200},
						TopQuestLit: lit,
						HextechDrakes: 4,
					})
					if !ok {
						t.Fatalf("%s lv=%d lit=%v failed", sc.canon, lv, lit)
					}
					assertR352Near(t, fmt.Sprintf("%s lv=%d lit=%v earliest", sc.canon, lv, lit), rInv.Earliest-700, sc.want[0], 1e-6)
					assertR352Near(t, fmt.Sprintf("%s lv=%d lit=%v latest", sc.canon, lv, lit), rInv.Latest-700, sc.want[0], 1e-6)
				}
			}
		})
	}

	// 第 8 项：传送（S12_SummonerTeleportUpgrade 归并为 SummonerTeleport）
	if key, ok := canonicalSpellTimerKey("S12_SummonerTeleportUpgrade"); !ok || key != "SummonerTeleport" {
		t.Fatalf("S12_SummonerTeleportUpgrade canonical = (%q, %v)", key, ok)
	}

	// 第 9 项：惩戒及所有升级版单独排除，不按 15s 计时
	for _, rawSmite := range []string{
		"SummonerSmite",
		"GeneratedTip_SummonerSpell_SummonerSmite_DisplayName",
		"S5_SummonerSmitePlayerGanker",
		"S5_SummonerSmiteDuel",
		"SummonerSmiteAvatarOffensive",
		"SummonerSmiteAvatarDefensive",
		"SummonerSmiteAvatarUtility",
	} {
		if key, ok := canonicalSpellTimerKey(rawSmite); ok || key != "" {
			t.Errorf("Smite variant %q must be rejected, got (%q, %v)", rawSmite, key, ok)
		}
	}

	// 海克斯闪现两个键均不得触发普通闪现
	for _, rawHex := range []string{
		"SummonerFlashPerksHextechFlashtraption",
		"SummonerFlashPerksHextechFlashtraptionV2",
	} {
		if key, ok := canonicalSpellTimerKey(rawHex); ok || key != "" {
			t.Errorf("HextechFlash %q must be rejected, got (%q, %v)", rawHex, key, ok)
		}
	}

	// 启封的秘籍不推断星界洞悉，且原闪现冷却不被海克斯闪现或惩戒覆盖
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:        0,
			Champion:  "TwistedFate",
			Level:     10,
			Position:  "MIDDLE",
			Keystone:  spellTimerSpellbook,
			Unsealed:  true,
			Spells:    [2]string{"SummonerFlash", "SummonerTeleport"},
			RuneTrees: [2]int{8300, 8200},
		},
	})
	if out := tr.Record(0, "SummonerFlash", 100, 100.2, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record flash = %v", out)
	}
	if out := tr.Record(0, "SummonerFlashPerksHextechFlashtraptionV2", 150, 150.2, 2); out != spellTimerOutcomeUnsupported {
		t.Fatalf("hexflash should be unsupported, got %v", out)
	}
	if out := tr.Record(0, "SummonerSmite", 160, 160.2, 3); out != spellTimerOutcomeUnsupported {
		t.Fatalf("smite should be unsupported, got %v", out)
	}
	// 短间隔再次点击（启封的秘籍），绝不能推断星界洞悉
	if out := tr.Record(0, "SummonerFlash", 360, 360.2, 4); out != spellTimerOutcomeRestarted {
		t.Fatalf("second flash = %v", out)
	}
	snap := tr.Snapshot(365)
	if len(snap) != 1 || snap[0].Cosmic != spellTimerCosmicUnknown {
		t.Fatalf("Unsealed Spellbook must not infer Cosmic Insight, got %+v", snap)
	}

	// 地图与模式边界：普通峡谷放行，非峡谷（大乱斗 map 12）和娱乐模式（无限火力 900/1900）拒绝
	if !spellTimerQueueAllowed(420, 11, "CLASSIC") {
		t.Error("SR Ranked Solo 420 must be allowed")
	}
	if spellTimerQueueAllowed(450, 12, "ARAM") || spellTimerQueueAllowed(900, 11, "URF") {
		t.Error("ARAM / URF must not be allowed in SR cooldown model")
	}
}
