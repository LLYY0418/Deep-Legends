package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// opggMCPPath 为 OP.GG 公开 MCP JSON-RPC 端点路径。
	opggMCPPath = "/mcp"
	// opggMCPMaxBytes 限制单次 MCP 响应体读取上限，防止异常响应撑爆内存。
	opggMCPMaxBytes = 2 << 20
	// opggMCPSynergyTTL 与 opggMCPSynergyTimeout 控制英雄协同查询的内存缓存与超时预算。
	opggMCPSynergyTTL     = 30 * time.Minute
	opggMCPSynergyTimeout = 2500 * time.Millisecond
	// opggMCPMatchupTTL 与 opggMCPMatchupTimeout 控制对位指南的内存+磁盘缓存与超时预算。
	opggMCPMatchupTTL     = 6 * time.Hour
	opggMCPMatchupStale   = 6 * time.Hour
	opggMCPMatchupTimeout = 3500 * time.Millisecond
	// opggMCPParseMaxDepth 限制递归下降解析最大嵌套深度，防止畸形输入导致栈溢出。
	opggMCPParseMaxDepth = 64
)

// opggMCPSynergy 表示 OP.GG MCP lol_get_champion_synergies 返回的单条 2v2 英雄协同统计。
type opggMCPSynergy struct {
	ChampionID          int64   `json:"champion_id"`
	ChampionName        string  `json:"champion_name"`
	Position            string  `json:"position"`
	SynergyChampionID   int64   `json:"synergy_champion_id"`
	SynergyChampionName string  `json:"synergy_champion_name"`
	SynergyPosition     string  `json:"synergy_position"`
	ScoreRank           int     `json:"score_rank"`
	Score               float64 `json:"score"`
	Play                int     `json:"play"`
	Win                 int     `json:"win"`
	WinRate             float64 `json:"win_rate"`
}

// opggMCPCounter 表示对位指南中的单条英雄交手胜率与场次。
type opggMCPCounter struct {
	ChampionID   int64  `json:"champion_id"`
	ChampionName string `json:"champion_name"`
	Play         int    `json:"play"`
	Win          int    `json:"win"`
}

// opggMCPGameLength 表示对位在不同对局时长区间的胜率走势。
type opggMCPGameLength struct {
	GameLength int     `json:"game_length"`
	Rate       float64 `json:"rate"`
	Average    float64 `json:"average"`
	Rank       int     `json:"rank"`
}

// opggMCPRune 表示对位指南中的一套完整 9 符文配置与统计数据。
type opggMCPRune struct {
	ID               int64   `json:"id"`
	PrimaryPageID    int64   `json:"primary_page_id"`
	PrimaryRuneIDs   []int64 `json:"primary_rune_ids"`
	SecondaryPageID  int64   `json:"secondary_page_id"`
	SecondaryRuneIDs []int64 `json:"secondary_rune_ids"`
	StatModIDs       []int64 `json:"stat_mod_ids"`
	Play             int     `json:"play"`
	Win              int     `json:"win"`
	PickRate         float64 `json:"pick_rate"`
}

// opggMCPItemGroup 表示对位指南中的出门装、鞋子、核心装或召唤师技能组合。
type opggMCPItemGroup struct {
	IDs      []int64 `json:"ids"`
	Play     int     `json:"play"`
	Win      int     `json:"win"`
	PickRate float64 `json:"pick_rate"`
}

// opggMCPLaneMatchupGuide 表示 OP.GG MCP lol_get_lane_matchup_guide 解析后的对位完整指南。
type opggMCPLaneMatchupGuide struct {
	Counters                      []opggMCPCounter    `json:"counters"`
	LaneAdvantageChampion         string              `json:"lane_advantage_champion"`
	LaneSoloKillAdvantageChampion string              `json:"lane_solo_kill_advantage_champion"`
	GameLengths                   []opggMCPGameLength `json:"game_lengths"`
	Runes                         []opggMCPRune       `json:"runes"`
	StarterItems                  []opggMCPItemGroup  `json:"starter_items"`
	Boots                         []opggMCPItemGroup  `json:"boots"`
	CoreItems                     []opggMCPItemGroup  `json:"core_items"`
	SummonerSpells                []opggMCPItemGroup  `json:"summoner_spells"`
}

// opggMCPClient 封装面向 mcp-api.op.gg 的公开只读 JSON-RPC 2.0 客户端。
// 复用 championProvider 的安全 HTTP 客户端、域名白名单、功能开关与缓存体系，不发送任何本机凭据或 Cookie。
type opggMCPClient struct {
	provider       *championProvider
	cache          *championDataCache
	endpointURL    string       // 留空走默认 https://mcp-api.op.gg/mcp，仅限单测注入本地 httptest 地址
	httpClient     *http.Client // 留空复用 provider.httpClient()
	synergyTimeout time.Duration
	matchupTimeout time.Duration
}

// 包级按 championProvider 指针隔离的懒加载客户端表，无需改动 champions.go 或 app 结构体即可保证多实例与单测隔离。
var (
	opggMCPRegistryMu sync.Mutex
	opggMCPRegistry   = map[*championProvider]*opggMCPClient{}
)

// newOPGGMCPClient 创建独立绑定到指定 championProvider 的 OP.GG MCP 客户端。
func newOPGGMCPClient(provider *championProvider) *opggMCPClient {
	if provider == nil {
		provider = newChampionProvider()
	}
	cache := provider.cache
	if cache == nil {
		cache = newChampionDataCache(nil)
	}
	return &opggMCPClient{
		provider: provider,
		cache:    cache,
	}
}

// opggMCPClientFor 返回当前 app 关联的 OP.GG MCP 客户端（按 championProvider 实例隔离）。
func (a *app) opggMCPClientFor() *opggMCPClient {
	provider := a.championDataProvider()
	opggMCPRegistryMu.Lock()
	defer opggMCPRegistryMu.Unlock()
	if existing, ok := opggMCPRegistry[provider]; ok && existing != nil {
		return existing
	}
	// 防御测试场景无限累积指针：超上限时清理旧条目，生产环境仅常驻单个 provider。
	if len(opggMCPRegistry) >= 64 {
		opggMCPRegistry = make(map[*championProvider]*opggMCPClient, 8)
	}
	client := newOPGGMCPClient(provider)
	opggMCPRegistry[provider] = client
	return client
}

// bindOPGGMCPClientForProvider 仅供同包测试为指定 provider 绑定自定义 MCP 客户端并返回清理函数。
func bindOPGGMCPClientForProvider(provider *championProvider, client *opggMCPClient) func() {
	opggMCPRegistryMu.Lock()
	previous, had := opggMCPRegistry[provider]
	opggMCPRegistry[provider] = client
	opggMCPRegistryMu.Unlock()
	return func() {
		opggMCPRegistryMu.Lock()
		if had {
			opggMCPRegistry[provider] = previous
		} else {
			delete(opggMCPRegistry, provider)
		}
		opggMCPRegistryMu.Unlock()
	}
}

// endpoint 解析并校验本次 MCP 请求的目标地址；生产环境强校验 opggMCPHost 白名单。
func (c *opggMCPClient) resolveEndpoint() (string, error) {
	if c == nil || c.provider == nil {
		return "", errors.New("opgg mcp client unavailable")
	}
	if gate := featureGateForChampionHost(opggMCPHost); gate != "" && !c.provider.featureGates.enabled(gate) {
		return "", fmt.Errorf("%s data source disabled by feature gate", gate)
	}
	raw := strings.TrimSpace(c.endpointURL)
	if raw == "" {
		if !allowedChampionHost(opggMCPHost) {
			return "", errors.New("opgg mcp host rejected")
		}
		return "https://" + opggMCPHost + opggMCPPath, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return "", errors.New("opgg mcp endpoint invalid")
	}
	host := strings.ToLower(parsed.Hostname())
	// 允许白名单域名走 HTTPS，或本地回环地址供离线 httptest 单测使用。
	isLoopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if !isLoopback && (!strings.EqualFold(parsed.Scheme, "https") || !allowedChampionHost(host)) {
		return "", errors.New("opgg mcp endpoint host rejected")
	}
	return parsed.String(), nil
}

// callTool 以 JSON-RPC 2.0 协议调用 OP.GG MCP 指定工具，并返回 content[0].text 原始文本。
func (c *opggMCPClient) callTool(ctx context.Context, toolName string, arguments map[string]any, timeout time.Duration) (string, error) {
	endpoint, err := c.resolveEndpoint()
	if err != nil {
		return "", err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": arguments,
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	// 严格只带公开协议头，绝不附带 Cookie、客户端令牌或任何玩家身份头。
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "Deep-Legends/"+version)

	baseClient := c.httpClient
	if baseClient == nil {
		baseClient = c.provider.httpClient()
	}
	httpClient := *baseClient
	httpClient.Jar = nil
	if timeout > 0 {
		httpClient.Timeout = timeout
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("opgg mcp redirect rejected")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("opgg mcp unavailable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("opgg mcp returned HTTP %d", resp.StatusCode)
	}
	raw, err := readLimited(resp.Body, opggMCPMaxBytes)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", errors.New("opgg mcp returned empty body")
	}
	return extractOPGGMCPResultText(raw)
}

// extractOPGGMCPResultText 兼容标准 JSON 响应与 text/event-stream（SSE data: 行）两种 MCP 传输封包，提取正文文本。
func extractOPGGMCPResultText(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	var envelopeBytes []byte
	if bytes.HasPrefix(trimmed, []byte("{")) {
		envelopeBytes = trimmed
	} else {
		// 扫描 SSE 帧中的 data: 行，取最后一条包含 JSON-RPC 对象的负载。
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			candidate := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			if bytes.HasPrefix(candidate, []byte("{")) {
				envelopeBytes = candidate
			}
		}
	}
	if len(envelopeBytes) == 0 {
		return "", errors.New("opgg mcp response missing json-rpc payload")
	}
	var envelope struct {
		Result *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(envelopeBytes, &envelope); err != nil {
		return "", fmt.Errorf("opgg mcp invalid json-rpc envelope: %w", err)
	}
	if envelope.Error != nil {
		return "", fmt.Errorf("opgg mcp rpc error %d: %s", envelope.Error.Code, envelope.Error.Message)
	}
	if envelope.Result == nil || envelope.Result.IsError {
		return "", errors.New("opgg mcp tool returned error")
	}
	for _, item := range envelope.Result.Content {
		if strings.TrimSpace(item.Text) != "" {
			return item.Text, nil
		}
	}
	return "", errors.New("opgg mcp result has no text content")
}

// fetchChampionSynergies 调用 lol_get_champion_synergies 获取某英雄在指定分路与队友分路的 2v2 真实协同数据。
// 采用 30 分钟内存缓存与 2.5s 超时预算；失败时静默返回空切片，绝不阻塞调用方。
func (c *opggMCPClient) fetchChampionSynergies(ctx context.Context, championID int64, myPosition, synergyPosition string) ([]opggMCPSynergy, error) {
	myPos := normalizeCanonicalLane(myPosition)
	synPos := normalizeCanonicalLane(synergyPosition)
	champName := c.championMCPName(championID)
	if champName == "" || myPos == "" || synPos == "" {
		return []opggMCPSynergy{}, nil
	}
	timeout := c.synergyTimeout
	if timeout <= 0 {
		timeout = opggMCPSynergyTimeout
	}
	cacheKey := fmt.Sprintf("v1|%s|synergies|%d|%s|%s", opggMCPHost, championID, myPos, synPos)
	load := func(loadCtx context.Context) ([]byte, error) {
		text, err := c.callTool(loadCtx, "lol_get_champion_synergies", map[string]any{
			"champion":         champName,
			"my_position":      myPos,
			"synergy_position": synPos,
		}, timeout)
		if err != nil {
			return nil, err
		}
		parsed, err := parseOPGGMCPText(text)
		if err != nil {
			return nil, err
		}
		synergies := extractOPGGMCPSynergies(parsed)
		return json.Marshal(synergies)
	}
	var raw []byte
	var err error
	if c.cache != nil {
		raw, err = c.cache.load(ctx, cacheKey, opggMCPSynergyTTL, 0, false, load)
	} else {
		raw, err = load(ctx)
	}
	if err != nil || len(raw) == 0 {
		return []opggMCPSynergy{}, err
	}
	var result []opggMCPSynergy
	if unmarshalErr := json.Unmarshal(raw, &result); unmarshalErr != nil {
		return []opggMCPSynergy{}, unmarshalErr
	}
	if result == nil {
		result = []opggMCPSynergy{}
	}
	return result, nil
}

// fetchLaneMatchupGuide 调用 lol_get_lane_matchup_guide 获取 1v1 对位深度战术指南。
// 采用 6 小时内存 + 本地磁盘缓存（复用已声明的 champion-data 公开缓存目录，不含玩家身份）与 3.5s 超时预算。
func (c *opggMCPClient) fetchLaneMatchupGuide(ctx context.Context, myChampionID, opponentChampionID int64, position string) (*opggMCPLaneMatchupGuide, error) {
	pos := normalizeCanonicalLane(position)
	myName := c.championMCPName(myChampionID)
	oppName := c.championMCPName(opponentChampionID)
	if myName == "" || oppName == "" || pos == "" {
		return nil, errors.New("invalid matchup parameters")
	}
	timeout := c.matchupTimeout
	if timeout <= 0 {
		timeout = opggMCPMatchupTimeout
	}
	// 使用 v1|op.gg| 前缀使缓存复用 champion-data 白名单公开信封落盘，不新增额外存储目录。
	cacheKey := fmt.Sprintf("v1|%s|mcp-lane-matchup|%d|%d|%s", opggPageHost, myChampionID, opponentChampionID, pos)
	load := func(loadCtx context.Context) ([]byte, error) {
		text, err := c.callTool(loadCtx, "lol_get_lane_matchup_guide", map[string]any{
			"my_champion":       myName,
			"opponent_champion": oppName,
			"position":          pos,
		}, timeout)
		if err != nil {
			return nil, err
		}
		parsed, err := parseOPGGMCPText(text)
		if err != nil {
			return nil, err
		}
		guide, err := decodeOPGGMCPLaneMatchupGuide(parsed)
		if err != nil {
			return nil, err
		}
		return json.Marshal(guide)
	}
	var raw []byte
	var err error
	if c.cache != nil {
		raw, err = c.cache.load(ctx, cacheKey, opggMCPMatchupTTL, opggMCPMatchupStale, true, load)
	} else {
		raw, err = load(ctx)
	}
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var guide opggMCPLaneMatchupGuide
	if unmarshalErr := json.Unmarshal(raw, &guide); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	return &guide, nil
}

// extractOPGGMCPSynergies 将解析后的任意结构转换为强类型协同切片。
func extractOPGGMCPSynergies(parsed any) []opggMCPSynergy {
	root, ok := parsed.(map[string]any)
	if !ok {
		return []opggMCPSynergy{}
	}
	dataNode := root
	if nested, ok := root["data"].(map[string]any); ok {
		dataNode = nested
	}
	rawList, ok := dataNode["synergies"]
	if !ok {
		return []opggMCPSynergy{}
	}
	encoded, err := json.Marshal(rawList)
	if err != nil {
		return []opggMCPSynergy{}
	}
	var rows []opggMCPSynergy
	if json.Unmarshal(encoded, &rows) != nil {
		return []opggMCPSynergy{}
	}
	return rows
}

// decodeOPGGMCPLaneMatchupGuide 将解析后的对位响应映射为强类型 opggMCPLaneMatchupGuide。
func decodeOPGGMCPLaneMatchupGuide(parsed any) (*opggMCPLaneMatchupGuide, error) {
	root, ok := parsed.(map[string]any)
	if !ok {
		return nil, errors.New("opgg mcp matchup payload is not an object")
	}
	dataNode := root
	if nested, ok := root["data"].(map[string]any); ok {
		dataNode = nested
	}
	encoded, err := json.Marshal(dataNode)
	if err != nil {
		return nil, err
	}
	var guide opggMCPLaneMatchupGuide
	if err := json.Unmarshal(encoded, &guide); err != nil {
		return nil, err
	}
	return &guide, nil
}

// parseOPGGMCPText 通用解析 OP.GG MCP 工具返回的文本负载：
// 1. 若以 '{' 或 '[' 开头，直接按标准 JSON 反序列化；
// 2. 否则解析顶部 `class Name: field1,field2,...` 声明并递归下降解析类构造表达式，
// 产出与 JSON 等价的 map[string]any / []any / string / float64 / bool / nil 结构。
func parseOPGGMCPText(text string) (any, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, errors.New("empty opgg mcp text")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var value any
		if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
			return nil, fmt.Errorf("parse opgg mcp json: %w", err)
		}
		return value, nil
	}
	classes := make(map[string][]string)
	pos := 0
	for pos < len(trimmed) {
		// 跳过行间空白
		for pos < len(trimmed) && (trimmed[pos] == ' ' || trimmed[pos] == '\t' || trimmed[pos] == '\r' || trimmed[pos] == '\n') {
			pos++
		}
		if !strings.HasPrefix(trimmed[pos:], "class ") {
			break
		}
		lineEnd := strings.IndexByte(trimmed[pos:], '\n')
		var line string
		if lineEnd < 0 {
			line = trimmed[pos:]
			pos = len(trimmed)
		} else {
			line = trimmed[pos : pos+lineEnd]
			pos += lineEnd + 1
		}
		decl := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "class "))
		colon := strings.IndexByte(decl, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("invalid opgg mcp class declaration: %q", line)
		}
		className := strings.TrimSpace(decl[:colon])
		rawFields := strings.TrimSpace(decl[colon+1:])
		var fields []string
		if rawFields != "" {
			for _, field := range strings.Split(rawFields, ",") {
				if name := strings.TrimSpace(field); name != "" {
					fields = append(fields, name)
				}
			}
		}
		classes[className] = fields
	}
	parser := &opggMCPDSLParser{
		src:     trimmed,
		pos:     pos,
		classes: classes,
	}
	value, err := parser.parseValue(0)
	if err != nil {
		return nil, err
	}
	parser.skipWS()
	if parser.pos < len(parser.src) {
		return nil, fmt.Errorf("unexpected trailing token at offset %d", parser.pos)
	}
	return value, nil
}

type opggMCPDSLParser struct {
	src     string
	pos     int
	classes map[string][]string
}

func (p *opggMCPDSLParser) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *opggMCPDSLParser) parseValue(depth int) (any, error) {
	if depth > opggMCPParseMaxDepth {
		return nil, errors.New("opgg mcp expression nesting too deep")
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of opgg mcp text")
	}
	ch := p.src[p.pos]
	switch {
	case ch == '"':
		return p.parseQuotedString('"')
	case ch == '\'':
		return p.parseQuotedString('\'')
	case ch == '[':
		return p.parseList(depth + 1)
	case ch == '{':
		return p.parseObject(depth + 1)
	case ch == '-' || (ch >= '0' && ch <= '9'):
		return p.parseNumber()
	case isOPGGIdentStart(ch):
		return p.parseIdentOrConstructor(depth + 1)
	default:
		return nil, fmt.Errorf("unexpected character %q at offset %d", ch, p.pos)
	}
}

func (p *opggMCPDSLParser) parseQuotedString(quote byte) (string, error) {
	start := p.pos
	p.pos++ // 跳过起始引号
	escaped := false
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if escaped {
			escaped = false
			p.pos++
			continue
		}
		if ch == '\\' {
			escaped = true
			p.pos++
			continue
		}
		if ch == quote {
			raw := p.src[start : p.pos+1]
			p.pos++
			if quote == '"' {
				var out string
				if err := json.Unmarshal([]byte(raw), &out); err != nil {
					return "", fmt.Errorf("invalid string literal at offset %d: %w", start, err)
				}
				return out, nil
			}
			// 兼容单引号字符串字面量
			inner := raw[1 : len(raw)-1]
			return strings.NewReplacer(`\'`, `'`, `\\`, `\`, `\n`, "\n", `\t`, "\t", `\r`, "\r").Replace(inner), nil
		}
		p.pos++
	}
	return "", fmt.Errorf("unterminated string literal at offset %d", start)
}

func (p *opggMCPDSLParser) parseList(depth int) ([]any, error) {
	p.pos++ // 跳过 '['
	items := []any{}
	for {
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated list in opgg mcp text")
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return items, nil
		}
		item, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			return items, nil
		}
		return nil, fmt.Errorf("expected ',' or ']' at offset %d", p.pos)
	}
}

func (p *opggMCPDSLParser) parseObject(depth int) (map[string]any, error) {
	p.pos++ // 跳过 '{'
	obj := map[string]any{}
	for {
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated object in opgg mcp text")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return obj, nil
		}
		var key string
		var err error
		if p.src[p.pos] == '"' || p.src[p.pos] == '\'' {
			key, err = p.parseQuotedString(p.src[p.pos])
		} else if isOPGGIdentStart(p.src[p.pos]) {
			key = p.readIdent()
		} else {
			return nil, fmt.Errorf("expected object key at offset %d", p.pos)
		}
		if err != nil {
			return nil, err
		}
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("expected ':' after key %q at offset %d", key, p.pos)
		}
		p.pos++
		val, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		obj[key] = val
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return obj, nil
		}
		return nil, fmt.Errorf("expected ',' or '}' at offset %d", p.pos)
	}
}

func (p *opggMCPDSLParser) parseNumber() (float64, error) {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
	}
	digits := 0
	for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
		p.pos++
		digits++
	}
	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		p.pos++
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
			digits++
		}
	}
	if digits == 0 {
		return 0, fmt.Errorf("invalid number at offset %d", start)
	}
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		expDigits := 0
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
			expDigits++
		}
		if expDigits == 0 {
			return 0, fmt.Errorf("invalid exponent at offset %d", start)
		}
	}
	val, err := strconv.ParseFloat(p.src[start:p.pos], 64)
	if err != nil {
		return 0, fmt.Errorf("parse number %q: %w", p.src[start:p.pos], err)
	}
	return val, nil
}

func (p *opggMCPDSLParser) parseIdentOrConstructor(depth int) (any, error) {
	ident := p.readIdent()
	p.skipWS()
	if p.pos < len(p.src) && p.src[p.pos] == '(' {
		p.pos++ // 跳过 '('
		fields, declared := p.classes[ident]
		result := make(map[string]any, len(fields))
		argIdx := 0
		for {
			p.skipWS()
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("unterminated constructor %s", ident)
			}
			if p.src[p.pos] == ')' {
				p.pos++
				return result, nil
			}
			// 兼容关键字参数 name=value 以及标准位置参数
			namedKey := ""
			if isOPGGIdentStart(p.src[p.pos]) {
				saved := p.pos
				cand := p.readIdent()
				p.skipWS()
				if p.pos < len(p.src) && p.src[p.pos] == '=' {
					namedKey = cand
					p.pos++
				} else {
					p.pos = saved
				}
			}
			val, err := p.parseValue(depth)
			if err != nil {
				return nil, err
			}
			if namedKey != "" {
				result[namedKey] = val
			} else if declared && argIdx < len(fields) {
				result[fields[argIdx]] = val
			} else {
				result["_arg"+strconv.Itoa(argIdx)] = val
			}
			argIdx++
			p.skipWS()
			if p.pos < len(p.src) && p.src[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.src) && p.src[p.pos] == ')' {
				p.pos++
				return result, nil
			}
			return nil, fmt.Errorf("expected ',' or ')' in %s at offset %d", ident, p.pos)
		}
	}
	switch ident {
	case "true", "True":
		return true, nil
	case "false", "False":
		return false, nil
	case "null", "None", "nil":
		return nil, nil
	default:
		return ident, nil
	}
}

func (p *opggMCPDSLParser) readIdent() string {
	start := p.pos
	for p.pos < len(p.src) && isOPGGIdentPart(p.src[p.pos]) {
		p.pos++
	}
	return p.src[start:p.pos]
}

func isOPGGIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isOPGGIdentPart(ch byte) bool {
	return isOPGGIdentStart(ch) || (ch >= '0' && ch <= '9')
}

// championMCPName 优先使用内置 173 英雄映射将 ID 转为 OP.GG MCP UPPER_SNAKE_CASE 名称，
// 若为未来新增英雄则回退读取 championProvider.championMeta 中的英文 Key 自动转换。
func (c *opggMCPClient) championMCPName(id int64) string {
	if name := championIDToOPGGMCPName(id); name != "" {
		return name
	}
	if c != nil && c.provider != nil && id > 0 {
		c.provider.mu.Lock()
		key := c.provider.championMeta[int(id)].Key
		c.provider.mu.Unlock()
		if key != "" {
			return dataDragonKeyToOPGGMCPName(key)
		}
	}
	return ""
}

// championIDToOPGGMCPName 将英雄数字 ID 转换为 OP.GG MCP 协议要求的 UPPER_SNAKE_CASE 英雄名。
func championIDToOPGGMCPName(id int64) string {
	key, ok := bundledChampionDataDragonKeys[id]
	if !ok || key == "" {
		return ""
	}
	return dataDragonKeyToOPGGMCPName(key)
}

// dataDragonKeyToOPGGMCPName 将 Data Dragon Key（如 LeeSin、KSante、MonkeyKing、Kaisa）规范转换为 OP.GG MCP 名称。
func dataDragonKeyToOPGGMCPName(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	if mapped, ok := opggMCPChampionNameOverrides[strings.ToLower(trimmed)]; ok {
		return mapped
	}
	runes := []rune(trimmed)
	var b strings.Builder
	b.Grow(len(runes) + 4)
	for i, r := range runes {
		if r == ' ' || r == '-' || r == '\'' || r == '.' {
			if b.Len() > 0 {
				b.WriteByte('_')
			}
			continue
		}
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

// opggMCPChampionNameOverrides 收录带撇号、别名或特殊分词的英雄 Data Dragon Key 到 OP.GG MCP 名称的显式映射。
var opggMCPChampionNameOverrides = map[string]string{
	"aurelionsol":  "AURELION_SOL",
	"belveth":      "BEL_VETH",
	"chogath":      "CHO_GATH",
	"drmundo":      "DR_MUNDO",
	"fiddlesticks": "FIDDLESTICKS",
	"jarvaniv":     "JARVAN_IV",
	"kaisa":        "KAI_SA",
	"khazix":       "KHA_ZIX",
	"kogmaw":       "KOG_MAW",
	"ksante":       "K_SANTE",
	"leblanc":      "LEBLANC",
	"leesin":       "LEE_SIN",
	"masteryi":     "MASTER_YI",
	"missfortune":  "MISS_FORTUNE",
	"monkeyking":   "WUKONG",
	"nunu":         "NUNU",
	"nunuwillump":  "NUNU",
	"reksai":       "REK_SAI",
	"renata":       "RENATA",
	"renataglasc":  "RENATA",
	"tahmkench":    "TAHM_KENCH",
	"twistedfate":  "TWISTED_FATE",
	"velkoz":       "VEL_KOZ",
	"wukong":       "WUKONG",
	"xinzhao":      "XIN_ZHAO",
}

// bundledChampionDataDragonKeys 内置覆盖全部 173 个正数英雄的 Data Dragon Key，
// 确保冷启动离线或未拉取 catalog 时也能准确生成 OP.GG MCP 名称与 Data Dragon 兜底键。
var bundledChampionDataDragonKeys = map[int64]string{
	1:   "Annie",
	2:   "Olaf",
	3:   "Galio",
	4:   "TwistedFate",
	5:   "XinZhao",
	6:   "Urgot",
	7:   "Leblanc",
	8:   "Vladimir",
	9:   "Fiddlesticks",
	10:  "Kayle",
	11:  "MasterYi",
	12:  "Alistar",
	13:  "Ryze",
	14:  "Sion",
	15:  "Sivir",
	16:  "Soraka",
	17:  "Teemo",
	18:  "Tristana",
	19:  "Warwick",
	20:  "Nunu",
	21:  "MissFortune",
	22:  "Ashe",
	23:  "Tryndamere",
	24:  "Jax",
	25:  "Morgana",
	26:  "Zilean",
	27:  "Singed",
	28:  "Evelynn",
	29:  "Twitch",
	30:  "Karthus",
	31:  "Chogath",
	32:  "Amumu",
	33:  "Rammus",
	34:  "Anivia",
	35:  "Shaco",
	36:  "DrMundo",
	37:  "Sona",
	38:  "Kassadin",
	39:  "Irelia",
	40:  "Janna",
	41:  "Gangplank",
	42:  "Corki",
	43:  "Karma",
	44:  "Taric",
	45:  "Veigar",
	48:  "Trundle",
	50:  "Swain",
	51:  "Caitlyn",
	53:  "Blitzcrank",
	54:  "Malphite",
	55:  "Katarina",
	56:  "Nocturne",
	57:  "Maokai",
	58:  "Renekton",
	59:  "JarvanIV",
	60:  "Elise",
	61:  "Orianna",
	62:  "MonkeyKing",
	63:  "Brand",
	64:  "LeeSin",
	67:  "Vayne",
	68:  "Rumble",
	69:  "Cassiopeia",
	72:  "Skarner",
	74:  "Heimerdinger",
	75:  "Nasus",
	76:  "Nidalee",
	77:  "Udyr",
	78:  "Poppy",
	79:  "Gragas",
	80:  "Pantheon",
	81:  "Ezreal",
	82:  "Mordekaiser",
	83:  "Yorick",
	84:  "Akali",
	85:  "Kennen",
	86:  "Garen",
	89:  "Leona",
	90:  "Malzahar",
	91:  "Talon",
	92:  "Riven",
	96:  "KogMaw",
	98:  "Shen",
	99:  "Lux",
	101: "Xerath",
	102: "Shyvana",
	103: "Ahri",
	104: "Graves",
	105: "Fizz",
	106: "Volibear",
	107: "Rengar",
	110: "Varus",
	111: "Nautilus",
	112: "Viktor",
	113: "Sejuani",
	114: "Fiora",
	115: "Ziggs",
	117: "Lulu",
	119: "Draven",
	120: "Hecarim",
	121: "Khazix",
	122: "Darius",
	126: "Jayce",
	127: "Lissandra",
	131: "Diana",
	133: "Quinn",
	134: "Syndra",
	136: "AurelionSol",
	141: "Kayn",
	142: "Zoe",
	143: "Zyra",
	145: "Kaisa",
	147: "Seraphine",
	150: "Gnar",
	154: "Zac",
	157: "Yasuo",
	161: "Velkoz",
	163: "Taliyah",
	164: "Camille",
	166: "Akshan",
	200: "Belveth",
	201: "Braum",
	202: "Jhin",
	203: "Kindred",
	221: "Zeri",
	222: "Jinx",
	223: "TahmKench",
	233: "Briar",
	234: "Viego",
	235: "Senna",
	236: "Lucian",
	238: "Zed",
	240: "Kled",
	245: "Ekko",
	246: "Qiyana",
	254: "Vi",
	266: "Aatrox",
	267: "Nami",
	268: "Azir",
	350: "Yuumi",
	360: "Samira",
	412: "Thresh",
	420: "Illaoi",
	421: "RekSai",
	427: "Ivern",
	429: "Kalista",
	432: "Bard",
	497: "Rakan",
	498: "Xayah",
	516: "Ornn",
	517: "Sylas",
	518: "Neeko",
	523: "Aphelios",
	526: "Rell",
	555: "Pyke",
	711: "Vex",
	777: "Yone",
	799: "Ambessa",
	800: "Mel",
	804: "Yunara",
	805: "Locke",
	875: "Sett",
	876: "Lillia",
	887: "Gwen",
	888: "Renata",
	893: "Aurora",
	895: "Nilah",
	897: "KSante",
	901: "Smolder",
	902: "Milio",
	904: "Zaahen",
	910: "Hwei",
	950: "Naafiri",
}
