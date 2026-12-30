package main

import (
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"image/draw"
)

const spellTimerTestDir = "testdata/spell-timer"

type spellTimerFixture struct {
	File         string
	Kind         string
	ClientHeight int
	Origin       [2]int
	Expect       struct{ Cx, Line, Scale float64 }
	Rows         []struct {
		Champion string
		Spells   [2]string
	}
}

func loadSpellTimerView(t testing.TB, name string, origin image.Point) MayhemPixelView {
	t.Helper()
	f, err := os.Open(filepath.Join(spellTimerTestDir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	im := image.NewRGBA(image.Rect(0, 0, src.Bounds().Dx(), src.Bounds().Dy()))
	draw.Draw(im, im.Rect, src, src.Bounds().Min, draw.Src)
	return NewMayhemPixelViewFromImage(im, origin)
}

func loadSpellTimerFixtures(t testing.TB) (out []spellTimerFixture) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(spellTimerTestDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return
}

func spellTimerTestIcons(t testing.TB) func(string) *MayhemPixelView {
	var mu sync.Mutex
	m := map[string]*MayhemPixelView{}
	return func(k string) *MayhemPixelView {
		mu.Lock()
		defer mu.Unlock()
		if m[k] == nil {
			v := loadSpellTimerView(t, "spell-"+k+".png", image.Point{})
			m[k] = &v
		}
		return m[k]
	}
}

// 素材里的头像是 40x40，已裁掉四周 5%；项目自带的 champion-icons 要先 Inset(宽*5%)。
func spellTimerTestFace(t testing.TB, name string) []float32 {
	v := loadSpellTimerView(t, "champion-"+name+".png", image.Point{})
	return newSpellTimerFace(resizeSpellTimer(v, v.Bounds, spellTimerFaceN, spellTimerLuma))
}

func TestSpellTimerPanelOpenClosed(t *testing.T) {
	lowOpen, highClosed, highWide := 1.0, -1.0, -1.0
	for _, fx := range loadSpellTimerFixtures(t) {
		if fx.Kind == "ally" {
			continue
		}
		v := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
		s := fx.Expect.Scale
		b, p := findSpellTimerPanelNear(v, newSpellTimerNotchTemplate(s), fx.Expect.Cx+1.3, fx.Expect.Line-1.7, s, 6)
		if fx.Kind == "closed" {
			w, _ := findSpellTimerPanelWide(v, v.Bounds, []float64{s})
			highClosed, highWide = math.Max(highClosed, b), math.Max(highWide, w)
			if b >= spellTimerNotchMin || w >= spellTimerNotchMin {
				t.Errorf("%s 面板没开却认成开着：%.3f / %.3f", fx.File, b, w)
			}
			continue
		}
		lowOpen = math.Min(lowOpen, b)
		if b < spellTimerNotchMin || math.Abs(p.cx-fx.Expect.Cx) > 1.2*s || math.Abs(p.line-fx.Expect.Line) > 1.2*s {
			t.Errorf("%s 缺口 %.3f 位置 %+v", fx.File, b, p)
		}
	}
	t.Logf("面板打开最低分 %.3f；没打开最高分 近处 %.3f 大范围 %.3f", lowOpen, highClosed, highWide)
}

func TestSpellTimerCalibrateRowsAndHit(t *testing.T) {
	icon := spellTimerTestIcons(t)
	worst, lowFace, lowLead := 0.0, 1.0, 1.0
	for _, fx := range loadSpellTimerFixtures(t) {
		if fx.Kind != "open" {
			continue
		}
		for _, left := range []bool{false, true} {
			// 红方：两侧布局相同，左侧等于右侧整体左移。把截图原点左移即可模拟。
			ox := fx.Origin[0]
			if left {
				ox += int(math.Round((spellTimerIconLeftX - spellTimerIconRightX) * fx.Expect.Scale))
			}
			v := loadSpellTimerView(t, fx.File, image.Pt(ox, fx.Origin[1]))
			var want [5][2]*MayhemPixelView
			var faces [][]float32
			for r, row := range fx.Rows {
				for k := range row.Spells {
					want[r][k] = icon(row.Spells[k])
				}
				faces = append(faces, spellTimerTestFace(t, row.Champion))
			}
			start := spellTimerPanel{fx.Expect.Cx + 2, fx.Expect.Line - 2, fx.Expect.Scale}
			p, n, _ := calibrateSpellTimerPanel(v, start, left, want, 5)
			if n < 8 {
				t.Fatalf("%s left=%v 只对上 %d 个图标", fx.File, left, n)
			}
			if !left {
				for r := 0; r < 5; r++ {
					for k := 0; k < 2; k++ {
						x, y := spellTimerIconXY(p, false, r, k)
						ex, ey := spellTimerIconXY(spellTimerPanel{fx.Expect.Cx, fx.Expect.Line, fx.Expect.Scale}, false, r, k)
						worst = math.Max(worst, math.Max(math.Abs(x-ex), math.Abs(y-ey)))
					}
				}
			}
			var tab [5][]float64
			for r := range tab {
				tab[r] = spellTimerFaceScores(v, p, left, r, faces)
				second := -1.0
				for i, sc := range tab[r] {
					if i != r {
						second = math.Max(second, sc)
					}
				}
				lowFace, lowLead = math.Min(lowFace, tab[r][r]), math.Min(lowLead, tab[r][r]-second)
			}
			rows, sure := assignSpellTimerRows(tab)
			if sure != 5 || rows != [5]int{0, 1, 2, 3, 4} {
				t.Errorf("%s left=%v 认行 %v", fx.File, left, rows)
			}
			for r := 0; r < 5; r++ {
				for k := 0; k < 2; k++ {
					x, y := spellTimerIconXY(p, left, r, k)
					c := spellTimerIconSize * p.s / 2
					if gr, gk, ok := hitSpellTimerIcon(p, left, x+c, y+c); !ok || gr != r || gk != k {
						t.Errorf("点图标中心没认出来 %d/%d", r, k)
					}
				}
			}
		}
	}
	t.Logf("图标定位最大误差 %.2f 像素；头像最低 %.2f 最小领先 %.2f", worst, lowFace, lowLead)
}

func TestSpellTimerRealClicks(t *testing.T) {
	// 2026-12-22 训练模式真机：10 次左键都和聊天行一致；另外 9 次点在图标外。
	p := spellTimerPanel{1440, 508, 1.25}
	for i, c := range [][2]float64{{1485, 561}, {1481, 607}, {1490, 669}, {1488, 733}, {1482, 802}, {1491, 849}, {1479, 932}, {1476, 978}, {1480, 1057}, {1480, 1096}} {
		if r, k, ok := hitSpellTimerIcon(p, false, c[0], c[1]); !ok || r != i/2 || k != i%2 {
			t.Errorf("第 %d 次点击认成 %d/%d %v", i, r, k, ok)
		}
	}
	for _, c := range [][2]float64{{2236, 896}, {1841, 357}, {61, 715}, {2729, 1729}, {1957, 640}, {1868, 796}, {1617, 1058}, {1170, 747}, {612, 1338}} {
		if _, _, ok := hitSpellTimerIcon(p, false, c[0], c[1]); ok {
			t.Errorf("图标外的点击被算进来 %v", c)
		}
	}
}

func spellTimerNear(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.05 {
		t.Errorf("%s = %.2f，应为 %.2f", name, got, want)
	}
}

func TestSpellTimerCooldown(t *testing.T) {
	base := func(key string, cd, at float64) spellTimerCast {
		return spellTimerCast{SpellKey: key, BaseSeconds: cd, At: at, Level: 9, Position: "MIDDLE", RuneTrees: [2]int{8200, 8100}}
	}
	for _, c := range []struct {
		cd         float64
		items      []int
		tree       int
		cosmic     spellTimerCosmic
		fast, slow float64
	}{
		{300, nil, 8100, 0, 300, 300}, {300, []int{3158}, 8100, 0, 272.73, 272.73}, {300, []int{3171}, 8100, 0, 250, 250},
		{300, nil, 8300, 0, 254.24, 300}, {300, []int{3158}, 8300, 0, 234.38, 272.73}, {300, []int{3171}, 8300, 0, 217.39, 250},
		{300, []int{3158}, 8300, spellTimerCosmicYes, 234.38, 234.38}, {300, []int{3158}, 8300, spellTimerCosmicNo, 272.73, 272.73},
		{240, []int{3158}, 8300, spellTimerCosmicYes, 187.5, 187.5}, {180, []int{3171}, 8300, spellTimerCosmicYes, 130.43, 130.43},
		{180, []int{3158, 3171}, 8100, 0, 150, 150},
	} {
		x := base("SummonerFlash", c.cd, 100)
		x.ItemIDs, x.RuneTrees[1], x.Cosmic = c.items, c.tree, c.cosmic
		r, ok := computeSpellTimerReady(x)
		if !ok {
			t.Fatal("应能计算")
		}
		spellTimerNear(t, fmt.Sprint(c, " 最早"), r.Earliest-100, c.fast)
		spellTimerNear(t, fmt.Sprint(c, " 最晚"), r.Latest-100, c.slow)
	}
	tp := base("SummonerTeleport", 300, 700)
	r, _ := computeSpellTimerReady(tp)
	spellTimerNear(t, "9 级强化传送", r.Earliest-700, 250)
	spellTimerNear(t, "强化传送最晚多 7 秒", r.Latest-700, 257)
	tp.Position = "TOP"
	r, _ = computeSpellTimerReady(tp)
	spellTimerNear(t, "上路任务", r.Earliest-700, 220)
	tp.At, tp.Position = 595, "MIDDLE"
	r, _ = computeSpellTimerReady(tp)
	// 9:55 施放（9 级）：10:00 升级时可能已 10 级（600+240=840），最晚 603 落地且仍 9 级（603+250=853）
	spellTimerNear(t, "10 分钟变形", r.Earliest, 840)
	spellTimerNear(t, "10 分钟前最晚同步封顶", r.Latest, 853)
}

func TestSpellTimerCosmicInference(t *testing.T) {
	c := spellTimerCast{SpellKey: "SummonerFlash", BaseSeconds: 300, At: 100, RuneTrees: [2]int{8000, 8300}}
	r, _ := computeSpellTimerReady(c)
	for _, x := range []struct {
		at, boots float64
		want      bool
	}{{360, 0, true}, {350, 0, true}, {348, 0, false}, {394, 0, true}, {396, 0, false}, {410, 0, false}, {371, 10, false}, {360, 10, true}, {330, 10, true}, {325, 10, false}} {
		if got := confirmsSpellTimerCosmic(c, r, x.at, x.boots); got != x.want {
			t.Errorf("第二次 %.0f 鞋 %.0f：%v", x.at, x.boots, got)
		}
	}
	c.Keystone = spellTimerSpellbook
	r, _ = computeSpellTimerReady(c)
	if confirmsSpellTimerCosmic(c, r, 360, 0) {
		t.Error("启封的秘籍不能参与推断")
	}
}

func TestSpellTimerTimeAndBoots(t *testing.T) {
	spellTimerNear(t, "点击换算游戏时间", spellTimerClickGameTime(500.40, 10.010, 10.018, 10.000), 500.386)
	spellTimerNear(t, "Tab 后 1.2 秒点", spellTimerCastTime(100, 101.2), 100)
	spellTimerNear(t, "Tab 后 8 秒点", spellTimerCastTime(100, 108), 108)
	r := spellTimerReady{Earliest: 350, Latest: 400}
	if r.state(390) != spellTimerMaybe || r.state(400) != spellTimerUp || r.state(300) != spellTimerCooling {
		t.Error("状态不对")
	}
	if m, s := spellTimerClock(491.2); m != 8 || s != 12 {
		t.Error("要向上取整")
	}
}

func TestSpellTimerScopeAndKeys(t *testing.T) {
	// R347 P1：召唤师峡谷除娱乐模式外全部放开（含排位/匹配/快速/冠军杯赛700/人机820-890/自定义3100-3130/训练3140）。
	for _, q := range []int64{400, 420, 430, 440, 480, 490, 700, 830, 3100} {
		if !spellTimerQueueAllowed(q, 11, "CLASSIC") {
			t.Error(q)
		}
	}
	for _, q := range []int64{450, 720, 900, 950, 1700, 1900, 2300, 4210} {
		if spellTimerQueueAllowed(q, 11, "CLASSIC") {
			t.Error(q)
		}
	}
	if !spellTimerQueueAllowed(0, 11, "PRACTICETOOL") || spellTimerQueueAllowed(420, 12, "CLASSIC") {
		t.Error("训练模式放行；非 11 号地图不放行")
	}
	for raw, want := range map[string]string{
		"GeneratedTip_SummonerSpell_SummonerFlash_DisplayName": "SummonerFlash", "SummonerFlashPerksHextechFlashtraptionV2": "",
		"S12_SummonerTeleportUpgrade": "SummonerTeleport", "S5_SummonerSmitePlayerGanker": "", "SummonerDot": "SummonerDot",
	} {
		if got, ok := canonicalSpellTimerKey(raw); got != want || ok != (want != "") {
			t.Errorf("%s → %q", raw, got)
		}
	}
}

func BenchmarkSpellTimerNotch(b *testing.B) {
	v := loadSpellTimerView(b, "open-12-before.jpg", image.Pt(1327, 493))
	t := newSpellTimerNotchTemplate(1.25)
	for b.Loop() {
		findSpellTimerPanelNear(v, t, 1440, 508, 1.25, 3)
	}
}

func TestSpellTimerLocatePipeline(t *testing.T) {
	icon := spellTimerTestIcons(t)
	for _, fx := range loadSpellTimerFixtures(t) {
		if fx.Kind == "ally" {
			continue
		}
		for _, count := range []int{5, 4, 1} {
			{
				s := fx.Expect.Scale
				v := loadSpellTimerView(t, fx.File, image.Pt(fx.Origin[0], fx.Origin[1]))
				rows := fx.Rows
				if fx.Kind == "closed" {
					rows = loadSpellTimerFixtures(t)[0].Rows
				}
				// 故意打乱敌人顺序，认行不能依赖接口顺序
				var enemies []spellTimerEnemy
				var names []string
				for i := 0; i < count; i++ {
					r := rows[(i*2+1)%5]
					names = append(names, r.Champion)
					enemies = append(enemies, spellTimerEnemy{spellTimerTestFace(t, r.Champion), [2]*MayhemPixelView{icon(r.Spells[0]), icon(r.Spells[1])}})
				}
				hint := spellTimerPanel{fx.Expect.Cx + 1.5, fx.Expect.Line - 1.5, s}
				got, ok := locateSpellTimerPanel(v, 2880, fx.ClientHeight, &hint, enemies)
				if fx.Kind == "closed" {
					if ok {
						t.Errorf("%s 没开面板却定位成功", fx.File)
					}
					continue
				}
				if !ok || got.left {
					t.Errorf("%s 敌人 %d 个：%+v %v", fx.File, count, got, ok)
					continue
				}
				seen := 0
				for r, e := range got.rows {
					if e >= 0 {
						seen++
						if names[e] != rows[r].Champion {
							t.Errorf("%s 第 %d 行认成 %s", fx.File, r+1, names[e])
						}
					}
				}
				if seen != count {
					t.Errorf("%s 敌人 %d 个只认出 %d 个", fx.File, count, seen)
				}
				x, y := spellTimerIconXY(got.panel, false, 2, 1)
				ex, ey := spellTimerIconXY(spellTimerPanel{fx.Expect.Cx, fx.Expect.Line, s}, false, 2, 1)
				if math.Abs(x-ex) > 1 || math.Abs(y-ey) > 1 {
					t.Errorf("%s 图标偏 %.2f %.2f", fx.File, x-ex, y-ey)
				}
			}
		}
	}
}
