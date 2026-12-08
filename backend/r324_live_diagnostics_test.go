package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newR324TestStore(t *testing.T) *localStore {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	return trackTestStore(t, &localStore{root: root})
}

func readR324DiagnosticEvents(t *testing.T, store *localStore) []map[string]any {
	t.Helper()
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("invalid diagnostic json %q: %v", string(line), err)
		}
		events = append(events, row)
	}
	return events
}

func filterR324Events(events []map[string]any, name string) []map[string]any {
	var out []map[string]any
	for _, row := range events {
		if row["event"] == name {
			out = append(out, row)
		}
	}
	return out
}

func assertR324Privacy(t *testing.T, events []map[string]any, forbiddenValues ...string) {
	t.Helper()
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range forbiddenValues {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("diagnostic leaked forbidden value %q: %s", secret, text)
		}
	}
	forbiddenKeys := []string{"puuid", "playerRef", "player_ref", "summonerName", "summoner_name", "gameName", "game_name", "tagLine", "tag_line", "riotId", "riot_id", "token", "port", "path", "url"}
	for _, row := range events {
		for _, key := range forbiddenKeys {
			if _, exists := row[key]; exists {
				t.Fatalf("diagnostic event %v contains forbidden key %q: %#v", row["event"], key, row)
			}
		}
	}
}

func r324FakeLCU(handler func(*http.Request) (*http.Response, error)) *LCUClient {
	return &LCUClient{
		baseURL: "https://127.0.0.1:54321",
		token:   "r324-secret-lcu-token",
		http:    &http.Client{Transport: gameplayRoundTripFunc(handler)},
	}
}

func r324JSONResp(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func TestR324LiveSelfHeroGapAndSessionShape(t *testing.T) {
	selfPUUID := "r324-self-puuid-0000000000000001"
	secretSelectionPUUID := "r324-selection-secret-puuid-9999"
	secretName := "R324SecretSummoner"
	current := Summoner{PUUID: selfPUUID, GameName: secretName, TagLine: "CN1"}

	makeRoster := func(includeSelf bool, selfChampID int64) ([]map[string]any, []map[string]any) {
		teamOne := make([]map[string]any, 5)
		teamTwo := make([]map[string]any, 5)
		for i := 0; i < 5; i++ {
			puuid := fmt.Sprintf("r324-ally-puuid-%016d", i)
			champID := int64(i + 1)
			if i == 0 && includeSelf {
				puuid = selfPUUID
				champID = selfChampID
			}
			teamOne[i] = map[string]any{"puuid": puuid, "championId": champID, "selectedPosition": []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}[i]}
			teamTwo[i] = map[string]any{"puuid": fmt.Sprintf("r324-enemy-puuid-%015d", i), "championId": int64(i + 10), "selectedPosition": []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}[i]}
		}
		return teamOne, teamTwo
	}

	t.Run("InProgress self champion 0 records once per game and phase with playerChampionSelections count", func(t *testing.T) {
		store := newR324TestStore(t)
		teamOne, teamTwo := makeRoster(true, 0)
		sessionJSON, err := json.Marshal(map[string]any{
			"phase": "InProgress",
			"gameData": map[string]any{
				"gameId":  int64(324001),
				"queue":   map[string]any{"id": 420, "mapId": 11, "gameMode": "CLASSIC"},
				"teamOne": teamOne,
				"teamTwo": teamTwo,
				"playerChampionSelections": []map[string]any{
					{"puuid": selfPUUID, "championId": 157, "summonerInternalName": secretName},
					{"puuid": secretSelectionPUUID, "championId": 238, "summonerInternalName": "OtherSecret"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		client := r324FakeLCU(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/lol-gameflow/v1/session":
				return r324JSONResp(r, http.StatusOK, string(sessionJSON)), nil
			case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
				puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
				return r324JSONResp(r, http.StatusOK, fmt.Sprintf(`{"puuid":%q,"gameName":"Player","tagLine":"CN1"}`, puuid)), nil
			case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
				return r324JSONResp(r, http.StatusOK, `{"queues":[]}`), nil
			case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
				return r324JSONResp(r, http.StatusOK, `{"games":{"gameCount":0,"games":[]}}`), nil
			default:
				return r324JSONResp(r, http.StatusNotFound, `{}`), nil
			}
		})
		a := &app{storage: store}
		resp1 := a.loadGameplayLive(context.Background(), client, current, "InProgress")
		resp2 := a.loadGameplayLive(context.Background(), client, current, "InProgress")
		if resp1.ResolvedChampionID != 0 || resp2.ResolvedChampionID != 0 {
			t.Fatalf("resolvedChampionId = %d / %d, want 0", resp1.ResolvedChampionID, resp2.ResolvedChampionID)
		}
		events := readR324DiagnosticEvents(t, store)
		gaps := filterR324Events(events, "live_self_hero_gap")
		if len(gaps) != 1 {
			t.Fatalf("live_self_hero_gap count = %d, want 1: %#v", len(gaps), gaps)
		}
		gap := gaps[0]
		if gap["phase"] != "InProgress" || gap["queue_id"] != float64(420) || gap["game_id"] != float64(324001) ||
			gap["self_matched"] != true || gap["self_champion_id"] != float64(0) ||
			gap["snapshot_complete"] != gameplayLiveSnapshotComplete(resp1) ||
			gap["has_player_champion_selections"] != true || gap["player_champion_selections_count"] != float64(2) ||
			gap["session_error_kind"] != "" {
			t.Fatalf("unexpected live_self_hero_gap payload = %#v", gap)
		}
		shapes := filterR324Events(events, "lcu_gameflow_session_shape")
		if len(shapes) != 1 || shapes[0]["player_champion_selections_count"] != float64(2) {
			t.Fatalf("lcu_gameflow_session_shape missing player_champion_selections_count: %#v", shapes)
		}
		assertR324Privacy(t, gaps, selfPUUID, secretSelectionPUUID, secretName, "OtherSecret", "r324-secret-lcu-token", "54321", "https://")
		assertR324Privacy(t, shapes, selfPUUID, secretSelectionPUUID, secretName, "OtherSecret", "r324-secret-lcu-token", "54321", "https://")

		// Same game in Reconnect is a distinct (game_id, phase) pair and records once more.
		_ = a.loadGameplayLive(context.Background(), client, current, "Reconnect")
		gapsAfter := filterR324Events(readR324DiagnosticEvents(t, store), "live_self_hero_gap")
		if len(gapsAfter) != 2 || gapsAfter[1]["phase"] != "Reconnect" {
			t.Fatalf("expected second gap for Reconnect, got %#v", gapsAfter)
		}
	})

	t.Run("unmatched self and session failure populate self_matched and session_error_kind", func(t *testing.T) {
		store := newR324TestStore(t)
		teamOne, teamTwo := makeRoster(false, 0)
		sessionJSON, _ := json.Marshal(map[string]any{
			"phase": "InProgress",
			"gameData": map[string]any{
				"gameId":  int64(324002),
				"queue":   map[string]any{"id": 450, "mapId": 12, "gameMode": "ARAM"},
				"teamOne": teamOne,
				"teamTwo": teamTwo,
			},
		})
		failSession := false
		client := r324FakeLCU(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/lol-gameflow/v1/session":
				if failSession {
					return r324JSONResp(r, http.StatusServiceUnavailable, `{"errorCode":"UNAVAILABLE","message":"session busy"}`), nil
				}
				return r324JSONResp(r, http.StatusOK, string(sessionJSON)), nil
			case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
				puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
				return r324JSONResp(r, http.StatusOK, fmt.Sprintf(`{"puuid":%q,"gameName":"Other","tagLine":"CN1"}`, puuid)), nil
			case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
				return r324JSONResp(r, http.StatusOK, `{"queues":[]}`), nil
			case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
				return r324JSONResp(r, http.StatusOK, `{"games":{"gameCount":0,"games":[]}}`), nil
			default:
				return r324JSONResp(r, http.StatusNotFound, `{}`), nil
			}
		})
		a := &app{storage: store}
		_ = a.loadGameplayLive(context.Background(), client, current, "InProgress")
		failSession = true
		_ = a.loadGameplayLive(context.Background(), client, current, "GameStart")

		gaps := filterR324Events(readR324DiagnosticEvents(t, store), "live_self_hero_gap")
		if len(gaps) != 2 {
			t.Fatalf("live_self_hero_gap count = %d, want 2: %#v", len(gaps), gaps)
		}
		if gaps[0]["self_matched"] != false || gaps[0]["has_player_champion_selections"] != false || gaps[0]["player_champion_selections_count"] != float64(0) || gaps[0]["session_error_kind"] != "" {
			t.Fatalf("unmatched gap = %#v", gaps[0])
		}
		if gaps[1]["phase"] != "GameStart" || gaps[1]["game_id"] != float64(0) || gaps[1]["self_matched"] != false || gaps[1]["snapshot_complete"] != false || gaps[1]["session_error_kind"] != "http-503" {
			t.Fatalf("session error gap = %#v", gaps[1])
		}
		assertR324Privacy(t, gaps, selfPUUID, secretName, "r324-secret-lcu-token", "54321", "https://")
	})

	t.Run("resolved self champion or ChampSelect emits no live_self_hero_gap", func(t *testing.T) {
		store := newR324TestStore(t)
		teamOne, teamTwo := makeRoster(true, 157)
		sessionJSON, _ := json.Marshal(map[string]any{
			"phase": "InProgress",
			"gameData": map[string]any{
				"gameId":  int64(324003),
				"queue":   map[string]any{"id": 420, "mapId": 11, "gameMode": "CLASSIC"},
				"teamOne": teamOne,
				"teamTwo": teamTwo,
			},
		})
		client := r324FakeLCU(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/lol-gameflow/v1/session":
				return r324JSONResp(r, http.StatusOK, string(sessionJSON)), nil
			case r.URL.Path == "/lol-champ-select/v1/session":
				return r324JSONResp(r, http.StatusOK, `{"gameId":324003,"localPlayerCellId":0,"myTeam":[{"cellId":0,"championId":0,"puuid":"`+selfPUUID+`"}]}`), nil
			case r.URL.Path == "/lol-champ-select/v1/current-champion":
				return r324JSONResp(r, http.StatusOK, `0`), nil
			case r.URL.Path == "/lol-game-data/assets/v1/champions/157.json":
				return r324JSONResp(r, http.StatusOK, `{"id":157,"name":"Yasuo","passive":{"name":"Way of the Wanderer","description":"x","abilityIconPath":""},"spells":[{"spellKey":"q","name":"Steel Tempest","description":"x","abilityIconPath":""}]}`), nil
			case strings.HasPrefix(r.URL.Path, "/lol-perks/v1/recommended-pages/"):
				return r324JSONResp(r, http.StatusOK, `[]`), nil
			case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
				puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
				return r324JSONResp(r, http.StatusOK, fmt.Sprintf(`{"puuid":%q,"gameName":"Player","tagLine":"CN1"}`, puuid)), nil
			case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
				return r324JSONResp(r, http.StatusOK, `{"queues":[]}`), nil
			case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
				return r324JSONResp(r, http.StatusOK, `{"games":{"gameCount":0,"games":[]}}`), nil
			default:
				return r324JSONResp(r, http.StatusNotFound, `{}`), nil
			}
		})
		a := &app{storage: store}
		resp := a.loadGameplayLive(context.Background(), client, current, "InProgress")
		if resp.ResolvedChampionID != 157 {
			t.Fatalf("resolvedChampionId = %d, want 157", resp.ResolvedChampionID)
		}
		_ = a.loadGameplayLive(context.Background(), client, current, "ChampSelect")
		if gaps := filterR324Events(readR324DiagnosticEvents(t, store), "live_self_hero_gap"); len(gaps) != 0 {
			t.Fatalf("unexpected live_self_hero_gap = %#v", gaps)
		}
	})
}

func TestR324GameflowPhaseSplitAndDedup(t *testing.T) {
	store := newR324TestStore(t)
	mode := "mismatch"
	client := r324FakeLCU(func(r *http.Request) (*http.Response, error) {
		switch mode {
		case "mismatch":
			if r.URL.Path == "/lol-gameflow/v1/gameflow-phase" {
				return r324JSONResp(r, http.StatusOK, `"GameStart"`), nil
			}
			return r324JSONResp(r, http.StatusOK, `{"phase":"InProgress","gameData":{"gameId":324010}}`), nil
		case "session-503":
			if r.URL.Path == "/lol-gameflow/v1/gameflow-phase" {
				return r324JSONResp(r, http.StatusOK, `"InProgress"`), nil
			}
			return r324JSONResp(r, http.StatusServiceUnavailable, `{"errorCode":"UNAVAILABLE"}`), nil
		case "phase-fail":
			return nil, errors.New("connection refused https://127.0.0.1:54321/lol-gameflow/v1/gameflow-phase")
		default:
			if r.URL.Path == "/lol-gameflow/v1/gameflow-phase" {
				return r324JSONResp(r, http.StatusOK, `"InProgress"`), nil
			}
			return r324JSONResp(r, http.StatusOK, `{"phase":"InProgress","gameData":{"gameId":324010}}`), nil
		}
	})
	a := &app{connected: true, lcu: client, storage: store}

	// Mismatch repeated twice within 10s records only once; HTTP response keeps session phase & gameId.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		a.handleGameplayPhase(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var got gameplayPhaseIdentity
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Phase != "InProgress" || got.GameID != 324010 {
			t.Fatalf("identity = %+v", got)
		}
	}

	// Session read failure and gameflow-phase read failure each record their own split tuple.
	mode = "session-503"
	rec := httptest.NewRecorder()
	a.handleGameplayPhase(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("session-503 status = %d, want 200", rec.Code)
	}

	mode = "phase-fail"
	rec = httptest.NewRecorder()
	a.handleGameplayPhase(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("phase-fail status = %d, want 503", rec.Code)
	}

	// Matching phases emit no split.
	mode = "match"
	rec = httptest.NewRecorder()
	a.handleGameplayPhase(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("match status = %d, want 200", rec.Code)
	}

	splits := filterR324Events(readR324DiagnosticEvents(t, store), "gameflow_phase_split")
	if len(splits) != 3 {
		t.Fatalf("gameflow_phase_split count = %d, want 3: %#v", len(splits), splits)
	}
	if splits[0]["gameflow_phase"] != "GameStart" || splits[0]["session_phase"] != "InProgress" || splits[0]["error_kind"] != "none" {
		t.Fatalf("mismatch split = %#v", splits[0])
	}
	if splits[1]["gameflow_phase"] != "InProgress" || splits[1]["session_phase"] != "" || splits[1]["error_kind"] != "http-503" {
		t.Fatalf("session failure split = %#v", splits[1])
	}
	if splits[2]["gameflow_phase"] != "" || splits[2]["session_phase"] != "" || splits[2]["error_kind"] != "network" {
		t.Fatalf("phase failure split = %#v", splits[2])
	}
	assertR324Privacy(t, splits, "127.0.0.1", "54321", "https://", "r324-secret-lcu-token")

	// Verify exact 10-second dedup window boundary on (gameflow_phase, session_phase, error_kind).
	store2 := newR324TestStore(t)
	a2 := &app{storage: store2}
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	a2.recordGameflowPhaseSplitAt("GameStart", "InProgress", "none", t0)
	a2.recordGameflowPhaseSplitAt("GameStart", "InProgress", "none", t0.Add(9*time.Second))
	a2.recordGameflowPhaseSplitAt("GameStart", "InProgress", "none", t0.Add(10*time.Second))
	a2.recordGameflowPhaseSplitAt("InProgress", "ChampSelect", "none", t0.Add(10*time.Second))
	splits2 := filterR324Events(readR324DiagnosticEvents(t, store2), "gameflow_phase_split")
	if len(splits2) != 3 {
		t.Fatalf("windowed dedup splits = %d, want 3: %#v", len(splits2), splits2)
	}
}

func TestR324LiveManualRefreshServed(t *testing.T) {
	store := newR324TestStore(t)
	selfPUUID := "r324-manual-self-puuid-000000001"
	phase := "InProgress"
	failPhase := false
	client := r324FakeLCU(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
			if failPhase {
				return r324JSONResp(r, http.StatusServiceUnavailable, `{"errorCode":"UNAVAILABLE"}`), nil
			}
			return r324JSONResp(r, http.StatusOK, `"`+phase+`"`), nil
		case r.URL.Path == "/lol-gameflow/v1/session":
			return r324JSONResp(r, http.StatusOK, `{"phase":"InProgress","gameData":{"gameId":324020,"queue":{"id":450,"mapId":12,"gameMode":"ARAM"},"teamOne":[{"puuid":"`+selfPUUID+`","championId":157}],"teamTwo":[]}}`), nil
		case r.URL.Path == "/lol-game-data/assets/v1/champions/157.json":
			return r324JSONResp(r, http.StatusOK, `{"id":157,"name":"Yasuo","passive":{"name":"Way of the Wanderer","description":"x","abilityIconPath":""},"spells":[{"spellKey":"q","name":"Steel Tempest","description":"x","abilityIconPath":""}]}`), nil
		case strings.HasPrefix(r.URL.Path, "/lol-perks/v1/recommended-pages/"):
			return r324JSONResp(r, http.StatusOK, `[]`), nil
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			return r324JSONResp(r, http.StatusOK, `{"puuid":"`+selfPUUID+`","gameName":"ManualPlayer","tagLine":"CN1"}`), nil
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
			return r324JSONResp(r, http.StatusOK, `{"queues":[]}`), nil
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
			return r324JSONResp(r, http.StatusOK, `{"games":{"gameCount":0,"games":[]}}`), nil
		default:
			return r324JSONResp(r, http.StatusNotFound, `{}`), nil
		}
	})
	a := &app{connected: true, lcu: client, summoner: Summoner{PUUID: selfPUUID, GameName: "ManualPlayer", TagLine: "CN1"}, storage: store}

	// Non-manual request emits no live_manual_refresh_served.
	rec := httptest.NewRecorder()
	a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if served := filterR324Events(readR324DiagnosticEvents(t, store), "live_manual_refresh_served"); len(served) != 0 {
		t.Fatalf("non-manual request emitted live_manual_refresh_served: %#v", served)
	}

	// Manual refresh (refresh=1) records every call.
	var lastResp gameplayLiveResponse
	for i := 0; i < 2; i++ {
		rec = httptest.NewRecorder()
		a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live?refresh=1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("manual status = %d", rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &lastResp); err != nil {
			t.Fatal(err)
		}
	}

	// Manual refresh when EndOfGame hits post-game cached snapshot records used_cache=true.
	a.postGameReveal.mu.Lock()
	a.postGameReveal.client = client
	a.postGameReveal.snapshot = lastResp
	a.postGameReveal.generation = 1
	a.postGameReveal.mu.Unlock()
	phase = "EndOfGame"
	rec = httptest.NewRecorder()
	a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live?refresh=1&gameId=324020", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("postgame manual status = %d", rec.Code)
	}

	// Manual refresh when gameflow-phase fails records lcu_phase=Unavailable.
	failPhase = true
	rec = httptest.NewRecorder()
	a.handleGameplayLive(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/live?refresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unavailable manual status = %d", rec.Code)
	}

	served := filterR324Events(readR324DiagnosticEvents(t, store), "live_manual_refresh_served")
	if len(served) != 4 {
		t.Fatalf("live_manual_refresh_served count = %d, want 4: %#v", len(served), served)
	}
	for i := 0; i < 2; i++ {
		if served[i]["lcu_phase"] != "InProgress" || served[i]["used_cache"] != false ||
			served[i]["game_id"] != float64(324020) || served[i]["resolved_champion_id"] != float64(157) ||
			served[i]["snapshot_complete"] != gameplayLiveSnapshotComplete(lastResp) {
			t.Fatalf("manual refresh[%d] = %#v", i, served[i])
		}
	}
	if served[2]["lcu_phase"] != "EndOfGame" || served[2]["used_cache"] != true || served[2]["game_id"] != float64(324020) || served[2]["resolved_champion_id"] != float64(157) {
		t.Fatalf("post-game cached manual refresh = %#v", served[2])
	}
	if served[3]["lcu_phase"] != "Unavailable" || served[3]["used_cache"] != false || served[3]["game_id"] != float64(0) || served[3]["resolved_champion_id"] != float64(0) || served[3]["snapshot_complete"] != false {
		t.Fatalf("unavailable manual refresh = %#v", served[3])
	}
	assertR324Privacy(t, served, selfPUUID, "ManualPlayer", "r324-secret-lcu-token", "54321", "https://")
}

func TestR324ClientDiagnosticWhitelistsAndPrivacy(t *testing.T) {
	store := newR324TestStore(t)
	a := &app{storage: store}

	// live_refresh_client accepts source="manual" and drops unknown sources.
	rec := httptest.NewRecorder()
	a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"live_refresh_client","reason":"load","source":"manual","section":"live","hidden":false}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("live_refresh_client manual status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"live_refresh_client","reason":"load","source":"secret-source","section":"live"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("live_refresh_client unknown source status = %d", rec.Code)
	}

	// live_snapshot_dropped accepts all 4 drop reasons and sanitizes untrusted values.
	for _, reason := range []string{"behind_phase", "queued_phase_mismatch", "awaiting_game", "stale_response"} {
		rec = httptest.NewRecorder()
		body := fmt.Sprintf(`{"event":"live_snapshot_dropped","reason":%q,"drop_reason":%q,"beacon_phase":"InProgress","live_phase":"GameStart","game_id":9001,"expected_game_id":9002,"force":true,"source":"manual","consecutive":3,"suppressed":2}`, reason, reason)
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("live_snapshot_dropped %s status = %d: %s", reason, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(`{"event":"live_snapshot_dropped","reason":"behind_phase","drop_reason":"behind_phase","beacon_phase":"SecretPlayer#CN1","live_phase":"https://127.0.0.1:54321","game_id":-5,"expected_game_id":0,"force":false,"source":"secret-token","consecutive":1,"suppressed":0}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("live_snapshot_dropped sanitize status = %d: %s", rec.Code, rec.Body.String())
	}

	// Reject invalid drop_reason and unknown private fields.
	for name, body := range map[string]string{
		"invalid drop_reason": `{"event":"live_snapshot_dropped","reason":"behind_phase","drop_reason":"other"}`,
		"unknown puuid":       `{"event":"live_snapshot_dropped","reason":"behind_phase","puuid":"secret-puuid"}`,
		"unknown playerRef":   `{"event":"live_snapshot_dropped","reason":"behind_phase","playerRef":"secret-ref"}`,
		"unknown gameName":    `{"event":"live_snapshot_dropped","reason":"behind_phase","gameName":"SecretName"}`,
	} {
		rec = httptest.NewRecorder()
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s returned %d, want 400", name, rec.Code)
		}
	}

	events := readR324DiagnosticEvents(t, store)
	refreshes := filterR324Events(events, "live_refresh_client")
	if len(refreshes) != 2 || refreshes[0]["source"] != "manual" {
		t.Fatalf("live_refresh_client events = %#v", refreshes)
	}
	if _, leaked := refreshes[1]["source"]; leaked {
		t.Fatalf("unknown live_refresh_client source leaked: %#v", refreshes[1])
	}
	dropped := filterR324Events(events, "live_snapshot_dropped")
	if len(dropped) != 5 {
		t.Fatalf("live_snapshot_dropped count = %d, want 5: %#v", len(dropped), dropped)
	}
	if dropped[0]["drop_reason"] != "behind_phase" || dropped[0]["beacon_phase"] != "InProgress" || dropped[0]["live_phase"] != "GameStart" ||
		dropped[0]["game_id"] != float64(9001) || dropped[0]["expected_game_id"] != float64(9002) ||
		dropped[0]["force"] != true || dropped[0]["source"] != "manual" ||
		dropped[0]["consecutive"] != float64(3) || dropped[0]["suppressed"] != float64(2) {
		t.Fatalf("dropped[0] = %#v", dropped[0])
	}
	if dropped[4]["beacon_phase"] != "" || dropped[4]["live_phase"] != "" || dropped[4]["source"] != "" || dropped[4]["game_id"] != float64(0) {
		t.Fatalf("sanitized dropped[4] = %#v", dropped[4])
	}
	assertR324Privacy(t, events, "SecretPlayer#CN1", "secret-source", "secret-token", "secret-puuid", "secret-ref", "SecretName", "127.0.0.1", "54321", "https://")
}
