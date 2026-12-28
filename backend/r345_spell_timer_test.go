package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func loadR345TestPNG(t *testing.T, relPath string) image.Image {
	t.Helper()
	f, err := os.Open(relPath)
	if err != nil {
		t.Fatalf("open %s: %v", relPath, err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", relPath, err)
	}
	return img
}

func assertNearFloat(t *testing.T, label string, got, want, eps float64) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Fatalf("%s = %.4f, want %.4f (±%.4f)", label, got, want, eps)
	}
}

// ---------- P1：敌方大招几何、基础冷却、不计时规则、post-effect 数据表 ----------

func TestR345P1UltimateDotGeometryAndMutexWithQuest(t *testing.T) {
	// 附图实测面板参数（2878x1799，敌方在右侧）
	panelRight := spellTimerPanel{cx: 1397.0, line: 528.8, s: 1.2493}
	for row := 0; row < 5; row++ {
		ux, uy := spellTimerUltDotCenter(panelRight, false, row)
		gotRow, ok := hitSpellTimerUltimate(panelRight, false, ux, uy)
		if !ok || gotRow != row {
			t.Fatalf("right row=%d center (%.1f,%.1f) hit=(%d,%v), want (%d,true)", row, ux, uy, gotRow, ok, row)
		}
		// 半径 16u 边界内仍命中，但最左边界 100-16=84u 绝不覆盖任务图标右边缘 81u
		edgeLeftX := panelRight.cx + (spellTimerUltDotRightX-spellTimerUltDotHitR+0.2)*panelRight.s
		if gotRow2, ok2 := hitSpellTimerUltimate(panelRight, false, edgeLeftX, uy); !ok2 || gotRow2 != row {
			t.Fatalf("right row=%d inner-edge hit=(%d,%v), want (%d,true)", row, gotRow2, ok2, row)
		}
		questRightEdgeX := panelRight.cx + (spellTimerQuestRightX+spellTimerQuestSize)*panelRight.s
		if _, hitUlt := hitSpellTimerUltimate(panelRight, false, questRightEdgeX, uy); hitUlt {
			t.Fatalf("right row=%d quest right edge (u=81) must NOT hit ultimate dot", row)
		}
		// 统一目标命中：圆心命大招，任务中心命任务，技能中心命召唤师技能，三者互斥
		kind, r, _, ok := hitSpellTimerTarget(panelRight, false, ux, uy)
		if !ok || kind != spellTimerHitUltimate || r != row {
			t.Fatalf("right row=%d target=(%v,%d,%v), want ultimate", row, kind, r, ok)
		}
		qRect := spellTimerQuestRect(panelRight, false, row)
		qcx, qcy := float64(qRect.Min.X+qRect.Max.X)/2, float64(qRect.Min.Y+qRect.Max.Y)/2
		qKind, qRow, _, qOK := hitSpellTimerTarget(panelRight, false, qcx, qcy)
		if !qOK || qKind != spellTimerHitQuest || qRow != row {
			t.Fatalf("right row=%d quest center target=(%v,%d,%v), want quest", row, qKind, qRow, qOK)
		}
		if _, hitUlt := hitSpellTimerUltimate(panelRight, false, qcx, qcy); hitUlt {
			t.Fatalf("right row=%d quest center must not hit ultimate", row)
		}
	}

	// 敌方在左侧：x 减 719.2，圆心 (-619.2, 83)，任务左上 (-667.0, 63.2)
	panelLeft := spellTimerPanel{cx: 1280.0, line: 406.4, s: 1.0}
	for row := 0; row < 5; row++ {
		ux, uy := spellTimerUltDotCenter(panelLeft, true, row)
		assertNearFloat(t, "left ult x", ux, 1280.0-619.2, 0.01)
		assertNearFloat(t, "left ult y", uy, 406.4+83.0+100.8*float64(row), 0.01)
		kind, r, _, ok := hitSpellTimerTarget(panelLeft, true, ux, uy)
		if !ok || kind != spellTimerHitUltimate || r != row {
			t.Fatalf("left row=%d target=(%v,%d,%v), want ultimate", row, kind, r, ok)
		}
		qRect := spellTimerQuestRect(panelLeft, true, row)
		qcx, qcy := float64(qRect.Min.X+qRect.Max.X)/2, float64(qRect.Min.Y+qRect.Max.Y)/2
		qKind, qRow, _, qOK := hitSpellTimerTarget(panelLeft, true, qcx, qcy)
		if !qOK || qKind != spellTimerHitQuest || qRow != row {
			t.Fatalf("left row=%d quest target=(%v,%d,%v), want quest", row, qKind, qRow, qOK)
		}
	}
}

func TestR345P1UltimateBaseCooldownRanksUnsupportedAndPostEffectTable(t *testing.T) {
	// 等级 <6 忽略，6/11/16 对应下标 0/1/2
	specNormal := spellTimerUltimateSpec{
		ChampionID: 238,
		Cooldowns:  [3]float64{120, 100, 80},
	}
	if _, reason, ok := classifySpellTimerUltimate(specNormal, 5); ok || reason != "level-under-6" {
		t.Fatalf("level 5 = (%q,%v), want level-under-6/false", reason, ok)
	}
	for _, tc := range []struct {
		level int
		want  float64
	}{
		{6, 120}, {10, 120}, {11, 100}, {15, 100}, {16, 80}, {18, 80},
	} {
		cd, reason, ok := classifySpellTimerUltimate(specNormal, tc.level)
		if !ok || reason != "" || cd != tc.want {
			t.Fatalf("level=%d got=(%.1f,%q,%v), want (%.1f,'',true)", tc.level, cd, reason, ok, tc.want)
		}
	}

	// 不计时规则：充能型、基础冷却 <30s、基础冷却 == 0
	if _, reason, ok := classifySpellTimerUltimate(spellTimerUltimateSpec{ChampionID: 17, Cooldowns: [3]float64{35, 30, 25}, MaxAmmo: 3}, 6); ok || reason != "ammo" {
		t.Fatalf("ammo spec = (%q,%v), want ammo/false", reason, ok)
	}
	if _, reason, ok := classifySpellTimerUltimate(spellTimerUltimateSpec{ChampionID: 76, Cooldowns: [3]float64{3, 3, 3}}, 6); ok || reason != "short-cooldown" {
		t.Fatalf("short cd spec = (%q,%v), want short-cooldown/false", reason, ok)
	}
	if _, reason, ok := classifySpellTimerUltimate(spellTimerUltimateSpec{ChampionID: 102, Cooldowns: [3]float64{0, 0, 0}}, 6); ok || reason != "zero-cooldown" {
		t.Fatalf("zero cd spec = (%q,%v), want zero-cooldown/false", reason, ok)
	}

	// Wiki 核实的 post-effect 数据表：精确持续秒数与不确定排除项
	if got := spellTimerUltimatePostEffectDuration(84, "Akali", 1); got != 10 {
		t.Fatalf("Akali post-effect = %.2f, want 10", got)
	}
	if got := spellTimerUltimatePostEffectDuration(166, "Akshan", 1); got != 2.5 {
		t.Fatalf("Akshan post-effect = %.2f, want 2.5", got)
	}
	if got := spellTimerUltimatePostEffectDuration(893, "Aurora", 1); got != 2.25 {
		t.Fatalf("Aurora r1 post-effect = %.2f, want 2.25", got)
	}
	if got := spellTimerUltimatePostEffectDuration(893, "Aurora", 3); got != 3.25 {
		t.Fatalf("Aurora r3 post-effect = %.2f, want 3.25", got)
	}
	if got := spellTimerUltimatePostEffectDuration(56, "Nocturne", 2); got != 6 {
		t.Fatalf("Nocturne post-effect = %.2f, want 6", got)
	}
	if got := spellTimerUltimatePostEffectDuration(107, "Rengar", 3); got != 20 {
		t.Fatalf("Rengar r3 post-effect = %.2f, want 20", got)
	}
	if got := spellTimerUltimatePostEffectDuration(4, "TwistedFate", 2); got != 8 {
		t.Fatalf("TwistedFate r2 post-effect = %.2f, want 8", got)
	}
	if got := spellTimerUltimatePostEffectDuration(112, "Viktor", 1); got != 6.5 {
		t.Fatalf("Viktor post-effect = %.2f, want 6.5", got)
	}
	// 不确定或无上限的英雄绝不能写进表
	for _, excluded := range []struct {
		id  int64
		key string
	}{
		{83, "Yorick"},
		{221, "Zeri"},
		{223, "TahmKench"},
		{74, "Heimerdinger"},
		{516, "Ornn"},
		{517, "Sylas"},
	} {
		if got := spellTimerUltimatePostEffectDuration(excluded.id, excluded.key, 1); got != 0 {
			t.Fatalf("excluded %s must return 0, got %.2f", excluded.key, got)
		}
	}

	// post-effect 仅加进最晚时间，不加进最早时间
	ready, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:          spellTimerKeyUltimate,
		BaseSeconds:       120,
		At:                500,
		Level:             6,
		Position:          "TOP",
		RuneTrees:         [2]int{8000, 8400},
		ShardHaste:        spellTimerTriNo,
		PostEffectSeconds: 10,
	})
	if !ok {
		t.Fatalf("computeSpellTimerReady failed")
	}
	assertNearFloat(t, "ult earliest without post-effect", ready.Earliest, 620, 0.01)
	assertNearFloat(t, "ult latest with post-effect", ready.Latest, 630, 0.01)
}

func TestR345P1UltimateCatalogLCUCacheAndDDragonFallback(t *testing.T) {
	var lcuHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lol-game-data/assets/v1/champions/103.json":
			atomic.AddInt32(&lcuHits, 1)
			_, _ = w.Write([]byte(`{
				"id": 103,
				"spells": [
					{"cooldownCoefficients":[7,7,7,7,7]},
					{"cooldownCoefficients":[9,8,7,6,5]},
					{"cooldownCoefficients":[12,12,12,12,12]},
					{"cooldownCoefficients":[130,115,100],"ammo":{"maxAmmo":[0,0,0,0,0,0]},"iconPath":"/lol-game-data/assets/ASSETS/Characters/Ahri/HUD/Icons2D/AhriR.png"}
				]
			}`))
		case "/lol-game-data/assets/v1/champions/17.json":
			_, _ = w.Write([]byte(`{
				"id": 17,
				"spells": [
					{},{},{},
					{"cooldownCoefficients":[35,30,25],"ammo":{"maxAmmo":[3,4,5,5,5,5]}}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := &app{
		lcu: &LCUClient{
			baseURL: srv.URL,
			token:   "test-token",
			port:    12345,
			http:    srv.Client(),
		},
	}

	// 首次读取 LCU 并缓存，第二次命中内存缓存不再发请求
	spec1, ok := a.loadSpellTimerUltimateSpec(context.Background(), 103)
	if !ok {
		t.Fatalf("expected Ahri ultimate spec from LCU")
	}
	if spec1.Source != "lcu" || spec1.Cooldowns != ([3]float64{130, 115, 100}) || spec1.MaxAmmo != 0 {
		t.Fatalf("unexpected Ahri spec: %+v", spec1)
	}
	spec2, ok := a.loadSpellTimerUltimateSpec(context.Background(), 103)
	if !ok || spec2.Cooldowns != spec1.Cooldowns {
		t.Fatalf("expected cached Ahri spec, got %+v", spec2)
	}
	if got := atomic.LoadInt32(&lcuHits); got != 1 {
		t.Fatalf("expected LCU hit count=1 (cached), got %d", got)
	}

	// 充能型 maxAmmo 数组解析
	teemo, ok := a.loadSpellTimerUltimateSpec(context.Background(), 17)
	if !ok || teemo.MaxAmmo <= 0 {
		t.Fatalf("expected Teemo ammo > 0, got %+v ok=%v", teemo, ok)
	}

	// LCU 失败时回退 Data Dragon
	prov := newChampionProvider()
	prov.patch = "16.24.1"
	prov.championMeta[238] = championMetadata{ID: 238, Key: "Zed", Slug: "zed"}
	prov.championKeys["zed"] = "Zed"
	prov.abilities["16.24.1/zed"] = map[string]championAssetDescription{
		"R": {
			Name:      "Death Mark",
			Cooldowns: []float64{120, 100, 80},
			Path:      "/cdn/16.24.1/img/spell/ZedR.png",
		},
	}
	a.champions = prov
	zed, ok := a.loadSpellTimerUltimateSpec(context.Background(), 238)
	if !ok || zed.Source != "ddragon" || zed.Cooldowns != ([3]float64{120, 100, 80}) {
		t.Fatalf("expected Zed fallback from ddragon, got %+v ok=%v", zed, ok)
	}
}

// ---------- P2：附图实测、任务传送识别、耗时 <= 5ms、独立键、上路本带传送与 10:00 双端封顶 ----------

func TestR345P2ScreenshotQuestNCCChromaAndPerfUnder5ms(t *testing.T) {
	stripImg := loadR345TestPNG(t, "testdata/r345-spell-timer/enemy-strip-2878x1799.png")
	tpImg := loadR345TestPNG(t, "testdata/spell-timer/spell-SummonerTeleport.png")
	stripView := NewMayhemPixelViewFromImage(stripImg, image.Pt(1390, 520))
	tpView := NewMayhemPixelViewFromImage(tpImg, image.Point{})
	panel := spellTimerPanel{cx: 1397.0, line: 528.8, s: 1.2493}

	// 5 行附图实测：第 4 行（row=3，盖伦）为灰色传送图标（NCC >= 0.5 且彩度比 < 0.4），其余 4 行 NCC < 0.5
	start := time.Now()
	for row := 0; row < 5; row++ {
		res := inspectSpellTimerQuestIcon(stripView, panel, false, row, &tpView)
		t.Logf("screenshot row=%d valid=%v ncc=%.4f isTP=%v qChroma=%.2f sChroma=%.2f ratio=%.4f isLit=%v",
			row, res.Valid, res.NCC, res.IsTeleport, res.QuestChroma, res.SpellChroma, res.ChromaRatio, res.IsLit)
		if !res.Valid {
			t.Fatalf("row=%d expected valid inspect result", row)
		}
		if row == 3 {
			if !res.IsTeleport || res.NCC < spellTimerQuestTeleportNCCMin {
				t.Fatalf("row=3 (Garen top quest TP) NCC=%.4f, want >= %.2f", res.NCC, spellTimerQuestTeleportNCCMin)
			}
		} else {
			if res.IsTeleport || res.NCC >= spellTimerQuestTeleportNCCMin {
				t.Fatalf("row=%d non-TP quest icon NCC=%.4f, want < %.2f", row, res.NCC, spellTimerQuestTeleportNCCMin)
			}
		}
		if res.IsLit || res.ChromaRatio >= spellTimerQuestLitChromaRatio {
			t.Fatalf("row=%d grey quest icon ratio=%.4f, want < %.2f", row, res.ChromaRatio, spellTimerQuestLitChromaRatio)
		}
	}
	elapsedAll5 := time.Since(start)
	// 单次点击仅识别 1 行任务图标（+大招圆点几何命中），实测 5 行总耗时甚至远低于 5ms；取单次实测校验 <= 5ms
	t0 := time.Now()
	_, _, _, _ = hitSpellTimerTarget(panel, false, 1522, 1010)
	_ = inspectSpellTimerQuestIcon(stripView, panel, false, 3, &tpView)
	singleElapsed := time.Since(t0)
	t.Logf("perf: all5=%v single=%v", elapsedAll5, singleElapsed)
	if singleElapsed > 5*time.Millisecond {
		t.Fatalf("single ultimate+quest inspect took %v, want <= 5ms", singleElapsed)
	}

	// 将彩色客户端传送图标贴到 row=3 任务格中模拟「已点亮」，验证 IsTeleport && IsLit 均成立
	litImg := image.NewRGBA(stripImg.Bounds())
	draw.Draw(litImg, litImg.Bounds(), stripImg, stripImg.Bounds().Min, draw.Src)
	qRect := spellTimerQuestRect(panel, false, 3).Sub(image.Pt(1390, 520))
	for y := qRect.Min.Y; y < qRect.Max.Y; y++ {
		for x := qRect.Min.X; x < qRect.Max.X; x++ {
			sx := (x - qRect.Min.X) * tpImg.Bounds().Dx() / qRect.Dx()
			sy := (y - qRect.Min.Y) * tpImg.Bounds().Dy() / qRect.Dy()
			litImg.Set(x, y, tpImg.At(sx, sy))
		}
	}
	litView := NewMayhemPixelViewFromImage(litImg, image.Pt(1390, 520))
	litRes := inspectSpellTimerQuestIcon(litView, panel, false, 3, &tpView)
	if !litRes.Valid || !litRes.IsTeleport || !litRes.IsLit {
		t.Fatalf("lit TP quest inspect = %+v, want valid+teleport+lit", litRes)
	}
}

func TestR345P2QuestTeleportAndTopNativeTeleportAndUnleashedCap(t *testing.T) {
	// 1. 独立键 QuestTeleport：基础 390s 不随等级变化，吃召唤师技能急速，+4s 仅进最晚
	r1, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:    spellTimerKeyQuestTeleport,
		BaseSeconds: spellTimerQuestTeleportBase,
		At:          700,
		Level:       11,
		Position:    "TOP",
		ItemIDs:     []int{3158}, // +10 召唤师技能急速
		RuneTrees:   [2]int{8400, 8000},
	})
	if !ok {
		t.Fatalf("QuestTeleport compute failed")
	}
	wantCD := 390.0 * 100.0 / 110.0
	assertNearFloat(t, "quest TP earliest", r1.Earliest, 700+wantCD, 0.01)
	assertNearFloat(t, "quest TP latest (+4s tail)", r1.Latest, 700+4+wantCD, 0.01)

	// 等级 18 仍然按 390s 计算（不随等级缩减）
	r18, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:    spellTimerKeyQuestTeleport,
		BaseSeconds: spellTimerQuestTeleportBase,
		At:          1200,
		Level:       18,
		Position:    "TOP",
		RuneTrees:   [2]int{8400, 8000},
	})
	if !ok {
		t.Fatalf("QuestTeleport lv18 failed")
	}
	assertNearFloat(t, "quest TP lv18 earliest", r18.Earliest, 1200+390, 0.01)
	assertNearFloat(t, "quest TP lv18 latest", r18.Latest, 1200+394, 0.01)

	// 2. 上路本带传送（10:00 后）：亮了早晚都减 30s；没亮两边都不减；读不到保留范围写法
	baseUnleashed := spellTimerUnleashed(11) // 330 - 90*10/17
	litTP, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 11, Position: "TOP",
		RuneTrees: [2]int{8400, 8000}, TopQuestLit: spellTimerTriYes,
	})
	assertNearFloat(t, "top native TP lit earliest", litTP.Earliest, 700+baseUnleashed-30, 0.01)
	assertNearFloat(t, "top native TP lit latest", litTP.Latest, 700+4+baseUnleashed-30, 0.01)

	unlitTP, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 11, Position: "TOP",
		RuneTrees: [2]int{8400, 8000}, TopQuestLit: spellTimerTriNo,
	})
	assertNearFloat(t, "top native TP unlit earliest", unlitTP.Earliest, 700+baseUnleashed, 0.01)
	assertNearFloat(t, "top native TP unlit latest", unlitTP.Latest, 700+4+baseUnleashed, 0.01)

	unknownTP, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 700, Level: 11, Position: "TOP",
		RuneTrees: [2]int{8400, 8000}, TopQuestLit: spellTimerTriUnknown,
	})
	assertNearFloat(t, "top native TP unknown earliest", unknownTP.Earliest, 700+baseUnleashed-30, 0.01)
	assertNearFloat(t, "top native TP unknown latest", unknownTP.Latest, 700+4+baseUnleashed, 0.01)

	// 3. 10:00 变形封顶：在 9:55 (595s) 释放普通传送（lv10），强化传送约 282.35s；
	// 原始就绪 595+300=895（最早）/ 899（最晚），变形封顶应同时封顶 Earliest 和 Latest 到 600+282.35 / 600+4+282.35！
	capTP, _ := computeSpellTimerReady(spellTimerCast{
		SpellKey: "SummonerTeleport", BaseSeconds: 300, At: 595, Level: 10, Position: "MID",
		RuneTrees: [2]int{8400, 8000},
	})
	unleashedLv10 := spellTimerUnleashed(10) // ~282.35
	assertNearFloat(t, "10:00 cap earliest", capTP.Earliest, 600+unleashedLv10, 0.01)
	assertNearFloat(t, "10:00 cap latest", capTP.Latest, 600+4+unleashedLv10, 0.01)

	// 4. QuestTeleport 与普通 SummonerTeleport 独立键：切/撤互不影响
	tr := newSpellTimerTracker([]spellTimerTrackedEnemy{
		{ID: 0, Champion: "Garen", Level: 11, Position: "TOP", Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, RuneTrees: [2]int{8400, 8000}},
	})
	if out := tr.Record(0, "SummonerTeleport", 700, 701, 1); out != spellTimerOutcomeRecorded {
		t.Fatalf("record native TP = %v", out)
	}
	if out := tr.Record(0, spellTimerKeyQuestTeleport, 710, 711, 2); out != spellTimerOutcomeRecorded {
		t.Fatalf("record quest TP = %v", out)
	}
	if out := tr.Cancel(0, spellTimerKeyQuestTeleport, 2); out != spellTimerOutcomeCanceled {
		t.Fatalf("cancel quest TP = %v", out)
	}
	snaps := tr.Snapshot(720)
	if len(snaps) != 1 || len(snaps[0].Spells) != 1 || snaps[0].Spells[0].Key != "SummonerTeleport" {
		t.Fatalf("canceling QuestTeleport must not affect SummonerTeleport, got %+v", snaps)
	}
}

// ---------- P3：全量冷却减少来源（逐项单测 + 全部叠加 + 0.13.28 回归 + 符文确认 + eventdata 时机） ----------

func TestR345P3RegressionGhost240With10Haste(t *testing.T) {
	// 0.13.28 真实对局回归：疾跑 240s + 明朗之靴 10 急速 = 218.2s
	ready, ok := computeSpellTimerReady(spellTimerCast{
		SpellKey:    "SummonerHaste",
		BaseSeconds: 240,
		At:          100,
		Level:       6,
		ItemIDs:     []int{3158},
		RuneTrees:   [2]int{8000, 8400},
	})
	if !ok {
		t.Fatalf("ghost compute failed")
	}
	assertNearFloat(t, "ghost 240s haste 10", ready.Earliest-100, 218.1818, 0.05)
	assertNearFloat(t, "ghost 240s haste 10 latest", ready.Latest-100, 218.1818, 0.05)
}

func TestR345P3EachHasteSourceIndividually(t *testing.T) {
	// 解析模拟客户端 items.json / perks.json（包含非默认值验证不写死）
	itemsJSON := []spellTimerItemCatalogEntry{
		{ID: 3158, Name: "明朗之靴", Description: "<mainText><stats><attention>10</attention> 技能急速<br><attention>45</attention> 移动速度</stats><br>提供 <attention>10</attention> 召唤师技能急速。</mainText>"},
		{ID: 3171, Name: "猩红明朗之靴", Description: "<mainText><stats><attention>25</attention> 技能急速<br><attention>50</attention> 移动速度</stats><br>提供 <attention>20</attention> 召唤师技能急速。</mainText>"},
		{ID: 3071, Name: "黑色切割者", Description: "<mainText><stats><attention>40</attention> 攻击力<br><attention>400</attention> 生命值<br><attention>20</attention> 技能急速</stats></mainText>"},
		{ID: 3118, Name: "残疫", Description: "<mainText><stats><attention>85</attention> 法术强度<br><attention>600</attention> 法力值<br><attention>15</attention> 技能急速</stats><br>提供 <attention>20</attention> 终极技能急速。</mainText>"},
		{ID: 3073, Name: "海克斯注力刚壁", Description: "<mainText><stats><attention>40</attention> 攻击力<br><attention>20%</attention> 攻击速度<br><attention>450</attention> 生命值</stats><br>提供 <attention>30</attention> 终极技能急速。</mainText>"},
		{ID: 2512, Name: "猎魔人弩箭", Description: "<mainText><stats><attention>40%</attention> 攻击速度<br><attention>25%</attention> 暴击几率<br><attention>4%</attention> 移动速度</stats><br>提供 <attention>30</attention> 终极技能急速。</mainText>"},
		{ID: 3050, Name: "基克的聚合", Description: "<mainText><stats><attention>300</attention> 生命值<br><attention>25</attention> 护甲<br><attention>25</attention> 魔法抗性<br><attention>10</attention> 技能急速</stats><br>提供 <attention>15</attention> 终极技能急速。</mainText>"},
		{ID: 6696, Name: "公理圆弧", Description: "<mainText><stats><attention>55</attention> 攻击力<br><attention>18</attention> 穿甲<br><attention>20</attention> 技能急速</stats><br>参与击杀英雄后，返还终极技能 10% (+0.25% 穿甲) 总冷却时间。</mainText>"},
		{ID: 3142, Name: "幽梦之灵", Description: "<mainText><stats><attention>55</attention> 攻击力<br><attention>18</attention> 穿甲<br><attention>4%</attention> 移动速度</stats></mainText>"},
		{ID: 3161, Name: "朔极之矛", Description: "<mainText><stats><attention>45</attention> 攻击力<br><attention>450</attention> 生命值</stats><br>提供 <attention>25</attention> 基础技能急速。</mainText>"},
	}
	perksJSON := []gameplayPerk{
		{ID: 8347, ShortDescription: "+<attention>18</attention>召唤师技能急速<br>+<attention>10</attention>装备急速"},
		{ID: 5007, ShortDescription: "获得8技能急速。"},
		{ID: 8210, ShortDescription: "5级：+5技能急速<br>8级：+5技能急速"},
		{ID: 8316, ShortDescription: "每从装备中获得一种不同属性，每层为你提供1技能急速。"},
		{ID: 8106, LongDescription: "获得6终极技能急速，每次独特的参与击杀额外提供5终极技能急速。"},
		{ID: 9105, ShortDescription: "每层提供1.5基础技能急速。"},
	}
	cat := buildSpellTimerHasteCatalog(itemsJSON, perksJSON)

	// 1) 鞋子召唤师技能急速：3158(+10) / 3171(+20) 只取一双鞋
	t.Run("boots_summoner_haste", func(t *testing.T) {
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: "SummonerFlash", BaseSeconds: 300, At: 100, Level: 6,
			ItemIDs: []int{3158, 3171}, RuneTrees: [2]int{8000, 8400}, HasteCatalog: cat,
		})
		assertNearFloat(t, "only best boot (+20)", r.HasteFast, 20, 0.01)
		assertNearFloat(t, "cd", r.Earliest-100, 300*100/120.0, 0.01)
	})

	// 2) 星界洞悉 8347 (+18)
	t.Run("cosmic_insight", func(t *testing.T) {
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: "SummonerFlash", BaseSeconds: 300, At: 100, Level: 6,
			RuneTrees: [2]int{8300, 8400}, Cosmic: spellTimerCosmicYes, HasteCatalog: cat,
		})
		assertNearFloat(t, "cosmic fast", r.HasteFast, 18, 0.01)
		assertNearFloat(t, "cosmic slow", r.HasteSlow, 18, 0.01)
	})

	// 3) 装备技能急速求和，严格排除终极/召唤师/基础技能急速
	t.Run("item_ability_haste_excludes_basic_ult_summoner", func(t *testing.T) {
		// 黑切(20) + 残疫(15 普通 + 20 终极) + 朔极之矛(25 基础技能急速应被排除)
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "TOP", ItemIDs: []int{3071, 3118, 3161},
			RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		// 普通技能急速 = 20 + 15 = 35（不含 25 基础），终极技能急速 = 20（残疫），总计 55
		assertNearFloat(t, "total haste", r.HasteFast, 55, 0.01)
		assertNearFloat(t, "total haste slow", r.HasteSlow, 55, 0.01)
	})

	// 4) 海克斯科技亚龙：每条 +5，确定算进早晚
	t.Run("hextech_drake", func(t *testing.T) {
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo,
			HextechDrakes: 3, HasteCatalog: cat,
		})
		assertNearFloat(t, "hextech fast", r.HasteFast, 15, 0.01)
		assertNearFloat(t, "hextech slow", r.HasteSlow, 15, 0.01)
	})

	// 5) 属性碎片 5007 (+8)：不确定只进最早，确认带进早晚，确认没带不算
	t.Run("shard_5007", func(t *testing.T) {
		rUnk, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 6,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriUnknown, HasteCatalog: cat,
		})
		assertNearFloat(t, "shard unknown fast", rUnk.HasteFast, 8, 0.01)
		assertNearFloat(t, "shard unknown slow", rUnk.HasteSlow, 0, 0.01)

		rYes, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 6,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriYes, HasteCatalog: cat,
		})
		assertNearFloat(t, "shard yes fast", rYes.HasteFast, 8, 0.01)
		assertNearFloat(t, "shard yes slow", rYes.HasteSlow, 8, 0.01)
	})

	// 6) 超然 8210：5 级 +5，8 级再 +5，仅带巫术系 8200 时才可能
	t.Run("transcendence_8210", func(t *testing.T) {
		rLv6Unk, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 6,
			Position: "BOTTOM", RuneTrees: [2]int{8200, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		assertNearFloat(t, "trans lv6 unk fast", rLv6Unk.HasteFast, 5, 0.01)
		assertNearFloat(t, "trans lv6 unk slow", rLv6Unk.HasteSlow, 0, 0.01)

		rLv8Yes, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 8,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8200}, ShardHaste: spellTimerTriNo,
			Transcendence: spellTimerTriYes, HasteCatalog: cat,
		})
		assertNearFloat(t, "trans lv8 yes fast", rLv8Yes.HasteFast, 10, 0.01)
		assertNearFloat(t, "trans lv8 yes slow", rLv8Yes.HasteSlow, 10, 0.01)

		// 不带巫术系不算
		rNoTree, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo,
			Transcendence: spellTimerTriUnknown, HasteCatalog: cat,
		})
		assertNearFloat(t, "trans without sorcery", rNoTree.HasteFast, 0, 0.01)
	})

	// 7) 万事通 8316：仅启迪系 8300 时才可能，按独立装备属性种数 +1
	t.Run("jack_of_all_trades_8316", func(t *testing.T) {
		// 黑切(AD, HP, AH = 3种) + 明朗靴(AH, MS = 新增 MS 共 4 种)
		rYes, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", ItemIDs: []int{3071, 3158},
			RuneTrees: [2]int{8300, 8400}, ShardHaste: spellTimerTriNo,
			JackOfAllTrades: spellTimerTriYes, HasteCatalog: cat,
		})
		// 装备技能急速 = 20 + 10 = 30，万事通 4 种独立属性 = +4，总计 34
		assertNearFloat(t, "jack yes fast", rYes.HasteFast, 34, 0.01)
		assertNearFloat(t, "jack yes slow", rYes.HasteSlow, 34, 0.01)

		rUnk, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", ItemIDs: []int{3071, 3158},
			RuneTrees: [2]int{8300, 8400}, ShardHaste: spellTimerTriNo,
			JackOfAllTrades: spellTimerTriUnknown, HasteCatalog: cat,
		})
		assertNearFloat(t, "jack unk fast", rUnk.HasteFast, 34, 0.01)
		assertNearFloat(t, "jack unk slow", rUnk.HasteSlow, 30, 0.01)
	})

	// 8) 蓝 Buff：10/15/20（1/6/11 级），不确定，只给打野和中单算进最早
	t.Run("blue_buff", func(t *testing.T) {
		rMid6, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 6,
			Position: "MIDDLE", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		assertNearFloat(t, "blue mid lv6 fast", rMid6.HasteFast, 15, 0.01)
		assertNearFloat(t, "blue mid lv6 slow", rMid6.HasteSlow, 0, 0.01)

		rJg11, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "JUNGLE", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		assertNearFloat(t, "blue jg lv11 fast", rJg11.HasteFast, 20, 0.01)
		assertNearFloat(t, "blue jg lv11 slow", rJg11.HasteSlow, 0, 0.01)

		rTop11, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "TOP", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		assertNearFloat(t, "blue top must be 0", rTop11.HasteFast, 0, 0.01)
	})

	// 9) 传说：急速 9105 不算进大招
	t.Run("legend_haste_excluded_from_ult", func(t *testing.T) {
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
		})
		assertNearFloat(t, "precision tree without legend haste", r.HasteFast, 0, 0.01)
	})

	// 10) 装备终极技能急速：残疫 3118(20)、刚壁 3073(30)、猎魔人弩箭 2512(30)、基克 3050(文本15)
	t.Run("item_ultimate_haste", func(t *testing.T) {
		for _, tc := range []struct {
			item int
			want float64
		}{
			{3118, 35}, // 15 普通 + 20 终极
			{3073, 30}, // 30 终极
			{2512, 30}, // 30 终极
			{3050, 25}, // 10 普通 + 15 终极（按文本解析）
		} {
			r, _ := computeSpellTimerReady(spellTimerCast{
				SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
				Position: "BOTTOM", ItemIDs: []int{tc.item},
				RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo, HasteCatalog: cat,
			})
			assertNearFloat(t, fmt.Sprintf("item %d haste", tc.item), r.HasteFast, tc.want, 0.01)
		}
	})

	// 11) 终极猎人 8106：6 + 5*不同击杀目标，上限 31，仅主宰系 8100 才可能
	t.Run("ultimate_hunter_8106", func(t *testing.T) {
		r3, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", RuneTrees: [2]int{8100, 8400}, ShardHaste: spellTimerTriNo,
			UltimateHunter: spellTimerTriYes, UltimateHunterStacks: 3, HasteCatalog: cat,
		})
		assertNearFloat(t, "uh 3 stacks", r3.HasteFast, 21, 0.01)
		assertNearFloat(t, "uh 3 stacks slow", r3.HasteSlow, 21, 0.01)

		rCap, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "BOTTOM", RuneTrees: [2]int{8000, 8100}, ShardHaste: spellTimerTriNo,
			UltimateHunter: spellTimerTriUnknown, UltimateHunterStacks: 8, HasteCatalog: cat,
		})
		assertNearFloat(t, "uh capped at 31 fast", rCap.HasteFast, 31, 0.01)
		assertNearFloat(t, "uh unknown slow", rCap.HasteSlow, 0, 0.01)
	})

	// 12) 公理圆弧 6696：10% + 0.25% * 穿甲 总冷却，剩余不低于 0.5s，早晚同步缩短
	t.Run("axiom_arc_refund", func(t *testing.T) {
		// 持有公理圆弧(18穿甲, 20AH) + 幽梦(18穿甲) -> 穿甲=36, 返还率 = 10% + 0.25%*36 = 19%
		// 大招基础 100s，总急速 20 -> 总冷却 83.3333s；500s 施放，原就绪 583.3333s
		// 510s 参与 1 次击杀：剩余 73.3333 - 83.3333*0.19 = 57.5s -> 新就绪 567.5s
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "TOP", ItemIDs: []int{6696, 3142},
			RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo,
			PostEffectSeconds: 6,
			AxiomKillTimes:    []float64{510},
			HasteCatalog:      cat,
		})
		totalCD := 100.0 * 100.0 / 120.0
		refund := totalCD * (0.10 + 0.0025*36.0)
		assertNearFloat(t, "axiom earliest", r.Earliest, 500+totalCD-refund, 0.05)
		assertNearFloat(t, "axiom latest", r.Latest, 500+6+totalCD-refund, 0.05)

		// 多次击杀夹紧不低于 0.5s 剩余冷却（第 5 次 518s 击杀时已触底 518.5s 就绪，520s 时大招已就绪不延后）
		rFloor, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 100, At: 500, Level: 11,
			Position: "TOP", ItemIDs: []int{6696, 3142},
			RuneTrees: [2]int{8000, 8400}, ShardHaste: spellTimerTriNo,
			AxiomKillTimes: []float64{510, 512, 514, 516, 518, 520},
			HasteCatalog:   cat,
		})
		assertNearFloat(t, "axiom floor >= 0.5s after 5th kill", rFloor.Earliest, 518.5, 0.05)
	})

	// 13) 全部叠加一条综合用例
	t.Run("all_sources_stacked", func(t *testing.T) {
		// 中单 lv11，主巫术 8200 + 副主宰 8100：
		// 装备：残疫(15 AH + 20 UH) + 刚壁(30 UH) + 公理圆弧(20 AH + 18 穿甲) -> 装备 AH=35, 装备 UH=50
		// 海克斯龙 2 条 -> +10 AH（确定）
		// 超然(lv11, 确认带) -> +10 AH（确定）
		// 属性碎片 5007(不确定) -> 最早 +8 AH，最晚 +0
		// 蓝 Buff(中单 lv11, 不确定) -> 最早 +20 AH，最晚 +0
		// 终极猎人(主宰系, 确认带, 4 不同目标) -> 6+20 = +26 UH（确定）
		// 确定总急速 = 35 + 10 + 10 + 50 + 26 = 131
		// 最早总急速 = 131 + 8 + 20 = 159
		// 基础冷却 120s，post-effect 4s，520s 参与 1 次击杀（穿甲 18 -> 14.5% 返还）
		r, _ := computeSpellTimerReady(spellTimerCast{
			SpellKey: spellTimerKeyUltimate, BaseSeconds: 120, At: 500, Level: 11,
			Position: "MIDDLE", ItemIDs: []int{3118, 3073, 6696},
			RuneTrees:  [2]int{8200, 8100},
			ShardHaste: spellTimerTriUnknown, Transcendence: spellTimerTriYes,
			UltimateHunter: spellTimerTriYes, UltimateHunterStacks: 4,
			HextechDrakes: 2, PostEffectSeconds: 4, AxiomKillTimes: []float64{520},
			HasteCatalog: cat,
		})
		assertNearFloat(t, "stacked haste fast", r.HasteFast, 159, 0.01)
		assertNearFloat(t, "stacked haste slow", r.HasteSlow, 131, 0.01)
		cdFast := 120.0 * 100.0 / 259.0
		cdSlow := 120.0 * 100.0 / 231.0
		rate := 0.10 + 0.0025*18.0
		assertNearFloat(t, "stacked earliest", r.Earliest, 500+cdFast-cdFast*rate, 0.05)
		assertNearFloat(t, "stacked latest", r.Latest, 500+4+cdSlow-cdSlow*rate, 0.05)
	})
}

func TestR345P3EventDataParsingAndTabOnceOnlyAndRuneResolution(t *testing.T) {
	// 1. 解析 eventdata：海克斯龙、终极猎人不同受害者去重、公理圆弧击杀时刻
	rawEvents := []byte(`{
		"Events": [
			{"EventID":1,"EventName":"DragonKill","EventTime":320.0,"DragonType":"Hextech","KillerName":"EnemyJg","Assisters":["EnemyMid"]},
			{"EventID":2,"EventName":"DragonKill","EventTime":640.0,"DragonType":"Hextech","KillerName":"AllyJg","Assisters":[]},
			{"EventID":3,"EventName":"DragonKill","EventTime":960.0,"DragonType":"Hextech","KillerName":"EnemyTop","Assisters":[]},
			{"EventID":4,"EventName":"DragonKill","EventTime":1200.0,"DragonType":"Infernal","KillerName":"EnemyJg","Assisters":[]},
			{"EventID":5,"EventName":"ChampionKill","EventTime":400.0,"KillerName":"EnemyMid","VictimName":"AllyMid","Assisters":["EnemyJg"]},
			{"EventID":6,"EventName":"ChampionKill","EventTime":450.0,"KillerName":"EnemyMid","VictimName":"AllyMid","Assisters":[]},
			{"EventID":7,"EventName":"ChampionKill","EventTime":510.0,"KillerName":"EnemyTop","VictimName":"AllyTop","Assisters":["EnemyMid"]}
		]
	}`)
	events, err := parseSpellTimerEventData(rawEvents)
	if err != nil {
		t.Fatalf("parseSpellTimerEventData: %v", err)
	}
	players := []spellTimerLivePlayer{
		{SummonerName: "AllyJg", Team: "ORDER", ChampionKey: "LeeSin"},
		{SummonerName: "AllyMid", Team: "ORDER", ChampionKey: "Ahri"},
		{SummonerName: "AllyTop", Team: "ORDER", ChampionKey: "Darius"},
		{SummonerName: "EnemyTop", Team: "CHAOS", ChampionKey: "Garen"},
		{SummonerName: "EnemyJg", Team: "CHAOS", ChampionKey: "Zed"},
		{SummonerName: "EnemyMid", Team: "CHAOS", ChampionKey: "Akali"},
	}
	summary := summarizeSpellTimerEvents(events, players, "ORDER")
	if summary.EnemyHextechDrakes != 2 {
		t.Fatalf("EnemyHextechDrakes = %d, want 2", summary.EnemyHextechDrakes)
	}
	// EnemyMid 击杀 AllyMid 两次（只算 1 个不同目标）+ 助攻杀 AllyTop（+1）= 2 个不同目标
	if got := summary.UniqueTakedownsByChamp["akali"]; got != 2 {
		t.Fatalf("akali unique takedowns = %d, want 2", got)
	}
	// EnemyMid 参与击杀时刻应包含 400, 450, 510
	if got := summary.TakedownTimesByChamp["akali"]; len(got) != 3 || got[2] != 510 {
		t.Fatalf("akali takedown times = %v, want [400 450 510]", got)
	}

	// 2. 国服战绩缓存符文确认：同英雄、同主副系、>=3 场均带某符文 -> Yes；绝不新增请求
	matches := make([]gameplayMatch, 3)
	for i := range matches {
		matches[i] = gameplayMatch{
			Participants: []gameplayParticipant{
				{
					ChampionID:     84,
					PrimaryStyleID: 8100,
					SubStyleID:     8200,
					PerkIDs:        []int64{8112, 8143, 8138, 8106, 8210, 8237, 5007, 5008, 5001},
				},
			},
		}
	}
	perks := lookupCachedSpellTimerPerksFromMatches(matches, 84, 8100, 8200)
	if perks.UltimateHunter != spellTimerTriYes || perks.Transcendence != spellTimerTriYes || perks.ShardHaste != spellTimerTriYes {
		t.Fatalf("expected history confirmed perks, got %+v", perks)
	}
	if perks.Cosmic != spellTimerCosmicUnknown || perks.JackOfAllTrades != spellTimerTriUnknown {
		t.Fatalf("non-present perks in history must remain unknown, got %+v", perks)
	}

	// 3. 外服 spectator-v5 完整 perkIds 一次确认全部符文（带 -> Yes，没带 -> No）
	specPerks := spellTimerPerksFromIDs([]int64{8112, 8143, 8138, 8106, 8347, 8316, 5008, 5008, 5001}, "spectator")
	if specPerks.UltimateHunter != spellTimerTriYes || specPerks.Cosmic != spellTimerCosmicYes || specPerks.JackOfAllTrades != spellTimerTriYes {
		t.Fatalf("spectator present perks = %+v", specPerks)
	}
	if specPerks.ShardHaste != spellTimerTriNo || specPerks.Transcendence != spellTimerTriNo {
		t.Fatalf("spectator absent perks must be No, got %+v", specPerks)
	}
}

// ---------- P3 端到端运行时：eventdata 仅按 Tab 读一次、诊断字段完备无玩家名、P1/P2 点击链路 ----------

type r345FakeLiveClient struct {
	mu           sync.Mutex
	gameTime     float64
	players      []spellTimerLivePlayer
	events       []spellTimerLiveEvent
	eventFetches int32
}

func (f *r345FakeLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	f.mu.Lock()
	gt := f.gameTime
	f.mu.Unlock()
	return spellTimerGameStats{GameMode: "CLASSIC", GameTime: gt, MapNumber: 11}, nil
}

func (f *r345FakeLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	f.mu.Lock()
	out := append([]spellTimerLivePlayer(nil), f.players...)
	f.mu.Unlock()
	return out, nil
}

func (f *r345FakeLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	return "SelfPlayer", nil
}

func (f *r345FakeLiveClient) FetchEventData(ctx context.Context) ([]spellTimerLiveEvent, error) {
	atomic.AddInt32(&f.eventFetches, 1)
	f.mu.Lock()
	out := append([]spellTimerLiveEvent(nil), f.events...)
	f.mu.Unlock()
	return out, nil
}

func TestR345RuntimeUltimateAndQuestClickDiagnosticsAndEventDataNoPolling(t *testing.T) {
	stripImg := loadR345TestPNG(t, "testdata/r345-spell-timer/enemy-strip-2878x1799.png")
	tpImg := loadR345TestPNG(t, "testdata/spell-timer/spell-SummonerTeleport.png")
	tpView := NewMayhemPixelViewFromImage(tpImg, image.Point{})
	panel := spellTimerPanel{cx: 1397.0, line: 528.8, s: 1.2493}

	// 将 row=3 的任务图标替换为彩色传送（点亮），保持 row=0 为灰色非传送
	litImg := image.NewRGBA(stripImg.Bounds())
	draw.Draw(litImg, litImg.Bounds(), stripImg, stripImg.Bounds().Min, draw.Src)
	qRect3 := spellTimerQuestRect(panel, false, 3).Sub(image.Pt(1390, 520))
	for y := qRect3.Min.Y; y < qRect3.Max.Y; y++ {
		for x := qRect3.Min.X; x < qRect3.Max.X; x++ {
			sx := (x - qRect3.Min.X) * tpImg.Bounds().Dx() / qRect3.Dx()
			sy := (y - qRect3.Min.Y) * tpImg.Bounds().Dy() / qRect3.Dy()
			litImg.Set(x, y, tpImg.At(sx, sy))
		}
	}
	litView := NewMayhemPixelViewFromImage(litImg, image.Pt(1390, 520))

	live := &r345FakeLiveClient{
		gameTime: 720.0,
		players: []spellTimerLivePlayer{
			{SummonerName: "SelfPlayer", Team: "ORDER", ChampionKey: "Jinx", Level: 11, Position: "BOTTOM"},
			{SummonerName: "SecretEnemyName0", Team: "CHAOS", ChampionKey: "Braum", Level: 5, Position: "UTILITY", RawSpells: [2]string{"SummonerFlash", "SummonerExhaust"}, Spells: [2]string{"SummonerFlash", "SummonerExhaust"}},
			{SummonerName: "SecretEnemyName1", Team: "CHAOS", ChampionKey: "Akali", Level: 11, Position: "MIDDLE", Items: []int{3118}, Keystone: 8112, PrimaryRuneTree: 8100, SecondaryTree: 8200, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			{SummonerName: "SecretEnemyName2", Team: "CHAOS", ChampionKey: "Teemo", Level: 11, Position: "JUNGLE", RawSpells: [2]string{"SummonerFlash", "SummonerSmite"}, Spells: [2]string{"SummonerFlash", ""}},
			{SummonerName: "SecretEnemyName3", Team: "CHAOS", ChampionKey: "Garen", Level: 11, Position: "TOP", Items: []int{3158}, Keystone: 8437, PrimaryRuneTree: 8400, SecondaryTree: 8000, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}},
			{SummonerName: "SecretEnemyName4", Team: "CHAOS", ChampionKey: "Veigar", Level: 11, Position: "BOTTOM", RawSpells: [2]string{"SummonerFlash", "SummonerTeleport"}, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}},
		},
		events: []spellTimerLiveEvent{
			{EventName: "DragonKill", EventTime: 400, DragonType: "Hextech", KillerName: "SecretEnemyName1"},
			{EventName: "ChampionKill", EventTime: 500, KillerName: "SecretEnemyName1", VictimName: "SelfPlayer"},
		},
	}

	var diagMu sync.Mutex
	var diags []map[string]any
	capr := &r345StaticCapturer{view: litView, rc: MayhemWindowRect{W: 2878, H: 1799}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps := spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        time.Now,
		QPC:        func() (int64, int64) { return 1_000_000, 1_000_000 },
		LiveClient: live,
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			if spellKey == "SummonerTeleport" {
				return &tpView, true
			}
			return nil, false
		},
		LoadUltimateSpec: func(ctx context.Context, championID int64) (spellTimerUltimateSpec, bool) {
			switch championID {
			case 201: // Braum
				return spellTimerUltimateSpec{ChampionID: 201, Cooldowns: [3]float64{120, 100, 80}}, true
			case 84: // Akali
				return spellTimerUltimateSpec{ChampionID: 84, Cooldowns: [3]float64{100, 80, 60}}, true
			case 17: // Teemo (充能型)
				return spellTimerUltimateSpec{ChampionID: 17, Cooldowns: [3]float64{35, 30, 25}, MaxAmmo: 3}, true
			case 86: // Garen
				return spellTimerUltimateSpec{ChampionID: 86, Cooldowns: [3]float64{120, 100, 80}}, true
			default:
				return spellTimerUltimateSpec{ChampionID: championID, Cooldowns: [3]float64{100, 80, 60}}, true
			}
		},
		RecordDiagnostic: func(ev map[string]any) {
			diagMu.Lock()
			diags = append(diags, ev)
			diagMu.Unlock()
		},
		RunLowPriority: func(fn func()) { fn() },
	}
	deps.fillDefaults()

	enemies := live.players[1:]
	tracked := make([]spellTimerTrackedEnemy, len(enemies))
	for i, e := range enemies {
		tracked[i] = toSpellTimerTrackedEnemy(i, e)
	}
	sess := &spellTimerSession{
		deps:             deps,
		ctx:              ctx,
		cancel:           cancel,
		capturer:         capr,
		tracker:          newSpellTimerTracker(tracked),
		selfTeam:         "ORDER",
		enemies:          enemies,
		enemyChampionIDs: []int64{201, 84, 17, 86, 45},
		layout:           spellTimerLayout{panel: panel, left: false, rows: [5]int{0, 1, 2, 3, 4}},
		calibrated:       true,
		lastClientRect:   MayhemWindowRect{W: 2878, H: 1799},
		qpcFreq:          1_000_000,
		spellIcons:       map[string]*MayhemPixelView{"SummonerTeleport": &tpView},
		missingIcons:     map[string]bool{},
		hasteCatalog:     defaultSpellTimerHasteCatalog(),
	}

	// 按下 Tab：只读一次 eventdata，持续等待不轮询
	sess.onTabDown()
	time.Sleep(80 * time.Millisecond)
	if got := atomic.LoadInt32(&live.eventFetches); got != 1 {
		t.Fatalf("eventdata fetch count on single Tab down = %d, want 1", got)
	}

	// 1. 点击 row=0 (Braum lv5) 大招圆点 -> 忽略并记 level-under-6
	ux0, uy0 := spellTimerUltDotCenter(panel, false, 0)
	sess.processClickQueued(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ux0)), Y: int(math.Round(uy0)), TabQPC: 1_000_000, ClickQPC: 1_000_000})

	// 2. 点击 row=2 (Teemo 充能型) 大招圆点 -> 忽略并记 ammo
	ux2, uy2 := spellTimerUltDotCenter(panel, false, 2)
	sess.processClickQueued(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ux2)), Y: int(math.Round(uy2)), TabQPC: 1_000_000, ClickQPC: 1_000_000})

	// 3. 点击 row=1 (Akali lv11) 大招圆点 -> 正常计时且写入完整 spell_timer_ready 诊断（含等级、位置、主副系、keystone、基础冷却、各来源急速，且无玩家名）
	ux1, uy1 := spellTimerUltDotCenter(panel, false, 1)
	sess.processClickQueued(spellInputEvent{Kind: "click", Button: "left", X: int(math.Round(ux1)), Y: int(math.Round(uy1)), TabQPC: 1_000_000, ClickQPC: 1_000_000})

	// 4. 点击 row=3 (Garen TOP 无传送，点亮传送图标) 任务图标 -> 正常记录 QuestTeleport
	qr3 := spellTimerQuestRect(panel, false, 3)
	sess.processClickQueued(spellInputEvent{Kind: "click", Button: "left", X: (qr3.Min.X + qr3.Max.X) / 2, Y: (qr3.Min.Y + qr3.Max.Y) / 2, TabQPC: 1_000_000, ClickQPC: 1_000_000})

	// 5. 点击 row=0 (Braum UTILITY 灰色非传送) 任务图标 -> 忽略并写 NCC 与彩度比诊断
	qr0 := spellTimerQuestRect(panel, false, 0)
	sess.processClickQueued(spellInputEvent{Kind: "click", Button: "left", X: (qr0.Min.X + qr0.Max.X) / 2, Y: (qr0.Min.Y + qr0.Max.Y) / 2, TabQPC: 1_000_000, ClickQPC: 1_000_000})

	snaps := sess.tracker.Snapshot(725)
	foundAkaliUlt := false
	foundGarenQuest := false
	for _, v := range snaps {
		for _, sp := range v.Spells {
			if v.EnemyID == 1 && sp.Key == spellTimerKeyUltimate {
				foundAkaliUlt = true
			}
			if v.EnemyID == 3 && sp.Key == spellTimerKeyQuestTeleport {
				foundGarenQuest = true
			}
			if v.EnemyID == 0 || v.EnemyID == 2 {
				t.Fatalf("unexpected timer recorded for ignored enemy %d: %+v", v.EnemyID, sp)
			}
		}
	}
	if !foundAkaliUlt || !foundGarenQuest {
		t.Fatalf("expected Akali ult=%v and Garen questTP=%v", foundAkaliUlt, foundGarenQuest)
	}

	// 验证诊断完整性及隐私红线（绝不含玩家名）
	diagMu.Lock()
	defer diagMu.Unlock()
	rawAll, _ := json.Marshal(diags)
	if strings.Contains(string(rawAll), "SecretEnemyName") || strings.Contains(string(rawAll), "SelfPlayer") {
		t.Fatalf("diagnostics leaked player name: %s", string(rawAll))
	}
	var readyCount, questDiagCount, ultIgnoredCount int
	for _, d := range diags {
		switch d["event"] {
		case "spell_timer_ready":
			readyCount++
			for _, field := range []string{"level", "position", "primary_tree", "secondary_tree", "keystone", "base_cd", "haste_fast", "haste_slow", "haste_sources", "top_quest_lit"} {
				if _, ok := d[field]; !ok {
					t.Fatalf("spell_timer_ready missing field %q: %+v", field, d)
				}
			}
		case "spell_timer_click":
			if _, ok := d["quest_ncc"]; ok {
				if _, ok2 := d["quest_chroma_ratio"]; !ok2 {
					t.Fatalf("quest click diag missing quest_chroma_ratio: %+v", d)
				}
				questDiagCount++
			}
			if d["result"] == "ult-unsupported" {
				ultIgnoredCount++
			}
		}
	}
	if readyCount < 2 || questDiagCount < 2 || ultIgnoredCount < 2 {
		t.Fatalf("diag counts ready=%d quest=%d ultIgnored=%d, want >=2 each", readyCount, questDiagCount, ultIgnoredCount)
	}
}

type r345StaticCapturer struct {
	view MayhemPixelView
	rc   MayhemWindowRect
}

func (c *r345StaticCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	return spellTimerWindowInfo{Found: true, HWND: 1, Foreground: true, ClientRect: c.rc}, true
}

func (c *r345StaticCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	return c.view, c.rc, true
}

func (c *r345StaticCapturer) Close() {}

// ---------- P4：浮层双列排版 + 6 张检查 PNG 输出 ----------
// 注：R348 P2 将大招与任务传送紧凑列移至召唤师技能外侧（敌方在右侧时放右边、敌方在左侧时镜像放左边），
// 保持召唤师技能逐行严格对齐；此处保留原测试名与全部宽高/文案/不越界断言并按新规则说明列位置。

func TestR345P4OverlayLeftColumnLayoutAndRenderSixPNGs(t *testing.T) {
	icons := map[string]*MayhemPixelView{
		"SummonerFlash":            makeSolidSpellIcon(color.RGBA{R: 235, G: 205, B: 65, A: 255}, 32),
		"SummonerDot":              makeSolidSpellIcon(color.RGBA{R: 228, G: 84, B: 45, A: 255}, 32),
		"SummonerTeleport":         makeSolidSpellIcon(color.RGBA{R: 158, G: 84, B: 235, A: 255}, 32),
		"SummonerExhaust":          makeSolidSpellIcon(color.RGBA{R: 205, G: 155, B: 70, A: 255}, 32),
		spellTimerKeyUltimate:      makeSolidSpellIcon(color.RGBA{R: 62, G: 185, B: 235, A: 255}, 32),
		spellTimerKeyQuestTeleport: makeSolidSpellIcon(color.RGBA{R: 188, G: 112, B: 255, A: 255}, 32),
	}

	// 1. 仅召唤师技能列有内容 -> 220u 宽，与现有完全一致
	panel := spellTimerPanel{cx: 1280, line: 406.4, s: 1.0}
	onlyRight := []spellTimerRowCard{{
		Row: 0,
		Spells: []spellTimerSpellView{
			{Key: "SummonerFlash", Earliest: 620, Latest: 620, State: spellTimerCooling, Progress: 0.4, Remaining: 180},
			{Key: "SummonerDot", Earliest: 550, Latest: 550, State: spellTimerCooling, Progress: 0.7, Remaining: 50},
		},
	}}
	plRight := computeSpellTimerCardRects(panel, false, 2560, 1440, onlyRight)
	if len(plRight) != 1 || plRight[0].Rect.Dx() != 220 || plRight[0].Rect.Dy() != 83 {
		t.Fatalf("only-right rect = %+v, want 220x83", plRight)
	}

	// 2. 仅大招/任务传送紧凑列有内容 -> 用现有单格样式（220u 宽，1项高 46u，2项高 83u）
	onlyLeft := []spellTimerRowCard{{
		Row: 0,
		Spells: []spellTimerSpellView{
			{Key: spellTimerKeyUltimate, Earliest: 640, Latest: 650, State: spellTimerCooling, Progress: 0.3, Remaining: 70},
		},
	}}
	plLeftOnly := computeSpellTimerCardRects(panel, false, 2560, 1440, onlyLeft)
	if len(plLeftOnly) != 1 || plLeftOnly[0].Rect.Dx() != 220 || plLeftOnly[0].Rect.Dy() != 46 {
		t.Fatalf("only-left rect = %+v, want single-column 220x46", plLeftOnly)
	}

	// 3. 双列都有内容 -> 在召唤师技能外侧加约 84u 紧凑列（R348 P2：右侧默认放右边、左侧镜像放左边），不加行、不加高（仍为 83u 高）
	dualCards := []spellTimerRowCard{
		// 行 0：召唤师技能(闪现+点燃) + 外侧紧凑列(第 1 行大招冷却中、第 2 行任务传送可能就绪黄色)
		{
			Row: 0,
			Spells: []spellTimerSpellView{
				{Key: spellTimerKeyUltimate, Earliest: 790, Latest: 800, State: spellTimerCooling, Progress: 0.35, Remaining: 70},
				{Key: spellTimerKeyQuestTeleport, Earliest: 880, Latest: 930, State: spellTimerMaybe, Progress: 1.0, Remaining: 40},
				{Key: "SummonerFlash", Earliest: 950, Latest: 950, State: spellTimerCooling, Progress: 0.25, Remaining: 230},
				{Key: "SummonerDot", Earliest: 810, Latest: 810, State: spellTimerCooling, Progress: 0.55, Remaining: 90},
			},
		},
		// 行 1：仅大招（单格样式）
		{
			Row: 1,
			Spells: []spellTimerSpellView{
				{Key: spellTimerKeyUltimate, Earliest: 780, Latest: 790, State: spellTimerMaybe, Progress: 1.0, Remaining: 15},
			},
		},
		// 行 2：仅召唤师技能双招（与现有完全一致）
		{
			Row: 2,
			Spells: []spellTimerSpellView{
				{Key: "SummonerFlash", Earliest: 910, Latest: 910, State: spellTimerCooling, Progress: 0.5, Remaining: 190},
				{Key: "SummonerTeleport", Earliest: 860, Latest: 900, State: spellTimerMaybe, Progress: 1.0, Remaining: 30},
			},
		},
		// 行 3：双列单行（召唤师技能闪现 + 外侧大招 -> 高 46u，不加高）
		{
			Row: 3,
			Spells: []spellTimerSpellView{
				{Key: spellTimerKeyUltimate, Earliest: 805, Latest: 805, State: spellTimerCooling, Progress: 0.65, Remaining: 45},
				{Key: "SummonerFlash", Earliest: 940, Latest: 940, State: spellTimerCooling, Progress: 0.3, Remaining: 220},
			},
		},
		// 行 4：已就绪技能必须直接消失（含一条 ready 的大招和一条冷却中的虚弱 -> 仅剩召唤师技能单格）
		{
			Row: 4,
			Spells: []spellTimerSpellView{
				{Key: spellTimerKeyUltimate, Earliest: 600, Latest: 650, State: spellTimerUp, Progress: 1.0, Remaining: 0},
				{Key: "SummonerExhaust", Earliest: 870, Latest: 870, State: spellTimerCooling, Progress: 0.45, Remaining: 150},
			},
		},
	}

	plDual := computeSpellTimerCardRects(panel, false, 2560, 1440, dualCards)
	if len(plDual) != 5 {
		t.Fatalf("expected 5 cards, got %d", len(plDual))
	}
	// 行 0 双列高仍为 83（不加高），宽 > 220（含 ~84u 外侧紧凑列）
	if plDual[0].Rect.Dy() != 83 || plDual[0].Rect.Dx() < 300 || plDual[0].Rect.Dx() > 330 {
		t.Fatalf("row 0 dual rect = %v, want width ~314 height 83", plDual[0].Rect)
	}
	// 行 3 双列单行高仍为 46（不加高）
	if plDual[3].Rect.Dy() != 46 || plDual[3].Rect.Dx() != plDual[0].Rect.Dx() {
		t.Fatalf("row 3 dual-1-row rect = %v, want width %d height 46", plDual[3].Rect, plDual[0].Rect.Dx())
	}
	// 行 4 大招已就绪消失，退化为仅召唤师技能单格 220x46
	if plDual[4].Rect.Dx() != 220 || plDual[4].Rect.Dy() != 46 {
		t.Fatalf("row 4 after ready-pruned rect = %v, want 220x46", plDual[4].Rect)
	}

	// 验证外侧紧凑列文案：不写「剩 x:xx」，不确定阶段用黄色 #f6c861
	ltCool, lcCool := spellTimerCompactLeftText(dualCards[0].Spells[0])
	if ltCool != "13:10" || strings.Contains(ltCool, "剩") || lcCool != spellTimerColorPrimary {
		t.Fatalf("compact cool = (%q,%v)", ltCool, lcCool)
	}
	ltMaybe, lcMaybe := spellTimerCompactLeftText(dualCards[0].Spells[1])
	if ltMaybe != "15:30" || strings.Contains(ltMaybe, "剩") || lcMaybe != spellTimerColorMaybe {
		t.Fatalf("compact maybe = (%q,%v), want 15:30 + maybe yellow", ltMaybe, lcMaybe)
	}

	// 4. 生成 6 张检查 PNG 到 /tmp/dl-r345/p4-renders/（3 种尺寸 × 左右两侧），验证不越界、5 行互不重叠
	outDir := "/tmp/dl-r345/p4-renders"
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	specs := []struct {
		name  string
		w, h  int
		panel spellTimerPanel
		left  bool
	}{
		{"2878x1799-right.png", 2878, 1799, spellTimerPanel{cx: 1397.0, line: 528.8, s: 1.2493}, false},
		{"2878x1799-left.png", 2878, 1799, spellTimerPanel{cx: 1397.0, line: 528.8, s: 1.2493}, true},
		{"1920x1080-right.png", 1920, 1080, spellTimerPanel{cx: 960.0, line: 406.4 * 0.75, s: 0.75}, false},
		{"1920x1080-left.png", 1920, 1080, spellTimerPanel{cx: 960.0, line: 406.4 * 0.75, s: 0.75}, true},
		{"2560x1440-right.png", 2560, 1440, spellTimerPanel{cx: 1280.0, line: 406.4, s: 1.0}, false},
		{"2560x1440-left.png", 2560, 1440, spellTimerPanel{cx: 1280.0, line: 406.4, s: 1.0}, true},
	}

	rast := r345BitmapRasterizer{}
	for _, sc := range specs {
		frame := renderSpellTimerOverlay(sc.panel, sc.left, sc.w, sc.h, dualCards, icons, rast)
		if frame == nil || len(frame.Cards) != 5 {
			t.Fatalf("%s: expected 5 rendered cards, got %v", sc.name, frame)
		}
		screenRect := image.Rect(0, 0, sc.w, sc.h)
		for i, c := range frame.Cards {
			if !c.Rect.In(screenRect) {
				t.Fatalf("%s: card row=%d rect=%v out of screen %v", sc.name, c.Row, c.Rect, screenRect)
			}
			for j := i + 1; j < len(frame.Cards); j++ {
				if c.Rect.Overlaps(frame.Cards[j].Rect) {
					t.Fatalf("%s: cards overlap: row %d (%v) and row %d (%v)", sc.name, c.Row, c.Rect, frame.Cards[j].Row, frame.Cards[j].Rect)
				}
			}
		}
		// 合成整屏检查图（深色底 + Tab 面板轮廓示意 + 预乘 BGRA 浮层），写入 /tmp/dl-r345/p4-renders/
		canvas := composeR345OverlayPreview(sc.w, sc.h, sc.panel, sc.left, frame)
		outPath := filepath.Join(outDir, sc.name)
		f, err := os.Create(outPath)
		if err != nil {
			t.Fatalf("create %s: %v", outPath, err)
		}
		if err := png.Encode(f, canvas); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", outPath, err)
		}
		_ = f.Close()
	}
}

func composeR345OverlayPreview(w, h int, p spellTimerPanel, left bool, frame *spellTimerOverlayFrame) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 0x0b, G: 0x10, B: 0x18, A: 255}
	draw.Draw(img, img.Bounds(), &image.Uniform{C: bg}, image.Point{}, draw.Src)

	// 绘制模拟 Tab 面板框与 5 行参考线，便于肉眼直观确认卡片与面板对齐、无遮挡、无越界
	panelRect := image.Rect(
		int(math.Round(p.cx-760*p.s)),
		int(math.Round(p.line)),
		int(math.Round(p.cx+760*p.s)),
		int(math.Round(p.line+525*p.s)),
	).Intersect(img.Bounds())
	draw.Draw(img, panelRect, &image.Uniform{C: color.RGBA{R: 0x15, G: 0x1e, B: 0x2c, A: 255}}, image.Point{}, draw.Src)
	// 中线与 5 行敌方参考色块
	midX := int(math.Round(p.cx))
	for y := panelRect.Min.Y; y < panelRect.Max.Y; y++ {
		if midX >= 0 && midX < w {
			img.SetRGBA(midX, y, color.RGBA{R: 0x6b, G: 0x56, B: 0x2c, A: 255})
		}
	}
	for row := 0; row < 5; row++ {
		cy := int(math.Round(p.line + (spellTimerCardCenterBaseY+spellTimerRowPitch*float64(row))*p.s))
		for x := panelRect.Min.X; x < panelRect.Max.X; x++ {
			if cy >= 0 && cy < h {
				img.SetRGBA(x, cy, color.RGBA{R: 0x22, G: 0x2d, B: 0x3f, A: 255})
			}
		}
	}

	// 将预乘 BGRA 浮层合成到画布
	for ly := 0; ly < frame.Height; ly++ {
		dy := frame.Rect.Min.Y + ly
		if dy < 0 || dy >= h {
			continue
		}
		for lx := 0; lx < frame.Width; lx++ {
			dx := frame.Rect.Min.X + lx
			if dx < 0 || dx >= w {
				continue
			}
			off := (ly*frame.Width + lx) * 4
			sb, sg, sr, sa := int(frame.BGRA[off]), int(frame.BGRA[off+1]), int(frame.BGRA[off+2]), int(frame.BGRA[off+3])
			if sa == 0 {
				continue
			}
			inv := 255 - sa
			dst := img.RGBAAt(dx, dy)
			r := clampByte(sr + (int(dst.R)*inv+127)/255)
			g := clampByte(sg + (int(dst.G)*inv+127)/255)
			b := clampByte(sb + (int(dst.B)*inv+127)/255)
			img.SetRGBA(dx, dy, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return img
}

// r345BitmapRasterizer 使用 5x7 清晰像素字模渲染数字与冒号，供 6 张检查 PNG 直观展示读数。
type r345BitmapRasterizer struct{}

var r345Glyph5x7 = map[rune][7]string{
	'0': {"01110", "10001", "10011", "10101", "11001", "10001", "01110"},
	'1': {"00100", "01100", "00100", "00100", "00100", "00100", "01110"},
	'2': {"01110", "10001", "00001", "00110", "01000", "10000", "11111"},
	'3': {"11110", "00001", "00001", "01110", "00001", "00001", "11110"},
	'4': {"00010", "00110", "01010", "10010", "11111", "00010", "00010"},
	'5': {"11111", "10000", "11110", "00001", "00001", "10001", "01110"},
	'6': {"01110", "10000", "11110", "10001", "10001", "10001", "01110"},
	'7': {"11111", "00001", "00010", "00100", "01000", "01000", "01000"},
	'8': {"01110", "10001", "10001", "01110", "10001", "10001", "01110"},
	'9': {"01110", "10001", "10001", "01111", "00001", "00001", "01110"},
	':': {"00000", "00100", "00100", "00000", "00100", "00100", "00000"},
	' ': {"00000", "00000", "00000", "00000", "00000", "00000", "00000"},
}

func (r345BitmapRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	runes := []rune(text)
	if len(runes) == 0 {
		return 0, 0
	}
	scale := max(1, style.SizePx/8)
	cw := 6 * scale
	h := 7 * scale
	return len(runes) * cw, h
}

func (r r345BitmapRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	w, h := r.Measure(text, style)
	if w <= 0 || h <= 0 {
		return nil, 0, 0
	}
	scale := max(1, style.SizePx/8)
	cw := 6 * scale
	alpha := make([]byte, w*h)
	for i, ch := range []rune(text) {
		g, ok := r345Glyph5x7[ch]
		if !ok {
			// 非 ASCII 中文等绘制清晰的 4x5 块示意，保持与单测一致的宽度表现
			g = [7]string{"00000", "11110", "10010", "11110", "10010", "11110", "00000"}
		}
		for gy := 0; gy < 7; gy++ {
			for gx := 0; gx < 5; gx++ {
				if g[gy][gx] != '1' {
					continue
				}
				for sy := 0; sy < scale; sy++ {
					for sx := 0; sx < scale; sx++ {
						px := i*cw + gx*scale + sx
						py := gy*scale + sy
						if px < w && py < h {
							alpha[py*w+px] = 255
						}
					}
				}
			}
		}
	}
	return alpha, w, h
}
