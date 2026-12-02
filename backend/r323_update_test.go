package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type r323PausedBody struct {
	ctx       context.Context
	reader    *bytes.Reader
	holding   chan<- struct{}
	cancelled chan<- struct{}
	release   <-chan struct{}
}

func (b *r323PausedBody) Read(p []byte) (int, error) {
	if b.reader.Len() > 0 {
		return b.reader.Read(p)
	}
	select {
	case b.holding <- struct{}{}:
	default:
	}
	select {
	case <-b.ctx.Done():
		select {
		case b.cancelled <- struct{}{}:
		default:
		}
		return 0, b.ctx.Err()
	case <-b.release:
		return 0, io.ErrUnexpectedEOF
	}
}
func (b *r323PausedBody) Close() error { return nil }

func TestR323PredownloadPausesResumesVerifiedChunkAndKeepsSHA(t *testing.T) {
	data := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 1<<20)
	asset := r278Asset(data)
	dir := t.TempDir()
	var phase = "Lobby"
	lcu := newLCUClient(1, "fixture")
	lcu.http.Transport = gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/lol-gameflow/v1/session" {
			return r178JSON(map[string]any{"phase": phase}, 200), nil
		}
		return r178JSON(phase, 200), nil
	})
	holding, release := make(chan struct{}, 1), make(chan struct{})
	cancelled := make(chan struct{}, 1)
	defer close(release)
	var requests, resumed atomic.Int64
	u := &updateManager{predownloading: true, directory: dir, foregroundBusy: func() bool { return false }}
	u.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		resp, err := r278RangeResponse(r, data)
		var start, end int64
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		if start == 0 && end == updateChunkBytes-1 {
			resp.Body = &r323PausedBody{ctx: r.Context(), reader: bytes.NewReader(data[:32<<10]), holding: holding, cancelled: cancelled, release: release}
		}
		if start == 32<<10 {
			resumed.Add(1)
		}
		return resp, err
	})}
	a := &app{updates: u, lcu: lcu, connected: true, summoner: Summoner{SummonerID: 1}}
	observe := func(next string) {
		phase = next
		a.handleGameplayPhase(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/gameplay/phase", nil))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	part := filepath.Join(dir, "fixture.part")
	race := &updateSourceRace{first: "", sources: []string{""}, results: map[string]updateSourceProbe{}}
	go func() { done <- u.downloadSegments(ctx, asset, part, race) }()
	select {
	case <-holding:
	case <-ctx.Done():
		t.Fatal("download did not start")
	}
	observe("GameStart")
	select {
	case <-cancelled:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("entering the game did not stop the in-flight background request")
	}
	for _, step := range []string{"GameStart", "InProgress", "Reconnect"} {
		observe(step)
		select {
		case err := <-done:
			t.Fatalf("download finished in %s: %v", step, err)
		case <-time.After(30 * time.Millisecond):
		}
		if resumed.Load() != 0 {
			t.Fatalf("resumed during %s", step)
		}
	}
	before := requests.Load()
	observe("Lobby")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("predownload did not resume after the match")
	}
	if resumed.Load() == 0 || requests.Load() <= before {
		t.Fatal("no ranged resume")
	}
	if err := verifyUpdateFile(ctx, part, asset); err != nil {
		t.Fatal(err)
	}
}

func TestR323PredownloadPhaseAndForegroundMatrix(t *testing.T) {
	for _, phase := range []string{"Lobby", "GameStart", "InProgress", "Reconnect", "EndOfGame"} {
		for _, busy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/foreground=%t", phase, busy), func(t *testing.T) {
				u := &updateManager{predownloading: true, status: updateStatus{Supported: true}, foregroundBusy: func() bool { return busy }}
				u.setUpdateGamePhase(phase)
				paused := phase == "GameStart" || phase == "InProgress" || phase == "Reconnect"
				if u.pausedForGame() != paused {
					t.Fatal("game pause must be independent of foreground Riot work")
				}
				if err := u.Download(); err != nil {
					t.Fatalf("manual promotion failed: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				work, release, err := u.beginUpdateGameWork(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				if work != ctx || u.pausedForGame() || u.yieldPredownload(work) != nil {
					t.Fatal("manual downloads must bypass the automatic download policies")
				}
			})
		}
	}
}

func TestR323ClickWakesParkedPredownloadInGame(t *testing.T) {
	u := &updateManager{predownloading: true, status: updateStatus{Supported: true}}
	u.setUpdateGamePhase("InProgress")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- u.withUpdateGameWork(ctx, func(context.Context) error { return nil }) }()
	r281WaitUntil(t, "automatic transfer parked", func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.gameChange != nil
	})
	if err := u.Download(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
