package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
						SpellKey:      sc.canon,
						BaseSeconds:   sc.base,
						At:            700,
						Level:         lv,
						Position:      "TOP",
						ItemIDs:       []int{3071, 6696, 3118, 3073}, // 全部是普通/终极急速，非召唤师急速
						RuneTrees:     [2]int{8100, 8200},
						TopQuestLit:   lit,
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

// TestR352P21Teleport10MinTransformLockVsCooldownCap 独立固定期望核验 10:00 传送转换四类边界：
// 1. 10:00 前已就绪（不复活、不无证据硬加 2 秒）
// 2. 10:00 恰好就绪（不复活、不无证据硬加 2 秒）
// 3. 10:00 时剩余 1 秒（区分 2 秒转换锁与旧计时封顶，不无证据硬加 2 秒）
// 4. 10:00 时剩余远大于 2 秒（未超强化上限不重置、超过强化上限封顶且不叠加 2 秒）
func TestR352P21Teleport10MinTransformLockVsCooldownCap(t *testing.T) {
	// 1. 已就绪：At=250s（Lv10 MID，0 急速）-> Earliest=550, Latest=558（均早于 600）
	rReady, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 250, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("ready before 10:00 compute failed")
	}
	assertR352Near(t, "ready-before-600 earliest", rReady.Earliest, 550.0, 1e-6)
	assertR352Near(t, "ready-before-600 latest", rReady.Latest, 558.0, 1e-6)
	if rReady.state(600.0) != spellTimerUp {
		t.Fatalf("ready-before-600 state at 600 = %v, want ready", rReady.state(600.0))
	}

	// 验证 tracker 在 10:00 前已就绪并清理后，跨过 600.0 / 601.0 绝不复活记录。
	trReady := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Orianna", Level: 10, Position: "MIDDLE", Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, RuneTrees: [2]int{8200, 8100}},
	})
	if out := trReady.Record(0, "SummonerTeleport", 250, 250.2, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record ready-before-600 = %v", out)
	}
	for _, checkNow := range []float64{560.0, 600.0, 601.0} {
		if snaps := trReady.Snapshot(checkNow); len(snaps) != 0 {
			t.Fatalf("ready-before-600 must not resurrect at %.1f, got %+v", checkNow, snaps)
		}
	}

	// 2a. 恰好在 600.0 完全就绪（含 8s 尾时）：At=292s -> Earliest=592.0, Latest=600.0；不复活且不硬加 2s 到 602.0。
	rExactLatest, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 292, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("exact-latest-at-600 compute failed")
	}
	assertR352Near(t, "exact-latest-at-600 earliest", rExactLatest.Earliest, 592.0, 1e-6)
	assertR352Near(t, "exact-latest-at-600 latest (no +2s)", rExactLatest.Latest, 600.0, 1e-6)
	if rExactLatest.state(600.0) != spellTimerUp {
		t.Fatalf("exact-latest-at-600 state at 600 = %v, want ready", rExactLatest.state(600.0))
	}
	trExact := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Orianna", Level: 10, Position: "MIDDLE", Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, RuneTrees: [2]int{8200, 8100}},
	})
	if out := trExact.Record(0, "SummonerTeleport", 292, 292.2, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record exact-latest-at-600 = %v", out)
	}
	if snaps := trExact.Snapshot(600.0); len(snaps) != 0 {
		t.Fatalf("exact-latest-at-600 must be cleared at 600.0 without +2s resurrection, got %+v", snaps)
	}

	// 2b. 纯 CD 恰好在 600.0 就绪（At=300s）：Earliest=600.0（不硬加 2s），Latest=608.0。
	rExactEarliest, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 300, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("exact-earliest-at-600 compute failed")
	}
	assertR352Near(t, "exact-earliest-at-600 earliest (no +2s)", rExactEarliest.Earliest, 600.0, 1e-6)
	assertR352Near(t, "exact-earliest-at-600 latest", rExactEarliest.Latest, 608.0, 1e-6)

	// 3. 10:00 时精确剩余 1 秒（At=301s）：Earliest=601.0（剩 1s，不无证据硬抬到 602.0），Latest=609.0。
	rRem1s, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 301, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("remaining-1s-at-600 compute failed")
	}
	assertR352Near(t, "remaining-1s-at-600 earliest (keep 601, no +2s lock)", rRem1s.Earliest, 601.0, 1e-6)
	assertR352Near(t, "remaining-1s-at-600 latest", rRem1s.Latest, 609.0, 1e-6)
	if rRem1s.state(600.0) != spellTimerCooling {
		t.Fatalf("remaining-1s-at-600 state at 600 = %v, want cooling", rRem1s.state(600.0))
	}

	// 4. 10:00 时剩余远大于 2 秒：
	// 4a) 未超过强化上限（At=450s，600s 时剩 150s/158s < 240s）：维持原计时 750.0 / 758.0，不重置、不加 2s。
	rFarUnderCap, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 450, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("far-gt-2s-under-cap compute failed")
	}
	assertR352Near(t, "far-gt-2s-under-cap earliest", rFarUnderCap.Earliest, 750.0, 1e-6)
	assertR352Near(t, "far-gt-2s-under-cap latest", rFarUnderCap.Latest, 758.0, 1e-6)

	// 4b) 超过强化上限（At=580s，600s 时原剩 280s > 240s）：封顶为 840.0 / 840.0（不加 2s，不重复加尾时）。
	rFarOverCap, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 580, Level: 10,
		Position: "MIDDLE", RuneTrees: [2]int{8200, 8100},
	})
	if !ok {
		t.Fatal("far-gt-2s-over-cap compute failed")
	}
	assertR352Near(t, "far-gt-2s-over-cap earliest (capped at 840)", rFarOverCap.Earliest, 840.0, 1e-6)
	assertR352Near(t, "far-gt-2s-over-cap latest (capped at 840, no +2s)", rFarOverCap.Latest, 840.0, 1e-6)
}

// TestR352P2UltimateIndependentSourcesAndCombinations 按 P2 逐项与组合独立固定期望核验大招冷却：
// 等级边界、基础技能急速排除、装备普适+终极急速、确定/未知符文（碎片/超然/万事通）、
// 海克斯科技亚龙、蓝 Buff、终极猎人、PostEffectSeconds、公理圆弧返还及多源综合组合。
// 所有期望均为独立手算固定常量，不调用生产函数回算，不新增追踪范围。
func TestR352P2UltimateIndependentSourcesAndCombinations(t *testing.T) {
	t.Run("ultimate_level_boundaries_and_exclusions", func(t *testing.T) {
		spec := spellTimerUltimateSpec{
			ChampionID: 99,
			Cooldowns:  [3]float64{130, 110, 90},
			MaxAmmo:    0,
		}
		for _, lv := range []int{0, 1, 5} {
			if _, reason, ok := classifySpellTimerUltimate(spec, lv); ok || reason != "level-under-6" {
				t.Errorf("lv=%d got ok=%v reason=%q, want (false, level-under-6)", lv, ok, reason)
			}
		}
		levelExpect := []struct {
			lv   int
			want float64
		}{
			{6, 130.0},
			{10, 130.0},
			{11, 110.0},
			{15, 110.0},
			{16, 90.0},
			{18, 90.0},
			{20, 90.0},
		}
		for _, tc := range levelExpect {
			got, reason, ok := classifySpellTimerUltimate(spec, tc.lv)
			if !ok || reason != "" {
				t.Fatalf("lv=%d got ok=%v reason=%q, want ok=true", tc.lv, ok, reason)
			}
			assertR352Near(t, fmt.Sprintf("ult base lv=%d", tc.lv), got, tc.want, 1e-6)
		}
		// 提莫充能型大招（MaxAmmo>0）与短冷却（<30s）均不得计时。
		teemoAmmo := spellTimerUltimateSpec{ChampionID: 17, Cooldowns: [3]float64{0.25, 0.25, 0.25}, MaxAmmo: 3}
		if _, reason, ok := classifySpellTimerUltimate(teemoAmmo, 16); ok || reason == "" {
			t.Errorf("ammo ultimate must be unsupported, got ok=%v reason=%q", ok, reason)
		}
		shortUlt := spellTimerUltimateSpec{ChampionID: 38, Cooldowns: [3]float64{25, 20, 15}, MaxAmmo: 0}
		if _, reason, ok := classifySpellTimerUltimate(shortUlt, 11); ok || reason == "" {
			t.Errorf("short ultimate (<30s) must be unsupported, got ok=%v reason=%q", ok, reason)
		}
	})

	t.Run("basic_haste_excluded_from_ultimate", func(t *testing.T) {
		cat := buildSpellTimerHasteCatalog([]spellTimerItemCatalogEntry{
			{ID: 9501, Name: "基础急速测试甲", Description: "<stats>+20 基础技能急速<br>+15 装备技能急速<br>+10 召唤师技能急速</stats>"},
			{ID: 9502, Name: "BasicHasteArmorEN", Description: "<stats>20 Basic Ability Haste<br>15 Item Ability Haste<br>10 Summoner Spell Haste</stats>"},
		}, nil)
		r, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey:        spellTimerKeyUltimate,
			BaseSeconds:     120,
			At:              100,
			Level:           11,
			Position:        "TOP",
			ItemIDs:         []int{9501, 9502},
			RuneTrees:       [2]int{8000, 8400}, // 精密系（传说：急速 9105 仅作用于基础技能，不计入大招）
			ShardHaste:      spellTimerTriNo,
			Transcendence:   spellTimerTriNo,
			JackOfAllTrades: spellTimerTriNo,
			UltimateHunter:  spellTimerTriNo,
			HasteCatalog:    cat,
		})
		if !ok {
			t.Fatal("basic haste exclusion compute failed")
		}
		assertR352Near(t, "basic haste excluded earliest", r.Earliest-100, 120.0, 1e-6)
		assertR352Near(t, "basic haste excluded latest", r.Latest-100, 120.0, 1e-6)
	})

	t.Run("each_source_independently", func(t *testing.T) {
		baseCast := func() spellTimerCast {
			return spellTimerCast{
				SpellKey:        spellTimerKeyUltimate,
				BaseSeconds:     120,
				At:              100,
				Level:           11,
				Position:        "BOTTOM",
				RuneTrees:       [2]int{8000, 8400},
				ShardHaste:      spellTimerTriNo,
				Transcendence:   spellTimerTriNo,
				JackOfAllTrades: spellTimerTriNo,
				UltimateHunter:  spellTimerTriNo,
			}
		}

		// 1. 装备普通急速 + 终极急速：3118(AH=15, UH=20) + 3073(UH=30) -> 总急速 65 -> 120*100/165 = 72.727273
		cItems := baseCast()
		cItems.ItemIDs = []int{3118, 3073}
		rItems, _ := computeSpellTimerReady(cItems)
		assertR352Near(t, "3118+3073 earliest", rItems.Earliest-100, 72.727273, 1e-4)
		assertR352Near(t, "3118+3073 latest", rItems.Latest-100, 72.727273, 1e-4)

		// 2. 海克斯科技亚龙（每条 +5）：1/2/3/4 条
		drakeExpect := []struct {
			drakes int
			want   float64
		}{
			{1, 114.285714}, // 120*100/105
			{2, 109.090909}, // 120*100/110
			{3, 104.347826}, // 120*100/115
			{4, 100.000000}, // 120*100/120
		}
		for _, dc := range drakeExpect {
			c := baseCast()
			c.HextechDrakes = dc.drakes
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, fmt.Sprintf("hextech drake x%d earliest", dc.drakes), r.Earliest-100, dc.want, 1e-4)
			assertR352Near(t, fmt.Sprintf("hextech drake x%d latest", dc.drakes), r.Latest-100, dc.want, 1e-4)
		}

		// 3. 属性碎片 5007 (+8)：确定 Yes / 未知 Unknown / 确定 No
		for _, sc := range []struct {
			name     string
			state    spellTimerTriState
			wantFast float64
			wantSlow float64
		}{
			{"shard_yes", spellTimerTriYes, 111.111111, 111.111111}, // 120*100/108
			{"shard_unknown", spellTimerTriUnknown, 111.111111, 120.0},
			{"shard_no", spellTimerTriNo, 120.0, 120.0},
		} {
			c := baseCast()
			c.ShardHaste = sc.state
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, sc.name+" earliest", r.Earliest-100, sc.wantFast, 1e-4)
			assertR352Near(t, sc.name+" latest", r.Latest-100, sc.wantSlow, 1e-4)
		}

		// 4. 超然 8210（巫术系 8200：Lv4=0, Lv5=+5, Lv8=+10）：确定 Yes / 未知 Unknown / 非巫术系
		for _, tc := range []struct {
			name     string
			trees    [2]int
			level    int
			state    spellTimerTriState
			wantFast float64
			wantSlow float64
		}{
			{"trans_lv4_yes", [2]int{8200, 8400}, 4, spellTimerTriYes, 120.0, 120.0},
			{"trans_lv5_yes", [2]int{8200, 8400}, 5, spellTimerTriYes, 114.285714, 114.285714},
			{"trans_lv8_yes", [2]int{8200, 8400}, 8, spellTimerTriYes, 109.090909, 109.090909},
			{"trans_lv8_unknown", [2]int{8200, 8400}, 8, spellTimerTriUnknown, 109.090909, 120.0},
			{"trans_wrong_tree", [2]int{8000, 8400}, 8, spellTimerTriYes, 120.0, 120.0},
		} {
			c := baseCast()
			c.RuneTrees = tc.trees
			c.Level = tc.level
			c.Transcendence = tc.state
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, tc.name+" earliest", r.Earliest-100, tc.wantFast, 1e-4)
			assertR352Near(t, tc.name+" latest", r.Latest-100, tc.wantSlow, 1e-4)
		}

		// 5. 万事通 8316（启迪系 8300）：3118(ap,mana,ah)+3158(ah,ms) -> 4 种独立属性(+4) + 3118(AH15+UH20) + 3158(AH10)
		// 含万事通总急速 = 49 -> 120*100/149 = 80.536913；不含万事通总急速 = 45 -> 120*100/145 = 82.758621
		for _, jc := range []struct {
			name     string
			trees    [2]int
			state    spellTimerTriState
			wantFast float64
			wantSlow float64
		}{
			{"jack_yes", [2]int{8300, 8400}, spellTimerTriYes, 80.536913, 80.536913},
			{"jack_unknown", [2]int{8300, 8400}, spellTimerTriUnknown, 80.536913, 82.758621},
			{"jack_wrong_tree", [2]int{8000, 8400}, spellTimerTriYes, 82.758621, 82.758621},
		} {
			c := baseCast()
			c.ItemIDs = []int{3118, 3158}
			c.RuneTrees = jc.trees
			c.JackOfAllTrades = jc.state
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, jc.name+" earliest", r.Earliest-100, jc.wantFast, 1e-4)
			assertR352Near(t, jc.name+" latest", r.Latest-100, jc.wantSlow, 1e-4)
		}

		// 6. 蓝 Buff（仅 JUNGLE / MIDDLE 算进最早，不算进最晚；Lv<6:+10, Lv6-10:+15, Lv11+:+20）
		for _, bc := range []struct {
			name     string
			pos      string
			level    int
			wantFast float64
			wantSlow float64
		}{
			{"blue_jg_lv5", "JUNGLE", 5, 109.090909, 120.0},
			{"blue_mid_lv6", "MIDDLE", 6, 104.347826, 120.0},
			{"blue_mid_lv11", "MIDDLE", 11, 100.0, 120.0},
			{"blue_top_lv11_none", "TOP", 11, 120.0, 120.0},
		} {
			c := baseCast()
			c.Position = bc.pos
			c.Level = bc.level
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, bc.name+" earliest", r.Earliest-100, bc.wantFast, 1e-4)
			assertR352Near(t, bc.name+" latest", r.Latest-100, bc.wantSlow, 1e-4)
		}

		// 7. 终极猎人 8106（主宰系 8100：6 + 5*stacks，上限 5 层 = 31）
		for _, uc := range []struct {
			name     string
			trees    [2]int
			state    spellTimerTriState
			stacks   int
			wantFast float64
			wantSlow float64
		}{
			{"uh_0_yes", [2]int{8100, 8400}, spellTimerTriYes, 0, 113.207547, 113.207547}, // 120*100/106
			{"uh_3_yes", [2]int{8100, 8400}, spellTimerTriYes, 3, 99.173554, 99.173554},   // 120*100/121
			{"uh_5_yes", [2]int{8100, 8400}, spellTimerTriYes, 5, 91.603053, 91.603053},   // 120*100/131
			{"uh_7_capped_5", [2]int{8100, 8400}, spellTimerTriYes, 7, 91.603053, 91.603053},
			{"uh_3_unknown", [2]int{8100, 8400}, spellTimerTriUnknown, 3, 99.173554, 120.0},
			{"uh_wrong_tree", [2]int{8000, 8400}, spellTimerTriYes, 5, 120.0, 120.0},
		} {
			c := baseCast()
			c.RuneTrees = uc.trees
			c.UltimateHunter = uc.state
			c.UltimateHunterStacks = uc.stacks
			r, _ := computeSpellTimerReady(c)
			assertR352Near(t, uc.name+" earliest", r.Earliest-100, uc.wantFast, 1e-4)
			assertR352Near(t, uc.name+" latest", r.Latest-100, uc.wantSlow, 1e-4)
		}

		// 8. PostEffectSeconds（仅计入最晚且不吃急速）：3171(AH=20) -> 早 100.0，晚 100.0 + 6.5 = 106.5
		cPost := baseCast()
		cPost.ItemIDs = []int{3171}
		cPost.PostEffectSeconds = 6.5
		rPost, _ := computeSpellTimerReady(cPost)
		assertR352Near(t, "post_effect earliest", rPost.Earliest-100, 100.0, 1e-6)
		assertR352Near(t, "post_effect latest (+6.5s not hasted)", rPost.Latest-100, 106.5, 1e-6)

		// 9. 公理圆弧（6696：AH=20，穿甲=18 -> 返还率 10% + 0.25%*18 = 14.5%；120s 冷却 100.0s，单次返还 14.5s）
		cAxiom1 := baseCast()
		cAxiom1.ItemIDs = []int{6696}
		cAxiom1.AxiomKillTimes = []float64{120, 130}
		rAxiom1, _ := computeSpellTimerReady(cAxiom1)
		// 200 - 14.5 - 14.5 = 171.0
		assertR352Near(t, "axiom two kills earliest", rAxiom1.Earliest, 171.0, 1e-4)
		assertR352Near(t, "axiom two kills latest", rAxiom1.Latest, 171.0, 1e-4)

		// 公理圆弧触底保护（剩余冷却不低于 0.5s）：原 200 就绪，190 击杀剩余 10s < 14.5s -> 190.5
		cAxiomFloor := baseCast()
		cAxiomFloor.ItemIDs = []int{6696}
		cAxiomFloor.AxiomKillTimes = []float64{190}
		rAxiomFloor, _ := computeSpellTimerReady(cAxiomFloor)
		assertR352Near(t, "axiom floor 0.5s earliest", rAxiomFloor.Earliest, 190.5, 1e-4)
		assertR352Near(t, "axiom floor 0.5s latest", rAxiomFloor.Latest, 190.5, 1e-4)
	})

	t.Run("multi_source_combination", func(t *testing.T) {
		// 组合核验（全部独立手算常量）：
		// Lv11 MIDDLE，基础 120s，At=500，装备 3118(AH15,UH20)+6696(AH20,Leth18)，海克斯龙 2 条(+10)，
		// 属性碎片 Unknown(早+8/晚+0)，超然(巫术 8200) Yes(+10)，终极猎人(主宰 8100) 3层 Unknown(早+21/晚+0)，
		// 蓝 Buff MIDDLE Lv11(早+20/晚+0)，PostEffectSeconds=4.0，At=520 一次公理圆弧击杀（返还率 10% + 0.25%*18 = 0.145）：
		// - slowH = 15 + 20 + 20 + 10 + 10 = 75 -> cdSlow = 120*100/175 = 68.571429
		// - fastH = 75 + 8 + 21 + 20 = 124      -> cdFast = 120*100/224 = 53.571429
		// - 返还前：earliest = 553.571429，latest = 500 + 4.0 + 68.571429 = 572.571429
		// - 520s 击杀返还：earliest = 553.571429 - 7.767857 = 545.803571；latest = 572.571429 - 9.942857 = 562.628571
		r, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey:             spellTimerKeyUltimate,
			BaseSeconds:          120,
			At:                   500,
			Level:                11,
			Position:             "MIDDLE",
			ItemIDs:              []int{3118, 6696},
			RuneTrees:            [2]int{8200, 8100},
			ShardHaste:           spellTimerTriUnknown,
			Transcendence:        spellTimerTriYes,
			JackOfAllTrades:      spellTimerTriNo,
			UltimateHunter:       spellTimerTriUnknown,
			UltimateHunterStacks: 3,
			HextechDrakes:        2,
			PostEffectSeconds:    4.0,
			AxiomKillTimes:       []float64{520},
		})
		if !ok {
			t.Fatal("multi-source combination compute failed")
		}
		assertR352Near(t, "combo HasteFast", r.HasteFast, 124.0, 1e-6)
		assertR352Near(t, "combo HasteSlow", r.HasteSlow, 75.0, 1e-6)
		assertR352Near(t, "combo Earliest after Axiom refund", r.Earliest, 545.803571, 1e-4)
		assertR352Near(t, "combo Latest after PostEffect + Axiom refund", r.Latest, 562.628571, 1e-4)
	})
}

// TestR352P23DuplicateLucidityBootsUltimateAbilityHaste 核验异常重复 3158/3171 时大招普通技能急速只取最高且计入一次。
func TestR352P23DuplicateLucidityBootsUltimateAbilityHaste(t *testing.T) {
	newUltCast := func(items []int, cat *spellTimerHasteCatalog) spellTimerCast {
		return spellTimerCast{
			SpellKey:        spellTimerKeyUltimate,
			BaseSeconds:     120,
			At:              100,
			Level:           11,
			Position:        "BOTTOM",
			ItemIDs:         items,
			RuneTrees:       [2]int{8300, 8400},
			Cosmic:          spellTimerCosmicNo,
			ShardHaste:      spellTimerTriNo,
			Transcendence:   spellTimerTriNo,
			JackOfAllTrades: spellTimerTriNo,
			UltimateHunter:  spellTimerTriNo,
			HasteCatalog:    cat,
		}
	}

	t.Run("both_boots_forward_and_reverse_and_duplicates", func(t *testing.T) {
		cases := []struct {
			name      string
			items     []int
			wantHaste float64
			wantCD    float64
		}{
			{"3158_then_3171", []int{3158, 3171}, 20.0, 100.0},
			{"3171_then_3158", []int{3171, 3158}, 20.0, 100.0},
			{"dup_3158", []int{3158, 3158}, 10.0, 109.090909},
			{"dup_3171", []int{3171, 3171}, 20.0, 100.0},
			// 3158+3171(取最高 AH=20) + 3118(AH=15, UH=20) => 总急速 55 => 120*100/155 = 77.419355
			{"both_boots_plus_malignance", []int{3158, 3171, 3118}, 55.0, 77.419355},
		}
		for _, tc := range cases {
			r, ok := computeSpellTimerReady(newUltCast(tc.items, nil))
			if !ok {
				t.Fatalf("%s: computeSpellTimerReady failed", tc.name)
			}
			assertR352Near(t, tc.name+" HasteFast", r.HasteFast, tc.wantHaste, 1e-6)
			assertR352Near(t, tc.name+" HasteSlow", r.HasteSlow, tc.wantHaste, 1e-6)
			assertR352Near(t, tc.name+" Earliest CD", r.Earliest-100, tc.wantCD, 1e-4)
			assertR352Near(t, tc.name+" Latest CD", r.Latest-100, tc.wantCD, 1e-4)
		}
	})

	t.Run("dynamic_catalog_max_and_summoner_haste_unchanged", func(t *testing.T) {
		cat1 := &spellTimerHasteCatalog{
			SummonerHasteByItem: map[int]float64{3158: 10, 3171: 20},
			AbilityHasteByItem:  map[int]float64{3158: 14, 3171: 22, 3118: 17},
			UltimateHasteByItem: map[int]float64{3118: 23},
		}
		// 22 + 17 + 23 = 62 => 120*100/162 = 74.074074
		r1, ok := computeSpellTimerReady(newUltCast([]int{3158, 3171, 3118}, cat1))
		if !ok {
			t.Fatal("dynamic cat1 compute failed")
		}
		assertR352Near(t, "dynamic cat1 HasteFast", r1.HasteFast, 62.0, 1e-6)
		assertR352Near(t, "dynamic cat1 CD", r1.Earliest-100, 74.074074, 1e-4)

		// 动态目录中 3158 > 3171 时同样取最高值 25 => 120*100/125 = 96.0
		cat2 := &spellTimerHasteCatalog{
			SummonerHasteByItem: map[int]float64{3158: 10, 3171: 20},
			AbilityHasteByItem:  map[int]float64{3158: 25, 3171: 18},
		}
		r2, ok := computeSpellTimerReady(newUltCast([]int{3158, 3171}, cat2))
		if !ok {
			t.Fatal("dynamic cat2 compute failed")
		}
		assertR352Near(t, "dynamic cat2 HasteFast", r2.HasteFast, 25.0, 1e-6)
		assertR352Near(t, "dynamic cat2 CD", r2.Earliest-100, 96.0, 1e-4)

		// 召唤师技能急速不受影响：闪现 300s + [3158, 3171] -> 300*100/120 = 250.0s
		rFlash, ok := computeSpellTimerReady(spellTimerCast{
			SpellKey:    "SummonerFlash",
			BaseSeconds: 300,
			At:          100,
			ItemIDs:     []int{3158, 3171},
			Cosmic:      spellTimerCosmicNo,
		})
		if !ok {
			t.Fatal("flash compute failed")
		}
		assertR352Near(t, "flash with both boots CD", rFlash.Earliest-100, 250.0, 1e-4)
	})
}

// TestR352P23DDragonMaxAmmoFallbackAndTolerance 核验 Data Dragon maxammo 容错解析、内部缓存/克隆与回退入口。
func TestR352P23DDragonMaxAmmoFallbackAndTolerance(t *testing.T) {
	t.Run("parse_tolerance_and_clone_and_no_ui_serialization", func(t *testing.T) {
		// 本地最小夹具：Q 字符串正值、W 数字正值、E -1、R 长 CD + 字符串正值（模拟 16.24.1 7/17/42）
		validFixture := []byte(`{"data":{"Corki":{"partype":"法力","spells":[
			{"id":"CorkiQ","name":"磷光炸弹","description":"Q","costType":"法力","cost":[60],"cooldown":[8],"range":[825],"maxammo":"2","image":{"full":"CorkiQ.png"}},
			{"id":"CorkiW","name":"瓦尔基里俯冲","description":"W","costType":"法力","cost":[80],"cooldown":[20],"range":[600],"maxammo":4,"image":{"full":"CorkiW.png"}},
			{"id":"CorkiE","name":"格林机枪","description":"E","costType":"法力","cost":[50],"cooldown":[16],"range":[600],"maxammo":"-1","image":{"full":"CorkiE.png"}},
			{"id":"CorkiR","name":"火箭轰击","description":"R","costType":"法力","cost":[35,35,35],"cooldown":[50,45,40],"range":[1300,1300,1300],"maxammo":"4","image":{"full":"CorkiR.png"}}
		]}}}`)
		abilities, err := parseChampionAbilityDescriptions(validFixture, "Corki", "16.24.1")
		if err != nil {
			t.Fatalf("parseChampionAbilityDescriptions failed: %v", err)
		}
		if abilities["Q"].MaxAmmo != 2 || abilities["W"].MaxAmmo != 4 || abilities["E"].MaxAmmo != 0 || abilities["R"].MaxAmmo != 4 {
			t.Fatalf("unexpected MaxAmmo values: Q=%d W=%d E=%d R=%d",
				abilities["Q"].MaxAmmo, abilities["W"].MaxAmmo, abilities["E"].MaxAmmo, abilities["R"].MaxAmmo)
		}
		cloned := cloneAssetDescriptions(abilities)
		if cloned["R"].MaxAmmo != 4 {
			t.Fatalf("cloneAssetDescriptions lost MaxAmmo: got %d, want 4", cloned["R"].MaxAmmo)
		}

		// 验证不会序列化到对外 UI 结构 championAsset
		rows := []championMetricRow{{Assets: []championAsset{{Kind: "spell"}, {Kind: "spell"}, {Kind: "spell"}}}}
		decorateChampionSkills(rows, abilities)
		rawUI, err := json.Marshal(rows[0].Ultimate)
		if err != nil {
			t.Fatalf("marshal UI ultimate failed: %v", err)
		}
		if strings.Contains(strings.ToLower(string(rawUI)), "maxammo") {
			t.Fatalf("UI championAsset must not serialize maxammo: %s", string(rawUI))
		}

		// 异常/负值/缺失/null/非正整数不得导致整批描述解析失败，且全部归一化为 0
		malformedFixture := []byte(`{"data":{"TestChamp":{"partype":"法力","spells":[
			{"id":"Q","name":"Q","description":"Q","cooldown":[10],"maxammo":null,"image":{"full":"Q.png"}},
			{"id":"W","name":"W","description":"W","cooldown":[12],"maxammo":"not-a-number","image":{"full":"W.png"}},
			{"id":"E","name":"E","description":"E","cooldown":[14],"maxammo":{"nested":1},"image":{"full":"E.png"}},
			{"id":"R","name":"R","description":"R","cooldown":[120,100,80],"maxammo":-1,"image":{"full":"R.png"}}
		]}}}`)
		malformed, err := parseChampionAbilityDescriptions(malformedFixture, "TestChamp", "16.24.1")
		if err != nil {
			t.Fatalf("malformed maxammo should not fail batch parse: %v", err)
		}
		for _, slot := range []string{"Q", "W", "E", "R"} {
			if malformed[slot].MaxAmmo != 0 {
				t.Errorf("slot %s malformed maxammo = %d, want 0", slot, malformed[slot].MaxAmmo)
			}
		}
		if len(malformed["R"].Cooldowns) != 3 || malformed["R"].Cooldowns[0] != 120 {
			t.Fatalf("R cooldowns lost on malformed fixture: %+v", malformed["R"])
		}
	})

	t.Run("actual_fallback_entry_and_lcu_priority", func(t *testing.T) {
		for _, raw := range []string{"", `"0"`, "1.5", "1e30", "9223372036854775808"} {
			if got := parseDDragonPositiveMaxAmmo([]byte(raw)); got != 0 {
				t.Fatalf("maxammo %q yielded %d, want 0", raw, got)
			}
		}
		var ddHits int32
		prov := newChampionProvider()
		prov.patch = "16.24.1"
		prov.championMeta[42] = championMetadata{ID: 42, Key: "Corki", Slug: "corki"}
		prov.championKeys["corki"] = "Corki"
		prov.championMeta[238] = championMetadata{ID: 238, Key: "Zed", Slug: "zed"}
		prov.championKeys["zed"] = "Zed"
		prov.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&ddHits, 1)
			var body string
			switch req.URL.Path {
			case "/cdn/16.24.1/data/zh_CN/champion/Corki.json":
				// 长 CD (>=30s) + 字符串正充能，必须依赖 MaxAmmo 识别为 ammo 而非短冷却
				body = `{"data":{"Corki":{"partype":"法力","spells":[
					{"id":"Q","name":"Q","cooldown":[8],"maxammo":"-1","image":{"full":"Q.png"}},
					{"id":"W","name":"W","cooldown":[20],"maxammo":"-1","image":{"full":"W.png"}},
					{"id":"E","name":"E","cooldown":[16],"maxammo":"-1","image":{"full":"E.png"}},
					{"id":"CorkiR","name":"R","cooldown":[50,45,40],"maxammo":"4","image":{"full":"CorkiR.png"}}
				]}}}`
			case "/cdn/16.24.1/data/zh_CN/champion/Zed.json":
				body = `{"data":{"Zed":{"partype":"能量","spells":[
					{"id":"Q","name":"Q","cooldown":[6],"maxammo":"-1","image":{"full":"Q.png"}},
					{"id":"W","name":"W","cooldown":[20],"maxammo":"-1","image":{"full":"W.png"}},
					{"id":"E","name":"E","cooldown":[5],"maxammo":"-1","image":{"full":"E.png"}},
					{"id":"ZedR","name":"R","cooldown":[120,100,80],"maxammo":"-1","image":{"full":"ZedR.png"}}
				]}}}`
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}

		// 1. LCU 不可用时走实际 Data Dragon 回退入口，带入 MaxAmmo=4 并由 classifySpellTimerUltimate 识别为 ammo
		aFallback := &app{champions: prov}
		if zed, ok := aFallback.loadSpellTimerUltimateSpec(context.Background(), 238); !ok || zed.Source != "ddragon" || zed.MaxAmmo != 0 {
			t.Fatalf("unexpected Zed fallback: %+v ok=%v", zed, ok)
		}
		specCorki, ok := aFallback.loadSpellTimerUltimateSpec(context.Background(), 42)
		if !ok || specCorki.Source != "ddragon" {
			t.Fatalf("expected Corki ddragon fallback, got %+v ok=%v", specCorki, ok)
		}
		if specCorki.MaxAmmo != 4 || specCorki.Cooldowns != ([3]float64{50, 45, 40}) {
			t.Fatalf("Corki ddragon fallback spec mismatch: %+v", specCorki)
		}
		if _, reason, ok := classifySpellTimerUltimate(specCorki, 11); ok || reason != "ammo" {
			t.Fatalf("Corki long-CD + MaxAmmo=4 classify = (%q,%v), want ('ammo',false)", reason, ok)
		}
		// 再次通过新 app（清空 ultSpec 缓存但保留 provider 技能缓存）验证 provider 缓存保留 MaxAmmo 且不重拉网络
		hitsBefore := atomic.LoadInt32(&ddHits)
		aCached := &app{champions: prov}
		specCorki2, ok := aCached.loadSpellTimerUltimateSpec(context.Background(), 42)
		if !ok || specCorki2.MaxAmmo != 4 {
			t.Fatalf("cached provider abilities lost MaxAmmo: %+v ok=%v", specCorki2, ok)
		}
		if atomic.LoadInt32(&ddHits) != hitsBefore {
			t.Fatalf("expected provider abilities cache hit without extra fetch, hits %d -> %d", hitsBefore, atomic.LoadInt32(&ddHits))
		}

		// 2. LCU 存在时优先 LCU，不回退 Data Dragon
		lcuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/lol-game-data/assets/v1/champions/42.json" {
				_, _ = w.Write([]byte(`{"spells":[{},{},{},{"cooldownCoefficients":[60,55,50],"ammo":{"maxAmmo":7}}]}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer lcuSrv.Close()

		hitsBeforeLCU := atomic.LoadInt32(&ddHits)
		aLCU := &app{
			champions: prov,
			lcu: &LCUClient{
				baseURL: lcuSrv.URL,
				token:   "test-token",
				port:    12345,
				http:    lcuSrv.Client(),
			},
		}
		specLCU, ok := aLCU.loadSpellTimerUltimateSpec(context.Background(), 42)
		if !ok || specLCU.Source != "lcu" || specLCU.MaxAmmo != 7 || specLCU.Cooldowns != ([3]float64{60, 55, 50}) {
			t.Fatalf("expected LCU priority over ddragon, got %+v ok=%v", specLCU, ok)
		}
		if atomic.LoadInt32(&ddHits) != hitsBeforeLCU {
			t.Fatalf("LCU success must not trigger Data Dragon fetch")
		}
	})
}

// TestR352P23UnsupportedMechanicUltimatesAndMasterYiPositive 核验 P2.3 条件重置/额外施放逐英雄降级与易大师/普通英雄正例。
func TestR352P23UnsupportedMechanicUltimatesAndMasterYiPositive(t *testing.T) {
	unsupportedChamps := []struct {
		id   int64
		name string
	}{
		{43, "Karma"},
		{81, "Ezreal"},
		{55, "Katarina"},
		{122, "Darius"},
		{805, "Locke"},
		{103, "Ahri"},
		{234, "Viego"},
		{555, "Pyke"},
		{711, "Vex"},
		{950, "Naafiri"},
	}

	for _, tc := range unsupportedChamps {
		t.Run("unsupported_"+tc.name, func(t *testing.T) {
			spec := spellTimerUltimateSpec{
				ChampionID: tc.id,
				Cooldowns:  [3]float64{120, 100, 80},
				MaxAmmo:    0,
			}
			for _, lv := range []int{6, 11, 16} {
				cd, reason, ok := classifySpellTimerUltimate(spec, lv)
				if ok || cd != 0 || reason != "unsupported-mechanic" {
					t.Errorf("%s(%d) lv=%d got=(%.1f,%q,%v), want (0,'unsupported-mechanic',false)", tc.name, tc.id, lv, cd, reason, ok)
				}
			}
			tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
				{
					ID:           0,
					ChampionID:   tc.id,
					Champion:     tc.name,
					Level:        11,
					Position:     "MIDDLE",
					Spells:       [2]string{"SummonerFlash", "SummonerDot"},
					UltimateSpec: spec,
					HasUltSpec:   true,
				},
			})
			outcome, reason := tr.RecordWithReason(0, spellTimerKeyUltimate, 500, 500.5, 1)
			if outcome != spellTimerOutcomeUnsupported || reason != "unsupported-mechanic" {
				t.Fatalf("%s(%d) RecordWithReason = (%v,%q), want (unsupported,'unsupported-mechanic')", tc.name, tc.id, outcome, reason)
			}
			if tr.HasAny() {
				t.Fatalf("%s(%d) unsupported Ultimate must not create timer record", tc.name, tc.id)
			}
		})
	}

	t.Run("master_yi_and_normal_champions_positive", func(t *testing.T) {
		positives := []struct {
			id   int64
			name string
			cds  [3]float64
		}{
			// 易大师（11）：击杀只减少普通（基础）技能冷却，不据此拒绝 R
			{11, "MasterYi", [3]float64{85, 85, 85}},
			// 阿卡丽（84）：正常多段/施放后起算大招，禁止一概屏蔽
			{84, "Akali", [3]float64{100, 80, 60}},
			// 拉克丝（99）、劫（238）：普通大招
			{99, "Lux", [3]float64{60, 50, 40}},
			{238, "Zed", [3]float64{120, 100, 80}},
		}
		for _, tc := range positives {
			spec := spellTimerUltimateSpec{
				ChampionID: tc.id,
				Cooldowns:  tc.cds,
			}
			for i, lv := range []int{6, 11, 16} {
				cd, reason, ok := classifySpellTimerUltimate(spec, lv)
				if !ok || reason != "" || cd != tc.cds[i] {
					t.Errorf("%s(%d) lv=%d got=(%.1f,%q,%v), want (%.1f,'',true)", tc.name, tc.id, lv, cd, reason, ok, tc.cds[i])
				}
			}
		}
	})
}
