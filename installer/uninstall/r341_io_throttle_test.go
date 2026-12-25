package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR341UninstallParallelDirectorySnapshotsMatchSerial(t *testing.T) {
	targetDir := t.TempDir()
	dataDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(targetDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "app.exe"), []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "nested", "asset.bin"), []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "cache.json"), []byte("xyz"), 0o600); err != nil {
		t.Fatal(err)
	}

	wantTarget := snapshotDirectory(targetDir)
	wantData := snapshotDirectory(dataDir)
	gotTarget, gotData := snapshotUninstallDirectories(targetDir, dataDir, snapshotDirectory)
	if gotTarget != wantTarget || gotData != wantData {
		t.Fatalf("parallel snapshots (%+v, %+v) != serial (%+v, %+v)", gotTarget, gotData, wantTarget, wantData)
	}

	// 验证两个目录统计确实由两个 goroutine 并行执行。
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var bothParallel atomic.Bool
	go func() {
		<-arrived
		<-arrived
		bothParallel.Store(true)
		close(release)
	}()
	snapshotUninstallDirectories(targetDir, dataDir, func(dir string) directorySnapshot {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		return snapshotDirectory(dir)
	})
	if !bothParallel.Load() {
		t.Fatal("snapshotUninstallDirectories did not execute both directory walks in parallel")
	}
}

func TestR341UninstallSnapshotSamplerThrottlesEveryFourTicks(t *testing.T) {
	raw, err := os.ReadFile("webview_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "time.NewTicker(200 * time.Millisecond)") {
		t.Fatal("uninstall/webview_windows.go must preserve 200ms progress ticker")
	}

	baseline := directorySnapshot{Bytes: 1000, Files: 10}
	sampler := newUninstallSnapshotSampler(baseline)
	var scans atomic.Int32
	var currentMu sync.Mutex
	current := directorySnapshot{Bytes: 600, Files: 6}

	// 200ms * 12 ticks = 2400ms：ticks 1,2,3 复用 baseline；tick 4 扫描；ticks 5,6,7 复用；tick 8 扫描；tick 12 扫描。
	model := uninstallProgressModel{baselineBytes: baseline.Bytes, baselineFiles: baseline.Files}
	lastPercent := 0
	for tick := 1; tick <= 12; tick++ {
		if tick == 8 {
			currentMu.Lock()
			current = directorySnapshot{Bytes: 200, Files: 2}
			currentMu.Unlock()
		}
		if tick == 12 {
			currentMu.Lock()
			current = directorySnapshot{Missing: true}
			currentMu.Unlock()
		}
		snap := sampler.sample(func() directorySnapshot {
			scans.Add(1)
			currentMu.Lock()
			defer currentMu.Unlock()
			return current
		})
		if tick < 4 && snap != baseline {
			t.Fatalf("tick %d should reuse baseline, got %+v", tick, snap)
		}
		if tick == 4 && snap.Bytes != 600 {
			t.Fatalf("tick 4 should refresh snapshot, got %+v", snap)
		}
		if tick == 8 && snap.Bytes != 200 {
			t.Fatalf("tick 8 should refresh snapshot, got %+v", snap)
		}
		msg := model.update(snap, time.Duration(tick)*200*time.Millisecond)
		if msg.Percent < lastPercent {
			t.Fatalf("tick %d percent regressed: %d < %d", tick, msg.Percent, lastPercent)
		}
		lastPercent = msg.Percent
	}
	if scans.Load() != 3 {
		t.Fatalf("12 ticks at stride 4 should scan 3 times, got %d", scans.Load())
	}
	if lastPercent != 97 {
		t.Fatalf("final percent = %d, want 97", lastPercent)
	}
}
