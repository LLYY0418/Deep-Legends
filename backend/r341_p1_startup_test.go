package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR341P1RetiredYourGGCacheMarkerAndPrefixScan(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, championDataCacheDirectory)
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	seed := &championDataCache{dir: cacheDir}

	// 1. 真正的遗留 YOUR.GG 磁盘缓存条目（首次启动必须清理）。
	legacyKey := championCacheKey(yourGGArenaHost, "/kr/api/arena/champions/103/top-builds", "limit=10", "application/json")
	legacyBody := []byte(`{"summonerId":"legacy-secret"}`)
	legacyHash := sha256.Sum256(legacyBody)
	legacyRaw, err := json.Marshal(championCacheEnvelope{
		Schema: championCacheSchema, Key: legacyKey, FetchedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		StaleUntil: time.Now().Add(time.Hour), Hash: hex.EncodeToString(legacyHash[:]), Data: legacyBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := seed.pathFor(legacyKey)
	if err := os.WriteFile(legacyPath, legacyRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. 其他合法缓存条目，仅在 512 字节之后的响应体里提及 api.your.gg（前 512B 预检必须直接跳过保留）。
	otherKey := championCacheKey(opggChampionHost, "/api/KR/champions/ranked/103", "", "application/json")
	otherPadding := strings.Repeat("x", 1024)
	otherBody := []byte(`{"pad":"` + otherPadding + `","note":"` + yourGGArenaHost + `"}`)
	otherHash := sha256.Sum256(otherBody)
	otherRaw, err := json.Marshal(championCacheEnvelope{
		Schema: championCacheSchema, Key: otherKey, FetchedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		StaleUntil: time.Now().Add(time.Hour), Hash: hex.EncodeToString(otherHash[:]), Data: otherBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherPath := seed.pathFor(otherKey)
	if err := os.WriteFile(otherPath, otherRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. 头部 512B 包含 api.your.gg 但真实 Key 并非 v1|api.your.gg| 的合法其他主机条目（二次 JSON 校验必须保留）。
	falsePositiveKey := championCacheKey(opggChampionHost, "/api/KR/champions/note/"+yourGGArenaHost, "", "application/json")
	fpBody := []byte(`{"ok":true}`)
	fpHash := sha256.Sum256(fpBody)
	fpRaw, err := json.Marshal(championCacheEnvelope{
		Schema: championCacheSchema, Key: falsePositiveKey, FetchedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		StaleUntil: time.Now().Add(time.Hour), Hash: hex.EncodeToString(fpHash[:]), Data: fpBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	fpPath := seed.pathFor(falsePositiveKey)
	if err := os.WriteFile(fpPath, fpRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. 大体积损坏的无关文件（前 512B 不含 api.your.gg，预检必须直接跳过且不报错）。
	corruptPath := filepath.Join(cacheDir, "corrupt-unrelated.json")
	corruptPayload := append([]byte(`{"schema":1,"key":"v1|ddragon.leagueoflegends.com|/x||application/json","broken":`), bytes.Repeat([]byte("A"), 256*1024)...)
	if err := os.WriteFile(corruptPath, corruptPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	store := trackTestStore(t, &localStore{root: root})
	first := newChampionDataCache(store)
	if first.migrationErr != nil {
		t.Fatalf("first migrationErr = %v", first.migrationErr)
	}
	if _, err := os.Stat(legacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy YOUR.GG entry should be deleted, err=%v", err)
	}
	for name, keep := range map[string]string{
		"other":         otherPath,
		"falsePositive": fpPath,
		"corrupt":       corruptPath,
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s entry should be kept, err=%v", name, err)
		}
	}

	// 标记文件必须落在 store.root 下而非 champion-data 目录内。
	markerPath := filepath.Join(root, retiredYourGGCacheMarker)
	if info, err := os.Stat(markerPath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("retired marker missing under store.root: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, retiredYourGGCacheMarker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired marker must not be placed inside cacheDir: err=%v", err)
	}

	// 二次构造时命中 marker 应 O(1) 直接跳过目录遍历，不会再触碰新放入的同类文件。
	secondLegacyPath := filepath.Join(cacheDir, "second-legacy-yourgg.json")
	if err := os.WriteFile(secondLegacyPath, legacyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	second := newChampionDataCache(store)
	if second.migrationErr != nil {
		t.Fatalf("second migrationErr = %v", second.migrationErr)
	}
	if _, err := os.Stat(secondLegacyPath); err != nil {
		t.Fatalf("second startup should skip directory scan via marker, err=%v", err)
	}
}

func TestR341P1DelayedExternalTasksAndInGameQuiet(t *testing.T) {
	if startupBackgroundProbeDelay != 3500*time.Millisecond {
		t.Fatalf("startupBackgroundProbeDelay = %s, want 3.5s", startupBackgroundProbeDelay)
	}
	for _, quietPhase := range []string{"ChampSelect", "GameStart", "InProgress", "Reconnect"} {
		if !isBackgroundNetworkQuietPhase(quietPhase) {
			t.Fatalf("phase %q should be treated as quiet", quietPhase)
		}
	}
	for _, activePhase := range []string{"", "None", "Lobby", "Matchmaking", "WaitingForStats", "EndOfGame"} {
		if isBackgroundNetworkQuietPhase(activePhase) {
			t.Fatalf("phase %q should not be treated as quiet", activePhase)
		}
	}

	// 验证 runDelayedPeriodicTask 在延迟到达前不执行，且在 quiet 阶段跳过，离开 quiet 后恢复执行。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var quiet atomic.Bool
	quiet.Store(true)
	var runs atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDelayedPeriodicTask(ctx, 35*time.Millisecond, 20*time.Millisecond, quiet.Load, func(context.Context) {
			runs.Add(1)
		})
	}()

	time.Sleep(15 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("task executed before initial delay: runs=%d", got)
	}
	// 经过 initialDelay 与多个周期，但仍处于 quiet 阶段，执行次数必须保持 0。
	time.Sleep(75 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("task should skip during quiet phases: runs=%d", got)
	}
	// 切回大厅（非 quiet）后应很快执行。
	quiet.Store(false)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && runs.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := runs.Load(); got == 0 {
		t.Fatal("task did not resume after leaving quiet phase")
	}

	// 验证 aramkit.versions 与 automaticNetworkMeasurements 对 a.gameplayFlow.phase 的真实集成跳过逻辑。
	t.Setenv("DEEP_LEGENDS_SYSTEM_PROXY", "http://127.0.0.1:7890")
	provider := newChampionProvider()
	rt := provider.client.Transport.(*automaticNetworkTransport)
	defer rt.CloseIdleConnections()

	var probeHits atomic.Int32
	rt.probes = map[string]string{"riot": "http://probe.invalid/"}
	rt.direct = r196RoundTrip(func(*http.Request) (*http.Response, error) {
		probeHits.Add(1)
		return updateResponse(200, nil), nil
	})
	rt.proxy = r196RoundTrip(func(*http.Request) (*http.Response, error) {
		probeHits.Add(1)
		return updateResponse(200, nil), nil
	})

	var aramkitHits atomic.Int32
	aramkitProvider := newChampionProvider()
	aramkitProvider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		aramkitHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"versions":["16.19.1"]}`)),
			Request:    req,
		}, nil
	})}

	aNet := &app{champions: provider}
	aNet.gameplayFlow.mu.Lock()
	aNet.gameplayFlow.phase = "InProgress"
	aNet.gameplayFlow.mu.Unlock()
	netCtx, netCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer netCancel()
	aNet.runAutomaticNetworkMeasurementsLoop(netCtx, 10*time.Millisecond, 15*time.Millisecond)
	if got := probeHits.Load(); got != 0 {
		t.Fatalf("automaticNetworkMeasurements probed during InProgress: hits=%d", got)
	}

	aAram := &app{champions: aramkitProvider}
	aAram.gameplayFlow.mu.Lock()
	aAram.gameplayFlow.phase = "ChampSelect"
	aAram.gameplayFlow.mu.Unlock()
	aramCtx, aramCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer aramCancel()
	aAram.runAramkitVersionsLoop(aramCtx, 10*time.Millisecond, 15*time.Millisecond)
	if got := aramkitHits.Load(); got != 0 {
		t.Fatalf("aramkit.versions fetched during ChampSelect: hits=%d", got)
	}

	// 回到 Lobby 后首次延迟拉取应正常触发。
	aAram.gameplayFlow.mu.Lock()
	aAram.gameplayFlow.phase = "Lobby"
	aAram.gameplayFlow.mu.Unlock()
	aramLobbyCtx, aramLobbyCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer aramLobbyCancel()
	aAram.runAramkitVersionsLoop(aramLobbyCtx, 5*time.Millisecond, 0)
	if got := aramkitHits.Load(); got == 0 {
		t.Fatal("aramkit.versions did not run in Lobby phase")
	}
}

func TestR341P1CommunityDragonShortCircuitFastFailAndRecovery(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\nfixture-icon")
	ddBytes := []byte("\x89PNG\r\n\x1a\nddragon-fallback")

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	readNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var mode atomic.Int32 // 0=503, 1=check-deadline-and-succeed, 2=404
	var cdragonCalls, ddragonCalls atomic.Int32
	var observedRemainingMS atomic.Int64

	provider := newChampionProvider()
	provider.patch = "16.19.1"
	provider.championMeta[103] = championMetadata{ID: 103, Key: "Ahri"}
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Hostname() {
		case communityDragonHost:
			cdragonCalls.Add(1)
			if dl, ok := req.Context().Deadline(); ok {
				observedRemainingMS.Store(time.Until(dl).Milliseconds())
			}
			switch mode.Load() {
			case 0:
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("503")), Request: req}, nil
			case 1:
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(pngBytes)), Request: req}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("404")), Request: req}, nil
			}
		case dataDragonHost:
			ddragonCalls.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(ddBytes)), Request: req}, nil
		default:
			return nil, errors.New("unexpected host: " + req.URL.Hostname())
		}
	})}

	a := &app{champions: provider}
	a.cdragonFastFail.now = readNow

	// 1. 404 与 Canceled 绝不触发短熔断。
	mode.Store(2)
	for i := 0; i < 3; i++ {
		_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/missing-"+string(rune('a'+i))+".png")
	}
	a.recordCommunityDragonFastFailResult(context.Canceled)
	a.recordCommunityDragonFastFailResult(context.Canceled)
	if a.cdragonFastFail.isDegraded() {
		t.Fatal("404 or Canceled must not trigger CommunityDragon fast-fail window")
	}

	// 2. 连续 2 批独立 503 必须进入 60s 快速降级窗（R343 P11-2：同一批防抖窗内只计 1 次，需跨过合并窗才算第 2 批）。
	mode.Store(0)
	if _, err := a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/fail-1.png"); err == nil {
		t.Fatal("expected first 503 failure")
	}
	if a.cdragonFastFail.isDegraded() {
		t.Fatal("single failure should not enter fast-fail window yet")
	}
	advance(cdragonFastFailCoalesceWindow + 100*time.Millisecond)
	if _, err := a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/fail-2.png"); err == nil {
		t.Fatal("expected second 503 failure")
	}
	if !a.cdragonFastFail.isDegraded() {
		t.Fatal("two consecutive 5xx failures must enter 60s fast-fail window")
	}

	// 3. 降级窗内：有 DataDragon 精确候选的路径（英雄头像）走 handleChampionAsset 应 0 次请求 CDragon 直接切 DataDragon。
	beforeCDragon := cdragonCalls.Load()
	rec := httptest.NewRecorder()
	a.handleChampionAsset(rec, httptest.NewRequest(http.MethodGet, "/api/champion-asset?source=communitydragon&path=/latest/plugins/rcp-be-lol-game-data/global/default/v1/champion-icons/103.png", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), ddBytes) {
		t.Fatalf("degraded champion icon fallback = status %d body %q", rec.Code, rec.Body.Bytes())
	}
	if cdragonCalls.Load() != beforeCDragon {
		t.Fatalf("degraded window should skip CDragon when DataDragon fallback exists: before=%d after=%d", beforeCDragon, cdragonCalls.Load())
	}
	if ddragonCalls.Load() != 1 {
		t.Fatalf("expected 1 DataDragon fallback call, got %d", ddragonCalls.Load())
	}

	// 4. 降级窗内：/api/image 链路（召唤师头像）同样 0 次请求 CDragon 直接切 DataDragon。
	recImg := httptest.NewRecorder()
	a.handleImage(recImg, httptest.NewRequest(http.MethodGet, "/api/image?path=/lol-game-data/assets/v1/profile-icons/29.jpg", nil))
	if recImg.Code != http.StatusOK || !bytes.Equal(recImg.Body.Bytes(), ddBytes) {
		t.Fatalf("degraded /api/image profile icon fallback = status %d body %q", recImg.Code, recImg.Body.Bytes())
	}
	if cdragonCalls.Load() != beforeCDragon {
		t.Fatalf("/api/image should skip CDragon in degraded window when DataDragon fallback exists")
	}

	// 5. 降级窗内：无 DataDragon 备用源的海克斯图标保持原远程小图标超时（约 3s，R343 P11-2 不再缩到 1.2s），且成功一次立即清零计数退出降级窗。
	mode.Store(1)
	observedRemainingMS.Store(0)
	got, err := a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/recover.png")
	if err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("recovery request failed: err=%v len=%d", err, len(got))
	}
	if rem := observedRemainingMS.Load(); rem < 2000 || rem > int64(publicRemoteImageTimeout/time.Millisecond)+150 {
		t.Fatalf("degraded no-fallback CDragon image must keep original ~3s timeout: remaining_ms=%d", rem)
	}
	if a.cdragonFastFail.isDegraded() {
		t.Fatal("single successful CDragon response must clear failures and exit degraded window")
	}

	// 6. 验证超时窗口到期（60s 后）自动退出降级窗。
	mode.Store(0)
	_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/exp-1.png")
	advance(cdragonFastFailCoalesceWindow + 100*time.Millisecond)
	_, _ = a.loadChampionRemoteAsset(context.Background(), provider, "communitydragon", communityDragonHost, "/latest/game/assets/ux/kiwi/augments/icons/exp-2.png")
	if !a.cdragonFastFail.isDegraded() {
		t.Fatal("expected degraded window after two 5xx")
	}
	advance(cdragonFastFailWindow + time.Second)
	if a.cdragonFastFail.isDegraded() {
		t.Fatal("degraded window should expire after 60s")
	}
}
