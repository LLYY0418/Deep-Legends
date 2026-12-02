package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestR323GameplayPhaseTransportFailureIsUnavailable(t *testing.T) {
	client := newLCUClient(1, "fixture")
	phase := "InProgress"
	fail := false
	client.http.Transport = gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/lol-gameflow/v1/session" {
			return r178JSON(map[string]any{"phase": phase, "gameData": map[string]int{"gameId": 42}}, 200), nil
		}
		if fail {
			return nil, context.DeadlineExceeded
		}
		return r178JSON(phase, 200), nil
	})
	a := &app{lcu: client, connected: true, summoner: Summoner{SummonerID: 1}}
	for _, tc := range []struct {
		phase string
		fail  bool
		code  int
	}{
		{"InProgress", false, 200}, {"InProgress", true, 503},
		{"InProgress", false, 200}, {"None", false, 200},
	} {
		phase, fail = tc.phase, tc.fail
		w := httptest.NewRecorder()
		a.handleGameplayPhase(w, httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
		if w.Code != tc.code {
			t.Errorf("phase %s fail=%t status=%d body=%s", phase, fail, w.Code, w.Body)
		}
	}
}
