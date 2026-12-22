package main

import (
	"math"
	"strings"
)

// 敌方召唤师技能冷却计算（只用于召唤师峡谷）。
// 冷却 = 基础冷却 * 100 / (100 + 召唤师技能急速)，急速先相加。技能急速（影响 QWER）与此无关，不得混用。
const (
	spellTimerInspirationTree = 8300 // 启迪系；星界洞悉（8347）只在这一系
	spellTimerSpellbook       = 8360 // 启封的秘籍
	spellTimerCosmicHaste     = 18.0
	spellTimerUnleashedAt     = 600.0 // 10:00 起传送变强化传送
	spellTimerUnleashedLv1    = 330.0
	spellTimerUnleashedLv18   = 240.0
	spellTimerTopQuestCut     = 30.0 // 上路任务完成后再少 30 秒；接口看不到是否完成，只放进最早时间
	spellTimerTeleportTail    = 4.0  // 传送落地后才进冷却，点的时候可能还在读条，只放进最晚时间
	spellTimerTabTrust        = 3.0  // 按下 Tab 后 3 秒内点的，用按下 Tab 的时刻
	spellTimerInferMargin     = 5.0
)

var spellTimerItemHaste = map[int]float64{3158: 10, 3171: 20} // 明朗之靴、它的升级鞋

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
	SpellKey    string // SummonerFlash 等，先经 canonicalSpellTimerKey
	BaseSeconds float64
	At          float64 // spellTimerCastTime 的结果
	Level       int
	Position    string
	ItemIDs     []int
	Keystone    int
	RuneTrees   [2]int
	Cosmic      spellTimerCosmic
}

type spellTimerReady struct {
	Earliest, Latest       float64
	HasteFast, HasteSlow   float64
	BootsHaste             float64
	CosmicOpen, Inferrable bool // CosmicOpen：还不知道有没有星界洞悉
}

// canonicalSpellTimerKey 归并会变形的技能；海克斯闪现罗网只在闪现冷却时出现，点它不算用闪现。
func canonicalSpellTimerKey(raw string) (key string, ok bool) {
	switch {
	case strings.Contains(raw, "HextechFlashtraption"), strings.Contains(raw, "Smite"), strings.Contains(raw, "_Jade"):
		return "", false
	case strings.Contains(raw, "SummonerTeleport"):
		return "SummonerTeleport", true
	case strings.Contains(raw, "SummonerFlash"):
		return "SummonerFlash", true
	}
	for _, k := range []string{"SummonerDot", "SummonerBarrier", "SummonerExhaust", "SummonerHeal", "SummonerHaste", "SummonerBoost"} {
		if strings.Contains(raw, k) {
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

func spellTimerUnleashed(level int) float64 {
	l := float64(min(max(level, 1), 18))
	return spellTimerUnleashedLv1 - (spellTimerUnleashedLv1-spellTimerUnleashedLv18)*(l-1)/17
}

func computeSpellTimerReady(c spellTimerCast) (spellTimerReady, bool) {
	if c.BaseSeconds <= 0 || c.At < 0 {
		return spellTimerReady{}, false
	}
	boots := spellTimerBoots(c.ItemIDs)
	hasTree := c.RuneTrees[0] == spellTimerInspirationTree || c.RuneTrees[1] == spellTimerInspirationTree
	slowH, fastH := boots, boots
	open := false
	switch {
	case !hasTree || c.Cosmic == spellTimerCosmicNo:
	case c.Cosmic == spellTimerCosmicYes:
		slowH, fastH = boots+spellTimerCosmicHaste, boots+spellTimerCosmicHaste
	default:
		fastH, open = boots+spellTimerCosmicHaste, true
	}
	slow, fast, tail := c.BaseSeconds, c.BaseSeconds, 0.0
	tp := c.SpellKey == "SummonerTeleport"
	top := strings.EqualFold(c.Position, "TOP")
	if tp {
		tail = spellTimerTeleportTail
		if c.At >= spellTimerUnleashedAt {
			slow = spellTimerUnleashed(c.Level)
			fast = slow
			if top {
				fast -= spellTimerTopQuestCut
			}
		}
	}
	r := spellTimerReady{
		Earliest: c.At + spellTimerHasted(fast, fastH), Latest: c.At + tail + spellTimerHasted(slow, slowH),
		HasteFast: fastH, HasteSlow: slowH, BootsHaste: boots, CosmicOpen: open,
		Inferrable: open && !tp && c.Keystone != spellTimerSpellbook,
	}
	if tp && c.At < spellTimerUnleashedAt {
		// 10:00 变形时剩余冷却不会超过强化传送的冷却
		r.Earliest = math.Min(r.Earliest, spellTimerUnleashedAt+spellTimerHasted(spellTimerUnleashed(c.Level), fastH))
	}
	return r, true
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

// withLaterBoots：冷却中途买了鞋。剩余冷却会不会跟着缩短还没有实测，所以只提前最早时间，最晚时间不动。
func (r spellTimerReady) withLaterBoots(now, boots float64) spellTimerReady {
	if boots <= r.BootsHaste {
		return r
	}
	d := boots - r.BootsHaste
	if now < r.Earliest {
		r.Earliest = now + (r.Earliest-now)*(100+r.HasteFast)/(100+r.HasteFast+d)
	}
	r.HasteFast, r.BootsHaste = r.HasteFast+d, boots
	return r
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

func spellTimerQueueAllowed(queueID int64, mapID int, gameMode string) bool {
	if mapID != 11 {
		return false
	}
	switch queueID {
	case 400, 420, 430, 440, 480, 490:
		return true
	}
	return strings.EqualFold(gameMode, "PRACTICETOOL")
}
