package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR329T60QueueLabels 验证训练营（3140）、快速模式（480）、自定义（3100/3110/3200）及常见娱乐队列
// 均返回准确中文名而非「其他模式」，且客户端本地中文队列名仍具最高优先级。
func TestR329T60QueueLabels(t *testing.T) {
	tests := []struct {
		name    string
		queueID int64
		mode    string
		labels  map[int64]string
		want    string
	}{
		{name: "训练营队列 3140 与 PRACTICETOOL", queueID: 3140, mode: "PRACTICETOOL", want: "训练模式"},
		{name: "仅队列 3140 无模式", queueID: 3140, mode: "", want: "训练模式"},
		{name: "仅 PRACTICETOOL 无队列", queueID: 0, mode: "PRACTICETOOL", want: "训练模式"},
		{name: "快速模式 480", queueID: 480, mode: "SWIFTPLAY", want: "快速模式"},
		{name: "仅 SWIFTPLAY 无队列", queueID: 0, mode: "SWIFTPLAY", want: "快速模式"},
		{name: "峡谷自选自定义 3100", queueID: 3100, mode: "CLASSIC", want: "召唤师峡谷自选自定义"},
		{name: "峡谷征召自定义 3110", queueID: 3110, mode: "CLASSIC", want: "召唤师峡谷征召自定义"},
		{name: "峡谷全随机自定义 3120", queueID: 3120, mode: "CLASSIC", want: "召唤师峡谷全随机自定义"},
		{name: "峡谷比赛征召自定义 3130", queueID: 3130, mode: "CLASSIC", want: "召唤师峡谷比赛征召自定义"},
		{name: "嚎哭深渊自选自定义 3200", queueID: 3200, mode: "ARAM", want: "嚎哭深渊自选自定义"},
		{name: "嚎哭深渊征召自定义 3210", queueID: 3210, mode: "ARAM", want: "嚎哭深渊征召自定义"},
		{name: "克隆大作战 1020", queueID: 1020, mode: "", want: "克隆大作战"},
		{name: "终极魔典 1400", queueID: 1400, mode: "", want: "终极魔典"},
		{name: "新手教程 2000", queueID: 2000, mode: "", want: "新手教程"},
		{name: "无限乱斗 ARURF", queueID: 0, mode: "ARURF", want: "无限乱斗"},
		{name: "未知队列英文标签被忽略并回退中文映射", queueID: 3140, mode: "PRACTICETOOL", labels: map[int64]string{3140: "Multiplayer Practice Tool Custom"}, want: "训练模式"},
		{name: "客户端中文队列名仍优先", queueID: 3140, mode: "PRACTICETOOL", labels: map[int64]string{3140: "客户端自定义训练营"}, want: "客户端自定义训练营"},
		{name: "未知队列与未知模式仍回退其他模式", queueID: 99999, mode: "UNKNOWN_EVENT", want: "其他模式"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := queueLabel(tt.queueID, tt.mode, tt.labels); got != tt.want {
				t.Fatalf("queueLabel(%d, %q) = %q, want %q", tt.queueID, tt.mode, got, tt.want)
			}
		})
	}
}

// TestR329T60PreviousOPGGPeriodBinarySearch 验证 previousOPGGPeriod 的有界二分翻页定位：
// 覆盖 10 页 Worlds 赛段在 8s 预算内冷启动完成并落盘、页内切换、精确页间边界、空尾页、分页上限、
// 跨页倒序异常校验、其他联赛多页回溯以及严格维持「当前赛段 + 上一赛段」两段回退范围（D4）。
func TestR329T60PreviousOPGGPeriodBinarySearch(t *testing.T) {
	base := proOPGGFixture(t)[0]
	const maxBinaryRequests = 6 // proOPGGMaxPages=20 -> 1 + ceil(log2(20)) = 6

	makeSeriesFeed := func(startAt time.Time, currentSerie string, currentRows int, prevSerie string, prevStart time.Time, prevRows int, championID int) []proOPGGBuild {
		rows := make([]proOPGGBuild, 0, currentRows+prevRows)
		for i := 0; i < currentRows; i++ {
			at := startAt.Add(-time.Duration(i) * time.Minute)
			rows = append(rows, proSegmentBuild(base, strconv.Itoa(100000+i), currentSerie, at.Format(time.RFC3339), championID))
		}
		for i := 0; i < prevRows; i++ {
			at := prevStart.Add(-time.Duration(i) * time.Minute)
			rows = append(rows, proSegmentBuild(base, strconv.Itoa(200000+i), prevSerie, at.Format(time.RFC3339), championID))
		}
		return rows
	}

	t.Run("10-page Worlds cold-start fallback completes within 8s budget and persists with bounded requests", func(t *testing.T) {
		worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
		worldsPrevEnd := proSegmentTime("2025-11-09T12:00:00Z")
		// 950 条 Worlds 741（page 0..8 满页 + page 9 前 50 条）+ 100 条旧 Worlds 698。
		worldsFeed := makeSeriesFeed(worldsEnd, "741", 950, "698", worldsPrevEnd, 100, 103)
		wantFirst := worldsFeed[949].Game.BeginAt
		lplAt := proSegmentTime("2026-09-19T12:00:00Z")
		ewcAt := proSegmentTime("2026-07-19T12:00:00Z")
		feed := map[string][]proOPGGBuild{
			"96":  worldsFeed,
			"98":  {proSegmentBuild(base, "9801", "736", lplAt.Format(time.RFC3339), 69)},
			"166": {proSegmentBuild(base, "16601", "732", ewcAt.Format(time.RFC3339), 103)},
		}

		store := trackTestStore(t, &localStore{root: t.TempDir()})
		p := newProRuneProvider(r328T45Provider(), store, nil)
		p.walkBudget = 8 * time.Second

		var clockMu sync.Mutex
		now := proSegmentTime("2026-12-14T03:00:00Z")
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		var mu sync.Mutex
		var requests []proSegmentRequest
		var failHead string
		baseTransport := proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)
		var historyCalls atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			res, err := baseTransport.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			last := requests[len(requests)-1]
			mu.Unlock()
			if last.ChampionID == "" && last.Limit == proOPGGPageSize {
				historyCalls.Add(1)
				// 每页 1.2s：顺序翻 10 页需 12s 必撞 8s 墙，二分 <=6 页仅 7.2s 可在预算内完成并落盘。
				clockMu.Lock()
				now = now.Add(1200 * time.Millisecond)
				clockMu.Unlock()
			}
			return res, nil
		})}

		got, meta, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(got.Pros) != 1 || got.Reason != "" || got.Stale || !meta.fellBackPrevious || meta.walkBudgetHit {
			t.Fatalf("expected cold-start fallback within budget: got=%+v meta=%+v err=%v", got, meta, err)
		}
		if calls := historyCalls.Load(); calls == 0 || calls > maxBinaryRequests {
			t.Fatalf("expected bounded binary search requests <= %d, got %d", maxBinaryRequests, calls)
		}
		matches, err := filepath.Glob(filepath.Join(store.root, "pro-runes-v1", "opgg-previous-*.json"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("expected persisted opgg-previous cache, got %v (err=%v)", matches, err)
		}
		p.mu.Lock()
		cachedPrev := p.opggPrevious
		p.mu.Unlock()
		if !cachedPrev.Before.Equal(wantFirst) {
			t.Fatalf("previous period Before=%v, want exact first game=%v", cachedPrev.Before, wantFirst)
		}
		if !cachedPrev.After.Equal(ewcAt) {
			t.Fatalf("previous period After=%v, want EWC=%v", cachedPrev.After, ewcAt)
		}
	})

	t.Run("exact page boundaries, short last page, single page and pagination limit", func(t *testing.T) {
		worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
		worldsPrevEnd := proSegmentTime("2025-11-09T12:00:00Z")
		now := proSegmentTime("2026-12-14T03:00:00Z")

		cases := []struct {
			name           string
			currentRows    int
			prevRows       int
			wantErr        bool
			wantMaxCalls   int
			wantHasEarlier bool
			wantEarlierID  string
		}{
			{name: "single page transition", currentRows: 3, prevRows: 2, wantMaxCalls: 1, wantHasEarlier: true, wantEarlierID: "200000"},
			{name: "exact page boundary with earlier serie (900 rows)", currentRows: 900, prevRows: 50, wantMaxCalls: maxBinaryRequests, wantHasEarlier: true, wantEarlierID: "200000"},
			{name: "exact page boundary end of feed (900 rows, no earlier)", currentRows: 900, prevRows: 0, wantMaxCalls: maxBinaryRequests, wantHasEarlier: false},
			{name: "short last page end of feed (350 rows)", currentRows: 350, prevRows: 0, wantMaxCalls: maxBinaryRequests, wantHasEarlier: false},
			{name: "mid-page boundary on last valid page (1950 rows)", currentRows: 1950, prevRows: 10, wantMaxCalls: maxBinaryRequests, wantHasEarlier: true, wantEarlierID: "200000"},
			{name: "pagination limit reached (2000 full rows)", currentRows: 2000, prevRows: 50, wantErr: true, wantMaxCalls: maxBinaryRequests},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				worldsFeed := makeSeriesFeed(worldsEnd, "741", tc.currentRows, "698", worldsPrevEnd, tc.prevRows, 103)
				feed := map[string][]proOPGGBuild{"96": worldsFeed}
				var mu sync.Mutex
				var requests []proSegmentRequest
				var failHead string
				p := newProRuneProvider(r328T45Provider(), nil, nil)
				p.now = func() time.Time { return now }
				p.provider.client = &http.Client{Transport: proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)}

				lastIn, hasLastIn, firstAfter, err := p.locateOPGGSeriesBoundary(
					t.Context(),
					proRuneLeague{"96", "Worlds", false},
					now, now, 0, true,
					func(scope proRuneScope) bool { return scope.Serie == "741" },
				)
				if tc.wantErr {
					if err == nil || !strings.Contains(err.Error(), "pagination limit") {
						t.Fatalf("expected pagination limit error, got err=%v", err)
					}
				} else {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					wantFirst := worldsFeed[tc.currentRows-1].Game.BeginAt
					if !hasLastIn || !lastIn.Last.Equal(wantFirst) {
						t.Fatalf("lastIn=%+v (has=%v), want %v", lastIn, hasLastIn, wantFirst)
					}
					if tc.wantHasEarlier {
						if firstAfter.Serie != "698" || !firstAfter.Last.Equal(worldsPrevEnd) {
							t.Fatalf("firstAfter=%+v, want serie=698 at %v", firstAfter, worldsPrevEnd)
						}
					} else if firstAfter.Serie != "" || !firstAfter.Last.IsZero() {
						t.Fatalf("expected zero firstAfter, got %+v", firstAfter)
					}
				}
				if got := len(requests); got == 0 || got > tc.wantMaxCalls {
					t.Fatalf("request count = %d, want 1..%d (requests=%v)", got, tc.wantMaxCalls, requests)
				}
			})
		}
	})

	t.Run("secondary league multi-page walk uses binary search and keeps two-segment fallback cap", func(t *testing.T) {
		worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
		worldsStart := proSegmentTime("2026-10-15T12:00:00Z")
		// 模拟另一联赛（LPL）在 Worlds 期间有 550 条更新对局，之后才是早于 worldsStart 的夏季赛记录，
		// 再往更早还有第 3 个赛段（MSI 之前）携带目标英雄 69，用于验证主控 D4 不跨入第 3 赛段。
		lplDuringWorlds := makeSeriesFeed(worldsEnd.Add(-time.Hour), "801", 550, "736", proSegmentTime("2026-09-19T12:00:00Z"), 10, 103)
		lplOldThirdSegment := proSegmentBuild(base, "98999", "700", "2026-05-01T12:00:00Z", 69)
		lplFeed := append(lplDuringWorlds, lplOldThirdSegment)
		ewcAt := proSegmentTime("2026-07-19T12:00:00Z")

		feed := map[string][]proOPGGBuild{
			"96": {
				proSegmentBuild(base, "9601", "741", worldsEnd.Format(time.RFC3339), 103),
				proSegmentBuild(base, "9602", "741", worldsStart.Format(time.RFC3339), 103),
				proSegmentBuild(base, "9603", "698", proSegmentTime("2025-11-09T12:00:00Z").Format(time.RFC3339), 103),
			},
			"98":  lplFeed,
			"166": {proSegmentBuild(base, "16601", "732", ewcAt.Format(time.RFC3339), 103)},
		}

		var mu sync.Mutex
		var requests []proSegmentRequest
		var failHead string
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		now := proSegmentTime("2026-12-14T03:00:00Z")
		p.now = func() time.Time { return now }
		p.provider.client = &http.Client{Transport: proSegmentFixtureTransport(t, feed, &mu, &requests, &failHead)}

		// 英雄 69 只出现在更早第 3 赛段（700），当前赛段（Worlds 741）和上一赛段（LPL 736）均无样本，必须返回 no-sample。
		res, meta, err := p.opggRecommendWithMeta(t.Context(), 69, "mid", false)
		if err != nil || len(res.Pros) != 0 || res.Reason != "no-sample" || !meta.fellBackPrevious {
			t.Fatalf("two-segment cap violated: res=%+v meta=%+v err=%v", res, meta, err)
		}
		lplHistoryCalls := 0
		for _, req := range requests {
			if req.LeagueID == "98" && req.ChampionID == "" && req.Limit == proOPGGPageSize {
				lplHistoryCalls++
			}
		}
		if lplHistoryCalls == 0 || lplHistoryCalls > maxBinaryRequests {
			t.Fatalf("LPL secondary binary search calls = %d, want 1..%d", lplHistoryCalls, maxBinaryRequests)
		}
	})

	t.Run("out-of-order timestamps across binary-search pages are rejected", func(t *testing.T) {
		now := proSegmentTime("2026-12-14T03:00:00Z")
		worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.now = func() time.Time { return now }
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			// page 0 正常返回旧时间段，page > 0 故意返回比 page 0 尾条更新的时间戳，应被倒序单调性校验拒绝。
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				at := worldsEnd.Add(-time.Duration(i) * time.Minute)
				rows[i] = proSegmentBuild(base, strconv.Itoa(300000+i), "741", at.Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}

		_, _, _, err := p.locateOPGGSeriesBoundary(
			t.Context(),
			proRuneLeague{"96", "Worlds", false},
			now, now, 0, true,
			func(scope proRuneScope) bool { return scope.Serie == "741" },
		)
		if err == nil || !strings.Contains(err.Error(), "invalid OP.GG tournament metadata") {
			t.Fatalf("expected invalid metadata error for non-monotonic pages, got %v", err)
		}
	})

	t.Run("external context cancellation returns cancel error instead of budget exceeded and skips 30s cooldown", func(t *testing.T) {
		now := proSegmentTime("2026-12-14T03:00:00Z")
		worldsEnd := proSegmentTime("2026-11-14T23:00:00Z")
		var clockMu sync.Mutex
		p := newProRuneProvider(r328T45Provider(), nil, nil)
		p.walkBudget = 8 * time.Second
		p.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		// 1. 直接验证 fetchOPGGSeriesPageWithin：外部已取消且预算已耗尽时，必须返回 context.Canceled 且不发请求。
		var directCalls atomic.Int32
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(*http.Request) (*http.Response, error) {
			directCalls.Add(1)
			return proOPGGReply([]proOPGGBuild{}), nil
		})}
		canceledCtx, cancelDirect := context.WithCancel(t.Context())
		cancelDirect()
		_, err := p.fetchOPGGSeriesPageWithin(canceledCtx, proRuneLeague{"96", "Worlds", false}, 1, now.Add(-10*time.Second), 8*time.Second, false)
		if !errors.Is(err, context.Canceled) || errors.Is(err, errOPGGWalkBudgetExceeded) {
			t.Fatalf("expected context.Canceled (not errOPGGWalkBudgetExceeded), got %v", err)
		}
		if directCalls.Load() != 0 {
			t.Fatalf("expected 0 HTTP calls on canceled outerCtx, got %d", directCalls.Load())
		}

		// 2. 端到端验证 previousOPGGPeriod：第 0 页返回后预算耗尽且外部取消 ctx，不得误记 30s 冷却。
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p.provider.client = &http.Client{Transport: championRoundTripFunc(func(*http.Request) (*http.Response, error) {
			clockMu.Lock()
			now = now.Add(9 * time.Second)
			clockMu.Unlock()
			cancel()
			rows := make([]proOPGGBuild, proOPGGPageSize)
			for i := range rows {
				at := worldsEnd.Add(-time.Duration(i) * time.Minute)
				rows[i] = proSegmentBuild(base, strconv.Itoa(400000+i), "741", at.Format(time.RFC3339), 103)
			}
			return proOPGGReply(rows), nil
		})}
		state := proOPGGSegmentState{
			Heads: []proRuneScope{{proRuneLeague: proRuneLeague{"96", "Worlds", false}, Serie: "741", Last: worldsEnd}},
			At:    now,
		}
		current := proCurrentPeriod(state.Heads)
		_, err = p.previousOPGGPeriod(ctx, state, current, now, false)
		if !errors.Is(err, context.Canceled) || errors.Is(err, errOPGGWalkBudgetExceeded) {
			t.Fatalf("expected context.Canceled from previousOPGGPeriod, got %v", err)
		}
		p.mu.Lock()
		cooldownCount := len(p.opggPreviousCooldowns)
		p.mu.Unlock()
		if cooldownCount != 0 {
			t.Fatalf("external cancellation must not trigger 30s previous cooldown, got %d entries", cooldownCount)
		}
	})
}
