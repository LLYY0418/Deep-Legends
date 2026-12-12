package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"io"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R325 W3 T10：几何、门禁、稀有度、匹配融合、协议编解码与状态机单元测试。

func TestR325RecognizerGeometryAspectRatiosAndDPI(t *testing.T) {
	tbl := DefaultMayhemGeometryTable()

	// 1. 核对 2878x1798 (16:10) 与 video-analysis.md 实测 (560, 322, 532, 877) 误差 ≤ 1px。
	layout28k, ok := ComputeMayhemLayout(MayhemRecognizerRect{X: 0, Y: 0, W: 2878, H: 1798}, 3, 1.5, &tbl)
	if !ok {
		t.Fatal("ComputeMayhemLayout(2878x1798, 3) failed")
	}
	if layout28k.ProfileName != "16:10" {
		t.Fatalf("expected profile 16:10, got %q", layout28k.ProfileName)
	}
	wantCard0 := image.Rect(560, 322, 560+532, 322+877)
	gotCard0 := layout28k.Slots[0].CardRect
	if absInt(gotCard0.Min.X-wantCard0.Min.X) > 1 || absInt(gotCard0.Min.Y-wantCard0.Min.Y) > 1 ||
		absInt(gotCard0.Dx()-wantCard0.Dx()) > 1 || absInt(gotCard0.Dy()-wantCard0.Dy()) > 1 {
		t.Fatalf("2878x1798 slot0 rect drift: got=%v want≈%v", gotCard0, wantCard0)
	}
	// 三卡中心与画面中线对称（误差 ≤ 1px）。
	centerX := (layout28k.GroupRect.Min.X + layout28k.GroupRect.Max.X) / 2
	if absInt(centerX-2878/2) > 1 {
		t.Fatalf("2878x1798 group not centered: center=%d want≈%d", centerX, 2878/2)
	}

	// 2. 验证 16:9 (1920x1080)、21:9 (3440x1440) 的三选一与四选一布局及 DPI 换算。
	cases := []struct {
		name        string
		rect        MayhemRecognizerRect
		cards       int
		dpi         float64
		wantProfile string
	}{
		{"1080p-3card-100%", MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}, 3, 1.0, "16:9"},
		{"1080p-4card-125%", MayhemRecognizerRect{X: 100, Y: 50, W: 1920, H: 1080}, 4, 1.25, "16:9"},
		{"1440p-3card-150%", MayhemRecognizerRect{X: 0, Y: 0, W: 2560, H: 1440}, 3, 1.5, "16:9"},
		{"ultrawide-3card-100%", MayhemRecognizerRect{X: 0, Y: 0, W: 3440, H: 1440}, 3, 1.0, "21:9"},
		{"ultrawide-4card-125%", MayhemRecognizerRect{X: 0, Y: 0, W: 3440, H: 1440}, 4, 1.25, "21:9"},
		{"narrow-4card-fallback", MayhemRecognizerRect{X: 0, Y: 0, W: 1024, H: 768}, 4, 1.0, "fallback"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lay, ok := ComputeMayhemLayout(tc.rect, tc.cards, tc.dpi, &tbl)
			if !ok {
				t.Fatalf("ComputeMayhemLayout failed for %+v", tc)
			}
			if lay.ProfileName != tc.wantProfile {
				t.Fatalf("profile=%q want=%q", lay.ProfileName, tc.wantProfile)
			}
			if len(lay.Slots) != tc.cards || len(lay.GapTopRects) != tc.cards-1 {
				t.Fatalf("slots=%d gaps=%d want=%d/%d", len(lay.Slots), len(lay.GapTopRects), tc.cards, tc.cards-1)
			}
			bounds := image.Rect(0, 0, tc.rect.W, tc.rect.H)
			for i, s := range lay.Slots {
				if !s.CardRect.In(bounds) || s.IconRect.Empty() || s.TitleRect.Empty() {
					t.Fatalf("slot %d invalid rects: card=%v icon=%v title=%v", i, s.CardRect, s.IconRect, s.TitleRect)
				}
				if i > 0 && s.CardRect.Min.X <= lay.Slots[i-1].CardRect.Max.X {
					t.Fatalf("slots %d and %d overlap: %v vs %v", i-1, i, lay.Slots[i-1].CardRect, s.CardRect)
				}
			}
			// 验证 16:9 / 21:9 按高度等比缩放（21:9 卡宽应与同高度 16:9 2560x1440 卡宽一致）。
			if tc.name == "ultrawide-3card-100%" {
				lay1440, _ := ComputeMayhemLayout(MayhemRecognizerRect{W: 2560, H: 1440}, 3, 1.0, &tbl)
				if absInt(lay.Slots[0].CardRect.Dx()-lay1440.Slots[0].CardRect.Dx()) > 1 {
					t.Fatalf("21:9 card width %d != 16:9 same-H card width %d", lay.Slots[0].CardRect.Dx(), lay1440.Slots[0].CardRect.Dx())
				}
			}
			// 验证物理->DIP->物理换算精度。
			roundTrip := MayhemDIPToPhysicalRect(lay.OverlayDIPRect, tc.dpi)
			tol := int(math.Ceil(tc.dpi)) + 1
			if absInt(roundTrip.X-lay.OverlayScreenRect.X) > tol || absInt(roundTrip.W-lay.OverlayScreenRect.W) > tol {
				t.Fatalf("DPI roundtrip drift: orig=%+v dip=%+v back=%+v", lay.OverlayScreenRect, lay.OverlayDIPRect, roundTrip)
			}
		})
	}

	// 3. 异常参数拒绝。
	if _, ok := ComputeMayhemLayout(MayhemRecognizerRect{W: 200, H: 100}, 3, 1.0, nil); ok {
		t.Fatal("expected small window to fail")
	}
	if _, ok := ComputeMayhemLayout(MayhemRecognizerRect{W: 1920, H: 1080}, 5, 1.0, nil); ok {
		t.Fatal("expected unsupported cardCount=5 to fail")
	}

	// 4. BGRA 与 RGBA 像素视图一致性验证（模拟 Windows BitBlt DIBSection）。
	rgba := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	rgba.SetNRGBA(2, 1, color.NRGBA{R: 210, G: 160, B: 85, A: 255})
	bgraPix := make([]byte, len(rgba.Pix))
	for i := 0; i < len(rgba.Pix); i += 4 {
		bgraPix[i+0] = rgba.Pix[i+2] // B
		bgraPix[i+1] = rgba.Pix[i+1] // G
		bgraPix[i+2] = rgba.Pix[i+0] // R
		bgraPix[i+3] = rgba.Pix[i+3] // A
	}
	vRGBA := NewMayhemPixelViewFromImage(rgba, image.Pt(10, 20))
	vBGRA := MayhemPixelView{Pix: bgraPix, Stride: rgba.Stride, Format: MayhemPixelBGRA, Bounds: image.Rect(10, 20, 14, 24)}
	r1, g1, b1, ok1 := vRGBA.PixelRGB(12, 21)
	r2, g2, b2, ok2 := vBGRA.PixelRGB(12, 21)
	if !ok1 || !ok2 || r1 != r2 || g1 != g2 || b1 != b2 || r1 != 210 || g1 != 160 || b1 != 85 {
		t.Fatalf("RGBA(%d,%d,%d,%v) != BGRA(%d,%d,%d,%v)", r1, g1, b1, ok1, r2, g2, b2, ok2)
	}
}

// buildSyntheticPanelFrame 合成指定分辨率、槽数（3/4）、稀有度（silver/gold/prismatic）、悬停高光与中央 Tooltip 的卡片帧。
func buildSyntheticPanelFrame(
	rect MayhemRecognizerRect,
	cardCount int,
	rarity string,
	centralTooltip bool,
	emptyIcons bool,
	prismaticGradient bool,
) MayhemPixelView {
	img := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	// 暗遮罩背景（均匀中低亮度，模拟游戏画面压暗）。
	for y := 0; y < rect.H; y++ {
		for x := 0; x < rect.W; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 42, G: 55, B: 68, A: 255})
		}
	}
	lay, _ := ComputeMayhemLayout(rect, cardCount, 1.0, nil)
	borderColor := func(x, x0, x1 int) color.NRGBA {
		switch rarity {
		case MayhemRaritySilver:
			return color.NRGBA{R: 205, G: 212, B: 218, A: 255}
		case MayhemRarityGold:
			return color.NRGBA{R: 222, G: 192, B: 145, A: 255}
		case MayhemRarityPrismatic:
			if prismaticGradient {
				// 水平冷暖多色渐变（品红 -> 紫蓝 -> 青 -> 暖金）
				t := float64(x-x0) / float64(mayhemMaxInt(1, x1-x0))
				switch {
				case t < 0.33:
					return color.NRGBA{R: 220, G: 110, B: 235, A: 255}
				case t < 0.66:
					return color.NRGBA{R: 110, G: 185, B: 240, A: 255}
				default:
					return color.NRGBA{R: 240, G: 185, B: 120, A: 255}
				}
			}
			return color.NRGBA{R: 205, G: 120, B: 235, A: 255}
		default:
			return color.NRGBA{R: 222, G: 192, B: 145, A: 255}
		}
	}

	fillRect := func(r image.Rectangle, c color.NRGBA) {
		r = r.Intersect(img.Bounds())
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
	}

	for _, slot := range lay.Slots {
		c := slot.CardRect
		// 外框（渐变色或纯色）
		for y := c.Min.Y; y < c.Max.Y; y++ {
			for x := c.Min.X; x < c.Max.X; x++ {
				img.SetNRGBA(x, y, borderColor(x, c.Min.X, c.Max.X))
			}
		}
		// 顶部最亮 2px 边缘高光
		fillRect(image.Rect(c.Min.X+4, c.Min.Y, c.Max.X-4, c.Min.Y+3), color.NRGBA{R: 252, G: 248, B: 240, A: 255})
		// 卡内极暗纯色区
		padX := mayhemMaxInt(8, c.Dx()/16)
		padY := mayhemMaxInt(8, c.Dy()/24)
		fillRect(image.Rect(c.Min.X+padX, c.Min.Y+padY, c.Max.X-padX, c.Max.Y-padY), color.NRGBA{R: 4, G: 15, B: 18, A: 255})

		if !emptyIcons {
			// 在图标区画高对比几何剪影（供内容门禁通过）
			ir := slot.IconRect
			inner := image.Rect(ir.Min.X+ir.Dx()/4, ir.Min.Y+ir.Dy()/4, ir.Max.X-ir.Dx()/4, ir.Max.Y-ir.Dy()/4)
			fillRect(inner, color.NRGBA{R: 235, G: 220, B: 180, A: 255})
			// 在标题区画居中文字亮条
			tr := slot.TitleRect
			txt := image.Rect(tr.Min.X+tr.Dx()/3, tr.Min.Y+tr.Dy()/3, tr.Max.X-tr.Dx()/3, tr.Max.Y-tr.Dy()/3)
			fillRect(txt, color.NRGBA{R: 240, G: 235, B: 220, A: 255})
		}
	}

	if centralTooltip {
		// 模拟巨型中央 Tooltip 横跨三卡标题区与卡间间隙（黑框 + 亮金顶边）
		tr0 := lay.Slots[0].TitleRect
		trLast := lay.Slots[len(lay.Slots)-1].TitleRect
		ttRect := image.Rect(tr0.Min.X, tr0.Min.Y-2, trLast.Max.X, tr0.Max.Y+40)
		fillRect(ttRect, color.NRGBA{R: 6, G: 12, B: 16, A: 255})
		fillRect(image.Rect(ttRect.Min.X, ttRect.Min.Y, ttRect.Max.X, ttRect.Min.Y+3), color.NRGBA{R: 195, G: 165, B: 105, A: 255})
	}

	return NewMayhemPixelViewFromImage(img, image.Point{})
}

func TestR325RecognizerGateRaritiesAndFourCardSynthetic(t *testing.T) {
	rect1080 := MayhemRecognizerRect{W: 1920, H: 1080}
	rectUW := MayhemRecognizerRect{W: 3440, H: 1440}

	// 1. 白银 / 黄金 / 棱彩（单色紫与多色渐变）三选一 & 四选一全部精确识别。
	cases := []struct {
		name     string
		rect     MayhemRecognizerRect
		cards    int
		rarity   string
		gradient bool
	}{
		{"1080p-silver-3", rect1080, 3, MayhemRaritySilver, false},
		{"1080p-gold-3", rect1080, 3, MayhemRarityGold, false},
		{"1080p-prismatic-purple-3", rect1080, 3, MayhemRarityPrismatic, false},
		{"1080p-prismatic-gradient-3", rect1080, 3, MayhemRarityPrismatic, true},
		{"1080p-silver-4", rect1080, 4, MayhemRaritySilver, false},
		{"1080p-gold-4", rect1080, 4, MayhemRarityGold, false},
		{"ultrawide-prismatic-4", rectUW, 4, MayhemRarityPrismatic, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := buildSyntheticPanelFrame(tc.rect, tc.cards, tc.rarity, false, false, tc.gradient)
			res := EvaluateMayhemGate(view, tc.rect, 1.0, nil, nil)
			if !res.Present || res.CardCount != tc.cards || res.Rarity != tc.rarity {
				t.Fatalf("gate got present=%v cards=%d rarity=%q (HSV=%.1f/%.2f/%.2f), want true/%d/%q",
					res.Present, res.CardCount, res.Rarity, res.BorderMedH, res.BorderMedS, res.BorderMedV, tc.cards, tc.rarity)
			}
			for i, blk := range res.TooltipBlocked {
				if blk {
					t.Fatalf("unexpected tooltip block on clean slot %d", i)
				}
			}
		})
	}

	// 2. 中央 Tooltip 遮挡时：门禁依然为 Present=true（抗 Tooltip 遮挡），且标记 TooltipBlocked=true。
	ttView := buildSyntheticPanelFrame(rect1080, 3, MayhemRarityGold, true, false, false)
	ttRes := EvaluateMayhemGate(ttView, rect1080, 1.0, nil, nil)
	if !ttRes.Present || ttRes.CardCount != 3 || ttRes.Rarity != MayhemRarityGold {
		t.Fatalf("gate failed under central tooltip: %+v", ttRes)
	}
	for i, blk := range ttRes.TooltipBlocked {
		if !blk {
			t.Fatalf("expected slot %d to be marked tooltipBlocked under central tooltip", i)
		}
	}

	// 3. 选中清空空框（无图标内容）应立刻判 Present=false。
	emptyView := buildSyntheticPanelFrame(rect1080, 3, MayhemRarityGold, false, true, false)
	emptyRes := EvaluateMayhemGate(emptyView, rect1080, 1.0, nil, nil)
	if emptyRes.Present {
		t.Fatalf("expected empty-content frames after pick to fail gate, got %+v", emptyRes)
	}

	// 4. 纯黑帧应判 BlackFrame=true 且 Present=false。
	blackImg := image.NewNRGBA(image.Rect(0, 0, 640, 360))
	blackRes := EvaluateMayhemGate(NewMayhemPixelViewFromImage(blackImg, image.Point{}), MayhemRecognizerRect{W: 640, H: 360}, 1.0, nil, nil)
	if !blackRes.BlackFrame || blackRes.Present {
		t.Fatalf("expected black frame detection, got black=%v present=%v", blackRes.BlackFrame, blackRes.Present)
	}
}

type fakeMayhemOCR struct {
	available bool
	calls     int
	fn        func(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error)
}

func (f *fakeMayhemOCR) Available() bool { return f.available }

func (f *fakeMayhemOCR) RecognizeTitle(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	f.calls++
	if f.fn != nil {
		return f.fn(view, rect)
	}
	return MayhemOCRResult{}, nil
}

func TestR325RecognizerMatchFusionCacheAndFuzzyOCR(t *testing.T) {
	// 1. 名称归一化与模糊相似度（含标点剥离与形近易混字）。
	if got := NormalizeMayhemAugmentName("小蜜蜂！！！ "); got != "小蜜蜂" {
		t.Fatalf("NormalizeMayhemAugmentName=%q want 小蜜蜂", got)
	}
	if sim := MayhemNameSimilarity("生机进发", "生机迸发"); sim < 0.85 {
		t.Fatalf("expected confusable char similarity >= 0.85, got %.3f", sim)
	}
	if sim := MayhemNameSimilarity("无尽大杀四方", "闪现向前"); sim > 0.35 {
		t.Fatalf("unrelated names too similar: %.3f", sim)
	}

	// 2. 内置词典加载与 init_catalog 单行 ≤256 KiB 验证。
	catalog := BuildBundledMayhemCatalog()
	if len(catalog) < 200 {
		t.Fatalf("expected >= 200 bundled mayhem augments, got %d", len(catalog))
	}
	lines, err := EncodeMayhemInitCatalogCommands(catalog, nil)
	if err != nil {
		t.Fatalf("EncodeMayhemInitCatalogCommands error: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected bundled catalog (%d entries) to fit in 1 JSONL line, got %d lines", len(catalog), len(lines))
	}
	if len(lines[0]) > MayhemRecognizerMaxLineBytes {
		t.Fatalf("init_catalog line size %d exceeds 256 KiB", len(lines[0]))
	}
	cmd, err := DecodeMayhemRecognizerCommand(lines[0])
	if err != nil || cmd.Cmd != MayhemCmdInitCatalog || len(cmd.Catalog) != len(catalog) {
		t.Fatalf("init_catalog roundtrip failed: err=%v cmd=%q len=%d", err, cmd.Cmd, len(cmd.Catalog))
	}

	// 3. 标题指纹缓存 LRU 有界性、序列化上限与候选集约束。
	cache := NewMayhemTitleCache(3)
	mkFP := func(seed uint64, aspectQ int) MayhemTitleFingerprint {
		return MayhemTitleFingerprint{
			Bits:    [4]uint64{seed, seed ^ 0xaaaaaaaaaaaaaaaa, seed * 3, seed * 7},
			AspectQ: aspectQ,
			Valid:   true,
		}
	}
	fp1 := mkFP(0x1111111111111111, 41)
	fp2 := mkFP(0x2222222222222222, 42)
	fp3 := mkFP(0x3333333333333333, 43)
	fp4 := mkFP(0x4444444444444444, 44)
	cache.Put(fp1, 1038, MayhemRarityGold)
	cache.Put(fp2, 2091, MayhemRarityGold)
	cache.Put(fp3, 1353, MayhemRarityGold)
	// 访问 fp1 刷新 LRU，随后写入 fp4 应淘汰最久未用的 fp2。
	if id, _, ok := cache.Lookup(fp1, MayhemRarityGold, []int64{1038, 2083}, 34, 4); !ok || id != 1038 {
		t.Fatalf("expected cache hit 1038, got id=%d ok=%v", id, ok)
	}
	cache.Put(fp4, 1401, MayhemRarityGold)
	if cache.Len() != 3 {
		t.Fatalf("expected LRU bounded len=3, got %d", cache.Len())
	}
	if _, _, ok := cache.Lookup(fp2, MayhemRarityGold, nil, 34, 4); ok {
		t.Fatal("expected fp2 to be evicted by LRU")
	}
	// 候选集保护：fp1 属于 1038，若当前图标候选集只含 {2091, 1061} 不得误命中 1038。
	if _, _, ok := cache.Lookup(fp1, MayhemRarityGold, []int64{2091, 1061}, 34, 4); ok {
		t.Fatal("cache must not return augment outside icon collision candidates")
	}
	// 序列化往返 + 超 128 KiB 拒绝。
	rawCache, err := cache.MarshalJSON()
	if err != nil {
		t.Fatalf("cache MarshalJSON failed: %v", err)
	}
	cache2 := NewMayhemTitleCache(10)
	if err := cache2.UnmarshalJSON(rawCache); err != nil || cache2.Len() != 3 {
		t.Fatalf("cache UnmarshalJSON failed: err=%v len=%d", err, cache2.Len())
	}
	if err := cache2.UnmarshalJSON(bytes.Repeat([]byte("a"), MayhemTitleCacheMaxBytes+1)); err == nil {
		t.Fatal("expected UnmarshalJSON to reject payload > 128 KiB")
	}

	// 4. 融合测试：碰撞图标 -> OCR 模糊纠正回写缓存 -> 二次直接缓存命中零 OCR；OCR 不可用则降级 unknown。
	sameIcon := make([]byte, mayhemIconVecLen)
	for i := range sameIcon {
		sameIcon[i] = uint8((i * 13) % 251)
	}
	matcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 1038, Name: "有始有终", Rarity: MayhemRarityGold, IconVec: sameIcon},
		{ID: 2083, Name: "牙仙子", Rarity: MayhemRarityGold, IconVec: sameIcon},
		{ID: 1401, Name: "生机迸发", Rarity: MayhemRarityGold},
	}, nil)

	// 构造含可计算标题指纹与图标像素的合成视图。
	rect := MayhemRecognizerRect{W: 1280, H: 800}
	lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	slot := lay.Slots[0]
	img := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	// 把 sameIcon 铺进 slot.IconRect
	for y := slot.IconRect.Min.Y; y < slot.IconRect.Max.Y; y++ {
		gy := (y - slot.IconRect.Min.Y) * mayhemIconVecSide / slot.IconRect.Dy()
		for x := slot.IconRect.Min.X; x < slot.IconRect.Max.X; x++ {
			gx := (x - slot.IconRect.Min.X) * mayhemIconVecSide / slot.IconRect.Dx()
			v := sameIcon[gy*mayhemIconVecSide+gx]
			img.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v, A: 255})
		}
	}
	// 在 TitleRect 居中绘制带笔画变化的模拟文字块
	tr := slot.TitleRect
	for y := tr.Min.Y + tr.Dy()/4; y < tr.Max.Y-tr.Dy()/4; y++ {
		for x := tr.Min.X + tr.Dx()/3; x < tr.Max.X-tr.Dx()/3; x++ {
			if ((x + y) % 3) != 0 {
				img.SetNRGBA(x, y, color.NRGBA{R: 238, G: 232, B: 215, A: 255})
			}
		}
	}
	view := NewMayhemPixelViewFromImage(img, image.Point{})

	// 4a. 无 OCR 且缓存为空 -> 碰撞槽必须严格降级 unknown，绝不盲猜 1038 或 2083。
	titleCache := NewMayhemTitleCache(16)
	resNoOCR := matcher.RecognizeSlot(view, slot, MayhemRarityGold, false, titleCache, &fakeMayhemOCR{available: false})
	if resNoOCR.Status != MayhemSlotStatusUnknown || resNoOCR.AugmentID != 0 {
		t.Fatalf("expected unknown without OCR on colliding icon, got %+v", resNoOCR)
	}

	// 4b. 开启假 OCR 返回带轻微噪声文本 -> 精准命中 1038 并自动写入标题指纹缓存。
	ocr := &fakeMayhemOCR{
		available: true,
		fn: func(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
			return MayhemOCRResult{Text: "有始有终!", Confidence: 0.92}, nil
		},
	}
	resOCR := matcher.RecognizeSlot(view, slot, MayhemRarityGold, false, titleCache, ocr)
	if resOCR.Status != MayhemSlotStatusReady || resOCR.AugmentID != 1038 || resOCR.Method != MayhemMethodOCR || ocr.calls != 1 {
		t.Fatalf("expected OCR hit 1038 (1 call), got %+v calls=%d", resOCR, ocr.calls)
	}

	// 4c. 再次识别同一张卡 -> 命中标题指纹缓存，零 OCR 调用！
	resCache := matcher.RecognizeSlot(view, slot, MayhemRarityGold, false, titleCache, ocr)
	if resCache.Status != MayhemSlotStatusReady || resCache.AugmentID != 1038 || resCache.Method != MayhemMethodCache || ocr.calls != 1 {
		t.Fatalf("expected cache hit 1038 with zero new OCR calls, got %+v calls=%d", resCache, ocr.calls)
	}

	// 4d. 乱码 OCR 输出 -> 严守红线，降级 unknown 不污染缓存。
	garbageOCR := &fakeMayhemOCR{
		available: true,
		fn: func(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
			return MayhemOCRResult{Text: "阿巴阿巴乱码", Confidence: 0.3}, nil
		},
	}
	emptyCache := NewMayhemTitleCache(16)
	resGarbage := matcher.RecognizeSlot(view, slot, MayhemRarityGold, false, emptyCache, garbageOCR)
	if resGarbage.Status != MayhemSlotStatusUnknown || resGarbage.AugmentID != 0 || emptyCache.Len() != 0 {
		t.Fatalf("expected unknown and untouched cache on garbage OCR, got %+v cacheLen=%d", resGarbage, emptyCache.Len())
	}
}

func TestR325RecognizerProtocolJSONLAndLimits(t *testing.T) {
	// 0. 验证 T10-1：协议命令已彻底移除 CatalogPath/TitleCachePath，杜绝识别子进程直接读写磁盘。
	cmdType := reflect.TypeOf(MayhemRecognizerCommand{})
	for _, removed := range []string{"CatalogPath", "TitleCachePath"} {
		if _, exists := cmdType.FieldByName(removed); exists {
			t.Fatalf("MayhemRecognizerCommand must not expose %s (sub-process must never write files)", removed)
		}
	}

	// 1. 验证全部 stdin 命令编解码与字段对齐 §3.1。
	cmds := []MayhemRecognizerCommand{
		{Cmd: MayhemCmdStart, Seq: 1, GameIDHash: "a1b2c3d4e5f60708", ChampionID: 145, Patch: "16.23", OverlayEmit: false, Settings: &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}},
		{Cmd: MayhemCmdGameTick, GameTimeSec: 14.2, Level: 3, GameMode: "KIWI"},
		{Cmd: MayhemCmdSettings, Settings: &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: false, StyleFitHint: true}},
		{Cmd: MayhemCmdStop, Reason: "gameflow-left"},
	}
	var cmdBuf bytes.Buffer
	for _, c := range cmds {
		line, err := EncodeMayhemRecognizerLine(c)
		if err != nil {
			t.Fatalf("EncodeMayhemRecognizerLine(%s) failed: %v", c.Cmd, err)
		}
		if bytes.Contains(line, []byte("catalogPath")) || bytes.Contains(line, []byte("titleCachePath")) {
			t.Fatalf("encoded command unexpectedly contains file path field: %s", string(line))
		}
		if _, err := cmdBuf.Write(line); err != nil {
			t.Fatalf("write cmd buffer failed: %v", err)
		}
	}
	reader := NewMayhemRecognizerLineReader(&cmdBuf)
	for i, want := range cmds {
		got, err := reader.ReadCommand()
		if err != nil {
			t.Fatalf("ReadCommand[%d] failed: %v", i, err)
		}
		if got.Cmd != want.Cmd || got.ChampionID != want.ChampionID || got.GameMode != want.GameMode || got.Reason != want.Reason {
			t.Fatalf("command[%d] mismatch: got=%+v want=%+v", i, got, want)
		}
	}
	if _, err := reader.ReadCommand(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after reading all commands, got %v", err)
	}

	// 2. 验证全部 stdout 消息（ready / state / diag / metrics / title_cache）严格匹配 §3.1 与 T10-1 约定。
	validFP := strings.Repeat("a1", 32)
	msgs := []any{
		MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: 12345, CaptureEngine: "bitblt", OCRZhAvailable: true, Templates: 243},
		MayhemRecognizerStateEvent{
			Type: MayhemMsgState, Seq: 12, Visible: true, Trigger: MayhemTriggerReroll, Round: 2, Rarity: MayhemRarityGold, CardCount: 3,
			GameRect: MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
			Slots: []MayhemRecognizerSlotState{
				{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1029, Method: MayhemMethodIcon, Confidence: 0.96, ElapsedMs: 3},
				{Slot: 1, Status: MayhemSlotStatusLoading, AugmentID: 0, Method: MayhemMethodNone, Confidence: 0, ElapsedMs: 0},
			},
			ClearMs: 74, ReadyMs: 0,
		},
		MayhemRecognizerDiagEvent{
			Type: MayhemMsgDiag, Event: "mayhem_augment_round_observed",
			Payload: map[string]any{"game_id_hash": "a1b2c3d4e5f60708", "round": 2, "card_count": 3},
		},
		MayhemRecognizerMetricsEvent{
			Type: MayhemMsgMetrics, WindowMs: 60000, CaptureP50Ms: 0.8, CaptureP95Ms: 1.9,
			RecognizeP50Ms: 4.2, RecognizeP95Ms: 24.5,
			Hits:        MayhemRecognizerHits{Icon: 14, Cache: 3, OCR: 1, Unknown: 0},
			BlackFrames: 0, CPUPct: 0.21, WorkingSetMB: 22.4, ThrottledCount: 0,
		},
		MayhemRecognizerTitleCacheEvent{
			Type: MayhemMsgTitleCache, Replace: false,
			Entries: []MayhemTitleCacheEntry{
				{Fingerprint: validFP, AspectQ: 41, AugmentID: 1038, Rarity: MayhemRarityGold},
			},
		},
	}
	var msgBuf bytes.Buffer
	for _, m := range msgs {
		line, err := EncodeMayhemRecognizerLine(m)
		if err != nil {
			t.Fatalf("EncodeMayhemRecognizerLine failed: %v", err)
		}
		if _, err := msgBuf.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	msgReader := NewMayhemRecognizerLineReader(&msgBuf)
	gotReady, err := msgReader.ReadMessage()
	if err != nil || gotReady.Ready == nil || gotReady.Ready.Templates != 243 {
		t.Fatalf("ready decode failed: %+v err=%v", gotReady, err)
	}
	gotState, err := msgReader.ReadMessage()
	if err != nil || gotState.State == nil || gotState.State.ClearMs != 74 || len(gotState.State.Slots) != 2 {
		t.Fatalf("state decode failed: %+v err=%v", gotState, err)
	}
	gotDiag, err := msgReader.ReadMessage()
	if err != nil || gotDiag.Diag == nil || gotDiag.Diag.Event != "mayhem_augment_round_observed" {
		t.Fatalf("diag decode failed: %+v err=%v", gotDiag, err)
	}
	gotMetrics, err := msgReader.ReadMessage()
	if err != nil || gotMetrics.Metrics == nil || gotMetrics.Metrics.WorkingSetMB != 22.4 || gotMetrics.Metrics.Hits.Icon != 14 {
		t.Fatalf("metrics decode failed: %+v err=%v", gotMetrics, err)
	}
	gotTC, err := msgReader.ReadMessage()
	if err != nil || gotTC.TitleCache == nil || gotTC.TitleCache.Replace || len(gotTC.TitleCache.Entries) != 1 || gotTC.TitleCache.Entries[0].AugmentID != 1038 {
		t.Fatalf("title_cache decode failed: %+v err=%v", gotTC, err)
	}

	// 2b. 验证 EncodeMayhemTitleCacheEvents 空列表、全量替换与超 256 KiB 自动分片。
	if emptyInc, err := EncodeMayhemTitleCacheEvents(nil, false); err != nil || len(emptyInc) != 0 {
		t.Fatalf("expected nil lines for empty incremental title_cache, got len=%d err=%v", len(emptyInc), err)
	}
	clearLines, err := EncodeMayhemTitleCacheEvents(nil, true)
	if err != nil || len(clearLines) != 1 {
		t.Fatalf("expected 1 line for replace-clear title_cache, got len=%d err=%v", len(clearLines), err)
	}
	if clearMsg, err := DecodeMayhemRecognizerMessage(clearLines[0]); err != nil || clearMsg.TitleCache == nil || !clearMsg.TitleCache.Replace || len(clearMsg.TitleCache.Entries) != 0 {
		t.Fatalf("decode replace-clear title_cache failed: %+v err=%v", clearMsg, err)
	}
	bigCacheEntries := make([]MayhemTitleCacheEntry, 2600)
	for i := range bigCacheEntries {
		fp := MayhemTitleFingerprint{
			Bits:    [4]uint64{uint64(i + 1), uint64(i*7 + 3), 0xabcdef0123456789, uint64(i ^ 0x5555)},
			AspectQ: 40 + (i % 5),
			Valid:   true,
		}
		bigCacheEntries[i] = MayhemTitleCacheEntry{
			Fingerprint: fp.Hex(),
			AspectQ:     fp.AspectQ,
			AugmentID:   int64(1000 + i),
			Rarity:      MayhemRarityPrismatic,
		}
	}
	tcChunks, err := EncodeMayhemTitleCacheEvents(bigCacheEntries, true)
	if err != nil || len(tcChunks) < 2 {
		t.Fatalf("expected multi-chunk title_cache for 2600 entries, got chunks=%d err=%v", len(tcChunks), err)
	}
	tcTotal := 0
	for i, ch := range tcChunks {
		if len(ch) > MayhemRecognizerMaxLineBytes {
			t.Fatalf("title_cache chunk[%d] size %d > 256 KiB", i, len(ch))
		}
		m, err := DecodeMayhemRecognizerMessage(ch)
		if err != nil || m.TitleCache == nil {
			t.Fatalf("title_cache chunk[%d] decode error: %v", i, err)
		}
		if (i == 0 && !m.TitleCache.Replace) || (i > 0 && m.TitleCache.Replace) {
			t.Fatalf("title_cache chunk[%d] Replace=%v unexpected", i, m.TitleCache.Replace)
		}
		tcTotal += len(m.TitleCache.Entries)
	}
	if tcTotal != len(bigCacheEntries) {
		t.Fatalf("title_cache chunked total=%d want=%d", tcTotal, len(bigCacheEntries))
	}
	// 非法指纹编码与超大单条直接编码均应报错。
	if _, err := EncodeMayhemTitleCacheEvents([]MayhemTitleCacheEntry{{Fingerprint: "not-hex", AspectQ: 40, AugmentID: 1038}}, false); !errors.Is(err, ErrMayhemRecognizerInvalidMessage) {
		t.Fatalf("expected invalid title_cache encode error, got %v", err)
	}
	if _, err := EncodeMayhemRecognizerLine(MayhemRecognizerTitleCacheEvent{Type: MayhemMsgTitleCache, Entries: bigCacheEntries}); !errors.Is(err, ErrMayhemRecognizerLineTooLong) {
		t.Fatalf("expected ErrMayhemRecognizerLineTooLong for unchunked 2600 title_cache entries, got %v", err)
	}

	// 3. 验证单行 > 256 KiB 拒绝，且流式读取器能跳过超长行继续解析后续合法行。
	oversized := MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: strings.Repeat("x", MayhemRecognizerMaxLineBytes)}
	if _, err := EncodeMayhemRecognizerLine(oversized); !errors.Is(err, ErrMayhemRecognizerLineTooLong) {
		t.Fatalf("expected ErrMayhemRecognizerLineTooLong on encode, got %v", err)
	}
	var mixed bytes.Buffer
	mixed.WriteString(`{"cmd":"stop","reason":"` + strings.Repeat("z", MayhemRecognizerMaxLineBytes+512) + "\"}\n")
	mixed.WriteString(`{"cmd":"stop","reason":"after-oversize"}` + "\n")
	mr := NewMayhemRecognizerLineReader(&mixed)
	if _, err := mr.ReadCommand(); !errors.Is(err, ErrMayhemRecognizerLineTooLong) {
		t.Fatalf("expected ErrMayhemRecognizerLineTooLong on read, got %v", err)
	}
	recovered, err := mr.ReadCommand()
	if err != nil || recovered.Reason != "after-oversize" {
		t.Fatalf("expected reader recovery after oversized line, got %+v err=%v", recovered, err)
	}

	// 4. 验证诊断消息禁止含敏感标识字段（puuid/account_id 等）。
	badDiag, _ := json.Marshal(MayhemRecognizerDiagEvent{
		Type:    MayhemMsgDiag,
		Event:   "mayhem_augment_round_observed",
		Payload: map[string]any{"puuid": "secret-id"},
	})
	if _, err := DecodeMayhemRecognizerMessage(badDiag); !errors.Is(err, ErrMayhemRecognizerInvalidMessage) {
		t.Fatalf("expected forbidden diag key rejection, got %v", err)
	}

	// 5. 验证超大规模词典（900 条带图标向量）自动分片，每行严格 ≤ 256 KiB。
	bigCatalog := make([]MayhemCatalogEntry, 900)
	dummyVec := bytes.Repeat([]byte{42}, mayhemIconVecLen)
	for i := range bigCatalog {
		bigCatalog[i] = MayhemCatalogEntry{ID: int64(3000 + i), Name: "测试海克斯名称", Rarity: MayhemRarityGold, IconVec: dummyVec}
	}
	chunks, err := EncodeMayhemInitCatalogCommands(bigCatalog, nil)
	if err != nil || len(chunks) < 2 {
		t.Fatalf("expected multi-chunk init_catalog for 900 entries, got chunks=%d err=%v", len(chunks), err)
	}
	totalEntries := 0
	for i, ch := range chunks {
		if len(ch) > MayhemRecognizerMaxLineBytes {
			t.Fatalf("chunk[%d] size %d > 256 KiB", i, len(ch))
		}
		c, err := DecodeMayhemRecognizerCommand(ch)
		if err != nil {
			t.Fatalf("chunk[%d] decode error: %v", i, err)
		}
		if (i == 0 && !c.Replace) || (i > 0 && c.Replace) {
			t.Fatalf("chunk[%d] Replace=%v unexpected", i, c.Replace)
		}
		totalEntries += len(c.Catalog)
	}
	if totalEntries != len(bigCatalog) {
		t.Fatalf("chunked total entries=%d want=%d", totalEntries, len(bigCatalog))
	}

	// 6. 非法命令/消息错误路径覆盖（含 T10-1 title_cache 校验与 T10-7 数组递归敏感键检查）。
	for _, badCmd := range []string{
		"",
		"{bad-json",
		`{"cmd":"unknown_cmd"}`,
		`{"cmd":"settings"}`,
		`{"cmd":"start","seq":-1}`,
		`{"cmd":"game_tick","gameTimeSec":-2}`,
		`{"cmd":"init_catalog","catalog":[{"id":0,"name":"x"}]}`,
		`{"cmd":"init_catalog","catalog":[{"id":1,"name":"x","iconVec":"AQID"}]}`,
		`{"cmd":"init_catalog","titleCache":[{"fp":"short","aspectQ":40,"augmentId":1038}]}`,
		`{"cmd":"init_catalog","titleCache":[{"fp":"` + validFP + `","aspectQ":40,"augmentId":0}]}`,
	} {
		if _, err := DecodeMayhemRecognizerCommand([]byte(badCmd)); err == nil {
			t.Fatalf("expected invalid command error for %q", badCmd)
		}
	}
	for _, badMsg := range []string{
		"",
		"{bad-json",
		`{"type":"unknown"}`,
		`{"type":"diag","event":""}`,
		`{"type":"diag","event":"ok","payload":{"nested":{"account_id":"123"}}}`,
		`{"type":"diag","event":"ok","payload":{"slots":[{"slot":0,"riot_id":"player#1234"}]}}`,
		`{"type":"diag","event":"ok","payload":{"slots":[{"slot":0,"summonerName":"alice"}]}}`,
		`{"type":"diag","event":"ok","payload":{"slots":[{"slot":0,"game_name":"alice","tagLine":"KR1"}]}}`,
		`{"type":"diag","event":"ok","payload":{"groups":[[{"token":"x-secret"}]]}}`,
		`{"type":"diag","event":"ok","payload":{"slots":[{"password":"pw"}]}}`,
		`{"type":"title_cache","entries":[]}`,
		`{"type":"title_cache","entries":[{"fp":"badhex","aspectQ":40,"augmentId":1038}]}`,
		`{"type":"title_cache","entries":[{"fp":"` + validFP + `","aspectQ":-1,"augmentId":1038}]}`,
		`{"type":"title_cache","entries":[{"fp":"` + validFP + `","aspectQ":40,"augmentId":0}]}`,
	} {
		if _, err := DecodeMayhemRecognizerMessage([]byte(badMsg)); err == nil {
			t.Fatalf("expected invalid message error for %q", badMsg)
		}
	}
}

// newDeterministicRecognizerClock 返回每次调用递增 step 的线程安全单调时钟，
// 用于离线帧时序测试消除宿主机 CPU 抢占带来的墙钟抖动，同时真实累加模拟帧耗时。
func newDeterministicRecognizerClock(start time.Time, step time.Duration) func() time.Time {
	var mu sync.Mutex
	cur := start
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := cur
		cur = cur.Add(step)
		return now
	}
}

func TestR325RecognizerStateMachineCommandsAndSelfProtection(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "deadbeef12345678",
		ChampionID: 145,
		Settings:   &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
	})

	panelView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	emptyView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, true, false)

	// 1. gameTimeSec < 1.0 时（开局过场动画）抑制门禁。
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 0.4, Level: 3, GameMode: "KIWI"})
	step0 := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if len(step0.StateEvents) != 0 || eng.Phase() != MayhemPhaseIdle {
		t.Fatalf("expected gameTimeSec<1.0 to suppress gate, phase=%v", eng.Phase())
	}
	if eng.SuggestedPollInterval() != 300*time.Millisecond {
		t.Fatalf("expected idle poll interval 300ms, got %v", eng.SuggestedPollInterval())
	}

	// 2. gameTimeSec >= 1.0 后连续 2 帧进入第 1 轮选卡态。
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 9.5, Level: 3, GameMode: "KIWI"})
	eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(300 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseAppearing || eng.SuggestedPollInterval() != 80*time.Millisecond {
		t.Fatalf("expected appearing phase + 80ms poll, got phase=%v poll=%v", eng.Phase(), eng.SuggestedPollInterval())
	}
	stepAppear := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(380 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseActive || len(stepAppear.StateEvents) != 1 || stepAppear.StateEvents[0].Round != 1 || !stepAppear.StateEvents[0].Visible {
		t.Fatalf("expected round 1 appear state, phase=%v events=%+v", eng.Phase(), stepAppear.StateEvents)
	}

	// 3. 连续 2 帧消失 -> 挂起当前第 1 轮（不自增）；同一组卡再次展开 -> 保持第 1 轮；换不同卡组后才进入第 2 轮。
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(460 * time.Millisecond)})
	stepDisappear := eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(540 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseIdle || eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(stepDisappear.StateEvents) != 1 || stepDisappear.StateEvents[0].Visible {
		t.Fatalf("expected suspended disappear with completedRounds=0 round=1, phase=%v completed=%d current=%d events=%+v",
			eng.Phase(), eng.CompletedRounds(), eng.CurrentRound(), stepDisappear.StateEvents)
	}

	// 同组卡再次出现（收起再展开）：轮次保持 1，绝不递增（CaptureMs:-1 避免改变后续第 5 步原有 P50 样本数）。
	eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1200 * time.Millisecond), CaptureMs: -1})
	stepResume := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1280 * time.Millisecond), CaptureMs: -1})
	if eng.Phase() != MayhemPhaseActive || eng.CompletedRounds() != 0 || len(stepResume.StateEvents) != 1 || stepResume.StateEvents[0].Round != 1 {
		t.Fatalf("expected same-card resume to stay on round 1, phase=%v completed=%d events=%+v",
			eng.Phase(), eng.CompletedRounds(), stepResume.StateEvents)
	}

	// 选完关闭后出现不同三张卡（变更三槽图标与稀有度）：推进到第 2 轮。
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1500 * time.Millisecond), CaptureMs: -1})
	eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1580 * time.Millisecond), CaptureMs: -1})
	panelView2 := buildSyntheticPanelFrame(rect, 3, MayhemRaritySilver, false, false, false)
	layRound2, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	pix2 := make([]byte, len(panelView2.Pix))
	copy(pix2, panelView2.Pix)
	for sIdx := 0; sIdx < 3; sIdx++ {
		ir := layRound2.Slots[sIdx].IconRect
		midX := (ir.Min.X + ir.Max.X) / 2
		midY := (ir.Min.Y + ir.Max.Y) / 2
		for y := ir.Min.Y + 2; y < ir.Max.Y-2; y++ {
			for x := ir.Min.X + 2; x < ir.Max.X-2; x++ {
				off := (y-panelView2.Bounds.Min.Y)*panelView2.Stride + (x-panelView2.Bounds.Min.X)*4
				// 低频反相四象限图标，与第 1 轮居中单色方框形成大帧差且满足门禁方差。
				if (x < midX) != (y < midY) {
					pix2[off+0] = 240
					pix2[off+1] = 225
					pix2[off+2] = 190
				} else {
					pix2[off+0] = 12
					pix2[off+1] = 18
					pix2[off+2] = 24
				}
				pix2[off+3] = 255
			}
		}
	}
	panelView2 = MayhemPixelView{Pix: pix2, Stride: panelView2.Stride, Format: panelView2.Format, Bounds: panelView2.Bounds}

	eng.ProcessFrame(MayhemFrameInput{View: panelView2, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(2000 * time.Millisecond)})
	stepR2 := eng.ProcessFrame(MayhemFrameInput{View: panelView2, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(2080 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseActive || eng.CompletedRounds() != 1 || len(stepR2.StateEvents) != 1 || stepR2.StateEvents[0].Round != 2 {
		t.Fatalf("expected round 2 appear after distinct cards, phase=%v completed=%d events=%+v",
			eng.Phase(), eng.CompletedRounds(), stepR2.StateEvents)
	}

	// 4. 关闭设置开关 augmentCards=false -> 立即发出 disappear 隐藏叠加窗。
	offEvents := eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdSettings,
		Settings: &MayhemRecognizerSettings{AugmentCards: false},
	})
	if len(offEvents) != 1 || offEvents[0].Visible || offEvents[0].Trigger != MayhemTriggerDisappear || eng.Phase() != MayhemPhaseIdle {
		t.Fatalf("expected immediate disappear on augmentCards=false, events=%+v phase=%v", offEvents, eng.Phase())
	}

	// 5. 连续黑屏触发自我保护降频与 metrics 上报。
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdSettings,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	blackView := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 640, 360)), image.Point{})
	for i := 0; i < 10; i++ {
		eng.ProcessFrame(MayhemFrameInput{
			View:      blackView,
			GameRect:  MayhemRecognizerRect{W: 640, H: 360},
			DPIScale:  1.0,
			Timestamp: t0.Add(time.Duration(3000+i*100) * time.Millisecond),
			CaptureMs: 1.2,
		})
	}
	if eng.SuggestedPollInterval() != time.Second {
		t.Fatalf("expected 1s throttled interval after 10 black frames, got %v", eng.SuggestedPollInterval())
	}
	metrics := eng.FlushMetrics(60000, 0.25, 19.8)
	if metrics.Type != MayhemMsgMetrics || metrics.BlackFrames != 10 || metrics.ThrottledCount != 1 || metrics.CaptureP50Ms < 1.0 {
		t.Fatalf("unexpected metrics payload: %+v", metrics)
	}

	// 6. 并发多槽刷新边界：同一帧中槽 2 刚停稳出新、槽 0 刚触发刷新清旧，状态与 diag 均不丢失。
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "reset"})
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      2,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	// 复用 buildSyntheticPanelFrame 制作 3 帧：稳态 -> 槽2突变 -> 槽2回稳第1帧 -> 槽2回稳第2帧同时槽0突变
	baseImg := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	tintSlotIcon := func(src MayhemPixelView, slotIdx int, c color.NRGBA) MayhemPixelView {
		pixCopy := make([]byte, len(src.Pix))
		copy(pixCopy, src.Pix)
		ir := lay3.Slots[slotIdx].IconRect
		for y := ir.Min.Y + 4; y < ir.Max.Y-4; y++ {
			for x := ir.Min.X + 4; x < ir.Max.X-4; x++ {
				off := (y-src.Bounds.Min.Y)*src.Stride + (x-src.Bounds.Min.X)*4
				pixCopy[off+0] = c.R
				pixCopy[off+1] = c.G
				pixCopy[off+2] = c.B
				pixCopy[off+3] = 255
			}
		}
		return MayhemPixelView{Pix: pixCopy, Stride: src.Stride, Format: src.Format, Bounds: src.Bounds}
	}
	slot2Smoke := tintSlotIcon(baseImg, 2, color.NRGBA{R: 250, G: 205, B: 60, A: 255})
	slot2New := tintSlotIcon(baseImg, 2, color.NRGBA{R: 90, G: 190, B: 230, A: 255})
	slot2NewAndSlot0Smoke := tintSlotIcon(slot2New, 0, color.NRGBA{R: 250, G: 205, B: 60, A: 255})

	eng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	eng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: slot2Smoke, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: slot2New, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: slot2New, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
	concOut := eng.ProcessFrame(MayhemFrameInput{View: slot2NewAndSlot0Smoke, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
	if len(concOut.StateEvents) != 1 || len(concOut.DiagEvents) != 1 {
		t.Fatalf("expected simultaneous reroll ready + clear to emit state and diag, got states=%d diags=%d", len(concOut.StateEvents), len(concOut.DiagEvents))
	}
	ev := concOut.StateEvents[0]
	if ev.Slots[0].Status != MayhemSlotStatusLoading || ev.Slots[2].Status == MayhemSlotStatusLoading {
		t.Fatalf("unexpected simultaneous slot states: %+v", ev.Slots)
	}
	if ev.ClearMs < 80 || ev.ClearMs > 100 {
		t.Fatalf("expected measured clearMs in [80,100], got %d", ev.ClearMs)
	}
}

func TestR325RecognizerClearMsMeasured(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	engCfg := DefaultMayhemEngineConfig()
	// 每次时钟读取步进 2ms，稳定验证「帧采样间隔 + 本帧处理耗时」累加且不受宿主机墙钟抖动影响。
	engCfg.Now = newDeterministicRecognizerClock(t0, 2*time.Millisecond)
	eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      1,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})

	baseImg := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	tintSlot := func(src MayhemPixelView, slotIdx int, c color.NRGBA) MayhemPixelView {
		pixCopy := make([]byte, len(src.Pix))
		copy(pixCopy, src.Pix)
		ir := lay3.Slots[slotIdx].IconRect
		for y := ir.Min.Y + 4; y < ir.Max.Y-4; y++ {
			for x := ir.Min.X + 4; x < ir.Max.X-4; x++ {
				off := (y-src.Bounds.Min.Y)*src.Stride + (x-src.Bounds.Min.X)*4
				pixCopy[off+0] = c.R
				pixCopy[off+1] = c.G
				pixCopy[off+2] = c.B
				pixCopy[off+3] = 255
			}
		}
		return MayhemPixelView{Pix: pixCopy, Stride: src.Stride, Format: src.Format, Bounds: src.Bounds}
	}
	smoke0 := tintSlot(baseImg, 0, color.NRGBA{R: 250, G: 205, B: 60, A: 255})
	smoke1 := tintSlot(smoke0, 1, color.NRGBA{R: 250, G: 205, B: 60, A: 255})

	eng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	eng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})

	// 1. 正常 75ms 采样间隔 + 2ms 处理耗时 -> clearMs 确定为 77ms（严格落在 [75, 100] 且大于纯采样间隔）。
	outFast := eng.ProcessFrame(MayhemFrameInput{View: smoke0, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(155 * time.Millisecond)})
	if len(outFast.StateEvents) != 1 || outFast.StateEvents[0].ClearMs <= 75 || outFast.StateEvents[0].ClearMs > 100 {
		t.Fatalf("expected measured clearMs in (75,100], got events=%+v", outFast.StateEvents)
	}

	// 2. 模拟采样卡顿 150ms 后另一槽触发清旧 -> 必须如实报告 clearMs >= 150，能够抓出 R1 超标。
	outSlow := eng.ProcessFrame(MayhemFrameInput{View: smoke1, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(305 * time.Millisecond)})
	if len(outSlow.StateEvents) != 1 || outSlow.StateEvents[0].ClearMs < 150 {
		t.Fatalf("expected stalled 150ms interval to report clearMs >= 150, got events=%+v", outSlow.StateEvents)
	}

	// 3. 反向校验：即使采样间隔为 80ms，若单帧处理耗时达 25ms，clearMs 仍须如实累加报告为 105ms (>100ms)。
	slowProcCfg := DefaultMayhemEngineConfig()
	slowProcCfg.Now = newDeterministicRecognizerClock(t0, 25*time.Millisecond)
	slowEng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &slowProcCfg)
	slowEng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      1,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	slowEng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	slowEng.ProcessFrame(MayhemFrameInput{View: baseImg, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
	outSlowProc := slowEng.ProcessFrame(MayhemFrameInput{View: smoke0, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
	if len(outSlowProc.StateEvents) != 1 || outSlowProc.StateEvents[0].ClearMs != 105 {
		t.Fatalf("expected 80ms interval + 25ms frame processing to report clearMs=105, got events=%+v", outSlowProc.StateEvents)
	}
}

func TestR325RecognizerInitCatalogChunkedReplaceClearsTitleCache(t *testing.T) {
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	matcher := NewMayhemCatalogMatcher(nil, nil)
	eng := NewMayhemRecognizerEngine(matcher, cache, nil, nil, nil, nil)

	oldFP := MayhemTitleFingerprint{Bits: [4]uint64{0x1111, 0x2222, 0x3333, 0x4444}, AspectQ: 41, Valid: true}
	newFP := MayhemTitleFingerprint{Bits: [4]uint64{0xaaaa, 0xbbbb, 0xcccc, 0xdddd}, AspectQ: 42, Valid: true}
	cache.Put(oldFP, 1038, MayhemRarityGold)
	if cache.Len() != 1 {
		t.Fatalf("expected seeded cache len=1, got %d", cache.Len())
	}

	// 构造 900 条词典强制触发 init_catalog 多片发送（首片 Replace=true 且 TitleCache 为空，尾片 Replace=false 携带 newFP）。
	bigCatalog := make([]MayhemCatalogEntry, 900)
	dummyVec := bytes.Repeat([]byte{37}, mayhemIconVecLen)
	for i := range bigCatalog {
		bigCatalog[i] = MayhemCatalogEntry{ID: int64(5000 + i), Name: "分片热重载海克斯", Rarity: MayhemRarityGold, IconVec: dummyVec}
	}
	newEntries := []MayhemTitleCacheEntry{
		{Fingerprint: newFP.Hex(), AspectQ: newFP.AspectQ, AugmentID: 2091, Rarity: MayhemRarityGold},
	}
	chunks, err := EncodeMayhemInitCatalogCommands(bigCatalog, newEntries)
	if err != nil || len(chunks) < 3 {
		t.Fatalf("expected >=3 init_catalog chunks, got %d err=%v", len(chunks), err)
	}
	firstCmd, err := DecodeMayhemRecognizerCommand(chunks[0])
	if err != nil || !firstCmd.Replace || len(firstCmd.TitleCache) != 0 {
		t.Fatalf("expected first chunk Replace=true with empty TitleCache, got %+v err=%v", firstCmd, err)
	}
	for _, ch := range chunks {
		cmd, err := DecodeMayhemRecognizerCommand(ch)
		if err != nil {
			t.Fatalf("decode chunk failed: %v", err)
		}
		eng.HandleCommand(cmd)
	}

	if cache.Len() != 1 {
		t.Fatalf("expected stale cache cleared and only 1 new entry kept, got len=%d", cache.Len())
	}
	if _, _, ok := cache.Lookup(oldFP, MayhemRarityGold, nil, 34, 4); ok {
		t.Fatal("stale title cache entry survived chunked Replace=true reload")
	}
	if id, _, ok := cache.Lookup(newFP, MayhemRarityGold, nil, 34, 4); !ok || id != 2091 {
		t.Fatalf("expected new title cache entry 2091 after chunked reload, got id=%d ok=%v", id, ok)
	}

	// 再次分片热重载且新 TitleCache 为空，应彻底清空旧缓存。
	emptyChunks, err := EncodeMayhemInitCatalogCommands(bigCatalog, nil)
	if err != nil || len(emptyChunks) < 2 {
		t.Fatalf("expected >=2 chunks for empty title cache reload, got %d err=%v", len(emptyChunks), err)
	}
	for _, ch := range emptyChunks {
		cmd, err := DecodeMayhemRecognizerCommand(ch)
		if err != nil {
			t.Fatalf("decode empty reload chunk failed: %v", err)
		}
		eng.HandleCommand(cmd)
	}
	if cache.Len() != 0 {
		t.Fatalf("expected empty title cache after chunked Replace=true with nil cache, got len=%d", cache.Len())
	}
}

func TestR325RecognizerActiveBlackFramesEmitDisappear(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, nil)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      1,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	panelView := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	blackView := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 640, 360)), image.Point{})
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// 1. Appearing 阶段遇黑屏应立即重置回 Idle，不跨黑屏误拼连续帧。
	eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	if eng.Phase() != MayhemPhaseAppearing {
		t.Fatalf("expected appearing phase, got %v", eng.Phase())
	}
	eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseIdle {
		t.Fatalf("expected black frame during appearing to reset to idle, got %v", eng.Phase())
	}

	// 2. Active 阶段连续黑屏：第 1 帧抗抖动不隐藏，第 2 帧（DisappearConfirmFrames）立刻发射 disappear 并退回 Idle。
	eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(200 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(280 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseActive {
		t.Fatalf("expected active phase, got %v", eng.Phase())
	}
	blk1 := eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(360 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseActive || len(blk1.StateEvents) != 0 {
		t.Fatalf("single black frame should not immediately disappear: phase=%v events=%+v", eng.Phase(), blk1.StateEvents)
	}
	blk2 := eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(440 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseIdle || len(blk2.StateEvents) != 1 || blk2.StateEvents[0].Visible || blk2.StateEvents[0].Trigger != MayhemTriggerDisappear {
		t.Fatalf("expected disappear after 2 consecutive black frames in active: phase=%v events=%+v", eng.Phase(), blk2.StateEvents)
	}
	if eng.CompletedRounds() != 0 {
		t.Fatalf("black-frame forced hide must not inflate completedRounds, got %d", eng.CompletedRounds())
	}

	// 3. 继续连续黑屏至 10 帧，自我保护 1s 降频依然正常生效。
	for i := 2; i < 10; i++ {
		eng.ProcessFrame(MayhemFrameInput{
			View:      blackView,
			GameRect:  MayhemRecognizerRect{W: 640, H: 360},
			DPIScale:  1.0,
			Timestamp: t0.Add(time.Duration(440+(i-1)*80) * time.Millisecond),
		})
	}
	if eng.SuggestedPollInterval() != time.Second {
		t.Fatalf("expected 1s poll interval after 10 continuous black frames, got %v", eng.SuggestedPollInterval())
	}
	metrics := eng.FlushMetrics(60000, 0.1, 20.0)
	if metrics.ThrottledCount != 1 {
		t.Fatalf("expected throttledCount=1 after 10 continuous black frames, got %+v", metrics)
	}
}

func TestR325RecognizerActiveCardCountJumpResetsTrackers(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, nil)
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      1,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	panel3 := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	panel4 := buildSyntheticPanelFrame(rect, 4, MayhemRarityGold, false, false, false)
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	eng.ProcessFrame(MayhemFrameInput{View: panel3, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	step3 := eng.ProcessFrame(MayhemFrameInput{View: panel3, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
	if len(step3.StateEvents) != 1 || step3.StateEvents[0].CardCount != 3 || len(step3.DiagEvents) != 1 {
		t.Fatalf("expected 3-card active state and diag, got states=%+v diags=%+v", step3.StateEvents, step3.DiagEvents)
	}

	// 活跃期槽数从 3 跳变到 4（此前 appearEmitted=true）：
	// 必须先补发 disappear（Visible:false）通知下游收起旧卡组，再清理旧 3 槽追踪快照与 roundObserved，干净重入 4 槽并重新上报 diag。
	step4 := eng.ProcessFrame(MayhemFrameInput{View: panel4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
	if eng.Phase() != MayhemPhaseActive || len(step4.StateEvents) != 2 {
		t.Fatalf("expected disappear + clean 4-card re-entry, phase=%v states=%+v", eng.Phase(), step4.StateEvents)
	}
	if step4.StateEvents[0].Visible || step4.StateEvents[0].Trigger != MayhemTriggerDisappear || step4.StateEvents[0].CardCount != 0 {
		t.Fatalf("expected first event to be disappear on active cardCount jump, got %+v", step4.StateEvents[0])
	}
	if !step4.StateEvents[1].Visible || step4.StateEvents[1].Trigger != MayhemTriggerAppear || step4.StateEvents[1].CardCount != 4 || step4.StateEvents[1].Round != 2 {
		t.Fatalf("expected second event to be 4-card appear round 2, got %+v", step4.StateEvents[1])
	}
	for _, sl := range step4.StateEvents[1].Slots {
		if sl.Status == MayhemSlotStatusLoading {
			t.Fatalf("stale 3-card snapshot polluted 4-card re-entry (slot %d stuck in loading): %+v", sl.Slot, step4.StateEvents[1].Slots)
		}
	}
	if len(step4.DiagEvents) != 1 {
		t.Fatalf("expected fresh diag event after cardCount jump (roundObserved reset), got %d", len(step4.DiagEvents))
	}
}

type concurrentSafeFakeOCR struct {
	calls atomic.Int64
}

func (o *concurrentSafeFakeOCR) Available() bool { return true }

func (o *concurrentSafeFakeOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	o.calls.Add(1)
	return MayhemOCRResult{Text: "有始有终", Confidence: 0.95}, nil
}

func TestR325RecognizerConcurrentAccessRaceSafe(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1280, H: 800}
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	cache := NewMayhemTitleCache(64)
	ocr := &concurrentSafeFakeOCR{}
	eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, nil)

	panel3 := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, false, false)
	panel4 := buildSyntheticPanelFrame(rect, 4, MayhemRaritySilver, false, false, false)
	empty := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, true, false)
	black := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 640, 360)), image.Point{})
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	sampleVec, _ := ExtractMayhemIconVector(panel3, lay3.Slots[0].IconRect)
	sampleFP := MayhemTitleFingerprint{Bits: [4]uint64{0x1234, 0x5678, 0x9abc, 0xdef0}, AspectQ: 41, Valid: true}

	var wg sync.WaitGroup
	const loops = 60

	// 1. 模拟 stdin 命令协程：并发下发 start / init_catalog / game_tick / settings。
	wg.Add(1)
	go func() {
		defer wg.Done()
		subset := catalog
		if len(subset) > 20 {
			subset = catalog[:20]
		}
		for i := 0; i < loops; i++ {
			eng.HandleCommand(MayhemRecognizerCommand{
				Cmd:        MayhemCmdInitCatalog,
				Replace:    i%5 == 0,
				Catalog:    subset,
				TitleCache: []MayhemTitleCacheEntry{{Fingerprint: sampleFP.Hex(), AspectQ: sampleFP.AspectQ, AugmentID: 1038, Rarity: MayhemRarityGold}},
			})
			eng.HandleCommand(MayhemRecognizerCommand{
				Cmd:         MayhemCmdGameTick,
				GameTimeSec: float64(5 + i),
				Level:       3,
				GameMode:    "KIWI",
			})
			eng.HandleCommand(MayhemRecognizerCommand{
				Cmd:      MayhemCmdSettings,
				Settings: &MayhemRecognizerSettings{AugmentCards: i%7 != 0, RecommendBadge: true, StyleFitHint: true},
			})
		}
	}()

	// 2. 模拟截屏定时协程：高频并发调用 ProcessFrame 与状态只读方法。
	wg.Add(1)
	go func() {
		defer wg.Done()
		frames := []MayhemPixelView{panel3, panel3, panel4, empty, black}
		t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		for i := 0; i < loops; i++ {
			view := frames[i%len(frames)]
			r := rect
			if view.Bounds.Dx() == 640 {
				r = MayhemRecognizerRect{W: 640, H: 360}
			}
			_ = eng.ProcessFrame(MayhemFrameInput{
				View:      view,
				GameRect:  r,
				DPIScale:  1.0,
				Timestamp: t0.Add(time.Duration(i*80) * time.Millisecond),
				CaptureMs: 1.0,
			})
			_ = eng.Phase()
			_ = eng.CurrentRound()
			_ = eng.CompletedRounds()
			_ = eng.SuggestedPollInterval()
		}
	}()

	// 3. 模拟指标上报协程：并发调用 FlushMetrics。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < loops; i++ {
			ev := eng.FlushMetrics(60000, 0.2, 21.5)
			if ev.Type != MayhemMsgMetrics {
				t.Errorf("unexpected metrics type %q", ev.Type)
			}
		}
	}()

	// 4. 并发直接访问 MayhemCatalogMatcher 与 MayhemTitleCache，证明底层组件自身亦无数据竞争。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < loops; i++ {
			_ = matcher.TemplateCount()
			_ = matcher.CatalogSize()
			_, _ = matcher.LookupName(1038)
			_ = matcher.MatchIcon(sampleVec, MayhemRarityGold)
			_, _, _ = matcher.MatchOCRText("有始有终", MayhemRarityGold, nil)
			_ = matcher.RecognizeSlot(panel3, lay3.Slots[0], MayhemRarityGold, false, cache, ocr)
			cache.Put(sampleFP, 1038, MayhemRarityGold)
			_, _, _ = cache.Lookup(sampleFP, MayhemRarityGold, nil, 34, 4)
			_ = cache.ExportEntries()
		}
	}()

	wg.Wait()
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
