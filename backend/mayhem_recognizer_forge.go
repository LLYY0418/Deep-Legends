package main

import (
	"image"
	"strings"
)

// R328 T47：属性锻造器（Stat Anvil / 属性碎片）三选一页面与海克斯选卡页的多层区分逻辑。
// 实测属性锻造器卡片与白银海克斯共用银白外框、深青黑底与浅青剪影模具，不可靠边框/图标色调粗暴排除白银海克斯；
// 因此采用「卡名碎片关键词 -> 副标签「属性锻造器」OCR -> 三格全出海克斯词典 -> 无 OCR 统一单胶囊视觉兜底」四层协同判别。

var (
	// mayhemForgeTitleKeywords 在仓库 261 个海斗海克斯与 242 个三语海克斯池（共 987 个名称）中经全量核验零碰撞。
	mayhemForgeTitleKeywords = []string{
		"碎片",
		"锻造器",
		"造器",
		"锻造",
		"铁砧",
		"鍛造器",
		"鍛造",
		"鐵砧",
		"statanvil",
		"anvil",
		"statshard",
		"shard",
	}

	// mayhemForgeExactStatTitles 覆盖 OCR 完整漏掉末尾「碎片」二字时的纯属性名；
	// 严禁收录「力量」（撞 3171 力量）与「属性」（撞 1404 属性！）。
	mayhemForgeExactStatTitles = map[string]struct{}{
		"法术强度":    {},
		"攻击速度":    {},
		"技能急速":    {},
		"生命值":     {},
		"魔法抗性":    {},
		"魔抗":      {},
		"护甲":      {},
		"攻击力":     {},
		"移动速度":    {},
		"暴击几率":    {},
		"穿甲":      {},
		"护甲穿透":    {},
		"法术穿透":    {},
		"生命偷取":    {},
		"全能吸血":    {},
		"治疗和护盾强度": {},
		"韧性":      {},
		"适应之力":    {},
		"坚不可摧":    {},
		"双抗":      {},
	}

	// mayhemForgeSubTagKeywords 专用于标题正下方小标签（如「属性锻造器」），与海克斯分类标签（功能/综合/伤害/防御/辅助/任务等）完全正交。
	mayhemForgeSubTagKeywords = []string{
		"属性锻造",
		"锻造器",
		"造器",
		"锻造",
		"铁砧",
		"屬性鍛造",
		"鍛造器",
		"鍛造",
		"鐵砧",
		"statanvil",
		"anvil",
		"forge",
	}
)

// IsMayhemForgeTitleText 判断卡片主标题 OCR 文本是否为属性锻造器碎片卡名或锻造器词条。
func IsMayhemForgeTitleText(raw string) bool {
	norm := NormalizeMayhemAugmentName(raw)
	if norm == "" {
		return false
	}
	for _, kw := range mayhemForgeTitleKeywords {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	// 抗 OCR 漏掉末尾「片」字（如「力量碎」「法术强度碎」），全量海克斯池无以「碎」结尾的 >=3 字词条。
	if strings.HasSuffix(norm, "碎") && len([]rune(norm)) >= 3 {
		return true
	}
	_, exactStat := mayhemForgeExactStatTitles[norm]
	return exactStat
}

// IsMayhemForgeSubTagText 判断卡片标题下方小标签 ROI 的 OCR 文本是否为「属性锻造器」类标签。
func IsMayhemForgeSubTagText(raw string) bool {
	norm := NormalizeMayhemAugmentName(raw)
	if norm == "" {
		return false
	}
	for _, kw := range mayhemForgeSubTagKeywords {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

// mayhemSlotPageSignal 汇总单槽在本帧识别后产出的脱敏页面分类信号（不含任何 OCR 文本原文或像素）。
type mayhemSlotPageSignal struct {
	Evaluated        bool
	TooltipBlocked   bool
	Ready            bool
	TitleVerified    bool    // 经 OCR 或标题指纹缓存确认的真实海克斯
	ForgeTitleHit    bool    // 标题 OCR 命中碎片/锻造器关键词
	OCRNonEmpty      bool    // 标题 OCR 读出非空文字
	BinarizedTried   bool    // 本槽是否已无报错完成过二值化 OCR（用于防线 4a 防单帧二值化限额误杀）
	IconBestScore    float64 // 全池最高图标 ZNCC 得分
	HasIconBestScore bool
}

// MayhemPageClassification 描述单帧整页分类结果（augment 或 forge）及脱敏归因。
type MayhemPageClassification struct {
	Page                  string
	Reason                string
	ForgeTitleHits        int
	SubTagHit             bool
	SubTagCheckedNonForge bool
	OCRNonEmptyCount      int
	ReadyCount            int
	ExtraOCRCalls         int
	SubTagProbe3aCalls    int // 防线 3a 主动副标签探测本次实际发起的 OCR 调用数
}

type mayhemPageClassifyInput struct {
	View                 MayhemPixelView
	Gate                 MayhemGateResult
	Rarity               string
	CatalogLoaded        bool
	AlreadyVerifiedAug   bool // 当前活跃轮此前已通过副标签非锻造核验，避免后续帧重复 OCR 与防线 4a 误杀
	DisableSubTagProbe3a bool // 达到本轮副标签探测上限、处于节流冷却或超出单帧 OCR 预算时跳过防线 3a
	SubTagProbe3aLimit   int  // 若 > 0，限制本帧防线 3a 最多探测的槽数（默认最多 2 槽）
	OCR                  MayhemTitleOCR
	Matcher              *MayhemCatalogMatcher
	Slots                [4]mayhemSlotPageSignal
}

// mayhemSubTagVisibleAndBright 判断槽位副标签区域是否完整落在截屏视图内且存在亮色胶囊标签（排除旧裁剪夹具与暗底合成帧）。
func mayhemSubTagVisibleAndBright(view MayhemPixelView, rect image.Rectangle) bool {
	if view.Empty() || rect.Empty() {
		return false
	}
	r := rect.Intersect(view.Bounds)
	if r.Dx() < 20 || r.Dy() < 6 {
		return false
	}
	return analyzeMayhemOCRTitleStats(view, r).hasBright
}

// mayhemProbeSlotSubTagForgeOCR 对单槽标题下方小标签 ROI 调用原图 OCR，检测是否写有「属性锻造器」等锻造器标识。
// 副标签为浅灰实心底配深黑字，走原图放大通道（RecognizeTitle）即可保持最佳可读性，不走暗底亮字二值化。
func mayhemProbeSlotSubTagForgeOCR(view MayhemPixelView, slot MayhemCardLayout, ocr MayhemTitleOCR) (hit bool, nonEmpty bool, calls int) {
	if ocr == nil || !ocr.Available() || !mayhemSubTagVisibleAndBright(view, slot.SubTagRect) {
		return false, false, 0
	}
	out, err := ocr.RecognizeTitle(view, slot.SubTagRect)
	if err != nil || strings.TrimSpace(out.Text) == "" {
		return false, false, 1
	}
	return IsMayhemForgeSubTagText(out.Text), true, 1
}

// mayhemHasUniformSilverForgeSubTags 作为无 OCR 环境（例如未安装 WinRT 中文语言包）的视觉兜底：
// 校验全部槽位的副标签均为宽度匹配的连续单胶囊（5 字「属性锻造器」占卡宽 ~21%、无双标签断缝）且各槽标签缩略图两两高度一致。
func mayhemHasUniformSilverForgeSubTags(view MayhemPixelView, layout MayhemPanelLayout, slots [4]mayhemSlotPageSignal) bool {
	n := layout.CardCount
	if n < 3 || n > len(layout.Slots) || view.Empty() {
		return false
	}
	var thumbs [4][128]uint8
	for i := 0; i < n; i++ {
		if slots[i].TooltipBlocked {
			return false
		}
		card := layout.Slots[i].CardRect
		sr := layout.Slots[i].SubTagRect.Intersect(view.Bounds)
		cw := float64(card.Dx())
		if cw <= 0 || sr.Dx() < 20 || sr.Dy() < 6 {
			return false
		}
		// 统计亮底胶囊的水平列投影，校验宽占比与单段连续性（双标签海克斯如「伤害 任务」中间存在明显暗缝）。
		w := sr.Dx()
		minX, maxX := sr.Max.X, sr.Min.X
		var active [1024]bool
		if w > len(active) {
			w = len(active)
		}
		for dx := 0; dx < w; dx++ {
			x := sr.Min.X + dx
			brightCnt := 0
			for y := sr.Min.Y; y < sr.Max.Y; y++ {
				if view.pixelLumaInline(x, y) > 95.0 {
					brightCnt++
				}
			}
			if brightCnt >= 2 {
				active[dx] = true
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
			}
		}
		if maxX < minX {
			return false
		}
		spanPx := maxX - minX + 1
		widthFrac := float64(spanPx) / cw
		if widthFrac < 0.15 || widthFrac > 0.30 {
			return false
		}
		maxInnerGap := 0
		curGap := 0
		for x := minX; x <= maxX; x++ {
			dx := x - sr.Min.X
			if dx >= 0 && dx < w && !active[dx] {
				curGap++
				if curGap > maxInnerGap {
					maxInnerGap = curGap
				}
			} else {
				curGap = 0
			}
		}
		// 连续单胶囊允许抗锯齿产生至多 2px 或跨度 1/16 的极窄断口；双标签海克斯断缝实测 >=5px（>10% 跨度）。
		maxAllowedGap := mayhemMaxInt(2, spanPx/16)
		if maxInnerGap > maxAllowedGap {
			return false
		}
		thumb, ok := extractMayhemTitleThumb16x8(view, sr)
		if !ok {
			return false
		}
		thumbs[i] = thumb
	}
	// 所有槽位均为相同的「属性锻造器」胶囊，两两 16x8 缩略图 MAD 极小（实测 0.18~1.74）。
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if thumbMAD128(&thumbs[i], &thumbs[j]) > 6.0 {
				return false
			}
		}
	}
	return true
}

// classifyMayhemPage 基于四层信号综合判定当前通过门禁的面板为海克斯页（augment）还是属性锻造器页（forge）。
// 仅在多源一致或明确语义信号命中时判 forge，保证真实白银/黄金/棱彩海克斯零误杀。
func classifyMayhemPage(in mayhemPageClassifyInput) MayhemPageClassification {
	n := in.Gate.CardCount
	if n < 3 || n > 4 {
		return MayhemPageClassification{Page: MayhemPageAugment}
	}

	var (
		readyCount          int
		titleVerifiedCount  int
		forgeTitleHits      int
		ocrNonEmptyCount    int
		ocrNonEmptyUnknowns int
		binarizedTriedCount int
		evaluatedStable     int
		tooltipBlockedCount int
		minIconBestScore    = 2.0
		hasAnyIconScore     bool
	)
	for i := 0; i < n; i++ {
		s := in.Slots[i]
		if s.TooltipBlocked {
			tooltipBlockedCount++
		}
		if s.Evaluated {
			evaluatedStable++
		}
		if s.Ready {
			readyCount++
			if s.TitleVerified {
				titleVerifiedCount++
			}
		}
		if s.ForgeTitleHit {
			forgeTitleHits++
		}
		if s.OCRNonEmpty {
			ocrNonEmptyCount++
			if !s.Ready {
				ocrNonEmptyUnknowns++
			}
		}
		if s.BinarizedTried {
			binarizedTriedCount++
		}
		if s.HasIconBestScore {
			hasAnyIconScore = true
			if s.IconBestScore < minIconBestScore {
				minIconBestScore = s.IconBestScore
			}
		}
	}

	res := MayhemPageClassification{
		Page:             MayhemPageAugment,
		ForgeTitleHits:   forgeTitleHits,
		OCRNonEmptyCount: ocrNonEmptyCount,
		ReadyCount:       readyCount,
	}

	ocrAvailable := in.OCR != nil && in.OCR.Available()
	// 优先选中间卡（slot 1）做副标签探测，其次 0、2、3。
	slotProbeOrder := [4]int{1, 0, 2, 3}

	// 防线 1：>=2 槽主标题 OCR 明确命中碎片/锻造器关键词（对标 hexvv Or()），一票否决整页（即使另一槽图标撞图）。
	if forgeTitleHits >= 2 {
		res.Page = MayhemPageForge
		res.Reason = "title_keyword"
		return res
	}

	// 防线 2：单槽主标题命中碎片/锻造器关键词且无任何标题确认的真实海克斯。
	if forgeTitleHits == 1 && titleVerifiedCount == 0 {
		if readyCount == 0 {
			res.Page = MayhemPageForge
			res.Reason = "title_keyword"
			return res
		}
		// 存在纯图标命中的槽位（可能是碎片图标与白银海克斯撞图）：主动抽检副标签或该槽主标题裁决。
		if ocrAvailable {
			for _, idx := range slotProbeOrder {
				if idx >= n || in.Slots[idx].TooltipBlocked {
					continue
				}
				hit, _, calls := mayhemProbeSlotSubTagForgeOCR(in.View, in.Gate.Layout.Slots[idx], in.OCR)
				res.ExtraOCRCalls += calls
				if hit {
					res.Page = MayhemPageForge
					res.SubTagHit = true
					res.Reason = "title_and_subtag"
					return res
				}
				if calls > 0 {
					break
				}
			}
			// 若副标签不可见或未命中，再对一个纯图标命中的未遮挡槽补跑主标题 OCR 复核。
			for idx := 0; idx < n; idx++ {
				if !in.Slots[idx].Ready || in.Slots[idx].TitleVerified || in.Slots[idx].TooltipBlocked {
					continue
				}
				out, err := in.OCR.RecognizeTitle(in.View, in.Gate.Layout.Slots[idx].TitleRect)
				res.ExtraOCRCalls++
				if err == nil && strings.TrimSpace(out.Text) != "" {
					res.OCRNonEmptyCount++
					if IsMayhemForgeTitleText(out.Text) {
						res.ForgeTitleHits++
						res.Page = MayhemPageForge
						res.Reason = "title_keyword"
						return res
					}
					if in.Matcher != nil {
						_, margin, textSim := in.Matcher.MatchOCRText(out.Text, in.Rarity, nil)
						if textSim < in.Matcher.cfg.OCRGlobalMinSim || (margin < in.Matcher.cfg.OCRMinMargin && textSim < 0.92) {
							// 另一槽也读出了不在海克斯词典中的标题，结合已有碎片命中判定为锻造器页。
							res.Page = MayhemPageForge
							res.Reason = "title_keyword"
							return res
						}
					}
				}
				break
			}
		}
	}

	// 防线 3：副标签「属性锻造器」OCR 主动探测。
	// - 3a：当前无任何槽匹配海克斯且 >=2 槽已停稳（覆盖不带「碎片」字样的新锻造器或标题 OCR 错字），受轮次上限、节流间隔与单帧预算约束；
	// - 3b：白银边框且全靠纯图标命中（尚无任何标题确认且本轮未做过副标签核验），单槽 1 次轻探防止白银锻造器全图标撞图。
	if ocrAvailable && titleVerifiedCount == 0 {
		needSubTagProbe := false
		probeReason := "subtag_ocr"
		maxProbes := 1
		if readyCount == 0 && evaluatedStable >= 2 {
			if !in.AlreadyVerifiedAug && !in.DisableSubTagProbe3a {
				needSubTagProbe = true
				probeReason = "subtag_ocr"
				maxProbes = 2
				if in.SubTagProbe3aLimit > 0 && in.SubTagProbe3aLimit < maxProbes {
					maxProbes = in.SubTagProbe3aLimit
				}
			}
		} else if in.Rarity == MayhemRaritySilver && readyCount > 0 && !in.AlreadyVerifiedAug {
			needSubTagProbe = true
			probeReason = "silver_subtag_ocr"
			maxProbes = 1
		}
		if needSubTagProbe {
			probed := 0
			anyNonEmptyNonForge := false
			for _, idx := range slotProbeOrder {
				if probed >= maxProbes {
					break
				}
				if idx >= n || in.Slots[idx].TooltipBlocked {
					continue
				}
				hit, nonEmpty, calls := mayhemProbeSlotSubTagForgeOCR(in.View, in.Gate.Layout.Slots[idx], in.OCR)
				if calls == 0 {
					continue
				}
				probed++
				res.ExtraOCRCalls += calls
				if probeReason == "subtag_ocr" {
					res.SubTagProbe3aCalls += calls
				}
				if hit {
					res.Page = MayhemPageForge
					res.SubTagHit = true
					res.Reason = probeReason
					return res
				}
				if nonEmpty {
					anyNonEmptyNonForge = true
					// 已明确读出非锻造器分类标签（如「功能/综合/伤害」），无需继续多探。
					break
				}
			}
			if anyNonEmptyNonForge {
				res.SubTagCheckedNonForge = true
			}
		}
	}

	// 防线 4a：有词典且全部槽停稳无遮挡、未通过副标签确认非锻造器、在支持二值化 OCR 环境下全部槽均已无报错尝试过二值化，
	// 且 OCR 均读出有效非空文字但三格均不在海克斯词典中 -> 整页判为非海克斯/锻造器页不出叠加层。
	_, ocrSupportsBinarized := in.OCR.(MayhemBinarizedTitleOCR)
	allBinarizedReadyFor4a := !ocrSupportsBinarized || binarizedTriedCount == n
	if in.CatalogLoaded && readyCount == 0 && evaluatedStable == n && tooltipBlockedCount == 0 && ocrNonEmptyUnknowns == n &&
		!res.SubTagCheckedNonForge && !in.AlreadyVerifiedAug && allBinarizedReadyFor4a {
		res.Page = MayhemPageForge
		res.Reason = "all_slots_out_of_catalog"
		return res
	}

	// 防线 4b：无 OCR 环境（未装语言包）下的白银锻造器视觉兜底：
	// 须同时满足有词典、白银边框、全槽停稳无命中、至少 1 槽图标不在海克斯模板池（<0.78）且全部槽具备一致的连续 5 字单胶囊副标签。
	if !ocrAvailable && in.CatalogLoaded && in.Rarity == MayhemRaritySilver &&
		readyCount == 0 && evaluatedStable == n && tooltipBlockedCount == 0 &&
		hasAnyIconScore && minIconBestScore < 0.78 &&
		mayhemHasUniformSilverForgeSubTags(in.View, in.Gate.Layout, in.Slots) {
		res.Page = MayhemPageForge
		res.Reason = "silver_uniform_subtag_no_match"
		return res
	}

	return res
}
