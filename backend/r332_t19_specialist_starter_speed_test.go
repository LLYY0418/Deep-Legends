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
			timelineMu.Lock()
			timelineCalls[matchID]++
			timelineMu.Unlock()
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
		p.specialistMu.Lock()
		flight := p.specialistFlights[specialistRuneKey(64, "mid")]
		p.specialistMu.Unlock()
		if flight != nil {
			<-flight.done
		}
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
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Pending || len(resp.Runes) != 1 {
		t.Fatalf("expected 1 pending preview rune, got pending=%v len=%d", resp.Pending, len(resp.Runes))
	}
	// 首条响应必须在短时间内返回，不等其他选手(3s)和段位(5s)。
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("first partial took too long: %v", elapsed)
	}
	// 出门装与加点在同一次首条响应里一起出现。
	if !reflect.DeepEqual(resp.Runes[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("first partial missing starters: %+v", resp.Runes[0].StarterItemIDs)
	}
	if resp.Runes[0].Build == nil || !reflect.DeepEqual(resp.Runes[0].Build.SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("first partial missing skillOrder: %+v", resp.Runes[0].Build)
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
		releaseTimeline()
		stopBg()
		p.specialistMu.Lock()
		flight := p.specialistFlights[specialistRuneKey(64, "mid")]
		p.specialistMu.Unlock()
		if flight != nil {
			<-flight.done
		}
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
	// 超过 600ms 短等窗口就先返回首条符文，不卡死。
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("slow timeline blocked first partial too long: %v", elapsed)
	}
	var resp struct {
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Pending || len(resp.Runes) != 1 || !strings.HasPrefix(resp.Runes[0].Key, "specialist-preview-") {
		t.Fatalf("unexpected partial response: %+v", resp)
	}

	// 预览阶段发 /api/gameplay/rune-starters，复用在途 singleflight，释放时间线后立刻同时返回出门装与加点。
	reqBody, _ := json.Marshal(runeStarterRequest{
		Source:     "specialist",
		ChampionID: 64,
		Position:   "mid",
		Rows:       []runeStarterRowRequest{{Key: resp.Runes[0].Key, PlayedAt: resp.Runes[0].PlayedAt}},
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		a.handleGameplayRuneStarters(w, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
		done <- w
	}()
	time.Sleep(30 * time.Millisecond)
	releaseTimeline()
	w := <-done
	if w.Code != http.StatusOK {
		t.Fatalf("preview starters status=%d body=%s", w.Code, w.Body.String())
	}
	var starterResp struct {
		Starters []runeStarterRow `json:"starters"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &starterResp); err != nil {
		t.Fatal(err)
	}
	if len(starterResp.Starters) != 1 {
		t.Fatalf("preview starters len=%d, want 1: %s", len(starterResp.Starters), w.Body.String())
	}
	if !reflect.DeepEqual(starterResp.Starters[0].StarterItemIDs, []int64{1055, 2003}) ||
		!reflect.DeepEqual(starterResp.Starters[0].SkillOrder, []string{"Q", "W", "E", "R"}) {
		t.Fatalf("preview starter row mismatch: %+v", starterResp.Starters[0])
	}
	if timelineCalls.Load() != 1 {
		t.Fatalf("expected singleflight reuse with 1 timeline call, got %d", timelineCalls.Load())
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
	// 正式行返回不得被 5 秒段位补全阻塞。
	if elapsed > 1500*time.Millisecond {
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
	started := p.prefetchSpecialistStarters(ctx, rows)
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
	if retry != 60 || calls.Load() != 1 {
		t.Fatalf("429 backoff changed: retry=%d calls=%d resp=%s", retry, calls.Load(), fmt.Sprint(response))
	}
}
