package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMatchCount         = 20
	maximumMatchCount         = 50
	maximumSummaryMatchCount  = 100
	maximumMatchStart         = 10000
	sgpCompletionRecentLimit  = 20
	sgpCompletionFailureLimit = 10
	gameplayReferenceCacheMax = 4096
	livePlayerMatchesCacheMax = 256
	livePremadeMinSharedGames = 5
	livePlayerMatchesCacheTTL = 45 * time.Second
	liveRosterConcurrency     = 6
	liveClientPlayerListURL   = "https://127.0.0.1:2999/liveclientdata/playerlist"
	liveClientAllGameDataURL  = "https://127.0.0.1:2999/liveclientdata/allgamedata"
	liveClientRetryDelay      = 3 * time.Second
)

var liveClientDataHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // Live Client Data uses a self-signed loopback certificate.
			MinVersion:         tls.VersionTLS12,
		},
		DisableKeepAlives: true,
	},
	Timeout: 1500 * time.Millisecond,
}

var playerReferencePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

var (
	diagnosticURLPattern        = regexp.MustCompile(`https?://[^\s"']+`)
	diagnosticIdentifierPattern = regexp.MustCompile(`(?i)(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[A-Za-z0-9_-]{40,128})`)
)

// Riot's hidden champ-select UUID is reversible with the same fixed XOR mask
// used by LeagueAkari's MIT-licensed magic compatibility addon. Keeping the
// transform in Go avoids loading an opaque native binary and keeps the real
// PUUID inside the authenticated backend.
var hiddenPlayerUUIDMask = [16]byte{0x81, 0x70, 0x76, 0xa9, 0xf4, 0x51, 0x50, 0x9b, 0x95, 0x98, 0x68, 0x13, 0xce, 0x91, 0x17, 0xe7}

type gameplayOverviewRequest struct {
	ExactRiotID  bool   `json:"exactRiotId,omitempty"`
	Background   bool   `json:"background,omitempty"`
	StartTime    int64  `json:"startTime,omitempty"`
	EndTime      int64  `json:"endTime,omitempty"`
	ExpectedTier string `json:"expectedTier,omitempty"`
	PlayerRef    string `json:"playerRef"`
	GameName     string `json:"gameName"`
	TagLine      string `json:"tagLine"`
	// Region 指定 Riot 平台（如 kr、jp1）；非空平台走对应 Riot API；
	// 留空表示国服，继续通过本机客户端查询。
	Region string `json:"region"`
	// ServerID 是国服子服务器（例如 HN1）；韩服必须留空。
	ServerID     string `json:"serverId"`
	Count        int    `json:"count"`
	BegIndex     int    `json:"begIndex"`
	Force        bool   `json:"force,omitempty"`
	RetryDetails bool   `json:"retryDetails,omitempty"`
	FreshHistory *bool  `json:"freshHistory,omitempty"`
	CheckLatest  bool   `json:"checkLatest,omitempty"`
	ExpectGameID string `json:"expectGameId,omitempty"`
	// MatchFilter is normalized server-side and mapped to the documented SGP
	// tag contract. Raw upstream query parameters are never accepted.
	MatchFilter string `json:"matchFilter,omitempty"`
}

type gameplayPagination struct {
	BegIndex             int    `json:"begIndex"`
	Count                int    `json:"count"`
	Total                int    `json:"total,omitempty"`
	HasMore              bool   `json:"hasMore"`
	Partial              bool   `json:"partial,omitempty"`
	BudgetExceeded       bool   `json:"budgetExceeded,omitempty"`
	Filter               string `json:"filter,omitempty"`
	ServerFiltered       bool   `json:"serverFiltered,omitempty"`
	FilterFallback       bool   `json:"filterFallback,omitempty"`
	FilterFallbackReason string `json:"filterFallbackReason,omitempty"`
	HistoryServiceDown   bool   `json:"historyServiceDown,omitempty"`
	LocalHasMore         bool   `json:"localHasMore,omitempty"`
}

var overviewSoftBudget = 18 * time.Second

type overviewPhasesContextKey struct{}

type overviewPhaseTimings struct {
	mu      sync.Mutex
	started time.Time
	last    time.Time
	values  map[string]int64
	spans   map[string][]overviewPhaseSpan
}

type overviewPhaseSpan struct {
	started  time.Time
	finished time.Time
}

var overviewPhaseNames = []string{
	"identity", "queue_labels", "champion_names", "detailed_matches", "season_snapshot",
	"ranks", "mastery", "recent_ranked", "recent_players", "serialize",
	"account", "summoner", "matchIDs", "details", "opgg-historical",
}

func newOverviewPhaseTimings(started time.Time) *overviewPhaseTimings {
	values := make(map[string]int64, len(overviewPhaseNames)+1)
	for _, name := range overviewPhaseNames {
		values[name] = 0
	}
	return &overviewPhaseTimings{started: started, last: started, values: values, spans: make(map[string][]overviewPhaseSpan)}
}

func (p *overviewPhaseTimings) mark(name string) {
	if p == nil {
		return
	}
	now := time.Now()
	p.mu.Lock()
	p.values[name] += now.Sub(p.last).Milliseconds()
	p.last = now
	p.mu.Unlock()
}

// markSpan records an independently measured phase. Unlike mark, it is safe to
// call from concurrent overview workers and therefore does not pretend that
// overlapping upstream requests were serialized.
func (p *overviewPhaseTimings) markSpan(name string, started, finished time.Time) {
	if p == nil || started.IsZero() || finished.Before(started) {
		return
	}
	p.mu.Lock()
	p.values[name] += finished.Sub(started).Milliseconds()
	p.spans[name] = append(p.spans[name], overviewPhaseSpan{started: started, finished: finished})
	p.mu.Unlock()
}

// advance closes the overview assembly interval without assigning parallel
// upstream wait time to a local calculation or to JSON serialization.
func (p *overviewPhaseTimings) advance() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.last = time.Now()
	p.mu.Unlock()
}

func (p *overviewPhaseTimings) snapshot(now time.Time) map[string]any {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Attribute the tiny tail after the last explicit mark to serialization so
	// every millisecond is accounted for and total stays directly comparable.
	p.values["serialize"] += now.Sub(p.last).Milliseconds()
	p.last = now
	result := make(map[string]any, len(p.values)+2)
	for _, name := range overviewPhaseNames {
		result[name] = p.values[name]
	}
	result["total"] = now.Sub(p.started).Milliseconds()
	spans := make(map[string][][2]int64, len(p.spans))
	for name, entries := range p.spans {
		for _, entry := range entries {
			spans[name] = append(spans[name], [2]int64{
				entry.started.Sub(p.started).Milliseconds(),
				entry.finished.Sub(p.started).Milliseconds(),
			})
		}
	}
	result["spans"] = spans
	return result
}

func overviewPhasesFromContext(ctx context.Context) *overviewPhaseTimings {
	if ctx == nil {
		return nil
	}
	phases, _ := ctx.Value(overviewPhasesContextKey{}).(*overviewPhaseTimings)
	return phases
}

type participantCompletenessSummary struct {
	Incomplete            int
	SingleParticipant     int
	MinParticipants       int
	MaxParticipants       int
	MissingPlayerRefs     int
	GamesMissingPlayerRef int
	Counts                map[int]int
	// 补位候选的证据计数，只统计召唤师峡谷单双排/灵活组排：Candidates 是
	// **候选**人数（未经真机验证，不等于真实补位。旧名带「已打标签」含义，
	// 但开关关闭时一个标签都不会打，那是假陈述，故按 R119 台账工单 P3-1
	// 改成中性名）；PositionMismatch 是两个推算位置都有值但不一致的人数；
	// NoEvidence 是整场缺少可用位置证据、因而整场降级不出标签的场次数。
	// 三个数字由 autofillDiagnosticFields 统一拼进 sgp_match_history_* 与
	// sgp_summary_history_* 诊断事件，供真机核验；计数走 riotAutofillCandidates，
	// 因此标签总开关关闭时仍然照常产出。
	AutofillCandidates int
	PositionMismatch   int
	AutofillNoEvidence int
}

const (
	overviewHeadScopeMatchesOnly = "matches-only"
	overviewHeadScopeFull        = "full"
)

// overviewHeadMatchesOnlyWire 仅包含对局列表与查新元数据的精简线协议，
// 避免在 matches-only 模式下序列化零值 player/recentRanked/overall 等字段覆盖前端已有状态。
type overviewHeadMatchesOnlyWire struct {
	HeadScope          string               `json:"headScope"`
	Matches            []any                `json:"matches"`
	Capabilities       []EndpointCapability `json:"capabilities,omitempty"`
	Pagination         gameplayPagination   `json:"pagination"`
	CheckedLatest      bool                 `json:"checkedLatest,omitempty"`
	Unchanged          bool                 `json:"unchanged,omitempty"`
	NewMatchesCount    int                  `json:"newMatchesCount,omitempty"`
	ReplaceMatches     bool                 `json:"replaceMatches,omitempty"`
	HistoryFetchedAtMs int64                `json:"historyFetchedAtMs,omitempty"`
}

func overviewHeadMatchesOnlyPayload(value gameplayOverview) overviewHeadMatchesOnlyWire {
	return overviewHeadMatchesOnlyWire{
		HeadScope:          overviewHeadScopeMatchesOnly,
		Matches:            overviewListMatches(value.Matches),
		Capabilities:       value.Capabilities,
		Pagination:         value.Pagination,
		CheckedLatest:      value.CheckedLatest,
		Unchanged:          value.Unchanged,
		NewMatchesCount:    value.NewMatchesCount,
		ReplaceMatches:     value.ReplaceMatches,
		HistoryFetchedAtMs: value.HistoryFetchedAtMs,
	}
}

type gameplayOverview struct {
	HeadScope           string                   `json:"headScope,omitempty"`
	MatchesDelta        bool                     `json:"matchesDelta,omitempty"`
	Unchanged           bool                     `json:"unchanged,omitempty"`
	CheckedLatest       bool                     `json:"checkedLatest,omitempty"`
	NewMatchesCount     int                      `json:"newMatchesCount,omitempty"`
	ReplaceMatches      bool                     `json:"replaceMatches,omitempty"`
	HistoryFetchedAtMs  int64                    `json:"historyFetchedAtMs,omitempty"`
	SeasonStart         time.Time                `json:"seasonStart"`
	HistoryGeneration   uint64                   `json:"historyGeneration,omitempty"`
	HistoryRequested    int                      `json:"historyRequested,omitempty"`
	HistoryLoaded       int                      `json:"historyLoaded,omitempty"`
	ExpectedGamePresent *bool                    `json:"expectedGamePresent,omitempty"`
	LatestAllGameID     string                   `json:"latestAllGameId,omitempty"`
	ProfilePending      bool                     `json:"profilePending,omitempty"`
	Player              gameplayPlayer           `json:"player"`
	Ranks               []gameplayRank           `json:"ranks"`
	HistoricalRanks     []gameplayHistoricalRank `json:"historicalRanks,omitempty"`
	// 国服 SGP 只提供上赛季和历史最高，不等同于韩服的多赛段 HistoricalRanks。
	RankMilestones           *gameplayRankMilestones             `json:"rankMilestones,omitempty"`
	RecentRanked             gameplayRecentRankedSummary         `json:"recentRanked"`
	Ability                  *gameplayAbilityProfile             `json:"ability,omitempty"`
	Overall                  gameplayAggregate                   `json:"overall"`
	ChampionStats            []gameplayChampionStat              `json:"championStats"`
	SeasonChampionStats      []gameplaySeasonChampionStat        `json:"seasonChampionStats,omitempty"`
	SeasonStatsProgress      seasonStatsProgress                 `json:"seasonStatsProgress,omitempty"`
	SeasonOverall            gameplayAggregate                   `json:"seasonOverall,omitempty"`
	Positions                []gameplayPositionStat              `json:"positions"`
	RankedQueues             map[string]gameplayRankedQueueStats `json:"rankedQueues,omitempty"`
	MasteryChampionCount     *int                                `json:"masteryChampionCount,omitempty"`
	Masteries                []gameplayMastery                   `json:"masteries"`
	RecentPlayersSampleGames int                                 `json:"recentPlayersSampleGames"`
	RecentPlayers            []gameplayRecentPlayer              `json:"recentPlayers"`
	ActivityHours            []int                               `json:"activityHours"`
	Matches                  []gameplayMatch                     `json:"matches"`
	Pagination               gameplayPagination                  `json:"pagination"`
	Capabilities             []EndpointCapability                `json:"capabilities"`
}

type gameplayRankedQueueStats struct {
	SeasonGames        int                          `json:"seasonGames,omitempty"`
	RecentRanked       *gameplayRecentRankedSummary `json:"recentRanked,omitempty"`
	Ability            *gameplayAbilityProfile      `json:"ability,omitempty"`
	AbilitySampleGames int                          `json:"abilitySampleGames"`
	Positions          []gameplayPositionStat       `json:"positions"`
	PositionQueueID    int64                        `json:"positionQueueId,omitempty"`
	PositionQueueLabel string                       `json:"positionQueueLabel,omitempty"`
}

type gameplayPlayer struct {
	Taggable             bool              `json:"taggable"`
	ProPlayer            *proIdentityBadge `json:"proPlayer,omitempty"`
	PlayerRef            string            `json:"playerRef,omitempty"`
	DisplayName          string            `json:"displayName"`
	GameName             string            `json:"gameName,omitempty"`
	TagLine              string            `json:"tagLine,omitempty"`
	ProfileIconID        int64             `json:"profileIconId,omitempty"`
	SummonerLevel        int64             `json:"summonerLevel,omitempty"`
	BackgroundSkinID     int64             `json:"backgroundSkinId,omitempty"`
	BackgroundSkinName   string            `json:"backgroundSkinName,omitempty"`
	BackgroundSource     string            `json:"backgroundSource,omitempty"`
	BackgroundPath       string            `json:"backgroundPath,omitempty"`
	BackgroundPosterPath string            `json:"backgroundPosterPath,omitempty"`
	BackgroundVideoPath  string            `json:"backgroundVideoPath,omitempty"`
	// Region 标注该玩家所属 Riot 平台（如 kr、jp1），
	// 空值表示国服（本机客户端）。两个服务器的玩家互不相通。
	Region string `json:"region,omitempty"`
	// ServerID / ServerName 明确标注国服子服务器。稳定账号标识仍只在
	// 后端保存，渲染层拿到的 PlayerRef 是会话级匿名引用。
	ServerID   string `json:"serverId,omitempty"`
	ServerName string `json:"serverName,omitempty"`
	Hidden     bool   `json:"hidden"`
	// PrivateHistory 表示玩家在客户端里开启了“隐藏战绩”；身份正常展示，
	// 界面在名称旁标注“隐藏战绩”标签。
	PrivateHistory bool `json:"privateHistory,omitempty"`
	// Autofill is a direct fact from this match's own champ-select myTeam.
	Autofill  bool `json:"autofill,omitempty"`
	IsCurrent bool `json:"isCurrent"`
	reference gameplayReference
}

// gameplayReference is retained only inside the authenticated backend. It
// keeps enough identity hints to continue loading match data when the client
// hides a player's visible name or exposes an obfuscated champ-select ID.
type gameplayReference struct {
	ExactRiotID         bool
	RiotCredentialScope string
	TagSource           string
	TagVisibilityKnown  bool // only fresh live identity may clear hidden status
	TagBlocked          bool // hidden or unresolved live identity: never expose personal tags
	ClientIdentity      bool // PUUID came from LCU, not the public Riot API
	OPGGIdentity        bool // resolve by Riot ID before sending to our Riot API project
	PlayerRef           string
	AlternatePlayerRef  string
	SummonerID          int64
	AlternateSummonerID int64
	DisplayName         string
	GameName            string
	TagLine             string
	ProfileIconID       int64
	SummonerLevel       int64
	// Region 标记玩家所属 Riot 平台并隔离匿名引用作用域，
	// 后续点击继续查询时无需本机客户端。空值表示国服（本机客户端）。
	Region   string
	ServerID string
	Privacy  string
}

type gameplayRank struct {
	QueueType         string `json:"queueType"`
	QueueLabel        string `json:"queueLabel"`
	Tier              string `json:"tier,omitempty"`
	Division          string `json:"division,omitempty"`
	LeaguePoints      int    `json:"leaguePoints"`
	Wins              int    `json:"wins"`
	OfficialWins      int    `json:"officialWins"`
	Losses            int    `json:"losses"`
	WinRate           int    `json:"winRate"`
	RecordSource      string `json:"recordSource"`
	RecordPending     bool   `json:"recordPending"`
	RecordSplitStart  int64  `json:"recordSplitStart,omitempty"`
	RecordSplitSource string `json:"recordSplitSource,omitempty"`
	RecordSplitID     int    `json:"recordSplitId,omitempty"`
	RecordSplitLabel  string `json:"recordSplitLabel,omitempty"`
	RecordSplitFrom   string `json:"recordSplitFrom,omitempty"`
	countryRank       bool
	Provisional       bool `json:"provisional"`
	seasonFallback    bool // Internal provenance; never used as an LP baseline.
}

type gameplayHistoricalRank struct {
	Season       string `json:"season"`
	QueueType    string `json:"queueType"`
	Tier         string `json:"tier"`
	Division     string `json:"division,omitempty"`
	LeaguePoints *int   `json:"leaguePoints,omitempty"`
	WinRate      *int   `json:"winRate,omitempty"`
}

type gameplayRankMilestones struct {
	PeakTier       string                       `json:"peakTier,omitempty"`
	PeakDivision   string                       `json:"peakDivision,omitempty"`
	PreviousSeason []gameplayPreviousSeasonRank `json:"previousSeason,omitempty"`
}

type gameplayPreviousSeasonRank struct {
	QueueType   string `json:"queueType"`
	Tier        string `json:"tier"`
	Division    string `json:"division,omitempty"`
	HighestTier string `json:"highestTier,omitempty"`
	HighestDiv  string `json:"highestDivision,omitempty"`
}

type gameplayAbilityProfile struct {
	SampleGames   int                     `json:"sampleGames"`
	BaselineGames int                     `json:"baselineGames"`
	QueueID       int64                   `json:"queueId,omitempty"`
	QueueLabel    string                  `json:"queueLabel,omitempty"`
	Position      string                  `json:"position,omitempty"`
	PositionLabel string                  `json:"positionLabel,omitempty"`
	BaselineLabel string                  `json:"baselineLabel"`
	SourceLabel   string                  `json:"sourceLabel"`
	Metrics       []gameplayAbilityMetric `json:"metrics"`
}

type gameplayAbilityMetric struct {
	Unavailable bool    `json:"unavailable,omitempty"`
	Key         string  `json:"key"`
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Unit        string  `json:"unit,omitempty"`
	Player      float64 `json:"player"`
	Baseline    float64 `json:"baseline"`
	PlayerScore float64 `json:"playerScore"`
	Grade       string  `json:"grade"`
}

type gameplayAggregate struct {
	QueueID     int64   `json:"queueId,omitempty"`
	QueueLabel  string  `json:"queueLabel,omitempty"`
	Games       int     `json:"games"`
	Wins        int     `json:"wins"`
	Losses      int     `json:"losses"`
	WinRate     int     `json:"winRate"`
	Kills       float64 `json:"kills"`
	Deaths      float64 `json:"deaths"`
	Assists     float64 `json:"assists"`
	KDA         float64 `json:"kda"`
	CS          float64 `json:"cs"`
	CSPerMinute float64 `json:"csPerMinute"`
	Sampled     bool    `json:"sampled,omitempty"`
}

type gameplayRecentRankedSummary struct {
	QueueID                int64                     `json:"queueId,omitempty"`
	QueueLabel             string                    `json:"queueLabel,omitempty"`
	Games                  int                       `json:"games"`
	Wins                   int                       `json:"wins"`
	Losses                 int                       `json:"losses"`
	WinRate                int                       `json:"winRate"`
	Kills                  float64                   `json:"kills"`
	Deaths                 float64                   `json:"deaths"`
	Assists                float64                   `json:"assists"`
	KDA                    float64                   `json:"kda"`
	KillParticipation      float64                   `json:"killParticipation"`
	KillParticipationGames int                       `json:"killParticipationGames"`
	Positions              []gameplayPositionWinRate `json:"positions"`
}

type gameplayPositionWinRate struct {
	Position string `json:"position"`
	Label    string `json:"label"`
	Games    int    `json:"games"`
	Wins     int    `json:"wins"`
	WinRate  int    `json:"winRate"`
}

type gameplayChampionStat struct {
	ChampionID   int64   `json:"championId"`
	ChampionName string  `json:"championName"`
	Games        int     `json:"games"`
	Wins         int     `json:"wins"`
	WinRate      int     `json:"winRate"`
	Kills        float64 `json:"kills"`
	Deaths       float64 `json:"deaths"`
	Assists      float64 `json:"assists"`
	KDA          float64 `json:"kda"`
	CS           float64 `json:"cs"`
	CSPerMinute  float64 `json:"csPerMinute"`
}

type gameplayPositionStat struct {
	Position string `json:"position"`
	Label    string `json:"label"`
	Games    int    `json:"games"`
	Share    int    `json:"share"`
}

type gameplayMastery struct {
	ChampionID     int64  `json:"championId"`
	ChampionName   string `json:"championName"`
	ChampionLevel  int64  `json:"championLevel"`
	ChampionPoints int64  `json:"championPoints"`
}

type gameplayRecentPlayer struct {
	Taggable      bool   `json:"taggable"`
	PlayerRef     string `json:"playerRef,omitempty"`
	DisplayName   string `json:"displayName"`
	ProfileIconID int64  `json:"profileIconId,omitempty"`
	Games         int    `json:"games"`
	Hidden        bool   `json:"hidden"`
	reference     gameplayReference
}

type gameplayMatch struct {
	Revision      string `json:"revision,omitempty"`
	TagsAvailable bool   `json:"tagsAvailable,omitempty"`
	GameID        int64  `json:"gameId"`
	CreatedAt     int64  `json:"createdAt"`
	Duration      int64  `json:"duration"`
	// R127 P1-c.2：真正的开局与结束时间（毫秒，来自 gameStartTimestamp /
	// gameEndTimestamp）。CreatedAt 是房间创建时间，只用于展示与排序；韩服平均
	// 段位要用这两个时间去和 OP.GG 的对局记录对齐。
	StartedAt            int64  `json:"startedAt,omitempty"`
	EndedAt              int64  `json:"endedAt,omitempty"`
	QueueID              int64  `json:"queueId"`
	QueueLabel           string `json:"queueLabel"`
	ModeGroup            string `json:"modeGroup"`
	GameMode             string `json:"gameMode,omitempty"`
	GameType             string `json:"gameType,omitempty"`
	MapID                int64  `json:"mapId,omitempty"`
	Result               string `json:"result"`
	SubjectParticipantID int64  `json:"subjectParticipantId,omitempty"`
	// LpDelta 是当前登录玩家这场排位的胜点变化（由本地 LP 追踪器在
	// 对局结束时记录）；历史对局或未记录到的场次没有该字段。
	LpDelta   *int `json:"lpDelta,omitempty"`
	LpPending bool `json:"lpPending,omitempty"`
	// AverageTier 供演示数据和向后兼容使用；生产数据由前端在首屏之后
	// 调用 match-tiers 异步回填，避免慢速外部请求阻塞总览。
	AverageTier    *matchTiersResponse   `json:"averageTier,omitempty"`
	PerkStatsStale bool                  `json:"perkStatsStale,omitempty"`
	Participants   []gameplayParticipant `json:"participants"`
	Teams          []gameplayTeam        `json:"teams"`
}

type gameplayPerkStat struct {
	PerkID int64    `json:"perkId"`
	Vars   [3]int64 `json:"vars"`
}

type gameplayParticipant struct {
	Taggable       bool               `json:"taggable"`
	IsCurrent      bool               `json:"isCurrent,omitempty"`
	ProPlayer      *proIdentityBadge  `json:"proPlayer,omitempty"`
	ParticipantID  int64              `json:"participantId"`
	TeamID         int64              `json:"teamId"`
	PlayerRef      string             `json:"playerRef,omitempty"`
	DisplayName    string             `json:"displayName"`
	GameName       string             `json:"gameName,omitempty"`
	TagLine        string             `json:"tagLine,omitempty"`
	ProfileIconID  int64              `json:"profileIconId,omitempty"`
	ChampionID     int64              `json:"championId"`
	ChampionName   string             `json:"championName"`
	ChampionLevel  int                `json:"championLevel"`
	Spell1ID       int64              `json:"spell1Id,omitempty"`
	Spell2ID       int64              `json:"spell2Id,omitempty"`
	PrimaryStyleID int64              `json:"primaryStyleId,omitempty"`
	SubStyleID     int64              `json:"subStyleId,omitempty"`
	PerkIDs        []int64            `json:"perkIds"`
	PerkStats      []gameplayPerkStat `json:"perkStats,omitempty"`
	AugmentIDs     []int64            `json:"augmentIds,omitempty"`
	ItemIDs        []int64            `json:"itemIds"`
	Position       string             `json:"position,omitempty"`
	Kills          int                `json:"kills"`
	Deaths         int                `json:"deaths"`
	Assists        int                `json:"assists"`
	KDA            float64            `json:"kda"`
	CS             int                `json:"cs"`
	// LaneCS / JungleCS 把补刀拆成小兵与野怪，供“分均补刀”提示展示。
	LaneCS      int     `json:"laneCs"`
	JungleCS    int     `json:"jungleCs"`
	CSPerMinute float64 `json:"csPerMinute"`
	Gold        int     `json:"gold"`
	Damage      int     `json:"damage"`
	DamageTaken *int    `json:"damageTaken,omitempty"`
	VisionScore int     `json:"visionScore"`
	WardsPlaced int     `json:"wardsPlaced"`
	WardsKilled int     `json:"wardsKilled"`
	// Pointer preserves the difference between a real zero and older sources
	// that do not return visionWardsBoughtInGame at all.
	ControlWardsBought *int `json:"controlWardsBought,omitempty"`
	Win                bool `json:"win"`
	Hidden             bool `json:"hidden"`
	MultiKill          int  `json:"multiKill,omitempty"`
	// 斗魂竞技场等多小队模式：SubteamID 是所属小队编号，
	// Placement 是该小队的最终名次（1 为冠军）。
	SubteamID int64 `json:"subteamId,omitempty"`
	Placement int   `json:"placement,omitempty"`
	// Autofill 是「补位」标签的**候选**位，由 riotAutofillFlags 下发。R121 P1-1
	// 起总开关 autofillLabelGate 默认关闭：关闭时恒为 false，JSON 里不出现该键。
	// 判定依据是 match-v5 的 teamPosition 与 individualPosition，而按 Riot 官方
	// 定义这两个字段都是服务器**推算**出来的「最可能打的位置」，既不记录大厅
	// 选位、也不记录是否补位——口径、范围门禁（仅 420/440）与降级规则都写在
	// riotAutofillFlags / riotAutofillCandidates 的注释里。LCU 战绩回退路径没有
	// 这两个字段，因此那条路径恒为 false：宁可不显示，也不用推断值冒充。
	Autofill                       bool        `json:"autofill,omitempty"`
	Keyword                        string      `json:"keyword,omitempty"`
	Score                          *matchScore `json:"score,omitempty"`
	scoreMissing                   map[string]bool
	DamageSelfMitigated            *int `json:"damageSelfMitigated,omitempty"`
	TotalHealsOnTeammates          *int `json:"totalHealsOnTeammates,omitempty"`
	TotalDamageShieldedOnTeammates *int `json:"totalDamageShieldedOnTeammates,omitempty"`
	TimeCCingOthers                *int `json:"timeCCingOthers,omitempty"`
	DamageDealtToBuildings         *int `json:"damageDealtToBuildings,omitempty"`
	TurretTakedowns                *int `json:"turretTakedowns,omitempty"`
	DoubleKills                    *int `json:"doubleKills,omitempty"`
	TripleKills                    *int `json:"tripleKills,omitempty"`
	QuadraKills                    *int `json:"quadraKills,omitempty"`
	PentaKills                     *int `json:"pentaKills,omitempty"`
	DragonTakedowns                *int `json:"dragonTakedowns,omitempty"`
	BaronTakedowns                 *int `json:"baronTakedowns,omitempty"`
	RiftHeraldTakedowns            *int `json:"riftHeraldTakedowns,omitempty"`
	TotalHeal                      *int `json:"totalHeal,omitempty"`
	DamageDealtToTurrets           *int `json:"damageDealtToTurrets,omitempty"`
	SoloKills                      *int `json:"soloKills,omitempty"`
	KnockEnemyIntoTeamAndKill      *int `json:"knockEnemyIntoTeamAndKill,omitempty"`
	KillsNearEnemyTurret           *int `json:"killsNearEnemyTurret,omitempty"`
	KillsUnderOwnTurret            *int `json:"killsUnderOwnTurret,omitempty"`
	MaxCsAdvantageOnLaneOpponent   *int `json:"maxCsAdvantageOnLaneOpponent,omitempty"`
	reference                      gameplayReference
}

type gameplayTeam struct {
	TeamID         int64 `json:"teamId"`
	Win            bool  `json:"win"`
	Kills          int   `json:"kills"`
	Gold           int   `json:"gold"`
	Damage         int   `json:"damage"`
	DamageTaken    int   `json:"damageTaken"`
	VisionScore    int   `json:"visionScore"`
	CS             int   `json:"cs"`
	TowerKills     int   `json:"towerKills"`
	DragonKills    int   `json:"dragonKills"`
	BaronKills     int   `json:"baronKills"`
	InhibitorKills int   `json:"inhibitorKills"`
}

type lcuRankedStats struct {
	Queues   []lcuRankedEntry          `json:"queues"`
	QueueMap map[string]lcuRankedEntry `json:"queueMap"`
}

type lcuRankedEntry struct {
	QueueType                     string `json:"queueType"`
	Tier                          string `json:"tier"`
	Division                      string `json:"division"`
	LeaguePoints                  int    `json:"leaguePoints"`
	Wins                          int    `json:"wins"`
	Losses                        int    `json:"losses"`
	IsProvisional                 bool   `json:"isProvisional"`
	PreviousSeasonEndTier         string `json:"previousSeasonEndTier"`
	PreviousSeasonEndDivision     string `json:"previousSeasonEndDivision"`
	PreviousSeasonHighestTier     string `json:"previousSeasonHighestTier"`
	PreviousSeasonHighestDivision string `json:"previousSeasonHighestDivision"`
	HighestTier                   string `json:"highestTier"`
	HighestDivision               string `json:"highestDivision"`
}

type lcuMatchHistory struct {
	Games struct {
		GameCount int       `json:"gameCount"`
		Games     []lcuGame `json:"games"`
	} `json:"games"`
}

type lcuGame struct {
	GameCreation int64 `json:"gameCreation"`
	// GameCreationDate 是部分客户端版本提供的 ISO 时间字符串；
	// gameCreation 缺失或为 0 时用它兜底，避免界面出现“时间未知”。
	GameCreationDate          string                   `json:"gameCreationDate"`
	GameDuration              int64                    `json:"gameDuration"`
	GameEndedInEarlySurrender bool                     `json:"gameEndedInEarlySurrender"`
	GameEndedInSurrender      bool                     `json:"gameEndedInSurrender"`
	GameID                    int64                    `json:"gameId"`
	GameMode                  string                   `json:"gameMode"`
	GameType                  string                   `json:"gameType"`
	MapID                     int64                    `json:"mapId"`
	QueueID                   int64                    `json:"queueId"`
	ParticipantIdentities     []lcuParticipantIdentity `json:"participantIdentities"`
	Participants              []lcuParticipant         `json:"participants"`
	Teams                     []lcuTeam                `json:"teams"`
}

type lcuParticipantIdentity struct {
	ParticipantID int64 `json:"participantId"`
	Player        struct {
		PUUID                string `json:"puuid"`
		ObfuscatedPUUID      string `json:"obfuscatedPuuid"`
		GameName             string `json:"gameName"`
		TagLine              string `json:"tagLine"`
		SummonerName         string `json:"summonerName"`
		ProfileIcon          int64  `json:"profileIcon"`
		SummonerID           int64  `json:"summonerId"`
		ObfuscatedSummonerID int64  `json:"obfuscatedSummonerId"`
	} `json:"player"`
}

type lcuParticipant struct {
	scoreMissing  map[string]bool
	ChampionID    int64 `json:"championId"`
	ParticipantID int64 `json:"participantId"`
	Spell1ID      int64 `json:"spell1Id"`
	Spell2ID      int64 `json:"spell2Id"`
	TeamID        int64 `json:"teamId"`
	Stats         struct {
		Assists                        int               `json:"assists"`
		ChampLevel                     int               `json:"champLevel"`
		Deaths                         int               `json:"deaths"`
		GoldEarned                     int               `json:"goldEarned"`
		GameEndedInEarlySurrender      bool              `json:"gameEndedInEarlySurrender"`
		GameEndedInSurrender           bool              `json:"gameEndedInSurrender"`
		Item0                          int64             `json:"item0"`
		Item1                          int64             `json:"item1"`
		Item2                          int64             `json:"item2"`
		Item3                          int64             `json:"item3"`
		Item4                          int64             `json:"item4"`
		Item5                          int64             `json:"item5"`
		Item6                          int64             `json:"item6"`
		Kills                          int               `json:"kills"`
		LargestMultiKill               int               `json:"largestMultiKill"`
		NeutralMinionsKilled           int               `json:"neutralMinionsKilled"`
		Perk0                          int64             `json:"perk0"`
		Perk0Var1                      *int64            `json:"perk0Var1"`
		Perk0Var2                      *int64            `json:"perk0Var2"`
		Perk0Var3                      *int64            `json:"perk0Var3"`
		Perk1                          int64             `json:"perk1"`
		Perk1Var1                      *int64            `json:"perk1Var1"`
		Perk1Var2                      *int64            `json:"perk1Var2"`
		Perk1Var3                      *int64            `json:"perk1Var3"`
		Perk2                          int64             `json:"perk2"`
		Perk2Var1                      *int64            `json:"perk2Var1"`
		Perk2Var2                      *int64            `json:"perk2Var2"`
		Perk2Var3                      *int64            `json:"perk2Var3"`
		Perk3                          int64             `json:"perk3"`
		Perk3Var1                      *int64            `json:"perk3Var1"`
		Perk3Var2                      *int64            `json:"perk3Var2"`
		Perk3Var3                      *int64            `json:"perk3Var3"`
		Perk4                          int64             `json:"perk4"`
		Perk4Var1                      *int64            `json:"perk4Var1"`
		Perk4Var2                      *int64            `json:"perk4Var2"`
		Perk4Var3                      *int64            `json:"perk4Var3"`
		Perk5                          int64             `json:"perk5"`
		Perk5Var1                      *int64            `json:"perk5Var1"`
		Perk5Var2                      *int64            `json:"perk5Var2"`
		Perk5Var3                      *int64            `json:"perk5Var3"`
		PerkPrimaryStyle               int64             `json:"perkPrimaryStyle"`
		PerkSubStyle                   int64             `json:"perkSubStyle"`
		StatPerk0                      int64             `json:"statPerk0"`
		StatPerk1                      int64             `json:"statPerk1"`
		StatPerk2                      int64             `json:"statPerk2"`
		PlayerAugment1                 int64             `json:"playerAugment1"`
		PlayerAugment2                 int64             `json:"playerAugment2"`
		PlayerAugment3                 int64             `json:"playerAugment3"`
		PlayerAugment4                 int64             `json:"playerAugment4"`
		PlayerAugment5                 int64             `json:"playerAugment5"`
		PlayerAugment6                 int64             `json:"playerAugment6"`
		PlayerSubteamID                int64             `json:"playerSubteamId"`
		SubteamPlacement               int               `json:"subteamPlacement"`
		TotalDamageDealtToChampions    int               `json:"totalDamageDealtToChampions"`
		PhysicalDamageDealtToChampions *lenientInt       `json:"physicalDamageDealtToChampions,omitempty"`
		MagicDamageDealtToChampions    *lenientInt       `json:"magicDamageDealtToChampions,omitempty"`
		TrueDamageDealtToChampions     *lenientInt       `json:"trueDamageDealtToChampions,omitempty"`
		TotalDamageTaken               *lenientInt       `json:"totalDamageTaken"`
		TotalMinionsKilled             int               `json:"totalMinionsKilled"`
		VisionScore                    int               `json:"visionScore"`
		WardsKilled                    int               `json:"wardsKilled"`
		WardsPlaced                    int               `json:"wardsPlaced"`
		DamageSelfMitigated            *lenientInt       `json:"damageSelfMitigated"`
		TotalHealsOnTeammates          *lenientInt       `json:"totalHealsOnTeammates"`
		TotalDamageShieldedOnTeammates *lenientInt       `json:"totalDamageShieldedOnTeammates"`
		TimeCCingOthers                *lenientInt       `json:"timeCCingOthers"`
		DamageDealtToBuildings         *lenientInt       `json:"damageDealtToBuildings"`
		TurretTakedowns                *lenientInt       `json:"turretTakedowns"`
		DoubleKills                    *lenientInt       `json:"doubleKills"`
		TripleKills                    *lenientInt       `json:"tripleKills"`
		QuadraKills                    *lenientInt       `json:"quadraKills"`
		PentaKills                     *lenientInt       `json:"pentaKills"`
		VisionWardsBoughtInGame        *lenientInt       `json:"visionWardsBoughtInGame"`
		TotalHeal                      *lenientInt       `json:"totalHeal"`
		DamageDealtToTurrets           *lenientInt       `json:"damageDealtToTurrets"`
		Challenges                     lenientChallenges `json:"challenges"`
		Win                            bool              `json:"win"`
	} `json:"stats"`
	Timeline struct {
		Lane string `json:"lane"`
		Role string `json:"role"`
	} `json:"timeline"`
}

type lcuTeam struct {
	TeamID         int64  `json:"teamId"`
	Win            string `json:"win"`
	TowerKills     int    `json:"towerKills"`
	DragonKills    int    `json:"dragonKills"`
	BaronKills     int    `json:"baronKills"`
	InhibitorKills int    `json:"inhibitorKills"`
}

func (a *app) handleGameplayOverview(w http.ResponseWriter, r *http.Request) {
	shape := newOverviewResponseShape()
	w = &overviewShapeWriter{w, shape}
	defer func() { a.recordOverviewShape(shape, time.Now()) }()
	progressSeen := make(map[int64]string)
	if r.Header.Get("X-Overview-No-Reference") == "1" {
		progressSeen = nil
	}
	a.mu.RLock()
	warmClient := a.lcu
	a.mu.RUnlock()
	a.goSafe("overview-icon-warm", func() {
		if a.waitConnectionPriority(a.licenseBusinessContext(), warmClient) {
			a.scheduleItemIconWarmup(true)
		}
	})
	loadStarted := time.Now()
	request := gameplayOverviewRequest{Count: defaultMatchCount}
	stream := false
	loadCost := &overviewLoadCost{}
	phases := newOverviewPhaseTimings(loadStarted)
	timeout := a.overviewTimeout
	if timeout == nil {
		timeout = context.WithTimeout
	}
	budget := overviewSoftBudget
	if strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		budget = 180 * time.Second
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}
	budgetContext, cancelBudget := timeout(r.Context(), budget)
	budgetContext = context.WithValue(budgetContext, overviewRequestContextKey{}, r.Context())
	defer cancelBudget()
	requestContext, scoreBatch := newMatchScoreBatch(budgetContext)
	defer a.finishMatchScoreBatch(scoreBatch)
	requestContext = context.WithValue(requestContext, overviewLoadCostContextKey{}, loadCost)
	requestContext = context.WithValue(requestContext, overviewPhasesContextKey{}, phases)
	r = r.WithContext(requestContext)
	defer func() {
		finishedAt := time.Now()
		requests, bytes, historyCalls, historyCacheHits := loadCost.snapshot()
		a.recordDiagnostic(map[string]any{
			"event": "overview_load_cost", "beg_index": request.BegIndex, "stream": stream, "sgp_requests": requests, "sgp_bytes": bytes,
			"sgp_history_calls": historyCalls, "sgp_history_cache_hits": historyCacheHits,
			"duration_ms": finishedAt.Sub(loadStarted).Milliseconds(),
		})
		a.recordDiagnostic(map[string]any{"event": "overview_phases_ms", "beg_index": request.BegIndex, "stream": stream, "load_phases_ms": phases.snapshot(finishedAt)})
	}()
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "查询参数无效", http.StatusBadRequest)
			return
		}
	} else {
		if raw := r.URL.Query().Get("count"); raw != "" {
			request.Count, _ = strconv.Atoi(raw)
		}
		if raw := r.URL.Query().Get("begIndex"); raw != "" {
			request.BegIndex, _ = strconv.Atoi(raw)
		}
		request.StartTime, _ = strconv.ParseInt(r.URL.Query().Get("startTime"), 10, 64)
		request.EndTime, _ = strconv.ParseInt(r.URL.Query().Get("endTime"), 10, 64)
		request.MatchFilter = r.URL.Query().Get("matchFilter")
		request.ExpectGameID = r.URL.Query().Get("expectGameId")
		request.Force = r.URL.Query().Get("force") == "1" || strings.EqualFold(r.URL.Query().Get("force"), "true")
		if raw := r.URL.Query().Get("checkLatest"); raw == "1" || strings.EqualFold(raw, "true") {
			request.CheckLatest = true
		} else if raw := r.URL.Query().Get("quickCheck"); raw == "1" || strings.EqualFold(raw, "true") {
			request.CheckLatest = true
		}
	}
	if value := r.URL.Query().Get("freshHistory"); value != "" {
		fresh := value == "1" || strings.EqualFold(value, "true")
		request.FreshHistory = &fresh
	} else if value := r.URL.Query().Get("fresh"); value != "" && request.FreshHistory == nil {
		fresh := value == "1" || strings.EqualFold(value, "true")
		request.FreshHistory = &fresh
	}
	if value := r.URL.Query().Get("checkLatest"); value == "1" || strings.EqualFold(value, "true") {
		request.CheckLatest = true
	} else if value := r.URL.Query().Get("quickCheck"); value == "1" || strings.EqualFold(value, "true") {
		request.CheckLatest = true
	}
	if request.StartTime > 0 && request.EndTime >= request.StartTime {
		r = r.WithContext(context.WithValue(r.Context(), riotHistoryTimeRangeKey{}, riotHistoryTimeRange{request.StartTime, request.EndTime}))
	}
	if request.FreshHistory != nil {
		r = r.WithContext(context.WithValue(r.Context(), overviewFreshHistoryKey{}, *request.FreshHistory))
	}
	if request.RetryDetails {
		r = r.WithContext(context.WithValue(r.Context(), overviewRetryDetailsKey{}, true))
		r = r.WithContext(context.WithValue(r.Context(), riotRequestSourceKey{}, "supplement"))
	}
	if !request.RetryDetails && (request.Force || r.URL.Query().Get("force") == "1") && a.champions != nil {
		if _, source := riotUserKeys.effective(); source == "relay" && (isRiotRegion(request.Region) && (request.PlayerRef != "" || request.GameName != "")) {
			a.goSafe("overview.force-probe", func() {
				_, _ = riotRelays.ensureForce(context.Background(), a.champions.httpClient(), func(event map[string]any) {
					a.recordDiagnostic(event)
					if event["event"] == "riot-relay-recovered" {
						a.broadcastEvent(`{"type":"riot-relay-recovered"}`)
					}
				}, true)
			})
		}
	}
	request.PlayerRef = strings.TrimSpace(request.PlayerRef)
	if request.PlayerRef != "" && !validPlayerReference(request.PlayerRef) {
		http.Error(w, "玩家标识无效", http.StatusBadRequest)
		return
	}
	reference := gameplayReference{PlayerRef: request.PlayerRef}
	if request.PlayerRef != "" {
		resolved, ok := a.resolveGameplayReferenceDetails(request.PlayerRef)
		if !ok {
			http.Error(w, "玩家引用已失效，请从对局列表重新打开", http.StatusNotFound)
			return
		}
		reference = resolved
	}
	request.Count = clampMatchCount(request.Count)
	request.BegIndex = clampMatchStart(request.BegIndex)
	request.MatchFilter = normalizeGameplayMatchFilter(request.MatchFilter)
	if request.ExpectGameID != "" {
		id, valid := normalizeExpectedGameID(request.ExpectGameID)
		if !valid || request.BegIndex != 0 {
			http.Error(w, "对局标识无效", http.StatusBadRequest)
			return
		}
		request.ExpectGameID = id
		request.Force = true
		r = r.WithContext(context.WithValue(r.Context(), overviewFreshHistoryKey{}, true))
		r = r.WithContext(context.WithValue(r.Context(), overviewAllHistoryKey{}, &overviewAllHistory{}))
	}
	request.GameName = strings.TrimSpace(request.GameName)
	request.TagLine = strings.TrimSpace(strings.TrimPrefix(request.TagLine, "#"))
	request.Region = strings.ToLower(strings.TrimSpace(request.Region))
	// R346 P8-2：前端国服请求携带 region="cn"（不区分大小写）时等同留空，按国服 SGP/LCU 路由处理；
	// 其余非外服区服仍返回 400「查询区服无效」。
	if request.Region == "cn" {
		request.Region = ""
	}
	if request.Region != "" && !isRiotRegion(request.Region) {
		http.Error(w, "查询区服无效", http.StatusBadRequest)
		return
	}
	if reference.Region != "" && request.Region != "" && reference.Region != request.Region {
		http.Error(w, "玩家引用与所选区服不一致", http.StatusBadRequest)
		return
	}
	rawServerID := strings.TrimSpace(request.ServerID)
	request.ServerID = strings.ToUpper(rawServerID)
	if rawServerID != "" {
		if normalized, ok := normalizeTencentServerID(rawServerID); ok {
			request.ServerID = normalized
		} else {
			http.Error(w, "国服服务器无效", http.StatusBadRequest)
			return
		}
	}
	if reference.ServerID != "" && request.ServerID != "" && !strings.EqualFold(reference.ServerID, request.ServerID) {
		http.Error(w, "玩家引用与所选服务器不一致", http.StatusBadRequest)
		return
	}
	if reference.ServerID == "" && request.ServerID != "" {
		reference.ServerID = request.ServerID
	}
	if request.PlayerRef == "" && request.GameName != "" {
		if len([]rune(request.GameName)) > 40 || len([]rune(request.TagLine)) > 12 {
			http.Error(w, "玩家名称无效", http.StatusBadRequest)
			return
		}
	}
	// 韩服玩家（英雄榜单点击、顶部搜索选择韩服、或此前打开的韩服页签）：
	// 直接走 Riot 官方 API，不依赖本机客户端。
	if isRiotRegion(reference.Region) && !reference.ClientIdentity || (request.PlayerRef == "" && request.GameName != "" && isRiotRegion(request.Region)) {
		if request.ServerID != "" {
			http.Error(w, "外服查询不能指定国服服务器", http.StatusBadRequest)
			return
		}
		if reference.Region == "" {
			reference = gameplayReference{GameName: request.GameName, TagLine: request.TagLine, Region: riotPlatform(request.Region), ExactRiotID: request.ExactRiotID}
		}
		if reference.Region == "kr" {
			a.refreshProIdentityIfNeeded()
		}
		if request.Background {
			r = r.WithContext(withRiotBackground(r.Context()))
		}
		phases.mark("identity")
		stream = request.BegIndex == 0 && strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")
		streamStarted := false
		var emitMu sync.Mutex
		emit := func(value any) {
			emitMu.Lock()
			defer emitMu.Unlock()
			if frame, ok := value.(map[string]any); ok && (frame["type"] == "cards" || frame["type"] == "progress") {
				if partial, ok := frame["overview"].(gameplayOverview); ok {
					frame["overview"] = overviewWireFrame(partial, frame["type"].(string), progressSeen)
				}
			}
			if !streamStarted {
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Cache-Control", "no-store")
				streamStarted = true
			}
			_ = json.NewEncoder(w).Encode(value)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		if stream {
			r = r.WithContext(context.WithValue(r.Context(), riotOverviewProgressKey{}, func(partial gameplayOverview) {
				partial.Pagination.Filter = request.MatchFilter
				partial.Pagination.Partial = true
				emit(map[string]any{"type": "progress", "overview": partial})
			}))
			if r.Header.Get("X-Overview-Cards") == "1" {
				r = r.WithContext(context.WithValue(r.Context(), localOverviewCardsProgressKey{}, func(partial gameplayOverview) {
					partial.Pagination.Filter = request.MatchFilter
					partial.Pagination.Partial = true
					emit(map[string]any{"type": "cards", "overview": partial})
				}))
			}
		}
		var response gameplayOverview
		var err error
		if overviewHeadProbe(r.Context()) || (request.CheckLatest && request.BegIndex == 0) {
			response, err = a.loadRiotOverviewCheckLatest(r.Context(), reference, request.Count, request.MatchFilter, overviewHeadProbe(r.Context()))
		} else {
			effectiveForce := request.Force || (request.FreshHistory != nil && *request.FreshHistory)
			response, err = a.loadRiotOverviewDeduplicated(r.Context(), reference, request.BegIndex, request.Count, effectiveForce, request.MatchFilter)
			if err == nil && response.HistoryFetchedAtMs == 0 {
				response.HistoryFetchedAtMs = a.resolveRiotOverviewFetchedAtMs(r.Context(), reference, request.BegIndex, request.Count, request.MatchFilter)
			}
		}
		phases.mu.Lock()
		phases.last = time.Now()
		phases.mu.Unlock()
		if err != nil {
			if streamStarted {
				emit(struct {
					riotHTTPError
					Type   string `json:"type"`
					Status int    `json:"status"`
				}{riotHTTPErrorBody(err, reference.Region), "error", riotErrorStatus(err)})
			} else {
				writeRiotHTTPError(w, err, reference.Region)
			}
			return
		}
		response.Pagination.Filter = request.MatchFilter
		if request.BegIndex > 0 {
			respondJSON(w, struct {
				riotOverviewPage
				Matches []any `json:"matches"`
			}{riotOverviewPage{response.Player, response.Matches, response.Pagination, response.Capabilities}, overviewListMatches(response.Matches)})
			phases.mark("serialize")
			return
		}
		if response.HeadScope == overviewHeadScopeMatchesOnly {
			respondJSON(w, overviewHeadMatchesOnlyPayload(response))
			phases.mark("serialize")
			return
		}
		a.verifyExpectedOverviewGame(r.Context(), nil, reference, request, &response)
		// Comparison is request-local: never mutate the shared overview cache.
		payload := struct {
			overviewListWire
			ProMismatch bool `json:"proMismatch,omitempty"`
		}{overviewWireFrame(response, "complete", progressSeen), proOverviewMismatch(request.ExpectedTier, response.Ranks)}
		if stream {
			emit(map[string]any{"type": "complete", "overview": payload})
		} else {
			respondJSON(w, payload)
		}
		phases.mark("serialize")
		return
	}
	client, current, err := a.gameplayClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if clientTencentServerID(client) == "" && (request.ServerID != "" || reference.ServerID != "" || request.GameName != "") {
		http.Error(w, "当前客户端服务器未提供国服查询", http.StatusConflict)
		return
	}
	// 按 Riot ID 打开国服玩家（顶部搜索）：当前服务器优先使用 LCU
	// aliases；只有真正跨服时才发现 Riot Client 并通过 SGP 确认归属。
	if request.PlayerRef == "" && request.GameName != "" {
		if request.ServerID == "" {
			_, platform := client.platformInfo()
			request.ServerID, _ = normalizeTencentServerID(platform)
		}
		if request.ServerID == "" {
			http.Error(w, "请选择要查询的国服服务器", http.StatusBadRequest)
			return
		}
		remoteLookup := isRemoteTencentServer(client, request.ServerID)
		resolved, lookupErr := a.resolveTencentRiotID(r.Context(), client, request.GameName, request.TagLine, request.ServerID)
		if lookupErr != nil {
			switch {
			case errors.Is(lookupErr, errTencentPlayerNotFound):
				http.Error(w, "所选服务器没有找到该玩家，请核对名称、编号和服务器", http.StatusNotFound)
			case remoteLookup && (errors.Is(lookupErr, errRiotClientNotFound) || errors.Is(lookupErr, errRiotClientCredentialsUnreadable)):
				http.Error(w, "跨服搜索需要 Riot Client 服务正在运行；查询当前服务器玩家不受影响", http.StatusConflict)
			case remoteLookup:
				http.Error(w, "国服跨服查询暂时不可用，请确认客户端已登录后重试", http.StatusBadGateway)
			case errors.Is(lookupErr, context.DeadlineExceeded):
				http.Error(w, "客户端响应超时，请稍后重试", http.StatusBadGateway)
			default:
				var lcuErr *LCUHTTPError
				if errors.As(lookupErr, &lcuErr) && lcuErr.StatusCode != http.StatusNotFound {
					http.Error(w, fmt.Sprintf("客户端返回异常（HTTP %d）", lcuErr.StatusCode), http.StatusBadGateway)
				} else {
					http.Error(w, "当前服务器玩家查询暂时不可用，请确认客户端已登录后重试", http.StatusBadGateway)
				}
			}
			return
		}
		reference = resolved
	}
	if reference.ServerID == "" {
		_, platform := client.platformInfo()
		reference.ServerID, _ = normalizeTencentServerID(platform)
	}
	phases.mark("identity")
	stream = strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")
	var emitMu sync.Mutex
	emit := func(kind string, value gameplayOverview) {
		emitMu.Lock()
		defer emitMu.Unlock()
		wire := overviewWireFrame(value, kind, progressSeen)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"type": kind, "overview": wire})
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	if stream {
		r = r.WithContext(context.WithValue(r.Context(), localOverviewProgressKey{}, func(partial gameplayOverview) { emit("progress", partial) }))
		if r.Header.Get("X-Overview-Cards") == "1" {
			r = r.WithContext(context.WithValue(r.Context(), localOverviewCardsProgressKey{}, func(partial gameplayOverview) { emit("cards", partial) }))
		}
	}
	var response gameplayOverview
	switch {
	case overviewHeadProbe(r.Context()):
		response = a.loadGameplayOverviewHeadProbe(r.Context(), client, current, reference, request.MatchFilter)
	case request.CheckLatest && request.BegIndex == 0:
		response = a.loadGameplayOverviewCheckLatest(r.Context(), client, current, reference, request.Count, request.MatchFilter)
	default:
		effectiveForce := request.Force || (request.FreshHistory != nil && *request.FreshHistory)
		response = a.loadGameplayOverviewDeduplicated(r.Context(), client, current, reference, request.BegIndex, request.Count, request.MatchFilter, effectiveForce)
	}
	if response.HeadScope == overviewHeadScopeMatchesOnly {
		respondJSON(w, overviewHeadMatchesOnlyPayload(response))
		phases.mark("serialize")
		return
	}
	a.verifyExpectedOverviewGame(r.Context(), client, reference, request, &response)
	if stream {
		emit("complete", response)
	} else {
		respondJSON(w, overviewWireFrame(response, "complete", progressSeen))
	}
	phases.mark("serialize")
}

// resolveRiotOverviewFetchedAtMs 解析外服概览数据的实际抓取时间戳：优先保留缓存快照记录的抓取时刻，避免被读缓存时间覆盖。
func (a *app) resolveRiotOverviewFetchedAtMs(ctx context.Context, reference gameplayReference, begIndex, count int, matchFilter string) int64 {
	if a != nil && a.overviewQueries != nil {
		key := riotOverviewRequestKey(ctx, reference, begIndex, count, matchFilter)
		a.overviewQueries.mu.Lock()
		if element, ok := a.overviewQueries.entries[key]; ok {
			item := element.Value.(overviewQueryCacheItem)
			at := item.entry.at
			a.overviewQueries.mu.Unlock()
			if !at.IsZero() {
				return at.UnixMilli()
			}
		} else {
			a.overviewQueries.mu.Unlock()
		}
	}
	return time.Now().UnixMilli()
}

// invalidateRecentRankedSample 在大跨度更新（如新增 >= 20 局整页替换）时失效近期排位样本缓存，避免跨断档拼接。
func (a *app) invalidateRecentRankedSample(serverID, playerRef string) {
	if a == nil || serverID == "" || playerRef == "" {
		return
	}
	serverUpper := strings.ToUpper(strings.TrimSpace(serverID))
	playerTrim := strings.TrimSpace(playerRef)
	a.recentRankedSamplesMu.Lock()
	defer a.recentRankedSamplesMu.Unlock()
	for _, queueID := range []int64{420, 440} {
		key := serverUpper + "|" + playerTrim + "|" + strconv.FormatInt(queueID, 10)
		delete(a.recentRankedSamples, key)
		if element := a.recentRankedSampleEntries[key]; element != nil {
			a.recentRankedSampleOrder.Remove(element)
			delete(a.recentRankedSampleEntries, key)
		}
	}
}

// mergeSGPProbeMatchesIntoRecentRanked 将 SGP 轻量查新发现的新排位对局合并进近期排位样本缓存，避免重拉 20 场队列页。
func (a *app) mergeSGPProbeMatchesIntoRecentRanked(serverID, playerRef string, matches []gameplayMatch) {
	if a == nil || serverID == "" || playerRef == "" || len(matches) == 0 {
		return
	}
	now := time.Now()
	serverUpper := strings.ToUpper(strings.TrimSpace(serverID))
	for _, queueID := range []int64{420, 440} {
		var additions []gameplayMatch
		for _, match := range matches {
			if match.QueueID == queueID && match.GameID > 0 {
				additions = append(additions, match)
			}
		}
		if len(additions) == 0 {
			continue
		}
		cacheKey := serverUpper + "|" + strings.TrimSpace(playerRef) + "|" + strconv.FormatInt(queueID, 10)
		existing, ok := a.recentRankedSample(cacheKey, now)
		if !ok {
			continue
		}
		seen := make(map[int64]bool, len(additions)+len(existing))
		merged := make([]gameplayMatch, 0, defaultMatchCount)
		for _, m := range additions {
			if !seen[m.GameID] && len(merged) < defaultMatchCount {
				seen[m.GameID] = true
				merged = append(merged, m)
			}
		}
		for _, m := range existing {
			if !seen[m.GameID] && len(merged) < defaultMatchCount {
				seen[m.GameID] = true
				merged = append(merged, m)
			}
		}
		a.cacheRecentRankedSample(cacheKey, recentRankedSampleCacheEntry{at: now, matches: merged})
	}
}

func (a *app) resolveSGPProbeTags(serverID, matchFilter string) ([]string, bool) {
	filter := normalizeGameplayMatchFilter(matchFilter)
	if filter == "all" {
		return nil, true
	}
	spec := matchHistoryFilterFor(filter)
	if !spec.available() {
		return nil, false
	}
	if a.queueFilterCapability(serverID, spec.Key) == queueFilterCapabilityUnsupported {
		return nil, false
	}
	return spec.Tags, true
}

// loadGameplayOverviewHeadProbe 为 POST /api/gameplay/history-head 提供轻量查新：
// 国服走 SGP 仅拉最新 5 局并连续合并回已有缓存页；无新局或兜底时返回 matches-only 精简结构，
// 发现新局且连续合并后返回完整概览（headScope=full）。
func (a *app) loadGameplayOverviewHeadProbe(ctx context.Context, client *LCUClient, current Summoner, reference gameplayReference, matchFilter string) gameplayOverview {
	reference = normalizeGameplayReference(reference)
	if reference.Region == "" && reference.ServerID == "" {
		reference.Region = clientRiotPlatform(client)
		reference.ServerID = clientTencentServerID(client)
	}
	playerRef := reference.PlayerRef
	isCurrent := (playerRef == "" || gameplayReferenceContains(reference, current.PUUID)) && !isRemoteTencentServer(client, reference.ServerID)
	if isCurrent {
		playerRef = current.PUUID
		reference = mergeGameplayReferences(reference, gameplayReferenceFromSummoner(current))
	}
	filter := normalizeGameplayMatchFilter(matchFilter)
	if a.sgp != nil && reference.ServerID != "" && isTencentClient(client) && validPlayerReference(playerRef) && !a.sgp.historyCircuitCooling(reference.ServerID, "SUMMARY", false) {
		if tags, ok := a.resolveSGPProbeTags(reference.ServerID, filter); ok {
			probe, err := a.sgp.probeLatestHistoryOn(ctx, client, reference.ServerID, playerRef, 5, tags)
			if err == nil && (len(tags) == 0 || matchHistoryFilterFor(filter).acceptsAll(probe.Games)) {
				names := bundledChampionNames()
				queueLabels := loadQueueLabelsContext(ctx, client)
				matches := make([]gameplayMatch, 0, len(probe.Games))
				for _, info := range probe.Games {
					if info == nil || len(info.Participants) == 0 {
						continue
					}
					a.checkArenaGroupTruth(client, reference.ServerID, info)
					match := convertRiotMatchInfo(info, playerRef, names, queueLabels, "", reference.ServerID)
					a.recordMatchScores("sgp", match, ctx)
					if !isCustomGameplayMatch(match) {
						matches = append(matches, match)
					}
				}
				if !probe.Unchanged {
					if probe.BoundaryVerified {
						newLimit := probe.NewMatchesCount
						if newLimit > len(matches) {
							newLimit = len(matches)
						}
						a.mergeSGPProbeMatchesIntoRecentRanked(reference.ServerID, playerRef, matches[:newLimit])
					} else {
						a.invalidateRecentRankedSample(reference.ServerID, playerRef)
					}
					a.invalidateOverviewPlayer(playerRef)
					// 发现新对局时已连续合并/替换进 SGP 首页缓存：清除 headProbe 标记并走缓存路径重算完整概览与全部卡片。
					cachedCtx := context.WithValue(ctx, overviewFreshHistoryKey{}, false)
					cachedCtx = context.WithValue(cachedCtx, overviewHeadProbeKey{}, false)
					full := a.loadGameplayOverview(cachedCtx, client, current, reference, 0, defaultMatchCount, filter, false)
					full.HeadScope = overviewHeadScopeFull
					full.CheckedLatest = true
					full.Unchanged = false
					full.NewMatchesCount = probe.NewMatchesCount
					full.ReplaceMatches = probe.ReplaceMatches
					if !probe.FetchedAt.IsZero() {
						full.HistoryFetchedAtMs = probe.FetchedAt.UnixMilli()
					}
					a.publicizeOverviewReferences(&full)
					return full
				}
				pagination := gameplayPagination{
					BegIndex:       0,
					Count:          probe.Consumed,
					HasMore:        probe.More,
					Filter:         filter,
					ServerFiltered: len(tags) > 0,
				}
				capabilities := []EndpointCapability{
					{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: capabilityAvailable, Count: len(matches)},
					{Name: "match-details", Path: "sgp: 同一请求返回全部参与者", State: capabilityAvailable, Count: len(matches)},
				}
				fetchedAtMs := time.Now().UnixMilli()
				if !probe.FetchedAt.IsZero() {
					fetchedAtMs = probe.FetchedAt.UnixMilli()
				}
				response := gameplayOverview{
					HeadScope:          overviewHeadScopeMatchesOnly,
					Matches:            matches,
					Capabilities:       capabilities,
					Pagination:         pagination,
					CheckedLatest:      true,
					Unchanged:          true,
					NewMatchesCount:    0,
					HistoryFetchedAtMs: fetchedAtMs,
				}
				a.publicizeOverviewReferences(&response)
				return response
			}
			// 若已有缓存页但补拉衔接失败，不得降级返回断档的 5 局列表或刷新缓存，直接返回未变更兜底。
			if err != nil && probe.HadCachedPage {
				response := gameplayOverview{
					HeadScope: overviewHeadScopeMatchesOnly,
					Capabilities: []EndpointCapability{
						{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: capabilityFailed, Detail: safeDiagnosticReason(err)},
					},
					Pagination:         gameplayPagination{BegIndex: 0, Count: 0, HasMore: true, Filter: filter},
					CheckedLatest:      false,
					Unchanged:          true,
					HistoryFetchedAtMs: probe.FetchedAt.UnixMilli(),
				}
				return response
			}
		}
	}
	historyCtx, historyTracker := withOverviewHistoryFetchedAtTracker(ctx)
	matches, capabilities, pagination := a.loadDetailedMatches(historyCtx, client, reference, playerRef, isCurrent, 0, 5, filter, bundledChampionNames(), loadQueueLabelsContext(ctx, client))
	fetchedAt := historyTracker.get()
	if fetchedAt.IsZero() {
		fetchedAt = time.Now()
	}
	response := gameplayOverview{
		HeadScope:          overviewHeadScopeMatchesOnly,
		Matches:            matches,
		Capabilities:       capabilities,
		Pagination:         pagination,
		CheckedLatest:      true,
		HistoryFetchedAtMs: fetchedAt.UnixMilli(),
	}
	a.publicizeOverviewReferences(&response)
	return response
}

// loadGameplayOverviewCheckLatest 为国服 checkLatest=1 提供后台轻量查新：
// 先用 SGP 拉最新少量对局并连续合并回既有 20 场缓存页，再零额外大页开销返回完整 overview。
func (a *app) loadGameplayOverviewCheckLatest(ctx context.Context, client *LCUClient, current Summoner, reference gameplayReference, count int, matchFilter string) gameplayOverview {
	reference = normalizeGameplayReference(reference)
	if reference.Region == "" && reference.ServerID == "" {
		reference.Region = clientRiotPlatform(client)
		reference.ServerID = clientTencentServerID(client)
	}
	playerRef := reference.PlayerRef
	isCurrent := (playerRef == "" || gameplayReferenceContains(reference, current.PUUID)) && !isRemoteTencentServer(client, reference.ServerID)
	if isCurrent {
		playerRef = current.PUUID
		reference = mergeGameplayReferences(reference, gameplayReferenceFromSummoner(current))
	}
	filter := normalizeGameplayMatchFilter(matchFilter)
	probeCount := min(5, max(1, count))
	if a.sgp != nil && reference.ServerID != "" && isTencentClient(client) && validPlayerReference(playerRef) && !a.sgp.historyCircuitCooling(reference.ServerID, "SUMMARY", false) {
		if tags, ok := a.resolveSGPProbeTags(reference.ServerID, filter); ok {
			probe, err := a.sgp.probeLatestHistoryOn(ctx, client, reference.ServerID, playerRef, probeCount, tags)
			if err == nil && (len(tags) == 0 || matchHistoryFilterFor(filter).acceptsAll(probe.Games)) {
				if !probe.Unchanged {
					if probe.BoundaryVerified {
						names := bundledChampionNames()
						queueLabels := loadQueueLabelsContext(ctx, client)
						newCount := probe.NewMatchesCount
						if newCount > len(probe.Games) {
							newCount = len(probe.Games)
						}
						probeMatches := make([]gameplayMatch, 0, newCount)
						for _, info := range probe.Games[:newCount] {
							if info == nil || len(info.Participants) == 0 {
								continue
							}
							match := convertRiotMatchInfo(info, playerRef, names, queueLabels, "", reference.ServerID)
							if !isCustomGameplayMatch(match) {
								probeMatches = append(probeMatches, match)
							}
						}
						a.mergeSGPProbeMatchesIntoRecentRanked(reference.ServerID, playerRef, probeMatches)
					} else {
						a.invalidateRecentRankedSample(reference.ServerID, playerRef)
					}
					a.invalidateOverviewPlayer(playerRef)
				} else if probe.HadCachedPage && a.overviewQueries != nil {
					key := overviewQuerySnapshotKey(client, reference, playerRef, isCurrent, 0, count, filter)
					a.overviewQueries.mu.Lock()
					cached, hit := a.overviewQueries.getLocked(key, time.Now())
					a.overviewQueries.mu.Unlock()
					if hit {
						response := cached.response
						response.Matches = cloneClientHistoryMatches(response.Matches)
						response.HeadScope = overviewHeadScopeFull
						response.CheckedLatest = true
						response.Unchanged = true
						response.NewMatchesCount = 0
						if !probe.FetchedAt.IsZero() {
							response.HistoryFetchedAtMs = probe.FetchedAt.UnixMilli()
						}
						if isCurrent {
							a.annotateLP(response.Matches, current.PUUID, "cache", true)
						}
						return response
					}
				}
				// 已在 probeLatestHistoryOn 中连续合并/替换 SGP 缓存页，这里显式走缓存路径避免重拉整页。
				cachedCtx := context.WithValue(ctx, overviewFreshHistoryKey{}, false)
				response := a.loadGameplayOverview(cachedCtx, client, current, reference, 0, count, filter, false)
				if !probe.FetchedAt.IsZero() {
					response.HistoryFetchedAtMs = probe.FetchedAt.UnixMilli()
				}
				if a.overviewQueries != nil && overviewHeaderCacheable(response) && ctx.Err() == nil {
					key := overviewQuerySnapshotKey(client, reference, playerRef, isCurrent, 0, count, filter)
					stored := response
					stored.Matches = cloneClientHistoryMatches(response.Matches)
					a.overviewQueries.mu.Lock()
					a.overviewQueries.putLocked(key, overviewQueryCacheEntry{at: time.Now(), response: stored})
					a.overviewQueries.mu.Unlock()
				}
				response.HeadScope = overviewHeadScopeFull
				response.CheckedLatest = true
				response.Unchanged = probe.Unchanged
				response.NewMatchesCount = probe.NewMatchesCount
				response.ReplaceMatches = probe.ReplaceMatches
				return response
			}
			// 已有缓存页但补拉失败时，保留原 SGP 缓存与原抓取时间，禁止调用 freshCtx 清空旧缓存。
			if err != nil && probe.HadCachedPage {
				cachedCtx := context.WithValue(ctx, overviewFreshHistoryKey{}, false)
				response := a.loadGameplayOverview(cachedCtx, client, current, reference, 0, count, filter, false)
				response.HeadScope = overviewHeadScopeFull
				response.CheckedLatest = false
				response.Unchanged = true
				if !probe.FetchedAt.IsZero() {
					response.HistoryFetchedAtMs = probe.FetchedAt.UnixMilli()
				}
				return response
			}
		}
	}
	freshCtx := context.WithValue(ctx, overviewFreshHistoryKey{}, true)
	response := a.loadGameplayOverview(freshCtx, client, current, reference, 0, count, filter, false)
	response.HeadScope = overviewHeadScopeFull
	response.CheckedLatest = true
	return response
}

func parseRiotMatchGameID(matchID string) int64 {
	_, tail, ok := strings.Cut(strings.TrimSpace(matchID), "_")
	if !ok {
		return 0
	}
	id, err := strconv.ParseInt(tail, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// loadRiotOverviewCheckLatest 为外服（Riot）提供轻量查新：
// 穿透 1 分钟快照与 matchIDs 缓存，在遵守 Riot 限流护栏前提下仅拉取新增对局详情；
// 无新增时返回 matches-only（headProbe）或原缓存快照且 0 次详情请求；
// 发现新局时连续合并/补拉完整首页并重算全部统计，返回 headScope=full。
func (a *app) loadRiotOverviewCheckLatest(ctx context.Context, reference gameplayReference, count int, matchFilter string, headProbe bool) (gameplayOverview, error) {
	if a.riot == nil {
		return gameplayOverview{}, errors.New("Riot 查询通道未初始化")
	}
	if batch, _ := ctx.Value(matchScoreBatchKey{}).(*matchScoreBatch); batch == nil {
		var own *matchScoreBatch
		ctx, own = newMatchScoreBatch(ctx)
		defer a.finishMatchScoreBatch(own)
	}
	filter := normalizeGameplayMatchFilter(matchFilter)
	targetCount := count
	if headProbe && targetCount < defaultMatchCount {
		targetCount = defaultMatchCount
	}
	if targetCount <= 0 {
		targetCount = defaultMatchCount
	}
	bounded, cancel := context.WithTimeout(ctx, 24500*time.Millisecond)
	defer cancel()
	ctx = bounded
	provider := a.riot.forPlatform(reference.Region)
	if !isRiotBackground(ctx) {
		done := beginRiotForeground(provider)
		defer done()
	}
	ctx = withRiotPlatform(ctx, provider.region())
	ctx = withRiotSingleWaitLimit(ctx, 5*time.Second)

	puuid := strings.TrimSpace(reference.PlayerRef)
	if reference.OPGGIdentity {
		puuid = ""
		reference.PlayerRef, reference.AlternatePlayerRef = "", ""
		reference.OPGGIdentity = false
	}
	gameName := strings.TrimSpace(reference.GameName)
	tagLine := strings.TrimSpace(reference.TagLine)
	resolvedScope := reference.RiotCredentialScope
	if puuid == "" {
		lookupCtx := riotPinnedIdentityContext(ctx)
		resolvedScope = riotCredentialScope(lookupCtx)
		account, err := provider.accountByRiotID(lookupCtx, gameName, tagLine)
		if err != nil {
			return gameplayOverview{}, err
		}
		puuid = account.PUUID
		resolvedScope = account.scope
		gameName = account.GameName
		tagLine = account.TagLine
	}
	ctx = context.WithValue(ctx, riotLookupIdentityKey{}, riotLookupIdentity{gameName, tagLine, puuid, resolvedScope})
	resolvedRef := mergeGameplayReferences(gameplayReference{
		PlayerRef: puuid, GameName: gameName, TagLine: tagLine, Region: provider.region(), RiotCredentialScope: resolvedScope,
	}, reference)

	// 查找同玩家已有的 overviewQueries 快照，用于边界比对与增量合并。
	var cachedSnap gameplayOverview
	hasCachedSnap := false
	cachedKey := ""
	if a.overviewQueries != nil {
		now := time.Now()
		keySet := make(map[string]struct{}, 6)
		keysToCheck := make([]string, 0, 6)
		addCandidateKey := func(ref gameplayReference, c int) {
			if c <= 0 {
				return
			}
			k := riotOverviewRequestKey(ctx, ref, 0, c, filter)
			if _, exists := keySet[k]; !exists {
				keySet[k] = struct{}{}
				keysToCheck = append(keysToCheck, k)
			}
		}
		addCandidateKey(resolvedRef, targetCount)
		addCandidateKey(reference, targetCount)
		if gameName != "" {
			nameOnlyRef := resolvedRef
			nameOnlyRef.PlayerRef = ""
			addCandidateKey(nameOnlyRef, targetCount)
		}
		if count != targetCount {
			addCandidateKey(resolvedRef, count)
			addCandidateKey(reference, count)
		}
		a.overviewQueries.mu.Lock()
		for _, candidateKey := range keysToCheck {
			if entry, ok := a.overviewQueries.getLocked(candidateKey, now); ok {
				cachedSnap = entry.response
				cachedSnap.Matches = cloneClientHistoryMatches(entry.response.Matches)
				hasCachedSnap = true
				cachedKey = candidateKey
				break
			}
		}
		a.overviewQueries.mu.Unlock()
	}

	probeCount := min(5, max(1, targetCount))
	freshCtx := context.WithValue(ctx, overviewFreshHistoryKey{}, true)
	latestIDs, err := provider.matchIDsForOverview(freshCtx, puuid, 0, probeCount, filter)
	if err != nil {
		return gameplayOverview{}, err
	}
	fetchedAtMs := time.Now().UnixMilli()

	knownGameIDs := make(map[int64]bool)
	if hasCachedSnap {
		for _, m := range cachedSnap.Matches {
			if m.GameID > 0 {
				knownGameIDs[m.GameID] = true
			}
		}
	}
	extractNewIDs := func(ids []string) ([]string, bool) {
		out := make([]string, 0, len(ids))
		verified := false
		for _, id := range ids {
			gid := parseRiotMatchGameID(id)
			if hasCachedSnap {
				if gid > 0 && knownGameIDs[gid] {
					verified = true
					break
				}
				out = append(out, id)
				continue
			}
			provider.cacheMu.Lock()
			_, inMem := provider.matchCache[id]
			provider.cacheMu.Unlock()
			if inMem {
				verified = true
				break
			}
			out = append(out, id)
		}
		return out, verified
	}
	newIDs, boundaryVerified := extractNewIDs(latestIDs)
	unchanged := len(newIDs) == 0 && (hasCachedSnap || len(latestIDs) == 0 || boundaryVerified)

	if unchanged {
		if headProbe {
			var matches []gameplayMatch
			var caps []EndpointCapability
			if hasCachedSnap {
				limit := min(probeCount, len(cachedSnap.Matches))
				matches = cloneClientHistoryMatches(cachedSnap.Matches[:limit])
				caps = cachedSnap.Capabilities
			} else {
				names, labels := a.riotChampionNames(freshCtx), a.riotQueueLabels(freshCtx)
				matches = make([]gameplayMatch, 0, len(latestIDs))
				for _, id := range latestIDs {
					detail, detailErr := provider.matchByID(freshCtx, id)
					if detailErr != nil {
						return gameplayOverview{}, detailErr
					}
					match := riotConvertMatch(detail, riotMatchSubjectPUUID(detail, puuid, gameName, tagLine), names, labels)
					a.recordMatchScores("riot", match, freshCtx)
					if !isCustomGameplayMatch(match) {
						matches = append(matches, match)
					}
				}
			}
			response := gameplayOverview{
				HeadScope:          overviewHeadScopeMatchesOnly,
				Matches:            matches,
				Capabilities:       caps,
				Pagination:         riotOverviewPagination(0, len(latestIDs), probeCount, filter),
				CheckedLatest:      true,
				Unchanged:          true,
				NewMatchesCount:    0,
				HistoryFetchedAtMs: fetchedAtMs,
			}
			a.publicizeOverviewReferences(&response)
			return response, nil
		}
		if hasCachedSnap {
			cachedSnap.HeadScope = overviewHeadScopeFull
			cachedSnap.CheckedLatest = true
			cachedSnap.Unchanged = true
			cachedSnap.NewMatchesCount = 0
			cachedSnap.HistoryFetchedAtMs = fetchedAtMs
			return cachedSnap, nil
		}
	}

	if !unchanged && hasCachedSnap {
		replaceMatches := false
		// 首 5 局全为新局（未找到与旧缓存衔接点）：先补拉完整连续首页 ID，失败则绝不改动旧缓存或刷新时间戳。
		if !boundaryVerified {
			replaceMatches = true
			if len(latestIDs) >= probeCount {
				fullIDs, fullErr := provider.matchIDsForOverview(freshCtx, puuid, 0, targetCount, filter)
				if fullErr != nil {
					return gameplayOverview{}, fullErr
				}
				fetchedAtMs = time.Now().UnixMilli()
				newIDs, boundaryVerified = extractNewIDs(fullIDs)
			}
		}
		names, labels := a.riotChampionNames(freshCtx), a.riotQueueLabels(freshCtx)
		newMatches := make([]gameplayMatch, 0, len(newIDs))
		for _, id := range newIDs {
			detail, detailErr := provider.matchByID(freshCtx, id)
			if detailErr != nil {
				return gameplayOverview{}, detailErr
			}
			a.checkArenaRiotMatchTruth(detail)
			match := riotConvertMatch(detail, riotMatchSubjectPUUID(detail, puuid, gameName, tagLine), names, labels)
			a.recordMatchScores("riot", match, freshCtx)
			if !isCustomGameplayMatch(match) {
				newMatches = append(newMatches, match)
			}
		}
		seen := make(map[int64]bool, len(newMatches)+len(cachedSnap.Matches))
		mergedMatches := make([]gameplayMatch, 0, targetCount)
		for _, m := range newMatches {
			if m.GameID > 0 && !seen[m.GameID] && len(mergedMatches) < targetCount {
				seen[m.GameID] = true
				mergedMatches = append(mergedMatches, m)
			}
		}
		// 只有接上旧缓存首页时才拼接旧对局；新增 >= 20 局整页替换时严禁拼接断档旧局。
		if boundaryVerified {
			for _, m := range cachedSnap.Matches {
				if m.GameID > 0 && !seen[m.GameID] && len(mergedMatches) < targetCount {
					seen[m.GameID] = true
					mergedMatches = append(mergedMatches, m)
				}
			}
		}
		merged := cachedSnap
		merged.Matches = mergedMatches
		merged.HistoryLoaded = len(mergedMatches)
		merged.HistoryRequested = max(merged.HistoryRequested, len(mergedMatches))
		merged.Pagination = riotOverviewPagination(0, len(mergedMatches), targetCount, filter)
		merged.HistoryFetchedAtMs = fetchedAtMs
		deriveRiotOverviewStats(&merged, puuid, names, provider.region())
		a.publicizeOverviewReferences(&merged)
		a.invalidateOverviewPlayer(puuid)
		if a.overviewQueries != nil && overviewHeaderCacheable(merged) {
			stored := merged
			stored.Matches = cloneClientHistoryMatches(merged.Matches)
			key := cachedKey
			if key == "" {
				key = riotOverviewRequestKey(ctx, resolvedRef, 0, targetCount, filter)
			}
			a.overviewQueries.mu.Lock()
			a.overviewQueries.putLocked(key, overviewQueryCacheEntry{at: time.UnixMilli(fetchedAtMs), response: stored})
			a.overviewQueries.mu.Unlock()
		}
		merged.HeadScope = overviewHeadScopeFull
		merged.CheckedLatest = true
		merged.Unchanged = false
		merged.NewMatchesCount = len(newIDs)
		merged.ReplaceMatches = replaceMatches
		return merged, nil
	}

	// 无本地概览快照但存在新对局（或首次冷查新）：清除 headProbe 标记后加载完整概览并写回缓存。
	fullCtx := context.WithValue(freshCtx, overviewHeadProbeKey{}, false)
	response, err := a.loadRiotOverview(fullCtx, resolvedRef, 0, targetCount, filter)
	if err != nil {
		return gameplayOverview{}, err
	}
	fetchedAtMs = time.Now().UnixMilli()
	response.HeadScope = overviewHeadScopeFull
	response.CheckedLatest = true
	response.Unchanged = unchanged
	response.NewMatchesCount = len(newIDs)
	response.ReplaceMatches = !unchanged
	response.HistoryFetchedAtMs = fetchedAtMs
	if a.overviewQueries != nil && overviewHeaderCacheable(response) {
		stored := response
		stored.Matches = cloneClientHistoryMatches(response.Matches)
		key := riotOverviewRequestKey(ctx, resolvedRef, 0, targetCount, filter)
		a.overviewQueries.mu.Lock()
		a.overviewQueries.putLocked(key, overviewQueryCacheEntry{at: time.UnixMilli(fetchedAtMs), response: stored})
		a.overviewQueries.mu.Unlock()
	}
	return response, nil
}

var errTencentPlayerNotFound = errors.New("Tencent player was not found on selected server")

type lcuSummonerAlias struct {
	PUUID string `json:"puuid"`
}

type lcuSummonerAliasResponse []lcuSummonerAlias

func (aliases *lcuSummonerAliasResponse) UnmarshalJSON(data []byte) error {
	// alias/lookup returns one object on Tencent clients. Preserve support for
	// array-shaped responses without mistaking a successful HTTP 200 for failure.
	*aliases = nil
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '{' {
		var alias lcuSummonerAlias
		if err := json.Unmarshal(data, &alias); err != nil {
			return err
		}
		*aliases = []lcuSummonerAlias{alias}
		return nil
	}
	var rows []lcuSummonerAlias
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	*aliases = rows
	return nil
}

func (a *app) resolveTencentRiotID(ctx context.Context, lcu *LCUClient, gameName, tagLine, serverID string) (resolved gameplayReference, resultErr error) {
	started := time.Now()
	serverID, ok := normalizeTencentServerID(serverID)
	remoteLookup := ok && isRemoteTencentServer(lcu, serverID)
	stage := "server-scope"
	aliasCount, attempts := 0, 0
	defer func() {
		outcome := "success"
		httpStatus := 0
		if resultErr != nil {
			switch {
			case errors.Is(resultErr, errTencentPlayerNotFound):
				outcome = "not-found"
			case errors.Is(resultErr, context.DeadlineExceeded):
				outcome = "timeout"
			default:
				var shapeErr *json.UnmarshalTypeError
				var httpErr *LCUHTTPError
				if errors.As(resultErr, &shapeErr) {
					outcome = "response-shape-error"
				} else if errors.As(resultErr, &httpErr) {
					outcome = "http-error"
					httpStatus = httpErr.StatusCode
				} else {
					outcome = "client-error"
				}
			}
		}
		a.recordDiagnostic(map[string]any{
			"event": "tencent_riot_id_lookup", "outcome": outcome, "http_status": httpStatus,
			"duration_ms": time.Since(started).Milliseconds(), "remote_lookup": remoteLookup, "server_id": serverID,
			"stage": stage, "alias_count": aliasCount, "attempts": attempts, "error_kind": diagnosticErrorKind(resultErr),
		})
	}()
	if !ok {
		return gameplayReference{}, errTencentPlayerNotFound
	}
	if serverID == clientTencentServerID(lcu) {
		stage = "local-alias"
		query := url.Values{"gameName": {strings.TrimSpace(gameName)}, "tagLine": {strings.TrimSpace(tagLine)}}
		var aliases lcuSummonerAliasResponse
		requestPath := "/lol-summoner/v1/alias/lookup?" + query.Encode()
		attempts++
		err := lcu.RequestJSON(ctx, http.MethodGet, requestPath, nil, &aliases)
		if retryableLCUAliasLookupError(err) {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return gameplayReference{}, ctx.Err()
			case <-timer.C:
			}
			attempts++
			err = lcu.RequestJSON(ctx, http.MethodGet, requestPath, nil, &aliases)
		}
		if err != nil {
			var httpErr *LCUHTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				return gameplayReference{}, errTencentPlayerNotFound
			}
			return gameplayReference{}, err
		}
		var matched string
		aliasCount = len(aliases)
		stage = "local-identity-validation"
		for _, alias := range aliases {
			if validPlayerReference(alias.PUUID) {
				if matched != "" && matched != alias.PUUID {
					stage = "ambiguous-local-identity"
					return gameplayReference{}, errors.New("客户端返回多个不同玩家，无法确认身份")
				}
				matched = alias.PUUID
			}
		}
		if matched != "" {
			return normalizeGameplayReference(gameplayReference{
				PlayerRef: matched, GameName: gameName, TagLine: tagLine, ServerID: serverID,
			}), nil
		}
		return gameplayReference{}, errTencentPlayerNotFound
	}
	discover := a.riotClientDiscovery
	stage = "riot-client-discovery"
	if discover == nil {
		discover = discoverRiotClient
	}
	riotClient, err := discover()
	if err != nil {
		return gameplayReference{}, err
	}
	defer riotClient.Close()
	// RiotClientServices has distinct credentials but shares the same software
	// authorization lifecycle as the current LCU connection.
	riotClient.local.license = a.license
	stage = "remote-alias"
	attempts++
	aliases, err := riotClient.aliasesByRiotID(ctx, gameName, tagLine)
	aliasCount = len(aliases)
	if err != nil {
		if errors.Is(err, errRiotClientAliasNotFound) {
			return gameplayReference{}, errTencentPlayerNotFound
		}
		return gameplayReference{}, err
	}
	for _, alias := range aliases {
		stage = "remote-summoner"
		summoner, lookupErr := a.sgp.summonerByPUUIDOn(ctx, lcu, serverID, alias.PUUID)
		if errors.Is(lookupErr, errSGPSummonerNotFound) {
			continue
		}
		if lookupErr != nil {
			return gameplayReference{}, lookupErr
		}
		resolvedGameName := strings.TrimSpace(alias.Alias.GameName)
		resolvedTagLine := strings.TrimSpace(alias.Alias.TagLine)
		if resolvedGameName == "" {
			resolvedGameName = gameName
		}
		if resolvedTagLine == "" {
			resolvedTagLine = tagLine
		}
		return normalizeGameplayReference(gameplayReference{
			PlayerRef: alias.PUUID, DisplayName: summoner.Name, GameName: resolvedGameName, TagLine: resolvedTagLine,
			ProfileIconID: summoner.ProfileIconID, SummonerLevel: summoner.Level, ServerID: serverID, Privacy: summoner.Privacy,
		}), nil
	}
	return gameplayReference{}, errTencentPlayerNotFound
}

func retryableLCUAliasLookupError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var httpErr *LCUHTTPError
	if errors.As(err, &httpErr) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError)
}

func (a *app) gameplayClient() (*LCUClient, Summoner, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.clientSessionConnectedLocked() || a.lcu == nil {
		return nil, Summoner{}, errors.New("当前没有已连接的英雄联盟客户端")
	}
	return a.lcu, a.summoner, nil
}

func (a *app) currentPlayerRef() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.summoner.PUUID
}

func clientTencentServerID(client *LCUClient) string {
	if client == nil {
		return ""
	}
	region, platform := client.platformInfo()
	if !strings.EqualFold(region, "TENCENT") {
		return ""
	}
	serverID, _ := normalizeTencentServerID(platform)
	return serverID
}

func isRemoteTencentServer(client *LCUClient, serverID string) bool {
	serverID, ok := normalizeTencentServerID(serverID)
	return ok && serverID != clientTencentServerID(client)
}

func (a *app) championNames() map[int64]string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	result := make(map[int64]string)
	for _, skin := range a.allSkins {
		if skin.ChampionID > 0 && strings.TrimSpace(skin.ChampionName) != "" {
			result[skin.ChampionID] = skin.ChampionName
		}
	}
	return result
}

func (a *app) currentProfileBackground() (int64, string, string, string) {
	a.mu.RLock()
	profile := a.account.Profile
	a.mu.RUnlock()
	return profileBackground(profile)
}

func profileBackground(profile SummonerProfile) (int64, string, string, string) {
	if profile.BackgroundSkinID <= 0 {
		return 0, "", "", ""
	}
	return profile.BackgroundSkinID, profile.BackgroundSkinName, "gtimg",
		fmt.Sprintf("%s%d.jpg", gtimgSkinArtworkPrefix, profile.BackgroundSkinID)
}

// applyMasteryBackgroundFallback 补齐召唤师条的背景原画。
//
// 个人主页背景只存在于本机登录客户端的 /lol-summoner/v1/current-summoner/summoner-profile，
// Riot 官方 API 没有对应字段，SGP 也不返回别人的背景设置。因此韩服、查看别人资料、
// 以及本人压根没设过背景这三种情况下 BackgroundPath 都是空的，界面会退化成纯色卡片。
// 这里统一退回到该玩家最高熟练度英雄的默认皮肤原画（皮肤编号 = 英雄 ID × 1000），
// 让背景和旁边的“最高熟练度”徽章指向同一个英雄。
//
// 走 gtimg 是因为 handleChampionAsset 对 gtimg 皮肤原画配了 Data Dragon 回退
// （见 championAssetFallback），腾讯 CDN 缺图或不可达时会自动换源，无需前端感知。
func applyMasteryBackgroundFallback(player *gameplayPlayer, masteries []gameplayMastery) {
	if player == nil || player.BackgroundPath != "" {
		return
	}
	best := gameplayMastery{}
	for _, item := range masteries {
		if item.ChampionID > 0 && item.ChampionPoints > best.ChampionPoints {
			best = item
		}
	}
	if best.ChampionID <= 0 {
		return
	}
	skinID := best.ChampionID * 1000
	player.BackgroundSkinID = skinID
	player.BackgroundSkinName = best.ChampionName
	player.BackgroundSource = "gtimg"
	player.BackgroundPath = fmt.Sprintf("%s%d.jpg", gtimgSkinArtworkPrefix, skinID)
}

// recentWindowDays 是“最近排位 / 最近一起玩”等汇总统计的时间窗口（天）。
const recentWindowDays = 30

const (
	recentRankedSampleCacheTTL = 10 * time.Minute
	recentRankedSampleCacheMax = 128
)

type recentRankedSampleCacheEntry struct {
	at      time.Time
	matches []gameplayMatch
}

type recentRankedSampleSet struct {
	ByQueue map[int64][]gameplayMatch
}

type recentRankedResult struct {
	value          recentRankedSampleSet
	started, ended time.Time
}

func (a *app) loadGameplayOverview(ctx context.Context, client *LCUClient, current Summoner, reference gameplayReference, begIndex, count int, matchFilter string, force bool) gameplayOverview {
	if force && ctx.Value(overviewFreshHistoryKey{}) == nil {
		ctx = context.WithValue(ctx, overviewFreshHistoryKey{}, true)
	}
	reference = normalizeGameplayReference(reference)
	if reference.Region == "" && reference.ServerID == "" {
		reference.Region = clientRiotPlatform(client)
		reference.ServerID = clientTencentServerID(client)
	}
	playerRef := reference.PlayerRef
	isCurrent := (playerRef == "" || gameplayReferenceContains(reference, current.PUUID)) && !isRemoteTencentServer(client, reference.ServerID)
	if overviewHeadProbe(ctx) {
		if isCurrent {
			playerRef = current.PUUID
			reference = mergeGameplayReferences(reference, gameplayReferenceFromSummoner(current))
		}
		matches, capabilities, pagination := a.loadDetailedMatches(ctx, client, reference, playerRef, isCurrent, 0, 5, matchFilter, bundledChampionNames(), loadQueueLabelsContext(ctx, client))
		response := gameplayOverview{Matches: matches, Capabilities: capabilities, Pagination: pagination}
		a.publicizeOverviewReferences(&response)
		return response
	}
	localRankRegion := reference.Region
	if isCurrent {
		localRankRegion = ""
	} // Preserve the connected account's LCU season milestones.
	if overviewFreshHistory(ctx) && a.sgp != nil && !isRiotRegion(reference.Region) {
		historyRef := playerRef
		if isCurrent {
			historyRef = current.PUUID
		}
		a.sgp.invalidatePlayerHistory(reference.ServerID, historyRef)
	}
	if begIndex == 0 && !isCurrent && validPlayerReference(playerRef) && reference.ServerID != "" {
		a.startSeasonStatsRefresh(client, reference, Summoner{PUUID: playerRef}, playerRef, bundledChampionNames(), overviewFreshHistory(ctx))
	}
	player := current
	profileHidden := strings.TrimSpace(player.GameName) == "" && strings.TrimSpace(player.DisplayName) == ""
	capabilities := make([]EndpointCapability, 0, 5)
	if isCurrent {
		summonerCapability := EndpointCapability{Name: "summoner", Path: "/lol-summoner/v1/current-summoner"}
		if force {
			if _, refreshErr := a.refreshSummonerIdentity(client); refreshErr != nil {
				summonerCapability.State = capabilityFailed
				summonerCapability.Detail = a.summonerCapabilityDetail("身份刷新失败，沿用上次读取的身份")
			} else {
				a.mu.RLock()
				if a.lcu == client {
					current = a.summoner
				}
				a.mu.RUnlock()
				player = current
				profileHidden = strings.TrimSpace(player.GameName) == "" && strings.TrimSpace(player.DisplayName) == ""
				summonerCapability.State = capabilityAvailable
				summonerCapability.Count = 1
			}
		} else {
			summonerCapability.State = capabilityAvailable
			summonerCapability.Detail = a.summonerCapabilityDetail("使用缓存身份，本次未请求客户端")
		}
		playerRef = current.PUUID
		reference = mergeGameplayReferences(reference, gameplayReferenceFromSummoner(current))
		a.startRankedSplitProbe(client, playerRef, current.SummonerID)
		capabilities = append(capabilities, summonerCapability)
	} else if reference.ServerID != "" && isTencentClient(client) {
		loaded, capability := a.loadSGPGameplaySummoner(ctx, client, reference)
		if capability.State != capabilityAvailable {
			player = summonerFromGameplayReference(reference)
			if strings.TrimSpace(player.DisplayName) == "" && strings.TrimSpace(player.GameName) == "" {
				player.DisplayName = "隐藏玩家"
			}
			profileHidden = true
		} else {
			player = mergeSummonerIdentity(loaded, summonerFromGameplayReference(reference))
			reference = mergeGameplayReferences(gameplayReferenceFromSummoner(player), reference)
			profileHidden = !gameplaySummonerHasName(player)
		}
		capabilities = append(capabilities, capability)
	} else {
		loaded, capability := loadGameplaySummoner(client, reference)
		if capability.State != capabilityAvailable {
			player = summonerFromGameplayReference(reference)
			if strings.TrimSpace(player.DisplayName) == "" && strings.TrimSpace(player.GameName) == "" {
				player.DisplayName = "隐藏玩家"
			}
			profileHidden = true
		} else {
			player = mergeSummonerIdentity(loaded, summonerFromGameplayReference(reference))
			reference = mergeGameplayReferences(gameplayReferenceFromSummoner(player), reference)
			profileHidden = strings.TrimSpace(player.GameName) == "" && strings.TrimSpace(player.DisplayName) == ""
		}
		capabilities = append(capabilities, capability)
	}
	if player.PUUID == "" {
		player.PUUID = playerRef
	}
	if validPlayerReference(player.PUUID) {
		playerRef = player.PUUID
		reference = mergeGameplayReferences(gameplayReferenceFromSummoner(player), reference)
	}
	if begIndex == 0 {
		a.startSeasonStatsRefresh(client, reference, player, playerRef, bundledChampionNames(), overviewFreshHistory(ctx))
	}
	if begIndex == 0 && isRiotRegion(reference.Region) && !strings.EqualFold(strings.TrimSpace(reference.Privacy), "PRIVATE") {
		a.startOPGGHistoricalRanks(reference, player.GameName, player.TagLine, playerRef, reference.Privacy)
	}
	// 首屏立即使用内存或本地按 PUUID 保存的上次背景，后台异步拉取最新背景并单独下发，不阻塞任何卡片。
	initialBackground := a.initialOverviewBackground(playerRef, isCurrent)
	var backgroundCh chan gameplayPlayer
	if begIndex == 0 {
		backgroundCh = make(chan gameplayPlayer, 1)
		bgCtx := context.WithoutCancel(ctx)
		bgRef := mergeGameplayReferences(reference, gameplayReference{PlayerRef: playerRef})
		go func() {
			defer a.recoverPanic("gameplay.overview-background")
			defer close(backgroundCh)
			loaded := a.loadOverviewBackground(bgCtx, client, current, isCurrent)
			if loaded.BackgroundPath != "" || loaded.BackgroundPosterPath != "" {
				a.applyOverviewSkinMedia(&loaded)
				a.saveCachedOverviewBackground(playerRef, loaded)
			}
			backgroundCh <- loaded
			if overviewBackgroundChanged(initialBackground, loaded) {
				account := a.registerGameplayReferenceDetails(bgRef)
				a.broadcastOverviewBackground(account, loaded)
			}
		}()
	}
	phases := overviewPhasesFromContext(ctx)
	type queueResult struct {
		value             map[int64]string
		started, finished time.Time
	}
	type namesResult struct {
		value             map[int64]string
		started, finished time.Time
	}
	type seasonResult struct {
		stats    []gameplaySeasonChampionStat
		progress seasonStatsProgress
		// ranked 是赛季缓存里的逐场快照。海克斯大乱斗页签的数据只能来自这里：
		// 首屏样本路径 loadRecentRankedSamples 只按 420/440 取队列样本，
		// 再为海斗单独打一次带队列过滤的战绩请求是白花的网络开销。
		ranked            []seasonRankedMatch
		byQueue           map[int64]gameplayAggregate
		started, finished time.Time
	}
	queueCh := make(chan queueResult, 1)
	namesCh := make(chan namesResult, 1)
	seasonCh := make(chan seasonResult, 1)
	go func() {
		defer a.recoverPanic("gameplay.loadGameplayOverview.1")
		defer close(queueCh)

		started := time.Now()
		value := loadQueueLabelsContext(ctx, client)
		queueCh <- queueResult{value, started, time.Now()}
	}()
	go func() {
		defer a.recoverPanic("gameplay.loadGameplayOverview.2")
		defer close(namesCh)

		started := time.Now()
		value := a.overviewChampionNames(ctx)
		namesCh <- namesResult{value, started, time.Now()}
	}()
	go func() {
		defer a.recoverPanic("gameplay.loadGameplayOverview.3")
		defer close(seasonCh)

		started := time.Now()
		stats, progress, ranked, byQueue := a.loadSeasonChampionStatsSnapshot(reference, player, playerRef)
		seasonCh <- seasonResult{stats, progress, ranked, byQueue, started, time.Now()}
		if a.overviewSnapshotLoaded != nil {
			a.overviewSnapshotLoaded()
		}
	}()
	type rankResult struct {
		value          rankScoreEntry
		started, ended time.Time
	}
	type masteryResult struct {
		value          map[int64]ChampionMastery
		capability     EndpointCapability
		started, ended time.Time
	}
	var rankCh chan rankResult
	var masteryCh chan masteryResult
	if begIndex == 0 && ctx.Err() == nil {
		rankCh = make(chan rankResult, 1)
		go func() {
			defer a.recoverPanic("gameplay.loadGameplayOverview.4")
			defer close(rankCh)

			started := time.Now()
			if isCurrent && isTencentClient(client) {
				a.waitConnectionPriority(ctx, client)
			}
			var value rankScoreEntry
			if isCurrent && clientRiotPlatform(client) != "" {
				ranks, milestones, capability, _ := a.loadGameplayRanksContext(ctx, client, playerRef, true)
				value = rankScoreEntry{ranks: ranks, milestones: milestones, capability: capability}
			} else {
				value, _ = a.playerRankScoreWithCacheStatus(ctx, client, playerRef, isCurrent, reference.ServerID, reference.Privacy, false, force)
			}
			a.publishOverviewCards(ctx, player, reference, isCurrent, value.ranks, nil, value.capability)
			rankCh <- rankResult{value: value, started: started, ended: time.Now()}
		}()
		masteryCh = make(chan masteryResult, 1)
		go func() {
			defer a.recoverPanic("gameplay.loadGameplayOverview.5")
			defer close(masteryCh)

			started := time.Now()
			capability := EndpointCapability{Name: "champion-mastery", Path: "/lol-champion-mastery/v1/{player}/champion-mastery"}
			value := map[int64]ChampionMastery{}
			if isCurrent && clientRiotPlatform(client) != "" {
				value, capability = NewChampionMasteryAPI(client).AllContext(ctx, playerRef)
			} else if region := clientRiotPlatform(client); region != "" {
				public, resolveErr := a.resolveClientRiotPUUID(ctx, client, region, playerRef, reference)
				var rows []riotMasteryEntry
				if resolveErr == nil {
					rows, resolveErr = a.riot.forPlatform(region).clientMasteries(ctx, public)
				}
				if resolveErr == nil {
					for _, row := range rows {
						value[row.ChampionID] = row
					}
					capability.State = capabilityAvailable
					capability.Count = len(rows)
				} else {
					value, capability = NewChampionMasteryAPI(client).AllContext(ctx, playerRef)
				}
			} else if isRemoteTencentServer(client, reference.ServerID) {
				capability.State = capabilityUnsupported
				capability.Detail = "所选服务器暂未提供可核验的跨服熟练度接口"
			} else {
				value, capability = NewChampionMasteryAPI(client).AllContext(ctx, playerRef)
				capability.Path = "/lol-champion-mastery/v1/{player}/champion-mastery"
			}
			a.publishOverviewCards(ctx, player, reference, isCurrent, nil, normalizeMasteries(value, bundledChampionNames(), 6), capability)
			masteryCh <- masteryResult{value: value, capability: capability, started: started, ended: time.Now()}
		}()
	}
	queue := <-queueCh
	namesResultValue := <-namesCh
	queueLabels, names := queue.value, namesResultValue.value
	phases.markSpan("queue_labels", queue.started, queue.finished)
	phases.markSpan("champion_names", namesResultValue.started, namesResultValue.finished)
	var matches []gameplayMatch
	detailsReady := make(chan struct{})
	var rankedCh chan recentRankedResult
	if begIndex == 0 && ctx.Err() == nil {
		rankedCh = make(chan recentRankedResult, 1)
		go func() {
			defer a.recoverPanic("gameplay.loadGameplayOverview.6")
			defer close(rankedCh)

			started := time.Now()
			value := recentRankedSampleSet{ByQueue: map[int64][]gameplayMatch{}}
			if isCurrent {
				<-detailsReady
				for _, match := range matches {
					if match.QueueID == 420 || match.QueueID == 440 {
						value.ByQueue[match.QueueID] = append(value.ByQueue[match.QueueID], match)
					}
				}
			} else {
				value = a.loadRecentRankedSamples(ctx, client, reference, playerRef, matchFilter, gameplayPagination{}, nil, names, queueLabels)
			}
			rankedCh <- recentRankedResult{value: value, started: started, ended: time.Now()}
		}()
	}
	detailedStarted := time.Now()
	var historyCapabilities []EndpointCapability
	var pagination gameplayPagination
	var historyGeneration uint64
	historyCtx, historyTracker := withOverviewHistoryFetchedAtTracker(ctx)
	if isCurrent && begIndex == 0 && normalizeGameplayMatchFilter(matchFilter) == "all" {
		matches, historyCapabilities, pagination, historyGeneration = a.loadCurrentHistoryFast(historyCtx, client, reference, playerRef, count, names, queueLabels)
	} else {
		matches, historyCapabilities, pagination = a.loadDetailedMatches(historyCtx, client, reference, playerRef, isCurrent, begIndex, count, matchFilter, names, queueLabels)
	}
	historyFetchedAt := historyTracker.get()
	if historyFetchedAt.IsZero() && isCurrent && a.sgp != nil && reference.ServerID != "" {
		if page, ok := a.sgp.retainedHistoryPage(reference.ServerID, playerRef, count); ok && !page.at.IsZero() {
			_, _, historyCalls, _ := overviewCostFromContext(ctx).snapshot()
			if historyCalls == 0 {
				historyFetchedAt = page.at
			}
		}
	}
	if historyFetchedAt.IsZero() {
		for _, cap := range historyCapabilities {
			if cap.Name == "match-history" && cap.State == capabilityAvailable {
				historyFetchedAt = time.Now()
				break
			}
		}
	}
	close(detailsReady)
	detailedFinished := time.Now()
	phases.markSpan("detailed_matches", detailedStarted, detailedFinished)
	capabilities = append(capabilities, historyCapabilities...)
	a.recordMatchModeClassifications(matches)
	// 标注本地追踪到的排位胜点变化（仅当前登录玩家的场次有记录）。

	playerData := gameplayPlayer{
		PlayerRef: playerRef, DisplayName: gameplayDisplayName(player), GameName: player.GameName,
		TagLine: player.TagLine, ProfileIconID: player.ProfileIconID, SummonerLevel: player.SummonerLevel,
		Region: reference.Region, ServerID: reference.ServerID, ServerName: tencentServerName(reference.ServerID),
		BackgroundSkinID: initialBackground.BackgroundSkinID, BackgroundSkinName: initialBackground.BackgroundSkinName,
		BackgroundSource: initialBackground.BackgroundSource, BackgroundPath: initialBackground.BackgroundPath,
		BackgroundPosterPath: initialBackground.BackgroundPosterPath, BackgroundVideoPath: initialBackground.BackgroundVideoPath,
		Hidden: profileHidden, PrivateHistory: strings.EqualFold(strings.TrimSpace(reference.Privacy), "PRIVATE"),
		IsCurrent: isCurrent, reference: reference,
	}
	// Publish the history card before waiting for background/rank/mastery samples.
	if progress, ok := ctx.Value(localOverviewProgressKey{}).(func(gameplayOverview)); ok && begIndex == 0 && ctx.Err() == nil {
		partial := gameplayOverview{Player: playerData, Matches: cloneClientHistoryMatches(matches), Capabilities: append([]EndpointCapability(nil), capabilities...), Pagination: pagination, HistoryGeneration: historyGeneration}
		a.publicizeOverviewReferences(&partial)
		progress(partial)
	}
	if isCurrent && begIndex == 0 {
		a.startOverviewRankedSupplement(client, reference, playerRef, matches, names, queueLabels)
	}
	// 非阻塞读取后台背景结果：已就绪则直接采用，未就绪则不等待，由后台通过 overview-incremental 补发。
	if backgroundCh != nil {
		select {
		case background, ok := <-backgroundCh:
			if ok && (background.BackgroundPath != "" || background.BackgroundPosterPath != "") {
				playerData.BackgroundSkinID, playerData.BackgroundSkinName = background.BackgroundSkinID, background.BackgroundSkinName
				playerData.BackgroundSource, playerData.BackgroundPath = background.BackgroundSource, background.BackgroundPath
				playerData.BackgroundPosterPath, playerData.BackgroundVideoPath = background.BackgroundPosterPath, background.BackgroundVideoPath
			}
		default:
		}
	}
	response := gameplayOverview{
		Player: playerData, HistoryGeneration: historyGeneration,
		Matches: matches, Capabilities: capabilities,
		Pagination: pagination,
	}
	if !historyFetchedAt.IsZero() {
		response.HistoryFetchedAtMs = historyFetchedAt.UnixMilli()
	}
	season := <-seasonCh
	phases.markSpan("season_snapshot", season.started, season.finished)
	seasonStats, seasonProgress, seasonRanked, seasonByQueue := season.stats, season.progress, season.ranked, season.byQueue
	seasonStats, seasonProgress, seasonRanked, seasonByQueue = a.loadSeasonChampionStatsSnapshot(reference, player, playerRef)
	rankSnapshot := seasonRankRecordSnapshot{progress: seasonProgress, byQueue: seasonByQueue, ranked: seasonRanked, player: reference.ServerID + "|" + playerRef, branch: "normal"}
	response.SeasonChampionStats = seasonStats
	response.SeasonStatsProgress = seasonProgress
	response.SeasonOverall = seasonStatsOverall(seasonStats)
	if begIndex > 0 {
		phases.mark("ranks")
		phases.mark("mastery")
		phases.mark("recent_ranked")
		phases.mark("recent_players")
		a.publicizeOverviewReferences(&response)
		return response
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		response.Pagination.BudgetExceeded = true
		response.Pagination.Partial = true
		response.Pagination.HasMore = true
		// A slow match page must not discard profile requests that already
		// finished. Drain only ready results, without extending the budget.
		ready := map[string]bool{}
		select {
		case result := <-rankCh:
			response.Ranks, result.value.capability = a.applySeasonRankWinRateFallback(result.value.ranks, result.value.capability, rankSnapshot.withBranch("budget"))
			response.RankMilestones = rankMilestonesForRegion(localRankRegion, result.value.milestones)
			response.Capabilities = append(response.Capabilities, result.value.capability)
			ready["ranked-stats"] = true
		default:
		}
		select {
		case result := <-masteryCh:
			count := len(result.value)
			if result.capability.State == capabilityAvailable {
				response.MasteryChampionCount = &count
			}
			response.Masteries = normalizeMasteries(result.value, names, 6)
			response.Capabilities = append(response.Capabilities, result.capability)
			ready["champion-mastery"] = true
		default:
		}
		for _, capability := range overviewBudgetCapabilities() {
			if !ready[capability.Name] {
				response.Capabilities = append(response.Capabilities, capability)
			}
		}
		a.completeOverviewBackground(&response, playerRef)
		phases.mark("ranks")
		phases.mark("mastery")
		phases.mark("recent_ranked")
		phases.mark("recent_players")
		a.publicizeOverviewReferences(&response)
		return response
	}
	// Season history is an incremental state slice. It must never block matches,
	// ranks or player identity in the core overview response.

	if rankCh == nil || masteryCh == nil || rankedCh == nil {
		// The request was canceled before the profile loaders started. Their
		// channels are nil, and receiving from a nil channel would park this
		// request goroutine (and everything it references) forever.
		phases.mark("ranks")
		phases.mark("mastery")
		phases.mark("recent_ranked")
		phases.mark("recent_players")
		a.publicizeOverviewReferences(&response)
		return response
	}
	response.HistoricalRanks = a.cachedOPGGHistoricalRanks(playerRef, reference.Region)
	rankResultValue := <-rankCh
	phases.markSpan("ranks", rankResultValue.started, rankResultValue.ended)
	rankEntry := rankResultValue.value
	ranks := append([]gameplayRank(nil), rankEntry.ranks...)
	rankMilestones, rankCapability := rankEntry.milestones, rankEntry.capability
	ranks, rankCapability = a.applySeasonRankWinRateFallback(ranks, rankCapability, rankSnapshot)
	capabilities = append(capabilities, rankCapability)
	response.RankMilestones = rankMilestonesForRegion(localRankRegion, rankMilestones)
	// 刷新 LP 追踪基线：下一场结算时据此计算胜点变化。
	if isCurrent {
		a.lpTracker.observe(playerRef, ranks, rankCapability)
	}
	masteryResultValue := <-masteryCh
	phases.markSpan("mastery", masteryResultValue.started, masteryResultValue.ended)
	masteryMap, masteryCapability := masteryResultValue.value, masteryResultValue.capability
	windowMatches := matches
	windowAvailable := len(matches) > 0
	windowExhausted := false
	remoteServer := isRemoteTencentServer(client, reference.ServerID)
	shouldLoadWindow := false
	if !isCurrent && shouldLoadOverviewHistory(reference, playerRef, matches) {
		shouldLoadWindow = true
	}
	if a.sgp != nil && shouldLoadWindow && !isRiotRegion(reference.Region) {
		infos, _, more, windowErr := a.sgp.matchHistoryOn(ctx, client, reference.ServerID, playerRef, 0, maximumSummaryMatchCount, !force)
		windowCapability := EndpointCapability{Name: "seven-day-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", Detail: "用于过去 30 天排位与活跃时段统计"}
		var windowPartial *sgpPartialHistoryError
		if errors.As(windowErr, &windowPartial) && isCancellation(windowPartial) {
			windowCapability.State = capabilityCanceled
			windowCapability.Detail = ""
			windowAvailable = true
		} else if windowErr == nil || errors.As(windowErr, &windowPartial) && len(infos) > 0 {
			participantSummary := summarizeRiotParticipants(infos)
			filterSummary := summarizeRiotGameplayFilters(infos)
			windowCapability.State = capabilityAvailable
			details := make([]string, 0, 2)
			if participantSummary.Incomplete > 0 {
				windowCapability.State = capabilityFailed
				details = append(details, fmt.Sprintf("SGP 返回的 %d 场 30 天样本参与者不完整，最近一起玩可能缺失", participantSummary.Incomplete))
			}
			if windowPartial != nil {
				windowCapability.State = capabilityFailed
				details = append(details, "SGP 只返回了部分 30 天统计样本")
			}
			if len(details) > 0 {
				windowCapability.Detail = strings.Join(details, "；")
			}
			windowCapability.Count = len(infos)
			windowAvailable = true
			windowExhausted = !more
			windowEvent := "sgp_summary_history_succeeded"
			if windowPartial != nil {
				windowEvent = "sgp_summary_history_partial"
			}
			windowDiagnostic := map[string]any{
				"event": windowEvent, "returned": len(infos),
				"visible": filterSummary.Visible, "skipped_empty_participants": filterSummary.SkippedEmptyParticipants,
				"filtered_custom": filterSummary.FilteredCustom, "custom_reasons": filterSummary.CustomReasons,
				"incomplete": participantSummary.Incomplete, "single_participant": participantSummary.SingleParticipant,
				"min_participants": participantSummary.MinParticipants, "max_participants": participantSummary.MaxParticipants,
				"participant_counts": participantSummary.Counts, "missing_player_refs": participantSummary.MissingPlayerRefs,
				"games_missing_player_refs": participantSummary.GamesMissingPlayerRef,
			}
			// 补位候选计数：与 sgp_match_history_* 共用 autofillDiagnosticFields。
			for key, value := range autofillDiagnosticFields(participantSummary) {
				windowDiagnostic[key] = value
			}
			if windowPartial != nil {
				windowDiagnostic["reason"] = safeDiagnosticReason(windowPartial)
			}
			a.recordDiagnostic(windowDiagnostic)
			a.recordRiotPerkDiagnostics("sgp", infos, playerRef, 0)
			if len(infos) > len(matches) {
				windowMatches = make([]gameplayMatch, 0, len(infos))
				for _, info := range infos {
					if info == nil || len(info.Participants) == 0 {
						continue
					}
					match := convertRiotMatchInfo(info, playerRef, names, queueLabels, "", reference.ServerID)
					a.recordMatchScores("sgp", match, ctx)
					if !isCustomGameplayMatch(match) {
						windowMatches = append(windowMatches, match)
					}
				}
			}
		} else {
			if isCancellation(windowErr) {
				windowCapability.State = capabilityCanceled
				windowAvailable = true
			} else {
				windowCapability.State = capabilityFailed
				windowCapability.Detail = "所选服务器暂时无法读取 30 天统计样本"
				a.recordDiagnostic(map[string]any{"event": "sgp_summary_history_failed", "reason": safeDiagnosticReason(windowErr)})
			}
		}
		capabilities = append(capabilities, windowCapability)
	} else if !shouldLoadWindow && reference.ServerID != "" && validPlayerReference(playerRef) {
		capabilities = append(capabilities, EndpointCapability{
			Name: "seven-day-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY",
			State: capabilityAvailable, Count: len(matches), Detail: "复用首屏完整战绩样本，避免重复下载",
		})
		a.recordDiagnostic(map[string]any{"event": "sgp_summary_history_skipped", "reason": "reuse_detail_matches", "reused": len(matches)})
	}
	// The detached self-history flight owns this request. A pending or empty
	// self page must not trigger a second synchronous cold LCU history read.
	if !windowAvailable && !remoteServer && !isCurrent {
		windowGames, windowCapabilities, _ := loadGameplayHistoryContext(ctx, client, playerRef, isCurrent, 0, maximumSummaryMatchCount, false)
		windowAvailable = len(windowCapabilities) > 0 && windowCapabilities[0].State == capabilityAvailable
		if len(windowCapabilities) > 0 {
			windowCapability := windowCapabilities[0]
			windowCapability.Name = "seven-day-history"
			windowCapability.Detail = "用于过去 30 天排位与活跃时段统计"
			capabilities = append(capabilities, windowCapability)
		}
		if len(windowGames) > len(matches) {
			windowMatches = make([]gameplayMatch, 0, len(windowGames))
			for _, game := range windowGames {
				match := normalizeGameplayMatch(game, reference, names, queueLabels)
				a.recordMatchScores("lcu", match, ctx)
				if !isCustomGameplayMatch(match) {
					windowMatches = append(windowMatches, match)
				}
			}
		}
		windowExhausted = windowAvailable && len(windowGames) < maximumSummaryMatchCount
		if windowAvailable {
			filterSummary := summarizeLCUGameplayFilters(windowGames)
			a.recordDiagnostic(map[string]any{
				"event": "lcu_summary_history_succeeded", "returned": len(windowGames), "visible": filterSummary.Visible,
				"skipped_empty_participants": filterSummary.SkippedEmptyParticipants, "filtered_custom": filterSummary.FilteredCustom,
				"custom_reasons": filterSummary.CustomReasons, "empty_participant_payloads": filterSummary.EmptyParticipantPayloads,
			})
		}
	}
	capabilities = append(capabilities, masteryCapability)
	masteries := normalizeMasteries(masteryMap, names, 6)
	response.Ranks = ranks
	masteryCount := len(masteryMap)
	if masteryCapability.State == capabilityAvailable {
		response.MasteryChampionCount = &masteryCount
	}
	response.Masteries = masteries
	a.completeOverviewBackground(&response, playerRef)
	response.Capabilities = capabilities
	aggregationStarted := time.Now()
	response.Overall = aggregateMatches(matches, playerRef, nil)
	recentWindowAfter := time.Now().Add(-recentWindowDays * 24 * time.Hour).UnixMilli()
	phases.markSpan("recent_players", aggregationStarted, time.Now())
	rankedResult := <-rankedCh
	phases.markSpan("recent_ranked", rankedResult.started, rankedResult.ended)
	aggregationStarted = time.Now()
	rankedSamples := rankedResult.value
	for _, queueID := range []int64{420, 440} {
		if rankedSamples.ByQueue[queueID] == nil {
			rankedSamples.ByQueue[queueID] = recentRankedMatchesForQueue(matches, queueID, defaultMatchCount)
		}
	}
	rankedSampleMatches := append(append([]gameplayMatch(nil), rankedSamples.ByQueue[420]...), rankedSamples.ByQueue[440]...)
	response.RecentRanked = recentRankedSummary(rankedSampleMatches, playerRef, nil)
	windowReachedCutoff := len(windowMatches) > 0 && windowMatches[len(windowMatches)-1].CreatedAt < recentWindowAfter
	response.ChampionStats = championStats(matches, playerRef, names)
	defaultRankedMatches := recentRankedMatchesForQueue(rankedSampleMatches, response.RecentRanked.QueueID, defaultMatchCount)
	response.Positions = positionStats(defaultRankedMatches, playerRef)
	// 海斗页签的数据来自赛季缓存的逐场快照（seasonRanked），首屏样本路径
	// rankedSamples.ByQueue 只有 420/440 两个键。
	response.RankedQueues = buildGameplayRankedQueues(gameplayRankedQueueTabs(rankedSamples.ByQueue, seasonRanked), playerRef, ranks, reference.Region)
	// 默认队列的顶层雷达复用页签结果，详情与快照的样本选择只做一次。
	response.Ability = response.RankedQueues[strconv.FormatInt(response.RecentRanked.QueueID, 10)].Ability
	response.ActivityHours = activityHours(windowMatches)
	// “最近一起玩”需要每场的完整参与者名单，因此基于已读取的详情页
	// 战绩统计，并限定在最近 30 天内。
	response.RecentPlayers = recentPlayers(windowMatches, playerRef, recentWindowAfter)
	phases.markSpan("recent_players", aggregationStarted, time.Now())
	usableRecentMatches := 0
	for _, match := range windowMatches {
		if match.CreatedAt > 0 && match.CreatedAt < recentWindowAfter {
			continue
		}
		if len(match.Participants) >= 2 {
			usableRecentMatches++
		}
	}
	response.RecentPlayersSampleGames = usableRecentMatches
	a.recordDiagnostic(map[string]any{
		"event": "recent_players_resolved", "window_matches": len(windowMatches), "usable_matches": usableRecentMatches,
		"players": len(response.RecentPlayers), "window_exhausted": windowExhausted, "window_reached_cutoff": windowReachedCutoff,
	})
	spell1Present, spell2Present := 0, 0
	for _, match := range matches {
		if subject, ok := matchSubject(match, playerRef); ok {
			if subject.Spell1ID > 0 {
				spell1Present++
			}
			if subject.Spell2ID > 0 {
				spell2Present++
			}
		}
	}
	a.recordDiagnostic(map[string]any{"event": "overview_loadout_shape", "matches": len(matches), "spell1_present": spell1Present, "spell2_present": spell2Present})
	phases.advance()
	a.publicizeOverviewReferences(&response)
	return response
}

func overviewBudgetCapabilities() []EndpointCapability {
	detail := "overview 18 秒软预算已用尽；保留已读取结果，点击继续可补齐"
	return []EndpointCapability{
		{Name: "ranked-stats", State: capabilityFailed, Detail: detail},
		{Name: "champion-mastery", State: capabilityFailed, Detail: detail},
		{Name: "recent-ranked", State: capabilityFailed, Detail: detail},
		{Name: "recent-players", State: capabilityFailed, Detail: detail},
	}
}

func (a *app) loadRecentRankedSamples(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef, matchFilter string, pagination gameplayPagination, matches []gameplayMatch, names map[int64]string, queueLabels map[int64]string) recentRankedSampleSet {
	// matchFilter/pagination belong to the right-side match list. Keep them in
	// the signature for callers, but deliberately ignore them so career samples
	// never inherit the list's current filter or page state.
	_ = matchFilter
	_ = pagination
	result := recentRankedSampleSet{ByQueue: map[int64][]gameplayMatch{
		420: recentRankedMatchesForQueue(matches, 420, defaultMatchCount),
		440: recentRankedMatchesForQueue(matches, 440, defaultMatchCount),
	}}
	if a == nil || a.sgp == nil || reference.Region != "" || reference.ServerID == "" || !validPlayerReference(playerRef) {
		return result
	}
	type queueResult struct {
		queueID int64
		matches []gameplayMatch
	}
	queueResults := make(chan queueResult, 2)
	var group sync.WaitGroup
	for _, queueID := range []int64{420, 440} {
		queueID := queueID
		group.Add(1)
		go func() {
			defer a.recoverPanic("gameplay.loadRecentRankedSamples.1")

			defer group.Done()
			queueResults <- queueResult{queueID: queueID, matches: a.loadRecentRankedSampleQueue(ctx, client, reference, playerRef, queueID, names, queueLabels, result.ByQueue[queueID])}
		}()
	}
	group.Wait()
	close(queueResults)
	for item := range queueResults {
		result.ByQueue[item.queueID] = item.matches
	}
	return result
}

func (a *app) loadRecentRankedSampleQueue(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, queueID int64, names map[int64]string, queueLabels map[int64]string, fallback []gameplayMatch) []gameplayMatch {
	cacheKey := strings.ToUpper(strings.TrimSpace(reference.ServerID)) + "|" + strings.TrimSpace(playerRef) + "|" + strconv.FormatInt(queueID, 10)
	fresh := overviewFreshHistory(ctx)
	if !fresh {
		if result, ok := a.recentRankedSample(cacheKey, time.Now()); ok {
			a.recordDiagnostic(map[string]any{"event": "recent_ranked_sample_resolved", "source": "cache", "queue_id": queueID, "matches": len(result)})
			return result
		}
	}
	filter := "solo"
	if queueID == 440 {
		filter = "flex"
	}
	infos, _, _, resolution, err := a.loadSGPMatchHistoryPage(ctx, client, reference.ServerID, playerRef, 0, defaultMatchCount, filter, sgpHistoryPageOptions{NoCache: fresh})
	if err != nil || !resolution.ServerFiltered {
		reason := resolution.FallbackReason
		if err != nil {
			reason = safeDiagnosticReason(err)
		}
		a.recordDiagnostic(map[string]any{"event": "recent_ranked_sample_fallback", "queue_id": queueID, "filter": filter, "reason": reason})
		return fallback
	}
	result := make([]gameplayMatch, 0, len(infos))
	for _, info := range infos {
		if info == nil || len(info.Participants) == 0 {
			continue
		}
		match := convertRiotMatchInfo(info, playerRef, names, queueLabels, "", reference.ServerID)
		a.recordMatchScores("sgp", match, ctx)
		if !isCustomGameplayMatch(match) {
			result = append(result, match)
		}
	}
	a.recordRiotPerkDiagnostics("sgp", infos, playerRef, 0)
	a.cacheRecentRankedSample(cacheKey, recentRankedSampleCacheEntry{at: time.Now(), matches: append([]gameplayMatch(nil), result...)})
	a.recordDiagnostic(map[string]any{"event": "recent_ranked_sample_resolved", "source": "sgp-tag", "queue_id": queueID, "filter": filter, "tag": "q_" + strconv.FormatInt(queueID, 10), "matches": len(result), "fresh": fresh})
	return result
}

func (a *app) recentRankedSample(key string, now time.Time) ([]gameplayMatch, bool) {
	a.recentRankedSamplesMu.Lock()
	defer a.recentRankedSamplesMu.Unlock()
	cached, ok := a.recentRankedSamples[key]
	if !ok {
		return nil, false
	}
	if now.Sub(cached.at) >= recentRankedSampleCacheTTL {
		a.removeRecentRankedSampleLocked(key)
		return nil, false
	}
	if element := a.recentRankedSampleEntries[key]; element != nil {
		a.recentRankedSampleOrder.MoveToFront(element)
	}
	return append([]gameplayMatch(nil), cached.matches...), true
}

func (a *app) cacheRecentRankedSample(key string, entry recentRankedSampleCacheEntry) {
	a.recentRankedSamplesMu.Lock()
	defer a.recentRankedSamplesMu.Unlock()
	if a.recentRankedSamples == nil {
		a.recentRankedSamples = make(map[string]recentRankedSampleCacheEntry)
	}
	if a.recentRankedSampleOrder == nil {
		a.recentRankedSampleOrder = list.New()
	}
	if a.recentRankedSampleEntries == nil {
		a.recentRankedSampleEntries = make(map[string]*list.Element)
	}
	a.recentRankedSamples[key] = entry
	if element := a.recentRankedSampleEntries[key]; element != nil {
		a.recentRankedSampleOrder.MoveToFront(element)
	} else {
		a.recentRankedSampleEntries[key] = a.recentRankedSampleOrder.PushFront(key)
	}
	for len(a.recentRankedSamples) > recentRankedSampleCacheMax {
		back := a.recentRankedSampleOrder.Back()
		if back == nil {
			break
		}
		a.removeRecentRankedSampleLocked(back.Value.(string))
	}
}

func (a *app) removeRecentRankedSampleLocked(key string) {
	delete(a.recentRankedSamples, key)
	if element := a.recentRankedSampleEntries[key]; element != nil {
		a.recentRankedSampleOrder.Remove(element)
		delete(a.recentRankedSampleEntries, key)
	}
}

// gameplayRankedQueueTab 是总览页队列切换器里的一个页签。
// 海克斯大乱斗在官方队列目录里对应 2300/2400/3270 三个 ID（queue_groups.go 的
// hextech-aram 组，三个 ID 的中文名都是「海克斯大乱斗」），UI 上合并成一个
// 页签，所以这里用队列集合而不是单个 ID。
type gameplayRankedQueueTab struct {
	// Key 是前端页签标识，也是 rankedQueues 这个 map 的键。
	Key string
	// Label 是页签与卡片上显示的队列名。
	Label string
	// QueueIDs 是归属这个页签的全部队列 ID；单队列页签就是它自己。
	QueueIDs []int64
	// Matches 来自首屏详情战绩样本，Cached 来自赛季缓存的逐场快照。
	// 海斗页签只有 Cached——首屏样本路径只按 420/440 取队列样本。
	Matches []gameplayMatch
	Cached  []seasonRankedMatch
}

// gameplayRankedQueueTabs 拼出总览页要渲染的页签。海斗页签只在真的有样本时
// 才产出：没有海斗场次的玩家不该看到一个点进去全是空的页签（评审 6.1）。
func gameplayRankedQueueTabs(byQueue map[int64][]gameplayMatch, seasonRanked []seasonRankedMatch) []gameplayRankedQueueTab {
	tabs := []gameplayRankedQueueTab{
		{Key: "420", Label: rankedQueueLabel(seasonQueueSoloDuo), QueueIDs: []int64{seasonQueueSoloDuo}, Matches: byQueue[seasonQueueSoloDuo], Cached: seasonRanked},
		{Key: "440", Label: rankedQueueLabel(seasonQueueFlex), QueueIDs: []int64{seasonQueueFlex}, Matches: byQueue[seasonQueueFlex], Cached: seasonRanked},
	}
	mayhem := make([]seasonRankedMatch, 0, len(seasonRanked))
	for _, item := range seasonRanked {
		if seasonMayhemQueue(item.QueueID) {
			mayhem = append(mayhem, item)
		}
	}
	if len(mayhem) > 0 {
		tabs = append(tabs, gameplayRankedQueueTab{
			Key: strconv.FormatInt(seasonMayhemPrimaryQueueID, 10),
			// 三个海斗队列合并成一个页签，所以页签名用组名而不是某个队列 ID 的名字。
			Label:    rankedQueueLabel(seasonMayhemPrimaryQueueID),
			QueueIDs: append([]int64(nil), seasonMayhemQueueIDs...),
			Cached:   mayhem,
		})
	}
	return tabs
}

// gameplayRankedTabHasPositions 判断一个页签是否有「分路」这个概念。
// 海克斯大乱斗是 ARAM 系（hextech-aram 组），没有 top/jungle/middle/bottom/
// utility 的位置口径，所以位置偏好与七维能力雷达（依赖同位置对位）在这个页签
// 下根本不成立——不是「样本不足」，是「口径不适用」。此时后端不下发这两块，
// 前端也不渲染，绝不能回退到不分队列的全量统计再挂一个海斗的标签。
func (tab gameplayRankedQueueTab) gameplayRankedTabHasPositions() bool {
	return len(tab.QueueIDs) == 1 && !seasonMayhemQueue(tab.QueueIDs[0])
}

func buildGameplayRankedQueues(tabs []gameplayRankedQueueTab, playerRef string, ranks []gameplayRank, region string) map[string]gameplayRankedQueueStats {
	queues := make(map[string]gameplayRankedQueueStats, len(tabs))
	for _, tab := range tabs {
		if len(tab.QueueIDs) == 0 {
			continue
		}
		queueID := tab.QueueIDs[0]
		samples := gameplayRankedTabSamples(tab)
		cached := gameplayRankedTabCached(tab)
		stats := gameplayRankedQueueStats{
			PositionQueueID: queueID, PositionQueueLabel: tab.Label,
		}
		if len(tab.QueueIDs) == 1 {
			// 单队列页签（420/440）优先详情战绩，不足时按队列读取赛季快照。
			recent := recentRankedSummaryForQueue(samples, playerRef, cached, queueID)
			stats.RecentRanked = &recent
		} else {
			recent := recentRankedSummaryForQueues(samples, playerRef, cached, tab.QueueIDs, tab.Label)
			stats.RecentRanked = &recent
		}
		if tab.gameplayRankedTabHasPositions() {
			stats.Ability = buildGameplayAbilityProfileForQueueWithSnapshot(samples, playerRef, cached, ranks, region, queueID)
			stats.AbilitySampleGames = gameplayAbilitySampleGamesForQueueWithSnapshot(samples, playerRef, cached, queueID)
			stats.Positions = positionStatsForQueue(samples, playerRef, queueID)
		}
		// 页签名以后端为准回写一次，避免调用方传空 Label 时前端只能猜。
		if stats.RecentRanked != nil && stats.RecentRanked.QueueLabel == "" {
			stats.RecentRanked.QueueLabel = tab.Label
		}
		if stats.RecentRanked != nil && stats.RecentRanked.QueueID == 0 {
			stats.RecentRanked.QueueID = queueID
		}
		queues[tab.Key] = stats
	}
	return queues
}

// gameplayRankedTabSamples 把页签的首屏详情战绩裁到本页签的队列集合。
// 单队列页签复用 recentRankedMatchesForQueue（与既有行为完全一致）；
// 多队列页签走集合版本，绝不能落到「非 420/440 就不过滤」的老兜底上。
func gameplayRankedTabSamples(tab gameplayRankedQueueTab) []gameplayMatch {
	if len(tab.QueueIDs) == 1 {
		return recentRankedMatchesForQueue(tab.Matches, tab.QueueIDs[0], defaultMatchCount)
	}
	return recentRankedMatchesForQueues(tab.Matches, tab.QueueIDs, defaultMatchCount)
}

// gameplayRankedTabCached 把赛季缓存里的逐场快照裁到本页签的队列集合。
func gameplayRankedTabCached(tab gameplayRankedQueueTab) []seasonRankedMatch {
	if len(tab.Cached) == 0 {
		return nil
	}
	wanted := make(map[int64]bool, len(tab.QueueIDs))
	for _, queueID := range tab.QueueIDs {
		wanted[queueID] = true
	}
	result := make([]seasonRankedMatch, 0, len(tab.Cached))
	for _, item := range tab.Cached {
		if wanted[item.QueueID] {
			result = append(result, item)
		}
	}
	return result
}

// recentRankedMatchesForQueues 是 recentRankedMatchesForQueue 的多队列版本。
// 注意：这里对「不在集合里的队列」一律过滤掉，没有老函数那种
// 「queueID 不是 420/440 就全收」的兜底——那个兜底会把别的队列的场次
// 算进当前页签，属于伪造口径。
func recentRankedMatchesForQueues(matches []gameplayMatch, queueIDs []int64, limit int) []gameplayMatch {
	wanted := make(map[int64]bool, len(queueIDs))
	for _, queueID := range queueIDs {
		wanted[queueID] = true
	}
	filtered := make([]gameplayMatch, 0, min(len(matches), limit))
	for _, match := range matches {
		if wanted[match.QueueID] && (match.Result == "win" || match.Result == "loss") {
			filtered = append(filtered, match)
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].CreatedAt > filtered[j].CreatedAt })
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

// ---------------------------------------------------------------------------
// R116-E P2-6：海克斯 → 出装 静态查询的 HTTP 出口
//
// 数据全部来自本地赛季缓存（season-stats/sgp/<accountHash>-s26.json）里本人的
// AugmentSamples，零额外网络请求、不碰 Riot 配额、不调用 enterRiotLimitQueue。
// ---------------------------------------------------------------------------

// seasonMayhemBuildsResponse 是 P2-6 静态查询的响应。
// Available=false 时前端整块不渲染——包括「样本不足」和「读不到样本」两种情况，
// 都不该在英雄详情页留一个点进去全是空的区块（评审 6.1）。
type seasonMayhemBuildsResponse struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// Scope 固定是 current-account：这份样本只属于当前登录的英雄联盟账号，
	// 不是页面上正在浏览的那个英雄详情页所属的账号（详情页本来就是全服口径）。
	Scope         string                    `json:"scope,omitempty"`
	Season        string                    `json:"season,omitempty"`
	ChampionID    int64                     `json:"championId,omitempty"`
	AugmentID     int64                     `json:"augmentId,omitempty"`
	MinimumSample int                       `json:"minimumSample"`
	SampleGames   int                       `json:"sampleGames"`
	Groups        []seasonAugmentBuildGroup `json:"groups,omitempty"`
}

func seasonMayhemBuildsUnavailable(reason string) seasonMayhemBuildsResponse {
	return seasonMayhemBuildsResponse{Available: false, Reason: reason, Scope: "current-account", MinimumSample: seasonAugmentMinimumSample}
}

// handleGameplaySeasonMayhemBuilds 服务英雄详情页「构筑」tab 的个人海斗出装查询。
// GET /api/gameplay/season-mayhem-builds?championId=<id>[&augmentId=<id>][&minimumSample=<n>]
func (a *app) handleGameplaySeasonMayhemBuilds(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	championID, championErr := strconv.ParseInt(strings.TrimSpace(query.Get("championId")), 10, 64)
	if championErr != nil || championID <= 0 {
		http.Error(w, "championId required", http.StatusBadRequest)
		return
	}
	// augmentId 是可选的：给了就只查这一个海克斯（工单判据里的形态），
	// 不给就返回本人在这个英雄上用得最多、且达到门槛的前几个。
	var augmentID int64
	if raw := strings.TrimSpace(query.Get("augmentId")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			http.Error(w, "invalid augmentId", http.StatusBadRequest)
			return
		}
		augmentID = parsed
	}
	// 门槛可配置（工单 P3 判据第 2 条），但夹在 [1, seasonAugmentSampleLimit] 里，
	// 免得一个 ?minimumSample=0 把「1 场也算规律」放出来。
	minimumSample := seasonAugmentMinimumSample
	if raw := strings.TrimSpace(query.Get("minimumSample")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			http.Error(w, "invalid minimumSample", http.StatusBadRequest)
			return
		}
		minimumSample = min(parsed, seasonAugmentSampleLimit)
	}

	_, player, err := a.gameplayClient()
	if err != nil {
		respondJSON(w, seasonMayhemBuildsUnavailable("未连接英雄联盟客户端，读不到本人赛季样本"))
		return
	}
	if a.storage == nil {
		respondJSON(w, seasonMayhemBuildsUnavailable("本地存储不可用"))
		return
	}
	accountHash := a.storage.accountHash(player)
	season, _ := currentRankedSeason(time.Now())
	if accountHash == "" {
		respondJSON(w, seasonMayhemBuildsUnavailable("当前账号标识不可用"))
		return
	}
	cache, err := a.storage.loadSeasonStats(seasonStatsSource, accountHash, season)
	if err != nil {
		// 读不到就是读不到。不用最近 20 场代替、不猜、不编。
		respondJSON(w, seasonMayhemBuildsUnavailable("本赛季还没有可读取的海克斯大乱斗样本"))
		return
	}
	report := seasonAugmentBuildReportFor(cache.AugmentSamples, championID, augmentID, minimumSample, seasonAugmentBuildGroupLimit, seasonAugmentBuildComboLimit)
	response := seasonMayhemBuildsResponse{
		Available: len(report.Groups) > 0, Scope: "current-account", Season: season,
		ChampionID: championID, AugmentID: augmentID,
		MinimumSample: report.MinimumSample, SampleGames: report.SampleGames,
		Groups: report.Groups,
	}
	if !response.Available {
		response.Reason = fmt.Sprintf("本人海克斯大乱斗样本不足（该英雄 %d 场，每个海克斯需 ≥%d 场）", report.SampleGames, report.MinimumSample)
		respondJSON(w, response)
		a.recordDiagnostic(map[string]any{
			"event": "season_mayhem_builds_insufficient", "champion_id": championID, "augment_id": augmentID,
			"sample_games": report.SampleGames, "minimum_sample": report.MinimumSample,
			"total_samples": len(cache.AugmentSamples),
		})
		return
	}
	a.attachSeasonMayhemItemNames(r.Context(), response.Groups)
	respondJSON(w, response)
	a.recordDiagnostic(map[string]any{
		"event": "season_mayhem_builds_resolved", "champion_id": championID, "augment_id": augmentID,
		"groups": len(response.Groups), "sample_games": report.SampleGames,
		"total_samples": len(cache.AugmentSamples),
	})
}

// attachSeasonMayhemItemNames 用已有的 Data Dragon 静态目录把装备 ID 翻成中文名。
// 目录读不到就整块留空（前端回落到「装备 <id>」），绝不编名字——
// 数据准确性红线：证据不足明确降级，不用推断值代替。
func (a *app) attachSeasonMayhemItemNames(ctx context.Context, groups []seasonAugmentBuildGroup) {
	if a == nil || a.champions == nil || len(groups) == 0 {
		return
	}
	names := a.seasonMayhemItemNames(ctx)
	if len(names) == 0 {
		return
	}
	for groupIndex := range groups {
		for comboIndex := range groups[groupIndex].Combos {
			combo := &groups[groupIndex].Combos[comboIndex]
			resolved := make([]string, 0, len(combo.ItemIDs))
			missing := 0
			for _, id := range combo.ItemIDs {
				name := strings.TrimSpace(names[id])
				if name == "" {
					missing++
					continue
				}
				resolved = append(resolved, name)
			}
			// 只要有一件翻不出来就整组不给名字：一半有名一半是 ID 的列表
			// 比统一的 ID 列表更容易被误读成「这几件才是核心」。
			if missing > 0 || len(resolved) != len(combo.ItemIDs) {
				continue
			}
			combo.ItemNames = resolved
		}
	}
}

// seasonMayhemItemNames 返回 装备 ID → 中文名。loadStaticDescriptions 自带缓存，
// 这里只加一个短超时，避免目录冷启动时把一个纯本地查询拖成十几秒。
func (a *app) seasonMayhemItemNames(ctx context.Context) map[int64]string {
	loadCtx, cancel := context.WithTimeout(withDDragonForegroundRequired(ctx), 6*time.Second)
	defer cancel()
	descriptions, err := a.champions.loadStaticDescriptions(loadCtx)
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "season_mayhem_item_names_unavailable", "reason": safeDiagnosticReason(err)})
		return nil
	}
	names := make(map[int64]string, len(descriptions))
	for key, description := range descriptions {
		file, ok := strings.CutPrefix(key, "item/")
		if !ok {
			continue
		}
		id, parseErr := strconv.ParseInt(strings.TrimSuffix(file, ".png"), 10, 64)
		if parseErr != nil || id <= 0 || strings.TrimSpace(description.Name) == "" {
			continue
		}
		names[id] = description.Name
	}
	return names
}

func recentRankedMatchesForQueue(matches []gameplayMatch, queueID int64, limit int) []gameplayMatch {
	filtered := make([]gameplayMatch, 0, min(len(matches), limit))
	for _, match := range matches {
		if (queueID != 420 && queueID != 440 || match.QueueID == queueID) && (match.Result == "win" || match.Result == "loss") {
			filtered = append(filtered, match)
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].CreatedAt > filtered[j].CreatedAt })
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

// overviewChampionNames 合并本机客户端目录与 Data Dragon 中文目录：
// 客户端目录在启动初期可能尚未加载完成，导致首次渲染出现“英雄 35”
// 这类占位名，合并线上目录后首屏即可显示正确名称。
func (a *app) overviewChampionNames(ctx context.Context) map[int64]string {
	if a.riot == nil || a.riot.champions == nil {
		names := bundledChampionNames()
		for id, name := range a.championNames() {
			names[id] = name
		}
		return names
	}
	if names := bundledChampionNames(); len(names) > 0 {
		provider := a.riot.champions
		provider.mu.Lock()
		patch := provider.patch
		if patch == "" || strings.HasPrefix(patch, "16.19.") {
			for id, meta := range provider.championMeta {
				if meta.NameZH != "" {
					names[int64(id)] = meta.NameZH
				}
			}
			provider.mu.Unlock()
			for id, name := range a.championNames() {
				names[id] = name
			}
			return names
		}
		provider.mu.Unlock()
	}
	boundedCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	return a.riotChampionNames(boundedCtx)
}

func summarizeRiotParticipants(infos []*riotMatchInfo) participantCompletenessSummary {
	summary := participantCompletenessSummary{Counts: make(map[int]int)}
	for _, info := range infos {
		if info == nil {
			continue
		}
		participantCount := len(info.Participants)
		summary.Counts[participantCount]++
		if summary.MinParticipants == 0 || participantCount < summary.MinParticipants {
			summary.MinParticipants = participantCount
		}
		if participantCount > summary.MaxParticipants {
			summary.MaxParticipants = participantCount
		}
		if participantCount == 1 {
			summary.SingleParticipant++
		}
		if riotRosterIncomplete(*info) {
			summary.Incomplete++
		}
		missingInGame := 0
		for _, participant := range info.Participants {
			if strings.TrimSpace(participant.PUUID) == "" {
				summary.MissingPlayerRefs++
				missingInGame++
			}
		}
		if missingInGame > 0 {
			summary.GamesMissingPlayerRef++
		}
		// 补位候选的证据计数：只统计召唤师峡谷单双排/灵活组排，用于真机核验。
		// 走 riotAutofillCandidates 而不是 riotAutofillFlags——标签总开关默认
		// 关闭（R121 P1-1），但计数必须照常产出，否则永远拿不到真机数据。
		if seasonClassicRankedQueue(info.QueueID) {
			flags, evidence := riotAutofillCandidates(info)
			if !evidence {
				summary.AutofillNoEvidence++
			}
			for index, participant := range info.Participants {
				if index < len(flags) && flags[index] {
					summary.AutofillCandidates++
					continue
				}
				team := riotLaneKeyValue(participant.TeamPosition)
				individual := riotLaneKeyValue(participant.IndividualPosition)
				if team != "" && individual != "" && team != individual {
					// 两个推算位置都有值但不一致。R121 P1-2：这只能说明「孤立
					// 推算」与「加队伍约束后的推算」不同，不能断言成换位。
					summary.PositionMismatch++
				}
			}
		}
	}
	return summary
}

// autofillDiagnosticFields 把补位候选的三个计数拼成诊断事件字段。
//
// 抽成函数的唯一理由：这三个键要同时进 sgp_match_history_*（战绩分页）与
// sgp_summary_history_*（30 天窗口）两个事件，两处各写一遍必然会漂移——
// R119 台账工单 P2-1 实测过「删掉其中一行赋值，全部测试仍然通过」。现在两个
// 事件都调用本函数，键名与取值只有一个来源，且有直接的单元断言。
//
// 键名一律中性：autofill_candidates 是**候选**人数（标签总开关默认关闭，
// 一个标签都没打，不能叫 tagged）；position_mismatch 只说两个推算位置不一致，
// 不断言成因；autofill_no_evidence 是整场降级的场次数。
func autofillDiagnosticFields(summary participantCompletenessSummary) map[string]any {
	return map[string]any{
		"autofill_candidates":  summary.AutofillCandidates,
		"position_mismatch":    summary.PositionMismatch,
		"autofill_no_evidence": summary.AutofillNoEvidence,
	}
}

func riotRosterIncomplete(info riotMatchInfo) bool {
	if isCustomGameplayMatch(gameplayMatch{QueueID: info.QueueID, GameMode: info.GameMode, GameType: info.GameType}) {
		return false
	}
	participantCount := len(info.Participants)
	// 斗魂竞技场的队伍和总人数会随版本变化，只把“仅返回本人”视为
	// 明确不完整；其余常规英雄联盟模式应返回完整的十名参与者。
	if isArenaQueue(info.QueueID, info.GameMode) {
		return participantCount <= 1
	}
	return participantCount < 10
}

// loadDetailedMatches 读取带全部参与者的战绩列表。国服客户端的
// match-details 接口新版本只返回本人数据，因此优先走 SGP 网关一次拿到
// 整页完整对局；SGP 不可用时回退到旧的“列表 + 逐场详情”方式。
// loadDetailedMatches 读取带完整参与者的战绩页，并返回分页信息。
// SGP 会跳过缺少 json 的对局，导致一页有效场次可能少于请求数；分页的
// Count 因此使用服务器侧实际消费的条目数，前端据此推进下一页偏移量，
// 避免“一页不满 20 场就误判没有更多”或偏移错位导致的重复。
type matchHistoryFilterResolution struct {
	Filter         string
	ServerFiltered bool
	Fallback       bool
	FallbackReason string
}

func (resolution matchHistoryFilterResolution) pagination(begIndex, count int, more bool) gameplayPagination {
	return gameplayPagination{
		BegIndex: begIndex, Count: count, HasMore: more, Filter: resolution.Filter,
		ServerFiltered: resolution.ServerFiltered, FilterFallback: resolution.Fallback,
		FilterFallbackReason: resolution.FallbackReason,
	}
}

type sgpHistoryPageOptions struct {
	NoCache       bool
	QueueID       int64
	FallbackCount int
}

func (a *app) loadSGPMatchHistoryPage(ctx context.Context, client *LCUClient, serverID, playerRef string, begIndex, count int, matchFilter string, options ...sgpHistoryPageOptions) ([]*riotMatchInfo, int, bool, matchHistoryFilterResolution, error) {
	matchFilter = normalizeGameplayMatchFilter(matchFilter)
	spec := matchHistoryFilterFor(matchFilter)
	resolution := matchHistoryFilterResolution{Filter: matchFilter}
	useCache, fallbackCount := true, count
	if len(options) > 0 {
		option := options[0]
		useCache = !option.NoCache
		if option.FallbackCount > 0 {
			fallbackCount = option.FallbackCount
		}
		if option.QueueID > 0 {
			// Reuse only a tag already validated by the queue mapping. Live
			// rows use the current queue, rather than a union of sibling queues.
			tag := fmt.Sprintf("q_%d", option.QueueID)
			if slices.Contains(spec.Tags, tag) {
				spec.Tags = []string{tag}
				spec.AllowedQueues, spec.AllowedGroups = int64Set(option.QueueID), nil
				spec.Key += ":" + tag
			} else {
				spec.Tags = nil
			}
		}
	}
	if !spec.available() {
		if matchFilter != "all" {
			resolution.Fallback = true
			resolution.FallbackReason = "当前模式没有可验证的单一 SGP tag，已使用客户端筛选"
		}
		infos, consumed, more, err := a.sgp.matchHistoryOn(ctx, client, serverID, playerRef, begIndex, fallbackCount, useCache)
		return infos, consumed, more, resolution, err
	}
	state := a.queueFilterCapability(serverID, spec.Key)
	if state != queueFilterCapabilityUnsupported {
		infos, consumed, more, err := a.sgp.matchHistoryFilteredOn(ctx, client, serverID, playerRef, begIndex, count, spec.Tags, useCache)
		var partialErr *sgpPartialHistoryError
		usablePartial := errors.As(err, &partialErr) && len(infos) > 0
		if (err == nil || usablePartial) && spec.acceptsAll(infos) {
			a.setQueueFilterCapability(serverID, spec.Key, queueFilterCapabilitySupported)
			resolution.ServerFiltered = true
			if begIndex == 0 {
				a.recordDiagnostic(map[string]any{
					"event":  "sgp_match_filter_resolved",
					"filter": matchFilter, "tags": spec.Tags, "state": queueFilterCapabilitySupported,
					"returned": len(infos),
				})
			}
			return infos, consumed, more, resolution, err
		}
		resolution.Fallback = true
		if err != nil {
			resolution.FallbackReason = "SGP tag 请求失败，已使用客户端筛选：" + safeDiagnosticReason(err)
		} else {
			resolution.FallbackReason = "SGP 网关未按 tag 过滤返回结果，已使用客户端筛选"
			a.setQueueFilterCapability(serverID, spec.Key, queueFilterCapabilityUnsupported)
		}
	} else {
		resolution.Fallback = true
		resolution.FallbackReason = "当前 SGP 网关已确认不支持该 tag，已使用客户端筛选"
	}
	if begIndex == 0 {
		a.recordDiagnostic(map[string]any{
			"event":  "sgp_match_filter_fallback",
			"filter": matchFilter, "tags": spec.Tags, "reason": resolution.FallbackReason,
		})
	}
	infos, consumed, more, err := a.sgp.matchHistoryOn(ctx, client, serverID, playerRef, begIndex, fallbackCount, useCache)
	return infos, consumed, more, resolution, err
}

func (a *app) loadDetailedMatches(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, isCurrent bool, begIndex, count int, matchFilter string, names map[int64]string, queueLabels map[int64]string) (result []gameplayMatch, caps []EndpointCapability, page gameplayPagination) {
	defer func() {
		filter := normalizeGameplayMatchFilter(matchFilter)
		for _, capability := range caps {
			if capability.HistoryStatus == "official" {
				page.HistoryServiceDown = true
			}
		}
		if (filter == "all" || page.ServerFiltered) && !page.HistoryServiceDown {
			return
		}
		if reference.ServerID == "" && a.sgp != nil {
			reference.ServerID, _, _ = a.sgp.available(client)
		}
		known, localConsumed, localMore := a.retainedFilterHistory(client, reference, playerRef, filter, begIndex, count, names, queueLabels)
		page.LocalHasMore = localMore
		page.Count = max(page.Count, localConsumed)
		if localMore {
			page.HasMore = true
		}
		result = mergeFallbackHistory(filter, known, result)
		page.Filter = filter
		page.FilterFallback = true
		latest, ended := int64(0), int64(0)
		if len(result) > 0 {
			latest, ended = result[0].GameID, result[0].EndedAt
		}
		a.recordDiagnostic(map[string]any{"event": "match_filter_view", "filter": filter, "source": "client-fallback", "count": len(result), "latest_game_id": latest, "latest_ended_at": ended, "all_list_count": len(mergeFallbackHistory(filter, known, nil)), "missing_count": missingHistoryMatches(filter, known, result)})
	}()

	ctx = context.WithValue(ctx, sgpDecodeCountContextKey{}, &overviewLoadCost{})
	clientRegion, _ := clientRegionInfo(client)
	if isRiotRegion(clientRegion) {
		reference.Region = clientRegion
	}
	sgpDetail := ""
	filterResolution := matchHistoryFilterResolution{Filter: normalizeGameplayMatchFilter(matchFilter)}
	serverID := reference.ServerID
	if serverID == "" && a.sgp != nil {
		serverID, _, _ = a.sgp.available(client)
	}
	remoteServer := isRemoteTencentServer(client, serverID)
	decision := resolveMatchHistoryDataSources(matchHistoryDataSourceInput{
		PlayerReferenceValid: validPlayerReference(playerRef),
		LCUConnected:         client != nil,
		RemoteServer:         remoteServer,
		SGPAvailable:         a.sgp != nil && serverID != "" && clientRegion == "TENCENT",
	}, clientRegion)
	attempts := make([]DataSourceAttempt, 0, len(decision.Sources)+1)
	fallbackReason := ""
	if isRiotRegion(clientRegion) && !isCurrent {
		matches, pagination, err := a.loadClientRiotHistory(ctx, clientRegion, playerRef, begIndex, count, matchFilter, names, queueLabels, reference)
		attempt := DataSourceAttempt{Source: dataSourceRiot, Outcome: dataSourceSuccess}
		if err == nil {
			attempts = append(attempts, attempt)
			capabilities := []EndpointCapability{{Name: "match-history", Path: "riot: /lol/match/v5/matches/by-puuid/{player}/ids", State: capabilityAvailable, Count: len(matches), Attempts: attempts}, {Name: "match-details", Path: "riot: /lol/match/v5/matches/{match}", State: capabilityAvailable, Count: len(matches), Attempts: attempts}}
			a.recordDiagnostic(map[string]any{"event": "match_history_data_source_decision", "reason": decision.Reason, "client_region": clientRegion, "selected": dataSourceRiot, "attempts": attempts})
			return matches, capabilities, pagination
		}
		if ctx.Err() != nil {
			return nil, []EndpointCapability{{Name: "match-history", State: capabilityCanceled}}, gameplayPagination{}
		}
		attempt.Outcome, attempt.Message = dataSourceFailed, riotHistoryFailureMessage(err)
		attempts = append(attempts, attempt)
		fallbackReason = riotHistoryFailureCategory(err)
	}
	if !isRiotRegion(clientRegion) && (len(decision.Sources) == 0 || decision.Sources[0] != dataSourceSGP) {
		attempts = append(attempts, DataSourceAttempt{Source: dataSourceSGP, Outcome: dataSourceDisabled, Message: "当前查询没有可用的 SGP 路由"})
		fallbackReason = decision.Reason
	}
	if !isRiotRegion(clientRegion) && a.sgp != nil && a.sgp.historyCircuitCooling(serverID, "SUMMARY", false) {
		capabilities := []EndpointCapability{{Name: "match-history", State: capabilityFailed, HistoryStatus: "official", Detail: historyServerUnavailableMessage}, {Name: "match-details", State: capabilityFailed, HistoryStatus: "official", Detail: historyServerUnavailableMessage}}
		return nil, capabilities, filterResolution.pagination(begIndex, 0, false)
	}
	if len(decision.Sources) > 0 && decision.Sources[0] == dataSourceSGP {
		infos, consumed, more, resolvedFilter, historyErr := a.loadSGPMatchHistoryPage(ctx, client, serverID, playerRef, begIndex, count, matchFilter, sgpHistoryPageOptions{NoCache: overviewFreshHistory(ctx)})
		filterResolution = resolvedFilter
		var partialErr *sgpPartialHistoryError
		if errors.As(historyErr, &partialErr) && isCancellation(partialErr) {
			return nil, []EndpointCapability{{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: capabilityCanceled, Attempts: attempts}}, filterResolution.pagination(begIndex, 0, false)
		}
		if historyErr == nil || errors.As(historyErr, &partialErr) && len(infos) > 0 {
			if begIndex == 0 && normalizeGameplayMatchFilter(matchFilter) == "all" {
				ids := make([]string, 0, len(infos))
				for _, info := range infos {
					if info != nil {
						ids = append(ids, strconv.FormatInt(info.GameID, 10))
					}
				}
				recordOverviewAllHistory(ctx, ids)
			}
			attempt := DataSourceAttempt{Source: dataSourceSGP, Outcome: dataSourceSuccess}
			if partialErr != nil {
				attempt.Outcome = dataSourceFailed
				attempt.Message = safeDiagnosticReason(partialErr)
				fallbackReason = "sgp-partial-failed"
			}
			attempts = append(attempts, attempt)
			matches := make([]gameplayMatch, 0, len(infos))
			if begIndex == 0 && len(infos) > 0 && infos[0] != nil && sgpPageDecodeFailures(ctx) == 0 {
				recordOverviewHistoryHead(ctx, infos[0].GameID)
			}
			participantSummary := summarizeRiotParticipants(infos)
			filterSummary := summarizeRiotGameplayFilters(infos)
			for _, info := range infos {
				if info == nil || len(info.Participants) == 0 {
					continue
				}
				a.checkArenaGroupTruth(client, serverID, info)
				match := convertRiotMatchInfo(info, playerRef, names, queueLabels, "", serverID)
				a.recordMatchScores("sgp", match, ctx)
				if !isCustomGameplayMatch(match) {
					matches = append(matches, match)
				}
			}
			a.recordRiotPerkDiagnostics("sgp", infos, playerRef, 0)
			if isCurrent && begIndex == 0 {
				a.observeOverviewSource("sgp")
			}
			detailState := capabilityAvailable
			detailText := "通过官方 SGP 网关读取完整对局数据"
			if participantSummary.Incomplete > 0 {
				detailState = capabilityFailed
				detailText = fmt.Sprintf("SGP 返回的 %d 场对局参与者不完整，当前只能展示接口实际返回的数据", participantSummary.Incomplete)
			}
			if partialErr != nil {
				detailState = capabilityFailed
				detailText += "；SGP 分页读取中途失败，本页仅展示已成功返回的对局"
			}
			historyState := capabilityAvailable
			historyDetail := ""
			if partialErr != nil {
				historyState = capabilityFailed
				historyDetail = "SGP 分页读取中途失败，本页仅展示已成功返回的对局"
			}
			capabilities := []EndpointCapability{
				{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: historyState, Count: len(matches), Detail: historyDetail, Attempts: attempts, FallbackReason: fallbackReason},
				{Name: "match-details", Path: "sgp: 同一请求返回全部参与者", State: detailState, Count: len(matches), Detail: detailText, Attempts: attempts, FallbackReason: fallbackReason},
			}
			event := "sgp_match_history_succeeded"
			if partialErr != nil {
				event = "sgp_match_history_partial"
			}
			diagnostic := map[string]any{
				"event":    event,
				"returned": len(infos), "visible": len(matches), "consumed": consumed,
				"decode_failed": sgpPageDecodeFailures(ctx),
				"filter":        filterResolution.Filter, "server_filtered": filterResolution.ServerFiltered,
				"skipped_empty_participants": filterSummary.SkippedEmptyParticipants,
				"filtered_custom":            filterSummary.FilteredCustom, "custom_reasons": filterSummary.CustomReasons,
				"incomplete": participantSummary.Incomplete, "single_participant": participantSummary.SingleParticipant,
				"min_participants": participantSummary.MinParticipants, "max_participants": participantSummary.MaxParticipants,
				"participant_counts": participantSummary.Counts, "missing_player_refs": participantSummary.MissingPlayerRefs,
				"games_missing_player_refs": participantSummary.GamesMissingPlayerRef,
			}
			// 补位候选的证据计数：三个键统一由 autofillDiagnosticFields 产出，
			// 与 sgp_summary_history_* 共用同一来源，避免两处各写一遍再漂移
			// （R119 台账工单 P2-1）。标签总开关默认关闭期间照常统计。
			for key, value := range autofillDiagnosticFields(participantSummary) {
				diagnostic[key] = value
			}
			if partialErr != nil {
				diagnostic["reason"] = safeDiagnosticReason(partialErr)
			}
			a.recordDiagnostic(diagnostic)
			pagination := filterResolution.pagination(begIndex, consumed, more)
			pagination.Partial = partialErr != nil
			pagination.BudgetExceeded = partialErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
			if pagination.BudgetExceeded {
				pagination.HasMore = true
			}
			return matches, capabilities, pagination
		} else {
			if isCancellation(historyErr) {
				return nil, []EndpointCapability{{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: capabilityCanceled, Attempts: attempts}}, filterResolution.pagination(begIndex, 0, false)
			}
			reason := safeDiagnosticReason(historyErr)
			attempts = append(attempts, DataSourceAttempt{Source: dataSourceSGP, Outcome: dataSourceFailed, Message: reason, StatusCode: historyFailureStatus(historyErr)})
			fallbackReason = "sgp-failed"
			a.recordDiagnostic(map[string]any{
				"event":    "sgp_match_history_failed",
				"fallback": map[bool]string{true: "none", false: "lcu"}[remoteServer],
				"reason":   reason,
			})
			if remoteServer {
				detail := "所选服务器的战绩暂时无法读取"
				if historyServerError(historyErr) {
					detail = historyServerUnavailableMessage
				}
				capabilities := []EndpointCapability{
					{Name: "match-history", Path: "sgp: /match-history-query/v1/products/lol/player/{player}/SUMMARY", State: capabilityFailed, Detail: detail, Attempts: attempts, FallbackReason: fallbackReason},
					{Name: "match-details", Path: "sgp: 同一请求返回全部参与者", State: capabilityFailed, Detail: detail, Attempts: attempts, FallbackReason: fallbackReason},
				}
				if retry := a.sgp.historyRetryAfter(serverID); retry > 0 || historyServerError(historyErr) {
					for i := range capabilities {
						capabilities[i].HistoryStatus = "official"
						capabilities[i].RetryAfter = retry
					}
				}
				return nil, capabilities, filterResolution.pagination(begIndex, 0, false)
			}
			sgpDetail = "战绩读取失败，已切换备用数据"
			if historyServerError(historyErr) {
				sgpDetail = historyServerUnavailableMessage
			}
		}
	} else if region, platform := client.platformInfo(); strings.EqualFold(region, "TENCENT") {
		if platform == "" {
			sgpDetail = "SGP 不可用：未能从客户端识别所在子服务器（rso_platform_id）"
		} else if _, known := tencentSGPServers[strings.ToUpper(platform)]; !known {
			sgpDetail = "SGP 不可用：未收录的国服子服务器 " + platform
		} else {
			sgpDetail = "SGP 暂时不可用（近期请求失败，稍后自动重试）"
		}
		if begIndex == 0 {
			a.recordDiagnostic(map[string]any{"event": "sgp_match_history_unavailable", "region": strings.ToUpper(region), "reason": sgpDetail})
		}
	}
	if filterResolution.Filter != "all" && !filterResolution.ServerFiltered && !filterResolution.Fallback {
		filterResolution.Fallback = true
		filterResolution.FallbackReason = "SGP 服务端筛选不可用，已使用客户端筛选"
	}
	rawGames, capabilities, total := loadGameplayHistoryContext(ctx, client, playerRef, isCurrent, begIndex, count, true)
	if begIndex == 0 && len(rawGames) > 0 {
		recordOverviewHistoryHead(ctx, rawGames[0].GameID)
	}

	lcuAttempt := DataSourceAttempt{Source: dataSourceLCU, Outcome: dataSourceModeUnsupported, Message: "客户端未返回兼容的战绩列表"}
	lcuCanceled := false
	for index := range capabilities {
		if capabilities[index].Name != "match-history" {
			continue
		}
		switch capabilities[index].State {
		case capabilityAvailable:
			if isCurrent && begIndex == 0 {
				a.observeOverviewSource("lcu")
			}
			lcuAttempt.Outcome, lcuAttempt.Message = dataSourceSuccess, ""
		case capabilityFailed:
			lcuAttempt.Outcome, lcuAttempt.Message = dataSourceFailed, capabilities[index].Detail
			lcuAttempt.StatusCode = capabilities[index].FailureStatus
		case capabilityCanceled:
			lcuCanceled = true
		}
		break
	}
	if lcuCanceled {
		for index := range capabilities {
			if capabilities[index].Name == "match-history" || capabilities[index].Name == "match-details" {
				capabilities[index].Attempts = attempts
				capabilities[index].FallbackReason = fallbackReason
			}
		}
		return nil, capabilities, filterResolution.pagination(begIndex, 0, false)
	}
	attempts = append(attempts, lcuAttempt)
	matches := make([]gameplayMatch, 0, len(rawGames))
	for _, game := range rawGames {
		match := normalizeGameplayMatch(game, reference, names, queueLabels)
		a.recordMatchScores("lcu", match, ctx)
		if !isCustomGameplayMatch(match) {
			matches = append(matches, match)
		}
	}
	if begIndex == 0 && normalizeGameplayMatchFilter(matchFilter) == "all" && lcuAttempt.Outcome == dataSourceSuccess {
		ids := make([]string, 0, len(matches))
		for _, match := range matches {
			ids = append(ids, strconv.FormatInt(match.GameID, 10))
		}
		recordOverviewAllHistory(ctx, ids)
	}
	if isCurrent && isRiotRegion(clientRegion) && len(matches) > 0 {
		a.enrichCurrentRiotMatches(client, reference, playerRef, matches, names, queueLabels)
	}
	a.recordLCUPerkDiagnostics(rawGames, reference)
	filterSummary := summarizeLCUGameplayFilters(rawGames)
	if lcuAttempt.Outcome == dataSourceSuccess {
		a.recordDiagnostic(map[string]any{
			"event": "lcu_match_history_succeeded", "returned": len(rawGames), "visible": len(matches),
			"skipped_empty_participants": filterSummary.SkippedEmptyParticipants, "filtered_custom": filterSummary.FilteredCustom,
			"custom_reasons": filterSummary.CustomReasons, "empty_participant_payloads": filterSummary.EmptyParticipantPayloads,
		})
	} else {
		a.recordDiagnostic(map[string]any{"event": "lcu_match_history_failed", "reason": lcuAttempt.Message})
	}
	// 把 SGP 不可用的原因写进能力状态：设置页与错误排查都能看到，
	// 不至于只表现为“战绩里只有自己一个人”。
	if sgpDetail != "" {
		updated := false
		for index := range capabilities {
			if capabilities[index].Name != "match-details" {
				continue
			}
			capabilities[index].State = capabilityFailed
			capabilities[index].Path = "sgp: /match-history-query"
			capabilities[index].Detail = sgpDetail
			updated = true
			break
		}
		if !updated {
			capabilities = append(capabilities, EndpointCapability{Name: "match-details", Path: "sgp: /match-history-query", State: capabilityFailed, Detail: sgpDetail})
		}
	}
	for index := range capabilities {
		if capabilities[index].Name == "match-history" || capabilities[index].Name == "match-details" {
			capabilities[index].Attempts = attempts
			capabilities[index].FallbackReason = fallbackReason
			if retry := a.sgp.historyRetryAfter(serverID); historyOfficialOutage(attempts, retry) {
				capabilities[index].HistoryStatus = "official"
				capabilities[index].RetryAfter = retry
			}
			if capabilities[index].State == capabilityFailed && (sgpDetail == historyServerUnavailableMessage || strings.Contains(capabilities[index].Detail, "HTTP 5")) {
				capabilities[index].Detail = historyServerUnavailableMessage
			}
		}
	}
	a.recordDiagnostic(map[string]any{
		"event": "match_history_data_source_decision", "client_region": clientRegion, "reason": decision.Reason,
		"selected": dataSourceLCU, "fallback_reason": fallbackReason, "attempts": attempts,
	})
	pagination := filterResolution.pagination(begIndex, len(rawGames), len(rawGames) == count)
	pagination.Total = total
	return matches, capabilities, pagination
}

func normalizeGameplayReference(reference gameplayReference) gameplayReference {
	reference.PlayerRef = strings.TrimSpace(reference.PlayerRef)
	reference.AlternatePlayerRef = strings.TrimSpace(reference.AlternatePlayerRef)
	if !validPlayerReference(reference.PlayerRef) {
		reference.PlayerRef = ""
	}
	if !validPlayerReference(reference.AlternatePlayerRef) || reference.AlternatePlayerRef == reference.PlayerRef {
		reference.AlternatePlayerRef = ""
	}
	if reference.PlayerRef == "" && reference.AlternatePlayerRef != "" {
		reference.PlayerRef, reference.AlternatePlayerRef = reference.AlternatePlayerRef, ""
	}
	reference.Region = strings.ToLower(strings.TrimSpace(reference.Region))
	reference.Privacy = strings.ToUpper(strings.TrimSpace(reference.Privacy))
	if reference.Privacy != "PUBLIC" && reference.Privacy != "PRIVATE" {
		reference.Privacy = ""
	}
	if isRiotRegion(reference.Region) {
		reference.ServerID = ""
	} else if serverID, ok := normalizeTencentServerID(reference.ServerID); ok {
		reference.ServerID = serverID
	} else {
		reference.ServerID = ""
	}
	return reference
}

func deobfuscateHiddenPlayerReference(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return ""
	}
	compact := strings.ReplaceAll(value, "-", "")
	decoded, err := hex.DecodeString(compact)
	if err != nil || len(decoded) != len(hiddenPlayerUUIDMask) {
		return ""
	}
	for index := range decoded {
		decoded[index] ^= hiddenPlayerUUIDMask[index]
	}
	encoded := hex.EncodeToString(decoded)
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}

func visibleChampSelectPlayerReference(player lcuChampSelectPlayer) string {
	if strings.EqualFold(strings.TrimSpace(player.NameVisibilityType), "HIDDEN") {
		if decoded := deobfuscateHiddenPlayerReference(player.ObfuscatedPUUID); decoded != "" {
			return decoded
		}
	}
	return strings.TrimSpace(player.PUUID)
}

func visibleLivePlayerReference(player lcuLivePlayer) string {
	if strings.EqualFold(strings.TrimSpace(player.NameVisibilityType), "HIDDEN") {
		if decoded := deobfuscateHiddenPlayerReference(player.ObfuscatedPUUID); decoded != "" {
			return decoded
		}
	}
	if value := strings.TrimSpace(player.PUUID); value != "" {
		return value
	}
	return ""
}

func safeDiagnosticReason(err error) string {
	if err == nil {
		return "未知错误"
	}
	message := strings.TrimSpace(err.Error())
	message = diagnosticURLPattern.ReplaceAllStringFunc(message, func(raw string) string {
		parsed, parseErr := url.Parse(raw)
		if parseErr != nil || parsed.Host == "" {
			return "[上游地址已隐藏]"
		}
		return parsed.Scheme + "://" + parsed.Host + "/…"
	})
	message = diagnosticIdentifierPattern.ReplaceAllString(message, "[玩家标识已隐藏]")
	if len([]rune(message)) > 360 {
		message = string([]rune(message)[:360]) + "…"
	}
	if message == "" {
		return "未知错误"
	}
	return message
}

func mergeGameplayReferences(preferred, fallback gameplayReference) gameplayReference {
	if preferred.TagSource == "" {
		preferred.TagSource = fallback.TagSource
	}
	if !preferred.TagVisibilityKnown {
		preferred.TagBlocked = preferred.TagBlocked || fallback.TagBlocked
		preferred.TagVisibilityKnown = fallback.TagVisibilityKnown
	}
	preferred.ClientIdentity = preferred.ClientIdentity || fallback.ClientIdentity
	preferred = normalizeGameplayReference(preferred)
	fallback = normalizeGameplayReference(fallback)
	if preferred.PlayerRef == "" {
		preferred.PlayerRef = fallback.PlayerRef
	}
	if preferred.RiotCredentialScope == "" && preferred.PlayerRef == fallback.PlayerRef {
		preferred.RiotCredentialScope = fallback.RiotCredentialScope
	}
	for _, candidate := range []string{fallback.PlayerRef, fallback.AlternatePlayerRef} {
		if preferred.AlternatePlayerRef == "" && candidate != "" && candidate != preferred.PlayerRef {
			preferred.AlternatePlayerRef = candidate
		}
	}
	if preferred.SummonerID == 0 {
		preferred.SummonerID = fallback.SummonerID
	}
	if preferred.AlternateSummonerID == 0 && fallback.AlternateSummonerID != preferred.SummonerID {
		preferred.AlternateSummonerID = fallback.AlternateSummonerID
	}
	if preferred.DisplayName == "" {
		preferred.DisplayName = fallback.DisplayName
	}
	if preferred.GameName == "" {
		preferred.GameName = fallback.GameName
	}
	if preferred.TagLine == "" {
		preferred.TagLine = fallback.TagLine
	}
	if preferred.ProfileIconID == 0 {
		preferred.ProfileIconID = fallback.ProfileIconID
	}
	if preferred.SummonerLevel == 0 {
		preferred.SummonerLevel = fallback.SummonerLevel
	}
	if preferred.Region == "" {
		preferred.Region = fallback.Region
	}
	if preferred.ServerID == "" {
		preferred.ServerID = fallback.ServerID
	}
	if preferred.Privacy == "" {
		preferred.Privacy = fallback.Privacy
	}
	return normalizeGameplayReference(preferred)
}

func gameplayReferenceContains(reference gameplayReference, playerRef string) bool {
	playerRef = strings.TrimSpace(playerRef)
	reference = normalizeGameplayReference(reference)
	return playerRef != "" && (reference.PlayerRef == playerRef || reference.AlternatePlayerRef == playerRef)
}

func gameplayReferencesMatch(left, right gameplayReference) bool {
	left = normalizeGameplayReference(left)
	right = normalizeGameplayReference(right)
	if left.Region != "" && right.Region != "" && left.Region != right.Region {
		return false
	}
	if left.ServerID != "" && right.ServerID != "" && left.ServerID != right.ServerID {
		return false
	}
	if gameplayReferenceContains(left, right.PlayerRef) || gameplayReferenceContains(left, right.AlternatePlayerRef) {
		return true
	}
	for _, leftID := range []int64{left.SummonerID, left.AlternateSummonerID} {
		for _, rightID := range []int64{right.SummonerID, right.AlternateSummonerID} {
			if leftID > 0 && leftID == rightID {
				return true
			}
		}
	}
	return false
}

func gameplayReferenceFromSummoner(summoner Summoner) gameplayReference {
	return normalizeGameplayReference(gameplayReference{
		ClientIdentity: true, PlayerRef: summoner.PUUID, SummonerID: summoner.SummonerID,
		DisplayName: summoner.DisplayName, GameName: summoner.GameName, TagLine: summoner.TagLine,
		ProfileIconID: summoner.ProfileIconID, SummonerLevel: summoner.SummonerLevel,
		Privacy: summoner.Privacy,
	})
}

func gameplaySummonerChanged(previous, next Summoner) bool {
	previousPUUID := strings.TrimSpace(previous.PUUID)
	nextPUUID := strings.TrimSpace(next.PUUID)
	if previousPUUID != nextPUUID && (previousPUUID != "" || nextPUUID != "") {
		return true
	}
	return previous.SummonerID != next.SummonerID && (previous.SummonerID != 0 || next.SummonerID != 0)
}

func summonerFromGameplayReference(reference gameplayReference) Summoner {
	reference = normalizeGameplayReference(reference)
	return Summoner{SummonerID: reference.SummonerID, PUUID: reference.PlayerRef, DisplayName: reference.DisplayName, GameName: reference.GameName, TagLine: reference.TagLine, ProfileIconID: reference.ProfileIconID, SummonerLevel: reference.SummonerLevel, Privacy: reference.Privacy}
}

func mergeSummonerIdentity(preferred, fallback Summoner) Summoner {
	if preferred.SummonerID == 0 {
		preferred.SummonerID = fallback.SummonerID
	}
	if preferred.AccountID == 0 {
		preferred.AccountID = fallback.AccountID
	}
	if preferred.PUUID == "" {
		preferred.PUUID = fallback.PUUID
	}
	if preferred.DisplayName == "" {
		preferred.DisplayName = fallback.DisplayName
	}
	if preferred.GameName == "" {
		preferred.GameName = fallback.GameName
	}
	if preferred.TagLine == "" {
		preferred.TagLine = fallback.TagLine
	}
	if preferred.ProfileIconID == 0 {
		preferred.ProfileIconID = fallback.ProfileIconID
	}
	if preferred.SummonerLevel == 0 {
		preferred.SummonerLevel = fallback.SummonerLevel
	}
	return preferred
}

func loadGameplaySummonerUncachedContext(ctx context.Context, client *LCUClient, reference gameplayReference) (Summoner, EndpointCapability) {
	reference = normalizeGameplayReference(reference)
	capability := EndpointCapability{Name: "summoner", Path: "/lol-summoner/v2/summoners/puuid/{player} 或 /lol-summoner/v1/summoners/{id}"}
	var lastErr error
	for _, playerRef := range []string{reference.PlayerRef, reference.AlternatePlayerRef} {
		if !validPlayerReference(playerRef) {
			continue
		}
		var summoner Summoner
		if err := client.GetJSONContext(ctx, "/lol-summoner/v2/summoners/puuid/"+url.PathEscape(playerRef), &summoner); err == nil {
			if summoner.PUUID == "" {
				summoner.PUUID = playerRef
			}
			capability.State = capabilityAvailable
			capability.Count = 1
			return summoner, capability
		} else {
			lastErr = err
		}
	}
	seenIDs := map[int64]bool{}
	for _, summonerID := range []int64{reference.SummonerID, reference.AlternateSummonerID} {
		if summonerID <= 0 || seenIDs[summonerID] {
			continue
		}
		seenIDs[summonerID] = true
		var summoner Summoner
		if err := client.GetJSONContext(ctx, fmt.Sprintf("/lol-summoner/v1/summoners/%d", summonerID), &summoner); err == nil {
			capability.State = capabilityAvailable
			capability.Count = 1
			return summoner, capability
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		capability.State = capabilityUnsupported
		capability.Detail = "当前客户端未提供可查询的玩家身份"
		return Summoner{}, capability
	}
	return Summoner{}, gameplayCapabilityError(capability.Name, capability.Path, lastErr)
}

// Renderer-facing player references are session-scoped aliases. Stable PUUIDs
// and identity hints remain inside the authenticated backend while hidden or
// streamer-mode players use the same ranked and match-history loaders.
type gameplayReferenceCacheItem struct {
	publicRef string
}

func (a *app) registerGameplayReferenceDetails(reference gameplayReference, sources ...string) string {
	if len(sources) > 0 {
		reference.TagSource = sources[0]
	}
	reference = normalizeGameplayReference(reference)
	playerRef := reference.PlayerRef
	if playerRef == "" {
		return ""
	}
	// 同一 Riot 账号可以在多个国服子服务器拥有召唤师资料；服务器身份
	// 必须进入别名作用域，避免同一 PUUID 的两个页签互相覆盖详情。
	digest := sha256.Sum256([]byte(a.token + "\x00" + reference.Region + "\x00" + reference.ServerID + "\x00" + playerRef))
	publicRef := fmt.Sprintf("player_%x", digest[:16])
	a.gameplayRefsMu.Lock()
	a.ensureGameplayReferenceCacheLocked()
	if a.gameplayRefs == nil {
		a.gameplayRefs = make(map[string]string)
	}
	if a.gameplayRefDetails == nil {
		a.gameplayRefDetails = make(map[string]gameplayReference)
	}
	a.gameplayRefs[publicRef] = playerRef
	a.gameplayRefDetails[publicRef] = mergeGameplayReferences(reference, a.gameplayRefDetails[publicRef])
	if element := a.gameplayRefEntries[publicRef]; element != nil {
		a.gameplayRefOrder.MoveToFront(element)
	} else {
		a.gameplayRefEntries[publicRef] = a.gameplayRefOrder.PushFront(gameplayReferenceCacheItem{publicRef: publicRef})
	}
	for len(a.gameplayRefs) > gameplayReferenceCacheMax {
		a.removeGameplayReferenceElementLocked(a.gameplayRefOrder.Back())
	}
	a.gameplayRefsMu.Unlock()
	return publicRef
}

func (a *app) resolveGameplayReferenceDetails(publicRef string) (gameplayReference, bool) {
	publicRef = strings.TrimSpace(publicRef)
	a.gameplayRefsMu.Lock()
	playerRef, ok := a.gameplayRefs[publicRef]
	reference := a.gameplayRefDetails[publicRef]
	if element := a.gameplayRefEntries[publicRef]; element != nil {
		a.gameplayRefOrder.MoveToFront(element)
	}
	a.gameplayRefsMu.Unlock()
	if !ok || !validPlayerReference(playerRef) {
		return gameplayReference{}, false
	}
	if reference.PlayerRef == "" {
		reference.PlayerRef = playerRef
	}
	return normalizeGameplayReference(reference), true
}

func (a *app) ensureGameplayReferenceCacheLocked() {
	if a.gameplayRefs == nil {
		a.gameplayRefs = make(map[string]string)
	}
	if a.gameplayRefDetails == nil {
		a.gameplayRefDetails = make(map[string]gameplayReference)
	}
	if a.gameplayRefOrder == nil {
		a.gameplayRefOrder = list.New()
	}
	if a.gameplayRefEntries == nil {
		a.gameplayRefEntries = make(map[string]*list.Element)
	}
}

func (a *app) removeGameplayReferenceElementLocked(element *list.Element) {
	if element == nil {
		return
	}
	item := element.Value.(gameplayReferenceCacheItem)
	delete(a.gameplayRefs, item.publicRef)
	delete(a.gameplayRefDetails, item.publicRef)
	delete(a.gameplayRefEntries, item.publicRef)
	a.gameplayRefOrder.Remove(element)
}

func (a *app) clearGameplayReferences() {
	a.clearClientRiotIdentities()
	a.stopMayhemSampler("connection-ended")
	a.arenaTruth.mu.Lock()
	a.arenaTruth.records = nil
	a.arenaTruth.mu.Unlock()
	a.clearArenaAllies(true)
	a.clearLiveClientProbe()
	a.gameplayRefsMu.Lock()
	a.gameplayRefs = make(map[string]string)
	a.gameplayRefDetails = make(map[string]gameplayReference)
	a.gameplayRefOrder = list.New()
	a.gameplayRefEntries = make(map[string]*list.Element)
	a.gameplayRefsMu.Unlock()
}

func (a *app) publicizeOverviewReferences(response *gameplayOverview) {
	a.annotateOverviewLP(response, "public")
	response.SeasonStart = seasonStartS26
	playerReference := mergeGameplayReferences(response.Player.reference, gameplayReference{PlayerRef: response.Player.PlayerRef, DisplayName: response.Player.DisplayName, GameName: response.Player.GameName, TagLine: response.Player.TagLine, ProfileIconID: response.Player.ProfileIconID, SummonerLevel: response.Player.SummonerLevel, Region: response.Player.Region, ServerID: response.Player.ServerID})
	index := a.proIdentitySnapshot()
	response.Player.ProPlayer = a.matchProIdentity(index, "overview", playerReference)
	response.Player.PlayerRef = a.registerGameplayReferenceDetails(playerReference, "overview")
	_, response.Player.Taggable = a.visibleTagReference(response.Player.PlayerRef)
	for matchIndex := range response.Matches {
		a.publicizeMatchReferencesWithProIndex(&response.Matches[matchIndex], index)
	}
	for index := range response.RecentPlayers {
		player := &response.RecentPlayers[index]
		player.PlayerRef = a.registerGameplayReferenceDetails(mergeGameplayReferences(player.reference, gameplayReference{PlayerRef: player.PlayerRef, DisplayName: player.DisplayName, ProfileIconID: player.ProfileIconID}), "recent")
		_, player.Taggable = a.visibleTagReference(player.PlayerRef)
	}
}

func (a *app) publicizeMatchReferences(match *gameplayMatch) {
	a.publicizeMatchReferencesWithProIndex(match, a.proIdentitySnapshot())
}

func (a *app) publicizeMatchReferencesWithProIndex(match *gameplayMatch, index proIdentityIndex) {
	if match == nil {
		return
	}
	a.attachStoredMatchTags(match)
	for playerIndex := range match.Participants {
		participant := &match.Participants[playerIndex]
		reference := mergeGameplayReferences(participant.reference, gameplayReference{
			PlayerRef: participant.PlayerRef, DisplayName: participant.DisplayName, GameName: participant.GameName,
			TagLine: participant.TagLine, ProfileIconID: participant.ProfileIconID,
		})
		a.mu.RLock()
		currentPUUID := a.summoner.PUUID
		a.mu.RUnlock()
		participant.IsCurrent = gameplayLivePlayerIsCurrent(reference, currentPUUID, nil, nil)
		participant.ProPlayer = a.matchProIdentity(index, "match", reference, match.GameID)
		participant.PlayerRef = a.registerGameplayReferenceDetails(reference, "history")
		_, participant.Taggable = a.visibleTagReference(participant.PlayerRef)
	}
	// 后置写入标签、职业选手标识与可见性字段后刷新 revision，避免同 revision 快速路径与流式去重漏更新。
	updateMatchRevision(match)
}

func gameplayDisplayName(summoner Summoner) string {
	if value := strings.TrimSpace(summoner.GameName); value != "" {
		return value
	}
	if value := strings.TrimSpace(summoner.DisplayName); value != "" {
		return value
	}
	return "隐藏玩家"
}

// loadRanksWithFallback makes cross-source replacement an explicit compatibility
// decision. Local LCU ranked-stats is preferred because it is fast and normally
// returns verified wins/losses; SGP is attempted only when LCU is unavailable,
// incompatible with a remote server, or returns an unverified win/loss pair.
func (a *app) loadRanksWithFallbackRaw(ctx context.Context, client *LCUClient, playerRef string, isCurrent bool, serverID, privacy string, tierOnly ...bool) ([]gameplayRank, *gameplayRankMilestones, EndpointCapability) {
	clientRegion, _ := clientRegionInfo(client)
	// R127 P1-b.1：tierOnly 表示调用方只要段位/小段/胜点（平均段位），不需要
	// 胜负场。变参形式保证既有调用点与护栏测试都不用改。
	tierScope := len(tierOnly) > 0 && tierOnly[0]
	if !isCurrent && clientRiotPlatform(client) != "" && a.riot != nil {
		region := clientRiotPlatform(client)
		public := playerRef
		ref, knownPublic := a.riotReferenceForPlayer(playerRef)
		var resolveErr error
		if !knownPublic {
			public, resolveErr = a.resolveClientRiotPUUID(ctx, client, region, playerRef, ref)
		}
		var ranks []gameplayRank
		capability := EndpointCapability{Name: "ranked", State: capabilityFailed}
		if resolveErr == nil {
			ranks, capability = a.riot.forPlatform(region).loadRiotRanks(ctx, public)
		} else {
			capability.Detail = riotHistoryFailureMessage(resolveErr)
		}
		if capability.State == capabilityAvailable {
			return ranks, nil, capability
		}
		local, milestones, localCapability, _ := a.loadGameplayRanksContext(ctx, client, playerRef, false)
		localCapability.Attempts = []DataSourceAttempt{{Source: dataSourceRiot, Outcome: dataSourceFailed, Message: capability.Detail}, {Source: dataSourceLCU, Outcome: map[bool]string{true: dataSourceSuccess, false: dataSourceFailed}[localCapability.State == capabilityAvailable]}}
		return local, milestones, localCapability
	}
	if serverID == "" && client != nil {
		serverID = clientTencentServerID(client)
	}
	decision := resolveRankDataSources(rankDataSourceInput{
		PlayerReferenceValid: validPlayerReference(playerRef),
		LCUConnected:         client != nil,
		RemoteServer:         isRemoteTencentServer(client, serverID),
		SGPAvailable:         a.sgp != nil && serverID != "" && clientRegion == "TENCENT",
	})
	sources := decision.Sources
	if tierScope {
		// R127 P1-b.1：只要段位时 SGP 优先（实测 60–130ms），本机客户端做后备
		// （中位 550ms、最长 2.4 秒）。
		sources = rankSourcesTierOnly(sources)
	}
	attempts := make([]DataSourceAttempt, 0, len(sources))
	fallbackReason := ""
	if len(sources) > 0 && sources[0] == dataSourceSGP {
		fallbackReason = decision.Reason
		if tierScope && len(decision.Sources) > 0 && decision.Sources[0] != dataSourceSGP {
			fallbackReason = "tier-only-prefers-sgp"
		}
	}
	var lcuRanks []gameplayRank
	var lcuMilestones *gameplayRankMilestones
	var lcuCapability EndpointCapability
	for _, source := range sources {
		switch source {
		case dataSourceLCU:
			ranks, milestones, capability, err := a.loadGameplayRanksContext(ctx, client, playerRef, isCurrent)
			if err != nil {
				if isCancellation(err) {
					canceled := gameplayCapabilityError("ranked-stats", capability.Path, err)
					canceled.Attempts = attempts
					canceled.FallbackReason = fallbackReason
					return nil, nil, canceled
				}
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceFailed, Message: safeDiagnosticReason(err)})
				fallbackReason = "lcu-failed"
				continue
			}
			lcuMilestones = a.rememberRankMilestones(client, playerRef, serverID, milestones)
			if len(ranks) == 0 {
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceModeUnsupported, Message: "客户端未返回单双排或灵活组排"})
				fallbackReason = "lcu-mode-unsupported"
				continue
			}
			lcuRanks, lcuMilestones, lcuCapability = ranks, milestones, capability
			if !ranksHaveUnverifiedWinRate(ranks) {
				if clientRegion == "TENCENT" && !tierScope && a.sgp != nil {
					_, _, _, _ = a.loadSGPRanks(ctx, client, serverID, playerRef, isCurrent, privacy)
				}
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceSuccess})
				capability.Attempts = attempts
				a.recordRankDataSourceDecision(decision, capability, attempts)
				return ranks, milestones, capability
			}
			if tierScope {
				// R127 P1-b.1：平均段位只要段位/小段/胜点，胜负场没验证完也直接采用
				// 本机结果，不再为了它多等一次 SGP——日志里成对的
				// fallback_reason: lcu-unverified-win-loss 就是这么来的。
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceSuccess, Message: "只要段位：跳过胜负场补查"})
				capability.Attempts = attempts
				a.recordRankDataSourceDecision(decision, capability, attempts)
				return ranks, milestones, capability
			}
			attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceSuccess, Message: "胜负场未完整验证"})
			fallbackReason = "lcu-unverified-win-loss"
		case dataSourceSGP:
			completionAttempt := lcuRanks != nil && fallbackReason == "lcu-unverified-win-loss"
			if completionAttempt && !a.sgpCompletionGateAllows() {
				fallbackReason = "sgp-completion-gate-closed"
				continue
			}
			ranks, milestones, capability, err := a.loadSGPRanks(ctx, client, serverID, playerRef, isCurrent, privacy)
			if err != nil {
				if isCancellation(err) {
					canceled := gameplayCapabilityError("ranked-stats", capability.Path, err)
					canceled.Attempts = attempts
					canceled.FallbackReason = fallbackReason
					return nil, nil, canceled
				}
				if completionAttempt {
					a.recordSGPCompletion(false)
				}
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceFailed, Message: safeDiagnosticReason(err)})
				if fallbackReason == "" {
					fallbackReason = "sgp-failed"
				}
				continue
			}
			if len(ranks) == 0 {
				if completionAttempt {
					a.recordSGPCompletion(false)
				}
				attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceModeUnsupported, Message: "SGP 未返回单双排或灵活组排"})
				continue
			}
			if completionAttempt {
				a.recordSGPCompletion(!ranksHaveUnverifiedWinRate(ranks))
			}
			attempts = append(attempts, DataSourceAttempt{Source: source, Outcome: dataSourceSuccess})
			if lcuRanks != nil && ranksHaveUnverifiedWinRate(ranks) {
				continue
			}
			capability.Attempts = attempts
			capability.FallbackReason = fallbackReason
			if lcuMilestones != nil {
				milestones = lcuMilestones
			}
			a.recordRankDataSourceDecision(decision, capability, attempts)
			return ranks, milestones, capability
		}
	}
	if lcuRanks != nil {
		lcuCapability.Attempts = attempts
		lcuCapability.FallbackReason = fallbackReason
		a.recordRankDataSourceDecision(decision, lcuCapability, attempts)
		return lcuRanks, lcuMilestones, lcuCapability
	}
	capability := EndpointCapability{Name: "ranked-stats", State: capabilityUnsupported, Detail: "当前没有兼容的排位数据源", Attempts: attempts, FallbackReason: fallbackReason}
	if len(attempts) > 0 {
		capability.State = capabilityFailed
		capability.Detail = "排位数据源均读取失败"
	}
	a.recordRankDataSourceDecision(decision, capability, attempts)
	return nil, nil, capability
}

func (a *app) recordRankDataSourceDecision(decision dataSourceDecision, capability EndpointCapability, attempts []DataSourceAttempt) {
	a.recordDiagnostic(map[string]any{
		"event": "ranked_data_source_decision", "reason": decision.Reason,
		"selected": capabilitySource(capability), "fallback_reason": capability.FallbackReason,
		"attempts": attempts,
	})
}

func (a *app) sgpCompletionGateAllows() bool {
	if a == nil {
		return false
	}
	a.rankedCompletionGateMu.Lock()
	defer a.rankedCompletionGateMu.Unlock()
	return !a.rankedCompletionClosed
}

func (a *app) recordSGPCompletion(success bool) {
	if a == nil {
		return
	}
	a.rankedCompletionGateMu.Lock()
	a.rankedCompletionRecent = append(a.rankedCompletionRecent, success)
	if len(a.rankedCompletionRecent) > sgpCompletionRecentLimit {
		a.rankedCompletionRecent = append([]bool(nil), a.rankedCompletionRecent[len(a.rankedCompletionRecent)-sgpCompletionRecentLimit:]...)
	}
	recentSuccess := 0
	consecutiveFailures := 0
	for index, completed := range a.rankedCompletionRecent {
		if completed {
			recentSuccess++
		}
		if index == len(a.rankedCompletionRecent)-1 {
			for cursor := index; cursor >= 0 && !a.rankedCompletionRecent[cursor]; cursor-- {
				consecutiveFailures++
			}
		}
	}
	wasClosed := a.rankedCompletionClosed
	if consecutiveFailures >= sgpCompletionFailureLimit {
		a.rankedCompletionClosed = true
	}
	closed := a.rankedCompletionClosed
	recentAttempts := len(a.rankedCompletionRecent)
	a.rankedCompletionGateMu.Unlock()

	if recentAttempts == 1 || success || (!wasClosed && closed) {
		state := "open"
		if closed {
			state = "closed"
		}
		a.recordDiagnostic(map[string]any{
			"event": "sgp_completion_gate", "state": state,
			"recent_success": recentSuccess, "recent_attempts": recentAttempts,
		})
	}
}

func ranksHaveUnverifiedWinRate(ranks []gameplayRank) bool {
	for _, rank := range ranks {
		if rank.WinRate < 0 {
			return true
		}
	}
	return false
}

const rankedWinRateDiagnosticHashDomain = "ranked-winrate-player-v1"

// rankedWinRateDiagnosticPlayerHash lets diagnostics distinguish the canonical
// player references fanned out by match-tiers without emitting a raw PUUID.
// The match-tiers path deduplicates canonical refs and playerRankScore keys its
// cache/single-flight by source, server, and ref; this salted hash makes that
// existing fan-out observable when reviewing high-frequency events.
func (a *app) rankedWinRateDiagnosticPlayerHash(playerRef string) string {
	playerRef = strings.TrimSpace(playerRef)
	if playerRef == "" {
		return ""
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(rankedWinRateDiagnosticHashDomain))
	_, _ = hash.Write([]byte{0})
	if a != nil && a.storage != nil && len(a.storage.salt) > 0 {
		_, _ = hash.Write(a.storage.salt)
	} else {
		// Tests and transient startup states can lack a local store. Keep a
		// domain-separated deterministic fallback rather than hashing bare refs.
		_, _ = hash.Write([]byte("no-install-salt"))
	}
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(playerRef))
	digest := hash.Sum(nil)
	return hex.EncodeToString(digest[:8])
}

func (a *app) loadSGPRanks(ctx context.Context, client *LCUClient, serverID, playerRef string, isCurrent bool, privacy string) ([]gameplayRank, *gameplayRankMilestones, EndpointCapability, error) {
	capability := EndpointCapability{Name: "ranked-stats", Path: "sgp: /leagues-ledge/v2/rankedStats"}
	stats, err := a.sgp.rankedStatsOn(ctx, client, serverID, playerRef, isCurrent, privacy)
	if err != nil {
		if !isCancellation(err) {
			a.recordDiagnostic(map[string]any{"event": "sgp_ranked_stats_failed", "fallback": "none", "reason": safeDiagnosticReason(err)})
		}
		return nil, nil, capability, err
	}
	a.rememberRankSplits(serverID+"|"+playerRef, stats.Seasons)
	milestones := gameplayRankMilestonesFromSGP(stats)
	ranks := make([]gameplayRank, 0, 2)
	incompleteRecord := false
	for _, entry := range stats.Queues {
		if entry.QueueType != "RANKED_SOLO_5x5" && entry.QueueType != "RANKED_FLEX_SR" {
			continue
		}
		winRate, complete := verifiedRankWinRate(entry.Wins, entry.Losses)
		a.recordDiagnostic(map[string]any{
			"event": "ranked_winrate_resolved", "source": dataSourceSGP, "queue": entry.QueueType,
			"complete": complete, "suppressed": !complete, "wins": entry.Wins, "losses": entry.Losses,
			"tier_empty": strings.TrimSpace(entry.Tier) == "", "player_ref_hash": a.rankedWinRateDiagnosticPlayerHash(playerRef),
		})
		incompleteRecord = incompleteRecord || !complete
		label := "单排/双排"
		if entry.QueueType == "RANKED_FLEX_SR" {
			label = "灵活组排"
		}
		ranks = append(ranks, gameplayRank{
			QueueType: entry.QueueType, QueueLabel: label, Tier: entry.Tier, Division: entry.Rank,
			LeaguePoints: entry.LeaguePoints, Wins: entry.Wins, Losses: entry.Losses, WinRate: winRate,
			Provisional: entry.ProvisionalGamesRemaining > 0, countryRank: true,
		})
	}
	sortGameplayRanks(ranks)
	capability.State = capabilityAvailable
	capability.Count = len(ranks)
	if incompleteRecord {
		capability.Detail = "SGP 未返回排位负场，胜率暂不展示"
		a.recordDiagnostic(map[string]any{"event": "sgp_ranked_stats_incomplete", "queue_count": len(ranks)})
	}
	return ranks, milestones, capability, nil
}

func gameplayRankMilestonesFromSGP(stats sgpRankedStats) *gameplayRankMilestones {
	tier := strings.TrimSpace(stats.HighestPreviousSeasonAchievedTier)
	division := strings.TrimSpace(stats.HighestPreviousSeasonAchievedRank)
	if tier == "" {
		tier = strings.TrimSpace(stats.HighestPreviousSeasonEndTier)
		division = strings.TrimSpace(stats.HighestPreviousSeasonEndRank)
	}
	milestones := gameplayRankMilestones{
		PeakTier:     strings.ToLower(tier),
		PeakDivision: division,
	}
	for _, queue := range stats.Queues {
		if queue.QueueType != "RANKED_SOLO_5x5" || strings.TrimSpace(queue.PreviousSeasonEndTier) == "" {
			continue
		}
		milestones.PreviousSeason = append(milestones.PreviousSeason, gameplayPreviousSeasonRank{
			QueueType:   queue.QueueType,
			Tier:        strings.ToLower(strings.TrimSpace(queue.PreviousSeasonEndTier)),
			Division:    strings.TrimSpace(queue.PreviousSeasonEndRank),
			HighestTier: strings.ToLower(strings.TrimSpace(queue.PreviousSeasonHighestTier)),
			HighestDiv:  strings.TrimSpace(queue.PreviousSeasonHighestRank),
		})
		break
	}
	if milestones.PeakTier == "" && len(milestones.PreviousSeason) == 0 {
		return nil
	}
	return &milestones
}

func gameplayRankMilestonesFromLCU(entries []lcuRankedEntry) *gameplayRankMilestones {
	milestones := gameplayRankMilestones{}
	for _, entry := range entries {
		if entry.QueueType != "RANKED_SOLO_5x5" && entry.QueueType != "RANKED_FLEX_SR" {
			continue
		}
		if milestones.PeakTier == "" && strings.TrimSpace(entry.HighestTier) != "" {
			milestones.PeakTier = strings.ToLower(strings.TrimSpace(entry.HighestTier))
			milestones.PeakDivision = strings.TrimSpace(entry.HighestDivision)
		}
		if strings.TrimSpace(entry.PreviousSeasonEndTier) == "" {
			continue
		}
		milestones.PreviousSeason = append(milestones.PreviousSeason, gameplayPreviousSeasonRank{
			QueueType:   entry.QueueType,
			Tier:        strings.ToLower(strings.TrimSpace(entry.PreviousSeasonEndTier)),
			Division:    strings.TrimSpace(entry.PreviousSeasonEndDivision),
			HighestTier: strings.ToLower(strings.TrimSpace(entry.PreviousSeasonHighestTier)),
			HighestDiv:  strings.TrimSpace(entry.PreviousSeasonHighestDivision),
		})
	}
	if milestones.PeakTier == "" && len(milestones.PreviousSeason) == 0 {
		return nil
	}
	return &milestones
}

func rankMilestonesForRegion(region string, milestones *gameplayRankMilestones) *gameplayRankMilestones {
	if strings.TrimSpace(region) != "" {
		return nil
	}
	return milestones
}

func (a *app) loadGameplayRanksContext(ctx context.Context, client *LCUClient, playerRef string, current bool) ([]gameplayRank, *gameplayRankMilestones, EndpointCapability, error) {
	path := "/lol-ranked/v1/ranked-stats/" + url.PathEscape(playerRef)
	publicPath := "/lol-ranked/v1/ranked-stats/{player}"
	if current {
		path = "/lol-ranked/v1/current-ranked-stats"
		publicPath = path
	}
	capability := EndpointCapability{Name: "ranked-stats", Path: publicPath}
	if client == nil {
		err := errors.New("LCU client unavailable")
		return nil, nil, gameplayCapabilityError(capability.Name, capability.Path, err), err
	}
	var raw json.RawMessage
	if err := client.RequestJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, nil, gameplayCapabilityError(capability.Name, capability.Path, err), err
	}
	var payload lcuRankedStats
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, gameplayCapabilityError(capability.Name, capability.Path, err), err
	}
	queueEntries := rankedQueueEntries(raw)
	a.rankedLCUShapeOnce.Do(func() {
		a.recordDiagnostic(diagnosticRankedSeasonsShape(raw, "lcu"))
		a.recordDiagnostic(map[string]any{
			"event": "lcu_ranked_stats_shape", "is_current": current, "body_bytes": len(raw),
			"queue_count": len(queueEntries), "top_level_keys": diagnosticKeySet(raw),
			"queue_keys": diagnosticKeyUnion(queueEntries), "sample_queue_values": diagnosticRankedQueueSamples(raw),
		})
	})
	entries := append([]lcuRankedEntry(nil), payload.Queues...)
	if len(entries) == 0 {
		for key, entry := range payload.QueueMap {
			if entry.QueueType == "" {
				entry.QueueType = key
			}
			entries = append(entries, entry)
		}
	}
	ranks := make([]gameplayRank, 0, len(entries))
	incompleteRecord := false
	for _, entry := range entries {
		if entry.QueueType != "RANKED_SOLO_5x5" && entry.QueueType != "RANKED_FLEX_SR" {
			continue
		}
		winRate, complete := verifiedRankWinRate(entry.Wins, entry.Losses)
		a.recordDiagnostic(map[string]any{
			"event": "ranked_winrate_resolved", "source": "lcu", "queue": entry.QueueType,
			"complete": complete, "suppressed": !complete, "wins": entry.Wins, "losses": entry.Losses,
			"tier_empty": strings.TrimSpace(entry.Tier) == "", "player_ref_hash": a.rankedWinRateDiagnosticPlayerHash(playerRef),
		})
		incompleteRecord = incompleteRecord || !complete
		label := "单排/双排"
		if entry.QueueType == "RANKED_FLEX_SR" {
			label = "灵活组排"
		}
		ranks = append(ranks, gameplayRank{QueueType: entry.QueueType, QueueLabel: label, Tier: entry.Tier, Division: entry.Division, LeaguePoints: entry.LeaguePoints, Wins: entry.Wins, Losses: entry.Losses, WinRate: winRate, countryRank: isTencentClient(client), Provisional: entry.IsProvisional})
	}
	sortGameplayRanks(ranks)
	capability.State = capabilityAvailable
	capability.Count = len(ranks)
	if incompleteRecord {
		capability.Detail = "客户端未返回排位负场，胜率暂不展示"
	}
	return ranks, gameplayRankMilestonesFromLCU(entries), capability, nil
}

func sortGameplayRanks(ranks []gameplayRank) {
	sort.SliceStable(ranks, func(i, j int) bool {
		return ranks[i].QueueType == "RANKED_SOLO_5x5" && ranks[j].QueueType != "RANKED_SOLO_5x5"
	})
}

func verifiedRankWinRate(wins, losses int) (int, bool) {
	// 新版国服 LCU 与部分 leagues-ledge 响应只返回 wins，把 losses
	// 固定成 0。此时不能把不完整记录展示成 100% 胜率。
	if wins > 0 && losses == 0 {
		return -1, false
	}
	total := wins + losses
	if total <= 0 {
		return 0, true
	}
	return int(math.Round(float64(wins) * 100 / float64(total))), true
}

func loadGameplayHistoryContext(ctx context.Context, client *LCUClient, playerRef string, current bool, begIndex, count int, details bool) ([]lcuGame, []EndpointCapability, int) {
	if details {
		count = clampMatchCount(count)
	} else {
		count = clampSummaryMatchCount(count)
	}
	begIndex = clampMatchStart(begIndex)
	endIndex := begIndex + count - 1
	path := fmt.Sprintf("/lol-match-history/v1/products/lol/%s/matches?begIndex=%d&endIndex=%d", url.PathEscape(playerRef), begIndex, endIndex)
	publicPath := "/lol-match-history/v1/products/lol/{player}/matches"
	if current {
		path = fmt.Sprintf("/lol-match-history/v1/products/lol/current-summoner/matches?begIndex=%d&endIndex=%d", begIndex, endIndex)
		publicPath = "/lol-match-history/v1/products/lol/current-summoner/matches"
	}
	var payload lcuMatchHistory
	if err := getLCUHistoryWithRetry(ctx, client, path, &payload); err != nil {
		return nil, []EndpointCapability{gameplayCapabilityError("match-history", publicPath, err)}, 0
	}
	games := append([]lcuGame(nil), payload.Games.Games...)
	if len(games) > count {
		games = games[:count]
	}
	store, scope := client.historyGameStore()
	for i := range games {
		store.putLCU(scope, games[i])
		if cached, ok := store.lcu(scope, games[i].GameID, true); ok {
			games[i] = cached
		}
	}
	total := payload.Games.GameCount
	if total <= begIndex+len(games) {
		total = 0
	}
	capabilities := []EndpointCapability{{Name: "match-history", Path: publicPath, State: capabilityAvailable, Count: len(games)}}
	if !details || len(games) == 0 {
		return games, capabilities, total
	}
	var wait sync.WaitGroup
	var countMu sync.Mutex
	loaded := 0
	incomplete := 0
	semaphore := make(chan struct{}, 4)
	for index := range games {
		complete := !lcuRosterIncomplete(games[index])
		if games[index].GameID <= 0 || complete {
			countMu.Lock()
			if complete {
				loaded++
			} else {
				incomplete++
			}
			countMu.Unlock()
			continue
		}
		wait.Add(1)
		go func(index int) {
			defer recoverPanic("gameplay.loadGameplayHistoryContext.1")

			defer wait.Done()
			select {
			case semaphore <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-semaphore }()
			detail, err := client.cachedHistoryDetail(ctx, games[index].GameID)
			if err != nil {
				return
			}
			games[index] = detail
			countMu.Lock()
			if lcuRosterIncomplete(detail) {
				incomplete++
			} else {
				loaded++
			}
			countMu.Unlock()
		}(index)
	}
	wait.Wait()
	detailCapability := EndpointCapability{Name: "match-details", Path: "/lol-match-history/v1/games/{gameId}", Count: loaded}
	if isCancellation(ctx.Err()) {
		detailCapability.State = capabilityCanceled
	} else if incomplete > 0 {
		detailCapability.State = capabilityFailed
		detailCapability.Detail = fmt.Sprintf("%d 场对局参与者不完整，当前只能展示客户端实际返回的数据", incomplete)
	} else if loaded == len(games) {
		detailCapability.State = capabilityAvailable
	} else if loaded > 0 {
		detailCapability.State = capabilityFailed
		detailCapability.Detail = "部分对局详情不可用，已保留可核验的摘要"
	} else {
		detailCapability.State = capabilityUnsupported
		detailCapability.Detail = "当前客户端未返回可展开的对局详情"
	}
	capabilities = append(capabilities, detailCapability)
	return games, capabilities, total
}

func lcuRosterIncomplete(game lcuGame) bool {
	if isCustomGameplayMatch(gameplayMatch{QueueID: game.QueueID, GameMode: game.GameMode, GameType: game.GameType}) {
		return false
	}
	participantCount := len(game.Participants)
	identityCount := len(game.ParticipantIdentities)
	if participantCount == 0 || identityCount < participantCount || len(game.Teams) == 0 {
		return true
	}
	if isArenaQueue(game.QueueID, game.GameMode) {
		return participantCount <= 1
	}
	return participantCount < 10
}

const remakeFallbackMaxDurationSeconds int64 = 5 * 60

// Riot 的 gameEndedInEarlySurrender 是重开的主信号；普通投降字段会明确排除重开。
// 部分旧版 LCU/SGP 摘要不带这些字段时，只对极短、无人获胜的匹配对局做保守兜底。
func isRemakeGame(explicit, surrendered bool, duration, queueID int64, gameMode, gameType string, hasWinner bool) bool {
	if explicit {
		return true
	}
	if surrendered || duration <= 0 || duration > remakeFallbackMaxDurationSeconds || hasWinner || queueID <= 0 {
		return false
	}
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	kind := strings.ToUpper(strings.TrimSpace(gameType))
	if isArenaQueue(queueID, mode) || strings.Contains(kind, "CUSTOM") {
		return false
	}
	// 人机对局可能合法地在五分钟内结束，不能仅凭短时长标记重开。
	if queueID >= 820 && queueID <= 890 {
		return false
	}
	return true
}

func normalizeGameplayMatch(game lcuGame, subject gameplayReference, names map[int64]string, queueLabels map[int64]string) gameplayMatch {
	identities := make(map[int64]lcuParticipantIdentity, len(game.ParticipantIdentities))
	for _, identity := range game.ParticipantIdentities {
		identities[identity.ParticipantID] = identity
	}
	createdAt := normalizeEpochMillis(game.GameCreation)
	if createdAt <= 0 {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(game.GameCreationDate)); err == nil {
			createdAt = parsed.UnixMilli()
		}
	}
	explicitRemake := game.GameEndedInEarlySurrender
	surrendered := game.GameEndedInSurrender
	hasWinner := false
	for _, raw := range game.Participants {
		explicitRemake = explicitRemake || raw.Stats.GameEndedInEarlySurrender
		surrendered = surrendered || raw.Stats.GameEndedInSurrender
		hasWinner = hasWinner || raw.Stats.Win
	}
	for _, team := range game.Teams {
		hasWinner = hasWinner || strings.EqualFold(strings.TrimSpace(team.Win), "win")
	}
	remake := isRemakeGame(explicitRemake, surrendered, game.GameDuration, game.QueueID, game.GameMode, game.GameType, hasWinner)
	label := queueLabel(game.QueueID, game.GameMode, queueLabels)
	match := gameplayMatch{GameID: game.GameID, CreatedAt: createdAt, Duration: game.GameDuration, QueueID: game.QueueID, QueueLabel: label, ModeGroup: queueModeGroupForLabel(game.QueueID, game.GameMode, game.MapID, label), GameMode: game.GameMode, GameType: game.GameType, MapID: game.MapID}
	if remake {
		match.Result = "remake"
	}
	for _, raw := range game.Participants {
		identity := identities[raw.ParticipantID]
		visiblePlayerRef := strings.TrimSpace(identity.Player.PUUID)
		identityHidden := strings.TrimSpace(identity.Player.GameName) == "" && strings.TrimSpace(identity.Player.SummonerName) == ""
		if identityHidden {
			if decoded := deobfuscateHiddenPlayerReference(identity.Player.ObfuscatedPUUID); decoded != "" {
				visiblePlayerRef = decoded
			}
		}
		reference := normalizeGameplayReference(gameplayReference{
			ClientIdentity: true, PlayerRef: visiblePlayerRef, AlternatePlayerRef: identity.Player.ObfuscatedPUUID,
			SummonerID: identity.Player.SummonerID, AlternateSummonerID: identity.Player.ObfuscatedSummonerID,
			GameName: identity.Player.GameName, TagLine: identity.Player.TagLine,
			DisplayName: identity.Player.SummonerName, ProfileIconID: identity.Player.ProfileIcon, ServerID: subject.ServerID, Region: subject.Region,
		})
		playerRef := reference.PlayerRef
		name := strings.TrimSpace(identity.Player.GameName)
		if name == "" {
			name = strings.TrimSpace(identity.Player.SummonerName)
		}
		hidden := name == ""
		if hidden {
			name = "隐藏玩家"
		}
		items := itemSlots(raw.Stats.Item0, raw.Stats.Item1, raw.Stats.Item2, raw.Stats.Item3, raw.Stats.Item4, raw.Stats.Item5, raw.Stats.Item6)
		perks := compactPositiveInt64(raw.Stats.Perk0, raw.Stats.Perk1, raw.Stats.Perk2, raw.Stats.Perk3, raw.Stats.Perk4, raw.Stats.Perk5, raw.Stats.StatPerk0, raw.Stats.StatPerk1, raw.Stats.StatPerk2)
		augments := compactPositiveInt64(raw.Stats.PlayerAugment1, raw.Stats.PlayerAugment2, raw.Stats.PlayerAugment3, raw.Stats.PlayerAugment4, raw.Stats.PlayerAugment5, raw.Stats.PlayerAugment6)
		cs := raw.Stats.TotalMinionsKilled + raw.Stats.NeutralMinionsKilled
		// LCU 战绩回退路径：/lol-match-history 的参与者只有 timeline.lane/role，
		// 没有 teamPosition / individualPosition，补位无法判定 → Autofill 保持
		// false。这是刻意降级：证据不足就不打标签，不用推断值代替。
		participant := gameplayParticipant{
			ParticipantID: raw.ParticipantID, TeamID: raw.TeamID, PlayerRef: playerRef, DisplayName: name,
			GameName: identity.Player.GameName, TagLine: identity.Player.TagLine, ProfileIconID: identity.Player.ProfileIcon,
			ChampionID: raw.ChampionID, ChampionName: championName(names, raw.ChampionID), ChampionLevel: raw.Stats.ChampLevel,
			Spell1ID: raw.Spell1ID, Spell2ID: raw.Spell2ID, PrimaryStyleID: raw.Stats.PerkPrimaryStyle, SubStyleID: raw.Stats.PerkSubStyle,
			PerkIDs: perks, PerkStats: lcuPerkStats(raw), AugmentIDs: augments, ItemIDs: items, Position: normalizePosition(raw.Timeline.Lane, raw.Timeline.Role),
			Kills: raw.Stats.Kills, Deaths: raw.Stats.Deaths, Assists: raw.Stats.Assists,
			KDA: ratio(raw.Stats.Kills+raw.Stats.Assists, raw.Stats.Deaths), CS: cs,
			LaneCS: raw.Stats.TotalMinionsKilled, JungleCS: raw.Stats.NeutralMinionsKilled, CSPerMinute: perMinute(cs, game.GameDuration),
			Gold: raw.Stats.GoldEarned, Damage: raw.Stats.TotalDamageDealtToChampions, DamageTaken: historyIntValue(raw.Stats.TotalDamageTaken),
			VisionScore: raw.Stats.VisionScore, WardsPlaced: raw.Stats.WardsPlaced, WardsKilled: raw.Stats.WardsKilled,
			ControlWardsBought: historyIntValue(raw.Stats.VisionWardsBoughtInGame),
			Win:                raw.Stats.Win, Hidden: hidden, MultiKill: raw.Stats.LargestMultiKill, scoreMissing: raw.scoreMissing,
			DamageSelfMitigated:            historyIntValue(raw.Stats.DamageSelfMitigated),
			TotalHealsOnTeammates:          historyIntValue(raw.Stats.TotalHealsOnTeammates),
			TotalDamageShieldedOnTeammates: historyIntValue(raw.Stats.TotalDamageShieldedOnTeammates),
			TimeCCingOthers:                historyIntValue(raw.Stats.TimeCCingOthers),
			DamageDealtToBuildings:         historyIntValue(raw.Stats.DamageDealtToBuildings),
			TurretTakedowns:                historyIntValue(raw.Stats.TurretTakedowns),
			DoubleKills:                    historyIntValue(raw.Stats.DoubleKills),
			TripleKills:                    historyIntValue(raw.Stats.TripleKills),
			QuadraKills:                    historyIntValue(raw.Stats.QuadraKills),
			PentaKills:                     historyIntValue(raw.Stats.PentaKills),
			TotalHeal:                      historyIntValue(raw.Stats.TotalHeal),
			DamageDealtToTurrets:           historyIntValue(raw.Stats.DamageDealtToTurrets),
			SoloKills:                      historyIntValue(raw.Stats.Challenges.SoloKills),
			KnockEnemyIntoTeamAndKill:      historyIntValue(raw.Stats.Challenges.KnockEnemyIntoTeamAndKill),
			KillsNearEnemyTurret:           historyIntValue(raw.Stats.Challenges.KillsNearEnemyTurret),
			KillsUnderOwnTurret:            historyIntValue(raw.Stats.Challenges.KillsUnderOwnTurret),
			MaxCsAdvantageOnLaneOpponent:   historyIntValue(raw.Stats.Challenges.MaxCsAdvantageOnLaneOpponent),
			DragonTakedowns:                historyIntValue(raw.Stats.Challenges.DragonTakedowns),
			BaronTakedowns:                 historyIntValue(raw.Stats.Challenges.BaronTakedowns),
			RiftHeraldTakedowns:            historyIntValue(raw.Stats.Challenges.RiftHeraldTakedowns),

			SubteamID: raw.Stats.PlayerSubteamID, Placement: raw.Stats.SubteamPlacement, reference: reference,
		}
		match.Participants = append(match.Participants, participant)
		if gameplayReferencesMatch(reference, subject) {
			match.SubjectParticipantID = raw.ParticipantID
			if remake {
				continue
			} else if raw.Stats.Win {
				match.Result = "win"
			} else {
				match.Result = "loss"
			}
		}
	}
	if !remake && match.SubjectParticipantID == 0 && len(match.Participants) == 1 {
		match.SubjectParticipantID = match.Participants[0].ParticipantID
		if match.Participants[0].Win {
			match.Result = "win"
		} else {
			match.Result = "loss"
		}
	}
	if match.Result == "" {
		match.Result = "unknown"
	}
	teamByID := make(map[int64]gameplayTeam)
	for _, raw := range game.Teams {
		teamByID[raw.TeamID] = gameplayTeam{TeamID: raw.TeamID, Win: strings.EqualFold(raw.Win, "win"), TowerKills: raw.TowerKills, DragonKills: raw.DragonKills, BaronKills: raw.BaronKills, InhibitorKills: raw.InhibitorKills}
	}
	for _, participant := range match.Participants {
		team := teamByID[participant.TeamID]
		team.TeamID = participant.TeamID
		team.Kills += participant.Kills
		team.Gold += participant.Gold
		team.Damage += participant.Damage
		if participant.DamageTaken != nil {
			team.DamageTaken += *participant.DamageTaken
		}
		team.VisionScore += participant.VisionScore
		team.CS += participant.CS
		teamByID[participant.TeamID] = team
	}
	for _, team := range teamByID {
		match.Teams = append(match.Teams, team)
	}
	sort.Slice(match.Teams, func(i, j int) bool { return match.Teams[i].TeamID < match.Teams[j].TeamID })
	applyArenaResults(&match)
	applyMatchScores(&match)
	return match
}

func normalizeMasteries(source map[int64]ChampionMastery, names map[int64]string, limit int) []gameplayMastery {
	items := make([]gameplayMastery, 0, len(source))
	for id, mastery := range source {
		items = append(items, gameplayMastery{ChampionID: id, ChampionName: championName(names, id), ChampionLevel: mastery.ChampionLevel, ChampionPoints: mastery.ChampionPoints})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ChampionPoints > items[j].ChampionPoints })
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

func aggregateMatches(matches []gameplayMatch, playerRef string, include func(gameplayMatch) bool) gameplayAggregate {
	var result gameplayAggregate
	var kills, deaths, assists, cs int
	var duration int64
	for _, match := range matches {
		if match.Result != "win" && match.Result != "loss" {
			continue
		}
		if include != nil && !include(match) {
			continue
		}
		participant, ok := matchSubject(match, playerRef)
		if !ok {
			continue
		}
		result.Games++
		if participant.Win {
			result.Wins++
		}
		kills += participant.Kills
		deaths += participant.Deaths
		assists += participant.Assists
		cs += participant.CS
		duration += match.Duration
	}
	result.Losses = result.Games - result.Wins
	if result.Games > 0 {
		result.WinRate = int(math.Round(float64(result.Wins) * 100 / float64(result.Games)))
		result.Kills = round1(float64(kills) / float64(result.Games))
		result.Deaths = round1(float64(deaths) / float64(result.Games))
		result.Assists = round1(float64(assists) / float64(result.Games))
		result.CS = round1(float64(cs) / float64(result.Games))
		result.KDA = round2(ratio(kills+assists, deaths))
		result.CSPerMinute = round1(perMinute(cs, duration))
	}
	return result
}

func recentRankedTeamKills(match gameplayMatch, subject gameplayParticipant) (int, bool) {
	for _, team := range match.Teams {
		if team.TeamID == subject.TeamID && team.Kills > 0 && team.Kills >= subject.Kills {
			return team.Kills, true
		}
	}
	teamPlayers, teamKills := 0, 0
	for _, participant := range match.Participants {
		if participant.TeamID != subject.TeamID {
			continue
		}
		teamPlayers++
		teamKills += participant.Kills
	}
	if teamPlayers < 5 || teamKills <= 0 || teamKills < subject.Kills {
		return 0, false
	}
	return teamKills, true
}

// rankedSample 把两个来源的排位单场归一成同一种形状：首屏那批完整战绩，
// 以及赛季扫描顺带留下的快照（seasonRankedMatch）。首屏样本只有 20 条，
// 玩家如果主玩大乱斗/斗魂，这 20 条里可能只有几场排位——实测日志里就出现过
// 「近 20 场排位 实际 8 场」。赛季缓存能把样本补到真正的最近 20 场排位，
// 而且是零额外网络开销（那些对局赛季统计本来就要下载解析一遍）。
type rankedSample struct {
	gameID    int64
	createdAt int64
	queueID   int64
	win       bool
	kills     int
	deaths    int
	assists   int
	teamKills int
	hasTeam   bool
	position  string
}

// recentRankedSummary 是「经典排位」口径的近期战绩汇总：只认 420/440。
// 总览页顶部那张卡片标题就是「近 N 场排位」，把海克斯大乱斗混进来会让标题
// 变成假话，所以这里刻意保持双队列口径。海斗页签走 recentRankedSummaryForQueues。
func recentRankedSummary(matches []gameplayMatch, playerRef string, cached []seasonRankedMatch) gameplayRecentRankedSummary {
	return recentRankedSummaryScoped(matches, playerRef, cached, seasonClassicRankedQueue)
}

// recentRankedSummaryScoped 是 recentRankedSummary 的实现体，队列判据由
// accept 传入。抽出来的唯一目的：让海斗页签能复用同一段聚合逻辑，
// 又不会把 420/440 的场次混进「海克斯大乱斗」这个标签下面。
func recentRankedSummaryScoped(matches []gameplayMatch, playerRef string, cached []seasonRankedMatch, accept func(int64) bool) gameplayRecentRankedSummary {
	samples := make([]rankedSample, 0, len(matches)+len(cached))
	seen := make(map[int64]bool, len(matches)+len(cached))
	for _, match := range matches {
		if !accept(match.QueueID) || match.Result != "win" && match.Result != "loss" {
			continue
		}
		subject, ok := matchSubject(match, playerRef)
		if !ok {
			continue
		}
		sample := rankedSample{
			gameID: match.GameID, createdAt: match.CreatedAt, queueID: match.QueueID, win: match.Result == "win",
			kills: subject.Kills, deaths: subject.Deaths, assists: subject.Assists,
			position: strings.ToLower(strings.TrimSpace(subject.Position)),
		}
		if teamKills, ok := recentRankedTeamKills(match, subject); ok {
			sample.teamKills, sample.hasTeam = teamKills, true
		}
		if sample.gameID > 0 {
			if seen[sample.gameID] {
				continue
			}
			seen[sample.gameID] = true
		}
		samples = append(samples, sample)
	}
	for _, item := range cached {
		if !accept(item.QueueID) {
			continue
		}
		if item.GameID > 0 && seen[item.GameID] {
			continue
		}
		if item.GameID > 0 {
			seen[item.GameID] = true
		}
		samples = append(samples, rankedSample{
			gameID: item.GameID, createdAt: item.CreatedAt, queueID: item.QueueID, win: item.Win,
			kills: item.Kills, deaths: item.Deaths, assists: item.Assists,
			teamKills: item.TeamKills, hasTeam: item.TeamKills > 0,
			position: strings.ToLower(strings.TrimSpace(item.Position)),
		})
	}
	selectedQueue := int64(0)
	for _, sample := range samples {
		if sample.queueID == 420 {
			selectedQueue = 420
			break
		}
	}
	if selectedQueue == 0 {
		for _, sample := range samples {
			if sample.queueID == 440 {
				selectedQueue = 440
				break
			}
		}
	}
	filtered := samples[:0]
	for _, sample := range samples {
		if selectedQueue == 0 || sample.queueID == selectedQueue {
			filtered = append(filtered, sample)
		}
	}
	samples = filtered
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].createdAt > samples[j].createdAt })
	if len(samples) > defaultMatchCount {
		samples = samples[:defaultMatchCount]
	}

	type positionCounter struct{ games, wins int }
	positionCounters := make(map[string]*positionCounter)
	result := gameplayRecentRankedSummary{QueueID: selectedQueue, QueueLabel: rankedQueueLabel(selectedQueue)}
	var kills, deaths, assists int
	var participationKills, participationTeamKills int
	for _, sample := range samples {
		result.Games++
		if sample.win {
			result.Wins++
		}
		kills += sample.kills
		deaths += sample.deaths
		assists += sample.assists
		if sample.hasTeam && sample.teamKills > 0 {
			result.KillParticipationGames++
			participationKills += sample.kills + sample.assists
			participationTeamKills += sample.teamKills
		}

		position := sample.position
		if position == "" || position == "other" {
			continue
		}
		counter := positionCounters[position]
		if counter == nil {
			counter = &positionCounter{}
			positionCounters[position] = counter
		}
		counter.games++
		if sample.win {
			counter.wins++
		}
	}
	result.Losses = result.Games - result.Wins
	if result.Games > 0 {
		result.WinRate = int(math.Round(float64(result.Wins) * 100 / float64(result.Games)))
		result.Kills = round1(float64(kills) / float64(result.Games))
		result.Deaths = round1(float64(deaths) / float64(result.Games))
		result.Assists = round1(float64(assists) / float64(result.Games))
		result.KDA = round2(ratio(kills+assists, deaths))
	}
	if participationTeamKills > 0 {
		result.KillParticipation = round1(float64(participationKills) * 100 / float64(participationTeamKills))
	}

	labels := map[string]string{"top": "上路", "jungle": "打野", "middle": "中路", "bottom": "下路", "utility": "辅助"}
	positionOrder := map[string]int{"top": 0, "jungle": 1, "middle": 2, "bottom": 3, "utility": 4}
	for position, counter := range positionCounters {
		label, ok := labels[position]
		if !ok || counter.games == 0 {
			continue
		}
		result.Positions = append(result.Positions, gameplayPositionWinRate{
			Position: position, Label: label, Games: counter.games, Wins: counter.wins,
			WinRate: int(math.Round(float64(counter.wins) * 100 / float64(counter.games))),
		})
	}
	sort.Slice(result.Positions, func(i, j int) bool {
		if result.Positions[i].Games != result.Positions[j].Games {
			return result.Positions[i].Games > result.Positions[j].Games
		}
		return positionOrder[result.Positions[i].Position] < positionOrder[result.Positions[j].Position]
	})
	if len(result.Positions) > 2 {
		result.Positions = result.Positions[:2]
	}
	return result
}

func recentRankedSummaryForQueue(matches []gameplayMatch, playerRef string, cached []seasonRankedMatch, queueID int64) gameplayRecentRankedSummary {
	if queueID != 420 && queueID != 440 {
		// ★这里曾经写的是 `return recentRankedSummary(matches, playerRef, cached)`。
		// 那个早退在只有两个页签时无害，但放开海斗之后它会把「不分队列的
		// 420/440 混合汇总」当成某个具体队列的结果返回——挂在「海克斯大乱斗」
		// 标签下就是伪造口径。现在改成显式按这一个队列过滤。
		return recentRankedSummaryForQueues(matches, playerRef, cached, []int64{queueID}, rankedQueueLabel(queueID))
	}
	filteredMatches := make([]gameplayMatch, 0, len(matches))
	for _, match := range matches {
		if match.QueueID == queueID {
			filteredMatches = append(filteredMatches, match)
		}
	}
	filteredCached := make([]seasonRankedMatch, 0, len(cached))
	for _, item := range cached {
		if item.QueueID == queueID {
			filteredCached = append(filteredCached, item)
		}
	}
	result := recentRankedSummary(filteredMatches, playerRef, filteredCached)
	if result.QueueID == 0 {
		result.QueueID = queueID
		result.QueueLabel = rankedQueueLabel(queueID)
	}
	return result
}

// recentRankedSummaryForQueues 是队列集合版本的近期战绩汇总，海克斯大乱斗
// 页签用它（2300/2400/3270 在 UI 上是一个页签，但底层是三个队列 ID）。
//
// 与 recentRankedSummaryForQueue 的区别：这里的样本只可能来自 queueIDs 里
// 列出的队列，绝不会回退到「不分队列」的全量汇总。label 由调用方给定，
// 因为多队列页签的名字是组名（海克斯大乱斗），不是某个队列 ID 的名字。
func recentRankedSummaryForQueues(matches []gameplayMatch, playerRef string, cached []seasonRankedMatch, queueIDs []int64, label string) gameplayRecentRankedSummary {
	wanted := make(map[int64]bool, len(queueIDs))
	for _, queueID := range queueIDs {
		wanted[queueID] = true
	}
	filteredMatches := make([]gameplayMatch, 0, len(matches))
	for _, match := range matches {
		if wanted[match.QueueID] {
			filteredMatches = append(filteredMatches, match)
		}
	}
	filteredCached := make([]seasonRankedMatch, 0, len(cached))
	for _, item := range cached {
		if wanted[item.QueueID] {
			filteredCached = append(filteredCached, item)
		}
	}
	result := recentRankedSummaryScoped(filteredMatches, playerRef, filteredCached, func(queueID int64) bool { return wanted[queueID] })
	if len(queueIDs) > 0 && result.QueueID == 0 {
		result.QueueID = queueIDs[0]
	}
	if result.QueueLabel == "" {
		result.QueueLabel = label
	}
	return result
}

// seasonClassicRankedQueue 是「经典排位」判据：只有单双排与灵活组排。
// 海克斯大乱斗不属于排位，不能混进任何以「排位」为标题的卡片。
func seasonClassicRankedQueue(queueID int64) bool {
	return queueID == seasonQueueSoloDuo || queueID == seasonQueueFlex
}

// rankedQueueLabel 是后端唯一的队列名解析点。
// 海克斯大乱斗的三个队列 ID（2300/2400/3270）在官方目录里同名，合并成一个名字。
// 未知队列返回空串，由调用方决定怎么兜底——绝不把未知队列默默标成「单双排」，
// 那等于给一个没核实过的口径编了个名字。
func rankedQueueLabel(queueID int64) string {
	switch queueID {
	case seasonQueueFlex:
		return "灵活组排"
	case seasonQueueSoloDuo:
		return "单双排"
	}
	if seasonMayhemQueue(queueID) {
		return "海克斯大乱斗"
	}
	return ""
}

func championStats(matches []gameplayMatch, playerRef string, names map[int64]string) []gameplayChampionStat {
	type counter struct {
		games, wins, kills, deaths, assists, cs int
		duration                                int64
	}
	counters := make(map[int64]*counter)
	for _, match := range matches {
		if match.Result != "win" && match.Result != "loss" {
			continue
		}
		// 刻意保持「只认 420/440」：这个函数产出的 response.ChampionStats 是
		// 总览页「英雄胜率」卡片在赛季缓存不可用时的兜底，卡片标题是
		// 「本赛季 · N 场排位」。放开海斗会让海斗场次混进一张写着「排位」的
		// 卡片里。它也不被任何队列页签消费（只有 1515 与 riot_api.go:1459
		// 两个调用点，都是总览级），所以海斗页签不受影响。
		if !seasonClassicRankedQueue(match.QueueID) {
			continue
		}
		participant, ok := matchSubject(match, playerRef)
		if !ok || participant.ChampionID <= 0 {
			continue
		}
		item := counters[participant.ChampionID]
		if item == nil {
			item = &counter{}
			counters[participant.ChampionID] = item
		}
		item.games++
		if participant.Win {
			item.wins++
		}
		item.kills += participant.Kills
		item.deaths += participant.Deaths
		item.assists += participant.Assists
		item.cs += participant.CS
		item.duration += match.Duration
	}
	result := make([]gameplayChampionStat, 0, len(counters))
	for id, item := range counters {
		result = append(result, gameplayChampionStat{ChampionID: id, ChampionName: championName(names, id), Games: item.games, Wins: item.wins, WinRate: int(math.Round(float64(item.wins) * 100 / float64(item.games))), Kills: round1(float64(item.kills) / float64(item.games)), Deaths: round1(float64(item.deaths) / float64(item.games)), Assists: round1(float64(item.assists) / float64(item.games)), KDA: round2(ratio(item.kills+item.assists, item.deaths)), CS: round1(float64(item.cs) / float64(item.games)), CSPerMinute: round1(perMinute(item.cs, item.duration))})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Games != result[j].Games {
			return result[i].Games > result[j].Games
		}
		return result[i].WinRate > result[j].WinRate
	})
	return result
}

func positionStats(matches []gameplayMatch, playerRef string) []gameplayPositionStat {
	labels := map[string]string{"top": "上单", "jungle": "打野", "middle": "中单", "bottom": "下路", "utility": "辅助"}
	counts := map[string]int{}
	total := 0
	for _, match := range matches {
		participant, ok := matchSubject(match, playerRef)
		position := strings.ToLower(strings.TrimSpace(participant.Position))
		if !ok || labels[position] == "" {
			continue
		}
		counts[position]++
		total++
	}
	order := []string{"top", "jungle", "middle", "bottom", "utility"}
	result := make([]gameplayPositionStat, 0, len(order))
	for _, position := range order {
		games := counts[position]
		share := 0
		if total > 0 {
			share = int(math.Round(float64(games) * 100 / float64(total)))
		}
		result = append(result, gameplayPositionStat{Position: position, Label: labels[position], Games: games, Share: share})
	}
	return result
}

func positionStatsForQueue(matches []gameplayMatch, playerRef string, queueID int64) []gameplayPositionStat {
	if queueID != 420 && queueID != 440 {
		// ★这里曾经写的是 `return positionStats(matches, playerRef)`，即回退到
		// 「不分队列的全量位置统计」。放开海斗之后那是最危险的一条：海克斯大乱斗
		// 页签会拿到混了全部队列的分路数据，却显示在「海克斯大乱斗」标签下。
		// 海斗是 ARAM 系（queue_groups.go 的 hextech-aram 组），根本没有
		// top/jungle/middle/bottom/utility 的分路概念，所以正确处置是返回空，
		// 由前端整块隐藏位置统计（评审 6.1「取不到就整块隐藏」）。
		return nil
	}
	filtered := make([]gameplayMatch, 0, len(matches))
	for _, match := range matches {
		if match.QueueID == queueID {
			filtered = append(filtered, match)
		}
	}
	return positionStats(filtered, playerRef)
}

// Reuse the already-fetched latest ten games; never infer a role from a champion.
//
// 非 420/440 一律返回 nil 是**有意的**，不是漏改：局内视图的 response.QueueID
// 在海克斯大乱斗里会是 2300/2400/3270，而 ARAM 系没有分路，位置偏好在这个
// 语境下不成立。改成回退到全量统计等于把别的队列的分路数据挂在海斗局内页上。
func liveRecentPositions(matches []gameplayMatch, playerRef string, queueID int64) []gameplayPositionStat {
	if !seasonClassicRankedQueue(queueID) {
		return nil
	}
	if len(matches) > 10 {
		matches = matches[:10]
	}
	var result []gameplayPositionStat
	for _, stat := range positionStatsForQueue(matches, playerRef, queueID) {
		if stat.Games > 0 {
			result = append(result, stat)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].Games > result[j].Games })
	return result
}

func activityHours(matches []gameplayMatch) []int {
	hours := make([]int, 24)
	for _, match := range matches {
		if match.CreatedAt <= 0 {
			continue
		}
		hours[time.UnixMilli(match.CreatedAt).Local().Hour()]++
	}
	return hours
}

func recentPlayers(matches []gameplayMatch, subjectRef string, sinceMillis int64) []gameplayRecentPlayer {
	byRef := map[string]*gameplayRecentPlayer{}
	for _, match := range matches {
		if sinceMillis > 0 && match.CreatedAt > 0 && match.CreatedAt < sinceMillis {
			continue
		}
		for _, participant := range match.Participants {
			if participant.ParticipantID == match.SubjectParticipantID || participant.PlayerRef != "" && participant.PlayerRef == subjectRef {
				continue
			}
			key := participant.PlayerRef
			if key == "" {
				gameName := strings.TrimSpace(participant.GameName)
				tagLine := strings.TrimSpace(participant.TagLine)
				displayName := strings.TrimSpace(participant.DisplayName)
				switch {
				case gameName != "":
					key = "riot:" + strings.ToLower(gameName) + "\x00" + strings.ToLower(tagLine)
				case displayName != "":
					key = "display:" + strings.ToLower(displayName)
				default:
					continue
				}
			}
			item := byRef[key]
			if item == nil {
				item = &gameplayRecentPlayer{PlayerRef: participant.PlayerRef, DisplayName: participant.DisplayName, ProfileIconID: participant.ProfileIconID, Hidden: participant.Hidden, reference: participant.reference}
				byRef[key] = item
			}
			item.Games++
		}
	}
	items := make([]gameplayRecentPlayer, 0, len(byRef))
	for _, item := range byRef {
		items = append(items, *item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Games > items[j].Games })
	if len(items) > 6 {
		items = items[:6]
	}
	return items
}

func matchSubject(match gameplayMatch, playerRef string) (gameplayParticipant, bool) {
	for _, participant := range match.Participants {
		if participant.ParticipantID == match.SubjectParticipantID || (playerRef != "" && participant.PlayerRef == playerRef) {
			return participant, true
		}
	}
	return gameplayParticipant{}, false
}

type gameplayLiveResponse struct {
	champSelectObservedAt    time.Time
	HistoryServiceDown       bool                      `json:"historyServiceDown"`
	Phase                    string                    `json:"phase"`
	Available                bool                      `json:"available"`
	Unsupported              bool                      `json:"unsupported"`
	UnsupportedReason        string                    `json:"unsupportedReason,omitempty"`
	GameID                   int64                     `json:"gameId,omitempty"`
	QueueID                  int64                     `json:"queueId,omitempty"`
	QueueLabel               string                    `json:"queueLabel,omitempty"`
	GameMode                 string                    `json:"gameMode,omitempty"`
	MapID                    int64                     `json:"mapId,omitempty"`
	CurrentChampionID        int64                     `json:"currentChampionId,omitempty"`
	ResolvedChampionID       int64                     `json:"resolvedChampionId,omitempty"`
	ChampSelectNotice        string                    `json:"champSelectNotice,omitempty"`
	BenchEnabled             bool                      `json:"benchEnabled"`
	BenchChampionIDs         []int64                   `json:"benchChampionIds"`
	SubsetChampionIDs        []int64                   `json:"subsetChampionIds"`
	MyTeamBans               []int64                   `json:"myTeamBans,omitempty"`
	TheirTeamBans            []int64                   `json:"theirTeamBans,omitempty"`
	Timer                    *champSelectTimer         `json:"timer,omitempty"`
	ArenaGroupingRetryable   bool                      `json:"arenaGroupingRetryable,omitempty"`
	ArenaGroupingUnavailable bool                      `json:"arenaGroupingUnavailable,omitempty"`
	ArenaMySquadNotice       string                    `json:"arenaMySquadNotice,omitempty"`
	ArenaGrouped             bool                      `json:"arenaGrouped,omitempty"`
	ArenaMascotMapping       bool                      `json:"arenaMascotMapping,omitempty"`
	ArenaGroupSource         string                    `json:"arenaGroupSource,omitempty"`
	ArenaGroupNames          map[string]string         `json:"arenaGroupNames,omitempty"`
	DroppedStaleGameData     bool                      `json:"droppedStaleGameData,omitempty"`
	Players                  []gameplayLivePlayer      `json:"players"`
	ClientRecommendation     *gameplayRecommendation   `json:"clientRecommendation,omitempty"`
	ChampionAbilities        []gameplayChampionAbility `json:"championAbilities,omitempty"`
	Capabilities             []EndpointCapability      `json:"capabilities"`
	RawCount                 int                       `json:"-"`
	DuplicatesDropped        int                       `json:"-"`
	MergeAppended            int                       `json:"-"`
	liveR263ResponseFields
}

type gameplayRecommendationsResponse struct {
	ChampionID      int64                        `json:"championId"`
	Position        string                       `json:"position"`
	Recommendations gameplayRecommendationBundle `json:"recommendations"`
}

type gameplayRecommendationBundle struct {
	ArenaTimingOriginMS int64                      `json:"arenaTimingOriginMs,omitempty"`
	ArenaPending        bool                       `json:"arenaPending,omitempty"`
	DetailsPending      bool                       `json:"detailsPending,omitempty"`
	ArenaTiming         *arenaRecommendationTiming `json:"arenaTiming,omitempty"`
	AugmentCombinations []championMetricRow        `json:"augmentCombinations,omitempty"`
	TraceID             string                     `json:"traceId,omitempty"`
	RecommendationKey   string                     `json:"recommendationKey,omitempty"`
	RequestedPosition   string                     `json:"requestedPosition,omitempty"`
	QueueID             int64                      `json:"queueId,omitempty"`
	MapID               int64                      `json:"mapId,omitempty"`
	GameID              int64                      `json:"gameId,omitempty"`
	GameMode            string                     `json:"gameMode,omitempty"`
	Tier                string                     `json:"tier,omitempty"`
	Source              string                     `json:"source"`
	ResolvedMode        string                     `json:"resolvedMode"`
	ResolvedRegion      string                     `json:"resolvedRegion"`
	DataVersion         string                     `json:"dataVersion,omitempty"`
	CurrentVersion      string                     `json:"currentVersion,omitempty"`
	IsFallback          bool                       `json:"isFallback"`
	IsStale             bool                       `json:"isStale"`
	HasRunes            bool                       `json:"hasRunes"`
	HasAugments         bool                       `json:"hasAugments"`
	HasCounters         bool                       `json:"hasCounters"`
	HasBanRate          bool                       `json:"hasBanRate"`
	HasTopPlayers       bool                       `json:"hasTopPlayers"`
	HasItemDepths       bool                       `json:"hasItemDepths"`
	Citation            *championSourceCitation    `json:"citation,omitempty"`
	// R128 §2.3：口径说明不再进 UI，前端一律不消费；字段保留供诊断与既有后端测试使用。
	MeasurementTechnique string                      `json:"measurementTechnique,omitempty"`
	Positions            []championPositionOption    `json:"positions,omitempty"`
	ResolvedPosition     string                      `json:"resolvedPosition"`
	PositionSource       string                      `json:"positionSource"`
	Hero                 gameplayRecommendationHero  `json:"hero"`
	Runes                gameplayRecommendationRunes `json:"runes"`
	Augments             []championMetricRow         `json:"augments"`
	ItemRanking          []championMetricRow         `json:"itemRanking,omitempty"`
	Build                gameplayRecommendationBuild `json:"build"`
	// R116-D P1-2/P1-3/P1-5：命中才出现，没命中一律是 nil/空，前端整块不渲染。
	MatchupNotices []gameplayMatchupNotice `json:"matchupNotices,omitempty"`
	SynergyNotices []gameplaySynergyNotice `json:"synergyNotices,omitempty"`
	TeamPortrait   *gameplayTeamPortrait   `json:"teamPortrait,omitempty"`
}

type gameplayRecommendationHero struct {
	Tier          *int                            `json:"tier,omitempty"`
	Grade         string                          `json:"grade,omitempty"`
	WinRate       float64                         `json:"winRate,omitempty"`
	PickRate      float64                         `json:"pickRate,omitempty"`
	BanRate       float64                         `json:"banRate,omitempty"`
	EmptyReason   string                          `json:"emptyReason,omitempty"`
	StrongAgainst []gameplayRecommendationMatchup `json:"strongAgainst,omitempty"`
	WeakAgainst   []gameplayRecommendationMatchup `json:"weakAgainst,omitempty"`
}

type gameplayRecommendationMatchup struct {
	ChampionID   int64   `json:"championId"`
	ChampionName string  `json:"championName"`
	WinRate      float64 `json:"winRate,omitempty"`
	Games        int     `json:"games,omitempty"`
}

// ---------------------------------------------------------------------------
// R116-D P1-2 / P1-3 / P1-5：克制提示、协同提示与队伍画像缺口标签的数据形状。
//
// 三条共同红线：
//  1. 数据全部来自「本人英雄」那一次 hero-json（weakAgainst / strongAgainst /
//     teammateSynergies / terminalItemTrios）与全量 postmatch，两个页面都是推荐
//     数恒为 0（Anti-scope 第 1 条）。评审 4.2/4.4 算过反面：10 个英雄各拉一次
//     是 10 请求 / 12 MB，最坏排队 11 秒 = ChampSelect 3 秒轮询周期的 3.67 倍，
//     而 recordLoadFailure 对取消直接 return，熔断计数永远是 0，链路会陷入
//     「20s 拉 12MB → 被 AbortController 掐断 → 60s 退避 → 再来」，每 80 秒稳定
//     烧 12 MB 且永不报警。
//  2. 覆盖率撑不起总分：weakAgainst/strongAgainst 各 7 条 → 单局克制命中率
//     34.6%；teammateSynergies 7 条 → 协同命中率 18.8%（评审 3.1）。所以这里
//     没有任何「阵容协同 +X%」总分字段（Anti-scope 第 2 条），只有命中条目。
//  3. 没命中就是 nil，前端整块不渲染 DOM，不出现「暂无数据」占位卡片。
// ---------------------------------------------------------------------------

// gameplayMatchupNotice 是 P1-3：本人英雄的 weakAgainst/strongAgainst 与当前对局
// 敌方 5 人 championId 的交集里的一条。字段与工单 P1-2/P1-3 的结构体示例一致，
// 唯一差别是 ConfidenceLow/ConfidenceHigh 各带自己的 tag——工单原文写成
// `json:"confidenceLow,confidenceHigh"` 是笔误：Go 的 struct tag 不支持一个 tag
// 两个名字，那样会被解析成「字段名叫 confidenceLow,confidenceHigh」而永远匹配不上，
// 两个值都会被静默丢掉。
//
// CounterDelta 是上游原值（0..1 的胜率差，实测 0.03639 = 3.6 个百分点），
// 不做任何换算；正负号由 Direction 决定，前端负责换算成百分点。
type gameplayMatchupNotice struct {
	Direction      string  `json:"direction"` // "weak"（我被克）| "strong"（我克对面）
	OpponentID     int     `json:"opponentChampionId"`
	CounterDelta   float64 `json:"counterDelta"`
	Evidence       string  `json:"evidence"`
	ConfidenceLow  float64 `json:"confidenceLow"`
	ConfidenceHigh float64 `json:"confidenceHigh"`
}

// gameplaySynergyNotice 是 P1-2：本人英雄的 teammateSynergies 与我方 5 人
// championId 的交集里的一条。tag 笔误的说明同 gameplayMatchupNotice。
type gameplaySynergyNotice struct {
	TeammateID     int     `json:"teammateChampionId"`
	SynergyDelta   float64 `json:"synergyDelta"`
	Evidence       string  `json:"evidence"`
	ConfidenceLow  float64 `json:"confidenceLow"`
	ConfidenceHigh float64 `json:"confidenceHigh"`
}

// gameplayTeamPortraitLabel 是 P1-5 的一个缺口标签。Key 稳定（前端做样式映射），
// Label 是给用户看的中文。
type gameplayTeamPortraitLabel struct {
	Key   string `json:"key"` // frontline | crowdControl | sustainedDamage
	Label string `json:"label"`
}

// gameplayTeamPortrait 是 P1-5 的整块结果。Labels 为空时后端干脆不下发这个对象
// （工单验证判据：「阵容均衡」→ 不生成任何标签，不是生成一个空标签）。
// ResolvedHeroes/HeroPoolSize 是降级依据：我方 5 人里查不到 postmatch 的英雄太多
// 时整块不下发，绝不用「查不到」冒充「这一项不缺」。
type gameplayTeamPortrait struct {
	Labels         []gameplayTeamPortraitLabel `json:"labels"`
	RosterSize     int                         `json:"rosterSize"`
	ResolvedHeroes int                         `json:"resolvedHeroes"`
	HeroPoolSize   int                         `json:"heroPoolSize,omitempty"`
	// R128 §2.3：前端不展示（队伍画像的 tooltip 只留「本队 N 位英雄进入统计」）。
	MeasurementTechnique string `json:"measurementTechnique,omitempty"`
}

type gameplayRecommendationRunes struct {
	OPGG        []gameplayRecommendationRune `json:"opgg"`
	Specialists []gameplayRecommendationRune `json:"specialists"`
	Pros        []gameplayRecommendationRune `json:"pros"`
}

type gameplayRecommendationRune struct {
	Key                  string                      `json:"key"`
	Title                string                      `json:"title"`
	ChampionID           int64                       `json:"championId"`
	ChampionName         string                      `json:"championName,omitempty"`
	PrimaryStyleID       int64                       `json:"primaryStyleId"`
	SubStyleID           int64                       `json:"subStyleId"`
	Spell1ID             int64                       `json:"spell1Id,omitempty"`
	Spell2ID             int64                       `json:"spell2Id,omitempty"`
	SelectedPerkIDs      []int64                     `json:"selectedPerkIds"`
	StatModIDs           []int64                     `json:"statModIds,omitempty"`
	ShardResolution      string                      `json:"shardResolution,omitempty"`
	ItemIDs              []int64                     `json:"itemIds,omitempty"`
	StarterItemIDs       []int64                     `json:"starterItemIds,omitempty"`
	TimelineSettled      bool                        `json:"timelineSettled,omitempty"`
	Stats                gameplayRecommendationStats `json:"stats"`
	PlayerName           string                      `json:"playerName,omitempty"`
	PlayerIndex          int                         `json:"playerIndex"`
	TagLine              string                      `json:"tagLine,omitempty"`
	Tier                 string                      `json:"tier,omitempty"`
	Division             string                      `json:"division,omitempty"`
	LeaguePoints         string                      `json:"leaguePoints,omitempty"`
	ChampionGames        int                         `json:"championGames,omitempty"`
	PlayedAt             int64                       `json:"playedAt,omitempty"`
	Result               string                      `json:"result,omitempty"`
	Region               string                      `json:"region,omitempty"`
	OpponentChampionID   int64                       `json:"opponentChampionId,omitempty"`
	OpponentChampionName string                      `json:"opponentChampionName,omitempty"`
	OpponentPlayerName   string                      `json:"opponentPlayerName,omitempty"`
	OpponentTagLine      string                      `json:"opponentTagLine,omitempty"`
	OpponentTier         string                      `json:"opponentTier,omitempty"`
	OpponentDivision     string                      `json:"opponentDivision,omitempty"`
	OpponentWinRate      *int                        `json:"opponentWinRate,omitempty"`
	Position             string                      `json:"position,omitempty"`
	SourceKey            string                      `json:"sourceKey,omitempty"`
	EventLabel           string                      `json:"eventLabel,omitempty"`
	WinKnown             *bool                       `json:"winKnown,omitempty"`
	Win                  *bool                       `json:"win,omitempty"`
	SelectedComplete     *bool                       `json:"selectedComplete,omitempty"`
	RecordGames          int                         `json:"recordGames,omitempty"`
	RecordWins           int                         `json:"recordWins"`
	RecordPartial        bool                        `json:"recordPartial,omitempty"`
	CacheReadAt          string                      `json:"cacheReadAt,omitempty"`

	Build *gameplayRecommendationBuild `json:"build,omitempty"`

	opponentPUUID     string
	runeMatchID       string
	runeParticipantID int64
}

type gameplayRecommendationStats struct {
	PickRate         *float64 `json:"pickRate"`
	WinRate          *float64 `json:"winRate"`
	Games            *int     `json:"games"`
	AveragePlacement *float64 `json:"averagePlacement,omitempty"`
	FirstPlaceRate   *float64 `json:"firstPlaceRate,omitempty"`
}

type gameplayRecommendationBuild struct {
	Position        string                         `json:"position"`
	SkillPriority   []string                       `json:"skillPriority,omitempty"`
	SkillOrder      []string                       `json:"skillOrder,omitempty"`
	SkillStats      gameplayRecommendationStats    `json:"skillStats"`
	SpellOptions    []gameplayRecommendationOption `json:"spellOptions"`
	StarterOptions  []gameplayRecommendationOption `json:"starterOptions"`
	BootOptions     []gameplayRecommendationOption `json:"bootOptions"`
	CoreOptions     []gameplayRecommendationOption `json:"coreOptions"`
	FourthOptions   []gameplayRecommendationOption `json:"fourthOptions,omitempty"`
	FifthOptions    []gameplayRecommendationOption `json:"fifthOptions,omitempty"`
	SixthOptions    []gameplayRecommendationOption `json:"sixthOptions,omitempty"`
	PrismOptions    []gameplayRecommendationOption `json:"prismOptions,omitempty"`
	ItemSource      string                         `json:"itemSource,omitempty"`
	ItemWindow      string                         `json:"itemWindow,omitempty"`
	ItemChainStatus string                         `json:"itemChainStatus,omitempty"`
	FourthSample    int                            `json:"fourthSample,omitempty"`
	FifthSample     int                            `json:"fifthSample,omitempty"`
	SixthSample     int                            `json:"sixthSample,omitempty"`
}

type gameplayRecommendationOption struct {
	Score            float64                     `json:"score,omitempty"`
	IDs              []int64                     `json:"ids"`
	Grade            string                      `json:"grade,omitempty"`
	GamesUnavailable bool                        `json:"gamesUnavailable,omitempty"`
	Stats            gameplayRecommendationStats `json:"stats"`
}

type gameplayRecommendationModeResolution struct {
	InternalMode string
	IsFallback   bool
	QueueID      int64
}

const (
	maxRecommendationSmallID  int64 = 100000
	maxRecommendationGameID   int64 = 1 << 62
	gameModeARAM                    = "ARAM"
	gameModeKIWI                    = "KIWI"
	gameModeARAMMayhem              = "ARAM_MAYHEM"
	gameModeARAMMayhemClassic       = "ARAM_MAYHEM_CLASSIC"
)

func isARAMFamilyGameMode(gameMode string) bool {
	switch strings.ToUpper(strings.TrimSpace(gameMode)) {
	case gameModeARAM, gameModeKIWI, gameModeARAMMayhem, gameModeARAMMayhemClassic:
		return true
	default:
		return false
	}
}

func recommendationModeHasTopPlayers(resolution gameplayRecommendationModeResolution) bool {
	// Top-player data belongs to the semantic Summoner's Rift classic mode.
	// Queue IDs are deliberately not enumerated: Tencent custom games have
	// already appeared as -1, 0 and 3100.
	return resolution.InternalMode == "ranked"
}

func resolveGameplayRecommendationMode(queueID int64, gameMode string, mapID int64) gameplayRecommendationModeResolution {
	resolved := gameplayRecommendationModeResolution{QueueID: queueID}
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	// Classic Mayhem has no dedicated OP.GG dataset. Resolve it to ordinary
	// ARAM recommendations before queue-ID fallbacks so queue 2400 is not
	// mistaken for the augment-enabled mode when the semantic field is present.
	if mode == gameModeARAMMayhemClassic && (mapID == 0 || mapID == 12) {
		resolved.InternalMode, resolved.IsFallback = "aram", true
		return resolved
	}
	if definition, ok := supportedQueueDefinition(queueID); ok {
		resolved.InternalMode = definition.RecommendationMode
	}
	if resolved.InternalMode != "" {
		return resolved
	}
	switch {
	case (mode == gameModeKIWI || mode == gameModeARAMMayhem) && mapID == 12:
		resolved.InternalMode = "hextech-aram"
	case mode == "CHERRY" && mapID == 30:
		resolved.InternalMode = "arena"
	case mode == gameModeARAM && mapID == 12:
		resolved.InternalMode = "aram"
	case (mode == "URF" || mode == "ARURF") && mapID == 11:
		resolved.InternalMode = "urf"
	case mode == "NEXUSBLITZ" && mapID == 21:
		resolved.InternalMode = "nexus-blitz"
	case (mode == "CLASSIC" || mode == "PRACTICETOOL" || mode == "练习工具") && mapID == 11:
		resolved.InternalMode = "ranked"
	default:
		resolved.InternalMode, resolved.IsFallback = "unsupported", true
	}
	return resolved
}

func (a *app) recordRecommendationModeResolution(gameID, queueID int64, gameMode string, mapID int64, resolution gameplayRecommendationModeResolution) {
	if a == nil {
		return
	}
	key := fmt.Sprintf("shape:%d:%s:%d", queueID, strings.ToUpper(strings.TrimSpace(gameMode)), mapID)
	if gameID > 0 {
		key = "game:" + strconv.FormatInt(gameID, 10)
	}
	a.recommendationModeDiagnosticMu.Lock()
	if a.recommendationModeDiagnosticKeys == nil {
		a.recommendationModeDiagnosticKeys = make(map[string]struct{})
	}
	if _, recorded := a.recommendationModeDiagnosticKeys[key]; recorded {
		a.recommendationModeDiagnosticMu.Unlock()
		return
	}
	if len(a.recommendationModeDiagnosticKeys) >= 64 {
		a.recommendationModeDiagnosticKeys = make(map[string]struct{})
	}
	a.recommendationModeDiagnosticKeys[key] = struct{}{}
	a.recommendationModeDiagnosticMu.Unlock()
	a.recordDiagnostic(map[string]any{
		"event": "recommendation_mode_resolved", "queue_id": queueID,
		"game_mode": strings.ToUpper(strings.TrimSpace(gameMode)), "map_id": mapID,
		"internal_mode": resolution.InternalMode, "has_top_players": recommendationModeHasTopPlayers(resolution),
		"has_item_depths": opggModeSpecs[resolution.InternalMode].SupportsItemDepths,
	})
}

// ---------------------------------------------------------------------------
// R116-D P1-2 / P1-3 / P1-5：克制提示、协同提示与队伍画像的计算。
// 全部是纯函数（除了只读缓存的两个取数入口），便于单测与对抗变异。
// ---------------------------------------------------------------------------

const (
	// gameplayRosterNoticeLimit：工单 P1-2/P1-3 要求各自最多 5 条。
	gameplayRosterNoticeLimit = 5
	// gameplayRosterSideLimit：海斗是 5v5，一侧最多 5 个英雄 ID。段数超出说明
	// 前端传错了东西（例如把 10 人塞进一侧），整串丢弃而不是截断——截断等于猜。
	gameplayRosterSideLimit = 5
	// gameplayTeamPortraitMinResolvedHeroes：我方 5 人里至少要查到 4 个 postmatch
	// 才敢下「这一项不缺」的结论。少于 4 个 → 整块不下发（证据不足明确降级）。
	gameplayTeamPortraitMinResolvedHeroes = 4
)

// gameplayTeamPortraitThresholdRatio 是 P1-5 的判据比例：某项指标 ≥ 全英雄算术
// 均值 × 这个比例，就算这名英雄具备该角色。
//
// ⚠️ 这是本地约定的启发式，不是上游官方口径，也不是任何第三方站点的流派划分。
// 工单要求「阈值定义参考虎牙站的流派划分思路（承伤与开团 / 治疗与增益 / 暴击与
// 攻速）」——只借产品思路，不接它的数据（方案第 294 行），所以这里没有一个外部
// 数字：比例 1.0 就是「算术均值」本身。
//
// 均值 / 比率」，跨英雄可比（R116 实测 173 英雄无缺失字段），但极差巨大
// （avgHealShield min 0.63 / mean 1595 / max 27543），任何绝对值门槛都会在
// 上游改口径后立刻失效。用「相对全英雄均值的比例」是唯一不需要魔法数字的写法。
// 取 1.0（而非中位数）会让判据偏严：右偏分布下高于均值的英雄少于半数
// （实测 avgDamageTaken 67/173、avgCcTime 75/173、damageShare 107/173），
// 因此更容易报「缺」。这是有意的——漏报会让用户以为阵容没有缺口。
// 实测随机 5 人组合（173 英雄池，2 万次采样）：85.2% 不产出任何标签，
// 9.8% 报「缺前排」、5.5% 报「缺控制」、0.6% 报「缺持续输出」。
const gameplayTeamPortraitThresholdRatio = 1.0

// gameplayRosterMatchupPhases 是允许消费「对面 5 人」的阶段白名单。
// R337 起放开 ChampSelect 与 GameStart，仅消费已锁定（championId > 0）的敌方英雄；
// 盲选/大乱斗等敌方全 0 场景下自然为空，不猜测。InProgress/Reconnect 的 10 人来自
// session.GameData.TeamOne/TeamTwo，是既有能力。
var gameplayRosterMatchupPhases = []string{"ChampSelect", "GameStart", "InProgress", "Reconnect"}

// gameplayRosterChampionIDs 解析前端传来的逗号分隔英雄 ID 串。
// 严格策略：任何一段不是 1..10000 的整数、或段数超过 gameplayRosterSideLimit，
// 整串返回 nil。宁可一条提示都不出，也不猜「大概是这几个」。
func gameplayRosterChampionIDs(raw string) []int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	if len(parts) > gameplayRosterSideLimit {
		return nil
	}
	ids := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		value, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || value <= 0 || value > 10000 {
			return nil
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}
	return ids
}

// gameplayRosterWithout 去掉本人英雄：teammateSynergies 是「我与队友」的表，
// 本人不该被算成自己的队友（前端的 allyChampionIds 含 self）。
func gameplayRosterWithout(ids []int, exclude int) []int {
	if exclude <= 0 {
		return ids
	}
	result := make([]int, 0, len(ids))
	for _, id := range ids {
		if id != exclude {
			result = append(result, id)
		}
	}
	return result
}

func (a *app) handleGameplayRecommendations(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	query := r.URL.Query()
	queueIDForDiagnostic, _ := parseOptionalRecommendationInt(query.Get("queueId"))
	championIDForDiagnostic, _ := parseOptionalRecommendationInt(query.Get("championId"))
	mapIDForDiagnostic, _ := parseOptionalRecommendationInt(query.Get("mapId"))
	gameIDForDiagnostic, _ := parseOptionalGameID(query.Get("gameId"))
	traceID := normalizeItemSetTraceID(query.Get("traceId"))
	if traceID == "" {
		traceID = newItemSetTraceID("recommendation")
	}
	recommendationKey := truncateClientDiagnosticText(query.Get("recommendationKey"))
	diagnosticStage := "request-validation"
	diagnosticRecorded := false
	diagnosticInternalMode := ""
	diagnosticTier := truncateClientDiagnosticText(query.Get("tier"))
	diagnosticRequestedPosition := strings.ToLower(strings.TrimSpace(query.Get("position")))
	diagnosticResolvedPosition := ""
	diagnosticPositionSource := ""
	defer func() {
		if diagnosticRecorded {
			return
		}
		a.recordDiagnostic(map[string]any{
			"event": "live_recommendations_response", "diagnostic_schema": 2, "trace_id": traceID,
			"recommendation_key": recommendationKey, "champion_id": championIDForDiagnostic,
			"queue_id": queueIDForDiagnostic, "map_id": mapIDForDiagnostic, "game_id": gameIDForDiagnostic,
			"game_mode": strings.ToUpper(strings.TrimSpace(query.Get("gameMode"))), "internal_mode": diagnosticInternalMode,
			"tier": diagnosticTier, "requested_position": diagnosticRequestedPosition,
			"resolved_position": diagnosticResolvedPosition, "position_source": diagnosticPositionSource,
			"status": "failed", "stage": diagnosticStage, "duration_ms": time.Since(started).Milliseconds(),
		})
	}()
	a.recordDiagnostic(map[string]any{
		"event": "live_recommendations_request", "diagnostic_schema": 2, "trace_id": traceID,
		"recommendation_key": recommendationKey, "champion_id": championIDForDiagnostic,
		"queue_id": queueIDForDiagnostic, "map_id": diagnosticInt64(query.Get("mapId")),
		"game_id": diagnosticInt64(query.Get("gameId")), "game_mode": strings.ToUpper(strings.TrimSpace(query.Get("gameMode"))),
		"tier": truncateClientDiagnosticText(query.Get("tier")), "raw_position": query.Get("position"),
		"requested_position": strings.ToLower(strings.TrimSpace(query.Get("position"))), "status": "received",
	})
	diagnosticStage = "champion-validation"
	championID, err := strconv.ParseInt(strings.TrimSpace(query.Get("championId")), 10, 64)
	if err != nil || championID <= 0 || championID > 10000 {
		a.recordLiveRecommendationRejection("championId", query.Get("championId"))
		http.Error(w, "推荐英雄无效", http.StatusBadRequest)
		return
	}
	diagnosticStage = "queue-validation"
	queueID, err := parseOptionalRecommendationInt(query.Get("queueId"))
	if err != nil {
		a.recordLiveRecommendationRejection("queueId", query.Get("queueId"))
		http.Error(w, "推荐队列无效", http.StatusBadRequest)
		return
	}
	diagnosticStage = "map-validation"
	mapID, err := parseOptionalRecommendationInt(query.Get("mapId"))
	if err != nil {
		a.recordLiveRecommendationRejection("mapId", query.Get("mapId"))
		http.Error(w, "推荐地图无效", http.StatusBadRequest)
		return
	}
	diagnosticStage = "game-validation"
	gameID, err := parseOptionalGameID(query.Get("gameId"))
	if err != nil {
		a.recordLiveRecommendationRejection("gameId", query.Get("gameId"))
		gameID = 0
	}
	diagnosticStage = "mode-resolution"
	resolution := resolveGameplayRecommendationMode(queueID, query.Get("gameMode"), mapID)
	diagnosticInternalMode = resolution.InternalMode
	a.recordUnknownQueue(queueID, query.Get("gameMode"), mapID)
	a.recordRecommendationModeResolution(gameID, queueID, query.Get("gameMode"), mapID, resolution)
	requestedSource := strings.ToLower(strings.TrimSpace(query.Get("source")))
	if requestedSource != "" && (requestedSource != "mayhem" || resolution.InternalMode != "hextech-aram") {
		a.recordLiveRecommendationRejection("source", query.Get("source"))
		http.Error(w, "推荐来源无效", http.StatusBadRequest)
		return
	}
	spec := opggModeSpecs[resolution.InternalMode]
	diagnosticStage = "tier-validation"
	tier, err := gameplayRecommendationTier(spec, query.Get("tier"))
	if err != nil {
		a.recordLiveRecommendationRejection("tier", query.Get("tier"))
		http.Error(w, "推荐段位无效", http.StatusBadRequest)
		return
	}
	diagnosticTier = tier
	diagnosticStage = "position-validation"
	position := ""
	positionSource := "fallback"
	requestedPosition := ""
	if spec.PositionMode == opggPositionRequired {
		normalized, normalizeErr := normalizeOPGGPosition(query.Get("position"))
		if normalizeErr != nil {
			a.recordLiveRecommendationRejection("position", query.Get("position"))
			http.Error(w, "推荐位置无效", http.StatusBadRequest)
			return
		}
		requestedPosition = normalized
	} else {
		position = spec.requestPosition(query.Get("position"))
	}
	spell1ID, err := parseOptionalRecommendationInt(query.Get("spell1Id"))
	if err != nil {
		a.recordLiveRecommendationRejection("spell1Id", query.Get("spell1Id"))
		http.Error(w, "推荐召唤师技能无效", http.StatusBadRequest)
		return
	}
	spell2ID, err := parseOptionalRecommendationInt(query.Get("spell2Id"))
	if err != nil {
		a.recordLiveRecommendationRejection("spell2Id", query.Get("spell2Id"))
		http.Error(w, "推荐召唤师技能无效", http.StatusBadRequest)
		return
	}
	if requestedPosition == "" && hasSmiteSpell(spell1ID, spell2ID) && strings.ToUpper(strings.TrimSpace(query.Get("gameMode"))) != "PRACTICETOOL" {
		requestedPosition = "jungle"
	}
	diagnosticRequestedPosition = requestedPosition
	diagnosticStage = "metadata-load"
	provider := a.championDataProvider()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	metadata := championMetadata{}
	if resolution.InternalMode != "arena" {
		metadata, err = provider.championMetadataByID(ctx, int(championID))
	}
	if err != nil {
		http.Error(w, "暂时无法识别当前英雄", http.StatusNotFound)
		return
	}
	diagnosticStage = "detail-load"
	supplement := query.Get("supplement") == "1"
	liveCtx := context.WithValue(ctx, liveRecommendationLoadKey{}, true)
	if supplement {
		liveCtx = context.WithValue(liveCtx, liveRecommendationSupplementKey{}, true)
	}
	var detail championDetailResponse
	if spec.PositionMode == opggPositionRequired {
		if !supplement {
			provider.warmRecommendationAssets(ctx, metadata.Slug)
		}
		if requestedPosition != "" {
			// 已知位置时直接进入 loadDetail 并行拉取构筑与榜单，避免被前置位置探测阻塞。
			detail, err = provider.loadDetail(liveCtx, resolution.InternalMode, metadata.Slug, requestedPosition, tier)
			if err == nil {
				diagnosticStage = "position-resolution"
				position, positionSource, err = resolveGameplayRecommendationPosition(requestedPosition, detail.Positions)
				if err != nil {
					http.Error(w, "推荐位置无法推断", http.StatusBadGateway)
					return
				}
				if position != requestedPosition {
					diagnosticStage = "detail-load"
					detail, err = provider.loadDetail(liveCtx, resolution.InternalMode, metadata.Slug, position, tier)
				}
			}
		} else {
			positions, positionErr := provider.loadRecommendationPositions(liveCtx, int(championID), requestedPosition, tier, nil)
			if positionErr != nil {
				http.Error(w, "推荐数据暂不可用", http.StatusBadGateway)
				return
			}
			diagnosticStage = "position-resolution"
			position, positionSource, err = resolveGameplayRecommendationPosition(requestedPosition, positions)
			if err != nil {
				http.Error(w, "推荐位置无法推断", http.StatusBadGateway)
				return
			}
			diagnosticStage = "detail-load"
			detail, err = provider.loadDetail(liveCtx, resolution.InternalMode, metadata.Slug, position, tier)
		}
	} else {
		positionSource = "requested"
		if resolution.InternalMode == "arena" {
			detail, err = provider.loadLiveArenaDetail(ctx, int(championID), tier)
		} else {
			// ARAM/URF/极限闪击同样并行预热 Data Dragon 资源并启用对局快速路径，避免串行阻塞；
			// supplement=1 增量补齐与海斗模式（构筑走 ARAMKit）跳过预热，避免重复触发 Data Dragon 超时。
			if !supplement && resolution.InternalMode != "hextech-aram" {
				provider.warmRecommendationAssets(ctx, metadata.Slug)
			}
			detail, err = provider.loadDetail(liveCtx, resolution.InternalMode, metadata.Slug, position, tier)
		}
	}
	if err != nil {
		http.Error(w, "推荐数据暂不可用", http.StatusBadGateway)
		return
	}
	diagnosticStage = "response-build"
	diagnosticResolvedPosition = strings.ToLower(strings.TrimSpace(position))
	diagnosticPositionSource = positionSource
	if spec.PositionMode == opggPositionRequired {
		a.recordPositionResolution(traceID, championID, requestedPosition, position, positionSource, detail.Positions)
	}
	a.recordChampionDataResolution(traceID, gameID, championID, queueID, resolution.InternalMode, position, positionSource, detail)
	if !recommendationModeHasTopPlayers(resolution) {
		detail.TopPlayers = nil
	}
	bundle := gameplayRecommendationsFromResolvedDetail(championID, strings.ToLower(position), detail, resolution)
	bundle.ArenaPending = detail.ArenaPending
	bundle.DetailsPending = detail.DetailsPending
	if resolution.InternalMode == "arena" {
		applyArenaRankingToRecommendation(&bundle, detail.ArenaRanking)
		bundle.ArenaTiming = a.arenaRecommendationTimingFor(championID, detail)
		bundle.ArenaTimingOriginMS = a.arenaRecommendationOrigin()
	}
	bundle.TraceID = traceID
	bundle.RecommendationKey = recommendationKey
	bundle.RequestedPosition = requestedPosition
	bundle.ResolvedPosition = strings.ToLower(position)
	bundle.PositionSource = positionSource
	bundle.QueueID = queueID
	bundle.MapID = mapID
	bundle.GameID = gameID
	bundle.GameMode = strings.ToUpper(strings.TrimSpace(query.Get("gameMode")))
	bundle.Tier = tier
	// R116-D P1-2/P1-3/P1-5：克制提示、协同提示与队伍画像缺口标签。
	// 上游请求数恒为 0（Anti-scope 第 1 条）；只在海斗模式产出，取不到就一个提示
	// 都不生成，绝不为「有内容」去按英雄扇出请求。
	diagnosticStage = "roster-insights"
	// ARAMKit has no matchup or teammate tables; these panels stay hidden.
	coreIn := len(detail.Build.CoreItems)
	bundle.Build.CoreOptions = capGameplayCoreOptions(bundle.Build.CoreOptions, resolution.InternalMode)
	a.recordDiagnostic(map[string]any{"event": "live_build_shape", "diagnostic_schema": 2, "trace_id": traceID, "recommendation_key": recommendationKey, "core_in": coreIn, "core_out": len(bundle.Build.CoreOptions)})
	a.recordDiagnostic(map[string]any{
		"event": "live_recommendations_response", "diagnostic_schema": 2, "trace_id": traceID, "recommendation_key": recommendationKey,
		"champion_id": championID, "queue_id": queueID, "map_id": mapID, "game_id": gameID, "game_mode": bundle.GameMode,
		"internal_mode": resolution.InternalMode, "tier": tier, "requested_position": requestedPosition,
		"resolved_position": bundle.ResolvedPosition, "position_source": positionSource, "build_position": strings.ToLower(strings.TrimSpace(bundle.Build.Position)),
		"build_options": recommendationBuildOrderDiagnostic(bundle.Build), "status": "success", "stage": "response", "duration_ms": time.Since(started).Milliseconds(),
	})
	diagnosticRecorded = true
	respondJSON(w, gameplayRecommendationsResponse{ChampionID: championID, Position: strings.ToLower(position), Recommendations: bundle})
}

func recommendationBuildOrderDiagnostic(build gameplayRecommendationBuild) map[string]any {
	options := func(rows []gameplayRecommendationOption) [][]int64 {
		out := make([][]int64, 0, len(rows))
		for _, row := range rows {
			out = append(out, append([]int64(nil), row.IDs...))
		}
		return out
	}
	return map[string]any{
		"starter": options(build.StarterOptions), "boots": options(build.BootOptions), "core": options(build.CoreOptions),
		"fourth": options(build.FourthOptions), "fifth": options(build.FifthOptions), "sixth": options(build.SixthOptions), "prism": options(build.PrismOptions),
	}
}

func (a *app) recordUnknownQueue(queueID int64, gameMode string, mapID int64) {
	if a == nil || queueID <= 0 {
		return
	}
	if _, known := supportedQueueDefinition(queueID); known {
		return
	}
	// 同时排除已在 extraQueueLabelsZH 中明确命名的已知队列（如训练模式 3140），避免误报 unknown_queue_observed。
	if label, known := extraQueueLabelsZH[queueID]; known && strings.TrimSpace(label) != "" {
		return
	}
	a.unknownQueueDiagnosticMu.Lock()
	if a.unknownQueueDiagnosticIDs == nil {
		a.unknownQueueDiagnosticIDs = make(map[int64]struct{})
	}
	if _, recorded := a.unknownQueueDiagnosticIDs[queueID]; recorded {
		a.unknownQueueDiagnosticMu.Unlock()
		return
	}
	if len(a.unknownQueueDiagnosticIDs) >= 128 {
		a.unknownQueueDiagnosticIDs = map[int64]struct{}{}
	}
	a.unknownQueueDiagnosticIDs[queueID] = struct{}{}
	a.unknownQueueDiagnosticMu.Unlock()
	a.recordDiagnostic(map[string]any{
		"event": "unknown_queue_observed", "queue_id": queueID,
		"game_mode": strings.ToUpper(strings.TrimSpace(gameMode)), "map_id": mapID,
	})
}

func (a *app) recordLiveRecommendationRejection(stage, raw string) {
	rawLength, firstCharacterClass := recommendationInputShape(raw)
	a.recordDiagnostic(map[string]any{
		"event": "live_recommendations_rejected", "stage": stage, "status": http.StatusBadRequest,
		"raw_length": rawLength, "raw_first_character_class": firstCharacterClass,
	})
}

func recommendationInputShape(value string) (int, string) {
	if value == "" {
		return 0, "empty"
	}
	class := "other"
	switch first := value[0]; {
	case first >= '0' && first <= '9':
		class = "digit"
	case first == '-':
		class = "minus"
	case first == '+':
		class = "plus"
	case first == ' ' || first == '\t' || first == '\r' || first == '\n':
		class = "whitespace"
	case first >= 'A' && first <= 'Z' || first >= 'a' && first <= 'z':
		class = "letter"
	}
	return len(value), class
}

func (a *app) recordPositionResolution(traceID string, championID int64, requested, resolved, source string, positions []championPositionOption) {
	candidates := make([]string, 0, len(positions))
	for _, option := range positions {
		candidate := strings.ToLower(strings.TrimSpace(option.Position))
		if _, ok := championPositionNames[candidate]; ok {
			candidates = append(candidates, candidate)
		}
	}
	a.recordDiagnostic(map[string]any{
		"event": "position_resolved", "diagnostic_schema": 2, "trace_id": traceID, "champion_id": championID, "requested": requested,
		"resolved": resolved, "source": source, "candidates": candidates,
	})
}

func (a *app) recordChampionDataResolution(traceID string, gameID, championID, queueID int64, mode, position, positionSource string, detail championDetailResponse) {
	if a == nil {
		return
	}
	key := fmt.Sprintf("%d:%d:%s:%s", queueID, championID, strings.ToLower(strings.TrimSpace(mode)), strings.ToLower(strings.TrimSpace(position)))
	if gameID > 0 {
		key = "game:" + strconv.FormatInt(gameID, 10)
	}
	a.championDataDiagnosticMu.Lock()
	if a.championDataDiagnosticKeys == nil {
		a.championDataDiagnosticKeys = make(map[string]struct{})
	}
	if _, recorded := a.championDataDiagnosticKeys[key]; recorded {
		a.championDataDiagnosticMu.Unlock()
		return
	}
	if len(a.championDataDiagnosticKeys) >= 128 {
		a.championDataDiagnosticKeys = make(map[string]struct{})
	}
	a.championDataDiagnosticKeys[key] = struct{}{}
	a.championDataDiagnosticMu.Unlock()
	a.recordDiagnostic(map[string]any{
		"event": "champion_data_resolved", "diagnostic_schema": 2, "trace_id": traceID, "champion_id": championID,
		"position": strings.ToLower(strings.TrimSpace(position)), "position_source": positionSource,
		"mode": strings.ToLower(strings.TrimSpace(mode)), "queue_id": queueID,
		"win_rate_present": detail.Stats.WinRate > 0,
		"counters_n":       len(detail.Counters.WeakAgainst) + len(detail.Counters.StrongAgainst),
		"runes_n":          len(detail.Runes),
	})
}

func (a *app) recordLiveRosterShape(response gameplayLiveResponse) {
	if a == nil {
		return
	}
	teamCounts := make(map[string]int)
	arenaGroupCounts := make(map[string]int)
	identities := make(map[string]struct{})
	duplicates := 0
	emptyRefs := 0
	withStats := 0
	for _, player := range response.Players {
		teamKey := strconv.FormatInt(player.TeamID, 10)
		teamCounts[teamKey]++
		if group := strings.TrimSpace(player.ArenaGroup); group != "" {
			arenaGroupCounts[group]++
		}
		identity := liveRosterDiagnosticIdentity(player)
		if identity != "" {
			if _, exists := identities[identity]; exists {
				duplicates++
			} else {
				identities[identity] = struct{}{}
			}
		} else {
			emptyRefs++
		}
		if player.Rank != nil || player.ModeStats.Games > 0 || len(player.RecentGames) > 0 {
			withStats++
		}
	}
	parts := []string{
		strconv.FormatInt(response.GameID, 10),
		strings.ToUpper(strings.TrimSpace(response.Phase)),
		strconv.FormatBool(response.DroppedStaleGameData),
		"with-stats:" + strconv.Itoa(withStats),
		"duplicates-dropped:" + strconv.Itoa(response.DuplicatesDropped),
		"empty-refs:" + strconv.Itoa(emptyRefs),
		"arena-source:" + response.ArenaGroupSource,
	}
	for _, player := range response.Players {
		identity := liveRosterDiagnosticIdentity(player)
		parts = append(parts, fmt.Sprintf("%d:%s:%d:%s", player.TeamID, identity, player.ChampionID, player.ArenaGroup))
	}
	fingerprint := sha256.Sum256([]byte(strings.Join(parts, "|")))
	key := "roster:" + hex.EncodeToString(fingerprint[:])
	a.liveRosterDiagnosticMu.Lock()
	if a.liveRosterDiagnosticKeys == nil {
		a.liveRosterDiagnosticKeys = make(map[string]struct{})
	}
	if len(a.liveRosterDiagnosticKeys) >= 512 {
		a.liveRosterDiagnosticKeys = make(map[string]struct{})
	}
	if _, recorded := a.liveRosterDiagnosticKeys[key]; recorded {
		a.liveRosterDiagnosticMu.Unlock()
		return
	}
	a.liveRosterDiagnosticKeys[key] = struct{}{}
	a.liveRosterDiagnosticMu.Unlock()
	a.recordDiagnostic(map[string]any{
		"event": "live_roster_shape", "game_id": response.GameID, "phase": response.Phase,
		"players": len(response.Players), "raw_count": response.RawCount, "with_stats": withStats, "team_counts": teamCounts,
		"arena_grouped": response.ArenaGrouped, "arena_group_source": response.ArenaGroupSource, "arena_group_counts": arenaGroupCounts,
		"duplicate_player_refs": duplicates, "duplicates_dropped": response.DuplicatesDropped, "empty_ref_count": emptyRefs, "merge_appended": response.MergeAppended,
		"dropped_stale_gamedata": response.DroppedStaleGameData,
		"fingerprint":            hex.EncodeToString(fingerprint[:8]),
	})
}

func (a *app) clearLivePositionSnapshot() {
	if a == nil {
		return
	}
	a.livePositionMu.Lock()
	a.livePositionGameID = 0
	a.livePositionByRef = nil
	a.livePositionMu.Unlock()
}

func (a *app) clearLiveAutofillSnapshot() {
	if a == nil {
		return
	}
	a.liveAutofillMu.Lock()
	a.liveAutofillGameID = 0
	a.liveAutofillByRef = nil
	a.liveAutofillMu.Unlock()
}

func (a *app) rememberLiveAutofillSnapshot(gameID int64, players []gameplayLivePlayer) {
	if a == nil {
		return
	}
	if gameID <= 0 {
		a.clearLiveAutofillSnapshot()
		return
	}
	next := make(map[string]bool)
	for _, player := range players {
		// Only renderer-safe session aliases from our own champ-select team are retained.
		if player.Autofill && strings.HasPrefix(player.PlayerRef, "player_") {
			next[player.PlayerRef] = true
		}
	}
	a.liveAutofillMu.Lock()
	a.liveAutofillGameID = gameID
	a.liveAutofillByRef = next
	a.liveAutofillMu.Unlock()
}

func (a *app) applyLiveAutofillSnapshot(gameID int64, players []gameplayLivePlayer) {
	if a == nil {
		return
	}
	a.liveAutofillMu.Lock()
	if gameID <= 0 || a.liveAutofillGameID != gameID {
		a.liveAutofillGameID = 0
		a.liveAutofillByRef = nil
		a.liveAutofillMu.Unlock()
		return
	}
	refs := make(map[string]bool, len(a.liveAutofillByRef))
	for ref := range a.liveAutofillByRef {
		refs[ref] = true
	}
	a.liveAutofillMu.Unlock()
	for index := range players {
		players[index].Autofill = refs[players[index].PlayerRef]
	}
}

func (a *app) recordChampSelectAutofillShape(gameID int64, session lcuChampSelectSession) {
	if a == nil {
		return
	}
	allyTrue, enemyTrue, enemyPosition := 0, 0, 0
	for _, player := range session.MyTeam {
		if player.IsAutofilled {
			allyTrue++
		}
	}
	for _, player := range session.TheirTeam {
		if player.IsAutofilled {
			enemyTrue++
		}
		if strings.TrimSpace(player.AssignedPosition) != "" {
			enemyPosition++
		}
	}
	key := fmt.Sprintf("%d:%d:%d:%d:%d", gameID, len(session.MyTeam), allyTrue, enemyTrue, enemyPosition)
	if !claimBoundedDiagnosticKey(&a.liveAutofillDiagnosticMu, &a.liveAutofillDiagnosticKeys, key, lcuSessionShapeDiagnosticLimit) {
		return
	}
	a.recordDiagnostic(map[string]any{
		"event": "champ_select_autofill_shape", "ally_count": len(session.MyTeam),
		"ally_autofilled_count": allyTrue, "enemy_autofilled_count": enemyTrue,
		"enemy_assigned_position_count": enemyPosition,
	})
}

func (a *app) rememberLivePositionSnapshot(gameID int64, players []gameplayLivePlayer) {
	if a == nil || gameID <= 0 {
		return
	}
	next := make(map[string]string)
	for _, player := range players {
		key := strings.TrimSpace(player.PlayerRef)
		position := normalizePosition(player.Position, "")
		// Snapshot keys are renderer-safe aliases, never upstream identity values.
		if strings.HasPrefix(key, "player_") && position != "" {
			next[key] = position
		}
	}
	a.livePositionMu.Lock()
	if a.livePositionGameID != 0 && a.livePositionGameID != gameID {
		a.livePositionByRef = nil
	}
	a.livePositionGameID = gameID
	a.livePositionByRef = next
	a.livePositionMu.Unlock()
}

type livePositionSnapshotStats struct {
	GameID       int64
	Size         int
	AppliedCount int
}

func (a *app) livePositionSnapshotStats() livePositionSnapshotStats {
	if a == nil {
		return livePositionSnapshotStats{}
	}
	a.livePositionMu.Lock()
	defer a.livePositionMu.Unlock()
	return livePositionSnapshotStats{GameID: a.livePositionGameID, Size: len(a.livePositionByRef)}
}

func (a *app) applyLivePositionSnapshot(gameID int64, players []gameplayLivePlayer) livePositionSnapshotStats {
	if a == nil || gameID <= 0 {
		return livePositionSnapshotStats{}
	}
	a.livePositionMu.Lock()
	stats := livePositionSnapshotStats{GameID: a.livePositionGameID, Size: len(a.livePositionByRef)}
	if a.livePositionGameID != gameID {
		a.livePositionGameID = 0
		a.livePositionByRef = nil
		a.livePositionMu.Unlock()
		return stats
	}
	positions := make(map[string]string, len(a.livePositionByRef))
	for key, position := range a.livePositionByRef {
		positions[key] = position
	}
	a.livePositionMu.Unlock()
	for index := range players {
		if position := positions[players[index].PlayerRef]; position != "" {
			players[index].Position = position
			players[index].positionSource = "snapshot"
			stats.AppliedCount++
		}
	}
	return stats
}

func livePositionShapeDiagnostic(response gameplayLiveResponse, session lcuGameflowSession, champSelect lcuChampSelectSession, current Summoner, snapshot livePositionSnapshotStats) map[string]any {
	selectedPositions := map[string]int{}
	selectedRoles := map[string]int{}
	assignedPositions := map[string]int{}
	normalizedPositions := map[string]int{}
	selfSelected := ""
	selfAssigned := ""
	countSelected := func(player lcuLivePlayer) {
		position := strings.ToUpper(strings.TrimSpace(player.SelectedPosition))
		role := strings.ToUpper(strings.TrimSpace(player.SelectedRole))
		selectedPositions[position]++
		selectedRoles[role]++
		if selfSelected == "" && strings.TrimSpace(current.PUUID) != "" && player.PUUID == current.PUUID {
			selfSelected = position
		}
	}
	for _, player := range session.GameData.TeamOne {
		countSelected(player)
	}
	if !isArenaQueue(response.QueueID, response.GameMode) {
		for _, player := range session.GameData.TeamTwo {
			countSelected(player)
		}
	}
	for _, player := range champSelect.MyTeam {
		position := strings.ToUpper(strings.TrimSpace(player.AssignedPosition))
		assignedPositions[position]++
		isSelf := champSelect.LocalPlayerCellID != nil && player.CellID != nil && *champSelect.LocalPlayerCellID == *player.CellID
		if !isSelf && strings.TrimSpace(current.PUUID) != "" {
			isSelf = player.PUUID == current.PUUID
		}
		if isSelf {
			selfAssigned = position
		}
	}
	smiteCount := 0
	for _, player := range response.Players {
		normalizedPositions[normalizePosition(player.Position, "")]++
		if player.Spell1ID == 11 || player.Spell2ID == 11 {
			smiteCount++
		}
	}
	positionSources, duplicatePositions := liveFinalPositionShape(response.Players)
	positionSwapKeys := map[string]struct{}{}
	for _, swap := range champSelect.PositionSwaps {
		for key := range swap {
			positionSwapKeys[key] = struct{}{}
		}
	}
	keys := make([]string, 0, len(positionSwapKeys))
	for key := range positionSwapKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return map[string]any{
		"event": "live_position_shape", "phase": response.Phase, "queue_id": response.QueueID,
		"game_mode": response.GameMode, "game_id": response.GameID,
		"selected_position_counts": selectedPositions, "selected_role_counts": selectedRoles,
		"assigned_position_counts": assignedPositions, "normalized_position_counts": normalizedPositions,
		"position_source_counts": positionSources, "team_duplicate_positions": duplicatePositions,
		"smite_count": smiteCount, "self_selected_position": selfSelected, "self_assigned_position": selfAssigned,
		"position_swaps_length": len(champSelect.PositionSwaps), "position_swaps_element_keys": keys,
		"snapshot_game_id": snapshot.GameID, "snapshot_size": snapshot.Size, "snapshot_applied_count": snapshot.AppliedCount,
	}
}

const lcuSessionShapeDiagnosticLimit = 128

func claimBoundedDiagnosticKey(mu *sync.Mutex, keys *map[string]struct{}, key string, limit int) bool {
	mu.Lock()
	defer mu.Unlock()
	if *keys == nil {
		*keys = make(map[string]struct{})
	}
	if _, recorded := (*keys)[key]; recorded {
		return false
	}
	if len(*keys) >= limit {
		*keys = make(map[string]struct{})
	}
	(*keys)[key] = struct{}{}
	return true
}

func lcuSessionShapeDiagnosticKey(phase, gameMode string, queueID int64) string {
	return strings.ToUpper(strings.TrimSpace(phase)) + ":" + strings.ToUpper(strings.TrimSpace(gameMode)) + ":" + strconv.FormatInt(queueID, 10)
}

type liveClientArenaGrouping struct {
	Field             string
	ByIdentity        map[string]string
	NameByGroup       map[string]string
	IdentifiedPlayers int
}

// liveClientItem 是 /liveclientdata/playerlist 里 items[] 的一个元素
// （R116-D P1-4 阶段一）。
//
// 斗魂（CHERRY）在 R90 的 63 次 200 采样里恒定给出 19 个顶层键，其中含 items；
// 海斗（KIWI / ARAM_MAYHEM）下这个字段是否存在、元素结构是否一致，
// 海斗下尚无真实观测，不能把斗魂的字段形状视为已确认。
// 所以这里的解析对键名大小写宽松（itemID / itemId / itemid 都认），任何一项缺失
// 都按零值处理，元素不是对象就整条跳过并计数，绝不 panic、绝不猜字段。
// 观测到的真实键名会原样进 live_client_items_parsed 事件，真机日志一到就能判读。
type liveClientItem struct {
	ItemID     int  `json:"itemID"`
	Slot       int  `json:"slot"`
	Count      int  `json:"count"`
	CanUse     bool `json:"canUse"`
	Consumable bool `json:"consumable"`
}

type liveClientSnapshot struct {
	Grouping           liveClientArenaGrouping
	OrderedIdentities  [][]string
	RosterPlayers      []liveClientRosterPlayer
	PositionByIdentity map[string]string
	// R116-D P1-4 阶段一：每个身份键 → 该玩家已出装备。
	// 身份匹配复用 liveClientEntryIdentityKeys，与 PositionByIdentity 同一套。
	// 只有 entry 里确实存在 items 键时才写入（空数组也写，代表「字段在、还没出装」），
	// 这样调用方能区分「items 键不存在」与「存在但为空」。
	// ⚠️ 阶段一只喂诊断事件 live_client_items_parsed，生产 UI 不消费任何内容。
	ItemsByIdentity map[string][]liveClientItem
	// items[] 元素上实际观测到的键名（排序去重的并集），用于判读海斗的元素结构
	// 是否与斗魂的 itemID/slot/count/canUse/consumable 一致。
	ItemElementKeys []string
	// ItemElementsSeen / ItemElementsSkipped 是容错计数：跳过的元素（不是对象、
	// itemID 不是数字）必须能在诊断里看到，否则「解析成功但全是 0」这种退化
	// 和「上游没给字段」在日志里长得一模一样。
	ItemElementsSeen    int
	ItemElementsSkipped int
}

type liveClientRosterPlayer struct {
	GameName string
	TagLine  string
	// SummonerName 记录 2999 playerlist 中的显示名，供训练模式与自定义电脑名称展示。
	SummonerName string
	Team         string
	Position     string
	ChampionName string
	// RawChampionName 记录 2999 playerlist 的原始英雄键（如 game_character_displayname_Varus）。
	RawChampionName string
	// Spell1ID 与 Spell2ID 记录由 2999 summonerSpells 解析得到的召唤师技能 ID。
	Spell1ID int64
	Spell2ID int64
	IsBot    bool
}

type liveClientProbeState struct {
	GameID        int64
	Snapshot      liveClientSnapshot
	MascotMapping bool
	Diagnostic    *liveClientProbeDiagnostic
	Succeeded     bool
	InFlight      bool
	Attempt       int
	FirstAttempt  time.Time
	LastAttempt   time.Time
}

type liveClientPlayerListShape struct {
	PlayerCount          int
	ElementKeys          []string
	TeamValues           map[string]int
	SubteamValues        map[string]map[string]int
	PositionValues       map[string]int
	PositionMatchedCount int
	PositionMatchSources map[string]int
	GroupField           string
	Grouped              bool
}

type liveClientProbeDiagnostic struct {
	Status  int
	Shape   liveClientPlayerListShape
	Result  string
	Attempt int
	Phase   string
}

func (a *app) loadLiveClientPlayerList(ctx context.Context) ([]byte, int, error) {
	if a != nil && a.liveClientPlayerList != nil {
		return a.liveClientPlayerList(ctx)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, liveClientPlayerListURL, nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := liveClientDataHTTPClient.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, response.StatusCode, fmt.Errorf("live client player list returned HTTP %d", response.StatusCode)
	}
	data, err := readLimited(response.Body, 4*1024*1024)
	if err != nil {
		return nil, response.StatusCode, err
	}
	return data, response.StatusCode, nil
}

func liveClientMapValue(entry map[string]any, name string) (any, bool) {
	for key, value := range entry {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			return value, true
		}
	}
	return nil, false
}

func liveClientDistributionValue(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		value := strings.TrimSpace(typed)
		if value == "" || len(value) > 64 {
			return "", false
		}
		return value, true
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return "", false
		}
		if typed == math.Trunc(typed) {
			return strconv.FormatInt(int64(typed), 10), true
		}
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}

func liveClientFieldDistribution(entries []map[string]any, field string) map[string]int {
	distribution := make(map[string]int)
	for _, entry := range entries {
		value, exists := liveClientMapValue(entry, field)
		if !exists {
			continue
		}
		if normalized, ok := liveClientDistributionValue(value); ok {
			distribution[normalized]++
		}
	}
	if len(distribution) == 0 {
		return nil
	}
	return distribution
}

func normalizeLiveClientPlayerName(value string) []string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return nil
	}
	keys := []string{value}
	if base, _, found := strings.Cut(value, "#"); found && strings.TrimSpace(base) != "" {
		keys = append(keys, strings.TrimSpace(base))
	}
	return keys
}

func liveClientEntryIdentityKeys(entry map[string]any) []string {
	set := make(map[string]struct{})
	for _, field := range []string{"summonerName", "riotId", "displayName"} {
		if value, exists := liveClientMapValue(entry, field); exists {
			if text, ok := value.(string); ok {
				for _, key := range normalizeLiveClientPlayerName(text) {
					set[key] = struct{}{}
				}
			}
		}
	}
	gameNameValue, _ := liveClientMapValue(entry, "gameName")
	tagLineValue, _ := liveClientMapValue(entry, "tagLine")
	gameName, _ := gameNameValue.(string)
	tagLine, _ := tagLineValue.(string)
	for _, key := range normalizeLiveClientPlayerName(gameName) {
		set[key] = struct{}{}
	}
	if strings.TrimSpace(gameName) != "" && strings.TrimSpace(tagLine) != "" {
		for _, key := range normalizeLiveClientPlayerName(gameName + "#" + tagLine) {
			set[key] = struct{}{}
		}
	}
	riotGameNameValue, _ := liveClientMapValue(entry, "riotIdGameName")
	riotTagLineValue, _ := liveClientMapValue(entry, "riotIdTagLine")
	riotGameName, _ := riotGameNameValue.(string)
	riotTagLine, _ := riotTagLineValue.(string)
	for _, key := range normalizeLiveClientPlayerName(riotGameName) {
		set[key] = struct{}{}
	}
	if strings.TrimSpace(riotGameName) != "" && strings.TrimSpace(riotTagLine) != "" {
		for _, key := range normalizeLiveClientPlayerName(riotGameName + "#" + riotTagLine) {
			set[key] = struct{}{}
		}
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

// parseLiveClientItems 宽松解析一个玩家对象里的 items 字段（R116-D P1-4 阶段一）。
//
// 返回值：
//   - items：解析成功的装备，按上游给的顺序原样保留（不重排，重排就是编造顺序）；
//   - elementKeys：items[] 元素上实际观测到的键名并集（原样大小写，供真机判读）；
//   - seen / skipped：元素总数与被跳过的元素数；
//   - present：entry 里到底有没有 items 这个键。
//
// 容错要求（工单 P1-4 阶段一）：items 缺失 / 不是数组 / 元素不是对象 / itemID 不是
// 数字，全部安全跳过并计入 skipped，绝不 panic。海斗下的真实形状未经实测，所以
// 键名一律走 liveClientMapValue 的大小写无关匹配（itemID / itemId / itemid 都认），
// 数字同时接受 JSON number 与数字字符串（上游在别处确实把 ID 写成字符串，
func parseLiveClientItems(entry map[string]any) (items []liveClientItem, elementKeys []string, seen, skipped int, present bool) {
	if len(entry) == 0 {
		return nil, nil, 0, 0, false
	}
	raw, exists := liveClientMapValue(entry, "items")
	if !exists {
		return nil, nil, 0, 0, false
	}
	// items 存在但不是数组（null / 对象 / 字符串）：present 仍然为 true，
	// 因为「字段在、形状不对」正是真机要判读的信息，seen=0 + skipped=0 +
	// elementKeys 为空就足够说明问题，不需要再造一个错误码。
	array, ok := raw.([]any)
	if !ok {
		return nil, nil, 0, 0, true
	}
	keySet := make(map[string]struct{})
	for _, element := range array {
		seen++
		object, ok := element.(map[string]any)
		if !ok {
			skipped++
			continue
		}
		for key := range object {
			if trimmed := strings.TrimSpace(key); trimmed != "" {
				keySet[trimmed] = struct{}{}
			}
		}
		itemID, idOK := liveClientItemInt(object, "itemID")
		if !idOK || itemID <= 0 {
			// 没有可用 itemID 的元素对下游毫无意义（既不能比对 trio，也不能显示），
			// 但它确实存在过 → 计入 skipped，让诊断能看出「元素在、ID 读不出来」。
			skipped++
			continue
		}
		slot, _ := liveClientItemInt(object, "slot")
		count, _ := liveClientItemInt(object, "count")
		if count <= 0 {
			count = 1
		}
		canUse, _ := liveClientItemBool(object, "canUse")
		consumable, _ := liveClientItemBool(object, "consumable")
		items = append(items, liveClientItem{ItemID: itemID, Slot: slot, Count: count, CanUse: canUse, Consumable: consumable})
	}
	if len(keySet) > 0 {
		elementKeys = make([]string, 0, len(keySet))
		for key := range keySet {
			elementKeys = append(elementKeys, key)
		}
		sort.Strings(elementKeys)
	}
	return items, elementKeys, seen, skipped, true
}

// liveClientItemInt 大小写无关地取一个整数字段。JSON number 与数字字符串都接受；
// 取不到或不是整数返回 ok=false，调用方自己决定是跳过还是按零值处理。
func liveClientItemInt(object map[string]any, name string) (int, bool) {
	value, exists := liveClientMapValue(object, name)
	if !exists {
		return 0, false
	}
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || typed != math.Trunc(typed) {
			return 0, false
		}
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// liveClientItemBool 大小写无关地取一个布尔字段，同时接受 "true"/"false" 字符串。
func liveClientItemBool(object map[string]any, name string) (bool, bool) {
	value, exists := liveClientMapValue(object, name)
	if !exists {
		return false, false
	}
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
		if err != nil {
			return false, false
		}
		return parsed, true
	default:
		return false, false
	}
}

func parseLiveClientPlayerList(raw []byte, sizes ...int) (liveClientSnapshot, liveClientPlayerListShape, error) {
	squadSize := 3
	if len(sizes) > 0 {
		squadSize = sizes[0]
	}
	var rawEntries []json.RawMessage
	if err := json.Unmarshal(raw, &rawEntries); err != nil {
		return liveClientSnapshot{}, liveClientPlayerListShape{}, err
	}
	entries := make([]map[string]any, 0, len(rawEntries))
	subteamFieldSet := make(map[string]struct{})
	for _, rawEntry := range rawEntries {
		var entry map[string]any
		if err := json.Unmarshal(rawEntry, &entry); err != nil {
			return liveClientSnapshot{}, liveClientPlayerListShape{}, err
		}
		entries = append(entries, entry)
		for key := range entry {
			if strings.Contains(strings.ToLower(key), "subteam") {
				subteamFieldSet[key] = struct{}{}
			}
		}
	}
	shape := liveClientPlayerListShape{
		PlayerCount:    len(entries),
		ElementKeys:    diagnosticKeyUnion(rawEntries),
		TeamValues:     liveClientFieldDistribution(entries, "team"),
		PositionValues: make(map[string]int),
	}
	snapshot := liveClientSnapshot{PositionByIdentity: make(map[string]string), ItemsByIdentity: make(map[string][]liveClientItem)}
	itemElementKeySet := make(map[string]struct{})
	for _, entry := range entries {
		identities := liveClientEntryIdentityKeys(entry)
		snapshot.OrderedIdentities = append(snapshot.OrderedIdentities, identities)
		rosterPlayer := liveClientRosterPlayer{}
		rosterPlayer.GameName, _ = liveClientMapValueString(entry, "riotIdGameName")
		rosterPlayer.TagLine, _ = liveClientMapValueString(entry, "riotIdTagLine")
		if rosterPlayer.GameName == "" || rosterPlayer.TagLine == "" {
			if riotID, ok := liveClientMapValueString(entry, "riotId"); ok {
				if gameName, tagLine, found := strings.Cut(riotID, "#"); found && strings.TrimSpace(gameName) != "" && strings.TrimSpace(tagLine) != "" {
					rosterPlayer.GameName, rosterPlayer.TagLine = strings.TrimSpace(gameName), strings.TrimSpace(tagLine)
				}
			}
		}
		rosterPlayer.SummonerName, _ = liveClientMapValueString(entry, "summonerName")
		rosterPlayer.Team, _ = liveClientMapValueString(entry, "team")
		rosterPlayer.ChampionName, _ = liveClientMapValueString(entry, "championName")
		rosterPlayer.RawChampionName, _ = liveClientMapValueString(entry, "rawChampionName")
		rosterPlayer.Spell1ID, rosterPlayer.Spell2ID = parse_live_client_summoner_spell_ids(entry)
		rosterPlayer.IsBot, _ = liveClientItemBool(entry, "isBot")
		snapshot.RosterPlayers = append(snapshot.RosterPlayers, rosterPlayer)
		// R116-D P1-4 阶段一：读 items。必须放在 position 的 continue 之前——
		// 夹具中的 position 恒为 "OTHER"（斗魂实测基线为 position_values:{"OTHER":18}），
		// normalizePosition 会把它
		// 归一成空串，放在后面就等于永远解析不到。
		if items, elementKeys, seen, skipped, present := parseLiveClientItems(entry); present {
			snapshot.ItemElementsSeen += seen
			snapshot.ItemElementsSkipped += skipped
			for _, key := range elementKeys {
				itemElementKeySet[key] = struct{}{}
			}
			if len(identities) > 0 {
				// 空数组也写：代表「items 键在、这名玩家还没出装」，与「键不存在」
				// 是两回事，诊断事件要靠这个区别判读海斗形状。
				for _, identity := range identities {
					snapshot.ItemsByIdentity[identity] = items
				}
			}
		}
		value, _ := liveClientMapValue(entry, "position")
		position, _ := value.(string)
		position = normalizePosition(position, "")
		snapshot.RosterPlayers[len(snapshot.RosterPlayers)-1].Position = position
		shape.PositionValues[position]++
		if position == "" {
			continue
		}
		for _, identity := range identities {
			snapshot.PositionByIdentity[identity] = position
		}
	}
	if len(itemElementKeySet) > 0 {
		snapshot.ItemElementKeys = make([]string, 0, len(itemElementKeySet))
		for key := range itemElementKeySet {
			snapshot.ItemElementKeys = append(snapshot.ItemElementKeys, key)
		}
		sort.Strings(snapshot.ItemElementKeys)
	}
	if len(snapshot.ItemsByIdentity) == 0 {
		snapshot.ItemsByIdentity = nil
	}
	if len(shape.PositionValues) == 0 {
		shape.PositionValues = nil
	}
	subteamFields := make([]string, 0, len(subteamFieldSet))
	for field := range subteamFieldSet {
		subteamFields = append(subteamFields, field)
	}
	sort.Strings(subteamFields)
	if len(subteamFields) > 0 {
		shape.SubteamValues = make(map[string]map[string]int, len(subteamFields))
		for _, field := range subteamFields {
			shape.SubteamValues[field] = liveClientFieldDistribution(entries, field)
		}
	}
	groupField := ""
	for _, field := range subteamFields {
		if !strings.EqualFold(field, "subteamId") && !strings.EqualFold(field, "playerSubteamId") {
			continue
		}
		if liveClientArenaDistribution(shape.SubteamValues[field], len(entries), squadSize) {
			groupField = field
			break
		}
	}
	if groupField == "" {
		return snapshot, shape, nil
	}
	grouping := liveClientArenaGrouping{Field: groupField, ByIdentity: make(map[string]string), NameByGroup: make(map[string]string)}
	conflictingNames := make(map[string]bool)
	for _, entry := range entries {
		value, _ := liveClientMapValue(entry, groupField)
		group, ok := liveClientDistributionValue(value)
		if !ok {
			return snapshot, shape, nil
		}
		identities := liveClientEntryIdentityKeys(entry)
		if len(identities) == 0 {
			return snapshot, shape, nil
		}
		grouping.IdentifiedPlayers++
		for _, identity := range identities {
			grouping.ByIdentity[identity] = group
		}
		for _, field := range []string{"subteamName", "teamName"} {
			rawName, exists := liveClientMapValue(entry, field)
			name, _ := rawName.(string)
			name = strings.TrimSpace(name)
			if !exists || name == "" || len([]rune(name)) > 64 || conflictingNames[group] {
				continue
			}
			if previous := grouping.NameByGroup[group]; previous != "" && previous != name {
				delete(grouping.NameByGroup, group)
				conflictingNames[group] = true
			} else {
				grouping.NameByGroup[group] = name
			}
			break
		}
	}
	shape.GroupField = groupField
	shape.Grouped = grouping.IdentifiedPlayers == len(entries) && len(grouping.ByIdentity) > 0
	if !shape.Grouped {
		return snapshot, shape, nil
	}
	snapshot.Grouping = grouping
	return snapshot, shape, nil
}

func (a *app) recordLiveClientPlayerListShape(gameID int64, status int, shape liveClientPlayerListShape, result string, attempt int, phase string) {
	if a == nil {
		return
	}
	result = strings.ToLower(strings.TrimSpace(result))
	key := "game:" + strconv.FormatInt(gameID, 10) + ":" + result
	if !claimBoundedDiagnosticKey(&a.liveClientPlayerListDiagnosticMu, &a.liveClientPlayerListDiagnosticKeys, key, lcuSessionShapeDiagnosticLimit) {
		return
	}
	a.recordDiagnostic(map[string]any{
		"event": "live_client_playerlist_shape", "result": result,
		"attempt": attempt, "phase": phase,
		"http_status": status, "player_count": shape.PlayerCount, "element_keys": shape.ElementKeys,
		"team_values": liveClientDiagnosticDistribution(shape.TeamValues), "subteam_field_values": liveClientDiagnosticNestedDistribution(shape.SubteamValues),
		"position_values": liveClientDiagnosticDistribution(shape.PositionValues), "position_matched_count": shape.PositionMatchedCount,
		"position_match_source_counts": liveClientPositionMatchSourceCounts(shape.PositionMatchSources),
		"group_field":                  shape.GroupField, "grouped": shape.Grouped,
	})
}

// recordLiveClientItemsParsed 是 R116-D P1-4 阶段一的唯一产出：一条纯诊断事件，
// 生产 UI 上不展示任何内容（工单 P1-4 阶段一第 2 条）。
//
// 用途：海斗（KIWI / ARAM_MAYHEM）的 /liveclientdata/playerlist 里 items 字段
// 是否存在、元素结构是否与斗魂一致，尚无真实海斗观测。这条事件把本人（self）识别到的 items 长度、itemID 集合、
// 以及所有玩家 items[] 元素上实际观测到的键名一并落盘，真机日志一到就能直接判读，
// 不需要再改代码重跑。
//
// 去重键是 game:<gameID>:<items 指纹>：出装每变一次就记一条，同一套装备的 20 秒
// 轮询不会刷屏。复用既有的 liveClientPlayerListDiagnostic* 有界 map（上限
// lcuSessionShapeDiagnosticLimit=128，超出整体重置），键前缀 "items:" 与
// recordLiveClientPlayerListShape 的 "game:" 不冲突——这样不必给 app 结构体加新
// 字段（main.go 不在本工单允许改动范围内）。
func (a *app) recordLiveClientItemsParsed(gameID int64, phase string, snapshot liveClientSnapshot, selfMatched bool, identitySource string, items []liveClientItem) {
	if a == nil {
		return
	}
	itemIDs := make([]int, 0, len(items))
	for _, item := range items {
		if item.ItemID > 0 {
			itemIDs = append(itemIDs, item.ItemID)
		}
	}
	sort.Ints(itemIDs)
	idTexts := make([]string, 0, len(itemIDs))
	for _, id := range itemIDs {
		idTexts = append(idTexts, strconv.Itoa(id))
	}
	fingerprint := strconv.Itoa(len(items)) + "|" + strings.Join(idTexts, ",")
	key := "items:" + strconv.FormatInt(gameID, 10) + ":" + fingerprint
	if !claimBoundedDiagnosticKey(&a.liveClientPlayerListDiagnosticMu, &a.liveClientPlayerListDiagnosticKeys, key, lcuSessionShapeDiagnosticLimit) {
		return
	}
	a.recordDiagnostic(map[string]any{
		"event": "live_client_items_parsed", "diagnostic_schema": 1,
		"game_id": gameID, "phase": phase,
		// ui_visible 恒为 false：阶段一只开解析能力，不向用户展示任何基于
		// 未实测形状的内容（Anti-scope 第 3 条）。
		"ui_visible":   false,
		"self_matched": selfMatched, "identity_source": identitySource,
		"self_item_count": len(items), "self_item_ids": itemIDs,
		// item_element_keys 是判据二的主体证据之一：与斗魂基线的
		// itemID/slot/count/canUse/consumable 逐项对比即可判定结构是否一致。
		"item_element_keys":     snapshot.ItemElementKeys,
		"item_elements_seen":    snapshot.ItemElementsSeen,
		"item_elements_skipped": snapshot.ItemElementsSkipped,
		"identities_with_items": len(snapshot.ItemsByIdentity),
		"player_count":          len(snapshot.OrderedIdentities),
	})
}

func liveClientPositionMatchSourceCounts(counts map[string]int) map[string]int {
	return map[string]int{
		"summonerName": counts["summonerName"],
		"riotId":       counts["riotId"],
	}
}

func cloneLiveClientArenaGrouping(grouping liveClientArenaGrouping) liveClientArenaGrouping {
	return liveClientArenaGrouping{Field: grouping.Field, ByIdentity: maps.Clone(grouping.ByIdentity), NameByGroup: maps.Clone(grouping.NameByGroup), IdentifiedPlayers: grouping.IdentifiedPlayers}
}

func cloneLiveClientSnapshot(snapshot liveClientSnapshot) liveClientSnapshot {
	cloned := liveClientSnapshot{Grouping: cloneLiveClientArenaGrouping(snapshot.Grouping), PositionByIdentity: maps.Clone(snapshot.PositionByIdentity)}
	cloned.RosterPlayers = append([]liveClientRosterPlayer(nil), snapshot.RosterPlayers...)
	for _, keys := range snapshot.OrderedIdentities {
		cloned.OrderedIdentities = append(cloned.OrderedIdentities, append([]string(nil), keys...))
	}
	// R116-D P1-4 阶段一：ItemsByIdentity 必须逐条深拷贝。
	// maps.Clone 只做浅拷贝，多个身份键会共享同一个底层数组；快照既被
	// liveClientProbeState 持有、又被 cloneLiveClientSnapshot 交给调用方 goroutine
	// 读取，共享底层数组就是跨 goroutine 的数据竞争（-race 会直接报）。
	if len(snapshot.ItemsByIdentity) > 0 {
		cloned.ItemsByIdentity = make(map[string][]liveClientItem, len(snapshot.ItemsByIdentity))
		for identity, items := range snapshot.ItemsByIdentity {
			cloned.ItemsByIdentity[identity] = append([]liveClientItem(nil), items...)
		}
	}
	cloned.ItemElementKeys = append([]string(nil), snapshot.ItemElementKeys...)
	cloned.ItemElementsSeen = snapshot.ItemElementsSeen
	cloned.ItemElementsSkipped = snapshot.ItemElementsSkipped
	return cloned
}

func (a *app) liveClientPlayerListTime() time.Time {
	if a != nil && a.liveClientPlayerListNow != nil {
		return a.liveClientPlayerListNow()
	}
	return time.Now()
}

func (a *app) clearLiveClientProbe() {
	if a == nil {
		return
	}
	a.liveClientProbeMu.Lock()
	a.liveClientProbe = liveClientProbeState{}
	a.liveClientProbeMu.Unlock()
}

func (a *app) liveClientSnapshotForGame(ctx context.Context, gameID int64, phase string, expectedArenaPlayers int, queues ...int64) (liveClientSnapshot, bool) {
	allow_bot_roster := len(queues) > 0 && (queues[0] == 3140 || queues[0] == 3130)
	return a.live_client_snapshot_for_game_with_options(ctx, gameID, phase, expectedArenaPlayers, queues, allow_bot_roster, 0)
}

// live_client_snapshot_for_game_with_options 按对局模式执行 2999 playerlist 探测与缓存。
// 在保持排位/匹配/斗魂原有 usable 判定不变的前提下，允许训练模式与自定义房间在人数超过 LCU 原始名单或含电脑条目时放行快照。
func (a *app) live_client_snapshot_for_game_with_options(ctx context.Context, gameID int64, phase string, expectedArenaPlayers int, queues []int64, allow_bot_roster bool, raw_player_count int) (liveClientSnapshot, bool) {
	if a == nil {
		return liveClientSnapshot{}, false
	}
	now := a.liveClientPlayerListTime()
	a.liveClientProbeMu.Lock()
	if a.liveClientProbe.GameID != gameID {
		a.liveClientProbe = liveClientProbeState{GameID: gameID}
	}
	if a.liveClientProbe.Succeeded {
		snapshot := cloneLiveClientSnapshot(a.liveClientProbe.Snapshot)
		mascotMapping := a.liveClientProbe.MascotMapping
		a.liveClientProbeMu.Unlock()
		return snapshot, mascotMapping
	}
	if a.liveClientProbe.InFlight || (!a.liveClientProbe.LastAttempt.IsZero() && now.Sub(a.liveClientProbe.LastAttempt) < liveClientRetryDelay) {
		a.liveClientProbeMu.Unlock()
		return liveClientSnapshot{}, false
	}
	a.liveClientProbe.InFlight = true
	if a.liveClientProbe.FirstAttempt.IsZero() {
		a.liveClientProbe.FirstAttempt = now
	}
	a.liveClientProbe.Attempt++
	a.liveClientProbe.LastAttempt = now
	attempt := a.liveClientProbe.Attempt
	firstAttempt := a.liveClientProbe.FirstAttempt
	a.liveClientProbeMu.Unlock()

	raw, status, fetchErr := a.loadLiveClientPlayerList(ctx)
	var snapshot liveClientSnapshot
	var shape liveClientPlayerListShape
	var parseErr error
	if fetchErr == nil {
		squadSize := 3
		if len(queues) > 0 && expectedArenaPlayers > 0 {
			squadSize = arenaSquadSize(queues[0])
		}
		snapshot, shape, parseErr = parseLiveClientPlayerList(raw, squadSize)
	}
	result := "grouped"
	if fetchErr != nil {
		result = "unavailable"
	} else if parseErr != nil {
		result = "invalid"
	} else if !shape.Grouped {
		result = "ungrouped"
	}
	usable := shape.Grouped || len(snapshot.PositionByIdentity) > 0
	if len(queues) > 0 && liveTenPlayerRosterQueue(queues[0]) {
		// ARAM positions are OTHER, so identity-based position keys can be absent
		// even when its playerlist is complete. Keep probing until all ten arrive.
		usable = shape.PlayerCount == 10
	}
	if allow_bot_roster && !usable {
		// 训练模式与自定义房间中，电脑可能没有 Riot ID 或分路为 OTHER；
		// 只要 2999 返回人数多于 LCU 原始名单，或包含任意 isBot 条目，即视为可用快照。
		if (raw_player_count > 0 && shape.PlayerCount > raw_player_count) || live_client_snapshot_has_bot(snapshot) {
			usable = true
		}
	}
	if expectedArenaPlayers > 0 {
		usable = shape.PlayerCount >= expectedArenaPlayers
	}
	succeeded := fetchErr == nil && parseErr == nil && usable
	mascotMapping := succeeded && arenaLiveClientMascotMapping(snapshot.Grouping)
	a.appendDiagnosticEvent(map[string]any{"event": "live_client_probe_timing", "game_id": gameID, "phase": phase, "attempt": attempt, "success": succeeded, "elapsed_ms": now.Sub(firstAttempt).Milliseconds(), "player_count": shape.PlayerCount})
	if !succeeded {
		a.recordLiveClientPlayerListShape(gameID, status, shape, result, attempt, phase)
	}

	a.liveClientProbeMu.Lock()
	if a.liveClientProbe.GameID == gameID {
		a.liveClientProbe.InFlight = false
		if succeeded {
			a.liveClientProbe.Snapshot = cloneLiveClientSnapshot(snapshot)
			a.liveClientProbe.MascotMapping = mascotMapping
			a.liveClientProbe.Diagnostic = &liveClientProbeDiagnostic{Status: status, Shape: shape, Result: result, Attempt: attempt, Phase: phase}
			a.liveClientProbe.Succeeded = true
		}
	}
	a.liveClientProbeMu.Unlock()
	if !succeeded {
		return liveClientSnapshot{}, false
	}
	return snapshot, mascotMapping
}

func (a *app) finalizeLiveClientPlayerListShape(gameID int64, matchedCount int, sourceCounts map[string]int) {
	if a == nil {
		return
	}
	a.liveClientProbeMu.Lock()
	if a.liveClientProbe.GameID != gameID || a.liveClientProbe.Diagnostic == nil {
		a.liveClientProbeMu.Unlock()
		return
	}
	diagnostic := *a.liveClientProbe.Diagnostic
	a.liveClientProbe.Diagnostic = nil
	a.liveClientProbeMu.Unlock()
	diagnostic.Shape.PositionMatchedCount = matchedCount
	diagnostic.Shape.PositionMatchSources = liveClientPositionMatchSourceCounts(sourceCounts)
	a.recordLiveClientPlayerListShape(gameID, diagnostic.Status, diagnostic.Shape, diagnostic.Result, diagnostic.Attempt, diagnostic.Phase)
}

func liveClientDiagnosticDistribution(distribution map[string]int) map[string]int {
	if len(distribution) == 0 {
		return nil
	}
	result := make(map[string]int, len(distribution))
	for value, count := range distribution {
		safe := strings.ToUpper(strings.TrimSpace(value))
		for _, char := range safe {
			if (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '_' && char != '-' && char != '.' {
				safe = ""
				break
			}
		}
		if safe == "" || len(safe) > 32 {
			safe = "text_length_" + strconv.Itoa(len([]rune(value)))
		}
		result[safe] += count
	}
	return result
}

func liveClientDiagnosticNestedDistribution(distributions map[string]map[string]int) map[string]map[string]int {
	if len(distributions) == 0 {
		return nil
	}
	result := make(map[string]map[string]int, len(distributions))
	for field, distribution := range distributions {
		result[field] = liveClientDiagnosticDistribution(distribution)
	}
	return result
}

func liveClientPositionForIdentities(snapshot liveClientSnapshot, summonerNames, riotIDs []string) (string, string) {
	for _, candidate := range []struct {
		source string
		values []string
	}{{source: "riotId", values: riotIDs}, {source: "summonerName", values: summonerNames}} {
		for _, value := range candidate.values {
			for _, key := range normalizeLiveClientPlayerName(value) {
				if position := snapshot.PositionByIdentity[key]; position != "" {
					return position, candidate.source
				}
			}
		}
	}
	return "", ""
}

// liveClientItemsForIdentities 与 liveClientPositionForIdentities 同一套身份匹配
// 优先级（riotId 先于 summonerName），返回本人已出装备与命中来源。
//
// 与位置查询的差别：这里用双返回值 map 读取，因为「items 键存在但为空数组」
// （开局还没出装）和「items 键根本不存在」必须能区分——前者是解析成功、
// 后者是海斗没给这个字段，两者的真机判读结论完全相反。
func liveClientItemsForIdentities(snapshot liveClientSnapshot, summonerNames, riotIDs []string) ([]liveClientItem, string) {
	if len(snapshot.ItemsByIdentity) == 0 {
		return nil, ""
	}
	for _, candidate := range []struct {
		source string
		values []string
	}{{source: "riotId", values: riotIDs}, {source: "summonerName", values: summonerNames}} {
		for _, value := range candidate.values {
			for _, key := range normalizeLiveClientPlayerName(value) {
				if items, ok := snapshot.ItemsByIdentity[key]; ok {
					return items, candidate.source
				}
			}
		}
	}
	return nil, ""
}

func arenaAllyIdentityKeys(player lcuLivePlayer) []string {
	set := make(map[string]struct{})
	for _, value := range []string{player.PUUID, player.ObfuscatedPUUID} {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			set["puuid:"+value] = struct{}{}
		}
	}
	for _, value := range []int64{player.SummonerID, player.ObfuscatedSummonerID} {
		if value > 0 {
			set["summoner:"+strconv.FormatInt(value, 10)] = struct{}{}
		}
	}
	nameValues := []string{player.SummonerName, player.GameName}
	if strings.TrimSpace(player.GameName) != "" && strings.TrimSpace(player.TagLine) != "" {
		nameValues = append(nameValues, strings.TrimSpace(player.GameName)+"#"+strings.TrimSpace(player.TagLine))
	}
	for _, value := range nameValues {
		for _, key := range normalizeLiveClientPlayerName(value) {
			set["name:"+key] = struct{}{}
		}
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

func (a *app) rememberArenaAllies(players []struct {
	player lcuLivePlayer
	team   int64
}) {
	keys := make(map[string]struct{})
	for _, player := range players {
		for _, key := range arenaAllyIdentityKeys(player.player) {
			keys[key] = struct{}{}
		}
	}
	a.arenaAlliesMu.Lock()
	a.arenaAllyKeys = keys
	a.arenaAllyPlayers = nil
	for _, p := range players {
		a.arenaAllyPlayers = append(a.arenaAllyPlayers, p.player)
	}
	a.arenaAlliesMu.Unlock()
}

// Connection/reference resets preserve the bounded disk record for restart
// recovery. An explicit clear or a real gameflow exit must remove it as well.
func (a *app) clearArenaAllies(preserveDisk ...bool) {
	if a == nil {
		return
	}
	a.arenaAlliesMu.Lock()
	a.arenaAllyKeys = nil
	a.arenaAllyPlayers = nil
	a.arenaAllyGameID = 0
	if a.storage != nil && (len(preserveDisk) == 0 || !preserveDisk[0]) {
		a.removeArenaSquadFile()
	}
	a.arenaAlliesMu.Unlock()
}

func (a *app) isRememberedArenaAlly(player lcuLivePlayer) bool {
	if a == nil {
		return false
	}
	a.arenaAlliesMu.RLock()
	defer a.arenaAlliesMu.RUnlock()
	for _, key := range arenaAllyIdentityKeys(player) {
		if _, exists := a.arenaAllyKeys[key]; exists {
			return true
		}
	}
	return false
}

func arenaLiveClientMascotMapping(grouping liveClientArenaGrouping) bool {
	if !strings.EqualFold(grouping.Field, "subteamId") && !strings.EqualFold(grouping.Field, "playerSubteamId") {
		return false
	}
	groups := make(map[string]struct{})
	for _, group := range grouping.ByIdentity {
		groups[group] = struct{}{}
	}
	if len(groups) < 2 || len(groups) > 8 {
		return false
	}
	for group := range groups {
		id, err := strconv.Atoi(group)
		if err != nil || id < 1 || id > 8 {
			return false
		}
	}
	return true
}

func (a *app) recordLCUGameflowSessionShape(raw []byte, phase, gameMode string, queueID int64) {
	if a != nil && phase == "GameStart" {
		var session lcuGameflowSession
		if json.Unmarshal(raw, &session) == nil {
			key := "GameStart-first:" + strconv.FormatInt(session.GameData.GameID, 10)
			if claimBoundedDiagnosticKey(&a.lcuGameflowShapeDiagnosticMu, &a.lcuGameflowShapeDiagnosticKeys, key, lcuSessionShapeDiagnosticLimit) {
				event := lcuGameflowSessionShapePayload(raw, phase, gameMode, queueID)
				event["game_id"], event["forced_sample"] = session.GameData.GameID, true
				a.appendDiagnosticEvent(event)
			}
		}
		return
	}
	if a == nil || !claimBoundedDiagnosticKey(&a.lcuGameflowShapeDiagnosticMu, &a.lcuGameflowShapeDiagnosticKeys, lcuSessionShapeDiagnosticKey(phase, gameMode, queueID), lcuSessionShapeDiagnosticLimit) {
		return
	}
	a.recordDiagnostic(lcuGameflowSessionShapePayload(raw, phase, gameMode, queueID))
}

func (a *app) recordLCUChampSelectSessionShape(raw []byte, phase, gameMode string, queueID int64) {
	key := lcuSessionShapeDiagnosticKey(phase, gameMode, queueID)
	if strings.ToUpper(strings.TrimSpace(gameMode)) == "CHERRY" {
		key += ":champions-" + lcuChampSelectProgressBucket(raw)
	}
	if a == nil || !claimBoundedDiagnosticKey(&a.lcuChampSelectShapeDiagnosticMu, &a.lcuChampSelectShapeDiagnosticKeys, key, lcuSessionShapeDiagnosticLimit) {
		return
	}
	a.recordDiagnostic(lcuChampSelectSessionShapePayload(raw, phase, gameMode, queueID))
}

func lcuChampSelectProgressBucket(raw []byte) string {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(raw, &object)
	nonzero := 0
	for value, count := range diagnosticInt64FieldCounts(rawArrayField(object["myTeam"]), "championId") {
		if value != "0" {
			nonzero += count
		}
	}
	switch {
	case nonzero == 0:
		return "0"
	case nonzero <= 2:
		return "1-2"
	case nonzero == 3:
		return "3"
	default:
		return "4+"
	}
}

// lcuGameflowPlayerChampionSelectionsCount 仅读取 gameData.playerChampionSelections 长度，不保留任何玩家内容。
func lcuGameflowPlayerChampionSelectionsCount(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return 0
	}
	var gameData map[string]json.RawMessage
	if json.Unmarshal(object["gameData"], &gameData) != nil {
		return 0
	}
	return len(rawArrayField(gameData["playerChampionSelections"]))
}

// recordLiveSelfHeroGap 在对局中阶段最终未能解析到本人英雄时记录诊断，同一 game_id+phase 只记录一次。
func (a *app) recordLiveSelfHeroGap(response gameplayLiveResponse, sessionRaw []byte, sessionErr error) {
	if a == nil || !gameplayIdentityPhase(response.Phase) || response.Unsupported || response.ResolvedChampionID != 0 {
		return
	}
	if sessionErr != nil && isCancellation(sessionErr) {
		return
	}
	key := fmt.Sprintf("self_hero_gap:%d:%s", response.GameID, response.Phase)
	if !claimBoundedDiagnosticKey(&a.liveRosterDiagnosticMu, &a.liveRosterDiagnosticKeys, key, 512) {
		return
	}
	selfMatched := false
	var selfChampionID int64
	for _, player := range response.Players {
		if !player.IsCurrent {
			continue
		}
		selfMatched = true
		selfChampionID = player.ChampionID
		break
	}
	selectionsCount := 0
	sessionErrorKind := ""
	if sessionErr != nil {
		sessionErrorKind = diagnosticErrorKind(sessionErr)
	} else {
		selectionsCount = lcuGameflowPlayerChampionSelectionsCount(sessionRaw)
	}
	a.recordDiagnostic(map[string]any{
		"event":                            "live_self_hero_gap",
		"phase":                            sanitizeDiagnosticGameflowPhase(response.Phase),
		"queue_id":                         response.QueueID,
		"game_id":                          response.GameID,
		"self_matched":                     selfMatched,
		"self_champion_id":                 selfChampionID,
		"snapshot_complete":                gameplayLiveSnapshotComplete(response),
		"has_player_champion_selections":   selectionsCount > 0,
		"player_champion_selections_count": selectionsCount,
		"session_error_kind":               sessionErrorKind,
	})
}

func lcuGameflowSessionShapePayload(raw []byte, phase, gameMode string, queueID int64) map[string]any {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(raw, &object)
	var gameData map[string]json.RawMessage
	_ = json.Unmarshal(object["gameData"], &gameData)
	teamOne := rawArrayField(gameData["teamOne"])
	teamTwo := rawArrayField(gameData["teamTwo"])
	playerChampionSelections := rawArrayField(gameData["playerChampionSelections"])
	return map[string]any{
		"event":           "lcu_gameflow_session_shape",
		"phase":           strings.TrimSpace(phase),
		"game_mode":       strings.ToUpper(strings.TrimSpace(gameMode)),
		"queue_id":        queueID,
		"top_level_keys":  diagnosticKeySet(json.RawMessage(raw)),
		"team_one_length": len(teamOne), "team_two_length": len(teamTwo),
		"player_champion_selections_count":    len(playerChampionSelections),
		"team_one_player_keys":                diagnosticKeyUnion(teamOne),
		"team_two_player_keys":                diagnosticKeyUnion(teamTwo),
		"team_one_nonzero_counts":             diagnosticNonZeroKeyCounts(teamOne),
		"team_two_nonzero_counts":             diagnosticNonZeroKeyCounts(teamTwo),
		"team_one_team_participant_id_counts": diagnosticInt64FieldCounts(teamOne, "teamParticipantId"),
		"team_two_team_participant_id_counts": diagnosticInt64FieldCounts(teamTwo, "teamParticipantId"),
	}
}

func lcuChampSelectSessionShapePayload(raw []byte, phase, gameMode string, queueID int64) map[string]any {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(raw, &object)
	myTeam := rawArrayField(object["myTeam"])
	theirTeam := rawArrayField(object["theirTeam"])
	benchChampions := rawArrayField(object["benchChampions"])
	actionGroups := rawArrayField(object["actions"])
	actions := make([]json.RawMessage, 0)
	for _, group := range actionGroups {
		actions = append(actions, rawArrayField(group)...)
	}
	return map[string]any{
		"event":                               "lcu_champ_select_session_shape",
		"phase":                               strings.TrimSpace(phase),
		"game_mode":                           strings.ToUpper(strings.TrimSpace(gameMode)),
		"queue_id":                            queueID,
		"top_level_keys":                      diagnosticKeySet(json.RawMessage(raw)),
		"my_team_keys":                        diagnosticKeyUnion(myTeam),
		"their_team_keys":                     diagnosticKeyUnion(theirTeam),
		"my_team_length":                      len(myTeam),
		"my_team_unhidden_cell_ids":           diagnosticCellIDs(myTeam, true),
		"my_team_cell_id_sequence":            diagnosticCellIDs(myTeam, false),
		"their_team_length":                   len(theirTeam),
		"my_team_nonzero_counts":              diagnosticNonZeroKeyCounts(myTeam),
		"their_team_nonzero_counts":           diagnosticNonZeroKeyCounts(theirTeam),
		"my_team_team_counts":                 diagnosticInt64FieldCounts(myTeam, "team"),
		"my_team_name_visibility_type_counts": diagnosticEnumFieldCounts(myTeam, "nameVisibilityType"),
		"my_team_obfuscated_puuid_shapes":     diagnosticFieldShapeCounts(myTeam, "obfuscatedPuuid"),
		"bench_champions_length":              len(benchChampions),
		"bench_champions_element_shapes":      diagnosticElementShapeCounts(benchChampions),
		"champion_progress_bucket":            lcuChampSelectProgressBucket(raw),
		"actions_group_count":                 len(actionGroups),
		"actions_flat_count":                  len(actions),
		"actions_element_keys":                diagnosticKeyUnion(actions),
		"actions_nonzero_counts":              diagnosticNonZeroKeyCounts(actions),
		"actions_type_counts":                 diagnosticEnumFieldCounts(actions, "type"),
		"actions_actor_cell_id_counts":        diagnosticInt64FieldCounts(actions, "actorCellId"),
		"actions_champion_id_counts":          diagnosticInt64FieldCounts(actions, "championId"),
		"actions_completed_counts":            diagnosticFieldShapeCounts(actions, "completed"),
	}
}

func diagnosticInt64FieldCounts(entries []json.RawMessage, field string) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		raw, exists := object[field]
		if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		var value int64
		if json.Unmarshal(raw, &value) != nil {
			continue
		}
		counts[strconv.FormatInt(value, 10)]++
	}
	return counts
}

func diagnosticEnumFieldCounts(entries []json.RawMessage, field string) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		raw, exists := object[field]
		if !exists {
			counts["missing"]++
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			counts["non_string"]++
			continue
		}
		value = strings.ToUpper(strings.TrimSpace(value))
		if value == "" {
			counts["empty"]++
			continue
		}
		safe := len(value) <= 32
		for _, char := range value {
			if (char < 'A' || char > 'Z') && char != '_' && char != '-' {
				safe = false
				break
			}
		}
		if !safe {
			value = "other"
		}
		counts[value]++
	}
	return counts
}

func diagnosticFieldShapeCounts(entries []json.RawMessage, field string) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		raw, exists := object[field]
		if !exists {
			counts["missing"]++
			continue
		}
		counts[diagnosticJSONShape(raw, false)]++
	}
	return counts
}

func diagnosticElementShapeCounts(entries []json.RawMessage) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		counts[diagnosticJSONShape(entry, true)]++
	}
	return counts
}

func diagnosticJSONShape(raw json.RawMessage, includeObjectKeys bool) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "invalid"
	}
	switch raw[0] {
	case 'n':
		return "null"
	case '"':
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "invalid_string"
		}
		if value == "" {
			return "string_empty"
		}
		return "string_nonempty_length_" + strconv.Itoa(len(value))
	case '{':
		if includeObjectKeys {
			return "object{" + strings.Join(diagnosticKeySet(raw), ",") + "}"
		}
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "boolean"
	default:
		var number json.Number
		if json.Unmarshal(raw, &number) == nil {
			return "number"
		}
		return "invalid"
	}
}

func diagnosticNonZeroKeyCounts(entries []json.RawMessage) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		for key, value := range object {
			if diagnosticJSONValueNonZero(value) {
				counts[key]++
			}
		}
	}
	return counts
}

func diagnosticJSONValueNonZero(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	switch raw[0] {
	case '"':
		var value string
		return json.Unmarshal(raw, &value) == nil && strings.TrimSpace(value) != ""
	case 't', 'f':
		var value bool
		return json.Unmarshal(raw, &value) == nil && value
	case '[':
		var value []json.RawMessage
		return json.Unmarshal(raw, &value) == nil && len(value) > 0
	case '{':
		var value map[string]json.RawMessage
		return json.Unmarshal(raw, &value) == nil && len(value) > 0
	default:
		var value float64
		return json.Unmarshal(raw, &value) == nil && value != 0
	}
}

// liveRosterDiagnosticIdentity returns an in-memory identity key for roster
// comparison. Only its hash is emitted in diagnostics; raw PUUID values never
// leave the process.
func liveRosterDiagnosticIdentity(player gameplayLivePlayer) string {
	for _, value := range []string{
		strings.TrimSpace(player.PlayerRef),
		strings.TrimSpace(player.reference.PlayerRef),
		strings.TrimSpace(player.reference.AlternatePlayerRef),
	} {
		if value != "" {
			return value
		}
	}
	return ""
}

func rawArrayField(raw json.RawMessage) []json.RawMessage {
	var values []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	return values
}

func shouldLoadOverviewHistory(reference gameplayReference, playerRef string, matches []gameplayMatch) bool {
	return reference.ServerID != "" && validPlayerReference(playerRef) && len(matches) == 0
}

func capGameplayCoreOptions(options []gameplayRecommendationOption, mode string) []gameplayRecommendationOption {
	// Arena's client must sort the complete candidate set by games first.
	if mode == "arena" {
		return options
	}
	if len(options) > championCoreRecommendationLimit {
		return options[:championCoreRecommendationLimit]
	}
	return options
}

func parseOptionalRecommendationInt(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 || parsed > maxRecommendationSmallID {
		return 0, errors.New("invalid recommendation number")
	}
	return parsed, nil
}

func parseOptionalGameID(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 || parsed > maxRecommendationGameID {
		return 0, errors.New("invalid game id")
	}
	return parsed, nil
}

func normalizeOPGGPosition(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "other", "none":
		return "", nil
	case "middle", "mid":
		return "mid", nil
	case "top", "jungle", "adc", "support":
		return strings.ToLower(strings.TrimSpace(value)), nil
	case "bottom":
		return "adc", nil
	case "utility":
		return "support", nil
	default:
		return "", errors.New("推荐位置无效")
	}
}

func hasSmiteSpell(spell1ID, spell2ID int64) bool {
	return spell1ID == 11 || spell2ID == 11
}

func gameplayRecommendationTier(spec opggModeSpec, value string) (string, error) {
	if !spec.UsesTier {
		return "", nil
	}
	tier := strings.ToLower(strings.TrimSpace(value))
	if tier == "" {
		tier = championCounterFallbackTier
	}
	if !allowedChampionTiers[tier] {
		return "", errors.New("invalid recommendation tier")
	}
	return tier, nil
}

func resolveGameplayRecommendationPosition(value string, positions []championPositionOption) (string, string, error) {
	position, err := normalizeOPGGPosition(value)
	if err != nil {
		return "", "", err
	}
	selected := ""
	selectedRate := -1.0
	for _, option := range positions {
		candidate := strings.ToLower(strings.TrimSpace(option.Position))
		upstream, ok := championPositionNames[candidate]
		if !ok || upstream == "" {
			continue
		}
		if candidate == position {
			return position, "requested", nil
		}
		if option.RoleRate <= selectedRate {
			continue
		}
		selected, selectedRate = candidate, option.RoleRate
	}
	if selected != "" {
		return selected, "opgg-primary", nil
	}
	if position != "" {
		return position, "fallback", nil
	}
	return "mid", "fallback", nil
}

// applyArenaRankingToRecommendation makes the live Arena hero header use the
// same YOUR.GG row as the left ranking. Missing rows hide the grade and all
// hero-level statistics rather than substituting OP.GG's different sample.
func applyArenaRankingToRecommendation(bundle *gameplayRecommendationBundle, row *championRankingRow) {
	if bundle == nil {
		return
	}
	bundle.Hero = gameplayRecommendationHero{EmptyReason: "该英雄暂无斗魂榜单样本"}
	if row == nil {
		return
	}
	bundle.Hero = gameplayRecommendationHero{
		Grade: row.Grade, WinRate: row.WinRate, BanRate: row.BanRate,
	}
}

// gameplayAugmentRowsWithoutStages 复制海克斯行并清掉 Stages（R116-B 独立评审
// 整改 B5）。stages 是英雄详情页「阶段筛选」chips 的数据源，一条 augment 带 4 条
// 阶段行，实测英雄 157 是 97 KB/英雄；而对局内推荐页（backend/web/gameplay.js）
// 对 stages 零消费——全文 0 命中。这条链路是延迟敏感的局内 overlay，所以拷贝时
// 就把阶段维度剥掉：详情页仍然完整下发，局内 bundle 一个字节都不带。
//
// 逐行取值拷贝而不是共享底层数组：range 出来的 row 是副本，改它的 Stages 不会动
// 到 detail.RecommendedAugments（那份切片还要给详情页响应与缓存用）。
func gameplayAugmentRowsWithoutStages(rows []championMetricRow) []championMetricRow {
	if len(rows) == 0 {
		return nil
	}
	result := make([]championMetricRow, 0, len(rows))
	for _, row := range rows {
		row.Stages = nil
		result = append(result, row)
	}
	return result
}

func gameplayRecommendationsFromResolvedDetail(championID int64, position string, detail championDetailResponse, resolution gameplayRecommendationModeResolution) gameplayRecommendationBundle {
	spec := opggModeSpecs[resolution.InternalMode]
	hasTopPlayers := recommendationModeHasTopPlayers(resolution)
	heroStats := detail.Stats
	if detail.Mode == "arena" {
		// Arena hero statistics are filled from the YOUR.GG ranking row by the
		// handler. Never fall back to the differently sampled OP.GG detail.
		heroStats = championDetailStats{}
	}
	if detail.Mode != "arena" && heroStats.Grade == "" {
		for _, option := range detail.Positions {
			if option.Position == position {
				heroStats.Grade = option.Grade
				break
			}
		}
	}
	emptyReason := ""
	if heroStats.WinRate <= 0 && heroStats.PickRate <= 0 && heroStats.BanRate <= 0 {
		emptyReason = "该英雄在这个位置没有统计样本"
	}
	result := gameplayRecommendationBundle{
		Source: resolution.InternalMode, ResolvedMode: spec.APIMode, ResolvedRegion: spec.Region,
		DataVersion: detail.Patch, CurrentVersion: detail.CurrentPatch, IsFallback: resolution.IsFallback, IsStale: detail.IsStale,
		HasRunes: spec.HasRunes, HasAugments: spec.HasAugments, HasCounters: spec.HasCounters, HasBanRate: spec.HasBanRate, HasTopPlayers: hasTopPlayers, HasItemDepths: spec.SupportsItemDepths,
		Citation: detail.Citation, MeasurementTechnique: detail.MeasurementTechnique,
		Positions: append([]championPositionOption(nil), detail.Positions...), ResolvedPosition: position,
		Hero:     gameplayRecommendationHero{Tier: heroStats.Tier, Grade: heroStats.Grade, WinRate: heroStats.WinRate, PickRate: heroStats.PickRate, BanRate: heroStats.BanRate, EmptyReason: emptyReason},
		Runes:    gameplayRecommendationRunes{OPGG: []gameplayRecommendationRune{}, Specialists: []gameplayRecommendationRune{}, Pros: []gameplayRecommendationRune{}},
		Build:    gameplayRecommendationBuild{Position: position, SpellOptions: []gameplayRecommendationOption{}, StarterOptions: []gameplayRecommendationOption{}, BootOptions: []gameplayRecommendationOption{}, CoreOptions: []gameplayRecommendationOption{}},
		Augments: []championMetricRow{},
	}
	if spec.HasAugments {
		// 评审整改 B5：局内不渲染阶段维度，别让它背上 stages 的体积。
		result.Augments = gameplayAugmentRowsWithoutStages(detail.RecommendedAugments)
	}
	result.AugmentCombinations = append([]championMetricRow(nil), detail.AugmentCombinations...)
	result.ItemRanking = append([]championMetricRow(nil), detail.ItemRanking...)
	if detail.Mode == "arena" {
		result.Augments = append([]championMetricRow(nil), detail.ArenaAugments...)
	}
	if result.Augments == nil {
		result.Augments = []championMetricRow{}
	}
	if spec.HasCounters {
		for _, row := range detail.Counters.StrongAgainst {
			result.Hero.StrongAgainst = append(result.Hero.StrongAgainst, gameplayRecommendationMatchup{ChampionID: int64(row.ChampionID), ChampionName: row.Name, WinRate: row.WinRate, Games: row.Games})
		}
		for _, row := range detail.Counters.WeakAgainst {
			result.Hero.WeakAgainst = append(result.Hero.WeakAgainst, gameplayRecommendationMatchup{ChampionID: int64(row.ChampionID), ChampionName: row.Name, WinRate: row.WinRate, Games: row.Games})
		}
	}
	for index, page := range detail.Runes {
		selected := make([]int64, 0, len(page.Selected))
		for _, asset := range page.Selected {
			if asset.ID > 0 {
				selected = append(selected, int64(asset.ID))
			}
		}
		statMods := make([]int64, 0, len(page.ShardSlots))
		for _, slot := range page.ShardSlots {
			for _, asset := range slot {
				if asset.Active && asset.ID > 0 {
					statMods = append(statMods, int64(asset.ID))
					break
				}
			}
		}
		if page.PrimaryStyle.ID <= 0 || page.SubStyle.ID <= 0 || len(selected) < 6 {
			continue
		}
		key := "opgg"
		if index > 0 {
			key += "-" + strconv.Itoa(index)
		}
		title := strings.TrimSpace(page.PrimaryStyle.Name + " · " + page.SubStyle.Name)
		result.Runes.OPGG = append(result.Runes.OPGG, gameplayRecommendationRune{
			Key: key, Title: title, ChampionID: championID, PrimaryStyleID: int64(page.PrimaryStyle.ID), SubStyleID: int64(page.SubStyle.ID),
			SelectedPerkIDs: selected, StatModIDs: statMods, Stats: recommendationStats(page.PickRate, page.WinRate, page.Games),
		})
	}
	result.Build.SpellOptions = recommendationOptions(detail.Build.SummonerSpells)
	result.Build.StarterOptions = recommendationOptions(detail.Build.StarterItems)
	result.Build.BootOptions = recommendationOptions(detail.Build.Boots)
	result.Build.CoreOptions = recommendationOptions(detail.Build.CoreItems)
	result.Build.FourthOptions = recommendationOptions(detail.Build.FourthItems)
	result.Build.FifthOptions = recommendationOptions(detail.Build.FifthItems)
	result.Build.SixthOptions = recommendationOptions(detail.Build.SixthItems)
	result.Build.PrismOptions = recommendationOptions(detail.Build.PrismItems)
	result.Build.ItemSource = detail.Build.ItemSource
	result.Build.ItemWindow = detail.Build.ItemWindow
	result.Build.ItemChainStatus = detail.Build.ItemChainStatus
	result.Build.FourthSample = detail.Build.FourthSample
	result.Build.FifthSample = detail.Build.FifthSample
	result.Build.SixthSample = detail.Build.SixthSample
	if len(detail.Build.Skills) > 0 {
		skills := detail.Build.Skills[0]
		result.Build.SkillPriority = append([]string(nil), skills.SkillPriority...)
		result.Build.SkillOrder = append([]string(nil), skills.SkillOrder...)
		result.Build.SkillStats = recommendationStats(skills.PickRate, skills.WinRate, skills.Games)
	}
	return result
}

func recommendationOptions(rows []championMetricRow) []gameplayRecommendationOption {
	result := make([]gameplayRecommendationOption, 0, len(rows))
	for _, row := range rows {
		ids := make([]int64, 0, len(row.Assets))
		for _, asset := range row.Assets {
			if asset.ID > 0 {
				ids = append(ids, int64(asset.ID))
			}
		}
		if len(ids) > 0 {
			stats := recommendationStats(row.PickRate, row.WinRate, row.Games)
			if row.AveragePlacement > 0 || row.FirstPlaceRate > 0 {
				averagePlacement, firstPlaceRate := row.AveragePlacement, row.FirstPlaceRate
				stats.AveragePlacement = &averagePlacement
				stats.FirstPlaceRate = &firstPlaceRate
			}
			grade := strings.ToUpper(strings.TrimSpace(firstNonEmpty(row.Grade, row.Tier)))
			result = append(result, gameplayRecommendationOption{IDs: ids, Grade: grade, Score: row.Score, GamesUnavailable: row.GamesUnavailable, Stats: stats})
		}
	}
	return result
}

func recommendationStats(pickRate, winRate float64, games int) gameplayRecommendationStats {
	if pickRate == 0 && winRate == 0 && games == 0 {
		return gameplayRecommendationStats{}
	}
	return gameplayRecommendationStats{PickRate: &pickRate, WinRate: &winRate, Games: &games}
}

type gameplayLivePlayer struct {
	CellID *int64 `json:"cellId,omitempty"`
	gameplayPlayer
	IdentityUnresolved bool `json:"identityUnresolved,omitempty"`
	// IsBot 标识训练模式或自定义房间中由选人快照或 2999 实时接口回填的 AI 电脑玩家。
	IsBot                bool   `json:"isBot,omitempty"`
	TeamID               int64  `json:"teamId"`
	ArenaGroup           string `json:"arenaGroup,omitempty"`
	champSelectSquad     bool
	MySquad              bool   `json:"mySquad,omitempty"`
	PremadeGroup         string `json:"premadeGroup,omitempty"`
	PremadeSize          int    `json:"premadeSize,omitempty"`
	PremadeSource        string `json:"premadeSource,omitempty"`
	PremadeSessionSignal bool   `json:"premadeSessionSignal,omitempty"`
	IsAlly               bool   `json:"isAlly,omitempty"`
	// ChampionID is the locked champion. During champion select the client can
	// expose a separate pick intent before the player locks it in.
	ChampionID          int64  `json:"championId,omitempty"`
	ChampionPickIntent  int64  `json:"championPickIntent,omitempty"`
	ChampionPickPending bool   `json:"championPickPending,omitempty"`
	Bravery             bool   `json:"bravery,omitempty"`
	ChampionLocked      bool   `json:"championLocked"`
	ChampionName        string `json:"championName,omitempty"`
	Position            string `json:"position,omitempty"`
	InferredPosition    string `json:"inferredPosition,omitempty"`
	PrimaryPosition     string `json:"primaryPosition,omitempty"`
	positionSource      string
	Spell1ID            int64                  `json:"spell1Id,omitempty"`
	Spell2ID            int64                  `json:"spell2Id,omitempty"`
	Rank                *gameplayRank          `json:"rank,omitempty"`
	ModeStats           gameplayAggregate      `json:"modeStats"`
	HistoryState        string                 `json:"historyState,omitempty"`
	RecentGames         []gameplayRecentGame   `json:"recentGames,omitempty"`
	RecentRankedRecord  *gameplayRecentRecord  `json:"recentRankedRecord,omitempty"`
	RecentPositions     []gameplayPositionStat `json:"recentPositions,omitempty"`
	// R318 P3：只给本人填充斗魂名望；其他玩家始终为空。
	ArenaFame *gameplayArenaSelfFame `json:"arenaFame,omitempty"`
	liveR263PlayerFields
}

func livePlayerIdentityFlags(visibility, gameName, displayName string) (hidden, unresolved bool) {
	hidden = strings.EqualFold(strings.TrimSpace(visibility), "HIDDEN")
	unresolved = !hidden && strings.TrimSpace(gameName) == "" && strings.TrimSpace(displayName) == ""
	return hidden, unresolved
}

// gameplayRecentGame 是对局页“详情”页签使用的单场极简摘要，
// 数据来自计算 modeStats 时已经读取的最近战绩，不产生额外请求；
// 只保留当前队列的对局（与 modeStats 同口径），因此界面无需再标注游戏模式。
type gameplayRecentGame struct {
	ChampionID   int64  `json:"championId"`
	ChampionName string `json:"championName,omitempty"`
	Win          bool   `json:"win"`
	Kills        int    `json:"kills"`
	Deaths       int    `json:"deaths"`
	Assists      int    `json:"assists"`
	CS           int    `json:"cs,omitempty"`
	QueueLabel   string `json:"queueLabel,omitempty"`
	CreatedAt    int64  `json:"createdAt,omitempty"`
	liveR263RecentGameFields
}

type gameplayRecentRecord struct {
	Games  int `json:"games"`
	Wins   int `json:"wins"`
	Losses int `json:"losses"`
}

func recentRankedRecord(games []gameplayRecentGame) *gameplayRecentRecord {
	if len(games) == 0 {
		return nil
	}
	record := &gameplayRecentRecord{Games: len(games)}
	for _, game := range games {
		if game.Win {
			record.Wins++
		} else {
			record.Losses++
		}
	}
	return record
}

func recentMatchSubject(match gameplayMatch, playerRef string) *gameplayParticipant {
	var subject *gameplayParticipant
	for index := range match.Participants {
		participant := &match.Participants[index]
		if match.SubjectParticipantID > 0 && participant.ParticipantID == match.SubjectParticipantID {
			return participant
		}
		if playerRef != "" && participant.PlayerRef == playerRef {
			subject = participant
		}
	}
	return subject
}

func recentMatchesForPlayer(matches []gameplayMatch, playerRef string, limit int, queueID int64) []gameplayMatch {
	if limit <= 0 {
		return nil
	}
	ordered := append([]gameplayMatch(nil), matches...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].CreatedAt > ordered[j].CreatedAt })
	result := make([]gameplayMatch, 0, limit)
	for _, match := range ordered {
		if match.Result != "win" && match.Result != "loss" {
			continue
		}
		if queueID > 0 && match.QueueID != queueID {
			continue
		}
		if recentMatchSubject(match, playerRef) == nil {
			continue
		}
		result = append(result, match)
		if len(result) == limit {
			break
		}
	}
	return result
}

func recentGamesFromSelectedMatches(matches []gameplayMatch, playerRef string) []gameplayRecentGame {
	result := make([]gameplayRecentGame, 0, len(matches))
	for _, match := range matches {
		subject := recentMatchSubject(match, playerRef)
		if subject == nil {
			continue
		}
		result = append(result, gameplayRecentGame{
			liveR263RecentGameFields: liveR263RecentGameFields{GameID: match.GameID, QueueID: match.QueueID, Placement: subject.Placement},
			ChampionID:               subject.ChampionID, ChampionName: subject.ChampionName,
			Win: match.Result == "win", Kills: subject.Kills, Deaths: subject.Deaths, Assists: subject.Assists,
			CS: subject.CS, QueueLabel: match.QueueLabel, CreatedAt: match.CreatedAt,
		})
	}
	return result
}

func liveRecentPlayerStats(matches []gameplayMatch, playerRef string, queueID int64) (gameplayAggregate, []gameplayRecentGame) {
	recentMatches := recentLiveMatchesForPlayer(matches, playerRef, queueID, time.Now())
	return aggregateMatches(recentMatches, playerRef, nil), recentGamesFromSelectedMatches(recentMatches, playerRef)
}

type gameplayRecommendation struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Source          string  `json:"source"`
	ChampionID      int64   `json:"championId"`
	Position        string  `json:"position"`
	PrimaryStyleID  int64   `json:"primaryStyleId"`
	SubStyleID      int64   `json:"subStyleId"`
	SelectedPerkIDs []int64 `json:"selectedPerkIds"`
}

type gameplayChampionAbility struct {
	Slot        string    `json:"slot"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	IconPath    string    `json:"iconPath,omitempty"`
	Costs       []float64 `json:"costs,omitempty"`
	Cooldowns   []float64 `json:"cooldowns,omitempty"`
	Ranges      []float64 `json:"ranges,omitempty"`
}

type lcuGameflowSession struct {
	Phase    string `json:"phase"`
	GameData struct {
		GameID int64 `json:"gameId"`
		// IsCustomGame 用于识别自定义对局，供电脑名单回填作用域精确判断。
		IsCustomGame bool `json:"isCustomGame"`
		Queue        struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			ShortName string `json:"shortName"`
			GameMode  string `json:"gameMode"`
			MapID     int64  `json:"mapId"`
			Type      string `json:"type"`
		} `json:"queue"`
		TeamOne []lcuLivePlayer `json:"teamOne"`
		TeamTwo []lcuLivePlayer `json:"teamTwo"`
	} `json:"gameData"`
	Map struct {
		ID       int64  `json:"id"`
		GameMode string `json:"gameMode"`
		Name     string `json:"name"`
	} `json:"map"`
}

type lcuLivePlayer struct {
	CellID               *int64 `json:"cellId"`
	ChampionID           int64  `json:"championId"`
	ChampionPickIntent   int64  `json:"championPickIntent"`
	ChampionPickPending  bool   `json:"-"`
	Bravery              bool   `json:"-"`
	ChampionLocked       bool   `json:"-"`
	ProfileIconID        int64  `json:"profileIconId"`
	PUUID                string `json:"puuid"`
	ObfuscatedPUUID      string `json:"obfuscatedPuuid"`
	SelectedPosition     string `json:"selectedPosition"`
	SelectedRole         string `json:"selectedRole"`
	SummonerID           int64  `json:"summonerId"`
	ObfuscatedSummonerID int64  `json:"obfuscatedSummonerId"`
	SummonerName         string `json:"summonerName"`
	GameName             string `json:"gameName"`
	TagLine              string `json:"tagLine"`
	NameVisibilityType   string `json:"nameVisibilityType"`
	Spell1ID             int64  `json:"spell1Id"`
	Spell2ID             int64  `json:"spell2Id"`
	TeamParticipantID    int64  `json:"teamParticipantId"`
	IsAutofilled         bool   `json:"-"`
}

type lcuChampSelectSession struct {
	AllowSubsetChampionPicks bool                          `json:"allowSubsetChampionPicks"`
	GameID                   int64                         `json:"gameId"`
	QueueID                  int64                         `json:"queueId"`
	LocalPlayerCellID        *int64                        `json:"localPlayerCellId"`
	Actions                  [][]lcuChampSelectAction      `json:"actions"`
	MyTeam                   []lcuChampSelectPlayer        `json:"myTeam"`
	TheirTeam                []lcuChampSelectPlayer        `json:"theirTeam"`
	PositionSwaps            []map[string]any              `json:"positionSwaps"`
	BenchEnabled             bool                          `json:"benchEnabled"`
	BenchChampions           []lcuChampSelectBenchChampion `json:"benchChampions"`
	Timer                    lcuChampSelectTimer           `json:"timer"`
}

type lcuChampSelectBenchChampion struct {
	ChampionID int64 `json:"championId"`
	IsPriority bool  `json:"isPriority"`
}

type lcuChampSelectTimer struct {
	AdjustedTimeLeftInPhase int64  `json:"adjustedTimeLeftInPhase"`
	InternalNowInEpochMs    int64  `json:"internalNowInEpochMs"`
	Phase                   string `json:"phase"`
	TotalTimeInPhase        int64  `json:"totalTimeInPhase"`
}

type lcuChampSelectAction struct {
	ActorCellID  int64  `json:"actorCellId"`
	ChampionID   int64  `json:"championId"`
	Completed    bool   `json:"completed"`
	Duration     int64  `json:"duration"`
	ID           int64  `json:"id"`
	IsAllyAction bool   `json:"isAllyAction"`
	IsInProgress bool   `json:"isInProgress"`
	PickTurn     int64  `json:"pickTurn"`
	Type         string `json:"type"`
}

type lcuLobbyMember struct {
	PUUID string `json:"puuid"`
}

type lcuLobby struct {
	Members    []lcuLobbyMember `json:"members"`
	GameConfig struct {
		QueueID  int64  `json:"queueId"`
		MapID    int64  `json:"mapId"`
		GameMode string `json:"gameMode"`
		// IsCustom 标识选人期大厅是否为自定义房间。
		IsCustom bool `json:"isCustom"`
	} `json:"gameConfig"`
}

type lcuChampSelectPlayer struct {
	// Champ-select's upstream `team` is only the blue/red binary used by
	// LeagueAkari (`100`/`1` => TEAM-100, everything else => TEAM-200). It is
	// not an Arena squad ID. In gameflow, real `teamParticipantId` samples had
	// 12 distinct values (5/1/1/1/1/1/2/1/1/1/2/1), not six groups of three.
	// Arena squads therefore cannot be recovered during champion select; the
	// established client projects cannot recover them either. Do not retry.
	AssignedPosition string `json:"assignedPosition"`
	// BotDifficulty 用于识别训练模式或自定义房间选人期的 AI 电脑槽位。
	BotDifficulty        string `json:"botDifficulty"`
	IsAutofilled         bool   `json:"isAutofilled"`
	CellID               *int64 `json:"cellId"`
	ChampionID           int64  `json:"championId"`
	ChampionPickIntent   int64  `json:"championPickIntent"`
	GameName             string `json:"gameName"`
	SummonerName         string `json:"summonerName"`
	TagLine              string `json:"tagLine"`
	PUUID                string `json:"puuid"`
	ObfuscatedPUUID      string `json:"obfuscatedPuuid"`
	SummonerID           int64  `json:"summonerId"`
	ObfuscatedSummonerID int64  `json:"obfuscatedSummonerId"`
	NameVisibilityType   string `json:"nameVisibilityType"`
	Spell1ID             int64  `json:"spell1Id"`
	Spell2ID             int64  `json:"spell2Id"`
}

const (
	arenaChampSelectNotice = "我的小队：英雄选择阶段客户端只提供本小队信息，其余小队进入对局后仍不提供小队归属"
	emptyLCUPlayerPUUID    = "00000000-0000-0000-0000-000000000000"
)

func isArenaChampSelectMode(gameMode string) bool {
	return strings.EqualFold(strings.TrimSpace(gameMode), "CHERRY")
}

func filterArenaChampSelectPlayers(players []struct {
	player lcuLivePlayer
	team   int64
}) ([]struct {
	player lcuLivePlayer
	team   int64
}, int) {
	visible := make([]struct {
		player lcuLivePlayer
		team   int64
	}, 0, len(players))
	selected := map[int]bool{}
	for i, entry := range players {
		puuid := strings.TrimSpace(entry.player.PUUID)
		if puuid != "" && !strings.EqualFold(puuid, emptyLCUPlayerPUUID) {
			selected[i] = true
		}
	}
	// Keep known hidden picks only in unfilled squad cells. Invalid extra LCU
	// slots cannot expand a trio to five; identified players take precedence.
	for i, entry := range players {
		if len(selected) >= 3 {
			break
		}
		if !selected[i] && entry.player.ChampionID > 0 {
			selected[i] = true
		}
	}
	for i, entry := range players {
		if selected[i] {
			visible = append(visible, entry)
		}
	}
	filtered := len(players) - len(visible)
	return visible, filtered
}

func (a *app) handleGameplayPhase(w http.ResponseWriter, r *http.Request) {
	client, _, err := a.gameplayClient()
	if err != nil {
		respondJSON(w, gameplayPhaseIdentity{Phase: "None", Connected: false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	revision := a.updates.updateGamePhaseRevision()
	identity := a.readGameplayPhaseIdentity(ctx, client)
	if identity.Phase == "" {
		http.Error(w, "暂时无法读取对局阶段", http.StatusServiceUnavailable)
		return
	}
	a.observeUpdateGamePhase(client, identity.Phase, revision)
	// 客户端连接就绪进入大厅/选人时通知常用英雄专家榜静默预热状态机（闲置 3 秒后 0 Riot 额度低速预热）。
	a.observeSpecialistIdlePrewarmPhase(identity.Phase)
	if identity.Phase == "ChampSelect" || gameplayIdentityPhase(identity.Phase) {
		a.stopPostGameReveal()
	} else {
		a.postGameSnapshot(client, identity.Phase, identity.GameID)
	}
	respondJSON(w, identity)
}

func (a *app) handleGameplayLive(w http.ResponseWriter, r *http.Request) {
	client, current, err := a.gameplayClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	manualRefresh := r.URL.Query().Get("refresh") == "1"
	var phase string
	if err := client.RequestJSON(r.Context(), http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
		response := gameplayLiveResponse{Phase: "Unavailable", BenchChampionIDs: []int64{}, SubsetChampionIDs: []int64{}, Capabilities: []EndpointCapability{gameplayCapabilityError("gameflow", "/lol-gameflow/v1/gameflow-phase", err)}}
		if manualRefresh && !isCancellation(err) {
			a.recordDiagnostic(map[string]any{
				"event":                "live_manual_refresh_served",
				"lcu_phase":            "Unavailable",
				"used_cache":           false,
				"game_id":              int64(0),
				"resolved_champion_id": int64(0),
				"snapshot_complete":    false,
			})
		}
		respondJSON(w, response)
		return
	}
	if expected, _ := strconv.ParseInt(r.URL.Query().Get("gameId"), 10, 64); expected > 0 {
		a.postGameSnapshot(client, phase, expected)
	}
	// 实时对局接口观测到大厅/选人或进入对局阶段时同步更新常用英雄名单静默预热状态。
	a.observeSpecialistIdlePrewarmPhase(phase)
	if manualRefresh {
		a.liveSnapshots.invalidate()
		a.clearLiveClientProbe()
		a.clearLiveReconnectSnapshot()
	}
	ctx := r.Context()
	usedCache := false
	if manualRefresh {
		ctx = context.WithValue(ctx, liveCacheHitObserverKey{}, func(hit bool) { usedCache = hit })
	}
	if requestID := r.URL.Query().Get("requestId"); len(requestID) > 0 && len(requestID) <= 80 {
		ctx = context.WithValue(ctx, liveProgressListenerKey{}, func(progress gameplayLiveResponse) {
			if r.Context().Err() != nil {
				return
			}
			data, err := json.Marshal(map[string]any{"type": "live-player-progress", "requestId": requestID, "live": progress})
			if err == nil {
				a.broadcastEvent(string(data))
			}
		})
	}
	response := a.cachedGameplayLive(ctx, client, current, phase)
	a.attachArenaSelfFame(client, &response)
	if manualRefresh && r.Context().Err() == nil {
		a.recordDiagnostic(map[string]any{
			"event":                "live_manual_refresh_served",
			"lcu_phase":            sanitizeDiagnosticGameflowPhase(phase),
			"used_cache":           usedCache,
			"game_id":              response.GameID,
			"resolved_champion_id": response.ResolvedChampionID,
			"snapshot_complete":    gameplayLiveSnapshotComplete(response),
		})
	}
	respondJSON(w, response)
}

func (a *app) loadGameplayLive(ctx context.Context, client *LCUClient, current Summoner, phase string) gameplayLiveResponse {
	liveLoadStarted := time.Now()
	if phase == "InProgress" {
		a.noteArenaRecommendationInProgress()
	}
	response := gameplayLiveResponse{Phase: phase, BenchChampionIDs: []int64{}, SubsetChampionIDs: []int64{}, Capabilities: []EndpointCapability{{Name: "gameflow", Path: "/lol-gameflow/v1/gameflow-phase", State: capabilityAvailable, Count: 1}}}
	if phase != "ChampSelect" && phase != "InProgress" && phase != "GameStart" && phase != "Reconnect" {
		a.stopMayhemSamplerForClient("gameflow-left", client)
		a.clearArenaAllies()
		a.clearLiveClientProbe()
		a.clearLivePositionSnapshot()
		a.clearLiveAutofillSnapshot()
		a.clear_practice_bot_snapshot()
		a.clearLiveHistoryFreshness()
		a.clearLiveRosterRecovery()
		if !isEndOfGamePhase(phase) {
			a.clearLiveReconnectSnapshot()
		}
		return response
	}
	if phase == "ChampSelect" {
		a.clearLiveRosterRecovery()
		a.clearLiveClientProbe()
		a.clearLiveReconnectSnapshot()
	}
	var session lcuGameflowSession
	var sessionRaw []byte
	sessionRaw, sessionErr := client.GetBytesContext(ctx, "/lol-gameflow/v1/session")
	if sessionErr == nil {
		sessionErr = json.Unmarshal(sessionRaw, &session)
	}
	if sessionErr == nil && phase == "GameStart" {
		mode := session.GameData.Queue.GameMode
		if mode == "" {
			mode = session.Map.GameMode
		}
		a.recordLCUGameflowSessionShape(sessionRaw, phase, mode, session.GameData.Queue.ID)
	}
	if sessionErr != nil {
		// 国服部分版本在英雄选择阶段不返回 gameflow session，
		// 继续尝试 champ-select 会话，不要直接放弃整页数据。
		response.Capabilities = append(response.Capabilities, gameplayCapabilityError("gameflow-session", "/lol-gameflow/v1/session", sessionErr))
		if phase != "ChampSelect" {
			a.recordLiveSelfHeroGap(response, nil, sessionErr)
			return response
		}
	}
	rawPlayers := make([]struct {
		player lcuLivePlayer
		team   int64
	}, 0, 10)
	if phase == "ChampSelect" {
		// gameData remains populated with the previous match until the new game
		// starts. Rebuild ChampSelect solely from its own session and lobby.
		response.DroppedStaleGameData = sessionErr == nil
	} else {
		response.GameID = session.GameData.GameID
		response.QueueID = session.GameData.Queue.ID
		response.MapID = session.GameData.Queue.MapID
		if response.MapID == 0 {
			response.MapID = session.Map.ID
		}
		response.GameMode = session.GameData.Queue.GameMode
		if response.GameMode == "" {
			response.GameMode = session.Map.GameMode
		}
		response.QueueLabel = strings.TrimSpace(session.GameData.Queue.ShortName)
		if response.QueueLabel == "" {
			response.QueueLabel = strings.TrimSpace(session.GameData.Queue.Name)
		}
		if response.QueueLabel == "" {
			response.QueueLabel = queueLabel(response.QueueID, response.GameMode, nil)
		}
		var stale int
		rawPlayers, stale, response.DuplicatesDropped = gameflowLiveRoster(session)
		if is_practice_tool_mode(response.QueueID, response.GameMode) {
			// 训练模式仅包含 1 名真人（本人）+ 电脑机器人，过滤 LCU gameData 残留的上一局真人，
			// 避免触发不必要的 SGP SUMMARY/RANKED 请求并防止污染 R339 敌方电脑回填槽位。
			var practice_stale int
			rawPlayers, practice_stale = filter_practice_tool_stale_roster(rawPlayers, current)
			stale += practice_stale
		}
		if stale > 0 {
			a.recordDiagnostic(map[string]any{"event": "stale_team_two_dropped", "count": stale, "queue_id": response.QueueID, "game_id": response.GameID})
		}
		// R345 P9：同一 gameId 经历 Reconnect -> GameStart -> InProgress 时，若已有完整有效名单（含战绩与推荐）
		// 且已覆盖当前 session 中的全部有效真人，直接复用快照不再重拉；
		// InProgress 若仍有 live-client-positions pending，则继续走下方 2999 探测，并由单玩家同局缓存免除重复 SUMMARY/RANKED。
		if (phase == "Reconnect" || phase == "GameStart" || phase == "InProgress") && response.GameID > 0 {
			if reused, ok := a.reusableLiveReconnectSnapshot(client, current.PUUID, response.GameID); ok &&
				(response.QueueID == 0 || reused.QueueID == 0 || response.QueueID == reused.QueueID) &&
				live_reconnect_snapshot_covers_roster(reused, rawPlayers) &&
				(phase != "InProgress" || (!gameplayLivePositionsPending(reused) && (liveTenPlayerRosterQueue(reused.QueueID) || isArenaQueue(reused.QueueID, reused.GameMode)))) {
				reused.Phase = phase
				if (phase == "InProgress" || phase == "Reconnect") && !isArenaQueue(reused.QueueID, reused.GameMode) && is_live_aram_family(reused.QueueID, reused.GameMode, reused.MapID) {
					a.startMayhemSampler(client, reused.GameID, phase)
				}
				a.recordDiagnostic(map[string]any{
					"event":              "live_reconnect_reused",
					"game_id":            reused.GameID,
					"phase":              phase,
					"players":            len(reused.Players),
					"has_recommendation": reused.ClientRecommendation != nil,
				})
				return reused
			}
		}
	}
	response.RawCount = len(rawPlayers)
	mergeAppended := 0
	var localPlayerCellID *int64
	var champSelect lcuChampSelectSession
	var lobbyMembers []lcuLobbyMember
	if phase == "ChampSelect" {
		champSelectRaw, champSelectErr := client.GetBytesContext(ctx, "/lol-champ-select/v1/session")
		if champSelectErr == nil {
			champSelectErr = json.Unmarshal(champSelectRaw, &champSelect)
		}
		if champSelectErr == nil {
			response.champSelectObservedAt = time.Now()
			// 同步选人阶段的备选席、可选子集、Ban 位与计时器，供前端对局页兜底消费。
			response.BenchEnabled = champSelect.BenchEnabled
			response.BenchChampionIDs = champSelectBenchIDs(champSelect)
			response.SubsetChampionIDs = a.readChampSelectSubsetIDs(ctx, client, champSelect)
			response.MyTeamBans, response.TheirTeamBans = extractChampSelectBans(champSelect)
			response.Timer = champSelectTimerFromLCU(champSelect.Timer)
			a.recordChampSelectAutofillShape(champSelect.GameID, champSelect)
			localPlayerCellID = champSelect.LocalPlayerCellID
			beforeMerge := len(rawPlayers)
			rawPlayers = mergeChampSelectPlayers(rawPlayers, champSelect, response.RawCount)
			mergeAppended = len(rawPlayers) - beforeMerge
			response.MergeAppended = mergeAppended
			if response.GameID == 0 {
				response.GameID = champSelect.GameID
			}
			if response.QueueID == 0 {
				response.QueueID = champSelect.QueueID
			}
			lobby_is_custom := false
			{
				var lobby lcuLobby
				if err := client.RequestJSON(ctx, http.MethodGet, "/lol-lobby/v2/lobby", nil, &lobby); err == nil {
					lobbyMembers = lobby.Members
					lobby_is_custom = lobby.GameConfig.IsCustom
					if response.QueueID == 0 {
						response.QueueID = lobby.GameConfig.QueueID
					}
					if response.MapID == 0 {
						response.MapID = lobby.GameConfig.MapID
					}
					if response.GameMode == "" {
						response.GameMode = lobby.GameConfig.GameMode
					}
					response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "lobby", Path: "/lol-lobby/v2/lobby", State: capabilityAvailable, Count: 1})
				} else if response.QueueID == 0 || response.MapID == 0 || response.GameMode == "" {
					response.Capabilities = append(response.Capabilities, gameplayCapabilityError("lobby", "/lol-lobby/v2/lobby", err))
				}
			}
			if is_practice_or_custom_bot_scope(response.QueueID, response.MapID, response.GameMode, lobby_is_custom) {
				// 训练模式与自定义房间选人期按 gameID 缓存电脑槽位，供进入对局但 2999 尚未就绪的载入期回填。
				a.remember_practice_bot_snapshot(response.GameID, extract_champ_select_practice_bots(champSelect, current))
			} else {
				a.clear_practice_bot_snapshot()
			}
			if response.QueueLabel == "" {
				response.QueueLabel = queueLabel(response.QueueID, response.GameMode, nil)
			}
			if isArenaChampSelectMode(response.GameMode) {
				if sessionErr == nil && session.GameData.GameID > 0 && session.GameData.GameID == champSelect.GameID {
					// R263 P1：同一局的 gameflow 组队编号，进入对局后优先使用。
					rows, _, _ := gameflowLiveRoster(session)
					a.rememberArenaChampSelectSignals(champSelect.GameID, rows)
				}
				a.rememberArenaChampOrder(client, champSelect)
				rawPlayers, _ = filterArenaChampSelectPlayers(rawPlayers)
				response.ChampSelectNotice = arenaChampSelectNotice
				a.rememberArenaAllies(rawPlayers)
				a.arenaAlliesMu.Lock()
				a.arenaAllyGameID = response.GameID
				a.arenaAlliesMu.Unlock()
				a.persistArenaSquad(response.GameID)
			} else {
				a.clearArenaAllies()
			}
			a.recordLCUChampSelectSessionShape(champSelectRaw, phase, response.GameMode, response.QueueID)
			response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "champ-select", Path: "/lol-champ-select/v1/session", State: capabilityAvailable, Count: len(champSelect.MyTeam) + len(champSelect.TheirTeam)})
		} else {
			response.Capabilities = append(response.Capabilities, gameplayCapabilityError("champ-select", "/lol-champ-select/v1/session", champSelectErr))
		}
		if currentChampionID, err := loadCurrentChampionID(client); err == nil {
			response.CurrentChampionID = currentChampionID
			count := 0
			if currentChampionID > 0 {
				count = 1
			}
			response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "current-champion", Path: "/lol-champ-select/v1/current-champion", State: capabilityAvailable, Count: count})
		} else {
			response.Capabilities = append(response.Capabilities, gameplayCapabilityError("current-champion", "/lol-champ-select/v1/current-champion", err))
		}
	}
	if sessionErr == nil {
		a.recordLCUGameflowSessionShape(sessionRaw, phase, response.GameMode, response.QueueID)
	}
	if reason, unsupported := gameplayLiveUnsupportedReason(response.GameMode); unsupported {
		response.Available = true
		response.Unsupported = true
		response.UnsupportedReason = reason
		response.Players = []gameplayLivePlayer{}
		return response
	}
	if sessionErr != nil && len(rawPlayers) == 0 && response.CurrentChampionID <= 0 {
		return response
	}
	response.Available = true
	if phase == "ChampSelect" && isArenaQueue(response.QueueID, response.GameMode) {
		a.prewarmLockedArena(champSelect, response.QueueID, response.GameMode)
	}
	rawPlayers = a.supplementLiveGSMRoster(ctx, client, current, &response, rawPlayers)
	arenaMode := isArenaQueue(response.QueueID, response.GameMode)
	tagSource := "live"
	if arenaMode {
		tagSource = "arena"
	}
	aramMode := isARAMFamilyGameMode(response.GameMode)
	switch queueModeGroupFor(response.QueueID, response.GameMode, response.MapID) {
	case "aram", "hextech-aram", "hextech-classic":
		aramMode = true
	}
	// Begin recommendations before the ten-player identity/history fan-out.
	seed := liveRecommendationSeed{ChampionID: response.CurrentChampionID, QueueID: response.QueueID, MapID: response.MapID, GameMode: response.GameMode}
	for _, raw := range rawPlayers {
		ref := gameplayReference{ClientIdentity: true, PlayerRef: visibleLivePlayerReference(raw.player), SummonerID: raw.player.SummonerID}
		if gameplayLivePlayerIsCurrent(ref, current.PUUID, raw.player.CellID, localPlayerCellID) {
			if seed.ChampionID <= 0 {
				seed.ChampionID = raw.player.ChampionID
			}
			seed.Position = normalizeGameflowPosition(raw.player.SelectedPosition, raw.player.SelectedRole)
			if (aramMode || arenaMode) && seed.Position == "" && normalizePosition(raw.player.SelectedPosition, raw.player.SelectedRole) == "other" {
				seed.Position = "other"
			}
			break
		}
	}
	if arenaMode && phase == "ChampSelect" {
		a.prewarmLockedArena(champSelect, response.QueueID, response.GameMode)
	} else {
		a.liveRecommendationPrewarmer.warm(seed)
	}
	if arenaMode {
		a.noteArenaPhaseRoster(client, &response)
	}
	if arenaMode {
		a.restoreArenaSquad(response.GameID)
	}
	a.arenaAlliesMu.RLock()
	staleAllies := a.arenaAllyGameID != 0 && a.arenaAllyGameID != response.GameID
	a.arenaAlliesMu.RUnlock()
	if staleAllies {
		a.clearArenaAllies()
	}
	// Some ChampSelect sessions expose gameId=0 until GameStart. Bind the
	// remembered identities once the real ID appears, before any restart.
	if arenaMode && response.GameID > 0 {
		a.arenaAlliesMu.Lock()
		bindSquad := a.arenaAllyGameID == 0 && len(a.arenaAllyPlayers) > 0
		if bindSquad {
			a.arenaAllyGameID = response.GameID
		}
		a.arenaAlliesMu.Unlock()
		if bindSquad {
			a.persistArenaSquad(response.GameID)
		}
	}
	practice_bot_scope := phase != "ChampSelect" && is_practice_or_custom_bot_scope(response.QueueID, response.MapID, response.GameMode, session.GameData.IsCustomGame)
	var liveClientSnapshotValue liveClientSnapshot
	if phase == "InProgress" || phase == "Reconnect" {
		expectedArenaPlayers := 0
		if arenaMode {
			expectedArenaPlayers = liveGSMRosterSize(response.QueueID)
			if expectedArenaPlayers == 0 {
				expectedArenaPlayers = max(6, len(rawPlayers))
			}
		}
		liveClientSnapshotValue, _ = a.live_client_snapshot_for_game_with_options(ctx, response.GameID, phase, expectedArenaPlayers, []int64{response.QueueID}, practice_bot_scope, len(rawPlayers))
	}

	if phase == "InProgress" || phase == "Reconnect" || phase == "GameStart" {
		a.prepareLiveRosterRecovery(client, response.GameID)
	}
	a.observeLiveHistoryGame(client, phase, response.GameID, response.QueueID)
	freshness := a.liveHistoryFreshnessForGame(client, response.GameID, response.QueueID)
	names := a.overviewChampionNames(ctx)
	if arenaMode {
		rawPlayers = a.restoreArenaIdentityRoster(&response, rawPlayers)
		rawPlayers = a.recoverArenaPlayerList(ctx, client, &response, rawPlayers, liveClientSnapshotValue, names)
	}
	recoveredPositionStart := len(rawPlayers)
	if (phase == "InProgress" || phase == "Reconnect") && len(rawPlayers) < 10 {
		scope := liveRosterRecoveryScope{response.GameID, response.QueueID, phase, response.RawCount}
		if liveTenPlayerRosterQueue(response.QueueID) {
			var appended int
			rawPlayers, appended, _, _ = a.recoverClassicLiveRoster(ctx, client, current, rawPlayers, liveClientSnapshotValue, names, liveAnonymousRosterQueue(response.QueueID), scope)
			response.MergeAppended += appended
		} else {
			a.recordUnsupportedLiveRosterQueue(client, scope, len(liveClientSnapshotValue.RosterPlayers))
		}
	}
	var duplicates int
	rawPlayers, duplicates = deduplicateLiveRoster(rawPlayers)
	response.DuplicatesDropped += duplicates
	liveClientPositions := make([]string, len(rawPlayers))
	response.Players = make([]gameplayLivePlayer, len(rawPlayers))
	premadeInputs := make([]livePremadeInput, len(rawPlayers))
	ranksFinishedAt := make([]time.Time, len(rawPlayers))
	matchesFinishedAt := make([]time.Time, len(rawPlayers))
	enrichmentStarted := time.Now()
	var wait sync.WaitGroup
	concurrency := liveRosterConcurrency
	if a.liveRosterConcurrencyOverride > 0 {
		concurrency = a.liveRosterConcurrencyOverride
	}
	semaphore := make(chan struct{}, concurrency)
	historyResults := make([]livePlayerMatchesResult, len(rawPlayers))
	progress := response
	progress.Players = make([]gameplayLivePlayer, len(rawPlayers))
	for index, raw := range rawPlayers {
		ref := liveGameplayReference(client, raw.player)
		summoner := summonerFromGameplayReference(ref)
		hidden, unresolved := livePlayerIdentityFlags(raw.player.NameVisibilityType, summoner.GameName, summoner.DisplayName)
		self := gameplayLivePlayerIsCurrent(ref, current.PUUID, raw.player.CellID, localPlayerCellID)
		progressLocked := raw.player.ChampionLocked || (phase != "ChampSelect" && raw.player.ChampionID > 0)
		progress.Players[index] = gameplayLivePlayer{CellID: raw.player.CellID, gameplayPlayer: gameplayPlayer{Taggable: !ref.TagBlocked && (ref.GameName != "" || ref.DisplayName != ""), PlayerRef: a.registerGameplayReferenceDetails(ref, tagSource), DisplayName: gameplayDisplayName(summoner), GameName: summoner.GameName, TagLine: summoner.TagLine, ProfileIconID: summoner.ProfileIconID, Hidden: hidden, IsCurrent: self, Region: ref.Region}, TeamID: raw.team, IsAlly: self || arenaMode && phase == "ChampSelect", IdentityUnresolved: unresolved, ChampionID: raw.player.ChampionID, Bravery: arenaMode && phase == "ChampSelect" && (self || raw.team == 100) && (raw.player.ChampionID == -3 || raw.player.ChampionPickIntent == -3 || raw.player.Bravery), ChampionPickPending: raw.player.ChampionPickPending, ChampionPickIntent: positiveChampionPickIntent(raw.player.ChampionPickIntent), ChampionLocked: progressLocked, ChampionName: championName(names, raw.player.ChampionID), Position: normalizeGameflowPosition(raw.player.SelectedPosition, raw.player.SelectedRole), Spell1ID: raw.player.Spell1ID, Spell2ID: raw.player.Spell2ID, HistoryState: "pending"}
	}
	if shouldInferEnemyLanes(phase, response.MapID, response.QueueID, response.GameMode) {
		inferEnemyLanePositions(phase, progress.Players, a.cachedChampionLaneSharesLookup())
	}
	var progressMu sync.Mutex
	publishLiveProgress(ctx, progress)
	playerMS := make([]int64, len(rawPlayers))
	playersPublishedAt := make([]time.Time, len(rawPlayers))
	reused_players_flags := make([]bool, len(rawPlayers))
	for index := range rawPlayers {
		wait.Add(1)
		go func(index int) {
			defer a.recoverPanic("gameplay.loadGameplayLive.1")

			defer wait.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			playerStarted := time.Now()
			raw := rawPlayers[index]
			reference := liveGameplayReference(client, raw.player)
			profileIsCurrent := gameplayLivePlayerIsCurrent(reference, current.PUUID, raw.player.CellID, localPlayerCellID)
			if profileIsCurrent && validPlayerReference(current.PUUID) {
				reference.PlayerRef, reference.AlternatePlayerRef = current.PUUID, ""
			}
			summoner := summonerFromGameplayReference(reference)
			visibility := raw.player.NameVisibilityType
			var ranks []gameplayRank
			var matches []gameplayMatch
			historyResult := livePlayerMatchesResult{}
			var playerRef string
			var validRef bool
			var isCurrent bool
			var isAlly bool
			reused_from_same_game := false
			if phase != "ChampSelect" && response.GameID > 0 && validPlayerReference(reference.PlayerRef) {
				if cached_entry, ok := a.lookup_live_game_player_reuse(client, current.PUUID, response.GameID, response.QueueID, reference.PlayerRef); ok {
					// 同一 gameId 已有该玩家已加载的资料、段位与战绩，直接复用避免重连后重复拉取 SUMMARY/RANKED。
					reused_from_same_game = true
					reused_players_flags[index] = true
					summoner = cached_entry.summoner
					reference = mergeGameplayReferences(cached_entry.reference, reference)
					visibility = cached_entry.visibility
					playerRef = reference.PlayerRef
					validRef = validPlayerReference(playerRef)
					isCurrent = gameplayLivePlayerIsCurrent(reference, current.PUUID, raw.player.CellID, localPlayerCellID)
					if isCurrent && validPlayerReference(current.PUUID) {
						playerRef = current.PUUID
						reference.PlayerRef = playerRef
						validRef = true
					}
					isAlly = isCurrent || (arenaMode && a.isRememberedArenaAlly(raw.player))
					ranks = cached_entry.ranks
					historyResult = cached_entry.history_result
					matches = cached_entry.matches
					historyResults[index] = historyResult
				}
			}
			if !reused_from_same_game {
				var loaded Summoner
				var capability EndpointCapability
				if profileIsCurrent {
					// Like the self overview, use the authenticated account identity;
					// a champ-select cell alias must not trigger an unrelated SGP query.
					loaded, capability = loadGameplaySummonerContext(ctx, client, reference)
					if gameplaySummonerHasName(current) {
						loaded = mergeSummonerIdentity(current, loaded)
						capability.State = capabilityAvailable
					}
				} else {
					loaded, capability = a.loadLiveGameplaySummoner(ctx, client, reference)
				}
				if capability.State == capabilityAvailable {
					// HIDDEN describes the source row, not a successfully resolved profile.
					if gameplaySummonerHasName(loaded) {
						if strings.EqualFold(strings.TrimSpace(visibility), "HIDDEN") {
							// The source may contain a champion alias. Never merge it back
							// over the queried account's name or attach its tag to that name.
							summoner.GameName, summoner.TagLine, summoner.DisplayName = "", "", ""
							reference.GameName, reference.TagLine, reference.DisplayName = "", "", ""
						}
						visibility = "UNHIDDEN"
					}
					summoner = mergeSummonerIdentity(loaded, summoner)
					freshReference := gameplayReferenceFromSummoner(summoner)
					// A queried profile may reveal data for loading history during selection,
					// but only a public live row or a verified in-game profile clears tags.
					if phase != "ChampSelect" && gameplaySummonerHasName(loaded) {
						freshReference.TagVisibilityKnown = true
						freshReference.TagBlocked = false
					}
					reference = mergeGameplayReferences(freshReference, reference)
				}
				playerRef = reference.PlayerRef
				validRef = validPlayerReference(playerRef)
				isCurrent = gameplayLivePlayerIsCurrent(reference, current.PUUID, raw.player.CellID, localPlayerCellID)
				if isCurrent && validPlayerReference(current.PUUID) {
					playerRef = current.PUUID
					reference.PlayerRef = playerRef
					validRef = true
				}
				isAlly = isCurrent || (arenaMode && (phase == "ChampSelect" || a.isRememberedArenaAlly(raw.player)))
				if validRef {
					// Rank and recent-history reads are independent once the player identity
					// is resolved. Running them together shortens the live-page critical path.
					var enrichment sync.WaitGroup
					enrichment.Add(2)
					go func() {
						defer a.recoverPanic("gameplay.loadGameplayLive.2")

						defer enrichment.Done()
						ranks = append([]gameplayRank(nil), a.livePlayerRankScore(ctx, client, response.GameID, playerRef, isCurrent, reference.ServerID, summoner.Privacy).ranks...)
						ranksFinishedAt[index] = time.Now()
					}()
					go func() {
						defer a.recoverPanic("gameplay.loadGameplayLive.3")

						defer enrichment.Done()
						historyResult = a.livePlayerMatchesForGame(ctx, client, reference, playerRef, isCurrent, names, freshness, raw.team, -1)
						historyResults[index] = historyResult
						matches = historyResult.Matches
						matchesFinishedAt[index] = time.Now()
						// History can render while ranked information is still loading.
						progressMu.Lock()
						early := progress.Players[index]
						early.ModeStats, early.RecentGames = liveRecentPlayerStats(matches, playerRef, response.QueueID)
						early.HistoryState = liveHistoryState(validRef, historyResult)
						if response.QueueID == 420 || response.QueueID == 440 {
							early.RecentRankedRecord = recentRankedRecord(early.RecentGames)
						}
						if arenaMode {
							early.ArenaRecord = liveArenaRecord(matches, playerRef, response.QueueID)
						}
						progress.Players[index] = early
						if liveResultServiceDown(historyResult) {
							progress.HistoryServiceDown = true
						}
						playersPublishedAt[index] = time.Now()
						publishLiveProgress(ctx, progress)
						progressMu.Unlock()
						if arenaMode {
							// R263 P2.2：首屏 10 局已推送，再补到 30 局。
							matches = a.extendLiveArenaHistory(ctx, client, reference, playerRef, names, response.GameID, response.QueueID, historyResult)
						}
					}()
					enrichment.Wait()
				}
			}
			var soloRank, flexRank *gameplayRank
			for rankIndex := range ranks {
				switch ranks[rankIndex].QueueType {
				case "RANKED_SOLO_5x5":
					if soloRank == nil {
						soloRank = &ranks[rankIndex]
					}
				case "RANKED_FLEX_SR":
					if flexRank == nil {
						flexRank = &ranks[rankIndex]
					}
				}
			}
			rank := livePreferredRank(soloRank, flexRank)
			modeStats, recentGames := liveRecentPlayerStats(matches, playerRef, response.QueueID)
			displayChampionID := raw.player.ChampionID
			if displayChampionID <= 0 {
				displayChampionID = raw.player.ChampionPickIntent
			}
			if raw.player.ChampionPickPending || raw.player.ChampionPickIntent < 0 {
				displayChampionID = -3
			}
			locked := raw.player.ChampionLocked || (phase != "ChampSelect" && raw.player.ChampionID > 0)
			var rankedRecord *gameplayRecentRecord
			if response.QueueID == 420 || response.QueueID == 440 {
				rankedRecord = recentRankedRecord(recentGames)
			}
			hidden, identityUnresolved := livePlayerIdentityFlags(visibility, summoner.GameName, summoner.DisplayName)
			if !reused_from_same_game && ctx.Err() == nil && phase != "ChampSelect" && response.GameID > 0 && validRef && !hidden && !identityUnresolved && (historyResult.State == "ok" || historyResult.State == "empty") {
				// 单人成功加载后写入同局复用缓存，即使整局名单尚不完整（如缺 1 人或 1 人失败），
				// 后续重连或补位也只拉缺失者，不对已成功加载的玩家重发 SUMMARY/RANKED。
				a.remember_live_game_player_reuse(client, current.PUUID, response.GameID, response.QueueID, playerRef, live_game_player_cache_entry{
					summoner:       summoner,
					reference:      reference,
					visibility:     visibility,
					ranks:          ranks,
					history_result: historyResult,
					matches:        matches,
				})
			}
			response.Players[index] = gameplayLivePlayer{CellID: raw.player.CellID, gameplayPlayer: gameplayPlayer{PlayerRef: playerRef, DisplayName: gameplayDisplayName(summoner), GameName: summoner.GameName, TagLine: summoner.TagLine, ProfileIconID: summoner.ProfileIconID, SummonerLevel: summoner.SummonerLevel, Hidden: hidden, PrivateHistory: strings.EqualFold(strings.TrimSpace(summoner.Privacy), "PRIVATE"), Autofill: raw.player.IsAutofilled, IsCurrent: isCurrent, reference: reference}, IdentityUnresolved: identityUnresolved, TeamID: raw.team, IsAlly: isAlly, Bravery: arenaMode && phase == "ChampSelect" && (isCurrent || isAlly) && (raw.player.ChampionID == -3 || raw.player.ChampionPickIntent == -3 || raw.player.Bravery), ChampionID: raw.player.ChampionID, ChampionPickIntent: positiveChampionPickIntent(raw.player.ChampionPickIntent), ChampionPickPending: raw.player.ChampionPickPending || raw.player.ChampionPickIntent < 0, ChampionLocked: locked, ChampionName: championName(names, displayChampionID), Position: normalizeGameflowPosition(raw.player.SelectedPosition, raw.player.SelectedRole), Spell1ID: raw.player.Spell1ID, Spell2ID: raw.player.Spell2ID, Rank: rank, ModeStats: modeStats, HistoryState: liveHistoryState(validRef, historyResult), RecentGames: recentGames, RecentRankedRecord: rankedRecord, RecentPositions: liveRecentPositions(matches, playerRef, response.QueueID)}
			response.Players[index].SoloRank, response.Players[index].FlexRank = soloRank, flexRank
			if arenaMode {
				response.Players[index].ArenaRecord = liveArenaRecord(matches, playerRef, response.QueueID)
			}
			a.rememberLiveMatches(response.GameID, playerRef, matches)
			if aramMode || arenaMode {
				// Unknown non-lane modes have historically rendered "other".
				if response.Players[index].Position == "" && normalizePosition(raw.player.SelectedPosition, raw.player.SelectedRole) == "other" {
					response.Players[index].Position = "other"
				}
			}
			if response.Players[index].Position != "" {
				response.Players[index].positionSource = "gameflow"
				if index >= recoveredPositionStart {
					response.Players[index].positionSource = "liveclient"
				}
			}

			premadeInputs[index] = livePremadeInput{TeamID: raw.team, TeamParticipantID: raw.player.TeamParticipantID, Matches: cloneGameplayMatches(matches)}
			playerMS[index] = time.Since(playerStarted).Milliseconds()
			ready := response.Players[index]
			ready.PlayerRef = a.registerGameplayReferenceDetails(ready.reference, tagSource)
			_, ready.Taggable = a.visibleTagReference(ready.PlayerRef)
			progressMu.Lock()
			ready.InferredPosition = progress.Players[index].InferredPosition
			progress.Players[index] = ready
			if playersPublishedAt[index].IsZero() {
				playersPublishedAt[index] = time.Now()
			}
			publishLiveProgress(ctx, progress)
			progressMu.Unlock()
		}(index)
	}
	wait.Wait()
	arenaInputs := map[string]arenaPremadeInput{}
	if arenaMode {
		for index, raw := range rawPlayers {
			if ref := response.Players[index].reference.PlayerRef; validPlayerReference(ref) {
				arenaInputs[ref] = arenaPremadeInput{TeamParticipantID: raw.player.TeamParticipantID, Matches: premadeInputs[index].Matches}
			}
		}
	}
	historyByRef := make(map[string]livePlayerMatchesResult, len(historyResults))
	for index, player := range response.Players {
		historyByRef[player.reference.PlayerRef] = historyResults[index]
	}
	phaseMilliseconds := func(finished []time.Time) int64 {
		var latest time.Time
		for _, value := range finished {
			if value.After(latest) {
				latest = value
			}
		}
		if latest.IsZero() {
			return 0
		}
		return latest.Sub(enrichmentStarted).Milliseconds()
	}
	ranksMS, matchesMS := phaseMilliseconds(ranksFinishedAt), phaseMilliseconds(matchesFinishedAt)
	positionMatchSources := liveClientPositionMatchSourceCounts(nil)
	// R116-D P1-4 阶段一：本人已出装备的识别结果。只在真的解析到 playerlist
	// 时记录（len(OrderedIdentities) > 0），否则「探测失败」会在日志里伪装成
	// 「解析到 0 件装备」，两种情况的真机判读结论完全相反。
	itemsProbeUsable := len(liveClientSnapshotValue.OrderedIdentities) > 0
	var selfItems []liveClientItem
	selfItemsSource := ""
	selfItemsMatched := false
	for index, raw := range rawPlayers {
		player := response.Players[index]
		summonerNames, riotIDs := livePlayerIdentityValues(raw.player, player)
		position, source := liveClientPositionForIdentities(liveClientSnapshotValue, summonerNames, riotIDs)
		liveClientPositions[index] = position
		if source != "" {
			positionMatchSources[source]++
		}
		if itemsProbeUsable && player.IsCurrent {
			selfItems, selfItemsSource = liveClientItemsForIdentities(liveClientSnapshotValue, summonerNames, riotIDs)
			selfItemsMatched = selfItemsSource != ""
		}
	}
	if itemsProbeUsable {
		a.recordLiveClientItemsParsed(response.GameID, phase, liveClientSnapshotValue, selfItemsMatched, selfItemsSource, selfItems)
	}
	a.finalizeLiveClientPlayerListShape(response.GameID, positionMatchSources["summonerName"]+positionMatchSources["riotId"], positionMatchSources)
	if arenaMode {
		a.recordArenaMissingSession(current, &response, liveClientSnapshotValue)
		// R263 P1：小队卡片本身已表达归属，不再在卡片下方重复说明横幅。
		a.markRememberedArenaSquad(&response)
	}
	a.applyLivePremades(response.GameID, response.Players, premadeInputs, phase, arenaMode, lobbyMembers)
	if arenaMode && (phase == "GameStart" || phase == "InProgress" || phase == "Reconnect") {
		sessionPlayers := make([]lcuLivePlayer, len(rawPlayers))
		for i := range rawPlayers {
			sessionPlayers[i] = rawPlayers[i].player
		}
		a.markArenaGroupingAttempt(client, &response)
		a.compareArenaChampOrder(client, &response, sessionPlayers, liveClientSnapshotValue)
		a.applyArenaLiveGrouping(client, current, &response, sessionPlayers, liveClientSnapshotValue)
		a.goSafe("gameplay.loadGameplayLive.4", func() { a.sampleArenaAllGameData(ctx, response.GameID) })
	}
	deduplicateLiveResponse(&response)
	if arenaMode {
		a.markRememberedArenaSquad(&response)
		a.applyArenaPremadeSquads(&response, arenaInputs)
	}
	// R116-探测（一次性侦察，工单 P1 第 1 条）：海斗（KIWI/ARAM_MAYHEM）此前不满足上面的
	// arenaMode 条件，live_client_allgamedata_shape 在海斗下从未被观测过。这里只把既有诊断
	// 埋点扩大到海斗模式，不新增任何用户可见功能；探测结论落盘后按工单 P1 第 4 条评估保留/删除。
	if aramMode && !arenaMode && (phase == "InProgress" || phase == "Reconnect") {
		a.startMayhemSampler(client, response.GameID, phase)
	}

	proIndex := a.proIdentitySnapshot()
	for index := range response.Players {
		player := &response.Players[index]
		player.ProPlayer = a.matchProIdentity(proIndex, "live", player.reference, response.GameID)
		player.PlayerRef = a.registerGameplayReferenceDetails(player.reference, tagSource)
		_, player.Taggable = a.visibleTagReference(player.PlayerRef)
	}
	snapshotStats := livePositionSnapshotStats{}
	if phase == "ChampSelect" {
		a.rememberLivePositionSnapshot(response.GameID, response.Players)
		a.rememberLiveAutofillSnapshot(response.GameID, response.Players)
		snapshotStats = a.livePositionSnapshotStats()
	} else if phase == "InProgress" || phase == "Reconnect" {
		snapshotStats = a.applyLivePositionSnapshot(response.GameID, response.Players)
		a.applyLiveAutofillSnapshot(response.GameID, response.Players)
		// Position source priority is deliberate: Live Client Data is the only
		// in-game source covering self, allies, and opponents. Champ-select's
		// snapshot remains the fallback, followed by gameflow selectedPosition.
		for index, position := range liveClientPositions {
			if position != "" {
				response.Players[index].Position = position
				response.Players[index].positionSource = "liveclient"
			}
		}
	}
	if practice_bot_scope {
		// 独立通道：仅对训练模式与自定义对局回填缺失的 AI 电脑，绝不触碰 recoverClassicLiveRoster 的排位匿名逻辑。
		bot_appended := 0
		if phase == "InProgress" || phase == "Reconnect" {
			bot_appended = a.append_practice_live_client_bots(&response, current, rawPlayers, liveClientSnapshotValue, names)
			if bot_appended == 0 && !live_client_snapshot_has_bot(liveClientSnapshotValue) {
				// 2999 尚未启动或未返回电脑名单的载入期内，使用同 gameID 选人期电脑快照补齐。
				bot_appended = a.append_practice_champ_select_snapshot_bots(&response, names)
			}
		} else if phase == "GameStart" {
			bot_appended = a.append_practice_champ_select_snapshot_bots(&response, names)
		}
		response.MergeAppended += bot_appended
	}
	if shouldInferEnemyLanes(phase, response.MapID, response.QueueID, response.GameMode) {
		lane_shares_lookup := a.cachedChampionLaneSharesLookup()
		inferEnemyLanePositions(phase, response.Players, lane_shares_lookup)
		if practice_bot_scope {
			infer_practice_ally_bot_lanes(phase, response.Players, lane_shares_lookup)
		}
	}
	if !aramMode && !arenaMode && (response.MapID == 11 || response.GameMode == "CLASSIC") && (phase == "InProgress" || phase == "Reconnect") && len(response.Players) > 0 {
		positionsReady := true
		if practice_bot_scope && len(liveClientSnapshotValue.RosterPlayers) > 0 && (is_practice_tool_mode(response.QueueID, response.GameMode) || live_client_snapshot_has_bot(liveClientSnapshotValue)) {
			// 训练模式与含电脑自定义对局里真人位置通常为 OTHER，一旦 2999 已返回名单即保持探测结果稳定。
			positionsReady = true
		} else {
			for _, player := range response.Players {
				if player.positionSource != "liveclient" || !isStandardLivePosition(player.Position) {
					positionsReady = false
					break
				}
			}
		}
		if !positionsReady {
			response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "live-client-positions", Path: "/liveclientdata/playerlist", State: capabilityPending})
			// A ten-player playerlist can arrive before its position fields. Do
			// not keep such a partial successful probe for the rest of the game.
			a.liveClientProbeMu.Lock()
			if a.liveClientProbe.GameID == response.GameID {
				a.liveClientProbe.Succeeded = false
			}
			a.liveClientProbeMu.Unlock()
		}
	}
	response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "live-player-analysis", Path: "本机召唤师、排位与战绩接口", State: capabilityAvailable, Count: len(response.Players)})
	slots := liveHistoryRosterSlots(response.Players, !aramMode && !arenaMode && (response.MapID == 11 || response.GameMode == "CLASSIC"))
	for index, player := range response.Players {
		ref := player.reference.PlayerRef
		if validPlayerReference(ref) {
			loaded, queried := historyByRef[ref]
			if !queried {
				// Arena can append a corroborated squad member after enrichment.
				// Report the absence of a read without fabricating a history window.
				loaded = livePlayerMatchesResult{State: player.HistoryState, Source: "none"}
			}
			a.recordLiveHistoryFreshness(loaded, ref, player.IsCurrent, freshness, player.TeamID, slots[index])
		}
	}
	a.recordLiveRosterShape(response)
	a.recordDiagnostic(livePositionShapeDiagnostic(response, session, champSelect, current, snapshotStats))
	recommendationChampionID, recommendationPosition := gameplayLiveRecommendationTargetWithChampSelect(response.Players, response.CurrentChampionID, champSelect)
	response.ResolvedChampionID = recommendationChampionID
	if recommendationChampionID > 0 {
		var recommendation *gameplayRecommendation
		var abilities []gameplayChampionAbility
		var recommendationErr, abilitiesErr error
		reused_rec := false
		if phase != "ChampSelect" && response.GameID > 0 {
			if cached_rec, ok := a.lookup_live_game_recommendation_reuse(client, current.PUUID, response.GameID, recommendationChampionID, recommendationPosition, response.MapID); ok {
				recommendation = cached_rec.recommendation
				abilities = cached_rec.abilities
				reused_rec = true
			}
		}
		if !reused_rec {
			var recommendationWait sync.WaitGroup
			recommendationWait.Add(2)
			go func() {
				defer a.recoverPanic("gameplay.loadGameplayLive.5")

				defer recommendationWait.Done()
				recommendation, recommendationErr = loadClientRecommendation(client, recommendationChampionID, recommendationPosition, response.MapID)
			}()
			go func() {
				defer a.recoverPanic("gameplay.loadGameplayLive.6")

				defer recommendationWait.Done()
				abilities, abilitiesErr = a.loadChampionAbilitiesWithFallback(ctx, client, recommendationChampionID)
			}()
			recommendationWait.Wait()
			if ctx.Err() == nil && phase != "ChampSelect" && response.GameID > 0 && recommendationErr == nil && abilitiesErr == nil {
				a.remember_live_game_recommendation_reuse(client, current.PUUID, response.GameID, recommendationChampionID, recommendationPosition, response.MapID, recommendation, abilities)
			}
		}
		if recommendationErr == nil {
			response.ClientRecommendation = recommendation
			// 无分路或 other 位置返回 nil, nil 时没有客户端推荐符文，不得误报为可用（Count: 1）。
			if recommendation != nil {
				response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "client-rune-recommendation", Path: "/lol-perks/v1/recommended-pages/...", State: capabilityAvailable, Count: 1})
			}
		} else {
			response.Capabilities = append(response.Capabilities, gameplayCapabilityError("client-rune-recommendation", "/lol-perks/v1/recommended-pages/...", recommendationErr))
		}
		if abilitiesErr == nil {
			response.ChampionAbilities = abilities
			response.Capabilities = append(response.Capabilities, EndpointCapability{Name: "champion-abilities", Path: "/lol-game-data/assets/v1/champions/{id}.json", State: capabilityAvailable, Count: len(abilities)})
		} else {
			response.Capabilities = append(response.Capabilities, gameplayCapabilityError("champion-abilities", "/lol-game-data/assets/v1/champions/{id}.json", abilitiesErr))
		}
	}
	var sgpMS, lcuMS, slowestPlayerMS, firstPlayerMS int64
	lcuPlayers := 0
	for i, result := range historyResults {
		if liveResultServiceDown(result) {
			response.HistoryServiceDown = true
		}
		if result.Evidence != nil {
			sgpMS = max(sgpMS, result.Evidence.SGPMS)
			lcuMS = max(lcuMS, result.Evidence.LCUMS)
			if result.Evidence.LCURequested {
				lcuPlayers++
			}
		}
		slowestPlayerMS = max(slowestPlayerMS, playerMS[i])
		// deduplicateLiveResponse 去重后 response.Players 长度可能小于 historyResults，需做下标边界保护。
		if i < len(response.Players) && len(response.Players[i].RecentGames) > 0 && !playersPublishedAt[i].IsZero() {
			elapsed := playersPublishedAt[i].Sub(liveLoadStarted).Milliseconds()
			if firstPlayerMS == 0 || elapsed < firstPlayerMS {
				firstPlayerMS = elapsed
			}
		}
	}
	reused_players_total := 0
	for _, flag := range reused_players_flags {
		if flag {
			reused_players_total++
		}
	}
	a.recordDiagnostic(map[string]any{
		"sgp_ms": sgpMS, "lcu_ms": lcuMS, "slowest_player_ms": slowestPlayerMS, "first_player_ms": firstPlayerMS, "lcu_players": lcuPlayers,
		"reused_players": reused_players_total,
		"event":          "live_load_cost", "players": len(response.Players), "concurrency": concurrency,
		"ranks_ms": ranksMS, "matches_ms": matchesMS, "total_ms": time.Since(liveLoadStarted).Milliseconds(),
	})
	a.recordLiveSelfHeroGap(response, sessionRaw, nil)
	a.rememberTaggedLivePlayers(response)
	if (phase == "InProgress" || phase == "Reconnect") && response.GameID > 0 {
		a.rememberLiveReconnectSnapshot(client, current.PUUID, response)
	}
	return response
}

type liveReconnectSnapshotEntry struct {
	client   *LCUClient
	identity string
	snapshot gameplayLiveResponse
	at       time.Time
}

var liveReconnectSnapshots struct {
	mu      sync.Mutex
	entries map[*app]liveReconnectSnapshotEntry
}

func cloneLiveResponseForReconnect(src gameplayLiveResponse) gameplayLiveResponse {
	out := src
	if src.Players != nil {
		out.Players = append([]gameplayLivePlayer(nil), src.Players...)
	}
	if src.Capabilities != nil {
		out.Capabilities = append([]EndpointCapability(nil), src.Capabilities...)
	}
	if src.ChampionAbilities != nil {
		out.ChampionAbilities = append([]gameplayChampionAbility(nil), src.ChampionAbilities...)
	}
	if src.BenchChampionIDs != nil {
		out.BenchChampionIDs = append([]int64(nil), src.BenchChampionIDs...)
	}
	if src.SubsetChampionIDs != nil {
		out.SubsetChampionIDs = append([]int64(nil), src.SubsetChampionIDs...)
	}
	return out
}

// liveSnapshotReusableForReconnect 判断缓存快照是否已包含该局完整的有效名单、战绩与推荐，可供短暂 Reconnect 复用。
// 注意：对局结束经过短暂 Reconnect 时游戏进程往往已退出（2999 端口不可达），因此不因 live-client-positions pending 而否定已完整的十人名单与推荐。
func liveSnapshotReusableForReconnect(snapshot gameplayLiveResponse) bool {
	if snapshot.GameID <= 0 || !snapshot.Available || len(snapshot.Players) == 0 {
		return false
	}
	// 若当前玩家尚未识别出有效英雄，说明局内快照不完整，Reconnect 时必须重新拉取恢复。
	if snapshot.ResolvedChampionID <= 0 {
		return false
	}
	if arenaLiveIdentityPending(snapshot) {
		return false
	}
	if liveTenPlayerRosterQueue(snapshot.QueueID) {
		teams := map[int64]int{}
		for _, player := range snapshot.Players {
			if player.Hidden || player.IdentityUnresolved {
				return false
			}
			teams[player.TeamID]++
		}
		if teams[100] != 5 || teams[200] != 5 || len(snapshot.Players) != 10 {
			return false
		}
	}
	for _, player := range snapshot.Players {
		if player.HistoryState == "pending" || player.HistoryState == "failed" {
			return false
		}
	}
	if isArenaQueue(snapshot.QueueID, snapshot.GameMode) && !snapshot.ArenaGrouped && !(snapshot.ArenaGroupingUnavailable && !snapshot.ArenaGroupingRetryable) {
		return false
	}
	if snapshot.ResolvedChampionID > 0 && snapshot.ClientRecommendation == nil && len(snapshot.ChampionAbilities) == 0 {
		hasRecCap := false
		for _, cap := range snapshot.Capabilities {
			if cap.Name == "client-rune-recommendation" || cap.Name == "live-player-analysis" {
				hasRecCap = true
				break
			}
		}
		if !hasRecCap {
			return false
		}
	}
	return true
}

func (a *app) rememberLiveReconnectSnapshot(client *LCUClient, identity string, snapshot gameplayLiveResponse) {
	if a == nil || client == nil || !liveSnapshotReusableForReconnect(snapshot) {
		return
	}
	cloned := cloneLiveResponseForReconnect(snapshot)
	liveReconnectSnapshots.mu.Lock()
	defer liveReconnectSnapshots.mu.Unlock()
	if liveReconnectSnapshots.entries == nil {
		liveReconnectSnapshots.entries = make(map[*app]liveReconnectSnapshotEntry)
	}
	// 有界上限防止长时间测试或反复构造 app 实例引起内存增长。
	if _, exists := liveReconnectSnapshots.entries[a]; !exists && len(liveReconnectSnapshots.entries) >= 32 {
		var oldestKey *app
		var oldestAt time.Time
		for candidate, entry := range liveReconnectSnapshots.entries {
			if oldestKey == nil || entry.at.Before(oldestAt) {
				oldestKey, oldestAt = candidate, entry.at
			}
		}
		if oldestKey != nil {
			delete(liveReconnectSnapshots.entries, oldestKey)
		}
	}
	liveReconnectSnapshots.entries[a] = liveReconnectSnapshotEntry{
		client:   client,
		identity: identity,
		snapshot: cloned,
		at:       time.Now(),
	}
}

func (a *app) clearLiveReconnectSnapshot() {
	if a == nil {
		return
	}
	liveReconnectSnapshots.mu.Lock()
	delete(liveReconnectSnapshots.entries, a)
	liveReconnectSnapshots.mu.Unlock()
	live_game_reuse_store.mu.Lock()
	delete(live_game_reuse_store.entries, a)
	live_game_reuse_store.mu.Unlock()
	a.liveSnapshots.mu.Lock()
	a.liveSnapshots.response = gameplayLiveResponse{}
	a.liveSnapshots.mu.Unlock()
}

// --- R345 P9：同 gameId 断线重连单玩家/推荐复用缓存与训练模式残留过滤 ---

type live_game_player_cache_entry struct {
	summoner       Summoner
	reference      gameplayReference
	visibility     string
	ranks          []gameplayRank
	history_result livePlayerMatchesResult
	matches        []gameplayMatch
}

type live_game_recommendation_cache_entry struct {
	recommendation *gameplayRecommendation
	abilities      []gameplayChampionAbility
}

type live_game_reuse_entry struct {
	client          *LCUClient
	identity        string
	game_id         int64
	queue_id        int64
	players         map[string]live_game_player_cache_entry
	recommendations map[string]live_game_recommendation_cache_entry
	updated_at      time.Time
}

var live_game_reuse_store struct {
	mu      sync.Mutex
	entries map[*app]*live_game_reuse_entry
}

func clone_live_game_player_cache_entry(src live_game_player_cache_entry) live_game_player_cache_entry {
	out := src
	if src.ranks != nil {
		out.ranks = append([]gameplayRank(nil), src.ranks...)
	}
	if src.matches != nil {
		out.matches = cloneGameplayMatches(src.matches)
	}
	if src.history_result.Matches != nil {
		out.history_result.Matches = cloneGameplayMatches(src.history_result.Matches)
	}
	return out
}

func (a *app) lookup_live_game_player_reuse(client *LCUClient, identity string, game_id, queue_id int64, player_ref string) (live_game_player_cache_entry, bool) {
	if a == nil || client == nil || game_id <= 0 {
		return live_game_player_cache_entry{}, false
	}
	key := strings.ToLower(strings.TrimSpace(player_ref))
	if key == "" {
		return live_game_player_cache_entry{}, false
	}
	live_game_reuse_store.mu.Lock()
	defer live_game_reuse_store.mu.Unlock()
	entry, ok := live_game_reuse_store.entries[a]
	if !ok || entry.client != client || entry.identity != identity || entry.game_id != game_id || (queue_id > 0 && entry.queue_id > 0 && entry.queue_id != queue_id) {
		return live_game_player_cache_entry{}, false
	}
	cached, exists := entry.players[key]
	if !exists {
		return live_game_player_cache_entry{}, false
	}
	return clone_live_game_player_cache_entry(cached), true
}

func (a *app) ensure_live_game_reuse_entry_locked(client *LCUClient, identity string, game_id, queue_id int64) *live_game_reuse_entry {
	if live_game_reuse_store.entries == nil {
		live_game_reuse_store.entries = make(map[*app]*live_game_reuse_entry)
	}
	entry, exists := live_game_reuse_store.entries[a]
	if !exists && len(live_game_reuse_store.entries) >= 32 {
		// 有界上限防止反复构造 app 实例导致内存增长。
		var oldest_key *app
		var oldest_at time.Time
		for candidate, candidate_entry := range live_game_reuse_store.entries {
			if oldest_key == nil || candidate_entry.updated_at.Before(oldest_at) {
				oldest_key = candidate
				oldest_at = candidate_entry.updated_at
			}
		}
		if oldest_key != nil {
			delete(live_game_reuse_store.entries, oldest_key)
		}
	}
	if entry == nil || entry.client != client || entry.identity != identity || entry.game_id != game_id || (queue_id > 0 && entry.queue_id > 0 && entry.queue_id != queue_id) {
		entry = &live_game_reuse_entry{
			client:          client,
			identity:        identity,
			game_id:         game_id,
			queue_id:        queue_id,
			players:         make(map[string]live_game_player_cache_entry, 10),
			recommendations: make(map[string]live_game_recommendation_cache_entry, 2),
		}
		live_game_reuse_store.entries[a] = entry
	}
	if entry.queue_id == 0 && queue_id > 0 {
		entry.queue_id = queue_id
	}
	entry.updated_at = time.Now()
	return entry
}

func (a *app) remember_live_game_player_reuse(client *LCUClient, identity string, game_id, queue_id int64, player_ref string, item live_game_player_cache_entry) {
	if a == nil || client == nil || game_id <= 0 {
		return
	}
	key := strings.ToLower(strings.TrimSpace(player_ref))
	if key == "" {
		return
	}
	cloned := clone_live_game_player_cache_entry(item)
	live_game_reuse_store.mu.Lock()
	defer live_game_reuse_store.mu.Unlock()
	entry := a.ensure_live_game_reuse_entry_locked(client, identity, game_id, queue_id)
	entry.players[key] = cloned
}

func live_game_recommendation_cache_key(champion_id int64, position string, map_id int64) string {
	return fmt.Sprintf("%d:%s:%d", champion_id, strings.ToLower(strings.TrimSpace(position)), map_id)
}

func (a *app) lookup_live_game_recommendation_reuse(client *LCUClient, identity string, game_id, champion_id int64, position string, map_id int64) (live_game_recommendation_cache_entry, bool) {
	if a == nil || client == nil || game_id <= 0 || champion_id <= 0 {
		return live_game_recommendation_cache_entry{}, false
	}
	key := live_game_recommendation_cache_key(champion_id, position, map_id)
	live_game_reuse_store.mu.Lock()
	defer live_game_reuse_store.mu.Unlock()
	entry, ok := live_game_reuse_store.entries[a]
	if !ok || entry.client != client || entry.identity != identity || entry.game_id != game_id {
		return live_game_recommendation_cache_entry{}, false
	}
	cached, exists := entry.recommendations[key]
	if !exists {
		return live_game_recommendation_cache_entry{}, false
	}
	return live_game_recommendation_cache_entry{
		recommendation: cached.recommendation,
		abilities:      append([]gameplayChampionAbility(nil), cached.abilities...),
	}, true
}

func (a *app) remember_live_game_recommendation_reuse(client *LCUClient, identity string, game_id, champion_id int64, position string, map_id int64, recommendation *gameplayRecommendation, abilities []gameplayChampionAbility) {
	if a == nil || client == nil || game_id <= 0 || champion_id <= 0 {
		return
	}
	key := live_game_recommendation_cache_key(champion_id, position, map_id)
	copied_abilities := append([]gameplayChampionAbility(nil), abilities...)
	live_game_reuse_store.mu.Lock()
	defer live_game_reuse_store.mu.Unlock()
	entry := a.ensure_live_game_reuse_entry_locked(client, identity, game_id, 0)
	entry.recommendations[key] = live_game_recommendation_cache_entry{
		recommendation: recommendation,
		abilities:      copied_abilities,
	}
}

// is_live_aram_family 判断该局是否属于大乱斗/海斗系模式（用于重连快路径维持海斗采样器）。
func is_live_aram_family(queue_id int64, game_mode string, map_id int64) bool {
	if isARAMFamilyGameMode(game_mode) {
		return true
	}
	switch queueModeGroupFor(queue_id, game_mode, map_id) {
	case "aram", "hextech-aram", "hextech-classic":
		return true
	default:
		return false
	}
}

// live_reconnect_snapshot_covers_roster 核验缓存快照是否已包含当前 session 中的全部有效真人（且战绩与身份均已就绪）；
// 若 session 出现快照尚未涵盖或先前失败的新玩家，则返回 false 以退回单人增量补拉。
func live_reconnect_snapshot_covers_roster(snapshot gameplayLiveResponse, raw_players []liveRosterEntry) bool {
	if len(raw_players) == 0 {
		return true
	}
	loaded_refs := make(map[string]struct{}, len(snapshot.Players))
	for _, player := range snapshot.Players {
		if player.Hidden || player.IdentityUnresolved {
			continue
		}
		if player.HistoryState == "pending" || player.HistoryState == "failed" {
			continue
		}
		if ref := strings.ToLower(strings.TrimSpace(player.reference.PlayerRef)); validPlayerReference(ref) {
			loaded_refs[ref] = struct{}{}
		}
	}
	for _, entry := range raw_players {
		ref := strings.ToLower(strings.TrimSpace(visibleLivePlayerReference(entry.player)))
		if !validPlayerReference(ref) || ref == emptyLCUPlayerPUUID {
			continue
		}
		if _, ok := loaded_refs[ref]; !ok {
			return false
		}
	}
	return true
}

// practice_tool_entry_is_current 判断训练模式 gameflow 名单中的条目是否对应当前登录玩家本人。
func practice_tool_entry_is_current(player lcuLivePlayer, current Summoner) bool {
	if validPlayerReference(current.PUUID) {
		ref := gameplayReference{
			ClientIdentity:     true,
			PlayerRef:          visibleLivePlayerReference(player),
			AlternatePlayerRef: player.ObfuscatedPUUID,
		}
		if gameplayReferenceContains(ref, current.PUUID) {
			return true
		}
	}
	if current.SummonerID > 0 && (player.SummonerID == current.SummonerID || player.ObfuscatedSummonerID == current.SummonerID) {
		return true
	}
	if !validPlayerReference(current.PUUID) && current.SummonerID <= 0 {
		current_keys := make(map[string]struct{})
		for _, value := range []string{current.DisplayName, current.GameName} {
			for _, key := range normalizeLiveClientPlayerName(value) {
				current_keys[key] = struct{}{}
			}
		}
		if strings.TrimSpace(current.GameName) != "" && strings.TrimSpace(current.TagLine) != "" {
			for _, key := range normalizeLiveClientPlayerName(strings.TrimSpace(current.GameName) + "#" + strings.TrimSpace(current.TagLine)) {
				current_keys[key] = struct{}{}
			}
		}
		if len(current_keys) > 0 {
			for _, value := range []string{player.SummonerName, player.GameName} {
				for _, key := range normalizeLiveClientPlayerName(value) {
					if _, ok := current_keys[key]; ok {
						return true
					}
				}
			}
			if strings.TrimSpace(player.GameName) != "" && strings.TrimSpace(player.TagLine) != "" {
				for _, key := range normalizeLiveClientPlayerName(strings.TrimSpace(player.GameName) + "#" + strings.TrimSpace(player.TagLine)) {
					if _, ok := current_keys[key]; ok {
						return true
					}
				}
			}
		}
	}
	return false
}

// filter_practice_tool_stale_roster 过滤训练模式（PRACTICETOOL / 3140）中 LCU gameflow/v1/session
// 残留的上一局真人条目（常见为 teamTwo 残留 5 名真人，或 teamOne 残留非本人真人）。
// 训练模式仅保留玩家本人，敌我电脑由 R339 通道通过选人快照和 2999 实时接口准确补全。
func filter_practice_tool_stale_roster(raw_players []liveRosterEntry, current Summoner) ([]liveRosterEntry, int) {
	if len(raw_players) == 0 {
		return raw_players, 0
	}
	has_current_identity := validPlayerReference(current.PUUID) || current.SummonerID > 0 ||
		strings.TrimSpace(current.GameName) != "" || strings.TrimSpace(current.DisplayName) != ""
	if !has_current_identity {
		kept := make([]liveRosterEntry, 0, len(raw_players))
		dropped := 0
		for _, entry := range raw_players {
			if entry.team == 200 {
				dropped++
				continue
			}
			kept = append(kept, entry)
		}
		return kept, dropped
	}
	kept := make([]liveRosterEntry, 0, 1)
	dropped := 0
	for _, entry := range raw_players {
		if practice_tool_entry_is_current(entry.player, current) {
			kept = append(kept, entry)
		} else {
			dropped++
		}
	}
	return kept, dropped
}

func (a *app) reusableLiveReconnectSnapshot(client *LCUClient, identity string, gameID int64) (gameplayLiveResponse, bool) {
	if a == nil || client == nil || gameID <= 0 {
		return gameplayLiveResponse{}, false
	}
	liveReconnectSnapshots.mu.Lock()
	entry, ok := liveReconnectSnapshots.entries[a]
	liveReconnectSnapshots.mu.Unlock()
	if ok && entry.client == client && entry.identity == identity && entry.snapshot.GameID == gameID && liveSnapshotReusableForReconnect(entry.snapshot) {
		return cloneLiveResponseForReconnect(entry.snapshot), true
	}
	// 兜底检查 liveSnapshots 中仍保留的同局快照。
	a.liveSnapshots.mu.Lock()
	fallback := a.liveSnapshots.response
	ownerClient := a.liveSnapshots.client
	ownerIdentity := a.liveSnapshots.identity
	a.liveSnapshots.mu.Unlock()
	if ownerClient == client && ownerIdentity == identity && fallback.GameID == gameID && liveSnapshotReusableForReconnect(fallback) {
		return cloneLiveResponseForReconnect(fallback), true
	}
	return gameplayLiveResponse{}, false
}

func gameplayLiveUnsupportedReason(gameMode string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(gameMode), "TFT") {
		return "暂时不支持此模式，敬请期待", true
	}
	return "", false
}

func loadCurrentChampionID(client *LCUClient) (int64, error) {
	var championID int64
	if err := client.GetJSON("/lol-champ-select/v1/current-champion", &championID); err != nil {
		return 0, err
	}
	if championID <= 0 {
		return 0, nil
	}
	return championID, nil
}

func gameplayLiveRecommendationTargetWithChampSelect(players []gameplayLivePlayer, currentChampionID int64, champSelect lcuChampSelectSession) (int64, string) {
	position := ""
	for _, player := range players {
		if !player.IsCurrent {
			continue
		}
		position = player.Position
		championID := player.ChampionID
		if championID <= 0 {
			championID = player.ChampionPickIntent
		}
		if championID > 0 {
			return championID, position
		}
		break
	}
	if currentChampionID > 0 {
		return currentChampionID, position
	}
	if champSelect.LocalPlayerCellID != nil {
		for _, group := range champSelect.Actions {
			for _, action := range group {
				if action.ActorCellID == *champSelect.LocalPlayerCellID && strings.EqualFold(strings.TrimSpace(action.Type), "PICK") && action.ChampionID > 0 {
					return action.ChampionID, position
				}
			}
		}
	}
	return 0, position
}

func gameplayLivePlayerIsCurrent(reference gameplayReference, currentPUUID string, playerCellID, localPlayerCellID *int64) bool {
	if gameplayReferenceContains(reference, currentPUUID) {
		return true
	}
	return playerCellID != nil && localPlayerCellID != nil && *playerCellID == *localPlayerCellID
}

type livePremadeInput struct {
	TeamID            int64
	TeamParticipantID int64
	Matches           []gameplayMatch
}

type livePremadeAssignment struct {
	Group         string
	Size          int
	Source        string
	SessionSignal bool
}

func applyLivePremadeAssignments(players []gameplayLivePlayer, inputs []livePremadeInput, phase string, arenaMode bool) {
	if arenaMode || (phase != "InProgress" && phase != "Reconnect") {
		return
	}
	for index, assignment := range livePremadeAssignments(inputs, livePremadeMinSharedGames) {
		if index >= len(players) {
			break
		}
		players[index].PremadeGroup = assignment.Group
		players[index].PremadeSize = assignment.Size
		players[index].PremadeSource = assignment.Source
		players[index].PremadeSessionSignal = assignment.SessionSignal
	}
}

// livePremadeAssignments combines the client's direct teamParticipantId signal
// with history inference. The caller excludes Arena before reaching this code:
// teamParticipantId has different semantics there. History coverage can disable
// inference, but must never suppress a direct same-team session grouping.
func livePremadeAssignments(inputs []livePremadeInput, threshold int) []livePremadeAssignment {
	assignments := make([]livePremadeAssignment, len(inputs))
	if len(inputs) < 2 {
		return assignments
	}
	if threshold <= 0 {
		threshold = livePremadeMinSharedGames
	}
	gameIDs := make([]map[int64]struct{}, len(inputs))
	covered := 0
	for index, input := range inputs {
		ids := make(map[int64]struct{}, len(input.Matches))
		for _, match := range input.Matches {
			if match.GameID > 0 {
				ids[match.GameID] = struct{}{}
			}
		}
		gameIDs[index] = ids
		if len(ids) > 0 {
			covered++
		}
	}
	parent := make([]int, len(inputs))
	rank := make([]int, len(inputs))
	for index := range parent {
		parent[index] = index
	}
	var find func(int) int
	find = func(value int) int {
		if parent[value] != value {
			parent[value] = find(parent[value])
		}
		return parent[value]
	}
	union := func(left, right int) {
		leftRoot, rightRoot := find(left), find(right)
		if leftRoot == rightRoot {
			return
		}
		if rank[leftRoot] < rank[rightRoot] {
			parent[leftRoot] = rightRoot
			return
		}
		parent[rightRoot] = leftRoot
		if rank[leftRoot] == rank[rightRoot] {
			rank[leftRoot]++
		}
	}
	sessionEdges := make([][]bool, len(inputs))
	inferredEdges := make([][]bool, len(inputs))
	for index := range inputs {
		sessionEdges[index] = make([]bool, len(inputs))
		inferredEdges[index] = make([]bool, len(inputs))
	}
	// Direct session groups are deterministic and intentionally precede the
	// history coverage gate.
	for left := 0; left < len(inputs); left++ {
		for right := left + 1; right < len(inputs); right++ {
			if inputs[left].TeamID != inputs[right].TeamID {
				continue
			}
			signal := inputs[left].TeamParticipantID
			if signal > 0 && signal == inputs[right].TeamParticipantID {
				sessionEdges[left][right] = true
				union(left, right)
			}
		}
	}
	// Fail closed for inference when a majority of the roster did not yield
	// history. Direct session groups above remain valid.
	inferenceEnabled := covered > len(inputs)/2
	for left := 0; left < len(inputs); left++ {
		for right := left + 1; right < len(inputs); right++ {
			if !inferenceEnabled {
				continue
			}
			if inputs[left].TeamID != 0 && inputs[right].TeamID != 0 && inputs[left].TeamID != inputs[right].TeamID {
				continue
			}
			shared := 0
			for gameID := range gameIDs[left] {
				if _, ok := gameIDs[right][gameID]; ok {
					shared++
					if shared >= threshold {
						inferredEdges[left][right] = true
						union(left, right)
						break
					}
				}
			}
		}
	}

	components := make(map[int][]int)
	for index := range inputs {
		root := find(index)
		components[root] = append(components[root], index)
	}
	groupNumber := 0
	for first := range inputs {
		root := find(first)
		members := components[root]
		if len(members) < 2 || members[0] != first {
			continue
		}
		groupNumber++
		hasSession, hasInference := false, false
		for leftIndex, left := range members {
			for _, right := range members[leftIndex+1:] {
				hasSession = hasSession || sessionEdges[left][right]
				hasInference = hasInference || inferredEdges[left][right]
			}
		}
		source := "inferred"
		if hasSession {
			source = "session"
		}
		if hasSession && hasInference {
			source = "both"
		}
		sessionCounts := make(map[int64]int)
		for _, member := range members {
			if signal := inputs[member].TeamParticipantID; signal > 0 {
				sessionCounts[signal]++
			}
		}
		for _, member := range members {
			signal := inputs[member].TeamParticipantID
			assignments[member] = livePremadeAssignment{
				Group: strconv.Itoa(groupNumber), Size: len(members),
				Source: source, SessionSignal: signal > 0 && sessionCounts[signal] > 1,
			}
		}
	}
	return assignments
}

type livePlayerMatchesCacheEntry struct {
	Matches   []gameplayMatch
	State     string
	Source    string
	Evidence  *liveHistoryEvidence
	FetchedAt time.Time
}

type livePlayerMatchesFlight struct {
	Done     chan struct{}
	Matches  []gameplayMatch
	State    string
	Source   string
	Evidence *liveHistoryEvidence
}

type livePlayerMatchesResult struct {
	Matches  []gameplayMatch
	State    string
	Source   string
	Evidence *liveHistoryEvidence
}

func liveHistoryState(validRef bool, result livePlayerMatchesResult) string {
	if !validRef {
		return "unavailable"
	}
	switch result.State {
	case "ok", "empty", "failed":
		return result.State
	default:
		return "failed"
	}
}

func cloneGameplayMatches(matches []gameplayMatch) []gameplayMatch {
	return append([]gameplayMatch(nil), matches...)
}

func (a *app) cachedLivePlayerMatches(ctx context.Context, key string, loader func(context.Context) livePlayerMatchesResult) livePlayerMatchesResult {
	now := time.Now()
	a.livePlayerMatchesMu.Lock()
	if cached, ok := a.livePlayerMatchCache[key]; ok {
		if now.Sub(cached.FetchedAt) < livePlayerMatchesCacheTTL {
			if element := a.livePlayerMatchEntries[key]; element != nil {
				a.livePlayerMatchOrder.MoveToFront(element)
			}
			a.livePlayerMatchesMu.Unlock()
			return livePlayerMatchesResult{Matches: cloneGameplayMatches(cached.Matches), State: cached.State, Source: cached.Source, Evidence: cached.Evidence}
		}
		delete(a.livePlayerMatchCache, key)
		if element := a.livePlayerMatchEntries[key]; element != nil {
			a.livePlayerMatchOrder.Remove(element)
			delete(a.livePlayerMatchEntries, key)
		}
	}
	if flight := a.livePlayerMatchFlights[key]; flight != nil {
		a.livePlayerMatchesMu.Unlock()
		select {
		case <-ctx.Done():
			return livePlayerMatchesResult{State: "failed"}
		case <-flight.Done:
			return livePlayerMatchesResult{Matches: cloneGameplayMatches(flight.Matches), State: flight.State, Source: flight.Source, Evidence: flight.Evidence}
		}
	}
	if a.livePlayerMatchCache == nil {
		a.livePlayerMatchCache = make(map[string]livePlayerMatchesCacheEntry)
		a.livePlayerMatchOrder = list.New()
		a.livePlayerMatchEntries = make(map[string]*list.Element)
		a.livePlayerMatchFlights = make(map[string]*livePlayerMatchesFlight)
	}
	flight := &livePlayerMatchesFlight{Done: make(chan struct{})}
	a.livePlayerMatchFlights[key] = flight
	a.livePlayerMatchesMu.Unlock()

	defer func() {
		if value := recover(); value != nil {
			a.livePlayerMatchesMu.Lock()
			if a.livePlayerMatchFlights[key] == flight {
				delete(a.livePlayerMatchFlights, key)
			}
			flight.State = "failed"
			close(flight.Done)
			a.livePlayerMatchesMu.Unlock()
			a.recordRecoveredPanic("cachedLivePlayerMatches", value)
			panic(value)
		}
	}()
	loaded := loader(ctx)
	stored := cloneGameplayMatches(loaded.Matches)
	a.livePlayerMatchesMu.Lock()
	// A transient failure is not evidence of an empty history and must not poison
	// subsequent refreshes for the full cache TTL.
	if loaded.State != "failed" {
		a.livePlayerMatchCache[key] = livePlayerMatchesCacheEntry{Matches: stored, State: loaded.State, Source: loaded.Source, Evidence: loaded.Evidence, FetchedAt: time.Now()}
		if element := a.livePlayerMatchEntries[key]; element != nil {
			a.livePlayerMatchOrder.MoveToFront(element)
		} else {
			a.livePlayerMatchEntries[key] = a.livePlayerMatchOrder.PushFront(key)
		}
	}
	for len(a.livePlayerMatchCache) > livePlayerMatchesCacheMax {
		oldest := a.livePlayerMatchOrder.Back()
		if oldest == nil {
			break
		}
		oldestKey, _ := oldest.Value.(string)
		delete(a.livePlayerMatchCache, oldestKey)
		delete(a.livePlayerMatchEntries, oldestKey)
		a.livePlayerMatchOrder.Remove(oldest)
	}
	flight.Matches = cloneGameplayMatches(stored)
	flight.State = loaded.State
	flight.Source = loaded.Source
	flight.Evidence = loaded.Evidence
	delete(a.livePlayerMatchFlights, key)
	close(flight.Done)
	a.livePlayerMatchesMu.Unlock()
	return livePlayerMatchesResult{Matches: cloneGameplayMatches(stored), State: loaded.State, Source: loaded.Source, Evidence: loaded.Evidence}
}

// livePlayerMatches shares the 45-second cache and request flight. All players
// use fresh SGP SUMMARY first; LCU is a fallback or a confirmed self catch-up.
func (a *app) livePlayerMatches(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, isCurrent bool, names map[int64]string, queues ...int64) livePlayerMatchesResult {
	queueID := liveHistoryQueue(queues)
	key := playerRef + "\x00" + strconv.FormatBool(isCurrent) + fmt.Sprintf("\x00%d", queueID)
	if region := clientRiotPlatform(client); region != "" {
		key = region + "\x00" + key
	}
	return a.cachedLivePlayerMatches(ctx, key, func(loadCtx context.Context) livePlayerMatchesResult {
		return a.loadLivePlayerMatches(loadCtx, client, reference, playerRef, isCurrent, names, queueID)
	})
}

func loadLiveLCUMatches(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, isCurrent bool, names map[int64]string) livePlayerMatchesResult {
	if reference.ServerID == "" && reference.Region == "" {
		reference.ServerID = clientTencentServerID(client)
	}
	// Keep a mixed-queue window of thirty before the existing ten-game filter.
	history, capabilities, _ := loadGameplayHistoryContext(ctx, client, playerRef, isCurrent, 0, 30, false)
	matches := make([]gameplayMatch, 0, len(history))
	for _, game := range history {
		matches = append(matches, normalizeGameplayMatch(game, reference, names, nil))
	}
	state := "empty"
	if len(matches) > 0 {
		state = "ok"
	} else if len(capabilities) == 0 || capabilities[0].State != capabilityAvailable {
		state = "failed"
	}
	return livePlayerMatchesResult{Matches: matches, State: state, Source: "lcu"}
}

func (a *app) loadLivePlayerMatches(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, isCurrent bool, names map[int64]string, queues ...int64) livePlayerMatchesResult {
	return a.loadLivePlayerMatchesForPrevious(ctx, client, reference, playerRef, isCurrent, names, liveHistoryQueue(queues), 0)
}

func (a *app) loadLivePlayerMatchesForPrevious(ctx context.Context, client *LCUClient, reference gameplayReference, playerRef string, isCurrent bool, names map[int64]string, queueID, previousGameID int64) livePlayerMatchesResult {

	if region := clientRiotPlatform(client); region != "" {
		reference.Region = region
		filter := "all"
		if queueID == 420 {
			filter = "solo"
		} else if queueID == 440 {
			filter = "flex"
		}
		// The live cards display ten games; avoid consuming thirty detail requests per player.
		matches, _, err := a.loadClientRiotHistory(ctx, region, playerRef, 0, 10, filter, names, nil, reference)
		attempts := []DataSourceAttempt{{Source: dataSourceRiot, Outcome: dataSourceSuccess}}
		if err == nil {
			a.recordDiagnostic(map[string]any{"event": "match_history_data_source_decision", "client_region": region, "selected": dataSourceRiot, "attempts": attempts, "reason": "live-riot-platform"})
			return livePlayerMatchesResult{Matches: matches, State: map[bool]string{true: "ok", false: "empty"}[len(matches) > 0], Source: dataSourceRiot}
		}
		attempts[0].Outcome, attempts[0].Message = dataSourceFailed, riotHistoryFailureMessage(err)
		fallback := loadLiveLCUMatches(ctx, client, reference, playerRef, isCurrent, names)
		attempts = append(attempts, DataSourceAttempt{Source: dataSourceLCU, Outcome: map[bool]string{true: dataSourceSuccess, false: dataSourceFailed}[fallback.State != "failed"]})
		a.recordDiagnostic(map[string]any{"event": "match_history_data_source_decision", "client_region": region, "selected": dataSourceLCU, "attempts": attempts, "reason": "live-riot-platform", "fallback_reason": riotHistoryFailureCategory(err)})
		return fallback
	}
	var lcu, sgp livePlayerMatchesResult
	var sgpOK bool
	lcu.State = "failed"
	sgp.State = "failed"
	var sgpMS, lcuMS int64
	lcuRequested := false
	readLCU := func() {
		lcuRequested = true
		started := time.Now()
		defer func() { lcuMS = time.Since(started).Milliseconds() }()
		defer a.recoverPanic("live-history.lcu")
		lcu = loadLiveLCUMatches(ctx, client, reference, playerRef, isCurrent, names)
	}
	readSGP := func() {
		started := time.Now()
		defer func() { sgpMS = time.Since(started).Milliseconds() }()
		defer a.recoverPanic("live-history.sgp")
		sgpCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		sgp, sgpOK = a.loadLiveSGPMatches(sgpCtx, client, reference, playerRef, names, queueID)
	}
	// A successful empty/short SGP page is still authoritative. Only a known
	// previous game missing from self's successful SGP page needs an LCU catch-up.
	readSGP()
	if !sgpOK || isCurrent && previousGameID > 0 && !liveHistoryContainsGame(sgp.Matches, previousGameID) {
		readLCU()
	}
	evidence := &liveHistoryEvidence{LCU: cloneGameplayMatches(lcu.Matches), SGP: cloneGameplayMatches(sgp.Matches), SGPRequested: sgp.State != "unavailable", SGPOK: sgpOK, SGPMS: sgpMS, LCUMS: lcuMS, LCURequested: lcuRequested}
	if sgp.Evidence != nil {
		evidence.QueueFiltered, evidence.PagesRead, evidence.StopReason = sgp.Evidence.QueueFiltered, sgp.Evidence.PagesRead, sgp.Evidence.StopReason
		evidence.HistoryServiceDown = sgp.Evidence.HistoryServiceDown
	}
	if !sgpOK {
		lcu.Evidence = evidence
		// Empty LCU plus failed SGP remains a failure, not a cached empty history.
		if len(lcu.Matches) == 0 && sgp.State == "failed" {
			lcu.State = "failed"
		}
		return lcu
	}
	merged := mergeLivePlayerMatches(lcu.Matches, sgp.Matches, playerRef)
	source := "lcu+sgp"
	if len(lcu.Matches) == 0 {
		source = "sgp"
	} else if len(sgp.Matches) == 0 {
		source = "lcu"
	}
	state := "empty"
	if len(merged) > 0 {
		state = "ok"
	}
	return livePlayerMatchesResult{Matches: merged, State: state, Source: source, Evidence: evidence}
}

func loadChampionAbilities(client *LCUClient, championID int64) ([]gameplayChampionAbility, error) {
	if championID <= 0 {
		return nil, errors.New("尚未选定英雄")
	}
	var detail struct {
		Spells []struct {
			Name               string    `json:"name"`
			Description        string    `json:"description"`
			Tooltip            string    `json:"tooltip"`
			DynamicDescription string    `json:"dynamicDescription"`
			IconPath           string    `json:"iconPath"`
			ImagePath          string    `json:"imagePath"`
			AbilityIconPath    string    `json:"abilityIconPath"`
			CostCoefficients   []float64 `json:"costCoefficients"`
			Cooldowns          []float64 `json:"cooldownCoefficients"`
			Ranges             []float64 `json:"range"`
		} `json:"spells"`
	}
	path := fmt.Sprintf("/lol-game-data/assets/v1/champions/%d.json", championID)
	if err := client.GetJSON(path, &detail); err != nil {
		return nil, err
	}
	result := make([]gameplayChampionAbility, 0, len(detail.Spells))
	for index, spell := range detail.Spells {
		if index >= 4 {
			break
		}
		description := strings.TrimSpace(spell.Description)
		if description == "" {
			description = strings.TrimSpace(spell.Tooltip)
		}
		if description == "" {
			description = strings.TrimSpace(spell.DynamicDescription)
		}
		iconPath := sanitizeAssetPath(spell.IconPath)
		if iconPath == "" {
			iconPath = sanitizeAssetPath(spell.ImagePath)
		}
		if iconPath == "" {
			iconPath = sanitizeAssetPath(spell.AbilityIconPath)
		}
		result = append(result, gameplayChampionAbility{
			Slot:        []string{"Q", "W", "E", "R"}[index],
			Name:        strings.TrimSpace(spell.Name),
			Description: description,
			IconPath:    iconPath,
			Costs:       spell.CostCoefficients,
			Cooldowns:   spell.Cooldowns,
			Ranges:      spell.Ranges,
		})
	}
	if len(result) == 0 {
		return nil, errors.New("客户端没有返回英雄技能")
	}
	return result, nil
}

func (a *app) loadChampionAbilitiesWithFallback(ctx context.Context, client *LCUClient, championID int64) ([]gameplayChampionAbility, error) {
	abilities, clientErr := loadChampionAbilities(client, championID)
	if clientErr == nil && len(abilities) > 0 {
		return abilities, nil
	}
	provider := a.championDataProvider()
	metadata, metadataErr := provider.championMetadataByID(ctx, int(championID))
	if metadataErr != nil {
		return nil, errors.Join(clientErr, metadataErr)
	}
	// 对局页客户端技能读取失败后的前台兜底，避免无缓存时被 3 分钟技能冷却锁死。
	descriptions, fallbackErr := provider.loadChampionAbilityDescriptions(withDDragonForegroundRequired(ctx), metadata.Key)
	if fallbackErr != nil {
		return nil, errors.Join(clientErr, fallbackErr)
	}
	result := make([]gameplayChampionAbility, 0, 4)
	for _, slot := range []string{"Q", "W", "E", "R"} {
		description, ok := descriptions[slot]
		if !ok {
			continue
		}
		result = append(result, gameplayChampionAbility{
			Slot: slot, Name: description.Name, Description: description.Description,
			IconPath: "ddragon:" + description.Path, Costs: cloneNumbers(description.Costs),
			Cooldowns: cloneNumbers(description.Cooldowns), Ranges: cloneNumbers(description.Ranges),
		})
	}
	if len(result) == 0 {
		return nil, errors.Join(clientErr, errors.New("Data Dragon 没有返回英雄技能"))
	}
	return result, nil
}

// resolveEnemyChampSelectPick 按 CellID 从 session.Actions 中解析敌方已完成锁定的选人动作。
// 仅当 action.Completed == true 且 action.ChampionID > 0 时标记已锁并优先补齐 ChampionID；
// 若仅存在未完成（!Completed）的选人动作，绝不标记已锁定也不覆盖 ChampionID，防止敌方悬停预选抖动。
func resolveEnemyChampSelectPick(selected lcuChampSelectPlayer, actions [][]lcuChampSelectAction) (championID int64, locked bool, uncompletedHover bool) {
	var completedChampionID int64
	if selected.CellID != nil {
		for _, group := range actions {
			for _, action := range group {
				if action.ActorCellID != *selected.CellID || !strings.EqualFold(action.Type, "pick") || action.ChampionID <= 0 {
					continue
				}
				if action.Completed {
					completedChampionID = action.ChampionID
				} else {
					uncompletedHover = true
				}
			}
		}
	}
	if completedChampionID > 0 {
		return completedChampionID, true, false
	}
	if uncompletedHover {
		return 0, false, true
	}
	if selected.ChampionID > 0 {
		return selected.ChampionID, true, false
	}
	return 0, false, false
}

// extractChampSelectBans 提取选人会话中已完成（completed && championId > 0）的 Ban 动作，
// 按 ActorCellID 归属 MyTeam / TheirTeam，并保持出现顺序去重。
func extractChampSelectBans(session lcuChampSelectSession) (myTeamBans, theirTeamBans []int64) {
	myCells := make(map[int64]bool, len(session.MyTeam))
	for _, p := range session.MyTeam {
		if p.CellID != nil {
			myCells[*p.CellID] = true
		}
	}
	theirCells := make(map[int64]bool, len(session.TheirTeam))
	for _, p := range session.TheirTeam {
		if p.CellID != nil {
			theirCells[*p.CellID] = true
		}
	}
	mySeen := make(map[int64]bool, 5)
	theirSeen := make(map[int64]bool, 5)
	for _, group := range session.Actions {
		for _, action := range group {
			if !strings.EqualFold(action.Type, "ban") || !action.Completed || action.ChampionID <= 0 {
				continue
			}
			if myCells[action.ActorCellID] {
				if !mySeen[action.ChampionID] {
					mySeen[action.ChampionID] = true
					myTeamBans = append(myTeamBans, action.ChampionID)
				}
			} else if theirCells[action.ActorCellID] {
				if !theirSeen[action.ChampionID] {
					theirSeen[action.ChampionID] = true
					theirTeamBans = append(theirTeamBans, action.ChampionID)
				}
			}
		}
	}
	return myTeamBans, theirTeamBans
}

func mergeChampSelectPlayers(existing []struct {
	player lcuLivePlayer
	team   int64
}, session lcuChampSelectSession, rawCount int) []struct {
	player lcuLivePlayer
	team   int64
} {
	result := append([]struct {
		player lcuLivePlayer
		team   int64
	}(nil), existing...)
	// The gameflow session only has one champion field. Treat a non-zero value
	// from it as locked, then let champ-select provide the separate pick intent.
	for index := range result {
		if result[index].player.ChampionID > 0 {
			result[index].player.ChampionLocked = true
		}
	}
	merge := func(source []lcuChampSelectPlayer, team int64, ownTeam bool) {
		for _, selected := range source {
			// Keep the action marker separate from champion IDs: non-Arena
			// modes retain their existing payload and portrait behavior.
			braveryAction := false
			resolvedChampionID := selected.ChampionID
			resolvedLocked := selected.ChampionID > 0
			enemyUncompletedHover := false
			if ownTeam && selected.CellID != nil {
				for _, group := range session.Actions {
					for _, action := range group {
						if action.ActorCellID == *selected.CellID && strings.EqualFold(action.Type, "pick") && action.ChampionID != 0 {
							braveryAction = action.ChampionID == -3
						}
					}
				}
			} else if !ownTeam {
				// 敌方仅认 completed==true 的 pick 动作（或无未完成动作时 theirTeam 自身正数 ChampionID），
				// 未锁定预选绝不标为 ChampionLocked=true，避免误触发对位推荐。
				resolvedChampionID, resolvedLocked, enemyUncompletedHover = resolveEnemyChampSelectPick(selected, session.Actions)
			}
			visiblePlayerRef := visibleChampSelectPlayerReference(selected)
			selectedReference := normalizeGameplayReference(gameplayReference{PlayerRef: visiblePlayerRef, AlternatePlayerRef: selected.ObfuscatedPUUID, SummonerID: selected.SummonerID, AlternateSummonerID: selected.ObfuscatedSummonerID, GameName: selected.GameName, DisplayName: selected.GameName, TagLine: selected.TagLine})
			index := -1
			for candidate := range result {
				candidateVisibleRef := visibleLivePlayerReference(result[candidate].player)
				candidateReference := normalizeGameplayReference(gameplayReference{PlayerRef: candidateVisibleRef, AlternatePlayerRef: result[candidate].player.ObfuscatedPUUID, SummonerID: result[candidate].player.SummonerID, AlternateSummonerID: result[candidate].player.ObfuscatedSummonerID, GameName: result[candidate].player.GameName, DisplayName: result[candidate].player.SummonerName, TagLine: result[candidate].player.TagLine})
				if gameplayReferencesMatch(selectedReference, candidateReference) {
					index = candidate
					break
				}
			}
			if index < 0 {
				teamCount := 0
				for _, candidate := range result {
					if candidate.team == team {
						teamCount++
					}
				}
				// Only apply the five-player duplicate guard when gameflow supplied
				// the baseline roster. Arena champ-select can be the sole roster
				// source, in which case every returned cell must be retained.
				if rawCount > 0 && teamCount >= 5 {
					continue
				}
				pickIntent := positiveChampionPickIntent(selected.ChampionPickIntent)
				if enemyUncompletedHover {
					pickIntent = 0
				}
				entry := struct {
					player lcuLivePlayer
					team   int64
				}{player: lcuLivePlayer{CellID: selected.CellID, PUUID: visiblePlayerRef, ObfuscatedPUUID: selected.ObfuscatedPUUID, SummonerID: selected.SummonerID, ObfuscatedSummonerID: selected.ObfuscatedSummonerID, ChampionID: resolvedChampionID, ChampionPickIntent: pickIntent, ChampionPickPending: selected.ChampionPickIntent < 0, Bravery: ownTeam && (braveryAction || selected.ChampionID == -3 || selected.ChampionPickIntent == -3), ChampionLocked: resolvedLocked, SummonerName: selected.GameName, GameName: selected.GameName, TagLine: selected.TagLine, NameVisibilityType: selected.NameVisibilityType, SelectedPosition: selected.AssignedPosition, Spell1ID: selected.Spell1ID, Spell2ID: selected.Spell2ID, IsAutofilled: ownTeam && selected.IsAutofilled}, team: team}
				if enemyUncompletedHover {
					entry.player.ChampionPickPending = false
				}
				result = append(result, entry)
				continue
			}
			result[index].player.IsAutofilled = ownTeam && selected.IsAutofilled
			result[index].player.ChampionPickIntent = positiveChampionPickIntent(selected.ChampionPickIntent)
			result[index].player.ChampionPickPending = selected.ChampionPickIntent < 0
			result[index].player.Bravery = ownTeam && (braveryAction || selected.ChampionID == -3 || selected.ChampionPickIntent == -3)
			if ownTeam {
				if selected.ChampionID > 0 {
					result[index].player.ChampionID = selected.ChampionID
					result[index].player.ChampionLocked = true
				} else if selected.ChampionPickIntent > 0 {
					// Champ-select is authoritative while the player is hovering a new
					// champion; clear a stale gameflow champion ID from the prior frame.
					result[index].player.ChampionID = 0
					result[index].player.ChampionLocked = false
				}
			} else if resolvedLocked && resolvedChampionID > 0 {
				result[index].player.ChampionID = resolvedChampionID
				result[index].player.ChampionLocked = true
			} else if enemyUncompletedHover {
				result[index].player.ChampionID = 0
				result[index].player.ChampionLocked = false
				result[index].player.ChampionPickIntent = 0
				result[index].player.ChampionPickPending = false
			} else if selected.ChampionPickIntent > 0 {
				result[index].player.ChampionID = 0
				result[index].player.ChampionLocked = false
			}
			if selected.GameName != "" {
				result[index].player.SummonerName = selected.GameName
				result[index].player.GameName = selected.GameName
			}
			if selected.TagLine != "" {
				result[index].player.TagLine = selected.TagLine
			}
			if selected.NameVisibilityType != "" {
				result[index].player.NameVisibilityType = selected.NameVisibilityType
			}
			if selected.Spell1ID > 0 {
				result[index].player.Spell1ID = selected.Spell1ID
			}
			if selected.Spell2ID > 0 {
				result[index].player.Spell2ID = selected.Spell2ID
			}
			if selected.AssignedPosition != "" {
				result[index].player.SelectedPosition = selected.AssignedPosition
			}
			if selected.CellID != nil {
				result[index].player.CellID = selected.CellID
			}
			if result[index].player.PUUID == "" {
				result[index].player.PUUID = visiblePlayerRef
			}
			if result[index].player.ObfuscatedPUUID == "" {
				result[index].player.ObfuscatedPUUID = selected.ObfuscatedPUUID
			}
			if result[index].player.SummonerID == 0 {
				result[index].player.SummonerID = selected.SummonerID
			}
			if result[index].player.ObfuscatedSummonerID == 0 {
				result[index].player.ObfuscatedSummonerID = selected.ObfuscatedSummonerID
			}
		}
	}
	merge(session.MyTeam, 100, true)
	merge(session.TheirTeam, 200, false)
	return result
}

type lcuRecommendedPage struct {
	RecommendationID         string `json:"recommendationId"`
	RecommendationChampionID int64  `json:"recommendationChampionId"`
	Position                 string `json:"position"`
	PrimaryPerkStyleID       int64  `json:"primaryPerkStyleId"`
	SecondaryPerkStyleID     int64  `json:"secondaryPerkStyleId"`
	Keystone                 struct {
		ID int64 `json:"id"`
	} `json:"keystone"`
	Perks []struct {
		ID int64 `json:"id"`
	} `json:"perks"`
}

func loadClientRecommendation(client *LCUClient, championID int64, position string, mapID int64) (*gameplayRecommendation, error) {
	return loadClientRecommendationContext(context.Background(), client, championID, position, mapID)
}

func loadClientRecommendationContext(ctx context.Context, client *LCUClient, championID int64, position string, mapID int64) (*gameplayRecommendation, error) {
	if championID <= 0 {
		return nil, errors.New("尚未选定英雄")
	}
	position = strings.ToLower(strings.TrimSpace(position))
	if position == "" || position == "other" {
		// 无分路或 other 位置没有客户端分路推荐符文，返回空结果而非报错（避免接口返回 502）。
		return nil, nil
	}
	if mapID <= 0 {
		mapID = 11
	}
	path := fmt.Sprintf("/lol-perks/v1/recommended-pages/champion/%d/position/%s/map/%d", championID, url.PathEscape(position), mapID)
	var pages []lcuRecommendedPage
	if err := client.GetJSONContext(ctx, path, &pages); err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, errors.New("客户端没有返回推荐符文")
	}
	page := pages[0]
	selected := make([]int64, 0, len(page.Perks)+1)
	seen := map[int64]bool{}
	if page.Keystone.ID > 0 {
		selected = append(selected, page.Keystone.ID)
		seen[page.Keystone.ID] = true
	}
	for _, perk := range page.Perks {
		if perk.ID > 0 && !seen[perk.ID] {
			selected = append(selected, perk.ID)
			seen[perk.ID] = true
		}
	}
	if len(selected) < 6 {
		return nil, errors.New("客户端推荐符文不完整")
	}
	return &gameplayRecommendation{ID: page.RecommendationID, Name: "客户端内置推荐", Source: "client", ChampionID: championID, Position: position, PrimaryStyleID: page.PrimaryPerkStyleID, SubStyleID: page.SecondaryPerkStyleID, SelectedPerkIDs: selected}, nil
}

type gameplayRuneApplyRequest struct {
	ChampionName    string  `json:"championName"`
	Source          string  `json:"source"`
	ChampionID      int64   `json:"championId"`
	PrimaryStyleID  int64   `json:"primaryStyleId"`
	SubStyleID      int64   `json:"subStyleId"`
	Spell1ID        int64   `json:"spell1Id,omitempty"`
	Spell2ID        int64   `json:"spell2Id,omitempty"`
	SelectedPerkIDs []int64 `json:"selectedPerkIds"`
}

type runeApplyTrace struct {
	Responses     map[string]string
	DLPagesBefore int
	DLPagesAfter  int
	Action        string
}

type runeApplyTraceContextKey struct{}

const runeApplyResponseLimit = 4096

func runeApplyTraceFromContext(ctx context.Context) *runeApplyTrace {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(runeApplyTraceContextKey{}).(*runeApplyTrace)
	return trace
}

func recordRuneApplyResponse(trace *runeApplyTrace, name string, raw json.RawMessage) {
	if trace == nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	if trace.Responses == nil {
		trace.Responses = make(map[string]string)
	}
	data := bytes.TrimSpace(raw)
	// Page names can contain player-supplied identity; diagnostics need protocol results only.
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) == nil && fields != nil {
		if _, ok := fields["name"]; ok {
			delete(fields, "name")
			data, _ = json.Marshal(fields)
		}
	}
	if len(data) > runeApplyResponseLimit {
		data = data[:runeApplyResponseLimit]
	}
	trace.Responses[name] = string(data)
}

const (
	runePagePrefix       = "[DL] "
	runePageLimitMessage = "符文页已满，请在客户端腾出一个自定义符文页后重试"
)

var errRunePageLimit = errors.New(runePageLimitMessage)

func (a *app) handleGameplayRuneApply(w http.ResponseWriter, r *http.Request) {
	phase := ""
	outcome := "rejected"
	reason := "unknown"
	spellApplied := false
	spellSynced := false
	spellRetried := false
	spellSettingMode := ""
	var spellRecommended [2]int64
	var spellWritten [2]int64
	var spellReadback [2]int64
	var request gameplayRuneApplyRequest
	trace := &runeApplyTrace{}
	defer func() {
		spellRequested := spellRecommended[0] > 0 && spellRecommended[1] > 0
		event := map[string]any{"event": "perk_apply_attempt", "phase": phase, "outcome": outcome, "reason": truncateClientDiagnosticText(reason), "spell_requested": spellRequested, "spell_applied": spellApplied, "dl_pages_before": trace.DLPagesBefore, "dl_pages_after": trace.DLPagesAfter, "action": trace.Action}
		if strings.TrimSpace(request.Source) != "" {
			event["source"] = strings.TrimSpace(request.Source)
		}
		if spellRequested {
			event["mode"] = spellSettingMode
			event["recommended"] = []int64{spellRecommended[0], spellRecommended[1]}
			event["written"] = []int64{spellWritten[0], spellWritten[1]}
			event["readback"] = []int64{spellReadback[0], spellReadback[1]}
			event["spell_retried"] = spellRetried
			event["spell_synced"] = spellSynced
		}
		if len(request.SelectedPerkIDs) > 0 {
			event["perk_ids"] = append([]int64(nil), request.SelectedPerkIDs...)
		}
		if len(trace.Responses) > 0 {
			event["lcu_response"] = trace.Responses
		}
		a.recordDiagnostic(event)
	}()
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		reason = "decode-error"
		http.Error(w, "符文配置无效", http.StatusBadRequest)
		return
	}
	if err := validateRuneApplyRequest(request); err != nil {
		reason = "invalid-request: " + safeDiagnosticReason(err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client, _, err := a.gameplayClient()
	if err != nil {
		reason = "client-unavailable"
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := client.GetJSON("/lol-gameflow/v1/gameflow-phase", &phase); err != nil {
		outcome = "failed"
		reason = "phase-read-failed"
		http.Error(w, "只能在英雄选择阶段应用符文", http.StatusConflict)
		return
	}
	if phase != "ChampSelect" {
		reason = "phase-not-champ-select"
		http.Error(w, "只能在英雄选择阶段应用符文", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, runeApplyTraceContextKey{}, trace)
	kinds := []string{}
	if request.Spell1ID > 0 {
		kinds = append(kinds, "spells")
	}
	a.yieldAutoConfigForChampion(ctx, client, request.ChampionID, "runes", kinds...)
	spellRecommended = [2]int64{request.Spell1ID, request.Spell2ID}
	a.autoConfig.Lock()
	a.loadSummonerKeysLocked()
	keySettings := cloneSummonerKeySettings(a.autoConfig.keys)
	a.autoConfig.Unlock()
	spellSettingMode = keySettings.Mode
	request.Spell1ID, request.Spell2ID = reorderFlashSpellsForSettings(request.Spell1ID, request.Spell2ID, keySettings)
	spellWritten = [2]int64{request.Spell1ID, request.Spell2ID}
	pageID, err := applyRunePage(ctx, client, request)
	if err != nil {
		outcome = "failed"
		if errors.Is(err, errRunePageLimit) {
			reason = "rune-page-limit"
			http.Error(w, runePageLimitMessage, http.StatusConflict)
			return
		}
		reason = "lcu-write-failed"
		http.Error(w, "符文应用失败："+safeGameplayError(err), http.StatusConflict)
		return
	}
	outcome = "success"
	reason = "applied"
	spellError := ""
	if request.Spell1ID > 0 && request.Spell2ID > 0 {
		syncResult := syncAppliedSummonerSpells(ctx, client, request.Spell1ID, request.Spell2ID)
		spellApplied = syncResult.synced
		spellSynced = syncResult.synced
		spellRetried = syncResult.retried
		spellReadback = syncResult.readback
		spellError = syncResult.errMsg
		if !syncResult.synced && syncResult.reason != "" {
			reason = syncResult.reason
		}
	}
	payload := map[string]any{
		"applied":         true,
		"spellApplied":    spellApplied,
		"pageId":          pageID,
		"name":            runePageName(request.ChampionName, request.Source),
		"selectedPerkIds": request.SelectedPerkIDs,
	}
	if spellRecommended[0] > 0 && spellRecommended[1] > 0 {
		payload["spellSynced"] = spellSynced
		payload["spellRetried"] = spellRetried
		payload["spellWritten"] = []int64{spellWritten[0], spellWritten[1]}
		payload["spellReadback"] = []int64{spellReadback[0], spellReadback[1]}
		if spellError != "" {
			payload["spellError"] = spellError
		}
	}
	respondJSON(w, payload)
}

func validateRuneApplyRequest(request gameplayRuneApplyRequest) error {
	if strings.TrimSpace(request.ChampionName) == "" {
		return errors.New("当前英雄名称无效")
	}
	if strings.TrimSpace(request.Source) == "" {
		return errors.New("符文推荐来源无效")
	}
	if len([]rune(runePageName(request.ChampionName, request.Source))) > 60 {
		return errors.New("英雄名称与符文推荐来源过长")
	}
	if request.PrimaryStyleID <= 0 || request.SubStyleID <= 0 || request.PrimaryStyleID == request.SubStyleID {
		return errors.New("主系或副系符文无效")
	}
	if request.Spell1ID != 0 || request.Spell2ID != 0 {
		if request.Spell1ID <= 0 || request.Spell2ID <= 0 || request.Spell1ID == request.Spell2ID || request.Spell1ID > 100000 || request.Spell2ID > 100000 {
			return errors.New("召唤师技能编号无效或不完整")
		}
	}
	if len(request.SelectedPerkIDs) < 6 || len(request.SelectedPerkIDs) > 12 {
		return errors.New("符文数量不完整")
	}
	seen := map[int64]int{}
	shardIDs := map[int64]bool{5001: true, 5005: true, 5007: true, 5008: true, 5010: true, 5011: true, 5013: true}
	for _, id := range request.SelectedPerkIDs {
		seen[id]++
		if id <= 0 || id > 100000 || (seen[id] > 1 && !shardIDs[id]) || seen[id] > 2 {
			return errors.New("符文编号无效或重复")
		}
	}
	return nil
}

func applySummonerSpells(ctx context.Context, client *LCUClient, spell1ID, spell2ID int64) error {
	return client.RequestJSON(ctx, http.MethodPatch, "/lol-champ-select/v1/session/my-selection", map[string]any{"spell1Id": spell1ID, "spell2Id": spell2ID}, nil)
}

const summonerSpellSyncFailedMessage = "符文已应用，召唤师技能未能同步"

var (
	summonerSpellPollInterval = 120 * time.Millisecond
	summonerSpellPollTimeout  = 1500 * time.Millisecond
)

var errChampSelectLocalSlotMissing = errors.New("local player slot unavailable in champ select")

type summonerSpellSyncResult struct {
	synced   bool
	retried  bool
	readback [2]int64
	reason   string
	errMsg   string
}

// readLocalChampSelectSpells 从 LCU 选人会话读取本地玩家当前槽位的实际召唤师技能。
func readLocalChampSelectSpells(ctx context.Context, client *LCUClient) (int64, int64, error) {
	if client == nil {
		return 0, 0, errors.New("client unavailable")
	}
	var session lcuChampSelectSession
	if err := client.RequestJSON(ctx, http.MethodGet, champSelectAPI+"/session", nil, &session); err != nil {
		return 0, 0, err
	}
	if session.LocalPlayerCellID == nil {
		return 0, 0, errChampSelectLocalSlotMissing
	}
	localCell := *session.LocalPlayerCellID
	for _, member := range session.MyTeam {
		if member.CellID != nil && *member.CellID == localCell {
			return member.Spell1ID, member.Spell2ID, nil
		}
	}
	return 0, 0, errChampSelectLocalSlotMissing
}

func isChampSelectEndedSpellError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errChampSelectLocalSlotMissing) {
		return true
	}
	var lcuErr *LCUHTTPError
	return errors.As(err, &lcuErr) && lcuErr.StatusCode == http.StatusNotFound
}

func champSelectPhaseEnded(ctx context.Context, client *LCUClient) bool {
	if client == nil {
		return false
	}
	var phase string
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
		return false
	}
	phase = strings.TrimSpace(phase)
	return phase != "" && !strings.EqualFold(phase, "ChampSelect")
}

// pollAppliedSummonerSpells 以固定节拍轮询 LCU 选人会话，等待写入的召唤师技能生效；
// 期间若 ctx 结束、session 返回 404/无本地槽位或 phase 离开 ChampSelect 则立即中止不再空等。
func pollAppliedSummonerSpells(ctx context.Context, client *LCUClient, spell1ID, spell2ID int64) (synced bool, aborted bool, readback [2]int64, reason string) {
	interval := summonerSpellPollInterval
	if interval <= 0 {
		interval = 120 * time.Millisecond
	}
	timeout := summonerSpellPollTimeout
	if timeout < 0 {
		timeout = 0
	}
	deadline := time.Now().Add(timeout)
	reason = "spell-sync-mismatch"
	for {
		if ctx.Err() != nil {
			return false, true, readback, "spell-sync-canceled"
		}
		r1, r2, readErr := readLocalChampSelectSpells(ctx, client)
		if readErr == nil {
			readback = [2]int64{r1, r2}
			if r1 == spell1ID && r2 == spell2ID {
				return true, false, readback, ""
			}
			reason = "spell-sync-mismatch"
		} else {
			if ctx.Err() != nil || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return false, true, readback, "spell-sync-canceled"
			}
			if isChampSelectEndedSpellError(readErr) {
				return false, true, readback, "champ-select-ended"
			}
			reason = "spell-readback-failed: " + diagnosticErrorKind(readErr)
		}
		if champSelectPhaseEnded(ctx, client) {
			return false, true, readback, "champ-select-ended"
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, false, readback, reason
		}
		wait := interval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, true, readback, "spell-sync-canceled"
		case <-timer.C:
		}
	}
}

// syncAppliedSummonerSpells 写入召唤师技能后按 120ms 节拍轮询最多 1.5s 等待生效；
// 离开选人阶段或请求取消时立即停止；超时仍不一致时自动重写一次并再次轮询，仍不一致返回明确错误提示。
func syncAppliedSummonerSpells(ctx context.Context, client *LCUClient, spell1ID, spell2ID int64) summonerSpellSyncResult {
	if err := applySummonerSpells(ctx, client, spell1ID, spell2ID); err != nil {
		return summonerSpellSyncResult{
			synced: false,
			reason: "spell-write-failed: " + diagnosticErrorKind(err),
			errMsg: summonerSpellSyncFailedMessage,
		}
	}
	synced, aborted, readback, reason := pollAppliedSummonerSpells(ctx, client, spell1ID, spell2ID)
	if synced {
		return summonerSpellSyncResult{synced: true, readback: readback}
	}
	if aborted {
		return summonerSpellSyncResult{
			synced:   false,
			retried:  false,
			readback: readback,
			reason:   reason,
			errMsg:   summonerSpellSyncFailedMessage,
		}
	}
	// 等满首轮窗口仍不一致，自动重写一次并按相同节拍再次等待确认。
	if err := applySummonerSpells(ctx, client, spell1ID, spell2ID); err != nil {
		return summonerSpellSyncResult{
			synced:   false,
			retried:  true,
			readback: readback,
			reason:   "spell-retry-write-failed: " + diagnosticErrorKind(err),
			errMsg:   summonerSpellSyncFailedMessage,
		}
	}
	synced, _, readback, reason = pollAppliedSummonerSpells(ctx, client, spell1ID, spell2ID)
	if synced {
		return summonerSpellSyncResult{synced: true, retried: true, readback: readback}
	}
	return summonerSpellSyncResult{
		synced:   false,
		retried:  true,
		readback: readback,
		reason:   reason,
		errMsg:   summonerSpellSyncFailedMessage,
	}
}

type lcuRunePage struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	IsDeletable  *bool  `json:"isDeletable"`
	IsEditable   *bool  `json:"isEditable"`
	LastModified int64  `json:"lastModified"`
}

func canAddRunePage(ctx context.Context, client *LCUClient) (bool, error) {
	var inventory struct {
		CanAddCustomPage bool `json:"canAddCustomPage"`
	}
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-perks/v1/inventory", nil, &inventory); err != nil {
		return false, err
	}
	return inventory.CanAddCustomPage, nil
}

func runePageName(championName, source string) string {
	championName = strings.Join(strings.Fields(championName), " ")
	source = strings.Join(strings.Fields(source), " ")
	return runePagePrefix + championName + " · " + source
}

var itemSetTraceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

func normalizeItemSetTraceID(value string) string {
	value = strings.TrimSpace(value)
	if !itemSetTraceIDPattern.MatchString(value) {
		return ""
	}
	return value
}

func newItemSetTraceID(prefix string) string {
	prefix = strings.Trim(strings.ToLower(strings.TrimSpace(prefix)), "-_")
	if prefix == "" {
		prefix = "trace"
	}
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func diagnosticInt64(value string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return n
}

type gameplayItemSetApplyRequest struct {
	Storage           string                        `json:"storage,omitempty"`
	Title             string                        `json:"title"`
	ChampionID        int64                         `json:"championId"`
	MapID             int64                         `json:"mapId"`
	Position          string                        `json:"position"`
	SelfPosition      string                        `json:"selfPosition,omitempty"`
	TraceID           string                        `json:"traceId,omitempty"`
	RecommendationKey string                        `json:"recommendationKey,omitempty"`
	RequestedPosition string                        `json:"requestedPosition,omitempty"`
	ResolvedPosition  string                        `json:"resolvedPosition,omitempty"`
	PositionSource    string                        `json:"positionSource,omitempty"`
	GameID            int64                         `json:"gameId,omitempty"`
	QueueID           int64                         `json:"queueId,omitempty"`
	GameMode          string                        `json:"gameMode,omitempty"`
	Tier              string                        `json:"tier,omitempty"`
	Blocks            []gameplayItemSetBlockRequest `json:"blocks"`
}

type gameplayItemSetBlockRequest struct {
	Type  string                       `json:"type"`
	Items []gameplayItemSetItemRequest `json:"items"`
}

type gameplayItemSetItemRequest struct {
	ID            int64 `json:"id"`
	Count         int   `json:"count"`
	OriginalIndex int   `json:"-"`
	PriceTotal    int64 `json:"-"`
}

var gameplayItemSetPurchasableReplacements = map[int64]int64{
	3040: 3003,
	3042: 3004,
}

type gameplayItemSetNormalization struct {
	WriteTrace                  *itemSetWriteTrace
	RequestedBlocks             []itemSetDiagnosticBlock
	SortedBlocks                []itemSetDiagnosticBlock
	WrittenBlocks               []itemSetDiagnosticBlock
	ReadbackBlocks              []itemSetDiagnosticBlock
	ItemMapping                 []itemSetItemMapping
	RequestedOrderDigest        string
	SortedOrderDigest           string
	WrittenOrderDigest          string
	ReadbackOrderDigest         string
	ReadbackOrderMatch          bool
	Storage                     string
	LegacyCleanupFailed         bool
	NormalizedCount             int
	UnpurchasableCount          int
	UnmappedItemIDs             []int64
	RequestedItemCount          int
	WrittenItemCount            int
	WrittenBlockStats           []map[string]any
	RemovedStaleCount           int
	UpgradeReplacementCollapsed bool
}

type lcuItemSetDocument map[string]json.RawMessage

type lcuItemSet struct {
	UID                 string                 `json:"uid"`
	Title               string                 `json:"title"`
	Type                string                 `json:"type"`
	Map                 string                 `json:"map"`
	Mode                string                 `json:"mode"`
	SortRank            int                    `json:"sortrank"`
	StartedFrom         string                 `json:"startedFrom"`
	AssociatedChampions []int64                `json:"associatedChampions"`
	AssociatedMaps      []int64                `json:"associatedMaps"`
	Blocks              []lcuItemSetBlock      `json:"blocks"`
	PreferredItemSlots  []lcuPreferredItemSlot `json:"preferredItemSlots"`
}

type lcuItemSetBlock struct {
	Type                string           `json:"type"`
	HideIfSummonerSpell string           `json:"hideIfSummonerSpell"`
	ShowIfSummonerSpell string           `json:"showIfSummonerSpell"`
	Items               []lcuItemSetItem `json:"items"`
}

type lcuItemSetItem struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

type lcuPreferredItemSlot struct {
	ID                string `json:"id"`
	PreferredItemSlot int    `json:"preferredItemSlot"`
}

func (a *app) handleGameplayItemSetApply(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	request := gameplayItemSetApplyRequest{}
	normalization := gameplayItemSetNormalization{}
	traceID := newItemSetTraceID("apply")
	applyStage := "decode"
	phase := ""
	uid := ""
	title := ""
	stored := false
	requestedItemCount := 0
	defer func() {
		event := map[string]any{
			"event": "item_set_apply", "diagnostic_schema": 2, "trace_id": traceID,
			"recommendation_key": truncateClientDiagnosticText(request.RecommendationKey),
			"champion_id":        request.ChampionID, "uid": uid, "position": request.Position,
			"requested_position": strings.ToLower(strings.TrimSpace(request.RequestedPosition)),
			"resolved_position":  strings.ToLower(strings.TrimSpace(request.ResolvedPosition)),
			"position_source":    truncateClientDiagnosticText(request.PositionSource),
			"self_position":      strings.ToLower(strings.TrimSpace(request.SelfPosition)),
			"game_id":            request.GameID, "queue_id": request.QueueID, "map_id": request.MapID,
			"game_mode": strings.ToUpper(strings.TrimSpace(request.GameMode)), "tier": truncateClientDiagnosticText(request.Tier),
			"requested_blocks": normalization.RequestedBlocks, "sorted_blocks": normalization.SortedBlocks,
			"written_blocks": normalization.WrittenBlocks, "readback_blocks": normalization.ReadbackBlocks,
			"requested_order_digest": normalization.RequestedOrderDigest, "sorted_order_digest": normalization.SortedOrderDigest,
			"written_order_digest": normalization.WrittenOrderDigest, "readback_order_digest": normalization.ReadbackOrderDigest,
			"readback_order_match": normalization.ReadbackOrderMatch, "item_mapping": normalization.ItemMapping,
			"blocks": normalization.WrittenBlockStats, "block_count": len(normalization.WrittenBlocks), "item_count": normalization.WrittenItemCount,
			"requested_item_count": requestedItemCount, "normalized_count": normalization.NormalizedCount,
			"unpurchasable_count": normalization.UnpurchasableCount, "removed_stale_count": normalization.RemovedStaleCount,
			"storage": normalization.Storage, "legacy_cleanup_failed": normalization.LegacyCleanupFailed,
			"phase": phase, "duration_ms": time.Since(started).Milliseconds(), "stored": stored,
			"apply_stage": applyStage, "write_trace": normalization.WriteTrace, "requested_storage": request.Storage,
			"game_render_geometry": "unobservable", "game_loaded_recommendation": "unknown",
		}
		a.recordDiagnostic(event)
	}()

	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "装备方案无效", http.StatusBadRequest)
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		http.Error(w, "装备方案无效", http.StatusBadRequest)
		return
	}
	if normalized := normalizeItemSetTraceID(request.TraceID); normalized != "" {
		traceID = normalized
	}
	request.TraceID = traceID
	request.RecommendationKey = truncateClientDiagnosticText(request.RecommendationKey)
	request.RequestedPosition = truncateClientDiagnosticText(request.RequestedPosition)
	request.ResolvedPosition = truncateClientDiagnosticText(request.ResolvedPosition)
	request.PositionSource = truncateClientDiagnosticText(request.PositionSource)
	request.GameMode = truncateClientDiagnosticText(request.GameMode)
	request.Tier = truncateClientDiagnosticText(request.Tier)
	applyStage = "validate-storage"
	if request.Storage != "" && request.Storage != "recommended" {
		http.Error(w, "装备方案写入方式无效", http.StatusBadRequest)
		return
	}
	applyStage = "validate-position"
	position, err := normalizeGameplayItemSetPosition(request.Position)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	request.Position = position
	uid = itemSetUID(request.ChampionID, request.Position)
	applyStage = "validate-payload"
	if err := validateGameplayItemSetRequest(request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, block := range request.Blocks {
		requestedItemCount += len(block.Items)
	}
	normalization.RequestedBlocks = diagnosticBlocksFromRequest(request.Blocks)
	normalization.RequestedOrderDigest = itemSetOrderDigest(normalization.RequestedBlocks)

	applyStage = "client-context"
	client, current, err := a.gameplayClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if current.SummonerID <= 0 {
		http.Error(w, "客户端没有提供当前账号编号", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
	defer cancel()
	applyStage = "champ-select-guard"
	observedPhase, err := validateGameplayItemSetContextPhase(ctx, client, current, request.ChampionID)
	phase = observedPhase
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}

	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()
	prices := a.gameplayItemPrices(ctx, client)
	sortGameplayItemSetBlocksByPrice(request.Blocks, prices)
	normalization.SortedBlocks = diagnosticBlocksFromRequest(request.Blocks)
	normalization.SortedOrderDigest = itemSetOrderDigest(normalization.SortedBlocks)
	var itemPurchasable map[int64]bool
	if a.champions != nil {
		itemPurchasable = a.champions.itemPurchasabilitySnapshot()
	}
	apply := applyGameplayItemSet
	if request.Storage == "recommended" {
		apply = applyRecommendedItemSet
	}
	applyStage = "apply"
	uid, title, appliedNormalization, err := apply(ctx, client, current, request, itemPurchasable, func() error {
		latestClient, latestCurrent, latestErr := a.gameplayClient()
		if latestErr != nil || latestClient != client || gameplaySummonerChanged(current, latestCurrent) || (current.AccountID > 0 && latestCurrent.AccountID > 0 && current.AccountID != latestCurrent.AccountID) {
			return errors.New("客户端账号已发生变化，已停止应用装备方案")
		}
		return validateGameplayItemSetContext(ctx, client, latestCurrent, request.ChampionID)
	})
	appliedNormalization.RequestedBlocks = normalization.RequestedBlocks
	appliedNormalization.SortedBlocks = normalization.SortedBlocks
	appliedNormalization.RequestedOrderDigest = normalization.RequestedOrderDigest
	appliedNormalization.SortedOrderDigest = normalization.SortedOrderDigest
	normalization = appliedNormalization
	for _, itemID := range normalization.UnmappedItemIDs {
		a.recordDiagnostic(map[string]any{"event": "item_set_unmapped_item", "diagnostic_schema": 2, "trace_id": traceID, "id": itemID, "champion_id": request.ChampionID})
	}
	if err != nil {
		applyStage = itemSetFailureStage(err, "apply-failed")
		if normalization.WriteTrace != nil {
			applyStage = normalization.WriteTrace.Stage
		}
		http.Error(w, "装备方案应用失败："+safeGameplayError(err), http.StatusConflict)
		return
	}
	a.yieldAutoConfig("items")
	stored = true
	applyStage = "completed"
	if normalization.LegacyCleanupFailed {
		applyStage = "completed-with-legacy-warning"
	}
	result := map[string]any{"applied": true, "stored": true, "uid": uid, "title": title, "storage": normalization.Storage, "traceId": traceID}
	if normalization.LegacyCleanupFailed {
		result["notice"] = "推荐文件已写入，旧 DL 方案未能清理"
	}
	if normalization.UpgradeReplacementCollapsed && !normalization.LegacyCleanupFailed {
		result["notice"] = "炽天使之拥等升级形态已替换为可购买的原始装备（大天使之杖），游戏内叠满后自动升级"
	}
	respondJSON(w, result)
}

func normalizeGameplayItemSetPosition(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "fill", "other":
		return "other", nil
	case "top", "jungle", "middle", "bottom", "utility":
		return strings.ToLower(strings.TrimSpace(value)), nil
	case "mid":
		return "middle", nil
	case "adc":
		return "bottom", nil
	case "support":
		return "utility", nil
	default:
		return "", errors.New("装备方案位置无效")
	}
}

func validateGameplayItemSetRequest(request gameplayItemSetApplyRequest) error {
	if request.ChampionID <= 0 || request.ChampionID > 10000 {
		return errors.New("装备方案英雄无效")
	}
	if request.MapID < 0 || request.MapID > 100000 {
		return errors.New("装备方案地图无效")
	}
	if len(request.Blocks) == 0 || len(request.Blocks) > 20 {
		return errors.New("装备方案分组数量无效")
	}
	for _, block := range request.Blocks {
		blockType := strings.TrimSpace(block.Type)
		if blockType == "" || len([]rune(blockType)) > 64 || len(block.Items) == 0 || len(block.Items) > 20 {
			return errors.New("装备方案分组无效")
		}
		seen := make(map[int64]bool, len(block.Items))
		for _, item := range block.Items {
			if item.ID <= 0 || item.ID > 1000000 || item.Count <= 0 || item.Count > 99 || item.Count > 6 && blockType != "出门装" || seen[item.ID] {
				return errors.New("装备方案包含无效或重复的装备")
			}
			seen[item.ID] = true
		}
	}
	return nil
}

func validateGameplayItemSetContext(ctx context.Context, client *LCUClient, current Summoner, championID int64) error {
	_, err := validateGameplayItemSetContextPhase(ctx, client, current, championID)
	return err
}

// Report the gameflow phase actually observed alongside the guard result. The
// apply diagnostic used to record a hardcoded "ChampSelect" after this guard
// passed, which made the field tautological: it could never show the phase a
// rejected apply was really in. Callers log the returned value instead. An
// empty string means the endpoint could not be read at all.
func validateGameplayItemSetContextPhase(ctx context.Context, client *LCUClient, current Summoner, championID int64) (string, error) {
	var phase string
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
		return "", errors.New("只能在英雄选择阶段应用装备方案")
	}
	observed := strings.TrimSpace(phase)
	if observed != "ChampSelect" {
		return observed, errors.New("只能在英雄选择阶段应用装备方案")
	}
	var session lcuChampSelectSession
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-champ-select/v1/session", nil, &session); err != nil {
		return observed, errors.New("无法确认当前英雄选择")
	}
	currentReference := gameplayReferenceFromSummoner(current)
	for _, player := range session.MyTeam {
		playerReference := normalizeGameplayReference(gameplayReference{
			PlayerRef: visibleChampSelectPlayerReference(player), AlternatePlayerRef: player.ObfuscatedPUUID,
			SummonerID: player.SummonerID, AlternateSummonerID: player.ObfuscatedSummonerID,
		})
		if !gameplayReferencesMatch(currentReference, playerReference) &&
			!gameplayLivePlayerIsCurrent(playerReference, current.PUUID, player.CellID, session.LocalPlayerCellID) {
			continue
		}
		selectedChampionID := player.ChampionID
		if selectedChampionID <= 0 {
			selectedChampionID = player.ChampionPickIntent
		}
		if selectedChampionID <= 0 || selectedChampionID != championID {
			return observed, errors.New("当前选择的英雄已经变化，已停止应用装备方案")
		}
		return observed, nil
	}
	return observed, errors.New("英雄选择中没有找到当前账号")
}

func (a *app) gameplayItemPrices(ctx context.Context, client *LCUClient) map[int64]int64 {
	if a == nil || client == nil {
		return nil
	}
	now := time.Now()
	a.itemSetPriceMu.Lock()
	if len(a.itemSetPrices) > 0 && now.Sub(a.itemSetPricesAt) < 30*time.Minute {
		prices := maps.Clone(a.itemSetPrices)
		a.itemSetPriceMu.Unlock()
		return prices
	}
	a.itemSetPriceMu.Unlock()
	var raw []struct {
		ID         int64 `json:"id"`
		PriceTotal int64 `json:"priceTotal"`
	}
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-game-data/assets/v1/items.json", nil, &raw); err != nil {
		return nil
	}
	prices := make(map[int64]int64, len(raw))
	for _, item := range raw {
		if item.ID > 0 && item.PriceTotal > 0 {
			prices[item.ID] = item.PriceTotal
		}
	}
	if len(prices) == 0 {
		return nil
	}
	a.itemSetPriceMu.Lock()
	a.itemSetPrices, a.itemSetPricesAt = maps.Clone(prices), now
	a.itemSetPriceMu.Unlock()
	return prices
}

func sortGameplayItemSetBlocksByPrice(blocks []gameplayItemSetBlockRequest, prices map[int64]int64) {
	for blockIndex := range blocks {
		items := blocks[blockIndex].Items
		knownIndexes := make([]int, 0, len(items))
		knownItems := make([]gameplayItemSetItemRequest, 0, len(items))
		for itemIndex := range items {
			items[itemIndex].OriginalIndex = itemIndex
			items[itemIndex].PriceTotal = prices[items[itemIndex].ID]
			if items[itemIndex].PriceTotal <= 0 {
				continue
			}
			knownIndexes = append(knownIndexes, itemIndex)
			knownItems = append(knownItems, items[itemIndex])
		}
		sort.SliceStable(knownItems, func(left, right int) bool {
			return knownItems[left].PriceTotal < knownItems[right].PriceTotal
		})
		for index, itemIndex := range knownIndexes {
			items[itemIndex] = knownItems[index]
		}
	}
}

func applyGameplayItemSet(ctx context.Context, client *LCUClient, current Summoner, request gameplayItemSetApplyRequest, itemPurchasable map[int64]bool, beforeWrite func() error) (string, string, gameplayItemSetNormalization, error) {
	path := fmt.Sprintf("/lol-item-sets/v1/item-sets/%d/sets", current.SummonerID)
	var document lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, path, nil, &document); err != nil {
		return "", "", gameplayItemSetNormalization{}, err
	}
	if current.AccountID > 0 {
		if rawAccountID, ok := document["accountId"]; ok {
			var accountID int64
			if err := json.Unmarshal(rawAccountID, &accountID); err != nil || (accountID > 0 && accountID != current.AccountID) {
				return "", "", gameplayItemSetNormalization{}, errors.New("客户端装备方案属于另一个账号")
			}
		}
	}
	itemSet, normalization := newLCUItemSet(request, itemPurchasable)
	normalization.Storage = "lcu"
	normalization.WrittenBlockStats, normalization.WrittenItemCount = itemSetStats(itemSet)
	removedStaleCount, err := upsertLCUItemSetWithCount(document, itemSet)
	normalization.RemovedStaleCount = removedStaleCount
	if err != nil {
		return "", "", normalization, err
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return "", "", normalization, err
		}
	}
	if err := client.RequestJSON(ctx, http.MethodPut, path, document, nil); err != nil {
		return "", "", normalization, err
	}
	var verifiedDocument lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, path, nil, &verifiedDocument); err != nil {
		return "", "", normalization, errors.New("客户端没有返回写入后的装备方案")
	}
	verified, found, err := findLCUItemSet(verifiedDocument, itemSet.UID)
	if found {
		normalization.ReadbackBlocks = diagnosticBlocksFromLCU(verified.Blocks)
		normalization.ReadbackOrderDigest = itemSetOrderDigest(normalization.ReadbackBlocks)
		normalization.ReadbackOrderMatch = normalization.WrittenOrderDigest == normalization.ReadbackOrderDigest
	}
	if err != nil || !found || !sameLCUItemSet(itemSet, verified) || !normalization.ReadbackOrderMatch {
		return "", "", normalization, errors.New("客户端未能确认装备方案写入结果")
	}
	return itemSet.UID, itemSet.Title, normalization, nil
}

func newLCUItemSet(request gameplayItemSetApplyRequest, itemPurchasable map[int64]bool) (lcuItemSet, gameplayItemSetNormalization) {
	blocks := make([]lcuItemSetBlock, 0, len(request.Blocks))
	normalization := gameplayItemSetNormalization{}
	for _, source := range request.Blocks {
		normalization.RequestedItemCount += len(source.Items)
	}
	unmapped := make(map[int64]struct{})
	for blockIndex, source := range request.Blocks {
		items := make([]lcuItemSetItem, 0, len(source.Items))
		seen := make(map[int64]struct{}, len(source.Items))
		for sortedIndex, item := range source.Items {
			itemID := item.ID
			mapping := itemSetItemMapping{
				BlockIndex: blockIndex, RequestedIndex: item.OriginalIndex, SortedIndex: sortedIndex, WrittenIndex: -1,
				RequestedID: item.ID, NormalizedID: item.ID, Count: item.Count, Price: item.PriceTotal, PriceKnown: item.PriceTotal > 0,
				Result: "written",
			}
			if replacement, ok := gameplayItemSetPurchasableReplacements[itemID]; ok {
				itemID = replacement
				mapping.NormalizedID = replacement
				mapping.Result = "replaced-written"
				mapping.Reason = "upgrade-replacement"
				normalization.NormalizedCount++
				normalization.UnpurchasableCount++
			} else if purchasable, known := itemPurchasable[itemID]; known && !purchasable {
				mapping.Result = "written-unpurchasable"
				mapping.Reason = "no-safe-replacement"
				normalization.UnpurchasableCount++
				if _, recorded := unmapped[itemID]; !recorded {
					unmapped[itemID] = struct{}{}
					normalization.UnmappedItemIDs = append(normalization.UnmappedItemIDs, itemID)
				}
			}
			if _, duplicate := seen[itemID]; duplicate {
				mapping.Result = "duplicate-dropped"
				if itemID != item.ID {
					mapping.Reason = "replacement-duplicate"
				} else {
					mapping.Reason = "normalized-duplicate"
				}
				if itemID != item.ID && strings.Contains(strings.TrimSpace(source.Type), "核心") {
					normalization.UpgradeReplacementCollapsed = true
				}
				normalization.ItemMapping = append(normalization.ItemMapping, mapping)
				continue
			}
			seen[itemID] = struct{}{}
			mapping.WrittenIndex = len(items)
			normalization.ItemMapping = append(normalization.ItemMapping, mapping)
			items = append(items, lcuItemSetItem{ID: strconv.FormatInt(itemID, 10), Count: item.Count})
		}
		blocks = append(blocks, lcuItemSetBlock{Type: strings.TrimSpace(source.Type), Items: items})
	}
	associatedMaps := make([]int64, 0, 1)
	if request.MapID > 0 {
		associatedMaps = append(associatedMaps, request.MapID)
	}
	set := lcuItemSet{
		UID: itemSetUID(request.ChampionID, request.Position), Title: itemSetName(request.Position), Type: "custom", Map: "any", Mode: "any",
		StartedFrom: "DL", SortRank: 100, AssociatedChampions: []int64{request.ChampionID}, AssociatedMaps: associatedMaps,
		Blocks: blocks, PreferredItemSlots: []lcuPreferredItemSlot{},
	}
	normalization.WrittenBlocks = diagnosticBlocksFromLCU(set.Blocks)
	normalization.WrittenOrderDigest = itemSetOrderDigest(normalization.WrittenBlocks)
	return set, normalization
}

func itemSetStats(itemSet lcuItemSet) ([]map[string]any, int) {
	stats := make([]map[string]any, 0, len(itemSet.Blocks))
	count := 0
	for _, block := range itemSet.Blocks {
		count += len(block.Items)
		stats = append(stats, map[string]any{"type": strings.TrimSpace(block.Type), "count": len(block.Items)})
	}
	return stats, count
}

func itemSetUID(championID int64, position string) string {
	return fmt.Sprintf("deep-legends-v1-%d-%s", championID, position)
}

func itemSetName(position string) string {
	label := map[string]string{
		"top": "上路", "jungle": "打野", "middle": "中路", "bottom": "下路", "utility": "辅助", "other": "通用",
	}[strings.ToLower(strings.TrimSpace(position))]
	if label == "" {
		label = "通用"
	}
	return "DL · " + label
}

func upsertLCUItemSetWithCount(document lcuItemSetDocument, itemSet lcuItemSet) (int, error) {
	rawSets, ok := document["itemSets"]
	if !ok {
		return 0, errors.New("客户端装备方案结构不受支持")
	}
	var sets []json.RawMessage
	if err := json.Unmarshal(rawSets, &sets); err != nil || sets == nil {
		return 0, errors.New("客户端装备方案结构不受支持")
	}
	encoded, err := json.Marshal(itemSet)
	if err != nil {
		return 0, err
	}
	cleaned := make([]json.RawMessage, 0, len(sets)+1)
	found := false
	removed := 0
	for _, rawSet := range sets {
		var metadata struct {
			UID         string `json:"uid"`
			StartedFrom string `json:"startedFrom"`
		}
		if err := json.Unmarshal(rawSet, &metadata); err != nil || strings.TrimSpace(string(rawSet)) == "null" {
			return 0, errors.New("客户端装备方案集合包含无法识别的数据")
		}
		ownedByDeepLegends := strings.HasPrefix(metadata.UID, "deep-legends-v1-") || strings.EqualFold(strings.TrimSpace(metadata.StartedFrom), "DL")
		if !ownedByDeepLegends {
			cleaned = append(cleaned, rawSet)
			continue
		}
		if metadata.UID == itemSet.UID && !found {
			cleaned = append(cleaned, encoded)
			found = true
			continue
		}
		removed++
	}
	if !found {
		cleaned = append(cleaned, encoded)
	}
	encodedSets, err := json.Marshal(cleaned)
	if err != nil {
		return 0, err
	}
	document["itemSets"] = encodedSets
	return removed, nil
}

func findLCUItemSet(document lcuItemSetDocument, uid string) (lcuItemSet, bool, error) {
	rawSets, ok := document["itemSets"]
	if !ok {
		return lcuItemSet{}, false, errors.New("客户端装备方案结构不受支持")
	}
	var sets []json.RawMessage
	if err := json.Unmarshal(rawSets, &sets); err != nil {
		return lcuItemSet{}, false, err
	}
	var result lcuItemSet
	found := false
	for _, rawSet := range sets {
		var candidate lcuItemSet
		if err := json.Unmarshal(rawSet, &candidate); err != nil {
			return lcuItemSet{}, false, err
		}
		if candidate.UID != uid {
			continue
		}
		if found {
			return lcuItemSet{}, false, errors.New("客户端返回了重复的装备方案")
		}
		result, found = candidate, true
	}
	return result, found, nil
}

func sameLCUItemSet(expected, actual lcuItemSet) bool {
	if expected.UID != actual.UID || expected.Title != actual.Title || expected.Type != actual.Type || expected.Map != actual.Map || expected.Mode != actual.Mode || len(expected.AssociatedChampions) != len(actual.AssociatedChampions) || len(expected.AssociatedMaps) != len(actual.AssociatedMaps) || len(expected.Blocks) != len(actual.Blocks) {
		return false
	}
	for index := range expected.AssociatedChampions {
		if expected.AssociatedChampions[index] != actual.AssociatedChampions[index] {
			return false
		}
	}
	for index := range expected.AssociatedMaps {
		if expected.AssociatedMaps[index] != actual.AssociatedMaps[index] {
			return false
		}
	}
	for blockIndex := range expected.Blocks {
		left, right := expected.Blocks[blockIndex], actual.Blocks[blockIndex]
		if left.Type != right.Type || len(left.Items) != len(right.Items) {
			return false
		}
		for itemIndex := range left.Items {
			if left.Items[itemIndex] != right.Items[itemIndex] {
				return false
			}
		}
	}
	return true
}

type gameplayReplayRequest struct {
	GameID int64  `json:"gameId"`
	Action string `json:"action"`
}
type gameplayReplayMetadata struct {
	DownloadProgress float64 `json:"downloadProgress"`
	GameID           int64   `json:"gameId"`
	State            string  `json:"state"`
}

func (a *app) handleGameplayReplayMetadata(w http.ResponseWriter, r *http.Request) {
	gameID, err := strconv.ParseInt(r.URL.Query().Get("gameId"), 10, 64)
	if err != nil || gameID <= 0 {
		http.Error(w, "对局编号无效", http.StatusBadRequest)
		return
	}
	client, _, err := a.gameplayClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	var metadata gameplayReplayMetadata
	path := fmt.Sprintf("/lol-replays/v1/metadata/%d", gameID)
	if err := client.GetJSON(path, &metadata); err != nil {
		var httpErr *LCUHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			respondJSON(w, map[string]any{"available": false, "state": "unavailable"})
			return
		}
		http.Error(w, "回放状态读取失败", http.StatusConflict)
		return
	}
	respondJSON(w, map[string]any{"available": true, "state": metadata.State, "downloadProgress": metadata.DownloadProgress})
}

func (a *app) handleGameplayReplayAction(w http.ResponseWriter, r *http.Request) {
	var request gameplayReplayRequest
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || request.GameID <= 0 {
		http.Error(w, "回放参数无效", http.StatusBadRequest)
		return
	}
	if request.Action == "" {
		request.Action = "auto"
	}
	if request.Action != "auto" && request.Action != "download" && request.Action != "watch" {
		http.Error(w, "未知回放操作", http.StatusBadRequest)
		return
	}
	client, _, err := a.gameplayClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	action := request.Action
	state := ""
	if action == "auto" {
		var metadata gameplayReplayMetadata
		if err := client.RequestJSON(ctx, http.MethodGet, fmt.Sprintf("/lol-replays/v1/metadata/%d", request.GameID), nil, &metadata); err != nil {
			// 元数据在首次请求下载前通常是 404，这不代表回放不存在：
			// 直接发起下载，让客户端开始拉取回放文件。
			action = "download"
		} else {
			state = metadata.State
			switch metadata.State {
			case "incompatible":
				http.Error(w, "该回放与当前客户端版本不兼容（版本更新后旧对局无法回放）", http.StatusConflict)
				return
			case "watch":
				action = "watch"
			case "downloading", "checking":
				// 已在下载中：不重复触发，交给前端轮询等待。
				respondJSON(w, map[string]any{"accepted": true, "action": "download", "state": metadata.State, "downloadProgress": metadata.DownloadProgress})
				return
			default:
				action = "download"
			}
		}
	}
	path := fmt.Sprintf("/lol-replays/v1/rofls/%d/%s", request.GameID, action)
	if err := client.RequestJSON(ctx, http.MethodPost, path, map[string]string{"componentType": "replay-button_match-history"}, nil); err != nil {
		if action == "download" {
			http.Error(w, "客户端拒绝下载这场回放：官方回放只保留当前版本的对局", http.StatusConflict)
			return
		}
		http.Error(w, "回放操作失败："+safeGameplayError(err), http.StatusConflict)
		return
	}
	respondJSON(w, map[string]any{"accepted": true, "action": action, "state": state})
}

type gameplayPerk struct {
	ID                 int64    `json:"id"`
	Name               string   `json:"name"`
	IconPath           string   `json:"iconPath"`
	StyleID            int64    `json:"styleId,omitempty"`
	ShortDescription   string   `json:"shortDesc,omitempty"`
	LongDescription    string   `json:"longDesc,omitempty"`
	EndOfGameStatDescs []string `json:"eogDescs,omitempty"`
}

// Riot Client's perkstyles.json has shipped both full perk objects and the
// compact integer-ID form. Keep the public response uniform so the browser can
// always render slot entries as objects, then enrich ID-only entries from
// perks.json in handleGameplayPerks.
func (perk *gameplayPerk) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*perk = gameplayPerk{}
		return nil
	}
	if first := trimmed[0]; (first >= '0' && first <= '9') || first == '-' {
		var id int64
		if err := json.Unmarshal([]byte(trimmed), &id); err != nil {
			return err
		}
		*perk = gameplayPerk{ID: id}
		return nil
	}
	type gameplayPerkAlias gameplayPerk
	var decoded gameplayPerkAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw struct {
		EndOfGameStatDescs []string `json:"endOfGameStatDescs"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(decoded.EndOfGameStatDescs) == 0 {
		decoded.EndOfGameStatDescs = raw.EndOfGameStatDescs
	}
	*perk = gameplayPerk(decoded)
	return nil
}

type gameplayPerkSlot struct {
	Type  string         `json:"type,omitempty"`
	Perks []gameplayPerk `json:"perks"`
}
type gameplayPerkStyle struct {
	Tooltip  string             `json:"tooltip,omitempty"`
	ID       int64              `json:"id"`
	Name     string             `json:"name"`
	IconPath string             `json:"iconPath"`
	Slots    []gameplayPerkSlot `json:"slots"`
}

func parseGameplayPerkStyles(data []byte) ([]gameplayPerkStyle, error) {
	var wrapped struct {
		Styles []gameplayPerkStyle `json:"styles"`
	}
	wrappedErr := json.Unmarshal(data, &wrapped)
	if wrappedErr == nil && len(wrapped.Styles) > 0 {
		return wrapped.Styles, nil
	}
	var styles []gameplayPerkStyle
	arrayErr := json.Unmarshal(data, &styles)
	if arrayErr == nil && len(styles) > 0 {
		return styles, nil
	}
	if wrappedErr != nil && arrayErr != nil {
		return nil, fmt.Errorf("解析符文树目录失败（包装对象: %v；裸数组: %w）", wrappedErr, arrayErr)
	}
	return nil, errors.New("客户端符文树目录为空")
}

type gameplayItem struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IconPath    string `json:"iconPath,omitempty"`
	Price       int64  `json:"price,omitempty"`
}

type gameplaySummonerSpell struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IconPath    string `json:"iconPath,omitempty"`
}

type gameplayAugment struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description,omitempty"`
	Rarity           string `json:"rarity,omitempty"`
	IconPath         string `json:"iconPath,omitempty"`
	FallbackIconPath string `json:"fallbackIconPath,omitempty"`
	// R318 P8：统一目录返回的有序图标候选链；未知编号没有名称/图标。
	IconCandidates []gameplayAugmentIcon `json:"iconCandidates,omitempty"`
	Unknown        bool                  `json:"unknown,omitempty"`
}

type gameplayAugmentRaw struct {
	ID                   int64  `json:"id"`
	Name                 string `json:"name"`
	NameTRA              string `json:"nameTRA"`
	SimpleNameTRA        string `json:"simpleNameTRA"`
	Description          string `json:"description"`
	Desc                 string `json:"desc"`
	Tooltip              string `json:"tooltip"`
	Rarity               string `json:"rarity"`
	AugmentSmallIconPath string `json:"augmentSmallIconPath"`
	IconPath             string `json:"iconPath"`
}

const gameplayPerkCatalogTTL = 30 * time.Minute

type gameplayPerkCatalogResponse struct {
	AugmentsPending bool `json:"augmentsPending,omitempty"`
	source          string
	Styles          []gameplayPerkStyle `json:"styles"`
	StatModSlots    []gameplayPerkSlot  `json:"statModSlots"`
	Perks           []gameplayPerk      `json:"perks"`
	Augments        []gameplayAugment   `json:"augments"`
}

type gameplayPerkCatalogCacheEntry struct {
	loadedAt time.Time
	payload  gameplayPerkCatalogResponse
}

func (a *app) handleGameplayPerks(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	client, _, clientErr := a.gameplayClient()
	cacheKey, _ := clientCatalogKey(client)
	if clientErr != nil {
		client = nil
		cacheKey = "ddragon"
	}
	payload, err := a.cachedGameplayPerkCatalog(r.Context(), cacheKey, func() (gameplayPerkCatalogResponse, error) {
		return a.loadGameplayPerkCatalog(r.Context(), client)
	})
	if err == nil {
		if client != nil {
			payload = a.resolveStatModIconPathsForClient(r.Context(), client, payload)
		}
		payload = a.enrichPerkAugments(cacheKey, client, payload)
		// catalog may already have been cached. Merge it on every response.
		payload.Augments = mergeGameplayAugmentMetadata(payload.Augments, currentMayhemMetadataRows())
		payload.Augments = preferBundledAugmentIcons(mergeGameplayAugmentMetadata(payload.Augments, bundledAugmentCatalog()))
	}
	source := payload.source
	if source == "" {
		source = cacheKey
	}
	a.reportCatalogLoad("perks", source, len(payload.Perks), started, err)
	if err != nil {
		http.Error(w, "客户端未提供符文图标目录", http.StatusNotFound)
		return
	}
	respondJSON(w, payload)
}

// Keep the offline augment icon index independent from the slower rune catalog.
// Overview cards can paint their exact-ID artwork as soon as this local response
// arrives, while the full perk catalog continues loading for rune details.
func (a *app) handleGameplayAugments(w http.ResponseWriter, r *http.Request) {
	provider := a.championDataProvider()
	var local []gameplayAugment
	if provider != nil && provider.gameplayAugments != nil {
		if rows, err := provider.gameplayAugments(r.Context()); err == nil {
			local = rows
		}
	}
	var augments []gameplayAugment
	if provider != nil {
		augments = provider.unifiedAugmentCatalog(local)
	} else {
		augments = bundledAugmentCatalog()
	}
	ids := parseAugmentIDs(r.URL.Query().Get("ids"))
	if len(ids) > 0 {
		missing := missingAugmentIDs(augments, ids)
		if len(missing) > 0 {
			a.resolveAugmentIDs(r.Context(), provider, missing)
			augments = provider.unifiedAugmentCatalog(local)
		}
		augments = filterAugmentIDs(augments, ids)
	}
	if len(augments) == 0 {
		http.Error(w, "海克斯图标目录暂不可用", http.StatusServiceUnavailable)
		return
	}
	version := ""
	if provider != nil {
		version = provider.augmentCatalogVersion(augments)
	}
	respondJSON(w, struct {
		Augments       []gameplayAugment `json:"augments"`
		CatalogVersion string            `json:"catalogVersion,omitempty"`
	}{Augments: augments, CatalogVersion: version})
}

func parseAugmentIDs(raw string) []int64 {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[int64]bool{}
	ids := make([]int64, 0, 16)
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 || id > 100000 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) >= 64 {
			break
		}
	}
	return ids
}

func missingAugmentIDs(rows []gameplayAugment, ids []int64) []int64 {
	known := make(map[int64]bool, len(rows))
	for _, row := range rows {
		if !row.Unknown {
			known[row.ID] = true
		}
	}
	missing := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

func filterAugmentIDs(rows []gameplayAugment, ids []int64) []gameplayAugment {
	byID := make(map[int64]gameplayAugment, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	result := make([]gameplayAugment, 0, len(ids))
	for _, id := range ids {
		if row, ok := byID[id]; ok {
			result = append(result, row)
		} else {
			// 补全后仍查不到：返回显式的未知条目，前端只画统一占位图形并短期缓存。
			result = append(result, gameplayAugment{ID: id, Unknown: true})
		}
	}
	return result
}

type gameplayPerkCatalogFallback struct{ payload gameplayPerkCatalogResponse }

func (e *gameplayPerkCatalogFallback) Error() string { return "catalog fallback bypasses client cache" }

func (a *app) cachedGameplayPerkCatalog(ctx context.Context, key string, loader func() (gameplayPerkCatalogResponse, error)) (gameplayPerkCatalogResponse, error) {
	a.perkCatalogMu.Lock()
	if entry, ok := a.perkCatalog[key]; ok && time.Since(entry.loadedAt) < gameplayPerkCatalogTTL {
		a.perkCatalogMu.Unlock()
		return entry.payload, nil
	}
	cache := a.perkCatalogDisk
	a.perkCatalogMu.Unlock()
	if cache == nil {
		prepared := newPublicBinaryCache(a.storage, "perk-catalog", 8, 4<<20)
		a.perkCatalogMu.Lock()
		if a.perkCatalogDisk == nil {
			a.perkCatalogDisk = prepared
		}
		cache = a.perkCatalogDisk
		a.perkCatalogMu.Unlock()
	}
	var fallback *gameplayPerkCatalogFallback
	data, err := cache.load(ctx, "normalized-perks-v2|"+key, gameplayPerkCatalogTTL, 24*time.Hour, !strings.HasPrefix(key, "lcu-unversioned:"), func(context.Context) ([]byte, error) {
		payload, err := loader()
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(key, "lcu-versioned|") && payload.source == "ddragon" {
			return nil, &gameplayPerkCatalogFallback{payload: payload}
		}
		return json.Marshal(payload)
	})
	if errors.As(err, &fallback) {
		return fallback.payload, nil
	}
	if err != nil {
		return gameplayPerkCatalogResponse{}, err
	}
	var payload gameplayPerkCatalogResponse
	if err = json.Unmarshal(data, &payload); err != nil {
		return payload, err
	}
	payload.source = key
	if strings.HasPrefix(key, "lcu-") {
		payload.source = "lcu"
	}
	a.perkCatalogMu.Lock()
	defer a.perkCatalogMu.Unlock()
	if a.perkCatalog == nil {
		a.perkCatalog = make(map[string]gameplayPerkCatalogCacheEntry)
	}
	// Do not overwrite enrichment already published by an overlapping request.
	if entry, ok := a.perkCatalog[key]; ok && time.Since(entry.loadedAt) < gameplayPerkCatalogTTL {
		return entry.payload, nil
	}
	if len(a.perkCatalog) >= 8 {
		oldest := ""
		for candidate, entry := range a.perkCatalog {
			if oldest == "" || entry.loadedAt.Before(a.perkCatalog[oldest].loadedAt) {
				oldest = candidate
			}
		}
		delete(a.perkCatalog, oldest)
	}
	a.perkCatalog[key] = gameplayPerkCatalogCacheEntry{loadedAt: time.Now(), payload: payload}
	return payload, nil
}

func (a *app) loadGameplayPerkCatalog(ctx context.Context, client *LCUClient) (gameplayPerkCatalogResponse, error) {
	if client == nil {
		// 客户端未连接（例如只查看韩服页签）时改用 Data Dragon 中文目录。
		styles, perks, fallbackErr := a.fallbackGameplayPerks(ctx)
		if fallbackErr != nil {
			a.recordDiagnostic(map[string]any{
				"event": "perk_catalog_failed", "source": "ddragon", "reason": safeDiagnosticReason(fallbackErr),
				"payload_bytes": 0, "payload_prefix_shape": "unavailable",
			})
			return gameplayPerkCatalogResponse{}, fallbackErr
		}
		perks = a.enrichPerkEffectTemplates(ctx, perks)
		styles, perks, enriched, missingIcons := normalizeGameplayPerkCatalog(styles, perks)
		styles, statModSlots := splitGameplayStatModSlots(styles)
		if len(statModSlots) == 0 {
			statModSlots = defaultGameplayStatModSlots()
		}
		a.recordDiagnostic(map[string]any{
			"event": "perk_catalog_loaded", "source": "ddragon", "styles": len(styles), "perks": len(perks),
			"enriched_from_perks_json": enriched, "missing_icon_path": missingIcons,
		})
		return gameplayPerkCatalogResponse{source: "ddragon", Styles: styles, StatModSlots: statModSlots, Perks: perks}, nil
	}
	styleData, styleErr := a.clientCatalogBytes(ctx, client, "/lol-game-data/assets/v1/perkstyles.json")
	var styles []gameplayPerkStyle
	if styleErr == nil {
		styles, styleErr = parseGameplayPerkStyles(styleData)
		if styleErr != nil {
			a.recordDiagnostic(map[string]any{
				"event": "perk_catalog_failed", "source": "lcu", "reason": safeDiagnosticReason(styleErr),
				"payload_bytes": len(styleData), "payload_prefix_shape": diagnosticPayloadPrefixShape(styleData),
			})
		}
	} else {
		a.recordDiagnostic(map[string]any{
			"event": "perk_catalog_failed", "source": "lcu", "reason": safeDiagnosticReason(styleErr),
			"payload_bytes": 0, "payload_prefix_shape": "unavailable",
		})
	}
	var perks []gameplayPerk
	perkErr := a.clientCatalogJSON(ctx, client, "/lol-game-data/assets/v1/perks.json", &perks)
	if perkErr != nil {
		a.recordDiagnostic(map[string]any{
			"event": "perk_catalog_failed", "source": "lcu", "catalog": "perks.json", "reason": safeDiagnosticReason(perkErr),
			"payload_bytes": 0, "payload_prefix_shape": "unavailable",
		})
	} else if len(perks) == 0 {
		a.recordDiagnostic(map[string]any{
			"event": "perk_catalog_failed", "source": "lcu", "catalog": "perks.json", "reason": "符文条目目录为空",
			"payload_bytes": 0, "payload_prefix_shape": "json_array",
		})
	}
	source := "lcu"
	if styleErr != nil || len(styles) == 0 || perkErr != nil || len(perks) == 0 {
		fallbackStyles, fallbackPerks, fallbackErr := a.fallbackGameplayPerks(ctx)
		if fallbackErr == nil {
			if styleErr != nil || len(styles) == 0 {
				styles = fallbackStyles
				source = "ddragon"
			}
			if perkErr != nil || len(perks) == 0 {
				perks = fallbackPerks
				source = "ddragon"
			}
		} else if styleErr != nil || len(styles) == 0 {
			a.recordDiagnostic(map[string]any{
				"event": "perk_catalog_failed", "source": "ddragon", "reason": safeDiagnosticReason(fallbackErr),
				"payload_bytes": 0, "payload_prefix_shape": "unavailable",
			})
			return gameplayPerkCatalogResponse{}, fallbackErr
		}
	}
	if source == "ddragon" {
		perks = a.enrichPerkEffectTemplates(ctx, perks)
	}
	styles, perks, enriched, missingIcons := normalizeGameplayPerkCatalog(styles, perks)
	styles, statModSlots := splitGameplayStatModSlots(styles)
	if len(statModSlots) == 0 {
		statModSlots = defaultGameplayStatModSlots()
	}
	catalog := gameplayPerkCatalogResponse{source: source, Styles: styles, StatModSlots: statModSlots, Perks: perks}
	if client != nil {
		catalog = a.resolveStatModIconPathsForClient(ctx, client, catalog)
	}
	a.recordDiagnostic(map[string]any{
		"event": "perk_catalog_loaded", "source": source, "styles": len(catalog.Styles), "perks": len(catalog.Perks),
		"enriched_from_perks_json": enriched, "missing_icon_path": missingIcons,
	})
	return catalog, nil
}

func normalizeGameplayPerkCatalog(styles []gameplayPerkStyle, perks []gameplayPerk) ([]gameplayPerkStyle, []gameplayPerk, int, int) {
	perkByID := make(map[int64]gameplayPerk, len(perks))
	for _, perk := range perks {
		perkByID[perk.ID] = perk
	}
	enriched := 0
	for styleIndex := range styles {
		for slotIndex := range styles[styleIndex].Slots {
			for perkIndex := range styles[styleIndex].Slots[slotIndex].Perks {
				entry := &styles[styleIndex].Slots[slotIndex].Perks[perkIndex]
				catalogEntry, ok := perkByID[entry.ID]
				if !ok {
					continue
				}
				idOnly := entry.Name == "" && entry.IconPath == "" && entry.ShortDescription == "" && entry.LongDescription == "" && entry.StyleID == 0
				if entry.Name == "" {
					entry.Name = catalogEntry.Name
				}
				if entry.IconPath == "" {
					entry.IconPath = catalogEntry.IconPath
				}
				if entry.ShortDescription == "" {
					entry.ShortDescription = catalogEntry.ShortDescription
				}
				if entry.LongDescription == "" {
					entry.LongDescription = catalogEntry.LongDescription
				}
				if len(entry.EndOfGameStatDescs) == 0 {
					entry.EndOfGameStatDescs = catalogEntry.EndOfGameStatDescs
				}
				if entry.StyleID == 0 {
					entry.StyleID = catalogEntry.StyleID
				}
				if idOnly {
					enriched++
				}
			}
		}
	}
	missingIcons := 0
	for index := range styles {
		styles[index].IconPath = sanitizeAssetPath(styles[index].IconPath)
		if styles[index].IconPath == "" {
			missingIcons++
		}
		for slotIndex := range styles[index].Slots {
			for perkIndex := range styles[index].Slots[slotIndex].Perks {
				styles[index].Slots[slotIndex].Perks[perkIndex].IconPath = sanitizeAssetPath(styles[index].Slots[slotIndex].Perks[perkIndex].IconPath)
				if styles[index].Slots[slotIndex].Perks[perkIndex].IconPath == "" {
					missingIcons++
				}
			}
		}
	}
	for index := range perks {
		perks[index].IconPath = sanitizeAssetPath(perks[index].IconPath)
		if perks[index].IconPath == "" {
			missingIcons++
		}
	}
	return styles, perks, enriched, missingIcons
}

func splitGameplayStatModSlots(styles []gameplayPerkStyle) ([]gameplayPerkStyle, []gameplayPerkSlot) {
	var statModSlots []gameplayPerkSlot
	for styleIndex := range styles {
		kept := make([]gameplayPerkSlot, 0, len(styles[styleIndex].Slots))
		styleStatMods := make([]gameplayPerkSlot, 0, 3)
		for _, slot := range styles[styleIndex].Slots {
			if strings.EqualFold(strings.TrimSpace(slot.Type), "kStatMod") {
				styleStatMods = append(styleStatMods, slot)
				continue
			}
			kept = append(kept, slot)
		}
		styles[styleIndex].Slots = kept
		if len(statModSlots) == 0 && len(styleStatMods) > 0 {
			statModSlots = styleStatMods
		}
	}
	return styles, statModSlots
}

func defaultGameplayStatModSlots() []gameplayPerkSlot {
	perk := func(id int64, name, icon string) gameplayPerk {
		return gameplayPerk{ID: id, Name: name, IconPath: ddragonStatModIconPath(icon), LongDescription: runeShardDescription(int(id))}
	}
	adaptive := perk(5008, "适应之力", "StatModsAdaptiveForceIcon.png")
	healthScaling := perk(5001, "成长生命值", "StatModsHealthPlusIcon.png")
	return []gameplayPerkSlot{
		{Type: "kStatMod", Perks: []gameplayPerk{
			perk(5005, "攻击速度", "StatModsAttackSpeedIcon.png"), adaptive, perk(5007, "技能急速", "StatModsCDRScalingIcon.png"),
		}},
		{Type: "kStatMod", Perks: []gameplayPerk{
			adaptive, perk(5010, "移动速度", "StatModsMovementSpeedIcon.png"), healthScaling,
		}},
		{Type: "kStatMod", Perks: []gameplayPerk{
			perk(5011, "生命值", "StatModsHealthScalingIcon.png"), perk(5013, "韧性", "StatModsTenacityIcon.png"), healthScaling,
		}},
	}
}

func statModIconFileByID(id int64) (string, bool) {
	file, ok := map[int64]string{
		5001: "StatModsHealthPlusIcon.png",
		5005: "StatModsAttackSpeedIcon.png",
		5007: "StatModsCDRScalingIcon.png",
		5008: "StatModsAdaptiveForceIcon.png",
		5010: "StatModsMovementSpeedIcon.png",
		5011: "StatModsHealthScalingIcon.png",
		5013: "StatModsTenacityIcon.png",
	}[id]
	return file, ok
}

func clientLocalStatModIconPath(file string) string {
	return "/lol-game-data/assets/v1/perk-images/StatMods/" + file
}

func ddragonStatModIconPath(file string) string {
	return "ddragon:/cdn/img/perk-images/StatMods/" + file
}

func isLocalClientAssetPath(path string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(path)), "/lol-game-data/assets/")
}

type statModClientProbeEntry struct {
	results map[string]bool
	at      time.Time
}

var statModLocalProbes struct {
	mu      sync.Mutex
	clients map[*LCUClient]statModClientProbeEntry
}

// probeClientStatModIcon 验证当前已连接客户端本机是否能提供指定属性碎片图标；
// 结果按客户端缓存，避免后续请求重复探测，同时命中时顺手预热资产缓存。
func (a *app) probeClientStatModIcon(ctx context.Context, client *LCUClient, localPath string) bool {
	if a == nil || client == nil || !isLocalClientAssetPath(localPath) {
		return false
	}
	statModLocalProbes.mu.Lock()
	if entry, ok := statModLocalProbes.clients[client]; ok {
		if available, probed := entry.results[localPath]; probed {
			statModLocalProbes.mu.Unlock()
			return available
		}
	}
	statModLocalProbes.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	data, err := a.loadAsset(probeCtx, localPath, 2*1024*1024, 0, func(loadCtx context.Context) ([]byte, error) {
		return a.loadClientIcon(loadCtx, client, localPath)
	})
	available := err == nil && len(data) > 0 && strings.HasPrefix(http.DetectContentType(data), "image/")
	if ctx.Err() == nil {
		statModLocalProbes.mu.Lock()
		if statModLocalProbes.clients == nil {
			statModLocalProbes.clients = make(map[*LCUClient]statModClientProbeEntry)
		}
		if _, exists := statModLocalProbes.clients[client]; !exists && len(statModLocalProbes.clients) >= 16 {
			var oldestKey *LCUClient
			var oldestAt time.Time
			for candidate, entry := range statModLocalProbes.clients {
				if oldestKey == nil || entry.at.Before(oldestAt) {
					oldestKey, oldestAt = candidate, entry.at
				}
			}
			if oldestKey != nil {
				delete(statModLocalProbes.clients, oldestKey)
			}
		}
		entry := statModLocalProbes.clients[client]
		if entry.results == nil {
			entry.results = make(map[string]bool, 8)
		}
		entry.results[localPath] = available
		entry.at = time.Now()
		statModLocalProbes.clients[client] = entry
		statModLocalProbes.mu.Unlock()
	}
	return available
}

// resolveStatModIconPathsForClient 在客户端已连接时优先将属性碎片图标解析为本机 LCU 路径，
// 本机取不到时回退 DataDragon；返回副本以避免并发修改缓存中的共享切片。
func (a *app) resolveStatModIconPathsForClient(ctx context.Context, client *LCUClient, payload gameplayPerkCatalogResponse) gameplayPerkCatalogResponse {
	if client == nil {
		return payload
	}
	perkLocalByID := make(map[int64]string, 8)
	for _, perk := range payload.Perks {
		if _, isShard := statModIconFileByID(perk.ID); isShard && isLocalClientAssetPath(perk.IconPath) {
			perkLocalByID[perk.ID] = perk.IconPath
		}
	}
	needProbeFiles := make(map[string]struct{}, 7)
	collectNeedProbe := func(perk gameplayPerk) {
		file, isShard := statModIconFileByID(perk.ID)
		if !isShard || isLocalClientAssetPath(perk.IconPath) {
			return
		}
		if _, hasLocal := perkLocalByID[perk.ID]; hasLocal {
			return
		}
		needProbeFiles[file] = struct{}{}
	}
	for _, slot := range payload.StatModSlots {
		for _, perk := range slot.Perks {
			collectNeedProbe(perk)
		}
	}
	for _, perk := range payload.Perks {
		collectNeedProbe(perk)
	}
	if len(needProbeFiles) == 0 && len(perkLocalByID) == 0 {
		return payload
	}
	probed := make(map[string]bool, len(needProbeFiles))
	if len(needProbeFiles) > 0 {
		// 仅 7 个本机属性碎片文件，按确定顺序串行探测并按客户端缓存，避免与既有 LCU 目录读取并发争抢。
		files := make([]string, 0, len(needProbeFiles))
		for file := range needProbeFiles {
			files = append(files, file)
		}
		sort.Strings(files)
		for _, file := range files {
			probed[file] = a.probeClientStatModIcon(ctx, client, clientLocalStatModIconPath(file))
		}
	}
	resolveIcon := func(perk gameplayPerk) string {
		file, isShard := statModIconFileByID(perk.ID)
		if !isShard {
			return perk.IconPath
		}
		if isLocalClientAssetPath(perk.IconPath) {
			return perk.IconPath
		}
		if localPath, ok := perkLocalByID[perk.ID]; ok {
			return localPath
		}
		if probed[file] {
			return clientLocalStatModIconPath(file)
		}
		return ddragonStatModIconPath(file)
	}
	out := payload
	if len(payload.StatModSlots) > 0 {
		out.StatModSlots = make([]gameplayPerkSlot, len(payload.StatModSlots))
		for i, slot := range payload.StatModSlots {
			clonedSlot := slot
			if len(slot.Perks) > 0 {
				clonedSlot.Perks = make([]gameplayPerk, len(slot.Perks))
				for j, perk := range slot.Perks {
					perk.IconPath = resolveIcon(perk)
					clonedSlot.Perks[j] = perk
				}
			}
			out.StatModSlots[i] = clonedSlot
		}
	}
	if len(payload.Perks) > 0 {
		out.Perks = make([]gameplayPerk, len(payload.Perks))
		for i, perk := range payload.Perks {
			perk.IconPath = resolveIcon(perk)
			out.Perks[i] = perk
		}
	}
	return out
}

func loadGameplayAugmentsFromClient(client *LCUClient) ([]gameplayAugment, error) {
	var raw []gameplayAugmentRaw
	if err := client.GetJSON("/lol-game-data/assets/v1/cherry-augments.json", &raw); err != nil {
		return nil, err
	}
	return normalizeGameplayAugments(raw), nil
}

func (a *app) fallbackGameplayAugments(ctx context.Context) ([]gameplayAugment, error) {
	if catalog := bundledAugmentCatalog(); len(catalog) > 0 {
		return catalog, nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	catalog, err := a.championDataProvider().loadCommunityDragonAugments(loadCtx)
	// This catalog backs ID-to-icon lookups, so it must retain both Kiwi and
	// Cherry namespaces just like the LCU catalog path.
	return catalog, err
}

func normalizeGameplayAugments(raw []gameplayAugmentRaw) []gameplayAugment {
	result := make([]gameplayAugment, 0, len(raw))
	seen := make(map[int64]bool, len(raw))
	for _, source := range raw {
		if source.ID <= 0 || seen[source.ID] {
			continue
		}
		name := strings.TrimSpace(source.NameTRA)
		if name == "" {
			name = strings.TrimSpace(source.SimpleNameTRA)
		}
		if name == "" {
			name = strings.TrimSpace(source.Name)
		}
		if name == "" {
			continue
		}
		description := cleanMarkup(firstNonEmpty(source.Description, source.Desc))
		if description == "" {
			description = cleanMarkup(source.Tooltip)
		}
		iconPath := sanitizeAssetPath(source.AugmentSmallIconPath)
		if iconPath == "" {
			iconPath = sanitizeAssetPath(source.IconPath)
		}
		iconPath, fallbackIconPath := normalizeAugmentIconPaths(iconPath)
		seen[source.ID] = true
		result = append(result, gameplayAugment{ID: source.ID, Name: name, Description: description, Rarity: strings.TrimSpace(source.Rarity), IconPath: iconPath, FallbackIconPath: fallbackIconPath})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// normalizeAugmentIconPaths promotes an explicitly named small icon to the
// official large artwork while retaining the small asset for load failures.
// Other filenames are left untouched because not every catalog entry follows
// the *_small.png naming convention.
func normalizeAugmentIconPaths(path string) (string, string) {
	path = sanitizeAssetPath(path)
	if path == "" {
		return "", ""
	}
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, "/cherry/augments/icons/drop_bear_small.png") || strings.HasSuffix(lower, "/cherry/augments/icons/drop_bear_large.png") {
		// Verified in the actual game asset directory: no _large file; the
		// unsuffixed artwork is colored, whereas _small is a monochrome glyph.
		directory := path[:strings.LastIndex(path, "/")+1]
		return directory + "drop_bear.png", directory + "drop_bear_small.png"
	}
	const suffix = "_small.png"
	if !strings.HasSuffix(lower, suffix) {
		return path, ""
	}
	large := path[:len(path)-len(suffix)] + "_large.png"
	return large, path
}

func (a *app) handleGameplayItems(w http.ResponseWriter, r *http.Request) {
	client, _, err := a.gameplayClient()
	if err != nil {
		items, fallbackErr := a.fallbackGameplayItems(r.Context())
		if fallbackErr != nil {
			http.Error(w, "客户端未提供装备目录", http.StatusNotFound)
			return
		}
		respondJSON(w, map[string]any{"items": items})
		return
	}
	var raw []struct {
		ID               int64  `json:"id"`
		Name             string `json:"name"`
		DisplayName      string `json:"displayName"`
		Description      string `json:"description"`
		ShortDescription string `json:"shortDescription"`
		IconPath         string `json:"iconPath"`
		ImagePath        string `json:"imagePath"`
		PriceTotal       int64  `json:"priceTotal"`
	}
	catalogStarted := time.Now()
	catalogErr := a.clientCatalogJSON(r.Context(), client, "/lol-game-data/assets/v1/items.json", &raw)
	a.reportCatalogLoad("items", "lcu", len(raw), catalogStarted, catalogErr)
	if catalogErr != nil || len(raw) == 0 {
		items, fallbackErr := a.fallbackGameplayItems(r.Context())
		if fallbackErr != nil {
			http.Error(w, "客户端未提供装备目录", http.StatusNotFound)
			return
		}
		respondJSON(w, map[string]any{"items": items})
		return
	}
	items := make([]gameplayItem, 0, len(raw))
	for _, source := range raw {
		name := strings.TrimSpace(source.Name)
		if name == "" {
			name = strings.TrimSpace(source.DisplayName)
		}
		description := cleanMarkup(source.Description)
		if description == "" {
			description = cleanMarkup(source.ShortDescription)
		}
		iconPath := sanitizeAssetPath(source.IconPath)
		if iconPath == "" {
			iconPath = sanitizeAssetPath(source.ImagePath)
		}
		if source.ID > 0 {
			items = append(items, gameplayItem{ID: source.ID, Name: name, Description: description, IconPath: iconPath, Price: source.PriceTotal})
		}
	}
	if len(items) == 0 {
		items, err = a.fallbackGameplayItems(r.Context())
		if err != nil {
			http.Error(w, "客户端未提供有效的装备目录", http.StatusNotFound)
			return
		}
	}
	respondJSON(w, map[string]any{"items": items})
}

func (a *app) handleGameplaySummonerSpells(w http.ResponseWriter, r *http.Request) {
	client, _, err := a.gameplayClient()
	if err != nil {
		spells, fallbackErr := a.fallbackGameplaySummonerSpells(r.Context())
		if fallbackErr != nil {
			http.Error(w, "客户端未提供召唤师技能目录", http.StatusNotFound)
			return
		}
		respondJSON(w, map[string]any{"spells": spells})
		return
	}
	var raw []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		IconPath    string `json:"iconPath"`
		ImagePath   string `json:"imagePath"`
	}
	catalogStarted := time.Now()
	catalogErr := a.clientCatalogJSON(r.Context(), client, "/lol-game-data/assets/v1/summoner-spells.json", &raw)
	a.reportCatalogLoad("summoner-spells", "lcu", len(raw), catalogStarted, catalogErr)
	if catalogErr != nil || len(raw) == 0 {
		spells, fallbackErr := a.fallbackGameplaySummonerSpells(r.Context())
		if fallbackErr != nil {
			http.Error(w, "客户端未提供召唤师技能目录", http.StatusNotFound)
			return
		}
		respondJSON(w, map[string]any{"spells": spells})
		return
	}
	spells := make([]gameplaySummonerSpell, 0, len(raw))
	for _, source := range raw {
		iconPath := sanitizeAssetPath(source.IconPath)
		if iconPath == "" {
			iconPath = sanitizeAssetPath(source.ImagePath)
		}
		if source.ID > 0 {
			spells = append(spells, gameplaySummonerSpell{ID: source.ID, Name: strings.TrimSpace(source.Name), Description: cleanMarkup(source.Description), IconPath: iconPath})
		}
	}
	if len(spells) == 0 {
		spells, err = a.fallbackGameplaySummonerSpells(r.Context())
		if err != nil {
			http.Error(w, "客户端未提供有效的召唤师技能目录", http.StatusNotFound)
			return
		}
	}
	respondJSON(w, map[string]any{"spells": spells})
}

// ---------- 未连接客户端时的 Data Dragon 目录兜底 ----------
// iconPath 以 "ddragon:" 前缀标记，前端会改走 /api/champion-asset 代理。

func (a *app) fallbackGameplayItems(ctx context.Context) (result []gameplayItem, resultErr error) {
	started := time.Now()
	defer func() { a.reportCatalogLoad("items", "ddragon", len(result), started, resultErr) }()
	loadCtx, cancel := context.WithTimeout(withDDragonForegroundRequired(ctx), 12*time.Second)
	defer cancel()
	descriptions, err := a.champions.loadStaticDescriptions(loadCtx)
	if err != nil {
		return nil, err
	}
	items := make([]gameplayItem, 0, len(descriptions))
	for key, description := range descriptions {
		file, ok := strings.CutPrefix(key, "item/")
		if !ok {
			continue
		}
		id, parseErr := strconv.ParseInt(strings.TrimSuffix(file, ".png"), 10, 64)
		if parseErr != nil || id <= 0 {
			continue
		}
		items = append(items, gameplayItem{ID: id, Name: description.Name, Description: description.Description, IconPath: "ddragon:" + description.Path, Price: description.Price})
	}
	if len(items) == 0 {
		return nil, errors.New("Data Dragon 装备目录为空")
	}
	sort.Slice(items, func(left, right int) bool { return items[left].ID < items[right].ID })
	return items, nil
}

func (a *app) fallbackGameplaySummonerSpells(ctx context.Context) (result []gameplaySummonerSpell, resultErr error) {
	started := time.Now()
	defer func() { a.reportCatalogLoad("summoner-spells", "ddragon", len(result), started, resultErr) }()
	loadCtx, cancel := context.WithTimeout(withDDragonForegroundRequired(ctx), 12*time.Second)
	defer cancel()
	descriptions, err := a.champions.loadStaticDescriptions(loadCtx)
	if err != nil {
		return nil, err
	}
	spells := make([]gameplaySummonerSpell, 0, 24)
	for key, description := range descriptions {
		rawID, ok := strings.CutPrefix(key, "spell-id/")
		if !ok {
			continue
		}
		id, parseErr := strconv.ParseInt(rawID, 10, 64)
		if parseErr != nil || id <= 0 {
			continue
		}
		spells = append(spells, gameplaySummonerSpell{ID: id, Name: description.Name, Description: description.Description, IconPath: "ddragon:" + description.Path})
	}
	if len(spells) == 0 {
		return nil, errors.New("Data Dragon 召唤师技能目录为空")
	}
	return spells, nil
}

func (a *app) fallbackGameplayPerks(ctx context.Context) ([]gameplayPerkStyle, []gameplayPerk, error) {
	loadCtx, cancel := context.WithTimeout(withDDragonForegroundRequired(ctx), 12*time.Second)
	defer cancel()
	// loadStaticDescriptions 会顺带解析并缓存当前补丁号。
	if _, err := a.champions.loadStaticDescriptions(loadCtx); err != nil {
		return nil, nil, err
	}
	patch := a.champions.currentPatch()
	if !validDDragonVersion(patch) {
		return nil, nil, errors.New("Data Dragon 版本不可用")
	}
	data, err := a.champions.fetch(loadCtx, dataDragonHost, "/cdn/"+patch+"/data/zh_CN/runesReforged.json", nil, championJSONMax, "application/json")
	if err != nil {
		return nil, nil, err
	}
	var rawStyles []ddragonRuneStyle
	if err := json.Unmarshal(data, &rawStyles); err != nil {
		return nil, nil, err
	}
	styles := make([]gameplayPerkStyle, 0, len(rawStyles))
	perks := make([]gameplayPerk, 0, 64)
	for _, raw := range rawStyles {
		style := gameplayPerkStyle{ID: int64(raw.ID), Name: raw.Name, IconPath: "ddragon:/cdn/img/" + strings.TrimPrefix(raw.Icon, "/")}
		for _, slot := range raw.Slots {
			perkSlot := gameplayPerkSlot{}
			for _, item := range slot.Runes {
				perk := gameplayPerk{ID: int64(item.ID), Name: item.Name, IconPath: "ddragon:/cdn/img/" + strings.TrimPrefix(item.Icon, "/"), StyleID: int64(raw.ID), ShortDescription: item.ShortDesc, LongDescription: item.LongDesc}
				perkSlot.Perks = append(perkSlot.Perks, perk)
				perks = append(perks, perk)
			}
			style.Slots = append(style.Slots, perkSlot)
		}
		styles = append(styles, style)
	}
	if len(styles) == 0 {
		return nil, nil, errors.New("Data Dragon 符文目录为空")
	}
	return styles, perks, nil
}

func loadQueueLabels(client *LCUClient) map[int64]string {
	return loadQueueLabelsContext(context.Background(), client)
}

func loadQueueLabelsContext(ctx context.Context, client *LCUClient) map[int64]string {
	result := map[int64]string{}
	for _, definition := range supportedQueueDefinitions {
		result[definition.ID] = definition.Name
	}
	if client == nil {
		return result
	}
	client.queueLabelsMu.Lock()
	if client.queueLabelsLoaded {
		for id, label := range client.queueLabels {
			result[id] = label
		}
		client.queueLabelsMu.Unlock()
		return result
	}
	if client.queueLabelsLoading {
		client.queueLabelsMu.Unlock()
		return result
	}
	client.queueLabelsLoading = true
	client.queueLabelsMu.Unlock()
	go func() {
		defer recoverPanic("queueLabels.background")
		defer func() { client.queueLabelsMu.Lock(); client.queueLabelsLoading = false; client.queueLabelsMu.Unlock() }()
		background, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		var queues []struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			ShortName string `json:"shortName"`
		}
		if client.GetJSONContext(background, "/lol-game-queues/v1/queues", &queues) != nil {
			return
		}
		loaded := map[int64]string{}
		for _, queue := range queues {
			name := strings.TrimSpace(queue.ShortName)
			if name == "" {
				name = strings.TrimSpace(queue.Name)
			}
			if queue.ID > 0 && name != "" {
				loaded[queue.ID] = name
			}
		}
		client.queueLabelsMu.Lock()
		client.queueLabels = loaded
		client.queueLabelsLoaded = true
		client.queueLabelsMu.Unlock()
	}()
	return result
}

func queueLabel(queueID int64, mode string, labels map[int64]string) string {
	if label := strings.TrimSpace(labels[queueID]); containsChineseQueueLabel(label) {
		return label
	}
	if definition, ok := supportedQueueDefinition(queueID); ok && containsChineseQueueLabel(definition.Name) {
		return definition.Name
	}
	if label := extraQueueLabelsZH[queueID]; label != "" {
		return label
	}
	if label := gameModeLabelsZH[strings.ToUpper(strings.TrimSpace(mode))]; label != "" {
		return label
	}
	if queueID == 0 && strings.TrimSpace(mode) == "" {
		return "自定义对局"
	}
	return "其他模式"
}

func containsChineseQueueLabel(label string) bool {
	for _, r := range label {
		if r >= '一' && r <= '鿿' {
			return true
		}
	}
	return false
}

// extraQueueLabelsZH 补齐未进入 SGP 筛选矩阵（supportedQueueDefinitions）的官方中文队列名，
// 避免训练模式（3140）、自定义与部分娱乐队列在缺少 LCU 队列目录时退化为「其他模式」。
var extraQueueLabelsZH = map[int64]string{
	1020: "克隆大作战",
	1400: "终极魔典",
	2000: "新手教程",
	2010: "新手教程",
	2020: "新手教程",
	3110: "召唤师峡谷征召自定义",
	3120: "召唤师峡谷全随机自定义",
	3130: "召唤师峡谷比赛征召自定义",
	3140: "训练模式",
	3200: "嚎哭深渊自选自定义",
	3210: "嚎哭深渊征召自定义",
	3230: "嚎哭深渊比赛征召自定义",
}

var gameModeLabelsZH = map[string]string{
	"CHERRY": "斗魂竞技场", "ARENA": "斗魂竞技场", "CLASSIC": "召唤师峡谷", "ARAM": "极地大乱斗",
	"KIWI": "海克斯大乱斗", "ARAM_MAYHEM": "海克斯大乱斗", "ARAM_MAYHEM_CLASSIC": "海克斯大乱斗（经典模式版）",
	"SWIFTPLAY": "快速模式", "PRACTICETOOL": "训练模式", "练习工具": "训练模式",
	"STRAWBERRY": "无尽狂潮", "ONEFORALL": "克隆大作战", "ULTBOOK": "终极魔典", "NEXUSBLITZ": "极限闪击",
	"KINGPORO": "魄罗大乱斗", "TUTORIAL": "新手教程", "TUTORIAL_MODULE_1": "新手教程",
	"TUTORIAL_MODULE_2": "新手教程", "TUTORIAL_MODULE_3": "新手教程",
	"TFT": "云顶之弈", "URF": "无限火力", "ARURF": "无限乱斗", "DOOMBOTSTEEMO": "末日人工智能",
	"CUSTOM": "自定义对局", "CUSTOM_GAME": "自定义对局",
}

func queueModeGroupFor(queueID int64, gameMode string, mapID int64) string {
	return queueModeGroupForLabel(queueID, gameMode, mapID, "")
}

func queueModeGroupForLabel(queueID int64, gameMode string, mapID int64, label string) string {
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	label = strings.TrimSpace(label)
	labelLower := strings.ToLower(label)
	switch {
	case mode == gameModeARAMMayhemClassic || strings.Contains(label, "经典模式版") || (strings.Contains(labelLower, "classic") && (strings.Contains(labelLower, "mayhem") || strings.Contains(labelLower, "hextech aram"))):
		return "hextech-classic"
	case strings.Contains(label, "海选赛") || (strings.Contains(labelLower, "qualifier") && (strings.Contains(labelLower, "mayhem") || strings.Contains(labelLower, "hextech aram"))):
		return "hextech-qualifier"
	case (mode == gameModeKIWI || mode == gameModeARAMMayhem) && (mapID == 0 || mapID == 12):
		return "hextech-aram"
	}
	if definition, ok := supportedQueueDefinition(queueID); ok {
		return definition.ModeGroup
	}
	resolved := resolveGameplayRecommendationMode(queueID, gameMode, mapID)
	switch resolved.InternalMode {
	case "hextech-aram", "arena", "aram", "urf", "nexus-blitz":
		return resolved.InternalMode
	default:
		return "other"
	}
}

func (a *app) recordMatchModeClassifications(matches []gameplayMatch) {
	if a == nil {
		return
	}
	for _, match := range matches {
		a.matchModeDiagnosticMu.Lock()
		if a.matchModeDiagnosticKeys == nil {
			a.matchModeDiagnosticKeys = make(map[int64]struct{})
		}
		if _, recorded := a.matchModeDiagnosticKeys[match.QueueID]; recorded {
			a.matchModeDiagnosticMu.Unlock()
			continue
		}
		if len(a.matchModeDiagnosticKeys) >= 128 {
			a.matchModeDiagnosticKeys = make(map[int64]struct{})
		}
		a.matchModeDiagnosticKeys[match.QueueID] = struct{}{}
		a.matchModeDiagnosticMu.Unlock()
		kind := match.ModeGroup
		if definition, ok := supportedQueueDefinition(match.QueueID); ok {
			kind = definition.Filter
		}
		a.recordDiagnostic(map[string]any{
			"event": "match_mode_classified", "queue_id": match.QueueID,
			"game_mode": match.GameMode, "map_id": match.MapID,
			"queue_label": match.QueueLabel, "mode_group": match.ModeGroup, "kind": kind,
		})
	}
}

type gameplayFilterSummary struct {
	Visible                  int
	SkippedEmptyParticipants int
	FilteredCustom           int
	EmptyParticipantPayloads int
	CustomReasons            map[string]int
}

func customGameplayMatchReasons(match gameplayMatch) []string {
	gameType := strings.ToUpper(strings.TrimSpace(match.GameType))
	gameMode := strings.ToUpper(strings.TrimSpace(match.GameMode))
	modeGroup := strings.ToLower(strings.TrimSpace(match.ModeGroup))
	reasons := make([]string, 0, 4)
	if match.QueueID == 0 {
		reasons = append(reasons, "queue_id_zero")
	}
	if gameType == "CUSTOM" || gameType == "CUSTOM_GAME" {
		reasons = append(reasons, "game_type")
	}
	if gameMode == "CUSTOM" || gameMode == "CUSTOM_GAME" {
		reasons = append(reasons, "game_mode")
	}
	if modeGroup == "custom" {
		reasons = append(reasons, "mode_group")
	}
	return reasons
}

func isCustomGameplayMatch(match gameplayMatch) bool {
	return len(customGameplayMatchReasons(match)) > 0
}

func addCustomReasonCounts(counts map[string]int, reasons []string) {
	for _, reason := range reasons {
		counts[reason]++
	}
}

func summarizeRiotGameplayFilters(infos []*riotMatchInfo) gameplayFilterSummary {
	summary := gameplayFilterSummary{CustomReasons: make(map[string]int)}
	for _, info := range infos {
		if info == nil || len(info.Participants) == 0 {
			summary.SkippedEmptyParticipants++
			continue
		}
		reasons := customGameplayMatchReasons(gameplayMatch{QueueID: info.QueueID, GameMode: info.GameMode, GameType: info.GameType, ModeGroup: queueModeGroupFor(info.QueueID, info.GameMode, info.MapID)})
		if len(reasons) > 0 {
			summary.FilteredCustom++
			addCustomReasonCounts(summary.CustomReasons, reasons)
			continue
		}
		summary.Visible++
	}
	return summary
}

func summarizeLCUGameplayFilters(games []lcuGame) gameplayFilterSummary {
	summary := gameplayFilterSummary{CustomReasons: make(map[string]int)}
	for _, game := range games {
		if len(game.Participants) == 0 {
			summary.EmptyParticipantPayloads++
		}
		reasons := customGameplayMatchReasons(gameplayMatch{QueueID: game.QueueID, GameMode: game.GameMode, GameType: game.GameType, ModeGroup: queueModeGroupFor(game.QueueID, game.GameMode, game.MapID)})
		if len(reasons) > 0 {
			summary.FilteredCustom++
			addCustomReasonCounts(summary.CustomReasons, reasons)
			continue
		}
		summary.Visible++
	}
	return summary
}

func validPlayerReference(value string) bool {
	return playerReferencePattern.MatchString(strings.TrimSpace(value))
}
func clampMatchCount(value int) int {
	if value <= 0 {
		return defaultMatchCount
	}
	if value > maximumMatchCount {
		return maximumMatchCount
	}
	if value < 5 {
		return 5
	}
	return value
}
func clampMatchStart(value int) int {
	if value < 0 {
		return 0
	}
	if value > maximumMatchStart {
		return maximumMatchStart
	}
	return value
}
func clampSummaryMatchCount(value int) int {
	if value <= 0 {
		return defaultMatchCount
	}
	if value > maximumSummaryMatchCount {
		return maximumSummaryMatchCount
	}
	if value < 5 {
		return 5
	}
	return value
}
func normalizeEpochMillis(value int64) int64 {
	if value > 0 && value < 100000000000 {
		return value * 1000
	}
	return value
}
func compactPositiveInt64(values ...int64) []int64 {
	result := make([]int64, 0, len(values))
	for _, value := range values {
		if value > 0 {
			result = append(result, value)
		}
	}
	return result
}

// itemSlots 保留装备栏原始槽位（含空位），负数归零；
// 第 7 个槽位固定是饰品（守卫/扫描等），前端按槽位渲染。
func itemSlots(values ...int64) []int64 {
	result := make([]int64, len(values))
	for index, value := range values {
		if value > 0 {
			result[index] = value
		}
	}
	return result
}
func championName(names map[int64]string, id int64) string {
	if value := strings.TrimSpace(names[id]); value != "" {
		return value
	}
	if id > 0 {
		return fmt.Sprintf("英雄 %d", id)
	}
	if id < 0 {
		return "随机待定"
	}
	return "未知英雄"
}

func positiveChampionPickIntent(value int64) int64 {
	if value > 0 {
		return value
	}
	return 0
}
func ratio(numerator, denominator int) float64 {
	if denominator <= 0 {
		denominator = 1
	}
	return float64(numerator) / float64(denominator)
}
func perMinute(value int, seconds int64) float64 {
	if seconds <= 0 {
		return 0
	}
	return float64(value) / (float64(seconds) / 60)
}
func round1(value float64) float64 { return math.Round(value*10) / 10 }
func round2(value float64) float64 { return math.Round(value*100) / 100 }

func normalizePosition(lane, role string) string {
	value := strings.ToUpper(strings.TrimSpace(lane + " " + role))
	switch {
	case strings.Contains(value, "JUNGLE"):
		return "jungle"
	case strings.Contains(value, "MIDDLE"), strings.Contains(value, "MID"):
		return "middle"
	case strings.Contains(value, "TOP"):
		return "top"
	case strings.Contains(value, "UTILITY"), strings.Contains(value, "SUPPORT"):
		return "utility"
	case strings.Contains(value, "BOTTOM"), strings.Contains(value, "BOT"), strings.Contains(value, "CARRY"):
		return "bottom"
	case strings.TrimSpace(value) == "":
		return ""
	default:
		return "other"
	}
}

func gameplayCapabilityError(name, path string, err error) EndpointCapability {
	if isCancellation(err) {
		return EndpointCapability{Name: name, Path: path, State: capabilityCanceled}
	}
	capability := EndpointCapability{Name: name, Path: path, State: capabilityFailed, Detail: "读取失败，界面已保留可核验数据"}
	if (name == "match-history" || name == "match-details") && historyServerError(err) {
		capability.Detail = historyServerUnavailableMessage
		capability.FailureStatus = historyFailureStatus(err)
	}
	var httpErr *LCUHTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
		capability.State = capabilityUnsupported
		capability.Detail = "当前客户端版本未提供此接口"
	}
	return capability
}

func safeGameplayError(err error) string {
	var httpErr *LCUHTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode == http.StatusNotFound {
			return "当前客户端版本不支持"
		}
		if httpErr.StatusCode == http.StatusConflict {
			return "客户端当前状态不允许此操作"
		}
	}
	return "请确认客户端仍在英雄选择或大厅阶段"
}

func (a *app) enrichCurrentRiotMatches(client *LCUClient, ref gameplayReference, playerRef string, matches []gameplayMatch, names, labels map[int64]string) {
	ids := []string{}
	for _, match := range matches {
		ids = append(ids, strconv.FormatInt(match.GameID, 10))
	}
	key := fmt.Sprintf("%p|%s|%s", client, playerRef, strings.Join(ids, ","))
	a.mu.Lock()
	if a.currentRiotDetailFlights == nil {
		a.currentRiotDetailFlights = map[string]bool{}
	}
	if a.currentRiotDetailFlights[key] || len(a.currentRiotDetailFlights) >= 16 {
		a.mu.Unlock()
		return
	}
	a.currentRiotDetailFlights[key] = true
	a.mu.Unlock()
	a.goSafe("overview.currentRiotDetails", func() {
		defer func() { a.mu.Lock(); delete(a.currentRiotDetailFlights, key); a.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if a.riot == nil {
			return
		}
		region, _ := clientRegionInfo(client)
		publicPUUID, err := a.resolveClientRiotPUUID(ctx, client, region, playerRef, ref)
		if err != nil {
			return
		}
		public := a.registerGameplayReferenceDetails(mergeGameplayReferences(ref, gameplayReference{PlayerRef: playerRef}))
		enriched := []gameplayMatch{}
		ctx = context.WithValue(ctx, riotRequestSourceKey{}, "lcu-self-history")
		for _, match := range matches {
			if !riotPublicMatchEligible(match) {
				continue
			}
			raw, err := a.riot.forPlatform(region).matchByID(ctx, strings.ToUpper(region)+"_"+strconv.FormatInt(match.GameID, 10))
			if err != nil {
				continue
			}
			next := riotConvertMatch(raw, publicPUUID, names, labels)
			for i := range next.Participants {
				if next.Participants[i].PlayerRef == publicPUUID {
					next.Participants[i].PlayerRef = playerRef
					next.Participants[i].reference.PlayerRef = playerRef
					next.Participants[i].reference.AlternatePlayerRef = publicPUUID
					next.Participants[i].reference.ClientIdentity = true
				}
			}
			a.recordMatchScores(dataSourceRiot, next, ctx)
			enriched = append(enriched, next)
		}
		a.mu.RLock()
		same := a.lcu == client && a.clientSessionConnectedLocked() && a.summoner.PUUID == playerRef
		a.mu.RUnlock()
		if !same || len(enriched) == 0 {
			return
		}
		out := gameplayOverview{Player: gameplayPlayer{IsCurrent: true}, Matches: enriched}
		a.publicizeOverviewReferences(&out)
		enriched = out.Matches
		event, _ := json.Marshal(map[string]any{"type": "overview-matches", "account": public, "matches": enriched})
		a.broadcastEvent(string(event))
	})
}

func livePreferredRank(solo, flex *gameplayRank) *gameplayRank {
	for _, rank := range []*gameplayRank{solo, flex} {
		if rank != nil {
			if _, ok := rankAbsoluteScore(rank.Tier, rank.Division, rank.LeaguePoints); ok {
				return rank
			}
		}
	}
	return nil
}

// --- R339 P2：训练模式与自定义房间局内 AI 电脑名单独立回填通道 ---

// practice_bot_snapshot_entry 记录选人阶段捕获的单个电脑玩家槽位，用于进入对局但 2999 尚未就绪时的载入期回填。
type practice_bot_snapshot_entry struct {
	team_id           int64
	is_ally           bool
	champion_id       int64
	assigned_position string
	spell_1_id        int64
	spell_2_id        int64
	summoner_name     string
}

type practice_bot_snapshot_state struct {
	game_id    int64
	bots       []practice_bot_snapshot_entry
	updated_at time.Time
}

const practice_bot_snapshot_store_max = 64

var (
	practice_bot_snapshot_mu    sync.Mutex
	practice_bot_snapshot_store = make(map[*app]practice_bot_snapshot_state)
)

// is_practice_tool_mode 判断当前对局是否属于训练模式（queueId=3140 或 gameMode=PRACTICETOOL）。
func is_practice_tool_mode(queue_id int64, game_mode string) bool {
	return queue_id == 3140 || strings.EqualFold(strings.TrimSpace(game_mode), "PRACTICETOOL")
}

// is_practice_or_custom_bot_scope 限定电脑回填通道仅在训练模式与自定义召唤师峡谷生效，
// 严格排除排位、匹配、人机（820~890）、末日人机、大乱斗、海斗、斗魂与云顶之弈。
func is_practice_or_custom_bot_scope(queue_id, map_id int64, game_mode string, is_custom_game bool) bool {
	mode := strings.ToUpper(strings.TrimSpace(game_mode))
	if isArenaQueue(queue_id, mode) || map_id == 30 {
		return false
	}
	if isARAMFamilyGameMode(mode) || map_id == 12 {
		return false
	}
	if map_id == 21 || mode == "TFT" || mode == "NEXUSBLITZ" {
		return false
	}
	if (queue_id >= 820 && queue_id <= 890) || queue_id == 950 || queue_id == 960 {
		return false
	}
	if is_practice_tool_mode(queue_id, mode) {
		return true
	}
	if queue_id > 0 {
		if def, ok := supportedQueueDefinition(queue_id); ok && def.ModeGroup != "custom" {
			return false
		}
	}
	return queue_id == 0 || queue_id == 3130 || is_custom_game
}

// live_client_snapshot_has_bot 判断 2999 playerlist 快照中是否包含至少一名电脑玩家。
func live_client_snapshot_has_bot(snapshot liveClientSnapshot) bool {
	for _, entry := range snapshot.RosterPlayers {
		if entry.IsBot {
			return true
		}
	}
	return false
}

// clear_practice_bot_snapshot 清空当前应用实例缓存的选人期电脑快照。
func (a *app) clear_practice_bot_snapshot() {
	if a == nil {
		return
	}
	practice_bot_snapshot_mu.Lock()
	delete(practice_bot_snapshot_store, a)
	practice_bot_snapshot_mu.Unlock()
}

// remember_practice_bot_snapshot 按 gameID 绑定并覆盖缓存选人期电脑列表，内存有界且换局自动清空。
func (a *app) remember_practice_bot_snapshot(game_id int64, bots []practice_bot_snapshot_entry) {
	if a == nil || game_id <= 0 {
		return
	}
	practice_bot_snapshot_mu.Lock()
	defer practice_bot_snapshot_mu.Unlock()
	if len(bots) == 0 {
		if prev, ok := practice_bot_snapshot_store[a]; ok && prev.game_id != game_id {
			delete(practice_bot_snapshot_store, a)
		}
		return
	}
	if _, exists := practice_bot_snapshot_store[a]; !exists && len(practice_bot_snapshot_store) >= practice_bot_snapshot_store_max {
		// 达到有界上限时淘汰最早更新的条目，防止长期运行或并发测试下内存无界增长。
		var oldest_app *app
		var oldest_at time.Time
		for candidate_app, candidate_state := range practice_bot_snapshot_store {
			if oldest_app == nil || candidate_state.updated_at.Before(oldest_at) {
				oldest_app = candidate_app
				oldest_at = candidate_state.updated_at
			}
		}
		if oldest_app != nil {
			delete(practice_bot_snapshot_store, oldest_app)
		}
	}
	copied := append([]practice_bot_snapshot_entry(nil), bots...)
	practice_bot_snapshot_store[a] = practice_bot_snapshot_state{
		game_id:    game_id,
		bots:       copied,
		updated_at: time.Now(),
	}
}

// read_practice_bot_snapshot 读取同 gameID 的选人期电脑快照；若已换局则清空旧快照并返回 nil。
func (a *app) read_practice_bot_snapshot(game_id int64) []practice_bot_snapshot_entry {
	if a == nil {
		return nil
	}
	practice_bot_snapshot_mu.Lock()
	defer practice_bot_snapshot_mu.Unlock()
	state, ok := practice_bot_snapshot_store[a]
	if !ok {
		return nil
	}
	if game_id <= 0 || state.game_id != game_id {
		delete(practice_bot_snapshot_store, a)
		return nil
	}
	return append([]practice_bot_snapshot_entry(nil), state.bots...)
}

// name_indicates_practice_bot 判断选人期或实时接口的玩家名是否显式包含电脑标识。
func name_indicates_practice_bot(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "电脑") {
		return true
	}
	lower := strings.ToLower(trimmed)
	return strings.HasSuffix(lower, " bot") || strings.Contains(lower, "(bot)") || strings.Contains(lower, "（bot）")
}

// is_champ_select_bot_player 判定训练模式或自定义房间选人会话中的槽位是否为 AI 电脑。
func is_champ_select_bot_player(player lcuChampSelectPlayer) bool {
	difficulty := strings.TrimSpace(player.BotDifficulty)
	if difficulty != "" && !strings.EqualFold(difficulty, "NONE") {
		return true
	}
	if name_indicates_practice_bot(player.SummonerName) || name_indicates_practice_bot(player.GameName) {
		return true
	}
	visible_ref := strings.TrimSpace(visibleChampSelectPlayerReference(player))
	empty_puuid := visible_ref == "" || strings.EqualFold(visible_ref, emptyLCUPlayerPUUID)
	empty_obfuscated := strings.TrimSpace(player.ObfuscatedPUUID) == "" || strings.EqualFold(strings.TrimSpace(player.ObfuscatedPUUID), emptyLCUPlayerPUUID)
	return player.SummonerID == 0 && player.ObfuscatedSummonerID == 0 && empty_puuid && empty_obfuscated
}

// extract_champ_select_practice_bots 从 ChampSelect 会话的 myTeam 与 theirTeam 提取带有效英雄 ID 的电脑槽位。
func extract_champ_select_practice_bots(session lcuChampSelectSession, current Summoner) []practice_bot_snapshot_entry {
	result := make([]practice_bot_snapshot_entry, 0, len(session.MyTeam)+len(session.TheirTeam))
	collect := func(members []lcuChampSelectPlayer, team_id int64, is_ally bool) {
		for _, member := range members {
			if session.LocalPlayerCellID != nil && member.CellID != nil && *session.LocalPlayerCellID == *member.CellID {
				continue
			}
			visible_ref := strings.TrimSpace(visibleChampSelectPlayerReference(member))
			if current.PUUID != "" && visible_ref != "" && strings.EqualFold(visible_ref, current.PUUID) {
				continue
			}
			champion_id := member.ChampionID
			if champion_id <= 0 && !is_ally {
				if resolved_id, locked, _ := resolveEnemyChampSelectPick(member, session.Actions); locked && resolved_id > 0 {
					champion_id = resolved_id
				}
			}
			if champion_id <= 0 || !is_champ_select_bot_player(member) {
				continue
			}
			bot_name := strings.TrimSpace(member.SummonerName)
			if bot_name == "" {
				bot_name = strings.TrimSpace(member.GameName)
			}
			result = append(result, practice_bot_snapshot_entry{
				team_id:           team_id,
				is_ally:           is_ally,
				champion_id:       champion_id,
				assigned_position: normalizeCanonicalLane(member.AssignedPosition),
				spell_1_id:        member.Spell1ID,
				spell_2_id:        member.Spell2ID,
				summoner_name:     bot_name,
			})
		}
	}
	collect(session.MyTeam, 100, true)
	collect(session.TheirTeam, 200, false)
	return result
}

// normalize_champion_lookup_token 将英文英雄键或英文名归一化为纯小写字母数字串，便于兼容标点与空格差异。
func normalize_champion_lookup_token(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(trimmed))
	for _, r := range strings.ToLower(trimmed) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// extract_live_client_champion_key 从 2999 rawChampionName 提取英雄键，
// 兼容 game_character_displayname_Varus、Character_Varus_Name、character_name_Varus 等格式。
func extract_live_client_champion_key(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"game_character_displayname_",
		"game_character_name_",
		"character_displayname_",
		"character_name_",
	} {
		if strings.HasPrefix(lower, prefix) {
			rest := strings.TrimSpace(trimmed[len(prefix):])
			return trim_champion_key_suffix(rest)
		}
	}
	if idx := strings.Index(lower, "_displayname_"); idx >= 0 {
		if rest := strings.TrimSpace(trimmed[idx+len("_displayname_"):]); rest != "" {
			return trim_champion_key_suffix(rest)
		}
	}
	if strings.HasPrefix(lower, "character_") {
		rest := strings.TrimSpace(trimmed[len("character_"):])
		return trim_champion_key_suffix(rest)
	}
	return trim_champion_key_suffix(trimmed)
}

func trim_champion_key_suffix(value string) string {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	for _, suffix := range []string{"_displayname", "_name"} {
		if strings.HasSuffix(lower, suffix) && len(trimmed) > len(suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}

var bundled_champion_key_lookup = sync.OnceValue(func() map[string]int64 {
	index := make(map[string]int64, len(bundledChampionDataDragonKeys)*2+8)
	for champion_id, dd_key := range bundledChampionDataDragonKeys {
		lower_key := strings.ToLower(strings.TrimSpace(dd_key))
		if lower_key != "" {
			index[lower_key] = champion_id
		}
		if token := normalize_champion_lookup_token(dd_key); token != "" {
			index[token] = champion_id
		}
	}
	// 补充常见英文展示名别名，避免 2999 返回英文名时漏匹配。
	for alias, champion_id := range map[string]int64{
		"wukong":         62,
		"nunuwillump":    20,
		"nunuandwillump": 20,
		"renataglasc":    888,
	} {
		if _, exists := index[alias]; !exists {
			index[alias] = champion_id
		}
	}
	return index
})

// resolve_live_client_bot_champion_id 依次按 rawChampionName 与 championName（中英文名/称号）离线解析准确英雄 ID。
func (a *app) resolve_live_client_bot_champion_id(raw_champion_name, champ_name string, names map[int64]string) int64 {
	key_index := bundled_champion_key_lookup()
	if extracted := extract_live_client_champion_key(raw_champion_name); extracted != "" {
		if id := key_index[strings.ToLower(extracted)]; id > 0 {
			return id
		}
		if id := key_index[normalize_champion_lookup_token(extracted)]; id > 0 {
			return id
		}
		if id := a.lookup_champion_id_in_catalog(extracted); id > 0 {
			return id
		}
	}
	trimmed_name := strings.TrimSpace(champ_name)
	if trimmed_name == "" {
		return 0
	}
	if id := key_index[strings.ToLower(trimmed_name)]; id > 0 {
		return id
	}
	if token := normalize_champion_lookup_token(trimmed_name); token != "" {
		if id := key_index[token]; id > 0 {
			return id
		}
	}
	if id := lookup_champion_id_in_name_map(names, trimmed_name); id > 0 {
		return id
	}
	if id := lookup_champion_id_in_name_map(bundledChampionNames(), trimmed_name); id > 0 {
		return id
	}
	return a.lookup_champion_id_in_catalog(trimmed_name)
}

func lookup_champion_id_in_name_map(names map[int64]string, want string) int64 {
	if len(names) == 0 || want == "" {
		return 0
	}
	var matched int64
	for id, candidate := range names {
		if id <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(candidate), want) {
			if matched != 0 && matched != id {
				return 0
			}
			matched = id
		}
	}
	return matched
}

// lookup_champion_id_in_catalog 仅读取进程内存已有英雄目录元数据，不发起任何网络请求。
func (a *app) lookup_champion_id_in_catalog(want string) int64 {
	if a == nil || a.champions == nil || strings.TrimSpace(want) == "" {
		return 0
	}
	want_trimmed := strings.TrimSpace(want)
	want_token := normalize_champion_lookup_token(want_trimmed)
	a.champions.mu.Lock()
	defer a.champions.mu.Unlock()
	for id, meta := range a.champions.championMeta {
		if id <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(meta.Key), want_trimmed) ||
			strings.EqualFold(strings.TrimSpace(meta.NameZH), want_trimmed) ||
			strings.EqualFold(strings.TrimSpace(meta.TitleZH), want_trimmed) ||
			strings.EqualFold(strings.TrimSpace(meta.NameEN), want_trimmed) {
			return int64(id)
		}
		if meta.TitleZH != "" && meta.NameZH != "" {
			if strings.EqualFold(strings.TrimSpace(meta.TitleZH+" "+meta.NameZH), want_trimmed) ||
				strings.EqualFold(strings.TrimSpace(meta.NameZH+" "+meta.TitleZH), want_trimmed) {
				return int64(id)
			}
		}
		if want_token != "" {
			if normalize_champion_lookup_token(meta.Key) == want_token ||
				normalize_champion_lookup_token(meta.NameEN) == want_token {
				return int64(id)
			}
		}
	}
	return 0
}

// parse_live_client_summoner_spell_ids 从 2999 playerlist 单条玩家的 summonerSpells 对象解析两个召唤师技能 ID。
func parse_live_client_summoner_spell_ids(entry map[string]any) (int64, int64) {
	raw_spells, ok := liveClientMapValue(entry, "summonerSpells")
	if !ok {
		return 0, 0
	}
	spells_map, ok := raw_spells.(map[string]any)
	if !ok || len(spells_map) == 0 {
		return 0, 0
	}
	var spell_1_id, spell_2_id int64
	if one, exists := liveClientMapValue(spells_map, "summonerSpellOne"); exists {
		if one_map, ok := one.(map[string]any); ok {
			spell_1_id = parse_live_client_summoner_spell_id(one_map)
		}
	}
	if two, exists := liveClientMapValue(spells_map, "summonerSpellTwo"); exists {
		if two_map, ok := two.(map[string]any); ok {
			spell_2_id = parse_live_client_summoner_spell_id(two_map)
		}
	}
	return spell_1_id, spell_2_id
}

func parse_live_client_summoner_spell_id(spell_map map[string]any) int64 {
	if id, ok := liveClientItemInt(spell_map, "id"); ok && id > 0 {
		return int64(id)
	}
	raw_display_name, _ := liveClientMapValueString(spell_map, "rawDisplayName")
	if id := match_summoner_spell_key(raw_display_name); id > 0 {
		return id
	}
	display_name, _ := liveClientMapValueString(spell_map, "displayName")
	if id := match_summoner_spell_display_name(display_name); id > 0 {
		return id
	}
	raw_description, _ := liveClientMapValueString(spell_map, "rawDescription")
	return match_summoner_spell_key(raw_description)
}

func match_summoner_spell_key(raw string) int64 {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return 0
	}
	switch {
	case strings.Contains(lower, "summonerflash") || strings.Contains(lower, "hextechflashtraption"):
		return 4
	case strings.Contains(lower, "summonersmite") || strings.Contains(lower, "smite"):
		return 11
	case strings.Contains(lower, "summonerteleport") || strings.Contains(lower, "unleashedteleport"):
		return 12
	case strings.Contains(lower, "summonerdot"):
		return 14
	case strings.Contains(lower, "summonerheal"):
		return 7
	case strings.Contains(lower, "summonerbarrier"):
		return 21
	case strings.Contains(lower, "summonerexhaust"):
		return 3
	case strings.Contains(lower, "summonerhaste"):
		return 6
	case strings.Contains(lower, "summonerboost"):
		return 1
	case strings.Contains(lower, "summonermana"):
		return 13
	case strings.Contains(lower, "summonersnowball"):
		return 32
	default:
		return 0
	}
}

func match_summoner_spell_display_name(name string) int64 {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return 0
	}
	if id := match_summoner_spell_key(trimmed); id > 0 {
		return id
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(trimmed, "闪现") || lower == "flash":
		return 4
	case strings.Contains(trimmed, "惩戒") || lower == "smite":
		return 11
	case strings.Contains(trimmed, "传送") || strings.Contains(lower, "teleport"):
		return 12
	case strings.Contains(trimmed, "引燃") || strings.Contains(trimmed, "点燃") || lower == "ignite":
		return 14
	case strings.Contains(trimmed, "治疗") || lower == "heal":
		return 7
	case strings.Contains(trimmed, "屏障") || lower == "barrier":
		return 21
	case strings.Contains(trimmed, "虚弱") || lower == "exhaust":
		return 3
	case strings.Contains(trimmed, "幽灵疾步") || strings.Contains(trimmed, "疾跑") || lower == "ghost":
		return 6
	case strings.Contains(trimmed, "净化") || lower == "cleanse":
		return 1
	case strings.Contains(trimmed, "清晰") || lower == "clarity":
		return 13
	case strings.Contains(trimmed, "标记") || strings.Contains(trimmed, "雪球") || lower == "mark":
		return 32
	default:
		return 0
	}
}

func opposite_live_team_id(team_id int64) int64 {
	switch team_id {
	case 100:
		return 200
	case 200:
		return 100
	default:
		return 0
	}
}

func live_client_roster_entry_identity_keys(entry liveClientRosterPlayer) []string {
	set := make(map[string]struct{})
	add := func(value string) {
		for _, key := range normalizeLiveClientPlayerName(value) {
			set[key] = struct{}{}
		}
	}
	add(entry.SummonerName)
	add(entry.GameName)
	if strings.TrimSpace(entry.GameName) != "" && strings.TrimSpace(entry.TagLine) != "" {
		add(strings.TrimSpace(entry.GameName) + "#" + strings.TrimSpace(entry.TagLine))
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

func resolve_practice_bot_champion_display_name(names map[int64]string, champion_id int64, fallback_name string) string {
	if champion_id > 0 {
		if value := strings.TrimSpace(names[champion_id]); value != "" {
			return value
		}
		if value := strings.TrimSpace(bundledChampionNames()[champion_id]); value != "" {
			return value
		}
	}
	if value := strings.TrimSpace(fallback_name); value != "" {
		return value
	}
	if champion_id > 0 {
		return championName(names, champion_id)
	}
	return ""
}

func format_practice_bot_display_name(summoner_name, game_name, champ_display_name string) string {
	if value := strings.TrimSpace(summoner_name); value != "" {
		return value
	}
	if value := strings.TrimSpace(game_name); value != "" {
		return value
	}
	if value := strings.TrimSpace(champ_display_name); value != "" {
		return "电脑 · " + value
	}
	return "电脑"
}

// append_practice_live_client_bots 在训练模式或自定义房间中，利用 2999 playerlist 精确回填缺失的 AI 电脑玩家。
// 队伍映射以本机真人所在 ORDER/CHAOS 与 self.TeamID 为锚点；无真人锚点时回退 ORDER→100、CHAOS→200。
func (a *app) append_practice_live_client_bots(response *gameplayLiveResponse, current Summoner, raw_players []liveRosterEntry, snapshot liveClientSnapshot, names map[int64]string) int {
	if response == nil || len(snapshot.RosterPlayers) == 0 {
		return 0
	}
	var self_team_id int64
	var self_champion_id int64
	self_identity_set := make(map[string]struct{})
	add_identity := func(target map[string]struct{}, values ...string) {
		for _, value := range values {
			for _, key := range normalizeLiveClientPlayerName(value) {
				target[key] = struct{}{}
			}
		}
	}
	if strings.TrimSpace(current.GameName) != "" && strings.TrimSpace(current.TagLine) != "" {
		add_identity(self_identity_set, strings.TrimSpace(current.GameName)+"#"+strings.TrimSpace(current.TagLine))
	}
	add_identity(self_identity_set, current.GameName, current.DisplayName)

	existing_identities := make(map[string]struct{})
	existing_team_champs := map[int64]map[int64]bool{100: {}, 200: {}}
	team_counts := map[int64]int{}
	for idx, player := range response.Players {
		team_counts[player.TeamID]++
		if player.ChampionID > 0 && (player.TeamID == 100 || player.TeamID == 200) {
			existing_team_champs[player.TeamID][player.ChampionID] = true
		}
		var raw_player lcuLivePlayer
		if idx < len(raw_players) {
			raw_player = raw_players[idx].player
		}
		summoner_names, riot_ids := livePlayerIdentityValues(raw_player, player)
		add_identity(existing_identities, summoner_names...)
		add_identity(existing_identities, riot_ids...)
		if player.IsCurrent && (player.TeamID == 100 || player.TeamID == 200) {
			self_team_id = player.TeamID
			self_champion_id = player.ChampionID
			add_identity(self_identity_set, summoner_names...)
			add_identity(self_identity_set, riot_ids...)
		}
	}

	// 定位本机真人在 2999 中的 ORDER/CHAOS 侧作为队伍映射锚点。
	self_live_team := ""
	if self_team_id != 0 {
		for _, entry := range snapshot.RosterPlayers {
			if entry.IsBot {
				continue
			}
			live_team := strings.ToUpper(strings.TrimSpace(entry.Team))
			if live_team != "ORDER" && live_team != "CHAOS" {
				continue
			}
			matched := false
			for _, key := range live_client_roster_entry_identity_keys(entry) {
				if _, ok := self_identity_set[key]; ok {
					matched = true
					break
				}
			}
			if matched {
				self_live_team = live_team
				break
			}
		}
		if self_live_team == "" && self_champion_id > 0 {
			// 若名称格式不一致，仅当 2999 中恰好只有一名真人且其英雄与本人一致时采用该侧作为锚点。
			candidate_team := ""
			human_count := 0
			for _, entry := range snapshot.RosterPlayers {
				if entry.IsBot {
					continue
				}
				live_team := strings.ToUpper(strings.TrimSpace(entry.Team))
				if live_team != "ORDER" && live_team != "CHAOS" {
					continue
				}
				human_count++
				if a.resolve_live_client_bot_champion_id(entry.RawChampionName, entry.ChampionName, names) == self_champion_id {
					candidate_team = live_team
				}
			}
			if human_count == 1 && candidate_team != "" {
				self_live_team = candidate_team
			}
		}
	}

	map_live_team := func(raw_team string) int64 {
		live_team := strings.ToUpper(strings.TrimSpace(raw_team))
		if live_team != "ORDER" && live_team != "CHAOS" {
			return 0
		}
		if self_team_id != 0 && (self_live_team == "ORDER" || self_live_team == "CHAOS") {
			if live_team == self_live_team {
				return self_team_id
			}
			return opposite_live_team_id(self_team_id)
		}
		if live_team == "ORDER" {
			return 100
		}
		return 200
	}

	appended := 0
	for _, entry := range snapshot.RosterPlayers {
		team_id := map_live_team(entry.Team)
		if team_id != 100 && team_id != 200 {
			continue
		}
		champ_id := a.resolve_live_client_bot_champion_id(entry.RawChampionName, entry.ChampionName, names)
		if !entry.IsBot {
			already_present := false
			for _, key := range live_client_roster_entry_identity_keys(entry) {
				if _, ok := existing_identities[key]; ok {
					already_present = true
					break
				}
			}
			if already_present || (champ_id > 0 && existing_team_champs[team_id][champ_id]) {
				continue
			}
		} else if champ_id > 0 && existing_team_champs[team_id][champ_id] {
			continue
		}
		if team_counts[team_id] >= 5 {
			continue
		}
		champ_display_name := resolve_practice_bot_champion_display_name(names, champ_id, entry.ChampionName)
		bot_name := format_practice_bot_display_name(entry.SummonerName, entry.GameName, champ_display_name)
		position := normalizeCanonicalLane(entry.Position)
		bot_player := gameplayLivePlayer{
			gameplayPlayer: gameplayPlayer{
				DisplayName: bot_name,
				Hidden:      false,
				IsCurrent:   false,
				Taggable:    false,
			},
			IdentityUnresolved: false,
			IsBot:              true,
			TeamID:             team_id,
			IsAlly:             self_team_id > 0 && team_id == self_team_id,
			ChampionID:         champ_id,
			ChampionLocked:     true,
			ChampionName:       champ_display_name,
			Position:           position,
			Spell1ID:           entry.Spell1ID,
			Spell2ID:           entry.Spell2ID,
			HistoryState:       "unavailable",
		}
		if position != "" {
			bot_player.positionSource = "liveclient"
		}
		response.Players = append(response.Players, bot_player)
		team_counts[team_id]++
		if champ_id > 0 {
			existing_team_champs[team_id][champ_id] = true
		}
		appended++
	}
	return appended
}

// append_practice_champ_select_snapshot_bots 在 2999 playerlist 尚未就绪的载入期，
// 使用同 gameID 的选人期电脑快照回填缺失的电脑玩家，消除载入期阵容空白。
func (a *app) append_practice_champ_select_snapshot_bots(response *gameplayLiveResponse, names map[int64]string) int {
	if response == nil || response.GameID <= 0 {
		return 0
	}
	bots := a.read_practice_bot_snapshot(response.GameID)
	if len(bots) == 0 {
		return 0
	}
	var self_team_id int64
	existing_team_champs := map[int64]map[int64]bool{100: {}, 200: {}}
	team_counts := map[int64]int{}
	for _, player := range response.Players {
		team_counts[player.TeamID]++
		if player.ChampionID > 0 && (player.TeamID == 100 || player.TeamID == 200) {
			existing_team_champs[player.TeamID][player.ChampionID] = true
		}
		if player.IsCurrent && (player.TeamID == 100 || player.TeamID == 200) {
			self_team_id = player.TeamID
		}
	}
	appended := 0
	for _, bot := range bots {
		team_id := bot.team_id
		if self_team_id == 100 || self_team_id == 200 {
			if bot.is_ally {
				team_id = self_team_id
			} else {
				team_id = opposite_live_team_id(self_team_id)
			}
		}
		if team_id != 100 && team_id != 200 {
			continue
		}
		if team_counts[team_id] >= 5 {
			continue
		}
		if bot.champion_id > 0 && existing_team_champs[team_id][bot.champion_id] {
			continue
		}
		champ_display_name := resolve_practice_bot_champion_display_name(names, bot.champion_id, "")
		bot_name := format_practice_bot_display_name(bot.summoner_name, "", champ_display_name)
		position := normalizeCanonicalLane(bot.assigned_position)
		bot_player := gameplayLivePlayer{
			gameplayPlayer: gameplayPlayer{
				DisplayName: bot_name,
				Hidden:      false,
				IsCurrent:   false,
				Taggable:    false,
			},
			IdentityUnresolved: false,
			IsBot:              true,
			TeamID:             team_id,
			IsAlly:             self_team_id > 0 && team_id == self_team_id,
			ChampionID:         bot.champion_id,
			ChampionLocked:     true,
			ChampionName:       champ_display_name,
			Position:           position,
			Spell1ID:           bot.spell_1_id,
			Spell2ID:           bot.spell_2_id,
			HistoryState:       "unavailable",
		}
		if position != "" {
			bot_player.positionSource = "snapshot"
		}
		response.Players = append(response.Players, bot_player)
		team_counts[team_id]++
		if bot.champion_id > 0 {
			existing_team_champs[team_id][bot.champion_id] = true
		}
		appended++
	}
	return appended
}

// infer_practice_ally_bot_lanes 复用 R337 的 solveEnemyLaneAssignments，对训练模式或自定义房间中
// 缺少显式分路的我方电脑玩家补充无冲突五分路推断（不修改真人队友的 InferredPosition）。
func infer_practice_ally_bot_lanes(phase string, players []gameplayLivePlayer, lookup_cached_shares func(championID int64) (map[string]float64, bool)) {
	if len(players) == 0 {
		return
	}
	var my_team int64
	for _, player := range players {
		if player.IsCurrent && (player.TeamID == 100 || player.TeamID == 200) {
			my_team = player.TeamID
			break
		}
	}
	if my_team == 0 {
		for _, player := range players {
			if player.IsAlly && (player.TeamID == 100 || player.TeamID == 200) {
				my_team = player.TeamID
				break
			}
		}
	}
	if my_team == 0 {
		return
	}
	has_unknown_ally_bot := false
	ally_slots := make([]laneInferenceSlot, 0, 5)
	for idx, player := range players {
		if player.TeamID != my_team {
			continue
		}
		explicit_lane := canonicalLaneIndex(normalizeCanonicalLane(player.Position))
		if player.IsBot && player.ChampionLocked && player.ChampionID > 0 && explicit_lane < 0 {
			has_unknown_ally_bot = true
		}
		ally_slots = append(ally_slots, laneInferenceSlot{
			index:        idx,
			championID:   player.ChampionID,
			locked:       player.ChampionLocked && player.ChampionID > 0,
			explicitLane: explicit_lane,
			hasSmite:     player.Spell1ID == smiteSpellID || player.Spell2ID == smiteSpellID,
		})
	}
	if !has_unknown_ally_bot {
		return
	}
	inferred := solveEnemyLaneAssignments(phase, ally_slots, lookup_cached_shares)
	for idx, lane := range inferred {
		if players[idx].IsBot && normalizeCanonicalLane(players[idx].Position) == "" {
			players[idx].InferredPosition = lane
		}
	}
}

// R341 P2-1：赛后轻量战绩头探针，在对局进入结算阶段后按短间隔探测最新战绩入库，
// 命中后立刻失效本机玩家短期 overview 缓存并广播 SSE 事件 `overview:match-ready`，
// 缩短赛后总览刷新延迟，同时保持前端原有兜底退避逻辑不变。

var default_post_game_overview_probe_delays = []time.Duration{
	1500 * time.Millisecond,
	3000 * time.Millisecond,
	5000 * time.Millisecond,
	8000 * time.Millisecond,
	12000 * time.Millisecond,
	18000 * time.Millisecond,
}

type post_game_overview_probe_state struct {
	mu               sync.Mutex
	client           *LCUClient
	active           bool
	ended            bool
	generation       uint64
	cancel           context.CancelFunc
	expected_game_id int64
	baseline_game_id int64
	delays           []time.Duration
}

type post_game_match_head_payload struct {
	Games struct {
		Games []struct {
			GameID int64 `json:"gameId"`
		} `json:"games"`
	} `json:"games"`
}

var (
	post_game_overview_probes_mu sync.Mutex
	post_game_overview_probes    = map[*app]*post_game_overview_probe_state{}
)

// get_or_create_post_game_probe 获取或初始化当前 app 对应的赛后探针状态（避免修改 app 结构体）。
func (a *app) get_or_create_post_game_probe() *post_game_overview_probe_state {
	post_game_overview_probes_mu.Lock()
	defer post_game_overview_probes_mu.Unlock()
	state := post_game_overview_probes[a]
	if state == nil {
		state = &post_game_overview_probe_state{}
		post_game_overview_probes[a] = state
	}
	return state
}

// setPostGameOverviewProbeDelaysForTest 仅用于单元测试注入更短的探测退避间隔。
func (a *app) setPostGameOverviewProbeDelaysForTest(delays []time.Duration) {
	if a == nil {
		return
	}
	state := a.get_or_create_post_game_probe()
	state.mu.Lock()
	state.delays = append([]time.Duration(nil), delays...)
	state.mu.Unlock()
}

// cachedSelfLatestMatchID 从短期 overview 缓存读取本机当前玩家最近一场对局 ID，作为无 expectedGameId 时的基线。
func (a *app) cachedSelfLatestMatchID(client *LCUClient) int64 {
	if a == nil || a.overviewQueries == nil {
		return 0
	}
	player_ref := a.currentPlayerRef()
	if player_ref == "" {
		return 0
	}
	var latest_at time.Time
	var latest_game_id int64
	a.overviewQueries.mu.Lock()
	for key, element := range a.overviewQueries.entries {
		_, body, _ := strings.Cut(key, ":")
		parts := strings.Split(body, "|")
		matches_player := (len(parts) > 1 && parts[1] == player_ref) || (strings.HasPrefix(key, "riot:") && parts[0] == player_ref)
		if !matches_player {
			continue
		}
		item := element.Value.(overviewQueryCacheItem)
		if len(item.entry.response.Matches) == 0 {
			continue
		}
		game_id := item.entry.response.Matches[0].GameID
		if game_id > 0 && (latest_at.IsZero() || item.entry.at.After(latest_at)) {
			latest_at = item.entry.at
			latest_game_id = game_id
		}
	}
	a.overviewQueries.mu.Unlock()
	_ = client
	return latest_game_id
}

// stopPostGameOverviewProbe 取消正在运行的赛后探针，并在连接断开时清理包级注册表项防止内存泄漏。
func (a *app) stopPostGameOverviewProbe(client *LCUClient) {
	if a == nil {
		return
	}
	post_game_overview_probes_mu.Lock()
	state := post_game_overview_probes[a]
	if state == nil {
		post_game_overview_probes_mu.Unlock()
		return
	}
	state.mu.Lock()
	if client != nil && state.client != nil && state.client != client {
		state.mu.Unlock()
		post_game_overview_probes_mu.Unlock()
		return
	}
	if state.cancel != nil {
		state.cancel()
		state.cancel = nil
	}
	state.active = false
	state.ended = false
	state.client = nil
	state.expected_game_id = 0
	state.baseline_game_id = 0
	state.generation++
	delete(post_game_overview_probes, a)
	state.mu.Unlock()
	post_game_overview_probes_mu.Unlock()
}

// observePostGameOverviewProbe 监听游戏阶段变化：进入新选人/对局时立即取消旧探针，
// 进入结算阶段时单飞启动赛后轻量战绩头探针。
func (a *app) observePostGameOverviewProbe(parent context.Context, client *LCUClient, phase string, baseline_hint ...int64) {
	if a == nil || client == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	if phase == "ChampSelect" || phase == "GameStart" || phase == "InProgress" || phase == "Reconnect" {
		post_game_overview_probes_mu.Lock()
		state := post_game_overview_probes[a]
		post_game_overview_probes_mu.Unlock()
		if state == nil {
			return
		}
		state.mu.Lock()
		if state.cancel != nil {
			state.cancel()
			state.cancel = nil
		}
		state.active = false
		state.ended = false
		state.expected_game_id = 0
		state.baseline_game_id = 0
		state.client = client
		state.generation++
		state.mu.Unlock()
		return
	}
	if !isEndOfGamePhase(phase) {
		return
	}

	var expected_game_id int64
	a.liveSnapshots.mu.Lock()
	if a.liveSnapshots.client == client && a.liveSnapshots.response.GameID > 0 {
		expected_game_id = a.liveSnapshots.response.GameID
	}
	a.liveSnapshots.mu.Unlock()
	if expected_game_id <= 0 {
		a.postGameReveal.mu.Lock()
		if a.postGameReveal.client == client && a.postGameReveal.snapshot.GameID > 0 {
			expected_game_id = a.postGameReveal.snapshot.GameID
		}
		a.postGameReveal.mu.Unlock()
	}

	var baseline_game_id int64
	if len(baseline_hint) > 0 && baseline_hint[0] > 0 {
		baseline_game_id = baseline_hint[0]
	} else {
		baseline_game_id = a.cachedSelfLatestMatchID(client)
	}

	state := a.get_or_create_post_game_probe()
	state.mu.Lock()
	if state.client != client {
		if state.cancel != nil {
			state.cancel()
			state.cancel = nil
		}
		state.active = false
		state.ended = false
		state.client = client
		state.generation++
	}
	if state.ended || state.active {
		state.mu.Unlock()
		return
	}
	probe_ctx, cancel := context.WithCancel(parent)
	state.ended = true
	state.active = true
	state.cancel = cancel
	state.expected_game_id = expected_game_id
	state.baseline_game_id = baseline_game_id
	state.generation++
	generation := state.generation
	delays := state.delays
	if len(delays) == 0 {
		delays = default_post_game_overview_probe_delays
	} else {
		delays = append([]time.Duration(nil), delays...)
	}
	state.mu.Unlock()

	a.goSafe("gameplay.post_game_overview_probe", func() {
		a.run_post_game_overview_probe(probe_ctx, cancel, state, client, generation, expected_game_id, baseline_game_id, delays)
	})
}

// run_post_game_overview_probe 按既定短退避序列拉取 1 条极轻战绩头，命中后清短期缓存并广播 SSE。
func (a *app) run_post_game_overview_probe(
	ctx context.Context,
	cancel context.CancelFunc,
	state *post_game_overview_probe_state,
	client *LCUClient,
	generation uint64,
	expected_game_id int64,
	baseline_game_id int64,
	delays []time.Duration,
) {
	defer func() {
		cancel()
		state.mu.Lock()
		if state.generation == generation && state.client == client {
			state.active = false
			state.cancel = nil
		}
		state.mu.Unlock()
	}()

	is_current := func() bool {
		if ctx.Err() != nil {
			return false
		}
		state.mu.Lock()
		same_gen := state.generation == generation && state.client == client
		state.mu.Unlock()
		if !same_gen {
			return false
		}
		a.mu.RLock()
		connected := a.lcu == client && a.shutdownClient != client
		a.mu.RUnlock()
		return connected
	}

	if !is_current() {
		return
	}

	// 若进入结算时内存 live 快照无 gameId，则先轻查一次当前对局会话获取期望 gameId；
	// 仍不可得且无基线时，再轻查一次当前首条战绩作为进入前的基线 ID。
	if expected_game_id <= 0 {
		session_ctx, session_cancel := context.WithTimeout(ctx, 3*time.Second)
		var session lcuGameflowSession
		if client.RequestJSON(session_ctx, http.MethodGet, "/lol-gameflow/v1/session", nil, &session) == nil && session.GameData.GameID > 0 {
			expected_game_id = session.GameData.GameID
		}
		session_cancel()
	}
	if !is_current() {
		return
	}
	if expected_game_id <= 0 && baseline_game_id <= 0 {
		head_ctx, head_cancel := context.WithTimeout(ctx, 4*time.Second)
		if ids := probe_lcu_latest_match_ids(head_ctx, client); len(ids) > 0 {
			baseline_game_id = ids[0]
		}
		head_cancel()
	}

	for _, delay := range delays {
		if !is_current() {
			return
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if !is_current() {
			return
		}
		matched_game_id, matched := a.probe_post_game_match_ready_once(ctx, client, expected_game_id, baseline_game_id)
		if !matched || !is_current() {
			continue
		}
		player_ref := a.currentPlayerRef()
		a.invalidateOverviewPlayer(player_ref)
		a.invalidateRankPlayer(player_ref)
		if a.sgp != nil && player_ref != "" {
			if server_id := clientTencentServerID(client); server_id != "" {
				a.sgp.invalidatePlayerHistory(server_id, player_ref)
			}
		}
		if matched_game_id > 0 {
			a.broadcastEvent("overview:match-ready:" + strconv.FormatInt(matched_game_id, 10))
		} else {
			a.broadcastEvent("overview:match-ready")
		}
		return
	}
}

// probe_post_game_match_ready_once 执行单轮极轻战绩头探测：优先查 LCU 1 条头，未命中且国服 SGP 可用时回退查 SGP 1 条摘要。
func (a *app) probe_post_game_match_ready_once(ctx context.Context, client *LCUClient, expected_game_id, baseline_game_id int64) (int64, bool) {
	attempt_ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if ids := probe_lcu_latest_match_ids(attempt_ctx, client); len(ids) > 0 {
		if matched_id, ok := match_post_game_head(ids, expected_game_id, baseline_game_id); ok {
			return matched_id, true
		}
	}

	if ctx.Err() != nil || a.sgp == nil {
		return 0, false
	}
	server_id := clientTencentServerID(client)
	player_ref := a.currentPlayerRef()
	if server_id == "" || player_ref == "" {
		return 0, false
	}
	infos, _, _, err := a.sgp.matchHistoryFilteredOn(attempt_ctx, client, server_id, player_ref, 0, 1, nil, false)
	if err != nil || len(infos) == 0 {
		return 0, false
	}
	sgp_ids := make([]int64, 0, len(infos))
	for _, info := range infos {
		if info != nil && info.GameID > 0 {
			sgp_ids = append(sgp_ids, info.GameID)
		}
	}
	return match_post_game_head(sgp_ids, expected_game_id, baseline_game_id)
}

// probe_lcu_latest_match_ids 仅拉取本机玩家最新 1 条 LCU 战绩头（begIndex=0&endIndex=0）并只反序列化 gameId。
func probe_lcu_latest_match_ids(ctx context.Context, client *LCUClient) []int64 {
	if client == nil {
		return nil
	}
	var payload post_game_match_head_payload
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-match-history/v1/products/lol/current-summoner/matches?begIndex=0&endIndex=0", nil, &payload); err != nil {
		return nil
	}
	ids := make([]int64, 0, len(payload.Games.Games))
	for _, game := range payload.Games.Games {
		if game.GameID > 0 {
			ids = append(ids, game.GameID)
		}
	}
	return ids
}

// match_post_game_head 判断最新战绩头是否已出现期望对局或相较进入结算前产生了新对局。
func match_post_game_head(ids []int64, expected_game_id, baseline_game_id int64) (int64, bool) {
	if len(ids) == 0 {
		return 0, false
	}
	if expected_game_id > 0 {
		for _, id := range ids {
			if id == expected_game_id {
				return id, true
			}
		}
		return 0, false
	}
	if ids[0] > 0 && ids[0] != baseline_game_id {
		return ids[0], true
	}
	return 0, false
}
