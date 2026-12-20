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

// buildDarkShopDialogFrame 按指定暗色底色 RGB 构造商店弹窗：fullCover=true 全盖卡片组，false 半盖中部（盖住 >=2 个 IconRect 但露出卡片外框）。
func buildDarkShopDialogFrame(baseView MayhemPixelView, layout MayhemPanelLayout, bg color.NRGBA, fullCover bool) MayhemPixelView {
	b := baseView.Bounds
	img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	copy(img.Pix, baseView.Pix)

	var panel image.Rectangle
	if fullCover {
		panel = image.Rect(layout.GroupRect.Min.X-20, layout.GroupRect.Min.Y-20, layout.GroupRect.Max.X+20, layout.GroupRect.Max.Y+20).Intersect(b)
	} else {
		// 半盖：从左卡内 1/4 盖到右卡内 3/4，顶部在卡片上边框之下，确保盖住至少 2 个 IconRect 且露出三卡上边框与左右外框。
		first := layout.Slots[0].CardRect
		last := layout.Slots[len(layout.Slots)-1].CardRect
		topY := layout.Slots[0].TopBorderRect.Max.Y + 4
		panel = image.Rect(first.Min.X+first.Dx()/4, topY, last.Min.X+last.Dx()*3/4, layout.GroupRect.Max.Y-12).Intersect(b)
	}
	for y := panel.Min.Y; y < panel.Max.Y; y++ {
		for x := panel.Min.X; x < panel.Max.X; x++ {
			img.SetNRGBA(x-b.Min.X, y-b.Min.Y, bg)
		}
	}
	gold := color.NRGBA{148, 122, 68, 255}
	teal := color.NRGBA{52, 118, 126, 255}
	drawH := func(y int, c color.NRGBA) {
		for dy := 0; dy < 2; dy++ {
			yy := y + dy
			if yy < panel.Min.Y || yy >= panel.Max.Y {
				continue
			}
			for x := panel.Min.X; x < panel.Max.X; x++ {
				img.SetNRGBA(x-b.Min.X, yy-b.Min.Y, c)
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
				img.SetNRGBA(xx-b.Min.X, y-b.Min.Y, c)
			}
		}
	}
	drawH(panel.Min.Y+4, gold)
	drawH(panel.Min.Y+panel.Dy()/3, teal)
	drawH(panel.Min.Y+2*panel.Dy()/3, teal)
	drawH(panel.Max.Y-6, gold)
	drawV(panel.Min.X+4, gold)
	drawV(panel.Max.X-6, gold)
	return NewMayhemPixelViewFromImage(img, b.Min)
}

// TestR332T18Rework1DarkShopFullAndHalfCoverNotMisclassifiedAsEmptyBlackBox 验证：
// 暗色商店底色（luma 8–17 几档，std<4.5）全盖与半盖盖住 >=2 个 IconRect 时，
// 不得被纯黑空框快速通道误判为 cardsGone，引擎必须持续保持叠加层可见。
func TestR332T18Rework1DarkShopFullAndHalfCoverNotMisclassifiedAsEmptyBlackBox(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)

	darkColors := []struct {
		name string
		bg   color.NRGBA
	}{
		{"luma9", color.NRGBA{8, 9, 11, 255}},
		{"luma12", color.NRGBA{10, 12, 15, 255}},
		{"luma16", color.NRGBA{14, 16, 19, 255}},
	}

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	for _, tc := range darkColors {
		t.Run(tc.name+"_fullCover", func(t *testing.T) {
			fullView := buildDarkShopDialogFrame(goodView, gateGood.Layout, tc.bg, true)
			abs := classifyMayhemAbsence(fullView, gateGood.Layout, &ref)
			if abs.Class != MayhemAbsenceDialogCovering {
				t.Fatalf("%s fullCover expected dialogCovering, got %+v", tc.name, abs)
			}
			eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 0, 0, 0, time.UTC))
			for i := 0; i < 2; i++ {
				*curNow = curNow.Add(80 * time.Millisecond)
				eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			}
			for i := 0; i < 5; i++ {
				*curNow = curNow.Add(80 * time.Millisecond)
				out := eng.ProcessFrame(MayhemFrameInput{View: fullView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
				for _, ev := range out.StateEvents {
					if !ev.Visible {
						t.Fatalf("%s fullCover frame %d falsely hid overlay", tc.name, i)
					}
				}
			}
		})

		t.Run(tc.name+"_halfCover", func(t *testing.T) {
			halfView := buildDarkShopDialogFrame(goodView, gateGood.Layout, tc.bg, false)
			abs := classifyMayhemAbsence(halfView, gateGood.Layout, &ref)
			if abs.Class != MayhemAbsenceCardsVisible {
				t.Fatalf("%s halfCover expected cardsVisible, got %+v", tc.name, abs)
			}
			eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 1, 0, 0, time.UTC))
			for i := 0; i < 2; i++ {
				*curNow = curNow.Add(80 * time.Millisecond)
				eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			}
			for i := 0; i < 5; i++ {
				*curNow = curNow.Add(80 * time.Millisecond)
				out := eng.ProcessFrame(MayhemFrameInput{View: halfView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
				for _, ev := range out.StateEvents {
					if !ev.Visible {
						t.Fatalf("%s halfCover frame %d falsely hid overlay", tc.name, i)
					}
				}
			}
		})
	}
}

// TestR332T18Rework2AllBlockedHoldClearsStreakDebounce 验证：
// allBlocked 保持期间必须清零 allBlockedStreak，之后出现单帧 cardsGone 波动不得跳过消失防抖立即隐藏。
func TestR332T18Rework2AllBlockedHoldClearsStreakDebounce(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 5, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	// 连续 6 帧全槽被挡（settings_occluded.jpg：gate.Present=true && allSlotsTooltipBlocked=true）保持显示。
	for i := 0; i < 6; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				t.Fatalf("settings hold frame %d must stay visible", i)
			}
		}
	}
	eng.mu.Lock()
	streakDuringHold := eng.allBlockedStreak
	eng.mu.Unlock()
	if streakDuringHold != 0 {
		t.Fatalf("allBlockedStreak must be reset to 0 while holding, got %d", streakDuringHold)
	}
}

// TestR332T18Rework3VisibleRoundAdvanceRefreshesAbsenceRef 验证：
// 可见期直接换轮（>=2 槽同帧换新）那一刻必须立刻作废旧 absenceRef 并重新采集新一轮参考。
func TestR332T18Rework3VisibleRoundAdvanceRefreshesAbsenceRef(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 20, 22, 10, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1103)},
		{ID: 1201, Name: "新甲卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1201)},
		{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1202)},
		{ID: 1203, Name: "新丙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1203)},
	}
	vRound1 := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)
	vRound2 := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1201, 1202, 1203}, nil, nil)

	curNow := t0
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = func() time.Time { return curNow }
	engCfg.MinGameTimeSec = 0
	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 轮次 1 稳定锁定，采集第 1 轮 absenceRef。
	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: vRound1, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
	}
	eng.mu.Lock()
	refAtRound1 := eng.absenceRefCapturedAt
	eng.mu.Unlock()
	if refAtRound1.IsZero() {
		t.Fatal("expected absenceRef captured on round 1")
	}

	// 2. 在 500ms 刷新冷却窗口内（仅隔 160ms）可见期直接换成轮次 2（3 张新卡）。
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "新甲卡", 1: "新乙卡", 2: "新丙卡"})
	for i := 0; i < 3; i++ {
		curNow = curNow.Add(50 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: vRound2, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
	}
	if eng.CurrentRound() != 2 {
		t.Fatalf("expected direct round advance to round 2, got %d", eng.CurrentRound())
	}
	eng.mu.Lock()
	refAtRound2 := eng.absenceRefCapturedAt
	refValid := eng.absenceRef.Valid
	eng.mu.Unlock()
	if !refValid || !refAtRound2.After(refAtRound1) {
		t.Fatalf("visible round advance must immediately refresh absenceRef (even within 500ms cooldown), valid=%v r1=%v r2=%v",
			refValid, refAtRound1, refAtRound2)
	}
}

// TestR332T18Rework4ShopTimeoutRecoverGateFalseSettingsRerollAndPickThenShop 验证返工第 4 项的全部新增场景：
// A. 商店全盖超过 60s 隐藏后关闭，卡仍在时能恢复显示；
// B. !gate.Present 路径用真实设置截图回归（s2-133116-gold-settings.jpg 或合成 !gate.Present 真实设置帧）；
// C. 弹窗移开后三张卡已换成新卡时按新卡重新识别、不残留旧数据；
// D. 选完后打开商店再关闭，叠加层 2 帧内消失。
func TestR332T18Rework4ShopTimeoutRecoverGateFalseSettingsRerollAndPickThenShop(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	shopView := buildDarkShopDialogFrame(goodView, gateGood.Layout, color.NRGBA{12, 14, 17, 255}, true)
	groundView := buildGameGroundFrame(goodView.Bounds)

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	// A. 商店全盖超过 60s 隐藏后关闭，卡仍在时恢复显示且不虚增轮次。
	t.Run("ShopTimeout60sThenCloseRecoversVisible", func(t *testing.T) {
		eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 15, 0, 0, time.UTC))
		for i := 0; i < 2; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		}
		// 商店全盖开始
		*curNow = curNow.Add(100 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		// 超过 60 秒后隐藏
		*curNow = curNow.Add(62 * time.Second)
		hid := false
		for i := 0; i < 3; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			for _, ev := range out.StateEvents {
				if !ev.Visible {
					hid = true
				}
			}
		}
		if !hid {
			t.Fatal("expected hide after 60s shop cover cap")
		}
		// 关闭商店，原卡仍在 → 必须恢复显示且槽 0 仍为 2064。
		var recovered MayhemRecognizerStateEvent
		for i := 0; i < 3; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			for _, ev := range out.StateEvents {
				if ev.Visible {
					recovered = ev
				}
			}
		}
		if !recovered.Visible || recovered.Round != 1 || recovered.Slots[0].AugmentID != 2064 {
			t.Fatalf("after 60s timeout hide and shop close, cards still present must recover round=1 slot0=2064, got %+v", recovered)
		}
	})

	// B. !gate.Present 路径用真实设置截图回归：构造基于真实 settings_occluded.jpg 且 gate.Present=false 的帧（将中卡和左卡顶框上方压暗/移位使门禁不通过，但上边框与左右外框仍可见）。
	t.Run("GateNotPresentRealSettingsStaysVisible", func(t *testing.T) {
		b := settingsView.Bounds
		img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		copy(img.Pix, settingsView.Pix)
		// 将真实设置截图的 3 个 IconRect 和暗带处填为高方差设置文字纹理（保持上边框和左右外框原封不动），使门禁严格判 Present=false。
		for _, sl := range gateGood.Layout.Slots {
			for _, db := range sl.DarkBandRects {
				ri := db.Intersect(b)
				for y := ri.Min.Y; y < ri.Max.Y; y++ {
					for x := ri.Min.X; x < ri.Max.X; x++ {
						if (x+y)%2 == 0 {
							img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{135, 130, 120, 255})
						} else {
							img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{25, 35, 38, 255})
						}
					}
				}
			}
			for _, ldb := range sl.LowerDarkBandRects {
				ri := ldb.Intersect(b)
				for y := ri.Min.Y; y < ri.Max.Y; y++ {
					for x := ri.Min.X; x < ri.Max.X; x++ {
						if (x+y)%2 == 0 {
							img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{135, 130, 120, 255})
						} else {
							img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{25, 35, 38, 255})
						}
					}
				}
			}
		}
		gateFalseSettings := NewMayhemPixelViewFromImage(img, b.Min)
		gCheck := EvaluateMayhemGate(gateFalseSettings, gr, 1.0, nil, nil)
		if gCheck.Present {
			t.Fatalf("expected gate.Present=false for !gate.Present settings regression, got %+v", gCheck)
		}

		eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 20, 0, 0, time.UTC))
		for i := 0; i < 2; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		}
		for i := 0; i < 15; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: gateFalseSettings, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			for _, ev := range out.StateEvents {
				if !ev.Visible {
					t.Fatalf("!gate.Present real settings frame %d must stay visible, got disappear", i)
				}
			}
		}
		// 关掉设置回到原卡：不重播 appear。
		for i := 0; i < 2; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			for _, ev := range out.StateEvents {
				if ev.Trigger == MayhemTriggerAppear {
					t.Fatalf("closing !gate.Present settings must not replay appear, got %+v", ev)
				}
			}
		}
	})

	// C. 弹窗移开后三张卡已换成新卡时，按新卡重新识别、绝不残留旧数据。
	t.Run("DialogCloseRevealsThreeNewCardsReRecognizesNoStaleData", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "甲卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "乙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "丙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 1201, Name: "新甲卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1201)},
			{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1202)},
			{ID: 1203, Name: "新丙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1203)},
		}
		vOld := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)
		vNew := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1201, 1202, 1203}, nil, nil)
		vShop := buildDarkShopDialogFrame(vOld, lay3, color.NRGBA{12, 15, 18, 255}, true)

		curNow := time.Date(2026, 12, 20, 22, 25, 0, 0, time.UTC)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = func() time.Time { return curNow }
		engCfg.MinGameTimeSec = 0
		sOCR := &r327ScriptedSlotOCR{available: true}
		sOCR.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), sOCR, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		for i := 0; i < 2; i++ {
			curNow = curNow.Add(80 * time.Millisecond)
			eng.ProcessFrame(MayhemFrameInput{View: vOld, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
		}
		// 打开商店保持显示
		for i := 0; i < 4; i++ {
			curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: vShop, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
			for _, ev := range out.StateEvents {
				if !ev.Visible {
					t.Fatal("shop cover must keep visible")
				}
			}
		}
		// 商店移开，画面已是 3 张新卡 → 必须识别为 [1201, 1202, 1203]，不残留旧卡。
		sOCR.setLayoutAndTexts(lay3, map[int]string{0: "新甲卡", 1: "新乙卡", 2: "新丙卡"})
		var lastVisible MayhemRecognizerStateEvent
		for i := 0; i < 5; i++ {
			curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: vNew, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
			for _, ev := range out.StateEvents {
				if ev.Visible {
					lastVisible = ev
				}
			}
		}
		want := [3]int64{1201, 1202, 1203}
		if !lastVisible.Visible || len(lastVisible.Slots) != 3 ||
			lastVisible.Slots[0].AugmentID != want[0] ||
			lastVisible.Slots[1].AugmentID != want[1] ||
			lastVisible.Slots[2].AugmentID != want[2] {
			t.Fatalf("after dialog closes onto 3 new cards, expected %v with no stale data, got %+v", want, lastVisible)
		}
	})

	// D. 选完后打开商店再关闭：叠加层 2 帧内消失，且商店打开/关闭期间绝不重新显示。
	t.Run("PickThenOpenAndCloseShopHidesWithin2Frames", func(t *testing.T) {
		eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 30, 0, 0, time.UTC))
		for i := 0; i < 2; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		}
		// 选完后卡片消失（2 帧游戏地面）→ 第 2 帧必须隐藏。
		*curNow = curNow.Add(80 * time.Millisecond)
		out1 := eng.ProcessFrame(MayhemFrameInput{View: groundView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		if len(out1.StateEvents) != 0 {
			t.Fatalf("frame 1 after pick should wait confirm frames, got %+v", out1.StateEvents)
		}
		*curNow = curNow.Add(80 * time.Millisecond)
		out2 := eng.ProcessFrame(MayhemFrameInput{View: groundView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		if len(out2.StateEvents) != 1 || out2.StateEvents[0].Visible {
			t.Fatalf("frame 2 after pick must hide immediately, got %+v", out2.StateEvents)
		}
		// 随后打开商店再关闭回到游戏地面 → 绝不重新弹出叠加层。
		for i := 0; i < 4; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: shopView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			if len(out.StateEvents) != 0 {
				t.Fatalf("opening shop after pick must emit 0 events, got %+v", out.StateEvents)
			}
		}
		for i := 0; i < 3; i++ {
			*curNow = curNow.Add(80 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: groundView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
			if len(out.StateEvents) != 0 {
				t.Fatalf("closing shop after pick must emit 0 events, got %+v", out.StateEvents)
			}
		}
	})
}

type r332FixtureKind string

const (
	r332FixtureHasCards       r332FixtureKind = "has_cards"
	r332FixtureNoCards        r332FixtureKind = "no_cards"
	r332FixtureDialogOccluded r332FixtureKind = "dialog_occluded"
)

func loadR325FramesByName(t *testing.T) (map[string]MayhemPixelView, map[string]MayhemRecognizerRect) {
	t.Helper()
	_, loaded := loadR325RecognizerFixtures(t)
	views := make(map[string]MayhemPixelView, len(loaded))
	rects := make(map[string]MayhemRecognizerRect, len(loaded))
	for _, fx := range loaded {
		base := filepath.Base(fx.item.File)
		views[base] = fx.view
		rects[base] = fx.item.GameRect
	}
	return views, rects
}

func loadR328FramesByName(t *testing.T) (map[string]MayhemPixelView, MayhemRecognizerRect) {
	t.Helper()
	mf, loaded := loadR328T40Fixtures(t)
	views := make(map[string]MayhemPixelView, len(loaded))
	for _, fr := range loaded {
		views[filepath.Base(fr.meta.File)] = fr.view
	}
	return views, mf.GameRect
}

func scaleViewLuma(view MayhemPixelView, factor float64) MayhemPixelView {
	b := view.Bounds
	img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := view.PixelRGB(x, y)
			scaleU8 := func(v uint8) uint8 {
				nv := int(float64(v)*factor + 0.5)
				if nv < 0 {
					return 0
				}
				if nv > 255 {
					return 255
				}
				return uint8(nv)
			}
			img.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{scaleU8(r), scaleU8(g), scaleU8(bl), 255})
		}
	}
	return NewMayhemPixelViewFromImage(img, b.Min)
}

// TestR332T18Rework2FixtureMatrix64Frames 逐张覆盖 r325(28) + r328(30) + r331(4) + r332(2) 共 64 张夹具：
// 同一段视频用最后一张识别成功的帧做参考，所有「无卡/淡残影」帧都不得判为 cardsVisible 或 dialogCovering，
// 所有「被弹窗盖住」帧必须判为 cardsVisible 或 dialogCovering。
func TestR332T18Rework2FixtureMatrix64Frames(t *testing.T) {
	r325Views, r325Rects := loadR325FramesByName(t)
	r328Views, r328Rect := loadR328FramesByName(t)
	r331Fixtures := loadR331T13Fixtures(t)
	r332Kuaibu, r332Rect := loadR332FixtureView(t, "kuaibu_gold.jpg")
	r332Settings, _ := loadR332FixtureView(t, "settings_occluded.jpg")

	type matrixRow struct {
		suite   string
		name    string
		refName string
		kind    r332FixtureKind
		view    MayhemPixelView
		refView MayhemPixelView
		rect    MayhemRecognizerRect
	}

	var rows []matrixRow
	addR325 := func(name, refName string, kind r332FixtureKind) {
		rows = append(rows, matrixRow{
			suite: "r325", name: name, refName: refName, kind: kind,
			view: r325Views[name], refView: r325Views[refName], rect: r325Rects[name],
		})
	}
	// r325 v1 (20 张，最后一张识别成功帧为 v1-019.0s-end.jpg)
	addR325("v1-000.0s-start.jpg", "v1-019.0s-end.jpg", r332FixtureNoCards)
	addR325("v1-007.5s-pre-panel.jpg", "v1-019.0s-end.jpg", r332FixtureNoCards)
	addR325("v1-007.67s-appear-0.jpg", "v1-019.0s-end.jpg", r332FixtureNoCards)
	for _, nm := range []string{
		"v1-007.7s-appear-1.jpg", "v1-007.83s-appear-mid.jpg", "v1-008.0s-appear-2.jpg",
		"v1-008.20s-tooltip-off.jpg", "v1-008.37s-tooltip-flash.jpg", "v1-009.5s-panel-stable.jpg",
		"v1-010.5s-reroll-r-start.jpg", "v1-010.7s-reroll-r-mid.jpg", "v1-010.90s-reroll-r-clear.jpg",
		"v1-011.2s-reroll-r-done.jpg", "v1-012.4s-reroll-l-start.jpg", "v1-012.6s-reroll-l-mid.jpg",
		"v1-013.2s-reroll-l-done.jpg", "v1-014.7s-reroll-m-start.jpg", "v1-014.9s-reroll-m-mid.jpg",
		"v1-015.5s-reroll-m-done.jpg", "v1-019.0s-end.jpg",
	} {
		addR325(nm, "v1-019.0s-end.jpg", r332FixtureHasCards)
	}
	// r325 v2 (8 张，最后一张识别成功帧为 v2-001.6s-pre-pick.jpg)
	addR325("v2-000.0s-panel-open.jpg", "v2-001.6s-pre-pick.jpg", r332FixtureHasCards)
	addR325("v2-001.6s-pre-pick.jpg", "v2-001.6s-pre-pick.jpg", r332FixtureHasCards)
	for _, nm := range []string{
		"v2-001.77s-pick-start.jpg", "v2-001.8s-pick-anim.jpg", "v2-002.00s-pick-fade.jpg",
		"v2-002.2s-pick-anim2.jpg", "v2-002.60s-close-end.jpg", "v2-003.0s-closed.jpg",
	} {
		addR325(nm, "v2-001.6s-pre-pick.jpg", r332FixtureNoCards)
	}

	addR328 := func(name, refName string, kind r332FixtureKind) {
		rows = append(rows, matrixRow{
			suite: "r328", name: name, refName: refName, kind: kind,
			view: r328Views[name], refView: r328Views[refName], rect: r328Rect,
		})
	}
	// r328 s1/s2 (2 张)
	addR328("s1-131314-prismatic-healthbar.jpg", "s1-131314-prismatic-healthbar.jpg", r332FixtureHasCards)
	addR328("s2-133116-gold-settings.jpg", "v3-07000ms.jpg", r332FixtureDialogOccluded)
	// r328 v1 (10 张，收起前最后一张识别成功帧 v1-00000ms.jpg)
	addR328("v1-00000ms.jpg", "v1-00000ms.jpg", r332FixtureHasCards)
	addR328("v1-00600ms.jpg", "v1-00000ms.jpg", r332FixtureNoCards)
	addR328("v1-00900ms.jpg", "v1-00000ms.jpg", r332FixtureNoCards)
	for _, nm := range []string{
		"v1-01200ms.jpg", "v1-01400ms.jpg", "v1-01500ms.jpg",
		"v1-01700ms.jpg", "v1-02000ms.jpg", "v1-03400ms.jpg", "v1-03700ms.jpg",
	} {
		addR328(nm, "v1-03700ms.jpg", r332FixtureHasCards)
	}
	// r328 v2 (8 张，棱彩卡流光)
	for _, nm := range []string{
		"v2-00000ms.jpg", "v2-01000ms.jpg", "v2-02000ms.jpg", "v2-02500ms.jpg",
		"v2-03000ms.jpg", "v2-03500ms.jpg", "v2-04000ms.jpg", "v2-06000ms.jpg",
	} {
		addR328(nm, "v2-06000ms.jpg", r332FixtureHasCards)
	}
	// r328 v3 (10 张，设置开关交替)
	for _, nm := range []string{"v3-00000ms.jpg", "v3-00600ms.jpg", "v3-03500ms.jpg", "v3-05000ms.jpg"} {
		addR328(nm, "v3-07000ms.jpg", r332FixtureDialogOccluded)
	}
	for _, nm := range []string{
		"v3-01500ms.jpg", "v3-02000ms.jpg", "v3-02500ms.jpg",
		"v3-04000ms.jpg", "v3-05500ms.jpg", "v3-07000ms.jpg",
	} {
		addR328(nm, "v3-07000ms.jpg", r332FixtureHasCards)
	}

	// r331 (4 张)
	fig4 := r331Fixtures["fig4_hero_glow_silver.jpg"]
	fig5 := r331Fixtures["fig5_settings_blocked.jpg"]
	fig7 := r331Fixtures["fig7_4cards_gold.jpg"]
	fig8 := r331Fixtures["fig8_hero_glow_partial.jpg"]
	r331Rect := MayhemRecognizerRect{W: fig4.entry.GameW, H: fig4.entry.GameH}
	rows = append(rows,
		matrixRow{suite: "r331", name: "fig4_hero_glow_silver.jpg", refName: "fig4_hero_glow_silver.jpg", kind: r332FixtureHasCards, view: fig4.view, refView: fig4.view, rect: r331Rect},
		matrixRow{suite: "r331", name: "fig5_settings_blocked.jpg", refName: "fig4_hero_glow_silver.jpg", kind: r332FixtureDialogOccluded, view: fig5.view, refView: fig4.view, rect: r331Rect},
		matrixRow{suite: "r331", name: "fig7_4cards_gold.jpg", refName: "fig7_4cards_gold.jpg", kind: r332FixtureHasCards, view: fig7.view, refView: fig7.view, rect: r331Rect},
		matrixRow{suite: "r331", name: "fig8_hero_glow_partial.jpg", refName: "fig8_hero_glow_partial.jpg", kind: r332FixtureHasCards, view: fig8.view, refView: fig8.view, rect: r331Rect},
	)
	// r332 (2 张)
	rows = append(rows,
		matrixRow{suite: "r332", name: "kuaibu_gold.jpg", refName: "kuaibu_gold.jpg", kind: r332FixtureHasCards, view: r332Kuaibu, refView: r332Kuaibu, rect: r332Rect},
		matrixRow{suite: "r332", name: "settings_occluded.jpg", refName: "kuaibu_gold.jpg", kind: r332FixtureDialogOccluded, view: r332Settings, refView: r332Kuaibu, rect: r332Rect},
	)

	if len(rows) != 64 {
		t.Fatalf("expected 64 total fixture frames, got %d", len(rows))
	}

	var cntHas, cntNo, cntDlg int
	maxMapNoCardsHits := 0
	minDialogHits := 999
	minDialogDark := 1.0
	for _, row := range rows {
		if row.view.Empty() || row.refView.Empty() {
			t.Fatalf("missing view for %s/%s (ref=%s)", row.suite, row.name, row.refName)
		}
		refGate := EvaluateMayhemGate(row.refView, row.rect, 1.0, nil, nil)
		if !refGate.Present {
			t.Fatalf("ref %s/%s gate not present", row.suite, row.refName)
		}
		ref := CaptureMayhemAbsenceReference(row.refView, refGate.Layout)
		if !ref.Valid {
			t.Fatalf("ref %s/%s absence ref invalid (count=%d)", row.suite, row.refName, ref.Count)
		}
		res := classifyMayhemAbsence(row.view, refGate.Layout, &ref)
		switch row.kind {
		case r332FixtureHasCards:
			cntHas++
		case r332FixtureNoCards:
			cntNo++
			if row.name != "v2-001.77s-pick-start.jpg" && row.name != "v2-001.8s-pick-anim.jpg" && res.BorderHits > maxMapNoCardsHits {
				maxMapNoCardsHits = res.BorderHits
			}
			if res.Class == MayhemAbsenceCardsVisible || res.Class == MayhemAbsenceDialogCovering {
				t.Errorf("NO-CARDS %s/%s misclassified as %s (hits=%d/%d dark=%.2f line=%v span=%.2f)",
					row.suite, row.name, res.Class, res.BorderHits, res.BorderAvail, res.DarkFlatRatio, res.HasDialogLine, res.DialogLineSpan)
			}
		case r332FixtureDialogOccluded:
			cntDlg++
			if res.BorderHits < minDialogHits {
				minDialogHits = res.BorderHits
			}
			if res.DarkFlatRatio < minDialogDark {
				minDialogDark = res.DarkFlatRatio
			}
			if res.Class != MayhemAbsenceCardsVisible && res.Class != MayhemAbsenceDialogCovering {
				t.Errorf("DIALOG %s/%s expected cardsVisible/dialogCovering, got %s (hits=%d/%d dark=%.2f line=%v span=%.2f)",
					row.suite, row.name, res.Class, res.BorderHits, res.BorderAvail, res.DarkFlatRatio, res.HasDialogLine, res.DialogLineSpan)
			}
		}
	}
	t.Logf("matrix summary: total=%d has_cards=%d no_cards=%d dialog_occluded=%d | maxMapNoCardsHits=%d minDialogHits=%d minDialogDark=%.3f",
		len(rows), cntHas, cntNo, cntDlg, maxMapNoCardsHits, minDialogHits, minDialogDark)
}

// TestR332T18Rework2EndToEndCollapseR328V1 验证：
// 00000ms 识别成功后连续送入 00600ms / 00900ms 帧，按现有 80ms 抓帧间隔必须在 2 帧内（<=400ms）发出隐藏。
func TestR332T18Rework2EndToEndCollapseR328V1(t *testing.T) {
	r328Views, gr := loadR328FramesByName(t)
	v0 := r328Views["v1-00000ms.jpg"]
	v600 := r328Views["v1-00600ms.jpg"]
	v900 := r328Views["v1-00900ms.jpg"]
	g0 := EvaluateMayhemGate(v0, gr, 1.0, nil, nil)

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    g0.Layout,
		titles:    map[string]string{"0": "物法皆修", "1": "珠光护手", "2": "你摸不到"},
	}
	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 35, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: v0, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	startHideAt := *curNow
	// 连续送入 00600ms + 00900ms（共 2 帧 @ 80ms = 160ms <= 400ms），必须发出 Visible=false。
	hid := false
	var hidElapsed time.Duration
	for idx, v := range []MayhemPixelView{v600, v900} {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: v, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				hid = true
				hidElapsed = curNow.Sub(startHideAt)
			}
		}
		if idx == 0 && hid {
			t.Fatalf("frame 1 (00600ms) should wait DisappearConfirmFrames=2")
		}
	}
	if !hid || hidElapsed > 400*time.Millisecond {
		t.Fatalf("collapse 00600/00900ms must hide within 2 frames (<=400ms), hid=%v elapsed=%v", hid, hidElapsed)
	}
}

// TestR332T18Rework2CardsVisibleNoDialogTimeout1500ms 验证：
// 1. 判为 cardsVisible 但无任何弹窗证据（HasDialogLine=false && DarkFlatRatio<0.35）且门禁一直不通过，超过 1500ms 后必须隐藏；
// 2. 有弹窗证据时持续 10s 仍不隐藏。
func TestR332T18Rework2CardsVisibleNoDialogTimeout1500ms(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	ref := CaptureMayhemAbsenceReference(goodView, gateGood.Layout)
	groundView := buildGameGroundFrame(goodView.Bounds)

	// 构造「只有残余卡片顶框 + 游戏地面，完全无弹窗证据」的画面（gate.Present=false，cardsVisible=true，HasDialogLine=false，DarkFlatRatio<0.35）。
	b := goodView.Bounds
	ghostImg := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	copy(ghostImg.Pix, groundView.Pix)
	for i := 0; i < ref.Count; i++ {
		r := ref.Patches[i].rect.Intersect(b)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				cr, cg, cb, _ := goodView.PixelRGB(x, y)
				ghostImg.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{cr, cg, cb, 255})
			}
		}
	}
	ghostView := NewMayhemPixelViewFromImage(ghostImg, b.Min)
	if EvaluateMayhemGate(ghostView, gr, 1.0, nil, nil).Present {
		t.Fatal("ghostView must have gate.Present=false")
	}
	absGhost := classifyMayhemAbsence(ghostView, gateGood.Layout, &ref)
	if absGhost.Class != MayhemAbsenceCardsVisible || absGhost.HasDialogLine || absGhost.DarkFlatRatio >= 0.35 {
		t.Fatalf("ghostView expected cardsVisible without dialog evidence, got %+v", absGhost)
	}

	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	// 子场景 1：无弹窗证据的 cardsVisible 超过 1500ms 后隐藏。
	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 40, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	// 1200ms 内保持可见
	for i := 0; i < 15; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: ghostView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				t.Fatalf("no-dialog cardsVisible hid too early at %dms", (i+1)*80)
			}
		}
	}
	// 超过 1500ms 后（连 2 帧确认）必须隐藏
	hid := false
	for i := 0; i < 8; i++ {
		*curNow = curNow.Add(100 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: ghostView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				hid = true
			}
		}
	}
	if !hid {
		t.Fatal("cardsVisible without dialog evidence exceeding 1500ms must hide")
	}

	// 子场景 2：真实设置弹窗（有弹窗证据）持续 10s 仍不隐藏。
	eng2, curNow2 := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 42, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow2 = curNow2.Add(80 * time.Millisecond)
		eng2.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow2})
	}
	for i := 0; i < 125; i++ {
		*curNow2 = curNow2.Add(80 * time.Millisecond)
		out := eng2.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow2})
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				t.Fatalf("settings with dialog evidence hid at frame %d", i)
			}
		}
	}
}

// TestR332T18Rework2AllBlockedHoldEndToEndDebounce 验证：
// allBlocked 保持结束后，单帧 cardsGone 不隐藏，第 2 帧才隐藏（端到端 StateEvents 断言）。
func TestR332T18Rework2AllBlockedHoldEndToEndDebounce(t *testing.T) {
	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	gateGood := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	settingsGoneView := buildSettingsPanelWithoutCardsFrame(settingsView, gateGood.Layout)
	ocr := &fixtureSlotOCR{
		available: true,
		layout:    gateGood.Layout,
		titles:    map[string]string{"0": "快步", "1": "急急小子", "2": "循环往复"},
	}

	eng, curNow := newR332TestEngine(t, ocr, time.Date(2026, 12, 20, 22, 45, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: goodView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	for i := 0; i < 6; i++ {
		*curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: settingsView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	}
	// 第 1 帧 cardsGone 不得隐藏
	*curNow = curNow.Add(80 * time.Millisecond)
	out1 := eng.ProcessFrame(MayhemFrameInput{View: settingsGoneView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	for _, ev := range out1.StateEvents {
		if !ev.Visible {
			t.Fatalf("single cardsGone frame after allBlocked hold must NOT hide, got %+v", out1.StateEvents)
		}
	}
	// 第 2 帧 cardsGone 才隐藏
	*curNow = curNow.Add(80 * time.Millisecond)
	out2 := eng.ProcessFrame(MayhemFrameInput{View: settingsGoneView, GameRect: gr, DPIScale: 1.0, Timestamp: *curNow})
	if len(out2.StateEvents) != 1 || out2.StateEvents[0].Visible {
		t.Fatalf("second consecutive cardsGone frame must hide, got %+v", out2.StateEvents)
	}
}

// TestR332T18Rework2PickStartDarkened5And10PctNotCardsVisible 验证：
// 将 v2-001.77s-pick-start.jpg 整体压暗 5% 和 10%，都不得判为 cardsVisible 或 dialogCovering。
func TestR332T18Rework2PickStartDarkened5And10PctNotCardsVisible(t *testing.T) {
	r325Views, r325Rects := loadR325FramesByName(t)
	prePick := r325Views["v2-001.6s-pre-pick.jpg"]
	pickStart := r325Views["v2-001.77s-pick-start.jpg"]
	gr := r325Rects["v2-001.6s-pre-pick.jpg"]
	refGate := EvaluateMayhemGate(prePick, gr, 1.0, nil, nil)
	ref := CaptureMayhemAbsenceReference(prePick, refGate.Layout)

	for _, pct := range []struct {
		name   string
		factor float64
	}{
		{"orig", 1.0},
		{"dark5pct", 0.95},
		{"dark10pct", 0.90},
	} {
		v := scaleViewLuma(pickStart, pct.factor)
		res := classifyMayhemAbsence(v, refGate.Layout, &ref)
		if res.Class == MayhemAbsenceCardsVisible || res.Class == MayhemAbsenceDialogCovering {
			t.Errorf("pick-start (%s) must NOT be cardsVisible/dialogCovering, got %+v", pct.name, res)
		}
	}
}

// TestR332T18Rework2RoundAdvanceSkipsRefWhenTooltipBlocked 验证：
// 可见期直接换轮时，若任一单槽被 tooltip 遮挡，不立即写入 absenceRef 也不更新 absenceRefCapturedAt，等下一帧无遮挡再采。
func TestR332T18Rework2RoundAdvanceSkipsRefWhenTooltipBlocked(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 20, 22, 50, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1103)},
		{ID: 1201, Name: "新甲卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1201)},
		{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1202)},
		{ID: 1203, Name: "新丙卡", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1203)},
	}
	vRound1 := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)
	vRound2Clear := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1201, 1202, 1203}, nil, nil)
	// 在 vRound2Clear 上绘制覆盖槽 1 标题与左右间隙的高对比 Tooltip 框，使 TooltipBlocked[1]=true（且非全槽遮挡）。
	b2 := vRound2Clear.Bounds
	imgBlk := image.NewNRGBA(image.Rect(0, 0, b2.Dx(), b2.Dy()))
	copy(imgBlk.Pix, vRound2Clear.Pix)
	ttRect := image.Rect(
		lay3.GapTitleRects[0].Min.X-4,
		lay3.Slots[1].TitleRect.Min.Y-2,
		lay3.GapTitleRects[1].Max.X+4,
		lay3.Slots[1].TitleRect.Max.Y+2,
	).Intersect(b2)
	for y := ttRect.Min.Y; y < ttRect.Max.Y; y++ {
		for x := ttRect.Min.X; x < ttRect.Max.X; x++ {
			c := color.NRGBA{20, 22, 26, 255}
			if y == ttRect.Min.Y || y == ttRect.Min.Y+1 || y == ttRect.Max.Y-1 || ((x+y)%4 == 0 && y > ttRect.Min.Y+3 && y < ttRect.Max.Y-3) {
				c = color.NRGBA{210, 195, 145, 255}
			}
			imgBlk.SetNRGBA(x-b2.Min.X, y-b2.Min.Y, c)
		}
	}
	vRound2Blocked := NewMayhemPixelViewFromImage(imgBlk, b2.Min)

	gChk := EvaluateMayhemGate(vRound2Blocked, rect, 1.0, nil, nil)
	anyTT := false
	for _, b := range gChk.TooltipBlocked {
		if b {
			anyTT = true
		}
	}
	if !gChk.Present || !anyTT {
		t.Fatalf("vRound2Blocked must have Present=true and at least 1 tooltipBlocked slot, got %+v", gChk.TooltipBlocked)
	}

	curNow := t0
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = func() time.Time { return curNow }
	engCfg.MinGameTimeSec = 0
	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	for i := 0; i < 2; i++ {
		curNow = curNow.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: vRound1, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
	}
	// 换轮期间带单槽 tooltip 遮挡：换到第 2 轮时不得写入带遮挡的 absenceRef，也不更新 absenceRefCapturedAt。
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "新甲卡", 1: "新乙卡", 2: "新丙卡"})
	for i := 0; i < 3; i++ {
		curNow = curNow.Add(50 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: vRound2Blocked, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
		if eng.CurrentRound() == 2 {
			break
		}
	}
	if eng.CurrentRound() != 2 {
		t.Fatalf("expected round 2 on vRound2Blocked, got %d", eng.CurrentRound())
	}
	eng.mu.Lock()
	validWhileBlocked := eng.absenceRef.Valid
	atWhileBlocked := eng.absenceRefCapturedAt
	eng.mu.Unlock()
	if validWhileBlocked || !atWhileBlocked.IsZero() {
		t.Fatalf("round advance with any tooltipBlocked slot must NOT capture absenceRef, got valid=%v at=%v",
			validWhileBlocked, atWhileBlocked)
	}

	// 下一帧无遮挡后立即采集新一轮 absenceRef。
	curNow = curNow.Add(80 * time.Millisecond)
	eng.ProcessFrame(MayhemFrameInput{View: vRound2Clear, GameRect: rect, DPIScale: 1.0, Timestamp: curNow})
	eng.mu.Lock()
	validAfterClear := eng.absenceRef.Valid
	atAfterClear := eng.absenceRefCapturedAt
	eng.mu.Unlock()
	if !validAfterClear || atAfterClear.IsZero() {
		t.Fatalf("next clear frame after tooltip-blocked round advance must capture absenceRef, valid=%v at=%v",
			validAfterClear, atAfterClear)
	}
}

// TestR332T18SparseReferenceOnBrightBackground 验证亮背景把有效外框参考块削到 2–3 个时：
// 开设置仍判 cardsVisible；卡片消失（无弹窗）或只剩地图时仍判 cardsGone。
func TestR332T18SparseReferenceOnBrightBackground(t *testing.T) {
	sparse := func(ref MayhemAbsenceReference, keep int) MayhemAbsenceReference {
		seen := map[int]bool{}
		kept := 0
		for i := 0; i < ref.Count; i++ {
			p := &ref.Patches[i]
			if p.valid && p.refOutDelta >= 25 && kept < keep && (!seen[p.slot] || len(seen) >= 2) {
				seen[p.slot] = true
				kept++
				continue
			}
			p.valid = false
		}
		if kept != keep || len(seen) < 2 {
			t.Fatalf("无法构造 %d 块跨卡参考：kept=%d slots=%d", keep, kept, len(seen))
		}
		return ref
	}

	goodView, gr := loadR332FixtureView(t, "kuaibu_gold.jpg")
	settingsView, _ := loadR332FixtureView(t, "settings_occluded.jpg")
	good := EvaluateMayhemGate(goodView, gr, 1.0, nil, nil)
	r328Views, gr328 := loadR328FramesByName(t)
	v0 := r328Views["v1-00000ms.jpg"]
	g328 := EvaluateMayhemGate(v0, gr328, 1.0, nil, nil)

	for _, keep := range []int{2, 3} {
		ref := sparse(CaptureMayhemAbsenceReference(goodView, good.Layout), keep)
		if got := classifyMayhemAbsence(settingsView, good.Layout, &ref); got.Class != MayhemAbsenceCardsVisible {
			t.Errorf("keep=%d 开设置应保持显示，got %+v", keep, got)
		}
		refMap := sparse(CaptureMayhemAbsenceReference(v0, g328.Layout), keep)
		for _, name := range []string{"v1-00600ms.jpg", "v1-00900ms.jpg"} {
			if got := classifyMayhemAbsence(r328Views[name], g328.Layout, &refMap); got.Class != MayhemAbsenceCardsGone {
				t.Errorf("keep=%d %s 应判消失，got %+v", keep, name, got)
			}
		}
	}
}
