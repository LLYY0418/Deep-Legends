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

func TestR325ChampSelectLiteTimerMillisDoNotEmitDuplicateEvent(t *testing.T) {
	// 1. 直接核验 signature()：仅毫秒字段变化签名不变；Timer 有无切换与 Phase 变化签名必变。
	base := champSelectLite{
		Cells:             []champSelectLiteCell{{CellID: 0, Team: 100, ChampionID: 145, Locked: true}},
		BenchEnabled:      true,
		BenchChampionIDs:  []int64{157},
		SubsetChampionIDs: []int64{145, 51},
		Timer: &champSelectTimer{
			Phase:                   "PLANNING",
			AdjustedTimeLeftInPhase: 30000,
			InternalNowInEpochMs:    1733660000000,
		},
	}
	millisChanged := base
	millisChanged.Timer = &champSelectTimer{
		Phase:                   "PLANNING",
		AdjustedTimeLeftInPhase: 29850,
		InternalNowInEpochMs:    1733660000150,
	}
	if base.signature() != millisChanged.signature() {
		t.Fatalf("signature changed on timer millisecond tick: %s vs %s", base.signature(), millisChanged.signature())
	}
	phaseChanged := base
	phaseChanged.Timer = &champSelectTimer{
		Phase:                   "FINALIZATION",
		AdjustedTimeLeftInPhase: 29850,
		InternalNowInEpochMs:    1733660000150,
	}
	if base.signature() == phaseChanged.signature() {
		t.Fatal("signature must change when timer.phase changes")
	}
	timerNil := base
	timerNil.Timer = nil
	timerEmptyPhase := base
	timerEmptyPhase.Timer = &champSelectTimer{Phase: "", AdjustedTimeLeftInPhase: 5000}
	if timerNil.signature() == timerEmptyPhase.signature() {
		t.Fatal("signature must distinguish Timer==nil from Timer!=nil")
	}

	// 2. 端到端验证 publishChampSelectLite：仅 timer 毫秒变化不产生新事件，phase/有无切换仍推送完整 timer。
	var mu sync.Mutex
	localCell := int64(0)
	session := lcuChampSelectSession{
		GameID:            32505,
		QueueID:           2400,
		LocalPlayerCellID: &localCell,
		BenchEnabled:      true,
		BenchChampions:    []lcuChampSelectBenchChampion{{ChampionID: 157}},
		Timer: lcuChampSelectTimer{
			Phase:                   "PLANNING",
			AdjustedTimeLeftInPhase: 30000,
			InternalNowInEpochMs:    1733660000000,
		},
		MyTeam: []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := session
		mu.Unlock()
		if r.URL.Path == "/lol-champ-select/v1/session" {
			_ = json.NewEncoder(w).Encode(s)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	subscriber := make(chan string, 16)
	a := &app{eventSubscribers: map[chan string]struct{}{subscriber: {}}}

	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("expected initial publishChampSelectLite broadcast")
	}
	<-subscriber

	// 连续两次仅变化毫秒级计时字段 -> 必须跳过推送，不产生新 SSE 事件。
	for i := 1; i <= 2; i++ {
		mu.Lock()
		session.Timer.AdjustedTimeLeftInPhase -= 150
		session.Timer.InternalNowInEpochMs += 150
		mu.Unlock()
		if a.publishChampSelectLite(context.Background(), client, time.Now()) {
			t.Fatalf("tick %d: timer millisecond change must not emit duplicate event", i)
		}
		select {
		case msg := <-subscriber:
			t.Fatalf("tick %d: unexpected SSE event emitted: %s", i, msg)
		default:
		}
	}

	// Timer.Phase 切换 -> 必须产生新事件，且响应体保留完整毫秒级字段。
	mu.Lock()
	session.Timer.Phase = "FINALIZATION"
	session.Timer.AdjustedTimeLeftInPhase = 12345
	session.Timer.InternalNowInEpochMs = 1733660017655
	mu.Unlock()
	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("timer phase change must emit new event")
	}
	var v2 champSelectLite
	if err := json.Unmarshal([]byte(<-subscriber), &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.Timer == nil || v2.Timer.Phase != "FINALIZATION" || v2.Timer.AdjustedTimeLeftInPhase != 12345 || v2.Timer.InternalNowInEpochMs != 1733660017655 {
		t.Fatalf("unexpected v2 timer payload: %+v", v2.Timer)
	}

	// Timer 变为 nil -> 必须产生新事件且省略 timer 字段。
	mu.Lock()
	session.Timer = lcuChampSelectTimer{}
	mu.Unlock()
	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("timer becoming nil must emit new event")
	}
	rawV3 := <-subscriber
	if strings.Contains(rawV3, `"timer"`) {
		t.Fatalf("expected omitted timer in v3 SSE, got %s", rawV3)
	}
}

func TestR325ChampSelectSubsetTransientBackoffNotFoundAndGameIDTransition(t *testing.T) {
	t.Run("临时错误按退避重试不负缓存_恢复后拿到子集且后续读取失败不覆盖先前子集", func(t *testing.T) {
		var mu sync.Mutex
		mode := "500"
		var probeCalls atomic.Int32
		localCell := int64(0)
		session := lcuChampSelectSession{
			GameID:                   32510,
			QueueID:                  2400,
			LocalPlayerCellID:        &localCell,
			AllowSubsetChampionPicks: true,
			MyTeam:                   []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145}},
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			curMode := mode
			s := session
			mu.Unlock()
			switch r.URL.Path {
			case "/lol-champ-select/v1/session":
				_ = json.NewEncoder(w).Encode(s)
			case "/help":
				io.WriteString(w, `{}`)
			case champSelectSubsetPaths[0]:
				probeCalls.Add(1)
				if curMode == "500" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				io.WriteString(w, `[145,222]`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
		subscriber := make(chan string, 16)
		a := &app{eventSubscribers: map[chan string]struct{}{subscriber: {}}}
		t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

		// 1. 首次 500 临时错误：不负缓存，返回 resolved=false。
		ids, resolved := a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0)
		if resolved || len(ids) != 0 || probeCalls.Load() != 1 {
			t.Fatalf("first transient failure: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}
		// 2. 退避期内(+200ms)：跳过请求，不发 HTTP 探测。
		ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0.Add(200*time.Millisecond))
		if resolved || len(ids) != 0 || probeCalls.Load() != 1 {
			t.Fatalf("during first backoff: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}
		// 3. 首次退避到期(+1s)：重试仍 500，进入第 2 级指数退避(2s)。
		ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0.Add(champSelectSubsetRetryBase))
		if resolved || len(ids) != 0 || probeCalls.Load() != 2 {
			t.Fatalf("second transient failure: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}
		// 4. 第 2 级退避期内(+1s + 1500ms)：跳过请求。
		ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0.Add(champSelectSubsetRetryBase+1500*time.Millisecond))
		if resolved || probeCalls.Load() != 2 {
			t.Fatalf("during second backoff: resolved=%v calls=%d", resolved, probeCalls.Load())
		}
		// 5. 第 2 级退避到期(+1s + 2s)，服务端恢复 200：重试成功拿到子集并缓存端点。
		mu.Lock()
		mode = "ok"
		mu.Unlock()
		ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0.Add(3*champSelectSubsetRetryBase))
		if !resolved || !reflect.DeepEqual(ids, []int64{145, 222}) || probeCalls.Load() != 3 {
			t.Fatalf("after recovery: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}

		// 6. 通过 publishChampSelectLite 推送有效子集 v1；随后子集端点临时 500，
		// 不得置 subsetResolved=true 覆盖先前子集，也不得推送空子集 SSE。
		if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
			t.Fatal("expected initial publishChampSelectLite v1 with [145,222]")
		}
		var v1 champSelectLite
		if err := json.Unmarshal([]byte(<-subscriber), &v1); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(v1.SubsetChampionIDs, []int64{145, 222}) {
			t.Fatalf("v1 subset=%v want [145 222]", v1.SubsetChampionIDs)
		}
		mu.Lock()
		mode = "500"
		mu.Unlock()
		if a.publishChampSelectLite(context.Background(), client, time.Now()) {
			t.Fatal("transient subset read failure must not emit SSE overwriting previous subset")
		}
		a.champLite.mu.Lock()
		latestSubset := append([]int64{}, a.champLite.latest.SubsetChampionIDs...)
		a.champLite.mu.Unlock()
		if !reflect.DeepEqual(latestSubset, []int64{145, 222}) {
			t.Fatalf("latest cached subset overwritten on transient read failure: got %v want [145 222]", latestSubset)
		}
	})

	t.Run("所有候选端点明确返回404时负缓存同局不再重探", func(t *testing.T) {
		var probeCalls atomic.Int32
		session := lcuChampSelectSession{GameID: 32511, AllowSubsetChampionPicks: true}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/help":
				io.WriteString(w, `{}`)
			default:
				probeCalls.Add(1)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
		a := &app{}
		t0 := time.Date(2026, 12, 8, 12, 5, 0, 0, time.UTC)

		ids, resolved := a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0)
		if !resolved || len(ids) != 0 || probeCalls.Load() != int32(len(champSelectSubsetPaths)) {
			t.Fatalf("first 404 probe: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}
		// 同局后续调用（即使过了很久）命中负缓存，不再发任何子集探测请求。
		ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, session, t0.Add(time.Minute))
		if !resolved || len(ids) != 0 || probeCalls.Load() != int32(len(champSelectSubsetPaths)) {
			t.Fatalf("negative cache not applied on 404: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
		}
	})

	t.Run("初期GameID为0负缓存或临时失败后_变为非零必须重新探测拿到子集", func(t *testing.T) {
		for _, initialMode := range []string{"404", "500"} {
			t.Run("initial_"+initialMode, func(t *testing.T) {
				var mu sync.Mutex
				mode := initialMode
				var probeCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					curMode := mode
					mu.Unlock()
					switch r.URL.Path {
					case "/help":
						io.WriteString(w, `{}`)
					case champSelectSubsetPaths[0]:
						probeCalls.Add(1)
						switch curMode {
						case "404":
							http.NotFound(w, r)
						case "500":
							w.WriteHeader(http.StatusInternalServerError)
						default:
							io.WriteString(w, `[145,51]`)
						}
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
				a := &app{}
				t0 := time.Date(2026, 12, 8, 12, 10, 0, 0, time.UTC)

				// 初期 GameID=0 探测失败（404 负缓存或 500 临时失败进入退避）。
				earlySession := lcuChampSelectSession{GameID: 0, AllowSubsetChampionPicks: true}
				ids, resolved := a.readChampSelectSubsetIDsAt(context.Background(), client, earlySession, t0)
				if len(ids) != 0 || probeCalls.Load() != 1 {
					t.Fatalf("initial GameID=0 (%s): ids=%v resolved=%v calls=%d", initialMode, ids, resolved, probeCalls.Load())
				}
				if initialMode == "404" && !resolved {
					t.Fatal("initial 404 should resolve as negative cache while GameID==0")
				}
				if initialMode == "500" && resolved {
					t.Fatal("initial 500 must not resolve or negative-cache")
				}

				// 仅过 100ms（500 仍在退避期、404 仍在负缓存），GameID 从 0 变为非零且服务端就绪 -> 必须立刻重探并拿到子集。
				mu.Lock()
				mode = "ok"
				mu.Unlock()
				activeSession := lcuChampSelectSession{GameID: 32512, AllowSubsetChampionPicks: true}
				ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, activeSession, t0.Add(100*time.Millisecond))
				if !resolved || !reflect.DeepEqual(ids, []int64{145, 51}) || probeCalls.Load() != 2 {
					t.Fatalf("GameID 0->32512 (%s) must reprobe immediately: ids=%v resolved=%v calls=%d", initialMode, ids, resolved, probeCalls.Load())
				}
			})
		}
	})

	t.Run("上一局非零GameID切入新会话初期GameID为0_重置状态不沿用负缓存且临时失败正确退避", func(t *testing.T) {
		t.Run("上一局404负缓存后新会话GameID为0必须重探拿到子集", func(t *testing.T) {
			var mu sync.Mutex
			mode := "404"
			var probeCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				curMode := mode
				mu.Unlock()
				switch r.URL.Path {
				case "/help":
					io.WriteString(w, `{}`)
				case champSelectSubsetPaths[0]:
					probeCalls.Add(1)
					if curMode == "404" {
						http.NotFound(w, r)
						return
					}
					io.WriteString(w, `[145,99]`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
			a := &app{}
			t0 := time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)

			// 上一局（非零 GameID）明确 404 写入负缓存。
			prevSession := lcuChampSelectSession{GameID: 32520, AllowSubsetChampionPicks: true}
			ids, resolved := a.readChampSelectSubsetIDsAt(context.Background(), client, prevSession, t0)
			if !resolved || len(ids) != 0 || probeCalls.Load() != 1 {
				t.Fatalf("prev game 404: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
			}

			// 切入新会话初期 GameID=0 且服务端可用：必须视为新一局重置状态，不得沿用上一局负缓存。
			mu.Lock()
			mode = "ok"
			mu.Unlock()
			newEarlySession := lcuChampSelectSession{GameID: 0, AllowSubsetChampionPicks: true}
			ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, newEarlySession, t0.Add(500*time.Millisecond))
			if !resolved || !reflect.DeepEqual(ids, []int64{145, 99}) || probeCalls.Load() != 2 {
				t.Fatalf("GameID 32520->0 must reset negative cache and reprobe: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
			}
		})

		t.Run("上一局非零GameID后新会话GameID为0临时500必须退避并在到期或转非零时恢复", func(t *testing.T) {
			var mu sync.Mutex
			mode := "ok_prev"
			var helpCalls atomic.Int32
			var probeCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				curMode := mode
				mu.Unlock()
				switch r.URL.Path {
				case "/help":
					helpCalls.Add(1)
					io.WriteString(w, `{}`)
				case champSelectSubsetPaths[0]:
					probeCalls.Add(1)
					switch curMode {
					case "ok_prev":
						io.WriteString(w, `[145,22]`)
					case "500":
						w.WriteHeader(http.StatusInternalServerError)
					default:
						io.WriteString(w, `[145,157]`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
			a := &app{}
			t0 := time.Date(2026, 12, 8, 12, 20, 0, 0, time.UTC)

			// 1. 上一局非零 GameID 成功发现并读取子集。
			prevSession := lcuChampSelectSession{GameID: 32521, AllowSubsetChampionPicks: true}
			ids, resolved := a.readChampSelectSubsetIDsAt(context.Background(), client, prevSession, t0)
			if !resolved || !reflect.DeepEqual(ids, []int64{145, 22}) || probeCalls.Load() != 1 {
				t.Fatalf("prev game ok: ids=%v resolved=%v calls=%d", ids, resolved, probeCalls.Load())
			}

			// 2. 切入新会话初期 GameID=0 且遭遇临时 500：重置 subsetGameID=0 并记录首次退避(1s)。
			mu.Lock()
			mode = "500"
			mu.Unlock()
			newEarlySession := lcuChampSelectSession{GameID: 0, AllowSubsetChampionPicks: true}
			ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, newEarlySession, t0.Add(time.Second))
			if resolved || len(ids) != 0 || probeCalls.Load() != 2 || helpCalls.Load() != 2 {
				t.Fatalf("GameID 32521->0 first 500: ids=%v resolved=%v probe=%d help=%d", ids, resolved, probeCalls.Load(), helpCalls.Load())
			}

			// 3. 退避期内(+200ms)再次调用 GameID=0：必须跳过，不得每次重探 /help 与候选路径。
			ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, newEarlySession, t0.Add(time.Second+200*time.Millisecond))
			if resolved || len(ids) != 0 || probeCalls.Load() != 2 || helpCalls.Load() != 2 {
				t.Fatalf("GameID=0 during backoff must skip reprobe: ids=%v resolved=%v probe=%d help=%d", ids, resolved, probeCalls.Load(), helpCalls.Load())
			}

			// 4. 退避到期(+1s)且服务端恢复 200：重试成功拿到新子集。
			mu.Lock()
			mode = "ok_new"
			mu.Unlock()
			ids, resolved = a.readChampSelectSubsetIDsAt(context.Background(), client, newEarlySession, t0.Add(2*time.Second))
			if !resolved || !reflect.DeepEqual(ids, []int64{145, 157}) || probeCalls.Load() != 3 {
				t.Fatalf("GameID=0 after backoff recovery: ids=%v resolved=%v probe=%d", ids, resolved, probeCalls.Load())
			}
		})
	})
}

func TestR325CachedGameplayLiveRefreshesAndPreservesSubset(t *testing.T) {
	var mu sync.Mutex
	var historyCalls atomic.Int32
	localCell := int64(0)
	session := lcuChampSelectSession{
		GameID:                   32513,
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
		MyTeam: []lcuChampSelectPlayer{{CellID: &localCell, ChampionID: 145, PUUID: "r325-subset-cache-puuid"}},
	}
	subsetStatus := http.StatusOK
	subsetBody := `[145,51]`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := session
		code := subsetStatus
		body := subsetBody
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
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			io.WriteString(w, body)
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: "r325-subset-cache-puuid", GameName: "Subset", TagLine: "CN1"})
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
	self := Summoner{PUUID: "r325-subset-cache-puuid", GameName: "Subset", TagLine: "CN1"}
	a := &app{}

	first := a.cachedGameplayLive(context.Background(), client, self, "ChampSelect")
	if !reflect.DeepEqual(first.SubsetChampionIDs, []int64{145, 51}) {
		t.Fatalf("initial subset=%v want [145 51]", first.SubsetChampionIDs)
	}
	beforeHistories := historyCalls.Load()

	// 1. 3 秒缓存期内仅子集变化：刷新 SubsetChampionIDs，不重拉历史战绩。
	mu.Lock()
	subsetBody = `[145,99]`
	mu.Unlock()
	second := a.cachedGameplayLive(context.Background(), client, self, "ChampSelect")
	if !reflect.DeepEqual(second.SubsetChampionIDs, []int64{145, 99}) {
		t.Fatalf("cached live did not refresh subsetChampionIds: got %v want [145 99]", second.SubsetChampionIDs)
	}
	if historyCalls.Load() != beforeHistories {
		t.Fatalf("cached live reloaded history on subset refresh: before=%d after=%d", beforeHistories, historyCalls.Load())
	}

	// 2. 3 秒缓存期内子集端点临时 500：保留缓存中的既有子集 [145, 51]，不被误清空。
	mu.Lock()
	subsetStatus = http.StatusInternalServerError
	mu.Unlock()
	third := a.cachedGameplayLive(context.Background(), client, self, "ChampSelect")
	if !reflect.DeepEqual(third.SubsetChampionIDs, []int64{145, 51}) {
		t.Fatalf("cached live lost subsetChampionIds on transient 500: got %v want [145 51]", third.SubsetChampionIDs)
	}
	if historyCalls.Load() != beforeHistories {
		t.Fatalf("cached live reloaded history on transient subset error: before=%d after=%d", beforeHistories, historyCalls.Load())
	}
}
