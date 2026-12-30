package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const t19TimelineWithSkillOrder = `{"info":{"frames":[{"events":[` +
	`{"type":"ITEM_PURCHASED","participantId":1,"itemId":1055,"timestamp":12000},` +
	`{"type":"ITEM_PURCHASED","participantId":1,"itemId":2003,"timestamp":15000},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":1,"levelUpType":"NORMAL","timestamp":30000},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":2,"levelUpType":"NORMAL","timestamp":90000},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":3,"levelUpType":"NORMAL","timestamp":150000},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":4,"levelUpType":"NORMAL","timestamp":360000}` +
	`]}]}}`

func t19MatchBody(matchID, puuid string, championID int64) string {
	return strings.Replace(
		specialistMatchBody(matchID, puuid, championID, "complete", true),
		`"puuid":"`+puuid+`"`,
		`"participantId":1,"puuid":"`+puuid+`"`,
		1,
	)
}

func TestR332T19FirstRowStartersAndSkillOrderReadyWithoutWaitingOthersOrRanks(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	var timelineMu sync.Mutex
	timelineCalls := map[string]int{}
	recordTimelineCall := func(matchID string) {
		timelineMu.Lock()
		defer timelineMu.Unlock()
		timelineCalls[matchID]++
	}
	otherPlayerDelay := 3 * time.Second
	rankDelay := 5 * time.Second
	firstTimelineDelay := 80 * time.Millisecond
	stopSlow := make(chan struct{})
	var stopOnce sync.Once
	stopBg := func() { stopOnce.Do(func() { close(stopSlow) }) }

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(
				championTopPlayer{Name: "FastOne", Tagline: "KR1"},
				championTopPlayer{Name: "SlowTwo", Tagline: "KR1"},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			if strings.Contains(r.URL.Path, "SlowTwo") {
				select {
				case <-time.After(otherPlayerDelay):
				case <-stopSlow:
					return nil, context.Canceled
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return specialistTestResponse(r, 200, `{"puuid":"slow-two"}`)
			}
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			if strings.Contains(r.URL.Path, "slow-two") {
				return specialistTestResponse(r, 200, `["KR_201"]`)
			}
			return specialistTestResponse(r, 200, `["KR_101"]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/timeline"), "/")
			matchID := parts[len(parts)-1]
			recordTimelineCall(matchID)
			select {
			case <-time.After(firstTimelineDelay):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			ref := "fast-one"
			if id == "KR_201" {
				ref = "slow-two"
			}
			return specialistTestResponse(r, 200, t19MatchBody(id, ref, 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	p.champions.championMeta = map[int]championMetadata{64: {ID: 64, Key: "LeeSin", Slug: "leesin", NameZH: "李青"}}
	p.opponentRankScore = func(ctx context.Context, _ string) rankScoreEntry {
		select {
		case <-time.After(rankDelay):
			return rankScoreEntry{known: true, tier: "MASTER", division: "I"}
		case <-stopSlow:
			return rankScoreEntry{}
		case <-ctx.Done():
			return rankScoreEntry{}
		}
	}
	t.Cleanup(func() {
		stopBg()
		// 测试结束前先关闭绝活哥后台状态与定时器，防止落盘协程与 TempDir 清理竞争。
		p.closeSpecialistState()
		p.specialistMu.Lock()
		flight := p.specialistFlights[specialistRuneKey(64, "mid")]
		p.specialistMu.Unlock()
		if flight != nil {
			<-flight.done
		}
		r333WaitPrefetches(t, p)
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	a := &app{riot: p, champions: p.champions}
	started := time.Now()
	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1", nil))
	elapsed := time.Since(started)
	t.Logf("T19_BENCH first_partial_with_starters_ms=%d", elapsed.Milliseconds())

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// R334 C1：名单一到即返回 players + pending=true（不等待其他选手和段位）。
	if !resp.Pending || len(resp.Players) < 1 {
		t.Fatalf("expected pending response with players, got pending=%v players=%d", resp.Pending, len(resp.Players))
	}
	if elapsed > 2*time.Second {
		t.Fatalf("first partial took too long: %v", elapsed)
	}
	// 随后 complete=1 返回当前选手带出门装与加点的行（不等其他选手 3s 与段位 5s）。
	rec2 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Runes) == 0 {
		t.Fatalf("expected at least 1 rune after complete, got %+v", resp)
	}
	if !reflect.DeepEqual(resp.Runes[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("first row missing starters: %+v", resp.Runes[0].StarterItemIDs)
	}
	if resp.Runes[0].Build == nil || !reflect.DeepEqual(resp.Runes[0].Build.SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("first row missing skillOrder: %+v", resp.Runes[0].Build)
	}
	// 同一对局时间线请求数 = 1。
	timelineMu.Lock()
	calls := timelineCalls["KR_101"]
	timelineMu.Unlock()
	if calls != 1 {
		t.Fatalf("KR_101 timeline calls = %d, want 1", calls)
	}
}

func TestR332T19SlowTimelineDoesNotBlockFirstPartialAndPreviewCanFetch(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	var timelineCalls atomic.Int32
	timelineEntered := make(chan struct{}, 2)
	timelineRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseTimeline := func() { releaseOnce.Do(func() { close(timelineRelease) }) }
	stopSlow := make(chan struct{})
	var stopOnce sync.Once
	stopBg := func() { stopOnce.Do(func() { close(stopSlow) }) }

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(
				championTopPlayer{Name: "FastOne", Tagline: "KR1"},
				championTopPlayer{Name: "SlowTwo", Tagline: "KR1"},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			if strings.Contains(r.URL.Path, "SlowTwo") {
				select {
				case <-time.After(3 * time.Second):
				case <-stopSlow:
					return nil, context.Canceled
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return specialistTestResponse(r, 200, `{"puuid":"slow-two"}`)
			}
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			if strings.Contains(r.URL.Path, "slow-two") {
				return specialistTestResponse(r, 200, `["KR_202"]`)
			}
			return specialistTestResponse(r, 200, `["KR_102"]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			timelineCalls.Add(1)
			select {
			case timelineEntered <- struct{}{}:
			default:
			}
			select {
			case <-timelineRelease:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			ref := "fast-one"
			if id == "KR_202" {
				ref = "slow-two"
			}
			return specialistTestResponse(r, 200, t19MatchBody(id, ref, 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	p.champions.championMeta = map[int]championMetadata{64: {ID: 64, Key: "LeeSin", Slug: "leesin", NameZH: "李青"}}
	t.Cleanup(func() {
		p.closeSpecialistState()
		releaseTimeline()
		stopBg()
		p.specialistMu.Lock()
		flight := p.specialistFlights[specialistRuneKey(64, "mid")]
		p.specialistMu.Unlock()
		if flight != nil {
			<-flight.done
		}
		r333WaitPrefetches(t, p)
		p.closeSpecialistState()
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	a := &app{riot: p, champions: p.champions}
	started := time.Now()
	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1", nil))
	elapsed := time.Since(started)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	// 超过 600ms 短等窗口就先返回首条符文，不卡死（与 3s 慢选手明确区分）。
	if elapsed > 2*time.Second {
		t.Fatalf("slow timeline blocked first partial too long: %v", elapsed)
	}
	// 用显式通道确认预取已进入时间线请求，替代 sleep。
	select {
	case <-timelineEntered:
	case <-time.After(time.Second):
		t.Fatal("prefetch timeline did not enter before preview starter request")
	}
	var resp struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Pending || len(resp.Players) < 1 || len(resp.Runes) != 0 {
		t.Fatalf("unexpected partial response while timeline in flight: %+v", resp)
	}
	// 新契约下仅完整行可见：时间线仍在途时轮询仍应处于 pending 且不暴露半行。
	poll_rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(poll_rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1", nil))
	var poll_resp struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(poll_rec.Body.Bytes(), &poll_resp); err != nil {
		t.Fatal(err)
	}
	if !poll_resp.Pending || len(poll_resp.Runes) != 0 {
		t.Fatalf("expected pending with no incomplete row while timeline is in flight, got %+v", poll_resp)
	}

	// 保留在途 singleflight 的并发覆盖：同时发起并发完整行等待者与同对局时间线请求，释放时间线后共用同一次上游请求。
	complete_done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(w, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1", nil))
		complete_done <- w
	}()
	type timeline_wait_result struct {
		data specialistMatchTimelineData
		err  error
	}
	timeline_done := make(chan timeline_wait_result, 1)
	go func() {
		data, err := p.specialistMatchTimeline(context.Background(), "KR_102", 1)
		timeline_done <- timeline_wait_result{data: data, err: err}
	}()

	releaseTimeline()

	var complete_rec *httptest.ResponseRecorder
	select {
	case complete_rec = <-complete_done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent complete waiter timed out after releasing timeline")
	}
	if complete_rec.Code != http.StatusOK {
		t.Fatalf("complete response status=%d body=%s", complete_rec.Code, complete_rec.Body.String())
	}
	var complete_resp struct {
		Players []specialistPlayerView       `json:"players"`
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(complete_rec.Body.Bytes(), &complete_resp); err != nil {
		t.Fatal(err)
	}
	if complete_resp.Pending || len(complete_resp.Runes) != 1 {
		t.Fatalf("expected 1 complete row after releasing timeline, got %+v", complete_resp)
	}
	if !reflect.DeepEqual(complete_resp.Runes[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("complete row starters mismatch: %+v", complete_resp.Runes[0].StarterItemIDs)
	}
	if complete_resp.Runes[0].Build == nil || !reflect.DeepEqual(complete_resp.Runes[0].Build.SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("complete row skillOrder mismatch: %+v", complete_resp.Runes[0].Build)
	}

	var timeline_res timeline_wait_result
	select {
	case timeline_res = <-timeline_done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent singleflight timeline waiter timed out after releasing timeline")
	}
	if timeline_res.err != nil {
		t.Fatalf("concurrent timeline waiter error: %v", timeline_res.err)
	}
	if !reflect.DeepEqual(timeline_res.data.StarterItemIDs, []int64{1055, 2003}) ||
		!reflect.DeepEqual(timeline_res.data.SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("concurrent timeline waiter mismatch: %+v", timeline_res.data)
	}

	// 完整行返回后再请求 /api/gameplay/rune-starters，应直接复用缓存，不产生额外时间线请求。
	reqBody, _ := json.Marshal(runeStarterRequest{
		Source:     "specialist",
		ChampionID: 64,
		Position:   "mid",
		Rows:       []runeStarterRowRequest{{Key: complete_resp.Runes[0].Key, PlayedAt: complete_resp.Runes[0].PlayedAt}},
	})
	w := httptest.NewRecorder()
	a.handleGameplayRuneStarters(w, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
	if w.Code != http.StatusOK {
		t.Fatalf("rune-starters status=%d body=%s", w.Code, w.Body.String())
	}
	var starterResp struct {
		Starters []runeStarterRow `json:"starters"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &starterResp); err != nil {
		t.Fatal(err)
	}
	if len(starterResp.Starters) != 1 {
		t.Fatalf("rune-starters len=%d, want 1: %s", len(starterResp.Starters), w.Body.String())
	}
	if !reflect.DeepEqual(starterResp.Starters[0].StarterItemIDs, []int64{1055, 2003}) ||
		!reflect.DeepEqual(starterResp.Starters[0].SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("rune-starters row mismatch: %+v", starterResp.Starters[0])
	}
	if timelineCalls.Load() != 1 {
		t.Fatalf("expected singleflight and cache reuse with 1 timeline call, got %d", timelineCalls.Load())
	}
}

func TestR332T19OpponentRankDoesNotBlockCompleteResponse(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	rankRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseRank := func() { releaseOnce.Do(func() { close(rankRelease) }) }
	t.Cleanup(releaseRank)

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(championTopPlayer{Name: "FastOne", Tagline: "KR1"}))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			return specialistTestResponse(r, 200, `["KR_301"]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
		case strings.Contains(r.URL.Path, "/matches/KR_301"):
			return specialistTestResponse(r, 200, t19MatchBody("KR_301", "fast-one", 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	p.opponentRankScore = func(ctx context.Context, _ string) rankScoreEntry {
		select {
		case <-rankRelease:
			return rankScoreEntry{known: true, tier: "CHALLENGER", division: "I"}
		case <-time.After(5 * time.Second):
			return rankScoreEntry{known: true, tier: "CHALLENGER", division: "I"}
		case <-ctx.Done():
			return rankScoreEntry{}
		}
	}
	t.Cleanup(func() {
		// 先关闭后台绝活哥落盘，再由外层 Cleanup 放行 rankRelease，避免 TempDir 删除与段位回填落盘并发竞争。
		p.closeSpecialistState()
		r333WaitPrefetches(t, p)
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	started := time.Now()
	runes, outcome := p.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	elapsed := time.Since(started)
	t.Logf("T19_BENCH complete_with_5s_rank_ms=%d", elapsed.Milliseconds())

	if outcome != specialistOutcomeSuccess || len(runes) != 1 {
		t.Fatalf("outcome=%s len=%d", outcome, len(runes))
	}
	// 正式行返回不得被 5 秒段位补全阻塞（与 5s 慢段位明确区分）。
	if elapsed > 2*time.Second {
		t.Fatalf("complete response blocked by slow opponent rank: %v", elapsed)
	}
	if !reflect.DeepEqual(runes[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("complete response missing ready starters: %+v", runes[0].StarterItemIDs)
	}
	if runes[0].Build == nil || !reflect.DeepEqual(runes[0].Build.SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("complete response missing ready skillOrder: %+v", runes[0].Build)
	}
}

func TestR332T19ContextCancelStopsPrefetchWithoutDiskWrite(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	root := t.TempDir()
	store := trackTestStore(t, &localStore{root: root})
	timelineEntered := make(chan struct{}, 4)
	timelineCanceled := make(chan struct{}, 4)

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/timeline") {
			select {
			case timelineEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case timelineCanceled <- struct{}{}:
			default:
			}
			return nil, r.Context().Err()
		}
		return specialistTestResponse(r, 404, `{}`)
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)

	ctx, cancel := context.WithCancel(context.Background())
	rows := []gameplayRecommendationRune{
		{Key: "specialist-0", PlayedAt: 1700000001000, runeMatchID: "KR_401", runeParticipantID: 1},
	}
	q := p.newSpecialistStarterPrefetchQueue(ctx, specialistStarterPrefetchConcurrency)
	defer q.close()
	started := q.enqueue(rows...)
	if started != 1 {
		t.Fatalf("started=%d want 1", started)
	}
	select {
	case <-timelineEntered:
	case <-time.After(time.Second):
		t.Fatal("prefetch timeline never started")
	}
	cancel()
	select {
	case <-timelineCanceled:
	case <-time.After(time.Second):
		t.Fatal("prefetch goroutine did not cancel after context cancellation")
	}
	r333WaitPrefetches(t, p)
	p.specialistMu.Lock()
	sc := p.starterCache
	p.specialistMu.Unlock()
	if sc != nil {
		r274Flush(t, sc)
	}
	r274Flush(t, p.champions.cache)

	// 上下文取消后不应有残留写入到 rune-starters 磁盘目录。
	entries, err := os.ReadDir(filepath.Join(root, "rune-starters"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".bin") || strings.HasSuffix(entry.Name(), ".json") {
			t.Fatalf("unexpected persisted starter cache file after cancel: %s", entry.Name())
		}
	}
}

func TestR332T19RateLimit429BackoffUnchanged(t *testing.T) {
	a, calls := r177StarterApp(t, 0, http.StatusTooManyRequests)
	response := r177StarterRequest(t, a, 1)
	var retry int
	_ = json.Unmarshal(response["retryAfterSeconds"], &retry)
	if retry != 80 || calls.Load() != 1 {
		t.Fatalf("429 backoff changed: retry=%d calls=%d resp=%s", retry, calls.Load(), fmt.Sprint(response))
	}
}

func TestR332T19OpponentRankTimeoutBackfillsCacheWithoutMutatingPreviousResponse(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	rankRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseRank := func() { releaseOnce.Do(func() { close(rankRelease) }) }
	t.Cleanup(releaseRank)
	var boardCalls atomic.Int32

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			boardCalls.Add(1)
			return specialistTestResponse(r, 200, specialistLeaderboardBody(championTopPlayer{Name: "FastOne", Tagline: "KR1"}))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			return specialistTestResponse(r, 200, `["KR_501"]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
		case strings.Contains(r.URL.Path, "/matches/KR_501"):
			return specialistTestResponse(r, 200, t19MatchBody("KR_501", "fast-one", 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	p.champions.championMeta = map[int]championMetadata{64: {ID: 64, Key: "LeeSin", Slug: "leesin", NameZH: "李青"}}
	p.opponentRankScore = func(ctx context.Context, _ string) rankScoreEntry {
		select {
		case <-rankRelease:
			return rankScoreEntry{known: true, tier: "GRANDMASTER", division: "I"}
		case <-ctx.Done():
			return rankScoreEntry{}
		}
	}
	t.Cleanup(func() {
		// 先关闭后台绝活哥落盘，再由外层 Cleanup 放行 rankRelease，避免 TempDir 删除与段位回填落盘并发竞争。
		p.closeSpecialistState()
		r333WaitPrefetches(t, p)
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	a := &app{riot: p, champions: p.champions}
	rec1 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first complete status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		Runes        []gameplayRecommendationRune `json:"runes"`
		Pending      bool                         `json:"pending"`
		RanksPending bool                         `json:"ranksPending"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if resp1.Pending || len(resp1.Runes) != 1 {
		t.Fatalf("unexpected first complete response: %+v", resp1)
	}
	if !resp1.RanksPending {
		t.Fatalf("expected ranksPending=true when opponent rank exceeds soft wait, body=%s", rec1.Body.String())
	}
	if resp1.Runes[0].OpponentTier != "" {
		t.Fatalf("expected empty opponentTier before rank release, got %q", resp1.Runes[0].OpponentTier)
	}

	// 释放段位查询，等待后台把段位回填进 specialistCache（不触发新扫描）。
	releaseRank()
	r281WaitUntil(t, "specialist cache opponent rank backfill", func() bool {
		p.specialistMu.Lock()
		entry := p.specialistCache[specialistRuneKey(64, "mid")]
		p.specialistMu.Unlock()
		return !entry.ranksPending && len(entry.runes) == 1 && entry.runes[0].OpponentTier == "GRANDMASTER"
	})

	// 再次请求完整结果：直接命中内存缓存，不触发新的榜单/扫描请求，且带上补全后的段位。
	rec2 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=64&position=mid&progressive=1&complete=1", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("second complete status=%d", rec2.Code)
	}
	var resp2 struct {
		Runes        []gameplayRecommendationRune `json:"runes"`
		RanksPending bool                         `json:"ranksPending"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.RanksPending {
		t.Fatalf("expected ranksPending=false after backfill, body=%s", rec2.Body.String())
	}
	if len(resp2.Runes) != 1 || resp2.Runes[0].OpponentTier != "GRANDMASTER" {
		t.Fatalf("expected backfilled opponentTier=GRANDMASTER, got %+v", resp2.Runes)
	}
	if boardCalls.Load() != 1 {
		t.Fatalf("rank refresh must hit cache without rescanning, boardCalls=%d", boardCalls.Load())
	}
	// 首次返回的快照未被原地篡改。
	if resp1.Runes[0].OpponentTier != "" {
		t.Fatalf("first response mutated in place: %+v", resp1.Runes[0])
	}
}

func TestR332T19ScanCancelImmediatelyStopsPrefetchQueueWithoutDiskWrite(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	root := t.TempDir()
	store := trackTestStore(t, &localStore{root: root})
	timelineEntered := make(chan struct{}, 2)
	timelineCanceled := make(chan struct{}, 2)
	slowPlayerRelease := make(chan struct{})
	scanDone := make(chan struct{})
	var scanStarted atomic.Bool
	t.Cleanup(func() {
		close(slowPlayerRelease)
		if scanStarted.Load() {
			<-scanDone
		}
	})

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(
				championTopPlayer{Name: "FastOne", Tagline: "KR1"},
				championTopPlayer{Name: "SlowTwo", Tagline: "KR1"},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			if strings.Contains(r.URL.Path, "SlowTwo") {
				// 故意阻塞但不响应 r.Context()，验证 scanSpecialistRunes 尚未返回时预取就必须立即停止。
				<-slowPlayerRelease
				return nil, context.Canceled
			}
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			return specialistTestResponse(r, 200, `["KR_601"]`)
		case strings.Contains(r.URL.Path, "/matches/KR_601/timeline"):
			select {
			case timelineEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case timelineCanceled <- struct{}{}:
			default:
			}
			return nil, r.Context().Err()
		case strings.Contains(r.URL.Path, "/matches/KR_601"):
			return specialistTestResponse(r, 200, t19MatchBody("KR_601", "fast-one", 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)

	scanCtx, cancelScan := context.WithCancel(context.Background())
	scanStarted.Store(true)
	go func() {
		_, _ = p.loadSpecialistRunes(scanCtx, 64, "leesin", "李青", "mid")
		close(scanDone)
	}()

	select {
	case <-timelineEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("prefetch timeline did not start during scan")
	}
	// 在 SlowTwo 尚未结束、scanSpecialistRunes 尚未返回时取消扫描 ctx：预取必须立刻响应取消！
	cancelScan()
	select {
	case <-timelineCanceled:
	case <-time.After(time.Second):
		t.Fatal("prefetch queue did not immediately cancel when scan ctx was canceled")
	}

	r333WaitPrefetches(t, p)
	p.specialistMu.Lock()
	sc := p.starterCache
	p.specialistMu.Unlock()
	if sc != nil {
		r274Flush(t, sc)
	}
	r274Flush(t, p.champions.cache)

	entries, err := os.ReadDir(filepath.Join(root, "rune-starters"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".bin") || strings.HasSuffix(entry.Name(), ".json") {
			t.Fatalf("unexpected persisted starter file after scan cancel: %s", entry.Name())
		}
	}
}

func TestR332T19ReadyRowsAttachedEvenWhenThirdRowTimelineIsSlow(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	slowThirdRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseThird := func() { releaseOnce.Do(func() { close(slowThirdRelease) }) }
	t.Cleanup(releaseThird)

	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, 200, specialistLeaderboardBody(championTopPlayer{Name: "FastOne", Tagline: "KR1"}))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, 200, `{"puuid":"fast-one"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			return specialistTestResponse(r, 200, `["KR_701","KR_702","KR_703"]`)
		case strings.Contains(r.URL.Path, "/matches/KR_703/timeline"):
			select {
			case <-slowThirdRelease:
				return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, 200, t19TimelineWithSkillOrder)
		case strings.Contains(r.URL.Path, "/matches/KR_"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			return specialistTestResponse(r, 200, t19MatchBody(id, "fast-one", 64))
		default:
			return specialistTestResponse(r, 404, `{}`)
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	t.Cleanup(func() {
		p.closeSpecialistState()
		releaseThird()
		r333WaitPrefetches(t, p)
		p.closeSpecialistState()
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	runes, outcome := p.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	if outcome != specialistOutcomeSuccess || len(runes) != 3 {
		t.Fatalf("outcome=%s len=%d", outcome, len(runes))
	}
	// 等待前两条就绪后，attachReadySpecialistStarters 应直接附上已就绪的前两条，不被慢的第 3 条阻塞。
	r281WaitUntil(t, "first two rows starter cache ready", func() bool {
		probe := cloneSpecialistRunes(runes)
		p.attachReadySpecialistStarters(probe)
		return len(probe[0].StarterItemIDs) == 2 && len(probe[1].StarterItemIDs) == 2
	})
	probe := cloneSpecialistRunes(runes)
	p.attachReadySpecialistStarters(probe)
	if !reflect.DeepEqual(probe[0].StarterItemIDs, []int64{1055, 2003}) ||
		!reflect.DeepEqual(probe[1].StarterItemIDs, []int64{1055, 2003}) ||
		len(probe[2].StarterItemIDs) != 0 {
		t.Fatalf("ready rows should attach independently of slow third row: %+v", probe)
	}
}

// r333WaitPrefetches 等后台预取全部收尾后关闭绝活哥落盘状态，才允许刷盘和删临时目录，避免清理时仍有写入。
func r333WaitPrefetches(t *testing.T, p *riotProvider) {
	t.Helper()
	p.specialistMu.Lock()
	var pending []chan struct{}
	for _, state := range p.starterPrefetches {
		if !state.done && state.ready != nil {
			pending = append(pending, state.ready)
		}
	}
	p.specialistMu.Unlock()
	for _, ready := range pending {
		<-ready
	}
	p.closeSpecialistState()
}
