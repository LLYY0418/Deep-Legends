package main

import (
	"image"
	"math"
	"slices"
)

// R325 W3 T10：海克斯选卡面板出现/消失门禁（抗 Tooltip 遮挡）、3/4 槽正交判别、稀有度判定与黑屏检测。
// 全流程采用栈上固定缓冲统计，避免单帧产生大堆分配。

// MayhemGateConfig 集中存放门禁、稀有度与 Tooltip 检测阈值，便于 T15 收到新素材后参数化校准。
type MayhemGateConfig struct {
	MinTopSegLuma float64 // 卡片顶框三段中最低亮度下限
	MinTopBgDelta float64 // 卡片顶框与上方外部背景最小亮度差
	MaxDarkLuma   float64 // 卡内三块安全暗带中位数亮度上限
	MaxDarkStd    float64 // 卡内三块安全暗带中位数标准差上限
	MinIconRange  float64 // 卡内图标区最小亮暗动态范围（过滤选中后纯黑空框）
	MinIconStd    float64 // 卡内图标区最小亮度标准差
	MinGapDelta   float64 // 卡间顶边间隙相对顶框最小亮度跌落（区分 3/4 槽）

	BlackFrameMaxLuma float64 // 判定黑屏帧的最大亮度阈值

	// 稀有度边框 HSV 阈值（金色已基于实机录像标定；白银/棱彩为预设阈值，待 T15 真机素材校准）。
	GoldHueMin       float64
	GoldHueMax       float64
	GoldSatMin       float64
	GoldValMin       float64
	PrismaticSatMin  float64
	PrismaticHueMin  float64
	PrismaticHueMax  float64
	PrismaticSpanDeg float64 // 多色相渐变判定跨度（度）
	SilverSatMax     float64
	SilverCoolSatMax float64
	SilverValMin     float64
	HighlightValSkip float64 // 排除悬停过曝高光点：V > HighlightValSkip && S < HighlightSatSkip
	HighlightSatSkip float64

	// 中央 Tooltip 横跨侵入检测阈值。
	TooltipGapStdThreshold float64
	TooltipGapLineContrast float64
	TooltipTitleMinBright  float64
}

// DefaultMayhemGateConfig 返回默认门禁配置。
func DefaultMayhemGateConfig() MayhemGateConfig {
	return MayhemGateConfig{
		MinTopSegLuma:          115.0,
		MinTopBgDelta:          42.0,
		MaxDarkLuma:            38.0,
		MaxDarkStd:             22.0,
		MinIconRange:           38.0,
		MinIconStd:             6.0,
		MinGapDelta:            55.0,
		BlackFrameMaxLuma:      8.0,
		GoldHueMin:             16.0,
		GoldHueMax:             62.0,
		GoldSatMin:             0.11,
		GoldValMin:             0.35,
		PrismaticSatMin:        0.16,
		PrismaticHueMin:        185.0,
		PrismaticHueMax:        345.0,
		PrismaticSpanDeg:       38.0,
		SilverSatMax:           0.11,
		SilverCoolSatMax:       0.16,
		SilverValMin:           0.40,
		HighlightValSkip:       0.96,
		HighlightSatSkip:       0.08,
		TooltipGapStdThreshold: 21.0,
		TooltipGapLineContrast: 38.0,
		TooltipTitleMinBright:  0.010,
	}
}

// MayhemSlotGateMetrics 记录单槽门禁关键特征，用于诊断和单元测试断言。
type MayhemSlotGateMetrics struct {
	Passed           bool
	TopSegMin        float64
	AboveBgLuma      float64
	DarkMedLuma      float64
	DarkMedStd       float64
	LowerDarkMedLuma float64 // 不受上部光晕影响的下半区三带（图标下+左右下侧）中位数亮度
	LowerDarkMedStd  float64 // 下半区三带中位数标准差
	SideBorderMin    float64 // 左右实体金属侧边框的较低平均亮度
	IconRange        float64
	IconStd          float64
	HasContent       bool
	TooltipBlock     bool
}

// MayhemGateResult 描述单帧门禁与稀有度判定结果。
type MayhemGateResult struct {
	Present        bool
	CardCount      int // 0 / 3 / 4
	Rarity         string
	SlotHits       int
	GapDarkHits    int
	BlackFrame     bool
	Confidence     float64
	Layout         MayhemPanelLayout
	SlotMetrics    []MayhemSlotGateMetrics
	TooltipBlocked []bool
	BorderMedH     float64
	BorderMedS     float64
	BorderMedV     float64
}

// EvaluateMayhemGate 对输入像素视图执行黑屏检测、3/4 槽双带门禁、稀有度分类与 Tooltip 遮挡判定。
func EvaluateMayhemGate(
	view MayhemPixelView,
	gameRect MayhemRecognizerRect,
	dpiScale float64,
	geom *MayhemGeometryTable,
	cfg *MayhemGateConfig,
) MayhemGateResult {
	var c MayhemGateConfig
	if cfg != nil {
		c = *cfg
	} else {
		c = DefaultMayhemGateConfig()
	}
	if view.Empty() || gameRect.W < 320 || gameRect.H < 240 {
		return MayhemGateResult{Rarity: MayhemRarityUnknown}
	}

	// 黑屏检测（独占全屏或 BitBlt 黑屏时，整块采样区域亮度接近 0）。
	if isMayhemBlackFrame(view, c.BlackFrameMaxLuma) {
		return MayhemGateResult{BlackFrame: true, Rarity: MayhemRarityUnknown}
	}

	layout3, ok3 := ComputeMayhemLayout(gameRect, 3, dpiScale, geom)
	layout4, ok4 := ComputeMayhemLayout(gameRect, 4, dpiScale, geom)

	var res3, res4 MayhemGateResult
	if ok3 {
		res3 = evaluateLayoutGate(view, layout3, &c)
	}
	// 当 3 槽面板已全部命中（3/3 槽 + 全部 2/2 暗间隙）时，与 4 槽布局几何正交，跳过 4 槽扫描以省去 >50% CPU。
	if ok4 && !(res3.Present && res3.SlotHits == 3 && res3.GapDarkHits == len(layout3.GapTopRects)) {
		res4 = evaluateLayoutGate(view, layout4, &c)
	}

	// 择优：要求 3 槽至少 2 卡+1 暗间隙，4 槽至少 3 卡+2 暗间隙；若均成立按命中比例与间隙得分择优。
	cand3 := res3.Present
	cand4 := res4.Present
	var chosen MayhemGateResult
	switch {
	case cand3 && !cand4:
		chosen = res3
	case cand4 && !cand3:
		chosen = res4
	case cand3 && cand4:
		score3 := float64(res3.SlotHits)/3.0 + 0.5*float64(res3.GapDarkHits)/2.0
		score4 := float64(res4.SlotHits)/4.0 + 0.5*float64(res4.GapDarkHits)/3.0
		if score4 > score3 {
			chosen = res4
		} else {
			chosen = res3
		}
	default:
		// 均未通过门禁时，保留 3 槽诊断指标供调用方/测试参考。
		res3.Present = false
		res3.CardCount = 0
		res3.Rarity = MayhemRarityUnknown
		return res3
	}

	slotPassed := make([]bool, len(chosen.SlotMetrics))
	for i, m := range chosen.SlotMetrics {
		slotPassed[i] = m.Passed
	}
	chosen.Rarity, chosen.BorderMedH, chosen.BorderMedS, chosen.BorderMedV = ClassifyMayhemBorderRarity(view, chosen.Layout, slotPassed, &c)
	chosen.TooltipBlocked = DetectMayhemTooltipOcclusion(view, chosen.Layout, &c)
	for i := 0; i < len(chosen.SlotMetrics) && i < len(chosen.TooltipBlocked); i++ {
		chosen.SlotMetrics[i].TooltipBlock = chosen.TooltipBlocked[i]
	}
	return chosen
}

func isMayhemBlackFrame(view MayhemPixelView, maxLumaThreshold float64) bool {
	b := view.Bounds
	if b.Empty() {
		return true
	}
	stepX := mayhemMaxInt(1, b.Dx()/24)
	stepY := mayhemMaxInt(1, b.Dy()/12)
	maxL := 0.0
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			l := view.pixelLumaInline(x, y)
			if l > maxL {
				maxL = l
				if maxL > maxLumaThreshold {
					return false
				}
			}
		}
	}
	return true
}

func evaluateLayoutGate(view MayhemPixelView, layout MayhemPanelLayout, c *MayhemGateConfig) MayhemGateResult {
	n := layout.CardCount
	res := MayhemGateResult{
		CardCount:   n,
		Rarity:      MayhemRarityUnknown,
		Layout:      layout,
		SlotMetrics: make([]MayhemSlotGateMetrics, n),
	}
	var avgTop float64
	validTopCount := 0
	for i, slot := range layout.Slots {
		m := evaluateSingleSlotGate(view, slot, c)
		res.SlotMetrics[i] = m
		if m.TopSegMin > 0 {
			avgTop += m.TopSegMin
			validTopCount++
		}
		if m.Passed {
			res.SlotHits++
		}
	}
	if validTopCount > 0 {
		avgTop /= float64(validTopCount)
	}

	for _, gRect := range layout.GapTopRects {
		gm, _, ok := mayhemRectLumaStatsGrid(view, gRect, 8, 6)
		if ok && (avgTop-gm) >= c.MinGapDelta {
			res.GapDarkHits++
		}
	}

	minSlots := 2
	minGaps := 1
	if n == 4 {
		minSlots = 3
		minGaps = 2
	}
	if res.SlotHits >= minSlots && res.GapDarkHits >= minGaps {
		res.Present = true
		res.Confidence = math.Min(1.0, 0.55+0.30*(float64(res.SlotHits)/float64(n))+0.15*(float64(res.GapDarkHits)/float64(mayhemMaxInt(1, len(layout.GapTopRects)))))
	}
	return res
}

func evaluateSingleSlotGate(view MayhemPixelView, slot MayhemCardLayout, c *MayhemGateConfig) MayhemSlotGateMetrics {
	var m MayhemSlotGateMetrics

	// 1. 顶边框水平三段连续性：自适应行数抽扫（顶框实体厚 0.019H，6 档扫描足够命中最佳亮线），三段必须同时高亮。
	tb := slot.TopBorderRect.Intersect(view.Bounds)
	if !tb.Empty() {
		bestMin := -1.0
		rowStep := mayhemMaxInt(1, tb.Dy()/6)
		for y := tb.Min.Y; y < tb.Max.Y; y += rowStep {
			y1 := mayhemMinInt(y+2, tb.Max.Y)
			segMin := 255.0
			allOK := true
			for sIdx := 0; sIdx < 3; sIdx++ {
				sr := slot.TopSegmentRects[sIdx]
				sr.Min.Y = y
				sr.Max.Y = y1
				mean, _, ok := mayhemRectLumaStatsGrid(view, sr, 14, 2)
				if !ok {
					allOK = false
					break
				}
				if mean < segMin {
					segMin = mean
				}
			}
			if allOK && segMin > bestMin {
				bestMin = segMin
			}
		}
		if bestMin > 0 {
			m.TopSegMin = bestMin
		}
	}

	// 2. 卡片正上方外部参照背景。
	bgL, _, bgOK := mayhemRectLumaStatsGrid(view, slot.AboveBgRect, 16, 4)
	if bgOK {
		m.AboveBgLuma = bgL
	}

	// 3. 卡内三块安全暗带（左暗带、右暗带、图标下方暗带，全部在两个 Tooltip 之上），取中位数抗光标单侧遮挡。
	var dls [3]float64
	var dss [3]float64
	dCnt := 0
	var belowL, belowS float64
	var belowOK bool
	for i := 0; i < 3; i++ {
		dl, ds, ok := mayhemRectLumaStatsGrid(view, slot.DarkBandRects[i], 10, 8)
		if ok {
			dls[dCnt] = dl
			dss[dCnt] = ds
			dCnt++
			if i == 2 {
				belowL, belowS, belowOK = dl, ds, true
			}
		}
	}
	if dCnt == 3 {
		sort3Float64(&dls)
		sort3Float64(&dss)
		m.DarkMedLuma = dls[1]
		m.DarkMedStd = dss[1]
	} else if dCnt > 0 {
		m.DarkMedLuma = dls[0]
		m.DarkMedStd = dss[0]
	} else {
		m.DarkMedLuma = 255
		m.DarkMedStd = 255
	}

	// 3b. 抗上部主题光晕的下半区暗带（图标下方 + 标题/副标签左右两侧，全部位于 CaptureBand 内）与左右实体侧边框。
	var ldls [3]float64
	var ldss [3]float64
	ldCnt := 0
	if belowOK {
		ldls[ldCnt] = belowL
		ldss[ldCnt] = belowS
		ldCnt++
	}
	for i := 0; i < 2; i++ {
		dl, ds, ok := mayhemRectLumaStatsGrid(view, slot.LowerDarkBandRects[i], 10, 8)
		if ok {
			ldls[ldCnt] = dl
			ldss[ldCnt] = ds
			ldCnt++
		}
	}
	if ldCnt == 3 {
		sort3Float64(&ldls)
		sort3Float64(&ldss)
		m.LowerDarkMedLuma = ldls[1]
		m.LowerDarkMedStd = ldss[1]
	} else if ldCnt == 2 {
		m.LowerDarkMedLuma = 0.5 * (ldls[0] + ldls[1])
		m.LowerDarkMedStd = 0.5 * (ldss[0] + ldss[1])
	} else if ldCnt == 1 {
		m.LowerDarkMedLuma = ldls[0]
		m.LowerDarkMedStd = ldss[0]
	} else {
		m.LowerDarkMedLuma = 255
		m.LowerDarkMedStd = 255
	}

	sideL, _, sideLOK := mayhemRectLumaStatsGrid(view, slot.BorderSampleL, 6, 10)
	sideR, _, sideROK := mayhemRectLumaStatsGrid(view, slot.BorderSampleR, 6, 10)
	sideOK := sideLOK && sideROK
	if sideOK {
		m.SideBorderMin = math.Min(sideL, sideR)
	}

	// 4. 卡内图标区有效内容门禁：排除选中后瞬间清空的纯黑空框（14x14 网格 O(1) 采样）。
	iRange, iStd, iOK := mayhemRectDynamicRangeGrid(view, slot.IconRect, 14, 14)
	if iOK {
		m.IconRange = iRange
		m.IconStd = iStd
		m.HasContent = iRange >= c.MinIconRange && iStd >= c.MinIconStd
	}

	// 暗底判定：优先采用上部三暗带（抗中央 Tooltip 遮挡）；若上部受英雄主题光晕照亮，则以不受上部光晕影响的
	// 下半区三暗带（仍受 MaxDarkLuma/MaxDarkStd 严格约束）结合顶框对比度与左右侧边框完整性放行。
	upperDarkOK := m.DarkMedLuma <= c.MaxDarkLuma && m.DarkMedStd <= c.MaxDarkStd
	lowerDarkOK := ldCnt >= 2 &&
		m.LowerDarkMedLuma <= c.MaxDarkLuma &&
		m.LowerDarkMedStd <= c.MaxDarkStd &&
		m.DarkMedLuma <= c.MaxDarkLuma*2.2 &&
		(m.TopSegMin-m.DarkMedLuma) >= 80.0 &&
		sideOK && m.SideBorderMin >= c.MinTopSegLuma*0.80
	darkOK := upperDarkOK || lowerDarkOK

	effectiveDark := m.DarkMedLuma
	if lowerDarkOK && m.LowerDarkMedLuma < effectiveDark {
		effectiveDark = m.LowerDarkMedLuma
	}
	// 上方外部背景差在卡片上方出现明亮英雄形象时不再作为绝对否决条件：
	// 若左右金属侧边框与卡内暗底形成强闭合框对比（且布局级暗间隙仍由 evaluateLayoutGate 把关），允许补足通过。
	topBgOK := bgOK && (m.TopSegMin-m.AboveBgLuma) >= c.MinTopBgDelta
	sideFrameOK := sideOK &&
		m.SideBorderMin >= c.MinTopSegLuma*0.85 &&
		(m.TopSegMin-effectiveDark) >= 90.0 &&
		(m.SideBorderMin-effectiveDark) >= 75.0
	topContrastOK := topBgOK || sideFrameOK

	m.Passed = m.TopSegMin >= c.MinTopSegLuma &&
		topContrastOK &&
		darkOK &&
		m.HasContent
	return m
}

// ClassifyMayhemBorderRarity 采样通过门禁的卡片实体边框（排除悬停过曝高光点），按 HSV 中位数、分位饱和度与多色相特征判定棱彩/黄金/白银。
func ClassifyMayhemBorderRarity(
	view MayhemPixelView,
	layout MayhemPanelLayout,
	slotPassed []bool,
	cfg *MayhemGateConfig,
) (rarity string, medH, medS, medV float64) {
	var c MayhemGateConfig
	if cfg != nil {
		c = *cfg
	} else {
		c = DefaultMayhemGateConfig()
	}

	// 栈上 512 点定长缓冲，确保 3/4 槽各卡边框均能完整采样（原 256 上限会在第 3 槽提前截断）。
	// 单独收集有效彩色像素（s >= 0.055）色相，避免中性白银低饱和灰像素的随机 RGB 抖动色相撑大 hueSpan。
	var hs [512]float64
	var colorHs [512]float64
	var ss [512]float64
	var vs [512]float64
	n := 0
	colorN := 0
	highSatCount := 0
	warmHighSat := 0
	coolHighSat := 0
	prismaticRainbowPurpleCount := 0
	prismaticTruePurpleCount := 0
	prismaticVioletCount := 0

	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)

	sampleRect := func(r image.Rectangle) {
		r = r.Intersect(view.Bounds)
		if r.Empty() {
			return
		}
		need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
		if need <= 0 || need > len(pix) {
			return
		}
		stepX := mayhemMaxInt(1, r.Dx()/8)
		stepY := mayhemMaxInt(1, r.Dy()/4)
		for y := r.Min.Y; y < r.Max.Y && n < len(hs); y += stepY {
			rowBase := (y - minY) * stride
			row := pix[rowBase : rowBase+(r.Max.X-minX)*4]
			for x := r.Min.X; x < r.Max.X && n < len(hs); x += stepX {
				o := (x - minX) * 4
				rv, gv, bv := row[o+rOff], row[o+1], row[o+bOff]
				h, s, v := mayhemRGBToHSV(rv, gv, bv)
				if v > c.HighlightValSkip && s < c.HighlightSatSkip {
					continue // 跳过鼠标悬停导致的纯白过曝高光点
				}
				if v < 0.20 {
					continue // 跳过暗阴影点
				}
				hs[n] = h
				ss[n] = s
				vs[n] = v
				n++
				if s >= 0.055 {
					colorHs[colorN] = h
					colorN++
				}
				// 区分三类蓝紫/紫粉特征：
				// - prismaticRainbowPurpleCount（h∈[225,345], s>=0.060）：含淡入冷蓝紫过渡段（覆盖 v1-01200ms 淡入首帧）；
				// - prismaticTruePurpleCount（h∈[245,345], s>=0.060）：真正的蓝紫/紫粉珠光段，避免微冷环境反光白银（H≈214°±4 抖过 225°）被误判为稳态彩虹棱彩；
				// - prismaticVioletCount（h∈[260,345], s>=0.110）：加饱和度下限并收紧至真紫罗兰/粉紫区，彻底避开低饱和高噪纯灰与冷蓝银（H≈246°±3, S≈0.10）抖动误判。
				if s >= 0.060 && h >= 225.0 && h <= 345.0 {
					prismaticRainbowPurpleCount++
					if h >= 245.0 {
						prismaticTruePurpleCount++
					}
				}
				if s >= 0.110 && h >= 260.0 && h <= 345.0 {
					prismaticVioletCount++
				}
				if s >= c.PrismaticSatMin {
					highSatCount++
					if h <= 75 || h >= 335 {
						warmHighSat++
					} else if h >= 170 && h <= 310 {
						coolHighSat++
					}
				}
			}
		}
	}

	for i, slot := range layout.Slots {
		if i < len(slotPassed) && !slotPassed[i] {
			continue
		}
		sampleRect(slot.BorderSampleTop)
		sampleRect(slot.BorderSampleL)
		sampleRect(slot.BorderSampleR)
	}
	if n == 0 {
		// 退化：未传 slotPassed 时尝试全槽采样。
		for _, slot := range layout.Slots {
			sampleRect(slot.BorderSampleTop)
			sampleRect(slot.BorderSampleL)
			sampleRect(slot.BorderSampleR)
		}
	}
	if n == 0 {
		return MayhemRarityUnknown, 0, 0, 0
	}

	// 使用线性均摊选择替代 512 点 O(N^2) 插入排序，结果与全排序取中位数/p85 严格一致。
	midIdx := n / 2
	p85Idx := (n * 85) / 100
	medH = quickSelectFloat64(hs[:n], midIdx)
	medS = quickSelectFloat64(ss[:n], midIdx)
	p85S := medS
	if p85Idx > midIdx {
		p85S = quickSelectFloat64(ss[midIdx+1:n], p85Idx-midIdx-1)
	}
	medV = quickSelectFloat64(vs[:n], midIdx)

	// 仅对有效彩色像素（s >= 0.055）计算最短 70% 环形色相跨度与环形主色相，消除 0°/360° 回绕与无彩色灰像素抖动。
	colorHueSpan := 0.0
	domH := medH
	if colorN > 0 {
		slices.Sort(colorHs[:colorN])
		domH = circularMedianHueFloat64(colorHs[:colorN])
		if colorN >= 4 {
			colorHueSpan = circularHueSpan70Float64(colorHs[:colorN])
		}
	}
	isStrongGoldDominant := domH >= c.GoldHueMin && domH <= c.GoldHueMax && medS >= 0.15 && prismaticRainbowPurpleCount*100 < n*5

	// 0. 中性无彩色白银快通道：
	// (a) 绝大多数采样为极低饱和中性灰（medS < 0.060 && colorN < 25%）；
	// (b) 结合 p85S < 0.085 放宽（medS < 0.065），覆盖偏暗/高压缩噪点纯灰（如 165±8、195±10）与极低饱和环境微反光银，
	//     避免噪声撑大 colorN 与随机色相跨度导致误拒为 unknown（17 张真机棱彩实测 medS>=0.069, p85S>=0.092）。
	if medV >= c.SilverValMin && prismaticVioletCount*100 < n*6 &&
		((medS < 0.060 && colorN*100 < n*25) || (medS < 0.065 && p85S < 0.085)) {
		return MayhemRaritySilver, medH, medS, medV
	}

	// 1. 棱彩判定：
	// (a) 高饱和紫/品红/蓝青单色主导；
	if medS >= c.PrismaticSatMin && domH >= c.PrismaticHueMin && domH <= c.PrismaticHueMax {
		return MayhemRarityPrismatic, medH, medS, medV
	}
	// (b) 真机珠光彩虹渐变棱彩（含 720p 下采样与展开淡入首帧，排除纯暖金主导与高噪/冷暖反光金属白银）：
	//     稳态彩虹：medS>=0.065, p85S>=0.088, colorHueSpan>=80° 且含真蓝紫/紫粉珠光(h>=245°)>=4%（实测 16 帧稳态真机棱彩全部 >=5%）；
	//     淡入首帧（如 v1-01200ms）：medS>=0.095, p85S>=0.120, colorHueSpan>=55° 且蓝紫段(h>=225°)>=8%。
	if !isStrongGoldDominant && medV >= 0.50 && p85S >= 0.088 && colorN*100 >= n*35 && prismaticRainbowPurpleCount*100 >= n*8 &&
		((medS >= 0.065 && colorHueSpan >= 80.0 && prismaticTruePurpleCount*100 >= n*4) ||
			(medS >= 0.095 && p85S >= 0.120 && colorHueSpan >= 55.0)) {
		return MayhemRarityPrismatic, medH, medS, medV
	}
	// (c) 真机偏紫罗兰/粉紫单色珠光段（下界校准至 260° 并加饱和度下限，彻底避开冷蓝银 H≈246°±3）；
	if medV >= 0.55 && domH >= 260.0 && domH <= 345.0 && medS >= 0.105 && p85S >= 0.115 && prismaticVioletCount*100 >= n*20 {
		return MayhemRarityPrismatic, medH, medS, medV
	}
	// (d) 高饱和冷暖多色渐变（要求非纯暖金主导，避免黄金顶框+深青选项窗误判为棱彩）。
	if !isStrongGoldDominant && highSatCount*3 >= n && colorHueSpan >= c.PrismaticSpanDeg && warmHighSat*5 >= highSatCount && coolHighSat*5 >= highSatCount {
		return MayhemRarityPrismatic, medH, medS, medV
	}

	// 2. 黄金判定（实测 2878x1798、3838x2158 与 1280x800 稳态/悬停均稳定落在 H≈35~43°, S≈0.20~0.27）。
	if domH >= c.GoldHueMin && domH <= c.GoldHueMax && medS >= c.GoldSatMin && medV >= c.GoldValMin {
		return MayhemRarityGold, medH, medS, medV
	}

	// 3. 白银判定：低饱和中性白、窄色相冷银灰/冷蓝银（冷蓝上限 250° 兼容 H=246°±3 抖动）或无真紫粉珠光的低饱和冷暖环境反光白银。
	if medV >= c.SilverValMin && prismaticVioletCount*100 < n*10 {
		if colorHueSpan < 75.0 && (medS < c.SilverSatMax || (domH >= 170.0 && domH <= 250.0 && medS < c.SilverCoolSatMax)) {
			return MayhemRaritySilver, medH, medS, medV
		}
		if medS < 0.085 && prismaticTruePurpleCount*100 < n*4 {
			return MayhemRaritySilver, medH, medS, medV
		}
	}

	return MayhemRarityUnknown, medH, medS, medV
}

// circularHueSpan70Float64 计算已升序排列的色相切片（度，[0,360)）中覆盖至少 70% 样本的最短环形弧长，正确处理 0°/360° 回绕。
func circularHueSpan70Float64(sorted []float64) float64 {
	n := len(sorted)
	if n < 2 {
		return 0
	}
	k := int(math.Ceil(float64(n) * 0.70))
	if k < 2 {
		k = 2
	}
	if k > n {
		k = n
	}
	best := 360.0
	for i := 0; i < n; i++ {
		j := i + k - 1
		var span float64
		if j < n {
			span = sorted[j] - sorted[i]
		} else {
			span = (sorted[j-n] + 360.0) - sorted[i]
		}
		if span < best {
			best = span
		}
	}
	return best
}

// circularMedianHueFloat64 返回已升序排列色相切片的环形中位色相（取覆盖 70% 样本的最短弧中点对应的主色相）。
func circularMedianHueFloat64(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n < 4 {
		return sorted[n/2]
	}
	k := int(math.Ceil(float64(n) * 0.70))
	if k < 2 {
		k = 2
	}
	if k > n {
		k = n
	}
	best := 360.0
	bestStart := 0
	for i := 0; i < n; i++ {
		j := i + k - 1
		var span float64
		if j < n {
			span = sorted[j] - sorted[i]
		} else {
			span = (sorted[j-n] + 360.0) - sorted[i]
		}
		if span < best {
			best = span
			bestStart = i
		}
	}
	midIdx := (bestStart + k/2) % n
	return sorted[midIdx]
}

// DetectMayhemTooltipOcclusion 逐槽独立检查每张卡片自身的 TitleRect 与本槽侧框是否被 Tooltip 黑底、水平边框线或全包裹含字弹窗遮挡。
// 不再依据卡片间缝隙（GapTitleRects）的亮度方差连坐相邻槽，彻底消除英雄血条、技能特效与悬停外发光导致的误报。
func DetectMayhemTooltipOcclusion(view MayhemPixelView, layout MayhemPanelLayout, cfg *MayhemGateConfig) []bool {
	var c MayhemGateConfig
	if cfg != nil {
		c = *cfg
	} else {
		c = DefaultMayhemGateConfig()
	}
	blocked := make([]bool, layout.CardCount)

	for i, slot := range layout.Slots {
		// 信号 1：单槽标题区亮字占比归零（被纯黑 Tooltip 或模态面板完全遮盖）。
		br, ok := mayhemRectBrightFracGrid(view, slot.TitleRect, 130.0, 28, 10)
		if ok && br < c.TooltipTitleMinBright {
			blocked[i] = true
			continue
		}
		// 信号 2：单槽标题区自身左右边缘切入同向水平阶跃边线（中央悬停 Tooltip 顶框横切标题区，容忍边缘 1-2px 抗锯齿与单点断口）。
		if detectMayhemTitleHorizOcclusionLine(view, slot.TitleRect) {
			blocked[i] = true
			continue
		}
		// 信号 3：全包裹含字弹窗遮挡（弹窗上下边框位于 TitleRect 之外但内部含说明文字，覆盖了标题上方暗带横框或压灭了本槽侧边金属竖框）。
		if detectMayhemTitleWrappedPopupOcclusion(view, slot, c.MinTopSegLuma) {
			blocked[i] = true
		}
	}
	return blocked
}

// detectMayhemTitleHorizOcclusionLine 检测单张卡片 TitleRect 内是否存在弹窗/Tooltip 从左右边缘切入的连续水平边框线：
// 允许跳过边缘 0..2px 圆角/抗锯齿过渡，且行内扫描容忍最多 2px 连续噪点/笔画断口；
// 只要从左边缘或右边缘切入的有效同向阶跃像素 >= 35% 宽度且段内密度 >= 80%，即判定本槽标题受遮挡。
// 实测正常帧/血条帧/悬停流光帧/合成标题帧最大切入均 <=14%，而真实中央 Tooltip 达 35%~100%，且绝不连坐未受遮挡的邻槽。
func detectMayhemTitleHorizOcclusionLine(view MayhemPixelView, titleRect image.Rectangle) bool {
	return detectMayhemHorizEdgeStepLine(view, titleRect, 10.0, 0.35, 2, 2, 0.80, 0.0)
}

// detectMayhemHorizEdgeStepLine 在给定矩形内检测从左或右边缘切入的同向水平亮度阶跃线（支持边缘跳过、单点/双点断口容错与亮侧最低亮度约束）。
func detectMayhemHorizEdgeStepLine(
	view MayhemPixelView,
	rect image.Rectangle,
	stepThresh float64,
	minEdgeRunFrac float64,
	maxEdgeSkip int,
	maxGapPx int,
	minDensity float64,
	minBrightSide float64,
) bool {
	const maxSampleRows = 96
	tr := rect.Intersect(view.Bounds)
	w, h := tr.Dx(), tr.Dy()
	if w < 24 || h < 4 || view.Empty() {
		return false
	}
	yStep := 1
	if h > maxSampleRows {
		yStep = h / maxSampleRows
	}
	minEdgePx := mayhemMaxInt(8, mayhemRoundInt(float64(w)*minEdgeRunFrac))
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (tr.Max.Y-1-minY)*stride + (tr.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	stepThresh1000 := int(math.Ceil(stepThresh*1000.0 - 1e-9))
	minBright1000 := 0
	if minBrightSide > 0 {
		minBright1000 = int(math.Ceil(minBrightSide*1000.0 - 1e-9))
	}

	// 边缘像素前缀缓存 + 相邻行复用：避免对每行同一边缘像素做 (maxEdgeSkip+1)*2(方向)*2(符号) 次重复访存。
	const maxEdgeCache = 16
	prefixN := maxEdgeSkip + maxGapPx + 1
	if prefixN > w {
		prefixN = w
	}
	if prefixN > maxEdgeCache {
		prefixN = maxEdgeCache
	}
	var prevLeft, curLeft [maxEdgeCache]int
	var prevRight, curRight [maxEdgeCache]int
	leftBaseOff := (tr.Min.X - minX) * 4
	rightBaseOff := (tr.Max.X - 1 - minX) * 4

	loadRowEdges := func(rowOff int, leftOut, rightOut *[maxEdgeCache]int) {
		row := pix[rowOff : rowOff+(tr.Max.X-minX)*4]
		for k := 0; k < prefixN; k++ {
			lo := leftBaseOff + k*4
			leftOut[k] = 299*int(row[lo+rOff]) + 587*int(row[lo+1]) + 114*int(row[lo+bOff])
			ro := rightBaseOff - k*4
			rightOut[k] = 299*int(row[ro+rOff]) + 587*int(row[ro+1]) + 114*int(row[ro+bOff])
		}
	}

	checkScan := func(rowY, rowPY []byte, curEdge, prevEdge *[maxEdgeCache]int, startOffset, dir, sign int) bool {
		hits := 0
		gaps := 0
		span := 0
		lastHitSpan := 0
		maxSteps := w - startOffset
		for step := 0; step < maxSteps; step++ {
			span++
			idx := startOffset + step
			var ly, lpy int
			if idx < prefixN {
				ly = curEdge[idx]
				lpy = prevEdge[idx]
			} else {
				var o int
				if dir > 0 {
					o = leftBaseOff + idx*4
				} else {
					o = rightBaseOff - idx*4
				}
				ly = 299*int(rowY[o+rOff]) + 587*int(rowY[o+1]) + 114*int(rowY[o+bOff])
				lpy = 299*int(rowPY[o+rOff]) + 587*int(rowPY[o+1]) + 114*int(rowPY[o+bOff])
			}
			d := (ly - lpy) * sign
			brightOK := minBright1000 <= 0 || ly >= minBright1000 || lpy >= minBright1000
			if d >= stepThresh1000 && brightOK {
				hits++
				gaps = 0
				lastHitSpan = span
				if hits >= minEdgePx && float64(hits) >= float64(lastHitSpan)*minDensity {
					return true
				}
			} else {
				gaps++
				if gaps > maxGapPx {
					break
				}
			}
		}
		return false
	}

	prevRowOff := (tr.Min.Y - minY) * stride
	loadRowEdges(prevRowOff, &prevLeft, &prevRight)
	rowEndOff := (tr.Max.X - minX) * 4
	for y := tr.Min.Y + yStep; y < tr.Max.Y; y += yStep {
		curRowOff := (y - minY) * stride
		loadRowEdges(curRowOff, &curLeft, &curRight)
		rowY := pix[curRowOff : curRowOff+rowEndOff]
		rowPY := pix[prevRowOff : prevRowOff+rowEndOff]
		for skip := 0; skip <= maxEdgeSkip; skip++ {
			if skip < w {
				if checkScan(rowY, rowPY, &curLeft, &prevLeft, skip, 1, 1) ||
					checkScan(rowY, rowPY, &curLeft, &prevLeft, skip, 1, -1) ||
					checkScan(rowY, rowPY, &curRight, &prevRight, skip, -1, 1) ||
					checkScan(rowY, rowPY, &curRight, &prevRight, skip, -1, -1) {
					return true
				}
			}
		}
		prevRowOff = curRowOff
		prevLeft = curLeft
		prevRight = curRight
	}
	return false
}

// detectMayhemTitleWrappedPopupOcclusion 检测完全包裹 TitleRect 且内部含说明文字的较大弹窗/设置面板遮挡：
//   - 信号 A：在图标底边与标题顶边之间的卡片暗底空白带内出现横贯 >=45% 宽度的水平弹窗边框线（要求亮侧亮度 >=40 排除纯暗底微变，正常/血条/悬停帧 <=9%）；
//   - 信号 B：在本槽顶框正常明亮的前提下，本槽 TitleRect 高度处的左或右金属外竖框被遮挡面板完全压灭（最大列均亮度 <70 且较顶框低 >=55），
//     实测全部正常/淡入/血条/悬停帧侧框 >=118，而选项面板遮挡侧框骤降至 23~51，且只检查本槽自身绝不连坐邻槽。
func detectMayhemTitleWrappedPopupOcclusion(view MayhemPixelView, slot MayhemCardLayout, minTopSegLuma float64) bool {
	if view.Empty() {
		return false
	}
	// 信号 A：图标下方到标题顶边之间的空白暗带横切边框线（不跨进 TitleRect 内部，避免 TitleRect 整体轻微变暗产生伪边界）。
	aboveRect := image.Rect(slot.TitleRect.Min.X, slot.IconRect.Max.Y+2, slot.TitleRect.Max.X, slot.TitleRect.Min.Y)
	if detectMayhemHorizEdgeStepLine(view, aboveRect, 14.0, 0.45, 2, 2, 0.80, 40.0) {
		return true
	}

	// 信号 B：本槽在 TitleRect 高度处的左右外金属竖框完整性校验（仅当完整处于 view.Bounds 内且顶框明亮时启用）。
	topMean, _, topOK := mayhemRectLumaStatsGrid(view, slot.TopBorderRect, 12, 3)
	if !topOK || topMean < minTopSegLuma {
		return false
	}
	cw := slot.CardRect.Dx()
	bw := mayhemMaxInt(3, cw/22)
	leftStrip := image.Rect(slot.CardRect.Min.X, slot.TitleRect.Min.Y, slot.CardRect.Min.X+bw, slot.TitleRect.Max.Y)
	rightStrip := image.Rect(slot.CardRect.Max.X-bw, slot.TitleRect.Min.Y, slot.CardRect.Max.X, slot.TitleRect.Max.Y)
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	maxColMean := func(r image.Rectangle) (float64, bool) {
		if !r.In(view.Bounds) || r.Empty() {
			return 0, false
		}
		need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
		if need <= 0 || need > len(pix) {
			return 0, false
		}
		best := 0.0
		dy1000 := float64(r.Dy() * 1000)
		for x := r.Min.X; x < r.Max.X; x++ {
			xOff := (x - minX) * 4
			sum := 0
			for y := r.Min.Y; y < r.Max.Y; y++ {
				o := (y-minY)*stride + xOff
				sum += 299*int(pix[o+rOff]) + 587*int(pix[o+1]) + 114*int(pix[o+bOff])
			}
			if m := float64(sum) / dy1000; m > best {
				best = m
			}
		}
		return best, true
	}
	if lm, ok := maxColMean(leftStrip); ok && lm < 70.0 && topMean-lm >= 55.0 {
		return true
	}
	if rm, ok := maxColMean(rightStrip); ok && rm < 70.0 && topMean-rm >= 55.0 {
		return true
	}
	return false
}

func mayhemRectLumaStatsGrid(view MayhemPixelView, r image.Rectangle, targetCols, targetRows int) (mean, std float64, ok bool) {
	r = r.Intersect(view.Bounds)
	if r.Empty() {
		return 0, 0, false
	}
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return 0, 0, false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	rowEnd := (r.Max.X - minX) * 4
	var sum, sum2 float64
	var cnt int
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		rowBase := (y - minY) * stride
		row := pix[rowBase : rowBase+rowEnd]
		for x := r.Min.X; x < r.Max.X; x += stepX {
			o := (x - minX) * 4
			l := float64(299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff])) * 0.001
			sum += l
			sum2 += l * l
			cnt++
		}
	}
	if cnt == 0 {
		return 0, 0, false
	}
	mean = sum / float64(cnt)
	v := sum2/float64(cnt) - mean*mean
	if v < 0 {
		v = 0
	}
	return mean, math.Sqrt(v), true
}

func mayhemRectDynamicRangeGrid(view MayhemPixelView, r image.Rectangle, targetCols, targetRows int) (rng, std float64, ok bool) {
	r = r.Intersect(view.Bounds)
	if r.Empty() {
		return 0, 0, false
	}
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return 0, 0, false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	rowEnd := (r.Max.X - minX) * 4
	minL := 255.0
	maxL := 0.0
	var sum, sum2 float64
	var cnt int
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		rowBase := (y - minY) * stride
		row := pix[rowBase : rowBase+rowEnd]
		for x := r.Min.X; x < r.Max.X; x += stepX {
			o := (x - minX) * 4
			l := float64(299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff])) * 0.001
			if l < minL {
				minL = l
			}
			if l > maxL {
				maxL = l
			}
			sum += l
			sum2 += l * l
			cnt++
		}
	}
	if cnt == 0 {
		return 0, 0, false
	}
	mean := sum / float64(cnt)
	v := sum2/float64(cnt) - mean*mean
	if v < 0 {
		v = 0
	}
	return maxL - minL, math.Sqrt(v), true
}

func mayhemRectBrightFracGrid(view MayhemPixelView, r image.Rectangle, threshold float64, targetCols, targetRows int) (float64, bool) {
	r = r.Intersect(view.Bounds)
	if r.Empty() {
		return 0, false
	}
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return 0, false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	thr1000 := int(math.Ceil(threshold*1000.0 - 1e-9))
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	rowEnd := (r.Max.X - minX) * 4
	bright := 0
	cnt := 0
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		rowBase := (y - minY) * stride
		row := pix[rowBase : rowBase+rowEnd]
		for x := r.Min.X; x < r.Max.X; x += stepX {
			o := (x - minX) * 4
			if 299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff]) >= thr1000 {
				bright++
			}
			cnt++
		}
	}
	if cnt == 0 {
		return 0, false
	}
	return float64(bright) / float64(cnt), true
}

// mayhemRGBToHSV 将 8-bit RGB 转换为标准 HSV（H∈[0,360), S∈[0,1], V∈[0,1]）。
func mayhemRGBToHSV(r, g, b uint8) (h, s, v float64) {
	rf := float64(r) / 255.0
	gf := float64(g) / 255.0
	bf := float64(b) / 255.0
	mx := math.Max(rf, math.Max(gf, bf))
	mn := math.Min(rf, math.Min(gf, bf))
	d := mx - mn
	v = mx
	if mx > 0 {
		s = d / mx
	}
	if d > 1e-6 {
		switch mx {
		case rf:
			h = 60.0 * math.Mod((gf-bf)/d, 6.0)
		case gf:
			h = 60.0 * ((bf-rf)/d + 2.0)
		case bf:
			h = 60.0 * ((rf-gf)/d + 4.0)
		}
		if h < 0 {
			h += 360.0
		}
	}
	return h, s, v
}

func sort3Float64(a *[3]float64) {
	if a[0] > a[1] {
		a[0], a[1] = a[1], a[0]
	}
	if a[1] > a[2] {
		a[1], a[2] = a[2], a[1]
	}
	if a[0] > a[1] {
		a[0], a[1] = a[1], a[0]
	}
}

// mayhemPixelChannelOffsets 返回 BGRA/RGBA 像素缓冲内 R、B 通道相对单像素起点的字节偏移（G 恒为 1）。
func mayhemPixelChannelOffsets(f MayhemPixelFormat) (rOff, bOff int) {
	if f == MayhemPixelBGRA {
		return 2, 0
	}
	return 0, 2
}

// quickSelectFloat64 原地线性均摊选择第 k 小元素（调用后 s[:k] <= s[k] <= s[k+1:]），
// 替代对 256~512 点采样数组做 O(N^2) 全排序，显著压低单帧与 -race 下的切片访存开销。
func quickSelectFloat64(s []float64, k int) float64 {
	lo, hi := 0, len(s)-1
	for hi-lo > 12 {
		mid := lo + (hi-lo)/2
		if s[mid] < s[lo] {
			s[lo], s[mid] = s[mid], s[lo]
		}
		if s[hi] < s[lo] {
			s[lo], s[hi] = s[hi], s[lo]
		}
		if s[hi] < s[mid] {
			s[mid], s[hi] = s[hi], s[mid]
		}
		pivot := s[mid]
		s[mid], s[hi-1] = s[hi-1], s[mid]
		i, j := lo, hi-1
		for {
			for i++; s[i] < pivot; i++ {
			}
			for j--; s[j] > pivot; j-- {
			}
			if i >= j {
				break
			}
			s[i], s[j] = s[j], s[i]
		}
		s[i], s[hi-1] = s[hi-1], s[i]
		if k < i {
			hi = i - 1
		} else if k > i {
			lo = i + 1
		} else {
			return s[k]
		}
	}
	for i := lo + 1; i <= hi; i++ {
		v := s[i]
		j := i - 1
		for j >= lo && s[j] > v {
			s[j+1] = s[j]
			j--
		}
		s[j+1] = v
	}
	return s[k]
}

func insertionSortFloat64(s []float64) {
	if len(s) <= 16 {
		for i := 1; i < len(s); i++ {
			v := s[i]
			j := i - 1
			for j >= 0 && s[j] > v {
				s[j+1] = s[j]
				j--
			}
			s[j+1] = v
		}
		return
	}
	slices.Sort(s)
}

// R332 P2 T18：活动轮次门禁不通过或全槽被挡时的缺席/遮挡分类器（纯函数、栈上固定缓冲、零堆分配）。
// 用于区分「弹窗半盖但卡片外框仍在（cardsVisible）」「大弹窗全盖卡片区（dialogCovering）」「卡片真实消失（cardsGone）」
// 以及弱证据过渡态（uncertain）。

// MayhemAbsenceClass 表示门禁缺席/全槽被挡时的画面分类结果。
type MayhemAbsenceClass string

const (
	MayhemAbsenceCardsGone      MayhemAbsenceClass = "cardsGone"
	MayhemAbsenceCardsVisible   MayhemAbsenceClass = "cardsVisible"
	MayhemAbsenceDialogCovering MayhemAbsenceClass = "dialogCovering"
	MayhemAbsenceUncertain      MayhemAbsenceClass = "uncertain"
)

const (
	mayhemAbsenceMaxPatches = 14 // 最多 4 卡×2 顶段(8) + 最左卡上下侧(2) + 最右卡上下侧(2) + 下外角(2)
	mayhemAbsencePatchGridW = 6
	mayhemAbsencePatchGridH = 4
	mayhemAbsencePatchLen   = mayhemAbsencePatchGridW * mayhemAbsencePatchGridH
)

type mayhemAbsenceBorderPatch struct {
	rect        image.Rectangle
	outRect     image.Rectangle
	slot        int
	valid       bool
	refMean     float64
	refOutDelta float64 // 参考帧采集时的 refMean - refOutMean（外侧亮度对比度）
	hasOutRef   bool
	refVec      [mayhemAbsencePatchLen]float64
	hasVec      bool
}

// MayhemAbsenceReference 保存最近一次良好帧的卡片外框缩小参考与布局。
type MayhemAbsenceReference struct {
	Valid   bool
	Layout  MayhemPanelLayout
	Count   int
	Patches [mayhemAbsenceMaxPatches]mayhemAbsenceBorderPatch
}

// MayhemAbsenceResult 汇总 classifyMayhemAbsence 的分类结果与脱敏诊断指标。
type MayhemAbsenceResult struct {
	Class                 MayhemAbsenceClass
	BorderHits            int
	BorderAvail           int
	BorderCoveredByDialog int
	DarkFlatRatio         float64
	HasDialogLine         bool
	DialogLineSpan        float64
}

// sampleMayhemAbsencePatch 采样小块 6x4 亮度网格，返回均值、标准差及零均值单位化结构向量。
func sampleMayhemAbsencePatch(
	view MayhemPixelView,
	rect image.Rectangle,
) (mean float64, std float64, raw [mayhemAbsencePatchLen]float64, vec [mayhemAbsencePatchLen]float64, hasVec bool, ok bool) {
	r := rect.Intersect(view.Bounds)
	if r.Dx() < 2 || r.Dy() < 2 || view.Empty() {
		return 0, 0, raw, vec, false, false
	}
	w := float64(r.Dx())
	h := float64(r.Dy())
	var sum float64
	idx := 0
	for gy := 0; gy < mayhemAbsencePatchGridH; gy++ {
		y := r.Min.Y + int((float64(gy)+0.5)*h/float64(mayhemAbsencePatchGridH))
		if y >= r.Max.Y {
			y = r.Max.Y - 1
		}
		for gx := 0; gx < mayhemAbsencePatchGridW; gx++ {
			x := r.Min.X + int((float64(gx)+0.5)*w/float64(mayhemAbsencePatchGridW))
			if x >= r.Max.X {
				x = r.Max.X - 1
			}
			l := view.pixelLumaInline(x, y)
			raw[idx] = l
			sum += l
			idx++
		}
	}
	mean = sum / float64(mayhemAbsencePatchLen)
	var sq float64
	for i := 0; i < mayhemAbsencePatchLen; i++ {
		d := raw[i] - mean
		vec[i] = d
		sq += d * d
	}
	std = math.Sqrt(sq / float64(mayhemAbsencePatchLen))
	if sq > 1e-6 && std >= 4.0 {
		inv := 1.0 / math.Sqrt(sq)
		for i := 0; i < mayhemAbsencePatchLen; i++ {
			vec[i] *= inv
		}
		hasVec = true
	}
	return mean, std, raw, vec, hasVec, true
}

// buildMayhemAbsenceBorderRects 按良好帧 layout 生成 8–14 个卡片外框检测小块（自动兼容局部 CaptureBand 与全卡视图）。
func buildMayhemAbsenceBorderRects(layout MayhemPanelLayout, bounds image.Rectangle) (rects [mayhemAbsenceMaxPatches]image.Rectangle, outRects [mayhemAbsenceMaxPatches]image.Rectangle, slots [mayhemAbsenceMaxPatches]int, count int) {
	n := len(layout.Slots)
	if n == 0 {
		return
	}
	add := func(r, out image.Rectangle, slotIdx int) {
		if count >= mayhemAbsenceMaxPatches {
			return
		}
		ri := r.Intersect(bounds)
		if ri.Dx() < 4 || ri.Dy() < 2 {
			return
		}
		// 要求至少 70% 面积落在当前像素视图内，防止半截裁剪块失真。
		if r.Dx()*r.Dy() > 0 && ri.Dx()*ri.Dy()*10 < r.Dx()*r.Dy()*7 {
			return
		}
		rects[count] = ri
		outRects[count] = out.Intersect(bounds)
		slots[count] = slotIdx
		count++
	}
	relRect := func(cRect image.Rectangle, rx0, ry0, rx1, ry1 float64) image.Rectangle {
		cw := float64(cRect.Dx())
		ch := float64(cRect.Dy())
		return image.Rect(
			cRect.Min.X+mayhemRoundInt(rx0*cw),
			cRect.Min.Y+mayhemRoundInt(ry0*ch),
			cRect.Min.X+mayhemRoundInt(rx1*cw),
			cRect.Min.Y+mayhemRoundInt(ry1*ch),
		)
	}

	// 1. 每张卡的上边框左右两段（位于 CaptureBand 内，设置面板通常无法盖住）。
	for i, s := range layout.Slots {
		cw := float64(s.CardRect.Dx())
		tb := s.TopBorderRect
		ab := s.AboveBgRect
		lTop := image.Rect(s.CardRect.Min.X+mayhemRoundInt(0.10*cw), tb.Min.Y, s.CardRect.Min.X+mayhemRoundInt(0.38*cw), tb.Max.Y)
		lOut := image.Rect(s.CardRect.Min.X+mayhemRoundInt(0.10*cw), ab.Min.Y, s.CardRect.Min.X+mayhemRoundInt(0.38*cw), ab.Max.Y)
		add(lTop, lOut, i)

		rTop := image.Rect(s.CardRect.Min.X+mayhemRoundInt(0.62*cw), tb.Min.Y, s.CardRect.Min.X+mayhemRoundInt(0.90*cw), tb.Max.Y)
		rOut := image.Rect(s.CardRect.Min.X+mayhemRoundInt(0.62*cw), ab.Min.Y, s.CardRect.Min.X+mayhemRoundInt(0.90*cw), ab.Max.Y)
		add(rTop, rOut, i)
	}

	// 2. 最左卡左边框（上段一定在 CaptureBand 内；下段与左下外角在全卡视图内自动启用）。
	first := layout.Slots[0]
	add(first.BorderSampleL, relRect(first.CardRect, -0.07, 0.11, -0.02, 0.34), 0)
	add(relRect(first.CardRect, 0.015, 0.68, 0.050, 0.88), relRect(first.CardRect, -0.07, 0.68, -0.02, 0.88), 0)
	add(relRect(first.CardRect, 0.05, 0.955, 0.28, 0.995), relRect(first.CardRect, 0.05, 1.015, 0.28, 1.055), 0)

	// 3. 最右卡右边框（上段一定在 CaptureBand 内；下段与右下外角在全卡视图内自动启用）。
	last := layout.Slots[n-1]
	add(last.BorderSampleR, relRect(last.CardRect, 1.02, 0.11, 1.07, 0.34), n-1)
	add(relRect(last.CardRect, 0.950, 0.68, 0.985, 0.88), relRect(last.CardRect, 1.02, 0.68, 1.07, 0.88), n-1)
	add(relRect(last.CardRect, 0.72, 0.955, 0.95, 0.995), relRect(last.CardRect, 0.72, 1.015, 0.95, 1.055), n-1)
	return
}

// CaptureMayhemAbsenceReference 从良好帧采样卡片外框缩小参考。
func CaptureMayhemAbsenceReference(view MayhemPixelView, layout MayhemPanelLayout) MayhemAbsenceReference {
	var ref MayhemAbsenceReference
	if view.Empty() || len(layout.Slots) == 0 {
		return ref
	}
	rects, outRects, slots, count := buildMayhemAbsenceBorderRects(layout, view.Bounds)
	if count == 0 {
		return ref
	}
	ref.Layout = layout
	for i := 0; i < count; i++ {
		mean, _, _, vec, hasVec, ok := sampleMayhemAbsencePatch(view, rects[i])
		if !ok {
			continue
		}
		var refOutDelta float64
		hasOutRef := false
		if !outRects[i].Empty() {
			if outMean, _, okOut := mayhemRectLumaStatsGrid(view, outRects[i], 6, 3); okOut {
				refOutDelta = mean - outMean
				hasOutRef = true
			}
		}
		ref.Patches[ref.Count] = mayhemAbsenceBorderPatch{
			rect:        rects[i],
			outRect:     outRects[i],
			slot:        slots[i],
			valid:       true,
			refMean:     mean,
			refOutDelta: refOutDelta,
			hasOutRef:   hasOutRef,
			refVec:      vec,
			hasVec:      hasVec,
		}
		ref.Count++
	}
	ref.Valid = ref.Count >= 4
	return ref
}

// isMayhemDialogBorderPixel 判断像素是否为 LOL 设置/商店弹窗的金色或青色直线边框色。
func isMayhemDialogBorderPixel(r, g, b uint8) bool {
	h, s, v := mayhemRGBToHSV(r, g, b)
	// 金色边框（选项外框、商店金边）
	if h >= 18.0 && h <= 68.0 && s >= 0.14 && v >= 0.22 && v <= 0.92 {
		return true
	}
	// 青色/暗青色边框（标签、按钮、分隔线）
	if h >= 145.0 && h <= 220.0 && s >= 0.12 && v >= 0.18 && v <= 0.88 {
		return true
	}
	return false
}

// detectMayhemDialogCovering 分析卡片组区域内是否存在大块低饱和深色低方差面板及直线金/青边框。
// 扫描直线时排除各卡槽自身外框边线附近（按布局缩放约 6px）的横线和竖线，避免把选完空框边框误认作弹窗线。
func detectMayhemDialogCovering(view MayhemPixelView, layout MayhemPanelLayout) (darkFlatRatio float64, hasLine bool, maxSpan float64) {
	a := layout.GroupRect.Intersect(view.Bounds)
	if a.Dx() < 48 || a.Dy() < 32 || view.Empty() {
		return 0, false, 0
	}

	// 按分辨率缩放的卡片外框排斥半宽（800p 下约 6px），用于过滤卡片自身边框。
	edgeMargin := 6
	if layout.GameRect.H > 0 {
		edgeMargin = mayhemMaxInt(4, mayhemRoundInt(6.0*float64(layout.GameRect.H)/800.0))
	}
	isNearCardHorizBorder := func(y int) bool {
		for _, s := range layout.Slots {
			if !s.TopBorderRect.Empty() && y >= s.TopBorderRect.Min.Y-edgeMargin && y <= s.TopBorderRect.Max.Y+edgeMargin {
				return true
			}
			if (y >= s.CardRect.Min.Y-edgeMargin && y <= s.CardRect.Min.Y+edgeMargin) ||
				(y >= s.CardRect.Max.Y-edgeMargin && y <= s.CardRect.Max.Y+edgeMargin) {
				return true
			}
		}
		return false
	}
	isNearCardVertBorder := func(x int) bool {
		for _, s := range layout.Slots {
			if !s.BorderSampleL.Empty() && x >= s.BorderSampleL.Min.X-edgeMargin && x <= s.BorderSampleL.Max.X+edgeMargin {
				return true
			}
			if !s.BorderSampleR.Empty() && x >= s.BorderSampleR.Min.X-edgeMargin && x <= s.BorderSampleR.Max.X+edgeMargin {
				return true
			}
			if (x >= s.CardRect.Min.X-edgeMargin && x <= s.CardRect.Min.X+edgeMargin) ||
				(x >= s.CardRect.Max.X-edgeMargin && x <= s.CardRect.Max.X+edgeMargin) {
				return true
			}
		}
		return false
	}

	// 1. 8x6 分块统计：大块低饱和深色低方差（与游戏嚎哭深渊地面明显不同）。
	const gridX, gridY = 8, 6
	totalCells := 0
	darkFlatCells := 0
	for cy := 0; cy < gridY; cy++ {
		y0 := a.Min.Y + cy*a.Dy()/gridY
		y1 := a.Min.Y + (cy+1)*a.Dy()/gridY
		if y1 <= y0 {
			continue
		}
		for cx := 0; cx < gridX; cx++ {
			x0 := a.Min.X + cx*a.Dx()/gridX
			x1 := a.Min.X + (cx+1)*a.Dx()/gridX
			if x1 <= x0 {
				continue
			}
			var sumL, sumL2, sumS, sumC float64
			cnt := 0
			for sy := 0; sy < 4; sy++ {
				py := y0 + (sy*2+1)*(y1-y0)/8
				if py >= y1 {
					py = y1 - 1
				}
				for sx := 0; sx < 4; sx++ {
					px := x0 + (sx*2+1)*(x1-x0)/8
					if px >= x1 {
						px = x1 - 1
					}
					r, g, b, ok := view.PixelRGB(px, py)
					if !ok {
						continue
					}
					l := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)
					_, s, _ := mayhemRGBToHSV(r, g, b)
					mx := r
					if g > mx {
						mx = g
					}
					if b > mx {
						mx = b
					}
					mn := r
					if g < mn {
						mn = g
					}
					if b < mn {
						mn = b
					}
					sumL += l
					sumL2 += l * l
					sumS += s
					sumC += float64(mx-mn) / 255.0
					cnt++
				}
			}
			if cnt == 0 {
				continue
			}
			totalCells++
			meanL := sumL / float64(cnt)
			varL := sumL2/float64(cnt) - meanL*meanL
			if varL < 0 {
				varL = 0
			}
			stdL := math.Sqrt(varL)
			meanS := sumS / float64(cnt)
			meanC := sumC / float64(cnt)
			// 深色低饱和面板底色：暗青黑底色在低 V 下 HSV S 可能达 0.5–0.6，但绝对色度 chroma 很低（<=0.14）。
			if meanL >= 7.0 && meanL <= 78.0 && stdL <= 28.0 && (meanS <= 0.42 || meanC <= 0.14) {
				darkFlatCells++
			}
		}
	}
	if totalCells > 0 {
		darkFlatRatio = float64(darkFlatCells) / float64(totalCells)
	}
	// 深色低方差面板占比不足 0.32 时直接早退，省去游戏地面帧的边框线扫描开销。
	if darkFlatRatio < 0.32 {
		return darkFlatRatio, false, 0
	}

	// 快速预判是否为潜在金/青边框像素：深色面板底色（luma < 42）在整数层直接跳过，避免无谓 HSV 浮点计算。
	isCandidateBorder := func(r, g, b uint8) bool {
		if r < 40 && g < 40 && b < 40 {
			return false
		}
		mx := r
		if g > mx {
			mx = g
		}
		if b > mx {
			mx = b
		}
		mn := r
		if g < mn {
			mn = g
		}
		if b < mn {
			mn = b
		}
		if mx-mn < 10 {
			return false
		}
		return isMayhemDialogBorderPixel(r, g, b)
	}

	// 2. 直线金/青边框扫描（水平优先、2px 步长避免漏扫细边框，排除卡片外框带，命中 >=0.20 即早退）。
	const sampleCols = 48
	const sampleRows = 32
	rowStep := 2
	colStep := mayhemMaxInt(1, a.Dx()/sampleCols)
	for y := a.Min.Y + 3; y < a.Max.Y-3; y += rowStep {
		if isNearCardHorizBorder(y) {
			continue
		}
		curRun := 0
		gap := 0
		bestRun := 0
		steps := 0
		for x := a.Min.X; x < a.Max.X; x += colStep {
			steps++
			r, g, b, ok := view.PixelRGB(x, y)
			hit := false
			if ok && isCandidateBorder(r, g, b) {
				l := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)
				lUp := view.pixelLumaInline(x, y-3)
				lDn := view.pixelLumaInline(x, y+3)
				if (l-lUp >= 14.0 && lUp <= 85.0) || (l-lDn >= 14.0 && lDn <= 85.0) {
					hit = true
				}
			}
			if hit {
				curRun++
				gap = 0
				if curRun > bestRun {
					bestRun = curRun
				}
			} else {
				gap++
				if gap > 1 {
					curRun = 0
				}
			}
		}
		if steps > 0 {
			span := float64(bestRun) / float64(steps)
			if span > maxSpan {
				maxSpan = span
				if maxSpan >= 0.20 {
					return darkFlatRatio, true, maxSpan
				}
			}
		}
	}
	// 水平未命中时再补扫垂直直线边框（同样排除卡片外框带并早退）。
	vColStep := 2
	vRowStep := mayhemMaxInt(1, a.Dy()/sampleRows)
	for x := a.Min.X + 3; x < a.Max.X-3; x += vColStep {
		if isNearCardVertBorder(x) {
			continue
		}
		curRun := 0
		gap := 0
		bestRun := 0
		steps := 0
		for y := a.Min.Y; y < a.Max.Y; y += vRowStep {
			steps++
			r, g, b, ok := view.PixelRGB(x, y)
			hit := false
			if ok && isCandidateBorder(r, g, b) {
				l := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)
				lLt := view.pixelLumaInline(x-3, y)
				lRt := view.pixelLumaInline(x+3, y)
				if (l-lLt >= 14.0 && lLt <= 85.0) || (l-lRt >= 14.0 && lRt <= 85.0) {
					hit = true
				}
			}
			if hit {
				curRun++
				gap = 0
				if curRun > bestRun {
					bestRun = curRun
				}
			} else {
				gap++
				if gap > 1 {
					curRun = 0
				}
			}
		}
		if steps > 0 {
			span := float64(bestRun) / float64(steps)
			if span > maxSpan {
				maxSpan = span
				if maxSpan >= 0.20 {
					return darkFlatRatio, true, maxSpan
				}
			}
		}
	}

	hasLine = maxSpan >= 0.18
	return darkFlatRatio, hasLine, maxSpan
}

// classifyMayhemAbsence 纯函数：仅在已有一轮识别成功过的活动轮次、且门禁不通过或全槽被挡时调用，
// 依据上一良好帧的卡片外框缩小参考与弹窗面板特征判定 cardsVisible / dialogCovering / uncertain / cardsGone。
func classifyMayhemAbsence(
	view MayhemPixelView,
	layout MayhemPanelLayout,
	reference *MayhemAbsenceReference,
) MayhemAbsenceResult {
	var res MayhemAbsenceResult
	res.Class = MayhemAbsenceCardsGone
	if view.Empty() || len(layout.Slots) == 0 {
		return res
	}

	// 1. 残余卡片边框证据：将外框 8–14 个小块与上一良好帧参考逐段对比（允许流光变化，但严禁仅靠地图雪地亮度接近命中）。
	const (
		absenceMinOutContrast    = 25.0 // 当前块相对紧邻外侧最小亮度差
		absenceMinRefOutContrast = 25.0 // 参考帧自身外侧对比不足的块无区分度，不计入 BorderAvail/BorderHits
		absenceStrongStructDot   = 0.60 // 无外侧参照时的强结构点积门槛
		absenceStructDot         = 0.35 // 有外侧对比前提下的结构点积门槛
		absenceMaxLumaDiff       = 55.0 // 有外侧对比前提下的亮度差上限
		absenceMinOutRatio       = 0.40 // 有外侧对比前提下的相对参考外侧对比保持比例
	)
	var hitSlotMask uint8
	if reference != nil && reference.Valid {
		for i := 0; i < reference.Count; i++ {
			p := &reference.Patches[i]
			if !p.valid || p.refMean < 95.0 {
				continue
			}
			// 要求 1c：参考帧自身外侧对比 < 25 的块没有区分度，不计入 BorderAvail 和 BorderHits。
			if p.hasOutRef && p.refOutDelta < absenceMinRefOutContrast {
				continue
			}
			curMean, curStd, _, curVec, curHasVec, ok := sampleMayhemAbsencePatch(view, p.rect)
			if !ok {
				continue
			}
			res.BorderAvail++

			// 统计该外框位置本身是否被低饱和深色低方差弹窗盖住（用于区分商店全盖 vs 设置半盖后卡片消失）。
			if curMean >= 7.0 && curMean <= 78.0 && curStd <= 28.0 {
				res.BorderCoveredByDialog++
			}

			if curMean < 95.0 || curMean < p.refMean*0.62 {
				continue
			}
			var outMean float64
			okOut := false
			if !p.outRect.Empty() {
				outMean, _, okOut = mayhemRectLumaStatsGrid(view, p.outRect, 6, 3)
			}
			// 排除选卡爆发特效造成的整片纯白/纯黄过曝（无边缘且外侧背景同样高亮过曝）。
			if !curHasVec && curMean > 240.0 && okOut && outMean > 180.0 {
				continue
			}
			hasDot := p.hasVec && curHasVec
			dot := 0.0
			if hasDot {
				for k := 0; k < mayhemAbsencePatchLen; k++ {
					dot += p.refVec[k] * curVec[k]
				}
			}

			// 要求 1a/1b：收紧单块命中，亮度接近不能再单独算命中。
			matched := false
			if okOut {
				curOutDelta := curMean - outMean
				if curOutDelta >= absenceMinOutContrast {
					if (hasDot && dot >= absenceStructDot) ||
						(math.Abs(curMean-p.refMean) <= absenceMaxLumaDiff && (!p.hasOutRef || curOutDelta >= p.refOutDelta*absenceMinOutRatio)) {
						matched = true
					}
				}
			} else if hasDot && dot >= absenceStrongStructDot {
				matched = true
			}
			if matched {
				res.BorderHits++
				if p.slot >= 0 && p.slot < 8 {
					hitSlotMask |= 1 << uint(p.slot)
				}
			}
		}
	}

	hitSlots := 0
	for m := hitSlotMask; m != 0; m &= m - 1 {
		hitSlots++
	}
	hasBorderEvidence := res.BorderAvail >= 4 && res.BorderHits >= 3 && (float64(res.BorderHits)/float64(res.BorderAvail) >= 0.30 || hitSlots >= 2)

	// 统计是否存在 >=2 张卡的图标区呈现极暗平坦区域（既可能是选完纯黑空框，也可能是暗色商店/设置面板覆盖）。
	emptyBlackSlots := 0
	for _, s := range layout.Slots {
		ir := s.IconRect.Intersect(view.Bounds)
		if ir.Dx() < 8 || ir.Dy() < 8 {
			continue
		}
		meanL, stdL, ok := mayhemRectLumaStatsGrid(view, ir, 10, 10)
		if ok && meanL < 18.0 && stdL < 4.5 {
			emptyBlackSlots++
		}
	}

	// 2. 弹窗覆盖证据：缺席路径统一补采弹窗证据（绝不进正常识别路径），
	// 使 cardsVisible 携带弹窗证据供引擎 1500ms 无弹窗时限兜底使用，同时避免暗色商店被纯黑空框快速通道误杀。
	res.DarkFlatRatio, res.HasDialogLine, res.DialogLineSpan = detectMayhemDialogCovering(view, layout)
	borderCoveredRatio := 0.0
	if res.BorderAvail > 0 {
		borderCoveredRatio = float64(res.BorderCoveredByDialog) / float64(res.BorderAvail)
	}
	// 亮背景会剔除低对比参考块，使有效块只剩 2–3 个：此时要求跨卡全中且弹窗证据齐全，才认定卡片仍在弹窗旁。
	if res.BorderAvail >= 2 && res.BorderAvail < 4 && res.BorderHits == res.BorderAvail && hitSlots >= 2 &&
		res.HasDialogLine && res.DarkFlatRatio >= 0.35 {
		hasBorderEvidence = true
	}
	// 所有卡图标都已清空而外框几乎全部可见：弹窗要盖住全部图标必然会挡住部分内侧外框，
	// 因此只能是选完后的空卡框，直接判 cardsGone（不受卡框自身直线干扰）。
	if emptyBlackSlots == len(layout.Slots) && res.BorderAvail >= 4 && res.BorderCoveredByDialog == 0 &&
		float64(res.BorderHits) >= 0.9*float64(res.BorderAvail) {
		res.Class = MayhemAbsenceCardsGone
		return res
	}
	// 残余外框成立且（非选完纯黑空框 或 存在弹窗直线证据）→ cardsVisible。
	if hasBorderEvidence && (emptyBlackSlots < 2 || res.HasDialogLine) {
		res.Class = MayhemAbsenceCardsVisible
		return res
	}
	// 仅当弹窗确实大面积覆盖卡片区且外框区域也大多被弹窗遮盖（而非外框已露出游戏背景）时判 dialogCovering，
	// 从而保证「商店全盖→保持」，而「设置半盖且卡片边框已消失（选完）→ cardsGone 立即隐藏」。
	if res.DarkFlatRatio >= 0.42 && res.HasDialogLine && (res.BorderAvail == 0 || borderCoveredRatio >= 0.50) {
		res.Class = MayhemAbsenceDialogCovering
		return res
	}

	// 3. 确认无弹窗特征后，若 >=2 张卡的图标区同步清空为极暗平坦纯黑空框，说明玩家已点选卡片正在关闭面板，直接判 cardsGone（选完 2 帧内消失）。
	if emptyBlackSlots >= 2 {
		res.Class = MayhemAbsenceCardsGone
		return res
	}

	// 4. 弱证据过渡态（最多保持约 400ms 后按卡片消失处理）；残余边框需至少跨 2 张卡或含侧框，避免单卡特效误触发。
	if (res.BorderHits >= 2 && hitSlots >= 2) || (res.DarkFlatRatio >= 0.35 && res.DialogLineSpan >= 0.10 && (res.BorderAvail == 0 || borderCoveredRatio >= 0.35)) {
		res.Class = MayhemAbsenceUncertain
		return res
	}

	res.Class = MayhemAbsenceCardsGone
	return res
}
