package main

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"reflect"
	"sync"
)

// 工单第 6 节、R345 P4 与 R348 P2 浮层几何与配色常量（单位 u：1440p 下 1 像素）。
const (
	spellTimerCardWidthU        = 220.0
	spellTimerCardLeftColWidthU = 84.0 // 大招/任务传送紧凑列宽：图标 29u + 间距 5u + 就绪时间 50u（R348 P2 移至召唤师技能外侧）
	spellTimerCardColGapU       = 10.0 // 双列分隔间距（含 1px 细竖线）
	spellTimerCardOneHeightU    = 46.0
	spellTimerCardTwoHeightU    = 83.0
	spellTimerCardRadiusU       = 9.0
	spellTimerCardIconSizeU     = 29.0
	spellTimerCardRightOffset   = 780.0
	spellTimerCardLeftOffset    = 784.0
	spellTimerCardCenterBaseY   = 59.0
	spellTimerCardRowStepU      = 37.0
)

var (
	spellTimerColorBgTop     = color.RGBA{R: 0x1c, G: 0x23, B: 0x33, A: 238}
	spellTimerColorBgBottom  = color.RGBA{R: 0x0c, G: 0x0f, B: 0x16, A: 238}
	spellTimerColorBorder    = color.RGBA{R: 0x38, G: 0x45, B: 0x5f, A: 210}
	spellTimerColorPrimary   = color.RGBA{R: 0xf4, G: 0xf6, B: 0xfb, A: 255}
	spellTimerColorSecondary = color.RGBA{R: 0xa9, G: 0xb4, B: 0xc7, A: 255}
	spellTimerColorMaybe     = color.RGBA{R: 0xf6, G: 0xc8, B: 0x61, A: 255}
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

const (
	spellTimerMaxCardCache = 32
	spellTimerMaxIconCache = 64
)

type spellTimerCardCacheKey struct {
	w          int
	h          int
	radiusBits uint64
}

type spellTimerIconCacheKey struct {
	icon        *MayhemPixelView
	bounds      image.Rectangle
	w           int
	h           int
	cornerRBits uint64
}

type spellTimerCachedIcon struct {
	w      int
	h      int
	bright []byte // 非预乘 RGBA，长度 w*h*4，cov<=0 时 A=0
	dark   []byte // 非预乘 RGBA（暗态 0.36 亮度），长度 w*h*4，cov<=0 时 A=0
}

type spellTimerVisibleSpellSig struct {
	icon           *MayhemPixelView
	iconBounds     image.Rectangle
	darkRows       int
	primaryText    string
	primaryColor   color.RGBA
	primaryMono    bool
	secondaryText  string
	secondaryColor color.RGBA
	compact        bool
	slotRect       image.Rectangle
	textLeft       int
	textMaxX       int
}

type spellTimerVisibleCardSig struct {
	row      int
	rect     image.Rectangle
	dividerX int
	spells   []spellTimerVisibleSpellSig
}

type spellTimerVisibleFrameSig struct {
	panel         spellTimerPanel
	left          bool
	clientW       int
	clientH       int
	hasRasterizer bool
	cards         []spellTimerVisibleCardSig
}

// spellTimerRenderer 缓存静态层（卡片底板与图标底图）并按实际可见内容跳过重复绘制，并发安全。
type spellTimerRenderer struct {
	mu             sync.Mutex
	cardCache      map[spellTimerCardCacheKey][]byte
	cardOrder      []spellTimerCardCacheKey
	iconCache      map[spellTimerIconCacheKey]*spellTimerCachedIcon
	iconOrder      []spellTimerIconCacheKey
	lastSig        *spellTimerVisibleFrameSig
	lastRasterizer spellTimerTextRasterizer
	lastFrame      *spellTimerOverlayFrame
}

func newSpellTimerRenderer() *spellTimerRenderer {
	return &spellTimerRenderer{}
}

// Reset 清空静态层缓存与上一帧快照，用于会话结束时释放引用。
func (r *spellTimerRenderer) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cardCache = nil
	r.cardOrder = nil
	r.iconCache = nil
	r.iconOrder = nil
	r.lastSig = nil
	r.lastRasterizer = nil
	r.lastFrame = nil
}

func sameSpellTimerRasterizer(a, b spellTimerTextRasterizer) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ta := reflect.TypeOf(a)
	tb := reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func sameSpellTimerVisibleFrameSig(a, b *spellTimerVisibleFrameSig) bool {
	if a == nil || b == nil {
		return false
	}
	if a.panel != b.panel || a.left != b.left || a.clientW != b.clientW || a.clientH != b.clientH || a.hasRasterizer != b.hasRasterizer {
		return false
	}
	if len(a.cards) != len(b.cards) {
		return false
	}
	for i := range a.cards {
		ca, cb := a.cards[i], b.cards[i]
		if ca.row != cb.row || ca.rect != cb.rect || ca.dividerX != cb.dividerX || len(ca.spells) != len(cb.spells) {
			return false
		}
		for j := range ca.spells {
			if ca.spells[j] != cb.spells[j] {
				return false
			}
		}
	}
	return true
}

// spellTimerIconDarkRows 计算技能图标顶部暗区的实际像素行数，与 drawSpellTimerIcon 的逐行判定完全一致。
func spellTimerIconDarkRows(rect image.Rectangle, state spellTimerState, progress float64) int {
	if rect.Empty() || state != spellTimerCooling {
		return 0
	}
	if progress < 0 {
		progress = 0
	} else if progress > 1 {
		progress = 1
	}
	splitY := float64(rect.Max.Y) - progress*float64(rect.Dy())
	darkRows := 0
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if float64(y)+0.5 < splitY {
			darkRows++
		} else {
			break
		}
	}
	return darkRows
}

func (r *spellTimerRenderer) getCardTemplateLocked(w, h int, radius float64) []byte {
	key := spellTimerCardCacheKey{w: w, h: h, radiusBits: math.Float64bits(radius)}
	if r.cardCache != nil {
		if tmpl, ok := r.cardCache[key]; ok {
			return tmpl
		}
	}
	tmpl := make([]byte, w*h*4)
	drawSpellTimerRoundedCard(tmpl, w, h, image.Rect(0, 0, w, h), radius)
	if r.cardCache == nil {
		r.cardCache = make(map[spellTimerCardCacheKey][]byte, 8)
	}
	for len(r.cardCache) >= spellTimerMaxCardCache && len(r.cardOrder) > 0 {
		evictKey := r.cardOrder[0]
		r.cardOrder = r.cardOrder[1:]
		delete(r.cardCache, evictKey)
	}
	r.cardCache[key] = tmpl
	r.cardOrder = append(r.cardOrder, key)
	return tmpl
}

func buildSpellTimerIconTemplate(w, h int, icon *MayhemPixelView, cornerR float64) *spellTimerCachedIcon {
	maxR := math.Min(float64(w), float64(h)) / 2
	if cornerR > maxR {
		cornerR = maxR
	}
	bright := make([]byte, w*h*4)
	dark := make([]byte, w*h*4)
	for ly := 0; ly < h; ly++ {
		v := (float64(ly) + 0.5) / float64(h)
		for lx := 0; lx < w; lx++ {
			dist := signedDistRoundedRect(float64(lx)+0.5, float64(ly)+0.5, float64(w), float64(h), cornerR)
			cov := spellTimerClamp01(0.5 - dist)
			if cov <= 0 {
				continue
			}
			var sr, sg, sb uint8
			if icon != nil && !icon.Bounds.Empty() {
				u := (float64(lx) + 0.5) / float64(w)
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
				sr, sg, sb = 0x4b, 0x5c, 0x7a
			}
			a := uint8(math.Round(255.0 * cov))
			off := (ly*w + lx) * 4
			bright[off] = sr
			bright[off+1] = sg
			bright[off+2] = sb
			bright[off+3] = a

			dark[off] = uint8(math.Round(float64(sr) * 0.36))
			dark[off+1] = uint8(math.Round(float64(sg) * 0.36))
			dark[off+2] = uint8(math.Round(float64(sb) * 0.36))
			dark[off+3] = a
		}
	}
	return &spellTimerCachedIcon{w: w, h: h, bright: bright, dark: dark}
}

func (r *spellTimerRenderer) getIconTemplateLocked(w, h int, icon *MayhemPixelView, cornerR float64) *spellTimerCachedIcon {
	var b image.Rectangle
	if icon != nil {
		b = icon.Bounds
	}
	key := spellTimerIconCacheKey{
		icon:        icon,
		bounds:      b,
		w:           w,
		h:           h,
		cornerRBits: math.Float64bits(cornerR),
	}
	if r.iconCache != nil {
		if tmpl, ok := r.iconCache[key]; ok {
			return tmpl
		}
	}
	tmpl := buildSpellTimerIconTemplate(w, h, icon, cornerR)
	if r.iconCache == nil {
		r.iconCache = make(map[spellTimerIconCacheKey]*spellTimerCachedIcon, 16)
	}
	for len(r.iconCache) >= spellTimerMaxIconCache && len(r.iconOrder) > 0 {
		evictKey := r.iconOrder[0]
		r.iconOrder = r.iconOrder[1:]
		delete(r.iconCache, evictKey)
	}
	r.iconCache[key] = tmpl
	r.iconOrder = append(r.iconOrder, key)
	return tmpl
}

func blitSpellTimerCardTemplate(buf []byte, bufW, bufH int, rect image.Rectangle, tmpl []byte, tmplW, tmplH int) {
	if rect.Empty() || tmplW <= 0 || tmplH <= 0 {
		return
	}
	for ly := 0; ly < tmplH; ly++ {
		y := rect.Min.Y + ly
		if y < 0 || y >= bufH {
			continue
		}
		xStart := 0
		if rect.Min.X < 0 {
			xStart = -rect.Min.X
		}
		xEnd := tmplW
		if rect.Min.X+xEnd > bufW {
			xEnd = bufW - rect.Min.X
		}
		if xStart >= xEnd {
			continue
		}
		srcOff := (ly*tmplW + xStart) * 4
		dstOff := (y*bufW + rect.Min.X + xStart) * 4
		copy(buf[dstOff:dstOff+(xEnd-xStart)*4], tmpl[srcOff:srcOff+(xEnd-xStart)*4])
	}
}

func blitSpellTimerIconTemplate(buf []byte, bufW, bufH int, rect image.Rectangle, tmpl *spellTimerCachedIcon, darkRows int) {
	if rect.Empty() || tmpl == nil {
		return
	}
	for ly := 0; ly < tmpl.h; ly++ {
		y := rect.Min.Y + ly
		if y < 0 || y >= bufH {
			continue
		}
		src := tmpl.bright
		if ly < darkRows {
			src = tmpl.dark
		}
		rowSrc := ly * tmpl.w * 4
		rowDst := y * bufW
		for lx := 0; lx < tmpl.w; lx++ {
			x := rect.Min.X + lx
			if x < 0 || x >= bufW {
				continue
			}
			sOff := rowSrc + lx*4
			a := src[sOff+3]
			if a == 0 {
				continue
			}
			blendPremulBGRA(buf, (rowDst+x)*4, src[sOff], src[sOff+1], src[sOff+2], a)
		}
	}
}

// filterSpellTimerActiveCards 过滤掉已到达最晚就绪时间的技能，并移除变空的整行卡片。
func filterSpellTimerActiveCards(cards []spellTimerRowCard) []spellTimerRowCard {
	if len(cards) == 0 {
		return nil
	}
	out := make([]spellTimerRowCard, 0, len(cards))
	for _, c := range cards {
		if len(c.Spells) == 0 || c.Row < 0 || c.Row > 4 {
			continue
		}
		active := make([]spellTimerSpellView, 0, len(c.Spells))
		for _, sp := range c.Spells {
			if sp.State == spellTimerUp {
				continue
			}
			active = append(active, sp)
		}
		if len(active) == 0 {
			continue
		}
		out = append(out, spellTimerRowCard{
			Row:    c.Row,
			Spells: active,
		})
	}
	return out
}

// splitSpellTimerCardColumns 将一行中的技能拆分为外侧紧凑列（第 1 行大招、第 2 行任务传送）与内侧召唤师技能列。
func splitSpellTimerCardColumns(spells []spellTimerSpellView) (compactCol []spellTimerSpellView, summonerCol []spellTimerSpellView) {
	var ult, quest *spellTimerSpellView
	for i := range spells {
		sp := spells[i]
		switch sp.Key {
		case spellTimerKeyUltimate:
			c := sp
			ult = &c
		case spellTimerKeyQuestTeleport:
			c := sp
			quest = &c
		default:
			summonerCol = append(summonerCol, sp)
		}
	}
	if ult != nil {
		compactCol = append(compactCol, *ult)
	}
	if quest != nil {
		compactCol = append(compactCol, *quest)
	}
	return compactCol, summonerCol
}

func resolveSpellTimerRenderIcon(icons map[string]*MayhemPixelView, sp spellTimerSpellView) *MayhemPixelView {
	if len(icons) == 0 {
		return nil
	}
	if sp.IconKey != "" {
		if ic := icons[sp.IconKey]; ic != nil {
			return ic
		}
	}
	if ic := icons[sp.Key]; ic != nil {
		return ic
	}
	if sp.Key == spellTimerKeyQuestTeleport {
		return icons["SummonerTeleport"]
	}
	return nil
}

// spellTimerCompactLeftText 返回双列模式大招/任务传送紧凑列的显示文本与颜色（不写「剩 x:xx」，不确定阶段用「可能就绪」黄色；
// 无对局时间时直接显示剩余时间数字，如 1:45）。
func spellTimerCompactLeftText(sp spellTimerSpellView) (string, color.RGBA) {
	if sp.TimeUnknown {
		switch sp.State {
		case spellTimerUp:
			return "", color.RGBA{}
		case spellTimerMaybe:
			return formatSpellTimerRemaining(sp.Remaining), spellTimerColorMaybe
		default:
			return formatSpellTimerRemaining(sp.Remaining), spellTimerColorPrimary
		}
	}
	switch sp.State {
	case spellTimerUp:
		return "", color.RGBA{}
	case spellTimerMaybe:
		return formatSpellTimerGameClock(sp.Latest), spellTimerColorMaybe
	default:
		return formatSpellTimerGameClock(sp.Earliest), spellTimerColorPrimary
	}
}

// spellTimerCardDimensionsU 返回卡片逻辑宽高（单位 u）：
// 仅召唤师技能或仅大招/任务传送均使用现有单格样式（220u 宽）；双列则在召唤师技能外侧加约 84u 紧凑列，不加行、不加高。
func spellTimerCardDimensionsU(spells []spellTimerSpellView) (wU, hU float64, dual bool) {
	compactCol, summonerCol := splitSpellTimerCardColumns(spells)
	dual = len(compactCol) > 0 && len(summonerCol) > 0
	wU = spellTimerCardWidthU
	if dual {
		wU = spellTimerCardWidthU + spellTimerCardLeftColWidthU + spellTimerCardColGapU
	}
	rows := len(summonerCol)
	if len(compactCol) > rows {
		rows = len(compactCol)
	}
	// 双列模式下若紧凑列存在任务传送（第 2 行）或召唤师技能有 2 格，保持 2 行；若两列各仅 1 项则保持单行 46u（不加高）
	switch rows {
	case 0, 1:
		hU = spellTimerCardOneHeightU
	case 2:
		hU = spellTimerCardTwoHeightU
	default:
		hU = spellTimerCardOneHeightU + float64(rows-1)*spellTimerCardRowStepU
	}
	return wU, hU, dual
}

type spellTimerSlotRenderItem struct {
	spell    spellTimerSpellView
	iconRect image.Rectangle
	textLeft int
	textMaxX int
	compact  bool
}

// layoutSpellTimerCardSlots 计算卡片内部各技能槽位坐标与双列竖分隔线 x（均以帧局部坐标表示）。
// R348 P2：敌方在右侧（left=false）时召唤师技能固定在最左并与单列行 0px 对齐，分隔线和大招/任务传送紧凑列在右侧；
// 敌方在左侧（left=true）时做镜像：召唤师技能贴右内侧（以 localRect.Max.X - singleCardW + padX 消除整数取整漂移），分隔线和大招紧凑列在左侧外侧。
func layoutSpellTimerCardSlots(localRect image.Rectangle, spells []spellTimerSpellView, s float64, left bool) (items []spellTimerSlotRenderItem, dividerX int) {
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
	textGap := int(math.Round(8.0 * s))
	compactTextGap := int(math.Round(5.0 * s))

	compactCol, summonerCol := splitSpellTimerCardColumns(spells)
	dual := len(compactCol) > 0 && len(summonerCol) > 0
	if !dual {
		// 单列模式（仅召唤师技能或仅大招/任务传送）：与现有单格样式完全一致
		col := summonerCol
		if len(col) == 0 {
			col = compactCol
		}
		items = make([]spellTimerSlotRenderItem, 0, len(col))
		for idx, sp := range col {
			slotY := localRect.Min.Y + padY + idx*rowStep
			if len(col) == 1 {
				slotY = localRect.Min.Y + (localRect.Dy()-iconSize)/2
			}
			iconRect := image.Rect(localRect.Min.X+padX, slotY, localRect.Min.X+padX+iconSize, slotY+iconSize)
			items = append(items, spellTimerSlotRenderItem{
				spell:    sp,
				iconRect: iconRect,
				textLeft: iconRect.Max.X + textGap,
				textMaxX: localRect.Max.X - padX,
				compact:  false,
			})
		}
		return items, 0
	}

	// 双列模式：召唤师技能始终紧靠计分板内侧并与单列召唤师行 0px 对齐；分隔线和大招紧凑列放在外侧
	singleCardW := int(math.Round(spellTimerCardWidthU * s))
	if singleCardW < 1 {
		singleCardW = 1
	}
	colGap := int(math.Round(spellTimerCardColGapU * s))
	if colGap < 4 {
		colGap = 4
	}

	var summonerStartX, summonerTextMaxX int
	var compactStartX, compactEndX int
	if !left {
		// 敌方在右侧（默认）：召唤师技能固定在最左，textMaxX 与单列行完全一致；分隔线和大招紧凑列放在右侧
		summonerStartX = localRect.Min.X + padX
		summonerTextMaxX = localRect.Min.X + singleCardW - padX
		dividerX = summonerTextMaxX + colGap/2
		compactStartX = summonerTextMaxX + colGap
		compactEndX = localRect.Max.X - padX
	} else {
		// 敌方在左侧（镜像）：召唤师技能贴右内侧，按单列宽反推起点以消除双列整数取整漂移；分隔线和大招紧凑列放在左侧外侧
		summonerStartX = localRect.Max.X - singleCardW + padX
		summonerTextMaxX = localRect.Max.X - padX
		compactStartX = localRect.Min.X + padX
		compactEndX = summonerStartX - colGap
		dividerX = compactEndX + colGap/2
	}
	if compactEndX < compactStartX {
		compactEndX = compactStartX
	}

	twoRows := len(compactCol) >= 2 || len(summonerCol) >= 2
	items = make([]spellTimerSlotRenderItem, 0, len(compactCol)+len(summonerCol))
	// 召唤师技能列：位置与样式和单列召唤师行保持一致
	for idx, sp := range summonerCol {
		slotY := localRect.Min.Y + padY + idx*rowStep
		if len(summonerCol) == 1 {
			slotY = localRect.Min.Y + (localRect.Dy()-iconSize)/2
		}
		iconRect := image.Rect(summonerStartX, slotY, summonerStartX+iconSize, slotY+iconSize)
		items = append(items, spellTimerSlotRenderItem{
			spell:    sp,
			iconRect: iconRect,
			textLeft: iconRect.Max.X + textGap,
			textMaxX: summonerTextMaxX,
			compact:  false,
		})
	}
	// 外侧紧凑列：第 1 行固定是大招，第 2 行固定是任务传送；单行高（46u）时垂直居中
	for _, sp := range compactCol {
		slotY := localRect.Min.Y + (localRect.Dy()-iconSize)/2
		if twoRows {
			rowIdx := 0
			if sp.Key == spellTimerKeyQuestTeleport {
				rowIdx = 1
			}
			slotY = localRect.Min.Y + padY + rowIdx*rowStep
		}
		iconRect := image.Rect(compactStartX, slotY, compactStartX+iconSize, slotY+iconSize)
		items = append(items, spellTimerSlotRenderItem{
			spell:    sp,
			iconRect: iconRect,
			textLeft: iconRect.Max.X + compactTextGap,
			textMaxX: compactEndX,
			compact:  true,
		})
	}
	return items, dividerX
}

func drawSpellTimerColumnDivider(buf []byte, bufW, bufH int, x int, localRect image.Rectangle, padY int) {
	if x <= localRect.Min.X || x >= localRect.Max.X || x < 0 || x >= bufW {
		return
	}
	y0 := localRect.Min.Y + padY
	y1 := localRect.Max.Y - padY
	if y0 < 0 {
		y0 = 0
	}
	if y1 > bufH {
		y1 = bufH
	}
	for y := y0; y < y1; y++ {
		blendPremulBGRA(buf, (y*bufW+x)*4, spellTimerColorBorder.R, spellTimerColorBorder.G, spellTimerColorBorder.B, 140)
	}
}

// Render 使用静态层缓存渲染浮层；当实际可见内容与上一帧完全一致时直接复用上一帧并返回 reused=true。
func (r *spellTimerRenderer) Render(
	panel spellTimerPanel,
	left bool,
	clientW, clientH int,
	cards []spellTimerRowCard,
	icons map[string]*MayhemPixelView,
	rasterizer spellTimerTextRasterizer,
) (*spellTimerOverlayFrame, bool) {
	if r == nil {
		return renderSpellTimerOverlay(panel, left, clientW, clientH, cards, icons, rasterizer), false
	}

	cards = filterSpellTimerActiveCards(cards)
	placements := computeSpellTimerCardRects(panel, left, clientW, clientH, cards)
	if len(placements) == 0 {
		r.mu.Lock()
		r.lastSig = nil
		r.lastRasterizer = nil
		r.lastFrame = nil
		r.mu.Unlock()
		return nil, false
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
		r.mu.Lock()
		r.lastSig = nil
		r.lastRasterizer = nil
		r.lastFrame = nil
		r.mu.Unlock()
		return nil, false
	}

	cardByRow := make(map[int]spellTimerRowCard, len(cards))
	for _, c := range cards {
		if len(c.Spells) > 0 {
			cardByRow[c.Row] = c
		}
	}

	s := panel.s
	radius := spellTimerCardRadiusU * s
	padY := int(math.Round(8.5 * s))
	if padY < 3 {
		padY = 3
	}
	primaryFontPx := int(math.Round(18.0 * s))
	if primaryFontPx < 10 {
		primaryFontPx = 10
	}
	compactFontPx := int(math.Round(15.0 * s))
	if compactFontPx < 9 {
		compactFontPx = 9
	}
	secondaryFontPx := int(math.Round(13.0 * s))
	if secondaryFontPx < 9 {
		secondaryFontPx = 9
	}

	sig := spellTimerVisibleFrameSig{
		panel:         panel,
		left:          left,
		clientW:       clientW,
		clientH:       clientH,
		hasRasterizer: rasterizer != nil,
		cards:         make([]spellTimerVisibleCardSig, len(placements)),
	}
	slotLayouts := make([][]spellTimerSlotRenderItem, len(placements))
	dividers := make([]int, len(placements))

	for i, pl := range placements {
		localRect := pl.Rect.Sub(bounds.Min)
		card := cardByRow[pl.Row]
		items, divX := layoutSpellTimerCardSlots(localRect, card.Spells, s, left)
		slotLayouts[i] = items
		dividers[i] = divX

		spellSigs := make([]spellTimerVisibleSpellSig, len(items))
		for idx, item := range items {
			sp := item.spell
			icon := resolveSpellTimerRenderIcon(icons, sp)
			var iconBounds image.Rectangle
			if icon != nil {
				iconBounds = icon.Bounds
			}
			var primaryText, secondaryText string
			var primaryColor, secondaryColor color.RGBA
			var primaryMono bool
			if item.compact {
				primaryText, primaryColor = spellTimerCompactLeftText(sp)
				primaryMono = true
			} else {
				primaryText, primaryColor, secondaryText, secondaryColor = spellTimerCardTexts(sp)
				primaryMono = sp.State == spellTimerCooling
			}
			spellSigs[idx] = spellTimerVisibleSpellSig{
				icon:           icon,
				iconBounds:     iconBounds,
				darkRows:       spellTimerIconDarkRows(item.iconRect, sp.State, sp.Progress),
				primaryText:    primaryText,
				primaryColor:   primaryColor,
				primaryMono:    primaryMono,
				secondaryText:  secondaryText,
				secondaryColor: secondaryColor,
				compact:        item.compact,
				slotRect:       item.iconRect,
				textLeft:       item.textLeft,
				textMaxX:       item.textMaxX,
			}
		}
		sig.cards[i] = spellTimerVisibleCardSig{
			row:      pl.Row,
			rect:     pl.Rect,
			dividerX: divX,
			spells:   spellSigs,
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.lastFrame != nil && r.lastSig != nil && sameSpellTimerRasterizer(r.lastRasterizer, rasterizer) && sameSpellTimerVisibleFrameSig(r.lastSig, &sig) {
		return r.lastFrame, true
	}

	buf := make([]byte, w*h*4)
	drawnRects := make([]image.Rectangle, 0, len(placements))
	for i, pl := range placements {
		localRect := pl.Rect.Sub(bounds.Min)
		overlaps := false
		for _, prev := range drawnRects {
			if localRect.Overlaps(prev) {
				overlaps = true
				break
			}
		}
		if overlaps {
			drawSpellTimerRoundedCard(buf, w, h, localRect, radius)
		} else {
			tmpl := r.getCardTemplateLocked(localRect.Dx(), localRect.Dy(), radius)
			blitSpellTimerCardTemplate(buf, w, h, localRect, tmpl, localRect.Dx(), localRect.Dy())
		}
		drawnRects = append(drawnRects, localRect)

		if dividers[i] > 0 {
			drawSpellTimerColumnDivider(buf, w, h, dividers[i], localRect, padY)
		}

		items := slotLayouts[i]
		spellSigs := sig.cards[i].spells
		for idx, item := range items {
			spSig := spellSigs[idx]
			iconTmpl := r.getIconTemplateLocked(item.iconRect.Dx(), item.iconRect.Dy(), spSig.icon, 4.0*s)
			blitSpellTimerIconTemplate(buf, w, h, item.iconRect, iconTmpl, spSig.darkRows)

			slotCenterY := item.iconRect.Min.Y + item.iconRect.Dy()/2
			if rasterizer != nil {
				clip := localRect
				if item.textMaxX < clip.Max.X {
					clip.Max.X = item.textMaxX
				}
				fontPx := primaryFontPx
				if item.compact {
					fontPx = compactFontPx
				}
				pStyle := spellTimerTextStyle{SizePx: fontPx, Bold: true, Monospace: spSig.primaryMono}
				if alpha, tw, th := rasterizer.Rasterize(spSig.primaryText, pStyle); tw > 0 && th > 0 {
					tx := item.textLeft
					ty := slotCenterY - th/2
					blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spSig.primaryColor, clip)
				}
				if spSig.secondaryText != "" {
					sStyle := spellTimerTextStyle{SizePx: secondaryFontPx, Bold: false, Monospace: true}
					if alpha, tw, th := rasterizer.Rasterize(spSig.secondaryText, sStyle); tw > 0 && th > 0 {
						tx := item.textMaxX - tw
						if tx < item.textLeft {
							tx = item.textLeft
						}
						ty := slotCenterY - th/2
						blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spSig.secondaryColor, clip)
					}
				}
			}
		}
	}

	frame := &spellTimerOverlayFrame{
		Rect:   bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
	sigCopy := sig
	r.lastSig = &sigCopy
	r.lastRasterizer = rasterizer
	r.lastFrame = frame
	return frame, false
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

// spellTimerCardTexts 返回允许展示的两种状态文案与颜色（不含任何算法说明；已就绪技能不展示）。
// 当 TimeUnknown 为 true（无对局时间模式）时只显示「剩 x:xx」，不虚构就绪时刻。
func spellTimerCardTexts(sp spellTimerSpellView) (primaryText string, primaryColor color.RGBA, secondaryText string, secondaryColor color.RGBA) {
	if sp.TimeUnknown {
		switch sp.State {
		case spellTimerUp:
			return "", color.RGBA{}, "", color.RGBA{}
		case spellTimerMaybe:
			return "可能就绪", spellTimerColorMaybe, "剩 " + formatSpellTimerRemaining(sp.Remaining), spellTimerColorSecondary
		default:
			return "剩 " + formatSpellTimerRemaining(sp.Remaining), spellTimerColorPrimary, "", color.RGBA{}
		}
	}
	switch sp.State {
	case spellTimerUp:
		return "", color.RGBA{}, "", color.RGBA{}
	case spellTimerMaybe:
		return "可能就绪", spellTimerColorMaybe, "最晚 " + formatSpellTimerGameClock(sp.Latest), spellTimerColorSecondary
	default:
		return formatSpellTimerGameClock(sp.Earliest), spellTimerColorPrimary, "剩 " + formatSpellTimerRemaining(sp.Remaining), spellTimerColorSecondary
	}
}

// computeSpellTimerCardRects 计算每个有未就绪记录的敌方行对应的卡片矩形（客户区物理像素）。
// R348 P2：画面太窄需要往里收时，先计算全部活跃行的未平移位置并取最大内收量，所有行统一移动相同距离，
// 保证单列与双列行召唤师技能严格逐行对齐且所有卡片都在 [0, clientW] 内。
func computeSpellTimerCardRects(panel spellTimerPanel, left bool, clientW, clientH int, cards []spellTimerRowCard) []spellTimerCardPlacement {
	cards = filterSpellTimerActiveCards(cards)
	if panel.s <= 0 || clientW <= 0 || clientH <= 0 || len(cards) == 0 {
		return nil
	}
	s := panel.s

	type rawCardBox struct {
		row   int
		rawX  int
		cardY int
		cardW int
		cardH int
	}
	raws := make([]rawCardBox, 0, len(cards))
	minRawX := math.MaxInt
	maxRawRight := math.MinInt

	for _, c := range cards {
		if len(c.Spells) == 0 || c.Row < 0 || c.Row > 4 {
			continue
		}
		wU, hU, _ := spellTimerCardDimensionsU(c.Spells)
		cardW := int(math.Round(wU * s))
		if cardW < 1 {
			cardW = 1
		}
		if cardW > clientW {
			cardW = clientW
		}
		var rawX int
		if !left {
			// 敌方在右侧：未平移时卡片左边 = cx + 780*s
			rawX = int(math.Round(panel.cx + spellTimerCardRightOffset*s))
		} else {
			// 敌方在左侧：未平移时卡片右边 = cx - 784*s
			rawX = int(math.Round(panel.cx-spellTimerCardLeftOffset*s)) - cardW
		}
		if rawX < minRawX {
			minRawX = rawX
		}
		if rawX+cardW > maxRawRight {
			maxRawRight = rawX + cardW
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
		raws = append(raws, rawCardBox{
			row:   c.Row,
			rawX:  rawX,
			cardY: cardY,
			cardW: cardW,
			cardH: cardH,
		})
	}
	if len(raws) == 0 {
		return nil
	}

	// 计算所有活跃行共享的统一水平内收平移量 shift，避免单列行与双列行发生错位
	shift := 0
	if !left {
		if maxRawRight > clientW {
			shift = clientW - maxRawRight
		} else if minRawX < 0 {
			shift = -minRawX
		}
	} else {
		if minRawX < 0 {
			shift = -minRawX
		} else if maxRawRight > clientW {
			shift = clientW - maxRawRight
		}
	}

	placements := make([]spellTimerCardPlacement, 0, len(raws))
	for _, rb := range raws {
		cardX := rb.rawX + shift
		if cardX < 0 {
			cardX = 0
		}
		if cardX+rb.cardW > clientW {
			cardX = clientW - rb.cardW
		}
		placements = append(placements, spellTimerCardPlacement{
			Row:  rb.row,
			Rect: image.Rect(cardX, rb.cardY, cardX+rb.cardW, rb.cardY+rb.cardH),
		})
	}
	return placements
}

// renderSpellTimerOverlay 将所有有未就绪记录的行卡片纯 Go 渲染到预乘 BGRA 缓冲。
func renderSpellTimerOverlay(
	panel spellTimerPanel,
	left bool,
	clientW, clientH int,
	cards []spellTimerRowCard,
	icons map[string]*MayhemPixelView,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	cards = filterSpellTimerActiveCards(cards)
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
	padY := int(math.Round(8.5 * s))
	if padY < 3 {
		padY = 3
	}
	primaryFontPx := int(math.Round(18.0 * s))
	if primaryFontPx < 10 {
		primaryFontPx = 10
	}
	compactFontPx := int(math.Round(15.0 * s))
	if compactFontPx < 9 {
		compactFontPx = 9
	}
	secondaryFontPx := int(math.Round(13.0 * s))
	if secondaryFontPx < 9 {
		secondaryFontPx = 9
	}

	for _, pl := range placements {
		localRect := pl.Rect.Sub(bounds.Min)
		drawSpellTimerRoundedCard(buf, w, h, localRect, radius)

		card := cardByRow[pl.Row]
		items, divX := layoutSpellTimerCardSlots(localRect, card.Spells, s, left)
		if divX > 0 {
			drawSpellTimerColumnDivider(buf, w, h, divX, localRect, padY)
		}
		for _, item := range items {
			sp := item.spell
			drawSpellTimerIcon(buf, w, h, item.iconRect, resolveSpellTimerRenderIcon(icons, sp), sp.State, sp.Progress, 4.0*s)

			slotCenterY := item.iconRect.Min.Y + item.iconRect.Dy()/2
			if rasterizer != nil {
				clip := localRect
				if item.textMaxX < clip.Max.X {
					clip.Max.X = item.textMaxX
				}
				if item.compact {
					pText, pColor := spellTimerCompactLeftText(sp)
					pStyle := spellTimerTextStyle{SizePx: compactFontPx, Bold: true, Monospace: true}
					if alpha, tw, th := rasterizer.Rasterize(pText, pStyle); tw > 0 && th > 0 {
						blendSpellTimerAlphaMask(buf, w, h, item.textLeft, slotCenterY-th/2, tw, th, alpha, pColor, clip)
					}
					continue
				}
				primaryText, primaryColor, secondaryText, secondaryColor := spellTimerCardTexts(sp)
				pStyle := spellTimerTextStyle{SizePx: primaryFontPx, Bold: true, Monospace: sp.State == spellTimerCooling}
				if alpha, tw, th := rasterizer.Rasterize(primaryText, pStyle); tw > 0 && th > 0 {
					blendSpellTimerAlphaMask(buf, w, h, item.textLeft, slotCenterY-th/2, tw, th, alpha, primaryColor, clip)
				}
				if secondaryText != "" {
					sStyle := spellTimerTextStyle{SizePx: secondaryFontPx, Bold: false, Monospace: true}
					if alpha, tw, th := rasterizer.Rasterize(secondaryText, sStyle); tw > 0 && th > 0 {
						tx := item.textMaxX - tw
						if tx < item.textLeft {
							tx = item.textLeft
						}
						blendSpellTimerAlphaMask(buf, w, h, tx, slotCenterY-th/2, tw, th, alpha, secondaryColor, clip)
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

// drawSpellTimerIcon 绘制技能图标：冷却中按进度自下而上从暗转亮，可能就绪全亮。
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
	if state == spellTimerMaybe {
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
			a := uint8((int(ma)*int(col.A) + 127) / 255)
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
