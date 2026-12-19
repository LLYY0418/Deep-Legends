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

// TestT03_A4_UpgradeSheenStageMissingFallbackToAll 验证 A4 分轮缺失回退路径：
// 第 4 轮中 1996（升级：耀光）缺失于 Stages[4] 但存在于 All 时，仅用于展示 All 胜率/选取率/场次，
// 不伪造本轮排名（StageRank/StageTotal 为 0），标记 statSource="all"，且不参与 ★推荐竞选。
func TestT03_A4_UpgradeSheenStageMissingFallbackToAll(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      145,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			4: {
				2139: {Tier: "S", WinRate: 0.545, PickRate: 0.08, StageRank: 10, StageTotal: 110, Games: 2400},
				3116: {Tier: "A", WinRate: 0.520, PickRate: 0.06, StageRank: 28, StageTotal: 110, Games: 1800},
			},
		},
		All: map[int64]mayhemInGameAugmentStat{
			2139: {Tier: "S", WinRate: 0.540, PickRate: 0.08, StageRank: 12, StageTotal: 140, Games: 9000},
			3116: {Tier: "A", WinRate: 0.515, PickRate: 0.06, StageRank: 30, StageTotal: 140, Games: 7000},
			// 刻意设置更高的 All 胜率，验证回退卡绝不参与本轮 ★推荐竞选。
			1996: {Tier: "OP", WinRate: 0.612, PickRate: 0.045, StageRank: 3, StageTotal: 140, Games: 1520},
		},
		Styles: []MayhemStyle{},
	}
	settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}
	got := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2139},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 3116},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1996},
	}, 4, settings, hero, nil)

	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	// 槽 0/1 保持第 4 轮数据。
	if got[0].StageTotal != 110 || got[0].StatSource != "" || got[1].StageTotal != 110 || got[1].StatSource != "" {
		t.Fatalf("slot 0/1 must stay on stage 4 without fallback marker: %+v %+v", got[0], got[1])
	}
	// 槽 2（1996）回退 All 仅用于展示：胜率/选取率/场次取 All，本轮排名清零，标记 statSource="all"，不出推荐。
	c := got[2]
	if c.Name != "升级：耀光" {
		t.Fatalf("slot 2 name = %q, want 升级：耀光", c.Name)
	}
	if c.WinRate == nil || *c.WinRate != 0.612 {
		t.Fatalf("slot 2 winRate = %v, want 0.612", c.WinRate)
	}
	if c.PickRate == nil || *c.PickRate != 0.045 {
		t.Fatalf("slot 2 pickRate = %v, want 0.045", c.PickRate)
	}
	if c.Games != 1520 || c.Tier != "OP" {
		t.Fatalf("slot 2 games/tier = (%d, %q), want (1520, OP)", c.Games, c.Tier)
	}
	if c.StageRank != 0 || c.StageTotal != 0 {
		t.Fatalf("slot 2 stage rank must be 0 when falling back to All, got (%d, %d)", c.StageRank, c.StageTotal)
	}
	if c.StatSource != "all" {
		t.Fatalf("slot 2 statSource = %q, want \"all\"", c.StatSource)
	}
	if got[0].Recommended || got[1].Recommended || got[2].Recommended {
		t.Fatalf("fallback card must not participate in recommend and must suppress group ★: %+v", got)
	}
}

// TestT03_A5_StyleFitSixDigitItemIconCandidates 验证 A5 后端端到端候选链：
// 六位模式专用装备（如 126697 狂妄）复用 mayhem_item_icons.go 经 lookupMayhemStyleFit / cloneMayhemInGameCard 输出候选链，普通四位装备行为不变。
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
	sf := lookupMayhemStyleFit(1996, attached)
	if sf == nil || len(sf.ItemIcons) != 2 {
		t.Fatalf("lookupMayhemStyleFit(1996) = %+v, want 2 ItemIcons", sf)
	}
	if sf.ItemIcons[0].ID != 126697 || len(sf.ItemIcons[0].Sources) != 2 {
		t.Fatalf("six-digit item 126697 icons = %+v, want 2 candidates (LCU + ARAMKit)", sf.ItemIcons[0])
	}
	if sf.ItemIcons[0].Sources[0] != "/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6697_Hubris.png" {
		t.Fatalf("first candidate for 126697 = %q", sf.ItemIcons[0].Sources[0])
	}
	if sf.ItemIcons[1].ID != 3036 || len(sf.ItemIcons[1].Sources) != 2 {
		t.Fatalf("four-digit item 3036 icons = %+v, want 2 candidates (ARAMKit + DDragon)", sf.ItemIcons[1])
	}

	// 验证 cloneMayhemInGameCard 深拷贝 StyleFit.ItemIcons，修改副本不影响源切片。
	orig := MayhemOverlayInGameCard{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1996, StyleFit: sf}
	cloned := cloneMayhemInGameCard(orig)
	cloned.StyleFit.ItemIcons[0].Sources[0] = "/mutated"
	if orig.StyleFit.ItemIcons[0].Sources[0] == "/mutated" {
		t.Fatalf("cloneMayhemInGameCard did not deep-copy StyleFit.ItemIcons.Sources")
	}
}
