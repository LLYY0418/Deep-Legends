package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// R325 W3 T13：海斗叠加窗专用 SSE（GET /api/mayhem/overlay-stream）与选人态聚合推送。
// 设计边界：
// - 严格经 newLocalUIMux + a.authorized（X-Local-Token / 会话 Cookie）鉴权，响应 Cache-Control: no-store；
// - 选人态直接复用 W2 的 champSelectLite、loadMayhemChampSelectInsight、loadMayhemStyles 与 isConfirmedMayhemAutoMatch，零重复计算；
// - 客户端窗口矩形严格透传 T9 ProbeLeagueClientWindow 返回的物理像素 ClientRect，交由 Electron screenToDipRect 换算；
// - 每个连接采用按 target 合并的 O(1) 待发槽位（保留 destroy 边界），永不阻塞生产者、永不溢出，支持心跳、连接上限与断开无泄漏清理；
// - 局内 in-game 消息复用 T11 mayhem_recognizer_supervisor.go 提供的 MayhemInGameStateUpdate / MayhemInGameStateHandler 回调契约，
//   生产启动按局内叠加开关注册回调，hub 仅在接通后发布可见帧。

const (
	mayhemOverlayTargetChampSelect = "champ-select"
	mayhemOverlayTargetInGame      = "in-game"

	mayhemOverlayDefaultMaxSubscribers    = 4
	mayhemOverlayDefaultHeartbeatInterval = 20 * time.Second
	// R331 T14：已显示浮层时采用约 50ms 高频轮询以同步跟随客户端前台消失，未显示时维持 150ms 省资源；
	// 配合 Windows 侧经校验的 HWND/PID 缓存，缓存命中时仅做 O(1) 只读查询，不枚举进程快照。
	mayhemOverlayDefaultPollInterval        = 150 * time.Millisecond
	mayhemOverlayDefaultVisiblePollInterval = 50 * time.Millisecond
	mayhemOverlayDefaultRetryInterval       = time.Second
	mayhemOverlayDefaultRetryMaxAttempts    = 30
	// R331 T14：仅前台句柄为空（切换瞬间）时短暂保留最多 200ms；前台切至其他窗口或最小化/不可见时当次探测立即撤下。
	mayhemOverlayDefaultForegroundGrace    = 200 * time.Millisecond
	mayhemOverlayDefaultDiagThrottleWindow = 5 * time.Second
	mayhemOverlayMaxTrackedApps            = 64
	mayhemOverlayMaxBenchItems             = 10
	mayhemOverlayMaxTeamItems              = 5
)

// MayhemOverlayChampSelectSettings 对应选人叠加消息中的设置开关快照。
type MayhemOverlayChampSelectSettings struct {
	Roster bool `json:"roster"`
	Panel  bool `json:"panel"`
}

// MayhemOverlayTeamMember 描述选人叠加中的单个我方成员（严禁包含玩家名、PUUID 等账号标识）。
type MayhemOverlayTeamMember struct {
	CellID     int64    `json:"cellId"`
	ChampionID int      `json:"championId"`
	Name       string   `json:"name"`
	IconURL    string   `json:"iconUrl,omitempty"`
	IsSelf     bool     `json:"isSelf"`
	Tier       string   `json:"tier,omitempty"`
	WinRate    *float64 `json:"winRate,omitempty"`
	Rank       int      `json:"rank,omitempty"`
}

// MayhemOverlayBenchChampion 描述选人叠加中的单个备选席或候选英雄条目。
type MayhemOverlayBenchChampion struct {
	ChampionID     int      `json:"championId"`
	Name           string   `json:"name"`
	IconURL        string   `json:"iconUrl,omitempty"`
	Tier           string   `json:"tier,omitempty"`
	WinRate        *float64 `json:"winRate,omitempty"`
	Rank           int      `json:"rank,omitempty"`
	BetterThanSelf bool     `json:"betterThanSelf"`
	// DeltaWinRate 为该候选相对当前英雄的胜率差（0..1 的差值），当前英雄未选定或无数据时省略。
	DeltaWinRate *float64 `json:"deltaWinRate,omitempty"`
}

// MayhemOverlayDuoSynergy 描述选人右侧面板中的最佳双人协同（含展示所需名称与同源图标路径）。
type MayhemOverlayDuoSynergy struct {
	ChampionA int     `json:"championA"`
	ChampionB int     `json:"championB"`
	NameA     string  `json:"nameA,omitempty"`
	NameB     string  `json:"nameB,omitempty"`
	IconURLA  string  `json:"iconUrlA,omitempty"`
	IconURLB  string  `json:"iconUrlB,omitempty"`
	Delta     float64 `json:"delta"`
}

// MayhemOverlayTeamStrength 描述选人右侧面板中的团队强度（不输出预估胜率，不输出五人贡献）。
type MayhemOverlayTeamStrength struct {
	Tier       string                   `json:"tier"`
	Label      string                   `json:"label"`
	Percentile float64                  `json:"percentile"`
	Duo        *MayhemOverlayDuoSynergy `json:"duo,omitempty"`
}

// MayhemOverlayBestSwap 描述备选席/可选英雄卡中替换当前英雄后阵容最强的首推项。
type MayhemOverlayBestSwap struct {
	ChampionID     int      `json:"championId"`
	Name           string   `json:"name"`
	IconURL        string   `json:"iconUrl,omitempty"`
	Tier           string   `json:"tier,omitempty"`
	WinRate        *float64 `json:"winRate,omitempty"`
	DeltaWinRate   *float64 `json:"deltaWinRate,omitempty"`
	TeamTier       string   `json:"teamTier,omitempty"`
	TeamPercentile float64  `json:"teamPercentile,omitempty"`
}

// MayhemOverlayChampSelectInsight 汇总选人叠加所需的版本、团队强度与最佳替换建议。
// 遵循 D10：当 self 无效或我方阵容数据不全时，Team 为 nil（JSON 输出 null）。
type MayhemOverlayChampSelectInsight struct {
	Patch    string                     `json:"patch"`
	Team     *MayhemOverlayTeamStrength `json:"team"`
	BestSwap *MayhemOverlayBestSwap     `json:"bestSwap,omitempty"`
	// RankTotal 为参与排名的英雄总数，用于展示「第 N / 总数」，无数据时省略。
	RankTotal int `json:"rankTotal,omitempty"`
}

// MayhemOverlayChampSelectMessage 对应 W3 §3.2 选人态 SSE 快照（type="champ-select"）。
type MayhemOverlayChampSelectMessage struct {
	Type             string                           `json:"type"`
	Visible          bool                             `json:"visible"`
	ClientRect       *MayhemWindowRect                `json:"clientRect,omitempty"`
	DPIScale         float64                          `json:"dpiScale,omitempty"`
	Foreground       bool                             `json:"foreground"`
	Settings         MayhemOverlayChampSelectSettings `json:"settings"`
	SelfChampionID   int                              `json:"selfChampionId"`
	SelfChampionName string                           `json:"selfChampionName,omitempty"`
	SelfChampionIcon string                           `json:"selfChampionIcon,omitempty"`
	Team             []MayhemOverlayTeamMember        `json:"team"`
	BenchEnabled     bool                             `json:"benchEnabled"`
	Bench            []MayhemOverlayBenchChampion     `json:"bench"`
	CandidateSource  string                           `json:"candidateSource,omitempty"`
	Insight          *MayhemOverlayChampSelectInsight `json:"insight,omitempty"`
	Styles           []MayhemStyle                    `json:"styles"`
	ItemSetWritten   bool                             `json:"itemSetWritten"`
	AutoWriteEnabled bool                             `json:"autoWriteEnabled,omitempty"`
	// Loading 为 true 表示洞察/流派数据仍在加载，叠加窗先渲染骨架占位（R326 T22）。
	Loading bool `json:"loading,omitempty"`
}

// MayhemOverlayInGameSettings 对应局内叠加消息中的设置子开关（预留给 T11/T14）。
type MayhemOverlayInGameSettings struct {
	RecommendBadge bool `json:"recommendBadge"`
	StyleFitHint   bool `json:"styleFitHint"`
}

// MayhemOverlayInGameStyleFit 对应局内单张卡片的流派契合提示（预留给 T11/T14）。
type MayhemOverlayInGameStyleFit struct {
	Name      string           `json:"name"`
	CoreItems []int            `json:"coreItems,omitempty"`
	ItemIcons []MayhemItemIcon `json:"itemIcons,omitempty"`
}

// MayhemOverlayInGameCard 对应局内叠加消息中的单张海克斯卡片槽位（预留给 T11/T14）。
type MayhemOverlayInGameCard struct {
	Slot         int                          `json:"slot"`
	Status       string                       `json:"status"`
	AugmentID    int64                        `json:"augmentId,omitempty"`
	Name         string                       `json:"name,omitempty"`
	Tier         string                       `json:"tier,omitempty"`
	WinRate      *float64                     `json:"winRate,omitempty"`
	DeltaWinRate *float64                     `json:"deltaWinRate,omitempty"`
	PickRate     *float64                     `json:"pickRate,omitempty"`
	StageRank    int                          `json:"stageRank,omitempty"`
	StageTotal   int                          `json:"stageTotal,omitempty"`
	Games        int                          `json:"games,omitempty"`
	StatSource   string                       `json:"statSource,omitempty"`
	Recommended  bool                         `json:"recommended,omitempty"`
	StyleFit     *MayhemOverlayInGameStyleFit `json:"styleFit,omitempty"`
}

// MayhemOverlayInGameMessage 对应 W3 §3.2 局内态 SSE 快照（type="in-game"，T11/T13/T14）。
// GameRect 与 OverlayRect 均保持屏幕物理像素（OverlayRect 透传 T10 OverlayScreenRect，与 T12r1 优先消费 overlayRect 约定对齐）；
// ClientRectDip 与 DPIScale 透传识别器/窗口探测获取的缩放信息，供无 screenToDipRect 降级或高 DPI 渲染页缩放使用。
type MayhemOverlayInGameMessage struct {
	Type          string                      `json:"type"`
	Visible       bool                        `json:"visible"`
	Foreground    *bool                       `json:"foreground,omitempty"`
	GameRect      *MayhemWindowRect           `json:"gameRect,omitempty"`
	OverlayRect   *MayhemWindowRect           `json:"overlayRect,omitempty"`
	ClientRectDip *MayhemWindowRect           `json:"clientRectDip,omitempty"`
	DPIScale      float64                     `json:"dpiScale,omitempty"`
	ChampionID    int                         `json:"championId,omitempty"`
	ChampionIcon  string                      `json:"championIcon,omitempty"`
	Patch         string                      `json:"patch,omitempty"`
	Round         int                         `json:"round,omitempty"`
	Rarity        string                      `json:"rarity,omitempty"`
	CardCount     int                         `json:"cardCount,omitempty"`
	StatsReady    bool                        `json:"statsReady"`
	StylesReady   bool                        `json:"stylesReady"`
	Settings      MayhemOverlayInGameSettings `json:"settings"`
	Cards         []MayhemOverlayInGameCard   `json:"cards,omitempty"`
	// R329 T59：仅在 appear 首帧携带的脱敏首显耗时关联字段，供桌面端上报 mayhem_overlay_present_timing。
	StateToSSEMs *int64 `json:"stateToSseMs,omitempty"`
	HeroCacheHit *bool  `json:"heroCacheHit,omitempty"`
}

// MayhemOverlayPrewarmMessage 对应进局预建隐藏叠加窗指令（type="prewarm"，严格对齐 desktop/mayhem-overlay.cjs）。
type MayhemOverlayPrewarmMessage struct {
	Type          string            `json:"type"`
	Target        string            `json:"target"`
	GameRect      *MayhemWindowRect `json:"gameRect,omitempty"`
	ClientRectDip *MayhemWindowRect `json:"clientRectDip,omitempty"`
	DPIScale      float64           `json:"dpiScale,omitempty"`
}

// MayhemInGamePrewarmRequest 封装进局预热局内叠加窗所需的对局去重键、可选窗口几何信息与离局代际校验参数。
type MayhemInGamePrewarmRequest struct {
	SessionKey           string
	GameRect             *MayhemWindowRect
	ClientRectDip        *MayhemWindowRect
	DPIScale             float64
	CheckSessionEpoch    bool
	ExpectedSessionEpoch uint64
}

// validMayhemDPIScale 校验 DPI 缩放倍率是否为有限值且在合理区间 [0.5, 4] 内；超范围或非有限值一律视为未知（0）。
func validMayhemDPIScale(scale float64) bool {
	return !math.IsNaN(scale) && !math.IsInf(scale, 0) && scale >= 0.5 && scale <= 4
}

// sanitizeMayhemDPIScale 将非法或超出 [0.5, 4] 范围的 DPI 缩放倍率归一化为 0（未知）。
func sanitizeMayhemDPIScale(scale float64) float64 {
	if !validMayhemDPIScale(scale) {
		return 0
	}
	return scale
}

func cloneMayhemWindowRectPtr(r *MayhemWindowRect) *MayhemWindowRect {
	if r == nil || !r.Valid() {
		return nil
	}
	cp := *r
	return &cp
}

func cloneMayhemBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// MayhemOverlayHideMessage 对应 W3 §3.2 隐藏或销毁指令（type="hide"）。
type MayhemOverlayHideMessage struct {
	Type            string `json:"type"`
	Target          string `json:"target"`
	Destroy         bool   `json:"destroy"`
	ForceNativeHide bool   `json:"forceNativeHide,omitempty"`
}

// mayhemInGameFrame 绑定一次富化到生成该帧时的识别状态、数据版本与主后端接收时刻。
type mayhemInGameFrame struct {
	update      *MayhemInGameStateUpdate
	version     uint64
	dataVersion uint64
	receivedAt  time.Time
}

// mayhemOverlaySubscriber 表示单个 SSE 连接的 O(1) 折叠待发队列。
// 任一 target 仅保留最新状态与待执行的 destroy 边界，保证慢消费者永不阻塞生产者、永不溢出。
// inGamePrewarm 为低优先级独立预热槽：绝不覆写尚未 drain 的业务帧或软隐藏帧（inGameFrame），
// 收到新的业务帧、软隐藏或销毁指令时立即清空。
type mayhemOverlaySubscriber struct {
	mu            sync.Mutex
	champDestroy  bool
	champFrame    []byte
	inGameDestroy bool
	inGameFrame   []byte
	inGamePrewarm []byte
	notify        chan struct{}
}

func newMayhemOverlaySubscriber() *mayhemOverlaySubscriber {
	return &mayhemOverlaySubscriber{
		notify: make(chan struct{}, 1),
	}
}

func (s *mayhemOverlaySubscriber) enqueue(target string, destroy bool, frame []byte) {
	s.mu.Lock()
	switch target {
	case mayhemOverlayTargetChampSelect:
		if destroy {
			s.champDestroy = true
			s.champFrame = nil
		} else {
			s.champFrame = frame
		}
	case mayhemOverlayTargetInGame:
		if destroy {
			s.inGameDestroy = true
			s.inGameFrame = nil
			s.inGamePrewarm = nil
		} else {
			s.inGameFrame = frame
			s.inGamePrewarm = nil
		}
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// enqueueInGamePrewarm 仅在 inGameFrame 槽为空时写入低优先级预热帧，防止吞掉未 drain 的软隐藏或真实业务帧；
// 若 inGameDestroy 为 true（例如换局先 destroy:true 再发新局 prewarm），允许写入并由 drain 按先 destroy 后 prewarm 顺序发出。
func (s *mayhemOverlaySubscriber) enqueueInGamePrewarm(frame []byte) bool {
	if len(frame) == 0 {
		return false
	}
	s.mu.Lock()
	if len(s.inGameFrame) > 0 {
		s.mu.Unlock()
		return false
	}
	s.inGamePrewarm = frame
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return true
}

func (s *mayhemOverlaySubscriber) drain() [][]byte {
	s.mu.Lock()
	var frames [][]byte
	if s.champDestroy {
		frames = append(frames, marshalMayhemOverlayHide(mayhemOverlayTargetChampSelect, true))
		s.champDestroy = false
	}
	if len(s.champFrame) > 0 {
		frames = append(frames, s.champFrame)
		s.champFrame = nil
	}
	if s.inGameDestroy {
		frames = append(frames, marshalMayhemOverlayHide(mayhemOverlayTargetInGame, true))
		s.inGameDestroy = false
	}
	if len(s.inGameFrame) > 0 {
		frames = append(frames, s.inGameFrame)
		s.inGameFrame = nil
		s.inGamePrewarm = nil
	} else if len(s.inGamePrewarm) > 0 {
		frames = append(frames, s.inGamePrewarm)
		s.inGamePrewarm = nil
	}
	s.mu.Unlock()
	return frames
}

func marshalMayhemOverlayHide(target string, destroy bool) []byte {
	return marshalMayhemOverlayHideWithForce(target, destroy, false)
}

func marshalMayhemOverlayHideWithForce(target string, destroy, forceNativeHide bool) []byte {
	raw, _ := json.Marshal(MayhemOverlayHideMessage{
		Type:            "hide",
		Target:          target,
		Destroy:         destroy,
		ForceNativeHide: forceNativeHide,
	})
	return raw
}

// mayhemChampOverlayWindowFlags 记录窗口探测标记，供选人浮层诊断事件使用。
type mayhemChampOverlayWindowFlags struct {
	OK                     bool
	Found                  bool
	Visible                bool
	Minimized              bool
	Foreground             bool
	ForegroundOwner        string
	RectValid              bool
	AspectValid            bool
	HideReason             string
	ForegroundLossToHideMs *int64
}

func (f mayhemChampOverlayWindowFlags) toMap() map[string]any {
	m := map[string]any{
		"ok":           f.OK,
		"found":        f.Found,
		"visible":      f.Visible,
		"minimized":    f.Minimized,
		"foreground":   f.Foreground,
		"rect_valid":   f.RectValid,
		"aspect_valid": f.AspectValid,
	}
	if f.ForegroundOwner != "" {
		m["foreground_owner"] = f.ForegroundOwner
	}
	if f.HideReason != "" {
		m["hide_reason"] = f.HideReason
	}
	if f.ForegroundLossToHideMs != nil {
		m["foreground_loss_to_hide_ms"] = *f.ForegroundLossToHideMs
	}
	return m
}

// mayhemChampDiagThrottle 对连续相同 reason 的选人浮层诊断事件做时间窗口节流并累计 repeat_count。
type mayhemChampDiagThrottle struct {
	mu         sync.Mutex
	lastReason string
	lastAt     time.Time
	suppressed int
}

// mayhemMatchConfirmResult 细分海斗对局核对结果，区分 gameId 失配（换局旧缓存）与确认非海斗模式。
type mayhemMatchConfirmResult struct {
	confirmed      bool
	ok             bool
	gameIDMismatch bool
	flowPhase      string
	flowGameID     int64
	queueID        int64
	hasFlowMode    bool
}

// mayhemOverlayChampCache 缓存单局海斗选人态已聚合的数据，避免窗口轮询和相同阵容重复计算。
type mayhemOverlayChampCache struct {
	client           *LCUClient
	gameID           int64
	expectedGameID   int64 // 从 gameflow 获知的当前局 gameId，用于拦截跨局残留的旧 lite
	flowConfirmed    bool
	flowChecked      bool
	flowSession      lcuGameflowSession
	lite             champSelectLite
	hasLite          bool
	insightKey       string
	insight          MayhemChampSelectInsight
	hasInsight       bool
	stylesChampID    int
	stylesPatch      string
	styles           []MayhemStyle
	hasStyles        bool
	activeVisible    bool
	foregroundLostAt time.Time // 已显示状态下前台短暂丢失的起始时间，用于前台抖动去抖
	dataLoadingSeq   uint64    // 正在加载洞察/流派数据的评估序号；非 0 且等于当前 evalSeq 时渲染骨架占位（R326 T22）
	lastChampLoading bool      // 最近推送的选人可见帧是否带 loading 骨架标记，用于提前返回时及时解除骨架滞留
	lastChampFrame   []byte
	lastInGameFrame  []byte
	inGameVisible    bool
}

// mayhemOverlayHub 按 *app 维护叠加窗 SSE 订阅者、选人态聚合缓存、客户端窗口轮询与事件桥接。
type mayhemOverlayHub struct {
	mu                  sync.Mutex
	app                 *app
	subscribers         map[*mayhemOverlaySubscriber]struct{}
	maxSubscribers      int
	heartbeatInterval   time.Duration
	pollInterval        time.Duration
	visiblePollInterval time.Duration
	inGameOverlayEmit   bool

	// 可注入依赖，默认指向真实平台探测与 W2 数据接口，便于跨平台单测覆盖全部路径。
	probeClientWindow func() (MayhemClientWindow, bool)
	probeGameWindow   func() (MayhemGameWindow, bool)
	loadInsightFn     func(ctx context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error)
	loadStylesFn      func(ctx context.Context, championID int) (MayhemStylesResult, error)
	loadInGameHeroFn  func(ctx context.Context, championID int) (*mayhemInGameHeroData, error)

	// 运行时后台协程控制：仅在存在活跃订阅者时运行，最后一个连接断开后全部停止退出，零泄漏。
	bridgeCancel            context.CancelFunc
	bridgeDone              chan struct{}
	pollCancel              context.CancelFunc
	pollDone                chan struct{}
	pollWake                chan struct{}
	evalSeq                 uint64
	evalCancel              context.CancelFunc
	evalDone                chan struct{}
	retryInterval           time.Duration
	retryMaxAttempts        int
	retryCancel             context.CancelFunc
	retryDone               chan struct{}
	retryAttempts           int
	foregroundGrace         time.Duration
	nowFn                   func() time.Time
	diagThrottleWindow      time.Duration
	diagThrottle            mayhemChampDiagThrottle
	pendingChampSelect      bool
	pendingChampLite        *champSelectLite
	pendingFlowGameID       int64
	pendingSyncTriggered    bool
	inGameWarmCancel        context.CancelFunc
	inGameWarmDone          chan struct{}
	inGameWarmChamp         int
	inGameWarmRetryDelay    time.Duration
	inGameWarmMaxRetryDelay time.Duration
	inGameWarmTimeouts      mayhemInGameWarmTimeouts
	inGameWarmNow           func() time.Time
	inGameWarmWait          func(context.Context, time.Duration) error
	inGameWarmAttempts      map[int]int

	inChampSelect          bool
	inGameOverlayWired     bool
	inGameHeroCache        map[int]*mayhemInGameHeroData
	inGameHeroStats        *mayhemInGameHeroData
	inGameCurrentRound     mayhemInGameRoundTracker
	inGameFrozenPatch      string
	inGameStylesEpoch      uint64
	inGameMemoCache        map[mayhemInGameRecommendCacheKey]mayhemInGameRecommendationResult
	inGameMemoOrder        []mayhemInGameRecommendCacheKey
	inGameWindowProbeCache mayhemInGameWindowProbeCache
	inGameDataVersion      uint64
	inGameFrameVersion     uint64
	inGameGameIDHash       string
	inGamePrewarmKey       string // 已登记/发送进局预热的对局键（按局去重，换局清空后重发）
	inGamePrewarmSent      bool   // 当前对局是否已向活跃订阅者发过 prewarm 或真实可见帧
	inGamePrewarmFrame     []byte // 当前对局构造好的 prewarm 帧，供后连上的订阅者首次补发
	inGameSessionEpoch     uint64 // 离局/销毁/关开关时递增的局内会话代际号，用于拦截过时异步 prewarm
	lastInGameUpdate       *MayhemInGameStateUpdate
	cache                  mayhemOverlayChampCache
	lastAccess             time.Time
	windowProbeSeq         uint64 // 窗口探测序号：探测启动时递增，提交前若已被后续探测超越则整帧丢弃（R326 T22）
}

var (
	mayhemOverlayHubsMu sync.Mutex
	mayhemOverlayHubs   = map[*app]*mayhemOverlayHub{}
)

func (a *app) existingMayhemOverlayHub() *mayhemOverlayHub {
	if a == nil {
		return nil
	}
	mayhemOverlayHubsMu.Lock()
	hub := mayhemOverlayHubs[a]
	if hub != nil {
		hub.lastAccess = time.Now()
	}
	mayhemOverlayHubsMu.Unlock()
	return hub
}

func (a *app) mayhemOverlayHub() *mayhemOverlayHub {
	mayhemOverlayHubsMu.Lock()
	defer mayhemOverlayHubsMu.Unlock()
	now := time.Now()
	hub := mayhemOverlayHubs[a]
	if hub == nil {
		if len(mayhemOverlayHubs) >= mayhemOverlayMaxTrackedApps {
			var oldestApp *app
			var oldestAt time.Time
			for k, v := range mayhemOverlayHubs {
				v.mu.Lock()
				idle := len(v.subscribers) == 0
				v.mu.Unlock()
				if !idle {
					continue
				}
				if oldestApp == nil || v.lastAccess.Before(oldestAt) {
					oldestApp = k
					oldestAt = v.lastAccess
				}
			}
			if oldestApp != nil {
				delete(mayhemOverlayHubs, oldestApp)
			}
		}
		hub = &mayhemOverlayHub{
			app:               a,
			subscribers:       map[*mayhemOverlaySubscriber]struct{}{},
			maxSubscribers:    mayhemOverlayDefaultMaxSubscribers,
			heartbeatInterval: mayhemOverlayDefaultHeartbeatInterval,
			pollInterval:      mayhemOverlayDefaultPollInterval,
			probeClientWindow: ProbeLeagueClientWindow,
			probeGameWindow:   ProbeLeagueGameWindow,
		}
		mayhemOverlayHubs[a] = hub
	}
	hub.lastAccess = now
	return hub
}

// SetMayhemInGameOverlayEmit 设置是否允许通过 SSE 推送局内 in-game 可见帧。
// 关闭时清理局内缓存与预热协程，如已有局内叠加帧，立即广播 hide(in-game, destroy:true)。
func (a *app) SetMayhemInGameOverlayEmit(enabled bool) {
	if a == nil {
		return
	}
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	prev := hub.inGameOverlayEmit
	hub.inGameOverlayEmit = enabled
	wasActive := hub.cache.inGameVisible || len(hub.cache.lastInGameFrame) > 0 || hub.inGamePrewarmSent
	var warmCancel context.CancelFunc
	if !enabled {
		warmCancel, _ = hub.clearInGameRuntimeStateLocked()
		if prev && wasActive {
			hub.enqueueInGameFrameLocked(true, nil)
		}
	}
	hub.mu.Unlock()
	if warmCancel != nil {
		warmCancel()
	}
}

// PublishMayhemInGameOverlayState 发布已经构造好的局内叠加消息。
func (a *app) PublishMayhemInGameOverlayState(msg MayhemOverlayInGameMessage) bool {
	if a == nil {
		return false
	}
	return a.mayhemOverlayHub().publishInGameFrame(msg, nil)
}

// PrewarmMayhemInGameOverlay 在玩家进入海斗对局且局内叠加开关开启时，向叠加窗 SSE 发出一次 prewarm 指令。
// 同一对局（相同 SessionKey）严格去重不重复发送；换局或离局清理后重新发送；无订阅者时仅登记帧待首个订阅者连上后直推。
func (a *app) PrewarmMayhemInGameOverlay(req MayhemInGamePrewarmRequest) bool {
	if a == nil {
		return false
	}
	// 先在锁外触发偏好冷读取，避免持 hub.mu 时做文件 IO。
	if !a.mayhemAssistEnabled("augmentCards") {
		return false
	}
	hub := a.existingMayhemOverlayHub()
	if hub == nil {
		return false
	}
	sessionKey := strings.TrimSpace(req.SessionKey)
	if sessionKey == "" {
		sessionKey = "default"
	}

	hub.mu.Lock()
	if !hub.inGameOverlayEmit {
		hub.mu.Unlock()
		return false
	}
	if req.CheckSessionEpoch && hub.inGameSessionEpoch != req.ExpectedSessionEpoch {
		hub.mu.Unlock()
		return false
	}
	if warmCancel, disabled := hub.clearDisabledAugmentCardsLocked(); disabled {
		hub.mu.Unlock()
		if warmCancel != nil {
			warmCancel()
		}
		return false
	}
	if hub.cache.inGameVisible {
		// 局内卡片已处于可见态，无需再发迟到的 prewarm；只有已有订阅者实际收到可见帧时才标记本局已预热，
		// 否则后连的订阅者在软隐藏后会退化为冷建窗。
		if len(hub.subscribers) > 0 {
			hub.inGamePrewarmKey = sessionKey
			hub.inGamePrewarmSent = true
		}
		hub.mu.Unlock()
		return false
	}
	if hub.inGamePrewarmSent && (hub.inGamePrewarmKey == "" || hub.inGamePrewarmKey == sessionKey) {
		if hub.inGamePrewarmKey == "" {
			hub.inGamePrewarmKey = sessionKey
		}
		hub.mu.Unlock()
		return false
	}
	if hub.inGamePrewarmKey == sessionKey {
		if len(hub.subscribers) == 0 {
			hub.mu.Unlock()
			return false
		}
		if len(hub.inGamePrewarmFrame) > 0 {
			enqueued := hub.enqueueInGamePrewarmLocked(hub.inGamePrewarmFrame)
			if enqueued {
				hub.inGamePrewarmSent = true
			}
			hub.mu.Unlock()
			return enqueued
		}
	}
	startFrameVersion := hub.inGameFrameVersion
	startSessionEpoch := hub.inGameSessionEpoch
	probeGameFn := hub.probeGameWindow
	hub.mu.Unlock()

	gameRect := cloneMayhemWindowRectPtr(req.GameRect)
	clientRectDip := cloneMayhemWindowRectPtr(req.ClientRectDip)
	dpiScale := 0.0
	if validMayhemDPIScale(req.DPIScale) {
		dpiScale = req.DPIScale
	}
	if gameRect == nil || dpiScale <= 0 {
		if probeGameFn == nil {
			probeGameFn = ProbeLeagueGameWindow
		}
		if probed, ok := probeGameFn(); ok && probed.Found {
			if gameRect == nil && probed.ClientRect.Valid() {
				r := probed.ClientRect
				gameRect = &r
			}
			if clientRectDip == nil && probed.ClientRectDip.Valid() &&
				(gameRect == nil || (probed.ClientRect.W == gameRect.W && probed.ClientRect.H == gameRect.H)) {
				d := probed.ClientRectDip
				clientRectDip = &d
			}
			if dpiScale <= 0 && validMayhemDPIScale(probed.ScaleFactor) {
				dpiScale = probed.ScaleFactor
			}
		}
	}
	if clientRectDip == nil && gameRect != nil && dpiScale > 0 {
		scaled := MayhemPhysicalToDIPRect(MayhemRecognizerRect{
			X: gameRect.X,
			Y: gameRect.Y,
			W: gameRect.W,
			H: gameRect.H,
		}, dpiScale)
		dip := MayhemWindowRect{X: scaled.X, Y: scaled.Y, W: scaled.W, H: scaled.H}
		if dip.Valid() {
			clientRectDip = &dip
		}
	}

	raw, err := json.Marshal(MayhemOverlayPrewarmMessage{
		Type:          "prewarm",
		Target:        mayhemOverlayTargetInGame,
		GameRect:      gameRect,
		ClientRectDip: clientRectDip,
		DPIScale:      dpiScale,
	})
	if err != nil {
		return false
	}

	hub.mu.Lock()
	if !hub.inGameOverlayEmit {
		hub.mu.Unlock()
		return false
	}
	if req.CheckSessionEpoch && hub.inGameSessionEpoch != req.ExpectedSessionEpoch {
		hub.mu.Unlock()
		return false
	}
	if warmCancel, disabled := hub.clearDisabledAugmentCardsLocked(); disabled {
		hub.mu.Unlock()
		if warmCancel != nil {
			warmCancel()
		}
		return false
	}
	// 锁外探窗期间若已离局、关闭开关、进入可见态或已由并发调用完成本局预热，直接放弃本次过时结果。
	if hub.inGameFrameVersion != startFrameVersion || hub.inGameSessionEpoch != startSessionEpoch || hub.cache.inGameVisible {
		hub.mu.Unlock()
		return false
	}
	if hub.inGamePrewarmSent && (hub.inGamePrewarmKey == "" || hub.inGamePrewarmKey == sessionKey) {
		if hub.inGamePrewarmKey == "" {
			hub.inGamePrewarmKey = sessionKey
		}
		hub.mu.Unlock()
		return false
	}
	hub.inGamePrewarmKey = sessionKey
	hub.inGamePrewarmFrame = raw
	if len(hub.subscribers) == 0 {
		hub.inGamePrewarmSent = false
		hub.mu.Unlock()
		return false
	}
	enqueued := hub.enqueueInGamePrewarmLocked(raw)
	if enqueued {
		hub.inGamePrewarmSent = true
	}
	hub.mu.Unlock()
	return enqueued
}

// mayhemInGameSessionEpoch 返回当前局内会话代际号，供监管器在耗时启动前采样并在发 prewarm 前防过时校验。
func (a *app) mayhemInGameSessionEpoch() uint64 {
	if a == nil {
		return 0
	}
	hub := a.existingMayhemOverlayHub()
	if hub == nil {
		return 0
	}
	hub.mu.Lock()
	epoch := hub.inGameSessionEpoch
	hub.mu.Unlock()
	return epoch
}

// hasMayhemInGamePrewarm 返回当前 hub 是否存在已登记或已发出的局内预热状态。
func (a *app) hasMayhemInGamePrewarm() bool {
	if a == nil {
		return false
	}
	hub := a.existingMayhemOverlayHub()
	if hub == nil {
		return false
	}
	hub.mu.Lock()
	has := hub.inGamePrewarmSent || hub.inGamePrewarmKey != ""
	hub.mu.Unlock()
	return has
}

// clearDisabledAugmentCardsLocked 在锁内复核局内海克斯卡片开关；
// 已关闭时同步清理残留的 lastInGameUpdate、预热态、缓存与在途预热，并向订阅者入队 destroy 边界。
func (hub *mayhemOverlayHub) clearDisabledAugmentCardsLocked() (context.CancelFunc, bool) {
	if !hub.inGameOverlayEmit || hub.app.mayhemAssistEnabled("augmentCards") {
		return nil, false
	}
	wasActive := hub.cache.inGameVisible || len(hub.cache.lastInGameFrame) > 0 || hub.inGamePrewarmSent
	warmCancel, _ := hub.clearInGameRuntimeStateLocked()
	if wasActive || hub.inGameOverlayEmit {
		hub.enqueueInGameFrameLocked(true, nil)
	}
	return warmCancel, true
}

func (hub *mayhemOverlayHub) publishInGameFrame(msg MayhemOverlayInGameMessage, frame *mayhemInGameFrame) bool {
	// 先在锁外触发偏好冷读取，随后在锁内复核开关并在拦截时同步清理残留状态。
	_ = hub.app.mayhemAssistEnabled("augmentCards")
	hub.mu.Lock()
	if !hub.inGameOverlayEmit {
		hub.mu.Unlock()
		return false
	}
	if warmCancel, disabled := hub.clearDisabledAugmentCardsLocked(); disabled {
		hub.mu.Unlock()
		if warmCancel != nil {
			warmCancel()
		}
		return false
	}
	hub.mu.Unlock()

	msg.Type = mayhemOverlayTargetInGame
	if !msg.Visible {
		hub.app.HideMayhemInGameOverlay(false)
		return true
	}
	// 当上层未显式填充 OverlayRect 且 GameRect 有效时，统一按 T10 默认几何表推算物理像素安全带，
	// 保持后端与 Electron T12r1 的单一事实来源一致。
	if (msg.OverlayRect == nil || !msg.OverlayRect.Valid()) && msg.GameRect != nil && msg.GameRect.Valid() {
		cardCount := msg.CardCount
		if cardCount != 3 && cardCount != 4 {
			if len(msg.Cards) == 4 {
				cardCount = 4
			} else {
				cardCount = 3
			}
		}
		recRect := MayhemRecognizerRect{
			X: msg.GameRect.X,
			Y: msg.GameRect.Y,
			W: msg.GameRect.W,
			H: msg.GameRect.H,
		}
		if layout, ok := ComputeMayhemLayout(recRect, cardCount, 1.0, nil); ok {
			rect := MayhemWindowRect{
				X: layout.OverlayScreenRect.X,
				Y: layout.OverlayScreenRect.Y,
				W: layout.OverlayScreenRect.W,
				H: layout.OverlayScreenRect.H,
			}
			if rect.Valid() {
				msg.OverlayRect = &rect
			}
		}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	hub.mu.Lock()
	if !hub.inGameOverlayEmit {
		hub.mu.Unlock()
		return false
	}
	if warmCancel, disabled := hub.clearDisabledAugmentCardsLocked(); disabled {
		hub.mu.Unlock()
		if warmCancel != nil {
			warmCancel()
		}
		return false
	}
	if frame != nil && !hub.isCurrentInGameFrameLocked(*frame) {
		hub.mu.Unlock()
		return false
	}
	hub.cache.inGameVisible = true
	hub.cache.lastInGameFrame = raw
	if len(hub.subscribers) > 0 {
		// 已向活跃订阅者推送真实可见帧（叠加窗已实际创建），标记本局已预热，避免软隐藏后 reconcile 重复补发 prewarm。
		hub.inGamePrewarmSent = true
		hub.inGamePrewarmFrame = nil
	}
	hub.enqueueInGameFrameLocked(false, raw)
	hub.mu.Unlock()
	return true
}

// HideMayhemInGameOverlay 向所有叠加窗 SSE 订阅者发送局内叠加隐藏或销毁指令。
// destroy=false 仅软隐藏（保留英雄查表缓存以便下轮秒出）；destroy=true 离局清理缓存、取消在途预热并销毁窗口。
func (a *app) HideMayhemInGameOverlay(destroy bool) {
	a.hideMayhemInGameOverlay(destroy, false)
}

// HideMayhemInGameOverlayForceNative 发送强制真隐藏指令（forceNativeHide=true，不销毁英雄查表缓存），
// 用于属性锻造器页等非海克斯页面确保桌面端真正调用 win.hide() 而非仅透明软隐藏。
func (a *app) HideMayhemInGameOverlayForceNative() {
	a.hideMayhemInGameOverlay(false, true)
}

func (a *app) hideMayhemInGameOverlay(destroy bool, forceNativeHide bool) {
	if a == nil {
		return
	}
	hub := a.existingMayhemOverlayHub()
	if hub == nil {
		return
	}
	hub.mu.Lock()
	emitEnabled := hub.inGameOverlayEmit
	wasVisible := hub.cache.inGameVisible || len(hub.cache.lastInGameFrame) > 0
	wasPrewarmed := hub.inGamePrewarmSent || hub.inGamePrewarmKey != ""
	var warmCancel context.CancelFunc
	if destroy {
		warmCancel, _ = hub.clearInGameRuntimeStateLocked()
	} else {
		hub.cache.inGameVisible = false
		hub.lastInGameUpdate = nil
		hub.inGameFrameVersion++
		hub.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
		if hub.inGameCurrentRound.valid && (!forceNativeHide || wasVisible) {
			hub.inGameCurrentRound.softHidden = true
		}
	}
	// 在同一把锁内提交快照和排队，避免并发的旧帧在隐藏指令之后入队。
	if destroy && (wasVisible || wasPrewarmed || emitEnabled) {
		hub.enqueueInGameFrameLocked(true, nil)
	} else if forceNativeHide && emitEnabled && (wasVisible || wasPrewarmed || len(hub.subscribers) > 0) {
		hub.enqueueInGameFrameLocked(false, marshalMayhemOverlayHideWithForce(mayhemOverlayTargetInGame, false, true))
	} else if wasVisible {
		hub.enqueueInGameFrameLocked(false, marshalMayhemOverlayHide(mayhemOverlayTargetInGame, false))
	}
	hub.mu.Unlock()
	if warmCancel != nil {
		warmCancel()
	}
}

func (h *mayhemOverlayHub) enqueueInGameFrameLocked(destroy bool, raw []byte) {
	for sub := range h.subscribers {
		sub.enqueue(mayhemOverlayTargetInGame, destroy, raw)
	}
}

func (h *mayhemOverlayHub) enqueueInGamePrewarmLocked(raw []byte) bool {
	enqueued := false
	for sub := range h.subscribers {
		if sub.enqueueInGamePrewarm(raw) {
			enqueued = true
		}
	}
	return enqueued
}

// mayhemOverlayFallbackChampionID 从主后端已有内存数据源（hub 缓存 / champLite / flowSession）补齐英雄 ID，零网络 IO。
func (a *app) mayhemOverlayFallbackChampionID(hub *mayhemOverlayHub) int {
	if a == nil {
		return 0
	}
	var cachedFlow lcuGameflowSession
	hasFlow := false
	if hub != nil {
		hub.mu.Lock()
		if hub.cache.hasLite {
			if id := mayhemOverlaySelfChampionID(hub.cache.lite); id > 0 {
				hub.mu.Unlock()
				return id
			}
		}
		if hub.cache.flowChecked {
			cachedFlow = hub.cache.flowSession
			hasFlow = true
		}
		hub.mu.Unlock()
	}

	a.champLite.mu.Lock()
	if id := mayhemOverlaySelfChampionID(a.champLite.latest); id > 0 {
		a.champLite.mu.Unlock()
		return id
	}
	a.champLite.mu.Unlock()

	if hasFlow {
		a.mu.RLock()
		puuid := strings.TrimSpace(a.summoner.PUUID)
		a.mu.RUnlock()
		if puuid != "" {
			for _, team := range [][]lcuLivePlayer{cachedFlow.GameData.TeamOne, cachedFlow.GameData.TeamTwo} {
				for _, player := range team {
					if !strings.EqualFold(strings.TrimSpace(player.PUUID), puuid) {
						continue
					}
					if player.ChampionID > 0 {
						return int(player.ChampionID)
					}
					if player.ChampionPickIntent > 0 {
						return int(player.ChampionPickIntent)
					}
				}
			}
		}
	}
	return 0
}

// mayhemOverlayFallbackPatch 从主后端已有内存数据源（选人洞察缓存 / 客户端版本缓存）补齐版本号，零网络 IO。
func (a *app) mayhemOverlayFallbackPatch(hub *mayhemOverlayHub) string {
	if a == nil {
		return ""
	}
	if hub != nil {
		hub.mu.Lock()
		if hub.cache.hasInsight {
			if patch := strings.TrimSpace(hub.cache.insight.Patch); patch != "" {
				hub.mu.Unlock()
				return patch
			}
		}
		hub.mu.Unlock()
	}

	a.mu.RLock()
	client := a.lcu
	assetVer := strings.TrimSpace(a.assetClientVersion)
	a.mu.RUnlock()
	if client != nil {
		if patch := strings.TrimSpace(client.cachedGameVersion()); patch != "" {
			return patch
		}
	}
	return assetVer
}

// adaptMayhemInGameStateUpdate 将 T11 监管器产出的 MayhemInGameStateUpdate 转换为 SSE in-game 消息，
// 当事件缺少 ChampionID 或 Patch 时，自动从 T13/主后端已有内存数据源补齐。
func (a *app) adaptMayhemInGameStateUpdate(frame mayhemInGameFrame) MayhemOverlayInGameMessage {
	update := frame.update
	ev := update.State
	hub := a.existingMayhemOverlayHub()
	championID := update.ChampionID
	if championID <= 0 {
		championID = a.mayhemOverlayFallbackChampionID(hub)
	}
	patch := strings.TrimSpace(update.Patch)
	if patch == "" {
		patch = a.mayhemOverlayFallbackPatch(hub)
	}

	var gameRect *MayhemWindowRect
	if ev.GameRect.W > 0 && ev.GameRect.H > 0 {
		rect := MayhemWindowRect{
			X: ev.GameRect.X,
			Y: ev.GameRect.Y,
			W: ev.GameRect.W,
			H: ev.GameRect.H,
		}
		gameRect = &rect
	}

	cards := make([]MayhemOverlayInGameCard, 0, len(ev.Slots))
	for _, slot := range ev.Slots {
		cards = append(cards, MayhemOverlayInGameCard{
			Slot:      slot.Slot,
			Status:    slot.Status,
			AugmentID: slot.AugmentID,
		})
	}

	var igSettings MayhemOverlayInGameSettings
	if update.Settings.AugmentCards || update.Settings.RecommendBadge || update.Settings.StyleFitHint {
		igSettings = MayhemOverlayInGameSettings{
			RecommendBadge: update.Settings.RecommendBadge,
			StyleFitHint:   update.Settings.StyleFitHint,
		}
	} else {
		settings := a.mayhemAssistSettings()
		igSettings = MayhemOverlayInGameSettings{
			RecommendBadge: settings.Effective("recommendBadge"),
			StyleFitHint:   settings.Effective("styleFitHint"),
		}
	}

	// 仅在内部开关已开启（overlayEmit=true）时查询英雄分轮次海克斯与流派缓存并富化卡片，开关关闭保持零请求。
	var clientRectDip *MayhemWindowRect
	// 优先沿用识别器或监管器已采集的 dpiScale 与 foreground，缺失时再回退同步探窗补齐。
	var dpiScale float64
	if validMayhemDPIScale(ev.DPIScale) {
		dpiScale = ev.DPIScale
	} else if validMayhemDPIScale(update.DPIScale) {
		dpiScale = update.DPIScale
	}
	foreground := cloneMayhemBoolPtr(ev.Foreground)
	if foreground == nil {
		foreground = cloneMayhemBoolPtr(update.Foreground)
	}
	var statsReady, stylesReady bool
	var heroCacheHit bool
	var stateToSSEMsPtr *int64
	var heroCacheHitPtr *bool
	effectiveRound := ev.Round
	displayRound := effectiveRound
	effectiveCardCount := ev.CardCount
	if effectiveCardCount <= 0 {
		effectiveCardCount = len(cards)
	}
	if hub != nil {
		curSortedIDs, allSlotsReady := normalizeMayhemSlotIDs(cards, effectiveCardCount)
		curSlotIDs := extractMayhemSlotIDs(cards, effectiveCardCount)
		hub.mu.Lock()
		emitEnabled := hub.isCurrentInGameFrameLocked(frame)
		probeGameFn := hub.probeGameWindow
		effectiveGameIDHash := strings.TrimSpace(update.GameIDHash)
		if effectiveGameIDHash == "" {
			effectiveGameIDHash = hub.inGameGameIDHash
		}
		if emitEnabled {
			heroCacheHit = championID > 0 && hub.inGameHeroCache[championID] != nil
			playerLevel := ev.PlayerLevel
			if playerLevel <= 0 {
				playerLevel = update.PlayerLevel
			}
			hasLoading := false
			for _, c := range cards {
				if c.Status == MayhemSlotStatusLoading {
					hasLoading = true
					break
				}
			}
			effectiveRound = hub.resolveInGameEffectiveRoundLocked(
				effectiveGameIDHash,
				championID,
				effectiveCardCount,
				ev.Round,
				curSlotIDs,
				curSortedIDs,
				allSlotsReady,
				hasLoading,
				playerLevel,
			)
			displayRound = effectiveRound
		}
		nowFn := hub.inGameWarmNow
		if nowFn == nil {
			nowFn = time.Now
		}
		probeCache := hub.inGameWindowProbeCache
		hub.mu.Unlock()
		if emitEnabled {
			hero, stylesEpoch, frozenPatch := hub.resolveInGameHeroData(championID, frame)
			computePatch := strings.TrimSpace(frozenPatch)
			if computePatch == "" && hero != nil {
				computePatch = strings.TrimSpace(hero.Patch)
			}
			if computePatch == "" {
				computePatch = patch
			}
			if patch == "" && computePatch != "" {
				patch = computePatch
			}

			var recResult mayhemInGameRecommendationResult
			cacheHit := false
			cacheKey, cacheable := buildMayhemInGameRecommendCacheKey(
				effectiveGameIDHash,
				championID,
				computePatch,
				effectiveRound,
				effectiveCardCount,
				frame.dataVersion,
				igSettings,
				stylesEpoch,
				allSlotsReady,
				curSortedIDs,
			)
			if hero != nil && cacheable {
				hub.mu.Lock()
				if hub.isCurrentInGameFrameLocked(frame) {
					recResult, cacheHit = hub.lookupInGameRecommendCacheLocked(cacheKey)
				}
				hub.mu.Unlock()
			}
			if !cacheHit {
				recResult = computeMayhemInGameRecommendation(mayhemInGameRecommendInput{
					ChampionID:    championID,
					Patch:         computePatch,
					Round:         effectiveRound,
					CardCount:     effectiveCardCount,
					Settings:      igSettings,
					Hero:          hero,
					SortedIDs:     curSortedIDs,
					AllSlotsReady: allSlotsReady,
				})
			}

			cards = projectMayhemInGameRecommendation(cards, recResult)
			statsReady = recResult.StatsReady
			stylesReady = recResult.StylesReady
			if recResult.UsedAllTable || effectiveRound < 1 || effectiveRound > 4 {
				// 实际退回查询全轮 hero.All 或有效轮次不在 1..4 内时下发 Round=0，
				// 使前端显示「总胜率」「总排名」；内部追踪器仍保留真实轮次 effectiveRound。
				displayRound = 0
			}
			if patch == "" && recResult.Patch != "" {
				patch = recResult.Patch
			}

			hub.mu.Lock()
			if hub.isCurrentInGameFrameLocked(frame) {
				if !cacheHit && hero != nil && cacheable {
					hub.storeInGameRecommendCacheLocked(cacheKey, recResult)
				}
				hub.upsertInGameCurrentRoundLocked(
					effectiveGameIDHash,
					championID,
					effectiveCardCount,
					effectiveRound,
					ev.Trigger,
					curSlotIDs,
					curSortedIDs,
					allSlotsReady,
				)
			}
			hub.mu.Unlock()

			// 当上游（识别器/监管器）已同时透传有效 dpiScale 与 foreground 时直接复用、跳过同步探窗；
			// 任一字段缺失时才回退短 TTL 有效前台游戏窗口探测缓存，保持老路径与降级能力完全兼容。
			if dpiScale <= 0 || foreground == nil {
				var gameWin MayhemGameWindow
				var winOK bool
				now := nowFn()
				if probeCache.valid && probeCache.gameRect == ev.GameRect && !now.Before(probeCache.probedAt) && now.Sub(probeCache.probedAt) < mayhemInGameWindowProbeCacheTTL {
					gameWin = probeCache.window
					winOK = true
				} else {
					if probeGameFn == nil {
						probeGameFn = ProbeLeagueGameWindow
					}
					if probed, ok := probeGameFn(); ok && probed.Found {
						gameWin = probed
						winOK = true
						cacheable := probed.Visible && !probed.Minimized && probed.Foreground &&
							(probed.ClientRect.Valid() || probed.ClientRectDip.Valid())
						hub.mu.Lock()
						if hub.isCurrentInGameFrameLocked(frame) {
							if cacheable {
								hub.inGameWindowProbeCache = mayhemInGameWindowProbeCache{
									valid:    true,
									gameRect: ev.GameRect,
									probedAt: nowFn(),
									window:   probed,
								}
							} else {
								hub.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
							}
						}
						hub.mu.Unlock()
					} else {
						hub.mu.Lock()
						if hub.isCurrentInGameFrameLocked(frame) {
							hub.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
						}
						hub.mu.Unlock()
					}
				}
				if winOK && gameWin.Found {
					if dpiScale <= 0 && validMayhemDPIScale(gameWin.ScaleFactor) {
						dpiScale = gameWin.ScaleFactor
					}
					if gameWin.ClientRectDip.Valid() && (gameRect == nil || (gameWin.ClientRect.W == gameRect.W && gameWin.ClientRect.H == gameRect.H)) {
						dip := gameWin.ClientRectDip
						clientRectDip = &dip
					} else if gameRect != nil && dpiScale > 0 {
						scaled := MayhemPhysicalToDIPRect(ev.GameRect, dpiScale)
						dip := MayhemWindowRect{X: scaled.X, Y: scaled.Y, W: scaled.W, H: scaled.H}
						if dip.Valid() {
							clientRectDip = &dip
						}
					}
					if foreground == nil {
						fg := gameWin.Visible && !gameWin.Minimized && gameWin.Foreground
						foreground = &fg
					}
				}
			} else if gameRect != nil && dpiScale > 0 {
				scaled := MayhemPhysicalToDIPRect(ev.GameRect, dpiScale)
				dip := MayhemWindowRect{X: scaled.X, Y: scaled.Y, W: scaled.W, H: scaled.H}
				if dip.Valid() {
					clientRectDip = &dip
				}
			}
			if ev.Trigger == MayhemTriggerAppear {
				elapsed := int64(0)
				if !frame.receivedAt.IsZero() {
					if d := nowFn().Sub(frame.receivedAt).Milliseconds(); d > 0 {
						elapsed = d
					}
				}
				stateToSSEMsPtr = &elapsed
				hitCopy := heroCacheHit
				heroCacheHitPtr = &hitCopy
			}
		}
	}

	return MayhemOverlayInGameMessage{
		Type:          mayhemOverlayTargetInGame,
		Visible:       true,
		Foreground:    foreground,
		GameRect:      gameRect,
		ClientRectDip: clientRectDip,
		DPIScale:      dpiScale,
		ChampionID:    championID,
		ChampionIcon:  mayhemOverlayChampionIconURL(championID),
		Patch:         patch,
		Round:         displayRound,
		Rarity:        ev.Rarity,
		CardCount:     ev.CardCount,
		StatsReady:    statsReady,
		StylesReady:   stylesReady,
		Settings:      igSettings,
		Cards:         cards,
		StateToSSEMs:  stateToSSEMsPtr,
		HeroCacheHit:  heroCacheHitPtr,
	}
}

// HandleMayhemRecognizerInGameState 适配 T11 监管器回调签名 MayhemInGameStateHandler。
func (a *app) HandleMayhemRecognizerInGameState(update MayhemInGameStateUpdate) {
	if a == nil {
		return
	}
	hub := a.existingMayhemOverlayHub()
	if hub == nil {
		return
	}
	if !update.State.Visible {
		if update.State.Page == MayhemPageForge || update.State.ForceNativeHide {
			a.HideMayhemInGameOverlayForceNative()
			return
		}
		a.HideMayhemInGameOverlay(false)
		return
	}
	// 先在锁外触发偏好冷读取，随后在锁内复核开关，避免与并发关闭开关竞争导致残留脏状态或无效预热。
	_ = a.mayhemAssistEnabled("augmentCards")
	hub.mu.Lock()
	if !hub.inGameOverlayEmit {
		hub.mu.Unlock()
		return
	}
	if warmCancel, disabled := hub.clearDisabledAugmentCardsLocked(); disabled {
		hub.mu.Unlock()
		if warmCancel != nil {
			warmCancel()
		}
		return
	}
	var prevWarmCancel context.CancelFunc
	if gameIDHash := strings.TrimSpace(update.GameIDHash); gameIDHash != "" {
		if hub.inGameGameIDHash != "" && hub.inGameGameIDHash != gameIDHash {
			// 新一局开始时重置上一局的预热重试计数、临时统计、当前轮次追踪、记忆化缓存与在途预热。
			hub.inGameCurrentRound = mayhemInGameRoundTracker{}
			prevWarmCancel, _ = hub.invalidateInGameDataLocked()
		}
		hub.inGameGameIDHash = gameIDHash
	}
	if update.State.Trigger == MayhemTriggerAppear {
		// appear 首帧清掉探窗缓存，确保每次展开重新核验真实前台状态；随后同轮预热补推/重推可复用该首帧写入的有效前台缓存。
		hub.inGameWindowProbeCache = mayhemInGameWindowProbeCache{}
	}
	update.State.Slots = append([]MayhemRecognizerSlotState(nil), update.State.Slots...)
	hub.lastInGameUpdate = &update
	frame := hub.nextInGameFrameLocked()
	if hub.inGameWarmNow != nil {
		frame.receivedAt = hub.inGameWarmNow()
	} else {
		frame.receivedAt = time.Now()
	}
	hub.mu.Unlock()
	if prevWarmCancel != nil {
		prevWarmCancel()
	}
	hub.renderInGameFrame(frame)
}

func (h *mayhemOverlayHub) nextInGameFrameLocked() mayhemInGameFrame {
	if !h.inGameOverlayEmit || h.lastInGameUpdate == nil {
		return mayhemInGameFrame{}
	}
	h.inGameFrameVersion++
	return mayhemInGameFrame{
		update:      h.lastInGameUpdate,
		version:     h.inGameFrameVersion,
		dataVersion: h.inGameDataVersion,
	}
}

func (h *mayhemOverlayHub) isCurrentInGameFrameLocked(frame mayhemInGameFrame) bool {
	return h.inGameOverlayEmit && frame.version == h.inGameFrameVersion && frame.dataVersion == h.inGameDataVersion
}

func (h *mayhemOverlayHub) renderInGameFrame(frame mayhemInGameFrame) {
	if frame.update != nil {
		msg := h.app.adaptMayhemInGameStateUpdate(frame)
		h.publishInGameFrame(msg, &frame)
	}
}

// handleMayhemOverlayStream 处理 GET /api/mayhem/overlay-stream（SSE，经 a.authorized 鉴权）。
func (a *app) handleMayhemOverlayStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeMayhemJSONError(w, http.StatusMethodNotAllowed, "methodNotAllowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeMayhemJSONError(w, http.StatusInternalServerError, "streamingUnavailable")
		return
	}

	hub := a.mayhemOverlayHub()
	sub, initialFrames, heartbeatInterval, wasEmpty, accepted := hub.subscribe()
	if !accepted {
		writeMayhemJSONError(w, http.StatusTooManyRequests, "tooManyConnections")
		return
	}
	defer hub.unsubscribe(sub)

	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if _, err := fmt.Fprint(w, "data: ready\n\n"); err != nil {
		return
	}
	for _, frame := range initialFrames {
		if err := writeMayhemOverlaySSEFrame(w, frame); err != nil {
			return
		}
	}
	flusher.Flush()

	// 从 0 订阅者恢复连接时必须强制按当前对局阶段重新取数，避免复用断连前滞留缓存；
	// 若无订阅者期间缓存了待补发 ChampSelect 状态且 subscribe 已触发补发，则不覆盖此次同步。
	if !hub.consumePendingSyncTriggered() {
		hub.triggerSync(wasEmpty)
	}

	if heartbeatInterval <= 0 {
		heartbeatInterval = mayhemOverlayDefaultHeartbeatInterval
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.notify:
			for _, frame := range sub.drain() {
				if err := writeMayhemOverlaySSEFrame(w, frame); err != nil {
					return
				}
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\nevent: heartbeat\ndata: ready\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeMayhemOverlaySSEFrame(w http.ResponseWriter, payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "data: %s\n\n", payload)
	return err
}

func (h *mayhemOverlayHub) subscribe() (*mayhemOverlaySubscriber, [][]byte, time.Duration, bool, bool) {
	// 锁外预热偏好缓存，避免持 h.mu 期间触发磁盘冷读取；拿锁后再次复核消除与并发关开关的极窄竞态窗口。
	if h.app != nil {
		_ = h.app.mayhemAssistEnabled("augmentCards")
	}
	h.mu.Lock()
	augmentCardsOn := h.app != nil && h.app.mayhemAssistEnabled("augmentCards")
	limit := h.maxSubscribers
	if limit <= 0 {
		limit = mayhemOverlayDefaultMaxSubscribers
	}
	if len(h.subscribers) >= limit {
		h.mu.Unlock()
		return nil, nil, 0, false, false
	}
	sub := newMayhemOverlaySubscriber()
	wasEmpty := len(h.subscribers) == 0
	h.subscribers[sub] = struct{}{}
	heartbeat := h.heartbeatInterval
	var initial [][]byte
	// 仅在事件桥接持续运行（已有活跃连接）时直推最新快照；
	// 全部断开后重连（wasEmpty=true）不推过期选人/可见帧，但若进局时尚无连接且已登记待发 prewarm 帧则立即补发一次。
	var triggerPendingSync bool
	if !wasEmpty {
		if h.cache.activeVisible && len(h.cache.lastChampFrame) > 0 {
			initial = append(initial, h.cache.lastChampFrame)
		}
		if h.inGameOverlayEmit {
			if h.cache.inGameVisible && len(h.cache.lastInGameFrame) > 0 {
				initial = append(initial, h.cache.lastInGameFrame)
			} else if augmentCardsOn && h.inGamePrewarmKey != "" && len(h.inGamePrewarmFrame) > 0 {
				initial = append(initial, h.inGamePrewarmFrame)
				h.inGamePrewarmSent = true
			}
		}
	} else {
		if h.inGameOverlayEmit && augmentCardsOn && !h.cache.inGameVisible && h.inGamePrewarmKey != "" && len(h.inGamePrewarmFrame) > 0 {
			initial = append(initial, h.inGamePrewarmFrame)
			h.inGamePrewarmSent = true
		}
		// 消费无订阅者期间缓存的最新 ChampSelect 状态，避免订阅者尚未连接时丢失选人浮层。
		if h.pendingChampSelect {
			h.inChampSelect = true
			if h.pendingFlowGameID > 0 {
				h.cache.expectedGameID = h.pendingFlowGameID
			}
			if h.pendingChampLite != nil {
				h.cache.lite = *h.pendingChampLite
				h.cache.hasLite = true
			}
			h.pendingChampSelect = false
			h.pendingChampLite = nil
			h.pendingFlowGameID = 0
			h.pendingSyncTriggered = true
			triggerPendingSync = true
		}
		h.startEventBridgeLocked()
	}
	h.mu.Unlock()
	if triggerPendingSync {
		h.triggerSync(false)
	}
	return sub, initial, heartbeat, wasEmpty, true
}

func (h *mayhemOverlayHub) consumePendingSyncTriggered() bool {
	h.mu.Lock()
	triggered := h.pendingSyncTriggered
	h.pendingSyncTriggered = false
	h.mu.Unlock()
	return triggered
}

func (h *mayhemOverlayHub) unsubscribe(sub *mayhemOverlaySubscriber) {
	h.mu.Lock()
	delete(h.subscribers, sub)
	empty := len(h.subscribers) == 0
	var bridgeCancel, pollCancel, evalCancel, retryCancel, warmCancel context.CancelFunc
	var bridgeDone, pollDone, evalDone, retryDone, warmDone chan struct{}
	if empty {
		bridgeCancel, bridgeDone = h.bridgeCancel, h.bridgeDone
		h.bridgeCancel, h.bridgeDone = nil, nil
		pollCancel, pollDone = h.pollCancel, h.pollDone
		h.pollCancel, h.pollDone = nil, nil
		evalCancel, evalDone = h.evalCancel, h.evalDone
		h.evalCancel, h.evalDone = nil, nil
		retryCancel, retryDone = h.retryCancel, h.retryDone
		h.retryCancel, h.retryDone = nil, nil
		h.retryAttempts = 0
		h.pendingSyncTriggered = false
		warmCancel, warmDone = h.clearInGameRuntimeStateLocked()
		// 最后一个 SSE 断开停桥时清空选人态标记与全量缓存，并递增 evalSeq 使在途评估立即失效，防止重连闪推过期快照。
		h.evalSeq++
		h.inChampSelect = false
		h.cache = mayhemOverlayChampCache{}
	}
	h.mu.Unlock()

	if warmCancel != nil {
		warmCancel()
	}
	if retryCancel != nil {
		retryCancel()
	}
	if evalCancel != nil {
		evalCancel()
	}
	if pollCancel != nil {
		pollCancel()
	}
	if bridgeCancel != nil {
		bridgeCancel()
	}
	if pollDone != nil {
		<-pollDone
	}
	if bridgeDone != nil {
		<-bridgeDone
	}
	if evalDone != nil {
		<-evalDone
	}
	if retryDone != nil {
		<-retryDone
	}
	if warmDone != nil {
		<-warmDone
	}
}

func (h *mayhemOverlayHub) subscriberCount() int {
	h.mu.Lock()
	n := len(h.subscribers)
	h.mu.Unlock()
	return n
}

func (h *mayhemOverlayHub) broadcastFrame(target string, destroy bool, frame []byte) {
	h.mu.Lock()
	subs := make([]*mayhemOverlaySubscriber, 0, len(h.subscribers))
	for sub := range h.subscribers {
		subs = append(subs, sub)
	}
	h.mu.Unlock()
	for _, sub := range subs {
		sub.enqueue(target, destroy, frame)
	}
}

func (h *mayhemOverlayHub) broadcastHide(target string, destroy bool) {
	if destroy {
		h.broadcastFrame(target, true, nil)
		return
	}
	h.broadcastFrame(target, false, marshalMayhemOverlayHide(target, false))
}

// startEventBridgeLocked 订阅主应用广播事件（champselect-lite / gameflow / mayhem-assist-changed / client-view / mayhem-data-changed），
// 不入侵任何业务核心文件即可实时驱动选人叠加流，在最后一个 SSE 断开时自动反注册退出。
func (h *mayhemOverlayHub) startEventBridgeLocked() {
	if h.bridgeCancel != nil || h.app == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.bridgeCancel = cancel
	h.bridgeDone = done

	events := make(chan string, 32)
	h.app.eventMu.Lock()
	if h.app.eventSubscribers == nil {
		h.app.eventSubscribers = map[chan string]struct{}{}
	}
	h.app.eventSubscribers[events] = struct{}{}
	h.app.eventMu.Unlock()

	go func() {
		// 按 R175 规范为独立事件桥接协程补充 panic 兜底，防止异常拖垮主进程。
		defer h.app.recoverPanic("mayhem_overlay_stream.bridge")
		defer close(done)
		defer func() {
			h.app.eventMu.Lock()
			delete(h.app.eventSubscribers, events)
			h.app.eventMu.Unlock()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case raw := <-events:
				if ctx.Err() != nil {
					return
				}
				h.handleAppEvent(ctx, raw)
			}
		}
	}()
}

// parseMayhemOverlayGameflowEvent 解析广播事件 "gameflow:<phase>" 或 "gameflow:{json}" 中的阶段名与可选 gameId。
// 参照 gameplay_identity.go 与 web/app.js 约定：非法 JSON 或缺失 phase 字段时忽略，绝不误判为离局销毁叠加窗。
func parseMayhemOverlayGameflowEvent(raw string) (string, int64, bool) {
	if !strings.HasPrefix(raw, "gameflow:") {
		return "", 0, false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(raw, "gameflow:"))
	if payload == "" {
		return "", 0, false
	}
	if strings.HasPrefix(payload, "{") {
		var identity gameplayPhaseIdentity
		if err := json.Unmarshal([]byte(payload), &identity); err != nil {
			return "", 0, false
		}
		phase := strings.TrimSpace(identity.Phase)
		if phase == "" {
			return "", 0, false
		}
		return phase, identity.GameID, true
	}
	return payload, 0, true
}

// parseMayhemOverlayGameflowPhase 解析广播事件 "gameflow:<phase>" 或 "gameflow:{json}" 中的阶段名。
func parseMayhemOverlayGameflowPhase(raw string) (string, bool) {
	phase, _, ok := parseMayhemOverlayGameflowEvent(raw)
	return phase, ok
}

func (h *mayhemOverlayHub) now() time.Time {
	h.mu.Lock()
	fn := h.nowFn
	h.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// recordChampSelectDecision 记录选人浮层决策诊断事件，连续相同 reason 在节流窗口内（默认 5s）仅写一次并累计 repeat_count。
func (h *mayhemOverlayHub) recordChampSelectDecision(reason string, gameID int64, queueID int64, win *mayhemChampOverlayWindowFlags) {
	if h == nil || h.app == nil || strings.TrimSpace(reason) == "" {
		return
	}
	h.mu.Lock()
	window := h.diagThrottleWindow
	fn := h.nowFn
	h.mu.Unlock()
	if window <= 0 {
		window = mayhemOverlayDefaultDiagThrottleWindow
	}
	now := time.Now()
	if fn != nil {
		now = fn()
	}

	repeatCount := 1
	prevSuppressed := 0
	h.diagThrottle.mu.Lock()
	if h.diagThrottle.lastReason == reason && !h.diagThrottle.lastAt.IsZero() && now.Sub(h.diagThrottle.lastAt) < window {
		h.diagThrottle.suppressed++
		h.diagThrottle.mu.Unlock()
		return
	}
	if h.diagThrottle.lastReason == reason {
		repeatCount = h.diagThrottle.suppressed + 1
	} else if h.diagThrottle.suppressed > 0 {
		prevSuppressed = h.diagThrottle.suppressed
	}
	h.diagThrottle.lastReason = reason
	h.diagThrottle.lastAt = now
	h.diagThrottle.suppressed = 0
	h.diagThrottle.mu.Unlock()

	ev := map[string]any{
		"event":        "mayhem_champselect_overlay_decision",
		"reason":       reason,
		"game_id_hash": "",
		"queue_id":     queueID,
		"repeat_count": repeatCount,
	}
	if gameID > 0 {
		ev["game_id_hash"] = diagnosticGameIDHash(gameID)
	}
	if prevSuppressed > 0 {
		ev["previous_repeat_count"] = prevSuppressed
	}
	if win != nil {
		ev["window"] = win.toMap()
	}
	h.app.recordDiagnostic(ev)
}

func (h *mayhemOverlayHub) handleAppEvent(ctx context.Context, raw string) {
	if raw == "" || ctx.Err() != nil {
		return
	}
	if strings.HasPrefix(raw, "gameflow:") {
		phase, flowGameID, ok := parseMayhemOverlayGameflowEvent(raw)
		if !ok {
			return
		}
		if phase == "ChampSelect" {
			// 新局进入 ChampSelect 且携带新 gameId 时，立即作废上一局残留的 app.champLite.latest。
			if flowGameID > 0 && h.app != nil {
				h.app.champLite.mu.Lock()
				staleID := h.app.champLite.latest.GameID
				hasLatest := h.app.champLite.latest.Version > 0
				h.app.champLite.mu.Unlock()
				if hasLatest && staleID > 0 && staleID != flowGameID {
					h.app.invalidateChampSelectLiteIfGame(staleID)
				}
			}
			h.mu.Lock()
			if ctx.Err() != nil {
				h.mu.Unlock()
				return
			}
			if len(h.subscribers) == 0 {
				// 无订阅者时缓存最新 ChampSelect 状态，待订阅者连接后立即补发。
				h.pendingChampSelect = true
				if flowGameID > 0 {
					h.pendingFlowGameID = flowGameID
					if h.pendingChampLite != nil && h.pendingChampLite.GameID > 0 && h.pendingChampLite.GameID != flowGameID {
						h.pendingChampLite = nil
					}
				}
				h.mu.Unlock()
				h.recordChampSelectDecision("no_subscribers", flowGameID, 0, nil)
				return
			}
			if flowGameID > 0 && h.cache.expectedGameID != flowGameID {
				h.cache.expectedGameID = flowGameID
				h.retryAttempts = 0
				if h.cache.hasLite && h.cache.lite.GameID > 0 && h.cache.lite.GameID != flowGameID {
					h.cache.hasLite = false
					h.cache.lite = champSelectLite{}
					h.resetChampDataCacheLocked()
				}
			}
			h.inChampSelect = true
			h.mu.Unlock()
			h.triggerSync(false)
			return
		}
		h.leaveChampSelect()
		if !gameplayIdentityPhase(phase) {
			// 对局结束或回到大厅/无对局时作废跨局 champLite，避免第二局选人误读上一局旧快照。
			if h.app != nil {
				h.app.invalidateChampSelectLite()
			}
			h.app.HideMayhemInGameOverlay(true)
		}
		return
	}
	switch raw {
	case "champselect:changed":
		h.triggerSync(false)
		return
	case "resync-required":
		h.triggerSync(true)
		return
	}
	if raw[0] != '{' {
		return
	}
	var head struct {
		Type  string `json:"type"`
		State string `json:"state"`
	}
	if json.Unmarshal([]byte(raw), &head) != nil {
		return
	}
	switch head.Type {
	case "champselect-lite":
		var lite champSelectLite
		if json.Unmarshal([]byte(raw), &lite) != nil {
			return
		}
		h.onChampSelectLite(ctx, lite)
	case "mayhem-assist-changed":
		h.onSettingsChanged()
	case "mayhem-data-changed":
		h.onDataChanged()
	case "client-view":
		if head.State == "no-client" || head.State == "exiting" {
			h.leaveChampSelect()
			if h.app != nil {
				h.app.invalidateChampSelectLite()
			}
		}
		if head.State == "exiting" {
			h.app.HideMayhemInGameOverlay(true)
		}
	}
}

func (h *mayhemOverlayHub) onChampSelectLite(ctx context.Context, lite champSelectLite) {
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return
	}
	if len(h.subscribers) == 0 {
		// 无订阅者时缓存最新选人 lite，供新订阅者连接时补发。
		cp := lite
		h.pendingChampSelect = true
		h.pendingChampLite = &cp
		if lite.GameID > 0 {
			h.pendingFlowGameID = lite.GameID
		}
		h.mu.Unlock()
		h.recordChampSelectDecision("no_subscribers", lite.GameID, 0, nil)
		return
	}
	if h.cache.hasLite && h.cache.lite.GameID != lite.GameID {
		h.resetChampDataCacheLocked()
		h.retryAttempts = 0
	}
	h.cache.lite = lite
	h.cache.hasLite = true
	if lite.GameID > 0 {
		h.cache.expectedGameID = lite.GameID
	}
	h.inChampSelect = true
	h.mu.Unlock()
	h.triggerSync(false)
}

func (h *mayhemOverlayHub) onSettingsChanged() {
	settings := h.app.mayhemAssistSettings()
	rosterOn := settings.Effective("champSelectRoster")
	panelOn := settings.Effective("champSelectPanel")
	if !rosterOn && !panelOn {
		h.hideAndStopChampSelect(true, false)
	} else {
		h.triggerSync(false)
	}
	if !settings.Effective("augmentCards") {
		h.app.HideMayhemInGameOverlay(true)
		return
	}
	// 若局内卡片正处于可见态且子开关（推荐标记/流派契合）发生变化，立即按新设置键重算并补推最新一帧。
	h.mu.Lock()
	if h.inGameOverlayEmit && h.lastInGameUpdate != nil {
		cp := *h.lastInGameUpdate
		cp.Settings = MayhemRecognizerSettings{
			AugmentCards:   true,
			RecommendBadge: settings.Effective("recommendBadge"),
			StyleFitHint:   settings.Effective("styleFitHint"),
		}
		h.lastInGameUpdate = &cp
	}
	frame := h.nextInGameFrameLocked()
	h.mu.Unlock()
	h.renderInGameFrame(frame)
}

func (h *mayhemOverlayHub) onDataChanged() {
	h.mu.Lock()
	h.cache.insightKey = ""
	h.cache.hasInsight = false
	h.cache.stylesChampID = 0
	h.cache.stylesPatch = ""
	h.cache.styles = nil
	h.cache.hasStyles = false
	warmCancel, _ := h.invalidateInGameDataLocked()
	frame := h.nextInGameFrameLocked()
	active := h.inChampSelect
	h.mu.Unlock()
	if warmCancel != nil {
		warmCancel()
	}
	h.renderInGameFrame(frame)
	if active {
		h.triggerSync(true)
	}
}

func (h *mayhemOverlayHub) resetChampDataCacheLocked() {
	h.cache.flowConfirmed = false
	h.cache.flowChecked = false
	h.cache.flowSession = lcuGameflowSession{}
	h.cache.insightKey = ""
	h.cache.insight = MayhemChampSelectInsight{}
	h.cache.hasInsight = false
	h.cache.stylesChampID = 0
	h.cache.stylesPatch = ""
	h.cache.styles = nil
	h.cache.hasStyles = false
	h.cache.dataLoadingSeq = 0
	h.cache.lastChampLoading = false
}

func (h *mayhemOverlayHub) leaveChampSelect() {
	h.mu.Lock()
	wasInChampSelect := h.inChampSelect
	lastGameID := h.cache.gameID
	if lastGameID == 0 && h.cache.hasLite {
		lastGameID = h.cache.lite.GameID
	}
	lastQueueID := h.cache.flowSession.GameData.Queue.ID
	h.inChampSelect = false
	h.pendingChampSelect = false
	h.pendingChampLite = nil
	h.pendingFlowGameID = 0
	h.cache.hasLite = false
	h.cache.lite = champSelectLite{}
	h.cache.expectedGameID = 0
	h.cache.foregroundLostAt = time.Time{}
	h.retryAttempts = 0
	retryCancel := h.retryCancel
	h.retryCancel = nil
	h.resetChampDataCacheLocked()
	h.mu.Unlock()
	if retryCancel != nil {
		retryCancel()
	}
	if wasInChampSelect {
		h.recordChampSelectDecision("left", lastGameID, lastQueueID, nil)
	}
	h.hideAndStopChampSelect(true, wasInChampSelect)
}

func (h *mayhemOverlayHub) invalidateStaleChampSelectLite(staleGameID int64) {
	if h.app != nil {
		h.app.invalidateChampSelectLiteIfGame(staleGameID)
	}
	h.mu.Lock()
	if h.cache.hasLite && (staleGameID == 0 || h.cache.lite.GameID == staleGameID) {
		h.cache.hasLite = false
		h.cache.lite = champSelectLite{}
		h.resetChampDataCacheLocked()
	}
	h.mu.Unlock()
}

// scheduleChampSelectRetry 在 gameflow 仍为 ChampSelect 但 lite 缺失/过期或对局暂未确认时，定期（默认 1s，带上限）重新评估。
func (h *mayhemOverlayHub) scheduleChampSelectRetry(seq uint64) {
	h.mu.Lock()
	if len(h.subscribers) == 0 || !h.inChampSelect || h.evalSeq != seq {
		h.mu.Unlock()
		return
	}
	maxAttempts := h.retryMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = mayhemOverlayDefaultRetryMaxAttempts
	}
	if h.retryAttempts >= maxAttempts {
		h.mu.Unlock()
		return
	}
	interval := h.retryInterval
	if interval <= 0 {
		interval = mayhemOverlayDefaultRetryInterval
	}
	if h.retryCancel != nil {
		h.retryCancel()
	}
	h.retryAttempts++
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.retryCancel = cancel
	h.retryDone = done
	h.mu.Unlock()

	go func() {
		defer h.app.recoverPanic("mayhem_overlay_stream.retry_champ_select")
		defer func() {
			cancel()
			h.mu.Lock()
			if h.retryDone == done {
				h.retryCancel = nil
				h.retryDone = nil
			}
			h.mu.Unlock()
			close(done)
		}()
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			h.mu.Lock()
			stillValid := len(h.subscribers) > 0 && h.inChampSelect && h.evalSeq == seq
			h.mu.Unlock()
			if stillValid {
				h.triggerSync(true)
			}
		}
	}()
}

func (h *mayhemOverlayHub) hideAndStopChampSelect(destroy bool, forceBroadcast bool) {
	h.mu.Lock()
	pollCancel, pollDone := h.pollCancel, h.pollDone
	h.pollCancel, h.pollDone = nil, nil
	h.pollWake = nil
	if destroy {
		h.evalSeq++
		h.cache.dataLoadingSeq = 0
		if h.evalCancel != nil {
			h.evalCancel()
			h.evalCancel = nil
		}
	}
	hadOverlay := forceBroadcast || h.cache.activeVisible || len(h.cache.lastChampFrame) > 0
	h.cache.activeVisible = false
	h.cache.lastChampLoading = false
	h.cache.foregroundLostAt = time.Time{}
	var hideFrame []byte
	if destroy {
		h.cache.lastChampFrame = nil
	} else if hadOverlay {
		hideFrame = marshalMayhemOverlayHide(mayhemOverlayTargetChampSelect, false)
		h.cache.lastChampFrame = hideFrame
	}
	// 先在锁内立即向所有订阅者入队 hide 帧，再停止轮询协程，确保阶段离开选人时零等待立即撤下。
	if hadOverlay {
		for sub := range h.subscribers {
			if destroy {
				sub.enqueue(mayhemOverlayTargetChampSelect, true, nil)
			} else {
				sub.enqueue(mayhemOverlayTargetChampSelect, false, hideFrame)
			}
		}
	}
	h.mu.Unlock()

	if pollCancel != nil {
		pollCancel()
	}
	if pollDone != nil {
		<-pollDone
	}
}

// currentWindowPollIntervalLocked 根据浮层当前是否已显示返回对应的轮询间隔（已显示约 50ms，未显示维持 150ms）。
func (h *mayhemOverlayHub) currentWindowPollIntervalLocked() time.Duration {
	idleInterval := h.pollInterval
	if idleInterval <= 0 {
		idleInterval = mayhemOverlayDefaultPollInterval
	}
	if !h.cache.activeVisible {
		return idleInterval
	}
	visibleInterval := h.visiblePollInterval
	if visibleInterval <= 0 {
		visibleInterval = mayhemOverlayDefaultVisiblePollInterval
		// 若单测将 pollInterval 设得比默认 50ms 更短且未单独设 visiblePollInterval，可见时沿用更短间隔不减速。
		if idleInterval < visibleInterval {
			return idleInterval
		}
	}
	return visibleInterval
}

func (h *mayhemOverlayHub) currentWindowPollInterval() time.Duration {
	h.mu.Lock()
	d := h.currentWindowPollIntervalLocked()
	h.mu.Unlock()
	return d
}

// notifyWindowPollerLocked 在浮层显隐状态变化时非阻塞唤醒轮询协程，立即切换 50ms/150ms 轮询间隔。
func (h *mayhemOverlayHub) notifyWindowPollerLocked() {
	if h.pollWake == nil {
		return
	}
	select {
	case h.pollWake <- struct{}{}:
	default:
	}
}

func (h *mayhemOverlayHub) ensureWindowPoller() {
	h.mu.Lock()
	if len(h.subscribers) == 0 || !h.inChampSelect || h.pollCancel != nil {
		h.mu.Unlock()
		return
	}
	initialInterval := h.currentWindowPollIntervalLocked()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	wake := make(chan struct{}, 1)
	h.pollCancel = cancel
	h.pollDone = done
	h.pollWake = wake
	h.mu.Unlock()

	go func() {
		// 按 R175 规范为独立窗口轮询协程补充 panic 兜底，防止异常拖垮主进程。
		defer h.app.recoverPanic("mayhem_overlay_stream.window_poll")
		defer func() {
			h.mu.Lock()
			if h.pollDone == done {
				h.pollCancel = nil
				h.pollDone = nil
				h.pollWake = nil
			}
			h.mu.Unlock()
			close(done)
		}()
		curInterval := initialInterval
		ticker := time.NewTicker(curInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				if next := h.currentWindowPollInterval(); next != curInterval {
					ticker.Reset(next)
					curInterval = next
				}
			case <-ticker.C:
				if !h.pollWindowTick() {
					return
				}
				if next := h.currentWindowPollInterval(); next != curInterval {
					ticker.Reset(next)
					curInterval = next
				}
			}
		}
	}()
}

// triggerSync 启动单飞（最新态覆盖）异步选人评估，避免连续事件重排或堆积 goroutine。
func (h *mayhemOverlayHub) triggerSync(forceRefresh bool) {
	h.mu.Lock()
	if len(h.subscribers) == 0 {
		expectedGameID := h.pendingFlowGameID
		h.mu.Unlock()
		h.recordChampSelectDecision("no_subscribers", expectedGameID, 0, nil)
		return
	}
	h.evalSeq++
	seq := h.evalSeq
	// 新一轮评估启动即作废旧序号的骨架加载态，避免旧轮次被抢占后滞留 loading。
	h.cache.dataLoadingSeq = 0
	if h.evalCancel != nil {
		h.evalCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{})
	h.evalCancel = cancel
	h.evalDone = done
	h.mu.Unlock()

	go func() {
		// 按 R175 规范为独立选人评估协程补充 panic 兜底，防止异常拖垮主进程。
		defer h.app.recoverPanic("mayhem_overlay_stream.eval_champ_select")
		defer func() {
			cancel()
			h.mu.Lock()
			if h.evalDone == done {
				h.evalCancel = nil
				h.evalDone = nil
			}
			h.mu.Unlock()
			close(done)
		}()
		h.evaluateChampSelect(ctx, seq, forceRefresh)
	}()
}

func (h *mayhemOverlayHub) isCurrentEval(seq uint64) bool {
	h.mu.Lock()
	ok := h.evalSeq == seq && len(h.subscribers) > 0
	h.mu.Unlock()
	return ok
}

// evaluateChampSelect 校验阶段、开关、海斗模式并复用 W2 选人数据组装最新叠加快照。
func (h *mayhemOverlayHub) evaluateChampSelect(ctx context.Context, seq uint64, forceRefresh bool) {
	completed := false
	defer func() {
		// 无论从入口、任意提前返回（如 phase 为空、!hasLite、confirmMayhemMatch 瞬时失败）还是中途取消退出，
		// 只要当前序号仍有效或仍持有 dataLoadingSeq，都必须清零；若屏幕仍停留在上一轮推送的骨架帧，立即补推非 loading 帧撤除骨架。
		h.mu.Lock()
		if h.cache.dataLoadingSeq == seq || h.evalSeq == seq {
			h.cache.dataLoadingSeq = 0
		}
		needFlushSkeleton := !completed && h.evalSeq == seq && h.cache.activeVisible && h.cache.lastChampLoading &&
			len(h.subscribers) > 0 && h.inChampSelect && h.cache.hasLite && h.cache.flowConfirmed
		h.mu.Unlock()
		if needFlushSkeleton {
			h.publishChampSelectWithWindowProbe(seq)
		}
	}()

	// 入口处复核当前序号并复位可能残留的 dataLoadingSeq，避免被抢占轮次遗留骨架状态。
	h.mu.Lock()
	entryCurrent := h.evalSeq == seq && len(h.subscribers) > 0
	if entryCurrent {
		h.cache.dataLoadingSeq = 0
	}
	h.mu.Unlock()
	if !entryCurrent || ctx.Err() != nil {
		return
	}
	settings := h.app.mayhemAssistSettings()
	rosterOn := settings.Effective("champSelectRoster")
	panelOn := settings.Effective("champSelectPanel")
	if !rosterOn && !panelOn {
		h.mu.Lock()
		needBroadcast := h.cache.activeVisible || len(h.cache.lastChampFrame) > 0
		h.cache.activeVisible = false
		h.cache.dataLoadingSeq = 0
		h.cache.lastChampLoading = false
		h.cache.lastChampFrame = nil
		h.mu.Unlock()
		if needBroadcast {
			h.broadcastHide(mayhemOverlayTargetChampSelect, true)
		}
		return
	}

	client, _, err := h.app.gameplayClient()
	if err != nil || client == nil {
		h.recordChampSelectDecision("not_champselect", 0, 0, nil)
		h.leaveChampSelect()
		return
	}

	// 读取并校验阶段：优先读取 gameplayFlow 缓存，未知或强制同步时只读查 LCU gameflow-phase。
	phase := h.currentPhaseForClient(ctx, client, forceRefresh)
	if !h.isCurrentEval(seq) {
		return
	}
	if phase != "ChampSelect" {
		if phase != "" {
			h.recordChampSelectDecision("not_champselect", 0, 0, nil)
			h.leaveChampSelect()
		}
		// phase 为空提前返回时由顶部 defer 清零 dataLoadingSeq，并在必要时刷新撤除滞留骨架帧。
		return
	}

	h.mu.Lock()
	expectedGameID := h.cache.expectedGameID
	h.inChampSelect = true
	h.mu.Unlock()

	// 获取当前选人态 lite：优先使用事件缓存，其次读 a.champLite（校验 gameId 一致），最后只读 GET /lol-champ-select/v1/session。
	lite, hasLite, sessionQueueID := h.resolveChampSelectLite(ctx, client, forceRefresh, expectedGameID)
	if !h.isCurrentEval(seq) {
		return
	}
	if !hasLite {
		h.recordChampSelectDecision("no_lite", expectedGameID, sessionQueueID, nil)
		h.scheduleChampSelectRetry(seq)
		// !hasLite 提前返回时由顶部 defer 清零 dataLoadingSeq，并在必要时刷新撤除滞留骨架帧。
		return
	}

	// 严格核对当前对局为海克斯大乱斗（复用 mayhem_item_sets.go 的 isConfirmedMayhemAutoMatch，排除经典版）。
	res := h.confirmMayhemMatch(ctx, seq, client, lite.GameID, sessionQueueID, forceRefresh)
	if !h.isCurrentEval(seq) {
		return
	}
	// 遇到 gameId 不一致（典型为跨局残留旧 lite）：不直接 leave，先作废旧 lite 并用 forceRefresh 重新读取 champ-select session 重试。
	if res.ok && res.gameIDMismatch {
		h.recordChampSelectDecision("stale_lite", lite.GameID, res.queueID, nil)
		h.invalidateStaleChampSelectLite(lite.GameID)
		if !forceRefresh {
			refreshedLite, refreshedHasLite, refreshedQueueID := h.resolveChampSelectLite(ctx, client, true, res.flowGameID)
			if !h.isCurrentEval(seq) {
				return
			}
			if !refreshedHasLite {
				h.recordChampSelectDecision("no_lite", res.flowGameID, res.queueID, nil)
				if res.flowPhase != "" && res.flowPhase != "ChampSelect" {
					h.leaveChampSelect()
				} else {
					h.scheduleChampSelectRetry(seq)
				}
				return
			}
			lite, sessionQueueID = refreshedLite, refreshedQueueID
			res = h.confirmMayhemMatch(ctx, seq, client, lite.GameID, sessionQueueID, true)
			if !h.isCurrentEval(seq) {
				return
			}
		}
	}
	if !res.ok {
		h.recordChampSelectDecision("unconfirmed", lite.GameID, res.queueID, nil)
		h.scheduleChampSelectRetry(seq)
		// 瞬时校验失败提前返回时由顶部 defer 清零 dataLoadingSeq，并在必要时刷新撤除滞留骨架帧。
		return
	}
	if res.gameIDMismatch {
		// 强制刷新后仍然 gameId 不一致：仅当 gameflow 确实不在 ChampSelect 时才 leave，否则定期重试等待 LCU 同步。
		h.recordChampSelectDecision("stale_lite", lite.GameID, res.queueID, nil)
		if res.flowPhase != "" && res.flowPhase != "ChampSelect" {
			h.leaveChampSelect()
		} else {
			h.scheduleChampSelectRetry(seq)
		}
		return
	}
	if !res.confirmed {
		if res.flowPhase != "" && res.flowPhase != "ChampSelect" {
			h.recordChampSelectDecision("not_champselect", res.flowGameID, res.queueID, nil)
			h.leaveChampSelect()
			return
		}
		h.recordChampSelectDecision("unconfirmed", lite.GameID, res.queueID, nil)
		if res.queueID == 0 && !res.hasFlowMode {
			// gameflow 刚切到 ChampSelect 且队列/模式信息尚未填充，定期重新评估。
			h.scheduleChampSelectRetry(seq)
		} else {
			// 明确确认非海斗模式（如 450 普通大乱斗），隐藏浮层并停止选人轮询。
			h.hideAndStopChampSelect(true, false)
		}
		return
	}

	h.mu.Lock()
	if h.evalSeq != seq || len(h.subscribers) == 0 {
		h.mu.Unlock()
		return
	}
	retryCancel := h.retryCancel
	h.retryCancel = nil
	h.retryAttempts = 0
	h.inChampSelect = true
	h.cache.client = client
	h.cache.gameID = lite.GameID
	if lite.GameID > 0 {
		h.cache.expectedGameID = lite.GameID
	}
	h.cache.lite = lite
	h.cache.hasLite = true
	h.mu.Unlock()
	if retryCancel != nil {
		retryCancel()
	}

	teamCells, selfID, _, candidateIDs, _ := extractMayhemOverlayChampContext(lite)

	teamIDs := make([]int, 0, mayhemOverlayMaxTeamItems)
	teamSeen := map[int]bool{}
	for _, cell := range teamCells {
		cid := mayhemOverlayCellChampionID(cell)
		if cid > 0 && !teamSeen[cid] && len(teamIDs) < mayhemOverlayMaxTeamItems {
			teamSeen[cid] = true
			teamIDs = append(teamIDs, cid)
		}
	}
	if selfID > 0 && !teamSeen[selfID] && len(teamIDs) < mayhemOverlayMaxTeamItems {
		teamSeen[selfID] = true
		teamIDs = append(teamIDs, selfID)
	}

	// R326 T22：选人阶段与海斗模式确认后立即启动窗口探测并推送骨架首帧（几何先到，洞察与流派随后补全），
	// 不再等待 ARAMKit 洞察与流派数据加载完成。仅当确有数据要加载时才用当前序号标记 dataLoadingSeq，数据到位（或失败）后清零并再推一帧覆盖。
	insightKey := mayhemOverlayInsightKey(teamIDs, selfID, candidateIDs)
	wantInsight := len(teamIDs) > 0 || len(candidateIDs) > 0
	wantStyles := panelOn && selfID > 0
	h.mu.Lock()
	needInsight := wantInsight && (forceRefresh || !h.cache.hasInsight || h.cache.insightKey != insightKey)
	needStyles := wantStyles && (forceRefresh || !h.cache.hasStyles || h.cache.stylesChampID != selfID)
	if h.evalSeq == seq && len(h.subscribers) > 0 {
		if needInsight || needStyles {
			h.cache.dataLoadingSeq = seq
		} else {
			h.cache.dataLoadingSeq = 0
		}
	}
	h.mu.Unlock()
	h.ensureWindowPoller()
	h.publishChampSelectWithWindowProbe(seq)

	// 1. 复用 W2 loadMayhemChampSelectInsight（按 queryKey 缓存，不重复计算）。
	// 全队未选人但已有候选英雄时同样请求（仅候选），让候选胜率与层级照常显示。
	if wantInsight {
		qKey := mayhemOverlayInsightKey(teamIDs, selfID, candidateIDs)
		h.mu.Lock()
		cachedInsight := !forceRefresh && h.cache.hasInsight && h.cache.insightKey == qKey
		h.mu.Unlock()
		if !cachedInsight {
			// 推骨架首帧后、发起洞察请求前复核评估序号，避免订阅者已断开或新评估已取代时仍触发冗余请求。
			if !h.isCurrentEval(seq) {
				return
			}
			loaded, loadErr := h.loadInsight(ctx, teamIDs, selfID, candidateIDs)
			if !h.isCurrentEval(seq) {
				return
			}
			if loadErr == nil {
				h.mu.Lock()
				if h.evalSeq != seq || len(h.subscribers) == 0 {
					h.mu.Unlock()
					return
				}
				h.cache.insightKey = qKey
				h.cache.insight = loaded
				h.cache.hasInsight = true
				h.mu.Unlock()
			}
		}
	}

	// 2. 仅当 champSelectPanel 开启且已确定自己英雄时复用 W2 loadMayhemStyles。
	if panelOn && selfID > 0 {
		h.mu.Lock()
		cachedStyles := !forceRefresh && h.cache.hasStyles && h.cache.stylesChampID == selfID
		h.mu.Unlock()
		if !cachedStyles {
			// 加载流派数据前复核评估序号，避免评估失效后仍发起冗余流派请求。
			if !h.isCurrentEval(seq) {
				return
			}
			loadedStyles, styleErr := h.loadStyles(ctx, selfID)
			if !h.isCurrentEval(seq) {
				return
			}
			if styleErr == nil {
				styles := append([]MayhemStyle(nil), loadedStyles.Styles...)
				if len(styles) > 2 {
					styles = styles[:2]
				}
				h.mu.Lock()
				if h.evalSeq != seq || len(h.subscribers) == 0 {
					h.mu.Unlock()
					return
				}
				h.cache.stylesChampID = selfID
				h.cache.stylesPatch = strings.TrimSpace(loadedStyles.Patch)
				h.cache.styles = styles
				h.cache.hasStyles = true
				h.inGameStylesEpoch++
				h.mu.Unlock()
			}
		}
	}

	// 数据已就绪（或失败）：先清零 dataLoadingSeq 再推最终帧，保证最终帧不再带骨架标记。
	h.mu.Lock()
	if h.cache.dataLoadingSeq == seq || h.evalSeq == seq {
		h.cache.dataLoadingSeq = 0
	}
	h.mu.Unlock()
	h.ensureWindowPoller()
	h.publishChampSelectWithWindowProbe(seq)
	completed = true
}

// pollWindowTick 在轮询协程内执行，严禁内部等待 pollDone；返回 false 表示轮询协程应立即退出。
func (h *mayhemOverlayHub) pollWindowTick() bool {
	h.mu.Lock()
	seq := h.evalSeq
	active := h.inChampSelect && h.cache.hasLite && h.cache.flowConfirmed && len(h.subscribers) > 0
	h.mu.Unlock()
	if !active {
		return false
	}
	settings := h.app.mayhemAssistSettings()
	if !settings.Effective("champSelectRoster") && !settings.Effective("champSelectPanel") {
		h.mu.Lock()
		// 复核订阅者、选人态与 evalSeq，避免断连清缓存后或旧轮次探测覆盖当前状态。
		if len(h.subscribers) == 0 || !h.inChampSelect || h.evalSeq != seq {
			h.mu.Unlock()
			return false
		}
		needBroadcast := h.cache.activeVisible || len(h.cache.lastChampFrame) > 0
		h.cache.activeVisible = false
		h.cache.dataLoadingSeq = 0
		h.cache.lastChampLoading = false
		h.cache.lastChampFrame = nil
		h.mu.Unlock()
		if needBroadcast {
			h.broadcastHide(mayhemOverlayTargetChampSelect, true)
		}
		return false
	}
	h.publishChampSelectWithWindowProbe(seq)
	return true
}

// classifyMayhemChampHideReason 将窗口不可用原因归类为稳定诊断标签。
func classifyMayhemChampHideReason(ok bool, win MayhemClientWindow, rectValid, aspectValid bool, fgOwner string) string {
	switch {
	case !ok || !win.Found:
		return "not_found"
	case win.Minimized:
		return "minimized"
	case !win.Visible:
		return "invisible"
	case !rectValid:
		return "rect_invalid"
	case !aspectValid:
		return "aspect_invalid"
	case fgOwner == MayhemForegroundOwnerNone:
		return "foreground_none_timeout"
	default:
		return "foreground_other"
	}
}

func (h *mayhemOverlayHub) publishChampSelectWithWindowProbe(seq uint64) {
	h.mu.Lock()
	if len(h.subscribers) == 0 || !h.inChampSelect || !h.cache.hasLite || !h.cache.flowConfirmed || h.evalSeq != seq {
		h.mu.Unlock()
		return
	}
	lite := h.cache.lite
	insight := h.cache.insight
	hasInsight := h.cache.hasInsight
	styles := append([]MayhemStyle(nil), h.cache.styles...)
	// 缓存与当前阵容/英雄不匹配（切英雄、换阵容后数据尚未重新加载）时不下发旧数据，改由骨架占位等待新数据。
	_, curSelfID, _, curCandidateIDs, _ := extractMayhemOverlayChampContext(lite)
	if hasInsight && h.cache.insightKey != "" && h.cache.insightKey != mayhemOverlayInsightKey(mayhemOverlayTeamIDsFromLite(lite), curSelfID, curCandidateIDs) {
		hasInsight = false
		insight = MayhemChampSelectInsight{}
	}
	if !h.cache.hasStyles || h.cache.stylesChampID != curSelfID {
		styles = nil
	}
	probeFn := h.probeClientWindow
	// 仅当 dataLoadingSeq 非 0 且精确匹配当前评估序号时才下发 loading，杜绝旧轮次滞留骨架。
	loading := h.cache.dataLoadingSeq != 0 && h.cache.dataLoadingSeq == seq
	h.windowProbeSeq++
	probeSeq := h.windowProbeSeq
	h.mu.Unlock()

	settings := h.app.mayhemAssistSettings()
	rosterOn := settings.Effective("champSelectRoster")
	panelOn := settings.Effective("champSelectPanel")
	if !rosterOn && !panelOn {
		h.mu.Lock()
		if len(h.subscribers) == 0 || !h.inChampSelect || h.evalSeq != seq {
			h.mu.Unlock()
			return
		}
		needBroadcast := h.cache.activeVisible || len(h.cache.lastChampFrame) > 0
		h.cache.activeVisible = false
		h.cache.dataLoadingSeq = 0
		h.cache.lastChampLoading = false
		h.cache.lastChampFrame = nil
		h.notifyWindowPollerLocked()
		h.mu.Unlock()
		if needBroadcast {
			h.broadcastHide(mayhemOverlayTargetChampSelect, true)
		}
		return
	}

	if probeFn == nil {
		probeFn = ProbeLeagueClientWindow
	}
	win, ok := probeFn()
	rectValid := win.ClientRect.Valid()
	aspectValid := rectValid && MayhemClientWindowAspectValid(win.ClientRect)
	fgOwner := normalizeMayhemClientForegroundOwner(win)
	fgUsable := isMayhemClientForegroundUsable(win)
	winFlags := mayhemChampOverlayWindowFlags{
		OK:              ok,
		Found:           win.Found,
		Visible:         win.Visible,
		Minimized:       win.Minimized,
		Foreground:      fgUsable,
		ForegroundOwner: fgOwner,
		RectValid:       rectValid,
		AspectValid:     aspectValid,
	}
	baseUsable := ok && win.Found && win.Visible && !win.Minimized && rectValid && aspectValid
	windowUsable := baseUsable && fgUsable
	if !windowUsable {
		h.mu.Lock()
		// 与 windowUsable==true 分支保持对称守卫：忽略末连接断开、旧 evalSeq 或已被更新探测超越的滞后结果。
		if len(h.subscribers) == 0 || !h.inChampSelect || h.evalSeq != seq || h.windowProbeSeq != probeSeq {
			h.mu.Unlock()
			return
		}
		queueID := h.cache.flowSession.GameData.Queue.ID
		now := time.Now()
		if h.nowFn != nil {
			now = h.nowFn()
		}
		// R331 T14：仅前台句柄为空（切换瞬间）且窗口基础状态有效、浮层已显示时短暂保留（默认最多 200ms）；
		// 保留期间不发 hide 也不刷 decision 日志；客户端最小化/不可见/关闭或前台切至「其他」当次探测立即撤下。
		if baseUsable && fgOwner == MayhemForegroundOwnerNone && h.cache.activeVisible {
			grace := h.foregroundGrace
			if grace <= 0 {
				grace = mayhemOverlayDefaultForegroundGrace
			}
			if h.cache.foregroundLostAt.IsZero() {
				h.cache.foregroundLostAt = now
			}
			if now.Sub(h.cache.foregroundLostAt) < grace {
				h.mu.Unlock()
				return
			}
		}
		wasVisible := h.cache.activeVisible
		var lossToHideMs int64
		if wasVisible && !h.cache.foregroundLostAt.IsZero() {
			if elapsed := now.Sub(h.cache.foregroundLostAt).Milliseconds(); elapsed > 0 {
				lossToHideMs = elapsed
			}
		}
		h.cache.foregroundLostAt = time.Time{}
		h.cache.activeVisible = false
		h.cache.lastChampLoading = false
		hideFrame := marshalMayhemOverlayHide(mayhemOverlayTargetChampSelect, false)
		same := string(h.cache.lastChampFrame) == string(hideFrame)
		if wasVisible || !same {
			h.cache.lastChampFrame = hideFrame
		}
		if wasVisible {
			winFlags.HideReason = classifyMayhemChampHideReason(ok, win, rectValid, aspectValid, fgOwner)
			ms := lossToHideMs
			winFlags.ForegroundLossToHideMs = &ms
			h.notifyWindowPollerLocked()
			for sub := range h.subscribers {
				sub.enqueue(mayhemOverlayTargetChampSelect, false, hideFrame)
			}
		}
		h.mu.Unlock()
		h.recordChampSelectDecision("window_unusable", lite.GameID, queueID, &winFlags)
		return
	}

	msg := buildMayhemOverlayChampSelectMessage(
		lite,
		win,
		MayhemOverlayChampSelectSettings{Roster: rosterOn, Panel: panelOn},
		insight,
		hasInsight,
		styles,
		h.app.isMayhemItemSetWrittenInMemory(lite.GameID, mayhemOverlaySelfChampionID(lite)),
		settings.Effective("autoWriteItemSets"),
	)
	msg.Loading = loading
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}

	h.mu.Lock()
	// 丢弃过期帧：探测与组装期间若已有更新的探测启动，则本帧结果作废，由更新的探测负责推送。
	if len(h.subscribers) == 0 || !h.inChampSelect || h.evalSeq != seq || h.windowProbeSeq != probeSeq {
		h.mu.Unlock()
		return
	}
	h.cache.foregroundLostAt = time.Time{}
	if h.cache.activeVisible && string(h.cache.lastChampFrame) == string(raw) {
		h.mu.Unlock()
		return
	}
	queueID := h.cache.flowSession.GameData.Queue.ID
	wasVisible := h.cache.activeVisible
	h.cache.activeVisible = true
	h.cache.lastChampLoading = loading
	h.cache.lastChampFrame = raw
	if !wasVisible {
		h.notifyWindowPollerLocked()
	}
	// 缓存与订阅队列按同一顺序更新，避免较慢的可见帧覆盖更新的隐藏帧。
	for sub := range h.subscribers {
		sub.enqueue(mayhemOverlayTargetChampSelect, false, raw)
	}
	h.mu.Unlock()
	h.recordChampSelectDecision("published", lite.GameID, queueID, &winFlags)
}

func (h *mayhemOverlayHub) currentPhaseForClient(ctx context.Context, client *LCUClient, forceRefresh bool) string {
	if !forceRefresh {
		h.app.gameplayFlow.mu.Lock()
		cachedClient := h.app.gameplayFlow.client
		cachedPhase := h.app.gameplayFlow.phase
		h.app.gameplayFlow.mu.Unlock()
		if cachedClient == client && strings.TrimSpace(cachedPhase) != "" {
			return strings.TrimSpace(cachedPhase)
		}
	}
	phase, ok := queryMayhemGameflowPhase(ctx, client)
	if ok {
		return phase
	}
	if !forceRefresh {
		h.mu.Lock()
		inCS := h.inChampSelect
		h.mu.Unlock()
		if inCS {
			return "ChampSelect"
		}
	}
	return ""
}

func (h *mayhemOverlayHub) resolveChampSelectLite(ctx context.Context, client *LCUClient, forceRefresh bool, expectedGameID int64) (champSelectLite, bool, int64) {
	if !forceRefresh {
		h.mu.Lock()
		if h.cache.hasLite && (h.cache.client == nil || h.cache.client == client) {
			lite := h.cache.lite
			if expectedGameID > 0 && lite.GameID > 0 && lite.GameID != expectedGameID {
				// 缓存中的 lite 属于上一局，直接作废并回退到 LCU 重新拉取。
				h.cache.hasLite = false
				h.cache.lite = champSelectLite{}
				h.mu.Unlock()
				h.recordChampSelectDecision("stale_lite", lite.GameID, 0, nil)
			} else {
				h.mu.Unlock()
				return lite, true, 0
			}
		} else {
			h.mu.Unlock()
		}

		h.app.champLite.mu.Lock()
		if h.app.champLite.client == client && h.app.champLite.latest.Version > 0 {
			lite := h.app.champLite.latest
			h.app.champLite.mu.Unlock()
			if expectedGameID > 0 && lite.GameID > 0 && lite.GameID != expectedGameID {
				h.app.invalidateChampSelectLiteIfGame(lite.GameID)
				h.recordChampSelectDecision("stale_lite", lite.GameID, 0, nil)
			} else {
				return lite, true, 0
			}
		} else {
			h.app.champLite.mu.Unlock()
		}
	}

	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var session lcuChampSelectSession
	if err := client.RequestJSON(readCtx, http.MethodGet, champSelectAPI+"/session", nil, &session); err != nil {
		return champSelectLite{}, false, 0
	}
	lite := champSelectLiteFromSession(session)
	if session.AllowSubsetChampionPicks {
		if ids, resolved := h.app.readChampSelectSubsetIDsWithStatus(readCtx, client, session); resolved {
			lite.SubsetChampionIDs = ids
			lite.subsetResolved = true
		}
	}
	return lite, true, session.QueueID
}

func (h *mayhemOverlayHub) confirmMayhemMatch(ctx context.Context, seq uint64, client *LCUClient, gameID, csQueueID int64, forceRefresh bool) mayhemMatchConfirmResult {
	h.mu.Lock()
	if !forceRefresh && h.cache.client == client && h.cache.flowChecked && (gameID == 0 || h.cache.gameID == gameID) {
		res := mayhemMatchConfirmResult{
			confirmed:   h.cache.flowConfirmed,
			ok:          true,
			flowPhase:   strings.TrimSpace(h.cache.flowSession.Phase),
			flowGameID:  h.cache.flowSession.GameData.GameID,
			queueID:     h.cache.flowSession.GameData.Queue.ID,
			hasFlowMode: strings.TrimSpace(firstNonEmpty(h.cache.flowSession.GameData.Queue.GameMode, h.cache.flowSession.Map.GameMode)) != "" || h.cache.flowSession.GameData.Queue.MapID > 0 || h.cache.flowSession.Map.ID > 0,
		}
		h.mu.Unlock()
		return res
	}
	h.mu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var flow lcuGameflowSession
	if err := client.RequestJSON(readCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
		return mayhemMatchConfirmResult{ok: false}
	}
	flowPhase := strings.TrimSpace(flow.Phase)
	flowGameID := flow.GameData.GameID
	queueID := flow.GameData.Queue.ID
	if queueID == 0 {
		queueID = csQueueID
	}
	hasFlowMode := strings.TrimSpace(firstNonEmpty(flow.GameData.Queue.GameMode, flow.Map.GameMode)) != "" || flow.GameData.Queue.MapID > 0 || flow.Map.ID > 0
	gameIDMismatch := gameID > 0 && flowGameID > 0 && gameID != flowGameID
	if gameIDMismatch {
		// gameId 失配时不把错误的 flowConfirmed=false 写入缓存，交由上层作废旧 lite 并强制刷新重试。
		return mayhemMatchConfirmResult{
			confirmed:      false,
			ok:             true,
			gameIDMismatch: true,
			flowPhase:      flowPhase,
			flowGameID:     flowGameID,
			queueID:        queueID,
			hasFlowMode:    hasFlowMode,
		}
	}
	csCheck := lcuChampSelectSession{GameID: gameID, QueueID: csQueueID}
	confirmed := mayhemChampSelectMatchesFlow(csCheck, flow) && isConfirmedMayhemAutoMatch(flow, csQueueID)

	h.mu.Lock()
	if h.evalSeq == seq && len(h.subscribers) > 0 && (confirmed || queueID > 0 || hasFlowMode) {
		h.cache.client = client
		h.cache.gameID = gameID
		h.cache.flowSession = flow
		h.cache.flowChecked = true
		h.cache.flowConfirmed = confirmed
	}
	h.mu.Unlock()
	return mayhemMatchConfirmResult{
		confirmed:   confirmed,
		ok:          true,
		flowPhase:   flowPhase,
		flowGameID:  flowGameID,
		queueID:     queueID,
		hasFlowMode: hasFlowMode,
	}
}

func (h *mayhemOverlayHub) loadInsight(ctx context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
	h.mu.Lock()
	fn := h.loadInsightFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, team, self, bench)
	}
	return h.app.championDataProvider().loadMayhemChampSelectInsight(ctx, team, self, bench)
}

func (h *mayhemOverlayHub) loadStyles(ctx context.Context, championID int) (MayhemStylesResult, error) {
	h.mu.Lock()
	fn := h.loadStylesFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, championID)
	}
	result, err := h.app.championDataProvider().loadMayhemStyles(ctx, championID)
	if err != nil {
		return result, err
	}
	// R326 T22：叠加窗与客户端同机，装备图标优先使用 LCU 装备目录里的真实 iconPath，其后才是 ARAMKit / Data Dragon 候选。
	if lcuPaths := h.app.mayhemLCUItemIconPaths(ctx); len(lcuPaths) > 0 {
		result.Styles = enrichMayhemStylesWithLCUIcons(result.Styles, lcuPaths)
		result.Candidates = enrichMayhemStylesWithLCUIcons(result.Candidates, lcuPaths)
	}
	return result, nil
}

// isMayhemItemSetWrittenInMemory 只读查询内存中的自动写入记录，零磁盘 IO。
func (a *app) isMayhemItemSetWrittenInMemory(gameID int64, championID int) bool {
	if a == nil || championID <= 0 {
		return false
	}
	state := a.existingMayhemAutoState()
	if state == nil {
		return false
	}
	_, accountKey := a.currentMayhemAccountKey()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.activeAccountKey != "" && state.activeAccountKey != accountKey {
		return false
	}
	if gameID > 0 {
		composite := mayhemAutoCompositeKey(accountKey, fmt.Sprintf("game:%d", gameID))
		if rec := state.games[composite]; rec != nil && rec.writtenChamps[championID] {
			return true
		}
	}
	if state.activeGameKey != "" {
		composite := mayhemAutoCompositeKey(accountKey, state.activeGameKey)
		if rec := state.games[composite]; rec != nil && rec.writtenChamps[championID] {
			return true
		}
	}
	return false
}

func mayhemOverlayCellChampionID(cell champSelectLiteCell) int {
	if cell.ChampionID > 0 {
		return int(cell.ChampionID)
	}
	if cell.PickIntent > 0 {
		return int(cell.PickIntent)
	}
	return 0
}

func mayhemOverlaySelfChampionID(lite champSelectLite) int {
	if lite.LocalPlayerCellID == nil {
		return 0
	}
	localCell := *lite.LocalPlayerCellID
	for _, cell := range lite.Cells {
		if cell.CellID == localCell {
			return mayhemOverlayCellChampionID(cell)
		}
	}
	return 0
}

func extractMayhemOverlayChampContext(lite champSelectLite) (teamCells []champSelectLiteCell, selfID int, benchIDs []int, candidateIDs []int, candidateSource string) {
	var localTeam int64
	if lite.LocalPlayerCellID != nil {
		localCell := *lite.LocalPlayerCellID
		for _, cell := range lite.Cells {
			if cell.CellID == localCell {
				localTeam = cell.Team
				selfID = mayhemOverlayCellChampionID(cell)
				break
			}
		}
	}
	if localTeam == 0 {
		localTeam = 100
	}
	teamCells = make([]champSelectLiteCell, 0, mayhemOverlayMaxTeamItems)
	for _, cell := range lite.Cells {
		if cell.Team != 0 && cell.Team != localTeam {
			continue
		}
		teamCells = append(teamCells, cell)
		if len(teamCells) >= mayhemOverlayMaxTeamItems {
			break
		}
	}
	sort.Slice(teamCells, func(i, j int) bool {
		return teamCells[i].CellID < teamCells[j].CellID
	})

	benchIDs = make([]int, 0, len(lite.BenchChampionIDs))
	for _, rawID := range lite.BenchChampionIDs {
		if rawID <= 0 {
			continue
		}
		benchIDs = append(benchIDs, int(rawID))
		if len(benchIDs) >= mayhemOverlayMaxBenchItems {
			break
		}
	}

	subsetCandidates := make([]int, 0, len(lite.SubsetChampionIDs))
	seenSubset := map[int]bool{}
	for _, rawID := range lite.SubsetChampionIDs {
		id := int(rawID)
		if id <= 0 || id == selfID || seenSubset[id] {
			continue
		}
		seenSubset[id] = true
		subsetCandidates = append(subsetCandidates, id)
		if len(subsetCandidates) >= mayhemOverlayMaxBenchItems {
			break
		}
	}

	if len(benchIDs) == 0 && len(subsetCandidates) > 0 {
		return teamCells, selfID, benchIDs, subsetCandidates, "subset"
	}
	return teamCells, selfID, benchIDs, benchIDs, "bench"
}

// mayhemOverlayTeamIDsFromLite 复现 evaluateChampSelect 中我方英雄 ID 的去重与顺序规则，供缓存键比对使用。
func mayhemOverlayTeamIDsFromLite(lite champSelectLite) []int {
	teamCells, selfID, _, _, _ := extractMayhemOverlayChampContext(lite)
	teamIDs := make([]int, 0, mayhemOverlayMaxTeamItems)
	seen := map[int]bool{}
	for _, cell := range teamCells {
		cid := mayhemOverlayCellChampionID(cell)
		if cid > 0 && !seen[cid] && len(teamIDs) < mayhemOverlayMaxTeamItems {
			seen[cid] = true
			teamIDs = append(teamIDs, cid)
		}
	}
	if selfID > 0 && !seen[selfID] && len(teamIDs) < mayhemOverlayMaxTeamItems {
		teamIDs = append(teamIDs, selfID)
	}
	return teamIDs
}

func mayhemOverlayInsightKey(team []int, self int, candidates []int) string {
	formatIDs := func(ids []int) string {
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.Itoa(id)
		}
		return strings.Join(parts, ",")
	}
	return formatIDs(team) + "|" + strconv.Itoa(self) + "|" + formatIDs(candidates)
}

func mayhemOverlayChampionIconURL(championID int) string {
	if championID <= 0 {
		return ""
	}
	assetPath := fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID)
	return "/api/image?path=" + url.QueryEscape(assetPath)
}

func mayhemOverlayChampionName(championID int, fallback string) string {
	if trimmed := strings.TrimSpace(fallback); trimmed != "" {
		return trimmed
	}
	if championID <= 0 {
		return ""
	}
	if name := strings.TrimSpace(bundledChampionNames()[int64(championID)]); name != "" {
		return name
	}
	return fmt.Sprintf("英雄 %d", championID)
}

func mayhemOverlayFloatPtr(v float64) *float64 {
	cp := v
	return &cp
}

// buildMayhemOverlayChampSelectMessage 纯函数组装选人叠加 SSE 消息，便于离线单测全路径验证。
// 严格透传物理像素 win.ClientRect；遵循 D8（rank）与 D10（team=null 降级、无预估胜率、无五人贡献）。
func buildMayhemOverlayChampSelectMessage(
	lite champSelectLite,
	win MayhemClientWindow,
	settings MayhemOverlayChampSelectSettings,
	insight MayhemChampSelectInsight,
	hasInsight bool,
	styles []MayhemStyle,
	itemSetWritten bool,
	autoWriteEnabled bool,
) MayhemOverlayChampSelectMessage {
	teamCells, selfID, _, candidateIDs, candidateSource := extractMayhemOverlayChampContext(lite)
	champions := map[string]MayhemChampSelectChampion{}
	if hasInsight && insight.Champions != nil {
		champions = insight.Champions
	}

	var selfWinRate float64
	hasSelfWinRate := false
	if selfID > 0 {
		if info, ok := champions[strconv.Itoa(selfID)]; ok && info.WinRate > 0 && info.WinRate <= 1 {
			selfWinRate = info.WinRate
			hasSelfWinRate = true
		}
	}

	team := make([]MayhemOverlayTeamMember, 0, len(teamCells))
	for _, cell := range teamCells {
		cid := mayhemOverlayCellChampionID(cell)
		isSelf := lite.LocalPlayerCellID != nil && cell.CellID == *lite.LocalPlayerCellID
		member := MayhemOverlayTeamMember{
			CellID:     cell.CellID,
			ChampionID: cid,
			Name:       mayhemOverlayChampionName(cid, cell.ChampionName),
			IconURL:    mayhemOverlayChampionIconURL(cid),
			IsSelf:     isSelf,
		}
		if cid > 0 {
			if info, ok := champions[strconv.Itoa(cid)]; ok {
				member.Tier = info.Tier
				if info.WinRate > 0 && info.WinRate <= 1 {
					member.WinRate = mayhemOverlayFloatPtr(info.WinRate)
				}
				if info.Rank > 0 {
					member.Rank = info.Rank
				}
			}
		}
		team = append(team, member)
	}

	bench := make([]MayhemOverlayBenchChampion, 0, len(candidateIDs))
	for _, cid := range candidateIDs {
		entry := MayhemOverlayBenchChampion{
			ChampionID: cid,
			Name:       mayhemOverlayChampionName(cid, ""),
			IconURL:    mayhemOverlayChampionIconURL(cid),
		}
		if info, ok := champions[strconv.Itoa(cid)]; ok {
			entry.Tier = info.Tier
			if info.WinRate > 0 && info.WinRate <= 1 {
				entry.WinRate = mayhemOverlayFloatPtr(info.WinRate)
				if hasSelfWinRate && cid != selfID {
					entry.DeltaWinRate = mayhemOverlayFloatPtr(info.WinRate - selfWinRate)
				}
				if hasSelfWinRate && info.WinRate > selfWinRate+1e-6 {
					entry.BetterThanSelf = true
				}
			}
			if info.Rank > 0 {
				entry.Rank = info.Rank
			}
		}
		bench = append(bench, entry)
	}

	var overlayInsight *MayhemOverlayChampSelectInsight
	if hasInsight {
		out := &MayhemOverlayChampSelectInsight{
			Patch:     insight.Patch,
			Team:      nil, // D10：证据不足或未满 5 人时严格保持 nil（JSON null）
			RankTotal: insight.RankTotal,
		}
		if insight.Team != nil {
			teamOut := &MayhemOverlayTeamStrength{
				Tier:       insight.Team.Tier,
				Label:      insight.Team.Label,
				Percentile: insight.Team.Percentile,
			}
			if insight.Team.Duo != nil && insight.Team.Duo.ChampionA > 0 && insight.Team.Duo.ChampionB > 0 {
				teamOut.Duo = &MayhemOverlayDuoSynergy{
					ChampionA: insight.Team.Duo.ChampionA,
					ChampionB: insight.Team.Duo.ChampionB,
					NameA:     mayhemOverlayChampionName(insight.Team.Duo.ChampionA, ""),
					NameB:     mayhemOverlayChampionName(insight.Team.Duo.ChampionB, ""),
					IconURLA:  mayhemOverlayChampionIconURL(insight.Team.Duo.ChampionA),
					IconURLB:  mayhemOverlayChampionIconURL(insight.Team.Duo.ChampionB),
					Delta:     insight.Team.Duo.Delta,
				}
			}
			out.Team = teamOut
		}
		for _, swap := range insight.Swaps {
			if swap.ChampionID <= 0 || swap.ChampionID == selfID {
				continue
			}
			best := &MayhemOverlayBestSwap{
				ChampionID:     swap.ChampionID,
				Name:           mayhemOverlayChampionName(swap.ChampionID, ""),
				IconURL:        mayhemOverlayChampionIconURL(swap.ChampionID),
				TeamTier:       swap.Team.Tier,
				TeamPercentile: swap.Team.Percentile,
			}
			if info, ok := champions[strconv.Itoa(swap.ChampionID)]; ok {
				best.Tier = info.Tier
				if info.WinRate > 0 && info.WinRate <= 1 {
					best.WinRate = mayhemOverlayFloatPtr(info.WinRate)
					if hasSelfWinRate {
						best.DeltaWinRate = mayhemOverlayFloatPtr(info.WinRate - selfWinRate)
					}
				}
			}
			out.BestSwap = best
			break
		}
		overlayInsight = out
	}

	outStyles := []MayhemStyle{}
	if settings.Panel && len(styles) > 0 {
		limit := min(len(styles), 2)
		outStyles = append(outStyles, styles[:limit]...)
	}

	// 严格透传物理像素 win.ClientRect（禁止传 ClientRectDip），同时透传有效的 DPI 缩放倍率供降级或渲染页复用。
	var clientRect *MayhemWindowRect
	if win.ClientRect.Valid() {
		rect := win.ClientRect
		clientRect = &rect
	}
	dpiScale := 0.0
	if validMayhemDPIScale(win.ScaleFactor) {
		dpiScale = win.ScaleFactor
	}

	return MayhemOverlayChampSelectMessage{
		Type:             mayhemOverlayTargetChampSelect,
		Visible:          true,
		ClientRect:       clientRect,
		DPIScale:         dpiScale,
		Foreground:       isMayhemClientForegroundUsable(win) && !win.Minimized && win.Visible,
		Settings:         settings,
		SelfChampionID:   selfID,
		SelfChampionName: mayhemOverlayChampionName(selfID, ""),
		SelfChampionIcon: mayhemOverlayChampionIconURL(selfID),
		Team:             team,
		BenchEnabled:     lite.BenchEnabled,
		Bench:            bench,
		CandidateSource:  candidateSource,
		Insight:          overlayInsight,
		Styles:           outStyles,
		ItemSetWritten:   itemSetWritten,
		AutoWriteEnabled: autoWriteEnabled,
	}
}
