package main

import (
	"math"
	"sort"
	"strings"
)

// 敌方召唤师技能、大招与上路任务传送冷却计算（只用于召唤师峡谷与训练模式）。
// 召唤师技能 / 任务传送：冷却 = 基础冷却 * 100 / (100 + 召唤师技能急速)。
// 大招：冷却 = 基础冷却 * 100 / (100 + 技能急速 + 终极技能急速)，两者严格分离，不得混用。
const (
	spellTimerInspirationTree       = 8300 // 启迪系；星界洞悉（8347）和万事通（8316）都在这一系
	spellTimerSpellbook             = 8360 // 启封的秘籍
	spellTimerCosmicHaste           = 18.0
	spellTimerUnleashedAt           = 600.0 // 10:00 起传送变强化传送
	spellTimerUnleashedLv1          = 330.0 // 强化传送 1 级基础冷却（秒）
	spellTimerUnleashedLv10         = 240.0 // 强化传送 10 级及以上基础冷却（秒）
	spellTimerUnleashedStep         = 10.0  // 强化传送 1-10 级每级减少 10 秒
	spellTimerTopQuestCut           = 30.0  // 上路任务完成后强化传送再少 30 秒
	spellTimerTeleportTailNormal    = 8.0   // 普通传送（10:00 前）引导+位移总时长上界（秒），仅进最晚且不吃急速
	spellTimerTeleportTailUnleashed = 7.0   // 强化传送与上路任务赠送传送引导+位移总时长上界（秒），仅进最晚且不吃急速
	spellTimerTabTrust              = 3.0   // 按下 Tab 后 3 秒内点的，用按下 Tab 的时刻
	spellTimerInferMargin           = 5.0
)

var spellTimerItemHaste = map[int]float64{3158: 10, 3171: 20} // 明朗之靴、猩红明朗（回退默认）

type spellTimerCosmic uint8

const (
	spellTimerCosmicUnknown spellTimerCosmic = iota
	spellTimerCosmicYes
	spellTimerCosmicNo
)

// spellTimerClickGameTime 把点击时刻换成游戏时间。时刻都用同一个单调时钟（秒）。
// apiGameTime 是 gamestats 返回的 gameTime，按请求中点对齐，误差不超过往返时间的一半。
func spellTimerClickGameTime(apiGameTime, sentAt, receivedAt, clickAt float64) float64 {
	return apiGameTime - ((sentAt+receivedAt)/2 - clickAt)
}

// spellTimerCastTime 估算技能实际使用时刻：先看到对面用技能才按 Tab，所以按下 Tab 比点击更接近真实时刻。
func spellTimerCastTime(tabDown, click float64) float64 {
	if d := click - tabDown; d >= 0 && d <= spellTimerTabTrust {
		return tabDown
	}
	return click
}

type spellTimerCast struct {
	SpellKey             string // SummonerFlash / Ultimate / QuestTeleport 等，先经 canonicalSpellTimerKey
	BaseSeconds          float64
	At                   float64 // spellTimerCastTime 的结果
	Level                int
	Position             string
	ItemIDs              []int
	Keystone             int
	RuneTrees            [2]int
	Cosmic               spellTimerCosmic
	ShardHaste           spellTimerTriState      // 属性碎片 5007
	Transcendence        spellTimerTriState      // 超然 8210
	JackOfAllTrades      spellTimerTriState      // 万事通 8316
	UltimateHunter       spellTimerTriState      // 终极猎人 8106
	UltimateHunterStacks int                     // 不同击杀/助攻目标数
	HextechDrakes        int                     // 敌方海克斯科技亚龙条数
	TopQuestLit          spellTimerTriState      // 上路任务图标是否点亮
	PostEffectSeconds    float64                 // 大招持续期间不走冷却秒数（仅进最晚）
	AxiomKillTimes       []float64               // 大招释放后敌人参与击杀的时刻列表（公理圆弧）
	HasteCatalog         *spellTimerHasteCatalog // 客户端动态解析目录，nil 时自动回退默认
	UnknownGameTime      bool                    // P1：无对局时间模式（At 为相对基准 0，传送取 10:00 前后规则并集）
}

type spellTimerReady struct {
	Earliest, Latest       float64
	HasteFast, HasteSlow   float64
	BootsHaste             float64
	CosmicOpen, Inferrable bool           // CosmicOpen：还不知道有没有星界洞悉
	Sources                map[string]any // 各来源急速明细（最早/最晚），供诊断输出
}

// canonicalSpellTimerKey 归并会变形的技能并放行独立键（Ultimate、QuestTeleport）；
// 海克斯闪现罗网只在闪现冷却时出现，点它不算用闪现。
func canonicalSpellTimerKey(raw string) (key string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case spellTimerKeyUltimate:
		return spellTimerKeyUltimate, true
	case spellTimerKeyQuestTeleport:
		return spellTimerKeyQuestTeleport, true
	}
	switch {
	case strings.Contains(trimmed, "HextechFlashtraption"), strings.Contains(trimmed, "Smite"), strings.Contains(trimmed, "_Jade"):
		return "", false
	case strings.Contains(trimmed, "SummonerTeleport"):
		return "SummonerTeleport", true
	case strings.Contains(trimmed, "SummonerFlash"):
		return "SummonerFlash", true
	}
	for _, k := range []string{"SummonerDot", "SummonerBarrier", "SummonerExhaust", "SummonerHeal", "SummonerHaste", "SummonerBoost"} {
		if strings.Contains(trimmed, k) {
			return k, true
		}
	}
	return "", false
}

func spellTimerHasted(base, haste float64) float64 { return base * 100 / (100 + haste) }

func spellTimerBoots(items []int) (h float64) {
	for _, id := range items {
		h = math.Max(h, spellTimerItemHaste[id]) // 只能穿一双，取最大，不相加
	}
	return
}

func spellTimerBootsWithCatalog(items []int, cat *spellTimerHasteCatalog) (h float64) {
	table := spellTimerItemHaste
	if cat != nil && len(cat.SummonerHasteByItem) > 0 {
		table = cat.SummonerHasteByItem
	}
	for _, id := range items {
		h = math.Max(h, table[id]) // 只取一双鞋，不相加
	}
	return
}

// spellTimerUnleashed 返回强化传送（10:00 起）按等级计算的基础冷却：1-10 级每级 -10 秒（330->240），10 级后固定 240 秒。
func spellTimerUnleashed(level int) float64 {
	l := float64(min(max(level, 1), 10))
	return spellTimerUnleashedLv1 - spellTimerUnleashedStep*(l-1)
}

// spellTimerUnleashedRange 返回强化传送基础冷却范围（最早基础秒数，最晚基础秒数）。
// 等级未知（<=0）时保留 1-10 级完整范围 [240, 330]。
func spellTimerUnleashedRange(level int) (fastBase, slowBase float64) {
	if level <= 0 {
		return spellTimerUnleashedLv10, spellTimerUnleashedLv1
	}
	v := spellTimerUnleashed(level)
	return v, v
}

// spellTimerUnleashedUpgradeRange 返回 10:00 升级封顶时的基础冷却范围。
// 施放时等级不能作为 10:00 升级时等级的确证：若施放时 <10 级，10:00 时可能已升至 10 级（240s），
// 也可能仍停留在施放时等级；等级未知时保留 [240, 330] 范围。
func spellTimerUnleashedUpgradeRange(levelAtCast int) (fastBase, slowBase float64) {
	if levelAtCast <= 0 {
		return spellTimerUnleashedLv10, spellTimerUnleashedLv1
	}
	if levelAtCast >= 10 {
		return spellTimerUnleashedLv10, spellTimerUnleashedLv10
	}
	return spellTimerUnleashedLv10, spellTimerUnleashed(levelAtCast)
}

func spellTimerBlueBuffHaste(position string, level int) float64 {
	pos := strings.ToUpper(strings.TrimSpace(position))
	if pos != "JUNGLE" && pos != "MIDDLE" && pos != "MID" {
		return 0
	}
	switch {
	case level >= 11:
		return 20
	case level >= 6:
		return 15
	default:
		return 10
	}
}

func spellTimerTranscendenceValue(level int, cat *spellTimerHasteCatalog) float64 {
	var total float64
	if level >= 5 {
		total += cat.TranscendenceLv5Haste
	}
	if level >= 8 {
		total += cat.TranscendenceLv8Haste
	}
	return total
}

func spellTimerHasRuneTree(trees [2]int, treeID int) bool {
	return trees[0] == treeID || trees[1] == treeID
}

// applySpellTimerAxiomArcRefund 按公理圆弧等装备规则缩短大招剩余冷却（最早/最晚同步缩短，不低于 0.5s）。
func applySpellTimerAxiomArcRefund(earliest, latest, castAt, totalFast, totalSlow, refundRate float64, killTimes []float64) (float64, float64) {
	if refundRate <= 0 || len(killTimes) == 0 {
		return earliest, latest
	}
	sorted := append([]float64(nil), killTimes...)
	sort.Float64s(sorted)
	for _, kt := range sorted {
		if kt < castAt {
			continue
		}
		if kt < earliest {
			rem := earliest - kt
			if rem > spellTimerAxiomArcMinRemaining {
				newRem := math.Max(spellTimerAxiomArcMinRemaining, rem-totalFast*refundRate)
				earliest = kt + newRem
			}
		}
		if kt < latest {
			rem := latest - kt
			if rem > spellTimerAxiomArcMinRemaining {
				newRem := math.Max(spellTimerAxiomArcMinRemaining, rem-totalSlow*refundRate)
				latest = kt + newRem
			}
		}
	}
	return earliest, latest
}

func computeSpellTimerReady(c spellTimerCast) (spellTimerReady, bool) {
	if c.BaseSeconds <= 0 || c.At < 0 {
		return spellTimerReady{}, false
	}
	cat := c.HasteCatalog
	if cat == nil {
		cat = defaultSpellTimerHasteCatalog()
	}

	if c.SpellKey == spellTimerKeyUltimate {
		return computeSpellTimerUltimateReady(c, cat), true
	}

	// 召唤师技能与上路任务传送：只吃召唤师技能急速
	boots := spellTimerBootsWithCatalog(c.ItemIDs, cat)
	hasInsp := spellTimerHasRuneTree(c.RuneTrees, spellTimerInspirationTree)
	cosmicVal := cat.CosmicHaste
	if cosmicVal <= 0 {
		cosmicVal = spellTimerCosmicHaste
	}
	slowH, fastH := boots, boots
	cosmicFast, cosmicSlow := 0.0, 0.0
	open := false
	switch {
	case !hasInsp || c.Cosmic == spellTimerCosmicNo:
	case c.Cosmic == spellTimerCosmicYes:
		cosmicFast, cosmicSlow = cosmicVal, cosmicVal
		slowH, fastH = boots+cosmicVal, boots+cosmicVal
	default:
		cosmicFast = cosmicVal
		fastH, open = boots+cosmicVal, true
	}

	sources := map[string]any{
		"boots":       boots,
		"cosmic_fast": cosmicFast,
		"cosmic_slow": cosmicSlow,
	}

	// 上路任务传送：固定基础冷却 390s，不随等级变化，+7s 落地尾时仅进最晚且不吃急速
	if c.SpellKey == spellTimerKeyQuestTeleport {
		base := c.BaseSeconds
		r := spellTimerReady{
			Earliest:   c.At + spellTimerHasted(base, fastH),
			Latest:     c.At + spellTimerTeleportTailUnleashed + spellTimerHasted(base, slowH),
			HasteFast:  fastH,
			HasteSlow:  slowH,
			BootsHaste: boots,
			CosmicOpen: open,
			Inferrable: false,
			Sources:    sources,
		}
		return r, true
	}

	tp := c.SpellKey == "SummonerTeleport"
	top := strings.EqualFold(c.Position, "TOP")
	if tp {
		var earliest, latest float64
		if c.UnknownGameTime {
			// 无对局时间无法判断当前是否在 10:00 前/后，取「10:00 前（300s + 8s 尾时）」与「10:00 后强化传送（1-10 级 + 7s 尾时）」并集：
			// 最早取较小值，最晚取较大值；后续一旦读到对局时间立即按真实 castGameTime 重算。
			preEarliest := spellTimerHasted(c.BaseSeconds, fastH)
			preLatest := spellTimerTeleportTailNormal + spellTimerHasted(c.BaseSeconds, slowH)
			afterFast, afterSlow := spellTimerUnleashedRange(c.Level)
			if top {
				switch c.TopQuestLit {
				case spellTimerTriYes:
					afterFast -= spellTimerTopQuestCut
					afterSlow -= spellTimerTopQuestCut
				case spellTimerTriNo:
				default:
					afterFast -= spellTimerTopQuestCut
				}
			}
			postEarliest := spellTimerHasted(afterFast, fastH)
			postLatest := spellTimerTeleportTailUnleashed + spellTimerHasted(afterSlow, slowH)
			earliest = c.At + math.Min(preEarliest, postEarliest)
			latest = c.At + math.Max(preLatest, postLatest)
		} else if c.At >= spellTimerUnleashedAt {
			fastBase, slowBase := spellTimerUnleashedRange(c.Level)
			if top {
				switch c.TopQuestLit {
				case spellTimerTriYes:
					fastBase -= spellTimerTopQuestCut
					slowBase -= spellTimerTopQuestCut
				case spellTimerTriNo:
					// 确定未点亮，两边都不减
				default:
					// 读不到任务图标状态，保留范围写法（只减最早）
					fastBase -= spellTimerTopQuestCut
				}
			}
			earliest = c.At + spellTimerHasted(fastBase, fastH)
			latest = c.At + spellTimerTeleportTailUnleashed + spellTimerHasted(slowBase, slowH)
		} else {
			// 10:00 前普通传送：基础 300s，引导+位移上界 8s 仅计入最晚且不吃急速
			earliest = c.At + spellTimerHasted(c.BaseSeconds, fastH)
			latest = c.At + spellTimerTeleportTailNormal + spellTimerHasted(c.BaseSeconds, slowH)

			// 跨 10:00 变形封顶：对已进入冷却的剩余时间取强化传送上限，不重置整段、不重启已结束冷却、不重复叠加尾时。
			// 若 9:52~10:00 之间开始引导（如 9:55），最晚落地时刻为 max(600, At+8)，只保留跨过 600 的剩余尾时。
			capFastBase, capSlowBase := spellTimerUnleashedUpgradeRange(c.Level)
			if top {
				switch c.TopQuestLit {
				case spellTimerTriYes:
					capFastBase -= spellTimerTopQuestCut
					capSlowBase -= spellTimerTopQuestCut
				case spellTimerTriNo:
				default:
					// 10:00 前若无明确点亮信号，按常规强化传送上限封顶（不超额扣减）
				}
			}
			landLatestAtUpgrade := math.Max(spellTimerUnleashedAt, c.At+spellTimerTeleportTailNormal)
			earliest = math.Min(earliest, spellTimerUnleashedAt+spellTimerHasted(capFastBase, fastH))
			latest = math.Min(latest, landLatestAtUpgrade+spellTimerHasted(capSlowBase, slowH))
		}
		return spellTimerReady{
			Earliest:   earliest,
			Latest:     latest,
			HasteFast:  fastH,
			HasteSlow:  slowH,
			BootsHaste: boots,
			CosmicOpen: open,
			Inferrable: false,
			Sources:    sources,
		}, true
	}

	r := spellTimerReady{
		Earliest:   c.At + spellTimerHasted(c.BaseSeconds, fastH),
		Latest:     c.At + spellTimerHasted(c.BaseSeconds, slowH),
		HasteFast:  fastH,
		HasteSlow:  slowH,
		BootsHaste: boots,
		CosmicOpen: open,
		Inferrable: open && c.Keystone != spellTimerSpellbook,
		Sources:    sources,
	}
	return r, true
}

func computeSpellTimerUltimateReady(c spellTimerCast, cat *spellTimerHasteCatalog) spellTimerReady {
	// 1. 装备普通技能急速（求和，已排除终极/召唤师/基础技能急速）-> 确定，早晚都算
	// 异常物品栏同时出现 3158（明朗之靴）/ 3171（猩红明朗之靴）或重复同一双鞋时，
	// 其普通技能急速只取动态目录中的最高值并计入一次；其他装备及终极技能急速仍正常累加。
	var itemAH float64
	var bootsAH float64
	// 2. 装备终极技能急速（求和）-> 确定，早晚都算
	var itemUH float64
	for _, id := range c.ItemIDs {
		if id == 3158 || id == 3171 {
			if ah := cat.AbilityHasteByItem[id]; ah > bootsAH {
				bootsAH = ah
			}
		} else {
			itemAH += cat.AbilityHasteByItem[id]
		}
		itemUH += cat.UltimateHasteByItem[id]
	}
	itemAH += bootsAH

	// 3. 海克斯科技亚龙（每条 +5）-> 确定，早晚都算
	hextechAH := float64(max(0, c.HextechDrakes)) * spellTimerHextechDrakeHaste

	// 4. 属性碎片 5007 (+8)
	var shardFast, shardSlow float64
	switch c.ShardHaste {
	case spellTimerTriYes:
		shardFast, shardSlow = cat.ShardAbilityHaste, cat.ShardAbilityHaste
	case spellTimerTriNo:
	default:
		shardFast = cat.ShardAbilityHaste
	}

	// 5. 超然 8210（5 级 +5，8 级再 +5；仅巫术系才可能）
	var transFast, transSlow float64
	if spellTimerHasRuneTree(c.RuneTrees, spellTimerSorceryTree) {
		val := spellTimerTranscendenceValue(c.Level, cat)
		switch c.Transcendence {
		case spellTimerTriYes:
			transFast, transSlow = val, val
		case spellTimerTriNo:
		default:
			transFast = val
		}
	}

	// 6. 万事通 8316（仅启迪系才可能，每项独立装备属性 +1）
	var jackFast, jackSlow float64
	if spellTimerHasRuneTree(c.RuneTrees, spellTimerInspirationTree) {
		val := float64(cat.countUniqueItemStats(c.ItemIDs)) * cat.JackPerStatHaste
		switch c.JackOfAllTrades {
		case spellTimerTriYes:
			jackFast, jackSlow = val, val
		case spellTimerTriNo:
		default:
			jackFast = val
		}
	}

	// 7. 蓝 Buff（10/15/20，不确定，仅打野和中单算进最早）
	blueFast := spellTimerBlueBuffHaste(c.Position, c.Level)

	// 8. 终极猎人 8106（6 + 5*不同击杀目标，上限 31，仅主宰系才可能）
	var uhFast, uhSlow float64
	if spellTimerHasRuneTree(c.RuneTrees, spellTimerDominationTree) {
		stacks := min(max(0, c.UltimateHunterStacks), cat.UltimateHunterMaxStack)
		val := cat.UltimateHunterBase + float64(stacks)*cat.UltimateHunterPerStack
		switch c.UltimateHunter {
		case spellTimerTriYes:
			uhFast, uhSlow = val, val
		case spellTimerTriNo:
		default:
			uhFast = val
		}
	}

	// 传说：急速（9105）只影响基础技能，不算进大招。
	fastH := itemAH + hextechAH + shardFast + transFast + jackFast + blueFast + itemUH + uhFast
	slowH := itemAH + hextechAH + shardSlow + transSlow + jackSlow + itemUH + uhSlow

	cdFast := spellTimerHasted(c.BaseSeconds, fastH)
	cdSlow := spellTimerHasted(c.BaseSeconds, slowH)
	earliest := c.At + cdFast
	latest := c.At + math.Max(0, c.PostEffectSeconds) + cdSlow

	// 9. 公理圆弧等击杀返还大招冷却装备（最早/最晚同步缩短，不低于 0.5s；无对局时间模式等回填对局时间后再应用）
	refundRate := 0.0
	if rate, ok := cat.ultRefundRate(c.ItemIDs); ok {
		refundRate = rate
		if !c.UnknownGameTime {
			earliest, latest = applySpellTimerAxiomArcRefund(earliest, latest, c.At, cdFast, cdSlow, rate, c.AxiomKillTimes)
		}
	}

	sources := map[string]any{
		"item_ah":            itemAH,
		"hextech_drake":      hextechAH,
		"shard_fast":         shardFast,
		"shard_slow":         shardSlow,
		"transcendence_fast": transFast,
		"transcendence_slow": transSlow,
		"jack_fast":          jackFast,
		"jack_slow":          jackSlow,
		"blue_buff_fast":     blueFast,
		"item_ult_haste":     itemUH,
		"ult_hunter_fast":    uhFast,
		"ult_hunter_slow":    uhSlow,
		"post_effect_sec":    math.Max(0, c.PostEffectSeconds),
		"axiom_refund_rate":  math.Round(refundRate*10000) / 10000,
	}

	return spellTimerReady{
		Earliest:  earliest,
		Latest:    latest,
		HasteFast: fastH,
		HasteSlow: slowH,
		Sources:   sources,
	}
}

// confirmsSpellTimerCosmic：同一技能提前用了第二次，且只有星界洞悉能解释，就认定这个敌人带了星界洞悉。
// bootsNow 取两次之间出现过的最大鞋子急速，避免把「中途买鞋」误认成星界洞悉。
func confirmsSpellTimerCosmic(prev spellTimerCast, prevReady spellTimerReady, nextAt, bootsNow float64) bool {
	if !prevReady.Inferrable {
		return false
	}
	h := math.Max(prevReady.BootsHaste, bootsNow)
	gap := nextAt - prev.At
	return gap < spellTimerHasted(prev.BaseSeconds, h)-spellTimerInferMargin &&
		gap >= spellTimerHasted(prev.BaseSeconds, h+spellTimerCosmicHaste)-spellTimerInferMargin
}

type spellTimerState string

const (
	spellTimerCooling spellTimerState = "cooling" // 大字 Earliest，旁边剩余时间
	spellTimerMaybe   spellTimerState = "maybe"   // 可能就绪，最晚 Latest
	spellTimerUp      spellTimerState = "ready"   // 已就绪
)

func (r spellTimerReady) state(now float64) spellTimerState {
	switch {
	case now >= r.Latest:
		return spellTimerUp
	case now >= r.Earliest:
		return spellTimerMaybe
	}
	return spellTimerCooling
}

// spellTimerClock 一律向上取整，不提前报。
func spellTimerClock(sec float64) (m, s int) {
	n := int(math.Ceil(sec - 1e-6))
	return n / 60, n % 60
}

// spellTimerQueuePolicy 统一判断某局是否允许启动技能计时（召唤师峡谷除娱乐模式外全部放开）。
// 复用 queue_groups.go 的 supportedQueueDefinition 队列分组，不另写重复队列名单。
func spellTimerQueuePolicy(queueID int64, mapID int, gameMode string) (allowed bool, reason string) {
	if mapID != 11 {
		return false, "map-unsupported"
	}
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	modeAllowed := mode == "CLASSIC" ||
		mode == "SWIFTPLAY" ||
		mode == "PRACTICETOOL" ||
		strings.HasPrefix(mode, "TUTORIAL")
	if !modeAllowed {
		return false, "entertainment-mode"
	}
	if queueID > 0 {
		if def, ok := supportedQueueDefinition(queueID); ok {
			switch def.ModeGroup {
			case "urf", "doombots", "other", "aram", "hextech-aram", "arena", "nexus-blitz":
				return false, "entertainment-mode"
			case "clash":
				if def.RecommendationMode == "aram" {
					return false, "entertainment-mode"
				}
			}
		}
	}
	return true, "started"
}

func spellTimerQueueAllowed(queueID int64, mapID int, gameMode string) bool {
	allowed, _ := spellTimerQueuePolicy(queueID, mapID, gameMode)
	return allowed
}
