package main

import (
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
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
