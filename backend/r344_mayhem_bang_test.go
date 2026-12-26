package main

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// loadR344BangCard3Fixture 读取 R344 P3 真实裁剪的第三张海克斯卡片夹具（仅卡片本体，无玩家名/小地图），
// 并将其放回 3838x2158 四选一布局中 Slot 2 的原始客户区坐标系。
func loadR344BangCard3Fixture(t *testing.T) (MayhemPixelView, MayhemPanelLayout, MayhemCardLayout) {
	t.Helper()
	gr := MayhemRecognizerRect{W: 3838, H: 2158}
	layout, ok := ComputeMayhemLayout(gr, 4, 1.0, nil)
	if !ok || len(layout.Slots) != 4 {
		t.Fatalf("ComputeMayhemLayout(3838x2158, 4) failed")
	}
	slot2 := layout.Slots[2]
	p := filepath.Join("testdata", "r344-mayhem", "card3-bang-2111.png")
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", p, err)
	}
	if img.Bounds().Dx() != slot2.CardRect.Dx() || img.Bounds().Dy() != slot2.CardRect.Dy() {
		t.Fatalf("card3 fixture size=%dx%d, want exact card rect %dx%d",
			img.Bounds().Dx(), img.Bounds().Dy(), slot2.CardRect.Dx(), slot2.CardRect.Dy())
	}
	view := NewMayhemPixelViewFromImage(img, slot2.CardRect.Min)
	return view, layout, slot2
}

// r344SingleSlotOCR 是单槽离线 OCR 测试桩，返回指定标题文本。
type r344SingleSlotOCR struct {
	available bool
	text      string
	conf      float64
	calls     int
}

func (o *r344SingleSlotOCR) Available() bool { return o != nil && o.available }

func (o *r344SingleSlotOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	o.calls++
	conf := o.conf
	if conf <= 0 {
		conf = 0.96
	}
	return MayhemOCRResult{Text: o.text, Confidence: conf}, nil
}

// buildR344SyntheticBrightTitleCard 构造带有暗底亮色居中标题条的合成单卡视图，用于验证 1424 缓存写入链路。
func buildR344SyntheticBrightTitleCard(slot MayhemCardLayout) MayhemPixelView {
	cw, ch := slot.CardRect.Dx(), slot.CardRect.Dy()
	img := image.NewNRGBA(image.Rect(0, 0, cw, ch))
	// 卡片深暗底色
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			img.SetNRGBA(x, y, color.NRGBA{12, 16, 18, 255})
		}
	}
	// 在标题区居中绘制三条清晰亮字竖笔（模拟「？？？」可见字形以生成有效标题指纹）
	tr := slot.TitleRect.Sub(slot.CardRect.Min)
	midX := (tr.Min.X + tr.Max.X) / 2
	y0 := tr.Min.Y + tr.Dy()/4
	y1 := tr.Max.Y - tr.Dy()/4
	for _, dx := range []int{-42, 0, 42} {
		for y := y0; y < y1; y++ {
			for x := midX + dx - 6; x <= midX+dx+6; x++ {
				if x >= tr.Min.X && x < tr.Max.X && y >= tr.Min.Y && y < tr.Max.Y {
					img.SetNRGBA(x, y, color.NRGBA{242, 238, 224, 255})
				}
			}
		}
	}
	return NewMayhemPixelViewFromImage(img, slot.CardRect.Min)
}

func TestR344P3BangRealCardFixtureEndToEnd(t *testing.T) {
	view, layout, slot2 := loadR344BangCard3Fixture(t)
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 1. 真实卡片边框稀有度应稳定判定为黄金。
	rarity, medH, medS, medV := ClassifyMayhemBorderRarity(view, layout, []bool{false, false, true, false}, nil)
	t.Logf("card3 border rarity=%s (H=%.1f S=%.3f V=%.3f)", rarity, medH, medS, medV)
	if rarity != MayhemRarityGold {
		t.Fatalf("expected card3 border rarity gold, got %s", rarity)
	}

	// 2. 真实卡片图标提取与匹配：因巨魔 Q 技能图不同于内置模板，图标不可命中 2111 且不产生图标候选。
	vec, iconOK := ExtractMayhemIconVector(view, slot2.IconRect)
	if !iconOK {
		t.Fatalf("ExtractMayhemIconVector failed on card3 fixture")
	}
	iconRes := matcher.MatchIcon(vec, rarity)
	t.Logf("card3 icon match: unique=%v bestID=%d bestName=%q bestScore=%.4f fullBestID=%d fullBestScore=%.4f cands=%d",
		iconRes.Unique, iconRes.Best.AugmentID, iconRes.Best.Name, iconRes.Best.Score,
		iconRes.FullPoolBestID, iconRes.FullPoolBestScore, len(iconRes.Candidates))
	if iconRes.Unique || len(iconRes.Candidates) != 0 {
		t.Fatalf("expected card3 icon to have no unique match or candidates, got unique=%v cands=%d",
			iconRes.Unique, len(iconRes.Candidates))
	}

	// 3. 标题指纹必须有效，保证识别成功后可写入缓存。
	fp := ComputeMayhemTitleFingerprint(view, slot2.TitleRect)
	if !fp.Valid {
		t.Fatalf("expected valid title fingerprint for real card3 「邦！」")
	}

	// 4. 覆盖 2111「邦！」全部真实 OCR 变体（含标点、技能键前缀、副标签与感叹号误读成 1/l/I/丨）。
	positiveVariants := []string{
		"邦！",
		"邦!",
		"邦 ！",
		"邦",
		"[Q]邦！",
		"[Q] 邦！",
		"邦！伤害",
		"邦 伤害",
		"邦1",
		"邦l",
		"邦I",
		"邦丨",
		"邦 1",
		"邦1伤害",
		"邦l伤害",
		"邦I伤害",
		"邦丨伤害",
		"[Q]邦1",
		"[Q]邦l",
		"[Q]邦I",
		"[Q]邦丨",
	}
	for _, txt := range positiveVariants {
		cache := NewMayhemTitleCache(32)
		ocr := &r344SingleSlotOCR{available: true, text: txt}
		rec := matcher.RecognizeSlot(view, slot2, rarity, false, cache, ocr)
		if rec.Status != MayhemSlotStatusReady || rec.AugmentID != 2111 || rec.Method != MayhemMethodOCR {
			t.Errorf("OCR=%q on real card3: expected ready/2111/ocr, got status=%s id=%d method=%s reason=%s sim=%.4f",
				txt, rec.Status, rec.AugmentID, rec.Method, rec.Reason, rec.TopNameSimilarity)
			continue
		}
		if rec.LearnedTitleCache == nil || rec.LearnedTitleCache.AugmentID != 2111 || rec.LearnedTitleCache.Rarity != MayhemRarityGold {
			t.Errorf("OCR=%q on real card3: expected LearnedTitleCache for 2111/gold, got %+v", txt, rec.LearnedTitleCache)
		}
		// 写入缓存后，关闭 OCR 再次识别必须走标题指纹缓存命中 2111。
		cachedRec := matcher.RecognizeSlot(view, slot2, rarity, false, cache, nil)
		if cachedRec.Status != MayhemSlotStatusReady || cachedRec.AugmentID != 2111 || cachedRec.Method != MayhemMethodCache {
			t.Errorf("OCR=%q cached follow-up: expected ready/2111/cache, got status=%s id=%d method=%s reason=%s",
				txt, cachedRec.Status, cachedRec.AugmentID, cachedRec.Method, cachedRec.Reason)
		}
	}

	// 5. 即使图标候选集里存在错误高分候选，2111 精确匹配仍不得受图标否决。
	fakeWrongIconCands := []MayhemMatchCandidate{
		{AugmentID: 1022, Name: "错误图标候选", Rarity: MayhemRarityGold, Score: 0.90},
	}
	candOverride, marginOverride, simOverride := matcher.MatchOCRText("邦！", rarity, fakeWrongIconCands)
	if candOverride.AugmentID != 2111 || simOverride < 0.999 || marginOverride < matcher.cfg.OCRMinMargin {
		t.Errorf("exact short title '邦！' must ignore wrong icon candidates, got id=%d sim=%.4f margin=%.4f",
			candOverride.AugmentID, simOverride, marginOverride)
	}

	// 6. 形近/同音错字及其他噪音绝对不能认成 2111。
	negativeVariants := []string{
		"帮！",
		"绑！",
		"棒！",
		"帮",
		"帮1",
		"绑l",
		"棒I",
		"帮丨",
		"帮！伤害",
		"邦2",
		"邦a",
		"邦邦",
		"伤害",
		"[Q]",
		"快",
	}
	for _, txt := range negativeVariants {
		cache := NewMayhemTitleCache(32)
		ocr := &r344SingleSlotOCR{available: true, text: txt}
		rec := matcher.RecognizeSlot(view, slot2, rarity, false, cache, ocr)
		if rec.Status == MayhemSlotStatusReady || rec.AugmentID == 2111 {
			t.Errorf("negative OCR=%q must NOT match ready/2111, got status=%s id=%d reason=%s",
				txt, rec.Status, rec.AugmentID, rec.Reason)
		}
		if cache.Len() != 0 {
			t.Errorf("negative OCR=%q must not write title cache, got len=%d", txt, cache.Len())
		}
	}
}

func TestR344P3QuestionMarks1424ExactMatch(t *testing.T) {
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 棱彩稀有度下 1424「？？？」应通过保留标点、全角半角统一后的精确通道唯一匹配，且不依赖图标。
	fakeWrongIconCands := []MayhemMatchCandidate{
		{AugmentID: 1054, Name: "物法皆修", Rarity: MayhemRarityPrismatic, Score: 0.91},
	}
	positiveVariants := []string{
		"？？？",
		"???",
		"？ ？ ？",
		"? ? ?",
		"？？?",
		"[Q]？？？",
		"？？？功能",
		"？？？ 复原力",
	}
	for _, txt := range positiveVariants {
		cand, margin, sim := matcher.MatchOCRText(txt, MayhemRarityPrismatic, fakeWrongIconCands)
		if cand.AugmentID != 1424 || sim < 0.999 || margin < matcher.cfg.OCRMinMargin {
			t.Errorf("1424 variant %q expected id=1424 sim=1.0, got id=%d sim=%.4f margin=%.4f",
				txt, cand.AugmentID, sim, margin)
		}
	}

	// 错误稀有度或数量不对的标点必须拒绝。
	for _, badRarity := range []string{MayhemRaritySilver, MayhemRarityGold, MayhemRarityUnknown} {
		cand, _, _ := matcher.MatchOCRText("？？？", badRarity, nil)
		if cand.AugmentID != 0 {
			t.Errorf("1424 must not match under rarity=%q, got id=%d", badRarity, cand.AugmentID)
		}
	}
	for _, badText := range []string{"？", "？？", "？？？？", "!!!", "。。。", "??1"} {
		cand, _, _ := matcher.MatchOCRText(badText, MayhemRarityPrismatic, nil)
		if cand.AugmentID != 0 {
			t.Errorf("bad punctuation %q must not match 1424, got id=%d", badText, cand.AugmentID)
		}
	}

	// 端到端 RecognizeSlot：1424 识别后同样照常写入标题缓存并支持二次缓存命中。
	gr := MayhemRecognizerRect{W: 3838, H: 2158}
	layout, ok := ComputeMayhemLayout(gr, 4, 1.0, nil)
	if !ok {
		t.Fatalf("ComputeMayhemLayout failed")
	}
	slot := layout.Slots[2]
	synthView := buildR344SyntheticBrightTitleCard(slot)
	cache := NewMayhemTitleCache(16)
	ocr := &r344SingleSlotOCR{available: true, text: "???"}
	rec := matcher.RecognizeSlot(synthView, slot, MayhemRarityPrismatic, false, cache, ocr)
	if rec.Status != MayhemSlotStatusReady || rec.AugmentID != 1424 || rec.Method != MayhemMethodOCR {
		t.Fatalf("expected 1424 ready via OCR, got status=%s id=%d method=%s reason=%s",
			rec.Status, rec.AugmentID, rec.Method, rec.Reason)
	}
	if rec.LearnedTitleCache == nil || rec.LearnedTitleCache.AugmentID != 1424 {
		t.Fatalf("expected 1424 to write LearnedTitleCache, got %+v", rec.LearnedTitleCache)
	}
	cachedRec := matcher.RecognizeSlot(synthView, slot, MayhemRarityPrismatic, false, cache, nil)
	if cachedRec.Status != MayhemSlotStatusReady || cachedRec.AugmentID != 1424 || cachedRec.Method != MayhemMethodCache {
		t.Fatalf("expected 1424 cached follow-up hit, got status=%s id=%d method=%s reason=%s",
			cachedRec.Status, cachedRec.AugmentID, cachedRec.Method, cachedRec.Reason)
	}
}

func TestR344P3ShortNameExactRuleBoundaries(t *testing.T) {
	// 1. 确认未放宽默认图标门槛与模糊名字门槛。
	cfg := DefaultMayhemMatchConfig()
	if cfg.IconUniqueMinScore != 0.85 || cfg.IconDirectLockMinScore != 0.92 ||
		cfg.IconUniqueMinMargin != 0.032 || cfg.IconCandidateMin != 0.78 ||
		cfg.OCRCandidateMinSim != 0.55 || cfg.OCRGlobalMinSim != 0.78 || cfg.OCRMinMargin != 0.10 {
		t.Fatalf("DefaultMayhemMatchConfig thresholds must not be relaxed, got %+v", cfg)
	}

	// 2. 跨稀有度与未知稀有度严禁匹配 2111。
	bundledMatcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	for _, badRarity := range []string{MayhemRaritySilver, MayhemRarityPrismatic, MayhemRarityUnknown} {
		for _, txt := range []string{"邦！", "邦"} {
			cand, _, _ := bundledMatcher.MatchOCRText(txt, badRarity, nil)
			if cand.AugmentID != 0 {
				t.Errorf("short name %q under rarity=%q must NOT match, got id=%d", txt, badRarity, cand.AugmentID)
			}
		}
		for _, txt := range []string{"邦1", "邦！伤害"} {
			cand, _, sim := bundledMatcher.MatchOCRText(txt, badRarity, nil)
			if cand.AugmentID == 2111 || sim >= bundledMatcher.cfg.OCRGlobalMinSim {
				t.Errorf("short variant %q under rarity=%q must NOT match 2111 or pass OCRGlobalMinSim, got id=%d sim=%.4f",
					txt, badRarity, cand.AugmentID, sim)
			}
		}
	}

	// 3. 非海斗命名空间（ID < 1000）严禁进入短名精确通道。
	arenaOnly := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 111, Name: "喵！", Rarity: MayhemRarityGold},
		{ID: 222, Name: "？？？", Rarity: MayhemRarityPrismatic},
	}, nil)
	if cand, _, _ := arenaOnly.MatchOCRText("喵！", MayhemRarityGold, nil); cand.AugmentID != 0 {
		t.Errorf("ID<1000 short name must NOT match, got id=%d", cand.AugmentID)
	}
	if cand, _, _ := arenaOnly.MatchOCRText("？？？", MayhemRarityPrismatic, nil); cand.AugmentID != 0 {
		t.Errorf("ID<1000 punct-only name must NOT match, got id=%d", cand.AugmentID)
	}

	// 4. 同稀有度存在多个同归一单字名或纯标点名时必须不猜。
	colliding := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 2111, Name: "邦！", Rarity: MayhemRarityGold},
		{ID: 2999, Name: "邦", Rarity: MayhemRarityGold},
		{ID: 1424, Name: "？？？", Rarity: MayhemRarityPrismatic},
		{ID: 2998, Name: "???", Rarity: MayhemRarityPrismatic},
	}, nil)
	for _, txt := range []string{"邦！", "邦", "邦1", "邦！伤害"} {
		if cand, _, _ := colliding.MatchOCRText(txt, MayhemRarityGold, nil); cand.AugmentID != 0 {
			t.Errorf("colliding same-rarity short name %q must NOT guess, got id=%d", txt, cand.AugmentID)
		}
	}
	if cand, _, _ := colliding.MatchOCRText("？？？", MayhemRarityPrismatic, nil); cand.AugmentID != 0 {
		t.Errorf("colliding same-rarity punct name must NOT guess, got id=%d", cand.AugmentID)
	}
}

func TestR344P3SubTagStrippingCompleteAndSafe(t *testing.T) {
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)

	cases := []struct {
		text   string
		rarity string
		wantID int64
	}{
		// 新补齐的真实副标签：伤害、复原力、任务，以及真实双标签组合。
		{text: "邦！伤害", rarity: MayhemRarityGold, wantID: 2111},
		{text: "邦1伤害", rarity: MayhemRarityGold, wantID: 2111},
		{text: "物法皆修伤害", rarity: MayhemRarityPrismatic, wantID: 1054},
		{text: "物法皆修 伤害", rarity: MayhemRarityPrismatic, wantID: 1054},
		{text: "神圣雪球复原力", rarity: MayhemRarityPrismatic, wantID: 1392},
		{text: "神圣雪球 复原力", rarity: MayhemRarityPrismatic, wantID: 1392},
		{text: "你摸不到复原力", rarity: MayhemRarityPrismatic, wantID: 1011},
		{text: "威能之追求任务", rarity: MayhemRarityGold, wantID: 2116},
		{text: "威能之追求伤害任务", rarity: MayhemRarityGold, wantID: 2116},
		{text: "威能之追求 伤害 任务", rarity: MayhemRarityGold, wantID: 2116},
		{text: "飞升仪式伤害功能", rarity: MayhemRarityPrismatic, wantID: 2099},
		{text: "利刃华尔兹 伤害 功能", rarity: MayhemRarityPrismatic, wantID: 1006},
		// 正常海克斯名本身以副标签词结尾时，必须保持精确原名匹配不被误剥。
		{text: "大法师", rarity: MayhemRarityGold, wantID: 2087},
		{text: "加固护盾", rarity: MayhemRarityGold, wantID: 2144},
		{text: "主玩辅助", rarity: MayhemRarityGold, wantID: 2108},
		{text: "会心治疗", rarity: MayhemRarityGold, wantID: 1118},
		{text: "强力护盾", rarity: MayhemRaritySilver, wantID: 1314},
		{text: "会心防御", rarity: MayhemRarityGold, wantID: 1080},
	}
	for _, tc := range cases {
		cand, margin, sim := matcher.MatchOCRText(tc.text, tc.rarity, nil)
		if cand.AugmentID != tc.wantID || sim < 0.999 || margin < matcher.cfg.OCRMinMargin {
			t.Errorf("MatchOCRText(%q, %s) expected id=%d sim=1.0, got id=%d sim=%.4f margin=%.4f",
				tc.text, tc.rarity, tc.wantID, cand.AugmentID, sim, margin)
		}
	}
}

func TestR344P3FullBundledMayhemCatalogMatchByName(t *testing.T) {
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	type groupKey struct {
		rarity string
		key    string
	}
	groups := make(map[groupKey][]MayhemCatalogEntry, len(catalog))
	totalMayhem := 0
	for _, entry := range catalog {
		if entry.ID < mayhemMinAugmentID {
			continue
		}
		totalMayhem++
		k := NormalizeMayhemAugmentName(entry.Name)
		if k == "" {
			// 纯标点条目按保留标点统一键分组统计碰撞。
			k = "punct:" + entry.Name
		}
		gk := groupKey{rarity: entry.Rarity, key: k}
		groups[gk] = append(groups[gk], entry)
	}
	if totalMayhem == 0 {
		t.Fatalf("expected non-empty bundled mayhem catalog")
	}

	matched := 0
	collisions := 0
	for _, entry := range catalog {
		if entry.ID < mayhemMinAugmentID {
			continue
		}
		k := NormalizeMayhemAugmentName(entry.Name)
		if k == "" {
			k = "punct:" + entry.Name
		}
		gk := groupKey{rarity: entry.Rarity, key: k}
		if len(groups[gk]) > 1 {
			collisions++
			t.Logf("known same-norm collision: id=%d name=%q rarity=%s (group size=%d)",
				entry.ID, entry.Name, entry.Rarity, len(groups[gk]))
			continue
		}
		cand, margin, sim := matcher.MatchOCRText(entry.Name, entry.Rarity, nil)
		if cand.AugmentID != entry.ID || sim < matcher.cfg.OCRGlobalMinSim || (margin < matcher.cfg.OCRMinMargin && sim < 0.92) {
			t.Errorf("catalog augment id=%d name=%q rarity=%s failed name-only MatchOCRText: got id=%d name=%q sim=%.4f margin=%.4f",
				entry.ID, entry.Name, entry.Rarity, cand.AugmentID, cand.Name, sim, margin)
			continue
		}
		matched++
	}
	t.Logf("full bundled mayhem catalog check: total=%d uniquely_matched=%d same_norm_collisions=%d",
		totalMayhem, matched, collisions)
	if collisions != 2 {
		t.Errorf("expected exactly 2 known same-norm collision entries (1322/3004 罪恶快感), got %d", collisions)
	}
}
