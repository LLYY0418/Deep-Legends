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

func (unsupportedSpellTimerCapturer) Close() {}

func withSpellTimerLowPriorityThread(fn func()) {
	fn()
}
