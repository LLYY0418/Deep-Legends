//go:build windows

package main

import (
	"bytes"
	"testing"
	"unsafe"
)

func Test_quick_login_windows_input_struct_sizes_and_dpapi_roundtrip(t *testing.T) {
	if unsafe.Sizeof(win_input_mouse{}) != unsafe.Sizeof(win_input_keybd{}) {
		t.Fatalf("Win32 INPUT 尺寸不一致: mouse=%d keybd=%d", unsafe.Sizeof(win_input_mouse{}), unsafe.Sizeof(win_input_keybd{}))
	}
	plain := []byte(`{"v":1,"a":"100008899","p":"FakeWinPwd!2026"}`)
	cipher, err := protect_quick_login_secret(plain)
	if err != nil {
		t.Fatalf("DPAPI 加密失败: %v", err)
	}
	if bytes.Contains(cipher, []byte("FakeWinPwd!2026")) {
		t.Fatal("DPAPI 密文包含明文")
	}
	// 与 Riot Key 无附加熵的 DPAPI 做域分离校验：不得互相解密
	if _, cross_err := unprotectRiotUserKey(cipher); cross_err == nil {
		t.Fatal("快捷登录 DPAPI 密文不应被无附加熵的 Riot Key 通道解密")
	}
	got, err := unprotect_quick_login_secret(cipher)
	if err != nil {
		t.Fatalf("DPAPI 解密失败: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("DPAPI 解密结果与原文不一致")
	}
	clear(got)
}
