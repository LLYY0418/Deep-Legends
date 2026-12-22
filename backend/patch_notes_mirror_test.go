package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// 验证首次拉取遇首选线路超时后切到可用线路并持久化，下次启动优先使用记住的线路，不再每次等待 4 秒超时。
func TestPatchNotesMirrorRememberPersistsAndSkipsTimedOutPrimary(t *testing.T) {
	if patchNotesAttemptTimeout != 4*time.Second {
		t.Fatalf("默认单线路超时应为 4s，实际为 %v", patchNotesAttemptTimeout)
	}
	prevTimeout := patchNotesAttemptTimeout
	patchNotesAttemptTimeout = 120 * time.Millisecond
	t.Cleanup(func() { patchNotesAttemptTimeout = prevTimeout })

	store := newFlowDiagnosticStore(t)
	var mu sync.Mutex
	var firstCalls []string
	var primaryHits int

	makeClient := func(record *[]string) *http.Client {
		return &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
			urlStr := r.URL.String()
			if r.URL.Host == "apps.game.qq.com" {
				return updateResponse(503, nil), nil
			}
			mu.Lock()
			*record = append(*record, urlStr)
			mu.Unlock()
			// 模拟首选线路（updateMirrors[0]）每次都阻塞直到超时
			if urlStr == updateMirrors[0]+announcementBranchURL+"patch-notes.json" {
				mu.Lock()
				primaryHits++
				mu.Unlock()
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			if urlStr == updateMirrors[1]+announcementBranchURL+"patch-notes.json" {
				return updateResponse(200, bundledPatchNotes), nil
			}
			return updateResponse(503, nil), nil
		})}
	}

	// 第一次启动：走默认顺序，第 0 条超时后切到第 1 条成功
	firstApp := &app{storage: store}
	firstStart := time.Now()
	_ = firstApp.refreshPatchNotesWithClient(context.Background(), makeClient(&firstCalls), "startup")
	firstElapsed := time.Since(firstStart)

	wantFirst := []string{
		updateMirrors[0] + announcementBranchURL + "patch-notes.json",
		updateMirrors[1] + announcementBranchURL + "patch-notes.json",
	}
	if !reflect.DeepEqual(firstCalls, wantFirst) {
		t.Fatalf("首次请求顺序不符: got %v, want %v", firstCalls, wantFirst)
	}
	if firstElapsed < 100*time.Millisecond {
		t.Fatalf("首次请求应真实经历首选线路超时，实际耗时过短: %v", firstElapsed)
	}

	// 校验已持久化到本地存储
	raw, err := os.ReadFile(filepath.Join(store.root, patchNotesMirrorFile))
	if err != nil {
		t.Fatalf("未持久化公告线路偏好: %v", err)
	}
	var pref patchNotesMirrorPreference
	if err := json.Unmarshal(raw, &pref); err != nil || pref.PreferredMirror != updateMirrors[1] {
		t.Fatalf("持久化内容不符: raw=%s err=%v", string(raw), err)
	}

	// 模拟重启（新建 app 实例）：应直接先走记住的第 1 条，不再请求第 0 条、不再等待超时
	var secondCalls []string
	secondApp := &app{storage: store}
	secondStart := time.Now()
	_ = secondApp.refreshPatchNotesWithClient(context.Background(), makeClient(&secondCalls), "startup")
	secondElapsed := time.Since(secondStart)

	wantSecond := []string{updateMirrors[1] + announcementBranchURL + "patch-notes.json"}
	if !reflect.DeepEqual(secondCalls, wantSecond) {
		t.Fatalf("重启后未优先使用记住的线路: got %v, want %v", secondCalls, wantSecond)
	}
	if primaryHits != 1 {
		t.Fatalf("重启后不应再请求已超时的首选线路，实际累计命中 %d 次", primaryHits)
	}
	if secondElapsed >= patchNotesAttemptTimeout {
		t.Fatalf("重启后命中记住的线路耗时过长 (%v >= %v)", secondElapsed, patchNotesAttemptTimeout)
	}
}

// 验证记住的线路失败时按原顺序回退其余线路，并在新线路成功后更新持久化偏好。
func TestPatchNotesMirrorFallbackPreservesOriginalOrderAndUpdatesPreference(t *testing.T) {
	store := newFlowDiagnosticStore(t)
	seed, _ := json.Marshal(patchNotesMirrorPreference{PreferredMirror: updateMirrors[1]})
	if err := writeLocalStoreFile(store, patchNotesMirrorFile, seed); err != nil {
		t.Fatal(err)
	}

	var callsMu sync.Mutex
	var calls []string
	client := &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "apps.game.qq.com" {
			return updateResponse(503, nil), nil
		}
		urlStr := r.URL.String()
		callsMu.Lock()
		calls = append(calls, urlStr)
		callsMu.Unlock()
		if urlStr == updateMirrors[2]+announcementBranchURL+"patch-notes.json" {
			return updateResponse(200, bundledPatchNotes), nil
		}
		return updateResponse(503, nil), nil
	})}

	a := &app{storage: store}
	_ = a.refreshPatchNotesWithClient(context.Background(), client, "startup")

	wantCalls := []string{
		updateMirrors[1] + announcementBranchURL + "patch-notes.json",
		updateMirrors[0] + announcementBranchURL + "patch-notes.json",
		updateMirrors[2] + announcementBranchURL + "patch-notes.json",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("回退顺序不符: got %v, want %v", calls, wantCalls)
	}

	// 验证偏好已更新为第 2 条线路
	preferred, ok := loadPatchNotesMirrorPreference(store)
	if !ok || preferred != updateMirrors[2] {
		t.Fatalf("新成功线路未更新持久化: ok=%v preferred=%q", ok, preferred)
	}

	// 再次重启应直接先试第 2 条
	var nextMu sync.Mutex
	var nextCalls []string
	nextClient := &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "apps.game.qq.com" {
			return updateResponse(503, nil), nil
		}
		nextMu.Lock()
		nextCalls = append(nextCalls, r.URL.String())
		nextMu.Unlock()
		return updateResponse(200, bundledPatchNotes), nil
	})}
	restarted := &app{storage: store}
	_ = restarted.refreshPatchNotesWithClient(context.Background(), nextClient, "startup")
	if len(nextCalls) != 1 || !strings.HasPrefix(nextCalls[0], updateMirrors[2]) {
		t.Fatalf("再次重启未优先使用更新后的线路: %v", nextCalls)
	}
}

// 验证损坏或未知线路偏好安全回退默认顺序，且直连空前缀可被正确识别。
func TestPatchNotesMirrorCorruptOrUnknownPreferenceFallsBackToDefault(t *testing.T) {
	store := newFlowDiagnosticStore(t)

	if err := writeLocalStoreFile(store, patchNotesMirrorFile, []byte("{bad-json")); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadPatchNotesMirrorPreference(store); ok {
		t.Fatal("损坏的偏好文件不应被接受")
	}

	unknown, _ := json.Marshal(patchNotesMirrorPreference{PreferredMirror: "https://evil.example/"})
	if err := writeLocalStoreFile(store, patchNotesMirrorFile, unknown); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadPatchNotesMirrorPreference(store); ok {
		t.Fatal("不在内置列表中的线路前缀不应被接受")
	}

	direct, _ := json.Marshal(patchNotesMirrorPreference{PreferredMirror: ""})
	if err := writeLocalStoreFile(store, patchNotesMirrorFile, direct); err != nil {
		t.Fatal(err)
	}
	pref, ok := loadPatchNotesMirrorPreference(store)
	if !ok || pref != "" {
		t.Fatalf("直连线路应可正常读取: ok=%v pref=%q", ok, pref)
	}

	defaultOrder := patchNotesMirrorOrder("", false)
	wantDefault := []int{0, 1, 2, 3}
	if !reflect.DeepEqual(defaultOrder, wantDefault) {
		t.Fatalf("默认顺序不符: got %v, want %v", defaultOrder, wantDefault)
	}
}
