package main

// sgp_api.go 通过腾讯国服的 SGP（Service Gateway Proxy）官方网关读取
// 完整对局数据。新版国服客户端的 /lol-match-history/v1/games/{gameId}
// 只返回本人一名参与者，导致概览、队伍分析、构建与“最近一起玩”无数据；
// 参考 LeagueAkari（MIT）的跨区实现改用 SGP：
//
//  1. 从本机客户端读取 entitlements 令牌（GET /entitlements/v1/token）；
//  2. 携带 Bearer 令牌请求所在子服务器的 match-history-query 接口，
//     一次返回整页对局的十人完整数据（Match-V5 风格 JSON）。
//
// 请求只发往固定的腾讯官方域名（*-sgp.lol.qq.com），只携带客户端签发的
// 令牌与被查询的 PUUID，不经过任何第三方服务器。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// tencentSGPServers 映射国服子服务器（rso_platform_id）到 SGP 网关地址，
// 地址表来自 LeagueAkari 内置配置。
var tencentSGPServers = map[string]string{
	"HN1":    "https://hn1-k8s-sgp.lol.qq.com:21019",
	"HN10":   "https://hn10-k8s-sgp.lol.qq.com:21019",
	"TJ100":  "https://tj100-sgp.lol.qq.com:21019",
	"TJ101":  "https://tj101-sgp.lol.qq.com:21019",
	"NJ100":  "https://nj100-sgp.lol.qq.com:21019",
	"GZ100":  "https://gz100-sgp.lol.qq.com:21019",
	"CQ100":  "https://cq100-sgp.lol.qq.com:21019",
	"BGP2":   "https://bgp2-k8s-sgp.lol.qq.com:21019",
	"PBE":    "https://pbe-sgp.lol.qq.com:21019",
	"PREPBE": "https://prepbe-sgp.lol.qq.com:21019",
}

// tencentServerNames 是搜索栏里展示的国服子服务器中文名。
var tencentServerNames = map[string]string{
	"HN1":   "艾欧尼亚",
	"HN10":  "黑色玫瑰",
	"NJ100": "联盟一区",
	"GZ100": "联盟二区",
	"CQ100": "联盟三区",
	"TJ100": "联盟四区",
	"TJ101": "联盟五区",
	"BGP2":  "峡谷之巅",
	"PBE":   "体验服",
}

// tencentServerOrder 控制界面里服务器的展示顺序。
var tencentServerOrder = []string{"HN1", "HN10", "NJ100", "GZ100", "CQ100", "TJ100", "TJ101", "BGP2", "PBE"}

var errSGPSummonerNotFound = errors.New("该服务器没有这名玩家的资料")
var errSGPResponseDecode = errors.New("SGP 网关返回的数据无法解析")

func normalizeTencentServerID(value string) (string, bool) {
	serverID := strings.ToUpper(strings.TrimSpace(value))
	_, ok := tencentServerNames[serverID]
	return serverID, ok
}

func tencentServerName(serverID string) string {
	return tencentServerNames[strings.ToUpper(strings.TrimSpace(serverID))]
}

const (
	sgpPageSize         = 50
	sgpFallbackPageSize = 20
	sgpResponseMax      = 24 << 20
	sgpFailureDelay     = 45 * time.Second
	sgpCacheTTL         = 5 * time.Minute
	sgpCacheMax         = 256
	sgpCacheMaxBytes    = 24 << 20
)

type overviewLoadCostContextKey struct{}

type overviewLoadCost struct {
	mu                      sync.Mutex
	requests                int
	bytes                   int
	historyCalls            int
	historyCacheHits        int
	participantShapeSampled bool
	decodeFailed            int
}

func (c *overviewLoadCost) claimParticipantShapeSample() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.participantShapeSampled {
		return false
	}
	c.participantShapeSampled = true
	return true
}

func (c *overviewLoadCost) addRequest(bytes int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requests++
	c.bytes += bytes
	c.mu.Unlock()
}

func (c *overviewLoadCost) addHistoryCall() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.historyCalls++
	c.mu.Unlock()
}

func (c *overviewLoadCost) addHistoryCacheHit() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.historyCacheHits++
	c.mu.Unlock()
}

func (c *overviewLoadCost) snapshot() (requests, bytes, historyCalls, historyCacheHits int) {
	if c == nil {
		return 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests, c.bytes, c.historyCalls, c.historyCacheHits
}

func overviewCostFromContext(ctx context.Context) *overviewLoadCost {
	if ctx == nil {
		return nil
	}
	cost, _ := ctx.Value(overviewLoadCostContextKey{}).(*overviewLoadCost)
	return cost
}

type sgpProvider struct {
	retryWait       func(context.Context, time.Duration) error
	http            *http.Client
	observe         func(map[string]any)
	requestBytes    func(*LCUClient, int)
	rankedShapeOnce sync.Once
	// serverBases is copied per provider so tests and future runtime overrides
	// never mutate the package-level verified production table.
	serverBases    map[string]string
	gateway        sgpGatewayCache
	gatewayAccount func(*LCUClient) string // Runtime account binding; injected by app.

	mu                 sync.Mutex
	token              string
	tokenAt            time.Time
	tokenFlights       map[sgpTokenFlightKey]*sgpTokenFlight
	tokenEpoch         [2]uint64
	tokenClient        *LCUClient
	sessionToken       string
	sessionAt          time.Time
	sessionOwner       *LCUClient
	failUntil          time.Time
	historyCircuits    map[string]*sgpHistoryCircuit
	historyRecovered   func(string)
	historyClock       func() time.Time
	historyCache       map[string]sgpHistoryCacheEntry
	historyGames       *historyGameCache
	historyGeneration  uint64
	historyBytes       int
	historyLastUsed    time.Time
	summonerCache      map[string]sgpSummonerCacheEntry
	credentialVersions map[sgpCredentialIdentity]string
	credentialOrder    []sgpCredentialIdentity
	gsm                sgpGSMCache
}

type sgpHistoryCacheEntry struct {
	at           time.Time
	lastUsed     time.Time
	gameIDs      []int64
	consumed     int
	decodeFailed int
	more         bool
	bytes        int
}

// Materialized results are detached copies; the page index never stores payloads.
type sgpHistoryPage struct {
	at           time.Time
	lastUsed     time.Time
	games        []*riotMatchInfo
	consumed     int
	decodeFailed int
	more         bool
	bytes        int
}

func (p *sgpProvider) materializeHistoryPageLocked(serverID, puuid string, entry sgpHistoryCacheEntry) (sgpHistoryPage, bool) {
	page := sgpHistoryPage{at: entry.at, lastUsed: entry.lastUsed, consumed: entry.consumed, decodeFailed: entry.decodeFailed, more: entry.more, bytes: entry.bytes}
	store := p.historyGamesLocked()
	for _, id := range entry.gameIDs {
		game, ok := store.sgp(serverID, id)
		if !ok {
			return sgpHistoryPage{}, false
		}
		if riotRosterIncomplete(*game) && len(game.Participants) > 0 {
			found := false
			for _, participant := range game.Participants {
				if participant.PUUID == puuid {
					found = true
					break
				}
			}
			if !found {
				return sgpHistoryPage{}, false
			}
		}
		page.games = append(page.games, game)
	}
	return page, true
}
func (p *sgpProvider) retainedHistoryPage(serverID, puuid string, count int) (sgpHistoryPage, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.historyCache[sgpHistoryPageCacheKey(serverID, puuid, 0, count, nil)]
	if !ok {
		return sgpHistoryPage{}, false
	}
	return p.materializeHistoryPageLocked(serverID, puuid, entry)
}

type sgpSummonerCacheEntry struct {
	at       time.Time
	summoner sgpSummoner
}

func newSGPProvider() *sgpProvider {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 8
	transport.IdleConnTimeout = 90 * time.Second
	serverBases := make(map[string]string, len(tencentSGPServers))
	for serverID, base := range tencentSGPServers {
		serverBases[serverID] = base
	}
	return &sgpProvider{
		// SGP 网关是国内直连域名，不走“英雄数据网络”的代理设置。
		http:          &http.Client{Timeout: 20 * time.Second, Transport: transport},
		serverBases:   serverBases,
		historyCache:  make(map[string]sgpHistoryCacheEntry),
		summonerCache: make(map[string]sgpSummonerCacheEntry),
	}
}

func (p *sgpProvider) cachedSummoner(key string) (sgpSummoner, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.summonerCache[key]
	if !ok || time.Since(entry.at) > sgpCacheTTL {
		delete(p.summonerCache, key)
		return sgpSummoner{}, false
	}
	return entry.summoner, true
}

func (p *sgpProvider) cacheSummoner(key string, summoner sgpSummoner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.summonerCache == nil {
		p.summonerCache = make(map[string]sgpSummonerCacheEntry)
	}
	if _, exists := p.summonerCache[key]; !exists && len(p.summonerCache) >= sgpCacheMax {
		oldestKey := ""
		var oldest time.Time
		for candidate, entry := range p.summonerCache {
			if oldestKey == "" || entry.at.Before(oldest) {
				oldestKey, oldest = candidate, entry.at
			}
		}
		delete(p.summonerCache, oldestKey)
	}
	p.summonerCache[key] = sgpSummonerCacheEntry{at: time.Now(), summoner: summoner}
}

func summonerCacheKey(source, serverID, playerRef string) string {
	key := strings.ToUpper(strings.TrimSpace(serverID)) + "|" + strings.TrimSpace(playerRef)
	return sourceScopedKey(source, key)
}

func (p *sgpProvider) serverBase(serverID string) (string, bool) {
	if p == nil {
		return "", false
	}
	base, ok := p.serverBases[strings.ToUpper(strings.TrimSpace(serverID))]
	return base, ok && strings.TrimSpace(base) != ""
}

// available 判断当前客户端是否属于可用的国服 SGP 大区；
// 返回子服务器 ID（如 HN1）与对应的网关地址。
func (p *sgpProvider) available(client *LCUClient) (string, string, bool) {
	if p == nil || client == nil {
		return "", "", false
	}
	p.mu.Lock()
	failing := time.Now().Before(p.failUntil)
	p.mu.Unlock()
	if failing {
		return "", "", false
	}
	region, platform := client.platformInfo()
	if !strings.EqualFold(region, "TENCENT") || platform == "" {
		return "", "", false
	}
	if p.gatewayAccount != nil {
		if account := p.gatewayAccount(client); account != "" {
			p.discoverGateway(context.Background(), client, account)
		}
	}
	base, ok := p.serverBaseOn(context.Background(), client, platform)
	if !ok {
		return "", "", false
	}
	return strings.ToUpper(platform), base, true
}

func (p *sgpProvider) entitlementsTokenContext(ctx context.Context, client *LCUClient, force bool) (string, error) {
	return p.cachedToken(ctx, client, sgpTokenEntitlements, force)
}

type sgpMatchHistoryPage struct {
	Games []struct {
		JSON json.RawMessage `json:"json"`
	} `json:"games"`
}

type sgpPartialHistoryError struct {
	Cause    error
	Returned int
	Consumed int
}

func (e *sgpPartialHistoryError) Error() string {
	return fmt.Sprintf("SGP 分页读取中断（已返回 %d 场、消费 %d 条）: %v", e.Returned, e.Consumed, e.Cause)
}

func (e *sgpPartialHistoryError) Unwrap() error { return e.Cause }

func (p *sgpProvider) leagueSessionTokenContext(ctx context.Context, client *LCUClient, force bool) (string, error) {
	return p.cachedToken(ctx, client, sgpTokenLeagueSession, force)
}

// tokenKind 标记 getJSON 请求所需的令牌类型。
type sgpTokenKind int

type sgpHTTPError struct{ StatusCode int }

func (e *sgpHTTPError) Error() string { return fmt.Sprintf("SGP 网关返回 HTTP %d", e.StatusCode) }

const (
	sgpTokenEntitlements sgpTokenKind = iota
	sgpTokenLeagueSession
)

func (kind sgpTokenKind) diagnosticName() string {
	if kind == sgpTokenLeagueSession {
		return "session"
	}
	return "entitlements"
}

func diagnosticPayloadPrefixShape(body []byte) string {
	sample := bytes.TrimSpace(body)
	if len(sample) > 200 {
		sample = sample[:200]
	}
	if len(sample) == 0 {
		return "empty"
	}
	switch sample[0] {
	case '{':
		return "json_object"
	case '[':
		return "json_array"
	case '<':
		lower := bytes.ToLower(sample)
		if bytes.HasPrefix(lower, []byte("<!doctype html")) || bytes.HasPrefix(lower, []byte("<html")) {
			return "html"
		}
		return "markup"
	default:
		return "other"
	}
}

// diagnosticKeySet returns JSON object keys without retaining any values.
func diagnosticKeySet(raw json.RawMessage) []string {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func diagnosticKeyUnion(entries []json.RawMessage) []string {
	set := make(map[string]struct{})
	for _, entry := range entries {
		for _, key := range diagnosticKeySet(entry) {
			set[key] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func diagnosticPrivacy(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "PUBLIC":
		return "PUBLIC"
	case "PRIVATE":
		return "PRIVATE"
	case "":
		return "UNKNOWN"
	default:
		return "OTHER"
	}
}

// rankedQueueEntries 把 queues 数组和 queueMap 对象统一成一组原始条目，
// 这样两种形状的排位载荷可以走同一套字段探测。
func rankedQueueEntries(raw json.RawMessage) []json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	var entries []json.RawMessage
	if value, ok := object["queues"]; ok {
		var list []json.RawMessage
		if json.Unmarshal(value, &list) == nil {
			entries = append(entries, list...)
		}
	}
	if value, ok := object["queueMap"]; ok {
		var mapped map[string]json.RawMessage
		if json.Unmarshal(value, &mapped) == nil {
			for _, item := range mapped {
				entries = append(entries, item)
			}
		}
	}
	return entries
}

// diagnosticRankedQueueSamples keeps only four reviewed scalar fields from the
// first solo-queue entry in each container. Recording queues and queueMap
// separately lets a single real-client sample reveal whether one is redacted.
func diagnosticRankedQueueSamples(raw json.RawMessage) map[string]any {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	samples := make(map[string]any, 2)
	if value, ok := object["queues"]; ok {
		var entries []json.RawMessage
		if json.Unmarshal(value, &entries) == nil {
			for _, entry := range entries {
				if sample := diagnosticRankedQueueSample(entry, ""); sample != nil {
					samples["queues"] = sample
					break
				}
			}
		}
	}
	if value, ok := object["queueMap"]; ok {
		var entries map[string]json.RawMessage
		if json.Unmarshal(value, &entries) == nil {
			if entry, exists := entries["RANKED_SOLO_5x5"]; exists {
				if sample := diagnosticRankedQueueSample(entry, "RANKED_SOLO_5x5"); sample != nil {
					samples["queueMap"] = sample
				}
			} else {
				for queueType, entry := range entries {
					if sample := diagnosticRankedQueueSample(entry, queueType); sample != nil {
						samples["queueMap"] = sample
						break
					}
				}
			}
		}
	}
	if len(samples) == 0 {
		return nil
	}
	return samples
}

func diagnosticRankedQueueSample(raw json.RawMessage, fallbackQueueType string) map[string]any {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	queueType := fallbackQueueType
	if value, ok := object["queueType"]; ok {
		_ = json.Unmarshal(value, &queueType)
	}
	if queueType != "RANKED_SOLO_5x5" {
		return nil
	}
	sample := make(map[string]any, 4)
	for _, key := range []string{"wins", "losses", "tier", "division"} {
		value, ok := object[key]
		if !ok {
			continue
		}
		var scalar any
		if json.Unmarshal(value, &scalar) == nil {
			switch scalar.(type) {
			case nil, bool, float64, string:
				sample[key] = scalar
			}
		}
	}
	return sample
}

func sgpNetworkErrorKind(err error) string {
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "connection_refused"
	}
	return "other"
}

func sgpRequestPageFields(route, endpoint string) map[string]any {
	if route != "SUMMARY" {
		return nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return map[string]any{"start_index": 0, "count": 0, "tags": ""}
	}
	query := parsed.Query()
	startIndex, _ := strconv.Atoi(query.Get("startIndex"))
	count, _ := strconv.Atoi(query.Get("count"))
	return map[string]any{
		"start_index": startIndex,
		"count":       count,
		"tags":        strings.Join(query["tag"], ","),
	}
}

func mergeDiagnosticFields(event map[string]any, fields map[string]any) map[string]any {
	for key, value := range fields {
		event[key] = value
	}
	return event
}

func (p *sgpProvider) waitSGPRetry(ctx context.Context, retry int, slow ...bool) error {
	delays := [...]time.Duration{250 * time.Millisecond, 750 * time.Millisecond}
	if len(slow) > 0 && slow[0] {
		delays = [2]time.Duration{1500 * time.Millisecond, 3 * time.Second}
	}
	if retry <= 0 || retry > len(delays) {
		return nil
	}
	wait := p.retryWait
	if wait == nil {
		wait = waitContext
	}
	return wait(ctx, delays[retry-1])
}

func retryableSGPStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func (p *sgpProvider) recordObservation(event map[string]any) {
	if p != nil && p.observe != nil {
		p.observe(event)
	}
}

func (p *sgpProvider) getJSONWithToken(ctx context.Context, client *LCUClient, kind sgpTokenKind, serverID, route, requestPath, endpoint string, out any) (resultErr error) {
	probe, circuitErr := p.acquireHistoryProbe(serverID, route, ctx.Value(sgpBackgroundHistoryProbeKey{}) == true)
	if circuitErr != nil {
		p.recordObservation(map[string]any{"event": "sgp_history_circuit", "server_id": serverID, "route": route, "state": "cooldown"})
		return circuitErr
	}
	defer func() {
		p.releaseHistoryProbe(serverID, probe)
		if resultErr != nil {
			p.scheduleHistoryProbe(ctx, client, kind, serverID, route, requestPath, endpoint)
		}
	}()
	requestNumber := 0
	truncatedJSONRetried := false
	credentialID := ""
	record := func(event map[string]any) {
		if credentialID != "" {
			event["credential_id"] = credentialID
		}
		if event["error_kind"] == "canceled" || event["error_kind"] == "timeout" {
			event["cancel_scope"] = gameplayCancellationScope(ctx)
		}
		if p.requestBytes != nil {
			if size, ok := event["body_bytes"].(int); ok {
				p.requestBytes(client, size)
			}
		}
		p.recordObservation(event)
	}
	lastAuthStatus := http.StatusUnauthorized
	retryLimit, tokenLimit := 2, 2
	if probe {
		retryLimit, tokenLimit = 0, 1
	}
	for tokenAttempt := 0; tokenAttempt < tokenLimit; tokenAttempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var token string
		var err error
		if kind == sgpTokenLeagueSession {
			token, err = p.leagueSessionTokenContext(ctx, client, tokenAttempt > 0)
		} else {
			token, err = p.entitlementsTokenContext(ctx, client, tokenAttempt > 0)
		}
		if err != nil {
			// A token-only timeout leaves the history context usable for LCU fallback.
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return errors.New("SGP 令牌等待超过 1.5 秒，回退客户端")
			}
			return err
		}
		credentialID = p.credentialVersion(client, kind, token)
		if err := ctx.Err(); err != nil {
			return err
		}
		authRejected := false
		lastStatus := 0
		for retry := 0; retry <= 2; retry++ {
			if retry > retryLimit {
				break
			}
			if p.historyCircuitCooling(serverID, route, probe) {
				return errSGPHistoryCooling
			}
			if err := p.waitSGPRetry(ctx, retry, sgpHistoryRoute(route) && lastStatus == 503); err != nil {
				return err
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return err
			}
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Set("Accept", "application/json")
			started := time.Now()
			retried := requestNumber > 0
			requestNumber++
			copy := *p.http
			copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			requestClient := &copy
			response, err := requestClient.Do(request)
			if err != nil {
				// 即使连接在响应体到达前被取消，也算作一次已发出的 SGP 请求；
				// 这样 overview_load_cost 能完整反映 context canceled 的请求放大。
				overviewCostFromContext(ctx).addRequest(0)
				diagnostic := mergeDiagnosticFields(map[string]any{
					"event": "sgp_request", "method": http.MethodGet, "route": route, "path": requestPath,
					"http_status": 0, "duration_ms": time.Since(started).Milliseconds(),
					"retried": retried, "token_kind": kind.diagnosticName(), "body_bytes": 0,
					"error_kind": sgpNetworkErrorKind(err),
				}, sgpRequestPageFields(route, endpoint))
				record(diagnostic)
				if errors.Is(err, context.Canceled) || ctx.Err() != nil || retry == retryLimit {
					return fmt.Errorf("SGP 网关连接失败: %w", err)
				}
				continue
			}
			lastStatus = response.StatusCode
			responseLimit := int64(sgpResponseMax)
			if route == "GSM" {
				responseLimit = 1 << 20
			}
			body, readErr := readLimited(response.Body, responseLimit)
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				p.observeHistoryCircuit(serverID, route, response.StatusCode, probe)
			}
			overviewCostFromContext(ctx).addRequest(len(body))
			diagnostic := mergeDiagnosticFields(map[string]any{
				"event": "sgp_request", "method": http.MethodGet, "route": route, "path": requestPath,
				"http_status": response.StatusCode, "duration_ms": time.Since(started).Milliseconds(),
				"retried": retried, "token_kind": kind.diagnosticName(), "body_bytes": len(body),
			}, sgpRequestPageFields(route, endpoint))
			switch {
			case response.StatusCode == http.StatusOK:
				if readErr != nil {
					diagnostic["read_failed"] = true
					record(diagnostic)
					if errors.Is(readErr, context.Canceled) || ctx.Err() != nil || retry == retryLimit {
						return readErr
					}
					continue
				}
				if err := json.Unmarshal(body, out); err != nil {
					truncated := err.Error() == "unexpected end of JSON input"
					diagnostic["parse_failed"] = true
					diagnostic["payload_prefix_shape"] = diagnosticPayloadPrefixShape(body)
					diagnostic["payload_sample_bytes"] = min(len(body), 200)
					record(diagnostic)
					// A complete HTTP body may still contain an unfinished JSON page.
					// Retry that shape once within the existing request/time budget.
					if truncated && !truncatedJSONRetried && retry < retryLimit {
						truncatedJSONRetried = true
						continue
					}
					return errSGPResponseDecode
				}
				record(diagnostic)
				p.observeHistoryCircuit(serverID, route, response.StatusCode, probe)
				return nil
			case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
				lastAuthStatus = response.StatusCode
				mergeDiagnosticFields(diagnostic, sgpAuthDiagnostic(body, token))
				record(diagnostic)
				authRejected = true
			case retryableSGPStatus(response.StatusCode):
				record(diagnostic)
				if retry < retryLimit {
					continue
				}
				return fmt.Errorf("SGP 网关返回 HTTP %d: %w", response.StatusCode, &sgpHTTPError{StatusCode: response.StatusCode})
			default:
				record(diagnostic)
				return &sgpHTTPError{StatusCode: response.StatusCode}
			}
			break
		}
		if !authRejected {
			break
		}
	}
	return fmt.Errorf("SGP 访问令牌未被网关接受: %w", &sgpHTTPError{StatusCode: lastAuthStatus})
}

func (p *sgpProvider) getJSON(ctx context.Context, client *LCUClient, serverID, route, requestPath, endpoint string, out any) error {
	return p.getJSONWithToken(ctx, client, sgpTokenEntitlements, serverID, route, requestPath, endpoint, out)
}

// matchHistoryOn 与 matchHistory 相同，但明确指定国服子服务器；
// 跨服查询失败不会触发全局失败静默期。
func (p *sgpProvider) matchHistoryOn(ctx context.Context, client *LCUClient, serverID, puuid string, start, count int, useCache bool) ([]*riotMatchInfo, int, bool, error) {
	return p.matchHistoryFilteredOn(ctx, client, serverID, puuid, start, count, nil, useCache)
}

func sgpHistoryPageCacheKey(serverID, puuid string, startIndex, pageSize int, tags []string) string {
	return sourceScopedKey(dataSourceSGP, fmt.Sprintf("%s|%s|%d|%d|%s", strings.ToUpper(strings.TrimSpace(serverID)), puuid, startIndex, pageSize, strings.Join(tags, ",")))
}

func (p *sgpProvider) cachedHistoryPage(serverID, puuid string, startIndex, maxPageSize int, tags []string) (sgpHistoryPage, int, bool) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for pageSize := maxPageSize; pageSize > 0; pageSize-- {
		key := sgpHistoryPageCacheKey(serverID, puuid, startIndex, pageSize, tags)
		entry, ok := p.historyCache[key]
		if !ok {
			continue
		}
		if now.Sub(entry.at) >= sgpCacheTTL {
			continue
		}
		page, found := p.materializeHistoryPageLocked(serverID, puuid, entry)
		if !found {
			continue
		}
		entry.lastUsed = p.nextHistoryLastUsed(now)
		p.historyCache[key] = entry
		return page, pageSize, true
	}
	return sgpHistoryPage{}, 0, false
}

// Windows clocks may return the same tick for consecutive accesses. Keep the
// LRU timestamp strictly increasing so eviction does not depend on map order.
func (p *sgpProvider) nextHistoryLastUsed(now time.Time) time.Time {
	if !now.After(p.historyLastUsed) {
		now = p.historyLastUsed.Add(time.Nanosecond)
	}
	p.historyLastUsed = now
	return now
}

func (p *sgpProvider) cacheHistoryPage(serverID, puuid string, startIndex, pageSize int, tags []string, page sgpHistoryPage, expectedGeneration ...uint64) {
	now := time.Now()
	key := sgpHistoryPageCacheKey(serverID, puuid, startIndex, pageSize, tags)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(expectedGeneration) > 0 && expectedGeneration[0] != p.historyGeneration {
		return
	}
	entry := sgpHistoryCacheEntry{at: now, lastUsed: p.nextHistoryLastUsed(now), consumed: page.consumed, decodeFailed: page.decodeFailed, more: page.more}
	store := p.historyGamesLocked()
	for _, game := range page.games {
		if game != nil && game.GameID > 0 {
			store.putSGP(serverID, game)
			entry.gameIDs = append(entry.gameIDs, game.GameID)
		}
	}
	entry.bytes = 64 + 8*len(entry.gameIDs)
	if p.historyCache == nil {
		p.historyCache = make(map[string]sgpHistoryCacheEntry)
	}
	if previous, ok := p.historyCache[key]; ok {
		p.historyBytes -= previous.bytes
	}
	p.historyCache[key] = entry
	p.historyBytes += entry.bytes
	for len(p.historyCache) > sgpCacheMax || p.historyBytes > sgpCacheMaxBytes {
		oldestKey := ""
		var oldestAt time.Time
		for candidate, cached := range p.historyCache {
			lastUsed := cached.lastUsed
			if lastUsed.IsZero() {
				lastUsed = cached.at
			}
			if oldestKey == "" || lastUsed.Before(oldestAt) {
				oldestAt = lastUsed
				oldestKey = candidate
			}
		}
		if oldestKey == "" {
			break
		}
		p.historyBytes -= p.historyCache[oldestKey].bytes
		delete(p.historyCache, oldestKey)
	}
	if p.historyBytes < 0 {
		p.historyBytes = 0
	}
}

// matchHistoryFilteredOn adds the SGP server-side tag contract used by the
// official client ecosystem. Multiple queue tags are sent as an OR query; the
// caller validates the returned queues before treating the filter as supported.
func (p *sgpProvider) matchHistoryFilteredOn(ctx context.Context, client *LCUClient, serverID, puuid string, start, count int, tags []string, useCache bool) ([]*riotMatchInfo, int, bool, error) {
	return p.matchHistoryFilteredWithDecodeOn(ctx, client, serverID, puuid, start, count, tags, useCache, nil)
}

type sgpEmptyHistoryEntry struct{ Offset int }

type sgp_decoded_history_game struct {
	info *riotMatchInfo
	err  error
}

// 对整页 SGP 对局原始 JSON 执行有界并行解码（仅由赛季后台大页显式启用）：
// 调用者作为第 0 路参与解码，其余路径按互不重叠的连续下标分片并发执行，
// 等待全部结束后再由调用者按原始下标顺序做诊断、计数与不可变缓存写入。
func decode_sgp_history_page_games(ctx context.Context, page *sgpMatchHistoryPage, decode_workers int) ([]sgp_decoded_history_game, error) {
	total := len(page.Games)
	results := make([]sgp_decoded_history_game, total)
	if total == 0 {
		return results, nil
	}
	workers := decode_workers
	if workers > 4 {
		workers = 4
	}
	if workers > total {
		workers = total
	}
	if workers <= 1 || total < 16 {
		for index, game := range page.Games {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			info, err := decodeSGPHistoryGame(game.JSON)
			results[index] = sgp_decoded_history_game{info: info, err: err}
		}
		return results, nil
	}
	decode_range := func(start_idx, end_idx int) {
		for index := start_idx; index < end_idx; index++ {
			if ctx.Err() != nil {
				return
			}
			info, err := decodeSGPHistoryGame(page.Games[index].JSON)
			results[index] = sgp_decoded_history_game{info: info, err: err}
		}
	}
	var wg sync.WaitGroup
	chunk := (total + workers - 1) / workers
	first_end := min(chunk, total)
	for worker := 1; worker < workers; worker++ {
		start_idx := worker * chunk
		if start_idx >= total {
			break
		}
		end_idx := min(start_idx+chunk, total)
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					reportBackendPanic("sgp.decode_page", recovered)
					for idx := s; idx < e; idx++ {
						if results[idx].info == nil && results[idx].err == nil {
							results[idx].err = errors.New("sgp game decode panic")
						}
					}
				}
			}()
			decode_range(s, e)
		}(start_idx, end_idx)
	}
	decode_range(0, first_end)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, nil
}

func (p *sgpProvider) matchHistoryFilteredWithDecodeOn(ctx context.Context, client *LCUClient, serverID, puuid string, start, count int, tags []string, useCache bool, empty *[]sgpEmptyHistoryEntry) ([]*riotMatchInfo, int, bool, error) {
	return p.match_history_filtered_with_decode_workers_on(ctx, client, serverID, puuid, start, count, tags, useCache, empty, 1)
}

func (p *sgpProvider) match_history_filtered_with_decode_workers_on(ctx context.Context, client *LCUClient, serverID, puuid string, start, count int, tags []string, useCache bool, empty *[]sgpEmptyHistoryEntry, decode_workers int) ([]*riotMatchInfo, int, bool, error) {
	// Successful cached pages remain reusable. A failed page must be read again
	// upstream before it can count as a second empty-record observation.
	overviewCostFromContext(ctx).addHistoryCall()
	p.mu.Lock()
	generation := p.historyGeneration
	p.mu.Unlock()
	serverID = strings.ToUpper(strings.TrimSpace(serverID))
	base, ok := p.serverBaseOn(ctx, client, serverID)
	if !ok {
		return nil, 0, false, fmt.Errorf("未收录的国服子服务器：%s", serverID)
	}
	tags = normalizeSGPMatchHistoryTags(tags)
	games := make([]*riotMatchInfo, 0, count)
	// fetched 记录服务器侧的偏移量（含缺少 json 或参与者的条目），避免因个别
	// 对局数据不完整导致同一页被反复请求。
	fetched := 0
	lastPageFull := false
	var partialErr error
	downgraded := false
	localShapeSampled := false
	for fetched < count {
		pageSize := count - fetched
		if pageSize > sgpPageSize {
			pageSize = sgpPageSize
		}
		if downgraded {
			pageSize = min(pageSize, sgpFallbackPageSize)
		}
		pageStart := start + fetched
		if useCache {
			if pageStart == 0 && len(tags) == 0 {
				if refreshed, ok := p.refreshExpiredHistoryPage(ctx, client, serverID, puuid, pageSize); ok {
					overviewCostFromContext(ctx).addHistoryCacheHit()
					recordOverviewHistoryFetchedAt(ctx, time.Now())
					games = append(games, refreshed.games...)
					fetched += refreshed.consumed
					lastPageFull = refreshed.more
					break
				}
			}
			if cached, cachedPageSize, ok := p.cachedHistoryPage(serverID, puuid, pageStart, pageSize, tags); ok && (empty == nil || cached.decodeFailed == 0) {
				overviewCostFromContext(ctx).addHistoryCacheHit()
				recordOverviewHistoryFetchedAt(ctx, cached.at)
				games = append(games, cached.games...)
				recordSGPDecodeCount(ctx, cached.decodeFailed)
				fetched += cached.consumed
				lastPageFull = cached.more
				if cached.consumed <= 0 || !lastPageFull || len(tags) > 0 {
					break
				}
				if cachedPageSize > sgpFallbackPageSize && cached.consumed == sgpFallbackPageSize {
					downgraded = true
				}
				continue
			}
		}
		query := url.Values{
			"startIndex": {strconv.Itoa(pageStart)},
			"count":      {strconv.Itoa(pageSize)},
		}
		for _, tag := range tags {
			query.Add("tag", tag)
		}
		if len(tags) > 1 {
			query.Set("tagsQueryType", "OR")
		}
		// 玩家历史与单场 SUMMARY 是两条不同路由。腾讯 SGP 的玩家历史
		// 固定包含 /player/ 段；漏掉它会命中错误路由并回退到只含本人的
		// LCU 摘要，界面因而无法展示完整十人数据。
		endpoint := base + "/match-history-query/v1/products/lol/player/" + url.PathEscape(puuid) + "/SUMMARY?" + query.Encode()
		var page sgpMatchHistoryPage
		if err := p.getJSON(ctx, client, serverID, "SUMMARY", "/match-history-query/v1/products/lol/player/{puuid}/SUMMARY", endpoint, &page); err != nil {
			if len(games) > 0 {
				partialErr = err
				break
			}
			return nil, 0, false, err
		}
		decoded_games, decode_ctx_err := decode_sgp_history_page_games(ctx, &page, decode_workers)
		if decode_ctx_err != nil {
			if len(games) > 0 {
				partialErr = decode_ctx_err
				break
			}
			return nil, 0, false, decode_ctx_err
		}
		participantKeys := make(map[string]struct{})
		parsedPageGames := make([]*riotMatchInfo, 0, len(page.Games))
		decodeFailed := 0
		for index, game := range page.Games {
			decoded, decodeErr := decoded_games[index].info, decoded_games[index].err
			if decodeErr != nil {
				if empty != nil && (len(strings.TrimSpace(string(game.JSON))) == 0 || strings.TrimSpace(string(game.JSON)) == "null" || strings.TrimSpace(string(game.JSON)) == `""`) {
					*empty = append(*empty, sgpEmptyHistoryEntry{Offset: pageStart + index})
				}
				decodeFailed++
				p.recordObservation(sgpGameDecodeDiagnostic(decodeErr, game.JSON))
				continue
			}
			info := *decoded
			if info.GameID <= 0 {
				decodeFailed++
				p.recordObservation(sgpGameDecodeDiagnostic(&json.UnmarshalTypeError{Field: "gameId", Value: "number"}, game.JSON))
				continue
			}
			shouldSample := false
			if cost := overviewCostFromContext(ctx); cost != nil {
				shouldSample = cost.claimParticipantShapeSample()
			} else if !localShapeSampled {
				localShapeSampled = true
				shouldSample = true
			}
			if shouldSample {
				var shape struct {
					Participants []json.RawMessage `json:"participants"`
				}
				if json.Unmarshal(game.JSON, &shape) == nil {
					for _, key := range diagnosticKeyUnion(shape.Participants) {
						participantKeys[key] = struct{}{}
					}
				}
			}
			// 保留参与者为空但仍有 gameId 的条目，让上层完整性摘要和
			// 诊断日志能够明确指出 SGP 返回了空 roster；可展示列表会
			// 在转换前过滤它，避免渲染没有主体的空卡片。
			if info.GameID > 0 {
				p.mu.Lock()
				store := p.historyGamesLocked()
				p.mu.Unlock()
				// The freshly decoded value already belongs to this caller.
				// Only materialize a cached value if a complete detail won the
				// cache write; cold season scans avoid a second JSON decode.
				stored := store.putSGP(serverID, &info)
				immutable := &info
				if !stored {
					if cached, ok := store.sgp(serverID, info.GameID, true); ok {
						immutable = cached
					}
				}
				games = append(games, immutable)
				parsedPageGames = append(parsedPageGames, immutable)
			}
		}
		if len(participantKeys) > 0 {
			keys := make([]string, 0, len(participantKeys))
			for key := range participantKeys {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			p.recordObservation(map[string]any{"event": "sgp_participant_keys", "keys": keys, "sampled": true})
		}
		recordSGPDecodeCount(ctx, decodeFailed)
		consumed := len(page.Games)
		clippedToFallbackPage := pageSize > sgpFallbackPageSize && consumed == sgpFallbackPageSize
		lastPageFull = consumed >= pageSize || clippedToFallbackPage
		fetchedAt := time.Now()
		recordOverviewHistoryFetchedAt(ctx, fetchedAt)
		if useCache {
			pageBytes := 0
			for _, game := range page.Games {
				pageBytes += len(game.JSON)
			}
			p.cacheHistoryPage(serverID, puuid, pageStart, pageSize, tags, sgpHistoryPage{
				games: append([]*riotMatchInfo(nil), parsedPageGames...), consumed: consumed, decodeFailed: decodeFailed, more: lastPageFull, bytes: pageBytes,
			}, generation)
		}
		fetched += consumed
		if clippedToFallbackPage {
			downgraded = true
			p.recordObservation(map[string]any{"event": "sgp_page_size_downgraded", "requested": pageSize, "returned": consumed})
		}
		// A tagged request is already a pure queue page. Never fetch another
		// server page just to replace malformed entries; user pagination owns
		// the next startIndex.
		if len(tags) > 0 || !lastPageFull {
			break
		}
	}
	if partialErr != nil {
		return games, fetched, lastPageFull, &sgpPartialHistoryError{Cause: partialErr, Returned: len(games), Consumed: fetched}
	}
	more := lastPageFull
	return games, fetched, more, nil
}

func normalizeSGPMatchHistoryTags(tags []string) []string {
	result := make([]string, 0, min(len(tags), 4))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		valid := tag == "ranked" || tag == "normal"
		if strings.HasPrefix(tag, "q_") {
			queueID, err := strconv.ParseInt(strings.TrimPrefix(tag, "q_"), 10, 64)
			valid = err == nil && queueID > 0 && queueID <= 10000
		}
		if !valid {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		result = append(result, tag)
		if len(result) == 4 {
			break
		}
	}
	return result
}

// gameDetails 读取单场对局的完整时间线（装备路线与技能加点用）。
func (p *sgpProvider) gameDetails(ctx context.Context, client *LCUClient, gameID int64) ([]timelineFrame, error) {
	platform, _, ok := p.available(client)
	if !ok {
		return nil, errors.New("SGP 服务器不可用")
	}
	return p.gameDetailsOn(ctx, client, platform, gameID)
}

func (p *sgpProvider) gameDetailsOn(ctx context.Context, client *LCUClient, serverID string, gameID int64) ([]timelineFrame, error) {
	base, ok := p.serverBaseOn(ctx, client, serverID)
	if !ok {
		return nil, fmt.Errorf("未收录的国服子服务器：%s", serverID)
	}
	endpoint := base + "/match-history-query/v1/products/lol/" + url.PathEscape(fmt.Sprintf("%s_%d", strings.ToUpper(serverID), gameID)) + "/DETAILS"
	var details lcuGameTimeline
	if err := p.getJSON(ctx, client, strings.ToUpper(serverID), "DETAILS", "/match-history-query/v1/products/lol/{server_id}_{game_id}/DETAILS", endpoint, &details); err != nil {
		return nil, err
	}
	frames, framesWrapped := details.framesWithSource()
	eventCount, eventTypes := summarizeTimelineEventTypes(frames)
	p.recordObservation(map[string]any{
		"event": "sgp_timeline_payload", "route": "DETAILS",
		"http_status": http.StatusOK, "frames_wrapped": framesWrapped, "frame_count": len(frames),
		"event_count": eventCount, "event_types": eventTypes,
	})
	if len(frames) == 0 {
		return nil, errors.New("SGP 未返回该对局的时间线")
	}
	return frames, nil
}

/* ---------- 段位（leagues-ledge）与召唤师（summoner-ledge） ---------- */

// sgpRankedQueue 是 SGP 段位数据里的单个队列条目。部分响应会省略或
// 清空 losses，调用方必须验证胜负场次完整性后再展示胜率或计算 LP 差值。
type sgpRankedQueue struct {
	QueueType                  string `json:"queueType"`
	Tier                       string `json:"tier"`
	Rank                       string `json:"rank"`
	LeaguePoints               int    `json:"leaguePoints"`
	Wins                       int    `json:"wins"`
	Losses                     int    `json:"losses"`
	ProvisionalGamesRemaining  int    `json:"provisionalGamesRemaining"`
	HighestTier                string `json:"highestTier"`
	HighestRank                string `json:"highestRank"`
	PreviousSeasonAchievedTier string `json:"previousSeasonAchievedTier"`
	PreviousSeasonAchievedRank string `json:"previousSeasonAchievedRank"`
	PreviousSeasonEndTier      string `json:"previousSeasonEndTier"`
	PreviousSeasonEndRank      string `json:"previousSeasonEndRank"`
	PreviousSeasonHighestTier  string `json:"previousSeasonHighestTier"`
	PreviousSeasonHighestRank  string `json:"previousSeasonHighestRank"`
}

type sgpRankedStats struct {
	Seasons                           map[string]sgpRankedSeason `json:"seasons"`
	Queues                            []sgpRankedQueue           `json:"queues"`
	HighestPreviousSeasonEndTier      string                     `json:"highestPreviousSeasonEndTier"`
	HighestPreviousSeasonEndRank      string                     `json:"highestPreviousSeasonEndRank"`
	HighestPreviousSeasonAchievedTier string                     `json:"highestPreviousSeasonAchievedTier"`
	HighestPreviousSeasonAchievedRank string                     `json:"highestPreviousSeasonAchievedRank"`
}

// rankedStatsOn 在当前登录的国服子服务器读取排位。接口路径虽然接受
// serverID，但 league-session 令牌不具备跨服查询能力；调用方必须先拒绝远端服务器。
func (p *sgpProvider) rankedStatsOn(ctx context.Context, client *LCUClient, serverID, puuid string, isSelf bool, privacy string) (sgpRankedStats, error) {
	serverID = strings.ToUpper(strings.TrimSpace(serverID))
	base, ok := p.serverBaseOn(ctx, client, serverID)
	if !ok {
		return sgpRankedStats{}, fmt.Errorf("未收录的国服子服务器：%s", serverID)
	}
	endpoint := base + "/leagues-ledge/v2/rankedStats/puuid/" + url.PathEscape(puuid)
	var raw json.RawMessage
	if err := p.getJSONWithToken(ctx, client, sgpTokenLeagueSession, serverID, "RANKED", "/leagues-ledge/v2/rankedStats/puuid/{puuid}", endpoint, &raw); err != nil {
		return sgpRankedStats{}, err
	}
	var payload struct {
		Seasons                           map[string]sgpRankedSeason `json:"seasons"`
		Queues                            []json.RawMessage          `json:"queues"`
		HighestPreviousSeasonEndTier      string                     `json:"highestPreviousSeasonEndTier"`
		HighestPreviousSeasonEndRank      string                     `json:"highestPreviousSeasonEndRank"`
		HighestPreviousSeasonAchievedTier string                     `json:"highestPreviousSeasonAchievedTier"`
		HighestPreviousSeasonAchievedRank string                     `json:"highestPreviousSeasonAchievedRank"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return sgpRankedStats{}, err
	}
	p.rankedShapeOnce.Do(func() {
		p.recordObservation(diagnosticRankedSeasonsShape(raw, "sgp"))
		p.recordObservation(map[string]any{
			"event": "sgp_ranked_stats_shape", "is_self": isSelf,
			"privacy": diagnosticPrivacy(privacy), "body_bytes": len(raw), "queue_count": len(payload.Queues),
			"top_level_keys": diagnosticKeySet(raw), "queue_keys": diagnosticKeyUnion(payload.Queues),
			"sample_queue_values": diagnosticRankedQueueSamples(raw),
		})
	})
	stats := sgpRankedStats{
		Seasons:                           payload.Seasons,
		Queues:                            make([]sgpRankedQueue, 0, len(payload.Queues)),
		HighestPreviousSeasonEndTier:      payload.HighestPreviousSeasonEndTier,
		HighestPreviousSeasonEndRank:      payload.HighestPreviousSeasonEndRank,
		HighestPreviousSeasonAchievedTier: payload.HighestPreviousSeasonAchievedTier,
		HighestPreviousSeasonAchievedRank: payload.HighestPreviousSeasonAchievedRank,
	}
	for _, entry := range payload.Queues {
		var queue sgpRankedQueue
		if json.Unmarshal(entry, &queue) == nil {
			stats.Queues = append(stats.Queues, queue)

		}
	}
	return stats, nil
}

// sgpSummoner 是 summoner-ledge 返回的公开召唤师资料。
type sgpSummoner struct {
	PUUID         string `json:"puuid"`
	Name          string `json:"name"`
	ProfileIconID int64  `json:"profileIconId"`
	Level         int64  `json:"level"`
	Privacy       string `json:"privacy"`
}

// summonerByPUUIDOn 在指定国服子服务器上查询召唤师资料（支持跨服）。
func (p *sgpProvider) summonerByPUUIDOn(ctx context.Context, client *LCUClient, serverID, puuid string) (sgpSummoner, error) {
	serverID = strings.ToUpper(strings.TrimSpace(serverID))
	base, ok := p.serverBaseOn(ctx, client, serverID)
	if !ok {
		return sgpSummoner{}, fmt.Errorf("未收录的国服子服务器：%s", serverID)
	}
	cacheKey := summonerCacheKey(dataSourceSGP, serverID, puuid)
	if cached, ok := p.cachedSummoner(cacheKey); ok {
		return cached, nil
	}
	endpoint := base + "/summoner-ledge/v1/regions/" + url.PathEscape(strings.ToLower(serverID)) + "/summoners/puuids"
	body, err := json.Marshal([]string{puuid})
	if err != nil {
		return sgpSummoner{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, tokenErr := p.leagueSessionTokenContext(ctx, client, attempt > 0)
		if tokenErr != nil {
			return sgpSummoner{}, tokenErr
		}
		credentialID := p.credentialVersion(client, sgpTokenLeagueSession, token)
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if requestErr != nil {
			return sgpSummoner{}, requestErr
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		started := time.Now()
		requestClient := *p.http
		requestClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		response, doErr := requestClient.Do(request)
		if doErr != nil {
			p.recordObservation(map[string]any{
				"event": "sgp_request", "method": http.MethodPost, "route": "SUMMONER", "path": "/summoner-ledge/v1/regions/{server_id}/summoners/puuids",
				"credential_id": credentialID,
				"http_status":   0, "duration_ms": time.Since(started).Milliseconds(),
				"retried": attempt > 0, "token_kind": sgpTokenLeagueSession.diagnosticName(), "body_bytes": 0,
				"error_kind": sgpNetworkErrorKind(doErr),
			})
			return sgpSummoner{}, fmt.Errorf("SGP 网关连接失败: %w", doErr)
		}
		payload, readErr := readLimited(response.Body, sgpResponseMax)
		response.Body.Close()
		if p.requestBytes != nil {
			p.requestBytes(client, len(payload))
		}
		diagnostic := map[string]any{
			"event": "sgp_request", "method": http.MethodPost, "route": "SUMMONER", "path": "/summoner-ledge/v1/regions/{server_id}/summoners/puuids",
			"credential_id": credentialID,
			"http_status":   response.StatusCode, "duration_ms": time.Since(started).Milliseconds(),
			"retried": attempt > 0, "token_kind": sgpTokenLeagueSession.diagnosticName(), "body_bytes": len(payload),
		}
		switch {
		case response.StatusCode == http.StatusOK:
			if readErr != nil {
				diagnostic["read_failed"] = true
				p.recordObservation(diagnostic)
				return sgpSummoner{}, readErr
			}
			var summoners []sgpSummoner
			if json.Unmarshal(payload, &summoners) != nil {
				diagnostic["parse_failed"] = true
				diagnostic["payload_prefix_shape"] = diagnosticPayloadPrefixShape(payload)
				diagnostic["payload_sample_bytes"] = min(len(payload), 200)
				p.recordObservation(diagnostic)
				return sgpSummoner{}, errSGPSummonerNotFound
			}
			p.recordObservation(diagnostic)
			if len(summoners) == 0 {
				return sgpSummoner{}, errSGPSummonerNotFound
			}
			p.cacheSummoner(cacheKey, summoners[0])
			return summoners[0], nil
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			p.recordObservation(diagnostic)
			continue
		case response.StatusCode == http.StatusNotFound:
			p.recordObservation(diagnostic)
			return sgpSummoner{}, errSGPSummonerNotFound
		default:
			p.recordObservation(diagnostic)
			return sgpSummoner{}, fmt.Errorf("SGP 网关返回 HTTP %d", response.StatusCode)
		}
	}
	return sgpSummoner{}, errors.New("SGP 访问令牌无效，请确认客户端已登录")
}

func (c *overviewLoadCost) addDecodeFailed(count int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.decodeFailed += count
	c.mu.Unlock()
}
func (c *overviewLoadCost) decodeFailedCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.decodeFailed
}

type sgpDecodeCountContextKey struct{}

func recordSGPDecodeCount(ctx context.Context, count int) {
	overviewCostFromContext(ctx).addDecodeFailed(count)
	if stats, ok := ctx.Value(sgpDecodeCountContextKey{}).(*overviewLoadCost); ok {
		stats.addDecodeFailed(count)
	}
}
func sgpPageDecodeFailures(ctx context.Context) int {
	if stats, ok := ctx.Value(sgpDecodeCountContextKey{}).(*overviewLoadCost); ok {
		return stats.decodeFailedCount()
	}
	return 0
}

type overviewHistoryFetchedAtContextKey struct{}

// overviewHistoryFetchedAtTracker 记录概览主战绩列表实际从上游抓取的时间戳（缓存命中时保留原抓取时间）。
type overviewHistoryFetchedAtTracker struct {
	mu        sync.Mutex
	fetchedAt time.Time
}

func withOverviewHistoryFetchedAtTracker(ctx context.Context) (context.Context, *overviewHistoryFetchedAtTracker) {
	tracker := &overviewHistoryFetchedAtTracker{}
	return context.WithValue(ctx, overviewHistoryFetchedAtContextKey{}, tracker), tracker
}

func recordOverviewHistoryFetchedAt(ctx context.Context, at time.Time) {
	if at.IsZero() {
		return
	}
	tracker, _ := ctx.Value(overviewHistoryFetchedAtContextKey{}).(*overviewHistoryFetchedAtTracker)
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	if tracker.fetchedAt.IsZero() {
		tracker.fetchedAt = at
	}
	tracker.mu.Unlock()
}

func (t *overviewHistoryFetchedAtTracker) get() time.Time {
	if t == nil {
		return time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fetchedAt
}

// sgpLatestProbeResult 描述轻量后台查新的结果及与本地缓存页的对比状态。
type sgpLatestProbeResult struct {
	Games            []*riotMatchInfo
	Consumed         int
	More             bool
	HadCachedPage    bool
	NewMatchesCount  int
	Unchanged        bool
	BoundaryVerified bool
	ReplaceMatches   bool
	FetchedAt        time.Time
}

// probeLatestHistoryOn 穿透未过期的 SGP 历史缓存，仅拉取最新少量对局，
// 并将新增对局连续合并回同玩家已缓存的首页（如 20 场页）；首 5 局未找到衔接点时
// 严禁写入断档缓存或刷新缓存时间，而是补拉完整连续首页后再原子写回。
func (p *sgpProvider) probeLatestHistoryOn(ctx context.Context, client *LCUClient, serverID, puuid string, probeCount int, tags []string) (sgpLatestProbeResult, error) {
	if probeCount <= 0 {
		probeCount = 5
	}
	if probeCount > 20 {
		probeCount = 20
	}
	serverID = strings.ToUpper(strings.TrimSpace(serverID))
	tags = normalizeSGPMatchHistoryTags(tags)
	tagStr := strings.Join(tags, ",")

	p.mu.Lock()
	generation := p.historyGeneration
	p.mu.Unlock()

	latestGames, consumed, more, err := p.matchHistoryFilteredOn(ctx, client, serverID, puuid, 0, probeCount, tags, false)
	if err != nil {
		return sgpLatestProbeResult{}, err
	}
	fetchedAt := time.Now()

	result := sgpLatestProbeResult{
		Games:           latestGames,
		Consumed:        consumed,
		More:            more,
		NewMatchesCount: len(latestGames),
		FetchedAt:       fetchedAt,
	}

	prefix := sourceScopedKey(dataSourceSGP, fmt.Sprintf("%s|%s|0|", serverID, puuid))

	type cachedPageCandidate struct {
		key      string
		pageSize int
		page     sgpHistoryPage
	}
	collectCandidatesLocked := func() ([]cachedPageCandidate, *cachedPageCandidate) {
		candidates := make([]cachedPageCandidate, 0, 2)
		var base *cachedPageCandidate
		for key, entry := range p.historyCache {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			rest := strings.TrimPrefix(key, prefix)
			sizeText, entryTag, ok := strings.Cut(rest, "|")
			if !ok || entryTag != tagStr {
				continue
			}
			pageSize, convErr := strconv.Atoi(sizeText)
			if convErr != nil || pageSize <= 0 {
				continue
			}
			page, complete := p.materializeHistoryPageLocked(serverID, puuid, entry)
			if !complete {
				continue
			}
			candidates = append(candidates, cachedPageCandidate{key: key, pageSize: pageSize, page: page})
		}
		for i := range candidates {
			if base == nil || candidates[i].pageSize > base.pageSize {
				base = &candidates[i]
			}
		}
		return candidates, base
	}
	countNewAgainstKnown := func(games []*riotMatchInfo, known map[int64]bool) (int, bool) {
		newCount := 0
		verified := false
		for _, g := range games {
			if g == nil || g.GameID <= 0 {
				continue
			}
			if known[g.GameID] {
				verified = true
				break
			}
			newCount++
		}
		return newCount, verified
	}

	p.mu.Lock()
	candidates, baseCandidate := collectCandidatesLocked()
	if baseCandidate == nil {
		p.mu.Unlock()
		p.recordObservation(map[string]any{
			"event":             "sgp_latest_probe",
			"probe_count":       probeCount,
			"had_cached_page":   false,
			"new_games":         result.NewMatchesCount,
			"unchanged":         result.Unchanged,
			"boundary_verified": false,
		})
		return result, nil
	}

	result.HadCachedPage = true
	oldAt := baseCandidate.page.at
	targetPageSize := baseCandidate.pageSize
	known := make(map[int64]bool, len(baseCandidate.page.games))
	for _, g := range baseCandidate.page.games {
		if g != nil && g.GameID > 0 {
			known[g.GameID] = true
		}
	}
	newCount, verified := countNewAgainstKnown(latestGames, known)
	unchanged := newCount == 0 && (verified || (len(latestGames) == 0 && len(baseCandidate.page.games) == 0))

	// 首 5 局未找到与旧缓存首页的衔接点：释放锁，绝不提前写回或刷新缓存时间，改为补拉完整连续首页。
	if !unchanged && !verified {
		p.mu.Unlock()
		replaceMatches := true
		if more {
			backfillCount := max(defaultMatchCount, targetPageSize)
			fullGames, fullConsumed, fullMore, fullErr := p.matchHistoryFilteredOn(ctx, client, serverID, puuid, 0, backfillCount, tags, false)
			if fullErr != nil {
				p.recordObservation(map[string]any{
					"event":             "sgp_latest_probe",
					"probe_count":       probeCount,
					"had_cached_page":   true,
					"new_games":         newCount,
					"unchanged":         false,
					"boundary_verified": false,
					"backfill_failed":   true,
				})
				return sgpLatestProbeResult{HadCachedPage: true, FetchedAt: oldAt}, fullErr
			}
			fetchedAt = time.Now()
			latestGames = fullGames
			consumed = fullConsumed
			more = fullMore
			newCount, verified = countNewAgainstKnown(latestGames, known)
		}
		// 仅当确认接上旧首页，或已取得完整连续首页（>= targetPageSize 或上游无更多）才允许写回缓存。
		if !verified && more && consumed < targetPageSize {
			return sgpLatestProbeResult{HadCachedPage: true, FetchedAt: oldAt}, errors.New("SGP 补拉首页未完整衔接，保留旧缓存")
		}

		result.Games = latestGames
		result.Consumed = consumed
		result.More = more
		result.NewMatchesCount = newCount
		result.BoundaryVerified = verified
		result.Unchanged = false
		result.ReplaceMatches = replaceMatches
		result.FetchedAt = fetchedAt

		p.mu.Lock()
		if p.historyGeneration == generation {
			candidates, _ = collectCandidatesLocked()
			store := p.historyGamesLocked()
			for _, g := range latestGames {
				if g != nil && g.GameID > 0 {
					store.putSGP(serverID, g)
				}
			}
			for _, candidate := range candidates {
				seen := make(map[int64]bool, len(latestGames)+len(candidate.page.games))
				mergedIDs := make([]int64, 0, candidate.pageSize)
				clipped := false
				appendGame := func(g *riotMatchInfo) {
					if g == nil || g.GameID <= 0 || seen[g.GameID] {
						return
					}
					seen[g.GameID] = true
					if len(mergedIDs) < candidate.pageSize {
						mergedIDs = append(mergedIDs, g.GameID)
					} else {
						clipped = true
					}
				}
				for _, g := range latestGames {
					appendGame(g)
				}
				// 只有真正接上旧首页时才拼接旧页，否则（如新增 >= 20 局）以最新连续首页整体替换，避免断档。
				if verified {
					for _, g := range candidate.page.games {
						appendGame(g)
					}
				}
				entryMore := more || clipped
				if verified {
					entryMore = candidate.page.more || clipped || more
				}
				entry := sgpHistoryCacheEntry{
					at:           fetchedAt,
					lastUsed:     p.nextHistoryLastUsed(fetchedAt),
					gameIDs:      mergedIDs,
					consumed:     len(mergedIDs),
					decodeFailed: 0,
					more:         entryMore,
					bytes:        64 + 8*len(mergedIDs),
				}
				if previous, ok := p.historyCache[candidate.key]; ok {
					p.historyBytes -= previous.bytes
				}
				p.historyCache[candidate.key] = entry
				p.historyBytes += entry.bytes
			}
			// 新增 >= 20 局整页替换时，清理同玩家的分队列标签缓存页，确保近期排位统计同步刷新。
			if !verified && tagStr == "" {
				for key, entry := range p.historyCache {
					if !strings.HasPrefix(key, prefix) {
						continue
					}
					rest := strings.TrimPrefix(key, prefix)
					_, entryTag, ok := strings.Cut(rest, "|")
					if ok && entryTag != "" {
						p.historyBytes -= entry.bytes
						delete(p.historyCache, key)
					}
				}
			}
			if p.historyBytes < 0 {
				p.historyBytes = 0
			}
		}
		p.mu.Unlock()

		p.recordObservation(map[string]any{
			"event":             "sgp_latest_probe",
			"probe_count":       probeCount,
			"had_cached_page":   result.HadCachedPage,
			"new_games":         result.NewMatchesCount,
			"unchanged":         result.Unchanged,
			"boundary_verified": result.BoundaryVerified,
			"replace_matches":   result.ReplaceMatches,
		})
		return result, nil
	}

	result.NewMatchesCount = newCount
	result.BoundaryVerified = verified
	result.Unchanged = unchanged

	if p.historyGeneration == generation {
		store := p.historyGamesLocked()
		for _, g := range latestGames {
			if g != nil && g.GameID > 0 {
				store.putSGP(serverID, g)
			}
		}
		for _, candidate := range candidates {
			seen := make(map[int64]bool, len(latestGames)+len(candidate.page.games))
			mergedIDs := make([]int64, 0, candidate.pageSize)
			clipped := false
			appendGame := func(g *riotMatchInfo) {
				if g == nil || g.GameID <= 0 || seen[g.GameID] {
					return
				}
				seen[g.GameID] = true
				if len(mergedIDs) < candidate.pageSize {
					mergedIDs = append(mergedIDs, g.GameID)
				} else {
					clipped = true
				}
			}
			if !unchanged {
				for _, g := range latestGames[:newCount] {
					appendGame(g)
				}
			}
			for _, g := range candidate.page.games {
				appendGame(g)
			}
			entry := sgpHistoryCacheEntry{
				at:           fetchedAt,
				lastUsed:     p.nextHistoryLastUsed(fetchedAt),
				gameIDs:      mergedIDs,
				consumed:     len(mergedIDs),
				decodeFailed: 0,
				more:         candidate.page.more || clipped || more,
				bytes:        64 + 8*len(mergedIDs),
			}
			if previous, ok := p.historyCache[candidate.key]; ok {
				p.historyBytes -= previous.bytes
			}
			p.historyCache[candidate.key] = entry
			p.historyBytes += entry.bytes
		}
		if p.historyBytes < 0 {
			p.historyBytes = 0
		}
	}
	p.mu.Unlock()

	p.recordObservation(map[string]any{
		"event":             "sgp_latest_probe",
		"probe_count":       probeCount,
		"had_cached_page":   result.HadCachedPage,
		"new_games":         result.NewMatchesCount,
		"unchanged":         result.Unchanged,
		"boundary_verified": result.BoundaryVerified,
		"replace_matches":   result.ReplaceMatches,
	})
	return result, nil
}
