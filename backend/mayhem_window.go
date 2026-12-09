package main

import (
	"math"
	"strconv"
	"strings"
)

const (
	// MayhemWindowModeUnknown 表示无法确定游戏窗口模式（如客户端未连接、窗口最小化或非 Windows 平台）。
	MayhemWindowModeUnknown = "unknown"
	// MayhemWindowModeFullscreen 表示独占全屏模式（对应 LCU General.WindowMode = 0）。
	MayhemWindowModeFullscreen = "fullscreen"
	// MayhemWindowModeWindowed 表示窗口化模式（对应 LCU General.WindowMode = 1）。
	MayhemWindowModeWindowed = "windowed"
	// MayhemWindowModeBorderless 表示无边框全屏模式（对应 LCU General.WindowMode = 2）。
	MayhemWindowModeBorderless = "borderless"

	// MayhemWindowModeRawUnknown 表示未知的窗口模式原始枚举值。
	MayhemWindowModeRawUnknown = -1
	// MayhemWindowModeRawFullscreen 对应 LCU General.WindowMode 的独占全屏枚举值。
	MayhemWindowModeRawFullscreen = 0
	// MayhemWindowModeRawWindowed 对应 LCU General.WindowMode 的窗口化枚举值。
	MayhemWindowModeRawWindowed = 1
	// MayhemWindowModeRawBorderless 对应 LCU General.WindowMode 的无边框枚举值。
	MayhemWindowModeRawBorderless = 2

	// MayhemStandardDPI 是 Windows 100% 缩放基准 DPI。
	MayhemStandardDPI uint32 = 96

	// MayhemClientTargetAspect 与 MayhemClientAspectTolerance 定义客户端选人叠加所需的 16:9 ± 0.03 宽高比容差。
	MayhemClientTargetAspect    = 16.0 / 9.0
	MayhemClientAspectTolerance = 0.03
)

// Win32 窗口样式掩码常量（跨平台定义以便在所有平台对分类逻辑做单元测试）。
const (
	mayhemWinStyleCaption    uint32 = 0x00C00000 // WS_CAPTION = WS_BORDER | WS_DLGFRAME
	mayhemWinStyleThickFrame uint32 = 0x00040000 // WS_THICKFRAME
	mayhemWinExStyleTopmost  uint32 = 0x00000008 // WS_EX_TOPMOST
)

// MayhemWindowRect 表示窗口客户区的屏幕坐标矩形（单位由所在字段说明：DIP 或物理像素）。
// 多显示器环境下 X、Y 可为负数；W、H 均大于 0 视为有效矩形。
type MayhemWindowRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Valid 判断矩形宽高是否有效。
func (r MayhemWindowRect) Valid() bool {
	return r.W > 0 && r.H > 0
}

// AspectRatio 返回矩形宽高比；无效矩形返回 0。
func (r MayhemWindowRect) AspectRatio() float64 {
	if !r.Valid() {
		return 0
	}
	return float64(r.W) / float64(r.H)
}

// MayhemClientWindow 描述 LeagueClientUx（RCLIENT）窗口的只读探测结果，供 T13 选人叠加复用。
type MayhemClientWindow struct {
	Found        bool             `json:"found"`
	Visible      bool             `json:"visible"`
	Minimized    bool             `json:"minimized"`
	Foreground   bool             `json:"foreground"`
	DPI          uint32           `json:"dpi"`
	ScaleFactor  float64          `json:"scaleFactor"`
	ClientRect   MayhemWindowRect `json:"clientRect"`
	PhysicalRect MayhemWindowRect `json:"physicalRect"`
}

// MayhemGameWindow 描述英雄联盟对局窗口（League of Legends.exe）的只读探测结果，供 T11 识别器与 runtime-state 复用。
// 探测严格限制为只读 Win32 窗口 API 与 Toolhelp32 进程名枚举，严禁对游戏进程执行 OpenProcess、读内存或注入。
type MayhemGameWindow struct {
	Found               bool             `json:"found"`
	Visible             bool             `json:"visible"`
	Minimized           bool             `json:"minimized"`
	Foreground          bool             `json:"foreground"`
	DPI                 uint32           `json:"dpi"`
	ScaleFactor         float64          `json:"scaleFactor"`
	ClientRect          MayhemWindowRect `json:"clientRect"`
	PhysicalRect        MayhemWindowRect `json:"physicalRect"`
	WindowMode          string           `json:"windowMode"`
	WindowModeRaw       int              `json:"windowModeRaw"`
	ExclusiveFullscreen bool             `json:"exclusiveFullscreen"`
}

// 平台窗口探测入口变量，默认指向各平台原生实现（*_windows.go / *_other.go），便于跨平台单元测试注入。
var (
	probeLeagueClientWindowFn = nativeProbeLeagueClientWindow
	probeLeagueGameWindowFn   = nativeProbeLeagueGameWindow
)

// ProbeLeagueClientWindow 只读探测 LeagueClientUx（RCLIENT）客户区屏幕矩形（含 DIP 与物理像素）及前台状态。
// 非 Windows 平台桩始终返回 (MayhemClientWindow{}, false)。
func ProbeLeagueClientWindow() (MayhemClientWindow, bool) {
	return probeLeagueClientWindowFn()
}

// ProbeLeagueGameWindow 只读探测英雄联盟游戏窗口客户区屏幕矩形与窗口模式（独占全屏/无边框/窗口化）。
// 严禁对游戏进程调用 OpenProcess、读内存或注入；非 Windows 平台桩始终返回 (MayhemGameWindow{}, false)。
func ProbeLeagueGameWindow() (MayhemGameWindow, bool) {
	return probeLeagueGameWindowFn()
}

// MayhemWindowModeFromRaw 将 LCU General.WindowMode 原始枚举值（0/1/2）映射为接口约定字符串。
func MayhemWindowModeFromRaw(raw int) string {
	switch raw {
	case MayhemWindowModeRawFullscreen:
		return MayhemWindowModeFullscreen
	case MayhemWindowModeRawWindowed:
		return MayhemWindowModeWindowed
	case MayhemWindowModeRawBorderless:
		return MayhemWindowModeBorderless
	default:
		return MayhemWindowModeUnknown
	}
}

// MayhemWindowModeToRaw 将窗口模式字符串反向映射为 LCU 原始枚举值。
func MayhemWindowModeToRaw(mode string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case MayhemWindowModeFullscreen:
		return MayhemWindowModeRawFullscreen, true
	case MayhemWindowModeWindowed:
		return MayhemWindowModeRawWindowed, true
	case MayhemWindowModeBorderless:
		return MayhemWindowModeRawBorderless, true
	default:
		return MayhemWindowModeRawUnknown, false
	}
}

// ParseMayhemWindowModeRaw 解析字符串形式的 General.WindowMode（兼容行内注释或整数形式浮点如 "2.0"）。
func ParseMayhemWindowModeRaw(raw string) (int, bool) {
	text := raw
	if idx := strings.IndexAny(text, ";#"); idx >= 0 {
		text = text[:idx]
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return MayhemWindowModeRawUnknown, false
	}
	if n, err := strconv.Atoi(text); err == nil {
		if n >= MayhemWindowModeRawFullscreen && n <= MayhemWindowModeRawBorderless {
			return n, true
		}
		return MayhemWindowModeRawUnknown, false
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return MayhemWindowModeRawUnknown, false
	}
	n := int(f)
	if n >= MayhemWindowModeRawFullscreen && n <= MayhemWindowModeRawBorderless {
		return n, true
	}
	return MayhemWindowModeRawUnknown, false
}

// normalizeMayhemDPI 将非法或零值 DPI 规范为标准 96 DPI，并返回对应的缩放倍率。
func normalizeMayhemDPI(dpi uint32) (uint32, float64) {
	if dpi < 48 || dpi > 960 {
		dpi = MayhemStandardDPI
	}
	return dpi, float64(dpi) / float64(MayhemStandardDPI)
}

// ScaleMayhemRectToDIP 按窗口有效 DPI 将物理像素矩形换算为 DIP 矩形，同时返回缩放倍率。
// 保留多屏负坐标符号，使用四舍五入减少非整数缩放（如 125%/150%/175%）下的像素漂移。
func ScaleMayhemRectToDIP(phys MayhemWindowRect, dpi uint32) (MayhemWindowRect, float64) {
	_, scale := normalizeMayhemDPI(dpi)
	if !phys.Valid() {
		return MayhemWindowRect{}, scale
	}
	if scale == 1.0 {
		return phys, 1.0
	}
	return MayhemWindowRect{
		X: int(math.Round(float64(phys.X) / scale)),
		Y: int(math.Round(float64(phys.Y) / scale)),
		W: int(math.Round(float64(phys.W) / scale)),
		H: int(math.Round(float64(phys.H) / scale)),
	}, scale
}

// MayhemClientWindowAspectValid 判断客户端窗口宽高比是否落在 16:9 ± 0.03 区间内。
func MayhemClientWindowAspectValid(rect MayhemWindowRect) bool {
	if !rect.Valid() {
		return false
	}
	return math.Abs(rect.AspectRatio()-MayhemClientTargetAspect) <= MayhemClientAspectTolerance
}

// ClassifyMayhemGameWindowMode 根据只读 Win32 窗口几何、样式与 Shell D3D 独占全屏信号推算游戏窗口模式。
func ClassifyMayhemGameWindowMode(clientRect, monitorRect MayhemWindowRect, style, exStyle uint32, minimized, foreground, d3dExclusive bool) (mode string, raw int, exclusive bool) {
	if minimized || !clientRect.Valid() {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	// Windows Shell 报告当前前台应用运行在 D3D 独占全屏，且游戏窗口正是前台窗口。
	if d3dExclusive && foreground {
		return MayhemWindowModeFullscreen, MayhemWindowModeRawFullscreen, true
	}
	// 含标题栏或可调边框视为窗口化模式。
	if (style&mayhemWinStyleCaption) == mayhemWinStyleCaption || (style&mayhemWinStyleThickFrame) != 0 {
		return MayhemWindowModeWindowed, MayhemWindowModeRawWindowed, false
	}
	if !monitorRect.Valid() {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false
	}
	coversMonitor := mayhemAbsInt(clientRect.X-monitorRect.X) <= 2 &&
		mayhemAbsInt(clientRect.Y-monitorRect.Y) <= 2 &&
		mayhemAbsInt(clientRect.W-monitorRect.W) <= 2 &&
		mayhemAbsInt(clientRect.H-monitorRect.H) <= 2
	if coversMonitor {
		// 无边框且铺满整屏时，若具备 WS_EX_TOPMOST 则判为独占全屏，否则判为无边框全屏。
		if (exStyle & mayhemWinExStyleTopmost) != 0 {
			return MayhemWindowModeFullscreen, MayhemWindowModeRawFullscreen, true
		}
		return MayhemWindowModeBorderless, MayhemWindowModeRawBorderless, false
	}
	return MayhemWindowModeWindowed, MayhemWindowModeRawWindowed, false
}

func mayhemAbsInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
