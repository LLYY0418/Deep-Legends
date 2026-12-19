package main

import (
	"image"
	"image/color"
	"testing"
	"time"
)

// T04 回归测试：
// 1. 图标错认（如 icon=1373 conf≈0.895）与清晰 OCR 标题（物法皆修）冲突时以 OCR 名称为准，且 54/1054 双胞胎统一归一到 1054；
// 2. 缺失模板/徽标遮挡导致中等分图标命中时，无 OCR 降级置信度且不硬锁，有 OCR 自动复核纠偏；
// 3. 引擎侧与 Hub 侧任意槽位持续 loading 超过 1.5s 必须落地（高置信出结果，否则落 unknown），并在诊断事件中记录每槽 status 与 reason。

// paintIconVecToRect 将 16x16 灰度特征向量绘制到指定图标矩形（可选叠加左上角黄色徽标遮挡以模拟真机 conf≈0.895）。
func paintIconVecToRect(img *image.NRGBA, rect image.Rectangle, vec []byte, yellowBadgeFrac float64) {
	if len(vec) != mayhemIconVecLen {
		return
	}
	w := rect.Dx()
	h := rect.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	for y := 0; y < h; y++ {
		gy := y * mayhemIconVecSide / h
		if gy >= mayhemIconVecSide {
			gy = mayhemIconVecSide - 1
		}
		for x := 0; x < w; x++ {
			gx := x * mayhemIconVecSide / w
			if gx >= mayhemIconVecSide {
				gx = mayhemIconVecSide - 1
			}
			v := vec[gy*mayhemIconVecSide+gx]
			img.SetNRGBA(rect.Min.X+x, rect.Min.Y+y, color.NRGBA{R: v, G: v, B: v, A: 255})
		}
	}
	if yellowBadgeFrac > 0 {
		bw := int(float64(w) * yellowBadgeFrac)
		bh := int(float64(h) * yellowBadgeFrac)
		for y := 0; y < bh; y++ {
			for x := 0; x < bw; x++ {
				img.SetNRGBA(rect.Min.X+x, rect.Min.Y+y, color.NRGBA{R: 245, G: 210, B: 45, A: 255})
			}
		}
	}
}

func TestT04IconOCRConflictPrefersOCRAndCanonicalizesTwin(t *testing.T) {
	// 1. 验证 54/1054 双胞胎归一到有统计的海斗主 ID 1054。
	if got := CanonicalizeMayhemAugmentID(54); got != 1054 {
		t.Fatalf("CanonicalizeMayhemAugmentID(54) = %d, want 1054", got)
	}
	if got := CanonicalizeMayhemAugmentID(1054); got != 1054 {
		t.Fatalf("CanonicalizeMayhemAugmentID(1054) = %d, want 1054", got)
	}

	catalog := BuildBundledMayhemCatalog()
	var vec1373, vec1054 []byte
	for _, e := range catalog {
		if e.ID == 1373 {
			vec1373 = e.IconVec
		}
		if e.ID == 1054 {
			vec1054 = e.IconVec
		}
	}
	if len(vec1373) != mayhemIconVecLen {
		t.Fatalf("expected bundled catalog to contain icon vector for 1373 (缩小引擎), got len=%d", len(vec1373))
	}
	if len(vec1054) != mayhemIconVecLen {
		t.Fatalf("expected bundled catalog to contain icon vector for 1054 (物法皆修), got len=%d", len(vec1054))
	}

	// 显式注入双胞胎低 ID 54（同名为「物法皆修」），验证词典层归一与不互相抵消。
	catalogWithTwin := append(cloneMayhemCatalogEntries(catalog), MayhemCatalogEntry{
		ID:      54,
		Name:    "物法皆修",
		Rarity:  MayhemRarityPrismatic,
		IconKey: "masterofduality",
		IconVec: append([]byte(nil), vec1054...),
	})
	matcher := NewMayhemCatalogMatcher(catalogWithTwin, nil)
	if got := matcher.CanonicalizeAugmentID(54); got != 1054 {
		t.Fatalf("matcher.CanonicalizeAugmentID(54) = %d, want 1054", got)
	}
	ocrCand, _, ocrSim := matcher.MatchOCRText("物法皆修", MayhemRarityPrismatic, nil)
	if ocrCand.AugmentID != 1054 || ocrSim < 0.99 {
		t.Fatalf("MatchOCRText(物法皆修) got id=%d sim=%.3f, want id=1054 sim>=0.99", ocrCand.AugmentID, ocrSim)
	}

	// 2. 构造输入画面：slot0 图标在左上角黄色徽标遮挡下匹配到 1373 且得分处于 ~0.86..0.915（模拟真机 icon=1373 conf=0.895）。
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay, ok := ComputeMayhemLayout(rect, 3, 1.0, nil)
	if !ok {
		t.Fatal("ComputeMayhemLayout failed")
	}
	img := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	// 寻找使 1373 图标得分落在 [0.85, 0.918] 的徽标占比。
	var chosenView MayhemPixelView
	var iconRes MayhemIconMatchResult
	var lastRes MayhemIconMatchResult
	for _, frac := range []float64{0.08, 0.12, 0.16, 0.20, 0.24, 0.28, 0.32, 0.36} {
		paintIconVecToRect(img, lay.Slots[0].IconRect, vec1373, frac)
		view := NewMayhemPixelViewFromImage(img, image.Point{})
		vec, vok := ExtractMayhemIconVector(view, lay.Slots[0].IconRect)
		if !vok {
			continue
		}
		res := matcher.MatchIcon(vec, MayhemRarityGold)
		lastRes = res
		if res.Unique && res.Best.AugmentID == 1373 && res.Best.Score >= 0.85 && res.Best.Score < 0.92 {
			chosenView = view
			iconRes = res
			break
		}
	}
	if !iconRes.Unique || iconRes.Best.AugmentID != 1373 {
		t.Fatalf("failed to construct icon=1373 conf~0.895 input, lastRes=%+v", lastRes)
	}
	t.Logf("constructed conflict input: icon=%d score=%.3f margin=%.3f", iconRes.Best.AugmentID, iconRes.Best.Score, iconRes.Margin)

	// 2a. 有清晰 OCR 标题「物法皆修」时：冲突以 OCR 为准，最终必须落为 1054。
	ocr := &fakeMayhemOCR{
		available: true,
		fn: func(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
			return MayhemOCRResult{Text: "物法皆修", Confidence: 0.95}, nil
		},
	}
	rec := matcher.RecognizeSlot(chosenView, lay.Slots[0], MayhemRarityGold, false, nil, ocr)
	if rec.Status != MayhemSlotStatusReady || rec.AugmentID != 1054 || rec.Method != MayhemMethodOCR {
		t.Fatalf("expected OCR override 1373->1054, got %+v", rec)
	}
	if rec.Reason != "ocr_override_icon" {
		t.Fatalf("expected reason=ocr_override_icon, got %q", rec.Reason)
	}
	if ocr.calls == 0 {
		t.Fatal("expected OCR verification to be called for medium-confidence icon match")
	}

	// 2b. 无 OCR 时：降低置信度且不允许全池硬锁，留待后续帧复核。
	noOCR := &fakeMayhemOCR{available: false}
	recNoOCR := matcher.RecognizeSlot(chosenView, lay.Slots[0], MayhemRarityGold, false, nil, noOCR)
	if recNoOCR.Status != MayhemSlotStatusReady || recNoOCR.AugmentID != 1373 {
		t.Fatalf("expected no-OCR fallback to retain candidate 1373, got %+v", recNoOCR)
	}
	if recNoOCR.IconFullPoolUnique {
		t.Fatalf("expected medium-confidence unverified icon not to hard-lock, got %+v", recNoOCR)
	}
	if recNoOCR.Confidence > 0.78 {
		t.Fatalf("expected lowered confidence <= 0.78 when unverified, got %.3f", recNoOCR.Confidence)
	}
	if recNoOCR.Reason != "icon_unverified_low_score" {
		t.Fatalf("expected reason=icon_unverified_low_score, got %q", recNoOCR.Reason)
	}

	// 3. Hub 守卫层收到双胞胎低 ID 54 时同样归一为 1054。
	aTwin := r175App(t)
	hub := aTwin.mayhemOverlayHub()
	defer clearMayhemInGameGuardTracker(hub)
	guarded := hub.guardInGameUpdateSlots(MayhemInGameStateUpdate{
		ChampionID: 136,
		GameIDHash: "t04-twin",
		State: MayhemRecognizerStateEvent{
			Visible:   true,
			Trigger:   MayhemTriggerAppear,
			Round:     1,
			CardCount: 3,
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 54, Method: MayhemMethodOCR, Confidence: 0.95},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1002, Method: MayhemMethodIcon, Confidence: 0.96},
				{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1004, Method: MayhemMethodIcon, Confidence: 0.96},
			},
		},
	})
	if guarded.State.Slots[0].AugmentID != 1054 {
		t.Fatalf("hub guard failed to canonicalize twin 54->1054, got %+v", guarded.State.Slots[0])
	}
}

func TestT04EngineLoadingTimeoutSettlesAndEmitsDiagReason(t *testing.T) {
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay, ok := ComputeMayhemLayout(rect, 3, 1.0, nil)
	if !ok {
		t.Fatal("ComputeMayhemLayout failed")
	}

	baseTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	// 构造两帧交替变化的面板：slot0 图标区每帧剧烈闪烁（iconMAD >> StableIconMAD），slot1/slot2 保持稳态。
	makeFrame := func(toggle bool) MayhemPixelView {
		baseView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
		img := image.NewNRGBA(baseView.Bounds)
		copy(img.Pix, baseView.Pix)
		ir := lay.Slots[0].IconRect
		c := color.NRGBA{R: 245, G: 235, B: 180, A: 255}
		if toggle {
			c = color.NRGBA{R: 30, G: 35, B: 45, A: 255}
		}
		for y := ir.Min.Y + 4; y < ir.Max.Y-4; y++ {
			for x := ir.Min.X + 4; x < ir.Max.X-4; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
		return NewMayhemPixelViewFromImage(img, image.Point{})
	}
	frameA := makeFrame(false)
	frameB := makeFrame(true)

	// 子用例 1：slot0 持续抖动且无有效 OCR 结果 -> 1.5s 超时后必须落地为 unknown（绝不无限 loading）。
	t.Run("timeout_settles_to_unknown", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.LoadingMaxDuration = 1500 * time.Millisecond
		engCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
		eng := NewMayhemRecognizerEngine(matcher, nil, &fakeMayhemOCR{available: false}, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "t04-loading-unknown",
			ChampionID: 136,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 12.0, Level: 3, GameMode: "KIWI"})

		var settledState *MayhemRecognizerStateEvent
		var observedDiag *MayhemRecognizerDiagEvent
		for step := 0; step < 30; step++ {
			ts := baseTime.Add(time.Duration(step*100) * time.Millisecond)
			view := frameA
			if step%2 == 1 {
				view = frameB
			}
			out := eng.ProcessFrame(MayhemFrameInput{
				View:      view,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: ts,
				CaptureMs: 1.0,
			})
			for i := range out.StateEvents {
				ev := out.StateEvents[i]
				if ev.Visible && len(ev.Slots) == 3 && ev.Slots[0].Status != MayhemSlotStatusLoading {
					cp := ev
					settledState = &cp
				}
			}
			for i := range out.DiagEvents {
				if out.DiagEvents[i].Event == "mayhem_augment_round_observed" {
					cp := out.DiagEvents[i]
					observedDiag = &cp
				}
			}
		}

		if settledState == nil {
			t.Fatal("expected slot0 to settle out of loading after 1500ms timeout")
		}
		if settledState.Slots[0].Status != MayhemSlotStatusUnknown {
			t.Fatalf("expected slot0 timeout status=unknown, got %+v", settledState.Slots[0])
		}
		if observedDiag == nil {
			t.Fatal("expected mayhem_augment_round_observed diag event after timeout settle")
		}
		slotsRaw, ok := observedDiag.Payload["slots"].([]MayhemRecognizerDiagSlot)
		if !ok || len(slotsRaw) != 3 {
			t.Fatalf("expected 3 diag slots in mayhem_augment_round_observed, got %#v", observedDiag.Payload["slots"])
		}
		if slotsRaw[0].Status != MayhemSlotStatusUnknown || slotsRaw[0].Reason != "loading_timeout_unknown" {
			t.Fatalf("expected slot0 diag status=unknown reason=loading_timeout_unknown, got %+v", slotsRaw[0])
		}
	})

	// 子用例 2：slot0 持续抖动但超时触发识别时 OCR 清晰返回「物法皆修」-> 超时落地为 ready 1054。
	t.Run("timeout_settles_to_ready_with_high_conf_ocr", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.LoadingMaxDuration = 1500 * time.Millisecond
		engCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
		ocr := &fakeMayhemOCR{
			available: true,
			fn: func(_ MayhemPixelView, r image.Rectangle) (MayhemOCRResult, error) {
				cx := (r.Min.X + r.Max.X) / 2
				if cx >= lay.Slots[0].CardRect.Min.X && cx <= lay.Slots[0].CardRect.Max.X {
					return MayhemOCRResult{Text: "物法皆修", Confidence: 0.95}, nil
				}
				return MayhemOCRResult{}, nil
			},
		}
		eng := NewMayhemRecognizerEngine(matcher, nil, ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "t04-loading-ready",
			ChampionID: 136,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 12.0, Level: 3, GameMode: "KIWI"})

		var settledState *MayhemRecognizerStateEvent
		for step := 0; step < 30; step++ {
			ts := baseTime.Add(time.Duration(step*100) * time.Millisecond)
			view := frameA
			if step%2 == 1 {
				view = frameB
			}
			out := eng.ProcessFrame(MayhemFrameInput{
				View:      view,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: ts,
				CaptureMs: 1.0,
			})
			for i := range out.StateEvents {
				ev := out.StateEvents[i]
				if ev.Visible && len(ev.Slots) == 3 && ev.Slots[0].Status == MayhemSlotStatusReady {
					cp := ev
					settledState = &cp
				}
			}
		}

		if settledState == nil {
			t.Fatal("expected slot0 to settle to ready after 1500ms timeout with high-conf OCR")
		}
		if settledState.Slots[0].AugmentID != 1054 {
			t.Fatalf("expected slot0 augment_id=1054, got %+v", settledState.Slots[0])
		}
	})
}

func TestT04HubGuardLoadingTimeoutSettlesAndRecordsDispatchDiag(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 10, 0, 0, time.UTC)
	a := r175App(t)
	hub := a.mayhemOverlayHub()
	defer clearMayhemInGameGuardTracker(hub)
	hub.mu.Lock()
	hub.inGameWarmNow = func() time.Time { return now }
	hub.mu.Unlock()

	makeUpdate := func() MayhemInGameStateUpdate {
		return MayhemInGameStateUpdate{
			ChampionID: 136,
			GameIDHash: "t04-hub-loading",
			State: MayhemRecognizerStateEvent{
				Visible:   true,
				Trigger:   MayhemTriggerAppear,
				Round:     1,
				CardCount: 3,
				Slots: []MayhemRecognizerSlotState{
					{Slot: 0, Status: MayhemSlotStatusLoading, Method: MayhemMethodNone},
					{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1002, Method: MayhemMethodIcon, Confidence: 0.96},
					{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1004, Method: MayhemMethodIcon, Confidence: 0.96},
				},
			},
		}
	}

	// t=0ms：首次 loading 放行。
	u0 := hub.guardInGameUpdateSlots(makeUpdate())
	if u0.State.Slots[0].Status != MayhemSlotStatusLoading {
		t.Fatalf("t=0ms expected loading passthrough, got %+v", u0.State.Slots[0])
	}

	// t=1000ms：尚未超时，仍放行。
	now = now.Add(1000 * time.Millisecond)
	u1 := hub.guardInGameUpdateSlots(makeUpdate())
	if u1.State.Slots[0].Status != MayhemSlotStatusLoading {
		t.Fatalf("t=1000ms expected loading passthrough, got %+v", u1.State.Slots[0])
	}

	// t=1600ms：超过 1500ms 必须落地为 unknown。
	now = now.Add(600 * time.Millisecond)
	u2 := hub.guardInGameUpdateSlots(makeUpdate())
	if u2.State.Slots[0].Status != MayhemSlotStatusUnknown || u2.State.Slots[0].AugmentID != 0 {
		t.Fatalf("t=1600ms expected slot0 forced to unknown, got %+v", u2.State.Slots[0])
	}
}
