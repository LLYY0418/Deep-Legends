package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r330FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *r330FakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *r330FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func r330SpecialistBoardProvider(t *testing.T, load func(context.Context, string, string) []championTopPlayer) (*riotProvider, *r330FakeClock) {
	t.Helper()
	provider := newRiotProvider(newChampionProvider())
	clock := &r330FakeClock{now: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)}
	provider.specialistBoards.now = clock.Now
	provider.specialistBoards.load = load
	return provider, clock
}

func TestR330SpecialistLeaderboardCacheHitSkipsReloadUntilTTL(t *testing.T) {
	var loads atomic.Int64
	provider, clock := r330SpecialistBoardProvider(t, func(context.Context, string, string) []championTopPlayer {
		loads.Add(1)
		return []championTopPlayer{{Name: "Expert", Tagline: "KR1"}}
	})
	rows, lookup := provider.specialistLeaderboard(context.Background(), "LeeSin", "mid", false)
	if len(rows) != 1 || lookup.CacheHit || loads.Load() != 1 {
		t.Fatalf("first lookup rows=%d lookup=%+v loads=%d", len(rows), lookup, loads.Load())
	}
	clock.Advance(specialistLeaderboardTTL - time.Minute)
	// Same lane spelled differently and same slug in another case share one entry.
	rows, lookup = provider.specialistLeaderboard(context.Background(), "leesin", "middle", false)
	if len(rows) != 1 || !lookup.CacheHit || lookup.PrefetchHit || loads.Load() != 1 {
		t.Fatalf("cached lookup rows=%d lookup=%+v loads=%d", len(rows), lookup, loads.Load())
	}
	clock.Advance(2 * time.Minute)
	if _, lookup = provider.specialistLeaderboard(context.Background(), "leesin", "mid", false); lookup.CacheHit || loads.Load() != 2 {
		t.Fatalf("expired lookup=%+v loads=%d, want reload", lookup, loads.Load())
	}
}

func TestR330SpecialistLeaderboardEmptyResultIsNotCached(t *testing.T) {
	var loads atomic.Int64
	provider, _ := r330SpecialistBoardProvider(t, func(context.Context, string, string) []championTopPlayer {
		loads.Add(1)
		return nil
	})
	provider.specialistLeaderboard(context.Background(), "leesin", "mid", false)
	provider.specialistLeaderboard(context.Background(), "leesin", "mid", false)
	if loads.Load() != 2 {
		t.Fatalf("empty leaderboard loads=%d, want 2", loads.Load())
	}
}

func TestR330SpecialistLeaderboardConcurrentCallsShareOneFlight(t *testing.T) {
	var loads atomic.Int64
	release := make(chan struct{})
	provider, _ := r330SpecialistBoardProvider(t, func(context.Context, string, string) []championTopPlayer {
		loads.Add(1)
		<-release
		return []championTopPlayer{{Name: "Expert", Tagline: "KR1"}}
	})
	var wg sync.WaitGroup
	results := make(chan specialistLeaderboardLookup, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, lookup := provider.specialistLeaderboard(context.Background(), "leesin", "mid", false)
			results <- lookup
		}()
	}
	r281RequireProgress(t, "leaderboard flight did not start", func() (bool, int, string) {
		return loads.Load() == 1, 1, ""
	})
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)
	if loads.Load() != 1 {
		t.Fatalf("concurrent leaderboard loads=%d, want 1", loads.Load())
	}
}

func TestR330SpecialistPrefetchedLeaderboardIsUsedWithoutOPGGRequest(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	player := championTopPlayer{Name: "Expert", Tagline: "KR1", Games: "200"}
	var opgg, loads atomic.Int64
	provider := specialistTestProvider(gameplayRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.URL.Host == opggPageHost:
			opgg.Add(1)
			return specialistTestResponse(request, http.StatusOK, specialistLeaderboardBody(player))
		case strings.Contains(request.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(request, http.StatusOK, `{"puuid":"expert-puuid"}`)
		case strings.HasSuffix(request.URL.Path, "/ids"):
			return specialistTestResponse(request, http.StatusOK, `["KR_1"]`)
		default:
			return specialistTestResponse(request, http.StatusOK, specialistMatchBody("KR_1", "expert-puuid", 64, "complete", true))
		}
	}))
	provider.specialistBoards.load = func(context.Context, string, string) []championTopPlayer {
		loads.Add(1)
		return []championTopPlayer{player}
	}
	var mu sync.Mutex
	var events []map[string]any
	provider.champions.diag = func(event map[string]any) { mu.Lock(); events = append(events, event); mu.Unlock() }
	if !provider.prefetchSpecialistLeaderboard("leesin", "mid", "champ-select") {
		t.Fatal("prefetch did not start")
	}
	r281RequireProgress(t, "prefetch did not populate the leaderboard cache", func() (bool, int, string) {
		provider.specialistBoards.mu.Lock()
		_, ok := provider.specialistBoards.entries[specialistLeaderboardKey("leesin", "mid")]
		provider.specialistBoards.mu.Unlock()
		return ok, 1, ""
	})
	if provider.prefetchSpecialistLeaderboard("leesin", "mid", "champ-select") {
		t.Fatal("fresh leaderboard was prefetched again")
	}
	runes, _ := provider.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	if len(runes) != 1 || loads.Load() != 1 || opgg.Load() != 0 {
		t.Fatalf("runes=%d leaderboard loads=%d opgg=%d", len(runes), loads.Load(), opgg.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, event := range events {
		if event["event"] == "specialist_runes_start" {
			found = true
			if event["cache_hit"] != true || event["prefetch_hit"] != true {
				t.Fatalf("start diagnostic = %#v, want cache_hit and prefetch_hit", event)
			}
		}
	}
	if !found {
		t.Fatal("specialist_runes_start diagnostic missing")
	}
}

func TestR330SpecialistNoPositionSampleShortCircuitsEveryPlayer(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	players := []championTopPlayer{{Name: "A", Tagline: "KR1"}, {Name: "B", Tagline: "KR1"}, {Name: "C", Tagline: "KR1"}}
	var details atomic.Int64
	provider := specialistTestProvider(gameplayRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(request.URL.Path, "/accounts/by-riot-id/"):
			name := strings.Split(strings.TrimPrefix(request.URL.Path, "/riot/account/v1/accounts/by-riot-id/"), "/")[0]
			return specialistTestResponse(request, http.StatusOK, `{"puuid":"expert-puuid-`+name+`"}`)
		case strings.HasSuffix(request.URL.Path, "/ids"):
			puuid := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/lol/match/v5/matches/by-puuid/"), "/ids")
			ids := make([]string, 10)
			for i := range ids {
				ids[i] = "KR_" + puuid + "_" + string(rune('0'+i))
			}
			body, _ := json.Marshal(ids)
			return specialistTestResponse(request, http.StatusOK, string(body))
		case strings.Contains(request.URL.Path, "/lol/match/v5/matches/"):
			details.Add(1)
			matchID := strings.TrimPrefix(request.URL.Path, "/lol/match/v5/matches/")
			puuid := strings.TrimPrefix(matchID[:strings.LastIndex(matchID, "_")], "KR_")
			// Right champion, wrong lane: no position sample.
			return specialistTestResponse(request, http.StatusOK, specialistMatchBodyAtPosition(matchID, puuid, 64, "complete", "TOP", true, false))
		default:
			return specialistTestResponse(request, http.StatusNotFound, `{}`)
		}
	}))
	defer provider.closeSpecialistState()
	provider.specialistBoards.load = func(context.Context, string, string) []championTopPlayer { return players }
	// 隔离后台预取 goroutine，避免第 1 位选手回退 ready 后后台异步预取第 2/3 位选手与 runes/details 断言发生竞争。
	target := provider.getOrCreateSpecialistTarget(specialistRuneKey(64, "mid"), 64, "leesin", "李青", "mid")
	target.mu.Lock()
	target.bgRunning = true
	target.mu.Unlock()
	var mu sync.Mutex
	var done map[string]any
	provider.champions.diag = func(event map[string]any) {
		if event["event"] == "specialist_runes_done" {
			mu.Lock()
			done = event
			mu.Unlock()
		}
	}
	// R345 P6-2a/b + R346 P4：单次只先扫当前选手（不一次扫满全部 3 位），目标分路(mid)无样本时回退同英雄任意位置(top)并标出实际位置。
	runes, outcome := provider.specialistRunes(context.Background(), 64, "leesin", "李青", "mid")
	if len(runes) != 1 || outcome != specialistOutcomeSuccess || runes[0].Position != "top" {
		t.Fatalf("off-role fallback = runes:%d outcome:%q runes:%+v", len(runes), outcome, runes)
	}
	// 只扫第 1 位选手的 10 场，绝不一次扫满全部 3 位选手（30 场）。
	if details.Load() > 10 {
		t.Fatalf("details=%d, want <= 10 (only first player scanned)", details.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if done == nil || done["outcome"] != specialistOutcomeSuccess {
		t.Fatalf("done diagnostic = %#v, want success after off-role fallback", done)
	}
}

func TestR330SpecialistChampSelectTargetUsesLocalCellAndIntent(t *testing.T) {
	cell := func(v int64) *int64 { return &v }
	session := lcuChampSelectSession{LocalPlayerCellID: cell(2), MyTeam: []lcuChampSelectPlayer{
		{CellID: cell(1), ChampionID: 99, AssignedPosition: "top"},
		{CellID: cell(2), ChampionPickIntent: 64, AssignedPosition: "utility"},
	}}
	if id, position := specialistChampSelectTarget(session); id != 64 || position != "support" {
		t.Fatalf("target = %d/%q, want 64/support", id, position)
	}
	session.MyTeam[1].ChampionID = 103
	if id, _ := specialistChampSelectTarget(session); id != 103 {
		t.Fatalf("locked champion = %d, want 103", id)
	}
	session.MyTeam[1].AssignedPosition = ""
	if _, position := specialistChampSelectTarget(session); position != "" {
		t.Fatalf("no assigned lane resolved to %q", position)
	}
}

func TestR330KeyDiagnosticEventsSurviveRotationInExport(t *testing.T) {
	for _, name := range []string{"client_launch", "client_launch_to_connected", "official_login_launch", "mayhem_overlay_slots_dispatched", "mayhem_champselect_overlay_decision"} {
		if !isKeyDiagnosticEvent(name) || isNoisyDiagnosticEvent(name) {
			t.Fatalf("%s must be a retained, non-deduplicated key event", name)
		}
	}
	if isKeyDiagnosticEvent("client_launch_candidates") || isKeyDiagnosticEvent("lcu_request") {
		t.Fatal("high-volume events must not use the key-event budget")
	}
	a := r175App(t)
	a.recordDiagnostic(map[string]any{"event": "official_login_launch", "stage": "submitted"})
	a.recordDiagnostic(map[string]any{"event": "mayhem_overlay_slots_dispatched", "slots": 3})
	a.recordDiagnostic(map[string]any{"event": "lcu_request", "path": "/noise"})
	// Simulate every primary generation being rotated out.
	if _, err := a.storage.readDiagnosticLog(); err != nil {
		t.Fatal(err)
	}
	// 先释放诊断文件句柄再删除文件，避免 Windows 上因句柄未关导致 os.Remove 失败。
	a.storage.diagnosticMu.Lock()
	_ = a.storage.releaseDiagnosticLocked()
	a.storage.diagnosticMu.Unlock()
	for _, name := range []string{"diagnostics.jsonl", "diagnostics.1.jsonl"} {
		if err := os.Remove(filepath.Join(a.storage.root, "logs", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("remove %s: %v", name, err)
		}
	}
	data, err := a.storage.readDiagnosticLogForExport()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"official_login_launch"`)) || !bytes.Contains(data, []byte(`"mayhem_overlay_slots_dispatched"`)) || bytes.Contains(data, []byte(`/noise`)) {
		t.Fatalf("export after rotation = %s", data)
	}
}

func TestR330KeyDiagnosticFileStaysBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), diagnosticKeyEventsFile)
	var content bytes.Buffer
	for i := range 2000 {
		content.WriteString(`{"event":"official_login_launch","seq":` + strings.Repeat("9", 100) + `,"i":"` + string(rune('a'+i%26)) + `"}` + "\n")
	}
	content.WriteString(`{"event":"official_login_launch","last":true}` + "\n")
	if err := os.WriteFile(path, content.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := compactKeyDiagnosticFile(path, 4096); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if len(data) > 4096 || !bytes.HasSuffix(data, []byte(`{"event":"official_login_launch","last":true}`+"\n")) || !bytes.HasPrefix(data, []byte(`{"event"`)) {
		t.Fatalf("compacted key log size=%d prefix=%q", len(data), data[:min(len(data), 20)])
	}
}

func TestR330LCURequestSuccessSummaryCapsSamplesButKeepsCount(t *testing.T) {
	if lcuRequestDiagnosticWindow < 5*time.Minute {
		t.Fatalf("success summary window = %s, want >= 5m", lcuRequestDiagnosticWindow)
	}
	bucket := &lcuRequestDiagnosticBucket{windowStart: time.Now(), method: "GET", path: "/lol-gameflow/v1/session",
		samples: []lcuRequestDiagnosticSample{{durationMS: 3, httpStatus: 200}}, overflow: 9, overflowStatus: map[string]int{"200": 9}}
	event := lcuRequestDiagnosticEvent(bucket)
	statuses, _ := event["http_status"].(map[string]int)
	if event["count"] != 10 || event["samples_capped"] != 9 || statuses["200"] != 10 {
		t.Fatalf("capped success summary = %#v", event)
	}
}
