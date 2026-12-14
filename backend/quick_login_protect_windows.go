//go:build windows

package main

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// quick_login_dpapi_entropy 为快捷登录凭据提供独立应用级附加熵，与 Riot API Key 做域分离。
var quick_login_dpapi_entropy = []byte("deep-legends-quick-login-dpapi-v1")

// protect_quick_login_secret 使用当前 Windows 用户 DPAPI 加密快捷登录凭据（禁止 LOCAL_MACHINE 与 UI 弹窗）。
func protect_quick_login_secret(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("凭据数据为空")
	}
	in_blob := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	entropy_blob := windows.DataBlob{Size: uint32(len(quick_login_dpapi_entropy)), Data: &quick_login_dpapi_entropy[0]}
	var out_blob windows.DataBlob
	if err := windows.CryptProtectData(&in_blob, nil, &entropy_blob, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out_blob); err != nil {
		return nil, errors.New("本机凭据加密失败")
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out_blob.Data)))
	return append([]byte(nil), unsafe.Slice(out_blob.Data, int(out_blob.Size))...), nil
}

// unprotect_quick_login_secret 解密本机 DPAPI 凭据，释放系统缓冲前先清零明文。
func unprotect_quick_login_secret(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, errors.New("凭据密文为空")
	}
	in_blob := windows.DataBlob{Size: uint32(len(cipher)), Data: &cipher[0]}
	entropy_blob := windows.DataBlob{Size: uint32(len(quick_login_dpapi_entropy)), Data: &quick_login_dpapi_entropy[0]}
	var out_blob windows.DataBlob
	if err := windows.CryptUnprotectData(&in_blob, nil, &entropy_blob, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out_blob); err != nil {
		return nil, errors.New("本机凭据解密失败")
	}
	out_slice := unsafe.Slice(out_blob.Data, int(out_blob.Size))
	result := append([]byte(nil), out_slice...)
	clear(out_slice)
	_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out_blob.Data)))
	return result, nil
}
