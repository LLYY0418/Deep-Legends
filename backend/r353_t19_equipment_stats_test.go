package main

import (
	"encoding/json"
	"image"
	"sync"
	"testing"
	"time"
)

// 轻量渲染夹具不启动点击协程，按协程已经退出的状态执行真实 cleanup。
func newR353StatsSession(panel spellTimerPanel, newOverlay func() spellTimerOverlay) *spellTimerSession {
	s := newR352RenderOrderTestSession(2000, 1250, panel, newOverlay)
	s.clickWorkerDone = make(chan struct{})
	close(s.clickWorkerDone)
	return s
}

// TestR353T19PixelAndCacheHelpers 验证像素字节统计辅助函数与常数时间模板缓存读取方法。
func TestR353T19PixelAndCacheHelpers(t *testing.T) {
	// 1. 截屏有效像素字节：区分裁剪矩形有效字节与底层大缓冲长度，并过滤失败/越界视图。
	if got := mayhemPixelViewValidBytes(MayhemPixelView{}); got != 0 {
		t.Fatalf("空视图有效像素字节应为 0，got=%d", got)
	}
	if got := mayhemPixelViewValidBytes(MayhemPixelView{
		Pix:    make([]byte, 100),
		Stride: 8, // 小于 width*4 (16)
		Bounds: image.Rect(0, 0, 4, 4),
	}); got != 0 {
		t.Fatalf("stride 不足时有效像素字节应为 0，got=%d", got)
	}
	if got := mayhemPixelViewValidBytes(MayhemPixelView{
		Pix:    make([]byte, 32), // 短于 stride*(h-1)+w*4 = 64
		Stride: 16,
		Bounds: image.Rect(0, 0, 4, 4),
	}); got != 0 {
		t.Fatalf("缓冲长度不足时有效像素字节应为 0，got=%d", got)
	}
	fullImg := image.NewNRGBA(image.Rect(0, 0, 800, 600))
	subImg := fullImg.SubImage(image.Rect(100, 120, 220, 170)) // 120x50
	subView := NewMayhemPixelViewFromImage(subImg, image.Pt(100, 120))
	wantSubBytes := int64(120 * 50 * 4)
	if got := mayhemPixelViewValidBytes(subView); got != wantSubBytes {
		t.Fatalf("裁剪子视图应按矩形有效像素统计而非整张底层切片: got=%d want=%d (lenPix=%d)", got, wantSubBytes, len(subView.Pix))
	}

	// 2. 帧像素字节统计。
	if got := spellTimerFramePixelBytes(nil); got != 0 {
		t.Fatalf("nil 帧应返回 0，got=%d", got)
	}
	if got := spellTimerFramePixelBytes(&spellTimerOverlayFrame{Width: 10, Height: 10}); got != 0 {
		t.Fatalf("空 BGRA 帧应返回 0，got=%d", got)
	}
	if got := spellTimerFramePixelBytes(&spellTimerOverlayFrame{Width: 10, Height: 5, BGRA: make([]byte, 200)}); got != 200 {
		t.Fatalf("有效帧像素字节应为 200，got=%d", got)
	}

	// 3. 渲染器模板缓存保留字节：nil 安全、渲染后 >0 且 <= 上限、零分配常数时间、Reset 后归零。
	var nilRenderer *spellTimerEquipmentRenderer
	if got := nilRenderer.pillCacheRetainedBytes(); got != 0 {
		t.Fatalf("nil 渲染器应返回 0，got=%d", got)
	}
	r := newSpellTimerEquipmentRenderer()
	panel := spellTimerPanel{cx: 1000, line: 352.8, s: 1250.0 / 1440.0}
	in := makeR353T19EquipInput(3000, 3000)
	_ = r.Render(panel, 2000, 1250, in, r352TextSensitiveRasterizer{})
	retained := r.pillCacheRetainedBytes()
	if retained <= 0 || retained > spellTimerEquipMaxPillCacheBytes {
		t.Fatalf("模板缓存保留字节应在 (0, %d] 内，got=%d", spellTimerEquipMaxPillCacheBytes, retained)
	}
	if allocs := testing.AllocsPerRun(20, func() { _ = r.pillCacheRetainedBytes() }); allocs != 0 {
		t.Fatalf("pillCacheRetainedBytes 应为零分配常数时间读取，allocs=%v", allocs)
	}
	r.Reset()
	if after := r.pillCacheRetainedBytes(); after != 0 {
		t.Fatalf("Reset 后模板缓存保留字节应归零，got=%d", after)
	}
}

func makeR353T19EquipInput(leftGold, rightGold int) spellTimerEquipmentInput {
	var in spellTimerEquipmentInput
	in.Left.Team = spellTimerEquipmentTeamBlue
	in.Right.Team = spellTimerEquipmentTeamRed
	in.Left.Total = spellTimerEquipmentValue{Gold: leftGold * 5, Valid: true}
	in.Right.Total = spellTimerEquipmentValue{Gold: rightGold * 5, Valid: true}
	for i := 0; i < 5; i++ {
		in.Left.Rows[i] = spellTimerEquipmentValue{Gold: leftGold + i*120, Valid: true}
		in.Right.Rows[i] = spellTimerEquipmentValue{Gold: rightGold + i*95, Valid: true}
	}
	return in
}

// TestR353T19StaticSingleChangeMoveDisableAndSummary 验证静态零上传、单人变化联动、纯移动、关闭释放、禁用零请求与退出汇总字段完整保留。
func TestR353T19StaticSingleChangeMoveDisableAndSummary(t *testing.T) {
	panel := spellTimerPanel{cx: 1000, line: 352.8, s: 1250.0 / 1440.0}
	var diagMu sync.Mutex
	var diags []map[string]any

	s := newR353StatsSession(panel, func() spellTimerOverlay {
		return &r352MovableFakeOverlay{}
	})
	defer s.cancel()
	s.deps.RecordDiagnostic = func(ev map[string]any) {
		diagMu.Lock()
		diags = append(diags, ev)
		diagMu.Unlock()
	}

	// 1. 首次渲染提交 4 块
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	var frameBytes1 [spellTimerEquipBlockCount]int64
	var sumBytes1 int64
	for i := 0; i < int(spellTimerEquipBlockCount); i++ {
		frameBytes1[i] = spellTimerFramePixelBytes(s.equip.blocks[i].lastFrame)
		sumBytes1 += frameBytes1[i]
	}
	shows1 := s.equip.showCount
	failed1 := s.equip.showFailedCount
	peak1 := s.equip.submittedPixelsPeakBytes
	total1 := s.equip.submittedPixelsTotalBytes
	pillPeak1 := s.equip.pillCachePeakBytes
	s.mu.Unlock()

	if shows1 != 4 || failed1 != 0 {
		t.Fatalf("首次渲染应成功提交 4 块且 0 失败: shows=%d failed=%d", shows1, failed1)
	}
	if sumBytes1 <= 0 || peak1 != sumBytes1 || total1 != sumBytes1 {
		t.Fatalf("首次四块提交像素峰值/累计应一致: sum=%d peak=%d total=%d", sumBytes1, peak1, total1)
	}
	if pillPeak1 <= 0 {
		t.Fatalf("首次渲染后模板缓存保留字节峰值应 > 0，got=%d", pillPeak1)
	}

	// 2. 相同输入静态重复渲染：4 块全部命中静态复用，零 Show、零累计提交增量。
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	if s.equip.showCount != 4 || s.equip.staticReuseCount != 4 || s.equip.submittedPixelsTotalBytes != total1 {
		s.mu.Unlock()
		t.Fatalf("静态渲染应零上传并累计 4 次静态复用: shows=%d reuses=%d total=%d wantTotal=%d",
			s.equip.showCount, s.equip.staticReuseCount, s.equip.submittedPixelsTotalBytes, total1)
	}
	s.mu.Unlock()

	// 验证渲染器静态复用零分配。
	s.mu.Lock()
	rend := s.equip.renderer
	inStatic, okIn := s.buildEquipmentRenderInputLocked()
	s.mu.Unlock()
	if !okIn || rend == nil {
		t.Fatalf("预期渲染器与输入均就绪")
	}
	if allocs := testing.AllocsPerRun(20, func() {
		res := rend.Render(panel, 2000, 1250, inStatic, r352TextSensitiveRasterizer{})
		if !res.Left.Reused || !res.Right.Reused || !res.LeftTotal.Reused || !res.RightTotal.Reused {
			t.Fatal("静态渲染未复用全部四块")
		}
	}); allocs != 0 {
		t.Fatalf("静态渲染应零分配，got allocs=%v", allocs)
	}

	// 3. 单人金额变化（己方第 0 行）：更新双侧个人块 + 右侧总额（共 3 块 Show），左侧总额静态复用（+1）。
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
	s.mu.Lock()
	expectedDelta := spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockLeft].lastFrame) +
		spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockRight].lastFrame) +
		spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockRightTotal].lastFrame)
	if s.equip.showCount != 7 || s.equip.staticReuseCount != 5 {
		s.mu.Unlock()
		t.Fatalf("单人变化应提交 3 块并复用 1 块总额: shows=%d reuses=%d", s.equip.showCount, s.equip.staticReuseCount)
	}
	if s.equip.submittedPixelsTotalBytes != total1+expectedDelta {
		s.mu.Unlock()
		t.Fatalf("单人变化累计提交字节不符: got=%d want=%d", s.equip.submittedPixelsTotalBytes, total1+expectedDelta)
	}
	totalAfterSingle := s.equip.submittedPixelsTotalBytes
	s.mu.Unlock()

	// 4. 纯移动：仅 Move 4 块，不增加 Show 或提交字节。
	movedPanel := spellTimerPanel{cx: panel.cx + 12, line: panel.line + 8, s: panel.s}
	if moved := s.moveEquipmentOverlaysToPanel(movedPanel); !moved {
		t.Fatalf("小幅纯移动应命中仅 Move 路径")
	}
	s.mu.Lock()
	if s.equip.moveCount != 4 || s.equip.showCount != 7 || s.equip.submittedPixelsTotalBytes != totalAfterSingle {
		s.mu.Unlock()
		t.Fatalf("纯移动不应触发 Show 上传: moves=%d shows=%d total=%d", s.equip.moveCount, s.equip.showCount, s.equip.submittedPixelsTotalBytes)
	}
	s.mu.Unlock()

	// 5. 关闭开关：立即释放渲染器与窗口，但保留生命周期统计与峰值；禁用状态下 Tab 不发起装备请求。
	s.setEquipmentEnabled(false)
	s.mu.Lock()
	if s.equip.renderer != nil || s.equip.hasSnapshot {
		s.mu.Unlock()
		t.Fatalf("关闭装备开关后应释放渲染器与快照")
	}
	if s.equip.submittedPixelsPeakBytes < sumBytes1 || s.equip.pillCachePeakBytes < pillPeak1 {
		s.mu.Unlock()
		t.Fatalf("关闭释放不得清零生命周期峰值: pixelPeak=%d pillPeak=%d", s.equip.submittedPixelsPeakBytes, s.equip.pillCachePeakBytes)
	}
	s.mu.Unlock()

	s.onEquipmentTabDown(2)
	s.mu.Lock()
	if s.equip.fetchCount != 0 {
		s.mu.Unlock()
		t.Fatalf("禁用状态下不得发起装备请求: fetchCount=%d", s.equip.fetchCount)
	}
	s.mu.Unlock()

	// 6. 会话结束 cleanup：写入 spell_timer_summary，且不影响原计时浮层计数，经诊断序列化后全字段保留不截断。
	s.cleanup()

	diagMu.Lock()
	var summary map[string]any
	for _, ev := range diags {
		if ev["event"] == "spell_timer_summary" {
			summary = ev
			break
		}
	}
	diagMu.Unlock()
	if summary == nil {
		t.Fatalf("cleanup 后未收到 spell_timer_summary")
	}

	// 原计时浮层计数不受装备层影响。
	if summary["overlay_shows"] != 0 || summary["overlay_show_failed"] != 0 || summary["redraws"] != 0 {
		t.Fatalf("装备层统计不得污染原计时浮层计数: overlay_shows=%v failed=%v redraws=%v",
			summary["overlay_shows"], summary["overlay_show_failed"], summary["redraws"])
	}
	// 核对全部新增 equip_ / capture_ 字段。
	wantInts := map[string]int{
		"equip_fetches":        0,
		"equip_renders":        3,
		"equip_shows":          7,
		"equip_show_failed":    0,
		"equip_moves":          4,
		"equip_static_reuses":  5,
		"equip_strip_captures": 0,
	}
	for k, want := range wantInts {
		if got, ok := summary[k].(int); !ok || got != want {
			t.Errorf("summary[%q]=%v (ok=%v)，want %d", k, summary[k], ok, want)
		}
	}
	if got, ok := summary["equip_submitted_pixels_peak_bytes"].(int64); !ok || got < sumBytes1 {
		t.Errorf("summary[equip_submitted_pixels_peak_bytes]=%v want >= %d", summary["equip_submitted_pixels_peak_bytes"], sumBytes1)
	}
	if got, ok := summary["equip_submitted_pixels_total_bytes"].(int64); !ok || got != totalAfterSingle {
		t.Errorf("summary[equip_submitted_pixels_total_bytes]=%v want %d", summary["equip_submitted_pixels_total_bytes"], totalAfterSingle)
	}
	if got, ok := summary["equip_pill_cache_peak_bytes"].(int64); !ok || got < pillPeak1 {
		t.Errorf("summary[equip_pill_cache_peak_bytes]=%v want >= %d", summary["equip_pill_cache_peak_bytes"], pillPeak1)
	}
	if got, ok := summary["capture_peak_pixel_bytes"].(int64); !ok || got != 0 {
		t.Errorf("summary[capture_peak_pixel_bytes]=%v want 0", summary["capture_peak_pixel_bytes"])
	}

	// 验证经 marshalDiagnosticRecord 编码后无截断且字段完整保留。
	raw, err := marshalDiagnosticRecord(summary, time.Unix(1700000100, 0).UTC())
	if err != nil {
		t.Fatalf("marshalDiagnosticRecord 失败: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("解析编码后的诊断记录失败: %v", err)
	}
	if _, truncated := decoded["truncated"]; truncated {
		t.Fatalf("spell_timer_summary 不应被截断，len=%d", len(raw))
	}
	for _, key := range []string{
		"capture_peak_pixel_bytes",
		"equip_fetches",
		"equip_renders",
		"equip_shows",
		"equip_show_failed",
		"equip_moves",
		"equip_static_reuses",
		"equip_strip_captures",
		"equip_submitted_pixels_peak_bytes",
		"equip_submitted_pixels_total_bytes",
		"equip_pill_cache_peak_bytes",
	} {
		if _, exists := decoded[key]; !exists {
			t.Errorf("marshalDiagnosticRecord 后缺少字段 %q", key)
		}
	}
}

// TestR353T19ShowFailureFallbackAndCommitAccounting 验证 ShowWithResult 失败不计入实际提交字节与峰值，恢复后准确补计。
func TestR353T19ShowFailureFallbackAndCommitAccounting(t *testing.T) {
	panel := spellTimerPanel{cx: 1000, line: 352.8, s: 1250.0 / 1440.0}
	var failAll, failLeft bool
	created := 0
	var diagMu sync.Mutex
	var summary map[string]any

	s := newR353StatsSession(panel, func() spellTimerOverlay {
		idx := created
		created++
		return &r353T19ScriptedOverlay{
			r352MovableFakeOverlay: &r352MovableFakeOverlay{},
			shouldFail: func() bool {
				if failAll {
					return true
				}
				return idx == int(spellTimerEquipBlockLeft) && failLeft
			},
		}
	})
	defer s.cancel()
	s.deps.RecordDiagnostic = func(ev map[string]any) {
		if ev["event"] == "spell_timer_summary" {
			diagMu.Lock()
			summary = ev
			diagMu.Unlock()
		}
	}

	// 1. 全部 4 块 Show 失败：showCount=0, showFailed=4, committed peak/total 均为 0，但模板缓存峰值 > 0。
	failAll = true
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	if s.equip.showCount != 0 || s.equip.showFailedCount != 4 ||
		s.equip.submittedPixelsPeakBytes != 0 || s.equip.submittedPixelsTotalBytes != 0 {
		s.mu.Unlock()
		t.Fatalf("全失败时不得计入提交成功或像素提交字节: shows=%d failed=%d peak=%d total=%d",
			s.equip.showCount, s.equip.showFailedCount, s.equip.submittedPixelsPeakBytes, s.equip.submittedPixelsTotalBytes)
	}
	if s.equip.pillCachePeakBytes <= 0 {
		s.mu.Unlock()
		t.Fatalf("即使 Show 失败，渲染阶段已建立的模板缓存峰值仍应 > 0")
	}
	s.mu.Unlock()

	// 2. 仅左侧个人块失败，其余 3 块成功：peak 与 total 均仅计入 3 块成功字节。
	failAll = false
	failLeft = true
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	threeBlockBytes := spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockRight].lastFrame) +
		spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockLeftTotal].lastFrame) +
		spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockRightTotal].lastFrame)
	if s.equip.showCount != 3 || s.equip.showFailedCount != 5 ||
		s.equip.submittedPixelsPeakBytes != threeBlockBytes ||
		s.equip.submittedPixelsTotalBytes != threeBlockBytes {
		s.mu.Unlock()
		t.Fatalf("3 成功 1 失败统计不符: shows=%d failed=%d peak=%d total=%d want=%d",
			s.equip.showCount, s.equip.showFailedCount, s.equip.submittedPixelsPeakBytes, s.equip.submittedPixelsTotalBytes, threeBlockBytes)
	}
	s.mu.Unlock()

	// 3. 恢复后仅左侧个人块补交，其余 3 块静态复用。
	failLeft = false
	s.renderAndShowEquipmentOverlays(1, 1)
	s.mu.Lock()
	fourBlockBytes := threeBlockBytes + spellTimerFramePixelBytes(s.equip.blocks[spellTimerEquipBlockLeft].lastFrame)
	if s.equip.showCount != 4 || s.equip.showFailedCount != 5 || s.equip.staticReuseCount != 3 ||
		s.equip.submittedPixelsPeakBytes != fourBlockBytes ||
		s.equip.submittedPixelsTotalBytes != fourBlockBytes {
		s.mu.Unlock()
		t.Fatalf("失败恢复后统计不符: shows=%d failed=%d reuses=%d peak=%d total=%d want=%d",
			s.equip.showCount, s.equip.showFailedCount, s.equip.staticReuseCount,
			s.equip.submittedPixelsPeakBytes, s.equip.submittedPixelsTotalBytes, fourBlockBytes)
	}
	s.mu.Unlock()

	s.cleanup()
	diagMu.Lock()
	gotSummary := summary
	diagMu.Unlock()
	if gotSummary == nil {
		t.Fatalf("未记录 spell_timer_summary")
	}
	if gotSummary["equip_shows"] != 4 || gotSummary["equip_show_failed"] != 5 ||
		gotSummary["equip_submitted_pixels_peak_bytes"] != fourBlockBytes ||
		gotSummary["equip_submitted_pixels_total_bytes"] != fourBlockBytes {
		t.Fatalf("退出汇总失败回退统计不符: %+v", gotSummary)
	}
}

type r353T19ScriptedOverlay struct {
	*r352MovableFakeOverlay
	shouldFail func() bool
}

func (o *r353T19ScriptedOverlay) ShowWithResult(origin image.Point, frame *spellTimerOverlayFrame) bool {
	if o.shouldFail != nil && o.shouldFail() {
		return false
	}
	return o.r352MovableFakeOverlay.ShowWithResult(origin, frame)
}

type r353T19CaptureStub struct {
	fn func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool)
}

func (c *r353T19CaptureStub) ProbeWindow() (spellTimerWindowInfo, bool) {
	return spellTimerWindowInfo{}, false
}
func (c *r353T19CaptureStub) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	return c.fn(rect)
}
func (c *r353T19CaptureStub) Close() {}

// TestR353T19CapturePeakAndCleanupBeforeReset 验证截图峰值区分失败/裁剪缓冲，以及 cleanup 在 Reset 前兜底记录模板缓存峰值。
func TestR353T19CapturePeakAndCleanupBeforeReset(t *testing.T) {
	panel := spellTimerPanel{cx: 1000, line: 352.8, s: 1250.0 / 1440.0}
	var diagMu sync.Mutex
	var summary map[string]any

	s := newR353StatsSession(panel, func() spellTimerOverlay {
		return &r352MovableFakeOverlay{}
	})
	defer s.cancel()
	s.deps.RecordDiagnostic = func(ev map[string]any) {
		if ev["event"] == "spell_timer_summary" {
			diagMu.Lock()
			summary = ev
			diagMu.Unlock()
		}
	}

	fullBacking := image.NewNRGBA(image.Rect(0, 0, 1000, 800))
	step := 0
	capr := &r353T19CaptureStub{
		fn: func(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
			step++
			switch step {
			case 1:
				// 失败截图即使返回非空缓冲也不得计入峰值
				return MayhemPixelView{
					Pix:    make([]byte, 1000*800*4),
					Stride: 1000 * 4,
					Format: MayhemPixelBGRA,
					Bounds: image.Rect(0, 0, 1000, 800),
				}, MayhemWindowRect{W: 2000, H: 1250}, false
			case 2:
				// 裁剪小视图（100x50，底层 backing 为 1000x800）：应仅记 100*50*4 = 20000
				sub := fullBacking.SubImage(image.Rect(10, 10, 110, 60))
				return NewMayhemPixelViewFromImage(sub, image.Pt(10, 10)), MayhemWindowRect{W: 2000, H: 1250}, true
			case 3:
				// 较大成功截图（400x300）：峰值应更新为 400*300*4 = 480000
				return MayhemPixelView{
					Pix:    make([]byte, 400*300*4),
					Stride: 400 * 4,
					Format: MayhemPixelBGRA,
					Bounds: image.Rect(0, 0, 400, 300),
				}, MayhemWindowRect{W: 2000, H: 1250}, true
			default:
				// 后续更小成功截图（80x40）：峰值应维持 480000
				return MayhemPixelView{
					Pix:    make([]byte, 80*40*4),
					Stride: 80 * 4,
					Format: MayhemPixelBGRA,
					Bounds: image.Rect(0, 0, 80, 40),
				}, MayhemWindowRect{W: 2000, H: 1250}, true
			}
		},
	}

	_, _, _, _ = s.captureClientRect(capr, image.Rect(0, 0, 1000, 800))
	if s.capturePeakPixelBytes != 0 {
		t.Fatalf("失败截图不得计入峰值: got=%d", s.capturePeakPixelBytes)
	}
	_, _, _, _ = s.captureClientRect(capr, image.Rect(10, 10, 110, 60))
	if s.capturePeakPixelBytes != 20000 {
		t.Fatalf("裁剪子视图有效像素峰值应为 20000: got=%d", s.capturePeakPixelBytes)
	}
	_, _, _, _ = s.captureClientRect(capr, image.Rect(0, 0, 400, 300))
	if s.capturePeakPixelBytes != 480000 {
		t.Fatalf("较大成功截图峰值应为 480000: got=%d", s.capturePeakPixelBytes)
	}
	_, _, _, _ = s.captureClientRect(capr, image.Rect(0, 0, 80, 40))
	if s.capturePeakPixelBytes != 480000 {
		t.Fatalf("较小截图不应拉低峰值: got=%d", s.capturePeakPixelBytes)
	}

	// 直接往 s.equip.renderer 填充模板缓存，不经过 renderAndShowEquipmentOverlays，验证 cleanup 在 Reset 前可靠记录峰值。
	directRend := newSpellTimerEquipmentRenderer()
	_ = directRend.Render(panel, 2000, 1250, makeR353T19EquipInput(3189, 2629), r352TextSensitiveRasterizer{})
	wantPillBytes := directRend.pillCacheRetainedBytes()
	if wantPillBytes <= 0 {
		t.Fatalf("预期 directRend 模板缓存 > 0")
	}
	s.mu.Lock()
	s.equip.renderer = directRend
	s.mu.Unlock()

	s.cleanup()

	if after := directRend.pillCacheRetainedBytes(); after != 0 {
		t.Fatalf("cleanup 后 directRend 应已 Reset 清零，got=%d", after)
	}
	diagMu.Lock()
	gotSummary := summary
	diagMu.Unlock()
	if gotSummary == nil {
		t.Fatalf("未记录 spell_timer_summary")
	}
	if gotSummary["captures"] != 4 || gotSummary["capture_peak_pixel_bytes"] != int64(480000) {
		t.Fatalf("截图汇总不符: captures=%v peak=%v", gotSummary["captures"], gotSummary["capture_peak_pixel_bytes"])
	}
	if gotSummary["equip_pill_cache_peak_bytes"] != wantPillBytes {
		t.Fatalf("cleanup 应在 Reset 前可靠记录模板缓存峰值: got=%v want=%d", gotSummary["equip_pill_cache_peak_bytes"], wantPillBytes)
	}
}
