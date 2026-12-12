package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// champSelectSubsetRetryBase 与 champSelectSubsetRetryMax 控制子集探测/读取临时失败时的指数退避范围。
	champSelectSubsetRetryBase = time.Second
	champSelectSubsetRetryMax  = 15 * time.Second
)

var champSelectSubsetPaths = []string{
	"/lol-lobby-team-builder/champ-select/v1/subset-champion-list",
	"/lol-champ-select/v1/subset-champion-list",
}

type lcuHelpOperation struct{ Method, Path, Name string }

// /help has varied between arrays and named function maps. Keep only explicit
// HTTP operations and static local paths; never execute arbitrary help text.
func lcuHelpOperations(raw []byte) []lcuHelpOperation {
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return nil
	}
	var result []lcuHelpOperation
	var walk func(any, string)
	walk = func(value any, key string) {
		switch node := value.(type) {
		case []any:
			for _, child := range node {
				walk(child, "")
			}
		case map[string]any:
			name := firstString(node, "name")
			if name == "" {
				name = key
			}
			path := firstString(node, "path", "url", "uri", "endpoint")
			method := strings.ToUpper(firstString(node, "method", "httpMethod", "http_method", "verb"))
			for _, label := range []string{name, key} {
				parts := strings.Fields(label)
				if len(parts) == 2 && strings.HasPrefix(parts[1], "/") {
					method = strings.ToUpper(parts[0])
					path = parts[1]
				}
			}
			if path == "" && strings.HasPrefix(name, "/") {
				path = name
			}
			if strings.HasPrefix(path, "/lol-") && !strings.ContainsAny(path, "{}?#") && validateLCURequestPath(path) == nil && (method == "GET" || method == "POST") {
				op := lcuHelpOperation{method, path, name}
				if !slices.Contains(result, op) {
					result = append(result, op)
				}
			}
			for k, child := range node {
				walk(child, k)
			}
		}
	}
	walk(root, "")
	slices.SortFunc(result, func(a, b lcuHelpOperation) int { return strings.Compare(a.Path, b.Path) })
	return result
}

func champSelectSubsetHelpPaths(raw []byte) []string {
	paths := []string{}
	for _, op := range lcuHelpOperations(raw) {
		label := strings.ToLower(op.Path + " " + op.Name)
		if op.Method == http.MethodGet && strings.Contains(label, "subset") && (strings.Contains(label, "champ-select") || strings.Contains(label, "team-builder")) && !slices.Contains(paths, op.Path) {
			paths = append(paths, op.Path)
		}
	}
	return paths
}

func champSelectSubsetIDs(raw []byte) ([]int64, string) {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, "invalid-list"
	}
	ids := make([]int64, 0, len(rows))
	shape := "empty-list"
	for _, row := range rows {
		var id int64
		kind := "integer-array"
		if json.Unmarshal(row, &id) != nil {
			var object struct {
				ChampionID *int64 `json:"championId"`
			}
			if json.Unmarshal(row, &object) != nil || object.ChampionID == nil {
				return nil, "invalid-champion-id"
			}
			id = *object.ChampionID
			kind = "object-array"
		}
		if id <= 0 || shape != "empty-list" && shape != kind {
			return nil, "invalid-champion-id"
		}
		shape = kind
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, shape
}

// readChampSelectSubsetAt 从指定 LCU 路径读取并解析可选英雄子集，返回有效 ID 列表、状态码与解析结果。
func readChampSelectSubsetAt(ctx context.Context, client *LCUClient, path string) ([]int64, int64, string, error) {
	var status atomic.Int64
	raw, err := client.GetBytesContext(context.WithValue(ctx, lcuResponseStatusKey{}, &status), path)
	ids, parsed := champSelectSubsetIDs(raw)
	if err != nil {
		parsed = "read-" + diagnosticErrorKind(err)
	}
	code := status.Load()
	valid := err == nil && code == http.StatusOK && ids != nil
	if !valid {
		return nil, code, parsed, errors.New("subset response unavailable")
	}
	return ids, code, parsed, nil
}

// champSelectSubsetRetryDelay 计算第 failCount 次临时失败后的指数退避时长（1s 起步，上限 15s）。
func champSelectSubsetRetryDelay(failCount int) time.Duration {
	if failCount <= 1 {
		return champSelectSubsetRetryBase
	}
	delay := champSelectSubsetRetryBase
	for i := 1; i < failCount && delay < champSelectSubsetRetryMax; i++ {
		delay *= 2
	}
	if delay > champSelectSubsetRetryMax {
		return champSelectSubsetRetryMax
	}
	return delay
}

// isChampSelectSubsetNotFound 判断某次子集接口请求失败是否明确表示端点不存在。
// 仅 404/405/501 判定为端点不存在；网络错误(code==0)、5xx(非 501)、429、超时与响应解析异常均归为临时错误。
func isChampSelectSubsetNotFound(code int64, err error) bool {
	if err == nil {
		return false
	}
	return code == http.StatusNotFound || code == http.StatusMethodNotAllowed || code == http.StatusNotImplemented
}

// discoverChampSelectSubsetPathsWithStatus 按 /help 匹配优先、固定候选路径兜底构造子集探测路径，
// 并返回 /help 的 HTTP 状态码以区分端点不存在与临时错误。
func discoverChampSelectSubsetPathsWithStatus(ctx context.Context, client *LCUClient) ([]string, []string, int64, error) {
	var status atomic.Int64
	raw, helpErr := client.GetBytesContext(context.WithValue(ctx, lcuResponseStatusKey{}, &status), "/help")
	helpCode := status.Load()
	helpPaths := champSelectSubsetHelpPaths(raw)
	paths := append([]string{}, helpPaths...)
	for _, candidate := range champSelectSubsetPaths {
		if !slices.Contains(paths, candidate) {
			paths = append(paths, candidate)
		}
	}
	return paths, helpPaths, helpCode, helpErr
}

// discoverChampSelectSubsetPaths 按 /help 匹配优先、固定候选路径兜底的顺序构造子集探测路径列表。
func discoverChampSelectSubsetPaths(ctx context.Context, client *LCUClient) ([]string, []string, error) {
	paths, helpPaths, _, helpErr := discoverChampSelectSubsetPathsWithStatus(ctx, client)
	return paths, helpPaths, helpErr
}

// readChampSelectSubsetIDs 在 allowSubsetChampionPicks 为真时按客户端缓存探测并读取自己可选英雄子集；
// 非子集模式或读取不可用时返回非 nil 空切片。
func (a *app) readChampSelectSubsetIDs(ctx context.Context, client *LCUClient, session lcuChampSelectSession) []int64 {
	ids, _ := a.readChampSelectSubsetIDsWithStatus(ctx, client, session)
	return ids
}

// readChampSelectSubsetIDsWithStatus 读取可选英雄子集并显式返回是否已完成权威解析（resolved）。
// 仅在非子集模式、成功读取或明确确认所有候选端点不存在时返回 resolved=true；
// 临时失败或处于退避期时返回 resolved=false，防止覆盖先前子集或整局负缓存。
func (a *app) readChampSelectSubsetIDsWithStatus(ctx context.Context, client *LCUClient, session lcuChampSelectSession) ([]int64, bool) {
	return a.readChampSelectSubsetIDsAt(ctx, client, session, time.Now())
}

// readChampSelectSubsetIDsAt 是带时钟参数的子集探测与读取实现，便于按确定时间验证退避与重试。
func (a *app) readChampSelectSubsetIDsAt(ctx context.Context, client *LCUClient, session lcuChampSelectSession, now time.Time) ([]int64, bool) {
	if !session.AllowSubsetChampionPicks {
		return []int64{}, true
	}
	if client == nil {
		return []int64{}, false
	}
	s := &a.champLite
	s.mu.Lock()
	if s.subsetClient != client {
		s.subsetClient = client
		s.subsetGameID = session.GameID
		s.subsetEndpoint = ""
		s.subsetDiscovered = false
		s.subsetFailCount = 0
		s.subsetRetryAfter = time.Time{}
	} else if s.subsetGameID == 0 && session.GameID != 0 {
		// 选人初期 GameID 可能尚未就绪（0）；一旦变为非零必须清除负缓存与退避状态重新探测子集。
		s.subsetGameID = session.GameID
		s.subsetEndpoint = ""
		s.subsetDiscovered = false
		s.subsetFailCount = 0
		s.subsetRetryAfter = time.Time{}
	} else if s.subsetGameID != 0 && session.GameID == 0 {
		// 上一局非零 GameID 切入新选人会话初期（GameID=0）：视为新一局，重置负缓存、端点与退避状态。
		s.subsetGameID = 0
		s.subsetEndpoint = ""
		s.subsetDiscovered = false
		s.subsetFailCount = 0
		s.subsetRetryAfter = time.Time{}
	} else if session.GameID != 0 && s.subsetGameID != session.GameID {
		// 切换至新对局：清除旧局退避状态，若先前负缓存则允许新局重新探测。
		s.subsetGameID = session.GameID
		s.subsetFailCount = 0
		s.subsetRetryAfter = time.Time{}
		if s.subsetDiscovered && s.subsetEndpoint == "" {
			s.subsetDiscovered = false
		}
	}
	path, discovered, retryAfter := s.subsetEndpoint, s.subsetDiscovered, s.subsetRetryAfter
	s.mu.Unlock()

	if discovered && path == "" {
		return []int64{}, true
	}
	if !retryAfter.IsZero() && now.Before(retryAfter) {
		return []int64{}, false
	}

	if discovered {
		ids, _, _, err := readChampSelectSubsetAt(ctx, client, path)
		if err != nil || ids == nil {
			if ctx.Err() != context.Canceled {
				s.mu.Lock()
				if s.subsetClient == client && s.subsetGameID == session.GameID {
					s.subsetFailCount++
					s.subsetRetryAfter = now.Add(champSelectSubsetRetryDelay(s.subsetFailCount))
				}
				s.mu.Unlock()
			}
			return []int64{}, false
		}
		s.mu.Lock()
		if s.subsetClient == client {
			s.subsetFailCount = 0
			s.subsetRetryAfter = time.Time{}
		}
		s.mu.Unlock()
		return ids, true
	}

	paths, _, helpCode, helpErr := discoverChampSelectSubsetPathsWithStatus(ctx, client)
	hadTransientErr := helpErr != nil && !isChampSelectSubsetNotFound(helpCode, helpErr)
	var foundPath string
	var foundIDs []int64
	for _, candidate := range paths {
		if ctx.Err() != nil {
			hadTransientErr = true
			break
		}
		ids, code, _, err := readChampSelectSubsetAt(ctx, client, candidate)
		if err == nil && ids != nil {
			foundPath = candidate
			foundIDs = ids
			break
		}
		if !isChampSelectSubsetNotFound(code, err) {
			hadTransientErr = true
		}
	}

	if foundPath != "" {
		s.mu.Lock()
		if s.subsetClient == client && s.subsetGameID == session.GameID {
			s.subsetEndpoint = foundPath
			s.subsetDiscovered = true
			s.subsetFailCount = 0
			s.subsetRetryAfter = time.Time{}
		}
		s.mu.Unlock()
		return foundIDs, true
	}

	if hadTransientErr || ctx.Err() != nil {
		// 临时错误不整局负缓存，按指数退避下次重试；调用方主动取消时不污染退避状态。
		if ctx.Err() != context.Canceled {
			s.mu.Lock()
			if s.subsetClient == client && s.subsetGameID == session.GameID && !s.subsetDiscovered {
				s.subsetFailCount++
				s.subsetRetryAfter = now.Add(champSelectSubsetRetryDelay(s.subsetFailCount))
			}
			s.mu.Unlock()
		}
		return []int64{}, false
	}

	// /help 与全部候选路径均明确反馈端点不存在（404/405/501），在当前 GameID 内负缓存。
	s.mu.Lock()
	if s.subsetClient == client && s.subsetGameID == session.GameID && !s.subsetDiscovered {
		s.subsetEndpoint = ""
		s.subsetDiscovered = true
		s.subsetFailCount = 0
		s.subsetRetryAfter = time.Time{}
	}
	s.mu.Unlock()
	return []int64{}, true
}

func (r *watchRunner) champSelectSubsetRead(ctx context.Context, client *LCUClient, path string) ([]int64, error) {
	ids, code, parsed, err := readChampSelectSubsetAt(ctx, client, path)
	// subset_probe 仅在首次、结果发生变化或读取失败时记录，避免同一选人阶段反复写入相同成功日志。
	probeKey := fmt.Sprintf("%s|%d|%s|%d|%t", path, code, parsed, len(ids), err == nil)
	r.mu.Lock()
	shouldRecord := err != nil || r.champSelect.subsetProbeKey != probeKey
	r.champSelect.subsetProbeKey = probeKey
	r.mu.Unlock()
	if shouldRecord {
		r.record(map[string]any{"event": "subset_probe", "path": path, "status_code": code, "parse_result": parsed, "id_count": len(ids), "valid": err == nil})
	}
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (r *watchRunner) champSelectPickAvailability(ctx context.Context, client *LCUClient, session lcuChampSelectSession, api string) ([]int64, string, error) {
	if !session.AllowSubsetChampionPicks {
		source := api + "/pickable-champion-ids"
		var ids []int64
		err := client.RequestJSON(ctx, http.MethodGet, source, nil, &ids)
		return ids, source, err
	}
	r.mu.Lock()
	runtime := r.champSelect.runtimeID
	if r.champSelect.subsetClient != client {
		r.champSelect.subsetClient = client
		r.champSelect.subsetEndpoint = ""
		r.champSelect.subsetDiscovered = false
	}
	path, discovered := r.champSelect.subsetEndpoint, r.champSelect.subsetDiscovered
	r.mu.Unlock()
	if discovered {
		if path == "" {
			return nil, "unavailable", errors.New("subset unavailable")
		}
		ids, err := r.champSelectSubsetRead(ctx, client, path)
		if err != nil {
			return nil, "unavailable", err
		}
		return ids, path, nil
	}
	paths, helpPaths, helpErr := discoverChampSelectSubsetPaths(ctx, client)
	r.record(map[string]any{"event": "subset_help_matches", "paths": append([]string{}, helpPaths...), "result": diagnosticStageError(helpErr, "read")})
	var ids []int64
	for _, candidate := range paths {
		var err error
		ids, err = r.champSelectSubsetRead(ctx, client, candidate)
		if err == nil {
			path = candidate
			break
		}
	}
	r.mu.Lock()
	if r.champSelect.runtimeID != runtime {
		r.mu.Unlock()
		return nil, "unavailable", errors.New("subset session changed")
	}
	r.champSelect.subsetEndpoint, r.champSelect.subsetDiscovered = path, true
	r.mu.Unlock()
	if path == "" {
		return nil, "unavailable", errors.New("subset unavailable")
	}
	return ids, path, nil
}

func (r *watchRunner) champSelectSubsetTrace(session lcuChampSelectSession, ids []int64, source, reason string) {
	if !session.AllowSubsetChampionPicks {
		return
	}
	r.champDiagnostic("subset", reason, champSelectDecision{}, map[string]any{"subset_mode": true, "subset_ids": append([]int64{}, ids...), "subset_source": source})
}
