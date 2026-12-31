package main

import (
	"bytes"
	"context"
	"image"
	"math"
	"sync"
	"testing"
	"time"
)

// r352TextSensitiveRasterizer 在保持与 spellTimerFakeRasterizer 相同字号/度量宽高的前提下，
// 将文本内容编码到 alpha 图案中，使同长度不同金额（如 3,000 vs 3,111）产生不同像素。
type r352TextSensitiveRasterizer struct{}

func (r352TextSensitiveRasterizer) Measure(text string, style spellTimerTextStyle) (int, int) {
	return spellTimerFakeRasterizer{}.Measure(text, style)
}

func (r352TextSensitiveRasterizer) Rasterize(text string, style spellTimerTextStyle) ([]byte, int, int) {
	alpha, w, h := spellTimerFakeRasterizer{}.Rasterize(text, style)
	if w <= 0 || h <= 0 || len(alpha) == 0 || len(text) == 0 {
		return alpha, w, h
	}
	out := append([]byte(nil), alpha...)
	for i := 0; i < len(text); i++ {
		idx := (i*7 + int(text[i])) % len(out)
		v := byte(120 + (int(text[i])*13+i*17)%135)
		out[idx] = v
	}
	return out, w, h
}

func makeR352RenderOrderCatalog() *spellTimerHasteCatalog {
	items := []spellTimerItemCatalogEntry{
		{ID: 3001, PriceTotal: r352IntPtr(3000)},
		{ID: 3002, PriceTotal: r352IntPtr(3111)},
		{ID: 3003, PriceTotal: r352IntPtr(4500)},
	}
	return buildSpellTimerHasteCatalog(items, nil)
}

func buildR352RenderOrderSnapshot(allies, enemies []spellTimerLivePlayer, itemID int) spellTimerEquipmentSnapshot {
	players := make([]spellTimerLivePlayer, 0, len(allies)+len(enemies))
	for _, p := range allies {
		cp := p
		cp.ItemSlots = makeR352LiveItems(itemID)
		players = append(players, cp)
	}
	for _, p := range enemies {
		cp := p
		cp.ItemSlots = makeR352LiveItems(itemID)
		players = append(players, cp)
	}
	return buildSpellTimerEquipmentSnapshot(players, makeR352RenderOrderCatalog())
}

// newR352RenderOrderTestSession 构造轻量级、确定性的四块内嵌装备渲染顺序测试会话，不启动外部抓屏或网络协程。
func newR352RenderOrderTestSession(
	clientW, clientH int,
	panel spellTimerPanel,
	newOverlay func() spellTimerOverlay,
) *spellTimerSession {
	ctx, cancel := context.WithCancel(context.Background())

	allies := make([]spellTimerLivePlayer, 5)
	enemies := make([]spellTimerLivePlayer, 5)
	tracked := make([]spellTimerTrackedEnemy, 5)
	for i := 0; i < 5; i++ {
		allyKey := "Ally" + string(rune('0'+i))
		enemyKey := "Enemy" + string(rune('0'+i))
		allies[i] = spellTimerLivePlayer{
			RiotID:      allyKey + "#CN1",
			ChampionKey: allyKey,
			Team:        "ORDER",
		}
		enemies[i] = spellTimerLivePlayer{
			RiotID:      enemyKey + "#CN1",
			ChampionKey: enemyKey,
			Team:        "CHAOS",
		}
		tracked[i] = spellTimerTrackedEnemy{
			ID:       i,
			Champion: enemyKey,
			Spells:   [2]string{"SummonerFlash", "SummonerDot"},
		}
	}

	snap := buildR352RenderOrderSnapshot(allies, enemies, 3001)
	nowBase := time.Unix(1700000000, 0)
	s := &spellTimerSession{
		ctx:            ctx,
		cancel:         cancel,
		tabDown:        true,
		tabSeq:         1,
		calibrated:     true,
		selfTeam:       "ORDER",
		enemies:        enemies,
		tracker:        newSpellTimerTracker(tracked),
		rasterizer:     r352TextSensitiveRasterizer{},
		lastClientRect: MayhemWindowRect{X: 0, Y: 0, W: clientW, H: clientH},
		hasBaseTime:    true,
		baseGameTime:   100,
		baseQPC:        1000,
		qpcFreq:        1000,
		layout: spellTimerLayout{
			panel: panel,
			left:  true,
			rows:  [5]int{0, 1, 2, 3, 4},
		},
		equip: newSpellTimerEquipmentRuntime(true),
		deps: spellTimerRuntimeDeps{
			Now:        func() time.Time { return nowBase },
			QPC:        func() (int64, int64) { return 1000, 1000 },
			NewOverlay: newOverlay,
		},
	}
	s.equip.gen = 1
	s.equip.hasSnapshot = true
	s.equip.snapshot = snap
	s.equip.allies = allies
	s.equip.allyRows = [5]int{0, 1, 2, 3, 4}
	s.equip.allyRowsValid = true
	return s
}

func setR352RenderOrderItem(s *spellTimerSession, itemID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.equip.snapshot = buildR352RenderOrderSnapshot(s.equip.allies, s.enemies, itemID)
}

func getR352FourBlockOverlays(s *spellTimerSession) [spellTimerEquipBlockCount]*r352MovableFakeOverlay {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [spellTimerEquipBlockCount]*r352MovableFakeOverlay
	for i := range s.equip.blocks {
		if ov, ok := s.equip.blocks[i].overlay.(*r352MovableFakeOverlay); ok {
			out[i] = ov
		}
	}
	return out
}

// TestR352EquipmentOrderStaleGoldCannotOverwriteNewAndClosesUnusedOverlay 验证同一 Tab 内金额更新乱序：
// 迟到的旧金额帧不得覆盖新金额已提交的四块画面，且其创建的未使用原生窗口必须全部 Close 释放。
func TestR352EquipmentOrderStaleGoldCannotOverwriteNewAndClosesUnusedOverlay(t *testing.T) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}

	var mu sync.Mutex
	var created []*r352MovableFakeOverlay
	enterFirstCreate := make(chan struct{})
	releaseFirstCreate := make(chan struct{})
	firstBlocked := false

	s := newR352RenderOrderTestSession(clientW, clientH, panel, func() spellTimerOverlay {
		mu.Lock()
		ov := &r352MovableFakeOverlay{id: len(created)}
		created = append(created, ov)
		shouldBlock := !firstBlocked
		if shouldBlock {
			firstBlocked = true
		}
		mu.Unlock()
		if shouldBlock {
			close(enterFirstCreate)
			<-releaseFirstCreate
		}
		return ov
	})
	defer s.cancel()

	// 先以旧金额（3000）发起绘制，并在创建首块窗口时阻塞。
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		s.renderAndShowEquipmentOverlays(1, 1)
	}()

	select {
	case <-enterFirstCreate:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待旧金额绘制进入 NewOverlay 超时")
	}

	// 旧绘制仍在途时，更新为新金额（3111）并完成全部四块绘制提交。
	setR352RenderOrderItem(s, 3002)
	s.renderAndShowEquipmentOverlays(1, 1)

	ovs := getR352FourBlockOverlays(s)
	var wantBGRA [spellTimerEquipBlockCount][]byte
	for i, ov := range ovs {
		if ov == nil {
			t.Fatalf("新金额绘制完成后第 %d 块窗口未创建", i)
		}
		vis, shows, _, _, _, _, frame := ov.State()
		if !vis || shows != 1 || frame == nil {
			t.Fatalf("新金额绘制完成后第 %d 块状态异常: vis=%v shows=%d frame=%v", i, vis, shows, frame)
		}
		wantBGRA[i] = append([]byte(nil), frame.BGRA...)
	}

	// 放行迟到的旧金额绘制：不得覆盖新金额像素，且其未使用的窗口必须 Close 释放。
	close(releaseFirstCreate)
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待旧金额绘制退出超时")
	}

	for i, ov := range ovs {
		vis, shows, _, _, _, _, frame := ov.State()
		if !vis || shows != 1 || frame == nil || !bytes.Equal(frame.BGRA, wantBGRA[i]) {
			t.Fatalf("迟到旧金额帧污染了第 %d 块: vis=%v shows=%d", i, vis, shows)
		}
	}

	mu.Lock()
	staleOv := created[0]
	mu.Unlock()
	_, _, _, _, staleClosed, _, _ := staleOv.State()
	if !staleClosed {
		t.Fatalf("迟到旧帧创建的未使用窗口未被 Close 释放")
	}
}

// TestR352EquipmentOrderDragAndRowSwapInvalidateStaleFrame 验证拖动与行绑定变更均会使同一 Tab 在途旧帧失效。
func TestR352EquipmentOrderDragAndRowSwapInvalidateStaleFrame(t *testing.T) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}

	var mu sync.Mutex
	var created []*r352MovableFakeOverlay
	enterBlock := make(chan struct{})
	releaseBlock := make(chan struct{})
	blockEnabled := false

	s := newR352RenderOrderTestSession(clientW, clientH, panel, func() spellTimerOverlay {
		mu.Lock()
		ov := &r352MovableFakeOverlay{id: len(created)}
		created = append(created, ov)
		shouldBlock := blockEnabled
		if shouldBlock {
			blockEnabled = false
		}
		mu.Unlock()
		if shouldBlock {
			close(enterBlock)
			<-releaseBlock
		}
		return ov
	})
	defer s.cancel()

	// 1. 拖动使在途旧帧失效（即使拖动前后部分块状态仍复用或面板再拖回）。
	mu.Lock()
	blockEnabled = true
	mu.Unlock()

	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		s.renderAndShowEquipmentOverlays(1, 1)
	}()
	select {
	case <-enterBlock:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待旧帧进入 NewOverlay 超时")
	}

	movedPanel := panel
	movedPanel.cx += 24 * s0
	s.mu.Lock()
	s.layout.panel = movedPanel
	s.mu.Unlock()
	// 拖动触发 drawSeq 递增并重排到新位置。
	s.moveEquipmentOverlaysToPanel(movedPanel)

	ovs := getR352FourBlockOverlays(s)
	var posAfterDrag [spellTimerEquipBlockCount]image.Point
	for i, ov := range ovs {
		if ov == nil {
			t.Fatalf("拖动重排后第 %d 块窗口应已创建", i)
		}
		vis, _, _, _, _, pos, _ := ov.State()
		if !vis {
			t.Fatalf("拖动重排后第 %d 块应可见", i)
		}
		posAfterDrag[i] = pos
	}

	close(releaseBlock)
	select {
	case <-staleDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待拖动前旧帧退出超时")
	}

	for i, ov := range ovs {
		vis, _, _, _, _, pos, _ := ov.State()
		if !vis || pos != posAfterDrag[i] {
			t.Fatalf("拖动前迟到旧帧覆盖了第 %d 块位置: vis=%v pos=%v want=%v", i, vis, pos, posAfterDrag[i])
		}
	}
	mu.Lock()
	staleOv := created[0]
	mu.Unlock()
	if _, _, _, _, closed, _, _ := staleOv.State(); !closed {
		t.Fatalf("拖动前迟到旧帧创建的未使用窗口未 Close")
	}

	// 2. 行绑定变更（敌方行 0 与行 1 互换不同金额）后新帧先提交，旧帧无法回写。
	s.mu.Lock()
	players := make([]spellTimerLivePlayer, 0, 10)
	for _, p := range s.equip.allies {
		cp := p
		cp.ItemSlots = makeR352LiveItems(3001)
		players = append(players, cp)
	}
	for i, p := range s.enemies {
		cp := p
		if i == 0 {
			cp.ItemSlots = makeR352LiveItems(3001) // 3000
		} else {
			cp.ItemSlots = makeR352LiveItems(3003) // 4500
		}
		players = append(players, cp)
	}
	s.equip.snapshot = buildSpellTimerEquipmentSnapshot(players, makeR352RenderOrderCatalog())
	s.mu.Unlock()

	s.renderAndShowEquipmentOverlays(1, 1)
	_, showsBeforeSwap, _, _, _, _, frameBeforeSwap := ovs[spellTimerEquipBlockLeft].State()
	beforeBGRA := append([]byte(nil), frameBeforeSwap.BGRA...)

	s.mu.Lock()
	s.layout.rows = [5]int{1, 0, 2, 3, 4}
	s.mu.Unlock()
	s.renderAndShowEquipmentOverlays(1, 1)

	_, showsAfterSwap, _, _, _, _, frameAfterSwap := ovs[spellTimerEquipBlockLeft].State()
	if showsAfterSwap <= showsBeforeSwap || bytes.Equal(beforeBGRA, frameAfterSwap.BGRA) {
		t.Fatalf("行绑定互换后左侧个人列应重绘并上传新像素: shows %d->%d", showsBeforeSwap, showsAfterSwap)
	}
}

// TestR352EquipmentOrderRendererCacheDivergenceMustNotMoveWrongBitmap 验证渲染缓存命中不等于实际已上传：
// 即使新旧金额位图宽高完全相同，若过期帧污染了 renderer 缓存而未上传到窗口，新一轮平移绝不能只 Move 不 Show。
func TestR352EquipmentOrderRendererCacheDivergenceMustNotMoveWrongBitmap(t *testing.T) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}

	var mu sync.Mutex
	var created []*r352MovableFakeOverlay
	s := newR352RenderOrderTestSession(clientW, clientH, panel, func() spellTimerOverlay {
		mu.Lock()
		defer mu.Unlock()
		ov := &r352MovableFakeOverlay{id: len(created)}
		created = append(created, ov)
		return ov
	})
	defer s.cancel()

	// 1. 首次渲染（金额 3000），四块上传位图 A。
	s.renderAndShowEquipmentOverlays(1, 1)
	ovs := getR352FourBlockOverlays(s)
	leftOv := ovs[spellTimerEquipBlockLeft]
	leftTotalOv := ovs[spellTimerEquipBlockLeftTotal]
	_, showsL1, movesL1, _, _, _, frameL1 := leftOv.State()
	_, showsLT1, movesLT1, _, _, _, frameLT1 := leftTotalOv.State()
	if showsL1 != 1 || showsLT1 != 1 || frameL1 == nil || frameLT1 == nil {
		t.Fatalf("首次渲染应各 Show 一次: left=%d leftTotal=%d", showsL1, showsLT1)
	}
	origLeftBGRA := append([]byte(nil), frameL1.BGRA...)
	origTotalBGRA := append([]byte(nil), frameLT1.BGRA...)

	// 2. 更新为同位数同宽高金额（3111），模拟过期帧先污染了 renderer 内部缓存（位图 B）但最终未上传窗口。
	setR352RenderOrderItem(s, 3002)
	s.mu.Lock()
	newInput, ok := s.buildEquipmentRenderInputLocked()
	rend := s.equip.renderer
	s.mu.Unlock()
	if !ok {
		t.Fatalf("buildEquipmentRenderInputLocked 失败")
	}
	staleRes := rend.Render(panel, clientW, clientH, newInput, s.rasterizer)
	if staleRes.Left.Frame == nil || staleRes.Left.Frame.Width != frameL1.Width || staleRes.Left.Frame.Height != frameL1.Height {
		t.Fatalf("测试前提要求个人列同宽高不同金额位图")
	}
	if staleRes.LeftTotal.Frame == nil || staleRes.LeftTotal.Frame.Width != frameLT1.Width || staleRes.LeftTotal.Frame.Height != frameLT1.Height {
		t.Fatalf("测试前提要求总额块同宽高不同金额位图")
	}
	if bytes.Equal(origLeftBGRA, staleRes.Left.Frame.BGRA) || bytes.Equal(origTotalBGRA, staleRes.LeftTotal.Frame.BGRA) {
		t.Fatalf("测试前提要求金额变化后像素不同")
	}
	wantLeftBGRA := append([]byte(nil), staleRes.Left.Frame.BGRA...)
	wantTotalBGRA := append([]byte(nil), staleRes.LeftTotal.Frame.BGRA...)

	// 3. 随后面板平移触发新一轮渲染：renderer 会命中刚缓存的位图 B 并返回 Reused=true, Moved=true。
	// 但原生窗口里实际上传的仍是旧位图 A，必须校验像素身份并执行 Show 上传位图 B，不能误走 Move！
	panPanel := panel
	panPanel.cx += 20 * s0
	s.mu.Lock()
	s.layout.panel = panPanel
	s.mu.Unlock()
	s.renderAndShowEquipmentOverlays(1, 1)

	_, showsL2, movesL2, _, _, _, frameL2 := leftOv.State()
	_, showsLT2, movesLT2, _, _, _, frameLT2 := leftTotalOv.State()
	if showsL2 <= showsL1 || showsLT2 <= showsLT1 {
		t.Fatalf("renderer 缓存与实际已上传像素不一致时误走了 Move 而未 Show: left(%d->%d, moves %d->%d) total(%d->%d, moves %d->%d)",
			showsL1, showsL2, movesL1, movesL2, showsLT1, showsLT2, movesLT1, movesLT2)
	}
	if frameL2 == nil || !bytes.Equal(frameL2.BGRA, wantLeftBGRA) {
		t.Fatalf("个人列实际上传位图不是最新金额画面")
	}
	if frameLT2 == nil || !bytes.Equal(frameLT2.BGRA, wantTotalBGRA) {
		t.Fatalf("总额块实际上传位图不是最新金额画面")
	}
}

// TestR352EquipmentMoveFourBlocksClippedPartialRecoveryAndScale 验证四块拖动预判与一次提交：
// 1) 右侧总额贴边隐藏时，单次拖动对可见块至多 Move 1 次（绝不先 Move 一部分再重排重复 Move），移回后恢复；
// 2) 个人列向下拖动被部分裁剪（<5 行）后，移回安全区自动重排恢复全部 5 行；
// 3) 面板缩放时触发重排并重新 Show；
// 4) 安全区内纯平移零 Show，每块恰好 Move 1 次且位移精确。
func TestR352EquipmentMoveFourBlocksClippedPartialRecoveryAndScale(t *testing.T) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	// 右移使右侧总额（中心 cx + 678u，右沿约 cx + 725u）越界隐藏，而左侧个人列、右侧个人列（右沿 cx + 710u）与左侧总额仍可见。
	clippedPanel := spellTimerPanel{cx: float64(clientW) - 716*s0, line: spellTimerLineY * s0, s: s0}

	var mu sync.Mutex
	var created []*r352MovableFakeOverlay
	s := newR352RenderOrderTestSession(clientW, clientH, clippedPanel, func() spellTimerOverlay {
		mu.Lock()
		defer mu.Unlock()
		ov := &r352MovableFakeOverlay{id: len(created)}
		created = append(created, ov)
		return ov
	})
	defer s.cancel()

	s.renderAndShowEquipmentOverlays(1, 1)
	ovs := getR352FourBlockOverlays(s)
	if ovs[spellTimerEquipBlockLeft] == nil || ovs[spellTimerEquipBlockRight] == nil || ovs[spellTimerEquipBlockLeftTotal] == nil {
		t.Fatalf("前提应为左列、右列、左总额可见")
	}
	if ovs[spellTimerEquipBlockRightTotal] != nil {
		visRT, _, _, _, _, _, _ := ovs[spellTimerEquipBlockRightTotal].State()
		if visRT {
			t.Fatalf("前提应为右总额贴边隐藏")
		}
	}

	// 1. 仍在边缘微调：可见三块单次 moveEquipmentOverlaysToPanel 中每块至多 Move 一次，零 Show。
	_, showsL0, movesL0, _, _, _, _ := ovs[spellTimerEquipBlockLeft].State()
	_, showsR0, movesR0, _, _, _, _ := ovs[spellTimerEquipBlockRight].State()
	_, showsLT0, movesLT0, _, _, _, _ := ovs[spellTimerEquipBlockLeftTotal].State()

	stepPanel := clippedPanel
	stepPanel.cx -= 4 * s0
	s.mu.Lock()
	s.layout.panel = stepPanel
	s.mu.Unlock()
	s.moveEquipmentOverlaysToPanel(stepPanel)

	_, showsL1, movesL1, _, _, _, _ := ovs[spellTimerEquipBlockLeft].State()
	_, showsR1, movesR1, _, _, _, _ := ovs[spellTimerEquipBlockRight].State()
	_, showsLT1, movesLT1, _, _, _, _ := ovs[spellTimerEquipBlockLeftTotal].State()
	if showsL1 != showsL0 || showsR1 != showsR0 || showsLT1 != showsLT0 {
		t.Fatalf("边缘微调未裁剪块不应重上传 Show: L %d->%d R %d->%d LT %d->%d", showsL0, showsL1, showsR0, showsR1, showsLT0, showsLT1)
	}
	if movesL1-movesL0 > 1 || movesR1-movesR0 > 1 || movesLT1-movesLT0 > 1 {
		t.Fatalf("需重排时单次拖动不得重复 Move: dL=%d dR=%d dLT=%d", movesL1-movesL0, movesR1-movesR0, movesLT1-movesLT0)
	}

	// 2. 拖回屏幕中央安全区：右侧总额必须恢复显示，其余三块至多 Move 1 次且零 Show。
	centerPanel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}
	s.mu.Lock()
	s.layout.panel = centerPanel
	s.mu.Unlock()
	s.moveEquipmentOverlaysToPanel(centerPanel)

	ovs = getR352FourBlockOverlays(s)
	if ovs[spellTimerEquipBlockRightTotal] == nil {
		t.Fatalf("拖回中央安全区后右侧总额窗口未创建")
	}
	visRT, showsRT, _, _, _, _, _ := ovs[spellTimerEquipBlockRightTotal].State()
	if !visRT || showsRT != 1 {
		t.Fatalf("拖回中央安全区后右侧总额未恢复显示: vis=%v shows=%d", visRT, showsRT)
	}
	_, showsL2, movesL2, _, _, _, _ := ovs[spellTimerEquipBlockLeft].State()
	if showsL2 != showsL1 || movesL2-movesL1 > 1 {
		t.Fatalf("拖回恢复时未裁剪块不应重复 Move 或重上传: shows %d->%d dMove=%d", showsL1, showsL2, movesL2-movesL1)
	}

	// 3. 安全区内纯平移：四块零 Show，每块恰好 Move 1 次，偏移精确。
	var showsBeforePan, movesBeforePan [spellTimerEquipBlockCount]int
	var posBeforePan [spellTimerEquipBlockCount]image.Point
	for i, ov := range ovs {
		_, showsBeforePan[i], movesBeforePan[i], _, _, posBeforePan[i], _ = ov.State()
	}
	panPanel := centerPanel
	panPanel.cx += 20 * s0
	panPanel.line += 12 * s0
	s.mu.Lock()
	s.layout.panel = panPanel
	s.mu.Unlock()
	if !s.moveEquipmentOverlaysToPanel(panPanel) {
		t.Fatalf("安全区内纯平移应返回 true")
	}
	dxWant := int(math.Round(20 * s0))
	dyWant := int(math.Round(12 * s0))
	for i, ov := range ovs {
		_, sh, mv, _, _, pos, _ := ov.State()
		if sh != showsBeforePan[i] {
			t.Fatalf("安全区纯平移第 %d 块不应触发 Show: %d->%d", i, showsBeforePan[i], sh)
		}
		if mv-movesBeforePan[i] != 1 {
			t.Fatalf("安全区纯平移第 %d 块应恰好 Move 1 次: delta=%d", i, mv-movesBeforePan[i])
		}
		if pos.X-posBeforePan[i].X != dxWant || pos.Y-posBeforePan[i].Y != dyWant {
			t.Fatalf("安全区纯平移第 %d 块坐标偏移不符: got=(%d,%d) want=(%d,%d)",
				i, pos.X-posBeforePan[i].X, pos.Y-posBeforePan[i].Y, dxWant, dyWant)
		}
	}

	// 4. 向下拖动使个人列底部行被部分裁剪（<5 行），再拖回中央恢复全部 5 行。
	bottomClippedPanel := centerPanel
	bottomClippedPanel.line = float64(clientH) - 260*s0
	s.mu.Lock()
	s.layout.panel = bottomClippedPanel
	s.mu.Unlock()
	s.moveEquipmentOverlaysToPanel(bottomClippedPanel)

	_, _, _, _, _, _, framePartial := ovs[spellTimerEquipBlockLeft].State()
	if framePartial == nil || len(framePartial.Cards) >= 5 {
		t.Fatalf("前提应为个人列底部行被部分裁剪 (<5 行), got cards=%d", len(framePartial.Cards))
	}

	s.mu.Lock()
	s.layout.panel = centerPanel
	s.mu.Unlock()
	s.moveEquipmentOverlaysToPanel(centerPanel)
	_, _, _, _, _, _, frameRestored := ovs[spellTimerEquipBlockLeft].State()
	if frameRestored == nil || len(frameRestored.Cards) != 5 {
		t.Fatalf("移回安全区后部分裁剪的个人列未恢复 5 行: got cards=%d", len(frameRestored.Cards))
	}

	// 5. 面板缩放变化：必须重排并重新 Show，不沿用旧尺寸平移。
	_, showsBeforeScale, _, _, _, _, frameBeforeScale := ovs[spellTimerEquipBlockLeft].State()
	scaledPanel := centerPanel
	scaledPanel.s = s0 * 0.85
	s.mu.Lock()
	s.layout.panel = scaledPanel
	s.mu.Unlock()
	s.moveEquipmentOverlaysToPanel(scaledPanel)
	_, showsAfterScale, _, _, _, _, frameAfterScale := ovs[spellTimerEquipBlockLeft].State()
	if showsAfterScale <= showsBeforeScale || frameAfterScale == nil || frameAfterScale.Height == frameBeforeScale.Height {
		t.Fatalf("缩放变化应触发重排并 Show 新尺寸位图: shows %d->%d height %d->%d",
			showsBeforeScale, showsAfterScale, frameBeforeScale.Height, frameAfterScale.Height)
	}
}

// TestR352EquipmentSingleBlockUpdateAndShowFailureRecovery 验证单块变化仅更新该块，以及 Show 失败后的错误回收与恢复。
func TestR352EquipmentSingleBlockUpdateAndShowFailureRecovery(t *testing.T) {
	const clientW, clientH = 1920, 1080
	s0 := float64(clientH) / spellTimerRefH
	panel := spellTimerPanel{cx: float64(clientW) / 2, line: spellTimerLineY * s0, s: s0}

	var failFirstLeftShow bool
	var mu sync.Mutex
	var created []*r352MovableFakeOverlay
	s := newR352RenderOrderTestSession(clientW, clientH, panel, func() spellTimerOverlay {
		mu.Lock()
		defer mu.Unlock()
		base := &r352MovableFakeOverlay{id: len(created)}
		created = append(created, base)
		if len(created) == 1 {
			return &r352FailableMovableOverlay{r352MovableFakeOverlay: base, failNext: &failFirstLeftShow}
		}
		return base
	})
	defer s.cancel()

	// 1. 首次渲染全部四块，其中仅修改右侧一名个人金额且保持队伍总额不变：仅右侧个人列更新 Show，其余三块零更新。
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	var ovs [spellTimerEquipBlockCount]*r352MovableFakeOverlay
	for i := range s.equip.blocks {
		switch ov := s.equip.blocks[i].overlay.(type) {
		case *r352FailableMovableOverlay:
			ovs[i] = ov.r352MovableFakeOverlay
		case *r352MovableFakeOverlay:
			ovs[i] = ov
		}
	}
	s.mu.Unlock()

	var shows1 [spellTimerEquipBlockCount]int
	for i, ov := range ovs {
		_, shows1[i], _, _, _, _, _ = ov.State()
	}

	// 仅改变右侧（己方）第 0 行金额：右侧个人列、右侧总额，以及左侧个人列（因第 0 行同位差值变化）均须更新 Show；
	// 左侧总额不受对侧个人行影响，必须保持零 Show 零 Move。
	s.mu.Lock()
	players := make([]spellTimerLivePlayer, 0, 10)
	for i, p := range s.equip.allies {
		cp := p
		if i == 0 {
			cp.ItemSlots = makeR352LiveItems(3002)
		} else {
			cp.ItemSlots = makeR352LiveItems(3001)
		}
		players = append(players, cp)
	}
	for _, p := range s.enemies {
		cp := p
		cp.ItemSlots = makeR352LiveItems(3001)
		players = append(players, cp)
	}
	s.equip.snapshot = buildSpellTimerEquipmentSnapshot(players, makeR352RenderOrderCatalog())
	s.mu.Unlock()

	s.renderAndShowEquipmentOverlays(1, 1)
	_, shL, _, _, _, _, _ := ovs[spellTimerEquipBlockLeft].State()
	_, shLT, mvLT, _, _, _, _ := ovs[spellTimerEquipBlockLeftTotal].State()
	_, shR, _, _, _, _, _ := ovs[spellTimerEquipBlockRight].State()
	_, shRT, _, _, _, _, _ := ovs[spellTimerEquipBlockRightTotal].State()
	if shLT != shows1[spellTimerEquipBlockLeftTotal] || mvLT != 0 {
		t.Fatalf("左侧总额不受对侧个人行影响，不应 Show/Move: leftTotal(%d/%d)", shLT, mvLT)
	}
	if shL <= shows1[spellTimerEquipBlockLeft] || shR <= shows1[spellTimerEquipBlockRight] || shRT <= shows1[spellTimerEquipBlockRightTotal] {
		t.Fatalf("对侧行变化应联动更新双方个人列及变化侧总额: left(%d->%d) right(%d->%d) rightTotal(%d->%d)",
			shows1[spellTimerEquipBlockLeft], shL, shows1[spellTimerEquipBlockRight], shR, shows1[spellTimerEquipBlockRightTotal], shRT)
	}

	// 2. ShowWithResult 失败回收：左侧个人列更新失败后应置 visible=false、lastFrame=nil，下次重试恢复可见。
	failFirstLeftShow = true
	setR352RenderOrderItem(s, 3003)
	s.renderAndShowEquipmentOverlays(1, 1)

	s.mu.Lock()
	leftVisAfterFail := s.equip.blocks[spellTimerEquipBlockLeft].visible
	leftFrameAfterFail := s.equip.blocks[spellTimerEquipBlockLeft].lastFrame
	rightVisAfterFail := s.equip.blocks[spellTimerEquipBlockRight].visible
	s.mu.Unlock()
	if leftVisAfterFail || leftFrameAfterFail != nil {
		t.Fatalf("ShowWithResult 失败后必须回收 visible 与 lastFrame: vis=%v frame=%v", leftVisAfterFail, leftFrameAfterFail)
	}
	if !rightVisAfterFail {
		t.Fatalf("单块 Show 失败不得影响其余正常块")
	}

	// 下一次正常渲染应自动恢复左侧个人列可见。
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	leftVisRecovered := s.equip.blocks[spellTimerEquipBlockLeft].visible
	s.mu.Unlock()
	if !leftVisRecovered {
		t.Fatalf("Show 失败回收后下次渲染应恢复可见")
	}
}

type r352FailableMovableOverlay struct {
	*r352MovableFakeOverlay
	failNext *bool
}

func (o *r352FailableMovableOverlay) ShowWithResult(origin image.Point, frame *spellTimerOverlayFrame) bool {
	if o.failNext != nil && *o.failNext {
		*o.failNext = false
		return false
	}
	return o.r352MovableFakeOverlay.ShowWithResult(origin, frame)
}
