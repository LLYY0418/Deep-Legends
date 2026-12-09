package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// R325 W3 T14：局内海克斯卡片叠加内部开关、ARAMKit 分轮次查表富化与推荐/流派契合计算。
// 约束：
// - 第一版默认关闭（DEEP_LEGENDS_MAYHEM_INGAME_OVERLAY 未开启时 overlayEmit=false、不注册回调、零请求、零窗口）；
// - 局内优先纯内存查表（<1ms），不阻塞识别子进程 stdout 读取；
// - 零文件写入、零新增依赖、日志不含凭据或玩家昵称。

const (
	// mayhemInGameOverlayInternalEnv 为默认关闭的内部总接通开关（沿用仓库 DEEP_LEGENDS_* 环境变量做法，不新增 UI 文案）。
	// 仅显式设为 1 / true / yes / on 时启用局内卡片叠加窗输出；未设置或其他值一律保持第一版隐藏（overlayEmit=false）。
	mayhemInGameOverlayInternalEnv = "DEEP_LEGENDS_MAYHEM_INGAME_OVERLAY"

	// mayhemInGameCardMinSample 与方案 §3/§7 一致：单轮样本少于 500 局视为样本不足，不展示胜率也不参与推荐角标竞选。
	mayhemInGameCardMinSample = 500

	// mayhemInGameHeroCacheLimit 限制内存中缓存的局内英雄查表条目数，避免长驻内存增长。
	mayhemInGameHeroCacheLimit = 8

	// mayhemInGameMaxStyleCoreItems 局内卡片底行流派契合最多展示 2 件核心装图标（对齐设计稿）。
	mayhemInGameMaxStyleCoreItems = 2
)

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
type mayhemInGameHeroData struct {
	ChampionID      int
	Patch           string
	ChampionWinRate float64
	Stages          map[int]map[int64]mayhemInGameAugmentStat
	All             map[int64]mayhemInGameAugmentStat
	AugmentNames    map[int64]string
	Styles          []MayhemStyle
}

// mayhemInGameOverlayInternalEnabled 返回局内卡片叠加窗内部开关是否开启。
// 第一版严格默认关闭（返回 false），仅在环境变量显式开启时接通 T11→T13→SSE→T12 局内叠加链路。
func mayhemInGameOverlayInternalEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(mayhemInGameOverlayInternalEnv)))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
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
		AugmentNames:    make(map[int64]string, len(augments)),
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
	for idStr, res := range augments {
		id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if name := trimAugmentTrailingPunct(res.Name); name != "" {
			hero.AugmentNames[id] = name
		}
	}
	if len(styles) > 0 {
		limit := min(len(styles), 2)
		hero.Styles = make([]MayhemStyle, 0, limit)
		for i := 0; i < limit; i++ {
			hero.Styles = append(hero.Styles, cloneMayhemStyle(styles[i], styles[i].Kind))
		}
	}
	return hero
}

// tryLoadMayhemInGameHeroFromMemory 仅从 aramkitClient 已有内存缓存零阻塞组装局内查表，绝不发起网络或磁盘 IO。
// 返回的 stylesComplete 表示流派信息是否已完整（若已有流派、单海克斯内存已就绪或该英雄无合格组合则为 true）。
func tryLoadMayhemInGameHeroFromMemory(p *championProvider, championID int, fallbackStyles []MayhemStyle) (*mayhemInGameHeroData, bool, bool) {
	if p == nil || championID <= 0 {
		return nil, false, false
	}
	p.mu.Lock()
	c := p.aramkit
	p.mu.Unlock()
	if c == nil {
		return nil, false, false
	}

	c.mu.Lock()
	v, verErr := selectARAMKitVersion(c.versions.Payload)
	if verErr != nil {
		c.mu.Unlock()
		return nil, false, false
	}
	detailPath := fmt.Sprintf("%s/stats/all/champion-details/%d.json", v.DataPath, championID)
	augPath := v.ResourcePath + "/zh-CN/resources/augments.json"
	singleKey := fmt.Sprintf("%s/%d", v.DataPath, championID)
	detailBytes := c.memory[detailPath]
	augBytes := c.memory[augPath]
	var singleBuilds map[int]aramkitSingleAugmentBuild
	if c.singleAugments != nil {
		singleBuilds = c.singleAugments[singleKey]
	}
	c.mu.Unlock()

	if len(detailBytes) == 0 {
		return nil, false, false
	}
	var rawDetail aramkitRawDetail
	if json.Unmarshal(detailBytes, &rawDetail) != nil || rawDetail.Champion.ID != championID || !validARAMKitRates(rawDetail.Champion.Stats) {
		return nil, false, false
	}
	var augments map[string]aramkitResource
	if len(augBytes) > 0 {
		_ = json.Unmarshal(augBytes, &augments)
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}

	styles := fallbackStyles
	stylesComplete := len(styles) > 0 || !hasEligibleMayhemCombo(rawDetail.AugmentCombinations)
	if len(styles) == 0 && len(singleBuilds) > 0 {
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
		styles = assembled.Styles
		stylesComplete = true
	}
	return buildMayhemInGameHeroData(championID, patch, rawDetail, augments, styles), true, stylesComplete
}

// loadMayhemInGameHeroDataFromProvider 复用已有 ARAMKit 缓存通道加载单英雄分轮次海克斯与流派数据。
func loadMayhemInGameHeroDataFromProvider(ctx context.Context, p *championProvider, championID int) (*mayhemInGameHeroData, error) {
	if p == nil || championID <= 0 {
		return nil, fmt.Errorf("invalid hero provider or championId=%d", championID)
	}
	c := p.aramkitClient()
	v, err := c.current(ctx)
	if err != nil {
		return nil, err
	}
	rawDetail, err := p.loadARAMKitRawDetail(ctx, v, championID)
	if err != nil {
		return nil, err
	}
	augments, _ := p.loadARAMKitAugmentResources(ctx, v)
	var styles []MayhemStyle
	if styleRes, styleErr := p.loadMayhemStyles(ctx, championID); styleErr == nil {
		styles = styleRes.Styles
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}
	return buildMayhemInGameHeroData(championID, patch, rawDetail, augments, styles), nil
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
	if hero != nil && len(hero.Styles) > 0 {
		styles = hero.Styles
	}
	bundledNames := bundledMayhemAugmentNames()

	bestIdx := -1
	bestWinRate := -1.0
	bestGames := -1

	for i := range out {
		card := &out[i]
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
			continue
		}

		// 1. 名称补齐：优先 ARAMKit 词典，其次内置静态词典。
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

			if settings.RecommendBadge {
				if bestIdx < 0 || stat.WinRate > bestWinRate+1e-9 || (stat.WinRate >= bestWinRate-1e-9 && stat.Games > bestGames) {
					bestIdx = i
					bestWinRate = stat.WinRate
					bestGames = stat.Games
				}
			}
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

	if settings.RecommendBadge && bestIdx >= 0 {
		out[bestIdx].Recommended = true
	}
	return out
}

// resolveInGameHeroData 在 overlayEmit=true 下按英雄读取内存查表；未命中时优先零 IO 读取内存缓存，
// 若外部注入了同步加载器则同步调用，否则仅在真实 provider 存在且有活跃订阅者时异步单飞预热并补推。
func (h *mayhemOverlayHub) resolveInGameHeroData(championID int) (*mayhemInGameHeroData, []MayhemStyle) {
	if h == nil || championID <= 0 {
		return nil, nil
	}
	h.mu.Lock()
	if !h.inGameOverlayEmit {
		h.mu.Unlock()
		return nil, nil
	}
	var fallbackStyles []MayhemStyle
	if h.cache.hasStyles && h.cache.stylesChampID == championID && len(h.cache.styles) > 0 {
		fallbackStyles = append([]MayhemStyle(nil), h.cache.styles...)
	}
	if h.inGameHeroCache != nil {
		if cached := h.inGameHeroCache[championID]; cached != nil {
			h.mu.Unlock()
			return cached, fallbackStyles
		}
	}
	loader := h.loadInGameHeroFn
	hasSubs := len(h.subscribers) > 0
	appRef := h.app
	h.mu.Unlock()

	if loader != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		loaded, err := loader(ctx, championID)
		cancel()
		if err == nil && loaded != nil {
			h.storeInGameHeroCache(championID, loaded)
			return loaded, fallbackStyles
		}
		return nil, fallbackStyles
	}

	if appRef == nil || appRef.champions == nil {
		return nil, fallbackStyles
	}
	if memHero, ok, stylesComplete := tryLoadMayhemInGameHeroFromMemory(appRef.champions, championID, fallbackStyles); ok {
		if stylesComplete {
			h.storeInGameHeroCache(championID, memHero)
		} else if hasSubs {
			h.triggerInGameHeroWarm(championID)
		}
		return memHero, fallbackStyles
	}
	if hasSubs {
		h.triggerInGameHeroWarm(championID)
	}
	return nil, fallbackStyles
}

func (h *mayhemOverlayHub) storeInGameHeroCache(championID int, hero *mayhemInGameHeroData) {
	if h == nil || championID <= 0 || hero == nil {
		return
	}
	h.mu.Lock()
	if !h.inGameOverlayEmit {
		h.mu.Unlock()
		return
	}
	if h.inGameHeroCache == nil {
		h.inGameHeroCache = make(map[int]*mayhemInGameHeroData, 2)
	}
	if len(h.inGameHeroCache) >= mayhemInGameHeroCacheLimit {
		if _, exists := h.inGameHeroCache[championID]; !exists {
			h.inGameHeroCache = make(map[int]*mayhemInGameHeroData, 2)
		}
	}
	h.inGameHeroCache[championID] = hero
	h.mu.Unlock()
}

// triggerInGameHeroWarm 单飞异步预热单个英雄的 ARAMKit 分轮次与流派数据，完成后若当前仍处可见态则自动补推最新一帧。
func (h *mayhemOverlayHub) triggerInGameHeroWarm(championID int) {
	if h == nil || championID <= 0 {
		return
	}
	h.mu.Lock()
	if !h.inGameOverlayEmit || len(h.subscribers) == 0 || h.app == nil || h.app.champions == nil {
		h.mu.Unlock()
		return
	}
	if h.inGameHeroCache != nil && h.inGameHeroCache[championID] != nil {
		h.mu.Unlock()
		return
	}
	if h.inGameWarmCancel != nil && h.inGameWarmChamp == championID {
		h.mu.Unlock()
		return
	}
	if h.inGameWarmCancel != nil {
		h.inGameWarmCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	h.inGameWarmCancel = cancel
	h.inGameWarmDone = done
	h.inGameWarmChamp = championID
	provider := h.app.champions
	h.mu.Unlock()

	go func() {
		defer recoverPanic("mayhem_ingame_overlay.warm_hero")
		defer func() {
			cancel()
			h.mu.Lock()
			if h.inGameWarmDone == done {
				h.inGameWarmCancel = nil
				h.inGameWarmDone = nil
				h.inGameWarmChamp = 0
			}
			h.mu.Unlock()
			close(done)
		}()

		loaded, err := loadMayhemInGameHeroDataFromProvider(ctx, provider, championID)
		if err != nil || loaded == nil || ctx.Err() != nil {
			return
		}
		h.mu.Lock()
		if !h.inGameOverlayEmit || len(h.subscribers) == 0 || ctx.Err() != nil {
			h.mu.Unlock()
			return
		}
		if h.inGameHeroCache == nil {
			h.inGameHeroCache = make(map[int]*mayhemInGameHeroData, 2)
		}
		h.inGameHeroCache[championID] = loaded
		var pendingUpdate *MayhemInGameStateUpdate
		if h.cache.inGameVisible && h.lastInGameUpdate != nil {
			cp := *h.lastInGameUpdate
			cp.State.Slots = append([]MayhemRecognizerSlotState(nil), h.lastInGameUpdate.State.Slots...)
			pendingUpdate = &cp
		}
		appRef := h.app
		h.mu.Unlock()

		if pendingUpdate != nil && appRef != nil {
			appRef.HandleMayhemRecognizerInGameState(*pendingUpdate)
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

// clearInGameRuntimeStateLocked 清空局内可见态、英雄查表缓存与最新识别事件快照，并摘除在途预热协程。
func (h *mayhemOverlayHub) clearInGameRuntimeStateLocked() (context.CancelFunc, chan struct{}) {
	h.cache.inGameVisible = false
	h.cache.lastInGameFrame = nil
	h.lastInGameUpdate = nil
	h.inGameHeroCache = nil
	return h.cancelInGameWarmLocked()
}

// configureMayhemInGameOverlay 统一按内部开关接通或断开 T11 监管器、T13 回调注册与 SSE in-game 输出。
// 内部开关关闭（默认）时严格保持 overlayEmit=false、不注册全局回调、零请求、零窗口。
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
