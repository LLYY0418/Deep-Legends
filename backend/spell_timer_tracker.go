package main

import (
	"math"
	"sort"
	"sync"
)

const (
	// 同一技能 10 秒内重复点击视为误触忽略；超过 10 秒视为重新计时。
	spellTimerRepeatIgnoreWindow = 10.0
	// 通过对局内两次点击间隔推断出星界洞悉时的来源标识。
	spellTimerCosmicSourceInferred = "inferred"
)

// 召唤师峡谷召唤师技能默认基础冷却（秒），与工单第 4 节核对一致。
var spellTimerDefaultBaseCooldowns = map[string]float64{
	"SummonerFlash":    300,
	"SummonerTeleport": 300,
	"SummonerBoost":    240,
	"SummonerExhaust":  240,
	"SummonerHaste":    240,
	"SummonerHeal":     240,
	"SummonerBarrier":  180,
	"SummonerDot":      180,
}

type spellTimerTrackedEnemy struct {
	ID           int
	Champion     string
	Level        int
	Items        []int
	Cosmic       spellTimerCosmic
	CosmicSource string
	Unsealed     bool
	Spells       [2]string // Spells 为归并后的键
	Position     string    // 可选：TOP 时影响 10 分钟后强化传送最早冷却
	RuneTrees    [2]int    // 可选：全 0 时按可能含启迪系处理，由 Cosmic 字段决定
}

type spellTimerClickOutcome string

const (
	spellTimerOutcomeRecorded        spellTimerClickOutcome = "recorded"
	spellTimerOutcomeRepeatIgnored   spellTimerClickOutcome = "repeat-ignored"
	spellTimerOutcomeRestarted       spellTimerClickOutcome = "restarted"
	spellTimerOutcomeCanceled        spellTimerClickOutcome = "canceled"
	spellTimerOutcomeNothingToCancel spellTimerClickOutcome = "nothing-to-cancel"
	spellTimerOutcomeUnsupported     spellTimerClickOutcome = "unsupported"
)

type spellTimerSpellView struct {
	Key          string
	Earliest     float64
	Latest       float64
	State        spellTimerState
	Progress     float64
	Remaining    float64
	Haste        float64
	CosmicSource string
}

type spellTimerEnemyView struct {
	EnemyID      int
	Champion     string
	Cosmic       spellTimerCosmic
	CosmicSource string
	Spells       []spellTimerSpellView
}

type spellTimerBootsUpgrade struct {
	at    float64
	boots float64
}

type spellTimerRecord struct {
	key              string
	clickAt          float64
	cast             spellTimerCast
	ready            spellTimerReady
	maxBoots         float64 // 记录期间出现过的最大鞋子急速，用于星界洞悉推断
	bootsUpgrades    []spellTimerBootsUpgrade
	inferredCosmic   bool
	prevCosmic       spellTimerCosmic
	prevCosmicSource string
}

type spellTimerEnemyState struct {
	info    spellTimerTrackedEnemy
	records map[string]*spellTimerRecord
}

type spellTimerTracker struct {
	mu            sync.RWMutex
	enemies       map[int]*spellTimerEnemyState
	baseCooldowns map[string]float64
}

func newSpellTimerTracker(enemies []spellTimerTrackedEnemy) *spellTimerTracker {
	t := &spellTimerTracker{
		enemies:       make(map[int]*spellTimerEnemyState, len(enemies)),
		baseCooldowns: make(map[string]float64, len(spellTimerDefaultBaseCooldowns)),
	}
	for k, v := range spellTimerDefaultBaseCooldowns {
		t.baseCooldowns[k] = v
	}
	for _, e := range enemies {
		t.enemies[e.ID] = &spellTimerEnemyState{
			info:    cloneSpellTimerEnemy(e),
			records: make(map[string]*spellTimerRecord),
		}
	}
	return t
}

// SetBaseCooldowns 允许外部用客户端 summoner-spells.json 覆盖默认基础冷却表。
func (t *spellTimerTracker) SetBaseCooldowns(base map[string]float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for raw, sec := range base {
		if sec <= 0 {
			continue
		}
		if key, ok := canonicalSpellTimerKey(raw); ok {
			t.baseCooldowns[key] = sec
		}
	}
}

func cloneSpellTimerEnemy(e spellTimerTrackedEnemy) spellTimerTrackedEnemy {
	out := e
	if len(e.Items) > 0 {
		out.Items = append([]int(nil), e.Items...)
	} else {
		out.Items = nil
	}
	return out
}

func spellTimerEffectiveTrees(trees [2]int) [2]int {
	if trees[0] == 0 && trees[1] == 0 {
		return [2]int{spellTimerInspirationTree, 0}
	}
	return trees
}

func (t *spellTimerTracker) buildCast(enemy *spellTimerEnemyState, key string, at float64) (spellTimerCast, bool) {
	base := t.baseCooldowns[key]
	if base <= 0 {
		return spellTimerCast{}, false
	}
	keystone := 0
	if enemy.info.Unsealed {
		keystone = spellTimerSpellbook
	}
	return spellTimerCast{
		SpellKey:    key,
		BaseSeconds: base,
		At:          at,
		Level:       enemy.info.Level,
		Position:    enemy.info.Position,
		ItemIDs:     append([]int(nil), enemy.info.Items...),
		Keystone:    keystone,
		RuneTrees:   spellTimerEffectiveTrees(enemy.info.RuneTrees),
		Cosmic:      enemy.info.Cosmic,
	}, true
}

func recomputeSpellTimerRecord(rec *spellTimerRecord, cosmic spellTimerCosmic) {
	rec.cast.Cosmic = cosmic
	ready, ok := computeSpellTimerReady(rec.cast)
	if !ok {
		return
	}
	for _, up := range rec.bootsUpgrades {
		ready = ready.withLaterBoots(up.at, up.boots)
	}
	rec.ready = ready
}

// UpdateEnemy 更新敌人的等级、装备、技能等信息；鞋子变好时只提前最早时间。
func (t *spellTimerTracker) UpdateEnemy(now float64, e spellTimerTrackedEnemy) {
	t.mu.Lock()
	defer t.mu.Unlock()

	st, ok := t.enemies[e.ID]
	if !ok {
		t.enemies[e.ID] = &spellTimerEnemyState{
			info:    cloneSpellTimerEnemy(e),
			records: make(map[string]*spellTimerRecord),
		}
		return
	}

	prevCosmic, prevSource := st.info.Cosmic, st.info.CosmicSource
	updated := cloneSpellTimerEnemy(e)
	// 不允许外部传入的未知态覆盖已经确认的星界洞悉结论。
	if updated.Cosmic == spellTimerCosmicUnknown && prevCosmic != spellTimerCosmicUnknown {
		updated.Cosmic = prevCosmic
		updated.CosmicSource = prevSource
	}
	if updated.Position == "" && st.info.Position != "" {
		updated.Position = st.info.Position
	}
	if updated.RuneTrees == ([2]int{}) && st.info.RuneTrees != ([2]int{}) {
		updated.RuneTrees = st.info.RuneTrees
	}
	st.info = updated

	newBoots := spellTimerBoots(st.info.Items)
	for _, rec := range st.records {
		if newBoots > rec.maxBoots {
			rec.maxBoots = newBoots
		}
		if newBoots > rec.ready.BootsHaste {
			rec.bootsUpgrades = append(rec.bootsUpgrades, spellTimerBootsUpgrade{at: now, boots: newBoots})
			rec.ready = rec.ready.withLaterBoots(now, newBoots)
		}
	}
}

// SetCosmic 设置敌人的星界洞悉结论（如 spectator / history），并重算正在走的技能。
func (t *spellTimerTracker) SetCosmic(enemyID int, c spellTimerCosmic, source string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	st, ok := t.enemies[enemyID]
	if !ok {
		return
	}
	st.info.Cosmic = c
	st.info.CosmicSource = source
	for _, rec := range st.records {
		recomputeSpellTimerRecord(rec, c)
	}
}

// Record 记录敌人某技能被点击使用；10 秒内重复忽略，超过 10 秒重新计时并尝试推断星界洞悉。
func (t *spellTimerTracker) Record(enemyID int, rawSpell string, tTab, tClick float64) spellTimerClickOutcome {
	t.mu.Lock()
	defer t.mu.Unlock()

	key, ok := canonicalSpellTimerKey(rawSpell)
	if !ok {
		return spellTimerOutcomeUnsupported
	}
	st, exists := t.enemies[enemyID]
	if !exists {
		return spellTimerOutcomeUnsupported
	}

	at := spellTimerCastTime(tTab, tClick)
	prev, hasPrev := st.records[key]
	if hasPrev {
		if diff := tClick - prev.clickAt; diff >= 0 && diff <= spellTimerRepeatIgnoreWindow {
			return spellTimerOutcomeRepeatIgnored
		}
	}

	var inferred bool
	var prevCosmic spellTimerCosmic
	var prevSource string

	if hasPrev && st.info.Cosmic == spellTimerCosmicUnknown && !st.info.Unsealed {
		bootsNow := math.Max(prev.maxBoots, spellTimerBoots(st.info.Items))
		if confirmsSpellTimerCosmic(prev.cast, prev.ready, at, bootsNow) {
			inferred = true
			prevCosmic = st.info.Cosmic
			prevSource = st.info.CosmicSource
			st.info.Cosmic = spellTimerCosmicYes
			st.info.CosmicSource = spellTimerCosmicSourceInferred
			// 推断确认后，重算该敌人其他正在走的技能。
			for otherKey, otherRec := range st.records {
				if otherKey == key {
					continue
				}
				recomputeSpellTimerRecord(otherRec, spellTimerCosmicYes)
			}
		}
	}

	cast, ok := t.buildCast(st, key, at)
	if !ok {
		return spellTimerOutcomeUnsupported
	}
	ready, ok := computeSpellTimerReady(cast)
	if !ok {
		return spellTimerOutcomeUnsupported
	}

	st.records[key] = &spellTimerRecord{
		key:              key,
		clickAt:          tClick,
		cast:             cast,
		ready:            ready,
		maxBoots:         ready.BootsHaste,
		inferredCosmic:   inferred,
		prevCosmic:       prevCosmic,
		prevCosmicSource: prevSource,
	}

	if hasPrev {
		return spellTimerOutcomeRestarted
	}
	return spellTimerOutcomeRecorded
}

// Cancel 取消敌人某技能的计时记录；若该次点击曾触发星界洞悉推断，则一并撤回并重算其他技能。
func (t *spellTimerTracker) Cancel(enemyID int, rawSpell string) spellTimerClickOutcome {
	t.mu.Lock()
	defer t.mu.Unlock()

	key, ok := canonicalSpellTimerKey(rawSpell)
	if !ok {
		return spellTimerOutcomeUnsupported
	}
	st, exists := t.enemies[enemyID]
	if !exists {
		return spellTimerOutcomeNothingToCancel
	}
	rec, hasRec := st.records[key]
	if !hasRec {
		return spellTimerOutcomeNothingToCancel
	}

	delete(st.records, key)

	if rec.inferredCosmic && st.info.CosmicSource == spellTimerCosmicSourceInferred {
		st.info.Cosmic = rec.prevCosmic
		st.info.CosmicSource = rec.prevCosmicSource
		for _, otherRec := range st.records {
			recomputeSpellTimerRecord(otherRec, st.info.Cosmic)
		}
	}
	return spellTimerOutcomeCanceled
}

// HasAny 返回当前是否存在任意一条进行中或已记录的技能计时。
func (t *spellTimerTracker) HasAny() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, st := range t.enemies {
		if len(st.records) > 0 {
			return true
		}
	}
	return false
}

// Snapshot 按敌人 ID 升序返回所有存在记录的敌人视图。
func (t *spellTimerTracker) Snapshot(now float64) []spellTimerEnemyView {
	t.mu.RLock()
	defer t.mu.RUnlock()

	ids := make([]int, 0, len(t.enemies))
	for id, st := range t.enemies {
		if len(st.records) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)

	views := make([]spellTimerEnemyView, 0, len(ids))
	for _, id := range ids {
		st := t.enemies[id]
		orderedKeys := orderedSpellTimerKeys(st)
		spells := make([]spellTimerSpellView, 0, len(orderedKeys))
		for _, k := range orderedKeys {
			rec := st.records[k]
			spells = append(spells, buildSpellTimerSpellView(rec, st.info.CosmicSource, now))
		}
		views = append(views, spellTimerEnemyView{
			EnemyID:      id,
			Champion:     st.info.Champion,
			Cosmic:       st.info.Cosmic,
			CosmicSource: st.info.CosmicSource,
			Spells:       spells,
		})
	}
	return views
}

func orderedSpellTimerKeys(st *spellTimerEnemyState) []string {
	seen := make(map[string]bool, len(st.records))
	out := make([]string, 0, len(st.records))
	for _, s := range st.info.Spells {
		if s != "" && !seen[s] {
			if _, ok := st.records[s]; ok {
				out = append(out, s)
				seen[s] = true
			}
		}
	}
	var extra []string
	for k := range st.records {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

func buildSpellTimerSpellView(rec *spellTimerRecord, cosmicSource string, now float64) spellTimerSpellView {
	state := rec.ready.state(now)
	var progress, remaining float64
	switch state {
	case spellTimerUp:
		progress = 1
		remaining = 0
	case spellTimerMaybe:
		progress = 1
		remaining = math.Max(0, rec.ready.Latest-now)
	default:
		remaining = math.Max(0, rec.ready.Earliest-now)
		total := rec.ready.Earliest - rec.cast.At
		if total <= 0 {
			progress = 1
		} else {
			progress = (now - rec.cast.At) / total
			if progress < 0 {
				progress = 0
			} else if progress > 1 {
				progress = 1
			}
		}
	}
	haste := rec.ready.HasteFast
	if rec.ready.CosmicOpen {
		haste = rec.ready.BootsHaste
	}
	return spellTimerSpellView{
		Key:          rec.key,
		Earliest:     rec.ready.Earliest,
		Latest:       rec.ready.Latest,
		State:        state,
		Progress:     progress,
		Remaining:    remaining,
		Haste:        haste,
		CosmicSource: cosmicSource,
	}
}
