package main

import (
	"math"
	"strconv"
	"strings"
	"sync"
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

	// mayhemLocateWindowMaxSteps 限制 Z 序顶层窗口遍历上限，避免真实 Windows 桌面 300–800+ 顶层窗口被提前截断，同时防死循环。
	mayhemLocateWindowMaxSteps = 4096

	// 前台窗口归属分类（R331 T14）：用于精确区分客户端自身进程、本软件不可激活叠加窗、切换瞬间空句柄与其他窗口。
	MayhemForegroundOwnerClient  = "client"
	MayhemForegroundOwnerOverlay = "overlay"
	MayhemForegroundOwnerNone    = "none"
	MayhemForegroundOwnerOther   = "other"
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
// ClientRect 始终保持屏幕物理像素坐标；T13 组装 SSE clientRect 时必须严格只透传 ClientRect（物理像素），
// 交由 Electron screen.screenToDipRect(null, ...) 按系统真实多屏拓扑换算。
// ClientRectDip 仅以所在单显示器物理原点 MonitorRect.(X,Y) 与有效 DPI 估算 DIP（在左/上异 DPI 副屏或主屏非 100% 拓扑下，
// 原点并非系统虚拟桌面真实 DIP 原点，仅供单屏/同原点参考，不得直接作为跨屏叠加窗定位坐标）。
type MayhemClientWindow struct {
	Found           bool             `json:"found"`
	Visible         bool             `json:"visible"`
	Minimized       bool             `json:"minimized"`
	Foreground      bool             `json:"foreground"`
	ForegroundOwner string           `json:"foregroundOwner,omitempty"`
	DPI             uint32           `json:"dpi"`
	ScaleFactor     float64          `json:"scaleFactor"`
	ClientRect      MayhemWindowRect `json:"clientRect"`
	ClientRectDip   MayhemWindowRect `json:"clientRectDip"`
	MonitorRect     MayhemWindowRect `json:"monitorRect"`
}

// MayhemGameWindow 描述英雄联盟对局窗口（League of Legends.exe）的只读探测结果，供 T11 识别器与 runtime-state 复用。
// ClientRect 始终保持屏幕物理像素坐标（供 T11 BitBlt 截屏与 T13 SSE gameRect，交由 Electron screenToDipRect 换算）；
// ClientRectDip 仅以所在单显示器物理原点 MonitorRect.(X,Y) 与有效 DPI 估算，左/上异 DPI 副屏或主屏非 100% 下原点并非真实虚拟桌面 DIP 原点。
// QUNSKnown 表示 SHQueryUserNotificationState 是否返回了明确结果；ExclusiveHeuristic 表示 ExclusiveFullscreen 仅在 SHQUNS 不可用时由 WS_EX_TOPMOST 启发式得出。
// 探测严格限制为只读 Win32 窗口 API 与 Toolhelp32 进程名枚举，严禁对游戏进程执行 OpenProcess、读内存或注入。
type MayhemGameWindow struct {
	Found               bool             `json:"found"`
	Visible             bool             `json:"visible"`
	Minimized           bool             `json:"minimized"`
	Foreground          bool             `json:"foreground"`
	DPI                 uint32           `json:"dpi"`
	ScaleFactor         float64          `json:"scaleFactor"`
	ClientRect          MayhemWindowRect `json:"clientRect"`
	ClientRectDip       MayhemWindowRect `json:"clientRectDip"`
	MonitorRect         MayhemWindowRect `json:"monitorRect"`
	WindowMode          string           `json:"windowMode"`
	WindowModeRaw       int              `json:"windowModeRaw"`
	ExclusiveFullscreen bool             `json:"exclusiveFullscreen"`
	QUNSKnown           bool             `json:"qunsKnown,omitempty"`
	ExclusiveHeuristic  bool             `json:"exclusiveHeuristic,omitempty"`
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

// ScaleMayhemRectToDIPOnMonitor 以窗口所在单显示器的物理像素原点 monitorRect.(X,Y) 与该显示器有效 DPI 为基准，
// 仅对窗口相对所在显示器的偏移与宽高做缩放估算，同时返回该显示器的缩放倍率。
// 局限说明（R1-T9-3）：该局部估算仅在「主屏 100% 位于 (0,0) 且副屏紧邻正右/正下方」时与系统全局虚拟桌面 DIP 原点重合；
// 在左/上异 DPI 副屏（例如左副屏 150% 物理起点 -2880、系统真实 DIP 起点 -1920）或主屏非 100% 拓扑下，
// 返回的 X/Y 仍锚定物理原点而非真实虚拟桌面 DIP 原点。
// 当 monitorRect 无效时退化为以 (0, 0) 为原点换算；T13 集成向 SSE 透传 clientRect/gameRect 时，
// 必须严格只传物理像素 ClientRect，交由 Electron screen.screenToDipRect(null, ...) 按系统拓扑换算。
func ScaleMayhemRectToDIPOnMonitor(phys, monitorRect MayhemWindowRect, monitorDPI uint32) (MayhemWindowRect, float64) {
	_, scale := normalizeMayhemDPI(monitorDPI)
	if !phys.Valid() {
		return MayhemWindowRect{}, scale
	}
	if scale == 1.0 {
		return phys, 1.0
	}
	originX, originY := 0, 0
	if monitorRect.Valid() {
		originX, originY = monitorRect.X, monitorRect.Y
	}
	return MayhemWindowRect{
		X: originX + int(math.Round(float64(phys.X-originX)/scale)),
		Y: originY + int(math.Round(float64(phys.Y-originY)/scale)),
		W: int(math.Round(float64(phys.W) / scale)),
		H: int(math.Round(float64(phys.H) / scale)),
	}, scale
}

// ScaleMayhemRectToDIP 按窗口有效 DPI 以 (0, 0) 为原点将物理像素矩形换算为 DIP 矩形（单屏/主屏快捷入口）。
// 保留多屏负坐标符号，使用四舍五入减少非整数缩放（如 125%/150%/175%）下的像素漂移；
// 异 DPI 副屏场景请使用 ScaleMayhemRectToDIPOnMonitor 传入窗口所在显示器矩形与 DPI。
func ScaleMayhemRectToDIP(phys MayhemWindowRect, dpi uint32) (MayhemWindowRect, float64) {
	return ScaleMayhemRectToDIPOnMonitor(phys, MayhemWindowRect{}, dpi)
}

// MayhemClientWindowAspectValid 判断客户端窗口宽高比是否落在 16:9 ± 0.03 区间内。
func MayhemClientWindowAspectValid(rect MayhemWindowRect) bool {
	if !rect.Valid() {
		return false
	}
	return math.Abs(rect.AspectRatio()-MayhemClientTargetAspect) <= MayhemClientAspectTolerance
}

// ClassifyMayhemGameWindowMode 根据只读 Win32 窗口几何、样式与 Shell D3D 独占全屏信号推算游戏窗口模式。
// 独占全屏判定顺序（R1-T9-2）：
//  1. 窗口最小化、客户区无效或不在前台时绝不判独占（最小化/无效返回 unknown，后台未最小化按几何/样式判 borderless 或 windowed）；
//  2. SHQueryUserNotificationState 明确给出结果（qunsKnown=true）时以它为准：
//     foreground && d3dExclusive 判独占全屏（heuristic=false）；d3dExclusive=false 明确非独占，即使带 WS_EX_TOPMOST 也不判独占；
//  3. 仅当 SHQUNS 不可用（qunsKnown=false）且游戏窗在前台未最小化、无标题栏/可调边框且铺满显示器时，
//     才启用 coversMonitor && WS_EX_TOPMOST 启发式判独占并置 heuristic=true，供上层与 LCU 配置冲突时以 LCU 为准。
func ClassifyMayhemGameWindowMode(clientRect, monitorRect MayhemWindowRect, style, exStyle uint32, minimized, foreground, d3dExclusive, qunsKnown bool) (mode string, raw int, exclusive bool, heuristic bool) {
	if minimized || !clientRect.Valid() {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false, false
	}
	// 规则 ① & ②：游戏窗在前台未最小化，且 Windows Shell 明确报告当前前台为 D3D 独占全屏。
	if foreground && qunsKnown && d3dExclusive {
		return MayhemWindowModeFullscreen, MayhemWindowModeRawFullscreen, true, false
	}
	// 含标题栏或可调边框视为窗口化模式。
	if (style&mayhemWinStyleCaption) == mayhemWinStyleCaption || (style&mayhemWinStyleThickFrame) != 0 {
		return MayhemWindowModeWindowed, MayhemWindowModeRawWindowed, false, false
	}
	if !monitorRect.Valid() {
		return MayhemWindowModeUnknown, MayhemWindowModeRawUnknown, false, false
	}
	coversMonitor := mayhemAbsInt(clientRect.X-monitorRect.X) <= 2 &&
		mayhemAbsInt(clientRect.Y-monitorRect.Y) <= 2 &&
		mayhemAbsInt(clientRect.W-monitorRect.W) <= 2 &&
		mayhemAbsInt(clientRect.H-monitorRect.H) <= 2
	if coversMonitor {
		// 规则 ① & ② & ③：
		// - 游戏窗不在前台（例如双屏操作副屏助手且游戏窗未最小化）时绝不判独占；
		// - SHQUNS 已明确返回非 D3D 全屏（qunsKnown && !d3dExclusive）时，即使带 WS_EX_TOPMOST 也判为无边框；
		// - 仅当 SHQUNS 不可用（!qunsKnown）且游戏窗在前台时，才启用 coversMonitor && WS_EX_TOPMOST 启发式。
		if foreground && !qunsKnown && (exStyle&mayhemWinExStyleTopmost) != 0 {
			return MayhemWindowModeFullscreen, MayhemWindowModeRawFullscreen, true, true
		}
		return MayhemWindowModeBorderless, MayhemWindowModeRawBorderless, false, false
	}
	return MayhemWindowModeWindowed, MayhemWindowModeRawWindowed, false, false
}

func mayhemAbsInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// mayhemClientWindowCacheState 描述 RCLIENT 客户端窗口的只读状态快照，
// 供平台无关纯函数统一判定句柄缓存准入与失效条件。
type mayhemClientWindowCacheState struct {
	Alive         bool   // 窗口句柄是否存活（Win32 IsWindow）
	PIDMatch      bool   // 窗口所属 PID 是否匹配客户端进程/缓存 PID
	ClassName     string // 窗口类名（需匹配 RCLIENT，不区分大小写）
	Visible       bool   // 窗口是否可见（Win32 IsWindowVisible）
	Minimized     bool   // 窗口是否处于最小化态（Win32 IsIconic）
	HasClientArea bool   // 客户区宽高是否均大于 0（Win32 GetClientRect）
}

// isMayhemClientWindowCacheable 判定客户端窗口是否允许写入句柄缓存或继续复用。
// 仅缓存两类主窗：
//  1. 可见、未最小化且客户区非空的 RCLIENT 主窗；
//  2. 处于 IsIconic 最小化状态的 RCLIENT 主窗（最小化时系统客户区常为 0x0，属正常现象）。
//
// 其余情况（窗口已销毁、PID/类名不匹配、不可见且未最小化、或非最小化但客户区为 0）一律拒绝缓存，
// 防止 0x0 隐藏 RCLIENT 辅助窗锁死缓存导致客户端还原后叠加窗不显示。
func isMayhemClientWindowCacheable(state mayhemClientWindowCacheState) bool {
	if !state.Alive || !state.PIDMatch || !strings.EqualFold(strings.TrimSpace(state.ClassName), "RCLIENT") {
		return false
	}
	if state.Minimized {
		return true
	}
	return state.Visible && state.HasClientArea
}

// shouldInvalidateMayhemClientHWNDCache 判定已缓存的 RCLIENT 句柄是否失效并需要重新查找。
// 与 isMayhemClientWindowCacheable 严格互补：窗口已销毁、PID/类名不匹配、不可见且未最小化、
// 或非最小化时客户区为 0，均触发失效重查。
func shouldInvalidateMayhemClientHWNDCache(state mayhemClientWindowCacheState) bool {
	return !isMayhemClientWindowCacheable(state)
}

// classifyMayhemClientForegroundOwner 根据目标客户端窗口句柄、当前前台窗口句柄与进程 PID 判定前台归属。
// 规则（R331 T14）：
//   - fg == 0：窗口切换瞬间句柄为空（MayhemForegroundOwnerNone）；
//   - fg == hwnd 或 fgPID 属于客户端进程集合（LeagueClientUx / LeagueClient）：客户端自身在前台（MayhemForegroundOwnerClient）；
//   - isOverlayWindow 为 true：本软件不可激活叠加窗（MayhemForegroundOwnerOverlay）；
//   - 其余（含本软件主窗口与其他应用）：其他（MayhemForegroundOwnerOther）。
func classifyMayhemClientForegroundOwner(
	hwnd, fg uintptr,
	clientPID, fgPID uint32,
	clientPIDs map[uint32]bool,
	isOverlayWindow bool,
) (foreground bool, owner string) {
	if fg == 0 {
		return false, MayhemForegroundOwnerNone
	}
	if hwnd != 0 && fg == hwnd {
		return true, MayhemForegroundOwnerClient
	}
	if fgPID != 0 && ((clientPID != 0 && fgPID == clientPID) || clientPIDs[fgPID]) {
		return true, MayhemForegroundOwnerClient
	}
	if isOverlayWindow {
		return false, MayhemForegroundOwnerOverlay
	}
	return false, MayhemForegroundOwnerOther
}

// normalizeMayhemClientForegroundOwner 归一化客户端窗口的前台归属；
// 兼容仅填充 Foreground 布尔值而未填 ForegroundOwner 的测试桩与旧调用方。
func normalizeMayhemClientForegroundOwner(win MayhemClientWindow) string {
	switch strings.ToLower(strings.TrimSpace(win.ForegroundOwner)) {
	case MayhemForegroundOwnerClient:
		return MayhemForegroundOwnerClient
	case MayhemForegroundOwnerOverlay:
		return MayhemForegroundOwnerOverlay
	case MayhemForegroundOwnerNone:
		return MayhemForegroundOwnerNone
	case MayhemForegroundOwnerOther:
		return MayhemForegroundOwnerOther
	case "":
		if win.Foreground {
			return MayhemForegroundOwnerClient
		}
		return MayhemForegroundOwnerOther
	default:
		return MayhemForegroundOwnerOther
	}
}

// isMayhemClientForegroundUsable 判定当前前台归属是否允许选人浮层显示/保持显示。
func isMayhemClientForegroundUsable(win MayhemClientWindow) bool {
	owner := normalizeMayhemClientForegroundOwner(win)
	return owner == MayhemForegroundOwnerClient || owner == MayhemForegroundOwnerOverlay
}

// mayhemClientWindowCache 维护经状态校验的 RCLIENT 句柄缓存（跨平台实现，便于无 Windows 真机环境单测）。
type mayhemClientWindowCache struct {
	mu         sync.Mutex
	hwnd       uintptr
	pid        uint32
	clientPIDs map[uint32]bool
}

func (c *mayhemClientWindowCache) load() (uintptr, uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hwnd, c.pid
}

// setClientPIDsIfMatch 在缓存仍指向指定句柄时保存客户端进程 PID 集合，供缓存命中时 O(1) 判断同客户端其他窗口是否在前台。
func (c *mayhemClientWindowCache) setClientPIDsIfMatch(hwnd uintptr, pids map[uint32]bool) {
	if hwnd == 0 || len(pids) == 0 {
		return
	}
	cp := make(map[uint32]bool, len(pids))
	for pid := range pids {
		if pid != 0 {
			cp[pid] = true
		}
	}
	c.mu.Lock()
	if c.hwnd == hwnd {
		c.clientPIDs = cp
	}
	c.mu.Unlock()
}

// snapshotClientPIDs 返回当前缓存的客户端进程 PID 集合浅拷贝，供单次探测在无锁状态下 O(1) 查询。
func (c *mayhemClientWindowCache) snapshotClientPIDs() map[uint32]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.clientPIDs) == 0 {
		return nil
	}
	cp := make(map[uint32]bool, len(c.clientPIDs))
	for pid := range c.clientPIDs {
		cp[pid] = true
	}
	return cp
}

func (c *mayhemClientWindowCache) storeIfCacheable(hwnd uintptr, pid uint32, state mayhemClientWindowCacheState) bool {
	if hwnd == 0 || pid == 0 || !isMayhemClientWindowCacheable(state) {
		return false
	}
	c.mu.Lock()
	c.hwnd, c.pid = hwnd, pid
	c.mu.Unlock()
	return true
}

func (c *mayhemClientWindowCache) invalidateIfMatch(hwnd uintptr, pid uint32) {
	c.mu.Lock()
	if c.hwnd == hwnd && c.pid == pid {
		c.hwnd, c.pid = 0, 0
		c.clientPIDs = nil
	}
	c.mu.Unlock()
}

// resolve 优先复核已缓存句柄；若无缓存或缓存句柄失效，则清空缓存并调用 locate 重新定位。
// 重新定位到的句柄仅在满足 isMayhemClientWindowCacheable 时才写回缓存。
func (c *mayhemClientWindowCache) resolve(
	inspectCached func(hwnd uintptr, cachedPID uint32) (mayhemClientWindowCacheState, bool),
	locate func() (hwnd uintptr, pid uint32, state mayhemClientWindowCacheState, ok bool),
) (hwnd uintptr, state mayhemClientWindowCacheState, fromCache bool, ok bool) {
	if cachedHWND, cachedPID := c.load(); cachedHWND != 0 {
		cachedState, inspected := inspectCached(cachedHWND, cachedPID)
		if inspected && !shouldInvalidateMayhemClientHWNDCache(cachedState) {
			return cachedHWND, cachedState, true, true
		}
		c.invalidateIfMatch(cachedHWND, cachedPID)
	}
	locatedHWND, locatedPID, locatedState, located := locate()
	if !located || locatedHWND == 0 {
		return 0, mayhemClientWindowCacheState{}, false, false
	}
	c.storeIfCacheable(locatedHWND, locatedPID, locatedState)
	return locatedHWND, locatedState, false, true
}
