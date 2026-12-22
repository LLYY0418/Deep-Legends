package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestR331T15ParticipantSkillOrderFromTimeline(t *testing.T) {
	frames := []timelineFrame{
		{Events: []timelineEvent{
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 120_000, SkillSlot: 2, LevelUpType: "NORMAL"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 60_000, SkillSlot: 1, LevelUpType: "NORMAL"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 180_000, SkillSlot: 3, LevelUpType: "NORMAL"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 240_000, SkillSlot: 1, LevelUpType: "EVOLVE"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 360_000, SkillSlot: 4, LevelUpType: "NORMAL"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 2, Timestamp: 70_000, SkillSlot: 3, LevelUpType: "NORMAL"},
		}},
	}
	got := participantSkillOrder(frames, 1)
	want := []string{"Q", "W", "E", "R"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("skillOrder = %v, want %v", got, want)
	}

	// 含非法槽位时整条加点视为不可信并留空。
	invalidFrames := []timelineFrame{
		{Events: []timelineEvent{
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 60_000, SkillSlot: 1, LevelUpType: "NORMAL"},
			{Type: "SKILL_LEVEL_UP", ParticipantID: 1, Timestamp: 120_000, SkillSlot: 5, LevelUpType: "NORMAL"},
		}},
	}
	if order := participantSkillOrder(invalidFrames, 1); order != nil {
		t.Fatalf("invalid slot should return nil, got %v", order)
	}

	// 超过 18 级事件时最多保留 18 条。
	manyEvents := make([]timelineEvent, 0, 20)
	for i := 0; i < 20; i++ {
		manyEvents = append(manyEvents, timelineEvent{
			Type:          "SKILL_LEVEL_UP",
			ParticipantID: 1,
			Timestamp:     int64((i + 1) * 60_000),
			SkillSlot:     (i % 4) + 1,
			LevelUpType:   "NORMAL",
		})
	}
	if order := participantSkillOrder([]timelineFrame{{Events: manyEvents}}, 1); len(order) != 18 {
		t.Fatalf("skillOrder len = %d, want 18", len(order))
	}

	// 无加点事件时返回 nil。
	if order := participantSkillOrder([]timelineFrame{}, 1); order != nil {
		t.Fatalf("empty frames should return nil, got %v", order)
	}
}

func TestR331T15SpecialistStartersReturnSkillOrderWithoutExtraRequests(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	var timelineCalls atomic.Int32
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/timeline") {
			t.Fatalf("unexpected non-timeline request: %s", r.URL.Path)
		}
		timelineCalls.Add(1)
		switch {
		case strings.Contains(r.URL.Path, "KR_101"):
			body := `{"info":{"frames":[{"events":[` +
				`{"type":"ITEM_PURCHASED","participantId":1,"itemId":1055,"timestamp":15000},` +
				`{"type":"ITEM_PURCHASED","participantId":1,"itemId":2003,"timestamp":16000},` +
				`{"type":"ITEM_PURCHASED","participantId":1,"itemId":3006,"timestamp":180000},` +
				`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":1,"levelUpType":"NORMAL","timestamp":30000},` +
				`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":2,"levelUpType":"EVOLVE","timestamp":95000},` +
				`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":3,"levelUpType":"NORMAL","timestamp":120000},` +
				`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":2,"levelUpType":"NORMAL","timestamp":180000},` +
				`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":4,"levelUpType":"NORMAL","timestamp":360000}` +
				`]}]}}`
			return updateResponse(200, []byte(body)), nil
		case strings.Contains(r.URL.Path, "KR_102"):
			body := `{"info":{"frames":[{"events":[` +
				`{"type":"ITEM_PURCHASED","participantId":2,"itemId":1056,"timestamp":12000}` +
				`]}]}}`
			return updateResponse(200, []byte(body)), nil
		default:
			return updateResponse(404, nil), nil
		}
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	// 等待后台缓存写盘收尾，避免 t.TempDir() 清理时因并发写文件偶发失败。
	t.Cleanup(func() {
		r333WaitPrefetches(t, p)
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	cachedRows := []gameplayRecommendationRune{
		{Key: "spec-101", PlayedAt: 1700000001000, runeMatchID: "KR_101", runeParticipantID: 1},
		{Key: "spec-102", PlayedAt: 1700000002000, runeMatchID: "KR_102", runeParticipantID: 2},
	}
	p.specialistMu.Lock()
	p.specialistCache[specialistRuneKey(64, "mid")] = specialistRuneCacheEntry{runes: cachedRows}
	p.specialistMu.Unlock()

	a := &app{riot: p}
	reqBody, _ := json.Marshal(runeStarterRequest{
		Source:     "specialist",
		ChampionID: 64,
		Position:   "mid",
		Rows: []runeStarterRowRequest{
			{Key: "spec-101", PlayedAt: 1700000001000},
			{Key: "spec-102", PlayedAt: 1700000002000},
		},
	})
	rec := httptest.NewRecorder()
	a.handleGameplayRuneStarters(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if timelineCalls.Load() != 2 {
		t.Fatalf("timelineCalls = %d, want 2", timelineCalls.Load())
	}

	var parsed struct {
		Starters []map[string]any `json:"starters"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Starters) != 2 {
		t.Fatalf("starters len = %d", len(parsed.Starters))
	}
	if _, hasSkillOrder := parsed.Starters[1]["skillOrder"]; hasSkillOrder {
		t.Fatalf("row without skillOrder should omit skillOrder field: %s", rec.Body.String())
	}

	var typed struct {
		Starters []runeStarterRow `json:"starters"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &typed); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(typed.Starters[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("starterItemIds = %v", typed.Starters[0].StarterItemIDs)
	}
	if !reflect.DeepEqual(typed.Starters[0].SkillOrder, []string{"Q", "E", "W", "R"}) {
		t.Fatalf("skillOrder = %v", typed.Starters[0].SkillOrder)
	}

	// 第二次请求命中缓存，不再增加时间线请求。
	rec2 := httptest.NewRecorder()
	a.handleGameplayRuneStarters(rec2, httptest.NewRequest(http.MethodPost, "/api/gameplay/rune-starters", strings.NewReader(string(reqBody))))
	if rec2.Code != http.StatusOK || timelineCalls.Load() != 2 {
		t.Fatalf("second request should hit cache: code=%d calls=%d", rec2.Code, timelineCalls.Load())
	}

	// attachReadySpecialistStarters 命中 v2 缓存时一并附带出门装与技能加点。
	attached := cloneSpecialistRunes(cachedRows)
	p.attachReadySpecialistStarters(attached)
	if !reflect.DeepEqual(attached[0].StarterItemIDs, []int64{1055, 2003}) {
		t.Fatalf("attached starters = %v", attached[0].StarterItemIDs)
	}
	if attached[0].Build == nil || !reflect.DeepEqual(attached[0].Build.SkillOrder, []string{"Q", "E", "W", "R"}) {
		t.Fatalf("attached skillOrder = %#v", attached[0].Build)
	}
	if attached[1].Build != nil {
		t.Fatalf("row without skillOrder should not attach empty build: %#v", attached[1].Build)
	}
}

func TestR331T15LegacyStarterCacheUpgradesToIncludeSkillOrder(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "fixture-riot-key")
	store := trackTestStore(t, &localStore{root: t.TempDir()})

	// 预先写入旧版 v1 缓存（仅含出门装，无技能加点）。
	legacyCache := newPublicBinaryCache(store, "rune-starters", riotMatchCacheMax, 128<<20)
	legacyPayload, _ := json.Marshal(map[int64][]int64{1: {1055}})
	if _, err := legacyCache.loadWithStatus(context.Background(), "rune-starters-v1|KR_99", 365*24*time.Hour, 0, true, func(context.Context) ([]byte, error) {
		return legacyPayload, nil
	}); err != nil {
		t.Fatal(err)
	}
	r274Flush(t, legacyCache)

	var timelineCalls atomic.Int32
	p := specialistTestProvider(gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		timelineCalls.Add(1)
		body := `{"info":{"frames":[{"events":[` +
			`{"type":"ITEM_PURCHASED","participantId":1,"itemId":1055,"timestamp":12000},` +
			`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":1,"levelUpType":"NORMAL","timestamp":25000},` +
			`{"type":"SKILL_LEVEL_UP","participantId":1,"skillSlot":2,"levelUpType":"NORMAL","timestamp":120000}` +
			`]}]}}`
		return updateResponse(200, []byte(body)), nil
	}))
	p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	// 等待后台缓存写盘收尾，避免 t.TempDir() 清理时因并发写文件偶发失败。
	t.Cleanup(func() {
		r333WaitPrefetches(t, p)
		p.specialistMu.Lock()
		sc := p.starterCache
		p.specialistMu.Unlock()
		if sc != nil {
			r274Flush(t, sc)
		}
		r274Flush(t, p.champions.cache)
	})

	entry, err := p.specialistMatchTimeline(context.Background(), "KR_99", 1)
	if err != nil {
		t.Fatal(err)
	}
	if timelineCalls.Load() != 1 {
		t.Fatalf("legacy v1 cache should trigger one refetch, calls=%d", timelineCalls.Load())
	}
	if !reflect.DeepEqual(entry.StarterItemIDs, []int64{1055}) || !reflect.DeepEqual(entry.SkillOrder, []string{"Q", "W"}) {
		t.Fatalf("unexpected upgraded entry: %#v", entry)
	}

	// 落盘后使用全新 provider 读取，直接命中 v2 缓存，不再重复请求。
	r274Flush(t, p.starterCache)
	reloaded := newRiotProvider(p.champions)
	entry2, err := reloaded.specialistMatchTimeline(context.Background(), "KR_99", 1)
	if err != nil {
		t.Fatal(err)
	}
	if timelineCalls.Load() != 1 {
		t.Fatalf("upgraded v2 cache should not refetch, calls=%d", timelineCalls.Load())
	}
	if !reflect.DeepEqual(entry2.SkillOrder, []string{"Q", "W"}) {
		t.Fatalf("reloaded skillOrder = %v", entry2.SkillOrder)
	}
}

func TestR331T15AnnouncementWithdrawnAndEmptyList(t *testing.T) {
	// 1. 内嵌公告已移除 cn-history-evening-20261014 且解码为非 nil 空切片。
	bundled, err := decodeAnnouncements(bundledAnnouncements)
	if err != nil {
		t.Fatal(err)
	}
	if bundled == nil {
		t.Fatal("decodeAnnouncements returned nil slice for empty array")
	}
	for _, n := range bundled {
		if n.ID == "cn-history-evening-20261014" {
			t.Fatal("withdrawn notice still present in bundled announcements.json")
		}
	}
	if merged := mergeAnnouncements(nil, nil); merged == nil || len(merged) != 0 {
		t.Fatalf("mergeAnnouncements(nil, nil) = %#v, want non-nil empty slice", merged)
	}

	// 2. 模拟旧版本地缓存残留已撤回公告，且远程拉取失败时，仍不展示该公告并返回 []。
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	staleCache := []byte(`[{"id":"cn-history-evening-20261014","revision":"1","popup":true,"title":"国服晚间战绩查询不稳定说明","summary":"旧摘要","content":"旧正文","images":[],"publishedAt":"2026-10-14T00:00:00+08:00","updatedAt":"2026-10-19T00:00:00+08:00"}]`)
	if err := writeLocalStoreFile(store, "announcements.json", staleCache); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: store}
	state := a.announcementState()
	if len(state.notices) != 0 {
		t.Fatalf("withdrawn cached notice should be filtered out: %#v", state.notices)
	}
	// 阻止 handleAnnouncements 启动后台网络请求。
	state.mu.Lock()
	state.at = time.Now()
	state.mu.Unlock()

	rec := httptest.NewRecorder()
	a.handleAnnouncements(rec, httptest.NewRequest(http.MethodGet, "/api/announcements", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"announcements":[]`) || strings.Contains(body, `"announcements":null`) {
		t.Fatalf("announcements must serialize as [], got: %s", body)
	}

	// 3. 已撤回过滤不影响其他有效公告。
	mixed := []announcement{
		{ID: "cn-history-evening-20261014", Revision: "1", Title: "已撤回", Content: "x", PublishedAt: "2026-10-14T00:00:00+08:00", UpdatedAt: "2026-10-19T00:00:00+08:00"},
		{ID: "active-notice-20261220", Revision: "1", Title: "有效公告", Content: "y", PublishedAt: "2026-12-20T00:00:00+08:00", UpdatedAt: "2026-12-20T00:00:00+08:00"},
	}
	got := mergeAnnouncements(nil, mixed)
	if len(got) != 1 || got[0].ID != "active-notice-20261220" {
		t.Fatalf("mergeAnnouncements should keep active notices only: %#v", got)
	}
}
