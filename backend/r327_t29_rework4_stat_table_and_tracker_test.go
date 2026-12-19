package main

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// R327 T29 返工 4 专项回归测试：
// 1. 严重 #1：selectMayhemInGameStatTable 仅取决于英雄与轮次（分批识别、单卡重随未变卡胜率与样本不足标记完全不变，
//    退回 All 时下发 Round=0 与 UI「第 N 轮胜率 / 本轮胜率」标注保持一致）；
// 2. 严重 #2：softHidden 下 evRound > cur.round 仅子集/超集关系才拉回旧轮（覆盖紧邻新一轮 2 张旧卡、第 4 轮只换 1 卡、
//    收起再展开、暂时出现 unknown 不截短 deckIDs 四个独立用例）；
// 3. 一般 #3：MayhemTriggerUpdate 仅在 len(curSortedIDs) < minOverlap 时沿用当前轮、首帧全 loading 不清 softHidden、
//    L1105 使用 max(evRound, cur.round) 兜底防止轮次倒退；
// 4. 建议 #4：normalizeMayhemSlotIDs 校验 len(cards)==cardCount 与无重复 ID、ID<1000 降级为 Status=unknown、
//    StylesReady=false 不再计算 FallbackStyles、挂起单槽真重随恢复去掉 Status!=ready 限制修复灰区误识。

func newR327Rework4HubHarness(t *testing.T, hero *mayhemInGameHeroData) (
	*app,
	*mayhemOverlayHub,
	*mayhemOverlaySubscriber,
	func(gameHash string, round int, rarity string, cardCount int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage,
) {
	t.Helper()
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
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

	push := func(gameHash string, round int, rarity string, cardCount int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  gameHash,
			ChampionID:  hero.ChampionID,
			Patch:       hero.Patch,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Visible:   true,
				Trigger:   trigger,
				Round:     round,
				Rarity:    rarity,
				CardCount: cardCount,
				GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
				Slots:     slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game overlay message")
		}
		return msg
	}
	return a, hub, sub, push
}

func TestR327T29Rework4StatTableFixedByHeroAndRound(t *testing.T) {
	// 英雄 61：
	// - Stages[1] 非空，包含 3055(48.5%/1271)、1028(47.0%/900)、1099(样本不足 320<500)，故意缺失 1056；
	// - Stages[3] 为空（测试整组退回 All 且下发 Round=0 与 UI 标注一致）；
	// - Stages[4] 非空（测试下一轮恢复分轮表与 Round=4）；
	// - All 包含全部 4 张卡且数值与 Stages[1] 明显不同（尤其是 1099 在 All 达到 3000 场 55.0%，用于验证绝不跳变样本不足标记）。
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			3055: "终极循环往复",
			1028: "侵蚀",
			1099: "冷门小样本卡",
			1056: "缺分轮统计卡",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				3055: {Tier: "B", WinRate: 0.485, PickRate: 0.06, StageRank: 43, StageTotal: 111, Games: 1271},
				1028: {Tier: "B", WinRate: 0.470, PickRate: 0.05, StageRank: 60, StageTotal: 111, Games: 900},
				1099: {Tier: "C", WinRate: 0.610, PickRate: 0.01, StageRank: 99, StageTotal: 111, Games: 320},
			},
			4: {
				3055: {Tier: "S", WinRate: 0.562, PickRate: 0.09, StageRank: 3, StageTotal: 95, Games: 1800},
				1028: {Tier: "A", WinRate: 0.518, PickRate: 0.06, StageRank: 20, StageTotal: 95, Games: 1400},
				1056: {Tier: "A", WinRate: 0.525, PickRate: 0.05, StageRank: 15, StageTotal: 95, Games: 1100},
			},
		},
		All: map[int64]mayhemInGameAugmentStat{
			3055: {Tier: "S", WinRate: 0.530, PickRate: 0.08, StageRank: 5, StageTotal: 138, Games: 11000},
			1028: {Tier: "B", WinRate: 0.476, PickRate: 0.04, StageRank: 55, StageTotal: 138, Games: 1953},
			1099: {Tier: "OP", WinRate: 0.550, PickRate: 0.07, StageRank: 2, StageTotal: 138, Games: 3000},
			1056: {Tier: "A", WinRate: 0.501, PickRate: 0.05, StageRank: 25, StageTotal: 138, Games: 2520},
		},
		Styles: []MayhemStyle{},
	}

	t.Run("BatchRecognitionUnchangedCardsMetricsAndLowSampleInvariant", func(t *testing.T) {
		_, _, _, push := newR327Rework4HubHarness(t, hero)

		// 第 1 批：仅槽 0 (3055) ready。
		m1 := push("rework4-batch-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if m1.Round != 1 || m1.Cards[0].WinRate == nil || *m1.Cards[0].WinRate != 0.485 || m1.Cards[0].StageTotal != 111 || m1.Cards[0].Games != 1271 {
			t.Fatalf("batch 1 slot 0 mismatch: %+v", m1)
		}

		// 第 2 批：槽 1 (1099，在 Stages[1] 样本不足 320<500) 识别完成。
		m2 := push("rework4-batch-01", 1, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1099},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if m2.Round != 1 {
			t.Fatalf("batch 2 round=%d, want 1", m2.Round)
		}
		if !reflect.DeepEqual(m2.Cards[0], m1.Cards[0]) {
			t.Fatalf("batch 2 unchanged slot 0 drifted:\ngot:  %+v\nwant: %+v", m2.Cards[0], m1.Cards[0])
		}
		if m2.Cards[1].WinRate == nil || *m2.Cards[1].WinRate != 0.610 || m2.Cards[1].Games != 320 || m2.Cards[1].StageTotal != 111 {
			t.Fatalf("D16: batch 2 slot 1 (1099) must emit Stages[1] raw winRate 0.610 / games=320 (not All), got %+v", m2.Cards[1])
		}

		// 第 3 批：槽 2 (1056，缺失于 Stages[1] 但存在于 All) 识别完成。
		// R330 A4 变更：槽 0 (3055) 与槽 1 (1099) 照常显示 Stages[1] 原始胜率；缺失于 Stages[1] 的槽 2 回退 All 仅用于展示（不伪造本轮排名，标记 statSource="all"）；
		// 仍按 R328 D20（D9 口径），回退卡不参与 ★推荐竞选，整组不出 ★推荐。
		m3 := push("rework4-batch-01", 1, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1099},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1056},
		})
		if m3.Round != 1 {
			t.Fatalf("batch 3 round=%d, want 1", m3.Round)
		}
		if m3.Cards[0].WinRate == nil || *m3.Cards[0].WinRate != 0.485 || m3.Cards[0].Games != 1271 || m3.Cards[0].StageTotal != 111 || m3.Cards[0].Recommended {
			t.Fatalf("batch 3 slot 0 must keep exact Stages[1] metrics without recommend under D20: %+v", m3.Cards[0])
		}
		if m3.Cards[1].WinRate == nil || *m3.Cards[1].WinRate != 0.610 || m3.Cards[1].Games != 320 || m3.Cards[1].StageTotal != 111 || m3.Cards[1].Recommended {
			t.Fatalf("D20: batch 3 slot 1 (1099) must keep Stages[1] raw metrics and suppress ★ recommend when slot 2 has no stat: %+v", m3.Cards[1])
		}
		if m3.Cards[2].WinRate == nil || *m3.Cards[2].WinRate != 0.501 || m3.Cards[2].Games != 2520 || m3.Cards[2].StageRank != 0 || m3.Cards[2].StageTotal != 0 || m3.Cards[2].StatSource != "all" || m3.Cards[2].Recommended {
			t.Fatalf("R330 A4: batch 3 missing card 1056 must fall back to All for display only without stage rank or recommend, got %+v", m3.Cards[2])
		}
	})

	t.Run("SingleCardRerollUnchangedCardsMetricsAndLowSampleInvariant", func(t *testing.T) {
		_, _, _, push := newR327Rework4HubHarness(t, hero)

		// 初始三卡全在 Stages[1]：[3055(48.5%), 1099(样本不足 320), 1028(47.0%)]。
		mInit := push("rework4-reroll-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1099},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
		})
		if mInit.Round != 1 || mInit.Cards[0].WinRate == nil || *mInit.Cards[0].WinRate != 0.485 || mInit.Cards[0].Recommended {
			t.Fatalf("initial round 1 mismatch: %+v", mInit)
		}
		if mInit.Cards[1].WinRate == nil || *mInit.Cards[1].WinRate != 0.610 || mInit.Cards[1].Games != 320 || !mInit.Cards[1].Recommended {
			t.Fatalf("D16: initial slot 1 (1099) must emit Stages[1] raw winRate and win shrunk recommendation: %+v", mInit.Cards[1])
		}

		// 单卡重随槽 2：先进入 loading，再落稳成缺失于 Stages[1] 的 1056。
		mLoading := push("rework4-reroll-01", 1, MayhemRarityGold, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1099},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mLoading.Round != 1 || mLoading.Cards[0].WinRate == nil || *mLoading.Cards[0].WinRate != 0.485 || mLoading.Cards[0].StageTotal != 111 {
			t.Fatalf("reroll loading slot 0 drifted: %+v", mLoading)
		}
		if mLoading.Cards[1].WinRate == nil || *mLoading.Cards[1].WinRate != 0.610 || mLoading.Cards[1].Games != 320 || mLoading.Cards[1].StageTotal != 111 || mLoading.Cards[1].Recommended {
			t.Fatalf("reroll loading slot 1 drifted or failed D9 suppression: %+v", mLoading.Cards[1])
		}

		mAfter := push("rework4-reroll-01", 1, MayhemRarityGold, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1099},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1056},
		})
		if mAfter.Round != 1 {
			t.Fatalf("reroll after round=%d, want 1", mAfter.Round)
		}
		// 未重随的槽 0 (3055) 与槽 1 (1099) 的所有胜率/排名/场次指标必须与重随前逐字段一致；
		// 按 R328 D20（D9 口径），重随后的槽 2 (1056) 在 Stages[1] 缺失统计，整组取消 ★推荐。
		if !reflect.DeepEqual(mAfter.Cards[0], mInit.Cards[0]) {
			t.Fatalf("unchanged slot 0 mutated after single-card reroll:\ngot:  %+v\nwant: %+v", mAfter.Cards[0], mInit.Cards[0])
		}
		wantSlot1 := mInit.Cards[1]
		wantSlot1.Recommended = false
		if !reflect.DeepEqual(mAfter.Cards[1], wantSlot1) {
			t.Fatalf("D20: unchanged slot 1 metrics must stay identical with Recommended=false when slot 2 lacks stat:\ngot:  %+v\nwant: %+v", mAfter.Cards[1], wantSlot1)
		}
		// R330 A4 变更：重随后的槽 2 (1056) 在 Stages[1] 缺失，回退 All 仅用于展示（不伪造本轮排名，标记 statSource="all"），不参与推荐竞选。
		if mAfter.Cards[2].WinRate == nil || *mAfter.Cards[2].WinRate != 0.501 || mAfter.Cards[2].Games != 2520 || mAfter.Cards[2].StageRank != 0 || mAfter.Cards[2].StageTotal != 0 || mAfter.Cards[2].StatSource != "all" || mAfter.Cards[2].Recommended {
			t.Fatalf("R330 A4: rerolled missing card 1056 must fall back to All for display only without stage rank or recommend, got %+v", mAfter.Cards[2])
		}
	})

	t.Run("EmptyStageFallsBackToAllAndClearsDisplayRoundToMatchUILabel", func(t *testing.T) {
		a, hub, sub, push := newR327Rework4HubHarness(t, hero)

		// 第 1 轮 Stages[1] 非空：下发 Round=1（前端显示「第 1 轮胜率」）。
		m1 := push("rework4-ui-label-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1099},
		})
		if m1.Round != 1 || m1.Cards[0].StageTotal != 111 {
			t.Fatalf("round 1 with non-empty Stages[1] must emit Round=1 & stageTotal=111, got %+v", m1)
		}

		// 第 2 轮（即便引擎漂移报 evRound=3，按 D10 规则 3 Hub 自己 +1 到 round=2）Stages[2] 为空：
		// 整组回退查 All（stageTotal=138），且下发 msg.Round=0 使前端显示「总胜率」「总排名」，
		// 同时内部追踪器仍保留真实轮次 round=2。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		m2 := push("rework4-ui-label-01", 3, MayhemRaritySilver, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1056},
		})
		if m2.Round != 0 {
			t.Fatalf("fallback to All table must emit msg.Round=0 so UI renders 总胜率/总排名, got round=%d", m2.Round)
		}
		if m2.Cards[0].StageTotal != 138 || m2.Cards[2].StageTotal != 138 || *m2.Cards[0].WinRate != 0.530 {
			t.Fatalf("expected All table stats on empty Stages[2], got %+v", m2.Cards)
		}
		hub.mu.Lock()
		trackedRound := hub.inGameCurrentRound.round
		hub.mu.Unlock()
		if trackedRound != 2 {
			t.Fatalf("internal round tracker must retain real round=2 (D10 +1) despite displayRound=0, got %d", trackedRound)
		}

		// 切回缓存命中路径（同卡组展开）：从缓存读出的结果也必须继续下发 msg.Round=0。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		m2Cached := push("rework4-ui-label-01", 3, MayhemRaritySilver, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1056},
		})
		if m2Cached.Round != 0 || !reflect.DeepEqual(m2Cached.Cards, m2.Cards) {
			t.Fatalf("cached All-fallback frame must still emit Round=0 with identical cards, got round=%d cards=%+v", m2Cached.Round, m2Cached.Cards)
		}

		// 第 3 轮（换出新卡 1099，Stages[3] 仍为空 -> Hub +1 到 round=3，继续退回 All 下发 Round=0）。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		m3 := push("rework4-ui-label-01", 3, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1099},
		})
		if m3.Round != 0 || m3.Cards[0].StageTotal != 138 {
			t.Fatalf("round 3 with empty Stages[3] must fall back to All and emit Round=0, got %+v", m3)
		}

		// 第 4 轮（换出不在第 3 轮的 1056，Stages[4] 非空）：恢复查 Stages[4] 并下发 msg.Round=4（前端显示「第 4 轮胜率」）。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		m4 := push("rework4-ui-label-01", 4, MayhemRarityPrismatic, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1056},
		})
		if m4.Round != 4 || m4.Cards[0].StageTotal != 95 || *m4.Cards[0].WinRate != 0.562 {
			t.Fatalf("round 4 with non-empty Stages[4] must emit Round=4 & Stage4 stats, got %+v", m4)
		}

		// 第 5 轮（effectiveRound=5 不在 1..4 内）：退回 All 且 displayRound 强制置 0，内部追踪器保留 round=5。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		m5 := push("rework4-ui-label-01", 5, MayhemRarityPrismatic, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1028},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1099},
		})
		if m5.Round != 0 || m5.Cards[0].StageTotal != 138 {
			t.Fatalf("round 5 out of 1..4 must fall back to All and emit Round=0, got %+v", m5)
		}
		hub.mu.Lock()
		trackedRound5 := hub.inGameCurrentRound.round
		hub.mu.Unlock()
		if trackedRound5 != 5 {
			t.Fatalf("internal round tracker must retain round=5 while displayRound=0, got %d", trackedRound5)
		}
	})
}

func TestR327T29Rework4SoftHiddenAndDeckTrackerFourScenarios(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1101: "旧一", 1102: "旧二", 1103: "旧三", 1104: "旧四",
			2001: "二轮新", 4001: "四轮新三卡", 4004: "四轮新四卡",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.560, StageRank: 2, StageTotal: 100, Games: 2000},
				1102: {Tier: "A", WinRate: 0.520, StageRank: 15, StageTotal: 100, Games: 1600},
				1103: {Tier: "B", WinRate: 0.490, StageRank: 45, StageTotal: 100, Games: 1400},
				1104: {Tier: "B", WinRate: 0.485, StageRank: 50, StageTotal: 100, Games: 1200},
			},
			2: {
				1101: {Tier: "B", WinRate: 0.475, StageRank: 65, StageTotal: 100, Games: 1500},
				1102: {Tier: "B", WinRate: 0.480, StageRank: 60, StageTotal: 100, Games: 1500},
				2001: {Tier: "OP", WinRate: 0.592, StageRank: 1, StageTotal: 100, Games: 2400},
			},
			3: {
				1101: {Tier: "A", WinRate: 0.530, StageRank: 12, StageTotal: 100, Games: 1800},
				1102: {Tier: "B", WinRate: 0.495, StageRank: 40, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.480, StageRank: 55, StageTotal: 100, Games: 1300},
				1104: {Tier: "B", WinRate: 0.470, StageRank: 70, StageTotal: 100, Games: 1100},
			},
			4: {
				1101: {Tier: "B", WinRate: 0.482, StageRank: 58, StageTotal: 100, Games: 1600},
				1102: {Tier: "B", WinRate: 0.478, StageRank: 62, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.475, StageRank: 66, StageTotal: 100, Games: 1400},
				4001: {Tier: "OP", WinRate: 0.605, StageRank: 1, StageTotal: 100, Games: 2500},
				4004: {Tier: "OP", WinRate: 0.612, StageRank: 1, StageTotal: 100, Games: 2600},
			},
		},
		Styles: []MayhemStyle{},
	}

	// 场景 1：紧挨着的新一轮里有 2 张旧卡（第 1 轮 -> 软隐藏 -> 同稀有度第 2 轮含 2 张旧卡 + 1 张新卡）。
	t.Run("AdjacentNewRoundWithTwoOldCardsAdvances", func(t *testing.T) {
		a, _, sub, push := newR327Rework4HubHarness(t, hero)

		m1 := push("rework4-adj-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if m1.Round != 1 || !m1.Cards[0].Recommended || *m1.Cards[0].WinRate != 0.560 {
			t.Fatalf("round 1 mismatch: %+v", m1)
		}

		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		// 紧邻第 2 轮同稀有度：[1102, 1101, 2001]，旧卡 1103 被 2001 替换（非子集/超集），必须按第 2 轮处理！
		m2 := push("rework4-adj-01", 2, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2001},
		})
		if m2.Round != 2 {
			t.Fatalf("adjacent round 2 with 2 old cards must advance to round 2, got round=%d", m2.Round)
		}
		if !m2.Cards[2].Recommended || *m2.Cards[2].WinRate != 0.592 || *m2.Cards[1].WinRate != 0.475 {
			t.Fatalf("round 2 must use Stages[2] stats and recommend 2001, got %+v", m2.Cards)
		}
	})

	// 场景 2：第 4 轮只换了 1 张卡（同时覆盖 3 卡和 4 卡两种布局）。
	t.Run("RoundFourOnlyOneCardChangedAdvances", func(t *testing.T) {
		a, _, sub, push := newR327Rework4HubHarness(t, hero)

		// 3 卡第 3 轮 -> 软隐藏 -> 同稀有度第 4 轮仅换 1 张（1103 -> 4001）。
		m3 := push("rework4-r4-3card", 3, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if m3.Round != 3 || !m3.Cards[0].Recommended {
			t.Fatalf("3-card round 3 mismatch: %+v", m3)
		}
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		m4 := push("rework4-r4-3card", 4, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 4001},
		})
		if m4.Round != 4 || !m4.Cards[2].Recommended || *m4.Cards[2].WinRate != 0.605 {
			t.Fatalf("3-card round 4 with 1 card changed must advance to round 4 (Stages[4]), got round=%d cards=%+v", m4.Round, m4.Cards)
		}

		// 4 卡第 3 轮 -> 软隐藏 -> 同稀有度第 4 轮仅换 1 张（1104 -> 4004）。
		a.HideMayhemInGameOverlay(true)
		_ = sub.drain()
		m3Four := push("rework4-r4-4card", 3, MayhemRarityGold, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
		})
		if m3Four.Round != 3 {
			t.Fatalf("4-card round 3 mismatch: %+v", m3Four)
		}
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		m4Four := push("rework4-r4-4card", 4, MayhemRarityGold, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 4004},
		})
		if m4Four.Round != 4 || !m4Four.Cards[3].Recommended || *m4Four.Cards[3].WinRate != 0.612 {
			t.Fatalf("4-card round 4 with 1 card changed must advance to round 4 (Stages[4]), got round=%d cards=%+v", m4Four.Round, m4Four.Cards)
		}
	})

	// 场景 3：收起再展开（完全相同、真子集展开、超集补齐展开均拉回原轮次）。
	t.Run("CollapseAndExpandPullsBackOnEqualSubsetOrSuperset", func(t *testing.T) {
		a, _, sub, push := newR327Rework4HubHarness(t, hero)

		// 3a. 完整 3 卡收起 -> 再展开完全相同（引擎误报 Round=2）-> 拉回第 1 轮。
		m1 := push("rework4-expand-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		mExpandSame := push("rework4-expand-01", 2, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mExpandSame.Round != 1 || !reflect.DeepEqual(mExpandSame.Cards, m1.Cards) {
			t.Fatalf("expand same deck with drifted round=2 must pull back to round 1 identically: got round=%d cards=%+v", mExpandSame.Round, mExpandSame.Cards)
		}

		// 3b. 收起 -> 再展开时 1 槽暂为 unknown（真子集 [1101, 1102]，引擎误报 Round=2）-> 拉回第 1 轮。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		mExpandSubset := push("rework4-expand-01", 2, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mExpandSubset.Round != 1 || mExpandSubset.Cards[0].WinRate == nil || *mExpandSubset.Cards[0].WinRate != 0.560 {
			t.Fatalf("expand strict subset with drifted round=2 must pull back to round 1, got %+v", mExpandSubset)
		}

		// 3c. 按 D10 规则 2+5（已删除超集分支）：收起前仅识别 2 卡 [1101, 1102]，消失后再出现不在 deckIDs 中的 1103，
		// 立刻判为新一轮 round=2，不再走旧超集回拉逻辑。
		a.HideMayhemInGameOverlay(true)
		_ = sub.drain()
		_ = push("rework4-expand-02", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		mExpandUnseenID := push("rework4-expand-02", 2, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mExpandUnseenID.Round != 2 {
			t.Fatalf("D10: unseen ID 1103 after disappear (not in deckIDs [1101,1102]) must advance to round 2, got %+v", mExpandUnseenID)
		}
	})

	// 场景 4：非 reroll 暂时出现 unknown 导致真子集时，不能截短 cur.deckIDs。
	t.Run("TransientUnknownDoesNotTruncateDeckIDs", func(t *testing.T) {
		a, hub, sub, push := newR327Rework4HubHarness(t, hero)

		_ = push("rework4-unknown-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})

		// 非 reroll 帧槽 1 暂时变为 unknown（真子集 [1101, 1103]）：不得将 cur.deckIDs 从 3 卡截短成 2 卡。
		mUnknown := push("rework4-unknown-01", 1, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mUnknown.Round != 1 {
			t.Fatalf("transient unknown frame must keep round 1, got %d", mUnknown.Round)
		}
		hub.mu.Lock()
		gotDeck := append([]int64(nil), hub.inGameCurrentRound.deckIDs...)
		hub.mu.Unlock()
		wantDeck := []int64{1101, 1102, 1103}
		if !reflect.DeepEqual(gotDeck, wantDeck) {
			t.Fatalf("transient unknown truncated cur.deckIDs: got=%v want=%v", gotDeck, wantDeck)
		}

		// 随后软隐藏再展开时槽 0 暂为 unknown（[unknown, 1102, 1103]，引擎误报 Round=2）：
		// 正因 cur.deckIDs 保留了完整的 [1101, 1102, 1103]，[1102, 1103] 仍为其真子集且重合=2 -> 成功拉回第 1 轮！
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		mExpandOtherUnknown := push("rework4-unknown-01", 2, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusUnknown},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mExpandOtherUnknown.Round != 1 {
			t.Fatalf("expand with [unknown, 1102, 1103] after preserved 3-card deck must pull back to round 1, got %d", mExpandOtherUnknown.Round)
		}
	})
}

func TestR327T29Rework4TrackerUpdateSoftHiddenAndMonotonicFloor(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.550, StageRank: 5, StageTotal: 100, Games: 1500},
				1102: {Tier: "A", WinRate: 0.520, StageRank: 15, StageTotal: 100, Games: 1400},
				1103: {Tier: "B", WinRate: 0.490, StageRank: 40, StageTotal: 100, Games: 1300},
			},
			2: {
				2101: {Tier: "OP", WinRate: 0.590, StageRank: 1, StageTotal: 100, Games: 2200},
				2102: {Tier: "A", WinRate: 0.515, StageRank: 18, StageTotal: 100, Games: 1600},
				2103: {Tier: "B", WinRate: 0.485, StageRank: 50, StageTotal: 100, Games: 1500},
			},
			3: {
				3101: {Tier: "OP", WinRate: 0.600, StageRank: 1, StageTotal: 100, Games: 2100},
				3102: {Tier: "A", WinRate: 0.530, StageRank: 10, StageTotal: 100, Games: 1800},
				3103: {Tier: "B", WinRate: 0.480, StageRank: 60, StageTotal: 100, Games: 1200},
			},
		},
		Styles: []MayhemStyle{},
	}

	t.Run("SoftHiddenAllLoadingFirstFrameKeepsSoftHiddenAndDoesNotSwallowNewRoundUpdate", func(t *testing.T) {
		a, hub, sub, push := newR327Rework4HubHarness(t, hero)

		_ = push("rework4-loading-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		// 软隐藏后首帧全 loading（有效 ID=0 < minOverlap=2）且引擎报 evRound==cur.round(1)：不得清掉 softHidden。
		mLoad := push("rework4-loading-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusLoading},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mLoad.Round != 1 {
			t.Fatalf("all-loading first frame round=%d, want 1", mLoad.Round)
		}
		hub.mu.Lock()
		stillSoftHidden := hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if !stillSoftHidden {
			t.Fatal("all-loading first frame below minOverlap must NOT clear softHidden")
		}

		// 紧接着 MayhemTriggerUpdate 带来 3 张全新卡（evRound 仍为 1）：不得被吞进第 1 轮，必须推进到第 2 轮。
		mNew := push("rework4-loading-01", 1, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
		})
		if mNew.Round != 2 || !mNew.Cards[0].Recommended || *mNew.Cards[0].WinRate != 0.590 {
			t.Fatalf("new 3-card update after all-loading frame must advance to round 2, got round=%d cards=%+v", mNew.Round, mNew.Cards)
		}
	})

	t.Run("ActiveUpdateOnlyKeepsRoundWhenBelowMinOverlap", func(t *testing.T) {
		a, _, sub, push := newR327Rework4HubHarness(t, hero)

		_ = push("rework4-update-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})

		// 卡组一直可见时：部分 loading/unknown 以及仅 1 个槽换新 ID 均保持当前轮次 1。
		mPartial := push("rework4-update-01", 1, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mPartial.Round != 1 {
			t.Fatalf("visible update with partial IDs must keep round 1, got %d", mPartial.Round)
		}

		mSingleChange := push("rework4-update-01", 2, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
		})
		if mSingleChange.Round != 1 {
			t.Fatalf("visible update with only 1 changed slot must keep round 1, got %d", mSingleChange.Round)
		}

		// 卡组可见时同一事件里 >=2 个槽同时换成了不同的有效新 ID（无 Visible:false 的紧邻下一轮）：按新一轮推进到第 2 轮。
		mVisibleNew := push("rework4-update-01", 2, MayhemRarityGold, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
		})
		if mVisibleNew.Round != 2 || !mVisibleNew.Cards[0].Recommended || *mVisibleNew.Cards[0].WinRate != 0.590 {
			t.Fatalf("visible update with >=2 slots changed to new valid IDs must advance to round 2, got round=%d cards=%+v", mVisibleNew.Round, mVisibleNew.Cards)
		}

		// 卡组消失后再出现全新卡组，按 D10 规则 2 立刻推进到第 3 轮。
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()
		mAfterDisappear := push("rework4-update-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 3102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3103},
		})
		if mAfterDisappear.Round != 3 || !mAfterDisappear.Cards[0].Recommended || *mAfterDisappear.Cards[0].WinRate != 0.600 {
			t.Fatalf("new cards after disappear must advance to round 3, got round=%d cards=%+v", mAfterDisappear.Round, mAfterDisappear.Cards)
		}
	})

	t.Run("MonotonicFloorPreventsRoundRegressionBelowMinOverlap", func(t *testing.T) {
		a, hub, sub, push := newR327Rework4HubHarness(t, hero)

		_ = push("rework4-floor-01", 3, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 3102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3103},
		})
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		// 软隐藏后引擎异常倒退报 evRound=1 且本帧全 loading（有效 ID=0 < minOverlap=2）：
		// 必须由 max(evRound, cur.round) 兜底保持 Round=3，不能回退到 1，且保留 softHidden=true。
		mRegressed := push("rework4-floor-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusLoading},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mRegressed.Round != 3 {
			t.Fatalf("low-ID softHidden frame with regressed evRound=1 must stay at max(1,3)=3, got %d", mRegressed.Round)
		}
		hub.mu.Lock()
		stillSoftHidden := hub.inGameCurrentRound.softHidden
		hub.mu.Unlock()
		if !stillSoftHidden {
			t.Fatal("regressed all-loading frame must preserve softHidden=true")
		}
	})
}

func TestR327T29Rework4SuggestionsGuardsAndEngineRerollMisrecRestore(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{1101: "甲卡", 1102: "乙卡", 1103: "丙卡"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.560, StageRank: 2, StageTotal: 100, Games: 2000},
				1102: {Tier: "A", WinRate: 0.520, StageRank: 15, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.490, StageRank: 45, StageTotal: 100, Games: 1200},
			},
		},
		Styles: nil, // 故意为 nil 以验证 StylesReady=false 不计算 FallbackStyles
	}

	t.Run("NormalizeSlotIDsRejectsSparseFramesAndDuplicateIDs", func(t *testing.T) {
		// 稀疏帧：cardCount=3 但只传 2 张卡 -> allSlotsReady=false，不亮推荐。
		idsSparse, readySparse := normalizeMayhemSlotIDs([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		}, 3)
		if readySparse || len(idsSparse) != 2 {
			t.Fatalf("sparse frame (len=2, cardCount=3) must have allSlotsReady=false, got ids=%v ready=%v", idsSparse, readySparse)
		}

		// 重复 ID 帧：cardCount=3，槽 0/1 重复 1101 -> allSlotsReady=false，整组不亮推荐。
		idsDup, readyDup := normalizeMayhemSlotIDs([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1102},
		}, 3)
		if readyDup || len(idsDup) != 2 {
			t.Fatalf("duplicate ID frame must have allSlotsReady=false, got ids=%v ready=%v", idsDup, readyDup)
		}

		_, _, _, push := newR327Rework4HubHarness(t, hero)
		mDup := push("rework4-dup-01", 1, MayhemRarityGold, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1102},
		})
		for _, c := range mDup.Cards {
			if c.Recommended {
				t.Fatalf("duplicate ID frame must suppress recommendation badge, got %+v", mDup.Cards)
			}
		}
	})

	t.Run("ArenaIDUnder1000DowngradesToUnknownNotLowSample", func(t *testing.T) {
		settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}
		got := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 28},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		}, 1, settings, hero, nil)

		if got[1].Status != MayhemSlotStatusUnknown || got[1].AugmentID != 0 || got[1].WinRate != nil || got[1].Games != 0 {
			t.Fatalf("ID<1000 ready slot must downgrade to Status=unknown & AugmentID=0 (not low-sample), got %+v", got[1])
		}
		if got[2].Status != MayhemSlotStatusLoading {
			t.Fatalf("loading slot must remain loading, got %+v", got[2])
		}
		if got[0].Recommended || got[1].Recommended || got[2].Recommended {
			t.Fatalf("invalid ID slot must suppress recommendation under D9, got %+v", got)
		}
	})

	t.Run("StylesReadyFalseSkipsFallbackStylesCalculation", func(t *testing.T) {
		settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}
		fallback := []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "不应计算的回退流派",
				CoreItems: []int{3089},
				Augments:  []MayhemAugmentRef{{ID: 1101, Name: "甲卡", Core: true}},
			},
		}
		got := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		}, 1, settings, hero, fallback)
		for i, c := range got {
			if c.StyleFit != nil {
				t.Fatalf("slot %d should have nil StyleFit when hero.Styles==nil (StylesReady=false), got %+v", i, c.StyleFit)
			}
		}
		if !got[0].Recommended {
			t.Fatalf("stats-ready & all-slots-ready group should still recommend 1101 without styles: %+v", got)
		}
	})

	t.Run("EnginePendingSingleSlotRerollRestoresMisrecognizedReadySlot", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		t0 := time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC)

		sharedIcon := r327SynthIconVec(96001)
		iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 2101, Name: "新甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2101)},
		}
		r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
		// 槽 0/2 灰区且清空标题（确保不命中 resume）；槽 1 灰区且标题轻微变暗但不清空（非 TooltipBlocked），
		// 使槽 1 在 pendingRoundCheck 内调 OCR 误识为 ready(1101) 同时保持 !slotDefinitelyChanged[1]。
		grayZoneView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 2}, -13, 0, true)
		grayZoneView = r327CloneModifySlotROIs(grayZoneView, lay3, []int{1}, -13, -15, false)
		emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮 3 槽正常识别为 [1101, 1102, 1103] -> 收起挂起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 清空标题缓存以模拟灰区未命中旧指纹、走 OCR 把未重随的槽 1 误识成「甲卡」(ready 1101) 的场景。
		eng.mu.Lock()
		eng.titleCache = NewMayhemTitleCache(32)
		eng.mu.Unlock()

		// 展开落入灰区进入 pendingRoundCheck，且模拟 OCR 在灰区把未重随的槽 1 误识成「甲卡」(ready 1101)，槽 2 为 unknown。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "甲卡", 2: ""})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})

		// 确认进入重随前槽 1 确实已处于误识 ready(1101) 且仍在 pendingRoundCheck。
		eng.mu.Lock()
		pendingBeforeReroll := eng.pendingRoundCheck
		slot1BeforeReroll := eng.slots[1].state
		eng.mu.Unlock()
		if !pendingBeforeReroll || slot1BeforeReroll.Status != MayhemSlotStatusReady || slot1BeforeReroll.AugmentID != 1101 {
			t.Fatalf("setup expected pendingRoundCheck with misrecognized slot 1 ready(1101), got pending=%v slot1=%+v", pendingBeforeReroll, slot1BeforeReroll)
		}

		// 槽 0 发生单槽真重随（槽 1/2 未重随且未明确变化）：
		// 去掉 tr.state.Status != ready 限制后，槽 1 必须从误识 ready(1101) 恢复为原挂起 ready(1102)，槽 2 恢复为 ready(1103)！
		reroll0View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2101, 1102, 1103}, map[int64][]byte{1102: sharedIcon, 1103: sharedIcon}, nil)
		reroll0View = r327CloneModifySlotROIs(reroll0View, lay3, []int{2}, -13, 0, true)
		reroll0View = r327CloneModifySlotROIs(reroll0View, lay3, []int{1}, -13, -15, false)
		outReroll := eng.ProcessFrame(MayhemFrameInput{View: reroll0View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(720 * time.Millisecond)})
		if len(outReroll.StateEvents) != 1 || outReroll.StateEvents[0].Trigger != MayhemTriggerReroll || outReroll.StateEvents[0].Round != 1 {
			t.Fatalf("expected reroll event on round 1, got %+v", outReroll.StateEvents)
		}
		slots := outReroll.StateEvents[0].Slots
		if slots[0].Status != MayhemSlotStatusLoading {
			t.Fatalf("rerolled slot 0 must be loading, got %+v", slots[0])
		}
		if slots[1].Status != MayhemSlotStatusReady || slots[1].AugmentID != 1102 {
			t.Fatalf("unrerolled slot 1 misrecognized as 1101 must restore original ready(1102), got %+v", slots[1])
		}
		if slots[2].Status != MayhemSlotStatusReady || slots[2].AugmentID != 1103 {
			t.Fatalf("unrerolled slot 2 must restore original ready(1103), got %+v", slots[2])
		}
	})
}
