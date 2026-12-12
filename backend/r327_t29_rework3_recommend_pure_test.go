package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// R327 T29 返工 3 专项测试：
// 覆盖 D8 纯函数推荐与记忆化缓存、D9 完备门禁、全组同口径统计表、严格全序打破并列、
// 轮次判定收窄（仅比对当前轮、不跨历史拉回、不按旧下标回填、单调递增）、fallbackStyles 不锁死、
// mayhem_styles comboKey 兜底、复审 2 引擎灰区快收敛/Reroll 防退化/settled* 防变暗/2/3 灰区保原，
// 以及 Engine -> Hub 端到端（收起/展开、重随、换轮）三个独立用例。

func TestR327T29Rework3RecommendPureAllSixPermutationsAndStrictTotalOrder(t *testing.T) {
	settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}

	allSixPerms := func(a, b, c int64) [][]int64 {
		return [][]int64{
			{a, b, c},
			{a, c, b},
			{b, a, c},
			{b, c, a},
			{c, a, b},
			{c, b, a},
		}
	}

	recommendedIDOf := func(cards []MayhemOverlayInGameCard) int64 {
		var rec int64
		count := 0
		for _, c := range cards {
			if c.Recommended {
				rec = c.AugmentID
				count++
			}
		}
		if count > 1 {
			t.Fatalf("more than one card recommended: %+v", cards)
		}
		return rec
	}

	t.Run("SixPermutationsExactTieBreaksByAugmentID", func(t *testing.T) {
		hero := &mayhemInGameHeroData{
			ChampionID:      61,
			Patch:           "16.24",
			ChampionWinRate: 0.50,
			Stages: map[int]map[int64]mayhemInGameAugmentStat{
				1: {
					1001: {Tier: "A", WinRate: 0.52, PickRate: 0.05, StageRank: 10, StageTotal: 100, Games: 1000},
					1002: {Tier: "A", WinRate: 0.52, PickRate: 0.05, StageRank: 10, StageTotal: 100, Games: 1000},
					1003: {Tier: "A", WinRate: 0.52, PickRate: 0.05, StageRank: 10, StageTotal: 100, Games: 1000},
				},
			},
			Styles: []MayhemStyle{},
		}
		for _, perm := range allSixPerms(1001, 1002, 1003) {
			cards := make([]MayhemOverlayInGameCard, 3)
			for i, id := range perm {
				cards[i] = MayhemOverlayInGameCard{Slot: i, Status: MayhemSlotStatusReady, AugmentID: id}
			}
			got := enrichMayhemInGameCards(cards, 1, settings, hero, nil)
			if rec := recommendedIDOf(got); rec != 1001 {
				t.Fatalf("perm %v: recommended=%d, want 1001", perm, rec)
			}
		}
	})

	t.Run("SixPermutationsNearTieEliminatesNonTransitiveEpsilon", func(t *testing.T) {
		// T35 实锤的 ±1e-9 非传递三元组：旧代码 6 种排列把 3 张卡各推 2 次；
		// 量化取整（*1e6）后三者胜率均量化为 500000，严格按场次降序恒推 2001。
		hero := &mayhemInGameHeroData{
			ChampionID:      61,
			Patch:           "16.24",
			ChampionWinRate: 0.50,
			Stages: map[int]map[int64]mayhemInGameAugmentStat{
				1: {
					2001: {Tier: "B", WinRate: 0.5000000000, PickRate: 0.05, StageRank: 20, StageTotal: 100, Games: 2000},
					2002: {Tier: "B", WinRate: 0.5000000008, PickRate: 0.05, StageRank: 20, StageTotal: 100, Games: 1500},
					2003: {Tier: "B", WinRate: 0.5000000016, PickRate: 0.05, StageRank: 20, StageTotal: 100, Games: 1000},
				},
			},
			Styles: []MayhemStyle{},
		}
		for _, perm := range allSixPerms(2001, 2002, 2003) {
			cards := make([]MayhemOverlayInGameCard, 3)
			for i, id := range perm {
				cards[i] = MayhemOverlayInGameCard{Slot: i, Status: MayhemSlotStatusReady, AugmentID: id}
			}
			got := enrichMayhemInGameCards(cards, 1, settings, hero, nil)
			if rec := recommendedIDOf(got); rec != 2001 {
				t.Fatalf("near-tie perm %v: recommended=%d, want 2001", perm, rec)
			}
		}
	})

	t.Run("StrictTotalOrderTieBreakersEachLevel", func(t *testing.T) {
		cases := []struct {
			name   string
			stats  map[int64]mayhemInGameAugmentStat
			wantID int64
		}{
			{
				name: "quantizedWinRateDesc",
				stats: map[int64]mayhemInGameAugmentStat{
					1001: {WinRate: 0.520001, Games: 9000, StageRank: 1, PickRate: 0.20},
					1002: {WinRate: 0.520002, Games: 600, StageRank: 90, PickRate: 0.01},
					1003: {WinRate: 0.519999, Games: 9999, StageRank: 1, PickRate: 0.30},
				},
				wantID: 1002,
			},
			{
				name: "gamesDesc",
				stats: map[int64]mayhemInGameAugmentStat{
					1001: {WinRate: 0.530, Games: 1000, StageRank: 1, PickRate: 0.20},
					1002: {WinRate: 0.530, Games: 2500, StageRank: 20, PickRate: 0.02},
					1003: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.10},
				},
				wantID: 1002,
			},
			{
				name: "stageRankAscAndValidBeatsZero",
				stats: map[int64]mayhemInGameAugmentStat{
					1001: {WinRate: 0.530, Games: 1500, StageRank: 0, PickRate: 0.20},
					1002: {WinRate: 0.530, Games: 1500, StageRank: 8, PickRate: 0.02},
					1003: {WinRate: 0.530, Games: 1500, StageRank: 3, PickRate: 0.01},
				},
				wantID: 1003,
			},
			{
				name: "quantizedPickRateDesc",
				stats: map[int64]mayhemInGameAugmentStat{
					1001: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.060},
					1002: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.095},
					1003: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.080},
				},
				wantID: 1002,
			},
			{
				name: "augmentIDAsc",
				stats: map[int64]mayhemInGameAugmentStat{
					3005: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.080},
					1028: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.080},
					2044: {WinRate: 0.530, Games: 1500, StageRank: 5, PickRate: 0.080},
				},
				wantID: 1028,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hero := &mayhemInGameHeroData{
					ChampionID:      61,
					Patch:           "16.24",
					ChampionWinRate: 0.50,
					Stages:          map[int]map[int64]mayhemInGameAugmentStat{1: tc.stats},
					Styles:          []MayhemStyle{},
				}
				ids := make([]int64, 0, 3)
				for id := range tc.stats {
					ids = append(ids, id)
				}
				for _, perm := range allSixPerms(ids[0], ids[1], ids[2]) {
					cards := make([]MayhemOverlayInGameCard, 3)
					for i, id := range perm {
						cards[i] = MayhemOverlayInGameCard{Slot: i, Status: MayhemSlotStatusReady, AugmentID: id}
					}
					got := enrichMayhemInGameCards(cards, 1, settings, hero, nil)
					if rec := recommendedIDOf(got); rec != tc.wantID {
						t.Fatalf("case %s perm %v: recommended=%d, want %d", tc.name, perm, rec, tc.wantID)
					}
				}
			})
		}
	})

	t.Run("SingleTableForWholeGroupFixedByHeroAndRound", func(t *testing.T) {
		// 3055 在 Stages[1] 为 48.5%、在 All 为 53.0%；1056 仅存在于 All（50.1%），缺失于 Stages[1]；
		// 1028 在 Stages[1] 为 47.0%、在 All 为 47.6%。
		// 当 round=1 且 Stages[1] 非空时，整组固定查 Stages[1]（绝不因 1056 缺失而将整组退回 All 导致未变卡数字跳变），
		// 1056 在 Stages[1] 查不到自然按样本不足处理（WinRate=nil, Games=0），推荐 3055(Stage1 48.5%)！
		hero := &mayhemInGameHeroData{
			ChampionID:      61,
			Patch:           "16.24",
			ChampionWinRate: 0.50,
			Stages: map[int]map[int64]mayhemInGameAugmentStat{
				1: {
					3055: {Tier: "B", WinRate: 0.485, PickRate: 0.06, StageRank: 43, StageTotal: 111, Games: 1271},
					1028: {Tier: "B", WinRate: 0.470, PickRate: 0.05, StageRank: 60, StageTotal: 111, Games: 900},
				},
			},
			All: map[int64]mayhemInGameAugmentStat{
				3055: {Tier: "S", WinRate: 0.530, PickRate: 0.08, StageRank: 5, StageTotal: 138, Games: 11000},
				1056: {Tier: "A", WinRate: 0.501, PickRate: 0.05, StageRank: 25, StageTotal: 138, Games: 2520},
				1028: {Tier: "B", WinRate: 0.476, PickRate: 0.04, StageRank: 55, StageTotal: 138, Games: 1953},
			},
			Styles: []MayhemStyle{},
		}
		got := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
		}, 1, settings, hero, nil)

		if got[0].StageTotal != 111 || got[2].StageTotal != 111 {
			t.Fatalf("expected whole group to stay on Stages[1] (stageTotal=111), got %+v", got)
		}
		if got[0].WinRate == nil || *got[0].WinRate != 0.485 || !got[0].Recommended || got[1].Recommended || got[2].Recommended {
			t.Fatalf("expected 3055(Stage1 48.5%%) recommended under fixed Stages[1] table, got %+v", got)
		}
		if got[1].WinRate != nil || got[1].Games != 0 || got[1].StageTotal != 0 {
			t.Fatalf("missing card 1056 in Stages[1] must degrade to low-sample without falling back to All, got %+v", got[1])
		}

		// 仅当该轮 Stages[round] 为空（例如 round=3）时，整组才统一退回 All（stageTotal=138），且 UsedAllTable=true。
		resAll := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
			ChampionID:    61,
			Patch:         "16.24",
			Round:         3,
			CardCount:     3,
			Settings:      settings,
			Hero:          hero,
			SortedIDs:     []int64{1028, 1056, 3055},
			AllSlotsReady: true,
		})
		if resAll.StatRound != 0 || !resAll.UsedAllTable {
			t.Fatalf("empty Stages[3] must fall back to All with StatRound=0 & UsedAllTable=true, got %+v", resAll)
		}
		gotAll := projectMayhemInGameRecommendation([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
		}, resAll)
		if gotAll[0].StageTotal != 138 || gotAll[1].StageTotal != 138 || gotAll[2].StageTotal != 138 {
			t.Fatalf("expected whole group to fall back to All when Stages[3] is empty, got %+v", gotAll)
		}
		if gotAll[0].WinRate == nil || *gotAll[0].WinRate != 0.530 || !gotAll[0].Recommended {
			t.Fatalf("expected 3055(All 53.0%%) recommended under All fallback, got %+v", gotAll)
		}
	})

	t.Run("AssembleMayhemStylesDeterministicComboKeyFallback", func(t *testing.T) {
		// 3 组不同海克斯组合共享核心海克斯 1000，且搭档海克斯同名（"同乙"），拥有完全相同的名称、收缩胜率、原始胜率与场次；
		// 重复运行 50 次必须永远按 comboKey 字典序输出同一结果（1000+1002 为 topWinRate、1000+2002 为 topGames），杜绝 Go map 遍历抖动。
		combos := []aramkitRawCombo{
			{AugmentIDs: []int{1000, 2002}, aramkitStat: aramkitStat{WinRate: 0.58, PickRate: 0.1, SampleCount: 20000}},
			{AugmentIDs: []int{1000, 1002}, aramkitStat: aramkitStat{WinRate: 0.58, PickRate: 0.1, SampleCount: 20000}},
			{AugmentIDs: []int{1000, 3002}, aramkitStat: aramkitStat{WinRate: 0.58, PickRate: 0.1, SampleCount: 20000}},
		}
		augRes := map[string]aramkitResource{
			"1000": {Name: "核心"},
			"1002": {Name: "同乙"},
			"2002": {Name: "同乙"},
			"3002": {Name: "同乙"},
		}
		var first MayhemStylesResult
		for run := 0; run < 50; run++ {
			res := assembleMayhemStyles(61, "16.24", 0.50, combos, augRes, nil, nil)
			if len(res.Styles) < 2 || len(res.Candidates) != 3 {
				t.Fatalf("unexpected assembled styles: %+v", res)
			}
			if res.Styles[0].Augments[1].ID != 1002 || res.Styles[1].Augments[1].ID != 2002 {
				t.Fatalf("run %d: comboKey tie-breaker failed: topWR=%+v topGames=%+v", run, res.Styles[0].Augments, res.Styles[1].Augments)
			}
			if run == 0 {
				first = res
			} else if !reflect.DeepEqual(res, first) {
				t.Fatalf("run %d drifted from baseline: got=%+v want=%+v", run, res, first)
			}
		}
	})
}

func TestR327T29Rework3D9IncompleteSlotsSuppressRecommendUntilAllReady(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.49,
		AugmentNames:    map[int64]string{3055: "终极循环往复", 1056: "由心及物", 1028: "侵蚀"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			2: {
				3055: {Tier: "B", WinRate: 0.470, PickRate: 0.06, StageRank: 45, StageTotal: 118, Games: 3394},
				1056: {Tier: "A", WinRate: 0.528, PickRate: 0.03, StageRank: 9, StageTotal: 118, Games: 729},
				1028: {Tier: "B", WinRate: 0.476, PickRate: 0.05, StageRank: 40, StageTotal: 118, Games: 1953},
			},
		},
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "法核流",
				CoreItems: []int{3089, 4645},
				Augments:  []MayhemAugmentRef{{ID: 1028, Name: "侵蚀", Core: true}, {ID: 1056, Name: "由心及物", Core: true}},
			},
		},
	}
	settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}

	assertNoRecommended := func(label string, cards []MayhemOverlayInGameCard) {
		t.Helper()
		for _, c := range cards {
			if c.Recommended {
				t.Fatalf("%s: expected zero recommended badges under D9, got %+v", label, cards)
			}
		}
	}

	// 1. 统计未到齐（hero == nil）：不出推荐。
	noStats := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	}, 2, settings, nil, nil)
	assertNoRecommended("hero==nil", noStats)

	// 2. 只有 1 张卡 ready、其余 2 槽 loading：已识别卡照常显示胜率和流派，整组不亮推荐。
	oneReady := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusLoading},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	}, 2, settings, hero, nil)
	assertNoRecommended("1 ready + 2 loading", oneReady)
	if oneReady[2].WinRate == nil || *oneReady[2].WinRate != 0.476 || oneReady[2].StyleFit == nil || oneReady[2].StyleFit.Name != "法核流" {
		t.Fatalf("ready slot 2 must still display stats & styleFit: %+v", oneReady[2])
	}

	// 3. 2 张卡 ready、1 槽 unknown（含重试耗尽仍 unknown）：已识别卡照常显示胜率和流派，整组不亮推荐。
	twoReadyOneUnknown := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		{Slot: 1, Status: MayhemSlotStatusUnknown},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	}, 2, settings, hero, nil)
	assertNoRecommended("2 ready + 1 unknown", twoReadyOneUnknown)
	if twoReadyOneUnknown[0].WinRate == nil || *twoReadyOneUnknown[0].WinRate != 0.470 || twoReadyOneUnknown[2].StyleFit == nil {
		t.Fatalf("ready slots must still display stats & styleFit while slot 1 unknown: %+v", twoReadyOneUnknown)
	}

	// 4. 全部 3 槽 ready 后才一次性点亮唯一推荐（1056 52.8%），且连续调用结果完全稳定。
	allReady := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	}, 2, settings, hero, nil)
	if allReady[0].Recommended || !allReady[1].Recommended || allReady[2].Recommended {
		t.Fatalf("expected only slot 1 (1056) recommended once all slots ready, got %+v", allReady)
	}
	for i := 0; i < 20; i++ {
		again := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
		}, 2, settings, hero, nil)
		if !reflect.DeepEqual(again, allReady) {
			t.Fatalf("iteration %d drifted: got=%+v want=%+v", i, again, allReady)
		}
	}
}

func TestR327T29Rework3CollapseExpandMemoCacheLifecycleAndLimit(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{1101: "卡一", 1102: "卡二", 1103: "卡三"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 100, Games: 1200},
				1102: {Tier: "S", WinRate: 0.545, PickRate: 0.08, StageRank: 4, StageTotal: 100, Games: 2100},
				1103: {Tier: "A", WinRate: 0.515, PickRate: 0.06, StageRank: 18, StageTotal: 100, Games: 1600},
			},
		},
		Styles: []MayhemStyle{
			{Kind: "topWinRate", Name: "发条核心流", CoreItems: []int{3089, 3157}, Augments: []MayhemAugmentRef{{ID: 1102, Name: "卡二", Core: true}}},
		},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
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

	push := func(gameHash string, round int, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  gameHash,
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type: MayhemMsgState, Visible: true, Trigger: MayhemTriggerAppear,
				Round: round, Rarity: MayhemRarityGold, CardCount: len(slots),
				GameRect: MayhemRecognizerRect{W: 1920, H: 1080}, Slots: slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game message")
		}
		return msg
	}

	baseSlots := []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	}
	m1 := push("memo-game-1", 1, baseSlots)
	hub.mu.Lock()
	cacheLen1 := len(hub.inGameMemoCache)
	hub.mu.Unlock()
	if cacheLen1 != 1 || m1.Round != 1 || !m1.Cards[1].Recommended || *m1.Cards[1].WinRate != 0.545 {
		t.Fatalf("unexpected initial memo state: len=%d msg=%+v", cacheLen1, m1)
	}

	// 软隐藏（收起）保留缓存，展开同组卡（含打乱顺序）直接命中同一缓存条目，round/推荐/胜率完全一致。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	hub.mu.Lock()
	cacheLenAfterSoftHide := len(hub.inGameMemoCache)
	hub.mu.Unlock()
	if cacheLenAfterSoftHide != 1 {
		t.Fatalf("soft hide must retain memo cache, got len=%d", cacheLenAfterSoftHide)
	}
	m2 := push("memo-game-1", 1, baseSlots)
	if m2.Round != m1.Round || !reflect.DeepEqual(m2.Cards, m1.Cards) {
		t.Fatalf("expand after soft hide drifted:\ngot:  %+v\nwant: %+v", m2.Cards, m1.Cards)
	}
	// 打乱槽位顺序展开：命中同一缓存键（不新增条目），推荐仍为 1102（现位于槽 0）。
	mShuffled := push("memo-game-1", 1, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1103},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1101},
	})
	hub.mu.Lock()
	cacheLenAfterShuffle := len(hub.inGameMemoCache)
	hub.mu.Unlock()
	if cacheLenAfterShuffle != 1 || !mShuffled.Cards[0].Recommended || mShuffled.Cards[1].Recommended || mShuffled.Cards[2].Recommended {
		t.Fatalf("shuffled slots should hit same memo key and still recommend 1102: cacheLen=%d cards=%+v", cacheLenAfterShuffle, mShuffled.Cards)
	}

	// 刷新数据清空缓存。
	hub.onDataChanged()
	_ = sub.drain()
	hub.mu.Lock()
	verAfterRefresh := hub.inGameDataVersion
	// onDataChanged 会立刻重推最新一帧，新写入缓存的键必须属于新 dataVersion。
	for k := range hub.inGameMemoCache {
		if k.dataVersion != verAfterRefresh {
			hub.mu.Unlock()
			t.Fatalf("stale dataVersion key survived onDataChanged: key=%+v curVer=%d", k, verAfterRefresh)
		}
	}
	hub.mu.Unlock()

	// 换局清空上一局缓存。
	_ = push("memo-game-2", 1, baseSlots)
	hub.mu.Lock()
	for k := range hub.inGameMemoCache {
		if k.gameIDHash != "memo-game-2" {
			hub.mu.Unlock()
			t.Fatalf("previous game key survived match switch: %+v", k)
		}
	}
	hub.mu.Unlock()

	// 写入超过 mayhemInGameRecommendCacheLimit (32) 条缓存键时受上限约束。
	hub.mu.Lock()
	hub.clearInGameRecommendCacheLocked()
	for i := 0; i < mayhemInGameRecommendCacheLimit+10; i++ {
		k, ok := buildMayhemInGameRecommendCacheKey(
			"memo-cap", 61, "16.24", 1, 3, 1,
			MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true},
			1, true, []int64{int64(1000 + i), int64(2000 + i), int64(3000 + i)},
		)
		if !ok {
			hub.mu.Unlock()
			t.Fatal("failed to build cache key")
		}
		hub.storeInGameRecommendCacheLocked(k, mayhemInGameRecommendationResult{RecommendedID: int64(1000 + i)})
	}
	gotCapLen := len(hub.inGameMemoCache)
	gotOrderLen := len(hub.inGameMemoOrder)
	hub.mu.Unlock()
	if gotCapLen != mayhemInGameRecommendCacheLimit || gotOrderLen != mayhemInGameRecommendCacheLimit {
		t.Fatalf("memo cache cap violated: map=%d order=%d want=%d", gotCapLen, gotOrderLen, mayhemInGameRecommendCacheLimit)
	}
}

func TestR327T29Rework3NewRoundTwoCardOverlapWithEarlierRoundDoesNotRevert(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1101: "轮一甲", 1102: "轮一乙", 1103: "轮一丙",
			2101: "轮二甲", 2102: "轮二乙", 2103: "轮二丙",
			3001: "轮三新",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.560, StageRank: 2, StageTotal: 100, Games: 2000},
				1102: {Tier: "B", WinRate: 0.480, StageRank: 60, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.470, StageRank: 70, StageTotal: 100, Games: 1200},
			},
			2: {
				2101: {Tier: "OP", WinRate: 0.580, StageRank: 1, StageTotal: 100, Games: 2400},
				2102: {Tier: "A", WinRate: 0.520, StageRank: 15, StageTotal: 100, Games: 1800},
				2103: {Tier: "B", WinRate: 0.490, StageRank: 45, StageTotal: 100, Games: 1600},
			},
			3: {
				1101: {Tier: "B", WinRate: 0.475, StageRank: 62, StageTotal: 100, Games: 1800},
				1102: {Tier: "OP", WinRate: 0.575, StageRank: 1, StageTotal: 100, Games: 2100},
				3001: {Tier: "A", WinRate: 0.510, StageRank: 22, StageTotal: 100, Games: 1400},
			},
		},
		Styles: []MayhemStyle{},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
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

	push := func(round int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "no-hist-revert-01",
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type: MayhemMsgState, Visible: true, Trigger: trigger,
				Round: round, Rarity: MayhemRaritySilver, CardCount: 3,
				GameRect: MayhemRecognizerRect{W: 1920, H: 1080}, Slots: slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game message")
		}
		return msg
	}

	// 第 1 轮：[1101, 1102, 1103] -> Round 1（1101 56.0% 推荐）。
	m1 := push(1, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	})
	if m1.Round != 1 || !m1.Cards[0].Recommended {
		t.Fatalf("round 1 mismatch: %+v", m1)
	}

	// 第 2 轮：[2101, 2102, 2103] -> Round 2（2101 58.0% 推荐）；第 1 轮记录已被替换丢弃。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	m2 := push(2, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
	})
	if m2.Round != 2 || !m2.Cards[0].Recommended {
		t.Fatalf("round 2 mismatch: %+v", m2)
	}

	// 第 3 轮首帧：恰好包含第 1 轮的 2 张未选卡（顺位互换为 1102, 1101）+ 槽 2 暂为 unknown。
	// 1. 绝不能被拉回旧的第 1 轮；2. 绝不能按旧下标回填槽 2 造成重复旧卡；3. D9 下含 unknown 不亮推荐。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	m3Partial := push(3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
	})
	if m3Partial.Round != 3 {
		t.Fatalf("round 3 overlapping 2 cards with round 1 was hijacked back to round %d", m3Partial.Round)
	}
	if m3Partial.Cards[2].Status != MayhemSlotStatusUnknown || m3Partial.Cards[2].AugmentID != 0 {
		t.Fatalf("slot 2 must stay unknown without duplicate backfill from old index: %+v", m3Partial.Cards)
	}
	if m3Partial.Cards[0].Recommended || m3Partial.Cards[1].Recommended || m3Partial.Cards[2].Recommended {
		t.Fatalf("D9: partial round 3 with unknown slot must not recommend: %+v", m3Partial.Cards)
	}

	// 同第 3 轮内 MayhemTriggerUpdate 有效 ID 暂不足门槛（例如 1 槽 loading、1 槽 unknown），沿用当前第 3 轮。
	m3Update := push(3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 1, Status: MayhemSlotStatusLoading, AugmentID: 0},
		{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
	})
	if m3Update.Round != 3 {
		t.Fatalf("MayhemTriggerUpdate in active round 3 must preserve round 3, got %d", m3Update.Round)
	}

	// 第 3 轮补齐为 [1102, 1101, 3001] -> 保持 Round 3，查 Stage 3（1102 57.5% 推荐，而非 Stage 1 的 1101 56.0%！）。
	m3Full := push(3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3001},
	})
	if m3Full.Round != 3 || !m3Full.Cards[0].Recommended || m3Full.Cards[1].Recommended || m3Full.Cards[0].WinRate == nil || *m3Full.Cards[0].WinRate != 0.575 {
		t.Fatalf("round 3 full must stay round 3 and recommend 1102 (Stage3 57.5%%), got %+v", m3Full)
	}

	// 第 4 轮新卡组即便引擎异常倒退报 ev.Round=1，Hub 也必须保证 round 严格单调递增到 4。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	m4Monotonic := push(1, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
	})
	if m4Monotonic.Round != 4 {
		t.Fatalf("new round must strictly increment monotonically to 4 even if engine reported 1, got %d", m4Monotonic.Round)
	}
}

func TestR327T29Rework3SingleCardRerollUpdatesOnlyThatCardKeepsRound(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{1101: "卡一", 1102: "卡二", 1103: "卡三", 1203: "新卡三"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 100, Games: 1200},
				1102: {Tier: "A", WinRate: 0.525, PickRate: 0.06, StageRank: 15, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.480, PickRate: 0.04, StageRank: 55, StageTotal: 100, Games: 1100},
				1203: {Tier: "OP", WinRate: 0.572, PickRate: 0.09, StageRank: 1, StageTotal: 100, Games: 2400},
			},
			2: {
				1101: {Tier: "OP", WinRate: 0.610, PickRate: 0.12, StageRank: 1, StageTotal: 100, Games: 3000},
				1102: {Tier: "C", WinRate: 0.440, PickRate: 0.02, StageRank: 90, StageTotal: 100, Games: 1200},
				1203: {Tier: "C", WinRate: 0.450, PickRate: 0.02, StageRank: 85, StageTotal: 100, Games: 1000},
			},
		},
		Styles: []MayhemStyle{},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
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

	push := func(round int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "reroll-one-01",
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type: MayhemMsgState, Visible: true, Trigger: trigger,
				Round: round, Rarity: MayhemRarityGold, CardCount: 3,
				GameRect: MayhemRecognizerRect{W: 1920, H: 1080}, Slots: slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game message")
		}
		return msg
	}

	mInit := push(1, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	})
	if mInit.Round != 1 || !mInit.Cards[1].Recommended {
		t.Fatalf("unexpected initial round 1: %+v", mInit)
	}

	// 重随槽 2 动画期间（loading）：轮次保持 1，槽 0/1 指标不变，整组按 D9 暂不出推荐。
	mLoading := push(1, MayhemTriggerReroll, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusLoading, AugmentID: 0},
	})
	if mLoading.Round != 1 || mLoading.Cards[0].Recommended || mLoading.Cards[1].Recommended || mLoading.Cards[2].Recommended {
		t.Fatalf("loading slot during reroll must keep round 1 and suppress badge: %+v", mLoading)
	}
	if *mLoading.Cards[0].WinRate != 0.490 || *mLoading.Cards[1].WinRate != 0.525 {
		t.Fatalf("unchanged slots drifted during reroll loading: %+v", mLoading.Cards)
	}

	// 槽 2 停稳变为 1203（即便引擎误报 round=2）：2/3 重合保持 round=1，仅槽 2 更新为 Stage 1 的 1203(57.2% 推荐)，槽 0/1 指标纹丝不动。
	mDone := push(2, MayhemTriggerReroll, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
	})
	if mDone.Round != 1 {
		t.Fatalf("single-card reroll must keep round 1, got %d", mDone.Round)
	}
	if *mDone.Cards[0].WinRate != *mInit.Cards[0].WinRate || *mDone.Cards[1].WinRate != *mInit.Cards[1].WinRate {
		t.Fatalf("unchanged slots mutated after reroll: got=%+v init=%+v", mDone.Cards, mInit.Cards)
	}
	if mDone.Cards[2].AugmentID != 1203 || *mDone.Cards[2].WinRate != 0.572 || !mDone.Cards[2].Recommended || mDone.Cards[1].Recommended {
		t.Fatalf("rerolled slot 2 did not update to 1203 Stage 1 recommended: %+v", mDone.Cards)
	}
}

func TestR327T29Rework3FallbackStylesDoesNotLatchAndUpgradesToRealStyles(t *testing.T) {
	t.Run("MemoryLoadDoesNotLatchFallbackStylesIntoHeroAndWarmupUpgrades", func(t *testing.T) {
		var versions aramkitVersions
		r325Fixture(t, "versions", &versions)
		v, err := selectARAMKitVersion(versions)
		if err != nil {
			t.Fatal(err)
		}
		patch := aramkitPatch(v.Version)
		if patch == "" {
			patch = v.Version
		}
		var detail aramkitRawDetail
		r325Fixture(t, "champion-145", &detail)
		detail.Augments = aramkitTable{
			Stages: map[string][]aramkitStat{
				"1": {
					{ID: 3086, Rank: 1, Tier: "OP", SampleCount: 15200, WinRate: 0.618, PickRate: 0.151},
					{ID: 1029, Rank: 2, Tier: "S", SampleCount: 12400, WinRate: 0.551, PickRate: 0.112},
					{ID: 1068, Rank: 5, Tier: "A", SampleCount: 8400, WinRate: 0.520, PickRate: 0.080},
				},
			},
		}
		detailRaw, err := json.Marshal(detail)
		if err != nil {
			t.Fatal(err)
		}
		augRaw := r325Fixture(t, "augment-resources", nil)

		p, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
			"/" + v.DataPath + "/stats/all/champion-details/145.json": detailRaw,
		})
		// 阻塞 single-augments 直到我们核验完首帧 fallbackStyles 展示，再放行真正流派到达。
		stylesStarted := make(chan struct{})
		releaseStyles := make(chan struct{})
		var stylesOnce sync.Once
		baseTransport := p.client.Transport
		p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") {
				stylesOnce.Do(func() { close(stylesStarted) })
				select {
				case <-releaseStyles:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return baseTransport.RoundTrip(req)
		})

		// 预置内存中的 detail 和 augments（不含 single-augments）：
		// 旧代码会把 fallbackStyles 塞进 hero.Styles 导致 hero.isComplete()==true 直接锁死永不预热！
		c := p.aramkitClient()
		c.mu.Lock()
		c.versions.Payload = versions
		c.checked = time.Now()
		c.memory[v.DataPath+"/stats/all/champion-details/145.json"] = detailRaw
		c.memory[v.ResourcePath+"/zh-CN/resources/augments.json"] = augRaw
		c.mu.Unlock()

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		hub := a.mayhemOverlayHub()
		hub.mu.Lock()
		hub.cache.hasStyles = true
		hub.cache.stylesChampID = 145
		hub.cache.stylesPatch = patch
		hub.cache.styles = []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "旧选人期回退流派",
				CoreItems: []int{3031},
				Augments:  []MayhemAugmentRef{{ID: 1068, Name: "循环往复", Core: true}},
			},
		}
		hub.probeGameWindow = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{Found: true, Visible: true, Foreground: true, ScaleFactor: 1.0, ClientRect: MayhemWindowRect{W: 1920, H: 1080}}, true
		}
		hub.mu.Unlock()
		sub, _, _, _, _ := hub.subscribe()
		defer hub.unsubscribe(sub)
		release := sync.OnceFunc(func() { close(releaseStyles) })
		defer release()

		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "fallback-upgrade-01",
			ChampionID:  145,
			Patch:       patch,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type: MayhemMsgState, Visible: true, Trigger: MayhemTriggerAppear,
				Round: 1, Rarity: MayhemRarityGold, CardCount: 3,
				GameRect: MayhemRecognizerRect{W: 1920, H: 1080},
				Slots: []MayhemRecognizerSlotState{
					{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
					{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1029},
					{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1068},
				},
			},
		})

		// 首帧 StylesReady=false 时前端隐藏流派底行，不再浪费算力计算选人期回退流派，且不把 hero.Styles 锁死！
		firstFrame, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || !firstFrame.StatsReady || firstFrame.StylesReady {
			t.Fatalf("first frame without real hero.Styles must keep StylesReady=false, got ok=%v msg=%+v", ok, firstFrame)
		}
		if firstFrame.Cards[0].StyleFit != nil || firstFrame.Cards[1].StyleFit != nil || firstFrame.Cards[2].StyleFit != nil {
			t.Fatalf("first frame with StylesReady=false should not compute unseen fallbackStyles, got %+v", firstFrame.Cards)
		}
		if !firstFrame.Cards[0].Recommended {
			t.Fatalf("first frame should recommend 3086, got %+v", firstFrame.Cards)
		}

		// 确认后台预热已正常发起拉取真实 single-augments（证明 hero.Styles 未被 fallbackStyles 锁死）。
		t21WaitChannel(t, stylesStarted, "real styles warmup request")
		hub.mu.Lock()
		cachedBeforeReal := hub.inGameHeroCache[145]
		hub.mu.Unlock()
		if cachedBeforeReal != nil {
			t.Fatalf("fallbackStyles must NOT place incomplete hero into inGameHeroCache: %+v", cachedBeforeReal)
		}

		// 放行真正流派数据 -> 自动补推新帧，StylesReady 升为 true，流派更新为真实流派（3086 命中「小蜜蜂+牙仙子」，1068 旧回退流派被清掉）！
		release()
		upgraded := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
			return msg.StylesReady && len(msg.Cards) == 3 && msg.Cards[0].StyleFit != nil
		})
		if upgraded.Cards[0].StyleFit.Name != "小蜜蜂+牙仙子" || upgraded.Cards[2].StyleFit != nil {
			t.Fatalf("real hero.Styles did not replace fallbackStyles: %+v", upgraded.Cards)
		}
		if !upgraded.Cards[0].Recommended || *upgraded.Cards[0].WinRate != *firstFrame.Cards[0].WinRate {
			t.Fatalf("real styles upgrade must preserve recommendation & winRate: got=%+v", upgraded.Cards)
		}
	})
}

func TestR327T29Rework3EngineGrayZoneFastConvergeRerollProtectAndFadeGuard(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(95001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2101, Name: "新甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2101)},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	grayZoneView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -13, 0, true)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	t.Run("StableGrayZoneConvergesWithin400msAndPreservesUnknownRetries", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮出现 -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 以 55ms 间隔连续喂停稳灰区帧：应在 5 帧（275ms <= 400ms）内收敛并发出 appear，且 pending 期间 0 次消耗 unknownRetries。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		enterTS := t0.Add(455 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: enterTS})

		convergedAtFrame := -1
		var convergedElapsed time.Duration
		for k := 1; k <= 6; k++ {
			ts := enterTS.Add(time.Duration(k) * 55 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
			if len(out.StateEvents) > 0 {
				convergedAtFrame = k
				convergedElapsed = ts.Sub(enterTS)
				if out.StateEvents[0].Trigger != MayhemTriggerAppear || out.StateEvents[0].Round != 1 {
					t.Fatalf("unexpected converged event: %+v", out.StateEvents)
				}
				break
			}
		}
		if convergedAtFrame < 4 || convergedAtFrame > 6 || convergedElapsed > 400*time.Millisecond {
			t.Fatalf("stable gray zone must converge in 4-6 frames and <=400ms, got frame=%d elapsed=%v", convergedAtFrame, convergedElapsed)
		}
		eng.mu.Lock()
		retriesAtConverge := [3]int{eng.slots[0].unknownRetries, eng.slots[1].unknownRetries, eng.slots[2].unknownRetries}
		eng.mu.Unlock()
		if retriesAtConverge != [3]int{0, 0, 0} {
			t.Fatalf("pendingRoundCheck must not consume unknownRetries, got %v", retriesAtConverge)
		}
	})

	t.Run("RerollDuringPendingDoesNotDowngradeUnrerolledReadySlotsToUnknown", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮全部 ready -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开进入灰区停稳 2 帧，使 3 槽在 pendingRoundCheck 内落成 unknown。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})

		// 点击槽 0 单槽重随（槽 1/2 保持原灰区未重随）：Reroll 帧里槽 0 进入 loading，未重随的槽 1/2 必须恢复原 ready(1102/1103)，绝不退化成 unknown！
		reroll0View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2101, 1102, 1103}, map[int64][]byte{1102: sharedIcon, 1103: sharedIcon}, nil)
		reroll0View = r327CloneModifySlotROIs(reroll0View, lay3, []int{1, 2}, -13, 0, true)
		outReroll := eng.ProcessFrame(MayhemFrameInput{View: reroll0View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(720 * time.Millisecond)})
		if len(outReroll.StateEvents) != 1 || outReroll.StateEvents[0].Trigger != MayhemTriggerReroll {
			t.Fatalf("expected reroll event, got %+v", outReroll.StateEvents)
		}
		slots := outReroll.StateEvents[0].Slots
		if slots[0].Status != MayhemSlotStatusLoading {
			t.Fatalf("rerolled slot 0 should be loading, got %+v", slots[0])
		}
		if slots[1].Status != MayhemSlotStatusReady || slots[1].AugmentID != 1102 || slots[2].Status != MayhemSlotStatusReady || slots[2].AugmentID != 1103 {
			t.Fatalf("unrerolled ready slots downgraded to unknown in Reroll frame: %+v", slots)
		}
	})

	t.Run("SlowDarkeningDuplicateFadeFramesDoNotOverwriteSettledSnapshot", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮清晰稳定。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		callsAfterR1 := ocr.snapshotTotalCalls()

		// 收起前连续喂 4 帧重复的整体变暗淡出帧（相邻帧差=0 满足 curStable，但相对 settled* 整体变暗 -13）：
		// 防变暗保护必须拦截 settled* 覆写，确保挂起快照依然保留原清晰图。
		for k := 0; k < 4; k++ {
			eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160*time.Millisecond + time.Duration(k)*80*time.Millisecond)})
		}
		// 收起 2 帧 -> 再展开原清晰卡组：应直接命中 resume 保持第 1 轮且 0 额外 OCR！
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(800 * time.Millisecond)})
		outExpand := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(880 * time.Millisecond)})
		if len(outExpand.StateEvents) != 1 || outExpand.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 {
			t.Fatalf("expand after slow duplicate dark fade frames drifted: completed=%d events=%+v", eng.CompletedRounds(), outExpand.StateEvents)
		}
		if ocr.snapshotTotalCalls() != callsAfterR1 {
			t.Fatalf("settled* was polluted by slow dark fade frames: extra OCR calls=%d", ocr.snapshotTotalCalls()-callsAfterR1)
		}
	})

	t.Run("TwoOfThreeResumeKeepsGrayZoneUnchangedSlotAsOriginalReady", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮 3 槽全部 ready -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		callsAfterR1 := ocr.snapshotTotalCalls()
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开时槽 0/1 清晰匹配（2/3 resume），槽 2 仅落在灰区（图标偏移 -13 且标题清空，非明确变化）：
		// 即使 OCR 在灰区会误返回「甲卡」，槽 2 也必须沿用原 ready(1103) 且 0 额外 OCR！
		slot2GrayView := r327CloneModifySlotROIs(r1View, lay3, []int{2}, -13, 0, true)
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "甲卡"})
		eng.ProcessFrame(MayhemFrameInput{View: slot2GrayView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outResume := eng.ProcessFrame(MayhemFrameInput{View: slot2GrayView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if len(outResume.StateEvents) != 1 || outResume.StateEvents[0].Round != 1 {
			t.Fatalf("expected 2/3 resume round 1, got %+v", outResume.StateEvents)
		}
		if got := outResume.StateEvents[0].Slots[2]; got.Status != MayhemSlotStatusReady || got.AugmentID != 1103 {
			t.Fatalf("2/3 resume gray-zone slot 2 must retain original ready(1103), got %+v", got)
		}
		if ocr.snapshotTotalCalls() != callsAfterR1 {
			t.Fatalf("2/3 resume gray-zone slot 2 should trigger 0 extra OCR calls, got delta=%d", ocr.snapshotTotalCalls()-callsAfterR1)
		}
	})
}

// 下面三个用例为 Engine -> Hub 端到端回归：分别独立验证「收起/展开」「重随」「换轮」。

func newR327Rework3E2EHarness(t *testing.T, gameHash string, hero *mayhemInGameHeroData, catalog []MayhemCatalogEntry) (
	*MayhemRecognizerEngine, *r327ScriptedSlotOCR, *mayhemOverlayHub, *mayhemOverlaySubscriber, func(MayhemPixelView, time.Time),
) {
	t.Helper()
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	t0 := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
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
		GameIDHash: gameHash,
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
	t.Cleanup(func() { hub.unsubscribe(sub) })

	step := func(view MayhemPixelView, ts time.Time) {
		setNow(ts)
		out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
		for _, ev := range out.StateEvents {
			a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
				GameIDHash:  gameHash,
				ChampionID:  hero.ChampionID,
				Patch:       hero.Patch,
				OverlayEmit: true,
				Settings:    settings,
				State:       ev,
			})
		}
	}
	return eng, ocr, hub, sub, step
}

func TestR327T29Rework3EndToEndEngineToHubCollapseExpand(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(81001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
	}
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{1101: "甲卡", 1102: "乙卡", 1103: "丙卡"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 100, Games: 1200},
				1102: {Tier: "S", WinRate: 0.550, PickRate: 0.08, StageRank: 3, StageTotal: 100, Games: 2000},
				1103: {Tier: "A", WinRate: 0.515, PickRate: 0.06, StageRank: 18, StageTotal: 100, Games: 1500},
			},
		},
		Styles: []MayhemStyle{
			{Kind: "topWinRate", Name: "银色核流", CoreItems: []int{3089}, Augments: []MayhemAugmentRef{{ID: 1102, Name: "乙卡", Core: true}}},
		},
	}
	eng, ocr, hub, sub, step := newR327Rework3E2EHarness(t, "e2e-collapse-01", hero, catalog)
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})

	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	step(r1View, t0)
	step(r1View, t0.Add(80*time.Millisecond))
	baseMsg, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || baseMsg.Round != 1 || !baseMsg.Cards[1].Recommended || *baseMsg.Cards[1].WinRate != 0.550 {
		t.Fatalf("unexpected baseline e2e collapse msg: ok=%v msg=%+v", ok, baseMsg)
	}
	ocrAtBase := ocr.snapshotTotalCalls()

	// 连续 3 次原生收起 -> 再展开：round、推荐、胜率、流派完全不变，0 额外 OCR，缓存保留。
	for cycle := 1; cycle <= 3; cycle++ {
		off := time.Duration(cycle) * time.Second
		step(emptyView, t0.Add(off))
		step(emptyView, t0.Add(off+80*time.Millisecond))
		_ = sub.drain()

		step(r1View, t0.Add(off+300*time.Millisecond))
		step(r1View, t0.Add(off+380*time.Millisecond))
		got, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || got.Round != 1 || eng.CompletedRounds() != 0 {
			t.Fatalf("cycle %d: round mutated: ok=%v round=%d completed=%d", cycle, ok, got.Round, eng.CompletedRounds())
		}
		if !reflect.DeepEqual(got.Cards, baseMsg.Cards) {
			t.Fatalf("cycle %d: cards drifted after collapse/expand:\ngot:  %+v\nwant: %+v", cycle, got.Cards, baseMsg.Cards)
		}
		if ocr.snapshotTotalCalls() != ocrAtBase {
			t.Fatalf("cycle %d: unexpected extra OCR calls: got=%d base=%d", cycle, ocr.snapshotTotalCalls(), ocrAtBase)
		}
		hub.mu.Lock()
		memoCount := len(hub.inGameMemoCache)
		hub.mu.Unlock()
		if memoCount != 1 {
			t.Fatalf("cycle %d: expected single memo cache hit retained, got %d", cycle, memoCount)
		}
	}
}

func TestR327T29Rework3EndToEndEngineToHubReroll(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 16, 10, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
		{ID: 1203, Name: "新丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1203)},
	}
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{1101: "甲卡", 1102: "乙卡", 1103: "丙卡", 1203: "新丙"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, StageRank: 40, StageTotal: 100, Games: 1200},
				1102: {Tier: "A", WinRate: 0.525, StageRank: 15, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.480, StageRank: 55, StageTotal: 100, Games: 1100},
				1203: {Tier: "OP", WinRate: 0.578, StageRank: 1, StageTotal: 100, Games: 2300},
			},
		},
		Styles: []MayhemStyle{},
	}
	eng, ocr, _, sub, step := newR327Rework3E2EHarness(t, "e2e-reroll-01", hero, catalog)
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})

	r1View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
	smokeView := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 91003}, nil, nil)
	rerolledView := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1203}, nil, nil)

	step(r1View, t0)
	step(r1View, t0.Add(80*time.Millisecond))
	m1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1.Round != 1 || !m1.Cards[1].Recommended {
		t.Fatalf("unexpected initial round 1: ok=%v msg=%+v", ok, m1)
	}

	// 单槽重随清旧帧：槽 2 立刻进入 loading，槽 0/1 保留胜率但按 D9 整组不亮推荐，轮次仍为 1。
	step(smokeView, t0.Add(160*time.Millisecond))
	mClear, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mClear.Round != 1 || mClear.Cards[2].Status != MayhemSlotStatusLoading {
		t.Fatalf("expected slot 2 loading on reroll clear: ok=%v msg=%+v", ok, mClear)
	}
	if mClear.Cards[0].Recommended || mClear.Cards[1].Recommended || mClear.Cards[2].Recommended {
		t.Fatalf("D9: reroll loading frame must suppress recommended badge: %+v", mClear.Cards)
	}
	if *mClear.Cards[0].WinRate != 0.490 || *mClear.Cards[1].WinRate != 0.525 {
		t.Fatalf("unrerolled slots must keep stats during reroll: %+v", mClear.Cards)
	}

	// 新卡 1203 停稳 2 帧后出新：仅槽 2 更新为 1203，轮次仍为 1，全部 ready 后推荐切至槽 2（57.8%）。
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "新丙"})
	step(rerolledView, t0.Add(240*time.Millisecond))
	step(rerolledView, t0.Add(320*time.Millisecond))
	step(rerolledView, t0.Add(400*time.Millisecond))
	mDone, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || mDone.Round != 1 || eng.CompletedRounds() != 0 {
		t.Fatalf("reroll completion drifted round: ok=%v round=%d completed=%d", ok, mDone.Round, eng.CompletedRounds())
	}
	if mDone.Cards[0].AugmentID != 1101 || mDone.Cards[1].AugmentID != 1102 || mDone.Cards[2].AugmentID != 1203 {
		t.Fatalf("unexpected cards after reroll: %+v", mDone.Cards)
	}
	if !mDone.Cards[2].Recommended || mDone.Cards[1].Recommended || *mDone.Cards[2].WinRate != 0.578 {
		t.Fatalf("expected slot 2 (1203 57.8%%) recommended after reroll: %+v", mDone.Cards)
	}
}

func TestR327T29Rework3EndToEndEngineToHubRoundTransition(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 16, 20, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "轮一甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "轮一乙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "轮一丙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1103)},
		{ID: 2101, Name: "轮二甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2101)},
		{ID: 2102, Name: "轮二乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2102)},
		{ID: 2103, Name: "轮二丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2103)},
		{ID: 3001, Name: "轮三新", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(3001)},
	}
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1101: "轮一甲", 1102: "轮一乙", 1103: "轮一丙",
			2101: "轮二甲", 2102: "轮二乙", 2103: "轮二丙",
			3001: "轮三新",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "S", WinRate: 0.555, StageRank: 3, StageTotal: 100, Games: 1800},
				1102: {Tier: "B", WinRate: 0.485, StageRank: 50, StageTotal: 100, Games: 1400},
				1103: {Tier: "B", WinRate: 0.470, StageRank: 70, StageTotal: 100, Games: 1200},
			},
			2: {
				2101: {Tier: "B", WinRate: 0.490, StageRank: 45, StageTotal: 100, Games: 1500},
				2102: {Tier: "OP", WinRate: 0.582, StageRank: 1, StageTotal: 100, Games: 2600},
				2103: {Tier: "A", WinRate: 0.518, StageRank: 16, StageTotal: 100, Games: 1700},
			},
			3: {
				1101: {Tier: "B", WinRate: 0.478, StageRank: 60, StageTotal: 100, Games: 1900},
				1102: {Tier: "OP", WinRate: 0.576, StageRank: 1, StageTotal: 100, Games: 2200},
				3001: {Tier: "A", WinRate: 0.512, StageRank: 24, StageTotal: 100, Games: 1400},
			},
		},
		Styles: []MayhemStyle{},
	}
	eng, ocr, _, sub, step := newR327Rework3E2EHarness(t, "e2e-transition-01", hero, catalog)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	// 第 1 轮（银）：[1101, 1102, 1103] -> Round 1，推荐 1101 (55.5%)。
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "轮一甲", 1: "轮一乙", 2: "轮一丙"})
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)
	step(r1View, t0)
	step(r1View, t0.Add(80*time.Millisecond))
	m1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1.Round != 1 || !m1.Cards[0].Recommended || *m1.Cards[0].WinRate != 0.555 {
		t.Fatalf("round 1 mismatch: ok=%v msg=%+v", ok, m1)
	}

	// 选完关闭 -> 第 2 轮（金）：[2101, 2102, 2103] -> Round 2，推荐 2102 (58.2%)。
	step(emptyView, t0.Add(200*time.Millisecond))
	step(emptyView, t0.Add(280*time.Millisecond))
	_ = sub.drain()
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "轮二甲", 1: "轮二乙", 2: "轮二丙"})
	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2101, 2102, 2103}, nil, nil)
	step(r2View, t0.Add(500*time.Millisecond))
	step(r2View, t0.Add(580*time.Millisecond))
	m2, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m2.Round != 2 || eng.CompletedRounds() != 1 || !m2.Cards[1].Recommended || *m2.Cards[1].WinRate != 0.582 {
		t.Fatalf("round 2 transition failed: ok=%v completed=%d msg=%+v", ok, eng.CompletedRounds(), m2)
	}

	// 选完关闭 -> 第 3 轮（银）：[1102, 1101, 3001]（碰巧包含第 1 轮未选走的 2 张卡且顺位互换！）
	// 必须推进到 Round 3 并按 Stage 3 推荐 1102 (57.6%)，绝不拉回第 1 轮！
	step(emptyView, t0.Add(800*time.Millisecond))
	step(emptyView, t0.Add(880*time.Millisecond))
	_ = sub.drain()
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "轮一乙", 1: "轮一甲", 2: "轮三新"})
	r3View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1102, 1101, 3001}, nil, nil)
	step(r3View, t0.Add(1100*time.Millisecond))
	step(r3View, t0.Add(1180*time.Millisecond))
	m3, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m3.Round != 3 || eng.CompletedRounds() != 2 || !m3.Cards[0].Recommended || *m3.Cards[0].WinRate != 0.576 {
		t.Fatalf("round 3 overlapping round 1 failed: ok=%v completed=%d msg=%+v", ok, eng.CompletedRounds(), m3)
	}
}
