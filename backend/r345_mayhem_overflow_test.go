package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// loadR345OverflowCard2Fixture 读取 R345 P7 真实裁剪的第 2 张海克斯卡片「溢流」(1311) 夹具
// （仅卡片本体，无玩家名/小地图/底栏），并将其放回 2877x1795 四选一布局中 Slot 1 的原始客户区坐标系。
func loadR345OverflowCard2Fixture(t *testing.T) (MayhemPixelView, MayhemPanelLayout, MayhemCardLayout) {
	t.Helper()
	gr := MayhemRecognizerRect{W: 2877, H: 1795}
	layout, ok := ComputeMayhemLayout(gr, 4, 1.0, nil)
	if !ok || len(layout.Slots) != 4 {
		t.Fatalf("ComputeMayhemLayout(2877x1795, 4) failed")
	}
	slot1 := layout.Slots[1]
	p := filepath.Join("testdata", "r345-mayhem", "card2-overflow-1311.png")
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", p, err)
	}
	if img.Bounds().Dx() != slot1.CardRect.Dx() || img.Bounds().Dy() != slot1.CardRect.Dy() {
		t.Fatalf("card2 fixture size=%dx%d, want exact card rect %dx%d",
			img.Bounds().Dx(), img.Bounds().Dy(), slot1.CardRect.Dx(), slot1.CardRect.Dy())
	}
	view := NewMayhemPixelViewFromImage(img, slot1.CardRect.Min)
	return view, layout, slot1
}

type r345SingleSlotOCR struct {
	available bool
	text      string
	conf      float64
	calls     int
}

func (o *r345SingleSlotOCR) Available() bool { return o != nil && o.available }

func (o *r345SingleSlotOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	o.calls++
	conf := o.conf
	if conf <= 0 {
		conf = 0.92
	}
	return MayhemOCRResult{Text: o.text, Confidence: conf}, nil
}

// TestR345P7OverflowRealCardFixtureEndToEnd 使用真实裁剪的第 2 张卡「溢流」(1311) 验证：
// 1. 边框稀有度为黄金，图标比对产出 1311(溢流) 与 1029(虚幻武器) 的高分难分候选组；
// 2. 完整「溢流」、少 1 字（「溢」「流」）、错 1 字（「溢留」「益流」）在候选组受限匹配下均准确认出 1311；
// 3. 冲突字（「溢虚」）与无关噪音（「随便」）保持未识别，绝不认错；
// 4. 无图标候选或低分图标时，单字/错字绝不放宽全局匹配。
func TestR345P7OverflowRealCardFixtureEndToEnd(t *testing.T) {
	view, layout, slot1 := loadR345OverflowCard2Fixture(t)
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 1. 边框稀有度应稳定判定为黄金。
	rarity, medH, medS, medV := ClassifyMayhemBorderRarity(view, layout, []bool{false, true, false, false}, nil)
	t.Logf("card2 border rarity=%s (H=%.1f S=%.3f V=%.3f)", rarity, medH, medS, medV)
	if rarity != MayhemRarityGold {
		t.Fatalf("expected card2 border rarity gold, got %s", rarity)
	}

	// 2. 真实卡片图标提取与匹配：1311(溢流) 与 1029(虚幻武器) 图标完全相同，应产出高分难分候选组。
	vec, iconOK := ExtractMayhemIconVector(view, slot1.IconRect)
	if !iconOK {
		t.Fatalf("ExtractMayhemIconVector failed on card2 fixture")
	}
	iconRes := matcher.MatchIcon(vec, rarity)
	t.Logf("card2 icon match: unique=%v bestID=%d bestScore=%.4f margin=%.4f cands=%+v",
		iconRes.Unique, iconRes.Best.AugmentID, iconRes.Best.Score, iconRes.Margin, iconRes.Candidates)
	if iconRes.Unique {
		t.Fatalf("expected card2 icon NOT unique (shared by 1311 & 1029), got unique id=%d", iconRes.Best.AugmentID)
	}
	has1311, has1029 := false, false
	for _, c := range iconRes.Candidates {
		if c.AugmentID == 1311 {
			has1311 = true
		}
		if c.AugmentID == 1029 {
			has1029 = true
		}
	}
	if !has1311 || !has1029 {
		t.Fatalf("expected icon candidates to include both 1311 and 1029, got %+v", iconRes.Candidates)
	}

	// 3. 真实卡片 + OCR 变体端到端测试。
	positiveCases := []struct {
		text   string
		wantID int64
	}{
		{"溢流", 1311},
		{"溢流 伤害", 1311},
		{"溢流伤害", 1311},
		{"溢", 1311},
		{"流", 1311},
		{"溢 伤害", 1311},
		{"溢留", 1311},
		{"益流", 1311},
		{"虚幻武器", 1029},
		{"虚", 1029},
		{"虚幻武", 1029},
		{"虚幻武哭", 1029},
	}
	for _, tc := range positiveCases {
		cache := NewMayhemTitleCache(32)
		ocr := &r345SingleSlotOCR{available: true, text: tc.text}
		rec := matcher.RecognizeSlot(view, slot1, rarity, false, cache, ocr)
		if rec.Status != MayhemSlotStatusReady || rec.AugmentID != tc.wantID || rec.Method != MayhemMethodOCR {
			t.Errorf("OCR=%q on real card2: expected ready/%d/ocr, got status=%s id=%d method=%s reason=%s sim=%.4f",
				tc.text, tc.wantID, rec.Status, rec.AugmentID, rec.Method, rec.Reason, rec.TopNameSimilarity)
		}
	}

	// 4. 无法唯一区分或无关噪音必须保持未识别，绝不能认错。
	negativeCases := []string{
		"",
		"溢虚",
		"流武",
		"随便",
		"测噪",
		"完全无关溢字",
		"伤害",
	}
	for _, txt := range negativeCases {
		cache := NewMayhemTitleCache(32)
		ocr := &r345SingleSlotOCR{available: true, text: txt}
		rec := matcher.RecognizeSlot(view, slot1, rarity, false, cache, ocr)
		if rec.Status == MayhemSlotStatusReady || rec.AugmentID != 0 {
			t.Errorf("negative OCR=%q on real card2 must remain unknown, got status=%s id=%d reason=%s",
				txt, rec.Status, rec.AugmentID, rec.Reason)
		}
	}

	// 5. 全局门槛绝不放宽：没有高分图标候选组时，单字「溢」和错字「溢留」绝不能匹配 1311。
	for _, txt := range []string{"溢", "流", "溢留", "益流", "虚"} {
		cand, _, sim := matcher.MatchOCRText(txt, rarity, nil)
		if cand.AugmentID != 0 && sim >= matcher.cfg.OCRGlobalMinSim {
			t.Errorf("global MatchOCRText(%q, gold, nil) must NOT pass global threshold, got id=%d sim=%.4f",
				txt, cand.AugmentID, sim)
		}
		lowIconCands := []MayhemMatchCandidate{
			{AugmentID: 1311, Name: "溢流", Rarity: MayhemRarityGold, Score: 0.79},
			{AugmentID: 1029, Name: "虚幻武器", Rarity: MayhemRarityGold, Score: 0.79},
		}
		candLow, _, simLow := matcher.MatchOCRText(txt, rarity, lowIconCands)
		if candLow.AugmentID != 0 && simLow >= matcher.cfg.OCRCandidateMinSim {
			t.Errorf("low-score icon group MatchOCRText(%q) must NOT trigger restricted disambiguation, got id=%d sim=%.4f",
				txt, candLow.AugmentID, simLow)
		}
	}
}

// TestR345P7AllAmbiguousIconGroupsAndShortNames 扫描内置全部海斗海克斯模板：
// 1. 找出所有图标完全相同或高分难分的海克斯分组，并列出全部名字 ≤2 字的海克斯；
// 2. 对每组每个候选构造「少一个字」「错一个字」用例：必须认对或保持未识别，绝不能认错成组内或组外其他海克斯。
func TestR345P7AllAmbiguousIconGroupsAndShortNames(t *testing.T) {
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)

	// 统计全部海斗条目及名字 <= 2 字条目。
	var mayhemEntries []MayhemCatalogEntry
	var shortEntries []MayhemCatalogEntry
	byID := make(map[int64]MayhemCatalogEntry, len(catalog))
	for _, e := range catalog {
		if e.ID < mayhemMinAugmentID {
			continue
		}
		mayhemEntries = append(mayhemEntries, e)
		byID[e.ID] = e
		normRunes := []rune(NormalizeMayhemAugmentName(e.Name))
		rawRunes := []rune(e.Name)
		if len(normRunes) <= 2 || len(rawRunes) <= 2 {
			shortEntries = append(shortEntries, e)
		}
	}
	sort.Slice(shortEntries, func(i, j int) bool { return shortEntries[i].ID < shortEntries[j].ID })

	var shortDesc []string
	for _, e := range shortEntries {
		shortDesc = append(shortDesc, fmt.Sprintf("%d:%s(%s)", e.ID, e.Name, e.Rarity))
	}
	t.Logf("bundled mayhem total=%d, short_names(<=2)=%d: [%s]", len(mayhemEntries), len(shortEntries), strings.Join(shortDesc, ", "))

	// 扫描所有带图标模板：找出 MatchIcon 非唯一（即存在共用或高分难分碰撞）的海克斯分组。
	parent := make(map[int64]int64)
	var find func(int64) int64
	find = func(x int64) int64 {
		if parent[x] == 0 {
			parent[x] = x
		}
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b int64) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	ambiguousByID := make(map[int64]MayhemIconMatchResult)
	for _, e := range mayhemEntries {
		if len(e.IconVec) != mayhemIconVecLen {
			continue
		}
		var vec [mayhemIconVecLen]uint8
		copy(vec[:], e.IconVec)
		res := matcher.MatchIcon(vec, e.Rarity)
		if !res.Unique && len(res.Candidates) >= 2 && res.Best.Score >= matcher.cfg.IconUniqueMinScore {
			ambiguousByID[e.ID] = res
			for _, c := range res.Candidates {
				if c.AugmentID >= mayhemMinAugmentID && c.Score >= res.Best.Score-matcher.cfg.IconUniqueMinMargin {
					union(e.ID, c.AugmentID)
				}
			}
		}
	}

	groupMap := make(map[int64][]int64)
	for id := range parent {
		root := find(id)
		groupMap[root] = append(groupMap[root], id)
	}
	var roots []int64
	for r, members := range groupMap {
		if len(members) >= 2 {
			sort.Slice(members, func(i, j int) bool { return members[i] < members[j] })
			groupMap[r] = members
			roots = append(roots, r)
		}
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i] < roots[j] })
	t.Logf("ambiguous/shared icon groups count=%d (total augments in groups=%d):", len(roots), len(ambiguousByID))
	for idx, r := range roots {
		members := groupMap[r]
		var parts []string
		for _, id := range members {
			e := byID[id]
			parts = append(parts, fmt.Sprintf("%d:%s(%s)", id, e.Name, e.Rarity))
		}
		t.Logf("  group[%02d]: %s", idx+1, strings.Join(parts, " | "))
	}
	if len(roots) == 0 {
		t.Fatal("expected at least one shared/ambiguous icon group (e.g. 1311/1029)")
	}

	// 逐组逐项做「少一个字」「错一个字」防错测试：绝不能认错成组内或组外其他海克斯。
	testedMutations := 0
	correctHits := 0
	safeUnknowns := 0
	for _, r := range roots {
		members := groupMap[r]
		for _, id := range members {
			e, ok := byID[id]
			if !ok {
				continue
			}
			iconRes, hasRes := ambiguousByID[id]
			if !hasRes {
				continue
			}
			norm := NormalizeMayhemAugmentName(e.Name)
			runes := []rune(norm)
			if len(runes) == 0 {
				continue
			}

			// 收集「少一个字」和「错一个字」用例。
			type mutCase struct {
				kind string
				text string
			}
			var cases []mutCase
			// 少一个字（仅对 >= 2 字名称删除单个字符）
			if len(runes) >= 2 {
				for i := range runes {
					del := make([]rune, 0, len(runes)-1)
					del = append(del, runes[:i]...)
					del = append(del, runes[i+1:]...)
					cases = append(cases, mutCase{kind: fmt.Sprintf("drop[%d]", i), text: string(del)})
				}
			}
			// 错一个字（替换单个字符为一个确定不在常见词中的汉字「龖」）
			for i := range runes {
				rep := append([]rune(nil), runes...)
				rep[i] = '龖'
				cases = append(cases, mutCase{kind: fmt.Sprintf("typo[%d]", i), text: string(rep)})
			}

			// 构造组内其他成员的字符集合，用于判断该变体是否包含目标特有字。
			otherRunes := make(map[rune]bool)
			sameNormCount := 0
			for _, c := range iconRes.Candidates {
				if c.Score < iconRes.Best.Score-matcher.cfg.IconUniqueMinMargin {
					continue
				}
				cid := matcher.CanonicalizeAugmentID(c.AugmentID)
				if cid == id {
					continue
				}
				if oe, ok := byID[cid]; ok {
					onorm := NormalizeMayhemAugmentName(oe.Name)
					if onorm == norm {
						sameNormCount++
					}
					for _, rr := range []rune(onorm) {
						otherRunes[rr] = true
					}
				}
			}

			for _, mc := range cases {
				testedMutations++
				cand, margin, textSim := matcher.MatchOCRText(mc.text, e.Rarity, iconRes.Candidates)
				inIconCand := false
				for _, ic := range iconRes.Candidates {
					if ic.AugmentID == cand.AugmentID {
						inIconCand = true
						break
					}
				}
				qualified := false
				if inIconCand {
					qualified = textSim >= matcher.cfg.OCRCandidateMinSim && (len(iconRes.Candidates) == 1 || margin >= matcher.cfg.OCRMinMargin || textSim >= 0.90)
				} else {
					qualified = textSim >= matcher.cfg.OCRGlobalMinSim && (margin >= matcher.cfg.OCRMinMargin || textSim >= 0.92)
				}
				gotID := int64(0)
				if qualified && cand.AugmentID >= mayhemMinAugmentID {
					gotID = matcher.CanonicalizeAugmentID(cand.AugmentID)
				}

				if gotID != 0 && gotID != id {
					// 绝对红线：任何少字/错字都绝不能认错成组内或组外其他海克斯！
					gotName, _ := matcher.LookupName(gotID)
					t.Errorf("MISIDENTIFIED! true=%d(%s, %s) %s=%q -> got=%d(%s) sim=%.4f margin=%.4f",
						id, e.Name, e.Rarity, mc.kind, mc.text, gotID, gotName, textSim, margin)
					continue
				}
				if gotID == id {
					correctHits++
				} else {
					safeUnknowns++
					// 若没有同名碰撞且变体含目标特有字符（且至少一半字符属于目标），验证 2 字短名如「溢流」必须认对。
					if sameNormCount == 0 && len(runes) == 2 {
						hasUnique := false
						for _, rr := range []rune(mc.text) {
							if rr != '龖' && !otherRunes[rr] {
								hasUnique = true
								break
							}
						}
						if hasUnique {
							t.Errorf("2-char shared-icon augment %d(%s) %s=%q has unique char vs group, expected hit %d, got unknown (cand=%d sim=%.4f margin=%.4f)",
								id, e.Name, mc.kind, mc.text, id, cand.AugmentID, textSim, margin)
						}
					}
				}
			}
		}
	}
	t.Logf("mutation safety check done: total=%d correct_hits=%d safe_unknowns=%d", testedMutations, correctHits, safeUnknowns)
}

type r345ProfiledScriptOCR struct {
	available   bool
	rawResp     MayhemOCRResult
	rawErr      error
	profileResp func(attempt int, profile MayhemOCRPreprocessProfile) (MayhemOCRResult, error)
	onCall      func()
	rawCalls    int
	profCalls   int
	seenProfs   []string
}

func (o *r345ProfiledScriptOCR) Available() bool { return o != nil && o.available }

func (o *r345ProfiledScriptOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	o.rawCalls++
	if o.onCall != nil {
		o.onCall()
	}
	return o.rawResp, o.rawErr
}

func (o *r345ProfiledScriptOCR) RecognizeTitleWithProfile(_ MayhemPixelView, _ image.Rectangle, profile MayhemOCRPreprocessProfile) (MayhemOCRResult, error) {
	o.profCalls++
	o.seenProfs = append(o.seenProfs, profile.Name)
	if o.onCall != nil {
		o.onCall()
	}
	if o.profileResp != nil {
		return o.profileResp(o.profCalls, profile)
	}
	return MayhemOCRResult{}, nil
}

// TestR345P7TitleOCRRetryProfilesBudgetAndCaps 验证：
// 1. 全部重试预处理配置在真实「溢流」裁图上均生成有效且互异的 BGRA 图像；
// 2. 首次原图 OCR 返回空后，重试换参数成功返回「溢」/「溢流」即可命中 1311；
// 3. 持续失败时严格受尝试次数上限（默认 <=4 次重试）与耗时预算上限（<=120ms）约束，不阻塞主流程。
func TestR345P7TitleOCRRetryProfilesBudgetAndCaps(t *testing.T) {
	view, _, slot1 := loadR345OverflowCard2Fixture(t)
	catalog := BuildBundledMayhemCatalog()
	profiles := DefaultMayhemOCRRetryProfiles()
	if len(profiles) < 3 || len(profiles) > 4 {
		t.Fatalf("expected 3~4 retry profiles, got %d", len(profiles))
	}

	// 1. 真实「溢流」标题区预处理输出验证：每套参数均可正常生成有效 BGRA，且不同参数产出不同像素/尺寸。
	seenShapes := make(map[string]bool)
	for _, prof := range profiles {
		buf, w, h, ok := prepareMayhemOCRTitleWithProfileBGRA(view, slot1.TitleRect, prof)
		if !ok || w <= 0 || h <= 0 || len(buf) != w*h*4 {
			t.Fatalf("profile %s failed on real card2 title: ok=%v size=%dx%d buf=%d", prof.Name, ok, w, h, len(buf))
		}
		darkPixels := 0
		for i := 0; i < len(buf); i += 4 {
			if buf[i] < 128 {
				darkPixels++
			}
		}
		if darkPixels == 0 {
			t.Fatalf("profile %s produced blank white image with 0 stroke pixels", prof.Name)
		}
		seenShapes[fmt.Sprintf("%dx%d:%d", w, h, darkPixels)] = true
		t.Logf("profile=%s mode=%d scale=%d vpad=%d pad=%d -> %dx%d dark_px=%d",
			prof.Name, prof.Mode, prof.Scale, prof.VerticalPadPx, prof.PaddingPx, w, h, darkPixels)
	}
	if len(seenShapes) < 2 {
		t.Fatalf("expected distinct preprocessed images across retry profiles, got %d unique", len(seenShapes))
	}

	// 2. 先空后重试成功（第 2 次重试返回单字「溢」即可在 1311/1029 组内精准认出 1311）。
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	ocrRecover := &r345ProfiledScriptOCR{
		available: true,
		rawResp:   MayhemOCRResult{Text: ""},
		profileResp: func(attempt int, prof MayhemOCRPreprocessProfile) (MayhemOCRResult, error) {
			if attempt == 2 {
				return MayhemOCRResult{Text: "溢", Confidence: 0.88}, nil
			}
			return MayhemOCRResult{Text: ""}, nil
		},
	}
	rec := matcher.RecognizeSlot(view, slot1, MayhemRarityGold, false, NewMayhemTitleCache(16), ocrRecover)
	if rec.Status != MayhemSlotStatusReady || rec.AugmentID != 1311 || rec.Method != MayhemMethodOCR {
		t.Fatalf("expected retry recovery to ready/1311, got status=%s id=%d method=%s reason=%s",
			rec.Status, rec.AugmentID, rec.Method, rec.Reason)
	}
	if ocrRecover.rawCalls != 1 || ocrRecover.profCalls != 2 || rec.OCRCalls != 3 {
		t.Fatalf("expected raw=1 prof=2 total=3, got raw=%d prof=%d total=%d (profs=%v)",
			ocrRecover.rawCalls, ocrRecover.profCalls, rec.OCRCalls, ocrRecover.seenProfs)
	}

	// 3. 持续返回空时受最大重试次数上限（4 次）保护。
	ocrAllEmpty := &r345ProfiledScriptOCR{
		available: true,
		rawResp:   MayhemOCRResult{Text: ""},
	}
	recEmpty := matcher.RecognizeSlot(view, slot1, MayhemRarityGold, false, NewMayhemTitleCache(16), ocrAllEmpty)
	if recEmpty.Status != MayhemSlotStatusUnknown || recEmpty.Reason != "ocr_empty" {
		t.Fatalf("expected unknown/ocr_empty, got status=%s reason=%s", recEmpty.Status, recEmpty.Reason)
	}
	if ocrAllEmpty.rawCalls != 1 || ocrAllEmpty.profCalls != len(profiles) {
		t.Fatalf("expected raw=1 and prof=%d (capped), got raw=%d prof=%d",
			len(profiles), ocrAllEmpty.rawCalls, ocrAllEmpty.profCalls)
	}
	if len(recEmpty.Top5IconCandidates) != 5 {
		t.Fatalf("expected 5 top icon candidates on failed card2, got %d", len(recEmpty.Top5IconCandidates))
	}

	// 4. 耗时预算上限（<=120ms）：模拟每次 OCR 耗时 55ms，1 次原图(55ms) + 1 次重试(110ms) + 1 次重试(165ms >= 120ms) 后必须提前熔断，不能继续跑满全部重试。
	var curTimeNs atomic.Int64
	curTimeNs.Store(time.Date(2026, 12, 27, 19, 45, 0, 0, time.UTC).UnixNano())
	budgetMatcher := NewMayhemCatalogMatcher(catalog, nil)
	budgetMatcher.SetNowFunc(func() time.Time { return time.Unix(0, curTimeNs.Load()).UTC() })
	ocrSlow := &r345ProfiledScriptOCR{
		available: true,
		rawResp:   MayhemOCRResult{Text: ""},
		onCall: func() {
			curTimeNs.Add(int64(55 * time.Millisecond))
		},
	}
	recSlow := budgetMatcher.RecognizeSlot(view, slot1, MayhemRarityGold, false, NewMayhemTitleCache(16), ocrSlow)
	if recSlow.Status != MayhemSlotStatusUnknown {
		t.Fatalf("expected unknown under slow budget cap, got %s", recSlow.Status)
	}
	// raw 耗 55ms (<120ms) -> retry1 耗到 110ms (<120ms) -> retry2 耗到 165ms (>=120ms) -> retry3/4 必须被预算拦截！
	if ocrSlow.profCalls != 2 {
		t.Fatalf("expected 120ms budget cap to stop after 2 retries (55+55+55ms), got profCalls=%d", ocrSlow.profCalls)
	}
}

// buildR345FullPanelWithRealCard2 将真实裁剪的「溢流」卡放入 2877x1795 四选一合成面板的 Slot 1 中，用于完整引擎端到端诊断测试。
func buildR345FullPanelWithRealCard2(t *testing.T) (MayhemPixelView, MayhemRecognizerRect, MayhemPanelLayout) {
	t.Helper()
	card2View, layout, slot1 := loadR345OverflowCard2Fixture(t)
	rect := MayhemRecognizerRect{W: 2877, H: 1795}
	baseView := buildSyntheticPanelFrame(rect, 4, MayhemRarityGold, false, false, false)
	img := image.NewNRGBA(baseView.Bounds)
	copy(img.Pix, baseView.Pix)

	// 将真实 card2-overflow-1311.png 像素逐像素贴入 Slot 1 对应区域。
	for y := slot1.CardRect.Min.Y; y < slot1.CardRect.Max.Y; y++ {
		for x := slot1.CardRect.Min.X; x < slot1.CardRect.Max.X; x++ {
			r, g, b, ok := card2View.PixelRGB(x, y)
			if ok {
				off := img.PixOffset(x, y)
				img.Pix[off+0] = r
				img.Pix[off+1] = g
				img.Pix[off+2] = b
				img.Pix[off+3] = 255
			}
		}
	}
	return NewMayhemPixelViewFromImage(img, image.Point{}), rect, layout
}

// TestR345P7UnrecognizedDiagnosticsMergedTop5 使用嵌入真实「溢流」卡片的完整识别引擎验证：
// 1. 同一轮同一格（含多帧重试与消失收口）只产生 1 条合并后的 mayhem_slot_unrecognized 诊断事件，不刷屏；
// 2. 诊断载荷必含 raw_ocr_text、norm_ocr_text、reason、top5_icon_candidates（含 1311 与 1029 及得分）及 top5_icon_summary；
// 3. 经 JSONL 协议编解码与 supervisor 脱敏函数 sanitizeMayhemDiagPayload 均合法且不丢失关键信息；
// 4. 若重试成功恢复为 ready，则不发射任何未识别诊断。
func TestR345P7UnrecognizedDiagnosticsMergedTop5(t *testing.T) {
	panelView, rect, layout := buildR345FullPanelWithRealCard2(t)
	blankView := buildSyntheticPanelFrame(rect, 4, MayhemRarityGold, false, true, false)
	// 把 blankView 涂暗以模拟面板消失。
	blankImg := image.NewNRGBA(blankView.Bounds)
	for i := 0; i < len(blankImg.Pix); i += 4 {
		blankImg.Pix[i+0] = 20
		blankImg.Pix[i+1] = 24
		blankImg.Pix[i+2] = 30
		blankImg.Pix[i+3] = 255
	}
	absentView := NewMayhemPixelViewFromImage(blankImg, image.Point{})

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	slot1 := layout.Slots[1]

	runScenario := func(t *testing.T, ocr MayhemTitleOCR, totalVisibleFrames int, sendDisappear bool) []MayhemRecognizerDiagEvent {
		t.Helper()
		baseTime := time.Date(2026, 12, 27, 19, 45, 0, 0, time.UTC)
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
		engCfg.UnknownMaxRetries = 3
		engCfg.UnknownRetryInterval = 250 * time.Millisecond
		eng := NewMayhemRecognizerEngine(matcher, nil, ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "r345-p7-overflow",
			ChampionID: 910,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 60.0, Level: 7, GameMode: "KIWI"})

		var slot1Unrec []MayhemRecognizerDiagEvent
		ts := baseTime
		for i := 0; i < totalVisibleFrames; i++ {
			out := eng.ProcessFrame(MayhemFrameInput{
				View:      panelView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: ts,
				CaptureMs: 2.0,
			})
			for _, dg := range out.DiagEvents {
				if dg.Event == "mayhem_slot_unrecognized" && int64FromAny(dg.Payload["slot"]) == 1 {
					slot1Unrec = append(slot1Unrec, dg)
				}
			}
			ts = ts.Add(300 * time.Millisecond)
		}
		if sendDisappear {
			for i := 0; i < 4; i++ {
				out := eng.ProcessFrame(MayhemFrameInput{
					View:      absentView,
					GameRect:  rect,
					DPIScale:  1.0,
					Timestamp: ts,
					CaptureMs: 2.0,
				})
				for _, dg := range out.DiagEvents {
					if dg.Event == "mayhem_slot_unrecognized" && int64FromAny(dg.Payload["slot"]) == 1 {
						slot1Unrec = append(slot1Unrec, dg)
					}
				}
				ts = ts.Add(100 * time.Millisecond)
			}
		}
		return slot1Unrec
	}

	// 场景 A：Slot 1 彻底返回空串，经历首现 + 3 轮跨帧重试 + 额外 5 帧稳态 + 面板消失，必须严格合并为 1 条诊断。
	t.Run("empty_ocr_merged_single_record_with_top5", func(t *testing.T) {
		ocr := &r345ProfiledScriptOCR{available: true}
		events := runScenario(t, ocr, 12, true)
		if len(events) != 1 {
			t.Fatalf("expected exactly 1 merged mayhem_slot_unrecognized for (round=1, slot=1), got %d", len(events))
		}
		ev := events[0]
		line, err := EncodeMayhemRecognizerLine(ev)
		if err != nil {
			t.Fatalf("EncodeMayhemRecognizerLine err = %v", err)
		}
		decoded, err := DecodeMayhemRecognizerMessage(line)
		if err != nil || decoded.Diag == nil {
			t.Fatalf("DecodeMayhemRecognizerMessage err = %v", err)
		}
		payload := decoded.Diag.Payload
		if raw, ok := payload["raw_ocr_text"].(string); !ok || raw != "" {
			t.Fatalf("expected raw_ocr_text=\"\", got %#v", payload["raw_ocr_text"])
		}
		if norm, ok := payload["norm_ocr_text"].(string); !ok || norm != "" {
			t.Fatalf("expected norm_ocr_text=\"\", got %#v", payload["norm_ocr_text"])
		}
		if reason, _ := payload["reason"].(string); reason != "ocr_empty" {
			t.Fatalf("expected reason=ocr_empty, got %q", reason)
		}
		if attempts := int64FromAny(payload["ocr_attempts"]); attempts < 4 {
			t.Fatalf("expected merged ocr_attempts >= 4 (initial + retries), got %d", attempts)
		}
		top5Any, ok := payload["top5_icon_candidates"].([]any)
		if !ok || len(top5Any) != 5 {
			t.Fatalf("expected 5 top5_icon_candidates, got %#v", payload["top5_icon_candidates"])
		}
		found1311, found1029 := false, false
		for _, item := range top5Any {
			m, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("invalid top5 item: %#v", item)
			}
			id := int64FromAny(m["augment_id"])
			sc, _ := m["score"].(float64)
			if sc <= 0 {
				t.Fatalf("expected positive score for candidate %d, got %v", id, sc)
			}
			if id == 1311 && sc >= 0.95 {
				found1311 = true
			}
			if id == 1029 && sc >= 0.95 {
				found1029 = true
			}
		}
		if !found1311 || !found1029 {
			t.Fatalf("expected top5_icon_candidates to include 1311 and 1029 with score>=0.95, got %#v", top5Any)
		}
		// 经 supervisor 脱敏链路核验：标量字段（含 raw_ocr_text/norm_ocr_text/reason/top5_icon_summary）均保留。
		sanitized, ok := sanitizeMayhemDiagPayload(payload)
		if !ok {
			t.Fatalf("sanitizeMayhemDiagPayload rejected valid payload: %#v", payload)
		}
		summary, _ := sanitized["top5_icon_summary"].(string)
		if !strings.Contains(summary, "1311:") || !strings.Contains(summary, "1029:") {
			t.Fatalf("expected top5_icon_summary to preserve 1311 & 1029 after sanitization, got %q", summary)
		}
	})

	// 场景 B：Slot 1 读到无法消歧的冲突文本「溢虚」并在重试耗尽前提前消失，必须在消失时合并收口 1 条诊断并记录原始/规范化文字。
	t.Run("conflict_text_flushed_once_on_early_disappear", func(t *testing.T) {
		ocr := &fakeMayhemOCR{
			available: true,
			fn: func(_ MayhemPixelView, r image.Rectangle) (MayhemOCRResult, error) {
				cx := (r.Min.X + r.Max.X) / 2
				if cx >= slot1.CardRect.Min.X && cx <= slot1.CardRect.Max.X {
					return MayhemOCRResult{Text: "溢虚！", Confidence: 0.85}, nil
				}
				return MayhemOCRResult{}, nil
			},
		}
		events := runScenario(t, ocr, 3, true)
		if len(events) != 1 {
			t.Fatalf("expected exactly 1 flushed mayhem_slot_unrecognized on early disappear, got %d", len(events))
		}
		payload := events[0].Payload
		if raw, _ := payload["raw_ocr_text"].(string); raw != "溢虚！" {
			t.Fatalf("expected raw_ocr_text=%q, got %q", "溢虚！", raw)
		}
		if norm, _ := payload["norm_ocr_text"].(string); norm != "溢虚" {
			t.Fatalf("expected norm_ocr_text=%q, got %q", "溢虚", norm)
		}
		if reason, _ := payload["reason"].(string); reason == "" {
			t.Fatalf("expected non-empty failure reason")
		}
	})

	// 场景 C：Slot 1 首次为空但重试成功识别出 1311「溢流」，则不得发射未识别诊断。
	t.Run("retry_recovery_emits_no_unrecognized_diag", func(t *testing.T) {
		var slot1Calls atomic.Int32
		ocr := &fakeMayhemOCR{
			available: true,
			fn: func(_ MayhemPixelView, r image.Rectangle) (MayhemOCRResult, error) {
				cx := (r.Min.X + r.Max.X) / 2
				if cx >= slot1.CardRect.Min.X && cx <= slot1.CardRect.Max.X {
					if slot1Calls.Add(1) >= 2 {
						return MayhemOCRResult{Text: "溢", Confidence: 0.90}, nil
					}
				}
				return MayhemOCRResult{}, nil
			},
		}
		events := runScenario(t, ocr, 6, true)
		if len(events) != 0 {
			t.Fatalf("expected 0 mayhem_slot_unrecognized after retry recovery, got %d: %+v", len(events), events)
		}
	})
}
