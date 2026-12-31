package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// TestR353EquipmentDiffFormattingAndColors 验证同行差值格式化（半角括号、千分位、零值）与正绿/负红/零中性配色。
func TestR353EquipmentDiffFormattingAndColors(t *testing.T) {
	cases := []struct {
		diff int
		want string
	}{
		{0, "(0)"},
		{560, "(+560)"},
		{-560, "(-560)"},
		{1000, "(+1,000)"},
		{-1100, "(-1,100)"},
		{16350, "(+16,350)"},
		{-12350, "(-12,350)"},
		{99999, "(+99,999)"},
	}
	for _, tc := range cases {
		if got := formatSpellTimerEquipmentDiff(tc.diff); got != tc.want {
			t.Fatalf("formatSpellTimerEquipmentDiff(%d) = %q, want %q", tc.diff, got, tc.want)
		}
	}
	if spellTimerEquipDiffColor(560) != spellTimerEquipColorDiffPos {
		t.Fatalf("正差值应使用绿色")
	}
	if spellTimerEquipDiffColor(-560) != spellTimerEquipColorDiffNeg {
		t.Fatalf("负差值应使用红色")
	}
	if spellTimerEquipDiffColor(0) != spellTimerEquipColorDiffZero {
		t.Fatalf("零差值应使用中性色")
	}
}

// TestR353EquipmentOuterAlignmentTextOrderAndTeamSwap 验证左右外端对齐、队色切换镜像、
// 行内文字靠外对齐且两侧均为「金额在前、差值在后」。
func TestR353EquipmentOuterAlignmentTextOrderAndTeamSwap(t *testing.T) {
	const w, h = 2000, 1250
	s := float64(h) / spellTimerRefH
	panel := spellTimerPanel{cx: 1000.0, line: 352.8, s: s}
	rast := spellTimerFakeRasterizer{}

	isGold := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerColorMaybe.R && g == spellTimerColorMaybe.G && b == spellTimerColorMaybe.B
	}
	isGreen := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffPos.R && g == spellTimerEquipColorDiffPos.G && b == spellTimerEquipColorDiffPos.B
	}
	isRed := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffNeg.R && g == spellTimerEquipColorDiffNeg.G && b == spellTimerEquipColorDiffNeg.B
	}

	pixelXRange := func(f *spellTimerOverlayFrame, area image.Rectangle, match func(r, g, b, a uint8) bool) (minX, maxX int, ok bool) {
		minX = math.MaxInt
		maxX = math.MinInt
		for y := area.Min.Y; y < area.Max.Y; y++ {
			ly := y - f.Rect.Min.Y
			if ly < 0 || ly >= f.Height {
				continue
			}
			for x := area.Min.X; x < area.Max.X; x++ {
				lx := x - f.Rect.Min.X
				if lx < 0 || lx >= f.Width {
					continue
				}
				off := (ly*f.Width + lx) * 4
				b, g, r, a := f.BGRA[off], f.BGRA[off+1], f.BGRA[off+2], f.BGRA[off+3]
				if match(r, g, b, a) {
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					ok = true
				}
			}
		}
		return minX, maxX, ok
	}

	for _, swapped := range []bool{false, true} {
		leftTeam := spellTimerEquipmentTeamBlue
		rightTeam := spellTimerEquipmentTeamRed
		if swapped {
			leftTeam, rightTeam = rightTeam, leftTeam
		}
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team:  leftTeam,
				Total: spellTimerEquipmentValue{Gold: 32000, Valid: true},
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 3189, Valid: true},  // 短行：验证行内文字靠外对齐
					{Gold: 16300, Valid: true}, // 长行：撑开列宽
					{Gold: 12850, Valid: true},
					{Gold: 15900, Valid: true},
					{Gold: 9200, Valid: true},
				},
			},
			Right: spellTimerEquipmentColumn{
				Team:  rightTeam,
				Total: spellTimerEquipmentValue{Gold: 29000, Valid: true},
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 2629, Valid: true},
					{Gold: 4200, Valid: true},
					{Gold: 12400, Valid: true},
					{Gold: 14800, Valid: true},
					{Gold: 8600, Valid: true},
				},
			},
		}
		rend := newSpellTimerEquipmentRenderer()
		got := rend.Render(panel, w, h, input, rast)
		ref := renderSpellTimerEquipmentOverlay(panel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "outer-align-swap", got, ref)

		// 1. 严格校验外端坐标：左 Min.X = round(cx-327u) (±1px)，右 Max.X = round(cx+710u) (±1px)。
		wantL := int(math.Round(panel.cx - 327.0*s))
		wantR := int(math.Round(panel.cx + 710.0*s))
		if math.Abs(float64(got.Left.Frame.Rect.Min.X-wantL)) > 1 || math.Abs(float64(got.Right.Frame.Rect.Max.X-wantR)) > 1 {
			t.Fatalf("swapped=%v: outer edges got=(L.MinX=%d,R.MaxX=%d) want=(%d,%d)",
				swapped, got.Left.Frame.Rect.Min.X, got.Right.Frame.Rect.Max.X, wantL, wantR)
		}

		// 2. 第 0 行短文本（3,189 (+560) / 2,629 (-560)）内：
		//    - 两侧均保证金额像素严格在差值像素左侧（差值跟在金额后）；
		//    - 左列文字靠左（距左边缘近、距右边缘远）；右列文字靠右（距右边缘近、距左边缘远）。
		lCard0 := got.Left.Frame.Cards[0].Rect
		rCard0 := got.Right.Frame.Cards[0].Rect
		lGoldMin, lGoldMax, lGoldOK := pixelXRange(got.Left.Frame, lCard0, isGold)
		lDiffMin, lDiffMax, lDiffOK := pixelXRange(got.Left.Frame, lCard0, isGreen)
		if !lGoldOK || !lDiffOK || lGoldMax >= lDiffMin {
			t.Fatalf("swapped=%v: left row0 gold [%d,%d] must precede green diff [%d,%d]", swapped, lGoldMin, lGoldMax, lDiffMin, lDiffMax)
		}
		if (lGoldMin - lCard0.Min.X) >= (lCard0.Max.X - lDiffMax) {
			t.Fatalf("swapped=%v: left row0 text should align outward (left): leftGap=%d rightGap=%d",
				swapped, lGoldMin-lCard0.Min.X, lCard0.Max.X-lDiffMax)
		}

		rGoldMin, rGoldMax, rGoldOK := pixelXRange(got.Right.Frame, rCard0, isGold)
		rDiffMin, rDiffMax, rDiffOK := pixelXRange(got.Right.Frame, rCard0, isRed)
		if !rGoldOK || !rDiffOK || rGoldMax >= rDiffMin {
			t.Fatalf("swapped=%v: right row0 gold [%d,%d] must precede red diff [%d,%d]", swapped, rGoldMin, rGoldMax, rDiffMin, rDiffMax)
		}
		if (rCard0.Max.X - rDiffMax) >= (rGoldMin - rCard0.Min.X) {
			t.Fatalf("swapped=%v: right row0 text should align outward (right): leftGap=%d rightGap=%d",
				swapped, rGoldMin-rCard0.Min.X, rCard0.Max.X-rDiffMax)
		}
	}
}

// TestR353EquipmentRowReorderUnknownZeroAndFiveDigits 验证同行相减、重排、未知、零值、五位数差值与不猜行语义。
func TestR353EquipmentRowReorderUnknownZeroAndFiveDigits(t *testing.T) {
	const w, h = 2560, 1440
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	rast := spellTimerFakeRasterizer{}

	isGreen := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffPos.R && g == spellTimerEquipColorDiffPos.G && b == spellTimerEquipColorDiffPos.B
	}
	isRed := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffNeg.R && g == spellTimerEquipColorDiffNeg.G && b == spellTimerEquipColorDiffNeg.B
	}
	isNeutral := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffZero.R && g == spellTimerEquipColorDiffZero.G && b == spellTimerEquipColorDiffZero.B
	}
	isGold := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerColorMaybe.R && g == spellTimerColorMaybe.G && b == spellTimerColorMaybe.B
	}

	input := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed, // 刻意将红方放左、蓝方放右，验证不以阵营固定左右
			Total: spellTimerEquipmentValue{Gold: 47539, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 3189, Valid: true},  // row0: 3189 - 2629 = +560 (正绿)
				{Gold: 0, Valid: true},     // row1: 0 - 500 = -500 (负红，0 有效)
				{Gold: 0, Valid: true},     // row2: 0 - 0 = 0 (零中性)
				{Gold: 15900, Valid: true}, // row3: 对侧未知 -> 仅显金额，无差值
				{Gold: 28450, Valid: true}, // row4: 五位数差值 28450 - 12100 = +16,350
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 15229, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 2629, Valid: true},
				{Gold: 500, Valid: true},
				{Gold: 0, Valid: true},
				{Valid: false}, // 未知
				{Gold: 12100, Valid: true},
			},
		},
	}

	rend := newSpellTimerEquipmentRenderer()
	got := rend.Render(panel, w, h, input, rast)
	ref := renderSpellTimerEquipmentOverlay(panel, w, h, input, rast)
	assertEquipmentResultMatchesStateless(t, "mixed-diff-semantics", got, ref)

	if len(got.Left.Frame.Cards) != 5 || len(got.Right.Frame.Cards) != 4 {
		t.Fatalf("expected left=5 cards right=4 cards (row3 unknown hidden), got left=%d right=%d",
			len(got.Left.Frame.Cards), len(got.Right.Frame.Cards))
	}

	// Row 0: 左正绿，右负红
	if countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[0].Rect, isGreen) == 0 ||
		countMatchingPixels(got.Right.Frame, got.Right.Frame.Cards[0].Rect, isRed) == 0 {
		t.Fatalf("row0 diff color mismatch")
	}
	// Row 1: 左 0 有效且为负红，右 500 为正绿
	if countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[1].Rect, isGold) == 0 ||
		countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[1].Rect, isRed) == 0 ||
		countMatchingPixels(got.Right.Frame, got.Right.Frame.Cards[1].Rect, isGreen) == 0 {
		t.Fatalf("row1 zero-vs-500 diff color mismatch")
	}
	// Row 2: 0 vs 0 两侧均为中性 (0)
	if countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[2].Rect, isNeutral) == 0 ||
		countMatchingPixels(got.Right.Frame, got.Right.Frame.Cards[2].Rect, isNeutral) == 0 {
		t.Fatalf("row2 zero diff should use neutral color")
	}
	// Row 3: 右侧未知，左侧仅显金色金额，不得出现绿/红/中性差值像素
	lRow3 := got.Left.Frame.Cards[3].Rect
	if countMatchingPixels(got.Left.Frame, lRow3, isGold) == 0 {
		t.Fatalf("row3 known gold must still render")
	}
	if countMatchingPixels(got.Left.Frame, lRow3, isGreen) != 0 ||
		countMatchingPixels(got.Left.Frame, lRow3, isRed) != 0 ||
		countMatchingPixels(got.Left.Frame, lRow3, isNeutral) != 0 {
		t.Fatalf("row3 must not render diff when opponent row is unknown")
	}
	// Row 4: 五位数差值左正绿、右负红
	if countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[4].Rect, isGreen) == 0 ||
		countMatchingPixels(got.Right.Frame, got.Right.Frame.Cards[3].Rect, isRed) == 0 {
		t.Fatalf("row4 five-digit diff color mismatch")
	}

	// 重排测试：将右侧第 0 行与第 3 行（未知）对调，第 0 行差值应消失、第 3 行应出现差值。
	reordered := input
	reordered.Right.Rows[0], reordered.Right.Rows[3] = reordered.Right.Rows[3], reordered.Right.Rows[0]
	gotReordered := rend.Render(panel, w, h, reordered, rast)
	refReordered := renderSpellTimerEquipmentOverlay(panel, w, h, reordered, rast)
	assertEquipmentResultMatchesStateless(t, "reordered-rows", gotReordered, refReordered)
	if gotReordered.Left.Reused || gotReordered.Right.Reused {
		t.Fatalf("reordering right rows must invalidate and redraw both personal columns")
	}
	if countMatchingPixels(gotReordered.Left.Frame, gotReordered.Left.Frame.Cards[0].Rect, isGreen) != 0 {
		t.Fatalf("after reorder row0 opponent is unknown, left row0 must hide diff")
	}
	if countMatchingPixels(gotReordered.Left.Frame, gotReordered.Left.Frame.Cards[3].Rect, isGreen) == 0 {
		t.Fatalf("after reorder row3 opponent is 2629, left row3 must show positive green diff")
	}
}

// TestR353EquipmentSmallWidthAdaptiveFallbackNoTruncatedMinus 验证小宽/缩放下优先缩字、
// 仍放不下时先保留金额省略差值（绝不截断负号或越界），拖回安全区后差值完整恢复。
func TestR353EquipmentSmallWidthAdaptiveFallbackNoTruncatedMinus(t *testing.T) {
	rast := r352BoldWidthMockRasterizer{}

	// 1. 720p + 粗体宽字形：常规 5 位数金额 + 5 位数负差值（15,900 (-12,350)）应缩字完整放下不截断。
	{
		const w, h = 1280, 720
		s := float64(h) / spellTimerRefH
		panel := spellTimerPanel{cx: 640, line: spellTimerLineY * s, s: s}
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamBlue,
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 15900, Valid: true},
					{Gold: 123456, Valid: true}, // 6 位金额 + 6 位负差值 -> 720p 粗体超 240u，应优雅降级为仅显示金额
				},
			},
			Right: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamRed,
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 28250, Valid: true},  // diff = +12,350 / -12,350
					{Gold: 250000, Valid: true}, // diff = -126,544 (10 字符)
				},
			},
		}
		diffs := computeSpellTimerEquipRowDiffs(input.Left.Rows, input.Right.Rows)
		layout := computeSpellTimerEquipmentPersonalLayout(panel, true, w, h, input.Left.Rows, diffs, rast)
		if layout.count != 2 {
			t.Fatalf("720p bold: both rows should stay visible (row1 falling back to gold-only), got count=%d", layout.count)
		}
		if !layout.items[0].hasDiff {
			t.Fatalf("720p bold: 5-digit gold + 5-digit negative diff should fit without dropping diff")
		}
		if layout.items[0].textW > layout.items[0].textRect.Dx() {
			t.Fatalf("720p bold: row0 truncated: textW=%d avail=%d", layout.items[0].textW, layout.items[0].textRect.Dx())
		}
		if layout.items[1].hasDiff {
			t.Fatalf("720p bold: oversized 6-digit gold+diff should drop diff and preserve gold instead of truncating minus sign")
		}
		if layout.items[1].textW > layout.items[1].textRect.Dx() {
			t.Fatalf("720p bold: row1 gold-only truncated: textW=%d avail=%d", layout.items[1].textW, layout.items[1].textRect.Dx())
		}
	}

	// 2. 面板右移贴近屏幕右边缘导致左侧列可用宽度极窄：先保留金额并标记 hasHidden，拖回后恢复差值。
	{
		const w, h = 1280, 720
		s := float64(h) / spellTimerRefH
		normalPanel := spellTimerPanel{cx: 640, line: spellTimerLineY * s, s: s}
		// 左锚点 = cx - 327*0.5 = cx - 163.5；令 cx = 1365 -> outerX = 1202，距右安全边 1278 仅剩 76px，放不下金额+差值但放得下纯金额。
		narrowPanel := spellTimerPanel{cx: 1365, line: spellTimerLineY * s, s: s}
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamBlue,
				Rows: [5]spellTimerEquipmentValue{{Gold: 3189, Valid: true}},
			},
			Right: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamRed,
				Rows: [5]spellTimerEquipmentValue{{Gold: 2629, Valid: true}},
			},
		}
		isGreen := func(r, g, b, a uint8) bool {
			return a == 255 && r == spellTimerEquipColorDiffPos.R && g == spellTimerEquipColorDiffPos.G && b == spellTimerEquipColorDiffPos.B
		}
		rend := newSpellTimerEquipmentRenderer()
		rNarrow := rend.Render(narrowPanel, w, h, input, rast)
		refNarrow := renderSpellTimerEquipmentOverlay(narrowPanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "narrow-fallback", rNarrow, refNarrow)
		if rNarrow.Left.Frame == nil {
			t.Fatalf("narrow edge should preserve gold-only instead of hiding entire row")
		}
		if rNarrow.Left.Frame.Rect.Max.X > w-spellTimerEquipEdgeMarginPx(s) {
			t.Fatalf("narrow fallback escaped right screen margin: %v", rNarrow.Left.Frame.Rect)
		}
		if countMatchingPixels(rNarrow.Left.Frame, rNarrow.Left.Frame.Cards[0].Rect, isGreen) != 0 {
			t.Fatalf("narrow fallback should omit diff rather than clip it")
		}

		// 拖回正常位置后，差值必须自动恢复显示。
		rBack := rend.Render(normalPanel, w, h, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "narrow-drag-back", rBack, refBack)
		if rBack.Left.Frame == nil || countMatchingPixels(rBack.Left.Frame, rBack.Left.Frame.Cards[0].Rect, isGreen) == 0 {
			t.Fatalf("dragging back from narrow edge must restore diff")
		}
	}
}

// TestR353EquipmentCrossSideCacheInvalidationMoveAndZeroAlloc 验证对侧金额变动联动缓存失效、
// 未知行对侧变动不触发本侧重绘、平移复用 BGRA 以及静态零分配。
func TestR353EquipmentCrossSideCacheInvalidationMoveAndZeroAlloc(t *testing.T) {
	const w, h = 2560, 1440
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	input.Left.Rows[4] = spellTimerEquipmentValue{Valid: false} // 左侧第 4 行未知

	rast := &countingSpellTimerRasterizer{}
	rend := newSpellTimerEquipmentRenderer()

	r1 := rend.Render(panel, w, h, input, rast)
	if r1.Left.Frame == nil || r1.Right.Frame == nil || r1.LeftTotal.Frame == nil || r1.RightTotal.Frame == nil {
		t.Fatalf("initial render missing frame")
	}

	// 1. 仅改变右侧第 4 行（对应左侧第 4 行为未知）：左侧无差值受影响，应静态复用；仅右侧个人列重绘；两侧总额静态复用。
	inUnknownPeer := input
	inUnknownPeer.Right.Rows[4].Gold += 400
	r2 := rend.Render(panel, w, h, inUnknownPeer, rast)
	if !r2.Left.Reused || r2.Left.Moved {
		t.Fatalf("changing opponent row where self row is unknown must not redraw self personal column: %+v", r2.Left)
	}
	if r2.Right.Reused || r2.Right.Moved {
		t.Fatalf("changed right column should redraw")
	}
	if !r2.LeftTotal.Reused || !r2.RightTotal.Reused {
		t.Fatalf("totals must stay reused when only personal row changed")
	}

	// 2. 改变右侧第 0 行（对应左侧第 0 行有效）：左右个人列均重绘，左右总额均保持静态复用。
	inValidPeer := inUnknownPeer
	inValidPeer.Right.Rows[0].Gold += 350
	r3 := rend.Render(panel, w, h, inValidPeer, rast)
	if r3.Left.Reused || r3.Right.Reused {
		t.Fatalf("changing opponent row with valid peer must redraw both personal columns: L=%v R=%v", r3.Left.Reused, r3.Right.Reused)
	}
	if !r3.LeftTotal.Reused || !r3.RightTotal.Reused {
		t.Fatalf("totals must stay reused")
	}

	// 3. 右侧第 0 行变为未知：左侧第 0 行差值消失，左右个人列均重绘，且与无状态渲染逐像素一致。
	inPeerBecameUnknown := inValidPeer
	inPeerBecameUnknown.Right.Rows[0] = spellTimerEquipmentValue{Valid: false}
	r4 := rend.Render(panel, w, h, inPeerBecameUnknown, rast)
	ref4 := renderSpellTimerEquipmentOverlay(panel, w, h, inPeerBecameUnknown, spellTimerFakeRasterizer{})
	assertEquipmentResultMatchesStateless(t, "peer-became-unknown", r4, ref4)
	if r4.Left.Reused || r4.Right.Reused {
		t.Fatalf("opponent row becoming unknown must redraw both personal columns")
	}

	// 4. 面板平移：四块全部 Reused=true, Moved=true，复用底层 BGRA，零额外光栅化。
	opsBeforeMove := rast.rasterOps.Load()
	movedPanel := spellTimerPanel{cx: 1290, line: 416.4, s: 1.0}
	r5 := rend.Render(movedPanel, w, h, inPeerBecameUnknown, rast)
	if !r5.Left.Reused || !r5.Left.Moved || !r5.Right.Reused || !r5.Right.Moved ||
		!r5.LeftTotal.Reused || !r5.LeftTotal.Moved || !r5.RightTotal.Reused || !r5.RightTotal.Moved {
		t.Fatalf("move-only update should reuse+move all 4 blocks: %+v", r5)
	}
	if rast.rasterOps.Load() != opsBeforeMove {
		t.Fatalf("move-only update must not re-rasterize")
	}
	if &r5.Left.Frame.BGRA[0] != &r4.Left.Frame.BGRA[0] || &r5.Right.Frame.BGRA[0] != &r4.Right.Frame.BGRA[0] {
		t.Fatalf("move-only update must reuse BGRA backing buffer")
	}

	// 5. 静态命中严格零分配。
	fake := spellTimerFakeRasterizer{}
	_ = rend.Render(movedPanel, w, h, inPeerBecameUnknown, fake)
	allocs := testing.AllocsPerRun(50, func() {
		res := rend.Render(movedPanel, w, h, inPeerBecameUnknown, fake)
		if !res.Left.Reused || res.Left.Moved || !res.Right.Reused || res.Right.Moved ||
			!res.LeftTotal.Reused || res.LeftTotal.Moved || !res.RightTotal.Reused || res.RightTotal.Moved {
			t.Fatalf("expected static reuse")
		}
	})
	if allocs != 0 {
		t.Fatalf("static render allocs = %.1f, want 0", allocs)
	}
}

// TestR353EquipmentPillCacheByteBudgetAndImmutableFrames 验证胶囊模板缓存同时受条目数与字节数上限约束、
// Reset 彻底释放，以及新帧绘制绝不原地修改旧帧被窗口引用的 BGRA 缓冲。
func TestR353EquipmentPillCacheByteBudgetAndImmutableFrames(t *testing.T) {
	rend := newSpellTimerEquipmentRenderer()
	rast := spellTimerFakeRasterizer{}

	// 1. 持续生成多种缩放与尺寸底板，验证条目数与总字节数始终严格不越上限。
	for i := 0; i < 45; i++ {
		s := 0.8 + float64(i)*0.05 // 覆盖大尺寸 4K+ 模板，触发字节上限与数量上限淘汰
		w := int(math.Round(2560 * s))
		h := int(math.Round(1440 * s))
		panel := spellTimerPanel{cx: float64(w) / 2, line: spellTimerLineY * s, s: s}
		in := makeR352SampleEquipmentInput(i%2 == 1)
		in.Left.Rows[0].Gold += i * 111
		_ = rend.Render(panel, w, h, in, rast)

		rend.mu.Lock()
		count := len(rend.pillCache)
		orderLen := len(rend.pillOrder)
		totalBytes := rend.pillCacheBytes
		actualBytes := 0
		for _, tmpl := range rend.pillCache {
			actualBytes += len(tmpl)
		}
		rend.mu.Unlock()

		if count > spellTimerEquipMaxPillCache {
			t.Fatalf("step %d: pillCache count %d > max %d", i, count, spellTimerEquipMaxPillCache)
		}
		if orderLen != count {
			t.Fatalf("step %d: pillOrder len %d != pillCache len %d", i, orderLen, count)
		}
		if totalBytes != actualBytes {
			t.Fatalf("step %d: tracked pillCacheBytes %d != actual %d", i, totalBytes, actualBytes)
		}
		if totalBytes > spellTimerEquipMaxPillCacheBytes {
			t.Fatalf("step %d: pillCacheBytes %d > max %d", i, totalBytes, spellTimerEquipMaxPillCacheBytes)
		}
	}

	// 2. 验证新帧绘制绝不修改旧帧已被窗口引用的 BGRA 缓冲。
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	in1 := makeR352SampleEquipmentInput(false)
	res1 := rend.Render(panel, 2560, 1440, in1, rast)
	snapLeft1 := append([]byte(nil), res1.Left.Frame.BGRA...)
	snapRight1 := append([]byte(nil), res1.Right.Frame.BGRA...)

	in2 := in1
	in2.Left.Rows[0].Gold += 1200
	res2 := rend.Render(panel, 2560, 1440, in2, rast)
	if &res2.Left.Frame.BGRA[0] == &res1.Left.Frame.BGRA[0] || &res2.Right.Frame.BGRA[0] == &res1.Right.Frame.BGRA[0] {
		t.Fatalf("redrawn frame must allocate fresh BGRA instead of reusing window-referenced mutable buffer")
	}
	if !bytes.Equal(res1.Left.Frame.BGRA, snapLeft1) || !bytes.Equal(res1.Right.Frame.BGRA, snapRight1) {
		t.Fatalf("previous frame BGRA was mutated by subsequent render")
	}

	// 3. Reset 后彻底释放缓存并归零字节统计。
	rend.Reset()
	rend.mu.Lock()
	if rend.pillCache != nil || rend.pillOrder != nil || rend.pillCacheBytes != 0 {
		rend.mu.Unlock()
		t.Fatalf("Reset did not clear pillCache/pillOrder/pillCacheBytes")
	}
	rend.mu.Unlock()
}

// r353BitmapRasterizer 内置 5x7 清晰点阵字形（支持 0-9 , + - ( )），仅用于导出可读的真实 BGRA 渲染样图。
type r353BitmapRasterizer struct{}

var r353Glyphs5x7 = map[rune][7]uint8{
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F},
	'3': {0x0E, 0x11, 0x01, 0x06, 0x01, 0x11, 0x0E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	',': {0x00, 0x00, 0x00, 0x00, 0x06, 0x04, 0x08},
	'+': {0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00},
	'-': {0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00},
	'(': {0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	')': {0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
}

func (r353BitmapRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	runes := []rune(text)
	if len(runes) == 0 || style.SizePx <= 0 {
		return 0, 0
	}
	scale := style.SizePx / 7
	if scale < 1 {
		scale = 1
	}
	cw := 5*scale + scale
	return len(runes)*cw - scale, 7 * scale
}

func (r r353BitmapRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	w, h := r.Measure(text, style)
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	scale := style.SizePx / 7
	if scale < 1 {
		scale = 1
	}
	cw := 5*scale + scale
	alpha := make([]byte, w*h)
	for i, ch := range []rune(text) {
		glyph, ok := r353Glyphs5x7[ch]
		if !ok {
			continue
		}
		ox := i * cw
		for gy := 0; gy < 7; gy++ {
			rowBits := glyph[gy]
			for gx := 0; gx < 5; gx++ {
				if (rowBits>>(4-gx))&1 == 0 {
					continue
				}
				for sy := 0; sy < scale; sy++ {
					py := gy*scale + sy
					for sx := 0; sx < scale; sx++ {
						px := ox + gx*scale + sx
						if px >= 0 && px < w && py >= 0 && py < h {
							alpha[py*w+px] = 255
						}
					}
				}
			}
		}
	}
	return alpha, w, h
}

func writePremulBGRAToPNG(path string, frame *spellTimerOverlayFrame) error {
	img := image.NewNRGBA(image.Rect(0, 0, frame.Width, frame.Height))
	for y := 0; y < frame.Height; y++ {
		for x := 0; x < frame.Width; x++ {
			off := (y*frame.Width + x) * 4
			pb, pg, pr, a := frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]
			var r, g, b uint8
			if a > 0 {
				r = uint8(min(255, int(pr)*255/int(a)))
				g = uint8(min(255, int(pg)*255/int(a)))
				b = uint8(min(255, int(pb)*255/int(a)))
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: a})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

func compositePremulBGRA(dst *image.NRGBA, frame *spellTimerOverlayFrame) {
	if frame == nil {
		return
	}
	for y := 0; y < frame.Height; y++ {
		dy := frame.Rect.Min.Y + y
		if dy < dst.Rect.Min.Y || dy >= dst.Rect.Max.Y {
			continue
		}
		for x := 0; x < frame.Width; x++ {
			dx := frame.Rect.Min.X + x
			if dx < dst.Rect.Min.X || dx >= dst.Rect.Max.X {
				continue
			}
			off := (y*frame.Width + x) * 4
			sb, sg, sr, sa := int(frame.BGRA[off]), int(frame.BGRA[off+1]), int(frame.BGRA[off+2]), int(frame.BGRA[off+3])
			if sa == 0 {
				continue
			}
			bg := dst.NRGBAAt(dx, dy)
			inv := 255 - sa
			outR := sr + (int(bg.R)*inv+127)/255
			outG := sg + (int(bg.G)*inv+127)/255
			outB := sb + (int(bg.B)*inv+127)/255
			dst.SetNRGBA(dx, dy, color.NRGBA{
				R: uint8(min(255, outR)),
				G: uint8(min(255, outG)),
				B: uint8(min(255, outB)),
				A: 255,
			})
		}
	}
}

func fillGuideRect(dst *image.NRGBA, rc image.Rectangle, c color.NRGBA) {
	for y := max(rc.Min.Y, dst.Rect.Min.Y); y < min(rc.Max.Y, dst.Rect.Max.Y); y++ {
		for x := max(rc.Min.X, dst.Rect.Min.X); x < min(rc.Max.X, dst.Rect.Max.X); x++ {
			dst.SetNRGBA(x, y, c)
		}
	}
}

func strokeGuideRect(dst *image.NRGBA, rc image.Rectangle, c color.NRGBA) {
	for x := max(rc.Min.X, dst.Rect.Min.X); x < min(rc.Max.X, dst.Rect.Max.X); x++ {
		if rc.Min.Y >= dst.Rect.Min.Y && rc.Min.Y < dst.Rect.Max.Y {
			dst.SetNRGBA(x, rc.Min.Y, c)
		}
		if rc.Max.Y-1 >= dst.Rect.Min.Y && rc.Max.Y-1 < dst.Rect.Max.Y {
			dst.SetNRGBA(x, rc.Max.Y-1, c)
		}
	}
	for y := max(rc.Min.Y, dst.Rect.Min.Y); y < min(rc.Max.Y, dst.Rect.Max.Y); y++ {
		if rc.Min.X >= dst.Rect.Min.X && rc.Min.X < dst.Rect.Max.X {
			dst.SetNRGBA(rc.Min.X, y, c)
		}
		if rc.Max.X-1 >= dst.Rect.Min.X && rc.Max.X-1 < dst.Rect.Max.X {
			dst.SetNRGBA(rc.Max.X-1, y, c)
		}
	}
}

// TestR353EquipmentDumpSamples 在设置 R353_T17_DUMP_DIR 环境变量时导出 2000×1250 左右真实 BGRA 渲染样图与坐标/内存测量。
func TestR353EquipmentDumpSamples(t *testing.T) {
	dumpDir := os.Getenv("R353_T17_DUMP_DIR")
	if dumpDir == "" {
		t.Skip("未设置 R353_T17_DUMP_DIR，跳过样图导出")
	}
	if err := os.MkdirAll(dumpDir, 0o755); err != nil {
		t.Fatalf("创建导出目录失败: %v", err)
	}

	const w, h = 2000, 1250
	s := float64(h) / spellTimerRefH
	panel := spellTimerPanel{cx: 1000.0, line: 352.8, s: s}
	rast := r353BitmapRasterizer{}

	// 覆盖正绿、负红、零中性、未知省略与五位数差值，左右各具代表性。
	input := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 55189, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 3189, Valid: true},  // +560 正绿
				{Gold: 12400, Valid: true}, // -1,450 负红
				{Gold: 9200, Valid: true},  // (0) 零中性
				{Gold: 14500, Valid: true}, // 对侧未知 -> 仅显金额
				{Gold: 15900, Valid: true}, // +11,700 五位数差值
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 29879, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 2629, Valid: true},  // -560 负红
				{Gold: 13850, Valid: true}, // +1,450 正绿
				{Gold: 9200, Valid: true},  // (0) 零中性
				{Valid: false},             // 未知
				{Gold: 4200, Valid: true},  // -11,700 五位数负差值
			},
		},
	}

	rend := newSpellTimerEquipmentRenderer()
	res := rend.Render(panel, w, h, input, rast)
	if res.Left.Frame == nil || res.Right.Frame == nil || res.LeftTotal.Frame == nil || res.RightTotal.Frame == nil {
		t.Fatalf("样图渲染缺帧")
	}

	// 1. 分别输出左右个人列与总额独立真实 BGRA 样图。
	if err := writePremulBGRAToPNG(filepath.Join(dumpDir, "left-personal-2000x1250.png"), res.Left.Frame); err != nil {
		t.Fatalf("写出左个人列样图失败: %v", err)
	}
	if err := writePremulBGRAToPNG(filepath.Join(dumpDir, "right-personal-2000x1250.png"), res.Right.Frame); err != nil {
		t.Fatalf("写出右个人列样图失败: %v", err)
	}
	if err := writePremulBGRAToPNG(filepath.Join(dumpDir, "left-total-2000x1250.png"), res.LeftTotal.Frame); err != nil {
		t.Fatalf("写出左总额样图失败: %v", err)
	}
	if err := writePremulBGRAToPNG(filepath.Join(dumpDir, "right-total-2000x1250.png"), res.RightTotal.Frame); err != nil {
		t.Fatalf("写出右总额样图失败: %v", err)
	}

	// 2. 合成 2000×1250 记分板坐标参照图（截取 300..1700 × 280..860 便于直观查看外端对齐与不压装备栏）。
	canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
	fillGuideRect(canvas, canvas.Rect, color.NRGBA{R: 0x0b, G: 0x10, B: 0x18, A: 255})
	// 记分板主体底色与金线
	fillGuideRect(canvas, image.Rect(340, 290, 1660, 820), color.NRGBA{R: 0x11, G: 0x17, B: 0x22, A: 255})
	fillGuideRect(canvas, image.Rect(340, int(math.Round(panel.line)), 1660, int(math.Round(panel.line))+2), color.NRGBA{R: 0x8a, G: 0x6d, B: 0x3b, A: 255})
	// 资源区禁区标注 x=490..1500
	strokeGuideRect(canvas, image.Rect(490, 296, 1500, int(math.Round(panel.line))-4), color.NRGBA{R: 0x33, G: 0x41, B: 0x55, A: 255})
	// 五行分隔线与左右七格装备栏实图坐标（x=716..991 / 1341..1616, y=390+87.5*row..427+87.5*row）
	for row := 0; row < 5; row++ {
		divY := int(math.Round(panel.line + 87.5*float64(row)))
		fillGuideRect(canvas, image.Rect(350, divY, 1650, divY+1), color.NRGBA{R: 0x24, G: 0x2f, B: 0x42, A: 255})
		itTop := int(math.Round(390.0 + 87.5*float64(row)))
		itBot := int(math.Round(427.0 + 87.5*float64(row)))
		fillGuideRect(canvas, image.Rect(716, itTop, 991, itBot), color.NRGBA{R: 0x1b, G: 0x26, B: 0x38, A: 255})
		strokeGuideRect(canvas, image.Rect(716, itTop, 991, itBot), color.NRGBA{R: 0x3b, G: 0x55, B: 0x7a, A: 255})
		fillGuideRect(canvas, image.Rect(1341, itTop, 1616, itBot), color.NRGBA{R: 0x2b, G: 0x1c, B: 0x24, A: 255})
		strokeGuideRect(canvas, image.Rect(1341, itTop, 1616, itBot), color.NRGBA{R: 0x7a, G: 0x3b, B: 0x48, A: 255})
	}
	compositePremulBGRA(canvas, res.Left.Frame)
	compositePremulBGRA(canvas, res.Right.Frame)
	compositePremulBGRA(canvas, res.LeftTotal.Frame)
	compositePremulBGRA(canvas, res.RightTotal.Frame)

	cropRect := image.Rect(320, 280, 1680, 840)
	cropped := image.NewNRGBA(image.Rect(0, 0, cropRect.Dx(), cropRect.Dy()))
	for y := 0; y < cropRect.Dy(); y++ {
		for x := 0; x < cropRect.Dx(); x++ {
			cropped.SetNRGBA(x, y, canvas.NRGBAAt(cropRect.Min.X+x, cropRect.Min.Y+y))
		}
	}
	boardFile, err := os.Create(filepath.Join(dumpDir, "board-overlay-2000x1250.png"))
	if err != nil {
		t.Fatalf("创建合成实图失败: %v", err)
	}
	if err := png.Encode(boardFile, cropped); err != nil {
		_ = boardFile.Close()
		t.Fatalf("编码合成实图失败: %v", err)
	}
	_ = boardFile.Close()

	// 3. 记录实测坐标、BGRA 字节数与模板缓存开销。
	rend.mu.Lock()
	pillCount := len(rend.pillCache)
	pillBytes := rend.pillCacheBytes
	rend.mu.Unlock()

	totalBGRA := len(res.Left.Frame.BGRA) + len(res.Right.Frame.BGRA) + len(res.LeftTotal.Frame.BGRA) + len(res.RightTotal.Frame.BGRA)
	metrics := fmt.Sprintf(
		"resolution=2000x1250 s=%.6f\n"+
			"LeftPersonal: rect=%v size=%dx%d bgra=%dB targetMinX=%d\n"+
			"RightPersonal: rect=%v size=%dx%d bgra=%dB targetMaxX=%d\n"+
			"LeftTotal: rect=%v size=%dx%d bgra=%dB\n"+
			"RightTotal: rect=%v size=%dx%d bgra=%dB\n"+
			"TotalBGRA=%dB PillCacheCount=%d PillCacheBytes=%dB MaxPillCount=%d MaxPillBytes=%dB\n",
		s,
		res.Left.Frame.Rect, res.Left.Frame.Width, res.Left.Frame.Height, len(res.Left.Frame.BGRA), int(math.Round(panel.cx-327.0*s)),
		res.Right.Frame.Rect, res.Right.Frame.Width, res.Right.Frame.Height, len(res.Right.Frame.BGRA), int(math.Round(panel.cx+710.0*s)),
		res.LeftTotal.Frame.Rect, res.LeftTotal.Frame.Width, res.LeftTotal.Frame.Height, len(res.LeftTotal.Frame.BGRA),
		res.RightTotal.Frame.Rect, res.RightTotal.Frame.Width, res.RightTotal.Frame.Height, len(res.RightTotal.Frame.BGRA),
		totalBGRA, pillCount, pillBytes, spellTimerEquipMaxPillCache, spellTimerEquipMaxPillCacheBytes,
	)
	if err := os.WriteFile(filepath.Join(dumpDir, "measurements.txt"), []byte(metrics), 0o644); err != nil {
		t.Fatalf("写出测量文件失败: %v", err)
	}
}

// buildR353TestEquipmentSession 构造仅用于装备浮层 Move/重排路径验证的轻量会话实例。
func buildR353TestEquipmentSession(
	clientW, clientH int,
	panel spellTimerPanel,
	rasterizer spellTimerTextRasterizer,
	enemyLeft bool,
	enemyPlayers, allyPlayers []spellTimerLivePlayer,
	enemyRows, allyRows [5]int,
	catalog *spellTimerHasteCatalog,
) (*spellTimerSession, *[]*r352MovableFakeOverlay) {
	created := make([]*r352MovableFakeOverlay, 0, 4)
	allPlayers := make([]spellTimerLivePlayer, 0, len(enemyPlayers)+len(allyPlayers))
	allPlayers = append(allPlayers, enemyPlayers...)
	allPlayers = append(allPlayers, allyPlayers...)
	snap := buildSpellTimerEquipmentSnapshot(allPlayers, catalog)

	selfTeam := "CHAOS"
	if len(allyPlayers) > 0 && allyPlayers[0].Team != "" {
		selfTeam = allyPlayers[0].Team
	}
	s := &spellTimerSession{
		selfTeam:       selfTeam,
		enemies:        enemyPlayers,
		hasteCatalog:   catalog,
		rasterizer:     rasterizer,
		tabDown:        true,
		tabSeq:         1,
		calibrated:     true,
		lastClientRect: MayhemWindowRect{X: 100, Y: 50, W: clientW, H: clientH},
		layout: spellTimerLayout{
			left:  enemyLeft,
			panel: panel,
			rows:  enemyRows,
		},
		deps: spellTimerRuntimeDeps{
			NewOverlay: func() spellTimerOverlay {
				ov := &r352MovableFakeOverlay{id: len(created) + 1}
				created = append(created, ov)
				return ov
			},
		},
		equip: newSpellTimerEquipmentRuntime(true),
	}
	s.equip.hasSnapshot = true
	s.equip.snapshot = snap
	s.equip.allies = allyPlayers
	s.equip.allyRows = allyRows
	s.equip.allyRowsValid = true
	s.equip.enemyRowsTrusted = true
	return s, &created
}

// TestR353EquipmentEdgeMinWCompressionDragBackSymmetry 验证 1280x720 s=0.5 下左右对称短金额（合法 0 / 对侧未知）
// 在被屏幕边缘压缩至宽 28 后，移回 cx=640 必须恢复宽 34 且与无状态渲染完全一致。
func TestR353EquipmentEdgeMinWCompressionDragBackSymmetry(t *testing.T) {
	const w, h = 1280, 720
	const s = 0.5
	rast := spellTimerFakeRasterizer{}
	safePanel := spellTimerPanel{cx: 640, line: spellTimerLineY * s, s: s}

	t.Run("left_edge_minW_28_to_34", func(t *testing.T) {
		// 左外沿 = cx - 327*0.5 = cx - 163.5；令 cx = 1413.5 使 outerX = 1250，availMaxW = (1280-2)-1250 = 28。
		narrowPanel := spellTimerPanel{cx: 1250.0 + 327.0*s, line: spellTimerLineY * s, s: s}
		narrowShiftY := spellTimerPanel{cx: narrowPanel.cx, line: narrowPanel.line + 2.0, s: s}
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamBlue,
				Rows: [5]spellTimerEquipmentValue{{Gold: 0, Valid: true}},
			},
			Right: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamRed,
			},
		}

		rend := newSpellTimerEquipmentRenderer()
		rNarrow := rend.Render(narrowPanel, w, h, input, rast)
		refNarrow := renderSpellTimerEquipmentOverlay(narrowPanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "left-narrow-minW", rNarrow, refNarrow)
		if rNarrow.Left.Frame == nil || rNarrow.Left.Frame.Rect.Min.X != 1250 || rNarrow.Left.Frame.Width != 28 {
			t.Fatalf("左侧贴边压缩预期 x=1250 宽 28，实际 frame=%+v", rNarrow.Left.Frame)
		}

		// 同位置复用与签名复用路径后，拖回安全区仍必须恢复宽 34。
		rSame := rend.Render(narrowPanel, w, h, input, rast)
		if !rSame.Left.Reused || rSame.Left.Moved {
			t.Fatalf("同位置应走复用路径: Reused=%v Moved=%v", rSame.Left.Reused, rSame.Left.Moved)
		}
		rSigShift := rend.Render(narrowShiftY, w, h, input, rast)
		if !rSigShift.Left.Reused || !rSigShift.Left.Moved || rSigShift.Left.Frame.Width != 28 {
			t.Fatalf("窄边纵移应命中签名复用: Reused=%v Moved=%v w=%d", rSigShift.Left.Reused, rSigShift.Left.Moved, rSigShift.Left.Frame.Width)
		}

		rBack := rend.Render(safePanel, w, h, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(safePanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "left-drag-back-minW", rBack, refBack)
		if rBack.Left.Frame == nil || rBack.Left.Frame.Width != 34 {
			t.Fatalf("左侧移回 cx=640 后预期恢复宽 34，实际 frame=%+v", rBack.Left.Frame)
		}
	})

	t.Run("right_edge_minW_28_to_34", func(t *testing.T) {
		// 右外沿 = cx + 710*0.5 = cx + 355；令 cx = 30 - 355 = -325 使 outerX = 30，availMaxW = 30 - 2 = 28。
		narrowPanel := spellTimerPanel{cx: 30.0 - 710.0*s, line: spellTimerLineY * s, s: s}
		narrowShiftY := spellTimerPanel{cx: narrowPanel.cx, line: narrowPanel.line + 2.0, s: s}
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamBlue,
			},
			Right: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamRed,
				Rows: [5]spellTimerEquipmentValue{{Gold: 0, Valid: true}},
			},
		}

		rend := newSpellTimerEquipmentRenderer()
		rNarrow := rend.Render(narrowPanel, w, h, input, rast)
		refNarrow := renderSpellTimerEquipmentOverlay(narrowPanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "right-narrow-minW", rNarrow, refNarrow)
		if rNarrow.Right.Frame == nil || rNarrow.Right.Frame.Rect.Max.X != 30 || rNarrow.Right.Frame.Width != 28 {
			t.Fatalf("右侧贴边压缩预期 maxX=30 宽 28，实际 frame=%+v", rNarrow.Right.Frame)
		}

		rSame := rend.Render(narrowPanel, w, h, input, rast)
		if !rSame.Right.Reused || rSame.Right.Moved {
			t.Fatalf("右侧同位置应走复用路径: Reused=%v Moved=%v", rSame.Right.Reused, rSame.Right.Moved)
		}
		rSigShift := rend.Render(narrowShiftY, w, h, input, rast)
		if !rSigShift.Right.Reused || !rSigShift.Right.Moved || rSigShift.Right.Frame.Width != 28 {
			t.Fatalf("右侧窄边纵移应命中签名复用: Reused=%v Moved=%v w=%d", rSigShift.Right.Reused, rSigShift.Right.Moved, rSigShift.Right.Frame.Width)
		}

		rBack := rend.Render(safePanel, w, h, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(safePanel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "right-drag-back-minW", rBack, refBack)
		if rBack.Right.Frame == nil || rBack.Right.Frame.Width != 34 {
			t.Fatalf("右侧移回 cx=640 后预期恢复宽 34，实际 frame=%+v", rBack.Right.Frame)
		}
	})
}

// TestR353EquipmentSessionMoveRelayoutRecoveryAndFastPath 覆盖真实 session Move 路径：
// 短金额边缘压缩、差值省略、缩字降级在移回安全区时均须绕过快路径重排恢复，而恢复后正常平移继续保持快路径零重画。
func TestR353EquipmentSessionMoveRelayoutRecoveryAndFastPath(t *testing.T) {
	const w, h = 1280, 720
	const s = 0.5
	safePanel := spellTimerPanel{cx: 640, line: spellTimerLineY * s, s: s}
	catalog := &spellTimerHasteCatalog{
		itemPrices: []spellTimerItemPriceEntry{
			{ID: 1001, PriceTotal: 3189},
			{ID: 1002, PriceTotal: 2629},
		},
	}

	// 1. 左侧短金额（合法 0，右未知）：贴右边缘压至宽 28 -> Move 回 cx=640 恢复宽 34 -> 正常平移走快路径。
	t.Run("left_short_gold_session_move_recovery", func(t *testing.T) {
		narrowPanel := spellTimerPanel{cx: 1250.0 + 327.0*s, line: spellTimerLineY * s, s: s}
		enemy := []spellTimerLivePlayer{{
			ChampionName: "Darius", ChampionKey: "Darius", Team: "ORDER", RiotID: "L0#1",
			ItemSlots: spellTimerLiveItemSlots{Status: spellTimerLiveItemsValid},
		}}
		sess, _ := buildR353TestEquipmentSession(
			w, h, narrowPanel, spellTimerFakeRasterizer{}, true,
			enemy, nil, [5]int{0, -1, -1, -1, -1}, spellTimerEquipUnknownRows, catalog,
		)
		sess.renderAndShowCurrentEquipmentOverlays()

		leftOv, ok := sess.equip.blocks[spellTimerEquipBlockLeft].overlay.(*r352MovableFakeOverlay)
		if !ok || leftOv == nil {
			t.Fatalf("左侧个人浮层未创建")
		}
		_, shows1, moves1, _, _, _, frame1 := leftOv.State()
		if frame1 == nil || frame1.Width != 28 {
			t.Fatalf("贴边首帧预期宽 28，实际 frame=%+v", frame1)
		}

		// 移回安全区：必须触发重排（Show 增加）并恢复宽 34。
		sess.mu.Lock()
		sess.layout.panel = safePanel
		sess.mu.Unlock()
		if !sess.moveEquipmentOverlaysToPanel(safePanel) {
			t.Fatalf("移回安全区应触发装备浮层更新")
		}
		_, shows2, _, _, _, _, frame2 := leftOv.State()
		if shows2 <= shows1 || frame2 == nil || frame2.Width != 34 {
			t.Fatalf("左侧移回 cx=640 须重排恢复宽 34: shows %d->%d frame=%+v", shows1, shows2, frame2)
		}

		// 恢复后在安全区正常平移：必须走快路径（零重画，仅 Move）。
		sess.mu.Lock()
		renderBefore := sess.equip.renderCount
		shiftPanel := safePanel
		shiftPanel.cx += 20
		sess.layout.panel = shiftPanel
		sess.mu.Unlock()
		_, showsBeforeShift, movesBeforeShift, _, _, posBeforeShift, _ := leftOv.State()
		if !sess.moveEquipmentOverlaysToPanel(shiftPanel) {
			t.Fatalf("安全区平移应返回 true")
		}
		_, showsAfterShift, movesAfterShift, _, _, posAfterShift, _ := leftOv.State()
		sess.mu.Lock()
		renderAfter := sess.equip.renderCount
		sess.mu.Unlock()
		if showsAfterShift != showsBeforeShift || movesAfterShift != movesBeforeShift+1 || renderAfter != renderBefore {
			t.Fatalf("正常平移应保持快路径零重画: shows %d->%d moves %d->%d render %d->%d",
				showsBeforeShift, showsAfterShift, movesBeforeShift, movesAfterShift, renderBefore, renderAfter)
		}
		if posAfterShift.X-posBeforeShift.X != 20 || posAfterShift.Y != posBeforeShift.Y {
			t.Fatalf("正常平移坐标偏移错误: before=%v after=%v", posBeforeShift, posAfterShift)
		}
		_ = moves1
	})

	// 2. 右侧对称短金额（右合法 0，左未知）：贴左边缘压至宽 28 -> Move 回 cx=640 恢复宽 34 -> 正常平移走快路径。
	t.Run("right_short_gold_session_move_recovery", func(t *testing.T) {
		narrowPanel := spellTimerPanel{cx: 30.0 - 710.0*s, line: spellTimerLineY * s, s: s}
		ally := []spellTimerLivePlayer{{
			ChampionName: "Garen", ChampionKey: "Garen", Team: "CHAOS", RiotID: "R0#1",
			ItemSlots: spellTimerLiveItemSlots{Status: spellTimerLiveItemsValid},
		}}
		sess, _ := buildR353TestEquipmentSession(
			w, h, narrowPanel, spellTimerFakeRasterizer{}, true,
			nil, ally, spellTimerEquipUnknownRows, [5]int{0, -1, -1, -1, -1}, catalog,
		)
		sess.renderAndShowCurrentEquipmentOverlays()

		rightOv, ok := sess.equip.blocks[spellTimerEquipBlockRight].overlay.(*r352MovableFakeOverlay)
		if !ok || rightOv == nil {
			t.Fatalf("右侧个人浮层未创建")
		}
		_, shows1, _, _, _, _, frame1 := rightOv.State()
		if frame1 == nil || frame1.Width != 28 {
			t.Fatalf("右侧贴边首帧预期宽 28，实际 frame=%+v", frame1)
		}

		sess.mu.Lock()
		sess.layout.panel = safePanel
		sess.mu.Unlock()
		if !sess.moveEquipmentOverlaysToPanel(safePanel) {
			t.Fatalf("右侧移回安全区应触发装备浮层更新")
		}
		_, shows2, _, _, _, _, frame2 := rightOv.State()
		if shows2 <= shows1 || frame2 == nil || frame2.Width != 34 {
			t.Fatalf("右侧移回 cx=640 须重排恢复宽 34: shows %d->%d frame=%+v", shows1, shows2, frame2)
		}

		sess.mu.Lock()
		renderBefore := sess.equip.renderCount
		shiftPanel := safePanel
		shiftPanel.cx -= 20
		sess.layout.panel = shiftPanel
		sess.mu.Unlock()
		_, showsBeforeShift, movesBeforeShift, _, _, posBeforeShift, _ := rightOv.State()
		if !sess.moveEquipmentOverlaysToPanel(shiftPanel) {
			t.Fatalf("右侧安全区平移应返回 true")
		}
		_, showsAfterShift, movesAfterShift, _, _, posAfterShift, _ := rightOv.State()
		sess.mu.Lock()
		renderAfter := sess.equip.renderCount
		sess.mu.Unlock()
		if showsAfterShift != showsBeforeShift || movesAfterShift != movesBeforeShift+1 || renderAfter != renderBefore {
			t.Fatalf("右侧正常平移应保持快路径零重画: shows %d->%d moves %d->%d render %d->%d",
				showsBeforeShift, showsAfterShift, movesBeforeShift, movesAfterShift, renderBefore, renderAfter)
		}
		if posAfterShift.X-posBeforeShift.X != -20 || posAfterShift.Y != posBeforeShift.Y {
			t.Fatalf("右侧正常平移坐标偏移错误: before=%v after=%v", posBeforeShift, posAfterShift)
		}
	})

	// 3. 差值省略与缩字恢复：行数未少但因边缘窄化省略差值或缩小字号，Move 回安全区必须重排恢复，恢复后平移仍走快路径。
	t.Run("diff_omitted_and_font_shrunk_session_move_recovery", func(t *testing.T) {
		rast := r352BoldWidthMockRasterizer{}
		isGreen := func(r, g, b, a uint8) bool {
			return a == 255 && r == spellTimerEquipColorDiffPos.R && g == spellTimerEquipColorDiffPos.G && b == spellTimerEquipColorDiffPos.B
		}
		enemy := []spellTimerLivePlayer{{
			ChampionName: "Darius", ChampionKey: "Darius", Team: "ORDER", RiotID: "L0#1",
			ItemSlots: spellTimerLiveItemSlots{Status: spellTimerLiveItemsValid, Len: 1, Inline: [spellTimerLiveInlineItemCap]spellTimerLiveItemSlot{{ItemID: 1001, Count: 1, HasCount: true}}},
		}}
		ally := []spellTimerLivePlayer{{
			ChampionName: "Garen", ChampionKey: "Garen", Team: "CHAOS", RiotID: "R0#1",
			ItemSlots: spellTimerLiveItemSlots{Status: spellTimerLiveItemsValid, Len: 1, Inline: [spellTimerLiveInlineItemCap]spellTimerLiveItemSlot{{ItemID: 1002, Count: 1, HasCount: true}}},
		}}

		// 3a) 差值省略：cx=1365 使左列 outerX=1202，可用宽 76px，行数仍为 1 但省掉 (+560)。
		{
			omitPanel := spellTimerPanel{cx: 1365, line: spellTimerLineY * s, s: s}
			sess, _ := buildR353TestEquipmentSession(
				w, h, omitPanel, rast, true,
				enemy, ally, [5]int{0, -1, -1, -1, -1}, [5]int{0, -1, -1, -1, -1}, catalog,
			)
			sess.renderAndShowCurrentEquipmentOverlays()

			if !sess.equip.blocks[spellTimerEquipBlockLeft].clipped {
				t.Fatal("边缘缩排必须标记重排，不能仅按行数判断")
			}
			leftOv := sess.equip.blocks[spellTimerEquipBlockLeft].overlay.(*r352MovableFakeOverlay)
			_, shows1, _, _, _, _, frame1 := leftOv.State()
			if frame1 == nil || len(frame1.Cards) != 1 || countMatchingPixels(frame1, frame1.Cards[0].Rect, isGreen) != 0 {
				t.Fatalf("省差值边缘首帧预期 1 行且无绿色差值像素: frame=%+v", frame1)
			}

			sess.mu.Lock()
			sess.layout.panel = safePanel
			sess.mu.Unlock()
			if !sess.moveEquipmentOverlaysToPanel(safePanel) {
				t.Fatalf("省差值移回安全区应触发更新")
			}
			_, shows2, _, _, _, _, frame2 := leftOv.State()
			if shows2 <= shows1 || frame2 == nil || countMatchingPixels(frame2, frame2.Cards[0].Rect, isGreen) == 0 {
				t.Fatalf("省差值移回安全区须重排恢复绿色差值: shows %d->%d frame=%+v", shows1, shows2, frame2)
			}

			// 恢复后安全区平移：保持快路径。
			sess.mu.Lock()
			renderBefore := sess.equip.renderCount
			shiftPanel := safePanel
			shiftPanel.cx += 15
			sess.layout.panel = shiftPanel
			sess.mu.Unlock()
			_, showsBefore, movesBefore, _, _, _, _ := leftOv.State()
			if !sess.moveEquipmentOverlaysToPanel(shiftPanel) {
				t.Fatalf("恢复后正常平移应返回 true")
			}
			_, showsAfter, movesAfter, _, _, _, _ := leftOv.State()
			sess.mu.Lock()
			renderAfter := sess.equip.renderCount
			sess.mu.Unlock()
			if showsAfter != showsBefore || movesAfter != movesBefore+1 || renderAfter != renderBefore {
				t.Fatalf("省差值恢复后平移应保持快路径: shows %d->%d moves %d->%d render %d->%d",
					showsBefore, showsAfter, movesBefore, movesAfter, renderBefore, renderAfter)
			}
		}

		// 3b) 缩字降级（行数未少且差值仍在，但字号从 baseFontPx 缩小）：
		// 使用 1600x900 s=0.9（baseFontPx=13 > minFontPx=9），找一个使左列保留差值但发生缩字的贴边位置。
		{
			// 确保左右总额和右侧个人块在安全位置均未被裁剪。
			const w, h, shrinkS = 1600, 900, 0.9
			safeShrink := spellTimerPanel{cx: w / 2, line: spellTimerLineY * shrinkS, s: shrinkS}
			rowsL := [5]spellTimerEquipmentValue{{Gold: 3189, Valid: true}}
			rowsR := [5]spellTimerEquipmentValue{{Gold: 2629, Valid: true}}
			diffs := computeSpellTimerEquipRowDiffs(rowsL, rowsR)
			safeLayout := computeSpellTimerEquipmentPersonalLayout(safeShrink, true, w, h, rowsL, diffs, rast)
			// 令可用宽比安全区宽度略窄（约缩减 12px），使金额+差值仍可放下但字号必须缩小。
			targetAvail := safeLayout.colW - 12
			edgeMargin := spellTimerEquipEdgeMarginPx(shrinkS)
			wantOuterX := (w - edgeMargin) - targetAvail
			shrinkPanel := spellTimerPanel{cx: float64(wantOuterX) + 327.0*shrinkS, line: spellTimerLineY * shrinkS, s: shrinkS}
			shrinkLayout := computeSpellTimerEquipmentPersonalLayout(shrinkPanel, true, w, h, rowsL, diffs, rast)
			if shrinkLayout.count != 1 || !shrinkLayout.items[0].hasDiff || shrinkLayout.items[0].fontPx >= safeLayout.items[0].fontPx {
				t.Fatalf("缩字构造前置条件不满足: shrink=(count=%d hasDiff=%v font=%d) safeFont=%d",
					shrinkLayout.count, shrinkLayout.items[0].hasDiff, shrinkLayout.items[0].fontPx, safeLayout.items[0].fontPx)
			}

			sess, _ := buildR353TestEquipmentSession(
				w, h, shrinkPanel, rast, true,
				enemy, ally, [5]int{0, -1, -1, -1, -1}, [5]int{0, -1, -1, -1, -1}, catalog,
			)
			sess.renderAndShowCurrentEquipmentOverlays()

			if !sess.equip.blocks[spellTimerEquipBlockLeft].clipped {
				t.Fatal("边缘缩排必须标记重排，不能仅按行数判断")
			}
			leftOv := sess.equip.blocks[spellTimerEquipBlockLeft].overlay.(*r352MovableFakeOverlay)
			_, shows1, _, _, _, _, frame1 := leftOv.State()
			if frame1 == nil || frame1.Width >= safeLayout.colW {
				t.Fatalf("缩字首帧预期宽度小于安全区宽 %d，实际 frame=%+v", safeLayout.colW, frame1)
			}

			sess.mu.Lock()
			sess.layout.panel = safeShrink
			sess.mu.Unlock()
			if !sess.moveEquipmentOverlaysToPanel(safeShrink) {
				t.Fatalf("缩字移回安全区应触发更新")
			}
			_, shows2, _, _, _, _, frame2 := leftOv.State()
			if shows2 <= shows1 || frame2 == nil || frame2.Width != safeLayout.colW {
				t.Fatalf("缩字移回安全区须重排恢复原宽 %d: shows %d->%d frame=%+v", safeLayout.colW, shows1, shows2, frame2)
			}
			refSafe := renderSpellTimerEquipmentPersonalStateless(true, safeShrink, w, h, spellTimerEquipmentTeamBlue, rowsL, rowsR, rast)
			if !bytes.Equal(frame2.BGRA, refSafe.BGRA) {
				t.Fatalf("缩字移回安全区后 BGRA 与无状态渲染不一致")
			}

			// 恢复后安全区平移：保持快路径。
			sess.mu.Lock()
			renderBefore := sess.equip.renderCount
			shiftPanel := safeShrink
			shiftPanel.cx += 10
			sess.layout.panel = shiftPanel
			sess.mu.Unlock()
			_, showsBefore, movesBefore, _, _, _, _ := leftOv.State()
			if !sess.moveEquipmentOverlaysToPanel(shiftPanel) {
				t.Fatalf("缩字恢复后正常平移应返回 true")
			}
			_, showsAfter, movesAfter, _, _, _, _ := leftOv.State()
			sess.mu.Lock()
			renderAfter := sess.equip.renderCount
			sess.mu.Unlock()
			if showsAfter != showsBefore || movesAfter != movesBefore+1 || renderAfter != renderBefore {
				t.Fatalf("缩字恢复后平移应保持快路径: shows %d->%d moves %d->%d render %d->%d",
					showsBefore, showsAfter, movesBefore, movesAfter, renderBefore, renderAfter)
			}
		}
	})
}
