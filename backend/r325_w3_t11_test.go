package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R325 W3 T11：识别子进程模式、主后端监管器、崩溃退避、超长行容错、title_cache 落盘、
// 第一版 overlayEmit=false 与进程内回调契约、D12 日志限频脱敏及真实子进程入口测试。

type r325T11FakePipeProc struct {
	pid        int
	stdinR     *io.PipeReader
	stdinW     *io.PipeWriter
	stdoutR    *io.PipeReader
	stdoutW    *io.PipeWriter
	waitCh     chan error
	waitOnce   sync.Once
	waitErr    error
	killed     atomic.Bool
	waited     atomic.Bool
	closeOutMu sync.Mutex
	outClosed  bool
}

func newR325T11FakePipeProc(pid int) *r325T11FakePipeProc {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &r325T11FakePipeProc{
		pid:     pid,
		stdinR:  inR,
		stdinW:  inW,
		stdoutR: outR,
		stdoutW: outW,
		waitCh:  make(chan error, 1),
	}
}

func (p *r325T11FakePipeProc) Stdin() io.WriteCloser { return p.stdinW }
func (p *r325T11FakePipeProc) Stdout() io.ReadCloser { return p.stdoutR }
func (p *r325T11FakePipeProc) PID() int              { return p.pid }

func (p *r325T11FakePipeProc) closeStdoutWriter() {
	p.closeOutMu.Lock()
	defer p.closeOutMu.Unlock()
	if !p.outClosed {
		p.outClosed = true
		_ = p.stdoutW.Close()
	}
}

func (p *r325T11FakePipeProc) finish(err error) {
	_ = p.stdinR.Close()
	p.closeStdoutWriter()
	select {
	case p.waitCh <- err:
	default:
	}
}

func (p *r325T11FakePipeProc) Kill() error {
	p.killed.Store(true)
	_ = p.stdinR.Close()
	p.finish(errors.New("signal: killed"))
	return nil
}

// completeWaitOnce 由 waitOnce 单次执行，确保 waitErr 写入受 sync.Once 内存同步保护。
func (p *r325T11FakePipeProc) completeWaitOnce() {
	p.waitErr = <-p.waitCh
	p.waited.Store(true)
}

func (p *r325T11FakePipeProc) Wait() error {
	p.waitOnce.Do(p.completeWaitOnce)
	return p.waitErr
}

func r325T11WaitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func r325T11NewTestApp(t *testing.T) (*app, *localStore) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := &localStore{root: root}
	t.Cleanup(func() {
		closeDiagnosticStore(store)
	})
	a := &app{
		token:            "r325-t11-token",
		storage:          store,
		eventSubscribers: make(map[chan string]struct{}),
	}
	return a, store
}

func r325T11ReadDiagnostics(t *testing.T, store *localStore) []map[string]any {
	t.Helper()
	if store == nil {
		return nil
	}
	raw, err := store.readDiagnosticLog()
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var item map[string]any
		if json.Unmarshal(trimmed, &item) == nil {
			out = append(out, item)
		}
	}
	return out
}

func TestR325W3T11CaptureUnionBandAndStubs(t *testing.T) {
	rects := []MayhemRecognizerRect{
		{X: 0, Y: 0, W: 1920, H: 1080},
		{X: -1920, Y: 0, W: 2560, H: 1440},
		{X: 0, Y: 0, W: 3440, H: 1440},
		{X: 0, Y: 0, W: 2878, H: 1798},
	}
	for _, rc := range rects {
		band, ok := ComputeMayhemCaptureUnionBand(rc, nil)
		if !ok {
			t.Fatalf("ComputeMayhemCaptureUnionBand(%+v) failed", rc)
		}
		clientBounds := image.Rect(0, 0, rc.W, rc.H)
		if !band.In(clientBounds) {
			t.Fatalf("capture band %v exceeds client bounds %v", band, clientBounds)
		}
		for _, n := range []int{3, 4} {
			lay, layOK := ComputeMayhemLayout(rc, n, 1.0, nil)
			if !layOK {
				t.Fatalf("ComputeMayhemLayout(%+v, %d) failed", rc, n)
			}
			if !lay.CaptureBand.In(band) {
				t.Fatalf("layout(%d).CaptureBand %v not covered by union band %v", n, lay.CaptureBand, band)
			}
		}
	}
	if _, ok := ComputeMayhemCaptureUnionBand(MayhemRecognizerRect{W: 160, H: 120}, nil); ok {
		t.Fatal("expected tiny window rect to fail capture union band")
	}

	if runtime.GOOS != "windows" {
		cap := newPlatformMayhemCapturer()
		defer cap.Close()
		if cap.EngineName() != "stub" {
			t.Fatalf("non-windows capturer engine = %q, want stub", cap.EngineName())
		}
		if _, ok, err := cap.Capture(nil); ok || err != nil {
			t.Fatalf("non-windows capturer returned ok=%v err=%v, want false/nil", ok, err)
		}
		ocr := newPlatformMayhemOCR()
		if ocr.Available() {
			t.Fatal("non-windows OCR stub must report Available()=false")
		}
	}
}

func TestR325W3T11SubprocessLifecycleEOFAndOversizedStdin(t *testing.T) {
	t.Run("stop-and-oversized-stdin-dropped", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()

		done := make(chan int, 1)
		go func() {
			done <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer:        &stubMayhemCapturerForTest{},
				OCR:             &fakeMayhemOCR{available: false},
				MetricsInterval: 50 * time.Millisecond,
				PID:             4242,
			})
			_ = outW.Close()
		}()

		reader := NewMayhemRecognizerLineReader(outR)
		readyMsg, err := reader.ReadMessage()
		if err != nil {
			t.Fatalf("read ready: %v", err)
		}
		if readyMsg.Type != MayhemMsgReady || readyMsg.Ready == nil || readyMsg.Ready.PID != 4242 || readyMsg.Ready.CaptureEngine != "fake" {
			t.Fatalf("unexpected ready message: %+v", readyMsg)
		}

		// 写入 >256 KiB 超长行与非法 JSON，验证子进程丢弃不崩溃并上报脱敏协议错误。
		oversized := append(bytes.Repeat([]byte("a"), MayhemRecognizerMaxLineBytes+512), '\n')
		if _, err := inW.Write(oversized); err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write([]byte("{invalid-json\n")); err != nil {
			t.Fatal(err)
		}

		// 随后发送合法 init_catalog + start + stop，验证子进程仍完全健康。
		catLines, err := EncodeMayhemInitCatalogCommands([]MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range catLines {
			if _, err := inW.Write(line); err != nil {
				t.Fatal(err)
			}
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
			Cmd:         MayhemCmdStart,
			Seq:         1,
			GameIDHash:  "deadbeef00112233",
			ChampionID:  145,
			OverlayEmit: false,
			Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
		}); err != nil {
			t.Fatal(err)
		}
		if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "test-stop"}); err != nil {
			t.Fatal(err)
		}
		_ = inW.Close()

		var sawProtocolErr bool
		for {
			msg, err := reader.ReadMessage()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read stdout msg: %v", err)
			}
			if msg.Type == MayhemMsgDiag && msg.Diag != nil && msg.Diag.Event == "mayhem_recognizer_protocol_error" {
				sawProtocolErr = true
			}
		}
		if !sawProtocolErr {
			t.Fatal("expected protocol_error diag for oversized/invalid stdin line")
		}
		if code := <-done; code != 0 {
			t.Fatalf("subprocess exit code = %d, want 0", code)
		}
	})

	t.Run("stdin-eof-exits-cleanly-no-orphan", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan int, 1)
		go func() {
			done <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
				Capturer: &stubMayhemCapturerForTest{},
				OCR:      &fakeMayhemOCR{available: false},
			})
			_ = outW.Close()
		}()
		reader := NewMayhemRecognizerLineReader(outR)
		if _, err := reader.ReadMessage(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		// 模拟父进程异常退出导致 stdin EOF。
		_ = inW.Close()
		select {
		case code := <-done:
			if code != 0 {
				t.Fatalf("eof exit code = %d, want 0", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("subprocess did not exit after stdin EOF")
		}
	})
}

type stubMayhemCapturerForTest struct{}

func (s *stubMayhemCapturerForTest) EngineName() string { return "fake" }
func (s *stubMayhemCapturerForTest) Capture(_ *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	return MayhemCapturedFrame{CaptureEngine: "fake"}, false, nil
}
func (s *stubMayhemCapturerForTest) Close() {}

type scriptedMayhemCapturer struct {
	mu     sync.Mutex
	frames []MayhemCapturedFrame
	idx    int
	doneCh chan struct{}
	closed bool
}

func (c *scriptedMayhemCapturer) EngineName() string { return "bitblt" }

func (c *scriptedMayhemCapturer) Capture(_ *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idx >= len(c.frames) {
		if !c.closed && c.doneCh != nil {
			c.closed = true
			close(c.doneCh)
		}
		return MayhemCapturedFrame{CaptureEngine: "bitblt"}, false, nil
	}
	f := c.frames[c.idx]
	c.idx++
	return f, !f.View.Empty() || f.WindowFound, nil
}

func (c *scriptedMayhemCapturer) Close() {}

// paintPatternedCardSlots 在合成三卡帧上绘制可区分的图标纹样与文字笔画，使：
// 槽 0 图标唯一命中、槽 1 图标与另一候选碰撞触发 OCR 并产出 title_cache、槽 2 图标与 OCR 均不命中计为 unknown。
func paintPatternedCardSlots(
	rect MayhemRecognizerRect,
	slot0Mode string, // "old" | "smoke" | "new"
) MayhemPixelView {
	base := buildSyntheticPanelFrame(rect, 3, MayhemRarityGold, false, true, false)
	lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	setPx := func(x, y int, c color.NRGBA) {
		if x < base.Bounds.Min.X || x >= base.Bounds.Max.X || y < base.Bounds.Min.Y || y >= base.Bounds.Max.Y {
			return
		}
		off := (y-base.Bounds.Min.Y)*base.Stride + (x-base.Bounds.Min.X)*4
		base.Pix[off] = c.R
		base.Pix[off+1] = c.G
		base.Pix[off+2] = c.B
		base.Pix[off+3] = 255
	}
	fill := func(r image.Rectangle, c color.NRGBA) {
		r = r.Intersect(base.Bounds)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				setPx(x, y, c)
			}
		}
	}
	drawIconPattern := func(ir image.Rectangle, kind string) {
		fill(ir, color.NRGBA{R: 18, G: 22, B: 30, A: 255})
		switch kind {
		case "diag":
			for y := ir.Min.Y + 4; y < ir.Max.Y-4; y++ {
				for x := ir.Min.X + 4; x < ir.Max.X-4; x++ {
					fx := float64(x-ir.Min.X) / float64(mayhemMaxInt(1, ir.Dx()))
					fy := float64(y-ir.Min.Y) / float64(mayhemMaxInt(1, ir.Dy()))
					if (fx-fy)*(fx-fy) < 0.03 {
						setPx(x, y, color.NRGBA{R: 245, G: 210, B: 95, A: 255})
					}
				}
			}
		case "cross":
			cx := (ir.Min.X + ir.Max.X) / 2
			cy := (ir.Min.Y + ir.Max.Y) / 2
			fill(image.Rect(cx-ir.Dx()/6, ir.Min.Y+4, cx+ir.Dx()/6, ir.Max.Y-4), color.NRGBA{R: 230, G: 240, B: 255, A: 255})
			fill(image.Rect(ir.Min.X+4, cy-ir.Dy()/6, ir.Max.X-4, cy+ir.Dy()/6), color.NRGBA{R: 230, G: 240, B: 255, A: 255})
		case "smoke":
			// 高亮翻滚浓烟（保留高对比烟雾条纹同时与原图标产生极大 MAD，稳定触发单槽刷新清旧）。
			fill(ir, color.NRGBA{R: 245, G: 240, B: 230, A: 255})
			fill(image.Rect(ir.Min.X+4, ir.Min.Y+4, ir.Max.X-4, ir.Min.Y+ir.Dy()/3), color.NRGBA{R: 150, G: 145, B: 140, A: 255})
		case "ring":
			cx := float64(ir.Min.X+ir.Max.X) / 2.0
			cy := float64(ir.Min.Y+ir.Max.Y) / 2.0
			rad := float64(mayhemMinInt(ir.Dx(), ir.Dy())) * 0.34
			for y := ir.Min.Y; y < ir.Max.Y; y++ {
				for x := ir.Min.X; x < ir.Max.X; x++ {
					dx := float64(x) - cx
					dy := float64(y) - cy
					d := dx*dx + dy*dy
					if d > (rad*0.5)*(rad*0.5) && d < (rad*1.1)*(rad*1.1) {
						setPx(x, y, color.NRGBA{R: 120, G: 235, B: 215, A: 255})
					}
				}
			}
		case "checker":
			for y := ir.Min.Y + 4; y < ir.Max.Y-4; y++ {
				for x := ir.Min.X + 4; x < ir.Max.X-4; x++ {
					if ((x-ir.Min.X)/12+(y-ir.Min.Y)/12)%2 == 0 {
						setPx(x, y, color.NRGBA{R: 215, G: 130, B: 240, A: 255})
					}
				}
			}
		}
	}
	drawTitleGlyph := func(tr image.Rectangle, bars int) {
		fill(tr, color.NRGBA{R: 8, G: 14, B: 18, A: 255})
		w := tr.Dx() / (bars*2 + 2)
		if w < 4 {
			w = 4
		}
		for i := 0; i < bars; i++ {
			x0 := tr.Min.X + tr.Dx()/6 + i*w*2
			fill(image.Rect(x0, tr.Min.Y+tr.Dy()/4, x0+w, tr.Max.Y-tr.Dy()/4), color.NRGBA{R: 245, G: 240, B: 225, A: 255})
		}
	}

	switch slot0Mode {
	case "old":
		drawIconPattern(lay.Slots[0].IconRect, "diag")
		drawTitleGlyph(lay.Slots[0].TitleRect, 3)
	case "smoke":
		drawIconPattern(lay.Slots[0].IconRect, "smoke")
		fill(lay.Slots[0].TitleRect, color.NRGBA{R: 240, G: 235, B: 225, A: 255})
	case "new":
		drawIconPattern(lay.Slots[0].IconRect, "cross")
		drawTitleGlyph(lay.Slots[0].TitleRect, 4)
	}
	// 槽 1：共用图标 ring，靠 OCR 区分；绘制清晰标题条生成有效指纹以触发 title_cache 回写。
	drawIconPattern(lay.Slots[1].IconRect, "ring")
	drawTitleGlyph(lay.Slots[1].TitleRect, 5)
	// 槽 2：未知图案，词典无匹配且 OCR 返回空，触发 unknown_count=1。
	drawIconPattern(lay.Slots[2].IconRect, "checker")
	drawTitleGlyph(lay.Slots[2].TitleRect, 2)
	return base
}

func TestR325W3T11SubprocessRoundD12DiagMetricsAndTitleCache(t *testing.T) {
	rect := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	lay, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	frameOld := paintPatternedCardSlots(rect, "old")
	frameSmoke := paintPatternedCardSlots(rect, "smoke")
	frameNew := paintPatternedCardSlots(rect, "new")
	// 空白游戏背景帧（模拟面板选完关闭）。
	bgImg := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	for y := 0; y < rect.H; y++ {
		for x := 0; x < rect.W; x++ {
			bgImg.SetNRGBA(x, y, color.NRGBA{R: 50, G: 72, B: 90, A: 255})
		}
	}
	frameGone := NewMayhemPixelViewFromImage(bgImg, image.Point{})

	vecOld, _ := ExtractMayhemIconVector(frameOld, lay.Slots[0].IconRect)
	vecNew, _ := ExtractMayhemIconVector(frameNew, lay.Slots[0].IconRect)
	vecRing, _ := ExtractMayhemIconVector(frameOld, lay.Slots[1].IconRect)

	catalog := []MayhemCatalogEntry{
		{ID: 1001, Name: "利刃冲锋", Rarity: MayhemRarityGold, IconVec: append([]byte(nil), vecOld[:]...)},
		{ID: 1002, Name: "星界十字", Rarity: MayhemRarityGold, IconVec: append([]byte(nil), vecNew[:]...)},
		// 两条同图标碰撞海克斯，迫使槽 1 走第 3 层 OCR 并回写 title_cache。
		{ID: 2001, Name: "黄金回响", Rarity: MayhemRarityGold, IconVec: append([]byte(nil), vecRing[:]...)},
		{ID: 2002, Name: "黄金壁垒", Rarity: MayhemRarityGold, IconVec: append([]byte(nil), vecRing[:]...)},
	}

	mkFrame := func(v MayhemPixelView) MayhemCapturedFrame {
		return MayhemCapturedFrame{
			View:          v,
			GameRect:      rect,
			DPIScale:      1.0,
			WindowMode:    MayhemWindowModeBorderless,
			CaptureMs:     1.2,
			CaptureEngine: "bitblt",
			WindowFound:   true,
			Foreground:    true,
		}
	}

	scripted := &scriptedMayhemCapturer{
		frames: []MayhemCapturedFrame{
			mkFrame(frameOld),   // appear 1
			mkFrame(frameOld),   // appear 2 -> enterActive (slot0=icon, slot1=ocr+title_cache, slot2=unknown)
			mkFrame(frameSmoke), // slot0 刷新清旧 (clearMs > 0)
			mkFrame(frameNew),   // slot0 离开烟雾进入新卡首帧（更新 prev）
			mkFrame(frameNew),   // slot0 新卡停稳 1（stableStreak=1）
			mkFrame(frameNew),   // slot0 新卡停稳 2 -> reroll ready (readyMs > 0)
			mkFrame(frameGone),  // disappear 1
			mkFrame(frameGone),  // disappear 2 -> 触发面板消失与轮次收尾日志
		},
		doneCh: make(chan struct{}),
	}

	// 单调推进时钟，每次抓帧推进 80ms，确保 clearMs/readyMs/durationMs 为确定性正值。
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var tickCount atomic.Int64
	clock := func() time.Time {
		n := tickCount.Add(1)
		return baseTime.Add(time.Duration(n) * 80 * time.Millisecond)
	}

	ocr := &fakeMayhemOCR{
		available: true,
		fn: func(_ MayhemPixelView, r image.Rectangle) (MayhemOCRResult, error) {
			// 仅对槽 1 返回准确文本，槽 2 返回空以验证 unknown_count。
			cx := (r.Min.X + r.Max.X) / 2
			if absInt(cx-(lay.Slots[1].TitleRect.Min.X+lay.Slots[1].TitleRect.Max.X)/2) < 40 {
				return MayhemOCRResult{Text: "黄金回响", Confidence: 0.96}, nil
			}
			return MayhemOCRResult{}, nil
		},
	}

	engCfg := DefaultMayhemEngineConfig()
	engCfg.IdlePollInterval = 12 * time.Millisecond
	engCfg.ActivePollInterval = 12 * time.Millisecond

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	procDone := make(chan int, 1)
	go func() {
		procDone <- runMayhemRecognizerProcess(inR, outW, &MayhemRecognizerProcConfig{
			Capturer:        scripted,
			OCR:             ocr,
			EngineCfg:       &engCfg,
			MetricsInterval: 200 * time.Millisecond,
			Now:             clock,
			PID:             9527,
		})
		_ = outW.Close()
	}()

	var (
		mu          sync.Mutex
		diags       []MayhemRecognizerDiagEvent
		titleCaches []MayhemRecognizerTitleCacheEvent
		metricsEvs  []MayhemRecognizerMetricsEvent
		states      []MayhemRecognizerStateEvent
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		reader := NewMayhemRecognizerLineReader(outR)
		for {
			msg, err := reader.ReadMessage()
			if err != nil {
				return
			}
			mu.Lock()
			switch msg.Type {
			case MayhemMsgDiag:
				if msg.Diag != nil {
					diags = append(diags, *msg.Diag)
				}
			case MayhemMsgTitleCache:
				if msg.TitleCache != nil {
					titleCaches = append(titleCaches, *msg.TitleCache)
				}
			case MayhemMsgMetrics:
				if msg.Metrics != nil {
					metricsEvs = append(metricsEvs, *msg.Metrics)
				}
			case MayhemMsgState:
				if msg.State != nil {
					states = append(states, *msg.State)
				}
			}
			mu.Unlock()
		}
	}()

	initLines, err := EncodeMayhemInitCatalogCommands(catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range initLines {
		if _, err := inW.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{
		Cmd:         MayhemCmdStart,
		Seq:         1,
		GameIDHash:  "a1b2c3d4e5f60708",
		ChampionID:  145,
		Patch:       "16.23",
		OverlayEmit: false,
		Settings:    &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-scripted.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scripted frames")
	}
	// 稍候最后一帧写完再发 stop。
	time.Sleep(40 * time.Millisecond)
	_ = WriteMayhemRecognizerLine(inW, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "done"})
	_ = inW.Close()

	if code := <-procDone; code != 0 {
		t.Fatalf("proc exit code = %d, want 0", code)
	}
	<-readDone

	mu.Lock()
	defer mu.Unlock()

	if len(titleCaches) == 0 || len(titleCaches[0].Entries) == 0 || titleCaches[0].Entries[0].AugmentID != 2001 {
		t.Fatalf("expected stdout title_cache for OCR learned augment 2001, got %+v", titleCaches)
	}
	if len(metricsEvs) == 0 {
		t.Fatal("expected at least one stdout metrics event before exit")
	}
	if len(states) < 4 {
		t.Fatalf("expected appear + reroll clear + reroll ready + disappear state events, got %d", len(states))
	}

	var sawAppear, sawReroll, sawDisappear bool
	for _, d := range diags {
		if bad := findForbiddenMayhemDiagKey(d.Payload); bad != "" {
			t.Fatalf("forbidden diagnostic key %q in %+v", bad, d.Payload)
		}
		if d.Event != "mayhem_augment_round_observed" {
			continue
		}
		if d.Payload["resolution"] != "1920x1080" || d.Payload["window_mode"] != MayhemWindowModeBorderless {
			t.Fatalf("missing resolution/window_mode in round diag: %+v", d.Payload)
		}
		if int64FromAny(d.Payload["unknown_count"]) != 1 {
			t.Fatalf("expected unknown_count=1, got %+v", d.Payload)
		}
		switch d.Payload["trigger"] {
		case MayhemTriggerAppear:
			sawAppear = true
		case MayhemTriggerReroll:
			sawReroll = true
			if int64FromAny(d.Payload["clear_ms"]) <= 0 {
				t.Fatalf("reroll diag expected clear_ms > 0, got %+v", d.Payload)
			}
			if int64FromAny(d.Payload["ready_ms"]) <= 0 {
				t.Fatalf("reroll diag expected ready_ms > 0, got %+v", d.Payload)
			}
		case MayhemTriggerDisappear:
			sawDisappear = true
			if int64FromAny(d.Payload["duration_ms"]) <= 0 || int64FromAny(d.Payload["reroll_count"]) < 1 {
				t.Fatalf("disappear diag missing timeline summary: %+v", d.Payload)
			}
		}
	}
	if !sawAppear || !sawReroll || !sawDisappear {
		t.Fatalf("incomplete round diag timeline: appear=%v reroll=%v disappear=%v, diags=%+v", sawAppear, sawReroll, sawDisappear, diags)
	}
}

func TestR325W3T11SupervisorStartsOnlyInMayhemAndStopsOnLeaveOrDisable(t *testing.T) {
	a, store := r325T11NewTestApp(t)
	defer RegisterMayhemRuntimeStatusProvider(nil)

	var (
		lcuMu        sync.Mutex
		sessionQueue int64  = 450 // 初始为普通大乱斗（非海斗）
		sessionMode  string = "ARAM"
		sessionLabel string = "ARAM"
		sessionMap   int64  = 12
		gameID       int64  = 88001
		liveGameEnd  bool
	)

	client := &LCUClient{
		baseURL: "https://127.0.0.1:29998",
		token:   "mock-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				lcuMu.Lock()
				defer lcuMu.Unlock()
				switch r.URL.Path {
				case "/lol-gameflow/v1/session":
					body := fmt.Sprintf(`{"gameData":{"gameId":%d,"queue":{"id":%d,"gameMode":%q,"mapId":%d,"name":%q},"teamOne":[{"puuid":"self-puuid","championId":145}]},"map":{"id":%d,"gameMode":%q}}`,
						gameID, sessionQueue, sessionMode, sessionMap, sessionLabel, sessionMap, sessionMode)
					return r325JSONResp(http.StatusOK, body), nil
				case "/lol-game-settings/v1/game-settings":
					return r325JSONResp(http.StatusOK, `{"General":{"WindowMode":"2"}}`), nil
				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}

	a.mu.Lock()
	a.lcu = client
	a.connected = true
	a.summoner = Summoner{PUUID: "self-puuid"}
	a.assetClientVersion = "16.23"
	a.mu.Unlock()

	a.liveClientAllGameData = func(_ context.Context) ([]byte, int, error) {
		lcuMu.Lock()
		ended := liveGameEnd
		lcuMu.Unlock()
		if ended {
			return []byte(`{"activePlayer":{"level":11},"gameData":{"gameMode":"KIWI","gameTime":612.5},"events":{"Events":[{"EventName":"GameEnd"}]}}`), http.StatusOK, nil
		}
		return []byte(`{"activePlayer":{"level":6},"gameData":{"gameMode":"KIWI","gameTime":42.5},"events":{"Events":[]}}`), http.StatusOK, nil
	}

	var (
		procMu       sync.Mutex
		startedProcs []*r325T11FakePipeProc
		receivedCmds []MayhemRecognizerCommand
	)

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval: 30 * time.Millisecond,
		GameTickInterval: 40 * time.Millisecond,
		StopGraceTimeout: 300 * time.Millisecond,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			procMu.Lock()
			p := newR325T11FakePipeProc(10000 + len(startedProcs))
			startedProcs = append(startedProcs, p)
			procMu.Unlock()

			// 模拟子进程握手与消费 stdin 命令。
			go func(fp *r325T11FakePipeProc) {
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{
					Type:           MayhemMsgReady,
					PID:            fp.pid,
					CaptureEngine:  "bitblt",
					OCRZhAvailable: true,
					Templates:      1,
				})
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil {
						fp.finish(nil)
						return
					}
					procMu.Lock()
					receivedCmds = append(receivedCmds, cmd)
					procMu.Unlock()
					if cmd.Cmd == MayhemCmdStop {
						fp.finish(nil)
						return
					}
				}
			}(p)
			return p, nil
		},
	})
	a.mayhemRecognizer = sup
	RegisterMayhemRuntimeStatusProvider(func(target *app) (string, string) {
		if target == nil || target.mayhemRecognizer == nil {
			return "", ""
		}
		return target.mayhemRecognizer.RecognizerState(), target.mayhemRecognizer.OverlayMode()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup.Start(ctx)
	defer sup.Stop("test-cleanup")

	// 1. 普通大乱斗 InProgress：严禁启动子进程。
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "InProgress"
	a.gameplayFlow.mu.Unlock()
	sup.TriggerSync()
	time.Sleep(80 * time.Millisecond)
	procMu.Lock()
	launchCount := len(startedProcs)
	procMu.Unlock()
	if launchCount != 0 {
		t.Fatalf("non-mayhem match must not launch recognizer, got %d launches", launchCount)
	}
	if rt := a.CurrentMayhemRuntimeState(context.Background()); rt.RecognizerState != MayhemRecognizerStateOff {
		t.Fatalf("expected runtime-state off for non-mayhem, got %+v", rt)
	}

	// 2. 切换为海斗经典版（hextech-classic）：仍严禁启动。
	lcuMu.Lock()
	sessionQueue = 2400
	sessionMode = "KIWI"
	sessionLabel = "海克斯大乱斗：经典模式版"
	lcuMu.Unlock()
	sup.flowCacheMu.Lock()
	sup.flowCache = mayhemFlowCacheEntry{}
	sup.flowCacheMu.Unlock()
	sup.TriggerSync()
	time.Sleep(80 * time.Millisecond)
	procMu.Lock()
	launchCount = len(startedProcs)
	procMu.Unlock()
	if launchCount != 0 {
		t.Fatalf("hextech-classic must not launch recognizer, got %d launches", launchCount)
	}

	// 3. 切换为真正海克斯大乱斗，但在 ChampSelect 阶段：严禁启动。
	lcuMu.Lock()
	sessionQueue = 2400
	sessionMode = "KIWI"
	sessionLabel = "ARAM_MAYHEM"
	lcuMu.Unlock()
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "ChampSelect"
	a.gameplayFlow.mu.Unlock()
	sup.flowCacheMu.Lock()
	sup.flowCache = mayhemFlowCacheEntry{}
	sup.flowCacheMu.Unlock()
	sup.TriggerSync()
	time.Sleep(80 * time.Millisecond)
	procMu.Lock()
	launchCount = len(startedProcs)
	procMu.Unlock()
	if launchCount != 0 {
		t.Fatalf("ChampSelect must not launch recognizer, got %d launches", launchCount)
	}

	// 4. 进入海斗 InProgress 且开关开启：立即启动，接入 runtime-state=running & log-only，并下发 init_catalog/start/game_tick。
	a.gameplayFlow.mu.Lock()
	a.gameplayFlow.phase = "InProgress"
	a.gameplayFlow.mu.Unlock()
	sup.TriggerSync()

	r325T11WaitCondition(t, 2*time.Second, "recognizer running", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateRunning
	})
	rt := a.CurrentMayhemRuntimeState(context.Background())
	if rt.RecognizerState != MayhemRecognizerStateRunning || rt.OverlayMode != MayhemOverlayModeLogOnly {
		t.Fatalf("runtime-state = %+v, want running/log-only", rt)
	}
	r325T11WaitCondition(t, 2*time.Second, "init_catalog + start + game_tick sent", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		var hasInit, hasStart, hasTick bool
		for _, c := range receivedCmds {
			switch c.Cmd {
			case MayhemCmdInitCatalog:
				hasInit = true
			case MayhemCmdStart:
				if !c.OverlayEmit && c.ChampionID == 145 {
					hasStart = true
				}
			case MayhemCmdGameTick:
				if c.GameTimeSec == 42.5 && c.Level == 6 {
					hasTick = true
				}
			}
		}
		return hasInit && hasStart && hasTick
	})

	// 5. 经 POST /api/ui-preferences 关闭子开关 recommendBadge：只热下发 settings，不重启子进程。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/ui-preferences", strings.NewReader(`{"mode":"update","mayhemAssist":{"recommendBadge":false}}`))
	a.handleUIPreferencesWithMayhemSync(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST ui-preferences status=%d body=%s", rec.Code, rec.Body.String())
	}
	r325T11WaitCondition(t, 2*time.Second, "hot settings update", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		for _, c := range receivedCmds {
			if c.Cmd == MayhemCmdSettings && c.Settings != nil && !c.Settings.RecommendBadge {
				return true
			}
		}
		return false
	})
	procMu.Lock()
	launchCount = len(startedProcs)
	procMu.Unlock()
	if launchCount != 1 {
		t.Fatalf("sub-toggle should not restart subprocess, launches=%d", launchCount)
	}

	// 6. 关闭总开关 enabled=false：立即停止并回收子进程（不留僵尸）。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/ui-preferences", strings.NewReader(`{"mode":"update","mayhemAssist":{"enabled":false}}`))
	a.handleUIPreferencesWithMayhemSync(rec2, req2)
	r325T11WaitCondition(t, 2*time.Second, "stopped on disable", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return sup.RecognizerState() == MayhemRecognizerStateOff && len(startedProcs) == 1 && startedProcs[0].waited.Load()
	})

	// 7. 局内重新开启总开关：立即重新拉起。
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/api/ui-preferences", strings.NewReader(`{"mode":"update","mayhemAssist":{"enabled":true}}`))
	a.handleUIPreferencesWithMayhemSync(rec3, req3)
	r325T11WaitCondition(t, 2*time.Second, "restarted on re-enable", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return sup.RecognizerState() == MayhemRecognizerStateRunning && len(startedProcs) == 2
	})

	// 8. 2999 报 GameEnd：立即停止并回收，且同一局不再重启。
	lcuMu.Lock()
	liveGameEnd = true
	lcuMu.Unlock()
	r325T11WaitCondition(t, 2*time.Second, "stopped on live GameEnd", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return sup.RecognizerState() == MayhemRecognizerStateOff && startedProcs[1].waited.Load()
	})

	// 确认日志记录了生命周期事件。
	diags := r325T11ReadDiagnostics(t, store)
	var sawLifecycleStart, sawLifecycleStop bool
	for _, d := range diags {
		if d["event"] == "mayhem_recognizer_lifecycle" {
			if d["action"] == "start" {
				sawLifecycleStart = true
			}
			if d["action"] == "stop" {
				sawLifecycleStop = true
			}
		}
	}
	if !sawLifecycleStart || !sawLifecycleStop {
		t.Fatalf("missing lifecycle diagnostics: start=%v stop=%v", sawLifecycleStart, sawLifecycleStop)
	}
}

func TestR325W3T11SupervisorCrashBackoffLimitAndReset(t *testing.T) {
	a, store := r325T11NewTestApp(t)

	var (
		mu          sync.Mutex
		launchTimes []time.Time
		sessionKey  = "game:1001"
		shouldRun   = true
		crashMode   = true
	)

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		BaseBackoff:      25 * time.Millisecond,
		MaxBackoff:       120 * time.Millisecond,
		MaxRestarts:      3,
		SyncPollInterval: 30 * time.Millisecond,
		GameTickInterval: time.Hour,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			mu.Lock()
			defer mu.Unlock()
			return MayhemRecognizerMatchDecision{
				ShouldRun:  shouldRun,
				Reason:     "test",
				GameID:     1001,
				GameIDHash: "1122334455667788",
				ChampionID: 145,
				SessionKey: sessionKey,
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			mu.Lock()
			launchTimes = append(launchTimes, time.Now())
			shouldCrash := crashMode
			idx := len(launchTimes)
			mu.Unlock()

			p := newR325T11FakePipeProc(20000 + idx)
			go func(fp *r325T11FakePipeProc, doCrash bool) {
				if doCrash {
					// 模拟启动后瞬间崩溃退出。
					fp.finish(errors.New("exit status 2"))
					return
				}
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{
					Type:          MayhemMsgReady,
					PID:           fp.pid,
					CaptureEngine: "bitblt",
				})
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil || cmd.Cmd == MayhemCmdStop {
						fp.finish(nil)
						return
					}
				}
			}(p, shouldCrash)
			return p, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup.Start(ctx)
	defer sup.Stop("test-end")

	// 初始启动 1 次 + 3 次退避重启 = 总计 4 次启动后达到上限，进入 failed 状态。
	r325T11WaitCondition(t, 3*time.Second, "restart exhausted failed state", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateFailed
	})
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	gotLaunches := len(launchTimes)
	timesCopy := append([]time.Time(nil), launchTimes...)
	mu.Unlock()
	if gotLaunches != 4 {
		t.Fatalf("expected 1 initial + 3 retries = 4 launches before exhaustion, got %d", gotLaunches)
	}
	// 指数退避校验：第 3 次间隔（100ms）应明显大于第 1 次间隔（25ms）。
	gap1 := timesCopy[1].Sub(timesCopy[0])
	gap3 := timesCopy[3].Sub(timesCopy[2])
	if gap3 <= gap1 {
		t.Fatalf("expected exponential backoff growth: gap1=%v gap3=%v", gap1, gap3)
	}

	// 验证退避日志与上限日志。
	diags := r325T11ReadDiagnostics(t, store)
	var sawExhausted bool
	for _, d := range diags {
		if d["event"] == "mayhem_recognizer_lifecycle" && d["action"] == "restart_exhausted" {
			sawExhausted = true
		}
	}
	if !sawExhausted {
		t.Fatal("expected restart_exhausted lifecycle diagnostic")
	}

	// 换新局后应重置崩溃上限并成功恢复到 running。
	mu.Lock()
	crashMode = false
	sessionKey = "game:1002"
	mu.Unlock()
	sup.TriggerSync()

	r325T11WaitCondition(t, 2*time.Second, "recovered on new game", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateRunning
	})
}

func TestR325W3T11SupervisorOversizedAndMalformedStdoutDropped(t *testing.T) {
	a, store := r325T11NewTestApp(t)

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval:    50 * time.Millisecond,
		GameTickInterval:    time.Hour,
		ProtocolErrInterval: 50 * time.Millisecond,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				GameID:     5001,
				GameIDHash: "cafebabe00112233",
				ChampionID: 145,
				SessionKey: "game:5001",
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			// proc 仅在本次启动回调内部使用，改为局部变量避免多余的外层捕获写。
			proc := newR325T11FakePipeProc(30001)
			go func(fp *r325T11FakePipeProc) {
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
				// 1. 发送 >300 KiB 超长垃圾行。
				oversized := append(bytes.Repeat([]byte("X"), MayhemRecognizerMaxLineBytes+40*1024), '\n')
				_, _ = fp.stdoutW.Write(oversized)
				// 2. 发送非法 JSON 行。
				_, _ = fp.stdoutW.Write([]byte("not-valid-json\n"))
				// 3. 发送后续合法诊断事件，验证管道恢复不受影响。
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerDiagEvent{
					Type:  MayhemMsgDiag,
					Event: "mayhem_augment_round_observed",
					Payload: map[string]any{
						"game_id_hash":  "cafebabe00112233",
						"round":         1,
						"trigger":       MayhemTriggerAppear,
						"unknown_count": 0,
						"resolution":    "1920x1080",
						"window_mode":   "borderless",
						"clear_ms":      0,
						"ready_ms":      120,
						"slots": []MayhemRecognizerDiagSlot{
							{Slot: 0, Method: MayhemMethodIcon, AugmentID: 1001, Confidence: 0.95, ElapsedMs: 2},
						},
					},
				})
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil || cmd.Cmd == MayhemCmdStop {
						fp.finish(nil)
						return
					}
				}
			}(proc)
			return proc, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup.Start(ctx)
	defer sup.Stop("test-end")

	r325T11WaitCondition(t, 2*time.Second, "protocol error + valid diag persisted", func() bool {
		diags := r325T11ReadDiagnostics(t, store)
		var sawProtoErr, sawRoundDiag bool
		for _, d := range diags {
			if d["event"] == "mayhem_recognizer_protocol_error" && d["reason"] == "line_too_long" {
				sawProtoErr = true
			}
			if d["event"] == "mayhem_augment_round_observed" && d["resolution"] == "1920x1080" {
				sawRoundDiag = true
			}
		}
		return sawProtoErr && sawRoundDiag
	})
	if sup.RecognizerState() != MayhemRecognizerStateRunning {
		t.Fatalf("supervisor state after oversized line = %q, want running", sup.RecognizerState())
	}
}

func TestR325W3T11SupervisorTitleCachePersistAndReloadViaInitCatalog(t *testing.T) {
	a, store := r325T11NewTestApp(t)

	validFP := strings.Repeat("a1", 32) // 64 hex = 256-bit 指纹
	entry := MayhemTitleCacheEntry{
		Fingerprint: validFP,
		AspectQ:     35,
		AugmentID:   2091,
		Rarity:      MayhemRarityGold,
	}

	// 第 1 阶段：假子进程输出 title_cache，验证主后端原子落盘到 mayhem-title-fingerprints.json。
	sup1 := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval: 50 * time.Millisecond,
		GameTickInterval: time.Hour,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 2091, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				GameID:     6001,
				GameIDHash: "1234567890abcdef",
				ChampionID: 145,
				SessionKey: "game:6001",
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			p := newR325T11FakePipeProc(40001)
			go func(fp *r325T11FakePipeProc) {
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerTitleCacheEvent{
					Type:    MayhemMsgTitleCache,
					Replace: false,
					Entries: []MayhemTitleCacheEntry{entry},
				})
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil || cmd.Cmd == MayhemCmdStop {
						fp.finish(nil)
						return
					}
				}
			}(p)
			return p, nil
		},
	})
	ctx1, cancel1 := context.WithCancel(context.Background())
	sup1.Start(ctx1)
	r325T11WaitCondition(t, 2*time.Second, "title cache file persisted", func() bool {
		raw, err := readLocalStoreFile(store, mayhemTitleCacheFileName)
		return err == nil && bytes.Contains(raw, []byte(validFP))
	})
	sup1.Stop("phase1-done")
	cancel1()

	// 验证落盘文件大小与反序列化内容严格合法。
	raw, err := readLocalStoreFile(store, mayhemTitleCacheFileName)
	if err != nil {
		t.Fatalf("read persisted title cache: %v", err)
	}
	if len(raw) > MayhemTitleCacheMaxBytes {
		t.Fatalf("persisted title cache size %d > 128 KiB", len(raw))
	}

	// 第 2 阶段：新监管器启动时应从磁盘读取并经 stdin init_catalog 下发给新子进程。
	var (
		initMu          sync.Mutex
		reloadedEntries []MayhemTitleCacheEntry
	)
	sup2 := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval: 50 * time.Millisecond,
		GameTickInterval: time.Hour,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 2091, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				GameID:     6002,
				GameIDHash: "fedcba0987654321",
				ChampionID: 145,
				SessionKey: "game:6002",
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			p := newR325T11FakePipeProc(40002)
			go func(fp *r325T11FakePipeProc) {
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, err := reader.ReadCommand()
					if err != nil {
						fp.finish(nil)
						return
					}
					if cmd.Cmd == MayhemCmdInitCatalog && len(cmd.TitleCache) > 0 {
						initMu.Lock()
						reloadedEntries = append(reloadedEntries, cmd.TitleCache...)
						initMu.Unlock()
					}
					if cmd.Cmd == MayhemCmdStop {
						fp.finish(nil)
						return
					}
				}
			}(p)
			return p, nil
		},
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	sup2.Start(ctx2)
	defer sup2.Stop("phase2-done")

	r325T11WaitCondition(t, 2*time.Second, "init_catalog carries persisted title cache", func() bool {
		initMu.Lock()
		defer initMu.Unlock()
		return len(reloadedEntries) == 1 && reloadedEntries[0].Fingerprint == validFP && reloadedEntries[0].AugmentID == 2091
	})
}

func TestR325W3T11OverlayEmitFalseAndInGameStateHandlerContract(t *testing.T) {
	a, store := r325T11NewTestApp(t)
	defer SetMayhemInGameStateHandler(nil)

	var handlerCalls atomic.Int32
	var updatesMu sync.Mutex
	var updates []MayhemInGameStateUpdate
	SetMayhemInGameStateHandler(func(u MayhemInGameStateUpdate) {
		handlerCalls.Add(1)
		updatesMu.Lock()
		updates = append(updates, u)
		updatesMu.Unlock()
	})

	countMetrics := func() int {
		n := 0
		for _, d := range r325T11ReadDiagnostics(t, store) {
			if d["event"] == "mayhem_recognizer_metrics" {
				n++
			}
		}
		return n
	}

	runCase := func(overlayEmit bool) {
		beforeMetrics := countMetrics()
		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:        overlayEmit,
			SyncPollInterval:   40 * time.Millisecond,
			GameTickInterval:   time.Hour,
			RoundDiagMaxPerMin: 2, // 故意调低测试限频
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     7001,
					GameIDHash: "7777888899990000",
					ChampionID: 145,
					Patch:      "16.23",
					WindowMode: MayhemWindowModeBorderless,
					SessionKey: "game:7001",
					Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(50001)
				go func(fp *r325T11FakePipeProc) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{
						Type:      MayhemMsgState,
						Seq:       1,
						Visible:   true,
						Trigger:   MayhemTriggerAppear,
						Round:     1,
						Rarity:    MayhemRarityGold,
						CardCount: 3,
						GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
						Slots: []MayhemRecognizerSlotState{
							{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1001, Method: MayhemMethodIcon, Confidence: 0.96, ElapsedMs: 2},
						},
						ReadyMs: 110,
					})
					// 发送 4 条轮次日志测试限频（上限 2 条）与 1 条含敏感像素键的载荷测试拦截。
					for i := 0; i < 4; i++ {
						_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerDiagEvent{
							Type:  MayhemMsgDiag,
							Event: "mayhem_augment_round_observed",
							Payload: map[string]any{
								"round":         i + 1,
								"trigger":       MayhemTriggerAppear,
								"unknown_count": 0,
								"resolution":    "1920x1080",
								"window_mode":   "borderless",
							},
						})
					}
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerDiagEvent{
						Type:  MayhemMsgDiag,
						Event: "mayhem_augment_round_observed",
						Payload: map[string]any{
							"round":      99,
							"pixel_data": "must-be-dropped",
						},
					})
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerMetricsEvent{
						Type:           MayhemMsgMetrics,
						WindowMs:       60000,
						CaptureP50Ms:   1.1,
						CaptureP95Ms:   2.3,
						RecognizeP50Ms: 3.5,
						RecognizeP95Ms: 9.8,
						Hits:           MayhemRecognizerHits{Icon: 3},
					})
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil || cmd.Cmd == MayhemCmdStop {
							fp.finish(nil)
							return
						}
					}
				}(p)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		r325T11WaitCondition(t, 2*time.Second, "metrics processed", func() bool {
			return countMetrics() > beforeMetrics
		})
		sup.Stop("case-done")
		cancel()
	}

	// 第一版默认 overlayEmit=false：即使注册回调也绝不推送（含停机路径）。
	runCase(false)
	if handlerCalls.Load() != 0 {
		t.Fatalf("overlayEmit=false must never invoke in-game state handler, got %d calls", handlerCalls.Load())
	}

	// 验证限频生效且无任何像素字段落盘进诊断日志。
	diags := r325T11ReadDiagnostics(t, store)
	roundCount := 0
	var sawDroppedMetric bool
	for _, d := range diags {
		if _, hasPix := d["pixel_data"]; hasPix {
			t.Fatalf("pixel_data leaked into diagnostic log: %+v", d)
		}
		if d["event"] == "mayhem_augment_round_observed" {
			roundCount++
		}
		if d["event"] == "mayhem_recognizer_metrics" && int64FromAny(d["dropped_diag_count"]) >= 2 {
			sawDroppedMetric = true
		}
	}
	if roundCount != 2 {
		t.Fatalf("rate limiter expected 2 round diag entries, got %d", roundCount)
	}
	if !sawDroppedMetric {
		t.Fatal("expected dropped_diag_count >= 2 reported in metrics")
	}

	// 开启 overlayEmit=true 时，进程内回调先收到可见态 MayhemInGameStateUpdate，停机时再补发一次 Visible:false 隐藏兜底。
	runCase(true)
	updatesMu.Lock()
	defer updatesMu.Unlock()
	if len(updates) != 2 {
		t.Fatalf("overlayEmit=true expected 2 handler calls (appear + stop hide fallback), got %d: %+v", len(updates), updates)
	}
	first := updates[0]
	if !first.OverlayEmit || first.ChampionID != 145 || !first.State.Visible || first.State.GameRect.W != 1920 || len(first.State.Slots) != 1 {
		t.Fatalf("unexpected first handler payload: %+v", first)
	}
	second := updates[1]
	if !second.OverlayEmit || second.ChampionID != 145 || second.State.Visible || second.State.Trigger != MayhemTriggerDisappear {
		t.Fatalf("unexpected stop hide fallback payload: %+v", second)
	}
}

func TestMayhemRecognizerSubprocessHelper(t *testing.T) {
	if os.Getenv("R325_T11_RECOGNIZER_HELPER") != "1" {
		return
	}
	flag.CommandLine = flag.NewFlagSet("mayhem-recognizer-child", flag.ExitOnError)
	mayhemRecognizerFlag = flag.Bool("mayhem-recognizer", false, "run as isolated mayhem augment recognizer subprocess")
	os.Args = []string{os.Args[0], "--mayhem-recognizer"}
	main()
}

func TestR325W3T11RealSubprocessFlagEntryZeroDiskAndNoZombie(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, exePath, "-test.run=^TestMayhemRecognizerSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"R325_T11_RECOGNIZER_HELPER=1",
		"LOL_LOOT_DATA_DIR="+filepath.Join(root, "user-data"),
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	reader := NewMayhemRecognizerLineReader(stdoutPipe)
	readyMsg, err := reader.ReadMessage()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("real subprocess ready read failed: %v", err)
	}
	if readyMsg.Type != MayhemMsgReady || readyMsg.Ready == nil || readyMsg.Ready.PID != cmd.Process.Pid {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("unexpected real subprocess ready: %+v (want pid %d)", readyMsg, cmd.Process.Pid)
	}

	if err := WriteMayhemRecognizerLine(stdinPipe, MayhemRecognizerCommand{
		Cmd:     MayhemCmdInitCatalog,
		Replace: true,
		Catalog: []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteMayhemRecognizerLine(stdinPipe, MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "abcdef0123456789",
		ChampionID: 145,
		Settings:   &MayhemRecognizerSettings{AugmentCards: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteMayhemRecognizerLine(stdinPipe, MayhemRecognizerCommand{Cmd: MayhemCmdStop, Reason: "real-test-stop"}); err != nil {
		t.Fatal(err)
	}
	_ = stdinPipe.Close()

	// 读完 stdout 至 EOF 再 Wait，确保进程无残留、退出码 0。
	for {
		if _, err := reader.ReadLine(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("drain real subprocess stdout: %v", err)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("real subprocess wait error: %v", err)
	}

	// 严格验证子进程模式零写盘（不建 user-data / cache）。
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("subprocess mode created disk files: entries=%v err=%v", entries, err)
	}
}

func TestR325W3T11SourceGuardsNoGameOpenProcessNoPixelWrite(t *testing.T) {
	// 1. 截屏与子进程文件严禁 OpenProcess、读内存、注入、任何直接磁盘写操作。
	strictNoOpenNoWrite := []string{
		"mayhem_capture.go",
		"mayhem_capture_windows.go",
		"mayhem_capture_other.go",
		"mayhem_recognizer_proc.go",
		"mayhem_recognizer_proc_windows.go",
		"mayhem_recognizer_proc_other.go",
	}
	forbidden := []string{
		"OpenProcess",
		"ReadProcessMemory",
		"WriteProcessMemory",
		"VirtualAllocEx",
		"CreateRemoteThread",
		"SetWindowsHookEx",
		"gameCameraProcessRunning",
		"writeLocalStoreFile",
		"os.WriteFile",
		"os.Create(",
		"os.CreateTemp",
		"os.Mkdir",
	}
	for _, file := range strictNoOpenNoWrite {
		src := r325ReadFile(t, file)
		for _, line := range strings.Split(src, "\n") {
			code := line
			if idx := strings.Index(code, "//"); idx >= 0 {
				code = code[:idx]
			}
			for _, tok := range forbidden {
				if strings.Contains(code, tok) {
					t.Fatalf("%s contains forbidden call/token %q in code line: %s", file, tok, strings.TrimSpace(line))
				}
			}
		}
	}

	// 2. Windows 监管器配置必须设低优先级无窗口，且 Job Object 仅绑定自身子进程 PID（不得出现游戏进程名）。
	supWin := r325ReadFile(t, "mayhem_recognizer_supervisor_windows.go")
	for _, want := range []string{"BELOW_NORMAL_PRIORITY_CLASS", "CREATE_NO_WINDOW", "JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE", "AssignProcessToJobObject"} {
		if !strings.Contains(supWin, want) {
			t.Fatalf("mayhem_recognizer_supervisor_windows.go missing %q", want)
		}
	}
	if strings.Contains(supWin, "League of Legends") {
		t.Fatal("mayhem_recognizer_supervisor_windows.go must never reference game process")
	}
}

func TestR325W3T11SupervisorKillsHungSubprocessOnStop(t *testing.T) {
	a, _ := r325T11NewTestApp(t)
	// 使用原子指针跨协程安全发布挂起子进程句柄，避免 StartProcess 回调捕获写竞争。
	var hungProc atomic.Pointer[r325T11FakePipeProc]
	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval: 30 * time.Millisecond,
		GameTickInterval: time.Hour,
		StopGraceTimeout: 80 * time.Millisecond,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				GameID:     9001,
				GameIDHash: "9988776655443322",
				ChampionID: 145,
				SessionKey: "game:9001",
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			p := newR325T11FakePipeProc(60001)
			hungProc.Store(p)
			go func(fp *r325T11FakePipeProc) {
				_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
				// 消费完 init_catalog 和 start 后模拟子进程死锁不再读取后续 stop 命令。
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for i := 0; i < 2; i++ {
					if _, err := reader.ReadCommand(); err != nil {
						return
					}
				}
			}(p)
			return p, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup.Start(ctx)

	r325T11WaitCondition(t, 2*time.Second, "hung subprocess running", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateRunning
	})

	startStop := time.Now()
	sup.Stop("hung-stop")
	if elapsed := time.Since(startStop); elapsed > 1500*time.Millisecond {
		t.Fatalf("Stop() blocked too long on hung subprocess: %v", elapsed)
	}
	gotHungProc := hungProc.Load()
	if gotHungProc == nil || !gotHungProc.killed.Load() || !gotHungProc.waited.Load() {
		t.Fatalf("expected hung subprocess to be killed and waited: proc=%v killed=%v waited=%v", gotHungProc != nil, gotHungProc != nil && gotHungProc.killed.Load(), gotHungProc != nil && gotHungProc.waited.Load())
	}
}

// TestR325W3T11SupervisorNeverReadingStdinNoDeadlockAndNoGoroutineLeak 覆盖 T11-1：
// 1. 假子进程永不读 stdin 且 init_catalog 为超大消息时，runLoop 绝不阻塞、Stop() 在有限时间内强杀回收且无 goroutine 泄漏；
// 2. 写超时自动判失活并走 Kill 路径；
// 3. 写队列满立即判失活并走 Kill 路径。
func TestR325W3T11SupervisorNeverReadingStdinNoDeadlockAndNoGoroutineLeak(t *testing.T) {
	buildLargeCatalog := func(n int) []MayhemCatalogEntry {
		out := make([]MayhemCatalogEntry, n)
		vec := bytes.Repeat([]byte{0x5A}, mayhemIconVecLen)
		for i := 0; i < n; i++ {
			out[i] = MayhemCatalogEntry{
				ID:      int64(10000 + i),
				Name:    fmt.Sprintf("海克斯测试条目_%03d", i),
				Rarity:  MayhemRarityGold,
				IconVec: vec,
			}
		}
		return out
	}

	t.Run("never-reads-stdin-large-init-catalog-stop-fast-no-leak", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		largeCatalog := buildLargeCatalog(280)

		// 预热一次记录基准协程数，随后连续跑 4 轮验证零 goroutine 泄漏。
		runtime.GC()
		time.Sleep(30 * time.Millisecond)
		baselineGoroutines := runtime.NumGoroutine()

		for round := 0; round < 4; round++ {
			var (
				procMu       sync.Mutex
				neverReadPro *r325T11FakePipeProc
				evalCalls    atomic.Int32
			)
			sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
				SyncPollInterval:  25 * time.Millisecond,
				GameTickInterval:  time.Hour,
				StopGraceTimeout:  80 * time.Millisecond,
				StdinWriteTimeout: 5 * time.Second, // 故意长于 StopGraceTimeout，验证 Stop 独立在宽限内强杀返回
				BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
					return largeCatalog
				},
				EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
					evalCalls.Add(1)
					return MayhemRecognizerMatchDecision{
						ShouldRun:  true,
						GameID:     9100 + int64(round),
						GameIDHash: "12340000abcd5678",
						ChampionID: 145,
						SessionKey: fmt.Sprintf("game:%d", 9100+round),
						Settings:   MayhemRecognizerSettings{AugmentCards: true},
					}
				},
				StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
					p := newR325T11FakePipeProc(70000 + round)
					procMu.Lock()
					neverReadPro = p
					procMu.Unlock()
					// 模拟子进程发完 ready 后彻底卡死，永不读取 stdin（连 init_catalog 首字节也不读）。
					go func(fp *r325T11FakePipeProc) {
						_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{
							Type:          MayhemMsgReady,
							PID:           fp.pid,
							CaptureEngine: "bitblt",
						})
					}(p)
					return p, nil
				},
			})

			ctx, cancel := context.WithCancel(context.Background())
			sup.Start(ctx)

			// 即使 init_catalog 写操作永久阻塞在 stdin 上，runLoop 仍必须保持活跃响应 ready 与后续 sync。
			r325T11WaitCondition(t, 2*time.Second, "runLoop alive while stdin blocked", func() bool {
				return sup.RecognizerState() == MayhemRecognizerStateRunning && evalCalls.Load() >= 3
			})

			sup.mu.RLock()
			inst := sup.activeInst
			sup.mu.RUnlock()
			if inst == nil {
				t.Fatal("expected activeInst before Stop")
			}

			startStop := time.Now()
			sup.Stop("never-read-stop")
			cancel()
			if elapsed := time.Since(startStop); elapsed > 1*time.Second {
				t.Fatalf("round %d: Stop() blocked too long when subprocess never reads stdin: %v", round, elapsed)
			}

			procMu.Lock()
			p := neverReadPro
			procMu.Unlock()
			if p == nil || !p.killed.Load() || !p.waited.Load() {
				t.Fatalf("round %d: expected never-reading subprocess killed and waited", round)
			}
			// 验证该实例的读协程与写协程均已退出。
			select {
			case <-inst.doneCh:
			default:
				t.Fatalf("round %d: stdout/wait goroutine still alive after Stop()", round)
			}
			select {
			case <-inst.writerDoneCh:
			default:
				t.Fatalf("round %d: stdin writer goroutine still alive after Stop()", round)
			}
		}

		// 验证 4 轮后无 goroutine 泄漏（若有泄漏会累计 >= 8 个协程）。
		r325T11WaitCondition(t, 1500*time.Millisecond, "no goroutine leak after never-reading stops", func() bool {
			runtime.GC()
			return runtime.NumGoroutine() <= baselineGoroutines+2
		})
	})

	t.Run("stdin-write-timeout-marks-unhealthy-and-kills", func(t *testing.T) {
		a, store := r325T11NewTestApp(t)
		var (
			procMu sync.Mutex
			procs  []*r325T11FakePipeProc
		)
		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			SyncPollInterval:  30 * time.Millisecond,
			GameTickInterval:  time.Hour,
			StopGraceTimeout:  80 * time.Millisecond,
			StdinWriteTimeout: 100 * time.Millisecond,
			BaseBackoff:       40 * time.Millisecond,
			MaxBackoff:        80 * time.Millisecond,
			MaxRestarts:       1,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9201,
					GameIDHash: "aaaa1111bbbb2222",
					ChampionID: 145,
					SessionKey: "game:9201",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(71000)
				procMu.Lock()
				procs = append(procs, p)
				procMu.Unlock()
				// 永不读 stdin，也不退出。
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sup.Start(ctx)
		defer sup.Stop("timeout-test-done")

		// 初始 1 次 + 重试 1 次均因写超时被强杀后转入 failed。
		r325T11WaitCondition(t, 3*time.Second, "stdin write timeout triggers kill and backoff to failed", func() bool {
			return sup.RecognizerState() == MayhemRecognizerStateFailed
		})

		procMu.Lock()
		gotProcs := append([]*r325T11FakePipeProc(nil), procs...)
		procMu.Unlock()
		if len(gotProcs) != 2 {
			t.Fatalf("expected 2 launches before failed, got %d", len(gotProcs))
		}
		for i, p := range gotProcs {
			if !p.killed.Load() || !p.waited.Load() {
				t.Fatalf("proc[%d] not killed/waited on stdin write timeout: killed=%v waited=%v", i, p.killed.Load(), p.waited.Load())
			}
		}

		var sawUnhealthyTimeout bool
		for _, d := range r325T11ReadDiagnostics(t, store) {
			if d["event"] == "mayhem_recognizer_lifecycle" && d["action"] == "stdin_unhealthy" && d["reason"] == "stdin-write-timeout" {
				sawUnhealthyTimeout = true
			}
		}
		if !sawUnhealthyTimeout {
			t.Fatal("expected lifecycle diagnostic action=stdin_unhealthy reason=stdin-write-timeout")
		}
	})

	t.Run("stdin-queue-full-marks-unhealthy-and-kills", func(t *testing.T) {
		a, store := r325T11NewTestApp(t)
		var (
			mu       sync.Mutex
			toggle   bool
			firstPro *r325T11FakePipeProc
			launches int
		)
		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			SyncPollInterval:  15 * time.Millisecond,
			GameTickInterval:  time.Hour,
			StopGraceTimeout:  80 * time.Millisecond,
			StdinQueueSize:    2,
			StdinWriteTimeout: 5 * time.Second, // 远大于测试等待时间，确保由队列满触发 Kill
			BaseBackoff:       50 * time.Millisecond,
			MaxRestarts:       5,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				mu.Lock()
				toggle = !toggle
				recBadge := toggle
				mu.Unlock()
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9301,
					GameIDHash: "cccc3333dddd4444",
					ChampionID: 145,
					SessionKey: "game:9301",
					Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: recBadge},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(72000)
				mu.Lock()
				launches++
				if firstPro == nil {
					firstPro = p
				}
				mu.Unlock()
				// 永不读 stdin，让后续 settings 快速填满容量为 2 的队列。
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sup.Start(ctx)
		defer sup.Stop("queue-full-test-done")

		r325T11WaitCondition(t, 2*time.Second, "stdin queue full triggers immediate kill", func() bool {
			mu.Lock()
			p := firstPro
			mu.Unlock()
			return p != nil && p.killed.Load() && p.waited.Load()
		})

		var sawQueueFull bool
		for _, d := range r325T11ReadDiagnostics(t, store) {
			if d["event"] == "mayhem_recognizer_lifecycle" && d["action"] == "stdin_unhealthy" && d["reason"] == "stdin-queue-full" {
				sawQueueFull = true
			}
		}
		if !sawQueueFull {
			t.Fatal("expected lifecycle diagnostic action=stdin_unhealthy reason=stdin-queue-full")
		}
	})
}

// TestR325W3T11StopGraceConsumesFinalMetricsDiagAndOverlayHideFallback 覆盖 T11-2：
// 1. stopActiveProcess 先发 stop，在有限宽限期内继续接收并处理临终 metrics/diag/title_cache，拦截 Visible:true，再置空 activeInst；
// 2. overlayEmit=true 时，停机、子进程主动 disappear、异常崩溃、自然退出均保证回调一次 Visible:false 隐藏兜底（且不重复）；
// 3. overlayEmit=false 时，停机与崩溃均绝不回调。
func TestR325W3T11StopGraceConsumesFinalMetricsDiagAndOverlayHideFallback(t *testing.T) {
	t.Run("graceful-stop-consumes-final-metrics-diag-titlecache-and-hides-overlay", func(t *testing.T) {
		a, store := r325T11NewTestApp(t)
		defer SetMayhemInGameStateHandler(nil)

		var (
			updatesMu sync.Mutex
			updates   []MayhemInGameStateUpdate
		)
		SetMayhemInGameStateHandler(func(u MayhemInGameStateUpdate) {
			updatesMu.Lock()
			updates = append(updates, u)
			updatesMu.Unlock()
		})

		validFP := strings.Repeat("b2", 32)
		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:      true,
			SyncPollInterval: 30 * time.Millisecond,
			GameTickInterval: time.Hour,
			StopGraceTimeout: 500 * time.Millisecond,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 3001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9401,
					GameIDHash: "1111222233334444",
					ChampionID: 236,
					Patch:      "16.23",
					WindowMode: MayhemWindowModeBorderless,
					SessionKey: "game:9401",
					Settings:   MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(73001)
				go func(fp *r325T11FakePipeProc) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{
						Type:      MayhemMsgState,
						Seq:       1,
						Visible:   true,
						Trigger:   MayhemTriggerAppear,
						Round:     1,
						Rarity:    MayhemRarityGold,
						CardCount: 3,
						GameRect:  MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080},
					})
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil {
							fp.finish(nil)
							return
						}
						if cmd.Cmd == MayhemCmdStop {
							// 收到 stop 后在宽限期内刷出临终消息：1 条应被拦截的 Visible:true + 临终 diag/metrics/title_cache。
							_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{
								Type:    MayhemMsgState,
								Seq:     2,
								Visible: true,
								Trigger: MayhemTriggerUpdate,
								Round:   1,
							})
							_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerDiagEvent{
								Type:  MayhemMsgDiag,
								Event: "mayhem_augment_round_observed",
								Payload: map[string]any{
									"round":       1,
									"trigger":     MayhemTriggerDisappear,
									"duration_ms": 987,
									"window_mode": MayhemWindowModeBorderless,
								},
							})
							_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerMetricsEvent{
								Type:           MayhemMsgMetrics,
								WindowMs:       12345,
								CaptureP50Ms:   1.5,
								CaptureP95Ms:   2.8,
								RecognizeP50Ms: 4.1,
								RecognizeP95Ms: 8.6,
								Hits:           MayhemRecognizerHits{Icon: 7, Cache: 2},
								BlackFrames:    1,
							})
							_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerTitleCacheEvent{
								Type: MayhemMsgTitleCache,
								Entries: []MayhemTitleCacheEntry{{
									Fingerprint: validFP,
									AspectQ:     35,
									AugmentID:   3001,
									Rarity:      MayhemRarityGold,
								}},
							})
							fp.finish(nil)
							return
						}
					}
				}(p)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)

		r325T11WaitCondition(t, 2*time.Second, "initial visible state emitted", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) >= 1 && updates[0].State.Visible
		})

		sup.Stop("graceful-stop")
		cancel()

		// 1. 验证临终 metrics、diag、title_cache 全部被消费落盘。
		diags := r325T11ReadDiagnostics(t, store)
		var sawFinalMetrics, sawFinalDisappearDiag bool
		for _, d := range diags {
			if d["event"] == "mayhem_recognizer_metrics" && int64FromAny(d["window_ms"]) == 12345 && int64FromAny(d["hits_icon"]) == 7 {
				sawFinalMetrics = true
			}
			if d["event"] == "mayhem_augment_round_observed" && d["trigger"] == MayhemTriggerDisappear && int64FromAny(d["duration_ms"]) == 987 {
				sawFinalDisappearDiag = true
			}
		}
		if !sawFinalMetrics {
			t.Fatalf("final metrics flushed on stop was dropped; diagnostics=%+v", diags)
		}
		if !sawFinalDisappearDiag {
			t.Fatalf("final disappear diag flushed on stop was dropped; diagnostics=%+v", diags)
		}
		rawCache, err := readLocalStoreFile(store, mayhemTitleCacheFileName)
		if err != nil || !bytes.Contains(rawCache, []byte(validFP)) {
			t.Fatalf("final title_cache flushed on stop was not persisted: err=%v raw=%q", err, string(rawCache))
		}

		// 2. 验证停机宽限期拦截了 Visible:true，并补发恰好一次 Visible:false 隐藏兜底。
		updatesMu.Lock()
		defer updatesMu.Unlock()
		if len(updates) != 2 {
			t.Fatalf("expected exactly 2 overlay updates (appear + final hide), got %d: %+v", len(updates), updates)
		}
		if !updates[0].State.Visible || updates[1].State.Visible || updates[1].State.Trigger != MayhemTriggerDisappear {
			t.Fatalf("unexpected overlay update sequence: %+v", updates)
		}
	})

	t.Run("graceful-stop-dedups-subprocess-final-disappear", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		defer SetMayhemInGameStateHandler(nil)

		var (
			updatesMu sync.Mutex
			updates   []MayhemInGameStateUpdate
		)
		SetMayhemInGameStateHandler(func(u MayhemInGameStateUpdate) {
			updatesMu.Lock()
			updates = append(updates, u)
			updatesMu.Unlock()
		})

		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:      true,
			SyncPollInterval: 30 * time.Millisecond,
			GameTickInterval: time.Hour,
			StopGraceTimeout: 500 * time.Millisecond,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 3001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9402,
					GameIDHash: "5555666677778888",
					ChampionID: 236,
					SessionKey: "game:9402",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(73002)
				go func(fp *r325T11FakePipeProc) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{Type: MayhemMsgState, Seq: 1, Visible: true, Trigger: MayhemTriggerAppear, Round: 1})
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil {
							fp.finish(nil)
							return
						}
						if cmd.Cmd == MayhemCmdStop {
							_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{Type: MayhemMsgState, Seq: 2, Visible: false, Trigger: MayhemTriggerDisappear, Round: 1})
							fp.finish(nil)
							return
						}
					}
				}(p)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		r325T11WaitCondition(t, 2*time.Second, "appear delivered", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) == 1
		})
		sup.Stop("stop-with-subprocess-disappear")
		cancel()

		updatesMu.Lock()
		defer updatesMu.Unlock()
		if len(updates) != 2 || !updates[0].State.Visible || updates[1].State.Visible || updates[1].State.Seq != 2 {
			t.Fatalf("expected 1 appear + 1 deduplicated subprocess disappear, got %+v", updates)
		}
	})

	t.Run("crash-and-natural-exit-emit-overlay-hide-fallback", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		defer SetMayhemInGameStateHandler(nil)

		var (
			updatesMu sync.Mutex
			updates   []MayhemInGameStateUpdate
		)
		SetMayhemInGameStateHandler(func(u MayhemInGameStateUpdate) {
			updatesMu.Lock()
			updates = append(updates, u)
			updatesMu.Unlock()
		})

		crashCh := make(chan error, 2)
		var launchIdx atomic.Int32
		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:      true,
			SyncPollInterval: 30 * time.Millisecond,
			GameTickInterval: time.Hour,
			BaseBackoff:      25 * time.Millisecond,
			MaxBackoff:       50 * time.Millisecond,
			MaxRestarts:      2,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 3001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9403,
					GameIDHash: "9999000011112222",
					ChampionID: 236,
					SessionKey: "game:9403",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				idx := int(launchIdx.Add(1))
				p := newR325T11FakePipeProc(73100 + idx)
				go func(fp *r325T11FakePipeProc, run int) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerStateEvent{
						Type:    MayhemMsgState,
						Seq:     int64(run),
						Visible: true,
						Trigger: MayhemTriggerAppear,
						Round:   run,
					})
					if run <= 2 {
						errToExit := <-crashCh
						fp.finish(errToExit)
						return
					}
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil || cmd.Cmd == MayhemCmdStop {
							fp.finish(nil)
							return
						}
					}
				}(p, idx)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		defer func() {
			sup.Stop("crash-exit-test-done")
			cancel()
		}()

		// 第 1 次：异常崩溃退出 -> 必须补发一次 Visible:false。
		r325T11WaitCondition(t, 2*time.Second, "first appear before crash", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) >= 1
		})
		crashCh <- errors.New("exit status 2")
		r325T11WaitCondition(t, 2*time.Second, "crash triggers hide fallback", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) >= 2 && !updates[1].State.Visible && updates[1].State.Trigger == MayhemTriggerDisappear
		})

		// 第 2 次：退避重启后子进程自然退出（err=nil） -> 同样必须补发一次 Visible:false。
		r325T11WaitCondition(t, 2*time.Second, "second appear before natural exit", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) >= 3 && updates[2].State.Visible
		})
		crashCh <- nil
		r325T11WaitCondition(t, 2*time.Second, "natural exit triggers hide fallback", func() bool {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			return len(updates) >= 4 && !updates[3].State.Visible && updates[3].State.Trigger == MayhemTriggerDisappear
		})
	})

	t.Run("overlay-emit-false-never-calls-handler-on-crash-or-stop", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		defer SetMayhemInGameStateHandler(nil)

		var calls atomic.Int32
		SetMayhemInGameStateHandler(func(_ MayhemInGameStateUpdate) {
			calls.Add(1)
		})

		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			OverlayEmit:      false,
			SyncPollInterval: 25 * time.Millisecond,
			GameTickInterval: time.Hour,
			BaseBackoff:      25 * time.Millisecond,
			MaxRestarts:      1,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 3001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9404,
					GameIDHash: "abcd1234ef005678",
					ChampionID: 236,
					SessionKey: "game:9404",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(73201)
				go func(fp *r325T11FakePipeProc) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					fp.finish(errors.New("crash"))
				}(p)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		r325T11WaitCondition(t, 2*time.Second, "overlayEmit=false reaches failed after crash", func() bool {
			return sup.RecognizerState() == MayhemRecognizerStateFailed
		})
		sup.Stop("done")
		cancel()
		if calls.Load() != 0 {
			t.Fatalf("overlayEmit=false must invoke handler 0 times even on crash/stop, got %d", calls.Load())
		}
	})
}

// TestR325W3T11ExitChannelBackpressureAndChampionIDBackfill 覆盖 T11-3 与 T11-5：
// 1. exitCh 缓冲满时 consumeStdoutAndWait 不静默丢弃退出事件，等 runLoop 消费空位后可靠送达；
// 2. 进局初期 ChampionID 为 0、后续会话更新就绪后，handleSubprocessDiag 自动回填 champion_id。
func TestR325W3T11ExitChannelBackpressureAndChampionIDBackfill(t *testing.T) {
	t.Run("exit-channel-full-delivers-without-dropping", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		var launches atomic.Int32
		exitFirst := make(chan struct{})

		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			SyncPollInterval: 30 * time.Millisecond,
			GameTickInterval: time.Hour,
			BaseBackoff:      25 * time.Millisecond,
			MaxRestarts:      3,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9501,
					GameIDHash: "f0f0e1e1d2d2c3c3",
					ChampionID: 145,
					SessionKey: "game:9501",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				n := launches.Add(1)
				p := newR325T11FakePipeProc(74000 + int(n))
				go func(fp *r325T11FakePipeProc, run int32) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					if run == 1 {
						<-exitFirst
						fp.finish(errors.New("crash-under-backpressure"))
						return
					}
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil || cmd.Cmd == MayhemCmdStop {
							fp.finish(nil)
							return
						}
					}
				}(p, n)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		defer func() {
			sup.Stop("backpressure-test-done")
			cancel()
		}()

		r325T11WaitCondition(t, 2*time.Second, "first instance running", func() bool {
			return sup.RecognizerState() == MayhemRecognizerStateRunning
		})

		// 塞满 exitCh（放入无关旧实例占位事件）模拟瞬时积压，再触发第 1 个子进程退出。
		for i := 0; i < cap(sup.exitCh); i++ {
			select {
			case sup.exitCh <- mayhemProcExitEvent{inst: &runningMayhemSubprocess{id: 999999}}:
			default:
			}
		}
		close(exitFirst)

		// 若退出事件未被丢弃，监管器应处理崩溃并在退避后重启第 2 个实例恢复 running。
		r325T11WaitCondition(t, 2*time.Second, "supervisor received exit under full exitCh and restarted", func() bool {
			return launches.Load() >= 2 && sup.RecognizerState() == MayhemRecognizerStateRunning
		})
	})

	t.Run("exit-channel-full-blocks-then-delivers-and-cancels-cleanly", func(t *testing.T) {
		a, _ := r325T11NewTestApp(t)
		sup := NewMayhemRecognizerSupervisor(a, nil)

		// 1. 满缓冲时不丢弃：先填满 exitCh，子进程退出后应等待空位再投递事件。
		for i := 0; i < cap(sup.exitCh); i++ {
			sup.exitCh <- mayhemProcExitEvent{inst: &runningMayhemSubprocess{id: uint64(100 + i)}}
		}
		p1 := newR325T11FakePipeProc(74201)
		inst1 := newRunningMayhemSubprocess(1, p1, 4, time.Now())
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		go sup.consumeStdoutAndWait(ctx1, inst1)
		p1.finish(errors.New("crash-1"))

		// 确认在 exitCh 满时不会走 default 直接丢弃退出。
		time.Sleep(40 * time.Millisecond)
		select {
		case <-inst1.doneCh:
			t.Fatal("consumeStdoutAndWait dropped exit event while exitCh was full")
		default:
		}
		// 排空原有占位事件后，应可靠收到 inst1 的退出事件且 doneCh 关闭。
		var gotInst1 bool
		for i := 0; i < cap(sup.exitCh)+1; i++ {
			select {
			case ev := <-sup.exitCh:
				if ev.inst == inst1 {
					gotInst1 = true
				}
			case <-time.After(1 * time.Second):
				t.Fatal("timed out draining exitCh for inst1")
			}
		}
		if !gotInst1 {
			t.Fatal("expected inst1 exit event to be delivered without drop")
		}
		select {
		case <-inst1.doneCh:
		case <-time.After(1 * time.Second):
			t.Fatal("inst1 doneCh did not close after exit event delivery")
		}

		// 2. 满缓冲且 loopCtx 取消时立即退出，绝不泄漏协程。
		for i := 0; i < cap(sup.exitCh); i++ {
			sup.exitCh <- mayhemProcExitEvent{inst: &runningMayhemSubprocess{id: uint64(200 + i)}}
		}
		p2 := newR325T11FakePipeProc(74202)
		inst2 := newRunningMayhemSubprocess(2, p2, 4, time.Now())
		ctx2, cancel2 := context.WithCancel(context.Background())
		go sup.consumeStdoutAndWait(ctx2, inst2)
		p2.finish(errors.New("crash-2"))
		time.Sleep(30 * time.Millisecond)
		cancel2()
		select {
		case <-inst2.doneCh:
		case <-time.After(1 * time.Second):
			t.Fatal("consumeStdoutAndWait leaked goroutine on ctx cancel with full exitCh")
		}
	})

	t.Run("late-champion-id-backfilled-into-round-diag", func(t *testing.T) {
		a, store := r325T11NewTestApp(t)
		var champID atomic.Int32
		emitDiagCh := make(chan struct{})

		sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
			SyncPollInterval: 30 * time.Millisecond,
			GameTickInterval: time.Hour,
			BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
				return []MayhemCatalogEntry{{ID: 1001, Name: "小蜜蜂", Rarity: MayhemRarityGold}}
			},
			EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
				return MayhemRecognizerMatchDecision{
					ShouldRun:  true,
					GameID:     9502,
					GameIDHash: "13572468ace0bdf1",
					ChampionID: int(champID.Load()),
					SessionKey: "game:9502",
					Settings:   MayhemRecognizerSettings{AugmentCards: true},
				}
			},
			StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
				p := newR325T11FakePipeProc(74101)
				go func(fp *r325T11FakePipeProc) {
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{Type: MayhemMsgReady, PID: fp.pid, CaptureEngine: "bitblt"})
					<-emitDiagCh
					// 子进程启动时拿到的 champion_id 为 0，此处模拟上发 champion_id=0 的轮次日志。
					_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerDiagEvent{
						Type:  MayhemMsgDiag,
						Event: "mayhem_augment_round_observed",
						Payload: map[string]any{
							"round":         1,
							"champion_id":   0,
							"trigger":       MayhemTriggerAppear,
							"unknown_count": 0,
							"window_mode":   MayhemWindowModeBorderless,
						},
					})
					reader := NewMayhemRecognizerLineReader(fp.stdinR)
					for {
						cmd, err := reader.ReadCommand()
						if err != nil || cmd.Cmd == MayhemCmdStop {
							fp.finish(nil)
							return
						}
					}
				}(p)
				return p, nil
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		sup.Start(ctx)
		defer func() {
			sup.Stop("champion-backfill-done")
			cancel()
		}()

		r325T11WaitCondition(t, 2*time.Second, "running with initial champion_id=0", func() bool {
			return sup.RecognizerState() == MayhemRecognizerStateRunning
		})

		// 模拟 5s 后 LCU 会话刷新拿到本人 ChampionID=222。
		champID.Store(222)
		sup.TriggerSync()
		r325T11WaitCondition(t, 2*time.Second, "activeDecision updated to champion 222", func() bool {
			sup.mu.RLock()
			defer sup.mu.RUnlock()
			return sup.activeDecision.ChampionID == 222
		})

		close(emitDiagCh)
		r325T11WaitCondition(t, 2*time.Second, "round diag persisted with backfilled champion_id=222", func() bool {
			for _, d := range r325T11ReadDiagnostics(t, store) {
				if d["event"] == "mayhem_augment_round_observed" && int64FromAny(d["champion_id"]) == 222 {
					return true
				}
			}
			return false
		})
	})
}

// TestR325W3T15SupervisorInitQueueFloorHandlesTinyStdinQueueSize 覆盖 W3-wave2-rereview N-2：
// 当自定义 StdinQueueSize 极小（例如 1）且多片 init_catalog + start 超过配置容量、同时子进程在读取 stdin 前短暂尚未就绪时，
// launchProcess 必须对初始化写队列容量取下限 max(StdinQueueSize, len(initLines)+4)，确保初始化突发命令不触发 queue-full 误杀。
func TestR325W3T15SupervisorInitQueueFloorHandlesTinyStdinQueueSize(t *testing.T) {
	a, store := r325T11NewTestApp(t)

	// 构造 900 条词典强制生成 >=3 片 init_catalog，与 start 合计 >=4 条初始化突发命令，远超 StdinQueueSize=1。
	bigCatalog := make([]MayhemCatalogEntry, 900)
	dummyVec := bytes.Repeat([]byte{42}, mayhemIconVecLen)
	for i := range bigCatalog {
		bigCatalog[i] = MayhemCatalogEntry{
			ID:      int64(8000 + i),
			Name:    fmt.Sprintf("超大分片词典海克斯_%d", i),
			Rarity:  MayhemRarityGold,
			IconVec: dummyVec,
		}
	}
	expectedInitLines, err := EncodeMayhemInitCatalogCommands(bigCatalog, nil)
	if err != nil || len(expectedInitLines) < 3 {
		t.Fatalf("expected >=3 init_catalog chunks, got %d err=%v", len(expectedInitLines), err)
	}

	releaseReader := make(chan struct{})
	allInitReceived := make(chan struct{})
	var (
		procMu         sync.Mutex
		proc           *r325T11FakePipeProc
		launchCount    int
		initChunkCount int
		sawStart       bool
	)

	sup := NewMayhemRecognizerSupervisor(a, &MayhemRecognizerSupervisorConfig{
		SyncPollInterval:  time.Hour,
		GameTickInterval:  time.Hour,
		StopGraceTimeout:  200 * time.Millisecond,
		StdinQueueSize:    1, // 故意配置极小容量验证下限保护
		StdinWriteTimeout: 3 * time.Second,
		BaseBackoff:       50 * time.Millisecond,
		MaxRestarts:       2,
		BuildCatalog: func(_ context.Context) []MayhemCatalogEntry {
			return bigCatalog
		},
		EvaluateMatch: func(_ context.Context) MayhemRecognizerMatchDecision {
			return MayhemRecognizerMatchDecision{
				ShouldRun:  true,
				GameID:     9605,
				GameIDHash: "aaaa5555bbbb6666",
				ChampionID: 145,
				Patch:      "16.23",
				SessionKey: "game:9605",
				Settings:   MayhemRecognizerSettings{AugmentCards: true},
			}
		},
		StartProcess: func(_ context.Context) (MayhemRecognizerProcess, error) {
			p := newR325T11FakePipeProc(75201)
			procMu.Lock()
			launchCount++
			proc = p
			procMu.Unlock()
			go func(fp *r325T11FakePipeProc) {
				// 先等待 releaseReader，模拟子进程在 COM/WinRT OCR 初始化期间尚未启动 stdin 读协程。
				<-releaseReader
				reader := NewMayhemRecognizerLineReader(fp.stdinR)
				for {
					cmd, rerr := reader.ReadCommand()
					if rerr != nil {
						fp.finish(nil)
						return
					}
					switch cmd.Cmd {
					case MayhemCmdInitCatalog:
						// 显式块作用域，使静态捕获审计能够识别 switch case 内的 procMu 持锁区间。
						{
							procMu.Lock()
							initChunkCount++
							procMu.Unlock()
						}
					case MayhemCmdStart:
						{
							procMu.Lock()
							sawStart = true
							procMu.Unlock()
						}
						_ = WriteMayhemRecognizerLine(fp.stdoutW, MayhemRecognizerReadyEvent{
							Type:          MayhemMsgReady,
							PID:           fp.pid,
							CaptureEngine: "bitblt",
						})
						select {
						case <-allInitReceived:
						default:
							close(allInitReceived)
						}
					case MayhemCmdStop:
						fp.finish(nil)
						return
					}
				}
			}(p)
			return p, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	sup.Start(ctx)
	defer func() {
		sup.Stop("init-queue-floor-test-done")
		cancel()
	}()

	// 等待启动完成并核对：在子进程尚未读任何 stdin 字节前，全部初始化命令已完成入队且未触发误杀。
	r325T11WaitCondition(t, 2*time.Second, "launch enqueued all init lines without queue-full kill", func() bool {
		sup.mu.RLock()
		inst := sup.activeInst
		state := sup.state
		sup.mu.RUnlock()
		return inst != nil && state == MayhemRecognizerStateStarting
	})

	sup.mu.RLock()
	instCap := cap(sup.activeInst.stdinCh)
	sup.mu.RUnlock()
	minWantCap := len(expectedInitLines) + 4
	if instCap < minWantCap {
		t.Fatalf("stdinCh cap=%d want >= %d (len(initLines)+4)", instCap, minWantCap)
	}
	procMu.Lock()
	gotProc := proc
	gotLaunches := launchCount
	procMu.Unlock()
	if gotProc == nil || gotProc.killed.Load() || gotLaunches != 1 {
		t.Fatalf("unexpected kill/relaunch before stdin reader started: launches=%d killed=%v", gotLaunches, gotProc != nil && gotProc.killed.Load())
	}

	// 放行子进程 stdin 读取协程，验证所有 init_catalog 分片与 start 完整送达且进入 running。
	close(releaseReader)
	select {
	case <-allInitReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subprocess to receive all init_catalog chunks and start")
	}

	r325T11WaitCondition(t, 2*time.Second, "supervisor reaches running state", func() bool {
		return sup.RecognizerState() == MayhemRecognizerStateRunning
	})

	procMu.Lock()
	gotChunks := initChunkCount
	gotStart := sawStart
	gotLaunches = launchCount
	procMu.Unlock()
	if gotChunks != len(expectedInitLines) || !gotStart || gotLaunches != 1 {
		t.Fatalf("init delivery mismatch: chunks=%d (want %d) sawStart=%v launches=%d", gotChunks, len(expectedInitLines), gotStart, gotLaunches)
	}
	for _, d := range r325T11ReadDiagnostics(t, store) {
		if d["event"] == "mayhem_recognizer_lifecycle" && d["action"] == "stdin_unhealthy" {
			t.Fatalf("unexpected stdin_unhealthy lifecycle event: %+v", d)
		}
	}
}
