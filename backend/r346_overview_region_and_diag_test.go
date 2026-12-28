package main

import (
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

// r346BuildCrossServerCNFixture 构造“本机在 HN1、目标好友在 HN10”的国服双 SGP 测试夹具。
func r346BuildCrossServerCNFixture(t *testing.T, initial_hn10_ids []int64, friend_server_id string) (
	*app, *sgpProvider, string, string, *sync.Mutex, *[]int64, *atomic.Int64, *atomic.Int64,
) {
	t.Helper()
	friend_puuid := strings.Repeat("f", 48)
	self_puuid := strings.Repeat("e", 48)
	var mu sync.Mutex
	hn10_games := append([]int64(nil), initial_hn10_ids...)
	var hn1_hits atomic.Int64
	var hn10_hits atomic.Int64

	hn1_sgp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hn1_hits.Add(1)
		http.Error(w, "unexpected HN1 SGP call for HN10 friend", http.StatusNotFound)
	}))
	t.Cleanup(hn1_sgp.Close)

	hn10_sgp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hn10_hits.Add(1)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/match-history-query/"):
			start, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			ids := append([]int64(nil), hn10_games...)
			end := start + count
			if end > len(ids) {
				end = len(ids)
			}
			if start > len(ids) {
				start = len(ids)
			}
			games := make([]map[string]any, 0, end-start)
			for _, id := range ids[start:end] {
				games = append(games, map[string]any{"json": r344MakeSGPGameJSON(friend_puuid, id, id%2 == 0)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"games": games})
		case strings.Contains(r.URL.Path, "/summoner-ledge/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"puuid": friend_puuid, "name": "黑色玫瑰好友", "profileIconId": 7, "level": 210, "privacy": "PUBLIC",
			}})
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"queues": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hn10_sgp.Close)

	lcu_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-game-queues/v1/queues":
			_, _ = w.Write([]byte(`[{"id":420,"name":"单双排","shortName":"单双排"}]`))
		case strings.Contains(r.URL.Path, "/champion-mastery"):
			_, _ = w.Write([]byte(`[]`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(lcu_server.Close)

	client := &LCUClient{
		baseURL:       lcu_server.URL,
		token:         "fixture-hn1",
		http:          lcu_server.Client(),
		platformProbe: true,
		region:        "TENCENT",
		rsoPlatform:   "HN1",
	}
	provider := newSGPProvider()
	provider.http = hn10_sgp.Client()
	provider.serverBases["HN1"] = hn1_sgp.URL
	provider.serverBases["HN10"] = hn10_sgp.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent-token", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess-token", time.Now(), client

	a := r175App(t)
	a.connected = true
	a.lcu = client
	a.summoner = Summoner{PUUID: self_puuid, GameName: "艾欧尼亚本人", TagLine: "1001"}
	a.sgp = provider
	a.overviewQueries = newOverviewQueryCache()
	waitGameplaySeasonJobsBeforeCleanup(t, a)

	friend_ref := a.registerGameplayReferenceDetails(gameplayReference{
		PlayerRef: friend_puuid,
		GameName:  "黑色玫瑰好友",
		TagLine:   "1010",
		ServerID:  friend_server_id,
	})
	return a, provider, friend_puuid, friend_ref, &mu, &hn10_games, &hn1_hits, &hn10_hits
}

// TestR346P8OverviewAndHistoryHeadRegionCNAndInvalid 验证 P8-2：
// overview 与 history-head 将 region="cn"/"CN" 等同国服留空处理并能拉取新增对局，其他无效 region 仍返回 400。
func TestR346P8OverviewAndHistoryHeadRegionCNAndInvalid(t *testing.T) {
	t.Run("region_cn_and_CN_succeed_on_overview_and_history_head", func(t *testing.T) {
		initial := make([]int64, 0, 20)
		for id := int64(1020); id >= 1001; id-- {
			initial = append(initial, id)
		}
		a, provider, other_puuid, public_ref, mu, upstream_games, _ := r344BuildSGPFixture(t, initial, nil)

		// 1. overview 携带 region:"cn" 返回 200。
		rec_overview_lower := httptest.NewRecorder()
		a.handleGameplayOverview(rec_overview_lower, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":"cn","count":20,"begIndex":0,"freshHistory":false}`, public_ref))))
		if rec_overview_lower.Code != http.StatusOK {
			t.Fatalf("overview region=cn status=%d body=%s", rec_overview_lower.Code, rec_overview_lower.Body.String())
		}
		var overview_resp map[string]any
		if err := json.Unmarshal(rec_overview_lower.Body.Bytes(), &overview_resp); err != nil {
			t.Fatal(err)
		}
		if gids := r344GameIDsFromMatches(t, overview_resp["matches"]); len(gids) != 20 || gids[0] != 1020 {
			t.Fatalf("overview region=cn matches = %v, want len=20 head=1020", gids)
		}
		if err := r281AwaitSeasonJobs(a, "r346 p8 cn overview", 1); err != nil {
			t.Fatal(err)
		}

		// 2. overview 携带 region:"CN" 返回 200。
		rec_overview_upper := httptest.NewRecorder()
		a.handleGameplayOverview(rec_overview_upper, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":" CN ","count":20,"begIndex":0,"freshHistory":false}`, public_ref))))
		if rec_overview_upper.Code != http.StatusOK {
			t.Fatalf("overview region=CN status=%d body=%s", rec_overview_upper.Code, rec_overview_upper.Body.String())
		}

		// 3. 上游新增 1021，history-head 携带 region:"cn" 拿到新对局。
		provider.mu.Lock()
		for k, entry := range provider.historyCache {
			entry.at = time.Now().Add(-4 * time.Minute)
			provider.historyCache[k] = entry
		}
		provider.mu.Unlock()
		a.invalidateOverviewPlayer(other_puuid)
		mu.Lock()
		*upstream_games = append([]int64{1021}, *upstream_games...)
		mu.Unlock()

		rec_head_lower := httptest.NewRecorder()
		a.handleGameplayHistoryHead(rec_head_lower, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":"cn","count":5,"matchFilter":"all","freshHistory":true}`, public_ref))))
		if rec_head_lower.Code != http.StatusOK {
			t.Fatalf("history-head region=cn status=%d body=%s", rec_head_lower.Code, rec_head_lower.Body.String())
		}
		var head_lower_resp map[string]any
		if err := json.Unmarshal(rec_head_lower.Body.Bytes(), &head_lower_resp); err != nil {
			t.Fatal(err)
		}
		if head_lower_resp["headScope"] != "full" || head_lower_resp["unchanged"] == true {
			t.Fatalf("history-head region=cn metadata mismatch: headScope=%v unchanged=%v", head_lower_resp["headScope"], head_lower_resp["unchanged"])
		}
		if gids := r344GameIDsFromMatches(t, head_lower_resp["matches"]); len(gids) == 0 || gids[0] != 1021 {
			t.Fatalf("history-head region=cn matches head = %v, want 1021", gids)
		}

		// 4. 上游再新增 1022，history-head 携带 region:"CN" 拿到新对局。
		a.invalidateOverviewPlayer(other_puuid)
		mu.Lock()
		*upstream_games = append([]int64{1022}, *upstream_games...)
		mu.Unlock()

		rec_head_upper := httptest.NewRecorder()
		a.handleGameplayHistoryHead(rec_head_upper, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
			strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":"CN","count":5,"matchFilter":"all","freshHistory":true}`, public_ref))))
		if rec_head_upper.Code != http.StatusOK {
			t.Fatalf("history-head region=CN status=%d body=%s", rec_head_upper.Code, rec_head_upper.Body.String())
		}
		var head_upper_resp map[string]any
		if err := json.Unmarshal(rec_head_upper.Body.Bytes(), &head_upper_resp); err != nil {
			t.Fatal(err)
		}
		if gids := r344GameIDsFromMatches(t, head_upper_resp["matches"]); len(gids) == 0 || gids[0] != 1022 {
			t.Fatalf("history-head region=CN matches head = %v, want 1022", gids)
		}
	})

	t.Run("invalid_regions_still_return_400", func(t *testing.T) {
		a, _, _, public_ref, _, _, _ := r344BuildSGPFixture(t, []int64{1020}, nil)
		for _, bad_region := range []string{"mars", "invalid", "xx"} {
			rec_ov := httptest.NewRecorder()
			a.handleGameplayOverview(rec_ov, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":%q,"count":20,"begIndex":0}`, public_ref, bad_region))))
			if rec_ov.Code != http.StatusBadRequest || !strings.Contains(rec_ov.Body.String(), "查询区服无效") {
				t.Fatalf("overview region=%q status=%d body=%q, want 400 查询区服无效", bad_region, rec_ov.Code, rec_ov.Body.String())
			}

			rec_head := httptest.NewRecorder()
			a.handleGameplayHistoryHead(rec_head, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","region":%q,"count":5,"freshHistory":true}`, public_ref, bad_region))))
			if rec_head.Code != http.StatusBadRequest || !strings.Contains(rec_head.Body.String(), "查询区服无效") {
				t.Fatalf("history-head region=%q status=%d body=%q, want 400 查询区服无效", bad_region, rec_head.Code, rec_head.Body.String())
			}
		}
	})
}

// TestR346P8CrossServerCNFriendOverviewAndHistoryHead 验证 P8-3：
// 客户端在 HN1，查询 HN10 好友（带 serverId:"HN10" + region:"cn" 或 ""）时，
// overview 与 history-head 均路由到 HN10 SGP 节点且绝不误路由到 HN1。
func TestR346P8CrossServerCNFriendOverviewAndHistoryHead(t *testing.T) {
	cases := []struct {
		name             string
		region           string
		friend_server_id string
	}{
		{name: "unscoped_friend_ref_with_region_cn", region: "cn", friend_server_id: ""},
		{name: "unscoped_friend_ref_with_empty_region", region: "", friend_server_id: ""},
		{name: "scoped_hn10_ref_with_region_cn", region: "CN", friend_server_id: "HN10"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			initial := make([]int64, 0, 20)
			for id := int64(2020); id >= 2001; id-- {
				initial = append(initial, id)
			}
			a, provider, friend_puuid, friend_ref, mu, hn10_games, hn1_hits, hn10_hits := r346BuildCrossServerCNFixture(t, initial, tc.friend_server_id)

			// 1. overview 路由到 HN10 SGP。
			rec_ov := httptest.NewRecorder()
			a.handleGameplayOverview(rec_ov, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN10","region":%q,"count":20,"begIndex":0,"freshHistory":false}`, friend_ref, tc.region))))
			if rec_ov.Code != http.StatusOK {
				t.Fatalf("cross-server overview status=%d body=%s", rec_ov.Code, rec_ov.Body.String())
			}
			var ov_resp map[string]any
			if err := json.Unmarshal(rec_ov.Body.Bytes(), &ov_resp); err != nil {
				t.Fatal(err)
			}
			player_obj, _ := ov_resp["player"].(map[string]any)
			if player_obj["serverId"] != "HN10" {
				t.Fatalf("overview player.serverId = %#v, want HN10", player_obj["serverId"])
			}
			if gids := r344GameIDsFromMatches(t, ov_resp["matches"]); len(gids) != 20 || gids[0] != 2020 {
				t.Fatalf("cross-server overview matches = %v, want len=20 head=2020", gids)
			}
			if err := r281AwaitSeasonJobs(a, "r346 p8 cross-server "+tc.name, 1); err != nil {
				t.Fatal(err)
			}
			if hn1_hits.Load() != 0 || hn10_hits.Load() == 0 {
				t.Fatalf("overview SGP routing mismatch: hn1_hits=%d hn10_hits=%d", hn1_hits.Load(), hn10_hits.Load())
			}

			// 2. HN10 上游新增对局 2021，history-head 路由到 HN10 SGP 并拿到新局。
			returned_ref, _ := player_obj["playerRef"].(string)
			if returned_ref == "" {
				returned_ref = friend_ref
			}
			provider.mu.Lock()
			for k, entry := range provider.historyCache {
				entry.at = time.Now().Add(-4 * time.Minute)
				provider.historyCache[k] = entry
			}
			provider.mu.Unlock()
			a.invalidateOverviewPlayer(friend_puuid)
			mu.Lock()
			*hn10_games = append([]int64{2021}, *hn10_games...)
			mu.Unlock()
			before_hn10 := hn10_hits.Load()

			rec_head := httptest.NewRecorder()
			a.handleGameplayHistoryHead(rec_head, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head",
				strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN10","region":%q,"count":5,"matchFilter":"all","freshHistory":true}`, returned_ref, tc.region))))
			if rec_head.Code != http.StatusOK {
				t.Fatalf("cross-server history-head status=%d body=%s", rec_head.Code, rec_head.Body.String())
			}
			var head_resp map[string]any
			if err := json.Unmarshal(rec_head.Body.Bytes(), &head_resp); err != nil {
				t.Fatal(err)
			}
			if head_resp["headScope"] != "full" || head_resp["unchanged"] == true {
				t.Fatalf("cross-server history-head metadata mismatch: headScope=%v unchanged=%v", head_resp["headScope"], head_resp["unchanged"])
			}
			if head_player, _ := head_resp["player"].(map[string]any); head_player["serverId"] != "HN10" {
				t.Fatalf("history-head player.serverId = %#v, want HN10", head_player["serverId"])
			}
			if gids := r344GameIDsFromMatches(t, head_resp["matches"]); len(gids) != 20 || gids[0] != 2021 {
				t.Fatalf("cross-server history-head matches = %v, want len=20 head=2021", gids)
			}
			if hn1_hits.Load() != 0 || hn10_hits.Load() <= before_hn10 {
				t.Fatalf("history-head SGP routing mismatch: hn1_hits=%d hn10_hits=%d (before=%d)", hn1_hits.Load(), hn10_hits.Load(), before_hn10)
			}
		})
	}
}

// TestR346P7ClientDiagnosticLocalRequestPathSanitization 验证 P7：
// local_request_client 与 champselect_request_client 支持脱敏后的静态 /api/... path；
// 含查询串、玩家标识、数字 ID、超长或非 /api/ 前缀的非法 path 被静默丢弃且绝不返回 400 或泄漏隐私。
func TestR346P7ClientDiagnosticLocalRequestPathSanitization(t *testing.T) {
	t.Run("valid_static_api_paths_recorded", func(t *testing.T) {
		valid_cases := []struct {
			event string
			body  string
			want  string
		}{
			{
				event: "local_request_client",
				body:  `{"event":"local_request_client","reason":"failed","endpoint":"gameplay","path":"/api/gameplay/draft-coach","httpStatus":400,"errorKind":"http","durationMs":12}`,
				want:  "/api/gameplay/draft-coach",
			},
			{
				event: "local_request_client",
				body:  `{"event":"local_request_client","reason":"failed","endpoint":"gameplay","path":"/api/gameplay/history-head","httpStatus":400,"errorKind":"http","durationMs":18}`,
				want:  "/api/gameplay/history-head",
			},
			{
				event: "local_request_client",
				body:  `{"event":"local_request_client","reason":"complete","endpoint":"gameplay","path":"/api/gameplay/overview","httpStatus":200,"errorKind":"none","count":4,"durationMs":40,"durationP50Ms":20,"durationP95Ms":38}`,
				want:  "/api/gameplay/overview",
			},
			{
				event: "champselect_request_client",
				body:  `{"event":"champselect_request_client","reason":"failed","endpoint":"champselect","path":"/api/gameplay/draft-coach","requestId":9,"httpStatus":400,"errorKind":"http","durationMs":15}`,
				want:  "/api/gameplay/draft-coach",
			},
		}
		for _, tc := range valid_cases {
			instance := newR127DiagnosticApp(t)
			code := r127PostDiagnostic(t, instance, tc.body)
			if code != http.StatusNoContent {
				t.Fatalf("event=%s path=%s status=%d, want 204", tc.event, tc.want, code)
			}
			events := r127DiagnosticEvents(t, instance)
			r127AssertNoRejection(t, events)
			if len(events) != 1 {
				t.Fatalf("event=%s events=%#v, want 1", tc.event, events)
			}
			if events[0]["path"] != tc.want {
				t.Fatalf("event=%s path=%#v, want %q (event=%#v)", tc.event, events[0]["path"], tc.want, events[0])
			}
		}
	})

	t.Run("invalid_or_sensitive_paths_silently_dropped_without_400", func(t *testing.T) {
		bad_paths := []struct {
			raw    string
			secret string
		}{
			{raw: "/api/gameplay/overview?puuid=secret-player-id", secret: "secret-player-id"},
			{raw: "/secret?token=private", secret: "private"},
			{raw: "/api/gameplay/matches/1234567890", secret: "1234567890"},
			{raw: "/api/gameplay/player/player_0123456789abcdef0123456789abcdef", secret: "player_"},
			{raw: "/api/gameplay/puuid/a1b2c3d4-e5f6-7890-abcd-ef1234567890", secret: "a1b2c3d4"},
			{raw: "/api/gameplay/Faker", secret: "Faker"},
			{raw: "/api/gameplay//overview", secret: "//overview"},
			{raw: "/api/" + strings.Repeat("a", 60), secret: strings.Repeat("a", 20)},
		}
		for _, tc := range bad_paths {
			instance := newR127DiagnosticApp(t)
			body := fmt.Sprintf(`{"event":"local_request_client","reason":"failed","endpoint":"gameplay","path":%q,"httpStatus":400,"errorKind":"http"}`, tc.raw)
			code := r127PostDiagnostic(t, instance, body)
			if code != http.StatusNoContent {
				t.Fatalf("bad path=%q status=%d, want 204 (must drop silently, never 400)", tc.raw, code)
			}
			events := r127DiagnosticEvents(t, instance)
			r127AssertNoRejection(t, events)
			if len(events) != 1 {
				t.Fatalf("bad path=%q events=%#v, want 1", tc.raw, events)
			}
			if _, exists := events[0]["path"]; exists {
				t.Fatalf("bad path=%q should be dropped, got event=%#v", tc.raw, events[0])
			}
			encoded, err := json.Marshal(events[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), tc.secret) {
				t.Fatalf("bad path=%q leaked %q in %s", tc.raw, tc.secret, encoded)
			}
		}
	})
}

// TestR346P8OverviewReloadReasonFailureDiagnosticsAllowlist 验证 P8-5：
// overview_reload_reason 放行 http_status、扩展后的 error_kind 及 region_kind，合法值返回 204 并落盘，非法值返回 400。
func TestR346P8OverviewReloadReasonFailureDiagnosticsAllowlist(t *testing.T) {
	t.Run("valid_failure_diagnostic_fields_return_204", func(t *testing.T) {
		error_kinds := []string{"none", "timeout", "backoff_skipped", "no_response", "not_found", "http", "network", "rate-limited", "other"}
		region_kinds := []string{"none", "cn", "riot"}
		http_statuses := []int{0, 400, 429, 500, 599}
		for i, err_kind := range error_kinds {
			reg_kind := region_kinds[i%len(region_kinds)]
			status_code := http_statuses[i%len(http_statuses)]
			instance := newR127DiagnosticApp(t)
			body := fmt.Sprintf(
				`{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"result":"error","http_status":%d,"error_kind":%q,"region_kind":%q}}`,
				status_code, err_kind, reg_kind,
			)
			code := r127PostDiagnostic(t, instance, body)
			if code != http.StatusNoContent {
				t.Fatalf("valid payload (status=%d err=%q region=%q) returned %d, want 204", status_code, err_kind, reg_kind, code)
			}
			events := r127DiagnosticEvents(t, instance)
			r127AssertNoRejection(t, events)
			if len(events) != 1 {
				t.Fatalf("events=%#v, want 1", events)
			}
			ev := events[0]
			if ev["event"] != "overview_reload_reason" || ev["http_status"] != float64(status_code) || ev["error_kind"] != err_kind || ev["region_kind"] != reg_kind {
				t.Fatalf("recorded event mismatch: got %#v", ev)
			}
		}
	})

	t.Run("invalid_failure_diagnostic_fields_return_400", func(t *testing.T) {
		invalid_bodies := []struct {
			name string
			body string
		}{
			{name: "region_kind_secret", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"region_kind":"secret"}}`},
			{name: "region_kind_kr", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"region_kind":"kr"}}`},
			{name: "region_kind_empty", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"region_kind":""}}`},
			{name: "region_kind_number", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"region_kind":1}}`},
			{name: "http_status_negative", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"http_status":-1}}`},
			{name: "http_status_600", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"http_status":600}}`},
			{name: "http_status_float", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"http_status":400.5}}`},
			{name: "http_status_string", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"http_status":"400"}}`},
			{name: "error_kind_invalid", body: `{"event":"overview_reload_reason","reason":"friend-game-ended","r278":{"error_kind":"secret_error"}}`},
		}
		for _, tc := range invalid_bodies {
			instance := newR127DiagnosticApp(t)
			code := r127PostDiagnostic(t, instance, tc.body)
			if code != http.StatusBadRequest {
				t.Fatalf("%s returned %d, want 400", tc.name, code)
			}
		}
	})
}
