package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 局内海克斯卡片叠加开关、ARAMKit 分轮次查表与推荐/流派契合计算。
// 约束：
// - 局内优先纯内存查表（<1ms），不阻塞识别子进程 stdout 读取；
// - 零文件写入、零新增依赖、日志不含凭据或玩家昵称。

const (
	// mayhemInGameOverlayInternalEnv 可显式关闭生产环境默认接通的叠加输出。
	mayhemInGameOverlayInternalEnv = "DEEP_LEGENDS_MAYHEM_INGAME_OVERLAY"

	// mayhemInGameCardMinSample 与方案 §3/§7 一致：单轮样本少于 500 局视为样本不足，不展示胜率也不参与推荐角标竞选。
	mayhemInGameCardMinSample = 500

	// mayhemInGameHeroCacheLimit 限制内存中缓存的局内英雄查表条目数，避免长驻内存增长。
	mayhemInGameHeroCacheLimit = 8

	// mayhemInGameMaxStyleCoreItems 局内卡片底行流派契合最多展示 2 件核心装图标（对齐设计稿）。
	mayhemInGameMaxStyleCoreItems = 2

	// mayhemInGameWarmMaxAttempts 限制单局同一数据版本下单个英雄的预热最大真实尝试次数（首次尝试 + 最多 5 次重试 = 6 次），
	// 防止上游持续故障时整局无限重试并持续刷写诊断日志。
	mayhemInGameWarmMaxAttempts = 6

	// mayhemInGameWarmMaxBackoffWaits 限制单轮预热因命中 ARAMKit 冷却而跳过的累计等待次数上限，
	// 正常情况下 6 次真实尝试之间最多命中 5 次冷却，设置 2 倍上限以防止异常场景退化为无界重试。
	mayhemInGameWarmMaxBackoffWaits = mayhemInGameWarmMaxAttempts * 2

	// 按阶段独立限制预热超时，覆盖 4–8MB 大文件下载以及 CN/COM 双节点回退（单节点 HTTP 超时 12s）。
	mayhemInGameWarmStatsTimeout  = 30 * time.Second
	mayhemInGameWarmNamesTimeout  = 25 * time.Second
	mayhemInGameWarmStylesTimeout = 35 * time.Second

	// mayhemInGameWarmCooldownBuffer 在等待 ARAMKit 冷却结束时附加极小缓冲，避免时钟粒度导致提前醒来再次撞上冷却。
	mayhemInGameWarmCooldownBuffer = 50 * time.Millisecond

	// mayhemInGameWarmInitialRetryDelay 与 mayhemInGameWarmMaxRetryDelay 定义预热指数退避的起始间隔与单次最大间隔。
	mayhemInGameWarmInitialRetryDelay = time.Second
	mayhemInGameWarmMaxRetryDelay     = 30 * time.Second

	// mayhemInGameWarmStage* 标识局内英雄预热各阶段，用于分阶段重试与诊断归因。
	mayhemInGameWarmStageStats  = "stats"
	mayhemInGameWarmStageNames  = "names"
	mayhemInGameWarmStageStyles = "styles"

	// mayhemInGameWindowProbeCacheTTL 为局内有效游戏窗口探测结果的短缓存时长，去掉同一轮内重复探窗。
	mayhemInGameWindowProbeCacheTTL = 2 * time.Second

	// mayhemInGameDeckAnchorLimit 限制单局内保存的「已展示卡组」锚定记录条数上限，避免异常长局无界增长。
	mayhemInGameDeckAnchorLimit = 16
)

type mayhemInGameLockedSlot struct {
	status    string
	augmentID int64
}

// mayhemInGameRoundLock 锁定单局当前轮次已富化的卡片推荐结果，收起软隐藏时保留、展开同组卡直接复用；
// 仅允许单向升级（loading/unknown -> ready；statsReady/stylesReady false -> true；空名补齐）以及重随/设置/数据更新时刷新。
type mayhemInGameRoundLock struct {
	valid       bool
	softHidden  bool // 收起软隐藏期间保留锁，展开首帧严禁已 ready 槽退化
	gameIDHash  string
	championID  int
	round       int
	engineRound int // 最近一次关联的引擎上报轮次，用于卡组锚定覆盖轮次后的同轮瞬态重随衔接
	settings    MayhemOverlayInGameSettings
	dataVersion uint64
	statsReady  bool
	stylesReady bool
	patch       string
	slots       []mayhemInGameLockedSlot
	cards       []MayhemOverlayInGameCard
}

// mayhemInGameDeckAnchor 按单局已展示卡组（有效海克斯 ID 集合）锚定轮次与锁定结果（D6 兜底）：
// 当新帧识别到的有效海克斯 ID 集合（仅 ready 且 ID>=1000）与已有记录至少有 max(2, N-1) 个相同时，
// 沿用该记录的轮次（Stages 下标）与已锁定结果，忽略引擎误增的轮次号；对局结束或换局时清空。
type mayhemInGameDeckAnchor struct {
	gameIDHash     string
	championID     int
	cardCount      int
	round          int
	slotAugmentIDs []int64
	lock           mayhemInGameRoundLock
}

type mayhemInGameWindowProbeCache struct {
	valid    bool
	gameRect MayhemRecognizerRect
	probedAt time.Time
	window   MayhemGameWindow
}

// mayhemInGameWarmTimeouts 允许测试覆盖各阶段预热超时，零值自动使用生产默认超时。
type mayhemInGameWarmTimeouts struct {
	stats  time.Duration
	names  time.Duration
	styles time.Duration
}

// mayhemInGameWarmBackoffWait 判断错误是否为 ARAMKit 本地冷却拦截（按类型/哨兵匹配而非字符串），
// 并返回应等待至冷却结束的时长。
func mayhemInGameWarmBackoffWait(err error, now time.Time, fallbackDelay time.Duration) (time.Duration, bool) {
	var backoffErr *aramkitRetryBackoffError
	if errors.As(err, &backoffErr) {
		if !backoffErr.until.IsZero() {
			remaining := backoffErr.until.Sub(now)
			if remaining > 0 {
				return remaining + mayhemInGameWarmCooldownBuffer, true
			}
			// 恰好落在冷却截止边界时短暂让出，避免忙等。
			return mayhemInGameWarmCooldownBuffer, true
		}
		return max(fallbackDelay, aramkitRetryBackoffDuration), true
	}
	if errors.Is(err, errARAMKitRetryBackoff) {
		return max(fallbackDelay, aramkitRetryBackoffDuration), true
	}
	return 0, false
}

func waitMayhemInGameWarmDelay(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// mayhemInGameHeroLoadError 携带预热加载失败所处的阶段，区分 stats/names/styles 故障。
type mayhemInGameHeroLoadError struct {
	stage string
	err   error
}

func (e *mayhemInGameHeroLoadError) Error() string {
	return fmt.Sprintf("load in-game hero %s: %v", e.stage, e.err)
}

func (e *mayhemInGameHeroLoadError) Unwrap() error {
	return e.err
}

func mayhemInGameWarmErrorStage(err error) string {
	var stageErr *mayhemInGameHeroLoadError
	if errors.As(err, &stageErr) && stageErr.stage != "" {
		return stageErr.stage
	}
	return ""
}

// mayhemInGameAugmentStat 保存单个海克斯在某一轮次（或全轮兜底）的只读统计指标。
type mayhemInGameAugmentStat struct {
	Tier       string
	WinRate    float64
	PickRate   float64
	StageRank  int
	StageTotal int
	Games      int
}

// mayhemInGameHeroData 保存单个英雄在局内选卡期间所需的 O(1) 内存查表快照。
// 发布后只读，更新名称或流派时必须复制结构体后再替换字段。
type mayhemInGameHeroData struct {
	ChampionID      int
	Patch           string
	ChampionWinRate float64
	Stages          map[int]map[int64]mayhemInGameAugmentStat
	All             map[int64]mayhemInGameAugmentStat
	AugmentNames    map[int64]string
	Styles          []MayhemStyle // nil 表示尚未加载，非 nil 空切片表示已确认没有流派。
	namesPending    bool          // true 表示尚未从 ARAMKit 加载当前版本海克斯中文名表。
}

// isComplete 判断该英雄局内快照是否已同时完成名称与流派加载，可写入整局缓存。
func (d *mayhemInGameHeroData) isComplete() bool {
	return d != nil && d.Styles != nil && !d.namesPending
}

// mayhemInGameOverlayConfig 返回实际开关和脱敏配置来源。
func mayhemInGameOverlayConfig() (enabled bool, source string) {
	raw := strings.ToLower(os.Getenv(mayhemInGameOverlayInternalEnv))
	switch raw {
	case "":
		return true, "default"
	case "0", "false", "off":
		// 仅这三个值显式关闭，其余任何取值都保持默认接通。
		return false, "env"
	default:
		return true, "env"
	}
}

// bundledMayhemAugmentNames 从内置静态海克斯快照构建纯内存 ID→中文名兜底表，零磁盘/网络 IO。
var bundledMayhemAugmentNames = sync.OnceValue(func() map[int64]string {
	state := readBundledAugments()
	out := make(map[int64]string, len(state.rows))
	for _, row := range state.rows {
		if row.ID <= 0 || row.Unknown {
			continue
		}
		if name := trimAugmentTrailingPunct(row.Name); name != "" {
			out[row.ID] = name
		}
	}
	return out
})

func buildMayhemInGameStageMap(rows []aramkitStat) map[int64]mayhemInGameAugmentStat {
	if len(rows) == 0 {
		return nil
	}
	stageTotal := len(rows)
	for _, row := range rows {
		if row.Rank > stageTotal {
			stageTotal = row.Rank
		}
	}
	out := make(map[int64]mayhemInGameAugmentStat, len(rows))
	for idx, row := range rows {
		if row.ID <= 0 || row.SampleCount <= 0 || !validARAMKitRates(row) {
			continue
		}
		rank := row.Rank
		if rank <= 0 {
			rank = idx + 1
		}
		total := stageTotal
		if rank > total {
			total = rank
		}
		out[int64(row.ID)] = mayhemInGameAugmentStat{
			Tier:       strings.ToUpper(strings.TrimSpace(row.Tier)),
			WinRate:    row.WinRate,
			PickRate:   row.PickRate,
			StageRank:  rank,
			StageTotal: total,
			Games:      row.SampleCount,
		}
	}
	return out
}

// buildMayhemInGameHeroData 将 ARAMKit 单英雄详情、海克斯中文资源表与流派组装为局内 O(1) 内存查表结构。
func buildMayhemInGameHeroData(
	championID int,
	patch string,
	rawDetail aramkitRawDetail,
	augments map[string]aramkitResource,
	styles []MayhemStyle,
) *mayhemInGameHeroData {
	hero := &mayhemInGameHeroData{
		ChampionID:      championID,
		Patch:           strings.TrimSpace(patch),
		ChampionWinRate: rawDetail.Champion.Stats.WinRate,
		Stages:          make(map[int]map[int64]mayhemInGameAugmentStat, len(rawDetail.Augments.Stages)),
		All:             buildMayhemInGameStageMap(rawDetail.Augments.All),
		AugmentNames:    buildMayhemInGameAugmentNames(augments),
	}
	for stageKey, rows := range rawDetail.Augments.Stages {
		stageNum, err := strconv.Atoi(strings.TrimSpace(stageKey))
		if err != nil || stageNum < 1 || stageNum > 4 {
			continue
		}
		if mapped := buildMayhemInGameStageMap(rows); len(mapped) > 0 {
			hero.Stages[stageNum] = mapped
		}
	}
	if styles != nil {
		hero.Styles = cloneMayhemInGameStyles(styles)
	}
	return hero
}

func buildMayhemInGameAugmentNames(augments map[string]aramkitResource) map[int64]string {
	names := make(map[int64]string, len(augments))
	for idStr, res := range augments {
		id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if name := trimAugmentTrailingPunct(res.Name); name != "" {
			names[id] = name
		}
	}
	return names
}

func cloneMayhemInGameStyles(styles []MayhemStyle) []MayhemStyle {
	limit := min(len(styles), 2)
	out := make([]MayhemStyle, 0, limit)
	for _, style := range styles[:limit] {
		out = append(out, cloneMayhemStyle(style, style.Kind))
	}
	return out
}

// tryLoadMayhemInGameAugmentNamesFromMemory 零阻塞读取内存中已缓存的当前版本海克斯中文名表。
func tryLoadMayhemInGameAugmentNamesFromMemory(c *aramkitClient, v aramkitVersion) (map[string]aramkitResource, bool) {
	if c == nil || strings.TrimSpace(v.ResourcePath) == "" {
		return nil, false
	}
	augPath := v.ResourcePath + "/zh-CN/resources/augments.json"
	c.mu.Lock()
	augBytes := c.memory[augPath]
	c.mu.Unlock()
	if len(augBytes) == 0 {
		return nil, false
	}
	var augments map[string]aramkitResource
	if json.Unmarshal(augBytes, &augments) != nil {
		return nil, false
	}
	return augments, true
}

// tryLoadMayhemInGameHeroFromMemory 仅从 aramkitClient 已有内存缓存零阻塞组装局内查表，绝不发起网络或磁盘 IO。
func tryLoadMayhemInGameHeroFromMemory(p *championProvider, championID int, fallbackStyles []MayhemStyle) *mayhemInGameHeroData {
	if p == nil || championID <= 0 {
		return nil
	}
	p.mu.Lock()
	c := p.aramkit
	p.mu.Unlock()
	if c == nil {
		return nil
	}

	c.mu.Lock()
	v, verErr := selectARAMKitVersion(c.versions.Payload)
	if verErr != nil {
		c.mu.Unlock()
		return nil
	}
	detailPath := fmt.Sprintf("%s/stats/all/champion-details/%d.json", v.DataPath, championID)
	augPath := v.ResourcePath + "/zh-CN/resources/augments.json"
	singleKey := fmt.Sprintf("%s/stats/all/champion-details/%d-single-augments.json", v.DataPath, championID)
	detailBytes := c.memory[detailPath]
	augBytes := c.memory[augPath]
	singleBuilds, singleLoaded := c.singleAugments[singleKey]
	c.mu.Unlock()

	if len(detailBytes) == 0 {
		return nil
	}
	var rawDetail aramkitRawDetail
	if json.Unmarshal(detailBytes, &rawDetail) != nil || rawDetail.Champion.ID != championID || !validARAMKitRates(rawDetail.Champion.Stats) {
		return nil
	}
	var augments map[string]aramkitResource
	namesLoaded := false
	if len(augBytes) > 0 {
		if json.Unmarshal(augBytes, &augments) == nil {
			namesLoaded = true
		}
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}

	styles := fallbackStyles
	if styles == nil && !hasEligibleMayhemCombo(rawDetail.AugmentCombinations) {
		styles = []MayhemStyle{}
	}
	if styles == nil && singleLoaded {
		fallbackIndex := gameplayAugmentIndexAll(p.unifiedAugmentCatalog(nil))
		assembled := assembleMayhemStyles(
			championID,
			patch,
			rawDetail.Champion.Stats.WinRate,
			rawDetail.AugmentCombinations,
			augments,
			fallbackIndex,
			singleBuilds,
		)
		styles = append([]MayhemStyle{}, assembled.Styles...)
	}
	hero := buildMayhemInGameHeroData(championID, patch, rawDetail, augments, styles)
	hero.namesPending = !namesLoaded
	return hero
}

// loadMayhemInGameHeroStats 仅加载 stats 阶段（当前版本与单英雄详情），并零阻塞复用内存中的海克斯名称表。
func loadMayhemInGameHeroStats(ctx context.Context, p *championProvider, championID int) (*mayhemInGameHeroData, aramkitVersion, error) {
	if p == nil || championID <= 0 {
		return nil, aramkitVersion{}, &mayhemInGameHeroLoadError{
			stage: mayhemInGameWarmStageStats,
			err:   fmt.Errorf("invalid hero provider or championId=%d", championID),
		}
	}
	c := p.aramkitClient()
	v, err := c.current(ctx)
	if err != nil {
		return nil, aramkitVersion{}, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageStats, err: err}
	}
	rawDetail, err := p.loadARAMKitRawDetail(ctx, v, championID)
	if err != nil {
		return nil, aramkitVersion{}, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageStats, err: err}
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}
	cachedAugments, hasCachedNames := tryLoadMayhemInGameAugmentNamesFromMemory(c, v)
	hero := buildMayhemInGameHeroData(championID, patch, rawDetail, cachedAugments, nil)
	hero.namesPending = !hasCachedNames
	if !hasEligibleMayhemCombo(rawDetail.AugmentCombinations) {
		// 该英雄无合格流派组合，标记为空切片避免拉取 single-augments，但仍需保证名称表就绪。
		hero.Styles = []MayhemStyle{}
	}
	return hero, v, nil
}

// loadMayhemInGameHeroDataFromProvider 按 stats -> names -> styles 顺序加载局内英雄数据：
// 先交付统计快照，再加载海克斯中文名称资源（即使无流派组合也补齐新版本名称），最后按需加载流派；
// 后续阶段失败时保留已就绪的统计与名称，并返回携带失败阶段的错误。
func loadMayhemInGameHeroDataFromProvider(ctx context.Context, p *championProvider, championID int, onStats func(*mayhemInGameHeroData)) (*mayhemInGameHeroData, error) {
	hero, v, err := loadMayhemInGameHeroStats(ctx, p, championID)
	if err != nil {
		return nil, err
	}
	if hero.isComplete() {
		return hero, nil
	}
	if onStats != nil {
		onStats(hero)
	}
	if hero.namesPending {
		hero, err = loadMayhemInGameHeroNames(ctx, p, hero, &v)
		if err != nil {
			return hero, err
		}
	}
	if hero.Styles != nil {
		return hero, nil
	}
	return loadMayhemInGameHeroStyles(ctx, p, hero)
}

// loadMayhemInGameHeroNames 单独加载并补齐当前版本海克斯中文名表；失败时保留已有统计并标注 names 阶段。
func loadMayhemInGameHeroNames(ctx context.Context, p *championProvider, hero *mayhemInGameHeroData, knownVersion *aramkitVersion) (*mayhemInGameHeroData, error) {
	if hero == nil {
		return nil, &mayhemInGameHeroLoadError{
			stage: mayhemInGameWarmStageStats,
			err:   errors.New("missing hero stats before loading augment names"),
		}
	}
	if !hero.namesPending {
		return hero, nil
	}
	if err := ctx.Err(); err != nil {
		return hero, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageNames, err: err}
	}
	var v aramkitVersion
	if knownVersion != nil {
		v = *knownVersion
	} else {
		var err error
		v, err = p.aramkitClient().current(ctx)
		if err != nil {
			return hero, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageNames, err: err}
		}
		patch := aramkitPatch(v.Version)
		if patch == "" {
			patch = v.Version
		}
		if hero.Patch != "" && patch != hero.Patch {
			return nil, &mayhemInGameHeroLoadError{
				stage: mayhemInGameWarmStageNames,
				err:   fmt.Errorf("ARAMKit patch changed during in-game hero warmup"),
			}
		}
	}
	augments, err := p.loadARAMKitAugmentResources(ctx, v)
	if err != nil {
		return hero, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageNames, err: err}
	}
	withNames := *hero
	withNames.AugmentNames = buildMayhemInGameAugmentNames(augments)
	withNames.namesPending = false
	return &withNames, nil
}

func loadMayhemInGameHeroStyles(ctx context.Context, p *championProvider, hero *mayhemInGameHeroData) (*mayhemInGameHeroData, error) {
	if hero == nil {
		return nil, &mayhemInGameHeroLoadError{
			stage: mayhemInGameWarmStageStats,
			err:   errors.New("missing hero stats before loading styles"),
		}
	}
	if hero.Styles != nil {
		return hero, nil
	}
	if err := ctx.Err(); err != nil {
		return hero, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageStyles, err: err}
	}
	result, err := p.loadMayhemStyles(ctx, hero.ChampionID)
	if err != nil {
		return hero, &mayhemInGameHeroLoadError{stage: mayhemInGameWarmStageStyles, err: err}
	}
	if result.Patch != hero.Patch {
		return nil, &mayhemInGameHeroLoadError{
			stage: mayhemInGameWarmStageStyles,
			err:   fmt.Errorf("ARAMKit patch changed during in-game hero warmup"),
		}
	}
	full := *hero
	full.Styles = cloneMayhemInGameStyles(result.Styles)
	return &full, nil
}

// lookupMayhemStyleFit 为单个海克斯匹配当前英雄的推荐流派（优先命中核心海克斯与最高胜率流派）。
func lookupMayhemStyleFit(augmentID int64, styles []MayhemStyle) *MayhemOverlayInGameStyleFit {
	if augmentID <= 0 || len(styles) == 0 {
		return nil
	}
	bestScore := 0
	var matched *MayhemStyle
	for i := range styles {
		st := &styles[i]
		for _, aug := range st.Augments {
			if int64(aug.ID) != augmentID {
				continue
			}
			score := 1
			if aug.Core {
				score += 4
			}
			if st.Kind == "topWinRate" {
				score += 2
			}
			if score > bestScore {
				bestScore = score
				matched = st
			}
		}
	}
	if matched == nil || strings.TrimSpace(matched.Name) == "" {
		return nil
	}
	limit := min(len(matched.CoreItems), mayhemInGameMaxStyleCoreItems)
	var coreItems []int
	if limit > 0 {
		coreItems = make([]int, 0, limit)
		for i := 0; i < limit; i++ {
			if matched.CoreItems[i] > 0 {
				coreItems = append(coreItems, matched.CoreItems[i])
			}
		}
	}
	return &MayhemOverlayInGameStyleFit{
		Name:      strings.TrimSpace(matched.Name),
		CoreItems: coreItems,
	}
}

func fillMayhemCardMissingName(card *MayhemOverlayInGameCard, hero *mayhemInGameHeroData, bundledNames map[int64]string) {
	if card == nil || strings.TrimSpace(card.Name) != "" {
		return
	}
	if hero != nil {
		if name := hero.AugmentNames[card.AugmentID]; name != "" {
			card.Name = name
		}
	}
	if card.Name == "" {
		if name := bundledNames[card.AugmentID]; name != "" {
			card.Name = name
		}
	}
}

func enrichSingleMayhemInGameCard(
	card *MayhemOverlayInGameCard,
	round int,
	settings MayhemOverlayInGameSettings,
	hero *mayhemInGameHeroData,
	styles []MayhemStyle,
	bundledNames map[int64]string,
) {
	card.Recommended = false

	// 刷新中（loading）或未识别（unknown）槽位立即清空全部旧指标，绝不残留上一个海克斯数据。
	if card.Status != MayhemSlotStatusReady || card.AugmentID <= 0 {
		card.Name = ""
		card.Tier = ""
		card.WinRate = nil
		card.DeltaWinRate = nil
		card.PickRate = nil
		card.StageRank = 0
		card.StageTotal = 0
		card.Games = 0
		card.StyleFit = nil
		return
	}

	// 1. 名称补齐：优先 ARAMKit 词典，其次内置静态词典。
	fillMayhemCardMissingName(card, hero, bundledNames)

	// 2. 分轮次统计查表（优先对应 round，缺则回退全轮 All）。
	var stat mayhemInGameAugmentStat
	hasStat := false
	if hero != nil {
		if round >= 1 && round <= 4 {
			if stageMap := hero.Stages[round]; stageMap != nil {
				stat, hasStat = stageMap[card.AugmentID]
			}
		}
		if !hasStat && hero.All != nil {
			stat, hasStat = hero.All[card.AugmentID]
		}
	}

	if hasStat && stat.Games >= mayhemInGameCardMinSample && stat.WinRate > 0 && stat.WinRate <= 1 {
		card.Tier = stat.Tier
		card.WinRate = mayhemOverlayFloatPtr(stat.WinRate)
		if hero != nil && hero.ChampionWinRate > 0 && hero.ChampionWinRate <= 1 {
			card.DeltaWinRate = mayhemOverlayFloatPtr(stat.WinRate - hero.ChampionWinRate)
		} else {
			card.DeltaWinRate = nil
		}
		if stat.PickRate > 0 && stat.PickRate <= 1 {
			card.PickRate = mayhemOverlayFloatPtr(stat.PickRate)
		} else {
			card.PickRate = nil
		}
		card.StageRank = stat.StageRank
		card.StageTotal = stat.StageTotal
		card.Games = stat.Games
	} else {
		// 样本不足或无统计：不伪造胜率、不参与推荐竞选（前端降级显示「— / 样本不足」）。
		card.Tier = ""
		card.WinRate = nil
		card.DeltaWinRate = nil
		card.PickRate = nil
		card.StageRank = 0
		card.StageTotal = 0
		if hasStat && stat.Games > 0 {
			card.Games = stat.Games
		} else {
			card.Games = 0
		}
	}

	// 3. 流派契合提示受 settings.StyleFitHint 控制。
	if settings.StyleFitHint {
		card.StyleFit = lookupMayhemStyleFit(card.AugmentID, styles)
	} else {
		card.StyleFit = nil
	}
}

func applyMayhemInGameRecommendBadge(cards []MayhemOverlayInGameCard, settings MayhemOverlayInGameSettings) {
	bestIdx := -1
	bestWinRate := -1.0
	bestGames := -1
	for i := range cards {
		cards[i].Recommended = false
		if !settings.RecommendBadge {
			continue
		}
		c := &cards[i]
		if c.Status != MayhemSlotStatusReady || c.AugmentID <= 0 || c.WinRate == nil {
			continue
		}
		wr := *c.WinRate
		if c.Games < mayhemInGameCardMinSample || wr <= 0 || wr > 1 {
			continue
		}
		if bestIdx < 0 || wr > bestWinRate+1e-9 || (wr >= bestWinRate-1e-9 && c.Games > bestGames) {
			bestIdx = i
			bestWinRate = wr
			bestGames = c.Games
		}
	}
	if settings.RecommendBadge && bestIdx >= 0 {
		cards[bestIdx].Recommended = true
	}
}

// enrichMayhemInGameCards 用英雄分轮次统计与流派数据富化局内卡片并按规则重算「推荐」角标。
// 纯函数设计：loading/unknown 槽位强制清空旧数据，样本不足（<500）不展示胜率也不参与推荐竞选。
func enrichMayhemInGameCards(
	cards []MayhemOverlayInGameCard,
	round int,
	settings MayhemOverlayInGameSettings,
	hero *mayhemInGameHeroData,
	fallbackStyles []MayhemStyle,
) []MayhemOverlayInGameCard {
	if len(cards) == 0 {
		return cards
	}
	out := make([]MayhemOverlayInGameCard, len(cards))
	copy(out, cards)

	styles := fallbackStyles
	if hero != nil && hero.Styles != nil {
		styles = hero.Styles
	}
	bundledNames := bundledMayhemAugmentNames()

	for i := range out {
		enrichSingleMayhemInGameCard(&out[i], round, settings, hero, styles, bundledNames)
	}
	applyMayhemInGameRecommendBadge(out, settings)
	return out
}

// enrichMayhemInGameCardsPreservingLocked 在同轮（含卡组锚定命中）统计已锁定且局部槽位变化（如重随改 1 张卡、unknown->ready）时，
// 对未变化的已锁定海克斯保留原有指标与名称，仅富化新变动的槽位，最后统一重算整组推荐角标。
func enrichMayhemInGameCardsPreservingLocked(
	cards []MayhemOverlayInGameCard,
	lockCards []MayhemOverlayInGameCard,
	round int,
	settings MayhemOverlayInGameSettings,
	hero *mayhemInGameHeroData,
	fallbackStyles []MayhemStyle,
	allowStyleBackfill bool,
) []MayhemOverlayInGameCard {
	if len(cards) == 0 {
		return cards
	}
	lockedByID := make(map[int64]MayhemOverlayInGameCard, len(lockCards))
	for _, lc := range lockCards {
		if lc.Status == MayhemSlotStatusReady && lc.AugmentID >= mayhemMinAugmentID {
			lockedByID[lc.AugmentID] = lc
		}
	}
	styles := fallbackStyles
	if hero != nil && hero.Styles != nil {
		styles = hero.Styles
	}
	bundledNames := bundledMayhemAugmentNames()
	out := make([]MayhemOverlayInGameCard, len(cards))
	for i, c := range cards {
		if c.Status == MayhemSlotStatusReady && c.AugmentID >= mayhemMinAugmentID {
			if prevCard, ok := lockedByID[c.AugmentID]; ok {
				preserved := cloneMayhemInGameCard(prevCard)
				preserved.Slot = c.Slot
				preserved.Recommended = false
				fillMayhemCardMissingName(&preserved, hero, bundledNames)
				if allowStyleBackfill {
					if settings.StyleFitHint {
						preserved.StyleFit = lookupMayhemStyleFit(preserved.AugmentID, styles)
					} else {
						preserved.StyleFit = nil
					}
				}
				out[i] = preserved
				continue
			}
		}
		card := c
		enrichSingleMayhemInGameCard(&card, round, settings, hero, styles, bundledNames)
		out[i] = card
	}
	applyMayhemInGameRecommendBadge(out, settings)
	return out
}

func cloneMayhemInGameCard(c MayhemOverlayInGameCard) MayhemOverlayInGameCard {
	cp := c
	if c.WinRate != nil {
		cp.WinRate = mayhemOverlayFloatPtr(*c.WinRate)
	}
	if c.DeltaWinRate != nil {
		cp.DeltaWinRate = mayhemOverlayFloatPtr(*c.DeltaWinRate)
	}
	if c.PickRate != nil {
		cp.PickRate = mayhemOverlayFloatPtr(*c.PickRate)
	}
	if c.StyleFit != nil {
		sf := *c.StyleFit
		if len(c.StyleFit.CoreItems) > 0 {
			sf.CoreItems = append([]int(nil), c.StyleFit.CoreItems...)
		}
		cp.StyleFit = &sf
	}
	return cp
}

func cloneMayhemInGameCards(src []MayhemOverlayInGameCard) []MayhemOverlayInGameCard {
	if len(src) == 0 {
		return nil
	}
	out := make([]MayhemOverlayInGameCard, len(src))
	for i, c := range src {
		out[i] = cloneMayhemInGameCard(c)
	}
	return out
}

func cloneMayhemInGameRoundLock(lock mayhemInGameRoundLock) mayhemInGameRoundLock {
	if !lock.valid {
		return mayhemInGameRoundLock{}
	}
	if len(lock.slots) > 0 {
		lock.slots = append([]mayhemInGameLockedSlot(nil), lock.slots...)
	}
	lock.cards = cloneMayhemInGameCards(lock.cards)
	return lock
}

func cloneMayhemInGameDeckAnchor(src mayhemInGameDeckAnchor) mayhemInGameDeckAnchor {
	cp := src
	if len(src.slotAugmentIDs) > 0 {
		cp.slotAugmentIDs = append([]int64(nil), src.slotAugmentIDs...)
	}
	cp.lock = cloneMayhemInGameRoundLock(src.lock)
	return cp
}

// mayhemInGameDeckMinOverlap 返回卡组锚定命中所需的最小相同有效海克斯 ID 数：
// 3 卡要求至少 2 张相同（覆盖重随改 1 张），4 卡按 N-1 要求至少 3 张相同，保底不少于 2 张。
func mayhemInGameDeckMinOverlap(cardCount int) int {
	if cardCount >= 3 {
		return cardCount - 1
	}
	return 2
}

// extractValidMayhemAugmentIDSet 提取有效已识别海克斯 ID 集合；unknown/loading 及 ID<1000 均不参与匹配。
func extractValidMayhemAugmentIDSet(cards []MayhemOverlayInGameCard) map[int64]struct{} {
	if len(cards) == 0 {
		return nil
	}
	out := make(map[int64]struct{}, len(cards))
	for _, c := range cards {
		if c.Status == MayhemSlotStatusReady && c.AugmentID >= mayhemMinAugmentID {
			out[c.AugmentID] = struct{}{}
		}
	}
	return out
}

func countMayhemDeckOverlap(curIDs map[int64]struct{}, anchorSlotIDs []int64) int {
	if len(curIDs) == 0 || len(anchorSlotIDs) == 0 {
		return 0
	}
	seen := make(map[int64]struct{}, len(anchorSlotIDs))
	overlap := 0
	for _, id := range anchorSlotIDs {
		if id < mayhemMinAugmentID {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if _, ok := curIDs[id]; ok {
			seen[id] = struct{}{}
			overlap++
		}
	}
	return overlap
}

func (h *mayhemOverlayHub) cloneInGameRoundLockLocked() mayhemInGameRoundLock {
	return cloneMayhemInGameRoundLock(h.inGameRoundLock)
}

func (h *mayhemOverlayHub) matchInGameDeckAnchorLocked(
	gameIDHash string,
	championID int,
	cardCount int,
	curIDs map[int64]struct{},
) (mayhemInGameDeckAnchor, bool) {
	minOverlap := mayhemInGameDeckMinOverlap(cardCount)
	if len(curIDs) < minOverlap || len(h.inGameDeckAnchors) == 0 {
		return mayhemInGameDeckAnchor{}, false
	}
	bestIdx := -1
	bestOverlap := 0
	for i := len(h.inGameDeckAnchors) - 1; i >= 0; i-- {
		anc := &h.inGameDeckAnchors[i]
		if anc.gameIDHash != gameIDHash || anc.championID != championID || anc.cardCount != cardCount {
			continue
		}
		overlap := countMayhemDeckOverlap(curIDs, anc.slotAugmentIDs)
		if overlap < minOverlap {
			continue
		}
		if bestIdx < 0 || overlap > bestOverlap ||
			(overlap == bestOverlap && h.inGameRoundLock.valid && anc.round == h.inGameRoundLock.round && h.inGameDeckAnchors[bestIdx].round != h.inGameRoundLock.round) {
			bestIdx = i
			bestOverlap = overlap
		}
	}
	if bestIdx < 0 {
		return mayhemInGameDeckAnchor{}, false
	}
	return cloneMayhemInGameDeckAnchor(h.inGameDeckAnchors[bestIdx]), true
}

func (h *mayhemOverlayHub) upsertInGameDeckAnchorLocked(
	gameIDHash string,
	championID int,
	cardCount int,
	round int,
	lock mayhemInGameRoundLock,
) {
	// 仅记录实际向活跃叠加窗订阅者展示过的卡组，避免零订阅静默帧遗留未展示锚点干扰恢复订阅后的正常轮次。
	if len(h.subscribers) == 0 || round <= 0 || cardCount <= 0 || len(lock.cards) == 0 {
		return
	}
	curIDs := extractValidMayhemAugmentIDSet(lock.cards)
	minOverlap := mayhemInGameDeckMinOverlap(cardCount)
	if len(curIDs) < minOverlap {
		// 当前帧有效 ID 不足门槛（如重随中多槽 loading）时不新建记录，若已有同轮记录仅同步其锁状态并保留原卡组 ID 集合。
		for i := len(h.inGameDeckAnchors) - 1; i >= 0; i-- {
			anc := &h.inGameDeckAnchors[i]
			if anc.gameIDHash == gameIDHash && anc.championID == championID && anc.cardCount == cardCount && anc.round == round {
				anc.lock = cloneMayhemInGameRoundLock(lock)
				return
			}
		}
		return
	}

	targetIdx := -1
	bestOverlap := 0
	for i := len(h.inGameDeckAnchors) - 1; i >= 0; i-- {
		anc := &h.inGameDeckAnchors[i]
		if anc.gameIDHash != gameIDHash || anc.championID != championID || anc.cardCount != cardCount {
			continue
		}
		overlap := countMayhemDeckOverlap(curIDs, anc.slotAugmentIDs)
		if overlap >= minOverlap && (targetIdx < 0 || overlap > bestOverlap) {
			targetIdx = i
			bestOverlap = overlap
		}
	}
	if targetIdx >= 0 {
		anc := &h.inGameDeckAnchors[targetIdx]
		if len(anc.slotAugmentIDs) != len(lock.cards) {
			anc.slotAugmentIDs = make([]int64, len(lock.cards))
		}
		for i, c := range lock.cards {
			if c.Status == MayhemSlotStatusReady && c.AugmentID >= mayhemMinAugmentID {
				anc.slotAugmentIDs[i] = c.AugmentID
			}
		}
		anc.lock = cloneMayhemInGameRoundLock(lock)
		return
	}

	slotIDs := make([]int64, len(lock.cards))
	for i, c := range lock.cards {
		if c.Status == MayhemSlotStatusReady && c.AugmentID >= mayhemMinAugmentID {
			slotIDs[i] = c.AugmentID
		}
	}
	if len(h.inGameDeckAnchors) >= mayhemInGameDeckAnchorLimit {
		copy(h.inGameDeckAnchors, h.inGameDeckAnchors[1:])
		h.inGameDeckAnchors = h.inGameDeckAnchors[:len(h.inGameDeckAnchors)-1]
	}
	h.inGameDeckAnchors = append(h.inGameDeckAnchors, mayhemInGameDeckAnchor{
		gameIDHash:     gameIDHash,
		championID:     championID,
		cardCount:      cardCount,
		round:          round,
		slotAugmentIDs: slotIDs,
		lock:           cloneMayhemInGameRoundLock(lock),
	})
}

func (h *mayhemOverlayHub) clearInGameDeckAnchorLocksLocked() {
	for i := range h.inGameDeckAnchors {
		h.inGameDeckAnchors[i].lock = mayhemInGameRoundLock{}
	}
}

func (h *mayhemOverlayHub) storeInGameRoundLockLocked(
	gameIDHash string,
	championID int,
	cardCount int,
	round int,
	engineRound int,
	settings MayhemOverlayInGameSettings,
	dataVersion uint64,
	statsReady bool,
	stylesReady bool,
	patch string,
	cards []MayhemOverlayInGameCard,
) {
	slots := make([]mayhemInGameLockedSlot, len(cards))
	for i, c := range cards {
		slots[i] = mayhemInGameLockedSlot{
			status:    c.Status,
			augmentID: c.AugmentID,
		}
	}
	lock := mayhemInGameRoundLock{
		valid:       true,
		gameIDHash:  gameIDHash,
		championID:  championID,
		round:       round,
		engineRound: engineRound,
		settings:    settings,
		dataVersion: dataVersion,
		statsReady:  statsReady,
		stylesReady: stylesReady,
		patch:       patch,
		slots:       slots,
		cards:       cloneMayhemInGameCards(cards),
	}
	h.inGameRoundLock = lock
	h.upsertInGameDeckAnchorLocked(gameIDHash, championID, cardCount, round, lock)
}

func sameMayhemInGameLockScope(
	lock *mayhemInGameRoundLock,
	gameIDHash string,
	championID int,
	round int,
	settings MayhemOverlayInGameSettings,
	dataVersion uint64,
	cardCount int,
) bool {
	if lock == nil || !lock.valid {
		return false
	}
	return lock.gameIDHash == gameIDHash &&
		lock.championID == championID &&
		lock.round == round &&
		lock.settings == settings &&
		lock.dataVersion == dataVersion &&
		len(lock.slots) == cardCount &&
		len(lock.cards) == cardCount
}

// reconcileMayhemInGameLockedSlots 在同轮锁定作用域下按单个槽校验状态转移：
//   - reroll 帧完全放行（由识别引擎显式触发单槽刷新清旧/出新）；
//   - 非 reroll 帧按单槽独立禁止退化：已 ready(id>=1000) 槽禁止退回 loading/unknown 或被 Arena 脏 ID（<1000）覆写，
//     unknown 槽禁止退回 loading 或被 Arena 脏 ID（<1000）覆写；
//   - 非 reroll 帧放行有效状态前进与更正：loading/unknown -> ready(id>=1000) 单向升级，以及 ready(A) -> ready(B)（B>=1000，覆盖收起展开改 1 张卡与误识别纠正），
//     且单个槽升级绝不削弱同帧其他槽的防退化保护。
func reconcileMayhemInGameLockedSlots(
	lock *mayhemInGameRoundLock,
	incoming []MayhemOverlayInGameCard,
	trigger string,
) ([]MayhemOverlayInGameCard, bool) {
	out := make([]MayhemOverlayInGameCard, len(incoming))
	copy(out, incoming)
	isReroll := trigger == MayhemTriggerReroll

	slotsChanged := false
	for i := range out {
		prev := lock.slots[i]
		cur := &out[i]
		if !isReroll {
			if prev.status == MayhemSlotStatusReady && prev.augmentID >= mayhemMinAugmentID {
				// 禁止已 ready 槽退化为 loading/unknown 或被 Arena 脏 ID（<1000）覆写，但放行切换为另一个合法海斗 augmentID（重随改一张卡、误识别纠正）。
				if cur.Status != MayhemSlotStatusReady || cur.AugmentID < mayhemMinAugmentID {
					cur.Status = prev.status
					cur.AugmentID = prev.augmentID
				}
			} else if prev.status == MayhemSlotStatusUnknown && (cur.Status == MayhemSlotStatusLoading || (cur.Status == MayhemSlotStatusReady && cur.AugmentID < mayhemMinAugmentID)) {
				// 禁止已落稳 unknown 槽退回 loading 或被 Arena 脏 ID（<1000）覆写。
				cur.Status = prev.status
				cur.AugmentID = prev.augmentID
			}
		}
		if cur.Status != prev.status || cur.AugmentID != prev.augmentID {
			slotsChanged = true
		}
	}
	return out, slotsChanged
}

func hasMissingReadyCardName(cards []MayhemOverlayInGameCard) bool {
	for _, c := range cards {
		if c.Status == MayhemSlotStatusReady && c.AugmentID > 0 && strings.TrimSpace(c.Name) == "" {
			return true
		}
	}
	return false
}

// backfillMayhemInGameLockedCards 在统计已锁定前提下仅执行单向补齐：
// - 补齐此前为空的海克斯中文名；
// - 当 stylesReady 从 false -> true 时仅回填底行 StyleFit，严禁改动已锁定的 WinRate/Tier/StageRank/Games/Recommended。
func backfillMayhemInGameLockedCards(
	locked []MayhemOverlayInGameCard,
	settings MayhemOverlayInGameSettings,
	hero *mayhemInGameHeroData,
	fallbackStyles []MayhemStyle,
	allowStyleFit bool,
) []MayhemOverlayInGameCard {
	out := cloneMayhemInGameCards(locked)
	styles := fallbackStyles
	if hero != nil && hero.Styles != nil {
		styles = hero.Styles
	}
	bundledNames := bundledMayhemAugmentNames()
	for i := range out {
		card := &out[i]
		if card.Status != MayhemSlotStatusReady || card.AugmentID <= 0 {
			continue
		}
		if strings.TrimSpace(card.Name) == "" {
			if hero != nil {
				if name := hero.AugmentNames[card.AugmentID]; name != "" {
					card.Name = name
				}
			}
			if card.Name == "" {
				if name := bundledNames[card.AugmentID]; name != "" {
					card.Name = name
				}
			}
		}
		if allowStyleFit {
			if settings.StyleFitHint {
				card.StyleFit = lookupMayhemStyleFit(card.AugmentID, styles)
			} else {
				card.StyleFit = nil
			}
		}
	}
	return out
}

// resolveInGameHeroData 优先使用当前对局的完整快照或预热已交付的统计。
func (h *mayhemOverlayHub) resolveInGameHeroData(championID int, frame mayhemInGameFrame) (*mayhemInGameHeroData, []MayhemStyle) {
	if championID <= 0 {
		return nil, nil
	}
	h.mu.Lock()
	if !h.isCurrentInGameFrameLocked(frame) || !h.app.mayhemAssistEnabled("augmentCards") {
		h.mu.Unlock()
		return nil, nil
	}
	var fallbackStyles []MayhemStyle
	if h.cache.hasStyles && h.cache.stylesChampID == championID && len(h.cache.styles) > 0 {
		fallbackStyles = append([]MayhemStyle(nil), h.cache.styles...)
	}
	hero := h.inGameHeroCache[championID]
	if hero != nil {
		h.mu.Unlock()
		return hero, fallbackStyles
	}
	partial := h.inGameHeroStats
	loader := h.loadInGameHeroFn
	if partial != nil && partial.ChampionID == championID {
		if loader == nil && !partial.isComplete() {
			// 无订阅者时写入的半成品统计在订阅恢复后可能尚未启动预热，此处持锁幂等补触发。
			h.triggerInGameHeroWarmLocked(championID, frame.dataVersion)
		}
		h.mu.Unlock()
		return partial, fallbackStyles
	}
	provider := h.app.champions
	h.mu.Unlock()

	if loader != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		loaded, err := loader(ctx, championID)
		expired := ctx.Err() != nil
		cancel()
		if err == nil && !expired {
			hero = loaded
		}
	} else {
		hero = tryLoadMayhemInGameHeroFromMemory(provider, championID, fallbackStyles)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.isCurrentInGameFrameLocked(frame) || !h.app.mayhemAssistEnabled("augmentCards") {
		return nil, nil
	}
	if hero != nil && hero.isComplete() {
		h.storeInGameHeroCacheLocked(hero)
	} else if loader == nil {
		// 若内存中已有统计快照（仅缺名称或流派），保留为已就绪统计，供当前与后续帧复用并避免预热重复推统计帧。
		if hero != nil && (h.inGameHeroStats == nil || h.inGameHeroStats.ChampionID != championID) {
			h.inGameHeroStats = hero
		}
		h.triggerInGameHeroWarmLocked(championID, frame.dataVersion)
	}
	return hero, fallbackStyles
}

func (h *mayhemOverlayHub) storeInGameHeroCacheLocked(hero *mayhemInGameHeroData) {
	if h.inGameHeroCache == nil {
		h.inGameHeroCache = make(map[int]*mayhemInGameHeroData, 2)
	}
	if len(h.inGameHeroCache) >= mayhemInGameHeroCacheLimit {
		if _, exists := h.inGameHeroCache[hero.ChampionID]; !exists {
			h.inGameHeroCache = make(map[int]*mayhemInGameHeroData, 2)
		}
	}
	h.inGameHeroCache[hero.ChampionID] = hero
}

// setInGameWarmAttemptsLocked 参照 storeInGameHeroCacheLocked 使用 mayhemInGameHeroCacheLimit 限制重试计数表容量，
// 防止长期运行时 map 无界增长。
func (h *mayhemOverlayHub) setInGameWarmAttemptsLocked(championID int, attempts int) {
	if h.inGameWarmAttempts == nil {
		h.inGameWarmAttempts = make(map[int]int, 2)
	}
	if len(h.inGameWarmAttempts) >= mayhemInGameHeroCacheLimit {
		if _, exists := h.inGameWarmAttempts[championID]; !exists {
			h.inGameWarmAttempts = make(map[int]int, 2)
		}
	}
	h.inGameWarmAttempts[championID] = attempts
}

func (h *mayhemOverlayHub) incrementInGameWarmAttemptLocked(championID int) int {
	next := h.inGameWarmAttempts[championID] + 1
	h.setInGameWarmAttemptsLocked(championID, next)
	return next
}

// triggerInGameHeroWarmLocked 单飞预热，独立限制每次请求的耗时、总尝试次数上限并逐步延长重试间隔。
func (h *mayhemOverlayHub) triggerInGameHeroWarmLocked(championID int, dataVersion uint64) {
	if len(h.subscribers) == 0 || h.app.champions == nil || !h.inGameOverlayEmit || !h.app.mayhemAssistEnabled("augmentCards") {
		return
	}
	if h.inGameWarmAttempts[championID] >= mayhemInGameWarmMaxAttempts {
		return
	}
	if h.inGameWarmCancel != nil {
		if h.inGameWarmChamp == championID {
			return
		}
		h.inGameWarmCancel()
		h.inGameHeroStats = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.inGameWarmCancel = cancel
	h.inGameWarmDone = done
	h.inGameWarmChamp = championID
	provider := h.app.champions
	initialDelay := h.inGameWarmRetryDelay
	if initialDelay <= 0 {
		initialDelay = mayhemInGameWarmInitialRetryDelay
	}
	maxDelay := h.inGameWarmMaxRetryDelay
	if maxDelay <= 0 {
		maxDelay = mayhemInGameWarmMaxRetryDelay
	}
	if initialDelay > maxDelay {
		maxDelay = initialDelay
	}
	statsTimeout := h.inGameWarmTimeouts.stats
	if statsTimeout <= 0 {
		statsTimeout = mayhemInGameWarmStatsTimeout
	}
	namesTimeout := h.inGameWarmTimeouts.names
	if namesTimeout <= 0 {
		namesTimeout = mayhemInGameWarmNamesTimeout
	}
	stylesTimeout := h.inGameWarmTimeouts.styles
	if stylesTimeout <= 0 {
		stylesTimeout = mayhemInGameWarmStylesTimeout
	}
	clockNow := h.inGameWarmNow
	if clockNow == nil {
		clockNow = time.Now
	}
	waitFn := h.inGameWarmWait
	if waitFn == nil {
		waitFn = waitMayhemInGameWarmDelay
	}
	var initialStats *mayhemInGameHeroData
	var publishedStatsPatch string
	if h.inGameHeroStats != nil && h.inGameHeroStats.ChampionID == championID {
		initialStats = h.inGameHeroStats
		publishedStatsPatch = initialStats.Patch
	}

	isCurrentLocked := func() bool {
		return ctx.Err() == nil && h.inGameWarmDone == done && h.inGameDataVersion == dataVersion
	}
	go func() {
		defer recoverPanic("mayhem_ingame_overlay.warm_hero")
		defer func() {
			cancel()
			h.mu.Lock()
			if h.inGameWarmDone == done {
				h.cancelInGameWarmLocked()
				// 完整数据已落缓存或统计不属于当前英雄时才清理临时统计；达到重试上限退出时必须保留已可用统计。
				if h.inGameHeroCache[championID] != nil || (h.inGameHeroStats != nil && h.inGameHeroStats.ChampionID != championID) {
					h.inGameHeroStats = nil
				}
			}
			h.mu.Unlock()
			close(done)
		}()

		stats := initialStats
		publishedNames := stats != nil && !stats.namesPending
		publishStats := func(hero *mayhemInGameHeroData) {
			stats = hero
			h.mu.Lock()
			if !isCurrentLocked() || h.inGameHeroCache[championID] != nil {
				h.mu.Unlock()
				return
			}
			// 同一版本的统计已推送过时不再重复推帧，仅同步最新快照。
			samePatch := hero.Patch != "" && publishedStatsPatch == hero.Patch &&
				h.inGameHeroStats != nil && h.inGameHeroStats.ChampionID == championID && h.inGameHeroStats.Patch == hero.Patch
			h.inGameHeroStats = hero
			if samePatch {
				h.mu.Unlock()
				return
			}
			publishedStatsPatch = hero.Patch
			if !hero.namesPending {
				publishedNames = true
			}
			frame := h.nextInGameFrameLocked()
			h.mu.Unlock()
			h.renderInGameFrame(frame)
		}

		delay := initialDelay
		backoffWaits := 0
		for ctx.Err() == nil {
			var loaded *mayhemInGameHeroData
			var version *aramkitVersion
			var err error
			if stats == nil {
				statsCtx, endStats := context.WithTimeout(ctx, statsTimeout)
				var v aramkitVersion
				loaded, v, err = loadMayhemInGameHeroStats(statsCtx, provider, championID)
				endStats()
				if err == nil && loaded != nil {
					version = &v
					if !loaded.isComplete() {
						publishStats(loaded)
					}
				}
			} else {
				loaded = stats
			}
			if err == nil && loaded != nil && loaded.namesPending {
				namesCtx, endNames := context.WithTimeout(ctx, namesTimeout)
				loaded, err = loadMayhemInGameHeroNames(namesCtx, provider, loaded, version)
				endNames()
			}
			if err == nil && loaded != nil && loaded.Styles == nil {
				stylesCtx, endStyles := context.WithTimeout(ctx, stylesTimeout)
				loaded, err = loadMayhemInGameHeroStyles(stylesCtx, provider, loaded)
				endStyles()
			}
			if err == nil && (loaded == nil || !loaded.isComplete()) {
				err = ctx.Err()
				if err == nil {
					err = errors.New("incomplete in-game hero warmup")
				}
			}

			if ctx.Err() != nil {
				return
			}

			h.mu.Lock()
			if !isCurrentLocked() {
				h.mu.Unlock()
				return
			}
			if err == nil && loaded != nil && loaded.isComplete() {
				h.storeInGameHeroCacheLocked(loaded)
				delete(h.inGameWarmAttempts, championID)
				frame := h.nextInGameFrameLocked()
				h.mu.Unlock()
				h.renderInGameFrame(frame)
				return
			}

			// 区分 stats/names/styles 失败阶段，用于诊断归因与断点续传。
			stage := mayhemInGameWarmErrorStage(err)
			if stage == "" {
				switch {
				case loaded == nil:
					stage = mayhemInGameWarmStageStats
				case loaded.namesPending:
					stage = mayhemInGameWarmStageNames
				default:
					stage = mayhemInGameWarmStageStyles
				}
			}

			// 仅保留同版本统计（含已补齐的名称）；版本推进导致 loaded==nil 时清空，下次重试重载新版本统计。
			if loaded != nil {
				stats = loaded
				h.inGameHeroStats = loaded
			} else {
				stats = nil
				h.inGameHeroStats = nil
				publishedStatsPatch = ""
				publishedNames = false
			}

			cooldownWait, isBackoff := mayhemInGameWarmBackoffWait(err, clockNow(), delay)
			var attempts int
			var exhausted bool
			var waitDelay time.Duration
			reason := "load-failed"
			if isBackoff {
				// 命中 ARAMKit 本地冷却拦截不消耗真实尝试额度，改为等到冷却结束后再发真正请求；
				// 同时设置冷却等待总上限，防止异常时钟或持续冷却演变为无界循环。
				backoffWaits++
				reason = "backoff"
				if backoffWaits >= mayhemInGameWarmMaxBackoffWaits {
					attempts = mayhemInGameWarmMaxAttempts
					h.setInGameWarmAttemptsLocked(championID, attempts)
					exhausted = true
				} else {
					attempts = h.inGameWarmAttempts[championID]
					waitDelay = cooldownWait
				}
			} else {
				attempts = h.incrementInGameWarmAttemptLocked(championID)
				exhausted = attempts >= mayhemInGameWarmMaxAttempts
				waitDelay = delay
				delay = min(delay*2, maxDelay)
				if errors.Is(err, context.DeadlineExceeded) {
					reason = "timeout"
				}
			}

			var degradeFrame mayhemInGameFrame
			if exhausted && stats != nil && !stats.namesPending && !publishedNames {
				// 流派最终耗尽但海克斯名称表已加载成功，退出前补推一次让当前卡展示完整中文名。
				publishedNames = true
				degradeFrame = h.nextInGameFrameLocked()
			}
			h.mu.Unlock()

			if degradeFrame.update != nil {
				h.renderInGameFrame(degradeFrame)
			}

			if exhausted {
				// 达到重试上限后仅记录一条终止诊断并退出，保留已经可用的统计。
				h.app.recordDiagnostic(map[string]any{
					"event":       "mayhem_ingame_hero_warm_exhausted",
					"champion_id": championID,
					"stage":       stage,
					"reason":      reason,
					"attempts":    attempts,
				})
				return
			}
			h.app.recordDiagnostic(map[string]any{
				"event":       "mayhem_ingame_hero_warm_retry",
				"champion_id": championID,
				"stage":       stage,
				"reason":      reason,
				"attempt":     attempts,
				"delay_ms":    waitDelay.Milliseconds(),
			})
			if waitErr := waitFn(ctx, waitDelay); waitErr != nil {
				return
			}
		}
	}()
}

// cancelInGameWarmLocked 摘除在途局内数据预热句柄，调用方释放 h.mu 后执行 cancel 与可选等待。
func (h *mayhemOverlayHub) cancelInGameWarmLocked() (context.CancelFunc, chan struct{}) {
	cancel := h.inGameWarmCancel
	done := h.inGameWarmDone
	h.inGameWarmCancel = nil
	h.inGameWarmDone = nil
	h.inGameWarmChamp = 0
	return cancel, done
}

func (h *mayhemOverlayHub) invalidateInGameDataLocked() (context.CancelFunc, chan struct{}) {
	h.inGameDataVersion++
	h.inGameHeroCache = nil
	h.inGameHeroStats = nil
	h.inGameWarmAttempts = nil
	h.inGameRoundLock = mayhemInGameRoundLock{}
	// 同局数据版本刷新时仅清空各卡组锚点内缓存的旧版本卡片结果，保留卡组->轮次映射；换局或离局时彻底清空 inGameDeckAnchors。
	h.clearInGameDeckAnchorLocksLocked()
	return h.cancelInGameWarmLocked()
}

// clearInGameRuntimeStateLocked 清空局内可见态、英雄查表缓存、轮次结果锁、卡组锚定记录与最新识别事件快照，并摘除在途预热协程。
func (h *mayhemOverlayHub) clearInGameRuntimeStateLocked() (context.CancelFunc, chan struct{}) {
	h.cache.inGameVisible = false
	h.cache.lastInGameFrame = nil
	h.lastInGameUpdate = nil
	h.inGameGameIDHash = ""
	h.inGameFrameVersion++
	h.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
	h.inGameDeckAnchors = nil
	return h.invalidateInGameDataLocked()
}

// configureMayhemInGameOverlay 统一按内部开关接通或断开 T11 监管器、T13 回调注册与 SSE in-game 输出。
// 显式关闭时保持 overlayEmit=false、零请求和零窗口。
func (a *app) configureMayhemInGameOverlay(enabled bool) {
	if a == nil {
		return
	}
	if !enabled {
		if a.mayhemRecognizer != nil {
			a.mayhemRecognizer.setOverlayEmit(false)
		}
		hub := a.existingMayhemOverlayHub()
		if hub != nil {
			hub.mu.Lock()
			wasWired := hub.inGameOverlayWired
			hub.inGameOverlayWired = false
			hub.mu.Unlock()
			if wasWired {
				SetMayhemInGameStateHandler(nil)
			}
			a.SetMayhemInGameOverlayEmit(false)
		}
		return
	}

	if a.mayhemRecognizer != nil {
		a.mayhemRecognizer.setOverlayEmit(true)
	}
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.inGameOverlayWired = true
	hub.mu.Unlock()
	a.SetMayhemInGameOverlayEmit(true)
	SetMayhemInGameStateHandler(a.HandleMayhemRecognizerInGameState)
}
