package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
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

// r352MovableFakeOverlay 记录 Show/Move/Hide/Close 完整调用轨迹，供双侧独立穿透窗断言。
type r352MovableFakeOverlay struct {
	mu         sync.Mutex
	id         int
	visible    bool
	showCount  int
	moveCount  int
	hideCount  int
	closed     bool
	lastOrigin image.Point
	lastPos    image.Point
	lastFrame  *spellTimerOverlayFrame
}

func (o *r352MovableFakeOverlay) Show(origin image.Point, frame *spellTimerOverlayFrame) {
	o.ShowWithResult(origin, frame)
}

func (o *r352MovableFakeOverlay) ShowWithResult(origin image.Point, frame *spellTimerOverlayFrame) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.visible = true
	o.showCount++
	o.lastOrigin = origin
	if frame != nil {
		o.lastPos = origin.Add(frame.Rect.Min)
	}
	o.lastFrame = frame
	return true
}

func (o *r352MovableFakeOverlay) Move(screenPos image.Point) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.moveCount++
	o.lastPos = screenPos
}

func (o *r352MovableFakeOverlay) Hide() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.visible = false
	o.hideCount++
}

func (o *r352MovableFakeOverlay) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.visible = false
	o.closed = true
}

func (o *r352MovableFakeOverlay) State() (visible bool, shows, moves, hides int, closed bool, pos image.Point, frame *spellTimerOverlayFrame) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.visible, o.showCount, o.moveCount, o.hideCount, o.closed, o.lastPos, o.lastFrame
}

// r352DualSideCapturer 支持按需更新面板合成图、记录抓屏矩形并区分全屏/小条抓屏。
type r352DualSideCapturer struct {
	mu       sync.Mutex
	winInfo  spellTimerWindowInfo
	fullView MayhemPixelView
	rects    []image.Rectangle
	closed   bool
}

func (c *r352DualSideCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.winInfo, c.winInfo.Found
}

func (c *r352DualSideCapturer) CheckForeground(boundHWND uintptr, boundPID uint32) (bool, bool, spellTimerWindowInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.winInfo.Found || c.winInfo.Minimized || !c.winInfo.Foreground {
		return false, false, spellTimerWindowInfo{}
	}
	if c.winInfo.HWND == boundHWND && (boundPID == 0 || c.winInfo.PID == boundPID) {
		return true, false, spellTimerWindowInfo{}
	}
	return false, true, c.winInfo
}

func (c *r352DualSideCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rects = append(c.rects, rect)
	if c.fullView.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	sub := rect.Intersect(c.fullView.Bounds)
	if sub.Empty() {
		return MayhemPixelView{}, c.winInfo.ClientRect, false
	}
	// 返回裁切后的局部视图，严格对齐真实桌面局部截图语义
	w, h := sub.Dx(), sub.Dy()
	buf := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		srcY := sub.Min.Y + y - c.fullView.Bounds.Min.Y
		srcOff := srcY*c.fullView.Stride + (sub.Min.X-c.fullView.Bounds.Min.X)*4
		copy(buf[y*w*4:(y+1)*w*4], c.fullView.Pix[srcOff:srcOff+w*4])
	}
	return MayhemPixelView{Pix: buf, Stride: w * 4, Format: c.fullView.Format, Bounds: sub}, c.winInfo.ClientRect, true
}

func (c *r352DualSideCapturer) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *r352DualSideCapturer) SetFullView(v MayhemPixelView) {
	c.mu.Lock()
	c.fullView = v
	c.mu.Unlock()
}

func (c *r352DualSideCapturer) SetForeground(fg bool) {
	c.mu.Lock()
	c.winInfo.Foreground = fg
	c.mu.Unlock()
}

func (c *r352DualSideCapturer) Rects() []image.Rectangle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]image.Rectangle(nil), c.rects...)
}

// r352LiveClientHook 允许独立控制慢请求阻塞、动态修改装备以及统计 playerlist 调用次数。
type r352LiveClientHook struct {
	mu               sync.Mutex
	stats            spellTimerGameStats
	players          []spellTimerLivePlayer
	playerCalls      int
	statsCalls       int
	blockNextPlayer  chan struct{}
	nextPlayerEnter  chan struct{}
	onPlayerListCall func(ctx context.Context, callIdx int) ([]spellTimerLivePlayer, error, bool)
}

func (f *r352LiveClientHook) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	f.mu.Lock()
	f.statsCalls++
	st := f.stats
	f.mu.Unlock()
	return st, nil
}

func (f *r352LiveClientHook) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	f.mu.Lock()
	f.playerCalls++
	idx := f.playerCalls
	hook := f.onPlayerListCall
	blockCh := f.blockNextPlayer
	enterCh := f.nextPlayerEnter
	if blockCh != nil {
		f.blockNextPlayer = nil
		f.nextPlayerEnter = nil
	}
	players := append([]spellTimerLivePlayer(nil), f.players...)
	f.mu.Unlock()

	if hook != nil {
		if out, err, handled := hook(ctx, idx); handled {
			return out, err
		}
	}
	if blockCh != nil {
		if enterCh != nil {
			close(enterCh)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-blockCh:
		}
		f.mu.Lock()
		players = append([]spellTimerLivePlayer(nil), f.players...)
		f.mu.Unlock()
	}
	return players, nil
}

func (f *r352LiveClientHook) FetchActivePlayerName(ctx context.Context) (string, error) {
	return "Ally0#CN1", nil
}

func (f *r352LiveClientHook) PlayerCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.playerCalls
}

func (f *r352LiveClientHook) SetPlayers(players []spellTimerLivePlayer) {
	f.mu.Lock()
	f.players = append([]spellTimerLivePlayer(nil), players...)
	f.mu.Unlock()
}

// buildR352DistinctFaceTemplate 为 10 个不同英雄生成高度可区分的 24x24 归一化头像模板与对应的 BGRA 渲染块。
func buildR352DistinctFaceTemplate(seed int) ([]float32, *MayhemPixelView) {
	const sz = 24
	bgra := make([]byte, sz*sz*4)
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			// 不同 seed 采用不同方向频率/象限条纹，保证余弦/NCC 互相关远低于自相关
			var luma float64
			switch seed % 10 {
			case 0:
				luma = 128 + 100*math.Sin(float64(x)*0.55)
			case 1:
				luma = 128 + 100*math.Sin(float64(y)*0.55)
			case 2:
				luma = 128 + 100*math.Sin(float64(x+y)*0.45)
			case 3:
				luma = 128 + 100*math.Sin(float64(x-y)*0.45)
			case 4:
				if (x/6+y/6)%2 == 0 {
					luma = 230
				} else {
					luma = 30
				}
			case 5:
				if x < sz/2 {
					luma = 235
				} else {
					luma = 25
				}
			case 6:
				if y < sz/2 {
					luma = 235
				} else {
					luma = 25
				}
			case 7:
				if (x < sz/2) == (y < sz/2) {
					luma = 235
				} else {
					luma = 25
				}
			case 8:
				dx, dy := float64(x)-11.5, float64(y)-11.5
				if math.Hypot(dx, dy) < 7 {
					luma = 240
				} else {
					luma = 25
				}
			case 9:
				if (x/4)%2 == 0 {
					luma = 230
				} else {
					luma = 30
				}
			}
			v := byte(math.Max(0, math.Min(255, math.Round(luma))))
			off := (y*sz + x) * 4
			bgra[off+0] = v
			bgra[off+1] = v
			bgra[off+2] = v
			bgra[off+3] = 255
		}
	}
	view := &MayhemPixelView{Pix: bgra, Stride: sz * 4, Format: MayhemPixelBGRA, Bounds: image.Rect(0, 0, sz, sz)}
	tpl := newSpellTimerFace(resizeSpellTimer(*view, view.Bounds, spellTimerFaceN, spellTimerLuma))
	return tpl, view
}

// buildR352DistinctSpellIcon 为不同召唤师技能生成高对比度图标块。
func buildR352DistinctSpellIcon(seed int) *MayhemPixelView {
	const sz = 24
	bgra := make([]byte, sz*sz*4)
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			v := byte(30)
			switch seed % 4 {
			case 0:
				if (x+y)%6 < 3 {
					v = 230
				}
			case 1:
				if x >= 6 && x < 18 && y >= 6 && y < 18 {
					v = 235
				}
			case 2:
				if y%6 < 3 {
					v = 225
				}
			case 3:
				if x%6 < 3 {
					v = 225
				}
			}
			off := (y*sz + x) * 4
			bgra[off+0] = v
			bgra[off+1] = v
			bgra[off+2] = v
			bgra[off+3] = 255
		}
	}
	return &MayhemPixelView{Pix: bgra, Stride: sz * 4, Format: MayhemPixelBGRA, Bounds: image.Rect(0, 0, sz, sz)}
}

// buildR352SyntheticBoardView 在 1920x1080 画布上绘制带有标准缺口、左右双侧 5 行头像与技能图标的合成记分板图。
func buildR352SyntheticBoardView(
	clientW, clientH int,
	panel spellTimerPanel,
	enemyLeft bool,
	enemyOrder []int,
	allyOrder []int,
	enemyFaceViews []*MayhemPixelView,
	allyFaceViews []*MayhemPixelView,
	enemyIcons [][2]*MayhemPixelView,
	allyIcons [][2]*MayhemPixelView,
) MayhemPixelView {
	bgra := make([]byte, clientW*clientH*4)
	// 深色背景
	for i := 0; i < len(bgra); i += 4 {
		bgra[i+0] = 22
		bgra[i+1] = 20
		bgra[i+2] = 18
		bgra[i+3] = 255
	}
	setPx := func(x, y int, c color.RGBA) {
		if x < 0 || y < 0 || x >= clientW || y >= clientH {
			return
		}
		off := (y*clientW + x) * 4
		bgra[off+0] = c.B
		bgra[off+1] = c.G
		bgra[off+2] = c.R
		bgra[off+3] = c.A
	}
	blitView := func(src *MayhemPixelView, dst image.Rectangle) {
		if src == nil || src.Empty() || dst.Empty() {
			return
		}
		sw, sh := src.Bounds.Dx(), src.Bounds.Dy()
		dw, dh := dst.Dx(), dst.Dy()
		for y := 0; y < dh; y++ {
			sy := y * sh / dh
			for x := 0; x < dw; x++ {
				sx := x * sw / dw
				soff := sy*src.Stride + sx*4
				setPx(dst.Min.X+x, dst.Min.Y+y, color.RGBA{
					R: src.Pix[soff+2],
					G: src.Pix[soff+1],
					B: src.Pix[soff+0],
					A: 255,
				})
			}
		}
	}

	// 绘制标准金色缺口模板（与 newSpellTimerGoldPlane + newSpellTimerNotchTemplate 完全匹配）
	nt := newSpellTimerNotchTemplate(panel.s)
	nx0 := int(math.Round(panel.cx - spellTimerNotchDX*panel.s - float64(nt.w)/2))
	ny0 := int(math.Round(panel.line + spellTimerNotchTop*panel.s))
	for y := 0; y < nt.h; y++ {
		for x := 0; x < nt.w; x++ {
			v := nt.p[y*nt.w+x]
			// 映射为暖金色（R/G 显著高于 B），使 gold 通道与缺口模板 NCC ≈ 1.0
			gold := byte(math.Max(20, math.Min(245, math.Round(128+float64(v)*2600))))
			setPx(nx0+x, ny0+y, color.RGBA{R: gold, G: byte(float64(gold) * 0.82), B: 18, A: 255})
		}
	}

	drawSide := func(isLeft bool, order []int, faces []*MayhemPixelView, icons [][2]*MayhemPixelView) {
		faceHalf := spellTimerFaceSize * panel.s / 2
		iconN := int(math.Round(spellTimerIconSize * panel.s))
		faceU := spellTimerFaceRightX
		if isLeft {
			faceU = spellTimerFaceLeftX
		}
		for row, idx := range order {
			if idx < 0 || idx >= len(faces) {
				continue
			}
			fx := panel.cx + faceU*panel.s
			fy := panel.line + (spellTimerFaceY+spellTimerRowPitch*float64(row))*panel.s
			fRect := image.Rect(
				int(math.Round(fx-faceHalf)),
				int(math.Round(fy-faceHalf)),
				int(math.Round(fx+faceHalf)),
				int(math.Round(fy+faceHalf)),
			)
			blitView(faces[idx], fRect)
			for q := 0; q < 2; q++ {
				ix, iy := spellTimerIconXY(panel, isLeft, row, q)
				iRect := image.Rect(int(math.Round(ix)), int(math.Round(iy)), int(math.Round(ix))+iconN, int(math.Round(iy))+iconN)
				if idx < len(icons) {
					blitView(icons[idx][q], iRect)
				}
			}
		}
	}

	drawSide(enemyLeft, enemyOrder, enemyFaceViews, enemyIcons)
	drawSide(!enemyLeft, allyOrder, allyFaceViews, allyIcons)
	return MayhemPixelView{Pix: bgra, Stride: clientW * 4, Format: MayhemPixelBGRA, Bounds: image.Rect(0, 0, clientW, clientH)}
}

func makeR352LiveItems(ids ...int) spellTimerLiveItemSlots {
	out := spellTimerLiveItemSlots{Status: spellTimerLiveItemsValid}
	for _, id := range ids {
		out.Append(spellTimerLiveItemSlot{ItemID: id, Count: 1, HasCount: true})
	}
	return out
}

func r352IntPtr(v int) *int { return &v }

func makeR352Catalog() *spellTimerHasteCatalog {
	items := []spellTimerItemCatalogEntry{
		{ID: 1055, PriceTotal: r352IntPtr(450)},
		{ID: 3006, PriceTotal: r352IntPtr(1100)},
		{ID: 3078, PriceTotal: r352IntPtr(3333)},
		{ID: 3089, PriceTotal: r352IntPtr(3600)},
		{ID: 3158, PriceTotal: r352IntPtr(900)},
		{ID: 3171, PriceTotal: r352IntPtr(900)},
		{ID: 2003, PriceTotal: r352IntPtr(50)},
		{ID: 3340, PriceTotal: r352IntPtr(0)},
	}
	return buildSpellTimerHasteCatalog(items, nil)
}

type r352SessionHarness struct {
	clk            *fakeSpellTimerClock
	inp            *fakeSpellInputSource
	capr           *r352DualSideCapturer
	live           *r352LiveClientHook
	mgr            *spellTimerManager
	overlaysMu     sync.Mutex
	overlays       []*r352MovableFakeOverlay
	faceLoadsMu    sync.Mutex
	faceLoads      map[string]int
	enemyFaceViews []*MayhemPixelView
	allyFaceViews  []*MayhemPixelView
	enemyIconViews [][2]*MayhemPixelView
	allyIconViews  [][2]*MayhemPixelView
	panel          spellTimerPanel
	enemyLeft      bool
	clientW        int
	clientH        int
	defaultPlayers []spellTimerLivePlayer
}

func newR352SessionHarness(t *testing.T, equipEnabled bool, enemyLeft bool) *r352SessionHarness {
	return newR352SessionHarnessWithResolution(t, equipEnabled, enemyLeft, 1920, 1080)
}

func newR352SessionHarnessWithResolution(t *testing.T, equipEnabled bool, enemyLeft bool, clientW, clientH int) *r352SessionHarness {
	t.Helper()
	return newR352SessionHarnessWithRedraw(t, equipEnabled, enemyLeft, clientW, clientH, 30*time.Millisecond)
}

func newR352SessionHarnessWithRedraw(t *testing.T, equipEnabled, enemyLeft bool, clientW, clientH int, redraw time.Duration) *r352SessionHarness {
	t.Helper()
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{
		cx:   float64(clientW) / 2,
		line: spellTimerLineY * s0,
		s:    s0,
	}

	enemyChamps := []string{"Darius", "LeeSin", "Ahri", "Jinx", "Thresh"}
	allyChamps := []string{"Garen", "Vi", "Lux", "Ashe", "Leona"}

	faceTpls := make(map[string][]float32, 10)
	enemyFaceViews := make([]*MayhemPixelView, 5)
	allyFaceViews := make([]*MayhemPixelView, 5)
	for i, ch := range enemyChamps {
		tpl, v := buildR352DistinctFaceTemplate(i)
		faceTpls[ch] = tpl
		enemyFaceViews[i] = v
	}
	for i, ch := range allyChamps {
		tpl, v := buildR352DistinctFaceTemplate(5 + i)
		faceTpls[ch] = tpl
		allyFaceViews[i] = v
	}

	spellIcons := map[string]*MayhemPixelView{
		"SummonerFlash":    buildR352DistinctSpellIcon(0),
		"SummonerDot":      buildR352DistinctSpellIcon(1),
		"SummonerTeleport": buildR352DistinctSpellIcon(2),
		"SummonerHeal":     buildR352DistinctSpellIcon(3),
	}

	// 故意打乱接口 playerlist 数组顺序（与画布行序不同），验证绝不按数组顺序贴行
	players := []spellTimerLivePlayer{
		{RiotID: "Enemy4#CN1", Team: "CHAOS", ChampionKey: "Thresh", Level: 9, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}, ItemSlots: makeR352LiveItems(3158)},                // 900
		{RiotID: "Ally2#CN1", Team: "ORDER", ChampionKey: "Lux", Level: 10, RawSpells: [2]string{"SummonerFlash", "SummonerTeleport"}, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, ItemSlots: makeR352LiveItems(3089)},         // 3600
		{RiotID: "Enemy0#CN1", Team: "CHAOS", ChampionKey: "Darius", Level: 11, RawSpells: [2]string{"SummonerFlash", "SummonerTeleport"}, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, ItemSlots: makeR352LiveItems(3078)},     // 3333
		{RiotID: "Ally0#CN1", Team: "ORDER", ChampionKey: "Garen", Level: 11, RawSpells: [2]string{"SummonerFlash", "SummonerTeleport"}, Spells: [2]string{"SummonerFlash", "SummonerTeleport"}, ItemSlots: makeR352LiveItems(3078, 1055)}, // 3783
		{RiotID: "Enemy2#CN1", Team: "CHAOS", ChampionKey: "Ahri", Level: 10, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}, ItemSlots: makeR352LiveItems(3089)},                 // 3600
		{RiotID: "Ally4#CN1", Team: "ORDER", ChampionKey: "Leona", Level: 8, RawSpells: [2]string{"SummonerFlash", "SummonerDot"}, Spells: [2]string{"SummonerFlash", "SummonerDot"}, ItemSlots: makeR352LiveItems(3158)},                  // 900
		{RiotID: "Enemy1#CN1", Team: "CHAOS", ChampionKey: "LeeSin", Level: 10, RawSpells: [2]string{"SummonerFlash", "SummonerHeal"}, Spells: [2]string{"SummonerFlash", "SummonerHeal"}, ItemSlots: makeR352LiveItems(3006)},             // 1100
		{RiotID: "Ally1#CN1", Team: "ORDER", ChampionKey: "Vi", Level: 10, RawSpells: [2]string{"SummonerFlash", "SummonerHeal"}, Spells: [2]string{"SummonerFlash", "SummonerHeal"}, ItemSlots: makeR352LiveItems(3006)},                  // 1100
		{RiotID: "Enemy3#CN1", Team: "CHAOS", ChampionKey: "Jinx", Level: 9, RawSpells: [2]string{"SummonerFlash", "SummonerHeal"}, Spells: [2]string{"SummonerFlash", "SummonerHeal"}, ItemSlots: makeR352LiveItems(1055)},                // 450
		{RiotID: "Ally3#CN1", Team: "ORDER", ChampionKey: "Ashe", Level: 9, RawSpells: [2]string{"SummonerFlash", "SummonerHeal"}, Spells: [2]string{"SummonerFlash", "SummonerHeal"}, ItemSlots: makeR352LiveItems(1055)},                 // 450
	}

	// 注意 selectSpellTimerEnemies / selectSpellTimerAllies 会保留过滤后的顺序：
	// enemies: [0:Thresh, 1:Darius, 2:Ahri, 3:LeeSin, 4:Jinx]
	// allies:  [0:Lux, 1:Garen, 2:Leona, 3:Vi, 4:Ashe]
	// 我们让画布行序为：
	// 敌方行 0..4 = Darius(1), LeeSin(3), Ahri(2), Jinx(4), Thresh(0)
	// 己方行 0..4 = Garen(1), Vi(3), Lux(0), Ashe(4), Leona(2)
	enemyFaceByIdx := []*MayhemPixelView{enemyFaceViews[4], enemyFaceViews[0], enemyFaceViews[2], enemyFaceViews[1], enemyFaceViews[3]}
	allyFaceByIdx := []*MayhemPixelView{allyFaceViews[2], allyFaceViews[0], allyFaceViews[4], allyFaceViews[1], allyFaceViews[3]}
	enemyIconsByIdx := [][2]*MayhemPixelView{
		{spellIcons["SummonerFlash"], spellIcons["SummonerDot"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerTeleport"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerDot"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerHeal"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerHeal"]},
	}
	allyIconsByIdx := [][2]*MayhemPixelView{
		{spellIcons["SummonerFlash"], spellIcons["SummonerTeleport"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerTeleport"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerDot"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerHeal"]},
		{spellIcons["SummonerFlash"], spellIcons["SummonerHeal"]},
	}

	boardView := buildR352SyntheticBoardView(
		clientW, clientH, panel, enemyLeft,
		[]int{1, 3, 2, 4, 0},
		[]int{1, 3, 0, 4, 2},
		enemyFaceByIdx, allyFaceByIdx,
		enemyIconsByIdx, allyIconsByIdx,
	)

	clk := newFakeSpellTimerClock()
	inp := newFakeSpellInputSource()
	capr := &r352DualSideCapturer{
		winInfo: spellTimerWindowInfo{
			Found:      true,
			HWND:       0x2001,
			PID:        9001,
			Foreground: true,
			ClientRect: MayhemWindowRect{X: 100, Y: 50, W: clientW, H: clientH},
		},
		fullView: boardView,
	}
	live := &r352LiveClientHook{
		stats:   spellTimerGameStats{GameTime: 600},
		players: players,
	}

	h := &r352SessionHarness{
		clk:            clk,
		inp:            inp,
		capr:           capr,
		live:           live,
		faceLoads:      make(map[string]int),
		enemyFaceViews: enemyFaceByIdx,
		allyFaceViews:  allyFaceByIdx,
		enemyIconViews: enemyIconsByIdx,
		allyIconViews:  allyIconsByIdx,
		panel:          panel,
		enemyLeft:      enemyLeft,
		clientW:        clientW,
		clientH:        clientH,
		defaultPlayers: players,
	}

	mgr := newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:  func() bool { return true },
		Now:        clk.Now,
		QPC:        clk.QPC,
		LiveClient: live,
		NewCapturer: func() spellTimerCapturer {
			return capr
		},
		NewOverlay: func() spellTimerOverlay {
			h.overlaysMu.Lock()
			ov := &r352MovableFakeOverlay{id: len(h.overlays)}
			h.overlays = append(h.overlays, ov)
			h.overlaysMu.Unlock()
			return ov
		},
		NewRasterizer: func() spellTimerTextRasterizer {
			return spellTimerFakeRasterizer{}
		},
		StartInput: func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
			return inp, nil
		},
		QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		LoadChampionFace: func(championKey string, championID int64) ([]float32, bool) {
			h.faceLoadsMu.Lock()
			h.faceLoads[championKey]++
			h.faceLoadsMu.Unlock()
			tpl, ok := faceTpls[championKey]
			return tpl, ok
		},
		LoadSpellIcon: func(spellKey string) (*MayhemPixelView, bool) {
			v, ok := spellIcons[spellKey]
			return v, ok
		},
		LoadHasteCatalog: func(ctx context.Context) *spellTimerHasteCatalog {
			return makeR352Catalog()
		},
		LookupChampionID: func(championKey string) int64 {
			for i, ch := range append(append([]string(nil), enemyChamps...), allyChamps...) {
				if strings.EqualFold(ch, championKey) {
					return int64(100 + i)
				}
			}
			return 0
		},
		PlayerListRetryInterval: 5 * time.Millisecond,
		WindowProbeInterval:     5 * time.Millisecond,
		ClickAPITimeout:         500 * time.Millisecond,
		RedrawInterval:          redraw,
		ClockSyncInterval:       10 * time.Second,
		DragTrackInterval:       15 * time.Millisecond,
		DragLowFreqInterval:     30 * time.Millisecond,
		InitialLocateDelays:     []time.Duration{5 * time.Millisecond, 10 * time.Millisecond},
		NotchConfirmDelays:      []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond},
		EquipRefreshInterval:    1 * time.Second,
	})
	mgr.SetEnabledFlag(true)
	mgr.SetEquipmentFlag(equipEnabled)
	mgr.HandlePhase("InProgress", &spellTimerSessionMeta{
		GameID:                 55001,
		QueueID:                420,
		MapID:                  11,
		GameMode:               "CLASSIC",
		Elevated:               false,
		SelfIdentityCandidates: []string{"Ally0#CN1"},
	})
	h.mgr = mgr

	waitSpellTimerCondition(t, 2*time.Second, "session input ready", func() bool {
		mgr.mu.Lock()
		s := mgr.active
		mgr.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		ready := s.input != nil && s.tracker != nil
		s.mu.Unlock()
		return ready
	})
	return h
}

func (h *r352SessionHarness) session() *spellTimerSession {
	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	return h.mgr.active
}

func (h *r352SessionHarness) overlayCount() int {
	h.overlaysMu.Lock()
	defer h.overlaysMu.Unlock()
	return len(h.overlays)
}

func (h *r352SessionHarness) overlayAt(idx int) *r352MovableFakeOverlay {
	h.overlaysMu.Lock()
	defer h.overlaysMu.Unlock()
	if idx < 0 || idx >= len(h.overlays) {
		return nil
	}
	return h.overlays[idx]
}

func (h *r352SessionHarness) faceLoadCount(champ string) int {
	h.faceLoadsMu.Lock()
	defer h.faceLoadsMu.Unlock()
	return h.faceLoads[champ]
}

func (h *r352SessionHarness) equipOverlays() [spellTimerEquipBlockCount]*r352MovableFakeOverlay {
	var out [spellTimerEquipBlockCount]*r352MovableFakeOverlay
	s := h.session()
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.equip.blocks {
		if ov, ok := s.equip.blocks[i].overlay.(*r352MovableFakeOverlay); ok {
			out[i] = ov
		}
	}
	return out
}

func (h *r352SessionHarness) allEquipOverlaysVisible() bool {
	ovs := h.equipOverlays()
	for _, ov := range ovs {
		if ov == nil {
			return false
		}
		v, _, _, _, _, _, f := ov.State()
		if !v || f == nil {
			return false
		}
	}
	return true
}

func (h *r352SessionHarness) anyEquipOverlayVisible() bool {
	ovs := h.equipOverlays()
	for _, ov := range ovs {
		if ov == nil {
			continue
		}
		v, _, _, _, _, _, _ := ov.State()
		if v {
			return true
		}
	}
	return false
}

// TestR352EquipmentSettingsPersistenceAPIAndRollback 验证单字段持久化、旧偏好兼容、依赖计时开关、不隐式安装与存储失败回滚。
func TestR352EquipmentSettingsPersistenceAPIAndRollback(t *testing.T) {
	dir := t.TempDir()
	store := &localStore{root: dir}

	// 1. 旧偏好 JSON 缺少 equipment 字段时，默认读取为 false 且不破坏原字段
	legacyJSON := `{"schema":1,"values":{"lol-loot-theme":"dark"},"mayhemAssist":{"enabled":true,"augmentCards":true,"recommendBadge":true,"styleFitHint":true,"champSelectRoster":true,"champSelectPanel":true,"liveStyles":true,"autoWriteItemSets":false},"spellTimer":{"enabled":true}}`
	if err := os.WriteFile(filepath.Join(dir, "ui-preferences.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy prefs: %v", err)
	}
	got := store.spellTimerSettings()
	if !got.Enabled || got.Equipment {
		t.Fatalf("legacy prefs mismatch: got %+v, want Enabled=true Equipment=false", got)
	}

	// 2. 单字段修改 equipment 不改动 values、mayhemAssist 与 spellTimer.enabled
	if err := store.setSpellTimerEquipment(true); err != nil {
		t.Fatalf("setSpellTimerEquipment(true): %v", err)
	}
	got = store.spellTimerSettings()
	if !got.Enabled || !got.Equipment {
		t.Fatalf("after setSpellTimerEquipment(true): got %+v", got)
	}
	if err := store.setSpellTimerEnabled(false); err != nil {
		t.Fatalf("setSpellTimerEnabled(false): %v", err)
	}
	got = store.spellTimerSettings()
	if got.Enabled || !got.Equipment {
		t.Fatalf("setSpellTimerEnabled must not clobber equipment: got %+v", got)
	}
	store.mu.Lock()
	rawPrefs, err := store.readUIPreferencesLocked()
	store.mu.Unlock()
	if err != nil || rawPrefs.Values["lol-loot-theme"] != "dark" || !rawPrefs.MayhemAssist.Enabled {
		t.Fatalf("unrelated preferences corrupted: err=%v prefs=%+v", err, rawPrefs)
	}

	// 3. HTTP 接口：计时未开启时拒绝开启装备价值，绝不隐式开启计时或触发安装确认
	var installCalls atomic.Int32
	a := &app{storage: store}
	a.spellTimer = newSpellTimerManager(spellTimerRuntimeDeps{
		Supported:      func() bool { return true },
		QueryTaskState: func() spellInputTaskState { return spellInputTaskMissing },
		InstallTask: func(ctx context.Context) error {
			installCalls.Add(1)
			return nil
		},
	})
	a.spellTimer.SetEnabledFlag(false)
	a.spellTimer.SetEquipmentFlag(false)

	rec := httptest.NewRecorder()
	a.handleSpellTimerEquipment(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/equipment", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("enable equipment while timer off: got status %d, want 409", rec.Code)
	}
	if installCalls.Load() != 0 || a.spellTimer.IsEnabled() || a.spellTimer.IsEquipmentEnabled() {
		t.Fatalf("enable equipment must never implicitly enable timer or install helper")
	}

	// 4. 计时开启后允许开启装备价值并同步到 /api/spell-timer/status
	a.spellTimer.SetEnabledFlag(true)
	rec = httptest.NewRecorder()
	a.handleSpellTimerEquipment(rec, httptest.NewRequest(http.MethodPost, "/api/spell-timer/equipment", bytes.NewBufferString(`{"enabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable equipment while timer on: got status %d body=%s", rec.Code, rec.Body.String())
	}
	var st spellTimerStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Enabled || !st.Equipment || installCalls.Load() != 0 {
		t.Fatalf("unexpected status after enable equipment: %+v installCalls=%d", st, installCalls.Load())
	}

	// 5. 存储失败时必须回滚（内存状态不变）并返回 500
	resp, code := a.spellTimer.SetEquipment(false, func(bool) error { return errors.New("disk full") })
	if code != http.StatusInternalServerError || !resp.Equipment || !a.spellTimer.IsEquipmentEnabled() {
		t.Fatalf("persist failure must rollback equipment flag: code=%d resp=%+v mem=%v", code, resp, a.spellTimer.IsEquipmentEnabled())
	}
}

// TestR352EquipmentDisabledZeroOverhead 验证默认关闭时不加载己方模板、不建装备窗、不额外请求 playerlist。
func TestR352EquipmentDisabledZeroOverhead(t *testing.T) {
	h := newR352SessionHarness(t, false, true)
	defer h.mgr.Stop("test-done")

	// 首次按 Tab 定位
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "calibrated", func() bool {
		s := h.session()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calibrated
	})
	h.inp.Send(spellInputEvent{Kind: "tab", Down: false})
	time.Sleep(40 * time.Millisecond)

	// 再次快速开合与长按
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	time.Sleep(80 * time.Millisecond)
	h.inp.Send(spellInputEvent{Kind: "tab", Down: false})

	if h.overlayCount() != 1 {
		t.Fatalf("equipment disabled must not create extra overlays, got %d overlays", h.overlayCount())
	}
	if calls := h.live.PlayerCalls(); calls != 1 {
		t.Fatalf("equipment disabled must not fetch extra playerlist, got %d calls (want 1 startup call)", calls)
	}
	for _, ally := range []string{"Garen", "Vi", "Lux", "Ashe", "Leona"} {
		if n := h.faceLoadCount(ally); n != 0 {
			t.Fatalf("equipment disabled must not load ally template %s, got %d loads", ally, n)
		}
	}
	s := h.session()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.equip.fetchCount != 0 || s.equip.renderCount != 0 || s.equip.stripCaptures != 0 {
		t.Fatalf("equipment disabled expected zero counters, got fetch=%d render=%d strip=%d", s.equip.fetchCount, s.equip.renderCount, s.equip.stripCaptures)
	}
}

// TestR352EquipmentNoTimerCardIndependentAndExpiry 验证无计时卡独立展示、复用首次定位图匹配己方行、未知行隐藏与计时过期不隐藏经济窗口。
func TestR352EquipmentNoTimerCardIndependentAndExpiry(t *testing.T) {
	h := newR352SessionHarness(t, true, true)
	defer h.mgr.Stop("test-done")

	// 首次按 Tab：无任何计时卡，但应复用 foundView 或按需补截 1 次紧凑小条匹配己方行并显示四块独立内嵌穿透窗
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "all 4 equipment overlays visible and all 5 ally rows bound", func() bool {
		if !h.allEquipOverlaysVisible() {
			return false
		}
		s := h.session()
		s.mu.Lock()
		okRows := countSpellTimerKnownRows(s.equip.allyRows) == 5 && countSpellTimerKnownRows(s.layout.rows) == 5
		s.mu.Unlock()
		return okRows
	})

	s := h.session()
	s.mu.Lock()
	// 核验：己方 5 行应直接从 foundView 匹配成功（0 次额外小条抓屏）
	allyRows := s.equip.allyRows
	stripCaps := s.equip.stripCaptures
	enemyRows := s.layout.rows
	s.mu.Unlock()
	// 核验：阶段 1 局部图若未覆盖最右侧己方技能图标，最多按需补截 1 次紧凑己方小条（绝不额外全屏截图）
	if stripCaps > 1 {
		t.Fatalf("expected at most 1 on-demand ally strip capture, got %d", stripCaps)
	}
	for _, rc := range h.capr.Rects() {
		if rc.Dx() == h.clientW && rc.Dy() == h.clientH {
			t.Fatalf("unexpected full-screen capture during calibrated equipment flow: %v", rc)
		}
	}
	if countSpellTimerKnownRows(allyRows) != 5 || countSpellTimerKnownRows(enemyRows) != 5 {
		t.Fatalf("expected all 5 enemy and 5 ally rows bound, got enemy=%v ally=%v", enemyRows, allyRows)
	}

	// 验证双侧渲染输入严格按实际行顺序和阵营，而不是接口数组顺序
	s.mu.Lock()
	in, ok := s.buildEquipmentRenderInputLocked()
	s.mu.Unlock()
	if !ok {
		t.Fatalf("buildEquipmentRenderInputLocked returned false")
	}
	// enemyLeft=true -> 左侧为敌方 CHAOS(红)，右侧为己方 ORDER(蓝)
	if in.Left.Team != spellTimerEquipmentTeamRed || in.Right.Team != spellTimerEquipmentTeamBlue {
		t.Fatalf("team colors mismatch: left=%v right=%v", in.Left.Team, in.Right.Team)
	}
	// 敌方行 0 是 Darius(3333)，不是数组第 0 个 Thresh(900)
	if !in.Left.Rows[0].Valid || in.Left.Rows[0].Gold != 3333 {
		t.Fatalf("left row 0 expected Darius 3333, got %+v", in.Left.Rows[0])
	}
	// 己方行 0 是 Garen(3783)，不是数组第 0 个 Lux(3600)
	if !in.Right.Rows[0].Valid || in.Right.Rows[0].Gold != 3783 {
		t.Fatalf("right row 0 expected Garen 3783, got %+v", in.Right.Rows[0])
	}
	// 队伍合计：敌方 3333+1100+3600+450+900=9383；己方 3783+1100+3600+450+900=9833
	if !in.Left.Total.Valid || in.Left.Total.Gold != 9383 || !in.Right.Total.Valid || in.Right.Total.Gold != 9833 {
		t.Fatalf("team totals mismatch: left=%+v right=%+v", in.Left.Total, in.Right.Total)
	}

	// 验证未知行隐藏但队伍合计仍独立显示
	s.mu.Lock()
	savedRow2 := s.equip.allyRows[2]
	s.equip.allyRows[2] = -1
	inPartial, okPartial := s.buildEquipmentRenderInputLocked()
	s.equip.allyRows[2] = savedRow2
	s.mu.Unlock()
	if !okPartial || inPartial.Right.Rows[2].Valid || !inPartial.Right.Total.Valid || inPartial.Right.Total.Gold != 9833 {
		t.Fatalf("unknown row must hide personal value while keeping team total: row2=%+v total=%+v", inPartial.Right.Rows[2], inPartial.Right.Total)
	}

	// 添加一张敌方闪现计时卡并展示，然后推进时钟超过 300s 使其自然过期：
	// 最后一张计时卡缩回时，左右装备穿透窗必须保持独立可见！
	s.mu.Lock()
	s.applyGameTimeCalibrationLocked(600, 10_000_000)
	s.tracker.Record(1, "SummonerFlash", 600, 600, 10_000_000)
	s.mu.Unlock()

	s.renderAndShowOverlay()
	vTimer, _, _, _, _, _, _ := h.overlayAt(0).State()
	if !vTimer {
		t.Fatalf("expected timer overlay visible before expiry")
	}

	// 推进时钟越过过期时间（350s > 300s），等待 1s 维护 tick 自动缩回最后一张计时卡
	h.clk.Advance(350 * time.Second)
	waitSpellTimerCondition(t, 2*time.Second, "timer overlay hidden after expiry", func() bool {
		vt, _, _, _, _, _, _ := h.overlayAt(0).State()
		return !vt
	})
	if !h.allEquipOverlaysVisible() {
		t.Fatalf("expiring last timer card must keep all 4 equipment overlays visible")
	}
}

// TestR352EquipmentRapidToggleThrottleAndLateResponse 验证快速开合节流复用、松开取消在途请求、迟到结果不复活与静态无上传。
func TestR352EquipmentRapidToggleThrottleAndLateResponse(t *testing.T) {
	h := newR352SessionHarness(t, true, true)
	defer h.mgr.Stop("test-done")

	// 首次开 Tab 校准并拿第一份快照
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "first equip show", func() bool {
		return h.allEquipOverlaysVisible()
	})
	callsAfterFirst := h.live.PlayerCalls()

	// 快速开合 3 次（时钟未推进，远小于 1s 节流间隔）：应全部复用缓存，不发新 playerlist
	for i := 0; i < 3; i++ {
		h.inp.Send(spellInputEvent{Kind: "tab", Down: false})
		waitSpellTimerCondition(t, 1*time.Second, "equip hidden on tab up", func() bool {
			return !h.anyEquipOverlayVisible()
		})
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 1*time.Second, "equip reshown from cache", func() bool {
			return h.allEquipOverlaysVisible()
		})
	}
	if got := h.live.PlayerCalls(); got != callsAfterFirst {
		t.Fatalf("rapid tab toggles within 1s must reuse cache without refetch: before=%d after=%d", callsAfterFirst, got)
	}

	// 静态内容长按超过 1s 触发刷新，数据未变时四块均不应重复 Show 上传位图
	ovs := h.equipOverlays()
	var showsBeforeStatic [spellTimerEquipBlockCount]int
	for i, ov := range ovs {
		_, showsBeforeStatic[i], _, _, _, _, _ = ov.State()
	}
	h.clk.Advance(1500 * time.Millisecond)
	waitSpellTimerCondition(t, 2*time.Second, "1s tick static refresh", func() bool {
		return h.live.PlayerCalls() > callsAfterFirst
	})
	time.Sleep(40 * time.Millisecond)
	for i, ov := range ovs {
		_, showsAfterStatic, _, _, _, _, _ := ov.State()
		if showsAfterStatic != showsBeforeStatic[i] {
			t.Fatalf("static equipment block %d must not re-upload Show: before=%d after=%d", i, showsBeforeStatic[i], showsAfterStatic)
		}
	}

	// 松开 Tab 后推进时间，模拟慢响应迟到：释放后在途请求必须被取消且绝不复活四块窗口
	h.inp.Send(spellInputEvent{Kind: "tab", Down: false})
	waitSpellTimerCondition(t, 1*time.Second, "hidden before slow test", func() bool {
		return !h.anyEquipOverlayVisible()
	})

	h.clk.Advance(2 * time.Second)
	blockCh := make(chan struct{})
	enterCh := make(chan struct{})
	h.live.mu.Lock()
	h.live.blockNextPlayer = blockCh
	h.live.nextPlayerEnter = enterCh
	h.live.mu.Unlock()

	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	select {
	case <-enterCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for slow equipment fetch to start")
	}

	// 在途期间松开 Tab：立即取消请求并隐藏全部窗口
	h.inp.Send(spellInputEvent{Kind: "tab", Down: false})
	close(blockCh)
	time.Sleep(60 * time.Millisecond)

	if h.anyEquipOverlayVisible() {
		t.Fatalf("late response after tab up must never resurrect any equipment overlay")
	}
}

// TestR352EquipmentDragMoveAndRowSwapInvalidation 验证无计时卡拖动优先 Move、换行检测废弃旧绑定、失焦隐藏与关闭清理。
func TestR352EquipmentDragMoveAndRowSwapInvalidation(t *testing.T) {
	h := newR352SessionHarness(t, true, true)

	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "initial 4 equip blocks visible", func() bool {
		return h.allEquipOverlaysVisible()
	})

	// 1. 拖动平移面板（无计时卡）：基于当前已校准面板偏移 +80px,+40px，四块均优先 Move 不重画
	ovs := h.equipOverlays()
	var showsBeforeMove, movesBeforeMove [spellTimerEquipBlockCount]int
	var posBeforeMove [spellTimerEquipBlockCount]image.Point
	for i, ov := range ovs {
		_, showsBeforeMove[i], movesBeforeMove[i], _, _, posBeforeMove[i], _ = ov.State()
	}
	s := h.session()
	s.mu.Lock()
	movedPanel := s.layout.panel
	s.mu.Unlock()
	movedPanel.cx += 80
	movedPanel.line += 40
	if !s.moveEquipmentOverlaysToPanel(movedPanel) {
		t.Fatalf("expected moveEquipmentOverlaysToPanel to move overlays")
	}
	for i, ov := range ovs {
		_, showsAfterMove, movesAfterMove, _, _, posAfterMove, _ := ov.State()
		if showsAfterMove != showsBeforeMove[i] || movesAfterMove <= movesBeforeMove[i] {
			t.Fatalf("block %d drag move must use Move without Show: shows %d->%d moves %d->%d",
				i, showsBeforeMove[i], showsAfterMove, movesBeforeMove[i], movesAfterMove)
		}
		if posAfterMove.X-posBeforeMove[i].X != 80 || posAfterMove.Y-posBeforeMove[i].Y != 40 {
			t.Fatalf("block %d unexpected moved position delta: before=%v after=%v", i, posBeforeMove[i], posAfterMove)
		}
	}

	// 2. 模拟玩家在记分板上拖拽换位：互换己方行 0 与行 1（Garen <-> Vi）并互换敌方行 0 与行 1（Darius <-> LeeSin）
	swappedView := buildR352SyntheticBoardView(
		h.clientW, h.clientH, h.panel, h.enemyLeft,
		[]int{3, 1, 2, 4, 0}, // 敌方行 0/1 互换
		[]int{3, 1, 0, 4, 2}, // 己方行 0/1 互换
		h.enemyFaceViews, h.allyFaceViews,
		h.enemyIconViews, h.allyIconViews,
	)
	h.capr.SetFullView(swappedView)
	// 面板内非图标区左键点击触发换位核验标记
	s.mu.Lock()
	s.invalidateEquipmentBindingsLocked(false)
	seq := s.tabSeq
	gen := s.equip.gen
	s.mu.Unlock()

	s.verifyEquipmentRowsIfNeeded(seq, gen)
	s.mu.Lock()
	inAfterSwap, okSwap := s.buildEquipmentRenderInputLocked()
	s.mu.Unlock()
	if !okSwap {
		t.Fatalf("buildEquipmentRenderInputLocked failed after swap")
	}
	// 互换后敌方行 0 应变为 LeeSin(1100)，己方行 0 应变为 Vi(1100)
	if !inAfterSwap.Left.Rows[0].Valid || inAfterSwap.Left.Rows[0].Gold != 1100 {
		t.Fatalf("enemy row 0 after swap expected LeeSin 1100, got %+v", inAfterSwap.Left.Rows[0])
	}
	if !inAfterSwap.Right.Rows[0].Valid || inAfterSwap.Right.Rows[0].Gold != 1100 {
		t.Fatalf("ally row 0 after swap expected Vi 1100, got %+v", inAfterSwap.Right.Rows[0])
	}

	// 3. 失焦时自动隐藏全部四块装备穿透窗
	h.capr.SetForeground(false)
	s.onMaintenanceForegroundCheck()
	if h.anyEquipOverlayVisible() {
		t.Fatalf("losing foreground must hide all 4 equipment overlays")
	}

	// 4. 关闭装备价值开关：全部四块原生窗口必须 Close 并释放渲染器与模板
	h.mgr.SetEquipmentFlag(false)
	for i, ov := range ovs {
		_, _, _, _, closed, _, _ := ov.State()
		if !closed {
			t.Fatalf("disabling equipment must close native overlay block %d", i)
		}
	}
	s.mu.Lock()
	leaked := s.equip.renderer != nil || len(s.equip.allyTemplates) != 0 || s.equip.hasSnapshot
	s.mu.Unlock()
	if leaked {
		t.Fatalf("disabling equipment left renderer/templates/snapshot unreleased")
	}

	h.mgr.Stop("test-done")
}

// TestR352EquipmentSlowFetchDoesNotBlockClickSnapshot 验证装备价值慢请求绝不阻塞敌方技能点击，点击使用自身最新施放快照。
func TestR352EquipmentSlowFetchDoesNotBlockClickSnapshot(t *testing.T) {
	h := newR352SessionHarness(t, true, true)
	defer h.mgr.Stop("test-done")

	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 2*time.Second, "calibrated and initial 4 equip blocks shown", func() bool {
		return h.allEquipOverlaysVisible()
	})

	// 推进时钟后让下一次装备拉取卡住，同时在点击时返回带有 3158 明朗之靴的最新玩家列表
	h.clk.Advance(2 * time.Second)
	equipStarted := make(chan struct{})
	equipRelease := make(chan struct{})
	var firstSlowUsed atomic.Bool
	h.live.mu.Lock()
	h.live.onPlayerListCall = func(ctx context.Context, callIdx int) ([]spellTimerLivePlayer, error, bool) {
		if firstSlowUsed.CompareAndSwap(false, true) {
			close(equipStarted)
			select {
			case <-ctx.Done():
				return nil, ctx.Err(), true
			case <-equipRelease:
				return h.defaultPlayers, nil, true
			}
		}
		// 点击快照返回：给 Darius 加上 3158（召唤师技能急速 10）
		updated := append([]spellTimerLivePlayer(nil), h.defaultPlayers...)
		for i := range updated {
			if updated[i].ChampionKey == "Darius" {
				updated[i].Items = []int{3158}
				updated[i].ItemSlots = makeR352LiveItems(3158)
			}
		}
		return updated, nil, true
	}
	h.live.mu.Unlock()

	s := h.session()
	s.mu.Lock()
	seq := s.tabSeq
	s.mu.Unlock()
	s.triggerEquipmentFetch(seq)

	select {
	case <-equipStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("equipment slow fetch did not start")
	}

	// 装备慢请求仍在阻塞中，立即左键点击敌方行 0（Darius）槽 0（SummonerFlash）
	ix, iy := spellTimerIconXY(h.panel, h.enemyLeft, 0, 0)
	clickX := h.capr.winInfo.ClientRect.X + int(math.Round(ix+spellTimerIconSize*h.panel.s/2))
	clickY := h.capr.winInfo.ClientRect.Y + int(math.Round(iy+spellTimerIconSize*h.panel.s/2))
	nowQPC, _ := h.clk.QPC()
	h.inp.Send(spellInputEvent{
		Kind:     "click",
		Button:   "left",
		X:        clickX,
		Y:        clickY,
		ClickQPC: nowQPC,
		TabQPC:   nowQPC,
	})

	// 点击必须在装备请求仍阻塞的情况下独立完成并记录（证明点击不等慢经济请求）
	waitSpellTimerCondition(t, 2*time.Second, "click recorded while equip fetch blocked", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.clickRecorded >= 1
	})

	close(equipRelease)
}

// TestR352EquipmentRuntimeEmbeddedFourBlockEndToEnd 端到端验证记分板内嵌四块装备价值浮层接入规范：
// 覆盖 4:3 无卡四块落点、16:10 无卡/单列/双列/末卡消失完全不触发装备重绘查询或移位且与计时卡 0 重叠、
// 16:9 双列并存与拖动贴边裁剪/拖回恢复。
func TestR352EquipmentRuntimeEmbeddedFourBlockEndToEnd(t *testing.T) {
	// 辅助：获取当前会话计时卡窗和四块装备窗。
	getOverlays := func(s *spellTimerSession) (timerOv *r352MovableFakeOverlay, blocks [spellTimerEquipBlockCount]*r352MovableFakeOverlay) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ov, ok := s.overlay.(*r352MovableFakeOverlay); ok {
			timerOv = ov
		}
		for i := range s.equip.blocks {
			if ov, ok := s.equip.blocks[i].overlay.(*r352MovableFakeOverlay); ok {
				blocks[i] = ov
			}
		}
		return timerOv, blocks
	}

	// 辅助：由原生窗口实际屏幕坐标 lastPos 与客户区原点还原当前真实客户区矩形（兼容 Move 仅平移不替换 frame.Rect 的语义）。
	overlayClientRect := func(s *spellTimerSession, ov *r352MovableFakeOverlay) (bool, image.Rectangle) {
		if ov == nil {
			return false, image.Rectangle{}
		}
		visible, _, _, _, _, pos, frame := ov.State()
		if !visible || frame == nil {
			return false, image.Rectangle{}
		}
		s.mu.Lock()
		origin := image.Pt(s.lastClientRect.X, s.lastClientRect.Y)
		s.mu.Unlock()
		minPt := pos.Sub(origin)
		return true, image.Rect(minPt.X, minPt.Y, minPt.X+frame.Width, minPt.Y+frame.Height)
	}

	// 1. 4:3 (1600x1200) 无计时卡有值：四块内嵌浮层全部可见、全在屏幕内且落点符合记分板内嵌坐标规范。
	t.Run("4_3_embedded_four_blocks_visible", func(t *testing.T) {
		h := newR352SessionHarnessWithResolution(t, true, false, 1600, 1200)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})

		waitSpellTimerCondition(t, 3*time.Second, "4:3 all 4 equipment blocks visible", func() bool {
			return h.allEquipOverlaysVisible()
		})

		_, blocks := getOverlays(s)
		screen := image.Rect(0, 0, 1600, 1200)
		var rects [spellTimerEquipBlockCount]image.Rectangle
		for i, ov := range blocks {
			vis, rc := overlayClientRect(s, ov)
			if !vis || !rc.In(screen) {
				t.Fatalf("4:3 block %d invalid or out of screen: vis=%v rect=%v", i, vis, rc)
			}
			rects[i] = rc
		}
		// 核验四块两两互不重叠，且个人列中心对齐左右七格装备栏上方、总额位于统计行两端。
		for i := 0; i < int(spellTimerEquipBlockCount); i++ {
			for j := i + 1; j < int(spellTimerEquipBlockCount); j++ {
				if rects[i].Overlaps(rects[j]) {
					t.Fatalf("4:3 block %d overlaps block %d: %v vs %v", i, j, rects[i], rects[j])
				}
			}
		}
		s.mu.Lock()
		actualPanel := s.layout.panel
		s.mu.Unlock()
		wantLeftMinX := int(math.Round(spellTimerEquipPersonalOuterEdgeX(actualPanel, true)))
		wantRightMaxX := int(math.Round(spellTimerEquipPersonalOuterEdgeX(actualPanel, false)))
		gotLeftMinX := rects[spellTimerEquipBlockLeft].Min.X
		gotRightMaxX := rects[spellTimerEquipBlockRight].Max.X
		if math.Abs(float64(gotLeftMinX-wantLeftMinX)) > 1 || math.Abs(float64(gotRightMaxX-wantRightMaxX)) > 1 {
			t.Fatalf("4:3 personal columns outer-edge misaligned: got=(L.MinX=%d,R.MaxX=%d) want=(%d,%d)", gotLeftMinX, gotRightMaxX, wantLeftMinX, wantRightMaxX)
		}
	})

	// 2. 16:10 (1920x1200)：无卡 -> 单列 -> 多行单列 + 金额变化 -> 双列 -> 末卡消失。
	// 计时卡增减/单双列/归零绝不触发任何装备重绘、查询或移位；四块内嵌与单/双列计时卡全程 0 重叠。
	t.Run("16_10_timer_changes_never_affect_embedded_equipment", func(t *testing.T) {
		h := newR352SessionHarnessWithResolution(t, true, false, 1920, 1200)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})

		waitSpellTimerCondition(t, 4*time.Second, "16:10 all 4 equipment blocks visible", func() bool {
			return h.allEquipOverlaysVisible()
		})

		_, blocks := getOverlays(s)
		var baseRects [spellTimerEquipBlockCount]image.Rectangle
		var baseShows, baseMoves [spellTimerEquipBlockCount]int
		for i, ov := range blocks {
			_, baseRects[i] = overlayClientRect(s, ov)
			_, baseShows[i], baseMoves[i], _, _, _, _ = ov.State()
		}
		s.mu.Lock()
		renderCountBefore := s.equip.renderCount
		fetchCountBefore := s.equip.fetchCount
		s.mu.Unlock()

		// 首次加卡（单列：敌方第 0 行记闪现）
		qpc, _ := h.clk.QPC()
		s.mu.Lock()
		s.applyGameTimeCalibrationLocked(600, qpc)
		enemy0ID := s.layout.rows[0]
		enemy1ID := s.layout.rows[1]
		out0 := s.tracker.Record(enemy0ID, "SummonerFlash", 600, 600, qpc)
		s.mu.Unlock()
		if out0 != spellTimerOutcomeRecorded {
			t.Fatalf("record flash on enemy0 failed: %v", out0)
		}
		s.renderAndShowOverlay()

		// 升级双列（同一敌方第 0 行追加任务传送 + 第 1 行闪现）
		s.mu.Lock()
		out1 := s.tracker.Record(enemy1ID, "SummonerFlash", 600, 600, qpc)
		outDual := s.tracker.Record(enemy0ID, spellTimerKeyQuestTeleport, 600, 600, qpc)
		s.mu.Unlock()
		if out1 != spellTimerOutcomeRecorded || outDual != spellTimerOutcomeRecorded {
			t.Fatalf("record dual-col spells failed: %v / %v", out1, outDual)
		}
		s.renderAndShowOverlay()

		timerOv, blocks := getOverlays(s)
		tv, tRect := overlayClientRect(s, timerOv)
		if !tv {
			t.Fatalf("16:10 dual-col timer card must be visible")
		}
		// 四块内嵌与双列计时卡并存 0 重叠，且计时卡增删/变列期间零装备重绘/查询/Show/Move。
		s.mu.Lock()
		renderCountAfterDual := s.equip.renderCount
		fetchCountAfterDual := s.equip.fetchCount
		s.mu.Unlock()
		if renderCountAfterDual != renderCountBefore || fetchCountAfterDual != fetchCountBefore {
			t.Fatalf("timer card changes must not trigger equipment render or fetch: render %d->%d fetch %d->%d",
				renderCountBefore, renderCountAfterDual, fetchCountBefore, fetchCountAfterDual)
		}
		for i, ov := range blocks {
			vis, rc := overlayClientRect(s, ov)
			_, sh, mv, _, _, _, _ := ov.State()
			if !vis || rc != baseRects[i] || sh != baseShows[i] || mv != baseMoves[i] {
				t.Fatalf("16:10 block %d moved/redrew on timer change: vis=%v rect %v->%v shows %d->%d moves %d->%d",
					i, vis, baseRects[i], rc, baseShows[i], sh, baseMoves[i], mv)
			}
			if rc.Overlaps(tRect) {
				t.Fatalf("16:10 dual-col timer overlaps embedded block %d: block=%v timer=%v", i, rc, tRect)
			}
		}

		// 末卡消失（取消全部计时卡并刷新）：计时卡隐藏，四块内嵌保持原位且不触发重绘或移位。
		s.mu.Lock()
		s.tracker.Cancel(enemy0ID, "SummonerFlash", 0)
		s.tracker.Cancel(enemy0ID, spellTimerKeyQuestTeleport, 0)
		s.tracker.Cancel(enemy1ID, "SummonerFlash", 0)
		s.mu.Unlock()
		s.renderAndShowOverlay()

		tv3, _ := overlayClientRect(s, timerOv)
		if tv3 {
			t.Fatalf("timer overlay should hide after last card disappears")
		}
		s.mu.Lock()
		renderCountAfterClear := s.equip.renderCount
		fetchCountAfterClear := s.equip.fetchCount
		s.mu.Unlock()
		if renderCountAfterClear != renderCountBefore || fetchCountAfterClear != fetchCountBefore {
			t.Fatalf("clearing last timer card must not trigger equipment render or fetch: render %d->%d fetch %d->%d",
				renderCountBefore, renderCountAfterClear, fetchCountBefore, fetchCountAfterClear)
		}
		for i, ov := range blocks {
			vis, rc := overlayClientRect(s, ov)
			if !vis || rc != baseRects[i] {
				t.Fatalf("16:10 block %d changed after timer cleared: vis=%v rect %v->%v", i, vis, baseRects[i], rc)
			}
		}

		// 金额变化（+450 金币）仅重绘，不引起水平横跳。
		updatedPlayers := append([]spellTimerLivePlayer(nil), h.defaultPlayers...)
		for i := range updatedPlayers {
			if updatedPlayers[i].ChampionKey == "Darius" {
				updatedPlayers[i].ItemSlots = makeR352LiveItems(3078, 1055)
			}
		}
		h.live.SetPlayers(updatedPlayers)
		h.clk.Advance(1500 * time.Millisecond)
		s.mu.Lock()
		seq := s.tabSeq
		s.mu.Unlock()
		s.onEquipmentMaintenanceTick(seq)
		waitSpellTimerCondition(t, 2*time.Second, "16:10 refreshed gold applied", func() bool {
			return h.live.PlayerCalls() >= 2
		})
		s.renderAndShowCurrentEquipmentOverlays()
		for i, ov := range blocks {
			_, rc := overlayClientRect(s, ov)
			if rc.Min.X != baseRects[i].Min.X || rc.Max.X != baseRects[i].Max.X {
				t.Fatalf("16:10 gold change caused block %d horizontal jitter: %v->%v", i, baseRects[i], rc)
			}
		}
	})

	// 3. 16:9 (1920x1080)：双列计时卡并存 0 重叠 + 拖动至右边缘贴边裁剪右侧总额 + 拖回居中四块完整恢复。
	t.Run("16_9_dual_col_and_drag_edge_recovery", func(t *testing.T) {
		h := newR352SessionHarnessWithResolution(t, true, false, 1920, 1080)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})

		waitSpellTimerCondition(t, 3*time.Second, "16:9 all 4 equipment blocks visible", func() bool {
			return h.allEquipOverlaysVisible()
		})

		// 切到双列（闪现 + 任务传送），原计时卡与四块内嵌 0 重叠。
		qpc, _ := h.clk.QPC()
		s.mu.Lock()
		s.applyGameTimeCalibrationLocked(600, qpc)
		enemy0ID := s.layout.rows[0]
		outA := s.tracker.Record(enemy0ID, "SummonerFlash", 600, 600, qpc)
		outB := s.tracker.Record(enemy0ID, spellTimerKeyQuestTeleport, 600, 600, qpc)
		s.mu.Unlock()
		if outA != spellTimerOutcomeRecorded || outB != spellTimerOutcomeRecorded {
			t.Fatalf("16:9 record dual-col spells failed: %v / %v", outA, outB)
		}
		s.renderAndShowOverlay()

		timerOv, blocks := getOverlays(s)
		tv, tRect := overlayClientRect(s, timerOv)
		if !tv {
			t.Fatalf("16:9 dual-col timer card must be visible")
		}
		for i, ov := range blocks {
			vis, rc := overlayClientRect(s, ov)
			if !vis || rc.Overlaps(tRect) {
				t.Fatalf("16:9 dual-col block %d invalid or overlaps timer: vis=%v block=%v timer=%v", i, vis, rc, tRect)
			}
		}

		// 拖动面板至右边缘使右侧总额越界隐藏，左侧与个人列保持可见且不遮挡计时卡。
		s.mu.Lock()
		basePanel := s.layout.panel
		rightEdgePanel := basePanel
		rightEdgePanel.cx = float64(h.clientW) - 620*basePanel.s
		s.layout.panel = rightEdgePanel
		s.mu.Unlock()
		s.moveEquipmentOverlaysToPanel(rightEdgePanel)
		s.alignOverlayAfterSettle(rightEdgePanel)

		tvEdge, _ := overlayClientRect(s, timerOv)
		visRT, _ := overlayClientRect(s, blocks[spellTimerEquipBlockRightTotal])
		visLT, _ := overlayClientRect(s, blocks[spellTimerEquipBlockLeftTotal])
		visL, _ := overlayClientRect(s, blocks[spellTimerEquipBlockLeft])
		if !tvEdge {
			t.Fatalf("timer card must remain visible at right edge")
		}
		if visRT {
			t.Fatalf("right total block must hide when dragged past right edge")
		}
		if !visLT || !visL {
			t.Fatalf("left blocks should remain visible at right edge: left=%v leftTotal=%v", visL, visLT)
		}

		// 拖回居中：四块全部恢复显示且与双列计时卡 0 重叠。
		s.mu.Lock()
		s.layout.panel = basePanel
		s.mu.Unlock()
		s.alignOverlayAfterSettle(basePanel)

		tvBack, tBackRect := overlayClientRect(s, timerOv)
		if !tvBack {
			t.Fatalf("timer card must remain visible after dragging back to center")
		}
		_, blocks = getOverlays(s)
		for i, ov := range blocks {
			vis, rc := overlayClientRect(s, ov)
			if !vis || rc.Overlaps(tBackRect) {
				t.Fatalf("dragging back to center block %d invalid or overlaps timer: vis=%v block=%v timer=%v", i, vis, rc, tBackRect)
			}
		}
	})
}

// TestR352EquipmentRuntimeInitialLocateBlocksMaintenanceTick 回归验证：
// 首次定位在 calibrated=true 与 locating=false 之间的窗口内，维护 tick 不得抢跑行补验、条带截图、装备查询或渲染；
// 释放后同一 Tab 应仅经由 runInitialLocate->onEquipmentTabDown 完成 1 次 fetch、0 条带截图且四块正常首显，
// 并在定位结束后仍能随假时钟推进正常触发维护刷新。
func TestR352EquipmentRuntimeInitialLocateBlocksMaintenanceTick(t *testing.T) {
	h := newR352SessionHarnessWithResolution(t, true, false, 1920, 1200)
	defer h.mgr.Stop("test-done")

	s := h.session()
	player_calls_before := h.live.PlayerCalls()

	// 在输入就绪后、首次按 Tab 前加锁 faceLoadsMu，使 runInitialLocate 在置 calibrated=true 后
	// 卡在 matchAllyRowsFromView -> ensureAllyTemplatesLoaded -> LoadChampionFace 的 locating 窗口。
	face_gate_locked := true
	h.faceLoadsMu.Lock()
	defer func() {
		// 异常路径先释放门控再由外层 defer 执行 mgr.Stop，防止 runInitialLocate 永久阻塞。
		if face_gate_locked {
			h.faceLoadsMu.Unlock()
			face_gate_locked = false
		}
	}()

	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})

	var tab_seq uint64
	waitSpellTimerCondition(t, 4*time.Second, "initial locate paused in calibrated && locating window", func() bool {
		s.mu.Lock()
		in_window := s.tabDown && s.calibrated && s.locating
		if in_window {
			tab_seq = s.tabSeq
		}
		s.mu.Unlock()
		return in_window
	})

	// 处于 calibrated && locating 窗口时，手动触发真实维护 tick，不得抢先发起任何装备查询、行补验、条带截图或渲染。
	s.onEquipmentMaintenanceTick(tab_seq)

	s.mu.Lock()
	fetch_during_locate := s.equip.fetchCount
	fetch_in_flight_during_locate := s.equip.fetchInFlight
	row_verify_in_flight_during_locate := s.equip.rowVerifyInFlight
	strip_captures_during_locate := s.equip.stripCaptures
	render_during_locate := s.equip.renderCount
	has_snap_during_locate := s.equip.hasSnapshot
	s.mu.Unlock()

	if fetch_during_locate != 0 || fetch_in_flight_during_locate || row_verify_in_flight_during_locate ||
		strip_captures_during_locate != 0 || render_during_locate != 0 || has_snap_during_locate ||
		h.live.PlayerCalls() != player_calls_before || h.anyEquipOverlayVisible() {
		t.Fatalf("maintenance tick must not preempt initial locate: fetch=%d fetchInFlight=%v rowVerifyInFlight=%v stripCaptures=%d render=%d hasSnap=%v playerCalls=%d->%d anyVisible=%v",
			fetch_during_locate, fetch_in_flight_during_locate, row_verify_in_flight_during_locate,
			strip_captures_during_locate, render_during_locate, has_snap_during_locate,
			player_calls_before, h.live.PlayerCalls(), h.anyEquipOverlayVisible())
	}

	// 释放头像加载门控，同一 Tab 应由 runInitialLocate 正常完成己方匹配与首次装备显示。
	h.faceLoadsMu.Unlock()
	face_gate_locked = false

	waitSpellTimerCondition(t, 4*time.Second, "initial locate finished and all 4 equipment blocks visible", func() bool {
		s.mu.Lock()
		ready := !s.locating && s.calibrated && s.tabDown && s.tabSeq == tab_seq &&
			s.equip.hasSnapshot && !s.equip.fetchInFlight && !s.equip.rowVerifyInFlight
		s.mu.Unlock()
		return ready && h.allEquipOverlaysVisible()
	})

	s.mu.Lock()
	fetch_after_first := s.equip.fetchCount
	strip_after_first := s.equip.stripCaptures
	render_after_first := s.equip.renderCount
	ally_valid := s.equip.allyRowsValid
	ally_need_verify := s.equip.allyRowsNeedVerify
	enemy_trusted := s.equip.enemyRowsTrusted
	enemy_need_verify := s.equip.enemyRowsNeedVerify
	base_chaos_total, base_chaos_ok := s.equip.snapshot.TeamTotal("CHAOS")
	s.mu.Unlock()

	if fetch_after_first != 1 || strip_after_first != 0 || render_after_first != 1 ||
		h.live.PlayerCalls() != player_calls_before+1 ||
		!ally_valid || ally_need_verify || !enemy_trusted || enemy_need_verify || !base_chaos_ok {
		t.Fatalf("initial locate first show unexpected state: fetch=%d strip=%d render=%d playerCalls=%d->%d ally=(valid:%v,need:%v) enemy=(trusted:%v,need:%v) chaosOK=%v",
			fetch_after_first, strip_after_first, render_after_first,
			player_calls_before, h.live.PlayerCalls(),
			ally_valid, ally_need_verify, enemy_trusted, enemy_need_verify, base_chaos_ok)
	}

	// 定位完毕后，推进假时钟并更新装备数据，维护 tick 必须仍能正常触发刷新并更新快照。
	updated_players := append([]spellTimerLivePlayer(nil), h.defaultPlayers...)
	for i := range updated_players {
		if updated_players[i].RiotID == "Enemy0#CN1" {
			updated_players[i].ItemSlots = makeR352LiveItems(3078, 1055) // 增加 450 金币
		}
	}
	h.live.SetPlayers(updated_players)
	h.clk.Advance(2 * time.Second)
	s.onEquipmentMaintenanceTick(tab_seq)

	waitSpellTimerCondition(t, 4*time.Second, "maintenance tick refreshes after initial locate", func() bool {
		s.mu.Lock()
		refreshed := s.equip.fetchCount >= 2 && !s.equip.fetchInFlight && s.equip.renderCount >= 2
		total, ok := s.equip.snapshot.TeamTotal("CHAOS")
		s.mu.Unlock()
		return refreshed && ok && total == base_chaos_total+450
	})

	s.mu.Lock()
	strip_after_refresh := s.equip.stripCaptures
	s.mu.Unlock()
	if strip_after_refresh != 0 {
		t.Fatalf("post-locate maintenance refresh must not trigger extra strip captures: got %d", strip_after_refresh)
	}
}

// BenchmarkR352EquipmentRuntimeScenarios 用于 P6 采集四块静态命中、平移 Move、开合渲染的耗时与分配数据。
func BenchmarkR352EquipmentRuntimeScenarios(b *testing.B) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}
	input := spellTimerEquipmentInput{
		Left: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamRed,
			Total: spellTimerEquipmentValue{Gold: 14500, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 3333, Valid: true},
				{Gold: 2900, Valid: true},
				{Gold: 3600, Valid: true},
				{Gold: 3200, Valid: true},
				{Gold: 1467, Valid: true},
			},
		},
		Right: spellTimerEquipmentColumn{
			Team:  spellTimerEquipmentTeamBlue,
			Total: spellTimerEquipmentValue{Gold: 15200, Valid: true},
			Rows: [5]spellTimerEquipmentValue{
				{Gold: 3783, Valid: true},
				{Gold: 3100, Valid: true},
				{Gold: 3600, Valid: true},
				{Gold: 3317, Valid: true},
				{Gold: 1400, Valid: true},
			},
		},
	}
	rast := spellTimerFakeRasterizer{}

	b.Run("StaticHit_ZeroAlloc", func(b *testing.B) {
		rend := newSpellTimerEquipmentRenderer()
		_ = rend.Render(panel, clientW, clientH, input, rast)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := rend.Render(panel, clientW, clientH, input, rast)
			if !res.Left.Reused || res.Left.Moved || !res.Right.Reused || res.Right.Moved ||
				!res.LeftTotal.Reused || res.LeftTotal.Moved || !res.RightTotal.Reused || res.RightTotal.Moved {
				b.Fatalf("expected all 4 blocks static reuse hit")
			}
		}
	})

	b.Run("PanMove_ReuseBGRA", func(b *testing.B) {
		rend := newSpellTimerEquipmentRenderer()
		_ = rend.Render(panel, clientW, clientH, input, rast)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := panel
			if i%2 == 0 {
				p.cx += 24
			} else {
				p.cx -= 24
			}
			res := rend.Render(p, clientW, clientH, input, rast)
			if !res.Left.Reused || !res.Left.Moved || !res.LeftTotal.Reused || !res.LeftTotal.Moved {
				b.Fatalf("expected moved reuse")
			}
		}
	})

	b.Run("ValueUpdate_Rerender", func(b *testing.B) {
		rend := newSpellTimerEquipmentRenderer()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			in := input
			in.Left.Rows[0].Gold = 3000 + (i % 500)
			in.Left.Total.Gold = 14167 + (i % 500)
			res := rend.Render(panel, clientW, clientH, in, rast)
			if res.Left.Frame == nil || res.Right.Frame == nil || res.LeftTotal.Frame == nil || res.RightTotal.Frame == nil {
				b.Fatalf("expected non-nil frames")
			}
		}
	})
}
