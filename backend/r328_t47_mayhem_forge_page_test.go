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
