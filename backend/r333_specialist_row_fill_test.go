package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR333PrefetchAllNineRowsFirstPlayerPriority(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	var orderMu sync.Mutex
	var order []string
	var timelines atomic.Int32

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(
				championTopPlayer{Name: "PlayerA", Tagline: "KR1"},
				championTopPlayer{Name: "PlayerB", Tagline: "KR1"},
				championTopPlayer{Name: "PlayerC", Tagline: "KR1"},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			switch {
			case strings.Contains(r.URL.Path, "PlayerA"):
				return specialistTestResponse(r, 200, `{"puuid":"p-a"}`)
			case strings.Contains(r.URL.Path, "PlayerB"):
				time.Sleep(25 * time.Millisecond)
				return specialistTestResponse(r, 200, `{"puuid":"p-b"}`)
			default:
				time.Sleep(40 * time.Millisecond)
				return specialistTestResponse(r, 200, `{"puuid":"p-c"}`)
			}
		case strings.HasSuffix(r.URL.Path, "/ids"):
			switch {
			case strings.Contains(r.URL.Path, "p-a"):
				return specialistTestResponse(r, 200, `["KR_1","KR_2","KR_3"]`)
			case strings.Contains(r.URL.Path, "p-b"):
				return specialistTestResponse(r, 200, `["KR_4","KR_5","KR_6"]`)
			default:
				return specialistTestResponse(r, 200, `["KR_7","KR_8","KR_9"]`)
			}
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/timeline"), "/")
			matchID := parts[len(parts)-1]
			orderMu.Lock()
			order = append(order, matchID)
			orderMu.Unlock()
			timelines.Add(1)
			return specialistTestResponse(r, 200, r177Timeline)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			ref := "p-a"
			if id == "KR_4" || id == "KR_5" || id == "KR_6" {
				ref = "p-b"
			} else if id == "KR_7" || id == "KR_8" || id == "KR_9" {
				ref = "p-c"
			}
			return specialistTestResponse(r, 200, strings.Replace(specialistMatchBody(id, ref, 64, "complete", true), `"puuid":"`+ref+`"`, `"participantId":1,"puuid":"`+ref+`"`, 1))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	a := r175App(t)
	a.riot = p
	p.champions.diag = a.recordDiagnostic

	rows, outcome := p.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	if outcome != specialistOutcomeSuccess || len(rows) != 9 {
		t.Fatalf("rows=%d outcome=%s", len(rows), outcome)
	}
	r281WaitUntil(t, "all 9 specialist prefetches finished", func() bool {
		p.specialistMu.Lock()
		defer p.specialistMu.Unlock()
		for _, row := range rows {
			state, ok := p.starterPrefetches[row.runeMatchID]
			if !ok || !state.done || !state.success {
				return false
			}
		}
		return true
	})
	if timelines.Load() != 9 {
		t.Fatalf("expected 9 prefetched timelines, got %d", timelines.Load())
	}
	orderMu.Lock()
	firstThree := append([]string(nil), order[:3]...)
	orderMu.Unlock()
	for _, id := range firstThree {
		if id != "KR_1" && id != "KR_2" && id != "KR_3" {
			t.Fatalf("first player rows should prefetch first, got order=%v", order)
		}
	}
	done := r175Events(t, a, "specialist_runes_done")
	if len(done) != 1 || done[0]["prefetch_started"] != float64(9) {
		t.Fatalf("expected prefetch_started=9, got %v", done)
	}
}

func TestR333PrefetchReclaimAfterFailureAndStaleWorkerGuard(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	var attempts atomic.Int32
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/timeline") {
			if attempts.Add(1) == 1 {
				return specialistTestResponse(r, 500, `{}`)
			}
			return specialistTestResponse(r, 200, r177Timeline)
		}
		return specialistTestResponse(r, 404, `{}`)
	}))

	row := gameplayRecommendationRune{Key: "specialist-0", PlayedAt: 1700000000000, runeMatchID: "KR_11", runeParticipantID: 1}
	// 首次认领并模拟失败：done=true, success=false。
	firstClaim := p.claimSpecialistStarterPrefetches([]gameplayRecommendationRune{row})
	if len(firstClaim) != 1 {
		t.Fatalf("first claim len=%d", len(firstClaim))
	}
	// 进行中不可重复认领。
	if dup := p.claimSpecialistStarterPrefetches([]gameplayRecommendationRune{row}); len(dup) != 0 {
		t.Fatalf("inflight entry reclaimed: %+v", dup)
	}
	p.specialistMu.Lock()
	st := p.starterPrefetches["KR_11"]
	st.done = true
	st.success = false
	p.starterPrefetches["KR_11"] = st
	p.specialistMu.Unlock()
	close(firstClaim[0].ready)

	// 失败后允许重新认领，且换新的 ready 通道。
	secondClaim := p.claimSpecialistStarterPrefetches([]gameplayRecommendationRune{row})
	if len(secondClaim) != 1 || secondClaim[0].ready == firstClaim[0].ready {
		t.Fatalf("failed entry not reclaimed with fresh ready channel")
	}
	// 旧 worker 若迟到收尾（按旧 ready 核对），不得把新记录标成 done。
	p.specialistMu.Lock()
	if cur, ok := p.starterPrefetches["KR_11"]; ok && cur.ready == firstClaim[0].ready {
		cur.done = true
		p.starterPrefetches["KR_11"] = cur
	}
	cur := p.starterPrefetches["KR_11"]
	p.specialistMu.Unlock()
	if cur.done {
		t.Fatal("stale worker marked reclaimed entry as done")
	}
	close(secondClaim[0].ready)

	// 预热缓存后由预取队列消费（命中缓存不走加载闭包），worker 仍须将 success 置为 true。
	if _, err := p.specialistMatchStarters(context.Background(), "KR_12", 1); err != nil {
		// 第一次是 500，先清掉失败记录再取一次命中 200 写入缓存。
		p.specialistMu.Lock()
		p.clearStarterFailureLocked("KR_12")
		p.specialistMu.Unlock()
		if _, err2 := p.specialistMatchStarters(context.Background(), "KR_12", 1); err2 != nil {
			t.Fatal(err2)
		}
	}
	q := p.newSpecialistStarterPrefetchQueue(context.Background(), 1)
	defer q.close()
	cachedRow := gameplayRecommendationRune{Key: "specialist-1", PlayedAt: 1700000000000, runeMatchID: "KR_12", runeParticipantID: 1}
	if n := q.enqueue(cachedRow); n != 1 {
		t.Fatalf("enqueue cached row=%d", n)
	}
	r281WaitUntil(t, "cached prefetch worker sets success=true", func() bool {
		p.specialistMu.Lock()
		defer p.specialistMu.Unlock()
		s := p.starterPrefetches["KR_12"]
		return s.done && s.success
	})
	// 已成功的不再重复认领。
	if dup := p.claimSpecialistStarterPrefetches([]gameplayRecommendationRune{cachedRow}); len(dup) != 0 {
		t.Fatalf("successful entry reclaimed: %+v", dup)
	}
}

func TestR333PrefetchEnqueueCancelNoPending(t *testing.T) {
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return specialistTestResponse(r, 200, r177Timeline)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	// 构造一个缓冲为 0 且无消费方的队列，模拟队列阻塞后 ctx 取消。
	q := &specialistStarterPrefetchQueue{
		provider: p,
		ctx:      ctx,
		cancel:   cancel,
		jobs:     make(chan specialistStarterPrefetchItem),
	}
	rows := []gameplayRecommendationRune{
		{Key: "specialist-0", PlayedAt: 1700000000000, runeMatchID: "KR_21", runeParticipantID: 1},
		{Key: "specialist-1", PlayedAt: 1700000000000, runeMatchID: "KR_22", runeParticipantID: 1},
	}
	done := make(chan int, 1)
	go func() {
		done <- q.enqueue(rows...)
	}()
	r281WaitUntil(t, "rows claimed before cancel", func() bool {
		p.specialistMu.Lock()
		defer p.specialistMu.Unlock()
		_, ok1 := p.starterPrefetches["KR_21"]
		_, ok2 := p.starterPrefetches["KR_22"]
		return ok1 && ok2
	})
	cancel()
	select {
	case enqueued := <-done:
		if enqueued != 0 {
			t.Fatalf("expected 0 enqueued after cancel, got %d", enqueued)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueue blocked after ctx cancel")
	}
	p.specialistMu.Lock()
	for _, id := range []string{"KR_21", "KR_22"} {
		st, ok := p.starterPrefetches[id]
		if !ok || !st.done {
			p.specialistMu.Unlock()
			t.Fatalf("abandoned entry %s left pending: %+v", id, st)
		}
		select {
		case <-st.ready:
		default:
			p.specialistMu.Unlock()
			t.Fatalf("abandoned entry %s ready channel not closed", id)
		}
	}
	p.specialistMu.Unlock()
}

func TestR333StarterShortBackoffSequenceAndResetOnSuccess(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	baseTime := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := baseTime
	origNow := starterNow
	starterNow = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	t.Cleanup(func() { starterNow = origNow })
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	var statusCode atomic.Int32
	statusCode.Store(500)
	var calls atomic.Int32
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/timeline") {
			calls.Add(1)
			if statusCode.Load() != 200 {
				return specialistTestResponse(r, int(statusCode.Load()), `{}`)
			}
			return specialistTestResponse(r, 200, r177Timeline)
		}
		return specialistTestResponse(r, 404, `{}`)
	}))

	expectedBackoffs := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, wantBackoff := range expectedBackoffs {
		beforeCalls := calls.Load()
		_, err := p.specialistMatchStarters(context.Background(), "KR_31", 1)
		if err == nil {
			t.Fatalf("step %d expected failure", i)
		}
		if calls.Load() != beforeCalls+1 {
			t.Fatalf("step %d expected upstream call", i)
		}
		// 冷却期内重试：不发上游请求，且返回带剩余秒数和原始原因的 starterCooldownError。
		advance(500 * time.Millisecond)
		_, coolErr := p.specialistMatchStarters(context.Background(), "KR_31", 1)
		var ce *starterCooldownError
		if !errors.As(coolErr, &ce) {
			t.Fatalf("step %d expected starterCooldownError, got %v", i, coolErr)
		}
		wantRemaining := int((wantBackoff - 500*time.Millisecond + time.Second - 1) / time.Second)
		if ce.remainingSeconds != wantRemaining || ce.reason != "upstream" {
			t.Fatalf("step %d cooldown=(%d,%s), want=(%d,upstream)", i, ce.remainingSeconds, ce.reason, wantRemaining)
		}
		if calls.Load() != beforeCalls+1 {
			t.Fatalf("step %d cooldown triggered upstream request", i)
		}
		// 推进到冷却刚好结束。
		advance(wantBackoff - 500*time.Millisecond)
	}

	// 成功后清除失败记录。
	statusCode.Store(200)
	if items, err := p.specialistMatchStarters(context.Background(), "KR_31", 1); err != nil || !reflect.DeepEqual(items, []int64{1055}) {
		t.Fatalf("expected recovery success, items=%v err=%v", items, err)
	}
	p.specialistMu.Lock()
	_, stillExists := p.starterFailures["KR_31"]
	p.specialistMu.Unlock()
	if stillExists {
		t.Fatal("failure record not cleared after success")
	}

	// 验证超过 10 分钟后过期清理，下一次失败从 2s 重新起算。
	statusCode.Store(404)
	if _, err := p.specialistMatchStarters(context.Background(), "KR_32", 1); err == nil {
		t.Fatal("expected 404")
	}
	advance(11 * time.Minute)
	if _, err := p.specialistMatchStarters(context.Background(), "KR_32", 1); err == nil {
		t.Fatal("expected second 404 after expire")
	}
	advance(100 * time.Millisecond)
	_, coolErr := p.specialistMatchStarters(context.Background(), "KR_32", 1)
	var ce *starterCooldownError
	if !errors.As(coolErr, &ce) || ce.remainingSeconds != 2 || ce.reason != "not-found" {
		t.Fatalf("expected reset 2s not-found cooldown after 10m expiry, got %v (%+v)", coolErr, ce)
	}
}

func TestR333MixedBatchStartersAndFailedCoverage(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	a := r175App(t)
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "KR_1/timeline"):
			return specialistTestResponse(r, 200, r177Timeline)
		case strings.Contains(r.URL.Path, "KR_2/timeline"):
			return specialistTestResponse(r, 404, `{}`)
		case strings.Contains(r.URL.Path, "KR_3/timeline"):
			return nil, context.DeadlineExceeded
		case strings.Contains(r.URL.Path, "KR_4/timeline"):
			resp := specialistTestResponseNoErr(r, 429, `{}`)
			resp.Header.Set("Retry-After", "12")
			return resp, nil
		default:
			return specialistTestResponse(r, 500, `{}`)
		}
	}))
	p.champions.diag = a.recordDiagnostic
	a.riot = p

	const playedAt = int64(1700000000000)
	p.specialistMu.Lock()
	p.specialistCache[specialistRuneKey(64, "mid")] = specialistRuneCacheEntry{
		expiresAt: time.Now().Add(time.Hour),
		position:  "mid",
		outcome:   specialistOutcomeSuccess,
		runes: []gameplayRecommendationRune{
			{Key: "row-ok", PlayedAt: playedAt, runeMatchID: "KR_1", runeParticipantID: 1},
			{Key: "row-404", PlayedAt: playedAt, runeMatchID: "KR_2", runeParticipantID: 1},
			{Key: "row-timeout", PlayedAt: playedAt, runeMatchID: "KR_3", runeParticipantID: 1},
			{Key: "row-429", PlayedAt: playedAt, runeMatchID: "KR_4", runeParticipantID: 1},
			{Key: "row-cool", PlayedAt: playedAt, runeMatchID: "KR_5", runeParticipantID: 1},
		},
	}
	p.recordStarterFailureLocked("KR_5", "upstream", starterNow())
	p.specialistMu.Unlock()

	reqBody, _ := json.Marshal(runeStarterRequest{
		Source:     "specialist",
		ChampionID: 64,
		Position:   "mid",
		Rows: []runeStarterRowRequest{
			{Key: "row-ok", PlayedAt: playedAt},
			{Key: "row-404", PlayedAt: playedAt},
			{Key: "row-timeout", PlayedAt: playedAt},
			{Key: "row-429", PlayedAt: playedAt},
			{Key: "row-cool", PlayedAt: playedAt},
			{Key: "row-missing", PlayedAt: playedAt},
		},
	})
	rec := httptest.NewRecorder()
	a.handleGameplayRuneStarters(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Starters          []runeStarterRow       `json:"starters"`
		Failed            []runeStarterFailedRow `json:"failed"`
		RetryAfterSeconds int                    `json:"retryAfterSeconds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Starters) != 1 || resp.Starters[0].Key != "row-ok" {
		t.Fatalf("unexpected starters: %+v", resp.Starters)
	}
	if len(resp.Failed) != 5 {
		t.Fatalf("expected 5 failed rows covering all non-success rows, got %+v", resp.Failed)
	}
	byKey := map[string]runeStarterFailedRow{}
	for _, f := range resp.Failed {
		byKey[f.Key] = f
	}
	if f := byKey["row-404"]; f.Reason != "not-found" || f.Retryable || f.RetryAfterSeconds != 0 {
		t.Fatalf("row-404 mismatch: %+v", f)
	}
	if f := byKey["row-timeout"]; f.Reason != "timeout" || !f.Retryable || f.RetryAfterSeconds != 0 {
		t.Fatalf("row-timeout mismatch: %+v", f)
	}
	if f := byKey["row-429"]; f.Reason != "rate-limit" || !f.Retryable || f.RetryAfterSeconds != 12 {
		t.Fatalf("row-429 mismatch: %+v", f)
	}
	if f := byKey["row-cool"]; f.Reason != "upstream" || !f.Retryable || f.RetryAfterSeconds < 1 || f.RetryAfterSeconds > 2 {
		t.Fatalf("row-cool mismatch: %+v", f)
	}
	if f := byKey["row-missing"]; f.Reason != "row-missing" || !f.Retryable || f.RetryAfterSeconds != 2 {
		t.Fatalf("row-missing mismatch: %+v", f)
	}
	if resp.RetryAfterSeconds != 12 {
		t.Fatalf("top-level retryAfterSeconds=%d, want 12", resp.RetryAfterSeconds)
	}

	// 检查诊断事件字段与脱敏。
	batches := r175Events(t, a, "rune_starter_batch")
	if len(batches) != 1 {
		t.Fatalf("batches=%v", batches)
	}
	failedReasons, _ := batches[0]["failed_reasons"].(map[string]any)
	wantCounts := map[string]float64{"not-found": 1, "timeout": 1, "rate-limit": 1, "upstream": 1, "row-missing": 1}
	for k, want := range wantCounts {
		if failedReasons[k] != want {
			t.Fatalf("failed_reasons[%s]=%v, want %v (all=%v)", k, failedReasons[k], want, failedReasons)
		}
	}
	items := r175Events(t, a, "rune_starter_items")
	sawCooldown := false
	for _, ev := range items {
		if ev["duration_ms"] == nil || ev["prefetch"] == nil {
			t.Fatalf("missing duration_ms or prefetch in rune_starter_items: %v", ev)
		}
		if ev["cooldown"] == true && ev["reason"] == "upstream" {
			sawCooldown = true
		}
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), "KR_") {
			t.Fatalf("match ID leaked in diagnostics: %s", string(raw))
		}
	}
	if !sawCooldown {
		t.Fatalf("expected cooldown=true with original reason in rune_starter_items: %v", items)
	}
}

func specialistTestResponseNoErr(r *http.Request, status int, body string) *http.Response {
	resp, _ := specialistTestResponse(r, status, body)
	return resp
}

func TestR333ProSourceFailedRowsAndNoKeyBatch(t *testing.T) {
	a := r175App(t)
	// pro 来源：未命中的行由 handler 统一填 unavailable。
	reqBody, _ := json.Marshal(runeStarterRequest{
		Source:     "pro",
		ChampionID: 64,
		Position:   "mid",
		Rows: []runeStarterRowRequest{
			{Key: "pro-missing-1", PlayedAt: 1700000000000},
			{Key: "pro-missing-2", PlayedAt: 1700000000000},
		},
	})
	rec := httptest.NewRecorder()
	a.handleGameplayRuneStarters(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
	if rec.Code != http.StatusOK {
		t.Fatalf("pro status=%d body=%s", rec.Code, rec.Body.String())
	}
	var proResp struct {
		Starters []runeStarterRow       `json:"starters"`
		Failed   []runeStarterFailedRow `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &proResp); err != nil {
		t.Fatal(err)
	}
	if len(proResp.Starters) != 0 || len(proResp.Failed) != 2 {
		t.Fatalf("unexpected pro response: %+v", proResp)
	}
	for _, f := range proResp.Failed {
		if f.Reason != "unavailable" || !f.Retryable || f.RetryAfterSeconds != 0 {
			t.Fatalf("unexpected pro failed item: %+v", f)
		}
	}

	// specialist 未配置 Riot Key：整批 no-key，retryable=false。
	t.Setenv("RIOT_API_KEY", "")
	noKeyBody, _ := json.Marshal(runeStarterRequest{
		Source:     "specialist",
		ChampionID: 64,
		Position:   "mid",
		Rows:       []runeStarterRowRequest{{Key: "specialist-0", PlayedAt: 1700000000000}},
	})
	rec2 := httptest.NewRecorder()
	a.handleGameplayRuneStarters(rec2, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(noKeyBody))))
	var noKeyResp struct {
		Starters []runeStarterRow       `json:"starters"`
		Failed   []runeStarterFailedRow `json:"failed"`
	}
	if rec2.Code != http.StatusOK || json.Unmarshal(rec2.Body.Bytes(), &noKeyResp) != nil || len(noKeyResp.Failed) != 1 {
		t.Fatalf("unexpected no-key response: %d %s", rec2.Code, rec2.Body.String())
	}
	if noKeyResp.Failed[0].Reason != "no-key" || noKeyResp.Failed[0].Retryable || noKeyResp.Failed[0].RetryAfterSeconds != 0 {
		t.Fatalf("unexpected no-key item: %+v", noKeyResp.Failed[0])
	}
}

func TestR333ClientDiagnosticRuneRowFillValidation(t *testing.T) {
	a := r175App(t)
	validPayloads := []string{
		`{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":180,"lastError":"","visible":true}`,
		`{"event":"rune_row_fill","reason":"filled-late","source":"pro","rowOrdinal":9,"attempts":3,"elapsedMs":4200,"lastError":"client-timeout","visible":false}`,
		`{"event":"rune_row_fill","reason":"exhausted","source":"specialist","rowOrdinal":4,"attempts":20,"elapsedMs":600000,"lastError":"client-network","visible":true}`,
		`{"event":"rune_row_fill","reason":"not-retryable","source":"specialist","rowOrdinal":2,"attempts":0,"elapsedMs":0,"lastError":"not-found","visible":true}`,
		`{"event":"rune_row_fill","reason":"manual-retry","source":"specialist","rowOrdinal":5,"attempts":2,"elapsedMs":500,"lastError":"row-missing","visible":true}`,
	}
	for _, body := range validPayloads {
		rec := httptest.NewRecorder()
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("valid payload rejected (%d): %s body=%s", rec.Code, rec.Body.String(), body)
		}
	}
	events := r175Events(t, a, "rune_row_fill")
	if len(events) != len(validPayloads) {
		t.Fatalf("recorded %d rune_row_fill events, want %d", len(events), len(validPayloads))
	}
	first := events[0]
	if first["source"] != "specialist" || first["row_ordinal"] != float64(1) || first["attempts"] != float64(1) || first["elapsed_ms"] != float64(180) || first["last_error"] != "" || first["visible"] != true {
		t.Fatalf("unexpected snake_case fields in diagnostic: %v", first)
	}

	invalidPayloads := map[string]string{
		"bad reason":    `{"event":"rune_row_fill","reason":"invalid","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":10,"lastError":"","visible":true}`,
		"bad source":    `{"event":"rune_row_fill","reason":"filled","source":"opgg","rowOrdinal":1,"attempts":1,"elapsedMs":10,"lastError":"","visible":true}`,
		"ordinal low":   `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":0,"attempts":1,"elapsedMs":10,"lastError":"","visible":true}`,
		"ordinal high":  `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":10,"attempts":1,"elapsedMs":10,"lastError":"","visible":true}`,
		"attempts low":  `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":-1,"elapsedMs":10,"lastError":"","visible":true}`,
		"attempts high": `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":21,"elapsedMs":10,"lastError":"","visible":true}`,
		"elapsed low":   `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":-1,"lastError":"","visible":true}`,
		"elapsed high":  `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":600001,"lastError":"","visible":true}`,
		"bad lastError": `{"event":"rune_row_fill","reason":"retrying","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":10,"lastError":"secret-err","visible":true}`,
		"unknown field": `{"event":"rune_row_fill","reason":"filled","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":10,"lastError":"","visible":true,"matchId":"KR_1"}`,
	}
	for name, body := range invalidPayloads {
		rec := httptest.NewRecorder()
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s returned %d, want 400", name, rec.Code)
		}
	}
}
