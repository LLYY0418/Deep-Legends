package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// mayhemComboInspectLimit 取英雄前 10 组双海克斯组合统计核心海克斯并筛选流派。
	mayhemComboInspectLimit = 10
	// mayhemCoreMinOccurrences 前 10 组组合中出现 >=3 次的海克斯判定为核心海克斯。
	mayhemCoreMinOccurrences = 3
	// mayhemStyleMinSample 样本少于 500 局的组合和出装档不参与排序，防止小样本噪声。
	mayhemStyleMinSample = 500
	// mayhemTopWinRateMinSample topWinRate 展示流派要求样本 >=10000 局，防止小样本冲顶。
	mayhemTopWinRateMinSample = 10000
	// mayhemStyleMaxAugments 单个流派展示与命名最多包含 3 个海克斯（核心在前，搭配在后）。
	mayhemStyleMaxAugments = 3
	// mayhemCandidatesLimit 对局页可供切换的候选流派上限。
	mayhemCandidatesLimit = 6
	// mayhemBayesPriorStrength 贝叶斯收缩先验强度 k=1000（以英雄整体胜率为先验，等效 1000 局先验样本）。
	// 500 局小样本会被明显拉向英雄均值（权重 1/3），而 20000 局以上组合权重超过 95%，
	// 在抑制小样本虚高的同时不会扭曲大样本下显著的胜率差。
	mayhemBayesPriorStrength = 1000.0
	// mayhemMaxBootsPerStyle 每个流派最多保留的真实鞋子推荐数量（已过滤 ARAMKit 合成占位 id=0）。
	mayhemMaxBootsPerStyle = 2
)

// MayhemAugmentRef 表示海克斯流派中引用的单个海克斯。
type MayhemAugmentRef struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`     // 已去末尾标点
	IconPath string `json:"iconPath"` // 沿用现有海克斯图标字段的取法
	Core     bool   `json:"core"`
}

// MayhemStyle 表示一个已组装完成的海克斯流派及其对应条件出装。
type MayhemStyle struct {
	Kind         string             `json:"kind"`     // "topWinRate" | "topGames" | "" (candidates 里为空)
	Name         string             `json:"name"`     // 小蜜蜂+牙仙子+回归基本功
	Augments     []MayhemAugmentRef `json:"augments"` // 核心在前，≤3
	WinRate      float64            `json:"winRate"`  // 0..1，原始胜率（展示用）
	Games        int                `json:"games"`
	CoreItems    []int              `json:"coreItems"`
	StarterItems []int              `json:"starterItems"`
	Boots        []int              `json:"boots"`
	// ItemIcons 为核心装、出门装、鞋子的图标候选链（R326 T22），按装备 ID 精确解析，缺省时前端隐藏图片。
	ItemIcons []MayhemItemIcon `json:"itemIcons,omitempty"`
}

// MayhemStylesResult 是 GET /api/mayhem/styles 的返回结构。
type MayhemStylesResult struct {
	ChampionID int           `json:"championId"`
	Patch      string        `json:"patch"`
	Styles     []MayhemStyle `json:"styles"`     // 0..2，顺序 topWinRate, topGames
	Candidates []MayhemStyle `json:"candidates"` // ≤6
}

// mayhemBayesianWinRate 对原始胜率做经验贝叶斯收缩，先验取英雄整体胜率。
func mayhemBayesianWinRate(rawWinRate float64, games int, priorWinRate float64, strength float64) float64 {
	if priorWinRate <= 0 || priorWinRate >= 1 {
		priorWinRate = 0.5
	}
	if games <= 0 {
		return priorWinRate
	}
	if strength <= 0 {
		return rawWinRate
	}
	n := float64(games)
	return (rawWinRate*n + priorWinRate*strength) / (n + strength)
}

// trimAugmentTrailingPunct 去掉海克斯名称末尾的中英文标点与空白（如「小蜜蜂！！！」→「小蜜蜂」），
// 不删除名称组成部分如右括号。
func trimAugmentTrailingPunct(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	cleaned := strings.TrimRightFunc(trimmed, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '!', '！', '.', '。', '?', '？', '~', '～', '…', ',', '，', ';', '；', ':', '：', '·', '、':
			return true
		default:
			return false
		}
	})
	if cleaned == "" {
		return trimmed
	}
	return cleaned
}

// mayhemAugmentIconPath 沿用现有 ARAMKit 资源与统一海克斯目录的图标取法，返回前端可直接加载的同源代理路径。
func mayhemAugmentIconPath(res aramkitResource, hasRes bool, fallback gameplayAugment, hasFallback bool) string {
	if hasRes && strings.HasPrefix(res.Icon, "assets/") && safeARAMKitPath(res.Icon) {
		if url := augmentIconURL("aramkit", "/"+res.Icon); url != "" {
			return url
		}
	}
	if hasFallback {
		if len(fallback.IconCandidates) > 0 && fallback.IconCandidates[0].URL != "" {
			return fallback.IconCandidates[0].URL
		}
		if url := augmentIconURL("", fallback.IconPath); url != "" {
			return url
		}
	}
	return ""
}

// resolveMayhemAugmentRef 解析单个海克斯的名称（已去末尾标点）和图标路径。
func resolveMayhemAugmentRef(id int, core bool, augments map[string]aramkitResource, fallback map[int]gameplayAugment) (MayhemAugmentRef, bool) {
	res, hasRes := augments[strconv.Itoa(id)]
	fb, hasFB := fallback[id]

	rawName := ""
	if hasRes && strings.TrimSpace(res.Name) != "" {
		rawName = res.Name
	} else if hasFB && !fb.Unknown && strings.TrimSpace(fb.Name) != "" {
		rawName = fb.Name
	}
	name := trimAugmentTrailingPunct(rawName)
	if name == "" {
		return MayhemAugmentRef{}, false
	}
	return MayhemAugmentRef{
		ID:       id,
		Name:     name,
		IconPath: mayhemAugmentIconPath(res, hasRes, fb, hasFB),
		Core:     core,
	}, true
}

// countCoreAugments 统计前 10 组组合中每个海克斯出现的次数，返回出现频次表和核心海克斯集合（>=3 次）。
func countCoreAugments(combos []aramkitRawCombo) (map[int]int, map[int]bool) {
	limit := min(len(combos), mayhemComboInspectLimit)
	freq := make(map[int]int, limit*2)
	for i := 0; i < limit; i++ {
		seen := make(map[int]bool, len(combos[i].AugmentIDs))
		for _, id := range combos[i].AugmentIDs {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			freq[id]++
		}
	}
	coreSet := make(map[int]bool)
	for id, count := range freq {
		if count >= mayhemCoreMinOccurrences {
			coreSet[id] = true
		}
	}
	return freq, coreSet
}

// hasEligibleMayhemCombo 快速判断该英雄是否存在至少一组满足核心海克斯与最小样本门槛的组合，
// 用于避免在无合格流派时白拉 4–8MB 的 single-augments 文件。
func hasEligibleMayhemCombo(combos []aramkitRawCombo) bool {
	_, coreSet := countCoreAugments(combos)
	if len(coreSet) == 0 {
		return false
	}
	limit := min(len(combos), mayhemComboInspectLimit)
	for i := 0; i < limit; i++ {
		c := combos[i]
		if c.SampleCount < mayhemStyleMinSample || !validARAMKitRates(c.aramkitStat) {
			continue
		}
		uniqueCount := 0
		hasCore := false
		seen := make(map[int]bool, len(c.AugmentIDs))
		for _, id := range c.AugmentIDs {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			uniqueCount++
			if coreSet[id] {
				hasCore = true
			}
		}
		if uniqueCount >= 2 && hasCore {
			return true
		}
	}
	return false
}

// extractMayhemBuildFromSingle 从 single-augments 中按核心海克斯选取最佳条件出装（核心装、出门装、鞋子）。
func extractMayhemBuildFromSingle(builds map[int]aramkitSingleAugmentBuild, coreIDs []int, priorWinRate float64) ([]int, []int, []int) {
	coreItems := []int{}
	starterItems := []int{}
	boots := []int{}
	if len(builds) == 0 || len(coreIDs) == 0 {
		return coreItems, starterItems, boots
	}

	var chosenBuild *aramkitSingleAugmentBuild
	for _, coreID := range coreIDs {
		if entry, ok := builds[coreID]; ok && len(entry.Archetypes) > 0 {
			copyEntry := entry
			chosenBuild = &copyEntry
			break
		}
	}
	if chosenBuild == nil {
		return coreItems, starterItems, boots
	}

	bestArch, ok := selectBestMayhemArchetype(chosenBuild.Archetypes, priorWinRate)
	if !ok {
		return coreItems, starterItems, boots
	}
	bestProfile, ok := selectBestMayhemProfile(bestArch.Profiles, priorWinRate)
	if !ok {
		return coreItems, starterItems, boots
	}

	for _, ref := range bestProfile.ItemSet {
		if ref.ID > 0 {
			coreItems = append(coreItems, ref.ID)
		}
	}

	// 出门装与鞋子取该 profile 下首个含有效数据的 route（ARAMKit routes 已按 rank 排序）。
	for _, route := range bestProfile.Routes {
		if len(starterItems) == 0 {
			for _, starter := range route.Starters {
				var ids []int
				for _, ref := range starter.Items {
					if ref.ID > 0 {
						ids = append(ids, ref.ID)
					}
				}
				if len(ids) > 0 {
					starterItems = ids
					break
				}
			}
		}
		if len(boots) == 0 {
			seenBoot := map[int]bool{}
			for _, boot := range route.Boots {
				// 过滤 ARAMKit 合成占位 id=0（无鞋子），只保留真实可购买鞋子装备 ID。
				if boot.Item.ID <= 0 || seenBoot[boot.Item.ID] {
					continue
				}
				seenBoot[boot.Item.ID] = true
				boots = append(boots, boot.Item.ID)
				if len(boots) >= mayhemMaxBootsPerStyle {
					break
				}
			}
		}
		if len(starterItems) > 0 && len(boots) > 0 {
			break
		}
	}
	return coreItems, starterItems, boots
}

func archetypeHasValidProfile(arch aramkitArchetype) bool {
	for _, p := range arch.Profiles {
		if len(p.ItemSet) > 0 && p.SampleCount > 0 && validARAMKitRates(p.aramkitStat) {
			return true
		}
	}
	return false
}

func selectBestMayhemArchetype(archetypes []aramkitArchetype, priorWinRate float64) (aramkitArchetype, bool) {
	pick := func(minSample int) (aramkitArchetype, bool) {
		var best aramkitArchetype
		bestShrunk := -1.0
		found := false
		for _, a := range archetypes {
			if a.SampleCount < minSample || !validARAMKitRates(a.aramkitStat) || !archetypeHasValidProfile(a) {
				continue
			}
			shrunk := mayhemBayesianWinRate(a.WinRate, a.SampleCount, priorWinRate, mayhemBayesPriorStrength)
			if !found || isBetterBuildCandidate(shrunk, a.SampleCount, a.Rank, bestShrunk, best.SampleCount, best.Rank) {
				best = a
				bestShrunk = shrunk
				found = true
			}
		}
		return best, found
	}
	if best, ok := pick(mayhemStyleMinSample); ok {
		return best, true
	}
	return pick(1)
}

func selectBestMayhemProfile(profiles []aramkitProfile, priorWinRate float64) (aramkitProfile, bool) {
	pick := func(minSample int) (aramkitProfile, bool) {
		var best aramkitProfile
		bestShrunk := -1.0
		found := false
		for _, p := range profiles {
			if len(p.ItemSet) == 0 || p.SampleCount < minSample || !validARAMKitRates(p.aramkitStat) {
				continue
			}
			shrunk := mayhemBayesianWinRate(p.WinRate, p.SampleCount, priorWinRate, mayhemBayesPriorStrength)
			if !found || isBetterBuildCandidate(shrunk, p.SampleCount, p.Rank, bestShrunk, best.SampleCount, best.Rank) {
				best = p
				bestShrunk = shrunk
				found = true
			}
		}
		return best, found
	}
	if best, ok := pick(mayhemStyleMinSample); ok {
		return best, true
	}
	return pick(1)
}

func isBetterBuildCandidate(shrunkA float64, gamesA, rankA int, shrunkB float64, gamesB, rankB int) bool {
	if shrunkA != shrunkB {
		return shrunkA > shrunkB
	}
	if gamesA != gamesB {
		return gamesA > gamesB
	}
	if rankA > 0 && rankB > 0 && rankA != rankB {
		return rankA < rankB
	}
	return false
}

type scoredMayhemStyle struct {
	comboKey string
	shrunk   float64
	style    MayhemStyle
}

func cloneMayhemStyle(st MayhemStyle, kind string) MayhemStyle {
	out := st
	out.Kind = kind
	out.Augments = append([]MayhemAugmentRef{}, st.Augments...)
	out.CoreItems = append([]int{}, st.CoreItems...)
	out.StarterItems = append([]int{}, st.StarterItems...)
	out.Boots = append([]int{}, st.Boots...)
	if st.ItemIcons != nil {
		out.ItemIcons = make([]MayhemItemIcon, len(st.ItemIcons))
		for i, icon := range st.ItemIcons {
			icon.Sources = append([]string{}, icon.Sources...)
			out.ItemIcons[i] = icon
		}
	}
	return out
}

func mayhemComboKey(ids []int) string {
	sorted := append([]int(nil), ids...)
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, id := range sorted {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, "+")
}

// assembleMayhemStyles 根据英雄原始组合、整体胜率先验、海克斯元数据与单海克斯条件出装组装最终流派结果。
// 纯函数设计，便于直接基于离线夹具做全面单元测试。
func assembleMayhemStyles(
	championID int,
	patch string,
	priorWinRate float64,
	combos []aramkitRawCombo,
	augments map[string]aramkitResource,
	fallbackAugments map[int]gameplayAugment,
	singleBuilds map[int]aramkitSingleAugmentBuild,
) MayhemStylesResult {
	result := MayhemStylesResult{
		ChampionID: championID,
		Patch:      patch,
		Styles:     []MayhemStyle{},
		Candidates: []MayhemStyle{},
	}

	freq, coreSet := countCoreAugments(combos)
	if len(coreSet) == 0 {
		return result
	}

	limit := min(len(combos), mayhemComboInspectLimit)
	byKey := make(map[string]scoredMayhemStyle, limit)

	for i := 0; i < limit; i++ {
		c := combos[i]
		if c.SampleCount < mayhemStyleMinSample || !validARAMKitRates(c.aramkitStat) {
			continue
		}
		// 组内海克斯去重，保持原始相对顺序。
		uniqueIDs := make([]int, 0, len(c.AugmentIDs))
		seen := make(map[int]bool, len(c.AugmentIDs))
		hasCore := false
		for _, id := range c.AugmentIDs {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			uniqueIDs = append(uniqueIDs, id)
			if coreSet[id] {
				hasCore = true
			}
		}
		if len(uniqueIDs) < 2 || !hasCore {
			continue
		}

		// 排序规则：核心海克斯在前，搭配海克斯在后；同为核心时按前 10 组出现次数降序，平手保留原顺序。
		sort.SliceStable(uniqueIDs, func(a, b int) bool {
			coreA, coreB := coreSet[uniqueIDs[a]], coreSet[uniqueIDs[b]]
			if coreA != coreB {
				return coreA
			}
			if freq[uniqueIDs[a]] != freq[uniqueIDs[b]] {
				return freq[uniqueIDs[a]] > freq[uniqueIDs[b]]
			}
			return false
		})
		if len(uniqueIDs) > mayhemStyleMaxAugments {
			uniqueIDs = uniqueIDs[:mayhemStyleMaxAugments]
		}

		refs := make([]MayhemAugmentRef, 0, len(uniqueIDs))
		names := make([]string, 0, len(uniqueIDs))
		coreIDs := make([]int, 0, len(uniqueIDs))
		validAll := true
		for _, id := range uniqueIDs {
			ref, ok := resolveMayhemAugmentRef(id, coreSet[id], augments, fallbackAugments)
			if !ok {
				validAll = false
				break
			}
			refs = append(refs, ref)
			names = append(names, ref.Name)
			if ref.Core {
				coreIDs = append(coreIDs, id)
			}
		}
		if !validAll {
			continue
		}

		coreItems, starterItems, boots := extractMayhemBuildFromSingle(singleBuilds, coreIDs, priorWinRate)
		shrunk := mayhemBayesianWinRate(c.WinRate, c.SampleCount, priorWinRate, mayhemBayesPriorStrength)
		key := mayhemComboKey(uniqueIDs)
		item := scoredMayhemStyle{
			comboKey: key,
			shrunk:   shrunk,
			style: MayhemStyle{
				Kind:         "",
				Name:         strings.Join(names, "+"),
				Augments:     refs,
				WinRate:      c.WinRate,
				Games:        c.SampleCount,
				CoreItems:    coreItems,
				StarterItems: starterItems,
				Boots:        boots,
			},
		}
		if prev, exists := byKey[key]; !exists || item.style.Games > prev.style.Games || (item.style.Games == prev.style.Games && item.shrunk > prev.shrunk) {
			byKey[key] = item
		}
	}

	if len(byKey) == 0 {
		return result
	}

	all := make([]scoredMayhemStyle, 0, len(byKey))
	for _, item := range byKey {
		all = append(all, item)
	}

	// 按收缩后胜率降序排列（平手按场次降序、原始胜率降序、名称字典序、组合键兜底保证确定性）。
	sort.Slice(all, func(i, j int) bool {
		if all[i].shrunk != all[j].shrunk {
			return all[i].shrunk > all[j].shrunk
		}
		if all[i].style.Games != all[j].style.Games {
			return all[i].style.Games > all[j].style.Games
		}
		if all[i].style.WinRate != all[j].style.WinRate {
			return all[i].style.WinRate > all[j].style.WinRate
		}
		if all[i].style.Name != all[j].style.Name {
			return all[i].style.Name < all[j].style.Name
		}
		return all[i].comboKey < all[j].comboKey
	})

	candLimit := min(len(all), mayhemCandidatesLimit)
	result.Candidates = make([]MayhemStyle, 0, candLimit)
	for i := 0; i < candLimit; i++ {
		result.Candidates = append(result.Candidates, cloneMayhemStyle(all[i].style, ""))
	}

	// topWinRate：仅从样本 >=10000 局的合格组合中取收缩胜率最高者；无达标组合时不硬凑。
	topWinRateKey := ""
	for _, item := range all {
		if item.style.Games >= mayhemTopWinRateMinSample {
			topWinRateKey = item.comboKey
			result.Styles = append(result.Styles, cloneMayhemStyle(item.style, "topWinRate"))
			break
		}
	}

	// topGames：按场次降序（平手按收缩胜率降序、原始胜率降序、名称字典序、组合键兜底）取最高者；若与 topWinRate 同一组合，则顺延到第二。
	byGames := append([]scoredMayhemStyle(nil), all...)
	sort.Slice(byGames, func(i, j int) bool {
		if byGames[i].style.Games != byGames[j].style.Games {
			return byGames[i].style.Games > byGames[j].style.Games
		}
		if byGames[i].shrunk != byGames[j].shrunk {
			return byGames[i].shrunk > byGames[j].shrunk
		}
		if byGames[i].style.WinRate != byGames[j].style.WinRate {
			return byGames[i].style.WinRate > byGames[j].style.WinRate
		}
		if byGames[i].style.Name != byGames[j].style.Name {
			return byGames[i].style.Name < byGames[j].style.Name
		}
		return byGames[i].comboKey < byGames[j].comboKey
	})
	for _, item := range byGames {
		if topWinRateKey != "" && item.comboKey == topWinRateKey {
			continue
		}
		result.Styles = append(result.Styles, cloneMayhemStyle(item.style, "topGames"))
		break
	}

	return result
}

func firstNRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for idx := range s {
		if count == n {
			return s[:idx]
		}
		count++
	}
	return s
}

// mayhemItemSetTitle 生成游戏商店装备方案标题，不加 DL 前缀。
// 规则：
// 1. 完整格式「组合名 58.8%」（胜率保留 1 位小数）；
// 2. 超过 maxRunes 时先去掉胜率；
// 3. 仍超过时只截短最后一个海克斯名并在末尾加「…」，绝不截断前两个海克斯名。
func mayhemItemSetTitle(st MayhemStyle, maxRunes int) string {
	base := strings.TrimSpace(st.Name)
	if base == "" && len(st.Augments) > 0 {
		limit := min(len(st.Augments), mayhemStyleMaxAugments)
		names := make([]string, 0, limit)
		for i := 0; i < limit; i++ {
			if cleaned := trimAugmentTrailingPunct(st.Augments[i].Name); cleaned != "" {
				names = append(names, cleaned)
			}
		}
		base = strings.Join(names, "+")
	}
	if base == "" {
		return ""
	}

	full := base
	if st.WinRate > 0 && st.WinRate <= 1 {
		full = fmt.Sprintf("%s %.1f%%", base, st.WinRate*100)
	}
	if maxRunes <= 0 || utf8.RuneCountInString(full) <= maxRunes {
		return full
	}
	if utf8.RuneCountInString(base) <= maxRunes {
		return base
	}

	const ellipsis = "…"
	rawParts := strings.Split(base, "+")
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) <= 1 {
		if maxRunes <= 1 {
			return ellipsis
		}
		return firstNRunes(base, maxRunes-1) + ellipsis
	}

	head := strings.Join(parts[:len(parts)-1], "+")
	prefix := head + "+"
	avail := maxRunes - utf8.RuneCountInString(prefix)
	if avail >= 2 {
		return prefix + firstNRunes(parts[len(parts)-1], avail-1) + ellipsis
	}
	if avail == 1 {
		return prefix + ellipsis
	}
	// 当 maxRunes 极小、连前几个海克斯名都放不下时，仍遵守「不截前两个」原则，保留前缀并附加省略号。
	return head + ellipsis
}

// loadMayhemStyles 按需拉取单个英雄的 ARAMKit 组合与单海克斯出装数据，组装海克斯流派。
func (p *championProvider) loadMayhemStyles(ctx context.Context, championID int) (MayhemStylesResult, error) {
	if championID <= 0 {
		return MayhemStylesResult{}, fmt.Errorf("invalid championId: %d", championID)
	}
	c := p.aramkitClient()
	v, err := c.current(ctx)
	if err != nil {
		return MayhemStylesResult{}, err
	}
	augments, err := p.loadARAMKitAugmentResources(ctx, v)
	if err != nil {
		return MayhemStylesResult{}, err
	}
	rawDetail, err := p.loadARAMKitRawDetail(ctx, v, championID)
	if err != nil {
		return MayhemStylesResult{}, err
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}

	// 仅当存在合格组合时才按需拉取该英雄 4–8MB 的 single-augments 文件。
	var singleBuilds map[int]aramkitSingleAugmentBuild
	if hasEligibleMayhemCombo(rawDetail.AugmentCombinations) {
		singleBuilds, err = p.loadARAMKitSingleAugments(ctx, v, championID)
		if err != nil {
			return MayhemStylesResult{}, err
		}
	}

	fallbackIndex := gameplayAugmentIndexAll(p.unifiedAugmentCatalog(nil))
	result := assembleMayhemStyles(
		championID,
		patch,
		rawDetail.Champion.Stats.WinRate,
		rawDetail.AugmentCombinations,
		augments,
		fallbackIndex,
		singleBuilds,
	)
	if len(result.Styles) == 0 && len(result.Candidates) == 0 {
		return result, nil
	}
	// R326 T22：装备图标按同版 ARAMKit 资源与已缓存的 Data Dragon 目录精确解析；目录加载失败只记诊断，不影响流派本身。
	itemRes, itemErr := p.loadARAMKitItemResources(ctx, v)
	if itemErr != nil {
		p.aramkitClient().diagnostic("mayhem_item_icons_unavailable", map[string]any{"reason": "aramkit-items-failed"})
	}
	var itemIDs []int
	for _, group := range [][]MayhemStyle{result.Styles, result.Candidates} {
		for _, st := range group {
			itemIDs = append(itemIDs, mayhemStyleItemIDs(st)...)
		}
	}
	src := mayhemItemIconSources{aramkit: itemRes, ddragon: p.cachedDDragonItemPaths(itemIDs)}
	result.Styles = attachMayhemItemIcons(result.Styles, src)
	result.Candidates = attachMayhemItemIcons(result.Candidates, src)
	return result, nil
}

// handleMayhemStyles 处理 GET /api/mayhem/styles?championId=145。
// 参数非法返回 400；上游失败沿用现有 ARAMKit 接口的 writeChampionResponse 错误返回方式。
func (a *app) handleMayhemStyles(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.URL.Query().Get("championId"))
	championID, err := strconv.Atoi(rawID)
	if err != nil || championID <= 0 || championID > 100000 {
		http.Error(w, "invalid championId", http.StatusBadRequest)
		return
	}
	result, err := a.championDataProvider().loadMayhemStyles(r.Context(), championID)
	writeChampionResponse(w, result, err)
}
