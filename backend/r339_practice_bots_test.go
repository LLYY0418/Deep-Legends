package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func r339_json_response(value any, status int) *http.Response {
	data, _ := json.Marshal(value)
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(string(data))),
	}
}

func r339_spell_payload(raw_one, display_one, raw_two, display_two string) map[string]any {
	return map[string]any{
		"summonerSpellOne": map[string]any{
			"rawDisplayName": raw_one,
			"displayName":    display_one,
		},
		"summonerSpellTwo": map[string]any{
			"rawDisplayName": raw_two,
			"displayName":    display_two,
		},
	}
}

// TestR339_practice_tool_live_client_bots_in_progress 验证训练模式（3140/PRACTICETOOL）
// 在 LCU teamTwo 为空、2999 返回 1 真人 + 5 敌方电脑时，InProgress 返回完整 6 人名单，
// 含准确 ChampionID、规范化 Position、召唤师技能、IsBot=true 与非 HIDDEN 展示名称，且不触发电脑战绩请求。
func TestR339_practice_tool_live_client_bots_in_progress(t *testing.T) {
	a := r175App(t)
	a.champions = r222OfflineChampions()
	t.Cleanup(func() { a.clear_practice_bot_snapshot() })

	self_puuid := r161Ref(0)
	current := Summoner{PUUID: self_puuid, GameName: "MidMain", TagLine: "CN1"}

	var summoner_calls atomic.Int32
	var history_calls atomic.Int32
	var ranked_calls atomic.Int32
	var playerlist_calls atomic.Int32

	client := &LCUClient{baseURL: "http://lcu.local", token: "test", region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
	client.http = &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			return r339_json_response(map[string]any{
				"phase": "InProgress",
				"gameData": map[string]any{
					"gameId": 9150826033,
					"queue": map[string]any{
						"id":       3140,
						"mapId":    11,
						"gameMode": "PRACTICETOOL",
					},
					"teamOne": []any{
						map[string]any{
							"puuid":            self_puuid,
							"gameName":         "MidMain",
							"tagLine":          "CN1",
							"championId":       134, // 暗黑元首 辛德拉
							"selectedPosition": "OTHER",
							"spell1Id":         4,
							"spell2Id":         14,
						},
					},
					"teamTwo": []any{},
				},
			}, http.StatusOK), nil
		case r.URL.Path == "/lol-summoner/v2/summoners/puuid/"+self_puuid:
			summoner_calls.Add(1)
			return r339_json_response(map[string]any{"puuid": self_puuid, "gameName": "MidMain", "tagLine": "CN1"}, http.StatusOK), nil
		case strings.Contains(r.URL.Path, "/lol-match-history/"):
			history_calls.Add(1)
			return r339_json_response(map[string]any{"games": map[string]any{"games": []any{}}}, http.StatusOK), nil
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			ranked_calls.Add(1)
			return r339_json_response(map[string]any{"queues": []any{}}, http.StatusOK), nil
		default:
			return r339_json_response(map[string]any{}, http.StatusNotFound), nil
		}
	})}

	var clock_mu sync.Mutex
	now := time.Now()
	a.liveClientPlayerListNow = func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return now
	}
	a.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
		playerlist_calls.Add(1)
		rows := []map[string]any{
			{
				"riotId":          "MidMain#CN1",
				"riotIdGameName":  "MidMain",
				"riotIdTagLine":   "CN1",
				"summonerName":    "MidMain#CN1",
				"team":            "ORDER",
				"position":        "OTHER",
				"championName":    "暗黑元首",
				"rawChampionName": "game_character_displayname_Syndra",
				"isBot":           false,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerDot_DisplayName", "引燃"),
			},
			{
				"summonerName":    "德玛西亚之力 电脑",
				"team":            "CHAOS",
				"position":        "TOP",
				"championName":    "德玛西亚之力",
				"rawChampionName": "game_character_displayname_Garen",
				"isBot":           true,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerTeleport_DisplayName", "传送"),
			},
			{
				"summonerName":    "",
				"team":            "CHAOS",
				"position":        "JUNGLE",
				"championName":    "盲僧",
				"rawChampionName": "Character_LeeSin_Name",
				"isBot":           true,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerSmite_DisplayName", "惩戒"),
			},
			{
				"summonerName":    "九尾妖狐 电脑",
				"team":            "CHAOS",
				"position":        "MIDDLE",
				"championName":    "九尾妖狐",
				"rawChampionName": "game_character_displayname_Ahri",
				"isBot":           true,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerDot_DisplayName", "引燃"),
			},
			{
				"summonerName":    "惩戒之箭 电脑",
				"team":            "CHAOS",
				"position":        "BOTTOM",
				"championName":    "惩戒之箭",
				"rawChampionName": "game_character_displayname_Varus",
				"isBot":           true,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerHeal_DisplayName", "治疗术"),
			},
			{
				"summonerName":    "光辉女郎 电脑",
				"team":            "CHAOS",
				"position":        "UTILITY",
				"championName":    "光辉女郎",
				"rawChampionName": "",
				"isBot":           true,
				"summonerSpells":  r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "GeneratedTip_SummonerSpell_SummonerExhaust_DisplayName", "虚弱"),
			},
		}
		data, err := json.Marshal(rows)
		return data, http.StatusOK, err
	}

	response := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if !response.Available || len(response.Players) != 6 {
		t.Fatalf("expected 6 players in practice tool, got available=%v len=%d players=%+v", response.Available, len(response.Players), response.Players)
	}

	team_counts := map[int64]int{}
	bots_by_champ := map[int64]gameplayLivePlayer{}
	var human gameplayLivePlayer
	for _, p := range response.Players {
		team_counts[p.TeamID]++
		if p.IsBot {
			bots_by_champ[p.ChampionID] = p
		} else {
			human = p
		}
	}
	if team_counts[100] != 1 || team_counts[200] != 5 {
		t.Fatalf("team counts = %v, want 100:1 and 200:5", team_counts)
	}
	if !human.IsCurrent || human.ChampionID != 134 || human.IsBot {
		t.Fatalf("human player corrupted: %+v", human)
	}

	want_bots := []struct {
		champ_id  int64
		pos       string
		spell1    int64
		spell2    int64
		want_name string
	}{
		{86, "top", 4, 12, "德玛西亚之力 电脑"},
		{64, "jungle", 4, 11, "电脑 · 盲僧"},
		{103, "mid", 4, 14, "九尾妖狐 电脑"},
		{110, "adc", 4, 7, "惩戒之箭 电脑"},
		{99, "support", 4, 3, "光辉女郎 电脑"},
	}
	for _, want := range want_bots {
		bot, ok := bots_by_champ[want.champ_id]
		if !ok {
			t.Fatalf("missing bot champion %d in %+v", want.champ_id, bots_by_champ)
		}
		if !bot.IsBot || !bot.ChampionLocked || bot.IsAlly || bot.IsCurrent || bot.TeamID != 200 {
			t.Fatalf("bot %d flags mismatch: %+v", want.champ_id, bot)
		}
		if bot.Hidden || bot.IdentityUnresolved || bot.PlayerRef != "" || bot.HistoryState != "unavailable" {
			t.Fatalf("bot %d identity/history flags mismatch: %+v", want.champ_id, bot)
		}
		if bot.Position != want.pos {
			t.Fatalf("bot %d position = %q, want %q", want.champ_id, bot.Position, want.pos)
		}
		if bot.Spell1ID != want.spell1 || bot.Spell2ID != want.spell2 {
			t.Fatalf("bot %d spells = (%d,%d), want (%d,%d)", want.champ_id, bot.Spell1ID, bot.Spell2ID, want.spell1, want.spell2)
		}
		if bot.DisplayName != want.want_name {
			t.Fatalf("bot %d displayName = %q, want %q", want.champ_id, bot.DisplayName, want.want_name)
		}
	}

	// 验证 JSON 序列化携带 isBot，且真人不输出 isBot（omitempty）。
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(encoded), `"isBot":true`) != 5 {
		t.Fatalf("expected 5 serialized isBot:true entries, payload=%s", string(encoded))
	}

	// 仅应对 1 名真人发 LCU 资料/战绩/排位请求，绝不对 5 名电脑发请求。
	if summoner_calls.Load() != 1 || history_calls.Load() != 1 || ranked_calls.Load() != 1 {
		t.Fatalf("unexpected LCU fan-out for bots: summoner=%d history=%d ranked=%d", summoner_calls.Load(), history_calls.Load(), ranked_calls.Load())
	}

	// 在重试冷却窗口内再次刷新不应丢失电脑名单（liveClientProbe.Succeeded 保持稳定）。
	second := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(second.Players) != 6 || playerlist_calls.Load() != 1 {
		t.Fatalf("second refresh within cooldown flickered: players=%d playerlist_calls=%d", len(second.Players), playerlist_calls.Load())
	}
}

// TestR339_practice_tool_champ_select_snapshot_loading_fallback 验证 2999 尚未启动的载入期
// （GameStart 与早期 InProgress），能够从同 gameID 的 ChampSelect 电脑快照无缝回填 5 名电脑并完成 5v5 分路推断；
// 当 2999 就绪后无缝切换为 2999 数据；换局或离开对局后旧快照被清空不串台。
func TestR339_practice_tool_champ_select_snapshot_loading_fallback(t *testing.T) {
	a := r175App(t)
	a.champions = r222OfflineChampions()
	t.Cleanup(func() { a.clear_practice_bot_snapshot() })

	self_puuid := r161Ref(2)
	current := Summoner{PUUID: self_puuid, GameName: "PracticeUser", TagLine: "CN1"}

	var state_mu sync.Mutex
	active_game_id := int64(9150826033)
	live_client_ready := false
	now := time.Now()

	a.liveClientPlayerListNow = func() time.Time {
		state_mu.Lock()
		defer state_mu.Unlock()
		return now
	}
	a.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
		state_mu.Lock()
		ready := live_client_ready
		state_mu.Unlock()
		if !ready {
			return nil, http.StatusServiceUnavailable, fmt.Errorf("2999 not started")
		}
		rows := []map[string]any{
			{
				"riotId":          "PracticeUser#CN1",
				"summonerName":    "PracticeUser#CN1",
				"team":            "ORDER",
				"position":        "OTHER",
				"championName":    "暗黑元首",
				"rawChampionName": "game_character_displayname_Syndra",
				"isBot":           false,
			},
			{"summonerName": "诺手电脑", "team": "CHAOS", "position": "TOP", "rawChampionName": "game_character_displayname_Darius", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerTeleport", "传送")},
			{"summonerName": "盲僧电脑", "team": "CHAOS", "position": "JUNGLE", "rawChampionName": "game_character_displayname_LeeSin", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerSmite", "惩戒")},
			{"summonerName": "阿狸电脑", "team": "CHAOS", "position": "MIDDLE", "rawChampionName": "game_character_displayname_Ahri", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerDot", "引燃")},
			{"summonerName": "韦鲁斯电脑", "team": "CHAOS", "position": "BOTTOM", "rawChampionName": "game_character_displayname_Varus", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerHeal", "治疗")},
			{"summonerName": "锤石电脑", "team": "CHAOS", "position": "UTILITY", "rawChampionName": "game_character_displayname_Thresh", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerExhaust", "虚弱")},
		}
		data, err := json.Marshal(rows)
		return data, http.StatusOK, err
	}

	client := &LCUClient{baseURL: "http://lcu.local", token: "test", region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
	client.http = &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		state_mu.Lock()
		gid := active_game_id
		state_mu.Unlock()
		switch {
		case r.URL.Path == "/lol-champ-select/v1/session":
			return r339_json_response(map[string]any{
				"gameId":            gid,
				"queueId":           3140,
				"localPlayerCellId": 0,
				"myTeam": []any{
					map[string]any{"cellId": 0, "puuid": self_puuid, "summonerId": 1001, "gameName": "PracticeUser", "tagLine": "CN1", "championId": 134},
				},
				"theirTeam": []any{
					map[string]any{"cellId": 5, "puuid": "", "summonerId": 0, "championId": 122, "botDifficulty": "INTERMEDIATE", "spell1Id": 4, "spell2Id": 12},
					map[string]any{"cellId": 6, "puuid": emptyLCUPlayerPUUID, "summonerId": 0, "championId": 64, "spell1Id": 4, "spell2Id": 11},
					map[string]any{"cellId": 7, "puuid": "", "summonerId": 0, "championId": 103, "summonerName": "九尾妖狐（电脑）", "spell1Id": 4, "spell2Id": 14},
					map[string]any{"cellId": 8, "puuid": "", "summonerId": 0, "championId": 110, "botDifficulty": "RSINTERMEDIATE", "spell1Id": 4, "spell2Id": 7},
					map[string]any{"cellId": 9, "puuid": "", "summonerId": 0, "championId": 412, "spell1Id": 4, "spell2Id": 3},
				},
			}, http.StatusOK), nil
		case r.URL.Path == "/lol-lobby/v2/lobby":
			return r339_json_response(map[string]any{
				"gameConfig": map[string]any{"queueId": 3140, "mapId": 11, "gameMode": "PRACTICETOOL"},
			}, http.StatusOK), nil
		case r.URL.Path == "/lol-gameflow/v1/session":
			return r339_json_response(map[string]any{
				"gameData": map[string]any{
					"gameId": gid,
					"queue":  map[string]any{"id": 3140, "mapId": 11, "gameMode": "PRACTICETOOL"},
					"teamOne": []any{
						map[string]any{"puuid": self_puuid, "gameName": "PracticeUser", "tagLine": "CN1", "championId": 134, "selectedPosition": "OTHER"},
					},
					"teamTwo": []any{},
				},
			}, http.StatusOK), nil
		case r.URL.Path == "/lol-summoner/v2/summoners/puuid/"+self_puuid:
			return r339_json_response(map[string]any{"puuid": self_puuid, "gameName": "PracticeUser", "tagLine": "CN1"}, http.StatusOK), nil
		case strings.Contains(r.URL.Path, "/lol-match-history/"):
			return r339_json_response(map[string]any{"games": map[string]any{"games": []any{}}}, http.StatusOK), nil
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			return r339_json_response(map[string]any{"queues": []any{}}, http.StatusOK), nil
		default:
			return r339_json_response(map[string]any{}, http.StatusNotFound), nil
		}
	})}

	// 阶段 1：选人阶段记录 5 名电脑快照。
	cs_resp := a.loadGameplayLive(context.Background(), client, current, "ChampSelect")
	if !cs_resp.Available {
		t.Fatalf("ChampSelect unavailable: %+v", cs_resp)
	}

	// 阶段 2：进入 GameStart（2999 尚未启动），应由同 gameID 快照回填 5 名电脑并推断五分路。
	gs_resp := a.loadGameplayLive(context.Background(), client, current, "GameStart")
	if len(gs_resp.Players) != 6 {
		t.Fatalf("GameStart expected 6 players from ChampSelect bot snapshot, got %d: %+v", len(gs_resp.Players), gs_resp.Players)
	}
	inferred_lanes := map[int64]string{}
	for _, p := range gs_resp.Players {
		if p.TeamID == 200 {
			if !p.IsBot || !p.ChampionLocked || p.HistoryState != "unavailable" || p.Hidden {
				t.Fatalf("GameStart snapshot bot invalid: %+v", p)
			}
			inferred_lanes[p.ChampionID] = p.InferredPosition
		}
	}
	want_inferred := map[int64]string{122: "top", 64: "jungle", 103: "mid", 110: "adc", 412: "support"}
	for champ_id, want_lane := range want_inferred {
		if inferred_lanes[champ_id] != want_lane {
			t.Fatalf("GameStart bot %d inferredPosition = %q, want %q", champ_id, inferred_lanes[champ_id], want_lane)
		}
	}

	// 阶段 3：刚进 InProgress 但 2999 返回 503，仍由快照无缝回填且保持 live-client-positions pending 以便前端继续轮询。
	early_ip := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(early_ip.Players) != 6 || !gameplayLivePositionsPending(early_ip) {
		t.Fatalf("early InProgress expected 6 players + pending positions, got len=%d pending=%v", len(early_ip.Players), gameplayLivePositionsPending(early_ip))
	}

	// 阶段 4：2999 就绪后切为精确 2999 名单且不重复追加。
	state_mu.Lock()
	live_client_ready = true
	now = now.Add(liveClientRetryDelay + time.Second)
	state_mu.Unlock()
	ready_ip := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(ready_ip.Players) != 6 {
		t.Fatalf("InProgress with 2999 ready expected 6 players, got %d", len(ready_ip.Players))
	}
	if ready_ip.Players[1].Position != "top" || ready_ip.Players[1].DisplayName != "诺手电脑" {
		t.Fatalf("expected 2999 authoritative bot data, got %+v", ready_ip.Players[1])
	}

	// 阶段 5：换局（新 gameID 且 2999 未就绪），旧局快照必须被清空，不得串入新局。
	state_mu.Lock()
	active_game_id = 9150826034
	live_client_ready = false
	now = now.Add(liveClientRetryDelay + time.Second)
	state_mu.Unlock()
	next_game := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(next_game.Players) != 1 {
		t.Fatalf("stale bot snapshot leaked into new gameID: got %d players", len(next_game.Players))
	}

	// 阶段 6：离开对局清空快照缓存。
	a.remember_practice_bot_snapshot(9150826035, []practice_bot_snapshot_entry{{team_id: 200, champion_id: 110}})
	a.loadGameplayLive(context.Background(), client, current, "EndOfGame")
	if remaining := a.read_practice_bot_snapshot(9150826035); len(remaining) != 0 {
		t.Fatalf("EndOfGame did not clear practice bot snapshot: %+v", remaining)
	}
}

// TestR339_custom_game_red_side_and_other_position_both_teams_inference 验证自定义对局中：
// 1. 本人在红方（TeamID=200, CHAOS）时队伍映射正确翻转（CHAOS 友方电脑→200/IsAlly=true，ORDER 敌方电脑→100/IsAlly=false）；
// 2. 所有玩家在 2999 中位置为 "" / "OTHER" 时，usable 判定依然放行，且 Position 置空后经 R337 5v5 分路推断补齐双方五路对位。
func TestR339_custom_game_red_side_and_other_position_both_teams_inference(t *testing.T) {
	a := r175App(t)
	a.champions = r222OfflineChampions()
	t.Cleanup(func() { a.clear_practice_bot_snapshot() })

	self_puuid := r161Ref(5)
	current := Summoner{PUUID: self_puuid, GameName: "RedMid", TagLine: "CN1"}

	client := &LCUClient{baseURL: "http://lcu.local", token: "test", region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
	client.http = &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			return r339_json_response(map[string]any{
				"gameData": map[string]any{
					"gameId":       9150827001,
					"isCustomGame": true,
					"queue":        map[string]any{"id": 3130, "mapId": 11, "gameMode": "CLASSIC"},
					"teamOne":      []any{},
					"teamTwo": []any{
						map[string]any{"puuid": self_puuid, "gameName": "RedMid", "tagLine": "CN1", "championId": 134, "selectedPosition": "MIDDLE"},
					},
				},
			}, http.StatusOK), nil
		case r.URL.Path == "/lol-summoner/v2/summoners/puuid/"+self_puuid:
			return r339_json_response(map[string]any{"puuid": self_puuid, "gameName": "RedMid", "tagLine": "CN1"}, http.StatusOK), nil
		case strings.Contains(r.URL.Path, "/lol-match-history/"):
			return r339_json_response(map[string]any{"games": map[string]any{"games": []any{}}}, http.StatusOK), nil
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			return r339_json_response(map[string]any{"queues": []any{}}, http.StatusOK), nil
		default:
			return r339_json_response(map[string]any{}, http.StatusNotFound), nil
		}
	})}

	// 故意让全部 10 人的 position 为 ""（PositionByIdentity 为空），验证训练/自定义 usable 放行与 OTHER/空串重推断。
	a.liveClientPlayerList = func(context.Context) ([]byte, int, error) {
		rows := []map[string]any{
			// 红方 CHAOS：真人中单辛德拉 + 4 友方电脑
			{"riotId": "RedMid#CN1", "summonerName": "RedMid#CN1", "team": "CHAOS", "position": "", "rawChampionName": "game_character_displayname_Syndra", "isBot": false},
			{"summonerName": "友方上单电脑", "team": "CHAOS", "position": "", "rawChampionName": "game_character_displayname_Fiora", "isBot": true},
			{"summonerName": "友方打野电脑", "team": "CHAOS", "position": "", "rawChampionName": "game_character_displayname_JarvanIV", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerSmite", "惩戒")},
			{"summonerName": "友方下路电脑", "team": "CHAOS", "position": "", "rawChampionName": "game_character_displayname_Jinx", "isBot": true},
			{"summonerName": "友方辅助电脑", "team": "CHAOS", "position": "", "rawChampionName": "game_character_displayname_Lulu", "isBot": true},
			// 蓝方 ORDER：5 敌方电脑，其中 position 为 OTHER 应被置空并走 R337 推断
			{"summonerName": "敌方上单电脑", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Darius", "isBot": true},
			{"summonerName": "敌方打野电脑", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Jinx", "isBot": true, "summonerSpells": r339_spell_payload("SummonerFlash", "闪现", "SummonerSmite", "惩戒")},
			{"summonerName": "敌方中单电脑", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Ahri", "isBot": true},
			{"summonerName": "敌方下路电脑", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Varus", "isBot": true},
			{"summonerName": "敌方辅助电脑", "team": "ORDER", "position": "OTHER", "rawChampionName": "game_character_displayname_Thresh", "isBot": true},
		}
		data, err := json.Marshal(rows)
		return data, http.StatusOK, err
	}

	resp := a.loadGameplayLive(context.Background(), client, current, "InProgress")
	if len(resp.Players) != 10 {
		t.Fatalf("expected 10 players in custom 5v5, got %d: %+v", len(resp.Players), resp.Players)
	}
	ally_inferred := map[int64]string{}
	enemy_inferred := map[int64]string{}
	for _, p := range resp.Players {
		if p.IsCurrent {
			if p.TeamID != 200 || p.InferredPosition != "" {
				t.Fatalf("human red-side self altered: %+v", p)
			}
			continue
		}
		if !p.IsBot || p.Position != "" {
			t.Fatalf("custom OTHER/empty bot must have IsBot=true and empty Position: %+v", p)
		}
		if p.TeamID == 200 {
			if !p.IsAlly {
				t.Fatalf("CHAOS ally bot must have IsAlly=true: %+v", p)
			}
			ally_inferred[p.ChampionID] = p.InferredPosition
		} else if p.TeamID == 100 {
			if p.IsAlly {
				t.Fatalf("ORDER enemy bot must have IsAlly=false: %+v", p)
			}
			enemy_inferred[p.ChampionID] = p.InferredPosition
		}
	}
	// 敌方金克丝携带惩戒，R337 应将其钉死为 jungle，其余四路无冲突补全。
	want_enemy := map[int64]string{122: "top", 222: "jungle", 103: "mid", 110: "adc", 412: "support"}
	for champ_id, want_lane := range want_enemy {
		if enemy_inferred[champ_id] != want_lane {
			t.Fatalf("enemy bot %d inferredPosition = %q, want %q (all=%v)", champ_id, enemy_inferred[champ_id], want_lane, enemy_inferred)
		}
	}
	// 友方 4 名电脑配合真人中单辛德拉，应无冲突推断出上/野/下/辅四路。
	want_ally := map[int64]string{114: "top", 59: "jungle", 222: "adc", 117: "support"}
	for champ_id, want_lane := range want_ally {
		if ally_inferred[champ_id] != want_lane {
			t.Fatalf("ally bot %d inferredPosition = %q, want %q (all=%v)", champ_id, ally_inferred[champ_id], want_lane, ally_inferred)
		}
	}
}

// TestR339_scope_gate_excludes_non_practice_and_custom_queues 验证电脑回填作用域严格隔离，
// 绝不影响排位、匹配、人机（830~890）、大乱斗、海斗、斗魂与云顶之弈。
func TestR339_scope_gate_excludes_non_practice_and_custom_queues(t *testing.T) {
	allowed := []struct {
		name      string
		queue_id  int64
		map_id    int64
		game_mode string
		is_custom bool
	}{
		{"practice_3140", 3140, 11, "PRACTICETOOL", false},
		{"practice_mode_only", 0, 11, "PRACTICETOOL", false},
		{"custom_3130", 3130, 11, "CLASSIC", false},
		{"custom_queue_0", 0, 11, "CLASSIC", false},
		{"custom_flag_3100", 3100, 11, "CLASSIC", true},
	}
	for _, tc := range allowed {
		if !is_practice_or_custom_bot_scope(tc.queue_id, tc.map_id, tc.game_mode, tc.is_custom) {
			t.Errorf("%s should be eligible for practice/custom bot backfill", tc.name)
		}
	}

	excluded := []struct {
		name      string
		queue_id  int64
		map_id    int64
		game_mode string
		is_custom bool
	}{
		{"solo_420", 420, 11, "CLASSIC", false},
		{"flex_440", 440, 11, "CLASSIC", false},
		{"draft_400", 400, 11, "CLASSIC", false},
		{"blind_430", 430, 11, "CLASSIC", false},
		{"quickplay_480", 480, 11, "CLASSIC", false},
		{"swiftplay_490", 490, 11, "CLASSIC", false},
		{"coop_830", 830, 11, "CLASSIC", false},
		{"coop_840", 840, 11, "CLASSIC", false},
		{"coop_850", 850, 11, "CLASSIC", false},
		{"coop_860", 860, 11, "CLASSIC", false},
		{"coop_870", 870, 11, "CLASSIC", false},
		{"coop_880", 880, 11, "CLASSIC", false},
		{"coop_890", 890, 11, "CLASSIC", false},
		{"aram_450", 450, 12, "ARAM", false},
		{"hextech_2400", 2400, 12, "KIWI", false},
		{"arena_1700", 1700, 30, "CHERRY", false},
		{"arena_1750", 1750, 30, "CHERRY", false},
		{"custom_aram_map12", 0, 12, "ARAM", true},
		{"custom_arena_map30", 0, 30, "CHERRY", true},
		{"tft", 0, 0, "TFT", false},
	}
	for _, tc := range excluded {
		if is_practice_or_custom_bot_scope(tc.queue_id, tc.map_id, tc.game_mode, tc.is_custom) {
			t.Errorf("%s must NOT be eligible for practice/custom bot backfill", tc.name)
		}
	}
}

// TestR339_champion_key_and_summoner_spell_parsers 验证 2999 原始英雄键、中英文英雄名与召唤师技能解析。
func TestR339_champion_key_and_summoner_spell_parsers(t *testing.T) {
	a := &app{}
	names := bundledChampionNames()

	cases := []struct {
		raw_name  string
		disp_name string
		want_id   int64
	}{
		{"game_character_displayname_Varus", "", 110},
		{"Character_Varus_Name", "", 110},
		{"game_character_displayname_MonkeyKing", "", 62},
		{"Character_KSante_Name", "", 897},
		{"character_name_LeeSin", "", 64},
		{"", "Wukong", 62},
		{"", "Dr. Mundo", 36},
		{"", "惩戒之箭", 110},
		{"", "暗黑元首", 134},
	}
	for _, tc := range cases {
		if got := a.resolve_live_client_bot_champion_id(tc.raw_name, tc.disp_name, names); got != tc.want_id {
			t.Errorf("resolve(%q, %q) = %d, want %d", tc.raw_name, tc.disp_name, got, tc.want_id)
		}
	}

	s1, s2 := parse_live_client_summoner_spell_ids(map[string]any{
		"summonerSpells": r339_spell_payload("GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "闪现", "S5_SummonerSmitePlayerGanker", "惩戒"),
	})
	if s1 != 4 || s2 != 11 {
		t.Fatalf("parsed spells = (%d,%d), want (4,11)", s1, s2)
	}
}
