package main

import (
	"image"
	"image/color"
	"math"
	"sync"
)

// R352 P4 双侧 Tab 装备价值窄条几何与配色常量（沿用 spell_timer_render.go 与 spell_timer_locate.go 的 u 坐标系：1440p 下 1u = 1px）。
const (
	// 预留最宽原计时卡宽度（220u 召唤师列 + 84u 紧凑列 + 10u 分隔 = 314u），确保无计时卡/1列/2列切换均不重叠且不抖动。
	spellTimerEquipMaxTimerCardWidthU = spellTimerCardWidthU + spellTimerCardLeftColWidthU + spellTimerCardColGapU
	spellTimerEquipTimerGapU          = 10.0 // 与最宽计时卡之间的安全间距
	spellTimerEquipEdgeMarginU        = 8.0  // 与窗口左右/上下边缘的最小安全留白
	spellTimerEquipMinWidthU          = 84.0 // 窄条最小宽度，短数字保持稳定不抖动
	spellTimerEquipRowHeightU         = 30.0 // 个人行紧凑胶囊高度
	spellTimerEquipTotalHeightU       = 34.0 // 顶部队伍装备总额胶囊高度
	spellTimerEquipTotalCenterOffsetU = -18.0
	spellTimerEquipRadiusU            = 7.0
	spellTimerEquipAccentWidthU       = 3.0
	spellTimerEquipAccentInsetXU      = 5.0
	spellTimerEquipAccentInsetYU      = 6.0
	spellTimerEquipTextPadInnerU      = 13.0 // 内侧留白（含窄阵营色条与间距）
	spellTimerEquipTextPadOuterU      = 10.0 // 外侧留白
	spellTimerEquipRowFontU           = 15.0
	spellTimerEquipTotalFontU         = 16.0

	// spellTimerEquipmentTotalRow 标识 Cards 中顶部队伍总额条目对应的虚拟行号。
	spellTimerEquipmentTotalRow = -1

	spellTimerEquipMaxPillCache = 32
)

var (
	// 窄蓝红阵营提示色条，克制饱和度以融入深色记分板浮层。
	spellTimerEquipColorBlue = color.RGBA{R: 0x3b, G: 0x9e, B: 0xff, A: 245}
	spellTimerEquipColorRed  = color.RGBA{R: 0xe8, G: 0x54, B: 0x5e, A: 245}
)

// spellTimerEquipmentTeam 标识物理一侧所属的阵营（蓝方/红方/未知）。
type spellTimerEquipmentTeam uint8

const (
	spellTimerEquipmentTeamUnknown spellTimerEquipmentTeam = iota
	spellTimerEquipmentTeamBlue                            // 蓝方（ORDER）
	spellTimerEquipmentTeamRed                             // 红方（CHAOS）
)

// spellTimerEquipmentValue 表示单个可选装备价值金额。
// Valid=false 表示数据缺失（隐藏，不猜测）；Valid=true 且 Gold=0 表示合法的 0 金币。
type spellTimerEquipmentValue struct {
	Gold  int
	Valid bool
}

// spellTimerEquipmentColumn 表示记分板物理一侧已按行排好的装备价值输入（值类型可比较）。
type spellTimerEquipmentColumn struct {
	Team  spellTimerEquipmentTeam
	Total spellTimerEquipmentValue
	Rows  [5]spellTimerEquipmentValue
}

// spellTimerEquipmentInput 表示双侧装备价值渲染输入，按物理左/右分列（值类型可比较）。
type spellTimerEquipmentInput struct {
	Left  spellTimerEquipmentColumn
	Right spellTimerEquipmentColumn
}

// spellTimerEquipmentSideRender 表示单侧装备价值浮层的渲染结果。
type spellTimerEquipmentSideRender struct {
	Frame  *spellTimerOverlayFrame // 为 nil 表示无可见内容或空间不足已隐藏
	Reused bool                    // true 表示复用上一帧位图（未重画、未重光栅化）
	Moved  bool                    // true 表示位图内容未变但客户区位置变化（仅需移动窗口）
}

// spellTimerEquipmentRenderResult 表示左右两侧各自的紧凑局部浮层渲染结果。
type spellTimerEquipmentRenderResult struct {
	Left  spellTimerEquipmentSideRender
	Right spellTimerEquipmentSideRender
}

type spellTimerEquipPillCacheKey struct {
	w          int
	h          int
	radiusBits uint64
	team       spellTimerEquipmentTeam
	isTotal    bool
	isLeft     bool
}

type spellTimerEquipLayoutItem struct {
	row       int
	gold      int
	text      string
	rect      image.Rectangle // 客户区坐标
	textRect  image.Rectangle // 客户区坐标中的可用文字区
	fontPx    int
	isTotal   bool
	textW     int
	textH     int
}

type spellTimerEquipSideLayout struct {
	bounds    image.Rectangle
	colW      int
	count     int
	items     [6]spellTimerEquipLayoutItem
	hasHidden bool
}

type spellTimerEquipContentSig struct {
	w             int
	h             int
	team          spellTimerEquipmentTeam
	isLeft        bool
	hasRasterizer bool
	scaleBits     uint64
	count         int
	items         [6]spellTimerEquipItemSig
}

type spellTimerEquipItemSig struct {
	row       int
	gold      int
	localRect image.Rectangle
	fontPx    int
	isTotal   bool
}

type spellTimerEquipSideCache struct {
	valid             bool
	col               spellTimerEquipmentColumn
	panel             spellTimerPanel
	clientW           int
	clientH           int
	scaleBits         uint64
	reservedWidthBits uint64
	lastRasterizer    spellTimerTextRasterizer
	contentSig        spellTimerEquipContentSig
	bounds            image.Rectangle
	hasHidden         bool
	frame             *spellTimerOverlayFrame
}

// spellTimerEquipmentRenderer 缓存双侧静态底板与上一帧快照，支持静态零分配复用及平移仅移动不重画，并发安全。
type spellTimerEquipmentRenderer struct {
	mu        sync.Mutex
	pillCache map[spellTimerEquipPillCacheKey][]byte
	pillOrder []spellTimerEquipPillCacheKey
	left      spellTimerEquipSideCache
	right     spellTimerEquipSideCache
}

// newSpellTimerEquipmentRenderer 创建双侧装备价值浮层渲染器。
func newSpellTimerEquipmentRenderer() *spellTimerEquipmentRenderer {
	return &spellTimerEquipmentRenderer{}
}

// Reset 清空底板缓存与双侧帧快照，用于会话关闭时释放引用。
func (r *spellTimerEquipmentRenderer) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pillCache = nil
	r.pillOrder = nil
	r.left = spellTimerEquipSideCache{}
	r.right = spellTimerEquipSideCache{}
}

// normalizeSpellTimerEquipReservedWidthU 规范化传入的实际最大计时卡宽度（单位 u）。
// 无活跃计时卡时为 0（双侧紧贴面板外缘）；有卡时保留正数宽度以镜像避让原计时卡。
func normalizeSpellTimerEquipReservedWidthU(timerCardWidthU float64) float64 {
	if math.IsNaN(timerCardWidthU) || math.IsInf(timerCardWidthU, 0) || timerCardWidthU <= 0 {
		return 0
	}
	return timerCardWidthU
}

// Render 渲染左右双侧紧凑装备价值浮层（默认按最宽双列计时卡 314u 预留安全距离）。
// 静态命中返回 Reused=true, Moved=false 且零分配；仅面板平移返回 Reused=true, Moved=true 并复用 BGRA 不重画。
func (r *spellTimerEquipmentRenderer) Render(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	return r.RenderWithTimerWidth(panel, clientW, clientH, input, spellTimerEquipMaxTimerCardWidthU, rasterizer)
}

// RenderWithTimerWidth 按当前实际最大活跃计时卡宽度（0=无卡紧贴面板，220u=单列，314u=双列）渲染左右双侧装备价值浮层。
// 静态命中零分配复用；仅平移或仅计时卡宽度变化且仍在安全区内时复用 BGRA 位图不重画。
func (r *spellTimerEquipmentRenderer) RenderWithTimerWidth(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	timerCardWidthU float64,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	reservedW := normalizeSpellTimerEquipReservedWidthU(timerCardWidthU)
	if r == nil {
		return renderSpellTimerEquipmentOverlayWithTimerWidth(panel, clientW, clientH, input, reservedW, rasterizer)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return spellTimerEquipmentRenderResult{
		Left:  r.renderSideLocked(&r.left, true, panel, clientW, clientH, input.Left, reservedW, rasterizer),
		Right: r.renderSideLocked(&r.right, false, panel, clientW, clientH, input.Right, reservedW, rasterizer),
	}
}

// renderSpellTimerEquipmentOverlay 为无状态纯 Go 渲染函数（默认按最宽双列计时卡 314u 预留安全距离），输出左右两侧紧凑预乘 BGRA 浮层。
func renderSpellTimerEquipmentOverlay(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	return renderSpellTimerEquipmentOverlayWithTimerWidth(panel, clientW, clientH, input, spellTimerEquipMaxTimerCardWidthU, rasterizer)
}

// renderSpellTimerEquipmentOverlayWithTimerWidth 按指定实际最大计时卡宽度执行无状态纯 Go 渲染。
func renderSpellTimerEquipmentOverlayWithTimerWidth(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	timerCardWidthU float64,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	reservedW := normalizeSpellTimerEquipReservedWidthU(timerCardWidthU)
	leftFrame := renderSpellTimerEquipmentSideStateless(true, panel, clientW, clientH, input.Left, reservedW, rasterizer)
	rightFrame := renderSpellTimerEquipmentSideStateless(false, panel, clientW, clientH, input.Right, reservedW, rasterizer)
	return spellTimerEquipmentRenderResult{
		Left:  spellTimerEquipmentSideRender{Frame: leftFrame},
		Right: spellTimerEquipmentSideRender{Frame: rightFrame},
	}
}

func (r *spellTimerEquipmentRenderer) renderSideLocked(
	cache *spellTimerEquipSideCache,
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	col spellTimerEquipmentColumn,
	reservedWidthU float64,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentSideRender {
	scaleBits := math.Float64bits(panel.s)
	reservedWidthBits := math.Float64bits(reservedWidthU)
	// 快速路径 1：输入、面板、窗口尺寸、计时卡预留宽度与光栅器完全未变 -> 零分配直接复用上一帧指针。
	if cache.valid &&
		cache.col == col &&
		cache.panel == panel &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
		cache.reservedWidthBits == reservedWidthBits &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) {
		if cache.frame == nil {
			return spellTimerEquipmentSideRender{}
		}
		return spellTimerEquipmentSideRender{
			Frame:  cache.frame,
			Reused: true,
			Moved:  false,
		}
	}

	// 快速路径 2：同输入同缩放同窗口且上一帧未发生局部裁剪，仅面板平移或计时卡预留宽度变化 -> 零格式化、零光栅化、复用 BGRA。
	// 若上一帧存在被边界裁剪隐藏的项（cache.hasHidden），平移或宽度缩小时可能恢复隐藏项，必须落回完整布局重算，禁止复用残缺子集。
	if cache.valid &&
		cache.frame != nil &&
		!cache.hasHidden &&
		cache.col == col &&
		cache.scaleBits == scaleBits &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) {
		if newBounds, ok := shiftSpellTimerEquipBounds(panel, isLeft, clientW, clientH, reservedWidthU, &cache.contentSig); ok {
			if newBounds == cache.bounds {
				cache.panel = panel
				cache.reservedWidthBits = reservedWidthBits
				return spellTimerEquipmentSideRender{
					Frame:  cache.frame,
					Reused: true,
					Moved:  false,
				}
			}
			delta := newBounds.Min.Sub(cache.bounds.Min)
			movedCards := make([]spellTimerCardPlacement, len(cache.frame.Cards))
			for i, c := range cache.frame.Cards {
				movedCards[i] = spellTimerCardPlacement{
					Row:  c.Row,
					Rect: c.Rect.Add(delta),
				}
			}
			movedFrame := &spellTimerOverlayFrame{
				Rect:   newBounds,
				Width:  cache.frame.Width,
				Height: cache.frame.Height,
				BGRA:   cache.frame.BGRA,
				Cards:  movedCards,
			}
			cache.panel = panel
			cache.reservedWidthBits = reservedWidthBits
			cache.bounds = newBounds
			cache.frame = movedFrame
			return spellTimerEquipmentSideRender{
				Frame:  movedFrame,
				Reused: true,
				Moved:  true,
			}
		}
	}

	layout := computeSpellTimerEquipmentSideLayout(panel, isLeft, clientW, clientH, col, reservedWidthU, rasterizer)
	if layout.count == 0 || layout.bounds.Empty() {
		*cache = spellTimerEquipSideCache{
			valid:             true,
			col:               col,
			panel:             panel,
			clientW:           clientW,
			clientH:           clientH,
			scaleBits:         scaleBits,
			reservedWidthBits: reservedWidthBits,
			lastRasterizer:    rasterizer,
			hasHidden:         layout.hasHidden,
		}
		return spellTimerEquipmentSideRender{}
	}

	sig := buildSpellTimerEquipContentSig(&layout, col.Team, isLeft, rasterizer != nil, scaleBits)

	// 快速路径 2：重算完整布局后，像素内容与局部相对布局完全一致，仅客户区坐标平移 -> 复用 BGRA 缓冲并同步裁剪状态。
	if cache.valid &&
		cache.frame != nil &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) &&
		cache.contentSig == sig {
		if cache.bounds == layout.bounds {
			cache.col = col
			cache.panel = panel
			cache.clientW = clientW
			cache.clientH = clientH
			cache.reservedWidthBits = reservedWidthBits
			cache.hasHidden = layout.hasHidden
			return spellTimerEquipmentSideRender{
				Frame:  cache.frame,
				Reused: true,
				Moved:  false,
			}
		}
		delta := layout.bounds.Min.Sub(cache.bounds.Min)
		movedCards := make([]spellTimerCardPlacement, len(cache.frame.Cards))
		for i, c := range cache.frame.Cards {
			movedCards[i] = spellTimerCardPlacement{
				Row:  c.Row,
				Rect: c.Rect.Add(delta),
			}
		}
		movedFrame := &spellTimerOverlayFrame{
			Rect:   layout.bounds,
			Width:  cache.frame.Width,
			Height: cache.frame.Height,
			BGRA:   cache.frame.BGRA, // 复用已光栅化好的预乘 BGRA 位图，不重画
			Cards:  movedCards,
		}
		cache.col = col
		cache.panel = panel
		cache.clientW = clientW
		cache.clientH = clientH
		cache.reservedWidthBits = reservedWidthBits
		cache.bounds = layout.bounds
		cache.hasHidden = layout.hasHidden
		cache.frame = movedFrame
		return spellTimerEquipmentSideRender{
			Frame:  movedFrame,
			Reused: true,
			Moved:  true,
		}
	}

	// 常规路径：使用静态底板缓存合成预乘 BGRA 帧，并完整保存当前裁剪状态。
	frame := r.drawSideLocked(&layout, panel.s, col.Team, isLeft, rasterizer)
	*cache = spellTimerEquipSideCache{
		valid:             true,
		col:               col,
		panel:             panel,
		clientW:           clientW,
		clientH:           clientH,
		scaleBits:         scaleBits,
		reservedWidthBits: reservedWidthBits,
		lastRasterizer:    rasterizer,
		contentSig:        sig,
		bounds:            layout.bounds,
		hasHidden:         layout.hasHidden,
		frame:             frame,
	}
	return spellTimerEquipmentSideRender{
		Frame:  frame,
		Reused: false,
		Moved:  false,
	}
}

func (r *spellTimerEquipmentRenderer) drawSideLocked(
	layout *spellTimerEquipSideLayout,
	s float64,
	team spellTimerEquipmentTeam,
	isLeft bool,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	w, h := layout.bounds.Dx(), layout.bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipRadiusU * s
	placements := make([]spellTimerCardPlacement, layout.count)

	for i := 0; i < layout.count; i++ {
		item := layout.items[i]
		localRect := item.rect.Sub(layout.bounds.Min)
		placements[i] = spellTimerCardPlacement{
			Row:  item.row,
			Rect: item.rect,
		}
		tmpl := r.getPillTemplateLocked(localRect.Dx(), localRect.Dy(), radius, team, item.isTotal, isLeft, s)
		blitSpellTimerCardTemplate(buf, w, h, localRect, tmpl, localRect.Dx(), localRect.Dy())

		if rasterizer != nil && item.text != "" {
			style := spellTimerTextStyle{
				SizePx:    item.fontPx,
				Bold:      true,
				Monospace: true,
			}
			if alpha, tw, th := rasterizer.Rasterize(item.text, style); tw > 0 && th > 0 {
				localTextRect := item.textRect.Sub(layout.bounds.Min)
				tx := localTextRect.Min.X + (localTextRect.Dx()-tw)/2
				if tx < localTextRect.Min.X {
					tx = localTextRect.Min.X
				}
				ty := localRect.Min.Y + (localRect.Dy()-th)/2
				blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spellTimerColorMaybe, localTextRect)
			}
		}
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
}

func renderSpellTimerEquipmentSideStateless(
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	col spellTimerEquipmentColumn,
	reservedWidthU float64,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	layout := computeSpellTimerEquipmentSideLayout(panel, isLeft, clientW, clientH, col, reservedWidthU, rasterizer)
	if layout.count == 0 || layout.bounds.Empty() {
		return nil
	}
	w, h := layout.bounds.Dx(), layout.bounds.Dy()
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipRadiusU * panel.s
	placements := make([]spellTimerCardPlacement, layout.count)

	for i := 0; i < layout.count; i++ {
		item := layout.items[i]
		localRect := item.rect.Sub(layout.bounds.Min)
		placements[i] = spellTimerCardPlacement{
			Row:  item.row,
			Rect: item.rect,
		}
		drawSpellTimerEquipmentPill(buf, w, h, localRect, radius, col.Team, item.isTotal, isLeft, panel.s)

		if rasterizer != nil && item.text != "" {
			style := spellTimerTextStyle{
				SizePx:    item.fontPx,
				Bold:      true,
				Monospace: true,
			}
			if alpha, tw, th := rasterizer.Rasterize(item.text, style); tw > 0 && th > 0 {
				localTextRect := item.textRect.Sub(layout.bounds.Min)
				tx := localTextRect.Min.X + (localTextRect.Dx()-tw)/2
				if tx < localTextRect.Min.X {
					tx = localTextRect.Min.X
				}
				ty := localRect.Min.Y + (localRect.Dy()-th)/2
				blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spellTimerColorMaybe, localTextRect)
			}
		}
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
}

func (r *spellTimerEquipmentRenderer) getPillTemplateLocked(
	w, h int,
	radius float64,
	team spellTimerEquipmentTeam,
	isTotal, isLeft bool,
	s float64,
) []byte {
	key := spellTimerEquipPillCacheKey{
		w:          w,
		h:          h,
		radiusBits: math.Float64bits(radius),
		team:       team,
		isTotal:    isTotal,
		isLeft:     isLeft,
	}
	if r.pillCache != nil {
		if tmpl, ok := r.pillCache[key]; ok {
			return tmpl
		}
	}
	tmpl := make([]byte, w*h*4)
	drawSpellTimerEquipmentPill(tmpl, w, h, image.Rect(0, 0, w, h), radius, team, isTotal, isLeft, s)
	if r.pillCache == nil {
		r.pillCache = make(map[spellTimerEquipPillCacheKey][]byte, 8)
	}
	for len(r.pillCache) >= spellTimerEquipMaxPillCache && len(r.pillOrder) > 0 {
		evictKey := r.pillOrder[0]
		r.pillOrder = r.pillOrder[1:]
		delete(r.pillCache, evictKey)
	}
	r.pillCache[key] = tmpl
	r.pillOrder = append(r.pillOrder, key)
	return tmpl
}

func buildSpellTimerEquipContentSig(
	layout *spellTimerEquipSideLayout,
	team spellTimerEquipmentTeam,
	isLeft bool,
	hasRasterizer bool,
	scaleBits uint64,
) spellTimerEquipContentSig {
	sig := spellTimerEquipContentSig{
		w:             layout.bounds.Dx(),
		h:             layout.bounds.Dy(),
		team:          team,
		isLeft:        isLeft,
		hasRasterizer: hasRasterizer,
		scaleBits:     scaleBits,
		count:         layout.count,
	}
	for i := 0; i < layout.count; i++ {
		item := layout.items[i]
		sig.items[i] = spellTimerEquipItemSig{
			row:       item.row,
			gold:      item.gold,
			localRect: item.rect.Sub(layout.bounds.Min),
			fontPx:    item.fontPx,
			isTotal:   item.isTotal,
		}
	}
	return sig
}

// computeSpellTimerEquipAnchorX 计算单侧装备窄条的水平安全锚点与剩余可用宽度，并检测计时卡是否发生内收。
// reservedWidthU <= 0 表示当前无活跃计时卡，双侧紧贴记分板外缘展开；
// reservedWidthU > 0 时按实际最大计时卡宽度与 10u 安全间距镜像避让，若计时卡发生内收/越界则返回 ok=false 隐藏该侧。
func computeSpellTimerEquipAnchorX(
	panel spellTimerPanel,
	isLeft bool,
	clientW int,
	reservedWidthU float64,
) (anchorMinX, anchorMaxX, availW, edgeMargin int, ok bool) {
	s := panel.s
	edgeMargin = int(math.Round(spellTimerEquipEdgeMarginU * s))
	if edgeMargin < 4 {
		edgeMargin = 4
	}
	if reservedWidthU <= 0 {
		// 无计时卡：双侧直接紧贴记分板外缘（与计时卡起始基准一致），释放最大安全宽度。
		if !isLeft {
			anchorMinX = int(math.Round(panel.cx + spellTimerCardRightOffset*s))
			if anchorMinX < edgeMargin {
				return 0, 0, 0, edgeMargin, false
			}
			availW = clientW - edgeMargin - anchorMinX
		} else {
			anchorMaxX = int(math.Round(panel.cx - spellTimerCardLeftOffset*s))
			if anchorMaxX > clientW-edgeMargin {
				return 0, 0, 0, edgeMargin, false
			}
			availW = anchorMaxX - edgeMargin
		}
		return anchorMinX, anchorMaxX, availW, edgeMargin, availW > 0
	}

	// 与 computeSpellTimerCardRects 使用完全一致的整数取整基准计算实际最大计时卡占用的外边界。
	timerW := int(math.Round(reservedWidthU * s))
	if timerW < 1 {
		timerW = 1
	}
	gapPx := int(math.Round(spellTimerEquipTimerGapU * s))
	if gapPx < 4 {
		gapPx = 4
	}

	if !isLeft {
		// 右侧：先检测该侧计时卡是否发生越界内收，未内收再紧贴其外侧向右展开。
		timerStartX := int(math.Round(panel.cx + spellTimerCardRightOffset*s))
		timerEndX := timerStartX + timerW
		if timerStartX < 0 || timerEndX > clientW {
			return 0, 0, 0, edgeMargin, false
		}
		anchorMinX = timerEndX + gapPx
		availW = clientW - edgeMargin - anchorMinX
	} else {
		// 左侧（镜像）：先检测该侧计时卡是否发生越界内收，未内收再紧贴其外侧向左展开。
		timerEndX := int(math.Round(panel.cx - spellTimerCardLeftOffset*s))
		timerStartX := timerEndX - timerW
		if timerStartX < 0 || timerEndX > clientW {
			return 0, 0, 0, edgeMargin, false
		}
		anchorMaxX = timerStartX - gapPx
		availW = anchorMaxX - edgeMargin
	}
	return anchorMinX, anchorMaxX, availW, edgeMargin, availW > 0
}

// computeSpellTimerEquipmentSideLayout 计算单侧装备价值胶囊在客户区坐标中的精确布局。
// 根据实际最大计时卡宽度（0=无卡紧贴面板，220u=单列，314u=双列）与安全间距（10u）镜像避让，
// 绝不覆盖原计时卡、绝不挡比分、绝不越界或截断数字；发生卡片内收或空间不足时直接隐藏该侧。
func computeSpellTimerEquipmentSideLayout(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	col spellTimerEquipmentColumn,
	reservedWidthU float64,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipSideLayout {
	var out spellTimerEquipSideLayout
	if panel.s <= 0 || clientW <= 0 || clientH <= 0 {
		return out
	}

	s := panel.s
	rowFontPx := int(math.Round(spellTimerEquipRowFontU * s))
	if rowFontPx < 10 {
		rowFontPx = 10
	}
	totalFontPx := int(math.Round(spellTimerEquipTotalFontU * s))
	if totalFontPx < 11 {
		totalFontPx = 11
	}
	rowH := int(math.Round(spellTimerEquipRowHeightU * s))
	if rowH < rowFontPx+8 {
		rowH = rowFontPx + 8
	}
	totalH := int(math.Round(spellTimerEquipTotalHeightU * s))
	if totalH < totalFontPx+10 {
		totalH = totalFontPx + 10
	}

	padInner := int(math.Round(spellTimerEquipTextPadInnerU * s))
	if padInner < 8 {
		padInner = 8
	}
	padOuter := int(math.Round(spellTimerEquipTextPadOuterU * s))
	if padOuter < 5 {
		padOuter = 5
	}
	minW := int(math.Round(spellTimerEquipMinWidthU * s))
	if minW < padInner+padOuter+16 {
		minW = padInner + padOuter + 16
	}

	anchorMinX, anchorMaxX, availW, edgeMargin, anchorOK := computeSpellTimerEquipAnchorX(panel, isLeft, clientW, reservedWidthU)
	if !anchorOK || availW < minW {
		out.hasHidden = true
		return out
	}

	measureText := func(text string, fontPx int) (int, int) {
		if rasterizer != nil {
			return rasterizer.Measure(text, spellTimerTextStyle{
				SizePx:    fontPx,
				Bold:      true,
				Monospace: true,
			})
		}
		cw := fontPx * 6 / 10
		if cw < 4 {
			cw = 4
		}
		return len(text) * cw, fontPx
	}

	type pendingItem struct {
		row     int
		gold    int
		text    string
		y0      int
		h       int
		fontPx  int
		textW   int
		textH   int
		isTotal bool
	}
	var pending [6]pendingItem
	pendingCount := 0
	neededW := minW

	row0CenterY := panel.line + spellTimerCardCenterBaseY*s
	row0TopY := int(math.Round(row0CenterY - float64(rowH)/2))

	// 顶部队伍装备价值总额：镜像位于各侧窄条正上方（金线上方外缘，远离中央比分）。
	if col.Total.Valid && col.Total.Gold >= 0 {
		text := formatSpellTimerEquipmentGold(col.Total.Gold)
		tw, th := measureText(text, totalFontPx)
		totalCenterY := panel.line + spellTimerEquipTotalCenterOffsetU*s
		y0 := int(math.Round(totalCenterY - float64(totalH)/2))
		// 垂直方向严守不越屏且不压到第 0 行。
		if y0 >= edgeMargin && y0+totalH <= clientH-edgeMargin && y0+totalH+2 <= row0TopY {
			itemW := tw + padInner + padOuter
			if itemW > neededW {
				neededW = itemW
			}
			pending[pendingCount] = pendingItem{
				row:     spellTimerEquipmentTotalRow,
				gold:    col.Total.Gold,
				text:    text,
				y0:      y0,
				h:       totalH,
				fontPx:  totalFontPx,
				textW:   tw,
				textH:   th,
				isTotal: true,
			}
			pendingCount++
		} else {
			out.hasHidden = true
		}
	}

	// 五名英雄个人装备价值：按真实记分板行中心逐行对齐，缺失不猜。
	for row := 0; row < 5; row++ {
		val := col.Rows[row]
		if !val.Valid || val.Gold < 0 {
			continue
		}
		text := formatSpellTimerEquipmentGold(val.Gold)
		tw, th := measureText(text, rowFontPx)
		centerY := panel.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*float64(row))*s
		y0 := int(math.Round(centerY - float64(rowH)/2))
		if y0 < edgeMargin || y0+rowH > clientH-edgeMargin {
			out.hasHidden = true
			continue
		}
		itemW := tw + padInner + padOuter
		if itemW > neededW {
			neededW = itemW
		}
		pending[pendingCount] = pendingItem{
			row:     row,
			gold:    val.Gold,
			text:    text,
			y0:      y0,
			h:       rowH,
			fontPx:  rowFontPx,
			textW:   tw,
			textH:   th,
			isTotal: false,
		}
		pendingCount++
	}

	if pendingCount == 0 {
		return out
	}

	// 超过剩余可用宽度时直接隐藏该侧，严禁截断数字、严禁向内挤压覆盖原计时卡。
	if neededW > availW {
		out.hasHidden = true
		return out
	}

	colW := neededW
	var x0, x1 int
	if !isLeft {
		x0 = anchorMinX
		x1 = x0 + colW
	} else {
		x1 = anchorMaxX
		x0 = x1 - colW
	}
	if x0 < edgeMargin || x1 > clientW-edgeMargin {
		out.hasHidden = true
		return out
	}

	var bounds image.Rectangle
	for i := 0; i < pendingCount; i++ {
		p := pending[i]
		rect := image.Rect(x0, p.y0, x1, p.y0+p.h)
		var textRect image.Rectangle
		if !isLeft {
			// 右侧窄条：色条在左内缘，文字区位于 [x0+padInner, x1-padOuter]
			textRect = image.Rect(x0+padInner, p.y0, x1-padOuter, p.y0+p.h)
		} else {
			// 左侧窄条（镜像）：色条在右内缘，文字区位于 [x0+padOuter, x1-padInner]
			textRect = image.Rect(x0+padOuter, p.y0, x1-padInner, p.y0+p.h)
		}
		out.items[i] = spellTimerEquipLayoutItem{
			row:      p.row,
			gold:     p.gold,
			text:     p.text,
			rect:     rect,
			textRect: textRect,
			fontPx:   p.fontPx,
			isTotal:  p.isTotal,
			textW:    p.textW,
			textH:    p.textH,
		}
		if i == 0 {
			bounds = rect
		} else {
			bounds = bounds.Union(rect)
		}
	}
	out.bounds = bounds
	out.colW = colW
	out.count = pendingCount
	return out
}

// shiftSpellTimerEquipBounds 在输入内容与缩放未变、仅面板平移或计时卡预留宽度变化时，
// 快速校验新位置是否仍在安全区内、未触发计时卡内收且全部项保持可见。
func shiftSpellTimerEquipBounds(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	reservedWidthU float64,
	sig *spellTimerEquipContentSig,
) (image.Rectangle, bool) {
	if panel.s <= 0 || sig.count <= 0 || sig.w <= 0 || sig.h <= 0 {
		return image.Rectangle{}, false
	}
	s := panel.s
	anchorMinX, anchorMaxX, availW, edgeMargin, anchorOK := computeSpellTimerEquipAnchorX(panel, isLeft, clientW, reservedWidthU)
	if !anchorOK || sig.w > availW {
		return image.Rectangle{}, false
	}

	var x0, x1 int
	if !isLeft {
		x0 = anchorMinX
		x1 = x0 + sig.w
	} else {
		x1 = anchorMaxX
		x0 = x1 - sig.w
	}
	if x0 < edgeMargin || x1 > clientW-edgeMargin {
		return image.Rectangle{}, false
	}

	row0H := int(math.Round(spellTimerEquipRowHeightU * s))
	rowFontPx := int(math.Round(spellTimerEquipRowFontU * s))
	if rowFontPx < 10 {
		rowFontPx = 10
	}
	if row0H < rowFontPx+8 {
		row0H = rowFontPx + 8
	}
	row0TopY := int(math.Round(panel.line + spellTimerCardCenterBaseY*s - float64(row0H)/2))

	// 以首项为锚反推新包围盒的 Min.Y，并核验所有项的相对 Y 与边界完全一致。
	first := sig.items[0]
	var firstY0 int
	if first.isTotal {
		firstY0 = int(math.Round(panel.line + spellTimerEquipTotalCenterOffsetU*s - float64(first.localRect.Dy())/2))
	} else {
		firstY0 = int(math.Round(panel.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*float64(first.row))*s - float64(first.localRect.Dy())/2))
	}
	minY := firstY0 - first.localRect.Min.Y
	maxY := minY + sig.h
	if minY < edgeMargin || maxY > clientH-edgeMargin {
		return image.Rectangle{}, false
	}
	for i := 0; i < sig.count; i++ {
		it := sig.items[i]
		var expectedY0 int
		if it.isTotal {
			expectedY0 = int(math.Round(panel.line + spellTimerEquipTotalCenterOffsetU*s - float64(it.localRect.Dy())/2))
			if expectedY0+it.localRect.Dy()+2 > row0TopY {
				return image.Rectangle{}, false
			}
		} else {
			expectedY0 = int(math.Round(panel.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*float64(it.row))*s - float64(it.localRect.Dy())/2))
		}
		if expectedY0 != minY+it.localRect.Min.Y {
			return image.Rectangle{}, false
		}
	}
	return image.Rect(x0, minY, x1, maxY), true
}

// formatSpellTimerEquipmentGold 将非负装备金币格式化为千分位数字（0 合法返回 "0"）。
func formatSpellTimerEquipmentGold(gold int) string {
	if gold <= 0 {
		return "0"
	}
	var buf [32]byte
	dst := len(buf)
	digits := 0
	for n := gold; n > 0; n /= 10 {
		if digits == 3 {
			dst--
			buf[dst] = ','
			digits = 0
		}
		dst--
		buf[dst] = byte('0' + n%10)
		digits++
	}
	return string(buf[dst:])
}

func spellTimerEquipAccentColor(team spellTimerEquipmentTeam) color.RGBA {
	switch team {
	case spellTimerEquipmentTeamBlue:
		return spellTimerEquipColorBlue
	case spellTimerEquipmentTeamRed:
		return spellTimerEquipColorRed
	default:
		return spellTimerColorBorder
	}
}

// drawSpellTimerEquipmentPill 绘制深色圆角渐变胶囊、1px 细描边与内侧窄蓝/红阵营提示色条（预乘 BGRA）。
func drawSpellTimerEquipmentPill(
	buf []byte,
	bufW, bufH int,
	rect image.Rectangle,
	radius float64,
	team spellTimerEquipmentTeam,
	isTotal, isLeft bool,
	s float64,
) {
	if rect.Empty() {
		return
	}
	// 先绘制与原计时卡一致的深色渐变底板与 1px 细描边。
	drawSpellTimerRoundedCard(buf, bufW, bufH, rect, radius)

	// 顶部队伍总额在细描边上叠加极轻暖金微辉，区分总额与个人行层级。
	if isTotal {
		maxR := math.Min(float64(rect.Dx()), float64(rect.Dy())) / 2
		r := radius
		if r > maxR {
			r = maxR
		}
		if r < 0 {
			r = 0
		}
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			if y < 0 || y >= bufH {
				continue
			}
			for x := rect.Min.X; x < rect.Max.X; x++ {
				if x < 0 || x >= bufW {
					continue
				}
				dist := signedDistRoundedRect(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, float64(rect.Dx()), float64(rect.Dy()), r)
				if dist <= -1.2 || dist >= 0.5 {
					continue
				}
				cov := spellTimerClamp01(0.5 - dist)
				a := uint8(math.Round(68.0 * cov))
				blendPremulBGRA(buf, (y*bufW+x)*4, spellTimerColorMaybe.R, spellTimerColorMaybe.G, spellTimerColorMaybe.B, a)
			}
		}
	}

	// 内侧窄蓝/红阵营提示条（左列在右内缘，右列在左内缘，对称指向记分板）。
	accentCol := spellTimerEquipAccentColor(team)
	accentW := int(math.Round(spellTimerEquipAccentWidthU * s))
	if accentW < 2 {
		accentW = 2
	}
	insetX := int(math.Round(spellTimerEquipAccentInsetXU * s))
	if insetX < 3 {
		insetX = 3
	}
	insetY := int(math.Round(spellTimerEquipAccentInsetYU * s))
	if insetY < 3 {
		insetY = 3
	}
	if rect.Dy() <= insetY*2+2 {
		insetY = 2
	}

	var ax0, ax1 int
	if !isLeft {
		ax0 = rect.Min.X + insetX
		ax1 = ax0 + accentW
	} else {
		ax1 = rect.Max.X - insetX
		ax0 = ax1 - accentW
	}
	ay0 := rect.Min.Y + insetY
	ay1 := rect.Max.Y - insetY
	if ax0 < rect.Min.X || ax1 > rect.Max.X || ay0 >= ay1 {
		return
	}

	barW := float64(ax1 - ax0)
	barH := float64(ay1 - ay0)
	barR := math.Min(barW, barH) / 2
	for y := ay0; y < ay1; y++ {
		if y < 0 || y >= bufH {
			continue
		}
		for x := ax0; x < ax1; x++ {
			if x < 0 || x >= bufW {
				continue
			}
			dist := signedDistRoundedRect(float64(x-ax0)+0.5, float64(y-ay0)+0.5, barW, barH, barR)
			cov := spellTimerClamp01(0.5 - dist)
			if cov <= 0 {
				continue
			}
			a := uint8(math.Round(float64(accentCol.A) * cov))
			blendPremulBGRA(buf, (y*bufW+x)*4, accentCol.R, accentCol.G, accentCol.B, a)
		}
	}
}
