package main

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

// R327 T29 返工 6 专项回归测试：
// 1. 一般问题 #1：卡组可见期非 Reroll 识别纠正（槽位有效 ID 变化）同步更新 tracker.slotIDs/deckIDs，
//    id 为 0 时不清零已有值；纠错后收起再展开轮次不变、推荐不变；
// 2. 一般问题 #2：活跃期卡数在 3<->4 变化时，引擎 appearEmitted=true 先补发 emitDisappearState() 再重入；
//    Hub 将 cur.cardCount != cardCount 判定提到 !cur.softHidden 与 len(cur.deckIDs)==0 之前；
// 3. 建议 #3：卡组可见时（无 Visible:false）同一事件有 >=2 个槽同时换为不同有效 ID（>=1000）或经引擎
//    multiSlotSurge 推全槽 Reroll 清旧再出新卡，按新一轮（cur.round+1）处理；单槽重随仍保持本轮。

func TestR327T29Rework6VisibleCorrectionSyncsTrackerAndCollapseExpandKeepsRound(t *testing.T) {
	hero := newR327Rework5TestHero()

	t.Run("VisibleCorrectionSyncsAndCollapseExpandKeepsRoundAndRec", func(t *testing.T) {
		_, hub, _, heroLoads, push, disappear := newR327Rework5HubHarness(t, hero)

		// 第 1 轮首次识别出 [1101, 1102, 1103]（槽 2 误识为 1103，当前推荐槽 0：1101 55.5%）。
		mInit := push("rework6-corr-1", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mInit.Round != 1 || !mInit.Cards[0].Recommended {
			t.Fatalf("init round 1 mismatch: %+v", mInit)
		}

		// 可见期非 Reroll 纠错：槽 2 从误识 1103 纠正为 1203（58.5% 接管推荐），轮次保持 1，追踪器同步更新。
		mCorr := push("rework6-corr-1", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if mCorr.Round != 1 || mCorr.Cards[2].AugmentID != 1203 || !mCorr.Cards[2].Recommended || mCorr.Cards[0].Recommended {
			t.Fatalf("visible correction mismatch: round=%d cards=%+v", mCorr.Round, mCorr.Cards)
		}
		hub.mu.Lock()
		gotSlots := append([]int64(nil), hub.inGameCurrentRound.slotIDs...)
		gotDeck := append([]int64(nil), hub.inGameCurrentRound.deckIDs...)
		hub.mu.Unlock()
		wantSlots := []int64{1101, 1102, 1203}
		if !reflect.DeepEqual(gotSlots, wantSlots) || !reflect.DeepEqual(gotDeck, wantSlots) {
			t.Fatalf("tracker must sync corrected slotIDs/deckIDs: got slots=%v deck=%v want=%v", gotSlots, gotDeck, wantSlots)
		}

		// 穿插非 Reroll 的瞬态 loading/unknown（ID=0）：不得将追踪器已有有效 ID 清零。
		mZero := push("rework6-corr-1", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mZero.Round != 1 {
			t.Fatalf("transient zero IDs must keep round 1, got %d", mZero.Round)
		}
		assertNoCardRecommended(t, "rework6-corr-zero", mZero.Cards)
		hub.mu.Lock()
		slotsAfterZero := append([]int64(nil), hub.inGameCurrentRound.slotIDs...)
		deckAfterZero := append([]int64(nil), hub.inGameCurrentRound.deckIDs...)
		hub.mu.Unlock()
		if !reflect.DeepEqual(slotsAfterZero, wantSlots) || !reflect.DeepEqual(deckAfterZero, wantSlots) {
			t.Fatalf("zero IDs must NOT clear tracker slotIDs/deckIDs: got slots=%v deck=%v want=%v", slotsAfterZero, deckAfterZero, wantSlots)
		}

		// 纠错后收起，再分批展开 [1101, 1102, 1203]：轮次保持 1、推荐不变、命中缓存。
		loadsBefore := heroLoads.Load()
		disappear("rework6-corr-1")
		e1 := push("rework6-corr-1", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		e2 := push("rework6-corr-1", 2, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		e3 := push("rework6-corr-1", 2, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if e1.Round != 1 || e2.Round != 1 || e3.Round != 1 {
			t.Fatalf("collapse+expand after correction must keep round 1, got %d,%d,%d", e1.Round, e2.Round, e3.Round)
		}
		if !reflect.DeepEqual(e3.Cards, mCorr.Cards) || !e3.Cards[2].Recommended {
			t.Fatalf("collapse+expand after correction drifted:\ngot:  %+v\nwant: %+v", e3.Cards, mCorr.Cards)
		}
		if heroLoads.Load() != loadsBefore {
			t.Fatalf("cached expand should not reload hero: before=%d after=%d", loadsBefore, heroLoads.Load())
		}
	})

	t.Run("VisibleTransientMisrecThenRestoreDoesNotStick", func(t *testing.T) {
		_, _, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		mInit := push("rework6-jitter-1", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		// 单帧抖动误识槽 2 为 1203，再恢复为真卡 1103。
		_ = push("rework6-jitter-1", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		mBack := push("rework6-jitter-1", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mBack.Round != 1 || !reflect.DeepEqual(mBack.Cards, mInit.Cards) {
			t.Fatalf("restore after transient jitter failed: round=%d cards=%+v", mBack.Round, mBack.Cards)
		}

		// 收起再展开原卡组 [1101, 1102, 1103]：轮次保持 1，推荐不变。
		disappear("rework6-jitter-1")
		mExpand := push("rework6-jitter-1", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mExpand.Round != 1 || !reflect.DeepEqual(mExpand.Cards, mInit.Cards) {
			t.Fatalf("expand after jitter recovery must keep round 1 identically: round=%d cards=%+v", mExpand.Round, mExpand.Cards)
		}
	})
}

func TestR327T29Rework6CardCountChangeEngineAndHub(t *testing.T) {
	hero := newR327Rework5TestHero()

	t.Run("EngineActiveCardCount3To4And4To3EmitsDisappearBeforeAppear", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "旧卡甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "旧卡乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "旧卡丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 2004, Name: "二轮新丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2004)},
			{ID: 3001, Name: "三轮新丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(3001)},
		}
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, nil)
		settings := MayhemRecognizerSettings{AugmentCards: true}
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &settings})

		t0 := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)
		v3 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
		v4 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103, 2004}, nil, nil)
		v3Next := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 3001}, nil, nil)

		// 第 1 轮 3 卡进入活跃期（appearEmitted=true）。
		eng.ProcessFrame(MayhemFrameInput{View: v3, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		out3 := eng.ProcessFrame(MayhemFrameInput{View: v3, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(out3.StateEvents) != 1 || !out3.StateEvents[0].Visible || out3.StateEvents[0].CardCount != 3 || out3.StateEvents[0].Round != 1 {
			t.Fatalf("expected 3-card appear round 1, got %+v", out3.StateEvents)
		}

		// 活跃期无消失直接变 4 卡：必须先补发 disappear（Visible:false），再以 4 卡重入发 appear（Round:2）。
		out3to4 := eng.ProcessFrame(MayhemFrameInput{View: v4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		if len(out3to4.StateEvents) != 2 {
			t.Fatalf("expected [disappear, appear] on 3->4 switch, got %+v", out3to4.StateEvents)
		}
		if out3to4.StateEvents[0].Visible || out3to4.StateEvents[0].Trigger != MayhemTriggerDisappear {
			t.Fatalf("first event on 3->4 switch must be disappear, got %+v", out3to4.StateEvents[0])
		}
		if !out3to4.StateEvents[1].Visible || out3to4.StateEvents[1].Trigger != MayhemTriggerAppear || out3to4.StateEvents[1].CardCount != 4 || out3to4.StateEvents[1].Round != 2 {
			t.Fatalf("second event on 3->4 switch must be 4-card appear round 2, got %+v", out3to4.StateEvents[1])
		}

		// 活跃期无消失再直接变回 3 卡：同样先补发 disappear，再以 3 卡重入发 appear（Round:3）。
		out4to3 := eng.ProcessFrame(MayhemFrameInput{View: v3Next, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		if len(out4to3.StateEvents) != 2 {
			t.Fatalf("expected [disappear, appear] on 4->3 switch, got %+v", out4to3.StateEvents)
		}
		if out4to3.StateEvents[0].Visible || out4to3.StateEvents[0].Trigger != MayhemTriggerDisappear {
			t.Fatalf("first event on 4->3 switch must be disappear, got %+v", out4to3.StateEvents[0])
		}
		if !out4to3.StateEvents[1].Visible || out4to3.StateEvents[1].Trigger != MayhemTriggerAppear || out4to3.StateEvents[1].CardCount != 3 || out4to3.StateEvents[1].Round != 3 {
			t.Fatalf("second event on 4->3 switch must be 3-card appear round 3, got %+v", out4to3.StateEvents[1])
		}
	})

	t.Run("EnginePendingRoundCheckCardCountChangeSkipsExtraDisappear", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "旧卡甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "旧卡乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "旧卡丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 2004, Name: "二轮新丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2004)},
		}
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, nil)
		settings := MayhemRecognizerSettings{AugmentCards: true}
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &settings})

		t0 := time.Date(2026, 12, 13, 4, 10, 0, 0, time.UTC)
		emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRarityGold, false, true)
		v3 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
		// 构造灰区模糊 3 卡帧使入场进入 pendingRoundCheck（appearEmitted=false）。
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		v3Gray := r327CloneModifySlotROIs(v3, lay3, []int{0, 1, 2}, -14, 0, true)
		v4 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103, 2004}, nil, nil)

		eng.ProcessFrame(MayhemFrameInput{View: v3, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: v3, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		// 消失挂起第 1 轮。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		// 灰区 3 卡进入 active 但处于 pendingRoundCheck（appearEmitted=false）。
		eng.ProcessFrame(MayhemFrameInput{View: v3Gray, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		outPend := eng.ProcessFrame(MayhemFrameInput{View: v3Gray, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		if len(outPend.StateEvents) != 0 {
			t.Fatalf("expected pendingRoundCheck to suppress appear (appearEmitted=false), got %+v", outPend.StateEvents)
		}

		// appearEmitted 为假时切到 4 卡：不应补发多余 disappear，只发 1 条 4 卡 appear（Round:2）。
		out4 := eng.ProcessFrame(MayhemFrameInput{View: v4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if len(out4.StateEvents) != 1 || !out4.StateEvents[0].Visible || out4.StateEvents[0].Trigger != MayhemTriggerAppear || out4.StateEvents[0].CardCount != 4 || out4.StateEvents[0].Round != 2 {
			t.Fatalf("expected single 4-card appear round 2 without extra disappear when appearEmitted=false, got %+v", out4.StateEvents)
		}
	})

	t.Run("HubActiveAndEmptyDeckCardCountChangeAdvancesRound", func(t *testing.T) {
		_, hub, _, _, push, disappear := newR327Rework5HubHarness(t, hero)

		// 1. 可见态（!softHidden）无 Visible:false 直接 3 卡 -> 4 卡 -> 3 卡（全旧卡子集），每次卡数变化均按新一轮处理。
		m1 := push("rework6-cc-active", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if m1.Round != 1 {
			t.Fatalf("init round mismatch: %d", m1.Round)
		}

		m2 := push("rework6-cc-active", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if m2.Round != 2 || !m2.Cards[3].Recommended || *m2.Cards[3].WinRate != 0.596 {
			t.Fatalf("visible 3->4 switch without disappear must advance to round 2 (Stages[2]), got round=%d cards=%+v", m2.Round, m2.Cards)
		}
		hub.mu.Lock()
		cc2, slots2 := hub.inGameCurrentRound.cardCount, len(hub.inGameCurrentRound.slotIDs)
		hub.mu.Unlock()
		if cc2 != 4 || slots2 != 4 {
			t.Fatalf("tracker must update to 4 cards after 3->4 switch, got cardCount=%d slots=%d", cc2, slots2)
		}

		m3 := push("rework6-cc-active", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if m3.Round != 3 || !m3.Cards[0].Recommended || *m3.Cards[0].WinRate != 0.530 {
			t.Fatalf("visible 4->3 subset switch without disappear must advance to round 3 (Stages[3]), got round=%d cards=%+v", m3.Round, m3.Cards)
		}

		// 2. 旧轮全 unknown（len(cur.deckIDs) == 0）后软隐藏再切卡数（3 -> 4）：同样因卡数变化立刻判新一轮 Round=2。
		mEmpty1 := push("rework6-cc-empty", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusUnknown},
			{Slot: 1, Status: MayhemSlotStatusUnknown},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if mEmpty1.Round != 1 {
			t.Fatalf("empty deck round 1 mismatch: %d", mEmpty1.Round)
		}
		disappear("rework6-cc-empty")
		mEmpty2 := push("rework6-cc-empty", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if mEmpty2.Round != 2 || !mEmpty2.Cards[3].Recommended || *mEmpty2.Cards[3].WinRate != 0.596 {
			t.Fatalf("cardCount change after empty deckIDs must advance to round 2, got round=%d cards=%+v", mEmpty2.Round, mEmpty2.Cards)
		}
	})

	t.Run("EndToEndEngineToHubActiveCardCountSwitch", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "旧卡甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "旧卡乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "旧卡丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 2004, Name: "二轮新丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2004)},
			{ID: 3001, Name: "三轮新丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(3001)},
		}
		t0 := time.Date(2026, 12, 13, 4, 20, 0, 0, time.UTC)
		var clockMu sync.Mutex
		curNow := t0
		getNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return curNow }
		setNow := func(ts time.Time) { clockMu.Lock(); curNow = ts; clockMu.Unlock() }

		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = getNow
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
		settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd: MayhemCmdStart, Seq: 1, GameIDHash: "rework6-e2e-cc", ChampionID: hero.ChampionID, Patch: hero.Patch, Settings: &settings,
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
					GameIDHash: "rework6-e2e-cc", ChampionID: hero.ChampionID, Patch: hero.Patch,
					OverlayEmit: true, Settings: settings, State: ev,
				})
			}
		}

		v3 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
		v4 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103, 2004}, nil, nil)
		v3Next := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 3001}, nil, nil)

		step(v3, t0)
		step(v3, t0.Add(80*time.Millisecond))
		m1, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || m1.Round != 1 || m1.CardCount != 3 || !m1.Cards[0].Recommended {
			t.Fatalf("e2e 3-card init failed: ok=%v msg=%+v", ok, m1)
		}

		step(v4, t0.Add(160*time.Millisecond))
		m2, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || m2.Round != 2 || m2.CardCount != 4 || !m2.Cards[3].Recommended || *m2.Cards[3].WinRate != 0.596 {
			t.Fatalf("e2e 3->4 switch failed: ok=%v msg=%+v", ok, m2)
		}

		step(v3Next, t0.Add(240*time.Millisecond))
		m3, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || m3.Round != 3 || m3.CardCount != 3 || !m3.Cards[2].Recommended || *m3.Cards[2].WinRate != 0.568 {
			t.Fatalf("e2e 4->3 switch failed: ok=%v msg=%+v", ok, m3)
		}
	})
}

func TestR327T29Rework6VisibleMultiSlotChangeWithoutDisappearAdvancesRound(t *testing.T) {
	hero := newR327Rework5TestHero()

	t.Run("HubVisibleTwoOrMoreSlotsChangedAdvancesRoundAndSingleSlotKeepsRound", func(t *testing.T) {
		_, _, _, _, push, _ := newR327Rework5HubHarness(t, hero)

		// 首轮分批从 0 补齐 2 个空槽：原槽为 0 不计入换卡，保持轮 1。
		r1b1 := push("rework6-multi-3c", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		r1Full := push("rework6-multi-3c", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if r1b1.Round != 1 || r1Full.Round != 1 {
			t.Fatalf("initial batch fill must stay round 1, got %d,%d", r1b1.Round, r1Full.Round)
		}

		// 只换 1 个槽（Reroll）：保持轮 1。
		mSingleRR := push("rework6-multi-3c", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if mSingleRR.Round != 1 || !mSingleRR.Cards[2].Recommended {
			t.Fatalf("single-slot reroll must keep round 1, got round=%d cards=%+v", mSingleRR.Round, mSingleRR.Cards)
		}

		// 无 Visible:false，同一事件里 2 个槽同时换成了不同的有效新 ID（即使 trigger=reroll 且 evRound=1）：判新一轮 Round=2。
		mTwoChanged := push("rework6-multi-3c", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if mTwoChanged.Round != 2 || !mTwoChanged.Cards[2].Recommended || *mTwoChanged.Cards[2].WinRate != 0.596 {
			t.Fatalf("2 slots changed to new valid IDs without disappear must advance to round 2, got round=%d cards=%+v", mTwoChanged.Round, mTwoChanged.Cards)
		}

		// 无 Visible:false，同一事件里 3 个槽同时换成了不同的有效新 ID（trigger=update 且 evRound=1）：判新一轮 Round=3。
		mAllChanged := push("rework6-multi-3c", 1, 3, MayhemTriggerUpdate, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3001},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 3004},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		if mAllChanged.Round != 3 || !mAllChanged.Cards[1].Recommended || *mAllChanged.Cards[1].WinRate != 0.571 {
			t.Fatalf("3 slots changed without disappear must advance to round 3, got round=%d cards=%+v", mAllChanged.Round, mAllChanged.Cards)
		}

		// 护栏：不同帧连续两次单槽重随（帧 1 槽 2 清旧 -> 帧 2 槽 1 清旧 -> 帧 3 两槽同时从 0 出新）不误判新一轮。
		_ = push("rework6-multi-seqrr", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})
		_ = push("rework6-multi-seqrr", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		_ = push("rework6-multi-seqrr", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		mSeqDone := push("rework6-multi-seqrr", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1204},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
		})
		if mSeqDone.Round != 1 {
			t.Fatalf("sequential single-slot rerolls on separate frames must stay round 1, got %d", mSeqDone.Round)
		}

		// 4 卡场景：只换 1 槽留轮 1，同事件换 2 槽无 Visible:false 推进轮 2。
		_ = push("rework6-multi-4c", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
		})
		m4One := push("rework6-multi-4c", 1, 4, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
		})
		m4Two := push("rework6-multi-4c", 1, 4, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if m4One.Round != 1 || m4Two.Round != 2 || !m4Two.Cards[3].Recommended {
			t.Fatalf("4c multi-slot switch failed: one=%d two=%d cards=%+v", m4One.Round, m4Two.Round, m4Two.Cards)
		}
	})

	t.Run("HubMultiSlotSurgeRerollLoadingThenNewCardsAdvancesRound", func(t *testing.T) {
		_, hub, _, _, push, _ := newR327Rework5HubHarness(t, hero)

		_ = push("rework6-surge-hub", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		})

		// 模拟引擎 multiSlotSurge 推送全槽 Reroll loading（无 Visible:false）：
		// Hub 不得抹除旧轮 deckIDs，应转为 softHidden=true 等待新卡到达。
		mClear := push("rework6-surge-hub", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusLoading},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mClear.Round != 1 {
			t.Fatalf("multi-slot reroll loading frame should stay tentative round 1, got %d", mClear.Round)
		}
		assertNoCardRecommended(t, "rework6-surge-clear", mClear.Cards)
		hub.mu.Lock()
		softAfterClear := hub.inGameCurrentRound.softHidden
		deckAfterClear := append([]int64(nil), hub.inGameCurrentRound.deckIDs...)
		hub.mu.Unlock()
		if !softAfterClear || !reflect.DeepEqual(deckAfterClear, []int64{1101, 1102, 1103}) {
			t.Fatalf("multi-slot reroll clear must preserve deckIDs and set softHidden=true: soft=%v deck=%v", softAfterClear, deckAfterClear)
		}

		// 新一轮分批出卡：先出 1 张旧卡 1101（保持 softHidden 暂定轮 1），随后新卡 2001/2004 到达立刻推进轮 2！
		mB1 := push("rework6-surge-hub", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		if mB1.Round != 1 {
			t.Fatalf("old card batch 1 after surge clear should stay tentative round 1, got %d", mB1.Round)
		}
		mR2 := push("rework6-surge-hub", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if mR2.Round != 2 || !mR2.Cards[2].Recommended || *mR2.Cards[2].WinRate != 0.596 {
			t.Fatalf("new cards after surge clear must advance to round 2 (Stages[2]), got round=%d cards=%+v", mR2.Round, mR2.Cards)
		}

		// 误报护栏：若全槽 Reroll loading 后重新识别回同一套卡组 [1101, 2001, 2004]，保持 Round=2 不误跳轮。
		_ = push("rework6-surge-hub", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusLoading},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		})
		mSame := push("rework6-surge-hub", 1, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2001},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2004},
		})
		if mSame.Round != 2 || !reflect.DeepEqual(mSame.Cards, mR2.Cards) {
			t.Fatalf("false-alarm surge clear returning same deck must keep round 2 identically: round=%d cards=%+v", mSame.Round, mSame.Cards)
		}
	})

	t.Run("EndToEndEngineMultiSlotSurgeNoDisappearAdvancesHubRound", func(t *testing.T) {
		// 真实引擎 -> Hub 端到端：选完第 1 轮立刻出现第 2 轮，中间 0 帧消失（无任何 Visible:false），
		// 引擎触发 multiSlotSurge 确认后以全槽 MayhemTriggerReroll 推送，Hub 兜底正确推进到第 2 轮。
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "旧卡甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "旧卡乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "旧卡丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 2001, Name: "二轮新丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2001)},
			{ID: 2004, Name: "二轮新丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2004)},
		}
		t0 := time.Date(2026, 12, 13, 4, 30, 0, 0, time.UTC)
		var clockMu sync.Mutex
		curNow := t0
		getNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return curNow }
		setNow := func(ts time.Time) { clockMu.Lock(); curNow = ts; clockMu.Unlock() }

		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = getNow
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
		settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd: MayhemCmdStart, Seq: 1, GameIDHash: "rework6-e2e-nodisappear", ChampionID: hero.ChampionID, Patch: hero.Patch, Settings: &settings,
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

		sawDisappear := false
		step := func(view MayhemPixelView, ts time.Time) {
			setNow(ts)
			out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
			for _, ev := range out.StateEvents {
				if !ev.Visible {
					sawDisappear = true
				}
				a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
					GameIDHash: "rework6-e2e-nodisappear", ChampionID: hero.ChampionID, Patch: hero.Patch,
					OverlayEmit: true, Settings: settings, State: ev,
				})
			}
		}

		r1View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
		r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 2001, 2004}, nil, nil)

		// 第 1 轮出现并稳定。
		step(r1View, t0)
		step(r1View, t0.Add(80*time.Millisecond))
		m1, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || m1.Round != 1 || !m1.Cards[0].Recommended {
			t.Fatalf("e2e r1 init failed: ok=%v msg=%+v", ok, m1)
		}

		// 选完立刻出现第 2 轮 [1101, 2001, 2004]（2 槽换新、无任何空白帧）：
		// 连续推进帧数跨越 multiSlotSurgeConfirmFrames(3) + RerollStableFrames(3)。
		for i := 0; i < 6; i++ {
			step(r2View, t0.Add(time.Duration(160+i*80)*time.Millisecond))
		}
		if sawDisappear {
			t.Fatal("test setup expected zero Visible:false frames between immediate consecutive rounds")
		}
		m2, ok := r327DrainLastInGameMsg(t, sub)
		if !ok || m2.Round != 2 || m2.Cards[1].AugmentID != 2001 || m2.Cards[2].AugmentID != 2004 || !m2.Cards[2].Recommended || *m2.Cards[2].WinRate != 0.596 {
			t.Fatalf("e2e immediate next round without Visible:false must advance Hub to round 2 (Stages[2]), got ok=%v msg=%+v", ok, m2)
		}
	})
}
