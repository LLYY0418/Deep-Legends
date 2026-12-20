package main

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	_ "image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type r331T13ManifestEntry struct {
	File          string `json:"file"`
	Description   string `json:"description"`
	GameW         int    `json:"gameW"`
	GameH         int    `json:"gameH"`
	CropOriginX   int    `json:"cropOriginX"`
	CropOriginY   int    `json:"cropOriginY"`
	ExpectedCards int    `json:"expectedCards"`
}

func loadR331T13Fixtures(t *testing.T) map[string]struct {
	entry r331T13ManifestEntry
	view  MayhemPixelView
} {
	t.Helper()
	baseDir := filepath.Join("testdata", "r331-t13-overlay")
	raw, err := os.ReadFile(filepath.Join(baseDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read r331-t13 manifest: %v", err)
	}
	var entries []r331T13ManifestEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("unmarshal r331-t13 manifest: %v", err)
	}
	res := make(map[string]struct {
		entry r331T13ManifestEntry
		view  MayhemPixelView
	}, len(entries))
	for _, e := range entries {
		f, err := os.Open(filepath.Join(baseDir, e.File))
		if err != nil {
			t.Fatalf("open fixture %s: %v", e.File, err)
		}
		img, _, err := image.Decode(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("decode fixture %s: %v", e.File, err)
		}
		res[e.File] = struct {
			entry r331T13ManifestEntry
			view  MayhemPixelView
		}{
			entry: e,
			view:  NewMayhemPixelViewFromImage(img, image.Pt(e.CropOriginX, e.CropOriginY)),
		}
	}
	return res
}

func TestR331T13FixtureGateRarityAndAllBlocked(t *testing.T) {
	// 1. 夹具总大小必须 < 1.5MB。
	baseDir := filepath.Join("testdata", "r331-t13-overlay")
	var totalBytes int64
	err := filepath.WalkDir(baseDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		fi, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		totalBytes += fi.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("walk r331-t13 fixtures: %v", err)
	}
	const maxBytes = 1500 * 1024
	if totalBytes >= maxBytes {
		t.Fatalf("r331-t13 fixtures too large: %d bytes (limit < %d)", totalBytes, maxBytes)
	}

	fixtures := loadR331T13Fixtures(t)
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 2. 图四：3 张白银卡，前两张上方有英雄形象及光晕 -> 必须 3/3 槽全部命中、稀有度 silver、无 Tooltip 遮挡且可走到识别。
	fig4 := fixtures["fig4_hero_glow_silver.jpg"]
	gr4 := MayhemRecognizerRect{W: fig4.entry.GameW, H: fig4.entry.GameH}
	gate4 := EvaluateMayhemGate(fig4.view, gr4, 1.0, nil, nil)
	if !gate4.Present || gate4.CardCount != 3 || gate4.SlotHits != 3 {
		t.Fatalf("fig4 expected Present=true CardCount=3 SlotHits=3, got Present=%v CardCount=%d SlotHits=%d metrics=%+v",
			gate4.Present, gate4.CardCount, gate4.SlotHits, gate4.SlotMetrics)
	}
	if gate4.Rarity != MayhemRaritySilver {
		t.Fatalf("fig4 expected rarity=silver, got %q (HSV=%.1f/%.3f/%.3f)",
			gate4.Rarity, gate4.BorderMedH, gate4.BorderMedS, gate4.BorderMedV)
	}
	for i, m := range gate4.SlotMetrics {
		if m.TooltipBlock {
			t.Fatalf("fig4 slot %d should not be TooltipBlocked", i)
		}
		vec, ok := ExtractMayhemIconVector(fig4.view, gate4.Layout.Slots[i].IconRect)
		if !ok {
			t.Fatalf("fig4 slot %d icon extract failed", i)
		}
		iconMatch := matcher.MatchIcon(vec, gate4.Rarity)
		fp := ComputeMayhemTitleFingerprint(fig4.view, gate4.Layout.Slots[i].TitleRect)
		if !fp.Valid {
			t.Fatalf("fig4 slot %d title fingerprint invalid", i)
		}
		t.Logf("fig4 slot %d: Pass=%v Top=%.1f Above=%.1f DarkMed=%.1f/%.1f LowDark=%.1f/%.1f SideMin=%.1f IconBest=%d(%.3f) TT=%v",
			i, m.Passed, m.TopSegMin, m.AboveBgLuma, m.DarkMedLuma, m.DarkMedStd,
			m.LowerDarkMedLuma, m.LowerDarkMedStd, m.SideBorderMin, iconMatch.Best.AugmentID, iconMatch.Best.Score, m.TooltipBlock)
	}

	// 3. 图五：设置页全遮挡 -> 门禁 Present=true 但全部 3 槽 TooltipBlocked=true。
	fig5 := fixtures["fig5_settings_blocked.jpg"]
	gr5 := MayhemRecognizerRect{W: fig5.entry.GameW, H: fig5.entry.GameH}
	gate5 := EvaluateMayhemGate(fig5.view, gr5, 1.0, nil, nil)
	if !gate5.Present || gate5.CardCount != 3 || !allSlotsTooltipBlocked(gate5.CardCount, gate5.TooltipBlocked) {
		t.Fatalf("fig5 expected Present=true CardCount=3 all TooltipBlocked=true, got Present=%v CardCount=%d TooltipBlocked=%v",
			gate5.Present, gate5.CardCount, gate5.TooltipBlocked)
	}
	for i, m := range gate5.SlotMetrics {
		t.Logf("fig5 slot %d: Pass=%v Top=%.1f Above=%.1f DarkMed=%.1f/%.1f LowDark=%.1f/%.1f SideMin=%.1f TT=%v",
			i, m.Passed, m.TopSegMin, m.AboveBgLuma, m.DarkMedLuma, m.DarkMedStd,
			m.LowerDarkMedLuma, m.LowerDarkMedStd, m.SideBorderMin, m.TooltipBlock)
	}

	// 4. 图七：4 张黄金卡，无形象 -> 必须 4/4 槽命中、3/3 暗间隙、稀有度 gold。
	fig7 := fixtures["fig7_4cards_gold.jpg"]
	gr7 := MayhemRecognizerRect{W: fig7.entry.GameW, H: fig7.entry.GameH}
	gate7 := EvaluateMayhemGate(fig7.view, gr7, 1.0, nil, nil)
	if !gate7.Present || gate7.CardCount != 4 || gate7.SlotHits != 4 || gate7.GapDarkHits != 3 {
		t.Fatalf("fig7 expected Present=true CardCount=4 SlotHits=4 GapDarkHits=3, got Present=%v CardCount=%d SlotHits=%d Gaps=%d",
			gate7.Present, gate7.CardCount, gate7.SlotHits, gate7.GapDarkHits)
	}
	if gate7.Rarity != MayhemRarityGold {
		t.Fatalf("fig7 expected rarity=gold, got %q", gate7.Rarity)
	}
	for i, m := range gate7.SlotMetrics {
		t.Logf("fig7 slot %d: Pass=%v Top=%.1f Above=%.1f DarkMed=%.1f/%.1f LowDark=%.1f/%.1f SideMin=%.1f TT=%v",
			i, m.Passed, m.TopSegMin, m.AboveBgLuma, m.DarkMedLuma, m.DarkMedStd,
			m.LowerDarkMedLuma, m.LowerDarkMedStd, m.SideBorderMin, m.TooltipBlock)
	}

	// 5. 图八：3 张白银卡，中间槽有英雄形象及光晕 -> 必须 3/3 槽全部命中、稀有度 silver。
	fig8 := fixtures["fig8_hero_glow_partial.jpg"]
	gr8 := MayhemRecognizerRect{W: fig8.entry.GameW, H: fig8.entry.GameH}
	gate8 := EvaluateMayhemGate(fig8.view, gr8, 1.0, nil, nil)
	if !gate8.Present || gate8.CardCount != 3 || gate8.SlotHits != 3 {
		t.Fatalf("fig8 expected Present=true CardCount=3 SlotHits=3, got Present=%v CardCount=%d SlotHits=%d",
			gate8.Present, gate8.CardCount, gate8.SlotHits)
	}
	if gate8.Rarity != MayhemRaritySilver {
		t.Fatalf("fig8 expected rarity=silver, got %q", gate8.Rarity)
	}
	for i, m := range gate8.SlotMetrics {
		t.Logf("fig8 slot %d: Pass=%v Top=%.1f Above=%.1f DarkMed=%.1f/%.1f LowDark=%.1f/%.1f SideMin=%.1f TT=%v",
			i, m.Passed, m.TopSegMin, m.AboveBgLuma, m.DarkMedLuma, m.DarkMedStd,
			m.LowerDarkMedLuma, m.LowerDarkMedStd, m.SideBorderMin, m.TooltipBlock)
	}

	// 6. 引擎整面被挡（图五）：
	// (a) 未显示过时直接输入图五 -> 不得下发任何叠加层 StateEvent（不会显示「未识别」）。
	baseNow := time.Date(2026, 12, 20, 7, 10, 0, 0, time.UTC)
	curNow := baseNow
	cfg := DefaultMayhemEngineConfig()
	cfg.Now = func() time.Time { return curNow }
	cfg.AppearConfirmFrames = 1
	cfg.MinGameTimeSec = 0

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gate4.Layout,
		titles: map[string]string{
			"0": "火狐",
			"1": "点亮他们！",
			"2": "前进时间到",
		},
	}
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &cfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		GameIDHash:  "r331-t13-allblocked",
		ChampionID:  18,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true},
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 30, Level: 3, GameMode: "KIWI"})

	for i := 0; i < 4; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fig5.view, GameRect: gr5, DPIScale: 1.0, Timestamp: curNow})
		if len(out.StateEvents) != 0 {
			t.Fatalf("fig5 before appear must emit 0 state events, got %+v", out.StateEvents)
		}
	}

	// (b) 设置页关闭，露出图四 -> 正常显示第 1 轮。
	var appeared MayhemRecognizerStateEvent
	for i := 0; i < 3; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fig4.view, GameRect: gr4, DPIScale: 1.0, Timestamp: curNow})
		for _, ev := range out.StateEvents {
			if ev.Visible {
				appeared = ev
			}
		}
	}
	if !appeared.Visible || appeared.Round != 1 || appeared.PlayerLevel != 3 {
		t.Fatalf("fig4 after fig5 should appear at round=1 level=3, got %+v", appeared)
	}
	origSlotIDs := make([]int64, len(appeared.Slots))
	for i, s := range appeared.Slots {
		origSlotIDs[i] = s.AugmentID
	}

	// (c) 已显示后再次打开设置页（图五）-> 连续达到确认帧数后必须发射隐藏事件（Visible=false），且不推进轮次、不清空已识别结果。
	var hideEvents []MayhemRecognizerStateEvent
	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		outHide := eng.ProcessFrame(MayhemFrameInput{View: fig5.view, GameRect: gr5, DPIScale: 1.0, Timestamp: curNow})
		hideEvents = append(hideEvents, outHide.StateEvents...)
	}
	if len(hideEvents) != 1 || hideEvents[0].Visible {
		t.Fatalf("opening settings over active panel must emit Visible=false hide event, got %+v", hideEvents)
	}
	// 持续遮挡后续帧不再重复发事件。
	curNow = curNow.Add(80 * time.Millisecond)
	outStillHidden := eng.ProcessFrame(MayhemFrameInput{View: fig5.view, GameRect: gr5, DPIScale: 1.0, Timestamp: curNow})
	if len(outStillHidden.StateEvents) != 0 {
		t.Fatalf("continued all-blocked frames must stay silent, got %+v", outStillHidden.StateEvents)
	}

	// (d) 关闭设置页（回到图四）-> 立即恢复原卡数据且轮次仍为 1。
	curNow = curNow.Add(80 * time.Millisecond)
	outRestore := eng.ProcessFrame(MayhemFrameInput{View: fig4.view, GameRect: gr4, DPIScale: 1.0, Timestamp: curNow})
	if len(outRestore.StateEvents) != 1 || !outRestore.StateEvents[0].Visible || outRestore.StateEvents[0].Round != 1 {
		t.Fatalf("closing settings must restore visible overlay at round=1, got %+v", outRestore.StateEvents)
	}
	for i, s := range outRestore.StateEvents[0].Slots {
		if s.AugmentID != origSlotIDs[i] {
			t.Fatalf("slot %d restored id=%d want %d", i, s.AugmentID, origSlotIDs[i])
		}
	}

	// 7. 上方明亮英雄形象覆盖 AboveBgRect（AboveBgLuma 极高导致 TopSegMin-AboveBgLuma < 42）时不得否决门禁。
	brightAboveImg := image.NewNRGBA(image.Rect(0, 0, fig4.view.Bounds.Dx(), fig4.view.Bounds.Dy()))
	copy(brightAboveImg.Pix, fig4.view.Pix)
	for _, sl := range gate4.Layout.Slots {
		r := sl.AboveBgRect.Intersect(fig4.view.Bounds)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				brightAboveImg.SetNRGBA(x-fig4.view.Bounds.Min.X, y-fig4.view.Bounds.Min.Y, color.NRGBA{235, 230, 225, 255})
			}
		}
	}
	brightAboveView := NewMayhemPixelViewFromImage(brightAboveImg, fig4.view.Bounds.Min)
	gateBrightAbove := EvaluateMayhemGate(brightAboveView, gr4, 1.0, nil, nil)
	if !gateBrightAbove.Present || gateBrightAbove.CardCount != 3 || gateBrightAbove.SlotHits != 3 {
		t.Fatalf("bright champion bust in AboveBgRect must not veto gate, got Present=%v Hits=%d metrics=%+v",
			gateBrightAbove.Present, gateBrightAbove.SlotHits, gateBrightAbove.SlotMetrics)
	}

	// 8. 单帧门禁耗时抽样（确认无明显性能回归）。
	startBench := time.Now()
	const iters = 200
	for i := 0; i < iters; i++ {
		_ = EvaluateMayhemGate(fig4.view, gr4, 1.0, nil, nil)
	}
	avgUs := float64(time.Since(startBench).Microseconds()) / float64(iters)
	t.Logf("EvaluateMayhemGate avg latency on fig4 (1280x800): %.1f us/frame", avgUs)
}

func TestR331T13Timeline0731DisplayRoundAndLevelCap(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID: 13,
		Patch:      "16.24",
		All: map[int64]mayhemInGameAugmentStat{
			2043: {Tier: "A", WinRate: 0.51, Games: 2000},
			1322: {Tier: "A", WinRate: 0.50, Games: 2000},
			1113: {Tier: "B", WinRate: 0.49, Games: 2000},
			1029: {Tier: "A", WinRate: 0.52, Games: 2000},
			1129: {Tier: "B", WinRate: 0.48, Games: 2000},
			1238: {Tier: "A", WinRate: 0.51, Games: 2000},
			1308: {Tier: "A", WinRate: 0.548, Games: 4034},
			1415: {Tier: "B", WinRate: 0.510, Games: 13000},
			1097: {Tier: "A", WinRate: 0.526, Games: 30000},
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				2043: {Tier: "A", WinRate: 0.51, StageRank: 20, StageTotal: 89, Games: 2000},
				1322: {Tier: "A", WinRate: 0.50, StageRank: 30, StageTotal: 89, Games: 2000},
				1113: {Tier: "B", WinRate: 0.49, StageRank: 40, StageTotal: 89, Games: 2000},
				1029: {Tier: "A", WinRate: 0.52, StageRank: 15, StageTotal: 89, Games: 2000},
				1129: {Tier: "B", WinRate: 0.48, StageRank: 50, StageTotal: 89, Games: 2000},
				1238: {Tier: "A", WinRate: 0.51, StageRank: 25, StageTotal: 89, Games: 2000},
			},
			2: {
				1308: {Tier: "A", WinRate: 0.548, StageRank: 16, StageTotal: 89, Games: 4034},
				1415: {Tier: "B", WinRate: 0.510, StageRank: 42, StageTotal: 89, Games: 13000},
				1097: {Tier: "A", WinRate: 0.526, StageRank: 30, StageTotal: 89, Games: 30000},
			},
			3: {
				1308: {Tier: "A", WinRate: 0.548, StageRank: 16, StageTotal: 89, Games: 4034},
				1415: {Tier: "B", WinRate: 0.510, StageRank: 42, StageTotal: 89, Games: 13000},
				1097: {Tier: "A", WinRate: 0.526, StageRank: 30, StageTotal: 89, Games: 30000},
			},
		},
	}

	a := r175App(t)
	a.configureMayhemInGameOverlay(true)
	defer a.configureMayhemInGameOverlay(false)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.75,
			ClientRect:    MayhemWindowRect{W: 2880, H: 1800},
			ClientRectDip: MayhemWindowRect{W: 1646, H: 1029},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	push := func(trigger string, round, level int, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
			GameIDHash:  "r331-0731-ryze",
			ChampionID:  13,
			Patch:       "16.24",
			PlayerLevel: level,
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:        MayhemMsgState,
				Visible:     true,
				Trigger:     trigger,
				Round:       round,
				PlayerLevel: level,
				Rarity:      MayhemRaritySilver,
				CardCount:   3,
				GameRect:    MayhemRecognizerRect{W: 2880, H: 1800},
				DPIScale:    1.75,
				Slots:       slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game overlay message")
		}
		return msg
	}

	// 07:30:55 第 1 轮（等级 3）：[2043, 1322, 1113]
	m := push(MayhemTriggerAppear, 1, 3, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2043, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1322, Confidence: 0.96},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1113, Confidence: 0.96},
	})
	if m.Round != 1 {
		t.Fatalf("07:30:55 expected round=1, got %d", m.Round)
	}

	// 07:31:10 卡组短暂消失 -> softHidden=true
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()

	// 07:31:11.769 未全部就绪过渡帧 [2043, loading, 1029]：不得推进轮次。
	m = push(MayhemTriggerAppear, 1, 3, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2043, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1029, Confidence: 0.96},
	})
	if m.Round != 1 {
		t.Fatalf("07:31:11.769 transitional frame must NOT advance round, got %d", m.Round)
	}

	// 07:31:12.161 再次消失
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()

	// 07:31:12.423 & 07:31:12.548 未全部就绪过渡帧 [1129, loading, 1029]：仍不得推进轮次。
	m = push(MayhemTriggerAppear, 1, 3, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusLoading},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1029, Confidence: 0.96},
	})
	if m.Round != 1 {
		t.Fatalf("07:31:12.423 transitional frame must stay round=1, got %d", m.Round)
	}
	m = push(MayhemTriggerUpdate, 1, 3, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1129, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1029, Confidence: 0.96},
	})
	if m.Round != 1 {
		t.Fatalf("07:31:12.548 transitional frame must stay round=1, got %d", m.Round)
	}

	// 07:31:13.952 全部就绪 [1129, 1238, 1029]，此时仍为等级 3（<7 上限 1）：显示轮次与追踪器均保持 1。
	m = push(MayhemTriggerUpdate, 1, 3, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1129, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1238, Confidence: 0.96},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1029, Confidence: 0.96},
	})
	if m.Round != 1 {
		t.Fatalf("07:31:13.952 at level 3 must be capped at round=1, got %d", m.Round)
	}
	hub.mu.Lock()
	savedRound := hub.inGameCurrentRound.round
	hub.mu.Unlock()
	if savedRound != 1 {
		t.Fatalf("tracker must save clamped round=1, got %d", savedRound)
	}

	// 07:31:18 选完第 1 轮消失
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()

	// 07:34:02.837 等级 7 第 2 轮过渡帧 [1308, loading, 1097] -> 推进到 2 后若再次闪烁过渡帧不得继续累加到 3；
	// 07:34:04.397 全部就绪 -> 显示轮次稳定为 2！
	m = push(MayhemTriggerAppear, 2, 7, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1308, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1097, Confidence: 0.96},
	})
	if m.Round != 2 {
		t.Fatalf("07:34:02.837 round 2 at level 7 expected round=2, got %d", m.Round)
	}
	m = push(MayhemTriggerUpdate, 2, 7, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1308, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1415, Confidence: 0.96},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1097, Confidence: 0.96},
	})
	if m.Round != 2 {
		t.Fatalf("07:34:04.397 round 2 at level 7 expected display round=2, got %d", m.Round)
	}

	// 迟选验证：等级 11 才选第 2 轮，绝不能被抬高到第 3 轮。
	mLate := push(MayhemTriggerUpdate, 2, 11, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1308, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1415, Confidence: 0.96},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1097, Confidence: 0.96},
	})
	if mLate.Round != 2 {
		t.Fatalf("late pick at level 11 for round 2 must NOT be raised, got %d", mLate.Round)
	}

	// 等级上限边界表测试。
	for _, tc := range []struct {
		level int
		want  int
	}{
		{0, 0},
		{3, 1},
		{6, 1},
		{7, 2},
		{10, 2},
		{11, 3},
		{14, 3},
		{15, 4},
		{18, 4},
	} {
		if got := mayhemMaxRoundForLevel(tc.level); got != tc.want {
			t.Fatalf("mayhemMaxRoundForLevel(%d)=%d want %d", tc.level, got, tc.want)
		}
	}
}

func TestR331T13Timeline0711SameDeckCollapseExpandNoRoundInflate(t *testing.T) {
	fixtures := loadR331T13Fixtures(t)
	fig7 := fixtures["fig7_4cards_gold.jpg"]
	gr7 := MayhemRecognizerRect{W: fig7.entry.GameW, H: fig7.entry.GameH}
	gate7 := EvaluateMayhemGate(fig7.view, gr7, 1.0, nil, nil)
	if !gate7.Present || gate7.CardCount != 4 {
		t.Fatalf("fig7 gate failed: %+v", gate7)
	}

	// 构造亮度微抬的同卡帧（模拟收起后 0.3s 展开时的淡入/流光亮度偏移，原始 iconMAD >= 18 但仍是同一组 4 张卡）。
	brightImg := image.NewNRGBA(image.Rect(0, 0, fig7.view.Bounds.Dx(), fig7.view.Bounds.Dy()))
	for i := 0; i < len(fig7.view.Pix); i += 4 {
		r := int(fig7.view.Pix[i]) + 28
		g := int(fig7.view.Pix[i+1]) + 28
		b := int(fig7.view.Pix[i+2]) + 28
		if r > 255 {
			r = 255
		}
		if g > 255 {
			g = 255
		}
		if b > 255 {
			b = 255
		}
		brightImg.Pix[i] = uint8(r)
		brightImg.Pix[i+1] = uint8(g)
		brightImg.Pix[i+2] = uint8(b)
		brightImg.Pix[i+3] = 255
	}
	// 仅提亮图标内部区域以精准复现 iconMAD >= 18 而门禁暗带仍通过的真机流光/悬停情形。
	shimmerImg := image.NewNRGBA(image.Rect(0, 0, fig7.view.Bounds.Dx(), fig7.view.Bounds.Dy()))
	copy(shimmerImg.Pix, fig7.view.Pix)
	for _, sl := range gate7.Layout.Slots {
		ir := sl.IconRect.Intersect(fig7.view.Bounds)
		for y := ir.Min.Y; y < ir.Max.Y; y++ {
			for x := ir.Min.X; x < ir.Max.X; x++ {
				lx := x - fig7.view.Bounds.Min.X
				ly := y - fig7.view.Bounds.Min.Y
				off := ly*shimmerImg.Stride + lx*4
				shimmerImg.Pix[off] = brightImg.Pix[off]
				shimmerImg.Pix[off+1] = brightImg.Pix[off+1]
				shimmerImg.Pix[off+2] = brightImg.Pix[off+2]
			}
		}
	}
	shimmerView := NewMayhemPixelViewFromImage(shimmerImg, fig7.view.Bounds.Min)
	blankImg := image.NewNRGBA(image.Rect(0, 0, fig7.view.Bounds.Dx(), fig7.view.Bounds.Dy()))
	for i := 0; i < len(blankImg.Pix); i += 4 {
		blankImg.Pix[i] = 45
		blankImg.Pix[i+1] = 50
		blankImg.Pix[i+2] = 60
		blankImg.Pix[i+3] = 255
	}
	blankView := NewMayhemPixelViewFromImage(blankImg, fig7.view.Bounds.Min)

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gate7.Layout,
		titles: map[string]string{
			"0": "鼓声暴起 低音轰鸣",
			"1": "王冠之重",
			"2": "屹立不倒",
			"3": "超强大脑",
		},
	}

	curNow := time.Date(2026, 12, 20, 7, 11, 13, 0, time.UTC)
	cfg := DefaultMayhemEngineConfig()
	cfg.Now = func() time.Time { return curNow }
	cfg.AppearConfirmFrames = 1
	cfg.DisappearConfirmFrames = 2
	cfg.MinGameTimeSec = 0

	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &cfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		GameIDHash:  "r331-0711-renata",
		ChampionID:  888,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true},
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 20, Level: 3, GameMode: "KIWI"})

	// 第 1 轮出现并稳态识别 4 张金卡。
	for i := 0; i < 3; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: fig7.view, GameRect: gr7, DPIScale: 1.0, Timestamp: curNow})
	}
	if eng.CurrentRound() != 1 {
		t.Fatalf("initial 4-card round expected 1, got %d", eng.CurrentRound())
	}

	// 模拟 07:11:41–07:12:24 连续 6 次收起/0.3s 后展开（交替使用带亮度偏移的同卡帧）：轮次必须始终保持 1！
	for cycle := 0; cycle < 6; cycle++ {
		for k := 0; k < 2; k++ {
			curNow = curNow.Add(80 * time.Millisecond)
			eng.ProcessFrame(MayhemFrameInput{View: blankView, GameRect: gr7, DPIScale: 1.0, Timestamp: curNow})
		}
		curNow = curNow.Add(150 * time.Millisecond)
		v := shimmerView
		if cycle%2 == 1 {
			v = fig7.view
		}
		out := eng.ProcessFrame(MayhemFrameInput{View: v, GameRect: gr7, DPIScale: 1.0, Timestamp: curNow})
		curNow = curNow.Add(80 * time.Millisecond)
		out2 := eng.ProcessFrame(MayhemFrameInput{View: v, GameRect: gr7, DPIScale: 1.0, Timestamp: curNow})
		if eng.CurrentRound() != 1 {
			t.Fatalf("cycle %d: same-deck collapse/expand must NOT inflate round, got %d (ev1=%+v ev2=%+v)",
				cycle, eng.CurrentRound(), out.StateEvents, out2.StateEvents)
		}
	}

	// 显式验证后置 ID 集合回退（即使误推进了 completedRounds，只要全部槽识别结果与挂起轮相同或最多差 1 张重随，仍必须回退）。
	eng.mu.Lock()
	eng.recordAdvancedFromSuspendedRound(mayhemSuspendedRound{
		valid:     true,
		round:     1,
		cardCount: 4,
		slots: [4]mayhemSuspendedSlot{
			{state: MayhemRecognizerSlotState{Status: MayhemSlotStatusReady, AugmentID: 3078}},
			{state: MayhemRecognizerSlotState{Status: MayhemSlotStatusReady, AugmentID: 3132}},
			{state: MayhemRecognizerSlotState{Status: MayhemSlotStatusReady, AugmentID: 3131}},
			{state: MayhemRecognizerSlotState{Status: MayhemSlotStatusReady, AugmentID: 1180}},
		},
	})
	eng.completedRounds = 1
	eng.currentRound = 2
	eng.activeCardCount = 4
	eng.slots[0].state = MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3078}
	eng.slots[1].state = MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 3132}
	eng.slots[2].state = MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 3131}
	eng.slots[3].state = MayhemRecognizerSlotState{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 9999} // 最多差 1 张重随
	rolledBack := eng.maybeRollbackMisadvancedRound()
	gotRound := eng.currentRound
	gotCompleted := eng.completedRounds
	eng.mu.Unlock()
	if !rolledBack || gotRound != 1 || gotCompleted != 0 {
		t.Fatalf("1-card reroll diff should rollback misadvanced round to 1 (completed=0), got rolledBack=%v round=%d completed=%d",
			rolledBack, gotRound, gotCompleted)
	}
}

func TestR331T13Rework1AllBlockedDisappearRestoresSuspendedRound(t *testing.T) {
	fixtures := loadR331T13Fixtures(t)
	fig4 := fixtures["fig4_hero_glow_silver.jpg"]
	fig5 := fixtures["fig5_settings_blocked.jpg"]
	fig7 := fixtures["fig7_4cards_gold.jpg"]
	gr := MayhemRecognizerRect{W: fig4.entry.GameW, H: fig4.entry.GameH}
	gate4 := EvaluateMayhemGate(fig4.view, gr, 1.0, nil, nil)
	gate7 := EvaluateMayhemGate(fig7.view, gr, 1.0, nil, nil)

	blankImg := image.NewNRGBA(image.Rect(0, 0, fig4.view.Bounds.Dx(), fig4.view.Bounds.Dy()))
	for i := 0; i < len(blankImg.Pix); i += 4 {
		blankImg.Pix[i] = 45
		blankImg.Pix[i+1] = 50
		blankImg.Pix[i+2] = 60
		blankImg.Pix[i+3] = 255
	}
	blankView := NewMayhemPixelViewFromImage(blankImg, fig4.view.Bounds.Min)

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gate4.Layout,
		titles:    map[string]string{"0": "火狐", "1": "点亮他们！", "2": "前进时间到"},
	}

	curNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cfg := DefaultMayhemEngineConfig()
	cfg.Now = func() time.Time { return curNow }
	cfg.AppearConfirmFrames = 1
	cfg.DisappearConfirmFrames = 2
	cfg.MinGameTimeSec = 0

	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &cfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		GameIDHash:  "r331-rework1",
		ChampionID:  18,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true},
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 20, Level: 3, GameMode: "KIWI"})

	// 1. 第 1 轮已展示并挂起。
	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: fig4.view, GameRect: gr, DPIScale: 1.0, Timestamp: curNow})
	}
	if eng.CurrentRound() != 1 {
		t.Fatalf("round 1 expected 1, got %d", eng.CurrentRound())
	}
	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: blankView, GameRect: gr, DPIScale: 1.0, Timestamp: curNow})
	}
	eng.mu.Lock()
	suspBefore := eng.suspended.valid && eng.suspended.round == 1
	eng.mu.Unlock()
	if !suspBefore || eng.CompletedRounds() != 0 {
		t.Fatalf("round 1 must be suspended with completed=0, susp=%v completed=%d", suspBefore, eng.CompletedRounds())
	}

	// 2. 设置页整面遮挡（fig5）下重现，触发 allBlockedHidden && !appearEmitted（且含 pendingPreSuspendedValid）。
	curNow = curNow.Add(80 * time.Millisecond)
	outBlocked := eng.ProcessFrame(MayhemFrameInput{View: fig5.view, GameRect: gr, DPIScale: 1.0, Timestamp: curNow})
	if len(outBlocked.StateEvents) != 0 {
		t.Fatalf("fig5 re-appear under settings must not emit state, got %+v", outBlocked.StateEvents)
	}
	eng.mu.Lock()
	inAllBlockedHidden := eng.allBlockedHidden && !eng.appearEmitted
	eng.mu.Unlock()
	if !inAllBlockedHidden {
		t.Fatal("expected allBlockedHidden=true and appearEmitted=false on fig5")
	}

	// 3. 面板随即消失：必须无损恢复第 1 轮挂起快照且 completedRounds 仍为 0（不永久虚增 1 轮）。
	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: blankView, GameRect: gr, DPIScale: 1.0, Timestamp: curNow})
	}
	eng.mu.Lock()
	suspAfter := eng.suspended.valid && eng.suspended.round == 1
	eng.mu.Unlock()
	if !suspAfter || eng.CompletedRounds() != 0 {
		t.Fatalf("disappear during allBlockedHidden must restore suspended round 1, susp=%v completed=%d", suspAfter, eng.CompletedRounds())
	}

	// 4. 真正第 2 轮（fig7 4 金卡）出现时，轮次必须是 2（绝不是 3）。
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 180, Level: 7, GameMode: "KIWI"})
	ocr.layout = gate7.Layout
	ocr.titles = map[string]string{"0": "鼓声暴起 低音轰鸣", "1": "王冠之重", "2": "屹立不倒", "3": "超强大脑"}
	var r2Events []MayhemRecognizerStateEvent
	for i := 0; i < 3; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fig7.view, GameRect: gr, DPIScale: 1.0, Timestamp: curNow})
		r2Events = append(r2Events, out.StateEvents...)
	}
	if eng.CurrentRound() != 2 || eng.CompletedRounds() != 1 || len(r2Events) == 0 || r2Events[len(r2Events)-1].Round != 2 {
		t.Fatalf("real round 2 after blocked disappear must be round 2 (completed=1), got current=%d completed=%d events=%+v",
			eng.CurrentRound(), eng.CompletedRounds(), r2Events)
	}
}

func TestR331T13Rework2IncompletePrevDeckAllowsEvRoundAdvance(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID: 13,
		Patch:      "16.24",
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "A", WinRate: 0.51, StageRank: 20, StageTotal: 89, Games: 2000},
				1102: {Tier: "A", WinRate: 0.50, StageRank: 30, StageTotal: 89, Games: 2000},
			},
			2: {
				2101: {Tier: "S", WinRate: 0.55, StageRank: 5, StageTotal: 89, Games: 3000},
				2102: {Tier: "A", WinRate: 0.52, StageRank: 18, StageTotal: 89, Games: 3000},
				2103: {Tier: "A", WinRate: 0.51, StageRank: 22, StageTotal: 89, Games: 3000},
			},
		},
	}

	runSub := func(t *testing.T, gameHash string, cardCount2, evRound2 int, slots2 []MayhemRecognizerSlotState, wantRound int) {
		t.Helper()
		a := r175App(t)
		a.configureMayhemInGameOverlay(true)
		defer a.configureMayhemInGameOverlay(false)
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

		push := func(trigger string, round, level, cardCount int, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
			a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
				GameIDHash:  gameHash,
				ChampionID:  13,
				Patch:       "16.24",
				PlayerLevel: level,
				OverlayEmit: true,
				Settings:    MayhemRecognizerSettings{AugmentCards: true},
				State: MayhemRecognizerStateEvent{
					Type: MayhemMsgState, Visible: true, Trigger: trigger,
					Round: round, PlayerLevel: level, Rarity: MayhemRaritySilver,
					CardCount: cardCount, GameRect: MayhemRecognizerRect{W: 1920, H: 1080}, DPIScale: 1.0,
					Slots: slots,
				},
			})
			msg, ok := r327DrainLastInGameMsg(t, sub)
			if !ok {
				t.Fatal("expected in-game message")
			}
			return msg
		}

		// 第 1 轮有一槽始终 Unknown -> cur.deckComplete == false。
		m1 := push(MayhemTriggerAppear, 1, 7, 3, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101, Confidence: 0.96},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102, Confidence: 0.96},
			{Slot: 2, Status: MayhemSlotStatusUnknown},
		})
		if m1.Round != 1 {
			t.Fatalf("round 1 expected 1, got %d", m1.Round)
		}
		a.HideMayhemInGameOverlay(false)
		_ = sub.drain()

		m2 := push(MayhemTriggerAppear, evRound2, 7, cardCount2, slots2)
		if m2.Round != wantRound {
			t.Fatalf("want display round=%d, got %d", wantRound, m2.Round)
		}
	}

	t.Run("PrevUnknown_EvRound2WithLoading_AdvancesTo2", func(t *testing.T) {
		runSub(t, "r331-rw2-a", 3, 2, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101, Confidence: 0.96},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102, Confidence: 0.96},
			{Slot: 2, Status: MayhemSlotStatusLoading},
		}, 2)
	})
	t.Run("PrevUnknown_3To4CardsEvRound2_AdvancesTo2", func(t *testing.T) {
		runSub(t, "r331-rw2-b", 4, 2, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101, Confidence: 0.96},
			{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102, Confidence: 0.96},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103, Confidence: 0.96},
			{Slot: 3, Status: MayhemSlotStatusLoading},
		}, 2)
	})
	t.Run("PrevUnknown_EvRoundNotIncreased_Stays1", func(t *testing.T) {
		runSub(t, "r331-rw2-c", 3, 1, []MayhemRecognizerSlotState{
			{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101, Confidence: 0.96},
			{Slot: 1, Status: MayhemSlotStatusLoading},
			{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2102, Confidence: 0.96},
		}, 1)
	})
}

func TestR331T13Rework3SupervisorStaleGameTickLevelDiscarded(t *testing.T) {
	a := r175App(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	a.liveClientAllGameData = func(ctx context.Context) ([]byte, int, error) {
		close(entered)
		<-release
		return []byte(`{"activePlayer":{"level":18},"gameData":{"gameMode":"KIWI","gameTime":900}}`), http.StatusOK, nil
	}

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{})
	oldInst := newRunningMayhemSubprocess(1, nil, 4, time.Now())
	newInst := newRunningMayhemSubprocess(2, nil, 4, time.Now())
	sup.mu.Lock()
	sup.activeInst = oldInst
	sup.lastKnownGameID = 1001
	sup.lastPlayerLevel = 0
	sup.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		sup.pollLiveClientGameTick(context.Background())
	}()

	// 等旧局 HTTP 请求挂住，期间模拟换局并清零等级。
	<-entered
	sup.mu.Lock()
	sup.activeInst = newInst
	sup.lastKnownGameID = 1002
	sup.lastPlayerLevel = 0
	sup.mu.Unlock()

	close(release)
	<-done

	sup.mu.RLock()
	gotLevel := sup.lastPlayerLevel
	sup.mu.RUnlock()
	if gotLevel != 0 {
		t.Fatalf("stale HTTP response from old game must be discarded, got lastPlayerLevel=%d want 0", gotLevel)
	}
	if len(oldInst.stdinCh) != 0 || len(newInst.stdinCh) != 0 {
		t.Fatalf("stale game_tick must not enqueue command to old or new inst: old=%d new=%d", len(oldInst.stdinCh), len(newInst.stdinCh))
	}
}

func TestR331T13Rework4RollbackSlotOrderedAndDuplicateSafe(t *testing.T) {
	runCase := func(t *testing.T, prevIDs, curIDs []int64, wantRollback bool) {
		t.Helper()
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, nil)
		var susp mayhemSuspendedRound
		susp.valid = true
		susp.round = 1
		susp.cardCount = len(prevIDs)
		for i, id := range prevIDs {
			susp.slots[i] = mayhemSuspendedSlot{state: MayhemRecognizerSlotState{Slot: i, Status: MayhemSlotStatusReady, AugmentID: id}}
		}
		eng.mu.Lock()
		eng.recordAdvancedFromSuspendedRound(susp)
		eng.completedRounds = 1
		eng.currentRound = 2
		eng.activeCardCount = len(curIDs)
		for i, id := range curIDs {
			eng.slots[i].state = MayhemRecognizerSlotState{Slot: i, Status: MayhemSlotStatusReady, AugmentID: id}
		}
		got := eng.maybeRollbackMisadvancedRound()
		gotRound := eng.currentRound
		eng.mu.Unlock()
		if got != wantRollback {
			t.Fatalf("prev=%v cur=%v: rollback=%v want %v (round=%d)", prevIDs, curIDs, got, wantRollback, gotRound)
		}
		if wantRollback && gotRound != 1 {
			t.Fatalf("expected round rolled back to 1, got %d", gotRound)
		}
		if !wantRollback && gotRound != 2 {
			t.Fatalf("expected round kept at 2, got %d", gotRound)
		}
	}

	t.Run("IdenticalSlots_Rollback", func(t *testing.T) {
		runCase(t, []int64{3078, 3132, 3131, 1180}, []int64{3078, 3132, 3131, 1180}, true)
	})
	t.Run("SingleSlotRerollSamePos_Rollback", func(t *testing.T) {
		runCase(t, []int64{3078, 3132, 3131, 1180}, []int64{3078, 3132, 3131, 9999}, true)
	})
	t.Run("TwoOldCardsDifferentSlots_NoRollback", func(t *testing.T) {
		runCase(t, []int64{1101, 1102, 1103}, []int64{1102, 1101, 2001}, false)
	})
	t.Run("DuplicateIDs_NoFalseRollback", func(t *testing.T) {
		runCase(t, []int64{3078, 3132, 3131, 1180}, []int64{3078, 3078, 3078, 1180}, false)
	})
}

func TestR331T13Rework5DarkLowY0AvoidsLongTitleOverlap(t *testing.T) {
	geom := DefaultMayhemGeometryTable()
	if geom.SubRegions.DarkLowY0 != 0.510 || geom.SubRegions.DarkLowY0 <= geom.SubRegions.TitleY1 {
		t.Fatalf("DarkLowY0 must be 0.510 (> TitleY1=%.4f), got %.4f", geom.SubRegions.TitleY1, geom.SubRegions.DarkLowY0)
	}
	fixtures := loadR331T13Fixtures(t)
	fig7 := fixtures["fig7_4cards_gold.jpg"]
	gr7 := MayhemRecognizerRect{W: fig7.entry.GameW, H: fig7.entry.GameH}
	gate7 := EvaluateMayhemGate(fig7.view, gr7, 1.0, nil, nil)
	if !gate7.Present || gate7.CardCount != 4 || gate7.SlotHits != 4 {
		t.Fatalf("fig7 gate failed: %+v", gate7)
	}
	// 长标题槽 0（「鼓声暴起 低音轰鸣」）下暗带不再受标题文字侵入（修前 28.6/39.3）。
	s0 := gate7.SlotMetrics[0]
	if s0.LowerDarkMedLuma > 20.0 || s0.LowerDarkMedStd > 10.0 {
		t.Fatalf("fig7 slot 0 lower dark band still polluted by long title: %.1f/%.1f", s0.LowerDarkMedLuma, s0.LowerDarkMedStd)
	}
}

// 上一轮有槽始终未识别时：同卡数分批换新轮必须推进；空槽补出新 ID 或引擎过渡帧误报不得虚增。
func TestR331T13Rework3IncompleteDeckNeedsReplacedCard(t *testing.T) {
	cases := []struct {
		name       string
		softHidden bool
		evRound    int
		slots      []int64
		want       int
	}{
		{"可见态分批换新轮", false, 2, []int64{2101, 1102, 0}, 2},
		{"隐藏后分批换新轮", true, 2, []int64{2101, 0, 0}, 2},
		{"新卡只落在空槽", false, 2, []int64{1101, 1102, 2103}, 1},
		{"同轮重现补齐空槽", true, 1, []int64{1101, 1102, 1103}, 1},
		{"过渡帧误报新轮", true, 2, []int64{0, 0, 0}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := &mayhemOverlayHub{}
			cur := &hub.inGameCurrentRound
			cur.valid, cur.gameIDHash, cur.championID, cur.round, cur.cardCount = true, "g", 13, 1, 3
			cur.slotIDs = []int64{1101, 1102, 0}
			cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
			cur.softHidden = tc.softHidden
			ready := tc.slots[0] > 0 && tc.slots[1] > 0 && tc.slots[2] > 0
			got := hub.resolveInGameEffectiveRoundLocked("g", 13, 3, tc.evRound, tc.slots,
				canonicalizeMayhemAugmentIDs(tc.slots), ready, !ready, 7)
			if got != tc.want {
				t.Fatalf("want round %d, got %d", tc.want, got)
			}
		})
	}
}
