package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func r328T45Provider() *championProvider {
	p := proTestProvider()
	p.championMeta[145] = championMetadata{ID: 145, Key: "Kaisa", Slug: "kaisa", NameZH: "卡莎"}
	p.championMeta[70] = championMetadata{ID: 70, Key: "Anivia", Slug: "anivia", NameZH: "艾尼维亚"}
	p.championIDs["kaisa"] = 145
	p.championIDs["anivia"] = 70
	return p
}

// TestR328T45OPGGPreviousPersistsAcrossRestart 验证上一赛段边界会落盘到 pro-runes-v1/，
// 进程重启后（含 30 分钟后赛段头刷新但赛段未变化时）无需重扫历史翻页，赛段真正变化时自动失效重算。
func TestR328T45OPGGPreviousPersistsAcrossRestart(t *testing.T) {
	base := proOPGGFixture(t)[0]
	build := func(id, serie, day string, championID int) proOPGGBuild {
		return proSegmentBuild(base, id, serie, day+"T12:00:00Z", championID)
	}
	worlds := []proOPGGBuild{
		build("11", "741", "2026-11-14", 103),
		build("12", "741", "2026-10-15", 103),
		build("13", "600", "2025-11-09", 103),
	}
	lpl := []proOPGGBuild{
		build("21", "736", "2026-09-19", 69),
		build("22", "736", "2026-09-18", 70),
	}
	lck := []proOPGGBuild{
		build("31", "716", "2026-09-13", 69),
		build("32", "716", "2026-09-12", 70),
	}
	ewc := []proOPGGBuild{build("51", "732", "2026-07-19", 103)}
	feed := map[string][]proOPGGBuild{"96": worlds, "98": lpl, "99": lck, "166": ewc}

	store := trackTestStore(t, &localStore{root: t.TempDir()})
	var mu sync.Mutex
	var requests []proSegmentRequest
	var failHead string
	transport := proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)

	now := proSegmentTime("2026-12-13T07:00:00Z")
	p1 := newProRuneProvider(r328T45Provider(), store, nil)
	p1.now = func() time.Time { return now }
	p1.provider.client = &http.Client{Transport: transport}

	// 1. 首次查询冷门英雄 69（Worlds 0 场），触发 previousOPGGPeriod 扫描并写入磁盘缓存。
	res1, err := p1.opggRecommend(t.Context(), 69, "mid", false)
	if err != nil || len(res1.Pros) != 2 {
		t.Fatalf("first fallback failed: pros=%d err=%v reason=%s", len(res1.Pros), err, res1.Reason)
	}
	countHistoryWalks := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, req := range requests {
			if req.ChampionID == "" && req.Limit == proOPGGPageSize {
				n++
			}
		}
		return n
	}
	if walks := countHistoryWalks(); walks == 0 {
		t.Fatal("expected initial previousOPGGPeriod to walk Worlds history")
	}

	// 核实磁盘上已落盘 opgg-previous-<key>.json。
	matches, err := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-previous-*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 opgg-previous disk file, got %v (err=%v)", matches, err)
	}

	// 2. 模拟进程重启（TTL 内），换另一个冷门英雄 70，验证 0 次历史翻页直接复用磁盘上一赛段。
	walksBeforeRestart := countHistoryWalks()
	p2 := newProRuneProvider(r328T45Provider(), store, nil)
	p2.now = func() time.Time { return now.Add(time.Minute) }
	p2.provider.client = &http.Client{Transport: transport}
	res2, err := p2.opggRecommend(t.Context(), 70, "mid", false)
	if err != nil || len(res2.Pros) != 2 {
		t.Fatalf("restarted fallback failed: pros=%d err=%v reason=%s", len(res2.Pros), err, res2.Reason)
	}
	if gotWalks := countHistoryWalks(); gotWalks != walksBeforeRestart {
		t.Fatalf("restart re-walked history: before=%d after=%d", walksBeforeRestart, gotWalks)
	}

	// 3. 超过 30 分钟重启刷新 opggHeads，但赛段头未变化时仍应命中磁盘缓存，避免隔夜重扫。
	p3 := newProRuneProvider(r328T45Provider(), store, nil)
	p3.now = func() time.Time { return now.Add(proOPGGSegmentTTL + time.Minute) }
	p3.provider.client = &http.Client{Transport: transport}
	res3, err := p3.opggRecommend(t.Context(), 70, "mid", true)
	if err != nil || len(res3.Pros) != 2 {
		t.Fatalf("restarted after TTL failed: pros=%d err=%v", len(res3.Pros), err)
	}
	if gotWalks := countHistoryWalks(); gotWalks != walksBeforeRestart {
		t.Fatalf("unchanged heads after TTL re-walked history: before=%d after=%d", walksBeforeRestart, gotWalks)
	}

	// 4. 赛段头发生变化（新国际赛开打）后，旧磁盘缓存不应误命中，应重新扫描新边界。
	feed["96"] = append([]proOPGGBuild{build("15", "850", "2026-12-20", 103)}, worlds...)
	p4 := newProRuneProvider(r328T45Provider(), store, nil)
	p4.now = func() time.Time { return now.Add(2*proOPGGSegmentTTL + 8*24*time.Hour) }
	p4.provider.client = &http.Client{Transport: transport}
	if _, err := p4.opggRecommend(t.Context(), 69, "mid", false); err != nil {
		t.Fatalf("new segment lookup failed: %v", err)
	}
	if gotWalks := countHistoryWalks(); gotWalks <= walksBeforeRestart {
		t.Fatalf("changed segment reused stale opgg-previous cache: before=%d after=%d", walksBeforeRestart, gotWalks)
	}
}

// TestR328T45OPGGWalkBudgetStopsAndReturnsNoSampleOrPartial 验证翻页总耗时预算（假时钟与真实延迟注入），
// 覆盖历史回退超预算及时停止返回 no-sample 且不落盘、以及英雄构建翻页超预算返回已拿到结果。
func TestR328T45OPGGWalkBudgetStopsAndReturnsNoSampleOrPartial(t *testing.T) {
	base := proOPGGFixture(t)[0]

	t.Run("walkOPGGSeries fake clock stops within budget and returns no-sample without disk pollution", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		// 构造 10 页满页 Worlds 2026（共 1000 条）历史数据，每页假时钟推进 3 秒，模拟线上 21 秒慢翻页。
		startAt := proSegmentTime("2026-11-14T23:00:00Z")
		var walkPages atomic.Int32
		var officialCalls atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != esportsOPGGHost {
				officialCalls.Add(1)
				return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.ChampionID != "" {
				// 英雄 69 在 Worlds 2026 没有样本，触发回退上一赛段。
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					row := proSegmentBuild(base, "960000", "741", startAt.Format(time.RFC3339), 103)
					return proOPGGReply([]proOPGGBuild{row}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			// 历史翻页每页推进 3 秒，8 秒预算内最多只允许翻 3 页。
			walkPages.Add(1)
			advance(3 * time.Second)
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				idx := v.Page*proOPGGPageSize + i
				at := startAt.Add(-time.Duration(idx) * time.Minute)
				rows[i] = proSegmentBuild(base, strconv.Itoa(100000+idx), "741", at.Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}

		var diagMu sync.Mutex
		var events []map[string]any
		p.provider.diag = func(e map[string]any) {
			diagMu.Lock()
			events = append(events, e)
			diagMu.Unlock()
		}

		a := &app{proRunes: p}
		w := httptest.NewRecorder()
		a.handleGameplayProRunes(w, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=69&position=mid", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("unexpected status=%d body=%s", w.Code, w.Body.String())
		}
		var result proRuneResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Reason != "no-sample" || len(result.Pros) != 0 || !result.Stale || !result.ReadAt.IsZero() {
			t.Fatalf("expected stale zero-ReadAt no-sample on cold-start walk budget cap, got %+v", result)
		}
		if pages := walkPages.Load(); pages == 0 || pages > 3 {
			t.Fatalf("walk budget did not stop pagination early: pages=%d", pages)
		}
		if officialCalls.Load() != 0 {
			t.Fatalf("walk budget hit must not fall back to official source: calls=%d", officialCalls.Load())
		}
		if matches, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-previous-*.json")); len(matches) != 0 {
			t.Fatalf("truncated walk must not persist opgg-previous cache: %v", matches)
		}
		diagMu.Lock()
		defer diagMu.Unlock()
		if len(events) != 1 || events[0]["event"] != "pro_runes_resolved" || events[0]["walk_budget_exceeded"] != true || events[0]["reason"] != "no-sample" {
			t.Fatalf("unexpected diagnostic events: %+v", events)
		}
	})

	t.Run("walkOPGGSeries injected real delay cancels slow page at budget", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 80 * time.Millisecond
		startAt := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)

		var pages atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.ChampionID != "" {
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "1", "741", startAt.Format(time.RFC3339), 103)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			page := pages.Add(1)
			if page == 1 {
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					rows[i] = proSegmentBuild(base, strconv.Itoa(10+i), "741", startAt.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
				}
				return proOPGGReply(rows), nil
			}
			// 第二页故意阻塞直到预算上下文取消，验证不会拖满 25s。
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}

		t0 := time.Now()
		res, err := p.opggRecommend(t.Context(), 69, "mid", false)
		elapsed := time.Since(t0)
		if err != nil || res.Reason != "no-sample" {
			t.Fatalf("expected budget-capped no-sample, got res=%+v err=%v", res, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("slow walk was not cut off by budget: elapsed=%s", elapsed)
		}
	})

	t.Run("opggLeagueBuilds returns already fetched rows when pagination budget hits", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 8 * time.Second
		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		startAt := proSegmentTime("2026-11-14T23:00:00Z")
		var calls atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			clockMu.Lock()
			now = now.Add(9 * time.Second)
			clockMu.Unlock()
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				rows[i] = proSegmentBuild(base, strconv.Itoa(500+i), "741", startAt.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}

		scope := proRuneScope{proRuneLeague{"96", "Worlds", false}, "741", startAt}
		rows, budgetHit, err := p.opggLeagueBuilds(t.Context(), 103, scope, proRunePeriod{}, now)
		if err != nil {
			t.Fatalf("expected partial rows without error, got err=%v", err)
		}
		if !budgetHit {
			t.Fatalf("expected budgetHit=true when pagination stops at budget")
		}
		if calls.Load() != 1 || len(rows) != proOPGGPageSize {
			t.Fatalf("expected stop after page 0 with %d rows, got calls=%d rows=%d", proOPGGPageSize, calls.Load(), len(rows))
		}
	})
}

// TestR328T45ProRunesResolvedDiagnostic 验证 handleGameplayProRunes 在当前赛段、上一赛段回退与官方源回退下
// 都会产出一条完整且不含个人数据的 pro_runes_resolved 诊断事件。
func TestR328T45ProRunesResolvedDiagnostic(t *testing.T) {
	base := proOPGGFixture(t)[0]
	build := func(id, serie, day string, championID int) proOPGGBuild {
		return proSegmentBuild(base, id, serie, day+"T12:00:00Z", championID)
	}
	worlds := []proOPGGBuild{
		build("11", "741", "2026-11-08", 145),
		build("12", "741", "2026-10-15", 145),
	}
	lpl := []proOPGGBuild{build("21", "736", "2026-09-19", 69)}
	ewc := []proOPGGBuild{build("51", "732", "2026-07-19", 103)}
	feed := map[string][]proOPGGBuild{"96": worlds, "98": lpl, "166": ewc}

	store := trackTestStore(t, &localStore{root: t.TempDir()})
	p := newProRuneProvider(r328T45Provider(), store, nil)
	var clockMu sync.Mutex
	now := proSegmentTime("2026-12-13T07:00:00Z")
	p.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	var mu sync.Mutex
	var requests []proSegmentRequest
	var failHead string
	baseTransport := proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)
	failAll := false
	p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		clockMu.Lock()
		now = now.Add(25 * time.Millisecond)
		clockMu.Unlock()
		if failAll {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return baseTransport.RoundTrip(r)
	})}

	var diagMu sync.Mutex
	var events []map[string]any
	p.provider.diag = func(e map[string]any) {
		diagMu.Lock()
		events = append(events, e)
		diagMu.Unlock()
	}

	a := &app{proRunes: p}
	call := func(query string) proRuneResponse {
		t.Helper()
		w := httptest.NewRecorder()
		a.handleGameplayProRunes(w, httptest.NewRequest("GET", "/api/gameplay/pro-runes?"+query, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var res proRuneResponse
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. 当前赛段直接命中（Worlds 2026 虚空之女）。
	resCurrent := call("championId=145&position=bottom")
	if len(resCurrent.Pros) != 2 || resCurrent.Reason != "" {
		t.Fatalf("expected current segment hit, got %+v", resCurrent)
	}

	// 2. 冷门英雄回退上一赛段（LPL 736）。
	resFallback := call("championId=69&position=mid")
	if len(resFallback.Pros) != 1 || resFallback.Reason != "" {
		t.Fatalf("expected previous segment fallback hit, got %+v", resFallback)
	}

	// 3. OP.GG 整体失败后回退官方源。
	failAll = true
	p.preparing = true
	clockMu.Lock()
	now = now.Add(proOPGGSegmentTTL + time.Minute)
	clockMu.Unlock()
	_ = call("championId=103&position=mid&refresh=1")

	diagMu.Lock()
	defer diagMu.Unlock()
	var resolved []map[string]any
	for _, e := range events {
		if e["event"] == "pro_runes_resolved" {
			resolved = append(resolved, e)
		}
	}
	if len(resolved) != 3 {
		t.Fatalf("expected 3 pro_runes_resolved events, got %d: %+v", len(resolved), resolved)
	}
	if resolved[0]["source"] != "opgg" || resolved[0]["fell_back_previous"] != false || resolved[0]["segment"] != "Worlds:741" || resolved[0]["pros"] != 2 || resolved[0]["rows"] != 2 || resolved[0]["period_key"] == "" {
		t.Fatalf("unexpected current-segment diagnostic: %+v", resolved[0])
	}
	if d, ok := resolved[0]["duration_ms"].(int64); !ok || d <= 0 {
		t.Fatalf("expected positive duration_ms, got %#v", resolved[0]["duration_ms"])
	}
	if resolved[1]["source"] != "opgg" || resolved[1]["fell_back_previous"] != true || !strings.Contains(resolved[1]["segment"].(string), "LPL:736") || resolved[1]["pros"] != 1 {
		t.Fatalf("unexpected fallback-segment diagnostic: %+v", resolved[1])
	}
	if resolved[2]["source"] != "official" {
		t.Fatalf("expected official fallback source, got %+v", resolved[2])
	}

	// 核查所有诊断事件严禁包含任何个人账号/敏感信息字段。
	blob, _ := json.Marshal(resolved)
	text := strings.ToLower(string(blob))
	for _, forbidden := range []string{"puuid", "gamename", "tagline", "summonername", "accountid", "token", "cookie", "viper", "faker"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("diagnostic leaked sensitive/personal token %q: %s", forbidden, text)
		}
	}
}

// TestR328T45OPGGPreviousCorruptedDiskRecovery 验证损坏的 opgg-previous-*.json（非法 JSON、截断、未来 StateAt）
// 在重启后会被安全忽略、重新扫描恢复并覆盖写回合法磁盘缓存。
func TestR328T45OPGGPreviousCorruptedDiskRecovery(t *testing.T) {
	base := proOPGGFixture(t)[0]
	build := func(id, serie, day string, championID int) proOPGGBuild {
		return proSegmentBuild(base, id, serie, day+"T12:00:00Z", championID)
	}
	worlds := []proOPGGBuild{
		build("11", "741", "2026-11-14", 103),
		build("12", "741", "2026-10-15", 103),
		build("13", "600", "2025-11-09", 103),
	}
	lpl := []proOPGGBuild{
		build("21", "736", "2026-09-19", 69),
		build("22", "736", "2026-09-18", 70),
	}
	lck := []proOPGGBuild{
		build("31", "716", "2026-09-13", 69),
		build("32", "716", "2026-09-12", 70),
	}
	ewc := []proOPGGBuild{build("51", "732", "2026-07-19", 103)}
	feed := map[string][]proOPGGBuild{"96": worlds, "98": lpl, "99": lck, "166": ewc}
	now := proSegmentTime("2026-12-13T07:00:00Z")

	cases := []struct {
		name    string
		corrupt func(path string)
	}{
		{
			name: "invalid JSON",
			corrupt: func(path string) {
				if err := os.WriteFile(path, []byte("{broken json"), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "truncated file",
			corrupt: func(path string) {
				if err := os.WriteFile(path, []byte(`{"StateAt":"2026-12-13T07:00:00Z","HeadsKey":"`), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "future StateAt",
			corrupt: func(path string) {
				bad := proOPGGPreviousCache{StateAt: now.Add(2 * time.Hour), HeadsKey: "stale-future"}
				data, err := json.Marshal(bad)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := trackTestStore(t, &localStore{root: t.TempDir()})
			var mu sync.Mutex
			var requests []proSegmentRequest
			var failHead string
			transport := proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)
			countHistoryWalks := func() int {
				mu.Lock()
				defer mu.Unlock()
				n := 0
				for _, req := range requests {
					if req.ChampionID == "" && req.Limit == proOPGGPageSize {
						n++
					}
				}
				return n
			}

			// 先正常生成一次磁盘缓存以确定精确文件名，再删除英雄构建缓存并破坏 opgg-previous 文件。
			seed := newProRuneProvider(r328T45Provider(), store, nil)
			seed.now = func() time.Time { return now }
			seed.provider.client = &http.Client{Transport: transport}
			if _, err := seed.opggRecommend(t.Context(), 69, "mid", false); err != nil {
				t.Fatalf("seed failed: %v", err)
			}
			matches, err := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-previous-*.json"))
			if err != nil || len(matches) != 1 {
				t.Fatalf("expected 1 opgg-previous file, got %v (err=%v)", matches, err)
			}
			prevFile := matches[0]
			if buildFiles, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-*.json")); len(buildFiles) > 0 {
				for _, f := range buildFiles {
					_ = os.Remove(f)
				}
			}
			tc.corrupt(prevFile)

			walksBefore := countHistoryWalks()
			restarted := newProRuneProvider(r328T45Provider(), store, nil)
			restarted.now = func() time.Time { return now.Add(time.Minute) }
			restarted.provider.client = &http.Client{Transport: transport}
			res, err := restarted.opggRecommend(t.Context(), 69, "mid", false)
			if err != nil || len(res.Pros) != 2 {
				t.Fatalf("recovery from corrupted %s failed: pros=%d err=%v reason=%s", tc.name, len(res.Pros), err, res.Reason)
			}
			walksAfterRecovery := countHistoryWalks()
			if walksAfterRecovery <= walksBefore {
				t.Fatalf("expected re-walk after corrupted %s: before=%d after=%d", tc.name, walksBefore, walksAfterRecovery)
			}

			// 磁盘文件应已被合法结果覆盖修复，再次重启查询另一冷门英雄无需再扫历史。
			restarted2 := newProRuneProvider(r328T45Provider(), store, nil)
			restarted2.now = func() time.Time { return now.Add(2 * time.Minute) }
			restarted2.provider.client = &http.Client{Transport: transport}
			res2, err := restarted2.opggRecommend(t.Context(), 70, "mid", false)
			if err != nil || len(res2.Pros) != 2 {
				t.Fatalf("second restart after repair failed: pros=%d err=%v", len(res2.Pros), err)
			}
			if got := countHistoryWalks(); got != walksAfterRecovery {
				t.Fatalf("repaired opgg-previous cache was not reused: expected=%d got=%d", walksAfterRecovery, got)
			}
		})
	}
}

// TestR328T45OPGGPreviousConcurrentSingleFlight 验证多 goroutine 并发触发 previousOPGGPeriod 时
// 仅发出一次历史翻页扫描，且在 -race 下无数据竞争。
func TestR328T45OPGGPreviousConcurrentSingleFlight(t *testing.T) {
	base := proOPGGFixture(t)[0]
	build := func(id, serie, day string, championID int) proOPGGBuild {
		return proSegmentBuild(base, id, serie, day+"T12:00:00Z", championID)
	}
	worlds := []proOPGGBuild{
		build("11", "741", "2026-11-14", 103),
		build("12", "741", "2026-10-15", 103),
		build("13", "600", "2025-11-09", 103),
	}
	lpl := []proOPGGBuild{
		build("21", "736", "2026-09-19", 69),
		build("22", "736", "2026-09-18", 70),
	}
	lck := []proOPGGBuild{
		build("31", "716", "2026-09-13", 69),
		build("32", "716", "2026-09-12", 70),
	}
	ewc := []proOPGGBuild{build("51", "732", "2026-07-19", 103)}
	feed := map[string][]proOPGGBuild{"96": worlds, "98": lpl, "99": lck, "166": ewc}

	store := trackTestStore(t, &localStore{root: t.TempDir()})
	var mu sync.Mutex
	var requests []proSegmentRequest
	var failHead string
	baseTransport := proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)

	var historyWalks atomic.Int32
	p := newProRuneProvider(r328T45Provider(), store, nil)
	now := proSegmentTime("2026-12-13T07:00:00Z")
	p.now = func() time.Time { return now }
	p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var req struct{ Variables proSegmentRequest }
		_ = json.Unmarshal(body, &req)
		if req.Variables.ChampionID == "" && req.Variables.Limit == proOPGGPageSize {
			historyWalks.Add(1)
			// 注入短延迟确保其它并发 goroutine 真正撞上同一个 previousOPGGPeriod 单飞槽位。
			time.Sleep(30 * time.Millisecond)
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		return baseTransport.RoundTrip(r)
	})}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		champID := 69
		if i%2 == 1 {
			champID = 70
		}
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			res, err := p.opggRecommend(t.Context(), id, "mid", false)
			if err != nil || len(res.Pros) != 2 {
				errs <- errors.New("unexpected concurrent result: champion=" + strconv.Itoa(id) + " pros=" + strconv.Itoa(len(res.Pros)) + " err=" + func() string {
					if err == nil {
						return "<nil>"
					}
					return err.Error()
				}())
			}
		}(champID)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := historyWalks.Load(); got != 1 {
		t.Fatalf("concurrent previousOPGGPeriod must walk history exactly once, got %d", got)
	}
}

// TestR328T45OPGGWalkBudgetDoesNotPolluteMemoryCache 验证命中翻页预算时不写入内存缓存，
// 冷启动空结果不会锁死 5 分钟且恢复后立即可重试；有旧有效结果时沿用旧结果且不覆写 Attempted。
func TestR328T45OPGGWalkBudgetDoesNotPolluteMemoryCache(t *testing.T) {
	base := proOPGGFixture(t)[0]
	startAt := proSegmentTime("2026-11-14T23:00:00Z")
	lplAt := proSegmentTime("2026-09-19T12:00:00Z")
	ewcAt := proSegmentTime("2026-07-19T12:00:00Z")

	t.Run("cold start budget hit does not lock empty result in memory for 5 minutes", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var slowWalk atomic.Bool
		slowWalk.Store(true)
		var historyWalkCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				switch v.LeagueID {
				case "96":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "960000", "741", startAt.Format(time.RFC3339), 103)}), nil
				case "98":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "980000", "736", lplAt.Format(time.RFC3339), 69)}), nil
				case "166":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "166000", "732", ewcAt.Format(time.RFC3339), 103)}), nil
				default:
					return proOPGGReply([]proOPGGBuild{}), nil
				}
			}
			if v.ChampionID != "" {
				if v.LeagueID == "98" && v.ChampionID == "69" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "980001", "736", lplAt.Format(time.RFC3339), 69)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			historyWalkCalls.Add(1)
			if slowWalk.Load() {
				clockMu.Lock()
				now = now.Add(3 * time.Second)
				clockMu.Unlock()
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					idx := v.Page*proOPGGPageSize + i
					rows[i] = proSegmentBuild(base, strconv.Itoa(100000+idx), "741", startAt.Add(-time.Duration(idx)*time.Minute).Format(time.RFC3339), 103)
				}
				return proOPGGReply(rows), nil
			}
			return proOPGGReply([]proOPGGBuild{
				proSegmentBuild(base, "11", "741", startAt.Format(time.RFC3339), 103),
				proSegmentBuild(base, "12", "741", proSegmentTime("2026-10-15T12:00:00Z").Format(time.RFC3339), 103),
				proSegmentBuild(base, "13", "600", proSegmentTime("2025-11-09T12:00:00Z").Format(time.RFC3339), 103),
			}), nil
		})}

		// 1. 首次查询命中 8s 翻页预算，返回可重试的 Stale/零 ReadAt no-sample，但不应写入主内存缓存或磁盘缓存。
		res1, meta1, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || res1.Reason != "no-sample" || len(res1.Pros) != 0 || !res1.Stale || !res1.ReadAt.IsZero() || !meta1.walkBudgetHit {
			t.Fatalf("unexpected first budget-hit response: res=%+v meta=%+v err=%v", res1, meta1, err)
		}
		p.mu.Lock()
		_, inMem := p.opggBuilds[69]
		p.mu.Unlock()
		if inMem {
			t.Fatal("budget-hit empty result must not pollute p.opggBuilds memory cache")
		}
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-69-*.json")); len(files) != 0 {
			t.Fatalf("budget-hit empty result must not write disk cache: %v", files)
		}

		// 2. 30 秒短冷却期内（仅过 10 秒），非强制请求应被冷却拦截且不再重扫历史，继续返回可重试空态。
		slowWalk.Store(false)
		walksBeforeCooldown := historyWalkCalls.Load()
		clockMu.Lock()
		now = now.Add(10 * time.Second)
		clockMu.Unlock()
		resCool, metaCool, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || resCool.Reason != "no-sample" || len(resCool.Pros) != 0 || !resCool.Stale || !resCool.ReadAt.IsZero() || !metaCool.walkBudgetHit {
			t.Fatalf("request within 30s cooldown should stay on stale empty fallback: res=%+v meta=%+v err=%v", resCool, metaCool, err)
		}
		if got := historyWalkCalls.Load(); got != walksBeforeCooldown {
			t.Fatalf("request within 30s cooldown must not re-walk OP.GG history: before=%d after=%d", walksBeforeCooldown, got)
		}

		// 3. 超过 30 秒短冷却期后（仍在 5 分钟 TTL 内），网络恢复后非强制请求必须自动查回上一赛段符文。
		clockMu.Lock()
		now = now.Add(25 * time.Second)
		clockMu.Unlock()
		res2, meta2, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(res2.Pros) != 1 || res2.Reason != "" || meta2.walkBudgetHit || !meta2.fellBackPrevious {
			t.Fatalf("subsequent request within TTL after cooldown must recover instead of being locked by empty cache: res=%+v meta=%+v err=%v", res2, meta2, err)
		}
		p.mu.Lock()
		cachedAfter, inMemAfter := p.opggBuilds[69]
		p.mu.Unlock()
		if !inMemAfter || len(cachedAfter.Rows) != 1 {
			t.Fatalf("recovered result should be cached in memory, got inMem=%v rows=%d", inMemAfter, len(cachedAfter.Rows))
		}
	})

	t.Run("budget hit keeps old valid memory cache without extending Attempted TTL", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var slowWalk atomic.Bool
		var historyWalkCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				switch v.LeagueID {
				case "96":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "960000", "741", startAt.Format(time.RFC3339), 103)}), nil
				case "98":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "980000", "736", lplAt.Format(time.RFC3339), 69)}), nil
				case "166":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "166000", "732", ewcAt.Format(time.RFC3339), 103)}), nil
				default:
					return proOPGGReply([]proOPGGBuild{}), nil
				}
			}
			if v.ChampionID != "" {
				if v.LeagueID == "98" && v.ChampionID == "69" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "980001", "736", lplAt.Format(time.RFC3339), 69)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			historyWalkCalls.Add(1)
			if slowWalk.Load() {
				clockMu.Lock()
				now = now.Add(3 * time.Second)
				clockMu.Unlock()
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					idx := v.Page*proOPGGPageSize + i
					rows[i] = proSegmentBuild(base, strconv.Itoa(100000+idx), "741", startAt.Add(-time.Duration(idx)*time.Minute).Format(time.RFC3339), 103)
				}
				return proOPGGReply(rows), nil
			}
			return proOPGGReply([]proOPGGBuild{
				proSegmentBuild(base, "11", "741", startAt.Format(time.RFC3339), 103),
				proSegmentBuild(base, "12", "741", proSegmentTime("2026-10-15T12:00:00Z").Format(time.RFC3339), 103),
				proSegmentBuild(base, "13", "600", proSegmentTime("2025-11-09T12:00:00Z").Format(time.RFC3339), 103),
			}), nil
		})}

		// 1. 先成功建立有效旧内存缓存。
		initialAt := now
		res1, err := p.opggRecommend(t.Context(), 69, "mid", false)
		if err != nil || len(res1.Pros) != 1 {
			t.Fatalf("seed failed: res=%+v err=%v", res1, err)
		}

		// 2. 过 5 分钟 TTL 后刷新，且清掉内存 previous 触发慢翻页超预算。
		clockMu.Lock()
		now = now.Add(proRuneTTL + time.Minute)
		clockMu.Unlock()
		p.mu.Lock()
		p.opggPreviousKey = ""
		p.mu.Unlock()
		slowWalk.Store(true)

		res2, meta2, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(res2.Pros) != 1 || !res2.Stale || !meta2.walkBudgetHit {
			t.Fatalf("budget hit with old valid cache should return stale old rows: res=%+v meta=%+v err=%v", res2, meta2, err)
		}
		p.mu.Lock()
		keptAttempted := p.opggBuilds[69].Attempted
		p.mu.Unlock()
		if !keptAttempted.Equal(initialAt) {
			t.Fatalf("budget hit must not overwrite old Attempted TTL: want=%v got=%v", initialAt, keptAttempted)
		}

		// 3. 30 秒短冷却期内（仅过 10 秒）非强制请求被冷却拦截且不重扫，继续沿用旧有效缓存。
		slowWalk.Store(false)
		walksBeforeCooldown := historyWalkCalls.Load()
		clockMu.Lock()
		now = now.Add(10 * time.Second)
		clockMu.Unlock()
		resCool, metaCool, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(resCool.Pros) != 1 || !resCool.Stale || !metaCool.walkBudgetHit {
			t.Fatalf("request within 30s cooldown should keep stale old cache: res=%+v meta=%+v err=%v", resCool, metaCool, err)
		}
		if got := historyWalkCalls.Load(); got != walksBeforeCooldown {
			t.Fatalf("request within 30s cooldown must not re-walk OP.GG history: before=%d after=%d", walksBeforeCooldown, got)
		}

		// 4. 超过 30 秒短冷却期后（仍在 5 分钟 TTL 内），非强制请求应自动恢复刷新成功。
		clockMu.Lock()
		now = now.Add(25 * time.Second)
		clockMu.Unlock()
		res3, meta3, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(res3.Pros) != 1 || res3.Stale || meta3.walkBudgetHit {
			t.Fatalf("recovery refresh failed: res=%+v meta=%+v err=%v", res3, meta3, err)
		}
	})
}

// TestR328T45OPGGWalkPageZeroTimeoutTriggersUpstreamErrorAndFallback 验证首个国际赛 page==0 超时
// 返回真实上游错误并触发官方源回退/可重试，且 cancel() 前判定能区分单页超时与总预算超限。
func TestR328T45OPGGWalkPageZeroTimeoutTriggersUpstreamErrorAndFallback(t *testing.T) {
	base := proOPGGFixture(t)[0]

	t.Run("first international page 0 timeout falls back to official source instead of no-sample", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 80 * time.Millisecond
		startAt := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.ChampionID != "" {
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "1", "741", startAt.Format(time.RFC3339), 103)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			// 第 0 页直接黑洞阻塞直至超时。
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}

		res, meta, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err == nil {
			t.Fatalf("expected upstream error when page 0 times out, got nil (res=%+v meta=%+v)", res, meta)
		}
		if res.Reason == "no-sample" || !res.Stale || meta.walkBudgetHit {
			t.Fatalf("page 0 timeout must not be masked as no-sample/budgetHit: res=%+v meta=%+v", res, meta)
		}
		if res.Reason != "upstream-timeout" {
			t.Fatalf("expected upstream-timeout reason on page 0 deadline, got %q", res.Reason)
		}

		// 通过 HTTP handler 验证：第 0 页真超时会回退到官方源并产出 official 诊断事件。
		var diagMu sync.Mutex
		var events []map[string]any
		p.provider.diag = func(e map[string]any) {
			diagMu.Lock()
			events = append(events, e)
			diagMu.Unlock()
		}
		p.mu.Lock()
		p.preparing = true
		p.mu.Unlock()
		a := &app{proRunes: p}
		w := httptest.NewRecorder()
		a.handleGameplayProRunes(w, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=69&position=mid&refresh=1", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("unexpected status=%d body=%s", w.Code, w.Body.String())
		}
		var httpRes proRuneResponse
		if err := json.Unmarshal(w.Body.Bytes(), &httpRes); err != nil {
			t.Fatal(err)
		}
		if httpRes.Reason == "no-sample" || !httpRes.Preparing {
			t.Fatalf("page 0 timeout must fall back to official source, got %+v", httpRes)
		}
		diagMu.Lock()
		defer diagMu.Unlock()
		if len(events) != 1 || events[0]["source"] != "official" || events[0]["walk_budget_exceeded"] != false {
			t.Fatalf("expected official fallback diagnostic without walk_budget_exceeded, got %+v", events)
		}
	})

	t.Run("single-page deadline error within larger total budget returns original error", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		now := proSegmentTime("2026-12-13T07:00:00Z")
		startAt := proSegmentTime("2026-11-14T23:00:00Z")
		var clockMu sync.Mutex
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		var calls atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(*http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 1 {
				clockMu.Lock()
				now = now.Add(time.Second)
				clockMu.Unlock()
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					rows[i] = proSegmentBuild(base, strconv.Itoa(100+i), "741", startAt.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
				}
				return proOPGGReply(rows), nil
			}
			// 模拟单页 HTTP 自身超时，但总预算 15s 仍远未耗尽且 pageCtx 未超时。
			clockMu.Lock()
			now = now.Add(8 * time.Second)
			clockMu.Unlock()
			return nil, context.DeadlineExceeded
		})}

		err := p.walkOPGGSeriesWithin(t.Context(), proRuneLeague{"96", "Worlds", false}, now, now, 15*time.Second, true, func(proRuneScope, string) bool {
			return true
		})
		if err == nil || errors.Is(err, errOPGGWalkBudgetExceeded) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected original DeadlineExceeded (not walk budget exceeded), got %v", err)
		}
	})
}

// TestR328T45OPGGLeagueBuildsBudgetHitDiagnosticAndNoCachePollution 验证 opggLeagueBuilds 超预算时
// 把 budgetHit 透传至诊断字段 walk_budget_exceeded，且禁止把空的或被截断的结果写盘或写内存。
func TestR328T45OPGGLeagueBuildsBudgetHitDiagnosticAndNoCachePollution(t *testing.T) {
	base := proOPGGFixture(t)[0]
	worldsEnd := proSegmentTime("2026-11-14T12:00:00Z")
	worldsStart := proSegmentTime("2026-10-15T12:00:00Z")
	lplOld := proSegmentTime("2026-09-19T12:00:00Z")
	lplNew := proSegmentTime("2026-11-10T12:00:00Z")

	t.Run("truncated empty fallback builds reports diagnostic and skips disk and memory cache", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var slowBuilds atomic.Bool
		slowBuilds.Store(true)
		var buildCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				switch v.LeagueID {
				case "96":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103)}), nil
				case "98":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "21", "736", lplOld.Format(time.RFC3339), 69)}), nil
				default:
					return proOPGGReply([]proOPGGBuild{}), nil
				}
			}
			if v.ChampionID == "" {
				return proOPGGReply([]proOPGGBuild{
					proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103),
					proSegmentBuild(base, "12", "741", worldsStart.Format(time.RFC3339), 103),
					proSegmentBuild(base, "13", "600", proSegmentTime("2025-11-09T12:00:00Z").Format(time.RFC3339), 103),
				}), nil
			}
			if v.LeagueID == "96" {
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			if v.LeagueID == "98" && v.ChampionID == "69" {
				buildCalls.Add(1)
				if v.Page == 0 {
					if slowBuilds.Load() {
						clockMu.Lock()
						now = now.Add(9 * time.Second)
						clockMu.Unlock()
					}
					// 第 0 页满 100 场都在 period.Before（worldsStart）之后，过滤后为空。
					rows := make([]proOPGGBuild, proOPGGPageSize)
					for i := range rows {
						rows[i] = proSegmentBuild(base, strconv.Itoa(7000+i), "736", lplNew.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 69)
					}
					return proOPGGReply(rows), nil
				}
				return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "7999", "736", lplOld.Format(time.RFC3339), 69)}), nil
			}
			return proOPGGReply([]proOPGGBuild{}), nil
		})}

		var diagMu sync.Mutex
		var events []map[string]any
		p.provider.diag = func(e map[string]any) {
			diagMu.Lock()
			events = append(events, e)
			diagMu.Unlock()
		}

		a := &app{proRunes: p}
		w := httptest.NewRecorder()
		a.handleGameplayProRunes(w, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=69&position=mid", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var res1 proRuneResponse
		_ = json.Unmarshal(w.Body.Bytes(), &res1)
		if res1.Reason != "no-sample" || len(res1.Pros) != 0 {
			t.Fatalf("expected empty no-sample on truncated fallback builds, got %+v", res1)
		}
		diagMu.Lock()
		if len(events) != 1 || events[0]["walk_budget_exceeded"] != true {
			diagMu.Unlock()
			t.Fatalf("expected walk_budget_exceeded=true in diagnostic, got %+v", events)
		}
		diagMu.Unlock()
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-69-*.json")); len(files) != 0 {
			t.Fatalf("truncated empty builds must not be written to disk: %v", files)
		}
		p.mu.Lock()
		_, inMem := p.opggBuilds[69]
		p.mu.Unlock()
		if inMem {
			t.Fatal("truncated empty builds must not be cached in memory")
		}

		// 30 秒短冷却期内（仅过 10 秒）无 refresh=1 的请求应被冷却拦截、不得重扫，且维持 Stale 可重试态。
		slowBuilds.Store(false)
		callsBeforeCooldown := buildCalls.Load()
		clockMu.Lock()
		now = now.Add(10 * time.Second)
		clockMu.Unlock()
		wCool := httptest.NewRecorder()
		a.handleGameplayProRunes(wCool, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=69&position=mid", nil))
		var resCool proRuneResponse
		_ = json.Unmarshal(wCool.Body.Bytes(), &resCool)
		if resCool.Reason != "no-sample" || len(resCool.Pros) != 0 || !resCool.Stale || !resCool.ReadAt.IsZero() {
			t.Fatalf("expected stale empty cooldown response within 30s, got %+v", resCool)
		}
		if got := buildCalls.Load(); got != callsBeforeCooldown {
			t.Fatalf("request within 30s cooldown must not re-walk league builds: before=%d after=%d", callsBeforeCooldown, got)
		}

		// 超过 30 秒短冷却期后（仍在 5 分钟 TTL 内）再次非强制请求，可顺利翻到第 1 页拿到有效样本并落盘。
		clockMu.Lock()
		now = now.Add(25 * time.Second)
		clockMu.Unlock()
		w2 := httptest.NewRecorder()
		a.handleGameplayProRunes(w2, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=69&position=mid", nil))
		var res2 proRuneResponse
		_ = json.Unmarshal(w2.Body.Bytes(), &res2)
		if len(res2.Pros) != 1 || res2.Reason != "" {
			t.Fatalf("expected recovery after slowBuilds cleared, got %+v", res2)
		}
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-69-*.json")); len(files) != 1 {
			t.Fatalf("recovered builds should persist to disk, got %v", files)
		}
	})

	t.Run("truncated partial builds returns rows and reports diagnostic without disk or memory persistence", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			clockMu.Lock()
			now = now.Add(9 * time.Second)
			clockMu.Unlock()
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				rows[i] = proSegmentBuild(base, strconv.Itoa(8000+i), "741", worldsEnd.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}

		var diagMu sync.Mutex
		var events []map[string]any
		p.provider.diag = func(e map[string]any) {
			diagMu.Lock()
			events = append(events, e)
			diagMu.Unlock()
		}

		a := &app{proRunes: p}
		w := httptest.NewRecorder()
		a.handleGameplayProRunes(w, httptest.NewRequest("GET", "/api/gameplay/pro-runes?championId=103&position=mid", nil))
		var res proRuneResponse
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if len(res.Pros) == 0 || res.Reason != "" {
			t.Fatalf("expected already fetched partial rows to be served, got %+v", res)
		}
		diagMu.Lock()
		if len(events) != 1 || events[0]["walk_budget_exceeded"] != true {
			diagMu.Unlock()
			t.Fatalf("expected walk_budget_exceeded=true for partial builds, got %+v", events)
		}
		diagMu.Unlock()
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-103-*.json")); len(files) != 0 {
			t.Fatalf("truncated partial builds must not be written to disk: %v", files)
		}
		p.mu.Lock()
		_, inMem := p.opggBuilds[103]
		p.mu.Unlock()
		if inMem {
			t.Fatal("truncated partial builds must not be locked in memory cache")
		}
	})
}

// TestR328T45OPGGBudgetCooldownForcePenetrationAndPositionFallback 验证返工 2 的 30 秒短冷却、
// force=true 穿透冷却、部分截断内存切位置兜底、previousOPGGPeriod 按 headsKey 冷却及独立结构容量上限与过期清理。
func TestR328T45OPGGBudgetCooldownForcePenetrationAndPositionFallback(t *testing.T) {
	base := proOPGGFixture(t)[0]
	worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
	worldsStart := proSegmentTime("2026-10-15T12:00:00Z")
	lplAt := proSegmentTime("2026-09-19T12:00:00Z")
	ewcAt := proSegmentTime("2026-07-19T12:00:00Z")

	t.Run("cooldown blocks rescan within 30s and force=true penetrates both hero and previous cooldowns", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var slowWalk atomic.Bool
		slowWalk.Store(true)
		var totalOPGGCalls atomic.Int32
		var historyWalkCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			totalOPGGCalls.Add(1)
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				switch v.LeagueID {
				case "96":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "960000", "741", worldsEnd.Format(time.RFC3339), 103)}), nil
				case "98":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "980000", "736", lplAt.Format(time.RFC3339), 69)}), nil
				case "166":
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "166000", "732", ewcAt.Format(time.RFC3339), 103)}), nil
				default:
					return proOPGGReply([]proOPGGBuild{}), nil
				}
			}
			if v.ChampionID != "" {
				if v.LeagueID == "98" && (v.ChampionID == "69" || v.ChampionID == "70") {
					id, _ := strconv.Atoi(v.ChampionID)
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "9800"+v.ChampionID, "736", lplAt.Format(time.RFC3339), id)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			historyWalkCalls.Add(1)
			if slowWalk.Load() {
				clockMu.Lock()
				now = now.Add(3 * time.Second)
				clockMu.Unlock()
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					idx := v.Page*proOPGGPageSize + i
					rows[i] = proSegmentBuild(base, strconv.Itoa(200000+idx), "741", worldsEnd.Add(-time.Duration(idx)*time.Minute).Format(time.RFC3339), 103)
				}
				return proOPGGReply(rows), nil
			}
			return proOPGGReply([]proOPGGBuild{
				proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103),
				proSegmentBuild(base, "12", "741", worldsStart.Format(time.RFC3339), 103),
				proSegmentBuild(base, "13", "600", proSegmentTime("2025-11-09T12:00:00Z").Format(time.RFC3339), 103),
			}), nil
		})}

		// 1. 英雄 69 冷启动命中预算超时，进入 30s 短冷却并返回 Stale + 零 ReadAt。
		res1, meta1, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || res1.Reason != "no-sample" || !res1.Stale || !res1.ReadAt.IsZero() || !meta1.walkBudgetHit {
			t.Fatalf("unexpected initial budget-hit: res=%+v meta=%+v err=%v", res1, meta1, err)
		}
		callsAfterFirst := totalOPGGCalls.Load()
		walksAfterFirst := historyWalkCalls.Load()

		// 2. 10 秒内同英雄同位置非强制请求：0 次网络请求直接命中冷却。
		slowWalk.Store(false)
		clockMu.Lock()
		now = now.Add(10 * time.Second)
		clockMu.Unlock()
		resCool, metaCool, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || resCool.Reason != "no-sample" || !resCool.Stale || !resCool.ReadAt.IsZero() || !metaCool.walkBudgetHit {
			t.Fatalf("expected cooldown response: res=%+v meta=%+v err=%v", resCool, metaCool, err)
		}
		if got := totalOPGGCalls.Load(); got != callsAfterFirst {
			t.Fatalf("same hero within 30s cooldown must not hit OP.GG: before=%d after=%d", callsAfterFirst, got)
		}

		// 3. 12 秒内切到另一个冷门英雄 70（非强制）：previousOPGGPeriod 命中 headsKey 30s 冷却，历史翻页次数不得增加。
		clockMu.Lock()
		now = now.Add(2 * time.Second)
		clockMu.Unlock()
		resOther, metaOther, err := p.opggRecommendWithMeta(t.Context(), 70, "mid", false)
		if err != nil || resOther.Reason != "no-sample" || !resOther.Stale || !resOther.ReadAt.IsZero() || !metaOther.walkBudgetHit {
			t.Fatalf("other cold champion during previous cooldown should return stale no-sample: res=%+v meta=%+v err=%v", resOther, metaOther, err)
		}
		if got := historyWalkCalls.Load(); got != walksAfterFirst {
			t.Fatalf("previousOPGGPeriod within 30s cooldown must not re-walk history: before=%d after=%d", walksAfterFirst, got)
		}

		// 4. 仍在 30s 冷却期内，显式 force=true（refresh=1）必须同时穿透英雄冷却与 previousOPGGPeriod 冷却并恢复成功。
		resForce, metaForce, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", true)
		if err != nil || len(resForce.Pros) != 1 || resForce.Reason != "" || resForce.Stale || metaForce.walkBudgetHit || !metaForce.fellBackPrevious {
			t.Fatalf("force=true must penetrate cooldown and recover: res=%+v meta=%+v err=%v", resForce, metaForce, err)
		}
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-69-*.json")); len(files) != 1 {
			t.Fatalf("recovered force refresh should persist builds to disk: %v", files)
		}
		p.mu.Lock()
		_, hasBudget := p.opggBudgetCache[69]
		p.mu.Unlock()
		if hasBudget {
			t.Fatal("successful recovery must clear hero budget cooldown entry")
		}
	})

	t.Run("partial truncated builds stay in memory during 30s cooldown for position switch fallback without disk write", func(t *testing.T) {
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var slowBuilds atomic.Bool
		slowBuilds.Store(true)
		var buildCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			buildCalls.Add(1)
			if slowBuilds.Load() {
				clockMu.Lock()
				now = now.Add(9 * time.Second)
				clockMu.Unlock()
				// 构造同时间戳的 mid 与 top 样本，验证切位置时用内存兜底结果按新位置重排。
				rows := make([]proOPGGBuild, proOPGGPageSize)
				for i := range rows {
					row := proSegmentBuild(base, strconv.Itoa(9000+i), "741", worldsEnd.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
					row.Position = "mid"
					if i == 1 {
						row.Game.BeginAt = worldsEnd
						row.Position = "top"
						row.Player.ID = "999901"
						row.Player.NickName = "TopAce"
					}
					rows[i] = row
				}
				return proOPGGReply(rows), nil
			}
			row := proSegmentBuild(base, "9999", "741", worldsEnd.Format(time.RFC3339), 103)
			row.Position = "top"
			return proOPGGReply([]proOPGGBuild{row}), nil
		})}

		// 1. 首次查 mid 触发第 0 页后预算截断：拿到部分样本、不写 p.opggBuilds、不写盘。
		resMid, metaMid, err := p.opggRecommendWithMeta(t.Context(), 103, "mid", false)
		if err != nil || len(resMid.Pros) == 0 || !metaMid.walkBudgetHit {
			t.Fatalf("expected truncated partial mid rows: res=%+v meta=%+v err=%v", resMid, metaMid, err)
		}
		if resMid.Pros[0].Position != "中路" {
			t.Fatalf("expected mid row prioritized for mid request, got %q", resMid.Pros[0].Position)
		}
		p.mu.Lock()
		_, inMainMem := p.opggBuilds[103]
		p.mu.Unlock()
		if inMainMem {
			t.Fatal("partial truncated rows must not be written into p.opggBuilds")
		}
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-103-*.json")); len(files) != 0 {
			t.Fatalf("partial truncated rows must not be persisted to disk: %v", files)
		}
		callsAfterMid := buildCalls.Load()

		// 2. 10 秒内切到 top 位置（非强制）：0 次 OP.GG 请求，直接用内存截断兜底并把 top 排首位。
		slowBuilds.Store(false)
		clockMu.Lock()
		now = now.Add(10 * time.Second)
		clockMu.Unlock()
		resTop, metaTop, err := p.opggRecommendWithMeta(t.Context(), 103, "top", false)
		if err != nil || len(resTop.Pros) == 0 || !metaTop.walkBudgetHit {
			t.Fatalf("expected position switch to use in-memory truncated fallback: res=%+v meta=%+v err=%v", resTop, metaTop, err)
		}
		if got := buildCalls.Load(); got != callsAfterMid {
			t.Fatalf("position switch within 30s cooldown must not re-walk OP.GG: before=%d after=%d", callsAfterMid, got)
		}
		if resTop.Pros[0].Position != "上路" {
			t.Fatalf("expected top row prioritized on position switch fallback, got %q", resTop.Pros[0].Position)
		}

		// 3. 15 秒内 force=true 穿透冷却并成功落盘与写入主缓存。
		clockMu.Lock()
		now = now.Add(5 * time.Second)
		clockMu.Unlock()
		resForce, metaForce, err := p.opggRecommendWithMeta(t.Context(), 103, "top", true)
		if err != nil || len(resForce.Pros) != 1 || metaForce.walkBudgetHit {
			t.Fatalf("force=true should penetrate partial cooldown and refresh: res=%+v meta=%+v err=%v", resForce, metaForce, err)
		}
		if files, _ := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-builds-103-*.json")); len(files) != 1 {
			t.Fatalf("force-recovered full builds should persist to disk: %v", files)
		}
	})

	t.Run("independent cooldown caches enforce capacity cap and prune expired entries", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		t0 := proSegmentTime("2026-12-13T07:00:00Z")

		p.mu.Lock()
		for i := 0; i < proOPGGBudgetCacheLimit+20; i++ {
			at := t0.Add(time.Duration(i) * time.Millisecond)
			p.setOPGGBudgetCacheLocked(1000+i, proOPGGBudgetCache{
				Segment: "seg",
				Until:   at.Add(proOPGGBudgetCooldown),
			}, at)
			p.setOPGGPreviousCooldownLocked("prev-"+strconv.Itoa(i), at)
		}
		if got := len(p.opggBudgetCache); got != proOPGGBudgetCacheLimit {
			p.mu.Unlock()
			t.Fatalf("opggBudgetCache exceeded cap: got=%d cap=%d", got, proOPGGBudgetCacheLimit)
		}
		if _, exists := p.opggBudgetCache[1000]; exists {
			p.mu.Unlock()
			t.Fatal("oldest hero cooldown entry should be evicted when cap is reached")
		}
		if got := len(p.opggPreviousCooldowns); got != proOPGGBudgetCacheLimit {
			p.mu.Unlock()
			t.Fatalf("opggPreviousCooldowns exceeded cap: got=%d cap=%d", got, proOPGGBudgetCacheLimit)
		}
		if _, exists := p.opggPreviousCooldowns["prev-0"]; exists {
			p.mu.Unlock()
			t.Fatal("oldest previous cooldown entry should be evicted when cap is reached")
		}

		expiredAt := t0.Add(proOPGGBudgetCooldown + time.Minute)
		p.pruneOPGGBudgetCacheLocked(expiredAt)
		p.pruneOPGGPreviousCooldownsLocked(expiredAt)
		if len(p.opggBudgetCache) != 0 || len(p.opggPreviousCooldowns) != 0 {
			p.mu.Unlock()
			t.Fatalf("expired cooldown entries were not pruned: hero=%d prev=%d", len(p.opggBudgetCache), len(p.opggPreviousCooldowns))
		}
		p.mu.Unlock()
	})

	t.Run("concurrent position switches queued behind budget-hit hero reuse cooldown fallback without rescan", func(t *testing.T) {
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-13T07:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		var buildCalls atomic.Int32

		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct{ Variables proSegmentRequest }
			_ = json.NewDecoder(r.Body).Decode(&req)
			v := req.Variables
			if v.Limit == 1 {
				if v.LeagueID == "96" {
					return proOPGGReply([]proOPGGBuild{proSegmentBuild(base, "11", "741", worldsEnd.Format(time.RFC3339), 103)}), nil
				}
				return proOPGGReply([]proOPGGBuild{}), nil
			}
			buildCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
			clockMu.Lock()
			now = now.Add(9 * time.Second)
			clockMu.Unlock()
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				rows[i] = proSegmentBuild(base, strconv.Itoa(9500+i), "741", worldsEnd.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}

		positions := []string{"mid", "top", "adc", "support"}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, len(positions))
		for _, pos := range positions {
			wg.Add(1)
			go func(pos string) {
				defer wg.Done()
				<-start
				res, meta, err := p.opggRecommendWithMeta(t.Context(), 103, pos, false)
				if err != nil || len(res.Pros) == 0 || !meta.walkBudgetHit {
					errs <- errors.New("unexpected concurrent cooldown fallback for pos=" + pos)
				}
			}(pos)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := buildCalls.Load(); got != 1 {
			t.Fatalf("queued position switches behind budget-hit flight must not re-walk OP.GG: got %d calls", got)
		}
	})
}

// 确保新增临时目录/环境变量不会依赖 docs/。
var _ = os.PathSeparator
