package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestT31ChampSelectSkipsGridAndSubsetWhenDisabledOrNotPicking(t *testing.T) {
	t.Run("未开选禁时跳过grid和subset轮询", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		s := v.r.currentWatch()
		g := s.ChampSelect.Groups["aram"]
		g.Ban.Enabled = false
		g.Pick.Enabled = false
		g.Bench.Enabled = true
		s.ChampSelect.Groups["aram"] = g
		v.r.apply(s)
		v.tick(t)
		v.tick(t)
		for _, path := range []string{
			champSelectAPI + "/all-grid-champions",
			"/help",
			champSelectSubsetPaths[0],
			champSelectAPI + "/pickable-champion-ids",
			champSelectAPI + "/bannable-champion-ids",
		} {
			if n := v.readCount(path); n != 0 {
				t.Fatalf("disabled ban/pick should skip %s, got %d reads", path, n)
			}
		}
	})

	t.Run("FINALIZATION阶段跳过grid和subset且备战席换人仍生效", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		v.benchSetup()
		v.session.AllowSubsetChampionPicks = true
		v.tick(t)
		if v.count() != 1 || !strings.HasSuffix(v.last().Path, "/13") {
			t.Fatalf("bench swap should still work in FINALIZATION: %+v", v.patches)
		}
		for _, path := range []string{
			champSelectAPI + "/all-grid-champions",
			"/help",
			champSelectSubsetPaths[0],
			champSelectAPI + "/pickable-champion-ids",
			champSelectAPI + "/bannable-champion-ids",
		} {
			if n := v.readCount(path); n != 0 {
				t.Fatalf("FINALIZATION should skip %s, got %d reads", path, n)
			}
		}
	})

	t.Run("非选人阶段完全跳过轮询", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		v.r.handleChampSelectPhase("InProgress")
		v.r.evaluateChampSelect(v.c, v.r.currentWatch().ChampSelect)
		v.mu.Lock()
		totalReads := len(v.reads)
		v.mu.Unlock()
		if totalReads != 0 {
			t.Fatalf("outside ChampSelect should perform 0 LCU reads, got %d", totalReads)
		}
	})

	t.Run("subset_probe仅首次变化或失败时记录", func(t *testing.T) {
		v := newR200Fixture(t, `[75,99]`)
		countSubsetProbes := func() int {
			v.mu.Lock()
			defer v.mu.Unlock()
			n := 0
			for _, e := range v.events {
				if e["event"] == "subset_probe" {
					n++
				}
			}
			return n
		}
		v.tick(t)
		v.tick(t)
		v.tick(t)
		if n := countSubsetProbes(); n != 1 {
			t.Fatalf("unchanged subset_probe should deduplicate to 1, got %d", n)
		}
		v.setReply(champSelectSubsetPaths[0], 200, `[75,99,101]`)
		v.tick(t)
		if n := countSubsetProbes(); n != 2 {
			t.Fatalf("changed subset_probe should record 2nd event, got %d", n)
		}
		v.setReply(champSelectSubsetPaths[0], 500, `{}`)
		v.tick(t)
		if n := countSubsetProbes(); n != 3 {
			t.Fatalf("failed subset_probe should record 3rd event, got %d", n)
		}
	})
}

type t31ChampSelectGateFixture struct {
	mu      sync.Mutex
	r       *watchRunner
	c       *LCUClient
	session lcuChampSelectSession
	grid    []champSelectGridChampion
	picks   []int64
	bans    []int64
	reads   map[string]int
	patches []executionPatch
}

func newT31ChampSelectGateFixture(t *testing.T) *t31ChampSelectGateFixture {
	t.Helper()
	cell, ally, enemy := int64(7), int64(8), int64(2)
	f := &t31ChampSelectGateFixture{
		reads: map[string]int{},
		picks: []int64{5, 804, 141, 104},
		bans:  []int64{141, 104},
	}
	f.session = lcuChampSelectSession{
		GameID:            931,
		QueueID:           3110,
		LocalPlayerCellID: &cell,
		Timer:             lcuChampSelectTimer{Phase: "PLANNING", AdjustedTimeLeftInPhase: 30000},
		Actions: [][]lcuChampSelectAction{
			{{ID: 1, Type: "ban", ActorCellID: cell, IsInProgress: true}, {ID: 2, Type: "ban", ActorCellID: enemy, IsInProgress: false}},
			{{ID: 5, Type: "pick", ActorCellID: cell, IsInProgress: false}},
		},
		MyTeam: []lcuChampSelectPlayer{{CellID: &cell}, {CellID: &ally}},
	}
	for _, id := range f.picks {
		f.grid = append(f.grid, champSelectGridChampion{ID: id, Owned: true})
	}
	f.r = newWatchRunner(nil, nil)
	f.r.handleChampSelectPhase("ChampSelect")
	f.c = &LCUClient{baseURL: "https://127.0.0.1:2999", token: "fixture", http: &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.Method == http.MethodGet {
			f.reads[req.URL.Path]++
		}
		switch req.URL.Path {
		case champSelectLegacyAPI + "/implementation-active":
			return response2351(false), nil
		case champSelectAPI + "/session":
			return response2351(f.session), nil
		case champSelectAPI + "/all-grid-champions":
			return response2351(f.grid), nil
		case champSelectAPI + "/pickable-champion-ids":
			return response2351(f.picks), nil
		case champSelectAPI + "/bannable-champion-ids":
			return response2351(f.bans), nil
		}
		if req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, champSelectAPI+"/session/actions/") {
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			f.patches = append(f.patches, executionPatch{Path: req.URL.Path, Body: body})
			return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return response2351(nil), nil
	})}}
	t.Cleanup(func() { f.r.handleChampSelectPhase("Lobby") })
	return f
}

func (f *t31ChampSelectGateFixture) readCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[path]
}

func (f *t31ChampSelectGateFixture) tick(t *testing.T) {
	t.Helper()
	f.r.evaluateChampSelect(f.c, f.r.currentWatch().ChampSelect)
	r281RequireProgress(t, "scheduler stuck", func() (bool, int, string) {
		f.r.mu.Lock()
		pending, inFlight := len(f.r.pending), len(f.r.champSelect.inFlight)
		f.r.mu.Unlock()
		return pending+inFlight == 0, pending + inFlight, fmt.Sprintf("%d/%d", pending, inFlight)
	})
}

func TestT31ChampSelectBanOnlyCollectsBanEvidenceOnceInPlanning(t *testing.T) {
	f := newT31ChampSelectGateFixture(t)
	s := f.r.currentWatch()
	s.ChampSelect.Enabled = true
	g := s.ChampSelect.Groups["practice"]
	g.Ban.Enabled = true
	g.Pick.Enabled = false
	g.Ban.DelayMS = 0
	lockDelay := 0
	g.Ban.LockDelayMS = &lockDelay
	g.Ban.Strategy = "lock-now"
	// 804 不在 PLANNING 采集的 banEvidence=[141,104] 中，若丢失证据会误选 804，保留证据时应跳过 804 选中 141。
	g.Ban.Champions["default"] = []int64{804, 141}
	s.ChampSelect.Groups["practice"] = g
	f.r.apply(s)

	// 1. PLANNING 阶段仅开启自动禁用：首次 tick 采一次 bannable 证据，第二次 tick 不重复拉取，且跳过 grid/pickable。
	f.tick(t)
	f.tick(t)
	if n := f.readCount(champSelectAPI + "/bannable-champion-ids"); n != 1 {
		t.Fatalf("PLANNING ban-only should read bannable once, got %d", n)
	}
	if n := f.readCount(champSelectAPI + "/all-grid-champions"); n != 0 {
		t.Fatalf("PLANNING ban-only should skip all-grid-champions, got %d", n)
	}
	if n := f.readCount(champSelectAPI + "/pickable-champion-ids"); n != 0 {
		t.Fatalf("PLANNING ban-only should skip pickable-champion-ids, got %d", n)
	}
	f.mu.Lock()
	patchCount := len(f.patches)
	f.mu.Unlock()
	if patchCount != 0 {
		t.Fatalf("PLANNING ban-only must not submit writes, got %d", patchCount)
	}

	// 2. 进入 BAN_PICK 阶段且客户端返回 [-1] 哨兵：应命中 wildcard-session-evidence-hover 并按证据选中 141。
	f.mu.Lock()
	f.session.Timer.Phase = "BAN_PICK"
	f.bans = []int64{-1}
	f.mu.Unlock()
	f.tick(t)
	snap := f.r.champSelectSnapshot()
	if snap.BanSource != "wildcard-session-evidence-hover" {
		t.Fatalf("BanSource = %q, want wildcard-session-evidence-hover", snap.BanSource)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.patches) != 1 || f.patches[0].Body["championId"] != float64(141) || f.patches[0].Body["completed"] != false {
		t.Fatalf("unexpected ban hover patches: %+v", f.patches)
	}
}

func TestT31ChampSelectUpdatesGridTeamStateWhenSkippingPoll(t *testing.T) {
	f := newT31ChampSelectGateFixture(t)
	s := f.r.currentWatch()
	s.ChampSelect.Enabled = true
	g := s.ChampSelect.Groups["practice"]
	g.Ban.Enabled = false
	g.Pick.Enabled = true
	g.Pick.DelayMS = 60000
	g.Pick.Champions["default"] = []int64{5, 804}
	s.ChampSelect.Groups["practice"] = g
	f.r.apply(s)

	// 1. 先在 PLANNING 阶段（Pick 启用）拉取一次 grid。
	f.r.evaluateChampSelect(f.c, f.r.currentWatch().ChampSelect)
	if n := f.readCount(champSelectAPI + "/all-grid-champions"); n != 1 {
		t.Fatalf("initial grid reads = %d, want 1", n)
	}

	// 2. 进入非己方回合（BAN_PICK 且非本地动作），跳过 grid/bannable 轮询，但内存队伍状态仍随 session 更新。
	f.mu.Lock()
	f.session.Timer.Phase = "BAN_PICK"
	f.session.Actions[0][0].IsInProgress = false
	f.session.Actions[0][1].ChampionID = 141
	f.session.Actions[0][1].Completed = true
	f.session.MyTeam[1].ChampionID = 5
	f.session.MyTeam[1].ChampionPickIntent = 804
	f.mu.Unlock()

	f.r.evaluateChampSelect(f.c, f.r.currentWatch().ChampSelect)
	if n := f.readCount(champSelectAPI + "/all-grid-champions"); n != 1 {
		t.Fatalf("skipped phase must not re-read all-grid-champions, got %d", n)
	}
	snap := f.r.champSelectSnapshot()
	if snap.PickStates["5"] != "teammate-picked" {
		t.Fatalf("PickStates[5] = %q, want teammate-picked", snap.PickStates["5"])
	}
	if snap.BanStates["141"] != "gone" {
		t.Fatalf("BanStates[141] = %q, want gone", snap.BanStates["141"])
	}
	if snap.PickStates["804"] != "intent" {
		t.Fatalf("PickStates[804] = %q, want intent", snap.PickStates["804"])
	}

	// 3. 队友取消预选 804 改预选 104，内存状态应同步清除旧预选并标记新预选。
	f.mu.Lock()
	f.session.MyTeam[1].ChampionPickIntent = 104
	f.mu.Unlock()
	f.r.evaluateChampSelect(f.c, f.r.currentWatch().ChampSelect)
	if n := f.readCount(champSelectAPI + "/all-grid-champions"); n != 1 {
		t.Fatalf("second skipped phase must not re-read all-grid-champions, got %d", n)
	}
	snap = f.r.champSelectSnapshot()
	if snap.PickStates["804"] == "intent" {
		t.Fatalf("cleared teammate intent 804 should not stay intent: %q", snap.PickStates["804"])
	}
	if snap.PickStates["104"] != "intent" {
		t.Fatalf("PickStates[104] = %q, want intent", snap.PickStates["104"])
	}
}

func TestR327RefreshGridClearsStalePickIntent(t *testing.T) {
	grid := map[int64]champSelectGridChampion{5: {SelectionStatus: champSelectGridSelectionStatus{PickIntented: true, PickIntentedByMe: true}}}
	refreshChampSelectGridTeamState(grid, lcuChampSelectSession{})
	if st := grid[5].SelectionStatus; st.PickIntented || st.PickIntentedByMe {
		t.Fatalf("stale pick intent kept: %+v", st)
	}
}
