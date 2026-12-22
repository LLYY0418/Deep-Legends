package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	runeStarterRowLimit       = specialistRunePlayerLimit * specialistRunePerPlayerMax
	runeStarterCacheKeyPrefix = "rune-starters-v2|"
	starterFailureExpire      = 10 * time.Minute
)

var starterFailureBackoffs = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	30 * time.Second,
}

type starterFailureRecord struct {
	at     time.Time
	count  int
	reason string
}

// 冷却错误：携带剩余冷却秒数与原始失败原因，供调用方 errors.As 提取。
type starterCooldownError struct {
	remainingSeconds int
	reason           string
}

func (e *starterCooldownError) Error() string {
	return "starter retry cooldown"
}

func (p *riotProvider) nowTime() time.Time {
	if p != nil && p.starterNow != nil {
		return p.starterNow()
	}
	return time.Now()
}

func starterFailureCooldownDuration(count int) time.Duration {
	if count <= 1 {
		return starterFailureBackoffs[0]
	}
	if count >= len(starterFailureBackoffs) {
		return starterFailureBackoffs[len(starterFailureBackoffs)-1]
	}
	return starterFailureBackoffs[count-1]
}

// 调用方必须已持有 p.specialistMu。
func (p *riotProvider) lookupStarterFailureLocked(matchID string, now time.Time) (starterFailureRecord, bool) {
	rec := p.starterFailures[matchID]
	if rec.at.IsZero() {
		return starterFailureRecord{}, false
	}
	if now.Sub(rec.at) >= starterFailureExpire {
		delete(p.starterFailures, matchID)
		return starterFailureRecord{}, false
	}
	if rec.count <= 0 {
		rec.count = 1
	}
	if rec.reason == "" {
		rec.reason = "other"
	}
	return rec, true
}

// 调用方必须已持有 p.specialistMu。
func (p *riotProvider) recordStarterFailureLocked(matchID, reason string, now time.Time) {
	if p.starterFailures == nil {
		p.starterFailures = map[string]starterFailureRecord{}
	}
	if reason == "" {
		reason = "other"
	}
	prev, hasPrev := p.lookupStarterFailureLocked(matchID, now)
	nextCount := 1
	if hasPrev {
		nextCount = prev.count + 1
	}
	for id, rec := range p.starterFailures {
		if now.Sub(rec.at) >= starterFailureExpire || len(p.starterFailures) >= riotMatchCacheMax {
			delete(p.starterFailures, id)
		}
	}
	p.starterFailures[matchID] = starterFailureRecord{at: now, count: nextCount, reason: reason}
}

// 调用方必须已持有 p.specialistMu。
func (p *riotProvider) clearStarterFailureLocked(matchID string) {
	delete(p.starterFailures, matchID)
}

func runeStarterCacheKey(matchID string) string {
	return runeStarterCacheKeyPrefix + matchID
}

type specialistMatchTimelineData struct {
	StarterItemIDs []int64  `json:"starterItemIds"`
	SkillOrder     []string `json:"skillOrder,omitempty"`
}

func isRuneTrinket(id int64) bool {
	switch id {
	case 3340, 3341, 3345, 3361, 3362, 3363, 3364:
		return true
	}
	return false
}

// Opening inventory is the player's net purchases in the first 90 seconds.
// Undo/sales inside that window remove items, duplicates remain, and trinkets
// are excluded. Later recalls cannot change this immutable opening inventory.
func participantStarterItems(frames []timelineFrame, participantID int64) []int64 {
	opening := make([]timelineFrame, 0, len(frames))
	for _, frame := range frames {
		var events []timelineEvent
		for _, event := range frame.Events {
			if event.Timestamp >= 0 && event.Timestamp <= 90_000 {
				events = append(events, event)
			}
		}
		opening = append(opening, timelineFrame{Events: events})
	}
	records, _ := participantTimelineRecords(opening, participantID)
	items := []int64{}
	for _, record := range records {
		if isRuneTrinket(record.itemID) {
			continue
		}
		if !record.sold {
			items = append(items, record.itemID)
			continue
		}
		for i := len(items) - 1; i >= 0; i-- {
			if items[i] == record.itemID {
				items = append(items[:i], items[i+1:]...)
				break
			}
		}
	}
	return items[:min(len(items), 6)]
}

var skillSlotLabels = [4]string{"Q", "W", "E", "R"}

// 从完整时间线事件按时间顺序提取该玩家的技能加点（1-4 映射 Q/W/E/R，排除 EVOLVE，最多 18 级）。
// 只要出现非法的技能槽位即视为不可信并留空。
func participantSkillOrder(frames []timelineFrame, participantID int64) []string {
	type timedSkill struct {
		timestamp int64
		slot      int
	}
	ups := make([]timedSkill, 0, 18)
	for _, frame := range frames {
		for _, event := range frame.Events {
			if event.ParticipantID != participantID {
				continue
			}
			eventType := strings.TrimSpace(event.Type)
			if eventType == "" {
				eventType = strings.TrimSpace(event.EventType)
			}
			if !strings.EqualFold(eventType, "SKILL_LEVEL_UP") {
				continue
			}
			if strings.EqualFold(event.LevelUpType, "EVOLVE") {
				continue
			}
			if event.SkillSlot < 1 || event.SkillSlot > 4 {
				return nil
			}
			ups = append(ups, timedSkill{timestamp: event.Timestamp, slot: event.SkillSlot})
		}
	}
	if len(ups) == 0 {
		return nil
	}
	sort.SliceStable(ups, func(i, j int) bool {
		return ups[i].timestamp < ups[j].timestamp
	})
	limit := min(len(ups), 18)
	order := make([]string, limit)
	for i := 0; i < limit; i++ {
		order[i] = skillSlotLabels[ups[i].slot-1]
	}
	return order
}

type runeStarterRowRequest struct {
	Key      string `json:"key"`
	PlayedAt int64  `json:"playedAt"`
}

type runeStarterRequest struct {
	Source     string                  `json:"source"`
	ChampionID int                     `json:"championId"`
	Position   string                  `json:"position"`
	Rows       []runeStarterRowRequest `json:"rows"`
	Retry      bool                    `json:"retry,omitempty"`
}

type specialistStarterRetryKey struct{}

type runeStarterRow struct {
	Key            string   `json:"key"`
	PlayedAt       int64    `json:"playedAt"`
	StarterItemIDs []int64  `json:"starterItemIds"`
	SkillOrder     []string `json:"skillOrder,omitempty"`
}

type runeStarterFailedRow struct {
	Key               string `json:"key"`
	PlayedAt          int64  `json:"playedAt"`
	Reason            string `json:"reason"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int    `json:"retryAfterSeconds"`
}

type runeStarterBatchKey struct{}
type runeStarterBatchStats struct {
	prefetched                   int
	mu                           sync.Mutex
	rateLimit, retryAfterSeconds int
	failedReasons                map[string]int
}

func riotRateLimitRetryAfter(err error) int {
	var status *riotStatusError
	if errors.As(err, &status) && status.retryAfter > 0 {
		return status.retryAfter
	}
	return 5
}

func recordRuneStarterBatchError(ctx context.Context, err error) {
	batch, _ := ctx.Value(runeStarterBatchKey{}).(*runeStarterBatchStats)
	if batch == nil || !errors.Is(err, errThrottled) {
		return
	}
	retry := riotRateLimitRetryAfter(err)
	batch.mu.Lock()
	batch.rateLimit++
	batch.retryAfterSeconds = max(batch.retryAfterSeconds, retry)
	batch.mu.Unlock()
}

func recordRuneStarterBatchFailureReason(ctx context.Context, reason string) {
	batch, _ := ctx.Value(runeStarterBatchKey{}).(*runeStarterBatchStats)
	if batch == nil || reason == "" {
		return
	}
	batch.mu.Lock()
	if batch.failedReasons == nil {
		batch.failedReasons = map[string]int{}
	}
	batch.failedReasons[reason]++
	batch.mu.Unlock()
}

func isStarterNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	value := strings.ToLower(err.Error())
	for _, token := range []string{"connection", "eof", "reset by peer", "dial ", "no such host", "broken pipe", "tls", "network"} {
		if strings.Contains(value, token) {
			return true
		}
	}
	return false
}

// 将底层错误映射为接口约定的标准失败原因枚举。
func runeStarterErrorReason(err error) string {
	if err == nil {
		return "other"
	}
	var cooldownErr *starterCooldownError
	if errors.As(err, &cooldownErr) && cooldownErr.reason != "" {
		return cooldownErr.reason
	}
	if errors.Is(err, errThrottled) {
		return "rate-limited"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, errRiotRelayUnavailable) {
		return "upstream"
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.status == http.StatusTooManyRequests:
			return "rate-limited"
		case statusErr.status == http.StatusNotFound:
			return "not-found"
		case statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden:
			return "forbidden"
		case statusErr.status >= 500 && statusErr.status <= 599:
			return "upstream"
		}
	}
	if errors.Is(err, errRiotNotFound) {
		return "not-found"
	}
	switch specialistErrorKind(err) {
	case "rate-limit":
		return "rate-limited"
	case "timeout":
		return "timeout"
	case "canceled":
		return "canceled"
	case "404":
		return "not-found"
	case "forbidden":
		return "forbidden"
	case "5xx":
		return "upstream"
	case "parse":
		return "parse"
	default:
		if isStarterNetworkError(err) {
			return "network"
		}
		return "other"
	}
}

func runeStarterRetryable(reason string) bool {
	switch reason {
	case "not-found", "forbidden", "no-key":
		return false
	default:
		return true
	}
}

func runeStarterRowRetryAfter(err error, reason string) int {
	if reason == "rate-limited" || reason == "rate-limit" || errors.Is(err, errThrottled) {
		return riotRateLimitRetryAfter(err)
	}
	var cooldownErr *starterCooldownError
	if errors.As(err, &cooldownErr) {
		return max(1, cooldownErr.remainingSeconds)
	}
	if reason == "row-missing" {
		return 2
	}
	return 0
}

// This second HTTP request starts only after the rune list has rendered. It
// accepts visible row keys, never arbitrary match IDs or account identifiers.
func (a *app) handleGameplayRuneStarters(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var request runeStarterRequest
	batch := &runeStarterBatchStats{failedReasons: map[string]int{}}
	cost := &riotOverviewCostTracker{}
	result := []runeStarterRow{}
	failed := []runeStarterFailedRow{}
	defer func() {
		batch.mu.Lock()
		rateLimit, retry, prefetched := batch.rateLimit, batch.retryAfterSeconds, batch.prefetched
		failedReasons := make(map[string]int, len(batch.failedReasons))
		for k, v := range batch.failedReasons {
			failedReasons[k] = v
		}
		batch.mu.Unlock()
		cost.mu.Lock()
		queueWait := cost.queueWait.Milliseconds()
		cost.mu.Unlock()
		source := request.Source
		if source != "specialist" && source != "pro" {
			source = "unknown"
		}
		requested := min(runeStarterRowLimit, len(request.Rows))
		a.recordDiagnostic(map[string]any{"event": "rune_starter_batch", "source": source,
			"rows_requested": requested, "success": len(result), "rate_limit": rateLimit,
			"other_failed": max(0, requested-len(result)-rateLimit), "retry_after_s": retry, "queue_wait_ms": queueWait, "duration_ms": time.Since(started).Milliseconds(), "prefetched": prefetched,
			"failed_reasons": failedReasons})
	}()
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.ChampionID <= 0 || request.ChampionID > 10000 || len(request.Rows) == 0 || len(request.Rows) > runeStarterRowLimit || (request.Source != "specialist" && request.Source != "pro") {
		http.Error(w, "出门装请求无效", http.StatusBadRequest)
		return
	}
	position, err := normalizeOPGGPosition(request.Position)
	if err != nil {
		http.Error(w, "推荐分路无效", http.StatusBadRequest)
		return
	}
	wanted := map[string]int64{}
	for _, row := range request.Rows {
		if row.Key == "" || len(row.Key) > 64 || row.PlayedAt <= 0 {
			http.Error(w, "对局记录无效", http.StatusBadRequest)
			return
		}
		wanted[row.Key] = row.PlayedAt
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, runeStarterBatchKey{}, batch)
	ctx = context.WithValue(ctx, riotOverviewCostTrackerKey{}, cost)
	if request.Retry {
		ctx = context.WithValue(ctx, specialistStarterRetryKey{}, true)
	}
	if request.Source == "specialist" {
		if a.riot != nil && riotKeyConfigured() {
			result, failed = a.riot.specialistStarterRowsWithFailures(withRiotQueueLimit(ctx, 6*time.Second), int64(request.ChampionID), position, request.Rows)
		} else {
			seen := map[string]bool{}
			for _, row := range request.Rows {
				if seen[row.Key] {
					continue
				}
				seen[row.Key] = true
				failed = append(failed, runeStarterFailedRow{
					Key:               row.Key,
					PlayedAt:          row.PlayedAt,
					Reason:            "no-key",
					Retryable:         false,
					RetryAfterSeconds: 0,
				})
				recordRuneStarterBatchFailureReason(ctx, "no-key")
			}
		}
	} else {
		result = a.proRuneSource().starterRows(ctx, request.ChampionID, position, wanted)
		got := make(map[string]bool, len(result))
		for _, row := range result {
			got[row.Key] = true
		}
		batch.mu.Lock()
		hasRateLimit := batch.rateLimit > 0
		batchRetry := batch.retryAfterSeconds
		batch.mu.Unlock()
		seen := map[string]bool{}
		for _, row := range request.Rows {
			if seen[row.Key] || got[row.Key] {
				continue
			}
			seen[row.Key] = true
			reason := "unavailable"
			retryAfter := 0
			if hasRateLimit {
				reason = "rate-limited"
				retryAfter = batchRetry
			}
			failed = append(failed, runeStarterFailedRow{
				Key:               row.Key,
				PlayedAt:          row.PlayedAt,
				Reason:            reason,
				Retryable:         runeStarterRetryable(reason),
				RetryAfterSeconds: retryAfter,
			})
			recordRuneStarterBatchFailureReason(ctx, reason)
		}
	}
	if result == nil {
		result = []runeStarterRow{}
	}
	if failed == nil {
		failed = []runeStarterFailedRow{}
	}
	response := map[string]any{"starters": result, "failed": failed}
	if batch.retryAfterSeconds > 0 {
		response["retryAfterSeconds"] = batch.retryAfterSeconds
	}
	respondJSON(w, response)
}

func (p *riotProvider) specialistStarterRows(ctx context.Context, championID int64, position string, wanted map[string]int64) []runeStarterRow {
	reqs := make([]runeStarterRowRequest, 0, len(wanted))
	for k, at := range wanted {
		reqs = append(reqs, runeStarterRowRequest{Key: k, PlayedAt: at})
	}
	starters, _ := p.specialistStarterRowsWithFailures(ctx, championID, position, reqs)
	return starters
}

func (p *riotProvider) specialistStarterRowsWithFailures(ctx context.Context, championID int64, position string, requested []runeStarterRowRequest) ([]runeStarterRow, []runeStarterFailedRow) {
	p.specialistMu.Lock()
	key := specialistRuneKey(championID, position)
	rows := cloneSpecialistRunes(p.specialistCache[key].runes)
	if flight := p.specialistFlights[key]; flight != nil {
		// 预览阶段结果尚未进入正式缓存，同时从在途 flight 匹配预览行并复用 singleflight 预取。
		rows = append(rows, flight.snapshotPartial()...)
	}
	target := p.specialistTargets[key]
	p.specialistMu.Unlock()
	if target != nil {
		rows = append(rows, target.snapshotAllRunes()...)
	}

	byKey := make(map[string]gameplayRecommendationRune, len(rows))
	for _, row := range rows {
		if validRiotMatchID(row.runeMatchID) && row.runeParticipantID > 0 {
			if _, exists := byKey[row.Key]; !exists {
				byKey[row.Key] = row
			}
		}
	}

	type matchedReq struct {
		slot int
		req  runeStarterRowRequest
		row  gameplayRecommendationRune
	}
	limit := min(runeStarterRowLimit, len(requested))
	starterSlots := make([]runeStarterRow, limit)
	failedSlots := make([]runeStarterFailedRow, limit)
	matched := make([]matchedReq, 0, limit)
	seen := map[string]bool{}
	for i := 0; i < limit; i++ {
		req := requested[i]
		if seen[req.Key] {
			continue
		}
		seen[req.Key] = true
		if row, ok := byKey[req.Key]; ok && row.PlayedAt == req.PlayedAt {
			matched = append(matched, matchedReq{slot: i, req: req, row: row})
			continue
		}
		failedSlots[i] = runeStarterFailedRow{
			Key:               req.Key,
			PlayedAt:          req.PlayedAt,
			Reason:            "row-missing",
			Retryable:         runeStarterRetryable("row-missing"),
			RetryAfterSeconds: runeStarterRowRetryAfter(nil, "row-missing"),
		}
		recordRuneStarterBatchFailureReason(ctx, "row-missing")
	}

	// This budget is separate from specialistRuneRequestBudget (36). At most
	// nine visible games may load, with two workers and bounded foreground admission.
	runeStarterParallel(ctx, matched, 2, func(_ int, item matchedReq) {
		entry, err := p.specialistMatchTimeline(ctx, item.row.runeMatchID, item.row.runeParticipantID)
		recordRuneStarterBatchError(ctx, err)
		if err == nil {
			items := entry.StarterItemIDs
			if items == nil {
				items = []int64{}
			}
			starterSlots[item.slot] = runeStarterRow{
				Key:            item.row.Key,
				PlayedAt:       item.row.PlayedAt,
				StarterItemIDs: items,
				SkillOrder:     entry.SkillOrder,
			}
			return
		}
		reason := runeStarterErrorReason(err)
		failedSlots[item.slot] = runeStarterFailedRow{
			Key:               item.req.Key,
			PlayedAt:          item.req.PlayedAt,
			Reason:            reason,
			Retryable:         runeStarterRetryable(reason),
			RetryAfterSeconds: runeStarterRowRetryAfter(err, reason),
		}
		recordRuneStarterBatchFailureReason(ctx, reason)
	})

	// 若并行执行因 ctx 取消而跳过剩余项，补齐对应失败行，保证不静默丢失。
	for _, item := range matched {
		if starterSlots[item.slot].Key != "" || failedSlots[item.slot].Key != "" {
			continue
		}
		cancelErr := ctx.Err()
		if cancelErr == nil {
			cancelErr = context.Canceled
		}
		reason := runeStarterErrorReason(cancelErr)
		failedSlots[item.slot] = runeStarterFailedRow{
			Key:               item.req.Key,
			PlayedAt:          item.req.PlayedAt,
			Reason:            reason,
			Retryable:         runeStarterRetryable(reason),
			RetryAfterSeconds: runeStarterRowRetryAfter(cancelErr, reason),
		}
		recordRuneStarterBatchFailureReason(ctx, reason)
	}

	starters := nonemptyStarterRows(starterSlots)
	failed := []runeStarterFailedRow{}
	for _, item := range failedSlots {
		if item.Key != "" {
			failed = append(failed, item)
		}
	}
	return starters, failed
}

func (p *riotProvider) specialistMatchStarters(ctx context.Context, matchID string, participantID int64) ([]int64, error) {
	entry, err := p.specialistMatchTimeline(ctx, matchID, participantID)
	if err != nil {
		return nil, err
	}
	return entry.StarterItemIDs, nil
}

// 从同一份对局时间线提取并缓存所有参与者的出门装与技能加点。
// 使用 v2 缓存键以自动失效仅含出门装的旧版缓存，确保补齐加点且不重复请求。
func (p *riotProvider) specialistMatchTimeline(ctx context.Context, matchID string, participantID int64) (specialistMatchTimelineData, error) {
	started := p.nowTime()
	if !validRiotMatchID(matchID) || participantID <= 0 {
		return specialistMatchTimelineData{}, errors.New("invalid starter match")
	}
	fromPrefetch, _ := ctx.Value(specialistStarterPrefetchContextKey{}).(bool)
	prefetchState := "none"
	p.specialistMu.Lock()
	cache := p.starterCache
	if !fromPrefetch {
		if state, exists := p.starterPrefetches[matchID]; exists {
			if !state.done {
				prefetchState = "inflight"
			} else if state.success {
				prefetchState = "hit"
			}
		}
	}
	p.specialistMu.Unlock()
	if cache == nil {
		var store *localStore
		if p.champions != nil && p.champions.cache != nil && p.champions.cache.dir != "" {
			store = &localStore{root: filepath.Dir(p.champions.cache.dir)}
		}
		prepared := newPublicBinaryCache(store, "rune-starters", riotMatchCacheMax, 128<<20)
		p.specialistMu.Lock()
		if p.starterCache == nil {
			p.starterCache = prepared
			if p.starterFailures == nil {
				p.starterFailures = map[string]starterFailureRecord{}
			}
		}
		cache = p.starterCache
		p.specialistMu.Unlock()
	}
	now := p.nowTime()
	skipFailureCache, _ := ctx.Value(specialistStarterRetryKey{}).(bool)
	p.specialistMu.Lock()
	if skipFailureCache {
		p.clearStarterFailureLocked(matchID)
	}
	failureRec, hasFailure := p.lookupStarterFailureLocked(matchID, now)
	p.specialistMu.Unlock()
	if hasFailure && !skipFailureCache {
		cooldown := starterFailureCooldownDuration(failureRec.count)
		remaining := cooldown - now.Sub(failureRec.at)
		if remaining > 0 {
			remainingSeconds := max(1, int(math.Ceil(remaining.Seconds())))
			p.recordSpecialistDiagnostic(map[string]any{
				"event":       "rune_starter_items",
				"source":      "specialist",
				"outcome":     "failed",
				"reason":      failureRec.reason,
				"cooldown":    true,
				"prefetch":    prefetchState,
				"duration_ms": p.nowTime().Sub(started).Milliseconds(),
			})
			return specialistMatchTimelineData{}, &starterCooldownError{
				remainingSeconds: remainingSeconds,
				reason:           failureRec.reason,
			}
		}
	}
	loaded, err := cache.loadWithStatus(ctx, runeStarterCacheKey(matchID), 365*24*time.Hour, 0, true, func(ctx context.Context) ([]byte, error) {
		frames, err := p.matchTimeline(withRiotQueueLimit(ctx, 6*time.Second), matchID)
		if err != nil {
			if riotErrorStatus(err) == http.StatusTooManyRequests && !errors.Is(err, errThrottled) {
				err = fmt.Errorf("%w: %w", errThrottled, err)
			}
			// 仅在真正发起上游请求的 loader 闭包里记一次失败，避免合并请求的多个等待者重复累加退避计数。
			reason := runeStarterErrorReason(err)
			if !errors.Is(err, errThrottled) && !errors.Is(err, context.Canceled) && reason != "rate-limited" && reason != "rate-limit" && reason != "canceled" {
				p.specialistMu.Lock()
				p.recordStarterFailureLocked(matchID, reason, p.nowTime())
				p.specialistMu.Unlock()
			}
			return nil, err
		}
		participants := map[int64]specialistMatchTimelineData{}
		for _, frame := range frames {
			for _, event := range frame.Events {
				if event.ParticipantID > 0 {
					participants[event.ParticipantID] = specialistMatchTimelineData{}
				}
			}
		}
		for id := range participants {
			participants[id] = specialistMatchTimelineData{
				StarterItemIDs: participantStarterItems(frames, id),
				SkillOrder:     participantSkillOrder(frames, id),
			}
		}
		// Cache only derived opening items and skill orders for every participant,
		// not multi-MB timelines or player identities; the match key and cache have fixed bounds.
		data, err := json.Marshal(participants)
		if isPrefetch, _ := ctx.Value(specialistStarterPrefetchContextKey{}).(bool); err == nil && isPrefetch {
			p.specialistMu.Lock()
			if state, ok := p.starterPrefetches[matchID]; ok {
				state.loadedByPrefetch = true
				p.starterPrefetches[matchID] = state
			}
			p.specialistMu.Unlock()
		}
		return data, err
	})
	if err != nil {
		p.recordSpecialistDiagnostic(map[string]any{
			"event":       "rune_starter_items",
			"source":      "specialist",
			"outcome":     "failed",
			"reason":      runeStarterErrorReason(err),
			"prefetch":    prefetchState,
			"duration_ms": p.nowTime().Sub(started).Milliseconds(),
		})
		return specialistMatchTimelineData{}, err
	}
	p.specialistMu.Lock()
	p.clearStarterFailureLocked(matchID)
	prefetchEntry := p.starterPrefetches[matchID]
	p.specialistMu.Unlock()
	if !fromPrefetch && (prefetchState == "hit" || (prefetchState == "inflight" && (prefetchEntry.loadedByPrefetch || prefetchEntry.success))) {
		if batch, _ := ctx.Value(runeStarterBatchKey{}).(*runeStarterBatchStats); batch != nil {
			batch.mu.Lock()
			batch.prefetched++
			batch.mu.Unlock()
		}
	}
	var entries map[int64]specialistMatchTimelineData
	if err := json.Unmarshal(loaded.data, &entries); err != nil {
		return specialistMatchTimelineData{}, err
	}
	entry := entries[participantID]
	p.recordSpecialistDiagnostic(map[string]any{
		"event":       "rune_starter_items",
		"source":      "specialist",
		"outcome":     "success",
		"cache":       loaded.state,
		"item_count":  len(entry.StarterItemIDs),
		"prefetch":    prefetchState,
		"duration_ms": p.nowTime().Sub(started).Milliseconds(),
	})
	return entry, nil
}

func nonemptyStarterRows(rows []runeStarterRow) []runeStarterRow {
	result := []runeStarterRow{}
	for _, row := range rows {
		if row.Key != "" {
			if row.StarterItemIDs == nil {
				row.StarterItemIDs = []int64{}
			}
			result = append(result, row)
		}
	}
	return result
}

func runeStarterParallel[T any](ctx context.Context, rows []T, workers int, fn func(int, T)) {
	var wg sync.WaitGroup
	jobs := make(chan int)
	for i := 0; i < min(workers, len(rows)); i++ {
		wg.Add(1)
		go func() {
			defer recoverPanic("rune_starter_items.runeStarterParallel.1")

			defer wg.Done()
			for index := range jobs {
				if ctx.Err() == nil {
					func() { defer recoverPanic("runeStarterParallel.job"); fn(index, rows[index]) }()
				}
			}
		}()
	}
	for index := range rows {
		select {
		case jobs <- index:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		}
	}
	close(jobs)
	wg.Wait()
}

func proRuneRowKey(row proRuneRow) string {
	return fmt.Sprintf("pro-%s-%d", row.Game.ID, row.Participant.ParticipantID)
}

func proDetailsParticipantKeys(key string) string {
	switch key {
	case "participantId", "items", "perkMetadata", "summonerSpells", "spells",
		"summoner1Id", "summoner2Id", "summoner1ID", "summoner2ID", "spell1Id", "spell2Id",
		"summonerSpell1", "summonerSpell2", "summonerSpellOne", "summonerSpellTwo":
		return key
	}
	return "<unknown-key>"
}
