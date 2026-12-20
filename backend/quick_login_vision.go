package main

import (
	"math"
	"sort"
	"strings"
)

// quick_login_rect 表示窗口客户区物理像素坐标下的矩形区域。
type quick_login_rect struct {
	x int
	y int
	w int
	h int
}

// valid 判断矩形宽高是否为正。
func (r quick_login_rect) valid() bool {
	return r.w > 0 && r.h > 0
}

// center 返回矩形中心点物理像素坐标。
func (r quick_login_rect) center() (int, int) {
	return r.x + r.w/2, r.y + r.h/2
}

// clamp_to_bounds 将矩形裁剪到 [0, width) x [0, height) 范围内。
func (r quick_login_rect) clamp_to_bounds(width, height int) quick_login_rect {
	if width <= 0 || height <= 0 {
		return quick_login_rect{}
	}
	x0 := r.x
	y0 := r.y
	x1 := r.x + r.w
	y1 := r.y + r.h
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > width {
		x1 = width
	}
	if y1 > height {
		y1 = height
	}
	if x1 <= x0 || y1 <= y0 {
		return quick_login_rect{}
	}
	return quick_login_rect{x: x0, y: y0, w: x1 - x0, h: y1 - y0}
}

// quick_login_norm_rect 表示相对于登录器客户区宽高的归一化区域（[0, 1]）。
type quick_login_norm_rect struct {
	x0 float64
	y0 float64
	x1 float64
	y1 float64
}

// to_client_rect 将归一化区域转换为客户区物理像素矩形。
func (n quick_login_norm_rect) to_client_rect(client_w, client_h int) quick_login_rect {
	if client_w <= 0 || client_h <= 0 {
		return quick_login_rect{}
	}
	x0 := int(math.Round(n.x0 * float64(client_w)))
	y0 := int(math.Round(n.y0 * float64(client_h)))
	x1 := int(math.Round(n.x1 * float64(client_w)))
	y1 := int(math.Round(n.y1 * float64(client_h)))
	return quick_login_rect{x: x0, y: y0, w: x1 - x0, h: y1 - y0}.clamp_to_bounds(client_w, client_h)
}

// norm_point_to_client 将归一化点位转换为客户区物理坐标。
func norm_point_to_client(client_w, client_h int, nx, ny float64) (int, int) {
	return int(math.Round(nx * float64(client_w))), int(math.Round(ny * float64(client_h)))
}

// TCLS 界面关键区域归一化常量（按实机 4 张 16:10 截图校准，仅作 OCR 辅助与 ROI 截取范围，
// 绝不在未确认页面类型时盲目点击）。
var (
	// 右侧登录侧栏区域（首页 / 账密页 / 快速登录页）
	tcls_roi_right_sidebar = quick_login_norm_rect{x0: 0.77, y0: 0.25, x1: 1.00, y1: 0.90}
	// 居中白色认证/图形验证码卡片检测区域（整卡与上半标题带双通道，兼容六图选一底部偏暗场景）
	tcls_roi_white_modal_full   = quick_login_norm_rect{x0: 0.37, y0: 0.28, x1: 0.63, y1: 0.78}
	tcls_roi_white_modal_header = quick_login_norm_rect{x0: 0.37, y0: 0.25, x1: 0.63, y1: 0.40}
	tcls_roi_white_modal_ocr    = quick_login_norm_rect{x0: 0.33, y0: 0.22, x1: 0.67, y1: 0.66}
	// 密码框与协议勾选框归一化矩形
	tcls_roi_account_box  = quick_login_norm_rect{x0: 0.815, y0: 0.400, x1: 0.955, y1: 0.440}
	tcls_roi_password_box = quick_login_norm_rect{x0: 0.815, y0: 0.480, x1: 0.972, y1: 0.520}
	tcls_roi_agree_box    = quick_login_norm_rect{x0: 0.812, y0: 0.584, x1: 0.832, y1: 0.606}
	// 大区页：底部/右侧区域（含当前大区名、确认选择、服务器列表）
	tcls_roi_server_page_ocr = quick_login_norm_rect{x0: 0.54, y0: 0.58, x1: 0.99, y1: 0.95}
	tcls_roi_server_name_ocr = quick_login_norm_rect{x0: 0.56, y0: 0.60, x1: 0.86, y1: 0.72}
	// 服务器列表全区域 OCR ROI
	tcls_roi_server_list_ocr = quick_login_norm_rect{x0: 0.04, y0: 0.10, x1: 0.96, y1: 0.92}
)

// quick_login_frame 表示纯内存的 32bpp top-down BGRA 客户区截图帧；严禁落盘或输出至日志。
type quick_login_frame struct {
	width          int
	height         int
	bgra           []byte
	capture_engine string
}

// valid 检查帧尺寸与像素缓冲区长度是否一致。
func (f quick_login_frame) valid() bool {
	return f.width > 0 && f.height > 0 && len(f.bgra) >= f.width*f.height*4
}

// quick_login_ocr_word 表示 WinRT OCR 识别出的单个词及其在客户区中的物理像素外框。
type quick_login_ocr_word struct {
	text string
	rect quick_login_rect
}

// quick_login_screen_kind 表示当前登录器画面的分类结果。
type quick_login_screen_kind string

const (
	screen_unknown       quick_login_screen_kind = "unknown"
	screen_home          quick_login_screen_kind = "home"
	screen_credentials   quick_login_screen_kind = "credentials"
	screen_pc_qq_quick   quick_login_screen_kind = "pc_qq_quick"
	screen_mobile_auth   quick_login_screen_kind = "mobile_auth"
	screen_captcha       quick_login_screen_kind = "captcha"
	screen_auth_error    quick_login_screen_kind = "auth_error"
	screen_server_select quick_login_screen_kind = "server_select"
	screen_server_list   quick_login_screen_kind = "server_list"
)

// quick_login_white_modal_metrics 记录居中白卡检测统计值（不涉及像素内容）。
type quick_login_white_modal_metrics struct {
	full_white_ratio   float64
	header_white_ratio float64
	detected           bool
}

// quick_login_pixel_luma 计算 BGRA 像素近似亮度（0..255）。
func quick_login_pixel_luma(b, g, r byte) int {
	return (int(r)*77 + int(g)*150 + int(b)*29) >> 8
}

// measure_white_pixel_ratio 计算指定客户区 ROI 内纯白高亮像素（R,G,B >= 230）的占比。
func measure_white_pixel_ratio(frame quick_login_frame, region quick_login_rect) float64 {
	if !frame.valid() {
		return 0
	}
	clamped := region.clamp_to_bounds(frame.width, frame.height)
	if !clamped.valid() {
		return 0
	}
	step_x := 2
	step_y := 2
	if clamped.w < 40 {
		step_x = 1
	}
	if clamped.h < 40 {
		step_y = 1
	}
	stride := frame.width * 4
	total := 0
	white := 0
	for y := clamped.y; y < clamped.y+clamped.h; y += step_y {
		row_off := y * stride
		for x := clamped.x; x < clamped.x+clamped.w; x += step_x {
			off := row_off + x*4
			b := frame.bgra[off]
			g := frame.bgra[off+1]
			r := frame.bgra[off+2]
			total++
			if r >= 230 && g >= 230 && b >= 230 {
				white++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(white) / float64(total)
}

// detect_white_modal 检测登录器中央是否弹出纯白验证浮层（手机 QQ 一键认证 / 图形验证码 / 滑块验证码）。
func detect_white_modal(frame quick_login_frame) quick_login_white_modal_metrics {
	if !frame.valid() {
		return quick_login_white_modal_metrics{}
	}
	full_ratio := measure_white_pixel_ratio(frame, tcls_roi_white_modal_full.to_client_rect(frame.width, frame.height))
	header_ratio := measure_white_pixel_ratio(frame, tcls_roi_white_modal_header.to_client_rect(frame.width, frame.height))
	return quick_login_white_modal_metrics{
		full_white_ratio:   full_ratio,
		header_white_ratio: header_ratio,
		detected:           full_ratio >= 0.42 || header_ratio >= 0.62,
	}
}

// is_frame_all_black 检测截屏帧是否整体纯黑（用于 BitBlt 失败时触发 PrintWindow 回退）。
func is_frame_all_black(frame quick_login_frame) bool {
	if !frame.valid() {
		return true
	}
	stride := frame.width * 4
	step_x := frame.width / 32
	if step_x < 1 {
		step_x = 1
	}
	step_y := frame.height / 32
	if step_y < 1 {
		step_y = 1
	}
	for y := 0; y < frame.height; y += step_y {
		row_off := y * stride
		for x := 0; x < frame.width; x += step_x {
			off := row_off + x*4
			if frame.bgra[off] > 4 || frame.bgra[off+1] > 4 || frame.bgra[off+2] > 4 {
				return false
			}
		}
	}
	return true
}

// quick_login_box_ink 记录密码框内部区域的亮像素统计，用于验证密码输入是否生效（掩码圆点）。
type quick_login_box_ink struct {
	valid          bool
	total_pixels   int
	bright_pixels  int
	bg_median_luma int
}

// measure_password_box_ink 采样密码框内缩 ROI（避开金色边框，重点采样左侧 70% 掩码点区域）的亮像素数量。
func measure_password_box_ink(frame quick_login_frame, box quick_login_rect) quick_login_box_ink {
	if !frame.valid() || !box.valid() {
		return quick_login_box_ink{}
	}
	clamped := box.clamp_to_bounds(frame.width, frame.height)
	if clamped.w < 16 || clamped.h < 8 {
		return quick_login_box_ink{}
	}
	inset_x := clamped.w / 14
	if inset_x < 4 {
		inset_x = 4
	}
	inset_y := clamped.h / 5
	if inset_y < 3 {
		inset_y = 3
	}
	inner_w := int(float64(clamped.w-inset_x*2) * 0.72)
	inner_h := clamped.h - inset_y*2
	if inner_w < 8 || inner_h < 4 {
		return quick_login_box_ink{}
	}
	inner := quick_login_rect{
		x: clamped.x + inset_x,
		y: clamped.y + inset_y,
		w: inner_w,
		h: inner_h,
	}.clamp_to_bounds(frame.width, frame.height)
	if !inner.valid() {
		return quick_login_box_ink{}
	}

	stride := frame.width * 4
	var hist [256]int
	total := 0
	for y := inner.y; y < inner.y+inner.h; y++ {
		row_off := y * stride
		for x := inner.x; x < inner.x+inner.w; x++ {
			off := row_off + x*4
			luma := quick_login_pixel_luma(frame.bgra[off], frame.bgra[off+1], frame.bgra[off+2])
			hist[luma]++
			total++
		}
	}
	if total == 0 {
		return quick_login_box_ink{}
	}
	// 计算中位背景亮度（暗色输入框正常在 10..45 之间）
	half := total / 2
	acc := 0
	median := 0
	for v := 0; v < 256; v++ {
		acc += hist[v]
		if acc >= half {
			median = v
			break
		}
	}
	threshold := median + 55
	if threshold < 105 {
		threshold = 105
	}
	if threshold > 220 {
		threshold = 220
	}
	bright := 0
	for v := threshold; v < 256; v++ {
		bright += hist[v]
	}
	return quick_login_box_ink{
		valid:          true,
		total_pixels:   total,
		bright_pixels:  bright,
		bg_median_luma: median,
	}
}

// verify_password_box_non_empty 对比填密码前后的密码框内部亮像素（掩码点）增量，
// 判定用户态 SendInput 是否真实写入；若被安全控件拦截导致框内无变化则返回 false。
func verify_password_box_non_empty(before, after quick_login_box_ink) bool {
	if !after.valid || after.total_pixels <= 0 {
		return false
	}
	delta := after.bright_pixels - before.bright_pixels
	if after.bright_pixels < 10 {
		return false
	}
	if before.valid {
		delta_ratio := float64(delta) / float64(after.total_pixels)
		return delta >= 8 || delta_ratio >= 0.008
	}
	return after.bright_pixels >= 16
}

// quick_login_box_blobs 记录输入框内部连通域分析结果（已过滤闪烁竖线光标与单点噪点）。
type quick_login_box_blobs struct {
	valid                   bool
	dot_count               int
	dots_reliable           bool
	non_caret_bright_pixels int
	total_pixels            int
}

// analyze_input_box_blobs 对输入框内部亮像素做 4-邻域连通域分析：
//  1. 闪烁竖线光标宽度阈值按控件高度动态缩放（bw <= max(2, inner.h/10) 且 bh >= max(8, inner.h*35/100)），
//     过滤后不计入圆点也不计入非光标亮像素，避免空框内闪烁光标误判为非空；
//  2. 若最右圆点贴近采样区右边界（可能被长密码横向滚动或右边界裁切），标记 dots_reliable=false；
//  3. 若出现粘连大块（无法准确拆点），标记 dots_reliable=false 但保留 non_caret_bright_pixels 供非空判定。
func analyze_input_box_blobs(frame quick_login_frame, box quick_login_rect) quick_login_box_blobs {
	if !frame.valid() || !box.valid() {
		return quick_login_box_blobs{}
	}
	clamped := box.clamp_to_bounds(frame.width, frame.height)
	if clamped.w < 16 || clamped.h < 8 {
		return quick_login_box_blobs{}
	}
	inset_x := clamped.w / 14
	if inset_x < 4 {
		inset_x = 4
	}
	inset_y := clamped.h / 5
	if inset_y < 3 {
		inset_y = 3
	}
	// 覆盖左侧 85% 区域以容纳较长密码圆点列，同时避开右侧显隐眼睛图标。
	inner_w := int(float64(clamped.w-inset_x*2) * 0.85)
	inner_h := clamped.h - inset_y*2
	if inner_w < 8 || inner_h < 4 {
		return quick_login_box_blobs{}
	}
	inner := quick_login_rect{
		x: clamped.x + inset_x,
		y: clamped.y + inset_y,
		w: inner_w,
		h: inner_h,
	}.clamp_to_bounds(frame.width, frame.height)
	if !inner.valid() {
		return quick_login_box_blobs{}
	}

	stride := frame.width * 4
	var hist [256]int
	total := inner.w * inner.h
	luma_buf := make([]byte, total)
	for ry := 0; ry < inner.h; ry++ {
		row_off := (inner.y + ry) * stride
		dst_off := ry * inner.w
		for rx := 0; rx < inner.w; rx++ {
			off := row_off + (inner.x+rx)*4
			lv := byte(quick_login_pixel_luma(frame.bgra[off], frame.bgra[off+1], frame.bgra[off+2]))
			luma_buf[dst_off+rx] = lv
			hist[lv]++
		}
	}
	half := total / 2
	acc := 0
	median := 0
	for v := 0; v < 256; v++ {
		acc += hist[v]
		if acc >= half {
			median = v
			break
		}
	}
	threshold := median + 55
	if threshold < 105 {
		threshold = 105
	}
	if threshold > 220 {
		threshold = 220
	}

	// 光标宽度与高度阈值随输入框高度缩放，兼容高 DPI 下 3-4px 宽闪烁光标。
	caret_max_w := max_int(2, inner.h/10)
	caret_min_h := max_int(8, inner.h*35/100)
	if caret_min_h > inner.h {
		caret_min_h = inner.h
	}
	right_edge_margin := max_int(6, inner.h/4)

	visited := make([]bool, total)
	queue := make([]int, 0, 64)
	type dot_blob struct {
		cy    float64
		max_x int
	}
	dots := make([]dot_blob, 0, 32)
	non_caret_bright := 0
	has_oversized_blob := false

	for ry := 0; ry < inner.h; ry++ {
		for rx := 0; rx < inner.w; rx++ {
			idx := ry*inner.w + rx
			if visited[idx] || int(luma_buf[idx]) < threshold {
				continue
			}
			visited[idx] = true
			queue = queue[:0]
			queue = append(queue, idx)
			min_x, max_x := rx, rx
			min_y, max_y := ry, ry
			area := 0
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				cx := cur % inner.w
				cy := cur / inner.w
				area++
				if cx < min_x {
					min_x = cx
				}
				if cx > max_x {
					max_x = cx
				}
				if cy < min_y {
					min_y = cy
				}
				if cy > max_y {
					max_y = cy
				}
				if cx > 0 {
					n := cur - 1
					if !visited[n] && int(luma_buf[n]) >= threshold {
						visited[n] = true
						queue = append(queue, n)
					}
				}
				if cx+1 < inner.w {
					n := cur + 1
					if !visited[n] && int(luma_buf[n]) >= threshold {
						visited[n] = true
						queue = append(queue, n)
					}
				}
				if cy > 0 {
					n := cur - inner.w
					if !visited[n] && int(luma_buf[n]) >= threshold {
						visited[n] = true
						queue = append(queue, n)
					}
				}
				if cy+1 < inner.h {
					n := cur + inner.w
					if !visited[n] && int(luma_buf[n]) >= threshold {
						visited[n] = true
						queue = append(queue, n)
					}
				}
			}

			bw := max_x - min_x + 1
			bh := max_y - min_y + 1
			// 忽略孤立噪点
			if area < 3 {
				continue
			}
			// 忽略闪烁竖线光标（按输入框高度缩放宽度阈值，绝不计入非空像素）
			if bw <= caret_max_w && bh >= caret_min_h {
				continue
			}
			non_caret_bright += area
			// 出现粘连或超大亮块（如文字或圆点融合），标记圆点计数不可靠但保留非空像素数
			if bw > 18 || bh > 18 || area > 220 {
				has_oversized_blob = true
				continue
			}
			if bw >= 2 && bh >= 2 && max_int(bw, bh) <= min_int(bw, bh)*3 {
				dots = append(dots, dot_blob{
					cy:    float64(min_y+max_y) / 2.0,
					max_x: max_x,
				})
			}
		}
	}

	res := quick_login_box_blobs{
		valid:                   true,
		non_caret_bright_pixels: non_caret_bright,
		total_pixels:            total,
	}
	if has_oversized_blob || len(dots) == 0 {
		return res
	}
	// 检查圆点纵向中心是否大致处于同一水平基线（排除杂散伪影）
	cys := make([]float64, len(dots))
	rightmost_x := 0
	for i, d := range dots {
		cys[i] = d.cy
		if d.max_x > rightmost_x {
			rightmost_x = d.max_x
		}
	}
	sort.Float64s(cys)
	med_cy := cys[len(cys)/2]
	aligned := 0
	for _, d := range dots {
		if math.Abs(d.cy-med_cy) <= 5.0 {
			aligned++
		}
	}
	if aligned == 0 {
		return res
	}
	// 末尾圆点贴近识别区右边界时可能存在截断或横向滚动，标记为不可靠（交由非空判定）
	if inner.w-1-rightmost_x <= right_edge_margin {
		return res
	}
	res.dot_count = aligned
	res.dots_reliable = true
	return res
}

// count_password_dots 对密码框内亮像素做 4-邻域连通域分析，尽量数清掩码圆点数量。
func count_password_dots(frame quick_login_frame, box quick_login_rect) (int, bool) {
	blobs := analyze_input_box_blobs(frame, box)
	if !blobs.valid || !blobs.dots_reliable {
		return 0, false
	}
	return blobs.dot_count, true
}

// is_input_box_visually_empty 判断输入框是否视觉为空（过滤闪烁光标与低对比度占位提示后无有效内容）。
// 返回 (是否为空, 采样是否有效)。
func is_input_box_visually_empty(frame quick_login_frame, box quick_login_rect) (bool, bool) {
	blobs := analyze_input_box_blobs(frame, box)
	if !blobs.valid {
		return false, false
	}
	if blobs.dot_count > 0 || blobs.non_caret_bright_pixels >= 10 {
		return false, true
	}
	return true, true
}

// is_input_placeholder_ocr 判断 OCR 文本是否仅为输入框占位提示文字（不得算作已输入内容）。
func is_input_placeholder_ocr(ocr_text string) bool {
	if strings.TrimSpace(ocr_text) == "" {
		return true
	}
	return ocr_text_contains_any(ocr_text, "请输入", "qq帐号", "qq账号", "qq号码", "qq密码", "支持qq", "手机号", "邮箱")
}

// account_ocr_matches 仅在内存中比对账号框 OCR 文本与已保存账号字节是否完全一致（绝不写入日志）。
func account_ocr_matches(ocr_text string, account_bytes []byte) bool {
	if len(account_bytes) == 0 {
		return false
	}
	// 去除 OCR 文本中的空白与常见分隔符，仅保留有效字符做精确比对
	var cleaned strings.Builder
	cleaned.Grow(len(ocr_text))
	for _, r := range ocr_text {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		cleaned.WriteRune(r)
	}
	got := cleaned.String()
	if got == "" {
		return false
	}
	if len(got) != len(account_bytes) {
		return false
	}
	for i := 0; i < len(account_bytes); i++ {
		a := got[i]
		b := account_bytes[i]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// upscale_and_binarize_roi 对大区名等艺术字区域做 2 倍双线性放大与自适应二值化（白底黑字），提高 WinRT OCR 命中率。
func upscale_and_binarize_roi(frame quick_login_frame, region quick_login_rect) (quick_login_frame, quick_login_rect) {
	if !frame.valid() || !region.valid() {
		return quick_login_frame{}, quick_login_rect{}
	}
	roi := region.clamp_to_bounds(frame.width, frame.height)
	if roi.w < 8 || roi.h < 8 {
		return quick_login_frame{}, quick_login_rect{}
	}
	src_stride := frame.width * 4
	var hist [256]int
	luma := make([]int, roi.w*roi.h)
	for y := 0; y < roi.h; y++ {
		row_off := (roi.y + y) * src_stride
		for x := 0; x < roi.w; x++ {
			off := row_off + (roi.x+x)*4
			lv := quick_login_pixel_luma(frame.bgra[off], frame.bgra[off+1], frame.bgra[off+2])
			luma[y*roi.w+x] = lv
			hist[lv]++
		}
	}
	total := roi.w * roi.h
	acc := 0
	median := 0
	for v := 0; v < 256; v++ {
		acc += hist[v]
		if acc >= total/2 {
			median = v
			break
		}
	}
	threshold := median + 45
	if threshold < 120 {
		threshold = 120
	}
	if threshold > 215 {
		threshold = 215
	}

	out_w := roi.w * 2
	out_h := roi.h * 2
	out_bgra := make([]byte, out_w*out_h*4)
	for oy := 0; oy < out_h; oy++ {
		sy := float64(oy) * 0.5
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= roi.h {
			y1 = roi.h - 1
		}
		fy := sy - float64(y0)
		for ox := 0; ox < out_w; ox++ {
			sx := float64(ox) * 0.5
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= roi.w {
				x1 = roi.w - 1
			}
			fx := sx - float64(x0)

			v00 := float64(luma[y0*roi.w+x0])
			v10 := float64(luma[y0*roi.w+x1])
			v01 := float64(luma[y1*roi.w+x0])
			v11 := float64(luma[y1*roi.w+x1])
			val := (v00*(1-fx)+v10*fx)*(1-fy) + (v01*(1-fx)+v11*fx)*fy

			// 亮色艺术字转黑色前景，暗色背景转纯白背景，便于 WinRT OCR 识别
			var c byte = 255
			if int(math.Round(val)) >= threshold {
				c = 0
			}
			off := (oy*out_w + ox) * 4
			out_bgra[off] = c
			out_bgra[off+1] = c
			out_bgra[off+2] = c
			out_bgra[off+3] = 255
		}
	}
	return quick_login_frame{
		width:          out_w,
		height:         out_h,
		bgra:           out_bgra,
		capture_engine: frame.capture_engine,
	}, quick_login_rect{x: 0, y: 0, w: out_w, h: out_h}
}

// detect_checkbox_checked 检测协议复选框内部是否已出现亮色勾选标记。
func detect_checkbox_checked(frame quick_login_frame, box quick_login_rect) bool {
	if !frame.valid() || !box.valid() {
		return true // 无法判定时不盲点，避免反向取消勾选
	}
	clamped := box.clamp_to_bounds(frame.width, frame.height)
	if clamped.w < 6 || clamped.h < 6 {
		return true
	}
	inset_x := clamped.w / 5
	inset_y := clamped.h / 5
	if inset_x < 1 {
		inset_x = 1
	}
	if inset_y < 1 {
		inset_y = 1
	}
	inner := quick_login_rect{
		x: clamped.x + inset_x,
		y: clamped.y + inset_y,
		w: clamped.w - inset_x*2,
		h: clamped.h - inset_y*2,
	}
	if !inner.valid() {
		return true
	}
	stride := frame.width * 4
	total := 0
	bright := 0
	for y := inner.y; y < inner.y+inner.h; y++ {
		row_off := y * stride
		for x := inner.x; x < inner.x+inner.w; x++ {
			off := row_off + x*4
			if quick_login_pixel_luma(frame.bgra[off], frame.bgra[off+1], frame.bgra[off+2]) >= 125 {
				bright++
			}
			total++
		}
	}
	if total == 0 {
		return true
	}
	return float64(bright)/float64(total) >= 0.08
}

// ocr_text_contains_any 检查规范化后的 OCR 文本是否包含任意关键词。
func ocr_text_contains_any(raw_text string, keywords ...string) bool {
	norm := normalize_quick_login_ocr_text(raw_text)
	if norm == "" {
		return false
	}
	for _, kw := range keywords {
		cand := normalize_quick_login_ocr_text(kw)
		if cand != "" && strings.Contains(norm, cand) {
			return true
		}
	}
	return false
}

// classify_white_modal_ocr 根据白卡区域 OCR 文本区分手机 QQ 一键认证、图形验证码与登录错误。
func classify_white_modal_ocr(modal_text string) quick_login_screen_kind {
	if ocr_text_contains_any(modal_text, "手机qq", "一键认证", "手机qq确认", "请确保手q", "手q在线", "确认登录") {
		return screen_mobile_auth
	}
	if ocr_text_contains_any(modal_text, "安全验证", "验证码", "滑块", "滑动", "拼图", "请选出", "请点击", "点击图片", "图形验证", "人机验证") {
		return screen_captcha
	}
	// 白卡存在但未命中手 Q 认证关键词时，一律按图形/安全验证暂停等待用户处理，严禁自动点击。
	return screen_captcha
}

// classify_auth_error_ocr 检测登录器是否提示账号/密码错误或风控登录失败（命中即停，防止重复试错锁号）。
func classify_auth_error_ocr(text string) bool {
	return ocr_text_contains_any(text, "密码错误", "密码不正确", "帐号或密码", "账号或密码", "登录失败", "帐号异常", "账号异常", "帐号已冻结", "账号已冻结", "密码已过期")
}

// classify_sidebar_ocr 根据右侧边栏 OCR 文本识别首页 / 账密页 / 快速登录页 / 错误态。
func classify_sidebar_ocr(text string) quick_login_screen_kind {
	if classify_auth_error_ocr(text) {
		return screen_auth_error
	}
	if ocr_text_contains_any(text, "切换至帐号密码", "切换至账号密码", "帐号密码登录", "账号密码登录") {
		return screen_pc_qq_quick
	}
	if ocr_text_contains_any(text, "qq密码", "qq帐号", "qq账号", "记住账号", "记住帐号", "进入游戏", "切换至快速登录") {
		return screen_credentials
	}
	if ocr_text_contains_any(text, "qq登录") && ocr_text_contains_any(text, "微信登录") {
		return screen_home
	}
	if ocr_text_contains_any(text, "qq登录") && !ocr_text_contains_any(text, "进入游戏") {
		return screen_home
	}
	return screen_unknown
}

// find_ocr_phrase_rect 在 OCR 词框列表中按同一水平行拼接相邻词，查找任意目标短语的联合外框。
// 解决 Windows.Media.Ocr 对中文常拆分为单字/双字词（如 "黑"+"色"+"玫"+"瑰"）导致单词匹配失败的问题。
func find_ocr_phrase_rect(words []quick_login_ocr_word, targets ...string) (quick_login_rect, bool) {
	if len(words) == 0 || len(targets) == 0 {
		return quick_login_rect{}, false
	}
	norm_targets := make([]string, 0, len(targets))
	for _, t := range targets {
		if nt := normalize_quick_login_ocr_text(t); nt != "" {
			norm_targets = append(norm_targets, nt)
		}
	}
	if len(norm_targets) == 0 {
		return quick_login_rect{}, false
	}

	// 按行聚类（纵向中心接近视为同一行），行内按 X 从左到右排序。
	type word_item struct {
		norm string
		rect quick_login_rect
		cy   float64
	}
	items := make([]word_item, 0, len(words))
	for _, w := range words {
		nt := normalize_quick_login_ocr_text(w.text)
		if nt == "" || !w.rect.valid() {
			continue
		}
		items = append(items, word_item{
			norm: nt,
			rect: w.rect,
			cy:   float64(w.rect.y) + float64(w.rect.h)/2.0,
		})
	}
	if len(items) == 0 {
		return quick_login_rect{}, false
	}
	sort.Slice(items, func(i, j int) bool {
		if math.Abs(items[i].cy-items[j].cy) <= float64(max_int(items[i].rect.h, items[j].rect.h))*0.65 {
			return items[i].rect.x < items[j].rect.x
		}
		return items[i].cy < items[j].cy
	})

	lines := make([][]word_item, 0, 8)
	for _, it := range items {
		placed := false
		for li := range lines {
			ref := lines[li][0]
			tol := float64(max_int(ref.rect.h, it.rect.h)) * 0.75
			if tol < 8 {
				tol = 8
			}
			if math.Abs(it.cy-ref.cy) <= tol {
				lines[li] = append(lines[li], it)
				placed = true
				break
			}
		}
		if !placed {
			lines = append(lines, []word_item{it})
		}
	}
	for li := range lines {
		sort.Slice(lines[li], func(i, j int) bool {
			return lines[li][i].rect.x < lines[li][j].rect.x
		})
	}

	// 依次按目标优先级尝试匹配：优先完全相等（最紧外框），再退回最短包含跨度，
	// 防止把同行相邻按钮（如「电信」「网通」）拼成联合外框导致点击落在两个按钮中间。
	for _, target := range norm_targets {
		var best_contains_rect quick_login_rect
		best_contains_len := 0
		for _, line := range lines {
			for start := 0; start < len(line); start++ {
				var joined strings.Builder
				union := line[start].rect
				for end := start; end < len(line); end++ {
					if end > start {
						prev := line[end-1].rect
						curr := line[end].rect
						max_gap := max_int(prev.h, curr.h) * 2
						if max_gap < 24 {
							max_gap = 24
						}
						if curr.x-(prev.x+prev.w) > max_gap {
							break
						}
						union = union_quick_login_rect(union, curr)
					}
					joined.WriteString(line[end].norm)
					s := joined.String()
					if s == target {
						return union, true
					}
					if strings.Contains(s, target) {
						if best_contains_len == 0 || len(s) < best_contains_len {
							best_contains_len = len(s)
							best_contains_rect = union
						}
						break
					}
					if len(s) > len(target)+12 {
						break
					}
				}
			}
		}
		if best_contains_len > 0 {
			return best_contains_rect, true
		}
	}
	return quick_login_rect{}, false
}

// find_ocr_account_rect 仅在内存中将 OCR 词框与明文账号字节切片做匹配，绝不将账号转出日志。
func find_ocr_account_rect(words []quick_login_ocr_word, account_bytes []byte) (quick_login_rect, bool) {
	if len(words) == 0 || len(account_bytes) < 5 {
		return quick_login_rect{}, false
	}
	target := string(account_bytes)
	return find_ocr_phrase_rect(words, target)
}

func union_quick_login_rect(a, b quick_login_rect) quick_login_rect {
	x0 := min_int(a.x, b.x)
	y0 := min_int(a.y, b.y)
	x1 := max_int(a.x+a.w, b.x+b.w)
	y1 := max_int(a.y+a.h, b.y+b.h)
	return quick_login_rect{x: x0, y: y0, w: x1 - x0, h: y1 - y0}
}

func min_int(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max_int(a, b int) int {
	if a > b {
		return a
	}
	return b
}
