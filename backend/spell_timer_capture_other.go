//go:build !windows

package main

import "image"

// spellTimerWindowInfo 描述游戏窗口的只读状态与客户区物理矩形。
type spellTimerWindowInfo struct {
	Found      bool
	Foreground bool
	Minimized  bool
	PID        uint32
	HWND       uintptr
	ClientRect MayhemWindowRect
}

// spellTimerCapturer 抽象游戏窗口探测与客户区局部截图，便于跨平台注入假实现测试。
type spellTimerCapturer interface {
	ProbeWindow() (spellTimerWindowInfo, bool)
	CaptureClientRect(rect image.Rectangle) (view MayhemPixelView, clientRect MayhemWindowRect, ok bool)
	Close()
}

// spellTimerWindowCacheInvalidator 允许在窗口重绑时丢弃截图器缓存的旧句柄。
type spellTimerWindowCacheInvalidator interface {
	InvalidateWindowCache()
}

// spellTimerForegroundChecker 提供低开销只读前台窗口核对，用于 1Hz 窗口重绑与无信号自愈。
type spellTimerForegroundChecker interface {
	CheckForeground(boundHWND uintptr, boundPID uint32) (fgMatch bool, otherValid bool, other spellTimerWindowInfo)
}

type unsupportedSpellTimerCapturer struct{}

func newNativeSpellTimerCapturer() spellTimerCapturer {
	return unsupportedSpellTimerCapturer{}
}

func (unsupportedSpellTimerCapturer) ProbeWindow() (spellTimerWindowInfo, bool) {
	return spellTimerWindowInfo{}, false
}

func (unsupportedSpellTimerCapturer) CaptureClientRect(image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	return MayhemPixelView{}, MayhemWindowRect{}, false
}

func (unsupportedSpellTimerCapturer) InvalidateWindowCache() {}

func (unsupportedSpellTimerCapturer) CheckForeground(uintptr, uint32) (bool, bool, spellTimerWindowInfo) {
	return false, false, spellTimerWindowInfo{}
}

func (unsupportedSpellTimerCapturer) Close() {}

func withSpellTimerLowPriorityThread(fn func()) {
	fn()
}
