package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r345_counter_map struct {
	mu sync.Mutex
	m  map[string]int
}

func new_r345_counter_map() *r345_counter_map {
	return &r345_counter_map{m: map[string]int{}}
}

func (c *r345_counter_map) inc(k string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[k]++
}

func (c *r345_counter_map) get(k string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

type r345_live_test_fixture struct {
	app          *app
	client       *LCUClient
	current      Summoner
	mu           sync.Mutex
	game_id      int64
	queue_id     int64
	map_id       int64
	game_mode    string
	team_one     []map[string]any
	team_two     []map[string]any
	fail_puuids  map[string]bool
	summary_hits map[string]int
	ranked_hits  map[string]int
	summoner_hit map[string]int
	gsm_calls    atomic.Int32
	rec_calls    atomic.Int32
}

func (f *r345_live_test_fixture) inc_summoner(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summoner_hit[p]++
}

func (f *r345_live_test_fixture) inc_ranked(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ranked_hits[p]++
}

func (f *r345_live_test_fixture) record_summary(puuid string) (bool, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summary_hits[puuid]++
	return f.fail_puuids[puuid], f.queue_id
}

func new_r345_live_fixture(t *testing.T, game_id, queue_id, map_id int64, game_mode string) *r345_live_test_fixture {
	t.Helper()
	f := &r345_live_test_fixture{
		game_id:      game_id,
		queue_id:     queue_id,
		map_id:       map_id,
		game_mode:    game_mode,
		fail_puuids:  map[string]bool{},
		summary_hits: map[string]int{},
		ranked_hits:  map[string]int{},
		summoner_hit: map[string]int{},
	}

	positions := []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}
	for i := 0; i < 10; i++ {
		puuid := fmt.Sprintf("r345p9player%036d", i+1)
		entry := map[string]any{
			"puuid":            puuid,
			"summonerId":       int64(2000 + i + 1),
			"summonerName":     fmt.Sprintf("P9Player%d", i+1),
			"gameName":         fmt.Sprintf("P9Player%d", i+1),
			"tagLine":          "CN1",
			"championId":       1 + i,
			"selectedPosition": positions[i%5],
			"spell1Id":         4,
			"spell2Id":         14,
		}
		if i == 0 {
			f.current = Summoner{PUUID: puuid, SummonerID: 2001, GameName: "P9Player1", TagLine: "CN1"}
		}
		if i < 5 {
			f.team_one = append(f.team_one, entry)
		} else {
			f.team_two = append(f.team_two, entry)
		}
	}

	lcu_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			f.mu.Lock()
			payload := map[string]any{
				"gameData": map[string]any{
					"gameId":  f.game_id,
					"queue":   map[string]any{"id": f.queue_id, "gameMode": f.game_mode, "mapId": f.map_id, "shortName": f.game_mode},
					"teamOne": f.team_one,
					"teamTwo": f.team_two,
				},
				"map": map[string]any{"id": f.map_id, "gameMode": f.game_mode},
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(payload)
		case strings.HasPrefix(r.URL.Path, "/lol-perks/v1/recommended-pages/"):
			f.rec_calls.Add(1)
			_, _ = w.Write([]byte(`[{"position":"TOP","primaryPerkStyleId":8000,"secondaryPerkStyleId":8100,"perks":[{"id":8005},{"id":8006},{"id":8007},{"id":8008},{"id":8101},{"id":8102},{"id":5005},{"id":5008},{"id":5001}],"summonerSpellIds":[4,12]}]`))
		case strings.HasPrefix(r.URL.Path, "/lol-game-data/assets/v1/champions/"):
			_, _ = w.Write([]byte(`{"id":1,"name":"安妮","spells":[{"name":"Q","description":"fixture"}]}`))
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			p := filepath.Base(r.URL.Path)
			f.inc_summoner(p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"puuid":       p,
				"gameName":    "Resolved_" + p[len(p)-4:],
				"tagLine":     "CN1",
				"displayName": "Resolved_" + p[len(p)-4:],
				"privacy":     "PUBLIC",
			})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
			p := filepath.Base(r.URL.Path)
			f.inc_ranked(p)
			_, _ = w.Write([]byte(`{"queues":[{"queueType":"RANKED_SOLO_5x5","tier":"GOLD","division":"II","leaguePoints":45,"wins":10,"losses":8}]}`))
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
			_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(lcu_server.Close)

	sgp_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/gsm/v1/ledge/"):
			f.gsm_calls.Add(1)
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/match-history-query/") && strings.HasSuffix(r.URL.Path, "/SUMMARY"):
			// 路径形如 /match-history-query/v1/products/lol/player/{puuid}/SUMMARY
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			puuid := ""
			if len(parts) >= 2 {
				puuid = parts[len(parts)-2]
			}
			should_fail, qid := f.record_summary(puuid)
			if should_fail {
				http.Error(w, "temporary sgp error", http.StatusInternalServerError)
				return
			}
			// 返回 1 条有效战绩，便于校验战绩与统计是否完整保留。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"games": []any{
					map[string]any{
						"json": map[string]any{
							"gameId":        int64(700001),
							"gameCreation":  time.Now().Add(-20 * time.Minute).UnixMilli(),
							"gameDuration":  int64(1500),
							"queueId":       qid,
							"gameMode":      f.game_mode,
							"mapId":         f.map_id,
							"gameEndStatus": "COMPLETE",
							"participants": []any{
								map[string]any{
									"puuid":          puuid,
									"championId":     1,
									"teamId":         100,
									"win":            true,
									"kills":          6,
									"deaths":         2,
									"assists":        8,
									"riotIdGameName": "Resolved",
									"riotIdTagline":  "CN1",
								},
							},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/summoner-ledge/"):
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			p := filepath.Base(r.URL.Path)
			f.inc_ranked(p)
			_, _ = w.Write([]byte(`{"queues":[{"queueType":"RANKED_SOLO_5x5","tier":"GOLD","division":"II","leaguePoints":45,"wins":10,"losses":8}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sgp_server.Close)

	client := &LCUClient{baseURL: lcu_server.URL, token: "fixture", http: lcu_server.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
	provider := newSGPProvider()
	provider.http = sgp_server.Client()
	provider.serverBases["HN1"] = sgp_server.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess", time.Now(), client

	a := r175App(t)
	a.champions = r222OfflineChampions()
	a.connected = true
	a.lcu = client
	a.sgp = provider
	a.summoner = f.current
	t.Cleanup(func() {
		a.clearLiveReconnectSnapshot()
		a.clear_practice_bot_snapshot()
	})
	f.app = a
	f.client = client
	return f
}

func (f *r345_live_test_fixture) total_summary_calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.summary_hits {
		total += n
	}
	return total
}

func (f *r345_live_test_fixture) total_ranked_calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.ranked_hits {
		total += n
	}
	return total
}

func (f *r345_live_test_fixture) expire_short_term_caches() {
	// 模拟局内过了超过 45 秒（livePlayerMatchesCacheTTL 过期），且阶段切换导致 liveSnapshots 与排位短期缓存均失效。
	f.app.livePlayerMatchesMu.Lock()
	for k, entry := range f.app.livePlayerMatchCache {
		entry.FetchedAt = time.Now().Add(-5 * time.Minute)
		f.app.livePlayerMatchCache[k] = entry
	}
	f.app.livePlayerMatchesMu.Unlock()
	f.app.rankScores = newRankScoreCache()
	f.app.liveSnapshots.invalidate()
}

// TestR345P9ReconnectFullTenPlayerReusesAcrossGameStartAndInProgress 复现真机 11:41:34 -> 11:41:48 场景：
// 同一 game_id 在 InProgress 已完整拉取 10 人战绩后，经过超过 45 秒短期缓存窗口再经历 Reconnect -> GameStart -> InProgress，
// 应直接复用已有 10 人战绩、段位和标签，额外 SUMMARY 与 RANKED 请求均为 0。
func TestR345P9ReconnectFullTenPlayerReusesAcrossGameStartAndInProgress(t *testing.T) {
	t.Run("KIWI_2400_full_reconnect_cycle_zero_extra_summary", func(t *testing.T) {
		f := new_r345_live_fixture(t, 9154247465, 2400, 12, "KIWI")
		// 首次 InProgress 拉取 10 人完整战绩。
		initial := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")
		if !initial.Available || len(initial.Players) != 10 {
			t.Fatalf("initial InProgress incomplete: available=%v players=%d", initial.Available, len(initial.Players))
		}
		summary_before := f.total_summary_calls()
		ranked_before := f.total_ranked_calls()
		rec_before := f.rec_calls.Load()
		if summary_before < 10 {
			t.Fatalf("expected initial 10 SUMMARY calls, got %d", summary_before)
		}

		// 模拟数分钟后（45s 战绩缓存已过期）断线重连：Reconnect -> GameStart -> InProgress。
		f.expire_short_term_caches()
		for _, phase := range []string{"Reconnect", "GameStart", "InProgress"} {
			got := f.app.cachedGameplayLive(context.Background(), f.client, f.current, phase)
			if !got.Available || got.Phase != phase || len(got.Players) != 10 {
				t.Fatalf("phase %s snapshot invalid: available=%v phase=%q players=%d", phase, got.Available, got.Phase, len(got.Players))
			}
			for _, p := range got.Players {
				if p.HistoryState != "ok" || len(p.RecentGames) == 0 || p.Rank == nil || !p.Taggable {
					t.Fatalf("phase %s player %s lost loaded data: state=%q games=%d rank=%v taggable=%v", phase, p.DisplayName, p.HistoryState, len(p.RecentGames), p.Rank != nil, p.Taggable)
				}
			}
		}

		if got := f.total_summary_calls() - summary_before; got != 0 {
			t.Fatalf("Reconnect->GameStart->InProgress triggered %d extra SUMMARY calls, want 0", got)
		}
		if got := f.total_ranked_calls() - ranked_before; got != 0 {
			t.Fatalf("Reconnect->GameStart->InProgress triggered %d extra RANKED calls, want 0", got)
		}
		if got := f.rec_calls.Load() - rec_before; got != 0 {
			t.Fatalf("Reconnect->GameStart->InProgress triggered %d extra recommendation calls, want 0", got)
		}
	})

	t.Run("Classic_420_pending_positions_still_reuses_ten_players_and_probes_2999", func(t *testing.T) {
		f := new_r345_live_fixture(t, 9154247466, 420, 11, "CLASSIC")
		var probe_ready atomic.Bool
		var probe_calls atomic.Int32
		now := time.Now()
		var clock_mu sync.Mutex
		f.app.liveClientPlayerListNow = func() time.Time {
			clock_mu.Lock()
			defer clock_mu.Unlock()
			return now
		}
		f.app.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
			probe_calls.Add(1)
			if !probe_ready.Load() {
				return nil, http.StatusServiceUnavailable, fmt.Errorf("loading")
			}
			positions := []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}
			rows := make([]map[string]any, 0, 10)
			for i := 0; i < 10; i++ {
				team := "ORDER"
				if i >= 5 {
					team = "CHAOS"
				}
				name := fmt.Sprintf("P9Player%d#CN1", i+1)
				rows = append(rows, map[string]any{
					"riotId":       name,
					"summonerName": name,
					"team":         team,
					"position":     positions[i%5],
				})
			}
			data, _ := json.Marshal(rows)
			return data, http.StatusOK, nil
		}

		// 载入期首次 InProgress：2999 未就绪（live-client-positions pending），已拉取 10 人战绩。
		initial := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")
		if len(initial.Players) != 10 || !gameplayLivePositionsPending(initial) {
			t.Fatalf("expected 10 players with pending positions, got len=%d pending=%v", len(initial.Players), gameplayLivePositionsPending(initial))
		}
		summary_before := f.total_summary_calls()
		ranked_before := f.total_ranked_calls()

		// 过期短期缓存，2999 就绪，经历 Reconnect -> GameStart -> InProgress。
		f.expire_short_term_caches()
		probe_ready.Store(true)
		clock_mu.Lock()
		now = now.Add(liveClientRetryDelay + time.Second)
		clock_mu.Unlock()

		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "Reconnect")
		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "GameStart")
		after_ip := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")

		if len(after_ip.Players) != 10 || gameplayLivePositionsPending(after_ip) {
			t.Fatalf("expected 2999 positions resolved after InProgress reconnect, got len=%d pending=%v", len(after_ip.Players), gameplayLivePositionsPending(after_ip))
		}
		if got := f.total_summary_calls() - summary_before; got != 0 {
			t.Fatalf("Classic reconnect triggered %d extra SUMMARY calls, want 0", got)
		}
		if got := f.total_ranked_calls() - ranked_before; got != 0 {
			t.Fatalf("Classic reconnect triggered %d extra RANKED calls, want 0", got)
		}
	})
}

// TestR345P9ReconnectPartialRosterFetchesOnlyMissingPlayers 验证同一 game_id 首次只有 9 人有战绩
// （第 10 人缺失或战绩请求失败）时，重连回到 InProgress 只补拉真正缺失的第 10 人，绝不对已有 9 人重发 SUMMARY。
func TestR345P9ReconnectPartialRosterFetchesOnlyMissingPlayers(t *testing.T) {
	t.Run("missing_10th_player_added_on_reconnect", func(t *testing.T) {
		f := new_r345_live_fixture(t, 9154247470, 2400, 12, "KIWI")
		// 首次只有 9 名玩家（第 10 名暂未出现在 session 中）。
		missing_player := f.team_two[4]
		missing_puuid := missing_player["puuid"].(string)
		f.team_two = f.team_two[:4]

		initial := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")
		if len(initial.Players) != 9 {
			t.Fatalf("expected 9 initial players, got %d", len(initial.Players))
		}
		summary_before := f.total_summary_calls()
		if summary_before != 9 {
			t.Fatalf("expected 9 initial SUMMARY calls, got %d", summary_before)
		}

		// 过期 45s 缓存，补入第 10 名玩家，并模拟 Reconnect -> GameStart -> InProgress。
		f.expire_short_term_caches()
		f.mu.Lock()
		f.team_two = append(f.team_two, missing_player)
		f.mu.Unlock()

		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "Reconnect")
		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "GameStart")
		final := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")

		if len(final.Players) != 10 {
			t.Fatalf("expected 10 players after missing player recovered, got %d", len(final.Players))
		}
		extra_summary := f.total_summary_calls() - summary_before
		if extra_summary != 1 {
			t.Fatalf("expected exactly 1 extra SUMMARY call for the missing player, got %d (hits=%v)", extra_summary, f.summary_hits)
		}
		f.mu.Lock()
		missing_hits := f.summary_hits[missing_puuid]
		f.mu.Unlock()
		if missing_hits != 1 {
			t.Fatalf("missing player SUMMARY hits = %d, want 1", missing_hits)
		}
	})

	t.Run("failed_player_retried_only_without_refetching_other_nine", func(t *testing.T) {
		f := new_r345_live_fixture(t, 9154247471, 2400, 12, "KIWI")
		failed_puuid := f.team_two[3]["puuid"].(string)
		f.fail_puuids[failed_puuid] = true

		initial := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")
		if len(initial.Players) != 10 {
			t.Fatalf("expected 10 players, got %d", len(initial.Players))
		}
		summary_before := f.total_summary_calls()

		// 过期 45s 缓存，恢复第 9 号玩家 SGP，走 Reconnect -> GameStart -> InProgress。
		f.expire_short_term_caches()
		f.mu.Lock()
		delete(f.fail_puuids, failed_puuid)
		f.mu.Unlock()

		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "Reconnect")
		_ = f.app.cachedGameplayLive(context.Background(), f.client, f.current, "GameStart")
		final := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")

		for _, p := range final.Players {
			if p.HistoryState != "ok" {
				t.Fatalf("player %s history not recovered: state=%q", p.DisplayName, p.HistoryState)
			}
		}
		if extra := f.total_summary_calls() - summary_before; extra != 1 {
			t.Fatalf("expected only 1 extra SUMMARY call for previously failed player, got %d (hits=%v)", extra, f.summary_hits)
		}
	})
}

// TestR345P9ReconnectColdStartStillRecoversFullRoster 验证真正掉线重连（无该 game_id 缓存）
// 或手动刷新（refresh=1）仍完整拉取 10 人数据。
func TestR345P9ReconnectColdStartStillRecoversFullRoster(t *testing.T) {
	f := new_r345_live_fixture(t, 9154247472, 2400, 12, "KIWI")
	// 冷启动直接进入 Reconnect，无本地缓存，必须完整拉取 10 人。
	recovered := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "Reconnect")
	if !recovered.Available || len(recovered.Players) != 10 {
		t.Fatalf("cold Reconnect did not recover full roster: available=%v players=%d", recovered.Available, len(recovered.Players))
	}
	if got := f.total_summary_calls(); got != 10 {
		t.Fatalf("cold Reconnect SUMMARY calls = %d, want 10", got)
	}

	// 手动清理（等价 refresh=1）后回到 InProgress 必须重新拉取。
	f.expire_short_term_caches()
	f.app.clearLiveReconnectSnapshot()
	refreshed := f.app.cachedGameplayLive(context.Background(), f.client, f.current, "InProgress")
	if len(refreshed.Players) != 10 {
		t.Fatalf("manual refresh players = %d, want 10", len(refreshed.Players))
	}
	if got := f.total_summary_calls(); got != 20 {
		t.Fatalf("after clearLiveReconnectSnapshot SUMMARY calls = %d, want 20", got)
	}
}

// TestR345P9PracticeToolDropsStaleHumanTeamTwoAndBackfillsBots 复现真机 12:00:26 UTC 训练模式日志：
// PRACTICETOOL (queue_id=3140) 进入 GameStart / InProgress 时，LCU gameflow/v1/session 的 teamTwo
// 仍残留上一局大乱斗的 5 名真人 PUUID/SummonerID。修复后必须丢弃这些残留真人：
// 1. 不对 5 名残留真人发任何 SGP SUMMARY / RANKED / LCU summoner 请求；
// 2. 载入期从 ChampSelect 快照正常回填 5 名电脑，2999 就绪后正常切换为 2999 权威电脑名单；
// 3. 若玩家本人位于红方（teamTwo）或 teamOne 混有上一局非本人真人，同样只保留本人。
func TestR345P9PracticeToolDropsStaleHumanTeamTwoAndBackfillsBots(t *testing.T) {
	a := r175App(t)
	a.champions = r222OfflineChampions()
	t.Cleanup(func() {
		a.clearLiveReconnectSnapshot()
		a.clear_practice_bot_snapshot()
	})

	self_puuid := fmt.Sprintf("r345practice_self_%030d", 1)
	current := Summoner{PUUID: self_puuid, SummonerID: 9001, GameName: "PracticeSelf", TagLine: "CN1"}
	stale_puuids := make([]string, 5)
	stale_team_two := make([]map[string]any, 5)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("r345stale_aram_%033d", i+1)
		stale_puuids[i] = p
		stale_team_two[i] = map[string]any{
			"puuid":            p,
			"summonerId":       int64(8000 + i + 1),
			"summonerName":     fmt.Sprintf("StaleAram%d", i+1),
			"gameName":         fmt.Sprintf("StaleAram%d", i+1),
			"tagLine":          "CN1",
			"championId":       50 + i,
			"selectedPosition": "NONE",
			"selectedRole":     "NONE",
		}
	}
	stale_ally := map[string]any{
		"puuid":        fmt.Sprintf("r345stale_ally_%033d", 9),
		"summonerId":   int64(8099),
		"summonerName": "StaleAlly",
		"gameName":     "StaleAlly",
		"tagLine":      "CN1",
		"championId":   61,
	}

	var mu sync.Mutex
	summary_by_puuid := new_r345_counter_map()
	ranked_by_puuid := new_r345_counter_map()
	summoner_by_puuid := new_r345_counter_map()
	live_client_ready := false
	now := time.Now()

	lcu_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gameId":            int64(9154335973),
				"queueId":           3140,
				"localPlayerCellId": 0,
				"myTeam": []any{
					map[string]any{"cellId": 0, "puuid": self_puuid, "summonerId": 9001, "gameName": "PracticeSelf", "tagLine": "CN1", "championId": 222},
				},
				"theirTeam": []any{
					map[string]any{"cellId": 5, "puuid": "", "summonerId": 0, "championId": 86, "botDifficulty": "INTERMEDIATE", "spell1Id": 4, "spell2Id": 12},
					map[string]any{"cellId": 6, "puuid": emptyLCUPlayerPUUID, "summonerId": 0, "championId": 64, "botDifficulty": "INTERMEDIATE", "spell1Id": 4, "spell2Id": 11},
					map[string]any{"cellId": 7, "puuid": "", "summonerId": 0, "championId": 103, "summonerName": "九尾妖狐 电脑", "spell1Id": 4, "spell2Id": 14},
					map[string]any{"cellId": 8, "puuid": "", "summonerId": 0, "championId": 110, "botDifficulty": "INTERMEDIATE", "spell1Id": 4, "spell2Id": 7},
					map[string]any{"cellId": 9, "puuid": "", "summonerId": 0, "championId": 99, "botDifficulty": "INTERMEDIATE", "spell1Id": 4, "spell2Id": 3},
				},
			})
		case r.URL.Path == "/lol-lobby/v2/lobby":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gameConfig": map[string]any{"queueId": 3140, "mapId": 11, "gameMode": "PRACTICETOOL"},
			})
		case r.URL.Path == "/lol-gameflow/v1/session":
			// 复现真机：teamOne 包含本人（以及可能残留的非本人），teamTwo 残留上一局 5 名真人。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gameData": map[string]any{
					"gameId": int64(9154335973),
					"queue":  map[string]any{"id": 3140, "mapId": 11, "gameMode": "PRACTICETOOL"},
					"teamOne": []any{
						map[string]any{
							"puuid":            self_puuid,
							"summonerId":       9001,
							"gameName":         "PracticeSelf",
							"tagLine":          "CN1",
							"championId":       222,
							"selectedPosition": "NONE",
							"selectedRole":     "NONE",
						},
						stale_ally,
					},
					"teamTwo": stale_team_two,
				},
				"map": map[string]any{"id": 11, "gameMode": "PRACTICETOOL"},
			})
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			p := filepath.Base(r.URL.Path)
			summoner_by_puuid.inc(p)
			_ = json.NewEncoder(w).Encode(map[string]any{"puuid": p, "gameName": "User", "tagLine": "CN1", "privacy": "PUBLIC"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
			p := filepath.Base(r.URL.Path)
			ranked_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"queues":[]}`))
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
			_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(lcu_server.Close)

	sgp_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/match-history-query/") && strings.HasSuffix(r.URL.Path, "/SUMMARY"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			p := ""
			if len(parts) >= 2 {
				p = parts[len(parts)-2]
			}
			summary_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"games":[]}`))
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			p := filepath.Base(r.URL.Path)
			ranked_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"queues":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sgp_server.Close)

	client := &LCUClient{baseURL: lcu_server.URL, token: "fixture", http: lcu_server.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
	provider := newSGPProvider()
	provider.http = sgp_server.Client()
	provider.serverBases["HN1"] = sgp_server.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess", time.Now(), client

	a.connected = true
	a.lcu = client
	a.sgp = provider
	a.summoner = current
	a.liveClientPlayerListNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	a.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
		mu.Lock()
		ready := live_client_ready
		mu.Unlock()
		if !ready {
			return nil, http.StatusServiceUnavailable, fmt.Errorf("2999 unavailable")
		}
		rows := []map[string]any{
			{"riotId": "PracticeSelf#CN1", "summonerName": "PracticeSelf#CN1", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Jinx", "isBot": false},
			{"summonerName": "德玛西亚之力 电脑", "team": "CHAOS", "position": "TOP", "rawChampionName": "game_character_displayname_Garen", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerTeleport", "传送")},
			{"summonerName": "盲僧 电脑", "team": "CHAOS", "position": "JUNGLE", "rawChampionName": "Character_LeeSin_Name", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerSmite", "惩戒")},
			{"summonerName": "九尾妖狐 电脑", "team": "CHAOS", "position": "MIDDLE", "rawChampionName": "game_character_displayname_Ahri", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerDot", "引燃")},
			{"summonerName": "惩戒之箭 电脑", "team": "CHAOS", "position": "BOTTOM", "rawChampionName": "game_character_displayname_Varus", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerHeal", "治疗")},
			{"summonerName": "光辉女郎 电脑", "team": "CHAOS", "position": "UTILITY", "rawChampionName": "game_character_displayname_Lux", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerExhaust", "虚弱")},
		}
		data, err := json.Marshal(rows)
		return data, http.StatusOK, err
	}

	// 1. ChampSelect 缓存 5 名敌方电脑快照。
	cs := a.loadGameplayLive(context.Background(), client, current, "ChampSelect")
	if !cs.Available {
		t.Fatalf("ChampSelect unavailable")
	}

	// 2. GameStart（2999 未就绪）：必须丢弃残留真人并用 ChampSelect 电脑快照回填 5 名敌方电脑。
	gs := a.loadGameplayLive(context.Background(), client, current, "GameStart")
	if len(gs.Players) != 6 {
		t.Fatalf("GameStart expected 6 players (1 self + 5 snapshot bots), got %d: %+v", len(gs.Players), gs.Players)
	}
	bot_count := 0
	for _, p := range gs.Players {
		if p.IsBot {
			bot_count++
		}
	}
	if bot_count != 5 {
		t.Fatalf("GameStart expected 5 snapshot bots, got %d (players=%+v)", bot_count, gs.Players)
	}

	// 3. 早期 InProgress（2999 未就绪）：依然丢弃残留真人，由快照回填 5 电脑，绝不对残留真人发 SUMMARY/RANKED。
	early_ip := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(early_ip.Players) != 6 || !gameplayLivePositionsPending(early_ip) {
		t.Fatalf("early InProgress expected 6 players + pending positions, got len=%d pending=%v", len(early_ip.Players), gameplayLivePositionsPending(early_ip))
	}
	bot_count = 0
	for _, p := range early_ip.Players {
		if p.IsBot {
			bot_count++
		}
	}
	if bot_count != 5 {
		t.Fatalf("early InProgress expected 5 snapshot bots, got %d", bot_count)
	}

	// 4. 2999 就绪后的 InProgress：准确回填 2999 权威 5 电脑。
	mu.Lock()
	live_client_ready = true
	now = now.Add(liveClientRetryDelay + time.Second)
	mu.Unlock()
	ready_ip := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(ready_ip.Players) != 6 {
		t.Fatalf("ready InProgress expected 6 players, got %d", len(ready_ip.Players))
	}
	enemy_bots := 0
	for _, p := range ready_ip.Players {
		if p.TeamID == 200 {
			if !p.IsBot || p.Position == "" {
				t.Fatalf("expected authoritative 2999 bot on team 200, got %+v", p)
			}
			enemy_bots++
		}
	}
	if enemy_bots != 5 {
		t.Fatalf("expected 5 enemy bots on team 200, got %d", enemy_bots)
	}

	// 校验所有残留真人（teamTwo 5 人 + teamOne 非本人 1 人）的 SUMMARY/RANKED/summoner 请求数全部为 0！
	all_stale := append([]string{}, stale_puuids...)
	all_stale = append(all_stale, stale_ally["puuid"].(string))
	for _, p := range all_stale {
		if summary_by_puuid.get(p) != 0 || ranked_by_puuid.get(p) != 0 || summoner_by_puuid.get(p) != 0 {
			t.Fatalf("stale practice human %s leaked network requests: summary=%d ranked=%d summoner=%d", p, summary_by_puuid.get(p), ranked_by_puuid.get(p), summoner_by_puuid.get(p))
		}
	}
	self_summaries := summary_by_puuid.get(self_puuid)
	if self_summaries != 1 {
		t.Fatalf("expected only 1 SUMMARY call for self across ChampSelect->GameStart->InProgress, got %d", self_summaries)
	}

	// 校验诊断记录了 stale_team_two_dropped。
	events := r90Events(t, a, "stale_team_two_dropped")
	if len(events) == 0 {
		t.Fatalf("expected stale_team_two_dropped diagnostic event for practice tool stale roster")
	}
}

// TestR345P9PracticeToolRedSideKeepsSelfAndDropsStaleTeamOne 验证玩家在训练模式选择红方（teamTwo）时，
// teamOne 中残留的上一局真人被丢弃，仅保留红方本人且不触发残留真人 SUMMARY/RANKED 请求。
func TestR345P9PracticeToolRedSideKeepsSelfAndDropsStaleTeamOne(t *testing.T) {
	a := r175App(t)
	a.champions = r222OfflineChampions()
	t.Cleanup(func() {
		a.clearLiveReconnectSnapshot()
		a.clear_practice_bot_snapshot()
	})

	self_puuid := fmt.Sprintf("r345practice_red_%031d", 1)
	current := Summoner{PUUID: self_puuid, SummonerID: 42, GameName: "RedSelf", TagLine: "CN1"}
	stale_blue_1 := fmt.Sprintf("r345stale_blue_%033d", 1)
	stale_blue_2 := fmt.Sprintf("r345stale_blue_%033d", 2)

	summary_by_puuid := new_r345_counter_map()
	ranked_by_puuid := new_r345_counter_map()

	lcu_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gameData": map[string]any{
					"gameId": int64(9154335999),
					"queue":  map[string]any{"id": 3140, "mapId": 11, "gameMode": "PRACTICETOOL"},
					"teamOne": []any{
						map[string]any{"puuid": stale_blue_1, "summonerId": 101, "gameName": "StaleBlue1", "tagLine": "CN1", "championId": 1},
						map[string]any{"puuid": stale_blue_2, "summonerId": 102, "gameName": "StaleBlue2", "tagLine": "CN1", "championId": 2},
					},
					"teamTwo": []any{
						map[string]any{"puuid": self_puuid, "summonerId": 42, "gameName": "RedSelf", "tagLine": "CN1", "championId": 222},
					},
				},
				"map": map[string]any{"id": 11, "gameMode": "PRACTICETOOL"},
			})
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			p := filepath.Base(r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"puuid": p, "gameName": "RedSelf", "tagLine": "CN1", "privacy": "PUBLIC"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
			p := filepath.Base(r.URL.Path)
			ranked_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"queues":[]}`))
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
			_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(lcu_server.Close)

	sgp_server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/match-history-query/") && strings.HasSuffix(r.URL.Path, "/SUMMARY"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			p := ""
			if len(parts) >= 2 {
				p = parts[len(parts)-2]
			}
			summary_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"games":[]}`))
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			p := filepath.Base(r.URL.Path)
			ranked_by_puuid.inc(p)
			_, _ = w.Write([]byte(`{"queues":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sgp_server.Close)

	client := &LCUClient{baseURL: lcu_server.URL, token: "fixture", http: lcu_server.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
	provider := newSGPProvider()
	provider.http = sgp_server.Client()
	provider.serverBases["HN1"] = sgp_server.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess", time.Now(), client

	a.connected = true
	a.lcu = client
	a.sgp = provider
	a.summoner = current
	a.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("2999 unavailable")
	}

	got := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(got.Players) != 1 || !got.Players[0].IsCurrent || got.Players[0].TeamID != 200 {
		t.Fatalf("expected only red-side self on team 200, got %+v", got.Players)
	}
	for _, p := range []string{stale_blue_1, stale_blue_2} {
		if summary_by_puuid.get(p) != 0 || ranked_by_puuid.get(p) != 0 {
			t.Fatalf("stale blue human %s leaked requests: summary=%d ranked=%d", p, summary_by_puuid.get(p), ranked_by_puuid.get(p))
		}
	}
}
