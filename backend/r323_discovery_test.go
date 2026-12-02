package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestR323ColdDiscoveryRetriesLateLockfile(t *testing.T) {
	var ready atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"summonerId":1}`)
	}))
	defer server.Close()

	pid := uint32(42)
	image := filepath.Join(t.TempDir(), "LeagueClient.exe")
	a := &app{}
	a.coldDiscovery.snapshot = func() (processQueryResult, error) {
		return processQueryResult{ProcessCount: 1, ProcessIDs: []uint32{pid}}, nil
	}
	a.coldDiscovery.commands = func() (processQueryResult, error) {
		return processQueryResult{ProcessCount: 1, Unreadable: 1, ImagePaths: []string{image}}, nil
	}
	a.coldDiscovery.candidates = func([]string) []string { return nil }
	if _, report, err := a.discoverColdLCU(); err == nil || !report.Sweep {
		t.Fatalf("first attempt: report=%+v err=%v", report, err)
	}
	writeLockfile := func() {
		t.Helper()
		path := filepath.Join(filepath.Dir(image), "lockfile")
		content := fmt.Sprintf("LeagueClient:%d:%d:fixture:https", pid, server.Listener.Addr().(*net.TCPAddr).Port)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeLockfile()
	client, report, err := a.discoverColdLCU()
	if client != nil {
		client.Close()
	}
	if err != errLCUProbeFailed || !report.PortOpen || report.Sweep || report.Result == "connected" {
		t.Fatalf("late file without identity: report=%+v err=%v", report, err)
	}
	ready.Store(true)
	client, report, err = a.discoverColdLCU()
	if err != nil || client == nil || report.Sweep {
		t.Fatalf("late file ready: report=%+v err=%v", report, err)
	}
	client.Close()
	pid++
	image = filepath.Join(t.TempDir(), "LeagueClient.exe")
	client, report, err = a.discoverColdLCU()
	if client != nil || err == nil || !report.Sweep {
		t.Fatalf("new instance, no stale location: report=%+v err=%v", report, err)
	}
	writeLockfile()
	client, report, err = a.discoverColdLCU()
	if err != nil || client == nil || report.Sweep {
		t.Fatalf("new instance ready: report=%+v err=%v", report, err)
	}
	client.Close()
}
