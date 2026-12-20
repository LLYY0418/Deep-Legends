package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// R328 T40 回归测试套件：全部基于 backend/testdata/mayhem-r328/ 真实游戏裁剪帧夹具（不读取 docs/），
// 覆盖品质判定、全池图标校验、标题区独立遮挡、D17 按槽位记忆、同组防重、D16 贝叶斯收缩推荐、Hub 槽位保护及延迟/CPU 约束。

type r328T40Manifest struct {
	Version    int                  `json:"version"`
	GameRect   MayhemRecognizerRect `json:"gameRect"`
	CropOrigin struct {
		X int `json:"x"`
		Y int `json:"y"`
	} `json:"cropOrigin"`
	Frames []r328T40ManifestFrame `json:"frames"`
}

type r328T40ManifestFrame struct {
	File               string            `json:"file"`
	Sequence           string            `json:"sequence"`
	TimestampMs        int64             `json:"timestampMs"`
	Phase              string            `json:"phase"`
	ExpectedPresent    bool              `json:"expectedPresent"`
	ExpectedCardCount  int               `json:"expectedCardCount"`
	ExpectedRarity     string            `json:"expectedRarity"`
	ExpectedAugmentIDs []int64           `json:"expectedAugmentIds"`
	MockOCRTitles      map[string]string `json:"mockOcrTitles"`
	Occluded           bool              `json:"occluded"`
	Note               string            `json:"note"`
}

type r328T40LoadedFrame struct {
	meta r328T40ManifestFrame
	view MayhemPixelView
}

func loadR328T40Fixtures(t *testing.T) (r328T40Manifest, []r328T40LoadedFrame) {
	t.Helper()
	baseDir := filepath.Join("testdata", "mayhem-r328")
	raw, err := os.ReadFile(filepath.Join(baseDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read r328 manifest failed: %v", err)
	}
	var mf r328T40Manifest
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal r328 manifest failed: %v", err)
	}
	loaded := make([]r328T40LoadedFrame, 0, len(mf.Frames))
	for _, fr := range mf.Frames {
		p := filepath.Join(baseDir, fr.File)
		f, err := os.Open(p)
		if err != nil {
			t.Fatalf("open fixture %s failed: %v", p, err)
		}
		img, err := jpeg.Decode(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("decode jpeg %s failed: %v", p, err)
		}
		loaded = append(loaded, r328T40LoadedFrame{
			meta: fr,
			view: NewMayhemPixelViewFromImage(img, image.Pt(mf.CropOrigin.X, mf.CropOrigin.Y)),
		})
	}
	return mf, loaded
}

// buildR328CatalogWithLCU1391 构造内建 261 海斗词典，并注入真机 LCU 1391（红包/与 3081 命运之武器同图标）干扰条目，
// 精确还原 0.13.14 真机中 3081 缺图标撞上 1391 导致假唯一错锁的环境。
func buildR328CatalogWithLCU1391(v3ClearFrame MayhemPixelView, gameRect MayhemRecognizerRect) []MayhemCatalogEntry {
	cat := BuildBundledMayhemCatalog()
	lay, ok := ComputeMayhemLayout(gameRect, 3, 1.0, nil)
	if !ok {
		return cat
	}
	icon3081, ok := ExtractMayhemIconVector(v3ClearFrame, lay.Slots[1].IconRect)
	if !ok {
		return cat
	}
	found1391 := false
	for i := range cat {
		if cat[i].ID == 1391 {
			cat[i].IconVec = append([]byte(nil), icon3081[:]...)
			cat[i].Rarity = MayhemRarityGold
			found1391 = true
			break
		}
	}
	if !found1391 {
		cat = append(cat, MayhemCatalogEntry{
			ID:      1391,
			Name:    "恭喜发财",
			Rarity:  MayhemRarityGold,
			IconVec: append([]byte(nil), icon3081[:]...),
		})
	}
	return cat
}

type r328T40SlotOCR struct {
	available bool
	layout    MayhemPanelLayout
	titles    map[string]string
	calls     int
}

func (o *r328T40SlotOCR) Available() bool { return o.available }

func (o *r328T40SlotOCR) RecognizeTitle(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.calls++
	if !o.available || len(o.titles) == 0 {
		return MayhemOCRResult{}, nil
	}
	cx := (rect.Min.X + rect.Max.X) / 2
	bestSlot := -1
	bestDist := 1 << 30
	for _, sl := range o.layout.Slots {
		scx := (sl.TitleRect.Min.X + sl.TitleRect.Max.X) / 2
		d := absInt(cx - scx)
		if d < bestDist {
			bestDist = d
			bestSlot = sl.Slot
		}
	}
	if bestSlot >= 0 {
		if txt, ok := o.titles[fmt.Sprintf("%d", bestSlot)]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.96}, nil
		}
	}
	return MayhemOCRResult{}, nil
}

func TestR328T40FixturesIntegrityAndSizeBudget(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	if len(frames) < 25 {
		t.Fatalf("expected >= 25 real fixture frames, got %d", len(frames))
	}
	baseDir := filepath.Join("testdata", "mayhem-r328")
	var totalBytes int64
	err := filepath.Walk(baseDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		totalBytes += info.Size()
		if filepath.Ext(path) == ".jpg" && info.Size() > 200*1024 {
			t.Errorf("fixture %s exceeds 200KB single-file budget: %d bytes", path, info.Size())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk fixtures failed: %v", err)
	}
	if totalBytes > 2560*1024 {
		t.Fatalf("total mayhem-r328 fixture size %d exceeds 2.5MB budget", totalBytes)
	}
	if mf.GameRect.W != 1280 || mf.GameRect.H != 720 {
		t.Fatalf("unexpected manifest gameRect: %+v", mf.GameRect)
	}
}

func TestR328T40RarityClassificationRealFrames(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	prismaticChecked := 0
	goldChecked := 0
	for _, fr := range frames {
		if !fr.meta.ExpectedPresent || fr.meta.Occluded {
			continue
		}
		gate := EvaluateMayhemGate(fr.view, mf.GameRect, 1.0, nil, nil)
		if !gate.Present {
			t.Fatalf("%s expected gate.Present=true, got false (slotHits=%d gapDark=%d)", fr.meta.File, gate.SlotHits, gate.GapDarkHits)
		}
		if fr.meta.ExpectedRarity == MayhemRarityPrismatic {
			prismaticChecked++
			if gate.Rarity == MayhemRaritySilver {
				t.Fatalf("regression: prismatic frame %s misclassified as silver (medH=%.1f medS=%.3f medV=%.3f)",
					fr.meta.File, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
			}
			if gate.Rarity != MayhemRarityPrismatic {
				t.Fatalf("prismatic frame %s got rarity=%q (want prismatic, medH=%.1f medS=%.3f medV=%.3f)",
					fr.meta.File, gate.Rarity, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
			}
		} else if fr.meta.ExpectedRarity == MayhemRarityGold {
			goldChecked++
			if gate.Rarity != MayhemRarityGold {
				t.Fatalf("gold frame %s got rarity=%q (want gold, medH=%.1f medS=%.3f medV=%.3f)",
					fr.meta.File, gate.Rarity, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
			}
		}
	}
	if prismaticChecked < 15 || goldChecked < 6 {
		t.Fatalf("insufficient real frames checked: prismatic=%d gold=%d", prismaticChecked, goldChecked)
	}

	// 同步校验合成白银/黄金/棱彩边框分类无回归。
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	for _, want := range []string{MayhemRaritySilver, MayhemRarityGold, MayhemRarityPrismatic} {
		v := r327BuildCardsPanelFrame(rect, want, []int64{1054, 1048, 1011}, nil, nil)
		g := EvaluateMayhemGate(v, rect, 1.0, nil, nil)
		if !g.Present || g.Rarity != want {
			t.Fatalf("synthetic %s panel got present=%v rarity=%q", want, g.Present, g.Rarity)
		}
	}
}

func TestR328T40NoWrongLocksOnRealCases(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	byBase := make(map[string]r328T40LoadedFrame, len(frames))
	for _, fr := range frames {
		byBase[filepath.Base(fr.meta.File)] = fr
	}
	v3Clear := byBase["v3-02000ms.jpg"]
	catalog := buildR328CatalogWithLCU1391(v3Clear.view, mf.GameRect)
	lay, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)

	cases := []struct {
		name     string
		file     string
		wantIDs  [3]int64
		forbidID int64
	}{
		{name: "v1_1054_not_1204", file: "v1-00000ms.jpg", wantIDs: [3]int64{1054, 1048, 1011}, forbidID: 1204},
		{name: "v2_2099_1006_not_double_1007", file: "v2-00000ms.jpg", wantIDs: [3]int64{2099, 1388, 1006}, forbidID: 1007},
		{name: "v3_3081_not_1391", file: "v3-02000ms.jpg", wantIDs: [3]int64{1326, 3081, 2116}, forbidID: 1391},
		{name: "s1_1392_not_2088", file: "s1-131314-prismatic-healthbar.jpg", wantIDs: [3]int64{1332, 1310, 1392}, forbidID: 2088},
	}

	t0 := time.Date(2026, 12, 13, 13, 14, 15, 0, time.UTC)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr, ok := byBase[tc.file]
			if !ok {
				t.Fatalf("missing fixture %s", tc.file)
			}
			matcher := NewMayhemCatalogMatcher(catalog, nil)
			ocr := &r328T40SlotOCR{available: true, layout: lay, titles: fr.meta.MockOCRTitles}
			engCfg := defaultMayhemProcEngineConfig()
			engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
			eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(128), ocr, nil, nil, &engCfg)
			eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

			var lastState *MayhemRecognizerStateEvent
			for k := 0; k < 2; k++ {
				out := eng.ProcessFrame(MayhemFrameInput{
					View:      fr.view,
					GameRect:  mf.GameRect,
					DPIScale:  1.0,
					Timestamp: t0.Add(time.Duration(k) * 55 * time.Millisecond),
				})
				if len(out.StateEvents) > 0 {
					ev := out.StateEvents[len(out.StateEvents)-1]
					lastState = &ev
				}
			}
			if lastState == nil || len(lastState.Slots) != 3 {
				t.Fatalf("expected active state with 3 slots, got %+v", lastState)
			}
			for i, wantID := range tc.wantIDs {
				got := lastState.Slots[i]
				if got.AugmentID == tc.forbidID {
					t.Fatalf("regression: slot %d wrong-locked to forbidden ID %d (want %d)", i, tc.forbidID, wantID)
				}
				if got.Status != MayhemSlotStatusReady || got.AugmentID != wantID {
					t.Fatalf("slot %d mismatch: got (%s, %d, %s), want (ready, %d)", i, got.Status, got.AugmentID, got.Method, wantID)
				}
			}
		})
	}

	// 验证全池校验：若强行把 1054 图标放到错误的 silver 子池查询，MatchIcon 必须因全池最优属于 prismatic 而拒绝假唯一！
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	v1Frame := byBase["v1-00000ms.jpg"]
	vec1054, ok := ExtractMayhemIconVector(v1Frame.view, lay.Slots[0].IconRect)
	if !ok {
		t.Fatal("extract 1054 icon failed")
	}
	wrongPoolRes := matcher.MatchIcon(vec1054, MayhemRaritySilver)
	if wrongPoolRes.Unique && wrongPoolRes.Best.AugmentID == 1204 {
		t.Fatalf("full-pool check failed: silver sub-pool still falsely locked 1054 -> 1204: %+v", wrongPoolRes)
	}
}

func TestR328T40HealthbarNoOcclusionAndSingleSlotIsolation(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	var v1First r328T40LoadedFrame
	for _, fr := range frames {
		if (fr.meta.Sequence == "s1" || fr.meta.Sequence == "v1") && fr.meta.ExpectedPresent {
			if filepath.Base(fr.meta.File) == "v1-00000ms.jpg" {
				v1First = fr
			}
			gate := EvaluateMayhemGate(fr.view, mf.GameRect, 1.0, nil, nil)
			if !gate.Present {
				t.Fatalf("%s expected present=true", fr.meta.File)
			}
			for i, blk := range gate.TooltipBlocked {
				if blk {
					t.Fatalf("healthbar frame %s slot %d falsely marked tooltipBlocked=true", fr.meta.File, i)
				}
			}
		}
	}

	// 验证单槽 TitleRect 遮挡绝不连坐其他槽，且不能把已硬锁槽降成 unknown。
	lay, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)
	occludedMid := cloneMayhemPixelViewWithRectFill(v1First.view, lay.Slots[1].TitleRect, color.NRGBA{R: 5, G: 8, B: 12, A: 255})
	occGate := EvaluateMayhemGate(occludedMid, mf.GameRect, 1.0, nil, nil)
	if !occGate.Present || len(occGate.TooltipBlocked) != 3 {
		t.Fatalf("occludedMid gate unexpected: present=%v tb=%v", occGate.Present, occGate.TooltipBlocked)
	}
	if occGate.TooltipBlocked[0] || !occGate.TooltipBlocked[1] || occGate.TooltipBlocked[2] {
		t.Fatalf("single-slot title occlusion must isolate slot 1 only, got tb=%v", occGate.TooltipBlocked)
	}

	// 已硬锁槽遭遇单槽遮挡：保持原 ID 1048 不变 unknown/loading。
	t0 := time.Date(2026, 12, 13, 13, 20, 0, 0, time.UTC)
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	ocr := &r328T40SlotOCR{available: true, layout: lay, titles: v1First.meta.MockOCRTitles}
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	eng.ProcessFrame(MayhemFrameInput{View: v1First.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: t0})
	eng.ProcessFrame(MayhemFrameInput{View: v1First.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	for k := 0; k < 4; k++ {
		out := eng.ProcessFrame(MayhemFrameInput{
			View:      occludedMid,
			GameRect:  mf.GameRect,
			DPIScale:  1.0,
			Timestamp: t0.Add(time.Duration(2+k) * 55 * time.Millisecond),
		})
		for _, ev := range out.StateEvents {
			if ev.Slots[1].Status != MayhemSlotStatusReady || ev.Slots[1].AugmentID != 1048 {
				t.Fatalf("hard-locked slot 1 degraded under title occlusion: %+v", ev.Slots)
			}
		}
	}
	eng.mu.Lock()
	s1 := eng.slots[1].state
	eng.mu.Unlock()
	if s1.Status != MayhemSlotStatusReady || s1.AugmentID != 1048 {
		t.Fatalf("hard-locked slot 1 must remain 1048 under occlusion, got %+v", s1)
	}
}

func TestR328T40HoverSequenceSlotMemoryProtected(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	var v2Frames []r328T40LoadedFrame
	for _, fr := range frames {
		if fr.meta.Sequence == "v2" {
			v2Frames = append(v2Frames, fr)
		}
	}
	if len(v2Frames) < 8 {
		t.Fatalf("expected >= 8 v2 hover frames, got %d", len(v2Frames))
	}

	lay, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 13, 25, 0, 0, time.UTC)
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	ocr := &r328T40SlotOCR{available: true, layout: lay, titles: v2Frames[0].meta.MockOCRTitles}
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(128), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 先在未悬停首帧锁定 [2099, 1388, 1006]。
	eng.ProcessFrame(MayhemFrameInput{View: v2Frames[0].view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: t0})
	eng.ProcessFrame(MayhemFrameInput{View: v2Frames[0].view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	ocrBeforeHover := ocr.calls

	want := [3]int64{2099, 1388, 1006}
	for idx, fr := range v2Frames {
		ts := t0.Add(time.Duration(2+idx) * 100 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fr.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: ts})
		if eng.Phase() != MayhemPhaseActive {
			t.Fatalf("hover frame %s dropped out of active phase: %v", fr.meta.File, eng.Phase())
		}
		for _, ev := range out.StateEvents {
			for i, w := range want {
				if ev.Slots[i].Status != MayhemSlotStatusReady || ev.Slots[i].AugmentID != w {
					t.Fatalf("hover frame %s degraded slot %d: got %+v want %d", fr.meta.File, i, ev.Slots[i], w)
				}
			}
		}
		eng.mu.Lock()
		for i, w := range want {
			if eng.slots[i].state.Status != MayhemSlotStatusReady || eng.slots[i].state.AugmentID != w {
				st := eng.slots[i].state
				eng.mu.Unlock()
				t.Fatalf("hover frame %s mutated tracker slot %d: got %+v want %d", fr.meta.File, i, st, w)
			}
		}
		eng.mu.Unlock()
	}
	if ocr.calls != ocrBeforeHover {
		t.Fatalf("hover sequence should not trigger extra OCR after hard lock: before=%d after=%d", ocrBeforeHover, ocr.calls)
	}
}

func TestR328T40SettingsPanelOcclusionSlotMemoryProtected(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	var v3Frames []r328T40LoadedFrame
	var s2Frame r328T40LoadedFrame
	for _, fr := range frames {
		if fr.meta.Sequence == "v3" {
			v3Frames = append(v3Frames, fr)
		}
		if fr.meta.Sequence == "s2" {
			s2Frame = fr
		}
	}
	if len(v3Frames) < 10 {
		t.Fatalf("expected >= 10 v3 frames, got %d", len(v3Frames))
	}

	lay, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)
	catalog := buildR328CatalogWithLCU1391(v3Frames[1].view, mf.GameRect)
	t0 := time.Date(2026, 12, 13, 13, 31, 0, 0, time.UTC)
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	ocr := &r328T40SlotOCR{available: true, layout: lay}
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(128), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 组合完整序列：清晰锁定 -> 设置面板多帧遮挡(含 s2 截图) -> 关闭设置面板恢复。
	seq := append([]r328T40LoadedFrame{}, v3Frames[:7]...)
	seq = append(seq, s2Frame)
	seq = append(seq, v3Frames[7:]...)

	want := [3]int64{1326, 3081, 2116}
	locked := false
	for idx, fr := range seq {
		if fr.meta.Occluded {
			// 设置面板遮挡期间，OCR 只能读到无关选项文字（或空），不得读出真实海克斯名。
			ocr.titles = map[string]string{"0": "视频", "1": "热键选项", "2": "音频"}
		} else {
			ocr.titles = fr.meta.MockOCRTitles
		}
		ts := t0.Add(time.Duration(idx) * 100 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fr.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: ts})
		if idx >= 1 {
			locked = true
		}
		if !locked {
			continue
		}
		for _, ev := range out.StateEvents {
			if !ev.Visible {
				// R331 T13：设置面板全遮挡期间允许隐藏叠加层，但非遮挡帧不得误发 disappear，且内部槽位记忆必须完好保留。
				if !fr.meta.Occluded {
					t.Fatalf("non-occluded frame %s falsely emitted disappear", fr.meta.File)
				}
				continue
			}
			for i, w := range want {
				if ev.Slots[i].Status != MayhemSlotStatusReady || ev.Slots[i].AugmentID != w {
					t.Fatalf("settings occlusion frame %s degraded slot %d: got %+v want %d", fr.meta.File, i, ev.Slots[i], w)
				}
			}
		}
		eng.mu.Lock()
		for i, w := range want {
			if eng.slots[i].state.Status != MayhemSlotStatusReady || eng.slots[i].state.AugmentID != w {
				st := eng.slots[i].state
				eng.mu.Unlock()
				t.Fatalf("settings occlusion frame %s mutated slot %d: got %+v want %d", fr.meta.File, i, st, w)
			}
		}
		eng.mu.Unlock()
	}
}

func TestR328T40SingleSlotRerollUpdatesOnlyThatSlot(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 13, 35, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1103)},
		{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1202)},
	}
	vInit := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1101, 1102, 1103}, nil, nil)
	vRerollMid := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1101, 1202, 1103}, nil, nil)

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	out1 := eng.ProcessFrame(MayhemFrameInput{View: vInit, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(out1.StateEvents) != 1 || out1.StateEvents[0].Slots[1].AugmentID != 1102 {
		t.Fatalf("strong signal should enter and lock [1101,1102,1103] on first frame, got %+v", out1.StateEvents)
	}
	ocrAfterLock := ocr.snapshotTotalCalls()

	// 仅 1 帧偏离（< 2 帧）不得切换槽 1，也不得发 loading/unknown！
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "新乙卡", 2: "丙卡"})
	outDiv1 := eng.ProcessFrame(MayhemFrameInput{View: vRerollMid, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	if len(outDiv1.StateEvents) != 0 {
		t.Fatalf("single diverge frame must not swap or clear hard-locked slot: %+v", outDiv1.StateEvents)
	}

	// 连续第 2 帧偏离且停稳 -> 原子切换槽 1 为 1202，零 loading/unknown，槽 0/2 保持 1101/1103 不变，轮次仍为 1。
	outDiv2 := eng.ProcessFrame(MayhemFrameInput{View: vRerollMid, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
	if len(outDiv2.StateEvents) != 1 || outDiv2.StateEvents[0].Trigger != MayhemTriggerReroll || outDiv2.StateEvents[0].Round != 1 {
		t.Fatalf("expected atomic round-1 reroll on 2nd diverged steady frame, got %+v", outDiv2.StateEvents)
	}
	sl := outDiv2.StateEvents[0].Slots
	if sl[0].AugmentID != 1101 || sl[1].AugmentID != 1202 || sl[2].AugmentID != 1103 ||
		sl[0].Status != MayhemSlotStatusReady || sl[1].Status != MayhemSlotStatusReady || sl[2].Status != MayhemSlotStatusReady {
		t.Fatalf("single-slot reroll must update only slot 1 without loading fallback, got %+v", sl)
	}
	if ocr.snapshotTotalCalls() != ocrAfterLock {
		t.Fatalf("full-pool unique icon swap should require zero extra OCR, before=%d after=%d", ocrAfterLock, ocr.snapshotTotalCalls())
	}
}

func TestR328T40NewRoundAndSessionStopClearMemory(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	t0 := time.Date(2026, 12, 13, 13, 40, 0, 0, time.UTC)
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "一甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "一乙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "一丙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1103)},
		{ID: 2101, Name: "二甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2101)},
		{ID: 2102, Name: "二乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2102)},
		{ID: 2103, Name: "二丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2103)},
		{ID: 3101, Name: "三甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(3101)},
		{ID: 3102, Name: "三乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(3102)},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)
	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2101, 2102, 2103}, nil, nil)
	r3SameRarityView := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{3101, 3102, 2103}, nil, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 第 1 轮锁定 -> 选完消失。
	outR1 := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(outR1.StateEvents) != 1 || outR1.StateEvents[0].Round != 1 {
		t.Fatalf("expected round 1 appear, got %+v", outR1.StateEvents)
	}
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
	outDis := eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(120 * time.Millisecond)})
	if len(outDis.StateEvents) != 1 || outDis.StateEvents[0].Visible || eng.Phase() != MayhemPhaseIdle {
		t.Fatalf("expected disappear into idle, got phase=%v events=%+v", eng.Phase(), outDis.StateEvents)
	}

	// 2. 新一轮（消失后再现非本组新卡）-> 推进到 Round 2 并重新识别。
	eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(300 * time.Millisecond)})
	outR2 := eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(360 * time.Millisecond)})
	if eng.CurrentRound() != 2 || eng.CompletedRounds() != 1 {
		t.Fatalf("expected advance to round 2 after disappear+new cards, got completed=%d current=%d (events=%+v)",
			eng.CompletedRounds(), eng.CurrentRound(), outR2.StateEvents)
	}
	eng.mu.Lock()
	r2IDs := [3]int64{eng.slots[0].state.AugmentID, eng.slots[1].state.AugmentID, eng.slots[2].state.AugmentID}
	eng.mu.Unlock()
	if r2IDs != [3]int64{2101, 2102, 2103} {
		t.Fatalf("round 2 slots mismatch: got %v", r2IDs)
	}

	// 3. 可见期同一事件 >=2 槽同时换成不同有效 ID（D11）-> 自动推进到 Round 3。
	eng.ProcessFrame(MayhemFrameInput{View: r3SameRarityView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(500 * time.Millisecond)})
	outR3 := eng.ProcessFrame(MayhemFrameInput{View: r3SameRarityView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
	if eng.CurrentRound() != 3 || eng.CompletedRounds() != 2 || len(outR3.StateEvents) != 1 || outR3.StateEvents[0].Round != 3 {
		t.Fatalf("D11: >=2 simultaneous slot swaps must advance round to 3, got completed=%d current=%d events=%+v",
			eng.CompletedRounds(), eng.CurrentRound(), outR3.StateEvents)
	}

	// 4. 对局结束（MayhemCmdStop）-> 彻底清空槽位与挂起记忆。
	stopEvs := eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "game-over"})
	if len(stopEvs) != 1 || stopEvs[0].Visible {
		t.Fatalf("stop must emit disappear event, got %+v", stopEvs)
	}
	eng.mu.Lock()
	suspendedAfterStop := eng.suspended.valid
	anyLockLeft := false
	for i := range eng.slots {
		if eng.slots[i].lockLevel != mayhemSlotLockNone || eng.slots[i].state.AugmentID != 0 {
			anyLockLeft = true
		}
	}
	eng.mu.Unlock()
	if suspendedAfterStop || anyLockLeft || eng.CompletedRounds() != 0 {
		t.Fatalf("stop must clear all slot/suspended memory: suspended=%v anyLock=%v completed=%d",
			suspendedAfterStop, anyLockLeft, eng.CompletedRounds())
	}
}

func TestR328T40NoDuplicateSlotIDsInGroup(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 13, 45, 0, 0, time.UTC)

	// 故意让槽 0 和槽 2 使用同一个唯一图标模板（模拟缺图或两槽同图被软锁成同一 ID 1101）：
	// 1) 无 OCR 时绝不能输出两个槽都是 1101（必须至少把冲突槽降级为 unknown）；
	// 2) 有 OCR 时自动走 OCR 解出 [1101, 1102, 1103]，绝不重复！
	dupIcon := r327SynthIconVec(1101)
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "飞升仪式", Rarity: MayhemRarityPrismatic, IconVec: dupIcon},
		{ID: 1102, Name: "无限循环往复", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "利刃华尔兹", Rarity: MayhemRarityPrismatic}, // 缺图标，与 1101 同图
	}
	frame := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1101, 1102, 1103}, map[int64][]byte{1103: dupIcon}, nil)

	t.Run("NoOCR_NeverEmitsDuplicateID", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		out := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
		if len(out.StateEvents) != 1 {
			t.Fatalf("expected 1 state event, got %d", len(out.StateEvents))
		}
		seen := map[int64]int{}
		for _, s := range out.StateEvents[0].Slots {
			if s.Status == MayhemSlotStatusReady && s.AugmentID >= mayhemMinAugmentID {
				seen[s.AugmentID]++
				if seen[s.AugmentID] > 1 {
					t.Fatalf("D17 violation: duplicate AugmentID %d emitted in same group: %+v", s.AugmentID, out.StateEvents[0].Slots)
				}
			}
		}
	})

	t.Run("WithOCR_ResolvesCollisionToDistinctHardLocks", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "飞升仪式", 1: "无限循环往复", 2: "利刃华尔兹"})
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		out := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
		if len(out.StateEvents) != 1 {
			t.Fatalf("expected 1 state event, got %d", len(out.StateEvents))
		}
		sl := out.StateEvents[0].Slots
		if sl[0].AugmentID != 1101 || sl[1].AugmentID != 1102 || sl[2].AugmentID != 1103 {
			t.Fatalf("expected collision resolved via OCR to [1101,1102,1103], got %+v", sl)
		}
	})
}

func TestR328T40D16BayesianRecommendAndHubSlotGuard(t *testing.T) {
	// 1. D16 贝叶斯收缩（m=200）：76 场 75% 小样本下发原始胜率 0.75，但绝不抢走 5000 场 58% 主力卡的 ★推荐。
	hero := &mayhemInGameHeroData{
		ChampionID:      145,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1054: "物法皆修",
			1048: "珠光护手",
			1011: "你摸不到",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1054: {Tier: "S", WinRate: 0.750, PickRate: 0.002, StageRank: 1, StageTotal: 80, Games: 76},
				1048: {Tier: "OP", WinRate: 0.580, PickRate: 0.140, StageRank: 2, StageTotal: 80, Games: 5000},
				1011: {Tier: "A", WinRate: 0.520, PickRate: 0.080, StageRank: 25, StageTotal: 80, Games: 3000},
				// 补足表整体背景样本使该统计表整体加权均值约为 50.0%（还原真实英雄全表分布）。
				1901: {Tier: "C", WinRate: 0.460, StageRank: 60, StageTotal: 80, Games: 12000},
				1902: {Tier: "B", WinRate: 0.495, StageRank: 40, StageTotal: 80, Games: 10000},
			},
		},
		Styles: []MayhemStyle{},
	}

	res := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    145,
		Patch:         "16.24",
		Round:         1,
		CardCount:     3,
		Settings:      MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true},
		Hero:          hero,
		SortedIDs:     []int64{1011, 1048, 1054},
		AllSlotsReady: true,
	})
	cSmall := res.CardsByID[1054]
	cMain := res.CardsByID[1048]
	cMid := res.CardsByID[1011]
	if cSmall.WinRate == nil || math.Abs(*cSmall.WinRate-0.750) > 1e-6 || cSmall.Games != 76 {
		t.Fatalf("D16: small sample card (76 games) must still emit raw winRate 0.750, got %+v", cSmall)
	}
	if cSmall.Recommended {
		t.Fatalf("D16 violation: 76-game 75%% card must NOT steal ★ recommend from 5000-game 58%% card")
	}
	if !cMain.Recommended || res.RecommendedID != 1048 || cMain.WinRate == nil || math.Abs(*cMain.WinRate-0.580) > 1e-6 {
		t.Fatalf("D16: expected 5000-game 58%% card (1048) to win shrunk recommendation, got main=%+v recID=%d", cMain, res.RecommendedID)
	}
	if cMid.Recommended || cMid.WinRate == nil || math.Abs(*cMid.WinRate-0.520) > 1e-6 {
		t.Fatalf("mid card unexpected: %+v", cMid)
	}

	// D9 保留：有任意槽未 ready 时整组不亮 ★推荐。
	resIncomplete := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    145,
		Patch:         "16.24",
		Round:         1,
		CardCount:     3,
		Settings:      MayhemOverlayInGameSettings{RecommendBadge: true},
		Hero:          hero,
		SortedIDs:     []int64{1048, 1054},
		AllSlotsReady: false,
	})
	if resIncomplete.RecommendedID != 0 || resIncomplete.CardsByID[1048].Recommended || resIncomplete.CardsByID[1054].Recommended {
		t.Fatalf("D9 violated: incomplete slots must suppress ★ recommend, got %+v", resIncomplete)
	}

	// 2. D17 Hub 层槽位保护防线（经生产注册回调 handleMayhemRecognizerInGameStateWithSlotGuard 端到端验证）。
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
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	pushGuarded := func(trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
			GameIDHash:  "r328-guard-01",
			ChampionID:  145,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Visible:   true,
				Trigger:   trigger,
				Round:     1,
				Rarity:    MayhemRarityPrismatic,
				CardCount: 3,
				GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
				Slots:     slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatal("expected in-game overlay message from guarded hub")
		}
		return msg
	}

	m1 := pushGuarded(MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1054, Confidence: 0.96},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1048, Confidence: 0.98},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1011, Confidence: 0.95},
	})
	if m1.Cards[0].AugmentID != 1054 || m1.Cards[1].AugmentID != 1048 || m1.Cards[2].AugmentID != 1011 || !m1.Cards[1].Recommended {
		t.Fatalf("guarded initial frame unexpected: %+v", m1.Cards)
	}

	// 注入遮挡 unknown + 无遮挡 unknown + 极低置信错误 ID：Hub 必须全部拒绝并维持 [1054, 1048, 1011]。
	mBlocked := pushGuarded(MayhemTriggerUpdate, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusUnknown, AugmentID: 0, TooltipBlocked: true},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1901, Confidence: 0.45},
		{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
	})
	if mBlocked.Cards[0].AugmentID != 1054 || mBlocked.Cards[1].AugmentID != 1048 || mBlocked.Cards[2].AugmentID != 1011 ||
		mBlocked.Cards[0].Status != MayhemSlotStatusReady || mBlocked.Cards[2].Status != MayhemSlotStatusReady || !mBlocked.Cards[1].Recommended {
		t.Fatalf("Hub slot guard failed to protect known slots from occlusion/low-conf unknown: %+v", mBlocked.Cards)
	}

	// 注入全槽同时 loading（非单槽重随）：Hub 同样拒绝清空。
	mAllLoad := pushGuarded(MayhemTriggerReroll, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusLoading},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusLoading},
	})
	if mAllLoad.Cards[0].AugmentID != 1054 || mAllLoad.Cards[1].AugmentID != 1048 || mAllLoad.Cards[2].AugmentID != 1011 {
		t.Fatalf("Hub slot guard failed to block multi-slot loading wipe: %+v", mAllLoad.Cards)
	}
}

func TestR328T40LatencyCPUAndRealVideoReplayComparison(t *testing.T) {
	// 1. 延迟与 CPU 约束硬断言：
	// - 误报/灰区静默上限 <= 2 帧且 <= 180ms（旧版为 5 帧 / 400ms）；
	// - 生产子进程配置启用 StrongSignalFastEnter=true；
	// - 生产子进程 Idle 节拍维持 180ms，确保无三选一时 CPU 相对 R327 零回退。
	if mayhemPendingRoundCheckStableGrayMaxFrames > 2 || mayhemPendingRoundCheckStableGrayMaxWindow > 200*time.Millisecond {
		t.Fatalf("pending round gray silence too long: frames=%d window=%v",
			mayhemPendingRoundCheckStableGrayMaxFrames, mayhemPendingRoundCheckStableGrayMaxWindow)
	}
	procCfg := defaultMayhemProcEngineConfig()
	if !procCfg.StrongSignalFastEnter {
		t.Fatal("defaultMayhemProcEngineConfig must enable StrongSignalFastEnter")
	}
	if procCfg.IdlePollInterval != 180*time.Millisecond {
		t.Fatalf("IdlePollInterval=%v, want 180ms to guarantee zero Idle CPU regression vs R327", procCfg.IdlePollInterval)
	}

	// 2. 与改前基线同口径回放 s1/v1/v2/v3 四段真实帧序列，验证零未识别、零错锁、零品质误判与首帧展开！
	mf, frames := loadR328T40Fixtures(t)
	bySeq := map[string][]r328T40LoadedFrame{}
	var v3Clear MayhemPixelView
	for _, fr := range frames {
		bySeq[fr.meta.Sequence] = append(bySeq[fr.meta.Sequence], fr)
		if filepath.Base(fr.meta.File) == "v3-02000ms.jpg" {
			v3Clear = fr.view
		}
	}
	lay, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)
	catalog := buildR328CatalogWithLCU1391(v3Clear, mf.GameRect)

	type seqSummary struct {
		steps             int
		observedSlots     int
		correct           int
		unknown           int
		loading           int
		wrongLock         int
		rarityWrong       int
		rarityTotal       int
		expandDelayFrames int
		firstFrameOCR     int
		ocrCalls          int
		iconHits          int
	}

	replaySeq := func(seqName string) seqSummary {
		list := bySeq[seqName]
		// 与改前基线一致：首帧重复 1 次启动入场（若启用强信号直入则首帧即进 Active），v3 遮挡期 OCR 仅输出无关选项字样。
		var run []r328T40LoadedFrame
		if len(list) > 0 {
			run = append(run, list[0])
			run = append(run, list...)
		}
		t0 := time.Date(2026, 12, 13, 13, 14, 15, 0, time.UTC)
		matcher := NewMayhemCatalogMatcher(catalog, nil)
		ocr := &r328T40SlotOCR{available: true, layout: lay}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(128), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		sum := seqSummary{steps: len(run), expandDelayFrames: -1, firstFrameOCR: -1}
		sawCollapsed := false
		expandStartStep := -1
		for idx, fr := range run {
			if fr.meta.Occluded {
				ocr.titles = map[string]string{"0": "视频", "1": "热键选项", "2": "音频"}
			} else {
				ocr.titles = fr.meta.MockOCRTitles
			}
			ts := t0.Add(time.Duration(idx) * 100 * time.Millisecond)
			out := eng.ProcessFrame(MayhemFrameInput{View: fr.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: ts})
			if !fr.meta.ExpectedPresent {
				if eng.Phase() == MayhemPhaseIdle {
					sawCollapsed = true
				}
				continue
			}
			if sawCollapsed && expandStartStep < 0 {
				expandStartStep = idx
			}
			if !fr.meta.Occluded {
				sum.rarityTotal++
				if out.Gate.Rarity != fr.meta.ExpectedRarity {
					sum.rarityWrong++
				}
			}
			if eng.Phase() == MayhemPhaseActive {
				if sum.firstFrameOCR < 0 {
					sum.firstFrameOCR = ocr.calls
				}
				if expandStartStep >= 0 && sum.expandDelayFrames < 0 && len(out.StateEvents) > 0 {
					sum.expandDelayFrames = idx - expandStartStep
				}
				eng.mu.Lock()
				for i := 0; i < 3; i++ {
					st := eng.slots[i].state
					sum.observedSlots++
					switch st.Status {
					case MayhemSlotStatusReady:
						if i < len(fr.meta.ExpectedAugmentIDs) && st.AugmentID == fr.meta.ExpectedAugmentIDs[i] {
							sum.correct++
						} else {
							sum.wrongLock++
						}
					case MayhemSlotStatusUnknown:
						sum.unknown++
					case MayhemSlotStatusLoading:
						sum.loading++
					}
				}
				eng.mu.Unlock()
			}
		}
		sum.ocrCalls = ocr.calls
		sum.iconHits = eng.FlushMetrics(1000, 0.1, 1.0).Hits.Icon
		return sum
	}

	for _, seqName := range []string{"s1", "v1", "v2", "v3"} {
		s := replaySeq(seqName)
		t.Logf("AFTER SEQ=%s steps=%d observedSlots=%d correct=%d unknown=%d loading=%d wrongLock=%d rarityWrong=%d/%d expandDelayFrames=%d firstFrameOCR=%d ocrCalls=%d iconHits=%d",
			seqName, s.steps, s.observedSlots, s.correct, s.unknown, s.loading, s.wrongLock, s.rarityWrong, s.rarityTotal, s.expandDelayFrames, s.firstFrameOCR, s.ocrCalls, s.iconHits)
		if s.unknown != 0 || s.loading != 0 || s.wrongLock != 0 || s.rarityWrong != 0 {
			t.Fatalf("after replay %s still has regressions: %+v", seqName, s)
		}
		if seqName == "v1" && s.expandDelayFrames != 0 {
			t.Fatalf("v1 strong-signal expand should settle on 0 delay frames (same frame), got %d", s.expandDelayFrames)
		}
	}
}

func TestR328T40MergeLCUMayhemCatalogPrioritizesMissingBundledIcons(t *testing.T) {
	bundled := []MayhemCatalogEntry{
		{ID: 1326, Name: "夜狩", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(1326)},
		{ID: 3081, Name: "命运之武器", Rarity: MayhemRarityGold}, // 内置缺图标条目
	}
	lcu := []gameplayAugment{
		{ID: 105, Name: "斗魂低ID干扰", Rarity: "kGold", IconPath: "/lol-game-data/assets/105.png"},
		{ID: 1391, Name: "恭喜发财", Rarity: "kGold", IconPath: "/lol-game-data/assets/1391.png"},
		{ID: 3081, Name: "命运之武器", Rarity: "kGold", IconPath: "/lol-game-data/assets/3081.png"},
	}
	var fetchedMu sync.Mutex
	fetchedPaths := []string{}
	// 故意将 maxIconFetch 设为 1：第 1 轮必须优先为内置缺图标的 3081 补图，而非被 LCU 新增的 1391 挤占配额！
	merged := mergeLCUMayhemCatalog(bundled, lcu, 1, func(primary, _ string) ([]byte, bool) {
		// 使用互斥锁保护回调写入的切片，满足测试捕获静态护栏。
		fetchedMu.Lock()
		defer fetchedMu.Unlock()
		fetchedPaths = append(fetchedPaths, primary)
		return r327SynthIconVec(3081), true
	})

	if len(fetchedPaths) != 1 || fetchedPaths[0] != "/lol-game-data/assets/3081.png" {
		t.Fatalf("expected 3081 missing bundled icon prioritized first, got fetched=%v", fetchedPaths)
	}
	found3081 := false
	for _, e := range merged {
		if e.ID < mayhemMinAugmentID {
			t.Fatalf("non-mayhem ID < 1000 leaked into merged catalog: %+v", e)
		}
		if e.ID == 3081 {
			found3081 = true
			if len(e.IconVec) != mayhemIconVecLen {
				t.Fatalf("expected 3081 icon backfilled, got len=%d", len(e.IconVec))
			}
		}
	}
	if !found3081 {
		t.Fatal("missing 3081 in merged catalog")
	}
}

func cloneMayhemPixelViewWithRectFill(src MayhemPixelView, fillRect image.Rectangle, c color.NRGBA) MayhemPixelView {
	pix := make([]byte, len(src.Pix))
	copy(pix, src.Pix)
	r := fillRect.Intersect(src.Bounds)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		rowOff := (y - src.Bounds.Min.Y) * src.Stride
		for x := r.Min.X; x < r.Max.X; x++ {
			off := rowOff + (x-src.Bounds.Min.X)*4
			pix[off+0] = c.R
			pix[off+1] = c.G
			pix[off+2] = c.B
			pix[off+3] = c.A
		}
	}
	return MayhemPixelView{
		Pix:    pix,
		Stride: src.Stride,
		Bounds: src.Bounds,
	}
}

// ---------- R328 T40 返工 1 专项回归测试（覆盖审查问题 1–8） ----------

// TestR328T40Rework1HubSoftHiddenBatchNewRound 验证问题 1：
// 第 1 轮消失（cur.softHidden=true）后，第 2 轮首帧为 loading/unknown 或仅先到 1 张恰好与第 1 轮相同的卡时，
// guardInGameUpdateSlots 必须直接放行而不回填旧轮卡片，不误清 softHidden，随后新卡分批到达时准确推进到第 2 轮并查 Stages[2]。
func TestR328T40Rework1HubSoftHiddenBatchNewRound(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      145,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1054: "物法皆修",
			1048: "珠光护手",
			1011: "你摸不到",
			2099: "飞升仪式",
			1388: "无限循环往复",
			1006: "利刃华尔兹",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1054: {Tier: "A", WinRate: 0.510, StageRank: 20, StageTotal: 80, Games: 2000},
				1048: {Tier: "OP", WinRate: 0.580, StageRank: 2, StageTotal: 80, Games: 5000},
				1011: {Tier: "B", WinRate: 0.490, StageRank: 45, StageTotal: 80, Games: 2500},
			},
			2: {
				1054: {Tier: "B", WinRate: 0.485, StageRank: 50, StageTotal: 90, Games: 1800},
				2099: {Tier: "S", WinRate: 0.545, StageRank: 8, StageTotal: 90, Games: 3200},
				1388: {Tier: "OP", WinRate: 0.575, StageRank: 1, StageTotal: 90, Games: 4100},
				1006: {Tier: "A", WinRate: 0.520, StageRank: 22, StageTotal: 90, Games: 2600},
			},
		},
		Styles: []MayhemStyle{},
	}

	runCase := func(t *testing.T, name string, gameHash string, firstNewRoundSlots []MayhemRecognizerSlotState, expectBatch1Slot0 int64) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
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
					ScaleFactor:   1.0,
					ClientRect:    MayhemWindowRect{W: 1920, H: 1080},
					ClientRectDip: MayhemWindowRect{W: 1920, H: 1080},
				}, true
			}
			hub.mu.Unlock()
			sub, _, _, _, _ := hub.subscribe()
			defer hub.unsubscribe(sub)

			push := func(trigger string, round int, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
				t.Helper()
				a.handleMayhemRecognizerInGameStateWithSlotGuard(MayhemInGameStateUpdate{
					GameIDHash:  gameHash,
					ChampionID:  145,
					Patch:       "16.24",
					OverlayEmit: true,
					Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
					State: MayhemRecognizerStateEvent{
						Type:      MayhemMsgState,
						Visible:   true,
						Trigger:   trigger,
						Round:     round,
						Rarity:    MayhemRarityPrismatic,
						CardCount: 3,
						GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
						Slots:     slots,
					},
				})
				msg, ok := r327DrainLastInGameMsg(t, sub)
				if !ok {
					t.Fatal("expected in-game overlay message")
				}
				return msg
			}

			// 第 1 轮出现并稳定：[1054, 1048, 1011]
			m1 := push(MayhemTriggerAppear, 1, []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1054, Confidence: 0.96},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1048, Confidence: 0.98},
				{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1011, Confidence: 0.95},
			})
			if m1.Round != 1 || !m1.Cards[1].Recommended {
				t.Fatalf("round 1 initial mismatch: %+v", m1)
			}

			// 选完消失 -> Hub 进入 softHidden=true
			a.HideMayhemInGameOverlay(false)
			_ = sub.drain()

			// 第 2 轮首帧（Trigger=appear）包含 loading/unknown（或 1 槽旧卡+2 槽 loading/unknown）：
			// guardInGameUpdateSlots 严禁回填第 1 轮旧卡，且不得误清 softHidden。
			m2First := push(MayhemTriggerAppear, 2, firstNewRoundSlots)
			if m2First.Cards[1].Status == MayhemSlotStatusReady || m2First.Cards[2].Status == MayhemSlotStatusReady {
				t.Fatalf("softHidden round-2 appear must NOT backfill old round-1 cards: %+v", m2First.Cards)
			}
			for _, c := range m2First.Cards {
				if c.Recommended {
					t.Fatalf("incomplete round-2 appear must suppress ★ recommend: %+v", m2First.Cards)
				}
			}
			hub.mu.Lock()
			stillSoftHidden := hub.inGameCurrentRound.softHidden
			hub.mu.Unlock()
			if !stillSoftHidden {
				t.Fatal("softHidden must remain true while round-2 slots are still loading/unknown")
			}

			// 分批到达 1：槽 1 先识出第 2 轮新卡 1388（不在第 1 轮 deckIDs 内），立刻推进 Round=2。
			m2Batch1 := push(MayhemTriggerUpdate, 2, []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: expectBatch1Slot0, Confidence: 0.96},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1388, Confidence: 0.97},
				{Slot: 2, Status: MayhemSlotStatusLoading},
			})
			if m2Batch1.Round != 2 {
				t.Fatalf("round-2 batch 1 must advance to Round=2 (not swallowed into round 1), got round=%d cards=%+v", m2Batch1.Round, m2Batch1.Cards)
			}

			// 分批到达 2：全部 3 槽齐备 -> 查 Stages[2]（stageTotal=90）并推荐 1388（57.5%）。
			m2Full := push(MayhemTriggerUpdate, 2, []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: expectBatch1Slot0, Confidence: 0.96},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1388, Confidence: 0.97},
				{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1006, Confidence: 0.96},
			})
			if m2Full.Round != 2 || m2Full.Cards[1].StageTotal != 90 || !m2Full.Cards[1].Recommended || m2Full.Cards[1].AugmentID != 1388 {
				t.Fatalf("round-2 full batch must use Stages[2] and recommend 1388, got round=%d cards=%+v", m2Full.Round, m2Full.Cards)
			}
		})
	}

	runCase(t, "AllLoadingUnknownThenBatchNewCards", "r328-softhidden-a", []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusLoading},
		{Slot: 1, Status: MayhemSlotStatusUnknown},
		{Slot: 2, Status: MayhemSlotStatusLoading},
	}, 2099)

	runCase(t, "OneOldCardSubsetPlusLoadingThenBatchNewCards", "r328-softhidden-b", []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1054, Confidence: 0.95},
		{Slot: 1, Status: MayhemSlotStatusLoading},
		{Slot: 2, Status: MayhemSlotStatusUnknown},
	}, 1054)
}

// TestR328T40Rework1Bundled261RerollOCRFailureAndFirstFrameBudget 验证问题 2：
//  1. 内置 261 词典（3 稀有度均有缺图）下，首帧唯一图标卡直接零 OCR 图标直锁，多高风险软锁槽受单帧 OCR 预算（<=1）保护并延后异步复核；
//  2. 261 词典单槽重随 + OCR 失败 / 标题遮挡：唯一图标卡不依赖 OCR 直接换卡；共享图标卡 OCR 失败时绝不永久停在旧卡，
//     先退锁显示 loading/unknown，OCR 恢复或遮挡解除后自动识出新卡并重锁，彻底失败则停在 unknown 而非旧卡。
func TestR328T40Rework1Bundled261RerollOCRFailureAndFirstFrameBudget(t *testing.T) {
	mf, frames := loadR328T40Fixtures(t)
	byBase := make(map[string]r328T40LoadedFrame, len(frames))
	for _, fr := range frames {
		byBase[filepath.Base(fr.meta.File)] = fr
	}
	v1Frame := byBase["v1-00000ms.jpg"]
	v3Clear := byBase["v3-02000ms.jpg"]
	lay1280, _ := ComputeMayhemLayout(mf.GameRect, 3, 1.0, nil)
	catalog261With1391 := buildR328CatalogWithLCU1391(v3Clear.view, mf.GameRect)

	t.Run("FirstFrameOCRBudgetAndIconDirectLockOn261Catalog", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
		matcher := NewMayhemCatalogMatcher(catalog261With1391, nil)
		ocr := &r328T40SlotOCR{available: true, layout: lay1280, titles: v1Frame.meta.MockOCRTitles}
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out := eng.ProcessFrame(MayhemFrameInput{View: v1Frame.view, GameRect: mf.GameRect, DPIScale: 1.0, Timestamp: t0})
		if len(out.StateEvents) != 1 || out.StateEvents[0].Trigger != MayhemTriggerAppear {
			t.Fatalf("v1 should enter active on first frame, got %+v", out.StateEvents)
		}
		if ocr.calls != 0 {
			t.Fatalf("v1 3 unique icon cards on 261 catalog must use 0 first-frame OCR calls, got %d", ocr.calls)
		}
		metrics := eng.FlushMetrics(1000, 0.1, 1.0)
		if metrics.Hits.Icon != 3 {
			t.Fatalf("expected 3 icon direct-lock hits on v1 first frame, got %+v", metrics.Hits)
		}
	})

	t.Run("MultiHighRiskMissingIconSlotsRespectFirstFrameOCRBudgetAndAsyncVerify", func(t *testing.T) {
		// 261 词典中 1390(与缺图3036同键aram_phenomenalevil)、2119(与缺图3004同键overextender)、2077(与缺图3150同键upgradehubris)
		// 均为黄金全池唯一图标卡但各自存在同 IconKey 的缺图条目（FullPoolRawUnique=true, FullPoolUnique=false）。
		// 同时出现在首帧时：首帧 OCR 预算严格 <=1，其余 2 槽以 SoftLock(MayhemMethodIcon) 即时出卡，随后 2 帧逐槽异步 OCR 复核升级硬锁（并纠偏 1390->3036）。
		cat := BuildBundledMayhemCatalog()
		iconByID := map[int64][]byte{}
		for _, e := range cat {
			if e.ID == 1390 || e.ID == 2119 || e.ID == 2077 {
				iconByID[e.ID] = append([]byte(nil), e.IconVec...)
			}
		}
		if len(iconByID) != 3 {
			t.Fatalf("expected bundled icons for 1390/2119/2077, got %d", len(iconByID))
		}
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		frame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1390, 2119, 2077}, iconByID, nil)

		t0 := time.Date(2026, 12, 13, 14, 5, 0, 0, time.UTC)
		ocr := &r327ScriptedSlotOCR{available: true}
		// 模拟槽 0 实际是缺图同图卡 3036 翻倍时间，槽 1/2 分别是 2119/2077。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "翻倍时间", 1: "过量延伸者", 2: "贪欲束缚"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out1 := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if len(out1.StateEvents) != 1 {
			t.Fatalf("expected first-frame appear, got %+v", out1.StateEvents)
		}
		if gotOCR := ocr.snapshotTotalCalls(); gotOCR > 1 {
			t.Fatalf("first-frame soft-lock sync OCR budget violated: got %d calls, want <= 1", gotOCR)
		}
		sl1 := out1.StateEvents[0].Slots
		if sl1[0].AugmentID != 3036 || sl1[1].AugmentID != 2119 || sl1[1].Method != MayhemMethodIcon || sl1[2].AugmentID != 2077 || sl1[2].Method != MayhemMethodIcon {
			t.Fatalf("expected slot 0 verified to 3036 and slots 1/2 soft-locked via icon immediately, got %+v", sl1)
		}

		// 第 2、3 帧逐槽异步 OCR 复核升级 HardLock。
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if gotOCR := ocr.snapshotTotalCalls(); gotOCR > 2 {
			t.Fatalf("second frame should async-verify at most 1 slot, total OCR=%d", gotOCR)
		}
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		eng.mu.Lock()
		for i, wantID := range []int64{3036, 2119, 2077} {
			if eng.slots[i].lockLevel != mayhemSlotLockHard || eng.slots[i].state.AugmentID != wantID {
				st, lvl := eng.slots[i].state, eng.slots[i].lockLevel
				eng.mu.Unlock()
				t.Fatalf("slot %d expected hard-locked %d after async verify, got lvl=%v state=%+v", i, wantID, lvl, st)
			}
		}
		eng.mu.Unlock()
	})

	t.Run("RerollOn261CatalogOCRFailureNeverStucksOnOldCardAndRecovers", func(t *testing.T) {
		cat := BuildBundledMayhemCatalog()
		iconByID := map[int64][]byte{}
		for _, e := range cat {
			switch e.ID {
			case 1054, 1048, 1011, 2099, 1388:
				iconByID[e.ID] = append([]byte(nil), e.IconVec...)
			}
		}
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		// 初始 [1054, 1048, 1011]（均为 261 内置唯一图标棱彩卡），将槽 1 重随为 2099（与 1006 共享图标的棱彩碰撞卡）。
		vInit := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1054, 1048, 1011}, iconByID, nil)
		vRerollColliding := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1054, 2099, 1011}, iconByID, nil)

		// 1) OCR 持续失败直到重试耗尽 -> 绝不能停在旧卡 1048，必须退锁经 loading 最终落到 unknown。
		t0 := time.Date(2026, 12, 13, 14, 10, 0, 0, time.UTC)
		ocrFail := &r327ScriptedSlotOCR{available: true} // 空文本模拟 OCR 失败
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocrFail, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: vInit, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		// 重随到碰撞卡 2099，OCR 失败。
		eng.ProcessFrame(MayhemFrameInput{View: vRerollColliding, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		outClear := eng.ProcessFrame(MayhemFrameInput{View: vRerollColliding, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		if len(outClear.StateEvents) != 1 || outClear.StateEvents[0].Slots[1].Status != MayhemSlotStatusLoading {
			t.Fatalf("reroll with failing OCR must clear old card 1048 into loading (not spoof old card), got %+v", outClear.StateEvents)
		}
		// 继续推多帧耗尽重试上限 -> 停在 unknown，绝不退回旧卡 1048。
		for k := 0; k < 12; k++ {
			eng.ProcessFrame(MayhemFrameInput{View: vRerollColliding, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(time.Duration(200+k*300) * time.Millisecond)})
		}
		eng.mu.Lock()
		finalS1 := eng.slots[1].state
		eng.mu.Unlock()
		if finalS1.Status != MayhemSlotStatusUnknown || finalS1.AugmentID != 0 {
			t.Fatalf("exhausted OCR failure after reroll must stay unknown (never old card 1048), got %+v", finalS1)
		}

		// 2) 重随期间标题被 Tooltip 遮挡超过 1 秒（> 旧版 2 次静态上限），遮挡移开当帧立刻识出新卡 2099！
		t1 := time.Date(2026, 12, 13, 14, 20, 0, 0, time.UTC)
		ocrRec := &r327ScriptedSlotOCR{available: true}
		ocrRec.setLayoutAndTexts(lay3, map[int]string{1: "飞升仪式"})
		engCfg2 := defaultMayhemProcEngineConfig()
		engCfg2.Now = newDeterministicRecognizerClock(t1, time.Millisecond)
		eng2 := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocrRec, nil, nil, &engCfg2)
		eng2.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng2.ProcessFrame(MayhemFrameInput{View: vInit, GameRect: rect, DPIScale: 1.0, Timestamp: t1})
		vRerollBlocked := cloneMayhemPixelViewWithRectFill(vRerollColliding, lay3.Slots[1].TitleRect, color.NRGBA{R: 5, G: 8, B: 12, A: 255})
		for k := 0; k < 8; k++ {
			eng2.ProcessFrame(MayhemFrameInput{View: vRerollBlocked, GameRect: rect, DPIScale: 1.0, Timestamp: t1.Add(time.Duration(55+k*180) * time.Millisecond)})
		}
		eng2.mu.Lock()
		blockedS1 := eng2.slots[1].state
		eng2.mu.Unlock()
		if blockedS1.AugmentID == 1048 {
			t.Fatalf("rerolled slot under title occlusion must NOT remain spoofed as old card 1048, got %+v", blockedS1)
		}
		// 遮挡解除：当帧立即自动补识出 2099 并重新锁定！
		outRecover := eng2.ProcessFrame(MayhemFrameInput{View: vRerollColliding, GameRect: rect, DPIScale: 1.0, Timestamp: t1.Add(1600 * time.Millisecond)})
		eng2.mu.Lock()
		recS1 := eng2.slots[1].state
		eng2.mu.Unlock()
		if recS1.Status != MayhemSlotStatusReady || recS1.AugmentID != 2099 {
			t.Fatalf("after title occlusion clears following reroll, slot 1 must recover 2099, got state=%+v events=%+v", recS1, outRecover.StateEvents)
		}
	})
}

// TestR328T40Rework1SilverBorderNoiseAndCoolBlueSilver 验证问题 3：
// 带 JPEG/抗锯齿 RGB 抖动的中性白银、纯灰白银、冷银灰与冷蓝银（H≈234°,S≈0.09）均准确归为 silver（绝不拒判 unknown 或反向误判 prismatic），
// 同时真紫罗兰单色珠光仍准确归为 prismatic。
func TestR328T40Rework1SilverBorderNoiseAndCoolBlueSilver(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	base := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)

	buildNoisyBorder := func(r, g, b, noise int, seed int64) MayhemPixelView {
		pix := make([]byte, len(base.Pix))
		copy(pix, base.Pix)
		v := MayhemPixelView{Pix: pix, Stride: base.Stride, Bounds: base.Bounds}
		rng := rand.New(rand.NewSource(seed))
		clamp := func(x int) uint8 {
			if x < 0 {
				return 0
			}
			if x > 255 {
				return 255
			}
			return uint8(x)
		}
		paintRect := func(rc image.Rectangle) {
			rc = rc.Intersect(v.Bounds)
			for y := rc.Min.Y; y < rc.Max.Y; y++ {
				rowOff := (y - v.Bounds.Min.Y) * v.Stride
				for x := rc.Min.X; x < rc.Max.X; x++ {
					off := rowOff + (x-v.Bounds.Min.X)*4
					pix[off+0] = clamp(r + rng.Intn(2*noise+1) - noise)
					pix[off+1] = clamp(g + rng.Intn(2*noise+1) - noise)
					pix[off+2] = clamp(b + rng.Intn(2*noise+1) - noise)
					pix[off+3] = 255
				}
			}
		}
		for _, sl := range lay3.Slots {
			paintRect(sl.BorderSampleTop)
			paintRect(sl.BorderSampleL)
			paintRect(sl.BorderSampleR)
		}
		return v
	}

	cases := []struct {
		name    string
		r, g, b int
		noise   int
		want    string
	}{
		{"neutral_silver_200_202_204_noise3", 200, 202, 204, 3, MayhemRaritySilver},
		{"pure_gray_195_noise3", 195, 195, 195, 3, MayhemRaritySilver},
		{"pure_gray_195_noise6", 195, 195, 195, 6, MayhemRaritySilver},
		{"cool_silver_185_192_202_noise4", 185, 192, 202, 4, MayhemRaritySilver},
		{"cool_blue_silver_184_186_202_noise3", 184, 186, 202, 3, MayhemRaritySilver},
		{"cool_blue_silver_184_186_202_noise5", 184, 186, 202, 5, MayhemRaritySilver},
		{"warm_silver_204_200_194_noise4", 204, 200, 194, 4, MayhemRaritySilver},
		{"wrap_hue_neutral_202_197_199_noise3", 202, 197, 199, 3, MayhemRaritySilver},
		{"violet_prismatic_198_178_206_noise3", 198, 178, 206, 3, MayhemRarityPrismatic},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := buildNoisyBorder(tc.r, tc.g, tc.b, tc.noise, int64(100+idx))
			gate := EvaluateMayhemGate(view, rect, 1.0, nil, nil)
			if !gate.Present || gate.Rarity != tc.want {
				t.Fatalf("%s: got present=%v rarity=%q (want %q, medH=%.1f medS=%.3f medV=%.3f)",
					tc.name, gate.Present, gate.Rarity, tc.want, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
			}
		})
	}
}

// TestR328T40Rework1CrossRarityD11ExcludeDivergedAndBackfillTitleFP 验证问题 4：
// 1) 可见期 D11 跨稀有度换轮（Silver -> Gold）同步更新 e.activeRarity；
// 2) 可见期新一轮邻槽旧卡移位到另一槽（原槽也已偏离）时，excludeIDs 不误排除已偏离槽；
// 3) 标题遮挡下靠图标硬锁（无初始 lockedTitleFP），遮挡解除稳态后自动补录 lockedTitleFP，后续单槽重随为共享图标新卡可准确触发换卡。
func TestR328T40Rework1CrossRarityD11ExcludeDivergedAndBackfillTitleFP(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	t.Run("CrossRarityVisibleNewRoundUpdatesActiveRarityAndAllowsMovedOldCard", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 14, 30, 0, 0, time.UTC)
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "银甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "银乙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1102)},
			{ID: 1103, Name: "银丙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1103)},
			{ID: 2101, Name: "金甲", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2101)},
			{ID: 2102, Name: "金乙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2102)},
			{ID: 2103, Name: "金丙", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2103)},
			{ID: 2104, Name: "金丁", Rarity: MayhemRarityGold, IconVec: r327SynthIconVec(2104)},
		}
		r1Silver := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)
		r2Gold := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2101, 2102, 2103}, nil, nil)
		// 第 3 轮：旧槽 0 (2101) 移到了槽 1，槽 0 换成 2104，槽 2 换成 2102（3 槽均偏离）。
		r3Shifted := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{2104, 2101, 2102}, nil, nil)

		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out1 := eng.ProcessFrame(MayhemFrameInput{View: r1Silver, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if len(out1.StateEvents) != 1 || out1.StateEvents[0].Rarity != MayhemRaritySilver {
			t.Fatalf("expected silver round 1, got %+v", out1.StateEvents)
		}

		// 不经消失，可见期直接切入黄金第 2 轮。
		eng.ProcessFrame(MayhemFrameInput{View: r2Gold, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(60 * time.Millisecond)})
		out2 := eng.ProcessFrame(MayhemFrameInput{View: r2Gold, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(120 * time.Millisecond)})
		if eng.CurrentRound() != 2 || len(out2.StateEvents) != 1 || out2.StateEvents[0].Rarity != MayhemRarityGold {
			t.Fatalf("D11 cross-rarity swap must advance round to 2 and update activeRarity to gold, got round=%d events=%+v", eng.CurrentRound(), out2.StateEvents)
		}
		sl2 := out2.StateEvents[0].Slots
		if sl2[0].AugmentID != 2101 || sl2[1].AugmentID != 2102 || sl2[2].AugmentID != 2103 {
			t.Fatalf("round 2 gold slots mismatch: %+v", sl2)
		}

		// 可见期第 3 轮包含移位旧卡 2101/2102：excludeIDs 排除已偏离槽后应全部一次识出不降级 unknown。
		eng.ProcessFrame(MayhemFrameInput{View: r3Shifted, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(200 * time.Millisecond)})
		out3 := eng.ProcessFrame(MayhemFrameInput{View: r3Shifted, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(260 * time.Millisecond)})
		if eng.CurrentRound() != 3 || len(out3.StateEvents) != 1 {
			t.Fatalf("expected round 3 on shifted new round, got round=%d events=%+v", eng.CurrentRound(), out3.StateEvents)
		}
		sl3 := out3.StateEvents[0].Slots
		if sl3[0].AugmentID != 2104 || sl3[1].AugmentID != 2101 || sl3[2].AugmentID != 2102 {
			t.Fatalf("excludeIDs must not exclude diverged neighbor slots on new round, got %+v", sl3)
		}
	})

	t.Run("OccludedHardLockBackfillsTitleFPAndDetectsSharedIconReroll", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 14, 35, 0, 0, time.UTC)
		icon1102 := r327SynthIconVec(1102)
		// 1202 与 1102 同图标但缺图标模板（使 1102 初始可单图标硬锁，且重随为 1202 后图标不变、必须靠补录的 lockedTitleFP 检测变化）。
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "甲卡", Rarity: MayhemRarityGold, IconKey: "k1101", IconVec: r327SynthIconVec(1101)},
			{ID: 1102, Name: "乙卡", Rarity: MayhemRarityGold, IconKey: "k1102", IconVec: icon1102},
			{ID: 1103, Name: "丙卡", Rarity: MayhemRarityGold, IconKey: "k1103", IconVec: r327SynthIconVec(1103)},
			{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityGold, IconKey: "k1202"},
		}
		vClear := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, map[int64]int64{1102: 111})
		vOccluded := cloneMayhemPixelViewWithRectFill(vClear, lay3.Slots[1].TitleRect, color.NRGBA{R: 5, G: 8, B: 12, A: 255})
		// 重随槽 1：图标仍用 icon1102（完全同图！），仅标题纹样换成完全不同的 seed 99999。
		vRerollSameIcon := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1202, 1103}, map[int64][]byte{1202: icon1102}, map[int64]int64{1202: 99999})

		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 首帧槽 1 标题受遮挡，靠图标直接硬锁 1102（此时 lockedTitleFP.Valid == false）。
		eng.ProcessFrame(MayhemFrameInput{View: vOccluded, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.mu.Lock()
		initLvl, initFP := eng.slots[1].lockLevel, eng.slots[1].lockedTitleFP.Valid
		eng.mu.Unlock()
		if initLvl != mayhemSlotLockHard || initFP {
			t.Fatalf("expected hard lock without titleFP under occlusion, got lvl=%v fpValid=%v", initLvl, initFP)
		}

		// 遮挡移开并稳态 2 帧 -> 自动补录 lockedTitleFP。
		eng.ProcessFrame(MayhemFrameInput{View: vClear, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: vClear, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		eng.mu.Lock()
		backfilledFP := eng.slots[1].lockedTitleFP.Valid
		eng.mu.Unlock()
		if !backfilledFP {
			t.Fatal("expected lockedTitleFP backfilled once title occlusion clears in steady state")
		}

		// 槽 1 重随为同图标不同标题的新卡 1202 -> 通过补录的 lockedTitleFP 检测到标题偏离并换卡。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "新乙卡", 2: "丙卡"})
		eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(180 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(300 * time.Millisecond)})
		eng.mu.Lock()
		gotID := eng.slots[1].state.AugmentID
		eng.mu.Unlock()
		if gotID != 1202 {
			t.Fatalf("expected shared-icon reroll detected via backfilled lockedTitleFP -> 1202, got %d", gotID)
		}
	})
}

// TestR328T40Rework1TitleOcclusionToleranceAndWrappedPopup 验证问题 5：
// 1) 边缘 2px 圆角/抗锯齿跳过与行内 1–2px 单点断口不导致真水平遮挡线漏判；
// 2) 全包裹含字弹窗（上下边框在 TitleRect 之外、内部有亮字）能被单槽准确识别且绝不连坐邻槽；
// 3) 真实 s2 设置面板全 3 槽均被判遮挡，且真实血条/悬停帧继续保持零误报。
func TestR328T40Rework1TitleOcclusionToleranceAndWrappedPopup(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	base := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, nil)

	t.Run("EdgeSkipAndSinglePixelGapStillDetectedWithoutNeighborCascade", func(t *testing.T) {
		pix := make([]byte, len(base.Pix))
		copy(pix, base.Pix)
		v := MayhemPixelView{Pix: pix, Stride: base.Stride, Bounds: base.Bounds}
		tr := lay3.Slots[1].TitleRect
		lineY := tr.Min.Y + 4
		// 模拟带 2px 圆角过渡（从 tr.Min.X+2 起）且中间每 12px 存在 2px 文字笔画交叉断口的水平亮边框线（宽 50%）。
		lineEnd := tr.Min.X + tr.Dx()/2 + 6
		for x := tr.Min.X + 2; x < lineEnd; x++ {
			if (x-tr.Min.X)%12 == 0 || (x-tr.Min.X)%12 == 1 {
				continue // 2px 断口
			}
			off := (lineY-v.Bounds.Min.Y)*v.Stride + (x-v.Bounds.Min.X)*4
			pix[off+0], pix[off+1], pix[off+2], pix[off+3] = 185, 160, 105, 255
		}
		tb := DetectMayhemTooltipOcclusion(v, lay3, nil)
		if tb[0] || !tb[1] || tb[2] {
			t.Fatalf("noisy/gapped horiz occlusion line on slot 1 must block slot 1 only, got %v", tb)
		}
	})

	t.Run("WrappedTextPopupAboveTitleOrCoveringSideBorderDetectedIsolated", func(t *testing.T) {
		// 构造完全包裹槽 1 TitleRect 的含字弹窗（顶框落在 IconRect 与 TitleRect 之间、底框在 TitleRect 之下、内部有足够亮字）。
		pix := make([]byte, len(base.Pix))
		copy(pix, base.Pix)
		v := MayhemPixelView{Pix: pix, Stride: base.Stride, Bounds: base.Bounds}
		sl := lay3.Slots[1]
		popTop := sl.TitleRect.Min.Y - 6
		popBot := sl.TitleRect.Max.Y + 12
		fill := func(r image.Rectangle, c color.NRGBA) {
			r = r.Intersect(v.Bounds)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				rowOff := (y - v.Bounds.Min.Y) * v.Stride
				for x := r.Min.X; x < r.Max.X; x++ {
					off := rowOff + (x-v.Bounds.Min.X)*4
					pix[off+0], pix[off+1], pix[off+2], pix[off+3] = c.R, c.G, c.B, c.A
				}
			}
		}
		fill(image.Rect(sl.TitleRect.Min.X-2, popTop, sl.TitleRect.Max.X+2, popBot), color.NRGBA{R: 12, G: 22, B: 28, A: 255})
		// 弹窗顶边框（在 TitleRect 之外、位于上方空白暗带内）
		fill(image.Rect(sl.TitleRect.Min.X-2, popTop, sl.TitleRect.Max.X+2, popTop+2), color.NRGBA{R: 180, G: 155, B: 100, A: 255})
		// 弹窗内部亮字（使 TitleRect 亮字占比远超 0.010，无法被信号 1 捕获）
		fill(image.Rect(sl.TitleRect.Min.X+20, sl.TitleRect.Min.Y+8, sl.TitleRect.Max.X-20, sl.TitleRect.Min.Y+18), color.NRGBA{R: 225, G: 225, B: 225, A: 255})

		tb := DetectMayhemTooltipOcclusion(v, lay3, nil)
		if tb[0] || !tb[1] || tb[2] {
			t.Fatalf("wrapped text popup covering slot 1 must block slot 1 only, got %v", tb)
		}
	})

	t.Run("RealSettingsPanelS2BlocksAllThreeWhileHealthbarZeroFalsePositive", func(t *testing.T) {
		mf, frames := loadR328T40Fixtures(t)
		for _, fr := range frames {
			baseName := filepath.Base(fr.meta.File)
			if baseName == "s2-133116-gold-settings.jpg" {
				g := EvaluateMayhemGate(fr.view, mf.GameRect, 1.0, nil, nil)
				if !g.Present || len(g.TooltipBlocked) != 3 || !g.TooltipBlocked[0] || !g.TooltipBlocked[1] || !g.TooltipBlocked[2] {
					t.Fatalf("real settings panel s2 (wrapped text popup on slot 1) expected all 3 slots occluded, got present=%v tb=%v", g.Present, g.TooltipBlocked)
				}
			}
			if (fr.meta.Sequence == "s1" || fr.meta.Sequence == "v1" || fr.meta.Sequence == "v2") && fr.meta.ExpectedPresent {
				g := EvaluateMayhemGate(fr.view, mf.GameRect, 1.0, nil, nil)
				for i, b := range g.TooltipBlocked {
					if b {
						t.Fatalf("regression: non-occluded real frame %s slot %d falsely marked blocked", fr.meta.File, i)
					}
				}
			}
		}
	})
}

// TestR328T40Rework1D20MissingOrZeroGamesStatSuppressesRecommend 验证问题 7（主控决定 D20）：
// 任一槽 !hasStat 或 Games==0 时，其余卡照常显示原始胜率，但整组不出 ★推荐；补齐统计后正常亮出唯一 ★推荐。
func TestR328T40Rework1D20MissingOrZeroGamesStatSuppressesRecommend(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      145,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			1054: "物法皆修",
			1048: "珠光护手",
			1011: "你摸不到",
			1999: "零场次卡",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1054: {Tier: "A", WinRate: 0.540, PickRate: 0.08, StageRank: 10, StageTotal: 80, Games: 3000},
				1048: {Tier: "OP", WinRate: 0.585, PickRate: 0.14, StageRank: 1, StageTotal: 80, Games: 6000},
				1011: {Tier: "B", WinRate: 0.505, PickRate: 0.05, StageRank: 40, StageTotal: 80, Games: 2000},
				1999: {Tier: "S", WinRate: 0.620, PickRate: 0.01, StageRank: 5, StageTotal: 80, Games: 0},
			},
		},
		Styles: []MayhemStyle{},
	}

	// 情况 1：第 3 张卡 1888 缺失统计（!hasStat）
	resMissing := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    145,
		Patch:         "16.24",
		Round:         1,
		CardCount:     3,
		Settings:      MayhemOverlayInGameSettings{RecommendBadge: true},
		Hero:          hero,
		SortedIDs:     []int64{1048, 1054, 1888},
		AllSlotsReady: true,
	})
	if resMissing.RecommendedID != 0 || resMissing.CardsByID[1048].Recommended || resMissing.CardsByID[1054].Recommended || resMissing.CardsByID[1888].Recommended {
		t.Fatalf("D20 violation: missing stat card must suppress ★ recommend for whole group, got %+v", resMissing)
	}
	if resMissing.CardsByID[1048].WinRate == nil || math.Abs(*resMissing.CardsByID[1048].WinRate-0.585) > 1e-6 ||
		resMissing.CardsByID[1054].WinRate == nil || math.Abs(*resMissing.CardsByID[1054].WinRate-0.540) > 1e-6 {
		t.Fatalf("D20: remaining cards with stats must still display raw winRate, got %+v", resMissing.CardsByID)
	}

	// 情况 2：第 3 张卡 1999 Games==0
	resZero := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    145,
		Patch:         "16.24",
		Round:         1,
		CardCount:     3,
		Settings:      MayhemOverlayInGameSettings{RecommendBadge: true},
		Hero:          hero,
		SortedIDs:     []int64{1048, 1054, 1999},
		AllSlotsReady: true,
	})
	if resZero.RecommendedID != 0 || resZero.CardsByID[1048].Recommended || resZero.CardsByID[1054].Recommended || resZero.CardsByID[1999].Recommended {
		t.Fatalf("D20 violation: Games==0 card must suppress ★ recommend for whole group, got %+v", resZero)
	}
	if resZero.CardsByID[1048].WinRate == nil || math.Abs(*resZero.CardsByID[1048].WinRate-0.585) > 1e-6 {
		t.Fatalf("D20: cards with valid stats must keep raw winRate when sibling has Games==0, got %+v", resZero.CardsByID)
	}

	// 情况 3：全员有有效统计 -> 正常点亮唯一 ★推荐（1048）
	resFull := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    145,
		Patch:         "16.24",
		Round:         1,
		CardCount:     3,
		Settings:      MayhemOverlayInGameSettings{RecommendBadge: true},
		Hero:          hero,
		SortedIDs:     []int64{1011, 1048, 1054},
		AllSlotsReady: true,
	})
	if resFull.RecommendedID != 1048 || !resFull.CardsByID[1048].Recommended {
		t.Fatalf("expected 1048 recommended when all slots have valid stats, got %+v", resFull)
	}
}

// TestR328T40Rework1ResolveDuplicateSlotIDsZeroAlloc 验证问题 8：
// 无重复槽位的稳态帧走 4 槽内双循环零堆分配快路径（0 allocs/op）。
func TestR328T40Rework1ResolveDuplicateSlotIDsZeroAlloc(t *testing.T) {
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(nil, nil), nil, nil, nil, nil, nil)
	eng.activeCardCount = 3
	eng.slots[0].state = MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1054}
	eng.slots[1].state = MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1048}
	eng.slots[2].state = MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1011}

	var curIcons [4][mayhemIconVecLen]uint8
	var curIconOK [4]bool
	var curTitles [4][128]uint8
	var curTitleOK [4]bool
	var curTB [4]bool
	var gate MayhemGateResult
	ts := time.Date(2026, 12, 13, 14, 40, 0, 0, time.UTC)
	binCalls := 0

	allocs := testing.AllocsPerRun(100, func() {
		learned, changed := eng.resolveDuplicateSlotIDs(MayhemPixelView{}, gate, &curIcons, &curIconOK, &curTitles, &curTitleOK, &curTB, ts, &binCalls)
		if len(learned) != 0 || changed {
			t.Fatalf("unexpected duplicate resolution on distinct slots")
		}
	})
	if allocs != 0 {
		t.Fatalf("resolveDuplicateSlotIDs fast path expected 0 allocs/op, got %.2f", allocs)
	}
}

// ---------- R328 T40 返工 2 专项回归测试（覆盖复审 1 问题 1–3 及 skipIconOnce） ----------

// TestR328T40Rework2RerollSoftLockSyncOCRFailureBackoff250ms 验证返工 2 问题 1：
// 重随影子换卡进入 SoftLock 且当帧同步 OCR 复核失败后，rec.OCRCalls 与 softVerifyOCRCalled 必须正确回传到提交阶段，
// 使 tr.lastSoftVerifyAt 落为换卡时间戳并进入 250ms 退避（250ms 内多帧稳态不再重跑 OCR，满 250ms 后正常异步复核升级硬锁）。
func TestR328T40Rework2RerollSoftLockSyncOCRFailureBackoff250ms(t *testing.T) {
	cat := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(cat, nil)

	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	// 从内置 261 词典中挑选 3 张在画布渲染重采样后仍满足黄金全池无缺图风险唯一（FullPoolUnique=true）的卡作初始手牌，
	// 并取出 1390（同 IconKey 缺图 3036，FullPoolRawUnique=true, FullPoolUnique=false）。
	var initIDs []int64
	iconByID := map[int64][]byte{}
	for _, e := range cat {
		if e.ID == 1390 && len(e.IconVec) == mayhemIconVecLen {
			iconByID[e.ID] = append([]byte(nil), e.IconVec...)
			break
		}
	}
	for _, e := range cat {
		if e.ID == 1390 || e.Rarity != MayhemRarityGold || len(e.IconVec) != mayhemIconVecLen {
			continue
		}
		probe := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{e.ID, e.ID, e.ID}, map[int64][]byte{e.ID: e.IconVec}, nil)
		vec, ok := ExtractMayhemIconVector(probe, lay3.Slots[0].IconRect)
		if !ok {
			continue
		}
		res := matcher.MatchIcon(vec, MayhemRarityGold)
		if res.Unique && res.FullPoolUnique && res.Best.AugmentID == e.ID {
			initIDs = append(initIDs, e.ID)
			iconByID[e.ID] = append([]byte(nil), e.IconVec...)
			if len(initIDs) == 3 {
				break
			}
		}
	}
	if len(initIDs) != 3 || len(iconByID[1390]) != mayhemIconVecLen {
		t.Fatalf("expected 3 unique gold icons + 1390 in bundled 261 catalog, got init=%v has1390=%v", initIDs, len(iconByID[1390]) == mayhemIconVecLen)
	}

	vInit := r327BuildCardsPanelFrame(rect, MayhemRarityGold, initIDs, iconByID, nil)
	vReroll := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{initIDs[0], 1390, initIDs[2]}, iconByID, nil)

	t0 := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	ocr := &r327ScriptedSlotOCR{available: true} // 空文本模拟同步 OCR 复核失败
	ocr.setLayoutAndTexts(lay3, map[int]string{})
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(matcher, NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 首帧 3 张全池唯一黄金卡零 OCR 直接硬锁。
	outInit := eng.ProcessFrame(MayhemFrameInput{View: vInit, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(outInit.StateEvents) != 1 || ocr.snapshotTotalCalls() != 0 {
		t.Fatalf("initial unique gold cards should lock with 0 OCR, got events=%d ocr=%d", len(outInit.StateEvents), ocr.snapshotTotalCalls())
	}

	// 2. 槽 1 重随为 1390（缺图同键 3036）：偏离第 2 帧触发影子换卡为 SoftLock(1390) 并尝试 1 次同步 OCR（失败）。
	eng.ProcessFrame(MayhemFrameInput{View: vReroll, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	tSwap := t0.Add(110 * time.Millisecond)
	outSwap := eng.ProcessFrame(MayhemFrameInput{View: vReroll, GameRect: rect, DPIScale: 1.0, Timestamp: tSwap})
	if len(outSwap.StateEvents) != 1 || outSwap.StateEvents[0].Trigger != MayhemTriggerReroll || outSwap.StateEvents[0].Slots[1].AugmentID != 1390 {
		t.Fatalf("expected atomic reroll to SoftLock(1390), got %+v", outSwap.StateEvents)
	}
	if callsAfterSwap := ocr.snapshotTotalCalls(); callsAfterSwap != 1 {
		t.Fatalf("expected exactly 1 RawOnly sync soft-verify OCR call on reroll swap, got %d", callsAfterSwap)
	}
	ocr.mu.Lock()
	binCallsAfterSwap := ocr.binCalls
	ocr.mu.Unlock()
	if binCallsAfterSwap != 0 {
		t.Fatalf("sync soft-verify on reroll swap should default to RawOnly (0 binarized calls), got %d", binCallsAfterSwap)
	}
	eng.mu.Lock()
	lvlAfterSwap := eng.slots[1].lockLevel
	lastVerifyAt := eng.slots[1].lastSoftVerifyAt
	eng.mu.Unlock()
	if lvlAfterSwap != mayhemSlotLockSoft || !lastVerifyAt.Equal(tSwap) {
		t.Fatalf("after failed sync soft-verify on reroll, expected SoftLock with lastSoftVerifyAt=%v, got lvl=%v lastVerifyAt=%v",
			tSwap, lvlAfterSwap, lastVerifyAt)
	}

	// 3. 250ms 退避窗口内连续 4 帧稳态（+55/+110/+165/+220ms）：严禁再次触发 OCR。
	for _, delta := range []time.Duration{55 * time.Millisecond, 110 * time.Millisecond, 165 * time.Millisecond, 220 * time.Millisecond} {
		eng.ProcessFrame(MayhemFrameInput{View: vReroll, GameRect: rect, DPIScale: 1.0, Timestamp: tSwap.Add(delta)})
		if got := ocr.snapshotTotalCalls(); got != 1 {
			t.Fatalf("backoff violated at +%v (< 250ms): OCR re-ran early, total calls=%d (want 1)", delta, got)
		}
	}

	// 4. 满 250ms 后（+260ms）恢复 OCR 返回真实标题「翻倍时间」(3036) -> 正常触发异步复核并纠偏升级 HardLock。
	ocr.setLayoutAndTexts(lay3, map[int]string{1: "翻倍时间"})
	outVerify := eng.ProcessFrame(MayhemFrameInput{View: vReroll, GameRect: rect, DPIScale: 1.0, Timestamp: tSwap.Add(260 * time.Millisecond)})
	if got := ocr.snapshotTotalCalls(); got != 2 {
		t.Fatalf("expected async soft-verify OCR after 250ms backoff, got total calls=%d (want 2)", got)
	}
	eng.mu.Lock()
	finalLvl := eng.slots[1].lockLevel
	finalState := eng.slots[1].state
	eng.mu.Unlock()
	if finalLvl != mayhemSlotLockHard || finalState.AugmentID != 3036 || len(outVerify.StateEvents) != 1 {
		t.Fatalf("expected slot 1 upgraded to HardLock(3036) after 250ms backoff, got lvl=%v state=%+v events=%+v",
			finalLvl, finalState, outVerify.StateEvents)
	}
}

// TestR328T40Rework2SharedFrameOCRBudgetCollisionDefersSoftLock 验证返工 2 问题 2：
// 软锁复核与同帧普通碰撞槽共享全局单帧 OCR 预算；冷启动多槽碰撞时无论碰撞槽在软锁槽之前还是之后，
// 本帧只要已触发普通碰撞 OCR，软锁槽一律以 SoftLock 即时出卡并推迟到下一帧异步复核，单帧 OCR 不超预算。
func TestR328T40Rework2SharedFrameOCRBudgetCollisionDefersSoftLock(t *testing.T) {
	cat := BuildBundledMayhemCatalog()
	iconByID := map[int64][]byte{}
	for _, e := range cat {
		switch e.ID {
		case 1326, 1400, 1390, 2119, 2077:
			if len(e.IconVec) == mayhemIconVecLen {
				iconByID[e.ID] = append([]byte(nil), e.IconVec...)
			}
		}
	}
	if len(iconByID) < 4 {
		t.Fatalf("expected bundled icons for 1326/1400/1390/2119, got %d", len(iconByID))
	}

	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	// 子用例 1：碰撞槽(1326, 与 1400 同图) 在前，软锁槽(1390->3036, 2119) 在后。
	t.Run("CollisionBeforeSoftLock_DefersSoftLockToNextFrame", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 15, 10, 0, 0, time.UTC)
		frame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1326, 1390, 2119}, iconByID, nil)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "夜狩", 1: "翻倍时间", 2: "过量延伸者"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out1 := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if len(out1.StateEvents) != 1 {
			t.Fatalf("expected first-frame appear, got %+v", out1.StateEvents)
		}
		if got := ocr.snapshotTotalCalls(); got != 1 {
			t.Fatalf("first frame (1 collision + 2 soft-lock) must share budget and run exactly 1 OCR, got %d", got)
		}
		sl1 := out1.StateEvents[0].Slots
		if sl1[0].AugmentID != 1326 || sl1[0].Method != MayhemMethodOCR ||
			sl1[1].AugmentID != 1390 || sl1[1].Method != MayhemMethodIcon ||
			sl1[2].AugmentID != 2119 || sl1[2].Method != MayhemMethodIcon {
			t.Fatalf("expected slot 0 OCR=1326 and slots 1/2 deferred SoftLock(Icon), got %+v", sl1)
		}

		// 第 2 帧异步复核槽 1（1390->3036），单帧增量 1 次 OCR。
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if got := ocr.snapshotTotalCalls(); got != 2 {
			t.Fatalf("frame 2 must verify at most 1 deferred soft-lock slot, total OCR=%d (want 2)", got)
		}
		// 第 3 帧异步复核槽 2（2119），全员硬锁。
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		if got := ocr.snapshotTotalCalls(); got != 3 {
			t.Fatalf("frame 3 expected total OCR=3, got %d", got)
		}
		eng.mu.Lock()
		for i, wantID := range []int64{1326, 3036, 2119} {
			if eng.slots[i].lockLevel != mayhemSlotLockHard || eng.slots[i].state.AugmentID != wantID {
				st, lvl := eng.slots[i].state, eng.slots[i].lockLevel
				eng.mu.Unlock()
				t.Fatalf("slot %d expected HardLock(%d), got lvl=%v state=%+v", i, wantID, lvl, st)
			}
		}
		eng.mu.Unlock()
	})

	// 子用例 2：软锁槽(1390) 排在碰撞槽(1326) 前面，两阶段预算仍必须让碰撞槽优先消耗预算、推迟软锁槽到下一帧。
	t.Run("SoftLockBeforeCollision_StillDefersSoftLockToNextFrame", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 15, 15, 0, 0, time.UTC)
		frame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1390, 1326, 2119}, iconByID, nil)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "翻倍时间", 1: "夜狩", 2: "过量延伸者"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		out1 := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if len(out1.StateEvents) != 1 {
			t.Fatalf("expected first-frame appear, got %+v", out1.StateEvents)
		}
		if got := ocr.snapshotTotalCalls(); got != 1 {
			t.Fatalf("first frame (soft-lock slot 0 + collision slot 1) must still cap OCR at 1, got %d", got)
		}
		sl1 := out1.StateEvents[0].Slots
		if sl1[0].AugmentID != 1390 || sl1[0].Method != MayhemMethodIcon || sl1[1].AugmentID != 1326 || sl1[1].Method != MayhemMethodOCR {
			t.Fatalf("expected slot 0 deferred SoftLock(1390) and slot 1 OCR=1326, got %+v", sl1)
		}

		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		eng.mu.Lock()
		for i, wantID := range []int64{3036, 1326, 2119} {
			if eng.slots[i].lockLevel != mayhemSlotLockHard || eng.slots[i].state.AugmentID != wantID {
				st, lvl := eng.slots[i].state, eng.slots[i].lockLevel
				eng.mu.Unlock()
				t.Fatalf("slot %d expected HardLock(%d), got lvl=%v state=%+v", i, wantID, lvl, st)
			}
		}
		eng.mu.Unlock()
	})

	// 子用例 3：2 张普通碰撞槽(1326, 1400) + 1 张软锁槽(1390) -> 首帧仅跑 2 次碰撞 OCR，软锁槽推迟到第 2 帧。
	t.Run("TwoCollisionsPlusSoftLock_NeverAddsSyncSoftVerifyOCR", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 15, 20, 0, 0, time.UTC)
		frame := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1326, 1390, 1400}, iconByID, nil)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "夜狩", 1: "超凡邪恶", 2: "最终都市列车"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 仅 1 张唯一图标 (1390) 不满足强信号 >=2 槽，需按常规 2 帧确认进入 enterActive。
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outAppear := eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		if len(outAppear.StateEvents) != 1 || outAppear.StateEvents[0].Trigger != MayhemTriggerAppear {
			t.Fatalf("expected appear on 2nd confirm frame, got %+v", outAppear.StateEvents)
		}
		if got := ocr.snapshotTotalCalls(); got != 2 {
			t.Fatalf("2 collision slots + 1 soft-lock slot must run 2 enterActive OCR (not 3), got %d", got)
		}
		eng.ProcessFrame(MayhemFrameInput{View: frame, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		if got := ocr.snapshotTotalCalls(); got != 3 {
			t.Fatalf("deferred soft-lock slot must verify on next frame (total OCR=3), got %d", got)
		}
		eng.mu.Lock()
		lvl1 := eng.slots[1].lockLevel
		id1 := eng.slots[1].state.AugmentID
		eng.mu.Unlock()
		if lvl1 != mayhemSlotLockHard || id1 != 1390 {
			t.Fatalf("slot 1 expected HardLock(1390) on frame 2, got lvl=%v id=%d", lvl1, id1)
		}
	})

	// 子用例 4：stepActive 帧内共享预算——槽 0 发生重随碰撞触发 1 次 OCR 时，同帧槽 1 待复核软锁必须推迟到下一帧。
	t.Run("StepActiveCollisionRerollDefersSiblingSoftVerifyToNextFrame", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 15, 25, 0, 0, time.UTC)
		// 首帧：[1326(碰撞), 1390(软锁推迟), 2119(软锁推迟)] -> 首帧 OCR=1，槽 1/2 均为 SoftLock。
		fInit := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1326, 1390, 2119}, iconByID, nil)
		// 接着槽 0 重随成 1400（仍与 1326 碰撞但标题不同，需在 stepActive 走 1 次 OCR）；先在偏离第 1 帧把槽 1/2 保持遮挡，
		// 到偏离第 2 帧同时解除槽 1/2 遮挡 -> 本帧槽 0 触发 1 次碰撞 OCR 后，槽 1/2 软锁异步复核必须推迟到下一帧！
		fReroll := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1400, 1390, 2119}, iconByID, map[int64]int64{1400: 77777})
		fRerollBlocked12 := cloneMayhemPixelViewWithRectFill(
			cloneMayhemPixelViewWithRectFill(fReroll, lay3.Slots[1].TitleRect, color.NRGBA{R: 5, G: 8, B: 12, A: 255}),
			lay3.Slots[2].TitleRect, color.NRGBA{R: 5, G: 8, B: 12, A: 255},
		)

		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "夜狩", 1: "超凡邪恶", 2: "过量延伸者"})
		engCfg := defaultMayhemProcEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: fInit, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		if got := ocr.snapshotTotalCalls(); got != 1 {
			t.Fatalf("init frame expected 1 OCR, got %d", got)
		}
		// 仅标题变化首帧 titleMAD>StableTitleMAD 不计偏离，随后连续 2 帧稳态偏离触发换卡：
		// 前 2 帧把槽 1/2 暂遮挡保留 SoftLock，到第 3 帧（偏离 streak=2 换卡当帧）解除遮挡 -> 本帧槽 0 触发 1 次 OCR 后，槽 1/2 必须推迟到下一帧！
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "最终都市列车", 1: "超凡邪恶", 2: "过量延伸者"})
		eng.ProcessFrame(MayhemFrameInput{View: fRerollBlocked12, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: fRerollBlocked12, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
		beforeSwap := ocr.snapshotTotalCalls()
		// 偏离 streak=2 换卡帧（槽 1/2 遮挡解除，但槽 0 本帧已触发 1 次标题 OCR 换卡 1326->1400）：本帧总增量严格 <= 1！
		eng.ProcessFrame(MayhemFrameInput{View: fReroll, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(165 * time.Millisecond)})
		afterSwap := ocr.snapshotTotalCalls()
		if afterSwap-beforeSwap > 1 {
			t.Fatalf("stepActive must share frame OCR budget between reroll collision and sibling soft-verify: delta=%d (want <= 1)", afterSwap-beforeSwap)
		}
		eng.mu.Lock()
		id0 := eng.slots[0].state.AugmentID
		lvl1 := eng.slots[1].lockLevel
		eng.mu.Unlock()
		if id0 != 1400 || lvl1 != mayhemSlotLockSoft {
			t.Fatalf("expected slot 0 swapped to 1400 and slot 1 soft-verify deferred, got id0=%d lvl1=%v", id0, lvl1)
		}
		// 下一帧：槽 1 立即补做异步复核升级 HardLock。
		eng.ProcessFrame(MayhemFrameInput{View: fReroll, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(220 * time.Millisecond)})
		eng.mu.Lock()
		lvl1Next := eng.slots[1].lockLevel
		eng.mu.Unlock()
		if lvl1Next != mayhemSlotLockHard {
			t.Fatalf("deferred soft-lock slot 1 must upgrade to HardLock on next frame, got %v", lvl1Next)
		}
	})
}

// TestR328T40Rework2DiverseSilverAndRealFramesZeroRegression 验证返工 2 问题 3：
//  1. 仓库全部 17 张真实棱彩帧 + 全部 11 张真实黄金帧（含 5 张遮挡帧）零退化；
//  2. 多样化合成白银样本（偏暗高噪纯灰 165±8 / 195±10、冷蓝银 H=246°±3、金属亮度梯度、局部镜面反光、冷暖环境色偏）
//     在多随机种子下稳定判为 silver，同时真紫罗兰单色珠光、低饱和彩虹棱彩与标准黄金绝不误判。
//
// 注：本仓库没有真实白银边框帧，合成样本用于防边界退化，最终阈值仍需真机白银帧校准。
func TestR328T40Rework2DiverseSilverAndRealFramesZeroRegression(t *testing.T) {
	t.Run("All17PrismaticAndAll11GoldRealFramesZeroRegression", func(t *testing.T) {
		mf, frames := loadR328T40Fixtures(t)
		prismaticCount := 0
		goldCount := 0
		for _, fr := range frames {
			if !fr.meta.ExpectedPresent {
				continue
			}
			g := EvaluateMayhemGate(fr.view, mf.GameRect, 1.0, nil, nil)
			if !g.Present {
				t.Fatalf("%s expected Present=true, got false", fr.meta.File)
			}
			switch fr.meta.ExpectedRarity {
			case MayhemRarityPrismatic:
				prismaticCount++
				if g.Rarity != MayhemRarityPrismatic {
					t.Fatalf("real prismatic frame %s (occluded=%v) regressed to %q (medH=%.1f medS=%.3f medV=%.3f)",
						fr.meta.File, fr.meta.Occluded, g.Rarity, g.BorderMedH, g.BorderMedS, g.BorderMedV)
				}
			case MayhemRarityGold:
				goldCount++
				if g.Rarity != MayhemRarityGold {
					t.Fatalf("real gold frame %s (occluded=%v) regressed to %q (medH=%.1f medS=%.3f medV=%.3f)",
						fr.meta.File, fr.meta.Occluded, g.Rarity, g.BorderMedH, g.BorderMedS, g.BorderMedV)
				}
			}
		}
		if prismaticCount != 17 || goldCount != 11 {
			t.Fatalf("expected exact real frame coverage 17 prismatic + 11 gold, got prismatic=%d gold=%d", prismaticCount, goldCount)
		}
	})

	t.Run("DiverseSilverBordersAndCoolBlue246NoOverfit", func(t *testing.T) {
		rect := MayhemRecognizerRect{W: 1920, H: 1080}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		base := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, nil, nil)

		clampU8 := func(v int) uint8 {
			if v < 0 {
				return 0
			}
			if v > 255 {
				return 255
			}
			return uint8(v)
		}

		// paintBorder 按边框区域位置 (side: 0=Top, 1=Left, 2=Right) 与归一化坐标 (u, v ∈ [0,1]) 生成多样化真实感合成边框。
		paintBorder := func(seed int64, pixelFn func(rng *rand.Rand, side int, u, v float64) (int, int, int)) MayhemPixelView {
			pix := make([]byte, len(base.Pix))
			copy(pix, base.Pix)
			view := MayhemPixelView{Pix: pix, Stride: base.Stride, Bounds: base.Bounds}
			rng := rand.New(rand.NewSource(seed))
			fill := func(rc image.Rectangle, side int) {
				rc = rc.Intersect(view.Bounds)
				dx := mayhemMaxInt(1, rc.Dx()-1)
				dy := mayhemMaxInt(1, rc.Dy()-1)
				for y := rc.Min.Y; y < rc.Max.Y; y++ {
					rowOff := (y - view.Bounds.Min.Y) * view.Stride
					vf := float64(y-rc.Min.Y) / float64(dy)
					for x := rc.Min.X; x < rc.Max.X; x++ {
						uf := float64(x-rc.Min.X) / float64(dx)
						r, g, b := pixelFn(rng, side, uf, vf)
						off := rowOff + (x-view.Bounds.Min.X)*4
						pix[off+0] = clampU8(r)
						pix[off+1] = clampU8(g)
						pix[off+2] = clampU8(b)
						pix[off+3] = 255
					}
				}
			}
			for _, sl := range lay3.Slots {
				fill(sl.BorderSampleTop, 0)
				fill(sl.BorderSampleL, 1)
				fill(sl.BorderSampleR, 2)
			}
			return view
		}

		jitter := func(rng *rand.Rand, n int) int {
			if n <= 0 {
				return 0
			}
			return rng.Intn(2*n+1) - n
		}

		cases := []struct {
			name    string
			want    string
			pixelFn func(rng *rand.Rand, side int, u, v float64) (int, int, int)
		}{
			{
				name: "dark_gray_165_noise8",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, _ int, _, _ float64) (int, int, int) {
					return 165 + jitter(rng, 8), 165 + jitter(rng, 8), 165 + jitter(rng, 8)
				},
			},
			{
				name: "pure_gray_195_noise10",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, _ int, _, _ float64) (int, int, int) {
					return 195 + jitter(rng, 10), 195 + jitter(rng, 10), 195 + jitter(rng, 10)
				},
			},
			{
				name: "cool_blue_silver_h246_182_180_200_noise3",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, _ int, _, _ float64) (int, int, int) {
					return 182 + jitter(rng, 3), 180 + jitter(rng, 3), 200 + jitter(rng, 3)
				},
			},
			{
				name: "cool_blue_silver_h246_darker_166_164_186_noise4",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, _ int, _, _ float64) (int, int, int) {
					return 166 + jitter(rng, 4), 164 + jitter(rng, 4), 186 + jitter(rng, 4)
				},
			},
			{
				// 金属亮度梯度白银：顶框高光亮银 -> 侧框由上至下渐暗，叠加轻微冷色金属感与空间压缩噪点。
				name: "metallic_luma_gradient_silver",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, side int, u, v float64) (int, int, int) {
					var baseL float64
					if side == 0 {
						baseL = 218.0 + 18.0*(1.0-math.Abs(2.0*u-1.0))
					} else {
						baseL = 220.0 - 80.0*v
					}
					return int(baseL) - 4 + jitter(rng, 6), int(baseL) - 1 + jitter(rng, 6), int(baseL) + 6 + jitter(rng, 6)
				},
			},
			{
				// 局部反光白银：主体暗银 + 局部高光反光带 + 极窄纯白镜面高光点。
				name: "localized_specular_reflection_silver",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, side int, u, v float64) (int, int, int) {
					if side == 0 && u >= 0.38 && u <= 0.62 {
						return 248 + jitter(rng, 4), 250 + jitter(rng, 4), 254 + jitter(rng, 3)
					}
					if side != 0 && v >= 0.25 && v <= 0.45 {
						return 226 + jitter(rng, 6), 230 + jitter(rng, 6), 236 + jitter(rng, 6)
					}
					return 154 + jitter(rng, 7), 157 + jitter(rng, 7), 165 + jitter(rng, 7)
				},
			},
			{
				// 环境色偏白银：左框带微暖色偏、右框与顶框带微冷色偏，模拟嚎哭深渊/召唤师峡谷不同侧环境光反射。
				name: "warm_cool_environmental_color_cast_silver",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, side int, _, _ float64) (int, int, int) {
					if side == 1 {
						return 203 + jitter(rng, 4), 197 + jitter(rng, 4), 190 + jitter(rng, 4)
					}
					return 187 + jitter(rng, 4), 194 + jitter(rng, 4), 203 + jitter(rng, 4)
				},
			},
			{
				// 冷蓝银金属梯度（H≈246° 沿边框由暗到亮变化）。
				name: "cool_blue_h246_metallic_gradient",
				want: MayhemRaritySilver,
				pixelFn: func(rng *rand.Rand, side int, u, v float64) (int, int, int) {
					t := v
					if side == 0 {
						t = u
					}
					r := int(144.0+68.0*t) + jitter(rng, 3)
					g := int(142.0+68.0*t) + jitter(rng, 3)
					b := int(160.0+74.0*t) + jitter(rng, 3)
					return r, g, b
				},
			},
			{
				// 负例 1：真紫罗兰单色珠光仍必须判 prismatic（不可因冷蓝银放宽而误降为 silver）。
				name: "negative_violet_prismatic_205_188_212_noise3",
				want: MayhemRarityPrismatic,
				pixelFn: func(rng *rand.Rand, _ int, _, _ float64) (int, int, int) {
					return 205 + jitter(rng, 3), 188 + jitter(rng, 3), 212 + jitter(rng, 3)
				},
			},
			{
				// 负例 2：低饱和多色彩虹珠光边框仍必须判 prismatic。
				name: "negative_low_sat_rainbow_prismatic",
				want: MayhemRarityPrismatic,
				pixelFn: func(rng *rand.Rand, side int, u, _ float64) (int, int, int) {
					switch side {
					case 0:
						if u < 0.5 {
							return 212 + jitter(rng, 3), 192 + jitter(rng, 3), 220 + jitter(rng, 3)
						}
						return 192 + jitter(rng, 3), 218 + jitter(rng, 3), 215 + jitter(rng, 3)
					case 1:
						return 222 + jitter(rng, 3), 212 + jitter(rng, 3), 192 + jitter(rng, 3)
					default:
						return 204 + jitter(rng, 3), 192 + jitter(rng, 3), 222 + jitter(rng, 3)
					}
				},
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 每个场景跨 5 组独立随机种子验证，杜绝单一种子偶发通过。
				for s := 0; s < 5; s++ {
					view := paintBorder(int64(5000+idx*31+s), tc.pixelFn)
					g := EvaluateMayhemGate(view, rect, 1.0, nil, nil)
					if !g.Present || g.Rarity != tc.want {
						t.Fatalf("%s seed=%d: got present=%v rarity=%q (want %q, medH=%.1f medS=%.3f medV=%.3f)",
							tc.name, s, g.Present, g.Rarity, tc.want, g.BorderMedH, g.BorderMedS, g.BorderMedV)
					}
				}
			})
		}
	})
}

// TestR328T40Rework2SkipIconOncePreventsOldCardFlashAfterTitleOnlyRerollOCRFail 验证返工 2 建议项 4：
// 同图标仅标题偏离单槽重随（离线缺图新卡与旧卡共享图标）时若 OCR 暂时失败退锁，
// skipIconOnce 必须保证后续未锁稳态路径与 250ms unknown 重试跳过第 1 层图标匹配，绝不短暂回锁旧卡，
// 待 OCR 恢复后准确识别新卡并清零 skipIconOnce。
func TestR328T40Rework2SkipIconOncePreventsOldCardFlashAfterTitleOnlyRerollOCRFail(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC)

	icon1102 := r327SynthIconVec(1102)
	// 1202 缺图且在画面上与 1102 完全同图标，不同 IconKey 使 1102 初始可全池唯一直接硬锁。
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRarityGold, IconKey: "k1101", IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRarityGold, IconKey: "k1102", IconVec: icon1102},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRarityGold, IconKey: "k1103", IconVec: r327SynthIconVec(1103)},
		{ID: 1202, Name: "新乙卡", Rarity: MayhemRarityGold, IconKey: "k1202"},
	}
	vInit := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103}, nil, map[int64]int64{1102: 111})
	// 重随槽 1：完全沿用 icon1102，仅标题纹样换成完全不同的 seed 88888。
	vRerollSameIcon := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1202, 1103}, map[int64][]byte{1202: icon1102}, map[int64]int64{1202: 88888})

	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{}) // OCR 持续失败
	engCfg := defaultMayhemProcEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	// 1. 首帧硬锁 [1101, 1102, 1103] 且记录 lockedTitleFP。
	outInit := eng.ProcessFrame(MayhemFrameInput{View: vInit, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(outInit.StateEvents) != 1 || outInit.StateEvents[0].Slots[1].AugmentID != 1102 {
		t.Fatalf("expected initial lock 1102, got %+v", outInit.StateEvents)
	}

	// 2. 槽 1 重随为同图标不同标题的新卡 1202，OCR 失败 -> 过渡 1 帧后连续 2 帧稳态标题偏离退锁为 loading 并置 skipIconOnce=true。
	eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(55 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(110 * time.Millisecond)})
	outClear := eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(165 * time.Millisecond)})
	if len(outClear.StateEvents) != 1 || outClear.StateEvents[0].Slots[1].Status != MayhemSlotStatusLoading {
		t.Fatalf("expected slot 1 cleared to loading on title-only reroll OCR failure, got %+v", outClear.StateEvents)
	}

	// 3. 连续多帧稳态及 250ms unknown 重试期间（OCR 仍失败）：槽 1 绝不可经第 1 层图标短暂回锁旧卡 1102！
	for step, offset := range []time.Duration{
		220 * time.Millisecond,
		275 * time.Millisecond,
		330 * time.Millisecond,
		600 * time.Millisecond,
	} {
		out := eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(offset)})
		eng.mu.Lock()
		st1 := eng.slots[1].state
		eng.mu.Unlock()
		if st1.AugmentID == 1102 {
			t.Fatalf("step %d (+%v): skipIconOnce failed — slot 1 flashed back to old card 1102: state=%+v events=%+v",
				step, offset, st1, out.StateEvents)
		}
		for _, ev := range out.StateEvents {
			if ev.Slots[1].AugmentID == 1102 {
				t.Fatalf("step %d (+%v): state event flashed old card 1102: %+v", step, offset, ev.Slots)
			}
		}
	}
	eng.mu.Lock()
	midState := eng.slots[1].state
	midSkip := eng.slots[1].skipIconOnce
	eng.mu.Unlock()
	if midState.Status != MayhemSlotStatusUnknown || !midSkip {
		t.Fatalf("expected slot 1 staying unknown with skipIconOnce=true while OCR fails, got state=%+v skip=%v", midState, midSkip)
	}

	// 4. OCR 恢复返回「新乙卡」（原图与二值化通道同步恢复）-> 下一次 250ms 重试直接识别为 1202 并硬锁，同时清零 skipIconOnce。
	ocr.setLayoutAndTexts(lay3, map[int]string{1: "新乙卡"})
	ocr.mu.Lock()
	ocr.binTexts = map[int]string{1: "新乙卡"}
	ocr.mu.Unlock()
	eng.ProcessFrame(MayhemFrameInput{View: vRerollSameIcon, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(900 * time.Millisecond)})
	eng.mu.Lock()
	finalState := eng.slots[1].state
	finalLvl := eng.slots[1].lockLevel
	finalSkip := eng.slots[1].skipIconOnce
	eng.mu.Unlock()
	if finalState.Status != MayhemSlotStatusReady || finalState.AugmentID != 1202 || finalLvl != mayhemSlotLockHard || finalSkip {
		t.Fatalf("expected slot 1 recovered to HardLock(1202) with skipIconOnce=false, got state=%+v lvl=%v skip=%v",
			finalState, finalLvl, finalSkip)
	}
}
