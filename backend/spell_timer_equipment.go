package main

import (
	"hash/fnv"
	"math"
	"sort"
	"strings"
)

const (
	// 召唤师峡谷单队固定人数，仅五位可验证的不同成员齐全且金额均有效时才出队伍合计。
	spellTimerEquipmentTeamSize = 5

	// 16.24.1 普通召唤师峡谷可叠加购买物品 ID 及缺字段时的默认有效叠放上限：
	// - 2003 生命药水（maxStacks=5）
	// - 2055 控制守卫（maxStacks=2）
	// 其余物品如 2031 复用型药水（充能）、1082/3041（荣耀层数）、2010 饼干（符文赠品，非商店购买）
	// 以及 2141（Cappa Juice，非普通峡谷常规商店装备）均不得乘 count。
	spellTimerItemIDHealthPotion       = 2003
	spellTimerItemMaxStacksHealthPot   = 5
	spellTimerItemIDControlWard        = 2055
	spellTimerItemMaxStacksControlWard = 2
)

// spellTimerEquipmentHideReason 描述单个玩家装备价值被隐藏的原因（仅内部状态码，绝不含玩家隐私）。
type spellTimerEquipmentHideReason uint8

const (
	spellTimerEquipHideNone spellTimerEquipmentHideReason = iota
	spellTimerEquipHideNoCatalog
	spellTimerEquipHideMissingItems
	spellTimerEquipHideMalformedItems
	spellTimerEquipHideInvalidCount
	spellTimerEquipHideUnknownPrice
	spellTimerEquipHideOverflow
	spellTimerEquipHideUnknownIdentity
	spellTimerEquipHideDuplicateIdentity
)

// spellTimerPlayerEquipment 表示单个玩家的纯函数装备价值计算结果。
// 绝不保存明文 RiotID / SummonerName 等玩家隐私，仅以单向哈希支持按身份绑定。
type spellTimerPlayerEquipment struct {
	Team              string
	ChampionKey       string
	Value             int
	Valid             bool
	HideReason        spellTimerEquipmentHideReason
	UniqueChampionKey bool

	normChampKey   string
	identityHashes []uint64
}

// spellTimerTeamEquipment 表示单支队伍（ORDER 或 CHAOS）的装备价值聚合结果。
type spellTimerTeamEquipment struct {
	Team              string
	Players           []spellTimerPlayerEquipment
	Total             int
	HasTotal          bool
	ValidMemberCount  int
	UniqueMemberCount int
}

// spellTimerEquipmentSnapshot 表示一次按已解析玩家列表与本机价格目录生成的装备价值快照。
// 两队完全独立，内部按归一化英雄键确定性排序，严禁按接口数组下标贴行。
type spellTimerEquipmentSnapshot struct {
	Order spellTimerTeamEquipment
	Chaos spellTimerTeamEquipment
}

// isSpellTimerStackablePurchaseItem 判断物品是否属于普通峡谷按购买数量乘单价的可购买叠放消耗品。
// 依据 16.24.1 峡谷规则：仅 2003（生命药水）与 2055（控制守卫）可叠放购买；
// 2031（复用型药水，充能）、1082/3041（荣耀层数）、2010（饼干赠品）及饰品均不得乘 count。
func isSpellTimerStackablePurchaseItem(itemID int) bool {
	_, ok := spellTimerStackablePurchaseMaxStacks(itemID, 0)
	return ok
}

// spellTimerStackablePurchaseMaxStacks 返回可购买叠放消耗品的有效叠放上限。
// 优先采用目录提供的有效 maxStacks（>0）；目录缺字段（0）时回退 16.24.1 峡谷默认上限。
// 非可购买叠放品（即使目录 maxStacks > 1，如 2010 符文饼干赠品或模式趣味道具 2141）一律返回 false，防止误乘。
func spellTimerStackablePurchaseMaxStacks(itemID int, catalogMaxStacks int) (int, bool) {
	var fallbackMax int
	switch itemID {
	case spellTimerItemIDHealthPotion:
		fallbackMax = spellTimerItemMaxStacksHealthPot
	case spellTimerItemIDControlWard:
		fallbackMax = spellTimerItemMaxStacksControlWard
	default:
		return 0, false
	}
	if catalogMaxStacks > 0 {
		return catalogMaxStacks, true
	}
	return fallbackMax, true
}

// calcSpellTimerPlayerEquipmentValue 按本机目录 priceTotal 与玩家当前物品栏纯函数计算装备总价值。
// 缺物品栏、格式错误、无效数量（含可购买叠放品超上限）、未知价格或整数溢出均返回 Valid=false；合法空栏返回 (0, true)。
func calcSpellTimerPlayerEquipmentValue(player spellTimerLivePlayer, catalog *spellTimerHasteCatalog) (int, bool, spellTimerEquipmentHideReason) {
	if catalog == nil {
		return 0, false, spellTimerEquipHideNoCatalog
	}
	switch player.ItemSlots.Status {
	case spellTimerLiveItemsMissing:
		return 0, false, spellTimerEquipHideMissingItems
	case spellTimerLiveItemsValid:
		// 合法物品栏（含空数组 []），继续逐格校验并求和。
	default:
		return 0, false, spellTimerEquipHideMalformedItems
	}

	slotCount := player.ItemSlots.Count()
	total := 0
	for i := 0; i < slotCount; i++ {
		slot := player.ItemSlots.At(i)
		if slot.ItemID <= 0 {
			return 0, false, spellTimerEquipHideMalformedItems
		}
		if slot.BadCount {
			return 0, false, spellTimerEquipHideInvalidCount
		}
		unitPrice, catalogMaxStacks, found := catalog.LookupItemPriceInfo(slot.ItemID)
		if !found || unitPrice < 0 {
			return 0, false, spellTimerEquipHideUnknownPrice
		}

		qty := 1
		if maxStacks, stackable := spellTimerStackablePurchaseMaxStacks(slot.ItemID, catalogMaxStacks); stackable {
			// 可叠加购买物品必须具备合法正整数购买数量且不得超过有效叠放上限，异常超限直接隐藏。
			if !slot.HasCount || slot.Count <= 0 || slot.Count > maxStacks {
				return 0, false, spellTimerEquipHideInvalidCount
			}
			qty = slot.Count
		} else if slot.HasCount && slot.Count < 0 {
			// 非叠加物品的 count 可能表示 0 层/0 充能，但负数属于无效数量。
			return 0, false, spellTimerEquipHideInvalidCount
		}

		if unitPrice > 0 && qty > math.MaxInt/unitPrice {
			return 0, false, spellTimerEquipHideOverflow
		}
		slotValue := unitPrice * qty
		if slotValue > math.MaxInt-total {
			return 0, false, spellTimerEquipHideOverflow
		}
		total += slotValue
	}
	return total, true, spellTimerEquipHideNone
}

// buildSpellTimerEquipmentSnapshot 基于已解析玩家列表与目录纯函数生成双队装备价值快照。
// 不访问网络、不拷贝价格表、不持久化、不记录玩家隐私，也不假定玩家列表行顺序。
func buildSpellTimerEquipmentSnapshot(players []spellTimerLivePlayer, catalog *spellTimerHasteCatalog) spellTimerEquipmentSnapshot {
	var orderRaw, chaosRaw []spellTimerLivePlayer
	for _, p := range players {
		switch normalizeSpellTimerEquipmentTeam(p.Team) {
		case "ORDER":
			orderRaw = append(orderRaw, p)
		case "CHAOS":
			chaosRaw = append(chaosRaw, p)
		}
	}
	return spellTimerEquipmentSnapshot{
		Order: buildSpellTimerTeamEquipment("ORDER", orderRaw, catalog),
		Chaos: buildSpellTimerTeamEquipment("CHAOS", chaosRaw, catalog),
	}
}

func normalizeSpellTimerEquipmentTeam(team string) string {
	switch strings.ToUpper(strings.TrimSpace(team)) {
	case "ORDER":
		return "ORDER"
	case "CHAOS":
		return "CHAOS"
	default:
		return ""
	}
}

func resolveSpellTimerEquipmentChampionKey(p spellTimerLivePlayer) (displayKey string, normKey string) {
	key := strings.TrimSpace(p.ChampionKey)
	if key == "" {
		key = strings.TrimSpace(extractSpellTimerChampionKey(p.RawChampionName))
	}
	if key == "" {
		key = strings.TrimSpace(p.ChampionName)
	}
	if key == "" {
		return "", ""
	}
	return key, strings.ToLower(key)
}

func hashSpellTimerIdentityKey(normKey string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(normKey))
	return h.Sum64()
}

func extractSpellTimerIdentityHashes(p spellTimerLivePlayer) []uint64 {
	keys := spellTimerPlayerIdentityKeys(p)
	if len(keys) == 0 {
		return nil
	}
	hashes := make([]uint64, 0, len(keys))
	for _, k := range keys {
		h := hashSpellTimerIdentityKey(k)
		dup := false
		for _, existing := range hashes {
			if existing == h {
				dup = true
				break
			}
		}
		if !dup {
			hashes = append(hashes, h)
		}
	}
	return hashes
}

func buildSpellTimerTeamEquipment(team string, members []spellTimerLivePlayer, catalog *spellTimerHasteCatalog) spellTimerTeamEquipment {
	out := spellTimerTeamEquipment{Team: team}
	if len(members) == 0 {
		return out
	}

	champCounts := make(map[string]int, len(members))
	identityHashCounts := make(map[uint64]int, len(members))
	entries := make([]spellTimerPlayerEquipment, 0, len(members))

	for _, p := range members {
		displayChamp, normChamp := resolveSpellTimerEquipmentChampionKey(p)
		idHashes := extractSpellTimerIdentityHashes(p)
		if normChamp != "" {
			champCounts[normChamp]++
		}
		for _, h := range idHashes {
			identityHashCounts[h]++
		}

		val, ok, reason := calcSpellTimerPlayerEquipmentValue(p, catalog)
		entries = append(entries, spellTimerPlayerEquipment{
			Team:           team,
			ChampionKey:    displayChamp,
			Value:          val,
			Valid:          ok,
			HideReason:     reason,
			normChampKey:   normChamp,
			identityHashes: idHashes,
		})
	}

	uniqueMembers := 0
	validMembers := 0
	teamTotal := 0
	teamOverflow := false

	for i := range entries {
		e := &entries[i]
		// 1. 英雄键缺失视为身份不明，无法验证成员并隐藏个人值。
		if e.normChampKey == "" {
			e.Value = 0
			e.Valid = false
			e.HideReason = spellTimerEquipHideUnknownIdentity
			continue
		}

		e.UniqueChampionKey = champCounts[e.normChampKey] == 1

		// 2. 检查个人身份哈希是否与队内其他成员冲突（重复成员不得重复计数）。
		identityConflict := false
		hasUniqueIdentity := false
		for _, h := range e.identityHashes {
			if identityHashCounts[h] > 1 {
				identityConflict = true
				break
			}
		}
		if len(e.identityHashes) > 0 && !identityConflict {
			hasUniqueIdentity = true
		}

		if identityConflict {
			e.Value = 0
			e.Valid = false
			e.HideReason = spellTimerEquipHideDuplicateIdentity
			continue
		}

		// 3. 英雄键不唯一且无唯一可验证个人身份时，属于重复/身份不明条目，隐藏个人值且不计入不同成员。
		if !e.UniqueChampionKey && !hasUniqueIdentity {
			e.Value = 0
			e.Valid = false
			e.HideReason = spellTimerEquipHideUnknownIdentity
			continue
		}

		// 通过成员唯一性验证：队内英雄唯一，或虽重复英雄但具唯一可验证个人身份。
		uniqueMembers++
		if e.Valid {
			validMembers++
			if !teamOverflow {
				if e.Value > math.MaxInt-teamTotal {
					teamOverflow = true
				} else {
					teamTotal += e.Value
				}
			}
		}
	}

	// 按归一化英雄键稳定排序，确保输出不依赖接口原始行顺序。
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].normChampKey < entries[j].normChampKey
	})

	out.Players = entries
	out.UniqueMemberCount = uniqueMembers
	out.ValidMemberCount = validMembers
	// 仅当该队恰好存在五位可验证的不同成员、全部成员装备价值有效且合计未溢出时，才展示队伍合计。
	if len(members) == spellTimerEquipmentTeamSize &&
		uniqueMembers == spellTimerEquipmentTeamSize &&
		validMembers == spellTimerEquipmentTeamSize &&
		!teamOverflow {
		out.Total = teamTotal
		out.HasTotal = true
	}
	return out
}

// Team 按阵营名（ORDER / CHAOS，忽略大小写）返回对应队伍的装备价值聚合结果。
func (s spellTimerEquipmentSnapshot) Team(team string) (spellTimerTeamEquipment, bool) {
	switch normalizeSpellTimerEquipmentTeam(team) {
	case "ORDER":
		return s.Order, true
	case "CHAOS":
		return s.Chaos, true
	default:
		return spellTimerTeamEquipment{}, false
	}
}

// TeamTotal 返回指定阵营的队伍装备价值合计；未满足五位可验证不同成员齐全且金额均有效时返回 (0, false)。
func (s spellTimerEquipmentSnapshot) TeamTotal(team string) (int, bool) {
	t, ok := s.Team(team)
	if !ok || !t.HasTotal {
		return 0, false
	}
	return t.Total, true
}

// LookupPlayerByChampion 仅当指定英雄键在该阵营内唯一且装备价值有效时返回个人装备价值；
// 重复英雄、缺失或身份不明一律返回 (0, false)，绝不按顺序猜测。
func (s spellTimerEquipmentSnapshot) LookupPlayerByChampion(team, championKey string) (int, bool) {
	return s.LookupPlayer(team, championKey)
}

// LookupPlayer 按阵营与唯一英雄键或成员身份候选绑定个人装备价值。
// 当英雄键在队内唯一时直接按英雄键匹配；若队内存在重复英雄，仅当身份候选唯一命中一名有效成员时返回。
func (s spellTimerEquipmentSnapshot) LookupPlayer(team, championKey string, identityCandidates ...string) (int, bool) {
	t, ok := s.Team(team)
	if !ok {
		return 0, false
	}
	normChamp := strings.ToLower(strings.TrimSpace(extractSpellTimerChampionKey(championKey)))
	if normChamp == "" {
		normChamp = strings.ToLower(strings.TrimSpace(championKey))
	}

	// 1. 优先按队内唯一英雄键绑定（会话模板标准绑定方式）。
	if normChamp != "" {
		for _, p := range t.Players {
			if p.normChampKey == normChamp && p.UniqueChampionKey {
				if p.Valid {
					return p.Value, true
				}
				return 0, false
			}
		}
	}

	// 2. 英雄键重复或未提供时，仅在调用方提供了能唯一命中该队某成员的身份候选时才绑定。
	if len(identityCandidates) == 0 {
		return 0, false
	}
	var wantHashes []uint64
	for _, cand := range identityCandidates {
		for _, k := range normalizeLiveClientPlayerName(cand) {
			wantHashes = append(wantHashes, hashSpellTimerIdentityKey(k))
		}
	}
	if len(wantHashes) == 0 {
		return 0, false
	}

	matchedIdx := -1
	for i, p := range t.Players {
		if normChamp != "" && p.normChampKey != normChamp {
			continue
		}
		if spellTimerHashesOverlap(p.identityHashes, wantHashes) {
			if matchedIdx >= 0 {
				// 候选身份命中多名成员，存在歧义，拒绝猜测。
				return 0, false
			}
			matchedIdx = i
		}
	}
	if matchedIdx < 0 || !t.Players[matchedIdx].Valid {
		return 0, false
	}
	return t.Players[matchedIdx].Value, true
}

func spellTimerHashesOverlap(a, b []uint64) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}
