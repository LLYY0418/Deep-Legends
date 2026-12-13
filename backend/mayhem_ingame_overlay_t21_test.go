package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func t21InGameUpdate(augmentID int64) MayhemInGameStateUpdate {
	return MayhemInGameStateUpdate{
		ChampionID: 145,
		Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Visible:   true,
			Round:     2,
			CardCount: 1,
			GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
			Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: augmentID}},
		},
	}
}

func t21WaitChannel(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func t21WaitOverlayFrame(t *testing.T, sub *mayhemOverlaySubscriber, match func(MayhemOverlayInGameMessage) bool) MayhemOverlayInGameMessage {
	t.Helper()
	timeout := time.NewTimer(4 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case <-sub.notify:
			for _, raw := range sub.drain() {
				var msg MayhemOverlayInGameMessage
				if err := json.Unmarshal(raw, &msg); err != nil {
					t.Fatal(err)
				}
				if msg.Visible && msg.Type == mayhemOverlayTargetInGame && len(msg.Cards) > 0 && match(msg) {
					return msg
				}
			}
		case <-timeout.C:
			t.Fatal("timed out waiting for overlay frame")
		}
	}
}

func t21WarmupProvider(t *testing.T) *championProvider {
	t.Helper()
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	var detail aramkitRawDetail
	r325Fixture(t, "champion-145", &detail)
	// R328 D20 完备口径要求同组所有就绪槽位均有合法统计才会点亮推荐角标；
	// 除 3086 外一并为第 3 轮切轮用例使用的 1029 提供低胜率对照统计，确保 3086 仍按既有断言获推荐。
	warmupStats := []aramkitStat{
		{ID: 3086, Rank: 1, SampleCount: 1000, WinRate: 0.61, PickRate: 0.1},
		{ID: 1029, Rank: 2, SampleCount: 1000, WinRate: 0.52, PickRate: 0.08},
	}
	detail.Augments = aramkitTable{
		All: warmupStats,
		Stages: map[string][]aramkitStat{
			"1": warmupStats,
			"2": warmupStats,
			"3": warmupStats,
		},
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	p, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": raw,
	})
	return p
}

func TestT21InGameHeroLoadReturnsAugmentResourceError(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	var namesCalls atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json") && namesCalls.Add(1) <= 2 {
			return nil, context.Canceled
		}
		return fixtureTransport.RoundTrip(req)
	})

	var publishedStats atomic.Pointer[mayhemInGameHeroData]
	hero, err := loadMayhemInGameHeroDataFromProvider(context.Background(), p, 145, func(data *mayhemInGameHeroData) {
		publishedStats.Store(data)
	})
	if !errors.Is(err, context.Canceled) || mayhemInGameWarmErrorStage(err) != mayhemInGameWarmStageNames {
		t.Fatalf("wanted names stage cancel error, got hero=%+v, err=%v (stage=%q)", hero, err, mayhemInGameWarmErrorStage(err))
	}
	if hero == nil || hero.isComplete() || !hero.namesPending || hero.Styles != nil || hero.All[3086].Games == 0 {
		t.Fatalf("names error must preserve available stats without marking complete: %+v", hero)
	}
	if stats := publishedStats.Load(); stats == nil || stats.Styles != nil || stats.All[3086].Games == 0 {
		t.Fatalf("available stats were not delivered: %+v", stats)
	}

	// 从保留的统计快照直接续传 names 和 styles 阶段即可补齐完整数据。
	hero, err = loadMayhemInGameHeroNames(context.Background(), p, hero, nil)
	if err != nil || hero == nil || hero.namesPending || hero.AugmentNames[3086] == "" {
		t.Fatalf("names retry did not load augment names: hero=%+v, err=%v", hero, err)
	}
	hero, err = loadMayhemInGameHeroStyles(context.Background(), p, hero)
	if err != nil || hero == nil || !hero.isComplete() || len(hero.Styles) == 0 {
		t.Fatalf("styles load after names retry failed: hero=%+v, err=%v", hero, err)
	}
}

func TestT21InGameStyleWarmRetriesAfterFailure(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	namesStarted, releaseNames := make(chan struct{}), make(chan struct{})
	failing, retryStarted := make(chan struct{}), make(chan struct{})
	releaseFailure, releaseRetry := make(chan struct{}), make(chan struct{})
	var styleCalls atomic.Int32
	var namesOnce sync.Once
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json") {
			namesOnce.Do(func() { close(namesStarted) })
			select {
			case <-releaseNames:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") {
			switch styleCalls.Add(1) {
			case 1:
				close(failing)
				select {
				case <-releaseFailure:
				case <-req.Context().Done():
				}
				return nil, context.Canceled
			case 2:
				return nil, context.Canceled
			case 3:
				close(retryStarted)
				select {
				case <-releaseRetry:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
		}
		return fixtureTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmTimeouts.styles = 200 * time.Millisecond
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitChannel(t, namesStarted, "augment names request")
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.Cards[0].WinRate != nil && msg.Cards[0].Recommended && msg.Cards[0].StyleFit == nil
	})
	close(releaseNames)
	t21WaitChannel(t, failing, "first styles request")
	close(releaseFailure)
	t21WaitChannel(t, retryStarted, "styles retry without another recognizer update")
	h.mu.Lock()
	cached := h.inGameHeroCache[145]
	h.mu.Unlock()
	if cached != nil {
		t.Fatal("failed styles were saved to the complete hero cache")
	}
	close(releaseRetry)
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.Cards[0].StyleFit != nil && msg.Cards[0].Recommended
	})
}

func TestT21InGameStyleWarmRetriesAfterDeadline(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	styleDeadline := make(chan struct{})
	var deadlineOnce sync.Once
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") {
			<-req.Context().Done()
			deadlineOnce.Do(func() { close(styleDeadline) })
			return nil, req.Context().Err()
		}
		return fixtureTransport.RoundTrip(req)
	})
	diskStyle := r325Fixture(t, "champion-145-single-augments", nil)
	retrying := make(chan struct{})
	releaseRetry := make(chan struct{})
	retryWaitEntered := make(chan struct{})
	allowRetry := make(chan struct{})
	var diskReady atomic.Bool
	var retryOnce sync.Once
	var retryWaitOnce sync.Once
	var retryDelay atomic.Int64
	c := p.aramkitClient()
	c.readFile = func(name string) ([]byte, error) {
		// Windows 上 filepath.Join 会生成反斜杠路径，必须统一转为正斜杠后再匹配文件名后缀。
		if diskReady.Load() && strings.HasSuffix(filepath.ToSlash(name), "/145-single-augments.json") {
			retryOnce.Do(func() { close(retrying) })
			<-releaseRetry
			return diskStyle, nil
		}
		return os.ReadFile(name)
	}

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmTimeouts.styles = 200 * time.Millisecond
	// 注入确定性重试等待钩子：保留真实 styles 超时触发，并在设置 diskReady 后才放行重试，
	// 避免墙钟退避与测试主协程竞态导致重试提前撞上 ARAMKit 冷却。
	h.inGameWarmWait = func(ctx context.Context, d time.Duration) error {
		retryDelay.Store(int64(d))
		retryWaitOnce.Do(func() { close(retryWaitEntered) })
		select {
		case <-allowRetry:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)
	release := sync.OnceFunc(func() { close(releaseRetry) })
	defer release()
	allow := sync.OnceFunc(func() { close(allowRetry) })
	defer allow()

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && !msg.StylesReady && msg.Cards[0].Recommended
	})
	select {
	case <-styleDeadline:
	case <-time.After(7 * time.Second):
		t.Fatal("styles request was not bounded by the warmup deadline")
	}
	t21WaitChannel(t, retryWaitEntered, "styles retry wait after the request deadline")
	if time.Duration(retryDelay.Load()) <= 0 {
		t.Fatalf("expected positive retry delay after deadline, got %v", time.Duration(retryDelay.Load()))
	}
	diskReady.Store(true)
	allow()
	t21WaitChannel(t, retrying, "styles retry after the request deadline")
	h.mu.Lock()
	cached := h.inGameHeroCache[145]
	h.mu.Unlock()
	if cached != nil {
		t.Fatal("timed-out styles were saved to the complete hero cache")
	}
	release()
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StylesReady && msg.Cards[0].StyleFit != nil
	})
}

func TestT21InGameDataChangeRejectsLateWarmAndRepushesCurrentFrame(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	oldVersion, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	nextVersion := oldVersion
	nextVersion.Version = "16.24"
	nextVersion.DataPath += "-next"
	var nextDetail aramkitRawDetail
	r325Fixture(t, "champion-145", &nextDetail)
	nextDetail.AugmentCombinations = nil
	nextStats := []aramkitStat{{ID: 3086, Rank: 1, SampleCount: 1000, WinRate: 0.71, PickRate: 0.1}}
	nextDetail.Augments = aramkitTable{
		All:    nextStats,
		Stages: map[string][]aramkitStat{"2": nextStats},
	}
	nextBytes, err := json.Marshal(nextDetail)
	if err != nil {
		t.Fatal(err)
	}

	fixtureTransport := p.client.Transport
	oldStarted, oldCanceled, releaseOld := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseOld) })
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/"+oldVersion.DataPath+"/stats/all/champion-details/145-single-augments.json" {
			close(oldStarted)
			<-req.Context().Done()
			close(oldCanceled)
			<-releaseOld
		}
		return fixtureTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmTimeouts.styles = 200 * time.Millisecond
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)
	defer release()

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitChannel(t, oldStarted, "old styles request")
	h.mu.Lock()
	oldDone := h.inGameWarmDone
	h.mu.Unlock()

	c := p.aramkitClient()
	c.mu.Lock()
	c.versions.Payload = aramkitVersions{Latest: nextVersion.Version, Versions: []aramkitVersion{nextVersion}}
	c.memory[nextVersion.DataPath+"/stats/all/champion-details/145.json"] = nextBytes
	c.mu.Unlock()
	h.onDataChanged()

	t21WaitChannel(t, oldCanceled, "old prewarm cancellation")
	frame := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.Cards[0].WinRate != nil && *msg.Cards[0].WinRate == 0.71
	})
	if frame.Round != 2 || frame.Cards[0].AugmentID != 3086 || !frame.Cards[0].Recommended {
		t.Fatalf("current selection was not repushed: %+v", frame)
	}
	release()
	t21WaitChannel(t, oldDone, "late old prewarm return")
	h.mu.Lock()
	cached := h.inGameHeroCache[145]
	h.mu.Unlock()
	if cached == nil || cached.All[3086].WinRate != 0.71 || cached.Styles == nil || len(cached.Styles) != 0 {
		t.Fatalf("expected refreshed statistics and completed empty styles, got %+v", cached)
	}
	if extra := sub.drain(); len(extra) != 0 {
		t.Fatalf("late prewarm emitted %d stale frames", len(extra))
	}
}

func TestT21InGameDataRepushCannotRestoreHiddenFrame(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	hero := &mayhemInGameHeroData{
		ChampionID: 145,
		Styles:     []MayhemStyle{},
		All:        map[int64]mayhemInGameAugmentStat{3086: {Games: 1000, WinRate: 0.61}},
	}
	replayStarted, letReplayFinish := make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	h.mu.Lock()
	h.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	h.probeGameWindow = func() (MayhemGameWindow, bool) {
		if probes.Add(1) == 2 {
			close(replayStarted)
			<-letReplayFinish
		}
		return MayhemGameWindow{}, false
	}
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)
	release := sync.OnceFunc(func() { close(letReplayFinish) })
	defer release()
	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool { return msg.Cards[0].Recommended })

	replayDone := make(chan struct{})
	go func() {
		defer close(replayDone)
		h.onDataChanged()
	}()
	t21WaitChannel(t, replayStarted, "data refresh in mid-render")
	a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{})
	release()
	t21WaitChannel(t, replayDone, "superseded data refresh to finish")
	queued := sub.drain()
	if len(queued) != 1 || string(queued[0]) != string(marshalMayhemOverlayHide(mayhemOverlayTargetInGame, false)) {
		t.Fatalf("should still have only the hide frame queued, got %q", queued)
	}
}

// TestT21InGameWarmRetryCapPreservesStatsAndResets 覆盖返工项 1：
// 上游持续失败时重试次数受限、协程正常退出、只写一条达上限诊断且保留已有统计，onDataChanged 后重置计数恢复加载。
func TestT21InGameWarmRetryCapPreservesStatsAndResets(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	var failStyles atomic.Bool
	failStyles.Store(true)
	var styleAttempts atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") && failStyles.Load() {
			if req.URL.Host == aramkitDataCN {
				styleAttempts.Add(1)
			}
			return nil, context.Canceled
		}
		return fixtureTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmRetryDelay = time.Millisecond
	h.inGameWarmMaxRetryDelay = 2 * time.Millisecond
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && !msg.StylesReady && msg.Cards[0].Recommended
	})

	// 等待预热协程在达到上限后自动退出。
	r325T11WaitCondition(t, 4*time.Second, "warmup goroutine exits at retry cap", func() bool {
		h.mu.Lock()
		done := h.inGameWarmDone == nil && h.inGameWarmAttempts[145] >= mayhemInGameWarmMaxAttempts
		h.mu.Unlock()
		return done
	})

	if got := int(styleAttempts.Load()); got != mayhemInGameWarmMaxAttempts {
		t.Fatalf("styles attempts = %d, want %d", got, mayhemInGameWarmMaxAttempts)
	}

	// 退出后必须保留已经可用的统计，不能被 defer 误清。
	h.mu.Lock()
	keptStats := h.inGameHeroStats
	cachedComplete := h.inGameHeroCache[145]
	h.mu.Unlock()
	if keptStats == nil || keptStats.All[3086].Games == 0 || cachedComplete != nil {
		t.Fatalf("expected available stats retained and incomplete hero uncached, got stats=%+v, cache=%+v", keptStats, cachedComplete)
	}

	// 同一局上一轮消失后再收到新一轮识别帧时，继续使用保留统计且不重启超限预热（D10：需经过消失并含新卡推进到第 3 轮）。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	nextUpdate := t21InGameUpdate(3086)
	nextUpdate.State.Round = 3
	nextUpdate.State.CardCount = 2
	nextUpdate.State.Slots = []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1029},
	}
	a.HandleMayhemRecognizerInGameState(nextUpdate)
	frame := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.Round == 3 && msg.StatsReady && msg.Cards[0].WinRate != nil && msg.Cards[0].Recommended
	})
	if frame.StylesReady {
		t.Fatalf("styles should remain unready after cap: %+v", frame)
	}
	if got := int(styleAttempts.Load()); got != mayhemInGameWarmMaxAttempts {
		t.Fatalf("subsequent frame restarted exhausted warmup: attempts=%d", got)
	}

	exhaustedEvents := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted")
	if len(exhaustedEvents) != 1 || exhaustedEvents[0]["stage"] != mayhemInGameWarmStageStyles {
		t.Fatalf("expected exactly 1 exhausted diagnostic for styles, got %+v", exhaustedEvents)
	}
	retryEvents := r175Events(t, a, "mayhem_ingame_hero_warm_retry")
	if len(retryEvents) != mayhemInGameWarmMaxAttempts-1 {
		t.Fatalf("expected %d retry diagnostics before cap, got %d (%+v)", mayhemInGameWarmMaxAttempts-1, len(retryEvents), retryEvents)
	}

	// onDataChanged 后重置重试计数，恢复上游后能够重新预热并补齐流派。
	failStyles.Store(false)
	h.onDataChanged()
	full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StylesReady && msg.Cards[0].StyleFit != nil && msg.Cards[0].Recommended
	})
	if full.Round != 3 {
		t.Fatalf("expected refreshed round 3 frame after data change, got %+v", full)
	}
}

// TestT21InGameWarmStatsCapAndNewMatchReset 覆盖返工项 1（统计阶段持续失败上限与新局重置）：
// 统计阶段持续失败达到上限后停止且不再重刷诊断，进入新一局后重置重试计数并成功加载。
func TestT21InGameWarmStatsCapAndNewMatchReset(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	var failStats atomic.Bool
	failStats.Store(true)
	var statsAttempts atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/champion-details/145.json") && failStats.Load() {
			if req.URL.Host == aramkitDataCN {
				statsAttempts.Add(1)
			}
			return nil, context.Canceled
		}
		return fixtureTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmRetryDelay = time.Millisecond
	h.inGameWarmMaxRetryDelay = 2 * time.Millisecond
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)

	match1 := t21InGameUpdate(3086)
	match1.GameIDHash = "match-1"
	a.HandleMayhemRecognizerInGameState(match1)

	r325T11WaitCondition(t, 4*time.Second, "stats warmup stops at cap", func() bool {
		h.mu.Lock()
		done := h.inGameWarmDone == nil && h.inGameWarmAttempts[145] >= mayhemInGameWarmMaxAttempts
		h.mu.Unlock()
		return done
	})
	if got := int(statsAttempts.Load()); got != mayhemInGameWarmMaxAttempts {
		t.Fatalf("stats attempts = %d, want %d", got, mayhemInGameWarmMaxAttempts)
	}

	// 同局再次推送状态帧，不再重启预热也不追加诊断。
	match1Next := match1
	match1Next.State.Round = 3
	a.HandleMayhemRecognizerInGameState(match1Next)
	h.mu.Lock()
	warmRunning := h.inGameWarmDone != nil
	h.mu.Unlock()
	if warmRunning || int(statsAttempts.Load()) != mayhemInGameWarmMaxAttempts {
		t.Fatalf("same match restarted warmup after cap: running=%v attempts=%d", warmRunning, statsAttempts.Load())
	}
	if exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted"); len(exhausted) != 1 || exhausted[0]["stage"] != mayhemInGameWarmStageStats {
		t.Fatalf("expected single stats exhausted diagnostic, got %+v", exhausted)
	}

	// 新的一局开始，重置重试计数并成功加载统计与流派。
	failStats.Store(false)
	match2 := t21InGameUpdate(3086)
	match2.GameIDHash = "match-2"
	match2.State.Round = 1
	a.HandleMayhemRecognizerInGameState(match2)
	full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.Round == 1 && msg.StatsReady && msg.StylesReady && msg.Cards[0].StyleFit != nil
	})
	if !full.Cards[0].Recommended {
		t.Fatalf("new match did not enrich recommendations after retry reset: %+v", full)
	}
}

// TestT21InGameWarmNamesAndStylesStagesSeparatedNoDuplicateStatsFrame 覆盖返工项 2：
// names 与 styles 阶段失败分开处理、诊断 stage 准确区分，且重试期间不重复拉取/重推同一版本的统计帧。
func TestT21InGameWarmNamesAndStylesStagesSeparatedNoDuplicateStatsFrame(t *testing.T) {
	p := t21WarmupProvider(t)
	fixtureTransport := p.client.Transport
	var detailAttempts, namesAttempts, styleAttempts atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == aramkitDataCN {
			switch {
			case strings.HasSuffix(req.URL.Path, "/champion-details/145.json"):
				detailAttempts.Add(1)
			case strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json"):
				if namesAttempts.Add(1) <= 2 {
					return nil, context.Canceled
				}
			case strings.HasSuffix(req.URL.Path, "/145-single-augments.json"):
				if styleAttempts.Add(1) <= 1 {
					return nil, context.Canceled
				}
			}
		} else {
			// COM 备用节点与 CN 同步模拟对应阶段失败。
			switch {
			case strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json") && namesAttempts.Load() <= 2:
				return nil, context.Canceled
			case strings.HasSuffix(req.URL.Path, "/145-single-augments.json") && styleAttempts.Load() <= 1:
				return nil, context.Canceled
			}
		}
		return fixtureTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	var renderCalls atomic.Int32
	h.mu.Lock()
	h.inGameWarmRetryDelay = time.Millisecond
	h.inGameWarmMaxRetryDelay = 2 * time.Millisecond
	h.probeGameWindow = func() (MayhemGameWindow, bool) {
		renderCalls.Add(1)
		return MayhemGameWindow{}, false
	}
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && msg.StylesReady && msg.Cards[0].StyleFit != nil
	})
	if full.Cards[0].Name == "" || !full.Cards[0].Recommended {
		t.Fatalf("expected complete frame with name and recommendation, got %+v", full)
	}

	// 仅应渲染 3 次：冷启动首帧 + 同版本统计就绪帧（1 次）+ 完整流派帧（1 次）；names/styles 重试不得重推统计帧。
	if got := renderCalls.Load(); got != 3 {
		t.Fatalf("renderCalls = %d, want 3 (initial + single stats + complete)", got)
	}
	if got := detailAttempts.Load(); got != 1 {
		t.Fatalf("detail loaded %d times, want 1 (stats must not be cleared on names failure)", got)
	}

	retries := r175Events(t, a, "mayhem_ingame_hero_warm_retry")
	if len(retries) != 3 {
		t.Fatalf("expected 3 retry diagnostics (2 names + 1 styles), got %d: %+v", len(retries), retries)
	}
	if retries[0]["stage"] != mayhemInGameWarmStageNames || retries[1]["stage"] != mayhemInGameWarmStageNames {
		t.Fatalf("expected first 2 retries on names stage, got %+v", retries[:2])
	}
	if retries[2]["stage"] != mayhemInGameWarmStageStyles {
		t.Fatalf("expected 3rd retry on styles stage, got %+v", retries[2])
	}
}

// TestT21InGameConcurrentDisableClearsDirtyStateAndSkipsWarmup 覆盖返工项 3：
// 并发关闭 augmentCards 开关时，锁内复核与 publishInGameFrame 拦截均同步清理脏状态且不触发无效预热。
func TestT21InGameConcurrentDisableClearsDirtyStateAndSkipsWarmup(t *testing.T) {
	// 子场景 1：模拟 HandleMayhemRecognizerInGameState 刚过锁外读取、尚未拿到 hub.mu 时并发关闭开关。
	t.Run("LockRecheckPreventsDirtyUpdateAndWarmup", func(t *testing.T) {
		p := t21WarmupProvider(t)
		fixtureTransport := p.client.Transport
		var upstreamReqs atomic.Int32
		p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
			upstreamReqs.Add(1)
			return fixtureTransport.RoundTrip(req)
		})

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		// 预热偏好缓存为开启状态，然后占住 hub.mu 构造“锁外为开、锁内已关”的确定性窗口。
		on := defaultMayhemAssistSettings()
		setCachedMayhemAssistSettings(a.storage, on)
		h.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
		}()
		// 等待一小会确保协程推进到锁外读取之后再关闭开关并释放 hub.mu。
		time.Sleep(15 * time.Millisecond)
		off := defaultMayhemAssistSettings()
		off.AugmentCards = false
		setCachedMayhemAssistSettings(a.storage, off)
		h.mu.Unlock()
		t21WaitChannel(t, done, "concurrent HandleMayhemRecognizerInGameState")

		h.mu.Lock()
		dirtyUpdate := h.lastInGameUpdate
		warmRunning := h.inGameWarmCancel != nil
		visible := h.cache.inGameVisible
		h.mu.Unlock()
		if dirtyUpdate != nil || warmRunning || visible {
			t.Fatalf("disabled augmentCards left dirty state: update=%+v warm=%v visible=%v", dirtyUpdate, warmRunning, visible)
		}
		if upstreamReqs.Load() != 0 {
			t.Fatalf("disabled augmentCards triggered %d upstream warmup requests", upstreamReqs.Load())
		}
		for _, raw := range sub.drain() {
			if strings.Contains(string(raw), `"type":"in-game"`) {
				t.Fatalf("disabled augmentCards emitted visible frame: %s", raw)
			}
		}
	})

	// 子场景 2：渲染中途关闭开关，publishInGameFrame 拦截时必须同步清理 lastInGameUpdate 并下发 destroy。
	t.Run("PublishInterceptClearsState", func(t *testing.T) {
		a := r175App(t)
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		h.mu.Lock()
		h.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) {
			return &mayhemInGameHeroData{
				ChampionID: 145,
				Styles:     []MayhemStyle{},
				All:        map[int64]mayhemInGameAugmentStat{3086: {Games: 1000, WinRate: 0.61}},
			}, nil
		}
		h.probeGameWindow = func() (MayhemGameWindow, bool) {
			// 在进入 publishInGameFrame 前关闭开关，验证拦截时清理残留状态。
			off := defaultMayhemAssistSettings()
			off.AugmentCards = false
			setCachedMayhemAssistSettings(a.storage, off)
			return MayhemGameWindow{}, false
		}
		h.mu.Unlock()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))

		h.mu.Lock()
		dirtyUpdate := h.lastInGameUpdate
		visible := h.cache.inGameVisible
		cachedLen := len(h.inGameHeroCache)
		h.mu.Unlock()
		if dirtyUpdate != nil || visible || cachedLen != 0 {
			t.Fatalf("publishInGameFrame intercept failed to clear state: update=%+v visible=%v cache=%d", dirtyUpdate, visible, cachedLen)
		}
		frames := sub.drain()
		if len(frames) != 1 || string(frames[0]) != string(marshalMayhemOverlayHide(mayhemOverlayTargetInGame, true)) {
			t.Fatalf("expected destroy hide frame after intercept, got %q", frames)
		}
	})
}

// TestT21InGameNoEligibleComboStillLoadsNewAugmentNames 覆盖返工项 4：
// 无合格流派组合时仍加载海克斯名称资源，新版本不在内置包中的海克斯具备中文名且不请求 single-augments；
// 名称资源持续失败时降级保留统计与内置词典。
func TestT21InGameNoEligibleComboStillLoadsNewAugmentNames(t *testing.T) {
	const newAugmentID int64 = 990001
	const newAugmentName = "新版本棱彩海克斯"
	if bundledMayhemAugmentNames()[newAugmentID] != "" {
		t.Fatalf("test assumption violated: %d already exists in bundled names", newAugmentID)
	}

	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	var detail aramkitRawDetail
	r325Fixture(t, "champion-145", &detail)
	detail.AugmentCombinations = nil
	detail.Augments = aramkitTable{
		All: []aramkitStat{
			{ID: int(newAugmentID), Rank: 1, Tier: "OP", SampleCount: 1200, WinRate: 0.62, PickRate: 0.12},
			{ID: 1068, Rank: 2, Tier: "A", SampleCount: 1000, WinRate: 0.54, PickRate: 0.08},
		},
	}
	detailRaw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var augments map[string]aramkitResource
	r325Fixture(t, "augment-resources", &augments)
	augments["990001"] = aramkitResource{Name: newAugmentName}
	augRaw, err := json.Marshal(augments)
	if err != nil {
		t.Fatal(err)
	}

	p, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": detailRaw,
		"/" + v.ResourcePath + "/zh-CN/resources/augments.json":   augRaw,
	})
	fixtureTransport := p.client.Transport
	var singleCalls atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "-single-augments.json") {
			singleCalls.Add(1)
		}
		return fixtureTransport.RoundTrip(req)
	})

	hero, err := loadMayhemInGameHeroDataFromProvider(context.Background(), p, 145, nil)
	if err != nil || hero == nil || !hero.isComplete() {
		t.Fatalf("expected complete hero with loaded names, got hero=%+v, err=%v", hero, err)
	}
	if len(hero.Styles) != 0 || singleCalls.Load() != 0 {
		t.Fatalf("no-combo hero should keep empty styles without fetching single-augments: styles=%d calls=%d", len(hero.Styles), singleCalls.Load())
	}
	if hero.AugmentNames[newAugmentID] != newAugmentName {
		t.Fatalf("new augment name = %q, want %q", hero.AugmentNames[newAugmentID], newAugmentName)
	}
	enriched := enrichMayhemInGameCards(
		[]MayhemOverlayInGameCard{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: newAugmentID}},
		2,
		MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true},
		hero,
		nil,
	)
	if enriched[0].Name != newAugmentName || !enriched[0].Recommended {
		t.Fatalf("new augment card was not enriched with ARAMKit name: %+v", enriched[0])
	}

	// 名称资源持续失败时，无流派组合英雄仍应交付统计并在耗尽后保留统计、降级使用内置海克斯词典。
	pFail, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": detailRaw,
	})
	failTransport := pFail.client.Transport
	pFail.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json") {
			return nil, context.Canceled
		}
		return failTransport.RoundTrip(req)
	})

	a := r175App(t)
	a.champions = pFail
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	h.mu.Lock()
	h.inGameWarmRetryDelay = time.Millisecond
	h.inGameWarmMaxRetryDelay = 2 * time.Millisecond
	h.mu.Unlock()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(1068))
	fallbackFrame := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && msg.StylesReady && msg.Cards[0].Recommended
	})
	if fallbackFrame.Cards[0].Name == "" {
		t.Fatalf("expected bundled fallback name for augment 1068, got %+v", fallbackFrame.Cards[0])
	}
	r325T11WaitCondition(t, 4*time.Second, "names warmup stops at cap for no-combo hero", func() bool {
		h.mu.Lock()
		done := h.inGameWarmDone == nil && h.inGameWarmAttempts[145] >= mayhemInGameWarmMaxAttempts
		h.mu.Unlock()
		return done
	})
	h.mu.Lock()
	keptStats := h.inGameHeroStats
	h.mu.Unlock()
	if keptStats == nil || keptStats.All[1068].Games == 0 {
		t.Fatalf("expected stats preserved after names failure cap, got %+v", keptStats)
	}
	if exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted"); len(exhausted) != 1 || exhausted[0]["stage"] != mayhemInGameWarmStageNames {
		t.Fatalf("expected single names exhausted diagnostic, got %+v", exhausted)
	}
}

type t21FakeClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

func newT21FakeClock(start time.Time) *t21FakeClock {
	return &t21FakeClock{now: start}
}

func (c *t21FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *t21FakeClock) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

func (c *t21FakeClock) Waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

func t21SetARAMKitRetry(c *aramkitClient, path string, until time.Time) {
	c.mu.Lock()
	c.retry[path] = until
	c.mu.Unlock()
}

// TestT21InGameWarmDeadlineBackoffDoesNotConsumeAttemptsAndRecovers 验证修复 1（恢复路径）：
// 阶段超时已放宽；非 Canceled 的 DeadlineExceeded 触发 ARAMKit 2 分钟冷却后，
// 冷却期拦截不计入重试额度且等待至冷却结束，冷却结束后再次真正请求上游成功并推帧。
func TestT21InGameWarmDeadlineBackoffDoesNotConsumeAttemptsAndRecovers(t *testing.T) {
	if mayhemInGameWarmStatsTimeout < 25*time.Second || mayhemInGameWarmNamesTimeout < 20*time.Second || mayhemInGameWarmStylesTimeout < 30*time.Second {
		t.Fatalf("stage warmup timeouts too small for large file and dual-host fallback: stats=%v names=%v styles=%v",
			mayhemInGameWarmStatsTimeout, mayhemInGameWarmNamesTimeout, mayhemInGameWarmStylesTimeout)
	}

	t.Run("StylesDeadlineBackoffRecovers", func(t *testing.T) {
		clock := newT21FakeClock(time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		p := t21WarmupProvider(t)
		p.aramkitClient().now = clock.Now
		fixtureTransport := p.client.Transport

		var styleCNCalls atomic.Int32
		p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") {
				if req.URL.Host == aramkitDataCN {
					if styleCNCalls.Add(1) == 1 {
						return nil, context.DeadlineExceeded
					}
				} else if styleCNCalls.Load() == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return fixtureTransport.RoundTrip(req)
		})

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		h.mu.Lock()
		h.inGameWarmNow = clock.Now
		h.inGameWarmWait = clock.Wait
		h.mu.Unlock()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
		full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
			return msg.StatsReady && msg.StylesReady && msg.Cards[0].StyleFit != nil && msg.Cards[0].Recommended
		})
		if full.Cards[0].Name == "" {
			t.Fatalf("expected augment name in recovered frame: %+v", full)
		}

		// 必须真正请求 2 次（第 1 次超时触发冷却，冷却结束后第 2 次成功）。
		if got := styleCNCalls.Load(); got != 2 {
			t.Fatalf("real upstream styles requests = %d, want 2", got)
		}

		waits := clock.Waits()
		hasCooldownWait := false
		for _, w := range waits {
			if w >= aramkitRetryBackoffDuration-2*time.Second {
				hasCooldownWait = true
				break
			}
		}
		if !hasCooldownWait {
			t.Fatalf("expected cooldown wait covering ARAMKit 2m backoff, got waits=%v", waits)
		}

		retries := r175Events(t, a, "mayhem_ingame_hero_warm_retry")
		backoffLogged := false
		for _, ev := range retries {
			if ev["reason"] == "backoff" {
				backoffLogged = true
				if ev["attempt"] != float64(1) {
					t.Fatalf("backoff hit consumed attempt quota: %+v", ev)
				}
			}
		}
		if !backoffLogged {
			t.Fatalf("expected backoff retry diagnostic, got %+v", retries)
		}
		if exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted"); len(exhausted) != 0 {
			t.Fatalf("recovered warmup must not log exhausted: %+v", exhausted)
		}
		h.mu.Lock()
		remainingAttempts := h.inGameWarmAttempts[145]
		cached := h.inGameHeroCache[145]
		h.mu.Unlock()
		if remainingAttempts != 0 || cached == nil || !cached.isComplete() {
			t.Fatalf("expected attempts cleared and complete hero cached, got attempts=%d cached=%+v", remainingAttempts, cached)
		}
	})

	t.Run("ColdStartVersionsDeadlineBackoffRecovers", func(t *testing.T) {
		clock := newT21FakeClock(time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		p := t21WarmupProvider(t)
		p.aramkitClient().now = clock.Now
		fixtureTransport := p.client.Transport

		var versionCNCalls atomic.Int32
		p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/data/versions.json" {
				if req.URL.Host == aramkitDataCN {
					if versionCNCalls.Add(1) == 1 {
						return nil, context.DeadlineExceeded
					}
				} else if versionCNCalls.Load() == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return fixtureTransport.RoundTrip(req)
		})

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		h.mu.Lock()
		h.inGameWarmNow = clock.Now
		h.inGameWarmWait = clock.Wait
		h.mu.Unlock()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
		full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
			return msg.StatsReady && msg.StylesReady && msg.Cards[0].StyleFit != nil && msg.Cards[0].Recommended
		})
		if full.Cards[0].Name == "" {
			t.Fatalf("expected recovered cold-start frame with name: %+v", full)
		}
		if got := versionCNCalls.Load(); got != 2 {
			t.Fatalf("real upstream versions requests = %d, want 2", got)
		}
		if exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted"); len(exhausted) != 0 {
			t.Fatalf("cold-start recovery must not log exhausted: %+v", exhausted)
		}
	})
}

// TestT21InGameWarmDeadlineBackoffExhaustsAtCapWithSingleLog 验证修复 1（上限路径）：
// 上游持续返回 DeadlineExceeded 并反复进入 2 分钟冷却时，冷却拦截不扣额度，
// 真实失败满上限后停止、保留已有统计并只记一条 exhausted 诊断；异常持续冷却也不会退化为无界重试。
func TestT21InGameWarmDeadlineBackoffExhaustsAtCapWithSingleLog(t *testing.T) {
	t.Run("RepeatedDeadlineStopsAtCap", func(t *testing.T) {
		clock := newT21FakeClock(time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		p := t21WarmupProvider(t)
		p.aramkitClient().now = clock.Now
		fixtureTransport := p.client.Transport

		var styleCNCalls atomic.Int32
		p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/145-single-augments.json") {
				if req.URL.Host == aramkitDataCN {
					styleCNCalls.Add(1)
				}
				return nil, context.DeadlineExceeded
			}
			return fixtureTransport.RoundTrip(req)
		})

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		h.mu.Lock()
		h.inGameWarmNow = clock.Now
		h.inGameWarmWait = clock.Wait
		h.mu.Unlock()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
		r325T11WaitCondition(t, 4*time.Second, "deadline-backed warmup stops at attempt cap", func() bool {
			h.mu.Lock()
			done := h.inGameWarmDone == nil && h.inGameWarmAttempts[145] >= mayhemInGameWarmMaxAttempts
			h.mu.Unlock()
			return done
		})

		if got := int(styleCNCalls.Load()); got != mayhemInGameWarmMaxAttempts {
			t.Fatalf("real upstream styles attempts = %d, want %d", got, mayhemInGameWarmMaxAttempts)
		}

		// 同局再来一帧不应重启已耗尽的预热，也不应追加 exhausted 日志。
		next := t21InGameUpdate(3086)
		next.State.Round = 3
		a.HandleMayhemRecognizerInGameState(next)
		h.mu.Lock()
		warmRunning := h.inGameWarmDone != nil
		keptStats := h.inGameHeroStats
		h.mu.Unlock()
		if warmRunning || keptStats == nil || keptStats.All[3086].Games == 0 {
			t.Fatalf("expected exhausted warmup stopped and stats preserved, running=%v stats=%+v", warmRunning, keptStats)
		}

		exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted")
		if len(exhausted) != 1 || exhausted[0]["stage"] != mayhemInGameWarmStageStyles || exhausted[0]["reason"] != "timeout" {
			t.Fatalf("expected exactly 1 timeout exhausted diagnostic for styles, got %+v", exhausted)
		}
		if got := int(styleCNCalls.Load()); got != mayhemInGameWarmMaxAttempts {
			t.Fatalf("subsequent frame triggered extra upstream requests: %d", got)
		}
	})

	t.Run("PerpetualBackoffBounded", func(t *testing.T) {
		clock := newT21FakeClock(time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		p := t21WarmupProvider(t)
		c := p.aramkitClient()
		c.now = clock.Now

		var versions aramkitVersions
		r325Fixture(t, "versions", &versions)
		v, err := selectARAMKitVersion(versions)
		if err != nil {
			t.Fatal(err)
		}
		singlePath := v.DataPath + "/stats/all/champion-details/145-single-augments.json"
		t21SetARAMKitRetry(c, singlePath, clock.Now().Add(aramkitRetryBackoffDuration))

		a := r175App(t)
		a.champions = p
		a.SetMayhemInGameOverlayEmit(true)
		h := a.mayhemOverlayHub()
		h.mu.Lock()
		h.inGameWarmNow = clock.Now
		// 模拟外部不断延长冷却截止时间，验证不会演变为无界循环。
		h.inGameWarmWait = func(ctx context.Context, d time.Duration) error {
			if err := clock.Wait(ctx, d); err != nil {
				return err
			}
			t21SetARAMKitRetry(c, singlePath, clock.Now().Add(aramkitRetryBackoffDuration))
			return nil
		}
		h.mu.Unlock()
		sub, _, _, _, _ := h.subscribe()
		defer h.unsubscribe(sub)

		a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
		r325T11WaitCondition(t, 4*time.Second, "perpetual backoff warmup stops at guard cap", func() bool {
			h.mu.Lock()
			done := h.inGameWarmDone == nil && h.inGameWarmAttempts[145] >= mayhemInGameWarmMaxAttempts
			h.mu.Unlock()
			return done
		})

		exhausted := r175Events(t, a, "mayhem_ingame_hero_warm_exhausted")
		if len(exhausted) != 1 || exhausted[0]["reason"] != "backoff" {
			t.Fatalf("expected single backoff exhausted diagnostic, got %+v", exhausted)
		}
		if got := len(clock.Waits()); got != mayhemInGameWarmMaxBackoffWaits-1 {
			t.Fatalf("backoff waits = %d, want %d", got, mayhemInGameWarmMaxBackoffWaits-1)
		}
	})
}

// TestT21InGamePartialStatsWithoutSubscribersWarmsAfterSubscribe 验证修复 2：
// 无订阅者时内存命中不完整英雄数据写入 inGameHeroStats 后跳过预热；
// 订阅建立并收到下一帧时，partial 分支幂等补触发预热，最终补齐新版本名称与流派并推帧。
func TestT21InGamePartialStatsWithoutSubscribersWarmsAfterSubscribe(t *testing.T) {
	const newAugmentID int64 = 990002
	const newAugmentName = "零订阅恢复海克斯"
	if bundledMayhemAugmentNames()[newAugmentID] != "" {
		t.Fatalf("test assumption violated: %d already exists in bundled names", newAugmentID)
	}

	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}
	var detail aramkitRawDetail
	r325Fixture(t, "champion-145", &detail)
	augStats := []aramkitStat{
		{ID: 3086, Rank: 1, Tier: "OP", SampleCount: 1200, WinRate: 0.62, PickRate: 0.12},
		{ID: int(newAugmentID), Rank: 2, Tier: "S", SampleCount: 1000, WinRate: 0.58, PickRate: 0.09},
	}
	detail.Augments = aramkitTable{
		All: augStats,
		Stages: map[string][]aramkitStat{
			"2": augStats,
			"3": augStats,
		},
	}
	detailRaw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var augments map[string]aramkitResource
	r325Fixture(t, "augment-resources", &augments)
	augments["990002"] = aramkitResource{Name: newAugmentName}
	augRaw, err := json.Marshal(augments)
	if err != nil {
		t.Fatal(err)
	}

	p, _, _ := newR325ARAMKitProvider(t, map[string][]byte{
		"/" + v.DataPath + "/stats/all/champion-details/145.json": detailRaw,
		"/" + v.ResourcePath + "/zh-CN/resources/augments.json":   augRaw,
	})
	fixtureTransport := p.client.Transport
	var namesCalls, stylesCalls atomic.Int32
	p.client.Transport = r307Transport(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/zh-CN/resources/augments.json"):
			namesCalls.Add(1)
		case strings.HasSuffix(req.URL.Path, "/145-single-augments.json"):
			stylesCalls.Add(1)
		}
		return fixtureTransport.RoundTrip(req)
	})

	// 仅在内存预置版本与单英雄详情（不含 augments.json 与 single-augments.json），构造不完整内存命中。
	c := p.aramkitClient()
	c.mu.Lock()
	c.versions.Payload = versions
	c.checked = time.Now()
	c.memory[v.DataPath+"/stats/all/champion-details/145.json"] = detailRaw
	c.mu.Unlock()

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()

	update := MayhemInGameStateUpdate{
		ChampionID: 145,
		Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		State: MayhemRecognizerStateEvent{
			Visible:   true,
			Round:     2,
			CardCount: 2,
			GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3086},
				{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: newAugmentID},
			},
		},
	}

	// 1. 零订阅者时来第一帧：写入不完整的 inGameHeroStats，但跳过预热且不发上游请求。
	a.HandleMayhemRecognizerInGameState(update)
	h.mu.Lock()
	partial := h.inGameHeroStats
	warmStartedBeforeSub := h.inGameWarmCancel != nil
	h.mu.Unlock()
	if partial == nil || partial.ChampionID != 145 || !partial.namesPending || partial.Styles != nil {
		t.Fatalf("expected incomplete partial hero stats saved before subscribe, got %+v", partial)
	}
	if warmStartedBeforeSub || namesCalls.Load() != 0 || stylesCalls.Load() != 0 {
		t.Fatalf("warmup must not run with zero subscribers: warm=%v names=%d styles=%d", warmStartedBeforeSub, namesCalls.Load(), stylesCalls.Load())
	}

	// 2. 订阅建立后再来一帧：partial 分支应补触发预热，并最终推出名称与流派。
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)
	update.State.Round = 3
	a.HandleMayhemRecognizerInGameState(update)

	full := t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && msg.StylesReady &&
			len(msg.Cards) >= 2 &&
			msg.Cards[0].StyleFit != nil &&
			msg.Cards[1].Name == newAugmentName
	})
	if full.Round != 3 || !full.Cards[0].Recommended {
		t.Fatalf("expected complete round 3 frame with recommendation, name and style fit, got %+v", full)
	}
	if namesCalls.Load() == 0 || stylesCalls.Load() == 0 {
		t.Fatalf("expected warmup to fetch names and styles after subscribe, got names=%d styles=%d", namesCalls.Load(), stylesCalls.Load())
	}
	h.mu.Lock()
	cached := h.inGameHeroCache[145]
	h.mu.Unlock()
	if cached == nil || !cached.isComplete() {
		t.Fatalf("expected complete hero cached after recovery warmup, got %+v", cached)
	}
}

// TestT21InGameWarmAttemptsRespectsCacheLimit 验证修复 3：
// inGameWarmAttempts 受 mayhemInGameHeroCacheLimit 容量保护，已有英雄更新不重置，超限时重置避免无界增长。
func TestT21InGameWarmAttemptsRespectsCacheLimit(t *testing.T) {
	a := r175App(t)
	h := a.mayhemOverlayHub()

	h.mu.Lock()
	defer h.mu.Unlock()

	for i := 1; i <= mayhemInGameHeroCacheLimit; i++ {
		if got := h.incrementInGameWarmAttemptLocked(i); got != 1 {
			t.Fatalf("champion %d initial attempts = %d, want 1", i, got)
		}
	}
	if len(h.inGameWarmAttempts) != mayhemInGameHeroCacheLimit {
		t.Fatalf("attempts map size = %d, want %d", len(h.inGameWarmAttempts), mayhemInGameHeroCacheLimit)
	}

	// 达到上限时更新已存在英雄不应清空计数表。
	if got := h.incrementInGameWarmAttemptLocked(1); got != 2 {
		t.Fatalf("existing champion 1 attempts = %d, want 2", got)
	}
	if len(h.inGameWarmAttempts) != mayhemInGameHeroCacheLimit || h.inGameWarmAttempts[mayhemInGameHeroCacheLimit] != 1 {
		t.Fatalf("updating existing entry unexpectedly evicted map: %+v", h.inGameWarmAttempts)
	}

	// 写入超过上限的新英雄时重置 map，保持容量严格有界。
	overflowID := mayhemInGameHeroCacheLimit + 1
	if got := h.incrementInGameWarmAttemptLocked(overflowID); got != 1 {
		t.Fatalf("overflow champion %d attempts = %d, want 1", overflowID, got)
	}
	if len(h.inGameWarmAttempts) != 1 || h.inGameWarmAttempts[overflowID] != 1 {
		t.Fatalf("expected attempts map reset on overflow, got %+v", h.inGameWarmAttempts)
	}

	for id := 100; id < 100+mayhemInGameHeroCacheLimit*4; id++ {
		h.incrementInGameWarmAttemptLocked(id)
		if len(h.inGameWarmAttempts) > mayhemInGameHeroCacheLimit {
			t.Fatalf("attempts map exceeded limit %d: len=%d", mayhemInGameHeroCacheLimit, len(h.inGameWarmAttempts))
		}
	}
}
