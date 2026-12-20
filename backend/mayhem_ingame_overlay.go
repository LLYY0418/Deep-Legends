package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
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

	// mayhemInGameCardMinSample 遵循 R328 D16：样本数 Games > 0 即下发统计，不再用 500 场隐藏胜率；
	// 小样本防抢推荐由下方贝叶斯收缩胜率（m=200）承担。
	mayhemInGameCardMinSample = 1

	// mayhemInGameBayesPriorStrength 为 R328 D16 推荐排序贝叶斯收缩强度 m=200（向该统计表整体加权均值收缩）。
	mayhemInGameBayesPriorStrength = 200.0

	// mayhemInGameGuardMinConfidence 为 Hub 层拒绝低置信覆盖已知槽的最低置信度门槛。
	mayhemInGameGuardMinConfidence = 0.70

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

	// mayhemInGameRecommendCacheLimit 限制局内推荐纯函数记忆化缓存的条目上限，避免异常长局内存增长。
	mayhemInGameRecommendCacheLimit = 32
)

// mayhemInGameRoundTracker 仅追踪单局「当前这一轮」的轮次号、按槽位记录的合法海克斯 ID 与排序去重集合（D10）：
//   - 卡数变化（3 <-> 4）：无论是否先经过消失事件或旧轮 deckIDs 是否为空，一律立刻判新一轮（round+1）；
//   - 卡组一直可见时（!softHidden）：同一事件内 >=2 个原有效槽同时换为不同有效 ID（>=1000）按新一轮（round+1）处理；
//     仅 1 槽重随或识别纠错保持轮次不变并同步更新槽位（0 不清零）；
//   - 卡组消失后再出现（softHidden）：只要任一已识别 ID 不在 deckIDs 里立刻判新一轮（round+1）；
//     全部在 deckIDs 里则暂定当前轮以命中缓存，待全部槽到齐且排序集合与 deckIDs 完全相等时确认是同一轮。
type mayhemInGameRoundTracker struct {
	valid        bool
	softHidden   bool
	deckComplete bool
	gameIDHash   string
	championID   int
	cardCount    int
	round        int
	slotIDs      []int64
	deckIDs      []int64
}

// mayhemInGameRecommendInput 封装局内推荐纯函数的全部确定性输入（零隐式状态、零槽位顺序依赖）。
type mayhemInGameRecommendInput struct {
	ChampionID    int
	Patch         string
	Round         int
	CardCount     int
	Settings      MayhemOverlayInGameSettings
	Hero          *mayhemInGameHeroData // 本局冻结的只读快照
	SortedIDs     []int64               // 已去重升序的合法海克斯 ID 集合（>= mayhemMinAugmentID）
	AllSlotsReady bool                  // 是否所有槽位均已 ready、无重复 ID 且为合法海斗 ID（D9 完备门禁）
}

// mayhemInGameRecommendationResult 为纯函数产出的按 AugmentID 索引的卡片指标与唯一推荐 ID。
type mayhemInGameRecommendationResult struct {
	Patch         string
	StatsReady    bool
	StylesReady   bool
	StatRound     int  // 实际查询的统计表轮次：1..4 表示 hero.Stages[round]，0 表示非分轮表（hero.All 或无统计）
	UsedAllTable  bool // true 表示本次实际回退查询了非空 hero.All，前端不得标注「第 N 轮胜率」
	CardsByID     map[int64]MayhemOverlayInGameCard
	RecommendedID int64
}

// mayhemInGameRecommendCacheKey 为推荐纯函数记忆化缓存键（纯值类型，按排序后 ID 集合寻址，与槽位顺序无关）。
type mayhemInGameRecommendCacheKey struct {
	gameIDHash     string
	championID     int
	patch          string
	round          int
	cardCount      int
	dataVersion    uint64
	recommendBadge bool
	styleFitHint   bool
	stylesEpoch    uint64
	allSlotsReady  bool
	idCount        int
	sortedIDs      [4]int64
}

type mayhemRecommendCandidate struct {
	augmentID        int64
	quantizedWinRate int64
	games            int
	stageRank        int
	quantizedPick    int64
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

// bundledMayhemAugmentNames 从内置静态海克斯快照与当前版本海斗快照合并构建纯内存 ID→中文名兜底表，零磁盘/网络 IO。
var bundledMayhemAugmentNames = sync.OnceValue(func() map[int64]string {
	state := readBundledAugments()
	mayhemSnap := readCurrentMayhem()
	out := make(map[int64]string, len(state.rows)+len(mayhemSnap.Augments))
	for _, row := range state.rows {
		if row.ID <= 0 || row.Unknown {
			continue
		}
		if name := trimAugmentTrailingPunct(row.Name); name != "" {
			out[row.ID] = name
		}
	}
	// 合并 mayhem_augments 快照中 augment_catalog 缺失的新海克斯名称（如 3116/3055/3170 等）。
	for _, item := range mayhemSnap.Augments {
		id := int64(item.ID)
		if id <= 0 {
			continue
		}
		if _, exists := out[id]; exists {
			continue
		}
		if name := trimAugmentTrailingPunct(item.Name); name != "" {
			out[id] = name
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
// 注意：绝不把选人期 fallbackStyles 写入 hero.Styles，避免把 hero.Styles / stylesReady 锁死而阻止后台预热加载真实流派。
func tryLoadMayhemInGameHeroFromMemory(p *championProvider, championID int) *mayhemInGameHeroData {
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

	var styles []MayhemStyle
	if !hasEligibleMayhemCombo(rawDetail.AugmentCombinations) {
		styles = []MayhemStyle{}
	} else if singleLoaded {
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
			// 单局中途上游版本刷新时保留本局已冻结的统计快照，绝不静默清空切换 Patch。
			return hero, &mayhemInGameHeroLoadError{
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
	if hero.Patch != "" && result.Patch != hero.Patch {
		// 单局中途上游版本刷新时保留本局已冻结的统计快照，绝不静默清空切换 Patch。
		return hero, &mayhemInGameHeroLoadError{
			stage: mayhemInGameWarmStageStyles,
			err:   fmt.Errorf("ARAMKit patch changed during in-game hero warmup"),
		}
	}
	full := *hero
	full.Styles = cloneMayhemInGameStyles(result.Styles)
	return &full, nil
}

// resolveMayhemStyleFitItemIcons 按 coreItems 顺序从流派已解析的 ItemIcons 候选中提取对应条目（深拷贝）。
func resolveMayhemStyleFitItemIcons(coreItems []int, style *MayhemStyle) []MayhemItemIcon {
	if len(coreItems) == 0 || style == nil || len(style.ItemIcons) == 0 {
		return nil
	}
	byID := make(map[int]MayhemItemIcon, len(style.ItemIcons))
	for _, icon := range style.ItemIcons {
		if icon.ID > 0 {
			byID[icon.ID] = icon
		}
	}
	out := make([]MayhemItemIcon, 0, len(coreItems))
	for _, id := range coreItems {
		icon, ok := byID[id]
		if !ok {
			continue
		}
		cp := icon
		cp.Sources = append([]string(nil), icon.Sources...)
		out = append(out, cp)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// lookupMayhemStyleFit 为单个海克斯匹配当前英雄的推荐流派（优先命中核心海克斯与最高胜率流派）。
func lookupMayhemStyleFit(augmentID int64, styles []MayhemStyle) *MayhemOverlayInGameStyleFit {
	if augmentID < mayhemMinAugmentID || len(styles) == 0 {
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
		ItemIcons: resolveMayhemStyleFitItemIcons(coreItems, matched),
	}
}

func fillMayhemCardMissingName(card *MayhemOverlayInGameCard, hero *mayhemInGameHeroData, bundledNames map[int64]string) {
	if card == nil || card.AugmentID < mayhemMinAugmentID || strings.TrimSpace(card.Name) != "" {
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

// canonicalizeMayhemAugmentIDs 过滤非法 ID（< mayhemMinAugmentID）、升序排序并去重，消除槽位顺序影响。
func canonicalizeMayhemAugmentIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	filtered := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id >= mayhemMinAugmentID {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i] < filtered[j] })
	out := filtered[:1]
	for _, id := range filtered[1:] {
		if id != out[len(out)-1] {
			out = append(out, id)
		}
	}
	return out
}

// normalizeMayhemSlotIDs 提取当前槽位列表的规范化海克斯 ID 集合（排序去重），
// 仅当槽位数与 cardCount 一致、全部槽位均已 ready 且为合法海斗 ID、且无重复 ID 时返回 allSlotsReady=true（D9）。
func normalizeMayhemSlotIDs(cards []MayhemOverlayInGameCard, cardCount int) ([]int64, bool) {
	if len(cards) == 0 {
		return nil, false
	}
	expectedCount := cardCount
	if expectedCount <= 0 {
		expectedCount = len(cards)
	}
	ids := make([]int64, 0, len(cards))
	allSlotsReady := len(cards) == expectedCount
	for _, c := range cards {
		if c.Status != MayhemSlotStatusReady || c.AugmentID < mayhemMinAugmentID {
			allSlotsReady = false
			continue
		}
		ids = append(ids, c.AugmentID)
	}
	sortedIDs := canonicalizeMayhemAugmentIDs(ids)
	if len(sortedIDs) != expectedCount {
		allSlotsReady = false
	}
	return sortedIDs, allSlotsReady
}

// selectMayhemInGameStatTable 仅依据英雄与轮次为整组海克斯选择同一张统计表，绝不看组内包含哪些卡：
// 当 round∈[1..4] 且 hero.Stages[round] 非空时，整组固定查 hero.Stages[round]（某张卡查不到时按样本不足处理）；
// 否则整组统一退回 hero.All，并将返回的分轮口径号置为 0。
func selectMayhemInGameStatTable(hero *mayhemInGameHeroData, round int) (map[int64]mayhemInGameAugmentStat, int) {
	if hero == nil {
		return nil, 0
	}
	if round >= 1 && round <= 4 {
		if stageMap := hero.Stages[round]; len(stageMap) > 0 {
			return stageMap, round
		}
	}
	return hero.All, 0
}

// quantizeMayhemRate 将 0..1 比率量化为百万分之一整数，消除二进制浮点误差并保证严格弱序传递性。
func quantizeMayhemRate(rate float64) int64 {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 0
	}
	return int64(math.Round(rate * 1e6))
}

// computeMayhemStatTableMeanWinRate 确定性地计算统计表的场次加权平均胜率（按 ID 升序累加消除浮点抖动），
// 作为 R328 D16 贝叶斯收缩胜率（m=200）的先验均值；表无有效样本时回退 fallback（英雄整体胜率）。
func computeMayhemStatTableMeanWinRate(table map[int64]mayhemInGameAugmentStat, fallback float64) float64 {
	if len(table) > 0 {
		ids := make([]int64, 0, len(table))
		for id, st := range table {
			if st.Games > 0 && st.WinRate > 0 && st.WinRate <= 1 {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			var weightedSum float64
			var totalGames float64
			for _, id := range ids {
				st := table[id]
				g := float64(st.Games)
				weightedSum += st.WinRate * g
				totalGames += g
			}
			if totalGames > 0 {
				mean := weightedSum / totalGames
				if mean > 0 && mean < 1 {
					return mean
				}
			}
		}
	}
	if fallback > 0 && fallback < 1 {
		return fallback
	}
	return 0.5
}

// isBetterMayhemRecommendCandidate 按确定性严格全序比较两张达标候选卡（完全不依赖槽位顺序）：
// 贝叶斯收缩胜率（m=200）降序 -> 场次降序 -> StageRank 升序 -> 量化选取率降序 -> AugmentID 升序。
func isBetterMayhemRecommendCandidate(a, b mayhemRecommendCandidate) bool {
	if a.quantizedWinRate != b.quantizedWinRate {
		return a.quantizedWinRate > b.quantizedWinRate
	}
	if a.games != b.games {
		return a.games > b.games
	}
	aHasRank := a.stageRank > 0
	bHasRank := b.stageRank > 0
	if aHasRank != bHasRank {
		return aHasRank
	}
	if aHasRank && a.stageRank != b.stageRank {
		return a.stageRank < b.stageRank
	}
	if a.quantizedPick != b.quantizedPick {
		return a.quantizedPick > b.quantizedPick
	}
	return a.augmentID < b.augmentID
}

// computeMayhemInGameRecommendation 为局内海克斯推荐纯函数：
// 仅依赖英雄、本局冻结 Patch、轮次、卡数、设置、冻结的 hero 快照、排序去重后的 ID 集合与槽位完备标志；
// 满足全组同口径统计表、R328 D16 贝叶斯收缩胜率排序（m=200，界面仍展示原始胜率）以及 D9 完备门禁。
func computeMayhemInGameRecommendation(in mayhemInGameRecommendInput) mayhemInGameRecommendationResult {
	hero := in.Hero
	if hero != nil && in.ChampionID > 0 && hero.ChampionID > 0 && hero.ChampionID != in.ChampionID {
		hero = nil
	}
	effectivePatch := strings.TrimSpace(in.Patch)
	if effectivePatch == "" && hero != nil {
		effectivePatch = strings.TrimSpace(hero.Patch)
	}

	sortedIDs := canonicalizeMayhemAugmentIDs(in.SortedIDs)

	res := mayhemInGameRecommendationResult{
		Patch:       effectivePatch,
		StatsReady:  hero != nil,
		StylesReady: hero != nil && hero.Styles != nil,
		CardsByID:   make(map[int64]MayhemOverlayInGameCard, len(sortedIDs)),
	}

	var styles []MayhemStyle
	if res.StylesReady {
		// 仅在真实流派已就绪（StylesReady=true）时计算 StyleFit；StylesReady=false 时前端隐藏底行，不再计算回退流派。
		styles = hero.Styles
	}

	bundledNames := bundledMayhemAugmentNames()
	statTable, statRound := selectMayhemInGameStatTable(hero, in.Round)
	res.StatRound = statRound
	res.UsedAllTable = statRound == 0 && len(statTable) > 0
	fallbackPrior := 0.5
	if hero != nil && hero.ChampionWinRate > 0 && hero.ChampionWinRate < 1 {
		fallbackPrior = hero.ChampionWinRate
	}
	tablePriorWinRate := computeMayhemStatTableMeanWinRate(statTable, fallbackPrior)

	var best mayhemRecommendCandidate
	hasBest := false
	allHaveValidStat := len(sortedIDs) > 0

	for _, id := range sortedIDs {
		card := MayhemOverlayInGameCard{
			Status:    MayhemSlotStatusReady,
			AugmentID: id,
		}
		fillMayhemCardMissingName(&card, hero, bundledNames)

		var stat mayhemInGameAugmentStat
		hasStat := false
		if statTable != nil {
			stat, hasStat = statTable[id]
		}

		// R328 D16：只要 Games > 0 且胜率合法即完整下发原始统计；推荐排序改用贝叶斯收缩胜率（m=200）。
		if hasStat && stat.Games >= mayhemInGameCardMinSample && stat.WinRate > 0 && stat.WinRate <= 1 {
			card.Tier = stat.Tier
			card.WinRate = mayhemOverlayFloatPtr(stat.WinRate)
			if hero != nil && hero.ChampionWinRate > 0 && hero.ChampionWinRate <= 1 {
				card.DeltaWinRate = mayhemOverlayFloatPtr(stat.WinRate - hero.ChampionWinRate)
			}
			if stat.PickRate > 0 && stat.PickRate <= 1 {
				card.PickRate = mayhemOverlayFloatPtr(stat.PickRate)
			}
			card.StageRank = stat.StageRank
			card.StageTotal = stat.StageTotal
			card.Games = stat.Games

			// D9 完备门禁：仅当开启推荐、统计就绪且所有槽位均已 ready 时参与推荐角标竞选。
			if in.Settings.RecommendBadge && res.StatsReady && in.AllSlotsReady {
				shrunkWinRate := mayhemBayesianWinRate(stat.WinRate, stat.Games, tablePriorWinRate, mayhemInGameBayesPriorStrength)
				cand := mayhemRecommendCandidate{
					augmentID:        id,
					quantizedWinRate: quantizeMayhemRate(shrunkWinRate),
					games:            stat.Games,
					stageRank:        stat.StageRank,
					quantizedPick:    quantizeMayhemRate(stat.PickRate),
				}
				if !hasBest || isBetterMayhemRecommendCandidate(cand, best) {
					best = cand
					hasBest = true
				}
			}
		} else {
			// R328 D20（D9 口径）：任一槽在本轮统计表缺失有效样本时标记整组统计不全，不参与 ★推荐竞选。
			allHaveValidStat = false
			// R330 A4：分轮统计缺失该海克斯时，回退至 hero.All 仅用于展示（不伪造本轮排名，不参与推荐竞选）。
			fallbackApplied := false
			if statRound > 0 && hero != nil && len(hero.All) > 0 {
				if allStat, ok := hero.All[id]; ok && allStat.Games >= mayhemInGameCardMinSample && allStat.WinRate > 0 && allStat.WinRate <= 1 {
					card.Tier = allStat.Tier
					card.WinRate = mayhemOverlayFloatPtr(allStat.WinRate)
					if hero.ChampionWinRate > 0 && hero.ChampionWinRate <= 1 {
						card.DeltaWinRate = mayhemOverlayFloatPtr(allStat.WinRate - hero.ChampionWinRate)
					}
					if allStat.PickRate > 0 && allStat.PickRate <= 1 {
						card.PickRate = mayhemOverlayFloatPtr(allStat.PickRate)
					}
					card.Games = allStat.Games
					card.StatSource = "all"
					fallbackApplied = true
				}
			}
			if !fallbackApplied && hasStat && stat.Games > 0 {
				// 无合法胜率时仅透传场次、不伪造胜率、不参与推荐竞选。
				card.Games = stat.Games
			}
		}

		if in.Settings.StyleFitHint {
			card.StyleFit = lookupMayhemStyleFit(id, styles)
		}

		res.CardsByID[id] = card
	}

	// R328 D20（D9 完备口径）：任一槽 !hasStat 或 Games==0 时，其余卡照常显示原始胜率，整组不出 ★推荐。
	if !allHaveValidStat {
		hasBest = false
	}

	if hasBest {
		res.RecommendedID = best.augmentID
		if bestCard, ok := res.CardsByID[best.augmentID]; ok {
			bestCard.Recommended = true
			res.CardsByID[best.augmentID] = bestCard
		}
	}

	return res
}

// projectMayhemInGameRecommendation 将纯函数结果按当前帧的槽位顺序投影为深拷贝输出卡片切片；
// 对 loading/unknown 及 ID < mayhemMinAugmentID 的非法槽位强制清空所有旧指标，且至多只给 1 张卡点亮推荐角标。
func projectMayhemInGameRecommendation(slots []MayhemOverlayInGameCard, res mayhemInGameRecommendationResult) []MayhemOverlayInGameCard {
	if len(slots) == 0 {
		return slots
	}
	out := make([]MayhemOverlayInGameCard, len(slots))
	recommendedAssigned := false
	for i, slot := range slots {
		if slot.Status != MayhemSlotStatusReady || slot.AugmentID < mayhemMinAugmentID {
			status := slot.Status
			augID := slot.AugmentID
			if status == MayhemSlotStatusReady {
				// 拦截非法海克斯 ID（< mayhemMinAugmentID）时降级为 unknown 并清零 ID，避免前端误渲染为「样本不足」。
				status = MayhemSlotStatusUnknown
				augID = 0
			}
			out[i] = MayhemOverlayInGameCard{
				Slot:      slot.Slot,
				Status:    status,
				AugmentID: augID,
			}
			continue
		}
		if enriched, ok := res.CardsByID[slot.AugmentID]; ok {
			card := cloneMayhemInGameCard(enriched)
			card.Slot = slot.Slot
			if strings.TrimSpace(card.Name) == "" && strings.TrimSpace(slot.Name) != "" {
				card.Name = slot.Name
			}
			if card.Recommended {
				if recommendedAssigned {
					card.Recommended = false
				} else {
					recommendedAssigned = true
				}
			}
			out[i] = card
			continue
		}
		out[i] = MayhemOverlayInGameCard{
			Slot:      slot.Slot,
			Status:    slot.Status,
			AugmentID: slot.AugmentID,
			Name:      slot.Name,
		}
	}
	return out
}

func cloneMayhemInGameRecommendationResult(src mayhemInGameRecommendationResult) mayhemInGameRecommendationResult {
	cp := src
	if len(src.CardsByID) > 0 {
		cp.CardsByID = make(map[int64]MayhemOverlayInGameCard, len(src.CardsByID))
		for id, card := range src.CardsByID {
			cp.CardsByID[id] = cloneMayhemInGameCard(card)
		}
	}
	return cp
}

// enrichMayhemInGameCards 委托给推荐纯函数与槽位投影，保持调用签名兼容。
func enrichMayhemInGameCards(
	cards []MayhemOverlayInGameCard,
	round int,
	settings MayhemOverlayInGameSettings,
	hero *mayhemInGameHeroData,
	_ []MayhemStyle,
) []MayhemOverlayInGameCard {
	if len(cards) == 0 {
		return cards
	}
	sortedIDs, allSlotsReady := normalizeMayhemSlotIDs(cards, len(cards))
	champID := 0
	patch := ""
	if hero != nil {
		champID = hero.ChampionID
		patch = hero.Patch
	}
	res := computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
		ChampionID:    champID,
		Patch:         patch,
		Round:         round,
		CardCount:     len(cards),
		Settings:      settings,
		Hero:          hero,
		SortedIDs:     sortedIDs,
		AllSlotsReady: allSlotsReady,
	})
	return projectMayhemInGameRecommendation(cards, res)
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
		if len(c.StyleFit.ItemIcons) > 0 {
			sf.ItemIcons = make([]MayhemItemIcon, len(c.StyleFit.ItemIcons))
			for i, icon := range c.StyleFit.ItemIcons {
				icon.Sources = append([]string(nil), icon.Sources...)
				sf.ItemIcons[i] = icon
			}
		}
		cp.StyleFit = &sf
	}
	return cp
}

func freezeMayhemInGameHeroData(src *mayhemInGameHeroData) *mayhemInGameHeroData {
	if src == nil {
		return nil
	}
	cp := &mayhemInGameHeroData{
		ChampionID:      src.ChampionID,
		Patch:           strings.TrimSpace(src.Patch),
		ChampionWinRate: src.ChampionWinRate,
		namesPending:    src.namesPending,
	}
	if len(src.Stages) > 0 {
		cp.Stages = make(map[int]map[int64]mayhemInGameAugmentStat, len(src.Stages))
		for st, m := range src.Stages {
			if len(m) == 0 {
				continue
			}
			stageCopy := make(map[int64]mayhemInGameAugmentStat, len(m))
			for id, stat := range m {
				stageCopy[id] = stat
			}
			cp.Stages[st] = stageCopy
		}
	}
	if len(src.All) > 0 {
		cp.All = make(map[int64]mayhemInGameAugmentStat, len(src.All))
		for id, stat := range src.All {
			cp.All[id] = stat
		}
	}
	if len(src.AugmentNames) > 0 {
		cp.AugmentNames = make(map[int64]string, len(src.AugmentNames))
		for id, name := range src.AugmentNames {
			cp.AugmentNames[id] = name
		}
	}
	if src.Styles != nil {
		cp.Styles = cloneMayhemInGameStyles(src.Styles)
	}
	return cp
}

// mergeFrozenMayhemInGameHeroData 保留本局已冻结的统计表与 Patch，仅接受同 Patch 的名称与流派补齐，返回新只读快照。
func mergeFrozenMayhemInGameHeroData(base, incoming *mayhemInGameHeroData) (*mayhemInGameHeroData, bool) {
	if incoming == nil {
		return base, false
	}
	if base == nil || base.ChampionID != incoming.ChampionID {
		return freezeMayhemInGameHeroData(incoming), true
	}
	incomingPatch := strings.TrimSpace(incoming.Patch)
	if base.Patch != "" && incomingPatch != "" && base.Patch != incomingPatch {
		return base, false
	}

	merged := *base
	changed := false
	if merged.Patch == "" && incomingPatch != "" {
		merged.Patch = incomingPatch
		changed = true
	}
	if (!incoming.namesPending && base.namesPending) || len(incoming.AugmentNames) > 0 {
		nextNames := make(map[int64]string, len(base.AugmentNames)+len(incoming.AugmentNames))
		for id, name := range base.AugmentNames {
			nextNames[id] = name
		}
		for id, name := range incoming.AugmentNames {
			if trimmed := strings.TrimSpace(name); trimmed != "" && nextNames[id] != trimmed {
				nextNames[id] = trimmed
				changed = true
			}
		}
		if !incoming.namesPending && base.namesPending {
			merged.namesPending = false
			changed = true
		}
		merged.AugmentNames = nextNames
	}
	if incoming.Styles != nil && base.Styles == nil {
		merged.Styles = cloneMayhemInGameStyles(incoming.Styles)
		changed = true
	}
	if !changed {
		return base, false
	}
	return &merged, true
}

// extractMayhemSlotIDs 按槽位下标提取当前帧中已识别且合法（ready 且 >= mayhemMinAugmentID）的海克斯 ID，
// 未就绪或非法槽位记为 0，用于可见态下仅按槽位更新重随或补齐空槽。
func extractMayhemSlotIDs(cards []MayhemOverlayInGameCard, cardCount int) []int64 {
	expected := cardCount
	if expected <= 0 {
		expected = len(cards)
	}
	if expected <= 0 {
		return nil
	}
	slots := make([]int64, expected)
	for i, c := range cards {
		idx := c.Slot
		if idx < 0 || idx >= expected {
			idx = i
		}
		if idx < 0 || idx >= expected {
			continue
		}
		if c.Status == MayhemSlotStatusReady && c.AugmentID >= mayhemMinAugmentID {
			slots[idx] = c.AugmentID
		}
	}
	return slots
}

// clampMayhemInitialRound 将本局首个卡组的初始轮次收敛在 [1..4]，引擎未提供或非法时取 1（D10 规则 3）。
func clampMayhemInitialRound(evRound int) int {
	if evRound < 1 {
		return 1
	}
	if evRound > 4 {
		return 4
	}
	return evRound
}

func slicesEqualInt64(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// allSortedInt64InSet 判断升序去重切片 ids 中的每个元素是否都在升序去重集合 set 中（空切片视为全部在集合内）。
func allSortedInt64InSet(ids, set []int64) bool {
	if len(ids) == 0 {
		return true
	}
	if len(set) == 0 {
		return false
	}
	i, j := 0, 0
	for i < len(ids) && j < len(set) {
		switch {
		case ids[i] == set[j]:
			i++
			j++
		case ids[i] > set[j]:
			j++
		default:
			return false
		}
	}
	return i == len(ids)
}

// countMayhemSlotChanges 统计本帧各槽位相对当前轮已记录有效槽位（>= mayhemMinAugmentID）的变化数：
//   - replacedValid：原槽已有有效 ID 且本帧换成了不同的有效 ID（>= mayhemMinAugmentID）的槽数；
//   - clearedValid：原槽已有有效 ID 且本帧变为无效/未就绪（< mayhemMinAugmentID）的槽数。
func countMayhemSlotChanges(prevSlots, curSlots []int64) (replacedValid int, clearedValid int) {
	if len(prevSlots) == 0 || len(prevSlots) != len(curSlots) {
		return 0, 0
	}
	for i, prevID := range prevSlots {
		if prevID < mayhemMinAugmentID {
			continue
		}
		curID := curSlots[i]
		if curID >= mayhemMinAugmentID {
			if curID != prevID {
				replacedValid++
			}
		} else {
			clearedValid++
		}
	}
	return replacedValid, clearedValid
}

// mayhemMaxRoundForLevel 按海斗等级（3/7/11/15 级各给一轮）返回显示轮次理论上限；等级未知（<=0）时返回 0 表示不限制。
func mayhemMaxRoundForLevel(level int) int {
	if level <= 0 {
		return 0
	}
	switch {
	case level < 7:
		return 1
	case level < 11:
		return 2
	case level < 15:
		return 3
	default:
		return 4
	}
}

// clampMayhemRoundByLevel 在英雄等级已知时对有效轮次施加理论上限，绝不抬高迟选轮次。
func clampMayhemRoundByLevel(round, level int) int {
	if round <= 0 {
		return round
	}
	maxRound := mayhemMaxRoundForLevel(level)
	if maxRound > 0 && round > maxRound {
		return maxRound
	}
	return round
}

// resolveInGameEffectiveRoundLocked 按 D10 消失后集合比对与可见期兜底规则决定本帧有效轮次（不采用引擎 evRound 漂移值）：
//  1. 本局首个卡组（或换局/换英雄重置后）：取引擎 evRound 并限制在 [1..4]，无值取 1，再受英雄等级上限约束；
//  2. R331 T13：未全部就绪的过渡帧不得推进显示轮次，避免旧缓存残留+新卡或分批识别连续 +1 虚增轮次；
//  3. 卡数发生变化（3 <-> 4）：不受是否先收到消失事件或旧轮 deckIDs 是否为空影响，立刻判新一轮（cur.round + 1）；
//  4. 卡组一直可见（!softHidden）：若同一事件中有 >=2 个原有效槽同时换成了不同的有效 ID（>=1000），
//     一次重随只会换一张卡，按「消失后又出现新卡组」判为新一轮（cur.round + 1）；否则保持当前轮次不变；
//  5. 卡组消失后再出现（softHidden）：若已识别 ID（ready 且 >=1000）里只要有一个不在当前轮 deckIDs 中，
//     立刻判为新一轮（cur.round + 1）；若全部在 deckIDs 中（含空集/全 unknown），暂定为当前轮以命中缓存；
//  6. 所有返回轮次均受英雄等级理论上限约束（等级未知时不限制），追踪器保存限制后的值防止后续继续偏大。
func (h *mayhemOverlayHub) resolveInGameEffectiveRoundLocked(
	gameIDHash string,
	championID int,
	cardCount int,
	evRound int,
	curSlotIDs []int64,
	curSortedIDs []int64,
	allSlotsReady bool,
	hasLoading bool,
	playerLevel int,
) int {
	cur := &h.inGameCurrentRound
	if !cur.valid || cur.round <= 0 || cur.gameIDHash != gameIDHash || cur.championID != championID {
		return clampMayhemRoundByLevel(clampMayhemInitialRound(evRound), playerLevel)
	}
	// R331 T13：未全部就绪且引擎轮次未增加时，仍在加载中或当前轮尚未攒齐完整槽位都不得推进。
	if !allSlotsReady && evRound <= cur.round && (hasLoading || !cur.deckComplete) {
		return clampMayhemRoundByLevel(cur.round, playerLevel)
	}
	// 卡数变化优先于 !softHidden 与 len(deckIDs)==0，确保活跃期直接 3<->4 切换或全 unknown 后换卡数立刻推进新一轮。
	if cur.cardCount > 0 && cardCount > 0 && cur.cardCount != cardCount {
		return clampMayhemRoundByLevel(cur.round+1, playerLevel)
	}
	// R331 T13：上一轮有槽始终未识别时，引擎未报新轮则空槽补出的新 ID 不算换轮证据；
	// 引擎已报新轮时，可见态换掉一张原有效卡即推进，消失重现的交由下方集合比对判定。
	if !cur.deckComplete && len(cur.deckIDs) > 0 {
		replacedValid, _ := countMayhemSlotChanges(cur.slotIDs, curSlotIDs)
		if evRound > cur.round && !cur.softHidden && replacedValid >= 1 {
			return clampMayhemRoundByLevel(cur.round+1, playerLevel)
		}
		if evRound <= cur.round && replacedValid < 2 {
			return clampMayhemRoundByLevel(cur.round, playerLevel)
		}
	}
	if !cur.softHidden {
		// 可见态兜底：一次重随只会换一张卡；若同一事件里 >=2 个原有效槽同时换成了不同的有效 ID（>=1000），
		// 不按 Reroll 处理，直接落入下方「消失后集合比对」分支判定是否为新一轮（同组卡打乱顺序仍留在当前轮）。
		replacedValid, _ := countMayhemSlotChanges(cur.slotIDs, curSlotIDs)
		if replacedValid < 2 {
			return clampMayhemRoundByLevel(cur.round, playerLevel)
		}
	}
	if len(cur.deckIDs) == 0 {
		return clampMayhemRoundByLevel(cur.round, playerLevel)
	}
	if !allSortedInt64InSet(curSortedIDs, cur.deckIDs) {
		return clampMayhemRoundByLevel(cur.round+1, playerLevel)
	}
	return clampMayhemRoundByLevel(cur.round, playerLevel)
}

// upsertInGameCurrentRoundLocked 按 D10 规则维护当前轮次追踪器状态：
//   - 本局首个卡组或已判定为新一轮（effectiveRound != cur.round）：写入新轮次记录并进入可见态；
//   - 卡组消失后再出现且暂定为当前轮（softHidden == true）：仅当全部槽到齐且排序集合与 deckIDs 完全相等，
//     或引擎发出单槽 MayhemTriggerReroll（已识别 ID 全在 deckIDs 内且原有效槽变化数 <= 1），才结束暂定态；
//     其余分批/unknown/多槽清旧帧保留 softHidden 与原 deckIDs；
//   - 卡组一直可见（softHidden == false）：
//   - MayhemTriggerReroll 若同时改动/清零了 >=2 个原有效槽（如引擎 multiSlotSurge 放行无消失空窗的新一轮全槽清旧），
//     不覆写旧轮槽位而是置 softHidden=true 保留原 deckIDs，待新卡到达时走消失后集合比对推进新一轮；单槽重随正常更新槽位；
//   - 非 reroll 帧只要新槽位为有效 ID（>=1000）且与记录不同即同步更新 slotIDs 与 deckIDs（覆盖空槽补齐与误识别纠正），
//     id 为 0（瞬态 unknown/loading）时不清零已有值。
func (h *mayhemOverlayHub) upsertInGameCurrentRoundLocked(
	gameIDHash string,
	championID int,
	cardCount int,
	effectiveRound int,
	trigger string,
	curSlotIDs []int64,
	curSortedIDs []int64,
	allSlotsReady bool,
) {
	if len(h.subscribers) == 0 || effectiveRound <= 0 || cardCount <= 0 {
		return
	}
	cur := &h.inGameCurrentRound
	sameMatch := cur.valid && cur.gameIDHash == gameIDHash && cur.championID == championID

	if !sameMatch || cur.round != effectiveRound {
		slotCopy := append([]int64(nil), curSlotIDs...)
		h.inGameCurrentRound = mayhemInGameRoundTracker{
			valid:        true,
			softHidden:   false,
			deckComplete: allSlotsReady,
			gameIDHash:   gameIDHash,
			championID:   championID,
			cardCount:    cardCount,
			round:        effectiveRound,
			slotIDs:      slotCopy,
			deckIDs:      canonicalizeMayhemAugmentIDs(slotCopy),
		}
		return
	}

	if cur.softHidden {
		if len(cur.deckIDs) == 0 {
			cur.softHidden = false
			cur.deckComplete = allSlotsReady
			cur.cardCount = cardCount
			cur.slotIDs = append([]int64(nil), curSlotIDs...)
			cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
			return
		}
		if allSlotsReady && len(curSortedIDs) == cardCount {
			cur.softHidden = false
			cur.deckComplete = true
			cur.cardCount = cardCount
			cur.slotIDs = append([]int64(nil), curSlotIDs...)
			cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
			return
		}
		if trigger == MayhemTriggerReroll {
			// 仅放行单槽真重随；若 >=2 个原有效槽同时变化/清零，保持 softHidden 与原 deckIDs 等待新卡到达比对。
			replacedValid, clearedValid := countMayhemSlotChanges(cur.slotIDs, curSlotIDs)
			if replacedValid+clearedValid <= 1 {
				cur.softHidden = false
				cur.slotIDs = append([]int64(nil), curSlotIDs...)
				cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
			}
			return
		}
		return
	}

	if trigger == MayhemTriggerReroll {
		// 一次重随只会换一张卡：若同帧 Reroll 将 >=2 个原有效槽清零/替换（典型为引擎 multiSlotSurge 推送全槽清旧），
		// 不得抹除旧轮 deckIDs，转为 softHidden=true 交由后续新卡帧触发新一轮判定。
		replacedValid, clearedValid := countMayhemSlotChanges(cur.slotIDs, curSlotIDs)
		if replacedValid+clearedValid >= 2 {
			cur.softHidden = true
			return
		}
		cur.slotIDs = append([]int64(nil), curSlotIDs...)
		cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
		return
	}
	if len(cur.slotIDs) != len(curSlotIDs) {
		return
	}
	updated := false
	for i, id := range curSlotIDs {
		// 有效 ID 变化（含空槽补齐与可见期误识别纠正）同步写入追踪器；id 为 0 时保留原值避免瞬态 unknown 清零。
		if id >= mayhemMinAugmentID && cur.slotIDs[i] != id {
			cur.slotIDs[i] = id
			updated = true
		}
	}
	if updated {
		cur.deckIDs = canonicalizeMayhemAugmentIDs(cur.slotIDs)
	}
	if allSlotsReady {
		cur.deckComplete = true
	}
}

func buildMayhemInGameRecommendCacheKey(
	gameIDHash string,
	championID int,
	patch string,
	round int,
	cardCount int,
	dataVersion uint64,
	settings MayhemOverlayInGameSettings,
	stylesEpoch uint64,
	allSlotsReady bool,
	sortedIDs []int64,
) (mayhemInGameRecommendCacheKey, bool) {
	if len(sortedIDs) > 4 {
		return mayhemInGameRecommendCacheKey{}, false
	}
	key := mayhemInGameRecommendCacheKey{
		gameIDHash:     gameIDHash,
		championID:     championID,
		patch:          strings.TrimSpace(patch),
		round:          round,
		cardCount:      cardCount,
		dataVersion:    dataVersion,
		recommendBadge: settings.RecommendBadge,
		styleFitHint:   settings.StyleFitHint,
		stylesEpoch:    stylesEpoch,
		allSlotsReady:  allSlotsReady,
		idCount:        len(sortedIDs),
	}
	for i, id := range sortedIDs {
		key.sortedIDs[i] = id
	}
	return key, true
}

func (h *mayhemOverlayHub) lookupInGameRecommendCacheLocked(key mayhemInGameRecommendCacheKey) (mayhemInGameRecommendationResult, bool) {
	if len(h.inGameMemoCache) == 0 {
		return mayhemInGameRecommendationResult{}, false
	}
	res, ok := h.inGameMemoCache[key]
	if !ok {
		return mayhemInGameRecommendationResult{}, false
	}
	return cloneMayhemInGameRecommendationResult(res), true
}

func (h *mayhemOverlayHub) storeInGameRecommendCacheLocked(key mayhemInGameRecommendCacheKey, res mayhemInGameRecommendationResult) {
	if h.inGameMemoCache == nil {
		h.inGameMemoCache = make(map[mayhemInGameRecommendCacheKey]mayhemInGameRecommendationResult, 8)
	}
	if _, exists := h.inGameMemoCache[key]; !exists {
		if len(h.inGameMemoCache) >= mayhemInGameRecommendCacheLimit && len(h.inGameMemoOrder) > 0 {
			oldest := h.inGameMemoOrder[0]
			copy(h.inGameMemoOrder, h.inGameMemoOrder[1:])
			h.inGameMemoOrder = h.inGameMemoOrder[:len(h.inGameMemoOrder)-1]
			delete(h.inGameMemoCache, oldest)
		}
		h.inGameMemoOrder = append(h.inGameMemoOrder, key)
	}
	h.inGameMemoCache[key] = cloneMayhemInGameRecommendationResult(res)
}

func (h *mayhemOverlayHub) clearInGameRecommendCacheLocked() {
	h.inGameMemoCache = nil
	h.inGameMemoOrder = nil
}

func encodeMayhemStylesEpoch(baseEpoch uint64, hero *mayhemInGameHeroData) uint64 {
	var source uint64
	switch {
	case hero != nil && hero.Styles != nil:
		source = 2
	case hero != nil:
		source = 1
	default:
		source = 0
	}
	var namesBit uint64
	if hero != nil && !hero.namesPending {
		namesBit = 1
	}
	return (baseEpoch << 3) | (namesBit << 2) | source
}

// resolveInGameHeroData 返回当前对局的冻结英雄快照、流派版本 epoch 与本局冻结 Patch。
func (h *mayhemOverlayHub) resolveInGameHeroData(championID int, frame mayhemInGameFrame) (*mayhemInGameHeroData, uint64, string) {
	if championID <= 0 {
		return nil, 0, ""
	}
	h.mu.Lock()
	if !h.isCurrentInGameFrameLocked(frame) || !h.app.mayhemAssistEnabled("augmentCards") {
		h.mu.Unlock()
		return nil, 0, ""
	}
	frozenPatch := h.inGameFrozenPatch
	hero := h.inGameHeroCache[championID]
	if hero != nil {
		if frozenPatch == "" && hero.Patch != "" {
			frozenPatch = hero.Patch
			h.inGameFrozenPatch = frozenPatch
		}
		epoch := encodeMayhemStylesEpoch(h.inGameStylesEpoch, hero)
		h.mu.Unlock()
		return hero, epoch, frozenPatch
	}
	partial := h.inGameHeroStats
	loader := h.loadInGameHeroFn
	if loader == nil && partial != nil && partial.ChampionID == championID {
		if frozenPatch == "" && partial.Patch != "" {
			frozenPatch = partial.Patch
			h.inGameFrozenPatch = frozenPatch
		}
		if !partial.isComplete() {
			// 无订阅者时写入的半成品统计在订阅恢复后可能尚未启动预热，此处持锁幂等补触发。
			h.triggerInGameHeroWarmLocked(championID, frame.dataVersion)
		}
		epoch := encodeMayhemStylesEpoch(h.inGameStylesEpoch, partial)
		h.mu.Unlock()
		return partial, epoch, frozenPatch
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
		hero = tryLoadMayhemInGameHeroFromMemory(provider, championID)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.isCurrentInGameFrameLocked(frame) || !h.app.mayhemAssistEnabled("augmentCards") {
		return nil, 0, ""
	}
	var base *mayhemInGameHeroData
	if h.inGameHeroStats != nil && h.inGameHeroStats.ChampionID == championID {
		base = h.inGameHeroStats
	}
	merged, changed := mergeFrozenMayhemInGameHeroData(base, hero)
	if merged != nil {
		if h.inGameFrozenPatch == "" && merged.Patch != "" {
			h.inGameFrozenPatch = merged.Patch
		}
		if merged.isComplete() {
			h.storeInGameHeroCacheLocked(merged)
			if h.inGameHeroStats != nil && h.inGameHeroStats.ChampionID == championID {
				h.inGameHeroStats = nil
			}
			if changed {
				h.inGameStylesEpoch++
			}
		} else {
			if changed {
				h.inGameHeroStats = merged
				h.inGameStylesEpoch++
			}
			if loader == nil {
				h.triggerInGameHeroWarmLocked(championID, frame.dataVersion)
			}
		}
	} else if loader == nil {
		h.triggerInGameHeroWarmLocked(championID, frame.dataVersion)
	}
	frozenPatch = h.inGameFrozenPatch
	if frozenPatch == "" && merged != nil && merged.Patch != "" {
		frozenPatch = merged.Patch
	}
	epoch := encodeMayhemStylesEpoch(h.inGameStylesEpoch, merged)
	return merged, epoch, frozenPatch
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
			if h.inGameFrozenPatch == "" && hero.Patch != "" {
				h.inGameFrozenPatch = hero.Patch
			}
			h.inGameStylesEpoch++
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
				// 复用选人浮层的 LCU 装备目录候选，为六位模式专用装备提供精确本机图标路径。
				if err == nil && loaded != nil && len(loaded.Styles) > 0 && h.app != nil {
					if lcuPaths := h.app.mayhemLCUItemIconPaths(ctx); len(lcuPaths) > 0 {
						enriched := *loaded
						enriched.Styles = enrichMayhemStylesWithLCUIcons(loaded.Styles, lcuPaths)
						loaded = &enriched
					}
				}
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
				if h.inGameFrozenPatch == "" && loaded.Patch != "" {
					h.inGameFrozenPatch = loaded.Patch
				}
				h.inGameStylesEpoch++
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

			// 仅保留同版本统计（含已补齐的名称），单局中途绝不清空已冻结统计快照。
			if loaded != nil {
				statsChanged := h.inGameHeroStats != loaded
				stats = loaded
				h.inGameHeroStats = loaded
				if h.inGameFrozenPatch == "" && loaded.Patch != "" {
					h.inGameFrozenPatch = loaded.Patch
				}
				if statsChanged {
					h.inGameStylesEpoch++
				}
			} else if stats == nil {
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
	h.inGameFrozenPatch = ""
	h.inGameStylesEpoch++
	h.clearInGameRecommendCacheLocked()
	return h.cancelInGameWarmLocked()
}

// clearInGameRuntimeStateLocked 清空局内可见态、预热去重状态、英雄查表缓存、当前轮次追踪器、推荐记忆化缓存与最新识别事件快照，并摘除在途预热协程。
func (h *mayhemOverlayHub) clearInGameRuntimeStateLocked() (context.CancelFunc, chan struct{}) {
	h.cache.inGameVisible = false
	h.cache.lastInGameFrame = nil
	h.inGamePrewarmKey = ""
	h.inGamePrewarmSent = false
	h.inGamePrewarmFrame = nil
	h.inGameSessionEpoch++
	h.lastInGameUpdate = nil
	h.inGameGameIDHash = ""
	h.inGameFrameVersion++
	h.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
	h.inGameCurrentRound = mayhemInGameRoundTracker{}
	clearMayhemInGameGuardTracker(h)
	return h.invalidateInGameDataLocked()
}

const (
	// mayhemInGameSlotLoadingTimeout 限制 Hub 层单槽持续透传 loading 的最长时长，超时必须落地。
	mayhemInGameSlotLoadingTimeout = 1500 * time.Millisecond
	// mayhemInGameDispatchDiagInterval 控制 mayhem_overlay_slots_dispatched 同签名节流上报间隔。
	mayhemInGameDispatchDiagInterval = 2 * time.Second
)

type mayhemInGameGuardSlotTracker struct {
	roundKey     string
	loadingSince []time.Time
	lastDiagSig  string
	lastDiagAt   time.Time
}

var (
	mayhemInGameGuardTrackersMu sync.Mutex
	mayhemInGameGuardTrackers   = map[*mayhemOverlayHub]*mayhemInGameGuardSlotTracker{}
)

func clearMayhemInGameGuardTracker(h *mayhemOverlayHub) {
	if h == nil {
		return
	}
	mayhemInGameGuardTrackersMu.Lock()
	delete(mayhemInGameGuardTrackers, h)
	mayhemInGameGuardTrackersMu.Unlock()
}

// guardInGameUpdateSlots 为 R328 D17 Hub 层槽位保护防线与 T04 loading 超时兜底：
// 1. 将双胞胎低 ID（如 54 物法皆修）统一映射为有统计的海斗主 ID（1054）；
// 2. 处于同一轮且同卡数时，拒绝用遮挡（TooltipBlocked）、unknown、极低置信（<0.70）或多槽同时清零覆盖已知槽位；
// 3. 任意槽位持续 loading 超过 mayhemInGameSlotLoadingTimeout（1.5s）时强制落地（优先恢复同轮合法旧卡，否则落地 unknown）；
// 4. 节流记录 mayhem_overlay_slots_dispatched 诊断事件，写明每槽最终送到叠加层的 status（ready/loading/unknown）与 reason。
func (h *mayhemOverlayHub) guardInGameUpdateSlots(update MayhemInGameStateUpdate) MayhemInGameStateUpdate {
	if h == nil || !update.State.Visible || len(update.State.Slots) == 0 {
		return update
	}
	cardCount := update.State.CardCount
	if cardCount <= 0 {
		cardCount = len(update.State.Slots)
	}
	championID := update.ChampionID
	if championID <= 0 && h.app != nil {
		championID = h.app.mayhemOverlayFallbackChampionID(h)
	}

	h.mu.Lock()
	cur := h.inGameCurrentRound
	effectiveGameIDHash := strings.TrimSpace(update.GameIDHash)
	if effectiveGameIDHash == "" {
		effectiveGameIDHash = h.inGameGameIDHash
	}
	prevSlots := append([]int64(nil), cur.slotIDs...)
	nowFn := h.inGameWarmNow
	h.mu.Unlock()
	now := time.Now()
	if nowFn != nil {
		now = nowFn()
	}

	// 先克隆槽位并执行双胞胎低 ID 归一化（如 54 -> 1054），确保后续统计与推荐查询不丢数据。
	guardedSlots := append([]MayhemRecognizerSlotState(nil), update.State.Slots...)
	slotReasons := make([]string, len(guardedSlots))
	modified := false
	for i := range guardedSlots {
		s := &guardedSlots[i]
		if s.AugmentID > 0 && s.AugmentID < mayhemMinAugmentID {
			if canonID := CanonicalizeMayhemAugmentID(s.AugmentID); canonID >= mayhemMinAugmentID && canonID != s.AugmentID {
				s.AugmentID = canonID
				slotReasons[i] = "twin_canonicalized"
				modified = true
			}
		}
		if slotReasons[i] == "" {
			switch s.Status {
			case MayhemSlotStatusReady:
				slotReasons[i] = "passthrough_ready"
			case MayhemSlotStatusLoading:
				slotReasons[i] = "passthrough_loading"
			default:
				if s.TooltipBlocked {
					slotReasons[i] = "passthrough_tooltip_blocked"
				} else {
					slotReasons[i] = "passthrough_unknown"
				}
			}
		}
	}

	sameActiveRound := cur.valid &&
		cur.round > 0 &&
		cur.gameIDHash == effectiveGameIDHash &&
		cur.championID == championID &&
		!cur.softHidden &&
		update.State.Trigger != MayhemTriggerAppear &&
		len(prevSlots) == cardCount &&
		(cur.cardCount <= 0 || cur.cardCount == cardCount)

	usedIDs := make(map[int64]bool, cardCount)
	if sameActiveRound {
		// 先检查本次事件是否已明确为可见期新一轮（D11）：>=2 个原有效槽换成不同有效 ID 时直接放行不回填旧轮槽位。
		curSlotIDs := make([]int64, cardCount)
		loadingKnownCount := 0
		unknownKnownCount := 0
		for i, s := range guardedSlots {
			idx := s.Slot
			if idx < 0 || idx >= cardCount {
				idx = i
			}
			if idx < 0 || idx >= cardCount {
				continue
			}
			prevID := prevSlots[idx]
			lowConf := s.Confidence > 0 && s.Confidence < mayhemInGameGuardMinConfidence
			if s.Status == MayhemSlotStatusReady && s.AugmentID >= mayhemMinAugmentID && !s.TooltipBlocked && !lowConf {
				curSlotIDs[idx] = s.AugmentID
				usedIDs[s.AugmentID] = true
			} else if prevID >= mayhemMinAugmentID {
				if s.Status == MayhemSlotStatusLoading {
					loadingKnownCount++
				} else {
					unknownKnownCount++
				}
			}
		}
		replacedValid, _ := countMayhemSlotChanges(prevSlots, curSlotIDs)
		if replacedValid < 2 {
			allowSingleRerollLoading := update.State.Trigger == MayhemTriggerReroll && loadingKnownCount == 1 && unknownKnownCount == 0
			for i, s := range guardedSlots {
				idx := s.Slot
				if idx < 0 || idx >= cardCount {
					idx = i
				}
				if idx < 0 || idx >= cardCount {
					continue
				}
				prevID := prevSlots[idx]
				if prevID < mayhemMinAugmentID {
					continue
				}
				reject := false
				switch {
				case s.TooltipBlocked && (s.Status != MayhemSlotStatusReady || s.AugmentID < mayhemMinAugmentID):
					reject = true
				case s.Status == MayhemSlotStatusUnknown:
					reject = true
				case s.Status == MayhemSlotStatusReady && s.AugmentID < mayhemMinAugmentID:
					reject = true
				case s.Status == MayhemSlotStatusReady && s.AugmentID != prevID && s.Confidence > 0 && s.Confidence < mayhemInGameGuardMinConfidence:
					reject = true
				case s.Status == MayhemSlotStatusLoading && !allowSingleRerollLoading:
					reject = true
				}
				if !reject {
					continue
				}
				if usedIDs[prevID] {
					// 若 prevID 已被本帧另一槽合法占用，则不强制回填以免造出同组重复 ID。
					continue
				}
				guardedSlots[i] = MayhemRecognizerSlotState{
					Slot:           idx,
					Status:         MayhemSlotStatusReady,
					AugmentID:      prevID,
					Method:         s.Method,
					Confidence:     s.Confidence,
					TooltipBlocked: false,
				}
				slotReasons[i] = "guard_restore_prev"
				usedIDs[prevID] = true
				modified = true
			}
		}
	}

	// Hub 层 loading 超时强制落地：防止任意槽位持续处于 loading 导致叠加层无限显示「识别中」。
	roundKey := fmt.Sprintf("%s|%d|%d|%d", effectiveGameIDHash, championID, update.State.Round, cardCount)
	var diagSlots []map[string]any
	shouldEmitDiag := false

	mayhemInGameGuardTrackersMu.Lock()
	tr := mayhemInGameGuardTrackers[h]
	if tr == nil {
		tr = &mayhemInGameGuardSlotTracker{}
		mayhemInGameGuardTrackers[h] = tr
	}
	if tr.roundKey != roundKey || len(tr.loadingSince) != cardCount {
		tr.roundKey = roundKey
		tr.loadingSince = make([]time.Time, cardCount)
	}
	for i := range guardedSlots {
		s := &guardedSlots[i]
		idx := s.Slot
		if idx < 0 || idx >= cardCount {
			idx = i
		}
		if idx < 0 || idx >= cardCount {
			continue
		}
		if s.Status == MayhemSlotStatusLoading {
			if tr.loadingSince[idx].IsZero() {
				tr.loadingSince[idx] = now
			} else if !now.Before(tr.loadingSince[idx]) && now.Sub(tr.loadingSince[idx]) >= mayhemInGameSlotLoadingTimeout {
				// 单槽 loading 超时：优先恢复同轮合法旧卡，否则明确落地 unknown。
				if sameActiveRound && idx < len(prevSlots) && prevSlots[idx] >= mayhemMinAugmentID && !usedIDs[prevSlots[idx]] {
					s.Status = MayhemSlotStatusReady
					s.AugmentID = prevSlots[idx]
					s.TooltipBlocked = false
					usedIDs[prevSlots[idx]] = true
					slotReasons[i] = "hub_loading_timeout_restore"
				} else {
					s.Status = MayhemSlotStatusUnknown
					s.AugmentID = 0
					s.Method = MayhemMethodUnknown
					s.Confidence = 0
					slotReasons[i] = "hub_loading_timeout_unknown"
				}
				tr.loadingSince[idx] = time.Time{}
				modified = true
			}
		} else {
			tr.loadingSince[idx] = time.Time{}
		}
	}

	if h.app != nil {
		var sigBuilder strings.Builder
		sigBuilder.WriteString(roundKey)
		diagSlots = make([]map[string]any, 0, len(guardedSlots))
		for i, s := range guardedSlots {
			sigBuilder.WriteByte('|')
			sigBuilder.WriteString(strconv.Itoa(s.Slot))
			sigBuilder.WriteByte(':')
			sigBuilder.WriteString(s.Status)
			sigBuilder.WriteByte(':')
			sigBuilder.WriteString(strconv.FormatInt(s.AugmentID, 10))
			sigBuilder.WriteByte(':')
			sigBuilder.WriteString(slotReasons[i])
			diagSlots = append(diagSlots, map[string]any{
				"slot":       s.Slot,
				"status":     s.Status,
				"augment_id": s.AugmentID,
				"reason":     slotReasons[i],
			})
		}
		sig := sigBuilder.String()
		if sig != tr.lastDiagSig || tr.lastDiagAt.IsZero() || now.Sub(tr.lastDiagAt) >= mayhemInGameDispatchDiagInterval {
			tr.lastDiagSig = sig
			tr.lastDiagAt = now
			shouldEmitDiag = true
		}
	}
	mayhemInGameGuardTrackersMu.Unlock()

	if shouldEmitDiag && h.app != nil {
		h.app.recordDiagnostic(map[string]any{
			"event":       "mayhem_overlay_slots_dispatched",
			"champion_id": championID,
			"round":       update.State.Round,
			"trigger":     update.State.Trigger,
			"card_count":  cardCount,
			"slots":       diagSlots,
		})
	}

	if !modified {
		return update
	}
	update.State.Slots = guardedSlots
	return update
}

// handleMayhemRecognizerInGameStateWithSlotGuard 在主后端生产回调链路中串接 Hub 层槽位保护防线（D17），
// 拒绝遮挡/低置信 unknown 覆盖已知槽后再转交 HandleMayhemRecognizerInGameState 渲染下发。
func (a *app) handleMayhemRecognizerInGameStateWithSlotGuard(update MayhemInGameStateUpdate) {
	if a == nil {
		return
	}
	if hub := a.existingMayhemOverlayHub(); hub != nil {
		update = hub.guardInGameUpdateSlots(update)
	}
	a.HandleMayhemRecognizerInGameState(update)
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
	SetMayhemInGameStateHandler(a.handleMayhemRecognizerInGameStateWithSlotGuard)
}
