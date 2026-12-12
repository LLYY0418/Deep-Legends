package main

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R327 T29 返工 5（D10）专项端到端测试：
// 验证 Hub 层轮次追踪器彻底切换为「卡组消失后按 ID 集合成员判定」规则，所有场景均覆盖分批识别（先到 1 张、再到 2 张、最后到齐；4 卡 1->2->3->4）：
// 1. 收起再展开：轮次、胜率、推荐都不变，命中缓存；
// 2. 紧接着的新一轮有 2 张旧卡（4 卡为 3 张旧卡）：新卡出现时立刻判为新一轮，之后不会被拉回旧轮；
// 3. 第 4 轮只换了 1 张卡（先到旧卡、后到新卡）：轮次正确 +1；
// 4. 卡组可见时重随 1 张：轮次不变，只有被重随的槽变化；
// 5. 暂时出现 unknown 后恢复（含全 unknown 及重试用完场景）；
// 6. 3 卡与 4 卡分别覆盖，以及 4 卡 -> 3 卡全旧卡切换；
// 7. 离局与换局后进入新的一局（清空追踪器，首轮按 clamp(evRound, 1, 4) 起步）；
// 8. 引擎 evRound 漂移偏大或倒退时，轮次只由 Hub 自己 +1，不跳号、不倒退，超 1..4 退 All 置 Round=0。

func newR327Rework5TestHero() *mayhemInGameHeroData {
	return &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.25",
		ChampionWinRate: 0.500,
		AugmentNames: map[int64]string{
			1101: "旧卡甲", 1102: "旧卡乙", 1103: "旧卡丙", 1104: "旧卡丁",
			1203: "重随丙", 1204: "重随丁",
			2001: "二轮新丙", 2004: "二轮新丁",
			3001: "三轮新丙", 3004: "三轮新丁",
			4001: "四轮新丙", 4004: "四轮新丁",
			5001: "五轮新丙",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.555, PickRate: 0.08, StageRank: 3, StageTotal: 100, Games: 2000},
				1102: {Tier: "A", WinRate: 0.520, PickRate: 0.06, StageRank: 18, StageTotal: 100, Games: 1600},
				1103: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 45, StageTotal: 100, Games: 1300},
				1104: {Tier: "B", WinRate: 0.482, PickRate: 0.04, StageRank: 55, StageTotal: 100, Games: 1200},
				1203: {Tier: "OP", WinRate: 0.585, PickRate: 0.10, StageRank: 1, StageTotal: 100, Games: 2600},
				1204: {Tier: "OP", WinRate: 0.588, PickRate: 0.10, StageRank: 1, StageTotal: 100, Games: 2500},
			},
			2: {
				1101: {Tier: "B", WinRate: 0.475, PickRate: 0.04, StageRank: 65, StageTotal: 100, Games: 1500},
				1102: {Tier: "B", WinRate: 0.480, PickRate: 0.05, StageRank: 60, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.470, PickRate: 0.04, StageRank: 70, StageTotal: 100, Games: 1400},
				1203: {Tier: "B", WinRate: 0.478, PickRate: 0.04, StageRank: 62, StageTotal: 100, Games: 1400},
				2001: {Tier: "OP", WinRate: 0.592, PickRate: 0.11, StageRank: 1, StageTotal: 100, Games: 2700},
				2004: {Tier: "OP", WinRate: 0.596, PickRate: 0.11, StageRank: 1, StageTotal: 100, Games: 2800},
			},
			3: {
				1101: {Tier: "A", WinRate: 0.530, PickRate: 0.07, StageRank: 12, StageTotal: 100, Games: 1800},
				1102: {Tier: "B", WinRate: 0.495, PickRate: 0.05, StageRank: 40, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.485, PickRate: 0.04, StageRank: 52, StageTotal: 100, Games: 1400},
				3001: {Tier: "S", WinRate: 0.568, PickRate: 0.09, StageRank: 2, StageTotal: 100, Games: 2200},
				3004: {Tier: "S", WinRate: 0.571, PickRate: 0.09, StageRank: 2, StageTotal: 100, Games: 2300},
			},
			4: {
				1101: {Tier: "B", WinRate: 0.481, PickRate: 0.04, StageRank: 58, StageTotal: 100, Games: 1600},
				1102: {Tier: "B", WinRate: 0.476, PickRate: 0.04, StageRank: 64, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.472, PickRate: 0.04, StageRank: 68, StageTotal: 100, Games: 1400},
				4001: {Tier: "OP", WinRate: 0.608, PickRate: 0.12, StageRank: 1, StageTotal: 100, Games: 2900},
				4004: {Tier: "OP", WinRate: 0.614, PickRate: 0.12, StageRank: 1, StageTotal: 100, Games: 3000},
			},
		},
		All: map[int64]mayhemInGameAugmentStat{
			1101: {Tier: "A", WinRate: 0.512, PickRate: 0.06, StageRank: 22, StageTotal: 138, Games: 7000},
			1102: {Tier: "B", WinRate: 0.498, PickRate: 0.05, StageRank: 40, StageTotal: 138, Games: 6000},
			5001: {Tier: "OP", WinRate: 0.601, PickRate: 0.11, StageRank: 1, StageTotal: 138, Games: 8000},
		},
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "核心测试流",
				CoreItems: []int{3089, 3157},
				Augments:  []MayhemAugmentRef{{ID: 1101, Name: "旧卡甲", Core: true}, {ID: 4001, Name: "四轮新丙", Core: true}},
			},
		},
	}
}

func assertNoCardRecommended(t *testing.T, label string, cards []MayhemOverlayInGameCard) {
	t.Helper()
	for _, c := range cards {
		if c.Recommended {
			t.Fatalf("%s: D9 incomplete slots must suppress recommended badge, got %+v", label, cards)
		}
	}
}

func newR327Rework5HubHarness(t *testing.T, hero *mayhemInGameHeroData) (
	*app,
	*mayhemOverlayHub,
	*mayhemOverlaySubscriber,
	*atomic.Int32,
	func(gameHash string, round int, cardCount int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage,
	func(gameHash string),
) {
	t.Helper()
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	var heroLoads atomic.Int32
	hub.mu.Lock()
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) {
		heroLoads.Add(1)
		return hero, nil
	}
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	t.Cleanup(func() { hub.unsubscribe(sub) })

	var seq int64
	push := func(gameHash string, round int, cardCount int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		seq++
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  gameHash,
			ChampionID:  hero.ChampionID,
			Patch:       hero.Patch,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Seq:       seq,
				Visible:   true,
				Trigger:   trigger,
				Round:     round,
				Rarity:    MayhemRarityGold,
				CardCount: cardCount,
				GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
				Slots:     slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatalf("expected in-game message for seq=%d", seq)
		}
		return msg
	}
	disappear := func(gameHash string) {
		t.Helper()
		seq++
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  gameHash,
			ChampionID:  hero.ChampionID,
			Patch:       hero.Patch,
			OverlayEmit: true,
			State: MayhemRecognizerStateEvent{
				Type:    MayhemMsgState,
				Seq:     seq,
				Visible: false,
				Trigger: MayhemTriggerDisappear,
			},
		})
		_ = sub.drain()
	}
	return a, hub, sub, &heroLoads, push, disappear
}

func TestR327T29Rework5D10BatchScenarios3Card(t *testing.T) {
	hero := newR327Rework5TestHero()

	// 场景 1：3 卡分批识别 -> 收起 -> 分批再展开（先 1 张 -> 再 2 张 -> 全到齐），轮次、胜率、推荐不变且命中缓存。
	t.Run("CollapseAndExpandBatchHitsCache", func(t *testing.T) {
		_, hub, _, heroLoads, push, disappear := newR327Rework5HubHarness(t, hero)

		// 首轮分批：1 张 -> 2 张 -> 3 张到齐。
		m1 := push("d10-3c-expand", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if m1.Round != 1 || m1.Cards[0].WinRate == nil || *m1.Cards[0].WinRate != 0.555 {
			t.Fatalf("batch 1 unexpected: %+v", m1)
		}
		assertNoCardRecommended(t, "round1-batch1", m1.Cards)

		m2 := push("d10-3c-expand", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if m2.Round != 1 || *m2.Cards[1].WinRate != 0.520 {
			t.Fatalf("batch 2 unexpected: %+v", m2)
		}
		assertNoCardRecommended(t, "round1-batch2", m2.Cards)

		m3 := push("d10-3c-expand", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if m3.Round != 1 || !m3.Cards[0].Recommended || *m3.Cards[0].WinRate != 0.555 {
			t.Fatalf("batch 3 full unexpected: %+v", m3)
		}

		hub.mu.Lock()
		memoBefore := len(hub.inGameMemoCache)
		hub.mu.Unlock()
		loadsBefore := heroLoads.Load()

		// 引擎报消失（收起），随后分批再展开（故意制造引擎 evRound 漂移到 2）：先 1 张 -> 再 2 张 -> 全到齐。
		disappear("d10-3c-expand")
		e1 := push("d10-3c-expand", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if e1.Round != 1 || !reflect.DeepEqual(e1.Cards, m1.Cards) {
			t.Fatalf("expand batch 1 drifted: got round=%d cards=%+v want=%+v", e1.Round, e1.Cards, m1.Cards)
		}
		hub.mu.Lock()
		softAfterE1 := hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if !softAfterE1 {
			t.Fatal("expand batch 1 (partial) must keep softHidden=true until all slots confirm")
		}

		e2 := push("d10-3c-expand", 2, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if e2.Round != 1 || !reflect.DeepEqual(e2.Cards, m2.Cards) {
			t.Fatalf("expand batch 2 drifted: got round=%d cards=%+v want=%+v", e2.Round, e2.Cards, m2.Cards)
		}

		e3 := push("d10-3c-expand", 2, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if e3.Round != 1 || !reflect.DeepEqual(e3.Cards, m3.Cards) {
			t.Fatalf("expand batch 3 drifted: got round=%d cards=%+v want=%+v", e3.Round, e3.Cards, m3.Cards)
		}
		hub.mu.Lock()
		memoAfter := len(hub.inGameMemoCache)
		softAfterE3 := hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if softAfterE3 {
			t.Fatal("expand full identical deck must clear softHidden=false")
		}
		if memoAfter != memoBefore || heroLoads.Load() != loadsBefore {
			t.Fatalf("expand must hit existing memo cache with zero reload: memo %d->%d loads %d->%d",
				memoBefore, memoAfter, loadsBefore, heroLoads.Load())
		}
	})

	// 场景 2：紧接着的新一轮有 2 张旧卡（分批先到 2 张旧卡，最后新卡到位立刻判为新一轮，后续不会被拉回旧轮）。
	t.Run("AdjacentNewRoundTwoOldCardsBatchAdvancesAndStays", func(t *testing.T) {
		_, hub, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		_ = push("d10-3c-adj", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		disappear("d10-3c-adj")

		// 第 2 轮分批识别（哪怕引擎卡在 evRound=1）：旧卡 1 先到 -> 旧卡 2 到（仍暂定第 1 轮且不亮推荐）-> 新卡 2001 到立刻判第 2 轮！
		b1 := push("d10-3c-adj", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if b1.Round != 1 {
			t.Fatalf("old card 1 tentative round=%d, want 1", b1.Round)
		}
		assertNoCardRecommended(t, "adj-batch1", b1.Cards)

		b2 := push("d10-3c-adj", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if b2.Round != 1 {
			t.Fatalf("old card 1+2 tentative round=%d, want 1", b2.Round)
		}
		assertNoCardRecommended(t, "adj-batch2", b2.Cards)
		hub.mu.Lock()
		stillPending := hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if !stillPending {
			t.Fatal("partial old cards must keep softHidden=true so arrival of new card advances round")
		}

		b3 := push("d10-3c-adj", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2001},
		})
		if b3.Round != 2 || !b3.Cards[2].Recommended || *b3.Cards[2].WinRate != 0.592 || *b3.Cards[1].WinRate != 0.475 {
			t.Fatalf("arrival of 2001 must advance to round 2 with Stages[2] stats, got %+v", b3)
		}

		// 之后哪怕收到 evRound 倒退或同轮补推，也绝不能被拉回第 1 轮。
		b4 := push("d10-3c-adj", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2001},
		})
		if b4.Round != 2 || !reflect.DeepEqual(b4.Cards, b3.Cards) {
			t.Fatalf("round 2 must never revert to round 1: got round=%d cards=%+v", b4.Round, b4.Cards)
		}
	})

	// 场景 3：第 4 轮只换了 1 张卡（先到旧卡，后到新卡），轮次正确从 3 -> 4。
	t.Run("Round4OnlyOneCardChangedOldCardsFirstBatch", func(t *testing.T) {
		_, _, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		// 本局从第 3 轮起步（模拟中局开启），完整到齐 [1101, 1102, 3001]。
		m3 := push("d10-3c-r4", 3, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3001},
		})
		if m3.Round != 3 || !m3.Cards[2].Recommended {
			t.Fatalf("round 3 setup mismatch: %+v", m3)
		}
		disappear("d10-3c-r4")

		// 第 4 轮分批：先到旧卡 1101 -> 再到旧卡 1102 -> 最后到新卡 4001（仅换 1 张）-> 正确 +1 到 4。
		r4b1 := push("d10-3c-r4", 3, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if r4b1.Round != 3 {
			t.Fatalf("r4 batch 1 tentative round=%d, want 3", r4b1.Round)
		}
		r4b2 := push("d10-3c-r4", 3, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if r4b2.Round != 3 {
			t.Fatalf("r4 batch 2 tentative round=%d, want 3", r4b2.Round)
		}
		r4b3 := push("d10-3c-r4", 3, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 4001},
		})
		if r4b3.Round != 4 || !r4b3.Cards[2].Recommended || *r4b3.Cards[2].WinRate != 0.608 {
			t.Fatalf("r4 batch 3 must advance to round 4 (Stages[4] 4001 60.8%%), got %+v", r4b3)
		}
	})

	// 场景 4：卡组可见时重随 1 张（分批：清旧 loading -> 首次 unknown -> 恢复新卡），轮次不变、仅被重随槽变化。
	t.Run("VisibleSingleSlotRerollBatchKeepsRoundAndUpdatesOnlySlot", func(t *testing.T) {
		_, _, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		mInit := push("d10-3c-reroll", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mInit.Round != 1 || !mInit.Cards[0].Recommended {
			t.Fatalf("init round 1 mismatch: %+v", mInit)
		}

		// 槽 2 重随清旧（loading），引擎顺带误报 evRound=2 -> 轮次不变 1，槽 0/1 指标不变，整组按 D9 不亮推荐。
		mLoad := push("d10-3c-reroll", 2, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mLoad.Round != 1 || *mLoad.Cards[0].WinRate != 0.555 || *mLoad.Cards[1].WinRate != 0.520 || mLoad.Cards[2].Status != MayhemSlotStatusLoading {
			t.Fatalf("reroll loading mismatch: %+v", mLoad)
		}
		assertNoCardRecommended(t, "reroll-loading", mLoad.Cards)

		// 槽 2 首次识别失败变 unknown -> 轮次不变 1。
		mUnk := push("d10-3c-reroll", 2, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mUnk.Round != 1 || mUnk.Cards[2].Status != MayhemSlotStatusUnknown {
			t.Fatalf("reroll unknown mismatch: %+v", mUnk)
		}
		assertNoCardRecommended(t, "reroll-unknown", mUnk.Cards)

		// 250ms 重试通过 update 补齐新卡 1203 -> 轮次不变 1，仅槽 2 变化并切到槽 2 推荐，槽 0/1 胜率不变。
		mDone := push("d10-3c-reroll", 2, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if mDone.Round != 1 || *mDone.Cards[0].WinRate != 0.555 || *mDone.Cards[1].WinRate != 0.520 ||
			mDone.Cards[2].AugmentID != 1203 || *mDone.Cards[2].WinRate != 0.585 || !mDone.Cards[2].Recommended {
			t.Fatalf("reroll completed mismatch: %+v", mDone)
		}

		// 重随完成后收起再展开 [1101, 1102, 1203]，因为 tracker 已同步更新槽 2，展开命中同轮 Round=1！
		disappear("d10-3c-reroll")
		mExpand := push("d10-3c-reroll", 3, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if mExpand.Round != 1 || !reflect.DeepEqual(mExpand.Cards, mDone.Cards) {
			t.Fatalf("expand after reroll must stay round 1 identically: got round=%d cards=%+v", mExpand.Round, mExpand.Cards)
		}
	})

	// 场景 5：暂时出现 unknown 后恢复（覆盖可见态瞬态 unknown、消失后再展开全 unknown 分批恢复、unknown 重试用完时按已识别 ID 判定）。
	t.Run("TransientUnknownAndExhaustedUnknownBatch", func(t *testing.T) {
		_, hub, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		m1 := push("d10-3c-unk", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})

		// 5a. 可见态槽 1 暂时变 unknown -> 轮次不变 1、不亮推荐、deckIDs 不被截短；恢复后回到原样。
		mVisUnk := push("d10-3c-unk", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mVisUnk.Round != 1 {
			t.Fatalf("visible transient unknown round=%d, want 1", mVisUnk.Round)
		}
		assertNoCardRecommended(t, "visible-unknown", mVisUnk.Cards)
		mVisRec := push("d10-3c-unk", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mVisRec.Round != 1 || !reflect.DeepEqual(mVisRec.Cards, m1.Cards) {
			t.Fatalf("visible recovery from unknown drifted: %+v", mVisRec)
		}

		// 5b. 收起后展开：全 unknown -> 恢复 1 张 -> 恢复 2 张 -> 全部恢复确认同一轮 Round=1。
		disappear("d10-3c-unk")
		u0 := push("d10-3c-unk", 3, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusUnknown},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if u0.Round != 1 {
			t.Fatalf("all-unknown expand must stay tentative round 1, got %d", u0.Round)
		}
		u1 := push("d10-3c-unk", 3, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		u2 := push("d10-3c-unk", 3, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		u3 := push("d10-3c-unk", 3, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if u1.Round != 1 || u2.Round != 1 || u3.Round != 1 || !reflect.DeepEqual(u3.Cards, m1.Cards) {
			t.Fatalf("batch recovery from all-unknown failed: rounds=%d,%d,%d", u1.Round, u2.Round, u3.Round)
		}

		// 5c. 消失后新一轮中槽 2 永久 unknown（重试用完），但槽 1 识别出不在 deckIDs 的新卡 2001 -> 仅看已识别 ID 立刻判新一轮 Round=2。
		disappear("d10-3c-unk")
		mExh := push("d10-3c-unk", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mExh.Round != 2 || *mExh.Cards[1].WinRate != 0.592 {
			t.Fatalf("exhausted unknown with unseen ready ID 2001 must advance to round 2, got %+v", mExh)
		}
		assertNoCardRecommended(t, "exhausted-unknown", mExh.Cards)
		hub.mu.Lock()
		softCleared := !hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if !softCleared {
			t.Fatal("entering round 2 with partial unknown must enter visible round 2 state")
		}
	})

	// 场景 7 & 8：离局后进新的一局 + 引擎 evRound 漂移偏大与倒退时，轮次只由 Hub +1，不跳号不倒退，超 1..4 下发 Round=0。
	t.Run("LeaveGameNewMatchAndEvRoundDriftNoSkipNoRegress", func(t *testing.T) {
		a, hub, sub, _, push, disappear := newR327Rework5HubHarness(t, hero)

		// 首轮引擎未给 evRound (0) -> 限制到 1；分批识别期间引擎漂移到 4，轮次不变仍为 1。
		r1b1 := push("d10-drift-g1", 0, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		r1b2 := push("d10-drift-g1", 4, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		r1b3 := push("d10-drift-g1", 9, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if r1b1.Round != 1 || r1b2.Round != 1 || r1b3.Round != 1 {
			t.Fatalf("first round must clamp 0->1 and ignore drift during visible batches, got %d,%d,%d", r1b1.Round, r1b2.Round, r1b3.Round)
		}

		// 第 2 轮引擎严重偏大报 evRound=4 -> Hub 自己 +1 到 2，绝不跳号！
		disappear("d10-drift-g1")
		r2b1 := push("d10-drift-g1", 4, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		r2b2 := push("d10-drift-g1", 4, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		r2b3 := push("d10-drift-g1", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1102},
		})
		if r2b1.Round != 1 || r2b2.Round != 2 || r2b3.Round != 2 {
			t.Fatalf("drifted evRound=4/1 must advance strictly 1->2 without skip or regress, got %d,%d,%d", r2b1.Round, r2b2.Round, r2b3.Round)
		}

		// 推进到第 3、4、5 轮（即使引擎持续报 9 或 1），验证严格 +1 且第 5 轮退 All 下发 Round=0。
		disappear("d10-drift-g1")
		r3 := push("d10-drift-g1", 9, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3001},
		})
		disappear("d10-drift-g1")
		r4 := push("d10-drift-g1", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 4001},
		})
		disappear("d10-drift-g1")
		r5 := push("d10-drift-g1", 9, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 5001},
		})
		if r3.Round != 3 || r4.Round != 4 || r5.Round != 0 || r5.Cards[2].StageTotal != 138 {
			t.Fatalf("strict monotonic 3->4->5(All Round=0) failed: r3=%d r4=%d r5=%d total=%d",
				r3.Round, r4.Round, r5.Round, r5.Cards[2].StageTotal)
		}

		// 离局 destroy=true 清空追踪器；进入新的一局，引擎首轮异常给 evRound=7 -> clamp 到 4。
		a.HideMayhemInGameOverlay(true)
		_ = sub.drain()
		hub.mu.Lock()
		cleared := !hub.inGameCurrentRound.valid && len(hub.inGameCurrentRound.deckIDs) == 0 && len(hub.inGameMemoCache) == 0
		hub.mu.Unlock()
		if !cleared {
			t.Fatal("leaving game (destroy=true) must clear round tracker and memo cache")
		}
		g2b1 := push("d10-drift-g2", 7, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		g2b2 := push("d10-drift-g2", 7, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 4001},
		})
		if g2b1.Round != 4 || g2b2.Round != 4 || !g2b2.Cards[2].Recommended {
			t.Fatalf("new match after leave must clamp initial evRound=7 to 4, got b1=%d b2=%d", g2b1.Round, g2b2.Round)
		}

		// 不走 destroy 直接切换 GameIDHash（换局）也必须清空追踪器，新局首轮重新从 1 起步。
		g3 := push("d10-drift-g3", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if g3.Round != 1 || !g3.Cards[0].Recommended {
			t.Fatalf("match switch via GameIDHash must reset tracker to round 1, got %+v", g3)
		}
	})
}

func TestR327T29Rework5D10BatchScenarios4Card(t *testing.T) {
	hero := newR327Rework5TestHero()

	// 4 卡完整分批生命周期（先 1 张 -> 2 张 -> 3 张 -> 4 张到齐）：
	// 收起再展开命中缓存 -> 可见态重随 1 张 -> 紧邻新一轮含 3 张旧卡 -> 第 4 轮只换 1 张（先旧后新）-> 暂时 unknown 恢复 -> 4 卡切 3 卡全旧卡 -> 离局进新局。
	t.Run("Full4CardBatchLifecycleAndCardCountSwitch", func(t *testing.T) {
		a, hub, sub, heroLoads, push, disappear := newR327Rework5HubHarness(t, hero)

		// 第 1 轮 4 卡分批 1 -> 2 -> 3 -> 4 到齐。
		m1b1 := push("d10-4c-full", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		m1b2 := push("d10-4c-full", 1, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		m1b3 := push("d10-4c-full", 1, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		assertNoCardRecommended(t, "4c-r1-b3", m1b3.Cards)
		m1Full := push("d10-4c-full", 1, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
		})
		if m1b1.Round != 1 || m1b2.Round != 1 || m1b3.Round != 1 || m1Full.Round != 1 || !m1Full.Cards[0].Recommended {
			t.Fatalf("4c round 1 batch failed: rounds=%d,%d,%d,%d", m1b1.Round, m1b2.Round, m1b3.Round, m1Full.Round)
		}

		// 收起再分批展开 1 -> 2 -> 3 -> 4（引擎误报 evRound=3）：全程保持 Round=1 且命中缓存。
		hub.mu.Lock()
		memoBefore := len(hub.inGameMemoCache)
		hub.mu.Unlock()
		loadsBefore := heroLoads.Load()
		disappear("d10-4c-full")

		e1 := push("d10-4c-full", 3, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		e2 := push("d10-4c-full", 3, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		e3 := push("d10-4c-full", 3, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		e4 := push("d10-4c-full", 3, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
		})
		if e1.Round != 1 || e2.Round != 1 || e3.Round != 1 || e4.Round != 1 || !reflect.DeepEqual(e4.Cards, m1Full.Cards) {
			t.Fatalf("4c expand batch drifted: rounds=%d,%d,%d,%d", e1.Round, e2.Round, e3.Round, e4.Round)
		}
		hub.mu.Lock()
		memoAfter := len(hub.inGameMemoCache)
		hub.mu.Unlock()
		if memoAfter != memoBefore || heroLoads.Load() != loadsBefore {
			t.Fatalf("4c expand must hit memo cache: memo %d->%d loads %d->%d", memoBefore, memoAfter, loadsBefore, heroLoads.Load())
		}

		// 可见态重随槽 3：loading -> 1204，轮次保持 1，仅槽 3 变化并接管推荐。
		rrLoad := push("d10-4c-full", 3, 4, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		assertNoCardRecommended(t, "4c-reroll-load", rrLoad.Cards)
		rrDone := push("d10-4c-full", 3, 4, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
		})
		if rrLoad.Round != 1 || rrDone.Round != 1 || !rrDone.Cards[3].Recommended || *rrDone.Cards[3].WinRate != 0.588 || *rrDone.Cards[0].WinRate != 0.555 {
			t.Fatalf("4c visible reroll failed: %+v", rrDone)
		}

		// 暂时出现 unknown 后恢复（槽 1 变 unknown 再恢复）：轮次不变 1。
		mUnk := push("d10-4c-full", 1, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
		})
		assertNoCardRecommended(t, "4c-transient-unknown", mUnk.Cards)
		mRec := push("d10-4c-full", 1, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
		})
		if mUnk.Round != 1 || mRec.Round != 1 || !reflect.DeepEqual(mRec.Cards, rrDone.Cards) {
			t.Fatalf("4c transient unknown recovery failed: unk=%d rec=%d", mUnk.Round, mRec.Round)
		}

		// 选完消失 -> 紧邻第 2 轮含 3 张旧卡 + 1 张新卡 2004（分批先到 3 张旧卡，最后新卡到，引擎漂移报 evRound=4）：
		// 新卡到达立刻判为第 2 轮（不跳到 4 也不回拉到 1）。
		disappear("d10-4c-full")
		r2b1 := push("d10-4c-full", 4, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r2b2 := push("d10-4c-full", 4, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r2b3 := push("d10-4c-full", 4, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r2b4 := push("d10-4c-full", 4, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if r2b1.Round != 1 || r2b2.Round != 1 || r2b3.Round != 1 || r2b4.Round != 2 || !r2b4.Cards[3].Recommended || *r2b4.Cards[3].WinRate != 0.596 {
			t.Fatalf("4c adjacent round 2 batch failed: rounds=%d,%d,%d,%d cards=%+v", r2b1.Round, r2b2.Round, r2b3.Round, r2b4.Round, r2b4.Cards)
		}

		// 推进到第 3 轮 [1101, 1102, 1103, 3004]，再测第 4 轮只换 1 张（先到 3 张旧卡，最后到 4004）-> 轮次正确 +1 到 4。
		disappear("d10-4c-full")
		r3 := push("d10-4c-full", 3, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 3004},
		})
		if r3.Round != 3 {
			t.Fatalf("4c round 3 expected 3, got %d", r3.Round)
		}
		disappear("d10-4c-full")
		r4b1 := push("d10-4c-full", 2, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r4b2 := push("d10-4c-full", 2, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r4b3 := push("d10-4c-full", 2, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		})
		r4b4 := push("d10-4c-full", 2, 4, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 4004},
		})
		if r4b1.Round != 3 || r4b2.Round != 3 || r4b3.Round != 3 || r4b4.Round != 4 || !r4b4.Cards[3].Recommended || *r4b4.Cards[3].WinRate != 0.614 {
			t.Fatalf("4c round 4 1-card change batch failed: rounds=%d,%d,%d,%d cards=%+v", r4b1.Round, r4b2.Round, r4b3.Round, r4b4.Round, r4b4.Cards)
		}

		// 离局后进新局：4 卡第 1 轮选完消失 -> 下一轮变成 3 卡且 3 张全在旧 4 卡内，因卡数变更立刻判为第 2 轮！
		a.HideMayhemInGameOverlay(true)
		_ = sub.drain()
		_ = push("d10-4c-to-3c", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
		})
		disappear("d10-4c-to-3c")
		mSwitch3 := push("d10-4c-to-3c", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mSwitch3.Round != 2 {
			t.Fatalf("4-card -> 3-card switch after disappear must advance to round 2 even with subset IDs, got %d", mSwitch3.Round)
		}
	})
}

func TestR327T29Rework5D10EndToEndEngineToHubBatch(t *testing.T) {
	// 真实 MayhemRecognizerEngine -> app.HandleMayhemRecognizerInGameState -> mayhemOverlayHub -> SSE 端到端分批测试：
	// 利用共享碰撞图标 + 分槽 OCR 失败重试在引擎内真实产出「先 1 张 -> 再 2 张 -> 全到齐」分批事件流。
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(97001)
	iconMap := map[int64][]byte{
		1101: r327SynthIconVec(1101), // 唯一图标：首帧秒出
		1102: sharedIcon,             // 碰撞图标：走 OCR/标题缓存
		1103: sharedIcon,             // 碰撞图标：走 OCR/标题缓存
		1203: sharedIcon,             // 重随新卡：走 OCR
		2001: sharedIcon,             // 第 2 轮新卡：走 OCR
	}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "旧卡甲", Rarity: MayhemRarityGold, IconVec: iconMap[1101]},
		{ID: 1102, Name: "旧卡乙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1103, Name: "旧卡丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1203, Name: "重随丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 2001, Name: "二轮新丙", Rarity: MayhemRarityGold, IconVec: sharedIcon},
	}
	hero := newR327Rework5TestHero()

	var clockMu sync.Mutex
	curNow := t0
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	ocr := &r327ScriptedSlotOCR{available: true}
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = getNow
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "d10-e2e-batch-01",
		ChampionID: hero.ChampionID,
		Patch:      hero.Patch,
		Settings:   &settings,
	})

	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.inGameWarmNow = getNow
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found: true, Visible: true, Foreground: true, ScaleFactor: 1.0,
			ClientRect: MayhemWindowRect{W: 1920, H: 1080}, ClientRectDip: MayhemWindowRect{W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	step := func(view MayhemPixelView, ts time.Time) {
		setNow(ts)
		out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
		for _, ev := range out.StateEvents {
			a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
				GameIDHash:  "d10-e2e-batch-01",
				ChampionID:  hero.ChampionID,
				Patch:       hero.Patch,
				OverlayEmit: true,
				Settings:    settings,
				State:       ev,
			})
		}
	}

	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRarityGold, false, true)
	r1View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, iconMap, nil)

	// 1. 第 1 轮真实分批识别：槽 0 唯一图标秒出 -> 槽 1 首次失败 250ms 后 Raw 重试出 -> 槽 2 首帧 Raw 失败、第 1 次重试 Binarized 失败、第 2 次重试 Raw 出。
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "旧卡甲", 1: "旧卡乙", 2: "旧卡丙"})
	ocr.setFailCount(1, 1)
	ocr.setFailCount(2, 1)
	ocr.mu.Lock()
	ocr.binTexts = nil
	ocr.binFailCounts = map[int]int{2: 1}
	ocr.mu.Unlock()
	step(r1View, t0)
	step(r1View, t0.Add(80*time.Millisecond))
	m1b1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1b1.Round != 1 || m1b1.Cards[0].AugmentID != 1101 || m1b1.Cards[1].Status != MayhemSlotStatusUnknown || m1b1.Cards[2].Status != MayhemSlotStatusUnknown {
		t.Fatalf("e2e batch 1 expected only slot 0 ready, got ok=%v msg=%+v", ok, m1b1)
	}
	assertNoCardRecommended(t, "e2e-r1-b1", m1b1.Cards)

	step(r1View, t0.Add(360*time.Millisecond))
	m1b2, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1b2.Round != 1 || m1b2.Cards[1].AugmentID != 1102 || m1b2.Cards[2].Status != MayhemSlotStatusUnknown {
		t.Fatalf("e2e batch 2 expected slots 0+1 ready, got ok=%v msg=%+v", ok, m1b2)
	}
	assertNoCardRecommended(t, "e2e-r1-b2", m1b2.Cards)

	step(r1View, t0.Add(640*time.Millisecond))
	m1Full, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1Full.Round != 1 || m1Full.Cards[2].AugmentID != 1103 || !m1Full.Cards[0].Recommended {
		t.Fatalf("e2e batch 3 expected full round 1 recommending slot 0, got ok=%v msg=%+v", ok, m1Full)
	}
	ocr.mu.Lock()
	ocr.binTexts = nil
	ocr.binFailCounts = nil
	ocr.mu.Unlock()

	// 2. 收起再展开同卡组：轮次不变、逐字段一致且命中缓存。
	step(emptyView, t0.Add(900*time.Millisecond))
	step(emptyView, t0.Add(980*time.Millisecond))
	_ = sub.drain()
	step(r1View, t0.Add(1200*time.Millisecond))
	step(r1View, t0.Add(1280*time.Millisecond))
	mExpand, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mExpand.Round != 1 || !reflect.DeepEqual(mExpand.Cards, m1Full.Cards) {
		t.Fatalf("e2e collapse+expand drifted: ok=%v round=%d cards=%+v", ok, mExpand.Round, mExpand.Cards)
	}

	// 3. 卡组可见时单槽重随槽 2（1103 -> 1203）：轮次不变 1，仅槽 2 变化并接管推荐。
	smokeView := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 91099}, iconMap, nil)
	rerollView := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1203}, iconMap, nil)
	step(smokeView, t0.Add(1400*time.Millisecond))
	mRRLoad, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mRRLoad.Round != 1 || mRRLoad.Cards[2].Status != MayhemSlotStatusLoading {
		t.Fatalf("e2e reroll loading mismatch: ok=%v msg=%+v", ok, mRRLoad)
	}
	assertNoCardRecommended(t, "e2e-reroll-load", mRRLoad.Cards)

	ocr.setLayoutAndTexts(lay3, map[int]string{0: "旧卡甲", 1: "旧卡乙", 2: "重随丙"})
	step(rerollView, t0.Add(1480*time.Millisecond))
	step(rerollView, t0.Add(1560*time.Millisecond))
	step(rerollView, t0.Add(1640*time.Millisecond))
	mRRDone, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mRRDone.Round != 1 || mRRDone.Cards[2].AugmentID != 1203 || !mRRDone.Cards[2].Recommended || *mRRDone.Cards[0].WinRate != 0.555 {
		t.Fatalf("e2e reroll completion mismatch: ok=%v msg=%+v", ok, mRRDone)
	}

	// 4. 选完消失 -> 紧邻第 2 轮含 2 张旧卡（1101/1102 走缓存/图标先到，新卡 2001 首次 OCR 失败后 250ms 才到）：
	// 即便引擎仍报 Round=1（因 2/3 重合），Hub 按 D10 规则 2 在新卡 2001 到位时立刻判为第 2 轮查 Stages[2]，且之后绝不回拉第 1 轮！
	step(emptyView, t0.Add(1800*time.Millisecond))
	step(emptyView, t0.Add(1880*time.Millisecond))
	_ = sub.drain()

	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 2001}, iconMap, nil)
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "旧卡甲", 1: "旧卡乙", 2: "二轮新丙"})
	ocr.setFailCount(2, 1) // 故意让新卡 2001 晚 250ms 到位，确保 2 张旧卡先到！
	step(r2View, t0.Add(2100*time.Millisecond))
	step(r2View, t0.Add(2180*time.Millisecond))
	mR2Partial, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mR2Partial.Round != 1 || mR2Partial.Cards[0].AugmentID != 1101 || mR2Partial.Cards[1].AugmentID != 1102 || mR2Partial.Cards[2].Status != MayhemSlotStatusUnknown {
		t.Fatalf("e2e round 2 batch 1 (2 old cards + unknown) mismatch: ok=%v msg=%+v", ok, mR2Partial)
	}
	assertNoCardRecommended(t, "e2e-r2-partial", mR2Partial.Cards)

	// 250ms 后新卡 2001 到位 -> 立刻判为第 2 轮查 Stages[2] 并点亮 2001 推荐（59.2%）。
	step(r2View, t0.Add(2460*time.Millisecond))
	mR2Full, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mR2Full.Round != 2 || mR2Full.Cards[2].AugmentID != 2001 || !mR2Full.Cards[2].Recommended || *mR2Full.Cards[2].WinRate != 0.592 {
		t.Fatalf("e2e round 2 batch 2 (2001 arrives) must advance to round 2 Stages[2], got ok=%v msg=%+v", ok, mR2Full)
	}

	// 5. 离局清空追踪器。
	a.HideMayhemInGameOverlay(true)
	hub.mu.Lock()
	trackerCleared := !hub.inGameCurrentRound.valid
	hub.mu.Unlock()
	if !trackerCleared {
		t.Fatal("e2e leave game must clear round tracker")
	}
}
