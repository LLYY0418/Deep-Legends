package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

func spellTimerIntPtr(v int) *int {
	return &v
}

// buildR352TestCatalog 构造基于 16.24.1 召唤师峡谷样本价的内联目录（绝不依赖外部文件）。
func buildR352TestCatalog() *spellTimerHasteCatalog {
	items := []spellTimerItemCatalogEntry{
		{ID: 1001, Name: "速度之靴", Description: "", PriceTotal: spellTimerIntPtr(300)},
		{ID: 1036, Name: "长剑", Description: "", PriceTotal: spellTimerIntPtr(350)},
		{ID: 1055, Name: "多兰之刃", Description: "", PriceTotal: spellTimerIntPtr(450)},
		{ID: 1082, Name: "黑暗封印", Description: "", PriceTotal: spellTimerIntPtr(350), MaxStacks: spellTimerIntPtr(1)},
		{ID: 2003, Name: "生命药水", Description: "", PriceTotal: spellTimerIntPtr(50), MaxStacks: spellTimerIntPtr(5)},
		{ID: 2010, Name: "永恒意志饼干", Description: "", PriceTotal: spellTimerIntPtr(50), MaxStacks: spellTimerIntPtr(10)},
		{ID: 2031, Name: "复用型药水", Description: "", PriceTotal: spellTimerIntPtr(150), MaxStacks: spellTimerIntPtr(1)},
		{ID: 2055, Name: "控制守卫", Description: "", PriceTotal: spellTimerIntPtr(75), MaxStacks: spellTimerIntPtr(2)},
		{ID: 2141, Name: "卡帕汁", Description: "", PriceTotal: spellTimerIntPtr(300), MaxStacks: spellTimerIntPtr(40)},
		{ID: 3006, Name: "狂战士胫甲", Description: "", PriceTotal: spellTimerIntPtr(1100), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3041, Name: "梅贾的窃魂卷", Description: "", PriceTotal: spellTimerIntPtr(1500), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3118, Name: "残疫", Description: "<stats>+15 技能急速</stats>提供 20 终极技能急速", PriceTotal: spellTimerIntPtr(2700), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3134, Name: "锯齿短匕", Description: "<stats>+10 穿甲</stats>", PriceTotal: spellTimerIntPtr(1000), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3158, Name: "明朗之靴", Description: "<stats>+10 技能急速</stats>获得 10 召唤师技能急速", PriceTotal: spellTimerIntPtr(900), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3171, Name: "猩红明朗之靴", Description: "<stats>+20 技能急速</stats>获得 20 召唤师技能急速", PriceTotal: spellTimerIntPtr(900), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3340, Name: "监视图腾", Description: "", PriceTotal: spellTimerIntPtr(0), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3364, Name: "扫描透镜", Description: "", PriceTotal: spellTimerIntPtr(0), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3865, Name: "云游图鉴", Description: "", PriceTotal: spellTimerIntPtr(400), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3866, Name: "符文罗盘", Description: "", PriceTotal: spellTimerIntPtr(400), MaxStacks: spellTimerIntPtr(1)},
		{ID: 3870, Name: "织梦者", Description: "", PriceTotal: spellTimerIntPtr(400), MaxStacks: spellTimerIntPtr(1)},
		// 显式缺失 priceTotal（nil），用于验证未知价格不得静默当 0。
		{ID: 9001, Name: "缺价测试物品", Description: "无价格字段", PriceTotal: nil},
	}
	return buildSpellTimerHasteCatalog(items, nil)
}

// TestR352P3CatalogPriceIndex 验证目录解析区分缺失与零价、空描述收价、无效负价剔除且不破坏急速逻辑。
func TestR352P3CatalogPriceIndex(t *testing.T) {
	// 1. JSON 反序列化验证 priceTotal 缺失、null、0 与正整数的区分。
	rawJSON := []byte(`[
		{"id": 3340, "name": "Stealth Ward", "description": "", "priceTotal": 0},
		{"id": 2003, "name": "Health Potion", "description": "", "priceTotal": 50},
		{"id": 9101, "name": "Missing Price", "description": "desc"},
		{"id": 9102, "name": "Null Price", "description": "desc", "priceTotal": null},
		{"id": 9103, "name": "Negative Price", "description": "", "priceTotal": -100},
		{"id": 3158, "name": "Ionian Boots", "description": "<stats>+10 Ability Haste</stats>10 Summoner Spell Haste", "priceTotal": 900},
		{"id": 2003, "name": "Health Potion Duplicate Missing", "description": ""},
		{"id": 9104, "name": "Overwrite Valid Then Negative", "description": "", "priceTotal": 400},
		{"id": 9104, "name": "Overwrite Negative", "description": "", "priceTotal": -1},
		{"id": 9105, "name": "Overwrite Valid", "description": "", "priceTotal": 100},
		{"id": 9105, "name": "Overwrite Valid Newer", "description": "", "priceTotal": 250}
	]`)
	var entries []spellTimerItemCatalogEntry
	if err := json.Unmarshal(rawJSON, &entries); err != nil {
		t.Fatalf("unmarshal items failed: %v", err)
	}
	cat := buildSpellTimerHasteCatalog(entries, nil)

	// 零价饰品（空描述）必须被收录且价格为 0。
	if price, ok := cat.LookupItemPrice(3340); !ok || price != 0 {
		t.Fatalf("3340 price = (%d, %v), want (0, true)", price, ok)
	}
	// 空描述正价物品收录，且后出现缺失 priceTotal 不抹除前值。
	if price, ok := cat.LookupItemPrice(2003); !ok || price != 50 {
		t.Fatalf("2003 price = (%d, %v), want (50, true)", price, ok)
	}
	// 缺字段、null、负价、同 ID 后被负价覆盖均不可视为 0，必须返回 ok=false。
	for _, missingID := range []int{9101, 9102, 9103, 9104, 999999, 0, -5} {
		if price, ok := cat.LookupItemPrice(missingID); ok {
			t.Fatalf("item %d unexpectedly found with price %d", missingID, price)
		}
	}
	// 同 ID 后出现新有效价时取后者。
	if price, ok := cat.LookupItemPrice(9105); !ok || price != 250 {
		t.Fatalf("9105 price = (%d, %v), want (250, true)", price, ok)
	}
	// 原急速解析逻辑不受影响。
	if got := cat.SummonerHasteByItem[3158]; got != 10 {
		t.Fatalf("3158 summoner haste = %v, want 10", got)
	}
	if got := cat.AbilityHasteByItem[3158]; got != 10 {
		t.Fatalf("3158 ability haste = %v, want 10", got)
	}
	// 默认回退目录不自带硬编码价格表。
	defCat := defaultSpellTimerHasteCatalog()
	if defCat.ItemPriceCount() != 0 {
		t.Fatalf("default catalog should not embed price table, got %d", defCat.ItemPriceCount())
	}
	if _, ok := defCat.LookupItemPrice(2003); ok {
		t.Fatalf("default catalog must not return price for 2003")
	}
}

// TestR352P3LivePlayerItemSlotsParsing 验证 playerlist 一次解析同时保留原 Items 语义与金额所需的数量/状态。
func TestR352P3LivePlayerItemSlotsParsing(t *testing.T) {
	raw := []byte(`[
		{"team":"ORDER","championName":"Garen","rawChampionName":"game_character_displayname_Garen","items":[]},
		{"team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri"},
		{"team":"ORDER","championName":"Lux","rawChampionName":"game_character_displayname_Lux","items":null},
		{"team":"ORDER","championName":"Jinx","rawChampionName":"game_character_displayname_Jinx","items":"bad"},
		{"team":"ORDER","championName":"Thresh","rawChampionName":"game_character_displayname_Thresh","items":[{"itemID":3158,"count":1},{"itemID":"bad","count":1}]},
		{"team":"CHAOS","championName":"LeeSin","rawChampionName":"game_character_displayname_LeeSin","items":[
			{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":1036,"count":1},
			{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":1036,"count":1},
			{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":2003,"count":2}
		]}
	]`)
	players, err := parseSpellTimerPlayerList(raw)
	if err != nil {
		t.Fatalf("parseSpellTimerPlayerList failed: %v", err)
	}
	if len(players) != 6 {
		t.Fatalf("len(players) = %d, want 6", len(players))
	}
	// 0: 合法空栏 [] -> Valid 且 0 项。
	if players[0].ItemSlots.Status != spellTimerLiveItemsValid || players[0].ItemSlots.Count() != 0 {
		t.Fatalf("empty items status=%v count=%d, want valid/0", players[0].ItemSlots.Status, players[0].ItemSlots.Count())
	}
	// 1 & 2: 缺少 items / items: null -> Missing。
	if players[1].ItemSlots.Status != spellTimerLiveItemsMissing {
		t.Fatalf("missing items status=%v, want missing", players[1].ItemSlots.Status)
	}
	if players[2].ItemSlots.Status != spellTimerLiveItemsMissing {
		t.Fatalf("null items status=%v, want missing", players[2].ItemSlots.Status)
	}
	// 3: 非数组 -> Malformed。
	if players[3].ItemSlots.Status != spellTimerLiveItemsMalformed {
		t.Fatalf("string items status=%v, want malformed", players[3].ItemSlots.Status)
	}
	// 4: 数组含畸形项 -> 原 Items 仍保留 [3158]，但 ItemSlots 标记为 Malformed。
	if len(players[4].Items) != 1 || players[4].Items[0] != 3158 {
		t.Fatalf("legacy Items semantics broken: %+v", players[4].Items)
	}
	if players[4].ItemSlots.Status != spellTimerLiveItemsMalformed {
		t.Fatalf("partial malformed items status=%v, want malformed", players[4].ItemSlots.Status)
	}
	// 5: 9 件物品超出内联上限（8）时溢出保存，不丢项。
	if players[5].ItemSlots.Status != spellTimerLiveItemsValid || players[5].ItemSlots.Count() != 9 {
		t.Fatalf("9 items status=%v count=%d, want valid/9", players[5].ItemSlots.Status, players[5].ItemSlots.Count())
	}
	if len(players[5].ItemSlots.Overflow) != 1 || players[5].ItemSlots.At(8).ItemID != 2003 || players[5].ItemSlots.At(8).Count != 2 {
		t.Fatalf("overflow item mismatch: %+v", players[5].ItemSlots.Overflow)
	}
	// 常规 <=8 件物品时 Overflow 保持 nil（0 额外堆分配）。
	if players[0].ItemSlots.Overflow != nil {
		t.Fatalf("expected nil overflow for empty items")
	}
}

// TestR352P3EquipmentValuationRules 验证 16.24.1 价格规则：叠加、充能、层数、零价饰品、多槽、合成、卖出、未知、畸形、无效数量与溢出。
func TestR352P3EquipmentValuationRules(t *testing.T) {
	cat := buildR352TestCatalog()

	parseOne := func(itemsJSON string) spellTimerLivePlayer {
		t.Helper()
		raw := []byte(fmt.Sprintf(`[{"team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","items":%s}]`, itemsJSON))
		players, err := parseSpellTimerPlayerList(raw)
		if err != nil || len(players) != 1 {
			t.Fatalf("parse single player failed: err=%v len=%d", err, len(players))
		}
		return players[0]
	}

	cases := []struct {
		name       string
		itemsJSON  string
		wantVal    int
		wantOK     bool
		wantReason spellTimerEquipmentHideReason
	}{
		{
			name:      "合法空栏显示0",
			itemsJSON: `[]`,
			wantVal:   0,
			wantOK:    true,
		},
		{
			name:      "2003生命药水与2055控制守卫按购买数量相乘",
			itemsJSON: `[{"itemID":2003,"count":3,"price":50},{"itemID":2055,"count":2,"price":75}]`,
			wantVal:   3*50 + 2*75,
			wantOK:    true,
		},
		{
			name:      "2031复用型药水不因2次充能翻倍且0充能仍算单价",
			itemsJSON: `[{"itemID":2031,"count":2,"price":150},{"itemID":3340,"count":2,"price":0}]`,
			wantVal:   150,
			wantOK:    true,
		},
		{
			name:      "2031零充能与1082零层仍计单价",
			itemsJSON: `[{"itemID":2031,"count":0},{"itemID":1082,"count":0},{"itemID":3364,"count":0}]`,
			wantVal:   150 + 350,
			wantOK:    true,
		},
		{
			name:      "1082黑暗封印与3041杀人书不乘荣耀层数",
			itemsJSON: `[{"itemID":1082,"count":10},{"itemID":3041,"count":25}]`,
			wantVal:   350 + 1500,
			wantOK:    true,
		},
		{
			name:      "零价饰品3340和3364合法计0",
			itemsJSON: `[{"itemID":3340,"count":1},{"itemID":3364,"count":1}]`,
			wantVal:   0,
			wantOK:    true,
		},
		{
			name:      "忽略Live接口合成差价严格按目录priceTotal求和",
			itemsJSON: `[{"itemID":3158,"count":1,"price":350},{"itemID":3134,"count":1,"price":300}]`,
			wantVal:   900 + 1000,
			wantOK:    true,
		},
		{
			name:      "同ID多槽逐格累加",
			itemsJSON: `[{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":2003,"count":2},{"itemID":2003,"count":1}]`,
			wantVal:   350 + 350 + 100 + 50,
			wantOK:    true,
		},
		{
			name:       "未知物品ID不可静默视为零",
			itemsJSON:  `[{"itemID":3158,"count":1},{"itemID":999999,"count":1}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideUnknownPrice,
		},
		{
			name:       "目录中priceTotal缺失的物品不可静默视为零",
			itemsJSON:  `[{"itemID":9001,"count":1}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideUnknownPrice,
		},
		{
			name:       "可叠加物品2003数量为0视为无效",
			itemsJSON:  `[{"itemID":2003,"count":0}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "可叠加物品2055缺少count视为无效",
			itemsJSON:  `[{"itemID":2055}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "负数count视为无效",
			itemsJSON:  `[{"itemID":3158,"count":-1}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "小数或字符串或null的count视为无效",
			itemsJSON:  `[{"itemID":2003,"count":1.5}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "null数量视为无效",
			itemsJSON:  `[{"itemID":3158,"count":null}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "超大整数count解析溢出视为无效",
			itemsJSON:  `[{"itemID":2003,"count":99999999999999999999999999}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideInvalidCount,
		},
		{
			name:       "畸形itemID导致整栏隐藏",
			itemsJSON:  `[{"itemID":3158,"count":1},{"itemID":0,"count":1}]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideMalformedItems,
		},
		{
			name:       "非对象物品元素导致整栏隐藏",
			itemsJSON:  `[{"itemID":3158,"count":1},null]`,
			wantOK:     false,
			wantReason: spellTimerEquipHideMalformedItems,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := parseOne(tc.itemsJSON)
			got, ok, reason := calcSpellTimerPlayerEquipmentValue(p, cat)
			if ok != tc.wantOK || (ok && got != tc.wantVal) {
				t.Fatalf("calc = (%d, %v, reason=%d), want (%d, %v, reason=%d)", got, ok, reason, tc.wantVal, tc.wantOK, tc.wantReason)
			}
			if !tc.wantOK && tc.wantReason != spellTimerEquipHideNone && reason != tc.wantReason {
				t.Fatalf("hide reason = %d, want %d", reason, tc.wantReason)
			}
		})
	}

	// 合成与卖出状态演进：两把长剑+复用药水+饰品(850) -> 合成锯齿短匕(1150) -> 卖出药水(1000) -> 全部卖出(0)。
	beforeCombine := parseOne(`[{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":2031,"count":2},{"itemID":3340,"count":1}]`)
	afterCombine := parseOne(`[{"itemID":3134,"count":1,"price":300},{"itemID":2031,"count":2},{"itemID":3340,"count":1}]`)
	afterSellOne := parseOne(`[{"itemID":3134,"count":1},{"itemID":3340,"count":1}]`)
	afterSellAll := parseOne(`[]`)
	for _, step := range []struct {
		label string
		p     spellTimerLivePlayer
		want  int
	}{
		{"beforeCombine", beforeCombine, 850},
		{"afterCombine", afterCombine, 1150},
		{"afterSellOne", afterSellOne, 1000},
		{"afterSellAll", afterSellAll, 0},
	} {
		val, ok, _ := calcSpellTimerPlayerEquipmentValue(step.p, cat)
		if !ok || val != step.want {
			t.Fatalf("%s = (%d, %v), want (%d, true)", step.label, val, ok, step.want)
		}
	}

	// 乘法溢出与加法溢出防护。
	bigPrice := math.MaxInt/2 + 10
	overflowCat := buildSpellTimerHasteCatalog([]spellTimerItemCatalogEntry{
		{ID: 2003, PriceTotal: spellTimerIntPtr(bigPrice)},
		{ID: 3158, PriceTotal: spellTimerIntPtr(bigPrice)},
	}, nil)
	mulOverflowPlayer := parseOne(`[{"itemID":2003,"count":3}]`)
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(mulOverflowPlayer, overflowCat); ok || reason != spellTimerEquipHideOverflow {
		t.Fatalf("mul overflow = (%v, %d), want (false, overflow)", ok, reason)
	}
	addOverflowPlayer := parseOne(`[{"itemID":3158,"count":1},{"itemID":3158,"count":1}]`)
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(addOverflowPlayer, overflowCat); ok || reason != spellTimerEquipHideOverflow {
		t.Fatalf("add overflow = (%v, %d), want (false, overflow)", ok, reason)
	}
	// 无目录时隐藏。
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(afterSellAll, nil); ok || reason != spellTimerEquipHideNoCatalog {
		t.Fatalf("nil catalog = (%v, %d), want (false, noCatalog)", ok, reason)
	}
}

// TestR352P3FreeUpgradesAndMaxStacksGuard 验证：
// 1. 免费升级转换（3158→3171 始终 900、3865→3866→3870 始终 400），Live 接口 price=0 绝不丢失总价值；
// 2. 目录紧凑索引 maxStacks 解析、缺字段兼容与 2003/2055 有效上限校验（异常超限隐藏）；
// 3. 严禁仅凭 maxStacks>1 误乘符文赠品（2010 饼干）或非普通峡谷常规道具（2141），亦不得乘充能（2031）或装备层数（1082/3041）。
func TestR352P3FreeUpgradesAndMaxStacksGuard(t *testing.T) {
	// 1. 从 JSON 反序列化含 maxStacks 与缺 maxStacks 的目录，校验 LookupItemPriceInfo。
	rawCatalog := []byte(`[
		{"id": 2003, "name": "Health Potion", "price": 50, "priceTotal": 50, "maxStacks": 5},
		{"id": 2010, "name": "Total Biscuit of Everlasting Will", "price": 50, "priceTotal": 50, "maxStacks": 10},
		{"id": 2031, "name": "Refillable Potion", "price": 150, "priceTotal": 150, "maxStacks": 1},
		{"id": 2055, "name": "Control Ward", "price": 75, "priceTotal": 75, "maxStacks": 2},
		{"id": 2141, "name": "Cappa Juice", "price": 300, "priceTotal": 300, "maxStacks": 40},
		{"id": 1082, "name": "Dark Seal", "price": 350, "priceTotal": 350, "maxStacks": 1},
		{"id": 3158, "name": "Ionian Boots of Lucidity", "price": 350, "priceTotal": 900, "maxStacks": 1},
		{"id": 3171, "name": "Crimson Lucidity", "price": 0, "priceTotal": 900, "maxStacks": 1},
		{"id": 3865, "name": "World Atlas", "price": 400, "priceTotal": 400, "maxStacks": 1},
		{"id": 3866, "name": "Runic Compass", "price": 400, "priceTotal": 400, "maxStacks": 1},
		{"id": 3870, "name": "Dream Maker", "price": 0, "priceTotal": 400, "maxStacks": 1}
	]`)
	var entries []spellTimerItemCatalogEntry
	if err := json.Unmarshal(rawCatalog, &entries); err != nil {
		t.Fatalf("unmarshal catalog failed: %v", err)
	}
	cat := buildSpellTimerHasteCatalog(entries, nil)

	if p, ms, ok := cat.LookupItemPriceInfo(2003); !ok || p != 50 || ms != 5 {
		t.Fatalf("2003 info = (%d, %d, %v), want (50, 5, true)", p, ms, ok)
	}
	if p, ms, ok := cat.LookupItemPriceInfo(2055); !ok || p != 75 || ms != 2 {
		t.Fatalf("2055 info = (%d, %d, %v), want (75, 2, true)", p, ms, ok)
	}
	if p, ms, ok := cat.LookupItemPriceInfo(2010); !ok || p != 50 || ms != 10 {
		t.Fatalf("2010 info = (%d, %d, %v), want (50, 10, true)", p, ms, ok)
	}

	parseOne := func(itemsJSON string) spellTimerLivePlayer {
		t.Helper()
		raw := []byte(fmt.Sprintf(`[{"team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","items":%s}]`, itemsJSON))
		players, err := parseSpellTimerPlayerList(raw)
		if err != nil || len(players) != 1 {
			t.Fatalf("parse single player failed: err=%v len=%d", err, len(players))
		}
		return players[0]
	}

	// 2. 3158 → 3171 始终 900（3171 的 Live price=0 不丢失价值）。
	for _, step := range []struct {
		label string
		json  string
		want  int
	}{
		{"boots_3158_price350", `[{"itemID":3158,"count":1,"price":350}]`, 900},
		{"boots_3171_price0", `[{"itemID":3171,"count":1,"price":0}]`, 900},
		{"support_3865_price400", `[{"itemID":3865,"count":1,"price":400}]`, 400},
		{"support_3866_price400", `[{"itemID":3866,"count":1,"price":400}]`, 400},
		{"support_3870_price0", `[{"itemID":3870,"count":1,"price":0}]`, 400},
	} {
		val, ok, reason := calcSpellTimerPlayerEquipmentValue(parseOne(step.json), cat)
		if !ok || val != step.want {
			t.Fatalf("%s = (%d, %v, reason=%d), want (%d, true)", step.label, val, ok, reason, step.want)
		}
	}

	// 3. 2003 (上限 5) 与 2055 (上限 2) 合法边界与超限隐藏。
	for _, tc := range []struct {
		name       string
		json       string
		wantVal    int
		wantOK     bool
		wantReason spellTimerEquipmentHideReason
	}{
		{"2003_at_max_5", `[{"itemID":2003,"count":5}]`, 250, true, spellTimerEquipHideNone},
		{"2003_over_max_6_hide", `[{"itemID":2003,"count":6}]`, 0, false, spellTimerEquipHideInvalidCount},
		{"2055_at_max_2", `[{"itemID":2055,"count":2}]`, 150, true, spellTimerEquipHideNone},
		{"2055_over_max_3_hide", `[{"itemID":2055,"count":3}]`, 0, false, spellTimerEquipHideInvalidCount},
		// 2010 饼干虽有 maxStacks=10，但属于符文赠品（inStore=false），绝不按 count 乘价。
		{"2010_biscuit_gift_not_multiplied", `[{"itemID":2010,"count":3}]`, 50, true, spellTimerEquipHideNone},
		// 2141 非普通峡谷常规商店装备，不硬加进可购买叠放白名单，不按 count 乘价。
		{"2141_not_stackable_in_sr", `[{"itemID":2141,"count":5}]`, 300, true, spellTimerEquipHideNone},
		// 2031 充能与 1082 层数绝不乘 count。
		{"2031_charges_and_1082_stacks_not_multiplied", `[{"itemID":2031,"count":2},{"itemID":1082,"count":10}]`, 500, true, spellTimerEquipHideNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			val, ok, reason := calcSpellTimerPlayerEquipmentValue(parseOne(tc.json), cat)
			if ok != tc.wantOK || (ok && val != tc.wantVal) || (!ok && reason != tc.wantReason) {
				t.Fatalf("got (%d, %v, reason=%d), want (%d, %v, reason=%d)", val, ok, reason, tc.wantVal, tc.wantOK, tc.wantReason)
			}
		})
	}

	// 4. 目录缺少 maxStacks 字段（nil）时兼容：2003/2055 回退 16.24.1 默认上限（5/2），合法值正常、超限仍隐藏。
	noMaxStacksCat := buildSpellTimerHasteCatalog([]spellTimerItemCatalogEntry{
		{ID: 2003, PriceTotal: spellTimerIntPtr(50)}, // MaxStacks == nil
		{ID: 2055, PriceTotal: spellTimerIntPtr(75)}, // MaxStacks == nil
	}, nil)
	if p, ms, ok := noMaxStacksCat.LookupItemPriceInfo(2003); !ok || p != 50 || ms != 0 {
		t.Fatalf("missing maxStacks info = (%d, %d, %v), want (50, 0, true)", p, ms, ok)
	}
	if val, ok, _ := calcSpellTimerPlayerEquipmentValue(parseOne(`[{"itemID":2003,"count":5},{"itemID":2055,"count":2}]`), noMaxStacksCat); !ok || val != 400 {
		t.Fatalf("fallback maxStacks valid = (%d, %v), want (400, true)", val, ok)
	}
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(parseOne(`[{"itemID":2003,"count":6}]`), noMaxStacksCat); ok || reason != spellTimerEquipHideInvalidCount {
		t.Fatalf("fallback maxStacks 2003 overflow = (%v, %d), want (false, invalidCount)", ok, reason)
	}
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(parseOne(`[{"itemID":2055,"count":3}]`), noMaxStacksCat); ok || reason != spellTimerEquipHideInvalidCount {
		t.Fatalf("fallback maxStacks 2055 overflow = (%v, %d), want (false, invalidCount)", ok, reason)
	}

	// 5. 目录显式下调 maxStacks（如人工夹具 2003 maxStacks=3）时优先采用目录上限。
	customMaxCat := buildSpellTimerHasteCatalog([]spellTimerItemCatalogEntry{
		{ID: 2003, PriceTotal: spellTimerIntPtr(50), MaxStacks: spellTimerIntPtr(3)},
	}, nil)
	if val, ok, _ := calcSpellTimerPlayerEquipmentValue(parseOne(`[{"itemID":2003,"count":3}]`), customMaxCat); !ok || val != 150 {
		t.Fatalf("custom maxStacks=3 count=3 = (%d, %v), want (150, true)", val, ok)
	}
	if _, ok, reason := calcSpellTimerPlayerEquipmentValue(parseOne(`[{"itemID":2003,"count":4}]`), customMaxCat); ok || reason != spellTimerEquipHideInvalidCount {
		t.Fatalf("custom maxStacks=3 count=4 = (%v, %d), want (false, invalidCount)", ok, reason)
	}
}

// TestR352P3TeamsBindingAndIdentity 验证双队独立、乱序不贴行、重复英雄、身份不明、队伍合计溢出与隐私隔离。
func TestR352P3TeamsBindingAndIdentity(t *testing.T) {
	cat := buildR352TestCatalog()

	makePlayer := func(team, champ, riotID string, items ...spellTimerLiveItemSlot) spellTimerLivePlayer {
		var slots spellTimerLiveItemSlots
		slots.Status = spellTimerLiveItemsValid
		for _, it := range items {
			slots.Append(it)
		}
		return spellTimerLivePlayer{
			RiotID:          riotID,
			SummonerName:    strings.Split(riotID, "#")[0],
			Team:            team,
			RawChampionName: "game_character_displayname_" + champ,
			ChampionKey:     champ,
			ChampionName:    champ,
			ItemSlots:       slots,
		}
	}

	// 1. 乱序交错 5v5：ORDER 与 CHAOS 混排，严禁按数组下标贴行。
	interleaved := []spellTimerLivePlayer{
		makePlayer("CHAOS", "Thresh", "SecretRed5#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),  // 900
		makePlayer("ORDER", "Jinx", "SecretBlue4#KR1", spellTimerLiveItemSlot{ItemID: 3006, Count: 1, HasCount: true}),   // 1100
		makePlayer("CHAOS", "Garen", "SecretRed1#KR1", spellTimerLiveItemSlot{ItemID: 1055, Count: 1, HasCount: true}),   // 450
		makePlayer("ORDER", "Garen", "SecretBlue1#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),  // 350
		makePlayer("ORDER", "Ahri", "SecretBlue3#KR1", spellTimerLiveItemSlot{ItemID: 3118, Count: 1, HasCount: true}),   // 2700
		makePlayer("CHAOS", "Ahri", "SecretRed3#KR1", spellTimerLiveItemSlot{ItemID: 1082, Count: 8, HasCount: true}),    // 350
		makePlayer("ORDER", "LeeSin", "SecretBlue2#KR1", spellTimerLiveItemSlot{ItemID: 3134, Count: 1, HasCount: true}), // 1000
		makePlayer("CHAOS", "LeeSin", "SecretRed2#KR1", spellTimerLiveItemSlot{ItemID: 2031, Count: 2, HasCount: true}),  // 150
		makePlayer("ORDER", "Thresh", "SecretBlue5#KR1", spellTimerLiveItemSlot{ItemID: 2055, Count: 2, HasCount: true}), // 150
		makePlayer("CHAOS", "Jinx", "SecretRed4#KR1", spellTimerLiveItemSlot{ItemID: 2003, Count: 2, HasCount: true}),    // 100
	}
	snap := buildSpellTimerEquipmentSnapshot(interleaved, cat)

	if tot, ok := snap.TeamTotal("ORDER"); !ok || tot != 350+1000+2700+1100+150 {
		t.Fatalf("ORDER total = (%d, %v), want (5300, true)", tot, ok)
	}
	if tot, ok := snap.TeamTotal("CHAOS"); !ok || tot != 450+150+350+100+900 {
		t.Fatalf("CHAOS total = (%d, %v), want (1950, true)", tot, ok)
	}
	// 同名英雄在不同阵营互不串台（Ahri 在 ORDER=2700，CHAOS=350）。
	if v, ok := snap.LookupPlayerByChampion("ORDER", "Ahri"); !ok || v != 2700 {
		t.Fatalf("ORDER Ahri = (%d, %v), want (2700, true)", v, ok)
	}
	if v, ok := snap.LookupPlayerByChampion("CHAOS", "Ahri"); !ok || v != 350 {
		t.Fatalf("CHAOS Ahri = (%d, %v), want (350, true)", v, ok)
	}
	// 隐私隔离：快照结构体内不得残留明文 RiotID 或 SummonerName。
	dumped := fmt.Sprintf("%+v", snap)
	for _, secret := range []string{"SecretBlue1", "SecretRed5", "KR1"} {
		if strings.Contains(dumped, secret) {
			t.Fatalf("equipment snapshot leaked player privacy %q", secret)
		}
	}

	// 2. 双队独立：ORDER 有 1 人缺物品栏导致 ORDER 无合计，但其余 4 人有效且 CHAOS 合计不受影响。
	partial := append([]spellTimerLivePlayer(nil), interleaved...)
	partial[1].ItemSlots = spellTimerLiveItemSlots{Status: spellTimerLiveItemsMissing} // ORDER Jinx 缺物品栏
	snapPartial := buildSpellTimerEquipmentSnapshot(partial, cat)
	if _, ok := snapPartial.TeamTotal("ORDER"); ok {
		t.Fatalf("ORDER total must be hidden when one member misses items")
	}
	if _, ok := snapPartial.LookupPlayerByChampion("ORDER", "Jinx"); ok {
		t.Fatalf("ORDER Jinx must be hidden when missing items")
	}
	if v, ok := snapPartial.LookupPlayerByChampion("ORDER", "Ahri"); !ok || v != 2700 {
		t.Fatalf("ORDER Ahri should remain valid: (%d, %v)", v, ok)
	}
	if tot, ok := snapPartial.TeamTotal("CHAOS"); !ok || tot != 1950 {
		t.Fatalf("CHAOS total should be independent of ORDER: (%d, %v)", tot, ok)
	}

	// 3. 重复英雄 + 无个人身份：两人均隐藏且不出队伍合计。
	dupNoID := []spellTimerLivePlayer{
		makePlayer("ORDER", "Ahri", "", spellTimerLiveItemSlot{ItemID: 3118, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Ahri", "", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Garen", "", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Jinx", "", spellTimerLiveItemSlot{ItemID: 3006, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Thresh", "", spellTimerLiveItemSlot{ItemID: 2055, Count: 1, HasCount: true}),
	}
	snapDupNoID := buildSpellTimerEquipmentSnapshot(dupNoID, cat)
	if _, ok := snapDupNoID.TeamTotal("ORDER"); ok {
		t.Fatalf("duplicate champion without identity must hide team total")
	}
	if _, ok := snapDupNoID.LookupPlayerByChampion("ORDER", "Ahri"); ok {
		t.Fatalf("duplicate champion must not bind by champion key")
	}
	if v, ok := snapDupNoID.LookupPlayerByChampion("ORDER", "Garen"); !ok || v != 350 {
		t.Fatalf("unique teammate Garen should remain valid: (%d, %v)", v, ok)
	}

	// 4. 重复英雄 + 唯一个人身份：按英雄键拒绝猜行，按身份可精确绑定，且五位可验证不同成员齐全可出队伍合计。
	dupWithID := []spellTimerLivePlayer{
		makePlayer("ORDER", "Ahri", "CloneA#KR1", spellTimerLiveItemSlot{ItemID: 3118, Count: 1, HasCount: true}), // 2700
		makePlayer("ORDER", "Ahri", "CloneB#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}), // 900
		makePlayer("ORDER", "Garen", "Top#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),   // 350
		makePlayer("ORDER", "Jinx", "Adc#KR1", spellTimerLiveItemSlot{ItemID: 3006, Count: 1, HasCount: true}),    // 1100
		makePlayer("ORDER", "Thresh", "Sup#KR1", spellTimerLiveItemSlot{ItemID: 2055, Count: 1, HasCount: true}),  // 75
	}
	snapDupWithID := buildSpellTimerEquipmentSnapshot(dupWithID, cat)
	if tot, ok := snapDupWithID.TeamTotal("ORDER"); !ok || tot != 2700+900+350+1100+75 {
		t.Fatalf("5 distinct verified members total = (%d, %v), want (5125, true)", tot, ok)
	}
	if _, ok := snapDupWithID.LookupPlayerByChampion("ORDER", "Ahri"); ok {
		t.Fatalf("duplicate champion must not guess row by champion key")
	}
	if v, ok := snapDupWithID.LookupPlayer("ORDER", "Ahri", "CloneA#KR1"); !ok || v != 2700 {
		t.Fatalf("bind CloneA by identity = (%d, %v), want (2700, true)", v, ok)
	}
	if v, ok := snapDupWithID.LookupPlayer("ORDER", "Ahri", "CloneB#KR1"); !ok || v != 900 {
		t.Fatalf("bind CloneB by identity = (%d, %v), want (900, true)", v, ok)
	}

	// 5. 同队重复个人身份（即使英雄不同）-> 冲突成员隐藏且不出队伍合计。
	dupSameIdentity := []spellTimerLivePlayer{
		makePlayer("ORDER", "Ahri", "SameUser#KR1", spellTimerLiveItemSlot{ItemID: 3118, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Lux", "SameUser#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Garen", "U3#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Jinx", "U4#KR1", spellTimerLiveItemSlot{ItemID: 3006, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Thresh", "U5#KR1", spellTimerLiveItemSlot{ItemID: 2055, Count: 1, HasCount: true}),
	}
	snapSameID := buildSpellTimerEquipmentSnapshot(dupSameIdentity, cat)
	if _, ok := snapSameID.TeamTotal("ORDER"); ok {
		t.Fatalf("duplicate player identity must hide team total")
	}
	if _, ok := snapSameID.LookupPlayerByChampion("ORDER", "Ahri"); ok {
		t.Fatalf("conflicting identity player Ahri must be hidden")
	}

	// 6. 身份不明（空英雄键或非法阵营）与不足 5 人 / 超过 5 人：均不出队伍合计。
	unknownChamp := makePlayer("ORDER", "", "NoChamp#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true})
	unknownChamp.RawChampionName = ""
	unknownChamp.ChampionKey = ""
	unknownChamp.ChampionName = ""
	fourPlusUnknown := []spellTimerLivePlayer{
		unknownChamp,
		makePlayer("ORDER", "Garen", "U2#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("ORDER", "LeeSin", "U3#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Jinx", "U4#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Thresh", "U5#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
		makePlayer("NEUTRAL", "Ahri", "BadTeam#KR1", spellTimerLiveItemSlot{ItemID: 1036, Count: 1, HasCount: true}),
	}
	snapUnknown := buildSpellTimerEquipmentSnapshot(fourPlusUnknown, cat)
	if _, ok := snapUnknown.TeamTotal("ORDER"); ok {
		t.Fatalf("team with unknown-identity member must hide total")
	}
	if _, ok := snapUnknown.Team("NEUTRAL"); ok {
		t.Fatalf("non-ORDER/CHAOS team must not exist")
	}

	// 7. 队伍 5 人合计溢出：个人有效，队伍合计隐藏。
	huge := math.MaxInt / 3
	hugeCat := buildSpellTimerHasteCatalog([]spellTimerItemCatalogEntry{
		{ID: 3158, PriceTotal: spellTimerIntPtr(huge)},
	}, nil)
	fiveHuge := []spellTimerLivePlayer{
		makePlayer("ORDER", "Garen", "H1#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "LeeSin", "H2#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Ahri", "H3#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Jinx", "H4#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
		makePlayer("ORDER", "Thresh", "H5#KR1", spellTimerLiveItemSlot{ItemID: 3158, Count: 1, HasCount: true}),
	}
	snapHuge := buildSpellTimerEquipmentSnapshot(fiveHuge, hugeCat)
	if v, ok := snapHuge.LookupPlayerByChampion("ORDER", "Ahri"); !ok || v != huge {
		t.Fatalf("single player huge value = (%d, %v), want (%d, true)", v, ok, huge)
	}
	if _, ok := snapHuge.TeamTotal("ORDER"); ok {
		t.Fatalf("overflowed team total must be hidden")
	}
}

func BenchmarkSpellTimerEquipmentSnapshot(b *testing.B) {
	cat := buildR352TestCatalog()
	raw := []byte(`[
		{"riotId":"B1#KR1","team":"ORDER","championName":"Garen","rawChampionName":"game_character_displayname_Garen","items":[{"itemID":1055,"count":1},{"itemID":3158,"count":1},{"itemID":2003,"count":2},{"itemID":3340,"count":1}]},
		{"riotId":"B2#KR1","team":"ORDER","championName":"LeeSin","rawChampionName":"game_character_displayname_LeeSin","items":[{"itemID":3134,"count":1},{"itemID":1001,"count":1},{"itemID":2031,"count":2},{"itemID":3364,"count":1}]},
		{"riotId":"B3#KR1","team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","items":[{"itemID":3118,"count":1},{"itemID":1082,"count":6},{"itemID":3158,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"B4#KR1","team":"ORDER","championName":"Jinx","rawChampionName":"game_character_displayname_Jinx","items":[{"itemID":3006,"count":1},{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"B5#KR1","team":"ORDER","championName":"Thresh","rawChampionName":"game_character_displayname_Thresh","items":[{"itemID":3158,"count":1},{"itemID":2055,"count":2},{"itemID":3364,"count":1}]},
		{"riotId":"R1#KR1","team":"CHAOS","championName":"Darius","rawChampionName":"game_character_displayname_Darius","items":[{"itemID":1055,"count":1},{"itemID":3006,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R2#KR1","team":"CHAOS","championName":"Viego","rawChampionName":"game_character_displayname_Viego","items":[{"itemID":3134,"count":1},{"itemID":3006,"count":1},{"itemID":3364,"count":1}]},
		{"riotId":"R3#KR1","team":"CHAOS","championName":"Lux","rawChampionName":"game_character_displayname_Lux","items":[{"itemID":3118,"count":1},{"itemID":3158,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R4#KR1","team":"CHAOS","championName":"Ashe","rawChampionName":"game_character_displayname_Ashe","items":[{"itemID":3006,"count":1},{"itemID":1055,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R5#KR1","team":"CHAOS","championName":"Lulu","rawChampionName":"game_character_displayname_Lulu","items":[{"itemID":3158,"count":1},{"itemID":2055,"count":2},{"itemID":3364,"count":1}]}
	]`)
	players, err := parseSpellTimerPlayerList(raw)
	if err != nil {
		b.Fatalf("parse failed: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := buildSpellTimerEquipmentSnapshot(players, cat)
		if _, ok := snap.TeamTotal("ORDER"); !ok {
			b.Fatal("missing ORDER total")
		}
		if _, ok := snap.LookupPlayerByChampion("CHAOS", "Lux"); !ok {
			b.Fatal("missing CHAOS Lux")
		}
	}
}

func BenchmarkSpellTimerEquipmentParseAndSnapshot(b *testing.B) {
	cat := buildR352TestCatalog()
	raw := []byte(`[
		{"riotId":"B1#KR1","team":"ORDER","championName":"Garen","rawChampionName":"game_character_displayname_Garen","items":[{"itemID":1055,"count":1},{"itemID":3158,"count":1},{"itemID":2003,"count":2},{"itemID":3340,"count":1}]},
		{"riotId":"B2#KR1","team":"ORDER","championName":"LeeSin","rawChampionName":"game_character_displayname_LeeSin","items":[{"itemID":3134,"count":1},{"itemID":1001,"count":1},{"itemID":2031,"count":2},{"itemID":3364,"count":1}]},
		{"riotId":"B3#KR1","team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","items":[{"itemID":3118,"count":1},{"itemID":1082,"count":6},{"itemID":3158,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"B4#KR1","team":"ORDER","championName":"Jinx","rawChampionName":"game_character_displayname_Jinx","items":[{"itemID":3006,"count":1},{"itemID":1036,"count":1},{"itemID":1036,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"B5#KR1","team":"ORDER","championName":"Thresh","rawChampionName":"game_character_displayname_Thresh","items":[{"itemID":3158,"count":1},{"itemID":2055,"count":2},{"itemID":3364,"count":1}]},
		{"riotId":"R1#KR1","team":"CHAOS","championName":"Darius","rawChampionName":"game_character_displayname_Darius","items":[{"itemID":1055,"count":1},{"itemID":3006,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R2#KR1","team":"CHAOS","championName":"Viego","rawChampionName":"game_character_displayname_Viego","items":[{"itemID":3134,"count":1},{"itemID":3006,"count":1},{"itemID":3364,"count":1}]},
		{"riotId":"R3#KR1","team":"CHAOS","championName":"Lux","rawChampionName":"game_character_displayname_Lux","items":[{"itemID":3118,"count":1},{"itemID":3158,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R4#KR1","team":"CHAOS","championName":"Ashe","rawChampionName":"game_character_displayname_Ashe","items":[{"itemID":3006,"count":1},{"itemID":1055,"count":1},{"itemID":3340,"count":1}]},
		{"riotId":"R5#KR1","team":"CHAOS","championName":"Lulu","rawChampionName":"game_character_displayname_Lulu","items":[{"itemID":3158,"count":1},{"itemID":2055,"count":2},{"itemID":3364,"count":1}]}
	]`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		players, err := parseSpellTimerPlayerList(raw)
		if err != nil {
			b.Fatalf("parse failed: %v", err)
		}
		snap := buildSpellTimerEquipmentSnapshot(players, cat)
		if _, ok := snap.TeamTotal("CHAOS"); !ok {
			b.Fatal("missing CHAOS total")
		}
	}
}
