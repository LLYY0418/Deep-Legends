package main

import (
	"image"
	"image/color"
	"math"
	"sync"
)

// R352 P4.2 / R353 P2 记分板内嵌装备价值几何与配色常量（沿用 spell_timer_locate.go 的 u 坐标系：1440p 下 1u = 1px）。
// 以 2000×1250 实图（panel = cx:1000, line:352.8, s:1250/1440）校准：
//   - 左右七格装备栏 x ≈ 716..991 / 1341..1616，非镜像对称；
//   - 个人胶囊靠七格装备栏外端对齐：左胶囊左边界 cx-327u（≈716）、右胶囊右边界 cx+710u（≈1616），行内文字相应靠外且差值跟在金额后；
//   - 首行装备图标 y ≈ 390..427，行距 87.5px（100.8u），个人胶囊位于每行装备栏正上方空隙（center = line + (26.4 + 100.8*row)*s）；
//   - 顶部双方总额位于统计行两端空位（centerX = cx ± 678u, centerY = line - 41.6u），宽 ≤ 140u，避开 x=490 / 1500 的资源图标与数字，不加差值。
const (
	spellTimerEquipPersonalLeftEdgeXU  = -327.0
	spellTimerEquipPersonalRightEdgeXU = 710.0
	spellTimerEquipPersonalBaseYU      = 26.4
	spellTimerEquipRowHeightU          = 22.0
	spellTimerEquipRowFontU            = 14.0
	spellTimerEquipRowMinFontPx        = 9
	spellTimerEquipRowMinWidthU        = 68.0
	spellTimerEquipRowMaxWidthU        = 240.0 // 严格小于七格装备栏宽（~317u），绝不外溢到 KDA 或中缝
	spellTimerEquipRowPadOuterU        = 11.0  // 外侧含细队色条留白
	spellTimerEquipRowPadInnerU        = 8.0   // 内侧留白
	spellTimerEquipDiffGapU            = 3.0   // 金额与差值间距
	spellTimerEquipRowRadiusU          = 5.5
	spellTimerEquipAccentWidthU        = 2.5
	spellTimerEquipAccentInsetXU       = 4.0
	spellTimerEquipAccentInsetYU       = 4.0

	spellTimerEquipTotalCenterOffsetXU = 678.0
	spellTimerEquipTotalCenterOffsetYU = -41.6
	spellTimerEquipTotalHeightU        = 28.0
	spellTimerEquipTotalFontU          = 16.0
	spellTimerEquipTotalMinFontPx      = 9
	spellTimerEquipTotalMinWidthU      = 82.0
	spellTimerEquipTotalMaxWidthU      = 140.0 // 严格 ≤ 140u，避开 x=490 和 1500 资源区
	spellTimerEquipTotalPadXU          = 9.0
	spellTimerEquipTotalRadiusU        = 7.0
	spellTimerEquipCoinSizeU           = 13.0
	spellTimerEquipCoinGapU            = 5.0

	spellTimerEquipEdgeMarginU = 4.0 // 与窗口边缘的最小安全留白

	// spellTimerEquipmentTotalRow 标识顶部队伍总额独立帧 Cards 中使用的虚拟行号。
	spellTimerEquipmentTotalRow = -1

	// 胶囊底板模板缓存上限：同时受条目数与总字节数双重约束，Reset 立即释放。
	spellTimerEquipMaxPillCache      = 32
	spellTimerEquipMaxPillCacheBytes = 512 * 1024
)

var (
	// 内嵌轻薄深底配色：延续 spell_timer_render.go 深色渐变与细描边，但更轻薄通透以贴合记分板。
	spellTimerEquipBgTop       = color.RGBA{R: 0x16, G: 0x1c, B: 0x29, A: 206}
	spellTimerEquipBgBottom    = color.RGBA{R: 0x0a, G: 0x0d, B: 0x14, A: 214}
	spellTimerEquipBorder      = color.RGBA{R: 0x3b, G: 0x48, B: 0x63, A: 185}
	spellTimerEquipTotalBgTop  = color.RGBA{R: 0x14, G: 0x1a, B: 0x26, A: 212}
	spellTimerEquipTotalBgBot  = color.RGBA{R: 0x09, G: 0x0c, B: 0x13, A: 220}
	spellTimerEquipTotalBorder = color.RGBA{R: 0x44, G: 0x52, B: 0x6e, A: 190}

	// 队色细条与顶部队色数字配色（深底高对比，蓝红随实际队伍）。
	spellTimerEquipColorBlue     = color.RGBA{R: 0x3b, G: 0x9e, B: 0xff, A: 245}
	spellTimerEquipColorRed      = color.RGBA{R: 0xe8, G: 0x54, B: 0x5e, A: 245}
	spellTimerEquipColorBlueText = color.RGBA{R: 0x5c, G: 0xb8, B: 0xff, A: 255}
	spellTimerEquipColorRedText  = color.RGBA{R: 0xff, G: 0x6b, B: 0x74, A: 255}

	// 同行装备经济差配色：括号与差值统一正绿、负红、零中性。
	spellTimerEquipColorDiffPos  = color.RGBA{R: 0x4a, G: 0xde, B: 0x80, A: 255}
	spellTimerEquipColorDiffNeg  = color.RGBA{R: 0xff, G: 0x64, B: 0x6c, A: 255}
	spellTimerEquipColorDiffZero = spellTimerColorSecondary

	// 顶部小金色钱币配色。
	spellTimerEquipCoinRim       = color.RGBA{R: 0xd4, G: 0x9a, B: 0x2a, A: 255}
	spellTimerEquipCoinHighlight = color.RGBA{R: 0xff, G: 0xe2, B: 0x8a, A: 255}
	spellTimerEquipCoinFace      = color.RGBA{R: 0xe8, G: 0xb2, B: 0x3c, A: 255}
	spellTimerEquipCoinGlint     = color.RGBA{R: 0xff, G: 0xf4, B: 0xc6, A: 255}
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

// spellTimerEquipmentSideRender 表示单块独立装备价值浮层的渲染结果。
type spellTimerEquipmentSideRender struct {
	NeedsRelayout bool                    // 边缘压缩后拖回时，行数不变也需要恢复原宽与差值。
	Frame         *spellTimerOverlayFrame // 为 nil 表示无可见内容或越界已隐藏
	Reused        bool                    // true 表示复用上一帧位图（未重画、未重光栅化）
	Moved         bool                    // true 表示位图内容未变但客户区位置变化（仅需移动窗口）
}

// spellTimerEquipmentRenderResult 表示记分板内嵌四块独立紧凑浮层的渲染结果：
//   - Left / Right：纯个人五格装备栏上方窄列；
//   - LeftTotal / RightTotal：顶部统计行左右两端独立紧凑总额帧。
type spellTimerEquipmentRenderResult struct {
	Left       spellTimerEquipmentSideRender
	Right      spellTimerEquipmentSideRender
	LeftTotal  spellTimerEquipmentSideRender
	RightTotal spellTimerEquipmentSideRender
}

// spellTimerEquipRowDiff 表示单行同位对比差值（本侧减对侧）。
// valid=false 表示本侧或对侧任一未知（不显示差值）；valid=true 时 diff 可为正、负或 0。
type spellTimerEquipRowDiff struct {
	diff  int
	valid bool
}

type spellTimerEquipPillCacheKey struct {
	w           int
	h           int
	radiusBits  uint64
	team        spellTimerEquipmentTeam
	isTotal     bool
	accentRight bool
	accentW     int
	insetX      int
	insetY      int
}

type spellTimerEquipPersonalItem struct {
	row      int
	gold     int
	hasDiff  bool
	diff     int
	goldText string
	diffText string
	rect     image.Rectangle // 客户区坐标
	textRect image.Rectangle // 客户区坐标中的可用文字区
	fontPx   int
	goldW    int
	goldH    int
	diffW    int
	diffH    int
	diffGap  int
	textW    int
	textH    int
}

type spellTimerEquipPersonalLayout struct {
	bounds    image.Rectangle
	colW      int
	count     int
	items     [5]spellTimerEquipPersonalItem
	hasHidden bool
}

type spellTimerEquipPersonalItemSig struct {
	row       int
	gold      int
	hasDiff   bool
	diff      int
	diffGap   int
	localRect image.Rectangle
	fontPx    int
}

type spellTimerEquipPersonalContentSig struct {
	w             int
	h             int
	team          spellTimerEquipmentTeam
	isLeft        bool
	hasRasterizer bool
	scaleBits     uint64
	count         int
	items         [5]spellTimerEquipPersonalItemSig
}

type spellTimerEquipPersonalCache struct {
	valid          bool
	team           spellTimerEquipmentTeam
	rows           [5]spellTimerEquipmentValue
	diffs          [5]spellTimerEquipRowDiff
	panel          spellTimerPanel
	clientW        int
	clientH        int
	scaleBits      uint64
	lastRasterizer spellTimerTextRasterizer
	contentSig     spellTimerEquipPersonalContentSig
	bounds         image.Rectangle
	hasHidden      bool
	frame          *spellTimerOverlayFrame
}

type spellTimerEquipTotalLayout struct {
	valid     bool
	gold      int
	text      string
	rect      image.Rectangle // 客户区坐标
	coinRect  image.Rectangle // 客户区坐标中的小金色钱币区域
	textRect  image.Rectangle // 客户区坐标中的队色数字区域
	fontPx    int
	textW     int
	textH     int
	hasHidden bool
}

type spellTimerEquipTotalContentSig struct {
	w             int
	h             int
	team          spellTimerEquipmentTeam
	isLeft        bool
	hasRasterizer bool
	scaleBits     uint64
	gold          int
	fontPx        int
	coinLocalRect image.Rectangle
	textLocalRect image.Rectangle
}

type spellTimerEquipTotalCache struct {
	valid          bool
	team           spellTimerEquipmentTeam
	total          spellTimerEquipmentValue
	panel          spellTimerPanel
	clientW        int
	clientH        int
	scaleBits      uint64
	lastRasterizer spellTimerTextRasterizer
	contentSig     spellTimerEquipTotalContentSig
	bounds         image.Rectangle
	hasHidden      bool
	frame          *spellTimerOverlayFrame
}

// spellTimerEquipmentRenderer 独立缓存四块内嵌浮层（左右个人窄列 + 左右顶部总额）及底板模板，
// 支持静态零分配复用与仅平移不重画，底板模板受条目数与总字节数双重上限约束，并发安全。
type spellTimerEquipmentRenderer struct {
	mu             sync.Mutex
	pillCache      map[spellTimerEquipPillCacheKey][]byte
	pillOrder      []spellTimerEquipPillCacheKey
	pillCacheBytes int
	left           spellTimerEquipPersonalCache
	right          spellTimerEquipPersonalCache
	leftTotal      spellTimerEquipTotalCache
	rightTotal     spellTimerEquipTotalCache
}

// newSpellTimerEquipmentRenderer 创建四块内嵌装备价值浮层渲染器。
func newSpellTimerEquipmentRenderer() *spellTimerEquipmentRenderer {
	return &spellTimerEquipmentRenderer{}
}

// Reset 清空底板缓存与四块独立帧快照，用于会话关闭时释放引用。
func (r *spellTimerEquipmentRenderer) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pillCache = nil
	r.pillOrder = nil
	r.pillCacheBytes = 0
	r.left = spellTimerEquipPersonalCache{}
	r.right = spellTimerEquipPersonalCache{}
	r.leftTotal = spellTimerEquipTotalCache{}
	r.rightTotal = spellTimerEquipTotalCache{}
}

// Render 渲染记分板内嵌四块独立紧凑装备价值浮层（Left/Right 个人窄列，LeftTotal/RightTotal 顶部总额）。
// 静态命中返回 Reused=true, Moved=false 且零分配；仅面板平移返回 Reused=true, Moved=true 并复用 BGRA 不重画。
func (r *spellTimerEquipmentRenderer) Render(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	if r == nil {
		return renderSpellTimerEquipmentOverlay(panel, clientW, clientH, input, rasterizer)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	result := spellTimerEquipmentRenderResult{
		Left:       r.renderPersonalLocked(&r.left, true, panel, clientW, clientH, input.Left.Team, input.Left.Rows, input.Right.Rows, rasterizer),
		Right:      r.renderPersonalLocked(&r.right, false, panel, clientW, clientH, input.Right.Team, input.Right.Rows, input.Left.Rows, rasterizer),
		LeftTotal:  r.renderTotalLocked(&r.leftTotal, true, panel, clientW, clientH, input.Left.Team, input.Left.Total, rasterizer),
		RightTotal: r.renderTotalLocked(&r.rightTotal, false, panel, clientW, clientH, input.Right.Team, input.Right.Total, rasterizer),
	}
	result.Left.NeedsRelayout = r.left.hasHidden
	result.Right.NeedsRelayout = r.right.hasHidden
	return result
}

// renderSpellTimerEquipmentOverlay 为无状态纯 Go 渲染函数，输出四块独立紧凑预乘 BGRA 浮层。
func renderSpellTimerEquipmentOverlay(
	panel spellTimerPanel,
	clientW, clientH int,
	input spellTimerEquipmentInput,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentRenderResult {
	return spellTimerEquipmentRenderResult{
		Left:       spellTimerEquipmentSideRender{Frame: renderSpellTimerEquipmentPersonalStateless(true, panel, clientW, clientH, input.Left.Team, input.Left.Rows, input.Right.Rows, rasterizer)},
		Right:      spellTimerEquipmentSideRender{Frame: renderSpellTimerEquipmentPersonalStateless(false, panel, clientW, clientH, input.Right.Team, input.Right.Rows, input.Left.Rows, rasterizer)},
		LeftTotal:  spellTimerEquipmentSideRender{Frame: renderSpellTimerEquipmentTotalStateless(true, panel, clientW, clientH, input.Left.Team, input.Left.Total, rasterizer)},
		RightTotal: spellTimerEquipmentSideRender{Frame: renderSpellTimerEquipmentTotalStateless(false, panel, clientW, clientH, input.Right.Team, input.Right.Total, rasterizer)},
	}
}

// computeSpellTimerEquipRowDiffs 按已排好的屏幕同行位置计算本侧减对侧差值（值类型栈上计算，零分配）。
// 任一侧未知（Valid=false 或 Gold<0）时标记 valid=false，不显示差值；0 金币视为有效值。
func computeSpellTimerEquipRowDiffs(rows, oppRows [5]spellTimerEquipmentValue) [5]spellTimerEquipRowDiff {
	var diffs [5]spellTimerEquipRowDiff
	for row := 0; row < 5; row++ {
		if rows[row].Valid && rows[row].Gold >= 0 && oppRows[row].Valid && oppRows[row].Gold >= 0 {
			diffs[row] = spellTimerEquipRowDiff{
				diff:  rows[row].Gold - oppRows[row].Gold,
				valid: true,
			}
		}
	}
	return diffs
}

func (r *spellTimerEquipmentRenderer) renderPersonalLocked(
	cache *spellTimerEquipPersonalCache,
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	team spellTimerEquipmentTeam,
	rows [5]spellTimerEquipmentValue,
	oppRows [5]spellTimerEquipmentValue,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentSideRender {
	scaleBits := math.Float64bits(panel.s)
	diffs := computeSpellTimerEquipRowDiffs(rows, oppRows)
	// 快速路径 1：同输入（含对侧造成的差值）、同面板、同窗口、同光栅器 -> 零分配直接复用上一帧指针。
	if cache.valid &&
		cache.team == team &&
		cache.rows == rows &&
		cache.diffs == diffs &&
		cache.panel == panel &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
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

	// 快速路径 2：同输入同差值同缩放同窗口且上一帧无局部裁剪，仅面板平移 -> 零格式化、零光栅化、复用 BGRA。
	// 若 cache.hasHidden 为 true（此前有行因边缘裁剪隐藏或窄边降级），平移后可能恢复，必须落回完整布局重算。
	if cache.valid &&
		cache.frame != nil &&
		!cache.hasHidden &&
		cache.team == team &&
		cache.rows == rows &&
		cache.diffs == diffs &&
		cache.scaleBits == scaleBits &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) {
		if newBounds, ok := shiftSpellTimerEquipPersonalBounds(panel, isLeft, clientW, clientH, &cache.contentSig); ok {
			if newBounds == cache.bounds {
				cache.panel = panel
				return spellTimerEquipmentSideRender{
					Frame:  cache.frame,
					Reused: true,
					Moved:  false,
				}
			}
			movedFrame := shiftSpellTimerOverlayFrame(cache.frame, newBounds)
			cache.panel = panel
			cache.bounds = newBounds
			cache.frame = movedFrame
			return spellTimerEquipmentSideRender{
				Frame:  movedFrame,
				Reused: true,
				Moved:  true,
			}
		}
	}

	layout := computeSpellTimerEquipmentPersonalLayout(panel, isLeft, clientW, clientH, rows, diffs, rasterizer)
	if layout.count == 0 || layout.bounds.Empty() {
		*cache = spellTimerEquipPersonalCache{
			valid:          true,
			team:           team,
			rows:           rows,
			diffs:          diffs,
			panel:          panel,
			clientW:        clientW,
			clientH:        clientH,
			scaleBits:      scaleBits,
			lastRasterizer: rasterizer,
			hasHidden:      layout.hasHidden,
		}
		return spellTimerEquipmentSideRender{}
	}

	sig := buildSpellTimerEquipPersonalContentSig(&layout, team, isLeft, rasterizer != nil, scaleBits)

	// 完整布局重算后若局部像素签名与上一帧完全一致，仍可复用 BGRA 缓冲并同步最新裁剪状态。
	if cache.valid &&
		cache.frame != nil &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) &&
		cache.contentSig == sig {
		if cache.bounds == layout.bounds {
			cache.team = team
			cache.rows = rows
			cache.diffs = diffs
			cache.panel = panel
			cache.clientW = clientW
			cache.clientH = clientH
			cache.hasHidden = layout.hasHidden
			return spellTimerEquipmentSideRender{
				Frame:  cache.frame,
				Reused: true,
				Moved:  false,
			}
		}
		movedFrame := shiftSpellTimerOverlayFrame(cache.frame, layout.bounds)
		cache.team = team
		cache.rows = rows
		cache.diffs = diffs
		cache.panel = panel
		cache.clientW = clientW
		cache.clientH = clientH
		cache.bounds = layout.bounds
		cache.hasHidden = layout.hasHidden
		cache.frame = movedFrame
		return spellTimerEquipmentSideRender{
			Frame:  movedFrame,
			Reused: true,
			Moved:  true,
		}
	}

	frame := r.drawPersonalLocked(&layout, isLeft, panel.s, team, rasterizer)
	*cache = spellTimerEquipPersonalCache{
		valid:          true,
		team:           team,
		rows:           rows,
		diffs:          diffs,
		panel:          panel,
		clientW:        clientW,
		clientH:        clientH,
		scaleBits:      scaleBits,
		lastRasterizer: rasterizer,
		contentSig:     sig,
		bounds:         layout.bounds,
		hasHidden:      layout.hasHidden,
		frame:          frame,
	}
	return spellTimerEquipmentSideRender{
		Frame:  frame,
		Reused: false,
		Moved:  false,
	}
}

func (r *spellTimerEquipmentRenderer) renderTotalLocked(
	cache *spellTimerEquipTotalCache,
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	team spellTimerEquipmentTeam,
	total spellTimerEquipmentValue,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipmentSideRender {
	scaleBits := math.Float64bits(panel.s)
	// 快速路径 1：同总额、同阵营、同面板、同窗口、同光栅器 -> 零分配直接复用上一帧指针。
	if cache.valid &&
		cache.team == team &&
		cache.total == total &&
		cache.panel == panel &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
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

	// 快速路径 2：同总额同缩放同窗口且上一帧未裁剪，仅面板平移 -> 零光栅化、复用 BGRA。
	if cache.valid &&
		cache.frame != nil &&
		!cache.hasHidden &&
		cache.team == team &&
		cache.total == total &&
		cache.scaleBits == scaleBits &&
		cache.clientW == clientW &&
		cache.clientH == clientH &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) {
		if newBounds, ok := shiftSpellTimerEquipTotalBounds(panel, isLeft, clientW, clientH, &cache.contentSig); ok {
			if newBounds == cache.bounds {
				cache.panel = panel
				return spellTimerEquipmentSideRender{
					Frame:  cache.frame,
					Reused: true,
					Moved:  false,
				}
			}
			movedFrame := shiftSpellTimerOverlayFrame(cache.frame, newBounds)
			cache.panel = panel
			cache.bounds = newBounds
			cache.frame = movedFrame
			return spellTimerEquipmentSideRender{
				Frame:  movedFrame,
				Reused: true,
				Moved:  true,
			}
		}
	}

	layout := computeSpellTimerEquipmentTotalLayout(panel, isLeft, clientW, clientH, total, rasterizer)
	if !layout.valid || layout.rect.Empty() {
		*cache = spellTimerEquipTotalCache{
			valid:          true,
			team:           team,
			total:          total,
			panel:          panel,
			clientW:        clientW,
			clientH:        clientH,
			scaleBits:      scaleBits,
			lastRasterizer: rasterizer,
			hasHidden:      layout.hasHidden,
		}
		return spellTimerEquipmentSideRender{}
	}

	sig := buildSpellTimerEquipTotalContentSig(&layout, team, isLeft, rasterizer != nil, scaleBits)

	if cache.valid &&
		cache.frame != nil &&
		sameSpellTimerRasterizer(cache.lastRasterizer, rasterizer) &&
		cache.contentSig == sig {
		if cache.bounds == layout.rect {
			cache.team = team
			cache.total = total
			cache.panel = panel
			cache.clientW = clientW
			cache.clientH = clientH
			cache.hasHidden = layout.hasHidden
			return spellTimerEquipmentSideRender{
				Frame:  cache.frame,
				Reused: true,
				Moved:  false,
			}
		}
		movedFrame := shiftSpellTimerOverlayFrame(cache.frame, layout.rect)
		cache.team = team
		cache.total = total
		cache.panel = panel
		cache.clientW = clientW
		cache.clientH = clientH
		cache.bounds = layout.rect
		cache.hasHidden = layout.hasHidden
		cache.frame = movedFrame
		return spellTimerEquipmentSideRender{
			Frame:  movedFrame,
			Reused: true,
			Moved:  true,
		}
	}

	frame := r.drawTotalLocked(&layout, panel.s, team, rasterizer)
	*cache = spellTimerEquipTotalCache{
		valid:          true,
		team:           team,
		total:          total,
		panel:          panel,
		clientW:        clientW,
		clientH:        clientH,
		scaleBits:      scaleBits,
		lastRasterizer: rasterizer,
		contentSig:     sig,
		bounds:         layout.rect,
		hasHidden:      layout.hasHidden,
		frame:          frame,
	}
	return spellTimerEquipmentSideRender{
		Frame:  frame,
		Reused: false,
		Moved:  false,
	}
}

func shiftSpellTimerOverlayFrame(src *spellTimerOverlayFrame, newBounds image.Rectangle) *spellTimerOverlayFrame {
	delta := newBounds.Min.Sub(src.Rect.Min)
	movedCards := make([]spellTimerCardPlacement, len(src.Cards))
	for i, c := range src.Cards {
		movedCards[i] = spellTimerCardPlacement{
			Row:  c.Row,
			Rect: c.Rect.Add(delta),
		}
	}
	return &spellTimerOverlayFrame{
		Rect:   newBounds,
		Width:  src.Width,
		Height: src.Height,
		BGRA:   src.BGRA, // 复用已光栅化好的预乘 BGRA 位图，不重画
		Cards:  movedCards,
	}
}

// drawSpellTimerEquipPersonalText 按外端对齐绘制单行金额（暖金）与紧随其后的同位差值（正绿/负红/零中性）。
// 有状态与无状态路径共用此函数，确保逐像素完全一致。
func drawSpellTimerEquipPersonalText(
	buf []byte,
	bufW, bufH int,
	localRect, localTextRect image.Rectangle,
	isLeft bool,
	item *spellTimerEquipPersonalItem,
	rasterizer spellTimerTextRasterizer,
) {
	if rasterizer == nil || item.goldText == "" {
		return
	}
	style := spellTimerTextStyle{
		SizePx:    item.fontPx,
		Bold:      true,
		Monospace: true,
	}
	goldAlpha, gw, gh := rasterizer.Rasterize(item.goldText, style)
	if gw <= 0 || gh <= 0 {
		return
	}
	var diffAlpha []byte
	var dw, dh int
	if item.hasDiff && item.diffText != "" {
		diffAlpha, dw, dh = rasterizer.Rasterize(item.diffText, style)
	}
	totalW := gw
	if dw > 0 && dh > 0 {
		totalW += item.diffGap + dw
	}

	var startX int
	if isLeft {
		// 左侧靠左（外端）对齐，金额在前、差值紧随其后。
		startX = localTextRect.Min.X
	} else {
		// 右侧靠右（外端）对齐，金额仍在差值之前。
		startX = localTextRect.Max.X - totalW
		if startX < localTextRect.Min.X {
			startX = localTextRect.Min.X
		}
	}

	goldY := localRect.Min.Y + (localRect.Dy()-gh)/2
	blendSpellTimerAlphaMask(buf, bufW, bufH, startX, goldY, gw, gh, goldAlpha, spellTimerColorMaybe, localTextRect)
	if dw > 0 && dh > 0 {
		diffX := startX + gw + item.diffGap
		diffY := localRect.Min.Y + (localRect.Dy()-dh)/2
		blendSpellTimerAlphaMask(buf, bufW, bufH, diffX, diffY, dw, dh, diffAlpha, spellTimerEquipDiffColor(item.diff), localTextRect)
	}
}

func (r *spellTimerEquipmentRenderer) drawPersonalLocked(
	layout *spellTimerEquipPersonalLayout,
	isLeft bool,
	s float64,
	team spellTimerEquipmentTeam,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	w, h := layout.bounds.Dx(), layout.bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	// 每次绘制均分配独立帧缓冲，绝不复用或原地修改仍被原生窗口引用的 BGRA。
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipRowRadiusU * s
	accentRight := !isLeft
	placements := make([]spellTimerCardPlacement, layout.count)

	for i := 0; i < layout.count; i++ {
		item := &layout.items[i]
		localRect := item.rect.Sub(layout.bounds.Min)
		placements[i] = spellTimerCardPlacement{
			Row:  item.row,
			Rect: item.rect,
		}
		tmpl := r.getPillTemplateLocked(localRect.Dx(), localRect.Dy(), radius, team, false, accentRight, s)
		blitSpellTimerCardTemplate(buf, w, h, localRect, tmpl, localRect.Dx(), localRect.Dy())

		localTextRect := item.textRect.Sub(layout.bounds.Min)
		drawSpellTimerEquipPersonalText(buf, w, h, localRect, localTextRect, isLeft, item, rasterizer)
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
}

func (r *spellTimerEquipmentRenderer) drawTotalLocked(
	layout *spellTimerEquipTotalLayout,
	s float64,
	team spellTimerEquipmentTeam,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	w, h := layout.rect.Dx(), layout.rect.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipTotalRadiusU * s
	localRect := image.Rect(0, 0, w, h)
	tmpl := r.getPillTemplateLocked(w, h, radius, team, true, false, s)
	blitSpellTimerCardTemplate(buf, w, h, localRect, tmpl, w, h)

	localCoin := layout.coinRect.Sub(layout.rect.Min)
	drawSpellTimerEquipGoldCoin(buf, w, h, localCoin)

	if rasterizer != nil && layout.text != "" {
		style := spellTimerTextStyle{
			SizePx:    layout.fontPx,
			Bold:      true,
			Monospace: true,
		}
		if alpha, tw, th := rasterizer.Rasterize(layout.text, style); tw > 0 && th > 0 {
			localTextRect := layout.textRect.Sub(layout.rect.Min)
			tx := localTextRect.Min.X + (localTextRect.Dx()-tw)/2
			if tx < localTextRect.Min.X {
				tx = localTextRect.Min.X
			}
			ty := localRect.Min.Y + (localRect.Dy()-th)/2
			blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spellTimerEquipTotalTextColor(team), localTextRect)
		}
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.rect,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards: []spellTimerCardPlacement{
			{
				Row:  spellTimerEquipmentTotalRow,
				Rect: layout.rect,
			},
		},
	}
}

func renderSpellTimerEquipmentPersonalStateless(
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	team spellTimerEquipmentTeam,
	rows [5]spellTimerEquipmentValue,
	oppRows [5]spellTimerEquipmentValue,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	diffs := computeSpellTimerEquipRowDiffs(rows, oppRows)
	layout := computeSpellTimerEquipmentPersonalLayout(panel, isLeft, clientW, clientH, rows, diffs, rasterizer)
	if layout.count == 0 || layout.bounds.Empty() {
		return nil
	}
	w, h := layout.bounds.Dx(), layout.bounds.Dy()
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipRowRadiusU * panel.s
	accentRight := !isLeft
	placements := make([]spellTimerCardPlacement, layout.count)

	for i := 0; i < layout.count; i++ {
		item := &layout.items[i]
		localRect := item.rect.Sub(layout.bounds.Min)
		placements[i] = spellTimerCardPlacement{
			Row:  item.row,
			Rect: item.rect,
		}
		drawSpellTimerEquipmentPill(buf, w, h, localRect, radius, team, false, accentRight, panel.s)

		localTextRect := item.textRect.Sub(layout.bounds.Min)
		drawSpellTimerEquipPersonalText(buf, w, h, localRect, localTextRect, isLeft, item, rasterizer)
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.bounds,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards:  placements,
	}
}

func renderSpellTimerEquipmentTotalStateless(
	isLeft bool,
	panel spellTimerPanel,
	clientW, clientH int,
	team spellTimerEquipmentTeam,
	total spellTimerEquipmentValue,
	rasterizer spellTimerTextRasterizer,
) *spellTimerOverlayFrame {
	layout := computeSpellTimerEquipmentTotalLayout(panel, isLeft, clientW, clientH, total, rasterizer)
	if !layout.valid || layout.rect.Empty() {
		return nil
	}
	w, h := layout.rect.Dx(), layout.rect.Dy()
	buf := make([]byte, w*h*4)
	radius := spellTimerEquipTotalRadiusU * panel.s
	localRect := image.Rect(0, 0, w, h)
	drawSpellTimerEquipmentPill(buf, w, h, localRect, radius, team, true, false, panel.s)

	localCoin := layout.coinRect.Sub(layout.rect.Min)
	drawSpellTimerEquipGoldCoin(buf, w, h, localCoin)

	if rasterizer != nil && layout.text != "" {
		style := spellTimerTextStyle{
			SizePx:    layout.fontPx,
			Bold:      true,
			Monospace: true,
		}
		if alpha, tw, th := rasterizer.Rasterize(layout.text, style); tw > 0 && th > 0 {
			localTextRect := layout.textRect.Sub(layout.rect.Min)
			tx := localTextRect.Min.X + (localTextRect.Dx()-tw)/2
			if tx < localTextRect.Min.X {
				tx = localTextRect.Min.X
			}
			ty := localRect.Min.Y + (localRect.Dy()-th)/2
			blendSpellTimerAlphaMask(buf, w, h, tx, ty, tw, th, alpha, spellTimerEquipTotalTextColor(team), localTextRect)
		}
	}

	return &spellTimerOverlayFrame{
		Rect:   layout.rect,
		Width:  w,
		Height: h,
		BGRA:   buf,
		Cards: []spellTimerCardPlacement{
			{
				Row:  spellTimerEquipmentTotalRow,
				Rect: layout.rect,
			},
		},
	}
}

func spellTimerEquipAccentMetrics(s float64) (accentW, insetX, insetY int) {
	accentW = int(math.Round(spellTimerEquipAccentWidthU * s))
	if accentW < 2 {
		accentW = 2
	}
	insetX = int(math.Round(spellTimerEquipAccentInsetXU * s))
	if insetX < 2 {
		insetX = 2
	}
	insetY = int(math.Round(spellTimerEquipAccentInsetYU * s))
	if insetY < 2 {
		insetY = 2
	}
	return accentW, insetX, insetY
}

func (r *spellTimerEquipmentRenderer) getPillTemplateLocked(
	w, h int,
	radius float64,
	team spellTimerEquipmentTeam,
	isTotal bool,
	accentRight bool,
	s float64,
) []byte {
	if isTotal {
		// 顶部总额底板对称，统一归一化 accentRight 提高模板复用率。
		accentRight = false
	}
	accentW, insetX, insetY := spellTimerEquipAccentMetrics(s)
	key := spellTimerEquipPillCacheKey{
		w:           w,
		h:           h,
		radiusBits:  math.Float64bits(radius),
		team:        team,
		isTotal:     isTotal,
		accentRight: accentRight,
		accentW:     accentW,
		insetX:      insetX,
		insetY:      insetY,
	}
	if r.pillCache != nil {
		if tmpl, ok := r.pillCache[key]; ok {
			return tmpl
		}
	}
	tmpl := make([]byte, w*h*4)
	drawSpellTimerEquipmentPill(tmpl, w, h, image.Rect(0, 0, w, h), radius, team, isTotal, accentRight, s)
	tmplBytes := len(tmpl)
	// 单块模板若本身已超过总字节预算，直接返回不入缓存，确保总缓存字节永不越限。
	if tmplBytes > spellTimerEquipMaxPillCacheBytes {
		return tmpl
	}
	if r.pillCache == nil {
		r.pillCache = make(map[spellTimerEquipPillCacheKey][]byte, 8)
	}
	// 同时受条目数上限与总字节数上限约束，按 FIFO 淘汰旧模板并同步回收字节计数。
	for len(r.pillOrder) > 0 &&
		(len(r.pillCache) >= spellTimerEquipMaxPillCache || r.pillCacheBytes+tmplBytes > spellTimerEquipMaxPillCacheBytes) {
		evictKey := r.pillOrder[0]
		copy(r.pillOrder, r.pillOrder[1:])
		r.pillOrder = r.pillOrder[:len(r.pillOrder)-1]
		if old, ok := r.pillCache[evictKey]; ok {
			r.pillCacheBytes -= len(old)
			delete(r.pillCache, evictKey)
		}
	}
	if r.pillCacheBytes < 0 {
		r.pillCacheBytes = 0
	}
	r.pillCache[key] = tmpl
	r.pillOrder = append(r.pillOrder, key)
	r.pillCacheBytes += tmplBytes
	return tmpl
}

func buildSpellTimerEquipPersonalContentSig(
	layout *spellTimerEquipPersonalLayout,
	team spellTimerEquipmentTeam,
	isLeft bool,
	hasRasterizer bool,
	scaleBits uint64,
) spellTimerEquipPersonalContentSig {
	sig := spellTimerEquipPersonalContentSig{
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
		sig.items[i] = spellTimerEquipPersonalItemSig{
			row:       item.row,
			gold:      item.gold,
			hasDiff:   item.hasDiff,
			diff:      item.diff,
			diffGap:   item.diffGap,
			localRect: item.rect.Sub(layout.bounds.Min),
			fontPx:    item.fontPx,
		}
	}
	return sig
}

func buildSpellTimerEquipTotalContentSig(
	layout *spellTimerEquipTotalLayout,
	team spellTimerEquipmentTeam,
	isLeft bool,
	hasRasterizer bool,
	scaleBits uint64,
) spellTimerEquipTotalContentSig {
	return spellTimerEquipTotalContentSig{
		w:             layout.rect.Dx(),
		h:             layout.rect.Dy(),
		team:          team,
		isLeft:        isLeft,
		hasRasterizer: hasRasterizer,
		scaleBits:     scaleBits,
		gold:          layout.gold,
		fontPx:        layout.fontPx,
		coinLocalRect: layout.coinRect.Sub(layout.rect.Min),
		textLocalRect: layout.textRect.Sub(layout.rect.Min),
	}
}

func spellTimerEquipEdgeMarginPx(s float64) int {
	m := int(math.Round(spellTimerEquipEdgeMarginU * s))
	if m < 2 {
		m = 2
	}
	return m
}

func spellTimerEquipMeasureText(rasterizer spellTimerTextRasterizer, text string, fontPx int) (int, int) {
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

// spellTimerEquipPersonalOuterEdgeX 返回单侧个人胶囊的水平外端锚点坐标：
// 左侧为胶囊左边界 cx-327u，右侧为胶囊右边界 cx+710u。
func spellTimerEquipPersonalOuterEdgeX(panel spellTimerPanel, isLeft bool) float64 {
	if isLeft {
		return panel.cx + spellTimerEquipPersonalLeftEdgeXU*panel.s
	}
	return panel.cx + spellTimerEquipPersonalRightEdgeXU*panel.s
}

func spellTimerEquipPersonalRowCenterY(panel spellTimerPanel, row int) float64 {
	return panel.line + (spellTimerEquipPersonalBaseYU+spellTimerRowPitch*float64(row))*panel.s
}

func spellTimerEquipPersonalRowMetrics(s float64) (rowH, baseFontPx, padOuter, padInner, diffGap, minW, maxW int) {
	baseFontPx = int(math.Round(spellTimerEquipRowFontU * s))
	if baseFontPx < spellTimerEquipRowMinFontPx {
		baseFontPx = spellTimerEquipRowMinFontPx
	}
	rowH = int(math.Round(spellTimerEquipRowHeightU * s))
	if rowH < baseFontPx+4 {
		rowH = baseFontPx + 4
	}
	padOuter = int(math.Round(spellTimerEquipRowPadOuterU * s))
	if padOuter < 7 {
		padOuter = 7
	}
	padInner = int(math.Round(spellTimerEquipRowPadInnerU * s))
	if padInner < 4 {
		padInner = 4
	}
	diffGap = int(math.Round(spellTimerEquipDiffGapU * s))
	if diffGap < 2 {
		diffGap = 2
	}
	minW = int(math.Round(spellTimerEquipRowMinWidthU * s))
	if minW < padOuter+padInner+14 {
		minW = padOuter + padInner + 14
	}
	maxW = int(math.Floor(spellTimerEquipRowMaxWidthU * s))
	if maxW < minW {
		maxW = minW
	}
	return rowH, baseFontPx, padOuter, padInner, diffGap, minW, maxW
}

// computeSpellTimerEquipmentPersonalLayout 计算单侧纯个人装备价值窄列的内嵌布局。
// 胶囊靠七格装备栏外端对齐（左胶囊左边界 cx-327u，右胶囊右边界 cx+710u，y = line + (26.4 + 100.8*row)*s），
// 展示金额与同行差值（正绿/负红/零中性），小宽/缩放时自适应缩字，必要时先回退为仅保留金额而不截断负号或越界。
func computeSpellTimerEquipmentPersonalLayout(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	rows [5]spellTimerEquipmentValue,
	diffs [5]spellTimerEquipRowDiff,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipPersonalLayout {
	var out spellTimerEquipPersonalLayout
	if panel.s <= 0 || clientW <= 0 || clientH <= 0 {
		return out
	}

	s := panel.s
	edgeMargin := spellTimerEquipEdgeMarginPx(s)
	rowH, baseFontPx, padOuter, padInner, baseDiffGap, minW, maxW := spellTimerEquipPersonalRowMetrics(s)

	outerX := int(math.Round(spellTimerEquipPersonalOuterEdgeX(panel, isLeft)))
	var availMaxW int
	if isLeft {
		if outerX < edgeMargin {
			out.hasHidden = true
			return out
		}
		availMaxW = (clientW - edgeMargin) - outerX
	} else {
		if outerX > clientW-edgeMargin {
			out.hasHidden = true
			return out
		}
		availMaxW = outerX - edgeMargin
	}
	if availMaxW <= 0 {
		out.hasHidden = true
		return out
	}

	effectiveMaxW := maxW
	narrowedByEdge := false
	if availMaxW < effectiveMaxW {
		effectiveMaxW = availMaxW
		narrowedByEdge = true
	}
	effectiveMinW := minW
	if effectiveMinW > effectiveMaxW {
		out.hasHidden = true
		effectiveMinW = effectiveMaxW
	}

	type pendingItem struct {
		row      int
		gold     int
		hasDiff  bool
		diff     int
		goldText string
		diffText string
		y0       int
		fontPx   int
		goldW    int
		goldH    int
		diffW    int
		diffH    int
		diffGap  int
		textW    int
		textH    int
	}
	var pending [5]pendingItem
	pendingCount := 0
	neededW := effectiveMinW

	for row := 0; row < 5; row++ {
		val := rows[row]
		if !val.Valid || val.Gold < 0 {
			continue
		}
		goldText := formatSpellTimerEquipmentGold(val.Gold)
		rowDiff := diffs[row]
		showDiff := rowDiff.valid
		diffText := ""
		if showDiff {
			diffText = formatSpellTimerEquipmentDiff(rowDiff.diff)
		}

		fontPx := baseFontPx
		rowDiffGap := baseDiffGap
		gw, gh := spellTimerEquipMeasureText(rasterizer, goldText, fontPx)
		dw, dh := 0, 0
		if showDiff {
			dw, dh = spellTimerEquipMeasureText(rasterizer, diffText, fontPx)
			// 金额+差值超宽时先自适应缩字，绝不截断负号或溢出装备栏宽度。
			for gw+rowDiffGap+dw+padOuter+padInner > effectiveMaxW && fontPx > spellTimerEquipRowMinFontPx {
				fontPx--
				gw, gh = spellTimerEquipMeasureText(rasterizer, goldText, fontPx)
				dw, dh = spellTimerEquipMeasureText(rasterizer, diffText, fontPx)
			}
			if gw+rowDiffGap+dw+padOuter+padInner > effectiveMaxW && rowDiffGap > 2 {
				rowDiffGap = 2
			}
			// 缩至最小字号仍放不下金额+差值时，优先保留金额而省略差值，避免截断负号或遮挡越界。
			if gw+rowDiffGap+dw+padOuter+padInner > effectiveMaxW {
				showDiff = false
				diffText = ""
				dw, dh = 0, 0
				rowDiffGap = 0
				fontPx = baseFontPx
				gw, gh = spellTimerEquipMeasureText(rasterizer, goldText, fontPx)
			}
		} else {
			rowDiffGap = 0
		}

		if !showDiff {
			for gw+padOuter+padInner > effectiveMaxW && fontPx > spellTimerEquipRowMinFontPx {
				fontPx--
				gw, gh = spellTimerEquipMeasureText(rasterizer, goldText, fontPx)
			}
		}

		// 若因贴近屏幕另一侧导致缩字或省略差值，标记 hasHidden 以便拖回安全区时完整恢复。
		if narrowedByEdge && (fontPx < baseFontPx || (rowDiff.valid && !showDiff)) {
			out.hasHidden = true
		}

		contentW := gw
		contentH := gh
		if showDiff {
			contentW += rowDiffGap + dw
			if dh > contentH {
				contentH = dh
			}
		}
		itemW := contentW + padOuter + padInner
		if itemW > effectiveMaxW {
			out.hasHidden = true
			continue
		}
		centerY := spellTimerEquipPersonalRowCenterY(panel, row)
		y0 := int(math.Round(centerY - float64(rowH)/2))
		if y0 < edgeMargin || y0+rowH > clientH-edgeMargin {
			out.hasHidden = true
			continue
		}
		if itemW > neededW {
			neededW = itemW
		}
		pending[pendingCount] = pendingItem{
			row:      row,
			gold:     val.Gold,
			hasDiff:  showDiff,
			diff:     rowDiff.diff,
			goldText: goldText,
			diffText: diffText,
			y0:       y0,
			fontPx:   fontPx,
			goldW:    gw,
			goldH:    gh,
			diffW:    dw,
			diffH:    dh,
			diffGap:  rowDiffGap,
			textW:    contentW,
			textH:    contentH,
		}
		pendingCount++
	}

	if pendingCount == 0 {
		return out
	}

	colW := neededW
	var x0, x1 int
	if isLeft {
		x0 = outerX
		x1 = x0 + colW
	} else {
		x1 = outerX
		x0 = x1 - colW
	}
	if x0 < edgeMargin || x1 > clientW-edgeMargin {
		out.hasHidden = true
		return out
	}

	padLeft, padRight := padOuter, padInner
	if !isLeft {
		padLeft, padRight = padInner, padOuter
	}

	var bounds image.Rectangle
	for i := 0; i < pendingCount; i++ {
		p := pending[i]
		rect := image.Rect(x0, p.y0, x1, p.y0+rowH)
		textRect := image.Rect(x0+padLeft, p.y0, x1-padRight, p.y0+rowH)
		out.items[i] = spellTimerEquipPersonalItem{
			row:      p.row,
			gold:     p.gold,
			hasDiff:  p.hasDiff,
			diff:     p.diff,
			goldText: p.goldText,
			diffText: p.diffText,
			rect:     rect,
			textRect: textRect,
			fontPx:   p.fontPx,
			goldW:    p.goldW,
			goldH:    p.goldH,
			diffW:    p.diffW,
			diffH:    p.diffH,
			diffGap:  p.diffGap,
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

// shiftSpellTimerEquipPersonalBounds 在个人列内容与缩放未变、仅面板平移时校验快速复用条件。
func shiftSpellTimerEquipPersonalBounds(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	sig *spellTimerEquipPersonalContentSig,
) (image.Rectangle, bool) {
	if panel.s <= 0 || sig.count <= 0 || sig.w <= 0 || sig.h <= 0 {
		return image.Rectangle{}, false
	}
	edgeMargin := spellTimerEquipEdgeMarginPx(panel.s)
	outerX := int(math.Round(spellTimerEquipPersonalOuterEdgeX(panel, isLeft)))
	var x0, x1 int
	if isLeft {
		x0 = outerX
		x1 = x0 + sig.w
	} else {
		x1 = outerX
		x0 = x1 - sig.w
	}
	if x0 < edgeMargin || x1 > clientW-edgeMargin {
		return image.Rectangle{}, false
	}

	first := sig.items[0]
	firstY0 := int(math.Round(spellTimerEquipPersonalRowCenterY(panel, first.row) - float64(first.localRect.Dy())/2))
	minY := firstY0 - first.localRect.Min.Y
	maxY := minY + sig.h
	if minY < edgeMargin || maxY > clientH-edgeMargin {
		return image.Rectangle{}, false
	}
	for i := 0; i < sig.count; i++ {
		it := sig.items[i]
		expectedY0 := int(math.Round(spellTimerEquipPersonalRowCenterY(panel, it.row) - float64(it.localRect.Dy())/2))
		if expectedY0 != minY+it.localRect.Min.Y {
			return image.Rectangle{}, false
		}
	}
	return image.Rect(x0, minY, x1, maxY), true
}

func spellTimerEquipTotalCenterX(panel spellTimerPanel, isLeft bool) float64 {
	if isLeft {
		return panel.cx - spellTimerEquipTotalCenterOffsetXU*panel.s
	}
	return panel.cx + spellTimerEquipTotalCenterOffsetXU*panel.s
}

func spellTimerEquipTotalCenterY(panel spellTimerPanel) float64 {
	return panel.line + spellTimerEquipTotalCenterOffsetYU*panel.s
}

// computeSpellTimerEquipmentTotalLayout 计算顶部单侧队伍总额独立紧凑帧布局。
// 位于统计行两端空位（cx ± 678u, line - 41.6u），宽度严格 ≤ 140u 以避开 x=490/1500 资源区，
// 居中排布小金色钱币符号与队色数字，长金额自适应缩字不截断；极端超长或越界时隐藏。
func computeSpellTimerEquipmentTotalLayout(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	total spellTimerEquipmentValue,
	rasterizer spellTimerTextRasterizer,
) spellTimerEquipTotalLayout {
	var out spellTimerEquipTotalLayout
	if panel.s <= 0 || clientW <= 0 || clientH <= 0 || !total.Valid || total.Gold < 0 {
		return out
	}

	s := panel.s
	edgeMargin := spellTimerEquipEdgeMarginPx(s)
	maxW := int(math.Floor(spellTimerEquipTotalMaxWidthU * s))
	if maxW <= 0 {
		out.hasHidden = true
		return out
	}

	baseFontPx := int(math.Round(spellTimerEquipTotalFontU * s))
	if baseFontPx < spellTimerEquipTotalMinFontPx {
		baseFontPx = spellTimerEquipTotalMinFontPx
	}
	totalH := int(math.Round(spellTimerEquipTotalHeightU * s))
	if totalH < baseFontPx+6 {
		totalH = baseFontPx + 6
	}
	padX := int(math.Round(spellTimerEquipTotalPadXU * s))
	if padX < 4 {
		padX = 4
	}
	coinD := int(math.Round(spellTimerEquipCoinSizeU * s))
	if coinD < 7 {
		coinD = 7
	}
	coinGap := int(math.Round(spellTimerEquipCoinGapU * s))
	if coinGap < 3 {
		coinGap = 3
	}
	minW := int(math.Round(spellTimerEquipTotalMinWidthU * s))
	if minW > maxW {
		minW = maxW
	}

	text := formatSpellTimerEquipmentGold(total.Gold)
	fontPx := baseFontPx
	tw, th := spellTimerEquipMeasureText(rasterizer, text, fontPx)
	// 长金额在不超出 140u 上限的前提下逐步缩小字号与留白，保证完整显示不截断。
	for padX*2+coinD+coinGap+tw > maxW && fontPx > spellTimerEquipTotalMinFontPx {
		fontPx--
		tw, th = spellTimerEquipMeasureText(rasterizer, text, fontPx)
	}
	if padX*2+coinD+coinGap+tw > maxW && padX > 4 {
		padX = 4
	}
	if padX*2+coinD+coinGap+tw > maxW && coinGap > 2 {
		coinGap = 2
	}
	contentW := coinD + coinGap + tw
	neededW := contentW + padX*2
	if neededW > maxW {
		out.hasHidden = true
		return out
	}
	w := neededW
	if w < minW {
		w = minW
	}

	centerX := spellTimerEquipTotalCenterX(panel, isLeft)
	centerY := spellTimerEquipTotalCenterY(panel)
	x0 := int(math.Round(centerX - float64(w)/2))
	x1 := x0 + w
	y0 := int(math.Round(centerY - float64(totalH)/2))
	y1 := y0 + totalH

	// 垂直方向严守不越屏且不压到第 0 行个人胶囊。
	rowH, _, _, _, _, _, _ := spellTimerEquipPersonalRowMetrics(s)
	row0TopY := int(math.Round(spellTimerEquipPersonalRowCenterY(panel, 0) - float64(rowH)/2))
	if x0 < edgeMargin || x1 > clientW-edgeMargin || y0 < edgeMargin || y1 > clientH-edgeMargin || y1+2 > row0TopY {
		out.hasHidden = true
		return out
	}

	startX := x0 + (w-contentW)/2
	coinY0 := y0 + (totalH-coinD)/2
	coinRect := image.Rect(startX, coinY0, startX+coinD, coinY0+coinD)
	textX0 := coinRect.Max.X + coinGap
	textRect := image.Rect(textX0, y0, textX0+tw, y1)

	out.valid = true
	out.gold = total.Gold
	out.text = text
	out.rect = image.Rect(x0, y0, x1, y1)
	out.coinRect = coinRect
	out.textRect = textRect
	out.fontPx = fontPx
	out.textW = tw
	out.textH = th
	return out
}

// shiftSpellTimerEquipTotalBounds 在顶部总额内容与缩放未变、仅面板平移时校验快速复用条件。
func shiftSpellTimerEquipTotalBounds(
	panel spellTimerPanel,
	isLeft bool,
	clientW, clientH int,
	sig *spellTimerEquipTotalContentSig,
) (image.Rectangle, bool) {
	if panel.s <= 0 || sig.w <= 0 || sig.h <= 0 {
		return image.Rectangle{}, false
	}
	edgeMargin := spellTimerEquipEdgeMarginPx(panel.s)
	x0 := int(math.Round(spellTimerEquipTotalCenterX(panel, isLeft) - float64(sig.w)/2))
	x1 := x0 + sig.w
	y0 := int(math.Round(spellTimerEquipTotalCenterY(panel) - float64(sig.h)/2))
	y1 := y0 + sig.h

	rowH, _, _, _, _, _, _ := spellTimerEquipPersonalRowMetrics(panel.s)
	row0TopY := int(math.Round(spellTimerEquipPersonalRowCenterY(panel, 0) - float64(rowH)/2))
	if x0 < edgeMargin || x1 > clientW-edgeMargin || y0 < edgeMargin || y1 > clientH-edgeMargin || y1+2 > row0TopY {
		return image.Rectangle{}, false
	}
	return image.Rect(x0, y0, x1, y1), true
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

// formatSpellTimerEquipmentDiff 将同行装备经济差格式化为半角括号字符串（正 (+560)、负 (-560)、零 (0)）。
// 使用栈上固定缓冲避免中间字符串分配。
func formatSpellTimerEquipmentDiff(diff int) string {
	if diff == 0 {
		return "(0)"
	}
	var mag uint64
	sign := byte('+')
	if diff < 0 {
		sign = '-'
		mag = uint64(-int64(diff))
	} else {
		mag = uint64(diff)
	}
	var buf [32]byte
	dst := len(buf)
	dst--
	buf[dst] = ')'
	digits := 0
	for n := mag; n > 0; n /= 10 {
		if digits == 3 {
			dst--
			buf[dst] = ','
			digits = 0
		}
		dst--
		buf[dst] = byte('0' + n%10)
		digits++
	}
	dst--
	buf[dst] = sign
	dst--
	buf[dst] = '('
	return string(buf[dst:])
}

func spellTimerEquipDiffColor(diff int) color.RGBA {
	if diff > 0 {
		return spellTimerEquipColorDiffPos
	}
	if diff < 0 {
		return spellTimerEquipColorDiffNeg
	}
	return spellTimerEquipColorDiffZero
}

func spellTimerEquipAccentColor(team spellTimerEquipmentTeam) color.RGBA {
	switch team {
	case spellTimerEquipmentTeamBlue:
		return spellTimerEquipColorBlue
	case spellTimerEquipmentTeamRed:
		return spellTimerEquipColorRed
	default:
		return spellTimerEquipBorder
	}
}

func spellTimerEquipTotalTextColor(team spellTimerEquipmentTeam) color.RGBA {
	switch team {
	case spellTimerEquipmentTeamBlue:
		return spellTimerEquipColorBlueText
	case spellTimerEquipmentTeamRed:
		return spellTimerEquipColorRedText
	default:
		return spellTimerColorMaybe
	}
}

// drawSpellTimerEquipRoundedBase 绘制内嵌轻薄深色圆角渐变底板与 1px 细描边（预乘 BGRA）。
func drawSpellTimerEquipRoundedBase(
	buf []byte,
	bufW, bufH int,
	rect image.Rectangle,
	radius float64,
	topCol, botCol, borderCol color.RGBA,
) {
	if rect.Empty() {
		return
	}
	w, h := float64(rect.Dx()), float64(rect.Dy())
	maxR := math.Min(w, h) / 2
	if radius > maxR {
		radius = maxR
	}
	if radius < 0 {
		radius = 0
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y < 0 || y >= bufH {
			continue
		}
		t := 0.0
		if h > 1 {
			t = float64(y-rect.Min.Y) / (h - 1)
		}
		bgR := lerpU8(topCol.R, botCol.R, t)
		bgG := lerpU8(topCol.G, botCol.G, t)
		bgB := lerpU8(topCol.B, botCol.B, t)
		bgA := lerpU8(topCol.A, botCol.A, t)
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < 0 || x >= bufW {
				continue
			}
			dist := signedDistRoundedRect(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, w, h, radius)
			cov := spellTimerClamp01(0.5 - dist)
			if cov <= 0 {
				continue
			}
			off := (y*bufW + x) * 4
			a := uint8(math.Round(float64(bgA) * cov))
			blendPremulBGRA(buf, off, bgR, bgG, bgB, a)
			if dist > -1.2 && dist < 0.5 {
				bCov := cov * spellTimerClamp01(dist+1.2)
				ba := uint8(math.Round(float64(borderCol.A) * bCov))
				blendPremulBGRA(buf, off, borderCol.R, borderCol.G, borderCol.B, ba)
			}
		}
	}
}

// drawSpellTimerEquipmentPill 绘制内嵌装备价值胶囊底板（轻薄深底 + 细描边 + 镜像队色点缀）。
func drawSpellTimerEquipmentPill(
	buf []byte,
	bufW, bufH int,
	rect image.Rectangle,
	radius float64,
	team spellTimerEquipmentTeam,
	isTotal bool,
	accentRight bool,
	s float64,
) {
	if rect.Empty() {
		return
	}
	if isTotal {
		drawSpellTimerEquipRoundedBase(buf, bufW, bufH, rect, radius, spellTimerEquipTotalBgTop, spellTimerEquipTotalBgBot, spellTimerEquipTotalBorder)
		// 顶部总额在底边叠加极细队色微辉，强化蓝红阵营辨识但不喧宾夺主。
		if team != spellTimerEquipmentTeamUnknown {
			accentCol := spellTimerEquipAccentColor(team)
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
					a := uint8(math.Round(86.0 * cov))
					blendPremulBGRA(buf, (y*bufW+x)*4, accentCol.R, accentCol.G, accentCol.B, a)
				}
			}
		}
		return
	}

	// 个人行胶囊：轻薄深底 + 外端镜像细队色竖条（左列靠左、右列靠右）。
	drawSpellTimerEquipRoundedBase(buf, bufW, bufH, rect, radius, spellTimerEquipBgTop, spellTimerEquipBgBottom, spellTimerEquipBorder)

	accentCol := spellTimerEquipAccentColor(team)
	accentW, insetX, insetY := spellTimerEquipAccentMetrics(s)
	if rect.Dy() <= insetY*2+2 {
		insetY = 2
	}
	var ax0, ax1 int
	if accentRight {
		ax1 = rect.Max.X - insetX
		ax0 = ax1 - accentW
	} else {
		ax0 = rect.Min.X + insetX
		ax1 = ax0 + accentW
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

// drawSpellTimerEquipGoldCoin 在指定局部矩形内抗锯齿绘制小金色钱币符号（预乘 BGRA）。
func drawSpellTimerEquipGoldCoin(buf []byte, bufW, bufH int, rect image.Rectangle) {
	if rect.Empty() {
		return
	}
	cx := float64(rect.Min.X) + float64(rect.Dx())/2.0
	cy := float64(rect.Min.Y) + float64(rect.Dy())/2.0
	rad := math.Min(float64(rect.Dx()), float64(rect.Dy())) / 2.0
	if rad <= 0 {
		return
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y < 0 || y >= bufH {
			continue
		}
		dy := float64(y) + 0.5 - cy
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < 0 || x >= bufW {
				continue
			}
			dx := float64(x) + 0.5 - cx
			dist := math.Hypot(dx, dy)
			cov := spellTimerClamp01(rad - dist + 0.5)
			if cov <= 0 {
				continue
			}
			var col color.RGBA
			if dist >= rad*0.70 {
				col = spellTimerEquipCoinRim
			} else if math.Abs(dx) <= rad*0.18 && math.Abs(dy) <= rad*0.38 {
				col = spellTimerEquipCoinGlint
			} else {
				// 左上到右下的柔和暖金高光过渡
				t := spellTimerClamp01((dx+dy)/(2.0*rad) + 0.5)
				col = color.RGBA{
					R: lerpU8(spellTimerEquipCoinHighlight.R, spellTimerEquipCoinFace.R, t),
					G: lerpU8(spellTimerEquipCoinHighlight.G, spellTimerEquipCoinFace.G, t),
					B: lerpU8(spellTimerEquipCoinHighlight.B, spellTimerEquipCoinFace.B, t),
					A: 255,
				}
			}
			a := uint8(math.Round(float64(col.A) * cov))
			blendPremulBGRA(buf, (y*bufW+x)*4, col.R, col.G, col.B, a)
		}
	}
}
