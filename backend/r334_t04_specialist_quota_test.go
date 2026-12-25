package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	if r.URL.Host == opggMCPHost {
		// 公开 OP.GG MCP 榜单请求不消耗 Riot 额度；本测试桩模拟 HTML 榜单，返回 404 走 HTML 回退。
		return specialistTestResponse(r, http.StatusNotFound, `{}`)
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
	origRecent := append([]riotRelayLatencySample(nil), riotRelays.recentTTFB...)
	origOrigin := riotRelays.recentTTFBOrigin
	riotRelays.recentTTFB = nil
	riotRelays.recentTTFBOrigin = ""
	riotRelays.mu.Unlock()
	for _, d := range []time.Duration{2000 * time.Millisecond, 2200 * time.Millisecond, 2500 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	t.Cleanup(func() {
		riotRelays.mu.Lock()
		riotRelays.recentTTFB = origRecent
		riotRelays.recentTTFBOrigin = origOrigin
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
	riotRelays.recentTTFB = nil
	riotRelays.mu.Unlock()
	riotRelays.recordTTFB(400 * time.Millisecond)
	riotRelays.recordTTFB(500 * time.Millisecond)
	if riotRelayMedianFastEnough() {
		t.Fatal("expected <3 samples to be rejected")
	}
	riotRelays.recordTTFB(1200 * time.Millisecond)
	if !riotRelayMedianFastEnough() {
		t.Fatal("expected fast relay (500ms median, 3 samples) to be allowed")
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
	// 首批对局详情并发数为 specialistMatchConcurrency（3），用通道等待首批 3 条全部进入并阻塞。
	first_batch_entered := make(chan struct{}, specialistMatchConcurrency)
	release_first_batch := make(chan struct{})
	var release_once sync.Once
	release_batch := func() { release_once.Do(func() { close(release_first_batch) }) }
	var champ_a_details atomic.Int32
	var fourth_match_requested atomic.Bool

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
			if strings.HasSuffix(r.URL.Path, "/matches/KR_4004") {
				fourth_match_requested.Store(true)
			}
			n := champ_a_details.Add(1)
			if n <= specialistMatchConcurrency {
				first_batch_entered <- struct{}{}
				<-release_first_batch
			}
		}
		return nil, nil
	}

	a, p := r334SpecialistApp(t, rt)
	// 在测试结束或失败路径上确保释放首批阻塞，避免后台协程泄漏。
	t.Cleanup(release_batch)
	p.champions.mu.Lock()
	p.champions.championMeta[238] = championMetadata{ID: 238, Slug: "zed", NameZH: "劫"}
	p.champions.championMeta[157] = championMetadata{ID: 157, Slug: "yasuo", NameZH: "亚索"}
	p.champions.mu.Unlock()

	// 启动劫的扫描（progressive=1 立刻返回，后台并发扫描首批 3 场对局）。
	recA := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recA, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&player=0", nil))
	for i := 0; i < specialistMatchConcurrency; i++ {
		select {
		case <-first_batch_entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("Zed first batch match detail %d/%d never started", i+1, specialistMatchConcurrency)
		}
	}

	// 切换到亚索：应立刻取消劫的未开始请求，切英雄完成后再释放首批阻塞。
	recB := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recB, httptest.NewRequest("GET", "/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil))
	release_batch()
	time.Sleep(100 * time.Millisecond)

	if got := champ_a_details.Load(); got != specialistMatchConcurrency {
		t.Fatalf("expected only Zed first batch (%d) details to be requested after switching to Yasuo, got %d", specialistMatchConcurrency, got)
	}
	if fourth_match_requested.Load() {
		t.Fatal("expected Zed 4th match detail KR_4004 never to be requested after switching to Yasuo")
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

// 返工新增测试 1：上游 429 在慢中转下不写 routeUntil、第二次请求不走中转也不打上游（本地限流拒绝）；快中转下走中转。
func TestR334T04Upstream429RelayGateAndLocalCooldown(t *testing.T) {
	t.Run("slow_relay_blocks_429_fallback_and_second_call_hits_local_cooldown", func(t *testing.T) {
		r206RelayFixture(t)
		t.Setenv("DEEP_LEGENDS_RELAY_ENTRIES", "")
		riotEmbeddedKey = func() string { return "RGAPI-r334-429-slow-embedded" }
		for _, d := range []time.Duration{1800 * time.Millisecond, 2100 * time.Millisecond, 2400 * time.Millisecond} {
			riotRelays.recordTTFB(d)
		}

		var directCalls, relayCalls atomic.Int32
		cp := newChampionProvider()
		cp.client = &http.Client{Transport: r196RoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "relay.example" {
				relayCalls.Add(1)
				return r206RelayResponse(200, []byte(`{"puuid":"relay-puuid"}`)), nil
			}
			directCalls.Add(1)
			resp := r206RelayResponse(429, []byte(`{"status":{"status_code":429}}`))
			resp.Header.Set("Retry-After", "30")
			return resp, nil
		})}
		p := newRiotProvider(cp)

		// 第 1 次请求直连收到 429：中转不够快，不应写 routeUntil，也不走中转，返回 errThrottled。
		ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel1()
		var out map[string]any
		err1 := p.getLimited(withRiotQueueLimit(ctx1, 2*time.Second), p.clusterHost(), "/lol/match/v5/matches/KR_9991", nil, &out, riotResponseMax)
		if !errors.Is(err1, errThrottled) {
			t.Fatalf("first 429 expected errThrottled, got %v", err1)
		}
		if relayCalls.Load() != 0 || directCalls.Load() != 1 {
			t.Fatalf("first 429 calls direct=%d relay=%d, want 1/0", directCalls.Load(), relayCalls.Load())
		}
		riotUserKeys.mu.Lock()
		routeUntil := riotUserKeys.routeUntil
		riotUserKeys.mu.Unlock()
		if time.Now().Before(routeUntil) {
			t.Fatalf("slow relay 429 must not set sticky routeUntil: %v", routeUntil)
		}

		// 第 2 次请求在 retryAfter 内：既不走中转也不再打上游，直接在本地限流被拒并返回剩余秒数。
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel2()
		err2 := p.getLimited(withRiotQueueLimit(ctx2, 2*time.Second), p.clusterHost(), "/lol/match/v5/matches/KR_9992", nil, &out, riotResponseMax)
		if !errors.Is(err2, errThrottled) {
			t.Fatalf("second request within cooldown expected errThrottled, got %v", err2)
		}
		var statusErr *riotStatusError
		if !errors.As(err2, &statusErr) || statusErr.retryAfter <= 0 {
			t.Fatalf("second request expected positive retryAfter, got %v", err2)
		}
		if relayCalls.Load() != 0 || directCalls.Load() != 1 {
			t.Fatalf("second request must neither hit relay nor upstream: direct=%d relay=%d", directCalls.Load(), relayCalls.Load())
		}
	})

	t.Run("fast_relay_allows_429_fallback", func(t *testing.T) {
		r206RelayFixture(t)
		t.Setenv("DEEP_LEGENDS_RELAY_ENTRIES", "")
		riotEmbeddedKey = func() string { return "RGAPI-r334-429-fast-embedded" }
		for _, d := range []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond} {
			riotRelays.recordTTFB(d)
		}

		var directCalls, relayCalls atomic.Int32
		cp := newChampionProvider()
		cp.client = &http.Client{Transport: r196RoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "relay.example" {
				relayCalls.Add(1)
				return r206RelayResponse(200, []byte(`{"ok":true}`)), nil
			}
			directCalls.Add(1)
			resp := r206RelayResponse(429, []byte(`{"status":{"status_code":429}}`))
			resp.Header.Set("Retry-After", "30")
			return resp, nil
		})}
		p := newRiotProvider(cp)

		var out map[string]any
		err := p.getLimited(context.Background(), p.clusterHost(), "/lol/match/v5/matches/KR_9993", nil, &out, riotResponseMax)
		if err != nil {
			t.Fatalf("fast relay 429 fallback failed: %v", err)
		}
		if directCalls.Load() != 1 || relayCalls.Load() != 1 {
			t.Fatalf("expected 1 direct + 1 relay call, got direct=%d relay=%d", directCalls.Load(), relayCalls.Load())
		}
	})
}

// 返工新增测试 2：对局小索引真正写入磁盘白名单，刷盘后用全新 provider 读回命中。
func TestR334T04MatchIndexDiskPersistenceAcrossProviders(t *testing.T) {
	root := t.TempDir()
	store := trackTestStore(t, &localStore{root: root})

	cp1 := newChampionProvider()
	cp1.cache = newChampionDataCache(store)
	p1 := newRiotProvider(cp1)
	p1.storeSpecialistMatchIndex("KR_88001", "puuid-disk-test", 103, "middle")
	r274Flush(t, p1.specialistMatchIndexCache())

	// 新建完全独立的 provider（空内存缓存），指向同一磁盘根目录，应能从磁盘读回。
	cp2 := newChampionProvider()
	cp2.cache = newChampionDataCache(store)
	p2 := newRiotProvider(cp2)
	t.Cleanup(func() {
		r274Flush(t, p2.specialistMatchIndexCache())
		r274Flush(t, cp1.cache)
		r274Flush(t, cp2.cache)
	})
	entry, ok := p2.lookupSpecialistMatchIndex("KR_88001", "puuid-disk-test")
	if !ok || entry.ChampionID != 103 || entry.Position != "mid" {
		t.Fatalf("expected disk persisted match index (103/mid), got ok=%v entry=%+v", ok, entry)
	}
}

// 返工新增测试 3：后台预取窗口边界 59/60（启动阈值）与 69/70（停止阈值）。
func TestR334T04BackgroundPrefetchBoundaries59_60_69_70(t *testing.T) {
	setup := func(t *testing.T, initialUsed int) (*riotProvider, *fakeQuotaRiotTransport, *specialistTargetState) {
		t.Helper()
		rt := newFakeQuotaRiotTransport(100, 120*time.Second)
		rt.boards["lux"] = []championTopPlayer{
			{Name: "LuxP0", Tagline: "KR1"},
			{Name: "LuxP1", Tagline: "KR1"},
		}
		rt.playerGames["puuid-LuxP0"] = []string{"KR_7001"}
		rt.playerGames["puuid-LuxP1"] = []string{"KR_7002", "KR_7003"}
		rt.matchOwners["KR_7001"] = "puuid-LuxP0"
		rt.matchOwners["KR_7002"] = "puuid-LuxP1"
		rt.matchOwners["KR_7003"] = "puuid-LuxP1"
		rt.matchChamps["KR_7001"] = 99
		rt.matchChamps["KR_7002"] = 99
		rt.matchChamps["KR_7003"] = 99
		_, p := r334SpecialistApp(t, rt)
		p.limitMu.Lock()
		p.rateHosts = map[string]*riotHostRate{
			p.clusterHost(): {
				app: riotRateBucket{
					windows: map[time.Duration]*riotRateWindow{
						120 * time.Second: {limit: 100, used: initialUsed, reset: time.Now().Add(60 * time.Second)},
					},
				},
				appFromHeaders: true,
			},
		}
		p.limitMu.Unlock()
		target := p.getOrCreateSpecialistTarget(specialistRuneKey(99, "mid"), 99, "lux", "拉克丝", "mid")
		target.mu.Lock()
		target.boardLoaded = true
		target.boardExpires = time.Now().Add(time.Hour)
		target.players = []*specialistPlayerSlot{
			{meta: rt.boards["lux"][0], state: specialistPlayerStateReady, expiresAt: time.Now().Add(time.Hour)},
			{meta: rt.boards["lux"][1], state: specialistPlayerStateIdle},
		}
		target.mu.Unlock()
		return p, rt, target
	}

	// 边界 60：已用 == 60 时不启动后台预取。
	t.Run("used_60_does_not_start", func(t *testing.T) {
		p, rt, target := setup(t, 60)
		target.mu.Lock()
		p.maybeStartSpecialistBackgroundPrefetchLocked(target)
		running := target.bgRunning
		target.mu.Unlock()
		if running || rt.totalCalls.Load() != 0 {
			t.Fatalf("used=60 must not start bg prefetch: running=%v calls=%d", running, rt.totalCalls.Load())
		}
	})

	// 边界 59：已用 == 59 时启动后台预取并完成 player 1。
	t.Run("used_59_starts_and_finishes", func(t *testing.T) {
		p, _, target := setup(t, 59)
		target.mu.Lock()
		p.maybeStartSpecialistBackgroundPrefetchLocked(target)
		target.mu.Unlock()
		r281WaitUntil(t, "used=59 bg prefetch finishes player 1", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			return target.players[1].state == specialistPlayerStateReady
		})
	})

	// 边界 69/70：预取中在 69 允许发请求，达到 70 立即停下且未扫完选手恢复 idle。
	t.Run("stops_at_70_after_69", func(t *testing.T) {
		p, rt, target := setup(t, 59)
		// 仅允许 account 在 69 发出，随后窗口直接跳到 70，后续 matchIDs 应被 70 拦停。
		rt.onRequest = func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/accounts/by-riot-id/") {
				resp, err := specialistTestResponse(r, 200, `{"puuid":"puuid-LuxP1","gameName":"LuxP1","tagLine":"KR1"}`)
				resp.Header.Set("X-App-Rate-Limit", "100:120")
				resp.Header.Set("X-App-Rate-Limit-Count", "70:120")
				return resp, err
			}
			return nil, nil
		}
		// 先在 69 放行 1 次（account）。
		target.mu.Lock()
		p.maybeStartSpecialistBackgroundPrefetchLocked(target)
		target.mu.Unlock()
		r281WaitUntil(t, "bg prefetch stops cleanly at 70", func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			return !target.bgRunning && target.players[1].flight == nil
		})
		target.mu.Lock()
		state := target.players[1].state
		target.mu.Unlock()
		if state != specialistPlayerStateIdle {
			t.Fatalf("stopped bg prefetch at 70 should restore idle state, got %q", state)
		}
		if rt.detailHits.Load() != 0 {
			t.Fatalf("bg prefetch should not fetch match details after hitting 70, got %d", rt.detailHits.Load())
		}
	})
}

// 返工新增测试 4：后台预取扫描中途被前台并入提升为前台策略，即使窗口已超过 70 仍顺利完成。
func TestR334T04BackgroundScanPromotedToForegroundAbove70(t *testing.T) {
	accountEntered := make(chan struct{})
	releaseAccount := make(chan struct{})
	var enteredOnce sync.Once

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["katarina"] = []championTopPlayer{
		{Name: "KatP0", Tagline: "KR1"},
		{Name: "KatP1", Tagline: "KR1"},
	}
	rt.playerGames["puuid-KatP0"] = []string{"KR_7101"}
	rt.playerGames["puuid-KatP1"] = []string{"KR_7102"}
	rt.matchOwners["KR_7101"] = "puuid-KatP0"
	rt.matchOwners["KR_7102"] = "puuid-KatP1"
	rt.matchChamps["KR_7101"] = 55
	rt.matchChamps["KR_7102"] = 55

	a, p := r334SpecialistApp(t, rt)
	p.champions.mu.Lock()
	p.champions.championMeta[55] = championMetadata{ID: 55, Slug: "katarina", NameZH: "卡特琳娜"}
	p.champions.mu.Unlock()

	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/accounts/by-riot-id/KatP1/") {
			enteredOnce.Do(func() { close(accountEntered) })
			<-releaseAccount
		}
		return nil, nil
	}

	// 先完成 player 0，触发 player 1 后台预取。
	res0 := p.requestSpecialistRunesWithOptions(context.Background(), 55, "katarina", "卡特琳娜", "mid", specialistRunesRequestOptions{
		PlayerIndex: 0,
		Complete:    true,
	})
	if len(res0.Runes) != 1 {
		t.Fatalf("player 0 expected 1 row, got %d", len(res0.Runes))
	}

	// 等后台预取进入 player 1 的 account 请求并阻塞。
	select {
	case <-accountEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("background prefetch did not enter KatP1 account request")
	}

	// 将 120s 窗口已用拉高到 75（>=70，后台策略本应停止，但前台策略 <90 允许继续）。
	p.limitMu.Lock()
	p.rateHosts[p.clusterHost()].app.windows[120*time.Second].used = 75
	p.limitMu.Unlock()

	// 前台切到 player 1 并入这次扫描，将其原子提升为前台策略。
	fgDone := make(chan specialistRunesResult, 1)
	go func() {
		fgDone <- p.requestSpecialistRunesWithOptions(context.Background(), 55, "katarina", "卡特琳娜", "mid", specialistRunesRequestOptions{
			PlayerIndex: 1,
			Complete:    true,
		})
	}()
	target := p.specialistTargets[specialistRuneKey(55, "mid")]
	r281WaitUntil(t, "background flight promoted to foreground", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return target.players[1].flight != nil && !target.players[1].flight.background.Load()
	})

	// 放行 account 请求：即使窗口已用 75（>=70），被提升的前台扫描仍应完成并返回带加点的行！
	close(releaseAccount)
	fgRes := <-fgDone
	var p1Rows []gameplayRecommendationRune
	for _, row := range fgRes.Runes {
		if row.PlayerIndex == 1 {
			p1Rows = append(p1Rows, row)
		}
	}
	if len(p1Rows) != 1 || p1Rows[0].Build == nil || len(p1Rows[0].Build.SkillOrder) == 0 {
		t.Fatalf("promoted foreground scan should finish above 70 with skillOrder, got %+v", fgRes)
	}
	_ = a
}

// 返工新增测试 5：非 progressive 并发等待同一扫描时，首个调用方取消不影响第二个等待方。
func TestR334T04FirstSyncCallerCancelDoesNotCancelSecondWaiter(t *testing.T) {
	accountEntered := make(chan struct{})
	releaseAccount := make(chan struct{})
	var enteredOnce sync.Once

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["annie"] = []championTopPlayer{{Name: "AnnieP0", Tagline: "KR1"}}
	rt.playerGames["puuid-AnnieP0"] = []string{"KR_7201"}
	rt.matchOwners["KR_7201"] = "puuid-AnnieP0"
	rt.matchChamps["KR_7201"] = 1
	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/accounts/by-riot-id/") {
			enteredOnce.Do(func() { close(accountEntered) })
			<-releaseAccount
		}
		return nil, nil
	}

	_, p := r334SpecialistApp(t, rt)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	res1Ch := make(chan specialistOutcome, 1)
	go func() {
		_, outcome := p.specialistRunes(ctx1, 1, "annie", "安妮", "mid")
		res1Ch <- outcome
	}()
	select {
	case <-accountEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first caller did not reach account request")
	}

	res2Ch := make(chan []gameplayRecommendationRune, 1)
	go func() {
		runes, _ := p.specialistRunes(context.Background(), 1, "annie", "安妮", "mid")
		res2Ch <- runes
	}()

	// 精确等到两个同步等待者都挂到同一个 flight 上。
	r281WaitUntil(t, "both callers waiting on shared flight", func() bool {
		p.specialistMu.Lock()
		target := p.specialistTargets[specialistRuneKey(1, "mid")]
		p.specialistMu.Unlock()
		if target == nil {
			return false
		}
		target.mu.Lock()
		defer target.mu.Unlock()
		return len(target.players) > 0 && target.players[0].flight != nil && target.players[0].flight.waiters == 2
	})

	// 取消第一个调用方：共享扫描不得被取消，第二个调用方应正常拿到完整结果。
	cancel1()
	<-res1Ch
	close(releaseAccount)

	select {
	case runes2 := <-res2Ch:
		if len(runes2) != 1 || runes2[0].Build == nil || len(runes2[0].Build.SkillOrder) == 0 {
			t.Fatalf("second waiter should receive full result despite first caller cancel, got %+v", runes2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second waiter timed out after first caller canceled")
	}
}

// 返工新增测试 6：独立滚动 TTFB 窗口不受 10 分钟摘要清空影响，换中转地址清空，超过 10 分钟样本丢弃。
func TestR334T04RelayRollingTTFBWindowSurvivesSummaryClearAndResetsOnOriginSwitch(t *testing.T) {
	r206RelayFixture(t)
	now := time.Now()
	riotRelays.mu.Lock()
	riotRelays.now = func() time.Time { return now }
	riotRelays.active = "https://relay-a.example"
	riotRelays.recentTTFB = nil
	riotRelays.recentTTFBOrigin = ""
	riotRelays.mu.Unlock()

	for _, d := range []time.Duration{250 * time.Millisecond, 350 * time.Millisecond, 450 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	if !riotRelayMedianFastEnough() {
		t.Fatal("expected fast rolling window to pass")
	}

	// 模拟 10 分钟诊断汇总清空 entrySummaries：独立滚动窗口仍有效。
	riotRelays.mu.Lock()
	riotRelays.entrySummaries = nil
	riotRelays.mu.Unlock()
	if !riotRelayMedianFastEnough() {
		t.Fatal("rolling TTFB window must survive entrySummaries clear")
	}

	// 换中转地址：滚动窗口清空，样本不足应返回 false。
	riotRelays.succeeded("https://relay-b.example")
	if riotRelayMedianFastEnough() {
		t.Fatal("switching relay origin must clear rolling TTFB samples")
	}

	// 写入新地址样本，推进虚拟时钟超过 10 分钟后样本被丢弃。
	for _, d := range []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	if !riotRelayMedianFastEnough() {
		t.Fatal("expected new origin samples to pass")
	}
	now = now.Add(11 * time.Minute)
	if riotRelayMedianFastEnough() {
		t.Fatal("samples older than 10 minutes must be evicted")
	}

	// 验证 ensureForce 切换 s.config 时一并清空 recentTTFB 和 recentTTFBOrigin。
	for _, d := range []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	if !riotRelayMedianFastEnough() {
		t.Fatal("expected samples populated before config change")
	}
	riotRelayAddresses = []string{"https://relay-c.example"}
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = riotRelays.ensureForce(ctxCancel, &http.Client{}, nil, false)
	if riotRelayMedianFastEnough() {
		t.Fatal("ensureForce changing s.config must clear recentTTFB")
	}
}

// 返工 2 必测 1：80% 额度遥测提示时，账号请求（经 riotPinnedIdentityContext）仍走直连不打中转。
func TestR334T04Embedded80PercentHintStaysDirectForAccount(t *testing.T) {
	s, p, _ := r266Embedded(t)
	// 注入慢中转样本，确保即使 80% 触发 observeEmbeddedQuota 也不走中转。
	for _, d := range []time.Duration{2000 * time.Millisecond, 2200 * time.Millisecond, 2500 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	var directCalls, relayCalls atomic.Int32
	p.champions.client = &http.Client{Transport: r196RoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "relay.example" {
			relayCalls.Add(1)
			return r206RelayResponse(200, []byte(`{"puuid":"relay-puuid","gameName":"HintTest","tagLine":"KR1"}`)), nil
		}
		directCalls.Add(1)
		resp := r206RelayResponse(200, []byte(`{"puuid":"direct-puuid","gameName":"HintTest","tagLine":"KR1"}`))
		resp.Header.Set("X-App-Rate-Limit", "100:120")
		resp.Header.Set("X-App-Rate-Limit-Count", "82:120")
		return resp, nil
	})}
	// 模拟触发 80% 遥测提示写入 quotaWindowAt + 120s。
	p.observeEmbeddedQuota(http.Header{
		"X-App-Rate-Limit":       {"100:120"},
		"X-App-Rate-Limit-Count": {"82:120"},
	}, 200)
	s.mu.Lock()
	if s.routeUntil.IsZero() {
		s.mu.Unlock()
		t.Fatal("expected observeEmbeddedQuota to record 80% telemetry hint")
	}
	s.mu.Unlock()

	acct, err := p.accountByRiotID(context.Background(), "HintTest", "KR1")
	if err != nil {
		t.Fatalf("accountByRiotID failed: %v", err)
	}
	if acct.PUUID != "direct-puuid" || directCalls.Load() != 1 || relayCalls.Load() != 0 {
		t.Fatalf("80%% hint must stay direct: puuid=%s direct=%d relay=%d", acct.PUUID, directCalls.Load(), relayCalls.Load())
	}
}

// 返工 2 必测 2：429 冷却中途中转变慢后不再走中转、上游零请求（含 pinned 账号请求）。
func TestR334T04RateLimitCooldownStopsRelayWhenRelayTurnsSlow(t *testing.T) {
	_, p, _ := r266Embedded(t)
	for _, d := range []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}
	var directCalls, relayCalls atomic.Int32
	p.champions.client = &http.Client{Transport: r196RoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "relay.example" {
			relayCalls.Add(1)
			return r206RelayResponse(200, []byte(`{"ok":true}`)), nil
		}
		directCalls.Add(1)
		resp := r206RelayResponse(429, []byte(`{"status":{"status_code":429}}`))
		resp.Header.Set("Retry-After", "45")
		return resp, nil
	})}

	// 第 1 次：快中转下收到 429，进入 45s 真正 429 冷却并走中转成功。
	var out map[string]any
	if err := p.get(context.Background(), p.platformHost(), "/lol/status/v4/platform-data", nil, &out); err != nil {
		t.Fatalf("first fast-relay 429 fallback failed: %v", err)
	}
	if directCalls.Load() != 1 || relayCalls.Load() != 1 {
		t.Fatalf("first call expected 1 direct + 1 relay, got %d/%d", directCalls.Load(), relayCalls.Load())
	}

	// 冷却中途中转变慢（中位 >1.5s）。
	riotRelays.mu.Lock()
	riotRelays.recentTTFB = nil
	riotRelays.mu.Unlock()
	for _, d := range []time.Duration{1900 * time.Millisecond, 2100 * time.Millisecond, 2300 * time.Millisecond} {
		riotRelays.recordTTFB(d)
	}

	// 第 2 次普通请求：本地直接返回 errThrottled（带剩余秒数），既不走中转也不打上游。
	err2 := p.get(context.Background(), p.platformHost(), "/lol/status/v4/platform-data", nil, &out)
	if !errors.Is(err2, errThrottled) {
		t.Fatalf("expected errThrottled after relay turned slow, got %v", err2)
	}
	var statusErr *riotStatusError
	if !errors.As(err2, &statusErr) || statusErr.retryAfter <= 0 {
		t.Fatalf("expected positive retryAfter, got %v", err2)
	}
	// 第 3 次 pinned 账号请求：同样本地拒绝，不绕过去直连打上游。
	_, err3 := p.accountByRiotID(context.Background(), "CooldownUser", "KR1")
	if !errors.Is(err3, errThrottled) {
		t.Fatalf("pinned account during 429 cooldown with slow relay expected errThrottled, got %v", err3)
	}
	if directCalls.Load() != 1 || relayCalls.Load() != 1 {
		t.Fatalf("slow relay during 429 cooldown must send zero new upstream/relay requests: direct=%d relay=%d", directCalls.Load(), relayCalls.Load())
	}
}

// 返工 2 必测 3：网络故障冷却仍照旧走中转（即使中转慢也不误判为额度问题）。
func TestR334T04NetworkFailureCooldownStillUsesRelay(t *testing.T) {
	s, p, _ := r266Embedded(t)
	// 故意不放快样本（中转未达 <1.5s 门槛），验证网络故障冷却仍走中转。
	riotRelays.mu.Lock()
	riotRelays.recentTTFB = nil
	riotRelays.mu.Unlock()

	s.mu.Lock()
	s.networkFailures = 3
	setEmbeddedRouteCooldownLocked(s, time.Now().Add(5*time.Minute), riotRouteReasonNetwork)
	s.mu.Unlock()

	var directCalls, relayCalls atomic.Int32
	p.champions.client = &http.Client{Transport: r196RoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "relay.example" {
			relayCalls.Add(1)
			return r206RelayResponse(200, []byte(`{"ok":true}`)), nil
		}
		directCalls.Add(1)
		return r206RelayResponse(500, []byte(`{}`)), nil
	})}

	var out map[string]any
	if err := p.get(context.Background(), p.platformHost(), "/lol/status/v4/platform-data", nil, &out); err != nil {
		t.Fatalf("network failure cooldown should still use relay: %v", err)
	}
	if directCalls.Load() != 0 || relayCalls.Load() != 1 {
		t.Fatalf("expected 0 direct + 1 relay call, got %d/%d", directCalls.Load(), relayCalls.Load())
	}
}

// 返工 2 必测 4：用可控钩子卡在「循环退出后、defer 之前」时提升前台，能无缝衔接新一轮前台扫描拿到完整结果。
func TestR334T04PromoteBetweenLoopExitAndDeferGetsFullResult(t *testing.T) {
	hookHit := make(chan struct{})
	releaseHook := make(chan struct{})
	var hookOnce sync.Once

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["leblanc"] = []championTopPlayer{
		{Name: "LbP0", Tagline: "KR1"},
		{Name: "LbP1", Tagline: "KR1"},
	}
	rt.playerGames["puuid-LbP0"] = []string{"KR_7301"}
	rt.playerGames["puuid-LbP1"] = []string{"KR_7302"}
	rt.matchOwners["KR_7301"] = "puuid-LbP0"
	rt.matchOwners["KR_7302"] = "puuid-LbP1"
	rt.matchChamps["KR_7301"] = 7
	rt.matchChamps["KR_7302"] = 7

	_, p := r334SpecialistApp(t, rt)
	// 先把窗口已用设为 59（允许启动后台预取），并在 LbP1 account 响应头里拉到 70，使后台扫描在循环退出进入 defer。
	p.limitMu.Lock()
	p.rateHosts = map[string]*riotHostRate{
		p.clusterHost(): {
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: 59, reset: time.Now().Add(60 * time.Second)},
				},
			},
			appFromHeaders: true,
		},
	}
	p.limitMu.Unlock()

	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/accounts/by-riot-id/LbP1/") {
			resp, err := specialistTestResponse(r, 200, `{"puuid":"puuid-LbP1","gameName":"LbP1","tagLine":"KR1"}`)
			resp.Header.Set("X-App-Rate-Limit", "100:120")
			resp.Header.Set("X-App-Rate-Limit-Count", "70:120")
			return resp, err
		}
		return nil, nil
	}

	target := p.getOrCreateSpecialistTarget(specialistRuneKey(7, "mid"), 7, "leblanc", "乐芙兰", "mid")
	target.mu.Lock()
	target.boardLoaded = true
	target.boardExpires = time.Now().Add(time.Hour)
	target.players = []*specialistPlayerSlot{
		{meta: rt.boards["leblanc"][0], state: specialistPlayerStateReady, expiresAt: time.Now().Add(time.Hour)},
		{meta: rt.boards["leblanc"][1], state: specialistPlayerStateIdle},
	}
	target.mu.Unlock()

	// 卡在后台扫描循环退出后、defer 获取 target.mu 之前。
	p.specialistScanBeforeFinishHook = func() {
		hookOnce.Do(func() {
			close(hookHit)
			<-releaseHook
		})
	}

	target.mu.Lock()
	p.maybeStartSpecialistBackgroundPrefetchLocked(target)
	target.mu.Unlock()

	select {
	case <-hookHit:
	case <-time.After(2 * time.Second):
		t.Fatal("background scan did not reach before-finish hook")
	}

	// 此时后台扫描已因 70 退出循环，尚未进入 defer 持锁；前台并发并入并提升为前台策略。
	fgDone := make(chan specialistRunesResult, 1)
	go func() {
		fgDone <- p.requestSpecialistRunesWithOptions(context.Background(), 7, "leblanc", "乐芙兰", "mid", specialistRunesRequestOptions{
			PlayerIndex: 1,
			Complete:    true,
		})
	}()
	r281WaitUntil(t, "foreground promoted flight at before-finish window", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return target.players[1].flight != nil && !target.players[1].flight.background.Load() && target.players[1].flight.waiters == 1
	})

	// 放行 defer：不应落 idle 交空结果，而是无缝衔接到新一轮前台扫描并返回带加点的完整结果！
	close(releaseHook)
	select {
	case fgRes := <-fgDone:
		var p1Rows []gameplayRecommendationRune
		for _, row := range fgRes.Runes {
			if row.PlayerIndex == 1 {
				p1Rows = append(p1Rows, row)
			}
		}
		if len(p1Rows) != 1 || p1Rows[0].Build == nil || len(p1Rows[0].Build.SkillOrder) == 0 {
			t.Fatalf("expected full result after promotion before defer, got %+v", fgRes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("foreground waiter timed out waiting for promoted continuation")
	}
}

// 返工 2 必测 5：最后一个等待者取消后紧接着新请求（同步与 progressive）不并入 abandoned flight，能拿到完整结果。
func TestR334T04NewRequestRightAfterCancelGetsResult(t *testing.T) {
	accountEntered := make(chan struct{})
	releaseFinish := make(chan struct{})
	var enteredOnce sync.Once
	var finishOnce sync.Once
	var calls atomic.Int32

	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["talon"] = []championTopPlayer{{Name: "TalonP0", Tagline: "KR1"}}
	rt.playerGames["puuid-TalonP0"] = []string{"KR_7401"}
	rt.matchOwners["KR_7401"] = "puuid-TalonP0"
	rt.matchChamps["KR_7401"] = 91
	rt.onRequest = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/accounts/by-riot-id/") {
			if calls.Add(1) == 1 {
				enteredOnce.Do(func() { close(accountEntered) })
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
		}
		return nil, nil
	}

	_, p := r334SpecialistApp(t, rt)
	// 用 hook 故意延后第 1 轮被取消的 flight 清空 slot.flight，精准制造「已 abandoned 但尚未收尾」窗口。
	p.specialistScanBeforeFinishHook = func() {
		finishOnce.Do(func() {
			<-releaseFinish
		})
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() {
		_, _ = p.specialistRunes(ctx1, 91, "talon", "泰隆", "mid")
		close(done1)
	}()
	select {
	case <-accountEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first caller never entered account request")
	}

	// 取消第 1 个调用方：flight 被标为 abandoned 并取消，但被 releaseFinish 拦在 defer 前。
	cancel1()
	target := p.specialistTargets[specialistRuneKey(91, "mid")]
	r281WaitUntil(t, "first flight marked abandoned", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return len(target.players) > 0 && target.players[0].flight != nil && target.players[0].flight.abandoned
	})

	// 紧接着发新请求（此时 slot.flight 仍非空且 abandoned=true）：不并入，等待旧 flight done 后开新一轮并拿到结果！
	done2 := make(chan []gameplayRecommendationRune, 1)
	go func() {
		runes, _ := p.specialistRunes(context.Background(), 91, "talon", "泰隆", "mid")
		done2 <- runes
	}()
	// 放行旧 flight 的 defer 收尾。
	close(releaseFinish)
	<-done1

	select {
	case runes2 := <-done2:
		if len(runes2) != 1 || runes2[0].Build == nil || len(runes2[0].Build.SkillOrder) == 0 {
			t.Fatalf("new request right after cancel expected full result, got %+v", runes2)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new request right after cancel timed out")
	}
}

// 返工 2 必测 6：closeSpecialistState 置位关闭标志后，新请求与已到点的自动续扫都不发请求。
func TestR334T04CloseSpecialistStateBlocksNewAndAutoResume(t *testing.T) {
	rt := newFakeQuotaRiotTransport(100, 120*time.Second)
	rt.boards["veigar"] = []championTopPlayer{{Name: "VeigarP0", Tagline: "KR1"}}
	rt.playerGames["puuid-VeigarP0"] = []string{"KR_7501"}
	rt.matchOwners["KR_7501"] = "puuid-VeigarP0"
	rt.matchChamps["KR_7501"] = 45

	_, p := r334SpecialistApp(t, rt)
	target := p.getOrCreateSpecialistTarget(specialistRuneKey(45, "mid"), 45, "veigar", "维迦", "mid")
	target.mu.Lock()
	target.boardLoaded = true
	target.boardExpires = time.Now().Add(time.Hour)
	target.players = []*specialistPlayerSlot{
		{meta: rt.boards["veigar"][0], state: specialistPlayerStateWaiting, waitUntil: time.Now().Add(50 * time.Millisecond)},
	}
	p.scheduleSpecialistAutoResumeLocked(target, time.Now().Add(50*time.Millisecond))
	target.mu.Unlock()

	// 立即关闭绝活哥状态。
	p.closeSpecialistState()
	if p.isSpecialistTargetActive(target.key) {
		t.Fatal("isSpecialistTargetActive must return false after closeSpecialistState")
	}

	// 关闭后新请求直接返回空结果，不发起任何上游请求。
	res := p.requestSpecialistRunesWithOptions(context.Background(), 45, "veigar", "维迦", "mid", specialistRunesRequestOptions{
		PlayerIndex: 0,
		Complete:    true,
	})
	if len(res.Runes) != 0 {
		t.Fatalf("closed provider must not return runes: %+v", res)
	}
	// 等超过原定续扫时刻（50ms），确认已到点的续扫回调也不会发任何请求。
	time.Sleep(120 * time.Millisecond)
	if rt.totalCalls.Load() != 0 {
		t.Fatalf("closed provider must send zero Riot requests, got %d", rt.totalCalls.Load())
	}
}
