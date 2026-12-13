package main

import (
	"encoding/json"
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
		if result.Reason != "no-sample" || len(result.Pros) != 0 || result.Stale {
			t.Fatalf("expected clean no-sample on walk budget cap, got %+v", result)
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
		rows, err := p.opggLeagueBuilds(t.Context(), 103, scope, proRunePeriod{}, now)
		if err != nil {
			t.Fatalf("expected partial rows without error, got err=%v", err)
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

// 确保新增临时目录/环境变量不会依赖 docs/。
var _ = os.PathSeparator
