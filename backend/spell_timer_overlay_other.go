//go:build !windows

package main

import "image"

// spellTimerOverlay 抽象敌方技能计时浮层窗口（原生 Win32 分层窗口或测试替身）。
type spellTimerOverlay interface {
	Show(clientOrigin image.Point, frame *spellTimerOverlayFrame)
	Hide()
	Close()
}

// spellTimerOverlayWithResult 为支持返回展示结果的可选浮层接口，用于统计成功与失败次数。
type spellTimerOverlayWithResult interface {
	ShowWithResult(clientOrigin image.Point, frame *spellTimerOverlayFrame) bool
}

type noopSpellTimerOverlay struct{}

func newNativeSpellTimerOverlay() spellTimerOverlay {
	return noopSpellTimerOverlay{}
}

func (noopSpellTimerOverlay) Show(image.Point, *spellTimerOverlayFrame) {}
func (noopSpellTimerOverlay) ShowWithResult(image.Point, *spellTimerOverlayFrame) bool {
	return true
}
func (noopSpellTimerOverlay) Move(image.Point) {}
func (noopSpellTimerOverlay) Hide()            {}
func (noopSpellTimerOverlay) Close()           {}

func newNativeSpellTimerTextRasterizer() spellTimerTextRasterizer {
	return spellTimerFakeRasterizer{}
}
