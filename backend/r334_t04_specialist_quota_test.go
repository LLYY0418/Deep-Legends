package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const r334TestTimeline = `{"info":{"frames":[{"events":[` +
	`{"type":"ITEM_PURCHASED","participantId":1,"timestamp":10000,"itemId":1056},` +
	`{"type":"ITEM_PURCHASED","participantId":1,"timestamp":12000,"itemId":2003},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"timestamp":15000,"skillSlot":1,"levelUpType":"NORMAL"},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"timestamp":65000,"skillSlot":2,"levelUpType":"NORMAL"},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"timestamp":125000,"skillSlot":3,"levelUpType":"NORMAL"},` +
	`{"type":"SKILL_LEVEL_UP","participantId":1,"timestamp":185000,"skillSlot":1,"levelUpType":"NORMAL"}` +
	`]}]}}`

// fakeQuotaRiotTransport 模拟 Riot 120s（或测试缩短窗口）100 次限流的本地假服务，不访问真实外网。
type fakeQuotaRiotTransport struct {
	mu           sync.Mutex
	limit        int
	window       time.Duration
	timestamps   []time.Time
	totalCalls   atomic.Int64
	timelineHits atomic.Int64
	detailHits   atomic.Int64
	matchChamps  map[string]int64
	matchOwners  map[string]string
	boards       map[string][]championTopPlayer
	playerGames  map[string][]string
	onRequest    func(r *http.Request) (*http.Response, error)
}

func newFakeQuotaRiotTransport(limit int, window time.Duration) *fakeQuotaRiotTransport {
	return &fakeQuotaRiotTransport{
		limit:       limit,
		window:      window,
		matchChamps: make(map[string]int64),
		matchOwners: make(map[string]string),
		boards:      make(map[string][]championTopPlayer),
		playerGames: make(map[string][]string),
	}
}

func (f *fakeQuotaRiotTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.onRequest != nil {
		if resp, err := f.onRequest(r); resp != nil || err != nil {
			return resp, err
		}
	}
	if r.URL.Host == opggPageHost {
		lowerPath := strings.ToLower(r.URL.Path)
		f.mu.Lock()
		var players []championTopPlayer
		for slug, list := range f.boards {
			if strings.Contains(lowerPath, strings.ToLower(slug)) {
				players = append([]championTopPlayer(nil), list...)
				break
			}
		}
		f.mu.Unlock()
		return specialistTestResponse(r, 200, specialistLeaderboardBody(players...))
	}

	// Riot 请求计入滑窗额度。
	now := time.Now()
	f.mu.Lock()
	cutoff := now.Add(-f.window)
	kept := f.timestamps[:0]
	for _, ts := range f.timestamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	f.timestamps = kept
	used := len(f.timestamps)
	if used >= f.limit {
		retrySec := max(1, int(f.timestamps[0].Add(f.window).Sub(now).Seconds()+0.999))
		f.mu.Unlock()
		resp, _ := specialistTestResponse(r, 429, `{"status":{"status_code":429}}`)
		resp.Header.Set("Retry-After", strconv.Itoa(retrySec))
		resp.Header.Set("X-App-Rate-Limit", fmt.Sprintf("%d:%d", f.limit, int(f.window.Seconds())))
		resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:%d", f.limit, int(f.window.Seconds())))
		return resp, nil
	}
	f.timestamps = append(f.timestamps, now)
	used = len(f.timestamps)
	f.mu.Unlock()
	f.totalCalls.Add(1)

	addRateHeaders := func(resp *http.Response) *http.Response {
		sec := max(1, int(f.window.Seconds()))
		resp.Header.Set("X-App-Rate-Limit", fmt.Sprintf("%d:%d", f.limit, sec))
		resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:%d", used, sec))
		return resp
	}

	switch {
	case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		name := parts[len(parts)-2]
		resp, err := specialistTestResponse(r, 200, fmt.Sprintf(`{"puuid":"puuid-%s","gameName":%q,"tagLine":"KR1"}`, name, name))
		return addRateHeaders(resp), err
	case strings.HasSuffix(r.URL.Path, "/ids"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		puuid := parts[len(parts)-2]
		f.mu.Lock()
		ids := append([]string(nil), f.playerGames[puuid]...)
		f.mu.Unlock()
		raw, _ := json.Marshal(ids)
		resp, err := specialistTestResponse(r, 200, string(raw))
		return addRateHeaders(resp), err
	case strings.HasSuffix(r.URL.Path, "/timeline"):
		f.timelineHits.Add(1)
		resp, err := specialistTestResponse(r, 200, r334TestTimeline)
		return addRateHeaders(resp), err
	case strings.Contains(r.URL.Path, "/matches/KR_"):
		f.detailHits.Add(1)
		matchID := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.mu.Lock()
		champID := f.matchChamps[matchID]
		puuid := f.matchOwners[matchID]
		f.mu.Unlock()
		if puuid == "" {
			puuid = "puuid-P0"
		}
		body := strings.Replace(specialistMatchBody(matchID, puuid, champID, "complete", true), `"puuid":"`+puuid+`"`, `"participantId":1,"puuid":"`+puuid+`"`, 1)
		resp, err := specialistTestResponse(r, 200, body)
		return addRateHeaders(resp), err
	default:
		resp, err := specialistTestResponse(r, 404, `{}`)
		return addRateHeaders(resp), err
	}
}

func r334SpecialistApp(t *testing.T, rt http.RoundTripper) (*app, *riotProvider) {
	t.Helper()
	t.Setenv("RIOT_API_KEY", "fixture-only")
	p := specialistTestProvider(rt)
	a := r175App(t)
	a.riot = p
	p.champions.diag = a.recordDiagnostic
	a.champions = p.champions
	return a, p
}

// 验收项 1：假 Riot（100 次 / 120 秒）连续切 4 个英雄，每个英雄当前选手可见行都有加点且窗口内 <=100 次，且产出 specialist_quota_summary。
func TestR334T04FourChampionsSwitchQuotaAndSkillOrder(t *testing.T) {
	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	champions := []struct {
		id   int64
		slug string
		name string
	}{
		{112, "viktor", "维克托"},
		{523, "aphelios", "厄斐琉斯"},
		{34, "anivia", "艾尼维亚"},
		{105, "fizz", "菲兹"},
	}
	matchSeq := 1000
	for ci, ch := range champions {
		var board []championTopPlayer
		for pi := 0; pi < 3; pi++ {
			name := fmt.Sprintf("Champ%dP%d", ci, pi)
			board = append(board, championTopPlayer{Name: name, Tagline: "KR1", Tier: "CHALLENGER 1", LP: "900 LP", Games: "120", WinRate: 62})
			var ids []string
			// 每位选手 10 场：第 0、2、4 场为目标英雄，其余为其他英雄。
			for gi := 0; gi < 10; gi++ {
				matchSeq++
				mid := fmt.Sprintf("KR_%d", matchSeq)
				ids = append(ids, mid)
				rt.matchOwners[mid] = "puuid-" + name
				if gi == 0 || gi == 2 || gi == 4 {
					rt.matchChamps[mid] = ch.id
				} else {
					rt.matchChamps[mid] = 999
				}
			}
			rt.playerGames["puuid-"+name] = ids
		}
		rt.boards[ch.slug] = board
	}

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	for _, ch := range champions {
		p.champions.championMeta[int(ch.id)] = championMetadata{ID: int(ch.id), Slug: ch.slug, NameZH: ch.name}
	}
	p.champions.mu.Unlock()

	for _, ch := range champions {
		// 先模拟前端 progressive=1 请求：名单一到即返回 3 位选手。
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&player=0", ch.id), nil)
		a.handleGameplaySpecialistRunes(rec, req)
		if rec.Code != 200 {
			t.Fatalf("champion %d progressive status=%d body=%s", ch.id, rec.Code, rec.Body.String())
		}
		var firstResp struct {
			Players     []specialistPlayerView       `json:"players"`
			Runes       []gameplayRecommendationRune `json:"runes"`
			Pending     bool                         `json:"pending"`
			WaitSeconds int                          `json:"waitSeconds"`
			Reason      string                       `json:"reason"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &firstResp); err != nil {
			t.Fatalf("champion %d decode failed: %v", ch.id, err)
		}
		if len(firstResp.Players) != 3 {
			t.Fatalf("champion %d expected 3 players, got %d", ch.id, len(firstResp.Players))
		}
		if firstResp.Reason != "" {
			t.Fatalf("champion %d unexpected initial reason=%q", ch.id, firstResp.Reason)
		}

		// 再请求 complete=1 等待当前选手完成。
		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest("GET", fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=0", ch.id), nil)
		a.handleGameplaySpecialistRunes(rec2, req2)
		if rec2.Code != 200 {
			t.Fatalf("champion %d complete status=%d", ch.id, rec2.Code)
		}
		var doneResp struct {
			Players []specialistPlayerView       `json:"players"`
			Runes   []gameplayRecommendationRune `json:"runes"`
			Pending bool                         `json:"pending"`
			Reason  string                       `json:"reason"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &doneResp); err != nil {
			t.Fatalf("champion %d complete decode failed: %v", ch.id, err)
		}
		if doneResp.Pending {
			t.Fatalf("champion %d expected pending=false after complete", ch.id)
		}
		var p0Rows []gameplayRecommendationRune
		for _, row := range doneResp.Runes {
			if row.PlayerIndex == 0 {
				p0Rows = append(p0Rows, row)
			}
		}
		if len(p0Rows) != 3 {
			t.Fatalf("champion %d expected 3 visible rows for player 0, got %d", ch.id, len(p0Rows))
		}
		for i, row := range p0Rows {
			if row.Build == nil || len(row.Build.SkillOrder) == 0 {
				t.Fatalf("champion %d row %d missing skillOrder", ch.id, i)
			}
		}
	}

	total := rt.totalCalls.Load()
	t.Logf("4-champion switch total Riot requests = %d (limit 100)", total)
	if total > 100 {
		t.Fatalf("expected <=100 Riot requests across 4 champions, got %d", total)
	}

	summaries := r175Events(t, a, "specialist_quota_summary")
	if len(summaries) < 4 {
		t.Fatalf("expected at least 4 specialist_quota_summary events, got %d", len(summaries))
	}
	for _, ev := range summaries {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), "Champ0P") || strings.Contains(string(raw), "KR1") {
			t.Fatalf("specialist_quota_summary leaked player name: %s", string(raw))
		}
		for _, field := range []string{"champion_id", "requests_used", "quota_remaining", "first_skill_ms", "wait_quota_ms"} {
			if _, ok := ev[field]; !ok {
				t.Fatalf("specialist_quota_summary missing field %q: %v", field, ev)
			}
		}
	}
}

// 验收项 2：额度用满时开新英雄不出现 timeout 类原因，中转不达标时不盲走中转，恢复后 2 秒内自动有结果。
func TestR334T04QuotaExhaustedWaitAndAutoResume(t *testing.T) {
	rt := newFakeQuotaRiotTransport(100, 1*time.Second)
	rt.boards["milio"] = []championTopPlayer{
		{Name: "MilioOne", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "80", WinRate: 60},
	}
	rt.playerGames["puuid-MilioOne"] = []string{"KR_2001", "KR_2002"}
	rt.matchOwners["KR_2001"] = "puuid-MilioOne"
	rt.matchOwners["KR_2002"] = "puuid-MilioOne"
	rt.matchChamps["KR_2001"] = 902
	rt.matchChamps["KR_2002"] = 902

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	p.champions.championMeta[902] = championMetadata{ID: 902, Slug: "milio", NameZH: "米利欧"}
	p.champions.mu.Unlock()

	// 模拟中转中位响应 2.2s（超过 1.5s 阈值），确认不会走中转。
	riotRelays.mu.Lock()
	origSummaries := riotRelays.entrySummaries
	riotRelays.entrySummaries = map[string]*riotRelayRequestSummary{
		"A": {TTFBMillis: []float64{2000, 2200, 2500}},
	}
	riotRelays.mu.Unlock()
	t.Cleanup(func() {
		riotRelays.mu.Lock()
		riotRelays.entrySummaries = origSummaries
		riotRelays.mu.Unlock()
	})
	if riotRelayMedianFastEnough() {
		t.Fatal("expected slow relay (2.2s median) to be rejected")
	}

	// 预填本地 120s 窗口已满，0.6 秒后恢复。
	now := time.Now()
	p.limitMu.Lock()
	p.rateHosts = map[string]*riotHostRate{
		p.clusterHost(): {
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					2 * time.Second: {limit: 100, used: 100, reset: now.Add(600 * time.Millisecond)},
				},
			},
			appFromHeaders: true,
		},
	}
	p.limitMu.Unlock()

	// 额度满时打开新英雄：应进入 waiting、返回 waitSeconds>0，且不出现 upstream-timeout。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=902&position=mid&progressive=1&complete=1&player=0", nil)
	a.handleGameplaySpecialistRunes(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var waitResp struct {
		Players     []specialistPlayerView `json:"players"`
		Pending     bool                   `json:"pending"`
		WaitSeconds int                    `json:"waitSeconds"`
		Reason      string                 `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &waitResp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if strings.Contains(waitResp.Reason, "timeout") {
		t.Fatalf("quota exhaustion must never report timeout, got reason=%q", waitResp.Reason)
	}
	if !waitResp.Pending || waitResp.WaitSeconds <= 0 {
		t.Fatalf("expected pending=true and waitSeconds>0, got %+v", waitResp)
	}
	if len(waitResp.Players) != 1 || waitResp.Players[0].State != specialistPlayerStateWaiting {
		t.Fatalf("expected player 0 waiting, got %+v", waitResp.Players)
	}

	// 不手动点重试，恢复后 2 秒内自动续扫并出现带加点的结果。
	deadline := time.Now().Add(2 * time.Second)
	var ready bool
	for time.Now().Before(deadline) {
		r2 := httptest.NewRecorder()
		q2 := httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=902&position=mid&progressive=1&player=0", nil)
		a.handleGameplaySpecialistRunes(r2, q2)
		var poll struct {
			Players []specialistPlayerView       `json:"players"`
			Runes   []gameplayRecommendationRune `json:"runes"`
			Pending bool                         `json:"pending"`
		}
		if json.Unmarshal(r2.Body.Bytes(), &poll) == nil && !poll.Pending && len(poll.Runes) >= 2 && poll.Runes[0].Build != nil && len(poll.Runes[0].Build.SkillOrder) > 0 {
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("expected specialist scan to auto-resume within 2s after quota reset")
	}

	// 验证中转样本足够且中位 < 1.5s 时放行；样本不足 (<3) 时拒绝。
	riotRelays.mu.Lock()
	riotRelays.entrySummaries = map[string]*riotRelayRequestSummary{
		"A": {TTFBMillis: []float64{400, 500}},
	}
	riotRelays.mu.Unlock()
	if riotRelayMedianFastEnough() {
		t.Fatal("expected <3 samples to be rejected")
	}
	riotRelays.mu.Lock()
	riotRelays.entrySummaries = map[string]*riotRelayRequestSummary{
		"A": {TTFBMillis: []float64{400, 800, 1200}},
	}
	riotRelays.mu.Unlock()
	if !riotRelayMedianFastEnough() {
		t.Fatal("expected fast relay (800ms median, 3 samples) to be allowed")
	}
}

// 验收项 3：retry=1 跳过失败缓存真正重新请求且并发合并；rune-starters retry:true 跳过冷却且限流 reason 为 rate-limited。
func TestR334T04RetrySkipsNegativeCacheAndCoalesces(t *testing.T) {
	var failAccount atomic.Bool
	failAccount.Store(true)
	var accountCalls atomic.Int32
	gate := make(chan struct{})
	var gateOnce sync.Once

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["ahri"] = []championTopPlayer{
		{Name: "AhriMain", Tagline: "KR1", Tier: "MASTER 1", LP: "400 LP", Games: "50", WinRate: 58},
	}
	rt.playerGames["puuid-AhriMain"] = []string{"KR_3001"}
	rt.matchOwners["KR_3001"] = "puuid-AhriMain"
	rt.matchChamps["KR_3001"] = 103
	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/accounts/by-riot-id/") {
			n := accountCalls.Add(1)
			if failAccount.Load() {
				return specialistTestResponse(r, 500, `{}`)
			}
			if n == 2 {
				<-gate
			}
		}
		return nil, nil
	}

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	p.champions.championMeta[103] = championMetadata{ID: 103, Slug: "ahri", NameZH: "阿狸"}
	p.champions.mu.Unlock()

	// 第 1 次请求失败。
	rec1 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec1, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=103&position=mid&progressive=1&complete=1&player=0", nil))
	if accountCalls.Load() != 1 {
		t.Fatalf("expected 1 account call, got %d", accountCalls.Load())
	}

	// 不带 retry=1 命中失败缓存，不再请求上游。
	recCached := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recCached, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=103&position=mid&progressive=1&complete=1&player=0", nil))
	if accountCalls.Load() != 1 {
		t.Fatalf("non-retry should hit negative cache, calls=%d", accountCalls.Load())
	}

	// 上游恢复后，3 个并发 retry=1 必须跳过失败缓存且合并成 1 次上游请求。
	failAccount.Store(false)
	var wg sync.WaitGroup
	var resultsMu sync.Mutex
	results := make([]int, 3)
	for i := 0; i < 3; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(rec, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=103&position=mid&progressive=1&complete=1&player=0&retry=1", nil))
			var body struct {
				Runes []gameplayRecommendationRune `json:"runes"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			resultsMu.Lock()
			results[i] = len(body.Runes)
			resultsMu.Unlock()
		}()
	}
	r281WaitUntil(t, "retry account call entered", func() bool { return accountCalls.Load() == 2 })
	time.Sleep(40 * time.Millisecond)
	gateOnce.Do(func() { close(gate) })
	wg.Wait()

	if accountCalls.Load() != 2 {
		t.Fatalf("3 concurrent retries must coalesce into 1 upstream call, total calls=%d", accountCalls.Load())
	}
	for i, n := range results {
		if n != 1 {
			t.Fatalf("concurrent retry %d expected 1 rune row, got %d", i, n)
		}
	}

	// 测试 POST /api/gameplay/rune-starters 的 retry:true 跳过失败冷却与 rate-limited 原因。
	p.specialistMu.Lock()
	if p.starterFailures == nil {
		p.starterFailures = map[string]starterFailureRecord{}
	}
	p.starterFailures["KR_3001"] = starterFailureRecord{at: time.Now(), count: 2, reason: "upstream"}
	sc := p.starterCache
	p.specialistMu.Unlock()
	if sc != nil {
		sc.invalidate(runeStarterCacheKey("KR_3001"))
	}

	rowKey := "specialist-0"
	playedAt := p.specialistTargets[specialistRuneKey(103, "mid")].snapshotAllRunes()[0].PlayedAt
	payload, _ := json.Marshal(map[string]any{
		"source":     "specialist",
		"championId": 103,
		"position":   "mid",
		"retry":      true,
		"rows":       []map[string]any{{"key": rowKey, "playedAt": playedAt}},
	})
	recStarter := httptest.NewRecorder()
	a.handleGameplayRuneStarters(recStarter, httptest.NewRequest("POST", "/api/gameplay/rune-starters", bytes.NewReader(payload)))
	if recStarter.Code != 200 {
		t.Fatalf("starter retry status=%d body=%s", recStarter.Code, recStarter.Body.String())
	}
	var starterResp struct {
		Starters []runeStarterRow       `json:"starters"`
		Failed   []runeStarterFailedRow `json:"failed"`
	}
	if err := json.Unmarshal(recStarter.Body.Bytes(), &starterResp); err != nil || len(starterResp.Starters) != 1 {
		t.Fatalf("starter retry expected 1 starter, got %s", recStarter.Body.String())
	}

	// 验证限流逐行失败返回 reason:"rate-limited"、retryable:true、retryAfterSeconds>0。
	p.specialistMu.Lock()
	sc = p.starterCache
	p.specialistMu.Unlock()
	if sc != nil {
		sc.invalidate(runeStarterCacheKey("KR_3001"))
	}
	p.limitMu.Lock()
	p.rateHosts = map[string]*riotHostRate{
		p.clusterHost(): {
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: 100, reset: time.Now().Add(25 * time.Second)},
				},
			},
			appFromHeaders: true,
		},
	}
	p.limitMu.Unlock()
	recRL := httptest.NewRecorder()
	a.handleGameplayRuneStarters(recRL, httptest.NewRequest("POST", "/api/gameplay/rune-starters", bytes.NewReader(payload)))
	var rlResp struct {
		Failed []runeStarterFailedRow `json:"failed"`
	}
	if err := json.Unmarshal(recRL.Body.Bytes(), &rlResp); err != nil || len(rlResp.Failed) != 1 {
		t.Fatalf("expected 1 rate-limited failed row, got %s", recRL.Body.String())
	}
	if rlResp.Failed[0].Reason != "rate-limited" || !rlResp.Failed[0].Retryable || rlResp.Failed[0].RetryAfterSeconds <= 0 {
		t.Fatalf("unexpected rate-limited failed row: %+v", rlResp.Failed[0])
	}
}

// 验收项 4：切到新英雄时，取消旧英雄尚未开始的请求。
func TestR334T04SwitchChampionCancelsPendingOfPrevious(t *testing.T) {
	firstDetailEntered := make(chan struct{})
	releaseFirstDetail := make(chan struct{})
	var firstOnce sync.Once
	var champADetails atomic.Int32

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["zed"] = []championTopPlayer{{Name: "ZedP0", Tagline: "KR1"}}
	rt.boards["yasuo"] = []championTopPlayer{{Name: "YasuoP0", Tagline: "KR1"}}
	rt.playerGames["puuid-ZedP0"] = []string{"KR_4001", "KR_4002", "KR_4003", "KR_4004"}
	rt.playerGames["puuid-YasuoP0"] = []string{"KR_4101"}
	for i := 1; i <= 4; i++ {
		mid := fmt.Sprintf("KR_400%d", i)
		rt.matchOwners[mid] = "puuid-ZedP0"
		rt.matchChamps[mid] = 999 // 都不命中，会继续扫下一场
	}
	rt.matchOwners["KR_4101"] = "puuid-YasuoP0"
	rt.matchChamps["KR_4101"] = 157
	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/matches/KR_400") && !strings.HasSuffix(r.URL.Path, "/timeline") {
			n := champADetails.Add(1)
			if n == 1 {
				firstOnce.Do(func() { close(firstDetailEntered) })
				<-releaseFirstDetail
			}
		}
		return nil, nil
	}

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	p.champions.championMeta[238] = championMetadata{ID: 238, Slug: "zed", NameZH: "劫"}
	p.champions.championMeta[157] = championMetadata{ID: 157, Slug: "yasuo", NameZH: "亚索"}
	p.champions.mu.Unlock()

	// 启动劫的扫描（progressive=1 立刻返回，后台正在扫描第 1 场对局）。
	recA := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recA, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&player=0", nil))
	select {
	case <-firstDetailEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Zed first match detail never started")
	}

	// 切换到亚索：应立刻取消劫的未开始请求。
	recB := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recB, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil))
	close(releaseFirstDetail)
	time.Sleep(100 * time.Millisecond)

	if got := champADetails.Load(); got != 1 {
		t.Fatalf("expected Zed pending details to be canceled after switching to Yasuo, got %d detail calls", got)
	}
}

// 验收项 5（P4-1）：对手段位各自从发出时独立计时，被取消/失败不带空段位缓存 6 小时并自动补取。
func TestR334T04OpponentRankIndependentTimeoutAndRetry(t *testing.T) {
	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["syndra"] = []championTopPlayer{{Name: "SyndraP0", Tagline: "KR1"}}
	rt.playerGames["puuid-SyndraP0"] = []string{"KR_5001"}
	rt.matchOwners["KR_5001"] = "puuid-SyndraP0"
	rt.matchChamps["KR_5001"] = 134

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	p.champions.championMeta[134] = championMetadata{ID: 134, Slug: "syndra", NameZH: "辛德拉"}
	p.champions.mu.Unlock()

	var rankCalls atomic.Int32
	p.opponentRankScore = func(ctx context.Context, puuid string) rankScoreEntry {
		// 确认每个段位请求自带独立的 5 秒级 deadline。
		dl, ok := ctx.Deadline()
		if !ok || time.Until(dl) < 3*time.Second {
			t.Errorf("opponent rank request missing fresh 5s deadline: ok=%v rem=%v", ok, time.Until(dl))
		}
		if rankCalls.Add(1) == 1 {
			// 第一次模拟取消/失败返回未知段位。
			return rankScoreEntry{known: false}
		}
		return rankScoreEntry{known: true, tier: "CHALLENGER", division: "I"}
	}

	rec := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=134&position=mid&progressive=1&complete=1&player=0", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}

	// 等待后台补取完成并填上对手段位，且 ranksPending 变为 false。
	r281WaitUntil(t, "opponent rank retried and filled", func() bool {
		rec2 := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=134&position=mid&progressive=1&player=0", nil))
		var resp struct {
			Runes        []gameplayRecommendationRune `json:"runes"`
			RanksPending bool                         `json:"ranksPending"`
		}
		if json.Unmarshal(rec2.Body.Bytes(), &resp) != nil || len(resp.Runes) == 0 {
			return false
		}
		return resp.Runes[0].OpponentTier == "CHALLENGER" && !resp.RanksPending
	})
	if rankCalls.Load() < 2 {
		t.Fatalf("expected opponent rank to be retried after initial failure, calls=%d", rankCalls.Load())
	}
}

// 验收项 6：puuid 存盘 7 天、对局小索引跳过非目标英雄、以及预留 10 次可见行加点额度。
func TestR334T04PUUIDSevenDayMatchIndexAndSkillReserve(t *testing.T) {
	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["orianna"] = []championTopPlayer{{Name: "OriP0", Tagline: "KR1"}}
	rt.boards["azir"] = []championTopPlayer{{Name: "OriP0", Tagline: "KR1"}}
	rt.playerGames["puuid-OriP0"] = []string{"KR_6001", "KR_6002"}
	rt.matchOwners["KR_6001"] = "puuid-OriP0"
	rt.matchOwners["KR_6002"] = "puuid-OriP0"
	rt.matchChamps["KR_6001"] = 61  // Orianna
	rt.matchChamps["KR_6002"] = 268 // Azir

	a, p := r334SpecialistApp(t, rt)
	p.identityDisk = newPublicBinaryCache(&localStore{root: t.TempDir()}, "riot-identities", 128, 4<<20)
	p.champions.mu.Lock()
	p.champions.championMeta[61] = championMetadata{ID: 61, Slug: "orianna", NameZH: "奥莉安娜"}
	p.champions.championMeta[268] = championMetadata{ID: 268, Slug: "azir", NameZH: "阿兹尔"}
	p.champions.mu.Unlock()

	rec1 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec1, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=61&position=mid&progressive=1&complete=1&player=0", nil))
	if rec1.Code != 200 {
		t.Fatalf("status=%d", rec1.Code)
	}

	// 验证 puuid 磁盘缓存 TTL 为 7 天（> 6 天）。
	r274Flush(t, p.identityDisk)
	diskKey := p.identityContextKey(riotPinnedIdentityContext(context.Background()), "account:orip0#kr1")
	entry, err := p.identityDisk.readDisk(diskKey)
	if err != nil {
		t.Fatalf("expected puuid persisted on disk: %v", err)
	}
	if ttl := entry.ExpiresAt.Sub(entry.FetchedAt); ttl < 6*24*time.Hour {
		t.Fatalf("expected 7-day puuid disk TTL, got %v", ttl)
	}

	// 验证对局小索引已记录两场对局。
	if idx0, ok := p.lookupSpecialistMatchIndex("KR_6001", "puuid-OriP0"); !ok || idx0.ChampionID != 61 {
		t.Fatalf("expected match index for KR_6001=61, got ok=%v %+v", ok, idx0)
	}
	if idx1, ok := p.lookupSpecialistMatchIndex("KR_6002", "puuid-OriP0"); !ok || idx1.ChampionID != 268 {
		t.Fatalf("expected match index for KR_6002=268, got ok=%v %+v", ok, idx1)
	}

	// 清空 matchCache / specialistRecent 后切到阿兹尔（268）：KR_OriP0_0 应被小索引直接跳过，不发 matchByID 请求。
	p.cacheMu.Lock()
	p.matchCache = map[string]*riotMatch{}
	p.cacheMu.Unlock()
	p.specialistMu.Lock()
	p.specialistRecent = map[string]specialistRecentSummaryCacheEntry{}
	p.specialistMu.Unlock()
	beforeDetails := rt.detailHits.Load()

	rec2 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec2, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=268&position=mid&progressive=1&complete=1&player=0", nil))
	if rec2.Code != 200 {
		t.Fatalf("azir status=%d", rec2.Code)
	}
	if delta := rt.detailHits.Load() - beforeDetails; delta != 1 {
		t.Fatalf("expected match index to skip KR_OriP0_0 and fetch only 1 detail, got %d", delta)
	}

	// 验证剩余额度 <= 10 时扫描不占用预留额度。
	p.limitMu.Lock()
	p.rateHosts = map[string]*riotHostRate{
		p.clusterHost(): {
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: 90, reset: time.Now().Add(30 * time.Second)},
				},
			},
			appFromHeaders: true,
		},
	}
	p.limitMu.Unlock()
	rt.boards["lux"] = []championTopPlayer{{Name: "LuxP0", Tagline: "KR1"}}
	p.champions.mu.Lock()
	p.champions.championMeta[99] = championMetadata{ID: 99, Slug: "lux", NameZH: "拉克丝"}
	p.champions.mu.Unlock()
	beforeTotal := rt.totalCalls.Load()
	rec3 := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(rec3, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=99&position=mid&progressive=1&complete=1&player=0", nil))
	if rt.totalCalls.Load() != beforeTotal {
		t.Fatalf("scan must not consume last 10 reserved quota, delta=%d", rt.totalCalls.Load()-beforeTotal)
	}
}
