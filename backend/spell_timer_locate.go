package main

// 敌方召唤师技能计时：Tab 面板定位（纯函数，不含任何 Win32 调用）。
//
// 单位 u：客户区高 1440 时的 1 像素；实际像素 = u * s，s 初值 = 客户区高 / 1440。
// 「看缺口判断面板是否打开」的思路来自 Farmy（https://github.com/JamyH/farmy，MIT，Copyright (c) 2026 Jamy Haas）；
// 缺口模板、亚像素匹配、图标自校准和头像认行是重新写的，没有沿用它的颜色采样查找。

import (
	"image"
	"math"
	"sort"
)

// 单位: 客户区高 1440 时的像素
const (
	spellTimerRefH                                                                 = 1440.0
	spellTimerLineY                                                                = 406.4 // 金线上沿默认 y
	spellTimerNotchDX                                                              = 0.7   // 面板中线 = 缺口匹配中心 + 0.7
	spellTimerNotchHalfW, spellTimerNotchTop, spellTimerNotchBottom                = 37.0, -4.0, 19.0
	spellTimerIconSize, spellTimerIconRightX, spellTimerIconLeftX                  = 33.6, 12.0, -707.2
	spellTimerRowPitch, spellTimerIconTopY, spellTimerIconLowY                     = 100.8, 24.0, 60.0
	spellTimerFaceRightX, spellTimerFaceLeftX, spellTimerFaceY, spellTimerFaceSize = 124.8, -594.4, 55.2, 59.2
	spellTimerNotchMin, spellTimerIconMin, spellTimerFaceMin, spellTimerFaceLead   = 0.80, 0.75, 0.80, 0.15

	// P1 敌方大招圆点几何（面板单位，与 spellTimerIconXY 同坐标系，行距 100.8）
	spellTimerUltDotRightX = 100.0
	spellTimerUltDotLeftX  = -619.2 // 100.0 - 719.2
	spellTimerUltDotY      = 83.0
	spellTimerUltDotOuterR = 14.0
	spellTimerUltDotHitR   = 16.0 // 放宽到 16，最左 84 > 任务图标右边缘 81，天然互斥

	// P2 上路任务图标几何与识别阈值（面板单位；阈值集中定义为常量）
	spellTimerQuestRightX         = 52.2
	spellTimerQuestLeftX          = -667.0 // 52.2 - 719.2
	spellTimerQuestY              = 63.2
	spellTimerQuestSize           = 28.8
	spellTimerQuestHitPad         = 1.5  // 放宽 1.5u：右方 [50.7, 82.5]，与召唤师技能(<=47.6)和大招圆点(>=84)严格互斥
	spellTimerQuestTeleportNCCMin = 0.50 // 与客户端传送图标灰度归一化互相关阈值
	spellTimerQuestLitChromaRatio = 0.40 // 任务图标平均彩度 / (同行两召唤师技能平均彩度均值) 阈值
)

// spellTimerHitKind 标识 Tab 面板上的点击命中目标类型。
type spellTimerHitKind uint8

const (
	spellTimerHitNone spellTimerHitKind = iota
	spellTimerHitSummoner
	spellTimerHitUltimate
	spellTimerHitQuest
)

type spellTimerPlane struct { // 单通道浮点图, 原点为截屏左上角(客户区坐标)
	x0, y0, w, h int
	p            []float32
}

func spellTimerRGB(im MayhemPixelView, x, y int) (float64, float64, float64) {
	r, g, b, _ := im.PixelRGB(x, y)
	return float64(r), float64(g), float64(b)
}
func newSpellTimerPlane(im MayhemPixelView, r image.Rectangle, f func(r, g, b float64) float64, div int) spellTimerPlane {
	r = r.Intersect(im.Bounds)
	pl := spellTimerPlane{r.Min.X, r.Min.Y, r.Dx() / div, r.Dy() / div, nil}
	if pl.w < 1 || pl.h < 1 {
		pl.w, pl.h = 0, 0
		return pl
	}
	pl.p = make([]float32, pl.w*pl.h)
	inv := 1.0 / float64(div*div)
	// 快速路径：像素完整落在 im.Pix 内时直接按步幅索引，减少全客户区降采样时的逐像素边界与函数开销。
	endOff := (r.Min.Y+pl.h*div-1-im.Bounds.Min.Y)*im.Stride + (r.Min.X+pl.w*div-1-im.Bounds.Min.X)*4 + 2
	if len(im.Pix) > 0 && im.Stride >= r.Dx()*4 && endOff >= 0 && endOff < len(im.Pix) {
		rOff, gOff, bOff := 0, 1, 2
		if im.Format == MayhemPixelBGRA {
			rOff, bOff = 2, 0
		}
		pix := im.Pix
		stride := im.Stride
		baseX := r.Min.X - im.Bounds.Min.X
		baseY := r.Min.Y - im.Bounds.Min.Y
		for y := 0; y < pl.h; y++ {
			yStart := baseY + y*div
			rowOut := y * pl.w
			for x := 0; x < pl.w; x++ {
				xStart := (baseX + x*div) * 4
				var s float64
				for yy := 0; yy < div; yy++ {
					rowOff := (yStart+yy)*stride + xStart
					for xx := 0; xx < div; xx++ {
						off := rowOff + xx*4
						s += f(float64(pix[off+rOff]), float64(pix[off+gOff]), float64(pix[off+bOff]))
					}
				}
				pl.p[rowOut+x] = float32(s * inv)
			}
		}
		return pl
	}
	for y := 0; y < pl.h; y++ {
		for x := 0; x < pl.w; x++ {
			var s float64
			for yy := 0; yy < div; yy++ {
				for xx := 0; xx < div; xx++ {
					a, b, c := spellTimerRGB(im, r.Min.X+x*div+xx, r.Min.Y+y*div+yy)
					s += f(a, b, c)
				}
			}
			pl.p[y*pl.w+x] = float32(s * inv)
		}
	}
	return pl
}

// newSpellTimerGoldPlane 为 spellTimerGold 通道提供无间接调用的整数累加快速降采样路径，结果与 newSpellTimerPlane(..., spellTimerGold, div) 数学等价。
func newSpellTimerGoldPlane(im MayhemPixelView, r image.Rectangle, div int) spellTimerPlane {
	r = r.Intersect(im.Bounds)
	pl := spellTimerPlane{r.Min.X, r.Min.Y, r.Dx() / div, r.Dy() / div, nil}
	if pl.w < 1 || pl.h < 1 {
		pl.w, pl.h = 0, 0
		return pl
	}
	endOff := (r.Min.Y+pl.h*div-1-im.Bounds.Min.Y)*im.Stride + (r.Min.X+pl.w*div-1-im.Bounds.Min.X)*4 + 2
	if len(im.Pix) == 0 || im.Stride < r.Dx()*4 || endOff < 0 || endOff >= len(im.Pix) {
		return newSpellTimerPlane(im, r, spellTimerGold, div)
	}
	pl.p = make([]float32, pl.w*pl.h)
	inv := float32(1.0 / float64(div*div))
	rOff, bOff := 0, 2
	if im.Format == MayhemPixelBGRA {
		rOff, bOff = 2, 0
	}
	pix := im.Pix
	stride := im.Stride
	baseX := r.Min.X - im.Bounds.Min.X
	baseY := r.Min.Y - im.Bounds.Min.Y
	for y := 0; y < pl.h; y++ {
		yStart := baseY + y*div
		rowOut := y * pl.w
		for x := 0; x < pl.w; x++ {
			xStart := (baseX + x*div) * 4
			sum := 0
			for yy := 0; yy < div; yy++ {
				rowOff := (yStart+yy)*stride + xStart
				for xx := 0; xx < div; xx++ {
					off := rowOff + xx*4
					rv := int(pix[off+rOff])
					bv := int(pix[off+bOff])
					if rv > bv {
						sum += rv - bv
					}
				}
			}
			pl.p[rowOut+x] = float32(sum) * inv
		}
	}
	return pl
}

func spellTimerGold(r, g, b float64) float64 { return math.Max(0, r-b) }
func spellTimerLuma(r, g, b float64) float64 { return .299*r + .587*g + .114*b }

func spellTimerNotchValue(u, v float64) float64 { // u=|x|, v=y, 相对缺口
	m := 0.0
	if v >= 0 && v <= 4.6 && u >= 11 {
		m = .70
	}
	if v >= 1.5 && v <= 24 && u <= .75*(24-v)+1 && u <= 15 {
		m = 1
	}
	if v >= 0 && v <= 15 && u <= .8*(15-v) {
		m = .35
	}
	return m
}

type spellTimerTemplate struct {
	w, h int
	p    []float32
}

func (t *spellTimerTemplate) normalize() {
	var m, n float64
	for _, v := range t.p {
		m += float64(v)
	}
	m /= float64(len(t.p))
	for i := range t.p {
		d := float64(t.p[i]) - m
		t.p[i] = float32(d)
		n += d * d
	}
	n = math.Sqrt(n)
	for i := range t.p {
		t.p[i] = float32(float64(t.p[i]) / n)
	}
}
func newSpellTimerNotchTemplate(s float64) *spellTimerTemplate {
	const ss = 4
	w, h := int(math.Round(2*spellTimerNotchHalfW*s)), int(math.Round((spellTimerNotchBottom-spellTimerNotchTop)*s))
	t := &spellTimerTemplate{w, h, make([]float32, w*h)}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var a float64
			for j := 0; j < ss; j++ {
				for i := 0; i < ss; i++ {
					a += spellTimerNotchValue(math.Abs(float64(x)+(float64(i)+.5)/ss-float64(w)/2)/s, (float64(y)+(float64(j)+.5)/ss)/s+spellTimerNotchTop)
				}
			}
			t.p[y*w+x] = float32(a / ss / ss)
		}
	}
	t.normalize()
	return t
}

// matchSpellTimer 返回最高 NCC 及亚像素左上角(pl 坐标)
func matchSpellTimer(pl spellTimerPlane, t *spellTimerTemplate) (best, bx, by float64) {
	W, H := pl.w-t.w+1, pl.h-t.h+1
	if W < 1 || H < 1 {
		return -1, 0, 0
	}
	sc := make([]float64, W*H)
	best = -1
	bi, bj := 0, 0
	n := float64(t.w * t.h)
	for j := 0; j < H; j++ {
		for i := 0; i < W; i++ {
			var c, s1, s2 float32
			for y := 0; y < t.h; y++ {
				a := pl.p[(j+y)*pl.w+i : (j+y)*pl.w+i+t.w]
				b := t.p[y*t.w : (y+1)*t.w]
				for k, v := range a {
					c += v * b[k]
					s1 += v
					s2 += v * v
				}
			}
			va := float64(s2) - float64(s1)*float64(s1)/n
			if va > 1 {
				sc[j*W+i] = float64(c) / math.Sqrt(va)
			}
			if sc[j*W+i] > best {
				best, bi, bj = sc[j*W+i], i, j
			}
		}
	}
	peak := func(a, b, c float64) float64 {
		d := a - 2*b + c
		if d == 0 {
			return 0
		}
		return math.Max(-.5, math.Min(.5, .5*(a-c)/d))
	}
	bx, by = float64(bi), float64(bj)
	if bi > 0 && bi < W-1 {
		bx += peak(sc[bj*W+bi-1], best, sc[bj*W+bi+1])
	}
	if bj > 0 && bj < H-1 {
		by += peak(sc[(bj-1)*W+bi], best, sc[(bj+1)*W+bi])
	}
	return
}

// spellTimerPanel 是面板在客户区里的位置：中线 x、金线上沿 y、缩放。
type spellTimerPanel struct{ cx, line, s float64 }

// findSpellTimerPanelNear: 在 (cx,line) 附近 ±r 单位内找缺口
func findSpellTimerPanelNear(im MayhemPixelView, t *spellTimerTemplate, cx, line, s, r float64) (float64, spellTimerPanel) {
	x0, y0 := int(math.Floor(cx-spellTimerNotchDX*s-float64(t.w)/2-r*s)), int(math.Floor(line+spellTimerNotchTop*s-r*s))
	pl := newSpellTimerGoldPlane(im, image.Rect(x0, y0, x0+t.w+int(2*r*s)+2, y0+t.h+int(2*r*s)+2), 1)
	b, x, y := matchSpellTimer(pl, t)
	return b, spellTimerPanel{float64(pl.x0) + x + float64(t.w)/2 + spellTimerNotchDX*s, float64(pl.y0) + y - spellTimerNotchTop*s, s}
}

type spellTimerMatchPeak struct {
	score float64
	x     float64
	y     float64
}

// matchSpellTimerTopK 返回按空间最小间距去重后的前 maxK 个最高 NCC 峰值，避免全屏背景伪峰遮挡真实缺口。
func matchSpellTimerTopK(pl spellTimerPlane, t *spellTimerTemplate, maxK int) []spellTimerMatchPeak {
	W, H := pl.w-t.w+1, pl.h-t.h+1
	if W < 1 || H < 1 || maxK <= 0 {
		return nil
	}
	sc := make([]float64, W*H)
	n := float64(t.w * t.h)
	for j := 0; j < H; j++ {
		for i := 0; i < W; i++ {
			var c, s1, s2 float32
			for y := 0; y < t.h; y++ {
				a := pl.p[(j+y)*pl.w+i : (j+y)*pl.w+i+t.w]
				b := t.p[y*t.w : (y+1)*t.w]
				for k, v := range a {
					c += v * b[k]
					s1 += v
					s2 += v * v
				}
			}
			va := float64(s2) - float64(s1)*float64(s1)/n
			if va > 1 {
				sc[j*W+i] = float64(c) / math.Sqrt(va)
			} else {
				sc[j*W+i] = -1
			}
		}
	}

	peakOffset := func(a, b, c float64) float64 {
		d := a - 2*b + c
		if d == 0 {
			return 0
		}
		return math.Max(-.5, math.Min(.5, .5*(a-c)/d))
	}

	sepX := max(4, t.w/2)
	sepY := max(3, t.h/2)
	out := make([]spellTimerMatchPeak, 0, maxK)
	type idxPt struct{ i, j int }
	chosen := make([]idxPt, 0, maxK)

	for len(out) < maxK {
		best := -1.0
		bi, bj := -1, -1
		for j := 0; j < H; j++ {
			for i := 0; i < W; i++ {
				v := sc[j*W+i]
				if v <= best {
					continue
				}
				tooClose := false
				for _, prev := range chosen {
					if spellTimerAbsInt(i-prev.i) < sepX && spellTimerAbsInt(j-prev.j) < sepY {
						tooClose = true
						break
					}
				}
				if tooClose {
					continue
				}
				best, bi, bj = v, i, j
			}
		}
		if bi < 0 || best <= -1.0 {
			break
		}
		bx, by := float64(bi), float64(bj)
		if bi > 0 && bi < W-1 {
			bx += peakOffset(sc[bj*W+bi-1], best, sc[bj*W+bi+1])
		}
		if bj > 0 && bj < H-1 {
			by += peakOffset(sc[(bj-1)*W+bi], best, sc[(bj+1)*W+bi])
		}
		chosen = append(chosen, idxPt{bi, bj})
		out = append(out, spellTimerMatchPeak{score: best, x: bx, y: by})
	}
	return out
}

func spellTimerAbsInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

type spellTimerPanelCandidate struct {
	score float64
	panel spellTimerPanel
}

// findSpellTimerPanelWideCandidatesOnPlane 在已降采样的平面上粗找多候选峰，再回原图精找，按精找得分降序返回。
// 每档缩放前与每个精找候选前均检查 shouldCancel，一旦取消立即停止后续计算。
func findSpellTimerPanelWideCandidatesOnPlane(
	im MayhemPixelView,
	pl spellTimerPlane,
	div int,
	scales []float64,
	maxOut int,
	shouldCancel func() bool,
) ([]spellTimerPanelCandidate, int, bool) {
	if len(scales) == 0 || maxOut <= 0 || pl.w < 1 || pl.h < 1 {
		return nil, 0, false
	}
	if shouldCancel != nil && shouldCancel() {
		return nil, 0, true
	}
	d := float64(div)
	type cand struct{ b, x, y, s float64 }
	perScaleK := 3
	if len(scales) > 3 {
		perScaleK = 1
	}
	var cs []cand
	scannedScales := 0
	for _, s := range scales {
		if shouldCancel != nil && shouldCancel() {
			return nil, scannedScales, true
		}
		t := newSpellTimerNotchTemplate(s / d)
		if t.w < 2 || t.h < 2 {
			continue
		}
		scannedScales++
		for _, pk := range matchSpellTimerTopK(pl, t, perScaleK) {
			cs = append(cs, cand{
				b: pk.score,
				x: float64(pl.x0) + d*(pk.x+float64(t.w)/2) + spellTimerNotchDX*s,
				y: float64(pl.y0) + d*pk.y - spellTimerNotchTop*s,
				s: s,
			})
		}
	}
	if shouldCancel != nil && shouldCancel() {
		return nil, scannedScales, true
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].b > cs[j].b })

	refineLimit := max(maxOut+1, 4)
	if refineLimit > len(cs) {
		refineLimit = len(cs)
	}
	tplCache := make(map[float64]*spellTimerTemplate, refineLimit)
	refined := make([]spellTimerPanelCandidate, 0, refineLimit)
	for i := 0; i < refineLimit; i++ {
		if shouldCancel != nil && shouldCancel() {
			return nil, scannedScales, true
		}
		c := cs[i]
		t := tplCache[c.s]
		if t == nil {
			t = newSpellTimerNotchTemplate(c.s)
			tplCache[c.s] = t
		}
		b, p := findSpellTimerPanelNear(im, t, c.x, c.y, c.s, 2+d/c.s)
		dup := false
		for idx := range refined {
			if math.Abs(refined[idx].panel.cx-p.cx) < 8*p.s && math.Abs(refined[idx].panel.line-p.line) < 8*p.s {
				if b > refined[idx].score {
					refined[idx] = spellTimerPanelCandidate{score: b, panel: p}
				}
				dup = true
				break
			}
		}
		if !dup {
			refined = append(refined, spellTimerPanelCandidate{score: b, panel: p})
		}
	}
	sort.Slice(refined, func(i, j int) bool { return refined[i].score > refined[j].score })
	if len(refined) > maxOut {
		refined = refined[:maxOut]
	}
	return refined, scannedScales, false
}

func spellTimerWideDownsampleDiv(r image.Rectangle, refScale float64) int {
	div := int(math.Max(1, math.Min(6, math.Round(3*refScale))))
	// 局部小图缩小降采样倍率，提高抗偏移与精度
	if r.Dx() <= 480 && r.Dy() <= 360 && div > 2 {
		div = 2
	}
	return div
}

// findSpellTimerPanelWideCandidatesCancelable 支持实时取消的降采样多候选峰查找。
func findSpellTimerPanelWideCandidatesCancelable(
	im MayhemPixelView,
	r image.Rectangle,
	scales []float64,
	maxOut int,
	shouldCancel func() bool,
) ([]spellTimerPanelCandidate, int, bool) {
	if len(scales) == 0 || maxOut <= 0 {
		return nil, 0, false
	}
	if shouldCancel != nil && shouldCancel() {
		return nil, 0, true
	}
	r = r.Intersect(im.Bounds)
	if r.Empty() {
		return nil, 0, false
	}
	div := spellTimerWideDownsampleDiv(r, scales[len(scales)/2])
	pl := newSpellTimerGoldPlane(im, r, div)
	return findSpellTimerPanelWideCandidatesOnPlane(im, pl, div, scales, maxOut, shouldCancel)
}

// findSpellTimerPanelWideCandidates: 降采样图粗找多候选峰，再在原图精找，按精找得分降序返回。
func findSpellTimerPanelWideCandidates(im MayhemPixelView, r image.Rectangle, scales []float64, maxOut int) []spellTimerPanelCandidate {
	cands, _, _ := findSpellTimerPanelWideCandidatesCancelable(im, r, scales, maxOut, nil)
	return cands
}

// findSpellTimerPanelWide: 1/4 图粗找, 再原图精找; 可多档缩放
func findSpellTimerPanelWide(im MayhemPixelView, r image.Rectangle, scales []float64) (float64, spellTimerPanel) {
	cands := findSpellTimerPanelWideCandidates(im, r, scales, 1)
	if len(cands) == 0 {
		return -1, spellTimerPanel{}
	}
	return cands[0].score, cands[0].panel
}

func resizeSpellTimer(src MayhemPixelView, b image.Rectangle, n int, f func(r, g, b float64) float64) []float32 {
	out := make([]float32, n*n)
	fw := float64(b.Dx()) / float64(n)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			// 面积平均(按覆盖比例)
			ax, bx := float64(b.Min.X)+float64(x)*fw, float64(b.Min.X)+float64(x+1)*fw
			ay, by := float64(b.Min.Y)+float64(y)*fw, float64(b.Min.Y)+float64(y+1)*fw
			var s, w float64
			for yy := int(ay); yy < int(math.Ceil(by-1e-9)); yy++ {
				wy := math.Min(by, float64(yy+1)) - math.Max(ay, float64(yy))
				for xx := int(ax); xx < int(math.Ceil(bx-1e-9)); xx++ {
					wx := math.Min(bx, float64(xx+1)) - math.Max(ax, float64(xx))
					r, g, bl := spellTimerRGB(src, xx, yy)
					s += wx * wy * f(r, g, bl)
					w += wx * wy
				}
			}
			out[y*n+x] = float32(s / w)
		}
	}
	return out
}

func spellTimerIconXY(p spellTimerPanel, left bool, row, slot int) (float64, float64) {
	x, y := spellTimerIconRightX, spellTimerIconTopY
	if left {
		x = spellTimerIconLeftX
	}
	if slot == 1 {
		y = spellTimerIconLowY
	}
	return p.cx + x*p.s, p.line + (y+spellTimerRowPitch*float64(row))*p.s
}

// calibrateSpellTimerPanel: 10 个图标亚像素匹配 -> 最小二乘求 cx,line,s
func calibrateSpellTimerPanel(im MayhemPixelView, p spellTimerPanel, left bool, want [5][2]*MayhemPixelView, r float64) (spellTimerPanel, int, float64) {
	n := int(math.Round(spellTimerIconSize * p.s))
	half := (float64(n) - spellTimerIconSize*p.s) / 2
	type pt struct{ v, u, x, y float64 }
	var ps []pt
	cache := map[*MayhemPixelView]*spellTimerTemplate{}
	pad := int(math.Ceil(r * p.s))
	for row := 0; row < 5; row++ {
		for k := 0; k < 2; k++ {
			src := want[row][k]
			if src == nil {
				continue
			}
			t := cache[src]
			if t == nil {
				t = &spellTimerTemplate{n, n, resizeSpellTimer(*src, src.Bounds, n, spellTimerLuma)}
				t.normalize()
				cache[src] = t
			}
			x, y := spellTimerIconXY(p, left, row, k)
			x0, y0 := int(math.Round(x))-pad, int(math.Round(y))-pad
			pl := newSpellTimerPlane(im, image.Rect(x0, y0, x0+n+2*pad+1, y0+n+2*pad+1), spellTimerLuma, 1)
			b, bx, by := matchSpellTimer(pl, t)
			if b < spellTimerIconMin {
				continue
			}
			u, v := spellTimerIconRightX, spellTimerIconTopY
			if left {
				u = spellTimerIconLeftX
			}
			if k == 1 {
				v = spellTimerIconLowY
			}
			ps = append(ps, pt{v + spellTimerRowPitch*float64(row), u, float64(pl.x0) + bx + half, float64(pl.y0) + by + half})
		}
	}
	if len(ps) >= 2 && len(ps) < 6 { // 训练模式敌人不足 5 个：图标太少，只修正平移，不解缩放
		xs, ys := make([]float64, 0, len(ps)), make([]float64, 0, len(ps))
		for _, q := range ps {
			xs, ys = append(xs, q.x-q.u*p.s), append(ys, q.y-q.v*p.s)
		}
		sort.Float64s(xs)
		sort.Float64s(ys)
		return spellTimerPanel{xs[len(xs)/2], ys[len(ys)/2], p.s}, len(ps), 0
	}
	for iter := 0; iter < 4 && len(ps) >= 6; iter++ {
		var sv, sy, svv, svy, m float64
		for _, q := range ps {
			sv += q.v
			sy += q.y
			svv += q.v * q.v
			svy += q.v * q.y
			m++
		}
		s := (m*svy - sv*sy) / (m*svv - sv*sv)
		line := (sy - s*sv) / m
		xs := make([]float64, 0, len(ps))
		for _, q := range ps {
			xs = append(xs, q.x-q.u*s)
		}
		sort.Float64s(xs)
		cx := xs[len(xs)/2]
		worst, wi := 0.0, -1
		for i, q := range ps {
			e := math.Max(math.Abs(q.x-q.u*s-cx), math.Abs(q.y-line-q.v*s))
			if e > worst {
				worst, wi = e, i
			}
		}
		if worst <= 1.0*math.Max(1, p.s) {
			return spellTimerPanel{cx, line, s}, len(ps), worst
		}
		ps = append(ps[:wi], ps[wi+1:]...)
	}
	return p, 0, 99
}

const spellTimerFaceN = 24

var spellTimerFaceMask = func() (m []bool) {
	for y := 0; y < spellTimerFaceN; y++ {
		for x := 0; x < spellTimerFaceN; x++ {
			X, Y := (float64(x)-11.5)/12, (float64(y)-11.5)/12
			ok := math.Hypot(X, Y) < .88 && !(math.Abs(X) < .46 && math.Abs(Y) < .52) &&
				math.Hypot(X+.8, Y-.8) > .62 && math.Hypot(X-.8, Y-.8) > .62
			m = append(m, ok)
		}
	}
	return
}()

func newSpellTimerFace(v []float32) []float32 {
	var o []float32
	for i, k := range spellTimerFaceMask {
		if k {
			o = append(o, v[i])
		}
	}
	t := spellTimerTemplate{len(o), 1, o}
	t.normalize()
	return o
}

// faceTable[row][cand] 为该行头像与每个候选英雄的最高相似度
func spellTimerFaceScores(im MayhemPixelView, p spellTimerPanel, left bool, row int, cands [][]float32) []float64 {
	x := spellTimerFaceRightX
	if left {
		x = spellTimerFaceLeftX
	}
	fx, fy, n := p.cx+x*p.s, p.line+(spellTimerFaceY+spellTimerRowPitch*float64(row))*p.s, int(math.Round(spellTimerFaceSize*p.s))
	q := int(math.Max(2, math.Round(1.6*p.s)))
	out := make([]float64, len(cands))
	for i := range out {
		out[i] = -1
	}
	for dy := -q; dy <= q; dy++ {
		for dx := -q; dx <= q; dx++ {
			x0, y0 := int(math.Round(fx-float64(n)/2))+dx, int(math.Round(fy-float64(n)/2))+dy
			r := image.Rect(x0, y0, x0+n, y0+n)
			if !r.In(im.Bounds) {
				continue
			}
			g := newSpellTimerFace(resizeSpellTimer(im, r, spellTimerFaceN, spellTimerLuma))
			for i, c := range cands {
				var d float64
				for k := range c {
					d += float64(c[k]) * float64(g[k])
				}
				out[i] = math.Max(out[i], d)
			}
		}
	}
	return out
}

// spellTimerSameFace 判断两个非空头像模板向量是否属于同一英雄（自定义/训练/盲选可能出现敌方重复英雄）。
func spellTimerSameFace(a, b []float32) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(float64(a[i]-b[i])) > 1e-5 {
			return false
		}
	}
	return true
}

func hasDuplicateSpellTimerFaces(cands [][]float32) bool {
	for i := 0; i < len(cands); i++ {
		if len(cands[i]) == 0 {
			continue
		}
		for j := i + 1; j < len(cands); j++ {
			if spellTimerSameFace(cands[i], cands[j]) {
				return true
			}
		}
	}
	return false
}

// assignSpellTimerRowsWithDuplicates 仅在敌方存在重复英雄头像模板时使用：
// 若某行最高分对手均与最高分为同一英雄模板（分差为 0 并非误认），按顺序分配一个未使用的同英雄下标。
func assignSpellTimerRowsWithDuplicates(tab [5][]float64, cands [][]float32) (rows [5]int, sure int) {
	used := map[int]bool{}
	for i := range rows {
		rows[i] = -1
	}
	for r, sc := range tab {
		best := -1
		for i := range sc {
			if best < 0 || sc[i] > sc[best] {
				best = i
			}
		}
		if best < 0 || sc[best] < spellTimerFaceMin {
			continue
		}
		// 检查是否存在“非同英雄”且分差不足 spellTimerFaceLead 的竞争对手
		ambiguousOther := false
		for i := range sc {
			if i == best {
				continue
			}
			if !spellTimerSameFace(cands[best], cands[i]) && sc[best]-sc[i] < spellTimerFaceLead {
				ambiguousOther = true
				break
			}
		}
		if ambiguousOther {
			continue
		}
		// 从与 best 同英雄的候选中挑一个未使用的下标
		picked := -1
		for i := range sc {
			if !used[i] && (i == best || spellTimerSameFace(cands[best], cands[i])) {
				picked = i
				break
			}
		}
		if picked >= 0 {
			rows[r], used[picked] = picked, true
			sure++
		}
	}
	return
}

// resolveSpellTimerDuplicateRows 在联合分配因重复英雄对称打平而留出 -1 行时，
// 仅针对未分配且属于重复英雄组的敌人，按「头像分 + 技能分」最优（打平时按行序稳定破平局）补齐行映射。
func resolveSpellTimerDuplicateRows(cur [5]int, scores spellTimerRowScores, cands [][]float32) ([5]int, int) {
	usedEnemy := make([]bool, len(cands))
	known := 0
	for _, e := range cur {
		if e >= 0 && e < len(cands) {
			usedEnemy[e] = true
			known++
		}
	}
	var freeEnemies []int
	for e := range cands {
		if !usedEnemy[e] {
			freeEnemies = append(freeEnemies, e)
		}
	}
	if len(freeEnemies) == 0 {
		return cur, known
	}
	// 仅处理属于重复英雄组的未分配敌人，非重复英雄绝不强行填补
	isDup := func(idx int) bool {
		if len(cands[idx]) == 0 {
			return false
		}
		for j := range cands {
			if j != idx && spellTimerSameFace(cands[idx], cands[j]) {
				return true
			}
		}
		return false
	}
	var dupEnemies []int
	for _, e := range freeEnemies {
		if isDup(e) {
			dupEnemies = append(dupEnemies, e)
		}
	}
	if len(dupEnemies) == 0 {
		return cur, known
	}
	var freeRows []int
	for r, e := range cur {
		if e < 0 {
			freeRows = append(freeRows, r)
		}
	}
	// 筛选出对这些重复英雄确实满足头像阈值且无异英雄干扰的候选行
	var validRows []int
	for _, r := range freeRows {
		rowScores := scores.face[r]
		bestOther := -1.0
		bestDup := -1.0
		for e, v := range rowScores {
			inDup := false
			for _, de := range dupEnemies {
				if e == de {
					inDup = true
					break
				}
			}
			if inDup {
				if v > bestDup {
					bestDup = v
				}
			} else if v > bestOther {
				bestOther = v
			}
		}
		if bestDup >= spellTimerFaceMin && (bestOther < 0 || bestDup-bestOther >= spellTimerFaceLead) {
			validRows = append(validRows, r)
		}
	}
	if len(validRows) < len(dupEnemies) {
		return cur, known
	}
	// 枚举 dupEnemies -> validRows 的最优分配（最多 5! = 120 种），打平时保留行号顺序
	bestSum := -1e9
	var bestAssign []int
	usedRow := make([]bool, len(validRows))
	curAssign := make([]int, len(dupEnemies))
	var dfs func(idx int, sum float64)
	dfs = func(idx int, sum float64) {
		if idx == len(dupEnemies) {
			if sum > bestSum+1e-9 {
				bestSum = sum
				bestAssign = append([]int(nil), curAssign...)
			}
			return
		}
		e := dupEnemies[idx]
		for ri, r := range validRows {
			if usedRow[ri] {
				continue
			}
			if scores.face[r][e] < spellTimerFaceMin {
				continue
			}
			usedRow[ri] = true
			curAssign[idx] = r
			dfs(idx+1, sum+scores.face[r][e]+scores.icon[r][e])
			usedRow[ri] = false
		}
	}
	dfs(0, 0)
	if len(bestAssign) != len(dupEnemies) {
		return cur, known
	}
	out := cur
	for i, e := range dupEnemies {
		out[bestAssign[i]] = e
		known++
	}
	return out, known
}

// assignSpellTimerRows: 每行选唯一英雄; 分数够且领先够才认; 恰好剩一行一人时按排除法补
func assignSpellTimerRows(tab [5][]float64) (rows [5]int, sure int) {
	used := map[int]bool{}
	for i := range rows {
		rows[i] = -1
	}
	for r, sc := range tab {
		b, s := -1, -1
		for i := range sc {
			if b < 0 || sc[i] > sc[b] {
				b, s = i, b
			} else if s < 0 || sc[i] > sc[s] {
				s = i
			}
		}
		if b >= 0 && sc[b] >= spellTimerFaceMin && (s < 0 || sc[b]-sc[s] >= spellTimerFaceLead) && !used[b] {
			rows[r], used[b] = b, true
			sure++
		}
	}
	return
}

// hitSpellTimerIcon 把点击位置换成行和技能格。左右和外侧放宽 2u；上下两格之间只有 2.4u 空隙，按中线划分。
func hitSpellTimerIcon(p spellTimerPanel, left bool, x, y float64) (row, slot int, ok bool) {
	ix := spellTimerIconRightX
	if left {
		ix = spellTimerIconLeftX
	}
	u := (x-p.cx)/p.s - ix
	v := (y-p.line)/p.s - spellTimerIconTopY
	if u < -2 || u >= spellTimerIconSize+2 {
		return 0, 0, false
	}
	row = int(math.Floor((v + 2) / spellTimerRowPitch))
	if row < 0 || row > 4 {
		return 0, 0, false
	}
	d := v - float64(row)*spellTimerRowPitch
	mid := (spellTimerIconSize + spellTimerIconLowY - spellTimerIconTopY) / 2 // 34.8u
	switch {
	case d < mid:
		return row, 0, true
	case d < spellTimerIconLowY-spellTimerIconTopY+spellTimerIconSize+2:
		return row, 1, true
	}
	return 0, 0, false
}

// spellTimerUltDotCenter 返回第 row 行敌方大招圆点在客户区坐标中的圆心位置。
func spellTimerUltDotCenter(p spellTimerPanel, left bool, row int) (float64, float64) {
	ux := spellTimerUltDotRightX
	if left {
		ux = spellTimerUltDotLeftX
	}
	return p.cx + ux*p.s, p.line + (spellTimerUltDotY+spellTimerRowPitch*float64(row))*p.s
}

// hitSpellTimerUltimate 判断点击是否落在某行敌方头像左下角的大招圆点内（半径放宽至 16u，与任务图标右边缘 81u 互斥）。
func hitSpellTimerUltimate(p spellTimerPanel, left bool, x, y float64) (row int, ok bool) {
	if p.s <= 0 {
		return 0, false
	}
	for r := 0; r < 5; r++ {
		cx, cy := spellTimerUltDotCenter(p, left, r)
		if math.Hypot((x-cx)/p.s, (y-cy)/p.s) <= spellTimerUltDotHitR {
			return r, true
		}
	}
	return 0, false
}

// spellTimerQuestRect 返回第 row 行敌方任务图标的客户区像素矩形。
func spellTimerQuestRect(p spellTimerPanel, left bool, row int) image.Rectangle {
	qx := spellTimerQuestRightX
	if left {
		qx = spellTimerQuestLeftX
	}
	x0 := p.cx + qx*p.s
	y0 := p.line + (spellTimerQuestY+spellTimerRowPitch*float64(row))*p.s
	sz := spellTimerQuestSize * p.s
	return image.Rect(int(math.Round(x0)), int(math.Round(y0)), int(math.Round(x0+sz)), int(math.Round(y0+sz)))
}

// hitSpellTimerQuest 判断点击是否落在某行敌方任务图标区域内（与召唤师技能和大招圆点严格互斥）。
func hitSpellTimerQuest(p spellTimerPanel, left bool, x, y float64) (row int, ok bool) {
	if p.s <= 0 {
		return 0, false
	}
	qx := spellTimerQuestRightX
	if left {
		qx = spellTimerQuestLeftX
	}
	u := (x-p.cx)/p.s - qx
	if u < -spellTimerQuestHitPad || u > spellTimerQuestSize+spellTimerQuestHitPad {
		return 0, false
	}
	v := (y-p.line)/p.s - spellTimerQuestY
	row = int(math.Floor((v + spellTimerQuestHitPad) / spellTimerRowPitch))
	if row < 0 || row > 4 {
		return 0, false
	}
	d := v - float64(row)*spellTimerRowPitch
	if d >= -spellTimerQuestHitPad && d <= spellTimerQuestSize+spellTimerQuestHitPad {
		return row, true
	}
	return 0, false
}

// hitSpellTimerTarget 统一判定点击命中的面板目标：召唤师技能 / 大招圆点 / 任务图标（三者区域互斥）。
func hitSpellTimerTarget(p spellTimerPanel, left bool, x, y float64) (kind spellTimerHitKind, row int, slot int, ok bool) {
	if r, s, hit := hitSpellTimerIcon(p, left, x, y); hit {
		return spellTimerHitSummoner, r, s, true
	}
	if r, hit := hitSpellTimerUltimate(p, left, x, y); hit {
		return spellTimerHitUltimate, r, 0, true
	}
	if r, hit := hitSpellTimerQuest(p, left, x, y); hit {
		return spellTimerHitQuest, r, 0, true
	}
	return spellTimerHitNone, 0, 0, false
}

// spellTimerQuestInspectResult 记录任务图标小区域识别结果（NCC 与彩度比，供判断与诊断记录）。
type spellTimerQuestInspectResult struct {
	Valid       bool
	NCC         float64
	IsTeleport  bool
	QuestChroma float64
	SpellChroma float64
	ChromaRatio float64
	IsLit       bool
}

// spellTimerRectMeanChroma 计算矩形区域内像素的平均彩度 avg(max(R,G,B) - min(R,G,B))。
func spellTimerRectMeanChroma(im MayhemPixelView, rect image.Rectangle) (float64, bool) {
	b := rect.Intersect(im.Bounds)
	if b.Empty() {
		return 0, false
	}
	var sum int64
	cnt := b.Dx() * b.Dy()
	// 快速路径：直接访问连续像素缓冲区，单图标 < 0.02ms
	if len(im.Pix) > 0 && im.Stride >= b.Dx()*4 {
		rOff, gOff, bOff := 0, 1, 2
		if im.Format == MayhemPixelBGRA {
			rOff, bOff = 2, 0
		}
		pix := im.Pix
		stride := im.Stride
		baseX := b.Min.X - im.Bounds.Min.X
		baseY := b.Min.Y - im.Bounds.Min.Y
		endOff := (baseY+b.Dy()-1)*stride + (baseX+b.Dx()-1)*4 + 2
		if baseX >= 0 && baseY >= 0 && endOff >= 0 && endOff < len(pix) {
			for y := 0; y < b.Dy(); y++ {
				rowOff := (baseY+y)*stride + baseX*4
				for x := 0; x < b.Dx(); x++ {
					off := rowOff + x*4
					rv := int(pix[off+rOff])
					gv := int(pix[off+gOff])
					bv := int(pix[off+bOff])
					mx := rv
					if gv > mx {
						mx = gv
					}
					if bv > mx {
						mx = bv
					}
					mn := rv
					if gv < mn {
						mn = gv
					}
					if bv < mn {
						mn = bv
					}
					sum += int64(mx - mn)
				}
			}
			return float64(sum) / float64(cnt), true
		}
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := im.PixelRGB(x, y)
			rv, gv, bv := int(r), int(g), int(bl)
			mx := max(rv, max(gv, bv))
			mn := min(rv, min(gv, bv))
			sum += int64(mx - mn)
		}
	}
	return float64(sum) / float64(cnt), true
}

// inspectSpellTimerQuestIcon 仅在已定位面板的第 row 行小区域内识别任务图标：
// 1. 若传入 tpIcon，与客户端传送图标做灰度归一化互相关（±2px 容错），>= spellTimerQuestTeleportNCCMin 算传送图标；
// 2. 计算任务图标平均彩度 / (同行两召唤师技能平均彩度的均值)，>= spellTimerQuestLitChromaRatio 算已点亮。
func inspectSpellTimerQuestIcon(im MayhemPixelView, p spellTimerPanel, left bool, row int, tpIcon *MayhemPixelView) spellTimerQuestInspectResult {
	var res spellTimerQuestInspectResult
	if p.s <= 0 || row < 0 || row > 4 || im.Empty() {
		return res
	}
	qRect := spellTimerQuestRect(p, left, row)
	if !qRect.In(im.Bounds) || qRect.Dx() < 4 || qRect.Dy() < 4 {
		return res
	}
	// 同行两召唤师技能区域
	sx0, sy0 := spellTimerIconXY(p, left, row, 0)
	sx1, sy1 := spellTimerIconXY(p, left, row, 1)
	sz := spellTimerIconSize * p.s
	s0Rect := image.Rect(int(math.Round(sx0)), int(math.Round(sy0)), int(math.Round(sx0+sz)), int(math.Round(sy0+sz)))
	s1Rect := image.Rect(int(math.Round(sx1)), int(math.Round(sy1)), int(math.Round(sx1+sz)), int(math.Round(sy1+sz)))

	qChroma, okQ := spellTimerRectMeanChroma(im, qRect)
	c0, ok0 := spellTimerRectMeanChroma(im, s0Rect)
	c1, ok1 := spellTimerRectMeanChroma(im, s1Rect)
	if !okQ || !ok0 || !ok1 {
		return res
	}
	spellMean := (c0 + c1) / 2
	if spellMean <= 1e-6 {
		return res
	}
	res.Valid = true
	res.QuestChroma = qChroma
	res.SpellChroma = spellMean
	res.ChromaRatio = qChroma / spellMean
	res.IsLit = res.ChromaRatio >= spellTimerQuestLitChromaRatio

	if tpIcon != nil && !tpIcon.Empty() {
		n := qRect.Dx()
		if qRect.Dy() < n {
			n = qRect.Dy()
		}
		if n >= 4 {
			tpl := &spellTimerTemplate{w: n, h: n, p: resizeSpellTimer(*tpIcon, tpIcon.Bounds, n, spellTimerLuma)}
			tpl.normalize()
			const pad = 2
			searchRect := image.Rect(qRect.Min.X-pad, qRect.Min.Y-pad, qRect.Min.X+n+pad, qRect.Min.Y+n+pad).Intersect(im.Bounds)
			pl := newSpellTimerPlane(im, searchRect, spellTimerLuma, 1)
			if pl.w >= n && pl.h >= n {
				best, _, _ := matchSpellTimer(pl, tpl)
				res.NCC = best
				res.IsTeleport = best >= spellTimerQuestTeleportNCCMin
			}
		}
	}
	return res
}

// spellTimerEnemy 是一个敌人用来对照的头像和两个技能图标（上、下）。
type spellTimerEnemy struct {
	face  []float32
	icons [2]*MayhemPixelView
}

// spellTimerLayout 是一局里固定下来的面板布局。rows[行] = 敌人下标，-1 表示这一行没有认出来。
type spellTimerLayout struct {
	panel spellTimerPanel
	left  bool
	rows  [5]int
}

// spellTimerLocateStats 记录一次面板定位的诊断摘要与分级扫描统计，由定位函数直接返回，避免重复跑匹配。
type spellTimerLocateStats struct {
	NotchScore      float64
	Icons           int
	Residual        float64
	FaceMin         float64
	MissingFaces    int
	LocalScans      int
	FullPrimaryScan int
	MultiScaleCount int
	Canceled        bool
}

// spellTimerLocateOptions 控制单次面板定位的分级范围、多档缩放开关及级间取消回调。
type spellTimerLocateOptions struct {
	SkipLocal       bool        // 跳过局部 ±6u 与局部主缩放（用于阶段 2 直接全画面主缩放，避免重复阶段 1）
	AllowFullFrame  bool        // 允许执行全画面主缩放（阶段 2）
	AllowMultiScale bool        // 允许在全画面主缩放失败后执行全画面多档缩放（阶段 3，每次按住 Tab 最多一次）
	ShouldCancel    func() bool // 级间及多档缩放循环内取消检查，返回 true 时立即中止
}

// locateSpellTimerPanel 每局第一次打开面板时调用一次：找缺口 → 用头像认左右侧和每一行是谁 → 用技能图标自校准。
// hint 是上一次的位置，没有时传 nil。view 必须覆盖面板；ok=false 时这次不计时，下次打开再试。
func locateSpellTimerPanel(view MayhemPixelView, clientW, clientH int, hint *spellTimerPanel, enemies []spellTimerEnemy) (out spellTimerLayout, ok bool) {
	out, _, ok = locateSpellTimerPanelWithStats(view, clientW, clientH, hint, enemies)
	return out, ok
}

// locateSpellTimerPanelWithStats 与 locateSpellTimerPanel 算法完全一致，额外直接返回缺口分、匹配图标数、最大残差与头像最低分。
func locateSpellTimerPanelWithStats(view MayhemPixelView, clientW, clientH int, hint *spellTimerPanel, enemies []spellTimerEnemy) (out spellTimerLayout, stats spellTimerLocateStats, ok bool) {
	return locateSpellTimerPanelWithOptions(view, clientW, clientH, hint, enemies, spellTimerLocateOptions{
		AllowFullFrame:  true,
		AllowMultiScale: true,
	})
}

// locateSpellTimerPanelWithOptions 按分级策略执行面板定位，支持局部主缩放、全画面主缩放、全画面多档缩放与级间早停。
func locateSpellTimerPanelWithOptions(
	view MayhemPixelView,
	clientW, clientH int,
	hint *spellTimerPanel,
	enemies []spellTimerEnemy,
	opts spellTimerLocateOptions,
) (out spellTimerLayout, stats spellTimerLocateStats, ok bool) {
	if len(enemies) == 0 || len(enemies) > 5 || clientH <= 0 || view.Empty() {
		return out, stats, false
	}
	canceled := func() bool {
		return opts.ShouldCancel != nil && opts.ShouldCancel()
	}
	if canceled() {
		stats.Canceled = true
		return out, stats, false
	}

	s0 := float64(clientH) / spellTimerRefH
	start := spellTimerPanel{float64(clientW) / 2, spellTimerLineY * s0, s0}
	if hint != nil && hint.s > 0 {
		start = *hint
	}
	cands := make([][]float32, len(enemies))
	for i := range enemies {
		cands[i] = enemies[i].face
	}
	// 构造优先缩放列表（有 hint 时先试已校准缩放，再试默认 s0）
	primaryScales := []float64{start.s}
	if math.Abs(start.s-s0) > 1e-3 {
		primaryScales = append(primaryScales, s0)
	}

	tryCandidates := func(list []spellTimerPanelCandidate) (spellTimerLayout, spellTimerLocateStats, bool, bool) {
		for _, cand := range list {
			if canceled() {
				return spellTimerLayout{}, spellTimerLocateStats{}, false, true
			}
			if cand.score < spellTimerNotchMin {
				continue
			}
			if lo, st, matched := layoutSpellTimerPanelWithStats(view, cand.panel, enemies, cands); matched {
				st.NotchScore = cand.score
				return lo, st, true, false
			}
		}
		return spellTimerLayout{}, spellTimerLocateStats{}, false, false
	}

	mergeStats := func(dst *spellTimerLocateStats, src spellTimerLocateStats) {
		dst.NotchScore = src.NotchScore
		dst.Icons = src.Icons
		dst.Residual = src.Residual
		dst.FaceMin = src.FaceMin
		dst.MissingFaces = src.MissingFaces
	}

	// 阶段 1（局部主缩放）：先旧位 ±6u，再局部范围主缩放。
	if !opts.SkipLocal {
		if canceled() {
			stats.Canceled = true
			return out, stats, false
		}
		score, p := findSpellTimerPanelNear(view, newSpellTimerNotchTemplate(start.s), start.cx, start.line, start.s, 6)
		if lo, st, matched, wasCanceled := tryCandidates([]spellTimerPanelCandidate{{score: score, panel: p}}); wasCanceled {
			stats.Canceled = true
			return out, stats, false
		} else if matched {
			mergeStats(&stats, st)
			return lo, stats, true
		}

		if canceled() {
			stats.Canceled = true
			return out, stats, false
		}
		searchRect := view.Bounds
		if opts.AllowFullFrame {
			searchRect = image.Rect(
				int(math.Floor(start.cx-320*start.s)),
				int(math.Floor(start.line-240*start.s)),
				int(math.Ceil(start.cx+320*start.s)),
				int(math.Ceil(start.line+260*start.s)),
			).Intersect(view.Bounds)
		}
		if !searchRect.Empty() {
			stats.LocalScans++
			localCands, _, wasCanceled := findSpellTimerPanelWideCandidatesCancelable(view, searchRect, primaryScales, 3, opts.ShouldCancel)
			if wasCanceled {
				stats.Canceled = true
				return out, stats, false
			}
			if lo, st, matched, wasCanceled := tryCandidates(localCands); wasCanceled {
				stats.Canceled = true
				return out, stats, false
			} else if matched {
				mergeStats(&stats, st)
				return lo, stats, true
			}
		}
	}

	if !opts.AllowFullFrame {
		return out, stats, false
	}

	// 阶段 2（全画面主缩放）：复用同一张全画面降采样平面，供阶段 3 直接复用避免重复降采样。
	if canceled() {
		stats.Canceled = true
		return out, stats, false
	}
	fullDiv := spellTimerWideDownsampleDiv(view.Bounds, primaryScales[len(primaryScales)/2])
	fullPlane := newSpellTimerGoldPlane(view, view.Bounds, fullDiv)
	stats.FullPrimaryScan++
	fullPrimaryCands, _, wasCanceled := findSpellTimerPanelWideCandidatesOnPlane(view, fullPlane, fullDiv, primaryScales, 4, opts.ShouldCancel)
	if wasCanceled {
		stats.Canceled = true
		return out, stats, false
	}
	if lo, st, matched, wasCanceled := tryCandidates(fullPrimaryCands); wasCanceled {
		stats.Canceled = true
		return out, stats, false
	} else if matched {
		mergeStats(&stats, st)
		return lo, stats, true
	}

	// 阶段 3（全画面多档缩放）：仅在 AllowMultiScale 为 true 时执行，跳过阶段 2 已扫描过的主缩放。
	if !opts.AllowMultiScale {
		return out, stats, false
	}
	if canceled() {
		stats.Canceled = true
		return out, stats, false
	}
	var extraScales []float64
	for q := 0.70; q < 1.305; q += 0.05 {
		sc := s0 * q
		alreadyScanned := false
		for _, ps := range primaryScales {
			if math.Abs(sc-ps) <= 1e-3 {
				alreadyScanned = true
				break
			}
		}
		if !alreadyScanned {
			extraScales = append(extraScales, sc)
		}
	}
	if len(extraScales) == 0 {
		return out, stats, false
	}
	multiDiv := spellTimerWideDownsampleDiv(view.Bounds, extraScales[len(extraScales)/2])
	multiPlane := fullPlane
	if multiDiv != fullDiv {
		multiPlane = newSpellTimerGoldPlane(view, view.Bounds, multiDiv)
	}
	multiCands, scanned, wasCanceled := findSpellTimerPanelWideCandidatesOnPlane(view, multiPlane, multiDiv, extraScales, 4, opts.ShouldCancel)
	stats.MultiScaleCount += scanned
	if wasCanceled {
		stats.Canceled = true
		return out, stats, false
	}
	if lo, st, matched, wasCanceled := tryCandidates(multiCands); wasCanceled {
		stats.Canceled = true
		return out, stats, false
	} else if matched {
		mergeStats(&stats, st)
		return lo, stats, true
	}

	return out, stats, false
}

// layoutSpellTimerPanel 在已找到的缺口上认左右侧、认行，再用图标自校准。
func layoutSpellTimerPanel(view MayhemPixelView, p spellTimerPanel, enemies []spellTimerEnemy, cands [][]float32) (out spellTimerLayout, ok bool) {
	out, _, ok = layoutSpellTimerPanelWithStats(view, p, enemies, cands)
	return out, ok
}

func layoutSpellTimerPanelWithStats(view MayhemPixelView, p spellTimerPanel, enemies []spellTimerEnemy, cands [][]float32) (out spellTimerLayout, stats spellTimerLocateStats, ok bool) {
	need := (len(enemies)*3 + 4) / 5 // 至少六成
	missingFaces := 0
	for _, en := range enemies {
		if len(en.face) == 0 {
			missingFaces++
		}
	}
	hasDupFaces := hasDuplicateSpellTimerFaces(cands)
	for _, group := range [][]float64{{1}, {0.98, 1.02, 0.96, 1.04, 0.94, 1.06, 0.92, 1.08}} {
		bestSure, bestSum := 0, 0.0
		for _, m := range group {
			for _, left := range []bool{false, true} {
				q := spellTimerPanel{p.cx, p.line, p.s * m}
				var tab [5][]float64
				sum := 0.0
				for r := range tab {
					tab[r] = spellTimerFaceScores(view, q, left, r, cands)
					top := 0.0
					for _, v := range tab[r] {
						top = math.Max(top, v)
					}
					sum += top
				}
				var rows [5]int
				var sure int
				if hasDupFaces {
					rows, sure = assignSpellTimerRowsWithDuplicates(tab, cands)
				} else {
					rows, sure = assignSpellTimerRows(tab)
				}
				if sure > bestSure || sure == bestSure && sum > bestSum {
					bestSure, bestSum = sure, sum
					out = spellTimerLayout{q, left, rows}
				}
			}
		}
		if bestSure < need {
			continue
		}
		var want [5][2]*MayhemPixelView
		total := 0
		for r, e := range out.rows {
			if e >= 0 {
				want[r] = enemies[e].icons
				total += 2
			}
		}
		c, n, worst := calibrateSpellTimerPanel(view, out.panel, out.left, want, 5)
		if n*5 < total*4 {
			continue
		}
		if c2, n2, worst2 := calibrateSpellTimerPanel(view, c, out.left, want, 3); n2 >= n {
			c, n, worst = c2, n2, worst2 // 缩放变了以后再收敛一次
		}
		out.panel = c
		// 自校准完成后，用联合分配（头像 + 技能图标）决定最终每行归属；分不清的行保持 -1
		scores := scoreSpellTimerRows(view, out.panel, out.left, enemies)
		rows, sure := assignSpellTimerRowsJoint(scores, len(enemies))
		if hasDupFaces && sure < len(enemies) {
			rows, sure = resolveSpellTimerDuplicateRows(rows, scores, cands)
		}
		if sure < need {
			continue
		}
		out.rows = rows

		faceMin := 1.0
		hasFace := false
		for r, e := range out.rows {
			if e >= 0 && e < len(enemies) && len(enemies[e].face) > 0 && e < len(scores.face[r]) {
				if !hasFace || scores.face[r][e] < faceMin {
					faceMin = scores.face[r][e]
					hasFace = true
				}
			}
		}
		if !hasFace {
			faceMin = 0
		}
		stats = spellTimerLocateStats{
			Icons:        n,
			Residual:     worst,
			FaceMin:      faceMin,
			MissingFaces: missingFaces,
		}
		return out, stats, true
	}
	return out, stats, false
}
