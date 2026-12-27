package main

import (
	"strings"
	"sync"
)

// spellTimerUltimatePostEffect 描述「大招持续期间不走冷却（cdstart = post-effect）」的英雄数据。
// 所有条目均逐一核对 League of Legends Wiki 对应 Template:Data 模板，只加进最晚就绪时间（Latest）。
// 持续时间无上限或不可核实的英雄（如 Yorick、Zeri、Tahm Kench、Heimerdinger、Ornn、Sylas）严格不收录。
type spellTimerUltimatePostEffect struct {
	ChampionID   int64
	ChampionKey  string
	Durations    [3]float64 // 对应 R 1/2/3 级（英雄 6/11/16 级）最大持续/延迟进入冷却秒数
	WikiTemplate string
}

var spellTimerUltimatePostEffectTable = []spellTimerUltimatePostEffect{
	// Template:Data Akali/Perfect Execution — 二段重施窗口 10 秒，cdstart = post-effect
	{ChampionID: 84, ChampionKey: "Akali", Durations: [3]float64{10, 10, 10}, WikiTemplate: "Template:Data Akali/Perfect Execution"},
	// Template:Data Akshan/Comeuppance — 引导最长 2.5 秒，cdstart = post-effect
	{ChampionID: 166, ChampionKey: "Akshan", Durations: [3]float64{2.5, 2.5, 2.5}, WikiTemplate: "Template:Data Akshan/Comeuppance"},
	// Template:Data Aurora/Between Worlds — 裂隙持续 2.25/2.75/3.25 秒，cdstart = post-effect
	{ChampionID: 893, ChampionKey: "Aurora", Durations: [3]float64{2.25, 2.75, 3.25}, WikiTemplate: "Template:Data Aurora/Between Worlds"},
	// Template:Data Jarvan IV/Cataclysm — 地形持续 3.5 秒，cdstart = post-effect
	{ChampionID: 59, ChampionKey: "JarvanIV", Durations: [3]float64{3.5, 3.5, 3.5}, WikiTemplate: "Template:Data Jarvan IV/Cataclysm"},
	// Template:Data Jhin/Curtain Call — 引导最长 10 秒，cdstart = post-effect
	{ChampionID: 202, ChampionKey: "Jhin", Durations: [3]float64{10, 10, 10}, WikiTemplate: "Template:Data Jhin/Curtain Call"},
	// Template:Data K'Sante/All Out — 全盛姿态持续 15 秒，cdstart = post-effect
	{ChampionID: 897, ChampionKey: "KSante", Durations: [3]float64{15, 15, 15}, WikiTemplate: "Template:Data K'Sante/All Out"},
	// Template:Data Kayn/Umbral Trespass — 落地后 0.5 秒 + 附身引导最长 2 秒 = 2.5 秒，cdstart = post-effect
	{ChampionID: 141, ChampionKey: "Kayn", Durations: [3]float64{2.5, 2.5, 2.5}, WikiTemplate: "Template:Data Kayn/Umbral Trespass"},
	// Template:Data Lucian/The Culling — 引导最长 3 秒，cdstart = post-effect
	{ChampionID: 236, ChampionKey: "Lucian", Durations: [3]float64{3, 3, 3}, WikiTemplate: "Template:Data Lucian/The Culling"},
	// Template:Data Nocturne/Paranoia — 关灯持续 6 秒，cdstart = post-effect
	{ChampionID: 56, ChampionKey: "Nocturne", Durations: [3]float64{6, 6, 6}, WikiTemplate: "Template:Data Nocturne/Paranoia"},
	// Template:Data Nunu/Absolute Zero — 引导最长 3 秒，cdstart = post-effect
	{ChampionID: 20, ChampionKey: "Nunu", Durations: [3]float64{3, 3, 3}, WikiTemplate: "Template:Data Nunu/Absolute Zero"},
	// Template:Data Poppy/Keeper's Verdict — 蓄力最长 4 秒，cdstart = post-effect
	{ChampionID: 78, ChampionKey: "Poppy", Durations: [3]float64{4, 4, 4}, WikiTemplate: "Template:Data Poppy/Keeper's Verdict"},
	// Template:Data Rengar/Thrill of the Hunt — 持续 12/16/20 秒，cdstart = post-effect
	{ChampionID: 107, ChampionKey: "Rengar", Durations: [3]float64{12, 16, 20}, WikiTemplate: "Template:Data Rengar/Thrill of the Hunt"},
	// Template:Data Riven/Blade of the Exile — 持续 15 秒，cdstart = post-effect
	{ChampionID: 92, ChampionKey: "Riven", Durations: [3]float64{15, 15, 15}, WikiTemplate: "Template:Data Riven/Blade of the Exile"},
	// Template:Data Sion/Unstoppable Onslaught — 冲锋最长 8 秒，cdstart = post-effect
	{ChampionID: 14, ChampionKey: "Sion", Durations: [3]float64{8, 8, 8}, WikiTemplate: "Template:Data Sion/Unstoppable Onslaught"},
	// Template:Data Taliyah/Weaver's Wall — 1 秒引导 + 成墙持续 4 秒 = 5 秒，cdstart = post-effect
	{ChampionID: 163, ChampionKey: "Taliyah", Durations: [3]float64{5, 5, 5}, WikiTemplate: "Template:Data Taliyah/Weaver's Wall"},
	// Template:Data Talon/Shadow Assault — 刀锋停留最长 2.5 秒，cdstart = post-effect
	{ChampionID: 91, ChampionKey: "Talon", Durations: [3]float64{2.5, 2.5, 2.5}, WikiTemplate: "Template:Data Talon/Shadow Assault"},
	// Template:Data Twisted Fate/Destiny — 持续 6/8/10 秒，cdstart = post-effect
	{ChampionID: 4, ChampionKey: "TwistedFate", Durations: [3]float64{6, 8, 10}, WikiTemplate: "Template:Data Twisted Fate/Destiny"},
	// Template:Data Urgot/Fear Beyond Death — 锁链 4 秒 + 处决拉扯 1.5 秒 = 5.5 秒（命中时 post-effect）
	{ChampionID: 6, ChampionKey: "Urgot", Durations: [3]float64{5.5, 5.5, 5.5}, WikiTemplate: "Template:Data Urgot/Fear Beyond Death"},
	// Template:Data Vel'Koz/Life Form Disintegration Ray — 引导最长 2.6 秒，cdstart = post-effect
	{ChampionID: 161, ChampionKey: "Velkoz", Durations: [3]float64{2.6, 2.6, 2.6}, WikiTemplate: "Template:Data Vel'Koz/Life Form Disintegration Ray"},
	// Template:Data Vex/Shadow Surge — 标记持续 4 秒，cdstart = post-effect
	{ChampionID: 711, ChampionKey: "Vex", Durations: [3]float64{4, 4, 4}, WikiTemplate: "Template:Data Vex/Shadow Surge"},
	// Template:Data Viktor/Arcane Storm — 风暴持续 6.5 秒，cdstart = post-effect
	{ChampionID: 112, ChampionKey: "Viktor", Durations: [3]float64{6.5, 6.5, 6.5}, WikiTemplate: "Template:Data Viktor/Arcane Storm"},
	// Template:Data Wukong/Cyclone — 首次释放后 8 秒重施窗口 + 二段最长 2 秒 = 10 秒，cdstart = post-effect
	{ChampionID: 62, ChampionKey: "MonkeyKing", Durations: [3]float64{10, 10, 10}, WikiTemplate: "Template:Data Wukong/Cyclone"},
	// Template:Data Xerath/Rite of the Arcane — 引导最长 10 秒，cdstart = post-effect
	{ChampionID: 101, ChampionKey: "Xerath", Durations: [3]float64{10, 10, 10}, WikiTemplate: "Template:Data Xerath/Rite of the Arcane"},
	// Template:Data Yuumi/Final Chapter — 引导最长 3.5 秒，cdstart = post-effect
	{ChampionID: 350, ChampionKey: "Yuumi", Durations: [3]float64{3.5, 3.5, 3.5}, WikiTemplate: "Template:Data Yuumi/Final Chapter"},
}

var (
	spellTimerUltPostOnce  sync.Once
	spellTimerUltPostByID  map[int64]spellTimerUltimatePostEffect
	spellTimerUltPostByKey map[string]spellTimerUltimatePostEffect
)

func ensureSpellTimerUltPostMaps() {
	spellTimerUltPostOnce.Do(func() {
		spellTimerUltPostByID = make(map[int64]spellTimerUltimatePostEffect, len(spellTimerUltimatePostEffectTable))
		spellTimerUltPostByKey = make(map[string]spellTimerUltimatePostEffect, len(spellTimerUltimatePostEffectTable)+2)
		for _, entry := range spellTimerUltimatePostEffectTable {
			if entry.ChampionID > 0 {
				spellTimerUltPostByID[entry.ChampionID] = entry
			}
			if k := normalizeSpellTimerChampionKey(entry.ChampionKey); k != "" {
				spellTimerUltPostByKey[k] = entry
			}
		}
		// 兼容悟空常见英文别名
		if wk, ok := spellTimerUltPostByID[62]; ok {
			spellTimerUltPostByKey["wukong"] = wk
		}
	})
}

func normalizeSpellTimerChampionKey(key string) string {
	s := strings.ToLower(strings.TrimSpace(key))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// spellTimerUltimatePostEffectDuration 查询英雄大招持续期间不走冷却的最大秒数（rank=1/2/3），未收录返回 0。
func spellTimerUltimatePostEffectDuration(championID int64, championKey string, rank int) float64 {
	ensureSpellTimerUltPostMaps()
	var entry spellTimerUltimatePostEffect
	var found bool
	if championID > 0 {
		entry, found = spellTimerUltPostByID[championID]
	}
	if !found {
		if norm := normalizeSpellTimerChampionKey(championKey); norm != "" {
			entry, found = spellTimerUltPostByKey[norm]
		}
	}
	if !found {
		return 0
	}
	idx := rank - 1
	if idx < 0 {
		idx = 0
	}
	if idx > 2 {
		idx = 2
	}
	return entry.Durations[idx]
}
