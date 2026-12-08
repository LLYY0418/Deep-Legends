package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR325ChampSelectLiteAndLiveEmitC3Fields(t *testing.T) {
	localCell := int64(0)
	teammateCell := int64(1)
	session := lcuChampSelectSession{
		GameID:                   32501,
		QueueID:                  2400,
		LocalPlayerCellID:        &localCell,
		AllowSubsetChampionPicks: true,
		BenchEnabled:             true,
		BenchChampions: []lcuChampSelectBenchChampion{
			{ChampionID: 157},
			{ChampionID: 4},
			{ChampionID: 86},
		},
		Timer: lcuChampSelectTimer{
			Phase:                   "FINALIZATION",
			AdjustedTimeLeftInPhase: 35000,
			InternalNowInEpochMs:    1733660000123,
			TotalTimeInPhase:        60000,
		},
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &localCell, ChampionID: 145, PUUID: "r325-self-puuid", GameName: "SelfPlayer", TagLine: "CN1", Spell1ID: 4, Spell2ID: 32},
			{CellID: &teammateCell, ChampionID: 117, PUUID: "r325-ally-puuid", GameName: "AllyPlayer", TagLine: "CN1", Spell1ID: 4, Spell2ID: 32},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
			io.WriteString(w, `"ChampSelect"`)
		case r.URL.Path == "/lol-gameflow/v1/session":
			http.NotFound(w, r)
		case r.URL.Path == "/lol-lobby/v2/lobby":
			io.WriteString(w, `{"gameConfig":{"queueId":2400,"mapId":12,"gameMode":"KIWI"}}`)
		case r.URL.Path == "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(session)
		case r.URL.Path == "/lol-champ-select/v1/current-champion":
			io.WriteString(w, `145`)
		case r.URL.Path == "/help":
			io.WriteString(w, `{}`)
		case r.URL.Path == champSelectSubsetPaths[0]:
			io.WriteString(w, `[145,222,51]`)
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: puuid, GameName: "Player", TagLine: "CN1"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			io.WriteString(w, `{"queues":[]}`)
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			io.WriteString(w, `{"games":{"gameCount":0,"games":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	subscriber := make(chan string, 16)
	a := &app{
		lcu:              client,
		connected:        true,
		summoner:         Summoner{PUUID: "r325-self-puuid", GameName: "SelfPlayer", TagLine: "CN1"},
		eventSubscribers: map[chan string]struct{}{subscriber: {}},
	}

	// 1. 验证 SSE champselect-lite 下发 C3 四个字段且保留原字段与隐私隔离。
	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("expected initial publishChampSelectLite to broadcast")
	}
	rawSSE := <-subscriber
	if strings.Contains(rawSSE, "SelfPlayer") || strings.Contains(rawSSE, "r325-self-puuid") {
		t.Fatalf("player identity leaked into champselect-lite SSE: %s", rawSSE)
	}
	var lite champSelectLite
	if err := json.Unmarshal([]byte(rawSSE), &lite); err != nil {
		t.Fatal(err)
	}
	if lite.Type != "champselect-lite" || lite.GameID != 32501 || len(lite.Cells) != 2 {
		t.Fatalf("existing champSelectLite fields regressed: %+v", lite)
	}
	if !lite.BenchEnabled {
		t.Fatal("expected lite.BenchEnabled=true")
	}
	wantBench := []int64{157, 4, 86}
	if !reflect.DeepEqual(lite.BenchChampionIDs, wantBench) {
		t.Fatalf("lite.BenchChampionIDs=%v want %v (preserve LCU order)", lite.BenchChampionIDs, wantBench)
	}
	wantSubset := []int64{145, 222, 51}
	if !reflect.DeepEqual(lite.SubsetChampionIDs, wantSubset) {
		t.Fatalf("lite.SubsetChampionIDs=%v want %v", lite.SubsetChampionIDs, wantSubset)
	}
	if lite.Timer == nil || lite.Timer.Phase != "FINALIZATION" || lite.Timer.AdjustedTimeLeftInPhase != 35000 || lite.Timer.InternalNowInEpochMs != 1733660000123 {
		t.Fatalf("unexpected lite.Timer: %+v", lite.Timer)
	}

	// 2. 验证 /api/gameplay/live 下发同样的 C3 四个字段且原字段不变。
	rec := httptest.NewRecorder()
	a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/gameplay/live status=%d body=%s", rec.Code, rec.Body.String())
	}
	var live gameplayLiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &live); err != nil {
		t.Fatal(err)
	}
	if live.Phase != "ChampSelect" || !live.Available || live.GameID != 32501 || len(live.Players) != 2 {
		t.Fatalf("existing gameplayLiveResponse fields regressed: %+v", live)
	}
	if !live.BenchEnabled {
		t.Fatal("expected live.BenchEnabled=true")
	}
	if !reflect.DeepEqual(live.BenchChampionIDs, wantBench) {
		t.Fatalf("live.BenchChampionIDs=%v want %v", live.BenchChampionIDs, wantBench)
	}
	if !reflect.DeepEqual(live.SubsetChampionIDs, wantSubset) {
		t.Fatalf("live.SubsetChampionIDs=%v want %v", live.SubsetChampionIDs, wantSubset)
	}
	if live.Timer == nil || live.Timer.Phase != "FINALIZATION" || live.Timer.AdjustedTimeLeftInPhase != 35000 || live.Timer.InternalNowInEpochMs != 1733660000123 {
		t.Fatalf("unexpected live.Timer: %+v", live.Timer)
	}
}

func TestR325ChampSelectFieldsDefaultsAndOmitEmptyTimer(t *testing.T) {
	localCell := int64(0)
	var subsetCalls atomic.Int32
	session := lcuChampSelectSession{
		GameID:                   32502,
		QueueID:                  420,
		LocalPlayerCellID:        &localCell,
		AllowSubsetChampionPicks: false,
		BenchEnabled:             false,
		MyTeam:                   []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145, PUUID: "r325-classic-puuid"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
			io.WriteString(w, `"ChampSelect"`)
		case r.URL.Path == "/lol-gameflow/v1/session":
			http.NotFound(w, r)
		case r.URL.Path == "/lol-lobby/v2/lobby":
			io.WriteString(w, `{"gameConfig":{"queueId":420,"mapId":11,"gameMode":"CLASSIC"}}`)
		case r.URL.Path == "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(session)
		case r.URL.Path == "/lol-champ-select/v1/current-champion":
			io.WriteString(w, `145`)
		case r.URL.Path == "/help" || strings.Contains(r.URL.Path, "subset"):
			subsetCalls.Add(1)
			http.NotFound(w, r)
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: "r325-classic-puuid", GameName: "Classic", TagLine: "CN1"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			io.WriteString(w, `{"queues":[]}`)
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			io.WriteString(w, `{"games":{"gameCount":0,"games":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	subscriber := make(chan string, 8)
	a := &app{
		lcu:              client,
		connected:        true,
		summoner:         Summoner{PUUID: "r325-classic-puuid", GameName: "Classic", TagLine: "CN1"},
		eventSubscribers: map[chan string]struct{}{subscriber: {}},
	}

	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("expected publishChampSelectLite broadcast")
	}
	rawSSE := <-subscriber
	checkDefaults := func(label string, raw []byte) {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s invalid json: %v", label, err)
		}
		if v, ok := m["benchEnabled"].(bool); !ok || v {
			t.Fatalf("%s benchEnabled=%v want false", label, m["benchEnabled"])
		}
		if arr, ok := m["benchChampionIds"].([]any); !ok || len(arr) != 0 {
			t.Fatalf("%s benchChampionIds=%#v want []", label, m["benchChampionIds"])
		}
		if arr, ok := m["subsetChampionIds"].([]any); !ok || len(arr) != 0 {
			t.Fatalf("%s subsetChampionIds=%#v want []", label, m["subsetChampionIds"])
		}
		if _, exists := m["timer"]; exists {
			t.Fatalf("%s timer must be omitted when absent, got %#v", label, m["timer"])
		}
	}
	checkDefaults("champselect-lite", []byte(rawSSE))

	rec := httptest.NewRecorder()
	a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/gameplay/live status=%d body=%s", rec.Code, rec.Body.String())
	}
	checkDefaults("/api/gameplay/live", rec.Body.Bytes())

	if subsetCalls.Load() != 0 {
		t.Fatalf("expected 0 subset probes when allowSubsetChampionPicks=false, got %d", subsetCalls.Load())
	}
}

func TestR325ChampSelectLitePumpBenchSubsetAndTimerTriggerPush(t *testing.T) {
	var mu sync.Mutex
	localCell := int64(0)
	session := lcuChampSelectSession{
		GameID:                   32503,
		QueueID:                  2400,
		LocalPlayerCellID:        &localCell,
		AllowSubsetChampionPicks: true,
		BenchEnabled:             true,
		BenchChampions:           []lcuChampSelectBenchChampion{{ChampionID: 157}},
		Timer: lcuChampSelectTimer{
			Phase:                   "PLANNING",
			AdjustedTimeLeftInPhase: 20000,
			InternalNowInEpochMs:    1733660000000,
		},
		MyTeam: []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145}},
	}
	subsetBody := `[145,222]`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := session
		sub := subsetBody
		mu.Unlock()
		switch r.URL.Path {
		case "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(s)
		case "/help":
			io.WriteString(w, `{}`)
		case champSelectSubsetPaths[0]:
			io.WriteString(w, sub)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	subscriber := make(chan string, 64)
	a := &app{eventSubscribers: map[chan string]struct{}{subscriber: {}}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan time.Time, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.runChampSelectLitePump(ctx, client, events)
	}()
	defer func() { cancel(); <-done }()

	nextLite := func(timeout time.Duration) (champSelectLite, bool) {
		deadline := time.After(timeout)
		for {
			select {
			case msg := <-subscriber:
				if !strings.HasPrefix(msg, "{") {
					continue
				}
				var lite champSelectLite
				if json.Unmarshal([]byte(msg), &lite) == nil && lite.Type == "champselect-lite" {
					return lite, true
				}
			case <-deadline:
				return champSelectLite{}, false
			}
		}
	}

	// 1. 首次事件触发推送 v1。
	events <- time.Now()
	v1, ok := nextLite(time.Second)
	if !ok || v1.Version != 1 || !reflect.DeepEqual(v1.BenchChampionIDs, []int64{157}) {
		t.Fatalf("expected v1 with bench [157], got ok=%v lite=%+v", ok, v1)
	}

	// 2. 等待节流窗口后再次触发完全相同状态：变更检测跳过冗余 champselect-lite 推送。
	time.Sleep(champSelectEventDebounce + 30*time.Millisecond)
	events <- time.Now()
	if dup, got := nextLite(220 * time.Millisecond); got {
		t.Fatalf("expected unchanged session not to emit duplicate champselect-lite, got %+v", dup)
	}

	// 3. 仅修改 benchChampions（cells/subset/timer 不变）-> 必须触发新推送 v2。
	mu.Lock()
	session.BenchChampions = []lcuChampSelectBenchChampion{{ChampionID: 157}, {ChampionID: 4}}
	mu.Unlock()
	events <- time.Now()
	v2, ok := nextLite(time.Second)
	if !ok || v2.Version != 2 || !reflect.DeepEqual(v2.BenchChampionIDs, []int64{157, 4}) {
		t.Fatalf("bench change did not trigger v2 push: ok=%v lite=%+v", ok, v2)
	}

	// 4. 仅修改 subsetChampionIds -> 必须触发新推送 v3。
	time.Sleep(champSelectEventDebounce + 30*time.Millisecond)
	mu.Lock()
	subsetBody = `[145,99]`
	mu.Unlock()
	events <- time.Now()
	v3, ok := nextLite(time.Second)
	if !ok || v3.Version != 3 || !reflect.DeepEqual(v3.SubsetChampionIDs, []int64{145, 99}) {
		t.Fatalf("subset change did not trigger v3 push: ok=%v lite=%+v", ok, v3)
	}

	// 5. 仅修改 timer -> 必须触发新推送 v4。
	time.Sleep(champSelectEventDebounce + 30*time.Millisecond)
	mu.Lock()
	session.Timer.Phase = "FINALIZATION"
	session.Timer.AdjustedTimeLeftInPhase = 12000
	mu.Unlock()
	events <- time.Now()
	v4, ok := nextLite(time.Second)
	if !ok || v4.Version != 4 || v4.Timer == nil || v4.Timer.Phase != "FINALIZATION" || v4.Timer.AdjustedTimeLeftInPhase != 12000 {
		t.Fatalf("timer change did not trigger v4 push: ok=%v lite=%+v", ok, v4)
	}
}

func TestR325CachedGameplayLiveMergesBenchAndTimerWithoutReloadingHistory(t *testing.T) {
	var mu sync.Mutex
	var historyCalls atomic.Int32
	localCell := int64(0)
	session := lcuChampSelectSession{
		GameID:                   32504,
		QueueID:                  2400,
		LocalPlayerCellID:        &localCell,
		AllowSubsetChampionPicks: true,
		BenchEnabled:             true,
		BenchChampions:           []lcuChampSelectBenchChampion{{ChampionID: 157}},
		Timer: lcuChampSelectTimer{
			Phase:                   "PLANNING",
			AdjustedTimeLeftInPhase: 30000,
			InternalNowInEpochMs:    1733660000100,
		},
		MyTeam: []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145, PUUID: "r325-cache-puuid"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := session
		mu.Unlock()
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			http.NotFound(w, r)
		case r.URL.Path == "/lol-lobby/v2/lobby":
			io.WriteString(w, `{"gameConfig":{"queueId":2400,"mapId":12,"gameMode":"KIWI"}}`)
		case r.URL.Path == "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(s)
		case r.URL.Path == "/lol-champ-select/v1/current-champion":
			io.WriteString(w, `145`)
		case r.URL.Path == "/help":
			io.WriteString(w, `{}`)
		case r.URL.Path == champSelectSubsetPaths[0]:
			io.WriteString(w, `[145,51]`)
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: "r325-cache-puuid", GameName: "Cache", TagLine: "CN1"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			io.WriteString(w, `{"queues":[]}`)
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			historyCalls.Add(1)
			io.WriteString(w, `{"games":{"gameCount":0,"games":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	self := Summoner{PUUID: "r325-cache-puuid", GameName: "Cache", TagLine: "CN1"}
	a := &app{}

	first := a.cachedGameplayLive(context.Background(), client, self, "ChampSelect")
	if !reflect.DeepEqual(first.BenchChampionIDs, []int64{157}) || !reflect.DeepEqual(first.SubsetChampionIDs, []int64{145, 51}) {
		t.Fatalf("unexpected initial live fields: bench=%v subset=%v", first.BenchChampionIDs, first.SubsetChampionIDs)
	}
	beforeHistories := historyCalls.Load()

	// 仅更改 bench 与 timer，cells 保持不变 -> 命中 3 秒缓存后 signature 变化触发合并，保留已探测子集且不重拉历史战绩。
	mu.Lock()
	session.BenchChampions = []lcuChampSelectBenchChampion{{ChampionID: 157}, {ChampionID: 86}}
	session.Timer.Phase = "FINALIZATION"
	session.Timer.AdjustedTimeLeftInPhase = 15000
	mu.Unlock()

	second := a.cachedGameplayLive(context.Background(), client, self, "ChampSelect")
	if !reflect.DeepEqual(second.BenchChampionIDs, []int64{157, 86}) {
		t.Fatalf("cached live did not refresh benchChampionIds: got %v want [157 86]", second.BenchChampionIDs)
	}
	if !reflect.DeepEqual(second.SubsetChampionIDs, []int64{145, 51}) {
		t.Fatalf("cached live lost subsetChampionIds: got %v want [145 51]", second.SubsetChampionIDs)
	}
	if second.Timer == nil || second.Timer.Phase != "FINALIZATION" || second.Timer.AdjustedTimeLeftInPhase != 15000 {
		t.Fatalf("cached live did not refresh timer: %+v", second.Timer)
	}
	if historyCalls.Load() != beforeHistories {
		t.Fatalf("cached live unexpectedly reloaded history: before=%d after=%d", beforeHistories, historyCalls.Load())
	}
}
