//go:build !windows

package main

// 非 Windows 平台的窗口探测桩：遵循 W3-contracts M5，一律返回 ok=false。

func nativeProbeLeagueClientWindow() (MayhemClientWindow, bool) {
	return MayhemClientWindow{}, false
}

func nativeProbeLeagueGameWindow() (MayhemGameWindow, bool) {
	return MayhemGameWindow{}, false
}
