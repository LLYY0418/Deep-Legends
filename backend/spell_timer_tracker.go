package main

import (
	"math"
	"sort"
	"strings"
	"sync"
)

const (
	// 同一技能 0.3 秒内重复点击视为手抖双击忽略；超过 0.3 秒一律重新计时。
	spellTimerRepeatIgnoreWindow = 0.3
	// 距上一次点击不足 10 秒的重复点击视为修正，不触发新的星界洞悉推断并保留撤回链。
	spellTimerCorrectionWindow = 10.0
	// 通过对局内两次点击间隔推断出星界洞悉时的来源标识。
	spellTimerCosmicSourceInferred = "inferred"
)

// 召唤师峡谷召唤师技能默认基础冷却（秒），与工单第 4 节核对一致。
var spellTimerDefaultBaseCooldowns = map[string]float64{
	"SummonerFlash":            300,
	"SummonerTeleport":         300,
	"SummonerBoost":            240,
	"SummonerExhaust":          240,
	"SummonerHaste":            240,
	"SummonerHeal":             240,
	"SummonerBarrier":          180,
	"SummonerDot":              180,
	spellTimerKeyQuestTeleport: spellTimerQuestTeleportBase,
}

type spellTimerTrackedEnemy struct {
	ID                   int
	ChampionID           int64
	Champion             string
	Level                int
	Items                []int
	Cosmic               spellTimerCosmic
	CosmicSource         string
	Keystone             int
	Unsealed             bool
	Spells               [2]string // Spells 为归并后的键
	Position             string    // 可选：TOP/JUNGLE/MIDDLE 等
	RuneTrees            [2]int    // 可选：全 0 时按可能含启迪系处理，由 Cosmic 字段决定
	Perks                spellTimerEnemyPerks
	UltimateSpec         spellTimerUltimateSpec
	HasUltSpec           bool
	TopQuestLit          spellTimerTriState
	UltimateHunterStacks int
	TakedownTimes        []float64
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
	HasteFast    float64
	HasteSlow    float64
	BaseSeconds  float64
	CosmicSource string
	IconKey      string // 可选：大招使用每个敌人独立图标键（如 Ultimate:84）
	TimeUnknown  bool   // P1：无对局时间模式（仅显示剩余时间，读到对局时间后自动切换就绪时刻）
}

type spellTimerEnemyView struct {
	EnemyID      int
	Champion     string
	ChampionID   int64
	Cosmic       spellTimerCosmic
	CosmicSource string
	Spells       []spellTimerSpellView
}

// spellTimerReadyDiag 汇总单条计时记录用于 spell_timer_ready 诊断的结构化信息（不含玩家名字）。
type spellTimerReadyDiag struct {
	Spell         string
	Level         int
	Position      string
	PrimaryTree   int
	SecondaryTree int
	Keystone      int
	BaseCD        float64
	Earliest      float64
	Latest        float64
	Haste         float64
	HasteFast     float64
	HasteSlow     float64
	HasteSources  map[string]any
	CosmicSource  string
	TopQuestLit   string
}

type spellTimerRecord struct {
	key               string
	clickAt           float64
	cast              spellTimerCast
	ready             spellTimerReady
	maxBoots          float64 // 记录期间出现过的最大鞋子急速，用于星界洞悉推断
	inferredCosmic    bool
	prevCosmic        spellTimerCosmic
	prevCosmicSource  string
	topQuestLitAtCast spellTimerTriState // P5：记录施放当时的上路任务状态快照（unknown / no / yes）

	// P1 无对局时间时的相对计时字段（单调时钟 QPC 秒）
	timeUnknown  bool
	castMonoSec  float64
	clickMonoSec float64
	earliestRel  float64
	latestRel    float64
}

type spellTimerEnemyState struct {
	info       spellTimerTrackedEnemy
	records    map[string]*spellTimerRecord
	lastTabQPC map[string]int64 // 按技能归并键记录最近一次操作（左键或右键）所属的 Tab 按下标识
}

type spellTimerTracker struct {
	mu            sync.RWMutex
	enemies       map[int]*spellTimerEnemyState
	baseCooldowns map[string]float64
	hasteCatalog  *spellTimerHasteCatalog
	hextechDrakes int
}

func newSpellTimerTracker(enemies []spellTimerTrackedEnemy) *spellTimerTracker {
	t := &spellTimerTracker{
		enemies:       make(map[int]*spellTimerEnemyState, len(enemies)),
		baseCooldowns: make(map[string]float64, len(spellTimerDefaultBaseCooldowns)),
		hasteCatalog:  defaultSpellTimerHasteCatalog(),
	}
	for k, v := range spellTimerDefaultBaseCooldowns {
		t.baseCooldowns[k] = v
	}
	for _, e := range enemies {
		t.enemies[e.ID] = &spellTimerEnemyState{
			info:       cloneSpellTimerEnemy(e),
			records:    make(map[string]*spellTimerRecord),
			lastTabQPC: make(map[string]int64),
		}
	}
	return t
}

// SetHasteCatalog 注入从客户端 items.json / perks.json 解析出的急速目录。
func (t *spellTimerTracker) SetHasteCatalog(cat *spellTimerHasteCatalog) {
	if cat == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hasteCatalog = cat
}

// SetBaseCooldowns 允许外部用客户端 summoner-spells.json 覆盖默认基础冷却表。
func (t *spellTimerTracker) SetBaseCooldowns(base map[string]float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for raw, sec := range base {
		if sec <= 0 {
			continue
		}
		if key, ok := canonicalSpellTimerKey(raw); ok && key != spellTimerKeyQuestTeleport && key != spellTimerKeyUltimate {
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
	if len(e.TakedownTimes) > 0 {
		out.TakedownTimes = append([]float64(nil), e.TakedownTimes...)
	} else {
		out.TakedownTimes = nil
	}
	return out
}

func spellTimerEffectiveTrees(trees [2]int) [2]int {
	if trees[0] == 0 && trees[1] == 0 {
		return [2]int{spellTimerInspirationTree, 0}
	}
	return trees
}

func (t *spellTimerTracker) buildCast(enemy *spellTimerEnemyState, key string, at float64) (spellTimerCast, string, bool) {
	cat := t.hasteCatalog
	if cat == nil {
		cat = defaultSpellTimerHasteCatalog()
	}
	keystone := enemy.info.Keystone
	if keystone == 0 && enemy.info.Unsealed {
		keystone = spellTimerSpellbook
	}

	if key == spellTimerKeyUltimate {
		if !enemy.info.HasUltSpec {
			return spellTimerCast{}, "no-ult-spec", false
		}
		baseCD, reason, ok := classifySpellTimerUltimate(enemy.info.UltimateSpec, enemy.info.Level)
		if !ok {
			return spellTimerCast{}, reason, false
		}
		rank := spellTimerUltimateRank(enemy.info.Level)
		postEff := spellTimerUltimatePostEffectDuration(enemy.info.ChampionID, enemy.info.Champion, rank)
		return spellTimerCast{
			SpellKey:             spellTimerKeyUltimate,
			BaseSeconds:          baseCD,
			At:                   at,
			Level:                enemy.info.Level,
			Position:             enemy.info.Position,
			ItemIDs:              append([]int(nil), enemy.info.Items...),
			Keystone:             keystone,
			RuneTrees:            enemy.info.RuneTrees,
			Cosmic:               enemy.info.Cosmic,
			ShardHaste:           enemy.info.Perks.ShardHaste,
			Transcendence:        enemy.info.Perks.Transcendence,
			JackOfAllTrades:      enemy.info.Perks.JackOfAllTrades,
			UltimateHunter:       enemy.info.Perks.UltimateHunter,
			UltimateHunterStacks: enemy.info.UltimateHunterStacks,
			HextechDrakes:        t.hextechDrakes,
			TopQuestLit:          enemy.info.TopQuestLit,
			PostEffectSeconds:    postEff,
			AxiomKillTimes:       append([]float64(nil), enemy.info.TakedownTimes...),
			HasteCatalog:         cat,
		}, "", true
	}

	base := t.baseCooldowns[key]
	if key == spellTimerKeyQuestTeleport && base <= 0 {
		base = spellTimerQuestTeleportBase
	}
	if base <= 0 {
		return spellTimerCast{}, "unsupported", false
	}
	return spellTimerCast{
		SpellKey:     key,
		BaseSeconds:  base,
		At:           at,
		Level:        enemy.info.Level,
		Position:     enemy.info.Position,
		ItemIDs:      append([]int(nil), enemy.info.Items...),
		Keystone:     keystone,
		RuneTrees:    spellTimerEffectiveTrees(enemy.info.RuneTrees),
		Cosmic:       enemy.info.Cosmic,
		TopQuestLit:  enemy.info.TopQuestLit,
		HasteCatalog: cat,
	}, "", true
}

// applyTopQuestSnapshotToRecord 按 P5 规则将新读到的上路任务点亮状态应用到单条传送记录：
// 1. 施放时确定未点亮（no）：后续点亮绝不改变本次冷却；
// 2. 施放时未知（unknown）：后续读到确定未点亮（no）可收窄为未点亮；读到已点亮（yes）则保留 unknown（最早减 30s、最晚不减 30s）；
// 3. 施放时已点亮（yes）：保持早晚均减 30s。
func applyTopQuestSnapshotToRecord(rec *spellTimerRecord, newLit spellTimerTriState) bool {
	if rec == nil || rec.key != "SummonerTeleport" {
		return false
	}
	if rec.topQuestLitAtCast == spellTimerTriUnknown && newLit == spellTimerTriNo {
		rec.topQuestLitAtCast = spellTimerTriNo
		rec.cast.TopQuestLit = spellTimerTriNo
		return true
	}
	rec.cast.TopQuestLit = rec.topQuestLitAtCast
	return false
}

func recomputeSpellTimerRecord(rec *spellTimerRecord, cosmic spellTimerCosmic) {
	rec.cast.Cosmic = cosmic
	rec.cast.TopQuestLit = rec.topQuestLitAtCast
	ready, ok := computeSpellTimerReady(rec.cast)
	if !ok {
		return
	}
	rec.ready = ready
	if rec.timeUnknown {
		rec.earliestRel = ready.Earliest
		rec.latestRel = ready.Latest
	}
}

func recomputeSpellTimerRecordPerks(rec *spellTimerRecord, info spellTimerTrackedEnemy, cat *spellTimerHasteCatalog) {
	rec.cast.Cosmic = info.Cosmic
	rec.cast.ShardHaste = info.Perks.ShardHaste
	rec.cast.Transcendence = info.Perks.Transcendence
	rec.cast.JackOfAllTrades = info.Perks.JackOfAllTrades
	rec.cast.UltimateHunter = info.Perks.UltimateHunter
	applyTopQuestSnapshotToRecord(rec, info.TopQuestLit)
	if cat != nil {
		rec.cast.HasteCatalog = cat
	}
	ready, ok := computeSpellTimerReady(rec.cast)
	if !ok {
		return
	}
	rec.ready = ready
	if rec.timeUnknown {
		rec.earliestRel = ready.Earliest
		rec.latestRel = ready.Latest
	}
}

// UpdateEnemy 更新敌人的等级、装备、技能等信息；正在走的冷却不因买鞋变化，只记录期间最大鞋子急速用于星界洞悉推断。
func (t *spellTimerTracker) UpdateEnemy(now float64, e spellTimerTrackedEnemy) {
	t.mu.Lock()
	defer t.mu.Unlock()

	st, ok := t.enemies[e.ID]
	if !ok {
		t.enemies[e.ID] = &spellTimerEnemyState{
			info:       cloneSpellTimerEnemy(e),
			records:    make(map[string]*spellTimerRecord),
			lastTabQPC: make(map[string]int64),
		}
		return
	}

	prev := st.info
	updated := cloneSpellTimerEnemy(e)
	// 保留已确认的符文、英雄 ID、大招规格、任务点亮状态、终极猎人层数与击杀时刻
	if updated.Cosmic == spellTimerCosmicUnknown && prev.Cosmic != spellTimerCosmicUnknown {
		updated.Cosmic = prev.Cosmic
		updated.CosmicSource = prev.CosmicSource
	}
	if updated.Perks == (spellTimerEnemyPerks{}) && prev.Perks != (spellTimerEnemyPerks{}) {
		updated.Perks = prev.Perks
	}
	if updated.ChampionID == 0 && prev.ChampionID != 0 {
		updated.ChampionID = prev.ChampionID
	}
	if !updated.HasUltSpec && prev.HasUltSpec {
		updated.UltimateSpec = prev.UltimateSpec
		updated.HasUltSpec = true
	}
	if updated.TopQuestLit == spellTimerTriUnknown && prev.TopQuestLit != spellTimerTriUnknown {
		updated.TopQuestLit = prev.TopQuestLit
	}
	if updated.UltimateHunterStacks == 0 && prev.UltimateHunterStacks > 0 {
		updated.UltimateHunterStacks = prev.UltimateHunterStacks
	}
	if len(updated.TakedownTimes) == 0 && len(prev.TakedownTimes) > 0 {
		updated.TakedownTimes = append([]float64(nil), prev.TakedownTimes...)
	}
	if updated.Position == "" && prev.Position != "" {
		updated.Position = prev.Position
	}
	if updated.RuneTrees == ([2]int{}) && prev.RuneTrees != ([2]int{}) {
		updated.RuneTrees = prev.RuneTrees
	}
	if updated.Keystone == 0 && prev.Keystone != 0 {
		updated.Keystone = prev.Keystone
	}
	st.info = updated

	newBoots := spellTimerBootsWithCatalog(st.info.Items, t.hasteCatalog)
	for _, rec := range st.records {
		if newBoots > rec.maxBoots {
			rec.maxBoots = newBoots
		}
	}
}

// SetEnemyChampionInfo 写入敌人的英雄 ID 与 R 技能规格。
func (t *spellTimerTracker) SetEnemyChampionInfo(enemyID int, championID int64, spec spellTimerUltimateSpec, hasSpec bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.enemies[enemyID]
	if !ok {
		return
	}
	if championID > 0 {
		st.info.ChampionID = championID
	}
	if hasSpec {
		st.info.UltimateSpec = spec
		st.info.HasUltSpec = true
	}
}

// SetEnemyTopQuestLit 更新敌方上路任务图标是否点亮，并按 P5 快照规则决定是否收窄正在冷却的传送记录。
func (t *spellTimerTracker) SetEnemyTopQuestLit(enemyID int, lit spellTimerTriState) {
	if lit == spellTimerTriUnknown {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.enemies[enemyID]
	if !ok {
		return
	}
	// 一旦确认点亮就单调保持点亮，避免遮挡帧误翻回暗态
	if st.info.TopQuestLit == spellTimerTriYes && lit == spellTimerTriNo {
		return
	}
	if st.info.TopQuestLit == lit {
		return
	}
	st.info.TopQuestLit = lit
	if rec, exists := st.records["SummonerTeleport"]; exists {
		if applyTopQuestSnapshotToRecord(rec, lit) {
			recomputeSpellTimerRecordPerks(rec, st.info, t.hasteCatalog)
		}
	}
}

// SetEnemyPerks 一次写入敌人的完整符文确认结果（spectator-v5 或历史缓存）并重算正在走的技能。
func (t *spellTimerTracker) SetEnemyPerks(enemyID int, perks spellTimerEnemyPerks) {
	t.mu.Lock()
	defer t.mu.Unlock()

	st, ok := t.enemies[enemyID]
	if !ok {
		return
	}
	if perks.Cosmic != spellTimerCosmicUnknown {
		st.info.Cosmic = perks.Cosmic
		if perks.Source != "" {
			st.info.CosmicSource = perks.Source
		}
	}
	if perks.ShardHaste != spellTimerTriUnknown {
		st.info.Perks.ShardHaste = perks.ShardHaste
	}
	if perks.Transcendence != spellTimerTriUnknown {
		st.info.Perks.Transcendence = perks.Transcendence
	}
	if perks.JackOfAllTrades != spellTimerTriUnknown {
		st.info.Perks.JackOfAllTrades = perks.JackOfAllTrades
	}
	if perks.UltimateHunter != spellTimerTriUnknown {
		st.info.Perks.UltimateHunter = perks.UltimateHunter
	}
	if perks.Source != "" {
		st.info.Perks.Source = perks.Source
	}
	for _, rec := range st.records {
		recomputeSpellTimerRecordPerks(rec, st.info, t.hasteCatalog)
	}
}

// UpdateEventSummary 应用按下 Tab 时读取的 eventdata 汇总：更新海克斯龙条数、终极猎人不同目标数，
// 并对正在走冷却且持有公理圆弧的大招实时应用击杀返还缩短剩余冷却。
func (t *spellTimerTracker) UpdateEventSummary(summary spellTimerEventSummary) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.hextechDrakes = summary.EnemyHextechDrakes
	for _, st := range t.enemies {
		key := strings.ToLower(strings.TrimSpace(st.info.Champion))
		if key == "" {
			continue
		}
		if n, ok := summary.UniqueTakedownsByChamp[key]; ok {
			st.info.UltimateHunterStacks = n
		}
		if times, ok := summary.TakedownTimesByChamp[key]; ok {
			st.info.TakedownTimes = append([]float64(nil), times...)
		}
		// 若该敌人的大招正在走冷却且持有公理圆弧，幂等重算大招释放后的参与击杀返还
		if rec, exists := st.records[spellTimerKeyUltimate]; exists && !rec.timeUnknown {
			rec.cast.AxiomKillTimes = append([]float64(nil), st.info.TakedownTimes...)
			if ready, ok := computeSpellTimerReady(rec.cast); ok {
				rec.ready = ready
			}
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

// Record 记录敌人某技能被点击使用：0.3 秒内双击防抖忽略，超过 0.3 秒立即重新计时；
// 同一次按住 Tab 期间同一敌人同一技能已有操作时改用点击时刻；距上次不足 10 秒视为修正，不触发新推断并保留撤回链。
func (t *spellTimerTracker) Record(enemyID int, rawSpell string, tTab, tClick float64, tabQPC int64) spellTimerClickOutcome {
	outcome, _ := t.recordInternal(enemyID, rawSpell, tTab, tClick, tabQPC)
	return outcome
}

// RecordWithReason 与 Record 相同，但额外返回不支持时的细化原因（如大招 level-under-6 / ammo / short-cooldown / zero-cooldown）。
func (t *spellTimerTracker) RecordWithReason(enemyID int, rawSpell string, tTab, tClick float64, tabQPC int64) (spellTimerClickOutcome, string) {
	return t.recordInternal(enemyID, rawSpell, tTab, tClick, tabQPC)
}

func (t *spellTimerTracker) recordInternal(enemyID int, rawSpell string, tTab, tClick float64, tabQPC int64) (spellTimerClickOutcome, string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	key, ok := canonicalSpellTimerKey(rawSpell)
	if !ok {
		return spellTimerOutcomeUnsupported, "unsupported"
	}
	st, exists := t.enemies[enemyID]
	if !exists {
		return spellTimerOutcomeUnsupported, "unknown-enemy"
	}

	// 先检查能否构造有效 cast（如大招 <6 级、充能型、短冷却、零冷却立即返回原因）
	at := spellTimerCastTime(tTab, tClick)
	if tabQPC != 0 && st.lastTabQPC[key] == tabQPC {
		at = tClick
	}
	if key == spellTimerKeyUltimate {
		if _, reason, ok := t.buildCast(st, key, at); !ok {
			return spellTimerOutcomeUnsupported, reason
		}
	}

	prev, hasPrev := st.records[key]
	// P2：旧记录已到达最晚就绪时间视为已消失，再点同一技能按全新记录正常计时。
	if hasPrev && (tClick >= prev.ready.Latest || at >= prev.ready.Latest) {
		delete(st.records, key)
		prev = nil
		hasPrev = false
	}
	isCorrection := false
	if hasPrev {
		diff := tClick - prev.clickAt
		if diff >= 0 && diff <= spellTimerRepeatIgnoreWindow {
			return spellTimerOutcomeRepeatIgnored, ""
		}
		if diff >= 0 && diff < spellTimerCorrectionWindow {
			isCorrection = true
		}
	}

	var inferred bool
	var prevCosmic spellTimerCosmic
	var prevSource string

	if isCorrection {
		// 修正点击继承上一条记录的推断撤回链，不触发新的星界洞悉推断。
		inferred = prev.inferredCosmic
		prevCosmic = prev.prevCosmic
		prevSource = prev.prevCosmicSource
	} else if hasPrev && key != spellTimerKeyUltimate && key != spellTimerKeyQuestTeleport &&
		st.info.Cosmic == spellTimerCosmicUnknown && !st.info.Unsealed {
		bootsNow := math.Max(prev.maxBoots, spellTimerBootsWithCatalog(st.info.Items, t.hasteCatalog))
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

	cast, reason, ok := t.buildCast(st, key, at)
	if !ok {
		return spellTimerOutcomeUnsupported, reason
	}
	ready, ok := computeSpellTimerReady(cast)
	if !ok {
		return spellTimerOutcomeUnsupported, "compute-failed"
	}

	st.records[key] = &spellTimerRecord{
		key:               key,
		clickAt:           tClick,
		cast:              cast,
		ready:             ready,
		maxBoots:          ready.BootsHaste,
		inferredCosmic:    inferred,
		prevCosmic:        prevCosmic,
		prevCosmicSource:  prevSource,
		topQuestLitAtCast: st.info.TopQuestLit,
	}
	if tabQPC != 0 {
		st.lastTabQPC[key] = tabQPC
	}

	if hasPrev {
		return spellTimerOutcomeRestarted, ""
	}
	return spellTimerOutcomeRecorded, ""
}

// RecordRelative 在无对局时间（time_source="none"）时以单调时钟 QPC 秒建立相对计时记录，绝不丢弃点击。
func (t *spellTimerTracker) RecordRelative(enemyID int, rawSpell string, tabMonoSec, clickMonoSec float64, tabQPC int64) spellTimerClickOutcome {
	outcome, _ := t.RecordRelativeWithReason(enemyID, rawSpell, tabMonoSec, clickMonoSec, tabQPC)
	return outcome
}

// RecordRelativeWithReason 与 RecordRelative 相同，额外返回不支持时的细化原因。
func (t *spellTimerTracker) RecordRelativeWithReason(enemyID int, rawSpell string, tabMonoSec, clickMonoSec float64, tabQPC int64) (spellTimerClickOutcome, string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	key, ok := canonicalSpellTimerKey(rawSpell)
	if !ok {
		return spellTimerOutcomeUnsupported, "unsupported"
	}
	st, exists := t.enemies[enemyID]
	if !exists {
		return spellTimerOutcomeUnsupported, "unknown-enemy"
	}

	castMono := spellTimerCastTime(tabMonoSec, clickMonoSec)
	if tabQPC != 0 && st.lastTabQPC[key] == tabQPC {
		castMono = clickMonoSec
	}

	cast, reason, ok := t.buildCast(st, key, 0)
	if !ok {
		return spellTimerOutcomeUnsupported, reason
	}
	cast.UnknownGameTime = true

	prev, hasPrev := st.records[key]
	if hasPrev && prev.timeUnknown {
		if clickMonoSec >= prev.castMonoSec+prev.latestRel || castMono >= prev.castMonoSec+prev.latestRel {
			delete(st.records, key)
			prev = nil
			hasPrev = false
		}
	}
	isCorrection := false
	if hasPrev && prev.timeUnknown {
		diff := clickMonoSec - prev.clickMonoSec
		if diff >= 0 && diff <= spellTimerRepeatIgnoreWindow {
			return spellTimerOutcomeRepeatIgnored, ""
		}
		if diff >= 0 && diff < spellTimerCorrectionWindow {
			isCorrection = true
		}
	}

	var inferred bool
	var prevCosmic spellTimerCosmic
	var prevSource string
	if isCorrection {
		inferred = prev.inferredCosmic
		prevCosmic = prev.prevCosmic
		prevSource = prev.prevCosmicSource
	} else if hasPrev && prev.timeUnknown && key != spellTimerKeyUltimate && key != spellTimerKeyQuestTeleport &&
		st.info.Cosmic == spellTimerCosmicUnknown && !st.info.Unsealed {
		bootsNow := math.Max(prev.maxBoots, spellTimerBootsWithCatalog(st.info.Items, t.hasteCatalog))
		gap := castMono - prev.castMonoSec
		if gap > 0 && confirmsSpellTimerCosmic(prev.cast, prev.ready, gap, bootsNow) {
			inferred = true
			prevCosmic = st.info.Cosmic
			prevSource = st.info.CosmicSource
			st.info.Cosmic = spellTimerCosmicYes
			st.info.CosmicSource = spellTimerCosmicSourceInferred
			for otherKey, otherRec := range st.records {
				if otherKey == key {
					continue
				}
				recomputeSpellTimerRecord(otherRec, spellTimerCosmicYes)
			}
			cast.Cosmic = spellTimerCosmicYes
		}
	}

	ready, ok := computeSpellTimerReady(cast)
	if !ok {
		return spellTimerOutcomeUnsupported, "compute-failed"
	}

	st.records[key] = &spellTimerRecord{
		key:               key,
		clickAt:           0,
		cast:              cast,
		ready:             ready,
		maxBoots:          ready.BootsHaste,
		inferredCosmic:    inferred,
		prevCosmic:        prevCosmic,
		prevCosmicSource:  prevSource,
		topQuestLitAtCast: st.info.TopQuestLit,
		timeUnknown:       true,
		castMonoSec:       castMono,
		clickMonoSec:      clickMonoSec,
		earliestRel:       ready.Earliest,
		latestRel:         ready.Latest,
	}
	if tabQPC != 0 {
		st.lastTabQPC[key] = tabQPC
	}
	if hasPrev {
		return spellTimerOutcomeRestarted, ""
	}
	return spellTimerOutcomeRecorded, ""
}

// ResolveGameTime 一旦后续读到对局时间，将所有无对局时间的相对计时记录回填为绝对就绪时刻，
// 并按真实 castGameTime 重算精确区间（含传送 10:00 规则与公理圆弧返还）。返回完成换算的记录条数。
func (t *spellTimerTracker) ResolveGameTime(baseGameTime, baseMonoSec float64) int {
	if baseGameTime < 0 || baseMonoSec <= 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	resolved := 0
	for _, st := range t.enemies {
		for _, rec := range st.records {
			if !rec.timeUnknown {
				continue
			}
			castGameTime := baseGameTime - (baseMonoSec - rec.castMonoSec)
			if castGameTime < 0 {
				castGameTime = 0
			}
			clickGameTime := baseGameTime - (baseMonoSec - rec.clickMonoSec)
			if clickGameTime < 0 {
				clickGameTime = 0
			}
			rec.timeUnknown = false
			rec.clickAt = clickGameTime
			rec.cast.At = castGameTime
			rec.cast.UnknownGameTime = false
			rec.cast.TopQuestLit = rec.topQuestLitAtCast
			if rec.key == spellTimerKeyUltimate {
				rec.cast.AxiomKillTimes = append([]float64(nil), st.info.TakedownTimes...)
			}
			if ready, ok := computeSpellTimerReady(rec.cast); ok {
				rec.ready = ready
			}
			resolved++
		}
	}
	return resolved
}

// Cancel 取消敌人某技能的计时记录；若该次点击曾触发星界洞悉推断，则一并撤回并重算其他技能。
// 取消不清除本次 Tab 操作标识，并记录当前 TabQPC，确保同一次 Tab 内再左键使用点击时刻。
func (t *spellTimerTracker) Cancel(enemyID int, rawSpell string, tabQPC int64) spellTimerClickOutcome {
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
	if tabQPC != 0 {
		st.lastTabQPC[key] = tabQPC
	}

	if rec.inferredCosmic && st.info.CosmicSource == spellTimerCosmicSourceInferred {
		st.info.Cosmic = rec.prevCosmic
		st.info.CosmicSource = rec.prevCosmicSource
		for _, otherRec := range st.records {
			recomputeSpellTimerRecord(otherRec, st.info.Cosmic)
		}
	}
	return spellTimerOutcomeCanceled
}

// ReadyDiag 返回敌人某条当前计时记录的完整诊断摘要（用于 spell_timer_ready，不含玩家名字）。
func (t *spellTimerTracker) ReadyDiag(enemyID int, key string) (spellTimerReadyDiag, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	st, ok := t.enemies[enemyID]
	if !ok {
		return spellTimerReadyDiag{}, false
	}
	rec, ok := st.records[key]
	if !ok {
		return spellTimerReadyDiag{}, false
	}
	haste := rec.ready.HasteFast
	if rec.ready.CosmicOpen {
		haste = rec.ready.BootsHaste
	}
	sourcesCopy := make(map[string]any, len(rec.ready.Sources))
	for k, v := range rec.ready.Sources {
		sourcesCopy[k] = v
	}
	return spellTimerReadyDiag{
		Spell:         rec.key,
		Level:         rec.cast.Level,
		Position:      rec.cast.Position,
		PrimaryTree:   st.info.RuneTrees[0],
		SecondaryTree: st.info.RuneTrees[1],
		Keystone:      rec.cast.Keystone,
		BaseCD:        rec.cast.BaseSeconds,
		Earliest:      rec.ready.Earliest,
		Latest:        rec.ready.Latest,
		Haste:         haste,
		HasteFast:     rec.ready.HasteFast,
		HasteSlow:     rec.ready.HasteSlow,
		HasteSources:  sourcesCopy,
		CosmicSource:  st.info.CosmicSource,
		TopQuestLit:   rec.cast.TopQuestLit.String(),
	}, true
}

// PruneExpired 删除所有已到达最晚就绪时间的技能记录，返回删除条数。
func (t *spellTimerTracker) PruneExpired(now float64) int {
	return t.PruneExpiredAt(now, 0)
}

// PruneExpiredAt 同时按对局时间（绝对记录）与单调时钟秒（无对局时间相对记录）清理已到期技能。
func (t *spellTimerTracker) PruneExpiredAt(nowGameTime, nowMonoSec float64) int {
	if nowGameTime <= 0 && nowMonoSec <= 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	removed := 0
	for _, st := range t.enemies {
		for key, rec := range st.records {
			if rec.timeUnknown {
				if nowMonoSec > 0 && rec.ready.state(math.Max(0, nowMonoSec-rec.castMonoSec)) == spellTimerUp {
					delete(st.records, key)
					removed++
				}
			} else if nowGameTime > 0 && rec.ready.state(nowGameTime) == spellTimerUp {
				delete(st.records, key)
				removed++
			}
		}
	}
	return removed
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

// HasActive 返回在游戏时间 now 下是否仍有未到达最晚就绪时间的记录。
func (t *spellTimerTracker) HasActive(now float64) bool {
	return t.HasActiveAt(now, 0)
}

// HasActiveAt 同时检查绝对与相对计时记录是否仍有未到期项。
func (t *spellTimerTracker) HasActiveAt(nowGameTime, nowMonoSec float64) bool {
	if nowGameTime <= 0 && nowMonoSec <= 0 {
		return t.HasAny()
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, st := range t.enemies {
		for _, rec := range st.records {
			if rec.timeUnknown {
				if nowMonoSec <= 0 || rec.ready.state(math.Max(0, nowMonoSec-rec.castMonoSec)) != spellTimerUp {
					return true
				}
			} else if nowGameTime <= 0 || rec.ready.state(nowGameTime) != spellTimerUp {
				return true
			}
		}
	}
	return false
}

// Snapshot 按敌人 ID 升序返回所有存在未就绪记录的敌人视图（已到最晚就绪时间的技能直接移除）。
func (t *spellTimerTracker) Snapshot(now float64) []spellTimerEnemyView {
	return t.SnapshotAt(now, 0)
}

// SnapshotAt 按对局时间（绝对记录）与单调时钟秒（相对记录）生成敌方计时视图。
func (t *spellTimerTracker) SnapshotAt(nowGameTime, nowMonoSec float64) []spellTimerEnemyView {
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
			if rec.timeUnknown {
				elapsed := 0.0
				if nowMonoSec > 0 {
					elapsed = math.Max(0, nowMonoSec-rec.castMonoSec)
					if rec.ready.state(elapsed) == spellTimerUp {
						continue
					}
				}
				spells = append(spells, buildSpellTimerSpellView(st, rec, st.info.CosmicSource, elapsed))
				continue
			}
			// P2：到达最晚就绪时间（spellTimerUp）直接从视图中移除，不保留「已就绪」。
			if nowGameTime > 0 && rec.ready.state(nowGameTime) == spellTimerUp {
				continue
			}
			spells = append(spells, buildSpellTimerSpellView(st, rec, st.info.CosmicSource, nowGameTime))
		}
		if len(spells) == 0 {
			continue
		}
		views = append(views, spellTimerEnemyView{
			EnemyID:      id,
			Champion:     st.info.Champion,
			ChampionID:   st.info.ChampionID,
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
	// 先放左列（大招、任务传送），再放右列两个召唤师技能
	for _, special := range []string{spellTimerKeyUltimate, spellTimerKeyQuestTeleport} {
		if _, ok := st.records[special]; ok && !seen[special] {
			out = append(out, special)
			seen[special] = true
		}
	}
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

func spellTimerUltimateIconKey(championID int64) string {
	if championID <= 0 {
		return spellTimerKeyUltimate
	}
	return spellTimerKeyUltimate + ":" + formatInt64(championID)
}

func buildSpellTimerSpellView(st *spellTimerEnemyState, rec *spellTimerRecord, cosmicSource string, now float64) spellTimerSpellView {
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
	iconKey := rec.key
	switch rec.key {
	case spellTimerKeyUltimate:
		iconKey = spellTimerUltimateIconKey(st.info.ChampionID)
	case spellTimerKeyQuestTeleport:
		iconKey = "SummonerTeleport"
	}
	return spellTimerSpellView{
		Key:          rec.key,
		Earliest:     rec.ready.Earliest,
		Latest:       rec.ready.Latest,
		State:        state,
		Progress:     progress,
		Remaining:    remaining,
		Haste:        haste,
		HasteFast:    rec.ready.HasteFast,
		HasteSlow:    rec.ready.HasteSlow,
		BaseSeconds:  rec.cast.BaseSeconds,
		CosmicSource: cosmicSource,
		IconKey:      iconKey,
		TimeUnknown:  rec.timeUnknown,
	}
}
