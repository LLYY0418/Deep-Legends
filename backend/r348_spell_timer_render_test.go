package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// r348ProbeRasterizer 为精确像素探测提供实心 255 alpha 文字矩形（从 mx=0 满铺到 mw-1），
// 用于从最终预乘 BGRA 缓冲直接反查时间文字左边 x 与右边界 textMaxX，实现 0px 精度验证。
type r348ProbeRasterizer struct{}

func (r348ProbeRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	runes := len([]rune(text))
	if runes == 0 {
		return 0, 0
	}
	cw := style.SizePx * 5 / 10
	if cw < 3 {
		cw = 3
	}
	return runes * cw, style.SizePx
}

func (r r348ProbeRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	w, h := r.Measure(text, style)
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	alpha := make([]byte, w*h)
	for i := range alpha {
		alpha[i] = 255
	}
	return alpha, w, h
}

var (
	r348ColFlash   = color.RGBA{R: 235, G: 205, B: 45, A: 255}
	r348ColDot     = color.RGBA{R: 228, G: 78, B: 42, A: 255}
	r348ColTP      = color.RGBA{R: 145, G: 75, B: 230, A: 255}
	r348ColUlt     = color.RGBA{R: 42, G: 196, B: 236, A: 255}
	r348ColQuestTP = color.RGBA{R: 226, G: 84, B: 210, A: 255}
)

func makeR348TestIcons() map[string]*MayhemPixelView {
	return map[string]*MayhemPixelView{
		"SummonerFlash":            makeSolidSpellIcon(r348ColFlash, 32),
		"SummonerDot":              makeSolidSpellIcon(r348ColDot, 32),
		"SummonerTeleport":         makeSolidSpellIcon(r348ColTP, 32),
		spellTimerKeyUltimate:      makeSolidSpellIcon(r348ColUlt, 32),
		spellTimerKeyQuestTeleport: makeSolidSpellIcon(r348ColQuestTP, 32),
	}
}

// makeR348MixedFiveRowCards 构造 R348 P2 规定的 5 行混合场景：
// 行 0：只有召唤师技能（闪现 + 引燃）
// 行 1：召唤师技能 + 大招（闪现 + 传送 + 大招）
// 行 2：召唤师技能 + 大招 + 任务传送（闪现 + 引燃 + 大招 + 任务传送）
// 行 3：只有大招（单格样式）
// 行 4：只有召唤师技能（闪现单格）
func makeR348MixedFiveRowCards() []spellTimerRowCard {
	return []spellTimerRowCard{
		{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 950, Latest: 950, State: spellTimerCooling, Progress: 0.60, Remaining: 230},
				{Key: "SummonerDot", Earliest: 810, Latest: 810, State: spellTimerCooling, Progress: 0.70, Remaining: 90},
			},
		},
		{
			Row: 1,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 940, Latest: 940, State: spellTimerCooling, Progress: 0.60, Remaining: 220},
				{Key: "SummonerTeleport", Earliest: 860, Latest: 900, State: spellTimerMaybe, Progress: 1.0, Remaining: 30},
				{Key: spellTimerKeyUltimate, Earliest: 790, Latest: 800, State: spellTimerCooling, Progress: 0.60, Remaining: 70},
			},
		},
		{
			Row: 2,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 960, Latest: 960, State: spellTimerCooling, Progress: 0.60, Remaining: 240},
				{Key: "SummonerDot", Earliest: 820, Latest: 820, State: spellTimerCooling, Progress: 0.70, Remaining: 100},
				{Key: spellTimerKeyUltimate, Earliest: 795, Latest: 805, State: spellTimerCooling, Progress: 0.60, Remaining: 75},
				{Key: spellTimerKeyQuestTeleport, Earliest: 880, Latest: 930, State: spellTimerMaybe, Progress: 1.0, Remaining: 40},
			},
		},
		{
			Row: 3,
			Spells: []spellTimerSpellView{
				{Key: spellTimerKeyUltimate, Earliest: 785, Latest: 795, State: spellTimerCooling, Progress: 0.60, Remaining: 65},
			},
		},
		{
			Row: 4,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 930, Latest: 930, State: spellTimerCooling, Progress: 0.60, Remaining: 210},
			},
		},
	}
}

// findR348SolidColorBoxInRect 在给定客户区矩形内查找精确匹配 col（alpha=255）的像素包围盒（返回客户区坐标）。
func findR348SolidColorBoxInRect(frame *spellTimerOverlayFrame, searchRect image.Rectangle, col color.RGBA) (image.Rectangle, bool) {
	minX, minY := math.MaxInt, math.MaxInt
	maxX, maxY := math.MinInt, math.MinInt
	found := false
	for y := searchRect.Min.Y; y < searchRect.Max.Y; y++ {
		ly := y - frame.Rect.Min.Y
		if ly < 0 || ly >= frame.Height {
			continue
		}
		for x := searchRect.Min.X; x < searchRect.Max.X; x++ {
			lx := x - frame.Rect.Min.X
			if lx < 0 || lx >= frame.Width {
				continue
			}
			off := (ly*frame.Width + lx) * 4
			b, g, r, a := frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]
			if a == 255 && r == col.R && g == col.G && b == col.B {
				found = true
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x+1 > maxX {
					maxX = x + 1
				}
				if y+1 > maxY {
					maxY = y + 1
				}
			}
		}
	}
	if !found {
		return image.Rectangle{}, false
	}
	return image.Rect(minX, minY, maxX, maxY), true
}

// probeR348SummonerTextBounds 从图标右侧沿槽位水平带探测时间文字左边 x 与次要文字右边界 textMaxX（客户区坐标）。
func probeR348SummonerTextBounds(frame *spellTimerOverlayFrame, cardRect, iconRect image.Rectangle, slotCenterY int) (textLeft, textMaxX int, ok bool) {
	ly := slotCenterY - frame.Rect.Min.Y
	if ly < 0 || ly >= frame.Height {
		return 0, 0, false
	}
	// 主时间文字为 #f4f6fb，紧跟在图标右侧
	textLeft = -1
	for x := iconRect.Max.X; x < cardRect.Max.X; x++ {
		lx := x - frame.Rect.Min.X
		if lx < 0 || lx >= frame.Width {
			continue
		}
		off := (ly*frame.Width + lx) * 4
		b, g, r, a := frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]
		if a == 255 && r == spellTimerColorPrimary.R && g == spellTimerColorPrimary.G && b == spellTimerColorPrimary.B {
			textLeft = x
			break
		}
	}
	if textLeft < 0 {
		return 0, 0, false
	}
	// 次要文字（「剩 x:xx」）为 #a9b4c7，右对齐到 textMaxX
	textMaxX = -1
	for x := textLeft; x < cardRect.Max.X; x++ {
		lx := x - frame.Rect.Min.X
		if lx < 0 || lx >= frame.Width {
			continue
		}
		off := (ly*frame.Width + lx) * 4
		b, g, r, a := frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]
		if a == 255 && r == spellTimerColorSecondary.R && g == spellTimerColorSecondary.G && b == spellTimerColorSecondary.B {
			textMaxX = x + 1
		}
	}
	if textMaxX < 0 {
		return 0, 0, false
	}
	return textLeft, textMaxX, true
}

// probeR348DividerX 在双行卡片两行槽位之间的空白横带里查找唯一提亮的 1px 竖分隔线（返回客户区 x）。
func probeR348DividerX(frame *spellTimerOverlayFrame, cardRect image.Rectangle, s float64) (int, bool) {
	iconSize := int(math.Round(spellTimerCardIconSizeU * s))
	if iconSize < 8 {
		iconSize = 8
	}
	padY := int(math.Round(8.5 * s))
	if padY < 3 {
		padY = 3
	}
	rowStep := int(math.Round(spellTimerCardRowStepU * s))
	if rowStep < iconSize+2 {
		rowStep = iconSize + 2
	}
	// 选第 1 行图标下沿到第 2 行图标上沿的中点：无图标无文字，只有底色和 1px 竖分隔线
	probeY := cardRect.Min.Y + padY + iconSize + (rowStep-iconSize)/2
	ly := probeY - frame.Rect.Min.Y
	if ly < 0 || ly >= frame.Height {
		return 0, false
	}
	// 避开左右圆角与 1px 边框，采样卡片内部最常见的背景像素作为基准
	xStart := cardRect.Min.X + 4
	xEnd := cardRect.Max.X - 4
	if xStart >= xEnd {
		return 0, false
	}
	type pxKey struct{ b, g, r, a uint8 }
	counts := make(map[pxKey]int)
	var bgPx pxKey
	bestCnt := 0
	for x := xStart; x < xEnd; x++ {
		lx := x - frame.Rect.Min.X
		off := (ly*frame.Width + lx) * 4
		k := pxKey{frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]}
		counts[k]++
		if counts[k] > bestCnt {
			bestCnt = counts[k]
			bgPx = k
		}
	}
	foundX := -1
	for x := xStart; x < xEnd; x++ {
		lx := x - frame.Rect.Min.X
		off := (ly*frame.Width + lx) * 4
		k := pxKey{frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]}
		if k != bgPx {
			if foundX >= 0 {
				return 0, false
			}
			foundX = x
		}
	}
	if foundX < 0 {
		return 0, false
	}
	return foundX, true
}

func TestR348P2MixedFiveRowsAlignmentAllResolutionsAndSides(t *testing.T) {
	icons := makeR348TestIcons()
	cards := makeR348MixedFiveRowCards()
	rast := r348ProbeRasterizer{}

	resolutions := []struct {
		name      string
		w, h      int
		s         float64
		expectMin int // 非窄屏为 0，窄屏为非零内收量（只用于检查是否触发内收）
		narrow    bool
	}{
		{"1920x1080", 1920, 1080, 0.75, 0, false},
		{"2560x1440", 2560, 1440, 1.0, 0, false},
		{"2880x1800", 2880, 1800, 1.25, 0, false},
		{"1024x768", 1024, 768, 768.0 / 1440.0, 1, true},
	}

	for _, res := range resolutions {
		for _, left := range []bool{false, true} {
			sideName := "right"
			if left {
				sideName = "left"
			}
			t.Run(res.name+"_"+sideName, func(t *testing.T) {
				panel := spellTimerPanel{
					cx:   float64(res.w) / 2.0,
					line: spellTimerLineY * res.s,
					s:    res.s,
				}
				renderer := newSpellTimerRenderer()
				frameDirect := renderSpellTimerOverlay(panel, left, res.w, res.h, cards, icons, rast)
				frameCached, reused := renderer.Render(panel, left, res.w, res.h, cards, icons, rast)
				if frameDirect == nil || frameCached == nil || reused {
					t.Fatalf("unexpected render result: direct=%v cached=%v reused=%v", frameDirect != nil, frameCached != nil, reused)
				}
				if frameDirect.Rect != frameCached.Rect || !bytes.Equal(frameDirect.BGRA, frameCached.BGRA) {
					t.Fatalf("cached Render and renderSpellTimerOverlay differ in pixels or bounds")
				}
				if len(frameDirect.Cards) != 5 {
					t.Fatalf("card count = %d, want 5", len(frameDirect.Cards))
				}

				cardByRow := make(map[int]image.Rectangle, 5)
				screenRect := image.Rect(0, 0, res.w, res.h)
				for i, pl := range frameDirect.Cards {
					cardByRow[pl.Row] = pl.Rect
					// 断言卡片全部在屏幕内且两两不重叠
					if !pl.Rect.In(screenRect) {
						t.Fatalf("row %d rect %v out of screen %v", pl.Row, pl.Rect, screenRect)
					}
					for j := i + 1; j < len(frameDirect.Cards); j++ {
						if pl.Rect.Overlaps(frameDirect.Cards[j].Rect) {
							t.Fatalf("row %d (%v) overlaps row %d (%v)", pl.Row, pl.Rect, frameDirect.Cards[j].Row, frameDirect.Cards[j].Rect)
						}
					}
				}

				// 1. 校验单格大招行（行 3）尺寸与位置基线，以及 5 行统一内收偏移量
				singleCardW := int(math.Round(spellTimerCardWidthU * res.s))
				oneCardH := int(math.Round(spellTimerCardOneHeightU * res.s))
				twoCardH := int(math.Round(spellTimerCardTwoHeightU * res.s))
				if cardByRow[3].Dx() != singleCardW || cardByRow[3].Dy() != oneCardH {
					t.Fatalf("row 3 (ult-only) size = %dx%d, want %dx%d", cardByRow[3].Dx(), cardByRow[3].Dy(), singleCardW, oneCardH)
				}
				// 额外校验「大招+任务传送无召唤师技能」也是 220u × 83u 单格样式
				ultAndQuestOnly := []spellTimerRowCard{{
					Row: 3,
					Spells: []spellTimerSpellView{
						{Key: spellTimerKeyUltimate, Earliest: 785, Latest: 795, State: spellTimerCooling, Progress: 0.60, Remaining: 65},
						{Key: spellTimerKeyQuestTeleport, Earliest: 880, Latest: 930, State: spellTimerMaybe, Progress: 1.0, Remaining: 40},
					},
				}}
				plUQ := computeSpellTimerCardRects(panel, left, res.w, res.h, ultAndQuestOnly)
				if len(plUQ) != 1 || plUQ[0].Rect.Dx() != singleCardW || plUQ[0].Rect.Dy() != twoCardH {
					t.Fatalf("ult+quest-only size = %+v, want %dx%d", plUQ, singleCardW, twoCardH)
				}

				// 计算未平移参考锚点，验证 5 行平移量完全一致
				var shifts [5]int
				if !left {
					rawX := int(math.Round(panel.cx + spellTimerCardRightOffset*res.s))
					for row := 0; row < 5; row++ {
						shifts[row] = cardByRow[row].Min.X - rawX
					}
				} else {
					anchorRight := int(math.Round(panel.cx - spellTimerCardLeftOffset*res.s))
					for row := 0; row < 5; row++ {
						shifts[row] = cardByRow[row].Max.X - anchorRight
					}
				}
				for row := 1; row < 5; row++ {
					if shifts[row] != shifts[0] {
						t.Fatalf("unified shift mismatch: row 0 shift=%d, row %d shift=%d (all=%v)", shifts[0], row, shifts[row], shifts)
					}
				}
				if res.narrow {
					if shifts[0] == 0 {
						t.Fatalf("expected non-zero inward shift on narrow %s %s", res.name, sideName)
					}
				} else {
					if shifts[0] != 0 {
						t.Fatalf("expected shift=0 on non-narrow %s %s, got %d", res.name, sideName, shifts[0])
					}
					// 非窄屏下行 3 位置与仅含行 3 基线完全一致
					baseRow3 := computeSpellTimerCardRects(panel, left, res.w, res.h, []spellTimerRowCard{cards[3]})
					if len(baseRow3) != 1 || baseRow3[0].Rect != cardByRow[3] {
						t.Fatalf("row 3 rect %v != baseline %+v", cardByRow[3], baseRow3)
					}
				}

				// 2. 校验所有含召唤师技能的行（行 0/1/2/4）：闪现图标左 x、时间文字左 x、textMaxX 完全一致（0px 误差）
				summonerRows := []int{0, 1, 2, 4}
				iconSize := int(math.Round(spellTimerCardIconSizeU * res.s))
				if iconSize < 8 {
					iconSize = 8
				}
				padY := int(math.Round(8.5 * res.s))
				if padY < 3 {
					padY = 3
				}
				var refIconMinX, refTextLeft, refTextMaxX int
				iconMinXs := make(map[int]int, len(summonerRows))
				textLefts := make(map[int]int, len(summonerRows))
				textMaxXs := make(map[int]int, len(summonerRows))

				for idx, row := range summonerRows {
					cr := cardByRow[row]
					flashBox, ok := findR348SolidColorBoxInRect(frameDirect, cr, r348ColFlash)
					if !ok {
						t.Fatalf("row %d: failed to locate Flash icon in rect %v", row, cr)
					}
					// 行 4 是单行高（垂直居中），行 0/1/2 闪现在第 1 槽位（cr.Min.Y + padY）
					slotCenterY := cr.Min.Y + padY + iconSize/2
					if row == 4 {
						slotCenterY = cr.Min.Y + cr.Dy()/2
					}
					tLeft, tMaxX, ok := probeR348SummonerTextBounds(frameDirect, cr, flashBox, slotCenterY)
					if !ok {
						t.Fatalf("row %d: failed to locate Flash text bounds in rect %v (flashBox=%v)", row, cr, flashBox)
					}
					iconMinXs[row] = flashBox.Min.X
					textLefts[row] = tLeft
					textMaxXs[row] = tMaxX
					if idx == 0 {
						refIconMinX, refTextLeft, refTextMaxX = flashBox.Min.X, tLeft, tMaxX
					}
				}

				t.Logf("[%s %s] shift=%d iconLeftX(row0/1/2/4)=%d/%d/%d/%d textLeftX(row0/1/2/4)=%d/%d/%d/%d textMaxX(row0/1/2/4)=%d/%d/%d/%d",
					res.name, sideName, shifts[0],
					iconMinXs[0], iconMinXs[1], iconMinXs[2], iconMinXs[4],
					textLefts[0], textLefts[1], textLefts[2], textLefts[4],
					textMaxXs[0], textMaxXs[1], textMaxXs[2], textMaxXs[4])

				for _, row := range summonerRows {
					if iconMinXs[row] != refIconMinX {
						t.Fatalf("row %d summoner icon Min.X = %d, want %d (0px diff from row 0)", row, iconMinXs[row], refIconMinX)
					}
					if textLefts[row] != refTextLeft {
						t.Fatalf("row %d summoner textLeft = %d, want %d (0px diff from row 0)", row, textLefts[row], refTextLeft)
					}
					if textMaxXs[row] != refTextMaxX {
						t.Fatalf("row %d summoner textMaxX = %d, want %d (0px diff from row 0)", row, textMaxXs[row], refTextMaxX)
					}
				}

				// 3. 校验双列行（行 1、行 2）大招/分隔线/召唤师技能相对顺序，以及大招第 1 行、任务传送第 2 行
				for _, row := range []int{1, 2} {
					cr := cardByRow[row]
					ultBox, ok := findR348SolidColorBoxInRect(frameDirect, cr, r348ColUlt)
					if !ok {
						t.Fatalf("row %d: failed to locate Ultimate icon in rect %v", row, cr)
					}
					divX, ok := probeR348DividerX(frameDirect, cr, res.s)
					if !ok {
						t.Fatalf("row %d: failed to locate column divider in rect %v", row, cr)
					}
					if !left {
						if !(ultBox.Min.X > divX && divX > textMaxXs[row]) {
							t.Fatalf("right-side row %d order invalid: ultIcon.Min.X=%d dividerX=%d summonerTextMaxX=%d (want ultIcon.Min.X > dividerX > summonerTextMaxX)",
								row, ultBox.Min.X, divX, textMaxXs[row])
						}
					} else {
						if !(ultBox.Max.X < divX && divX < iconMinXs[row]) {
							t.Fatalf("left-side row %d order invalid: ultIcon.Max.X=%d dividerX=%d summonerIcon.Min.X=%d (want ultIcon.Max.X < dividerX < summonerIcon.Min.X)",
								row, ultBox.Max.X, divX, iconMinXs[row])
						}
					}
					if row == 2 {
						questBox, ok := findR348SolidColorBoxInRect(frameDirect, cr, r348ColQuestTP)
						if !ok {
							t.Fatalf("row 2: failed to locate QuestTeleport icon in rect %v", cr)
						}
						if questBox.Min.X != ultBox.Min.X {
							t.Fatalf("row 2: quest icon Min.X=%d != ult icon Min.X=%d", questBox.Min.X, ultBox.Min.X)
						}
						if questBox.Min.Y <= ultBox.Min.Y {
							t.Fatalf("row 2: quest icon must be on row 2 below ult (ult.Min.Y=%d, quest.Min.Y=%d)", ultBox.Min.Y, questBox.Min.Y)
						}
					}
				}
			})
		}
	}
}

func TestR348P2RendererDirtyClearAndNoGhostingOnUltToggle(t *testing.T) {
	icons := makeR348TestIcons()
	rast := r348ProbeRasterizer{}

	cases := []struct {
		name string
		w, h int
		s    float64
		left bool
	}{
		{"2560x1440_right", 2560, 1440, 1.0, false},
		{"2560x1440_left", 2560, 1440, 1.0, true},
		{"1024x768_right", 1024, 768, 768.0 / 1440.0, false},
		{"1024x768_left", 1024, 768, 768.0 / 1440.0, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			panel := spellTimerPanel{
				cx:   float64(tc.w) / 2.0,
				line: spellTimerLineY * tc.s,
				s:    tc.s,
			}
			renderer := newSpellTimerRenderer()

			// 帧 1：行 1 暂无大招（单列），行 2 有大招+任务传送（双列，使总 bounds 已覆盖双列宽度）
			cards1 := makeR348MixedFiveRowCards()
			cards1[1].Spells = cards1[1].Spells[:2] // 去掉行 1 的大招
			f1, reused1 := renderer.Render(panel, tc.left, tc.w, tc.h, cards1, icons, rast)
			if f1 == nil || reused1 {
				t.Fatalf("frame 1 should render fresh")
			}
			w1 := renderSpellTimerOverlay(panel, tc.left, tc.w, tc.h, cards1, icons, rast)
			if !bytes.Equal(f1.BGRA, w1.BGRA) {
				t.Fatalf("frame 1 mismatch renderSpellTimerOverlay")
			}

			// 帧 2：行 1 新增大招（窄->宽），绝不能误复用帧 1
			cards2 := makeR348MixedFiveRowCards()
			f2, reused2 := renderer.Render(panel, tc.left, tc.w, tc.h, cards2, icons, rast)
			if f2 == nil || reused2 || f2 == f1 {
				t.Fatalf("frame 2 (ult added) must not reuse frame 1: reused=%v same=%v", reused2, f2 == f1)
			}
			w2 := renderSpellTimerOverlay(panel, tc.left, tc.w, tc.h, cards2, icons, rast)
			if f2.Rect != w2.Rect || !bytes.Equal(f2.BGRA, w2.BGRA) {
				t.Fatalf("frame 2 mismatch renderSpellTimerOverlay")
			}

			// 记录帧 2 中行 1 双列矩形
			var row1WideRect image.Rectangle
			for _, pl := range f2.Cards {
				if pl.Row == 1 {
					row1WideRect = pl.Rect
				}
			}

			// 帧 3：行 1 大招到期（State=spellTimerUp，宽->窄），行 2 仍保持双列（总 bounds 宽度不变，最容易留残影）
			cards3 := makeR348MixedFiveRowCards()
			cards3[1].Spells[2].State = spellTimerUp
			f3, reused3 := renderer.Render(panel, tc.left, tc.w, tc.h, cards3, icons, rast)
			if f3 == nil || reused3 || f3 == f2 {
				t.Fatalf("frame 3 (ult expired) must not reuse frame 2: reused=%v same=%v", reused3, f3 == f2)
			}
			w3 := renderSpellTimerOverlay(panel, tc.left, tc.w, tc.h, cards3, icons, rast)
			if f3.Rect != w3.Rect || !bytes.Equal(f3.BGRA, w3.BGRA) {
				t.Fatalf("frame 3 mismatch renderSpellTimerOverlay")
			}
			var row1NarrowRect image.Rectangle
			for _, pl := range f3.Cards {
				if pl.Row == 1 {
					row1NarrowRect = pl.Rect
				}
			}
			if row1NarrowRect.Dx() >= row1WideRect.Dx() {
				t.Fatalf("row 1 should shrink after ult expired: wide=%v narrow=%v", row1WideRect, row1NarrowRect)
			}

			// 计算旧大招区域（宽矩形减去新窄矩形的外侧带），断言每个像素全部清零透明（B=G=R=A=0，无残影）
			var clearedStrip image.Rectangle
			if !tc.left {
				clearedStrip = image.Rect(row1NarrowRect.Max.X, row1WideRect.Min.Y, row1WideRect.Max.X, row1WideRect.Max.Y)
			} else {
				clearedStrip = image.Rect(row1WideRect.Min.X, row1WideRect.Min.Y, row1NarrowRect.Min.X, row1WideRect.Max.Y)
			}
			if clearedStrip.Empty() {
				t.Fatalf("expected non-empty cleared strip for old ult area: wide=%v narrow=%v", row1WideRect, row1NarrowRect)
			}
			nonZero := countMatchingPixels(f3, clearedStrip, func(r, g, b, a uint8) bool {
				return r != 0 || g != 0 || b != 0 || a != 0
			})
			if nonZero != 0 {
				t.Fatalf("ghost pixels left in cleared old ult area %v: nonZero=%d", clearedStrip, nonZero)
			}

			// 帧 4：完全相同内容再次渲染应命中复用
			f4, reused4 := renderer.Render(panel, tc.left, tc.w, tc.h, cards3, icons, rast)
			if !reused4 || f4 != f3 {
				t.Fatalf("identical frame 4 should reuse frame 3")
			}

			// 帧 5：行 2 大招与任务传送也全部到期，所有双列消失 -> 整帧宽度收窄（窄屏下内收平移也随之更新）
			cards5 := makeR348MixedFiveRowCards()
			cards5[1].Spells = cards5[1].Spells[:2]
			cards5[2].Spells = cards5[2].Spells[:2]
			f5, reused5 := renderer.Render(panel, tc.left, tc.w, tc.h, cards5, icons, rast)
			if f5 == nil || reused5 || f5 == f3 {
				t.Fatalf("frame 5 (all dual removed) must redraw")
			}
			w5 := renderSpellTimerOverlay(panel, tc.left, tc.w, tc.h, cards5, icons, rast)
			if f5.Rect != w5.Rect || !bytes.Equal(f5.BGRA, w5.BGRA) {
				t.Fatalf("frame 5 mismatch renderSpellTimerOverlay")
			}
			if f5.Rect.Dx() >= f3.Rect.Dx() {
				t.Fatalf("frame 5 bounds width should shrink when all dual rows end: f3=%v f5=%v", f3.Rect, f5.Rect)
			}
		})
	}
}

// composeR348DualSidePreview 生成不含任何玩家名的高清晰双栏预览图（上：2560x1440 敌方在右侧默认；下：2560x1440 敌方在左侧镜像）。
func composeR348DualSidePreview(panel spellTimerPanel, cards []spellTimerRowCard, icons map[string]*MayhemPixelView) *image.RGBA {
	const fullW, fullH = 2560, 1440
	const cropY0, cropY1 = 370, 960
	const bandH = cropY1 - cropY0
	const gapH = 16

	rast := r345BitmapRasterizer{}
	rightFrame := renderSpellTimerOverlay(panel, false, fullW, fullH, cards, icons, rast)
	leftFrame := renderSpellTimerOverlay(panel, true, fullW, fullH, cards, icons, rast)
	rightCanvas := composeR345OverlayPreview(fullW, fullH, panel, false, rightFrame)
	leftCanvas := composeR345OverlayPreview(fullW, fullH, panel, true, leftFrame)

	out := image.NewRGBA(image.Rect(0, 0, fullW, bandH*2+gapH))
	draw.Draw(out, out.Bounds(), &image.Uniform{C: color.RGBA{R: 0x06, G: 0x09, B: 0x0e, A: 255}}, image.Point{}, draw.Src)
	draw.Draw(out, image.Rect(0, 0, fullW, bandH), rightCanvas, image.Pt(0, cropY0), draw.Src)
	draw.Draw(out, image.Rect(0, bandH+gapH, fullW, bandH*2+gapH), leftCanvas, image.Pt(0, cropY0), draw.Src)
	return out
}

func TestR348P2ExportPreviewPNG(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: spellTimerLineY, s: 1.0}
	icons := makeR348TestIcons()
	cards := makeR348MixedFiveRowCards()
	img := composeR348DualSidePreview(panel, cards, icons)

	outPath := os.Getenv("DL_R348_PREVIEW_OUT")
	if outPath == "" {
		outPath = filepath.Join(t.TempDir(), "r348-p2-ult-right-align.png")
	}
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create preview png %s: %v", outPath, err)
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatalf("encode preview png: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close preview png: %v", err)
	}
	// 回读验证有效 PNG
	rf, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("reopen preview png: %v", err)
	}
	defer rf.Close()
	decoded, err := png.Decode(rf)
	if err != nil {
		t.Fatalf("decode preview png: %v", err)
	}
	if decoded.Bounds().Dx() != 2560 || decoded.Bounds().Dy() != (960-370)*2+16 {
		t.Fatalf("unexpected preview png size: %v", decoded.Bounds())
	}
}

func TestR348P2LayoutSlotsZeroRoundingDriftAndSigFields(t *testing.T) {
	// 覆盖 1600x900 (s=0.625)，此处 round(314*s)=196 != round(220*s)+round(84*s)+round(10*s)=197，
	// 验证敌方在左侧通过 localRect.Max.X - singleCardW + padX 彻底消除 1px 整数取整漂移。
	cards := makeR348MixedFiveRowCards()
	scales := []struct {
		name string
		w, h int
		s    float64
	}{
		{"1600x900", 1600, 900, 900.0 / 1440.0},
		{"1920x1080", 1920, 1080, 0.75},
		{"2560x1440", 2560, 1440, 1.0},
		{"2880x1800", 2880, 1800, 1.25},
		{"1024x768", 1024, 768, 768.0 / 1440.0},
	}

	for _, sc := range scales {
		for _, left := range []bool{false, true} {
			panel := spellTimerPanel{cx: float64(sc.w) / 2.0, line: spellTimerLineY * sc.s, s: sc.s}
			pls := computeSpellTimerCardRects(panel, left, sc.w, sc.h, cards)
			var bounds image.Rectangle
			for i, pl := range pls {
				if i == 0 {
					bounds = pl.Rect
				} else {
					bounds = bounds.Union(pl.Rect)
				}
			}

			var refIconX, refTextLeft, refTextMaxX int
			haveRef := false
			for _, pl := range pls {
				localRect := pl.Rect.Sub(bounds.Min)
				items, divX := layoutSpellTimerCardSlots(localRect, cards[pl.Row].Spells, sc.s, left)
				if pl.Row == 3 {
					if divX != 0 {
						t.Fatalf("%s left=%v row 3 (ult-only) dividerX=%d, want 0", sc.name, left, divX)
					}
					continue
				}
				var summonerItem, ultItem *spellTimerSlotRenderItem
				for i := range items {
					it := items[i]
					if !it.compact && summonerItem == nil {
						c := it
						summonerItem = &c
					}
					if it.compact && it.spell.Key == spellTimerKeyUltimate {
						c := it
						ultItem = &c
					}
				}
				if summonerItem == nil {
					t.Fatalf("%s left=%v row %d missing summoner slot", sc.name, left, pl.Row)
				}
				absIconX := bounds.Min.X + summonerItem.iconRect.Min.X
				absTextLeft := bounds.Min.X + summonerItem.textLeft
				absTextMaxX := bounds.Min.X + summonerItem.textMaxX
				if !haveRef {
					refIconX, refTextLeft, refTextMaxX = absIconX, absTextLeft, absTextMaxX
					haveRef = true
				} else {
					if absIconX != refIconX || absTextLeft != refTextLeft || absTextMaxX != refTextMaxX {
						t.Fatalf("%s left=%v row %d drift: got (%d,%d,%d), want (%d,%d,%d)",
							sc.name, left, pl.Row, absIconX, absTextLeft, absTextMaxX, refIconX, refTextLeft, refTextMaxX)
					}
				}
				if pl.Row == 1 || pl.Row == 2 {
					if ultItem == nil || divX <= 0 {
						t.Fatalf("%s left=%v row %d missing ult/divider: ult=%v divX=%d", sc.name, left, pl.Row, ultItem != nil, divX)
					}
					if !left {
						if !(ultItem.iconRect.Min.X > divX && divX > summonerItem.textMaxX) {
							t.Fatalf("%s right row %d slot order: ult=%d div=%d sumMax=%d",
								sc.name, pl.Row, ultItem.iconRect.Min.X, divX, summonerItem.textMaxX)
						}
					} else {
						if !(ultItem.iconRect.Max.X < divX && divX < summonerItem.iconRect.Min.X) {
							t.Fatalf("%s left row %d slot order: ultMax=%d div=%d sumMin=%d",
								sc.name, pl.Row, ultItem.iconRect.Max.X, divX, summonerItem.iconRect.Min.X)
						}
					}
				}
			}
		}
	}

	// 验证可见签名对 dividerX、textLeft、textMaxX 变更均敏感
	base := spellTimerVisibleFrameSig{
		cards: []spellTimerVisibleCardSig{{
			row:      1,
			rect:     image.Rect(0, 0, 314, 83),
			dividerX: 216,
			spells: []spellTimerVisibleSpellSig{{
				slotRect: image.Rect(9, 9, 38, 38),
				textLeft: 46,
				textMaxX: 211,
			}},
		}},
	}
	diffDiv := base
	diffDiv.cards = append([]spellTimerVisibleCardSig(nil), base.cards...)
	diffDiv.cards[0].dividerX = 98
	if sameSpellTimerVisibleFrameSig(&base, &diffDiv) {
		t.Fatalf("signature must detect dividerX change")
	}
	diffTextLeft := base
	diffTextLeft.cards = append([]spellTimerVisibleCardSig(nil), base.cards...)
	diffTextLeft.cards[0].spells = append([]spellTimerVisibleSpellSig(nil), base.cards[0].spells...)
	diffTextLeft.cards[0].spells[0].textLeft = 50
	if sameSpellTimerVisibleFrameSig(&base, &diffTextLeft) {
		t.Fatalf("signature must detect textLeft change")
	}
	diffTextMaxX := base
	diffTextMaxX.cards = append([]spellTimerVisibleCardSig(nil), base.cards...)
	diffTextMaxX.cards[0].spells = append([]spellTimerVisibleSpellSig(nil), base.cards[0].spells...)
	diffTextMaxX.cards[0].spells[0].textMaxX = 200
	if sameSpellTimerVisibleFrameSig(&base, &diffTextMaxX) {
		t.Fatalf("signature must detect textMaxX change")
	}
}
