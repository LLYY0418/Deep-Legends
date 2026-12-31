package main

// pillCacheRetainedBytes 常数时间返回当前胶囊底板模板缓存保留的 BGRA 字节数。
// 调用方必须在持有 s.mu 之外调用，避免与渲染器内部锁 r.mu 发生嵌套等待。
func (r *spellTimerEquipmentRenderer) pillCacheRetainedBytes() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	retained := int64(r.pillCacheBytes)
	r.mu.Unlock()
	if retained < 0 {
		return 0
	}
	return retained
}

// spellTimerFramePixelBytes 返回单帧预乘 BGRA 像素缓冲的有效字节数（仅统计 Go 像素缓冲，不等同于进程内存）。
func spellTimerFramePixelBytes(frame *spellTimerOverlayFrame) int64 {
	if frame == nil || frame.Width <= 0 || frame.Height <= 0 || len(frame.BGRA) == 0 {
		return 0
	}
	return int64(len(frame.BGRA))
}

// mayhemPixelViewValidBytes 计算单次成功截图视图中有效矩形区域的 32bpp 像素字节数。
// 当视图为空、步幅不足或底层切片短于有效跨度时返回 0，避免把未裁剪大图缓冲或失败截图误算入峰值。
func mayhemPixelViewValidBytes(view MayhemPixelView) int64 {
	if view.Empty() {
		return 0
	}
	w := int64(view.Bounds.Dx())
	h := int64(view.Bounds.Dy())
	if w <= 0 || h <= 0 {
		return 0
	}
	rowBytes := w * 4
	stride := int64(view.Stride)
	if w > stride/4 || rowBytes > int64(len(view.Pix)) {
		return 0
	}
	if h-1 > (int64(len(view.Pix))-rowBytes)/stride {
		return 0
	}
	return w * h * 4
}

// recordEquipPillCachePeak 在 s.mu 外读取渲染器模板缓存字节后，将峰值折算进会话生命周期统计。
func (s *spellTimerSession) recordEquipPillCachePeak(retainedBytes int64) {
	if retainedBytes <= 0 {
		return
	}
	s.mu.Lock()
	if retainedBytes > s.equip.pillCachePeakBytes {
		s.equip.pillCachePeakBytes = retainedBytes
	}
	s.mu.Unlock()
}

// updateEquipSubmittedPixelsPeakLocked 汇总四块当前实际已提交并可见的装备浮层像素字节并刷新峰值（需持 s.mu）。
func (s *spellTimerSession) updateEquipSubmittedPixelsPeakLocked() {
	var activeBytes int64
	for i := 0; i < int(spellTimerEquipBlockCount); i++ {
		block := &s.equip.blocks[i]
		if block.visible && block.lastFrame != nil {
			activeBytes += spellTimerFramePixelBytes(block.lastFrame)
		}
	}
	if activeBytes > s.equip.submittedPixelsPeakBytes {
		s.equip.submittedPixelsPeakBytes = activeBytes
	}
}
