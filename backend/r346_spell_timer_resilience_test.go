package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r346ErrorLiveClient struct {
	mu           sync.Mutex
	stats        spellTimerGameStats
	statsErr     error
	players      []spellTimerLivePlayer
	playersErr   error
	rosterServed bool
}

func (c *r346ErrorLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.statsErr != nil {
		return spellTimerGameStats{}, c.statsErr
	}
	return c.stats, nil
}

func (c *r346ErrorLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rosterServed && c.playersErr != nil {
		return nil, c.playersErr
	}
	c.rosterServed = true
	out := make([]spellTimerLivePlayer, len(c.players))
	copy(out, c.players)
	return out, nil
}

func (c *r346ErrorLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	return "Me#KR1", nil
}

// r346RecordingRasterizer 在正常光栅化的同时并发安全地记录所有渲染过的字符串，便于断言展示文案。
type r346RecordingRasterizer struct {
	mu    sync.Mutex
	texts []string
}

func (r *r346RecordingRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	return (spellTimerFakeRasterizer{}).Measure(text, style)
}

func (r *r346RecordingRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	r.mu.Lock()
	r.texts = append(r.texts, text)
	r.mu.Unlock()
	return (spellTimerFakeRasterizer{}).Rasterize(text, style)
}

func (r *r346RecordingRasterizer) ResetAndSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.texts...)
	r.texts = nil
	return out
}

func (r *r346RecordingRasterizer) Snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...)
}

func r346HasVisiblePixels(frame *spellTimerOverlayFrame) bool {
	if frame == nil || frame.Width <= 0 || frame.Height <= 0 || len(frame.BGRA) < frame.Width*frame.Height*4 {
		return false
	}
	nonTransparent := 0
	bright := 0
	for i := 0; i+3 < len(frame.BGRA); i += 4 {
		b, g, r, a := frame.BGRA[i], frame.BGRA[i+1], frame.BGRA[i+2], frame.BGRA[i+3]
		if a > 20 {
			nonTransparent++
			if int(r)+int(g)+int(b) > 120 {
				bright++
			}
		}
	}
	return nonTransparent > 100 && bright > 20
}

type r346FaultMode string

const (
	r346FaultOK            r346FaultMode = "ok"
	r346Fault404           r346FaultMode = "404"
	r346Fault500           r346FaultMode = "500"
	r346FaultReset         r346FaultMode = "reset"
	r346FaultBadJSON       r346FaultMode = "bad_json"
	r346FaultTypeLenient   r346FaultMode = "type_lenient"
	r346FaultTypeMalformed r346FaultMode = "type_malformed"
)

// r346Fake2999Server 提供真实本地 HTTPS（TLS）假 2999 服务，支持逐接口注入 5 类故障与慢 eventdata。
type r346Fake2999Server struct {
	srv *httptest.Server

	mu            sync.Mutex
	statsMode     r346FaultMode
	playersMode   r346FaultMode
	allDataMode   r346FaultMode
	eventMode     r346FaultMode
	eventDelay    time.Duration
	gameTime      float64
	rosterServed  bool
	failAfterBoot bool // true 时允许首次拉取玩家名单建会话，之后按 playersMode 注入故障

	statsHits   atomic.Int32
	playersHits atomic.Int32
	allDataHits atomic.Int32
	eventHits   atomic.Int32
}

func newR346Fake2999Server(t *testing.T, gameTime float64) *r346Fake2999Server {
	t.Helper()
	f := &r346Fake2999Server{
		statsMode:   r346FaultOK,
		playersMode: r346FaultOK,
		allDataMode: r346FaultOK,
		eventMode:   r346FaultOK,
		gameTime:    gameTime,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/liveclientdata/gamestats", f.handleGameStats)
	mux.HandleFunc("/liveclientdata/playerlist", f.handlePlayerList)
	mux.HandleFunc("/liveclientdata/allgamedata", f.handleAllGameData)
	mux.HandleFunc("/liveclientdata/activeplayername", f.handleActivePlayerName)
	mux.HandleFunc("/liveclientdata/eventdata", f.handleEventData)
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *r346Fake2999Server) URL() string {
	return f.srv.URL
}

func (f *r346Fake2999Server) SetModes(stats, players, allData r346FaultMode, failAfterBoot bool) {
	f.mu.Lock()
	f.statsMode = stats
	f.playersMode = players
	f.allDataMode = allData
	f.failAfterBoot = failAfterBoot
	f.rosterServed = false
	f.mu.Unlock()
}

func (f *r346Fake2999Server) SetGameTime(gt float64) {
	f.mu.Lock()
	f.gameTime = gt
	f.mu.Unlock()
}

func (f *r346Fake2999Server) SetEventDelay(d time.Duration) {
	f.mu.Lock()
	f.eventDelay = d
	f.mu.Unlock()
}

func r346ResetConn(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "reset", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

func r346NormalPlayersJSON() string {
	return `[
		{"riotId":"SecretSelf#KR1","summonerName":"SecretSelf","team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","level":11,"position":"MIDDLE","items":[],"runes":{"keystone":{"id":8112},"primaryRuneTree":{"id":8100},"secondaryRuneTree":{"id":8200}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerDot"}}},
		{"riotId":"SecretEnemyTop#KR1","summonerName":"SecretEnemyTop","team":"CHAOS","championName":"Garen","rawChampionName":"game_character_displayname_Garen","level":11,"position":"TOP","items":[{"itemID":3158}],"runes":{"keystone":{"id":8010},"primaryRuneTree":{"id":8400},"secondaryRuneTree":{"id":8000}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerTeleport"}}},
		{"riotId":"SecretEnemyMid#KR1","summonerName":"SecretEnemyMid","team":"CHAOS","championName":"Lux","rawChampionName":"game_character_displayname_Lux","level":11,"position":"MIDDLE","items":[],"runes":{"keystone":{"id":8229},"primaryRuneTree":{"id":8200},"secondaryRuneTree":{"id":8300}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerDot"}}}
	]`
}

func r346LenientPlayersJSON() string {
	// 混合多种单字段/单玩家类型异常：字符串 level、非数组 items、null 玩家元素，绝不能作废其他玩家
	return `[
		{"riotId":"SecretSelf#KR1","team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","level":"11","position":"MIDDLE","items":"broken","runes":"broken","summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerDot"}}},
		null,
		"not-an-object",
		{"riotId":"SecretEnemyTop#KR1","team":"CHAOS","championName":"Garen","rawChampionName":"game_character_displayname_Garen","level":"11","position":"TOP","items":[{"itemID":"3158"},{"itemID":"bad"}],"runes":{"keystone":{"id":"8010"},"primaryRuneTree":{"id":8400},"secondaryRuneTree":{"id":8000}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerTeleport"}}},
		{"riotId":"SecretEnemyMid#KR1","team":"CHAOS","championName":"Lux","rawChampionName":"game_character_displayname_Lux","level":11,"position":"MIDDLE","items":[],"runes":{"keystone":{"id":8229},"primaryRuneTree":{"id":8200},"secondaryRuneTree":{"id":8300}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerDot"}}}
	]`
}

func (f *r346Fake2999Server) handleGameStats(w http.ResponseWriter, r *http.Request) {
	f.statsHits.Add(1)
	f.mu.Lock()
	mode := f.statsMode
	gt := f.gameTime
	f.mu.Unlock()

	switch mode {
	case r346Fault404:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"RAW_BODY_SECRET_404","player":"SecretEnemyTop#KR1"}`))
	case r346Fault500:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"RAW_BODY_SECRET_500","player":"SecretEnemyTop#KR1"}`))
	case r346FaultReset:
		r346ResetConn(w)
	case r346FaultBadJSON:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"gameTime": broken_RAW_BODY_SECRET`))
	case r346FaultTypeLenient:
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"gameMode":123,"gameTime":"%.1f","mapName":true,"mapNumber":"11"}`, gt)
	case r346FaultTypeMalformed:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"gameMode":"CLASSIC","gameTime":{"nested":true},"mapNumber":"11"}`))
	default:
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"gameMode":"CLASSIC","gameTime":%.1f,"mapName":"Map11","mapNumber":11}`, gt)
	}
}

func (f *r346Fake2999Server) handlePlayerList(w http.ResponseWriter, r *http.Request) {
	f.playersHits.Add(1)
	f.mu.Lock()
	mode := f.playersMode
	if f.failAfterBoot && !f.rosterServed {
		f.rosterServed = true
		mode = r346FaultOK
	}
	f.mu.Unlock()

	switch mode {
	case r346Fault404:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"RAW_PLAYERS_404","player":"SecretEnemyTop#KR1"}`))
	case r346Fault500:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"RAW_PLAYERS_500","player":"SecretEnemyTop#KR1"}`))
	case r346FaultReset:
		r346ResetConn(w)
	case r346FaultBadJSON:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[{"riotId":"SecretEnemyTop#KR1", broken`))
	case r346FaultTypeLenient:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r346LenientPlayersJSON()))
	case r346FaultTypeMalformed:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unexpected":"object-instead-of-array","secret":"SecretEnemyTop#KR1"}`))
	default:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r346NormalPlayersJSON()))
	}
}

func (f *r346Fake2999Server) handleAllGameData(w http.ResponseWriter, r *http.Request) {
	f.allDataHits.Add(1)
	f.mu.Lock()
	mode := f.allDataMode
	gt := f.gameTime
	f.mu.Unlock()

	switch mode {
	case r346Fault404:
		w.WriteHeader(http.StatusNotFound)
	case r346Fault500:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"RAW_ALLDATA_500"}`))
	case r346FaultReset:
		r346ResetConn(w)
	case r346FaultBadJSON:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{broken_allgamedata`))
	default:
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"gameData":{"gameMode":"CLASSIC","gameTime":%.1f,"mapNumber":"11"},"allPlayers":%s}`, gt, r346NormalPlayersJSON())
	}
}

func (f *r346Fake2999Server) handleActivePlayerName(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`"SecretSelf#KR1"`))
}

func (f *r346Fake2999Server) handleEventData(w http.ResponseWriter, r *http.Request) {
	f.eventHits.Add(1)
	f.mu.Lock()
	delay := f.eventDelay
	mode := f.eventMode
	f.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	if mode == r346Fault500 {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"Events":[]}`))
}

func TestR346P1ClickNeverDroppedOnAPIFailure(t *testing.T) {
	clk := newFakeSpellTimerClock()
	live := &r346ErrorLiveClient{
		statsErr:   errors.New("gamestats 500"),
		playersErr: errors.New("playerlist 500"),
		players: []spellTimerLivePlayer{
			{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri", Level: 11},
			{
				RiotID: "Enemy1#KR1", Team: "CHAOS", ChampionKey: "Lux", ChampionName: "Lux", Level: 11,
				Position:  "MIDDLE",
				RawSpells: [2]string{"SummonerFlash", "SummonerDot"},
				Spells:    [2]string{"SummonerFlash", "SummonerDot"},
			},
		},
	}

	var diagMu sync.Mutex
	var clickDiags []map[string]any
	ov := &fakeSpellTimerOverlay{}
	inp := newFakeSpellInputSource()

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{
				winInfo: spellTimerWindowInfo{Found: true, Foreground: true, HWND: 2001, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
			}
		},
		NewOverlay:    func() spellTimerOverlay { return ov },
		NewRasterizer: func() spellTimerTextRasterizer { return spellTimerFakeRasterizer{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LookupChampionID: func(key string) int64 {
			if key == "Lux" {
				return 99
			}
			return 0
		},
		LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
			if championID == 99 {
				return spellTimerUltimateSpec{ChampionID: 99, Cooldowns: [3]float64{60, 50, 40}}, true
			}
			return spellTimerUltimateSpec{}, false
		},
		RecordDiagnostic: func(ev map[string]any) {
			if ev["event"] == "spell_timer_click" {
				copied := make(map[string]any, len(ev))
				for k, v := range ev {
					copied[k] = v
				}
				diagMu.Lock()
				clickDiags = append(clickDiags, copied)
				diagMu.Unlock()
			}
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		ClickAPITimeout:         200 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 9101, QueueID: 420, MapID: 11, GameMode: "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil && s.input != nil
	})

	mgr.mu.Lock()
	sess := mgr.active
	mgr.mu.Unlock()
	panel := spellTimerPanel{cx: 960, line: 300, s: 1.0}
	sess.mu.Lock()
	sess.calibrated = true
	sess.tabDown = true
	sess.layout = spellTimerLayout{panel: panel, rows: [5]int{0, -1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess.mu.Unlock()

	sx, sy := spellTimerIconXY(panel, false, 0, 0)
	ux, uy := spellTimerUltDotCenter(panel, false, 0)
	qpc, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(sx + 10), Y: int(sy + 10), ClickQPC: qpc, TabQPC: qpc})
	clk.Advance(500 * time.Millisecond)
	qpc2, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ux), Y: int(uy), ClickQPC: qpc2, TabQPC: qpc})

	waitSpellTimerCondition(t, 2*time.Second, "two clicks processed", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		return len(clickDiags) >= 2
	})

	diagMu.Lock()
	gotDiags := append([]map[string]any(nil), clickDiags...)
	diagMu.Unlock()
	for i, d := range gotDiags {
		if d["result"] != "recorded" {
			t.Fatalf("click %d dropped under API failure: diag=%+v", i, d)
		}
		if d["time_source"] != "none" || d["players_source"] != "cached" {
			t.Fatalf("click %d unexpected sources: diag=%+v", i, d)
		}
	}
	if !sess.tracker.HasAny() {
		t.Fatalf("expected tracker to hold records even when APIs fail")
	}
	_, shows, _, _, frame := ov.SnapshotState()
	if shows == 0 || !r346HasVisiblePixels(frame) {
		t.Fatalf("expected overlay to render non-empty visible frame, shows=%d frame=%v", shows, frame != nil)
	}
}

func TestR346P1LenientPlayerListParsing(t *testing.T) {
	raw := []byte(`[
		{"riotId":"P1#KR1","team":"ORDER","championName":"Ahri","rawChampionName":"game_character_displayname_Ahri","level":"11","position":"MIDDLE","items":"bad","runes":"bad","summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerDot"}}},
		null,
		{"riotId":"P3#KR1","team":"CHAOS","championName":"Lux","rawChampionName":"game_character_displayname_Lux","level":11,"position":"MIDDLE","items":[{"itemID":3158},{"itemID":"bad"}],"runes":{"keystone":{"id":8229},"primaryRuneTree":{"id":8200},"secondaryRuneTree":{"id":8300}},"summonerSpells":{"summonerSpellOne":{"rawDisplayName":"SummonerFlash"},"summonerSpellTwo":{"rawDisplayName":"SummonerTeleport"}}}
	]`)
	players, err := parseSpellTimerPlayerList(raw)
	if err != nil {
		t.Fatalf("lenient parseSpellTimerPlayerList should not fail on single bad field/player: %v", err)
	}
	if len(players) != 2 {
		t.Fatalf("expected 2 valid players (skipping null entry), got %d", len(players))
	}
	if players[0].Level != 11 {
		t.Fatalf("expected string level \"11\" parsed as 11, got %d", players[0].Level)
	}
	if players[1].ChampionKey != "Lux" || len(players[1].Items) != 1 || players[1].Items[0] != 3158 {
		t.Fatalf("unexpected second player parsed: %+v", players[1])
	}

	// 验证 gamestats 宽松解析：mapNumber 为字符串、gameTime 为数字字符串均成功
	st, err := parseSpellTimerGameStats([]byte(`{"gameMode":123,"gameTime":"420.5","mapName":null,"mapNumber":"11"}`))
	if err != nil {
		t.Fatalf("lenient parseSpellTimerGameStats failed: %v", err)
	}
	assertNearFloat(t, "lenient gameTime", st.GameTime, 420.5, 0.001)
	if st.MapNumber != 11 {
		t.Fatalf("lenient mapNumber = %d, want 11", st.MapNumber)
	}

	// 验证 gameTime 非法类型返回结构化 parse 错误（带 field 与 field_type，无响应原文）
	_, err = parseSpellTimerGameStats([]byte(`{"gameTime":{"bad":"SecretPlayer#KR1"},"mapNumber":11}`))
	if err == nil {
		t.Fatalf("expected parse error for object gameTime")
	}
	var apiErr *spellTimerLiveAPIError
	if !errors.As(err, &apiErr) || apiErr.Stage != "parse" || apiErr.Field != "gameTime" || apiErr.FieldType != "object" {
		t.Fatalf("unexpected structured parse error: %+v", err)
	}
	if strings.Contains(err.Error(), "SecretPlayer") {
		t.Fatalf("error string leaked player/body content: %s", err.Error())
	}
}

// TestR346P1RealHTTPSFaultMatrix 使用真实 httptest.NewTLSServer + 真实 defaultSpellTimerLiveClient，
// 逐一模拟 gamestats 5 种故障、playerlist 5 种故障、两者均失败、全接口失败，并验证召唤师技能+大招均正常计时与渲染，
// 同时核查结构化诊断不含玩家名与响应原文。
func TestR346P1RealHTTPSFaultMatrix(t *testing.T) {
	type faultCase struct {
		name              string
		statsMode         r346FaultMode
		playersMode       r346FaultMode
		allDataMode       r346FaultMode
		failAfterBoot     bool
		preCalibrate      bool // 先让 gamestats 成功一次校准，再把 gamestats+allgamedata 切失败以验证 calibrated
		wantTimeSource    string
		wantPlayersSource string
		expectAPIError    bool
		expectParseField  string
		expectSingleAll   bool // gamestats+playerlist 同时失败时，每次点击只读一次 allgamedata
	}

	cases := []faultCase{
		// gamestats 5 种故障（含宽松类型与非法 gameTime 类型）
		{name: "gamestats_404", statsMode: r346Fault404, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "allgamedata", wantPlayersSource: "playerlist", expectAPIError: true},
		{name: "gamestats_500", statsMode: r346Fault500, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "allgamedata", wantPlayersSource: "playerlist", expectAPIError: true},
		{name: "gamestats_reset", statsMode: r346FaultReset, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "allgamedata", wantPlayersSource: "playerlist", expectAPIError: true},
		{name: "gamestats_bad_json", statsMode: r346FaultBadJSON, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "allgamedata", wantPlayersSource: "playerlist", expectAPIError: true, expectParseField: "$"},
		{name: "gamestats_type_change_lenient", statsMode: r346FaultTypeLenient, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "gamestats", wantPlayersSource: "playerlist"},
		{name: "gamestats_type_change_bad_gametime", statsMode: r346FaultTypeMalformed, playersMode: r346FaultOK, allDataMode: r346FaultOK, wantTimeSource: "allgamedata", wantPlayersSource: "playerlist", expectAPIError: true, expectParseField: "gameTime"},

		// playerlist 5 种故障（含宽松字段类型与根节点对象类型异常）
		{name: "playerlist_404", statsMode: r346FaultOK, playersMode: r346Fault404, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "allgamedata", expectAPIError: true},
		{name: "playerlist_500", statsMode: r346FaultOK, playersMode: r346Fault500, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "allgamedata", expectAPIError: true},
		{name: "playerlist_reset", statsMode: r346FaultOK, playersMode: r346FaultReset, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "allgamedata", expectAPIError: true},
		{name: "playerlist_bad_json", statsMode: r346FaultOK, playersMode: r346FaultBadJSON, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "allgamedata", expectAPIError: true, expectParseField: "$"},
		{name: "playerlist_type_change_lenient", statsMode: r346FaultOK, playersMode: r346FaultTypeLenient, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "playerlist"},
		{name: "playerlist_type_change_root_obj", statsMode: r346FaultOK, playersMode: r346FaultTypeMalformed, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "gamestats", wantPlayersSource: "allgamedata", expectAPIError: true, expectParseField: "$"},

		// 两者均失败 -> 单次 allgamedata 复用于时间+玩家
		{name: "both_fail_allgamedata_ok", statsMode: r346Fault500, playersMode: r346FaultReset, allDataMode: r346FaultOK, failAfterBoot: true, wantTimeSource: "allgamedata", wantPlayersSource: "allgamedata", expectAPIError: true, expectSingleAll: true},
		// 会话开始校准过，随后 gamestats+allgamedata 失败 -> calibrated + cached
		{name: "calibrated_and_cached", statsMode: r346Fault500, playersMode: r346Fault500, allDataMode: r346Fault500, failAfterBoot: true, preCalibrate: true, wantTimeSource: "calibrated", wantPlayersSource: "cached", expectAPIError: true},
		// 全部接口（含 allgamedata）均失败 -> none + cached，依然计时并渲染
		{name: "all_endpoints_fail", statsMode: r346Fault500, playersMode: r346Fault500, allDataMode: r346Fault500, failAfterBoot: true, wantTimeSource: "none", wantPlayersSource: "cached", expectAPIError: true},
	}

	for idx, tc := range cases {
		tc := tc
		caseID := int64(9200 + idx)
		t.Run(tc.name, func(t *testing.T) {
			srv := newR346Fake2999Server(t, 420.5)
			if tc.preCalibrate {
				srv.SetModes(r346FaultOK, r346FaultOK, r346FaultOK, false)
			} else {
				srv.SetModes(tc.statsMode, tc.playersMode, tc.allDataMode, tc.failAfterBoot)
			}

			client := &defaultSpellTimerLiveClient{baseURL: srv.URL()}
			clk := newFakeSpellTimerClock()
			ov := &fakeSpellTimerOverlay{}
			inp := newFakeSpellInputSource()

			var diagMu sync.Mutex
			var allDiags []map[string]any
			var clickDiags []map[string]any
			var probeDiags []map[string]any
			var apiErrDiags []map[string]any

			mgr := newSpellTimerManager(spellTimerRuntimeDeps{
				Supported:  func() bool { return true },
				Now:        clk.Now,
				QPC:        clk.QPC,
				LiveClient: client,
				NewCapturer: func() spellTimerCapturer {
					return &fakeSpellTimerCapturer{
						winInfo: spellTimerWindowInfo{Found: true, Foreground: true, HWND: 3001, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
					}
				},
				NewOverlay:    func() spellTimerOverlay { return ov },
				NewRasterizer: func() spellTimerTextRasterizer { return spellTimerFakeRasterizer{} },
				StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
					return inp, nil
				},
				QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
				LookupChampionID: func(key string) int64 {
					switch strings.ToLower(key) {
					case "garen":
						return 86
					case "lux":
						return 99
					}
					return 0
				},
				LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
					if championID == 86 || championID == 99 {
						return spellTimerUltimateSpec{ChampionID: championID, Cooldowns: [3]float64{100, 80, 60}}, true
					}
					return spellTimerUltimateSpec{}, false
				},
				RecordDiagnostic: func(ev map[string]any) {
					copied := make(map[string]any, len(ev))
					for k, v := range ev {
						copied[k] = v
					}
					diagMu.Lock()
					allDiags = append(allDiags, copied)
					switch copied["event"] {
					case "spell_timer_click":
						clickDiags = append(clickDiags, copied)
					case "spell_timer_gamestats_probe":
						probeDiags = append(probeDiags, copied)
					case "spell_timer_live_api_error":
						apiErrDiags = append(apiErrDiags, copied)
					}
					diagMu.Unlock()
				},
				PlayerListRetryInterval: 5 * time.Millisecond,
				WindowProbeInterval:     5 * time.Millisecond,
				ClickAPITimeout:         500 * time.Millisecond,
			})
			defer mgr.Stop("test-done")

			mgr.SetEnabledFlag(true)
			mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
				GameID: caseID, QueueID: 420, MapID: 11, GameMode: "CLASSIC",
				SelfIdentityCandidates: []string{"SecretSelf#KR1"},
			})

			waitSpellTimerCondition(t, 3*time.Second, "session ready + probe recorded", func() bool {
				mgr.mu.Lock()
				s := mgr.active
				mgr.mu.Unlock()
				if s == nil {
					return false
				}
				s.mu.Lock()
				ready := s.tracker != nil && s.input != nil
				s.mu.Unlock()
				diagMu.Lock()
				probed := len(probeDiags) >= 1
				diagMu.Unlock()
				return ready && probed
			})

			if tc.preCalibrate {
				// 会话开始校准完成后，再将所有 2999 接口切为故障
				srv.SetModes(tc.statsMode, tc.playersMode, tc.allDataMode, false)
			}

			mgr.mu.Lock()
			sess := mgr.active
			mgr.mu.Unlock()
			panel := spellTimerPanel{cx: 960, line: 300, s: 1.0}
			sess.mu.Lock()
			sess.calibrated = true
			sess.tabDown = true
			sess.layout = spellTimerLayout{panel: panel, rows: [5]int{0, 1, -1, -1, -1}}
			sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
			sess.mu.Unlock()

			allHitsBefore := srv.allDataHits.Load()

			// 1. 点击敌方第 0 行召唤师技能 0（Flash）
			sx, sy := spellTimerIconXY(panel, false, 0, 0)
			qpc1, _ := clk.QPC()
			inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(sx + 10), Y: int(sy + 10), ClickQPC: qpc1, TabQPC: qpc1})
			waitSpellTimerCondition(t, 3*time.Second, "summoner click recorded", func() bool {
				diagMu.Lock()
				defer diagMu.Unlock()
				return len(clickDiags) >= 1
			})

			if tc.expectSingleAll {
				gotAllHits := srv.allDataHits.Load() - allHitsBefore
				if gotAllHits != 1 {
					t.Fatalf("both-fail click must read allgamedata once (reused for time+players), got %d", gotAllHits)
				}
			}

			// 2. 点击敌方第 0 行大招点（Ultimate）
			clk.Advance(500 * time.Millisecond)
			ux, uy := spellTimerUltDotCenter(panel, false, 0)
			qpc2, _ := clk.QPC()
			inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ux), Y: int(uy), ClickQPC: qpc2, TabQPC: qpc1})
			waitSpellTimerCondition(t, 3*time.Second, "ultimate click recorded", func() bool {
				diagMu.Lock()
				defer diagMu.Unlock()
				return len(clickDiags) >= 2
			})

			diagMu.Lock()
			clicks := append([]map[string]any(nil), clickDiags...)
			apiErrs := append([]map[string]any(nil), apiErrDiags...)
			allEvs := append([]map[string]any(nil), allDiags...)
			diagMu.Unlock()

			wantKinds := []string{"summoner", "ultimate"}
			for i, wantKind := range wantKinds {
				d := clicks[i]
				if d["result"] != "recorded" {
					t.Fatalf("click %d (%s) result = %v, want recorded; diag=%+v", i, wantKind, d["result"], d)
				}
				if d["hit_kind"] != wantKind {
					t.Fatalf("click %d hit_kind = %v, want %s", i, d["hit_kind"], wantKind)
				}
				if d["time_source"] != tc.wantTimeSource {
					t.Fatalf("click %d time_source = %v, want %s; diag=%+v", i, d["time_source"], tc.wantTimeSource, d)
				}
				if d["players_source"] != tc.wantPlayersSource {
					t.Fatalf("click %d players_source = %v, want %s; diag=%+v", i, d["players_source"], tc.wantPlayersSource, d)
				}
			}

			// 校验 tracker 同时包含召唤师技能与大招记录
			nowQPC, freq := clk.QPC()
			snaps := sess.tracker.SnapshotAt(421.0, float64(nowQPC)/float64(freq))
			if len(snaps) != 1 || len(snaps[0].Spells) != 2 {
				t.Fatalf("expected 1 enemy with 2 timers (summoner+ultimate), got %+v", snaps)
			}

			// 校验浮层真正渲染出非空像素画面
			_, shows, _, _, frame := ov.SnapshotState()
			if shows == 0 || !r346HasVisiblePixels(frame) {
				t.Fatalf("overlay did not render non-empty visible frame: shows=%d", shows)
			}

			// 校验结构化 API 错误诊断及脱敏（绝不含玩家名与响应原文）
			if tc.expectAPIError {
				if len(apiErrs) == 0 {
					t.Fatalf("expected spell_timer_live_api_error diagnostics for fault case %s", tc.name)
				}
				foundParseField := tc.expectParseField == ""
				for _, e := range apiErrs {
					for _, reqKey := range []string{"endpoint", "stage", "http_status", "duration_ms", "attempt"} {
						if _, ok := e[reqKey]; !ok {
							t.Fatalf("api error diag missing %q: %+v", reqKey, e)
						}
					}
					if tc.expectParseField != "" && e["stage"] == "parse" && e["field"] == tc.expectParseField {
						if ft, ok := e["field_type"].(string); ok && ft != "" {
							foundParseField = true
						}
					}
				}
				if !foundParseField {
					t.Fatalf("expected parse error with field=%q in apiErrs=%+v", tc.expectParseField, apiErrs)
				}
			}

			// 隐私红线：所有诊断事件序列化后绝不能出现玩家名或响应体原文
			rawDiag, _ := json.Marshal(allEvs)
			diagStr := string(rawDiag)
			for _, forbidden := range []string{"SecretSelf", "SecretEnemyTop", "SecretEnemyMid", "RAW_BODY_SECRET", "RAW_PLAYERS_", "RAW_ALLDATA_"} {
				if strings.Contains(diagStr, forbidden) {
					t.Fatalf("diagnostic leaked sensitive string %q: %s", forbidden, diagStr)
				}
			}
		})
	}
}

// TestR346P1RelativeTimeDisplayAndBackfillOnTab 验证无对局时间时：
// 1. 浮层右侧显示「剩 x:xx」（不显示虚构就绪时刻），左侧窄列直接显示剩余数字（如 1:20）；
// 2. 后续按下 Tab 异步读到对局时间后，自动回填换算成就绪时刻并刷新浮层。
func TestR346P1RelativeTimeDisplayAndBackfillOnTab(t *testing.T) {
	srv := newR346Fake2999Server(t, 650.0)
	// 开局与点击阶段：全部时间接口均失败，仅放行首次 playerlist 建会话
	srv.SetModes(r346Fault500, r346Fault500, r346Fault500, true)

	client := &defaultSpellTimerLiveClient{baseURL: srv.URL()}
	clk := newFakeSpellTimerClock()
	ov := &fakeSpellTimerOverlay{}
	rast := &r346RecordingRasterizer{}
	inp := newFakeSpellInputSource()

	var diagMu sync.Mutex
	var clickCount int
	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: client,
		NewCapturer: func() spellTimerCapturer {
			return &fakeSpellTimerCapturer{
				winInfo: spellTimerWindowInfo{Found: true, Foreground: true, HWND: 3101, ClientRect: MayhemWindowRect{W: 1920, H: 1080}},
			}
		},
		NewOverlay:    func() spellTimerOverlay { return ov },
		NewRasterizer: func() spellTimerTextRasterizer { return rast },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LookupChampionID: func(key string) int64 {
			if strings.EqualFold(key, "garen") {
				return 86
			}
			return 0
		},
		LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
			if championID == 86 {
				// 11 级 R 基础 80s，方便核对剩余时间与就绪时刻
				return spellTimerUltimateSpec{ChampionID: 86, Cooldowns: [3]float64{100, 80, 60}}, true
			}
			return spellTimerUltimateSpec{}, false
		},
		RecordDiagnostic: func(ev map[string]any) {
			if ev["event"] == "spell_timer_click" && ev["result"] == "recorded" {
				diagMu.Lock()
				clickCount++
				diagMu.Unlock()
			}
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		ClickAPITimeout:         400 * time.Millisecond,
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 9301, QueueID: 420, MapID: 11, GameMode: "CLASSIC",
		SelfIdentityCandidates: []string{"SecretSelf#KR1"},
	})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil && s.input != nil
	})

	mgr.mu.Lock()
	sess := mgr.active
	mgr.mu.Unlock()
	panel := spellTimerPanel{cx: 960, line: 300, s: 1.0}
	sess.mu.Lock()
	sess.calibrated = true
	sess.tabDown = true
	sess.layout = spellTimerLayout{panel: panel, rows: [5]int{0, 1, -1, -1, -1}}
	sess.lastClientRect = MayhemWindowRect{W: 1920, H: 1080}
	sess.mu.Unlock()

	// 点击第 0 行（Garen，明朗靴 10 急速，非启迪系）：Flash（300*100/110 = 272.73s -> 4:33）+ Ultimate（80s -> 1:20）
	// 形成双列卡片：内侧召唤师技能列 = Flash，外侧紧凑列 = Ultimate（R348 P2 将大招移至召唤师技能外侧）
	sx, sy := spellTimerIconXY(panel, false, 0, 0)
	ux, uy := spellTimerUltDotCenter(panel, false, 0)
	qpcCast, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(sx + 10), Y: int(sy + 10), ClickQPC: qpcCast, TabQPC: qpcCast})
	waitSpellTimerCondition(t, 2*time.Second, "flash clicked", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		return clickCount >= 1
	})

	rast.ResetAndSnapshot()
	_, showsBeforeUlt, _, _, _ := ov.SnapshotState()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: int(ux), Y: int(uy), ClickQPC: qpcCast, TabQPC: qpcCast})
	waitSpellTimerCondition(t, 2*time.Second, "ultimate clicked and rendered", func() bool {
		diagMu.Lock()
		cc := clickCount
		diagMu.Unlock()
		_, showsNow, _, _, _ := ov.SnapshotState()
		return cc >= 2 && showsNow > showsBeforeUlt && len(rast.Snapshot()) >= 2
	})

	textsUnknown := rast.Snapshot()
	var sawRightRemaining, sawLeftDigits, sawBogusClock bool
	for _, txt := range textsUnknown {
		if strings.HasPrefix(txt, "剩 ") {
			sawRightRemaining = true
		}
		// 外侧紧凑列大招直接显示剩余时间数字（不带「剩 」前缀，也不带 00:xx 假就绪时刻）
		if txt == "1:20" || txt == "1:19" || txt == "1:14" || (len(txt) == 4 && txt[1] == ':' && !strings.HasPrefix(txt, "剩")) {
			sawLeftDigits = true
		}
		if txt == "04:33" || txt == "01:20" {
			sawBogusClock = true
		}
	}
	if !sawRightRemaining || !sawLeftDigits || sawBogusClock {
		t.Fatalf("unexpected texts in TimeUnknown mode: texts=%v (rightRem=%v leftDigits=%v bogusClock=%v)",
			textsUnknown, sawRightRemaining, sawLeftDigits, sawBogusClock)
	}

	// 推进 10 秒，恢复 gamestats（此时对局时间 650s -> 施放时刻为 640s！），松开再按 Tab 触发异步校准与自动回填
	clk.Advance(10 * time.Second)
	srv.SetGameTime(650.0)
	srv.SetModes(r346FaultOK, r346FaultOK, r346FaultOK, false)

	rast.ResetAndSnapshot()
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	qpcTab2, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpcTab2})

	// 等待异步校准将两条相对记录全部换算为绝对就绪时刻并刷新浮层
	waitSpellTimerCondition(t, 3*time.Second, "relative timers backfilled to game clock", func() bool {
		snaps := sess.tracker.SnapshotAt(650.0, float64(qpcTab2)/1_000_000)
		if len(snaps) != 1 || len(snaps[0].Spells) != 2 {
			return false
		}
		for _, sp := range snaps[0].Spells {
			if sp.TimeUnknown {
				return false
			}
		}
		// 确认渲染器也已输出绝对就绪时刻（mm:ss 格式，如 15:13 / 11:54）
		for _, txt := range rast.Snapshot() {
			if len(txt) == 5 && txt[2] == ':' {
				return true
			}
		}
		return false
	})

	// 精确核对回填后的就绪时刻：施放时刻 640s + Flash(300*100/110=272.73s) = 912.73s -> 15:13
	snapsAfter := sess.tracker.SnapshotAt(650.0, float64(qpcTab2)/1_000_000)
	var flashView *spellTimerSpellView
	for i := range snapsAfter[0].Spells {
		if snapsAfter[0].Spells[i].Key == "SummonerFlash" {
			v := snapsAfter[0].Spells[i]
			flashView = &v
		}
	}
	if flashView == nil {
		t.Fatalf("missing SummonerFlash after backfill")
	}
	assertNearFloat(t, "backfilled flash earliest", flashView.Earliest, 640.0+300.0*100.0/110.0, 0.2)
}

// TestR346P1UnknownTimeTeleportUnionAndBackfill 验证无对局时间时传送 10:00 规则取前后并集，
// 一旦回填对局时间立即按真实 castGameTime 重算精确区间。
func TestR346P1UnknownTimeTeleportUnionAndBackfill(t *testing.T) {
	baseUnleashed11 := spellTimerUnleashed(11) // ~277.0588s

	// Case A：11 级上路 unlit，无对局时间 -> 并集 [min(300, 277.06), max(300, 277.06)+4] = [277.06, 304.0]
	trA := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Garen", Level: 11, Position: "TOP",
			Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, RuneTrees: [2]int{8400, 8000},
			TopQuestLit: spellTimerTriNo,
		},
	})
	if out := trA.RecordRelative(0, "SummonerTeleport", 100.0, 100.2, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("RecordRelative TP = %v", out)
	}
	sA0 := trA.SnapshotAt(0, 100.2)
	if len(sA0) != 1 || len(sA0[0].Spells) != 1 || !sA0[0].Spells[0].TimeUnknown {
		t.Fatalf("expected relative TP view, got %+v", sA0)
	}
	assertNearFloat(t, "unknown-time TP lv11 union earliest", sA0[0].Spells[0].Earliest, baseUnleashed11, 0.05)
	assertNearFloat(t, "unknown-time TP lv11 union latest", sA0[0].Spells[0].Latest, 304.0, 0.05)

	// 回填对局时间：在 mono=110s 读到 gameTime=710s -> 实际 castGameTime = 700s（10:00 后）-> 精确 977.1-981.1
	if resolved := trA.ResolveGameTime(710.0, 110.0); resolved != 1 {
		t.Fatalf("ResolveGameTime resolved = %d, want 1", resolved)
	}
	sA1 := trA.SnapshotAt(710.0, 110.0)
	if sA1[0].Spells[0].TimeUnknown {
		t.Fatalf("expected TimeUnknown=false after ResolveGameTime")
	}
	assertNearFloat(t, "backfilled post-10m TP earliest", sA1[0].Spells[0].Earliest, 700+baseUnleashed11, 0.05)
	assertNearFloat(t, "backfilled post-10m TP latest", sA1[0].Spells[0].Latest, 700+4+baseUnleashed11, 0.05)

	// Case B：相同无时间并集，若回填为 10:00 前（mono=110s 读到 gameTime=310s -> castGameTime=300s），重算为 600.0-604.0
	trB := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Garen", Level: 11, Position: "TOP",
			Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, RuneTrees: [2]int{8400, 8000},
			TopQuestLit: spellTimerTriNo,
		},
	})
	_ = trB.RecordRelative(0, "SummonerTeleport", 100.0, 100.2, 1)
	_ = trB.ResolveGameTime(310.0, 110.0)
	sB1 := trB.SnapshotAt(310.0, 110.0)
	assertNearFloat(t, "backfilled pre-10m TP earliest", sB1[0].Spells[0].Earliest, 600.0, 0.05)
	assertNearFloat(t, "backfilled pre-10m TP latest", sB1[0].Spells[0].Latest, 604.0, 0.05)

	// Case C：1 级中路无对局时间 -> 10:00 前 300s，10:00 后 330s -> 并集 [300.0, 334.0]
	rLv1, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 0, Level: 1, Position: "MIDDLE",
		RuneTrees: [2]int{8200, 8100}, UnknownGameTime: true,
	})
	if !ok {
		t.Fatalf("computeSpellTimerReady lv1 unknown failed")
	}
	assertNearFloat(t, "unknown-time TP lv1 union earliest", rLv1.Earliest, 300.0, 0.05)
	assertNearFloat(t, "unknown-time TP lv1 union latest", rLv1.Latest, 334.0, 0.05)
}

// TestR346P1EventDataIsolationBenchmark 实测对比「无 eventdata」与「400ms 慢 eventdata 并发在途」下，
// 点击读取（gamestats + playerlist 并行）的耗时与成功率，并断言两者使用完全独立的 HTTP 客户端/传输层。
func TestR346P1EventDataIsolationBenchmark(t *testing.T) {
	srv := newR346Fake2999Server(t, 500.0)
	client := &defaultSpellTimerLiveClient{baseURL: srv.URL()}

	if client.clickClient() == client.eventClient() {
		t.Fatalf("FetchEventData must use an independent http.Client from click reads")
	}
	if client.clickClient().Transport == client.eventClient().Transport {
		t.Fatalf("FetchEventData must use an independent http.Transport from click reads")
	}

	const iterations = 20
	measureClickReads := func() (okCount int, avgMs, maxMs float64) {
		var total time.Duration
		var maxDur time.Duration
		for i := 0; i < iterations; i++ {
			t0 := time.Now()
			var wg sync.WaitGroup
			var sOK, pOK atomic.Bool
			wg.Add(2)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_, err := client.FetchGameStats(ctx)
				cancel()
				sOK.Store(err == nil)
			}()
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_, err := client.FetchPlayerList(ctx)
				cancel()
				pOK.Store(err == nil)
			}()
			wg.Wait()
			d := time.Since(t0)
			if sOK.Load() && pOK.Load() {
				okCount++
			}
			total += d
			if d > maxDur {
				maxDur = d
			}
		}
		return okCount, float64(total.Microseconds()) / float64(iterations) / 1000.0, float64(maxDur.Microseconds()) / 1000.0
	}

	// 基线：无 eventdata 并发
	srv.SetEventDelay(0)
	baseOK, baseAvgMs, baseMaxMs := measureClickReads()

	// 对照：并发持续挂起 400ms 慢 eventdata 请求
	srv.SetEventDelay(400 * time.Millisecond)
	stopEv := make(chan struct{})
	var evWG sync.WaitGroup
	for w := 0; w < 2; w++ {
		evWG.Add(1)
		go func() {
			defer evWG.Done()
			for {
				select {
				case <-stopEv:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
				_, _ = client.FetchEventData(ctx)
				cancel()
			}
		}()
	}
	// 等慢 eventdata 已实际发出去进入阻塞态
	waitSpellTimerCondition(t, 1*time.Second, "slow eventdata in-flight", func() bool {
		return srv.eventHits.Load() >= 2
	})

	slowOK, slowAvgMs, slowMaxMs := measureClickReads()
	close(stopEv)
	evWG.Wait()

	t.Logf("R346 eventdata isolation benchmark (%d clicks): without_eventdata ok=%d/%d avg=%.2fms max=%.2fms | with_400ms_eventdata ok=%d/%d avg=%.2fms max=%.2fms",
		iterations, baseOK, iterations, baseAvgMs, baseMaxMs, slowOK, iterations, slowAvgMs, slowMaxMs)

	if baseOK != iterations || slowOK != iterations {
		t.Fatalf("click read success rate dropped: base=%d/%d slow=%d/%d", baseOK, iterations, slowOK, iterations)
	}
	if slowMaxMs >= 200.0 {
		t.Fatalf("click read was blocked by 400ms slow eventdata: slowMaxMs=%.2fms (baseMaxMs=%.2fms)", slowMaxMs, baseMaxMs)
	}
}

// TestR346P1RealFlowRegression01330 回归 0.13.30 真机完整交互流程：
// 真实本地 HTTPS 2999 + 真实面板定位 -> 点击显示 -> 拖动跟随 -> 松开 Tab 消失 -> 重开显示 + 重复点击重新计时 -> 右键撤回 -> 到期自动消失。
func TestR346P1RealFlowRegression01330(t *testing.T) {
	fx := loadSpellTimerFixtures(t)[0]
	origin := image.Pt(60, 30)
	baseView, clientW, clientH, basePanel := buildR343TranslatedClientView(t, fx, 0, 0)
	shiftedView, _, _, shiftedPanel := buildR343TranslatedClientView(t, fx, 90, -55)

	// 构造真实本地 HTTPS 2999 服务，返回与截图夹具完全一致的 5 名敌人
	var gtMu sync.Mutex
	curGameTime := 400.0
	type fakePlayerJSON struct {
		RiotID          string `json:"riotId"`
		Team            string `json:"team"`
		ChampionName    string `json:"championName"`
		RawChampionName string `json:"rawChampionName"`
		Level           int    `json:"level"`
		Position        string `json:"position"`
		SummonerSpells  struct {
			One struct {
				RawDisplayName string `json:"rawDisplayName"`
			} `json:"summonerSpellOne"`
			Two struct {
				RawDisplayName string `json:"rawDisplayName"`
			} `json:"summonerSpellTwo"`
		} `json:"summonerSpells"`
	}
	playersPayload := make([]fakePlayerJSON, 0, 6)
	playersPayload = append(playersPayload, fakePlayerJSON{
		RiotID: "Me#KR1", Team: "ORDER", ChampionName: "Ahri", RawChampionName: "game_character_displayname_Ahri", Level: 11, Position: "MIDDLE",
	})
	for _, row := range fx.Rows {
		p := fakePlayerJSON{
			RiotID:          "E_" + row.Champion + "#KR1",
			Team:            "CHAOS",
			ChampionName:    row.Champion,
			RawChampionName: "game_character_displayname_" + row.Champion,
			Level:           11,
			Position:        "MIDDLE",
		}
		p.SummonerSpells.One.RawDisplayName = row.Spells[0]
		p.SummonerSpells.Two.RawDisplayName = row.Spells[1]
		playersPayload = append(playersPayload, p)
	}
	playersBytes, err := json.Marshal(playersPayload)
	if err != nil {
		t.Fatalf("marshal players fixture: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/liveclientdata/gamestats", func(w http.ResponseWriter, r *http.Request) {
		gtMu.Lock()
		gt := curGameTime
		gtMu.Unlock()
		_, _ = fmt.Fprintf(w, `{"gameMode":"CLASSIC","gameTime":%.1f,"mapNumber":11}`, gt)
	})
	mux.HandleFunc("/liveclientdata/playerlist", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(playersBytes)
	})
	mux.HandleFunc("/liveclientdata/activeplayername", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`"Me#KR1"`))
	})
	mux.HandleFunc("/liveclientdata/eventdata", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Events":[]}`))
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	clk := newFakeSpellTimerClock()
	icons := spellTimerTestIcons(t)
	capr := &r343CroppingCapturer{
		winInfo: spellTimerWindowInfo{
			Found: true, Foreground: true, HWND: 9300,
			ClientRect: MayhemWindowRect{X: origin.X, Y: origin.Y, W: clientW, H: clientH},
		},
		view: baseView,
	}
	ov := &r343TrackingOverlay{}
	inp := newFakeSpellInputSource()

	var diagMu sync.Mutex
	var clickResults []string

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: &defaultSpellTimerLiveClient{baseURL: srv.URL},
		NewCapturer: func() spellTimerCapturer {
			return capr
		},
		NewOverlay:    func() spellTimerOverlay { return ov },
		NewRasterizer: func() spellTimerTextRasterizer { return spellTimerFakeRasterizer{} },
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LoadChampionFace: func(championKey string, _ int64) ([]float32, bool) {
			v := loadSpellTimerView(t, "champion-"+championKey+".png", image.Point{})
			b := v.Bounds
			dx, dy := int(math.Round(float64(b.Dx())*0.05)), int(math.Round(float64(b.Dy())*0.05))
			crop := image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy)
			return newSpellTimerFace(resizeSpellTimer(v, crop, spellTimerFaceN, spellTimerLuma)), true
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			v := icons(spellKey)
			return v, v != nil
		},
		RecordDiagnostic: func(ev map[string]any) {
			if ev["event"] == "spell_timer_click" {
				if res, ok := ev["result"].(string); ok {
					diagMu.Lock()
					clickResults = append(clickResults, res)
					diagMu.Unlock()
				}
			}
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		RedrawInterval:          20 * time.Millisecond,
		DragTrackInterval:       15 * time.Millisecond,
		DragLowFreqInterval:     30 * time.Millisecond,
		InitialLocateDelays:     []time.Duration{5 * time.Millisecond},
		NotchConfirmDelays:      []time.Duration{5 * time.Millisecond},
	})
	defer mgr.Stop("test-done")

	mgr.SetEnabledFlag(true)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID: 9401, QueueID: 420, MapID: 11, GameMode: "CLASSIC",
		SelfIdentityCandidates: []string{"Me#KR1"},
	})
	waitSpellTimerCondition(t, 2*time.Second, "session ready", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tracker != nil && s.input != nil
	})

	mgr.mu.Lock()
	sess := mgr.active
	mgr.mu.Unlock()

	// 1. 按 Tab 自动定位并点击第 0 行技能 0
	qpc0, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc0})
	waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.calibrated
	})

	ix0, iy0 := spellTimerIconXY(basePanel, false, 0, 0)
	clickX := origin.X + int(math.Round(ix0+12*basePanel.s))
	clickY := origin.Y + int(math.Round(iy0+12*basePanel.s))
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: qpc0, TabQPC: qpc0})
	waitSpellTimerCondition(t, 2*time.Second, "overlay visible after first click", func() bool {
		vis, _, _, _, _, frame := ov.Snapshot()
		return vis && r346HasVisiblePixels(frame)
	})

	// 2. 拖动面板 -> 浮层跟随到新位置
	qpcDrag, _ := clk.QPC()
	inp.Send(spellInputEvent{
		Kind: "click", Button: "left",
		X: origin.X + int(math.Round(basePanel.cx)), Y: origin.Y + int(math.Round(basePanel.line-18*basePanel.s)),
		ClickQPC: qpcDrag, TabQPC: qpc0,
	})
	capr.SetView(shiftedView)
	r344ExpectPanelAndOverlayWithin3px(t, sess, ov, shiftedPanel, clientW, clientH, origin, 2*time.Second, "drag follow")

	// 3. 松开 Tab -> 浮层立刻隐藏
	inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 2*time.Second, "overlay hidden on tab up", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis
	})

	// 4. 恢复原位再次按 Tab 显示，并在 >0.3s 后重复点击重新计时（restarted）
	capr.SetView(baseView)
	clk.Advance(2 * time.Second)
	gtMu.Lock()
	curGameTime = 402.0
	gtMu.Unlock()
	qpc1, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "tab", Down: true, TabQPC: qpc1})
	waitSpellTimerCondition(t, 2*time.Second, "overlay reshown on tab down", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return vis
	})
	// 先确保定位回到 baseView（notchConfirm 重定位）
	r344ExpectPanelAndOverlayWithin3px(t, sess, ov, basePanel, clientW, clientH, origin, 2*time.Second, "relocated back to base")

	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: qpc1, TabQPC: qpc1})
	waitSpellTimerCondition(t, 2*time.Second, "repeat click restarted", func() bool {
		diagMu.Lock()
		defer diagMu.Unlock()
		return len(clickResults) >= 2 && clickResults[len(clickResults)-1] == "restarted"
	})

	// 5. 右键撤回 -> canceled 且浮层自动隐藏
	clk.Advance(1 * time.Second)
	gtMu.Lock()
	curGameTime = 403.0
	gtMu.Unlock()
	qpc2, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "right", X: clickX, Y: clickY, ClickQPC: qpc2, TabQPC: qpc1})
	waitSpellTimerCondition(t, 2*time.Second, "right click canceled and overlay hidden", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		diagMu.Lock()
		canceled := len(clickResults) >= 3 && clickResults[len(clickResults)-1] == "canceled"
		diagMu.Unlock()
		return !vis && canceled && !sess.tracker.HasAny()
	})

	// 6. 再点一次计时，随后推进时钟超过最晚就绪时间 -> 自动就绪消失并隐藏浮层
	clk.Advance(1 * time.Second)
	gtMu.Lock()
	curGameTime = 404.0
	gtMu.Unlock()
	qpc3, _ := clk.QPC()
	inp.Send(spellInputEvent{Kind: "click", Button: "left", X: clickX, Y: clickY, ClickQPC: qpc3, TabQPC: qpc1})
	waitSpellTimerCondition(t, 2*time.Second, "re-recorded visible", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return vis && sess.tracker.HasAny()
	})
	clk.Advance(400 * time.Second)
	waitSpellTimerCondition(t, 2*time.Second, "expired timer auto hidden", func() bool {
		vis, _, _, _, _, _ := ov.Snapshot()
		return !vis && !sess.tracker.HasAny()
	})
}

func TestR346P5TopQuestLitSnapshotUnlitStaysUnlit(t *testing.T) {
	// 复现：11 级上路 700 秒用传送，当时任务图标确定未点亮（unlit），就绪 977.1-981.1；
	// 之后任务点亮（lit），不得修改已有的这次冷却；下次重新使用才减 30 秒变成 947.1-951.1（按新施放时刻基准）。
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Garen", Level: 11, Position: "TOP",
			Spells:      [2]string{"SummonerFlash", "SummonerTeleport"},
			RuneTrees:   [2]int{8400, 8000},
			TopQuestLit: spellTimerTriNo,
		},
	})
	if out := tr.Record(0, "SummonerTeleport", 700, 700.5, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record TP = %v", out)
	}
	wantUnlitEarliest := 700 + spellTimerUnleashed(11) // 977.0588 -> 977.1
	wantUnlitLatest := wantUnlitEarliest + 4           // 981.0588 -> 981.1

	before := tr.Snapshot(705)
	if len(before) != 1 || len(before[0].Spells) != 1 {
		t.Fatalf("unexpected snapshot before quest lit: %+v", before)
	}
	assertNearFloat(t, "unlit initial earliest", before[0].Spells[0].Earliest, wantUnlitEarliest, 0.05)
	assertNearFloat(t, "unlit initial latest", before[0].Spells[0].Latest, wantUnlitLatest, 0.05)

	// 之后任务图标点亮，以及再次刷新符文，都绝不得改动已有的这次冷却
	tr.SetEnemyTopQuestLit(0, spellTimerTriYes)
	tr.SetEnemyPerks(0, spellTimerEnemyPerks{Cosmic: spellTimerCosmicNo, Source: "spectator"})

	after := tr.Snapshot(710)
	if len(after) != 1 || len(after[0].Spells) != 1 {
		t.Fatalf("unexpected snapshot after quest lit: %+v", after)
	}
	assertNearFloat(t, "unlit snapshot earliest must NOT change after quest lit", after[0].Spells[0].Earliest, wantUnlitEarliest, 0.05)
	assertNearFloat(t, "unlit snapshot latest must NOT change after quest lit", after[0].Spells[0].Latest, wantUnlitLatest, 0.05)
	t.Logf("P5 unlit->lit verified: initial=%.1f-%.1f after_lit=%.1f-%.1f",
		before[0].Spells[0].Earliest, before[0].Spells[0].Latest,
		after[0].Spells[0].Earliest, after[0].Spells[0].Latest)

	// 下一次重新使用（1000s）才按已点亮减 30s
	if out := tr.Record(0, "SummonerTeleport", 1000, 1000.5, 2); out != spellTimerOutcomeRecorded {
		t.Fatalf("second record TP = %v", out)
	}
	nextSnap := tr.Snapshot(1005)
	wantNextEarliest := 1000 + spellTimerUnleashed(11) - 30
	wantNextLatest := wantNextEarliest + 4
	assertNearFloat(t, "next cast after lit earliest", nextSnap[0].Spells[0].Earliest, wantNextEarliest, 0.05)
	assertNearFloat(t, "next cast after lit latest", nextSnap[0].Spells[0].Latest, wantNextLatest, 0.05)
	t.Logf("P5 next cast after lit verified: %.1f-%.1f", nextSnap[0].Spells[0].Earliest, nextSnap[0].Spells[0].Latest)
}

func TestR346P5TopQuestLitSnapshotUnknownNarrowAndKeep(t *testing.T) {
	// 情况 A：当时未知（unknown）-> 初始 947.1-981.1；后续读到确定未点亮（unlit）可收窄为 977.1-981.1。
	trA := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Garen", Level: 11, Position: "TOP",
			Spells:      [2]string{"SummonerFlash", "SummonerTeleport"},
			RuneTrees:   [2]int{8400, 8000},
			TopQuestLit: spellTimerTriUnknown,
		},
	})
	if out := trA.Record(0, "SummonerTeleport", 700, 700.5, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record unknown TP = %v", out)
	}
	baseUnleashed := spellTimerUnleashed(11)
	snapA0 := trA.Snapshot(705)
	assertNearFloat(t, "unknown initial earliest", snapA0[0].Spells[0].Earliest, 700+baseUnleashed-30, 0.05)
	assertNearFloat(t, "unknown initial latest", snapA0[0].Spells[0].Latest, 700+4+baseUnleashed, 0.05)

	trA.SetEnemyTopQuestLit(0, spellTimerTriNo)
	snapA1 := trA.Snapshot(710)
	assertNearFloat(t, "unknown narrowed by unlit earliest", snapA1[0].Spells[0].Earliest, 700+baseUnleashed, 0.05)
	assertNearFloat(t, "unknown narrowed by unlit latest", snapA1[0].Spells[0].Latest, 700+4+baseUnleashed, 0.05)

	// 收窄为 unlit 之后再点亮，也不得再改早 30s
	trA.SetEnemyTopQuestLit(0, spellTimerTriYes)
	snapA2 := trA.Snapshot(715)
	assertNearFloat(t, "narrowed unlit stays unlit after lit earliest", snapA2[0].Spells[0].Earliest, 700+baseUnleashed, 0.05)
	assertNearFloat(t, "narrowed unlit stays unlit after lit latest", snapA2[0].Spells[0].Latest, 700+4+baseUnleashed, 0.05)

	// 情况 B：当时未知（unknown）-> 后续直接读到已点亮（lit），因为不知道施放瞬间是否已亮，必须保留最早减 30s、最晚不减 30s（947.1-981.1）！
	trB := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Darius", Level: 11, Position: "TOP",
			Spells:      [2]string{"SummonerFlash", "SummonerTeleport"},
			RuneTrees:   [2]int{8400, 8000},
			TopQuestLit: spellTimerTriUnknown,
		},
	})
	if out := trB.Record(0, "SummonerTeleport", 700, 700.5, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record unknown B TP = %v", out)
	}
	trB.SetEnemyTopQuestLit(0, spellTimerTriYes)
	snapB := trB.Snapshot(710)
	assertNearFloat(t, "unknown then lit keeps earliest -30s", snapB[0].Spells[0].Earliest, 700+baseUnleashed-30, 0.05)
	assertNearFloat(t, "unknown then lit keeps latest uncut", snapB[0].Spells[0].Latest, 700+4+baseUnleashed, 0.05)
	t.Logf("P5 unknown verified: initial=%.1f-%.1f narrowed_by_unlit=%.1f-%.1f unknown_then_lit=%.1f-%.1f",
		snapA0[0].Spells[0].Earliest, snapA0[0].Spells[0].Latest,
		snapA1[0].Spells[0].Earliest, snapA1[0].Spells[0].Latest,
		snapB[0].Spells[0].Earliest, snapB[0].Spells[0].Latest)
}

func TestR346P5TopQuestLitSnapshotLitBothCutAndCap(t *testing.T) {
	// 情况 C：当时确定已点亮（lit），最早和最晚都减 30s（947.1-951.1）；10:00 封顶规则不变（早晚均封顶）。
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{
			ID: 0, Champion: "Garen", Level: 11, Position: "TOP",
			Spells:      [2]string{"SummonerFlash", "SummonerTeleport"},
			RuneTrees:   [2]int{8400, 8000},
			TopQuestLit: spellTimerTriYes,
		},
	})
	if out := tr.Record(0, "SummonerTeleport", 700, 700.5, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record lit TP = %v", out)
	}
	baseUnleashed := spellTimerUnleashed(11)
	snap := tr.Snapshot(705)
	assertNearFloat(t, "lit earliest -30s", snap[0].Spells[0].Earliest, 700+baseUnleashed-30, 0.05)
	assertNearFloat(t, "lit latest -30s", snap[0].Spells[0].Latest, 700+4+baseUnleashed-30, 0.05)

	// 10:00 前封顶（595s 释放，10 级上路已点亮）：早晚均封顶到 600 + (unleashed(10)-30) (+4)
	capReady, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 595, Level: 10, Position: "TOP",
		RuneTrees: [2]int{8400, 8000}, TopQuestLit: spellTimerTriYes,
	})
	if !ok {
		t.Fatalf("compute capped TP failed")
	}
	unleashed10 := spellTimerUnleashed(10)
	assertNearFloat(t, "10:00 cap earliest with lit top", capReady.Earliest, 600+unleashed10-30, 0.05)
	assertNearFloat(t, "10:00 cap latest with lit top", capReady.Latest, 600+4+unleashed10-30, 0.05)
	t.Logf("P5 lit verified: 700s_lv11=%.1f-%.1f cap_595s_lv10=%.1f-%.1f",
		snap[0].Spells[0].Earliest, snap[0].Spells[0].Latest,
		capReady.Earliest, capReady.Latest)
}
