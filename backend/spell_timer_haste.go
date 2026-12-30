package main

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 特殊技能键与符文树/符文/冷却来源常量。
const (
	spellTimerKeyUltimate      = "Ultimate"
	spellTimerKeyQuestTeleport = "QuestTeleport"

	// 上路任务传送基础冷却（秒），不随等级变化，吃召唤师技能急速
	spellTimerQuestTeleportBase = 390.0
	// 大招不计时的最短基础冷却阈值（秒）
	spellTimerUltimateMinBaseCD = 30.0

	// 符文树 ID
	spellTimerDominationTree = 8100 // 主宰系（终极猎人 8106）
	spellTimerSorceryTree    = 8200 // 巫术系（超然 8210）

	// 符文与属性碎片 ID
	spellTimerUltimateHunterPerkID  = 8106 // 终极猎人
	spellTimerTranscendencePerkID   = 8210 // 超然
	spellTimerJackOfAllTradesPerkID = 8316 // 万事通（多面手）
	spellTimerLegendHastePerkID     = 9105 // 传说：急速（只影响基础技能，不算大招）
	spellTimerAbilityHasteShardID   = 5007 // 属性碎片：+8 技能急速

	// 回退常量（仅在无法从客户端 items.json / perks.json 解析文本时使用）
	spellTimerHextechDrakeHaste      = 5.0 // Wiki Template:Buff data Hextech Prowess：每条 +5 技能急速
	spellTimerShardAbilityHaste      = 8.0
	spellTimerTranscendenceLv5Haste  = 5.0
	spellTimerTranscendenceLv8Haste  = 5.0
	spellTimerJackPerStatHaste       = 1.0
	spellTimerUltimateHunterBase     = 6.0
	spellTimerUltimateHunterPerStack = 5.0
	spellTimerUltimateHunterMaxStack = 5
	spellTimerAxiomArcBaseRatio      = 0.10
	spellTimerAxiomArcLethalityCoef  = 0.0025
	spellTimerAxiomArcMinRemaining   = 0.5
)

// spellTimerTriState 表示符文/任务状态的确定性三态。
type spellTimerTriState uint8

const (
	spellTimerTriUnknown spellTimerTriState = iota
	spellTimerTriYes
	spellTimerTriNo
)

func (s spellTimerTriState) String() string {
	switch s {
	case spellTimerTriYes:
		return "yes"
	case spellTimerTriNo:
		return "no"
	default:
		return "unknown"
	}
}

// spellTimerEnemyPerks 汇总单个敌人的所有相关符文与属性碎片确认结果。
type spellTimerEnemyPerks struct {
	Cosmic          spellTimerCosmic
	ShardHaste      spellTimerTriState
	Transcendence   spellTimerTriState
	JackOfAllTrades spellTimerTriState
	UltimateHunter  spellTimerTriState
	Source          string
}

// spellTimerUltimateSpec 为单个英雄 R 技能的冷却规格。
type spellTimerUltimateSpec struct {
	ChampionID int64
	Cooldowns  [3]float64 // 对应 6/11/16 级（下标 0/1/2）
	MaxAmmo    int        // >0 表示充能型，不计时
	IconPath   string
	Source     string // "lcu" | "ddragon"
}

// spellTimerAmmoMax 兼容客户端 champions/{id}.json 中 ammo.maxAmmo 为数组或单值两种格式。
type spellTimerAmmoMax int

func (a *spellTimerAmmoMax) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*a = 0
		return nil
	}
	var single float64
	if err := json.Unmarshal(data, &single); err == nil {
		*a = spellTimerAmmoMax(int(math.Round(single)))
		return nil
	}
	var arr []float64
	if err := json.Unmarshal(data, &arr); err == nil {
		mx := 0.0
		for _, v := range arr {
			if v > mx {
				mx = v
			}
		}
		*a = spellTimerAmmoMax(int(math.Round(mx)))
		return nil
	}
	*a = 0
	return nil
}

// spellTimerUltimateRank 将英雄等级映射为 R 技能等级（1/2/3），<6 返回 0。
func spellTimerUltimateRank(level int) int {
	switch {
	case level < 6:
		return 0
	case level < 11:
		return 1
	case level < 16:
		return 2
	default:
		return 3
	}
}

// spellTimerUnsupportedUltChampions 列出因无法由单次施放快照静态确定的条件减冷却/重置或条件额外施放机制，
// 而按 unsupported-mechanic 保守降级的英雄 ID。
// 说明：
// - 不得一概屏蔽其他正常多段施放或仅需施放后起算的大招（如阿卡丽 84 等）；
// - 易大师（11）被动击杀仅减少普通（基础）技能冷却，参与击杀延长 R 持续时间不属于减少 R 冷却，不在此列。
var spellTimerUnsupportedUltChampions = map[int64]string{
	// 条件减冷却 / 重置类：
	43:  "卡尔玛：四级大招且被动命中持续减少 R 冷却",
	81:  "伊泽瑞尔：Q 命中减少全技能（含 R）冷却",
	55:  "卡特琳娜：被动参与击杀减少全技能（含 R）冷却",
	122: "德莱厄斯：R 处决目标后免费再施放（16 级重置冷却）",
	805: "Locke：封印后条件返还大招冷却",
	// 条件额外施放类：
	103: "阿狸：参与击杀获得额外 R 施放次数并延长窗口",
	234: "佛耶戈：占据魂魄可条件免费再次施放 R",
	555: "派克：R 处决目标后可在窗口内免费再次施放",
	711: "薇古丝：标记目标阵亡可重置并免费再次施放 R",
	950: "纳亚菲利：R 参与击杀后可在窗口内条件再次施放",
}

// classifySpellTimerUltimate 判断敌人当前等级的大招是否允许计时，返回对应基础冷却与忽略原因。
func classifySpellTimerUltimate(spec spellTimerUltimateSpec, level int) (baseCD float64, reason string, ok bool) {
	if _, unsupported := spellTimerUnsupportedUltChampions[spec.ChampionID]; unsupported {
		return 0, "unsupported-mechanic", false
	}
	rank := spellTimerUltimateRank(level)
	if rank == 0 {
		return 0, "level-under-6", false
	}
	if spec.MaxAmmo > 0 {
		return 0, "ammo", false
	}
	cd := spec.Cooldowns[rank-1]
	if cd <= 0 {
		return 0, "zero-cooldown", false
	}
	if cd < spellTimerUltimateMinBaseCD {
		return 0, "short-cooldown", false
	}
	return cd, "", true
}

// spellTimerUltRefundSpec 描述公理圆弧等击杀返还大招冷却装备的参数。
type spellTimerUltRefundSpec struct {
	BaseRatio     float64 // 例如 0.10（10%）
	LethalityCoef float64 // 例如 0.0025（每点穿甲 0.25%）
}

// spellTimerItemCatalogEntry 为客户端 items.json 的精简结构。
type spellTimerItemCatalogEntry struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// PriceTotal 使用指针区分字段缺失/null（nil）与显式零价（*PriceTotal == 0）。
	PriceTotal *int `json:"priceTotal"`
	// MaxStacks 使用指针区分字段缺失/null（nil）与显式叠放上限，供可购买叠放品校验数量上限。
	MaxStacks *int `json:"maxStacks"`
}

// spellTimerItemPriceEntry 为紧凑价格索引中的单条只读记录。
type spellTimerItemPriceEntry struct {
	ID         int
	PriceTotal int
	// MaxStacks 记录目录中的最大叠放数；0 表示目录缺字段或无有效上限。
	MaxStacks int
}

// spellTimerHasteCatalog 存放从客户端 items.json / perks.json 动态解析出的急速与穿甲数值表。
type spellTimerHasteCatalog struct {
	SummonerHasteByItem map[int]float64
	AbilityHasteByItem  map[int]float64
	UltimateHasteByItem map[int]float64
	LethalityByItem     map[int]float64
	ItemStatTypes       map[int][]string
	UltRefundItems      map[int]spellTimerUltRefundSpec

	// itemPrices 为按物品 ID 升序排列的紧凑价格索引，只读共享不拷贝。
	itemPrices []spellTimerItemPriceEntry

	CosmicHaste            float64
	ShardAbilityHaste      float64
	TranscendenceLv5Haste  float64
	TranscendenceLv8Haste  float64
	JackPerStatHaste       float64
	UltimateHunterBase     float64
	UltimateHunterPerStack float64
	UltimateHunterMaxStack int
}

// LookupItemPriceInfo 从紧凑价格索引中按物品 ID 二分查询买入总价与目录最大叠放数（maxStacks=0 表示目录缺字段）；
// 未知或缺失返回 (0, 0, false)。
func (c *spellTimerHasteCatalog) LookupItemPriceInfo(itemID int) (priceTotal int, maxStacks int, ok bool) {
	if c == nil || itemID <= 0 || len(c.itemPrices) == 0 {
		return 0, 0, false
	}
	lo, hi := 0, len(c.itemPrices)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if c.itemPrices[mid].ID < itemID {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(c.itemPrices) && c.itemPrices[lo].ID == itemID {
		return c.itemPrices[lo].PriceTotal, c.itemPrices[lo].MaxStacks, true
	}
	return 0, 0, false
}

// LookupItemPrice 从紧凑价格索引中按物品 ID 二分查询买入总价；未知或缺失返回 (0, false)。
func (c *spellTimerHasteCatalog) LookupItemPrice(itemID int) (int, bool) {
	price, _, ok := c.LookupItemPriceInfo(itemID)
	return price, ok
}

// ItemPriceCount 返回紧凑价格索引中收录的有效物品价格数量。
func (c *spellTimerHasteCatalog) ItemPriceCount() int {
	if c == nil {
		return 0
	}
	return len(c.itemPrices)
}

// defaultSpellTimerHasteCatalog 返回仅在客户端目录解析失败时使用的回退目录。
func defaultSpellTimerHasteCatalog() *spellTimerHasteCatalog {
	return &spellTimerHasteCatalog{
		SummonerHasteByItem: map[int]float64{
			3158: 10, // 明朗之靴
			3171: 20, // 猩红明朗之靴
		},
		AbilityHasteByItem: map[int]float64{
			3158: 10,
			3171: 20, // 猩红明朗之靴（16.24.1 版本普通技能急速为 20，召唤师技能急速为 20）
			3118: 15, // 残疫
			6696: 20, // 公理圆弧
		},
		UltimateHasteByItem: map[int]float64{
			3118: 20, // 残疫
			3073: 30, // 海克斯注力刚壁
			2512: 30, // 猎魔人弩箭
		},
		LethalityByItem: map[int]float64{
			6696: 18, // 公理圆弧
			3142: 18, // 幽梦之灵
			3179: 15, // 黯影阔剑
			3814: 15, // 夜之锋刃
			6695: 15, // 巨蛇之牙
			6697: 18, // 傲慢
			6698: 18, // 亵渎九头蛇
			6699: 18, // 感电三轮刃
			6701: 18, // 禁忌时机
			3134: 10, // 锯齿短匕
			6676: 10, // 收集者
		},
		ItemStatTypes: map[int][]string{
			3158: {"ah", "ms"},
			3171: {"ah", "ms"},
			3118: {"ap", "mana", "ah"},
			3073: {"ad", "as", "hp"},
			2512: {"as", "crit", "ms_pct"},
			6696: {"ad", "lethality", "ah"},
		},
		UltRefundItems: map[int]spellTimerUltRefundSpec{
			6696: {BaseRatio: spellTimerAxiomArcBaseRatio, LethalityCoef: spellTimerAxiomArcLethalityCoef},
		},
		CosmicHaste:            spellTimerCosmicHaste,
		ShardAbilityHaste:      spellTimerShardAbilityHaste,
		TranscendenceLv5Haste:  spellTimerTranscendenceLv5Haste,
		TranscendenceLv8Haste:  spellTimerTranscendenceLv8Haste,
		JackPerStatHaste:       spellTimerJackPerStatHaste,
		UltimateHunterBase:     spellTimerUltimateHunterBase,
		UltimateHunterPerStack: spellTimerUltimateHunterPerStack,
		UltimateHunterMaxStack: spellTimerUltimateHunterMaxStack,
	}
}

var (
	reSpellTimerHTMLTag       = regexp.MustCompile(`<[^>]+>`)
	reSpellTimerStatsBlock    = regexp.MustCompile(`(?is)<stats>(.*?)</stats>`)
	reSpellTimerSummHasteZH   = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*召唤师技能急速`)
	reSpellTimerSummHasteEN   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*Summoner\s+Spell\s+Haste`)
	reSpellTimerUltHasteZH    = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*终极技能急速`)
	reSpellTimerUltHasteEN    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*Ultimate\s+(?:Ability\s+)?Haste`)
	reSpellTimerAnyHasteZH    = regexp.MustCompile(`(?:终极|召唤师|基础|装备)?\s*(\d+(?:\.\d+)?)\s*(终极|召唤师|基础|装备)?技能急速`)
	reSpellTimerAnyHasteEN    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(Ultimate\s+|Summoner\s+Spell\s+|Basic\s+|Item\s+)?Ability\s+Haste`)
	reSpellTimerLethalityZH   = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*穿甲`)
	reSpellTimerLethalityEN   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*Lethality`)
	reSpellTimerPercentNumber = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*%`)
	reSpellTimerAxiomCoef     = regexp.MustCompile(`(?i)\+?\s*(\d+(?:\.\d+)?)\s*%\s*(?:穿甲|Lethality)`)
)

func stripSpellTimerHTML(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ReplaceAll(raw, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = reSpellTimerHTMLTag.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func extractSpellTimerStatsText(raw string) string {
	if m := reSpellTimerStatsBlock.FindStringSubmatch(raw); len(m) >= 2 {
		return stripSpellTimerHTML(m[1])
	}
	return stripSpellTimerHTML(raw)
}

func parseSpellTimerFloat(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// extractSpellTimerPlainAbilityHaste 从文本中提取普通「N技能急速」，严格排除「终极/召唤师/基础/装备技能急速」。
func extractSpellTimerPlainAbilityHaste(text string) float64 {
	var total float64
	for _, m := range reSpellTimerAnyHasteZH.FindAllStringSubmatchIndex(text, -1) {
		// m[4]:m[5] 是紧跟在数字后、“技能急速”前的修饰词
		if m[4] >= 0 && m[5] > m[4] {
			continue
		}
		// 也检查匹配起始前紧邻的字符（如“基础技能急速 20”或“终极技能急速”）
		numStr := text[m[2]:m[3]]
		prefix := text[:m[2]]
		prefixTrim := strings.TrimRight(prefix, " +:：\t")
		if strings.HasSuffix(prefixTrim, "终极") || strings.HasSuffix(prefixTrim, "召唤师") ||
			strings.HasSuffix(prefixTrim, "基础") || strings.HasSuffix(prefixTrim, "装备") {
			continue
		}
		total += parseSpellTimerFloat(numStr)
	}
	if total == 0 {
		for _, m := range reSpellTimerAnyHasteEN.FindAllStringSubmatch(text, -1) {
			if strings.TrimSpace(m[2]) != "" {
				continue
			}
			total += parseSpellTimerFloat(m[1])
		}
	}
	return total
}

// extractSpellTimerItemStatTypes 解析装备 <stats> 段里包含的独立属性类型，供万事通（8316）计数。
func extractSpellTimerItemStatTypes(rawDesc string) []string {
	statsText := extractSpellTimerStatsText(rawDesc)
	if statsText == "" {
		return nil
	}
	seen := make(map[string]bool)
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
		}
	}
	lines := strings.Split(statsText, "\n")
	for _, line := range lines {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		lower := strings.ToLower(l)
		switch {
		case strings.Contains(l, "攻击力") || strings.Contains(lower, "attack damage"):
			add("ad")
		case strings.Contains(l, "法术强度") || strings.Contains(lower, "ability power"):
			add("ap")
		case strings.Contains(l, "攻击速度") || strings.Contains(lower, "attack speed"):
			add("as")
		case strings.Contains(l, "暴击几率") || strings.Contains(lower, "critical strike chance"):
			add("crit")
		case strings.Contains(l, "基础生命回复") || strings.Contains(lower, "base health regen"):
			add("hp_regen")
		case strings.Contains(l, "生命值") || strings.Contains(lower, "health"):
			add("hp")
		case strings.Contains(l, "护甲穿透") || strings.Contains(lower, "armor penetration"):
			add("armor_pen")
		case strings.Contains(l, "穿甲") || strings.Contains(lower, "lethality"):
			add("lethality")
		case strings.Contains(l, "护甲") || strings.Contains(lower, "armor"):
			add("armor")
		case strings.Contains(l, "法术穿透") || strings.Contains(lower, "magic penetration"):
			if strings.Contains(l, "%") {
				add("mpen_pct")
			} else {
				add("mpen_flat")
			}
		case strings.Contains(l, "魔法抗性") || strings.Contains(lower, "magic resist"):
			add("mr")
		case strings.Contains(l, "基础法力回复") || strings.Contains(lower, "base mana regen"):
			add("mp_regen")
		case strings.Contains(l, "法力值") || strings.Contains(lower, "mana"):
			add("mana")
		case strings.Contains(l, "移动速度") || strings.Contains(lower, "move speed"):
			if strings.Contains(l, "%") {
				add("ms_pct")
			} else {
				add("ms")
			}
		case strings.Contains(l, "技能急速") || strings.Contains(lower, "ability haste"):
			if !strings.Contains(l, "终极") && !strings.Contains(l, "召唤师") && !strings.Contains(l, "基础") {
				add("ah")
			}
		case strings.Contains(l, "生命偷取") || strings.Contains(lower, "life steal"):
			add("lifesteal")
		case strings.Contains(l, "全能吸血") || strings.Contains(lower, "omnivamp"):
			add("omnivamp")
		case strings.Contains(l, "治疗和护盾强度") || strings.Contains(lower, "heal and shield power"):
			add("hsp")
		case strings.Contains(l, "韧性") || strings.Contains(lower, "tenacity"):
			add("tenacity")
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// buildSpellTimerHasteCatalog 依据客户端 items.json 与 perks.json 文本构造冷却急速目录；缺失项自动保留回退值。
func buildSpellTimerHasteCatalog(items []spellTimerItemCatalogEntry, perks []gameplayPerk) *spellTimerHasteCatalog {
	cat := defaultSpellTimerHasteCatalog()
	var rawPrices []spellTimerItemPriceEntry

	for _, item := range items {
		if item.ID <= 0 {
			continue
		}
		// 无论描述是否为空均收录有效价格与可选 maxStacks；负价作为无效标记参与同 ID 覆盖清理，nil 缺失不覆盖。
		if item.PriceTotal != nil {
			if rawPrices == nil {
				rawPrices = make([]spellTimerItemPriceEntry, 0, len(items))
			}
			maxStacks := 0
			if item.MaxStacks != nil && *item.MaxStacks > 0 {
				maxStacks = *item.MaxStacks
			}
			rawPrices = append(rawPrices, spellTimerItemPriceEntry{
				ID:         item.ID,
				PriceTotal: *item.PriceTotal,
				MaxStacks:  maxStacks,
			})
		}
		if strings.TrimSpace(item.Description) == "" {
			continue
		}
		plain := stripSpellTimerHTML(item.Description)
		statsOnly := extractSpellTimerStatsText(item.Description)

		// 1. 召唤师技能急速
		if m := reSpellTimerSummHasteZH.FindStringSubmatch(plain); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.SummonerHasteByItem[item.ID] = v
			}
		} else if m := reSpellTimerSummHasteEN.FindStringSubmatch(plain); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.SummonerHasteByItem[item.ID] = v
			}
		}

		// 2. 终极技能急速（以当前文本为准）
		if m := reSpellTimerUltHasteZH.FindStringSubmatch(plain); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.UltimateHasteByItem[item.ID] = v
			}
		} else if m := reSpellTimerUltHasteEN.FindStringSubmatch(plain); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.UltimateHasteByItem[item.ID] = v
			}
		}

		// 3. 普通技能急速（优先取 <stats> 主属性段，排除终极/召唤师/基础/装备技能急速）
		if ah := extractSpellTimerPlainAbilityHaste(statsOnly); ah > 0 {
			cat.AbilityHasteByItem[item.ID] = ah
		} else if !reSpellTimerStatsBlock.MatchString(item.Description) {
			if ah2 := extractSpellTimerPlainAbilityHaste(plain); ah2 > 0 {
				cat.AbilityHasteByItem[item.ID] = ah2
			}
		}

		// 4. 穿甲（仅从 <stats> 提取静态穿甲属性，避免误读公理圆弧被动里的“0.25% 穿甲”）
		if m := reSpellTimerLethalityZH.FindStringSubmatch(statsOnly); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.LethalityByItem[item.ID] = v
			}
		} else if m := reSpellTimerLethalityEN.FindStringSubmatch(statsOnly); len(m) >= 2 {
			if v := parseSpellTimerFloat(m[1]); v > 0 {
				cat.LethalityByItem[item.ID] = v
			}
		}

		// 5. 独立属性类型（供万事通 8316 统计）
		if statTypes := extractSpellTimerItemStatTypes(item.Description); len(statTypes) > 0 {
			cat.ItemStatTypes[item.ID] = statTypes
		}

		// 6. 公理圆弧类大招击杀返还冷却装备
		lowerPlain := strings.ToLower(plain)
		isUltRefund := (strings.Contains(plain, "终极技能") && (strings.Contains(plain, "返还") || strings.Contains(plain, "总冷却"))) ||
			(strings.Contains(lowerPlain, "ultimate") && strings.Contains(lowerPlain, "total cooldown") && strings.Contains(lowerPlain, "refund"))
		if isUltRefund {
			spec := spellTimerUltRefundSpec{
				BaseRatio:     spellTimerAxiomArcBaseRatio,
				LethalityCoef: spellTimerAxiomArcLethalityCoef,
			}
			// 定位到被动文本，优先解析基础百分比与穿甲系数
			passiveText := plain
			if idx := strings.Index(plain, "终极技能"); idx >= 0 {
				passiveText = plain[idx:]
			} else if idx := strings.Index(lowerPlain, "ultimate"); idx >= 0 {
				passiveText = plain[idx:]
			}
			if pm := reSpellTimerPercentNumber.FindStringSubmatch(passiveText); len(pm) >= 2 {
				if v := parseSpellTimerFloat(pm[1]); v > 0 && v <= 50 {
					spec.BaseRatio = v / 100.0
				}
			}
			if lm := reSpellTimerAxiomCoef.FindStringSubmatch(passiveText); len(lm) >= 2 {
				if v := parseSpellTimerFloat(lm[1]); v > 0 && v <= 5 {
					spec.LethalityCoef = v / 100.0
				}
			}
			cat.UltRefundItems[item.ID] = spec
		}
	}

	// 将收录的价格条目按 ID 稳定排序并去重，构建只读紧凑价格索引（负价视为无效并剔除）。
	if len(rawPrices) > 0 {
		sort.SliceStable(rawPrices, func(i, j int) bool {
			return rawPrices[i].ID < rawPrices[j].ID
		})
		writeIdx := 0
		for i := 0; i < len(rawPrices); {
			j := i + 1
			for j < len(rawPrices) && rawPrices[j].ID == rawPrices[i].ID {
				j++
			}
			latest := rawPrices[j-1]
			if latest.PriceTotal >= 0 {
				rawPrices[writeIdx] = latest
				writeIdx++
			}
			i = j
		}
		if writeIdx > 0 {
			cat.itemPrices = rawPrices[:writeIdx:writeIdx]
		}
	}

	for _, perk := range perks {
		text := stripSpellTimerHTML(perk.LongDescription)
		if text == "" {
			text = stripSpellTimerHTML(perk.ShortDescription)
		}
		if text == "" {
			continue
		}
		switch perk.ID {
		case spellTimerCosmicInsightPerkID:
			if m := reSpellTimerSummHasteZH.FindStringSubmatch(text); len(m) >= 2 {
				if v := parseSpellTimerFloat(m[1]); v > 0 {
					cat.CosmicHaste = v
				}
			} else if m := reSpellTimerSummHasteEN.FindStringSubmatch(text); len(m) >= 2 {
				if v := parseSpellTimerFloat(m[1]); v > 0 {
					cat.CosmicHaste = v
				}
			}
		case spellTimerAbilityHasteShardID:
			if v := extractSpellTimerPlainAbilityHaste(text); v > 0 {
				cat.ShardAbilityHaste = v
			}
		case spellTimerTranscendencePerkID:
			// 超然：提取 5 级和 8 级两段技能急速
			matches := reSpellTimerAnyHasteZH.FindAllStringSubmatch(text, -1)
			var vals []float64
			for _, m := range matches {
				if strings.TrimSpace(m[2]) == "" {
					if v := parseSpellTimerFloat(m[1]); v > 0 {
						vals = append(vals, v)
					}
				}
			}
			if len(vals) == 0 {
				for _, m := range reSpellTimerAnyHasteEN.FindAllStringSubmatch(text, -1) {
					if strings.TrimSpace(m[2]) == "" {
						if v := parseSpellTimerFloat(m[1]); v > 0 {
							vals = append(vals, v)
						}
					}
				}
			}
			if len(vals) >= 2 {
				cat.TranscendenceLv5Haste = vals[0]
				cat.TranscendenceLv8Haste = vals[1]
			}
		case spellTimerJackOfAllTradesPerkID:
			if v := extractSpellTimerPlainAbilityHaste(text); v > 0 {
				cat.JackPerStatHaste = v
			}
		case spellTimerUltimateHunterPerkID:
			var vals []float64
			for _, m := range reSpellTimerUltHasteZH.FindAllStringSubmatch(text, -1) {
				if v := parseSpellTimerFloat(m[1]); v > 0 {
					vals = append(vals, v)
				}
			}
			if len(vals) == 0 {
				for _, m := range reSpellTimerUltHasteEN.FindAllStringSubmatch(text, -1) {
					if v := parseSpellTimerFloat(m[1]); v > 0 {
						vals = append(vals, v)
					}
				}
			}
			if len(vals) >= 2 {
				cat.UltimateHunterBase = vals[0]
				cat.UltimateHunterPerStack = vals[1]
			}
		case spellTimerLegendHastePerkID:
			// 传说：急速仅影响基础技能，明确不计入大招
		}
	}

	return cat
}

// countSpellTimerUniqueItemStats 计算敌人当前持有装备的独立属性种数（供万事通 8316 使用）。
func (c *spellTimerHasteCatalog) countUniqueItemStats(items []int) int {
	if c == nil || len(items) == 0 {
		return 0
	}
	seen := make(map[string]bool)
	for _, id := range items {
		for _, stat := range c.ItemStatTypes[id] {
			seen[stat] = true
		}
	}
	return len(seen)
}

// totalLethality 计算敌人当前持有装备的总穿甲值（供公理圆弧使用）。
func (c *spellTimerHasteCatalog) totalLethality(items []int) float64 {
	if c == nil || len(items) == 0 {
		return 0
	}
	var sum float64
	for _, id := range items {
		sum += c.LethalityByItem[id]
	}
	return sum
}

// ultRefundRate 若敌人持有公理圆弧等击杀返还大招冷却装备，返回单次参与击杀的总冷却返还比例。
func (c *spellTimerHasteCatalog) ultRefundRate(items []int) (float64, bool) {
	if c == nil || len(items) == 0 {
		return 0, false
	}
	var best float64
	found := false
	lethality := c.totalLethality(items)
	for _, id := range items {
		spec, ok := c.UltRefundItems[id]
		if !ok {
			continue
		}
		found = true
		rate := spec.BaseRatio + spec.LethalityCoef*lethality
		if rate > best {
			best = rate
		}
	}
	return best, found
}

// spellTimerPerksFromIDs 从完整的 perkIds（外服 spectator-v5）一次确认全部符文与属性碎片。
func spellTimerPerksFromIDs(perkIDs []int64, source string) spellTimerEnemyPerks {
	if len(perkIDs) == 0 {
		return spellTimerEnemyPerks{}
	}
	has := make(map[int64]bool, len(perkIDs))
	for _, id := range perkIDs {
		if id > 0 {
			has[id] = true
		}
	}
	tri := func(id int64) spellTimerTriState {
		if has[id] {
			return spellTimerTriYes
		}
		return spellTimerTriNo
	}
	cosmic := spellTimerCosmicNo
	if has[spellTimerCosmicInsightPerkID] {
		cosmic = spellTimerCosmicYes
	}
	return spellTimerEnemyPerks{
		Cosmic:          cosmic,
		ShardHaste:      tri(spellTimerAbilityHasteShardID),
		Transcendence:   tri(spellTimerTranscendencePerkID),
		JackOfAllTrades: tri(spellTimerJackOfAllTradesPerkID),
		UltimateHunter:  tri(spellTimerUltimateHunterPerkID),
		Source:          source,
	}
}

// lookupCachedSpellTimerPerksFromMatches 纯只读检查近期战绩缓存（同英雄、同主副系、至少 3 场且每场均带则确认 Yes）。
func lookupCachedSpellTimerPerksFromMatches(matches []gameplayMatch, championID, primaryStyleID, subStyleID int64) spellTimerEnemyPerks {
	var out spellTimerEnemyPerks
	if championID <= 0 || primaryStyleID <= 0 || subStyleID <= 0 {
		return out
	}
	matched := 0
	allCosmic := true
	allShard := true
	allTrans := true
	allJack := true
	allUH := true

	for _, m := range matches {
		for _, p := range m.Participants {
			if p.ChampionID != championID || p.PrimaryStyleID != primaryStyleID || p.SubStyleID != subStyleID {
				continue
			}
			if len(p.PerkIDs) == 0 {
				continue
			}
			has := make(map[int64]bool, len(p.PerkIDs))
			for _, id := range p.PerkIDs {
				has[id] = true
			}
			matched++
			if !has[spellTimerCosmicInsightPerkID] {
				allCosmic = false
			}
			if !has[spellTimerAbilityHasteShardID] {
				allShard = false
			}
			if !has[spellTimerTranscendencePerkID] {
				allTrans = false
			}
			if !has[spellTimerJackOfAllTradesPerkID] {
				allJack = false
			}
			if !has[spellTimerUltimateHunterPerkID] {
				allUH = false
			}
			break
		}
	}
	if matched < 3 {
		return out
	}
	anyConfirmed := false
	if allCosmic {
		out.Cosmic = spellTimerCosmicYes
		anyConfirmed = true
	}
	if allShard {
		out.ShardHaste = spellTimerTriYes
		anyConfirmed = true
	}
	if allTrans {
		out.Transcendence = spellTimerTriYes
		anyConfirmed = true
	}
	if allJack {
		out.JackOfAllTrades = spellTimerTriYes
		anyConfirmed = true
	}
	if allUH {
		out.UltimateHunter = spellTimerTriYes
		anyConfirmed = true
	}
	if anyConfirmed {
		out.Source = "history"
	}
	return out
}

// --- /liveclientdata/eventdata 解析与汇总 ---

// spellTimerLiveEvent 为 /liveclientdata/eventdata 中的单条事件。
type spellTimerLiveEvent struct {
	EventID    int      `json:"EventID"`
	EventName  string   `json:"EventName"`
	EventTime  float64  `json:"EventTime"`
	DragonType string   `json:"DragonType"`
	KillerName string   `json:"KillerName"`
	VictimName string   `json:"VictimName"`
	Assisters  []string `json:"Assisters"`
}

// spellTimerEventSummary 汇总单次按下 Tab 读取的 eventdata 冷却相关信息。
type spellTimerEventSummary struct {
	EnemyHextechDrakes     int                  // 敌方拿到的海克斯科技亚龙条数
	UniqueTakedownsByChamp map[string]int       // 按规范化 championKey 记录不同参与击杀目标数（终极猎人）
	TakedownTimesByChamp   map[string][]float64 // 按规范化 championKey 升序记录参与击杀时刻（公理圆弧）
}

// parseSpellTimerEventData 解析 /liveclientdata/eventdata JSON。
func parseSpellTimerEventData(raw []byte) ([]spellTimerLiveEvent, error) {
	var wrapper struct {
		Events []spellTimerLiveEvent `json:"Events"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, err
	}
	return wrapper.Events, nil
}

// summarizeSpellTimerEvents 从 eventdata 与 playerlist 中统计敌方海克斯龙、终极猎人不同目标数和公理圆弧击杀时刻。
func summarizeSpellTimerEvents(events []spellTimerLiveEvent, players []spellTimerLivePlayer, selfTeam string) spellTimerEventSummary {
	out := spellTimerEventSummary{
		UniqueTakedownsByChamp: make(map[string]int),
		TakedownTimesByChamp:   make(map[string][]float64),
	}
	if len(events) == 0 || len(players) == 0 {
		return out
	}

	type playerRef struct {
		team     string
		champKey string
	}
	byName := make(map[string]playerRef, len(players)*3)
	for _, p := range players {
		ref := playerRef{
			team:     strings.ToUpper(strings.TrimSpace(p.Team)),
			champKey: strings.ToLower(strings.TrimSpace(p.ChampionKey)),
		}
		for _, k := range spellTimerPlayerIdentityKeys(p) {
			if k != "" {
				byName[k] = ref
			}
		}
	}

	lookupPlayer := func(name string) (playerRef, bool) {
		for _, k := range normalizeLiveClientPlayerName(name) {
			if ref, ok := byName[k]; ok {
				return ref, true
			}
		}
		return playerRef{}, false
	}

	isEnemyTeam := func(team string) bool {
		if team == "" || selfTeam == "" {
			return false
		}
		return !strings.EqualFold(team, selfTeam)
	}

	victimsByChamp := make(map[string]map[string]bool)
	recordTakedown := func(champKey string, victimNorm string, eventTime float64) {
		if champKey == "" {
			return
		}
		if victimNorm != "" {
			if victimsByChamp[champKey] == nil {
				victimsByChamp[champKey] = make(map[string]bool)
			}
			victimsByChamp[champKey][victimNorm] = true
		}
		out.TakedownTimesByChamp[champKey] = append(out.TakedownTimesByChamp[champKey], eventTime)
	}

	for _, ev := range events {
		switch {
		case strings.EqualFold(ev.EventName, "DragonKill"):
			if !strings.Contains(strings.ToLower(ev.DragonType), "hextech") {
				continue
			}
			if ref, ok := lookupPlayer(ev.KillerName); ok && isEnemyTeam(ref.team) {
				out.EnemyHextechDrakes++
				continue
			}
			// 兜底：若击杀者名字未识别，看助攻者是否属敌方
			for _, a := range ev.Assisters {
				if ref, ok := lookupPlayer(a); ok && isEnemyTeam(ref.team) {
					out.EnemyHextechDrakes++
					break
				}
			}

		case strings.EqualFold(ev.EventName, "ChampionKill"):
			victimNorm := ""
			if keys := normalizeLiveClientPlayerName(ev.VictimName); len(keys) > 0 {
				victimNorm = keys[0]
			}
			// 同一场击杀中同一个敌人不重复计两次（理论上不会同时在 Killer 和 Assisters）
			counted := make(map[string]bool, 5)
			if ref, ok := lookupPlayer(ev.KillerName); ok && isEnemyTeam(ref.team) && ref.champKey != "" {
				counted[ref.champKey] = true
				recordTakedown(ref.champKey, victimNorm, ev.EventTime)
			}
			for _, a := range ev.Assisters {
				if ref, ok := lookupPlayer(a); ok && isEnemyTeam(ref.team) && ref.champKey != "" && !counted[ref.champKey] {
					counted[ref.champKey] = true
					recordTakedown(ref.champKey, victimNorm, ev.EventTime)
				}
			}
		}
	}

	for champ, vset := range victimsByChamp {
		out.UniqueTakedownsByChamp[champ] = len(vset)
	}
	for champ := range out.TakedownTimesByChamp {
		sort.Float64s(out.TakedownTimesByChamp[champ])
	}
	return out
}
