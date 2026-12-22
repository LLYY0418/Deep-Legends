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
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	lcuEventMaxBytes         = 8 * 1024 * 1024   // 单条事件完整读入内存上限（8 MiB）
	lcuEventDiscardLimit     = 256 * 1024 * 1024 // 单条消息丢弃绝对上限（256 MiB），超过才断开连接
	lcuEventHeaderProbeBytes = 4096              // 开头探测缓冲大小，用于尽早识别 URI
	lcuEventTailWindowBytes  = 2048              // 丢弃阶段尾部滑动窗口大小，用于提取尾部 URI
)

type lcuEventStreamOptions struct {
	maxBytes     int64
	discardLimit int64
	allowURI     func(uri string) bool
	onSkipped    func(reason, uri string, size int64)
}

type LCUEvent struct {
	Data      json.RawMessage `json:"data"`
	EventType string          `json:"eventType"`
	URI       string          `json:"uri"`
}

type lcuEventURIStat struct {
	URI       string `json:"uri"`
	LastBytes int    `json:"last_bytes"`
	Count     int    `json:"count"`
}

type lcuEventStreamError struct {
	Err     error
	TopURIs []lcuEventURIStat
}

func (e *lcuEventStreamError) Error() string { return e.Err.Error() }
func (e *lcuEventStreamError) Unwrap() error { return e.Err }

func topLCUEventURIStats(stats map[string]lcuEventURIStat, limit int) []lcuEventURIStat {
	result := make([]lcuEventURIStat, 0, len(stats))
	for _, stat := range stats {
		result = append(result, stat)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].LastBytes != result[j].LastBytes {
			return result[i].LastBytes > result[j].LastBytes
		}
		if result[i].Count != result[j].Count {
			return result[i].Count > result[j].Count
		}
		return result[i].URI < result[j].URI
	})
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result
}

var lcuEventClientHooks sync.Map

type lcuEventHooks struct {
	allowURI  func(uri string) bool
	onSkipped func(reason, uri string, size int64)
}

func (c *LCUClient) setEventStreamHooks(allowURI func(uri string) bool, onSkipped func(reason, uri string, size int64)) {
	if c == nil {
		return
	}
	if allowURI == nil && onSkipped == nil {
		lcuEventClientHooks.Delete(c)
		return
	}
	lcuEventClientHooks.Store(c, lcuEventHooks{allowURI: allowURI, onSkipped: onSkipped})
}

func (c *LCUClient) ListenEvents(ctx context.Context, onReady func(), onEvent func(LCUEvent)) error {
	var opts lcuEventStreamOptions
	if raw, ok := lcuEventClientHooks.Load(c); ok {
		if hooks, ok := raw.(lcuEventHooks); ok {
			opts.allowURI = hooks.allowURI
			opts.onSkipped = hooks.onSkipped
		}
	}
	return c.listenEventsWithOptions(ctx, onReady, onEvent, opts)
}

func (c *LCUClient) listenEventsWithOptions(ctx context.Context, onReady func(), onEvent func(LCUEvent), opts lcuEventStreamOptions) error {
	token, ok := c.credentials()
	if !ok {
		return errors.New("LCU client credentials are no longer available")
	}
	maxBytes := opts.maxBytes
	if maxBytes <= 0 {
		maxBytes = lcuEventMaxBytes
	}
	discardLimit := opts.discardLimit
	if discardLimit <= 0 {
		discardLimit = lcuEventDiscardLimit
	}
	if discardLimit < maxBytes {
		discardLimit = maxBytes
	}
	header := http.Header{}
	header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("riot:"+token)))
	dialer := websocket.Dialer{
		HandshakeTimeout: 8 * time.Second,
		Proxy:            nil,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // LCU is a self-signed TLS service on loopback.
			MinVersion:         tls.VersionTLS12,
		},
	}
	conn, response, err := dialer.DialContext(ctx, fmt.Sprintf("wss://127.0.0.1:%d/", c.port), header)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("LCU event stream unavailable: %w", err)
	}
	defer conn.Close()
	// 绝对上限设为 discardLimit（默认 256 MiB），单条超过 maxBytes（8 MiB）时流式跳过不断开。
	conn.SetReadLimit(discardLimit)
	if err := conn.WriteJSON([]any{5, "OnJsonApiEvent"}); err != nil {
		return fmt.Errorf("LCU event subscription failed: %w", err)
	}
	if onReady != nil {
		onReady()
	}

	done := make(chan struct{})
	goSafe("lcu_events.ListenEvents.1", func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	})
	defer close(done)
	uriStats := make(map[string]lcuEventURIStat)

	for {
		_, reader, err := conn.NextReader()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &lcuEventStreamError{Err: fmt.Errorf("LCU event stream closed: %w", err), TopURIs: topLCUEventURIStats(uriStats, 3)}
		}
		data, skipped, reason, skippedURI, totalBytes, err := readLCUEventFrame(reader, maxBytes, discardLimit, opts.allowURI)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &lcuEventStreamError{Err: fmt.Errorf("LCU event stream closed: %w", err), TopURIs: topLCUEventURIStats(uriStats, 3)}
		}
		if skipped {
			if opts.onSkipped != nil {
				opts.onSkipped(reason, skippedURI, totalBytes)
			}
			continue
		}
		var envelope []json.RawMessage
		if err := json.Unmarshal(data, &envelope); err != nil || len(envelope) < 3 {
			continue
		}
		var opcode int
		var topic string
		if json.Unmarshal(envelope[0], &opcode) != nil || opcode != 8 || json.Unmarshal(envelope[1], &topic) != nil || topic != "OnJsonApiEvent" {
			continue
		}
		var event LCUEvent
		if json.Unmarshal(envelope[2], &event) == nil && event.URI != "" {
			stat := uriStats[event.URI]
			stat.URI = event.URI
			stat.LastBytes = len(data)
			stat.Count++
			uriStats[event.URI] = stat
			if opts.allowURI != nil && !opts.allowURI(event.URI) {
				continue
			}
			if onEvent != nil {
				onEvent(event)
			}
		}
	}
}

// extractJSONStringField 从片段中轻量提取指定 JSON 字符串字段值（例如 "uri"），
// 用于在流式读取开头或尾部窗口时免整条反序列化判断事件 URI。
func extractJSONStringField(chunk []byte, key string) (string, bool) {
	needle := []byte(`"` + key + `"`)
	idx := bytes.Index(chunk, needle)
	if idx < 0 {
		return "", false
	}
	rest := chunk[idx+len(needle):]
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\r' || rest[0] == '\n') {
		rest = rest[1:]
	}
	if len(rest) == 0 || rest[0] != ':' {
		return "", false
	}
	rest = rest[1:]
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\r' || rest[0] == '\n') {
		rest = rest[1:]
	}
	if len(rest) == 0 || rest[0] != '"' {
		return "", false
	}
	rest = rest[1:]
	end := 0
	for end < len(rest) {
		if rest[end] == '\\' {
			end += 2
			continue
		}
		if rest[end] == '"' {
			var decoded string
			if json.Unmarshal(rest[:end+1], &decoded) == nil {
				return decoded, true
			}
			return string(rest[:end]), true
		}
		end++
	}
	return "", false
}

// readLCUEventFrame 流式读取单条 WebSocket 事件消息：
// 1. 先读开头探测 URI，若 allowURI 判定不需要则直接流式丢弃剩余字节，不整条读入内存；
// 2. 若消息超过 maxBytes（默认 8 MiB），释放已缓冲内容并流式丢弃剩余字节，同时在尾部滑动窗口提取 URI；
// 3. 若总字节数超过 discardLimit（默认 256 MiB），返回 websocket.ErrReadLimit 触发断开保护。
func readLCUEventFrame(r io.Reader, maxBytes, discardLimit int64, allowURI func(uri string) bool) ([]byte, bool, string, string, int64, error) {
	probeSize := int64(lcuEventHeaderProbeBytes)
	if maxBytes > 0 && probeSize > maxBytes {
		probeSize = maxBytes
	}
	head := make([]byte, 0, probeSize)
	scratch := make([]byte, 32*1024)
	var total int64

	// 先读取开头探测段
	for int64(len(head)) < probeSize {
		want := int(probeSize) - len(head)
		if want > len(scratch) {
			want = len(scratch)
		}
		n, err := r.Read(scratch[:want])
		if n > 0 {
			head = append(head, scratch[:n]...)
			total += int64(n)
		}
		if err == io.EOF {
			return head, false, "", "", total, nil
		}
		if err != nil {
			return nil, false, "", "", total, err
		}
	}

	headURI, hasHeadURI := extractJSONStringField(head, "uri")
	if hasHeadURI && allowURI != nil && !allowURI(headURI) {
		// 用不到的事件：直接流式丢弃剩余内容，不整条读入内存。
		drained, _, err := discardLCUEventRemainder(r, total, discardLimit, scratch, nil)
		if err != nil {
			return nil, false, "", headURI, drained, err
		}
		return nil, true, "filtered", headURI, drained, nil
	}

	var buf bytes.Buffer
	buf.Write(head)
	for {
		n, err := r.Read(scratch)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				// 超过 8 MiB：立即释放内存缓冲并切换为流式丢弃，同时用尾部窗口捕捉 URI。
				var tail []byte
				if !hasHeadURI {
					prev := buf.Bytes()
					if len(prev) > lcuEventTailWindowBytes {
						prev = prev[len(prev)-lcuEventTailWindowBytes:]
					}
					tail = append(tail, prev...)
					tail = appendTailWindow(tail, scratch[:n], lcuEventTailWindowBytes)
				}
				buf = bytes.Buffer{}
				if total > discardLimit {
					return nil, false, "", headURI, total, websocket.ErrReadLimit
				}
				var drained int64
				var drainErr error
				if err != io.EOF {
					drained, tail, drainErr = discardLCUEventRemainder(r, total, discardLimit, scratch, tail)
				} else {
					drained = total
				}
				if drainErr != nil {
					return nil, false, "", headURI, drained, drainErr
				}
				uri := headURI
				if uri == "" {
					if tailURI, ok := extractJSONStringField(tail, "uri"); ok {
						uri = tailURI
					}
				}
				return nil, true, "oversize", uri, drained, nil
			}
			buf.Write(scratch[:n])
		}
		if err == io.EOF {
			return buf.Bytes(), false, "", "", total, nil
		}
		if err != nil {
			return nil, false, "", "", total, err
		}
	}
}

func appendTailWindow(tail, chunk []byte, limit int) []byte {
	if limit <= 0 {
		return nil
	}
	if len(chunk) >= limit {
		return append(tail[:0], chunk[len(chunk)-limit:]...)
	}
	combined := len(tail) + len(chunk)
	if combined > limit {
		drop := combined - limit
		copy(tail, tail[drop:])
		tail = tail[:len(tail)-drop]
	}
	return append(tail, chunk...)
}

func discardLCUEventRemainder(r io.Reader, alreadyRead, discardLimit int64, scratch, tail []byte) (int64, []byte, error) {
	total := alreadyRead
	for {
		n, err := r.Read(scratch)
		if n > 0 {
			total += int64(n)
			if tail != nil {
				tail = appendTailWindow(tail, scratch[:n], lcuEventTailWindowBytes)
			}
			if total > discardLimit {
				return total, tail, websocket.ErrReadLimit
			}
		}
		if err == io.EOF {
			return total, tail, nil
		}
		if err != nil {
			return total, tail, err
		}
	}
}

// isObservedLCUEventURI 判断一条 LCU 事件 URI 是否可能被后端任一观察者或刷新逻辑使用。
// 未命中的事件在流式读取阶段即可直接跳过，避免无用大消息占满内存。
func isObservedLCUEventURI(uri string) bool {
	if uri == "" {
		return false
	}
	lower := strings.ToLower(uri)
	for _, prefix := range []string{
		"/lol-gameflow/",
		"/lol-champ-select/",
		"/lol-matchmaking/",
		"/lol-lobby/",
		"/lol-perks/",
		"/lol-patch/",
		"/lol-chat/",
		"/lol-summoner/",
		"/lol-collections/",
		"/lol-challenges/",
		"/lol-regalia/",
		"/lol-champions/",
		"/lol-champion-mastery/",
		"/lol-inventory/",
		"/lol-loot/",
		"/lol-rewards/",
		"/lol-missions/",
		"/lol-honor",
		"/lol-pre-end-of-game/",
		"/lol-league-session/",
		"/entitlements/",
		"/riotclient/",
		"/process-control/",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.Contains(lower, "progression") ||
		strings.Contains(lower, "inventory") ||
		strings.Contains(lower, "skins") ||
		strings.Contains(lower, "loot") ||
		strings.Contains(lower, "objectives")
}

// URI services and prefixes are ASCII. Fold only the compared bytes; the usual
// lowercase path needs neither a copy nor a scan of an unrelated suffix. Keep
// the old Unicode ToLower semantics on the rare non-ASCII comparison path.
func lcuPrefixFold(uri, prefix string) bool {
	if strings.HasPrefix(uri, prefix) {
		return true
	}
	for i := 0; i < len(prefix); i++ {
		if i >= len(uri) {
			return false
		}
		c := uri[i]
		if c >= 0x80 {
			return strings.HasPrefix(strings.ToLower(uri), prefix)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func lcuEventRefreshScope(event LCUEvent) string {
	uri := event.URI
	if len(uri) == 0 || uri[0] != '/' {
		return ""
	}
	end := strings.IndexByte(uri[1:], '/')
	if end < 0 {
		return ""
	}
	service := uri[:end+2]
	// Fold a bounded first segment on the stack, instead of lowercasing the URI.
	var folded [64]byte
	if len(service) > len(folded) {
		return ""
	}
	ascii := true
	for i := range len(service) {
		c := service[i]
		if c >= 0x80 {
			ascii = false
			break
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		folded[i] = c
	}
	if ascii {
		service = string(folded[:len(service)])
	} else {
		service = strings.ToLower(service)
	}
	switch service {
	case "/lol-champ-select/":
		if lcuPrefixFold(uri, "/lol-champ-select/v1/session") {
			return "champselect"
		}
	case "/lol-champions/":
		if lcuPrefixFold(uri, "/lol-champions/v1/inventories/") {
			return "collection"
		}
	case "/lol-champion-mastery/", "/lol-inventory/":
		return "collection"
	case "/lol-summoner/":
		if lcuPrefixFold(uri, "/lol-summoner/v1/current-summoner/summoner-profile") {
			return "summoner-profile"
		}
		if lcuPrefixFold(uri, "/lol-summoner/v1/current-summoner") {
			return "summoner"
		}
	case "/lol-loot/":
		if lcuPrefixFold(uri, "/lol-loot/v1/player-loot-map") {
			return "account"
		}
	case "/lol-rewards/":
		if lcuPrefixFold(uri, "/lol-rewards/v1/grants") {
			return "account"
		}
	}
	return ""
}
