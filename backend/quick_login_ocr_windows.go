//go:build windows

package main

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// winrt_ocr_rect 对应 Windows.Foundation.Rect（4 个 32 位浮点数，16 字节 ABI 布局）。
type winrt_ocr_rect struct {
	x      float32
	y      float32
	width  float32
	height float32
}

type quick_login_ocr_req struct {
	ctx     context.Context
	bgra    []byte
	width   int
	height  int
	timeout time.Duration
	resp_ch chan quick_login_ocr_resp
}

type quick_login_ocr_resp struct {
	text  string
	words []quick_login_ocr_word
	err   error
}

// quick_login_winrt_ocr 在独立锁线程 COM MTA worker 中运行 Windows.Media.Ocr，
// 返回全文以及每个词的 BoundingRect，供按钮定位与大区列表选区使用。
type quick_login_winrt_ocr struct {
	available bool
	req_ch    chan quick_login_ocr_req
	stop_ch   chan struct{}
	close_mu  sync.Mutex
	closed    bool
}

func new_quick_login_winrt_ocr() *quick_login_winrt_ocr {
	if mayhemWinRTBase.Load() != nil || mayhemWinRTStringDLL.Load() != nil {
		return &quick_login_winrt_ocr{available: false}
	}
	if mayhemRoInitialize.Find() != nil || mayhemRoGetFactory.Find() != nil || mayhemHStrCreate.Find() != nil {
		return &quick_login_winrt_ocr{available: false}
	}
	ocr := &quick_login_winrt_ocr{
		req_ch:  make(chan quick_login_ocr_req, 1),
		stop_ch: make(chan struct{}),
	}

	// 通过带 defer close(init_done) 与 recoverPanic 的统一启动器拉起 COM MTA 工作协程，
	// 即使初始化阶段发生 panic 也会立即关闭 init_done 返回 false，绝不永久死锁。
	ocr.available = start_quick_login_init_worker("quick_login_ocr_windows.worker", func(signal_ready func(bool)) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		hr, _, _ := mayhemRoInitialize.Call(mayhemRoInitMultithreaded)
		need_uninit := hr == 0 || hr == 1
		if winrtFailed(hr) && uint32(hr) != 0x80010106 {
			signal_ready(false)
			return
		}
		if need_uninit {
			defer mayhemRoUninitialize.Call()
		}

		engine, sb_factory, ok := createWinRTChineseOcrEngine()
		if !ok {
			signal_ready(false)
			return
		}
		defer engine.release()
		defer sb_factory.release()

		signal_ready(true)
		for {
			select {
			case <-ocr.stop_ch:
				return
			case req := <-ocr.req_ch:
				text, words, err := recognize_bgra_words_with_winrt(req.ctx, ocr.stop_ch, engine, sb_factory, req.bgra, req.width, req.height, req.timeout)
				select {
				case req.resp_ch <- quick_login_ocr_resp{text: text, words: words, err: err}:
				default:
				}
			}
		}
	})
	if !ocr.available {
		ocr.close()
	}
	return ocr
}

func (o *quick_login_winrt_ocr) is_available() bool {
	return o != nil && o.available
}

func (o *quick_login_winrt_ocr) close() {
	if o == nil {
		return
	}
	o.close_mu.Lock()
	if !o.closed && o.stop_ch != nil {
		o.closed = true
		close(o.stop_ch)
	}
	o.close_mu.Unlock()
}

// recognize_region 从帧中裁出指定客户区 ROI，调用 WinRT OCR 并把每个词框映射回客户区物理坐标。
func (o *quick_login_winrt_ocr) recognize_region(ctx context.Context, frame quick_login_frame, region quick_login_rect) (string, []quick_login_ocr_word, error) {
	if !o.is_available() {
		return "", nil, errors.New("winrt ocr unavailable")
	}
	if !frame.valid() {
		return "", nil, errors.New("invalid capture frame")
	}
	roi := region.clamp_to_bounds(frame.width, frame.height)
	if roi.w < 8 || roi.h < 8 {
		return "", nil, errors.New("empty ocr roi")
	}
	// 裁出连续 ROI BGRA 像素缓冲（纯内存，不落盘）。
	roi_bgra := make([]byte, roi.w*roi.h*4)
	src_stride := frame.width * 4
	dst_stride := roi.w * 4
	for row := 0; row < roi.h; row++ {
		src_off := (roi.y+row)*src_stride + roi.x*4
		dst_off := row * dst_stride
		copy(roi_bgra[dst_off:dst_off+dst_stride], frame.bgra[src_off:src_off+dst_stride])
	}

	resp_ch := make(chan quick_login_ocr_resp, 1)
	req := quick_login_ocr_req{
		ctx:     ctx,
		bgra:    roi_bgra,
		width:   roi.w,
		height:  roi.h,
		timeout: 650 * time.Millisecond,
		resp_ch: resp_ch,
	}
	select {
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case <-o.stop_ch:
		return "", nil, errors.New("quick login ocr closed")
	case o.req_ch <- req:
	}

	select {
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case <-o.stop_ch:
		return "", nil, errors.New("quick login ocr closed")
	case resp := <-resp_ch:
		if resp.err != nil {
			return "", nil, resp.err
		}
		// 将 ROI 内相对词框偏移还原为登录器客户区物理坐标
		mapped := make([]quick_login_ocr_word, 0, len(resp.words))
		for _, w := range resp.words {
			mapped = append(mapped, quick_login_ocr_word{
				text: w.text,
				rect: quick_login_rect{
					x: roi.x + w.rect.x,
					y: roi.y + w.rect.y,
					w: w.rect.w,
					h: w.rect.h,
				},
			})
		}
		return resp.text, mapped, nil
	}
}

// recognize_bgra_words_with_winrt 调用 Windows.Media.Ocr 识别图像并提取全文与每个 IOcrWord 的 BoundingRect。
func recognize_bgra_words_with_winrt(ctx context.Context, stop_ch <-chan struct{}, engine, sb_factory *mayhemWinRTObject, bgra []byte, w, h int, timeout time.Duration) (string, []quick_login_ocr_word, error) {
	if engine == nil || sb_factory == nil || len(bgra) < w*h*4 || w <= 0 || h <= 0 {
		return "", nil, errors.New("invalid ocr bitmap input")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if timeout <= 0 {
		timeout = 650 * time.Millisecond
	}

	var sb *mayhemWinRTObject
	hr := sb_factory.call(7, mayhemBitmapFormatBgra8, uintptr(w), uintptr(h), mayhemBitmapAlphaIgnore, uintptr(unsafe.Pointer(&sb)))
	runtime.KeepAlive(&sb)
	if winrtFailed(hr) || sb == nil {
		return "", nil, errors.New("SoftwareBitmap.CreateWithAlpha failed")
	}
	can_close_bitmap := true
	defer func() {
		if can_close_bitmap {
			sb.closeClosable()
		}
		sb.release()
	}()

	if err := writeBGRAToSoftwareBitmap(sb, bgra, w, h); err != nil {
		return "", nil, err
	}

	var async_op *mayhemWinRTObject
	hr = engine.call(6, uintptr(unsafe.Pointer(sb)), uintptr(unsafe.Pointer(&async_op)))
	runtime.KeepAlive(&async_op)
	if winrtFailed(hr) || async_op == nil {
		return "", nil, errors.New("OcrEngine.RecognizeAsync failed")
	}
	defer async_op.release()

	async_info, ok := async_op.queryInterface(&iidIAsyncInfo)
	if !ok {
		can_close_bitmap = false
		return "", nil, errors.New("query IAsyncInfo failed")
	}
	can_close_async := true
	defer func() {
		if can_close_async {
			async_info.call(10)
		}
		async_info.release()
	}()

	cancel_async := func() {
		async_info.call(9)
		if !waitWinRTAsyncNotStarted(async_info, mayhemWinRTOCRCancelWait) {
			can_close_async = false
			can_close_bitmap = false
		}
	}

	var poll_timer *time.Timer
	defer func() {
		if poll_timer != nil {
			poll_timer.Stop()
		}
	}()

	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			cancel_async()
			return "", nil, err
		}
		select {
		case <-stop_ch:
			cancel_async()
			return "", nil, errors.New("ocr closed")
		default:
		}
		var status uint32
		hr_status := async_info.call(7, uintptr(unsafe.Pointer(&status)))
		runtime.KeepAlive(&status)
		if winrtFailed(hr_status) {
			can_close_async = false
			can_close_bitmap = false
			return "", nil, errors.New("IAsyncInfo.get_Status failed")
		}
		if status == mayhemAsyncStatusCompleted {
			break
		}
		if status != mayhemAsyncStatusStarted {
			return "", nil, errors.New("OcrEngine async failed or canceled")
		}
		if time.Now().After(deadline) {
			cancel_async()
			return "", nil, errors.New("OcrEngine async timeout")
		}
		if poll_timer == nil {
			poll_timer = time.NewTimer(mayhemWinRTOCRPollInterval)
		} else {
			poll_timer.Reset(mayhemWinRTOCRPollInterval)
		}
		select {
		case <-ctx.Done():
			cancel_async()
			return "", nil, ctx.Err()
		case <-stop_ch:
			cancel_async()
			return "", nil, errors.New("ocr closed")
		case <-poll_timer.C:
		}
	}

	var ocr_result *mayhemWinRTObject
	hr = async_op.call(8, uintptr(unsafe.Pointer(&ocr_result)))
	runtime.KeepAlive(&ocr_result)
	if winrtFailed(hr) || ocr_result == nil {
		return "", nil, errors.New("OcrEngine GetResults failed")
	}
	defer ocr_result.release()

	// 读取全文（IOcrResult::get_Text，slot 8）
	var text_hstr uintptr
	full_text := ""
	hr = ocr_result.call(8, uintptr(unsafe.Pointer(&text_hstr)))
	runtime.KeepAlive(&text_hstr)
	if winrtFailed(hr) {
		return "", nil, errors.New("OcrResult get_Text failed")
	}
	if text_hstr != 0 {
		full_text = strings.TrimSpace(winrtHStringToGo(text_hstr))
		winrtDeleteHString(text_hstr)
	}

	// 读取行与词框（IOcrResult::get_Lines slot 6 -> IVectorView::get_Size slot 7 / GetAt slot 6 -> IOcrLine::get_Words slot 6 -> IOcrWord::get_BoundingRect slot 6 / get_Text slot 7）
	words := extract_winrt_ocr_words(ocr_result)
	return full_text, words, nil
}

func extract_winrt_ocr_words(ocr_result *mayhemWinRTObject) []quick_login_ocr_word {
	if ocr_result == nil {
		return nil
	}
	var lines_vec *mayhemWinRTObject
	hr := ocr_result.call(6, uintptr(unsafe.Pointer(&lines_vec))) // IOcrResult::get_Lines
	runtime.KeepAlive(&lines_vec)
	if winrtFailed(hr) || lines_vec == nil {
		return nil
	}
	defer lines_vec.release()

	var line_count uint32
	hr = lines_vec.call(7, uintptr(unsafe.Pointer(&line_count))) // IVectorView<OcrLine>::get_Size
	runtime.KeepAlive(&line_count)
	if winrtFailed(hr) || line_count == 0 {
		return nil
	}
	if line_count > 256 {
		line_count = 256
	}

	out := make([]quick_login_ocr_word, 0, int(line_count)*4)
	for i := uint32(0); i < line_count; i++ {
		var line_obj *mayhemWinRTObject
		hr_line := lines_vec.call(6, uintptr(i), uintptr(unsafe.Pointer(&line_obj))) // GetAt
		runtime.KeepAlive(&line_obj)
		if winrtFailed(hr_line) || line_obj == nil {
			continue
		}
		extract_winrt_line_words(line_obj, &out)
		line_obj.release()
	}
	return out
}

func extract_winrt_line_words(line_obj *mayhemWinRTObject, out *[]quick_login_ocr_word) {
	var words_vec *mayhemWinRTObject
	hr := line_obj.call(6, uintptr(unsafe.Pointer(&words_vec))) // IOcrLine::get_Words
	runtime.KeepAlive(&words_vec)
	if winrtFailed(hr) || words_vec == nil {
		return
	}
	defer words_vec.release()

	var word_count uint32
	hr = words_vec.call(7, uintptr(unsafe.Pointer(&word_count))) // IVectorView<OcrWord>::get_Size
	runtime.KeepAlive(&word_count)
	if winrtFailed(hr) || word_count == 0 {
		return
	}
	if word_count > 256 {
		word_count = 256
	}

	for j := uint32(0); j < word_count; j++ {
		var word_obj *mayhemWinRTObject
		hr_word := words_vec.call(6, uintptr(j), uintptr(unsafe.Pointer(&word_obj))) // GetAt
		runtime.KeepAlive(&word_obj)
		if winrtFailed(hr_word) || word_obj == nil {
			continue
		}
		var raw_rect winrt_ocr_rect
		hr_rect := word_obj.call(6, uintptr(unsafe.Pointer(&raw_rect))) // IOcrWord::get_BoundingRect
		runtime.KeepAlive(&raw_rect)
		var word_hstr uintptr
		hr_text := word_obj.call(7, uintptr(unsafe.Pointer(&word_hstr))) // IOcrWord::get_Text
		runtime.KeepAlive(&word_hstr)
		word_obj.release()

		if !winrtFailed(hr_rect) && !winrtFailed(hr_text) && word_hstr != 0 {
			word_text := strings.TrimSpace(winrtHStringToGo(word_hstr))
			winrtDeleteHString(word_hstr)
			rect := quick_login_rect{
				x: int(math.Floor(float64(raw_rect.x))),
				y: int(math.Floor(float64(raw_rect.y))),
				w: int(math.Ceil(float64(raw_rect.width))),
				h: int(math.Ceil(float64(raw_rect.height))),
			}
			if word_text != "" && rect.valid() {
				*out = append(*out, quick_login_ocr_word{text: word_text, rect: rect})
			}
		} else if word_hstr != 0 {
			winrtDeleteHString(word_hstr)
		}
	}
}
