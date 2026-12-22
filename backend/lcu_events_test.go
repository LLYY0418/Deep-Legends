package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestLCUEventRefreshScopes(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{uri: "/lol-champions/v1/inventories/123", want: "collection"},
		{uri: "/lol-champion-mastery/v1/player/123", want: "collection"},
		{uri: "/lol-inventory/v2/inventory/CHAMPION_SKIN", want: "collection"},
		{uri: "/lol-summoner/v1/current-summoner", want: "summoner"},
		{uri: "/lol-summoner/v1/current-summoner/summoner-profile", want: "summoner-profile"},
		{uri: "/lol-chat/v1/me", want: ""},
		{uri: "/lol-loot/v1/player-loot-map/item", want: "account"},
		{uri: "/lol-rewards/v1/grants/1", want: "account"},
	}
	for _, test := range tests {
		t.Run(test.uri, func(t *testing.T) {
			if got := lcuEventRefreshScope(LCUEvent{URI: test.uri}); got != test.want {
				t.Fatalf("lcuEventRefreshScope(%q) = %q, want %q", test.uri, got, test.want)
			}
		})
	}
}

func TestLCUEventStreamAcceptsMessageAboveOneMiB(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		large := map[string]any{"uri": "/test/large", "eventType": "Update", "data": map[string]string{"payload": strings.Repeat("x", 2*1024*1024)}}
		if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", large}); err != nil {
			return
		}
		if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", map[string]any{"uri": "/test/after-large", "eventType": "Update", "data": map[string]any{"ok": true}}}); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)

	host, portText, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("TLS websocket fixture address = %q, err=%v", server.URL, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	client := &LCUClient{port: port, token: "test-token"}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{}, 1)
	events := make(chan LCUEvent, 2)
	errorsSeen := make(chan error, 1)
	go func() {
		errorsSeen <- client.ListenEvents(ctx, func() { ready <- struct{}{} }, func(event LCUEvent) { events <- event })
	}()

	if !r287WaitSelect(t, "backend/lcu_events_test.go:81 wait", 3*time.Second, func(r287Deadline <-chan time.Time) bool {
		select {
		case <-ready:
			return true
		case err := <-errorsSeen:
			t.Fatalf("event stream failed before ready: %v", err)
			return true
		case <-r287Deadline:
			return false
		}
	}) {
		t.Fatal("event stream did not become ready")
	}
	for _, want := range []string{"/test/large", "/test/after-large"} {
		if !r287WaitSelect(t, "backend/lcu_events_test.go:89 wait", 3*time.Second, func(r287Deadline <-chan time.Time) bool {
			select {
			case event := <-events:
				if event.URI != want {
					t.Fatalf("event URI = %q, want %q", event.URI, want)
				}
				return true
			case err := <-errorsSeen:
				t.Fatalf("event stream dropped while reading %q: %v", want, err)
				return true
			case <-r287Deadline:
				return false
			}
		}) {
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	cancel()
	if !r287WaitSelect(t, "backend/lcu_events_test.go:101 wait", 3*time.Second, func(r287Deadline <-chan time.Time) bool {
		select {
		case err := <-errorsSeen:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ListenEvents after cancel = %v", err)
			}
			return true
		case <-r287Deadline:
			return false
		}
	}) {
		t.Fatal("event stream did not stop after cancel")
	}
}

func TestLCUEventStreamReadLimitReportsRecentTopURIs(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		large := map[string]any{"uri": "/lol-test/v1/recent-large", "eventType": "Update", "data": map[string]string{"payload": strings.Repeat("x", 2*1024*1024)}}
		if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", large}); err != nil {
			return
		}
		oversize := map[string]any{"uri": "/lol-test/v1/oversize", "eventType": "Update", "data": map[string]string{"payload": strings.Repeat("y", 9*1024*1024)}}
		if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", oversize}); err != nil {
			return
		}
		after := map[string]any{"uri": "/lol-test/v1/after-oversize", "eventType": "Update", "data": map[string]any{"ok": true}}
		if err := conn.WriteJSON([]any{8, "OnJsonApiEvent", after}); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)

	_, portText, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	client := &LCUClient{port: port, token: "test-token"}
	type skipInfo struct {
		reason string
		uri    string
		size   int64
	}
	skipped := make(chan skipInfo, 4)
	client.setEventStreamHooks(nil, func(reason, uri string, size int64) {
		skipped <- skipInfo{reason: reason, uri: uri, size: size}
	})
	defer client.setEventStreamHooks(nil, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan LCUEvent, 4)
	errorsSeen := make(chan error, 1)
	go func() {
		errorsSeen <- client.ListenEvents(ctx, nil, func(event LCUEvent) { events <- event })
	}()
	for _, want := range []string{"/lol-test/v1/recent-large", "/lol-test/v1/after-oversize"} {
		if !r287WaitSelect(t, "backend/lcu_events_test.go:145 wait", 5*time.Second, func(r287Deadline <-chan time.Time) bool {
			select {
			case event := <-events:
				if event.URI != want {
					t.Fatalf("event URI = %q, want %q", event.URI, want)
				}
				return true
			case err := <-errorsSeen:
				t.Fatalf("stream dropped instead of skipping oversize message: %v", err)
				return true
			case <-r287Deadline:
				return false
			}
		}) {
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	if !r287WaitSelect(t, "backend/lcu_events_test.go:155 wait", 3*time.Second, func(r287Deadline <-chan time.Time) bool {
		select {
		case info := <-skipped:
			if info.reason != "oversize" || info.uri != "/lol-test/v1/oversize" || info.size <= 9*1024*1024 {
				t.Fatalf("unexpected skip diagnostic: %+v", info)
			}
			return true
		case <-r287Deadline:
			return false
		}
	}) {
		t.Fatal("oversized event skip diagnostic was not recorded")
	}
	cancel()
}

func TestLCUEventStreamFiltersUnusedURIWithoutBuffering(t *testing.T) {
	// 构造 uri 在前的 512KB 无关事件，验证流式读取在开头识别后直接丢弃且不返回 payload。
	raw := `[8,"OnJsonApiEvent",{"uri":"/lol-unused/v1/blob","eventType":"Update","data":"` + strings.Repeat("a", 512*1024) + `"}]`
	data, skipped, reason, uri, total, err := readLCUEventFrame(strings.NewReader(raw), 64*1024, 2*1024*1024, isObservedLCUEventURI)
	if err != nil {
		t.Fatalf("readLCUEventFrame err = %v", err)
	}
	if !skipped || reason != "filtered" || uri != "/lol-unused/v1/blob" || len(data) != 0 || total != int64(len(raw)) {
		t.Fatalf("unexpected filtered result: skipped=%v reason=%q uri=%q len=%d total=%d", skipped, reason, uri, len(data), total)
	}
}

func TestLCUEventStreamDisconnectsAboveDiscardLimit(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		huge := map[string]any{"uri": "/lol-test/v1/huge", "eventType": "Update", "data": map[string]string{"payload": strings.Repeat("z", 300*1024)}}
		_ = conn.WriteJSON([]any{8, "OnJsonApiEvent", huge})
	}))
	t.Cleanup(server.Close)

	_, portText, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	client := &LCUClient{port: port, token: "test-token"}
	err = client.listenEventsWithOptions(t.Context(), nil, nil, lcuEventStreamOptions{
		maxBytes:     64 * 1024,
		discardLimit: 256 * 1024,
	})
	if eventStreamDropReason(err) != "read-limit" {
		t.Fatalf("expected read-limit drop above discardLimit, got err=%v reason=%q", err, eventStreamDropReason(err))
	}
}

func TestCollectionDebounceOnlyMarksDirty(t *testing.T) {
	updates := make(chan string, 1)
	a := &app{eventSubscribers: map[chan string]struct{}{updates: {}}}
	accountRefreshes := 0
	fullRefreshes := 0
	ok := a.handleDebouncedRefreshScope(
		nil,
		"collection",
		func(*LCUClient) { accountRefreshes++ },
		func(*LCUClient) bool { fullRefreshes++; return true },
	)
	if !ok {
		t.Fatal("collection scope unexpectedly failed")
	}
	if accountRefreshes != 0 || fullRefreshes != 0 {
		t.Fatalf("collection scope refreshed account=%d full=%d, want both 0", accountRefreshes, fullRefreshes)
	}
	a.mu.RLock()
	dirty, dirtyAt := a.collectionDirty, a.collectionDirtyAt
	a.mu.RUnlock()
	if !dirty || dirtyAt.IsZero() {
		t.Fatalf("collection dirty state = %v at %v", dirty, dirtyAt)
	}
	select {
	case event := <-updates:
		if event != "collection-dirty" {
			t.Fatalf("event = %q, want collection-dirty", event)
		}
	default:
		t.Fatal("collection-dirty event was not broadcast")
	}
}

func TestDebouncedAccountAndCollectionScopesPreserveBothActions(t *testing.T) {
	for _, scopes := range [][]string{{"account", "collection"}, {"collection", "account"}} {
		merged := ""
		for _, scope := range scopes {
			merged = mergeDebouncedRefreshScope(merged, scope)
		}
		if merged != "account+collection" {
			t.Fatalf("merge %v = %q, want account+collection", scopes, merged)
		}
		a := &app{eventSubscribers: make(map[chan string]struct{})}
		accountRefreshes := 0
		fullRefreshes := 0
		if !a.handleDebouncedRefreshScope(
			nil,
			merged,
			func(*LCUClient) { accountRefreshes++ },
			func(*LCUClient) bool { fullRefreshes++; return true },
		) {
			t.Fatalf("merged scope %v unexpectedly failed", scopes)
		}
		if !a.collectionDirty || accountRefreshes != 1 || fullRefreshes != 0 {
			t.Fatalf("merged scope %v: dirty=%v account=%d full=%d", scopes, a.collectionDirty, accountRefreshes, fullRefreshes)
		}
	}
	if got := mergeDebouncedRefreshScope("account+collection", "full"); got != "full" {
		t.Fatalf("full scope must dominate a merged pending scope, got %q", got)
	}
}

func TestSuccessfulSnapshotCommitClearsOnlyExistingCollectionDirtyState(t *testing.T) {
	refreshStartedAt := time.Now()
	a := &app{collectionDirty: true, collectionDirtyAt: refreshStartedAt.Add(-time.Second)}
	a.mu.Lock()
	a.snapshotReady = true
	a.clearCollectionDirtyThroughLocked(refreshStartedAt)
	a.mu.Unlock()
	if a.collectionDirty || !a.collectionDirtyAt.IsZero() {
		t.Fatalf("successful snapshot commit left dirty state: dirty=%v at=%v", a.collectionDirty, a.collectionDirtyAt)
	}

	newEventAt := refreshStartedAt.Add(time.Second)
	a.collectionDirty = true
	a.collectionDirtyAt = newEventAt
	a.mu.Lock()
	a.clearCollectionDirtyThroughLocked(refreshStartedAt)
	a.mu.Unlock()
	if !a.collectionDirty || !a.collectionDirtyAt.Equal(newEventAt) {
		t.Fatalf("refresh cleared a newer collection event: dirty=%v at=%v", a.collectionDirty, a.collectionDirtyAt)
	}
}

func TestRefreshWithClientSuccessClearsCollectionDirty(t *testing.T) {
	type catalogEntry struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		ChampionID int64  `json:"championId"`
		Owned      bool   `json:"owned"`
	}
	catalog := make([]catalogEntry, 0, 1000)
	champions := make([]map[string]any, 0, 100)
	const targetID int64 = 1001
	targetName := "测试奖池皮肤"
	for championID := int64(1); championID <= 100; championID++ {
		champions = append(champions, map[string]any{"id": championID, "owned": true})
		for offset := int64(0); offset < 10; offset++ {
			id := championID*1000 + offset
			name := fmt.Sprintf("测试皮肤 %d-%d", championID, offset)
			if id == targetID {
				name = targetName
			}
			catalog = append(catalog, catalogEntry{ID: id, Name: name, ChampionID: championID, Owned: id == targetID})
		}
	}
	catalogJSON, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	championsJSON, err := json.Marshal(champions)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/lol-summoner/v1/current-summoner":
			_, _ = w.Write([]byte(`{"summonerId":1,"puuid":"test-puuid","gameName":"测试玩家"}`))
		case r.URL.Path == "/lol-game-data/assets/v1/skins.json":
			_, _ = w.Write(catalogJSON)
		case strings.HasSuffix(r.URL.Path, "/skins-minimal"):
			_, _ = w.Write(catalogJSON)
		case strings.HasSuffix(r.URL.Path, "/champions-minimal"):
			_, _ = w.Write(championsJSON)
		case strings.HasPrefix(r.URL.Path, "/lol-champion-mastery/v1/"):
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/lol-summoner/v1/current-summoner/summoner-profile":
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/lol-loot/v1/player-loot-map":
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/lol-inventory/v1/wallet/lol_blessing_token":
			_, _ = w.Write([]byte(`0`))
		case r.URL.Path == "/lol-rewards/v1/grants":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := &LCUClient{baseURL: server.URL, token: "test-token", http: server.Client()}
	pool := PoolManifest{ID: "test", Names: []string{targetName}, Entries: []PoolEntry{{ID: targetID, Name: targetName}}, Hash: "test-hash"}
	a := &app{
		collectionDirty:   true,
		collectionDirtyAt: time.Now().Add(-time.Second),
		poolID:            pool.ID,
		pools:             map[string]PoolManifest{pool.ID: pool},
		eventSubscribers:  make(map[chan string]struct{}),
	}
	if alive := a.refreshWithClient(client); !alive {
		t.Fatal("successful fixture was treated as a dead client")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.snapshotReady || a.collectionDirty || !a.collectionDirtyAt.IsZero() {
		t.Fatalf("successful refresh state: ready=%v dirty=%v dirtyAt=%v error=%q", a.snapshotReady, a.collectionDirty, a.collectionDirtyAt, a.lastError)
	}
}

func TestStatusReportsCollectionDirty(t *testing.T) {
	a := &app{connected: true, collectionDirty: true}
	recorder := httptest.NewRecorder()
	a.handleStatus(recorder, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d", recorder.Code)
	}
	var response statusResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.CollectionDirty {
		t.Fatalf("status omitted collectionDirty=true: %s", recorder.Body.String())
	}
}
