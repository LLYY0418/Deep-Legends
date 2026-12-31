package main

import (
	"image"
	"math"
	"strings"
	"sync"
	"time"
)

// R325 W3 T11 / R327 T32：跨平台游戏窗口客户区小区域截屏抽象、ROI 裁剪与顶带预检、
// 游戏窗口句柄/元数据缓存与进程资源采样接口。
// 遵循 W3-contracts.md M4/M5：截屏像素严格只留在内存，绝不落盘、绝不进日志；
// 所有 Win32 截屏调用隔离在 mayhem_capture_windows.go，其他平台使用桩实现返回 ok=false。

const (
	// Idle 顶带预检使用比正式门禁更宽松的门槛，确保任何能通过正式门禁的选卡帧 100% 升级为完整带截屏，零漏检。
	mayhemProbeMinTopSegLuma = 95.0
	mayhemProbeMinTopBgDelta = 28.0
	mayhemProbePadYPx        = 2

	// 低频窗口元数据缓存有效期：避免每帧重复调用 SHQueryUserNotificationState 与显示器 DPI 查询。
	defaultMayhemCaptureMetaTTL = 2 * time.Second

	// 游戏主窗口期望类名与最小有效客户区尺寸，拦截非主窗或启动瞬间占位辅助窗进入 HWND 缓存。
	mayhemGameWindowMainClass  = "RiotWindowClass"
	mayhemGameWindowMinClientW = 320
	mayhemGameWindowMinClientH = 240

	// 连续黑屏达到阈值后低频试探 PrintWindow，避免每帧分配客户区临时缓冲。
	mayhemPrintWindowProbeEvery = 5
)

// MayhemCapturedFrame 描述单帧仅存于内存的游戏窗口客户区小区域截屏结果。
type MayhemCapturedFrame struct {
	View           MayhemPixelView
	GameRect       MayhemRecognizerRect
	DPIScale       float64
	WindowMode     string
	CaptureMs      float64
	CaptureEngine  string
	WindowFound    bool
	Minimized      bool
	Foreground     bool
	ProbeSkipped   bool // Idle 顶带快检确认非黑无卡时置 true，通知调用方跳过完整门禁重扫
	ProbeHit       bool // R329 T59：顶带预检（或热跟拍完整带顶带复核）命中疑似卡框，供 pacer 切换短间隔热跟拍并追踪 probe_to_emit_ms
	ProbeCardCount int  // R329 T59：顶带预检命中的候选槽数（3 或 4），用于 3 卡命中按 3 卡宽截屏
}

// MayhemFrameCapturer 抽象按需截取游戏窗口客户区卡片小区域的帧捕获器。
type MayhemFrameCapturer interface {
	EngineName() string
	Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error)
	Close()
}

// mayhemCaptureHint 向截屏器传递当前识别状态机阶段、已确认槽数与引擎降频恢复需求，按需裁剪截屏区域以降低 GDI 开销。
type mayhemCaptureHint struct {
	Phase              MayhemRecognizerPhase
	ActiveCardCount    int
	CandidateCardCount int // R329 T59：热跟拍/Appearing 期候选槽数（3 或 4），仅 3 槽命中时按 3 卡宽截屏减少约 26% 截屏面积
	GateCfg            *MayhemGateConfig
	ForceFullBand      bool // 上一帧引擎判黑、Idle 处于降频态或热跟拍窗口内时置 true，跳过二次 BitBlt 直接单次截完整带
}

// mayhemHintedCapturer 为截屏器的可选扩展接口，保持对旧测试桩与跨平台桩的完全兼容。
type mayhemHintedCapturer interface {
	SetCaptureHint(hint mayhemCaptureHint)
}

// 平台工厂钩子，默认绑定当前平台实现，单元测试可注入假截屏器与假 OCR。
var (
	newPlatformMayhemCapturer = newNativeMayhemCapturer
	newPlatformMayhemOCR      = newNativeMayhemOCR
)

// ComputeMayhemCaptureUnionBand 计算三选一与四选一布局所需的最小客户区局部截取并集矩形。
// 返回值严格裁剪在游戏客户区 [0,0,W,H) 内，仅覆盖卡片上半区与标题条，绝不超出游戏客户区。
func ComputeMayhemCaptureUnionBand(gameRect MayhemRecognizerRect, table *MayhemGeometryTable) (image.Rectangle, bool) {
	if gameRect.W < 320 || gameRect.H < 240 {
		return image.Rectangle{}, false
	}
	clientBounds := image.Rect(0, 0, gameRect.W, gameRect.H)
	var union image.Rectangle
	for _, count := range []int{3, 4} {
		layout, ok := ComputeMayhemLayout(gameRect, count, 1.0, table)
		if !ok {
			continue
		}
		band := layout.CaptureBand.Intersect(clientBounds)
		if band.Empty() {
			continue
		}
		if union.Empty() {
			union = band
		} else {
			union = union.Union(band)
		}
	}
	union = union.Intersect(clientBounds)
	if union.Dx() < 16 || union.Dy() < 16 {
		return image.Rectangle{}, false
	}
	return union, true
}

// ComputeMayhemCaptureBandForCount 按已确认槽数（3 或 4）计算单布局截屏带；
// 活跃期已知 3 槽时仅截取 3 槽带，可比 3/4 并集减少约 25%–28% 像素面积；槽数未知时回退至并集带。
func ComputeMayhemCaptureBandForCount(gameRect MayhemRecognizerRect, cardCount int, table *MayhemGeometryTable) (image.Rectangle, bool) {
	if cardCount != 3 && cardCount != 4 {
		return ComputeMayhemCaptureUnionBand(gameRect, table)
	}
	if gameRect.W < 320 || gameRect.H < 240 {
		return image.Rectangle{}, false
	}
	clientBounds := image.Rect(0, 0, gameRect.W, gameRect.H)
	layout, ok := ComputeMayhemLayout(gameRect, cardCount, 1.0, table)
	if !ok {
		return ComputeMayhemCaptureUnionBand(gameRect, table)
	}
	band := layout.CaptureBand.Intersect(clientBounds)
	if band.Dx() < 16 || band.Dy() < 16 {
		return image.Rectangle{}, false
	}
	return band, true
}

// ComputeMayhemCaptureProbeBand 计算 Idle 等待期专用的顶部边框探测窄带（仅覆盖 3/4 槽 AboveBgRect 与 TopBorderRect）。
// 相比完整并集带，高度缩减约 83%，用于在无三选一时显著压低 BitBlt 耗时与 CPU 占用。
func ComputeMayhemCaptureProbeBand(gameRect MayhemRecognizerRect, table *MayhemGeometryTable) (image.Rectangle, bool) {
	if gameRect.W < 320 || gameRect.H < 240 {
		return image.Rectangle{}, false
	}
	clientBounds := image.Rect(0, 0, gameRect.W, gameRect.H)
	var union image.Rectangle
	for _, count := range []int{3, 4} {
		layout, ok := ComputeMayhemLayout(gameRect, count, 1.0, table)
		if !ok || len(layout.Slots) == 0 {
			continue
		}
		topY := layout.Slots[0].AboveBgRect.Min.Y - mayhemProbePadYPx
		botY := layout.Slots[0].TopBorderRect.Max.Y + mayhemProbePadYPx
		band := image.Rect(layout.CaptureBand.Min.X, topY, layout.CaptureBand.Max.X, botY).Intersect(clientBounds)
		if band.Empty() {
			continue
		}
		if union.Empty() {
			union = band
		} else {
			union = union.Union(band)
		}
	}
	union = union.Intersect(clientBounds)
	if union.Dx() < 16 || union.Dy() < 8 {
		return image.Rectangle{}, false
	}
	return union, true
}

// selectMayhemCaptureBand 根据识别阶段、槽数与强制完整带标记选择本次截屏的目标区域与是否处于 Idle 顶带快检模式。
func selectMayhemCaptureBand(gameRect MayhemRecognizerRect, hint mayhemCaptureHint, table *MayhemGeometryTable) (band image.Rectangle, isProbe bool, ok bool) {
	if hint.ForceFullBand {
		if hint.CandidateCardCount == 3 || hint.CandidateCardCount == 4 {
			if narrow, narrowOK := ComputeMayhemCaptureBandForCount(gameRect, hint.CandidateCardCount, table); narrowOK {
				return narrow, false, true
			}
		}
		full, fullOK := ComputeMayhemCaptureUnionBand(gameRect, table)
		return full, false, fullOK
	}
	switch hint.Phase {
	case MayhemPhaseIdle:
		if probe, probeOK := ComputeMayhemCaptureProbeBand(gameRect, table); probeOK {
			return probe, true, true
		}
	case MayhemPhaseAppearing:
		if hint.CandidateCardCount == 3 || hint.CandidateCardCount == 4 {
			if narrow, narrowOK := ComputeMayhemCaptureBandForCount(gameRect, hint.CandidateCardCount, table); narrowOK {
				return narrow, false, true
			}
		}
	case MayhemPhaseActive:
		if hint.ActiveCardCount == 3 || hint.ActiveCardCount == 4 {
			if narrow, narrowOK := ComputeMayhemCaptureBandForCount(gameRect, hint.ActiveCardCount, table); narrowOK {
				return narrow, false, true
			}
		}
	}
	full, fullOK := ComputeMayhemCaptureUnionBand(gameRect, table)
	return full, false, fullOK
}

// selectMayhemCaptureBandForMode 在 selectMayhemCaptureBand 基础上支持按当前引擎/恢复态跳过 Idle 顶带快检：
// 当处于 preferPrintWindow、黑屏恢复探测态或 ForceFullBand（降频解锁/热跟拍）态时，Idle 直接单次截取目标完整带，避免同帧二次渲染或漏清引擎降频状态。
func selectMayhemCaptureBandForMode(gameRect MayhemRecognizerRect, hint mayhemCaptureHint, table *MayhemGeometryTable, skipProbe bool) (band image.Rectangle, isProbe bool, ok bool) {
	if (skipProbe || hint.ForceFullBand) && hint.Phase == MayhemPhaseIdle {
		if hint.CandidateCardCount == 3 || hint.CandidateCardCount == 4 {
			if narrow, narrowOK := ComputeMayhemCaptureBandForCount(gameRect, hint.CandidateCardCount, table); narrowOK {
				return narrow, false, true
			}
		}
		full, fullOK := ComputeMayhemCaptureUnionBand(gameRect, table)
		return full, false, fullOK
	}
	return selectMayhemCaptureBand(gameRect, hint, table)
}

// mayhemBGRAPixelByteLen 校验 32bpp BGRA 尺寸合法性（含 32 位有符号整数上限与乘法溢出检查），并返回所需字节数 w*h*4。
func mayhemBGRAPixelByteLen(w, h int) (int, bool) {
	if w <= 0 || h <= 0 {
		return 0, false
	}
	// 兼容 Windows BITMAPINFOHEADER 的 int32 BiWidth / -BiHeight 限制，避免 64 位 int 强转截断。
	if w > math.MaxInt32 || h > math.MaxInt32 {
		return 0, false
	}
	maxInt := int(^uint(0) >> 1)
	if w > maxInt/4 || h > maxInt/(w*4) {
		return 0, false
	}
	needBytes := w * h * 4
	if needBytes <= 0 || needBytes/4/w != h {
		return 0, false
	}
	return needBytes, true
}

// resizeMayhemPixelBuffer 按 w*h*4 字节数显式对齐可复用像素切片长度（容量足够时零分配重切，不足时扩容），
// 防止 PrintWindow 截取窄带缩短切片长度后切回 BitBlt 复用完整带时返回偏短的 MayhemPixelView.Pix。
func resizeMayhemPixelBuffer(buf []byte, w, h int) ([]byte, int, bool) {
	needBytes, ok := mayhemBGRAPixelByteLen(w, h)
	if !ok {
		return buf[:0], 0, false
	}
	if cap(buf) < needBytes {
		buf = make([]byte, needBytes)
	} else {
		buf = buf[:needBytes]
	}
	return buf, needBytes, true
}

// makeMayhemBGRAView 构造并校验 32bpp BGRA 像素视图，确保 len(Pix) == Stride*Bounds.Dy()，
// 防止偏短切片流入 pixelLumaInline 触发越界 panic。
func makeMayhemBGRAView(buf []byte, band image.Rectangle) (MayhemPixelView, bool) {
	w, h := band.Dx(), band.Dy()
	needBytes, ok := mayhemBGRAPixelByteLen(w, h)
	if !ok || len(buf) < needBytes {
		return MayhemPixelView{}, false
	}
	return MayhemPixelView{
		Pix:    buf[:needBytes],
		Stride: w * 4,
		Format: MayhemPixelBGRA,
		Bounds: band,
	}, true
}

// mayhemDIBPixelStore 维护单个可复用 DIB 的尺寸元数据与像素拷贝缓冲，供 Windows 实现与跨平台复用单测共享。
type mayhemDIBPixelStore struct {
	dibW        int
	dibH        int
	pixelBuffer []byte
}

// ensurePixelBufferLen 对齐 pixelBuffer 长度至 w*h*4（复用快速路径也必须恢复完整切片长度）。
func (s *mayhemDIBPixelStore) ensurePixelBufferLen(w, h int) (int, bool) {
	buf, needBytes, ok := resizeMayhemPixelBuffer(s.pixelBuffer, w, h)
	if !ok {
		return 0, false
	}
	s.pixelBuffer = buf
	return needBytes, true
}

// copyBitBltBytes 将 BitBlt DIB 字节拷贝进复用缓冲，显式写回 pixelBuffer[:needBytes] 并返回校验后的像素视图。
func (s *mayhemDIBPixelStore) copyBitBltBytes(src []byte, band image.Rectangle) (MayhemPixelView, bool) {
	w, h := band.Dx(), band.Dy()
	needBytes, ok := s.ensurePixelBufferLen(w, h)
	if !ok || len(src) < needBytes {
		return MayhemPixelView{}, false
	}
	copy(s.pixelBuffer, src[:needBytes])
	return makeMayhemBGRAView(s.pixelBuffer, band)
}

// copyPrintWindowROI 从整窗客户区 BGRA 缓冲裁出 band ROI 写入复用缓冲；不改动 dibW/dibH 以保持既有 BitBlt DIB 复用元数据。
func (s *mayhemDIBPixelStore) copyPrintWindowROI(fullSrc []byte, fullW, fullH int, band image.Rectangle) (MayhemPixelView, bool) {
	if fullW <= 0 || fullH <= 0 || band.Empty() {
		return MayhemPixelView{}, false
	}
	clientBounds := image.Rect(0, 0, fullW, fullH)
	if !band.In(clientBounds) {
		return MayhemPixelView{}, false
	}
	fullStride := fullW * 4
	if fullStride <= 0 || fullStride/4 != fullW || len(fullSrc) < fullH*fullStride {
		return MayhemPixelView{}, false
	}
	roiW, roiH := band.Dx(), band.Dy()
	if _, ok := s.ensurePixelBufferLen(roiW, roiH); !ok {
		return MayhemPixelView{}, false
	}
	roiStride := roiW * 4
	for row := 0; row < roiH; row++ {
		srcOff := (band.Min.Y+row)*fullStride + band.Min.X*4
		dstOff := row * roiStride
		copy(s.pixelBuffer[dstOff:dstOff+roiStride], fullSrc[srcOff:srcOff+roiStride])
	}
	return makeMayhemBGRAView(s.pixelBuffer, band)
}

// ensureManagedDIB 统一协调原生 DIB 句柄与 Go 侧 pixelBuffer 的新建、同尺寸复用、模式切换及失败释放。
// withPixelBuffer=false（native-only）时不申请也不保留 pixelBuffer；
// native-only 同尺寸切回 withPixelBuffer=true（普通模式）时复用原生句柄并恢复完整 w*h*4 缓冲。
func (s *mayhemDIBPixelStore) ensureManagedDIB(
	hasNative bool,
	w, h int,
	withPixelBuffer bool,
	releaseNative func(),
	createNative func(w, h int) bool,
) bool {
	if _, ok := mayhemBGRAPixelByteLen(w, h); !ok {
		return false
	}
	if hasNative && s.dibW == w && s.dibH == h {
		if !withPixelBuffer {
			// native-only 模式不保留 Go 侧 pixelBuffer，避免普通模式切入后残留整帧堆切片。
			s.pixelBuffer = nil
			return true
		}
		// 复用快速路径同样必须显式恢复 pixelBuffer 长度至 w*h*4，避免此前 PrintWindow 截窄带或 native-only 切换后缺缓冲。
		_, ok := s.ensurePixelBufferLen(w, h)
		return ok
	}

	// 先释放旧原生句柄并重置尺寸；普通模式保留 pixelBuffer 容量按需复用，native-only 直接清空引用。
	if releaseNative != nil {
		releaseNative()
	}
	s.resetDims()
	if !withPixelBuffer {
		s.pixelBuffer = nil
	}

	if createNative == nil || !createNative(w, h) {
		return false
	}
	if withPixelBuffer {
		if _, ok := s.ensurePixelBufferLen(w, h); !ok {
			if releaseNative != nil {
				releaseNative()
			}
			s.resetDims()
			return false
		}
	}
	s.dibW = w
	s.dibH = h
	return true
}

func (s *mayhemDIBPixelStore) resetDims() {
	s.dibW = 0
	s.dibH = 0
}

func (s *mayhemDIBPixelStore) release() {
	s.dibW = 0
	s.dibH = 0
	s.pixelBuffer = nil
}

// mayhemCaptureBackendState 维护 BitBlt/PrintWindow 切换、Idle 顶带快检升级与完整带黑屏复核的状态机，
// 纯逻辑跨平台抽离以便在 macOS 上完整验证各种边界路径。
type mayhemCaptureBackendState struct {
	engineName        string
	blackStreak       int
	preferPrintWindow bool
	printWindowProbed int
}

// mayhemCaptureOpResult 封装单次后端截屏操作结果（含顶带命中状态与候选槽数，供热跟拍与 3 卡宽裁剪使用）。
type mayhemCaptureOpResult struct {
	view           MayhemPixelView
	usedEngine     string
	probeSkipped   bool
	probeHit       bool
	probeCardCount int
	captured       bool
}

func (s *mayhemCaptureBackendState) captureWithOps(
	gameRect MayhemRecognizerRect,
	exclusiveFullscreen bool,
	hint mayhemCaptureHint,
	geom *MayhemGeometryTable,
	captureBitBlt func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool),
	capturePrintWindow func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool),
) (view MayhemPixelView, usedEngine string, probeSkipped bool, captured bool) {
	res := s.captureWithOpsResult(gameRect, exclusiveFullscreen, hint, geom, captureBitBlt, capturePrintWindow)
	return res.view, res.usedEngine, res.probeSkipped, res.captured
}

func (s *mayhemCaptureBackendState) captureWithOpsResult(
	gameRect MayhemRecognizerRect,
	exclusiveFullscreen bool,
	hint mayhemCaptureHint,
	geom *MayhemGeometryTable,
	captureBitBlt func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool),
	capturePrintWindow func(band image.Rectangle, useProbeDIB bool) (MayhemPixelView, bool),
) mayhemCaptureOpResult {
	if s.engineName == "" {
		s.engineName = "bitblt"
	}
	// preferPrintWindow 下整窗渲染无裁剪收益，且黑屏连击、引擎待解锁降频或热跟拍期间需直接单次截完整带，均跳过顶带快检。
	skipProbe := s.preferPrintWindow || s.blackStreak > 0 || hint.ForceFullBand
	band, isProbe, bandOK := selectMayhemCaptureBandForMode(gameRect, hint, geom, skipProbe)
	if !bandOK {
		return mayhemCaptureOpResult{usedEngine: s.engineName}
	}

	captureBand := func(targetBand image.Rectangle, useProbeDIB bool) (MayhemPixelView, string, bool) {
		if s.preferPrintWindow {
			if v, ok := capturePrintWindow(targetBand, useProbeDIB); ok {
				return v, "printwindow", true
			}
			s.preferPrintWindow = false
		}
		if v, ok := captureBitBlt(targetBand, useProbeDIB); ok {
			return v, "bitblt", true
		}
		return MayhemPixelView{}, "bitblt", false
	}

	view, usedEngine, ok := captureBand(band, isProbe)
	if !ok {
		return mayhemCaptureOpResult{usedEngine: s.engineName}
	}

	resProbeHit := false
	resProbeCardCount := 0
	if isProbe {
		probeBlack := mayhemViewIsMostlyBlack(view)
		if !probeBlack {
			resProbeCardCount = mayhemProbeBandCandidateCardCount(view, gameRect, geom, hint.GateCfg)
			resProbeHit = resProbeCardCount > 0
		}
		if !probeBlack && !resProbeHit {
			// Idle 顶带确认非黑且无疑似卡框：直接跳过完整门禁，避免把残缺 probeBand 喂给 EvaluateMayhemGate 重扫。
			s.blackStreak = 0
			s.engineName = usedEngine
			return mayhemCaptureOpResult{
				usedEngine:   usedEngine,
				probeSkipped: true,
				captured:     true,
			}
		}
		// 无论顶带命中卡框还是顶带局部发黑，均先升级完整带复核/识别；
		// 仅 3 槽命中时按 3 卡宽度截屏（面积较 4 卡并集减少 ~26%），4 槽命中或顶带发黑复核沿用 3/4 并集带防漏检。
		var fullBand image.Rectangle
		var fullOK bool
		if resProbeCardCount == 3 {
			fullBand, fullOK = ComputeMayhemCaptureBandForCount(gameRect, 3, geom)
		} else {
			fullBand, fullOK = ComputeMayhemCaptureUnionBand(gameRect, geom)
		}
		if !fullOK {
			return mayhemCaptureOpResult{usedEngine: usedEngine}
		}
		fullView, fullEngine, fullCapOK := captureBand(fullBand, false)
		if !fullCapOK {
			return mayhemCaptureOpResult{usedEngine: fullEngine}
		}
		band = fullBand
		view = fullView
		usedEngine = fullEngine
		isProbe = false
	} else if hint.Phase == MayhemPhaseIdle && !mayhemViewIsMostlyBlack(view) {
		// 热跟拍/强制完整带单次截屏时，直接复用已截像素执行零额外 BitBlt 的顶带命中复核，
		// 使 pacer 能在流光期维持短间隔跟拍并在连续 2 帧顶带未命中时立即退出。
		resProbeCardCount = mayhemProbeBandCandidateCardCount(view, gameRect, geom, hint.GateCfg)
		resProbeHit = resProbeCardCount > 0
	}

	// 仅在完整带（或 Active 槽带）上推进黑屏计数；BitBlt 连续黑屏时试探 PrintWindow 并直接截取当前完整带。
	if usedEngine == "bitblt" {
		if mayhemViewIsMostlyBlack(view) {
			s.blackStreak++
			if s.blackStreak%mayhemPrintWindowProbeEvery == 0 && !exclusiveFullscreen {
				s.printWindowProbed++
				if altView, altOK := capturePrintWindow(band, false); altOK && !mayhemViewIsMostlyBlack(altView) {
					s.preferPrintWindow = true
					s.blackStreak = 0
					usedEngine = "printwindow"
					view = altView
				}
			}
		} else {
			s.blackStreak = 0
		}
	} else if mayhemViewIsMostlyBlack(view) {
		s.blackStreak++
		if s.blackStreak >= mayhemPrintWindowProbeEvery {
			s.preferPrintWindow = false
			s.blackStreak = 0
		}
	} else {
		s.blackStreak = 0
	}

	s.engineName = usedEngine
	return mayhemCaptureOpResult{
		view:           view,
		usedEngine:     usedEngine,
		probeSkipped:   false,
		probeHit:       resProbeHit,
		probeCardCount: resProbeCardCount,
		captured:       true,
	}
}

// mayhemProbeBandMayHaveCards 对 Idle 顶带截屏执行宽松预检：
// 若 3 槽或 4 槽布局下至少 2 张卡同时出现明显高亮顶框与较暗上方背景，返回 true 触发同帧升级完整带截屏。
func mayhemProbeBandMayHaveCards(view MayhemPixelView, gameRect MayhemRecognizerRect, table *MayhemGeometryTable, gateCfg *MayhemGateConfig) bool {
	return mayhemProbeBandCandidateCardCount(view, gameRect, table, gateCfg) > 0
}

// mayhemProbeBandCandidateCardCount 对顶带（或完整带上部）执行宽松预检并返回命中的候选槽数（3、4 或 0）：
// 只要 4 卡布局顶框命中 ≥3 槽即优先返回 4（保证四选一零漏检）；否则 3 卡布局命中 ≥2 槽返回 3（按 3 卡宽截屏）；
// 若 3 卡未达标但 4 卡命中 ≥2 槽仍返回 4 兜底升级。
func mayhemProbeBandCandidateCardCount(view MayhemPixelView, gameRect MayhemRecognizerRect, table *MayhemGeometryTable, gateCfg *MayhemGateConfig) int {
	if view.Empty() || gameRect.W < 320 || gameRect.H < 240 {
		return 0
	}
	minTopLuma := mayhemProbeMinTopSegLuma
	minBgDelta := mayhemProbeMinTopBgDelta
	if gateCfg != nil {
		if gateCfg.MinTopSegLuma > 0 && gateCfg.MinTopSegLuma-15.0 < minTopLuma {
			minTopLuma = gateCfg.MinTopSegLuma - 15.0
			if minTopLuma < 10.0 {
				minTopLuma = 10.0
			}
		}
		if gateCfg.MinTopBgDelta > 0 && gateCfg.MinTopBgDelta-10.0 < minBgDelta {
			minBgDelta = gateCfg.MinTopBgDelta - 10.0
			if minBgDelta < 5.0 {
				minBgDelta = 5.0
			}
		}
	}
	countHits := func(count int) int {
		layout, ok := ComputeMayhemLayout(gameRect, count, 1.0, table)
		if !ok {
			return 0
		}
		hits := 0
		for _, slot := range layout.Slots {
			bgL, _, bgOK := mayhemRectLumaStatsGrid(view, slot.AboveBgRect, 12, 4)
			if !bgOK {
				continue
			}
			tb := slot.TopBorderRect.Intersect(view.Bounds)
			if tb.Empty() {
				continue
			}
			bestMin := -1.0
			rowStep := mayhemMaxInt(1, tb.Dy()/6)
			for y := tb.Min.Y; y < tb.Max.Y; y += rowStep {
				y1 := mayhemMinInt(y+2, tb.Max.Y)
				segMin := 255.0
				allOK := true
				for sIdx := 0; sIdx < 3; sIdx++ {
					sr := slot.TopSegmentRects[sIdx]
					sr.Min.Y = y
					sr.Max.Y = y1
					mean, _, segOK := mayhemRectLumaStatsGrid(view, sr, 10, 2)
					if !segOK {
						allOK = false
						break
					}
					if mean < segMin {
						segMin = mean
					}
				}
				if allOK && segMin > bestMin {
					bestMin = segMin
				}
			}
			if bestMin >= minTopLuma && (bestMin-bgL) >= minBgDelta {
				hits++
			}
		}
		return hits
	}
	hits3 := countHits(3)
	hits4 := countHits(4)
	if hits4 >= 3 {
		return 4
	}
	if hits3 >= 2 {
		return 3
	}
	if hits4 >= 2 {
		return 4
	}
	return 0
}

// mayhemGameWindowCacheState 描述游戏主窗口（League of Legends.exe）的只读句柄状态快照，
// 供跨平台纯函数统一判定句柄缓存准入与失效条件。
type mayhemGameWindowCacheState struct {
	Alive         bool // 窗口句柄是否存活（Win32 IsWindow）
	PIDMatch      bool // 窗口所属 PID 是否与缓存 PID 匹配
	ClassMatch    bool // 窗口类名是否与缓存类名匹配
	Visible       bool // 窗口是否可见（Win32 IsWindowVisible）
	Minimized     bool // 窗口是否最小化（Win32 IsIconic）
	HasClientArea bool // 客户区宽高是否均大于 0（Win32 GetClientRect）
}

// isMayhemGameMainWindowClass 判定窗口类名是否为英雄联盟游戏主窗口类（RiotWindowClass）。
func isMayhemGameMainWindowClass(className string) bool {
	return strings.EqualFold(strings.TrimSpace(className), mayhemGameWindowMainClass)
}

// isMayhemGameWindowCacheable 判定游戏窗口是否允许写入句柄缓存或继续复用。
// 仅缓存 RiotWindowClass 有效主窗（必须可见；未最小化时还需客户区达到有效尺寸，最小化态仍校验可见性），
// 拒绝隐藏辅助窗、非主窗或 0x0 占位窗进入缓存防止锁死。
func isMayhemGameWindowCacheable(state mayhemGameWindowCacheState) bool {
	if !state.Alive || !state.PIDMatch || !state.ClassMatch || !state.Visible {
		return false
	}
	if state.Minimized {
		return true
	}
	return state.HasClientArea
}

// shouldInvalidateMayhemGameHWNDCache 判定已缓存的游戏窗口句柄是否失效并需要清空重查。
func shouldInvalidateMayhemGameHWNDCache(state mayhemGameWindowCacheState) bool {
	return !isMayhemGameWindowCacheable(state)
}

// mayhemGameWindowCacheStats 汇总游戏窗口句柄缓存命中与失效统计，便于诊断与单测核验。
type mayhemGameWindowCacheStats struct {
	Hits          uint64
	Misses        uint64
	Invalidations uint64
}

// mayhemGameWindowCache 维护经状态校验的游戏窗口句柄缓存，跳过稳态帧中的 Toolhelp32 快照与顶层窗口遍历。
type mayhemGameWindowCache struct {
	mu            sync.Mutex
	hwnd          uintptr
	pid           uint32
	className     string
	hits          uint64
	misses        uint64
	invalidations uint64
}

func (c *mayhemGameWindowCache) load() (uintptr, uint32, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hwnd, c.pid, c.className
}

func (c *mayhemGameWindowCache) storeIfCacheable(hwnd uintptr, pid uint32, className string, state mayhemGameWindowCacheState) bool {
	if hwnd == 0 || pid == 0 || !isMayhemGameMainWindowClass(className) || !isMayhemGameWindowCacheable(state) {
		return false
	}
	c.mu.Lock()
	c.hwnd = hwnd
	c.pid = pid
	c.className = strings.TrimSpace(className)
	c.mu.Unlock()
	return true
}

func (c *mayhemGameWindowCache) invalidateIfMatch(hwnd uintptr, pid uint32) {
	c.mu.Lock()
	if c.hwnd == hwnd && c.pid == pid {
		c.hwnd = 0
		c.pid = 0
		c.className = ""
	}
	c.mu.Unlock()
}

func (c *mayhemGameWindowCache) reset() {
	c.mu.Lock()
	c.hwnd = 0
	c.pid = 0
	c.className = ""
	c.mu.Unlock()
}

func (c *mayhemGameWindowCache) stats() mayhemGameWindowCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return mayhemGameWindowCacheStats{
		Hits:          c.hits,
		Misses:        c.misses,
		Invalidations: c.invalidations,
	}
}

// resolve 优先对已缓存游戏窗口句柄执行 O(1) 只读校验；失效或无缓存时清空并回调 locate 全量重查。
func (c *mayhemGameWindowCache) resolve(
	inspectCached func(hwnd uintptr, cachedPID uint32, cachedClass string) (mayhemGameWindowCacheState, bool),
	locate func() (hwnd uintptr, pid uint32, className string, state mayhemGameWindowCacheState, ok bool),
) (hwnd uintptr, state mayhemGameWindowCacheState, fromCache bool, ok bool) {
	if cachedHWND, cachedPID, cachedClass := c.load(); cachedHWND != 0 {
		cachedState, inspected := inspectCached(cachedHWND, cachedPID, cachedClass)
		if inspected && !shouldInvalidateMayhemGameHWNDCache(cachedState) {
			c.mu.Lock()
			c.hits++
			c.mu.Unlock()
			return cachedHWND, cachedState, true, true
		}
		c.mu.Lock()
		c.invalidations++
		if c.hwnd == cachedHWND && c.pid == cachedPID {
			c.hwnd = 0
			c.pid = 0
			c.className = ""
		}
		c.mu.Unlock()
	}

	locatedHWND, locatedPID, locatedClass, locatedState, located := locate()
	c.mu.Lock()
	c.misses++
	c.mu.Unlock()
	if !located || locatedHWND == 0 {
		return 0, mayhemGameWindowCacheState{}, false, false
	}
	c.storeIfCacheable(locatedHWND, locatedPID, locatedClass, locatedState)
	return locatedHWND, locatedState, false, true
}

// mayhemGameMetaCache 低频缓存游戏窗所在显示器 DPI 与 Shell D3D 独占全屏信号（默认 TTL 2s），
// 在窗口句柄、前台状态或客户区矩形发生变化时立即重查，避免稳态帧重复执行高开销系统调用。
type mayhemGameMetaCache struct {
	mu  sync.Mutex
	ttl time.Duration

	qunsValid      bool
	qunsAt         time.Time
	qunsHWND       uintptr
	qunsForeground bool
	d3dExclusive   bool
	qunsKnown      bool

	monValid      bool
	monAt         time.Time
	monHWND       uintptr
	monClientRect MayhemWindowRect
	monRect       MayhemWindowRect
	rawDPI        uint32
}

func (m *mayhemGameMetaCache) effectiveTTL() time.Duration {
	if m.ttl > 0 {
		return m.ttl
	}
	return defaultMayhemCaptureMetaTTL
}

func (m *mayhemGameMetaCache) queryQUNS(now time.Time, hwnd uintptr, foreground bool, fetch func() (bool, bool)) (d3dExclusive, qunsKnown bool) {
	m.mu.Lock()
	if m.qunsValid && m.qunsHWND == hwnd && m.qunsForeground == foreground && now.Sub(m.qunsAt) < m.effectiveTTL() {
		d3d, known := m.d3dExclusive, m.qunsKnown
		m.mu.Unlock()
		return d3d, known
	}
	m.mu.Unlock()

	d3d, known := fetch()
	m.mu.Lock()
	m.qunsValid = true
	m.qunsAt = now
	m.qunsHWND = hwnd
	m.qunsForeground = foreground
	m.d3dExclusive = d3d
	m.qunsKnown = known
	m.mu.Unlock()
	return d3d, known
}

func (m *mayhemGameMetaCache) queryMonitor(now time.Time, hwnd uintptr, clientRect MayhemWindowRect, fetch func() (MayhemWindowRect, uint32, bool)) (MayhemWindowRect, uint32) {
	m.mu.Lock()
	if m.monValid && m.monHWND == hwnd && m.monClientRect == clientRect && now.Sub(m.monAt) < m.effectiveTTL() {
		rect, dpi := m.monRect, m.rawDPI
		m.mu.Unlock()
		return rect, dpi
	}
	m.mu.Unlock()

	rect, dpi, _ := fetch()
	m.mu.Lock()
	m.monValid = true
	m.monAt = now
	m.monHWND = hwnd
	m.monClientRect = clientRect
	m.monRect = rect
	m.rawDPI = dpi
	m.mu.Unlock()
	return rect, dpi
}

func (m *mayhemGameMetaCache) reset() {
	m.mu.Lock()
	m.qunsValid = false
	m.monValid = false
	m.mu.Unlock()
}

// mayhemViewIsMostlyBlack 快速稀疏采样判断内存截屏是否为全黑帧（用于触发 PrintWindow 兜底试探）。
func mayhemViewIsMostlyBlack(view MayhemPixelView) bool {
	if view.Empty() {
		return true
	}
	b := view.Bounds
	stepX := mayhemMaxInt(1, b.Dx()/16)
	stepY := mayhemMaxInt(1, b.Dy()/8)
	var sum float64
	var cnt int
	for y := b.Min.Y + stepY/2; y < b.Max.Y; y += stepY {
		for x := b.Min.X + stepX/2; x < b.Max.X; x += stepX {
			r, g, bl, ok := view.PixelRGB(x, y)
			if !ok {
				continue
			}
			sum += 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)
			cnt++
		}
	}
	if cnt == 0 {
		return true
	}
	return sum/float64(cnt) <= 4.0
}

// mayhemProcessCPUTime 返回当前进程累计 CPU 时间（用户态 + 内核态），供子进程每 60s 估算 cpuPct。
func mayhemProcessCPUTime() (time.Duration, bool) {
	return nativeMayhemProcessCPUTime()
}
