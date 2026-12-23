package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r333TimeoutNetErr struct{}

func (r333TimeoutNetErr) Error() string   { return "i/o timeout" }
func (r333TimeoutNetErr) Timeout() bool   { return true }
func (r333TimeoutNetErr) Temporary() bool { return true }

type r333NonTimeoutNetErr struct{}

func (r333NonTimeoutNetErr) Error() string   { return "connection reset by peer" }
func (r333NonTimeoutNetErr) Timeout() bool   { return false }
func (r333NonTimeoutNetErr) Temporary() bool { return true }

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
			func() {
				orderMu.Lock()
				defer orderMu.Unlock()
				order = append(order, matchID)
			}()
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

	// R334 P3：默认只先扫当前选手（3 行）并立即优先取其时间线，窗口已用 <60 时后台一位一位预取其余选手。
	rows, outcome := p.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	if outcome != specialistOutcomeSuccess || len(rows) != 3 {
		t.Fatalf("rows=%d outcome=%s", len(rows), outcome)
	}
	for _, row := range rows {
		if row.PlayerIndex != 0 || len(row.StarterItemIDs) == 0 {
			t.Fatalf("expected player 0 row with starters ready, got %+v", row)
		}
	}
	r281WaitUntil(t, "background prefetch finishes remaining players", func() bool {
		return timelines.Load() == 9
	})
	orderMu.Lock()
	firstThree := append([]string(nil), order[:3]...)
	orderMu.Unlock()
	for _, id := range firstThree {
		if id != "KR_1" && id != "KR_2" && id != "KR_3" {
			t.Fatalf("first player rows should prefetch first, got order=%v", order)
		}
	}
}

func TestR333PrefetchReclaimAfterFailureAndStaleWorkerGuard(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	oldEntered := make(chan struct{}, 1)
	oldRelease := make(chan struct{})
	var oldOnce sync.Once
	releaseOld := func() { oldOnce.Do(func() { close(oldRelease) }) }
	t.Cleanup(releaseOld)

	gateEntered := make(chan struct{}, 1)
	gateRelease := make(chan struct{})
	var gateOnce sync.Once
	releaseGate := func() { gateOnce.Do(func() { close(gateRelease) }) }
	t.Cleanup(releaseGate)

	var kr11Calls atomic.Int32
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "KR_10/timeline"):
			select {
			case gateEntered <- struct{}{}:
			default:
			}
			<-gateRelease
			return specialistTestResponse(r, 200, r177Timeline)
		case strings.Contains(r.URL.Path, "KR_11/timeline"):
			if kr11Calls.Add(1) == 1 {
				select {
				case oldEntered <- struct{}{}:
				default:
				}
				<-oldRelease
				return specialistTestResponse(r, 500, `{}`)
			}
			return specialistTestResponse(r, 200, r177Timeline)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, 200, r177Timeline)
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))

	gateRow := gameplayRecommendationRune{Key: "specialist-gate", PlayedAt: 1700000000000, runeMatchID: "KR_10", runeParticipantID: 1}
	row := gameplayRecommendationRune{Key: "specialist-0", PlayedAt: 1700000000000, runeMatchID: "KR_11", runeParticipantID: 1}
	// 启动旧预取队列，让旧 worker 阻塞在 KR_11 的上游请求上。
	qOld := p.newSpecialistStarterPrefetchQueue(context.Background(), 1)
	defer qOld.close()
	if n := qOld.enqueue(row); n != 1 {
		t.Fatalf("old enqueue=%d", n)
	}
	select {
	case <-oldEntered:
	case <-time.After(time.Second):
		t.Fatal("old worker never entered transport")
	}
	// 进行中不可重复认领。
	if dup := p.claimSpecialistStarterPrefetches([]gameplayRecommendationRune{row}); len(dup) != 0 {
		t.Fatalf("inflight entry reclaimed: %+v", dup)
	}

	p.specialistMu.Lock()
	oldState := p.starterPrefetches["KR_11"]
	oldReady := oldState.ready
	// 标记旧记录为失败态，使新队列可以重新认领 KR_11。
	oldState.done = true
	oldState.success = false
	p.starterPrefetches["KR_11"] = oldState
	p.specialistMu.Unlock()

	// 新队列先用 KR_10 占住唯一 worker，再入队重新认领的 KR_11，确保旧 worker 先收尾。
	qNew := p.newSpecialistStarterPrefetchQueue(context.Background(), 1)
	defer qNew.close()
	if n := qNew.enqueue(gateRow); n != 1 {
		t.Fatalf("gate enqueue=%d", n)
	}
	select {
	case <-gateEntered:
	case <-time.After(time.Second):
		t.Fatal("gate worker never entered transport")
	}
	if n := qNew.enqueue(row); n != 1 {
		t.Fatalf("reclaimed enqueue=%d", n)
	}
	p.specialistMu.Lock()
	newReady := p.starterPrefetches["KR_11"].ready
	p.specialistMu.Unlock()
	if newReady == oldReady {
		t.Fatal("reclaimed entry did not allocate a fresh ready channel")
	}

	// 放行旧 worker：它会走生产代码 worker defer 收尾并关闭 oldReady，但不得把新记录标成 done。
	releaseOld()
	select {
	case <-oldReady:
	case <-time.After(time.Second):
		t.Fatal("old worker did not close oldReady")
	}
	p.specialistMu.Lock()
	afterOld := p.starterPrefetches["KR_11"]
	// 清掉旧 worker 写入的冷却，让新 worker 随后能真实发起第 2 次请求并成功。
	p.clearStarterFailureLocked("KR_11")
	p.specialistMu.Unlock()
	if afterOld.ready != newReady {
		t.Fatal("stale worker replaced ready channel")
	}
	if afterOld.done {
		t.Fatal("stale worker marked reclaimed entry as done")
	}

	// 放行 gate 后新 worker 执行 KR_11 并成功置位 done && success。
	releaseGate()
	select {
	case <-newReady:
	case <-time.After(time.Second):
		t.Fatal("new worker did not finish")
	}
	p.specialistMu.Lock()
	finalState := p.starterPrefetches["KR_11"]
	p.specialistMu.Unlock()
	if !finalState.done || !finalState.success {
		t.Fatalf("reclaimed entry did not succeed: %+v", finalState)
	}

	// 预热缓存后由预取队列消费（命中缓存不走加载闭包），worker 仍须将 success 置为 true。
	if _, err := p.specialistMatchStarters(context.Background(), "KR_12", 1); err != nil {
		t.Fatal(err)
	}
	qCached := p.newSpecialistStarterPrefetchQueue(context.Background(), 1)
	defer qCached.close()
	cachedRow := gameplayRecommendationRune{Key: "specialist-1", PlayedAt: 1700000000000, runeMatchID: "KR_12", runeParticipantID: 1}
	if n := qCached.enqueue(cachedRow); n != 1 {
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

	// 真实队列中已入队但 worker 因 ctx 取消跳过执行的项，也必须标 done 并关闭 ready。
	entered := make(chan struct{}, 1)
	p2 := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	ctx2, cancel2 := context.WithCancel(context.Background())
	q2 := p2.newSpecialistStarterPrefetchQueue(ctx2, 1)
	if n := q2.enqueue(
		gameplayRecommendationRune{Key: "specialist-0", PlayedAt: 1700000000000, runeMatchID: "KR_23", runeParticipantID: 1},
		gameplayRecommendationRune{Key: "specialist-1", PlayedAt: 1700000000000, runeMatchID: "KR_24", runeParticipantID: 1},
	); n != 2 {
		t.Fatalf("q2 enqueue=%d", n)
	}
	<-entered
	cancel2()
	q2.close()
	r281WaitUntil(t, "canceled queued items all marked done", func() bool {
		p2.specialistMu.Lock()
		defer p2.specialistMu.Unlock()
		for _, id := range []string{"KR_23", "KR_24"} {
			st, ok := p2.starterPrefetches[id]
			if !ok || !st.done {
				return false
			}
			select {
			case <-st.ready:
			default:
				return false
			}
		}
		return true
	})
}

func TestR333StarterShortBackoffSequenceAndResetOnSuccess(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	baseTime := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := baseTime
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
	p.starterNow = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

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

func TestR333CoalescedFailureCountsOnce(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	baseTime := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var calls atomic.Int32

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/timeline") {
			calls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return specialistTestResponse(r, 500, `{}`)
		}
		return specialistTestResponse(r, 404, `{}`)
	}))
	p.starterNow = func() time.Time { return baseTime }

	// 预取先发起上游请求并阻塞。
	q := p.newSpecialistStarterPrefetchQueue(context.Background(), 1)
	defer q.close()
	row := gameplayRecommendationRune{Key: "specialist-0", PlayedAt: 1700000000000, runeMatchID: "KR_41", runeParticipantID: 1}
	if n := q.enqueue(row); n != 1 {
		t.Fatalf("enqueue=%d", n)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("prefetch did not enter upstream")
	}

	// 前台并发请求同一对局并合并到同一个 singleflight。
	fgDone := make(chan error, 1)
	go func() {
		_, err := p.specialistMatchStarters(context.Background(), "KR_41", 1)
		fgDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	unblock()

	if err := <-fgDone; err == nil {
		t.Fatal("expected foreground error from coalesced failure")
	}
	r281WaitUntil(t, "prefetch worker finished", func() bool {
		p.specialistMu.Lock()
		defer p.specialistMu.Unlock()
		return p.starterPrefetches["KR_41"].done
	})
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}
	p.specialistMu.Lock()
	rec := p.starterFailures["KR_41"]
	p.specialistMu.Unlock()
	if rec.count != 1 {
		t.Fatalf("coalesced failure counted %d times, want 1", rec.count)
	}
	if got := starterFailureCooldownDuration(rec.count); got != 2*time.Second {
		t.Fatalf("cooldown=%v, want 2s", got)
	}
}

func TestR333StarterErrorReasonClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "rate-limit throttled", err: errThrottled, want: "rate-limited"},
		{name: "rate-limit 429", err: &riotStatusError{status: http.StatusTooManyRequests, message: "429"}, want: "rate-limited"},
		{name: "canceled", err: context.Canceled, want: "canceled"},
		{name: "timeout deadline", err: context.DeadlineExceeded, want: "timeout"},
		{name: "timeout net.Error", err: &url.Error{Op: "Get", URL: "https://example.invalid", Err: r333TimeoutNetErr{}}, want: "timeout"},
		{name: "upstream relay unavailable", err: errRiotRelayUnavailable, want: "upstream"},
		{name: "upstream relay wrapped", err: fmt.Errorf("wrap: %w", errRiotRelayUnavailable), want: "upstream"},
		{name: "upstream 503", err: &riotStatusError{status: http.StatusServiceUnavailable, message: "503"}, want: "upstream"},
		{name: "not-found sentinel", err: errRiotNotFound, want: "not-found"},
		{name: "not-found 404", err: &riotStatusError{status: http.StatusNotFound, message: "404"}, want: "not-found"},
		{name: "forbidden 403", err: &riotStatusError{status: http.StatusForbidden, message: "403"}, want: "forbidden"},
		{name: "forbidden 401", err: &riotStatusError{status: http.StatusUnauthorized, message: "401"}, want: "forbidden"},
		{name: "parse json", err: errors.New("无法解析 timeline json"), want: "parse"},
		{name: "network net.Error", err: &net.OpError{Op: "read", Net: "tcp", Err: r333NonTimeoutNetErr{}}, want: "network"},
		{name: "network eof", err: io.ErrUnexpectedEOF, want: "network"},
		{name: "cooldown preserves reason", err: &starterCooldownError{remainingSeconds: 2, reason: "upstream"}, want: "upstream"},
		{name: "other", err: errors.New("unexpected domain failure"), want: "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runeStarterErrorReason(tc.err); got != tc.want {
				t.Fatalf("runeStarterErrorReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestR333MixedBatchStartersAndFailedCoverage(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-only")
	a := r175App(t)
	// 两路并发补取：429 会让全局限流进入等待，必须等超时那行的请求先发出，否则它会先被限流而不是超时。
	timeoutSent := make(chan struct{})
	var timeoutOnce sync.Once
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "KR_1/timeline"):
			return specialistTestResponse(r, 200, r177Timeline)
		case strings.Contains(r.URL.Path, "KR_2/timeline"):
			return specialistTestResponse(r, 404, `{}`)
		case strings.Contains(r.URL.Path, "KR_3/timeline"):
			timeoutOnce.Do(func() { close(timeoutSent) })
			return nil, context.DeadlineExceeded
		case strings.Contains(r.URL.Path, "KR_4/timeline"):
			select {
			case <-timeoutSent:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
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
	p.recordStarterFailureLocked("KR_5", "upstream", p.nowTime())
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
	if f := byKey["row-429"]; f.Reason != "rate-limited" || !f.Retryable || f.RetryAfterSeconds != 12 {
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
	wantCounts := map[string]float64{"not-found": 1, "timeout": 1, "rate-limited": 1, "upstream": 1, "row-missing": 1}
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

	// pro 来源：本批发生限流时，未返回的行统一填 rate-limit。
	t.Run("pro rate-limit", func(t *testing.T) {
		aRL := r175App(t)
		cp := proTestProvider()
		cp.diag = aRL.recordDiagnostic
		cp.client = &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("%w: %w", errThrottled, &riotStatusError{status: http.StatusTooManyRequests, retryAfter: 15, message: "429"})
		})}
		aRL.champions = cp
		pro := aRL.proRuneSource()
		g := proRuneIndexGame{
			ID: "9901", MatchID: "8801", LeagueID: "98767991310872058", Number: 1,
			Start: time.Now().UTC().Add(-time.Hour).Truncate(10 * time.Second),
			Metadata: proGameMetadata{
				Patch: "16.17",
				Blue:  proTeamMetadata{TeamID: "98767991853197861", Participants: []proParticipant{{ParticipantID: 3, PlayerID: "100001", SummonerName: "TestProA", ChampionID: "Cassiopeia", Role: "mid"}}},
				Red:   proTeamMetadata{TeamID: "100205573495116443", Participants: []proParticipant{{ParticipantID: 8, PlayerID: "100002", SummonerName: "TestProB", ChampionID: "Ahri", Role: "mid"}}},
			},
		}
		ev := proTestEvent()
		ev.ID = g.MatchID
		pro.mu.Lock()
		pro.snapshot = proRuneSnapshot{
			Events: map[string]proRuneEvent{ev.ID: ev},
			Games:  map[string]proRuneIndexGame{g.ID: g},
		}
		pro.mu.Unlock()
		rowKey := proRuneRowKey(proRuneRow{Game: g, Participant: g.Metadata.Blue.Participants[0]})
		body, _ := json.Marshal(runeStarterRequest{
			Source:     "pro",
			ChampionID: 69,
			Position:   "mid",
			Rows: []runeStarterRowRequest{
				{Key: rowKey, PlayedAt: g.Start.UnixMilli()},
				{Key: "pro-other-missing", PlayedAt: g.Start.UnixMilli()},
			},
		})
		w := httptest.NewRecorder()
		aRL.handleGameplayRuneStarters(w, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(body))))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var rlResp struct {
			Starters          []runeStarterRow       `json:"starters"`
			Failed            []runeStarterFailedRow `json:"failed"`
			RetryAfterSeconds int                    `json:"retryAfterSeconds"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rlResp); err != nil {
			t.Fatal(err)
		}
		if len(rlResp.Starters) != 0 || len(rlResp.Failed) != 2 || rlResp.RetryAfterSeconds < 5 {
			t.Fatalf("unexpected pro rate-limit response: %+v", rlResp)
		}
		for _, f := range rlResp.Failed {
			if f.Reason != "rate-limited" || !f.Retryable || f.RetryAfterSeconds != rlResp.RetryAfterSeconds {
				t.Fatalf("expected rate-limited failed item, got %+v", f)
			}
		}
	})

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
