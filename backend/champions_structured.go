package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

type opggMetric struct {
	IDs        []int        `json:"ids"`
	Order      []string     `json:"order"`
	Play       int          `json:"play"`
	Win        int          `json:"win"`
	TotalPlace int          `json:"total_place"`
	FirstPlace int          `json:"first_place"`
	PickRate   float64      `json:"pick_rate"`
	WinRate    float64      `json:"win_rate"`
	Builds     []opggMetric `json:"builds"`
}

type opggSkillMetric struct {
	IDs        []string         `json:"ids"`
	Play       int              `json:"play"`
	Win        int              `json:"win"`
	TotalPlace int              `json:"total_place"`
	FirstPlace int              `json:"first_place"`
	PickRate   float64          `json:"pick_rate"`
	Builds     []opggSkillBuild `json:"builds"`
}

type opggSkillBuild struct {
	Order    []string `json:"order"`
	Play     int      `json:"play"`
	Win      int      `json:"win"`
	PickRate float64  `json:"pick_rate"`
}

type opggAugmentMetric struct {
	ID         int     `json:"id"`
	Play       int     `json:"play"`
	Win        int     `json:"win"`
	TotalPlace int     `json:"total_place"`
	FirstPlace int     `json:"first_place"`
	PickRate   float64 `json:"pick_rate"`
	WinRate    float64 `json:"win_rate"`
}

type opggRunePage struct {
	ID              int             `json:"id"`
	PrimaryPageID   int             `json:"primary_page_id"`
	SecondaryPageID int             `json:"secondary_page_id"`
	Play            int             `json:"play"`
	Win             int             `json:"win"`
	PickRate        float64         `json:"pick_rate"`
	Builds          []opggRuneBuild `json:"builds"`
}

type opggRuneBuild struct {
	PrimaryPageID    int   `json:"primary_page_id"`
	PrimaryRuneIDs   []int `json:"primary_rune_ids"`
	SecondaryPageID  int   `json:"secondary_page_id"`
	SecondaryRuneIDs []int `json:"secondary_rune_ids"`
	StatModIDs       []int `json:"stat_mod_ids"`
}

type opggCounter struct {
	ChampionID int `json:"champion_id"`
	Play       int `json:"play"`
	Win        int `json:"win"`
}

var (
	// RSC serializes the percentage number as a JSON number in current pages
	// (`[54.05,"%"]`), but older payloads quoted it. Accept both forms.
	opggDepthPercentPattern = regexp.MustCompile(`"?([0-9]+(?:\.[0-9]+)?)"?\s*(?:,\s*"%"|%)`)
	opggDepthGamesPattern   = regexp.MustCompile(`"?([0-9][0-9,]*)"?\s*(?:场|,\s*"场")`)
)

type opggDepthParseError struct {
	depths []int // Stages supplied by the page whose rows could not be parsed.
}

func (*opggDepthParseError) Error() string { return "OP.GG item-depth response changed" }

func isOPGGDepthParseError(err error) bool {
	var parseErr *opggDepthParseError
	return errors.As(err, &parseErr)
}

type opggArenaAugmentGroup struct {
	Rarity   int                 `json:"rarity"`
	Augments []opggAugmentMetric `json:"augments"`
}

type opggSynergy struct {
	ChampionID int     `json:"champion_id"`
	Play       int     `json:"play"`
	Win        int     `json:"win"`
	TotalPlace int     `json:"total_place"`
	FirstPlace int     `json:"first_place"`
	PickRate   float64 `json:"pick_rate"`
}

type opggStructuredDetail struct {
	Data struct {
		Summary struct {
			ID           int             `json:"id"`
			AverageStats opggRankedStats `json:"average_stats"`
			Positions    []struct {
				Name     string          `json:"name"`
				Stats    opggRankedStats `json:"stats"`
				Counters []opggCounter   `json:"counters"`
			} `json:"positions"`
		} `json:"summary"`
		SummonerSpells []opggMetric            `json:"summoner_spells"`
		SkillMasteries []opggSkillMetric       `json:"skill_masteries"`
		StarterItems   []opggMetric            `json:"starter_items"`
		Boots          []opggMetric            `json:"boots"`
		CoreItems      []opggMetric            `json:"core_items"`
		PrismItems     []opggMetric            `json:"prism_items"`
		RunePages      []opggRunePage          `json:"rune_pages"`
		Counters       []opggCounter           `json:"counters"`
		AugmentGroup   []opggArenaAugmentGroup `json:"augment_group"`
		Synergies      []opggSynergy           `json:"synergies"`
	} `json:"data"`
	Meta struct {
		Version  string `json:"version"`
		CachedAt string `json:"cached_at"`
	} `json:"meta"`
}

type opggPositionMode int

const (
	opggPositionRequired opggPositionMode = iota
	opggPositionLiteralNone
	opggPositionOmitted
)

type opggModeSpec struct {
	APIMode            string
	Region             string
	PositionMode       opggPositionMode
	UsesTier           bool
	HasRunes           bool
	HasAugments        bool
	HasCounters        bool
	HasBanRate         bool
	HasTopPlayers      bool
	SupportsItemDepths bool
}

var opggModeSpecs = map[string]opggModeSpec{
	"ranked":       {APIMode: "ranked", Region: "KR", PositionMode: opggPositionRequired, UsesTier: true, HasRunes: true, HasCounters: true, HasBanRate: true, HasTopPlayers: true, SupportsItemDepths: true},
	"aram":         {APIMode: "aram", Region: "KR", PositionMode: opggPositionLiteralNone, HasRunes: true},
	"hextech-aram": {APIMode: "aram_mayhem", Region: "CN", PositionMode: opggPositionOmitted, HasRunes: false, HasAugments: true},
	"arena":        {APIMode: "arena", Region: "global", PositionMode: opggPositionOmitted, HasAugments: true, HasBanRate: true},
	"urf":          {APIMode: "urf", Region: "KR", PositionMode: opggPositionLiteralNone, HasRunes: true},
	"nexus-blitz":  {APIMode: "nexus_blitz", Region: "KR", PositionMode: opggPositionLiteralNone, HasRunes: true, HasCounters: true},
}

func normalizeInternalChampionMode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "aram-mayhem" {
		return "hextech-aram"
	}
	return value
}

func (spec opggModeSpec) requestPosition(position string) string {
	switch spec.PositionMode {
	case opggPositionLiteralNone:
		return "none"
	case opggPositionOmitted:
		return ""
	default:
		normalized, err := normalizeOPGGPosition(position)
		if err != nil {
			return ""
		}
		return strings.ToUpper(normalized)
	}
}

func opggDetailRequest(mode string, championID int, position, tier string) (opggModeSpec, string, url.Values, error) {
	mode = normalizeInternalChampionMode(mode)
	spec, ok := opggModeSpecs[mode]
	if !ok || championID <= 0 {
		return opggModeSpec{}, "", nil, errors.New("unsupported OP.GG champion mode")
	}
	if mode == "hextech-aram" {
		return opggModeSpec{}, "", nil, errors.New("hextech ARAM uses the independent ARAMKit and OP.GG RSC path")
	}
	requestPosition := spec.requestPosition(position)
	if spec.PositionMode == opggPositionRequired && requestPosition == "" {
		return opggModeSpec{}, "", nil, errors.New("OP.GG position is required")
	}
	requestPath := "/api/" + spec.Region + "/champions/" + spec.APIMode + "/" + strconv.Itoa(championID)
	if spec.PositionMode != opggPositionOmitted {
		requestPath += "/" + requestPosition
	}
	var query url.Values
	if spec.UsesTier {
		if strings.TrimSpace(tier) == "" {
			tier = championCounterFallbackTier
		}
		query = url.Values{"tier": {tier}}
	}
	return spec, requestPath, query, nil
}

type opggVersionCacheEntry struct {
	version string
	at      time.Time
}

type topPlayersCacheEntry struct {
	rows      []championTopPlayer
	expiresAt time.Time
}

type topPlayersFlight struct {
	done     chan struct{}
	rows     []championTopPlayer
	canceled bool
}

func cloneChampionTopPlayers(rows []championTopPlayer) []championTopPlayer {
	if len(rows) == 0 {
		return nil
	}
	return append([]championTopPlayer(nil), rows...)
}

func (p *championProvider) cachedOPGGVersion(mode string) string {
	version, _ := p.cachedOPGGVersionWithKnown(mode)
	return version
}

func (p *championProvider) cachedOPGGVersionWithKnown(mode string) (string, bool) {
	if p == nil {
		return "default", false
	}
	spec, ok := opggModeSpecs[normalizeInternalChampionMode(mode)]
	if ok {
		key := spec.Region + "|" + spec.APIMode
		p.mu.Lock()
		// 仅作为 top_players 缓存键的版本维度标签：保留最近已知版本直至新版本刷入，
		// 避免 20 分钟版本检查窗到期后在 top_players 30 分钟 TTL 内发生伪 miss。
		if spec.APIMode == "arena" && p.arenaVersion != "" {
			v := p.arenaVersion
			p.mu.Unlock()
			return v, true
		}
		if entry, exists := p.opggVersions[key]; exists && entry.version != "" {
			p.mu.Unlock()
			return entry.version, true
		}
		p.mu.Unlock()
	}
	if patch := strings.TrimSpace(p.currentPatch()); patch != "" {
		return patch, false
	}
	return "default", false
}

var errOPGGVersionDeferred = errors.New("OP.GG champion version cold-start wait expired")

func parseOPGGLatestVersion(data []byte) (string, error) {
	var payload struct {
		Data []string `json:"data"`
	}
	if json.Unmarshal(data, &payload) != nil || len(payload.Data) == 0 {
		return "", errors.New("OP.GG champion version response changed")
	}
	version := strings.TrimSpace(payload.Data[0])
	if !validQQ101PatchName(version) {
		return "", errors.New("OP.GG champion version is invalid")
	}
	return version, nil
}

func (p *championProvider) opggVersionColdWaitBudget() time.Duration {
	if p != nil && p.opggVersionColdWait > 0 {
		return p.opggVersionColdWait
	}
	return opggVersionLiveColdWait
}

func (p *championProvider) storeOPGGVersion(versionKey, version string, at time.Time) {
	if p == nil || versionKey == "" || version == "" {
		return
	}
	if at.IsZero() {
		at = p.now()
	}
	p.mu.Lock()
	if p.opggVersions == nil {
		p.opggVersions = make(map[string]opggVersionCacheEntry)
	}
	// 不允许旧的 stale 回写覆盖已经刷新成功的更新时间戳。
	if existing, ok := p.opggVersions[versionKey]; !ok || !at.Before(existing.at) {
		p.opggVersions[versionKey] = opggVersionCacheEntry{version: version, at: at}
	}
	p.mu.Unlock()
}

// refreshOPGGLatestVersionAsync 在后台单飞刷新 OP.GG /versions，
// 成功后同时更新底层缓存与内存版本表；失败时保留已有旧版本且不写入负缓存。
func (p *championProvider) refreshOPGGLatestVersionAsync(ctx context.Context, spec opggModeSpec, versionKey, requestPath string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.opggVersionRefreshing == nil {
		p.opggVersionRefreshing = make(map[string]bool)
	}
	if p.opggVersionRefreshing[versionKey] {
		p.mu.Unlock()
		return
	}
	p.opggVersionRefreshing[versionKey] = true
	p.mu.Unlock()
	baseCtx := context.WithoutCancel(ctx)
	go func() {
		defer recoverPanic("champions_structured.refreshOPGGLatestVersionAsync")
		defer func() {
			p.mu.Lock()
			delete(p.opggVersionRefreshing, versionKey)
			p.mu.Unlock()
		}()
		bgCtx, cancel := context.WithTimeout(baseCtx, opggVersionBGTimeout)
		defer cancel()
		started := time.Now()
		ttl, staleFor, persistDisk := championCachePolicy(opggChampionHost, requestPath, "application/json")
		key := championCacheKey(opggChampionHost, requestPath, "", "application/json")
		loader := func(loadCtx context.Context) ([]byte, error) {
			return p.fetchDirect(loadCtx, opggChampionHost, requestPath, nil, championJSONMax, "application/json")
		}
		var (
			data []byte
			err  error
		)
		if p.cache != nil && ttl > 0 {
			data, _, err = p.cache.refreshNow(bgCtx, key, ttl, staleFor, persistDisk, loader)
		} else {
			data, err = loader(bgCtx)
		}
		cacheState := championCacheStateMiss
		if err != nil {
			cacheState = championCacheStateError
		}
		p.reportChampionUpstream(opggChampionHost, "application/json", data, err, cacheState, started)
		if err != nil {
			return
		}
		version, parseErr := parseOPGGLatestVersion(data)
		if parseErr != nil {
			return
		}
		p.storeOPGGVersion(versionKey, version, p.now())
	}()
}

func (p *championProvider) loadOPGGLatestVersion(ctx context.Context, spec opggModeSpec) (string, error) {
	versionKey := spec.Region + "|" + spec.APIMode
	requestPath := "/api/" + spec.Region + "/champions/" + spec.APIMode + "/versions"
	if spec.APIMode == "arena" {
		p.mu.Lock()
		version, at := p.arenaVersion, p.arenaVersionAt
		p.mu.Unlock()
		if version != "" && time.Since(at) < 20*time.Minute {
			return version, nil
		}
		data, _, err := p.fetchArenaWithMetadata(ctx, opggChampionHost, requestPath, nil, "")
		if err != nil {
			return "", err
		}
		version, err = parseOPGGLatestVersion(data)
		if err != nil {
			return "", err
		}
		p.mu.Lock()
		p.arenaVersion, p.arenaVersionAt = version, time.Now()
		p.mu.Unlock()
		return version, nil
	}

	now := p.now()
	p.mu.Lock()
	entry, ok := p.opggVersions[versionKey]
	p.mu.Unlock()
	if ok && entry.version != "" {
		age := now.Sub(entry.at)
		if age < opggVersionCacheTTL {
			return entry.version, nil
		}
		if age < opggVersionStaleTTL {
			// 命中内存 SWR 窗口：立即返回已知版本并在后台单飞刷新，不阻塞对局首屏。
			p.refreshOPGGLatestVersionAsync(ctx, spec, versionKey, requestPath)
			return entry.version, nil
		}
	}

	onRefresh := func(refreshedData []byte, _ time.Time) {
		if version, parseErr := parseOPGGLatestVersion(refreshedData); parseErr == nil {
			p.storeOPGGVersion(versionKey, version, p.now())
		}
	}
	cacheKey := championCacheKey(opggChampionHost, requestPath, "", "application/json")
	isLive := ctx.Value(liveRecommendationLoadKey{}) != nil
	hasLocalCache := false
	if p.cache != nil {
		_, _, _, hasLocalCache = p.cache.lookupReadyOrStale(cacheKey)
	}
	if isLive && !hasLocalCache {
		// 彻底冷启动且处于对局快显路径：给 /versions 设短软等待预算；超时后后台继续拉完缓存，
		// 当前请求立即退回默认最新版本接口，避免 /versions 长尾卡死首屏。
		type versionLoadResult struct {
			version string
			err     error
		}
		ready := make(chan versionLoadResult, 1)
		baseCtx := context.WithoutCancel(ctx)
		go func() {
			defer recoverPanic("champions_structured.loadOPGGLatestVersion.cold")
			defer close(ready)
			bgCtx, cancel := context.WithTimeout(baseCtx, opggVersionBGTimeout)
			defer cancel()
			data, fetchedAt, _, loadErr := p.fetchWithMetadataCacheKeySWR(bgCtx, opggChampionHost, requestPath, nil, championJSONMax, "application/json", cacheKey, opggVersionBGTimeout, onRefresh)
			if loadErr != nil {
				ready <- versionLoadResult{err: loadErr}
				return
			}
			version, parseErr := parseOPGGLatestVersion(data)
			if parseErr != nil {
				ready <- versionLoadResult{err: parseErr}
				return
			}
			storedAt := p.now()
			if !fetchedAt.IsZero() {
				storedAt = fetchedAt
			}
			p.storeOPGGVersion(versionKey, version, storedAt)
			ready <- versionLoadResult{version: version}
		}()
		timer := time.NewTimer(p.opggVersionColdWaitBudget())
		defer timer.Stop()
		select {
		case res, ok := <-ready:
			if !ok {
				return "", errors.New("OP.GG version load panicked")
			}
			return res.version, res.err
		case <-timer.C:
			select {
			case res, ok := <-ready:
				if !ok {
					return "", errors.New("OP.GG version load panicked")
				}
				return res.version, res.err
			default:
				return "", errOPGGVersionDeferred
			}
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	data, fetchedAt, _, err := p.fetchWithMetadataCacheKeySWR(ctx, opggChampionHost, requestPath, nil, championJSONMax, "application/json", cacheKey, opggVersionBGTimeout, onRefresh)
	if err != nil {
		return "", err
	}
	version, err := parseOPGGLatestVersion(data)
	if err != nil {
		return "", err
	}
	storedAt := p.now()
	if !fetchedAt.IsZero() {
		storedAt = fetchedAt
	}
	p.storeOPGGVersion(versionKey, version, storedAt)
	return version, nil
}

// warmRecommendationStartupData 低并发顺序预热 OP.GG /versions 与 Data Dragon 必要数据，
// 避开启动峰值；按峡谷首屏优先级先预热 ranked/versions、catalog 与静态描述，最后再预热 aram/versions，
// 任意子项失败均静默降级且不写负缓存，返回是否至少有一项成功以便全失败时允许重试。
func (p *championProvider) warmRecommendationStartupData(ctx context.Context) bool {
	if p == nil {
		return false
	}
	warmCtx, cancel := context.WithTimeout(withDDragonBackgroundWarm(ctx), 15*time.Second)
	defer cancel()
	succeeded := 0
	if warmCtx.Err() == nil {
		if _, err := p.loadOPGGLatestVersion(warmCtx, opggModeSpecs["ranked"]); err == nil {
			succeeded++
		}
	}
	if warmCtx.Err() == nil {
		if _, err := p.loadCatalog(warmCtx); err == nil {
			succeeded++
		}
	}
	if warmCtx.Err() == nil {
		if _, err := p.loadStaticDescriptions(warmCtx); err == nil {
			succeeded++
		}
	}
	if warmCtx.Err() == nil {
		if _, err := p.loadOPGGLatestVersion(warmCtx, opggModeSpecs["aram"]); err == nil {
			succeeded++
		}
	}
	return succeeded > 0
}

func (p *championProvider) startupWarmRetryCooldown() time.Duration {
	if p != nil && p.startupWarmCooldown > 0 {
		return p.startupWarmCooldown
	}
	return recommendationStartupWarmRetryCooldown
}

func (p *championProvider) recommendationStartupWarmed() bool {
	if p == nil {
		return true
	}
	p.startupWarmMu.Lock()
	defer p.startupWarmMu.Unlock()
	return p.startupWarmDone
}

func (p *championProvider) recommendationStartupRetryAfter(now time.Time) time.Duration {
	if p == nil {
		return 0
	}
	cooldown := p.startupWarmRetryCooldown()
	p.startupWarmMu.Lock()
	defer p.startupWarmMu.Unlock()
	if p.startupWarmDone || p.startupWarmInFlight || p.startupWarmFailedAt.IsZero() {
		return 0
	}
	remaining := cooldown - now.Sub(p.startupWarmFailedAt)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

// warmRecommendationStartupAsync 在空闲窗口触发低并发后台预热；若全部失败则记录冷却时间并在锁外触发 onFailed
// 唤醒会话定时器重排重试，不会被 sync.Once 永久耗尽，异常 panic 时也通过外层 defer 复位在途标记。
func (p *championProvider) warmRecommendationStartupAsync(now time.Time, onFailed func()) bool {
	if p == nil {
		return false
	}
	cooldown := p.startupWarmRetryCooldown()
	p.startupWarmMu.Lock()
	if p.startupWarmDone || p.startupWarmInFlight {
		p.startupWarmMu.Unlock()
		return false
	}
	if !p.startupWarmFailedAt.IsZero() && now.Sub(p.startupWarmFailedAt) < cooldown {
		p.startupWarmMu.Unlock()
		return false
	}
	p.startupWarmInFlight = true
	p.startupWarmMu.Unlock()
	go func() {
		ok := false
		defer func() {
			finishedAt := p.now()
			p.startupWarmMu.Lock()
			p.startupWarmInFlight = false
			if ok {
				p.startupWarmDone = true
				p.startupWarmFailedAt = time.Time{}
			} else {
				p.startupWarmFailedAt = finishedAt
			}
			p.startupWarmMu.Unlock()
			if !ok && onFailed != nil {
				onFailed()
			}
		}()
		defer recoverPanic("champions_structured.warmStartupAsync")
		ok = p.warmRecommendationStartupData(context.Background())
	}()
	return true
}

func (p *championProvider) applyOPGGRequestVersion(ctx context.Context, spec opggModeSpec, query url.Values) (url.Values, string, error) {
	version, err := p.loadOPGGLatestVersion(ctx, spec)
	if err != nil {
		if isCancellation(err) {
			return query, "", err
		}
		if p.diag != nil {
			event := "opgg_version_failed"
			if errors.Is(err, errOPGGVersionDeferred) {
				event = "opgg_version_deferred"
			}
			p.diag(map[string]any{"event": event, "region": spec.Region, "mode": spec.APIMode, "errorKind": championProviderErrorKind(err)})
		}
		fallbackVersion := strings.TrimSpace(p.currentPatch())
		if fallbackVersion == "" {
			fallbackVersion = time.Now().UTC().Format("2006010215")
		}
		return query, "fallback-" + fallbackVersion, nil
	}
	if query == nil {
		query = make(url.Values)
	} else {
		cloned := make(url.Values, len(query)+1)
		for key, values := range query {
			cloned[key] = append([]string(nil), values...)
		}
		query = cloned
	}
	query.Set("version", version)
	return query, version, nil
}

func parsePatchVersion(value string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(value), ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 0 || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

func opggPatchIsStale(currentVersion, dataVersion string) bool {
	currentMajor, currentMinor, currentOK := parsePatchVersion(currentVersion)
	dataMajor, dataMinor, dataOK := parsePatchVersion(dataVersion)
	if !currentOK || !dataOK {
		return true
	}
	if dataMajor != currentMajor {
		return dataMajor < currentMajor
	}
	return currentMinor-dataMinor > 2
}

// championCounterFallbackTier 是对抗与整页样本不足时的回退段位：
// OP.GG 默认统计口径，样本量最大。
const championCounterFallbackTier = "emerald_plus"

func (p *championProvider) loadDetail(ctx context.Context, mode, champion, position, tier string) (championDetailResponse, error) {
	isLive := ctx.Value(liveRecommendationLoadKey{}) != nil
	isSupplement := isLive && ctx.Value(liveRecommendationSupplementKey{}) != nil
	if isSupplement {
		// 增量补齐请求：解析规范化 slug 后，若后台慢依赖仍在途，先有界等待其完成再组装最新结果。
		slug := champion
		if _, meta, resolveErr := p.resolveChampionID(ctx, champion); resolveErr == nil && strings.TrimSpace(meta.Slug) != "" {
			slug = meta.Slug
		}
		enrichKey := liveRecommendationEnrichmentKey(mode, slug, position, tier)
		if enrichment := p.getLiveEnrichment(enrichKey); enrichment != nil {
			enrichment.waitDone(ctx, p.liveSupplementWaitBudget())
		}
	}
	response, err := p.loadDetailOnce(ctx, mode, champion, position, tier)
	if mode != "ranked" || tier == championCounterFallbackTier {
		return response, err
	}
	if err != nil {
		// 最强王者等高分段经常整页无样本：退回翡翠以上样本，
		// 并通过 sampleTier 告知前端标注实际口径。
		fallback, fallbackErr := p.loadDetailOnce(ctx, mode, champion, position, championCounterFallbackTier)
		if fallbackErr != nil {
			return response, err
		}
		fallback.Tier = tier
		fallback.SampleTier = championCounterFallbackTier
		return fallback, nil
	}
	// 对局推荐模式下，高分段对抗回退已交由后台异步 counters 任务处理，不在此同步阻塞。
	if !isLive && championCountersNeedFallback(response.Counters) {
		// 高分段即使只返回一两条也属于样本不足；保留已有顺序，再用翡翠以上
		// 的不同英雄补足，而不是把“非空”误判为已经完整。回退只读取 OP.GG
		// 对抗字段，不能再次等待其它出装链和高场次玩家请求。
		fallback, fallbackErr := p.loadOPGGPageCounters(ctx, champion, position, championCounterFallbackTier, response.Patch)
		if fallbackErr != nil {
			fallback, fallbackErr = p.loadStructuredCounters(ctx, mode, champion, position, championCounterFallbackTier)
		}
		if fallbackErr == nil {
			if fillMissingChampionCounters(&response.Counters, fallback) {
				response.CountersTier = championCounterFallbackTier
			}
		}
		if p.diag != nil {
			event := map[string]any{
				"event": "counter_fallback_resolved", "tier": tier, "fallback_tier": championCounterFallbackTier,
				"weak": len(response.Counters.WeakAgainst), "strong": len(response.Counters.StrongAgainst),
			}
			if fallbackErr != nil {
				event["errorKind"] = championProviderErrorKind(fallbackErr)
			}
			p.diag(event)
		}
	}
	return response, nil
}

// loadStructuredCounters reuses the cached OP.GG detail payload but parses only
// matchup rows. Sparse-tier fallback must stay independent from optional item
// and top-player providers, otherwise one slow provider can leave both matchup
// columns stuck on the same single row.
func (p *championProvider) loadStructuredCounters(ctx context.Context, mode, champion, position, tier string) (championCounterSections, error) {
	rows, err := p.loadStructuredCounterRows(ctx, mode, champion, position, tier)
	return championCounterSectionsFromRows(rows), err
}

func (p *championProvider) loadStructuredCounterRows(ctx context.Context, mode, champion, position, tier string) ([]championCounterRow, error) {
	mode = normalizeInternalChampionMode(mode)
	id, _, err := p.resolveChampionID(ctx, champion)
	if err != nil {
		return nil, err
	}
	spec, requestPath, query, err := opggDetailRequest(mode, id, position, tier)
	if err != nil || !spec.HasCounters {
		if err == nil {
			err = errors.New("OP.GG counters are unavailable for this mode")
		}
		return nil, err
	}
	query, dataVersion, err := p.applyOPGGRequestVersion(ctx, spec, query)
	if err != nil {
		return nil, err
	}
	requestPosition := spec.requestPosition(position)
	cacheKey := opggDetailCacheKey(mode, spec.Region, id, requestPosition, tier, dataVersion)
	data, _, err := p.fetchWithMetadataCacheKey(ctx, opggChampionHost, requestPath, query, championJSONMax, "application/json", cacheKey)
	if err != nil {
		return nil, err
	}
	var payload opggStructuredDetail
	if json.Unmarshal(data, &payload) != nil || payload.Data.Summary.ID != id {
		return nil, errors.New("OP.GG champion counters response changed")
	}
	return p.structuredCounterRowsForChampion(payload.Data.Counters, id), nil
}

func (p *championProvider) parseOPGGPageCountersData(ctx context.Context, slug, pagePosition, tier string, data []byte) (championCounterSections, error) {
	document, err := xhtml.Parse(strings.NewReader(string(data)))
	if err != nil {
		return championCounterSections{}, errors.New("OP.GG counter page changed")
	}
	result := parseChampionCounters(document)
	// HTML rows identify opponents by slug and image URL. Hydrate local IDs so
	// downstream recommendation cards can render the same champion portraits as
	// structured data, while retaining the page's explicit direction groups.
	p.mu.Lock()
	metadataByKey := make(map[string]championMetadata, len(p.championMeta))
	for _, meta := range p.championMeta {
		metadataByKey[strings.ToLower(strings.TrimSpace(meta.Key))] = meta
		metadataByKey[strings.ToLower(strings.TrimSpace(meta.Slug))] = meta
	}
	p.mu.Unlock()
	for _, group := range []*[]championCounterRow{&result.WeakAgainst, &result.StrongAgainst} {
		for index := range *group {
			row := &(*group)[index]
			if meta := metadataByKey[strings.ToLower(strings.TrimSpace(row.Key))]; meta.ID > 0 {
				row.ChampionID = meta.ID
				if row.Name == "" {
					row.Name = meta.NameZH
				}
			}
		}
	}
	// A few OP.GG page variants include the subject itself in both direction
	// groups. It is never a meaningful matchup and, left in place, can make the
	// same champion appear as both an advantage and a disadvantage.
	subjectID, _, _ := p.resolveChampionID(ctx, slug)
	for _, group := range []*[]championCounterRow{&result.WeakAgainst, &result.StrongAgainst} {
		filtered := (*group)[:0]
		seen := make(map[string]bool, len(*group))
		for _, row := range *group {
			key := strings.ToLower(strings.TrimSpace(row.Key))
			if subjectID > 0 && row.ChampionID == subjectID || key != "" && key == slug {
				continue
			}
			identity := key
			if identity == "" && row.ChampionID > 0 {
				identity = strconv.Itoa(row.ChampionID)
			}
			if identity != "" && seen[identity] {
				continue
			}
			if identity != "" {
				seen[identity] = true
			}
			filtered = append(filtered, row)
		}
		*group = filtered
	}
	// A partially parsed page is not authoritative. Keep the structured payload
	// available as a fallback instead of replacing a complete side with one row.
	if len(result.WeakAgainst) < 2 || len(result.StrongAgainst) < 2 {
		return championCounterSections{}, errors.New("OP.GG counter page is incomplete")
	}
	if p.diag != nil {
		p.diag(map[string]any{"event": "opgg_page_counters_resolved", "champion": slug, "position": pagePosition, "tier": tier, "weak": len(result.WeakAgainst), "strong": len(result.StrongAgainst)})
	}
	return result, nil
}

// lookupCachedOPGGPageCounters 零阻塞检查克制 HTML 页面是否已命中缓存；命中则同帧解析返回。
func (p *championProvider) lookupCachedOPGGPageCounters(ctx context.Context, champion, position, tier, patch string) (championCounterSections, bool) {
	if p == nil || p.cache == nil {
		return championCounterSections{}, false
	}
	slug := strings.ToLower(strings.TrimSpace(champion))
	pagePosition, err := normalizeOPGGPosition(position)
	if err != nil || !championSlugPattern.MatchString(slug) || pagePosition == "" {
		return championCounterSections{}, false
	}
	requestPath := "/zh-cn/lol/champions/" + slug + "/counters/" + pagePosition
	query := url.Values{"region": {"kr"}, "tier": {tier}, "type": {"ranked"}}
	if strings.TrimSpace(patch) != "" {
		query.Set("patch", patch)
	}
	key := championCacheKey(opggPageHost, requestPath, query.Encode(), "text/html,application/xhtml+xml")
	data, ok := p.cache.lookupReady(key)
	if !ok || len(data) == 0 {
		return championCounterSections{}, false
	}
	parsed, parseErr := p.parseOPGGPageCountersData(ctx, slug, pagePosition, tier, data)
	if parseErr != nil {
		return championCounterSections{}, false
	}
	return parsed, true
}

func (p *championProvider) loadOPGGPageCounters(ctx context.Context, champion, position, tier, patch string) (championCounterSections, error) {
	ctx, cancel := context.WithTimeout(ctx, championCounterPageWait)
	defer cancel()
	slug := strings.ToLower(strings.TrimSpace(champion))
	if !championSlugPattern.MatchString(slug) {
		return championCounterSections{}, errors.New("invalid OP.GG counter champion")
	}
	pagePosition, err := normalizeOPGGPosition(position)
	if err != nil || pagePosition == "" {
		if err == nil {
			err = errors.New("OP.GG counter position is required")
		}
		return championCounterSections{}, err
	}
	requestPath := "/zh-cn/lol/champions/" + slug + "/counters/" + pagePosition
	query := url.Values{"region": {"kr"}, "tier": {tier}, "type": {"ranked"}}
	if strings.TrimSpace(patch) != "" {
		query.Set("patch", patch)
	}
	data, err := p.fetch(ctx, opggPageHost, requestPath, query, championHTMLMax, "text/html,application/xhtml+xml")
	if err != nil {
		return championCounterSections{}, err
	}
	return p.parseOPGGPageCountersData(ctx, slug, pagePosition, tier, data)
}

func expandedOPGGItemDepths(data []byte) string {
	flight := decodeNextFlight(data)
	if flight == "" {
		flight = string(data)
	}
	return expandRSCReferences(flight)
}

func parseExpandedOPGGDepthRows(expanded string) map[int][]championMetricRow {
	result := make(map[int][]championMetricRow, 3)
	for _, depth := range []int{4, 5, 6} {
		segments := rscRowSegments(expanded, "depth_"+strconv.Itoa(depth)+"_item", 5)
		seen := make(map[int]bool, len(segments))
		for _, segment := range segments {
			itemID := 0
			for _, match := range opggRSCMetaKindIDPattern.FindAllStringSubmatch(segment, -1) {
				if strings.EqualFold(match[1], "item") {
					itemID, _ = strconv.Atoi(match[2])
					break
				}
			}
			if itemID == 0 {
				for _, match := range opggRSCMetaIDKindPattern.FindAllStringSubmatch(segment, -1) {
					if strings.EqualFold(match[2], "item") {
						itemID, _ = strconv.Atoi(match[1])
						break
					}
				}
			}
			percentMatch := opggDepthPercentPattern.FindStringSubmatch(segment)
			gamesMatch := opggDepthGamesPattern.FindStringSubmatch(segment)
			if itemID <= 0 || seen[itemID] || len(percentMatch) != 2 || len(gamesMatch) < 2 {
				continue
			}
			winRate, _ := strconv.ParseFloat(percentMatch[1], 64)
			gamesText := gamesMatch[1]
			if gamesText == "" && len(gamesMatch) > 2 {
				gamesText = gamesMatch[2]
			}
			games, _ := strconv.Atoi(strings.ReplaceAll(gamesText, ",", ""))
			// A completed item can legitimately have zero wins in a tiny sample.
			// Keep that OP.GG row as long as its percentage and game count are valid.
			if winRate < 0 || winRate > 100 || games <= 0 {
				continue
			}
			seen[itemID] = true
			result[depth] = append(result[depth], championMetricRow{
				Assets:  []championAsset{{ID: itemID, Kind: "item", Name: strconv.Itoa(itemID), Source: "ddragon"}},
				WinRate: winRate, Games: games,
			})
		}
	}
	return result
}

const (
	// OP.GG 4/5/6 件套页面熔断阈值：
	// 仅在网络响应含 "depth_" 字段但解析出 0 行（说明页面结构发生变化）时计数；
	// 在 10 分钟时间窗内连续累计 3 次即对该 tier|patch 熔断 30 分钟。
	// 不含 "depth_" 的冷门无样本页面完全不计入熔断。
	// 熔断关闭期间，任一次网络成功解析都会清空当前窗口内的连续失败计数；
	// 熔断打开后会直接拦截该 tier|patch 的网络请求，仅在 30 分钟 TTL 到期后自动恢复。
	opggItemDepthBreakerTTL         = 30 * time.Minute
	opggItemDepthBreakerWindow      = 10 * time.Minute
	opggItemDepthBreakerMinConsec   = 3
	opggItemDepthLargePayloadBytes  = 50 << 10
	championCounterPageWait         = 1500 * time.Millisecond
	liveRecommendationItemDepthWait = 200 * time.Millisecond
	liveRecommendationDetailWait    = 1600 * time.Millisecond
	// 后台保活上限与前端两轮 supplement=1 覆盖窗对齐（1.6s 软超时 + 4s + 0.6s + 4s ≈ 10.2s），
	// 保持保活 <= 10.2s 且可覆盖诊断 9.15s 长尾，避免前端收敛后后台继续空等。
	liveRecommendationDetailBGTimeout      = 10 * time.Second
	liveRecommendationPositionWait         = 1500 * time.Millisecond
	opggVersionCacheTTL                    = 4 * time.Hour
	opggVersionStaleTTL                    = 72 * time.Hour
	opggVersionLiveColdWait                = 450 * time.Millisecond
	opggVersionBGTimeout                   = 10 * time.Second
	topPlayersCacheTTL                     = 30 * time.Minute
	topPlayersUnknownVersionTTL            = 2 * time.Minute
	liveEnrichmentTTL                      = 5 * time.Minute
	liveEnrichmentFailTTL                  = 15 * time.Second
	liveEnrichmentBGTimeout                = 8 * time.Second
	liveSupplementWait                     = 4 * time.Second
	recommendationStartupWarmRetryCooldown = 60 * time.Second
)

type liveRecommendationLoadKey struct{}

// liveRecommendationSupplementKey 标记前端发起的慢依赖增量补齐请求。
type liveRecommendationSupplementKey struct{}

type qq101PositionsResult struct {
	positions []championPositionOption
	patch     string
	err       error
}

type qq101BuildResult struct {
	depths   map[int][]championMetricRow
	fallback qq101FallbackBuild
	patch    string
	err      error
}

type opggDetailResult struct {
	payload   opggStructuredDetail
	fetchedAt time.Time
	err       error
}

type depthsWaitState struct {
	done   chan struct{}
	result opggItemDepthResult
}

// liveRecommendationEnrichment 协调对局推荐慢依赖（OP.GG 慢详情、counters HTML、item_depths、慢 QQ101）的后台补齐状态，
// 让首次符文推荐在预算内快速返回；成功结果缓存 liveEnrichmentTTL，失败状态仅在 liveEnrichmentFailTTL（15s）
// 只读窗口内供并发或多轮 supplement 收敛使用，普通请求可随时重试，窗口到期后自动清除恢复。
type liveRecommendationEnrichment struct {
	mu                    sync.Mutex
	done                  chan struct{}
	activeTasks           int
	pending               bool
	expiresAt             time.Time
	detailStarted         bool
	detailOK              bool
	detailPayload         opggStructuredDetail
	detailFetched         time.Time
	detailFailed          bool
	detailFailedErr       error
	detailFailedAt        time.Time
	countersStarted       bool
	countersOK            bool
	counters              championCounterSections
	countersTier          string
	countersFailed        bool
	countersFailedAt      time.Time
	depthsStarted         bool
	depthsOK              bool
	depthsWait            *depthsWaitState
	depths                opggItemDepthResult
	depthsFailed          bool
	depthsFailedErr       error
	depthsFailedAt        time.Time
	qq101Started          bool
	qq101OK               bool
	qq101Depths           map[int][]championMetricRow
	qq101Fallback         qq101FallbackBuild
	qq101Spells           []championMetricRow
	qq101Runes            []championRunePage
	qq101Patch            string
	qq101Failed           bool
	qq101FailedErr        error
	qq101FailedAt         time.Time
	qq101PositionsStarted bool
	qq101PositionsOK      bool
	qq101Positions        []championPositionOption
	qq101PositionsPatch   string
}

func liveRecommendationEnrichmentKey(mode, champion, position, tier string) string {
	normPos := strings.ToLower(strings.TrimSpace(position))
	if normalized, err := normalizeOPGGPosition(normPos); err == nil && normalized != "" {
		normPos = normalized
	}
	return strings.Join([]string{
		normalizeInternalChampionMode(mode),
		strings.ToLower(strings.TrimSpace(champion)),
		normPos,
		strings.TrimSpace(tier),
	}, "|")
}

func (p *championProvider) liveSoftWaitBudget() time.Duration {
	if p != nil && p.liveSoftWait > 0 {
		return p.liveSoftWait
	}
	return liveRecommendationItemDepthWait
}

func (p *championProvider) liveDetailSoftWaitBudget() time.Duration {
	if p != nil && p.liveDetailSoftWait > 0 {
		return p.liveDetailSoftWait
	}
	return liveRecommendationDetailWait
}

func (p *championProvider) liveDetailBGTimeoutBudget() time.Duration {
	if p != nil && p.liveDetailBGTimeout > 0 {
		return p.liveDetailBGTimeout
	}
	return liveRecommendationDetailBGTimeout
}

func (p *championProvider) livePositionSoftWaitBudget() time.Duration {
	if p != nil && p.livePositionSoftWait > 0 {
		return p.livePositionSoftWait
	}
	return liveRecommendationPositionWait
}

func (p *championProvider) liveSupplementWaitBudget() time.Duration {
	if p != nil && p.liveSupplementWait > 0 {
		return p.liveSupplementWait
	}
	return liveSupplementWait
}

func (p *championProvider) getLiveEnrichment(key string) *liveRecommendationEnrichment {
	if p == nil || key == "" {
		return nil
	}
	now := p.now()
	p.liveEnrichMu.Lock()
	defer p.liveEnrichMu.Unlock()
	entry := p.liveEnrich[key]
	if entry == nil {
		return nil
	}
	entry.mu.Lock()
	valid := entry.pending || entry.qq101PositionsStarted || now.Before(entry.expiresAt)
	entry.mu.Unlock()
	if !valid {
		delete(p.liveEnrich, key)
		return nil
	}
	return entry
}

func (p *championProvider) ensureLiveEnrichment(key string) *liveRecommendationEnrichment {
	now := p.now()
	p.liveEnrichMu.Lock()
	defer p.liveEnrichMu.Unlock()
	if p.liveEnrich == nil {
		p.liveEnrich = make(map[string]*liveRecommendationEnrichment)
	}
	if entry := p.liveEnrich[key]; entry != nil {
		entry.mu.Lock()
		valid := entry.pending || entry.qq101PositionsStarted || now.Before(entry.expiresAt)
		entry.mu.Unlock()
		if valid {
			return entry
		}
		delete(p.liveEnrich, key)
	}
	for oldKey, old := range p.liveEnrich {
		old.mu.Lock()
		expired := !old.pending && !old.qq101PositionsStarted && !now.Before(old.expiresAt)
		old.mu.Unlock()
		if expired {
			delete(p.liveEnrich, oldKey)
		}
	}
	if len(p.liveEnrich) >= 64 {
		for oldKey, old := range p.liveEnrich {
			old.mu.Lock()
			removable := !old.pending && !old.qq101PositionsStarted
			old.mu.Unlock()
			if removable {
				delete(p.liveEnrich, oldKey)
				if len(p.liveEnrich) < 64 {
					break
				}
			}
		}
	}
	entry := &liveRecommendationEnrichment{done: make(chan struct{}), expiresAt: now.Add(liveEnrichmentTTL)}
	p.liveEnrich[key] = entry
	return entry
}

func (e *liveRecommendationEnrichment) hasValidSuccessLocked() bool {
	return e.detailOK || e.countersOK || e.depthsOK || e.qq101OK || e.qq101PositionsOK ||
		len(e.qq101Spells) > 0 || len(e.qq101Runes) > 0 || len(e.qq101Fallback.core) > 0 ||
		len(e.qq101Fallback.boots) > 0 || len(e.qq101Fallback.starter) > 0
}

func (e *liveRecommendationEnrichment) hasRecentFailureLocked(now time.Time) bool {
	return (e.detailFailed && now.Sub(e.detailFailedAt) < liveEnrichmentFailTTL) ||
		(e.countersFailed && now.Sub(e.countersFailedAt) < liveEnrichmentFailTTL) ||
		(e.depthsFailed && now.Sub(e.depthsFailedAt) < liveEnrichmentFailTTL) ||
		(e.qq101Failed && now.Sub(e.qq101FailedAt) < liveEnrichmentFailTTL)
}

func (e *liveRecommendationEnrichment) beginTaskLocked() {
	if e.activeTasks == 0 && !e.pending {
		select {
		case <-e.done:
			e.done = make(chan struct{})
		default:
		}
		e.pending = true
	}
	e.activeTasks++
}

func (e *liveRecommendationEnrichment) finishTaskLocked(now time.Time) {
	e.activeTasks--
	if e.activeTasks <= 0 {
		e.activeTasks = 0
		e.pending = false
		switch {
		case e.hasValidSuccessLocked():
			e.expiresAt = now.Add(liveEnrichmentTTL)
		case e.hasRecentFailureLocked(now):
			// 全部失败时仅保留短只读窗口供并发及多轮 supplement 收敛，不负缓存 5 分钟。
			e.expiresAt = now.Add(liveEnrichmentFailTTL)
		default:
			e.expiresAt = now
		}
		select {
		case <-e.done:
		default:
			close(e.done)
		}
	}
}

func (e *liveRecommendationEnrichment) waitDone(ctx context.Context, budget time.Duration) {
	if e == nil {
		return
	}
	e.mu.Lock()
	pending, done := e.pending, e.done
	e.mu.Unlock()
	if !pending {
		return
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (e *liveRecommendationEnrichment) isPending() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pending
}

func (e *liveRecommendationEnrichment) isDetailPending() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.detailStarted && !e.detailOK
}

func (e *liveRecommendationEnrichment) completedDetail() (opggStructuredDetail, time.Time, bool) {
	if e == nil {
		return opggStructuredDetail{}, time.Time{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.detailOK {
		return opggStructuredDetail{}, time.Time{}, false
	}
	return e.detailPayload, e.detailFetched, true
}

// hasRecentFailedDetail 在失败收敛窗口（liveEnrichmentFailTTL=15s）内只读返回最近失败，
// 防止多轮 supplement 重复打挂掉的上游；窗口到期后清除标记允许恢复，不做长期负缓存。
func (e *liveRecommendationEnrichment) hasRecentFailedDetail(now time.Time) (error, bool) {
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.detailFailed {
		return nil, false
	}
	if now.Sub(e.detailFailedAt) < liveEnrichmentFailTTL {
		err := e.detailFailedErr
		if err == nil {
			err = errors.New("OP.GG structured detail load failed")
		}
		return err, true
	}
	e.detailFailed = false
	e.detailFailedErr = nil
	e.detailFailedAt = time.Time{}
	return nil, false
}

func (e *liveRecommendationEnrichment) storeDetail(payload opggStructuredDetail, fetchedAt time.Time, now time.Time) {
	if e == nil || payload.Data.Summary.ID <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.detailPayload = payload
	e.detailFetched = fetchedAt
	e.detailOK = true
	e.detailFailed = false
	e.detailFailedErr = nil
	e.detailFailedAt = time.Time{}
	if !e.pending {
		e.expiresAt = now.Add(liveEnrichmentTTL)
	}
}

func (e *liveRecommendationEnrichment) trackDetail(ready <-chan opggDetailResult, cancel context.CancelFunc, nowFn func() time.Time) bool {
	if e == nil || ready == nil {
		if cancel != nil {
			cancel()
		}
		return false
	}
	e.mu.Lock()
	if e.detailStarted || e.detailOK {
		e.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return false
	}
	e.detailStarted = true
	e.detailFailed = false
	e.detailFailedErr = nil
	e.detailFailedAt = time.Time{}
	e.beginTaskLocked()
	e.mu.Unlock()
	go func() {
		defer recoverPanic("champions_structured.enrichment.trackDetail")
		if cancel != nil {
			defer cancel()
		}
		res, ok := <-ready
		if !ok {
			res.err = errors.New("OP.GG structured detail load failed")
		}
		now := nowFn()
		e.mu.Lock()
		e.detailStarted = false
		if res.err == nil && res.payload.Data.Summary.ID > 0 {
			e.detailPayload = res.payload
			e.detailFetched = res.fetchedAt
			e.detailOK = true
			e.detailFailed = false
			e.detailFailedErr = nil
			e.detailFailedAt = time.Time{}
		} else {
			err := res.err
			if err == nil {
				err = errors.New("OP.GG structured detail load incomplete")
			}
			e.detailFailed = true
			e.detailFailedErr = err
			e.detailFailedAt = now
		}
		e.finishTaskLocked(now)
		e.mu.Unlock()
	}()
	return true
}

// 深拷贝工具组：隔离缓存/enrichment 与单次 HTTP 响应的内存，避免并发请求及 decorateDetailAssets 原地写入引发数据竞争。
func cloneChampionAsset(asset championAsset) championAsset {
	asset.Costs = cloneNumbers(asset.Costs)
	asset.Cooldowns = cloneNumbers(asset.Cooldowns)
	asset.Ranges = cloneNumbers(asset.Ranges)
	return asset
}

func cloneChampionAssetSlice(assets []championAsset) []championAsset {
	if len(assets) == 0 {
		return nil
	}
	cloned := make([]championAsset, len(assets))
	for i := range assets {
		cloned[i] = cloneChampionAsset(assets[i])
	}
	return cloned
}

func cloneChampionAssetMatrix(matrix [][]championAsset) [][]championAsset {
	if len(matrix) == 0 {
		return nil
	}
	cloned := make([][]championAsset, len(matrix))
	for i := range matrix {
		cloned[i] = cloneChampionAssetSlice(matrix[i])
	}
	return cloned
}

func cloneChampionMetricRow(row championMetricRow) championMetricRow {
	row.Assets = cloneChampionAssetSlice(row.Assets)
	if row.Ultimate != nil {
		ult := cloneChampionAsset(*row.Ultimate)
		row.Ultimate = &ult
	}
	if len(row.SkillPriority) > 0 {
		row.SkillPriority = append([]string(nil), row.SkillPriority...)
	} else {
		row.SkillPriority = nil
	}
	if len(row.SkillOrder) > 0 {
		row.SkillOrder = append([]string(nil), row.SkillOrder...)
	} else {
		row.SkillOrder = nil
	}
	if len(row.Stages) > 0 {
		row.Stages = append([]championMetricStageRow(nil), row.Stages...)
	} else {
		row.Stages = nil
	}
	return row
}

func cloneChampionMetricRows(rows []championMetricRow) []championMetricRow {
	if len(rows) == 0 {
		return nil
	}
	cloned := make([]championMetricRow, len(rows))
	for i := range rows {
		cloned[i] = cloneChampionMetricRow(rows[i])
	}
	return cloned
}

func cloneChampionItemDepths(depths map[int][]championMetricRow) map[int][]championMetricRow {
	if len(depths) == 0 {
		return nil
	}
	cloned := make(map[int][]championMetricRow, len(depths))
	for depth, rows := range depths {
		cloned[depth] = cloneChampionMetricRows(rows)
	}
	return cloned
}

func cloneChampionRunePage(page championRunePage) championRunePage {
	page.PrimaryStyle = cloneChampionAsset(page.PrimaryStyle)
	page.SubStyle = cloneChampionAsset(page.SubStyle)
	page.Selected = cloneChampionAssetSlice(page.Selected)
	page.PrimarySlots = cloneChampionAssetMatrix(page.PrimarySlots)
	page.SubSlots = cloneChampionAssetMatrix(page.SubSlots)
	page.ShardSlots = cloneChampionAssetMatrix(page.ShardSlots)
	return page
}

func cloneChampionRunePages(pages []championRunePage) []championRunePage {
	if len(pages) == 0 {
		return nil
	}
	cloned := make([]championRunePage, len(pages))
	for i := range pages {
		cloned[i] = cloneChampionRunePage(pages[i])
	}
	return cloned
}

func cloneChampionCounters(counters championCounterSections) championCounterSections {
	if len(counters.WeakAgainst) > 0 {
		counters.WeakAgainst = append([]championCounterRow(nil), counters.WeakAgainst...)
	}
	if len(counters.StrongAgainst) > 0 {
		counters.StrongAgainst = append([]championCounterRow(nil), counters.StrongAgainst...)
	}
	return counters
}

func cloneOPGGItemDepthResult(result opggItemDepthResult) opggItemDepthResult {
	result.rows = cloneChampionItemDepths(result.rows)
	return result
}

func (e *liveRecommendationEnrichment) storeQQ101Fallback(fallback qq101FallbackBuild, spells []championMetricRow, runes []championRunePage, patch string, now time.Time) {
	if e == nil {
		return
	}
	hasData := itemDepthRowsAvailable(fallback.depths) || len(fallback.core) > 0 || len(fallback.boots) > 0 || len(fallback.starter) > 0 || len(spells) > 0 || len(runes) > 0
	if !hasData {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(fallback.core) > 0 {
		e.qq101Fallback.core = cloneChampionMetricRows(fallback.core)
	}
	if len(fallback.boots) > 0 {
		e.qq101Fallback.boots = cloneChampionMetricRows(fallback.boots)
	}
	if len(fallback.starter) > 0 {
		e.qq101Fallback.starter = cloneChampionMetricRows(fallback.starter)
	}
	if itemDepthRowsAvailable(fallback.depths) && !e.qq101OK {
		e.qq101Depths = cloneChampionItemDepths(fallback.depths)
		e.qq101Fallback.depths = cloneChampionItemDepths(fallback.depths)
		e.qq101OK = true
		e.qq101Failed = false
		e.qq101FailedErr = nil
		e.qq101FailedAt = time.Time{}
	}
	if len(spells) > 0 {
		e.qq101Spells = cloneChampionMetricRows(spells)
	}
	if len(runes) > 0 {
		e.qq101Runes = cloneChampionRunePages(runes)
	}
	if patch != "" && e.qq101Patch == "" {
		e.qq101Patch = patch
	}
	if !e.pending {
		e.expiresAt = now.Add(liveEnrichmentTTL)
	}
}

func (e *liveRecommendationEnrichment) completedQQ101Fallback() (qq101FallbackBuild, []championMetricRow, []championRunePage, string) {
	if e == nil {
		return qq101FallbackBuild{}, nil, nil, ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	fallback := qq101FallbackBuild{
		depths:  cloneChampionItemDepths(e.qq101Depths),
		starter: cloneChampionMetricRows(e.qq101Fallback.starter),
		boots:   cloneChampionMetricRows(e.qq101Fallback.boots),
		core:    cloneChampionMetricRows(e.qq101Fallback.core),
	}
	return fallback, cloneChampionMetricRows(e.qq101Spells), cloneChampionRunePages(e.qq101Runes), e.qq101Patch
}

func (e *liveRecommendationEnrichment) isDepthsPending() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.depthsStarted && !e.depthsOK
}

func (e *liveRecommendationEnrichment) isQQ101BuildPending() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.qq101Started && !e.qq101OK
}

func (e *liveRecommendationEnrichment) isQQ101PositionsPending() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.qq101PositionsStarted && !e.qq101PositionsOK
}

func (e *liveRecommendationEnrichment) completedCounters() (championCounterSections, string, bool) {
	if e == nil {
		return championCounterSections{}, "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.countersOK {
		return championCounterSections{}, "", false
	}
	return cloneChampionCounters(e.counters), e.countersTier, true
}

// hasRecentFailedCounters 在失败收敛窗口（liveEnrichmentFailTTL）内只读返回，
// 保证并发及两轮 supplement 看到一致的收敛态；窗口到期后清除标记允许后续重试。
func (e *liveRecommendationEnrichment) hasRecentFailedCounters(now time.Time) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.countersFailed {
		return false
	}
	if now.Sub(e.countersFailedAt) < liveEnrichmentFailTTL {
		return true
	}
	e.countersFailed = false
	e.countersFailedAt = time.Time{}
	return false
}

func (e *liveRecommendationEnrichment) completedDepths() (opggItemDepthResult, bool) {
	if e == nil {
		return opggItemDepthResult{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.depthsOK {
		return opggItemDepthResult{}, false
	}
	return cloneOPGGItemDepthResult(e.depths), true
}

// hasRecentFailedDepths 在失败收敛窗口内只读返回最近失败错误，窗口到期后清除。
func (e *liveRecommendationEnrichment) hasRecentFailedDepths(now time.Time) (error, bool) {
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.depthsFailed {
		return nil, false
	}
	if now.Sub(e.depthsFailedAt) < liveEnrichmentFailTTL {
		err := e.depthsFailedErr
		if err == nil {
			err = errors.New("OP.GG item-depth load failed")
		}
		return err, true
	}
	e.depthsFailed = false
	e.depthsFailedErr = nil
	e.depthsFailedAt = time.Time{}
	return nil, false
}

func (e *liveRecommendationEnrichment) inFlightDepthsChannel() (<-chan opggItemDepthResult, bool) {
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	if !e.depthsStarted || e.depthsOK || e.depthsWait == nil {
		e.mu.Unlock()
		return nil, false
	}
	wait := e.depthsWait
	e.mu.Unlock()
	ready := make(chan opggItemDepthResult, 1)
	go func() {
		defer recoverPanic("champions_structured.enrichment.inFlightDepths")
		defer close(ready)
		<-wait.done
		e.mu.Lock()
		res := cloneOPGGItemDepthResult(wait.result)
		e.mu.Unlock()
		ready <- res
	}()
	return ready, true
}

func (e *liveRecommendationEnrichment) completedQQ101Build() (map[int][]championMetricRow, string, bool) {
	if e == nil {
		return nil, "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.qq101OK {
		return nil, "", false
	}
	return cloneChampionItemDepths(e.qq101Depths), e.qq101Patch, true
}

// hasRecentFailedQQ101Build 在失败收敛窗口内只读返回最近失败错误，窗口到期后清除。
func (e *liveRecommendationEnrichment) hasRecentFailedQQ101Build(now time.Time) (error, bool) {
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.qq101Failed {
		return nil, false
	}
	if now.Sub(e.qq101FailedAt) < liveEnrichmentFailTTL {
		err := e.qq101FailedErr
		if err == nil {
			err = errors.New("QQ101 build load failed")
		}
		return err, true
	}
	e.qq101Failed = false
	e.qq101FailedErr = nil
	e.qq101FailedAt = time.Time{}
	return nil, false
}

func (e *liveRecommendationEnrichment) storeQQ101Build(depths map[int][]championMetricRow, patch string, err error, now time.Time) {
	if e == nil || err != nil || !itemDepthRowsAvailable(depths) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.qq101OK {
		return
	}
	e.qq101OK = true
	e.qq101Depths = cloneChampionItemDepths(depths)
	e.qq101Patch = patch
	e.qq101Failed = false
	e.qq101FailedErr = nil
	e.qq101FailedAt = time.Time{}
	if !e.pending {
		e.expiresAt = now.Add(liveEnrichmentTTL)
	}
}

func (e *liveRecommendationEnrichment) completedQQ101Positions() ([]championPositionOption, string, bool) {
	if e == nil {
		return nil, "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.qq101PositionsOK {
		return nil, "", false
	}
	return append([]championPositionOption(nil), e.qq101Positions...), e.qq101PositionsPatch, true
}

func (e *liveRecommendationEnrichment) storeQQ101Positions(positions []championPositionOption, patch string, err error, now time.Time) {
	if e == nil || err != nil || len(positions) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.qq101PositionsOK {
		return
	}
	e.qq101PositionsOK = true
	e.qq101Positions = append([]championPositionOption(nil), positions...)
	e.qq101PositionsPatch = patch
	if !e.pending {
		e.expiresAt = now.Add(liveEnrichmentTTL)
	}
}

// trackQQ101Positions 在后台静默承接超过 200ms 短预算的 QQ101 分路补位结果，
// 不丢失结果也不单独触发 DetailsPending，成功后自动合并到后续请求或增量补齐中。
func (e *liveRecommendationEnrichment) trackQQ101Positions(ready <-chan qq101PositionsResult, nowFn func() time.Time) bool {
	if e == nil || ready == nil {
		return false
	}
	e.mu.Lock()
	if e.qq101PositionsStarted || e.qq101PositionsOK {
		e.mu.Unlock()
		return false
	}
	e.qq101PositionsStarted = true
	e.mu.Unlock()
	go func() {
		defer recoverPanic("champions_structured.enrichment.qq101Positions")
		res, ok := <-ready
		now := nowFn()
		e.mu.Lock()
		e.qq101PositionsStarted = false
		if ok && res.err == nil && len(res.positions) > 0 {
			e.qq101Positions = append([]championPositionOption(nil), res.positions...)
			e.qq101PositionsPatch = res.patch
			e.qq101PositionsOK = true
			if !e.pending {
				e.expiresAt = now.Add(liveEnrichmentTTL)
			}
		}
		e.mu.Unlock()
	}()
	return true
}

func (e *liveRecommendationEnrichment) trackQQ101Build(ready <-chan qq101BuildResult, nowFn func() time.Time) bool {
	if e == nil || ready == nil {
		return false
	}
	e.mu.Lock()
	if e.qq101Started || e.qq101OK {
		e.mu.Unlock()
		return false
	}
	e.qq101Started = true
	e.qq101Failed = false
	e.qq101FailedErr = nil
	e.qq101FailedAt = time.Time{}
	e.beginTaskLocked()
	e.mu.Unlock()
	go func() {
		defer recoverPanic("champions_structured.enrichment.qq101Build")
		res, ok := <-ready
		now := nowFn()
		e.mu.Lock()
		e.qq101Started = false
		if ok && res.err == nil && itemDepthRowsAvailable(res.depths) {
			e.qq101Depths = cloneChampionItemDepths(res.depths)
			e.qq101Patch = res.patch
			e.qq101OK = true
			e.qq101Failed = false
			e.qq101FailedErr = nil
			e.qq101FailedAt = time.Time{}
		} else {
			err := res.err
			if !ok && err == nil {
				err = errors.New("QQ101 build load failed")
			} else if err == nil {
				err = errors.New("QQ101 build empty")
			}
			e.qq101Failed = true
			e.qq101FailedErr = err
			e.qq101FailedAt = now
		}
		e.finishTaskLocked(now)
		e.mu.Unlock()
	}()
	return true
}

func (e *liveRecommendationEnrichment) storeDepths(result opggItemDepthResult, now time.Time) {
	if e == nil || result.err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.depthsOK {
		return
	}
	e.depthsOK = true
	e.depths = cloneOPGGItemDepthResult(result)
	e.depthsFailed = false
	e.depthsFailedErr = nil
	e.depthsFailedAt = time.Time{}
	if !e.pending {
		e.expiresAt = now.Add(liveEnrichmentTTL)
	}
}

func (e *liveRecommendationEnrichment) trackDepths(ready <-chan opggItemDepthResult, cancel context.CancelFunc, nowFn func() time.Time) {
	e.mu.Lock()
	if e.depthsStarted || e.depthsOK {
		e.mu.Unlock()
		// 并发重入已有在途或已成功缓存时，立即取消多余的 8s 后台上下文，避免连接与协程泄漏。
		if cancel != nil {
			cancel()
		}
		return
	}
	e.depthsStarted = true
	e.depthsFailed = false
	e.depthsFailedErr = nil
	e.depthsFailedAt = time.Time{}
	wait := &depthsWaitState{done: make(chan struct{})}
	e.depthsWait = wait
	e.beginTaskLocked()
	e.mu.Unlock()
	var cancelOnce sync.Once
	runCancel := func() {
		if cancel != nil {
			cancelOnce.Do(cancel)
		}
	}
	go func() {
		defer recoverPanic("champions_structured.enrichment.trackDepths")
		// 兜底保证即使协程内发生 panic 或提前返回，cancel 仍恰好执行一次。
		defer runCancel()
		res, ok := <-ready
		if !ok {
			res.err = errors.New("OP.GG item-depth load failed")
		}
		now := nowFn()
		// 正常路径先完成 cancel，再关闭 wait.done 与 e.done，确保等待方被唤醒时清理必然已完成。
		runCancel()
		e.mu.Lock()
		clonedRes := cloneOPGGItemDepthResult(res)
		wait.result = clonedRes
		e.depthsStarted = false
		if e.depthsWait == wait {
			e.depthsWait = nil
		}
		if clonedRes.err == nil {
			e.depths = clonedRes
			e.depthsOK = true
			e.depthsFailed = false
			e.depthsFailedErr = nil
			e.depthsFailedAt = time.Time{}
		} else {
			e.depthsFailed = true
			e.depthsFailedErr = res.err
			e.depthsFailedAt = now
		}
		close(wait.done)
		e.finishTaskLocked(now)
		e.mu.Unlock()
	}()
}

func (p *championProvider) startLiveCountersEnrichment(ctx context.Context, enrichment *liveRecommendationEnrichment, mode, champion, position, tier, patch string) {
	enrichment.mu.Lock()
	if enrichment.countersStarted || enrichment.countersOK {
		enrichment.mu.Unlock()
		return
	}
	enrichment.countersStarted = true
	enrichment.countersFailed = false
	enrichment.countersFailedAt = time.Time{}
	enrichment.beginTaskLocked()
	enrichment.mu.Unlock()
	go func() {
		defer recoverPanic("champions_structured.enrichment.counters")
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), championCounterPageWait*2)
		defer cancel()
		rows, err := p.loadOPGGPageCounters(bgCtx, champion, position, tier, patch)
		resolvedTier := tier
		if (err != nil || championCountersNeedFallback(rows)) && mode == "ranked" && tier != championCounterFallbackTier {
			fallback, fallbackErr := p.loadOPGGPageCounters(bgCtx, champion, position, championCounterFallbackTier, patch)
			if fallbackErr != nil {
				fallback, fallbackErr = p.loadStructuredCounters(bgCtx, mode, champion, position, championCounterFallbackTier)
			}
			if fallbackErr == nil {
				if err != nil {
					rows = fallback
					err = nil
					resolvedTier = championCounterFallbackTier
				} else if fillMissingChampionCounters(&rows, fallback) {
					resolvedTier = championCounterFallbackTier
				}
			}
		}
		if err != nil && p.diag != nil {
			p.diag(map[string]any{"event": "opgg_page_counters_fallback", "champion": champion, "position": position, "tier": tier, "errorKind": championProviderErrorKind(err)})
		}
		now := p.now()
		enrichment.mu.Lock()
		enrichment.countersStarted = false
		if err == nil && (len(rows.WeakAgainst) > 0 || len(rows.StrongAgainst) > 0) {
			enrichment.counters = rows
			enrichment.countersTier = resolvedTier
			enrichment.countersOK = true
			enrichment.countersFailed = false
			enrichment.countersFailedAt = time.Time{}
		} else {
			enrichment.countersFailed = true
			enrichment.countersFailedAt = now
		}
		enrichment.finishTaskLocked(now)
		enrichment.mu.Unlock()
	}()
}

type opggItemDepthBreakerState struct {
	openUntil        time.Time
	structuralEvents []time.Time
}

var (
	errOPGGItemDepthCircuitOpen = errors.New("OP.GG item-depth circuit is open")
	errOPGGItemDepthDeferred    = errors.New("OP.GG item-depth wait budget expired")
)

// opggItemDepthCircuitOpen 按 tier|patch 查询熔断器是否处于打开状态；
// 熔断打开后网络请求全部被拦截，仅在 TTL 到期后恢复；已有成功缓存仍优先于熔断器。
func (p *championProvider) opggItemDepthCircuitOpen(tier, patch string) bool {
	cache := p.cache
	if cache == nil {
		return false
	}
	key := tier + "|" + patch
	now := cache.cacheNow()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	state := cache.opggDepthBreakers[key]
	return state != nil && now.Before(state.openUntil)
}

// recordOPGGItemDepthParseZero 记录网络拉取的 parse-zero 事件：
// 仅当响应含 "depth_" 字段却解析出 0 行（structural=true，页面结构漂移）时计入 10 分钟时间窗，
// 连续累计达到 3 次后对该 tier|patch 熔断 30 分钟；
// 不含 "depth_" 的冷门无样本页面（structural=false）完全不计入熔断。
// 返回记录后该 tier|patch 的熔断器是否处于打开状态。
func (p *championProvider) recordOPGGItemDepthParseZero(tier, patch string, structural bool) bool {
	cache := p.cache
	if cache == nil {
		return false
	}
	if !structural {
		return p.opggItemDepthCircuitOpen(tier, patch)
	}
	key := tier + "|" + patch
	now := cache.cacheNow()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.opggDepthBreakers == nil {
		cache.opggDepthBreakers = make(map[string]*opggItemDepthBreakerState)
	}
	state := cache.opggDepthBreakers[key]
	if state == nil {
		state = &opggItemDepthBreakerState{}
		cache.opggDepthBreakers[key] = state
	}
	if now.Before(state.openUntil) {
		return true
	}
	kept := state.structuralEvents[:0]
	for _, at := range state.structuralEvents {
		if at.After(now) || now.Sub(at) >= opggItemDepthBreakerWindow {
			continue
		}
		kept = append(kept, at)
	}
	state.structuralEvents = append(kept, now)
	if len(state.structuralEvents) >= opggItemDepthBreakerMinConsec {
		state.openUntil = now.Add(opggItemDepthBreakerTTL)
		state.structuralEvents = nil
		return true
	}
	return false
}

// clearOPGGItemDepthFailureWindow 在熔断关闭期间、网络拉取成功解析出深度行后，
// 清空当前 10 分钟时间窗内的结构漂移失败计数；
// 该方法不会提前关闭已经打开的熔断器（熔断打开后网络请求由 loader 拦截，需等待 TTL 到期恢复）。
func (p *championProvider) clearOPGGItemDepthFailureWindow(tier, patch string) {
	cache := p.cache
	if cache == nil {
		return
	}
	key := tier + "|" + patch
	now := cache.cacheNow()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	state := cache.opggDepthBreakers[key]
	if state == nil {
		return
	}
	state.structuralEvents = nil
	// 仅在熔断未打开或 TTL 已到期时回收状态项，避免提前清除尚未到期的 openUntil。
	if !now.Before(state.openUntil) {
		delete(cache.opggDepthBreakers, key)
	}
}

var (
	opggBuildBodyMetaAnchorPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)"metatype"\s*:\s*"(?:item|rune)"\s*,\s*"metaid"\s*:\s*[1-9][0-9]*`),
		regexp.MustCompile(`(?i)"metaid"\s*:\s*[1-9][0-9]*\s*,\s*"metatype"\s*:\s*"(?:item|rune)"`),
	}
	opggBuildBodyArrayKeyPattern  = regexp.MustCompile(`(?i)"(core_items|starter_items|item_builds|rune_pages|skill_masteries)"\s*:\s*\[`)
	opggBuildBodyNumericIDPattern = regexp.MustCompile(`(?i)"(?:ids|id|metaid|item_id|primary_page_id|primary_rune_ids|secondary_page_id)"\s*:\s*(?:\[\s*)?[1-9][0-9]*`)
	opggBuildBodySkillIDPattern   = regexp.MustCompile(`(?i)"(?:ids|order)"\s*:\s*\[\s*"[qwer]"`)
)

// extractJSONArraySnippet 从首个 '[' 起提取当前 JSON 数组切片（按括号深度截断并限制最大扫描长度），
// 供构筑锚点检测判断数组是否非空且包含实际 ID，避免空数组（如 "core_items":[]）串匹配到后续无关字段。
func extractJSONArraySnippet(text string, openBracket int, maxLen int) string {
	if openBracket < 0 || openBracket >= len(text) || text[openBracket] != '[' {
		return ""
	}
	limit := len(text)
	if maxLen > 0 && openBracket+maxLen < limit {
		limit = openBracket + maxLen
	}
	depth := 0
	inString := false
	escaped := false
	for i := openBracket; i < limit; i++ {
		c := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return text[openBracket : i+1]
			}
		}
	}
	return text[openBracket:limit]
}

// hasOPGGBuildBodyAnchor 检查响应是否已经渲染出构筑主体数据（如核心装/起始装/符文/技能/装备元节点）。
// 仅当数组非空且包含实际 ID（或 RSC 元节点含正整数 metaId）时才算构筑锚点，
// 避免冷门无样本空页的空数组（如 "core_items":[]）误触发熔断，也避免全局 i18n 字典中“数据不足”字样误杀真实构筑页。
func hasOPGGBuildBodyAnchor(data []byte, expanded string) bool {
	hasAnchor := func(text string) bool {
		if text == "" {
			return false
		}
		for _, pattern := range opggBuildBodyMetaAnchorPatterns {
			if pattern.MatchString(text) {
				return true
			}
		}
		for _, loc := range opggBuildBodyArrayKeyPattern.FindAllStringSubmatchIndex(text, -1) {
			key := strings.ToLower(text[loc[2]:loc[3]])
			openBracket := loc[1] - 1
			snippet := extractJSONArraySnippet(text, openBracket, 8192)
			if len(snippet) <= 2 || strings.TrimSpace(snippet[1:len(snippet)-1]) == "" {
				continue
			}
			if key == "skill_masteries" {
				if opggBuildBodySkillIDPattern.MatchString(snippet) || opggBuildBodyNumericIDPattern.MatchString(snippet) {
					return true
				}
				continue
			}
			if opggBuildBodyNumericIDPattern.MatchString(snippet) {
				return true
			}
		}
		return false
	}
	return hasAnchor(expanded) || hasAnchor(string(data))
}

// isOPGGItemDepthEmptySamplePage 识别冷门英雄真实的无样本空页，避免误触发全局结构漂移熔断。
func isOPGGItemDepthEmptySamplePage(data []byte, expanded string) bool {
	// 有构筑主体正向锚点时，即使页面 i18n 字典含无样本措辞也不判为空页。
	if hasOPGGBuildBodyAnchor(data, expanded) {
		return false
	}
	hasMarker := func(text string) bool {
		if text == "" {
			return false
		}
		lower := strings.ToLower(text)
		for _, marker := range []string{
			"not enough data",
			"insufficient data",
			"insufficient_data",
			"no data available",
			"not_enough_data",
			"数据不足",
			"数据量不足",
			"样本不足",
			"没有足够",
			"没有数据",
			"暂无数据",
			`\u6570\u636e\u4e0d\u8db3`,
			`\u6837\u672c\u4e0d\u8db3`,
			`\u6682\u65e0\u6570\u636e`,
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		return false
	}
	return hasMarker(expanded) || hasMarker(string(data))
}

// isOPGGItemDepthStructuralDrift 判断 parse-zero 响应是否属于页面结构漂移：
// 1. 响应包含 "depth_" 字段但解析出 0 行；
// 2. HTTP 200 返回体较大（> 50 KiB）且非冷门无样本空页，却解析出 fields==0 && rows==0（如改版移除 depth_ 字段）。
func isOPGGItemDepthStructuralDrift(data []byte, expanded string, failedDepths []int) bool {
	if len(failedDepths) > 0 || strings.Contains(expanded, `"depth_`) || bytes.Contains(data, []byte(`"depth_`)) {
		return true
	}
	return len(data) > opggItemDepthLargePayloadBytes && !isOPGGItemDepthEmptySamplePage(data, expanded)
}

func opggDepthCacheKey(slug, pagePosition, tier, patch string, detailFetchedAt time.Time) string {
	freshnessMarker := "unknown"
	if !detailFetchedAt.IsZero() {
		freshnessMarker = detailFetchedAt.UTC().Format(time.RFC3339Nano)
	}
	return strings.Join([]string{"v3", "opgg-depth", slug, pagePosition, tier, patch, freshnessMarker}, "|")
}

// populateOPGGDepthAssetPaths 为 OP.GG 4/5/6 件套解析结果的装备补齐 Data Dragon 图标路径，
// 供网络加载与熔断只读缓存命中两条路径共用，避免下游名称装饰与散件过滤因空路径失配。
func (p *championProvider) populateOPGGDepthAssetPaths(depths map[int][]championMetricRow) {
	for _, depth := range []int{4, 5, 6} {
		for rowIndex := range depths[depth] {
			for assetIndex := range depths[depth][rowIndex].Assets {
				asset := &depths[depth][rowIndex].Assets[assetIndex]
				asset.Path = p.ddragonAssetPath(asset.Kind, asset.ID)
			}
		}
	}
}

// lookupCachedOPGGDepthRows 在熔断已打开时仅同步读取本地缓存，绝不触发网络 loader，
// 消除 opggItemDepthCircuitOpen 与 loadOPGGDepthRows 之间跨越 30 分钟 TTL 边界的 TOCTOU 窗口。
func (p *championProvider) lookupCachedOPGGDepthRows(champion, position, tier, patch string, detailFetchedAt time.Time) (map[int][]championMetricRow, time.Time, error) {
	started := time.Now()
	slug := strings.ToLower(strings.TrimSpace(champion))
	pagePosition, err := normalizeOPGGPosition(position)
	if err != nil || !championSlugPattern.MatchString(slug) || pagePosition == "" {
		if err == nil {
			err = errors.New("invalid OP.GG item-depth request")
		}
		return nil, time.Time{}, err
	}
	if p.cache != nil {
		cacheKey := opggDepthCacheKey(slug, pagePosition, tier, patch, detailFetchedAt)
		if cached, ok := p.cache.lookupLocalFallback(cacheKey, true); ok {
			depths := parseExpandedOPGGDepthRows(expandedOPGGItemDepths(cached.data))
			if itemDepthRowsAvailable(depths) {
				p.populateOPGGDepthAssetPaths(depths)
				return depths, cached.fetchedAt, nil
			}
		}
	}
	if p.diag != nil {
		p.diag(map[string]any{"event": "opgg_item_depths_skipped", "champion": slug, "position": pagePosition, "tier": tier,
			"circuit_open": true, "duration_ms": time.Since(started).Milliseconds()})
	}
	return nil, time.Time{}, errOPGGItemDepthCircuitOpen
}

func (p *championProvider) loadOPGGDepthRows(ctx context.Context, champion, position, tier, patch string, detailFetchedAt time.Time) (map[int][]championMetricRow, time.Time, error) {
	started := time.Now()
	slug := strings.ToLower(strings.TrimSpace(champion))
	pagePosition, err := normalizeOPGGPosition(position)
	if err != nil || !championSlugPattern.MatchString(slug) || pagePosition == "" {
		if err == nil {
			err = errors.New("invalid OP.GG item-depth request")
		}
		return nil, time.Time{}, err
	}
	// This page endpoint only serves ranked/Summoner's Rift item depths. The
	// caller is gated by opggModeSpec.SupportsItemDepths so non-ranked modes can
	// never leak through with a misleading type=ranked request.
	query := url.Values{"region": {"kr"}, "tier": {tier}, "type": {"ranked"}}
	if strings.TrimSpace(patch) != "" {
		query.Set("patch", patch)
	}
	requestPath := "/zh-cn/lol/champions/" + slug + "/build/" + pagePosition + "?" + query.Encode()
	cacheKey := opggDepthCacheKey(slug, pagePosition, tier, patch, detailFetchedAt)
	parse := func(data []byte, fromNetwork bool) (map[int][]championMetricRow, error) {
		expanded := expandedOPGGItemDepths(data)
		depths := parseExpandedOPGGDepthRows(expanded)
		var failedDepths []int
		for _, depth := range []int{4, 5, 6} {
			if len(depths[depth]) == 0 && strings.Contains(expanded, `"depth_`+strconv.Itoa(depth)+`_item_`) {
				failedDepths = append(failedDepths, depth)
			}
		}
		zero := !itemDepthRowsAvailable(depths)
		// 包含 "depth_" 字段或 HTTP 200 大响应体（>50 KiB 且非冷门空页）却解析出 0 行均视为结构漂移并计入熔断；
		// 小体积或带无样本标记的冷门英雄空页不计入熔断。
		structuralDrift := isOPGGItemDepthStructuralDrift(data, expanded, failedDepths)
		if !zero && fromNetwork {
			p.clearOPGGItemDepthFailureWindow(tier, patch)
		}
		if zero || len(failedDepths) > 0 {
			circuitOpen := false
			if zero && fromNetwork && structuralDrift {
				circuitOpen = p.recordOPGGItemDepthParseZero(tier, patch, true)
			}
			if p.diag != nil {
				p.diag(map[string]any{
					"event": "opgg_item_depths_parsed_zero", "champion": slug, "position": pagePosition, "tier": tier,
					"fields": bytes.Count(data, []byte(`"depth_`)), "rows": len(depths[4]) + len(depths[5]) + len(depths[6]),
					"fourth": len(depths[4]), "fifth": len(depths[5]), "sixth": len(depths[6]),
					"bytes": len(data), "failed_depths": failedDepths, "circuit_open": circuitOpen, "duration_ms": time.Since(started).Milliseconds(),
				})
			}
			return depths, &opggDepthParseError{depths: failedDepths}
		}
		return depths, nil
	}
	var loadedRows map[int][]championMetricRow
	var loadedParseErr error
	loader := func(loadCtx context.Context) ([]byte, error) {
		// 熔断打开期间直接拦截网络请求，仅等待 30 分钟 TTL 到期后自动恢复。
		if p.opggItemDepthCircuitOpen(tier, patch) {
			return nil, errOPGGItemDepthCircuitOpen
		}
		data, err := p.fetchOPGGRSCDirect(loadCtx, requestPath)
		if err != nil {
			return nil, err
		}
		// Keep partial successes mergeable, but prevent parse-zero pages from
		// occupying the six-hour cache and extending the breaker on each read.
		loadedRows, loadedParseErr = parse(data, true)
		if !itemDepthRowsAvailable(loadedRows) {
			return nil, loadedParseErr
		}
		return data, nil
	}
	var data []byte
	var fetchedAt time.Time
	if p.cache != nil {
		cached, loadErr := p.cache.loadWithStatus(ctx, cacheKey, 6*time.Hour, 24*time.Hour, true, loader)
		data, fetchedAt, err = cached.data, cached.fetchedAt, loadErr
	} else {
		data, err = loader(ctx)
		fetchedAt = time.Now()
	}
	if err != nil {
		if errors.Is(err, errOPGGItemDepthCircuitOpen) && p.diag != nil {
			p.diag(map[string]any{"event": "opgg_item_depths_skipped", "champion": slug, "position": pagePosition, "tier": tier,
				"circuit_open": true, "duration_ms": time.Since(started).Milliseconds()})
		}
		return nil, time.Time{}, err
	}
	depths, parseErr := loadedRows, loadedParseErr
	if !itemDepthRowsAvailable(depths) {
		depths, parseErr = parse(data, false)
	}
	if !itemDepthRowsAvailable(depths) && p.cache != nil {
		p.cache.invalidate(cacheKey)
	}
	p.populateOPGGDepthAssetPaths(depths)
	if p.diag != nil && parseErr == nil {
		p.diag(map[string]any{"event": "opgg_item_depths_resolved", "duration_ms": time.Since(started).Milliseconds(), "champion": slug, "position": pagePosition, "tier": tier, "fourth": len(depths[4]), "fifth": len(depths[5]), "sixth": len(depths[6])})
	}
	return depths, fetchedAt, parseErr
}

func championItemAttempt(source string, err error) DataSourceAttempt {
	attempt := DataSourceAttempt{Source: source, Outcome: dataSourceFailed, Message: safeDiagnosticReason(err)}
	message := strings.ToLower(attempt.Message)
	switch {
	case strings.Contains(message, "disabled by feature gate"):
		attempt.Outcome = dataSourceDisabled
	case strings.Contains(message, "unsupported"):
		attempt.Outcome = dataSourceModeUnsupported
	}
	return attempt
}

func itemDepthRowsAvailable(depths map[int][]championMetricRow) bool {
	return len(depths[4])+len(depths[5])+len(depths[6]) > 0
}

func itemDepthRowsReady(depths map[int][]championMetricRow) bool {
	return len(depths[4]) > 0 && len(depths[5]) > 0
}

func itemDepthFallbackReady(depths map[int][]championMetricRow, opggErr error) bool {
	var parseErr *opggDepthParseError
	if errors.As(opggErr, &parseErr) && len(parseErr.depths) > 0 {
		for _, depth := range parseErr.depths {
			if len(depths[depth]) == 0 {
				return false
			}
		}
		return true
	}
	return itemDepthRowsReady(depths)
}

func mergeChampionItemDepths(preferred, fallback map[int][]championMetricRow) map[int][]championMetricRow {
	result := make(map[int][]championMetricRow, 3)
	for _, depth := range []int{4, 5, 6} {
		if len(preferred[depth]) > 0 {
			result[depth] = preferred[depth]
		} else {
			result[depth] = fallback[depth]
		}
	}
	return result
}

func applyChampionItemDepths(build *championBuildSections, depths map[int][]championMetricRow) {
	if build == nil {
		return
	}
	// 深拷贝各深度行与内层 Assets，避免多路并发请求或 decorateDetailAssets 原地修改共享切片。
	build.FourthItems = cloneChampionMetricRows(depths[4])
	build.FifthItems = cloneChampionMetricRows(depths[5])
	build.SixthItems = cloneChampionMetricRows(depths[6])
	build.FourthSample, build.FifthSample, build.SixthSample = 0, 0, 0
	for _, row := range build.FourthItems {
		build.FourthSample += row.Games
	}
	for _, row := range build.FifthItems {
		build.FifthSample += row.Games
	}
	for _, row := range build.SixthItems {
		build.SixthSample += row.Games
	}
}

func (p *championProvider) resolveRankedItemDepths(ctx context.Context, champion, position, tier, opggPatch string, qq101Depths map[int][]championMetricRow, qq101Patch string, qq101Err error, qq101Received, qq101Deferred bool, response *championDetailResponse) {
	if response == nil {
		return
	}
	rows, fetchedAt, err := p.loadOPGGDepthRows(ctx, champion, position, tier, opggPatch, response.FetchedAt)
	p.applyRankedItemDepths(champion, position, tier, opggItemDepthResult{rows, fetchedAt, err}, qq101Depths, qq101Patch, qq101Err, qq101Received, qq101Deferred, response)
}

type opggItemDepthResult struct {
	rows      map[int][]championMetricRow
	fetchedAt time.Time
	err       error
}

func (p *championProvider) startOPGGItemDepths(ctx context.Context, champion, position, tier, patch string, detailFetchedAt time.Time) <-chan opggItemDepthResult {
	ready := make(chan opggItemDepthResult, 1)
	go func() {
		defer recoverPanic("champions_structured.startOPGGItemDepths")
		defer close(ready)
		rows, fetchedAt, err := p.loadOPGGDepthRows(ctx, champion, position, tier, patch, detailFetchedAt)
		ready <- opggItemDepthResult{rows, fetchedAt, err}
	}()
	return ready
}

func (p *championProvider) awaitOPGGItemDepths(ctx context.Context, ready <-chan opggItemDepthResult, deadline time.Time, hasFallback bool) opggItemDepthResult {
	var timeout <-chan time.Time
	if hasFallback && !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		timeout = timer.C
	}
	read := func(result opggItemDepthResult, ok bool) opggItemDepthResult {
		if !ok {
			result.err = errors.New("OP.GG item-depth load failed")
		}
		return result
	}
	select {
	case result, ok := <-ready:
		return read(result, ok)
	case <-ctx.Done():
		return opggItemDepthResult{err: ctx.Err()}
	case <-timeout:
		select {
		case result, ok := <-ready:
			return read(result, ok)
		default:
		}
		if p.diag != nil {
			p.diag(map[string]any{"event": "opgg_item_depths_deferred", "duration_ms": p.liveSoftWaitBudget().Milliseconds(), "parallel": true})
		}
		return opggItemDepthResult{err: errOPGGItemDepthDeferred}
	}
}

func (p *championProvider) applyRankedItemDepths(champion, position, tier string, depthResult opggItemDepthResult, qq101Depths map[int][]championMetricRow, qq101Patch string, qq101Err error, qq101Received, qq101Deferred bool, response *championDetailResponse) {
	if response == nil {
		return
	}
	build := &response.Build
	qq101Useful := qq101Received && !qq101Deferred && qq101Err == nil && p.featureGates.enabled(featureGateQQ101) && itemDepthRowsAvailable(qq101Depths)
	qq101Ready := itemDepthRowsReady(qq101Depths)
	opggDepths, depthFetchedAt, opggErr := depthResult.rows, depthResult.fetchedAt, depthResult.err
	if opggErr == nil {
		build.ItemAttempts = append(build.ItemAttempts, DataSourceAttempt{Source: dataSourceOPGG, Outcome: dataSourceSuccess})
		applyChampionItemDepths(build, opggDepths)
		build.ItemSource = "OP.GG"
		build.ItemWindow = "当前版本"
		build.ItemChainStatus = "ready"
		response.Source = "OP.GG JSON + OP.GG RSC item depths"
		response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "第四至第六件采用 OP.GG 当前版本统计")
		if response.FetchedAt.IsZero() || (!depthFetchedAt.IsZero() && depthFetchedAt.Before(response.FetchedAt)) {
			response.FetchedAt = depthFetchedAt
		}
		return
	}
	build.ItemAttempts = append(build.ItemAttempts, championItemAttempt(dataSourceOPGG, opggErr))
	build.ItemFallback = "opgg-failed"
	if p.diag != nil && !isCancellation(opggErr) && !isOPGGDepthParseError(opggErr) && !errors.Is(opggErr, errOPGGItemDepthCircuitOpen) && !errors.Is(opggErr, errOPGGItemDepthDeferred) {
		p.diag(map[string]any{"event": "opgg_item_depths_failed", "champion": champion, "position": position, "tier": tier, "error_kind": championProviderErrorKind(opggErr)})
	}
	switch {
	case !p.featureGates.enabled(featureGateQQ101):
		build.ItemAttempts = append(build.ItemAttempts, DataSourceAttempt{Source: dataSourceQQ101, Outcome: dataSourceDisabled, Message: "QQ101 数据源已由远程开关关闭"})
		build.ItemFallback = "qq101-disabled"
	case qq101Deferred:
		build.ItemAttempts = append(build.ItemAttempts, DataSourceAttempt{Source: dataSourceQQ101, Outcome: dataSourceFailed, Message: "等待 QQ101 超过详情加载预算"})
		build.ItemFallback = "qq101-timeout"
		if p.diag != nil {
			p.diag(map[string]any{"event": "qq101_item_depths_deferred", "champion": champion, "position": position, "tier": tier, "reason": "detail-budget"})
		}
	case !qq101Received:
		build.ItemAttempts = append(build.ItemAttempts, DataSourceAttempt{Source: dataSourceQQ101, Outcome: dataSourceFailed, Message: "QQ101 未返回结果"})
		build.ItemFallback = "qq101-failed"
	case qq101Err != nil:
		build.ItemAttempts = append(build.ItemAttempts, championItemAttempt(dataSourceQQ101, qq101Err))
		build.ItemFallback = "qq101-failed"
		if championProviderErrorKind(qq101Err) == "timeout" {
			build.ItemFallback = "qq101-timeout"
		} else if build.ItemAttempts[len(build.ItemAttempts)-1].Outcome == dataSourceModeUnsupported {
			build.ItemFallback = "qq101-mode-unsupported"
		}
		if p.diag != nil && !isCancellation(qq101Err) {
			p.diag(map[string]any{"event": "qq101_item_depths_failed", "champion": champion, "position": position, "tier": tier, "patch": qq101Patch, "errorKind": championProviderErrorKind(qq101Err)})
		}
	default:
		attempt := DataSourceAttempt{Source: dataSourceQQ101, Outcome: dataSourceSuccess}
		if !qq101Ready {
			attempt.Message = "部分装备阶段没有数据"
			build.ItemFallback = "qq101-partial"
		}
		build.ItemAttempts = append(build.ItemAttempts, attempt)
		if p.diag != nil {
			p.diag(map[string]any{"event": "qq101_item_depths_resolved", "champion": champion, "position": position, "tier": tier, "patch": qq101Patch, "fourth": len(qq101Depths[4]), "fifth": len(qq101Depths[5]), "sixth": len(qq101Depths[6])})
		}
	}

	depths := opggDepths
	var fallbackStages []string
	if qq101Useful {
		depths = mergeChampionItemDepths(opggDepths, qq101Depths)
		for _, depth := range []int{4, 5, 6} {
			if len(opggDepths[depth]) == 0 && len(qq101Depths[depth]) > 0 {
				fallbackStages = append(fallbackStages, "第"+strconv.Itoa(depth)+"件")
			}
		}
	}
	if itemDepthRowsAvailable(opggDepths) && (response.FetchedAt.IsZero() || (!depthFetchedAt.IsZero() && depthFetchedAt.Before(response.FetchedAt))) {
		response.FetchedAt = depthFetchedAt
	}
	if len(fallbackStages) > 0 {
		applyChampionItemDepths(build, depths)
		build.ItemSource = "QQ101"
		build.ItemWindow = strings.TrimSpace("国服 " + qq101Patch)
		response.Source = "OP.GG JSON + QQ101 fallback item depths"
		if itemDepthRowsAvailable(opggDepths) {
			build.ItemSource = "OP.GG + QQ101"
			build.ItemWindow = "当前版本 / " + build.ItemWindow
			response.Source = "OP.GG JSON + OP.GG RSC / QQ101 fallback item depths"
		}
		if itemDepthFallbackReady(depths, opggErr) {
			build.ItemChainStatus = "ready"
		} else {
			build.ItemChainStatus = "unavailable"
		}
		build.ItemFallback = "opgg-failed-qq101-fallback"
		response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "保留 OP.GG 可用阶段；"+strings.Join(fallbackStages, "、")+"由 QQ101 补位")
		return
	}
	if itemDepthRowsAvailable(opggDepths) {
		applyChampionItemDepths(build, opggDepths)
		build.ItemSource = "OP.GG"
		build.ItemWindow = "当前版本"
		response.Source = "OP.GG JSON + partial OP.GG RSC item depths"
	}
	build.ItemChainStatus = "unavailable"
	response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "部分装备阶段统计读取失败，保留已取得的核心装与阶段统计")
}

func fillMissingChampionCounters(current *championCounterSections, fallback championCounterSections) bool {
	if current == nil {
		return false
	}
	seenEverywhere := make(map[int]bool, len(current.WeakAgainst)+len(current.StrongAgainst))
	seenKeys := make(map[string]bool, len(current.WeakAgainst)+len(current.StrongAgainst))
	for _, rows := range [][]championCounterRow{current.WeakAgainst, current.StrongAgainst} {
		for _, row := range rows {
			seenEverywhere[row.ChampionID] = row.ChampionID > 0
			seenKeys[strings.ToLower(strings.TrimSpace(row.Key))] = strings.TrimSpace(row.Key) != ""
		}
	}
	fill := func(rows *[]championCounterRow, candidates []championCounterRow) bool {
		seen := make(map[int]bool, len(*rows))
		for _, row := range *rows {
			seen[row.ChampionID] = true
		}
		before := len(*rows)
		for _, row := range candidates {
			if len(*rows) >= 5 {
				break
			}
			key := strings.ToLower(strings.TrimSpace(row.Key))
			if row.ChampionID <= 0 && key == "" || seen[row.ChampionID] || row.ChampionID > 0 && seenEverywhere[row.ChampionID] || key != "" && seenKeys[key] {
				continue
			}
			*rows = append(*rows, row)
			if row.ChampionID > 0 {
				seen[row.ChampionID], seenEverywhere[row.ChampionID] = true, true
			}
			if key != "" {
				seenKeys[key] = true
			}
		}
		return len(*rows) > before
	}
	weakChanged := fill(&current.WeakAgainst, fallback.WeakAgainst)
	strongChanged := fill(&current.StrongAgainst, fallback.StrongAgainst)
	return weakChanged || strongChanged
}

func championCountersNeedFallback(counters championCounterSections) bool {
	if len(counters.WeakAgainst) < 2 || len(counters.StrongAgainst) < 2 {
		return true
	}
	seen := make(map[string]bool, len(counters.WeakAgainst))
	for _, row := range counters.WeakAgainst {
		key := strings.ToLower(strings.TrimSpace(row.Key))
		if key == "" && row.ChampionID > 0 {
			key = strconv.Itoa(row.ChampionID)
		}
		seen[key] = key != ""
	}
	for _, row := range counters.StrongAgainst {
		key := strings.ToLower(strings.TrimSpace(row.Key))
		if key == "" && row.ChampionID > 0 {
			key = strconv.Itoa(row.ChampionID)
		}
		if key != "" && seen[key] {
			return true
		}
	}
	return false
}

func (p *championProvider) loadDetailOnce(ctx context.Context, mode, champion, position, tier string) (championDetailResponse, error) {
	mode = normalizeInternalChampionMode(mode)
	spec, ok := opggModeSpecs[mode]
	if !ok {
		return championDetailResponse{}, errors.New("unsupported champion detail mode")
	}
	if mode == "hextech-aram" {
		return p.loadMayhemDetail(ctx, champion)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	isLive := ctx.Value(liveRecommendationLoadKey{}) != nil
	started := time.Now()
	type topPlayersResult struct {
		rows []championTopPlayer
		ms   int64
	}
	var topPlayers chan topPlayersResult
	// 对局推荐主响应不消费 topPlayers（绝活哥符文独立按分路拉取），
	// 跳过对局推荐中的无分路 791KB HTML 下载与阻塞等待。
	if spec.HasTopPlayers && !isLive {
		topPlayers = make(chan topPlayersResult, 1)
		go func() {
			defer recoverPanic("champions_structured.loadDetailOnce.topPlayers")
			defer close(topPlayers)
			start := time.Now()
			rows := p.loadTopPlayers(ctx, champion)
			topPlayers <- topPlayersResult{rows, time.Since(start).Milliseconds()}
		}()
	}
	type counterResult struct {
		rows championCounterSections
		err  error
		ms   int64
	}
	var counters chan counterResult
	var counterDone <-chan struct{}
	var onCounterPatch func(string)
	if !isLive {
		onCounterPatch = func(patch string) {
			ready := make(chan counterResult, 1)
			counters = ready
			counterCtx, cancelCounters := context.WithTimeout(ctx, championCounterPageWait)
			counterDone = counterCtx.Done()
			go func() {
				defer recoverPanic("champions_structured.loadDetailOnce.counters")
				defer cancelCounters()
				defer close(ready)
				start := time.Now()
				rows, err := p.loadOPGGPageCounters(counterCtx, champion, position, tier, patch)
				ready <- counterResult{rows, err, time.Since(start).Milliseconds()}
			}()
		}
	}
	response, err := p.loadStructuredDetailWithCounters(ctx, mode, champion, position, tier, onCounterPatch)
	structuredMS := time.Since(started).Milliseconds()
	if err != nil {
		p.reportStructuredDrift(mode, champion, err)
		return championDetailResponse{}, err
	}
	var topMS, counterMS int64
	if topPlayers != nil {
		select {
		case result := <-topPlayers:
			response.TopPlayers, topMS = result.rows, result.ms
		case <-ctx.Done():
		}
	}
	if counters != nil {
		var result counterResult
		select {
		case result = <-counters:
		case <-counterDone:
			select {
			case result = <-counters:
			default:
				result.err = context.DeadlineExceeded
				result.ms = championCounterPageWait.Milliseconds()
			}
		}
		counterMS = result.ms
		if result.err == nil && len(result.rows.WeakAgainst) > 0 {
			response.Counters = result.rows
			response.CountersTier = tier
		} else if result.err != nil && championCountersNeedFallback(response.Counters) && p.diag != nil {
			p.diag(map[string]any{"event": "opgg_page_counters_fallback", "champion": champion, "position": position, "tier": tier, "errorKind": championProviderErrorKind(result.err)})
		}
	}
	if p.diag != nil && (spec.HasTopPlayers || spec.HasCounters) {
		p.diag(map[string]any{"event": "champion_detail_timing", "champion": champion, "position": position, "tier": tier, "parallel": true,
			"structured_ms": structuredMS, "top_players_ms": topMS, "counters_ms": counterMS, "duration_ms": time.Since(started).Milliseconds()})
	}
	return response, nil
}

type championTopPlayer struct {
	Rank       int     `json:"rank"`
	Name       string  `json:"name"`
	Tagline    string  `json:"tagline,omitempty"`
	IconSource string  `json:"iconSource,omitempty"`
	IconPath   string  `json:"iconPath,omitempty"`
	Tier       string  `json:"tier,omitempty"`
	LP         string  `json:"lp,omitempty"`
	Games      string  `json:"games,omitempty"`
	WinRate    float64 `json:"winRate,omitempty"`
}

type opggLeaderboardRow struct {
	Rank     int `json:"rank"`
	Summoner struct {
		GameName        string `json:"game_name"`
		Tagline         string `json:"tagline"`
		ProfileImageURL string `json:"profile_image_url"`
	} `json:"summoner"`
	LeagueStats struct {
		TierInfo struct {
			Tier string `json:"tier"`
			LP   string `json:"lp"`
		} `json:"tier_info"`
		WinRatio float64 `json:"win_ratio"`
	} `json:"league_stats"`
	MostChampionStat struct {
		Play string `json:"play"`
	} `json:"most_champion_stat"`
}

func parseOPGGLeaderboardFlight(data []byte) []championTopPlayer {
	flight := decodeNextFlight(data)
	var rows []opggLeaderboardRow
	if !extractBestArray(flight, `"data":`, func(items []json.RawMessage) int {
		count := 0
		for _, item := range items {
			if strings.Contains(string(item), `"game_name"`) && strings.Contains(string(item), `"most_champion_stat"`) {
				count++
			}
		}
		return count
	}, &rows) {
		return nil
	}
	result := make([]championTopPlayer, 0, 5)
	for _, row := range rows {
		name := strings.TrimSpace(row.Summoner.GameName)
		if name == "" {
			continue
		}
		player := championTopPlayer{
			Rank: row.Rank, Name: name, Tagline: strings.TrimSpace(row.Summoner.Tagline),
			Tier: strings.ToLower(strings.TrimSpace(row.LeagueStats.TierInfo.Tier)), LP: strings.TrimSpace(row.LeagueStats.TierInfo.LP),
			Games: strings.TrimSpace(row.MostChampionStat.Play), WinRate: row.LeagueStats.WinRatio,
		}
		if parsed, parseErr := url.Parse(row.Summoner.ProfileImageURL); parseErr == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), opggAssetHost) && strings.HasPrefix(parsed.Path, "/meta/images/") {
			player.IconSource, player.IconPath = "opgg", parsed.Path
		}
		result = append(result, player)
		if len(result) == 5 {
			break
		}
	}
	return result
}

func opggLeaderboardRiotID(cell *xhtml.Node) (string, string) {
	const summonerPath = "/zh-cn/lol/summoners/kr/"
	for _, link := range descendantElements(cell, "a") {
		href := attribute(link, "href")
		if !strings.HasPrefix(href, summonerPath) {
			continue
		}
		name, tagline := "", ""
		for _, span := range descendantElements(link, "span") {
			value := strings.TrimSpace(nodeText(span))
			if strings.HasPrefix(value, "#") {
				tagline = strings.TrimSpace(strings.TrimPrefix(value, "#"))
			} else if name == "" && value != "" {
				name = value
			}
		}
		if name != "" && tagline != "" {
			return name, tagline
		}

		// The visible spans are the preferred source, but the semantic summoner
		// link keeps the parser useful if OP.GG changes the row wrappers.
		decoded, err := url.PathUnescape(strings.TrimPrefix(href, summonerPath))
		if err != nil {
			continue
		}
		separator := strings.LastIndex(decoded, "-")
		if separator > 0 && separator < len(decoded)-1 {
			return decoded[:separator], decoded[separator+1:]
		}
	}
	return "", ""
}

func opggLeaderboardTier(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	tier := ""
	for _, candidate := range []struct {
		needles []string
		value   string
	}{
		{[]string{"最强王者", "challenger"}, "challenger"},
		{[]string{"傲世宗师", "宗师", "grandmaster"}, "grandmaster"},
		{[]string{"超凡大师", "大师", "master"}, "master"},
		{[]string{"钻石", "diamond"}, "diamond"},
		{[]string{"翡翠", "emerald"}, "emerald"},
		{[]string{"铂金", "platinum"}, "platinum"},
		{[]string{"黄金", "gold"}, "gold"},
		{[]string{"白银", "silver"}, "silver"},
		{[]string{"青铜", "bronze"}, "bronze"},
		{[]string{"黑铁", "iron"}, "iron"},
	} {
		for _, needle := range candidate.needles {
			if strings.Contains(value, needle) {
				tier = candidate.value
				break
			}
		}
		if tier != "" {
			break
		}
	}
	if tier == "" {
		return ""
	}
	division := int(firstNumber(value))
	if division >= 1 && division <= 4 && tier != "master" && tier != "grandmaster" && tier != "challenger" {
		return tier + " " + strconv.Itoa(division)
	}
	return tier
}

func opggLeaderboardWinRate(cell *xhtml.Node) float64 {
	for _, span := range descendantElements(cell, "span") {
		value := strings.TrimSpace(nodeText(span))
		if strings.Contains(value, "%") {
			return firstNumber(value)
		}
	}
	return 0
}

func parseOPGGLeaderboardTable(data []byte) []championTopPlayer {
	document, err := xhtml.Parse(strings.NewReader(string(data)))
	if err != nil {
		return nil
	}
	result := make([]championTopPlayer, 0, 5)
	for _, table := range descendantElements(document, "table") {
		if caption := firstDescendant(table, "caption"); caption == nil || strings.TrimSpace(nodeText(caption)) != "Champion Table" {
			continue
		}
		tbody := firstDescendant(table, "tbody")
		for _, row := range directElements(tbody, "tr") {
			cells := directElements(row, "td")
			if len(cells) < 7 {
				continue
			}
			rank, rankErr := strconv.Atoi(strings.TrimSpace(nodeText(cells[0])))
			name, tagline := opggLeaderboardRiotID(cells[1])
			if rankErr != nil || rank <= 0 || name == "" {
				continue
			}
			player := championTopPlayer{
				Rank: rank, Name: name, Tagline: tagline,
				Tier: opggLeaderboardTier(nodeText(cells[2])), LP: strings.TrimSpace(nodeText(cells[3])),
				Games: strings.TrimSpace(nodeText(cells[5])), WinRate: opggLeaderboardWinRate(cells[6]),
			}
			if image := firstDescendant(cells[1], "img"); image != nil {
				if parsed, parseErr := url.Parse(attribute(image, "src")); parseErr == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), opggAssetHost) && strings.HasPrefix(parsed.Path, "/meta/images/") {
					player.IconSource, player.IconPath = "opgg", parsed.Path
				}
			}
			result = append(result, player)
			if len(result) == 5 {
				return result
			}
		}
	}
	return result
}

// loadTopPlayers 从 OP.GG 英雄专家榜读取该英雄场次最多的玩家（韩服，
// 钻二以上样本），失败时返回空列表，不影响详情主体。
func (p *championProvider) loadTopPlayers(ctx context.Context, champion string) []championTopPlayer {
	return p.loadTopPlayersForPosition(ctx, champion, "")
}

func (p *championProvider) loadTopPlayersForPosition(ctx context.Context, champion, position string) []championTopPlayer {
	slug := strings.ToLower(strings.TrimSpace(champion))
	pos := strings.ToLower(strings.TrimSpace(position))
	// OP.GG leaderboard URL 本身不带版本号，singleflight 去重键只用 slug|pos，
	// 防止冷启动期间 /versions 晚到导致预热与主链路键漂移而重复下载 791KB HTML。
	flightKey := slug + "|" + pos
	for {
		now := p.now()
		version, _ := p.cachedOPGGVersionWithKnown("ranked")
		cacheKey := flightKey + "|" + version
		p.topPlayersMu.Lock()
		if entry, ok := p.topPlayersCache[cacheKey]; ok && now.Before(entry.expiresAt) {
			rows := cloneChampionTopPlayers(entry.rows)
			p.topPlayersMu.Unlock()
			return rows
		}
		if flight := p.topPlayersFlights[flightKey]; flight != nil {
			done := flight.done
			p.topPlayersMu.Unlock()
			select {
			case <-done:
				if flight.canceled && ctx.Err() == nil {
					continue
				}
				return cloneChampionTopPlayers(flight.rows)
			case <-ctx.Done():
				return nil
			}
		}
		if p.topPlayersFlights == nil {
			p.topPlayersFlights = make(map[string]*topPlayersFlight)
		}
		flight := &topPlayersFlight{done: make(chan struct{})}
		p.topPlayersFlights[flightKey] = flight
		p.topPlayersMu.Unlock()

		var result []championTopPlayer
		var fetchErr error
		func() {
			defer func() {
				// 写缓存时再读取最新 OP.GG 版本绑定版本键，并在 topPlayersMu 外读 p.mu 避免锁序问题。
				finishedVersion, knownVersion := p.cachedOPGGVersionWithKnown("ranked")
				finishedAt := p.now()
				p.topPlayersMu.Lock()
				flight.rows = cloneChampionTopPlayers(result)
				flight.canceled = isCancellation(fetchErr)
				if len(result) > 0 {
					if p.topPlayersCache == nil {
						p.topPlayersCache = make(map[string]topPlayersCacheEntry)
					}
					ttl := topPlayersCacheTTL
					if !knownVersion {
						ttl = topPlayersUnknownVersionTTL
					}
					writeKey := flightKey + "|" + finishedVersion
					p.topPlayersCache[writeKey] = topPlayersCacheEntry{
						rows:      cloneChampionTopPlayers(result),
						expiresAt: finishedAt.Add(ttl),
					}
					pruneTTLCache(p.topPlayersCache, finishedAt, 128, func(v topPlayersCacheEntry) time.Time { return v.expiresAt })
				}
				if p.topPlayersFlights[flightKey] == flight {
					delete(p.topPlayersFlights, flightKey)
				}
				close(flight.done)
				p.topPlayersMu.Unlock()
			}()
			query := url.Values{"region": {"kr"}}
			if position != "" {
				query.Set("position", position)
			}
			var data []byte
			data, fetchErr = p.fetch(ctx, opggPageHost, "/zh-cn/lol/leaderboards/champions/"+champion, query, championHTMLMax, "text/html,application/xhtml+xml")
			if fetchErr != nil {
				return
			}
			result = parseOPGGLeaderboardTable(data)
			source := "html-table"
			if len(result) == 0 {
				result = parseOPGGLeaderboardFlight(data)
				source = "next-flight"
			}
			if p.diag != nil {
				p.diag(map[string]any{"event": "load_top_players_shape", "champion": champion, "parsed": len(result), "source": source})
			}
		}()
		return cloneChampionTopPlayers(result)
	}
}

// reportStructuredDrift records structured-API failures in the local
// diagnostics log so schema drift is visible instead of silently degrading to
// the HTML fallback. Entries are throttled per champion+mode to avoid spam.
func (p *championProvider) reportStructuredDrift(mode, champion string, err error) {
	if p.diag == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	key := mode + "|" + champion
	now := time.Now()
	p.mu.Lock()
	if p.diagLast == nil {
		p.diagLast = make(map[string]time.Time)
	}
	if last, ok := p.diagLast[key]; ok && now.Sub(last) < 30*time.Minute {
		p.mu.Unlock()
		return
	}
	p.diagLast[key] = now
	p.mu.Unlock()
	p.diag(map[string]any{"event": "champion_structured_fallback", "mode": mode, "error_kind": championProviderErrorKind(err)})
}

func (p *championProvider) resolveChampionID(ctx context.Context, champion string) (int, championMetadata, error) {
	lookup := strings.ToLower(strings.TrimSpace(champion))
	if numericID, err := strconv.Atoi(lookup); err == nil && numericID > 0 && numericID <= 10000 {
		p.mu.Lock()
		metadata := p.championMeta[numericID]
		p.mu.Unlock()
		return numericID, metadata, nil
	}
	p.mu.Lock()
	id, metadata := p.championIDs[lookup], championMetadata{}
	if id > 0 {
		metadata = p.championMeta[id]
	}
	p.mu.Unlock()
	if id == 0 {
		if _, err := p.loadCatalog(ctx); err != nil {
			return 0, championMetadata{}, err
		}
		p.mu.Lock()
		id, metadata = p.championIDs[lookup], p.championMeta[p.championIDs[lookup]]
		p.mu.Unlock()
	}
	if id <= 0 {
		return 0, championMetadata{}, errors.New("unknown champion")
	}
	return id, metadata, nil
}

func (p *championProvider) championMetadataByID(ctx context.Context, championID int) (championMetadata, error) {
	if championID <= 0 {
		return championMetadata{}, errors.New("unknown champion")
	}
	p.mu.Lock()
	metadata := p.championMeta[championID]
	p.mu.Unlock()
	if metadata.ID == 0 {
		if _, err := p.loadCatalog(ctx); err != nil {
			return championMetadata{}, err
		}
		p.mu.Lock()
		metadata = p.championMeta[championID]
		p.mu.Unlock()
	}
	if metadata.ID == 0 || strings.TrimSpace(metadata.Slug) == "" {
		return championMetadata{}, errors.New("unknown champion")
	}
	return metadata, nil
}

func (p *championProvider) loadStructuredDetail(ctx context.Context, mode, champion, position, tier string) (championDetailResponse, error) {
	return p.loadStructuredDetailWithCounters(ctx, mode, champion, position, tier, nil)
}

func (p *championProvider) fetchStructuredDetail(ctx context.Context, mode string, id int, spec opggModeSpec, requestPath string, query url.Values, position, tier string) (opggStructuredDetail, time.Time, error) {
	var payload opggStructuredDetail
	query, version, err := p.applyOPGGRequestVersion(ctx, spec, query)
	if err != nil {
		return payload, time.Time{}, err
	}
	key := opggDetailCacheKey(mode, spec.Region, id, spec.requestPosition(position), tier, version)
	var data []byte
	var fetchedAt time.Time
	if mode == "arena" {
		data, fetchedAt, err = p.fetchArenaWithMetadata(ctx, opggChampionHost, requestPath, query, key)
	} else {
		data, fetchedAt, err = p.fetchWithMetadataCacheKey(ctx, opggChampionHost, requestPath, query, championJSONMax, "application/json", key)
	}
	if err == nil && (json.Unmarshal(data, &payload) != nil || payload.Data.Summary.ID != id) {
		return opggStructuredDetail{}, fetchedAt, errors.New("OP.GG champion detail response changed")
	}
	return payload, fetchedAt, err
}

func structuredChampionPositions(payload opggStructuredDetail) []championPositionOption {
	positions := make([]championPositionOption, 0, len(payload.Data.Summary.Positions))
	for _, raw := range payload.Data.Summary.Positions {
		positionName := normalizeQQ101Position(raw.Name)
		upstreamName, ok := championPositionNames[positionName]
		if !ok || upstreamName == "" {
			continue
		}
		tierValue, rankValue := opggTierRank(raw.Stats)
		roleRate := fractionToPercent(raw.Stats.RoleRate)
		if roleRate == 0 && raw.Stats.Play > 0 && payload.Data.Summary.AverageStats.Play > 0 {
			roleRate = percentOf(raw.Stats.Play, payload.Data.Summary.AverageStats.Play)
		}
		positions = append(positions, championPositionOption{
			Position: positionName,
			WinRate:  fractionToPercent(raw.Stats.WinRate),
			PickRate: fractionToPercent(raw.Stats.PickRate),
			BanRate:  fractionToPercent(raw.Stats.BanRate),
			RoleRate: roleRate,
			Play:     raw.Stats.Play,
			Tier:     tierValue,
			Grade:    normalizeChampionGrade("opgg", tierValue, ""),
			Rank:     rankValue,
		})
	}
	return positions
}

// Warm the same Data Dragon entries used by detail decoration while
// OP.GG and QQ101 are determining the lane.
func (p *championProvider) warmRecommendationAssets(ctx context.Context, champion string) {
	if p.cache == nil {
		return
	}
	budget := p.ddragonWarmTimeout()
	go func() {
		defer recoverPanic("champions_structured.warmRecommendationAssets.static")
		warmCtx, cancel := context.WithTimeout(withDDragonBackgroundWarm(context.WithoutCancel(ctx)), budget)
		defer cancel()
		_, _ = p.loadStaticDescriptions(warmCtx)
	}()
	go func() {
		defer recoverPanic("champions_structured.warmRecommendationAssets.abilities")
		warmCtx, cancel := context.WithTimeout(withDDragonBackgroundWarm(context.WithoutCancel(ctx)), budget)
		defer cancel()
		_, _ = p.loadChampionAbilityDescriptions(warmCtx, champion)
	}()
}

// canFastReturnQQ101Positions 判断先到的 QQ101 分路是否足以直接用于对局首屏：
// 1. 仅存在单一有效分路（如剑姬 top），不存在分路歧义，立即放行不等 OP.GG mid；
// 2. 调用方已有明确请求分路且 QQ101 已确认该分路有效，同样直接放行。
func canFastReturnQQ101Positions(requestedPosition string, rows []championPositionOption) bool {
	validCount := 0
	requestedMatched := false
	reqNorm := strings.ToLower(strings.TrimSpace(requestedPosition))
	for _, option := range rows {
		candidate := strings.ToLower(strings.TrimSpace(option.Position))
		if upstream, ok := championPositionNames[candidate]; !ok || upstream == "" {
			continue
		}
		validCount++
		if reqNorm != "" && candidate == reqNorm {
			requestedMatched = true
		}
	}
	return validCount == 1 || requestedMatched
}

func (p *championProvider) loadRecommendationPositions(ctx context.Context, championID int, requestedPosition, tier string, onOfficialPositions func([]championPositionOption)) ([]championPositionOption, error) {
	started := time.Now()
	position := firstNonEmpty(requestedPosition, "mid")
	parallel := p.featureGates.enabled(featureGateQQ101)
	resolvedSource := "opgg"
	defer func() {
		if p.diag != nil {
			p.diag(map[string]any{"event": "recommendation_position_load", "champion_id": championID, "position": position, "tier": tier, "parallel": parallel, "source": resolvedSource, "duration_ms": time.Since(started).Milliseconds()})
		}
	}()
	spec, path, query, err := opggDetailRequest("ranked", championID, position, tier)
	if err != nil {
		return nil, err
	}
	if !parallel {
		payload, _, fetchErr := p.fetchStructuredDetail(ctx, "ranked", championID, spec, path, query, position, tier)
		if fetchErr != nil && tier != championCounterFallbackTier && ctx.Err() == nil {
			query.Set("tier", championCounterFallbackTier)
			payload, _, fetchErr = p.fetchStructuredDetail(ctx, "ranked", championID, spec, path, query, position, championCounterFallbackTier)
		}
		if fetchErr != nil {
			return nil, fetchErr
		}
		return structuredChampionPositions(payload), ctx.Err()
	}

	budget := p.qq101Wait
	if budget <= 0 {
		budget = qq101DetailWait
	}
	officialCtx, cancelOfficial := context.WithTimeout(ctx, budget)
	defer cancelOfficial()
	type qqPosResult struct {
		rows []championPositionOption
		err  error
	}
	qqCh := make(chan qqPosResult, 1)
	go func() {
		defer recoverPanic("champions_structured.loadRecommendationPositions.qq101")
		rows, _, loadErr := p.loadQQ101Positions(officialCtx, championID, tier)
		if loadErr == nil && len(rows) > 0 && onOfficialPositions != nil && officialCtx.Err() == nil {
			onOfficialPositions(rows)
		}
		qqCh <- qqPosResult{rows: rows, err: loadErr}
	}()

	opggCtx, cancelOPGG := context.WithCancel(ctx)
	defer cancelOPGG()
	type opggPosResult struct {
		positions []championPositionOption
		err       error
	}
	opggCh := make(chan opggPosResult, 1)
	go func() {
		defer recoverPanic("champions_structured.loadRecommendationPositions.opgg")
		q := make(url.Values, len(query))
		for k, v := range query {
			q[k] = append([]string(nil), v...)
		}
		payload, _, fetchErr := p.fetchStructuredDetail(opggCtx, "ranked", championID, spec, path, q, position, tier)
		if fetchErr != nil && tier != championCounterFallbackTier && opggCtx.Err() == nil {
			q.Set("tier", championCounterFallbackTier)
			payload, _, fetchErr = p.fetchStructuredDetail(opggCtx, "ranked", championID, spec, path, q, position, championCounterFallbackTier)
		}
		if fetchErr != nil {
			opggCh <- opggPosResult{err: fetchErr}
			return
		}
		opggCh <- opggPosResult{positions: structuredChampionPositions(payload)}
	}()

	select {
	case qqRes := <-qqCh:
		if qqRes.err == nil && len(qqRes.rows) > 0 {
			if canFastReturnQQ101Positions(requestedPosition, qqRes.rows) {
				// QQ101 单分路（或请求分路已命中）先到：立即用于首屏，不等待 OP.GG mid 链路。
				cancelOPGG()
				resolvedSource = "qq101-fast"
				return qqRes.rows, ctx.Err()
			}
			// 多分路先到时，给 OP.GG 留有界软等待窗口以合并主次分路；超时或 OP.GG 失败则直接采信 QQ101。
			timer := time.NewTimer(p.livePositionSoftWaitBudget())
			defer timer.Stop()
			select {
			case opggRes := <-opggCh:
				if opggRes.err == nil && len(opggRes.positions) > 0 {
					resolvedSource = "opgg+qq101"
					return mergeQQ101PositionShares(opggRes.positions, qqRes.rows), ctx.Err()
				}
				resolvedSource = "qq101-fallback"
				return qqRes.rows, ctx.Err()
			case <-timer.C:
				cancelOPGG()
				resolvedSource = "qq101-soft-timeout"
				return qqRes.rows, ctx.Err()
			case <-ctx.Done():
				cancelOPGG()
				return nil, ctx.Err()
			}
		}
		// QQ101 失败或无有效分路，回落等待 OP.GG。
		select {
		case opggRes := <-opggCh:
			if opggRes.err != nil {
				return nil, opggRes.err
			}
			return opggRes.positions, ctx.Err()
		case <-ctx.Done():
			cancelOPGG()
			return nil, ctx.Err()
		}

	case opggRes := <-opggCh:
		if opggRes.err != nil {
			// OP.GG 先失败时，若 QQ101 在其预算内返回有效分路，仍可兜底放行。
			select {
			case qqRes := <-qqCh:
				if qqRes.err == nil && len(qqRes.rows) > 0 {
					resolvedSource = "qq101-fallback"
					return qqRes.rows, ctx.Err()
				}
			case <-officialCtx.Done():
				select {
				case qqRes := <-qqCh:
					if qqRes.err == nil && len(qqRes.rows) > 0 {
						resolvedSource = "qq101-fallback"
						return qqRes.rows, ctx.Err()
					}
				default:
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, opggRes.err
		}
		positions := opggRes.positions
		select {
		case qqRes := <-qqCh:
			if qqRes.err == nil && len(qqRes.rows) > 0 {
				positions = mergeQQ101PositionShares(positions, qqRes.rows)
				resolvedSource = "opgg+qq101"
			}
		case <-officialCtx.Done():
			select {
			case qqRes := <-qqCh:
				if qqRes.err == nil && len(qqRes.rows) > 0 {
					positions = mergeQQ101PositionShares(positions, qqRes.rows)
					resolvedSource = "opgg+qq101"
				}
			default:
			}
		}
		return positions, ctx.Err()

	case <-ctx.Done():
		cancelOPGG()
		return nil, ctx.Err()
	}
}

// lookupStaleStructuredDetail 零阻塞检查底层缓存是否存在同英雄同分路的 OP.GG 详情（含过期但仍在 staleFor 内的旧数据），
// 供对局详情软超时时优先兜底使用。
func (p *championProvider) lookupStaleStructuredDetail(mode string, id int, spec opggModeSpec, position, tier string) (opggStructuredDetail, time.Time, bool) {
	if p == nil || p.cache == nil {
		return opggStructuredDetail{}, time.Time{}, false
	}
	requestPosition := spec.requestPosition(position)
	candidates := make([]string, 0, 2)
	if ver, known := p.cachedOPGGVersionWithKnown(mode); known && ver != "" {
		candidates = append(candidates, ver)
	}
	if patch := strings.TrimSpace(p.currentPatch()); patch != "" {
		candidates = append(candidates, "fallback-"+patch)
	}
	for _, ver := range candidates {
		key := opggDetailCacheKey(mode, spec.Region, id, requestPosition, tier, ver)
		data, fetchedAt, _, ok := p.cache.lookupReadyOrStale(key)
		if !ok || len(data) == 0 {
			continue
		}
		var payload opggStructuredDetail
		if json.Unmarshal(data, &payload) == nil && payload.Data.Summary.ID == id {
			return payload, fetchedAt, true
		}
	}
	return opggStructuredDetail{}, time.Time{}, false
}

// buildQQ101LiveFallbackResponse 在 OP.GG 主详情超过软超时预算时，使用已就绪的 QQ101 数据
// （分路统计、召唤师技能、4/5/6件套及可选核心装/鞋子/出门装/符文）组装对局首屏响应，
// 后续 OP.GG 详情到达后由 supplement=1 增量升级覆盖。
func (p *championProvider) buildQQ101LiveFallbackResponse(
	ctx context.Context,
	mode string,
	spec opggModeSpec,
	champion string,
	position, tier string,
	qqPositions *qq101PositionsResult,
	qqBuild *qq101BuildResult,
	qqSpells []championMetricRow,
	qqRunes []championRunePage,
	pending bool,
) (championDetailResponse, bool) {
	requestPosition := spec.requestPosition(position)
	normPos := strings.ToLower(strings.TrimSpace(requestPosition))
	currentVersion := p.currentPatch()
	patch := ""
	if qqBuild != nil && qqBuild.patch != "" {
		patch = qqBuild.patch
	} else if qqPositions != nil && qqPositions.patch != "" {
		patch = qqPositions.patch
	}
	response := championDetailResponse{
		Mode:                mode,
		Region:              spec.Region,
		Tier:                tier,
		Position:            normPos,
		Patch:               patch,
		CurrentPatch:        currentVersion,
		IsStale:             patch != "" && opggPatchIsStale(currentVersion, patch),
		Source:              "QQ101 live fallback",
		FetchedAt:           p.now(),
		EntertainmentSample: spec.HasAugments,
		DetailsPending:      pending,
	}
	if qqPositions != nil && qqPositions.err == nil && len(qqPositions.positions) > 0 {
		response.Positions = append([]championPositionOption(nil), qqPositions.positions...)
		response.PositionsSource = "QQ101"
		for _, opt := range qqPositions.positions {
			if strings.EqualFold(opt.Position, normPos) {
				response.Stats = championDetailStats{
					WinRate:  opt.WinRate,
					PickRate: opt.PickRate,
					BanRate:  opt.BanRate,
				}
				if opt.Tier > 0 {
					tierVal := opt.Tier
					response.Stats.Tier = &tierVal
					response.Stats.Grade = normalizeChampionGrade("opgg", tierVal, "")
				}
				break
			}
		}
	}
	if len(qqRunes) > 0 {
		response.Runes = cloneChampionRunePages(qqRunes)
	}
	if len(qqSpells) > 0 {
		response.Build.SummonerSpells = cloneChampionMetricRows(qqSpells)
	}
	if qqBuild != nil && qqBuild.err == nil {
		if len(qqBuild.fallback.starter) > 0 {
			response.Build.StarterItems = cloneChampionMetricRows(qqBuild.fallback.starter)
		}
		if len(qqBuild.fallback.boots) > 0 {
			response.Build.Boots = cloneChampionMetricRows(qqBuild.fallback.boots)
		}
		if len(qqBuild.fallback.core) > 0 {
			response.Build.CoreItems = cloneChampionMetricRows(qqBuild.fallback.core)
		}
		depths := qqBuild.depths
		if len(depths) == 0 {
			depths = qqBuild.fallback.depths
		}
		if itemDepthRowsAvailable(depths) {
			applyChampionItemDepths(&response.Build, depths)
			response.Build.ItemSource = "QQ101"
			response.Build.ItemWindow = strings.TrimSpace("国服 " + patch)
			response.Build.ItemChainStatus = "ready"
		}
	}
	if response.Build.ItemChainStatus == "" {
		if pending {
			response.Build.ItemChainStatus = "pending"
		} else {
			response.Build.ItemChainStatus = "unavailable"
		}
	}
	usable := len(response.Runes) > 0 ||
		len(response.Build.CoreItems) > 0 ||
		len(response.Build.Boots) > 0 ||
		len(response.Build.StarterItems) > 0 ||
		len(response.Build.SummonerSpells) > 0 ||
		len(response.Build.FourthItems) > 0 ||
		len(response.Build.FifthItems) > 0 ||
		len(response.Build.SixthItems) > 0 ||
		response.Stats.WinRate > 0
	if !usable {
		return championDetailResponse{}, false
	}
	// 首屏兜底仅使用已缓存的 Data Dragon 静态表快照，绝不因冷启动 static 为空同步阻塞等待 ddragon。
	p.decorateDetailAssetsCachedOnly(champion, &response)
	return response, true
}

func (p *championProvider) loadStructuredDetailWithCounters(ctx context.Context, mode, champion, position, tier string, onPatch func(string)) (championDetailResponse, error) {
	mode = normalizeInternalChampionMode(mode)
	id, metadata, err := p.resolveChampionID(ctx, champion)
	if err != nil {
		return championDetailResponse{}, err
	}
	if strings.TrimSpace(metadata.Slug) != "" {
		champion = metadata.Slug
	}
	isLive := ctx.Value(liveRecommendationLoadKey{}) != nil
	isSupplement := isLive && ctx.Value(liveRecommendationSupplementKey{}) != nil
	softWait := p.liveSoftWaitBudget()
	enrichKey := liveRecommendationEnrichmentKey(mode, champion, position, tier)
	var existingEnrich *liveRecommendationEnrichment
	if isLive {
		existingEnrich = p.getLiveEnrichment(enrichKey)
	}
	type arenaAggregateResult struct {
		aggregate yourGGArenaAggregateResponse
		items     []gameplayItem
		fetchedAt time.Time
		err       error
	}
	var arenaAggregateReady chan arenaAggregateResult
	if mode == "arena" {
		ready := make(chan arenaAggregateResult, 1)
		arenaAggregateReady = ready
		go func() {
			defer recoverPanic("champions_structured.loadStructuredDetail.1")
			defer close(ready)

			aggregate, items, fetchedAt, loadErr := p.loadArenaChampionAggregate(ctx, id)
			ready <- arenaAggregateResult{aggregate, items, fetchedAt, loadErr}
		}()
	}
	if mode == "ranked" && !isSupplement {
		p.startQQ101Probe(ctx, champion, id, tier, position)
	}
	var qq101PositionsC chan qq101PositionsResult
	var qq101PositionsRawCh chan qq101PositionsResult
	var qq101BuildC chan qq101BuildResult
	var qq101BuildRawCh chan qq101BuildResult
	var cancelQQ101 context.CancelFunc
	var cancelQQ101Positions context.CancelFunc
	var cancelQQ101Build context.CancelFunc
	var qq101BGManaged bool
	var qq101PositionsKeepAlive bool
	var qq101BuildKeepAlive bool
	var qq101Deadline time.Time
	var cachedQQ101Positions *qq101PositionsResult
	var cachedQQ101Build *qq101BuildResult
	var qq101PositionsInFlight, qq101BuildInFlight bool
	if mode == "ranked" && p.featureGates.enabled(featureGateQQ101) {
		waitBudget := p.qq101Wait
		if waitBudget <= 0 {
			waitBudget = qq101DetailWait
		}
		qq101Deadline = time.Now().Add(waitBudget)
		if isLive {
			if positions, patch, ok := existingEnrich.completedQQ101Positions(); ok {
				cachedQQ101Positions = &qq101PositionsResult{positions: positions, patch: patch}
			} else if existingEnrich.isQQ101PositionsPending() {
				qq101PositionsInFlight = true
			}
			if depths, patch, ok := existingEnrich.completedQQ101Build(); ok {
				fallback, _, _, _ := existingEnrich.completedQQ101Fallback()
				cachedQQ101Build = &qq101BuildResult{depths: depths, fallback: fallback, patch: patch}
			} else if existingEnrich.isQQ101BuildPending() {
				qq101BuildInFlight = true
			} else if isSupplement {
				if failedErr, ok := existingEnrich.hasRecentFailedQQ101Build(p.now()); ok {
					cachedQQ101Build = &qq101BuildResult{err: failedErr}
				}
			}
		}
		needPositions := cachedQQ101Positions == nil && !qq101PositionsInFlight
		needBuild := cachedQQ101Build == nil && !qq101BuildInFlight
		if needPositions || needBuild {
			var qq101PositionsCtx, qq101BuildCtx context.Context
			if isLive {
				bgBudget := waitBudget
				if liveEnrichmentBGTimeout > bgBudget {
					bgBudget = liveEnrichmentBGTimeout
				}
				rootCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bgBudget)
				cancelQQ101 = cancel
				qq101BGManaged = true
				// 为 qq101Positions 与 qq101Build 拆分独立子 context：
				// 当 OP.GG 深度已就绪而仅需后台保活 qq101Positions 时，可及时取消无用的 qq101Build。
				if needPositions {
					qq101PositionsCtx, cancelQQ101Positions = context.WithCancel(rootCtx)
				}
				if needBuild {
					qq101BuildCtx, cancelQQ101Build = context.WithCancel(rootCtx)
				}
				defer func() {
					if !qq101PositionsKeepAlive && cancelQQ101Positions != nil {
						cancelQQ101Positions()
					}
					if !qq101BuildKeepAlive && cancelQQ101Build != nil {
						cancelQQ101Build()
					}
					if !qq101PositionsKeepAlive && !qq101BuildKeepAlive && cancelQQ101 != nil {
						cancelQQ101()
					}
				}()
			} else {
				qq101Ctx, cancel := context.WithDeadline(ctx, qq101Deadline)
				cancelQQ101 = cancel
				qq101PositionsCtx = qq101Ctx
				qq101BuildCtx = qq101Ctx
				defer cancel()
			}
			// P2-1（R120）：闭包必须捕获局部通道变量。原来两个 goroutine 直接引用外层的
			// qq101PositionsC / qq101BuildC，而父协程收完结果或预算超时后会把这两个变量
			// 置为 nil（见下面 select 的 timer.C 分支），后果有两层：① `-race` 报置空处与
			// 发送处的数据竞争；② 晚到的 goroutine 读到 nil 通道，向 nil 通道发送会永久
			// 阻塞，goroutine 泄漏且结果丢失。这里先建好带缓冲（cap 1）的局部通道再启动，
			// 发送永远不需要接收方在场；父侧的置空只作用于它自己的等待状态，两边不共享变量。
			var bgWG sync.WaitGroup
			if needPositions {
				positionsCh := make(chan qq101PositionsResult, 1)
				qq101PositionsC = positionsCh
				qq101PositionsRawCh = positionsCh
				posCtx := qq101PositionsCtx
				cancelPos := cancelQQ101Positions
				bgWG.Add(1)
				go func() {
					defer recoverPanic("champions_structured.loadStructuredDetail.2")
					defer bgWG.Done()
					if cancelPos != nil {
						defer cancelPos()
					}
					defer close(positionsCh)

					positions, patch, loadErr := p.loadQQ101Positions(posCtx, id, tier)
					positionsCh <- qq101PositionsResult{positions: positions, patch: patch, err: loadErr}
				}()
			}
			if needBuild {
				buildCh := make(chan qq101BuildResult, 1)
				qq101BuildC = buildCh
				qq101BuildRawCh = buildCh
				buildCtx := qq101BuildCtx
				cancelBuild := cancelQQ101Build
				bgWG.Add(1)
				go func() {
					defer recoverPanic("champions_structured.loadStructuredDetail.3")
					defer bgWG.Done()
					if cancelBuild != nil {
						defer cancelBuild()
					}
					defer close(buildCh)

					fallbackBuild, patch, loadErr := p.loadQQ101FallbackBuild(buildCtx, id, tier, position)
					depths := fallbackBuild.depths
					if loadErr == nil && len(depths[4])+len(depths[5])+len(depths[6]) == 0 && len(fallbackBuild.core)+len(fallbackBuild.boots)+len(fallbackBuild.starter) == 0 {
						loadErr = errors.New("QQ101 build response is empty")
					}
					buildCh <- qq101BuildResult{depths: depths, fallback: fallbackBuild, patch: patch, err: loadErr}
				}()
			}
			if qq101BGManaged {
				go func() {
					defer recoverPanic("champions_structured.loadStructuredDetail.qq101Cleanup")
					bgWG.Wait()
					cancelQQ101()
				}()
			}
		}
	}
	spec, requestPath, query, err := opggDetailRequest(mode, id, position, tier)
	if err != nil {
		return championDetailResponse{}, err
	}
	var payload opggStructuredDetail
	var fetchedAt time.Time
	var opggErr error
	var detailStalePending bool
	if isLive && mode == "ranked" {
		// 对局快显路径（isLive && ranked）：给 OP.GG 主详情加有界软超时（约 1.6s）。
		// 超时先用旧 OP.GG 缓存或已就绪的 QQ101 结果出首屏并后台保活 OP.GG 请求，
		// 详情到达后由 supplement=1 平滑升级；失败态仅保留 15s 短只读收敛窗，不做长期负缓存。
		tryQQ101Fallback := func(pending bool, preSpells []championMetricRow, preRunes []championRunePage, extraWait time.Duration) (championDetailResponse, *qq101PositionsResult, *qq101BuildResult, []championMetricRow, []championRunePage, bool) {
			posRes := cachedQQ101Positions
			buildRes := cachedQQ101Build
			if posRes == nil && qq101PositionsC != nil {
				select {
				case v, ok := <-qq101PositionsC:
					if ok {
						posRes = &v
					}
					qq101PositionsC = nil
				default:
				}
			}
			if buildRes == nil && qq101BuildC != nil {
				select {
				case v, ok := <-qq101BuildC:
					if ok {
						buildRes = &v
					}
					qq101BuildC = nil
				default:
				}
			}
			if extraWait > 0 && ((posRes == nil && qq101PositionsC != nil) || (buildRes == nil && qq101BuildC != nil)) {
				waitTimer := time.NewTimer(extraWait)
				for (posRes == nil && qq101PositionsC != nil) || (buildRes == nil && qq101BuildC != nil) {
					select {
					case v, ok := <-qq101PositionsC:
						if ok {
							posRes = &v
						}
						qq101PositionsC = nil
					case v, ok := <-qq101BuildC:
						if ok {
							buildRes = &v
						}
						qq101BuildC = nil
					case <-waitTimer.C:
						goto doneQQWait
					case <-ctx.Done():
						waitTimer.Stop()
						return championDetailResponse{}, nil, nil, nil, nil, false
					}
				}
			doneQQWait:
				waitTimer.Stop()
			}
			spells, runes := preSpells, preRunes
			if existingEnrich != nil {
				savedFallback, savedSpells, savedRunes, savedPatch := existingEnrich.completedQQ101Fallback()
				if buildRes == nil && (itemDepthRowsAvailable(savedFallback.depths) || len(savedFallback.core) > 0 || len(savedFallback.boots) > 0 || len(savedFallback.starter) > 0) {
					buildRes = &qq101BuildResult{depths: savedFallback.depths, fallback: savedFallback, patch: savedPatch}
				}
				if len(spells) == 0 {
					spells = savedSpells
				}
				if len(runes) == 0 {
					runes = savedRunes
				}
			}
			resp, ok := p.buildQQ101LiveFallbackResponse(ctx, mode, spec, champion, position, tier, posRes, buildRes, spells, runes, pending)
			return resp, posRes, buildRes, spells, runes, ok
		}
		persistQQ101Fallback := func(target *liveRecommendationEnrichment, posRes *qq101PositionsResult, buildRes *qq101BuildResult, spells []championMetricRow, runes []championRunePage) {
			if target == nil {
				return
			}
			if posRes != nil && posRes.err == nil && len(posRes.positions) > 0 {
				target.storeQQ101Positions(posRes.positions, posRes.patch, nil, p.now())
			}
			if buildRes != nil && buildRes.err == nil {
				target.storeQQ101Fallback(buildRes.fallback, spells, runes, buildRes.patch, p.now())
			} else if len(spells) > 0 || len(runes) > 0 {
				patch := ""
				if posRes != nil {
					patch = posRes.patch
				}
				target.storeQQ101Fallback(qq101FallbackBuild{}, spells, runes, patch, p.now())
			}
		}

		if cachedPayload, cachedFetchedAt, ok := existingEnrich.completedDetail(); ok {
			payload, fetchedAt = cachedPayload, cachedFetchedAt
		} else if existingEnrich.isDetailPending() {
			// 上一轮首屏挂入后台的 OP.GG 主详情仍在途：绝不重发，优先复用旧 OP.GG 或 QQ101 返回 pending。
			if stalePayload, staleFetchedAt, ok := p.lookupStaleStructuredDetail(mode, id, spec, position, tier); ok {
				payload, fetchedAt, detailStalePending = stalePayload, staleFetchedAt, true
			} else if fallbackResp, posRes, buildRes, spells, runes, ok := tryQQ101Fallback(true, nil, nil, 80*time.Millisecond); ok {
				persistQQ101Fallback(existingEnrich, posRes, buildRes, spells, runes)
				return fallbackResp, nil
			} else {
				// 既无旧 OP.GG 也无 QQ101 数据，退回普通等待路径。
				payload, fetchedAt, opggErr = p.fetchStructuredDetail(ctx, mode, id, spec, requestPath, query, position, tier)
			}
		} else if isSupplement {
			if failedErr, ok := existingEnrich.hasRecentFailedDetail(p.now()); ok {
				// 非基准段位（如王者/宗师）后台详情失败时不吞错，交回 loadDetail 走既有 emerald_plus 回退；
				// 仅在基准段位（emerald_plus）收敛为 QQ101 兜底态（DetailsPending=false）。
				if tier != championCounterFallbackTier {
					return championDetailResponse{}, failedErr
				}
				// 15s 只读失败收敛窗口内：不重发失败的 OP.GG 请求，返回 QQ101 收敛态（DetailsPending=false）。
				if fallbackResp, _, _, _, _, ok := tryQQ101Fallback(false, nil, nil, 0); ok {
					return fallbackResp, nil
				}
				return championDetailResponse{}, failedErr
			}
			// 窗口到期或无失败记录：重新发起抓取。
			payload, fetchedAt, opggErr = p.fetchStructuredDetail(ctx, mode, id, spec, requestPath, query, position, tier)
			if opggErr == nil && existingEnrich != nil {
				existingEnrich.storeDetail(payload, fetchedAt, p.now())
			}
		} else {
			// 首次请求或普通请求：在有界后台上下文中启动 OP.GG 主详情抓取，前台仅等待软超时预算。
			detailStarted := time.Now()
			detailBGCtx, cancelDetailBG := context.WithTimeout(context.WithoutCancel(ctx), p.liveDetailBGTimeoutBudget())
			detailKeepAlive := false
			defer func() {
				if !detailKeepAlive && cancelDetailBG != nil {
					cancelDetailBG()
				}
			}()
			detailCh := make(chan opggDetailResult, 1)
			go func() {
				defer recoverPanic("champions_structured.loadStructuredDetail.opggSoft")
				defer close(detailCh)
				pPayload, pFetched, pErr := p.fetchStructuredDetail(detailBGCtx, mode, id, spec, requestPath, query, position, tier)
				detailCh <- opggDetailResult{payload: pPayload, fetchedAt: pFetched, err: pErr}
			}()

			detailSoftWait := p.liveDetailSoftWaitBudget()
			// 仅当 OP.GG 详情明显变慢时才提前预拉 QQ101 召唤师技能与符文，避免正常快路径多发上游请求。
			preloadDelay := detailSoftWait * 3 / 4
			if detailSoftWait > 400*time.Millisecond && detailSoftWait-preloadDelay < 250*time.Millisecond {
				preloadDelay = detailSoftWait - 250*time.Millisecond
			}
			if preloadDelay < 0 {
				preloadDelay = 0
			}
			var qqSpellsCh chan []championMetricRow
			var qqRunesCh chan []championRunePage
			var cancelQQExtra context.CancelFunc
			defer func() {
				if cancelQQExtra != nil {
					cancelQQExtra()
				}
			}()
			startQQExtra := func() {
				if !p.featureGates.enabled(featureGateQQ101) || qqSpellsCh != nil {
					return
				}
				extraCtx, cancel := context.WithTimeout(ctx, max(350*time.Millisecond, detailSoftWait-preloadDelay+150*time.Millisecond))
				cancelQQExtra = cancel
				spellsReady := make(chan []championMetricRow, 1)
				runesReady := make(chan []championRunePage, 1)
				qqSpellsCh = spellsReady
				qqRunesCh = runesReady
				go func() {
					defer recoverPanic("champions_structured.loadStructuredDetail.qqSpells")
					defer close(spellsReady)
					rows, _, loadErr := p.loadQQ101SpellRows(extraCtx, id, tier, position)
					if loadErr == nil {
						spellsReady <- rows
					} else {
						spellsReady <- nil
					}
				}()
				go func() {
					defer recoverPanic("champions_structured.loadStructuredDetail.qqRunes")
					defer close(runesReady)
					pages, _, loadErr := p.loadQQ101RunePages(extraCtx, id, tier, position)
					if loadErr == nil {
						runesReady <- pages
					} else {
						runesReady <- nil
					}
				}()
			}

			preloadTimer := time.NewTimer(preloadDelay)
			softTimer := time.NewTimer(detailSoftWait)
			preloadFired := false
			softExpired := false
			detailResolved := false
			for !detailResolved && !softExpired {
				select {
				case res, ok := <-detailCh:
					if !ok {
						opggErr = errors.New("OP.GG structured detail load panicked")
					} else {
						payload, fetchedAt, opggErr = res.payload, res.fetchedAt, res.err
					}
					detailResolved = true
				case <-preloadTimer.C:
					preloadFired = true
					startQQExtra()
				case <-softTimer.C:
					// 优先消费已在临界点到达的 OP.GG 详情。
					select {
					case res, ok := <-detailCh:
						if !ok {
							opggErr = errors.New("OP.GG structured detail load panicked")
						} else {
							payload, fetchedAt, opggErr = res.payload, res.fetchedAt, res.err
						}
						detailResolved = true
					default:
						softExpired = true
					}
				case <-ctx.Done():
					preloadTimer.Stop()
					softTimer.Stop()
					return championDetailResponse{}, ctx.Err()
				}
			}
			if !preloadFired {
				preloadTimer.Stop()
			}
			if !softExpired {
				softTimer.Stop()
			}

			collectQQExtra := func(waitBudget time.Duration) ([]championMetricRow, []championRunePage) {
				if qqSpellsCh == nil && qqRunesCh == nil {
					return nil, nil
				}
				var spells []championMetricRow
				var runes []championRunePage
				sCh, rCh := qqSpellsCh, qqRunesCh
				if waitBudget <= 0 {
					if sCh != nil {
						select {
						case spells = <-sCh:
						default:
						}
					}
					if rCh != nil {
						select {
						case runes = <-rCh:
						default:
						}
					}
					return spells, runes
				}
				t := time.NewTimer(waitBudget)
				defer t.Stop()
				for sCh != nil || rCh != nil {
					select {
					case spells = <-sCh:
						sCh = nil
					case runes = <-rCh:
						rCh = nil
					case <-t.C:
						return spells, runes
					case <-ctx.Done():
						return spells, runes
					}
				}
				return spells, runes
			}

			if detailResolved {
				if opggErr == nil && existingEnrich != nil {
					existingEnrich.storeDetail(payload, fetchedAt, p.now())
				} else if opggErr != nil && tier == championCounterFallbackTier {
					// 已在基准段位且 OP.GG 直接失败：优先用旧 OP.GG 缓存或 QQ101 首屏兜底（不写长期负缓存）。
					if stalePayload, staleFetchedAt, ok := p.lookupStaleStructuredDetail(mode, id, spec, position, tier); ok {
						payload, fetchedAt, opggErr = stalePayload, staleFetchedAt, nil
					} else {
						spells, runes := collectQQExtra(50 * time.Millisecond)
						if fallbackResp, _, _, _, _, ok := tryQQ101Fallback(false, spells, runes, 150*time.Millisecond); ok {
							return fallbackResp, nil
						}
					}
				}
			} else {
				// 软超时触发：优先使用底层旧 OP.GG 缓存，否则使用已就绪的 QQ101 结果出首屏，后台继续保活 OP.GG 详情。
				if stalePayload, staleFetchedAt, ok := p.lookupStaleStructuredDetail(mode, id, spec, position, tier); ok {
					enrichment := p.ensureLiveEnrichment(enrichKey)
					existingEnrich = enrichment
					if enrichment.trackDetail(detailCh, cancelDetailBG, p.now) {
						detailKeepAlive = true
					}
					payload, fetchedAt, opggErr, detailStalePending = stalePayload, staleFetchedAt, nil, true
					if p.diag != nil {
						p.diag(map[string]any{"event": "opgg_detail_soft_timeout_fallback", "champion": champion, "position": position, "tier": tier, "fallback": "opgg-stale", "elapsed_ms": time.Since(detailStarted).Milliseconds()})
					}
				} else {
					spells, runes := collectQQExtra(60 * time.Millisecond)
					if fallbackResp, posRes, buildRes, finalSpells, finalRunes, ok := tryQQ101Fallback(true, spells, runes, 80*time.Millisecond); ok {
						enrichment := p.ensureLiveEnrichment(enrichKey)
						existingEnrich = enrichment
						persistQQ101Fallback(enrichment, posRes, buildRes, finalSpells, finalRunes)
						if enrichment.trackDetail(detailCh, cancelDetailBG, p.now) {
							detailKeepAlive = true
						}
						if p.diag != nil {
							p.diag(map[string]any{
								"event": "opgg_detail_soft_timeout_fallback", "champion": champion, "position": position, "tier": tier,
								"fallback": "qq101", "elapsed_ms": time.Since(detailStarted).Milliseconds(),
								"has_runes": len(fallbackResp.Runes) > 0, "has_spells": len(fallbackResp.Build.SummonerSpells) > 0,
								"has_depths":    len(fallbackResp.Build.FourthItems)+len(fallbackResp.Build.FifthItems)+len(fallbackResp.Build.SixthItems) > 0,
								"has_positions": len(fallbackResp.Positions) > 0,
							})
						}
						return fallbackResp, nil
					}
					// QQ101 同样未就绪或已关闭：继续等待 OP.GG 详情完成，不返回空白响应。
					select {
					case res, ok := <-detailCh:
						if !ok {
							opggErr = errors.New("OP.GG structured detail load panicked")
						} else {
							payload, fetchedAt, opggErr = res.payload, res.fetchedAt, res.err
						}
						if opggErr == nil && existingEnrich != nil {
							existingEnrich.storeDetail(payload, fetchedAt, p.now())
						}
					case <-ctx.Done():
						return championDetailResponse{}, ctx.Err()
					}
				}
			}
		}
	} else {
		// 非对局英雄详情页（!isLive）及其他模式保持原有同步加载口径（D5）。
		payload, fetchedAt, opggErr = p.fetchStructuredDetail(ctx, mode, id, spec, requestPath, query, position, tier)
	}
	if opggErr != nil && mode != "arena" {
		return championDetailResponse{}, opggErr
	}
	requestPosition := spec.requestPosition(position)
	currentVersion := p.currentPatch()
	response := championDetailResponse{
		Mode: mode, Region: spec.Region, Tier: tier, Position: strings.ToLower(requestPosition), Patch: payload.Meta.Version,
		CurrentPatch: currentVersion, IsStale: opggPatchIsStale(currentVersion, payload.Meta.Version),
		Source: "OP.GG JSON", FetchedAt: fetchedAt, EntertainmentSample: spec.HasAugments,
		DetailsPending: detailStalePending,
	}
	if spec.HasCounters {
		response.Counters = p.structuredCountersForChampion(payload.Data.Counters, id)
		if !isLive {
			// 非对局英雄详情页保持原有口径：始终触发 OP.GG HTML 克制页抓取与排序。
			if onPatch != nil {
				onPatch(payload.Meta.Version)
			}
		} else if championCountersNeedFallback(response.Counters) {
			// 对局快显路径：仅当 OP.GG 结构化 JSON 对位数据不足时才走后台 HTML 克制页补齐，
			// JSON 充足时直接跳过避免 1500ms 等待。
			if rows, resolvedTier, ok := existingEnrich.completedCounters(); ok {
				if len(rows.WeakAgainst) > 0 || len(rows.StrongAgainst) > 0 {
					if resolvedTier == tier && ((len(rows.WeakAgainst) > 0 && len(rows.StrongAgainst) > 0) ||
						(len(rows.WeakAgainst) > 0 && len(response.Counters.StrongAgainst) == 0) ||
						(len(rows.StrongAgainst) > 0 && len(response.Counters.WeakAgainst) == 0)) {
						response.Counters = rows
						response.CountersTier = tier
					} else if fillMissingChampionCounters(&response.Counters, rows) {
						response.CountersTier = resolvedTier
					}
				}
			} else if isSupplement && existingEnrich.hasRecentFailedCounters(p.now()) {
				// 后台 counters 处于失败收敛窗口内：只读返回收敛态，避免并发/多轮 supplement 重发失败请求。
			} else if cachedCounters, ok := p.lookupCachedOPGGPageCounters(ctx, champion, position, tier, payload.Meta.Version); ok {
				if len(cachedCounters.WeakAgainst) > 0 || len(cachedCounters.StrongAgainst) > 0 {
					response.Counters = cachedCounters
					response.CountersTier = tier
				}
			} else {
				enrichment := p.ensureLiveEnrichment(enrichKey)
				existingEnrich = enrichment
				p.startLiveCountersEnrichment(ctx, enrichment, mode, champion, position, tier, payload.Meta.Version)
				response.DetailsPending = true
			}
		}
	}
	stats := payload.Data.Summary.AverageStats
	response.Stats = championDetailStats{
		WinRate:  firstPositive(fractionToPercent(stats.WinRate), percentOf(stats.Win, stats.Play)),
		PickRate: fractionToPercent(stats.PickRate), BanRate: fractionToPercent(stats.BanRate),
	}
	if mode != "arena" && stats.Tier != nil {
		response.Stats.Tier = stats.Tier
		response.Stats.Grade = normalizeChampionGrade("opgg", *stats.Tier, "")
	}
	if spec.PositionMode == opggPositionRequired {
		response.Positions = structuredChampionPositions(payload)
		if len(response.Positions) > 0 {
			response.PositionsSource = "OP.GG"
		}
	}
	var itemDepths <-chan opggItemDepthResult
	var itemDepthDeadline time.Time
	var cancelItemDepths context.CancelFunc
	var itemDepthReusedInFlight bool
	if spec.SupportsItemDepths {
		itemDepthCtx := ctx
		var cachedDepths *opggItemDepthResult
		var inFlightCh <-chan opggItemDepthResult
		if isLive {
			itemDepthDeadline = time.Now().Add(softWait)
			if doneDepths, ok := existingEnrich.completedDepths(); ok {
				cachedDepths = &doneDepths
			} else if ch, ok := existingEnrich.inFlightDepthsChannel(); ok {
				inFlightCh = ch
				itemDepthReusedInFlight = true
			} else if isSupplement {
				if failedErr, ok := existingEnrich.hasRecentFailedDepths(p.now()); ok {
					cachedDepths = &opggItemDepthResult{err: failedErr}
				}
			}
		}
		if cachedDepths == nil && inFlightCh == nil && p.opggItemDepthCircuitOpen(tier, payload.Meta.Version) {
			// 熔断已打开时仅同步查只读缓存（不触发网络 loader），直接跳过 200ms 软等并消除 TTL 边界 TOCTOU。
			rows, depthFetchedAt, depthErr := p.lookupCachedOPGGDepthRows(metadata.Slug, position, tier, payload.Meta.Version, response.FetchedAt)
			cachedDepths = &opggItemDepthResult{rows: rows, fetchedAt: depthFetchedAt, err: depthErr}
		}
		if cachedDepths != nil {
			ready := make(chan opggItemDepthResult, 1)
			ready <- *cachedDepths
			close(ready)
			itemDepths = ready
		} else if inFlightCh != nil {
			itemDepths = inFlightCh
		} else {
			if isLive {
				// 对局推荐让 OP.GG 深度抓取在独立有界上下文中运行，
				// 即使本次提前返回，后台仍可校验并写入缓存与增量表。
				var cancel context.CancelFunc
				itemDepthCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), liveEnrichmentBGTimeout)
				cancelItemDepths = cancel
				defer func() {
					if cancelItemDepths != nil {
						cancelItemDepths()
					}
				}()
			}
			itemDepths = p.startOPGGItemDepths(itemDepthCtx, metadata.Slug, position, tier, payload.Meta.Version, response.FetchedAt)
		}
	}
	if spec.HasRunes {
		response.Runes = p.structuredRunes(ctx, payload.Data.RunePages)
	}
	qq101Positions := cachedQQ101Positions
	qq101Build := cachedQQ101Build
	var positionsDeferred, buildDeferred bool
	if qq101PositionsC != nil || qq101BuildC != nil {
		effectiveDeadline := qq101Deadline
		if isLive {
			// 对局推荐收紧 QQ101 等待上限至短预算，防止慢 QQ101 阻塞符文首屏返回。
			liveLimit := itemDepthDeadline
			if liveLimit.IsZero() {
				liveLimit = time.Now().Add(softWait)
			}
			if liveLimit.Before(effectiveDeadline) {
				effectiveDeadline = liveLimit
			}
		}
		remaining := time.Until(effectiveDeadline)
		if remaining < 0 {
			remaining = 0
		}
		timer := time.NewTimer(remaining)
		budgetExpired := false
		for qq101PositionsC != nil || qq101BuildC != nil {
			// Prefer results already produced at the deadline over the timer signal.
			if qq101PositionsC != nil {
				select {
				case official := <-qq101PositionsC:
					qq101Positions = &official
					qq101PositionsC = nil
					continue
				default:
				}
			}
			if qq101BuildC != nil {
				select {
				case build := <-qq101BuildC:
					qq101Build = &build
					qq101BuildC = nil
					continue
				default:
				}
			}
			select {
			case official := <-qq101PositionsC:
				qq101Positions = &official
				qq101PositionsC = nil
			case build := <-qq101BuildC:
				qq101Build = &build
				qq101BuildC = nil
			case <-timer.C:
				positionsDeferred = qq101PositionsC != nil
				buildDeferred = qq101BuildC != nil
				qq101PositionsC = nil
				qq101BuildC = nil
				budgetExpired = true
			case <-ctx.Done():
				if !budgetExpired {
					timer.Stop()
				}
				if cancelItemDepths != nil {
					cancelItemDepths()
				}
				return championDetailResponse{}, ctx.Err()
			}
		}
		if !budgetExpired {
			timer.Stop()
		}
		if !qq101BGManaged && cancelQQ101 != nil {
			cancelQQ101()
		}
	}
	if isLive && positionsDeferred && qq101PositionsRawCh != nil {
		// 超过 200ms 才到达的 QQ101 分路补位结果不丢弃，后台承接并写入成功缓存供后续合并。
		enrichment := p.ensureLiveEnrichment(enrichKey)
		existingEnrich = enrichment
		if enrichment.trackQQ101Positions(qq101PositionsRawCh, p.now) {
			qq101PositionsKeepAlive = true
		}
	}
	if qq101Positions != nil {
		if qq101Positions.err == nil {
			if isLive && existingEnrich != nil && len(qq101Positions.positions) > 0 {
				existingEnrich.storeQQ101Positions(qq101Positions.positions, qq101Positions.patch, nil, p.now())
			}
			before := len(response.Positions)
			response.Positions = mergeQQ101PositionShares(response.Positions, qq101Positions.positions)
			if len(response.Positions) > before {
				response.PositionsSource = "OP.GG + QQ101 补位"
				response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "QQ101 仅补充 OP.GG 未列出的偏门分路")
			}
			if p.diag != nil {
				p.diag(map[string]any{"event": "qq101_positions_resolved", "champion": champion, "tier": tier, "patch": qq101Positions.patch, "positions": len(qq101Positions.positions)})
			}
		} else if p.diag != nil && !isCancellation(qq101Positions.err) {
			p.diag(map[string]any{"event": "qq101_positions_failed", "champion": champion, "tier": tier, "patch": qq101Positions.patch, "errorKind": championProviderErrorKind(qq101Positions.err)})
		}
	} else if positionsDeferred && p.diag != nil {
		p.diag(map[string]any{"event": "qq101_positions_deferred", "champion": champion, "tier": tier, "reason": "detail-budget"})
	}
	response.Build.Skills = p.structuredSkills(payload.Data.SkillMasteries)
	if spec.HasAugments {
		response.Build.Boots = p.structuredMetricsForKind(payload.Data.Boots, "item", "boots", 7)
		response.Build.CoreItems = p.structuredMetricsForKind(payload.Data.CoreItems, "item", "core", 15)
		response.Build.PrismItems = p.structuredMetricsForKind(payload.Data.PrismItems, "item", "prism", 10)
	} else {
		// 这三类直接采用 OP.GG 的推荐顺序。前端常规各展示两条，第三条仅用于
		// 某一类不足两条时补齐侧栏总计六条，不再用本地样本门槛删掉真实推荐。
		response.Build.SummonerSpells = p.structuredRecommendationMetrics(payload.Data.SummonerSpells, "spell", "spell", 3)
		response.Build.StarterItems = p.structuredRecommendationMetrics(payload.Data.StarterItems, "item", "starter", 3)
		response.Build.Boots = p.structuredRecommendationMetrics(payload.Data.Boots, "item", "boots", 3)
		// 核心装是 OP.GG 已排序的推荐列表。保留完整的上游 15 条，
		// 折叠展示数量由消费端决定，不能在数据投影层提前丢行。
		response.Build.CoreItems = p.structuredRecommendationMetrics(payload.Data.CoreItems, "item", "core", championCoreRecommendationLimit)
		if spec.SupportsItemDepths {
			var qq101Depths map[int][]championMetricRow
			var qq101Patch string
			var qq101Err error
			if qq101Build != nil {
				qq101Depths, qq101Patch, qq101Err = qq101Build.depths, qq101Build.patch, qq101Build.err
			}
			hasBoundedWait := isLive || (itemDepthRowsReady(qq101Depths) && qq101Err == nil)
			depthResult := p.awaitOPGGItemDepths(ctx, itemDepths, itemDepthDeadline, hasBoundedWait)
			itemDepthsPending := false
			if isLive && errors.Is(depthResult.err, errOPGGItemDepthDeferred) {
				enrichment := p.ensureLiveEnrichment(enrichKey)
				existingEnrich = enrichment
				if qq101Build != nil && qq101Err == nil && itemDepthRowsAvailable(qq101Depths) {
					enrichment.storeQQ101Build(qq101Depths, qq101Patch, qq101Err, p.now())
				}
				if !itemDepthReusedInFlight {
					enrichment.trackDepths(itemDepths, cancelItemDepths, p.now)
					cancelItemDepths = nil
				}
				response.DetailsPending = true
				itemDepthsPending = true
			} else {
				if isLive && depthResult.err == nil && existingEnrich != nil && !itemDepthReusedInFlight {
					existingEnrich.storeDepths(depthResult, p.now())
				}
				if isLive && existingEnrich != nil && qq101Build != nil && qq101Err == nil && itemDepthRowsAvailable(qq101Depths) {
					existingEnrich.storeQQ101Build(qq101Depths, qq101Patch, qq101Err, p.now())
				}
				if cancelItemDepths != nil {
					cancelItemDepths()
					cancelItemDepths = nil
				}
			}
			// 仅当 OP.GG 深度未成功（需要 QQ101 兜底或补位）时，才因慢 QQ101 挂入后台并设置 DetailsPending。
			if isLive && depthResult.err != nil {
				if buildDeferred && qq101BuildRawCh != nil {
					enrichment := p.ensureLiveEnrichment(enrichKey)
					existingEnrich = enrichment
					if enrichment.trackQQ101Build(qq101BuildRawCh, p.now) {
						qq101BuildKeepAlive = true
					}
					response.DetailsPending = true
					itemDepthsPending = true
				} else if qq101BuildInFlight {
					response.DetailsPending = true
					itemDepthsPending = true
				}
			}
			p.applyRankedItemDepths(metadata.Slug, position, tier, depthResult, qq101Depths, qq101Patch, qq101Err, qq101Build != nil, buildDeferred, &response)
			if isLive && itemDepthsPending && response.Build.ItemChainStatus == "unavailable" &&
				len(response.Build.FourthItems)+len(response.Build.FifthItems)+len(response.Build.SixthItems) == 0 {
				// 后台 item_depths / QQ101 仍在途，暂标为 pending，待增量完成后再决定 ready 或 unavailable。
				response.Build.ItemChainStatus = "pending"
			}
		}
	}
	if isLive && existingEnrich != nil && existingEnrich.isPending() {
		response.DetailsPending = true
	}
	if spec.HasAugments {
		response.TeamCompositions = p.structuredSynergies(id, payload.Data.Synergies)
		loadedAggregate := <-arenaAggregateReady
		aggregate, itemCatalog, aggregateFetchedAt, aggregateErr := loadedAggregate.aggregate, loadedAggregate.items, loadedAggregate.fetchedAt, loadedAggregate.err
		if opggErr != nil && aggregateErr != nil {
			return championDetailResponse{}, opggErr
		}
		if opggErr != nil {
			response.FailedBlocks = append(response.FailedBlocks, "synergies")
			response.Source = "YOUR.GG aggregate"
			response.Patch = aggregate.Response.Version
		}
		if aggregateErr != nil {
			response.FailedBlocks = append(response.FailedBlocks, "items", "augments")
		}
		augmentFallbackReason := ""
		augmentStats := yourGGArenaAugmentMapStats{RowsIn: len(aggregate.Response.Augments)}
		var yourGGAugments []arenaAugmentGroup
		augmentCatalog := p.arenaAugmentCatalogFast()
		var augmentCatalogErr error
		if len(augmentCatalog) == 0 {
			augmentCatalog, augmentCatalogErr = p.loadCommunityDragonAugments(ctx)
		}
		if aggregateErr != nil {
			if !containsString(response.FailedBlocks, "items") {
				response.FailedBlocks = append(response.FailedBlocks, "items")
			}
			augmentFallbackReason = "aggregate-failed"
		} else if len(aggregate.Response.Augments) == 0 {
			augmentFallbackReason = "augment-missing"
		} else {
			if augmentCatalogErr != nil || len(augmentCatalog) == 0 {
				augmentFallbackReason = "catalog-failed"
			} else {
				groups, stats, mapErr := mapYourGGArenaAggregateAugmentsWithStats(aggregate.Response.Augments, augmentCatalog)
				augmentStats = stats
				switch {
				case errors.Is(mapErr, errYourGGArenaAugmentsTooManyInvalid):
					augmentFallbackReason = "too-many-invalid"
				case mapErr != nil:
					augmentFallbackReason = "quality-missing"
				default:
					yourGGAugments = groups
				}
			}
		}
		if augmentFallbackReason == "" {
			response.ArenaAugmentGroups = yourGGAugments
			if opggErr == nil {
				response.Source = "OP.GG JSON + YOUR.GG aggregate"
			}
			response.FetchedAt = aggregateFetchedAt
			response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "斗魂海克斯采用 YOUR.GG 聚合数据的档位与综合评分；品质与本地化资料由 CommunityDragon 对照")
		} else {
			response.ArenaAugmentGroups = p.structuredArenaAugmentGroupsWithCatalog(payload.Data.AugmentGroup, augmentCatalog, augmentCatalogErr)
			applyLocalArenaAugmentGrades(response.ArenaAugmentGroups)
			response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "YOUR.GG 海克斯暂不可用，海克斯回退 OP.GG，字母档位使用本地分位估算且不显示综合评分")
		}
		// Preserve every quality group for the live page; the client applies a
		// per-quality display limit so no rarity disappears due to global sorting.
		response.ArenaAugments = flattenArenaAugmentGroups(response.ArenaAugmentGroups, 0)
		if p.diag != nil {
			augmentSource := "your.gg"
			if augmentFallbackReason != "" {
				augmentSource = "op.gg"
			}
			event := map[string]any{
				"event": "arena_augment_source", "source": augmentSource,
				"rows":    len(response.ArenaAugments),
				"rows_in": augmentStats.RowsIn, "rows_kept": augmentStats.RowsKept,
				"skipped_matches": augmentStats.SkippedMatches, "skipped_score": augmentStats.SkippedScore,
				"skipped_grade": augmentStats.SkippedGrade, "skipped_id": augmentStats.SkippedID,
				"skipped_duplicate": augmentStats.SkippedDuplicate,
			}
			if augmentFallbackReason != "" {
				event["reason"] = augmentFallbackReason
			}
			p.diag(event)
		}
		if aggregateErr == nil {
			coreItems := mapYourGGArenaAggregateItems(aggregate.Response.CoreItems, itemCatalog)
			prismItems := mapYourGGArenaAggregateItems(aggregate.Response.PrismaticItems, itemCatalog)
			if len(coreItems) == 0 && len(prismItems) == 0 {
				aggregateErr = errors.New("YOUR.GG aggregate item sections are empty")
			} else {
				if len(coreItems) > 0 {
					response.Build.CoreItems = coreItems
				}
				if len(prismItems) > 0 {
					response.Build.PrismItems = prismItems
				}
				if opggErr == nil {
					response.Source = "OP.GG JSON + YOUR.GG aggregate"
				}
				response.FetchedAt = aggregateFetchedAt
				response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "核心物品与棱彩装备采用 YOUR.GG 聚合数据；胜率、选用率、吃鸡率由 0~1 小数换算为百分比，等级沿用上游 OP/S/A/B/C/D/F")
			}
		}
		if aggregateErr != nil {
			applyLocalAugmentGrades(response.Build.CoreItems)
			if !containsString(response.FailedBlocks, "items") {
				response.FailedBlocks = append(response.FailedBlocks, "items")
			}
			applyLocalAugmentGrades(response.Build.PrismItems)
			response.MeasurementTechnique = appendMeasurementTechnique(response.MeasurementTechnique, "YOUR.GG 核心物品聚合暂不可用，核心物品回退 OP.GG 并使用本地综合评分分位")
			if p.diag != nil {
				p.diag(map[string]any{"event": "arena_aggregate_fallback", "source": "your.gg", "errorKind": championProviderErrorKind(aggregateErr)})
			}
		}
		response.Build = normalizeArenaBuild(response.Build)
		if augmentFallbackReason != "" && len(response.ArenaAugments) == 0 && !containsString(response.FailedBlocks, "augments") {
			response.FailedBlocks = append(response.FailedBlocks, "augments")
		}
		if len(response.FailedBlocks) > 0 && p.diag != nil {
			p.diag(map[string]any{"event": "arena_detail_partial", "failed_blocks": response.FailedBlocks})
		}
	}
	p.decorateDetailAssets(ctx, champion, &response)
	if mode != "arena" && len(response.Build.CoreItems) == 0 && len(response.Build.Boots) == 0 && len(response.Build.Skills) == 0 {
		return championDetailResponse{}, errors.New("OP.GG structured detail is incomplete")
	}
	return response, nil
}

type structuredMetricCandidate struct {
	row   championMetricRow
	games int
}

func (p *championProvider) structuredMetricCandidate(value opggMetric, assetKind string) (structuredMetricCandidate, bool) {
	if len(value.IDs) == 0 || value.Play <= 0 {
		return structuredMetricCandidate{}, false
	}
	assets := make([]championAsset, 0, len(value.IDs))
	for _, id := range value.IDs {
		if id <= 0 {
			continue
		}
		assets = append(assets, championAsset{ID: id, Kind: assetKind, Name: strconv.Itoa(id), Source: "ddragon", Path: p.ddragonAssetPath(assetKind, id)})
	}
	if len(assets) == 0 {
		return structuredMetricCandidate{}, false
	}
	return structuredMetricCandidate{row: championMetricRow{
		Assets: assets, PickRate: fractionToPercent(value.PickRate), WinRate: firstPositive(fractionToPercent(value.WinRate), percentOf(value.Win, value.Play)), Games: value.Play,
		AveragePlacement: arenaAverage(float64(value.TotalPlace), value.Play), FirstPlaceRate: percentOf(value.FirstPlace, value.Play),
	}, games: value.Play}, true
}

func (p *championProvider) structuredRecommendationMetrics(values []opggMetric, assetKind, diagnosticKind string, limit int) []championMetricRow {
	candidates := make([]structuredMetricCandidate, 0, len(values))
	for _, value := range values {
		candidate, ok := p.structuredMetricCandidate(value, assetKind)
		if !ok {
			continue
		}
		candidates = append(candidates, candidate)
	}
	orderStructuredRecommendationCandidates(candidates)
	result := make([]championMetricRow, 0, min(limit, len(candidates)))
	for _, candidate := range candidates {
		result = append(result, candidate.row)
		if len(result) == limit {
			break
		}
	}
	if p.diag != nil {
		p.diag(map[string]any{"event": "structured_recommendations", "kind": diagnosticKind, "in": len(values), "returned": len(result)})
	}
	return result
}

func orderStructuredRecommendationCandidates(candidates []structuredMetricCandidate) {
	for _, candidate := range candidates {
		if candidate.row.GamesUnavailable {
			return
		}
	}
	// Rows below 50 games stay behind every actionable sample and retain their
	// upstream order. Actionable rows follow OP.GG's pick-rate order; older
	// payloads without pick rate fall back to their game count.
	sort.SliceStable(candidates, func(i, j int) bool {
		leftReady := candidates[i].games >= structuredMetricMinimumGames
		rightReady := candidates[j].games >= structuredMetricMinimumGames
		if leftReady != rightReady {
			return leftReady
		}
		if !leftReady {
			return false
		}
		leftPick := candidates[i].row.PickRate
		rightPick := candidates[j].row.PickRate
		if leftPick > 0 && rightPick > 0 && leftPick != rightPick {
			return leftPick > rightPick
		}
		return candidates[i].games > candidates[j].games
	})
}

// structuredMetricsForKind keeps the established absolute and relative sample
// gate, but does not hide an entire recommendation section when every upstream
// row falls below it. The fallback remains ordered by sample size.
func (p *championProvider) structuredMetricsForKind(values []opggMetric, assetKind, gateKind string, limit int) []championMetricRow {
	leadingSample := 0
	for _, value := range values {
		if value.Play > leadingSample {
			leadingSample = value.Play
		}
	}
	candidates := make([]structuredMetricCandidate, 0, min(limit, len(values)))
	passed := make([]structuredMetricCandidate, 0, min(limit, len(values)))
	droppedBelowFloor := 0
	for _, value := range values {
		if value.Play < structuredMetricMinimumGames {
			droppedBelowFloor++
		}
		candidate, ok := p.structuredMetricCandidate(value, assetKind)
		if !ok {
			continue
		}
		candidates = append(candidates, candidate)
		if structuredSampleAllowedForKind(gateKind, value.Play, leadingSample) {
			passed = append(passed, candidate)
		}
	}
	resultCandidates := passed
	usedFallback := len(resultCandidates) == 0 && len(candidates) > 0
	if usedFallback {
		resultCandidates = append([]structuredMetricCandidate(nil), candidates...)
		sort.SliceStable(resultCandidates, func(i, j int) bool { return resultCandidates[i].games > resultCandidates[j].games })
	}
	result := make([]championMetricRow, 0, min(limit, len(resultCandidates)))
	for _, candidate := range resultCandidates {
		result = append(result, candidate.row)
		if len(result) == limit {
			break
		}
	}
	if p.diag != nil {
		p.diag(map[string]any{
			"event": "structured_metrics_gate", "kind": gateKind, "in": len(values), "out": len(passed),
			"leading": leadingSample, "dropped_below_floor": droppedBelowFloor, "returned": len(result), "fallback": usedFallback,
		})
	}
	return result
}

const (
	// Tiny long-tail samples are not actionable recommendations. Requiring both
	// an absolute floor and a share of the leading row keeps the gate stable
	// across popular and niche modes.
	structuredMetricMinimumGames = 50
	structuredMetricHeadRatio    = 0.01
	structuredSpellMinimumGames  = 15
	structuredSpellHeadRatio     = 0.0
)

func structuredSampleAllowed(play, leadingSample int) bool {
	return play >= structuredMetricMinimumGames && leadingSample > 0 && float64(play)/float64(leadingSample) >= structuredMetricHeadRatio
}

func structuredSampleAllowedForKind(kind string, play, leadingSample int) bool {
	if kind == "spell" {
		return play >= structuredSpellMinimumGames && (structuredSpellHeadRatio == 0 || leadingSample > 0 && float64(play)/float64(leadingSample) >= structuredSpellHeadRatio)
	}
	return structuredSampleAllowed(play, leadingSample)
}

func (p *championProvider) ddragonAssetPath(kind string, id int) string {
	p.mu.Lock()
	patch := p.patch
	p.mu.Unlock()
	if !validDDragonVersion(patch) {
		patch = "latest"
	}
	directory := kind
	if kind == "spell" {
		// 数字 ID 的实际文件名由静态目录装饰阶段替换；这个占位不依赖客户端。
		return "/cdn/" + patch + "/img/spell/" + strconv.Itoa(id) + ".png"
	}
	return "/cdn/" + patch + "/img/" + directory + "/" + strconv.Itoa(id) + ".png"
}

func (p *championProvider) structuredSkills(values []opggSkillMetric) []championMetricRow {
	result := make([]championMetricRow, 0, min(3, len(values)))
	for _, value := range values {
		if len(value.Builds) == 0 && len(value.IDs) == 0 {
			continue
		}
		priority := make([]string, 0, len(value.IDs))
		assets := make([]championAsset, 0, len(value.IDs))
		priority = append(priority, value.IDs...)
		for _, key := range priority {
			assets = append(assets, championAsset{Kind: "skill", Name: key, Source: "ddragon", Path: "/cdn/img/champion-skill-placeholder.png"})
		}
		order, play, win, pick := []string(nil), value.Play, value.Win, value.PickRate
		if len(value.Builds) > 0 {
			order, play, win, pick = value.Builds[0].Order, value.Builds[0].Play, value.Builds[0].Win, value.Builds[0].PickRate
		}
		if len(priority) > 0 {
			result = append(result, championMetricRow{
				Assets: assets, SkillPriority: priority, SkillOrder: order, PickRate: fractionToPercent(pick), WinRate: percentOf(win, play), Games: play,
				AveragePlacement: arenaAverage(float64(value.TotalPlace), value.Play), FirstPlaceRate: percentOf(value.FirstPlace, value.Play),
			})
		}
		if len(result) == 3 {
			break
		}
	}
	return result
}

func arenaAverage(value float64, total int) float64 {
	if value <= 0 || total <= 0 {
		return 0
	}
	return value / float64(total)
}

func (p *championProvider) structuredCountersForChampion(values []opggCounter, subjectID int) championCounterSections {
	return championCounterSectionsFromRows(p.structuredCounterRowsForChampion(values, subjectID))
}

func championCounterSectionsFromRows(rows []championCounterRow) championCounterSections {
	result := championCounterSections{}
	for _, row := range rows {
		if row.WinRate < 50 && len(result.WeakAgainst) < 5 {
			result.WeakAgainst = append(result.WeakAgainst, row)
		}
	}
	for index := len(rows) - 1; index >= 0 && len(result.StrongAgainst) < 5; index-- {
		if rows[index].WinRate > 50 {
			result.StrongAgainst = append(result.StrongAgainst, rows[index])
		}
	}
	return result
}

func (p *championProvider) structuredCounterRowsForChampion(values []opggCounter, subjectID int) []championCounterRow {
	rows := make([]championCounterRow, 0, len(values))
	droppedNoMeta, droppedNoPlay, droppedSubject, droppedDuplicate := 0, 0, 0, 0
	seenIDs := make(map[int]bool, len(values))
	p.mu.Lock()
	metadata := make(map[int]championMetadata, len(p.championMeta))
	for id, item := range p.championMeta {
		metadata[id] = item
	}
	p.mu.Unlock()
	for _, value := range values {
		if subjectID > 0 && value.ChampionID == subjectID {
			droppedSubject++
			continue
		}
		if value.ChampionID > 0 && seenIDs[value.ChampionID] {
			droppedDuplicate++
			continue
		}
		meta := metadata[value.ChampionID]
		if meta.ID == 0 {
			droppedNoMeta++
			continue
		}
		if value.Play <= 0 {
			droppedNoPlay++
			continue
		}
		seenIDs[value.ChampionID] = true
		rows = append(rows, championCounterRow{ChampionID: value.ChampionID, Key: meta.Key, Name: meta.NameZH, ImageSource: meta.ImageSource, ImagePath: meta.ImagePath, WinRate: percentOf(value.Win, value.Play), Games: value.Play})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].WinRate < rows[j].WinRate })
	if p.diag != nil {
		p.diag(map[string]any{"event": "counters_shape", "in": len(values), "out": len(rows), "dropped_no_meta": droppedNoMeta, "dropped_no_play": droppedNoPlay, "dropped_subject": droppedSubject, "dropped_duplicate": droppedDuplicate})
	}
	return rows
}

func (p *championProvider) structuredRunes(ctx context.Context, values []opggRunePage) []championRunePage {
	p.mu.Lock()
	patch := p.patch
	p.mu.Unlock()
	data, err := p.fetch(withDDragonForegroundRequired(ctx), dataDragonHost, "/cdn/"+patch+"/data/zh_CN/runesReforged.json", nil, championJSONMax, "application/json")
	if err != nil {
		return nil
	}
	var styles []ddragonRuneStyle
	if json.Unmarshal(data, &styles) != nil {
		return nil
	}
	styleByID := make(map[int]ddragonRuneStyle, len(styles))
	for _, style := range styles {
		styleByID[style.ID] = style
	}
	result := make([]championRunePage, 0, min(2, len(values)))
	for _, value := range values {
		if len(value.Builds) == 0 {
			continue
		}
		build := value.Builds[0]
		selected := make(map[int]bool)
		for _, id := range append(append(append([]int{}, build.PrimaryRuneIDs...), build.SecondaryRuneIDs...), build.StatModIDs...) {
			selected[id] = true
		}
		primary, okPrimary := styleByID[build.PrimaryPageID]
		secondary, okSecondary := styleByID[build.SecondaryPageID]
		if !okPrimary || !okSecondary {
			continue
		}
		page := championRunePage{PrimaryStyle: runeStyleAsset(primary), SubStyle: runeStyleAsset(secondary), PickRate: fractionToPercent(value.PickRate), WinRate: percentOf(value.Win, value.Play), Games: value.Play}
		page.PrimarySlots = runeStyleSlots(primary, selected, &page.Selected)
		// 副系不显示基石行：游戏中副系只能选两个小符文。
		if subSlots := runeStyleSlots(secondary, selected, &page.Selected); len(subSlots) > 1 {
			page.SubSlots = subSlots[1:]
		} else {
			page.SubSlots = subSlots
		}
		page.ShardSlots = runeShardSlots(build.StatModIDs, &page.Selected)
		result = append(result, page)
		if len(result) == 2 {
			break
		}
	}
	return result
}

func runeStyleAsset(style ddragonRuneStyle) championAsset {
	return championAsset{ID: style.ID, Kind: "perkStyle", Name: style.Name, Source: "ddragon", Path: "/cdn/img/" + strings.TrimPrefix(style.Icon, "/")}
}

func runeStyleSlots(style ddragonRuneStyle, selected map[int]bool, chosen *[]championAsset) [][]championAsset {
	result := make([][]championAsset, 0, len(style.Slots))
	for _, slot := range style.Slots {
		row := make([]championAsset, 0, len(slot.Runes))
		for _, rune := range slot.Runes {
			asset := championAsset{ID: rune.ID, Kind: "perk", Name: rune.Name, Description: cleanMarkup(firstNonEmpty(rune.LongDesc, rune.ShortDesc)), Source: "ddragon", Path: "/cdn/img/" + strings.TrimPrefix(rune.Icon, "/"), Active: selected[rune.ID]}
			row = append(row, asset)
			if asset.Active {
				*chosen = append(*chosen, asset)
			}
		}
		result = append(result, row)
	}
	return result
}

// runeShardSlots 按行位置匹配属性碎片：stat_mod_ids 依次对应进攻、灵活、
// 防御三行，同一碎片 ID（如适应之力）会出现在多行，用 ID 集合判断会导致
// 一行点亮多个，这里必须逐行比对。
func runeShardSlots(statModIDs []int, chosen *[]championAsset) [][]championAsset {
	ids := [][]int{{5005, 5008, 5007}, {5008, 5010, 5001}, {5011, 5013, 5001}}
	result := make([][]championAsset, 0, len(ids))
	for rowIndex, slot := range ids {
		row := make([]championAsset, 0, len(slot))
		for _, id := range slot {
			path, _ := dataDragonRuneShardPath(id)
			active := rowIndex < len(statModIDs) && statModIDs[rowIndex] == id
			asset := championAsset{ID: id, Kind: "perk", Name: runeShardName(id), Description: runeShardDescription(id), Source: "ddragon", Path: path, Active: active}
			row = append(row, asset)
			if asset.Active {
				*chosen = append(*chosen, asset)
			}
		}
		result = append(result, row)
	}
	return result
}

func runeShardName(id int) string {
	return map[int]string{5001: "成长生命值", 5005: "攻击速度", 5007: "技能急速", 5008: "适应之力", 5010: "移动速度", 5011: "生命值", 5013: "韧性"}[id]
}

func (p *championProvider) structuredArenaAugmentGroupsWithCatalog(groups []opggArenaAugmentGroup, catalog []gameplayAugment, err error) []arenaAugmentGroup {
	if err != nil {
		if p.diag != nil {
			p.diag(map[string]any{"event": "arena_augment_catalog_failed", "source": "communitydragon", "errorKind": championProviderErrorKind(err)})
		}
		catalog = nil
	}
	result := arenaAugmentGroups(groups, catalog)
	if p.diag != nil {
		unknown := 0
		for _, group := range result {
			for _, row := range group.Rows {
				if row.Rarity == "unknown" {
					unknown++
				}
			}
		}
		if unknown > 0 {
			p.diag(map[string]any{"event": "arena_augment_rarity_unknown", "rows": unknown})
		}
	}
	if p.diag != nil {
		metadata := make(map[int64]gameplayAugment, len(catalog))
		for _, item := range catalog {
			metadata[item.ID] = item
		}
		augmentsIn, rowsOut, missingMeta := 0, 0, 0
		for _, group := range groups {
			augmentsIn += len(group.Augments)
			for _, item := range group.Augments {
				if item.ID <= 0 {
					continue
				}
				meta, ok := metadata[int64(item.ID)]
				_, iconPath := augmentMetadataImage(meta.IconPath)
				if !ok || iconPath == "" || strings.TrimSpace(meta.Name) == "" {
					missingMeta++
				}
			}
		}
		for _, group := range result {
			rowsOut += len(group.Rows)
		}
		p.diag(map[string]any{"event": "arena_augments_built", "groupsIn": len(groups), "augmentsIn": augmentsIn, "groupsOut": len(result), "rowsOut": rowsOut, "missingMeta": missingMeta})
	}
	return result
}

func (p *championProvider) loadCommunityDragonAugments(ctx context.Context) ([]gameplayAugment, error) {
	requestCtx, cancel := context.WithTimeout(ctx, communityDragonAugmentRequestBudget)
	defer cancel()
	data, err := p.fetchCommunityDragonAugmentPart(requestCtx, ctx, "cherry", "/latest/plugins/rcp-be-lol-game-data/global/zh_cn/v1/cherry-augments.json")
	if err != nil {
		return nil, err
	}
	var raw []gameplayAugmentRaw
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	base := normalizeGameplayAugments(raw)
	arenaData, arenaErr := p.fetchCommunityDragonAugmentPart(requestCtx, ctx, "arena", "/latest/cdragon/arena/zh_cn.json")
	if arenaErr != nil {
		p.reportMayhemAugmentCatalogShape(base)
		p.rememberCommunityDragonAugments(base)
		return base, nil
	}
	supplement, arenaErr := normalizeArenaAugmentDescriptions(arenaData)
	if arenaErr != nil {
		return base, nil
	}
	catalog := mergeGameplayAugmentMetadata(base, supplement)
	p.reportMayhemAugmentCatalogShape(catalog)
	p.rememberCommunityDragonAugments(catalog)
	return catalog, nil
}

func (p *championProvider) rememberCommunityDragonAugments(catalog []gameplayAugment) {
	p.remoteAugmentMu.Lock()
	p.remoteAugments = append([]gameplayAugment(nil), catalog...)
	p.remoteAugmentMu.Unlock()
}

var (
	arenaIconPlaceholderPattern     = regexp.MustCompile(`%i:[^%]*%`)
	arenaValuePlaceholderPattern    = regexp.MustCompile(`@([A-Za-z][A-Za-z0-9_]*)(?:\s*\*\s*([0-9.]+))?@`)
	arenaDescriptionResidualPattern = regexp.MustCompile(`%i:|@[A-Za-z][A-Za-z0-9_.: ]{0,80}@`)
	arenaTemplatePattern            = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	arenaLineBreakPattern           = regexp.MustCompile(`(?i)<br\s*/?>`)
	// Cross-augment references such as @spell.Augment_ShadowRunner:MSAmount@
	// point at another augment's spell block, which this payload does not ship.
	// The live client's per-round counters (@f1@, @f2@) are unresolvable for the
	// same reason and are pruned by the same sentence rule.
	arenaSpellReferencePattern = regexp.MustCompile(`@[A-Za-z][A-Za-z0-9_.: *]{0,80}@`)
	arenaCJKSpacePattern       = regexp.MustCompile(`([\p{Han}：，。、（）])[ \t]+|[ \t]+([\p{Han}：，。、（）])`)
)

// Riot's mStat enum as used by Arena augment calculations. Each entry below is
// pinned by the surrounding Chinese copy of the augment that uses it (for
// example 会心防守 scales 会心防御 by CritDefendRatio × mStat 9 = 暴击几率).
// Unknown stats deliberately fall through as unresolvable rather than guess.
var arenaCalculationStatNames = map[int]string{
	0:  "法术强度",
	2:  "攻击力",
	7:  "移动速度",
	9:  "暴击几率",
	11: "技能急速",
	12: "最大生命值",
	34: "治疗和护盾强度",
}

// Keyword references CommunityDragon leaves unexpanded in the localized dump.
var arenaTemplateKeywords = map[string]string{"item_keyword_onhit": "攻击特效"}

const (
	// Placeholder that survives every substitution attempt. Sentences carrying
	// it are dropped so the UI never shows "获得护盾值" with the number missing.
	arenaUnresolvedMarker = "\x00"
	// Arena characters cap at level 18, so per-level formulas are rendered as
	// a level 1 ~ level 18 range exactly like the in-game tooltip.
	arenaMaximumChampionLevel = 18
)

const communityDragonMayhemMinimumAugments = 120

// Icon directories are shared assets, so IDs are the safe boundary for this
// diagnostic. Report a catalog shrink before metadata silently disappears.
func (p *championProvider) reportMayhemAugmentCatalogShape(catalog []gameplayAugment) {
	count := 0
	for _, item := range catalog {
		if item.ID >= 1000 {
			count++
		}
	}
	if count >= communityDragonMayhemMinimumAugments || p.diag == nil {
		return
	}
	p.diag(map[string]any{
		"event":         "communitydragon_mayhem_catalog_incomplete",
		"actual":        count,
		"minimum":       communityDragonMayhemMinimumAugments,
		"discriminator": "id_ge_1000",
	})
}

// renderArenaAugmentDescription turns CommunityDragon's Arena augment template
// into display copy. Numbers come from dataValues when the key is present and
// from the sibling calculations map otherwise — 13 of the placeholders used by
// desc/tooltip exist only as GameCalculation formulas, and dropping them
// silently is what left sentences like "获得护盾值" without a number.
func renderArenaAugmentDescription(value string, dataValues, calculations map[string]json.RawMessage) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	value = arenaLineBreakPattern.ReplaceAllString(value, "\n")
	value = arenaTemplatePattern.ReplaceAllStringFunc(value, func(token string) string {
		key := strings.ToLower(strings.TrimSpace(strings.Trim(token, "{}")))
		return arenaTemplateKeywords[key]
	})
	value = arenaIconPlaceholderPattern.ReplaceAllString(value, "")
	value = arenaValuePlaceholderPattern.ReplaceAllStringFunc(value, func(token string) string {
		return arenaPlaceholderText(token, dataValues, calculations)
	})
	value = arenaSpellReferencePattern.ReplaceAllString(value, arenaUnresolvedMarker)
	value = arenaDropUnresolvedSentences(value)
	return arenaTidySpacing(cleanMarkup(value))
}

func arenaPlaceholderText(token string, dataValues, calculations map[string]json.RawMessage) string {
	match := arenaValuePlaceholderPattern.FindStringSubmatch(token)
	if len(match) < 3 {
		return arenaUnresolvedMarker
	}
	name := match[1]
	if strings.HasSuffix(name, "KeyBind") {
		if key := map[string]string{"spell1KeyBind": "Q", "spell2KeyBind": "W", "spell3KeyBind": "E"}[name]; key != "" {
			return key
		}
		return arenaUnresolvedMarker
	}
	multiplier := 1.0
	if match[2] != "" {
		parsed, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			return arenaUnresolvedMarker
		}
		multiplier = parsed
	}
	if number, ok := arenaDataValueNumber(dataValues[name]); ok {
		return formatArenaValue(number * multiplier)
	}
	if text := arenaDataValueString(dataValues[name]); text != "" {
		return text
	}
	if text := arenaCalculationText(calculations[name], dataValues, multiplier); text != "" {
		return text
	}
	return arenaUnresolvedMarker
}

// arenaDropUnresolvedSentences removes only the sentence that still carries an
// unresolvable placeholder, keeping the rest of the paragraph intact.
func arenaDropUnresolvedSentences(value string) string {
	if !strings.Contains(value, arenaUnresolvedMarker) {
		return value
	}
	lines := strings.Split(value, "\n")
	for index, line := range lines {
		if !strings.Contains(line, arenaUnresolvedMarker) {
			continue
		}
		var rebuilt strings.Builder
		for _, sentence := range arenaSentences(line) {
			if strings.Contains(sentence, arenaUnresolvedMarker) {
				continue
			}
			rebuilt.WriteString(sentence)
		}
		lines[index] = rebuilt.String()
	}
	return strings.Join(lines, "\n")
}

func arenaSentences(line string) []string {
	result := make([]string, 0, 4)
	start := 0
	for index, symbol := range line {
		switch symbol {
		case '。', '！', '？', '；':
			end := index + utf8.RuneLen(symbol)
			result = append(result, line[start:end])
			start = end
		}
	}
	if start < len(line) {
		result = append(result, line[start:])
	}
	return result
}

// Removing an icon placeholder leaves a stray ASCII space between Chinese
// glyphs ("获得 1500金币"); collapse those without touching Latin runs.
func arenaTidySpacing(value string) string {
	for {
		replaced := arenaCJKSpacePattern.ReplaceAllString(value, "$1$2")
		if replaced == value {
			return value
		}
		value = replaced
	}
}

type arenaValueTerm struct {
	low     float64
	high    float64
	isRange bool
}

type arenaScaleTerm struct {
	coefficient float64
	label       string
}

// arenaCalculationText renders a GameCalculation the way the client does:
// flat terms first, champion-stat scaling appended as "(+X%属性)". It returns
// an empty string whenever any part depends on live game state (buff counters)
// or on an unmapped stat, so the caller can drop the sentence instead of
// printing a half-formed number.
func arenaCalculationText(raw json.RawMessage, dataValues map[string]json.RawMessage, multiplier float64) string {
	if len(raw) == 0 {
		return ""
	}
	var calculation map[string]json.RawMessage
	if json.Unmarshal(raw, &calculation) != nil {
		return ""
	}
	var parts []json.RawMessage
	if json.Unmarshal(calculation["mFormulaParts"], &parts) != nil || len(parts) == 0 {
		return ""
	}
	values, scales, ok := arenaCalculationTerms(parts, dataValues, 0)
	if !ok {
		return ""
	}
	if factor, has := arenaCalculationNumberPart(calculation["mMultiplier"]); has {
		multiplier *= factor
	}
	percent := false
	if json.Unmarshal(calculation["mDisplayAsPercent"], &percent) == nil && percent {
		multiplier *= 100
	} else {
		percent = false
	}
	texts := make([]string, 0, len(values))
	for _, term := range values {
		low, high := term.low*multiplier, term.high*multiplier
		if !term.isRange || formatArenaValue(low) == formatArenaValue(high) {
			if !arenaNegligible(low) {
				texts = append(texts, formatArenaValue(low))
			}
			continue
		}
		texts = append(texts, formatArenaValue(low)+"~"+formatArenaValue(high))
	}
	result := strings.Join(texts, "+")
	if percent && result != "" {
		result += "%"
	}
	tail := make([]string, 0, len(scales))
	for _, scale := range scales {
		share := scale.coefficient * 100
		if arenaNegligible(share) {
			continue
		}
		tail = append(tail, formatArenaValue(share)+"%"+scale.label)
	}
	if result == "" && len(tail) > 0 {
		result, tail = tail[0], tail[1:]
	}
	for _, item := range tail {
		result += "(+" + item + ")"
	}
	return result
}

func arenaCalculationTerms(parts []json.RawMessage, dataValues map[string]json.RawMessage, depth int) ([]arenaValueTerm, []arenaScaleTerm, bool) {
	if depth > 3 {
		return nil, nil, false
	}
	values := make([]arenaValueTerm, 0, len(parts))
	scales := make([]arenaScaleTerm, 0, len(parts))
	for _, raw := range parts {
		var part map[string]json.RawMessage
		if json.Unmarshal(raw, &part) != nil {
			return nil, nil, false
		}
		var kind string
		_ = json.Unmarshal(part["__type"], &kind)
		switch kind {
		case "NamedDataValueCalculationPart":
			var key string
			_ = json.Unmarshal(part["mDataValue"], &key)
			number, ok := arenaDataValueNumber(dataValues[key])
			if !ok {
				return nil, nil, false
			}
			values = append(values, arenaValueTerm{low: number})
		case "NumberCalculationPart":
			number, ok := arenaRawFloat(part["mNumber"])
			if !ok {
				return nil, nil, false
			}
			values = append(values, arenaValueTerm{low: number})
		case "ByCharLevelInterpolationCalculationPart":
			start, startOK := arenaRawFloat(part["mStartValue"])
			end, endOK := arenaRawFloat(part["mEndValue"])
			if !startOK || !endOK {
				return nil, nil, false
			}
			values = append(values, arenaValueTerm{low: start, high: end, isRange: true})
		case "ByCharLevelBreakpointsCalculationPart":
			start, end, ok := arenaBreakpointRange(part)
			if !ok {
				return nil, nil, false
			}
			values = append(values, arenaValueTerm{low: start, high: end, isRange: true})
		case "StatByCoefficientCalculationPart":
			label, labelOK := arenaCalculationStatLabel(part)
			coefficient, has := arenaRawFloat(part["mCoefficient"])
			if !labelOK || !has {
				return nil, nil, false
			}
			scales = append(scales, arenaScaleTerm{coefficient: coefficient, label: label})
		case "StatByNamedDataValueCalculationPart":
			label, labelOK := arenaCalculationStatLabel(part)
			var key string
			_ = json.Unmarshal(part["mDataValue"], &key)
			coefficient, has := arenaDataValueNumber(dataValues[key])
			if !labelOK || !has {
				return nil, nil, false
			}
			scales = append(scales, arenaScaleTerm{coefficient: coefficient, label: label})
		case "AbilityResourceByCoefficientCalculationPart":
			coefficient, has := arenaRawFloat(part["mCoefficient"])
			if !has {
				return nil, nil, false
			}
			scales = append(scales, arenaScaleTerm{coefficient: coefficient, label: "最大法力值"})
		case "SumOfSubPartsCalculationPart":
			var subparts []json.RawMessage
			if json.Unmarshal(part["mSubparts"], &subparts) != nil {
				return nil, nil, false
			}
			subValues, subScales, ok := arenaCalculationTerms(subparts, dataValues, depth+1)
			if !ok {
				return nil, nil, false
			}
			values, scales = append(values, subValues...), append(scales, subScales...)
		default:
			// Hashed part type carrying an explicit Min/Max data value pair.
			// Other hashed types (for example base + per-level pairs) are left
			// unresolved on purpose: guessing their arithmetic prints a number
			// that looks authoritative and is wrong.
			low, high, ok := arenaMinMaxDataValues(part, dataValues)
			if !ok {
				return nil, nil, false
			}
			values = append(values, arenaValueTerm{low: low, high: high, isRange: true})
		}
	}
	return values, scales, true
}

// arenaBreakpointRange walks the per-level table to level 18 exactly like the
// client: a base rate from level 2, replaced at "at and after" breakpoints, plus
// one-off bonuses at their own level.
func arenaBreakpointRange(part map[string]json.RawMessage) (float64, float64, bool) {
	start, ok := arenaRawFloat(part["mLevel1Value"])
	if !ok {
		return 0, 0, false
	}
	rate, _ := arenaRawFloat(part["mInitialBonusPerLevel"])
	var breakpoints []struct {
		Level                   int      `json:"mLevel"`
		BonusPerLevelAtAndAfter *float64 `json:"mBonusPerLevelAtAndAfter"`
		AdditionalBonus         *float64 `json:"mAdditionalBonusAtThisLevel"`
	}
	if len(part["mBreakpoints"]) > 0 && json.Unmarshal(part["mBreakpoints"], &breakpoints) != nil {
		return 0, 0, false
	}
	value := start
	for level := 2; level <= arenaMaximumChampionLevel; level++ {
		for _, breakpoint := range breakpoints {
			if breakpoint.Level != level {
				continue
			}
			if breakpoint.BonusPerLevelAtAndAfter != nil {
				rate = *breakpoint.BonusPerLevelAtAndAfter
			}
			if breakpoint.AdditionalBonus != nil {
				value += *breakpoint.AdditionalBonus
			}
		}
		value += rate
	}
	return start, value, true
}

func arenaMinMaxDataValues(part map[string]json.RawMessage, dataValues map[string]json.RawMessage) (float64, float64, bool) {
	var minimum, maximum string
	for key, raw := range part {
		if key == "__type" {
			continue
		}
		var name string
		if json.Unmarshal(raw, &name) != nil || name == "" {
			return 0, 0, false
		}
		switch {
		case strings.HasSuffix(name, "Min"):
			minimum = name
		case strings.HasSuffix(name, "Max"):
			maximum = name
		default:
			return 0, 0, false
		}
	}
	if minimum == "" || maximum == "" {
		return 0, 0, false
	}
	low, lowOK := arenaDataValueNumber(dataValues[minimum])
	high, highOK := arenaDataValueNumber(dataValues[maximum])
	if !lowOK || !highOK {
		return 0, 0, false
	}
	return low, high, true
}

func arenaCalculationStatLabel(part map[string]json.RawMessage) (string, bool) {
	stat := 0
	if len(part["mStat"]) > 0 && json.Unmarshal(part["mStat"], &stat) != nil {
		return "", false
	}
	label, ok := arenaCalculationStatNames[stat]
	if !ok {
		return "", false
	}
	formula := 0
	_ = json.Unmarshal(part["mStatFormula"], &formula)
	if formula == 2 && stat == 2 {
		label = "额外" + label
	}
	return label, true
}

func arenaRawFloat(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var value float64
	if json.Unmarshal(raw, &value) != nil {
		return 0, false
	}
	return value, true
}

// Anything that would render as 0 after formatting carries no information and
// only adds noise like "(+0%法术强度)".
func arenaNegligible(value float64) bool {
	return math.Abs(value) < 0.05
}

func arenaCalculationNumberPart(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var part map[string]json.RawMessage
	if json.Unmarshal(raw, &part) != nil {
		return 0, false
	}
	var kind string
	if json.Unmarshal(part["__type"], &kind) != nil || kind != "NumberCalculationPart" {
		return 0, false
	}
	return arenaRawFloat(part["mNumber"])
}

// Seven-element arrays are indexed by augment level and index 0 is a stale
// duplicate slot; index 1 is the shipped level-1 value.
func arenaDataValueNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var values []float64
	if json.Unmarshal(raw, &values) == nil {
		if len(values) > 1 {
			return values[1], true
		}
		if len(values) == 1 {
			return values[0], true
		}
		return 0, false
	}
	return arenaRawFloat(raw)
}

func arenaDataValueString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	return ""
}

// Float32 data values arrive as 0.030000001, so round to one decimal before
// deciding whether the number is whole — otherwise 3% renders as "3.0%".
func formatArenaValue(value float64) string {
	rounded := math.Round(value*10) / 10
	if math.Abs(rounded-math.Round(rounded)) < 1e-9 {
		return strconv.FormatInt(int64(math.Round(rounded)), 10)
	}
	return strconv.FormatFloat(rounded, 'f', 1, 64)
}

func arenaCDragonRarity(value int) string {
	return normalizeAugmentRarity(value)
}

func mergeGameplayAugmentMetadata(base, supplement []gameplayAugment) []gameplayAugment {
	result := append([]gameplayAugment(nil), base...)
	indexByID := make(map[int64]int, len(result))
	for index, item := range result {
		indexByID[item.ID] = index
	}
	for _, extra := range supplement {
		index, ok := indexByID[extra.ID]
		if !ok {
			indexByID[extra.ID] = len(result)
			result = append(result, extra)
			continue
		}
		item := &result[index]
		if strings.TrimSpace(item.Name) == "" {
			item.Name = extra.Name
		}
		if strings.TrimSpace(item.Description) == "" {
			item.Description = extra.Description
		}
		if strings.TrimSpace(item.Rarity) == "" {
			item.Rarity = extra.Rarity
		}
		if strings.TrimSpace(item.IconPath) == "" {
			item.IconPath = extra.IconPath
		}
		if strings.TrimSpace(item.FallbackIconPath) == "" {
			item.FallbackIconPath = extra.FallbackIconPath
		}
	}
	return result
}

func communityDragonGameAssetPath(value string) string {
	const prefix = "/lol-game-data/assets/"
	value = sanitizeAssetPath(value)
	if len(value) <= len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return ""
	}
	relative := strings.ToLower(value[len(prefix):])
	if len(relative) > len("assets/") && strings.EqualFold(relative[:len("assets/")], "assets/") {
		return "/latest/game/" + relative
	}
	return "/latest/plugins/rcp-be-lol-game-data/global/default/" + relative
}

func arenaAugmentGroups(groups []opggArenaAugmentGroup, catalog []gameplayAugment) []arenaAugmentGroup {
	metadata := make(map[int64]gameplayAugment, len(catalog))
	for _, item := range catalog {
		metadata[item.ID] = item
	}
	result := make([]arenaAugmentGroup, 0, len(groups))
	for _, group := range groups {
		rows := make([]championMetricRow, 0, len(group.Augments))
		for _, item := range group.Augments {
			if item.ID <= 0 {
				continue
			}
			id := int64(item.ID)
			meta, ok := metadata[id]
			iconSource, iconPath := augmentMetadataImage(meta.IconPath)
			name := meta.Name
			if strings.TrimSpace(name) == "" {
				name = arenaAugmentFallbackName(item.ID)
			}
			asset := championAsset{ID: int(id), Kind: "arena-augment", Name: name, Description: meta.Description}
			if ok && iconPath != "" {
				asset.Source = iconSource
				asset.Path = iconPath
				if iconSource == "communitydragon" {
					asset.FallbackPath = communityDragonGameAssetPath(meta.FallbackIconPath)
				}
			}
			rarityCode, rarityOK := map[int]int{1: 0, 4: 1, 8: 2}[group.Rarity]
			rarity := "unknown"
			if rarityOK {
				rarity = normalizeAugmentRarity(rarityCode)
			}
			rows = append(rows, championMetricRow{
				Assets: []championAsset{asset}, Rarity: rarity, PickRate: fractionToPercent(item.PickRate), WinRate: firstPositive(fractionToPercent(item.WinRate), percentOf(item.Win, item.Play)), Games: item.Play,
				AveragePlacement: arenaAverage(float64(item.TotalPlace), item.Play), FirstPlaceRate: percentOf(item.FirstPlace, item.Play),
			})
		}
		if len(rows) > 0 {
			result = append(result, arenaAugmentGroup{Rarity: group.Rarity, Rows: rows})
		}
	}
	return result
}

func arenaAugmentFallbackName(id int) string {
	// Keep the legacy placeholder for entries missing from the localized
	// catalog so older payloads remain compatible; known legacy IDs get their
	// real localized name instead of exposing a misleading numeric label.
	if name, ok := map[int]string{2008: "负重爆气"}[id]; ok {
		return name
	}
	return "海克斯 " + strconv.Itoa(id)
}

func flattenArenaAugmentGroups(groups []arenaAugmentGroup, limit int) []championMetricRow {
	rows := make([]championMetricRow, 0)
	for _, group := range groups {
		rows = append(rows, group.Rows...)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].PickRate > rows[j].PickRate })
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

func applyLocalArenaAugmentGrades(groups []arenaAugmentGroup) {
	type rowRef struct {
		group int
		row   int
	}
	refs := make([]rowRef, 0)
	for groupIndex := range groups {
		for rowIndex := range groups[groupIndex].Rows {
			refs = append(refs, rowRef{group: groupIndex, row: rowIndex})
		}
	}
	sort.SliceStable(refs, func(i, j int) bool {
		left := groups[refs[i].group].Rows[refs[i].row]
		right := groups[refs[j].group].Rows[refs[j].row]
		return left.PickRate > right.PickRate
	})
	graded := make([]championMetricRow, len(refs))
	for index, ref := range refs {
		graded[index] = groups[ref.group].Rows[ref.row]
	}
	applyLocalAugmentGrades(graded)
	for index, ref := range refs {
		// Score is reserved for an upstream value; the temporary local percentile
		// only contributes Grade and must not become a displayed score.
		groups[ref.group].Rows[ref.row].Grade = graded[index].Grade
	}
}

func firstPositiveInt(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func (p *championProvider) structuredSynergies(subjectID int, values []opggSynergy) []arenaTeamComposition {
	p.mu.Lock()
	metadata := make(map[int]championMetadata, len(p.championMeta))
	for id, item := range p.championMeta {
		metadata[id] = item
	}
	p.mu.Unlock()
	subject := metadata[subjectID]
	result := make([]arenaTeamComposition, 0, min(10, len(values)))
	for _, value := range values {
		mate := metadata[value.ChampionID]
		if subject.ID == 0 || mate.ID == 0 || value.Play <= 0 {
			continue
		}
		result = append(result, arenaTeamComposition{Champions: []arenaTeamChampion{arenaTeamChampionFromMeta(subject), arenaTeamChampionFromMeta(mate)}, AveragePlacement: arenaAverage(float64(value.TotalPlace), value.Play), FirstPlaceRate: percentOf(value.FirstPlace, value.Play), PickRate: fractionToPercent(value.PickRate), WinRate: percentOf(value.Win, value.Play), Games: value.Play})
		if len(result) == 10 {
			break
		}
	}
	return result
}

func arenaTeamChampionFromMeta(meta championMetadata) arenaTeamChampion {
	return arenaTeamChampion{ID: meta.ID, Key: meta.Key, Name: meta.NameZH, ImageSource: meta.ImageSource, ImagePath: meta.ImagePath}
}

func normalizeArenaAugmentDescriptions(arenaData []byte) ([]gameplayAugment, error) {
	var arenaPayload struct {
		Augments []struct {
			ID           int64                      `json:"id"`
			Name         string                     `json:"name"`
			Desc         string                     `json:"desc"`
			Tooltip      string                     `json:"tooltip"`
			IconLarge    string                     `json:"iconLarge"`
			Rarity       int                        `json:"rarity"`
			DataValues   map[string]json.RawMessage `json:"dataValues"`
			Calculations map[string]json.RawMessage `json:"calculations"`
		} `json:"augments"`
	}
	if err := json.Unmarshal(arenaData, &arenaPayload); err != nil {
		return nil, err
	}
	supplement := make([]gameplayAugment, 0, len(arenaPayload.Augments))
	for _, item := range arenaPayload.Augments {
		if item.ID <= 0 {
			continue
		}
		iconPath := strings.TrimSpace(strings.ReplaceAll(item.IconLarge, "\\", "/"))
		if !strings.HasPrefix(strings.ToLower(iconPath), "assets/") || strings.Contains(iconPath, "..") {
			iconPath = ""
		} else {
			iconPath = "/lol-game-data/assets/" + iconPath
		}
		iconPath, fallbackIconPath := normalizeAugmentIconPaths(iconPath)
		description := renderArenaAugmentDescription(item.Desc, item.DataValues, item.Calculations)
		if description == "" {
			description = renderArenaAugmentDescription(item.Tooltip, item.DataValues, item.Calculations)
		}
		supplement = append(supplement, gameplayAugment{
			ID: item.ID, Name: strings.TrimSpace(item.Name), Description: description,
			Rarity: arenaCDragonRarity(item.Rarity), IconPath: iconPath, FallbackIconPath: fallbackIconPath,
		})
	}
	return supplement, nil
}
