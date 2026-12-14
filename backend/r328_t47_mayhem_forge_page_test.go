package main

import (
	"context"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// R328 T47：属性锻造器（Stat Anvil / 属性碎片）三选一页面与海克斯选卡页区分、真隐藏、防记忆污染与切换回归测试。

type r328T47ForgeManifest struct {
	Version    int                  `json:"version"`
	GameRect   MayhemRecognizerRect `json:"gameRect"`
	CropOrigin struct {
		X int `json:"x"`
		Y int `json:"y"`
	} `json:"cropOrigin"`
	Frames []struct {
		File              string            `json:"file"`
		ExpectedPresent   bool              `json:"expectedPresent"`
		ExpectedCardCount int               `json:"expectedCardCount"`
		ExpectedRarity    string            `json:"expectedRarity"`
		ExpectedPage      string            `json:"expectedPage"`
		MockOCRTitles     map[string]string `json:"mockOcrTitles"`
		MockOCRSubTags    map[string]string `json:"mockOcrSubTags"`
	} `json:"frames"`
}

func loadR328T47ForgeFixture(t testing.TB) (r328T47ForgeManifest, MayhemPixelView) {
	t.Helper()
	baseDir := filepath.Join("testdata", "mayhem-r328-forge")
	raw, err := os.ReadFile(filepath.Join(baseDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read forge manifest: %v", err)
	}
	var m r328T47ForgeManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal forge manifest: %v", err)
	}
	if len(m.Frames) == 0 {
		t.Fatal("forge manifest has no frames")
	}
	imgPath := filepath.Join(baseDir, filepath.FromSlash(m.Frames[0].File))
	fi, err := os.Stat(imgPath)
	if err != nil {
		t.Fatalf("stat forge fixture: %v", err)
	}
	if fi.Size() > 200*1024 {
		t.Fatalf("forge fixture too large (%d bytes > 200 KiB)", fi.Size())
	}
	f, err := os.Open(imgPath)
	if err != nil {
		t.Fatalf("open forge fixture: %v", err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatalf("decode forge fixture: %v", err)
	}
	view := NewMayhemPixelViewFromImage(img, image.Pt(m.CropOrigin.X, m.CropOrigin.Y))
	return m, view
}

// r328T47RectAwareOCR 根据请求 ROI 的垂直中心自动区分主标题（TitleRect）与下方小标签（SubTagRect）。
type r328T47RectAwareOCR struct {
	mu          sync.Mutex
	available   bool
	layout      MayhemPanelLayout
	titles      map[int]string
	subTags     map[int]string
	titleCalls  int
	subTagCalls int
	totalCalls  int
}

func (o *r328T47RectAwareOCR) Available() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.available
}

func (o *r328T47RectAwareOCR) setLayoutAndTexts(layout MayhemPanelLayout, titles, subTags map[int]string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.layout = layout
	o.titles = make(map[int]string, len(titles))
	for k, v := range titles {
		o.titles[k] = v
	}
	o.subTags = make(map[int]string, len(subTags))
	for k, v := range subTags {
		o.subTags[k] = v
	}
}

func (o *r328T47RectAwareOCR) RecognizeTitle(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.totalCalls++
	cx := (rect.Min.X + rect.Max.X) / 2
	cy := (rect.Min.Y + rect.Max.Y) / 2
	for i, s := range o.layout.Slots {
		if cx < s.CardRect.Min.X || cx > s.CardRect.Max.X {
			continue
		}
		if cy >= s.SubTagRect.Min.Y && cy <= s.SubTagRect.Max.Y {
			o.subTagCalls++
			if txt, ok := o.subTags[i]; ok && txt != "" {
				return MayhemOCRResult{Text: txt, Confidence: 0.94}, nil
			}
			return MayhemOCRResult{}, nil
		}
		o.titleCalls++
		if txt, ok := o.titles[i]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.94}, nil
		}
		return MayhemOCRResult{}, nil
	}
	return MayhemOCRResult{}, nil
}

// r328T47PaintSubTagCapsule 在合成卡片图的指定槽位 SubTagRect 中绘制真实比例的灰底标签胶囊，用于测试白银海克斯与锻造器副标签探测。
func r328T47PaintSubTagCapsule(src MayhemPixelView, layout MayhemPanelLayout, widthFrac float64) MayhemPixelView {
	pix := make([]byte, len(src.Pix))
	copy(pix, src.Pix)
	out := src
	out.Pix = pix
	for _, slot := range layout.Slots {
		sr := slot.SubTagRect.Intersect(out.Bounds)
		if sr.Empty() {
			continue
		}
		capW := mayhemMaxInt(12, mayhemRoundInt(float64(slot.CardRect.Dx())*widthFrac))
		midX := (sr.Min.X + sr.Max.X) / 2
		x0 := mayhemMaxInt(sr.Min.X, midX-capW/2)
		x1 := mayhemMinInt(sr.Max.X, midX+capW/2)
		y0 := sr.Min.Y + mayhemMaxInt(1, sr.Dy()/5)
		y1 := sr.Max.Y - mayhemMaxInt(1, sr.Dy()/5)
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				off := (y-out.Bounds.Min.Y)*out.Stride + (x-out.Bounds.Min.X)*4
				// 灰底黑字胶囊纹理（模拟「功能」或「属性锻造器」小标签）。
				luma := uint8(155)
				if (x-x0)%4 == 1 && y > y0 && y < y1-1 {
					luma = 35
				}
				if out.Format == MayhemPixelBGRA {
					out.Pix[off+0], out.Pix[off+1], out.Pix[off+2], out.Pix[off+3] = luma, luma, luma, 255
				} else {
					out.Pix[off+0], out.Pix[off+1], out.Pix[off+2], out.Pix[off+3] = luma, luma, luma, 255
				}
			}
		}
	}
	return out
}

func TestR328T47ForgeKeywordZeroFalsePositiveOnBundledCatalog(t *testing.T) {
	catalog := BuildBundledMayhemCatalog()
	if len(catalog) < 200 {
		t.Fatalf("expected bundled mayhem catalog >= 200 entries, got %d", len(catalog))
	}
	for _, entry := range catalog {
		if IsMayhemForgeTitleText(entry.Name) {
			t.Fatalf("real mayhem augment %d (%q) falsely classified as forge title", entry.ID, entry.Name)
		}
	}

	// 明确核验与属性/力量相关的真实海克斯绝不被误拦截。
	for _, safeName := range []string{"属性！", "属性叠属性！", "属性叠属性叠属性！", "力量", "大师铸就", "强力护盾", "加固护盾"} {
		if IsMayhemForgeTitleText(safeName) {
			t.Fatalf("real augment name %q must not match forge title filter", safeName)
		}
	}
	// 核验典型属性锻造器碎片卡名与标签均可准确命中。
	for _, forgeTitle := range []string{
		"力量碎片", "法术强度碎片", "坚不可摧碎片", "力量碎", "法术强度", "技能急速",
		"属性锻造器", "Stat Anvil", "Might Shard", "屬性鍛造器",
	} {
		if !IsMayhemForgeTitleText(forgeTitle) {
			t.Fatalf("expected forge title %q to match IsMayhemForgeTitleText", forgeTitle)
		}
	}
	for _, forgeSub := range []string{"属性锻造器", "锻造器", "造器", "屬性鍛造器", "Stat Anvil", "Forge"} {
		if !IsMayhemForgeSubTagText(forgeSub) {
			t.Fatalf("expected forge subtag %q to match IsMayhemForgeSubTagText", forgeSub)
		}
	}
	for _, augSub := range []string{"功能", "综合", "伤害", "防御", "辅助", "任务", "金币"} {
		if IsMayhemForgeSubTagText(augSub) {
			t.Fatalf("real augment subtag %q must not match forge subtag filter", augSub)
		}
	}

	// 核验 mergeLCUMayhemCatalog 自动过滤 LCU 异常混入的锻造器/碎片条目。
	merged := mergeLCUMayhemCatalog(nil, []gameplayAugment{
		{ID: 3991, Name: "力量碎片", Rarity: "kSilver"},
		{ID: 3992, Name: "属性锻造器", Rarity: "kSilver"},
		{ID: 3993, Name: "属性！", Rarity: "kSilver"},
	}, 0, nil)
	if len(merged) != 1 || merged[0].ID != 3993 {
		t.Fatalf("mergeLCUMayhemCatalog should filter forge entries and keep real augment 3993, got %+v", merged)
	}
}

func TestR328T47ForgeFixturePrivacyAndClassification(t *testing.T) {
	manifest, forgeView := loadR328T47ForgeFixture(t)
	rect := manifest.GameRect
	t0 := time.Date(2026, 12, 13, 17, 43, 0, 0, time.UTC)

	// 0. 核实门禁前提：真机属性锻造器确实满足门禁且银白边框会被归为 silver（这也是旧版误判的视觉前提）。
	gate := EvaluateMayhemGate(forgeView, rect, 1.0, nil, nil)
	if !gate.Present || gate.CardCount != 3 || gate.Rarity != MayhemRaritySilver {
		t.Fatalf("expected forge fixture gate present=true cards=3 rarity=silver, got present=%v cards=%d rarity=%q (HSV=%.1f/%.3f/%.3f)",
			gate.Present, gate.CardCount, gate.Rarity, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
	}

	bundled := BuildBundledMayhemCatalog()

	runForgeCase := func(
		t *testing.T,
		catalog []MayhemCatalogEntry,
		ocr MayhemTitleOCR,
		wantReason string,
	) {
		t.Helper()
		matcher := NewMayhemCatalogMatcher(catalog, nil)
		cache := NewMayhemTitleCache(64)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "forge-case",
			ChampionID: 145,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		})

		var allStates []MayhemRecognizerStateEvent
		var allDiags []MayhemRecognizerDiagEvent
		for i := 0; i < 6; i++ {
			out := eng.ProcessFrame(MayhemFrameInput{
				View:      forgeView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(time.Duration(i) * 80 * time.Millisecond),
			})
			allStates = append(allStates, out.StateEvents...)
			allDiags = append(allDiags, out.DiagEvents...)
		}

		// 绝不允许发射任何 Visible: true（不显示叠加层也不显示「未识别」）。
		for _, st := range allStates {
			if st.Visible {
				t.Fatalf("forge page must NEVER emit Visible=true state event, got %+v", st)
			}
		}
		if len(allStates) != 1 || allStates[0].Page != MayhemPageForge || !allStates[0].ForceNativeHide {
			t.Fatalf("expected exactly 1 force-native hide state with page=forge, got %+v", allStates)
		}
		if len(allDiags) != 1 || allDiags[0].Event != "mayhem_page_classified" || allDiags[0].Payload["page"] != MayhemPageForge {
			t.Fatalf("expected exactly 1 mayhem_page_classified diag with page=forge, got %+v", allDiags)
		}
		if wantReason != "" && allDiags[0].Payload["reason"] != wantReason {
			t.Fatalf("expected forge reason=%q, got %+v", wantReason, allDiags[0].Payload)
		}

		// 不进入 Active、不污染 D17 按格位记忆、不污染标题缓存与已完成轮次。
		if eng.Phase() != MayhemPhaseIdle || eng.CompletedRounds() != 0 {
			t.Fatalf("expected Idle + completedRounds=0 on forge page, got phase=%v completed=%d", eng.Phase(), eng.CompletedRounds())
		}
		if cache.Len() != 0 {
			t.Fatalf("forge page must not pollute titleCache, got len=%d", cache.Len())
		}
		eng.mu.Lock()
		suppressed := eng.forgeSuppressed
		for i := 0; i < 4; i++ {
			if eng.slots[i].lockLevel != mayhemSlotLockNone {
				eng.mu.Unlock()
				t.Fatalf("forge page polluted slot %d D17 lockLevel=%v", i, eng.slots[i].lockLevel)
			}
		}
		eng.mu.Unlock()
		if !suppressed {
			t.Fatal("expected engine to stay in forgeSuppressed while on forge page")
		}
	}

	t.Run("RealForgeFixture_TitleKeywords", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(gate.Layout,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		runForgeCase(t, bundled, ocr, "title_keyword")
		// 静默期 5 帧不应继续重复调用 OCR。
		ocr.mu.Lock()
		calls := ocr.totalCalls
		ocr.mu.Unlock()
		if calls > 4 {
			t.Fatalf("expected forge suppression to stop repeated OCR, got totalCalls=%d", calls)
		}
	})

	t.Run("RealForgeFixture_SubTagOnlyFallback", func(t *testing.T) {
		// 模拟标题 OCR 错字/新卡名未含「碎片」，但下方小标签识别出「属性锻造器」。
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(gate.Layout,
			map[int]string{0: "未知甲词", 1: "未知乙词", 2: "未知丙词"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		runForgeCase(t, bundled, ocr, "subtag_ocr")
	})

	t.Run("RealForgeFixture_AllSlotsOutOfCatalogFallback", func(t *testing.T) {
		// 模拟无碎片关键词且副标签为空，但三格均读出非空文字且全部不在海克斯词典里。
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(gate.Layout,
			map[int]string{0: "阿尔法增幅", 1: "贝塔核心", 2: "伽马矩阵"},
			map[int]string{},
		)
		runForgeCase(t, bundled, ocr, "all_slots_out_of_catalog")
	})

	t.Run("RealForgeFixture_NoOCRSilverUniformSubTagFallback", func(t *testing.T) {
		// 模拟未安装 WinRT 中文语言包（OCR 不可用）：依靠白银无命中 + 图标不在池 + 三槽连续统一单胶囊兜底拦下。
		runForgeCase(t, bundled, nil, "silver_uniform_subtag_no_match")
	})

	t.Run("RealForgeFixture_SilverIconCollisionOverruledBySubTag", func(t *testing.T) {
		// 极端场景：把 3 张锻造器卡图标本身放进白银海克斯模板池制造 100% 图标碰撞，验证防线 3b 仍能通过「属性锻造器」小标签识破并清锁。
		var collidedCatalog []MayhemCatalogEntry
		for i := 0; i < 3; i++ {
			vec, ok := ExtractMayhemIconVector(forgeView, gate.Layout.Slots[i].IconRect)
			if !ok {
				t.Fatalf("extract forge icon %d failed", i)
			}
			collidedCatalog = append(collidedCatalog, MayhemCatalogEntry{
				ID:      int64(2901 + i),
				Name:    "伪撞图白银卡" + strconv.Itoa(i),
				Rarity:  MayhemRaritySilver,
				IconKey: "fake_collide_" + strconv.Itoa(i),
				IconVec: append([]byte(nil), vec[:]...),
			})
		}
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(gate.Layout,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		runForgeCase(t, collidedCatalog, ocr, "silver_subtag_ocr")
	})
}

func TestR328T47RealAndSilverAugmentFramesZeroRegression(t *testing.T) {
	bundled := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(bundled, nil)
	t0 := time.Date(2026, 12, 13, 17, 45, 0, 0, time.UTC)

	// 1. 全量验证 r325-recognizer（28 帧）与 mayhem-r328（30 帧，含 17+ 清晰帧）真实海克斯帧零退化、绝不误判为锻造器页。
	_, r325Fixtures := loadR325RecognizerFixtures(t)
	r328Manifest, r328Fixtures := loadR328T40Fixtures(t)
	totalRealFrames := len(r325Fixtures) + len(r328Fixtures)
	if totalRealFrames < 45 {
		t.Fatalf("expected at least 45 real frames across r325 + mayhem-r328, got %d", totalRealFrames)
	}

	verifiedPresent := 0
	for _, fx := range r325Fixtures {
		it := fx.item
		gate := EvaluateMayhemGate(fx.view, it.GameRect, 1.0, nil, nil)
		if gate.Present != it.ExpectedPresent || gate.CardCount != it.ExpectedCardCount {
			t.Fatalf("r325 frame %s gate mismatch: got present=%v cards=%d, want present=%v cards=%d",
				it.File, gate.Present, gate.CardCount, it.ExpectedPresent, it.ExpectedCardCount)
		}
		if !it.ExpectedPresent || !it.StableEval {
			continue
		}
		verifiedPresent++
		ocr := &fixtureSlotOCR{available: true, layout: gate.Layout, titles: it.MockOCRTitles}
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})
		eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: it.GameRect, DPIScale: 1.0, Timestamp: t0})
		out := eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: it.GameRect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(out.StateEvents) != 1 || !out.StateEvents[0].Visible || out.StateEvents[0].Page != MayhemPageAugment {
			t.Fatalf("r325 frame %s regressed: phase=%v states=%+v diags=%+v", it.File, eng.Phase(), out.StateEvents, out.DiagEvents)
		}
		for sIdx, wantID := range it.ExpectedAugmentIDs {
			if wantID > 0 && out.StateEvents[0].Slots[sIdx].AugmentID != wantID {
				t.Fatalf("r325 frame %s slot %d got id=%d want %d", it.File, sIdx, out.StateEvents[0].Slots[sIdx].AugmentID, wantID)
			}
		}
	}

	for _, fx := range r328Fixtures {
		it := fx.meta
		gate := EvaluateMayhemGate(fx.view, r328Manifest.GameRect, 1.0, nil, nil)
		if gate.Present != it.ExpectedPresent || gate.CardCount != it.ExpectedCardCount {
			t.Fatalf("r328 frame %s gate mismatch: got present=%v cards=%d, want present=%v cards=%d",
				it.File, gate.Present, gate.CardCount, it.ExpectedPresent, it.ExpectedCardCount)
		}
		if !it.ExpectedPresent || it.Occluded {
			continue
		}
		verifiedPresent++
		ocr := &fixtureSlotOCR{available: true, layout: gate.Layout, titles: it.MockOCRTitles}
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})
		eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: r328Manifest.GameRect, DPIScale: 1.0, Timestamp: t0})
		out := eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: r328Manifest.GameRect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(out.StateEvents) != 1 || !out.StateEvents[0].Visible || out.StateEvents[0].Page != MayhemPageAugment {
			t.Fatalf("r328 frame %s regressed: phase=%v states=%+v diags=%+v", it.File, eng.Phase(), out.StateEvents, out.DiagEvents)
		}
		if len(out.DiagEvents) > 0 && out.DiagEvents[0].Payload["page"] != MayhemPageAugment {
			t.Fatalf("r328 frame %s diag missing page=augment: %+v", it.File, out.DiagEvents)
		}
		// 对未悬停稳态帧，确保发射了带 page=augment 的轮次观察日志且绝不误判为 forge。
		if it.Phase == "stable" || it.Phase == "stable_healthbar" {
			if len(out.DiagEvents) == 0 || out.DiagEvents[0].Payload["page"] != MayhemPageAugment {
				t.Fatalf("r328 stable frame %s expected page=augment diag, got %+v", it.File, out.DiagEvents)
			}
		}
	}
	if verifiedPresent == 0 {
		t.Fatal("expected verified present frames > 0")
	}

	// 2. 校验真实风格白银海克斯（带 2 字分类标签胶囊「功能/综合/防御」+ 含「属性！」白银海克斯）完全不受影响，且后续帧零重复副标签 OCR。
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	silverCat := []MayhemCatalogEntry{
		{ID: 1404, Name: "属性！", Rarity: MayhemRaritySilver, IconKey: "stats", IconVec: r327SynthIconVec(1404)},
		{ID: 1314, Name: "强力护盾", Rarity: MayhemRaritySilver, IconKey: "shield_a", IconVec: r327SynthIconVec(1314)},
		{ID: 2144, Name: "加固护盾", Rarity: MayhemRaritySilver, IconKey: "shield_b", IconVec: r327SynthIconVec(2144)},
	}
	silverFrame := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1404, 1314, 2144}, nil, nil)
	silverFrame = r328T47PaintSubTagCapsule(silverFrame, lay3, 0.095)

	ocr := &r328T47RectAwareOCR{available: true}
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "属性！", 1: "强力护盾", 2: "加固护盾"},
		map[int]string{0: "综合", 1: "防御", 2: "功能"},
	)
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(silverCat, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	out1 := eng.ProcessFrame(MayhemFrameInput{View: silverFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if eng.Phase() != MayhemPhaseActive || len(out1.StateEvents) != 1 || !out1.StateEvents[0].Visible || out1.StateEvents[0].Rarity != MayhemRaritySilver || out1.StateEvents[0].Page != MayhemPageAugment {
		t.Fatalf("real silver augment frame must remain visible augment: phase=%v states=%+v", eng.Phase(), out1.StateEvents)
	}
	if out1.StateEvents[0].Slots[0].AugmentID != 1404 || out1.StateEvents[0].Slots[1].AugmentID != 1314 || out1.StateEvents[0].Slots[2].AugmentID != 2144 {
		t.Fatalf("unexpected silver augment IDs: %+v", out1.StateEvents[0].Slots)
	}
	if len(out1.DiagEvents) != 1 || out1.DiagEvents[0].Payload["page"] != MayhemPageAugment {
		t.Fatalf("expected silver augment diag with page=augment, got %+v", out1.DiagEvents)
	}
	ocr.mu.Lock()
	subCallsAfterEnter := ocr.subTagCalls
	ocr.mu.Unlock()
	for k := 1; k <= 4; k++ {
		eng.ProcessFrame(MayhemFrameInput{View: silverFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(k) * 55 * time.Millisecond)})
	}
	ocr.mu.Lock()
	subCallsAfterSteady := ocr.subTagCalls
	ocr.mu.Unlock()
	if subCallsAfterSteady != subCallsAfterEnter {
		t.Fatalf("verified silver augment round must not repeat subtag OCR on steady frames: before=%d after=%d", subCallsAfterEnter, subCallsAfterSteady)
	}
}

func TestR328T47ForgeToAugmentAndAugmentToForgeTransitions(t *testing.T) {
	manifest, forgeView := loadR328T47ForgeFixture(t)
	rect := manifest.GameRect // 1280x720
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)

	bundled := BuildBundledMayhemCatalog()
	// 构造 1280x720 的干净空战场帧与两轮不同海克斯帧（用真实白银和黄金海克斯）。
	emptyImg := image.NewRGBA(image.Rect(0, 0, rect.W, rect.H))
	for i := 0; i < len(emptyImg.Pix); i += 4 {
		emptyImg.Pix[i], emptyImg.Pix[i+1], emptyImg.Pix[i+2], emptyImg.Pix[i+3] = 32, 42, 48, 255
	}
	emptyView := NewMayhemPixelViewFromImage(emptyImg, image.Point{})

	// 取出两个真实 1280x720 海克斯夹具帧（v1 棱彩 + v3 黄金）用于锻造器 <-> 真机海克斯切换测试！
	_, r328Fixtures := loadR328T40Fixtures(t)
	var v1Pris, v3Gold r328T40LoadedFrame
	for _, fx := range r328Fixtures {
		switch filepath.Base(fx.meta.File) {
		case "v1-00000ms.jpg":
			v1Pris = fx
		case "v3-01500ms.jpg":
			v3Gold = fx
		}
	}
	if v1Pris.view.Empty() || v3Gold.view.Empty() {
		t.Fatal("failed to locate v1-00000ms.jpg and v3-01500ms.jpg in mayhem-r328 fixtures")
	}

	t.Run("ForgeThenBlankThenRealAugment", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 1. 锻造器页出现 3 帧 -> 判锻造器并静默隐藏。
		eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outForge := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(outForge.StateEvents) != 1 || outForge.StateEvents[0].Visible || outForge.StateEvents[0].Page != MayhemPageForge {
			t.Fatalf("expected forge hide event, got %+v", outForge.StateEvents)
		}
		outForgeStay := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		if len(outForgeStay.StateEvents) != 0 {
			t.Fatalf("expected silence while staying on forge page, got %+v", outForgeStay.StateEvents)
		}

		// 2. 离开锻造器页仅 1 帧空屏 -> 立刻清除 forgeSuppressed。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 3. 马上弹出真实海克斯页（v1 棱彩三卡 [1054, 1048, 1011]）-> 立即正常识别为第 1 轮！
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
			map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
		)
		outAug := eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if len(outAug.StateEvents) == 0 {
			outAug = eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(380 * time.Millisecond)})
		}
		if eng.Phase() != MayhemPhaseActive || len(outAug.StateEvents) != 1 || !outAug.StateEvents[0].Visible || outAug.StateEvents[0].Round != 1 || outAug.StateEvents[0].Page != MayhemPageAugment {
			t.Fatalf("expected immediate Round 1 augment recognition after leaving forge, phase=%v states=%+v", eng.Phase(), outAug.StateEvents)
		}
		if outAug.StateEvents[0].Slots[0].AugmentID != 1054 || outAug.StateEvents[0].Slots[1].AugmentID != 1048 || outAug.StateEvents[0].Slots[2].AugmentID != 1011 {
			t.Fatalf("unexpected augment IDs after forge: %+v", outAug.StateEvents[0].Slots)
		}
	})

	t.Run("ForgeDirectlyToAugmentWithoutBlankFrame", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})

		// 无空屏直接切到真实海克斯页（v3 黄金三卡 [1326, 3081, 2116]）。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "夜狩", 1: "命运之武器", 2: "威能之追求"},
			map[int]string{0: "功能", 1: "综合", 2: "伤害"},
		)
		out1 := eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		out2 := out1
		if len(out2.StateEvents) == 0 {
			out2 = eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(220 * time.Millisecond)})
		}
		if eng.Phase() != MayhemPhaseActive || len(out2.StateEvents) != 1 || !out2.StateEvents[0].Visible || out2.StateEvents[0].Round != 1 || out2.StateEvents[0].Rarity != MayhemRarityGold {
			t.Fatalf("expected direct switch forge->augment to recognize Round 1 gold, phase=%v states=%+v", eng.Phase(), out2.StateEvents)
		}
	})

	t.Run("Round1AugmentThenForgeDoesNotPolluteRound2OrSuspendedMemory", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 1. 第 1 轮海克斯（v1 棱彩）正常识别并硬锁 -> 选完后消失挂起。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
			map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
		)
		outR1 := eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if len(outR1.StateEvents) == 0 {
			outR1 = eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
		}
		if len(outR1.StateEvents) != 1 || outR1.StateEvents[0].Round != 1 {
			t.Fatalf("expected Round 1 appear, got %+v", outR1.StateEvents)
		}
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(120 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(180 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("expected suspended round 1 after disappear, got completed=%d current=%d", eng.CompletedRounds(), eng.CurrentRound())
		}

		// 2. 弹出属性锻造器页 -> 必须隐藏且不递增 CompletedRounds、不覆写第 1 轮挂起快照。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(300 * time.Millisecond)})
		outForge := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(380 * time.Millisecond)})
		if len(outForge.StateEvents) != 1 || outForge.StateEvents[0].Visible || outForge.StateEvents[0].Page != MayhemPageForge {
			t.Fatalf("expected forge suppression between rounds, got %+v", outForge.StateEvents)
		}
		if eng.CompletedRounds() != 0 {
			t.Fatalf("forge page must not inflate completedRounds, got %d", eng.CompletedRounds())
		}

		// 3. 离开锻造器页后，真正弹出第 2 轮黄金海克斯（v3）-> 准确推进到 Round=2（绝不跳成 Round=3）。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(460 * time.Millisecond)})
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "夜狩", 1: "命运之武器", 2: "威能之追求"},
			map[int]string{0: "功能", 1: "综合", 2: "伤害"},
		)
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(540 * time.Millisecond)})
		if len(outR2.StateEvents) == 0 {
			outR2 = eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(600 * time.Millisecond)})
		}
		if eng.Phase() != MayhemPhaseActive || len(outR2.StateEvents) != 1 || !outR2.StateEvents[0].Visible || outR2.StateEvents[0].Round != 2 || eng.CompletedRounds() != 1 {
			t.Fatalf("expected clean Round 2 after forge page, phase=%v completed=%d states=%+v", eng.Phase(), eng.CompletedRounds(), outR2.StateEvents)
		}
	})

	t.Run("ActiveAugmentDirectlySwitchedToForgeHidesImmediately", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 1. 第 1 轮棱彩海克斯硬锁活跃中。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
			map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
		)
		eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive {
			t.Fatalf("expected Active phase before direct forge switch, got %v", eng.Phase())
		}

		// 2. 无空屏直接切入锻造器页（连续偏离停稳后影子识别识别出锻造器）-> 立刻发强制真隐藏并退回 Idle 静默态。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		var hideEv *MayhemRecognizerStateEvent
		for k := 1; k <= 4; k++ {
			out := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(60+k*60) * time.Millisecond)})
			for i := range out.StateEvents {
				if !out.StateEvents[i].Visible && out.StateEvents[i].Page == MayhemPageForge {
					ev := out.StateEvents[i]
					hideEv = &ev
				}
			}
		}
		if hideEv == nil || !hideEv.ForceNativeHide || eng.Phase() != MayhemPhaseIdle {
			t.Fatalf("expected active->forge direct switch to emit ForceNativeHide and return Idle, hideEv=%+v phase=%v", hideEv, eng.Phase())
		}
	})
}

func TestR328T47OverlayStreamForgeForceNativeHideEndToEnd(t *testing.T) {
	a, _ := r325T11NewTestApp(t)
	a.token = "r328-t47-token"
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.inGameOverlayEmit = true
	hub.heartbeatInterval = time.Hour
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:       true,
			Visible:     true,
			Foreground:  true,
			ScaleFactor: 1.0,
			ClientRect:  MayhemWindowRect{W: 1280, H: 720},
		}, true
	}
	hub.loadInGameHeroFn = func(_ context.Context, champID int) (*mayhemInGameHeroData, error) {
		return &mayhemInGameHeroData{
			ChampionID:      champID,
			Patch:           "16.24",
			ChampionWinRate: 0.51,
			AugmentNames:    map[int64]string{1054: "物法皆修", 1048: "珠光护手", 1011: "你摸不到"},
			Stages: map[int]map[int64]mayhemInGameAugmentStat{
				1: {
					1054: {Tier: "S", WinRate: 0.55, PickRate: 0.12, StageRank: 2, StageTotal: 40, Games: 5000},
					1048: {Tier: "OP", WinRate: 0.57, PickRate: 0.15, StageRank: 1, StageTotal: 40, Games: 6000},
					1011: {Tier: "A", WinRate: 0.52, PickRate: 0.08, StageRank: 9, StageTotal: 40, Games: 3000},
				},
			},
			Styles: []MayhemStyle{},
		}, nil
	}
	hub.mu.Unlock()

	webFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv := httptest.NewServer(a.newLocalUIMux(webFS))
	defer srv.Close()

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/mayhem/overlay-stream", nil)
	req.Header.Set("X-Local-Token", a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE failed: %v", err)
	}
	defer resp.Body.Close()

	frames := startR325T13SSEReader(resp.Body)
	waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data == "ready" })

	// 1. 先推送海克斯可见态。
	fg := true
	a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
		GameIDHash:  "t47-e2e",
		ChampionID:  145,
		Patch:       "16.24",
		DPIScale:    1.0,
		Foreground:  &fg,
		OverlayEmit: true,
		Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Type:      MayhemMsgState,
			Seq:       1,
			Visible:   true,
			Trigger:   MayhemTriggerAppear,
			Page:      MayhemPageAugment,
			Round:     1,
			Rarity:    MayhemRarityPrismatic,
			CardCount: 3,
			GameRect:  MayhemRecognizerRect{W: 1280, H: 720},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1054, Confidence: 0.95},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1048, Confidence: 0.95},
				{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1011, Confidence: 0.95},
			},
		},
	})
	visFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data != "ready" })
	var visMsg MayhemOverlayInGameMessage
	if err := json.Unmarshal([]byte(visFrame.Data), &visMsg); err != nil || !visMsg.Visible {
		t.Fatalf("expected visible in-game SSE message, got %q (err=%v)", visFrame.Data, err)
	}

	// 2. 收到属性锻造器强制真隐藏事件 -> SSE 必须下发 forceNativeHide=true 的 hide 指令（不销毁英雄缓存）。
	a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
		GameIDHash:  "t47-e2e",
		ChampionID:  145,
		Patch:       "16.24",
		OverlayEmit: true,
		State: MayhemRecognizerStateEvent{
			Type:            MayhemMsgState,
			Seq:             2,
			Visible:         false,
			Trigger:         MayhemTriggerDisappear,
			Page:            MayhemPageForge,
			ForceNativeHide: true,
			Rarity:          MayhemRaritySilver,
		},
	})
	hideFrame := waitR325T13SSEFrame(t, frames, 2*time.Second, func(f r325T13SSEFrame) bool { return f.Data != "ready" })
	var hideMsg MayhemOverlayHideMessage
	if err := json.Unmarshal([]byte(hideFrame.Data), &hideMsg); err != nil {
		t.Fatalf("unmarshal hide frame failed: %v (raw=%q)", err, hideFrame.Data)
	}
	if hideMsg.Type != "hide" || hideMsg.Target != mayhemOverlayTargetInGame || hideMsg.Destroy || !hideMsg.ForceNativeHide {
		t.Fatalf("expected non-destroy forceNativeHide hide message on forge page, got %+v", hideMsg)
	}

	// 核实没有遗留 inGameVisible，且未清空已缓存英雄数据。
	hub.mu.Lock()
	inGameVis := hub.cache.inGameVisible
	hub.mu.Unlock()
	if inGameVis {
		t.Fatal("expected hub.cache.inGameVisible=false after forge hide")
	}
}

// r328T47BinarizedRectAwareOCR 同时实现 MayhemTitleOCR 与 MayhemBinarizedTitleOCR，
// 用于精确复现单帧二值化限额（mayhemMaxBinarizedOCRPerFrame=1）与副标签探测节流行为。
type r328T47BinarizedRectAwareOCR struct {
	mu             sync.Mutex
	available      bool
	layout         MayhemPanelLayout
	rawTitles      map[int]string
	binTitles      map[int]string
	subTags        map[int]string
	rawTitleCalls  int
	binTitleCalls  int
	subTagCalls    int
	totalCalls     int
	frameCallDelta int
}

func (o *r328T47BinarizedRectAwareOCR) Available() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.available
}

func (o *r328T47BinarizedRectAwareOCR) resetFrameDelta() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	d := o.frameCallDelta
	o.frameCallDelta = 0
	return d
}

func (o *r328T47BinarizedRectAwareOCR) RecognizeTitle(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.totalCalls++
	o.frameCallDelta++
	cx := (rect.Min.X + rect.Max.X) / 2
	cy := (rect.Min.Y + rect.Max.Y) / 2
	for i, s := range o.layout.Slots {
		if cx < s.CardRect.Min.X || cx > s.CardRect.Max.X {
			continue
		}
		if cy >= s.SubTagRect.Min.Y && cy <= s.SubTagRect.Max.Y {
			o.subTagCalls++
			if txt, ok := o.subTags[i]; ok && txt != "" {
				return MayhemOCRResult{Text: txt, Confidence: 0.94}, nil
			}
			return MayhemOCRResult{}, nil
		}
		o.rawTitleCalls++
		if txt, ok := o.rawTitles[i]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.92}, nil
		}
		return MayhemOCRResult{}, nil
	}
	return MayhemOCRResult{}, nil
}

func (o *r328T47BinarizedRectAwareOCR) RecognizeTitleBinarized(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.totalCalls++
	o.frameCallDelta++
	o.binTitleCalls++
	cx := (rect.Min.X + rect.Max.X) / 2
	for i, s := range o.layout.Slots {
		if cx < s.CardRect.Min.X || cx > s.CardRect.Max.X {
			continue
		}
		if txt, ok := o.binTitles[i]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.95}, nil
		}
		return MayhemOCRResult{}, nil
	}
	return MayhemOCRResult{}, nil
}

// r328T47ScaleViewLuma 按比例缩放图像 RGB 亮度，用于构造淡入爬升动画帧（如 75% 亮度 -> 100% 亮度）。
func r328T47ScaleViewLuma(src MayhemPixelView, factor float64) MayhemPixelView {
	pix := make([]byte, len(src.Pix))
	copy(pix, src.Pix)
	for i := 0; i+3 < len(pix); i += 4 {
		for c := 0; c < 3; c++ {
			v := int(float64(pix[i+c]) * factor)
			if v < 0 {
				v = 0
			} else if v > 255 {
				v = 255
			}
			pix[i+c] = uint8(v)
		}
	}
	out := src
	out.Pix = pix
	return out
}

// TestR328T47Rework1Defense4aNoFalseKillRealAugments 回归验证审查缺陷 B1：
// 1. 单帧二值化限额=1 下，3 张缺图标真实海克斯原图 OCR 均残缺时，不得因防线 4a 在首帧被误杀，且已确认非锻造副标签时严禁触发 4a；
// 2. 即使副标签为空，未全部试过二值化前仍不得触发 4a，待 250ms 重试帧补齐二值化即可正确识出真实海克斯；
// 3. 真正三格均不在词典且副标签为空的非海克斯页，在全部槽完成二值化后仍由防线 4a 准确拦截。
func TestR328T47Rework1Defense4aNoFalseKillRealAugments(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)

	// 构造 3 张在词典内但无图标模板的真实黄金海克斯（3081/3082/3083），确保全部跌落 OCR。
	catalog := []MayhemCatalogEntry{
		{ID: 3081, Name: "命运之武器", Rarity: MayhemRarityGold},
		{ID: 3082, Name: "虚空之祝福", Rarity: MayhemRarityGold},
		{ID: 3083, Name: "星界赐福", Rarity: MayhemRarityGold},
	}
	frame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{3081, 3082, 3083}, nil, nil)
	frame = r328T47PaintSubTagCapsule(frame, lay3, 0.095)

	t.Run("RealAugmentsWithNonForgeSubTagAndBinarizedRecovery", func(t *testing.T) {
		ocr := &r328T47BinarizedRectAwareOCR{
			available: true,
			layout:    lay3,
			rawTitles: map[int]string{0: "命之", 1: "虚之", 2: "星赐"},
			binTitles: map[int]string{0: "命之", 1: "虚空之祝福", 2: "星界赐福"},
			subTags:   map[int]string{0: "综合", 1: "伤害", 2: "功能"},
		}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 首帧入场（第 1 帧 Appearing，第 2 帧 enterActive）：槽 0 试过二值化仍残缺，槽 1/2 仅原图残缺，副标签读出真实标签。
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outEnter := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(outEnter.StateEvents) != 1 || !outEnter.StateEvents[0].Visible || outEnter.StateEvents[0].Page != MayhemPageAugment {
			t.Fatalf("B1 regression: real gold augments falsely killed on enter frame: phase=%v states=%+v diags=%+v", eng.Phase(), outEnter.StateEvents, outEnter.DiagEvents)
		}
		for _, dg := range outEnter.DiagEvents {
			if dg.Event == "mayhem_page_classified" && dg.Payload["page"] == MayhemPageForge {
				t.Fatalf("B1 regression: must not classify real augments as forge, got %+v", dg)
			}
		}

		// 250ms 后 unknown 自动重试触发槽 1/2 二值化补识 -> 准确识别出 3082 与 3083。
		outRetry := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive {
			t.Fatalf("expected Active phase after binarized retry, got %v", eng.Phase())
		}
		var got1, got2 int64
		for _, ev := range outRetry.StateEvents {
			if ev.Visible && len(ev.Slots) == 3 {
				got1 = ev.Slots[1].AugmentID
				got2 = ev.Slots[2].AugmentID
			}
		}
		if got1 != 3082 || got2 != 3083 {
			t.Fatalf("expected binarized retry to recover slots 1/2 = 3082/3083, got %d/%d (events=%+v)", got1, got2, outRetry.StateEvents)
		}
	})

	t.Run("RealAugmentsNonForgeSubTagBlocks4aEvenAfterAllBinarizedTried", func(t *testing.T) {
		// 即使三格原图和二值化均未匹配词典（例如新赛季刚上线未入词典的新海克斯），只要副标签确认非锻造器，绝不得由 4a 误杀。
		ocr := &r328T47BinarizedRectAwareOCR{
			available: true,
			layout:    lay3,
			rawTitles: map[int]string{0: "命之", 1: "虚之", 2: "星赐"},
			binTitles: map[int]string{0: "命之", 1: "虚之", 2: "星赐"},
			subTags:   map[int]string{0: "综合", 1: "伤害", 2: "功能"},
		}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		outRetry := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive {
			t.Fatalf("verified non-forge subtag must prevent defense 4a false kill even after all binarized tried, phase=%v states=%+v", eng.Phase(), outRetry.StateEvents)
		}
		for _, ev := range outRetry.StateEvents {
			if ev.Page == MayhemPageForge {
				t.Fatalf("unexpected forge hide when subtag verified non-forge: %+v", ev)
			}
		}
	})

	t.Run("RealAugmentsEmptySubTagWaitsForAllBinarizedBefore4a", func(t *testing.T) {
		// 副标签读空时，首帧因槽 1/2 尚未尝试二值化不得触发 4a；250ms 重试帧二值化读出 3082/3083 救回真海克斯。
		ocr := &r328T47BinarizedRectAwareOCR{
			available: true,
			layout:    lay3,
			rawTitles: map[int]string{0: "命之", 1: "虚之", 2: "星赐"},
			binTitles: map[int]string{0: "命之", 1: "虚空之祝福", 2: "星界赐福"},
			subTags:   map[int]string{},
		}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outEnter := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(outEnter.StateEvents) != 1 || !outEnter.StateEvents[0].Visible {
			t.Fatalf("must not fire defense 4a before slots 1/2 tried binarized OCR: phase=%v states=%+v", eng.Phase(), outEnter.StateEvents)
		}
		outRetry := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(outRetry.StateEvents) != 1 || outRetry.StateEvents[0].Slots[1].AugmentID != 3082 || outRetry.StateEvents[0].Slots[2].AugmentID != 3083 {
			t.Fatalf("expected binarized retry recovery with empty subtag, phase=%v states=%+v", eng.Phase(), outRetry.StateEvents)
		}
	})

	t.Run("TrueOutOfCatalogPageTriggers4aAfterAllSlotsBinarized", func(t *testing.T) {
		// 真正全部不在词典且副标签读空的页面，待全部 3 槽都试过二值化后仍全未知，防线 4a 正常拦截。
		ocr := &r328T47BinarizedRectAwareOCR{
			available: true,
			layout:    lay3,
			rawTitles: map[int]string{0: "阿尔法增幅", 1: "贝塔核心", 2: "伽马矩阵"},
			binTitles: map[int]string{0: "阿尔法增幅", 1: "贝塔核心", 2: "伽马矩阵"},
			subTags:   map[int]string{},
		}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		outRetry := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseIdle || len(outRetry.StateEvents) != 1 || outRetry.StateEvents[0].Visible || outRetry.StateEvents[0].Page != MayhemPageForge || !outRetry.StateEvents[0].ForceNativeHide {
			t.Fatalf("expected defense 4a after all 3 slots tried binarized OCR, phase=%v states=%+v", eng.Phase(), outRetry.StateEvents)
		}
		if len(outRetry.DiagEvents) != 1 || outRetry.DiagEvents[0].Payload["reason"] != "all_slots_out_of_catalog" {
			t.Fatalf("expected reason=all_slots_out_of_catalog, got %+v", outRetry.DiagEvents)
		}
	})
}

// TestR328T47Rework1FadeInNoFlashAndPendingRoundRollback 回归验证审查缺陷 B2：
// 1. 锻造器页淡入未停稳时（全槽 loading），首帧不发射 Visible:true 骨架屏，停稳分类后直接隐藏（0 次闪现）；
// 2. 第 1 轮海克斯挂起后弹淡入锻造器（无论走 pendingRoundCheck 落定还是卡数跳变 advance），均无损回滚 completedRounds 与 suspended；
// 3. 真海克斯页淡入与稳态均不晚于改前（N6 零退化，淡入有效 Ready 卡反而提前 1 帧）。
func TestR328T47Rework1FadeInNoFlashAndPendingRoundRollback(t *testing.T) {
	manifest, forgeView := loadR328T47ForgeFixture(t)
	rect := manifest.GameRect // 1280x720
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 19, 10, 0, 0, time.UTC)

	bundled := BuildBundledMayhemCatalog()
	forgeFade75 := r328T47ScaleViewLuma(forgeView, 0.75)
	forgeFade88 := r328T47ScaleViewLuma(forgeView, 0.88)

	emptyImg := image.NewRGBA(image.Rect(0, 0, rect.W, rect.H))
	for i := 0; i < len(emptyImg.Pix); i += 4 {
		emptyImg.Pix[i], emptyImg.Pix[i+1], emptyImg.Pix[i+2], emptyImg.Pix[i+3] = 32, 42, 48, 255
	}
	emptyView := NewMayhemPixelViewFromImage(emptyImg, image.Point{})

	_, r328Fixtures := loadR328T40Fixtures(t)
	var v1Pris, v3Gold r328T40LoadedFrame
	for _, fx := range r328Fixtures {
		switch filepath.Base(fx.meta.File) {
		case "v1-00000ms.jpg":
			v1Pris = fx
		case "v3-01500ms.jpg":
			v3Gold = fx
		}
	}

	t.Run("IdleFadeInForgeNeverFlashesVisibleSkeleton", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 多帧亮度爬升（75% -> 88% -> 100% -> 100% -> 100%）。
		seq := []MayhemPixelView{forgeFade75, forgeFade88, forgeView, forgeView, forgeView}
		var allStates []MayhemRecognizerStateEvent
		var allDiags []MayhemRecognizerDiagEvent
		for idx, vw := range seq {
			out := eng.ProcessFrame(MayhemFrameInput{View: vw, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(idx) * 55 * time.Millisecond)})
			allStates = append(allStates, out.StateEvents...)
			allDiags = append(allDiags, out.DiagEvents...)
		}
		for _, st := range allStates {
			if st.Visible {
				t.Fatalf("B2(b) regression: fade-in forge page flashed Visible=true skeleton: %+v", allStates)
			}
		}
		if len(allStates) != 1 || allStates[0].Page != MayhemPageForge || !allStates[0].ForceNativeHide {
			t.Fatalf("expected single forceNativeHide forge event after fade-in stabilizes, got %+v", allStates)
		}
		if len(allDiags) != 1 || allDiags[0].Event != "mayhem_page_classified" {
			t.Fatalf("expected single mayhem_page_classified diag, got %+v", allDiags)
		}
		if eng.Phase() != MayhemPhaseIdle || eng.CompletedRounds() != 0 {
			t.Fatalf("expected Idle and completedRounds=0, got phase=%v completed=%d", eng.Phase(), eng.CompletedRounds())
		}
	})

	t.Run("SuspendedRound1ThenFadeInForgeRollsBackPendingPreCleanly", func(t *testing.T) {
		ocr := &r328T47RectAwareOCR{available: true}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 1. 第 1 轮棱彩海克斯识别锁定 -> 收起挂起。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
			map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
		)
		eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(165 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("expected suspended round 1, got completed=%d current=%d", eng.CompletedRounds(), eng.CurrentRound())
		}

		// 2. 弹出淡入锻造器（75% -> 100% -> 100% -> 100%），触发 pendingRoundCheck -> advance -> forge 回滚。
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		var forgeStates []MayhemRecognizerStateEvent
		for idx, vw := range []MayhemPixelView{forgeFade75, forgeView, forgeView, forgeView} {
			out := eng.ProcessFrame(MayhemFrameInput{View: vw, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(250+idx*55) * time.Millisecond)})
			forgeStates = append(forgeStates, out.StateEvents...)
		}
		for _, st := range forgeStates {
			if st.Visible {
				t.Fatalf("B2 regression: fade-in forge after suspended round flashed Visible=true: %+v", forgeStates)
			}
		}
		if len(forgeStates) != 1 || forgeStates[0].Page != MayhemPageForge || !forgeStates[0].ForceNativeHide {
			t.Fatalf("expected single forceNativeHide forge event, got %+v", forgeStates)
		}
		// 关键校验：completedRounds 未被污染、上轮挂起快照完好无损！
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("B2(a) regression: completedRounds/currentRound polluted after fade-in forge: completed=%d current=%d",
				eng.CompletedRounds(), eng.CurrentRound())
		}
		eng.mu.Lock()
		suspValid := eng.suspended.valid
		suspRound := eng.suspended.round
		suspIDs := [3]int64{eng.suspended.slots[0].state.AugmentID, eng.suspended.slots[1].state.AugmentID, eng.suspended.slots[2].state.AugmentID}
		eng.mu.Unlock()
		if !suspValid || suspRound != 1 || suspIDs != [3]int64{1054, 1048, 1011} {
			t.Fatalf("B2(a) regression: suspended round 1 snapshot corrupted: valid=%v round=%d ids=%v", suspValid, suspRound, suspIDs)
		}

		// 3. 离开锻造器后重新展开第 1 轮原卡 -> 无损恢复 Round=1；随后切第 2 轮黄金卡 -> 准确推进 Round=2。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(520 * time.Millisecond)})
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
			map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
		)
		outResume := eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(580 * time.Millisecond)})
		if len(outResume.StateEvents) != 1 || !outResume.StateEvents[0].Visible || outResume.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 {
			t.Fatalf("expected clean Round 1 resume after fade-in forge, completed=%d events=%+v", eng.CompletedRounds(), outResume.StateEvents)
		}
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(700 * time.Millisecond)})
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "夜狩", 1: "命运之武器", 2: "威能之追求"},
			map[int]string{0: "功能", 1: "综合", 2: "伤害"},
		)
		eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(760 * time.Millisecond)})
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(820 * time.Millisecond)})
		if len(outR2.StateEvents) != 1 || !outR2.StateEvents[0].Visible || outR2.StateEvents[0].Round != 2 || eng.CompletedRounds() != 1 {
			t.Fatalf("expected clean Round 2 after Round 1 resume, completed=%d events=%+v", eng.CompletedRounds(), outR2.StateEvents)
		}
	})

	t.Run("FourCardSuspendedThenThreeCardFadeInForgeRollsBackAdvance", func(t *testing.T) {
		// 覆盖 enterActive 因卡数变化（4 卡 -> 3 卡）直接走 mayhemSuspendAdvance，
		// 但因淡入全 loading 暂缓 appear，待停稳判锻造器后无损回滚 completedRounds 与 4 卡挂起快照。
		fourRect := MayhemRecognizerRect{W: 1920, H: 1080}
		fourCat := []MayhemCatalogEntry{
			{ID: 1101, Name: "四卡甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "四卡乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "四卡丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1103)},
			{ID: 1104, Name: "四卡丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1104)},
		}
		fourView := r327BuildCardsPanelFrame(fourRect, MayhemRarityGold, []int64{1101, 1102, 1103, 1104}, nil, nil)
		fourEmpty := r327CachedBasePanelFrame(fourRect, 4, MayhemRarityGold, false, true)

		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
			map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(fourCat, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 1. 4 卡第 1 轮出现并收起挂起。
		eng.ProcessFrame(MayhemFrameInput{View: fourView, GameRect: fourRect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: fourView, GameRect: fourRect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: fourEmpty, GameRect: fourRect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: fourEmpty, GameRect: fourRect, DPIScale: 1.0, Timestamp: t0.Add(165 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("expected 4-card suspended round 1, got completed=%d current=%d", eng.CompletedRounds(), eng.CurrentRound())
		}

		// 2. 弹出 3 卡淡入锻造器（enterActive 直接 advance 但全槽 loading 暂缓）-> 停稳后判 forge 并无损回滚。
		var states []MayhemRecognizerStateEvent
		for idx, vw := range []MayhemPixelView{forgeFade75, forgeView, forgeView} {
			out := eng.ProcessFrame(MayhemFrameInput{View: vw, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(250+idx*55) * time.Millisecond)})
			states = append(states, out.StateEvents...)
		}
		for _, st := range states {
			if st.Visible {
				t.Fatalf("4->3 fade-in forge must not flash Visible=true: %+v", states)
			}
		}
		if len(states) != 1 || states[0].Page != MayhemPageForge || !states[0].ForceNativeHide {
			t.Fatalf("expected single forceNativeHide forge event, got %+v", states)
		}
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("expected rollback of completedRounds=0 currentRound=1, got completed=%d current=%d", eng.CompletedRounds(), eng.CurrentRound())
		}
		eng.mu.Lock()
		valid := eng.suspended.valid && eng.suspended.cardCount == 4 && eng.suspended.slots[3].state.AugmentID == 1104
		eng.mu.Unlock()
		if !valid {
			t.Fatal("expected 4-card suspended round 1 snapshot fully preserved after 3-card fade-in forge rollback")
		}
	})

	t.Run("RealAugmentFadeInOverlayLatencyNotDelayed", func(t *testing.T) {
		// 验证真海克斯页淡入（75% -> 100% -> 100%）零空 loading 骨架屏，且第 3 帧停稳即刻出完整 Ready 叠加层（比改前第 4 帧快 1 帧）。
		v3Fade75 := r328T47ScaleViewLuma(v3Gold.view, 0.75)
		ocr := &r328T47RectAwareOCR{available: true}
		ocr.setLayoutAndTexts(lay3,
			map[int]string{0: "夜狩", 1: "命运之武器", 2: "威能之追求"},
			map[int]string{0: "功能", 1: "综合", 2: "伤害"},
		)
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(bundled, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		firstVisFrame, firstReadyFrame := -1, -1
		for idx, vw := range []MayhemPixelView{v3Fade75, v3Gold.view, v3Gold.view, v3Gold.view} {
			out := eng.ProcessFrame(MayhemFrameInput{View: vw, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(idx) * 55 * time.Millisecond)})
			for _, ev := range out.StateEvents {
				if ev.Visible {
					readyCnt, loadCnt := 0, 0
					for _, s := range ev.Slots {
						if s.Status == MayhemSlotStatusReady {
							readyCnt++
						} else if s.Status == MayhemSlotStatusLoading {
							loadCnt++
						}
					}
					if loadCnt == len(ev.Slots) {
						t.Fatalf("frame %d should not flash all-loading skeleton: %+v", idx+1, ev)
					}
					if firstVisFrame < 0 {
						firstVisFrame = idx + 1
					}
					if firstReadyFrame < 0 && readyCnt == 3 {
						firstReadyFrame = idx + 1
					}
				}
			}
		}
		// R329 T59 引入余辉清晰帧试评后，第 2 帧（100% 清晰真海克斯）即完整通过分类并出 3/3 Ready（严守第 1 帧 75% 淡入不抢发、零空骨架屏且不晚于第 3 帧）。
		if firstVisFrame < 2 || firstVisFrame > 3 || firstReadyFrame != firstVisFrame {
			t.Fatalf("expected fade-in real augment ready overlay at frame 2..3 without skeleton flash, got vis=%d ready=%d",
				firstVisFrame, firstReadyFrame)
		}
	})
}

// TestR328T47Rework1ActiveAugmentDirectSwitchToForgeNoPollution 回归验证审查缺陷 B3：
// 活跃棱彩海克斯无空屏直切白银锻造器（且槽 2 图标与白银海克斯全池唯一撞图），再切回海克斯页：
// 1. 提交 D17 记忆前完成锻造器裁决，绝不推送假卡给前端，绝不污染 D17 与挂起快照；
// 2. enterForgeSuppressed 优先采用有效 gate.Rarity（silver），停留 12 帧不二次触发 hide/diag/OCR；
// 3. 切回海克斯页后无损恢复原轮次与纯净槽位 ID。
func TestR328T47Rework1ActiveAugmentDirectSwitchToForgeNoPollution(t *testing.T) {
	manifest, forgeView := loadR328T47ForgeFixture(t)
	rect := manifest.GameRect // 1280x720
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 19, 20, 0, 0, time.UTC)

	bundled := BuildBundledMayhemCatalog()
	// 在词典中注入一张图标与锻造器槽 2（坚不可摧碎片）完全一致的白银假海克斯（2999），复现单槽图标撞图绕过风险。
	forgeSlot2Vec, ok := ExtractMayhemIconVector(forgeView, lay3.Slots[2].IconRect)
	if !ok {
		t.Fatal("extract forge slot 2 icon failed")
	}
	catalogWithCollision := append([]MayhemCatalogEntry{}, bundled...)
	catalogWithCollision = append(catalogWithCollision, MayhemCatalogEntry{
		ID:      2999,
		Name:    "伪撞图白银盾",
		Rarity:  MayhemRaritySilver,
		IconKey: "fake_silver_collide_2999",
		IconVec: append([]byte(nil), forgeSlot2Vec[:]...),
	})

	_, r328Fixtures := loadR328T40Fixtures(t)
	var v1Pris, v3Gold r328T40LoadedFrame
	for _, fx := range r328Fixtures {
		switch filepath.Base(fx.meta.File) {
		case "v1-00000ms.jpg":
			v1Pris = fx
		case "v3-01500ms.jpg":
			v3Gold = fx
		}
	}

	ocr := &r328T47RectAwareOCR{available: true}
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalogWithCollision, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 第 1 轮棱彩海克斯 [1054, 1048, 1011] 活跃并硬锁。
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
		map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
	)
	outInit := eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(outInit.StateEvents) == 0 {
		outInit = eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	}
	if eng.Phase() != MayhemPhaseActive || len(outInit.StateEvents) != 1 || !outInit.StateEvents[0].Visible {
		t.Fatalf("expected Round 1 active prismatic augments, phase=%v states=%+v", eng.Phase(), outInit.StateEvents)
	}

	// 2. 无空屏直接切入白银锻造器页（槽 0/1 为碎片词、槽 2 图标全池唯一撞图 2999）并停留 12 帧。
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
		map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
	)
	ocr.mu.Lock()
	ocrBeforeForge := ocr.totalCalls
	ocr.mu.Unlock()

	hideCount := 0
	diagCount := 0
	for k := 1; k <= 12; k++ {
		out := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(100+k*55) * time.Millisecond)})
		for _, ev := range out.StateEvents {
			if ev.Visible {
				t.Fatalf("B3(a) regression: fake card pushed during active->forge switch at frame %d: %+v", k, ev)
			}
			if ev.Page == MayhemPageForge && ev.ForceNativeHide {
				hideCount++
				if ev.Rarity != MayhemRaritySilver {
					t.Fatalf("B3(b) regression: expected forge hide rarity=silver, got %q", ev.Rarity)
				}
			}
		}
		for _, dg := range out.DiagEvents {
			if dg.Event == "mayhem_page_classified" {
				diagCount++
				if dg.Payload["rarity"] != MayhemRaritySilver {
					t.Fatalf("B3(b) regression: expected forge diag rarity=silver, got %+v", dg.Payload)
				}
			}
		}
	}
	ocr.mu.Lock()
	ocrDuringForge := ocr.totalCalls - ocrBeforeForge
	ocr.mu.Unlock()

	if hideCount != 1 || diagCount != 1 {
		t.Fatalf("B3(b) regression: expected exactly 1 hide & 1 diag during 12 forge frames, got hide=%d diag=%d ocrDelta=%d",
			hideCount, diagCount, ocrDuringForge)
	}
	if ocrDuringForge > 3 {
		t.Fatalf("B3(b) regression: forge suppression re-ran OCR after storing wrong rarity, ocrDuringForge=%d", ocrDuringForge)
	}
	if eng.Phase() != MayhemPhaseIdle || eng.CompletedRounds() != 0 {
		t.Fatalf("expected Idle + completedRounds=0 on forge page, got phase=%v completed=%d", eng.Phase(), eng.CompletedRounds())
	}

	// 核验 D17 记忆零残留、挂起快照纯净无 2999 假卡且 forgeRarity=="silver"。
	eng.mu.Lock()
	forgeRarity := eng.forgeRarity
	suspValid := eng.suspended.valid
	suspIDs := [3]int64{eng.suspended.slots[0].state.AugmentID, eng.suspended.slots[1].state.AugmentID, eng.suspended.slots[2].state.AugmentID}
	for i := 0; i < 4; i++ {
		if eng.slots[i].lockLevel != mayhemSlotLockNone {
			eng.mu.Unlock()
			t.Fatalf("slot %d D17 lock not cleared on forge page: %v", i, eng.slots[i].lockLevel)
		}
	}
	eng.mu.Unlock()
	if forgeRarity != MayhemRaritySilver {
		t.Fatalf("expected eng.forgeRarity=silver, got %q", forgeRarity)
	}
	if !suspValid || suspIDs != [3]int64{1054, 1048, 1011} {
		t.Fatalf("B3(a) regression: suspended round 1 polluted by fake card: valid=%v ids=%v", suspValid, suspIDs)
	}

	// 3. 无空屏切回原棱彩海克斯页 -> 立即恢复第 1 轮原卡组 [1054, 1048, 1011]，绝无假卡。
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "物法皆修", 1: "珠光护手", 2: "你摸不到"},
		map[int]string{0: "伤害", 1: "伤害", 2: "防御"},
	)
	outBack := eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(900 * time.Millisecond)})
	if len(outBack.StateEvents) == 0 {
		outBack = eng.ProcessFrame(MayhemFrameInput{View: v1Pris.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(955 * time.Millisecond)})
	}
	if eng.Phase() != MayhemPhaseActive || len(outBack.StateEvents) != 1 || !outBack.StateEvents[0].Visible || outBack.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 {
		t.Fatalf("expected clean Round 1 restore after returning from forge, phase=%v completed=%d events=%+v",
			eng.Phase(), eng.CompletedRounds(), outBack.StateEvents)
	}
	gotBack := [3]int64{outBack.StateEvents[0].Slots[0].AugmentID, outBack.StateEvents[0].Slots[1].AugmentID, outBack.StateEvents[0].Slots[2].AugmentID}
	if gotBack != [3]int64{1054, 1048, 1011} {
		t.Fatalf("expected clean restored IDs [1054 1048 1011], got %v", gotBack)
	}

	// 4. 再次直切白银锻造器 -> 再直切第 2 轮黄金海克斯 [1326, 3081, 2116] -> 准确推进 Round=2。
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "力量碎片", 1: "法术强度碎片", 2: "坚不可摧碎片"},
		map[int]string{0: "属性锻造器", 1: "属性锻造器", 2: "属性锻造器"},
	)
	for k := 1; k <= 3; k++ {
		out := eng.ProcessFrame(MayhemFrameInput{View: forgeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(1050+k*55) * time.Millisecond)})
		for _, ev := range out.StateEvents {
			if ev.Visible {
				t.Fatalf("unexpected visible fake card on 2nd forge switch: %+v", ev)
			}
		}
	}
	ocr.setLayoutAndTexts(lay3,
		map[int]string{0: "夜狩", 1: "命运之武器", 2: "威能之追求"},
		map[int]string{0: "功能", 1: "综合", 2: "伤害"},
	)
	outR2 := eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1300 * time.Millisecond)})
	if len(outR2.StateEvents) == 0 {
		outR2 = eng.ProcessFrame(MayhemFrameInput{View: v3Gold.view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1355 * time.Millisecond)})
	}
	if eng.Phase() != MayhemPhaseActive || len(outR2.StateEvents) != 1 || !outR2.StateEvents[0].Visible || outR2.StateEvents[0].Round != 2 || eng.CompletedRounds() != 1 {
		t.Fatalf("expected clean Round 2 after second forge switch, phase=%v completed=%d events=%+v",
			eng.Phase(), eng.CompletedRounds(), outR2.StateEvents)
	}
}

// TestR328T47Rework1AllUnknownSubTagOCRThrottledAndCapped 回归验证审查缺陷 B4：
// 全槽 unknown 稳态页（副标签读空）在 55ms 高频轮询下：
// 1. 副标签 OCR 受 UnknownRetryInterval 节流，冷却窗口内增量为 0；
// 2. 计入单帧 OCR 预算，不与 3 槽标题重试挤在同一帧；
// 3. 单轮副标签 OCR 次数有硬上限（<= 4 次），12 帧与 24 帧完全一致、永不线性增长。
func TestR328T47Rework1AllUnknownSubTagOCRThrottledAndCapped(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 19, 30, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 3081, Name: "命运之武器", Rarity: MayhemRarityGold},
		{ID: 3082, Name: "虚空之祝福", Rarity: MayhemRarityGold},
		{ID: 3083, Name: "星界赐福", Rarity: MayhemRarityGold},
	}
	unkFrame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{3081, 3082, 3083}, nil, nil)
	unkFrame = r328T47PaintSubTagCapsule(unkFrame, lay3, 0.095)

	ocr := &r328T47BinarizedRectAwareOCR{
		available: true,
		layout:    lay3,
		rawTitles: map[int]string{},
		binTitles: map[int]string{},
		subTags:   map[int]string{},
	}
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	var subAtEnter, subAtFrame5, subAtFrame12, subAtFrame24 int
	for k := 0; k < 24; k++ {
		ocr.resetFrameDelta()
		ocr.mu.Lock()
		prevTitle := ocr.rawTitleCalls + ocr.binTitleCalls
		prevSub := ocr.subTagCalls
		ocr.mu.Unlock()

		eng.ProcessFrame(MayhemFrameInput{View: unkFrame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(k) * 55 * time.Millisecond)})

		ocr.mu.Lock()
		curTitleDelta := (ocr.rawTitleCalls + ocr.binTitleCalls) - prevTitle
		curSubDelta := ocr.subTagCalls - prevSub
		curSub := ocr.subTagCalls
		ocr.mu.Unlock()

		// 已发 appear 后的稳态帧：若本帧已执行多槽标题重试 OCR，不得再叠加副标签 OCR 击穿单帧预算。
		if k >= 2 && curTitleDelta >= mayhemMaxSteadyFrameOCRCalls && curSubDelta > 0 {
			t.Fatalf("B4 regression: frame %d stacked title OCR (%d) and subtag OCR (%d) in same steady frame", k, curTitleDelta, curSubDelta)
		}
		switch k {
		case 1:
			subAtEnter = curSub
		case 4:
			subAtFrame5 = curSub
		case 11:
			subAtFrame12 = curSub
		case 23:
			subAtFrame24 = curSub
		}
	}

	if subAtEnter != 2 {
		t.Fatalf("expected first active enter frame to run 2 subtag probes, got %d", subAtEnter)
	}
	if subAtFrame5 != subAtEnter {
		t.Fatalf("B4 regression: UnknownRetryInterval (250ms) throttle failed within frames 2..5: enter=%d frame5=%d", subAtEnter, subAtFrame5)
	}
	if subAtFrame12 > mayhemMaxSubTagProbeTriesPerRound*2 {
		t.Fatalf("B4 regression: 12-frame subtag OCR exceeded per-round cap (%d), got %d", mayhemMaxSubTagProbeTriesPerRound*2, subAtFrame12)
	}
	if subAtFrame24 != subAtFrame12 {
		t.Fatalf("B4 regression: subtag OCR kept growing after hitting per-round cap: frame12=%d frame24=%d", subAtFrame12, subAtFrame24)
	}
}

// TestR328T47Rework1All58RealFramesZeroFalsePositiveAndSupervisorRateLimit 核验：
// 1. 仓库全部 58 帧真机海克斯夹具（r325 28 帧 + mayhem-r328 30 帧，含全部非稳/Tooltip/重随/设置遮挡帧）在有 OCR 与 nil OCR 双模式下零误判为 forge；
// 2. supervisor.handleSubprocessDiag 将 mayhem_page_classified 纳入 allowRoundDiag 限流。
func TestR328T47Rework1All58RealFramesZeroFalsePositiveAndSupervisorRateLimit(t *testing.T) {
	bundled := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(bundled, nil)
	t0 := time.Date(2026, 12, 13, 19, 40, 0, 0, time.UTC)

	_, r325Fixtures := loadR325RecognizerFixtures(t)
	r328Manifest, r328Fixtures := loadR328T40Fixtures(t)
	totalFrames := len(r325Fixtures) + len(r328Fixtures)
	if totalFrames != 58 {
		t.Fatalf("expected 58 real fixtures (28 r325 + 30 mayhem-r328), got %d", totalFrames)
	}

	checkFrameZeroForge := func(name string, view MayhemPixelView, rect MayhemRecognizerRect, mockTitles map[string]string, withOCR bool) {
		t.Helper()
		gate := EvaluateMayhemGate(view, rect, 1.0, nil, nil)
		var ocr MayhemTitleOCR
		if withOCR {
			ocr = &fixtureSlotOCR{available: true, layout: gate.Layout, titles: mockTitles}
		}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})
		for k := 0; k < 3; k++ {
			out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(k) * 80 * time.Millisecond)})
			for _, ev := range out.StateEvents {
				if ev.Page == MayhemPageForge {
					t.Fatalf("real fixture %s (withOCR=%v) falsely classified as forge at step %d: %+v", name, withOCR, k, ev)
				}
			}
			for _, dg := range out.DiagEvents {
				if dg.Event == "mayhem_page_classified" && dg.Payload["page"] == MayhemPageForge {
					t.Fatalf("real fixture %s (withOCR=%v) emitted forge diag at step %d: %+v", name, withOCR, k, dg)
				}
			}
		}
	}

	for _, fx := range r325Fixtures {
		checkFrameZeroForge(fx.item.File, fx.view, fx.item.GameRect, fx.item.MockOCRTitles, true)
		checkFrameZeroForge(fx.item.File, fx.view, fx.item.GameRect, nil, false)
	}
	for _, fx := range r328Fixtures {
		checkFrameZeroForge(fx.meta.File, fx.view, r328Manifest.GameRect, fx.meta.MockOCRTitles, true)
		checkFrameZeroForge(fx.meta.File, fx.view, r328Manifest.GameRect, nil, false)
	}

	// 验证 supervisor 将 mayhem_page_classified 纳入 allowRoundDiag 限流。
	a, store := r325T11NewTestApp(t)
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		RoundDiagMaxPerMin: 2,
		Now:                func() time.Time { return t0 },
	})
	decision := MayhemRecognizerMatchDecision{GameIDHash: "hash-limit", ChampionID: 145}
	for i := 0; i < 5; i++ {
		sup.handleSubprocessDiag(MayhemRecognizerDiagEvent{
			Type:  MayhemMsgDiag,
			Event: "mayhem_page_classified",
			Payload: map[string]any{
				"page":       MayhemPageForge,
				"reason":     "title_keyword",
				"card_count": 3,
				"rarity":     MayhemRaritySilver,
			},
		}, decision)
	}
	diags := r325T11ReadDiagnostics(t, store)
	recorded := 0
	for _, d := range diags {
		if d["event"] == "mayhem_page_classified" {
			recorded++
		}
	}
	if recorded != 2 {
		t.Fatalf("expected mayhem_page_classified rate-limited to 2/min, got %d recorded", recorded)
	}
	diagDrops, _ := sup.limiter.snapshotDrops()
	if diagDrops != 3 {
		t.Fatalf("expected 3 dropped mayhem_page_classified diag events, got %d", diagDrops)
	}
}
