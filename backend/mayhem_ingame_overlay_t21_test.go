package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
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
			CardCount: 3,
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
	detail.Augments = aramkitTable{
		All: []aramkitStat{{ID: 3086, Rank: 1, SampleCount: 1000, WinRate: 0.61, PickRate: 0.1}},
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
	if !errors.Is(err, context.Canceled) || hero != nil {
		t.Fatalf("wanted list load error and no complete hero, got hero=%+v, err=%v", hero, err)
	}
	if stats := publishedStats.Load(); stats == nil || stats.Styles != nil || stats.All[3086].Games == 0 {
		t.Fatalf("available stats were not delivered: %+v", stats)
	}

	hero, err = loadMayhemInGameHeroDataFromProvider(context.Background(), p, 145, nil)
	if err != nil || hero == nil || len(hero.Styles) == 0 || hero.AugmentNames[3086] == "" {
		t.Fatalf("retry did not load names and styles: hero=%+v, err=%v", hero, err)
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
	var diskReady atomic.Bool
	c := p.aramkitClient()
	c.readFile = func(name string) ([]byte, error) {
		if diskReady.Load() && strings.HasSuffix(name, "/145-single-augments.json") {
			close(retrying)
			<-releaseRetry
			return diskStyle, nil
		}
		return os.ReadFile(name)
	}

	a := r175App(t)
	a.champions = p
	a.SetMayhemInGameOverlayEmit(true)
	h := a.mayhemOverlayHub()
	sub, _, _, _, _ := h.subscribe()
	defer h.unsubscribe(sub)
	release := sync.OnceFunc(func() { close(releaseRetry) })
	defer release()

	a.HandleMayhemRecognizerInGameState(t21InGameUpdate(3086))
	t21WaitOverlayFrame(t, sub, func(msg MayhemOverlayInGameMessage) bool {
		return msg.StatsReady && !msg.StylesReady && msg.Cards[0].Recommended
	})
	select {
	case <-styleDeadline:
	case <-time.After(7 * time.Second):
		t.Fatal("styles request was not bounded by the warmup deadline")
	}
	diskReady.Store(true)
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
	nextDetail.Augments = aramkitTable{
		All: []aramkitStat{{ID: 3086, Rank: 1, SampleCount: 1000, WinRate: 0.71, PickRate: 0.1}},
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
