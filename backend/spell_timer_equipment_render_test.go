package main

import (
	"bytes"
	"image"
	"math"
	"sync"
	"testing"
)

func makeR352SampleEquipmentInput(swapped bool) spellTimerEquipmentInput {
	leftTeam := spellTimerEquipmentTeamBlue
	rightTeam := spellTimerEquipmentTeamRed
	if swapped {
		leftTeam, rightTeam = rightTeam, leftTeam
	}
	return spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  leftTeam,
			Total: spellTimerEquipmentValue{Gold: 68450, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 14200, Valid: true},
				{Gold: 12850, Valid: true},
				{Gold: 15900, Valid: true},
				{Gold: 16300, Valid: true},
				{Gold: 9200, Valid: true},
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  rightTeam,
			Total: spellTimerEquipmentValue{Gold: 64100, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 13100, Valid: true},
				{Gold: 12400, Valid: true},
				{Gold: 14800, Valid: true},
				{Gold: 15200, Valid: true},
				{Gold: 8600, Valid: true},
			},
		},
	}
}

func assertEquipmentResultMatchesStateless(t *testing.T, label string, got, ref spellTimerEquipmentRenderResult) {
	t.Helper()
	check := func(name string, g, r spellTimerEquipmentSideRender) {
		t.Helper()
		if (g.Frame == nil) != (r.Frame == nil) {
			t.Fatalf("%s (%s): frame nil mismatch got=%v want=%v", label, name, g.Frame != nil, r.Frame != nil)
		}
		if g.Frame == nil {
			return
		}
		if g.Frame.Rect != r.Frame.Rect {
			t.Fatalf("%s (%s): rect = %v, want %v", label, name, g.Frame.Rect, r.Frame.Rect)
		}
		if len(g.Frame.Cards) != len(r.Frame.Cards) {
			t.Fatalf("%s (%s): cards len = %d, want %d", label, name, len(g.Frame.Cards), len(r.Frame.Cards))
		}
		for i := range r.Frame.Cards {
			if g.Frame.Cards[i] != r.Frame.Cards[i] {
				t.Fatalf("%s (%s): card[%d] = %+v, want %+v", label, name, i, g.Frame.Cards[i], r.Frame.Cards[i])
			}
		}
		if !bytes.Equal(g.Frame.BGRA, r.Frame.BGRA) {
			t.Fatalf("%s (%s): BGRA pixels differ from stateless render", label, name)
		}
	}
	check("left", got.Left, ref.Left)
	check("right", got.Right, ref.Right)
	check("leftTotal", got.LeftTotal, ref.LeftTotal)
	check("rightTotal", got.RightTotal, ref.RightTotal)
}

func TestSpellTimerEquipmentRenderFormatGold(t *testing.T) {
	cases := []struct {
		gold int
		want string
	}{
		{0, "0"},
		{50, "50"},
		{350, "350"},
		{1000, "1,000"},
		{15450, "15,450"},
		{68450, "68,450"},
		{123450, "123,450"},
		{1234567, "1,234,567"},
	}
	for _, tc := range cases {
		if got := formatSpellTimerEquipmentGold(tc.gold); got != tc.want {
			t.Fatalf("formatSpellTimerEquipmentGold(%d) = %q, want %q", tc.gold, got, tc.want)
		}
	}
}

// TestSpellTimerEquipmentRenderInBoardScreenshotCoords 按 2000×1250 实图坐标验证四块独立内嵌帧：
//   - 左右七格装备栏 x=716..991 / 1341..1616，首行图标 y=390..427，行距 +87.5；
//   - 个人胶囊外端对齐：左胶囊左边界 cx-327u（≈716）、右胶囊右边界 cx+710u（≈1616），允许取整 1px；
//   - 队色细条镜像分布（左列靠左、右列靠右），金额暖金、同行差值正绿/负红/零中性，y=line+(26.4+100.8*row)*s 不盖装备和分隔线；
//   - 顶部合计居中在 ±678u、y=line-41.6u，宽 ≤ 140u，避开 x=490 / 1500 资源区，含金色钱币与队色数字且不加差值。
func TestSpellTimerEquipmentRenderInBoardScreenshotCoords(t *testing.T) {
	const w, h = 2000, 1250
	s := float64(h) / spellTimerRefH
	panel := spellTimerPanel{cx: 1000.0, line: 352.8, s: s}
	rast := spellTimerFakeRasterizer{}

	isGoldText := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerColorMaybe.R && g == spellTimerColorMaybe.G && b == spellTimerColorMaybe.B
	}
	isDiffGreen := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffPos.R && g == spellTimerEquipColorDiffPos.G && b == spellTimerEquipColorDiffPos.B
	}
	isDiffRed := func(r, g, b, a uint8) bool {
		return a == 255 && r == spellTimerEquipColorDiffNeg.R && g == spellTimerEquipColorDiffNeg.G && b == spellTimerEquipColorDiffNeg.B
	}
	isCoinGold := func(r, g, b, a uint8) bool {
		return a > 200 && int(r) >= 200 && int(g) >= 145 && int(b) <= 210 && int(r) > int(b)+50
	}
	isBlue := func(r, g, b, a uint8) bool { return a > 200 && int(b) > int(r)+100 }
	isRed := func(r, g, b, a uint8) bool { return a > 200 && int(r) > int(b)+80 && int(r) > int(g)+80 }

	for _, swapped := range []bool{false, true} {
		input := makeR352SampleEquipmentInput(swapped)
		renderer := newSpellTimerEquipmentRenderer()
		got := renderer.Render(panel, w, h, input, rast)
		ref := renderSpellTimerEquipmentOverlay(panel, w, h, input, rast)
		assertEquipmentResultMatchesStateless(t, "screenshot-2000x1250", got, ref)

		if got.Left.Frame == nil || got.Right.Frame == nil || got.LeftTotal.Frame == nil || got.RightTotal.Frame == nil {
			t.Fatalf("swapped=%v: expected all 4 frames rendered", swapped)
		}
		if got.Left.Reused || got.Right.Reused || got.LeftTotal.Reused || got.RightTotal.Reused ||
			got.Left.Moved || got.Right.Moved || got.LeftTotal.Moved || got.RightTotal.Moved {
			t.Fatalf("swapped=%v: first render must not report reused/moved", swapped)
		}

		// Left/Right 为纯个人窄列（仅 5 行），LeftTotal/RightTotal 各仅含 1 项总额。
		if len(got.Left.Frame.Cards) != 5 || len(got.Right.Frame.Cards) != 5 {
			t.Fatalf("swapped=%v: personal columns must have 5 cards, got left=%d right=%d", swapped, len(got.Left.Frame.Cards), len(got.Right.Frame.Cards))
		}
		if len(got.LeftTotal.Frame.Cards) != 1 || got.LeftTotal.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
			t.Fatalf("swapped=%v: leftTotal cards unexpected: %+v", swapped, got.LeftTotal.Frame.Cards)
		}
		if len(got.RightTotal.Frame.Cards) != 1 || got.RightTotal.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
			t.Fatalf("swapped=%v: rightTotal cards unexpected: %+v", swapped, got.RightTotal.Frame.Cards)
		}

		// 四块独立帧两两不重叠。
		rects := []image.Rectangle{
			got.Left.Frame.Rect,
			got.Right.Frame.Rect,
			got.LeftTotal.Frame.Rect,
			got.RightTotal.Frame.Rect,
		}
		for i := 0; i < len(rects); i++ {
			for j := i + 1; j < len(rects); j++ {
				if rects[i].Overlaps(rects[j]) {
					t.Fatalf("swapped=%v: frame[%d]=%v overlaps frame[%d]=%v", swapped, i, rects[i], j, rects[j])
				}
			}
		}

		// 1. 核对左右个人列外端坐标：左胶囊左边界 cx-327u（≈716），右胶囊右边界 cx+710u（≈1616），允许取整 1px，且均在七格装备栏内。
		wantLeftMinX := int(math.Round(panel.cx - 327.0*s))
		wantRightMaxX := int(math.Round(panel.cx + 710.0*s))
		if math.Abs(float64(got.Left.Frame.Rect.Min.X-wantLeftMinX)) > 1.0 {
			t.Fatalf("swapped=%v: left personal Min.X=%d, want %d (±1px)", swapped, got.Left.Frame.Rect.Min.X, wantLeftMinX)
		}
		if math.Abs(float64(got.Right.Frame.Rect.Max.X-wantRightMaxX)) > 1.0 {
			t.Fatalf("swapped=%v: right personal Max.X=%d, want %d (±1px)", swapped, got.Right.Frame.Rect.Max.X, wantRightMaxX)
		}
		if got.Left.Frame.Rect.Min.X < 715 || got.Left.Frame.Rect.Max.X > 991 {
			t.Fatalf("swapped=%v: left personal rect %v escapes 7-slot item bar [716,991]", swapped, got.Left.Frame.Rect)
		}
		if got.Right.Frame.Rect.Min.X < 1341 || got.Right.Frame.Rect.Max.X > 1617 {
			t.Fatalf("swapped=%v: right personal rect %v escapes 7-slot item bar [1341,1616]", swapped, got.Right.Frame.Rect)
		}

		// 2. 核对每行个人胶囊垂直坐标：位于每行分隔线与装备图标上方空隙内，保留间距、不盖装备与分隔线。
		for row := 0; row < 5; row++ {
			lc := got.Left.Frame.Cards[row]
			rc := got.Right.Frame.Cards[row]
			if lc.Row != row || rc.Row != row {
				t.Fatalf("swapped=%v: row %d card mismatch: left=%d right=%d", swapped, row, lc.Row, rc.Row)
			}
			if lc.Rect.Min.X != got.Left.Frame.Rect.Min.X || rc.Rect.Max.X != got.Right.Frame.Rect.Max.X {
				t.Fatalf("swapped=%v: row %d outer edge not aligned: left=%v right=%v", swapped, row, lc.Rect, rc.Rect)
			}
			if lc.Rect.Min.Y != rc.Rect.Min.Y || lc.Rect.Max.Y != rc.Rect.Max.Y {
				t.Fatalf("swapped=%v: row %d Y mismatch: left=%v right=%v", swapped, row, lc.Rect, rc.Rect)
			}
			wantCY := panel.line + (26.4+100.8*float64(row))*s
			gotCY := float64(lc.Rect.Min.Y+lc.Rect.Max.Y) / 2.0
			if math.Abs(gotCY-wantCY) > 1.0 {
				t.Fatalf("swapped=%v: row %d centerY=%.1f, want %.1f", swapped, row, gotCY, wantCY)
			}
			// 实图装备图标区：y = [390 + 87.5*row, 427 + 87.5*row]；行分隔线：y ≈ line + 87.5*row。
			dividerY := int(math.Round(panel.line + 87.5*float64(row)))
			itemTopY := int(math.Round(390.0 + 87.5*float64(row)))
			itemBotY := int(math.Round(427.0 + 87.5*float64(row)))
			if lc.Rect.Min.Y <= dividerY+2 {
				t.Fatalf("swapped=%v: row %d pill top %d touches divider %d", swapped, row, lc.Rect.Min.Y, dividerY)
			}
			if lc.Rect.Max.Y >= itemTopY-1 {
				t.Fatalf("swapped=%v: row %d pill bottom %d touches item icon top %d", swapped, row, lc.Rect.Max.Y, itemTopY)
			}
			itemRectL := image.Rect(716, itemTopY, 991, itemBotY)
			itemRectR := image.Rect(1341, itemTopY, 1616, itemBotY)
			if lc.Rect.Overlaps(itemRectL) || rc.Rect.Overlaps(itemRectR) {
				t.Fatalf("swapped=%v: row %d pill overlaps item icons", swapped, row)
			}
		}

		// 3. 核对顶部合计坐标：中心 ±678u（约 411 / 1589），y = line - 41.6u（约 317），宽 ≤ 140u，避开 x=490 / 1500 资源区。
		ltRect := got.LeftTotal.Frame.Rect
		rtRect := got.RightTotal.Frame.Rect
		ltCX := float64(ltRect.Min.X+ltRect.Max.X) / 2.0
		rtCX := float64(rtRect.Min.X+rtRect.Max.X) / 2.0
		ltCY := float64(ltRect.Min.Y+ltRect.Max.Y) / 2.0
		rtCY := float64(rtRect.Min.Y+rtRect.Max.Y) / 2.0
		if math.Abs(ltCX-411.5) > 1.5 || math.Abs(rtCX-1588.5) > 1.5 {
			t.Fatalf("swapped=%v: total centerX got left=%.1f right=%.1f, want ~411.5/~1588.5", swapped, ltCX, rtCX)
		}
		if math.Abs(ltCY-316.7) > 1.5 || math.Abs(rtCY-316.7) > 1.5 {
			t.Fatalf("swapped=%v: total centerY got left=%.1f right=%.1f, want ~316.7", swapped, ltCY, rtCY)
		}
		maxTotalPx := int(math.Floor(spellTimerEquipTotalMaxWidthU * s))
		if ltRect.Dx() > maxTotalPx || rtRect.Dx() > maxTotalPx {
			t.Fatalf("swapped=%v: total width exceeds 140u (%dpx): left=%d right=%d", swapped, maxTotalPx, ltRect.Dx(), rtRect.Dx())
		}
		if ltRect.Max.X >= 490 {
			t.Fatalf("swapped=%v: leftTotal %v intrudes into resource area x>=490", swapped, ltRect)
		}
		if rtRect.Min.X <= 1500 {
			t.Fatalf("swapped=%v: rightTotal %v intrudes into resource area x<=1500", swapped, rtRect)
		}
		if ltRect.Max.Y >= int(math.Round(panel.line)) || rtRect.Max.Y >= int(math.Round(panel.line)) {
			t.Fatalf("swapped=%v: totals must stay above gold line %.1f: left=%v right=%v", swapped, panel.line, ltRect, rtRect)
		}

		// 4. 视觉配色与镜像队色断言：个人为暖金数字 + 正绿/负红差值 + 外端镜像队色细条；顶部合计为小金色钱币 + 队色数字且无差值绿色。
		lRow0 := got.Left.Frame.Cards[0].Rect
		rRow0 := got.Right.Frame.Cards[0].Rect
		if countMatchingPixels(got.Left.Frame, lRow0, isGoldText) == 0 {
			t.Fatalf("swapped=%v: missing warm-gold digits on left personal row 0", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rRow0, isGoldText) == 0 {
			t.Fatalf("swapped=%v: missing warm-gold digits on right personal row 0", swapped)
		}
		// 样例数据中左列每行均大于右列，因此左列应呈正绿差值、右列呈负红差值。
		if countMatchingPixels(got.Left.Frame, lRow0, isDiffGreen) == 0 {
			t.Fatalf("swapped=%v: missing positive green diff on left personal row 0", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rRow0, isDiffRed) == 0 {
			t.Fatalf("swapped=%v: missing negative red diff on right personal row 0", swapped)
		}
		// 镜像队色细条：左列只在左外端 10px 内出现队色条，右列只在右外端 10px 内出现队色条。
		leftTeamMatch, rightTeamMatch := isBlue, isRed
		if swapped {
			leftTeamMatch, rightTeamMatch = isRed, isBlue
		}
		leftOuterStrip := image.Rect(lRow0.Min.X, lRow0.Min.Y, lRow0.Min.X+10, lRow0.Max.Y)
		leftInnerStrip := image.Rect(lRow0.Max.X-10, lRow0.Min.Y, lRow0.Max.X, lRow0.Max.Y)
		rightOuterStrip := image.Rect(rRow0.Max.X-10, rRow0.Min.Y, rRow0.Max.X, rRow0.Max.Y)
		rightInnerStrip := image.Rect(rRow0.Min.X, rRow0.Min.Y, rRow0.Min.X+10, rRow0.Max.Y)
		if countMatchingPixels(got.Left.Frame, leftOuterStrip, leftTeamMatch) == 0 {
			t.Fatalf("swapped=%v: missing outer-left team accent on left personal pill", swapped)
		}
		if countMatchingPixels(got.Left.Frame, leftInnerStrip, leftTeamMatch) != 0 {
			t.Fatalf("swapped=%v: unexpected inner-right team accent on left personal pill", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rightOuterStrip, rightTeamMatch) == 0 {
			t.Fatalf("swapped=%v: missing outer-right team accent on right personal pill", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rightInnerStrip, rightTeamMatch) != 0 {
			t.Fatalf("swapped=%v: unexpected inner-left team accent on right personal pill", swapped)
		}
		if countMatchingPixels(got.LeftTotal.Frame, ltRect, isCoinGold) == 0 {
			t.Fatalf("swapped=%v: missing gold coin pixels on leftTotal", swapped)
		}
		if countMatchingPixels(got.RightTotal.Frame, rtRect, isCoinGold) == 0 {
			t.Fatalf("swapped=%v: missing gold coin pixels on rightTotal", swapped)
		}
		if countMatchingPixels(got.LeftTotal.Frame, ltRect, leftTeamMatch) == 0 {
			t.Fatalf("swapped=%v: missing team-colored digits on leftTotal", swapped)
		}
		if countMatchingPixels(got.RightTotal.Frame, rtRect, rightTeamMatch) == 0 {
			t.Fatalf("swapped=%v: missing team-colored digits on rightTotal", swapped)
		}
		// 总额不加差值：不应出现正绿差值像素。
		if countMatchingPixels(got.LeftTotal.Frame, ltRect, isDiffGreen) != 0 || countMatchingPixels(got.RightTotal.Frame, rtRect, isDiffGreen) != 0 {
			t.Fatalf("swapped=%v: totals must not render diff text", swapped)
		}
	}
}

func TestSpellTimerEquipmentRenderMissingAndZeroSemantics(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	rast := spellTimerFakeRasterizer{}

	// 1. 合法 0 与缺失区分；负值防御性视为缺失；仅总额有值时只出 Total 帧不出个人列；总额缺失时只出个人列。
	input := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 0, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 0, Valid: true},    // 合法 0
				{Gold: 0, Valid: false},   // 缺失
				{Gold: -100, Valid: true}, // 非法负值，隐藏
				{Gold: 3250, Valid: true}, // 正常值
				{Valid: false},            // 缺失
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 42000, Valid: true}, // 仅总额有效，5 行全缺失
		},
	}

	res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, input, rast)
	if res.Left.Frame == nil || len(res.Left.Frame.Cards) != 2 {
		t.Fatalf("left personal cards = %+v, want 2 (row0 + row3)", res.Left.Frame)
	}
	if res.Left.Frame.Cards[0].Row != 0 || res.Left.Frame.Cards[1].Row != 3 {
		t.Fatalf("unexpected left personal rows: %+v", res.Left.Frame.Cards)
	}
	if res.LeftTotal.Frame == nil || len(res.LeftTotal.Frame.Cards) != 1 || res.LeftTotal.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
		t.Fatalf("leftTotal should render valid 0 total: %+v", res.LeftTotal.Frame)
	}
	if res.Right.Frame != nil {
		t.Fatalf("right personal should be nil when all 5 rows missing: %+v", res.Right.Frame)
	}
	if res.RightTotal.Frame == nil || len(res.RightTotal.Frame.Cards) != 1 || res.RightTotal.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
		t.Fatalf("rightTotal should render team total independently: %+v", res.RightTotal.Frame)
	}

	// 2. 全缺失四块全部返回 nil。
	emptyRes := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, spellTimerEquipmentInput{}, rast)
	if emptyRes.Left.Frame != nil || emptyRes.Right.Frame != nil || emptyRes.LeftTotal.Frame != nil || emptyRes.RightTotal.Frame != nil {
		t.Fatalf("expected all nil frames when all values missing")
	}

	// 3. 总额缺失但部分个人行有效：只渲染有效个人行，总额帧为 nil。
	partial := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team: spellTimerEquipmentTeamBlue,
			Rows: [5]spellTimerEquipmentValue{
				{Valid: false},
				{Gold: 4500, Valid: true},
			},
		},
	}
	partialRes := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, partial, rast)
	if partialRes.Left.Frame == nil || len(partialRes.Left.Frame.Cards) != 1 || partialRes.Left.Frame.Cards[0].Row != 1 {
		t.Fatalf("expected only row 1 when total missing, got %+v", partialRes.Left.Frame)
	}
	if partialRes.LeftTotal.Frame != nil || partialRes.Right.Frame != nil || partialRes.RightTotal.Frame != nil {
		t.Fatalf("expected other 3 frames nil")
	}
}

// TestSpellTimerEquipmentRenderInBoardResolutionsAndNarrowScreens 验证 720p/1080p/1250p/1440p/4K 以及
// 16:10、4:3、5:4 窄屏下四块内嵌金额全部可见、不越屏、不盖装备与资源区、且与 1/2 列计时卡严格零重叠。
func TestSpellTimerEquipmentRenderInBoardResolutionsAndNarrowScreens(t *testing.T) {
	resolutions := []struct {
		name string
		w, h int
	}{
		{"720p", 1280, 720},
		{"1080p", 1920, 1080},
		{"1250p_screenshot", 2000, 1250},
		{"1440p", 2560, 1440},
		{"4K", 3840, 2160},
		{"16_10_2560x1600", 2560, 1600},
		{"4_3_1600x1200", 1600, 1200},
		{"5_4_1280x1024", 1280, 1024},
	}

	oneColCards := []spellTimerRowCard{
		{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling, Earliest: 300, Latest: 300, Remaining: 120}}},
		{Row: 4, Spells: []spellTimerSpellView{{Key: "SummonerDot", State: spellTimerCooling, Earliest: 250, Latest: 250, Remaining: 90}}},
	}
	twoColCards := []spellTimerRowCard{
		{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", State: spellTimerCooling, Earliest: 300, Latest: 300, Remaining: 120},
				{Key: "SummonerTeleport", State: spellTimerMaybe, Earliest: 400, Latest: 450, Remaining: 40},
				{Key: spellTimerKeyUltimate, State: spellTimerCooling, Earliest: 260, Latest: 260, Remaining: 80},
				{Key: spellTimerKeyQuestTeleport, State: spellTimerCooling, Earliest: 500, Latest: 500, Remaining: 180},
			},
		},
		{
			Row: 2,
			Spells: []spellTimerSpellView{
				{Key: "SummonerHeal", State: spellTimerCooling, Earliest: 320, Latest: 320, Remaining: 100},
				{Key: spellTimerKeyUltimate, State: spellTimerMaybe, Earliest: 280, Latest: 310, Remaining: 30},
			},
		},
	}

	rast := spellTimerFakeRasterizer{}
	input := makeR352SampleEquipmentInput(false)

	for _, res := range resolutions {
		s := float64(res.h) / spellTimerRefH
		panel := spellTimerPanel{
			cx:   float64(res.w) / 2,
			line: spellTimerLineY * s,
			s:    s,
		}
		equip := renderSpellTimerEquipmentOverlay(panel, res.w, res.h, input, rast)
		if equip.Left.Frame == nil || equip.Right.Frame == nil || equip.LeftTotal.Frame == nil || equip.RightTotal.Frame == nil {
			t.Fatalf("%s: expected all 4 in-board frames visible (left=%v right=%v lt=%v rt=%v)",
				res.name, equip.Left.Frame != nil, equip.Right.Frame != nil, equip.LeftTotal.Frame != nil, equip.RightTotal.Frame != nil)
		}

		screen := image.Rect(0, 0, res.w, res.h)
		allRects := []image.Rectangle{
			equip.Left.Frame.Rect,
			equip.Right.Frame.Rect,
			equip.LeftTotal.Frame.Rect,
			equip.RightTotal.Frame.Rect,
		}
		for idx, rc := range allRects {
			if !rc.In(screen) {
				t.Fatalf("%s: frame[%d]=%v out of screen %v", res.name, idx, rc, screen)
			}
		}

		// 顶部总额宽度严格 ≤ 140u 且避开中央资源区（按 2000×1250 实图比例换算：左 x>=490 即 cx-587.5u，右 x<=1500 即 cx+576u）。
		maxTotalPx := int(math.Floor(spellTimerEquipTotalMaxWidthU * s))
		if equip.LeftTotal.Frame.Width > maxTotalPx || equip.RightTotal.Frame.Width > maxTotalPx {
			t.Fatalf("%s: total width exceeds 140u (%dpx): left=%d right=%d",
				res.name, maxTotalPx, equip.LeftTotal.Frame.Width, equip.RightTotal.Frame.Width)
		}
		leftResStart := int(math.Round(panel.cx - 587.5*s))
		rightResEnd := int(math.Round(panel.cx + 576.0*s))
		if equip.LeftTotal.Frame.Rect.Max.X >= leftResStart {
			t.Fatalf("%s: leftTotal %v overlaps resource area x>=%d", res.name, equip.LeftTotal.Frame.Rect, leftResStart)
		}
		if equip.RightTotal.Frame.Rect.Min.X <= rightResEnd {
			t.Fatalf("%s: rightTotal %v overlaps resource area x<=%d", res.name, equip.RightTotal.Frame.Rect, rightResEnd)
		}

		// 个人每行严格在分隔线与装备图标之间（装备图标上沿为 line + 42.85u*s）。
		for row := 0; row < 5; row++ {
			dividerY := int(math.Round(panel.line + spellTimerRowPitch*float64(row)*s))
			itemTopY := int(math.Round(panel.line + (42.85+spellTimerRowPitch*float64(row))*s))
			rc := equip.Left.Frame.Cards[row].Rect
			if rc.Min.Y <= dividerY || rc.Max.Y >= itemTopY {
				t.Fatalf("%s: row %d pill %v intrudes divider(%d) or itemTop(%d)", res.name, row, rc, dividerY, itemTopY)
			}
		}

		// 在未触发计时卡内收的 16:10 及更宽真实分辨率下，验证四块内嵌金额与 1/2 列计时卡均 0 重叠（内嵌于记分板内，计时卡在外侧）。
		if res.w*10 >= res.h*16 {
			for _, enemyLeft := range []bool{false, true} {
				for _, cards := range [][]spellTimerRowCard{oneColCards, twoColCards} {
					for _, tr := range computeSpellTimerCardRects(panel, enemyLeft, res.w, res.h, cards) {
						for idx, rc := range allRects {
							if rc.Overlaps(tr.Rect) {
								t.Fatalf("%s enemyLeft=%v: equip frame[%d]=%v overlaps timer card %v", res.name, enemyLeft, idx, rc, tr.Rect)
							}
						}
					}
				}
			}
		}
	}
}

// TestSpellTimerEquipmentRenderLongGoldNoTruncation 验证常规与超长金额不截断、不越 140u 上限，极端超宽金额自动隐藏。
func TestSpellTimerEquipmentRenderLongGoldNoTruncation(t *testing.T) {
	const w, h = 2000, 1250
	s := float64(h) / spellTimerRefH
	panel := spellTimerPanel{cx: 1000.0, line: 352.8, s: s}
	rast := spellTimerFakeRasterizer{}

	longGold := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 1234567, Valid: true}, // 9 字符长金额，应完整显示不截断且 ≤ 140u
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 123450, Valid: true},
				{Gold: 999999, Valid: true},
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 999999999999999999, Valid: true}, // 极端超长，超 140u 上限须隐藏不截断
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 999999999999999999, Valid: true},
			},
		},
	}

	res := renderSpellTimerEquipmentOverlay(panel, w, h, longGold, rast)
	maxTotalPx := int(math.Floor(spellTimerEquipTotalMaxWidthU * s))
	if res.LeftTotal.Frame == nil {
		t.Fatalf("long 7-digit total 1,234,567 should remain visible without truncation")
	}
	if res.LeftTotal.Frame.Width > maxTotalPx {
		t.Fatalf("leftTotal width %d exceeds 140u (%dpx)", res.LeftTotal.Frame.Width, maxTotalPx)
	}
	if res.LeftTotal.Frame.Rect.Max.X >= 490 {
		t.Fatalf("long leftTotal %v must still avoid x>=490 resource area", res.LeftTotal.Frame.Rect)
	}
	if res.Left.Frame == nil || len(res.Left.Frame.Cards) != 2 {
		t.Fatalf("long personal gold should remain visible: %+v", res.Left.Frame)
	}
	if res.RightTotal.Frame != nil {
		t.Fatalf("oversized total exceeding 140u even at min font must be hidden instead of truncated")
	}
}

// r352BoldWidthMockRasterizer 模拟 Windows GDI 粗体数字宽度（约 0.7× 字号宽，向上取整），
// 用于在 720p 与 1250p 下验证真实宽字形常规金额完整显示且超长金额不截断。
type r352BoldWidthMockRasterizer struct{}

func (r352BoldWidthMockRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	runes := len([]rune(text))
	if runes == 0 {
		return 0, 0
	}
	cw := int(math.Ceil(float64(style.SizePx) * 0.7))
	if cw < 4 {
		cw = 4
	}
	return runes * cw, style.SizePx
}

func (r r352BoldWidthMockRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	w, h := r.Measure(text, style)
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	alpha := make([]byte, w*h)
	runes := []rune(text)
	cw := w / len(runes)
	for i := range runes {
		if runes[i] == ' ' {
			continue
		}
		x0 := i*cw + 1
		x1 := (i+1)*cw - 1
		if x1 <= x0 {
			x0, x1 = i*cw, (i+1)*cw
		}
		for y := h / 5; y < h-h/5; y++ {
			for x := x0; x < x1; x++ {
				alpha[y*w+x] = 255
			}
		}
	}
	return alpha, w, h
}

// TestSpellTimerEquipmentRenderBoldMock720pAnd1250p 验证约 0.7 字号宽粗体 mock 下，
// 720p 与 1250p 常规金额完整显示、超长金额不截断（合纳则完整显示，超限自动隐藏），且不越 140u / 资源区边界。
func TestSpellTimerEquipmentRenderBoldMock720pAnd1250p(t *testing.T) {
	rast := r352BoldWidthMockRasterizer{}
	cases := []struct {
		name string
		w, h int
	}{
		{"720p", 1280, 720},
		{"1250p", 2000, 1250},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := float64(tc.h) / spellTimerRefH
			panel := spellTimerPanel{cx: float64(tc.w) / 2, line: spellTimerLineY * s, s: s}
			maxTotalPx := int(math.Floor(spellTimerEquipTotalMaxWidthU * s))
			leftResStart := int(math.Round(panel.cx - 587.5*s))
			rightResEnd := int(math.Round(panel.cx + 576.0*s))

			// 1. 常规金额（双方 5 行 + 队伍合计）：720p 与 1250p 均须完整可见，且文字完整落入各自胶囊可用区不截断。
			normalInput := makeR352SampleEquipmentInput(false)
			normalRes := renderSpellTimerEquipmentOverlay(panel, tc.w, tc.h, normalInput, rast)
			if normalRes.Left.Frame == nil || len(normalRes.Left.Frame.Cards) != 5 ||
				normalRes.Right.Frame == nil || len(normalRes.Right.Frame.Cards) != 5 ||
				normalRes.LeftTotal.Frame == nil || normalRes.RightTotal.Frame == nil {
				t.Fatalf("%s bold mock: expected all 4 blocks and 5 rows visible (L=%v R=%v LT=%v RT=%v)",
					tc.name, normalRes.Left.Frame != nil, normalRes.Right.Frame != nil,
					normalRes.LeftTotal.Frame != nil, normalRes.RightTotal.Frame != nil)
			}
			if normalRes.LeftTotal.Frame.Width > maxTotalPx || normalRes.RightTotal.Frame.Width > maxTotalPx {
				t.Fatalf("%s bold mock: normal total width exceeds 140u (%dpx): left=%d right=%d",
					tc.name, maxTotalPx, normalRes.LeftTotal.Frame.Width, normalRes.RightTotal.Frame.Width)
			}
			if normalRes.LeftTotal.Frame.Rect.Max.X >= leftResStart || normalRes.RightTotal.Frame.Rect.Min.X <= rightResEnd {
				t.Fatalf("%s bold mock: normal totals intrude resource area: left=%v(>=%d) right=%v(<=%d)",
					tc.name, normalRes.LeftTotal.Frame.Rect, leftResStart, normalRes.RightTotal.Frame.Rect, rightResEnd)
			}
			// 核验测得文字宽度严格不超出胶囊可用区（防止任何静默截断）。
			ltLayout := computeSpellTimerEquipmentTotalLayout(panel, true, tc.w, tc.h, normalInput.Left.Total, rast)
			if !ltLayout.valid || ltLayout.textW > ltLayout.textRect.Dx() {
				t.Fatalf("%s bold mock: left total truncated or invalid: valid=%v textW=%d avail=%d",
					tc.name, ltLayout.valid, ltLayout.textW, ltLayout.textRect.Dx())
			}
			lpDiffs := computeSpellTimerEquipRowDiffs(normalInput.Left.Rows, normalInput.Right.Rows)
			lpLayout := computeSpellTimerEquipmentPersonalLayout(panel, true, tc.w, tc.h, normalInput.Left.Rows, lpDiffs, rast)
			if lpLayout.count != 5 {
				t.Fatalf("%s bold mock: left personal count=%d want 5", tc.name, lpLayout.count)
			}
			for i := 0; i < lpLayout.count; i++ {
				if lpLayout.items[i].textW > lpLayout.items[i].textRect.Dx() {
					t.Fatalf("%s bold mock: left row %d truncated: textW=%d avail=%d",
						tc.name, i, lpLayout.items[i].textW, lpLayout.items[i].textRect.Dx())
				}
			}

			// 2. 超长金额：能完整容纳时（如 1250p 下的 7 位总额与个人 6 位金额）不得截断；
			// 超过 140u / 240u 上限即使缩至最小字号仍放不下时必须隐藏，绝不截断。
			longInput := spellTimerEquipmentInput{
				Left: spellTimerEquipmentColumn{
					Team:  spellTimerEquipmentTeamBlue,
					Total: spellTimerEquipmentValue{Gold: 1234567, Valid: true}, // 9 字符
					Rows: [5]spellTimerEquipmentValue{
						{Gold: 123450, Valid: true},
						{Gold: 999999, Valid: true},
					},
				},
				Right: spellTimerEquipmentColumn{
					Team:  spellTimerEquipmentTeamRed,
					Total: spellTimerEquipmentValue{Gold: 999999999999999999, Valid: true},
					Rows: [5]spellTimerEquipmentValue{
						{Gold: 999999999999999999, Valid: true},
					},
				},
			}
			longRes := renderSpellTimerEquipmentOverlay(panel, tc.w, tc.h, longInput, rast)
			if longRes.Left.Frame == nil || len(longRes.Left.Frame.Cards) != 2 {
				t.Fatalf("%s bold mock: 6-digit personal gold must stay visible without truncation", tc.name)
			}
			longLeftDiffs := computeSpellTimerEquipRowDiffs(longInput.Left.Rows, longInput.Right.Rows)
			longPersonalLayout := computeSpellTimerEquipmentPersonalLayout(panel, true, tc.w, tc.h, longInput.Left.Rows, longLeftDiffs, rast)
			for i := 0; i < longPersonalLayout.count; i++ {
				if longPersonalLayout.items[i].textW > longPersonalLayout.items[i].textRect.Dx() {
					t.Fatalf("%s bold mock: long personal row %d truncated: textW=%d avail=%d",
						tc.name, i, longPersonalLayout.items[i].textW, longPersonalLayout.items[i].textRect.Dx())
				}
			}
			longTotalLayout := computeSpellTimerEquipmentTotalLayout(panel, true, tc.w, tc.h, longInput.Left.Total, rast)
			if tc.h >= 1250 && !longTotalLayout.valid {
				t.Fatalf("%s bold mock: 7-digit total 1,234,567 should fit at 1250p without truncation", tc.name)
			}
			if longTotalLayout.valid {
				if longTotalLayout.textW > longTotalLayout.textRect.Dx() || longTotalLayout.rect.Dx() > maxTotalPx {
					t.Fatalf("%s bold mock: long total truncated or overflowed: textW=%d avail=%d width=%d max=%d",
						tc.name, longTotalLayout.textW, longTotalLayout.textRect.Dx(), longTotalLayout.rect.Dx(), maxTotalPx)
				}
			}
			if longRes.RightTotal.Frame != nil {
				t.Fatalf("%s bold mock: extreme oversized total exceeding 140u must hide instead of truncating", tc.name)
			}
			// 极端超长个人金额：若超出 240u 上限则隐藏（如 720p），若能完整容纳则不得截断（如 1250p）。
			if longRes.Right.Frame != nil {
				longRightDiffs := computeSpellTimerEquipRowDiffs(longInput.Right.Rows, longInput.Left.Rows)
				rightPersonalLayout := computeSpellTimerEquipmentPersonalLayout(panel, false, tc.w, tc.h, longInput.Right.Rows, longRightDiffs, rast)
				maxRowPx := int(math.Floor(spellTimerEquipRowMaxWidthU * s))
				for i := 0; i < rightPersonalLayout.count; i++ {
					if rightPersonalLayout.items[i].textW > rightPersonalLayout.items[i].textRect.Dx() || rightPersonalLayout.colW > maxRowPx {
						t.Fatalf("%s bold mock: extreme personal row %d truncated or overflowed: textW=%d avail=%d colW=%d max=%d",
							tc.name, i, rightPersonalLayout.items[i].textW, rightPersonalLayout.items[i].textRect.Dx(), rightPersonalLayout.colW, maxRowPx)
					}
				}
			}
		})
	}
}

// TestSpellTimerEquipmentRenderCompactBoundsNotFullScreen 验证四块各自为紧凑局部透明帧，不分配跨屏或跨空隙大图。
func TestSpellTimerEquipmentRenderCompactBoundsNotFullScreen(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, makeR352SampleEquipmentInput(false), spellTimerFakeRasterizer{})
	if res.Left.Frame == nil || res.Right.Frame == nil || res.LeftTotal.Frame == nil || res.RightTotal.Frame == nil {
		t.Fatalf("expected all 4 frames rendered")
	}
	fullArea := 2560 * 1440
	totalArea := res.Left.Frame.Width*res.Left.Frame.Height +
		res.Right.Frame.Width*res.Right.Frame.Height +
		res.LeftTotal.Frame.Width*res.LeftTotal.Frame.Height +
		res.RightTotal.Frame.Width*res.RightTotal.Frame.Height
	// 个人行含金额+差值后，四块合计面积仍应远小于全屏（< 5%），且各自严格不超单列宽度上限。
	if totalArea*20 >= fullArea {
		t.Fatalf("combined 4 overlay frames too large: %d px vs full %d px", totalArea, fullArea)
	}
	if res.Left.Frame.Width > int(spellTimerEquipRowMaxWidthU) || res.Right.Frame.Width > int(spellTimerEquipRowMaxWidthU) {
		t.Fatalf("personal frames exceed max width %d: left=%d right=%d",
			int(spellTimerEquipRowMaxWidthU), res.Left.Frame.Width, res.Right.Frame.Width)
	}
	if res.LeftTotal.Frame.Width > int(spellTimerEquipTotalMaxWidthU) || res.RightTotal.Frame.Width > int(spellTimerEquipTotalMaxWidthU) {
		t.Fatalf("total frames exceed max width %d: left=%d right=%d",
			int(spellTimerEquipTotalMaxWidthU), res.LeftTotal.Frame.Width, res.RightTotal.Frame.Width)
	}
	// 顶部合计高度必须紧凑，不包含到第 0 行之间的空白。
	if res.LeftTotal.Frame.Height > 40 || res.RightTotal.Frame.Height > 40 {
		t.Fatalf("total frames must be compact: left=%dx%d right=%dx%d",
			res.LeftTotal.Frame.Width, res.LeftTotal.Frame.Height, res.RightTotal.Frame.Width, res.RightTotal.Frame.Height)
	}
}

// TestSpellTimerEquipmentRenderIndependentOfTimerCards 验证内嵌布局完全与计时卡解耦、
// 常规金额变动无水平抖动且四块静态命中严格零分配。
func TestSpellTimerEquipmentRenderIndependentOfTimerCards(t *testing.T) {
	const w, h = 2560, 1440
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := &countingSpellTimerRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()

	base := renderer.Render(panel, w, h, input, rast)
	opsAfterBase := rast.rasterOps.Load()

	// 重复静态调用应命中四块静态缓存、坐标不变、零重光栅化，并与无状态渲染完全一致。
	got := renderer.Render(panel, w, h, input, rast)
	if !got.Left.Reused || got.Left.Moved || got.Left.Frame != base.Left.Frame ||
		!got.Right.Reused || got.Right.Moved || got.Right.Frame != base.Right.Frame ||
		!got.LeftTotal.Reused || got.LeftTotal.Moved || got.LeftTotal.Frame != base.LeftTotal.Frame ||
		!got.RightTotal.Reused || got.RightTotal.Moved || got.RightTotal.Frame != base.RightTotal.Frame {
		t.Fatalf("static Render must hit all 4 caches: %+v", got)
	}
	stateless := renderSpellTimerEquipmentOverlay(panel, w, h, input, spellTimerFakeRasterizer{})
	assertEquipmentResultMatchesStateless(t, "static-render", got, stateless)
	if rast.rasterOps.Load() != opsAfterBase {
		t.Fatalf("static render must not trigger re-rasterization")
	}

	// 金额在常规 5 位区间变化（13,100 -> 14,550）不引起水平坐标横跳。
	changed := input
	changed.Right.Rows[0].Gold = 14550
	changed.Right.Total.Gold = 65550
	rGold := renderer.Render(panel, w, h, changed, rast)
	if rGold.Right.Frame.Rect != base.Right.Frame.Rect || rGold.RightTotal.Frame.Rect != base.RightTotal.Frame.Rect {
		t.Fatalf("gold value change caused horizontal jitter: personal %v->%v total %v->%v",
			base.Right.Frame.Rect, rGold.Right.Frame.Rect, base.RightTotal.Frame.Rect, rGold.RightTotal.Frame.Rect)
	}

	// 静态命中严格零分配。
	fake := spellTimerFakeRasterizer{}
	_ = renderer.Render(panel, w, h, changed, fake)
	allocs := testing.AllocsPerRun(50, func() {
		res := renderer.Render(panel, w, h, changed, fake)
		if !res.Left.Reused || !res.Right.Reused || !res.LeftTotal.Reused || !res.RightTotal.Reused ||
			res.Left.Moved || res.Right.Moved || res.LeftTotal.Moved || res.RightTotal.Moved {
			t.Fatalf("expected all 4 blocks static reuse")
		}
	})
	if allocs != 0 {
		t.Fatalf("static Render allocs = %.1f, want 0", allocs)
	}
}

// TestSpellTimerEquipmentRenderFourBlockCacheReuseMoveAndConcurrency 验证四块各自独立的静态缓存、
// 仅平移 BGRA 复用、单块局部重画、Reset 释放与并发安全。
func TestSpellTimerEquipmentRenderFourBlockCacheReuseMoveAndConcurrency(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := &countingSpellTimerRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()

	// 1. 首次渲染：双侧 10 人（每人金额 + 差值共 2 次）+ 2 总额 = 22 次光栅化。
	r1 := renderer.Render(panel, 2560, 1440, input, rast)
	if r1.Left.Frame == nil || r1.Right.Frame == nil || r1.LeftTotal.Frame == nil || r1.RightTotal.Frame == nil {
		t.Fatalf("first render missing frame")
	}
	opsAfterFirst := rast.rasterOps.Load()
	if opsAfterFirst != 22 {
		t.Fatalf("expected 22 raster ops on first render, got %d", opsAfterFirst)
	}

	// 2. 静态命中：四块全部 Reused=true, Moved=false，指针一致，零额外光栅化。
	r2 := renderer.Render(panel, 2560, 1440, input, rast)
	if !r2.Left.Reused || r2.Left.Moved || r2.Left.Frame != r1.Left.Frame ||
		!r2.Right.Reused || r2.Right.Moved || r2.Right.Frame != r1.Right.Frame ||
		!r2.LeftTotal.Reused || r2.LeftTotal.Moved || r2.LeftTotal.Frame != r1.LeftTotal.Frame ||
		!r2.RightTotal.Reused || r2.RightTotal.Moved || r2.RightTotal.Frame != r1.RightTotal.Frame {
		t.Fatalf("static hit mismatch: %+v", r2)
	}
	if rast.rasterOps.Load() != opsAfterFirst {
		t.Fatalf("static hit must not rasterize again")
	}

	// 3. 面板平移：四块全部 Reused=true, Moved=true，复用各自 BGRA，零重光栅化。
	movedPanel := spellTimerPanel{cx: 1286, line: 414.4, s: 1.0}
	r3 := renderer.Render(movedPanel, 2560, 1440, input, rast)
	if !r3.Left.Reused || !r3.Left.Moved || !r3.Right.Reused || !r3.Right.Moved ||
		!r3.LeftTotal.Reused || !r3.LeftTotal.Moved || !r3.RightTotal.Reused || !r3.RightTotal.Moved {
		t.Fatalf("panel shift should reuse+move all 4 blocks: %+v", r3)
	}
	if rast.rasterOps.Load() != opsAfterFirst {
		t.Fatalf("move-only update must not re-rasterize: ops=%d want=%d", rast.rasterOps.Load(), opsAfterFirst)
	}
	if &r3.Left.Frame.BGRA[0] != &r1.Left.Frame.BGRA[0] ||
		&r3.Right.Frame.BGRA[0] != &r1.Right.Frame.BGRA[0] ||
		&r3.LeftTotal.Frame.BGRA[0] != &r1.LeftTotal.Frame.BGRA[0] ||
		&r3.RightTotal.Frame.BGRA[0] != &r1.RightTotal.Frame.BGRA[0] {
		t.Fatalf("move-only update must reuse underlying BGRA slices for all 4 blocks")
	}
	if r3.Left.Frame.Rect.Min.X != r1.Left.Frame.Rect.Min.X+6 || r3.Left.Frame.Rect.Min.Y != r1.Left.Frame.Rect.Min.Y+8 ||
		r3.LeftTotal.Frame.Rect.Min.X != r1.LeftTotal.Frame.Rect.Min.X+6 || r3.LeftTotal.Frame.Rect.Min.Y != r1.LeftTotal.Frame.Rect.Min.Y+8 {
		t.Fatalf("moved rects did not shift by (+6,+8)")
	}

	// 4. 仅左队总额变更：只重画 LeftTotal，其余三块（Left / Right / RightTotal）继续静态复用！
	onlyLeftTotal := input
	onlyLeftTotal.Left.Total.Gold += 350
	r4 := renderer.Render(movedPanel, 2560, 1440, onlyLeftTotal, rast)
	if r4.LeftTotal.Reused || r4.LeftTotal.Moved {
		t.Fatalf("changed leftTotal should redraw")
	}
	if !r4.Left.Reused || r4.Left.Moved || !r4.Right.Reused || r4.Right.Moved || !r4.RightTotal.Reused || r4.RightTotal.Moved {
		t.Fatalf("unchanged 3 blocks must stay reused when only leftTotal changes: %+v", r4)
	}

	// 5. 仅右侧个人某行变更（且左侧同行有效）：左右两侧个人块均因差值变化而重画，两侧总额继续静态复用！
	onlyRightRow := onlyLeftTotal
	onlyRightRow.Right.Rows[2].Gold += 500
	r5 := renderer.Render(movedPanel, 2560, 1440, onlyRightRow, rast)
	if r5.Right.Reused || r5.Right.Moved || r5.Left.Reused || r5.Left.Moved {
		t.Fatalf("changed right row with valid left peer must redraw both personal columns: left=%+v right=%+v", r5.Left, r5.Right)
	}
	if !r5.LeftTotal.Reused || r5.LeftTotal.Moved || !r5.RightTotal.Reused || r5.RightTotal.Moved {
		t.Fatalf("totals must stay reused when only personal row changes: lt=%+v rt=%+v", r5.LeftTotal, r5.RightTotal)
	}

	// 6. Reset 清空全部缓存。
	renderer.Reset()
	r6 := renderer.Render(movedPanel, 2560, 1440, onlyRightRow, rast)
	if r6.Left.Reused || r6.Right.Reused || r6.LeftTotal.Reused || r6.RightTotal.Reused {
		t.Fatalf("render after Reset must not report reused")
	}

	// 7. 并发安全测试（配合 -race）。
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				p := panel
				p.cx += float64((id + i) % 5)
				in := input
				if i%7 == 0 {
					in.Left.Rows[0].Gold += id * 10
				}
				if i%5 == 0 {
					in.Right.Total.Gold += id * 50
				}
				_ = renderer.Render(p, 2560, 1440, in, spellTimerFakeRasterizer{})
			}
		}(g)
	}
	wg.Wait()
}

// TestSpellTimerEquipmentRenderClippedCacheDragBackRecomputes 回归验证四块独立帧在边缘裁剪后拖回安全区
// 必须重算并完整恢复，且恢复后再次平移可继续复用 BGRA。
func TestSpellTimerEquipmentRenderClippedCacheDragBackRecomputes(t *testing.T) {
	const clientW, clientH = 2560, 1440
	normalPanel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	// 顶部越界：总额中心 y = line - 41.6，h=28 -> y0 = line - 55.6 < 4 => line=40.4 使顶部总额被裁，5 个个人行仍完整保留。
	topClippedPanel := spellTimerPanel{cx: 1280, line: 40.4, s: 1.0}
	// 底部越界：第 4 行个人胶囊超出底部被裁，顶部总额与前几行仍完整保留。
	bottomClippedPanel := spellTimerPanel{cx: 1280, line: 1030.4, s: 1.0}
	// 左侧越界：仅 LeftTotal 被左边缘裁剪，Left/Right/RightTotal 仍完整可见。
	leftTotalClippedPanel := spellTimerPanel{cx: 660, line: 406.4, s: 1.0}
	normalShiftedPanel := spellTimerPanel{cx: 1286, line: 414.4, s: 1.0}

	t.Run("top_clip_totals_roundtrip", func(t *testing.T) {
		input := makeR352SampleEquipmentInput(false)
		rast := &countingSpellTimerRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		rClip := renderer.Render(topClippedPanel, clientW, clientH, input, rast)
		refClip := renderSpellTimerEquipmentOverlay(topClippedPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertEquipmentResultMatchesStateless(t, "top-clipped", rClip, refClip)
		if rClip.LeftTotal.Frame != nil || rClip.RightTotal.Frame != nil {
			t.Fatalf("expected top clipping to hide both totals")
		}
		if rClip.Left.Frame == nil || len(rClip.Left.Frame.Cards) != 5 {
			t.Fatalf("expected personal rows still visible when only totals clipped")
		}

		// 裁剪态静态命中零光栅化。
		opsBeforeStatic := rast.rasterOps.Load()
		rStatic := renderer.Render(topClippedPanel, clientW, clientH, input, rast)
		if !rStatic.Left.Reused || rStatic.Left.Moved || rStatic.LeftTotal.Frame != nil {
			t.Fatalf("clipped static hit unexpected: %+v", rStatic)
		}
		if rast.rasterOps.Load() != opsBeforeStatic {
			t.Fatalf("clipped static hit must not rasterize again")
		}

		// 拖回安全区：总额恢复，个人列走平移复用不重画。
		rBack := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertEquipmentResultMatchesStateless(t, "top-drag-back", rBack, refBack)
		if rBack.LeftTotal.Frame == nil || rBack.RightTotal.Frame == nil {
			t.Fatalf("totals must be restored after drag back")
		}
		if !rBack.Left.Reused || !rBack.Left.Moved || !rBack.Right.Reused || !rBack.Right.Moved {
			t.Fatalf("unclipped personal columns should reuse BGRA on drag back")
		}

		// 完整态再次平移：四块全部走快速平移复用。
		opsBeforeShift := rast.rasterOps.Load()
		rShift := renderer.Render(normalShiftedPanel, clientW, clientH, input, rast)
		refShift := renderSpellTimerEquipmentOverlay(normalShiftedPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertEquipmentResultMatchesStateless(t, "full-shift-after-restore", rShift, refShift)
		if !rShift.LeftTotal.Reused || !rShift.LeftTotal.Moved || !rShift.RightTotal.Reused || !rShift.RightTotal.Moved {
			t.Fatalf("restored totals must reuse BGRA on shift")
		}
		if rast.rasterOps.Load() != opsBeforeShift {
			t.Fatalf("full shift must not rasterize again")
		}
	})

	t.Run("bottom_clip_personal_roundtrip", func(t *testing.T) {
		input := makeR352SampleEquipmentInput(true)
		rast := spellTimerFakeRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		rClip := renderer.Render(bottomClippedPanel, clientW, clientH, input, rast)
		refClip := renderSpellTimerEquipmentOverlay(bottomClippedPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "bottom-clipped", rClip, refClip)
		if rClip.Left.Frame == nil || len(rClip.Left.Frame.Cards) >= 5 {
			t.Fatalf("expected bottom clipping to hide trailing personal rows, got %d", len(rClip.Left.Frame.Cards))
		}
		if rClip.LeftTotal.Frame == nil || rClip.RightTotal.Frame == nil {
			t.Fatalf("totals should remain visible during bottom personal clip")
		}

		rBack := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "bottom-drag-back", rBack, refBack)
		if len(rBack.Left.Frame.Cards) != 5 || len(rBack.Right.Frame.Cards) != 5 {
			t.Fatalf("expected all 5 personal rows restored after bottom drag back")
		}
	})

	t.Run("left_edge_clip_total_only_roundtrip", func(t *testing.T) {
		input := makeR352SampleEquipmentInput(false)
		rast := spellTimerFakeRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		_ = renderer.Render(normalPanel, clientW, clientH, input, rast)
		rClip := renderer.Render(leftTotalClippedPanel, clientW, clientH, input, rast)
		refClip := renderSpellTimerEquipmentOverlay(leftTotalClippedPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "left-total-clipped", rClip, refClip)
		if rClip.LeftTotal.Frame != nil {
			t.Fatalf("expected leftTotal clipped off left edge")
		}
		if rClip.Left.Frame == nil || rClip.Right.Frame == nil || rClip.RightTotal.Frame == nil {
			t.Fatalf("other 3 blocks should stay visible when only leftTotal is clipped")
		}

		rBack := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "left-total-restored", rBack, refBack)
		if rBack.LeftTotal.Frame == nil {
			t.Fatalf("leftTotal must be restored when dragged back")
		}
	})

	t.Run("partial_rows_top_and_bottom_roundtrip", func(t *testing.T) {
		input := spellTimerEquipmentInput{
			Left: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamBlue,
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 3200, Valid: true},
					{Valid: false},
					{Valid: false},
					{Valid: false},
					{Gold: 9100, Valid: true},
				},
			},
			Right: spellTimerEquipmentColumn{
				Team: spellTimerEquipmentTeamRed,
				Rows: [5]spellTimerEquipmentValue{
					{Gold: 2900, Valid: true},
					{Valid: false},
					{Valid: false},
					{Valid: false},
					{Gold: 8800, Valid: true},
				},
			},
		}
		rast := spellTimerFakeRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()
		// 顶部裁掉第 0 行（row0 center = line + 26.4, h=22 -> y0 = line + 15.4 < 4 => line = -23.6），保留第 4 行。
		topRow0ClippedPanel := spellTimerPanel{cx: 1280, line: -23.6, s: 1.0}

		rBot := renderer.Render(bottomClippedPanel, clientW, clientH, input, rast)
		refBot := renderSpellTimerEquipmentOverlay(bottomClippedPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "partial-bottom-clipped", rBot, refBot)
		if rBot.Left.Frame == nil || len(rBot.Left.Frame.Cards) != 1 || rBot.Left.Frame.Cards[0].Row != 0 {
			t.Fatalf("expected only row 0 visible when bottom clipped, got %+v", rBot.Left.Frame)
		}

		rMid1 := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refMid := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "partial-back-from-bottom", rMid1, refMid)
		if len(rMid1.Left.Frame.Cards) != 2 {
			t.Fatalf("expected 2 rows restored, got %d", len(rMid1.Left.Frame.Cards))
		}

		rTop := renderer.Render(topRow0ClippedPanel, clientW, clientH, input, rast)
		refTop := renderSpellTimerEquipmentOverlay(topRow0ClippedPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "partial-top-clipped", rTop, refTop)
		if rTop.Left.Frame == nil || len(rTop.Left.Frame.Cards) != 1 || rTop.Left.Frame.Cards[0].Row != 4 {
			t.Fatalf("expected only row 4 visible when top clipped, got %+v", rTop.Left.Frame)
		}

		rMid2 := renderer.Render(normalPanel, clientW, clientH, input, rast)
		assertEquipmentResultMatchesStateless(t, "partial-back-from-top", rMid2, refMid)
	})
}

// BenchmarkEquipmentRenderCold 基准：无缓存冷态四块全量绘制（双侧 10 人 + 2 总额）。
func BenchmarkEquipmentRenderCold(b *testing.B) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := spellTimerFakeRasterizer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, input, rast)
		if res.Left.Frame == nil || res.Right.Frame == nil || res.LeftTotal.Frame == nil || res.RightTotal.Frame == nil {
			b.Fatal("nil frame")
		}
	}
}

// BenchmarkEquipmentRenderWarmStatic 基准：热态静态命中（应 0 B/op, 0 allocs/op）。
func BenchmarkEquipmentRenderWarmStatic(b *testing.B) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := spellTimerFakeRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()
	_ = renderer.Render(panel, 2560, 1440, input, rast)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := renderer.Render(panel, 2560, 1440, input, rast)
		if !res.Left.Reused || !res.Right.Reused || !res.LeftTotal.Reused || !res.RightTotal.Reused ||
			res.Left.Moved || res.Right.Moved || res.LeftTotal.Moved || res.RightTotal.Moved {
			b.Fatalf("expected static reuse: %+v", res)
		}
	}
}

// BenchmarkEquipmentRenderWarmMove 基准：热态仅面板平移（四块均复用 BGRA 位图不重画）。
func BenchmarkEquipmentRenderWarmMove(b *testing.B) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := spellTimerFakeRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()
	_ = renderer.Render(panel, 2560, 1440, input, rast)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := panel
		p.cx = 1280 + float64(i%8)
		res := renderer.Render(p, 2560, 1440, input, rast)
		if !res.Left.Reused || !res.Right.Reused || !res.LeftTotal.Reused || !res.RightTotal.Reused {
			b.Fatalf("expected reused on move: %+v", res)
		}
	}
}

// BenchmarkEquipmentRenderWarmValueChange 基准：热态仅右侧个人金额变化（命中底板缓存，左右个人块因差值联动更新，两侧总额保持静态复用）。
func BenchmarkEquipmentRenderWarmValueChange(b *testing.B) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := spellTimerFakeRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()
	_ = renderer.Render(panel, 2560, 1440, input, rast)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		in := input
		delta := ((i % 50) + 1) * 50
		in.Right.Rows[0].Gold = 13100 + delta
		res := renderer.Render(panel, 2560, 1440, in, rast)
		if res.Left.Reused || res.Right.Reused || !res.LeftTotal.Reused || !res.RightTotal.Reused {
			b.Fatalf("expected both personal columns redrawn and totals reused at i=%d: left=%v right=%v lt=%v rt=%v",
				i, res.Left.Reused, res.Right.Reused, res.LeftTotal.Reused, res.RightTotal.Reused)
		}
	}
}
