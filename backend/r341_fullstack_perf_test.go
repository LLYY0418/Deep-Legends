package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR341PostGameOverviewProbeBroadcastsMatchReadyAndInvalidatesCache(t *testing.T) {
	t.Run("LCU 轻量战绩头命中 expectedGameId 后失效本机缓存并广播 SSE", func(t *testing.T) {
		var headCalls atomic.Int32
		var lastQueryMu sync.Mutex
		lastQuery := ""
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/lol-match-history/v1/products/lol/current-summoner/matches" {
				http.NotFound(w, r)
				return
			}
			lastQueryMu.Lock()
			lastQuery = r.URL.RawQuery
			lastQueryMu.Unlock()
			call := headCalls.Add(1)
			gameID := int64(98000)
			if call >= 2 {
				gameID = 99001
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"games": map[string]any{
					"games": []map[string]any{{"gameId": gameID}},
				},
			})
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		events := make(chan string, 4)
		a := &app{
			connected:        true,
			lcu:              client,
			summoner:         Summoner{PUUID: "self-puuid"},
			overviewQueries:  newOverviewQueryCache(),
			eventSubscribers: map[chan string]struct{}{events: {}},
		}
		defer a.stopPostGameOverviewProbe(client)

		selfKey := overviewQuerySnapshotKey(client, gameplayReference{ServerID: "HN1"}, "self-puuid", true, 0, 20, "all")
		otherKey := overviewQuerySnapshotKey(client, gameplayReference{ServerID: "HN1"}, "other-puuid", false, 0, 20, "all")
		a.overviewQueries.mu.Lock()
		a.overviewQueries.putLocked(selfKey, overviewQueryCacheEntry{at: time.Now(), response: gameplayOverview{Matches: []gameplayMatch{{GameID: 98000}}}})
		a.overviewQueries.putLocked(otherKey, overviewQueryCacheEntry{at: time.Now(), response: gameplayOverview{Matches: []gameplayMatch{{GameID: 77777}}}})
		a.overviewQueries.mu.Unlock()

		a.liveSnapshots.mu.Lock()
		a.liveSnapshots.client = client
		a.liveSnapshots.response = gameplayLiveResponse{GameID: 99001}
		a.liveSnapshots.mu.Unlock()

		a.setPostGameOverviewProbeDelaysForTest([]time.Duration{
			5 * time.Millisecond,
			10 * time.Millisecond,
			10 * time.Millisecond,
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// 连续收到三个结算子阶段时应保持单飞，不重复启动多条探针。
		a.observePostGameOverviewProbe(ctx, client, "WaitingForStats")
		a.observePostGameOverviewProbe(ctx, client, "PreEndOfGame")
		a.observePostGameOverviewProbe(ctx, client, "EndOfGame")

		select {
		case got := <-events:
			if got != "overview:match-ready:99001" {
				t.Fatalf("broadcast = %q, want overview:match-ready:99001", got)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for overview:match-ready broadcast")
		}

		// 命中后立即失效本机短期 overview 缓存，但不得影响其他玩家缓存。
		a.overviewQueries.mu.Lock()
		selfExists := a.overviewQueries.entries[selfKey] != nil
		otherExists := a.overviewQueries.entries[otherKey] != nil
		a.overviewQueries.mu.Unlock()
		if selfExists || !otherExists {
			t.Fatalf("cache invalidation wrong: selfExists=%v otherExists=%v", selfExists, otherExists)
		}

		lastQueryMu.Lock()
		gotQuery := lastQuery
		lastQueryMu.Unlock()
		if gotQuery != "begIndex=0&endIndex=0" {
			t.Fatalf("LCU head probe query = %q, want begIndex=0&endIndex=0", gotQuery)
		}
		// 命中后探针应立即退出，不再继续探测后续档位。
		time.Sleep(40 * time.Millisecond)
		if calls := headCalls.Load(); calls != 2 {
			t.Fatalf("headCalls = %d, want 2 (stop immediately after match-ready)", calls)
		}
	})

	t.Run("无 expectedGameId 时按 baseline 比较并在 LCU 未命中时回退 SGP 单条摘要", func(t *testing.T) {
		selfPUUID := strings.Repeat("p", 48)
		var lcuCalls atomic.Int32
		var sgpCalls atomic.Int32
		lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/lol-gameflow/v1/session":
				_, _ = w.Write([]byte(`{"gameData":{"gameId":0}}`))
			case "/lol-match-history/v1/products/lol/current-summoner/matches":
				lcuCalls.Add(1)
				_, _ = w.Write([]byte(`{"games":{"games":[{"gameId":88001}]}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer lcuServer.Close()

		sgpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/match-history-query/v1/products/lol/player/"+selfPUUID+"/SUMMARY" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("count") != "1" {
				t.Errorf("SGP probe count = %q, want 1", r.URL.Query().Get("count"))
			}
			sgpCalls.Add(1)
			_, _ = w.Write([]byte(`{"games":[{"json":{"gameId":88002,"queueId":420,"participants":[{"participantId":1,"puuid":"` + selfPUUID + `"}]}}]}`))
		}))
		defer sgpServer.Close()

		client := &LCUClient{baseURL: lcuServer.URL, token: "fixture", http: lcuServer.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		sgp := newSGPProvider()
		sgp.http = sgpServer.Client()
		sgp.serverBases["HN1"] = sgpServer.URL
		sgp.token = "fixture-entitlements"
		sgp.tokenAt = time.Now()
		sgp.tokenClient = client

		events := make(chan string, 4)
		a := &app{
			connected:        true,
			lcu:              client,
			sgp:              sgp,
			summoner:         Summoner{PUUID: selfPUUID},
			overviewQueries:  newOverviewQueryCache(),
			eventSubscribers: map[chan string]struct{}{events: {}},
		}
		defer a.stopPostGameOverviewProbe(client)
		a.setPostGameOverviewProbeDelaysForTest([]time.Duration{5 * time.Millisecond})

		a.observePostGameOverviewProbe(context.Background(), client, "EndOfGame", 88001)
		select {
		case got := <-events:
			if got != "overview:match-ready:88002" {
				t.Fatalf("broadcast = %q, want overview:match-ready:88002", got)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for SGP fallback overview:match-ready")
		}
		if lcuCalls.Load() != 1 || sgpCalls.Load() != 1 {
			t.Fatalf("lcuCalls=%d sgpCalls=%d, want 1 and 1", lcuCalls.Load(), sgpCalls.Load())
		}
	})

	t.Run("进入新选人或断连立即取消探针且不误广播", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"games":{"games":[{"gameId":99999}]}}`))
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		events := make(chan string, 4)
		a := &app{
			connected:        true,
			lcu:              client,
			summoner:         Summoner{PUUID: "self-cancel"},
			overviewQueries:  newOverviewQueryCache(),
			eventSubscribers: map[chan string]struct{}{events: {}},
		}
		defer a.stopPostGameOverviewProbe(client)
		a.liveSnapshots.mu.Lock()
		a.liveSnapshots.client = client
		a.liveSnapshots.response = gameplayLiveResponse{GameID: 99999}
		a.liveSnapshots.mu.Unlock()
		a.setPostGameOverviewProbeDelaysForTest([]time.Duration{80 * time.Millisecond})

		a.observePostGameOverviewProbe(context.Background(), client, "WaitingForStats")
		a.observePostGameOverviewProbe(context.Background(), client, "ChampSelect")

		select {
		case got := <-events:
			t.Fatalf("canceled probe unexpectedly broadcast %q", got)
		case <-time.After(120 * time.Millisecond):
		}
		if calls.Load() != 0 {
			t.Fatalf("canceled probe still issued %d requests", calls.Load())
		}

		// 再次启动后通过断连清理应同样立即取消并释放注册表项。
		a.observePostGameOverviewProbe(context.Background(), client, "EndOfGame")
		a.stopPostGameOverviewProbe(client)
		post_game_overview_probes_mu.Lock()
		_, retained := post_game_overview_probes[a]
		post_game_overview_probes_mu.Unlock()
		if retained {
			t.Fatal("stopPostGameOverviewProbe leaked probe entry in registry")
		}
	})
}

func TestR341FacadeChallengeCatalogTypedParseAndRawRelease(t *testing.T) {
	objectJSON := json.RawMessage(`{
		"101": {
			"id": 101,
			"name": "全能战士",
			"description": "主描述",
			"iconPath": "/icons/101.png",
			"thresholds": {"MASTER": {"value": 1000}, "GRANDMASTER": {"value": 2000}}
		},
		"202": {
			"challengeId": "202",
			"title": "标题回退勋章",
			"shortDescription": "短描述",
			"currentLevel": "master",
			"levelToIconPath": {"IRON": "/icons/iron.png", "MASTER": "/icons/master.png"}
		},
		"303": {
			"itemId": 303,
			"translation": {"name": "译文回退勋章", "description": "译文描述"},
			"tier": "GOLD",
			"levelToIconPath": {"GOLD": "/icons/gold.png"}
		},
		"404": {
			"level": "DIAMOND",
			"name": "等级回退图标",
			"levelToIconPath": {"diamond": "/icons/diamond.png"}
		},
		"505": {
			"id": 505,
			"name": "   "
		}
	}`)

	arrayJSON := json.RawMessage(`[
		{"id": 101, "name": "全能战士", "description": "主描述", "iconPath": "/icons/101.png"},
		{"challengeId": "202", "title": "标题回退勋章", "shortDescription": "短描述", "currentLevel": "master", "levelToIconPath": {"IRON": "/icons/iron.png", "MASTER": "/icons/master.png"}},
		{"itemId": 303, "translation": {"name": "译文回退勋章", "description": "译文描述"}, "tier": "GOLD", "levelToIconPath": {"GOLD": "/icons/gold.png"}},
		{"id": "404", "level": "DIAMOND", "name": "等级回退图标", "levelToIconPath": {"diamond": "/icons/diamond.png"}},
		{"id": 505, "name": ""}
	]`)

	fromObject := parseFacadeChallengeCatalog(objectJSON)
	fromArray := parseFacadeChallengeCatalog(arrayJSON)

	want := map[string]facadeChallenge{
		"101": {ID: "101", Name: "全能战士", IconPath: "/icons/101.png"},
		"202": {ID: "202", Name: "标题回退勋章", IconPath: "/icons/master.png"},
		"303": {ID: "303", Name: "译文回退勋章", IconPath: "/icons/gold.png"},
		"404": {ID: "404", Name: "等级回退图标", IconPath: "/icons/diamond.png"},
	}

	for label, got := range map[string]map[string]facadeChallenge{"object": fromObject, "array": fromArray} {
		if len(got) != len(want) {
			t.Fatalf("%s catalog len=%d want=%d (%#v)", label, len(got), len(want), got)
		}
		for id, expected := range want {
			if got[id] != expected {
				t.Fatalf("%s[%s] = %#v, want %#v", label, id, got[id], expected)
			}
		}
	}

	// 验证强类型结构体完整承载三类描述回退字段（description / shortDescription / translation.description）。
	var wires []facadeChallengeWire
	if err := json.Unmarshal(arrayJSON, &wires); err != nil {
		t.Fatal(err)
	}
	if wires[0].resolved_description() != "主描述" || wires[1].resolved_description() != "短描述" || wires[2].resolved_description() != "译文描述" {
		t.Fatalf("resolved descriptions = %q, %q, %q", wires[0].resolved_description(), wires[1].resolved_description(), wires[2].resolved_description())
	}

	// 验证首次 facade_identity_shape 诊断完成后，a.facadeChallengeCatalogRaw 在锁内释放为 nil，但精简目录继续保留。
	var catalogReads atomic.Int32
	largeCatalog := make(map[string]any, 64)
	noise := strings.Repeat("x", 2048)
	for i := 1; i <= 64; i++ {
		largeCatalog[fmt.Sprint(i)] = map[string]any{
			"id":          i,
			"name":        fmt.Sprintf("勋章-%d", i),
			"iconPath":    fmt.Sprintf("/challenge/%d.png", i),
			"description": noise,
		}
	}
	a, _, closeServer := newR60FacadeFixture(t,
		`{"title":{"name":"头衔"},"selectedChallengesString":"1,2,3","topChallenges":[]}`,
		func(w http.ResponseWriter) {
			catalogReads.Add(1)
			_ = json.NewEncoder(w).Encode(largeCatalog)
		},
	)
	defer closeServer()

	first := a.loadFacadeStateTriggered(context.Background(), "poll")
	if got := strings.Join(facadeChallengeNames(first.Challenges), ","); got != "勋章-1,勋章-2,勋章-3" {
		t.Fatalf("first challenges = %q", got)
	}
	a.facadeChallengeCatalogMu.Lock()
	rawAfterFirst := a.facadeChallengeCatalogRaw
	cachedCount := len(a.facadeChallengeCatalog)
	a.facadeChallengeCatalogMu.Unlock()
	if rawAfterFirst != nil {
		t.Fatalf("facadeChallengeCatalogRaw was not released after first facade_identity_shape: len=%d", len(rawAfterFirst))
	}
	if cachedCount != 64 {
		t.Fatalf("compact catalog count = %d, want 64", cachedCount)
	}

	second := a.loadFacadeStateTriggered(context.Background(), "poll")
	if got := strings.Join(facadeChallengeNames(second.Challenges), ","); got != "勋章-1,勋章-2,勋章-3" {
		t.Fatalf("second challenges = %q", got)
	}
	if catalogReads.Load() != 1 {
		t.Fatalf("catalog reads = %d, want 1", catalogReads.Load())
	}
}

func TestR341AutoConfigCatalogSoftTimeoutAndBackgroundWarm(t *testing.T) {
	newPerkCatalog := func() gameplayPerkCatalogResponse {
		return gameplayPerkCatalogResponse{
			Styles:       []gameplayPerkStyle{{ID: 8000}},
			StatModSlots: defaultGameplayStatModSlots(),
		}
	}

	t.Run("LCU 装备全自带 Maps 时零次调用 loadStaticDescriptions", func(t *testing.T) {
		var ddragonCalls atomic.Int32
		provider := newChampionProvider()
		provider.patch = "16.16.1"
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			ddragonCalls.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":{}}`))}, nil
		})}

		client := &LCUClient{baseURL: "https://127.0.0.1", token: "fixture", http: &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-game-data/assets/v1/items.json":
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[{"id":3153,"name":"破败","maps":{"11":true,"12":true},"inStore":true,"displayInItemSets":true}]`))}, nil
			case "/lol-game-data/assets/v1/summoner-spells.json":
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[{"id":4,"name":"闪现","gameModes":["CLASSIC","ARAM"]}]`))}, nil
			default:
				return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		})}}

		a := &app{connected: true, lcu: client, champions: provider}
		key, _ := clientCatalogKey(client)
		a.perkCatalog = map[string]gameplayPerkCatalogCacheEntry{key: {payload: newPerkCatalog(), loadedAt: time.Now()}}

		got, err := a.loadAutoConfigCatalog(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ddragonCalls.Load() != 0 {
			t.Fatalf("ddragonCalls = %d, want 0 when LCU items already include maps", ddragonCalls.Load())
		}
		if len(got.Items) != 1 || !got.Items[0].Maps["11"] {
			t.Fatalf("items = %#v", got.Items)
		}
		a.autoConfig.Lock()
		cached := a.autoConfig.catalog != nil
		a.autoConfig.Unlock()
		if !cached {
			t.Fatal("complete LCU catalog was not cached")
		}
	})

	t.Run("缺 Maps 且远端静态描述慢响应 1.5s 时 350ms 软超时先返本地并后台预热补齐", func(t *testing.T) {
		var itemCalls atomic.Int32
		warmDone := make(chan struct{})
		var warmOnce sync.Once
		provider := newChampionProvider()
		provider.patch = "16.16.1"
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/cdn/16.16.1/data/zh_CN/item.json":
				itemCalls.Add(1)
				timer := time.NewTimer(1500 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				body := `{"data":{"3153":{"name":"破败王者之刃","gold":{"total":3200,"purchasable":true},"image":{"full":"3153.png"},"maps":{"11":true,"12":true}}}}`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			case "/cdn/16.16.1/data/zh_CN/summoner.json":
				body := `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			case "/cdn/16.16.1/data/zh_CN/runesReforged.json":
				body := `[{"id":8000,"name":"精密","icon":"perk.png","slots":[{"runes":[{"id":8005,"name":"强攻","icon":"p.png"}]}]}]`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		})}
		provider.diag = func(event map[string]any) {
			if event["event"] == "ddragon_item_purchasability_shape" {
				warmOnce.Do(func() { close(warmDone) })
			}
		}

		client := &LCUClient{baseURL: "https://127.0.0.1", token: "fixture", http: &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/lol-game-data/assets/v1/items.json":
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[{"id":3153,"name":"破败","inStore":true,"displayInItemSets":true}]`))}, nil
			case "/lol-game-data/assets/v1/summoner-spells.json":
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[{"id":4,"name":"闪现","gameModes":["CLASSIC","ARAM"]}]`))}, nil
			default:
				return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		})}}

		a := &app{connected: true, lcu: client, champions: provider}
		key, _ := clientCatalogKey(client)
		a.perkCatalog = map[string]gameplayPerkCatalogCacheEntry{key: {payload: newPerkCatalog(), loadedAt: time.Now()}}

		started := time.Now()
		first, err := a.loadAutoConfigCatalog(context.Background())
		elapsed := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		if elapsed > 450*time.Millisecond {
			t.Fatalf("first loadAutoConfigCatalog took %s, want <= 450ms soft timeout", elapsed)
		}
		if first.ItemsStatus != "ready" || first.SpellsStatus != "ready" || len(first.Items) != 1 || len(first.Spells) != 1 {
			t.Fatalf("first catalog did not return ready local LCU data: %#v", first)
		}
		if len(first.Items[0].Maps) != 0 {
			t.Fatalf("expected maps empty on soft timeout, got %#v", first.Items[0].Maps)
		}
		a.autoConfig.Lock()
		cachedAfterSoftTimeout := a.autoConfig.catalog != nil
		a.autoConfig.Unlock()
		if cachedAfterSoftTimeout {
			t.Fatal("soft-timeout catalog with missing maps must not be locked into long-lived cache")
		}

		// 等待后台单飞预热完成（写入 provider.static 缓存）。
		select {
		case <-warmDone:
		case <-time.After(3 * time.Second):
			t.Fatal("background static description warm did not complete")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			provider.mu.Lock()
			ready := len(provider.static) > 0
			provider.mu.Unlock()
			if ready {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		secondStart := time.Now()
		second, err := a.loadAutoConfigCatalog(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(secondStart) > 200*time.Millisecond {
			t.Fatalf("second loadAutoConfigCatalog took %s after warm completed", time.Since(secondStart))
		}
		if !second.Items[0].Maps["11"] || !second.Items[0].Maps["12"] {
			t.Fatalf("second catalog did not fill maps after warm: %#v", second.Items[0].Maps)
		}
		a.autoConfig.Lock()
		cachedAfterWarm := a.autoConfig.catalog != nil
		a.autoConfig.Unlock()
		if !cachedAfterWarm {
			t.Fatal("completed catalog after warm was not cached")
		}
		if calls := itemCalls.Load(); calls != 1 {
			t.Fatalf("DDragon item.json calls = %d, want 1 (single-flight background warm)", calls)
		}
	})
}

func TestR341TimelineUnsupportedQueueMemoPerClientAndInGameQuiet(t *testing.T) {
	t.Run("同连接记忆不支持 LCU 的队列直走 SGP 且换连接后重置", func(t *testing.T) {
		var lcuCalls atomic.Int32
		var sgpCalls atomic.Int32

		lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lcuCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/5003") {
				_, _ = w.Write([]byte(`{"frames":[{"events":[{"type":"ITEM_PURCHASED","participantId":1,"itemId":1055}]}]}`))
				return
			}
			// 斗魂/海斗等模式 LCU 时间线缺少 participantId，应触发 dataSourceModeUnsupported。
			_, _ = w.Write([]byte(`{"frames":[{"events":[{"type":"PAUSE_END","timestamp":1000}]}]}`))
		}))
		defer lcuServer.Close()

		sgpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sgpCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"json":{"frames":[{"events":[{"type":"ITEM_PURCHASED","participantId":1,"itemId":3153}]}]}}`))
		}))
		defer sgpServer.Close()

		client1 := &LCUClient{baseURL: lcuServer.URL, token: "fixture-1", http: lcuServer.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		client2 := &LCUClient{baseURL: lcuServer.URL, token: "fixture-2", http: lcuServer.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		defer clearLCUTimelineUnsupportedQueues(client1)
		defer clearLCUTimelineUnsupportedQueues(client2)

		sgp := newSGPProvider()
		sgp.http = sgpServer.Client()
		sgp.serverBases["HN1"] = sgpServer.URL
		sgp.token = "fixture-token"
		sgp.tokenAt = time.Now()
		sgp.tokenClient = client1

		a := &app{connected: true, lcu: client1, sgp: sgp}
		a.cacheMatchTagInput(gameplayMatch{GameID: 5001, QueueID: 1700, Participants: []gameplayParticipant{{reference: gameplayReference{ServerID: "HN1"}}}})
		a.cacheMatchTagInput(gameplayMatch{GameID: 5002, QueueID: 1700, Participants: []gameplayParticipant{{reference: gameplayReference{ServerID: "HN1"}}}})
		a.cacheMatchTagInput(gameplayMatch{GameID: 5003, QueueID: 420, Participants: []gameplayParticipant{{reference: gameplayReference{ServerID: "HN1"}}}})

		// 1. 首次请求队列 1700：探测 LCU 触发 lcu-mode-unsupported 并回退 SGP，同时记忆该队列。
		frames, source, attempts, fallbackReason, err := a.loadMatchTimelineCNDecision(context.Background(), client1, "HN1", 5001)
		if err != nil || len(frames) != 1 || source != dataSourceSGP || fallbackReason != "lcu-mode-unsupported" {
			t.Fatalf("first arena call: source=%q fallback=%q frames=%d err=%v attempts=%#v", source, fallbackReason, len(frames), err, attempts)
		}
		if lcuCalls.Load() != 1 || sgpCalls.Load() != 1 {
			t.Fatalf("after first arena call: lcuCalls=%d sgpCalls=%d", lcuCalls.Load(), sgpCalls.Load())
		}

		// 2. 同连接二次请求同队列 1700 的另一场对局：跳过无效 LCU 下载直走 SGP，并保留 fallbackReason。
		frames, source, attempts, fallbackReason, err = a.loadMatchTimelineCNDecision(context.Background(), client1, "HN1", 5002)
		if err != nil || len(frames) != 1 || source != dataSourceSGP || fallbackReason != "lcu-mode-unsupported" {
			t.Fatalf("second arena call: source=%q fallback=%q frames=%d err=%v attempts=%#v", source, fallbackReason, len(frames), err, attempts)
		}
		if lcuCalls.Load() != 1 || sgpCalls.Load() != 2 {
			t.Fatalf("second arena call should skip LCU: lcuCalls=%d sgpCalls=%d", lcuCalls.Load(), sgpCalls.Load())
		}

		// 3. 同连接请求不同队列 420：不受 1700 记忆影响，正常优先走 LCU。
		frames, source, _, fallbackReason, err = a.loadMatchTimelineCNDecision(context.Background(), client1, "HN1", 5003)
		if err != nil || len(frames) != 1 || source != dataSourceLCU || fallbackReason != "" {
			t.Fatalf("ranked call: source=%q fallback=%q frames=%d err=%v", source, fallbackReason, len(frames), err)
		}
		if lcuCalls.Load() != 2 || sgpCalls.Load() != 2 {
			t.Fatalf("ranked call counts: lcuCalls=%d sgpCalls=%d", lcuCalls.Load(), sgpCalls.Load())
		}

		// 4. 断连清空旧连接记忆，且换新 LCUClient 会话后重置。
		a.disconnectClient(client1, "test disconnect")
		if isLCUTimelineQueueUnsupported(client1, 1700) {
			t.Fatal("disconnectClient did not clear unsupported timeline queues for old client")
		}
		sgp.tokenClient = client2
		a.mu.Lock()
		a.lcu = client2
		a.connected = true
		a.mu.Unlock()
		frames, source, _, fallbackReason, err = a.loadMatchTimelineCNDecision(context.Background(), client2, "HN1", 5002)
		if err != nil || len(frames) != 1 || source != dataSourceSGP || fallbackReason != "lcu-mode-unsupported" {
			t.Fatalf("new client call: source=%q fallback=%q frames=%d err=%v", source, fallbackReason, len(frames), err)
		}
		if lcuCalls.Load() != 3 || sgpCalls.Load() != 3 {
			t.Fatalf("new client should re-probe LCU once: lcuCalls=%d sgpCalls=%d", lcuCalls.Load(), sgpCalls.Load())
		}
	})

	t.Run("未卡住客户端视图快速早退与对局活跃期判定", func(t *testing.T) {
		client := &LCUClient{region: "TENCENT", rsoPlatform: "HN1"}
		a := &app{
			connected:            true,
			lcu:                  client,
			identityReady:        true,
			eventStream:          true,
			summoner:             Summoner{PUUID: "self-ready"},
			selfReadinessClient:  client,
			selfReadinessAccount: "self-ready",
			selfSGPReady:         true,
		}
		// 已就绪且未处于卡住计时态：快速早退，不触发 currentClientView。
		if a.shouldCheckStuckClientView(client) {
			t.Fatal("ready client with zero clientViewStuckSince should fast-skip view recovery")
		}
		// SGP 尚未就绪（真正可能卡住）：允许进入 recoverStuckClientView。
		a.selfSGPReady = false
		if !a.shouldCheckStuckClientView(client) {
			t.Fatal("non-ready client with identityReady+eventStream must run stuck view check")
		}
		// 已进入卡住计时态后即使恢复 ready 也必须进入以清空 clientViewStuckSince。
		a.selfSGPReady = true
		a.clientViewStuckSince = time.Now().Add(-2 * time.Second)
		if !a.shouldCheckStuckClientView(client) {
			t.Fatal("active stuck timer must enter recoverStuckClientView to clear state")
		}

		for _, phase := range []string{"GameStart", "InProgress", "Reconnect"} {
			a.gameplayFlow.mu.Lock()
			a.gameplayFlow.client = client
			a.gameplayFlow.phase = phase
			a.gameplayFlow.mu.Unlock()
			if !a.isClientInActiveGame(client) {
				t.Fatalf("phase %s should be treated as active game", phase)
			}
		}
		for _, phase := range []string{"Lobby", "ChampSelect", "WaitingForStats", "EndOfGame"} {
			a.gameplayFlow.mu.Lock()
			a.gameplayFlow.client = client
			a.gameplayFlow.phase = phase
			a.gameplayFlow.mu.Unlock()
			if a.isClientInActiveGame(client) {
				t.Fatalf("phase %s should not be treated as active game", phase)
			}
		}
	})
}
