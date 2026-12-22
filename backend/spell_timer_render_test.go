package main

import (
	"image"
	"image/color"
	"math"
	"testing"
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
				{Key: "SummonerDot", Earliest: 300, Latest: 300, State: spellTimerUp, Progress: 1.0, Remaining: 0},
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

	// 验证「可能就绪」黄色像素 (#f6c861) 和「已就绪」绿色像素 (#5fd99a) 存在
	yellowPx := countMatchingPixels(frame, frame.Cards[1].Rect, func(r, g, b, a uint8) bool {
		return a == 255 && r == 0xf6 && g == 0xc8 && b == 0x61
	})
	if yellowPx == 0 {
		t.Fatalf("expected yellow pixels for maybe-ready text")
	}
	greenPx := countMatchingPixels(frame, frame.Cards[1].Rect, func(r, g, b, a uint8) bool {
		return a == 255 && r == 0x5f && g == 0xd9 && b == 0x9a
	})
	if greenPx == 0 {
		t.Fatalf("expected green pixels for ready text")
	}

	// 验证文案规范：只出现允许的文案
	p1, _, s1, _ := spellTimerCardTexts(cards[0].Spells[0])
	if p1 != "08:40" || s1 != "剩 3:20" {
		t.Fatalf("cooling texts = (%q, %q), want (08:40, 剩 3:20)", p1, s1)
	}
	p2, _, s2, _ := spellTimerCardTexts(cards[1].Spells[0])
	if p2 != "可能就绪" || s2 != "最晚 08:55" {
		t.Fatalf("maybe texts = (%q, %q), want (可能就绪, 最晚 08:55)", p2, s2)
	}
	p3, _, s3, _ := spellTimerCardTexts(cards[1].Spells[1])
	if p3 != "已就绪" || s3 != "" {
		t.Fatalf("ready texts = (%q, %q), want (已就绪, \"\")", p3, s3)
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
