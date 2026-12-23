package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cropSpellTimerView 按 rect 从整图中裁出保留原客户区坐标的子视图，真实模拟区域截图。
func cropSpellTimerView(src MayhemPixelView, rect image.Rectangle) MayhemPixelView {
	r := rect.Intersect(src.Bounds)
	if r.Empty() {
		return MayhemPixelView{}
	}
	dst := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			cr, cg, cb, _ := src.PixelRGB(x, y)
			dst.SetRGBA(x-r.Min.X, y-r.Min.Y, color.RGBA{R: cr, G: cg, B: cb, A: 255})
		}
	}
	return NewMayhemPixelViewFromImage(dst, r.Min)
}

// croppingSpellTimerCapturer 按请求矩形真实裁剪画面，验证竖条截图矩形不会漏掉图标或头像。
type croppingSpellTimerCapturer struct {
	mu      sync.Mutex
	winInfo spellTimerWindowInfo
	view    MayhemPixelView
	rects   []image.Rectangle
}

func (c *croppingSpellTimerCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.winInfo, c.winInfo.Found
}

func (c *croppingSpellTimerCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rects = append(c.rects, rect)
	if c.view.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	sub := cropSpellTimerView(c.view, rect)
	if sub.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	return sub, c.winInfo.ClientRect, true
}

func (c *croppingSpellTimerCapturer) Close() {}

func (c *croppingSpellTimerCapturer) SetView(v MayhemPixelView) {
	c.mu.Lock()
	c.view = v
	c.mu.Unlock()
}

func (c *croppingSpellTimerCapturer) RectCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.rects)
}

// swapSpellTimerRowsInImage 交换合成图中两行的整行像素（含技能图标和头像）。
func swapSpellTimerRowsInImage(src MayhemPixelView, p spellTimerPanel, left bool, rowA, rowB int) MayhemPixelView {
	img := cloneSpellTimerRGBA(src)
	out := cloneSpellTimerRGBA(src)
	minU := spellTimerIconRightX - 6
	maxU := spellTimerFaceRightX + spellTimerFaceSize/2 + 6
	if left {
		minU = spellTimerIconLeftX - 6
		maxU = spellTimerFaceLeftX + spellTimerFaceSize/2 + 6
	}
	x0 := int(math.Floor(p.cx + minU*p.s))
	x1 := int(math.Ceil(p.cx + maxU*p.s))
	h := int(math.Round(spellTimerRowPitch * p.s))
	yOf := func(row int) int {
		return int(math.Round(p.line + (15+spellTimerRowPitch*float64(row))*p.s))
	}
	copyRow := func(dstRow, srcRow int) {
		dy0, sy0 := yOf(dstRow), yOf(srcRow)
		dstRect := image.Rect(x0, dy0, x1, dy0+h).Intersect(out.Bounds())
		srcPt := image.Pt(dstRect.Min.X, sy0+(dstRect.Min.Y-dy0))
		draw.Draw(out, dstRect, img, srcPt, draw.Src)
	}
	copyRow(rowA, rowB)
	copyRow(rowB, rowA)
	return NewMayhemPixelViewFromImage(out, out.Bounds().Min)
}

func buildSpellTimerP1Enemies() []spellTimerLivePlayer {
	keys := []string{"Galio", "Nasus", "Malphite", "Lucian", "Seraphine"}
	names := []string{"正义巨像", "沙漠死神", "熔岩巨兽", "圣枪游侠", "星籁歌姬"}
	players := []spellTimerLivePlayer{
		{RiotID: "Self#CN1", Team: "ORDER", ChampionKey: "Ahri", ChampionName: "九尾妖狐"},
	}
	for i := range keys {
		s0 := "Summoner" + spellTimerAssignSpells[i][0]
		s1 := "Summoner" + spellTimerAssignSpells[i][1]
		players = append(players, spellTimerLivePlayer{
			RiotID:          fmt.Sprintf("Enemy%d#CN1", i),
			Team:            "CHAOS",
			RawChampionName: "game_character_displayname_" + keys[i],
			ChampionKey:     keys[i],
			ChampionName:    names[i],
			Level:           6,
			RawSpells:       [2]string{s0, s1},
			Spells:          [2]string{s0, s1},
		})
	}
	return players
}

func loadSpellTimerTestIconByKey(t testing.TB, spellKey string) (*MayhemPixelView, bool) {
	t.Helper()
	b, err := os.ReadFile("testdata/spell-timer/spell-" + spellKey + ".png")
	if err != nil {
		return nil, false
	}
	v, err := decodeSpellTimerIconView(b)
	if err != nil {
		return nil, false
	}
	return v, true
}

// shiftSpellTimerViewOrigin 将局部夹具图平移到模拟整屏客户区（2880x1800）中的真实坐标原点。
func shiftSpellTimerViewOrigin(src MayhemPixelView, origin image.Point) MayhemPixelView {
	img := image.NewRGBA(image.Rect(0, 0, src.Bounds.Dx(), src.Bounds.Dy()))
	for y := 0; y < src.Bounds.Dy(); y++ {
		for x := 0; x < src.Bounds.Dx(); x++ {
			cr, cg, cb, _ := src.PixelRGB(src.Bounds.Min.X+x, src.Bounds.Min.Y+y)
			img.SetRGBA(x, y, color.RGBA{R: cr, G: cg, B: cb, A: 255})
		}
	}
	return NewMayhemPixelViewFromImage(img, origin)
}

func TestSpellTimerE2ESeraphineMissingFaceUnseenAllTenClicks(t *testing.T) {
	rawView, rawPanel, _ := spellTimerAssignFixture(t, "unseen-01.png")
	const clientW, clientH = 2880, 1800
	origin := image.Pt(
		int(math.Round(float64(clientW)/2-rawPanel.cx)),
		int(math.Round(spellTimerLineY*(float64(clientH)/spellTimerRefH)-rawPanel.line)),
	)
	view := shiftSpellTimerViewOrigin(rawView, origin)
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "PRACTICETOOL", GameTime: 200, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}
	capr := &croppingSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			HWND:       2026,
			ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
		},
		view: view,
	}
	ov := &fakeSpellTimerOverlay{}
	var lowPrioCalls atomic.Int32
	var diagMu sync.Mutex
	var diags []map[string]any

	s := &spellTimerSession{
		ctx:             context.Background(),
		done:            make(chan struct{}),
		clickWorkerDone: make(chan struct{}),
		clickNotify:     make(chan struct{}, 1),
		startedAt:       clk.Now(),
		spellIcons:      make(map[string]*MayhemPixelView),
		missingIcons:    make(map[string]bool),
		meta: spellTimerSessionMeta{
			GameID:                 9001,
			QueueID:                0,
			MapID:                  11,
			GameMode:               "PRACTICETOOL",
			SelfIdentityCandidates: []string{"Self#CN1"},
			EnemyChampionIDs: map[string]int64{
				"galio": 3, "nasus": 75, "malphite": 54, "lucian": 236, "seraphine": 147,
			},
		},
		deps: spellTimerRuntimeDeps{
			Now:        clk.Now,
			QPC:        clk.QPC,
			LiveClient: live,
			LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
				// 萨勒芬妮头像模板故意置空，复现真机故障条件
				if championID == 147 || strings.EqualFold(championKey, "Seraphine") {
					return nil, false
				}
				b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID))
				if !ok {
					return nil, false
				}
				f, err := buildSpellTimerFaceTemplate(b)
				if err != nil {
					return nil, false
				}
				return f, true
			},
			LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
				return loadSpellTimerTestIconByKey(t, spellKey)
			},
			RecordDiagnostic: func(ev map[string]any) {
				diagMu.Lock()
				diags = append(diags, ev)
				diagMu.Unlock()
			},
			RunLowPriority: func(fn func()) {
				lowPrioCalls.Add(1)
				fn()
			},
			FaceRetryInterval:   time.Hour, // 本用例只测缺失期间全程点击，不触发自动恢复
			InitialLocateDelays: []time.Duration{0},
		},
	}
	s.deps.fillDefaults()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	defer func() {
		s.cancel()
		s.faceRetryWG.Wait()
	}()

	selfTeam, enemies := selectSpellTimerEnemies(live.players, s.meta.SelfIdentityCandidates, "")
	if selfTeam == "" || len(enemies) != 5 {
		t.Fatalf("unexpected enemies: team=%q count=%d", selfTeam, len(enemies))
	}
	s.selfTeam = selfTeam
	s.capturer = capr
	s.overlay = ov
	s.qpcFreq = 1_000_000
	s.prepareEnemyAssets(enemies)

	// 首次开 Tab 定位校准
	s.mu.Lock()
	s.tabDown = true
	s.tabSeq = 1
	s.locating = true
	s.mu.Unlock()
	s.runInitialLocate(1)

	s.mu.Lock()
	calibrated := s.calibrated
	gotRows := s.layout.rows
	gotPanel := s.layout.panel
	s.mu.Unlock()
	if !calibrated || gotRows != [5]int{0, 1, 2, 3, 4} {
		t.Fatalf("initial locate failed: calibrated=%v rows=%v", calibrated, gotRows)
	}

	// 核对 spell_timer_locate 诊断：missing_faces=1 且 face_min 仅统计有模板的行（>0）
	diagMu.Lock()
	var locateDiag map[string]any
	for _, d := range diags {
		if d["event"] == "spell_timer_locate" && d["ok"] == true {
			locateDiag = d
			break
		}
	}
	diagMu.Unlock()
	if locateDiag == nil {
		t.Fatal("missing ok spell_timer_locate diagnostic")
	}
	if locateDiag["missing_faces"] != 1 {
		t.Fatalf("expected missing_faces=1, got %+v", locateDiag["missing_faces"])
	}
	if fm, _ := locateDiag["face_min"].(float64); fm <= 0 {
		t.Fatalf("expected face_min > 0 for known-face rows, got %v", fm)
	}

	// 依次点 5 行 × 2 技能，验证任一次点击后其他敌人的 Earliest/Latest 均不变
	type timerPair struct{ earliest, latest float64 }
	recorded := map[string]timerPair{}
	lowBeforeClicks := lowPrioCalls.Load()

	gameTime := 200.0
	for row := 0; row < 5; row++ {
		for slot := 0; slot < 2; slot++ {
			gameTime += 10.0
			clk.Advance(10 * time.Second)
			live.mu.Lock()
			live.stats.GameTime = gameTime
			live.mu.Unlock()

			ix, iy := spellTimerIconXY(gotPanel, false, row, slot)
			cx := int(math.Round(ix + spellTimerIconSize*gotPanel.s/2))
			cy := int(math.Round(iy + spellTimerIconSize*gotPanel.s/2))
			qpc, _ := clk.QPC()
			s.processClickQueued(spellInputEvent{
				Kind:     "click",
				Button:   "left",
				X:        cx,
				Y:        cy,
				TabQPC:   qpc - 500_000,
				ClickQPC: qpc,
			})

			s.mu.Lock()
			curRows := s.layout.rows
			s.mu.Unlock()
			if curRows != [5]int{0, 1, 2, 3, 4} {
				t.Fatalf("after clicking row=%d slot=%d, rows drifted to %v", row, slot, curRows)
			}

			snap := s.tracker.Snapshot(gameTime)
			gotMap := map[string]timerPair{}
			for _, ev := range snap {
				for _, sp := range ev.Spells {
					k := fmt.Sprintf("%d:%s", ev.EnemyID, sp.Key)
					gotMap[k] = timerPair{sp.Earliest, sp.Latest}
				}
			}
			// 之前所有敌人的计时必须保持完全不变
			for k, want := range recorded {
				got, ok := gotMap[k]
				if !ok {
					t.Fatalf("after clicking row=%d slot=%d, timer %s disappeared", row, slot, k)
				}
				if math.Abs(got.earliest-want.earliest) > 1e-6 || math.Abs(got.latest-want.latest) > 1e-6 {
					t.Fatalf("after clicking row=%d slot=%d, timer %s changed: got=%+v want=%+v", row, slot, k, got, want)
				}
			}
			wantKey := fmt.Sprintf("%d:Summoner%s", row, spellTimerAssignSpells[row][slot])
			cur, ok := gotMap[wantKey]
			if !ok {
				t.Fatalf("click row=%d slot=%d did not record %s (got=%v)", row, slot, wantKey, gotMap)
			}
			recorded[wantKey] = cur
		}
	}

	if len(recorded) != 10 {
		t.Fatalf("expected 10 timers recorded, got %d", len(recorded))
	}
	if lowPrioCalls.Load()-lowBeforeClicks < 10 {
		t.Fatalf("expected click strip capture/score in RunLowPriority (>=10), got %d", lowPrioCalls.Load()-lowBeforeClicks)
	}

	// 验证浮层 5 张卡片都在（0..4 行）
	vis, _, _, _, frame := ov.SnapshotState()
	if !vis || frame == nil {
		t.Fatalf("expected visible overlay frame, vis=%v frame=%v", vis, frame)
	}
	if len(frame.Cards) != 5 {
		t.Fatalf("expected 5 overlay cards, got %d", len(frame.Cards))
	}
	seenCardRows := map[int]bool{}
	for _, c := range frame.Cards {
		seenCardRows[c.Row] = true
	}
	for r := 0; r < 5; r++ {
		if !seenCardRows[r] {
			t.Fatalf("missing overlay card for row %d (cards=%+v)", r, frame.Cards)
		}
	}

	// 验证 spell_timer_click 诊断包含 champion_id、rows_changed、known_rows
	diagMu.Lock()
	clickCount := 0
	for _, d := range diags {
		if d["event"] != "spell_timer_click" {
			continue
		}
		clickCount++
		if cid, ok := d["champion_id"].(int64); !ok || cid <= 0 {
			t.Fatalf("click diag missing champion_id: %+v", d)
		}
		if changed, ok := d["rows_changed"].(bool); !ok || changed {
			t.Fatalf("click diag expected rows_changed=false: %+v", d)
		}
		if known, ok := d["known_rows"].(int); !ok || known != 5 {
			t.Fatalf("click diag expected known_rows=5: %+v", d)
		}
	}
	diagMu.Unlock()
	if clickCount != 10 {
		t.Fatalf("expected 10 click diagnostics, got %d", clickCount)
	}
}

func TestSpellTimerE2EDragReorderCorrectedOnNextClick(t *testing.T) {
	rawView, rawPanel, _ := spellTimerAssignFixture(t, "seen-01.png")
	const clientW, clientH = 2880, 1800
	origin := image.Pt(
		int(math.Round(float64(clientW)/2-rawPanel.cx)),
		int(math.Round(spellTimerLineY*(float64(clientH)/spellTimerRefH)-rawPanel.line)),
	)
	view := shiftSpellTimerViewOrigin(rawView, origin)
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "PRACTICETOOL", GameTime: 300, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}
	capr := &croppingSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			HWND:       2027,
			ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
		},
		view: view,
	}
	ov := &fakeSpellTimerOverlay{}
	var diagMu sync.Mutex
	var diags []map[string]any

	s := &spellTimerSession{
		ctx:             context.Background(),
		done:            make(chan struct{}),
		clickWorkerDone: make(chan struct{}),
		clickNotify:     make(chan struct{}, 1),
		startedAt:       clk.Now(),
		spellIcons:      make(map[string]*MayhemPixelView),
		missingIcons:    make(map[string]bool),
		meta: spellTimerSessionMeta{
			GameID:                 9002,
			QueueID:                0,
			MapID:                  11,
			GameMode:               "PRACTICETOOL",
			SelfIdentityCandidates: []string{"Self#CN1"},
			EnemyChampionIDs: map[string]int64{
				"galio": 3, "nasus": 75, "malphite": 54, "lucian": 236, "seraphine": 147,
			},
		},
		deps: spellTimerRuntimeDeps{
			Now:        clk.Now,
			QPC:        clk.QPC,
			LiveClient: live,
			LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
				b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID))
				if !ok {
					return nil, false
				}
				f, err := buildSpellTimerFaceTemplate(b)
				if err != nil {
					return nil, false
				}
				return f, true
			},
			LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
				return loadSpellTimerTestIconByKey(t, spellKey)
			},
			RecordDiagnostic: func(ev map[string]any) {
				diagMu.Lock()
				diags = append(diags, ev)
				diagMu.Unlock()
			},
			RunLowPriority:      func(fn func()) { fn() },
			InitialLocateDelays: []time.Duration{0},
		},
	}
	s.deps.fillDefaults()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	defer func() {
		s.cancel()
		s.faceRetryWG.Wait()
	}()

	selfTeam, enemies := selectSpellTimerEnemies(live.players, s.meta.SelfIdentityCandidates, "")
	s.selfTeam = selfTeam
	s.capturer = capr
	s.overlay = ov
	s.qpcFreq = 1_000_000
	s.prepareEnemyAssets(enemies)

	// 初始定位（未换行）
	s.mu.Lock()
	s.tabDown = true
	s.tabSeq = 1
	s.locating = true
	s.mu.Unlock()
	s.runInitialLocate(1)

	s.mu.Lock()
	gotPanel := s.layout.panel
	gotRows := s.layout.rows
	s.mu.Unlock()
	if gotRows != [5]int{0, 1, 2, 3, 4} {
		t.Fatalf("initial rows=%v", gotRows)
	}

	// 模拟玩家把第 2 行（墨菲特）和第 4 行（萨勒芬妮）拖动互换
	swapped := swapSpellTimerRowsInImage(view, gotPanel, false, 2, 4)
	capr.SetView(swapped)

	// 点击第 2 行第 0 格（现在是萨勒芬妮的 Flash）
	ix, iy := spellTimerIconXY(gotPanel, false, 2, 0)
	cx := int(math.Round(ix + spellTimerIconSize*gotPanel.s/2))
	cy := int(math.Round(iy + spellTimerIconSize*gotPanel.s/2))
	qpc, _ := clk.QPC()
	s.processClickQueued(spellInputEvent{
		Kind:     "click",
		Button:   "left",
		X:        cx,
		Y:        cy,
		TabQPC:   qpc - 300_000,
		ClickQPC: qpc,
	})

	s.mu.Lock()
	afterRows := s.layout.rows
	s.mu.Unlock()
	wantRows := [5]int{0, 1, 4, 3, 2}
	if afterRows != wantRows {
		t.Fatalf("expected rows corrected to %v, got %v", wantRows, afterRows)
	}

	// 点击应记在萨勒芬妮（enemyID=4）身上，而不是墨菲特（enemyID=2）
	snap := s.tracker.Snapshot(300)
	if len(snap) != 1 || snap[0].EnemyID != 4 {
		t.Fatalf("expected timer on Seraphine (enemyID=4), got %+v", snap)
	}

	diagMu.Lock()
	var clickDiag map[string]any
	for _, d := range diags {
		if d["event"] == "spell_timer_click" {
			clickDiag = d
		}
	}
	diagMu.Unlock()
	if clickDiag == nil || clickDiag["rows_changed"] != true || clickDiag["champion_id"] != int64(147) || clickDiag["known_rows"] != 5 {
		t.Fatalf("unexpected click diag after reorder: %+v", clickDiag)
	}
}

func TestSpellTimerResolve173BundledChampionsAndOrderAD(t *testing.T) {
	bundled := bundledChampionNames()
	if len(bundled) != 173 {
		t.Fatalf("expected 173 bundled champions, got %d", len(bundled))
	}

	// 冷启动（championMeta 未加载）：173 个英雄全部能通过 ID 流程取到非空头像模板
	a := &app{champions: &championProvider{championIDs: map[string]int{}, championMeta: map[int]championMetadata{}}}
	for wantID, zhName := range bundled {
		enemies := []spellTimerLivePlayer{
			{
				RawChampionName: "game_character_unknown_prefix_" + formatInt64(wantID),
				ChampionKey:     "unknown_" + formatInt64(wantID),
				ChampionName:    zhName,
			},
		}
		res := resolveSpellTimerEnemyChampionIDs(enemies, spellTimerSessionMeta{}, a.lookupSpellTimerChampionIDByKey, a.lookupSpellTimerChampionIDByName)
		if len(res) != 1 || res[0].ID != wantID {
			t.Fatalf("champion %d (%s) resolved to %+v", wantID, zhName, res)
		}
		face, ok := a.loadSpellTimerChampionFace(enemies[0].ChampionKey, res[0].ID)
		if !ok || len(face) == 0 {
			t.Fatalf("champion %d (%s) failed to load face template", wantID, zhName)
		}
	}

	// 验证 a → b → c → d 顺序与唯一性约束（含 NameZH / TitleZH / NameEN 及 d 步剩一人补齐）
	a.champions.championIDs["monkeyking"] = 62
	a.champions.championMeta[147] = championMetadata{
		ID:      147,
		Key:     "Seraphine",
		NameZH:  "星籁歌姬",
		TitleZH: "萨勒芬妮",
		NameEN:  "Seraphine",
	}
	meta := spellTimerSessionMeta{
		EnemyChampionIDs: map[string]int64{
			"galio": 3,
		},
		EnemyRosterMeta: []spellTimerEnemyRef{
			{ChampionID: 3},
			{ChampionID: 62},
			{ChampionID: 147},
			{ChampionID: 54},
			{ChampionID: 236},
		},
	}
	enemies := []spellTimerLivePlayer{
		// a 步：session 英雄键
		{RawChampionName: "game_character_displayname_Galio", ChampionKey: "Galio", ChampionName: "正义巨像"},
		// b 步：rawChampionName 提取键
		{RawChampionName: "character_name_MonkeyKing", ChampionKey: "MonkeyKing", ChampionName: "齐天大圣"},
		// c 步：TitleZH 比对
		{RawChampionName: "weird_format_147", ChampionKey: "weird_format_147", ChampionName: "萨勒芬妮"},
		// c 步：内置中文名表回退（championMeta 无 54）
		{RawChampionName: "weird_format_54", ChampionKey: "weird_format_54", ChampionName: "熔岩巨兽"},
		// d 步：只剩一个敌人没对上，且 EnemyRosterMeta 只剩 236
		{RawChampionName: "unknown_raw", ChampionKey: "unknown_raw", ChampionName: "未知名字"},
	}
	res := resolveSpellTimerEnemyChampionIDs(enemies, meta, a.lookupSpellTimerChampionIDByKey, a.lookupSpellTimerChampionIDByName)
	wantIDs := []int64{3, 62, 147, 54, 236}
	wantSteps := []string{"session_key", "raw_key", "champion_name", "champion_name", "session_remaining"}
	for i := range wantIDs {
		if res[i].ID != wantIDs[i] || res[i].Step != wantSteps[i] {
			t.Fatalf("enemy[%d]: got=%+v want={ID:%d Step:%s}", i, res[i], wantIDs[i], wantSteps[i])
		}
	}

	// 验证同一 ID 不会分给两个敌人；剩两个未对上时 d 步不瞎猜
	dupEnemies := []spellTimerLivePlayer{
		{ChampionKey: "Galio"},
		{ChampionKey: "Galio"},
		{ChampionKey: "UnknownOne"},
	}
	dupRes := resolveSpellTimerEnemyChampionIDs(dupEnemies, meta, nil, nil)
	if dupRes[0].ID != 3 || dupRes[1].ID != 0 || dupRes[2].ID != 0 {
		t.Fatalf("expected unique ID assignment and no guess when >1 unresolved, got %+v", dupRes)
	}
}

func TestSpellTimerEnemyStripCaptureRectCoversAllScores(t *testing.T) {
	for _, s := range []float64{0.5, 0.75, 1.0, 1.25, 1.5} {
		clientH := int(math.Round(spellTimerRefH * s))
		clientW := int(math.Round(float64(clientH) * 16.0 / 9.0))
		p := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s, s: s}
		nIcon := int(math.Round(spellTimerIconSize * p.s))
		nFace := int(math.Round(spellTimerFaceSize * p.s))
		qFace := int(math.Max(2, math.Round(1.6*p.s)))

		for _, left := range []bool{false, true} {
			strip := spellTimerEnemyStripCaptureRect(p, left, clientW, clientH)
			for r := 0; r < 5; r++ {
				// 检查技能图标 3px 放宽框全部在 strip 内
				for slot := 0; slot < 2; slot++ {
					x, y := spellTimerIconXY(p, left, r, slot)
					box := image.Rect(
						int(x-spellTimerAssignIconPad),
						int(y-spellTimerAssignIconPad),
						int(x+spellTimerAssignIconPad)+nIcon+1,
						int(y+spellTimerAssignIconPad)+nIcon+1,
					)
					if !box.In(strip) {
						t.Fatalf("s=%.2f left=%v row=%d slot=%d icon box %v not in strip %v", s, left, r, slot, box, strip)
					}
				}
				// 检查头像滑动窗口全部在 strip 内
				fxU := spellTimerFaceRightX
				if left {
					fxU = spellTimerFaceLeftX
				}
				fx := p.cx + fxU*p.s
				fy := p.line + (spellTimerFaceY+spellTimerRowPitch*float64(r))*p.s
				faceBox := image.Rect(
					int(math.Round(fx-float64(nFace)/2))-qFace,
					int(math.Round(fy-float64(nFace)/2))-qFace,
					int(math.Round(fx-float64(nFace)/2))+qFace+nFace,
					int(math.Round(fy-float64(nFace)/2))+qFace+nFace,
				)
				if !faceBox.In(strip) {
					t.Fatalf("s=%.2f left=%v row=%d face box %v not in strip %v", s, left, r, faceBox, strip)
				}
			}
		}
	}
}

func TestSpellTimerUnknownRowBackfillAndClickDiag(t *testing.T) {
	// 1. 纯函数校验：只填 -1 行，已认出行不变；有矛盾时不填
	if got, changed := fillSpellTimerUnknownRows([5]int{-1, 1, -1, 3, 4}, [5]int{0, 1, 2, 3, 4}); !changed || got != [5]int{0, 1, 2, 3, 4} {
		t.Fatalf("expected backfill to [0 1 2 3 4], got %v changed=%v", got, changed)
	}
	if got, changed := fillSpellTimerUnknownRows([5]int{-1, 1, -1, 3, 4}, [5]int{0, 2, 1, 3, 4}); changed || got != [5]int{-1, 1, -1, 3, 4} {
		t.Fatalf("expected conflict rejected, got %v changed=%v", got, changed)
	}

	// 2. 端到端校验：点到 -1 行记录 row-unknown；再次开 Tab 在缺口通过后补认 -1 行；全认清后不再多截竖条
	view, panel, es := spellTimerAssignFixture(t, "seen-01.png")
	clientW, clientH := view.Bounds.Max.X, view.Bounds.Max.Y
	clk := newFakeSpellTimerClock()
	live := &fakeSpellTimerLiveClient{
		stats:   spellTimerGameStats{GameMode: "PRACTICETOOL", GameTime: 400, MapNumber: 11},
		players: buildSpellTimerP1Enemies(),
		clock:   clk,
	}
	capr := &croppingSpellTimerCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			HWND:       2028,
			ClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
		},
		view: view,
	}
	var diagMu sync.Mutex
	var diags []map[string]any

	s := &spellTimerSession{
		ctx:             context.Background(),
		done:            make(chan struct{}),
		clickWorkerDone: make(chan struct{}),
		clickNotify:     make(chan struct{}, 1),
		startedAt:       clk.Now(),
		spellIcons:      make(map[string]*MayhemPixelView),
		missingIcons:    make(map[string]bool),
		meta: spellTimerSessionMeta{
			SelfIdentityCandidates: []string{"Self#CN1"},
		},
		deps: spellTimerRuntimeDeps{
			Now:        clk.Now,
			QPC:        clk.QPC,
			LiveClient: live,
			RecordDiagnostic: func(ev map[string]any) {
				diagMu.Lock()
				diags = append(diags, ev)
				diagMu.Unlock()
			},
			RunLowPriority:     func(fn func()) { fn() },
			NotchConfirmDelays: []time.Duration{0},
		},
	}
	s.deps.fillDefaults()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	defer s.cancel()

	_, enemies := selectSpellTimerEnemies(live.players, s.meta.SelfIdentityCandidates, "")
	tracked := make([]spellTimerTrackedEnemy, len(enemies))
	for i, e := range enemies {
		tracked[i] = toSpellTimerTrackedEnemy(i, e)
	}
	s.selfTeam = "ORDER"
	s.enemies = enemies
	s.enemyChampionIDs = []int64{3, 75, 54, 236, 147}
	s.tracker = newSpellTimerTracker(tracked)
	s.capturer = capr
	s.overlay = &fakeSpellTimerOverlay{}
	s.qpcFreq = 1_000_000
	s.calibrated = true
	s.lastClientRect = capr.winInfo.ClientRect
	s.layout = spellTimerLayout{panel: panel, left: false, rows: [5]int{-1, 1, -1, 3, 4}}

	// 场景 A：第 0 和第 2 行模板缺失且同技能 -> 点第 0 行（-1）应记 result="row-unknown"
	ambig := append([]spellTimerEnemy(nil), es...)
	ambig[0].face = nil
	ambig[2].face = nil
	s.enemyTemplates = ambig

	ix, iy := spellTimerIconXY(panel, false, 0, 0)
	qpc, _ := clk.QPC()
	s.processClickQueued(spellInputEvent{
		Kind:     "click",
		Button:   "left",
		X:        int(math.Round(ix + spellTimerIconSize*panel.s/2)),
		Y:        int(math.Round(iy + spellTimerIconSize*panel.s/2)),
		TabQPC:   qpc - 100_000,
		ClickQPC: qpc,
	})

	diagMu.Lock()
	foundUnknown := false
	for _, d := range diags {
		if d["event"] == "spell_timer_click" && d["result"] == "row-unknown" && d["champion_id"] == int64(0) && d["known_rows"] == 3 {
			foundUnknown = true
		}
	}
	diagMu.Unlock()
	if !foundUnknown {
		t.Fatalf("expected row-unknown click diag, got %+v", diags)
	}

	// 场景 B：模板恢复后再次开 Tab，缺口确认通过后自动截竖条把 -1 行补齐
	s.mu.Lock()
	s.enemyTemplates = append([]spellTimerEnemy(nil), es...)
	s.mu.Unlock()
	beforeCaps := capr.RectCount()
	s.onTabDown()
	waitSpellTimerCondition(t, time.Second, "unknown rows backfilled", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.layout.rows == [5]int{0, 1, 2, 3, 4}
	})
	if capr.RectCount()-beforeCaps != 2 {
		t.Fatalf("expected 1 notch capture + 1 strip backfill capture, got %d", capr.RectCount()-beforeCaps)
	}

	// 场景 C：已经没有 -1 行且无记录时，再次开 Tab 不多截图
	s.onTabUp()
	afterFillCaps := capr.RectCount()
	s.onTabDown()
	time.Sleep(20 * time.Millisecond)
	if capr.RectCount() != afterFillCaps {
		t.Fatalf("expected zero extra captures when no -1 rows and no active timers, got %d", capr.RectCount()-afterFillCaps)
	}
}

func TestSpellTimerFaceMissingRetryAndDiagnostics(t *testing.T) {
	longRaw := "game_character_displayname_" + strings.Repeat("SeraphineExtraPrefix", 6)

	// 子用例 1：第 2 次重试加载成功 -> 首次记一条 face_missing，重试替换 enemyTemplates，不再记 final=true
	t.Run("recovers_on_second_retry", func(t *testing.T) {
		var attempts atomic.Int32
		var diagMu sync.Mutex
		var diags []map[string]any
		b, ok := bundledChampionIcon("/lol-game-data/assets/v1/champion-icons/147.png")
		if !ok {
			t.Fatal("missing bundled icon 147")
		}
		validFace, err := buildSpellTimerFaceTemplate(b)
		if err != nil {
			t.Fatal(err)
		}

		s := &spellTimerSession{
			done:            make(chan struct{}),
			clickWorkerDone: make(chan struct{}),
			clickNotify:     make(chan struct{}, 1),
			spellIcons:      make(map[string]*MayhemPixelView),
			missingIcons:    make(map[string]bool),
			meta: spellTimerSessionMeta{
				EnemyChampionIDs: map[string]int64{"seraphine": 147},
			},
			deps: spellTimerRuntimeDeps{
				LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
					if attempts.Add(1) < 3 { // 首次 + 第 1 次重试失败；第 2 次重试成功
						return nil, false
					}
					return validFace, true
				},
				RecordDiagnostic: func(ev map[string]any) {
					diagMu.Lock()
					diags = append(diags, ev)
					diagMu.Unlock()
				},
				FaceRetryInterval: 5 * time.Millisecond,
			},
		}
		s.deps.fillDefaults()
		s.ctx, s.cancel = context.WithCancel(context.Background())
		defer func() {
			s.cancel()
			s.faceRetryWG.Wait()
		}()

		s.prepareEnemyAssets([]spellTimerLivePlayer{
			{
				RiotID:          "SecretPlayer#9999",
				SummonerName:    "SecretPlayer",
				Team:            "CHAOS",
				RawChampionName: longRaw,
				ChampionKey:     "Seraphine",
				ChampionName:    "星籁歌姬",
			},
		})
		s.faceRetryWG.Wait()

		s.mu.Lock()
		gotFace := s.enemyTemplates[0].face
		s.mu.Unlock()
		if len(gotFace) == 0 {
			t.Fatal("expected face template recovered after retry")
		}

		diagMu.Lock()
		rawJSON, _ := json.Marshal(diags)
		faceDiags := 0
		for _, d := range diags {
			if d["event"] == "spell_timer_face_missing" {
				faceDiags++
				if d["final"] != false || d["step"] != "load_face" {
					t.Fatalf("unexpected face missing diag: %+v", d)
				}
				if rs, _ := d["raw_champion_name"].(string); len([]rune(rs)) > 80 {
					t.Fatalf("raw_champion_name not truncated to 80: len=%d", len([]rune(rs)))
				}
			}
		}
		diagMu.Unlock()
		if faceDiags != 1 {
			t.Fatalf("expected exactly 1 initial face_missing diag, got %d", faceDiags)
		}
		if strings.Contains(string(rawJSON), "SecretPlayer") {
			t.Fatalf("player name leaked into diagnostics: %s", string(rawJSON))
		}
	})

	// 子用例 2：3 次重试全部失败 -> 首次记一条，3 次用完后再记一条 final=true
	t.Run("exhausts_three_retries_and_logs_final", func(t *testing.T) {
		var attempts atomic.Int32
		var diagMu sync.Mutex
		var diags []map[string]any

		s := &spellTimerSession{
			done:            make(chan struct{}),
			clickWorkerDone: make(chan struct{}),
			clickNotify:     make(chan struct{}, 1),
			spellIcons:      make(map[string]*MayhemPixelView),
			missingIcons:    make(map[string]bool),
			deps: spellTimerRuntimeDeps{
				LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
					attempts.Add(1)
					return nil, false
				},
				RecordDiagnostic: func(ev map[string]any) {
					diagMu.Lock()
					diags = append(diags, ev)
					diagMu.Unlock()
				},
				FaceRetryInterval: 5 * time.Millisecond,
			},
		}
		s.deps.fillDefaults()
		s.ctx, s.cancel = context.WithCancel(context.Background())
		defer func() {
			s.cancel()
			s.faceRetryWG.Wait()
		}()

		s.prepareEnemyAssets([]spellTimerLivePlayer{
			{
				RiotID:          "PrivateUser#0001",
				Team:            "CHAOS",
				RawChampionName: "unrecognized_raw",
				ChampionKey:     "unrecognized_raw",
				ChampionName:    "未知英雄",
			},
		})
		s.faceRetryWG.Wait()

		if attempts.Load() != 4 { // 首次 1 次 + 重试 3 次
			t.Fatalf("expected 4 total face load attempts, got %d", attempts.Load())
		}

		diagMu.Lock()
		rawJSON, _ := json.Marshal(diags)
		var faceEvents []map[string]any
		for _, d := range diags {
			if d["event"] == "spell_timer_face_missing" {
				faceEvents = append(faceEvents, d)
			}
		}
		diagMu.Unlock()
		if len(faceEvents) != 2 {
			t.Fatalf("expected 2 face_missing events (initial + final), got %d: %+v", len(faceEvents), faceEvents)
		}
		if faceEvents[0]["final"] != false || faceEvents[0]["step"] != "resolve_id" {
			t.Fatalf("unexpected initial face_missing: %+v", faceEvents[0])
		}
		if faceEvents[1]["final"] != true || faceEvents[1]["retries"] != 3 || faceEvents[1]["step"] != "resolve_id" {
			t.Fatalf("unexpected final face_missing: %+v", faceEvents[1])
		}
		if strings.Contains(string(rawJSON), "PrivateUser") {
			t.Fatalf("player name leaked into diagnostics: %s", string(rawJSON))
		}
	})
}
