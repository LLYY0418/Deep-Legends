package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

type poolSummary struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Source     string    `json:"source"`
	Version    string    `json:"version"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Hash       string    `json:"hash"`
	EntryCount int       `json:"entryCount"`
	BuiltIn    bool      `json:"builtIn"`
	Selected   bool      `json:"selected"`
}

type diagnosticsResponse struct {
	SchemaVersion           int                     `json:"schemaVersion"`
	Connected               bool                    `json:"connected"`
	IdentityReady           bool                    `json:"identityReady"`
	SnapshotReady           bool                    `json:"snapshotReady"`
	ConnectionState         string                  `json:"connectionState"`
	EventStream             bool                    `json:"eventStream"`
	Syncing                 bool                    `json:"syncing"`
	LastAttempt             time.Time               `json:"lastAttempt,omitempty"`
	LastSuccess             time.Time               `json:"lastSuccess,omitempty"`
	LastDurationMS          int64                   `json:"lastDurationMs"`
	SnapshotRetryCount      int                     `json:"snapshotRetryCount,omitempty"`
	SnapshotRetryElapsedMS  int64                   `json:"snapshotRetryElapsedMs,omitempty"`
	SnapshotRetryExhausted  bool                    `json:"snapshotRetryExhausted,omitempty"`
	SnapshotFallback        bool                    `json:"snapshotFallback,omitempty"`
	SnapshotFallbackAt      time.Time               `json:"snapshotFallbackAt,omitempty"`
	LastError               string                  `json:"lastError,omitempty"`
	LCUSource               string                  `json:"lcuSource,omitempty"`
	Ownership               []OwnershipSourceStatus `json:"ownershipSources"`
	Catalog                 CatalogStats            `json:"catalog"`
	PoolID                  string                  `json:"poolId"`
	PoolHash                string                  `json:"poolHash"`
	PoolTotal               int                     `json:"poolTotal"`
	PoolMatched             int                     `json:"poolMatched"`
	PoolIssueCount          int                     `json:"poolIssueCount"`
	StorageReady            bool                    `json:"storageReady"`
	DiagnosticLogReady      bool                    `json:"diagnosticLogReady"`
	DiagnosticLogError      string                  `json:"diagnosticLogError,omitempty"`
	DiagnosticLogBytes      int64                   `json:"diagnosticLogBytes"`
	DiagnosticLogEvents     int                     `json:"diagnosticLogEvents"`
	DiagnosticWriteFailures uint64                  `json:"diagnosticWriteFailures"`
	DiagnosticWritePending  uint64                  `json:"diagnosticWritePending"`
	Capabilities            []EndpointCapability    `json:"capabilities"`
	Discovery               LCUDiscoveryStatus      `json:"discovery"`
}

type rendererPerfGroup struct {
	Section string  `json:"section"`
	Tab     string  `json:"tab"`
	Count   int     `json:"count"`
	TotalMS float64 `json:"totalMs"`
	MaxMS   float64 `json:"maxMs"`
}
type runeFitDiagnostic struct {
	Width          float64 `json:"width"`
	Height         float64 `json:"height"`
	Scale          float64 `json:"scale"`
	F              float64 `json:"f"`
	BottomGap      float64 `json:"bottom_gap"`
	TopGap         float64 `json:"top_gap"`
	PanelBottomGap float64 `json:"panel_bottom_gap"`
	HeaderGap      float64 `json:"header_gap"`
	LayoutMode     string  `json:"layout_mode"`
}

type equipmentFitDiagnostic struct {
	ShopHeight float64 `json:"shop_height"`
	BottomGap  float64 `json:"bottom_gap"`
	LayoutMode string  `json:"layout_mode"`
}

type clientDiagnosticRequest struct {
	ArenaTiming           *arenaRecommendationTiming `json:"arenaTiming,omitempty"`
	EquipmentFit          *equipmentFitDiagnostic    `json:"equipmentFit,omitempty"`
	RuneFit               *runeFitDiagnostic         `json:"runeFit,omitempty"`
	LayoutShiftTotal      float64                    `json:"layoutShiftTotal,omitempty"`
	LayoutShiftMax        float64                    `json:"layoutShiftMax,omitempty"`
	LayoutShiftCount      int                        `json:"layoutShiftCount,omitempty"`
	RankRecordCause       string                     `json:"cause,omitempty"`
	RankRecordComplete    bool                       `json:"ranked_complete,omitempty"`
	RankRecordSeq         int                        `json:"render_seq,omitempty"`
	RankRecordForeign     bool                       `json:"foreign,omitempty"`
	RankRecordResult      string                     `json:"result,omitempty"`
	RankRecordBranch      string                     `json:"branch,omitempty"`
	RankRecordUpstream    bool                       `json:"upstream_complete,omitempty"`
	RankRecordFilledBy    string                     `json:"filled_by,omitempty"`
	RankRecordProgress    bool                       `json:"progress_complete,omitempty"`
	RankRecordCacheReused bool                       `json:"cache_reused,omitempty"`
	RankRecordWinsDelta   int                        `json:"wins_delta,omitempty"`
	RankRecordPending     bool                       `json:"pending,omitempty"`
	RankRecordQueue       string                     `json:"queue,omitempty"`
	OverviewPage          string                     `json:"page,omitempty"`
	OverviewFrom          string                     `json:"from,omitempty"`
	ChampionRestore       json.RawMessage            `json:"championRestore,omitempty"`
	ResizeTrace           json.RawMessage            `json:"resizeTrace,omitempty"`
	R278                  json.RawMessage            `json:"r278,omitempty"`
	Lost                  int                        `json:"lost,omitempty"`
	LPImagesRecreated     int                        `json:"images_recreated,omitempty"`
	OverviewRequests      int                        `json:"overview_requests,omitempty"`
	CanceledRequests      int                        `json:"canceled_requests,omitempty"`
	BusyMS                int                        `json:"busy_ms,omitempty"`
	RefreshStage          string                     `json:"stage,omitempty"`
	LabelChanges          int                        `json:"label_changes,omitempty"`
	LatestGameID          int64                      `json:"latest_game_id,omitempty"`
	LatestEndedAt         int64                      `json:"latest_ended_at,omitempty"`
	AllListCount          int                        `json:"all_list_count,omitempty"`
	MissingCount          int                        `json:"missing_count,omitempty"`

	RankedMatches   int `json:"ranked_matches,omitempty"`
	WithDelta       int `json:"with_delta,omitempty"`
	Chips           int `json:"chips,omitempty"`
	RevisionSkipped int `json:"revision_skipped,omitempty"`

	BegIndex           int    `json:"beg_index,omitempty"`
	TimeRange          string `json:"time_range,omitempty"`
	TimeValue          string `json:"time_value,omitempty"`
	OldestCreatedAtDay string `json:"oldest_created_at_day,omitempty"`
	NewUnique          int    `json:"new_unique,omitempty"`
	Exhausted          bool   `json:"exhausted,omitempty"`
	ScrollBefore       int    `json:"scroll_before,omitempty"`
	ScrollAfter        int    `json:"scroll_after,omitempty"`
	Append             bool   `json:"append,omitempty"`
	KeyChangeMS        int    `json:"key_change_ms,omitempty"`

	DiagnosticBatch         string                      `json:"diagnosticBatch,omitempty"`
	ErrorRepeatCount        int                         `json:"repeatCount,omitempty"`
	ErrorMessage            string                      `json:"message,omitempty"`
	ErrorStack              []string                    `json:"stack,omitempty"`
	RenderReason            string                      `json:"renderReason,omitempty"`
	TabType                 string                      `json:"tabType,omitempty"`
	FilterRetained          bool                        `json:"filterRetained,omitempty"`
	ModalOpen               bool                        `json:"modalOpen,omitempty"`
	Scanned                 int                         `json:"scanned,omitempty"`
	Hits                    int                         `json:"hits,omitempty"`
	Pages                   int                         `json:"pages,omitempty"`
	AveragePageBytes        int                         `json:"averagePageBytes,omitempty"`
	StopReason              string                      `json:"stop_reason,omitempty"`
	ResourceCount           int                         `json:"resourceCount"`
	WindowElapsed           bool                        `json:"windowElapsed"`
	TimingAvailable         bool                        `json:"timingAvailable"`
	LicenseWindow           json.RawMessage             `json:"licenseWindow,omitempty"`
	SessionEpoch            uint64                      `json:"sessionEpoch"`
	FailureValue            int64                       `json:"failureValue"`
	LastErrorKind           string                      `json:"lastErrorKind"`
	PreviousSession         bool                        `json:"previousSession"`
	OverviewVisibleAtReady  *bool                       `json:"overviewVisibleAtReady"`
	IsSelf                  bool                        `json:"isSelf,omitempty"`
	CopyOK                  bool                        `json:"ok"`
	CopyMethod              string                      `json:"method"`
	ErrorName               string                      `json:"error_name"`
	OverviewCard            string                      `json:"card"`
	ActiveCount             int                         `json:"activeCount,omitempty"`
	ActiveJobs              int                         `json:"activeJobs,omitempty"`
	PendingObserved         int                         `json:"pendingObserved,omitempty"`
	VisiblePending          int                         `json:"visiblePending,omitempty"`
	ObserverRootOK          bool                        `json:"observerRootOk"`
	OldestActiveAgeMS       int                         `json:"oldestActiveAgeMs,omitempty"`
	BeforeCount             int                         `json:"beforeCount,omitempty"`
	AfterCount              int                         `json:"afterCount,omitempty"`
	BeforeRemoteCount       int                         `json:"beforeRemoteCount,omitempty"`
	AfterRemoteCount        int                         `json:"afterRemoteCount,omitempty"`
	Count                   int                         `json:"count,omitempty"`
	TargetKey               string                      `json:"targetKey,omitempty"`
	ExactHit                bool                        `json:"exactHit"`
	FallbackHit             bool                        `json:"fallbackHit"`
	CachedKeys              []string                    `json:"cachedKeys,omitempty"`
	HasPayloadField         bool                        `json:"hasPayloadField"`
	AugmentRows             int                         `json:"augmentRows"`
	HasBuild                bool                        `json:"hasBuild"`
	LastResetReason         string                      `json:"lastResetReason,omitempty"`
	MSSinceReset            int64                       `json:"msSinceReset"`
	PreviousGameID          int64                       `json:"previousGameId"`
	PreviousPhase           string                      `json:"previousPhase,omitempty"`
	ClearedRecommendations  int                         `json:"clearedRecommendations"`
	DurationP50MS           int                         `json:"durationP50Ms,omitempty"`
	DurationP95MS           int                         `json:"durationP95Ms,omitempty"`
	ResponseBytes           *int64                      `json:"responseBytes,omitempty"`
	LongtaskCount           int                         `json:"longtaskCount,omitempty"`
	LongtaskTotalMS         float64                     `json:"longtaskTotalMs,omitempty"`
	LongtaskMaxMS           float64                     `json:"longtaskMaxMs,omitempty"`
	TimerLagCount           int                         `json:"timerLagCount,omitempty"`
	TimerLagMaxMS           float64                     `json:"timerLagMaxMs,omitempty"`
	HeapUsedMB              *float64                    `json:"heapUsedMb,omitempty"`
	HeapLimitMB             *float64                    `json:"heapLimitMb,omitempty"`
	DOMNodes                int                         `json:"domNodes,omitempty"`
	ImgCount                int                         `json:"imgCount,omitempty"`
	Groups                  []rendererPerfGroup         `json:"groups,omitempty"`
	LaneMatchupMode         string                      `json:"mode,omitempty"`
	Shown                   bool                        `json:"shown"`
	HiddenReason            string                      `json:"hiddenReason,omitempty"`
	OwnLocked               bool                        `json:"ownLocked"`
	Placement               string                      `json:"placement,omitempty"`
	Counts                  map[string]int              `json:"counts,omitempty"`
	Sources                 map[string]int              `json:"sources,omitempty"`
	ShellNode               string                      `json:"shellNode,omitempty"`
	FullReasons             map[string]int              `json:"fullReasons,omitempty"`
	ProgressApplied         int                         `json:"applied,omitempty"`
	ProgressIgnoredSameGame int                         `json:"ignored_same_game,omitempty"`
	ProgressIgnoredStale    int                         `json:"ignored_stale,omitempty"`
	WindowMs                int                         `json:"windowMs,omitempty"`
	ImagesRecreated         int                         `json:"imagesRecreated,omitempty"`
	RowsReplaced            int                         `json:"rowsReplaced,omitempty"`
	Observations            []gameflowClientObservation `json:"observations,omitempty"`
	ItemID                  int64                       `json:"itemId,omitempty"`
	Endpoint                string                      `json:"endpoint,omitempty"`
	StartedAt               int64                       `json:"startedAt,omitempty"`
	CompletedAt             int64                       `json:"completedAt,omitempty"`
	Section                 string                      `json:"section,omitempty"`
	PhaseChanged            bool                        `json:"phaseChanged,omitempty"`
	LiveRefreshQueued       bool                        `json:"liveRefreshQueued,omitempty"`
	Claiming                bool                        `json:"claiming,omitempty"`
	Done                    int                         `json:"done,omitempty"`
	Total                   int                         `json:"total,omitempty"`
	ClientViewAction        string                      `json:"action"`
	ClientViewState         string                      `json:"state"`
	ClientViewGeneration    uint64                      `json:"generation"`
	RejectionReason         string                      `json:"rejectionReason"`
	ZoomMultiplier          float64                     `json:"multiplier"`
	WindowWidth             int                         `json:"windowWidth"`
	WindowHeight            int                         `json:"windowHeight"`
	ScreenWidth             int                         `json:"screenWidth"`
	ScreenHeight            int                         `json:"screenHeight"`
	DevicePixelRatio        float64                     `json:"devicePixelRatio"`
	Event                   string                      `json:"event"`
	Reason                  string                      `json:"reason"`
	Key                     string                      `json:"key,omitempty"`
	TraceID                 string                      `json:"traceId,omitempty"`
	RequestedPosition       string                      `json:"requestedPosition,omitempty"`
	ResolvedPosition        string                      `json:"resolvedPosition,omitempty"`
	PositionSource          string                      `json:"positionSource,omitempty"`
	GameMode                string                      `json:"gameMode,omitempty"`
	Tier                    string                      `json:"tier,omitempty"`
	MapID                   int64                       `json:"mapId,omitempty"`
	BlockCount              int                         `json:"blockCount,omitempty"`
	View                    string                      `json:"view,omitempty"`
	Force                   bool                        `json:"force,omitempty"`
	KeptVisible             bool                        `json:"keptVisible,omitempty"`
	ItemCount               int                         `json:"itemCount,omitempty"`
	ChampionID              int64                       `json:"championId,omitempty"`
	SelfPosition            string                      `json:"selfPosition,omitempty"`
	EnemyLockedCount        int                         `json:"enemyLockedCount,omitempty"`
	EnemyPositionKnownCount int                         `json:"enemyPositionKnownCount,omitempty"`
	AllyPositionKnownCount  int                         `json:"allyPositionKnownCount,omitempty"`
	EnemyChampionID         int64                       `json:"enemyChampionId,omitempty"`
	RowCount                int                         `json:"rowCount,omitempty"`
	Rank                    int                         `json:"rank,omitempty"`
	Grade                   string                      `json:"grade,omitempty"`
	ListGames               int                         `json:"listGames,omitempty"`
	HasListRow              bool                        `json:"hasListRow,omitempty"`
	QueueID                 int64                       `json:"queueId,omitempty"`
	Position                string                      `json:"position,omitempty"`
	Phase                   string                      `json:"phase,omitempty"`
	GameID                  int64                       `json:"gameId,omitempty"`
	DirtyAttempt            int                         `json:"attempt,omitempty"`
	DirtyFilter             string                      `json:"filter,omitempty"`
	FinishedGameID          string                      `json:"finished_game_id,omitempty"`
	FinishedQueueID         int64                       `json:"finished_queue_id,omitempty"`
	ExpectedPresent         bool                        `json:"expected_present,omitempty"`
	DirtyOutcome            string                      `json:"outcome,omitempty"`
	SinceEndMS              int64                       `json:"since_end_ms,omitempty"`
	PlayersReceived         int                         `json:"playersReceived,omitempty"`
	Rendered100             int                         `json:"rendered100,omitempty"`
	Rendered200             int                         `json:"rendered200,omitempty"`
	HiddenIdentityRendered  int                         `json:"hiddenIdentityRendered,omitempty"`
	PrivateHistoryRendered  int                         `json:"privateHistoryRendered,omitempty"`
	TotalRefs               int                         `json:"totalRefs,omitempty"`
	UniqueRefs              int                         `json:"uniqueRefs,omitempty"`
	CacheHits               int                         `json:"cacheHits,omitempty"`
	QueueWaitMS             int                         `json:"queueWaitMs,omitempty"`
	LoadMS                  int                         `json:"loadMs,omitempty"`
	ActiveSlowCount         int                         `json:"activeSlowCount,omitempty"`
	ImageSource             string                      `json:"imageSource,omitempty"`
	ActiveCardImages        int                         `json:"activeCardImages,omitempty"`
	Queued                  int                         `json:"queued,omitempty"`
	SourceIndex             int                         `json:"sourceIndex,omitempty"`
	Revision                int                         `json:"revision,omitempty"`
	DurationMS              int                         `json:"durationMs,omitempty"`
	MasterEnabled           bool                        `json:"masterEnabled,omitempty"`
	CustomPaused            bool                        `json:"customPaused,omitempty"`
	ChampSelectEnabled      bool                        `json:"champSelectEnabled,omitempty"`
	AutoMatchmakingEnabled  bool                        `json:"autoMatchmakingEnabled,omitempty"`
	PendingSaves            int                         `json:"pendingSaves,omitempty"`
	ForceRefresh            bool                        `json:"forceRefresh,omitempty"`
	Hidden                  bool                        `json:"hidden,omitempty"`
	TeamsReceived           int                         `json:"teamsReceived,omitempty"`
	CacheAgeMS              int                         `json:"cacheAgeMs,omitempty"`
	HTTPStatus              int                         `json:"httpStatus,omitempty"`
	Source                  string                      `json:"source,omitempty"`
	Gate                    string                      `json:"gate,omitempty"`
	ErrorKind               string                      `json:"errorKind,omitempty"`
	RenderErrorType         string                      `json:"errorType,omitempty"`
	RenderFunctionName      string                      `json:"functionName,omitempty"`
	HideReason              string                      `json:"hide_reason,omitempty"`
	SkipReason              string                      `json:"skip_reason,omitempty"`
	RequestID               int                         `json:"requestId,omitempty"`
	TransportFailed         int                         `json:"transportFailed,omitempty"`
	TransportDropped        int                         `json:"transportDropped,omitempty"`
	TransportSuppressed     int                         `json:"transportSuppressed,omitempty"`
	TransportPending        int                         `json:"transportPending,omitempty"`
	TransportHTTPStatus     int                         `json:"transportHTTPStatus,omitempty"`
	TransportErrorKind      string                      `json:"transportErrorKind,omitempty"`
	ScriptName              string                      `json:"scriptName,omitempty"`
	ErrorLine               int                         `json:"line,omitempty"`
	ErrorColumn             int                         `json:"column,omitempty"`
	CSPDirective            string                      `json:"cspDirective,omitempty"`
	BlockedOrigin           string                      `json:"blockedOrigin,omitempty"`
	DropReason              string                      `json:"drop_reason,omitempty"`
	BeaconPhase             string                      `json:"beacon_phase,omitempty"`
	LivePhase               string                      `json:"live_phase,omitempty"`
	DropGameID              int64                       `json:"game_id,omitempty"`
	ExpectedGameID          int64                       `json:"expected_game_id,omitempty"`
	Consecutive             int                         `json:"consecutive,omitempty"`
	Suppressed              int                         `json:"suppressed,omitempty"`
	ErrorDeferred           int                         `json:"errorDeferred,omitempty"`
	StateToSSEMs            int64                       `json:"state_to_sse_ms,omitempty"`
	SSEToPresentMs          int64                       `json:"sse_to_present_ms,omitempty"`
	PrewarmHit              bool                        `json:"prewarm_hit,omitempty"`
	OpacityMode             bool                        `json:"opacity_mode,omitempty"`
	HeroCacheHit            bool                        `json:"hero_cache_hit,omitempty"`
	RowOrdinal              int                         `json:"rowOrdinal,omitempty"`
	Attempts                int                         `json:"attempts,omitempty"`
	ElapsedMs               int                         `json:"elapsedMs,omitempty"`
	LastError               string                      `json:"lastError,omitempty"`
	Visible                 bool                        `json:"visible,omitempty"`
	// R346 P7：脱敏后的静态 /api/... 路径（仅限 local_request_client / champselect_request_client，服务端再次严格校验并丢弃不合规值）。
	Path string `json:"path,omitempty"`
}

// 绝活哥符文前端跳过/失败上报白名单，与前端 recordSpecialistRuneClientSkip 枚举保持一致。
var specialistRuneClientReasons = map[string]bool{
	"no-target": true, "no-top-players": true, "embedded": true,
	"cached": true, "cached-empty": true, "in-flight": true,
	"locked-priority":           true,
	"riot-key-missing-cooldown": true, "recent-failure-cooldown": true,
	"module-load-failed": true, "enrichment-failed": true, "waiting-quota": true,
}

var clientDiagnosticEvents = map[string]map[string]bool{
	"filter_action_client":           {"clear": true, "remove": true, "stop": true, "change": true},
	"mayhem_augment_detail_client":   {"read": true},
	"mayhem_overlay_present_timing":  {"presented": true},
	"champion_detail_restore":        {"open": true},
	"rune_fit_layout":                {"render": true, "resize": true, "observer": true, "section": true},
	"arena_recommendation_timing":    {"rendered": true},
	"equipment_fit_layout":           {"render": true, "resize": true, "observer": true, "section": true},
	"window_resize_trace":            {"will-resize": true, "resize": true, "summary": true},
	"rank_record_state":              {"known": true, "collecting": true, "paused": true, "unavailable": true},
	"rank_record_final_state":        {"known": true, "collecting": true, "paused": true, "unavailable": true},
	"rank_record_downgrade_blocked":  {"retained": true},
	"rank_record_fill_retry":         {"ok": true, "error": true},
	"ranked_record_resolved":         {"resolved": true},
	"build_spells_client":            {"render": true},
	"augment_description_client":     {"ok": true, "retry": true, "unavailable": true},
	"overview_art_client":            {"summary": true},
	"client_view_client":             {"received": true, "applied": true, "rejected": true, "frame": true, "new-generation": true, "generation-rollback": true, "duplicate-generation": true, "invalid-frame": true},
	"ui_zoom_state":                  {"applied": true},
	"lp_chip_render":                 {"render": true},
	"manual_refresh_client":          {"complete": true, "timeout": true, "released-no-client": true, "released-deadline": true},
	"match_filter_view":              {"render": true},
	"overview_subpage_open":          {"open": true},
	"overview_scroll_reset":          {"restored": true},
	"overview_reference_expired":     {"retry": true},
	"overview_rerender_client":       {"render": true, "filter_modal_error": true},
	"client_follow_client":           {"login": true, "platform-change": true, "identity-change": true},
	"career_cards_render":            {"render": true},
	"match_virtual_client":           {"summary": true},
	"pool_render_client":             {"render": true},
	"history_outage_retry":           {"recovered": true, "still_down": true},
	"history_outage_ui":              {"shown": true, "recovered": true},
	"overview_reference_fallback":    {"empty-revision": true, "missing": true, "mismatch": true},
	"match_autoload_client":          {"bound": true, "requested": true, "blocked": true, "started": true, "guard": true},
	"collection_new_marker":          {"skin": true},
	"overview_reload_reason":         {"section-return": true, "head-probe": true, "manual": true, "zoom": true, "outage-recovery": true, "friend-game-ended": true, "interval-60s": true, "visibility-resume": true},
	"announcement_state":             {"shown": true, "read": true, "dismissed": true, "fetch-failed": true},
	"history_search_client":          {"done": true, "user_stop": true, "no_more": true, "upstream_window": true, "time_boundary": true, "outage": true, "quota": true, "error": true},
	"collection_failure_state_shown": {"last_error": true, "retry_count": true, "elapsed": true},
	"browser_error_client":           {"error": true, "unhandledrejection": true, "csp": true},
	"self_tab_client":                {"ready": true, "removed": true, "overlay-shown": true},
	"license_window_state":           {"transition": true},
	"collection_card_image_state":    {"waiting": true},
	"card_image_slot_reconciled":     {"reconciled": true},
	"card_image_observer_fallback":   {"visible-pending": true},
	"live_scope_reset":               {"game_changed": true, "enter_champselect": true, "disconnect": true, "await_game": true, "hard_refresh": true, "resync": true, "left_end_of_game": true},
	"live_recommendation_render":     {"phase": true, "empty": true},
	"blocking_state_client":          {"show": true, "hide": true, "timeout": true, "skip": true},
	"status_render_failed":           {"failed": true},
	"automatic_read_client":          {"request": true},
	"overview_dirty_rescan":          {"resolved": true, "retry": true, "gave_up": true, "paused_hidden": true},
	"collection_render_client":       {"unchanged-suppressed": true, "updated": true},
	"build_player_selection":         {"select": true, "reset-collapse": true, "reset-filter": true},
	"summoner_copy":                  {"success": true, "failed": true},
	"overview_card_ready":            {"ready": true},
	"renderer_perf":                  {"aggregated": true},
	"live_layout_shift":              {"aggregated": true},
	"live_render_rebuild":            {"aggregated": true},
	"live_roster_duplicate_dropped":  {"deduplicated": true},
	"stale_team_two_dropped":         {"dropped": true},
	"live_progress_apply":            {"aggregated": true},
	"arena_header_source":            {"rendered": true},
	"gameflow_phase_client":          {"batch": true},
	"catalog_client":                 {"failed": true, "loaded": true},
	"item_id_not_in_catalog":         {"missing": true},
	"champselect_dialog_client":      {"open": true, "rerender-while-open": true, "close": true},
	"live_refresh_client":            {"load": true, "queue": true, "phase": true},
	"live_snapshot_dropped":          {"behind_phase": true, "queued_phase_mismatch": true, "awaiting_game": true, "stale_response": true},
	"local_request_client":           {"complete": true, "failed": true},
	"champselect_request_client":     {"complete": true, "failed": true},
	"mayhem_champ_select_client":     {"complete": true, "failed": true},
	"browser_cold_requests_client":   {"sample": true},
	"image_queue_slow":               {"loaded": true},
	"card_image_stalled":             {"watchdog": true},
	"claim_progress_client":          {"begin": true, "heartbeat": true, "end": true, "item-timeout": true},
	"diagnostic_delivery_client":     {"export": true},
	"champ_select_filter_client":     {"request": true, "all": true, "cached": true, "received": true, "stale": true, "failed": true},
	"current_game_client":            {"request": true, "received": true, "rendered": true, "failed": true, "canceled": true, "stale": true, "cached": true, "in-flight": true, "gated": true, "render-failed": true, "render-no-root": true, "render-scope-mismatch": true, "invalid-response": true},
	"watch_settings_client":          {"save-queued": true, "save-succeeded": true, "save-failed": true, "load-started": true, "load-applied": true, "load-stale": true, "load-failed": true, "load-skipped": true, "custom-event": true, "rendered": true},
	"match_timeline_client":          {"complete": true, "missing-participant": true, "unavailable": true, "request-failed": true},
	"specialist_runes_client_skip":   specialistRuneClientReasons,
	"live_recommendations_skip": {
		"no-target": true, "has-payload": true, "cached": true, "in-flight": true, "backoff": true,
	},
	"live_roster_rendered":         {"render": true},
	"live_recommendations_client":  {"received": true, "rendered": true, "failed": true},
	"item_set_apply_request":       {"submitted": true, "succeeded": true, "failed": true},
	"lane_matchup_card":            {"render": true},
	"lane_matchup_candidate_fetch": {"lanes-pending": true, "lanes-failed": true, "lane-not-locked": true, "lane-ambiguous": true, "context-unavailable": true, "own-champion-selected": true, "requested": true, "in-flight": true, "succeeded": true, "failed": true, "cached": true},
	"item_set_apply":               {"success": true, "failed": true},
	"match_tiers_overview_batch":   {"complete": true, "failed": true},
	"rune_row_fill": {
		"filled": true, "filled-late": true, "retrying": true,
		"exhausted": true, "not-retryable": true, "left-view": true, "manual-retry": true,
	},
	// R337 P3：英雄选择预选去抖诊断计数白名单。
	"champselect_hover_debounced": {"settled": true, "locked": true, "summary": true},
}

var runeRowFillLastErrors = map[string]bool{
	"": true, "rate-limit": true, "timeout": true, "canceled": true,
	"not-found": true, "forbidden": true, "upstream": true, "parse": true,
	"network": true, "row-missing": true, "unavailable": true, "no-key": true,
	"other": true, "client-timeout": true, "client-network": true,
}

const clientDiagnosticTextLimit = 128

func truncateClientDiagnosticText(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > clientDiagnosticTextLimit {
		runes = runes[:clientDiagnosticTextLimit]
	}
	return string(runes)
}

// sanitize_client_diagnostic_path 仅放行静态 /api/... 路径（最长 64 字符，匹配 ^/api/[a-z0-9/_-]+$），
// 拦截查询串、纯数字 ID、player_ 匿名引用与 UUID/长十六进制段；不合规时返回空串静默丢弃。
func sanitize_client_diagnostic_path(raw string) string {
	path := strings.TrimSpace(raw)
	if !strings.HasPrefix(path, "/api/") || len(path) <= len("/api/") || len(path) > 64 || strings.HasSuffix(path, "/") {
		return ""
	}
	if strings.IndexFunc(path, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '/' || r == '_' || r == '-')
	}) >= 0 {
		return ""
	}
	segments := strings.Split(path[len("/api/"):], "/")
	if len(segments) == 0 || len(segments) > 6 {
		return ""
	}
	for _, seg := range segments {
		if seg == "" || strings.HasPrefix(seg, "player_") {
			return ""
		}
		all_digits := true
		hex_or_dash := true
		hex_count := 0
		digit_count := 0
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if c >= '0' && c <= '9' {
				digit_count++
				hex_count++
			} else {
				all_digits = false
				if c >= 'a' && c <= 'f' {
					hex_count++
				} else if c != '-' && c != '_' {
					hex_or_dash = false
				}
			}
		}
		if all_digits {
			return ""
		}
		// 拦截 UUID、PUUID、十六进制哈希或包含长数字串的动态路径段。
		if (hex_or_dash && hex_count >= 12 && digit_count > 0) || digit_count >= 6 {
			return ""
		}
	}
	return path
}

func (a *app) recordClientDiagnosticRejected(reason, rawEvent string) {
	a.recordDiagnostic(map[string]any{
		"event": "client_diagnostic_rejected", "reason": reason,
		"raw_event": truncateClientDiagnosticText(rawEvent),
	})
}

func (a *app) handleClientDiagnostic(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	defer r.Body.Close()
	var request clientDiagnosticRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		a.recordClientDiagnosticRejected("decode-error", request.Event)
		http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		a.recordClientDiagnosticRejected("decode-error", request.Event)
		http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
		return
	}
	reasons, knownEvent := clientDiagnosticEvents[request.Event]
	if !knownEvent {
		a.recordClientDiagnosticRejected("unknown-event", request.Event)
		http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
		return
	}
	if !reasons[request.Reason] {
		a.recordClientDiagnosticRejected("unknown-reason", request.Event)
		http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
		return
	}
	// R346 P7：path 仅允许出现在 local_request_client / champselect_request_client，其他事件带 path 保持 400 拒绝（R209 护栏）。
	if request.Path != "" && request.Event != "local_request_client" && request.Event != "champselect_request_client" {
		a.recordClientDiagnosticRejected("unexpected-path", request.Event)
		http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
		return
	}
	if request.Event == "champion_detail_restore" {
		a.recordChampionDetailRestore(w, request)
		return
	}
	if request.Event == "arena_recommendation_timing" {
		timing := request.ArenaTiming
		if timing == nil || timing.RenderedAt < 0 || timing.RenderedAt > 86400000 || len(timing.Source) > 80 {
			http.Error(w, "invalid arena timing", 400)
			return
		}
		a.recordDiagnostic(map[string]any{"event": request.Event, "locked_at": timing.LockedAt, "prewarm_started_at": timing.PrewarmStartedAt, "prewarm_ready_at": timing.PrewarmReadyAt, "in_progress_at": 0, "rendered_at": timing.RenderedAt, "source": timing.Source, "cache_hit": timing.CacheHit, "hedged": timing.Hedged})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "equipment_fit_layout" {
		f := request.EquipmentFit
		if f == nil || f.ShopHeight < 398 || f.ShopHeight > 100000 || f.BottomGap < 0 || f.BottomGap > 100000 {
			http.Error(w, "invalid equipment layout", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{"event": request.Event, "reason": request.Reason, "shop_height": f.ShopHeight, "bottom_gap": f.BottomGap, "layout_mode": f.LayoutMode})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "rune_fit_layout" {
		f := request.RuneFit
		if f == nil || f.Width < 0 || f.Width > 100000 || f.Height < 0 || f.Height > 100000 || f.Scale < 1 || f.Scale > 1.3 || f.F < 1 || f.F > 1.6 || f.BottomGap < 0 || f.BottomGap > 100000 || f.TopGap < 0 || f.TopGap > 100000 {
			http.Error(w, "invalid rune layout", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{"event": request.Event, "reason": request.Reason, "width": f.Width, "height": f.Height, "scale": f.Scale, "f": f.F, "bottom_gap": f.BottomGap, "top_gap": f.TopGap, "panel_bottom_gap": f.PanelBottomGap, "header_gap": f.HeaderGap, "layout_mode": f.LayoutMode})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "window_resize_trace" {
		a.recordWindowResizeTrace(w, request)
		return
	}
	if request.Event == "mayhem_overlay_present_timing" {
		// R329 T59：记录海斗局内叠加窗从主后端 SSE 到 Electron 呈现的脱敏耗时，严禁携带任何账号或文本字段。
		stateToSSEMs := min(int64(60000), max(int64(0), request.StateToSSEMs))
		sseToPresentMs := min(int64(60000), max(int64(0), request.SSEToPresentMs))
		a.recordDiagnostic(map[string]any{
			"event":             request.Event,
			"reason":            request.Reason,
			"state_to_sse_ms":   stateToSSEMs,
			"sse_to_present_ms": sseToPresentMs,
			"prewarm_hit":       request.PrewarmHit,
			"opacity_mode":      request.OpacityMode,
			"hero_cache_hit":    request.HeroCacheHit,
		})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "rune_row_fill" {
		// R333 T23：记录绝活哥/职业哥单行出门装与加点补全状态，严格校验枚举与边界。
		if (request.Source != "specialist" && request.Source != "pro") ||
			request.RowOrdinal < 1 || request.RowOrdinal > 9 ||
			request.Attempts < 0 || request.Attempts > 20 ||
			request.ElapsedMs < 0 || request.ElapsedMs > 600000 ||
			!runeRowFillLastErrors[request.LastError] {
			a.recordClientDiagnosticRejected("invalid-rune-row-fill", request.Event)
			http.Error(w, "invalid rune_row_fill diagnostic", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{
			"event":       request.Event,
			"reason":      request.Reason,
			"source":      request.Source,
			"row_ordinal": request.RowOrdinal,
			"attempts":    request.Attempts,
			"elapsed_ms":  request.ElapsedMs,
			"last_error":  request.LastError,
			"visible":     request.Visible,
		})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "mayhem_augment_detail_client" || request.Event == "filter_action_client" {
		a.recordR309Diagnostic(w, request)
		return
	}
	if isR278Diagnostic(request.Event) {
		a.recordR278Diagnostic(w, request)
		return
	}
	if request.Event == "client_view_client" || request.Event == "ui_zoom_state" {
		a.recordR277ClientDiagnostic(w, request)
		return
	}
	if request.Event == "license_window_state" {
		if !a.recordLicenseWindowDiagnostic(request.LicenseWindow) {
			a.recordClientDiagnosticRejected("invalid-window-state", request.Event)
			http.Error(w, "invalid client diagnostic", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "gameflow_phase_client" {
		if !a.recordGameflowClientObservations(request) {
			a.recordClientDiagnosticRejected("invalid-observations", request.Event)
			http.Error(w, "invalid gameflow observations", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "match_timeline_client" && len(request.DiagnosticBatch) > 0 && len(request.DiagnosticBatch) <= 64 {
		if request.Reason == "complete" {
			a.flushTimelineDiagnosticBatch(request.DiagnosticBatch)
		} else {
			a.recordTimelineDiagnostic(context.WithValue(r.Context(), timelineDiagnosticBatchKey{}, request.DiagnosticBatch), map[string]any{"event": request.Event, "reason": request.Reason})
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	event := map[string]any{"event": request.Event, "reason": request.Reason}
	if slices.Contains([]string{"rank_record_state", "rank_record_final_state", "rank_record_downgrade_blocked", "rank_record_fill_retry", "ranked_record_resolved"}, request.Event) {
		a.recordRankRecordClientDiagnostic(w, request)
		return
	}
	if request.Event == "overview_subpage_open" {
		if !slices.Contains([]string{"champion-table", "masteries"}, request.OverviewPage) || !slices.Contains([]string{"dialog", "page"}, request.OverviewFrom) {
			http.Error(w, "invalid subpage diagnostic", 400)
			return
		}
		event["page"], event["from"], event["ok"] = request.OverviewPage, request.OverviewFrom, request.CopyOK
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "collection_failure_state_shown" {
		event["session_epoch"] = request.SessionEpoch
		event["value"] = min(int64(3600000), max(int64(0), request.FailureValue))
		event["last_error_kind"] = "none"
		if request.LastErrorKind == "read_failed" {
			event["last_error_kind"] = "read_failed"
		}
		event["previous_session"] = request.PreviousSession
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "overview_rerender_client" {
		event["render_reason"] = truncateClientDiagnosticText(request.RenderReason)
		event["tab_type"] = request.TabType
		event["filter_retained"], event["modal_open"] = request.FilterRetained, request.ModalOpen
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "overview_scroll_reset" || request.Event == "overview_reference_expired" {
		switch request.TabType {
		case "self", "cn", "riot", "pro":
			event["tab_type"] = request.TabType
		default:
			event["tab_type"] = "other"
		}
		if request.Event == "overview_scroll_reset" {
			event["render_reason"] = truncateClientDiagnosticText(request.RenderReason)
			event["scroll_before"], event["scroll_after"] = min(1000000, max(0, request.ScrollBefore)), min(1000000, max(0, request.ScrollAfter))
		} else {
			event["endpoint"], event["append"], event["key_change_ms"] = "overview", request.Append, min(86400000, max(-1, request.KeyChangeMS))
		}
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "manual_refresh_client" {
		if request.RefreshStage != "" {
			if !slices.Contains([]string{"hard-refresh-wait", "status-poll", "api"}, request.RefreshStage) {
				http.Error(w, "invalid refresh stage", 400)
				return
			}
			event["stage"] = request.RefreshStage
		}
		event["overview_requests"], event["canceled_requests"] = min(1000, max(0, request.OverviewRequests)), min(1000, max(0, request.CanceledRequests))
		event["busy_ms"], event["label_changes"] = min(3600000, max(0, request.BusyMS)), min(1000, max(0, request.LabelChanges))
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "match_filter_view" {
		if !slices.Contains([]string{"server", "client-fallback", "lcu", "snapshot", "view-cache"}, request.Source) || normalizeGameplayMatchFilter(request.DirtyFilter) != request.DirtyFilter {
			http.Error(w, "invalid filter view", 400)
			return
		}
		event["filter"], event["source"], event["count"] = request.DirtyFilter, request.Source, min(1000, max(0, request.Count))
		event["all_list_count"], event["missing_count"] = min(1000, max(0, request.AllListCount)), min(1000, max(0, request.MissingCount))
		event["latest_game_id"], event["latest_ended_at"] = max(int64(0), request.LatestGameID), max(int64(0), request.LatestEndedAt)
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "lp_chip_render" {
		source := request.Source
		if source == "" {
			source = "complete"
		}
		if !slices.Contains([]string{"complete", "overview-matches", "patch", "lp-recorded"}, source) {
			http.Error(w, "invalid LP source", 400)
			return
		}
		event["source"], event["lost"], event["images_recreated"] = source, min(1000, max(0, request.Lost)), min(100000, max(0, request.LPImagesRecreated))
		event["ranked_matches"], event["with_delta"], event["chips"], event["revision_skipped"] = min(1000, max(0, request.RankedMatches)), min(1000, max(0, request.WithDelta)), min(1000, max(0, request.Chips)), min(1000, max(0, request.RevisionSkipped))
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "history_search_client" {
		switch request.TimeValue {
		case "today", "d3", "d7", "d30", "m2", "m3", "m4", "m5", "season":
			event["time_value"] = request.TimeValue
		}
		if date, err := time.Parse("2006-01-02", request.OldestCreatedAtDay); err == nil {
			event["oldest_created_at_day"] = date.Format("2006-01-02")
		}

		event["scanned"], event["hits"], event["pages"], event["average_page_bytes"], event["stop_reason"] = min(1000, max(0, request.Scanned)), min(1000, max(0, request.Hits)), min(50, max(0, request.Pages)), min(16<<20, max(0, request.AveragePageBytes)), request.Reason
		event["duration_ms"] = min(3600000, max(0, request.DurationMS))
		event["beg_index"], event["new_unique"], event["exhausted"] = min(10000, max(0, request.BegIndex)), min(1000, max(0, request.NewUnique)), request.Exhausted
		if date, err := time.Parse("2006-01-02", request.TimeRange); err == nil && request.TimeRange != "1970-01-01" {
			event["time_range"] = date.Format("2006-01-02")
		}
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "browser_error_client" {
		errorType := "Error"
		switch request.RenderErrorType {
		case "Error", "TypeError", "ReferenceError", "RangeError", "SyntaxError", "URIError", "EvalError", "AggregateError":
			errorType = request.RenderErrorType
		}
		script := "other"
		if len(request.ScriptName) <= 64 && strings.HasSuffix(request.ScriptName, ".js") && strings.IndexFunc(request.ScriptName, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') }) < 0 {
			script = request.ScriptName
		}
		event["repeat_count"] = min(1000000, max(1, request.ErrorRepeatCount))
		event["message"], event["stack"] = safeBrowserMessage(request.ErrorMessage), safeBrowserFrames(request.ErrorStack)
		event["error_type"], event["script"], event["line"], event["column"] = errorType, script, min(1000000, max(0, request.ErrorLine)), min(1000000, max(0, request.ErrorColumn))
		switch request.CSPDirective {
		case "script-src-elem", "script-src-attr", "style-src-elem", "style-src-attr", "img-src", "connect-src", "default-src":
			event["csp_directive"] = request.CSPDirective
		}
		if request.Reason == "csp" {
			if origin := safeBrowserBlockedOrigin(request.BlockedOrigin); origin != "" {
				event["blocked_origin"] = origin
			}
		}
		counts := map[string]int{}
		for _, kind := range []string{"error", "unhandledrejection", "csp"} {
			counts[kind] = min(1000000, max(0, request.Counts[kind]))
		}
		event["counts"] = counts
		event["total"], event["deferred"] = min(1000000, max(0, request.Total)), min(1000000, max(0, request.ErrorDeferred))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "build_player_selection" {
		event["game_id_hash"] = diagnosticGameIDHash(request.GameID)
		event["is_self"] = request.IsSelf
		a.recordDiagnostic(event)
		w.WriteHeader(204)
		return
	}
	if request.Event == "overview_dirty_rescan" {
		id, valid := normalizeExpectedGameID(request.FinishedGameID)
		if !valid || request.DirtyAttempt < 0 || request.DirtyAttempt > 5 || request.DirtyOutcome != request.Reason || normalizeGameplayMatchFilter(request.DirtyFilter) != request.DirtyFilter {
			http.Error(w, "invalid dirty rescan diagnostic", http.StatusBadRequest)
			return
		}
		event["attempt"], event["filter"] = request.DirtyAttempt, request.DirtyFilter
		event["finished_game_id"], event["finished_queue_id"] = id, min(int64(100000), max(int64(0), request.FinishedQueueID))
		event["expected_present"], event["outcome"] = request.ExpectedPresent, request.DirtyOutcome
		event["since_end_ms"] = min(int64(86400000), max(int64(0), request.SinceEndMS))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_scope_reset" || request.Event == "live_recommendation_render" {
		event["phase"] = truncateClientDiagnosticText(request.Phase)
		event["game_id"] = max(int64(0), request.GameID)
		if request.Event == "live_scope_reset" {
			event["source"] = truncateClientDiagnosticText(request.Source)
			event["previous_game_id"] = max(int64(0), request.PreviousGameID)
			event["previous_phase"] = truncateClientDiagnosticText(request.PreviousPhase)
			event["cleared_recommendations"] = min(10000, max(0, request.ClearedRecommendations))
		} else {
			event["champion_id"] = min(int64(1000000), max(int64(0), request.ChampionID))
			event["target_key"] = truncateClientDiagnosticText(request.TargetKey)
			event["exact_hit"], event["fallback_hit"] = request.ExactHit, request.FallbackHit
			keys := make([]string, 0, 5)
			for _, key := range request.CachedKeys {
				if len(keys) == 5 {
					break
				}
				keys = append(keys, truncateClientDiagnosticText(key))
			}
			event["cached_keys"] = keys
			event["has_payload_field"], event["has_build"] = request.HasPayloadField, request.HasBuild
			event["augment_rows"] = min(10000, max(0, request.AugmentRows))
			event["last_reset_reason"] = truncateClientDiagnosticText(request.LastResetReason)
			event["ms_since_reset"] = min(int64(86400000), max(int64(0), request.MSSinceReset))
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "collection_render_client" {
		switch request.View {
		case "owned", "remaining", "all", "chromas":
			event["view"] = request.View
		default:
			http.Error(w, "invalid collection view", http.StatusBadRequest)
			return
		}
		event["item_count"] = min(100000, max(0, request.ItemCount))
		event["force"] = request.Force
		event["kept_visible"] = request.KeptVisible
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "status_render_failed" {
		errorType := "Error"
		switch request.RenderErrorType {
		case "Error", "TypeError", "ReferenceError", "RangeError", "SyntaxError", "URIError", "EvalError", "AggregateError":
			errorType = request.RenderErrorType
		}
		functionName := "other"
		switch request.RenderFunctionName {
		case "refreshStatus", "renderStatus", "renderLaunchpad", "acceptClientView", "renderClientConnection", "updateReadingOverlay", "renderNotice", "updateWorkspaceAvailability", "renderUpdateStatus", "loadClientInstallations", "loadSkins", "loadAccount", "loadPools":
			functionName = request.RenderFunctionName
		}
		event["error_type"], event["function_name"] = errorType, functionName
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "blocking_state_client" || request.Event == "automatic_read_client" {
		switch request.Source {
		case "startup", "skin", "chroma", "champions", "career", "facade", "champselect", "update", "confirmation", "artwork_fullscreen", "other", "poll", "event", "direct", "dirty_rescan", "workspace", "manual":
			event["source"] = request.Source
		default:
			http.Error(w, "invalid state source", http.StatusBadRequest)
			return
		}
		switch request.Endpoint {
		case "friends", "pro-players", "champions", "overview", "facade":
			event["endpoint"] = request.Endpoint
		}
		event["duration_ms"] = min(3600000, max(0, request.DurationMS))
		if request.Event == "blocking_state_client" && request.Reason == "skip" && request.SkipReason == "client-exiting" {
			event["skip_reason"] = "client-exiting"
		}
		if request.Event == "blocking_state_client" && request.Reason == "hide" {
			switch request.HideReason {
			case "identity-ready", "self-tab-ready", "connect-failed", "hard-timeout", "no-client-process", "timeout", "suppressed":
				event["hide_reason"] = request.HideReason
				if request.Source == "startup" && (request.HideReason == "self-tab-ready" || request.HideReason == "timeout" || request.HideReason == "hard-timeout" || request.HideReason == "connect-failed") {
					if request.HideReason == "self-tab-ready" {
						a.observeColdLaunchMilestone("overview_first_card_ms", time.Now())
					}
					a.observeColdLaunchMilestone("overlay_hidden_ms", time.Now())
				}
			}
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "summoner_copy" {
		if request.CopyMethod != "browser" && request.CopyMethod != "electron" && request.CopyMethod != "execCommand" {
			http.Error(w, "invalid copy method", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{"event": "summoner_copy", "ok": request.CopyOK, "method": request.CopyMethod, "error_name": sanitizeCopyErrorName(request.ErrorName)})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "browser_cold_requests_client" {
		if request.StartedAt <= 0 || request.Count < -1 || request.Count > 1000000 || request.ResourceCount < 0 || request.ResourceCount > 1000000 || request.TimingAvailable && request.Count > request.ResourceCount {
			http.Error(w, "invalid cold request metrics", http.StatusBadRequest)
			return
		}
		if request.TimingAvailable {
			a.recordBrowserColdRequests(request.StartedAt, request.Count, request.ResourceCount, request.WindowElapsed)
		}
		event["process_at"] = request.StartedAt
		event["count"] = request.Count
		event["resource_count"] = request.ResourceCount
		event["window_elapsed"] = request.WindowElapsed
		event["timing_available"] = request.TimingAvailable
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "self_tab_client" {
		at, valid := clientDOMEventTime(request.StartedAt, time.Now())
		if !valid {
			http.Error(w, "invalid DOM epoch", http.StatusBadRequest)
			return
		}
		event["dom_at"] = at.UnixMilli()
		if request.Reason == "ready" {
			a.observeColdLaunchMilestone("self_tab_header_ms", at)
		} else if request.Reason == "removed" {
			a.recordClientTabRemoved(at)
		} else {
			a.observeStartupOverlayShown()
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "overview_card_ready" {
		if request.OverviewCard != "matches" && request.OverviewCard != "ranks" && request.OverviewCard != "champions" && request.OverviewCard != "masteries" && request.OverviewCard != "positions" {
			http.Error(w, "invalid overview card", http.StatusBadRequest)
			return
		}
		if request.Source != "snapshot" && request.Source != "network" && request.Source != "opgg" {
			http.Error(w, "invalid overview source", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{"event": "overview_card_ready", "card": request.OverviewCard, "source": request.Source, "duration_ms": min(3600000, max(0, request.DurationMS))})
		if request.IsSelf && request.OverviewCard == "matches" {
			a.observeConnectionFirstCard()
			at, valid := clientDOMEventTime(request.StartedAt, time.Now())
			if !valid {
				http.Error(w, "invalid DOM epoch", http.StatusBadRequest)
				return
			}
			if request.OverviewVisibleAtReady != nil {
				a.observeFirstMatchesCard(request.Source, at, *request.OverviewVisibleAtReady)
			} else {
				a.observeFirstMatchesCard(request.Source, at)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_layout_shift" {
		if math.IsNaN(request.LayoutShiftTotal) || math.IsInf(request.LayoutShiftTotal, 0) || request.LayoutShiftTotal < 0 || request.LayoutShiftTotal > 1e6 || request.LayoutShiftMax < 0 || request.LayoutShiftMax > request.LayoutShiftTotal || request.LayoutShiftCount < 0 || request.LayoutShiftCount > 1e6 {
			http.Error(w, "invalid layout shift", 400)
			return
		}
		a.recordDiagnostic(map[string]any{"event": request.Event, "reason": request.Reason, "cumulative": request.LayoutShiftTotal, "maximum": request.LayoutShiftMax, "count": request.LayoutShiftCount})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "renderer_perf" {
		a.recordRendererPerformance(request)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "arena_header_source" {
		grade := normalizeChampionGrade("yourgg", 0, request.Grade)
		if request.ChampionID <= 0 || request.ChampionID > 1000000 || request.HasListRow && (request.Rank <= 0 || request.ListGames <= 0 || grade == "") {
			a.recordClientDiagnosticRejected("invalid-arena-header", request.Event)
			http.Error(w, "invalid arena header diagnostic", http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{
			"event": "arena_header_source", "championId": request.ChampionID,
			"rank": min(1000000, max(0, request.Rank)), "grade": grade,
			"listGames": min(100000000, max(0, request.ListGames)), "hasListRow": request.HasListRow,
		})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "catalog_client" || request.Event == "item_id_not_in_catalog" {
		switch request.Endpoint {
		case "items", "perks", "summoner-spells":
			event["endpoint"] = request.Endpoint
		}
		event["http_status"] = min(599, max(0, request.HTTPStatus))
		event["items"] = min(10000, max(0, request.ItemCount))
		event["id"] = min(int64(1000000), max(int64(0), request.ItemID))
		switch request.ErrorKind {
		case "none", "http", "timeout", "network", "decode", "canceled", "empty":
			event["error_kind"] = request.ErrorKind
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_roster_duplicate_dropped" || request.Event == "stale_team_two_dropped" {
		a.recordDiagnostic(map[string]any{"event": request.Event, "count": min(1000, max(0, request.Count)), "queue_id": request.QueueID, "game_id": request.GameID})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_render_rebuild" {
		safe := func(values map[string]int, allowed []string) map[string]int {
			out := map[string]int{}
			for _, key := range allowed {
				if value, ok := values[key]; ok {
					out[key] = min(1000000, max(0, value))
				}
			}
			return out
		}
		event["counts"] = safe(request.Counts, []string{"full", "status", "runes", "build", "insight", "banner", "tabs"})
		event["sources"] = safe(request.Sources, []string{"direct", "manual", "interval", "sse", "event", "poll", "resync", "recommendation", "rune", "catalog", "progress", "unknown", "load", "timer", "navigation", "selection", "settings", "tabs", "image"})
		event["full_reasons"] = safe(request.FullReasons, []string{"tab-row", "banner", "panel-count", "lane-slot", "other"})
		if len(request.ShellNode) <= 120 && request.ShellNode != "" && strings.IndexFunc(request.ShellNode, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-')
		}) < 0 {
			event["shell_node"] = request.ShellNode
		}
		event["total"] = min(1000000, max(0, request.Total))
		event["window_ms"] = min(1000000, max(0, request.WindowMs))
		event["images_recreated"] = min(1000000, max(0, request.ImagesRecreated))
		event["rows_replaced"] = min(1000000, max(0, request.RowsReplaced))
		switch request.Phase {
		case "ChampSelect", "GameStart", "InProgress", "Reconnect", "EndOfGame", "Lobby", "None":
			event["phase"] = request.Phase
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_progress_apply" {
		event["applied"] = min(1000000, max(0, request.ProgressApplied))
		event["ignored_same_game"] = min(1000000, max(0, request.ProgressIgnoredSameGame))
		event["ignored_stale"] = min(1000000, max(0, request.ProgressIgnoredStale))
		event["window_ms"] = min(1000000, max(0, request.WindowMs))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "lane_matchup_card" {
		if request.Placement == "tab-row" {
			event["placement"] = "tab-row"
		}
		switch request.LaneMatchupMode {
		case "a", "b", "a+b":
			event["mode"] = request.LaneMatchupMode
		}
		event["shown"] = request.Shown
		event["own_locked"] = request.OwnLocked
		event["enemy_champion_id"] = min(int64(1000000), max(int64(0), request.EnemyChampionID))
		switch request.HiddenReason {
		case "pair-no-data", "pair-pending", "pair-failed", "candidates-empty":
			if !request.Shown {
				event["hidden_reason"] = request.HiddenReason
			}
		}
		if allowedChampionTiers[request.Tier] {
			event["tier"] = request.Tier
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "lane_matchup_candidate_fetch" {
		event["self_position"] = ""
		event["enemy_locked_count"] = min(5, max(0, request.EnemyLockedCount))
		event["enemy_position_known_count"] = min(5, max(0, request.EnemyPositionKnownCount))
		event["ally_position_known_count"] = min(5, max(0, request.AllyPositionKnownCount))
		switch request.SelfPosition {
		case "top", "jungle", "mid", "adc", "support":
			event["self_position"] = request.SelfPosition
		}
		event["enemy_champion_id"] = min(int64(1000000), max(int64(0), request.EnemyChampionID))
		event["queue_id"] = min(int64(100000), max(int64(0), request.QueueID))
		event["game_id"] = max(int64(0), request.GameID)
		event["rows"] = min(5, max(0, request.RowCount))
		event["http_status"] = min(599, max(0, request.HTTPStatus))
		switch strings.ToLower(strings.TrimSpace(request.Position)) {
		case "top", "jungle", "mid", "adc", "support":
			event["position"] = strings.ToLower(strings.TrimSpace(request.Position))
		}
		switch strings.ToLower(strings.TrimSpace(request.Tier)) {
		case "all", "iron", "bronze", "silver", "gold", "gold_plus", "platinum", "platinum_plus", "emerald", "emerald_plus", "diamond", "diamond_plus", "master", "master_plus", "grandmaster", "challenger":
			event["tier"] = strings.ToLower(strings.TrimSpace(request.Tier))
		}
		switch request.ErrorKind {
		case "http", "timeout", "network", "decode", "canceled", "empty", "none":
			event["error_kind"] = request.ErrorKind
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if request.Event == "champselect_dialog_client" {
		event["revision"] = min(1000000, max(0, request.Revision))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "champselect_hover_debounced" {
		// R337 P3：记录英雄选择预选去抖计数，仅落盘安全数值字段，严禁记录任何玩家身份文本。
		event["count"] = min(1000000, max(0, request.Count))
		event["game_id"] = max(int64(0), request.GameID)
		event["champion_id"] = min(int64(1000000), max(int64(0), request.ChampionID))
		if request.Suppressed > 0 {
			event["suppressed"] = min(1000000, request.Suppressed)
		}
		if request.DurationMS > 0 {
			event["duration_ms"] = min(3600000, request.DurationMS)
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "local_request_client" || request.Event == "champselect_request_client" {
		if request.Event == "champselect_request_client" {
			event["request_id"] = max(0, request.RequestID)
		}
		switch request.Endpoint {
		case "status", "gameplay", "champions", "collection", "image", "friends", "pro-players", "section-loader", "other", "overview", "live", "facade", "watch", "rig", "claim", "champselect":
			event["endpoint"] = request.Endpoint
		}
		// R346 P7：仅记录通过静态脱敏校验的 /api/... 路径；不合规直接忽略，绝不返回 400。
		if safe_path := sanitize_client_diagnostic_path(request.Path); safe_path != "" {
			event["path"] = safe_path
		}
		event["started_at"] = min(int64(1e13), max(0, request.StartedAt))
		event["completed_at"] = min(int64(1e13), max(0, request.CompletedAt))
		if request.ResponseBytes != nil {
			event["response_bytes"] = min(int64(2<<30), max(int64(0), *request.ResponseBytes))
		}
		event["duration_ms"] = min(1000000, max(0, request.DurationMS))
		event["http_status"] = min(599, max(0, request.HTTPStatus))
		switch request.ErrorKind {
		case "none", "http", "timeout", "network", "decode", "read", "canceled":
			event["error_kind"] = request.ErrorKind
		}
		if request.Event == "local_request_client" && request.Reason == "complete" && request.Count > 0 && request.HTTPStatus >= 200 && request.HTTPStatus < 300 && request.ErrorKind == "none" {
			event["count"] = min(1000000, request.Count)
			event["duration_ms"] = map[string]any{"p50_ms": min(1000000, max(0, request.DurationP50MS)), "p95_ms": min(1000000, max(0, request.DurationP95MS)), "max_ms": event["duration_ms"]}
			a.appendDiagnosticEvent(event)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// R127 P0-2：图片队列的排队/加载计时与来源类别。只记来源枚举，
		// 不记具体资源路径，保持既有隐私口径。
		if request.Endpoint == "image" {
			event["queue_wait_ms"] = min(1000000, max(0, request.QueueWaitMS))
			event["load_ms"] = min(1000000, max(0, request.LoadMS))
			event["active_slow_count"] = min(1000, max(0, request.ActiveSlowCount))
			switch request.ImageSource {
			case "lcu", "communitydragon", "ddragon", "gtimg", "builtin":
				event["image_source"] = request.ImageSource
			}
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "collection_card_image_state" || request.Event == "card_image_slot_reconciled" || request.Event == "card_image_observer_fallback" {
		switch request.Event {
		case "collection_card_image_state":
			event["active_count"] = min(1000, max(0, request.ActiveCount))
			event["active_jobs"] = min(1000, max(0, request.ActiveJobs))
			event["queued"] = min(100000, max(0, request.Queued))
			event["pending_observed"] = min(100000, max(0, request.PendingObserved))
			event["visible_pending"] = min(100000, max(0, request.VisiblePending))
			event["observer_root_ok"] = request.ObserverRootOK
			event["oldest_active_age_ms"] = min(1000000, max(0, request.OldestActiveAgeMS))
		case "card_image_slot_reconciled":
			event["before_count"], event["after_count"] = min(1000, max(0, request.BeforeCount)), min(1000, max(0, request.AfterCount))
			event["before_remote_count"], event["after_remote_count"] = min(1000, max(0, request.BeforeRemoteCount)), min(1000, max(0, request.AfterRemoteCount))
		case "card_image_observer_fallback":
			event["count"] = min(100000, max(0, request.Count))
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "image_queue_slow" {
		event["queue_wait_ms"] = min(1000000, max(0, request.QueueWaitMS))
		event["load_ms"] = min(1000000, max(0, request.LoadMS))
		event["active_slow_count"] = min(1000, max(0, request.ActiveSlowCount))
		switch request.ImageSource {
		case "lcu", "communitydragon", "ddragon", "gtimg", "builtin":
			event["image_source"] = request.ImageSource
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// R130 P1-6：收藏页卡片图的看门狗超时。第一层名额泄漏时整屏会永久停在
	// 「加载中」，这条日志是判断有没有再卡住的唯一依据。只记队列计数、候选序号
	// 与来源类别，不记任何资源路径，保持既有隐私口径。前端已按每 10 秒最多一条限速。
	if request.Event == "card_image_stalled" {
		event["active_card_images"] = min(1000, max(0, request.ActiveCardImages))
		event["queued"] = min(100000, max(0, request.Queued))
		event["source_index"] = min(100, max(0, request.SourceIndex))
		switch request.ImageSource {
		case "lcu", "communitydragon", "ddragon", "gtimg", "builtin":
			event["image_source"] = request.ImageSource
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_refresh_client" {
		event["hidden"], event["phase_changed"], event["live_refresh_queued"] = request.Hidden, request.PhaseChanged, request.LiveRefreshQueued
		switch request.Section {
		case "overview", "live", "champions", "favorites", "suite", "collection", "tools":
			event["section"] = request.Section
		}
		switch request.Source {
		case "direct", "event", "sse", "poll", "resync", "interval", "manual":
			event["source"] = request.Source
		}
		event["transport_suppressed"] = min(1000000, max(0, request.TransportSuppressed))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// R324-P1：前端 loadLive 丢弃快照诊断，仅放行约定枚举、阶段名与计数，不保留任何敏感字段。
	if request.Event == "live_snapshot_dropped" {
		dropReason := request.DropReason
		if dropReason == "" {
			dropReason = request.Reason
		}
		if !clientDiagnosticEvents["live_snapshot_dropped"][dropReason] {
			a.recordClientDiagnosticRejected("invalid-drop-reason", request.Event)
			http.Error(w, "invalid drop reason", http.StatusBadRequest)
			return
		}
		gameID := request.DropGameID
		if gameID == 0 {
			gameID = request.GameID
		}
		source := ""
		switch request.Source {
		case "direct", "event", "sse", "poll", "resync", "interval", "manual":
			source = request.Source
		}
		a.recordDiagnostic(map[string]any{
			"event":            "live_snapshot_dropped",
			"drop_reason":      dropReason,
			"beacon_phase":     sanitizeDiagnosticGameflowPhase(request.BeaconPhase),
			"live_phase":       sanitizeDiagnosticGameflowPhase(request.LivePhase),
			"game_id":          min(int64(9007199254740991), max(int64(0), gameID)),
			"expected_game_id": min(int64(9007199254740991), max(int64(0), request.ExpectedGameID)),
			"force":            request.Force,
			"source":           source,
			"consecutive":      min(1000000, max(0, request.Consecutive)),
			"suppressed":       min(1000000, max(0, request.Suppressed)),
		})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// R326 T22：海斗选人洞察（C2）请求结果。只记录耗时、HTTP 状态、错误类别与返回英雄数，不记录任何阵容或账号信息。
	if request.Event == "mayhem_champ_select_client" {
		event["diagnostic_schema"] = 1
		event["duration_ms"] = min(120000, max(0, request.DurationMS))
		event["http_status"] = min(599, max(0, request.HTTPStatus))
		event["item_count"] = min(1000, max(0, request.ItemCount))
		switch request.ErrorKind {
		case "none", "http", "timeout", "network", "decode":
			event["error_kind"] = request.ErrorKind
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "claim_progress_client" {
		event["hidden"] = request.Hidden
		event["claiming"], event["done"], event["total"] = request.Claiming, min(100, max(0, request.Done)), min(100, max(0, request.Total))
		event["duration_ms"] = min(3600000, max(0, request.DurationMS))
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if request.Event == "current_game_client" || request.Event == "watch_settings_client" || request.Event == "champ_select_filter_client" || request.Event == "diagnostic_delivery_client" {
		// Dedicated allowlist: ignore every general-purpose text/identity field.
		event["diagnostic_schema"] = 4
		if validFlowClientTrace(request.TraceID) {
			event["trace_id"] = request.TraceID
		}
		event["duration_ms"] = min(120000, max(0, request.DurationMS))
		for key, value := range map[string]string{"error_kind": request.ErrorKind, "transport_error_kind": request.TransportErrorKind} {
			switch value {
			case "none", "http", "timeout", "network", "decode", "read", "canceled", "invalid-response", "other":
				event[key] = value
			}
		}
		for key, value := range map[string]int{"transport_failed": request.TransportFailed, "transport_dropped": request.TransportDropped, "transport_suppressed": request.TransportSuppressed} {
			event[key] = min(1000000, max(0, value))
		}
		if request.Event == "diagnostic_delivery_client" {
			event["transport_pending"] = min(97, max(0, request.TransportPending))
			event["request_id"] = min(1000000, max(0, request.RequestID))
		}
		if request.TransportHTTPStatus >= 100 && request.TransportHTTPStatus <= 599 {
			event["transport_http_status"] = request.TransportHTTPStatus
		}
		if request.Event == "champ_select_filter_client" {
			event["request_id"] = min(1000000, max(0, request.RequestID))
			event["item_count"] = min(1000, max(0, request.ItemCount))
			for key, value := range map[string]string{"requested_position": request.RequestedPosition, "resolved_position": request.ResolvedPosition} {
				switch value {
				case "all", "top", "jungle", "middle", "bottom", "utility", "mid", "adc", "support":
					event[key] = value
				}
			}
		}
		if request.Event == "watch_settings_client" {
			event["revision"] = min(1000000, max(0, request.Revision))
			event["master_enabled"], event["custom_paused"], event["champselect_enabled"] = request.MasterEnabled, request.CustomPaused, request.ChampSelectEnabled
			event["auto_matchmaking_enabled"] = request.AutoMatchmakingEnabled
			event["pending_saves"] = min(1000, max(0, request.PendingSaves))
		} else {
			event["manual_refresh"], event["hidden"] = request.ForceRefresh, request.Hidden
			event["teams_received"], event["cache_age_ms"] = min(100, max(0, request.TeamsReceived)), min(1000000, max(0, request.CacheAgeMS))
			if request.HTTPStatus >= 100 && request.HTTPStatus <= 599 {
				event["http_status"] = request.HTTPStatus
			}
			switch request.Source {
			case "OP.GG":
				event["source"] = request.Source
			}
			switch request.Gate {
			case "no-reference", "destroyed", "external-render", "private-kr", "reference-changed":
				event["gate"] = request.Gate
			}
		}
		event["players_received"] = min(100, max(0, request.PlayersReceived))
		event["rendered_100"], event["rendered_200"] = min(100, max(0, request.Rendered100)), min(100, max(0, request.Rendered200))
		if request.Phase == "active" || request.Phase == "none" || request.Phase == "unsupported" || request.Phase == "error" {
			event["state"] = request.Phase
		}
		a.recordDiagnostic(event)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Event == "live_recommendations_client" || request.Event == "item_set_apply_request" {
		event["diagnostic_schema"] = 2
		if traceID := normalizeItemSetTraceID(request.TraceID); traceID != "" {
			event["trace_id"] = traceID
		}
		for key, value := range map[string]string{
			"requested_position": request.RequestedPosition, "resolved_position": request.ResolvedPosition,
			"position_source": request.PositionSource, "game_mode": request.GameMode, "tier": request.Tier,
		} {
			if value = truncateClientDiagnosticText(value); value != "" {
				event[key] = strings.ToLower(value)
			}
		}
		if request.GameID > 0 {
			event["game_id"] = request.GameID
		}
		if request.MapID > 0 {
			event["map_id"] = request.MapID
		}
		event["block_count"] = max(0, request.BlockCount)
		event["item_count"] = max(0, request.ItemCount)
	}
	if key := truncateClientDiagnosticText(request.Key); key != "" {
		event["key"] = key
	}
	if request.ChampionID > 0 {
		event["champion_id"] = request.ChampionID
	}
	if request.QueueID >= 0 {
		event["queue_id"] = request.QueueID
	}
	if position := strings.ToLower(strings.TrimSpace(request.Position)); position != "" && len(position) <= 16 {
		event["position"] = position
	}
	if phase := strings.TrimSpace(request.Phase); phase != "" && len(phase) <= 32 {
		event["phase"] = phase
	}
	if request.Event == "live_roster_rendered" {
		if request.GameID > 0 {
			event["game_id"] = request.GameID
		}
		event["players_received"] = request.PlayersReceived
		event["rendered_100"] = request.Rendered100
		event["rendered_200"] = request.Rendered200
		event["hidden_identity_rendered"] = min(100, max(0, request.HiddenIdentityRendered))
		event["private_history_rendered"] = min(100, max(0, request.PrivateHistoryRendered))
	}
	if request.Event == "match_tiers_overview_batch" {
		event["total_refs"] = max(0, request.TotalRefs)
		event["unique_refs"] = max(0, request.UniqueRefs)
		event["cache_hits"] = max(0, request.CacheHits)
		// R127 P0-3：整批平均段位从第一批请求发出到最后一批返回的耗时。
		event["duration_ms"] = min(3600000, max(0, request.DurationMS))
	}
	a.recordDiagnostic(event)
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) handleDiagnostics(w http.ResponseWriter, _ *http.Request) {
	riotRelays.flushSummary(a.recordDiagnostic, true)
	a.flushRankedWinrateDiagnostics()
	a.flushRankedRecordDiagnostics()
	a.flushSuccessfulRequestDiagnostics()
	a.mu.RLock()
	identityReady := a.identityReady || (a.clientSessionConnectedLocked() && a.summoner.SummonerID != 0)
	response := diagnosticsResponse{
		SchemaVersion: 5, Connected: a.clientSessionConnectedLocked(), IdentityReady: identityReady, SnapshotReady: a.snapshotReady, ConnectionState: a.connectionState, EventStream: a.eventStream,
		Syncing: a.syncing, LastAttempt: a.lastAttempt,
		LastSuccess: a.lastSync, LastDurationMS: a.lastDuration.Milliseconds(), LastError: a.lastError,
		SnapshotRetryCount: a.snapshotRetryCount, SnapshotRetryExhausted: a.snapshotRetryExhausted,
		SnapshotFallback: a.snapshotFallback, SnapshotFallbackAt: a.snapshotFallbackAt,
		Ownership: append([]OwnershipSourceStatus(nil), a.ownership...), Catalog: a.catalog,
		PoolID: a.poolID, PoolHash: a.poolHash, PoolTotal: a.poolTotal, PoolMatched: a.poolMatched,
		PoolIssueCount: len(a.poolIssues), StorageReady: a.storage != nil,
		Capabilities: append([]EndpointCapability(nil), a.account.Capabilities...),
		Discovery:    a.discovery,
	}
	if !a.snapshotRetryStarted.IsZero() {
		response.SnapshotRetryElapsedMS = time.Since(a.snapshotRetryStarted).Milliseconds()
	}
	if a.lcu != nil {
		response.LCUSource = a.lcu.source
	}
	a.mu.RUnlock()
	a.diagnosticLogMu.RLock()
	response.DiagnosticLogError = a.diagnosticLogErr
	response.DiagnosticWriteFailures, response.DiagnosticWritePending = a.diagnosticWriteFailures, a.diagnosticWritePending
	a.diagnosticLogMu.RUnlock()
	if response.StorageReady {
		data, err := a.storage.readDiagnosticLog()
		if err != nil {
			response.DiagnosticLogError = "诊断日志读取失败"
		} else {
			response.DiagnosticLogBytes = int64(len(data))
			response.DiagnosticLogEvents = bytes.Count(data, []byte{'\n'})
			if len(bytes.TrimSpace(data)) > 0 && data[len(data)-1] != '\n' {
				response.DiagnosticLogEvents++
			}
		}
	}
	response.DiagnosticLogReady = response.StorageReady && response.DiagnosticLogError == ""
	respondJSON(w, response)
}

func (a *app) handleDiagnosticLog(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	// Only downloads opt out of the server total write deadline.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if a.champions != nil {
		a.champions.flushAssetFetch()
	}
	if a.storage == nil {
		http.Error(w, "本地诊断日志不可用", http.StatusServiceUnavailable)
		return
	}
	a.flushRankedWinrateDiagnostics()
	a.flushRankedRecordDiagnostics()
	a.flushSuccessfulRequestDiagnostics()
	if runner := a.activeWatch(); runner != nil {
		runner.recordFlowExportSnapshot()
	}
	a.mu.RLock()
	client := a.lcu
	a.mu.RUnlock()
	probes := a.collectDiagnosticExportProbes(r.Context(), client)
	snapshot, err := a.storage.snapshotDiagnosticExport()
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "diagnostic_export_failed", "stage": "read", "error_kind": diagnosticErrorKind(err)})
		http.Error(w, "诊断日志读取失败", http.StatusInternalServerError)
		return
	}
	defer snapshot.close()
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, diagnosticLogExportFilename(time.Now())))
	w.Header().Set("Content-Length", fmt.Sprint(snapshot.size))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	written, err := snapshot.writeTo(w)
	a.recordDiagnostic(map[string]any{"event": "diagnostic_export", "total_bytes": snapshot.size, "written_bytes": written, "duration_ms": time.Since(started).Milliseconds(), "probe_duration_ms": probes, "complete": err == nil && written == snapshot.size})
	if err != nil {
		a.recordDiagnostic(map[string]any{"event": "diagnostic_export_failed", "stage": "response-write", "error_kind": diagnosticErrorKind(err), "expected_bytes": snapshot.size, "written_bytes": written})
	}
}

// diagnosticLogExportFilename 把导出时间戳进文件名（如 lol-loot-diagnostics-0827-1343.jsonl）。
// 同名文件在用户重复上传给第三方（比如粘贴进聊天工具）时容易被按内容或按文件名去重，
// 导致明明是新导出的日志却被误判成旧文件；带上日期时间后每次导出都是不同文件名。
func diagnosticLogExportFilename(at time.Time) string {
	return fmt.Sprintf("lol-loot-diagnostics-%s.jsonl", at.Format("0102-1504"))
}

func (a *app) handlePools(w http.ResponseWriter, _ *http.Request) {
	a.mu.RLock()
	pools := make([]poolSummary, 0, len(a.pools))
	for _, pool := range a.pools {
		pools = append(pools, poolSummary{
			ID: pool.ID, Name: pool.Name, Source: pool.Source, Version: pool.Version, UpdatedAt: pool.UpdatedAt,
			Hash: pool.Hash, EntryCount: len(pool.Names), BuiltIn: pool.BuiltIn, Selected: pool.ID == a.poolID,
		})
	}
	a.mu.RUnlock()
	sort.Slice(pools, func(i, j int) bool {
		if pools[i].BuiltIn != pools[j].BuiltIn {
			return pools[i].BuiltIn
		}
		return pools[i].Name < pools[j].Name
	})
	respondJSON(w, map[string]any{"items": pools})
}

func decodeJSONRequest(r *http.Request, target any, limit int64) error {
	if contentType := r.Header.Get("Content-Type"); contentType != "" && !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return errors.New("Content-Type 必须为 application/json")
	}
	if r.ContentLength > limit {
		return errors.New("请求内容过大")
	}
	data, err := readLimited(r.Body, limit)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("无效 JSON：%w", err)
	}
	return nil
}

func (a *app) handlePoolImport(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地存储不可用，无法导入奖池", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		Name    string   `json:"name"`
		Source  string   `json:"source"`
		Version string   `json:"version"`
		Content string   `json:"content"`
		Names   []string `json:"names"`
	}
	if err := decodeJSONRequest(r, &request, 1024*1024); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	names := request.Names
	if len(names) == 0 {
		names = parsePoolNames(request.Content)
	}
	manifest, err := validatePoolManifest(PoolManifest{Name: request.Name, Source: request.Source, Version: request.Version, Names: names})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.storage.savePool(manifest); err != nil {
		http.Error(w, "保存奖池失败："+err.Error(), http.StatusInternalServerError)
		return
	}
	a.mu.Lock()
	a.pools[manifest.ID] = manifest
	a.mu.Unlock()
	a.recordDiagnostic(map[string]any{"event": "pool_imported", "pool_id": manifest.ID, "pool_hash": manifest.Hash, "entries": len(manifest.Names)})
	respondJSON(w, manifest)
}

func (a *app) handlePoolSelect(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID string `json:"id"`
	}
	if err := decodeJSONRequest(r, &request, 4096); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	pool, ok := a.pools[request.ID]
	if !ok {
		a.mu.Unlock()
		http.Error(w, "未知奖池", http.StatusNotFound)
		return
	}
	a.poolID, a.poolSource, a.poolVersion, a.poolHash = pool.ID, pool.Source, pool.Version, pool.Hash
	a.poolTotal = len(pool.Names)
	a.poolGeneration++
	a.clearSnapshotLocked("奖池已切换，正在重新核对当前客户端。")
	a.mu.Unlock()
	a.recordDiagnostic(map[string]any{"event": "pool_selected", "pool_id": pool.ID, "pool_hash": pool.Hash, "entries": len(pool.Names)})
	a.requestRefresh()
	w.WriteHeader(http.StatusAccepted)
}

func (a *app) selectedSkins(view string) ([]Skin, PoolManifest, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.clientSessionConnectedLocked() || !a.snapshotReady {
		return nil, PoolManifest{}, errors.New("当前没有可用的客户端快照")
	}
	pool := a.pools[a.poolID]
	var skins []Skin
	switch view {
	case "owned":
		skins = a.owned
	case "all":
		skins = a.allSkins
	case "remaining", "":
		if !a.calculationOKLocked() {
			return nil, PoolManifest{}, errors.New("奖池尚未完整映射")
		}
		skins = a.remaining
	default:
		return nil, PoolManifest{}, errors.New("未知导出视图")
	}
	return append([]Skin(nil), skins...), pool, nil
}

func (a *app) handleExport(w http.ResponseWriter, r *http.Request) {
	view := r.URL.Query().Get("view")
	format := strings.ToLower(r.URL.Query().Get("format"))
	skins, pool, err := a.selectedSkins(view)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if view == "" {
		view = "remaining"
	}
	filename := fmt.Sprintf("lol-loot-%s-%s", view, time.Now().Format("20060102-150405"))
	payload := map[string]any{"schemaVersion": 1, "exportedAt": time.Now().UTC(), "view": view, "pool": poolSummary{ID: pool.ID, Name: pool.Name, Source: pool.Source, Version: pool.Version, Hash: pool.Hash, EntryCount: len(pool.Names)}, "items": skins}
	writeSkinExport(w, format, filename, "Deep Legends 导出", view, pool, skins, payload, time.Time{})
}

func writeSkinExport(w http.ResponseWriter, format, filename, title, view string, pool PoolManifest, skins []Skin, payload any, capturedAt time.Time) {
	switch format {
	case "json":
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.json"`, filename))
		respondJSON(w, payload)
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.csv"`, filename))
		_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})
		writer := csv.NewWriter(w)
		_ = writer.Write([]string{"skin_id", "skin_name", "champion", "rarity", "owned", "pool_name"})
		for _, skin := range skins {
			_ = writer.Write([]string{fmt.Sprint(skin.ID), safeCSVCell(skin.Name), safeCSVCell(skin.ChampionName), safeCSVCell(skin.Rarity), fmt.Sprint(skin.Owned), safeCSVCell(skin.PoolName)})
		}
		writer.Flush()
	case "html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.html"`, filename))
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		_ = exportHTMLTemplate.Execute(w, map[string]any{"Title": title, "Pool": pool, "View": view, "Items": skins, "CapturedAt": capturedAt, "ExportedAt": time.Now().Format("2006-01-02 15:04:05")})
	default:
		http.Error(w, "format 必须为 json、csv 或 html", http.StatusBadRequest)
	}
}

func safeCSVCell(value string) string {
	value = strings.ReplaceAll(value, "\x00", "")
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed != "" && strings.ContainsRune("=+-@", []rune(trimmed)[0]) {
		return "'" + value
	}
	return value
}

var exportHTMLTemplate = template.Must(template.New("export").Parse(`<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>{{.Title}}</title><style>body{font:14px/1.5 system-ui,sans-serif;color:#171717;margin:32px}h1{font-size:24px}p{color:#555}table{width:100%;border-collapse:collapse}th,td{padding:8px;border-bottom:1px solid #ddd;text-align:left}th{background:#f5f5f5}</style><h1>{{.Title}}</h1><p>奖池：{{.Pool.Name}} · {{.Pool.Version}}{{if not .CapturedAt.IsZero}} · 快照时间 {{.CapturedAt.Format "2006-01-02 15:04:05"}}{{end}} · 导出时间 {{.ExportedAt}}</p><table><thead><tr><th>ID</th><th>皮肤</th><th>英雄</th><th>品质</th><th>状态</th></tr></thead><tbody>{{range .Items}}<tr><td>{{.ID}}</td><td>{{.Name}}</td><td>{{.ChampionName}}</td><td>{{.RarityTier}}</td><td>{{if .Owned}}已拥有{{else}}三合一剩余{{end}}</td></tr>{{end}}</tbody></table></html>`))

func (a *app) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地历史不可用", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		respondJSON(w, map[string]any{"items": a.storage.listSnapshots()})
		return
	}
	a.mu.RLock()
	if !a.calculationOKLocked() {
		a.mu.RUnlock()
		http.Error(w, "只有完整核对后的结果才能保存快照", http.StatusConflict)
		return
	}
	snapshot := a.snapshotLocked()
	pool := a.pools[a.poolID]
	a.mu.RUnlock()
	record, err := a.storage.saveSnapshot(snapshot, pool)
	if err != nil {
		http.Error(w, "保存快照失败："+err.Error(), http.StatusInternalServerError)
		return
	}
	respondJSON(w, snapshotSummary(record))
}

func (a *app) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地历史不可用", http.StatusServiceUnavailable)
		return
	}
	record, err := a.storage.loadSnapshot(r.PathValue("id"))
	if err != nil {
		http.Error(w, "快照不存在", http.StatusNotFound)
		return
	}
	respondJSON(w, record)
}

func (a *app) handleSnapshotExport(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地历史不可用", http.StatusServiceUnavailable)
		return
	}
	record, err := a.storage.loadSnapshot(r.PathValue("id"))
	if err != nil {
		http.Error(w, "快照不存在", http.StatusNotFound)
		return
	}
	skins := make([]Skin, 0, len(record.Owned)+len(record.Remaining))
	appendSkins := func(items []snapshotSkin, owned bool) {
		for _, item := range items {
			skins = append(skins, Skin{ID: item.ID, Name: item.Name, ChampionName: item.ChampionName, Rarity: item.Rarity, Owned: owned, PoolName: item.PoolName})
		}
	}
	appendSkins(record.Owned, true)
	appendSkins(record.Remaining, false)
	pool := PoolManifest{ID: record.PoolID, Name: record.PoolName, Version: record.PoolVersion, Hash: record.PoolHash}
	payload := map[string]any{
		"schemaVersion": 1,
		"exportedAt":    time.Now().UTC(),
		"snapshot":      snapshotSummary(record),
		"owned":         record.Owned,
		"remaining":     record.Remaining,
	}
	filename := fmt.Sprintf("lol-loot-snapshot-%s", record.CapturedAt.Local().Format("20060102-150405"))
	writeSkinExport(w, strings.ToLower(r.URL.Query().Get("format")), filename, "Deep Legends 历史快照", "snapshot", pool, skins, payload, record.CapturedAt.Local())
}

func (a *app) handleSnapshotDiff(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地历史不可用", http.StatusServiceUnavailable)
		return
	}
	from, err := a.storage.loadSnapshot(r.PathValue("id"))
	if err != nil {
		http.Error(w, "起始快照不存在", http.StatusNotFound)
		return
	}
	to, err := a.storage.loadSnapshot(r.URL.Query().Get("against"))
	if err != nil {
		http.Error(w, "对比快照不存在", http.StatusNotFound)
		return
	}
	diff, err := diffSnapshots(from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	respondJSON(w, diff)
}

func (a *app) handlePrivacy(w http.ResponseWriter, _ *http.Request) {
	privacy := map[string]any{
		"localOnly": false, "requiresPassword": false, "uploadsData": false,
		"mayhemRatingDisclosure": "打开国服玩家总览时，会把该玩家的昵称与 Tag 发送给 ARAMKit 查询海克斯大乱斗第三方估算分；不携带本机账号凭据、Cookie 或客户端令牌，成功结果本地缓存 24 小时、未收录 2 分钟，韩服不发送。",
		"reads":                  []string{"当前 League Client 中召唤师的公开显示信息、排位与英雄熟练度", "League Client 中的最近战绩、对局参与者与当前游戏流程", "国服跨服搜索时，向本机 RiotClientServices 的 /player-account/aliases/v1/lookup 提交被查询的 Riot ID 并读取 PUUID；它与 League Client 使用独立端口和令牌，结果只在内存中用于所选腾讯 SGP 查询", "League Client 中的好友分组、好友在线状态与所在对局信息（只读，不提供增删改）", "League Client 中的皮肤目录", "当前账号永久拥有的皮肤 ID", "本机战利品与待领取奖励", "皮肤、装备与符文图标资源", "海斗对局且开启海斗助手时，低优先级子进程仅按需截取海克斯选卡卡片小区域屏幕像素（仅本地内存即时识别，不读游戏内存、不注入游戏进程），并只读获取本机客户端与游戏窗口位置及显示模式"},
		"explicitWrites":         []string{"设置段位旗：保留头像框偏好，不动表情、守卫皮肤和其它槽位。生涯旗帜目前只读浏览，目录与拥有状态在收藏页查看；点击“检测客户端支持”只读查询头像与旗帜相关接口和拥有状态，不切换、不修改头像、旗帜或背景，结果只写入诊断日志，不记录库存或身份标识", "只有在英雄选择阶段手动应用推荐或自配置、或启用英雄自动配置后，才复用或创建一页带精确“[DL] ”前缀的可编辑符文并设为当前页；清理多余自建页，EndOfGame 结算后删除自建页，绝不删除其它符文页，不触碰不可编辑或不可删除页；页数已满时提示在客户端腾出自定义页", "只有在英雄选择阶段点击“应用装备方案”后才创建或更新客户端装备方案", "只有点击“回放”后才让英雄联盟客户端下载或启动对应回放", "只有在工具生涯页点击应用后，才修改生涯背景皮肤", "只有在工具生涯页点击应用后，才修改聊天在线状态、个性签名与展示段位", "只有在工具生涯页逐项二次确认后，才修改头像框、挑战勋章、头衔、表情轮盘或清空本应用写入的出装方案", "只有在工具领奖页明确勾选并开始领取后，才逐项领取奖励账本、任务或活动奖励；失败不会中断其它条目", "只有在工具维护页明确点击后，才重启、结束或启动客户端界面、关闭客户端或主动断开助手连接", "只有在工具维护页明确点击后，才修改当前客户端设置文件的只读属性；写前校验安装目录与符号链接", "只有在对局页点击写入海斗流派装备方案后，才会在客户端推荐目录写入或更新带 deep-legends-mayhem 前缀的海斗流派装备方案，同一局同一英雄不重复写入，且只在海克斯大乱斗对局内可写；每局结束后自动删除助手自建的海斗方案，只覆盖和删除助手自建的海斗方案，不修改其它方案", "只有在对局页点击“切换为无边框”后，才通过客户端设置接口修改 General.WindowMode 为无边框（2）；对局进行中不改写本地配置文件，仅在游戏未运行时同步未锁定的本地设置文件且绝不强行解除只读锁定"},
		"automaticWrites":        []string{"进入游戏时的镜头模式默认不修改；选择后只修改客户端 General.CameraMode，选人和游戏启动阶段核对并在游戏进程未运行时原子替换本地设置的该单值；只读文件跳过，不修改 WASD 镜头或按键", "默认关闭；仅在工具自动页逐条开启后，才会在 ReadyCheck 阶段自动接受对局", "默认关闭；仅在工具自动页逐条开启后，才会在 EndOfGame 阶段自动发起再来一局", "默认关闭；仅在工具自动页逐条开启后，才会在 Reconnect 阶段自动请求断线重连", "默认关闭；仅在工具自动页逐条开启后，才会在结算阶段按所选策略自动点赞，且不会投给敌方", "默认关闭；仅在工具自动页逐条开启后，才会跳过任务庆祝", "默认关闭；仅在工具自动页逐条开启后，才会在大乱斗类英雄选择中播报阵营位置", "默认关闭；仅在工具自动页逐条开启后，才会把房主随机转交给其他房间成员", "默认关闭；仅在工具自动页逐条开启并配置队列策略后，才会接受或拒绝房间邀请", "默认关闭；仅在工具自动页逐条开启后，才会在满足人数时开始一次匹配；取消后不会自动重排", "征召托管默认开启，但禁用/选用序列为空时不发送任何写请求；仅在工具征召页启用对应序列并配置英雄后，才会在英雄选择阶段自动禁用、提前预选、自动选用或从备战席交换英雄；提前预选随自动选用生效", "默认关闭；仅在海斗助手设置开启后自动写入海斗流派装备方案，在海克斯大乱斗对局确定本人英雄后每局每英雄最多写入一次；每局结束后自动删除助手自建的海斗方案，只覆盖和删除助手自建的海斗方案，不修改其它方案"},
		"externalReads":          []string{"英雄页、海克斯图鉴、对局页的海斗统计从 data.aramkit.cn / data.aramkit.com 读取公开静态文件；不发送账号、玩家、Cookie 或客户端令牌", "选人反制推荐、对位战术指南与绝活哥按英雄专场预筛会向公开地址 mcp-api.op.gg 与 lol-api-summoner.op.gg 读取公开英雄专家榜、队友协同、对位指南及第三方韩服绝活哥单双排摘要；不携带本机账号、Cookie、密钥或客户端令牌", "职业选手符文推荐向 esports.op.gg 发送六个联赛 ID 查询最新赛段，再按英雄 ID 读取该赛段或上一赛段的公开比赛逐人符文、最终装备与可用的技能加点，并按公开比赛 ID 和局数读取首分钟购买；不携带本机账号、Cookie、密钥或客户端令牌，出门装不可用时仅唯一匹配官方赛事接口", "仅打开设置页时向 api.github.com 请求固定公开仓库 LLYY0418/Deep-Legends 的星数；不携带账号、Cookie 或客户端令牌，沿用当前网络设置", "为了让职业选手账号在改名后仍能认出来，会按已解析的稳定标识向 Riot 官方接口反查当前 Riot ID；只针对内置名单里的职业选手，不针对你和你的好友", "展示臻彩时按炫彩 ID、皮肤原画本机读取失败时按皮肤 ID，从固定的腾讯官方图片域名读取公开原画；不会发送账号信息、客户端令牌或收藏数据", "“英雄”页统计与图标只向固定 OP.GG、腾讯官方图片与 Riot Data Dragon 公共地址请求，已连接客户端时图标优先直接读取本机客户端", "查询韩服玩家时，向固定的 Riot 官方接口域名发送该玩家的 Riot ID 与内嵌 API Key；只填名称时另向 op.gg 公开搜索发送名称以补全编号", "为生成绝活哥符文推荐，会把从 OP.GG 韩服专家榜取得的第三方玩家 Riot ID 发送给 Riot 官方接口，并读取其公开对局以提取该英雄符文；不携带本机账号、Cookie 或客户端令牌，结果在进程内缓存 6 小时", "打开韩服玩家总览时，向 op.gg 公开页发送该玩家的 Riot ID 与 PUUID，换取每场对局的平均段位（当前登录的国服服务器改为向本机客户端逐人查询，不外发；跨服不查询排位）；失败时该行显示“—”，不影响战绩本身。以上请求都不携带本机账号、Cookie 或客户端令牌", "打开国服玩家总览时，向 ARAMKit 发送该玩家的昵称与 Tag，读取海克斯大乱斗第三方估算分；不携带本机账号凭据、Cookie 或客户端令牌，成功结果本地缓存 24 小时，未收录、网络与超时失败缓存 2 分钟，韩服不发送"},
		"stores":                 []string{"绝活哥公开选手名单（specialist-leaderboard）：本地复用 7 天（超 30 分钟后台刷新），最多 128 条 / 2 MiB，不含 PUUID 或凭据，不外发", "绝活哥推荐符文行缓存（specialist-rows）：按英雄、分路与公开韩服绝活哥标识保存已完成推荐行，保留 7 天，最多 200 份 / 8 MiB，不含本机账号或凭据，不外发", "绝活哥对局小索引（specialist-match-index）：以对局 ID 与 PUUID 的单向哈希为键，内容只有该玩家当局的英雄 ID、分路与对位英雄 ID，保存 30 天，最多 2048 条 / 4 MiB，不含昵称、PUUID 或凭据，不外发", "总览背景记录（overview-backgrounds.json）：以 PUUID 哈希为键保存上次显示的背景皮肤编号、名称、来源与图片视频路径及更新时间，最多 64 条，不含昵称、PUUID 或凭据，不外发", "国服排位赛段窗口（rank-split-windows.json）：仅服务器、队列、公开赛段编号与起止时间，不含玩家标识，不外发", "公开版本计划缓存（patch-release-schedule.json）：仅官方版本发布日期、最近尝试版本与检查时间，本地保存，不含账号数据，不外发", "本机界面偏好（ui-preferences.json）：主题、显示设置与公告已读/关闭修订，跨端口和重启保存，不含账号凭据，不外发", "海斗装备方案归属清单（mayhem-item-sets-manifest.json）：仅记录助手自建推荐文件的目录、文件名、方案标识、文件内容及账号与稳定对局组合的 SHA-256 摘要，用于本局去重并避免覆盖或误删用户自改方案，最多 128 条 / 128 KiB，不含账号标识或凭据，不外发", "海斗海克斯标题指纹缓存（mayhem-title-fingerprints.json）：由主后端落盘（识别子进程不直接写文件），仅保存 256-bit 标题像素哈希与海克斯 ID 的本地映射，用于减少重复 OCR，最多 512 条 / 128 KiB，不含截屏像素、账号标识或凭据，不外发", "用户主动保存的玩家标签（player-tags.json）：以 PUUID 关联本机标签、备注、名称快照和最近相遇信息，最多5000位；不自动上传，只有用户明确导出时生成本机文件", "国服官方版本公告缓存（patch-notes.json）：最近三个版本的公开文字与官方原文链接，不含玩家数据", "公开仓库星数缓存（github-stars.json）：仅固定仓库星数与时间，成功缓存六小时，不含用户数据，不外发", "开机启动状态备份（client-autostart.json）：仅保存英雄联盟相关启动项的原始字节、来源及本机目标位置，用于恢复助手修改前的状态，不外发", "韩服单双排天梯缓存（kr-solo-ladder-v1）：公开榜单的 Riot ID、排名、段位、常用英雄和胜负数据，按页和段位保存，最多 24 小时可用，不保存查询词、PUUID 或凭据，不外发", "公开职业选手身份映射（pro-account-identities.json）：仅对内置公开职业选手名单永久保存 Riot ID 到 PUUID 的对应关系，供改名后识别及减少重复解析；不包含你和好友的账号，不外发", "海斗隐藏分缓存（mayhem-ratings）：哈希玩家身份键，第三方估算分与不含身份的对局聚合；成功 24 小时、未收录 30 分钟、请求失败 2 分钟，最多 128 条 / 4 MiB，不含名单、PUUID 或凭据，不外发", "收藏空白条目的重试负缓存（collection-retry-negative.json）：仅保存目录版本与条目结构的哈希摘要及一小时到期时间，最多 512 条，不含账号、库存数量或所有权明细，不外发", "斗魂竞技场本局小队记录（arena-squad.json）：包含按加盐账号标识与大区绑定的 gameId、成员 PUUID、SummonerID、昵称和 Tag、记录时间；仅本地保存以便应用重启恢复，最多 3 人，超过 2 小时、对局不一致或离开对局时删除，不外发，不进入诊断日志", "按来源、大区和对局 ID 保存的本地战绩标签缓存：只含参赛者槽位、关键词、检查点评分与参数版本，最多 5000 局，按最近使用回收，不含账号名、PUUID 或原始时间线，不外发", "用户保存的 Riot API Key：Windows 当前用户 DPAPI 加密，本地开发环境0600；仅用于 Riot 官方接口，凭据不进入诊断或导出", "便携版升级时在本机暂存并复制既有本地数据到默认存储位置；目标已有数据不覆盖，失败保留旧数据，不外发", "内置职业选手名单里人工核对账号的稳定标识锚点（本地缓存，30 天），按稳定标识反查的当前 Riot ID 与种子单双排段位分别缓存 6 小时", "公开拳头服查询的身份解析（Riot ID 到 PUUID 缓存 24 小时）与对局内容（含被查询玩家及公开对局参与者的 Riot ID/PUUID），保存在有界本地缓存，文件名哈希但正文不加密", "按加盐账号标识、客户端大区和服务器保存的本人最近战绩快照（client-history）：包含对局及参与者昵称、Tag、PUUID、英雄与战绩数据，正文不加密，仅本地用于重启首屏展示，不外发", "按韩服对局 ID 保存的出门装净购买缓存：只含参赛者槽位编号与物品 ID，保留一年，最多 600 条 / 128 MiB，不含账号标识与原始时间线，不外发", "随机脱敏账号标识", "已拥有和三合一剩余的本地历史快照", "按对局 ID 与加盐脱敏账号标识记录的胜点变化", "用户导入的奖池清单", "不含令牌和账号名的诊断事件", "按加盐脱敏账号标识保存的本赛季个人对局统计：逐场对局 ID、逐英雄胜负与 K/D/A/补刀、场均评分及名次、承伤/视野/伤害/经济/多杀与最多 40 个对位英雄聚合、单双排与灵活组排及海克斯大乱斗的逐场快照，以及海克斯大乱斗逐场的海克斯与装备 ID 和胜负（用于本地聚合「选了某个海克斯之后通常出什么」）；单文件上限 4 MiB，超限时先截断逐场快照、绝不丢弃英雄统计；不含原始账号标识，不外发", "按实际客户端版本和区服保存的游戏目录（client-catalog）：装备、符文与召唤师技能的公开目录，最多 24 条 / 16 MiB，按最近使用回收，不含账号标识，不外发", "按内容哈希命名的公开游戏资源与数据缓存：英雄与皮肤图标、玩家头像、臻彩与皮肤原画、符文与海克斯目录、英雄统计数据的公开信封与构建状态；不含账号标识，各自有条数与体积上限并按最近使用自动回收，不外发", "职业赛事与职业账号的公开数据缓存：赛事日程与对局详情、职业选手的符文与装备明细、职业名单与账号快照（Riot ID、昵称、段位）；来自公开赛事接口与 OP.GG，不含你的账号数据，不外发", "按对局 ID 保存的韩服每场平均段位（来自 OP.GG 公开页，保留 7 天，最多 4000 条 / 8MiB）：只含对局 ID 与该场平均段位，不含账号标识与参与者信息，不外发", "自动更新用到的本地文件：下载的安装包与校验文件、更新设置与最新版本清单；不含账号数据", "本机偏好与界面令牌：随机生成并跨重启复用的本地界面会话令牌、工具页的自动化规则与偏好开关、英雄关系网络数据源设置；不含 Riot 账号凭据，不外发"},
		"neverStores":            []string{"QQ 账号或密码", "LCU 临时令牌（仅在当前进程内存中短暂使用）", "本机当前账号的 PUUID、AccountID、SummonerID 不外发给第三方，也不出现在前端和诊断日志；公开韩服查询解析出的 PUUID 会在本机缓存目录保存复用（见存储声明），查询目标可按外部读取声明发送至 Riot 官方和 OP.GG", "客户端完整命令行", "战利品、待领取奖励、任务与活动奖励明细", "海斗选卡小区域屏幕截屏像素（仅在本地内存即时比对后立即丢弃，像素不落盘、不写入诊断日志、不上传外发；不读游戏内存、不注入游戏进程）"},
	}
	appendLicensePrivacy(privacy)
	respondJSON(w, privacy)
}

// R216 server score diagnostic payload has a dedicated field allowlist.
var matchScoreDiagnosticFields = map[string]bool{
	"event": true, "source": true, "gameId": true, "queueId": true, "roleComplete": true, "paramVersion": true, "participants": true,
}

func allowMatchScoreDiagnostic(event map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range event {
		if matchScoreDiagnosticFields[key] {
			out[key] = value
		}
	}
	return out
}

// R223 decode failures never retain values, match IDs, or account identity.
var sgpGameDecodeDiagnosticFields = map[string]bool{"event": true, "count": true, "field": true, "value_type": true, "payload_bytes": true, "first_byte_kind": true, "last_byte_kind": true}

func allowSGPGameDecodeDiagnostic(event map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range event {
		if sgpGameDecodeDiagnosticFields[key] {
			out[key] = value
		}
	}
	return out
}

func diagnosticGameIDHash(id int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("build-game-v1:%d", id)))
	return hex.EncodeToString(sum[:8])
}
