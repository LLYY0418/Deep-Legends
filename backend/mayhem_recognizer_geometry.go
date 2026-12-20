package main

import (
	"image"
	"math"
)

// R325 W3 T10：海克斯选卡面板跨分辨率几何换算（参数表驱动）与零拷贝像素视图。
// 实测依据：docs/history/reports/R325-hex-mayhem-proposal/video-analysis.md §3
// （UI 严格按窗口高度 H 导出的 16:9 参考宽 W_ref = H*16/9 等比缩放并绕画面中线水平居中）。

// MayhemPixelFormat 表示像素缓冲的字节通道排列。
type MayhemPixelFormat uint8

const (
	// MayhemPixelRGBA 对应标准 Go image.RGBA / image.NRGBA 布局（R,G,B,A）。
	MayhemPixelRGBA MayhemPixelFormat = iota
	// MayhemPixelBGRA 对应 Windows GDI BitBlt 32bpp top-down DIBSection 原始布局（B,G,R,A）。
	MayhemPixelBGRA
)

// MayhemPixelView 为零拷贝像素视图，直接指向全屏或局部裁剪 ROI 的字节缓冲。
// Bounds 位于游戏客户区局部物理坐标系（左上角为 0,0），使 BitBlt 局部截屏与离线裁剪夹具共用同一套坐标算法。
type MayhemPixelView struct {
	Pix    []byte
	Stride int
	Format MayhemPixelFormat
	Bounds image.Rectangle
}

// NewMayhemPixelViewFromImage 将标准 Go image.Image 包装为 MayhemPixelView，origin 为该图在游戏客户区内的左上角偏移。
func NewMayhemPixelViewFromImage(img image.Image, origin image.Point) MayhemPixelView {
	if img == nil {
		return MayhemPixelView{}
	}
	b := img.Bounds()
	rect := image.Rect(origin.X, origin.Y, origin.X+b.Dx(), origin.Y+b.Dy())
	switch src := img.(type) {
	case *image.NRGBA:
		if b.Min == (image.Point{}) {
			return MayhemPixelView{Pix: src.Pix, Stride: src.Stride, Format: MayhemPixelRGBA, Bounds: rect}
		}
		off := src.PixOffset(b.Min.X, b.Min.Y)
		return MayhemPixelView{Pix: src.Pix[off:], Stride: src.Stride, Format: MayhemPixelRGBA, Bounds: rect}
	case *image.RGBA:
		if b.Min == (image.Point{}) {
			return MayhemPixelView{Pix: src.Pix, Stride: src.Stride, Format: MayhemPixelRGBA, Bounds: rect}
		}
		off := src.PixOffset(b.Min.X, b.Min.Y)
		return MayhemPixelView{Pix: src.Pix[off:], Stride: src.Stride, Format: MayhemPixelRGBA, Bounds: rect}
	default:
		dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				dst.Set(x-b.Min.X, y-b.Min.Y, img.At(x, y))
			}
		}
		return MayhemPixelView{Pix: dst.Pix, Stride: dst.Stride, Format: MayhemPixelRGBA, Bounds: rect}
	}
}

// Empty 返回像素视图是否为空或缓冲不足。
func (v MayhemPixelView) Empty() bool {
	return len(v.Pix) == 0 || v.Stride <= 0 || v.Bounds.Empty()
}

// PixelRGB 读取客户区局部物理坐标 (x, y) 处的 RGB 值。
func (v MayhemPixelView) PixelRGB(x, y int) (r, g, b uint8, ok bool) {
	if x < v.Bounds.Min.X || x >= v.Bounds.Max.X || y < v.Bounds.Min.Y || y >= v.Bounds.Max.Y {
		return 0, 0, 0, false
	}
	off := (y-v.Bounds.Min.Y)*v.Stride + (x-v.Bounds.Min.X)*4
	if off < 0 || off+2 >= len(v.Pix) {
		return 0, 0, 0, false
	}
	if v.Format == MayhemPixelBGRA {
		return v.Pix[off+2], v.Pix[off+1], v.Pix[off], true
	}
	return v.Pix[off], v.Pix[off+1], v.Pix[off+2], true
}

// pixelLumaInline 快速读取已校验坐标在缓冲内的亮度值（BT.601）。
func (v MayhemPixelView) pixelLumaInline(x, y int) float64 {
	off := (y-v.Bounds.Min.Y)*v.Stride + (x-v.Bounds.Min.X)*4
	if v.Format == MayhemPixelBGRA {
		return 0.299*float64(v.Pix[off+2]) + 0.587*float64(v.Pix[off+1]) + 0.114*float64(v.Pix[off])
	}
	return 0.299*float64(v.Pix[off]) + 0.587*float64(v.Pix[off+1]) + 0.114*float64(v.Pix[off+2])
}

// MayhemGeometryProfile 描述某一宽高比档位的卡片组几何参数（全部相对 W_ref=H*16/9 或 H）。
type MayhemGeometryProfile struct {
	Name               string
	MinAspect          float64
	MaxAspect          float64
	CardWidthRef       float64 // 三选一单卡宽 / W_ref
	CardGapRef         float64 // 三选一卡间距 / W_ref
	FourCardWidthRef   float64 // 四选一单卡宽 / W_ref（推算值，待 T15 真机四选一素材校准）
	FourCardGapRef     float64 // 四选一卡间距 / W_ref（推算值，待 T15 真机四选一素材校准）
	CardTopH           float64 // 实体外框顶边 / H
	CardHeightH        float64 // 实体外框高度 / H
	MaxGroupWidthRatio float64 // 卡组总宽不超过画面宽度的上限比例
	OverlayTopH        float64 // 上方安全叠加带顶边 / H
	OverlayBottomH     float64 // 上方安全叠加带底边 / H
}

// MayhemCardSubRegions 定义单张卡片内部各功能区域的相对比例（相对单卡宽 cw 与单卡高 ch）。
type MayhemCardSubRegions struct {
	TopBorderY0      float64       // 顶框检测带起点（相对 ch）
	TopBorderY1      float64       // 顶框检测带终点（相对 ch）
	TopSegmentsX     [3][2]float64 // 顶框水平三段区间（验证水平连续性，区分 3/4 卡）
	AboveBgY0        float64       // 卡片上方外部背景参照带起点（负值，相对 ch）
	AboveBgY1        float64       // 卡片上方外部背景参照带终点（负值，相对 ch）
	DarkLeftX0       float64
	DarkLeftX1       float64
	DarkRightX0      float64
	DarkRightX1      float64
	DarkSideY0       float64
	DarkSideY1       float64
	DarkBelowIconX0  float64
	DarkBelowIconX1  float64
	DarkBelowIconY0  float64
	DarkBelowIconY1  float64
	DarkLowLeftX0    float64 // 抗上部主题光晕：图标下方左右两侧安全暗带（位于 CaptureBand 内）
	DarkLowLeftX1    float64
	DarkLowRightX0   float64
	DarkLowRightX1   float64
	DarkLowY0        float64
	DarkLowY1        float64
	IconX0           float64
	IconX1           float64
	IconY0           float64
	IconY1           float64
	TitleX0          float64
	TitleX1          float64
	TitleY0          float64
	TitleY1          float64
	SubTagX0         float64 // 标题下方小标签区（如海克斯「功能/综合」或锻造器「属性锻造器」）
	SubTagX1         float64
	SubTagY0         float64
	SubTagY1         float64
	BorderBodyTopY0  float64 // 顶框金属实体主体（避开最上 1-2px 悬停过曝线）
	BorderBodyTopY1  float64
	BorderSideInset0 float64 // 侧框采样内缩起点
	BorderSideInset1 float64 // 侧框采样内缩终点
	BorderSideY0     float64
	BorderSideY1     float64
}

// MayhemGeometryTable 汇总多宽高比参数表与单卡子区域参数表，支持外部注入以在 T15 零逻辑改动完成校准。
type MayhemGeometryTable struct {
	Profiles   []MayhemGeometryProfile
	Fallback   MayhemGeometryProfile
	SubRegions MayhemCardSubRegions
}

// DefaultMayhemGeometryTable 返回基于实机 2878x1798 测量与 16:9/21:9 缩放定律构建的默认几何参数表。
func DefaultMayhemGeometryTable() MayhemGeometryTable {
	base := MayhemGeometryProfile{
		CardWidthRef:       0.16643,
		CardGapRef:         0.02565,
		FourCardWidthRef:   0.16643, // 推算，待 T15 四选一真机素材校准
		FourCardGapRef:     0.02565, // 推算，待 T15 四选一真机素材校准
		CardTopH:           0.17909,
		CardHeightH:        0.48776,
		MaxGroupWidthRatio: 0.94,
		OverlayTopH:        0.065,
		OverlayBottomH:     0.168,
	}
	p16x10 := base
	p16x10.Name = "16:10"
	p16x10.MinAspect = 1.50
	p16x10.MaxAspect = 1.68

	p16x9 := base
	p16x9.Name = "16:9"
	p16x9.MinAspect = 1.68
	p16x9.MaxAspect = 1.95

	p21x9 := base
	p21x9.Name = "21:9"
	p21x9.MinAspect = 1.95
	p21x9.MaxAspect = 3.60

	fallback := base
	fallback.Name = "fallback"

	return MayhemGeometryTable{
		Profiles: []MayhemGeometryProfile{p16x10, p16x9, p21x9},
		Fallback: fallback,
		SubRegions: MayhemCardSubRegions{
			TopBorderY0: -0.003,
			TopBorderY1: 0.036,
			TopSegmentsX: [3][2]float64{
				{0.12, 0.32},
				{0.40, 0.60},
				{0.68, 0.88},
			},
			AboveBgY0:        -0.052,
			AboveBgY1:        -0.020,
			DarkLeftX0:       0.16,
			DarkLeftX1:       0.23,
			DarkRightX0:      0.77,
			DarkRightX1:      0.84,
			DarkSideY0:       0.16,
			DarkSideY1:       0.34,
			DarkBelowIconX0:  0.15,
			DarkBelowIconX1:  0.85,
			DarkBelowIconY0:  0.375,
			DarkBelowIconY1:  0.410,
			DarkLowLeftX0:    0.08,
			DarkLowLeftX1:    0.22,
			DarkLowRightX0:   0.78,
			DarkLowRightX1:   0.92,
			DarkLowY0:        0.490,
			DarkLowY1:        0.555,
			IconX0:           0.2556,
			IconX1:           0.7444,
			IconY0:           0.0753,
			IconY1:           0.3717,
			TitleX0:          0.0677,
			TitleX1:          0.9323,
			TitleY0:          0.4424,
			TitleY1:          0.5086,
			SubTagX0:         0.12,
			SubTagX1:         0.88,
			SubTagY0:         0.508,
			SubTagY1:         0.558,
			BorderBodyTopY0:  0.018,
			BorderBodyTopY1:  0.032,
			BorderSideInset0: 0.018,
			BorderSideInset1: 0.045,
			BorderSideY0:     0.11,
			BorderSideY1:     0.34,
		},
	}
}

// SelectProfile 根据客户区宽高比匹配对应几何参数档位。
func (t *MayhemGeometryTable) SelectProfile(w, h int) MayhemGeometryProfile {
	if h <= 0 || w <= 0 {
		return t.Fallback
	}
	aspect := float64(w) / float64(h)
	for _, p := range t.Profiles {
		if aspect >= p.MinAspect && aspect < p.MaxAspect {
			return p
		}
	}
	return t.Fallback
}

// MayhemCardLayout 描述单张卡片在游戏客户区局部物理坐标系中的各关键 ROI。
type MayhemCardLayout struct {
	Slot               int
	CardRect           image.Rectangle
	TopBorderRect      image.Rectangle
	TopSegmentRects    [3]image.Rectangle
	AboveBgRect        image.Rectangle
	DarkBandRects      [3]image.Rectangle // 左暗带、右暗带、图标下方暗带（全部在 Tooltip 之上）
	LowerDarkBandRects [2]image.Rectangle // 标题/副标签两侧下半区安全暗带（抗上部英雄形象光晕，仍在 CaptureBand 内）
	BorderSampleTop    image.Rectangle
	BorderSampleL      image.Rectangle
	BorderSampleR      image.Rectangle
	IconRect           image.Rectangle
	TitleRect          image.Rectangle
	SubTagRect         image.Rectangle // 标题下方小标签 ROI（用于区分属性锻造器标签与海克斯分类标签）
}

// MayhemPanelLayout 为某一槽数（3 或 4）下完整的选卡面板几何布局。
type MayhemPanelLayout struct {
	ProfileName       string
	CardCount         int
	GameRect          MayhemRecognizerRect
	DPIScale          float64
	GroupRect         image.Rectangle
	CaptureBand       image.Rectangle      // 供 BitBlt 仅截卡片上半区的小矩形（客户区局部坐标）
	OverlayLocalRect  image.Rectangle      // 上方安全叠加带（客户区局部物理坐标）
	OverlayScreenRect MayhemRecognizerRect // 上方安全叠加带（屏幕物理坐标）
	OverlayDIPRect    MayhemRecognizerRect // 上方安全叠加带（按 dpiScale 换算后的 DIP 坐标）
	Slots             []MayhemCardLayout
	GapTopRects       []image.Rectangle // 卡间顶边间隙（区分 3/4 卡）
	GapTitleRects     []image.Rectangle // 卡间标题高度间隙（检测中央 Tooltip 横跨侵入）
}

// ComputeMayhemLayout 按游戏客户区矩形、槽数（3 或 4）与 DPI 缩放换算完整卡片几何。
func ComputeMayhemLayout(gameRect MayhemRecognizerRect, cardCount int, dpiScale float64, table *MayhemGeometryTable) (MayhemPanelLayout, bool) {
	if gameRect.W < 320 || gameRect.H < 240 || (cardCount != 3 && cardCount != 4) {
		return MayhemPanelLayout{}, false
	}
	if dpiScale <= 0 || math.IsNaN(dpiScale) || math.IsInf(dpiScale, 0) {
		dpiScale = 1.0
	}
	var cfg MayhemGeometryTable
	if table != nil {
		cfg = *table
	} else {
		cfg = DefaultMayhemGeometryTable()
	}
	prof := cfg.SelectProfile(gameRect.W, gameRect.H)
	sub := cfg.SubRegions
	if sub.SubTagY1 <= sub.SubTagY0 || sub.SubTagX1 <= sub.SubTagX0 {
		// 兼容外部构造的自定义 MayhemGeometryTable 未显式填写 SubTag 参数的场景。
		sub.SubTagX0 = 0.12
		sub.SubTagX1 = 0.88
		sub.SubTagY0 = 0.508
		sub.SubTagY1 = 0.558
	}
	if sub.DarkLowY1 <= sub.DarkLowY0 || sub.DarkLowLeftX1 <= sub.DarkLowLeftX0 || sub.DarkLowRightX1 <= sub.DarkLowRightX0 {
		// 兼容外部构造的自定义 MayhemGeometryTable 未显式填写下半区侧暗带参数的场景。
		sub.DarkLowLeftX0 = 0.08
		sub.DarkLowLeftX1 = 0.22
		sub.DarkLowRightX0 = 0.78
		sub.DarkLowRightX1 = 0.92
		sub.DarkLowY0 = 0.490
		sub.DarkLowY1 = 0.555
	}

	wRef := float64(gameRect.H) * 16.0 / 9.0
	cardW := prof.CardWidthRef * wRef
	gap := prof.CardGapRef * wRef
	if cardCount == 4 {
		cardW = prof.FourCardWidthRef * wRef
		gap = prof.FourCardGapRef * wRef
	}
	totalW := float64(cardCount)*cardW + float64(cardCount-1)*gap
	maxW := prof.MaxGroupWidthRatio * float64(gameRect.W)
	if maxW > 0 && totalW > maxW {
		scale := maxW / totalW
		cardW *= scale
		gap *= scale
		totalW = float64(cardCount)*cardW + float64(cardCount-1)*gap
	}

	left := (float64(gameRect.W) - totalW) / 2.0
	top := prof.CardTopH * float64(gameRect.H)
	cardH := prof.CardHeightH * float64(gameRect.H)
	clientBounds := image.Rect(0, 0, gameRect.W, gameRect.H)

	layout := MayhemPanelLayout{
		ProfileName:   prof.Name,
		CardCount:     cardCount,
		GameRect:      gameRect,
		DPIScale:      dpiScale,
		Slots:         make([]MayhemCardLayout, cardCount),
		GapTopRects:   make([]image.Rectangle, 0, cardCount-1),
		GapTitleRects: make([]image.Rectangle, 0, cardCount-1),
	}

	for i := 0; i < cardCount; i++ {
		fx0 := left + float64(i)*(cardW+gap)
		fx1 := fx0 + cardW
		fy0 := top
		fy1 := top + cardH
		cRect := image.Rect(mayhemRoundInt(fx0), mayhemRoundInt(fy0), mayhemRoundInt(fx1), mayhemRoundInt(fy1)).Intersect(clientBounds)
		cw := float64(cRect.Dx())
		ch := float64(cRect.Dy())

		relRect := func(rx0, ry0, rx1, ry1 float64) image.Rectangle {
			return image.Rect(
				cRect.Min.X+mayhemRoundInt(rx0*cw),
				cRect.Min.Y+mayhemRoundInt(ry0*ch),
				cRect.Min.X+mayhemRoundInt(rx1*cw),
				cRect.Min.Y+mayhemRoundInt(ry1*ch),
			).Intersect(clientBounds)
		}

		slot := MayhemCardLayout{
			Slot:          i,
			CardRect:      cRect,
			TopBorderRect: relRect(0.10, sub.TopBorderY0, 0.90, sub.TopBorderY1),
			AboveBgRect:   relRect(0.12, sub.AboveBgY0, 0.88, sub.AboveBgY1),
			DarkBandRects: [3]image.Rectangle{
				relRect(sub.DarkLeftX0, sub.DarkSideY0, sub.DarkLeftX1, sub.DarkSideY1),
				relRect(sub.DarkRightX0, sub.DarkSideY0, sub.DarkRightX1, sub.DarkSideY1),
				relRect(sub.DarkBelowIconX0, sub.DarkBelowIconY0, sub.DarkBelowIconX1, sub.DarkBelowIconY1),
			},
			LowerDarkBandRects: [2]image.Rectangle{
				relRect(sub.DarkLowLeftX0, sub.DarkLowY0, sub.DarkLowLeftX1, sub.DarkLowY1),
				relRect(sub.DarkLowRightX0, sub.DarkLowY0, sub.DarkLowRightX1, sub.DarkLowY1),
			},
			BorderSampleTop: relRect(0.12, sub.BorderBodyTopY0, 0.88, sub.BorderBodyTopY1),
			BorderSampleL:   relRect(sub.BorderSideInset0, sub.BorderSideY0, sub.BorderSideInset1, sub.BorderSideY1),
			BorderSampleR:   relRect(1.0-sub.BorderSideInset1, sub.BorderSideY0, 1.0-sub.BorderSideInset0, sub.BorderSideY1),
			IconRect:        relRect(sub.IconX0, sub.IconY0, sub.IconX1, sub.IconY1),
			TitleRect:       relRect(sub.TitleX0, sub.TitleY0, sub.TitleX1, sub.TitleY1),
			SubTagRect:      relRect(sub.SubTagX0, sub.SubTagY0, sub.SubTagX1, sub.SubTagY1),
		}
		for sIdx, seg := range sub.TopSegmentsX {
			slot.TopSegmentRects[sIdx] = relRect(seg[0], sub.TopBorderY0, seg[1], sub.TopBorderY1)
		}
		layout.Slots[i] = slot
	}

	groupLeft := layout.Slots[0].CardRect.Min.X
	groupRight := layout.Slots[cardCount-1].CardRect.Max.X
	groupTop := layout.Slots[0].CardRect.Min.Y
	groupBottom := layout.Slots[0].CardRect.Max.Y
	layout.GroupRect = image.Rect(groupLeft, groupTop, groupRight, groupBottom).Intersect(clientBounds)

	// 供小区域截屏的最小包围带（覆盖外部参照带、顶边框、图标、安全暗带、标题条与下方小标签，严切在描述/属性区之上）。
	capTop := layout.Slots[0].AboveBgRect.Min.Y
	capBottom := layout.Slots[0].TitleRect.Max.Y
	if layout.Slots[0].SubTagRect.Max.Y > capBottom {
		capBottom = layout.Slots[0].SubTagRect.Max.Y
	}
	capPadX := mayhemMaxInt(4, mayhemRoundInt(0.01*float64(gameRect.W)))
	layout.CaptureBand = image.Rect(groupLeft-capPadX, capTop, groupRight+capPadX, capBottom).Intersect(clientBounds)

	// 卡间间隙（用于 3/4 槽正交区分及中央 Tooltip 横跨检测）。
	for i := 0; i < cardCount-1; i++ {
		gLeft := layout.Slots[i].CardRect.Max.X
		gRight := layout.Slots[i+1].CardRect.Min.X
		inset := mayhemMaxInt(2, (gRight-gLeft)/10)
		if gRight-gLeft <= inset*2+2 {
			inset = 0
		}
		gx0 := gLeft + inset
		gx1 := gRight - inset
		if gx1 > gx0 {
			layout.GapTopRects = append(layout.GapTopRects, image.Rect(
				gx0,
				layout.Slots[i].TopBorderRect.Min.Y,
				gx1,
				layout.Slots[i].TopBorderRect.Max.Y,
			).Intersect(clientBounds))
			layout.GapTitleRects = append(layout.GapTitleRects, image.Rect(
				gx0,
				layout.Slots[i].TitleRect.Min.Y,
				gx1,
				layout.Slots[i].TitleRect.Max.Y,
			).Intersect(clientBounds))
		}
	}

	// 卡片正上方安全叠加带（0.065H ~ 0.168H，列对齐卡组左右缘）。
	ovTop := mayhemRoundInt(prof.OverlayTopH * float64(gameRect.H))
	ovBottom := mayhemRoundInt(prof.OverlayBottomH * float64(gameRect.H))
	layout.OverlayLocalRect = image.Rect(groupLeft, ovTop, groupRight, ovBottom).Intersect(clientBounds)
	layout.OverlayScreenRect = MayhemRecognizerRect{
		X: gameRect.X + layout.OverlayLocalRect.Min.X,
		Y: gameRect.Y + layout.OverlayLocalRect.Min.Y,
		W: layout.OverlayLocalRect.Dx(),
		H: layout.OverlayLocalRect.Dy(),
	}
	layout.OverlayDIPRect = MayhemPhysicalToDIPRect(layout.OverlayScreenRect, dpiScale)
	return layout, true
}

// MayhemPhysicalToDIPRect 将物理像素矩形按 DPI 缩放因子换算为 DIP 逻辑矩形。
func MayhemPhysicalToDIPRect(r MayhemRecognizerRect, dpiScale float64) MayhemRecognizerRect {
	if dpiScale <= 0 || math.IsNaN(dpiScale) || math.IsInf(dpiScale, 0) {
		dpiScale = 1.0
	}
	return MayhemRecognizerRect{
		X: mayhemRoundInt(float64(r.X) / dpiScale),
		Y: mayhemRoundInt(float64(r.Y) / dpiScale),
		W: mayhemRoundInt(float64(r.W) / dpiScale),
		H: mayhemRoundInt(float64(r.H) / dpiScale),
	}
}

// MayhemDIPToPhysicalRect 将 DIP 逻辑矩形按 DPI 缩放因子换算为物理像素矩形。
func MayhemDIPToPhysicalRect(r MayhemRecognizerRect, dpiScale float64) MayhemRecognizerRect {
	if dpiScale <= 0 || math.IsNaN(dpiScale) || math.IsInf(dpiScale, 0) {
		dpiScale = 1.0
	}
	return MayhemRecognizerRect{
		X: mayhemRoundInt(float64(r.X) * dpiScale),
		Y: mayhemRoundInt(float64(r.Y) * dpiScale),
		W: mayhemRoundInt(float64(r.W) * dpiScale),
		H: mayhemRoundInt(float64(r.H) * dpiScale),
	}
}

func mayhemRoundInt(v float64) int {
	return int(math.Round(v))
}

func mayhemMaxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func mayhemMinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
