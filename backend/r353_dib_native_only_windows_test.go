//go:build windows

package main

import (
	"math"
	"testing"
)

func TestR353P4WindowsDIBNativeOnlyAndSwitch(t *testing.T) {
	screenDC, _, _ := mayhemGetDC.Call(0)
	if screenDC == 0 {
		t.Fatal("GetDC(0) 返回 0")
	}
	defer mayhemReleaseDC.Call(0, screenDC)

	var d mayhemWindowsDIB
	defer d.release()

	// 1. 无效尺寸、超 int32 尺寸与溢出尺寸拦截
	for _, bad := range [][2]int{
		{0, 16},
		{16, 0},
		{-4, 16},
		{16, -4},
		{math.MaxInt32 + 1, 1},
		{1, math.MaxInt32 + 1},
		{math.MaxInt32, math.MaxInt32},
	} {
		if d.ensureNativeOnly(screenDC, bad[0], bad[1]) {
			t.Fatalf("ensureNativeOnly(%d,%d) 应返回 false", bad[0], bad[1])
		}
		if d.ensure(screenDC, bad[0], bad[1]) {
			t.Fatalf("ensure(%d,%d) 应返回 false", bad[0], bad[1])
		}
	}

	// 2. native-only 新建与复用：有原生句柄且无 pixelBuffer
	if !d.ensureNativeOnly(screenDC, 1600, 738) {
		t.Fatal("ensureNativeOnly(1600x738) 失败")
	}
	if d.memDC == 0 || d.dibBitmap == 0 || d.dibBits == nil {
		t.Fatal("ensureNativeOnly 后原生 GDI 句柄无效")
	}
	if d.pixelBuffer != nil || cap(d.pixelBuffer) != 0 {
		t.Fatalf("ensureNativeOnly 不应申请 pixelBuffer: len=%d cap=%d", len(d.pixelBuffer), cap(d.pixelBuffer))
	}
	firstDC, firstBmp := d.memDC, d.dibBitmap
	if !d.ensureNativeOnly(screenDC, 1600, 738) {
		t.Fatal("同尺寸 ensureNativeOnly 复用失败")
	}
	if d.memDC != firstDC || d.dibBitmap != firstBmp || d.pixelBuffer != nil {
		t.Fatal("同尺寸 ensureNativeOnly 应复用原 GDI 句柄且不申请 pixelBuffer")
	}

	// 3. native-only -> 普通同尺寸切换：复用原 GDI 句柄并恢复完整 w*h*4 pixelBuffer
	if !d.ensure(screenDC, 1600, 738) {
		t.Fatal("native->普通同尺寸切换失败")
	}
	if d.memDC != firstDC || d.dibBitmap != firstBmp {
		t.Fatal("native->普通同尺寸应复用既有 GDI 句柄")
	}
	if want := 1600 * 738 * 4; len(d.pixelBuffer) != want {
		t.Fatalf("native->普通同尺寸未恢复完整 pixelBuffer: got=%d want=%d", len(d.pixelBuffer), want)
	}

	// 4. 普通 -> native-only 切窄带：不保留旧 pixelBuffer
	if !d.ensureNativeOnly(screenDC, 320, 48) {
		t.Fatal("普通->native 窄带切换失败")
	}
	if d.pixelBuffer != nil || cap(d.pixelBuffer) != 0 {
		t.Fatalf("切回 native-only 后不应保留 pixelBuffer: len=%d cap=%d", len(d.pixelBuffer), cap(d.pixelBuffer))
	}

	// 5. release 彻底清空
	d.release()
	if d.memDC != 0 || d.dibBitmap != 0 || d.dibBits != nil || d.dibW != 0 || d.dibH != 0 || d.pixelBuffer != nil {
		t.Fatal("release 后存在状态残留")
	}
}
