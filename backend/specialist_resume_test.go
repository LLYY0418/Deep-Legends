package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// specialistResumeFakeRiot 模拟 100 次限额的假 Riot 服务器，记录每类请求次数与 120 秒滑窗峰值。
type specialistResumeFakeRiot struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	headerSec   int
	timestamps  []time.Time
	maxIn120s   int
	pathCounts  map[string]int
	boards      map[string][]championTopPlayer
	playerGames map[string][]string
	matchChamps map[string]int64
	matchOwners map[string]string
	resetAt     time.Time
}

func newSpecialistResumeFakeRiot(preused int, headerSec int, resetAfter time.Duration) *specialistResumeFakeRiot {
	now := time.Now()
	window := 120 * time.Second
	// 将预热的请求时间戳放在 (now - window + resetAfter)，确保真实 120s 滑窗在 resetAfter 后自然恢复。
	ts := make([]time.Time, 0, preused)
	preTS := now.Add(-window + resetAfter)
	for i := 0; i < preused; i++ {
		ts = append(ts, preTS)
	}
	return &specialistResumeFakeRiot{
		limit:       100,
		window:      window,
		headerSec:   headerSec,
		timestamps:  ts,
		maxIn120s:   preused,
		pathCounts:  make(map[string]int),
		boards:      make(map[string][]championTopPlayer),
		playerGames: make(map[string][]string),
		matchChamps: make(map[string]int64),
		matchOwners: make(map[string]string),
		resetAt:     now.Add(resetAfter),
	}
}

func (f *specialistResumeFakeRiot) RoundTrip(r *http.Request) (*http.Response, error) {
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
		return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(players...))
	}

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
		resp, _ := specialistTestResponse(r, http.StatusTooManyRequests, `{"status":{"status_code":429}}`)
		resp.Header.Set("Retry-After", strconv.Itoa(retrySec))
		resp.Header.Set("X-App-Rate-Limit", fmt.Sprintf("100:%d", f.headerSec))
		resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("100:%d", f.headerSec))
		return resp, nil
	}
	f.timestamps = append(f.timestamps, now)
	used = len(f.timestamps)
	if used > f.maxIn120s {
		f.maxIn120s = used
	}
	f.pathCounts[r.URL.Path]++
	f.mu.Unlock()

	addHeaders := func(resp *http.Response) *http.Response {
		resp.Header.Set("X-App-Rate-Limit", fmt.Sprintf("100:%d", f.headerSec))
		resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:%d", used, f.headerSec))
		return resp
	}

	switch {
	case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		name := parts[len(parts)-2]
		resp, err := specialistTestResponse(r, http.StatusOK, fmt.Sprintf(`{"puuid":"puuid-%s","gameName":%q,"tagLine":"KR1"}`, name, name))
		return addHeaders(resp), err
	case strings.HasSuffix(r.URL.Path, "/ids"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		puuid := parts[len(parts)-2]
		f.mu.Lock()
		ids := append([]string(nil), f.playerGames[puuid]...)
		f.mu.Unlock()
		raw, _ := json.Marshal(ids)
		resp, err := specialistTestResponse(r, http.StatusOK, string(raw))
		return addHeaders(resp), err
	case strings.HasSuffix(r.URL.Path, "/timeline"):
		resp, err := specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		return addHeaders(resp), err
	case strings.Contains(r.URL.Path, "/matches/KR_"):
		matchID := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.mu.Lock()
		champID := f.matchChamps[matchID]
		puuid := f.matchOwners[matchID]
		f.mu.Unlock()
		body := strings.Replace(
			specialistMatchBody(matchID, puuid, champID, "complete", true),
			`"puuid":"`+puuid+`"`,
			`"participantId":1,"puuid":"`+puuid+`"`,
			1,
		)
		resp, err := specialistTestResponse(r, http.StatusOK, body)
		return addHeaders(resp), err
	default:
		resp, err := specialistTestResponse(r, http.StatusNotFound, `{}`)
		return addHeaders(resp), err
	}
}

func seedRiotAppWindow(p *riotProvider, limit, used int, period time.Duration, resetAt time.Time) {
	p.limitMu.Lock()
	defer p.limitMu.Unlock()
	if p.rateHosts == nil {
		p.rateHosts = make(map[string]*riotHostRate)
	}
	host := p.clusterHost()
	hr := p.rateHosts[host]
	if hr == nil {
		hr = &riotHostRate{}
		p.rateHosts[host] = hr
	}
	if hr.app.windows == nil {
		hr.app.windows = make(map[time.Duration]*riotRateWindow)
	}
	hr.app.windows[period] = &riotRateWindow{
		limit: limit,
		used:  used,
		reset: resetAt,
	}
}

// AC1：前台窗口已用 85 次时打开英雄 → 先显示 1 局，额度恢复后自动补齐 3 局，不需要用户操作，已扫对局不重复请求，120s 窗口内 <= 100 次。
func TestSpecialistResumeForegroundQuotaPartialAutoCompletes(t *testing.T) {
	resetAfter := 1 * time.Second
	rt := newSpecialistResumeFakeRiot(85, 1, resetAfter)
	const champID int64 = 157
	rt.boards["yasuo"] = []championTopPlayer{
		{Name: "FgAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "200", WinRate: 61},
	}
	// 6 场对局：KR_FG_1(目标), KR_FG_2(非目标), KR_FG_3(非目标), KR_FG_4(目标), KR_FG_5(目标), KR_FG_6(目标)
	// 已用 85 次：扫完第 1 局并探测非目标局后触及剩余 <=10 次预留阈值停下，此时恰好只有 1 局。
	ids := []string{"KR_FG_1", "KR_FG_2", "KR_FG_3", "KR_FG_4", "KR_FG_5", "KR_FG_6"}
	rt.playerGames["puuid-FgAce"] = ids
	for i, mid := range ids {
		rt.matchOwners[mid] = "puuid-FgAce"
		if i == 1 || i == 2 {
			rt.matchChamps[mid] = 999
		} else {
			rt.matchChamps[mid] = champID
		}
	}

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "emerald", division: "I", winRate: 55, winRateKnown: true}
	}
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
	p.champions.mu.Unlock()
	seedRiotAppWindow(p, 100, 85, time.Second, rt.resetAt)

	// 前台打开英雄（complete=1 等本轮扫到额度暂停）
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil)
	a.handleGameplaySpecialistRunes(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var firstResp struct {
		Players           []specialistPlayerView       `json:"players"`
		Runes             []gameplayRecommendationRune `json:"runes"`
		Pending           bool                         `json:"pending"`
		BackgroundPending bool                         `json:"backgroundPending"`
		WaitSeconds       int                          `json:"waitSeconds"`
		Reason            string                       `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &firstResp); err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if len(firstResp.Runes) != 1 {
		t.Fatalf("expected 1 partial rune before quota recovery, got %d", len(firstResp.Runes))
	}
	// R347 P5：waiting 态已有 >=1 条合格行时，顶层 Pending=false 不出尾部骨架，改以 BackgroundPending=true 与 WaitSeconds>0 通知静默补齐。
	if firstResp.Pending || !firstResp.BackgroundPending || firstResp.WaitSeconds <= 0 {
		t.Fatalf("expected pending=false backgroundPending=true waitSeconds>0 when waiting has rows, got pending=%v bgPending=%v waitSeconds=%d",
			firstResp.Pending, firstResp.BackgroundPending, firstResp.WaitSeconds)
	}
	if len(firstResp.Players) != 1 || firstResp.Players[0].State != specialistPlayerStateWaiting {
		t.Fatalf("expected player 0 state=waiting, got %+v", firstResp.Players)
	}
	// 未完成结果不能被写入 target 级兼容缓存当成完成缓存。
	p.specialistMu.Lock()
	_, cachedWhilePartial := p.specialistCache[specialistRuneKey(champID, "mid")]
	p.specialistMu.Unlock()
	if cachedWhilePartial {
		t.Fatalf("incomplete specialist result must not be stored in specialistCache")
	}

	// 不发任何用户请求，等待额度恢复后后端自动续扫补齐到 3 局。
	deadline := time.Now().Add(4 * time.Second)
	var readyCount int
	var playerState string
	for time.Now().Before(deadline) {
		p.specialistMu.Lock()
		target := p.specialistTargets[specialistRuneKey(champID, "mid")]
		p.specialistMu.Unlock()
		if target != nil {
			target.mu.Lock()
			if len(target.players) > 0 {
				readyCount = len(target.players[0].runes)
				playerState = target.players[0].state
			}
			target.mu.Unlock()
		}
		if playerState == specialistPlayerStateReady && readyCount == 3 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if playerState != specialistPlayerStateReady || readyCount != 3 {
		t.Fatalf("expected auto-resume to reach ready with 3 runes, got state=%q runes=%d", playerState, readyCount)
	}

	// 核对已扫过的对局以及 account/ids 没有重复请求，且任意 120s 窗口 <= 100 次。
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.maxIn120s > 100 {
		t.Fatalf("exceeded 100 requests in 120s window: max=%d", rt.maxIn120s)
	}
	for path, count := range rt.pathCounts {
		if count > 1 {
			t.Fatalf("duplicate upstream request on %s: count=%d", path, count)
		}
	}
}

// AC2：后台扫到 1 局后在 70 次停下 → 用户点开后补齐 3 局，已扫过的对局不重复请求，120s 窗口内 <= 100 次。
func TestSpecialistResumeBackgroundStopAt70UserClickCompletesNoDuplicate(t *testing.T) {
	rt := newSpecialistResumeFakeRiot(65, 120, 120*time.Second)
	const champID int64 = 238
	rt.boards["zed"] = []championTopPlayer{
		{Name: "BgP0", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "220", WinRate: 63},
		{Name: "BgP1", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "950 LP", Games: "180", WinRate: 59},
	}
	// 选手 1 有 6 场：KR_BG_1(目标), KR_BG_2(非目标), KR_BG_3(非目标), KR_BG_4(目标), KR_BG_5(目标), KR_BG_6(目标)
	// 已用 65 次：后台扫完第 1 局并在 70 次停下，此时恰好保留 1 局。
	ids := []string{"KR_BG_1", "KR_BG_2", "KR_BG_3", "KR_BG_4", "KR_BG_5", "KR_BG_6"}
	rt.playerGames["puuid-BgP1"] = ids
	for i, mid := range ids {
		rt.matchOwners[mid] = "puuid-BgP1"
		if i == 1 || i == 2 {
			rt.matchChamps[mid] = 999
		} else {
			rt.matchChamps[mid] = champID
		}
	}

	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "emerald", division: "I", winRate: 55, winRateKnown: true}
	}
	seedRiotAppWindow(p, 100, 65, 120*time.Second, rt.resetAt)

	key := specialistRuneKey(champID, "mid")
	target := p.getOrCreateSpecialistTarget(key, champID, "zed", "劫", "mid")
	target.mu.Lock()
	target.boardLoaded = true
	target.boardExpires = time.Now().Add(time.Hour)
	target.players = []*specialistPlayerSlot{
		{
			meta:      rt.boards["zed"][0],
			state:     specialistPlayerStateReady,
			expiresAt: time.Now().Add(time.Hour),
		},
		{
			meta:  rt.boards["zed"][1],
			state: specialistPlayerStateIdle,
		},
	}
	activeCtx := target.ensureActiveContextLocked()
	scanCtx, scanCancel := context.WithCancel(activeCtx)
	bgFlight := &specialistPlayerFlight{
		done:      make(chan struct{}),
		keepAlive: true,
		cancel:    scanCancel,
	}
	bgFlight.background.Store(true)
	target.players[1].flight = bgFlight
	target.players[1].state = specialistPlayerStateScanning
	target.mu.Unlock()

	p.runSpecialistPlayerScan(scanCtx, target, 1, bgFlight)
	scanCancel()

	// 验证后台在 70 次停下：保留 1 局，但不能是 ready，且保留续扫位置，不写完成兼容缓存。
	target.mu.Lock()
	slot1 := target.players[1]
	bgRunes := len(slot1.runes)
	bgState := slot1.state
	hasResume := slot1.resume != nil
	target.mu.Unlock()

	if bgRunes != 1 {
		t.Fatalf("expected 1 rune kept after bg stop at 70, got %d", bgRunes)
	}
	if bgState == specialistPlayerStateReady {
		t.Fatalf("bg stopped partial scan must not be marked ready")
	}
	if !hasResume {
		t.Fatalf("expected resume cursor saved on slot after bg stop")
	}
	p.specialistMu.Lock()
	_, cachedWhilePartial := p.specialistCache[key]
	p.specialistMu.Unlock()
	if cachedWhilePartial {
		t.Fatalf("incomplete bg scan must not be stored in specialistCache")
	}

	// 用户点开选手 1：立即从停下的位置续扫补齐到 3 局。
	res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "zed", "劫", "mid", specialistRunesRequestOptions{
		PlayerIndex: 1,
		Progressive: true,
		Complete:    true,
	})
	var p1Runes []gameplayRecommendationRune
	for _, row := range res.Runes {
		if row.PlayerIndex == 1 {
			p1Runes = append(p1Runes, row)
		}
	}
	if len(p1Runes) != 3 {
		t.Fatalf("expected 3 runes after user clicks player 1, got %d (pending=%v)", len(p1Runes), res.Pending)
	}
	if res.Players[1].State != specialistPlayerStateReady {
		t.Fatalf("expected player 1 state=ready after resume, got %q", res.Players[1].State)
	}

	// 核对已扫过的对局以及 account/ids 没有重复请求，且任意 120s 窗口 <= 100 次。
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.maxIn120s > 100 {
		t.Fatalf("exceeded 100 requests in 120s window: max=%d", rt.maxIn120s)
	}
	for path, count := range rt.pathCounts {
		if count > 1 {
			t.Fatalf("duplicate upstream request on %s: count=%d", path, count)
		}
	}
}

// AC3：正常扫完但不足 3 局的仍按 30 分钟缓存。
func TestSpecialistCompletedLessThan3StillCached30Minutes(t *testing.T) {
	rt := newSpecialistResumeFakeRiot(0, 120, 120*time.Second)
	const champID int64 = 103
	rt.boards["ahri"] = []championTopPlayer{
		{Name: "TwoGame", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "900 LP", Games: "150", WinRate: 60},
	}
	// 全部 4 场里只有 2 场目标英雄，正常扫完且未触发额度限制。
	ids := []string{"KR_PART_1", "KR_PART_2", "KR_PART_3", "KR_PART_4"}
	rt.playerGames["puuid-TwoGame"] = ids
	for i, mid := range ids {
		rt.matchOwners[mid] = "puuid-TwoGame"
		if i == 0 || i == 2 {
			rt.matchChamps[mid] = champID
		} else {
			rt.matchChamps[mid] = 999
		}
	}

	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "emerald", division: "I", winRate: 55, winRateKnown: true}
	}

	now := time.Now()
	p.starterNow = func() time.Time { return now }

	res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "ahri", "阿狸", "mid", specialistRunesRequestOptions{
		PlayerIndex: 0,
		Progressive: true,
		Complete:    true,
	})
	if len(res.Runes) != 2 || res.Pending {
		t.Fatalf("expected 2 runes ready, got len=%d pending=%v", len(res.Runes), res.Pending)
	}

	key := specialistRuneKey(champID, "mid")
	p.specialistMu.Lock()
	target := p.specialistTargets[key]
	cacheEntry, ok := p.specialistCache[key]
	p.specialistMu.Unlock()
	if !ok {
		t.Fatalf("completed <3 runes should be cached in specialistCache")
	}

	target.mu.Lock()
	slot := target.players[0]
	slotState := slot.state
	slotResume := slot.resume
	slotTTL := slot.expiresAt.Sub(now)
	target.mu.Unlock()

	if slotState != specialistPlayerStateReady || slotResume != nil {
		t.Fatalf("expected ready with nil resume, got state=%q resume=%v", slotState, slotResume)
	}
	if slotTTL != specialistRunePartialCacheTTL {
		t.Fatalf("expected 30m partial cache TTL, got %v", slotTTL)
	}
	if cacheEntry.expiresAt.Sub(now) != specialistRunePartialCacheTTL {
		t.Fatalf("expected specialistCache 30m TTL, got %v", cacheEntry.expiresAt.Sub(now))
	}

	// 15 分钟内再次请求不发任何新请求。
	rt.mu.Lock()
	callsBefore := 0
	for _, c := range rt.pathCounts {
		callsBefore += c
	}
	rt.mu.Unlock()

	now = now.Add(15 * time.Minute)
	res2 := p.requestSpecialistRunesWithOptions(context.Background(), champID, "ahri", "阿狸", "mid", specialistRunesRequestOptions{
		PlayerIndex: 0,
		Progressive: true,
		Complete:    true,
	})
	if len(res2.Runes) != 2 {
		t.Fatalf("expected cached 2 runes, got %d", len(res2.Runes))
	}
	rt.mu.Lock()
	callsAfter := 0
	for _, c := range rt.pathCounts {
		callsAfter += c
	}
	rt.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("expected 0 new upstream calls within 30m cache, got %d", callsAfter-callsBefore)
	}
}

// 最后一局的时间线因额度没取到时不能算完成：后台停下保持可续扫，前台遇限流进入等待，恢复后自动补上加点。
func TestSpecialistResumeBackfillsLastTimelineAfterQuota(t *testing.T) {
	rt := newSpecialistResumeFakeRiot(67, 120, 120*time.Second)
	const champID int64 = 238
	player := championTopPlayer{Name: "LastTL", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "220", WinRate: 63}
	rt.boards["zed"] = []championTopPlayer{player}
	rt.playerGames["puuid-LastTL"] = []string{"KR_900001"}
	rt.matchOwners["KR_900001"] = "puuid-LastTL"
	rt.matchChamps["KR_900001"] = champID

	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "emerald", division: "I", winRate: 55, winRateKnown: true}
	}
	seedRiotAppWindow(p, 100, 67, 120*time.Second, rt.resetAt)

	target := p.getOrCreateSpecialistTarget(specialistRuneKey(champID, "mid"), champID, "zed", "劫", "mid")
	read := func() (state string, rows, skills int, resume bool) {
		target.mu.Lock()
		defer target.mu.Unlock()
		slot := target.players[0]
		for _, row := range slot.runes {
			if row.Build != nil && len(row.Build.SkillOrder) > 0 {
				skills++
			}
		}
		return slot.state, len(slot.runes), skills, slot.resume != nil
	}
	target.mu.Lock()
	target.boardLoaded = true
	target.boardExpires = time.Now().Add(time.Hour)
	scanCtx, scanCancel := context.WithCancel(target.ensureActiveContextLocked())
	defer scanCancel()
	flight := &specialistPlayerFlight{done: make(chan struct{}), keepAlive: true, cancel: scanCancel}
	flight.background.Store(true)
	target.players = []*specialistPlayerSlot{{meta: player, state: specialistPlayerStateScanning, flight: flight}}
	target.mu.Unlock()
	p.runSpecialistPlayerScan(scanCtx, target, 0, flight)
	target.mu.Lock()
	pendingCandidates := 0
	if target.players[0].resume != nil {
		pendingCandidates = len(target.players[0].resume.candidates)
	}
	target.mu.Unlock()
	if state, rows, skills, resume := read(); state != specialistPlayerStateIdle || rows != 0 || skills != 0 || !resume || pendingCandidates != 1 {
		t.Fatalf("后台停下后不得发布缺加点行，应保留 1 条待补时间线候选并可续扫: state=%q rows=%d skills=%d resume=%v pendingCandidates=%d", state, rows, skills, resume, pendingCandidates)
	}

	// 用户点开时窗口已满，9 秒后恢复（更短的等待会在请求内直接等完，走不到续扫）。
	rt.mu.Lock()
	reset := time.Now().Add(9 * time.Second)
	rt.headerSec = 9
	rt.timestamps = nil
	for i := 0; i < rt.limit; i++ {
		rt.timestamps = append(rt.timestamps, reset.Add(-rt.window))
	}
	rt.mu.Unlock()
	p.limitMu.Lock()
	p.rateHosts = nil
	p.limitMu.Unlock()
	seedRiotAppWindow(p, 100, 100, 9*time.Second, reset)
	res := p.requestSpecialistRunesWithOptions(context.Background(), champID, "zed", "劫", "mid", specialistRunesRequestOptions{Progressive: true, Complete: true})
	if state, rows, skills, resume := read(); state != specialistPlayerStateWaiting || rows != 0 || !resume || !res.Pending {
		t.Fatalf("限流时缺加点的行不能标为完成或提前发布: state=%q rows=%d skills=%d resume=%v pending=%v", state, rows, skills, resume, res.Pending)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if state, _, skills, _ := read(); state == specialistPlayerStateReady && skills == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if state, rows, skills, resume := read(); state != specialistPlayerStateReady || rows != 1 || skills != 1 || resume {
		t.Fatalf("恢复后应自动补上加点: state=%q rows=%d skills=%d resume=%v", state, rows, skills, resume)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for path, count := range rt.pathCounts {
		if count > 1 {
			t.Fatalf("重复请求 %s: %d", path, count)
		}
	}
}

// 更换 Riot Key 后，旧 Key 留下的等待状态、续扫位置和定时器全部作废，也不能再重新排队。
func TestSpecialistCredentialChangeDropsWaitingTargets(t *testing.T) {
	p := newRiotProvider(newChampionProvider())
	defer p.closeSpecialistState()
	key := specialistRuneKey(238, "mid")
	old := p.getOrCreateSpecialistTarget(key, 238, "zed", "劫", "mid")
	old.mu.Lock()
	ctx := old.ensureActiveContextLocked()
	until := time.Now().Add(time.Hour)
	old.players = []*specialistPlayerSlot{{state: specialistPlayerStateWaiting, waitUntil: until, resume: &specialistPlayerScanResume{}}}
	p.scheduleSpecialistAutoResumeLocked(old, until)
	if old.resumeTimer == nil {
		t.Fatal("前置条件：应已排定自动续扫")
	}
	old.mu.Unlock()

	(&app{riot: p}).clearRiotCredentialFailures()

	old.mu.Lock()
	p.scheduleSpecialistAutoResumeLocked(old, until)
	timer := old.resumeTimer
	old.mu.Unlock()
	if ctx.Err() == nil || timer != nil {
		t.Fatalf("旧目标仍在工作: ctx=%v timer=%v", ctx.Err(), timer != nil)
	}
	if fresh := p.getOrCreateSpecialistTarget(key, 238, "zed", "劫", "mid"); fresh == old || len(fresh.players) != 0 {
		t.Fatal("换 Key 后仍沿用旧的等待状态")
	}
}

// 续扫时加点仍因额度取不到，就不再往下扫新对局，即使下一局已在缓存里。
func TestSpecialistResumeStopsWhenTimelineStillBlocked(t *testing.T) {
	rt := newSpecialistResumeFakeRiot(67, 120, 120*time.Second)
	const champID int64 = 238
	player := championTopPlayer{Name: "Blocked", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "220", WinRate: 63}
	ids := []string{"KR_900012", "KR_900011"}
	rt.playerGames["puuid-Blocked"] = ids
	for _, id := range ids {
		rt.matchOwners[id] = "puuid-Blocked"
		rt.matchChamps[id] = champID
	}
	_, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	seedRiotAppWindow(p, 100, 67, 120*time.Second, rt.resetAt)

	target := p.getOrCreateSpecialistTarget(specialistRuneKey(champID, "mid"), champID, "zed", "劫", "mid")
	scan := func() (rows int, resume *specialistPlayerScanResume) {
		target.mu.Lock()
		scanCtx, scanCancel := context.WithCancel(target.ensureActiveContextLocked())
		defer scanCancel()
		flight := &specialistPlayerFlight{done: make(chan struct{}), keepAlive: true, cancel: scanCancel}
		flight.background.Store(true)
		if len(target.players) == 0 {
			target.boardLoaded = true
			target.boardExpires = time.Now().Add(time.Hour)
			target.players = []*specialistPlayerSlot{{meta: player}}
		}
		slot := target.players[0]
		slot.state, slot.flight = specialistPlayerStateScanning, flight
		target.mu.Unlock()
		p.runSpecialistPlayerScan(scanCtx, target, 0, flight)
		target.mu.Lock()
		defer target.mu.Unlock()
		return len(slot.runes), slot.resume
	}
	rows, resume := scan()
	if rows != 0 || resume == nil || len(resume.candidates) != 1 || resume.nextMatchIdx != 1 {
		t.Fatalf("前置条件：应停在第 1 局的加点之前且不发布缺加点行: rows=%d resume=%+v", rows, resume)
	}
	if _, err := p.matchByID(context.Background(), ids[1]); err != nil {
		t.Fatal(err)
	}
	if rows, resume = scan(); rows != 0 || resume == nil || len(resume.candidates) != 1 || resume.nextMatchIdx != 1 {
		t.Fatalf("加点没补上时不应继续扫下一局: rows=%d resume=%+v", rows, resume)
	}
}
