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

func TestT31DiagnosticBatchAcceptsPollFailedWithoutDroppingBatch(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: trackTestStore(t, &localStore{root: root})}
	body := clientDiagnosticRequest{
		Event:  "gameflow_phase_client",
		Reason: "batch",
		Observations: []gameflowClientObservation{
			{Reason: "poll-failed", Phase: "ChampSelect", PreviousPhase: "ChampSelect", Source: "poll", GameID: 0},
			{Reason: "received", Phase: "InProgress", PreviousPhase: "ChampSelect", Source: "poll", GameID: 8980574903},
		},
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	a.handleClientDiagnostic(recorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(string(encoded))))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("poll-failed batch status=%d body=%s, want 204", recorder.Code, recorder.Body.String())
	}
	logRaw, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logRaw)
	if strings.Contains(logText, "client_diagnostic_rejected") {
		t.Fatalf("poll-failed should not be rejected: %s", logText)
	}
	if !strings.Contains(logText, `"reason":"poll-failed"`) || !strings.Contains(logText, `"reason":"received"`) {
		t.Fatalf("expected both poll-failed and received observations in log: %s", logText)
	}

	// 未知非法 reason 仍必须拒绝并返回 400。
	invalidEncoded, _ := json.Marshal(clientDiagnosticRequest{
		Event:        "gameflow_phase_client",
		Reason:       "batch",
		Observations: []gameflowClientObservation{{Reason: "unexpected-reason", Phase: "Lobby", Source: "poll"}},
	})
	badRecorder := httptest.NewRecorder()
	a.handleClientDiagnostic(badRecorder, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(string(invalidEncoded))))
	if badRecorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown reason status=%d, want 400", badRecorder.Code)
	}
}
