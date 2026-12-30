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

func TestR352EquipmentRenderFormatGold(t *testing.T) {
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

func TestR352EquipmentRenderBasicAndMirroredSides(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	rast := spellTimerFakeRasterizer{}

	for _, swapped := range []bool{false, true} {
		input := makeR352SampleEquipmentInput(swapped)
		renderer := newSpellTimerEquipmentRenderer()
		got := renderer.Render(panel, 2560, 1440, input, rast)
		ref := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, input, rast)

		if got.Left.Frame == nil || got.Right.Frame == nil {
			t.Fatalf("swapped=%v: expected both sides rendered", swapped)
		}
		if got.Left.Reused || got.Right.Reused || got.Left.Moved || got.Right.Moved {
			t.Fatalf("swapped=%v: first render must not report reused/moved", swapped)
		}
		if got.Left.Frame.Rect != ref.Left.Frame.Rect || !bytes.Equal(got.Left.Frame.BGRA, ref.Left.Frame.BGRA) {
			t.Fatalf("swapped=%v: left renderer pixels differ from stateless render", swapped)
		}
		if got.Right.Frame.Rect != ref.Right.Frame.Rect || !bytes.Equal(got.Right.Frame.BGRA, ref.Right.Frame.BGRA) {
			t.Fatalf("swapped=%v: right renderer pixels differ from stateless render", swapped)
		}
		// 每侧应有 1 个顶部总额 + 5 个个人行 = 6 项。
		if len(got.Left.Frame.Cards) != 6 || len(got.Right.Frame.Cards) != 6 {
			t.Fatalf("swapped=%v: expected 6 cards per side, got left=%d right=%d", swapped, len(got.Left.Frame.Cards), len(got.Right.Frame.Cards))
		}
		if got.Left.Frame.Cards[0].Row != spellTimerEquipmentTotalRow || got.Right.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
			t.Fatalf("swapped=%v: first card must be team total row", swapped)
		}

		// 验证顶部总额在记分板金线上方且与第 0 行保持垂直间隔，左右镜像同高。
		if got.Left.Frame.Cards[0].Rect.Min.Y != got.Right.Frame.Cards[0].Rect.Min.Y {
			t.Fatalf("swapped=%v: left/right total Y mismatch: %v vs %v", swapped, got.Left.Frame.Cards[0].Rect, got.Right.Frame.Cards[0].Rect)
		}
		if got.Left.Frame.Cards[0].Rect.Max.Y >= got.Left.Frame.Cards[1].Rect.Min.Y {
			t.Fatalf("swapped=%v: total overlaps row 0: %v vs %v", swapped, got.Left.Frame.Cards[0].Rect, got.Left.Frame.Cards[1].Rect)
		}
		// 验证暖金数字像素（#f6c861）存在于两侧。
		isGoldText := func(r, g, b, a uint8) bool {
			return a == 255 && r == spellTimerColorMaybe.R && g == spellTimerColorMaybe.G && b == spellTimerColorMaybe.B
		}
		if countMatchingPixels(got.Left.Frame, got.Left.Frame.Cards[1].Rect, isGoldText) == 0 {
			t.Fatalf("swapped=%v: missing warm-gold pixels on left row 0", swapped)
		}
		if countMatchingPixels(got.Right.Frame, got.Right.Frame.Cards[1].Rect, isGoldText) == 0 {
			t.Fatalf("swapped=%v: missing warm-gold pixels on right row 0", swapped)
		}

		// 验证窄蓝红提示色条按阵营且镜像位于靠近记分板的内缘（左列靠右、右列靠左）。
		isBlue := func(r, g, b, a uint8) bool { return a > 200 && int(b) > int(r)+100 }
		isRed := func(r, g, b, a uint8) bool { return a > 200 && int(r) > int(b)+80 && int(r) > int(g)+80 }

		leftRow0 := got.Left.Frame.Cards[1].Rect
		leftInnerHalf := image.Rect(leftRow0.Max.X-14, leftRow0.Min.Y, leftRow0.Max.X, leftRow0.Max.Y)
		leftOuterHalf := image.Rect(leftRow0.Min.X, leftRow0.Min.Y, leftRow0.Min.X+14, leftRow0.Max.Y)

		rightRow0 := got.Right.Frame.Cards[1].Rect
		rightInnerHalf := image.Rect(rightRow0.Min.X, rightRow0.Min.Y, rightRow0.Min.X+14, rightRow0.Max.Y)
		rightOuterHalf := image.Rect(rightRow0.Max.X-14, rightRow0.Min.Y, rightRow0.Max.X, rightRow0.Max.Y)

		leftMatch, rightMatch := isBlue, isRed
		if swapped {
			leftMatch, rightMatch = isRed, isBlue
		}
		if countMatchingPixels(got.Left.Frame, leftInnerHalf, leftMatch) == 0 {
			t.Fatalf("swapped=%v: expected team accent strip on left inner edge", swapped)
		}
		if countMatchingPixels(got.Left.Frame, leftOuterHalf, leftMatch) != 0 {
			t.Fatalf("swapped=%v: unexpected team accent strip on left outer edge", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rightInnerHalf, rightMatch) == 0 {
			t.Fatalf("swapped=%v: expected team accent strip on right inner edge", swapped)
		}
		if countMatchingPixels(got.Right.Frame, rightOuterHalf, rightMatch) != 0 {
			t.Fatalf("swapped=%v: unexpected team accent strip on right outer edge", swapped)
		}
	}
}

func TestR352EquipmentRenderMissingAndZeroSemantics(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	rast := spellTimerFakeRasterizer{}

	// 1. 合法 0 与缺失区分；负值防御性视为缺失；仅总额有值时可出总额不猜个人行；总额缺失时可出已知个人行不猜总额。
	input := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 0, Valid: true}, // 合法 0 总额
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 0, Valid: true},    // 合法 0（如空装备栏/仅免费饰品）
				{Gold: 0, Valid: false},   // 缺失，不得显示
				{Gold: -100, Valid: true}, // 非法负值，隐藏
				{Gold: 3250, Valid: true}, // 正常值
				{Valid: false},            // 缺失
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 42000, Valid: true}, // 仅总额有效、5 行定位不明全缺失
		},
	}

	res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, input, rast)
	if res.Left.Frame == nil || len(res.Left.Frame.Cards) != 3 {
		t.Fatalf("left cards = %d, want 3 (total + row0 + row3)", len(res.Left.Frame.Cards))
	}
	if res.Left.Frame.Cards[0].Row != spellTimerEquipmentTotalRow ||
		res.Left.Frame.Cards[1].Row != 0 ||
		res.Left.Frame.Cards[2].Row != 3 {
		t.Fatalf("unexpected left rows: %+v", res.Left.Frame.Cards)
	}
	if res.Right.Frame == nil || len(res.Right.Frame.Cards) != 1 || res.Right.Frame.Cards[0].Row != spellTimerEquipmentTotalRow {
		t.Fatalf("right should render only team total when rows missing: %+v", res.Right.Frame)
	}

	// 2. 全缺失返回 nil，不分配任何帧。
	emptyRes := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, spellTimerEquipmentInput{}, rast)
	if emptyRes.Left.Frame != nil || emptyRes.Right.Frame != nil {
		t.Fatalf("expected nil frames when all values missing")
	}

	// 3. 总额缺失但部分个人行有效：只渲染有效个人行。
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
	if partialRes.Right.Frame != nil {
		t.Fatalf("expected nil right frame when right side empty")
	}
}

func TestR352EquipmentRenderNoOverlapTimerCards1And2Cols(t *testing.T) {
	resolutions := []struct {
		name string
		w, h int
	}{
		{"1080p", 1920, 1080},
		{"1440p", 2560, 1440},
		{"4K", 3840, 2160},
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
		if equip.Left.Frame == nil || equip.Right.Frame == nil {
			t.Fatalf("%s: expected both equipment sides visible", res.name)
		}
		screen := image.Rect(0, 0, res.w, res.h)
		if !equip.Left.Frame.Rect.In(screen) || !equip.Right.Frame.Rect.In(screen) {
			t.Fatalf("%s: equipment out of screen bounds: left=%v right=%v screen=%v", res.name, equip.Left.Frame.Rect, equip.Right.Frame.Rect, screen)
		}
		// 远离中央比分区域（cx ± 350*s）。
		scoreBand := image.Rect(int(panel.cx-350*s), 0, int(panel.cx+350*s), res.h)
		if equip.Left.Frame.Rect.Overlaps(scoreBand) || equip.Right.Frame.Rect.Overlaps(scoreBand) {
			t.Fatalf("%s: equipment overlaps center scoreboard/score band", res.name)
		}

		// 分别检查敌方在左/右、1列/2列计时卡均与装备窄条严格 0 重叠。
		for _, enemyLeft := range []bool{false, true} {
			for _, cards := range [][]spellTimerRowCard{oneColCards, twoColCards} {
				timerRects := computeSpellTimerCardRects(panel, enemyLeft, res.w, res.h, cards)
				for _, tr := range timerRects {
					if equip.Left.Frame.Rect.Overlaps(tr.Rect) {
						t.Fatalf("%s enemyLeft=%v: left equipment %v overlaps timer card %v", res.name, enemyLeft, equip.Left.Frame.Rect, tr.Rect)
					}
					if equip.Right.Frame.Rect.Overlaps(tr.Rect) {
						t.Fatalf("%s enemyLeft=%v: right equipment %v overlaps timer card %v", res.name, enemyLeft, equip.Right.Frame.Rect, tr.Rect)
					}
				}
			}
		}
	}
}

func TestR352EquipmentRenderNarrowScreenAndLongGoldHide(t *testing.T) {
	rast := spellTimerFakeRasterizer{}
	input := makeR352SampleEquipmentInput(false)

	// 1. 窄屏（16:10 与 4:3）空间不足：优先原计时卡，装备窄条隐藏，绝不向内挤压覆盖计时卡或越界。
	narrowCases := []struct {
		name string
		w, h int
	}{
		{"16:10_2560x1600", 2560, 1600},
		{"4:3_1600x1200", 1600, 1200},
		{"narrow_1280x1024", 1280, 1024},
	}
	for _, tc := range narrowCases {
		s := float64(tc.h) / spellTimerRefH
		panel := spellTimerPanel{cx: float64(tc.w) / 2, line: spellTimerLineY * s, s: s}
		res := renderSpellTimerEquipmentOverlay(panel, tc.w, tc.h, input, rast)
		if res.Left.Frame != nil || res.Right.Frame != nil {
			t.Fatalf("%s: expected equipment hidden on narrow screen, got left=%v right=%v", tc.name, res.Left.Frame != nil, res.Right.Frame != nil)
		}
	}

	// 2. 1440p 常规长金额（如 999,999）必须完整显示不隐藏；极端超宽金额超过剩余可用宽度时必须隐藏不截数。
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	longGold := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 999999, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 123450, Valid: true},
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 999999999999999999, Valid: true}, // 远超可用宽度
		},
	}
	res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, longGold, rast)
	if res.Left.Frame == nil {
		t.Fatalf("1440p 6-digit gold 999,999 should be visible without truncation")
	}
	if res.Right.Frame != nil {
		t.Fatalf("oversized gold exceeding available width must be hidden instead of truncated/overflowing")
	}
}

func TestR352EquipmentRenderCompactBoundsNotFullScreen(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, makeR352SampleEquipmentInput(false), spellTimerFakeRasterizer{})
	if res.Left.Frame == nil || res.Right.Frame == nil {
		t.Fatalf("expected both sides rendered")
	}
	fullArea := 2560 * 1440
	leftArea := res.Left.Frame.Width * res.Left.Frame.Height
	rightArea := res.Right.Frame.Width * res.Right.Frame.Height
	// 每侧局部紧致位图面积应远小于全屏（< 5%）。
	if leftArea*20 >= fullArea || rightArea*20 >= fullArea {
		t.Fatalf("overlay frames too large: left=%dx%d right=%dx%d full=2560x1440",
			res.Left.Frame.Width, res.Left.Frame.Height, res.Right.Frame.Width, res.Right.Frame.Height)
	}
	if res.Left.Frame.Rect.Overlaps(res.Right.Frame.Rect) {
		t.Fatalf("left and right frames must be separate compact bitmaps")
	}
}

func TestR352EquipmentRenderReuseMoveAndConcurrency(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := &countingSpellTimerRasterizer{}
	renderer := newSpellTimerEquipmentRenderer()

	// 1. 首次渲染：双侧共 12 项光栅化。
	r1 := renderer.Render(panel, 2560, 1440, input, rast)
	if r1.Left.Frame == nil || r1.Right.Frame == nil || r1.Left.Reused || r1.Right.Reused {
		t.Fatalf("first render unexpected flags: %+v", r1)
	}
	opsAfterFirst := rast.rasterOps.Load()
	if opsAfterFirst != 12 {
		t.Fatalf("expected 12 raster ops on first render, got %d", opsAfterFirst)
	}

	// 2. 静态命中：内容和位置均未变 -> 零光栅化、返回同一指针、Reused=true, Moved=false。
	r2 := renderer.Render(panel, 2560, 1440, input, rast)
	if !r2.Left.Reused || r2.Left.Moved || r2.Left.Frame != r1.Left.Frame {
		t.Fatalf("static left should reuse exact frame without move: %+v", r2.Left)
	}
	if !r2.Right.Reused || r2.Right.Moved || r2.Right.Frame != r1.Right.Frame {
		t.Fatalf("static right should reuse exact frame without move: %+v", r2.Right)
	}
	if rast.rasterOps.Load() != opsAfterFirst {
		t.Fatalf("static hit must not rasterize again")
	}

	// 3. 仅移动（面板轻微平移，仍在可视安全区内）：零光栅化、复用同一 BGRA 切片、Reused=true, Moved=true。
	movedPanel := spellTimerPanel{cx: 1286, line: 414.4, s: 1.0}
	r3 := renderer.Render(movedPanel, 2560, 1440, input, rast)
	if !r3.Left.Reused || !r3.Left.Moved || !r3.Right.Reused || !r3.Right.Moved {
		t.Fatalf("panel shift should report Reused=true, Moved=true: left=%+v right=%+v", r3.Left, r3.Right)
	}
	if rast.rasterOps.Load() != opsAfterFirst {
		t.Fatalf("move-only update must not re-rasterize: ops=%d want=%d", rast.rasterOps.Load(), opsAfterFirst)
	}
	if &r3.Left.Frame.BGRA[0] != &r1.Left.Frame.BGRA[0] || &r3.Right.Frame.BGRA[0] != &r1.Right.Frame.BGRA[0] {
		t.Fatalf("move-only update must reuse underlying BGRA slice")
	}
	if r3.Left.Frame.Rect.Min.X != r1.Left.Frame.Rect.Min.X+6 || r3.Left.Frame.Rect.Min.Y != r1.Left.Frame.Rect.Min.Y+8 {
		t.Fatalf("moved left rect = %v, want shifted by (+6,+8) from %v", r3.Left.Frame.Rect, r1.Left.Frame.Rect)
	}

	// 4. 单侧金额变更：只重画变化侧，未变侧继续复用。
	changed := input
	changed.Right.Rows[0].Gold += 350
	changed.Right.Total.Gold += 350
	r4 := renderer.Render(movedPanel, 2560, 1440, changed, rast)
	if !r4.Left.Reused || r4.Left.Moved {
		t.Fatalf("unchanged left side should stay reused when only right side changes")
	}
	if r4.Right.Reused || r4.Right.Moved {
		t.Fatalf("changed right side should redraw")
	}

	// 5. Reset 后应清空缓存，再次渲染重新绘制。
	renderer.Reset()
	r5 := renderer.Render(movedPanel, 2560, 1440, changed, rast)
	if r5.Left.Reused || r5.Right.Reused {
		t.Fatalf("render after Reset must not report reused")
	}

	// 6. 并发安全测试（配合 -race）。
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
				_ = renderer.Render(p, 2560, 1440, in, spellTimerFakeRasterizer{})
			}
		}(g)
	}
	wg.Wait()
}

// TestR352EquipmentRenderClippedCacheDragBackRecomputes 回归验证局部裁剪后的缓存平移必须重算，
// 防止因未记录 hasHidden 而在金额不变拖回安全区时错误复用残缺子集。
func TestR352EquipmentRenderClippedCacheDragBackRecomputes(t *testing.T) {
	const clientW, clientH = 2560, 1440
	normalPanel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	// 顶部越界：总额胶囊（center = line - 18, h=34 -> y0 = line - 35）会低于 edgeMargin(8) 被裁剪，个人行仍可见（与 406.4 差精确整数像素）。
	topClippedPanel := spellTimerPanel{cx: 1280, line: 30.4, s: 1.0}
	// 底部越界：第 4 行超出 clientH - edgeMargin 被裁剪，总额与前几行仍可见（与 406.4 差精确整数像素）。
	bottomClippedPanel := spellTimerPanel{cx: 1280, line: 1030.4, s: 1.0}
	// 拖回完整显示后的再次平移（验证完整缓存平移仍可复用 BGRA）。
	normalShiftedPanel := spellTimerPanel{cx: 1286, line: 414.4, s: 1.0}

	assertMatchStateless := func(t *testing.T, label string, got, ref spellTimerEquipmentRenderResult) {
		t.Helper()
		checkSide := func(side string, g, r spellTimerEquipmentSideRender) {
			t.Helper()
			if (g.Frame == nil) != (r.Frame == nil) {
				t.Fatalf("%s (%s): frame nil mismatch got=%v want=%v", label, side, g.Frame != nil, r.Frame != nil)
			}
			if g.Frame == nil {
				return
			}
			if g.Frame.Rect != r.Frame.Rect {
				t.Fatalf("%s (%s): rect = %v, want %v", label, side, g.Frame.Rect, r.Frame.Rect)
			}
			if len(g.Frame.Cards) != len(r.Frame.Cards) {
				t.Fatalf("%s (%s): cards len = %d, want %d", label, side, len(g.Frame.Cards), len(r.Frame.Cards))
			}
			for i := range r.Frame.Cards {
				if g.Frame.Cards[i] != r.Frame.Cards[i] {
					t.Fatalf("%s (%s): card[%d] = %+v, want %+v", label, side, i, g.Frame.Cards[i], r.Frame.Cards[i])
				}
			}
			if !bytes.Equal(g.Frame.BGRA, r.Frame.BGRA) {
				t.Fatalf("%s (%s): BGRA pixels differ from stateless render", label, side)
			}
		}
		checkSide("left", got.Left, ref.Left)
		checkSide("right", got.Right, ref.Right)
	}

	t.Run("top_clip_roundtrip_same_gold", func(t *testing.T) {
		input := makeR352SampleEquipmentInput(false)
		rast := &countingSpellTimerRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		// 1. 顶部裁剪：总额隐藏，个人行保留（共 5 项 < 6 项）。
		rClip := renderer.Render(topClippedPanel, clientW, clientH, input, rast)
		refClip := renderSpellTimerEquipmentOverlay(topClippedPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertMatchStateless(t, "top-clipped", rClip, refClip)
		if rClip.Left.Frame == nil || len(rClip.Left.Frame.Cards) >= 6 {
			t.Fatalf("expected top clipping to hide at least total card, got %d cards", len(rClip.Left.Frame.Cards))
		}

		// 2. 裁剪态静态命中：位置和内容不变仍应零光栅化直接复用。
		opsBeforeStatic := rast.rasterOps.Load()
		rStatic := renderer.Render(topClippedPanel, clientW, clientH, input, rast)
		if !rStatic.Left.Reused || rStatic.Left.Moved || rStatic.Left.Frame != rClip.Left.Frame {
			t.Fatalf("clipped static hit should still reuse frame: %+v", rStatic.Left)
		}
		if rast.rasterOps.Load() != opsBeforeStatic {
			t.Fatalf("clipped static hit must not rasterize again")
		}

		// 3. 金额不变拖回安全区：必须重算布局并恢复全部 6 项，与无缓存渲染逐像素一致。
		rBack := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertMatchStateless(t, "top-drag-back", rBack, refBack)
		if rBack.Left.Reused || rBack.Right.Reused {
			t.Fatalf("drag back from clipped state must redraw full layout, got left.Reused=%v right.Reused=%v", rBack.Left.Reused, rBack.Right.Reused)
		}
		if len(rBack.Left.Frame.Cards) != 6 || len(rBack.Right.Frame.Cards) != 6 {
			t.Fatalf("expected all 6 cards restored, got left=%d right=%d", len(rBack.Left.Frame.Cards), len(rBack.Right.Frame.Cards))
		}

		// 4. 完整状态再次平移：应恢复快速平移复用，不重新光栅化且复用 BGRA。
		opsBeforeShift := rast.rasterOps.Load()
		rShift := renderer.Render(normalShiftedPanel, clientW, clientH, input, rast)
		refShift := renderSpellTimerEquipmentOverlay(normalShiftedPanel, clientW, clientH, input, spellTimerFakeRasterizer{})
		assertMatchStateless(t, "full-shift-after-restore", rShift, refShift)
		if !rShift.Left.Reused || !rShift.Left.Moved || !rShift.Right.Reused || !rShift.Right.Moved {
			t.Fatalf("full layout shift must reuse BGRA: left=%+v right=%+v", rShift.Left, rShift.Right)
		}
		if rast.rasterOps.Load() != opsBeforeShift {
			t.Fatalf("full layout shift must not rasterize again")
		}
		if &rShift.Left.Frame.BGRA[0] != &rBack.Left.Frame.BGRA[0] {
			t.Fatalf("full layout shift must reuse underlying BGRA slice")
		}

		// 5. 再次拖到顶部裁剪并再拖回，确认状态更新无残留。
		rClip2 := renderer.Render(topClippedPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "top-clipped-again", rClip2, refClip)
		rBack2 := renderer.Render(normalPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "top-drag-back-again", rBack2, refBack)
	})

	t.Run("bottom_clip_roundtrip_same_gold", func(t *testing.T) {
		input := makeR352SampleEquipmentInput(true)
		rast := spellTimerFakeRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		rClip := renderer.Render(bottomClippedPanel, clientW, clientH, input, rast)
		refClip := renderSpellTimerEquipmentOverlay(bottomClippedPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "bottom-clipped", rClip, refClip)
		if rClip.Left.Frame == nil || len(rClip.Left.Frame.Cards) >= 6 {
			t.Fatalf("expected bottom clipping to hide trailing rows, got %d cards", len(rClip.Left.Frame.Cards))
		}

		rBack := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refBack := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "bottom-drag-back", rBack, refBack)
		if len(rBack.Left.Frame.Cards) != 6 || len(rBack.Right.Frame.Cards) != 6 {
			t.Fatalf("expected all 6 cards restored after bottom drag back, got left=%d right=%d", len(rBack.Left.Frame.Cards), len(rBack.Right.Frame.Cards))
		}
	})

	t.Run("partial_rows_top_and_bottom_roundtrip", func(t *testing.T) {
		// 仅部分行有效（无总额，仅第 0 行与第 4 行有值），验证先裁底部第 4 行拖回、再裁顶部第 0 行拖回均逐像素一致。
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
		// 顶部裁剪掉第 0 行（row0 center = line + 71, h=30 -> y0 = line + 56 < 8 => line = -59.6），保留第 4 行（与 406.4 差精确整数像素）。
		topRow0ClippedPanel := spellTimerPanel{cx: 1280, line: -59.6, s: 1.0}

		// 底部裁掉第 4 行 -> 仅剩第 0 行
		rBot := renderer.Render(bottomClippedPanel, clientW, clientH, input, rast)
		refBot := renderSpellTimerEquipmentOverlay(bottomClippedPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "partial-bottom-clipped", rBot, refBot)
		if rBot.Left.Frame == nil || len(rBot.Left.Frame.Cards) != 1 || rBot.Left.Frame.Cards[0].Row != 0 {
			t.Fatalf("expected only row 0 visible when bottom clipped, got %+v", rBot.Left.Frame)
		}

		// 拖回居中 -> 恢复第 0 与第 4 行
		rMid1 := renderer.Render(normalPanel, clientW, clientH, input, rast)
		refMid := renderSpellTimerEquipmentOverlay(normalPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "partial-back-from-bottom", rMid1, refMid)
		if len(rMid1.Left.Frame.Cards) != 2 {
			t.Fatalf("expected 2 rows restored, got %d", len(rMid1.Left.Frame.Cards))
		}

		// 顶部裁掉第 0 行 -> 仅剩第 4 行
		rTop := renderer.Render(topRow0ClippedPanel, clientW, clientH, input, rast)
		refTop := renderSpellTimerEquipmentOverlay(topRow0ClippedPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "partial-top-clipped", rTop, refTop)
		if rTop.Left.Frame == nil || len(rTop.Left.Frame.Cards) != 1 || rTop.Left.Frame.Cards[0].Row != 4 {
			t.Fatalf("expected only row 4 visible when top clipped, got %+v", rTop.Left.Frame)
		}

		// 再次拖回居中 -> 恢复第 0 与第 4 行
		rMid2 := renderer.Render(normalPanel, clientW, clientH, input, rast)
		assertMatchStateless(t, "partial-back-from-top", rMid2, refMid)
	})
}

// TestR352EquipmentRenderAdaptiveTimerWidth 验证按实际最大计时卡宽度（空卡/1列/2列）镜像留宽、
// 卡片内收检测、缓存键与平移快速路径宽度识别、hasHidden 恢复以及金额微变不横跳。
func TestR352EquipmentRenderAdaptiveTimerWidth(t *testing.T) {
	rast := spellTimerFakeRasterizer{}
	input := makeR352SampleEquipmentInput(false)

	oneColCards := []spellTimerRowCard{
		{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", State: spellTimerCooling, Earliest: 300, Latest: 300, Remaining: 120}}},
	}
	twoColCards := []spellTimerRowCard{
		{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", State: spellTimerCooling, Earliest: 300, Latest: 300, Remaining: 120},
				{Key: spellTimerKeyUltimate, State: spellTimerCooling, Earliest: 260, Latest: 260, Remaining: 80},
			},
		},
	}

	// 1. 16:10 (2560x1600)：无卡紧贴面板可见，单列镜像避让可见且不重叠原卡，双列空间不足隐藏。
	t.Run("16_10_empty_one_two_col", func(t *testing.T) {
		const w, h = 2560, 1600
		s := float64(h) / spellTimerRefH
		panel := spellTimerPanel{cx: float64(w) / 2, line: spellTimerLineY * s, s: s}
		screen := image.Rect(0, 0, w, h)

		emptyRes := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, 0, rast)
		if emptyRes.Left.Frame == nil || emptyRes.Right.Frame == nil {
			t.Fatalf("16:10 empty timer should render both sides, got left=%v right=%v", emptyRes.Left.Frame != nil, emptyRes.Right.Frame != nil)
		}
		if !emptyRes.Left.Frame.Rect.In(screen) || !emptyRes.Right.Frame.Rect.In(screen) {
			t.Fatalf("16:10 empty timer out of screen: left=%v right=%v", emptyRes.Left.Frame.Rect, emptyRes.Right.Frame.Rect)
		}
		wantLeftMaxX := int(math.Round(panel.cx - spellTimerCardLeftOffset*s))
		wantRightMinX := int(math.Round(panel.cx + spellTimerCardRightOffset*s))
		if emptyRes.Left.Frame.Rect.Max.X != wantLeftMaxX || emptyRes.Right.Frame.Rect.Min.X != wantRightMinX {
			t.Fatalf("16:10 empty timer should hug panel edge: got leftMax=%d rightMin=%d, want %d/%d",
				emptyRes.Left.Frame.Rect.Max.X, emptyRes.Right.Frame.Rect.Min.X, wantLeftMaxX, wantRightMinX)
		}

		oneRes := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, spellTimerCardWidthU, rast)
		if oneRes.Left.Frame == nil || oneRes.Right.Frame == nil {
			t.Fatalf("16:10 single-col timer should render both sides, got left=%v right=%v", oneRes.Left.Frame != nil, oneRes.Right.Frame != nil)
		}
		if !oneRes.Left.Frame.Rect.In(screen) || !oneRes.Right.Frame.Rect.In(screen) {
			t.Fatalf("16:10 single-col out of screen: left=%v right=%v", oneRes.Left.Frame.Rect, oneRes.Right.Frame.Rect)
		}
		if oneRes.Left.Frame.Rect.Max.X >= emptyRes.Left.Frame.Rect.Max.X || oneRes.Right.Frame.Rect.Min.X <= emptyRes.Right.Frame.Rect.Min.X {
			t.Fatalf("16:10 single-col should shift outward symmetrically from empty position")
		}
		for _, enemyLeft := range []bool{false, true} {
			for _, tr := range computeSpellTimerCardRects(panel, enemyLeft, w, h, oneColCards) {
				if oneRes.Left.Frame.Rect.Overlaps(tr.Rect) || oneRes.Right.Frame.Rect.Overlaps(tr.Rect) {
					t.Fatalf("16:10 single-col overlaps timer card %v (enemyLeft=%v)", tr.Rect, enemyLeft)
				}
			}
		}

		twoRes := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, spellTimerEquipMaxTimerCardWidthU, rast)
		if twoRes.Left.Frame != nil || twoRes.Right.Frame != nil {
			t.Fatalf("16:10 dual-col lacks safe space and must hide both sides")
		}
	})

	// 2. 4:3 (1600x1200)：无卡紧贴面板可见；有单列计时卡时卡片发生内收，双侧隐藏绝不遮挡。
	t.Run("4_3_empty_visible_and_clamped_hide", func(t *testing.T) {
		const w, h = 1600, 1200
		s := float64(h) / spellTimerRefH
		panel := spellTimerPanel{cx: float64(w) / 2, line: spellTimerLineY * s, s: s}
		screen := image.Rect(0, 0, w, h)

		emptyRes := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, 0, rast)
		if emptyRes.Left.Frame == nil || emptyRes.Right.Frame == nil {
			t.Fatalf("4:3 empty timer should render both sides, got left=%v right=%v", emptyRes.Left.Frame != nil, emptyRes.Right.Frame != nil)
		}
		if !emptyRes.Left.Frame.Rect.In(screen) || !emptyRes.Right.Frame.Rect.In(screen) {
			t.Fatalf("4:3 empty timer out of screen: left=%v right=%v", emptyRes.Left.Frame.Rect, emptyRes.Right.Frame.Rect)
		}

		oneRes := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, spellTimerCardWidthU, rast)
		if oneRes.Left.Frame != nil || oneRes.Right.Frame != nil {
			t.Fatalf("4:3 single-col timer clamps inward and must hide equipment")
		}
	})

	// 3. 拖动贴边导致单侧计时卡内收：内收侧必须隐藏不遮挡原卡，对侧正常显示。
	t.Run("card_inward_clamp_hides_clamped_side", func(t *testing.T) {
		const w, h = 2560, 1440
		s := 1.0
		// 面板右移使右侧单列计时卡（cx+780+220 > 2560）触发向左内收
		rightEdgePanel := spellTimerPanel{cx: 1620, line: spellTimerLineY, s: s}
		resRight := renderSpellTimerEquipmentOverlayWithTimerWidth(rightEdgePanel, w, h, input, spellTimerCardWidthU, rast)
		if resRight.Right.Frame != nil {
			t.Fatalf("right clamped timer card side must hide equipment, got %v", resRight.Right.Frame.Rect)
		}
		if resRight.Left.Frame == nil {
			t.Fatalf("left side with ample space should remain visible")
		}
		for _, tr := range computeSpellTimerCardRects(rightEdgePanel, false, w, h, oneColCards) {
			if resRight.Left.Frame.Rect.Overlaps(tr.Rect) {
				t.Fatalf("left equipment overlaps clamped right timer card %v", tr.Rect)
			}
		}

		// 面板左移使左侧单列计时卡（cx-784-220 < 0）触发向右内收
		leftEdgePanel := spellTimerPanel{cx: 940, line: spellTimerLineY, s: s}
		resLeft := renderSpellTimerEquipmentOverlayWithTimerWidth(leftEdgePanel, w, h, input, spellTimerCardWidthU, rast)
		if resLeft.Left.Frame != nil {
			t.Fatalf("left clamped timer card side must hide equipment, got %v", resLeft.Left.Frame.Rect)
		}
		if resLeft.Right.Frame == nil {
			t.Fatalf("right side with ample space should remain visible")
		}
		for _, tr := range computeSpellTimerCardRects(leftEdgePanel, true, w, h, oneColCards) {
			if resLeft.Right.Frame.Rect.Overlaps(tr.Rect) {
				t.Fatalf("right equipment overlaps clamped left timer card %v", tr.Rect)
			}
		}
	})

	// 4. 缓存键与平移快速路径识别宽度变化 + hasHidden 恢复 + 金额变化不横跳 + 静态零分配。
	t.Run("cache_key_shift_and_zero_jitter", func(t *testing.T) {
		const w, h = 2560, 1440
		panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
		countRast := &countingSpellTimerRasterizer{}
		renderer := newSpellTimerEquipmentRenderer()

		// 空卡首次渲染
		r0 := renderer.RenderWithTimerWidth(panel, w, h, input, 0, countRast)
		if r0.Left.Frame == nil || r0.Right.Frame == nil || r0.Left.Reused || r0.Right.Reused {
			t.Fatalf("initial empty-width render unexpected: %+v", r0)
		}
		opsFirst := countRast.rasterOps.Load()

		// 相同宽度静态命中 -> 复用且不移动
		r0Static := renderer.RenderWithTimerWidth(panel, w, h, input, 0, countRast)
		if !r0Static.Left.Reused || r0Static.Left.Moved || r0Static.Left.Frame != r0.Left.Frame {
			t.Fatalf("static empty-width hit failed: %+v", r0Static.Left)
		}

		// 切换为单列（0 -> 220u）：命中平移快速路径，复用 BGRA、零重光栅化、位置同步外移
		r1 := renderer.RenderWithTimerWidth(panel, w, h, input, spellTimerCardWidthU, countRast)
		ref1 := renderSpellTimerEquipmentOverlayWithTimerWidth(panel, w, h, input, spellTimerCardWidthU, spellTimerFakeRasterizer{})
		if !r1.Left.Reused || !r1.Left.Moved || !r1.Right.Reused || !r1.Right.Moved {
			t.Fatalf("width 0->220u should reuse BGRA via move path: left=%+v right=%+v", r1.Left, r1.Right)
		}
		if r1.Left.Frame.Rect != ref1.Left.Frame.Rect || r1.Right.Frame.Rect != ref1.Right.Frame.Rect {
			t.Fatalf("width 0->220u rect mismatch: got %v/%v want %v/%v", r1.Left.Frame.Rect, r1.Right.Frame.Rect, ref1.Left.Frame.Rect, ref1.Right.Frame.Rect)
		}
		if countRast.rasterOps.Load() != opsFirst {
			t.Fatalf("width switch within safe bounds must not re-rasterize")
		}

		// 切换为双列（220u -> 314u）并核对与双列计时卡 0 重叠
		r2 := renderer.RenderWithTimerWidth(panel, w, h, input, spellTimerEquipMaxTimerCardWidthU, countRast)
		if !r2.Left.Reused || !r2.Left.Moved || !r2.Right.Reused || !r2.Right.Moved {
			t.Fatalf("width 220u->314u should reuse BGRA via move path")
		}
		for _, tr := range computeSpellTimerCardRects(panel, false, w, h, twoColCards) {
			if r2.Right.Frame.Rect.Overlaps(tr.Rect) {
				t.Fatalf("right equipment overlaps dual-col card %v", tr.Rect)
			}
		}

		// 金额在常规 5 位区间变化（13,100 -> 14,550）不引起水平坐标横跳
		changed := input
		changed.Right.Rows[0].Gold = 14550
		changed.Right.Total.Gold = 65550
		rGold := renderer.RenderWithTimerWidth(panel, w, h, changed, spellTimerEquipMaxTimerCardWidthU, countRast)
		if rGold.Right.Frame.Rect != r2.Right.Frame.Rect {
			t.Fatalf("gold value change caused horizontal jitter: before=%v after=%v", r2.Right.Frame.Rect, rGold.Right.Frame.Rect)
		}

		// 末卡消失回到 0 -> 立刻收回紧贴面板
		rBack0 := renderer.RenderWithTimerWidth(panel, w, h, changed, 0, countRast)
		if rBack0.Left.Frame.Rect != r0.Left.Frame.Rect || rBack0.Right.Frame.Rect != r0.Right.Frame.Rect {
			t.Fatalf("returning to 0 width should restore panel-hugging rect: got %v/%v want %v/%v",
				rBack0.Left.Frame.Rect, rBack0.Right.Frame.Rect, r0.Left.Frame.Rect, r0.Right.Frame.Rect)
		}

		// 16:10 下：单列可见 -> 双列隐藏（hasHidden=true）-> 单列/空卡必须正确恢复
		const w1610, h1610 = 2560, 1600
		s1610 := float64(h1610) / spellTimerRefH
		p1610 := spellTimerPanel{cx: float64(w1610) / 2, line: spellTimerLineY * s1610, s: s1610}
		rend1610 := newSpellTimerEquipmentRenderer()
		s1 := rend1610.RenderWithTimerWidth(p1610, w1610, h1610, input, spellTimerCardWidthU, rast)
		if s1.Left.Frame == nil || s1.Right.Frame == nil {
			t.Fatalf("16:10 single-col should be visible")
		}
		s2 := rend1610.RenderWithTimerWidth(p1610, w1610, h1610, input, spellTimerEquipMaxTimerCardWidthU, rast)
		if s2.Left.Frame != nil || s2.Right.Frame != nil {
			t.Fatalf("16:10 dual-col should hide")
		}
		s3 := rend1610.RenderWithTimerWidth(p1610, w1610, h1610, input, 0, rast)
		if s3.Left.Frame == nil || s3.Right.Frame == nil {
			t.Fatalf("16:10 returning from hidden dual-col to 0 must restore both sides")
		}

		// 静态命中零分配验证
		allocs := testing.AllocsPerRun(50, func() {
			res := rend1610.RenderWithTimerWidth(p1610, w1610, h1610, input, 0, rast)
			if !res.Left.Reused || !res.Right.Reused || res.Left.Moved || res.Right.Moved {
				t.Fatalf("expected static reuse")
			}
		})
		if allocs != 0 {
			t.Fatalf("static RenderWithTimerWidth allocs = %.1f, want 0", allocs)
		}
	})
}

// BenchmarkEquipmentRenderCold 基准：无缓存冷态双侧全量绘制（双侧 10 人 + 2 总额）。
func BenchmarkEquipmentRenderCold(b *testing.B) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	input := makeR352SampleEquipmentInput(false)
	rast := spellTimerFakeRasterizer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := renderSpellTimerEquipmentOverlay(panel, 2560, 1440, input, rast)
		if res.Left.Frame == nil || res.Right.Frame == nil {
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
		if !res.Left.Reused || !res.Right.Reused || res.Left.Moved || res.Right.Moved {
			b.Fatalf("expected static reuse: %+v", res)
		}
	}
}

// BenchmarkEquipmentRenderWarmMove 基准：热态仅面板平移（复用 BGRA 位图不重画）。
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
		if !res.Left.Reused || !res.Right.Reused {
			b.Fatalf("expected reused on move: %+v", res)
		}
	}
}

// BenchmarkEquipmentRenderWarmValueChange 基准：热态单侧金额变化（命中底板模板缓存，仅重画变化侧）。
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
		in.Right.Total.Gold = 64100 + delta
		res := renderer.Render(panel, 2560, 1440, in, rast)
		if !res.Left.Reused || res.Right.Reused {
			b.Fatalf("expected left reused and right redrawn at i=%d: left=%v right=%v", i, res.Left.Reused, res.Right.Reused)
		}
	}
}
