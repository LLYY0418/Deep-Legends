package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	appPortPattern              = regexp.MustCompile(`--app-port(?:=|\s+)"?(\d+)"?`)
	authPattern                 = regexp.MustCompile(`--remoting-auth-token(?:=|\s+)"?([^\s"]+)"?`)
	installPattern              = regexp.MustCompile(`--install-directory(?:=|\s+)("[^"]+"|[^\s]+)`)
	regionPattern               = regexp.MustCompile(`--region(?:=|\s+)"?([A-Za-z0-9_]+)"?`)
	rsoPlatformPattern          = regexp.MustCompile(`--rso_platform_id(?:=|\s+)"?([A-Za-z0-9_]+)"?`)
	errLCUNotFound              = errors.New("LeagueClient process was not found")
	errLCUCredentialsUnreadable = errors.New("LeagueClient process found but command-line credentials are unavailable")
	errLCUProbeFailed           = errors.New("LeagueClient credentials found but local API probe failed")
)

type processQueryResult struct {
	CommandLines []string
	ProcessIDs   []uint32
	ImagePaths   []string
	ProcessCount int
	Unreadable   int
	Method       string
}

type LCUDiscoveryStatus struct {
	DurationMS                                                           int64     `json:"durationMs"`
	Sweep                                                                bool      `json:"sweep"`
	ProbeMS                                                              int64     `json:"probeMs"`
	ProbeErrorKind                                                       string    `json:"probeErrorKind"`
	PortOpen                                                             bool      `json:"portOpen"`
	ProcessAt, CommandLineAt, CredentialsAt, PortOpenAt, SummonerReadyAt time.Time `json:"-"`
	AttemptAt                                                            time.Time `json:"attemptAt"`
	Method                                                               string    `json:"method"`
	ProcessCount                                                         int       `json:"processCount"`
	UnreadableProcesses                                                  int       `json:"unreadableProcesses"`
	CommandLineCount                                                     int       `json:"commandLineCount"`
	CredentialCandidates                                                 int       `json:"credentialCandidates"`
	LockfilesChecked                                                     int       `json:"lockfilesChecked"`
	LockfilesFound                                                       int       `json:"lockfilesFound"`
	ProbeFailures                                                        int       `json:"probeFailures"`
	Result                                                               string    `json:"result"`
	Detail                                                               string    `json:"detail"`
}

type LCUClient struct {
	historyGames          *historyGameCache
	discoverySummoner     *Summoner
	license               *licenseManager
	gameplaySummoners     gameplaySummonerCache
	acceptFocusSampling   atomic.Bool
	acceptFocusLastTrace  atomic.Value
	acceptFocusInspection acceptFocusInspection
	acceptFocusHistory    acceptFocusHistory
	acceptFocusOwner      atomic.Value
	objectiveClearMu      sync.Mutex
	claimExecutionMu      sync.Mutex
	claimSettlements      claimSettlements
	objectiveDiagnostics  objectiveDiagnostics
	mu                    sync.RWMutex
	sessionContext        context.Context
	baseURL               string
	token                 string
	http                  *http.Client
	port                  int
	source                string
	// region 与 rsoPlatform 来自客户端启动参数（例如 TENCENT / HN1），
	// 用于确定国服玩家所属的 SGP 大区服务器；读取失败时留空。
	region             string
	gameVersion        string
	rsoPlatform        string
	platformProbe      bool
	platformSource     string
	platformResolveMu  sync.Mutex
	platformAttempt    int
	platformFirstProbe time.Time
	platformNextProbe  time.Time
	hasRegionArg       bool
	hasPlatformArg     bool
	historyRetrySleep  func(context.Context, time.Duration) error
	// inventoryV1Failures remembers a client-version-specific dead endpoint
	// during this client session so every snapshot retry does not repeat it.
	inventoryV1Failures int
	inventoryV1Disabled bool
	queueLabelsMu       sync.Mutex
	queueLabels         map[int64]string
	queueLabelsLoaded   bool
	queueLabelsLoading  bool
	diagnosticMu        sync.Mutex
	diagnosticObserve   func(map[string]any)
	requestStarted      func(time.Time)
	requestDiagnostics  map[string]*lcuRequestDiagnosticBucket
}

// Successful fast LCU requests are summarized per method+path+status over
// this window; failures and slow requests are still written one by one. A
// 60s window produced ~1,400 lcu_request rows in one export, so the summary
// period is five minutes and each bucket keeps a bounded sample set.
const (
	lcuRequestDiagnosticWindow      = 5 * time.Minute
	lcuRequestDiagnosticSampleLimit = 4096
)

type lcuRequestTrace struct {
	mu            sync.Mutex
	startedAt     time.Time
	getConnAt     time.Time
	tlsStartedAt  time.Time
	connWait      time.Duration
	tls           time.Duration
	ttfb          time.Duration
	connectionGot bool
	connReused    bool
}

type lcuRequestDiagnosticSample struct {
	durationMS int64
	connWaitMS int64
	tlsMS      int64
	ttfbMS     int64
	connReused bool
	httpStatus int
}

type lcuRequestDiagnosticBucket struct {
	windowStart time.Time
	method      string
	path        string
	samples     []lcuRequestDiagnosticSample
	// overflow counts successful requests beyond the sample limit; they all
	// returned 2xx within the fast threshold, so only the count is kept.
	overflow       int
	overflowStatus map[string]int
}

func newLCURequestTrace() *lcuRequestTrace {
	trace := &lcuRequestTrace{startedAt: time.Now()}
	return trace
}

func (t *lcuRequestTrace) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(string) {
			t.mu.Lock()
			t.getConnAt = time.Now()
			t.mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			now := time.Now()
			if !t.getConnAt.IsZero() {
				t.connWait = now.Sub(t.getConnAt)
			}
			t.connectionGot = true
			t.connReused = info.Reused
			t.mu.Unlock()
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			t.tlsStartedAt = time.Now()
			t.mu.Unlock()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			t.mu.Lock()
			if !t.tlsStartedAt.IsZero() {
				t.tls = time.Since(t.tlsStartedAt)
			}
			t.mu.Unlock()
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			t.ttfb = time.Since(t.startedAt)
			t.mu.Unlock()
		},
	}
}

func (t *lcuRequestTrace) sample(status int) lcuRequestDiagnosticSample {
	t.mu.Lock()
	defer t.mu.Unlock()
	return lcuRequestDiagnosticSample{
		durationMS: diagnosticDurationMS(time.Since(t.startedAt)), connWaitMS: diagnosticDurationMS(t.connWait),
		tlsMS: diagnosticDurationMS(t.tls), ttfbMS: diagnosticDurationMS(t.ttfb), connReused: t.connectionGot && t.connReused,
		httpStatus: status,
	}
}

func diagnosticDurationMS(value time.Duration) int64 {
	if value <= 0 {
		return 0
	}
	if milliseconds := value.Milliseconds(); milliseconds > 0 {
		return milliseconds
	}
	return 1
}

func (c *LCUClient) setDiagnosticObserver(observe func(map[string]any)) {
	if c == nil {
		return
	}
	c.diagnosticMu.Lock()
	c.diagnosticObserve = observe
	c.diagnosticMu.Unlock()
}

func (c *LCUClient) recordRequestDiagnostic(method, path string, trace *lcuRequestTrace, status int) {
	if c == nil || trace == nil {
		return
	}
	sample := trace.sample(status)
	if status < 200 || status >= 300 || sample.durationMS > 1000 {
		c.diagnosticMu.Lock()
		observe := c.diagnosticObserve
		c.diagnosticMu.Unlock()
		if observe != nil {
			observe(lcuRequestDiagnosticEvent(&lcuRequestDiagnosticBucket{windowStart: time.Now(), method: method, path: lcuDiagnosticPath(path), samples: []lcuRequestDiagnosticSample{sample}}))
		}
		return
	}
	now := time.Now()
	windowStart := now.Truncate(lcuRequestDiagnosticWindow)
	method = strings.ToUpper(strings.TrimSpace(method))
	normalizedPath := lcuDiagnosticPath(path)
	key := method + "\x00" + normalizedPath
	var completed []map[string]any
	c.diagnosticMu.Lock()
	if c.diagnosticObserve == nil {
		c.diagnosticMu.Unlock()
		return
	}
	if c.requestDiagnostics == nil {
		c.requestDiagnostics = make(map[string]*lcuRequestDiagnosticBucket)
	}
	for oldKey, old := range c.requestDiagnostics {
		if !old.windowStart.Equal(windowStart) {
			completed = append(completed, lcuRequestDiagnosticEvent(old))
			delete(c.requestDiagnostics, oldKey)
		}
	}
	bucket := c.requestDiagnostics[key]
	if bucket == nil {
		bucket = &lcuRequestDiagnosticBucket{windowStart: windowStart, method: method, path: normalizedPath}
		c.requestDiagnostics[key] = bucket
	}
	if len(bucket.samples) < lcuRequestDiagnosticSampleLimit {
		bucket.samples = append(bucket.samples, trace.sample(status))
	} else {
		bucket.overflow++
		if bucket.overflowStatus == nil {
			bucket.overflowStatus = make(map[string]int)
		}
		bucket.overflowStatus[strconv.Itoa(status)]++
	}
	observe := c.diagnosticObserve
	c.diagnosticMu.Unlock()
	if len(completed) > 0 {
		for _, event := range lcuRequestDiagnosticWindows(completed) {
			observe(event)
		}
	}
}

func (c *LCUClient) flushRequestDiagnostics() {
	if c == nil {
		return
	}
	c.diagnosticMu.Lock()
	observe := c.diagnosticObserve
	events := make([]map[string]any, 0, len(c.requestDiagnostics))
	for _, bucket := range c.requestDiagnostics {
		if len(bucket.samples) > 0 {
			events = append(events, lcuRequestDiagnosticEvent(bucket))
		}
	}
	c.requestDiagnostics = make(map[string]*lcuRequestDiagnosticBucket)
	c.diagnosticMu.Unlock()
	if observe != nil {
		for _, event := range lcuRequestDiagnosticWindows(events) {
			observe(event)
		}
	}
}

// flushExpiredRequestDiagnostics publishes idle request buckets while the LCU
// connection remains open. A later request to the same path is not required.
func (c *LCUClient) flushExpiredRequestDiagnostics(now time.Time) {
	if c == nil {
		return
	}
	c.diagnosticMu.Lock()
	observe := c.diagnosticObserve
	events := make([]map[string]any, 0)
	for key, bucket := range c.requestDiagnostics {
		if len(bucket.samples) == 0 || !now.After(bucket.windowStart.Add(lcuRequestDiagnosticWindow)) {
			continue
		}
		events = append(events, lcuRequestDiagnosticEvent(bucket))
		delete(c.requestDiagnostics, key)
	}
	c.diagnosticMu.Unlock()
	if observe != nil {
		for _, event := range lcuRequestDiagnosticWindows(events) {
			observe(event)
		}
	}
}

func (c *LCUClient) runRequestDiagnosticFlush(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case now := <-ticks:
			c.flushExpiredRequestDiagnostics(now)
		case <-ctx.Done():
			c.flushRequestDiagnostics()
			return
		}
	}
}

func lcuRequestDiagnosticEvent(bucket *lcuRequestDiagnosticBucket) map[string]any {
	durations := make([]int64, 0, len(bucket.samples))
	connWaits := make([]int64, 0, len(bucket.samples))
	tlsTimes := make([]int64, 0, len(bucket.samples))
	ttfbTimes := make([]int64, 0, len(bucket.samples))
	statusCounts := make(map[string]int)
	reused := 0
	for _, sample := range bucket.samples {
		durations = append(durations, sample.durationMS)
		connWaits = append(connWaits, sample.connWaitMS)
		tlsTimes = append(tlsTimes, sample.tlsMS)
		ttfbTimes = append(ttfbTimes, sample.ttfbMS)
		statusCounts[strconv.Itoa(sample.httpStatus)]++
		if sample.connReused {
			reused++
		}
	}
	for code, count := range bucket.overflowStatus {
		statusCounts[code] += count
	}
	event := map[string]any{
		"event": "lcu_request", "method": bucket.method, "path": bucket.path, "window_start": bucket.windowStart.UTC().Format(time.RFC3339),
		"count": len(bucket.samples) + bucket.overflow, "duration_ms": lcuMetricSummary(durations), "conn_wait_ms": lcuMetricSummary(connWaits),
		"tls_ms": lcuMetricSummary(tlsTimes), "ttfb_ms": lcuMetricSummary(ttfbTimes),
		"conn_reused": reused > 0, "reused_ratio": float64(reused) / float64(max(1, len(bucket.samples))), "http_status": statusCounts,
	}
	if bucket.overflow > 0 {
		event["samples_capped"] = bucket.overflow
	}
	return event
}

func lcuMetricSummary(values []int64) map[string]int64 {
	if len(values) == 0 {
		return map[string]int64{"p50": 0, "p90": 0, "p95": 0, "max": 0}
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	percentile := func(value float64) int64 {
		index := int(value*float64(len(sorted)-1) + 0.5)
		return sorted[index]
	}
	return map[string]int64{"p50": percentile(0.50), "p90": percentile(0.90), "p95": percentile(.95), "max": sorted[len(sorted)-1]}
}

func lcuDiagnosticPath(value string) string {
	parsed, err := url.ParseRequestURI(value)
	if err != nil {
		return "/invalid"
	}
	path := parsed.Path
	// Fixed API names are not account identifiers. Keep these distinguishable
	// so a successful/failed read cannot be hidden under the same {id} bucket.
	switch path {
	case "/lol-champ-select/v1/all-grid-champions", "/lol-champ-select/v1/pickable-champion-ids", "/lol-champ-select/v1/bannable-champion-ids":
		return path
	}
	if path == "/lol-challenges/v1/update-player-preferences" || path == "/lol-challenges/v1/update-player-preferences/" {
		return "/lol-challenges/v1/update-player-preferences/"
	}
	const invitationPath = "/lol-lobby/v2/received-invitations"
	if path == invitationPath {
		return path
	}
	if strings.HasPrefix(path, invitationPath+"/") {
		parts := strings.Split(strings.TrimPrefix(path, invitationPath+"/"), "/")
		if len(parts) == 2 && (parts[1] == "accept" || parts[1] == "decline") {
			return invitationPath + "/{id}/" + parts[1]
		}
		return invitationPath + "/{id}"
	}
	if strings.HasPrefix(path, "/lol-ranked/v1/ranked-stats/") {
		return "/lol-ranked/v1/ranked-stats/{puuid}"
	}
	segments := strings.Split(path, "/")
	for index, segment := range segments {
		if len(segment) >= 20 || (len(segment) >= 5 && strings.IndexFunc(segment, func(r rune) bool { return r < '0' || r > '9' }) == -1) {
			segments[index] = "{id}"
		}
	}
	return strings.Join(segments, "/")
}

const inventoryV1FailureBudget = 3

func (c *LCUClient) noteInventoryV1Failure() (int, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inventoryV1Failures++
	if c.inventoryV1Failures >= inventoryV1FailureBudget {
		c.inventoryV1Disabled = true
	}
	return c.inventoryV1Failures, c.inventoryV1Disabled
}

func (c *LCUClient) resetInventoryV1Failures() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.inventoryV1Failures = 0
	c.inventoryV1Disabled = false
	c.mu.Unlock()
}

func (c *LCUClient) disableInventoryV1() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.inventoryV1Disabled = true
	c.mu.Unlock()
}

func (c *LCUClient) inventoryV1DisabledNow() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.inventoryV1Disabled
}

type LCUHTTPError struct {
	Method     string
	Path       string
	StatusCode int
	ErrorCode  string
	Message    string
}

func (e *LCUHTTPError) Error() string {
	method := e.Method
	if method == "" {
		method = http.MethodGet
	}
	detail := strings.TrimSpace(e.ErrorCode)
	if detail == "" {
		detail = strings.TrimSpace(e.Message)
	}
	if detail != "" {
		return fmt.Sprintf("LCU %s %s: HTTP %d (%s)", method, e.Path, e.StatusCode, detail)
	}
	return fmt.Sprintf("LCU %s %s: HTTP %d", method, e.Path, e.StatusCode)
}

type Summoner struct {
	SummonerID    int64  `json:"summonerId"`
	AccountID     int64  `json:"accountId,omitempty"`
	PUUID         string `json:"puuid,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	GameName      string `json:"gameName,omitempty"`
	TagLine       string `json:"tagLine,omitempty"`
	ProfileIconID int64  `json:"profileIconId,omitempty"`
	SummonerLevel int64  `json:"summonerLevel,omitempty"`
	// Privacy 为 "PRIVATE" 表示玩家开启了“隐藏战绩”；界面据此在
	// 总览头部展示“隐藏战绩”标签，不影响战绩加载本身。
	Privacy string `json:"privacy,omitempty"`
}

func discoverLCUFromProcessesWith(query processQueryResult, commandErr error, candidates func([]string) []string, started time.Time, initialize ...func(*LCUClient)) (found *LCUClient, report LCUDiscoveryStatus, resultErr error) {
	defer func() { report.DurationMS = time.Since(started).Milliseconds() }()
	report = LCUDiscoveryStatus{AttemptAt: time.Now(), Result: "searching"}
	lines := query.CommandLines
	report.Method = query.Method
	report.ProcessCount = query.ProcessCount
	report.UnreadableProcesses = query.Unreadable
	report.CommandLineCount = len(lines)
	if query.ProcessCount > 0 {
		report.ProcessAt = started
	}
	if len(lines) > 0 {
		report.CommandLineAt = time.Now()
	}
	for _, commandLine := range lines {
		if client, ok := clientFromCommandLine(commandLine); ok {
			report.CredentialCandidates++
			report.CredentialsAt = time.Now()
			client.source = "process"
			for _, init := range initialize {
				if init != nil {
					init(client)
				}
			}
			if err := probeDiscoveredClient(client, &report); err == nil {
				report.Result = "connected"
				report.Detail = "已通过客户端进程连接"
				return client, report, nil
			}
			report.ProbeFailures++
			if report.PortOpen {
				report.Result = "probe-failed"
				report.Detail = "客户端端口已响应，等待召唤师"
				return client, report, errLCUProbeFailed
			}
			client.Close()
		}
	}

	var lockfiles []string
	// Only a successful, unambiguous empty process snapshot may skip disk I/O.
	// Permission/query failures must retain the lockfile recovery path.
	if commandErr != nil || query.ProcessCount > 0 || query.Unreadable > 0 || len(lines) > 0 {
		if commandErr != nil || query.Unreadable > 0 || len(lines) == 0 {
			report.Sweep = true
			lockfiles = candidates(lines)
		} else {
			lockfiles = targetedLockfileCandidates(query)
		}
	}
	report.LockfilesChecked = len(lockfiles)
	for _, path := range lockfiles {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			report.LockfilesFound++
		}
		client, err := clientFromLockfile(path)
		if err == nil {
			client.source = "lockfile"
			for _, init := range initialize {
				if init != nil {
					init(client)
				}
			}
			report.CredentialCandidates++
			report.CredentialsAt = time.Now()
			if err := probeDiscoveredClient(client, &report); err == nil {
				report.Result = "connected"
				report.Detail = "已通过客户端 lockfile 连接"
				return client, report, nil
			}
			report.ProbeFailures++
			if report.PortOpen {
				report.Result = "probe-failed"
				report.Detail = "客户端端口已响应，等待召唤师"
				return client, report, errLCUProbeFailed
			}
			client.Close()
		}
	}
	if commandErr != nil {
		report.Result = "process-query-failed"
		report.Detail = "客户端进程查询失败"
		return nil, report, fmt.Errorf("LeagueClient process lookup failed: %w", commandErr)
	}
	if report.CredentialCandidates > 0 || report.LockfilesFound > 0 {
		report.Result = "probe-failed"
		report.Detail = "已找到客户端凭据，但本地接口尚未响应"
		return nil, report, errLCUProbeFailed
	}
	if report.ProcessCount > 0 {
		report.Result = "credentials-unreadable"
		report.Detail = "已检测到客户端进程，但无法读取连接凭据"
		return nil, report, errLCUCredentialsUnreadable
	}
	report.Result = "process-not-found"
	report.Detail = "未检测到 LeagueClientUx 进程"
	return nil, report, errLCUNotFound
}

func leagueProcessCommands(ctx context.Context, allowFallback func() bool) (processQueryResult, error) {
	native, nativeErr := nativeLeagueProcessCommands()
	if nativeErr == nil && (native.ProcessCount == 0 || len(native.CommandLines) > 0) {
		return native, nil
	}
	if ctx.Err() != nil {
		return native, ctx.Err()
	}
	if !allowFallback() {
		return native, nativeErr
	}
	fallback, fallbackErr := powerShellLeagueProcessCommands(ctx)
	if fallbackErr == nil {
		fallback.ImagePaths = native.ImagePaths
		fallback.ProcessIDs = native.ProcessIDs
		if native.ProcessCount > fallback.ProcessCount {
			fallback.ProcessCount = native.ProcessCount
		}
		if native.Unreadable > fallback.Unreadable {
			fallback.Unreadable = native.Unreadable
		}
		return fallback, nil
	}
	if nativeErr != nil {
		return processQueryResult{Method: "native+powershell"}, fmt.Errorf("native: %v; powershell: %w", nativeErr, fallbackErr)
	}
	return native, nil
}

func powerShellLeagueProcessCommands(parent context.Context) (processQueryResult, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	script := `$names = @('LeagueClientUx.exe','LeagueClient.exe'); $items = @(Get-CimInstance Win32_Process | Where-Object { $names -contains $_.Name }); Write-Output ('COUNT:' + $items.Count); foreach ($item in $items) { if ([string]::IsNullOrWhiteSpace($item.CommandLine)) { Write-Output 'UNREADABLE' } else { Write-Output ('CMD:' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($item.CommandLine))) } }`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.WaitDelay = 250 * time.Millisecond
	hideCommandWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return processQueryResult{Method: "powershell"}, fmt.Errorf("powershell process query failed: %w", err)
	}
	return parsePowerShellProcessOutput(output, "powershell")
}

func parsePowerShellProcessOutput(output []byte, method string) (processQueryResult, error) {
	result := processQueryResult{Method: method}
	countSeen := false
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "COUNT:"):
			if countSeen {
				return result, errors.New("process query returned duplicate COUNT")
			}
			count, parseErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "COUNT:")))
			if parseErr != nil || count < 0 {
				return result, errors.New("process query returned an invalid COUNT")
			}
			result.ProcessCount = count
			countSeen = true
		case line == "UNREADABLE":
			result.Unreadable++
		case strings.HasPrefix(line, "CMD:"):
			decoded, decodeErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "CMD:"))
			if decodeErr != nil || len(decoded) == 0 {
				return result, errors.New("process query returned an invalid command line")
			}
			result.CommandLines = append(result.CommandLines, string(decoded))
		}
	}
	if !countSeen {
		return result, errors.New("process query did not return COUNT")
	}
	accounted := len(result.CommandLines) + result.Unreadable
	if accounted > result.ProcessCount {
		return result, errors.New("process query returned inconsistent process counts")
	}
	result.Unreadable += result.ProcessCount - accounted
	return result, nil
}

func clientFromCommandLine(commandLine string) (*LCUClient, bool) {
	lower := strings.ToLower(commandLine)
	if !strings.Contains(lower, "leagueclientux.exe") && !strings.Contains(lower, "leagueclient.exe") {
		return nil, false
	}
	portMatch := appPortPattern.FindStringSubmatch(commandLine)
	authMatch := authPattern.FindStringSubmatch(commandLine)
	if len(portMatch) != 2 || len(authMatch) != 2 {
		return nil, false
	}
	port, err := strconv.Atoi(portMatch[1])
	if err != nil || port < 1 || port > 65535 {
		return nil, false
	}
	client := newLCUClient(port, authMatch[1])
	client.applyPlatformArgs(commandLine)
	return client, true
}

func (c *LCUClient) applyPlatformArgs(commandLine string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if match := regionPattern.FindStringSubmatch(commandLine); len(match) == 2 {
		c.region = strings.ToUpper(match[1])
		c.hasRegionArg = true
	}
	if match := rsoPlatformPattern.FindStringSubmatch(commandLine); len(match) == 2 {
		c.rsoPlatform = strings.ToUpper(match[1])
		c.hasPlatformArg = true
	}
	if c.hasRegionArg || c.hasPlatformArg {
		c.platformSource = "startup-args"
	}
	c.platformProbe = resolvedClientPlatform(c.region, c.rsoPlatform)
}

func resolvedClientPlatform(region, platform string) bool {
	if strings.EqualFold(region, "TENCENT") {
		return sgpPlatformCode.MatchString(strings.ToUpper(platform))
	}
	return riotPlatformFromClientRegion(platform) != ""
}

// Unknown identities retry with 2/4/8 second backoff. After 60 seconds only
// explicit status refreshes/identity-ready transitions probe the client.
func (c *LCUClient) platformInfo() (string, string) { return c.resolvePlatform(false) }
func (c *LCUClient) resolvePlatform(refresh bool) (string, string) {
	if c == nil {
		return "", ""
	}
	c.platformResolveMu.Lock()
	defer c.platformResolveMu.Unlock()
	c.mu.RLock()
	region, platform := c.region, c.rsoPlatform
	next, first := c.platformNextProbe, c.platformFirstProbe
	c.mu.RUnlock()
	if resolvedClientPlatform(region, platform) || c.http == nil {
		return region, platform
	}
	now := time.Now()
	if !next.IsZero() && now.Before(next) || !refresh && !first.IsZero() && now.Sub(first) >= 60*time.Second {
		return region, platform
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Never retain or diagnose any other command-line arguments.
	var args []string
	source := "command-line-query"
	if c.GetJSONContext(probeCtx, "/riotclient/command-line-args", &args) == nil {
		c.applyPlatformArgs(strings.Join(args, " "))
		c.mu.RLock()
		region, platform = c.region, c.rsoPlatform
		c.mu.RUnlock()
	}
	if !resolvedClientPlatform(region, platform) {
		var loginPlatform string
		if c.GetJSONContext(probeCtx, "/lol-platform-config/v1/namespaces/LoginDataPacket/platformId", &loginPlatform) == nil {
			if riotPlatform(loginPlatform) != "" {
				platform = strings.ToUpper(loginPlatform)
				source = "login-data-packet"
			}
		}
	}
	if !resolvedClientPlatform(region, platform) {
		// Prefer the observed command-line region; locale is a last fallback.
		if mapped := riotPlatformFromClientRegion(region); mapped != "" {
			platform = strings.ToUpper(mapped)
		} else {
			var locale struct {
				Region string `json:"region"`
			}
			if c.GetJSONContext(probeCtx, "/riotclient/region-locale", &locale) == nil && locale.Region != "" {
				region = strings.ToUpper(locale.Region)
				platform = strings.ToUpper(riotPlatformFromClientRegion(region))
				source = "region-locale"
			}
		}
	}
	c.mu.Lock()
	c.region, c.rsoPlatform, c.platformSource = region, platform, source
	c.platformProbe = resolvedClientPlatform(region, platform)
	c.platformAttempt++
	if c.platformFirstProbe.IsZero() {
		c.platformFirstProbe = now
	}
	delay := time.Duration(1<<min(c.platformAttempt, 3)) * time.Second
	c.platformNextProbe = now.Add(delay)
	c.mu.Unlock()
	c.diagnosticMu.Lock()
	observe := c.diagnosticObserve
	c.diagnosticMu.Unlock()
	if observe != nil {
		observe(clientPlatformDiagnosticSnapshot(c))
	}
	return region, platform
}

func (c *LCUClient) retryPlatformAfterIdentityReady() {
	c.mu.Lock()
	if !resolvedClientPlatform(c.region, c.rsoPlatform) {
		c.platformNextProbe = time.Time{}
	}
	c.mu.Unlock()
	c.resolvePlatform(true)
}

func lockfileCandidates(commandLines []string) []string {
	var candidates []string
	for _, commandLine := range commandLines {
		match := installPattern.FindStringSubmatch(commandLine)
		if len(match) == 2 {
			dir := strings.Trim(match[1], `"`)
			candidates = append(candidates, filepath.Join(dir, "lockfile"))
		}
	}
	if programData := os.Getenv("ProgramData"); programData != "" {
		candidates = append(candidates,
			filepath.Join(programData, "Riot Games", "League of Legends", "lockfile"),
			filepath.Join(programData, "Tencent", "League of Legends", "lockfile"),
		)
	}
	for _, envName := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		if root := os.Getenv(envName); root != "" {
			candidates = append(candidates,
				filepath.Join(root, "Riot Games", "League of Legends", "lockfile"),
				filepath.Join(root, "Tencent Games", "英雄联盟", "LeagueClient", "lockfile"),
				filepath.Join(root, "腾讯游戏", "英雄联盟", "LeagueClient", "lockfile"),
			)
		}
	}
	for driveLetter := 'C'; driveLetter <= 'Z'; driveLetter++ {
		drive := string(driveLetter) + ":"
		candidates = append(candidates,
			filepath.Join(drive+`\`, "Riot Games", "League of Legends", "lockfile"),
			filepath.Join(drive+`\`, "Program Files", "Riot Games", "League of Legends", "lockfile"),
			filepath.Join(drive+`\`, "Program Files (x86)", "Riot Games", "League of Legends", "lockfile"),
			filepath.Join(drive+`\`, "Tencent Games", "英雄联盟", "LeagueClient", "lockfile"),
			filepath.Join(drive+`\`, "WeGameApps", "英雄联盟", "LeagueClient", "lockfile"),
			filepath.Join(drive+`\`, "WeGameApps", "yxlm", "LeagueClient", "lockfile"),
			filepath.Join(drive+`\`, "WeGame", "WeGameApps", "yxlm", "LeagueClient", "lockfile"),
			filepath.Join(drive+`\`, "Program Files", "腾讯游戏", "英雄联盟", "lockfile"),
			filepath.Join(drive+`\`, "腾讯游戏", "英雄联盟", "LeagueClient", "lockfile"),
			filepath.Join(drive+`\`, "英雄联盟", "LeagueClient", "lockfile"),
		)
	}
	seen := map[string]bool{}
	var unique []string
	for _, candidate := range candidates {
		key := strings.ToLower(filepath.Clean(candidate))
		if !seen[key] {
			seen[key] = true
			unique = append(unique, candidate)
		}
	}
	return unique
}

func clientFromLockfile(path string) (*LCUClient, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(strings.TrimSpace(string(data)), ":", 5)
	if len(parts) != 5 {
		return nil, fmt.Errorf("invalid lockfile %s", path)
	}
	if !strings.Contains(strings.ToLower(parts[0]), "leagueclient") {
		return nil, fmt.Errorf("invalid lockfile client")
	}
	port, err := strconv.Atoi(parts[2])
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid lockfile port")
	}
	if strings.TrimSpace(parts[3]) == "" || !strings.EqualFold(strings.TrimSpace(parts[4]), "https") {
		return nil, fmt.Errorf("invalid lockfile credentials or protocol")
	}
	return newLCUClient(port, parts[3]), nil
}

func newLCUClient(port int, token string) *LCUClient {
	transport := &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // LCU uses a self-signed certificate on loopback only.
			MinVersion:         tls.VersionTLS12,
		},
		DisableKeepAlives:   false,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	return &LCUClient{
		baseURL: fmt.Sprintf("https://127.0.0.1:%d", port),
		token:   token,
		port:    port,
		http: &http.Client{
			Transport: transport,
			Timeout:   8 * time.Second,
		},
	}
}

const discoveryProbeTimeout = 1500 * time.Millisecond

var errLCUNoSummoner = errors.New("LCU probe returned no active summoner")

func (c *LCUClient) probe() error {
	return c.probeContext(context.Background(), 8*time.Second)
}

func (c *LCUClient) probeContext(parent context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var value Summoner
	if err := c.RequestJSON(ctx, http.MethodGet, "/lol-summoner/v1/current-summoner", nil, &value); err != nil {
		return err
	}
	if value.SummonerID <= 0 {
		return errLCUNoSummoner
	}
	return nil
}
func (c *LCUClient) discoveryProbe(parent context.Context) (Summoner, bool, error) {
	ctx, cancel := context.WithTimeout(parent, discoveryProbeTimeout)
	defer cancel()
	var value Summoner
	data, err := c.GetBytesContext(ctx, "/lol-summoner/v1/current-summoner")
	if err != nil {
		var httpErr *LCUHTTPError
		return value, errors.As(err, &httpErr), err
	}
	// A response with a not-yet-initialized/malformed body still proves the
	// port is open. Subscribe immediately instead of waiting for another poll.
	if json.Unmarshal(data, &value) != nil || value.SummonerID <= 0 {
		return value, true, errLCUNoSummoner
	}
	c.mu.Lock()
	c.discoverySummoner = &value
	c.mu.Unlock()
	return value, true, nil
}
func probeDiscoveredClient(client *LCUClient, report *LCUDiscoveryStatus) error {
	started := time.Now()
	_, portOpen, err := client.discoveryProbe(context.Background())
	report.ProbeMS += time.Since(started).Milliseconds()
	report.ProbeErrorKind = discoveryProbeErrorKind(err)
	report.PortOpen = portOpen
	if portOpen {
		report.PortOpenAt = time.Now()
	}
	if err == nil {
		report.SummonerReadyAt = time.Now()
	}
	return err
}
func discoveryProbeErrorKind(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errLCUNoSummoner) {
		return "no-summoner"
	}
	if errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(strings.ToLower(err.Error()), "connection refused") || strings.Contains(err.Error(), "actively refused") {
		return "refused"
	}
	var httpErr *LCUHTTPError
	if errors.As(err, &httpErr) {
		return fmt.Sprintf("http-%d", httpErr.StatusCode)
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if strings.Contains(strings.ToLower(err.Error()), "tls") || strings.Contains(strings.ToLower(err.Error()), "certificate") {
		return "tls"
	}
	return "other"
}
func targetedLockfileCandidates(query processQueryResult) []string {
	paths := []string{}
	for _, line := range query.CommandLines {
		if match := installPattern.FindStringSubmatch(line); len(match) == 2 {
			paths = append(paths, filepath.Join(strings.Trim(match[1], `"`), "lockfile"))
		}
	}
	for _, path := range query.ImagePaths {
		paths = append(paths, filepath.Join(filepath.Dir(path), "lockfile"))
	}
	seen := map[string]bool{}
	unique := []string{}
	for _, path := range paths {
		key := strings.ToLower(filepath.Clean(path))
		if !seen[key] {
			seen[key] = true
			unique = append(unique, path)
		}
	}
	return unique
}

func (c *LCUClient) GetJSON(path string, target any) error {
	return c.GetJSONContext(context.Background(), path, target)
}

func (c *LCUClient) GetJSONContext(ctx context.Context, path string, target any) error {
	data, err := c.GetBytesContext(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// RequestJSON performs a narrowly scoped JSON request against the authenticated
// loopback LCU service. Callers remain responsible for using a fixed, reviewed
// endpoint; arbitrary paths are never accepted from the renderer.
func (c *LCUClient) RequestJSON(ctx context.Context, method, path string, body, target any) error {
	ctx, finishSession := c.sessionRequestContext(ctx)
	defer finishSession()
	ctx, release, gateErr := c.licenseRequestContext(ctx)
	if gateErr != nil {
		return gateErr
	}
	defer release()
	if err := validateLCURequestPath(path); err != nil {
		return err
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return fmt.Errorf("unsupported LCU method %q", method)
	}
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode %s %s: %w", method, path, err)
		}
		if len(payload) > 1024*1024 {
			return errors.New("LCU request body exceeds 1 MiB")
		}
	}
	requestTrace := newLCURequestTrace()
	ctx = httptrace.WithClientTrace(ctx, requestTrace.clientTrace())
	httpStatus := 0
	defer func() {
		if status, ok := ctx.Value(lcuResponseStatusKey{}).(*atomic.Int64); ok {
			status.Store(int64(httpStatus))
		}
		if status, ok := ctx.Value(acceptFocusStatusKey{}).(*atomic.Int64); ok {
			status.Store(int64(httpStatus))
		}
		c.recordRequestDiagnostic(method, path, requestTrace, httpStatus)
	}()
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	token, ok := c.credentials()
	if !ok {
		return errors.New("LCU client credentials are no longer available")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("riot:" + token))
	request.Header.Set("Authorization", "Basic "+auth)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if err := c.licenseResult(ctx); err != nil {
		return err
	}
	c.noteRequestStarted()
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("LCU %s %s: %w", method, path, err)
	}
	httpStatus = response.StatusCode
	defer response.Body.Close()
	if err := c.licenseResult(ctx); err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		_, _ = io.Copy(io.Discard, response.Body)
		var payload struct {
			ErrorCode string `json:"errorCode"`
			Message   string `json:"message"`
		}
		_ = json.Unmarshal(data, &payload)
		return &LCUHTTPError{Method: method, Path: path, StatusCode: response.StatusCode, ErrorCode: payload.ErrorCode, Message: payload.Message}
	}
	if target == nil || response.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil
	}
	data, err := readLimited(response.Body, 4*1024*1024)
	if err != nil {
		return fmt.Errorf("LCU %s %s: %w", method, path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := c.licenseResult(ctx); err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return nil
}

func validateLCURequestPath(value string) error {
	if !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.Contains(value, `\`) {
		return errors.New("LCU path must be an absolute local path")
	}
	parsed, err := url.ParseRequestURI(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" {
		return errors.New("LCU path is invalid")
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("LCU path traversal is not allowed")
		}
	}
	return nil
}

func (c *LCUClient) GetBytes(path string) ([]byte, error) {
	return c.GetBytesContext(context.Background(), path)
}

func (c *LCUClient) GetBytesContext(ctx context.Context, path string) ([]byte, error) {
	ctx, finishSession := c.sessionRequestContext(ctx)
	defer finishSession()
	return c.getBytes(ctx, path, 16*1024*1024, "application/json, image/*;q=0.9, */*;q=0.1")
}

func (c *LCUClient) GetMediaBytes(path string) ([]byte, error) {
	return c.GetMediaBytesContext(context.Background(), path)
}

func (c *LCUClient) GetMediaBytesContext(ctx context.Context, path string) ([]byte, error) {
	return c.getBytes(ctx, path, 64*1024*1024, "video/webm, video/mp4;q=0.9, */*;q=0.1")
}

func (c *LCUClient) getBytes(ctx context.Context, path string, limit int64, accept string) ([]byte, error) {
	ctx, release, gateErr := c.licenseRequestContext(ctx)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()
	if !strings.HasPrefix(path, "/") {
		return nil, errors.New("LCU path must be absolute")
	}
	requestTrace := newLCURequestTrace()
	ctx = httptrace.WithClientTrace(ctx, requestTrace.clientTrace())
	httpStatus := 0
	defer func() {
		if status, ok := ctx.Value(lcuResponseStatusKey{}).(*atomic.Int64); ok {
			status.Store(int64(httpStatus))
		}
		c.recordRequestDiagnostic(http.MethodGet, path, requestTrace, httpStatus)
	}()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	token, ok := c.credentials()
	if !ok {
		return nil, errors.New("LCU client credentials are no longer available")
	}
	auth := base64.StdEncoding.EncodeToString([]byte("riot:" + token))
	request.Header.Set("Authorization", "Basic "+auth)
	request.Header.Set("Accept", accept)
	c.noteRequestStarted()
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("LCU GET %s: %w", path, err)
	}
	httpStatus = response.StatusCode
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, &LCUHTTPError{Method: http.MethodGet, Path: path, StatusCode: response.StatusCode}
	}
	if response.ContentLength > limit {
		return nil, fmt.Errorf("LCU GET %s: response exceeds %d MiB: %w", path, limit/(1024*1024), errResponseLimitExceeded)
	}
	data, err := readLimited(response.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("LCU GET %s: %w", path, err)
	}
	if err := c.licenseResult(ctx); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *LCUClient) credentials() (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token, c.token != ""
}

// Close removes the short-lived LCU credential from this process and releases
// idle loopback connections. The credential is never persisted or logged.
func (c *LCUClient) Close() {
	c.flushRequestDiagnostics()
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
	if transport, ok := c.http.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}

// Optional status sink includes successful HTTP responses with invalid JSON.
type lcuResponseStatusKey struct{}

// Production route summaries already contain exact sample percentiles. Legacy
// max-only rows may be packed, but cannot acquire invented percentiles.
func lcuRequestDiagnosticWindows(events []map[string]any) []map[string]any {
	groups := map[string][]map[string]any{}
	order := []string{}
	for _, event := range events {
		key := fmt.Sprint(event["window_start"])
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], event)
	}
	result := []map[string]any{}
	for _, key := range order {
		rows := groups[key]

		mergedRoutes := map[string]map[string]any{}
		orderRoutes := []string{}
		for _, row := range rows {
			statusRaw, _ := json.Marshal(row["http_status"])
			var statuses map[string]int
			_ = json.Unmarshal(statusRaw, &statuses)
			metricRaw, _ := json.Marshal(row["duration_ms"])
			var metric map[string]int64
			_ = json.Unmarshal(metricRaw, &metric)
			if _, exact := metric["p50"]; exact {
				result = append(result, row)
				continue
			}
			success := len(statuses) > 0 && metric["max"] <= 1000
			for code := range statuses {
				if code != "200" {
					success = false
				}
			}
			if !success {
				result = append(result, row)
				continue
			}
			route := fmt.Sprint(row["method"]) + ":" + fmt.Sprint(row["path"])
			prior := mergedRoutes[route]
			if prior == nil {
				copy := map[string]any{}
				for k, v := range row {
					copy[k] = v
				}
				copy["count"] = diagnosticInteger(row["count"])
				copy["duration_ms"] = map[string]int64{"max": metric["max"]}
				copy["http_status"] = map[string]int{"200": statuses["200"]}
				mergedRoutes[route] = copy
				orderRoutes = append(orderRoutes, route)
			} else {
				prior["count"] = prior["count"].(int) + diagnosticInteger(row["count"])
				prior["duration_ms"].(map[string]int64)["max"] = max(prior["duration_ms"].(map[string]int64)["max"], metric["max"])
				prior["http_status"].(map[string]int)["200"] += statuses["200"]
			}
		}
		rows = nil
		for _, route := range orderRoutes {
			rows = append(rows, mergedRoutes[route])
		}
		if len(rows) == 0 {
			continue
		}
		if len(rows) == 1 {
			result = append(result, rows[0])
			continue
		}
		paths := []map[string]any{}
		count := 0
		for _, row := range rows {
			count += row["count"].(int)
			paths = append(paths, map[string]any{"path": row["path"], "method": row["method"], "count": row["count"], "max_ms": row["duration_ms"].(map[string]int64)["max"], "http_status": row["http_status"]})
		}
		sort.Slice(paths, func(i, j int) bool { return fmt.Sprint(paths[i]["path"]) < fmt.Sprint(paths[j]["path"]) })
		merged := map[string]any{"event": "lcu_request", "window_start": key, "count": count, "paths": paths, "omitted_paths": 0}
		for {
			raw, _ := json.Marshal(merged)
			if len(raw) <= 1800 || len(paths) == 0 {
				break
			}
			paths = paths[:len(paths)-1]
			merged["paths"] = paths
			merged["omitted_paths"] = len(rows) - len(paths)
		}
		result = append(result, merged)
	}
	return result
}
