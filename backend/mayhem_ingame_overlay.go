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
	Styles          []MayhemStyle // nil 表示尚未加载，非 nil 空切片表示已确认没有流派。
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
	if len(augBytes) > 0 {
		_ = json.Unmarshal(augBytes, &augments)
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
	return buildMayhemInGameHeroData(championID, patch, rawDetail, augments, styles)
}

// loadMayhemInGameHeroDataFromProvider 先交付统计快照，再加载流派；后一步失败时保留统计并返回错误。
func loadMayhemInGameHeroDataFromProvider(ctx context.Context, p *championProvider, championID int, onStats func(*mayhemInGameHeroData)) (*mayhemInGameHeroData, error) {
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
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}
	hero := buildMayhemInGameHeroData(championID, patch, rawDetail, nil, nil)
	if !hasEligibleMayhemCombo(rawDetail.AugmentCombinations) {
		hero.Styles = []MayhemStyle{}
		return hero, nil
	}
	if onStats != nil {
		onStats(hero)
	}
	augments, err := p.loadARAMKitAugmentResources(ctx, v)
	if err != nil {
		// 统计已交付，重试时重新加载名称和流派。
		return nil, fmt.Errorf("load ARAMKit augment resources: %w", err)
	}
	withNames := *hero
	withNames.AugmentNames = buildMayhemInGameAugmentNames(augments)
	return loadMayhemInGameHeroStyles(ctx, p, &withNames)
}

func loadMayhemInGameHeroStyles(ctx context.Context, p *championProvider, hero *mayhemInGameHeroData) (*mayhemInGameHeroData, error) {
	if err := ctx.Err(); err != nil {
		return hero, err
	}
	result, err := p.loadMayhemStyles(ctx, hero.ChampionID)
	if err != nil {
		return hero, err
	}
	if result.Patch != hero.Patch {
		return nil, fmt.Errorf("ARAMKit patch changed during in-game hero warmup")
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

// resolveInGameHeroData 优先使用当前对局的完整快照或预热已交付的统计。
func (h *mayhemOverlayHub) resolveInGameHeroData(championID int, frame mayhemInGameFrame) (*mayhemInGameHeroData, []MayhemStyle) {
	if championID <= 0 {
		return nil, nil
	}
	h.mu.Lock()
	if !h.isCurrentInGameFrameLocked(frame) {
		h.mu.Unlock()
		return nil, nil
	}
	var fallbackStyles []MayhemStyle
	if h.cache.hasStyles && h.cache.stylesChampID == championID && len(h.cache.styles) > 0 {
		fallbackStyles = append([]MayhemStyle(nil), h.cache.styles...)
	}
	hero := h.inGameHeroCache[championID]
	partial := h.inGameHeroStats
	loader := h.loadInGameHeroFn
	provider := h.app.champions
	h.mu.Unlock()

	if hero != nil {
		return hero, fallbackStyles
	}
	if partial != nil && partial.ChampionID == championID {
		return partial, fallbackStyles
	}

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
	if !h.isCurrentInGameFrameLocked(frame) {
		return nil, nil
	}
	if hero != nil && hero.Styles != nil {
		h.storeInGameHeroCacheLocked(hero)
	} else if loader == nil {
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

// triggerInGameHeroWarmLocked 单飞预热，独立限制每次请求的耗时并逐步延长重试间隔。
func (h *mayhemOverlayHub) triggerInGameHeroWarmLocked(championID int, dataVersion uint64) {
	if len(h.subscribers) == 0 || h.app.champions == nil {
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
				h.inGameHeroStats = nil
			}
			h.mu.Unlock()
			close(done)
		}()

		var stats *mayhemInGameHeroData
		publishStats := func(hero *mayhemInGameHeroData) {
			stats = hero
			h.mu.Lock()
			if !isCurrentLocked() || h.inGameHeroCache[championID] != nil {
				h.mu.Unlock()
				return
			}
			h.inGameHeroStats = hero
			frame := h.nextInGameFrameLocked()
			h.mu.Unlock()
			h.renderInGameFrame(frame)
		}

		for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, 30*time.Second) {
			attemptCtx, endAttempt := context.WithTimeout(ctx, 5*time.Second)
			var loaded *mayhemInGameHeroData
			var err error
			if stats == nil {
				loaded, err = loadMayhemInGameHeroDataFromProvider(attemptCtx, provider, championID, publishStats)
			} else {
				loaded, err = loadMayhemInGameHeroStyles(attemptCtx, provider, stats)
			}
			if err == nil {
				err = attemptCtx.Err()
			}
			endAttempt()

			h.mu.Lock()
			if !isCurrentLocked() {
				h.mu.Unlock()
				return
			}
			if err == nil && loaded != nil && loaded.Styles != nil {
				h.storeInGameHeroCacheLocked(loaded)
				frame := h.nextInGameFrameLocked()
				h.mu.Unlock()
				h.renderInGameFrame(frame)
				return
			}
			h.mu.Unlock()

			// 仅保留同版本统计。版本推进后，下一次重新读取统计。
			stage := "stats"
			if loaded != nil {
				stage = "styles"
				if loaded.Styles == nil {
					stats = loaded
				}
			} else {
				stats = nil
			}
			reason := "load-failed"
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "timeout"
			}
			h.app.recordDiagnostic(map[string]any{
				"event":       "mayhem_ingame_hero_warm_retry",
				"champion_id": championID,
				"stage":       stage,
				"reason":      reason,
				"delay_ms":    delay.Milliseconds(),
			})
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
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
	return h.cancelInGameWarmLocked()
}

// clearInGameRuntimeStateLocked 清空局内可见态、英雄查表缓存与最新识别事件快照，并摘除在途预热协程。
func (h *mayhemOverlayHub) clearInGameRuntimeStateLocked() (context.CancelFunc, chan struct{}) {
	h.cache.inGameVisible = false
	h.cache.lastInGameFrame = nil
	h.lastInGameUpdate = nil
	h.inGameFrameVersion++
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
