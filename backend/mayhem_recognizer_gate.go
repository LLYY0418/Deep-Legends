package main

import (
	"image"
	"math"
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
	GoldHueMin        float64
	GoldHueMax        float64
	GoldSatMin        float64
	GoldValMin        float64
	PrismaticSatMin   float64
	PrismaticHueMin   float64
	PrismaticHueMax   float64
	PrismaticSpanDeg  float64 // 多色相渐变判定跨度（度）
	SilverSatMax      float64
	SilverCoolSatMax  float64
	SilverValMin      float64
	HighlightValSkip  float64 // 排除悬停过曝高光点：V > HighlightValSkip && S < HighlightSatSkip
	HighlightSatSkip  float64

	// 中央 Tooltip 横跨侵入检测阈值。
	TooltipGapStdThreshold  float64
	TooltipGapLineContrast  float64
	TooltipTitleMinBright   float64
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
	Passed       bool
	TopSegMin    float64
	AboveBgLuma  float64
	DarkMedLuma  float64
	DarkMedStd   float64
	IconRange    float64
	IconStd      float64
	HasContent   bool
	TooltipBlock bool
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
	for i := 0; i < 3; i++ {
		dl, ds, ok := mayhemRectLumaStatsGrid(view, slot.DarkBandRects[i], 10, 8)
		if ok {
			dls[dCnt] = dl
			dss[dCnt] = ds
			dCnt++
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

	// 4. 卡内图标区有效内容门禁：排除选中后瞬间清空的纯黑空框（14x14 网格 O(1) 采样）。
	iRange, iStd, iOK := mayhemRectDynamicRangeGrid(view, slot.IconRect, 14, 14)
	if iOK {
		m.IconRange = iRange
		m.IconStd = iStd
		m.HasContent = iRange >= c.MinIconRange && iStd >= c.MinIconStd
	}

	m.Passed = bgOK &&
		m.TopSegMin >= c.MinTopSegLuma &&
		(m.TopSegMin-m.AboveBgLuma) >= c.MinTopBgDelta &&
		m.DarkMedLuma <= c.MaxDarkLuma &&
		m.DarkMedStd <= c.MaxDarkStd &&
		m.HasContent
	return m
}

// ClassifyMayhemBorderRarity 采样通过门禁的卡片实体边框（排除悬停过曝高光点），按 HSV 中位数与多色相跨度判定白银/黄金/棱彩。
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

	var hs [256]float64
	var ss [256]float64
	var vs [256]float64
	n := 0
	highSatCount := 0
	warmHighSat := 0
	coolHighSat := 0

	sampleRect := func(r image.Rectangle) {
		r = r.Intersect(view.Bounds)
		if r.Empty() {
			return
		}
		stepX := mayhemMaxInt(1, r.Dx()/8)
		stepY := mayhemMaxInt(1, r.Dy()/4)
		for y := r.Min.Y; y < r.Max.Y && n < len(hs); y += stepY {
			for x := r.Min.X; x < r.Max.X && n < len(hs); x += stepX {
				rv, gv, bv, ok := view.PixelRGB(x, y)
				if !ok {
					continue
				}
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

	insertionSortFloat64(hs[:n])
	insertionSortFloat64(ss[:n])
	insertionSortFloat64(vs[:n])
	medH = hs[n/2]
	medS = ss[n/2]
	medV = vs[n/2]
	hueSpan := hs[(n*85)/100] - hs[(n*15)/100]

	// 1. 棱彩判定：高饱和且偏紫/品红/蓝青色相，或同边框同时出现高饱和冷暖多色渐变。
	if medS >= c.PrismaticSatMin && medH >= c.PrismaticHueMin && medH <= c.PrismaticHueMax {
		return MayhemRarityPrismatic, medH, medS, medV
	}
	if highSatCount*3 >= n && hueSpan >= c.PrismaticSpanDeg && warmHighSat*5 >= highSatCount && coolHighSat*5 >= highSatCount {
		return MayhemRarityPrismatic, medH, medS, medV
	}

	// 2. 黄金判定（实测 2878x1798 与 1280x800 稳态/悬停均稳定落在 H≈35°, S≈0.21~0.27）。
	if medH >= c.GoldHueMin && medH <= c.GoldHueMax && medS >= c.GoldSatMin && medV >= c.GoldValMin {
		return MayhemRarityGold, medH, medS, medV
	}

	// 3. 白银判定：低饱和中性白/微冷银灰金属质感。
	if medV >= c.SilverValMin && (medS < c.SilverSatMax || (medH >= 170 && medH <= 250 && medS < c.SilverCoolSatMax)) {
		return MayhemRaritySilver, medH, medS, medV
	}

	return MayhemRarityUnknown, medH, medS, medV
}

// DetectMayhemTooltipOcclusion 逐槽判断标题区是否受到中央悬停 Tooltip 黑框/细金线侵入。
// 若中央 Tooltip 横跨相邻两卡之间的间隙，相邻两侧卡片均标记为标题被遮挡（此时仍允许靠未受遮挡的图标锁定）。
func DetectMayhemTooltipOcclusion(view MayhemPixelView, layout MayhemPanelLayout, cfg *MayhemGateConfig) []bool {
	var c MayhemGateConfig
	if cfg != nil {
		c = *cfg
	} else {
		c = DefaultMayhemGateConfig()
	}
	blocked := make([]bool, layout.CardCount)

	// 信号 1：检查相邻卡间在标题高度的间隙是否被横跨 Tooltip 破坏（正常为均匀暗遮罩，std < 18）。
	for i, gapRect := range layout.GapTitleRects {
		mean, std, ok := mayhemRectLumaStatsGrid(view, gapRect, 10, 14)
		if !ok {
			continue
		}
		hasHorizBorder := false
		r := gapRect.Intersect(view.Bounds)
		if !r.Empty() {
			xStep := mayhemMaxInt(1, r.Dx()/10)
			yStep := mayhemMaxInt(1, r.Dy()/16)
			for y := r.Min.Y; y < r.Max.Y; y += yStep {
				var rowSum float64
				var cnt int
				for x := r.Min.X; x < r.Max.X; x += xStep {
					rowSum += view.pixelLumaInline(x, y)
					cnt++
				}
				if cnt > 0 && math.Abs(rowSum/float64(cnt)-mean) >= c.TooltipGapLineContrast {
					hasHorizBorder = true
					break
				}
			}
		}
		if std >= c.TooltipGapStdThreshold || hasHorizBorder {
			if i < len(blocked) {
				blocked[i] = true
			}
			if i+1 < len(blocked) {
				blocked[i+1] = true
			}
		}
	}

	// 信号 2：单槽标题区亮字占比归零（被纯黑 Tooltip 完整覆盖）。
	for i, slot := range layout.Slots {
		br, ok := mayhemRectBrightFracGrid(view, slot.TitleRect, 130.0, 28, 10)
		if ok && br < c.TooltipTitleMinBright {
			blocked[i] = true
		}
	}
	return blocked
}

func mayhemRectLumaStatsGrid(view MayhemPixelView, r image.Rectangle, targetCols, targetRows int) (mean, std float64, ok bool) {
	r = r.Intersect(view.Bounds)
	if r.Empty() {
		return 0, 0, false
	}
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	var sum, sum2 float64
	var cnt int
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		for x := r.Min.X; x < r.Max.X; x += stepX {
			l := view.pixelLumaInline(x, y)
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
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	minL := 255.0
	maxL := 0.0
	var sum, sum2 float64
	var cnt int
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		for x := r.Min.X; x < r.Max.X; x += stepX {
			l := view.pixelLumaInline(x, y)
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
	stepX := mayhemMaxInt(1, r.Dx()/mayhemMaxInt(1, targetCols))
	stepY := mayhemMaxInt(1, r.Dy()/mayhemMaxInt(1, targetRows))
	bright := 0
	cnt := 0
	for y := r.Min.Y; y < r.Max.Y; y += stepY {
		for x := r.Min.X; x < r.Max.X; x += stepX {
			if view.pixelLumaInline(x, y) >= threshold {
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

func insertionSortFloat64(s []float64) {
	for i := 1; i < len(s); i++ {
		v := s[i]
		j := i - 1
		for j >= 0 && s[j] > v {
			s[j+1] = s[j]
			j--
		}
		s[j+1] = v
	}
}
