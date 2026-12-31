package main

import (
	"image"
	"math"
	"testing"
)

type r353FakeNativeDIB struct {
	store        mayhemDIBPixelStore
	hasNative    bool
	nativeW      int
	nativeH      int
	createCalls  int
	releaseCalls int
	failNext     bool
}

func (f *r353FakeNativeDIB) ensure(w, h int) bool {
	return f.ensureInternal(w, h, true)
}

func (f *r353FakeNativeDIB) ensureNativeOnly(w, h int) bool {
	return f.ensureInternal(w, h, false)
}

func (f *r353FakeNativeDIB) ensureInternal(w, h int, withPixelBuffer bool) bool {
	return f.store.ensureManagedDIB(
		f.hasNative,
		w,
		h,
		withPixelBuffer,
		func() {
			if f.hasNative {
				f.releaseCalls++
				f.hasNative = false
				f.nativeW = 0
				f.nativeH = 0
			}
		},
		func(nw, nh int) bool {
			f.createCalls++
			if f.failNext {
				f.failNext = false
				return false
			}
			f.hasNative = true
			f.nativeW = nw
			f.nativeH = nh
			return true
		},
	)
}

func (f *r353FakeNativeDIB) release() {
	if f.hasNative {
		f.releaseCalls++
		f.hasNative = false
		f.nativeW = 0
		f.nativeH = 0
	}
	f.store.release()
}

func TestR353P4BGRAPixelByteLenValidation(t *testing.T) {
	validCases := []struct {
		name string
		w, h int
		want int
	}{
		{name: "窄带文字光栅", w: 88, h: 28, want: 88 * 28 * 4},
		{name: "窗口最小客户区", w: 320, h: 240, want: 320 * 240 * 4},
		{name: "计分板1600x738", w: 1600, h: 738, want: 1600 * 738 * 4},
		{name: "全屏1080p", w: 1920, h: 1080, want: 1920 * 1080 * 4},
		{name: "全屏2K", w: 2560, h: 1440, want: 2560 * 1440 * 4},
		{name: "全屏4K", w: 3840, h: 2160, want: 3840 * 2160 * 4},
	}
	for _, tc := range validCases {
		got, ok := mayhemBGRAPixelByteLen(tc.w, tc.h)
		if !ok || got != tc.want {
			t.Fatalf("%s(%dx%d): got=(%d,%v), want=(%d,true)", tc.name, tc.w, tc.h, got, ok, tc.want)
		}
	}

	invalidCases := []struct {
		name string
		w, h int
	}{
		{name: "宽为0", w: 0, h: 100},
		{name: "高为0", w: 100, h: 0},
		{name: "负宽", w: -16, h: 100},
		{name: "负高", w: 100, h: -16},
		{name: "宽超int32上限", w: math.MaxInt32 + 1, h: 1},
		{name: "高超int32上限", w: 1, h: math.MaxInt32 + 1},
		{name: "int32上限平方乘法溢出", w: math.MaxInt32, h: math.MaxInt32},
		{name: "大尺寸乘法溢出", w: math.MaxInt32, h: (1 << 30) + 1},
	}
	for _, tc := range invalidCases {
		if got, ok := mayhemBGRAPixelByteLen(tc.w, tc.h); ok || got != 0 {
			t.Fatalf("无效尺寸 %s(%dx%d) 应被拒绝: got=(%d,%v)", tc.name, tc.w, tc.h, got, ok)
		}
		if buf, n, ok := resizeMayhemPixelBuffer(nil, tc.w, tc.h); ok || n != 0 || len(buf) != 0 {
			t.Fatalf("resizeMayhemPixelBuffer 应拒绝无效尺寸 %s: n=%d ok=%v len=%d", tc.name, n, ok, len(buf))
		}
	}

	// makeMayhemBGRAView 同样拒绝偏短切片与空矩形。
	if _, ok := makeMayhemBGRAView(make([]byte, 16), image.Rect(0, 0, 10, 10)); ok {
		t.Fatal("偏短切片不应通过 makeMayhemBGRAView")
	}
	if _, ok := makeMayhemBGRAView(make([]byte, 16), image.Rect(0, 0, 0, 10)); ok {
		t.Fatal("空矩形不应通过 makeMayhemBGRAView")
	}
}

func TestR353P4ManagedDIBNativeOnlyAndModeSwitch(t *testing.T) {
	t.Run("native_only新建与同尺寸复用不申请pixelBuffer", func(t *testing.T) {
		var d r353FakeNativeDIB
		if !d.ensureNativeOnly(1600, 738) {
			t.Fatal("首次 ensureNativeOnly(1600x738) 失败")
		}
		if !d.hasNative || d.createCalls != 1 || d.releaseCalls != 0 {
			t.Fatalf("新建计数异常: has=%v create=%d release=%d", d.hasNative, d.createCalls, d.releaseCalls)
		}
		if d.store.dibW != 1600 || d.store.dibH != 738 {
			t.Fatalf("尺寸元数据异常: got=%dx%d", d.store.dibW, d.store.dibH)
		}
		if d.store.pixelBuffer != nil || cap(d.store.pixelBuffer) != 0 {
			t.Fatalf("native-only 新建不得申请 pixelBuffer: len=%d cap=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer))
		}

		// 同尺寸重复调用 50 次：零重建、零 Go pixelBuffer 分配。
		for i := 0; i < 50; i++ {
			if !d.ensureNativeOnly(1600, 738) {
				t.Fatalf("第 %d 次同尺寸复用失败", i)
			}
		}
		if d.createCalls != 1 || d.releaseCalls != 0 {
			t.Fatalf("同尺寸复用不应重建原生句柄: create=%d release=%d", d.createCalls, d.releaseCalls)
		}
		if d.store.pixelBuffer != nil || cap(d.store.pixelBuffer) != 0 {
			t.Fatalf("native-only 复用不得申请 pixelBuffer: len=%d cap=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer))
		}
	})

	t.Run("全尺寸与窄带切换及普通与原生双向切换", func(t *testing.T) {
		var d r353FakeNativeDIB
		const (
			fullW, fullH     = 1600, 738
			narrowW, narrowH = 320, 48
		)

		// 1. native-only 全尺寸新建
		if !d.ensureNativeOnly(fullW, fullH) {
			t.Fatal("native-only 全尺寸新建失败")
		}
		if d.store.pixelBuffer != nil {
			t.Fatal("native-only 全尺寸不应有 pixelBuffer")
		}

		// 2. native-only -> 普通（同尺寸）：复用原生句柄，恢复完整 w*h*4 缓冲
		if !d.ensure(fullW, fullH) {
			t.Fatal("native->普通同尺寸切换失败")
		}
		if d.createCalls != 1 || d.releaseCalls != 0 {
			t.Fatalf("native->普通同尺寸应复用原生句柄: create=%d release=%d", d.createCalls, d.releaseCalls)
		}
		wantFullBytes := fullW * fullH * 4
		if len(d.store.pixelBuffer) != wantFullBytes || cap(d.store.pixelBuffer) < wantFullBytes {
			t.Fatalf("native->普通同尺寸未恢复完整缓冲: len=%d cap=%d want=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer), wantFullBytes)
		}

		// 验证恢复后的缓冲可安全承接完整 BitBlt 拷贝与尾像素读取
		src := make([]byte, wantFullBytes)
		src[wantFullBytes-4], src[wantFullBytes-3], src[wantFullBytes-2], src[wantFullBytes-1] = 210, 220, 230, 255
		view, ok := d.store.copyBitBltBytes(src, image.Rect(0, 0, fullW, fullH))
		if !ok || len(view.Pix) != wantFullBytes || view.pixelLumaInline(fullW-1, fullH-1) < 200 {
			t.Fatalf("恢复完整缓冲后 BitBlt 视图异常: ok=%v len=%d", ok, len(view.Pix))
		}

		// 3. 普通 -> native-only（同尺寸）：复用原生句柄，且不保留旧 pixelBuffer
		if !d.ensureNativeOnly(fullW, fullH) {
			t.Fatal("普通->native 同尺寸切换失败")
		}
		if d.createCalls != 1 || d.releaseCalls != 0 {
			t.Fatalf("普通->native 同尺寸应复用原生句柄: create=%d release=%d", d.createCalls, d.releaseCalls)
		}
		if d.store.pixelBuffer != nil || cap(d.store.pixelBuffer) != 0 {
			t.Fatalf("普通->native 同尺寸不得保留 pixelBuffer: len=%d cap=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer))
		}

		// 4. native-only 全尺寸 -> 窄带：释放旧句柄并重建窄带原生句柄，仍无 pixelBuffer
		if !d.ensureNativeOnly(narrowW, narrowH) {
			t.Fatal("native-only 切窄带失败")
		}
		if d.createCalls != 2 || d.releaseCalls != 1 || d.nativeW != narrowW || d.nativeH != narrowH {
			t.Fatalf("native-only 切窄带句柄流转异常: create=%d release=%d size=%dx%d", d.createCalls, d.releaseCalls, d.nativeW, d.nativeH)
		}
		if d.store.pixelBuffer != nil || cap(d.store.pixelBuffer) != 0 {
			t.Fatalf("native-only 切窄带不得保留 pixelBuffer: len=%d cap=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer))
		}

		// 5. 普通模式窄带 -> 普通模式全尺寸 -> 普通模式切回 native-only 窄带（跨尺寸切入 native 也不得保留旧 buffer）
		if !d.ensure(narrowW, narrowH) || len(d.store.pixelBuffer) != narrowW*narrowH*4 {
			t.Fatal("native 窄带->普通窄带失败")
		}
		if !d.ensure(fullW, fullH) || len(d.store.pixelBuffer) != wantFullBytes {
			t.Fatal("普通窄带->普通全尺寸失败")
		}
		if !d.ensureNativeOnly(narrowW, narrowH) {
			t.Fatal("普通全尺寸->native 窄带失败")
		}
		if d.store.pixelBuffer != nil || cap(d.store.pixelBuffer) != 0 {
			t.Fatalf("普通全尺寸->native 窄带不得保留旧 pixelBuffer: len=%d cap=%d", len(d.store.pixelBuffer), cap(d.store.pixelBuffer))
		}
	})

	t.Run("创建失败释放与无效尺寸保护", func(t *testing.T) {
		var d r353FakeNativeDIB
		if !d.ensureNativeOnly(640, 360) {
			t.Fatal("初始 ensureNativeOnly(640x360) 失败")
		}

		// 无效尺寸与溢出尺寸不得破坏既有合法原生状态
		for _, bad := range [][2]int{
			{0, 100},
			{100, 0},
			{-10, 100},
			{100, -10},
			{math.MaxInt32 + 1, 10},
			{10, math.MaxInt32 + 1},
			{math.MaxInt32, math.MaxInt32},
		} {
			if d.ensureNativeOnly(bad[0], bad[1]) {
				t.Fatalf("ensureNativeOnly(%d,%d) 应返回 false", bad[0], bad[1])
			}
			if d.ensure(bad[0], bad[1]) {
				t.Fatalf("ensure(%d,%d) 应返回 false", bad[0], bad[1])
			}
		}
		if !d.hasNative || d.store.dibW != 640 || d.store.dibH != 360 || d.releaseCalls != 0 {
			t.Fatalf("无效尺寸不应破坏已有合法 DIB: has=%v size=%dx%d release=%d", d.hasNative, d.store.dibW, d.store.dibH, d.releaseCalls)
		}

		// 尺寸变更但底层创建失败：必须先释放旧句柄并重置尺寸元数据，无残留句柄
		d.failNext = true
		if d.ensureNativeOnly(1920, 1080) {
			t.Fatal("底层创建失败时 ensureNativeOnly 应返回 false")
		}
		if d.hasNative || d.releaseCalls != 1 || d.store.dibW != 0 || d.store.dibH != 0 || d.store.pixelBuffer != nil {
			t.Fatalf("创建失败未彻底清理状态: has=%v release=%d size=%dx%d buf=%v", d.hasNative, d.releaseCalls, d.store.dibW, d.store.dibH, d.store.pixelBuffer != nil)
		}

		// 失败后可正常恢复新建并完整 release
		if !d.ensure(800, 600) {
			t.Fatal("失败后重新 ensure(800x600) 应成功")
		}
		d.release()
		if d.hasNative || d.store.dibW != 0 || d.store.dibH != 0 || d.store.pixelBuffer != nil {
			t.Fatalf("release 后仍有残留: has=%v size=%dx%d buf=%v", d.hasNative, d.store.dibW, d.store.dibH, d.store.pixelBuffer != nil)
		}
	})
}

func TestR353P4NativeOnlyGoBufferSavingsQuantification(t *testing.T) {
	scenarios := []struct {
		name string
		w, h int
	}{
		{name: "计分板1600x738", w: 1600, h: 738},
		{name: "全屏1920x1080", w: 1920, h: 1080},
		{name: "全屏2560x1440", w: 2560, h: 1440},
		{name: "全屏3840x2160", w: 3840, h: 2160},
	}

	for _, sc := range scenarios {
		theoryBytes := sc.w * sc.h * 4
		var legacyDIB, nativeDIB r353FakeNativeDIB
		if !legacyDIB.ensure(sc.w, sc.h) {
			t.Fatalf("%s legacy ensure 失败", sc.name)
		}
		if !nativeDIB.ensureNativeOnly(sc.w, sc.h) {
			t.Fatalf("%s native-only ensure 失败", sc.name)
		}
		legacyCap := cap(legacyDIB.store.pixelBuffer)
		nativeCap := cap(nativeDIB.store.pixelBuffer)
		savedCap := legacyCap - nativeCap

		if legacyCap != theoryBytes {
			t.Fatalf("%s legacy cap=%d != 理论值 %d", sc.name, legacyCap, theoryBytes)
		}
		if nativeCap != 0 {
			t.Fatalf("%s native-only cap=%d, want 0", sc.name, nativeCap)
		}

		// 验证同尺寸重复复用 100 次后的 Go 切片容量与单次复用堆分配次数
		for i := 0; i < 100; i++ {
			if !legacyDIB.ensure(sc.w, sc.h) || !nativeDIB.ensureNativeOnly(sc.w, sc.h) {
				t.Fatalf("%s 第 %d 次复用失败", sc.name, i)
			}
		}
		if cap(legacyDIB.store.pixelBuffer) != theoryBytes || cap(nativeDIB.store.pixelBuffer) != 0 {
			t.Fatalf("%s 重复复用后容量异常: legacy=%d native=%d", sc.name, cap(legacyDIB.store.pixelBuffer), cap(nativeDIB.store.pixelBuffer))
		}
		reuseAllocs := testing.AllocsPerRun(50, func() {
			if !nativeDIB.ensureNativeOnly(sc.w, sc.h) {
				t.Fatal("reuse ensureNativeOnly failed")
			}
		})
		if reuseAllocs != 0 {
			t.Fatalf("%s native-only 复用应为 0 alloc, got=%.2f", sc.name, reuseAllocs)
		}

		t.Logf("[量化实测] %s (%dx%d): 理论单缓冲=%d B (%.2f MiB), 原ensure常驻Go容量=%d B, native-only常驻Go容量=%d B, 节省=%d B (%.2f MiB), 复用allocs=%.0f",
			sc.name, sc.w, sc.h,
			theoryBytes, float64(theoryBytes)/(1024*1024),
			legacyCap, nativeCap, savedCap, float64(savedCap)/(1024*1024),
			reuseAllocs,
		)
	}

	// 模拟单实例重复递增尺寸复用（小->中->大->回小）：原 ensure 保留峰值 Go 容量，native-only 全程为 0。
	var legacyGrow, nativeGrow r353FakeNativeDIB
	seq := [][2]int{{320, 48}, {1600, 738}, {2560, 1440}, {1600, 738}, {320, 48}}
	for _, dim := range seq {
		if !legacyGrow.ensure(dim[0], dim[1]) || !nativeGrow.ensureNativeOnly(dim[0], dim[1]) {
			t.Fatalf("序列复用 %dx%d 失败", dim[0], dim[1])
		}
	}
	wantPeak := 2560 * 1440 * 4
	if cap(legacyGrow.store.pixelBuffer) != wantPeak {
		t.Fatalf("原 ensure 序列复用峰值保留容量异常: got=%d want=%d", cap(legacyGrow.store.pixelBuffer), wantPeak)
	}
	if cap(nativeGrow.store.pixelBuffer) != 0 {
		t.Fatalf("native-only 序列复用应全程 0 容量: got=%d", cap(nativeGrow.store.pixelBuffer))
	}
	t.Logf("[量化实测] 序列复用(320x48->1600x738->2560x1440->1600x738->320x48): 原ensure峰值常驻Go容量=%d B (%.2f MiB), native-only=%d B, 节省=%.2f MiB",
		cap(legacyGrow.store.pixelBuffer), float64(cap(legacyGrow.store.pixelBuffer))/(1024*1024),
		cap(nativeGrow.store.pixelBuffer), float64(wantPeak)/(1024*1024),
	)
}
