//go:build !windows

package main

import (
	"bytes"
	"errors"
)

// 非 Windows 开发/测试环境专用封装：带域标签与异或掩码，仅用于跨平台离线单测与本地调试；
// 生产端仅在 Windows 下运行并使用 DPAPI（quick_login_protect_windows.go）。
var quick_login_dev_magic = []byte("DLQL-DEV-V1\x00")
var quick_login_dev_mask = []byte("deep-legends-quick-login-dev-mask-v1")

func protect_quick_login_secret(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("凭据数据为空")
	}
	out := make([]byte, len(quick_login_dev_magic)+len(plain))
	copy(out, quick_login_dev_magic)
	for i, b := range plain {
		out[len(quick_login_dev_magic)+i] = b ^ quick_login_dev_mask[i%len(quick_login_dev_mask)]
	}
	return out, nil
}

func unprotect_quick_login_secret(cipher []byte) ([]byte, error) {
	if len(cipher) <= len(quick_login_dev_magic) || !bytes.HasPrefix(cipher, quick_login_dev_magic) {
		return nil, errors.New("本机凭据格式无效")
	}
	payload := cipher[len(quick_login_dev_magic):]
	plain := make([]byte, len(payload))
	for i, b := range payload {
		plain[i] = b ^ quick_login_dev_mask[i%len(quick_login_dev_mask)]
	}
	return plain, nil
}
