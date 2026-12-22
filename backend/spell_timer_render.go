package main

import (
	"fmt"
	"image"
	"image/color"
	"math"
)

// 工单第 6 节浮层几何与配色常量（单位 u：1440p 下 1 像素）。
const (
	spellTimerCardWidthU      = 220.0
	spellTimerCardOneHeightU  = 46.0
	spellTimerCardTwoHeightU  = 83.0
	spellTimerCardRadiusU     = 9.0
	spellTimerCardIconSizeU   = 29.0
	spellTimerCardRightOffset = 780.0
	spellTimerCardLeftOffset  = 784.0
	spellTimerCardCenterBaseY = 59.0
	spellTimerCardRowStepU    = 37.0
)

var (
	spellTimerColorBgTop     = color.RGBA{R: 0x1c, G: 0x23, B: 0x33, A: 238}
	spellTimerColorBgBottom  = color.RGBA{R: 0x0c, G: 0x0f, B: 0x16, A: 238}
	spellTimerColorBorder    = color.RGBA{R: 0x38, G: 0x45, B: 0x5f, A: 210}
	spellTimerColorPrimary   = color.RGBA{R: 0xf4, G: 0xf6, B: 0xfb, A: 255}
	spellTimerColorSecondary = color.RGBA{R: 0xa9, G: 0xb4, B: 0xc7, A: 255}
	spellTimerColorMaybe     = color.RGBA{R: 0xf6, G: 0xc8, B: 0x61, A: 255}
	spellTimerColorReady     = color.RGBA{R: 0x5f, G: 0xd9, B: 0x9a, A: 255}
)

// spellTimerTextStyle 描述浮层文字渲染样式。
type spellTimerTextStyle struct {
	SizePx    int
	Bold      bool
	Monospace bool
}

// spellTimerTextRasterizer 为可注入的文字光栅化接口：
// Windows 生产环境使用 GDI（Microsoft YaHei UI）画白字黑底取亮度当 alpha；跨平台测试注入简单假光栅器。
type spellTimerTextRasterizer interface {
	Measure(text string, style spellTimerTextStyle) (w, h int)
	Rasterize(text string, style spellTimerTextStyle) (alpha []byte, w, h int)
}

// spellTimerRowCard 描述需要绘制的某一行卡片数据。
type spellTimerRowCard struct {
	Row    int
	Spells []spellTimerSpellView
}

// spellTimerCardPlacement 记录某行卡片在客户区坐标中的最终位置。
type spellTimerCardPlacement struct {
	Row  int
	Rect image.Rectangle
}

// spellTimerOverlayFrame 为一帧已绘制好的预乘 BGRA 浮层位图。
type spellTimerOverlayFrame struct {
	Rect   image.Rectangle // 客户区坐标内的包围盒
	Width  int
	Height int
	BGRA   []byte // 预乘 alpha 的 32bpp top-down BGRA
	Cards  []spellTimerCardPlacement
}

// formatSpellTimerGameClock 按向上取整格式化游戏时间 mm:ss。
func formatSpellTimerGameClock(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	m, s := spellTimerClock(sec)
	return fmt.Sprintf("%02d:%02d", m, s)
}

// formatSpellTimerRemaining 按向上取整格式化剩余时间 m:ss。
func formatSpellTimerRemaining(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	m, s := spellTimerClock(sec)
	return fmt.Sprintf("%d:%02d", m, s)
}

// spellTimerCardTexts 返回工单第 6 节规定的三种状态文案与颜色（不含任何算法说明）。
func spellTimerCardTexts(sp spellTimerSpellView) (primaryText string, primaryColor color.RGBA, secondaryText string, secondaryColor color.RGBA) {
	switch sp.State {
	case spellTimerUp:
		return "已就绪", spellTimerColorReady, "", spellTimerColorSecondary
	case spellTimerMaybe:
		return "可能就绪", spellTimerColorMaybe, "最晚 " + formatSpellTimerGameClock(sp.Latest), spellTimerColorSecondary
	default:
		return formatSpellTimerGameClock(sp.Earliest), spellTimerColorPrimary, "剩 " + formatSpellTimerRemaining(sp.Remaining), spellTimerColorSecondary
	}
}

// computeSpellTimerCardRects 计算每个有记录的敌方行对应的卡片矩形（客户区物理像素），超出画面时往里收。
func computeSpellTimerCardRects(panel spellTimerPanel, left bool, clientW, clientH int, cards []spellTimerRowCard) []spellTimerCardPlacement {
	if panel.s <= 0 || clientW <= 0 || clientH <= 0 || len(cards) == 0 {
		return nil
	}
	s := panel.s
	cardW := int(math.Round(spellTimerCardWidthU * s))
	if cardW < 1 {
		cardW = 1
	}
	if cardW > clientW {
		cardW = clientW
	}

	var cardX int
	if !left {
		// 敌方在右侧：卡片左边 = cx + 780*s
		cardX = int(math.Round(panel.cx + spellTimerCardRightOffset*s))
	} else {
		// 敌方在左侧：卡片右边 = cx - 784*s
		cardX = int(math.Round(panel.cx-spellTimerCardLeftOffset*s)) - cardW
	}
	if cardX < 0 {
		cardX = 0
	}
	if cardX+cardW > clientW {
		cardX = clientW - cardW
	}

	placements := make([]spellTimerCardPlacement, 0, len(cards))
	for _, c := range cards {
		if len(c.Spells) == 0 || c.Row < 0 || c.Row > 4 {
			continue
		}
		var hU float64
		switch len(c.Spells) {
		case 1:
			hU = spellTimerCardOneHeightU
		case 2:
			hU = spellTimerCardTwoHeightU
		default:
			hU = spellTimerCardOneHeightU + float64(len(c.Spells)-1)*spellTimerCardRowStepU
		}
		cardH := int(math.Round(hU * s))
		if cardH < 1 {
			cardH = 1
		}
		if cardH > clientH {
			cardH = clientH
		}
		centerY := panel.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*float64(c.Row))*s
		cardY := int(math.Round(centerY - float64(cardH)/2))
		if cardY < 0 {
			cardY = 0
		}
		if cardY+cardH > clientH {
			cardY = clientH - cardH
		}
		placements = append(placements, spellTimerCardPlacement{
			Row:  c.Row,
			Rect: image.Rect(cardX, cardY, cardX+cardW, cardY+cardH),
		})
	}
	return placements
}

// renderSpellTimerOverlay 将所有有记录的行卡片纯 Go 渲染到预乘 BGRA 缓冲。
func renderSpellTimerOverlay(
	panel spellTimerPanel,
	left bool,
	clientW, clientH int,
	cards []spellTimerRowCard,
	icons map[string]*MayhemPixelView,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	placements := computeSpellTimerCardRects(panel, left, clientW, clientH, cards)
	if len(placements) == 0 {
		return nil
	}

	var bounds image.Rectangle
	for i, pl := range placements {
		if i == 0 {
			bounds = pl.Rect
		} else {
			bounds = bounds.Union(pl.Rect)
		}
	}
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	buf := make([]byte, w*h*4)

	cardByRow := make(map[int]spellTimerRowCard, len(cards))
	for _, c := range cards {
		if len(c.Spells) > 0 {
			cardByRow[c.Row] = c
		}
	}

	s := panel.s
	radius := spellTimerCardRadiusU * s
	iconSize := int(math.Round(spellTimerCardIconSizeU * s))
	if iconSize < 8 {
		iconSize = 8
	}
	padX := int(math.Round(9.0 * s))
	if padX < 4 {
		padX = 4
	}
	padY := int(math.Round(8.5 * s))
	if padY < 3 {
		padY = 3
	}
	rowStep := int(math.Round(spellTimerCardRowStepU * s))
	if rowStep < iconSize+2 {
		rowStep = iconSize + 2
	}
	primaryFontPx := int(math.Round(18.0 * s))
	if primaryFontPx < 10 {
		primaryFontPx = 10
	}
	secondaryFontPx := int(math.Round(13.0 * s))
	if secondaryFontPx < 9 {
		secondaryFontPx = 9
	}

	for _, pl := range placements {
		localRect := pl.Rect.Sub(bounds.Min)
		drawSpellTimerRoundedCard(buf, w, h, localRect, radius)

		card := cardByRow[pl.Row]
		for idx, sp := range card.Spells {
			slotY := localRect.Min.Y + padY + idx*rowStep
			if len(card.Spells) == 1 {
				slotY = localRect.Min.Y + (localRect.Dy()-iconSize)/2
			}
			iconRect := image.Rect(localRect.Min.X+padX, slotY, localRect.Min.X+padX+iconSize, slotY+iconSize)
			drawSpellTimerIcon(buf, w, h, iconRect, icons[sp.Key], sp.State, sp.Progress, 4.0*s)

			primaryText, primaryColor, secondaryText, secondaryColor := spellTimerCardTexts(sp)
			textLeft := iconRect.Max.X + int(math.Round(8.0*s))
			textRight := localRect.Max.X - padX
			slotCenterY := iconRect.Min.Y + iconRect.Dy()/2

			if rasterizer != nil {
				pStyle := spellTimerTextStyle{SizePx: primaryFontPx, Bold: true, Monospace: sp.State == spellTimerCooling}
				if alpha, tw, th := rasterizer.Rasterize(primaryText, pStyle); tw > 0 && th > 0 {
					tx := textLeft
					ty := slotCenterY - th/2
					blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, primaryColor, localRect)
				}
				if secondaryText != "" {
					sStyle := spellTimerTextStyle{SizePx: secondaryFontPx, Bold: false, Monospace: true}
					if alpha, tw, th := rasterizer.Rasterize(secondaryText, sStyle); tw > 0 && th > 0 {
						tx := textRight - tw
						if tx < textLeft {
							tx = textLeft
						}
						ty := slotCenterY - th/2
						blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, secondaryColor, localRect)
					}
				}
			}
		}
	}

	return &spellTimerOverlayFrame{
		Rect:   bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
}

// drawSpellTimerRoundedCard 绘制圆角深色渐变底卡片与 1px 边框（预乘 BGRA）。
func drawSpellTimerRoundedCard(buf []byte, bufW, bufH int, rect image.Rectangle, radius float64) {
	if rect.Empty() {
		return
	}
	maxR := math.Min(float64(rect.Dx()), float64(rect.Dy())) / 2
	if radius > maxR {
		radius = maxR
	}
	if radius < 0 {
		radius = 0
	}
	dySpan := math.Max(1, float64(rect.Dy()-1))
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y < 0 || y >= bufH {
			continue
		}
		t := float64(y-rect.Min.Y) / dySpan
		bgR := lerpU8(spellTimerColorBgTop.R, spellTimerColorBgBottom.R, t)
		bgG := lerpU8(spellTimerColorBgTop.G, spellTimerColorBgBottom.G, t)
		bgB := lerpU8(spellTimerColorBgTop.B, spellTimerColorBgBottom.B, t)
		bgA := lerpU8(spellTimerColorBgTop.A, spellTimerColorBgBottom.A, t)

		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < 0 || x >= bufW {
				continue
			}
			dist := signedDistRoundedRect(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, float64(rect.Dx()), float64(rect.Dy()), radius)
			cov := spellTimerClamp01(0.5 - dist)
			if cov <= 0 {
				continue
			}
			r, g, b, a := bgR, bgG, bgB, bgA
			if dist > -1.2 {
				// 细边框轻微提亮边缘
				r = lerpU8(r, spellTimerColorBorder.R, 0.55)
				g = lerpU8(g, spellTimerColorBorder.G, 0.55)
				b = lerpU8(b, spellTimerColorBorder.B, 0.55)
			}
			finalA := uint8(math.Round(float64(a) * cov))
			blendPremulBGRA(buf, (y*bufW+x)*4, r, g, b, finalA)
		}
	}
}

// drawSpellTimerIcon 绘制技能图标：冷却中按进度自下而上从暗转亮，可能就绪/已就绪全亮。
func drawSpellTimerIcon(buf []byte, bufW, bufH int, rect image.Rectangle, icon *MayhemPixelView, state spellTimerState, progress float64, cornerR float64) {
	if rect.Empty() {
		return
	}
	if progress < 0 {
		progress = 0
	} else if progress > 1 {
		progress = 1
	}
	// 亮区从底部向上推进：y >= splitY 为亮区（已过冷却比例），上方为暗区
	splitY := float64(rect.Max.Y) - progress*float64(rect.Dy())
	if state == spellTimerMaybe || state == spellTimerUp {
		splitY = float64(rect.Min.Y) - 1
	}

	maxR := math.Min(float64(rect.Dx()), float64(rect.Dy())) / 2
	if cornerR > maxR {
		cornerR = maxR
	}

	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y < 0 || y >= bufH {
			continue
		}
		v := (float64(y-rect.Min.Y) + 0.5) / float64(rect.Dy())
		brightness := 1.0
		if state == spellTimerCooling && float64(y)+0.5 < splitY {
			brightness = 0.36
		}
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < 0 || x >= bufW {
				continue
			}
			dist := signedDistRoundedRect(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, float64(rect.Dx()), float64(rect.Dy()), cornerR)
			cov := spellTimerClamp01(0.5 - dist)
			if cov <= 0 {
				continue
			}
			var sr, sg, sb uint8
			if icon != nil && !icon.Bounds.Empty() {
				u := (float64(x-rect.Min.X) + 0.5) / float64(rect.Dx())
				sx := icon.Bounds.Min.X + int(u*float64(icon.Bounds.Dx()))
				sy := icon.Bounds.Min.Y + int(v*float64(icon.Bounds.Dy()))
				if sx >= icon.Bounds.Max.X {
					sx = icon.Bounds.Max.X - 1
				}
				if sy >= icon.Bounds.Max.Y {
					sy = icon.Bounds.Max.Y - 1
				}
				sr, sg, sb, _ = icon.PixelRGB(sx, sy)
			} else {
				// 缺图标时的中性占位块
				sr, sg, sb = 0x4b, 0x5c, 0x7a
			}
			r := uint8(math.Round(float64(sr) * brightness))
			g := uint8(math.Round(float64(sg) * brightness))
			b := uint8(math.Round(float64(sb) * brightness))
			a := uint8(math.Round(255.0 * cov))
			blendPremulBGRA(buf, (y*bufW+x)*4, r, g, b, a)
		}
	}
}

func blendSpellTimerAlphaMask(buf []byte, bufW, bufH, x0, y0, mw, mh int, mask []byte, col color.RGBA, clip image.Rectangle) {
	if len(mask) < mw*mh || mw <= 0 || mh <= 0 {
		return
	}
	for my := 0; my < mh; my++ {
		y := y0 + my
		if y < clip.Min.Y || y >= clip.Max.Y || y < 0 || y >= bufH {
			continue
		}
		for mx := 0; mx < mw; mx++ {
			x := x0 + mx
			if x < clip.Min.X || x >= clip.Max.X || x < 0 || x >= bufW {
				continue
			}
			ma := mask[my*mw+mx]
			if ma == 0 {
				continue
			}
			a := uint8((int(ma) * int(col.A) + 127) / 255)
			blendPremulBGRA(buf, (y*bufW+x)*4, col.R, col.G, col.B, a)
		}
	}
}

// blendPremulBGRA 使用 Porter-Duff SourceOver 将非预乘的 (r,g,b,a) 混合到预乘 BGRA 像素上。
func blendPremulBGRA(buf []byte, off int, r, g, b, a uint8) {
	if a == 0 {
		return
	}
	if a == 255 {
		buf[off] = b
		buf[off+1] = g
		buf[off+2] = r
		buf[off+3] = 255
		return
	}
	sa := int(a)
	inv := 255 - sa
	srcB := (int(b)*sa + 127) / 255
	srcG := (int(g)*sa + 127) / 255
	srcR := (int(r)*sa + 127) / 255

	dstB := int(buf[off])
	dstG := int(buf[off+1])
	dstR := int(buf[off+2])
	dstA := int(buf[off+3])

	buf[off] = clampByte(srcB + (dstB*inv+127)/255)
	buf[off+1] = clampByte(srcG + (dstG*inv+127)/255)
	buf[off+2] = clampByte(srcR + (dstR*inv+127)/255)
	buf[off+3] = clampByte(sa + (dstA*inv+127)/255)
}

func signedDistRoundedRect(px, py, w, h, r float64) float64 {
	cx, cy := w/2, h/2
	qx := math.Abs(px-cx) - (cx - r)
	qy := math.Abs(py-cy) - (cy - r)
	ox := math.Max(qx, 0)
	oy := math.Max(qy, 0)
	return math.Hypot(ox, oy) + math.Min(math.Max(qx, qy), 0) - r
}

func lerpU8(a, b uint8, t float64) uint8 {
	return uint8(math.Round(float64(a) + (float64(b)-float64(a))*spellTimerClamp01(t)))
}

func spellTimerClamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func clampByte(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

// spellTimerFakeRasterizer 用于跨平台渲染单元测试的确定性文字光栅器。
type spellTimerFakeRasterizer struct{}

func (spellTimerFakeRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	runes := len([]rune(text))
	if runes == 0 {
		return 0, 0
	}
	cw := style.SizePx * 6 / 10
	if cw < 4 {
		cw = 4
	}
	return runes * cw, style.SizePx
}

func (r spellTimerFakeRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	w, h := r.Measure(text, style)
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	alpha := make([]byte, w*h)
	// 在每个字符格子中心绘制实心矩形，便于像素级断言文字区域被正确着色。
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
		y0 := h / 5
		y1 := h - h/5
		if y1 <= y0 {
			y0, y1 = 0, h
		}
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				alpha[y*w+x] = 255
			}
		}
	}
	return alpha, w, h
}
