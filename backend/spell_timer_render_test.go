package main

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeSolidSpellIcon(col color.RGBA, size int) *MayhemPixelView {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	return &v
}

func countMatchingPixels(frame *spellTimerOverlayFrame, rect image.Rectangle, match func(r, g, b, a uint8) bool) int {
	local := rect.Sub(frame.Rect.Min)
	count := 0
	for y := local.Min.Y; y < local.Max.Y; y++ {
		if y < 0 || y >= frame.Height {
			continue
		}
		for x := local.Min.X; x < local.Max.X; x++ {
			if x < 0 || x >= frame.Width {
				continue
			}
			off := (y*frame.Width + x) * 4
			b, g, r, a := frame.BGRA[off], frame.BGRA[off+1], frame.BGRA[off+2], frame.BGRA[off+3]
			if match(r, g, b, a) {
				count++
			}
		}
	}
	return count
}

func TestSpellTimerRenderThreeStatesAndIconProgress(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	icons := map[string]*MayhemPixelView{
		"SummonerFlash":    makeSolidSpellIcon(color.RGBA{R: 220, G: 200, B: 60, A: 255}, 32),
		"SummonerTeleport": makeSolidSpellIcon(color.RGBA{R: 150, G: 80, B: 230, A: 255}, 32),
		"SummonerDot":      makeSolidSpellIcon(color.RGBA{R: 230, G: 90, B: 40, A: 255}, 32),
	}
	cards := []spellTimerRowCard{
		{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 520, Latest: 520, State: spellTimerCooling, Progress: 0.25, Remaining: 200},
			},
		},
		{
			Row: 2,
			Spells: []spellTimerSpellView{
				{Key: "SummonerTeleport", Earliest: 480, Latest: 535, State: spellTimerMaybe, Progress: 1.0, Remaining: 35},
				{Key: "SummonerDot", Earliest: 450, Latest: 450, State: spellTimerCooling, Progress: 0.6, Remaining: 70},
			},
		},
	}

	frame := renderSpellTimerOverlay(panel, false, 2560, 1440, cards, icons, spellTimerFakeRasterizer{})
	if frame == nil {
		t.Fatalf("expected non-nil overlay frame")
	}
	if len(frame.Cards) != 2 {
		t.Fatalf("expected 2 cards (rows 0 and 2 only), got %d", len(frame.Cards))
	}
	if frame.Cards[0].Row != 0 || frame.Cards[1].Row != 2 {
		t.Fatalf("unexpected card rows: %+v", frame.Cards)
	}
	// 行 1 没有记录，不应有不透明像素
	row1CenterY := int(math.Round(panel.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*1)*panel.s))
	row1Band := image.Rect(frame.Rect.Min.X, row1CenterY-10, frame.Rect.Max.X, row1CenterY+10)
	if nonZero := countMatchingPixels(frame, row1Band, func(_, _, _, a uint8) bool { return a > 0 }); nonZero != 0 {
		t.Fatalf("row 1 has no records, expected 0 opaque pixels, got %d", nonZero)
	}

	// 验证单技能高度=46、双技能高度=83、宽度=220
	if got := frame.Cards[0].Rect.Dx(); got != 220 {
		t.Fatalf("card width = %d, want 220", got)
	}
	if got := frame.Cards[0].Rect.Dy(); got != 46 {
		t.Fatalf("1-spell card height = %d, want 46", got)
	}
	if got := frame.Cards[1].Rect.Dy(); got != 83 {
		t.Fatalf("2-spell card height = %d, want 83", got)
	}

	// 验证冷却中图标上方暗、下方亮（Progress=0.25）
	c0 := frame.Cards[0].Rect.Sub(frame.Rect.Min)
	iconTopY := c0.Min.Y + (46-29)/2 + 3
	iconBotY := c0.Min.Y + (46-29)/2 + 26
	iconMidX := c0.Min.X + 9 + 14
	topOff := (iconTopY*frame.Width + iconMidX) * 4
	botOff := (iconBotY*frame.Width + iconMidX) * 4
	if frame.BGRA[botOff+2] <= frame.BGRA[topOff+2]+40 {
		t.Fatalf("expected bottom of cooling icon brighter than top: topR=%d botR=%d", frame.BGRA[topOff+2], frame.BGRA[botOff+2])
	}

	// 验证「可能就绪」黄色像素 (#f6c861) 存在，且已就绪绿色像素 (#5fd99a) 已移除（P2）
	yellowPx := countMatchingPixels(frame, frame.Cards[1].Rect, func(r, g, b, a uint8) bool {
		return a == 255 && r == 0xf6 && g == 0xc8 && b == 0x61
	})
	if yellowPx == 0 {
		t.Fatalf("expected yellow pixels for maybe-ready text")
	}
	greenPx := countMatchingPixels(frame, frame.Cards[1].Rect, func(r, g, b, a uint8) bool {
		return a == 255 && r == 0x5f && g == 0xd9 && b == 0x9a
	})
	if greenPx != 0 {
		t.Fatalf("ready green pixels must be removed, got %d", greenPx)
	}

	// 验证文案规范：只出现允许的文案（不再有「已就绪」）
	p1, _, s1, _ := spellTimerCardTexts(cards[0].Spells[0])
	if p1 != "08:40" || s1 != "剩 3:20" {
		t.Fatalf("cooling texts = (%q, %q), want (08:40, 剩 3:20)", p1, s1)
	}
	p2, _, s2, _ := spellTimerCardTexts(cards[1].Spells[0])
	if p2 != "可能就绪" || s2 != "最晚 08:55" {
		t.Fatalf("maybe texts = (%q, %q), want (可能就绪, 最晚 08:55)", p2, s2)
	}
	p3, _, s3, _ := spellTimerCardTexts(spellTimerSpellView{Key: "SummonerDot", State: spellTimerUp})
	if p3 != "" || s3 != "" {
		t.Fatalf("ready texts must be empty after P2 removal, got (%q, %q)", p3, s3)
	}
}

func TestSpellTimerRenderSidesAndClampInBounds(t *testing.T) {
	cards := []spellTimerRowCard{
		{Row: 0, Spells: []spellTimerSpellView{{Key: "SummonerFlash", Earliest: 300, Latest: 300, State: spellTimerCooling, Remaining: 120}}},
	}

	// 敌方在右侧，宽屏不越界：左边 = cx + 780*s
	panelRight := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	plRight := computeSpellTimerCardRects(panelRight, false, 2560, 1440, cards)
	if len(plRight) != 1 || plRight[0].Rect.Min.X != 2060 {
		t.Fatalf("right-side card X = %+v, want Min.X=2060", plRight)
	}

	// 敌方在左侧，宽屏不越界：右边 = cx - 784*s
	plLeft := computeSpellTimerCardRects(panelRight, true, 2560, 1440, cards)
	if len(plLeft) != 1 || plLeft[0].Rect.Max.X != 496 {
		t.Fatalf("left-side card Max.X = %+v, want Max.X=496", plLeft)
	}

	// 窄屏右侧出界：往里收到 clientW - cardW
	plClampRight := computeSpellTimerCardRects(spellTimerPanel{cx: 960, line: 300, s: 1.0}, false, 1600, 900, cards)
	if len(plClampRight) != 1 || plClampRight[0].Rect.Max.X != 1600 || plClampRight[0].Rect.Min.X != 1380 {
		t.Fatalf("clamped right card = %+v, want [1380,1600]", plClampRight)
	}

	// 窄屏左侧出界：往里收到 0
	plClampLeft := computeSpellTimerCardRects(spellTimerPanel{cx: 600, line: 300, s: 1.0}, true, 1600, 900, cards)
	if len(plClampLeft) != 1 || plClampLeft[0].Rect.Min.X != 0 || plClampLeft[0].Rect.Max.X != 220 {
		t.Fatalf("clamped left card = %+v, want [0,220]", plClampLeft)
	}
}

func TestSpellTimerLiveSelectEnemiesAndCachedCosmic(t *testing.T) {
	players := []spellTimerLivePlayer{
		{RiotID: "Me#KR1", Team: "ORDER", ChampionKey: "Ahri"},
		{RiotID: "Ally1#KR1", Team: "ORDER", ChampionKey: "LeeSin"},
		{RiotID: "Enemy1#KR1", Team: "CHAOS", ChampionKey: "Lux", RawSpells: [2]string{"GeneratedTip_SummonerSpell_SummonerFlash_DisplayName", "GeneratedTip_SummonerSpell_SummonerTeleport_DisplayName"}, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}},
		{RiotID: "Enemy2#KR1", Team: "CHAOS", ChampionKey: "Ziggs"},
	}
	team, enemies := selectSpellTimerEnemies(players, []string{"Me#KR1"}, "")
	if team != "ORDER" || len(enemies) != 2 || enemies[0].ChampionKey != "Lux" {
		t.Fatalf("selectSpellTimerEnemies = (%q, %+v)", team, enemies)
	}

	// LCU 名字未命中时回退 activeplayername
	team2, enemies2 := selectSpellTimerEnemies(players, []string{"Unknown#KR1"}, "Me#KR1")
	if team2 != "ORDER" || len(enemies2) != 2 {
		t.Fatalf("fallback activeplayername failed: (%q, %d)", team2, len(enemies2))
	}

	// 国服只读缓存：同英雄、主副系相同、>=3 场且全带 8347 -> Yes
	mkMatch := func(perks []int64) gameplayMatch {
		return gameplayMatch{
			Participants: []gameplayParticipant{
				{ChampionID: 99, PrimaryStyleID: 8200, SubStyleID: 8300, PerkIDs: perks},
			},
		}
	}
	if c, src := lookupCachedSpellTimerCosmicFromMatches([]gameplayMatch{
		mkMatch([]int64{8229, 8347}),
		mkMatch([]int64{8229, 8347}),
		mkMatch([]int64{8229, 8347}),
	}, 99, 8200, 8300); c != spellTimerCosmicYes || src != "history" {
		t.Fatalf("expected cosmic yes/history, got (%v, %q)", c, src)
	}
	// 少于 3 场 -> Unknown（绝不能判成 No）
	if c, _ := lookupCachedSpellTimerCosmicFromMatches([]gameplayMatch{
		mkMatch([]int64{8229, 8347}),
		mkMatch([]int64{8229, 8347}),
	}, 99, 8200, 8300); c != spellTimerCosmicUnknown {
		t.Fatalf("expected unknown for <3 games, got %v", c)
	}
	// 有一场没带 8347 -> Unknown（绝不能判成 No）
	if c, _ := lookupCachedSpellTimerCosmicFromMatches([]gameplayMatch{
		mkMatch([]int64{8229, 8347}),
		mkMatch([]int64{8229, 8347}),
		mkMatch([]int64{8229, 8304}),
	}, 99, 8200, 8300); c != spellTimerCosmicUnknown {
		t.Fatalf("expected unknown when not all games have 8347, got %v", c)
	}
}

type countingSpellTimerRasterizer struct {
	base      spellTimerFakeRasterizer
	rasterOps atomic.Int32
}

func (c *countingSpellTimerRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	return c.base.Measure(text, style)
}

func (c *countingSpellTimerRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	c.rasterOps.Add(1)
	return c.base.Rasterize(text, style)
}

func makeGradientSpellIcon(size int, seed uint8) *MayhemPixelView {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*7 + int(seed)*13) % 256),
				G: uint8((y*9 + int(seed)*5) % 256),
				B: uint8((x*3 + y*5 + int(seed)*11) % 256),
				A: 255,
			})
		}
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	return &v
}

func TestSpellTimerRendererPixelExactMatch(t *testing.T) {
	icons := map[string]*MayhemPixelView{
		"SummonerFlash":    makeGradientSpellIcon(32, 1),
		"SummonerTeleport": makeGradientSpellIcon(48, 2),
		"SummonerDot":      makeGradientSpellIcon(24, 3),
		"SummonerHeal":     makeGradientSpellIcon(32, 4),
	}
	renderer := newSpellTimerRenderer()
	rast := spellTimerFakeRasterizer{}

	cases := []struct {
		name    string
		panel   spellTimerPanel
		left    bool
		w, h    int
		cards   []spellTimerRowCard
		noIcons bool
	}{
		{
			name:  "1440p_right_mixed_states",
			panel: spellTimerPanel{cx: 1280, line: 406.4, s: 1.0},
			left:  false,
			w:     2560, h: 1440,
			cards: []spellTimerRowCard{
				{Row: 0, Spells: []spellTimerSpellView{
					{Key: "SummonerFlash", Earliest: 520, Latest: 520, State: spellTimerCooling, Progress: 0.0, Remaining: 300},
				}},
				{Row: 1, Spells: []spellTimerSpellView{
					{Key: "SummonerTeleport", Earliest: 480, Latest: 535, State: spellTimerCooling, Progress: 0.17, Remaining: 185},
					{Key: "SummonerDot", Earliest: 300, Latest: 300, State: spellTimerCooling, Progress: 0.83, Remaining: 25},
				}},
				{Row: 3, Spells: []spellTimerSpellView{
					{Key: "SummonerHeal", Earliest: 410, Latest: 450, State: spellTimerMaybe, Progress: 1.0, Remaining: 20},
					{Key: "SummonerMissing", Earliest: 380, Latest: 420, State: spellTimerMaybe, Progress: 1.0, Remaining: 10},
				}},
			},
		},
		{
			name:  "1080p_left_cooling_half",
			panel: spellTimerPanel{cx: 960, line: 304.8, s: 0.75},
			left:  true,
			w:     1920, h: 1080,
			cards: []spellTimerRowCard{
				{Row: 0, Spells: []spellTimerSpellView{
					{Key: "SummonerFlash", Earliest: 615, Latest: 615, State: spellTimerCooling, Progress: 0.5, Remaining: 150},
					{Key: "SummonerDot", Earliest: 500, Latest: 500, State: spellTimerCooling, Progress: 1.0, Remaining: 1},
				}},
			},
		},
		{
			name:  "4k_right_no_icons",
			panel: spellTimerPanel{cx: 1920, line: 609.6, s: 1.5},
			left:  false,
			w:     3840, h: 2160,
			cards: []spellTimerRowCard{
				{Row: 2, Spells: []spellTimerSpellView{
					{Key: "SummonerFlash", Earliest: 700, Latest: 700, State: spellTimerCooling, Progress: 0.37, Remaining: 99},
				}},
			},
			noIcons: true,
		},
		{
			name:  "tiny_height_clamped_overlap",
			panel: spellTimerPanel{cx: 800, line: 20, s: 1.0},
			left:  false,
			w:     1600, h: 90,
			cards: []spellTimerRowCard{
				{Row: 0, Spells: []spellTimerSpellView{
					{Key: "SummonerFlash", Earliest: 300, Latest: 300, State: spellTimerCooling, Progress: 0.4, Remaining: 120},
				}},
				{Row: 1, Spells: []spellTimerSpellView{
					{Key: "SummonerDot", Earliest: 260, Latest: 300, State: spellTimerMaybe, Progress: 1.0, Remaining: 20},
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useIcons := icons
			if tc.noIcons {
				useIcons = nil
			}
			want := renderSpellTimerOverlay(tc.panel, tc.left, tc.w, tc.h, tc.cards, useIcons, rast)
			got, reused := renderer.Render(tc.panel, tc.left, tc.w, tc.h, tc.cards, useIcons, rast)
			if reused {
				t.Fatalf("first render for %s should not be marked reused", tc.name)
			}
			if want == nil || got == nil {
				t.Fatalf("unexpected nil frame: want=%v got=%v", want, got)
			}
			if got.Rect != want.Rect || got.Width != want.Width || got.Height != want.Height {
				t.Fatalf("geometry mismatch: got=(%v %dx%d) want=(%v %dx%d)", got.Rect, got.Width, got.Height, want.Rect, want.Width, want.Height)
			}
			if !bytes.Equal(got.BGRA, want.BGRA) {
				t.Fatalf("pixel mismatch between cached renderer and baseline for %s", tc.name)
			}
			// 再次调用相同内容应复用上一帧且逐字节一致
			got2, reused2 := renderer.Render(tc.panel, tc.left, tc.w, tc.h, tc.cards, useIcons, rast)
			if !reused2 || got2 != got {
				t.Fatalf("expected reused frame on identical input")
			}
		})
	}
}

func TestSpellTimerRendererSkipRedrawProgressAndConcurrency(t *testing.T) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	iconA := makeGradientSpellIcon(32, 7)
	icons := map[string]*MayhemPixelView{"SummonerFlash": iconA}
	rast := &countingSpellTimerRasterizer{}
	renderer := newSpellTimerRenderer()

	// 1. 冷却中图标进度变化：小变化不改变暗区行数则跳过，跨过像素行边界则重绘
	cards := []spellTimerRowCard{{
		Row: 0,
		Spells: []spellTimerSpellView{
			{Key: "SummonerFlash", Earliest: 520, Latest: 520, State: spellTimerCooling, Progress: 0.10, Remaining: 200},
		},
	}}
	f1, reused := renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
	if reused || f1 == nil {
		t.Fatalf("initial render should produce fresh frame")
	}
	opsAfterFirst := rast.rasterOps.Load()
	if opsAfterFirst == 0 {
		t.Fatalf("expected rasterizer calls on initial render")
	}

	// 相同可见内容不重绘，也不调用 rasterizer
	f2, reused := renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
	if !reused || f2 != f1 || rast.rasterOps.Load() != opsAfterFirst {
		t.Fatalf("identical frame should skip redraw: reused=%v ops=%d->%d", reused, opsAfterFirst, rast.rasterOps.Load())
	}

	// Progress 从 0.10 推进到 0.50（剩余文案故意保持一致以单独测试图标进度），必须重绘且逐像素一致
	cards[0].Spells[0].Progress = 0.50
	f3, reused := renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
	if reused || f3 == f1 {
		t.Fatalf("icon progress change crossing pixel row must trigger redraw")
	}
	want3 := renderSpellTimerOverlay(panel, false, 2560, 1440, cards, icons, rast)
	if !bytes.Equal(f3.BGRA, want3.BGRA) {
		t.Fatalf("icon progress updated frame pixels mismatch baseline")
	}

	// 2. 可能就绪状态即使 Progress 数值变化，实际可见内容相同应跳过重绘（P2 已移除「已就绪」绘制）
	maybeCards := []spellTimerRowCard{{
		Row: 0,
		Spells: []spellTimerSpellView{
			{Key: "SummonerFlash", Earliest: 300, Latest: 340, State: spellTimerMaybe, Progress: 0.9, Remaining: 20},
		},
	}}
	fr1, reused := renderer.Render(panel, false, 2560, 1440, maybeCards, icons, rast)
	if reused || fr1 == nil {
		t.Fatalf("maybe state transition must redraw")
	}
	maybeCards[0].Spells[0].Progress = 1.0
	fr2, reused := renderer.Render(panel, false, 2560, 1440, maybeCards, icons, rast)
	if !reused || fr2 != fr1 {
		t.Fatalf("maybe state with same visible pixels should skip redraw")
	}

	// 3. 缓存有界性验证
	for i := 0; i < spellTimerMaxCardCache+10; i++ {
		p := spellTimerPanel{cx: 1280, line: 406.4, s: 0.5 + float64(i)*0.03}
		_, _ = renderer.Render(p, false, 2560, 1440, maybeCards, icons, rast)
	}
	renderer.mu.Lock()
	cardCacheLen := len(renderer.cardCache)
	iconCacheLen := len(renderer.iconCache)
	renderer.mu.Unlock()
	if cardCacheLen > spellTimerMaxCardCache {
		t.Fatalf("card cache exceeded bound: %d > %d", cardCacheLen, spellTimerMaxCardCache)
	}
	if iconCacheLen > spellTimerMaxIconCache {
		t.Fatalf("icon cache exceeded bound: %d > %d", iconCacheLen, spellTimerMaxIconCache)
	}

	// 4. 并发 Render / Reset 竞态安全验证
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; step < 30; step++ {
				localCards := []spellTimerRowCard{{
					Row: id % 5,
					Spells: []spellTimerSpellView{{
						Key:       "SummonerFlash",
						Earliest:  float64(400 + step),
						Latest:    float64(400 + step),
						State:     spellTimerCooling,
						Progress:  float64(step%10) / 10.0,
						Remaining: float64(100 - step),
					}},
				}}
				_, _ = renderer.Render(panel, false, 2560, 1440, localCards, icons, spellTimerFakeRasterizer{})
				if step%11 == 0 {
					renderer.Reset()
				}
			}
		}(g)
	}
	wg.Wait()
}

type recordingSpellTimerOverlay struct {
	mu      sync.Mutex
	shows   int
	hides   int
	origins []image.Point
	frames  []*spellTimerOverlayFrame
}

func (o *recordingSpellTimerOverlay) Show(origin image.Point, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	o.shows++
	o.origins = append(o.origins, origin)
	o.frames = append(o.frames, frame)
	o.mu.Unlock()
}

func (o *recordingSpellTimerOverlay) Hide() {
	o.mu.Lock()
	o.hides++
	o.mu.Unlock()
}

func (o *recordingSpellTimerOverlay) Close() {}

func TestSpellTimerSessionSkipRedrawHideShowAndMove(t *testing.T) {
	ov := &recordingSpellTimerOverlay{}
	tracker := newSpellTimerTracker(nil)
	// 注册敌人并记录一条闪现，在 370s 时处于「可能就绪」展示窗口内（Earliest≈354.24, Latest=400），确保两次快照内容完全相同
	tracker.UpdateEnemy(100, spellTimerTrackedEnemy{
		ID:     0,
		Spells: [2]string{"SummonerFlash", "SummonerDot"},
	})
	tracker.Record(0, "SummonerFlash", 100, 100, 100_000_000)

	nowSec := 370.0
	sess := &spellTimerSession{
		deps: spellTimerRuntimeDeps{
			Now: func() time.Time { return time.Unix(1700000000, 0) },
			QPC: func() (int64, int64) { return int64(nowSec * 1_000_000), 1_000_000 },
		},
		overlay:        ov,
		rasterizer:     spellTimerFakeRasterizer{},
		tracker:        tracker,
		tabDown:        true,
		calibrated:     true,
		hasBaseTime:    true,
		baseGameTime:   nowSec,
		baseQPC:        int64(nowSec * 1_000_000),
		qpcFreq:        1_000_000,
		lastClientRect: MayhemWindowRect{X: 100, Y: 50, W: 2560, H: 1440},
		layout: spellTimerLayout{
			panel: spellTimerPanel{cx: 1280, line: 406.4, s: 1.0},
			left:  false,
			rows:  [5]int{0, -1, -1, -1, -1},
		},
	}

	// 1. 首次渲染并显示
	sess.renderAndShowOverlay()
	if ov.shows != 1 || sess.redrawCount != 1 {
		t.Fatalf("first show: shows=%d redrawCount=%d, want 1/1", ov.shows, sess.redrawCount)
	}
	firstFrame := ov.frames[0]

	// 2. 内容和坐标均未变且浮层可见，应跳过 Show
	sess.renderAndShowOverlay()
	if ov.shows != 1 || sess.redrawCount != 1 {
		t.Fatalf("unchanged visible overlay should skip Show: shows=%d redrawCount=%d", ov.shows, sess.redrawCount)
	}

	// 3. 隐藏再显示：虽复用同一帧位图，但必须重新 Show
	sess.hideOverlay()
	if ov.hides != 1 {
		t.Fatalf("expected 1 hide, got %d", ov.hides)
	}
	sess.renderAndShowOverlay()
	if ov.shows != 2 || ov.frames[1] != firstFrame {
		t.Fatalf("hide then show must call Show with cached frame: shows=%d sameFrame=%v", ov.shows, ov.frames[1] == firstFrame)
	}

	// 4. 窗口坐标改变：虽复用同一帧位图，但必须以新坐标重新 Show
	sess.mu.Lock()
	sess.lastClientRect.X = 320
	sess.lastClientRect.Y = 180
	sess.mu.Unlock()
	sess.renderAndShowOverlay()
	if ov.shows != 3 || ov.origins[2] != image.Pt(320, 180) || ov.frames[2] != firstFrame {
		t.Fatalf("origin move must call Show with new origin: shows=%d origin=%v sameFrame=%v", ov.shows, ov.origins[2], ov.frames[2] == firstFrame)
	}
}

func makeSpellTimerBenchData() (spellTimerPanel, map[string]*MayhemPixelView, []spellTimerRowCard) {
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	icons := map[string]*MayhemPixelView{
		"SummonerFlash":    makeGradientSpellIcon(32, 1),
		"SummonerTeleport": makeGradientSpellIcon(32, 2),
		"SummonerDot":      makeGradientSpellIcon(32, 3),
		"SummonerHeal":     makeGradientSpellIcon(32, 4),
		"SummonerBarrier":  makeGradientSpellIcon(32, 5),
	}
	keys := []string{"SummonerFlash", "SummonerTeleport", "SummonerDot", "SummonerHeal", "SummonerBarrier"}
	cards := make([]spellTimerRowCard, 5)
	for row := 0; row < 5; row++ {
		cards[row] = spellTimerRowCard{
			Row: row,
			Spells: []spellTimerSpellView{
				{Key: keys[row], Earliest: 520 + float64(row*10), Latest: 520 + float64(row*10), State: spellTimerCooling, Progress: 0.35, Remaining: 180 - float64(row*7)},
				{Key: keys[(row+1)%len(keys)], Earliest: 460 + float64(row*5), Latest: 510 + float64(row*5), State: spellTimerMaybe, Progress: 1.0, Remaining: 30},
			},
		}
	}
	return panel, icons, cards
}

// BenchmarkSpellTimerRenderCold 基准：无缓存冷态逐帧全量重画（5 行双技能卡片）。
func BenchmarkSpellTimerRenderCold(b *testing.B) {
	panel, icons, cards := makeSpellTimerBenchData()
	rast := spellTimerFakeRasterizer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cards[0].Spells[0].Remaining = float64(180 - (i % 120))
		frame := renderSpellTimerOverlay(panel, false, 2560, 1440, cards, icons, rast)
		if frame == nil {
			b.Fatal("nil frame")
		}
	}
}

// BenchmarkSpellTimerRenderWarmStatic 基准：热态静态层缓存命中（倒计时秒数变化触发重绘）。
func BenchmarkSpellTimerRenderWarmStatic(b *testing.B) {
	panel, icons, cards := makeSpellTimerBenchData()
	rast := spellTimerFakeRasterizer{}
	renderer := newSpellTimerRenderer()
	// 预热静态层缓存
	_, _ = renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cards[0].Spells[0].Remaining = float64(180 - (i % 120))
		frame, _ := renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
		if frame == nil {
			b.Fatal("nil frame")
		}
	}
}

// BenchmarkSpellTimerRenderWarmSkip 基准：热态可见内容未变跳过重绘。
func BenchmarkSpellTimerRenderWarmSkip(b *testing.B) {
	panel, icons, cards := makeSpellTimerBenchData()
	rast := spellTimerFakeRasterizer{}
	renderer := newSpellTimerRenderer()
	_, _ = renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame, reused := renderer.Render(panel, false, 2560, 1440, cards, icons, rast)
		if frame == nil || !reused {
			b.Fatalf("expected reused frame, got frame=%v reused=%v", frame != nil, reused)
		}
	}
}
