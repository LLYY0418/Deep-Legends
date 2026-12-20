package main

import (
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loadR332FixtureView(t *testing.T, name string) (MayhemPixelView, MayhemRecognizerRect) {
	t.Helper()
	p := filepath.Join("testdata", "mayhem-r332", name)
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", p, err)
	}
	return NewMayhemPixelViewFromImage(img, image.Point{X: 160, Y: 100}), MayhemRecognizerRect{W: 1280, H: 800}
}

func TestR332T18KuaibuDiagnosticAndRegression(t *testing.T) {
	view, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	gate := EvaluateMayhemGate(view, gr, 1.0, nil, nil)
	t.Logf("gate: Present=%v CardCount=%d Rarity=%s SlotHits=%d Gaps=%d TT=%v",
		gate.Present, gate.CardCount, gate.Rarity, gate.SlotHits, gate.GapDarkHits, gate.TooltipBlocked)
	if !gate.Present || gate.CardCount != 3 {
		t.Fatalf("expected 3 cards present, got %+v", gate)
	}

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 检查词典里 2064 快步 的条目信息
	for _, entry := range catalog {
		if entry.ID == 2064 || entry.Name == "快步" {
			t.Logf("catalog entry: ID=%d Name=%q Rarity=%q IconKey=%q HasIcon=%v",
				entry.ID, entry.Name, entry.Rarity, entry.IconKey, len(entry.IconVec) > 0)
		}
	}

	slot0 := gate.Layout.Slots[0]
	t.Logf("slot0 CardRect=%v IconRect=%v TitleRect=%v SubTagRect=%v",
		slot0.CardRect, slot0.IconRect, slot0.TitleRect, slot0.SubTagRect)

	stats := analyzeMayhemOCRTitleStats(view, slot0.TitleRect)
	t.Logf("slot0 TitleStats: hasBright=%v tightOK=%v tight=%v shortWord=%v thrLo=%.1f thrHi=%.1f",
		stats.hasBright, stats.tightOK, stats.tight, stats.shortWord, stats.thrLo, stats.thrHi)

	vec, ok := ExtractMayhemIconVector(view, slot0.IconRect)
	iconRes := matcher.MatchIcon(vec, gate.Rarity)
	t.Logf("slot0 MatchIcon(ok=%v): Unique=%v FullPoolUnique=%v Best=%+v Margin=%.4f Candidates=%d",
		ok, iconRes.Unique, iconRes.FullPoolUnique, iconRes.Best, iconRes.Margin, len(iconRes.Candidates))
	for i, c := range iconRes.Candidates {
		if i < 5 {
			t.Logf("  iconCand[%d]: ID=%d Name=%q Rarity=%q Score=%.4f", i, c.AugmentID, c.Name, c.Rarity, c.Score)
		}
	}

	ocrVariants := []string{"快步", "快 步", "快步综合", "快步 综合", "[W]快步", "[W] 快步", "快歩"}
	for _, txt := range ocrVariants {
		cand, margin, textSim := matcher.MatchOCRText(txt, gate.Rarity, iconRes.Candidates)
		ocr := &fixtureSlotOCR{
			available: true,
			layout:    gate.Layout,
			titles:    map[string]string{"0": txt},
		}
		rec := matcher.RecognizeSlot(view, slot0, gate.Rarity, false, nil, ocr)
		if rec.Status != MayhemSlotStatusReady || rec.AugmentID != 2064 {
			t.Errorf("OCR=%q expected ready/2064, got status=%s id=%d reason=%s (MatchOCRText id=%d sim=%.4f margin=%.4f)",
				txt, rec.Status, rec.AugmentID, rec.Reason, cand.AugmentID, textSim, margin)
		}
	}

	// 标题完全一致且唯一时，即使图标候选集中存在其他高分相似项也不得否决。
	fakeIconCands := []MayhemMatchCandidate{
		{AugmentID: 1315, Name: "快中求稳", Rarity: MayhemRaritySilver, Score: 0.90},
	}
	candOverride, _, simOverride := matcher.MatchOCRText("快步", gate.Rarity, fakeIconCands)
	if candOverride.AugmentID != 2064 || simOverride < 0.999 {
		t.Errorf("exact unique title '快步' must override icon candidates, got id=%d sim=%.4f", candOverride.AugmentID, simOverride)
	}

	// 不得整体放宽门槛：含糊/错字/短单字仍必须拒绝。
	rejectVariants := []string{"快", "快跑", "快X", "综合", "[W]"}
	for _, txt := range rejectVariants {
		ocr := &fixtureSlotOCR{
			available: true,
			layout:    gate.Layout,
			titles:    map[string]string{"0": txt},
		}
		rec := matcher.RecognizeSlot(view, slot0, gate.Rarity, false, nil, ocr)
		if rec.Status == MayhemSlotStatusReady {
			t.Errorf("ambiguous OCR=%q must NOT match ready, got id=%d reason=%s", txt, rec.AugmentID, rec.Reason)
		}
	}
}

// buildSyntheticShopDialogFrame 构造合成「商店全盖」画面：深色低饱和面板 + 金/青直线边框盖满整个卡片组区域。
func buildSyntheticShopDialogFrame(bounds image.Rectangle, group image.Rectangle) MayhemPixelView {
	img := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	// 游戏地面底色（蓝灰冰桥纹理，避开弹窗特征）
	for y := 0; y < bounds.Dy(); y++ {
		for x := 0; x < bounds.Dx(); x++ {
			v := uint8(55 + ((x*7 + y*13) % 45))
			img.SetNRGBA(x, y, color.NRGBA{v - 15, v + 5, v + 35, 255})
		}
	}
	// 大商店面板盖住整个卡片组并向外多出 20px
	panel := image.Rect(group.Min.X-20, group.Min.Y-20, group.Max.X+20, group.Max.Y+20).Intersect(bounds)
	for y := panel.Min.Y; y < panel.Max.Y; y++ {
		for x := panel.Min.X; x < panel.Max.X; x++ {
			img.SetNRGBA(x-bounds.Min.X, y-bounds.Min.Y, color.NRGBA{14, 24, 28, 255})
		}
	}
	// 面板金色外框与内部青色水平/垂直分隔线（2px 宽，模拟真实 LOL 商店面板）
	gold := color.NRGBA{148, 122, 68, 255}
	teal := color.NRGBA{52, 118, 126, 255}
	drawH := func(y int, c color.NRGBA) {
		for dy := 0; dy < 2; dy++ {
			yy := y + dy
			if yy < panel.Min.Y || yy >= panel.Max.Y {
				continue
			}
			for x := panel.Min.X; x < panel.Max.X; x++ {
				img.SetNRGBA(x-bounds.Min.X, yy-bounds.Min.Y, c)
			}
		}
	}
	drawV := func(x int, c color.NRGBA) {
		for dx := 0; dx < 2; dx++ {
			xx := x + dx
			if xx < panel.Min.X || xx >= panel.Max.X {
				continue
			}
			for y := panel.Min.Y; y < panel.Max.Y; y++ {
				img.SetNRGBA(xx-bounds.Min.X, y-bounds.Min.Y, c)
			}
		}
	}
	drawH(panel.Min.Y+4, gold)
	drawH(panel.Min.Y+panel.Dy()/3, teal)
	drawH(panel.Min.Y+2*panel.Dy()/3, teal)
	drawH(panel.Max.Y-6, gold)
	drawV(panel.Min.X+4, gold)
	drawV(panel.Min.X+panel.Dx()/4, teal)
	drawV(panel.Max.X-6, gold)
	return NewMayhemPixelViewFromImage(img, bounds.Min)
}

// buildSettingsPanelWithoutCardsFrame 基于真实设置截图，将设置面板外侧原本露出卡片边框的区域替换为游戏地面背景，
// 模拟「设置开着时卡片已选完消失」。
func buildSettingsPanelWithoutCardsFrame(settingsView MayhemPixelView, layout MayhemPanelLayout) MayhemPixelView {
	b := settingsView.Bounds
	img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	copy(img.Pix, settingsView.Pix)

	// 真实设置面板位于三张卡中部（约左卡内 1/3 到右卡内 2/3，顶部略低于卡片顶框），
	// 将所有卡片外框（上边框整条、左卡左侧、右卡右侧、下外角）替换为带纹理的嚎哭深渊蓝灰地面。
	fillGround := func(r image.Rectangle) {
		ri := r.Intersect(b)
		for y := ri.Min.Y; y < ri.Max.Y; y++ {
			for x := ri.Min.X; x < ri.Max.X; x++ {
				v := uint8(60 + ((x*11 + y*17) % 50))
				img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{v - 18, v + 4, v + 38, 255})
			}
		}
	}
	// 上边框整条（含顶部卡片露边）
	fillGround(image.Rect(layout.GroupRect.Min.X-16, layout.GroupRect.Min.Y-16, layout.GroupRect.Max.X+16, layout.Slots[0].TopBorderRect.Max.Y+12))
	// 最左卡外侧与左边框
	first := layout.Slots[0].CardRect
	fillGround(image.Rect(first.Min.X-16, first.Min.Y-12, first.Min.X+first.Dx()/3, first.Max.Y+16))
	// 最右卡外侧与右边框
	last := layout.Slots[len(layout.Slots)-1].CardRect
	fillGround(image.Rect(last.Min.X+last.Dx()*2/3, last.Min.Y-12, last.Max.X+16, last.Max.Y+16))
	// 下外角
	fillGround(image.Rect(layout.GroupRect.Min.X-16, layout.GroupRect.Max.Y-28, layout.GroupRect.Max.X+16, layout.GroupRect.Max.Y+16))
	return NewMayhemPixelViewFromImage(img, b.Min)
}

func buildGameGroundFrame(bounds image.Rectangle) MayhemPixelView {
	img := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	for y := 0; y < bounds.Dy(); y++ {
		for x := 0; x < bounds.Dx(); x++ {
			v := uint8(58 + ((x*9 + y*15) % 48))
			img.SetNRGBA(x, y, color.NRGBA{v - 15, v + 8, v + 40, 255})
		}
	}
	return NewMayhemPixelViewFromImage(img, bounds.Min)
}

func newR332TestEngine(t *testing.T, ocr MayhemTitleOCR, startAt time.Time) (*MayhemRecognizerEngine, *time.Time) {
	t.Helper()
	curNow := startAt
	cfg := DefaultMayhemEngineConfig()
	cfg.Now = func() time.Time { return curNow }
	cfg.AppearConfirmFrames = 1
	cfg.DisappearConfirmFrames = 2
	cfg.MinGameTimeSec = 0

	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &cfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		GameIDHash:  "r332-t18-test",
		ChampionID:  910,
		OverlayEmit: true,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true},
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 25, Level: 3, GameMode: "KIWI"})
	return eng, &curNow
}

// TestR332T18SettingsOpen10sKeepVisibleAndCloseNoReplayAppear 验证：
// 1. 设置打开 10 秒（真实 settings_occluded.jpg）→ 始终显示、0 次 disappear、诊断只在变化时记一条；
// 2. 关闭设置回到原卡 → 直接延续原数据与轮次，不重播 appear；
// 3. 设置开着时卡片边框消失（选完）→ 立刻按确认帧数隐藏。
func TestR332T18SettingsOpen10sKeepVisibleAndCloseNoReplayAppear(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	if !gateGood.Present || gateGood.CardCount != 3 {
		t.Fatalf("kuaibu_gold gate expected Present=true CardCount=3, got %+v", gateGood)
	}
	gateSet := EvaluateMayhemGate(settingsView, gr, 1.0, nil, nil)
	t.Logf("settings_occluded gate: Present=%v CardCount=%d TT=%v", gateSet.Present, gateSet.CardCount, gateSet.TooltipBlocked)

	// 先验证纯函数 classifyMayhemAbsence 对真实设置截图的分类
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)
	if !ref.Valid {
		t.Fatalf("expected valid absence reference from goodView, count=%d", ref.Count)
	}
	absSet := classifyMayhemAbsence(settingsView, gateGood.Layout, &ref)
	t.Logf("classifyMayhemAbsence(settings_occluded): %+v", absSet)
	if absSet.Class != MayhemAbsenceCardsVisible {
		t.Fatalf("settings_occluded expected cardsVisible, got %+v", absSet)
	}

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}
	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 0, 0, 0, time.UTC))

	// 1. 良好帧识别 3 张卡（含 2064 快步）并发布 appear。
	var appeared MayhemRecognizerStateEvent
	for i := 0; i < 3; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if ev.Visible {
				appeared = ev
			}
		}
	}
	if !appeared.Visible || appeared.Round != 1 || appeared.Slots[0].AugmentID != 2064 {
		t.Fatalf("expected visible round 1 with slot0=2064, got %+v", appeared)
	}

	// 2. 打开设置持续 10 秒（125 帧 @ 80ms）：0 次 disappear、0 次重识别改槽、诊断只在变化时记 1 条。
	disappearCount := 0
	absenceDiagCount := 0
	for i := 0; i < 125; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				disappearCount++
			}
		}
		for _, d := range out.DiagEvents {
			if d.Event == "mayhem_absence_classified" {
				absenceDiagCount++
			}
		}
	}
	if disappearCount != 0 {
		t.Fatalf("settings open 10s must emit 0 disappear events, got %d", disappearCount)
	}
	if absenceDiagCount != 1 {
		t.Fatalf("settings open 10s must log mayhem_absence_classified only once on state change, got %d", absenceDiagCount)
	}

	// 3. 关闭设置回到同一组卡：不得重播 appear，槽位原数据与轮次 1 完好保留，诊断记 1 条 recovered。
	replayedAppear := 0
	recoveredDiag := 0
	for i := 0; i < 3; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if ev.Visible && ev.Trigger == MayhemTriggerAppear {
				replayedAppear++
			}
		}
		for _, d := range out.DiagEvents {
			if d.Event == "mayhem_absence_classified" && d.Payload["class"] == "recovered" {
				recoveredDiag++
			}
		}
	}
	if replayedAppear != 0 {
		t.Fatalf("closing settings with same cards must NOT replay appear, got %d", replayedAppear)
	}
	if recoveredDiag != 1 {
		t.Fatalf("closing settings must emit 1 recovered diag event, got %d", recoveredDiag)
	}
	if eng.CurrentRound() != 1 {
		t.Fatalf("round must remain 1 after settings open/close, got %d", eng.CurrentRound())
	}

	// 4. 再次打开设置后，设置仍开着但卡片边框消失（选完）→ 必须在确认帧数内隐藏！
	for i := 0; i < 3; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		_ = eng.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	settingsGoneView := buildSettingsPanelWithoutCardsFrame(settingsView, gateGood.Layout)
	absGone := classifyMayhemAbsence(settingsGoneView, gateGood.Layout, &ref)
	t.Logf("classifyMayhemAbsence(settings_without_cards): %+v", absGone)
	if absGone.Class != MayhemAbsenceCardsGone {
		t.Fatalf("settings panel with card borders gone must classify as cardsGone, got %+v", absGone)
	}
	hidden := false
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: settingsGoneView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				hidden = true
			}
		}
	}
	if !hidden {
		t.Fatal("when cards disappear while settings dialog remains open, overlay must hide within DisappearConfirmFrames")
	}
}

// TestR332T18ShopFullCoverHoldCapAndForceStop 验证：
// 1. 商店全盖卡片区（合成深色面板+金/青边）→ dialogCovering 保持显示；
// 2. 超过 60s 上限后按卡片消失隐藏；
// 3. 遮挡期间收到 MayhemCmdStop 强制结束信号立即隐藏。
func TestR332T18ShopFullCoverHoldCapAndForceStop(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)
	shopView := buildSyntheticShopDialogFrame(goodView.Bounds, gateGood.Layout.GroupRect)

	absShop := classifyMayhemAbsence(shopView, gateGood.Layout, &ref)
	t.Logf("classifyMayhemAbsence(shop_full_cover): %+v", absShop)
	if absShop.Class != MayhemAbsenceDialogCovering {
		t.Fatalf("synthetic full-cover shop expected dialogCovering, got %+v", absShop)
	}

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	// 子场景 A：商店全盖保持 30s 不隐藏，超过 60s 后隐藏。
	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 5, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	for sec := 0; sec < 30; sec++ {
		*curNow = curNow.Add(1 * time.Second)
		out := eng.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				t.Fatalf("shop cover at %ds must stay visible, got disappear", sec+1)
			}
		}
	}
	// 超过 60 秒上限后连续 2 帧确认隐藏。
	*curNow = curNow.Add(35 * time.Second)
	hiddenAfterCap := false
	for i := 0; i < 3; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				hiddenAfterCap = true
			}
		}
	}
	if !hiddenAfterCap {
		t.Fatal("shop full cover exceeding 60s cap must hide")
	}

	// 子场景 B：商店全盖期间收到 MayhemCmdStop（对局结束）立即生效隐藏。
	eng2, curNow2 := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 10, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow2 = curNow2.Add(80 * time.Millisecond)
		eng2.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow2})
	}
	*curNow2 = curNow2.Add(200 * time.Millisecond)
	eng2.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow2})
	stopEvs := eng2.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStop})
	if len(stopEvs) != 1 || stopEvs[0].Visible {
		t.Fatalf("MayhemCmdStop during shop cover must immediately emit disappear, got %+v", stopEvs)
	}
}

// TestR332T18NormalCollapseSpeedAndUncertainCapAndNeverRecognizedSettings 验证：
// 1. 普通收起/选完（游戏地面画面）→ 精确在 DisappearConfirmFrames（2 帧）隐藏，速度不退化；
// 2. 弱证据 uncertain → 最多保持约 400ms 后隐藏；
// 3. 从未识别过时直接打开设置 → 0 次 StateEvent（不弹未识别）。
func TestR332T18NormalCollapseSpeedAndUncertainCapAndNeverRecognizedSettings(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	groundView := buildGameGroundFrame(goodView.Bounds)

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	// 1. 普通收起/选完：第 1 帧不隐藏，第 2 帧（DisappearConfirmFrames=2）立刻隐藏。
	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 15, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	*curNow = curNow.Add(80 * time.Millisecond)
	out1 := eng.ProcessFrame(MayhemFrameInput{View: groundView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	if len(out1.StateEvents) != 0 {
		t.Fatalf("normal collapse frame 1 must wait confirm frames, got %+v", out1.StateEvents)
	}
	*curNow = curNow.Add(80 * time.Millisecond)
	out2 := eng.ProcessFrame(MayhemFrameInput{View: groundView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	if len(out2.StateEvents) != 1 || out2.StateEvents[0].Visible {
		t.Fatalf("normal collapse frame 2 must hide immediately (same speed as before), got %+v", out2.StateEvents)
	}

	// 2. 弱证据 uncertain 最多保持 400ms 后隐藏。
	engU, curNowU := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 16, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNowU = curNowU.Add(80 * time.Millisecond)
		engU.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNowU})
	}
	// 仅保留跨 2 张卡的 2 块顶框（slot 0 + slot 1）、其余改为游戏地面 → 触发 uncertain
	uncertainImg := image.NewNRGBA(image.Rect(0, 0, goodView.Bounds.Dx(), goodView.Bounds.Dy()))
	copy(uncertainImg.Pix, groundView.Pix)
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)
	for _, pIdx := range []int{0, 2} {
		if pIdx >= ref.Count {
			continue
		}
		r := ref.Patches[pIdx].rect.Intersect(goodView.Bounds)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				cr, cg, cb, _ := goodView.PixelRGB(x, y)
				uncertainImg.SetNRGBA(x-goodView.Bounds.Min.X, y-goodView.Bounds.Min.Y, color.NRGBA{cr, cg, cb, 255})
			}
		}
	}
	uncertainView := NewMayhemPixelViewFromImage(uncertainImg, goodView.Bounds.Min)
	absU := classifyMayhemAbsence(uncertainView, gateGood.Layout, &ref)
	if absU.Class != MayhemAbsenceUncertain {
		t.Fatalf("expected uncertain with 2 border patches, got %+v", absU)
	}
	// 320ms 内保持可见
	for i := 0; i < 4; i++ {
		*curNowU = curNowU.Add(80 * time.Millisecond)
		out := engU.ProcessFrame(MayhemFrameInput{View: uncertainView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNowU})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				t.Fatalf("uncertain frame %d (<=400ms) should still hold", i)
			}
		}
	}
	// 超过 400ms 后按卡片消失隐藏
	hiddenU := false
	for i := 0; i < 4; i++ {
		*curNowU = curNowU.Add(120 * time.Millisecond)
		out := engU.ProcessFrame(MayhemFrameInput{View: uncertainView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNowU})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				hiddenU = true
			}
		}
	}
	if !hiddenU {
		t.Fatal("uncertain exceeding 400ms cap must hide")
	}

	// 3. 从未识别过时打开设置 → 不弹任何未识别卡。
	engNever, curNowN := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 21, 18, 0, 0, time.UTC))
	for i := 0; i < 10; i++ {
		*curNowN = curNowN.Add(80 * time.Millisecond)
		out := engNever.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNowN})
		if len(out.StateEvents) != 0 {
			t.Fatalf("opening settings before any recognized round must emit 0 state events, got %+v", out.StateEvents)
		}
	}
}

// TestR332T18AbsenceClassifierLatencyBench 采样验证 classifyMayhemAbsence 单帧耗时。
func TestR332T18AbsenceClassifierLatencyBench(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)
	shopView := buildSyntheticShopDialogFrame(goodView.Bounds, gateGood.Layout.GroupRect)

	const iters = 300
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		_ = classifyMayhemAbsence(settingsView, gateGood.Layout, &ref)
	}
	setUs := float64(time.Since(t0).Microseconds()) / float64(iters)

	t1 := time.Now()
	for i := 0; i < iters; i++ {
		_ = classifyMayhemAbsence(shopView, gateGood.Layout, &ref)
	}
	shopUs := float64(time.Since(t1).Microseconds()) / float64(iters)
	t.Logf("classifyMayhemAbsence avg latency: settings(cardsVisible)=%.1f us/frame, shop(dialogCovering)=%.1f us/frame", setUs, shopUs)
	if setUs > 2000 || shopUs > 5000 {
		t.Fatalf("classifyMayhemAbsence too slow: settings=%.1fus shop=%.1fus", setUs, shopUs)
	}
}
