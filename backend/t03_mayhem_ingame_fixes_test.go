package main

import "testing"

// TestT03_A8_MissingAugmentsMergedIntoCatalogAndMatcher 验证 A8：
// mayhem_augments_20261023.json 中缺失于 augment_catalog_20260924.json 的 38 个海克斯
// （包含 3116 将他们放倒倒倒、3055 终极循环往复、3170 重型）均可在目录、名称兜底表及 OCR 名称匹配中解析。
func TestT03_A8_MissingAugmentsMergedIntoCatalogAndMatcher(t *testing.T) {
	targets := []struct {
		id     int64
		name   string
		rarity string
	}{
		{id: 3116, name: "将他们放倒倒倒", rarity: MayhemRarityGold},
		{id: 3055, name: "终极循环往复", rarity: MayhemRaritySilver},
		{id: 3170, name: "重型", rarity: MayhemRarityGold},
	}

	// 1. 局内内置名称兜底表必须包含 3116/3055/3170。
	names := bundledMayhemAugmentNames()
	for _, tc := range targets {
		got := names[tc.id]
		if got != tc.name {
			t.Fatalf("bundledMayhemAugmentNames()[%d] = %q, want %q", tc.id, got, tc.name)
		}
	}

	// 2. 统一目录（无网络/无 LCU）必须合并这些海克斯的名称、稀有度与图标候选。
	provider := newChampionProvider()
	unified := gameplayAugmentIndexAll(provider.unifiedAugmentCatalog(nil))
	for _, tc := range targets {
		row, ok := unified[int(tc.id)]
		if !ok {
			t.Fatalf("unifiedAugmentCatalog missing id %d", tc.id)
		}
		if row.Name != tc.name {
			t.Fatalf("unifiedAugmentCatalog[%d].Name = %q, want %q", tc.id, row.Name, tc.name)
		}
		if NormalizeMayhemRarity(row.Rarity) != tc.rarity {
			t.Fatalf("unifiedAugmentCatalog[%d].Rarity = %q, want %q", tc.id, row.Rarity, tc.rarity)
		}
	}

	// 3. 识别器内置词典（即使无图标模板）必须支持按名字精确解析 3116/3055/3170。
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	for _, tc := range targets {
		best, margin, sim := matcher.MatchOCRText(tc.name, MayhemRarityUnknown, nil)
		if best.AugmentID != tc.id || sim < 0.99 || margin <= 0 {
			t.Fatalf("MatchOCRText(%q) = (id=%d, name=%q, sim=%.3f, margin=%.3f), want id=%d",
				tc.name, best.AugmentID, best.Name, sim, margin, tc.id)
		}
	}
}

// TestT03_A4_UpgradeSheenNameNormalizationAndMatch 验证 A4 名称匹配路径：
// 喂入全角冒号、半角冒号、无冒号、空格分隔变体时，均精确命中 1996（升级：耀光），不误映射到无统计的升级类 ID。
func TestT03_A4_UpgradeSheenNameNormalizationAndMatch(t *testing.T) {
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	inputs := []string{
		"升级：耀光",
		"升级:耀光",
		"升级耀光",
		"升级 耀光",
	}
	for _, raw := range inputs {
		if got := NormalizeMayhemAugmentName(raw); got != "升级耀光" {
			t.Fatalf("NormalizeMayhemAugmentName(%q) = %q, want %q", raw, got, "升级耀光")
		}
		best, margin, sim := matcher.MatchOCRText(raw, MayhemRarityGold, nil)
		if best.AugmentID != 1996 || sim < 0.99 || margin <= 0 {
			t.Fatalf("MatchOCRText(%q, gold) = (id=%d, name=%q, sim=%.3f, margin=%.3f), want id=1996",
				raw, best.AugmentID, best.Name, sim, margin)
		}
		// 不限稀有度兜底同样应命中 1996。
		bestAny, _, simAny := matcher.MatchOCRText(raw, MayhemRarityUnknown, nil)
		if bestAny.AugmentID != 1996 || simAny < 0.99 {
			t.Fatalf("MatchOCRText(%q, unknown) = (id=%d, sim=%.3f), want id=1996", raw, bestAny.AugmentID, simAny)
		}
	}
}

// TestT03_A5_StyleFitSixDigitItemIconCandidates 验证 A5 后端候选提取：
// 六位模式专用装备（如 126697 狂妄）复用 mayhem_item_icons.go 生成 LCU/ARAMKit 候选链，普通四位装备行为不变。
func TestT03_A5_StyleFitSixDigitItemIconCandidates(t *testing.T) {
	styles := []MayhemStyle{
		{
			Kind:      "topWinRate",
			Name:      "穿甲爆发",
			CoreItems: []int{126697, 3036},
			Augments:  []MayhemAugmentRef{{ID: 1996, Core: true}},
		},
	}
	src := mayhemItemIconSources{
		lcu: map[int]string{
			126697: "/lol-game-data/assets/ASSETS/Items/Icons2D/6697_Hubris.png",
		},
		aramkit: map[string]aramkitResource{
			"126697": {Name: "狂妄", Icon: "assets/items/126697.png"},
			"3036":   {Name: "多米尼克领主的致意", Icon: "assets/items/3036.png"},
		},
		ddragon: map[int]string{
			3036: "/cdn/16.21.1/img/item/3036.png",
		},
	}
	attached := attachMayhemItemIcons(styles, src)
	icons := resolveMayhemStyleFitItemIcons([]int{126697, 3036}, &attached[0])
	if len(icons) != 2 {
		t.Fatalf("len(icons) = %d, want 2", len(icons))
	}
	if icons[0].ID != 126697 || len(icons[0].Sources) != 2 {
		t.Fatalf("six-digit item 126697 icons = %+v, want 2 candidates (LCU + ARAMKit)", icons[0])
	}
	if icons[0].Sources[0] != "/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6697_Hubris.png" {
		t.Fatalf("first candidate for 126697 = %q", icons[0].Sources[0])
	}
	if icons[1].ID != 3036 || len(icons[1].Sources) != 2 {
		t.Fatalf("four-digit item 3036 icons = %+v, want 2 candidates (ARAMKit + DDragon)", icons[1])
	}
}
