package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateCheckContinuesWhenCleanupFailsAndRetriesLater(t *testing.T) {
	payload := []byte("installer-payload")
	manifest := updateTestManifest(payload)
	u := updateTestManager(t, payload)
	u.manifest = nil
	u.status.State = "idle"
	u.status.Latest = ""
	u.cache = updateCache{Current: "0.11.1"}
	u.cleanupRetryDelay = 40 * time.Millisecond

	staleFile := filepath.Join(u.directory, "Deep-Legends-Setup-0.11.1.exe")
	if err := os.WriteFile(staleFile, []byte("old-installer"), 0600); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(manifest)
	}))
	t.Cleanup(server.Close)
	u.mirrors = []string{server.URL + "/"}
	u.client = server.Client()

	var diagMu sync.Mutex
	var diags []map[string]any
	var removeCalls atomic.Int32
	accessDeniedErr := errors.New("access is denied")

	u.diagnostic = func(event map[string]any) {
		diagMu.Lock()
		diags = append(diags, event)
		diagMu.Unlock()
	}
	u.fileBusy = func(err error) bool {
		return errors.Is(err, accessDeniedErr)
	}
	u.osErrorCode = func(err error) (uint32, bool) {
		if errors.Is(err, accessDeniedErr) {
			return 5, true
		}
		return 0, false
	}
	u.removeDownload = func(path string) error {
		// 首次与检查后清理均模拟拒绝访问，延迟重试时放行删除。
		if removeCalls.Add(1) <= 2 {
			return accessDeniedErr
		}
		return os.RemoveAll(path)
	}

	if !u.Check(true) {
		t.Fatal("Check(true) returned false")
	}
	waitUpdateCheck(t, u)

	u.mu.Lock()
	status := u.status
	u.mu.Unlock()
	if status.State != "available" || status.Latest != manifest.Version || status.Error != "" {
		t.Fatalf("cleanup failure interrupted check: status=%+v", status)
	}

	// 验证诊断里包含数值型 Windows 错误码 5（ERROR_ACCESS_DENIED）。
	diagMu.Lock()
	sawCode := false
	for _, ev := range diags {
		if ev["event"] == "update_cleanup_deferred" && ev["win_error_code"] == uint32(5) {
			sawCode = true
			break
		}
	}
	diagMu.Unlock()
	if !sawCode {
		t.Fatalf("expected update_cleanup_deferred with win_error_code=5, got=%+v", diags)
	}

	// 验证延迟重试最终把旧安装包删掉。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(staleFile); os.IsNotExist(err) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("stale installer was not removed by delayed cleanup retry (calls=%d)", removeCalls.Load())
}

func TestUpdateCleanupConcurrentWithDownloadPreservesNewPartAndInstaller(t *testing.T) {
	payload := []byte("new-release-installer-binary-payload")
	manifest := updateTestManifest(payload)
	u := updateTestManager(t, payload)
	u.cleanupRetryDelay = 10 * time.Millisecond

	// 预先放入一个旧版本残留文件，并准备模拟延迟清理与下载并发。
	staleFile := filepath.Join(u.directory, "Deep-Legends-Setup-0.11.0.exe")
	if err := os.WriteFile(staleFile, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}

	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var cleanupOnce sync.Once
	u.removeDownload = func(path string) error {
		cleanupOnce.Do(func() {
			close(cleanupStarted)
			<-releaseCleanup
		})
		return os.RemoveAll(path)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)
	u.mirrors = []string{server.URL + "/"}
	u.client = server.Client()

	// 启动延迟清理，待其进入删除阶段（持有 downloadDirMu）时并发触发 Download()。
	u.scheduleCleanupRetry()
	select {
	case <-cleanupStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed cleanup did not start")
	}

	downloadErrCh := make(chan error, 1)
	go func() {
		downloadErrCh <- u.Download()
	}()

	// 放行正在进行的清理，再在下载过程中再次并发触发清理，验证新 .part 与新安装包均不被误删。
	close(releaseCleanup)
	if err := <-downloadErrCh; err != nil {
		t.Fatalf("Download() err = %v", err)
	}

	// 下载进行中再次尝试清理（模拟与 .part 写入并发）。
	u.cleanDownloadsNonBlocking(false, "")

	u.mu.Lock()
	done := u.downloadDone
	u.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for download completion")
		}
	}

	// 下载完成后再跑一次清理，验证新安装包完好保留、旧残留已被删除。
	u.cleanDownloadsNonBlocking(false, "")
	finalPath := filepath.Join(u.directory, manifest.Asset.Name)
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("new installer missing after concurrent cleanup: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("new installer content mismatch: len=%d want=%d", len(got), len(payload))
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("stale file should be removed, stat err=%v", err)
	}
}
