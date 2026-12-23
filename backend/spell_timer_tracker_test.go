package main

import (
	"sync"
	"testing"
)

func TestSpellTimerTrackerRecordRepeatRestartCancelAndUnsupported(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:       2,
			Champion: "Vayne",
			Level:    9,
			Cosmic:   spellTimerCosmicNo,
			Spells:   [2]string{"SummonerBarrier", "SummonerFlash"},
		},
		{
			ID:       1,
			Champion: "Seraphine",
			Level:    9,
			Cosmic:   spellTimerCosmicNo,
			Spells:   [2]string{"SummonerFlash", "SummonerHeal"},
		},
	})

	if tr.HasAny() {
		t.Fatal("初始不应有任何记录")
	}
	if got := tr.Snapshot(100); len(got) != 0 {
		t.Fatalf("初始 Snapshot 应为空，实际 %d", len(got))
	}

	// 不支持的技能：海克斯闪现罗网、惩戒、未知技能
	for _, raw := range []string{
		"SummonerFlashPerksHextechFlashtraptionV2",
		"S5_SummonerSmitePlayerGanker",
		"SummonerSmite",
		"UnknownSpell",
	} {
		if out := tr.Record(1, raw, 100, 101); out != spellTimerOutcomeUnsupported {
			t.Errorf("Record(%s) = %q，应为 unsupported", raw, out)
		}
		if out := tr.Cancel(1, raw); out != spellTimerOutcomeUnsupported {
			t.Errorf("Cancel(%s) = %q，应为 unsupported", raw, out)
		}
	}

	// 首次记录：tClick - tTab = 1.5s <= 3s，使用 tTab=100 作为 t0
	if out := tr.Record(2, "GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", 100, 101.5); out != spellTimerOutcomeRecorded {
		t.Fatalf("首次记录返回 %q，应为 recorded", out)
	}
	if !tr.HasAny() {
		t.Fatal("记录后 HasAny 应为 true")
	}

	// 10 秒内重复点击（含恰好 10 秒）忽略
	if out := tr.Record(2, "SummonerFlash", 105, 106.0); out != spellTimerOutcomeRepeatIgnored {
		t.Fatalf("4.5 秒后重复点击返回 %q，应为 repeat-ignored", out)
	}
	if out := tr.Record(2, "SummonerFlash", 110, 111.5); out != spellTimerOutcomeRepeatIgnored {
		t.Fatalf("恰好 10 秒重复点击返回 %q，应为 repeat-ignored", out)
	}
	snap := tr.Snapshot(250)
	if len(snap) != 1 || snap[0].EnemyID != 2 || len(snap[0].Spells) != 1 {
		t.Fatalf("Snapshot 结构不对：%+v", snap)
	}
	sv := snap[0].Spells[0]
	spellTimerNear(t, "首次 Earliest", sv.Earliest, 400)
	spellTimerNear(t, "首次 Latest", sv.Latest, 400)
	if sv.State != spellTimerCooling {
		t.Errorf("t=250 状态应为 cooling，实际 %q", sv.State)
	}
	spellTimerNear(t, "Progress", sv.Progress, 0.5)
	spellTimerNear(t, "Remaining", sv.Remaining, 150)

	// 超过 10 秒重新计时（且 tClick - tTab = 5s > 3s，应取 tClick=115）
	if out := tr.Record(2, "SummonerFlash", 110, 115); out != spellTimerOutcomeRestarted {
		t.Fatalf("超过 10 秒点击返回 %q，应为 restarted", out)
	}
	snap = tr.Snapshot(115)
	spellTimerNear(t, "重新计时 Earliest", snap[0].Spells[0].Earliest, 415)

	// 记录敌人 1 的技能，验证 Snapshot 按敌人 ID 升序
	if out := tr.Record(1, "SummonerHeal", 120, 121); out != spellTimerOutcomeRecorded {
		t.Fatalf("记录敌人 1 返回 %q", out)
	}
	snap = tr.Snapshot(500)
	if len(snap) != 2 || snap[0].EnemyID != 1 || snap[1].EnemyID != 2 {
		t.Fatalf("Snapshot 应按敌人 ID 升序：%+v", snap)
	}
	if snap[0].Spells[0].State != spellTimerUp || snap[0].Spells[0].Progress != 1 || snap[0].Spells[0].Remaining != 0 {
		t.Errorf("已就绪状态字段不对：%+v", snap[0].Spells[0])
	}

	// 取消不存在的记录
	if out := tr.Cancel(1, "SummonerFlash"); out != spellTimerOutcomeNothingToCancel {
		t.Fatalf("取消未记录技能返回 %q，应为 nothing-to-cancel", out)
	}
	if out := tr.Cancel(99, "SummonerFlash"); out != spellTimerOutcomeNothingToCancel {
		t.Fatalf("取消不存在敌人返回 %q，应为 nothing-to-cancel", out)
	}

	// 取消已有记录
	if out := tr.Cancel(1, "SummonerHeal"); out != spellTimerOutcomeCanceled {
		t.Fatalf("取消敌人 1 治疗返回 %q", out)
	}
	if out := tr.Cancel(2, "SummonerFlash"); out != spellTimerOutcomeCanceled {
		t.Fatalf("取消敌人 2 闪现返回 %q", out)
	}
	if tr.HasAny() {
		t.Fatal("全部取消后 HasAny 应为 false")
	}
}

func TestSpellTimerTrackerUpdateEnemyBootsAndStoredBySpellKey(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:       1,
			Champion: "Kassadin",
			Level:    9,
			Cosmic:   spellTimerCosmicNo,
			Unsealed: true,
			Spells:   [2]string{"SummonerFlash", "SummonerTeleport"},
		},
	})

	// t=100 放闪现（基础 300s -> Earliest=400, Latest=400）
	tr.Record(1, "SummonerFlash", 100, 100.5)

	// t=200 买了明朗之靴（3158，+10），正在走的冷却最早和最晚时间都不变
	tr.UpdateEnemy(200, spellTimerTrackedEnemy{
		ID:       1,
		Champion: "Kassadin",
		Level:    10,
		Items:    []int{3158},
		Cosmic:   spellTimerCosmicNo,
		Unsealed: true,
		Spells:   [2]string{"SummonerFlash", "SummonerDot"}, // 启封的秘籍换掉了第二个技能
	})

	snap := tr.Snapshot(200)
	sv := snap[0].Spells[0]
	spellTimerNear(t, "买 3158 后 Earliest 不变", sv.Earliest, 400)
	spellTimerNear(t, "买 3158 后 Latest 不变", sv.Latest, 400)
	spellTimerNear(t, "买 3158 后旧记录 Haste 不变", sv.Haste, 0)

	// t=205 升级到 3171（+20），正在走的冷却仍不变
	tr.UpdateEnemy(205, spellTimerTrackedEnemy{
		ID:       1,
		Champion: "Kassadin",
		Level:    10,
		Items:    []int{3171},
		Cosmic:   spellTimerCosmicNo,
		Unsealed: true,
		Spells:   [2]string{"SummonerFlash", "SummonerDot"},
	})
	snapUpgrade := tr.Snapshot(205)
	spellTimerNear(t, "升级 3171 后 Earliest 不变", snapUpgrade[0].Spells[0].Earliest, 400)
	spellTimerNear(t, "升级 3171 后 Latest 不变", snapUpgrade[0].Spells[0].Latest, 400)
	if snapUpgrade[0].Spells[0].State != spellTimerCooling {
		t.Errorf("t=205 状态应为 cooling，实际 %q", snapUpgrade[0].Spells[0].State)
	}

	// 按「敌人 + 技能」存：换技能后记录点燃，新技能按当前鞋子急速（+20）计算，原有闪现记录仍在
	if out := tr.Record(1, "SummonerDot", 210, 210.5); out != spellTimerOutcomeRecorded {
		t.Fatalf("记录换来的点燃失败：%q", out)
	}
	snap2 := tr.Snapshot(220)
	if len(snap2[0].Spells) != 2 || snap2[0].Spells[0].Key != "SummonerFlash" || snap2[0].Spells[1].Key != "SummonerDot" {
		t.Fatalf("应同时保留闪现和点燃记录：%+v", snap2[0].Spells)
	}
	spellTimerNear(t, "买鞋后新放点燃按 3171 急速计算", snap2[0].Spells[1].Earliest, 210+180/1.2)
	spellTimerNear(t, "买鞋后新放点燃 Latest", snap2[0].Spells[1].Latest, 210+180/1.2)
}

func TestSpellTimerTrackerSetCosmicRecomputesRunningSpells(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:       1,
			Champion: "Lux",
			Level:    9,
			Cosmic:   spellTimerCosmicUnknown,
			Spells:   [2]string{"SummonerFlash", "SummonerDot"},
		},
	})

	// 未知星界洞悉时放闪现：Earliest = 100 + 300/1.18 = 354.24，Latest = 400
	tr.Record(1, "SummonerFlash", 100, 100.5)
	snap := tr.Snapshot(150)
	spellTimerNear(t, "未知星界 Earliest", snap[0].Spells[0].Earliest, 354.24)
	spellTimerNear(t, "未知星界 Latest", snap[0].Spells[0].Latest, 400)

	// spectator 确认带了星界洞悉：重算正在走的闪现，Earliest == Latest == 354.24
	tr.SetCosmic(1, spellTimerCosmicYes, "spectator")
	snap = tr.Snapshot(150)
	spellTimerNear(t, "确认有星界 Earliest", snap[0].Spells[0].Earliest, 354.24)
	spellTimerNear(t, "确认有星界 Latest", snap[0].Spells[0].Latest, 354.24)
	spellTimerNear(t, "确认有星界 Haste", snap[0].Spells[0].Haste, 18)
	if snap[0].Spells[0].CosmicSource != "spectator" {
		t.Errorf("CosmicSource 应为 spectator，实际 %q", snap[0].Spells[0].CosmicSource)
	}

	// UpdateEnemy 传入 Unknown 不得覆盖已确认的星界洞悉
	tr.UpdateEnemy(160, spellTimerTrackedEnemy{
		ID:       1,
		Champion: "Lux",
		Level:    10,
		Cosmic:   spellTimerCosmicUnknown,
		Spells:   [2]string{"SummonerFlash", "SummonerDot"},
	})
	snap = tr.Snapshot(160)
	if snap[0].Cosmic != spellTimerCosmicYes || snap[0].CosmicSource != "spectator" {
		t.Errorf("UpdateEnemy(Unknown) 不应覆盖已确认星界洞悉：%+v", snap[0])
	}
}

func TestSpellTimerTrackerCosmicInferenceRecomputeAndCancelRollback(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID:       1,
			Champion: "Annie",
			Level:    9,
			Cosmic:   spellTimerCosmicUnknown,
			Spells:   [2]string{"SummonerFlash", "SummonerDot"},
		},
	})

	// t=100 放闪现（未知星界），t=200 放点燃（未知星界：Earliest=200+180/1.18=352.54, Latest=380）
	tr.Record(1, "SummonerFlash", 100, 100.5)
	tr.Record(1, "SummonerDot", 200, 200.5)

	// t=360 第二次放闪现，间隔 260s ∈ [249.24, 295)，触发星界洞悉推断
	if out := tr.Record(1, "SummonerFlash", 360, 360.5); out != spellTimerOutcomeRestarted {
		t.Fatalf("第二次闪现返回 %q，应为 restarted", out)
	}

	snap := tr.Snapshot(365)
	if snap[0].Cosmic != spellTimerCosmicYes || snap[0].CosmicSource != "inferred" {
		t.Fatalf("应推断出星界洞悉：%+v", snap[0])
	}
	// 验证另一个正在走的技能（点燃）被重算，Earliest == Latest == 352.54
	var dotView spellTimerSpellView
	for _, s := range snap[0].Spells {
		if s.Key == "SummonerDot" {
			dotView = s
		}
	}
	spellTimerNear(t, "推断后点燃 Earliest", dotView.Earliest, 352.54)
	spellTimerNear(t, "推断后点燃 Latest", dotView.Latest, 352.54)

	// 取消触发推断的那次闪现点击：推断一并撤回，点燃恢复为未知区间 [352.54, 380]
	if out := tr.Cancel(1, "SummonerFlash"); out != spellTimerOutcomeCanceled {
		t.Fatalf("取消闪现返回 %q", out)
	}
	snap = tr.Snapshot(365)
	if snap[0].Cosmic != spellTimerCosmicUnknown || snap[0].CosmicSource != "" {
		t.Fatalf("取消推断点击后应撤回星界洞悉：%+v", snap[0])
	}
	if len(snap[0].Spells) != 1 || snap[0].Spells[0].Key != "SummonerDot" {
		t.Fatalf("撤回后应只剩点燃：%+v", snap[0].Spells)
	}
	spellTimerNear(t, "撤回后点燃 Earliest", snap[0].Spells[0].Earliest, 352.54)
	spellTimerNear(t, "撤回后点燃 Latest", snap[0].Spells[0].Latest, 380)
}

func TestSpellTimerTrackerInferenceExclusionsAndMaxBoots(t *testing.T) {
	// 1. 两次之间买过明朗之靴（哪怕后来卖掉），取最大鞋子急速 10，间隔 271s 不应误判为星界洞悉
	trBoots := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 1, Champion: "Lux", Level: 9, Cosmic: spellTimerCosmicUnknown, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
	})
	trBoots.Record(1, "SummonerFlash", 100, 100.5)
	trBoots.UpdateEnemy(150, spellTimerTrackedEnemy{ID: 1, Champion: "Lux", Level: 9, Items: []int{3158}, Spells: [2]string{"SummonerFlash", "SummonerDot"}})
	trBoots.UpdateEnemy(200, spellTimerTrackedEnemy{ID: 1, Champion: "Lux", Level: 9, Items: nil, Spells: [2]string{"SummonerFlash", "SummonerDot"}})
	trBoots.Record(1, "SummonerFlash", 371, 371.5) // gap=271，若按无鞋会误判，按期间最大鞋 10（冷却 272.73-5=267.73）不误判
	if snap := trBoots.Snapshot(375); snap[0].Cosmic != spellTimerCosmicUnknown {
		t.Errorf("期间买过鞋不应误判星界洞悉：%+v", snap[0])
	}

	// 2. 传送不参与推断
	trTP := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 1, Champion: "Chogath", Level: 9, Cosmic: spellTimerCosmicUnknown, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}},
	})
	trTP.Record(1, "SummonerTeleport", 100, 100.5)
	trTP.Record(1, "SummonerTeleport", 360, 360.5)
	if snap := trTP.Snapshot(365); snap[0].Cosmic != spellTimerCosmicUnknown {
		t.Errorf("传送不应参与星界洞悉推断：%+v", snap[0])
	}

	// 3. 启封的秘籍（8360 / Unsealed=true）不参与推断
	trUnsealed := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 1, Champion: "Ziggs", Level: 9, Cosmic: spellTimerCosmicUnknown, Unsealed: true, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}},
	})
	trUnsealed.Record(1, "SummonerFlash", 100, 100.5)
	trUnsealed.Record(1, "SummonerFlash", 360, 360.5)
	if snap := trUnsealed.Snapshot(365); snap[0].Cosmic != spellTimerCosmicUnknown {
		t.Errorf("启封的秘籍不应参与星界洞悉推断：%+v", snap[0])
	}
}

func TestSpellTimerTrackerConcurrentAccess(t *testing.T) {
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 1, Champion: "Lux", Level: 9, Cosmic: spellTimerCosmicUnknown, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
		{ID: 2, Champion: "Vayne", Level: 9, Cosmic: spellTimerCosmicNo, Spells: [2]string{"SummonerFlash", "SummonerBarrier"}},
	})

	var wg sync.WaitGroup
	runWorker := func(id int, tracker *spellTimerTracker) {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			base := float64(100 + i*15)
			tracker.Record(id, "SummonerFlash", base, base+0.5)
			tracker.UpdateEnemy(base+2, spellTimerTrackedEnemy{
				ID:       id,
				Champion: "Lux",
				Level:    9 + i%5,
				Items:    []int{3158},
				Spells:   [2]string{"SummonerFlash", "SummonerDot"},
			})
			_ = tracker.HasAny()
			_ = tracker.Snapshot(base + 5)
			if i%5 == 0 {
				tracker.SetCosmic(id, spellTimerCosmicYes, "history")
			}
			if i%7 == 0 {
				tracker.Cancel(id, "SummonerFlash")
			}
		}
	}

	wg.Add(4)
	go runWorker(1, tr)
	go runWorker(2, tr)
	go runWorker(1, tr)
	go runWorker(2, tr)
	wg.Wait()
}
