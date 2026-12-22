package main

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"testing"
)

// cloneSpellTimerRGBA 把 MayhemPixelView 复制为可写 RGBA 图像（保留原始左上角坐标）。
func cloneSpellTimerRGBA(v MayhemPixelView) *image.RGBA {
	dst := image.NewRGBA(v.Bounds)
	for y := v.Bounds.Min.Y; y < v.Bounds.Max.Y; y++ {
		for x := v.Bounds.Min.X; x < v.Bounds.Max.X; x++ {
			r, g, b, _ := v.PixelRGB(x, y)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return dst
}

// buildLeftSideEnemyView 用现有右侧敌方素材合成「敌方在左侧」的面板视图（含缺口与完整左侧 5 行）。
func buildLeftSideEnemyView(t *testing.T, fx spellTimerFixture) (MayhemPixelView, int) {
	t.Helper()
	srcView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	src := cloneSpellTimerRGBA(srcView)
	s := fx.Expect.Scale
	shiftX := int(math.Round((spellTimerIconLeftX - spellTimerIconRightX) * s)) // -719.2 * s

	// 合成图覆盖左侧敌方区域、中间缺口区域以及右侧空白干扰区域。
	minX := src.Bounds().Min.X + shiftX - 40
	if minX < 0 {
		minX = 0
	}
	maxX := src.Bounds().Max.X
	minY := src.Bounds().Min.Y
	maxY := src.Bounds().Max.Y
	canvas := image.NewRGBA(image.Rect(minX, minY, maxX, maxY))
	// 用深色背景填充画布
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.RGBA{R: 16, G: 20, B: 28, A: 255}}, image.Point{}, draw.Src)

	// 复制缺口区域（cx 附近 ±60u, line 上下 [-20u, +30u]）
	notchRect := image.Rect(
		int(math.Floor(fx.Expect.Cx-60*s)),
		int(math.Floor(fx.Expect.Line-20*s)),
		int(math.Ceil(fx.Expect.Cx+60*s)),
		int(math.Ceil(fx.Expect.Line+30*s)),
	).Intersect(src.Bounds())
	draw.Draw(canvas, notchRect, src, notchRect.Min, draw.Src)

	// 复制右侧敌方 5 行区域到左侧（偏移 shiftX）
	rightStartX := int(math.Floor(fx.Expect.Cx + 2*s))
	rightRowsRect := image.Rect(rightStartX, int(math.Floor(fx.Expect.Line+15*s)), src.Bounds().Max.X, src.Bounds().Max.Y).Intersect(src.Bounds())
	leftTarget := rightRowsRect.Add(image.Pt(shiftX, 0)).Intersect(canvas.Bounds())
	draw.Draw(canvas, leftTarget, src, leftTarget.Min.Sub(image.Pt(shiftX, 0)), draw.Src)

	clientW := maxX + 100
	if clientW < 2880 {
		clientW = 2880
	}
	return NewMayhemPixelViewFromImage(canvas, canvas.Bounds().Min), clientW
}

// buildShuffledRowsView 按 perm[新行号] = 原行号 重排 5 行的像素，用于验证行顺序打乱时的识别。
func buildShuffledRowsView(t *testing.T, fx spellTimerFixture, perm [5]int) MayhemPixelView {
	t.Helper()
	srcView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	src := cloneSpellTimerRGBA(srcView)
	dst := cloneSpellTimerRGBA(srcView)
	s := fx.Expect.Scale
	pitch := spellTimerRowPitch * s
	rowX0 := int(math.Floor(fx.Expect.Cx + 2*s))
	rowX1 := src.Bounds().Max.X

	for newRow := 0; newRow < 5; newRow++ {
		oldRow := perm[newRow]
		srcY0 := int(math.Round(fx.Expect.Line + (15+spellTimerRowPitch*float64(oldRow))*s))
		dstY0 := int(math.Round(fx.Expect.Line + (15+spellTimerRowPitch*float64(newRow))*s))
		h := int(math.Round(pitch))
		dstRect := image.Rect(rowX0, dstY0, rowX1, dstY0+h).Intersect(dst.Bounds())
		srcPt := image.Pt(rowX0, srcY0+(dstRect.Min.Y-dstY0))
		draw.Draw(dst, dstRect, src, srcPt, draw.Src)
	}
	return NewMayhemPixelViewFromImage(dst, dst.Bounds().Min)
}

func TestSpellTimerLocatePracticeToolOneToFiveEnemies(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[0] // open-08-before.jpg
	v := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	s := fx.Expect.Scale

	for count := 1; count <= 5; count++ {
		var enemies []spellTimerEnemy
		var names []string
		for i := 0; i < count; i++ {
			r := fx.Rows[i]
			names = append(names, r.Champion)
			enemies = append(enemies, spellTimerEnemy{
				face:  spellTimerTestFace(t, r.Champion),
				icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
			})
		}
		hint := spellTimerPanel{fx.Expect.Cx + 2.0, fx.Expect.Line - 1.5, s}
		got, ok := locateSpellTimerPanel(v, 2880, fx.ClientHeight, &hint, enemies)
		if !ok {
			t.Fatalf("训练模式 %d 个敌人定位失败", count)
		}
		if got.left {
			t.Fatalf("训练模式 %d 个敌人误判为左侧", count)
		}
		matched := 0
		for row, idx := range got.rows {
			if idx >= 0 {
				matched++
				if names[idx] != fx.Rows[row].Champion {
					t.Errorf("训练模式 %d 个敌人：第 %d 行认成 %s，应为 %s", count, row, names[idx], fx.Rows[row].Champion)
				}
			}
		}
		if matched != count {
			t.Errorf("训练模式 %d 个敌人仅认出 %d 个", count, matched)
		}
		// 校验定位后的点击判格准确命中第 0 行两个技能
		for slot := 0; slot < 2; slot++ {
			x, y := spellTimerIconXY(got.panel, false, 0, slot)
			c := spellTimerIconSize * got.panel.s / 2
			gr, gs, hit := hitSpellTimerIcon(got.panel, false, x+c, y+c)
			if !hit || gr != 0 || gs != slot {
				t.Errorf("训练模式 %d 个敌人：第 0 行格 %d 判格失败 (%d,%d,%v)", count, slot, gr, gs, hit)
			}
		}
	}
}

func TestSpellTimerLocateEnemyOnLeftSide(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[3] // open-12-before.jpg
	v, clientW := buildLeftSideEnemyView(t, fx)
	s := fx.Expect.Scale

	for _, count := range []int{5, 3, 1} {
		var enemies []spellTimerEnemy
		var names []string
		for i := 0; i < count; i++ {
			r := fx.Rows[i]
			names = append(names, r.Champion)
			enemies = append(enemies, spellTimerEnemy{
				face:  spellTimerTestFace(t, r.Champion),
				icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
			})
		}
		hint := spellTimerPanel{fx.Expect.Cx - 1.5, fx.Expect.Line + 1.5, s}
		got, ok := locateSpellTimerPanel(v, clientW, fx.ClientHeight, &hint, enemies)
		if !ok {
			t.Fatalf("敌方在左侧（%d 人）定位失败", count)
		}
		if !got.left {
			t.Fatalf("敌方在左侧（%d 人）却被判为右侧", count)
		}
		matched := 0
		for row, idx := range got.rows {
			if idx >= 0 {
				matched++
				if names[idx] != fx.Rows[row].Champion {
					t.Errorf("敌方在左侧（%d 人）：第 %d 行认成 %s，应为 %s", count, row, names[idx], fx.Rows[row].Champion)
				}
			}
		}
		if matched != count {
			t.Errorf("敌方在左侧（%d 人）仅认出 %d 人", count, matched)
		}
		for row := 0; row < count; row++ {
			for slot := 0; slot < 2; slot++ {
				x, y := spellTimerIconXY(got.panel, true, row, slot)
				c := spellTimerIconSize * got.panel.s / 2
				gr, gs, hit := hitSpellTimerIcon(got.panel, true, x+c, y+c)
				if !hit || gr != row || gs != slot {
					t.Errorf("敌方在左侧：行 %d 格 %d 判格失败 (%d,%d,%v)", row, slot, gr, gs, hit)
				}
			}
		}
	}
}

func TestSpellTimerLocateShuffledRows(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[3] // open-12-before.jpg
	perm := [5]int{3, 0, 4, 1, 2}      // 新第 0 行放原第 3 行，以此类推
	v := buildShuffledRowsView(t, fx, perm)

	var enemies []spellTimerEnemy
	for _, r := range fx.Rows {
		enemies = append(enemies, spellTimerEnemy{
			face:  spellTimerTestFace(t, r.Champion),
			icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
		})
	}
	hint := spellTimerPanel{fx.Expect.Cx + 1, fx.Expect.Line - 1, fx.Expect.Scale}
	got, ok := locateSpellTimerPanel(v, 2880, fx.ClientHeight, &hint, enemies)
	if !ok {
		t.Fatal("行顺序打乱后定位失败")
	}
	for newRow := 0; newRow < 5; newRow++ {
		if got.rows[newRow] != perm[newRow] {
			t.Errorf("打乱后第 %d 行认成敌人 %d，应为 %d", newRow, got.rows[newRow], perm[newRow])
		}
	}
}

func TestSpellTimerLocateDeadAndFoggedPortraits(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fx := loadSpellTimerFixtures(t)[3] // open-12-before.jpg
	srcView := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
	img := cloneSpellTimerRGBA(srcView)
	s := fx.Expect.Scale
	faceN := spellTimerFaceSize * s

	// 第 0、2 行模拟死亡：头像中央盖灰框与亮色倒计时条（落在遮罩挖空区域 |X|<0.46, |Y|<0.52 内）
	for _, row := range []int{0, 2} {
		fxCenter := fx.Expect.Cx + spellTimerFaceRightX*s
		fyCenter := fx.Expect.Line + (spellTimerFaceY+spellTimerRowPitch*float64(row))*s
		hw := int(math.Floor(faceN * 0.5 * 0.40))
		hh := int(math.Floor(faceN * 0.5 * 0.45))
		cx, cy := int(math.Round(fxCenter)), int(math.Round(fyCenter))
		for y := cy - hh; y <= cy+hh; y++ {
			for x := cx - hw; x <= cx+hw; x++ {
				c := color.RGBA{R: 72, G: 72, B: 72, A: 255}
				if math.Abs(float64(x-cx)) < float64(hw)*0.35 && math.Abs(float64(y-cy)) < float64(hh)*0.55 {
					c = color.RGBA{R: 235, G: 60, B: 60, A: 255} // 模拟红色复活数字
				}
				if image.Pt(x, y).In(img.Bounds()) {
					img.SetRGBA(x, y, c)
				}
			}
		}
	}

	// 第 1、3、4 行模拟不在视野（战争迷雾变暗：亮度衰减至 45%）
	for _, row := range []int{1, 3, 4} {
		fxCenter := fx.Expect.Cx + spellTimerFaceRightX*s
		fyCenter := fx.Expect.Line + (spellTimerFaceY+spellTimerRowPitch*float64(row))*s
		half := int(math.Ceil(faceN / 2))
		cx, cy := int(math.Round(fxCenter)), int(math.Round(fyCenter))
		for y := cy - half; y <= cy+half; y++ {
			for x := cx - half; x <= cx+half; x++ {
				if !image.Pt(x, y).In(img.Bounds()) {
					continue
				}
				c := img.RGBAAt(x, y)
				img.SetRGBA(x, y, color.RGBA{
					R: uint8(float64(c.R) * 0.45),
					G: uint8(float64(c.G) * 0.45),
					B: uint8(float64(c.B) * 0.45),
					A: 255,
				})
			}
		}
	}

	modified := NewMayhemPixelViewFromImage(img, img.Bounds().Min)
	var enemies []spellTimerEnemy
	for _, r := range fx.Rows {
		enemies = append(enemies, spellTimerEnemy{
			face:  spellTimerTestFace(t, r.Champion),
			icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
		})
	}
	hint := spellTimerPanel{fx.Expect.Cx, fx.Expect.Line, s}
	got, ok := locateSpellTimerPanel(modified, 2880, fx.ClientHeight, &hint, enemies)
	if !ok {
		t.Fatal("死亡/变暗头像场景定位失败")
	}
	if got.rows != [5]int{0, 1, 2, 3, 4} {
		t.Errorf("死亡/变暗头像场景认行结果不对：%v", got.rows)
	}
}

func TestSpellTimerClosedScreenshotsNeverFalsePositive(t *testing.T) {
	icon := spellTimerTestIcons(t)
	fixtures := loadSpellTimerFixtures(t)
	refRows := fixtures[0].Rows
	var enemies []spellTimerEnemy
	for _, r := range refRows {
		enemies = append(enemies, spellTimerEnemy{
			face:  spellTimerTestFace(t, r.Champion),
			icons: [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])},
		})
	}

	closedCount := 0
	for _, fx := range fixtures {
		if fx.Kind != "closed" {
			continue
		}
		closedCount++
		v := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
		// 不带 hint（走全流程：默认位置 -> 全图 -> 多档缩放）也不得误认
		if got, ok := locateSpellTimerPanel(v, 2880, fx.ClientHeight, nil, enemies); ok {
			t.Errorf("%s 未开面板（无 hint）却误认成功：%+v", fx.File, got)
		}
	}
	if closedCount == 0 {
		t.Fatal("未找到 closed 夹具")
	}

	// 额外合成一张带金色横线但无真实面板的干扰图，也不得误认
	fake := image.NewRGBA(image.Rect(1190, 283, 1690, 783))
	draw.Draw(fake, fake.Bounds(), &image.Uniform{C: color.RGBA{R: 30, G: 25, B: 18, A: 255}}, image.Point{}, draw.Src)
	for x := 1250; x < 1630; x++ {
		for y := 506; y < 514; y++ {
			fake.SetRGBA(x, y, color.RGBA{R: 210, G: 170, B: 60, A: 255})
		}
	}
	fakeView := NewMayhemPixelViewFromImage(fake, fake.Bounds().Min)
	if got, ok := locateSpellTimerPanel(fakeView, 2880, 1800, nil, enemies); ok {
		t.Errorf("合成金色干扰图被误认为已开面板：%+v", got)
	}
}
