package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestT31AcceptFocusHelpCachedPerClientAndInvalidatedOnReconnect(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "Config"), 0o755)
	var helpReads atomic.Int32
	var failHelpOnce atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data-store/v1/install-dir":
			_ = json.NewEncoder(w).Encode(root)
		case "/Help":
			helpReads.Add(1)
			if failHelpOnce.Swap(false) {
				http.Error(w, "temporary error", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"functions":{"focus":{"name":"FocusWindow","url":"/riotclient/focus"}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"disableFocus":true}}`))
		}
	}))
	defer server.Close()

	store := trackTestStore(t, &localStore{root: t.TempDir()})
	_ = os.MkdirAll(filepath.Join(store.root, "logs"), 0o755)
	a := &app{storage: store}

	// 1. 临时 500 不缓存，下一次重试成功后才写入缓存。
	failHelpOnce.Store(true)
	client1 := &LCUClient{baseURL: server.URL, token: "token-1", port: 10001, http: server.Client()}
	a.collectAcceptFocusInspectionAt(context.Background(), client1, "export-not-at-accept")
	if helpReads.Load() != 1 {
		t.Fatalf("transient error read count = %d, want 1", helpReads.Load())
	}

	// 2. 同一连接内多次进入 Matchmaking 只触发 1 次检查，随后导出诊断复用 /Help 缓存不再发 HTTP。
	var triggered atomic.Bool
	if !a.triggerMatchmakingAcceptFocusInspection(context.Background(), client1, &triggered) {
		t.Fatal("first matchmaking inspection should trigger")
	}
	if a.triggerMatchmakingAcceptFocusInspection(context.Background(), client1, &triggered) {
		t.Fatal("second matchmaking inspection in same connection must be skipped")
	}
	r281WaitUntil(t, "matchmaking help fetch", func() bool { return helpReads.Load() == 2 })
	// 等待 goroutine 释放 acceptFocusInspection 锁，再模拟手动导出诊断。
	r281WaitUntil(t, "matchmaking inspection lock release", func() bool {
		if client1.acceptFocusInspection.mu.TryLock() {
			client1.acceptFocusInspection.mu.Unlock()
			return true
		}
		return false
	})
	a.collectAcceptFocusInspection(context.Background(), client1)
	if helpReads.Load() != 2 {
		t.Fatalf("cached /Help should not re-fetch on same client: reads=%d", helpReads.Load())
	}
	raw, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"cached":true`) || !strings.Contains(string(raw), "FocusWindow") {
		t.Fatalf("expected cached /Help event with shape in log: %s", string(raw))
	}

	// 3. 客户端重连（新 *LCUClient 实例）缓存失效，重新拉取 /Help 1 次。
	client2 := &LCUClient{baseURL: server.URL, token: "token-2", port: 10002, http: server.Client()}
	a.collectAcceptFocusInspection(context.Background(), client2)
	if helpReads.Load() != 3 {
		t.Fatalf("reconnected client should fetch /Help again: reads=%d", helpReads.Load())
	}
	a.collectAcceptFocusInspection(context.Background(), client2)
	if helpReads.Load() != 3 {
		t.Fatalf("second export on client2 should hit cache: reads=%d", helpReads.Load())
	}
}

func TestT31MatchmakingInspectionResetsOnLockContention(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "Config"), 0o755)
	var helpReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data-store/v1/install-dir":
			_ = json.NewEncoder(w).Encode(root)
		case "/Help":
			helpReads.Add(1)
			_, _ = w.Write([]byte(`{"functions":{"focus":{"name":"FocusWindow","url":"/riotclient/focus"}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"disableFocus":true}}`))
		}
	}))
	defer server.Close()

	store := trackTestStore(t, &localStore{root: t.TempDir()})
	_ = os.MkdirAll(filepath.Join(store.root, "logs"), 0o755)
	a := &app{storage: store}
	client := &LCUClient{baseURL: server.URL, token: "token-lock", port: 10009, http: server.Client()}

	// 1. 模拟首次 Matchmaking 撞上并发诊断导出锁：应复位 triggered 以允许后续补采。
	client.acceptFocusInspection.mu.Lock()
	var triggered atomic.Bool
	if !a.triggerMatchmakingAcceptFocusInspection(context.Background(), client, &triggered) {
		client.acceptFocusInspection.mu.Unlock()
		t.Fatal("initial matchmaking trigger should start")
	}
	r281WaitUntil(t, "triggered reset after TryLock contention", func() bool {
		return !triggered.Load()
	})
	client.acceptFocusInspection.mu.Unlock()
	if helpReads.Load() != 0 {
		t.Fatalf("contended matchmaking inspection should not fetch /Help, got %d", helpReads.Load())
	}

	// 2. 锁释放后再次进入 Matchmaking 应成功补采一次，之后同连接不再重复触发。
	if !a.triggerMatchmakingAcceptFocusInspection(context.Background(), client, &triggered) {
		t.Fatal("retry matchmaking trigger after lock release should start")
	}
	r281WaitUntil(t, "retried matchmaking help fetch", func() bool {
		return helpReads.Load() == 1
	})
	if a.triggerMatchmakingAcceptFocusInspection(context.Background(), client, &triggered) {
		t.Fatal("subsequent matchmaking trigger after success must be skipped")
	}
}
