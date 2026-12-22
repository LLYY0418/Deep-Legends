package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClientDiagnosticAcceptsMultipleEventWhitelists(t *testing.T) {
	for event, reasons := range clientDiagnosticEvents {
		for reason := range reasons {
			recorder := httptest.NewRecorder()
			body := `{"event":"` + event + `","reason":"` + reason + `","key":"13:middle:CLASSIC:11:4-12","championId":13,"queueId":420,"position":"MID"}`

			if event == "arena_recommendation_timing" {
				body = `{"event":"arena_recommendation_timing","reason":"rendered","arenaTiming":{"locked_at":-5000,"prewarm_started_at":-5000,"prewarm_ready_at":-3000,"in_progress_at":0,"rendered_at":150,"source":"YOUR.GG aggregate","cache_hit":true,"hedged":false}}`
			}
			if event == "rank_record_state" || event == "rank_record_final_state" {
				body = `{"event":"` + event + `","reason":"` + reason + `","queue":"solo","state":"` + reason + `","source":"season","cause":"initial","render_seq":1}`
			}
			if event == "rank_record_downgrade_blocked" {
				body = `{"event":"` + event + `","reason":"retained","queue":"solo","source":"season"}`
			}
			if event == "rank_record_fill_retry" {
				body = `{"event":"` + event + `","reason":"` + reason + `","result":"` + reason + `","attempt":1}`
			}
			if event == "ranked_record_resolved" {
				body = `{"event":"` + event + `","reason":"resolved","branch":"normal","queue":"solo","filled_by":"season"}`
			}
			if event == "match_filter_view" {
				body = `{"event":"match_filter_view","reason":"render","source":"view-cache","filter":"all"}`
			}
			if event == "overview_subpage_open" {
				body = `{"event":"overview_subpage_open","reason":"open","page":"masteries","from":"dialog","ok":true}`
			}
			if event == "client_view_client" {
				body = `{"event":"client_view_client","action":"applied","reason":"` + reason + `","state":"ready","generation":2,"rejectionReason":"new-generation"}`
			}
			if event == "ui_zoom_state" {
				body = `{"event":"ui_zoom_state","reason":"applied","mode":"auto","multiplier":1,"windowWidth":1280,"windowHeight":900,"screenWidth":1920,"screenHeight":1080,"devicePixelRatio":1}`
			}
			if event == "blocking_state_client" || event == "automatic_read_client" {
				body = `{"event":"` + event + `","reason":"` + reason + `","source":"direct"}`
			}
			if event == "collection_render_client" {
				body = `{"event":"` + event + `","reason":"` + reason + `","view":"owned","itemCount":1183,"keptVisible":true}`
			}
			if event == "gameflow_phase_client" {
				body = `{"event":"gameflow_phase_client","reason":"batch","observations":[{"reason":"received","phase":"InProgress","source":"poll","gameId":8980574903}]}`
			}
			if event == "license_window_state" {
				body = `{"event":"license_window_state","reason":"transition","licenseWindow":{"fromState":"ACTIVE","toState":"REVOKED","requestedContent":{"width":700,"height":470},"actualContent":{"width":700,"height":470},"displayScale":1}}`
			}
			if event == "overview_dirty_rescan" {
				body = `{"event":"` + event + `","reason":"` + reason + `","attempt":1,"filter":"flex","finished_game_id":"9014822625","finished_queue_id":2400,"expected_present":false,"outcome":"` + reason + `","since_end_ms":7000}`
			}
			if event == "summoner_copy" {
				body = `{"event":"summoner_copy","reason":"` + reason + `","ok":true,"method":"browser"}`
			}
			if event == "overview_card_ready" {
				body = `{"event":"overview_card_ready","reason":"ready","card":"champions","source":"snapshot","durationMs":150}`
			}
			if event == "browser_cold_requests_client" {
				body = `{"event":"browser_cold_requests_client","reason":"sample","startedAt":1,"count":-1,"resourceCount":0,"timingAvailable":false,"windowElapsed":true}`
			}
			if event == "champion_detail_restore" {
				body = `{"event":"champion_detail_restore","reason":"open","championRestore":{"source":"user","mode":"ranked","championId":13}}`
			}
			if event == "equipment_fit_layout" {
				body = `{"event":"equipment_fit_layout","reason":"` + reason + `","equipmentFit":{"shop_height":398,"bottom_gap":24}}`
			}
			if event == "rune_fit_layout" {
				body = `{"event":"rune_fit_layout","reason":"` + reason + `","runeFit":{"width":997,"height":514,"scale":1.2,"f":1.4,"bottom_gap":24}}`
			}
			if event == "window_resize_trace" {
				body = `{"event":"window_resize_trace","reason":"` + reason + `","resizeTrace":{"drag":1,"sample":1,"zoom":1,"innerWidth":858}}`
			}
			if event == "filter_action_client" {
				body = `{"event":"` + event + `","reason":"` + reason + `","r278":{"action":"` + reason + `","rows_loaded":1000,"rows_rendered":20,"click_to_paint_ms":25,"longtask_ms":0}}`
			}
			if event == "mayhem_augment_detail_client" {
				body = `{"event":"` + event + `","reason":"read","r278":{"augment_id":1,"source":"cache","ms":0,"result":"ok"}}`
			}
			if event == "rune_row_fill" {
				body = `{"event":"` + event + `","reason":"` + reason + `","source":"specialist","rowOrdinal":1,"attempts":1,"elapsedMs":120,"lastError":"","visible":true}`
			}
			request := httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body))
			(&app{}).handleClientDiagnostic(recorder, request)
			if recorder.Code != http.StatusNoContent {
				t.Fatalf("whitelisted event=%q reason=%q returned %d: %s", event, reason, recorder.Code, recorder.Body.String())
			}
		}
	}

	for name, body := range map[string]string{
		"unknown event":  `{"event":"other","reason":"cached"}`,
		"unknown reason": `{"event":"specialist_runes_client_skip","reason":"key-missing-permanent"}`,
		"unknown field":  `{"event":"specialist_runes_client_skip","reason":"cached","playerRef":"private"}`,
	} {
		recorder := httptest.NewRecorder()
		(&app{}).handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s returned %d, want 400", name, recorder.Code)
		}
	}
}

func TestClientDiagnosticRejectsAndLogsUnknownEvent(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"future_event","reason":"cached"}`)))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown event status = %d, want 400", recorder.Code)
	}
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != "client_diagnostic_rejected" || event["reason"] != "unknown-event" || event["raw_event"] != "future_event" {
		t.Fatalf("rejection event = %#v", event)
	}
}

func TestClientDiagnosticTruncatesKeyBeforeWriting(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	key := strings.Repeat("k", clientDiagnosticTextLimit+20)
	recorder := httptest.NewRecorder()
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"live_recommendations_skip","reason":"cached","key":"`+key+`"}`)))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if got := event["key"].(string); len([]rune(got)) != clientDiagnosticTextLimit {
		t.Fatalf("key length = %d, want %d", len([]rune(got)), clientDiagnosticTextLimit)
	}
}

func TestClientDiagnosticWritesSanitizedEvent(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	body := `{"event":"specialist_runes_client_skip","reason":"in-flight","championId":13,"queueId":0,"position":"MIDDLE"}`
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("diagnostic status = %d: %s", recorder.Code, recorder.Body.String())
	}
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != "specialist_runes_client_skip" || event["reason"] != "in-flight" || event["position"] != "middle" || event["champion_id"] != float64(13) || event["queue_id"] != float64(0) {
		t.Fatalf("client diagnostic = %#v", event)
	}
	for _, privateField := range []string{"playerRef", "puuid", "account"} {
		if _, ok := event[privateField]; ok {
			t.Fatalf("client diagnostic leaked %s: %#v", privateField, event)
		}
	}
}

func TestR165LiveRosterRenderedKeepsSeparateHiddenCountsOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"live_roster_rendered","reason":"render","phase":"InProgress","gameId":164,"queueId":2400,"playersReceived":10,"rendered100":5,"rendered200":5,"hiddenIdentityRendered":1,"privateHistoryRendered":2}`)))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("diagnostic status = %d: %s", recorder.Code, recorder.Body.String())
	}
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event["hidden_identity_rendered"] != float64(1) || event["private_history_rendered"] != float64(2) || event["players_received"] != float64(10) {
		t.Fatalf("roster diagnostic = %#v", event)
	}
	for _, privateField := range []string{"playerRef", "puuid", "gameName", "tagLine"} {
		if _, ok := event[privateField]; ok {
			t.Fatalf("roster diagnostic leaked %s", privateField)
		}
	}
}

func TestMatchTierOverviewDiagnosticKeepsOnlyAggregateCounts(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: trackTestStore(t, &localStore{root: root})}
	recorder := httptest.NewRecorder()
	body := `{"event":"match_tiers_overview_batch","reason":"complete","totalRefs":36,"uniqueRefs":24,"cacheHits":19}`
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	data, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event["total_refs"] != float64(36) || event["unique_refs"] != float64(24) || event["cache_hits"] != float64(19) {
		t.Fatalf("aggregate diagnostic = %#v", event)
	}
	for _, forbidden := range []string{"player_ref", "puuid", "account_id", "summoner_id"} {
		if _, ok := event[forbidden]; ok {
			t.Fatalf("aggregate diagnostic leaked %s: %#v", forbidden, event)
		}
	}
}
