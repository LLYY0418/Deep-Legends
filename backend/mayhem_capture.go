package main

import (
	"image"
	"time"
)

// R325 W3 T11：跨平台游戏窗口客户区小区域截屏抽象、ROI 并集计算与进程资源采样接口。
// 遵循 W3-contracts.md M4/M5：截屏像素严格只留在内存，绝不落盘、绝不进日志；
// 所有 Win32 截屏调用隔离在 mayhem_capture_windows.go，其他平台使用桩实现返回 ok=false。

// MayhemCapturedFrame 描述单帧仅存于内存的游戏窗口客户区小区域截屏结果。
type MayhemCapturedFrame struct {
	View          MayhemPixelView
	GameRect      MayhemRecognizerRect
	DPIScale      float64
	WindowMode    string
	CaptureMs     float64
	CaptureEngine string
	WindowFound   bool
	Minimized     bool
	Foreground    bool
}

// MayhemFrameCapturer 抽象按需截取游戏窗口客户区卡片小区域的帧捕获器。
type MayhemFrameCapturer interface {
	EngineName() string
	Capture(geom *MayhemGeometryTable) (MayhemCapturedFrame, bool, error)
	Close()
}

// 平台工厂钩子，默认绑定当前平台实现，单元测试可注入假截屏器与假 OCR。
var (
	newPlatformMayhemCapturer = newNativeMayhemCapturer
	newPlatformMayhemOCR      = newNativeMayhemOCR
)

// ComputeMayhemCaptureUnionBand 计算三选一与四选一布局所需的最小客户区局部截取并集矩形。
// 返回值严格裁剪在游戏客户区 [0,0,W,H) 内，仅覆盖卡片上半区与标题条，绝不超出游戏客户区。
func ComputeMayhemCaptureUnionBand(gameRect MayhemRecognizerRect, table *MayhemGeometryTable) (image.Rectangle, bool) {
	if gameRect.W < 320 || gameRect.H < 240 {
		return image.Rectangle{}, false
	}
	clientBounds := image.Rect(0, 0, gameRect.W, gameRect.H)
	var union image.Rectangle
	for _, count := range []int{3, 4} {
		layout, ok := ComputeMayhemLayout(gameRect, count, 1.0, table)
		if !ok {
			continue
		}
		band := layout.CaptureBand.Intersect(clientBounds)
		if band.Empty() {
			continue
		}
		if union.Empty() {
			union = band
		} else {
			union = union.Union(band)
		}
	}
	union = union.Intersect(clientBounds)
	if union.Dx() < 16 || union.Dy() < 16 {
		return image.Rectangle{}, false
	}
	return union, true
}

// mayhemViewIsMostlyBlack 快速稀疏采样判断内存截屏是否为全黑帧（用于触发 PrintWindow 兜底试探）。
func mayhemViewIsMostlyBlack(view MayhemPixelView) bool {
	if view.Empty() {
		return true
	}
	b := view.Bounds
	stepX := mayhemMaxInt(1, b.Dx()/16)
	stepY := mayhemMaxInt(1, b.Dy()/8)
	var sum float64
	var cnt int
	for y := b.Min.Y + stepY/2; y < b.Max.Y; y += stepY {
		for x := b.Min.X + stepX/2; x < b.Max.X; x += stepX {
			r, g, bl, ok := view.PixelRGB(x, y)
			if !ok {
				continue
			}
			sum += 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)
			cnt++
		}
	}
	if cnt == 0 {
		return true
	}
	return sum/float64(cnt) <= 4.0
}

// mayhemProcessCPUTime 返回当前进程累计 CPU 时间（用户态 + 内核态），供子进程每 60s 估算 cpuPct。
func mayhemProcessCPUTime() (time.Duration, bool) {
	return nativeMayhemProcessCPUTime()
}
