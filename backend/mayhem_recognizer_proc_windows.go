//go:build windows

package main

import (
	"context"
	"errors"
	"image"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// R325 W3 T11：Windows 子进程平台实现：
// 1. 纯 Go（CGO_ENABLED=0）调用 WinRT Windows.Media.Ocr（支持 zh-Hans-CN，缺包优雅降级为 Available()=false）；
// 2. 通过 GetProcessTimes 获取当前子进程自身 CPU 时间用于 metrics.cpuPct 统计。
// 严格不写磁盘、不调用 OpenProcess、不触碰游戏进程。

const (
	mayhemRoInitMultithreaded   = 1
	mayhemBitmapFormatBgra8     = 87
	mayhemBitmapAlphaIgnore     = 2
	mayhemBitmapAccessWrite     = 2
	mayhemAsyncStatusStarted    = 0
	mayhemAsyncStatusCompleted  = 1
	mayhemWinRTOCRTimeout       = 220 * time.Millisecond
	mayhemWinRTOCRRetryTimeout  = 100 * time.Millisecond
	mayhemWinRTOCRWarmupTimeout = 2 * time.Second
	mayhemWinRTOCRCancelWait    = 20 * time.Millisecond
	mayhemWinRTOCRPollInterval  = 2 * time.Millisecond
)

var (
	mayhemKernel32       = windows.NewLazySystemDLL("kernel32.dll")
	mayhemRtlMoveMemory  = mayhemKernel32.NewProc("RtlMoveMemory")
	mayhemWinRTBase      = windows.NewLazySystemDLL("api-ms-win-core-winrt-l1-1-0.dll")
	mayhemWinRTStringDLL = windows.NewLazySystemDLL("api-ms-win-core-winrt-string-l1-1-0.dll")
	mayhemRoInitialize   = mayhemWinRTBase.NewProc("RoInitialize")
	mayhemRoUninitialize = mayhemWinRTBase.NewProc("RoUninitialize")
	mayhemRoGetFactory   = mayhemWinRTBase.NewProc("RoGetActivationFactory")
	mayhemHStrCreate     = mayhemWinRTStringDLL.NewProc("WindowsCreateString")
	mayhemHStrDelete     = mayhemWinRTStringDLL.NewProc("WindowsDeleteString")
	mayhemHStrRawBuf     = mayhemWinRTStringDLL.NewProc("WindowsGetStringRawBuffer")

	// WinRT 接口 IID（严格对齐 Windows SDK IDL）。
	iidILanguageFactory        = windows.GUID{Data1: 0x9B0252AC, Data2: 0x0C27, Data3: 0x44F8, Data4: [8]byte{0xB7, 0x92, 0x97, 0x93, 0xFB, 0x66, 0xC6, 0x3E}}
	iidIOcrEngineStatics       = windows.GUID{Data1: 0x5BFFA85A, Data2: 0x3384, Data3: 0x3540, Data4: [8]byte{0x99, 0x40, 0x69, 0x91, 0x20, 0xD4, 0x28, 0xA8}}
	iidISoftwareBitmapFactory  = windows.GUID{Data1: 0xC99FEB69, Data2: 0x2D62, Data3: 0x4D47, Data4: [8]byte{0xA6, 0xB3, 0x4F, 0xDB, 0x6A, 0x07, 0xFD, 0xF8}}
	iidIBitmapBuffer           = windows.GUID{Data1: 0xA53E04C4, Data2: 0x399C, Data3: 0x438C, Data4: [8]byte{0xB2, 0x8F, 0xA6, 0x3A, 0x6B, 0x83, 0xD1, 0xA1}}
	iidIMemoryBuffer           = windows.GUID{Data1: 0xFBC4DD2A, Data2: 0x245B, Data3: 0x11E4, Data4: [8]byte{0xAF, 0x98, 0x68, 0x94, 0x23, 0x26, 0x0C, 0xF8}}
	iidIMemoryBufferByteAccess = windows.GUID{Data1: 0x5B0D3235, Data2: 0x4DBA, Data3: 0x4D44, Data4: [8]byte{0x86, 0x5E, 0x8F, 0x1D, 0x0E, 0x4F, 0xD0, 0x4D}}
	iidIClosable               = windows.GUID{Data1: 0x30D5A829, Data2: 0x7FA4, Data3: 0x4026, Data4: [8]byte{0x83, 0xBB, 0xD7, 0x5B, 0xAE, 0x4E, 0xA9, 0x9E}}
	iidIAsyncInfo              = windows.GUID{Data1: 0x00000036, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
)

type mayhemWinRTObject struct {
	vtable *[24]uintptr
}

func (o *mayhemWinRTObject) call(slot int, args ...uintptr) uintptr {
	var stack [8]uintptr
	var all []uintptr
	if 1+len(args) <= len(stack) {
		all = stack[:1+len(args)]
	} else {
		all = make([]uintptr, 1+len(args))
	}
	all[0] = uintptr(unsafe.Pointer(o))
	copy(all[1:], args)
	r, _, _ := syscall.SyscallN(o.vtable[slot], all...)
	runtime.KeepAlive(o)
	return r
}

func (o *mayhemWinRTObject) release() {
	if o != nil {
		o.call(2)
	}
}

func (o *mayhemWinRTObject) queryInterface(iid *windows.GUID) (*mayhemWinRTObject, bool) {
	if o == nil {
		return nil, false
	}
	var out *mayhemWinRTObject
	hr := o.call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(iid)
	runtime.KeepAlive(&out)
	if winrtFailed(hr) || out == nil {
		return nil, false
	}
	return out, true
}

func (o *mayhemWinRTObject) closeClosable() {
	if closable, ok := o.queryInterface(&iidIClosable); ok {
		closable.call(6) // IClosable::Close
		closable.release()
	}
}

func winrtFailed(hr uintptr) bool {
	return int32(hr) < 0
}

type mayhemBitmapPlaneDesc struct {
	StartIndex int32
	Width      int32
	Height     int32
	Stride     int32
}

func winrtNewHString(s string) (uintptr, error) {
	utf16, err := windows.UTF16FromString(s)
	if err != nil {
		return 0, err
	}
	// UTF16FromString 含末尾 NUL，HSTRING 长度不含末尾 NUL。
	n := len(utf16) - 1
	if n < 0 {
		n = 0
	}
	var hstr uintptr
	var hr uintptr
	if len(utf16) > 0 {
		hr, _, _ = mayhemHStrCreate.Call(uintptr(unsafe.Pointer(&utf16[0])), uintptr(n), uintptr(unsafe.Pointer(&hstr)))
		runtime.KeepAlive(utf16)
		runtime.KeepAlive(&hstr)
	} else {
		hr, _, _ = mayhemHStrCreate.Call(0, 0, uintptr(unsafe.Pointer(&hstr)))
		runtime.KeepAlive(&hstr)
	}
	if winrtFailed(hr) {
		return 0, errors.New("WindowsCreateString failed")
	}
	return hstr, nil
}

func winrtDeleteHString(hstr uintptr) {
	if hstr != 0 {
		mayhemHStrDelete.Call(hstr)
	}
}

func winrtHStringToGo(hstr uintptr) string {
	if hstr == 0 {
		return ""
	}
	var length uint32
	bufPtr, _, _ := mayhemHStrRawBuf.Call(hstr, uintptr(unsafe.Pointer(&length)))
	runtime.KeepAlive(&length)
	if bufPtr == 0 || length == 0 || length > 4096 {
		return ""
	}
	out := make([]uint16, int(length))
	mayhemRtlMoveMemory.Call(uintptr(unsafe.Pointer(&out[0])), bufPtr, uintptr(length)*2)
	runtime.KeepAlive(out)
	return windows.UTF16ToString(out)
}

func winrtActivationFactory(className string, iid *windows.GUID) (*mayhemWinRTObject, error) {
	hstr, err := winrtNewHString(className)
	if err != nil {
		return nil, err
	}
	defer winrtDeleteHString(hstr)
	var factory *mayhemWinRTObject
	hr, _, _ := mayhemRoGetFactory.Call(hstr, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&factory)))
	runtime.KeepAlive(iid)
	runtime.KeepAlive(&factory)
	if winrtFailed(hr) || factory == nil {
		return nil, errors.New("RoGetActivationFactory failed")
	}
	return factory, nil
}

// winrtMayhemTitleOCR 在独立锁线程 COM MTA worker 内运行 Windows.Media.Ocr，避免跨线程单元冲突；
// 并发队列、真实请求抢占预热与毫秒级取消关闭统一交由跨平台 mayhemOCRWorker 调度。
type winrtMayhemTitleOCR struct {
	available bool
	worker    *mayhemOCRWorker
}

func newNativeMayhemOCR() MayhemTitleOCR {
	if mayhemWinRTBase.Load() != nil || mayhemWinRTStringDLL.Load() != nil {
		return &winrtMayhemTitleOCR{available: false}
	}
	if mayhemRoInitialize.Find() != nil || mayhemRoGetFactory.Find() != nil || mayhemHStrCreate.Find() != nil {
		return &winrtMayhemTitleOCR{available: false}
	}

	ocr := &winrtMayhemTitleOCR{
		worker: newMayhemOCRWorker(),
	}
	initDone := make(chan bool, 1)

	go func() {
		defer recoverPanic("mayhem_ocr_windows.worker")
		defer ocr.worker.finish()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		hr, _, _ := mayhemRoInitialize.Call(mayhemRoInitMultithreaded)
		// S_OK (0) 或 S_FALSE (1) 表示当前线程已初始化，需配对 RoUninitialize；RPC_E_CHANGED_MODE 表示线程已初始化。
		needUninit := hr == 0 || hr == 1
		if winrtFailed(hr) && uint32(hr) != 0x80010106 {
			initDone <- false
			return
		}
		if needUninit {
			defer mayhemRoUninitialize.Call()
		}

		engine, sbFactory, ok := createWinRTChineseOcrEngine()
		if !ok {
			initDone <- false
			return
		}
		defer engine.release()
		defer sbFactory.release()

		initDone <- true
		ocr.worker.runLoop(func(ctx context.Context, stopCh <-chan struct{}, req mayhemOCRWorkItem) (string, error) {
			timeout := req.timeout
			if timeout <= 0 {
				timeout = mayhemWinRTOCRTimeout
			}
			return recognizeBGRAWithWinRT(ctx, stopCh, engine, sbFactory, req.bgra, req.width, req.height, timeout)
		})
	}()

	ocr.available = <-initDone
	if !ocr.available {
		ocr.Close()
	}
	return ocr
}

func createWinRTChineseOcrEngine() (engine *mayhemWinRTObject, sbFactory *mayhemWinRTObject, ok bool) {
	langFactory, err := winrtActivationFactory("Windows.Globalization.Language", &iidILanguageFactory)
	if err != nil {
		return nil, nil, false
	}
	defer langFactory.release()

	ocrStatics, err := winrtActivationFactory("Windows.Media.Ocr.OcrEngine", &iidIOcrEngineStatics)
	if err != nil {
		return nil, nil, false
	}
	defer ocrStatics.release()

	sbFactory, err = winrtActivationFactory("Windows.Graphics.Imaging.SoftwareBitmap", &iidISoftwareBitmapFactory)
	if err != nil {
		return nil, nil, false
	}

	// 优先请求 zh-Hans-CN，若不可用则回退 zh-Hans；均未安装语言包时优雅降级。
	for _, tag := range []string{"zh-Hans-CN", "zh-Hans"} {
		hTag, hErr := winrtNewHString(tag)
		if hErr != nil {
			continue
		}
		var langObj *mayhemWinRTObject
		hr := langFactory.call(6, hTag, uintptr(unsafe.Pointer(&langObj))) // ILanguageFactory::CreateLanguage
		runtime.KeepAlive(&langObj)
		winrtDeleteHString(hTag)
		if winrtFailed(hr) || langObj == nil {
			continue
		}
		var supported uint8
		hrSup := ocrStatics.call(8, uintptr(unsafe.Pointer(langObj)), uintptr(unsafe.Pointer(&supported))) // IOcrEngineStatics::IsLanguageSupported
		runtime.KeepAlive(&supported)
		if !winrtFailed(hrSup) && supported != 0 {
			var eng *mayhemWinRTObject
			hrEng := ocrStatics.call(9, uintptr(unsafe.Pointer(langObj)), uintptr(unsafe.Pointer(&eng))) // IOcrEngineStatics::TryCreateFromLanguage
			runtime.KeepAlive(&eng)
			langObj.release()
			if !winrtFailed(hrEng) && eng != nil {
				return eng, sbFactory, true
			}
			continue
		}
		langObj.release()
	}

	sbFactory.release()
	return nil, nil, false
}

func (o *winrtMayhemTitleOCR) Available() bool {
	return o != nil && o.available
}

func (o *winrtMayhemTitleOCR) Close() {
	if o == nil || o.worker == nil {
		return
	}
	o.worker.Close()
}

// Warmup 通过一张 128×48 白底黑字中文笔画点阵内存小图触发一次 WinRT RecognizeAsync，
// 迫使中文 OCR 模型权重在进局加载期真正完成冷加载（避免 64×32 纯黑空图短路退出导致首轮首槽仍耗 70ms+）。
// 预热优先级严格低于真实识别且单进程最多执行一次；真实识别到来或关停时立即取消让出 COM 线程，失败绝不修改 available 且不重试。
func (o *winrtMayhemTitleOCR) Warmup(ctx context.Context) error {
	if !o.Available() || o.worker == nil {
		return errors.New("winrt ocr unavailable")
	}
	bgra, w, h := buildMayhemOCRWarmupBGRA()
	return o.worker.Warmup(ctx, bgra, w, h, mayhemWinRTOCRWarmupTimeout)
}

func (o *winrtMayhemTitleOCR) RecognizeTitle(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	if !o.Available() || view.Empty() {
		return MayhemOCRResult{}, errors.New("winrt ocr unavailable")
	}
	bgra, w, h, ok := prepareMayhemOCRTitleBGRA(view, rect)
	if !ok {
		return MayhemOCRResult{}, errors.New("empty title roi")
	}
	return o.recognizePreparedBGRA(bgra, w, h)
}

// RecognizeTitleBinarized 使用反色白底黑字高对比预处理图像调用 WinRT OCR，提升 2 字短标题识别率。
func (o *winrtMayhemTitleOCR) RecognizeTitleBinarized(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	if !o.Available() || view.Empty() {
		return MayhemOCRResult{}, errors.New("winrt ocr unavailable")
	}
	bgra, w, h, ok := prepareMayhemOCRTitleBinarizedBGRA(view, rect)
	if !ok {
		return MayhemOCRResult{}, errors.New("empty binarized title roi")
	}
	return o.recognizePreparedBGRA(bgra, w, h)
}

// RecognizeTitleWithProfile 按指定预处理参数（2x/3x 放大、二值化/对比度拉伸/自适应反色、上下留白）调用 WinRT OCR，
// 并使用有界重试超时（100ms）防止慢单次调用阻塞主流程。
func (o *winrtMayhemTitleOCR) RecognizeTitleWithProfile(view MayhemPixelView, rect image.Rectangle, profile MayhemOCRPreprocessProfile) (MayhemOCRResult, error) {
	if !o.Available() || view.Empty() {
		return MayhemOCRResult{}, errors.New("winrt ocr unavailable")
	}
	bgra, w, h, ok := prepareMayhemOCRTitleWithProfileBGRA(view, rect, profile)
	if !ok {
		return MayhemOCRResult{}, errors.New("empty profiled title roi")
	}
	return o.recognizePreparedBGRAWithTimeout(bgra, w, h, mayhemWinRTOCRRetryTimeout)
}

func (o *winrtMayhemTitleOCR) recognizePreparedBGRA(bgra []byte, w, h int) (MayhemOCRResult, error) {
	return o.recognizePreparedBGRAWithTimeout(bgra, w, h, mayhemWinRTOCRTimeout)
}

func (o *winrtMayhemTitleOCR) recognizePreparedBGRAWithTimeout(bgra []byte, w, h int, timeout time.Duration) (MayhemOCRResult, error) {
	if o == nil || o.worker == nil {
		return MayhemOCRResult{}, errors.New("winrt ocr unavailable")
	}
	if timeout <= 0 {
		timeout = mayhemWinRTOCRTimeout
	}
	rawText, err := o.worker.Recognize(context.Background(), bgra, w, h, timeout)
	if err != nil {
		return MayhemOCRResult{}, err
	}
	text := strings.TrimSpace(rawText)
	if text == "" {
		return MayhemOCRResult{}, nil
	}
	return MayhemOCRResult{Text: text, Confidence: 0.90}, nil
}

func recognizeBGRAWithWinRT(ctx context.Context, stopCh <-chan struct{}, engine, sbFactory *mayhemWinRTObject, bgra []byte, w, h int, timeout time.Duration) (string, error) {
	if engine == nil || sbFactory == nil || len(bgra) < w*h*4 || w <= 0 || h <= 0 {
		return "", errors.New("invalid ocr bitmap input")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case <-stopCh:
		return "", errMayhemOCRClosed
	default:
	}
	if timeout <= 0 {
		timeout = mayhemWinRTOCRTimeout
	}

	var sb *mayhemWinRTObject
	// ISoftwareBitmapFactory::CreateWithAlpha (slot 7)
	hr := sbFactory.call(7, mayhemBitmapFormatBgra8, uintptr(w), uintptr(h), mayhemBitmapAlphaIgnore, uintptr(unsafe.Pointer(&sb)))
	runtime.KeepAlive(&sb)
	if winrtFailed(hr) || sb == nil {
		return "", errors.New("SoftwareBitmap.CreateWithAlpha failed")
	}
	canCloseBitmap := true
	defer func() {
		if canCloseBitmap {
			sb.closeClosable()
		}
		sb.release()
	}()

	// 写入像素到 SoftwareBitmap 并确保在 RecognizeAsync 前释放锁。
	if err := writeBGRAToSoftwareBitmap(sb, bgra, w, h); err != nil {
		return "", err
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case <-stopCh:
		return "", errMayhemOCRClosed
	default:
	}

	var asyncOp *mayhemWinRTObject
	// IOcrEngine::RecognizeAsync (slot 6)
	hr = engine.call(6, uintptr(unsafe.Pointer(sb)), uintptr(unsafe.Pointer(&asyncOp)))
	runtime.KeepAlive(&asyncOp)
	if winrtFailed(hr) || asyncOp == nil {
		return "", errors.New("OcrEngine.RecognizeAsync failed")
	}
	defer asyncOp.release()

	asyncInfo, ok := asyncOp.queryInterface(&iidIAsyncInfo)
	if !ok {
		canCloseBitmap = false
		return "", errors.New("query IAsyncInfo failed")
	}
	canCloseAsync := true
	defer func() {
		if canCloseAsync {
			asyncInfo.call(10) // IAsyncInfo::Close
		}
		asyncInfo.release()
	}()

	cancelAsync := func() {
		asyncInfo.call(9) // IAsyncInfo::Cancel
		// T11-4：Cancel 为异步请求，短暂等待脱离 Started 态；若仍为 Started，跳过 Close 仅 Release 避免与后台线程读竞争。
		if !waitWinRTAsyncNotStarted(asyncInfo, mayhemWinRTOCRCancelWait) {
			canCloseAsync = false
			canCloseBitmap = false
		}
	}

	var pollTimer *time.Timer
	defer func() {
		if pollTimer != nil {
			pollTimer.Stop()
		}
	}()

	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			cancelAsync()
			return "", err
		}
		select {
		case <-stopCh:
			cancelAsync()
			return "", errMayhemOCRClosed
		default:
		}

		var status uint32
		hrStatus := asyncInfo.call(7, uintptr(unsafe.Pointer(&status))) // IAsyncInfo::get_Status
		runtime.KeepAlive(&status)
		if winrtFailed(hrStatus) {
			canCloseAsync = false
			canCloseBitmap = false
			return "", errors.New("IAsyncInfo.get_Status failed")
		}
		if status == mayhemAsyncStatusCompleted {
			break
		}
		if status != mayhemAsyncStatusStarted {
			return "", errors.New("OcrEngine async failed or canceled")
		}
		if time.Now().After(deadline) {
			cancelAsync()
			return "", errors.New("OcrEngine async timeout")
		}
		if pollTimer == nil {
			pollTimer = time.NewTimer(mayhemWinRTOCRPollInterval)
		} else {
			pollTimer.Reset(mayhemWinRTOCRPollInterval)
		}
		select {
		case <-ctx.Done():
			cancelAsync()
			return "", ctx.Err()
		case <-stopCh:
			cancelAsync()
			return "", errMayhemOCRClosed
		case <-pollTimer.C:
		}
	}

	var ocrResult *mayhemWinRTObject
	// IAsyncOperation<OcrResult>::GetResults (slot 8)
	hr = asyncOp.call(8, uintptr(unsafe.Pointer(&ocrResult)))
	runtime.KeepAlive(&ocrResult)
	if winrtFailed(hr) || ocrResult == nil {
		return "", errors.New("OcrEngine GetResults failed")
	}
	defer ocrResult.release()

	var textHStr uintptr
	// IOcrResult::get_Text (slot 8)
	hr = ocrResult.call(8, uintptr(unsafe.Pointer(&textHStr)))
	runtime.KeepAlive(&textHStr)
	if winrtFailed(hr) {
		return "", errors.New("IOcrResult.get_Text failed")
	}
	defer winrtDeleteHString(textHStr)
	return winrtHStringToGo(textHStr), nil
}

// waitWinRTAsyncNotStarted 在 IAsyncInfo::Cancel 后短暂轮询确认异步任务已脱离 Started 态。
func waitWinRTAsyncNotStarted(asyncInfo *mayhemWinRTObject, wait time.Duration) bool {
	if asyncInfo == nil {
		return true
	}
	cancelDeadline := time.Now().Add(wait)
	for {
		var status uint32
		hr := asyncInfo.call(7, uintptr(unsafe.Pointer(&status))) // IAsyncInfo::get_Status
		runtime.KeepAlive(&status)
		if winrtFailed(hr) {
			return false
		}
		if status != mayhemAsyncStatusStarted {
			return true
		}
		if !time.Now().Before(cancelDeadline) {
			return false
		}
		time.Sleep(mayhemWinRTOCRPollInterval)
	}
}

func writeBGRAToSoftwareBitmap(sb *mayhemWinRTObject, bgra []byte, w, h int) error {
	var bitmapBuf *mayhemWinRTObject
	// ISoftwareBitmap::LockBuffer (slot 15)
	hr := sb.call(15, mayhemBitmapAccessWrite, uintptr(unsafe.Pointer(&bitmapBuf)))
	runtime.KeepAlive(&bitmapBuf)
	if winrtFailed(hr) || bitmapBuf == nil {
		return errors.New("SoftwareBitmap.LockBuffer failed")
	}
	defer func() {
		bitmapBuf.closeClosable()
		bitmapBuf.release()
	}()

	startIndex := 0
	dstStride := w * 4
	if ibb, ok := bitmapBuf.queryInterface(&iidIBitmapBuffer); ok {
		var desc mayhemBitmapPlaneDesc
		hrDesc := ibb.call(7, 0, uintptr(unsafe.Pointer(&desc)))
		runtime.KeepAlive(&desc)
		if !winrtFailed(hrDesc) && desc.Stride >= int32(w*4) && desc.StartIndex >= 0 {
			startIndex = int(desc.StartIndex)
			dstStride = int(desc.Stride)
		}
		ibb.release()
	}

	memBuf, ok := bitmapBuf.queryInterface(&iidIMemoryBuffer)
	if !ok {
		return errors.New("query IMemoryBuffer failed")
	}
	defer memBuf.release()

	var memRef *mayhemWinRTObject
	// IMemoryBuffer::CreateReference (slot 6)
	hr = memBuf.call(6, uintptr(unsafe.Pointer(&memRef)))
	runtime.KeepAlive(&memRef)
	if winrtFailed(hr) || memRef == nil {
		return errors.New("IMemoryBuffer.CreateReference failed")
	}
	defer func() {
		memRef.closeClosable()
		memRef.release()
	}()

	byteAccess, ok := memRef.queryInterface(&iidIMemoryBufferByteAccess)
	if !ok {
		return errors.New("query IMemoryBufferByteAccess failed")
	}
	defer byteAccess.release()

	var dataPtr *byte
	var capacity uint32
	// IMemoryBufferByteAccess::GetBuffer (slot 3, 直接继承 IUnknown)
	hr = byteAccess.call(3, uintptr(unsafe.Pointer(&dataPtr)), uintptr(unsafe.Pointer(&capacity)))
	runtime.KeepAlive(&dataPtr)
	runtime.KeepAlive(&capacity)
	if winrtFailed(hr) || dataPtr == nil {
		return errors.New("IMemoryBufferByteAccess.GetBuffer failed")
	}
	need := startIndex + (h-1)*dstStride + w*4
	if need <= 0 || uint32(need) > capacity {
		return errors.New("SoftwareBitmap buffer capacity insufficient")
	}

	dst := unsafe.Slice(dataPtr, int(capacity))
	srcStride := w * 4
	for row := 0; row < h; row++ {
		dstOff := startIndex + row*dstStride
		srcOff := row * srcStride
		copy(dst[dstOff:dstOff+srcStride], bgra[srcOff:srcOff+srcStride])
	}
	return nil
}

func nativeMayhemProcessCPUTime() (time.Duration, bool) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	// FILETIME 单位为 100ns。
	k := (int64(kernel.HighDateTime)<<32 | int64(kernel.LowDateTime)) * 100
	u := (int64(user.HighDateTime)<<32 | int64(user.LowDateTime)) * 100
	if k < 0 || u < 0 {
		return 0, false
	}
	return time.Duration(k + u), true
}
