package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	spellTimerLiveBaseURLDefault      = "https://127.0.0.1:2999"
	spellTimerLiveGameStatsURL        = "https://127.0.0.1:2999/liveclientdata/gamestats"
	spellTimerLiveActivePlayerNameURL = "https://127.0.0.1:2999/liveclientdata/activeplayername"
	spellTimerLiveEventDataURL        = "https://127.0.0.1:2999/liveclientdata/eventdata"
	spellTimerCosmicInsightPerkID     = 8347
)

// 点击读取专用 HTTP 客户端（gamestats / playerlist / allgamedata / activeplayername），
// 与低优先级的 eventdata 完全分离，不共用传输层与连接池。
var spellTimerLiveClickHTTPClient = &http.Client{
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

// eventdata 专用低优先级 HTTP 客户端，使用独立 Transport，绝不阻塞或占用点击读取连接。
var spellTimerLiveEventHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // Live Client Data uses a self-signed loopback certificate.
			MinVersion:         tls.VersionTLS12,
		},
		DisableKeepAlives: true,
		MaxConnsPerHost:   2,
	},
	Timeout: 1500 * time.Millisecond,
}

// spellTimerLiveAPIError 描述 2999 Live Client Data 接口的结构化失败原因（绝不包含玩家名与响应原文）。
type spellTimerLiveAPIError struct {
	Endpoint   string
	Stage      string // dial | tls | http_status | read | parse
	HTTPStatus int
	DurationMs int64
	Attempt    int
	Field      string
	FieldType  string
	Err        error
}

func (e *spellTimerLiveAPIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Stage == "parse" && e.Field != "" {
		return fmt.Sprintf("live client %s %s failed (field=%s type=%s)", e.Endpoint, e.Stage, e.Field, e.FieldType)
	}
	if e.HTTPStatus > 0 {
		return fmt.Sprintf("live client %s %s failed (http=%d)", e.Endpoint, e.Stage, e.HTTPStatus)
	}
	return fmt.Sprintf("live client %s %s failed", e.Endpoint, e.Stage)
}

func (e *spellTimerLiveAPIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// spellTimerLiveAPIErrorDiag 将任意 2999 接口错误转为脱敏结构化诊断字段（绝不记录玩家名与响应原文）。
func spellTimerLiveAPIErrorDiag(endpoint string, attempt int, fallbackDurMs int64, err error) map[string]any {
	stage := "read"
	httpStatus := 0
	durMs := fallbackDurMs
	field := ""
	fieldType := ""

	var apiErr *spellTimerLiveAPIError
	if errors.As(err, &apiErr) && apiErr != nil {
		if apiErr.Endpoint != "" {
			endpoint = apiErr.Endpoint
		}
		if apiErr.Stage != "" {
			stage = apiErr.Stage
		}
		httpStatus = apiErr.HTTPStatus
		if apiErr.DurationMs >= 0 {
			durMs = apiErr.DurationMs
		}
		field = apiErr.Field
		fieldType = apiErr.FieldType
	} else if err != nil {
		stage = classifySpellTimerRawErrorStage(err)
	}
	if durMs < 0 {
		durMs = 0
	}
	diag := map[string]any{
		"event":       "spell_timer_live_api_error",
		"endpoint":    endpoint,
		"stage":       stage,
		"http_status": httpStatus,
		"duration_ms": durMs,
		"attempt":     attempt,
	}
	if stage == "parse" || field != "" {
		if field == "" {
			field = "$"
		}
		if fieldType == "" {
			fieldType = "invalid"
		}
		diag["field"] = field
		diag["field_type"] = fieldType
	}
	return diag
}

func classifySpellTimerRawErrorStage(err error) string {
	if err == nil {
		return "read"
	}
	var synErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &synErr) || errors.As(err, &typeErr) {
		return "parse"
	}
	var tlsErr tls.RecordHeaderError
	if errors.As(err, &tlsErr) {
		return "tls"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return "dial"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") || strings.Contains(msg, "handshake"):
		return "tls"
	case strings.Contains(msg, "dial ") || strings.Contains(msg, "connection refused"):
		return "dial"
	case strings.Contains(msg, "http "):
		return "http_status"
	default:
		return "read"
	}
}

// spellTimerAllGameData 为 /liveclientdata/allgamedata 宽松解析后的对局时间与玩家列表。
type spellTimerAllGameData struct {
	HasGameTime bool
	GameStats   spellTimerGameStats
	HasPlayers  bool
	Players     []spellTimerLivePlayer
}

// spellTimerAllGameDataClient 为可选的 /liveclientdata/allgamedata 兜底读取接口。
type spellTimerAllGameDataClient interface {
	FetchAllGameData(ctx context.Context) (spellTimerAllGameData, error)
}

// spellTimerGameStats 为 /liveclientdata/gamestats 返回的对局时间与模式信息。
type spellTimerGameStats struct {
	GameMode  string  `json:"gameMode"`
	GameTime  float64 `json:"gameTime"`
	MapName   string  `json:"mapName"`
	MapNumber int     `json:"mapNumber"`
}

// spellTimerLiveItemsStatus 表示 /liveclientdata/playerlist 中单个玩家 items 字段的解析完整度。
type spellTimerLiveItemsStatus uint8

const (
	// spellTimerLiveItemsMissing 表示玩家缺少 items 字段、为 null，或未经过 JSON 物品栏解析。
	spellTimerLiveItemsMissing spellTimerLiveItemsStatus = iota
	// spellTimerLiveItemsValid 表示 items 字段为合法 JSON 数组且全部条目结构完整（允许空数组 []）。
	spellTimerLiveItemsValid
	// spellTimerLiveItemsMalformed 表示 items 字段格式错误，或包含畸形条目、缺失/非法 itemID。
	spellTimerLiveItemsMalformed
)

// spellTimerLiveInlineItemCap 为内联装备槽容量（峡谷常规 6 装备 + 1 饰品 + 1 预留槽），常规对局 0 额外堆分配。
const spellTimerLiveInlineItemCap = 8

// spellTimerLiveItemSlot 记录单格物品的 ID 与购买数量解析结果。
type spellTimerLiveItemSlot struct {
	ItemID   int
	Count    int
	HasCount bool
	BadCount bool
}

// spellTimerLiveItemSlots 以小定长数组保存当前物品栏，仅在超出内联容量时才溢出到切片。
type spellTimerLiveItemSlots struct {
	Status   spellTimerLiveItemsStatus
	Len      uint8
	Inline   [spellTimerLiveInlineItemCap]spellTimerLiveItemSlot
	Overflow []spellTimerLiveItemSlot
}

// Append 追加一个已解析物品槽，常规 <= 8 件时不产生额外堆分配。
func (s *spellTimerLiveItemSlots) Append(slot spellTimerLiveItemSlot) {
	if int(s.Len) < spellTimerLiveInlineItemCap {
		s.Inline[s.Len] = slot
		s.Len++
		return
	}
	s.Overflow = append(s.Overflow, slot)
}

// Count 返回当前记录的物品槽总数。
func (s spellTimerLiveItemSlots) Count() int {
	return int(s.Len) + len(s.Overflow)
}

// At 返回第 i 个物品槽（调用方需保证 0 <= i < s.Count()）。
func (s spellTimerLiveItemSlots) At(i int) spellTimerLiveItemSlot {
	if i < int(s.Len) {
		return s.Inline[i]
	}
	return s.Overflow[i-int(s.Len)]
}

// spellTimerLivePlayer 为 /liveclientdata/playerlist 解析后的精简玩家信息。
type spellTimerLivePlayer struct {
	RiotID          string
	RiotIDGameName  string
	RiotIDTagLine   string
	SummonerName    string
	Team            string
	RawChampionName string
	ChampionKey     string
	ChampionName    string
	Level           int
	Position        string
	Items           []int
	ItemSlots       spellTimerLiveItemSlots
	Keystone        int
	PrimaryRuneTree int
	SecondaryTree   int
	RawSpells       [2]string
	Spells          [2]string
}

type spellTimerLiveClient interface {
	FetchGameStats(ctx context.Context) (spellTimerGameStats, error)
	FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error)
	FetchActivePlayerName(ctx context.Context) (string, error)
}

// spellTimerEventDataClient 为可选的 /liveclientdata/eventdata 读取接口（仅在按下 Tab 时读一次，不定时轮询）。
type spellTimerEventDataClient interface {
	FetchEventData(ctx context.Context) ([]spellTimerLiveEvent, error)
}

type defaultSpellTimerLiveClient struct {
	app             *app
	baseURL         string // 为空时默认 https://127.0.0.1:2999；测试可指向本地 httptest.NewTLSServer
	clickHTTPClient *http.Client
	eventHTTPClient *http.Client
}

func (c *defaultSpellTimerLiveClient) endpointURL(path string) string {
	base := strings.TrimRight(strings.TrimSpace(c.baseURL), "/")
	if base == "" {
		base = spellTimerLiveBaseURLDefault
	}
	return base + path
}

func (c *defaultSpellTimerLiveClient) clickClient() *http.Client {
	if c != nil && c.clickHTTPClient != nil {
		return c.clickHTTPClient
	}
	return spellTimerLiveClickHTTPClient
}

func (c *defaultSpellTimerLiveClient) eventClient() *http.Client {
	if c != nil && c.eventHTTPClient != nil {
		return c.eventHTTPClient
	}
	return spellTimerLiveEventHTTPClient
}

func (c *defaultSpellTimerLiveClient) doLiveJSONRequest(ctx context.Context, client *http.Client, endpoint, path string, maxBytes int64) ([]byte, int, int64, error) {
	start := time.Now()
	var (
		connectFailed atomic.Bool
		tlsStarted    atomic.Bool
		tlsDone       atomic.Bool
		tlsFailed     atomic.Bool
		gotConn       atomic.Bool
	)
	trace := &httptrace.ClientTrace{
		ConnectDone: func(_, _ string, err error) {
			if err != nil {
				connectFailed.Store(true)
			}
		},
		TLSHandshakeStart: func() {
			tlsStarted.Store(true)
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			tlsDone.Store(true)
			if err != nil {
				tlsFailed.Store(true)
			}
		},
		GotConn: func(_ httptrace.GotConnInfo) {
			gotConn.Store(true)
		},
	}

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, c.endpointURL(path), nil)
	if err != nil {
		return nil, 0, time.Since(start).Milliseconds(), &spellTimerLiveAPIError{
			Endpoint:   endpoint,
			Stage:      "dial",
			DurationMs: time.Since(start).Milliseconds(),
			Err:        err,
		}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		durMs := time.Since(start).Milliseconds()
		stage := "read"
		switch {
		case tlsFailed.Load() || (tlsStarted.Load() && !tlsDone.Load()):
			stage = "tls"
		case connectFailed.Load():
			stage = "dial"
		case !gotConn.Load():
			stage = classifySpellTimerRawErrorStage(err)
			if stage == "read" {
				stage = "dial"
			}
		default:
			stage = "read"
		}
		return nil, 0, durMs, &spellTimerLiveAPIError{
			Endpoint:   endpoint,
			Stage:      stage,
			DurationMs: durMs,
			Err:        err,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		durMs := time.Since(start).Milliseconds()
		return nil, resp.StatusCode, durMs, &spellTimerLiveAPIError{
			Endpoint:   endpoint,
			Stage:      "http_status",
			HTTPStatus: resp.StatusCode,
			DurationMs: durMs,
			Err:        fmt.Errorf("live client %s returned HTTP %d", endpoint, resp.StatusCode),
		}
	}
	data, err := readLimited(resp.Body, maxBytes)
	durMs := time.Since(start).Milliseconds()
	if err != nil {
		return nil, resp.StatusCode, durMs, &spellTimerLiveAPIError{
			Endpoint:   endpoint,
			Stage:      "read",
			HTTPStatus: resp.StatusCode,
			DurationMs: durMs,
			Err:        err,
		}
	}
	return data, resp.StatusCode, durMs, nil
}

func (c *defaultSpellTimerLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	data, status, durMs, err := c.doLiveJSONRequest(ctx, c.clickClient(), "gamestats", "/liveclientdata/gamestats", 512*1024)
	if err != nil {
		return spellTimerGameStats{}, err
	}
	out, parseErr := parseSpellTimerGameStats(data)
	if parseErr != nil {
		var apiErr *spellTimerLiveAPIError
		if errors.As(parseErr, &apiErr) {
			apiErr.HTTPStatus = status
			apiErr.DurationMs = durMs
			return spellTimerGameStats{}, apiErr
		}
		return spellTimerGameStats{}, &spellTimerLiveAPIError{
			Endpoint:   "gamestats",
			Stage:      "parse",
			HTTPStatus: status,
			DurationMs: durMs,
			Field:      "$",
			FieldType:  spellTimerJSONValueType(data),
			Err:        parseErr,
		}
	}
	return out, nil
}

func (c *defaultSpellTimerLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	var (
		data   []byte
		status int
		durMs  int64
		err    error
	)
	if c.baseURL == "" && c.app != nil && c.app.liveClientPlayerList != nil {
		start := time.Now()
		data, status, err = c.app.loadLiveClientPlayerList(ctx)
		durMs = time.Since(start).Milliseconds()
		if err != nil {
			stage := classifySpellTimerRawErrorStage(err)
			if status >= 400 {
				stage = "http_status"
			}
			return nil, &spellTimerLiveAPIError{
				Endpoint:   "playerlist",
				Stage:      stage,
				HTTPStatus: status,
				DurationMs: durMs,
				Err:        err,
			}
		}
	} else {
		data, status, durMs, err = c.doLiveJSONRequest(ctx, c.clickClient(), "playerlist", "/liveclientdata/playerlist", 4*1024*1024)
		if err != nil {
			return nil, err
		}
	}
	players, parseErr := parseSpellTimerPlayerList(data)
	if parseErr != nil {
		var apiErr *spellTimerLiveAPIError
		if errors.As(parseErr, &apiErr) {
			apiErr.HTTPStatus = status
			apiErr.DurationMs = durMs
			return nil, apiErr
		}
		return nil, &spellTimerLiveAPIError{
			Endpoint:   "playerlist",
			Stage:      "parse",
			HTTPStatus: status,
			DurationMs: durMs,
			Field:      "$",
			FieldType:  spellTimerJSONValueType(data),
			Err:        parseErr,
		}
	}
	return players, nil
}

func (c *defaultSpellTimerLiveClient) FetchAllGameData(ctx context.Context) (spellTimerAllGameData, error) {
	data, status, durMs, err := c.doLiveJSONRequest(ctx, c.clickClient(), "allgamedata", "/liveclientdata/allgamedata", 8*1024*1024)
	if err != nil {
		return spellTimerAllGameData{}, err
	}
	out, parseErr := parseSpellTimerAllGameData(data)
	if parseErr != nil {
		var apiErr *spellTimerLiveAPIError
		if errors.As(parseErr, &apiErr) {
			apiErr.HTTPStatus = status
			apiErr.DurationMs = durMs
			return spellTimerAllGameData{}, apiErr
		}
		return spellTimerAllGameData{}, &spellTimerLiveAPIError{
			Endpoint:   "allgamedata",
			Stage:      "parse",
			HTTPStatus: status,
			DurationMs: durMs,
			Field:      "$",
			FieldType:  spellTimerJSONValueType(data),
			Err:        parseErr,
		}
	}
	return out, nil
}

func (c *defaultSpellTimerLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	data, _, _, err := c.doLiveJSONRequest(ctx, c.clickClient(), "activeplayername", "/liveclientdata/activeplayername", 64*1024)
	if err != nil {
		return "", err
	}
	trimmed := bytes.TrimSpace(data)
	var name string
	if json.Unmarshal(trimmed, &name) == nil {
		return strings.TrimSpace(name), nil
	}
	return strings.Trim(string(trimmed), `"`), nil
}

func (c *defaultSpellTimerLiveClient) FetchEventData(ctx context.Context) ([]spellTimerLiveEvent, error) {
	// 使用独立的低优先级 eventClient，绝不与点击读取共用连接池/传输层。
	data, status, durMs, err := c.doLiveJSONRequest(ctx, c.eventClient(), "eventdata", "/liveclientdata/eventdata", 4*1024*1024)
	if err != nil {
		return nil, err
	}
	events, parseErr := parseSpellTimerEventData(data)
	if parseErr != nil {
		return nil, &spellTimerLiveAPIError{
			Endpoint:   "eventdata",
			Stage:      "parse",
			HTTPStatus: status,
			DurationMs: durMs,
			Field:      "Events",
			FieldType:  spellTimerJSONValueType(data),
			Err:        parseErr,
		}
	}
	return events, nil
}

// spellTimerJSONValueType 返回 JSON 原始片段的类型名称（绝不包含内容原文）。
func spellTimerJSONValueType(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "empty"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return "number"
	default:
		return "invalid"
	}
}

func spellTimerLookupJSONField(m map[string]json.RawMessage, name string) (json.RawMessage, bool) {
	if raw, ok := m[name]; ok {
		return raw, true
	}
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

func parseSpellTimerLenientFloat(raw json.RawMessage) (float64, string, bool) {
	trimmed := bytes.TrimSpace(raw)
	valType := spellTimerJSONValueType(trimmed)
	if len(trimmed) == 0 || valType == "null" {
		return 0, valType, false
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f, "number", true
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		if parsed, err2 := strconv.ParseFloat(strings.TrimSpace(s), 64); err2 == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
			return parsed, "string", true
		}
		return 0, "string", false
	}
	return 0, valType, false
}

func parseSpellTimerLenientInt(raw json.RawMessage) (int, bool) {
	f, _, ok := parseSpellTimerLenientFloat(raw)
	if !ok {
		return 0, false
	}
	return int(math.Round(f)), true
}

// parseSpellTimerStrictInt 严格解析 JSON 整数或纯整数字符串，拒绝小数、非数字及 int 溢出。
func parseSpellTimerStrictInt(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, false
		}
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return 0, false
		}
		return v, true
	}
	v, err := strconv.Atoi(string(trimmed))
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseSpellTimerLenientString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

// parseSpellTimerGameStats 宽松解析 /liveclientdata/gamestats：
// 只要求 gameTime 可用（支持 JSON number 或数字字符串），mapNumber 等其他字段类型异常不作废整条。
func parseSpellTimerGameStats(raw []byte) (spellTimerGameStats, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return spellTimerGameStats{}, &spellTimerLiveAPIError{
			Endpoint:  "gamestats",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       errors.New("gamestats root is not a JSON object"),
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return spellTimerGameStats{}, &spellTimerLiveAPIError{
			Endpoint:  "gamestats",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       err,
		}
	}
	gtRaw, hasGT := spellTimerLookupJSONField(fields, "gameTime")
	if !hasGT {
		return spellTimerGameStats{}, &spellTimerLiveAPIError{
			Endpoint:  "gamestats",
			Stage:     "parse",
			Field:     "gameTime",
			FieldType: "missing",
			Err:       errors.New("gamestats missing gameTime"),
		}
	}
	gt, gtType, ok := parseSpellTimerLenientFloat(gtRaw)
	if !ok || gt < 0 {
		return spellTimerGameStats{}, &spellTimerLiveAPIError{
			Endpoint:  "gamestats",
			Stage:     "parse",
			Field:     "gameTime",
			FieldType: gtType,
			Err:       errors.New("gamestats invalid gameTime"),
		}
	}
	out := spellTimerGameStats{
		GameTime: gt,
	}
	if v, exists := spellTimerLookupJSONField(fields, "gameMode"); exists {
		if s, ok := parseSpellTimerLenientString(v); ok {
			out.GameMode = strings.TrimSpace(s)
		}
	}
	if v, exists := spellTimerLookupJSONField(fields, "mapName"); exists {
		if s, ok := parseSpellTimerLenientString(v); ok {
			out.MapName = strings.TrimSpace(s)
		}
	}
	if v, exists := spellTimerLookupJSONField(fields, "mapNumber"); exists {
		if n, ok := parseSpellTimerLenientInt(v); ok {
			out.MapNumber = n
		}
	}
	return out, nil
}

// parseSpellTimerAllGameData 宽松解析 /liveclientdata/allgamedata，分别提取 gameData.gameTime 与 allPlayers。
func parseSpellTimerAllGameData(raw []byte) (spellTimerAllGameData, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return spellTimerAllGameData{}, &spellTimerLiveAPIError{
			Endpoint:  "allgamedata",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       errors.New("allgamedata root is not a JSON object"),
		}
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return spellTimerAllGameData{}, &spellTimerLiveAPIError{
			Endpoint:  "allgamedata",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       err,
		}
	}

	var (
		out      spellTimerAllGameData
		firstErr *spellTimerLiveAPIError
	)

	if gdRaw, ok := spellTimerLookupJSONField(root, "gameData"); ok {
		if st, err := parseSpellTimerGameStats(gdRaw); err == nil {
			out.HasGameTime = true
			out.GameStats = st
		} else {
			var apiErr *spellTimerLiveAPIError
			if errors.As(err, &apiErr) {
				field := "gameData"
				if apiErr.Field != "" && apiErr.Field != "$" {
					field = "gameData." + apiErr.Field
				}
				firstErr = &spellTimerLiveAPIError{
					Endpoint:  "allgamedata",
					Stage:     "parse",
					Field:     field,
					FieldType: apiErr.FieldType,
					Err:       err,
				}
			}
		}
	} else {
		firstErr = &spellTimerLiveAPIError{
			Endpoint:  "allgamedata",
			Stage:     "parse",
			Field:     "gameData",
			FieldType: "missing",
			Err:       errors.New("allgamedata missing gameData"),
		}
	}

	if plRaw, ok := spellTimerLookupJSONField(root, "allPlayers"); ok {
		if pl, err := parseSpellTimerPlayerList(plRaw); err == nil && len(pl) > 0 {
			out.HasPlayers = true
			out.Players = pl
		} else if err != nil && firstErr == nil {
			var apiErr *spellTimerLiveAPIError
			if errors.As(err, &apiErr) {
				field := "allPlayers"
				if apiErr.Field != "" && apiErr.Field != "$" {
					field = "allPlayers." + apiErr.Field
				}
				firstErr = &spellTimerLiveAPIError{
					Endpoint:  "allgamedata",
					Stage:     "parse",
					Field:     field,
					FieldType: apiErr.FieldType,
					Err:       err,
				}
			}
		}
	}

	if !out.HasGameTime && !out.HasPlayers {
		if firstErr != nil {
			return spellTimerAllGameData{}, firstErr
		}
		return spellTimerAllGameData{}, &spellTimerLiveAPIError{
			Endpoint:  "allgamedata",
			Stage:     "parse",
			Field:     "allPlayers",
			FieldType: "empty",
			Err:       errors.New("allgamedata has neither usable gameData nor allPlayers"),
		}
	}
	return out, nil
}

// parseSpellTimerPlayerList 宽松解析 /liveclientdata/playerlist JSON：
// 逐玩家、逐字段解析，单个字段或单个玩家元素异常只忽略该项，绝不影响其他玩家。
func parseSpellTimerPlayerList(raw []byte) ([]spellTimerLivePlayer, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, &spellTimerLiveAPIError{
			Endpoint:  "playerlist",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       errors.New("playerlist root is not a JSON array"),
		}
	}
	var rawEntries []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawEntries); err != nil {
		return nil, &spellTimerLiveAPIError{
			Endpoint:  "playerlist",
			Stage:     "parse",
			Field:     "$",
			FieldType: spellTimerJSONValueType(trimmed),
			Err:       err,
		}
	}

	out := make([]spellTimerLivePlayer, 0, len(rawEntries))
	for _, entryRaw := range rawEntries {
		p, ok := parseSpellTimerSinglePlayer(entryRaw)
		if !ok {
			continue
		}
		out = append(out, p)
	}
	if len(rawEntries) > 0 && len(out) == 0 {
		return nil, &spellTimerLiveAPIError{
			Endpoint:  "playerlist",
			Stage:     "parse",
			Field:     "$[0]",
			FieldType: spellTimerJSONValueType(rawEntries[0]),
			Err:       errors.New("playerlist has no valid player objects"),
		}
	}
	return out, nil
}

func parseSpellTimerSinglePlayer(raw json.RawMessage) (spellTimerLivePlayer, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return spellTimerLivePlayer{}, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return spellTimerLivePlayer{}, false
	}

	getStr := func(name string) string {
		if v, ok := spellTimerLookupJSONField(fields, name); ok {
			if s, okStr := parseSpellTimerLenientString(v); okStr {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}

	var level int
	if v, ok := spellTimerLookupJSONField(fields, "level"); ok {
		if n, okInt := parseSpellTimerLenientInt(v); okInt && n >= 0 {
			level = n
		}
	}

	var (
		items     []int
		itemSlots spellTimerLiveItemSlots
	)
	if itemsRaw, ok := spellTimerLookupJSONField(fields, "items"); ok {
		trimmedItems := bytes.TrimSpace(itemsRaw)
		switch {
		case len(trimmedItems) == 0 || bytes.Equal(trimmedItems, []byte("null")):
			itemSlots.Status = spellTimerLiveItemsMissing
		case trimmedItems[0] != '[':
			itemSlots.Status = spellTimerLiveItemsMalformed
		default:
			var rawItems []json.RawMessage
			if json.Unmarshal(trimmedItems, &rawItems) != nil {
				itemSlots.Status = spellTimerLiveItemsMalformed
			} else {
				itemSlots.Status = spellTimerLiveItemsValid
				if len(rawItems) > 0 {
					items = make([]int, 0, len(rawItems))
				}
				// 使用栈上定长结构体一次解析单格 itemID 与 count，避免逐项分配 map。
				var rawItem struct {
					ItemID json.RawMessage `json:"itemID"`
					Count  json.RawMessage `json:"count"`
				}
				for _, itRaw := range rawItems {
					trimmedIt := bytes.TrimSpace(itRaw)
					if len(trimmedIt) == 0 || trimmedIt[0] != '{' {
						itemSlots.Status = spellTimerLiveItemsMalformed
						continue
					}
					rawItem.ItemID = nil
					rawItem.Count = nil
					if json.Unmarshal(trimmedIt, &rawItem) != nil {
						itemSlots.Status = spellTimerLiveItemsMalformed
						continue
					}
					// 保持 Items 字段原有的宽松解析语义。
					if len(rawItem.ItemID) > 0 {
						if id, okInt := parseSpellTimerLenientInt(rawItem.ItemID); okInt && id > 0 {
							items = append(items, id)
						}
					}
					// 装备价值所需的槽位记录要求 itemID 为严格正整数，并保留 count 的缺失/畸形状态。
					strictID, okStrictID := parseSpellTimerStrictInt(rawItem.ItemID)
					if !okStrictID || strictID <= 0 {
						itemSlots.Status = spellTimerLiveItemsMalformed
						continue
					}
					slot := spellTimerLiveItemSlot{ItemID: strictID}
					trimmedCnt := bytes.TrimSpace(rawItem.Count)
					if len(trimmedCnt) > 0 {
						slot.HasCount = true
						if cnt, okCnt := parseSpellTimerStrictInt(trimmedCnt); okCnt {
							slot.Count = cnt
						} else {
							slot.BadCount = true
						}
					}
					itemSlots.Append(slot)
				}
			}
		}
	}

	var keystone, primaryTree, secondaryTree int
	if runesRaw, ok := spellTimerLookupJSONField(fields, "runes"); ok {
		var runesObj map[string]json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(runesRaw), &runesObj) == nil {
			extractRuneID := func(subName string) int {
				subRaw, exists := spellTimerLookupJSONField(runesObj, subName)
				if !exists {
					return 0
				}
				var subObj map[string]json.RawMessage
				if json.Unmarshal(bytes.TrimSpace(subRaw), &subObj) != nil {
					return 0
				}
				if idRaw, okID := spellTimerLookupJSONField(subObj, "id"); okID {
					if id, okInt := parseSpellTimerLenientInt(idRaw); okInt && id > 0 {
						return id
					}
				}
				return 0
			}
			keystone = extractRuneID("keystone")
			primaryTree = extractRuneID("primaryRuneTree")
			secondaryTree = extractRuneID("secondaryRuneTree")
		}
	}

	var rawS1, rawS2 string
	if spellsRaw, ok := spellTimerLookupJSONField(fields, "summonerSpells"); ok {
		var spellsObj map[string]json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(spellsRaw), &spellsObj) == nil {
			extractSpell := func(subName string) string {
				subRaw, exists := spellTimerLookupJSONField(spellsObj, subName)
				if !exists {
					return ""
				}
				var subObj map[string]json.RawMessage
				if json.Unmarshal(bytes.TrimSpace(subRaw), &subObj) != nil {
					return ""
				}
				if rawName, okRaw := spellTimerLookupJSONField(subObj, "rawDisplayName"); okRaw {
					if s, okStr := parseSpellTimerLenientString(rawName); okStr && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
				if dispName, okDisp := spellTimerLookupJSONField(subObj, "displayName"); okDisp {
					if s, okStr := parseSpellTimerLenientString(dispName); okStr && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
				return ""
			}
			rawS1 = extractSpell("summonerSpellOne")
			rawS2 = extractSpell("summonerSpellTwo")
		}
	}

	s1, _ := canonicalSpellTimerKey(rawS1)
	s2, _ := canonicalSpellTimerKey(rawS2)
	rawChampName := getStr("rawChampionName")
	champName := getStr("championName")
	champKey := extractSpellTimerChampionKey(rawChampName)
	if champKey == "" {
		champKey = champName
	}

	return spellTimerLivePlayer{
		RiotID:          getStr("riotId"),
		RiotIDGameName:  getStr("riotIdGameName"),
		RiotIDTagLine:   getStr("riotIdTagLine"),
		SummonerName:    getStr("summonerName"),
		Team:            strings.ToUpper(getStr("team")),
		RawChampionName: rawChampName,
		ChampionKey:     champKey,
		ChampionName:    champName,
		Level:           level,
		Position:        strings.ToUpper(getStr("position")),
		Items:           items,
		ItemSlots:       itemSlots,
		Keystone:        keystone,
		PrimaryRuneTree: primaryTree,
		SecondaryTree:   secondaryTree,
		RawSpells:       [2]string{rawS1, rawS2},
		Spells:          [2]string{s1, s2},
	}, true
}

// extractSpellTimerChampionKey 从 rawChampionName（如 game_character_displayname_MonkeyKing）提取英雄键。
func extractSpellTimerChampionKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{
		"game_character_displayname_",
		"game_character_name_",
		"character_displayname_",
		"character_name_",
	} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	if idx := strings.Index(lower, "_displayname_"); idx >= 0 {
		if rest := strings.TrimSpace(s[idx+len("_displayname_"):]); rest != "" {
			return rest
		}
	}
	return s
}

// lookupBundledChampionIDByName 在内置 173 英雄中文名映射中按名称/称号查找英雄 ID（不依赖外部目录热身）。
func lookupBundledChampionIDByName(championName string) int64 {
	want := strings.TrimSpace(championName)
	if want == "" {
		return 0
	}
	state := readBundledChampionNames()
	for id, name := range state.names {
		if strings.EqualFold(strings.TrimSpace(name), want) {
			return id
		}
	}
	return 0
}

// spellTimerChampionIDResolution 记录单个敌人的英雄 ID 解析结果与命中步骤。
type spellTimerChampionIDResolution struct {
	ID   int64
	Step string
}

// resolveSpellTimerEnemyChampionIDs 按固定顺序为全体敌人解析唯一英雄 ID：
// a. LCU session 的英雄 ID 对应的英雄键
// b. rawChampionName 提取的键
// c. championName 与 NameZH、TitleZH、NameEN（及内置中文名表）比对
// d. 仅剩一个敌人未对上且 session 敌方列表仅剩一个未用 ID 时，用该剩余 ID 补齐
// 一个 ID 绝不分配给两个敌人。
func resolveSpellTimerEnemyChampionIDs(
	enemies []spellTimerLivePlayer,
	meta spellTimerSessionMeta,
	lookupByKey func(string) int64,
	lookupByName func(string) int64,
) []spellTimerChampionIDResolution {
	out := make([]spellTimerChampionIDResolution, len(enemies))
	used := make(map[int64]bool, len(enemies))

	claim := func(i int, id int64, step string) bool {
		if id <= 0 || used[id] {
			return false
		}
		used[id] = true
		out[i] = spellTimerChampionIDResolution{ID: id, Step: step}
		return true
	}

	for i, p := range enemies {
		// a. LCU session 的英雄 ID 对应的英雄键
		if key := strings.ToLower(strings.TrimSpace(p.ChampionKey)); key != "" {
			if claim(i, meta.EnemyChampionIDs[key], "session_key") {
				continue
			}
		}
		if rawKey := strings.ToLower(extractSpellTimerChampionKey(p.RawChampionName)); rawKey != "" {
			if claim(i, meta.EnemyChampionIDs[rawKey], "session_key") {
				continue
			}
		}

		// b. rawChampionName 提取的键
		rawKey := extractSpellTimerChampionKey(p.RawChampionName)
		if rawKey == "" {
			rawKey = strings.TrimSpace(p.ChampionKey)
		}
		if rawKey != "" && lookupByKey != nil {
			if claim(i, lookupByKey(rawKey), "raw_key") {
				continue
			}
		}

		// c. championName 与 NameZH、TitleZH、NameEN 比对（championMeta 未加载时回退内置表）
		if name := strings.TrimSpace(p.ChampionName); name != "" {
			var id int64
			if lookupByName != nil {
				id = lookupByName(name)
			}
			if id <= 0 {
				id = lookupBundledChampionIDByName(name)
			}
			if claim(i, id, "champion_name") {
				continue
			}
		}
	}

	// d. 只剩一个敌人没对上时，用 session 里剩下的那个敌方英雄 ID
	var unresolved []int
	for i := range out {
		if out[i].ID <= 0 {
			unresolved = append(unresolved, i)
		}
	}
	if len(unresolved) == 1 {
		var remaining []int64
		seenRem := make(map[int64]bool)
		for _, ref := range meta.EnemyRosterMeta {
			if ref.ChampionID > 0 && !used[ref.ChampionID] && !seenRem[ref.ChampionID] {
				seenRem[ref.ChampionID] = true
				remaining = append(remaining, ref.ChampionID)
			}
		}
		if len(remaining) == 1 {
			claim(unresolved[0], remaining[0], "session_remaining")
		}
	}

	return out
}

// truncateSpellTimerDiagString 截断诊断字符串至最大 rune 长度，避免日志过长。
func truncateSpellTimerDiagString(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || len(s) == 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// extractSpellTimerSpellAssetKey 从 rawDisplayName 中提取用于查找技能图标的标准键（含惩戒等未计时技能）。
func extractSpellTimerSpellAssetKey(raw string) string {
	if key, ok := canonicalSpellTimerKey(raw); ok {
		return key
	}
	for _, k := range []string{"SummonerSmite", "SummonerTeleport", "SummonerFlash", "SummonerDot", "SummonerBarrier", "SummonerExhaust", "SummonerHeal", "SummonerHaste", "SummonerBoost"} {
		if strings.Contains(raw, k) {
			return k
		}
	}
	return ""
}

// selectSpellTimerEnemies 根据当前玩家身份（优先 LCU riotId，其次 activeplayername）筛选出 1~5 名敌方玩家。
func selectSpellTimerEnemies(players []spellTimerLivePlayer, selfIdentityCandidates []string, activePlayerName string) (selfTeam string, enemies []spellTimerLivePlayer) {
	if len(players) == 0 {
		return "", nil
	}
	matchByCandidates := func(cands []string) string {
		want := make(map[string]bool)
		for _, c := range cands {
			for _, k := range normalizeLiveClientPlayerName(c) {
				want[k] = true
			}
		}
		if len(want) == 0 {
			return ""
		}
		for _, p := range players {
			keys := spellTimerPlayerIdentityKeys(p)
			for _, k := range keys {
				if want[k] {
					return p.Team
				}
			}
		}
		return ""
	}

	selfTeam = matchByCandidates(selfIdentityCandidates)
	if selfTeam == "" && strings.TrimSpace(activePlayerName) != "" {
		selfTeam = matchByCandidates([]string{activePlayerName})
	}
	if selfTeam == "" {
		return "", nil
	}
	for _, p := range players {
		if p.Team == "" || p.Team == selfTeam {
			continue
		}
		enemies = append(enemies, p)
		if len(enemies) == 5 {
			break
		}
	}
	return selfTeam, enemies
}

func spellTimerPlayerIdentityKeys(p spellTimerLivePlayer) []string {
	var out []string
	add := func(v string) {
		out = append(out, normalizeLiveClientPlayerName(v)...)
	}
	add(p.RiotID)
	add(p.SummonerName)
	if p.RiotIDGameName != "" {
		add(p.RiotIDGameName)
		if p.RiotIDTagLine != "" {
			add(p.RiotIDGameName + "#" + p.RiotIDTagLine)
		}
	}
	return out
}

// toSpellTimerTrackedEnemy 将 liveclient 玩家信息转换为 tracker 需要的敌方结构。
func toSpellTimerTrackedEnemy(id int, p spellTimerLivePlayer) spellTimerTrackedEnemy {
	return spellTimerTrackedEnemy{
		ID:        id,
		Champion:  p.ChampionKey,
		Level:     p.Level,
		Items:     append([]int(nil), p.Items...),
		Cosmic:    spellTimerCosmicUnknown,
		Keystone:  p.Keystone,
		Unsealed:  p.Keystone == spellTimerSpellbook,
		Spells:    p.Spells,
		Position:  p.Position,
		RuneTrees: [2]int{p.PrimaryRuneTree, p.SecondaryTree},
	}
}

// buildSpellTimerFaceTemplate 从英雄头像原始字节生成 24x24 遮罩归一化向量（四周各裁 5%）。
func buildSpellTimerFaceTemplate(pngBytes []byte) ([]float32, error) {
	img, _, err := image.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, err
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	b := v.Bounds
	dx := int(math.Round(float64(b.Dx()) * 0.05))
	dy := int(math.Round(float64(b.Dy()) * 0.05))
	crop := image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy).Intersect(b)
	if crop.Dx() < 4 || crop.Dy() < 4 {
		crop = b
	}
	return newSpellTimerFace(resizeSpellTimer(v, crop, spellTimerFaceN, spellTimerLuma)), nil
}

// decodeSpellTimerIconView 将图标 PNG/JPEG 字节解码为 MayhemPixelView。
func decodeSpellTimerIconView(imgBytes []byte) (*MayhemPixelView, error) {
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, err
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	return &v, nil
}

// spellTimerSpectatorResult 为外服 spectator-v5 返回的敌方星界洞悉结果（按 championID 映射）。
type spellTimerSpectatorResult struct {
	ByChampionID map[int64]spellTimerCosmic
}

// fetchSpellTimerSpectatorPerks 外服开局后台请求一次 spectator-v5，按英雄+队伍取完整 perkIds，一并确认所有符文与属性碎片。
// 失败静默返回 nil，不重试。
func (a *app) fetchSpellTimerSpectatorPerks(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerEnemyPerks {
	if a == nil || a.riot == nil || strings.TrimSpace(region) == "" || strings.TrimSpace(selfPUUID) == "" {
		return nil
	}
	provider := a.riot.forPlatform(region)
	if provider == nil {
		return nil
	}
	var payload struct {
		Participants []struct {
			TeamID     int64  `json:"teamId"`
			ChampionID int64  `json:"championId"`
			PUUID      string `json:"puuid"`
			Perks      struct {
				PerkIDs []int64 `json:"perkIds"`
			} `json:"perks"`
		} `json:"participants"`
	}
	path := "/lol/spectator/v5/active-games/by-summoner/" + url.PathEscape(strings.TrimSpace(selfPUUID))
	if err := provider.get(ctx, provider.platformHost(), path, nil, &payload); err != nil {
		return nil
	}
	if selfTeamID == 0 {
		for _, p := range payload.Participants {
			if strings.EqualFold(strings.TrimSpace(p.PUUID), strings.TrimSpace(selfPUUID)) && p.TeamID != 0 {
				selfTeamID = p.TeamID
				break
			}
		}
	}
	if selfTeamID == 0 {
		return nil
	}
	out := make(map[int64]spellTimerEnemyPerks, 5)
	for _, p := range payload.Participants {
		if p.TeamID == 0 || p.TeamID == selfTeamID || p.ChampionID <= 0 || len(p.Perks.PerkIDs) == 0 {
			continue
		}
		out[p.ChampionID] = spellTimerPerksFromIDs(p.Perks.PerkIDs, "spectator")
	}
	return out
}

// fetchSpellTimerSpectatorCosmic 兼容旧接口：基于同一次 spectator-v5 请求返回星界洞悉结论。
func (a *app) fetchSpellTimerSpectatorCosmic(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic {
	perksByChamp := a.fetchSpellTimerSpectatorPerks(ctx, region, selfPUUID, selfTeamID)
	if len(perksByChamp) == 0 {
		return nil
	}
	out := make(map[int64]spellTimerCosmic, len(perksByChamp))
	for cid, p := range perksByChamp {
		out[cid] = p.Cosmic
	}
	return out
}

// lookupCachedSpellTimerCosmicFromMatches 纯只读检查近期战绩缓存（绝不触发网络请求）。
// 工单第 4 节规则：同英雄、主副系相同、至少 3 场且每场都带 8347 -> 按「有」算；其余全部返回未知。
func lookupCachedSpellTimerCosmicFromMatches(matches []gameplayMatch, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
	if championID <= 0 || primaryStyleID <= 0 || subStyleID <= 0 {
		return spellTimerCosmicUnknown, ""
	}
	matched := 0
	for _, m := range matches {
		for _, p := range m.Participants {
			if p.ChampionID != championID {
				continue
			}
			if p.PrimaryStyleID != primaryStyleID || p.SubStyleID != subStyleID {
				continue
			}
			has8347 := false
			for _, perk := range p.PerkIDs {
				if perk == spellTimerCosmicInsightPerkID {
					has8347 = true
					break
				}
			}
			if !has8347 {
				return spellTimerCosmicUnknown, ""
			}
			matched++
			break
		}
	}
	if matched >= 3 {
		return spellTimerCosmicYes, "history"
	}
	return spellTimerCosmicUnknown, ""
}

// lookupCachedSpellTimerPerks 只读查询内存中的 livePlayerMatchCache，一并确认所有符文与属性碎片，绝不发任何请求。
func (a *app) lookupCachedSpellTimerPerks(playerRefs []string, championID, primaryStyleID, subStyleID int64) spellTimerEnemyPerks {
	if a == nil || championID <= 0 || primaryStyleID <= 0 || subStyleID <= 0 || len(playerRefs) == 0 {
		return spellTimerEnemyPerks{}
	}
	wantRefs := make(map[string]bool, len(playerRefs))
	for _, ref := range playerRefs {
		if r := strings.TrimSpace(ref); r != "" {
			wantRefs[r] = true
		}
	}
	if len(wantRefs) == 0 {
		return spellTimerEnemyPerks{}
	}

	a.livePlayerMatchesMu.Lock()
	var matched []gameplayMatch
	for key, entry := range a.livePlayerMatchCache {
		if len(entry.Matches) == 0 {
			continue
		}
		parts := strings.Split(key, "\x00")
		hit := false
		for _, part := range parts {
			if wantRefs[part] {
				hit = true
				break
			}
		}
		if hit {
			matched = append(matched, entry.Matches...)
		}
	}
	a.livePlayerMatchesMu.Unlock()

	if len(matched) == 0 {
		return spellTimerEnemyPerks{}
	}
	return lookupCachedSpellTimerPerksFromMatches(matched, championID, primaryStyleID, subStyleID)
}

// lookupCachedSpellTimerCosmic 只读查询内存中的 livePlayerMatchCache，不发任何请求。
func (a *app) lookupCachedSpellTimerCosmic(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
	perks := a.lookupCachedSpellTimerPerks(playerRefs, championID, primaryStyleID, subStyleID)
	if perks.Cosmic == spellTimerCosmicYes {
		return spellTimerCosmicYes, perks.Source
	}
	return spellTimerCosmicUnknown, ""
}
