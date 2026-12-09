package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"sync"
	"time"
)

// R325 W3 T11：识别子进程模式入口与主循环（loot-service.exe --mayhem-recognizer）。
// 遵循 W3-contracts.md M1–M5：
// - 复用单一后端二进制入口，不初始化 localStore/奖池/HTTP 服务，子进程零写盘；
// - stdin/stdout 严格使用 ≤256 KiB UTF-8 JSONL，超长/畸形行丢弃不崩溃；
// - 收到 stop 或 stdin EOF（父进程退出/崩溃）时立即干净退出，防止孤儿进程。

// 包级注册 --mayhem-recognizer，避免修改 main() 中受 riot_key_test.go 守卫保护的前缀，且不引入 init()。
var mayhemRecognizerFlag = flag.Bool("mayhem-recognizer", false, "run as isolated mayhem augment recognizer subprocess")

const (
	defaultMayhemProcMetricsInterval  = 60 * time.Second
	defaultMayhemProcErrorLogInterval = 10 * time.Second
)

// MayhemRecognizerProcConfig 允许测试注入假截屏器、假 OCR、时钟与指标窗口间隔。
type MayhemRecognizerProcConfig struct {
	Capturer        MayhemFrameCapturer
	OCR             MayhemTitleOCR
	GeomCfg         *MayhemGeometryTable
	GateCfg         *MayhemGateConfig
	EngineCfg       *MayhemEngineConfig
	MetricsInterval time.Duration
	Now             func() time.Time
	PID             int
}

type mayhemJSONLWriter struct {
	mu sync.Mutex
	bw *bufio.Writer
}

func newMayhemJSONLWriter(w io.Writer) *mayhemJSONLWriter {
	return &mayhemJSONLWriter{bw: bufio.NewWriterSize(w, 16*1024)}
}

func (w *mayhemJSONLWriter) writeObject(v any) error {
	line, err := EncodeMayhemRecognizerLine(v)
	if err != nil {
		return err
	}
	return w.writeRawLine(line)
}

func (w *mayhemJSONLWriter) writeRawLine(line []byte) error {
	if len(line) == 0 || len(line) > MayhemRecognizerMaxLineBytes {
		return ErrMayhemRecognizerLineTooLong
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.bw.Write(line); err != nil {
		return err
	}
	return w.bw.Flush()
}

type mayhemProcStdinItem struct {
	cmd       MayhemRecognizerCommand
	errKind   string
	eof       bool
	readError bool
}

// mayhemRoundLogTracker 维护单轮定长时序摘要，补齐 D12 要求的 unknown 计数、分辨率、窗口模式、
// 以及完整出现/刷新（含 clearMs 与出新耗时）/消失时序日志，确保长时运行内存零增长。
type mayhemRoundLogTracker struct {
	gameIDHash        string
	championID        int
	active            bool
	round             int
	rarity            string
	cardCount         int
	appearAt          time.Time
	firstReadyMs      int64
	rerollCount       int
	pendingClearMs    int64
	maxClearMs        int64
	maxReadyMs        int64
	disappearDiagSent bool
	lastSlots         [4]MayhemRecognizerDiagSlot
	lastSlotCount     int

	lastResolution    string
	lastWidth         int
	lastHeight        int
	lastWindowMode    string
	lastDPIScale      float64
	lastCaptureEngine string
}

func (t *mayhemRoundLogTracker) resetSession(gameIDHash string, championID int) {
	t.gameIDHash = gameIDHash
	t.championID = championID
	t.resetRound()
}

func (t *mayhemRoundLogTracker) resetRound() {
	t.active = false
	t.round = 0
	t.rarity = MayhemRarityUnknown
	t.cardCount = 0
	t.appearAt = time.Time{}
	t.firstReadyMs = 0
	t.rerollCount = 0
	t.pendingClearMs = 0
	t.maxClearMs = 0
	t.maxReadyMs = 0
	t.disappearDiagSent = false
	t.lastSlotCount = 0
}

func (t *mayhemRoundLogTracker) updateFrameContext(frame MayhemCapturedFrame) {
	if frame.GameRect.W > 0 && frame.GameRect.H > 0 {
		t.lastWidth = frame.GameRect.W
		t.lastHeight = frame.GameRect.H
		t.lastResolution = fmt.Sprintf("%dx%d", frame.GameRect.W, frame.GameRect.H)
	}
	if frame.WindowMode != "" {
		t.lastWindowMode = frame.WindowMode
	}
	if frame.DPIScale > 0 {
		t.lastDPIScale = math.Round(frame.DPIScale*100) / 100
	}
	if frame.CaptureEngine != "" {
		t.lastCaptureEngine = frame.CaptureEngine
	}
}

func (t *mayhemRoundLogTracker) saveSlotsFromState(slots []MayhemRecognizerSlotState) {
	n := len(slots)
	if n > len(t.lastSlots) {
		n = len(t.lastSlots)
	}
	for i := 0; i < n; i++ {
		s := slots[i]
		t.lastSlots[i] = MayhemRecognizerDiagSlot{
			Slot:           s.Slot,
			Method:         s.Method,
			AugmentID:      s.AugmentID,
			Confidence:     s.Confidence,
			ElapsedMs:      s.ElapsedMs,
			TooltipBlocked: s.TooltipBlocked,
		}
	}
	t.lastSlotCount = n
}

func countUnknownDiagSlots(slots []MayhemRecognizerDiagSlot) int {
	cnt := 0
	for _, s := range slots {
		if s.Method == MayhemMethodUnknown || s.Method == MayhemMethodNone || s.AugmentID <= 0 {
			cnt++
		}
	}
	return cnt
}

func countUnknownPayloadSlots(raw any) int {
	switch xs := raw.(type) {
	case []MayhemRecognizerDiagSlot:
		return countUnknownDiagSlots(xs)
	case []any:
		cnt := 0
		for _, item := range xs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			method, _ := m["method"].(string)
			augID := int64(0)
			switch v := m["augment_id"].(type) {
			case int64:
				augID = v
			case int:
				augID = int64(v)
			case float64:
				augID = int64(v)
			}
			if method == MayhemMethodUnknown || method == MayhemMethodNone || augID <= 0 {
				cnt++
			}
		}
		return cnt
	default:
		return 0
	}
}

func (t *mayhemRoundLogTracker) observeState(ev MayhemRecognizerStateEvent, now time.Time) {
	if ev.GameRect.W > 0 && ev.GameRect.H > 0 {
		t.lastWidth = ev.GameRect.W
		t.lastHeight = ev.GameRect.H
		t.lastResolution = fmt.Sprintf("%dx%d", ev.GameRect.W, ev.GameRect.H)
	}
	switch ev.Trigger {
	case MayhemTriggerAppear:
		t.resetRound()
		t.active = true
		t.round = ev.Round
		t.rarity = ev.Rarity
		t.cardCount = ev.CardCount
		t.appearAt = now
		t.firstReadyMs = ev.ReadyMs
		if ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		t.saveSlotsFromState(ev.Slots)
	case MayhemTriggerReroll:
		if !t.active {
			t.active = true
			t.round = ev.Round
			t.appearAt = now
		}
		if ev.Rarity != "" && ev.Rarity != MayhemRarityUnknown {
			t.rarity = ev.Rarity
		}
		if ev.CardCount > 0 {
			t.cardCount = ev.CardCount
		}
		if ev.ClearMs > 0 {
			t.rerollCount++
			t.pendingClearMs = ev.ClearMs
			if ev.ClearMs > t.maxClearMs {
				t.maxClearMs = ev.ClearMs
			}
		}
		if ev.ReadyMs > 0 && ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		if len(ev.Slots) > 0 {
			t.saveSlotsFromState(ev.Slots)
		}
	case MayhemTriggerUpdate:
		if ev.Rarity != "" && ev.Rarity != MayhemRarityUnknown {
			t.rarity = ev.Rarity
		}
		if ev.CardCount > 0 {
			t.cardCount = ev.CardCount
		}
		if ev.ReadyMs > 0 && t.firstReadyMs == 0 {
			t.firstReadyMs = ev.ReadyMs
		}
		if ev.ReadyMs > t.maxReadyMs {
			t.maxReadyMs = ev.ReadyMs
		}
		if len(ev.Slots) > 0 {
			t.saveSlotsFromState(ev.Slots)
		}
	}
}

func (t *mayhemRoundLogTracker) enrichRoundDiag(ev MayhemRecognizerDiagEvent, now time.Time) MayhemRecognizerDiagEvent {
	if ev.Event != "mayhem_augment_round_observed" || ev.Payload == nil {
		return ev
	}
	payload := make(map[string]any, len(ev.Payload)+8)
	for k, v := range ev.Payload {
		payload[k] = v
	}
	trigger, _ := payload["trigger"].(string)
	if trigger == MayhemTriggerReroll {
		curClear := int64FromAny(payload["clear_ms"])
		if curClear == 0 && t.pendingClearMs > 0 {
			payload["clear_ms"] = t.pendingClearMs
			t.pendingClearMs = 0
		} else if curClear > 0 {
			if curClear > t.maxClearMs {
				t.maxClearMs = curClear
			}
			t.pendingClearMs = 0
		}
	}
	if trigger == MayhemTriggerDisappear {
		t.disappearDiagSent = true
		if !t.appearAt.IsZero() && now.After(t.appearAt) {
			payload["duration_ms"] = now.Sub(t.appearAt).Milliseconds()
		}
		if int64FromAny(payload["clear_ms"]) == 0 && t.maxClearMs > 0 {
			payload["clear_ms"] = t.maxClearMs
		}
		if int64FromAny(payload["ready_ms"]) == 0 && t.firstReadyMs > 0 {
			payload["ready_ms"] = t.firstReadyMs
		}
	}
	payload["unknown_count"] = countUnknownPayloadSlots(payload["slots"])
	payload["reroll_count"] = t.rerollCount
	payload["max_clear_ms"] = t.maxClearMs
	payload["max_ready_ms"] = t.maxReadyMs
	if t.lastResolution != "" {
		payload["resolution"] = t.lastResolution
		payload["width"] = t.lastWidth
		payload["height"] = t.lastHeight
	}
	if t.lastWindowMode != "" {
		payload["window_mode"] = t.lastWindowMode
	} else {
		payload["window_mode"] = MayhemWindowModeUnknown
	}
	if t.lastDPIScale > 0 {
		payload["dpi_scale"] = t.lastDPIScale
	}
	if t.lastCaptureEngine != "" {
		payload["capture_engine"] = t.lastCaptureEngine
	}
	ev.Payload = payload
	return ev
}

// finishRoundOnDisappear 在面板正常选完关闭且引擎未额外发射 disappear diag 时，补齐一条定长轮次结束时序日志。
func (t *mayhemRoundLogTracker) finishRoundOnDisappear(ev MayhemRecognizerStateEvent, now time.Time) *MayhemRecognizerDiagEvent {
	if ev.Trigger != MayhemTriggerDisappear {
		return nil
	}
	defer t.resetRound()
	if t.disappearDiagSent || !t.active {
		return nil
	}
	slots := make([]MayhemRecognizerDiagSlot, t.lastSlotCount)
	copy(slots, t.lastSlots[:t.lastSlotCount])
	durationMs := int64(0)
	if !t.appearAt.IsZero() && now.After(t.appearAt) {
		durationMs = now.Sub(t.appearAt).Milliseconds()
	}
	clearMs := t.pendingClearMs
	if clearMs == 0 {
		clearMs = t.maxClearMs
	}
	windowMode := t.lastWindowMode
	if windowMode == "" {
		windowMode = MayhemWindowModeUnknown
	}
	payload := map[string]any{
		"game_id_hash":  t.gameIDHash,
		"champion_id":   t.championID,
		"round":         t.round,
		"trigger":       MayhemTriggerDisappear,
		"card_count":    t.cardCount,
		"rarity":        t.rarity,
		"clear_ms":      clearMs,
		"ready_ms":      t.firstReadyMs,
		"max_clear_ms":  t.maxClearMs,
		"max_ready_ms":  t.maxReadyMs,
		"duration_ms":   durationMs,
		"reroll_count":  t.rerollCount,
		"unknown_count": countUnknownDiagSlots(slots),
		"window_mode":   windowMode,
		"slots":         slots,
	}
	if t.lastResolution != "" {
		payload["resolution"] = t.lastResolution
		payload["width"] = t.lastWidth
		payload["height"] = t.lastHeight
	}
	if t.lastDPIScale > 0 {
		payload["dpi_scale"] = t.lastDPIScale
	}
	if t.lastCaptureEngine != "" {
		payload["capture_engine"] = t.lastCaptureEngine
	}
	return &MayhemRecognizerDiagEvent{
		Type:    MayhemMsgDiag,
		Event:   "mayhem_augment_round_observed",
		Payload: payload,
	}
}

func int64FromAny(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

// runMayhemRecognizerProcess 执行识别子进程主循环：仅使用内存与 stdin/stdout 管道，绝不写磁盘文件。
func runMayhemRecognizerProcess(stdin io.Reader, stdout io.Writer, cfg *MayhemRecognizerProcConfig) int {
	var c MayhemRecognizerProcConfig
	if cfg != nil {
		c = *cfg
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MetricsInterval <= 0 {
		c.MetricsInterval = defaultMayhemProcMetricsInterval
	}
	if c.PID <= 0 {
		c.PID = os.Getpid()
	}

	capturer := c.Capturer
	if capturer == nil {
		capturer = newPlatformMayhemCapturer()
	}
	if capturer != nil {
		defer capturer.Close()
	}

	ocr := c.OCR
	if ocr == nil {
		ocr = newPlatformMayhemOCR()
	}
	if closer, ok := ocr.(io.Closer); ok && closer != nil {
		defer closer.Close()
	}

	matcher := NewMayhemCatalogMatcher(nil, nil)
	titleCache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	engine := NewMayhemRecognizerEngine(matcher, titleCache, ocr, c.GeomCfg, c.GateCfg, c.EngineCfg)
	writer := newMayhemJSONLWriter(stdout)

	engineName := "stub"
	if capturer != nil && capturer.EngineName() != "" {
		engineName = capturer.EngineName()
	}
	ocrAvailable := ocr != nil && ocr.Available()

	// 启动完成立即发送 ready 握手消息，使主后端获知子进程 PID 与平台截屏/OCR 能力。
	if err := writer.writeObject(MayhemRecognizerReadyEvent{
		Type:           MayhemMsgReady,
		PID:            c.PID,
		CaptureEngine:  engineName,
		OCRZhAvailable: ocrAvailable,
		Templates:      matcher.TemplateCount(),
	}); err != nil {
		return 1
	}

	cmdCh := make(chan mayhemProcStdinItem, 32)
	go func() {
		defer recoverPanic("mayhem_recognizer_proc.stdin")
		defer close(cmdCh)
		reader := NewMayhemRecognizerLineReader(stdin)
		for {
			line, err := reader.ReadLine()
			if err != nil {
				if errors.Is(err, io.EOF) {
					cmdCh <- mayhemProcStdinItem{eof: true}
					return
				}
				if errors.Is(err, ErrMayhemRecognizerLineTooLong) {
					cmdCh <- mayhemProcStdinItem{errKind: "line_too_long"}
					continue
				}
				cmdCh <- mayhemProcStdinItem{readError: true}
				return
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			cmd, decErr := DecodeMayhemRecognizerCommand(line)
			if decErr != nil {
				cmdCh <- mayhemProcStdinItem{errKind: "invalid_command"}
				continue
			}
			cmdCh <- mayhemProcStdinItem{cmd: cmd}
			if cmd.Cmd == MayhemCmdStop {
				return
			}
		}
	}()

	var tracker mayhemRoundLogTracker
	tracker.lastCaptureEngine = engineName

	var (
		started            bool
		hasMetricsSample   bool
		droppedStdinCount  int
		lastErrorDiagAt    time.Time
		metricsWindowStart = c.Now()
		prevCPU, prevCPUOK = mayhemProcessCPUTime()
		pollTimer          = time.NewTimer(time.Hour)
		metricsTicker      = time.NewTicker(c.MetricsInterval)
		lastReportedEngine = engineName
	)
	if !pollTimer.Stop() {
		select {
		case <-pollTimer.C:
		default:
		}
	}
	defer pollTimer.Stop()
	defer metricsTicker.Stop()

	resetPollTimer := func() {
		if !started {
			return
		}
		interval := engine.SuggestedPollInterval()
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
		if !pollTimer.Stop() {
			select {
			case <-pollTimer.C:
			default:
			}
		}
		pollTimer.Reset(interval)
	}

	emitStepOutput := func(out MayhemStepOutput, now time.Time) bool {
		// 先观察所有状态更新本轮上下文，保证后续 diag 能补齐 clearMs 与分辨率/窗口模式。
		for _, st := range out.StateEvents {
			tracker.observeState(st, now)
		}
		for _, dg := range out.DiagEvents {
			enriched := tracker.enrichRoundDiag(dg, now)
			if err := writer.writeObject(enriched); err != nil {
				return false
			}
		}
		for _, st := range out.StateEvents {
			if err := writer.writeObject(st); err != nil {
				return false
			}
			if extraDiag := tracker.finishRoundOnDisappear(st, now); extraDiag != nil {
				if err := writer.writeObject(*extraDiag); err != nil {
					return false
				}
			}
		}
		for _, tc := range out.TitleCacheEvents {
			lines, err := EncodeMayhemTitleCacheEvents(tc.Entries, tc.Replace)
			if err != nil {
				continue
			}
			for _, rawLine := range lines {
				if err := writer.writeRawLine(rawLine); err != nil {
					return false
				}
			}
		}
		return true
	}

	flushMetrics := func(now time.Time) bool {
		windowMs := now.Sub(metricsWindowStart).Milliseconds()
		if windowMs <= 0 {
			windowMs = 1
		}
		cpuPct := 0.0
		if curCPU, ok := mayhemProcessCPUTime(); ok {
			if prevCPUOK && curCPU >= prevCPU {
				wall := now.Sub(metricsWindowStart)
				if wall > 0 {
					cpuPct = float64(curCPU-prevCPU) / float64(wall) * 100.0
					maxPct := float64(runtime.NumCPU()) * 100.0
					if cpuPct > maxPct {
						cpuPct = maxPct
					}
				}
			}
			prevCPU, prevCPUOK = curCPU, true
		}
		workingSetMB := currentMayhemWorkingSetMB()
		metricsEv := engine.FlushMetrics(windowMs, cpuPct, workingSetMB)
		metricsWindowStart = now
		hasMetricsSample = false
		return writer.writeObject(metricsEv) == nil
	}

	emitStdinErrorDiag := func(reason string, now time.Time) {
		droppedStdinCount++
		if !lastErrorDiagAt.IsZero() && now.Sub(lastErrorDiagAt) < defaultMayhemProcErrorLogInterval {
			return
		}
		lastErrorDiagAt = now
		_ = writer.writeObject(MayhemRecognizerDiagEvent{
			Type:  MayhemMsgDiag,
			Event: "mayhem_recognizer_protocol_error",
			Payload: map[string]any{
				"direction":     "stdin",
				"reason":        reason,
				"dropped_lines": droppedStdinCount,
			},
		})
	}

	for {
		select {
		case item, ok := <-cmdCh:
			now := c.Now()
			if !ok || item.eof || item.readError {
				if hasMetricsSample {
					_ = flushMetrics(now)
				}
				return 0
			}
			if item.errKind != "" {
				emitStdinErrorDiag(item.errKind, now)
				continue
			}
			cmd := item.cmd
			stateEvents := engine.HandleCommand(cmd)
			switch cmd.Cmd {
			case MayhemCmdStart:
				started = true
				tracker.resetSession(cmd.GameIDHash, cmd.ChampionID)
				metricsWindowStart = now
				resetPollTimer()
			case MayhemCmdSettings:
				if len(stateEvents) > 0 {
					if !emitStepOutput(MayhemStepOutput{StateEvents: stateEvents}, now) {
						return 1
					}
				}
				resetPollTimer()
			case MayhemCmdStop:
				if len(stateEvents) > 0 {
					_ = emitStepOutput(MayhemStepOutput{StateEvents: stateEvents}, now)
				}
				if hasMetricsSample {
					_ = flushMetrics(now)
				}
				return 0
			}

		case <-pollTimer.C:
			if !started {
				continue
			}
			now := c.Now()
			if capturer != nil {
				frame, captured, capErr := capturer.Capture(c.GeomCfg)
				if frame.WindowFound || frame.CaptureEngine != "" {
					tracker.updateFrameContext(frame)
				}
				if frame.CaptureEngine != "" && frame.CaptureEngine != lastReportedEngine {
					lastReportedEngine = frame.CaptureEngine
					_ = writer.writeObject(MayhemRecognizerDiagEvent{
						Type:  MayhemMsgDiag,
						Event: "mayhem_recognizer_capture_switched",
						Payload: map[string]any{
							"game_id_hash":   tracker.gameIDHash,
							"capture_engine": frame.CaptureEngine,
							"window_mode":    frame.WindowMode,
						},
					})
				}
				if capErr == nil && captured {
					hasMetricsSample = true
					out := engine.ProcessFrame(MayhemFrameInput{
						View:      frame.View,
						GameRect:  frame.GameRect,
						DPIScale:  frame.DPIScale,
						Timestamp: now,
						CaptureMs: frame.CaptureMs,
					})
					if !emitStepOutput(out, now) {
						return 1
					}
				} else if engine.Phase() != MayhemPhaseIdle {
					// 选卡期间游戏窗最小化或不可见时推进一次空帧，及时发射 disappear 避免残留。
					out := engine.ProcessFrame(MayhemFrameInput{
						GameRect:  frame.GameRect,
						DPIScale:  frame.DPIScale,
						Timestamp: now,
						CaptureMs: -1,
					})
					if !emitStepOutput(out, now) {
						return 1
					}
				}
			}
			resetPollTimer()

		case <-metricsTicker.C:
			if !started {
				continue
			}
			now := c.Now()
			if !flushMetrics(now) {
				return 1
			}
		}
	}
}

func currentMayhemWorkingSetMB() float64 {
	if wsBytes, ok := processWorkingSet(); ok && wsBytes > 0 {
		return math.Round((float64(wsBytes)/(1024*1024))*100) / 100
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return math.Round((float64(m.Sys)/(1024*1024))*100) / 100
}
