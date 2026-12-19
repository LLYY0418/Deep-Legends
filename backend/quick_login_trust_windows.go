//go:build windows

package main

import (
	"errors"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ql_wtd_ui_none                   uint32 = 2
	ql_wtd_revoke_none               uint32 = 0
	ql_wtd_choice_file               uint32 = 1
	ql_wtd_stateaction_verify        uint32 = 1
	ql_wtd_stateaction_close         uint32 = 2
	ql_wtd_revocation_check_none     uint32 = 0x00000010
	ql_wtd_cache_only_url_retrieval  uint32 = 0x00001000
	ql_cert_query_object_file        uint32 = 1
	ql_cert_query_content_pkcs7_emb  uint32 = 1 << 10 // CERT_QUERY_CONTENT_FLAG_PKCS7_SIGNED_EMBED
	ql_cert_query_format_binary      uint32 = 1 << 1  // CERT_QUERY_FORMAT_FLAG_BINARY
	ql_cmsg_signer_info_param        uint32 = 6
	ql_cert_find_subject_cert        uint32 = (11 << 16) // CERT_FIND_SUBJECT_CERT
	ql_cert_name_attr_type           uint32 = 3
	ql_cert_name_simple_display_type uint32 = 4
	ql_x509_asn_encoding             uint32 = 0x00000001
	ql_pkcs_7_asn_encoding           uint32 = 0x00010000
)

var (
	ql_wintrust                   = windows.NewLazySystemDLL("wintrust.dll")
	ql_crypt32                    = windows.NewLazySystemDLL("crypt32.dll")
	ql_proc_win_verify_trust      = ql_wintrust.NewProc("WinVerifyTrust")
	ql_proc_crypt_query_object    = ql_crypt32.NewProc("CryptQueryObject")
	ql_proc_crypt_msg_get_param   = ql_crypt32.NewProc("CryptMsgGetParam")
	ql_proc_crypt_msg_close       = ql_crypt32.NewProc("CryptMsgClose")
	ql_proc_cert_find_in_store    = ql_crypt32.NewProc("CertFindCertificateInStore")
	ql_proc_cert_get_name_string  = ql_crypt32.NewProc("CertGetNameStringW")
	ql_proc_cert_free_context     = ql_crypt32.NewProc("CertFreeCertificateContext")
	ql_proc_cert_close_store      = ql_crypt32.NewProc("CertCloseStore")
	ql_wintrust_action_generic_v2 = windows.GUID{
		Data1: 0x00aac56b,
		Data2: 0xcd44,
		Data3: 0x11d0,
		Data4: [8]byte{0x8c, 0xc2, 0x00, 0xc0, 0x4f, 0xc2, 0x95, 0xee},
	}
)

// win_wintrust_file_info 对应 Win32 WINTRUST_FILE_INFO。
type win_wintrust_file_info struct {
	cb_struct       uint32
	pcwsz_file_path *uint16
	h_file          windows.Handle
	pg_known_subj   *windows.GUID
}

// win_wintrust_data 对应 Win32 WINTRUST_DATA。
type win_wintrust_data struct {
	cb_struct            uint32
	p_policy_callback    uintptr
	p_sip_client_data    uintptr
	dw_ui_choice         uint32
	fdw_revocation_check uint32
	dw_union_choice      uint32
	p_file               *win_wintrust_file_info
	dw_state_action      uint32
	h_wvt_state_data     uintptr
	pwsz_url_reference   *uint16
	dw_prov_flags        uint32
	dw_ui_context        uint32
	p_signature_settings uintptr
}

// win_cryptoapi_blob 对应 Win32 CRYPT_INTEGER_BLOB / CERT_NAME_BLOB。
type win_cryptoapi_blob struct {
	cb_data uint32
	pb_data *byte
}

// win_cmsg_signer_info 对应 Win32 CMSG_SIGNER_INFO 前段字段（Issuer + SerialNumber 足以定位签名证书）。
type win_cmsg_signer_info struct {
	dw_version    uint32
	issuer        win_cryptoapi_blob
	serial_number win_cryptoapi_blob
}

// win_cert_info_lookup 用于 CertFindCertificateInStore(CERT_FIND_SUBJECT_CERT) 的 CERT_INFO 局部匹配。
type win_cert_info_lookup struct {
	dw_version    uint32
	serial_number win_cryptoapi_blob
	sig_alg_oid   *byte
	sig_alg_param win_cryptoapi_blob
	issuer        win_cryptoapi_blob
}

// open_locked_readonly_exe 以仅允许只读共享（FILE_SHARE_READ，禁止写与删共享）打开目标 exe，
// 保持句柄至 CreateProcess/ShellExecute 返回后再关闭，防止 open→verify→launch 之间的 TOCTOU 替换。
func open_locked_readonly_exe(exe_path string) (windows.Handle, error) {
	path_ptr, err := windows.UTF16PtrFromString(exe_path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	h, err := windows.CreateFile(
		path_ptr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return h, nil
}

// verify_authenticode_handle 使用 WinVerifyTrust（WINTRUST_ACTION_GENERIC_VERIFY_V2，关闭吊销检查，仅缓存检索）
// 校验已锁定文件句柄的 Authenticode 签名有效性，并提取签名者证书的 CN 与 O 主题名。
func verify_authenticode_handle(exe_path string, file_handle windows.Handle) (bool, []string, error) {
	path_ptr, err := windows.UTF16PtrFromString(exe_path)
	if err != nil {
		return false, nil, err
	}
	file_info := win_wintrust_file_info{
		cb_struct:       uint32(unsafe.Sizeof(win_wintrust_file_info{})),
		pcwsz_file_path: path_ptr,
		h_file:          file_handle,
	}
	wtd := win_wintrust_data{
		cb_struct:            uint32(unsafe.Sizeof(win_wintrust_data{})),
		dw_ui_choice:         ql_wtd_ui_none,
		fdw_revocation_check: ql_wtd_revoke_none,
		dw_union_choice:      ql_wtd_choice_file,
		p_file:               &file_info,
		dw_state_action:      ql_wtd_stateaction_verify,
		dw_prov_flags:        ql_wtd_revocation_check_none | ql_wtd_cache_only_url_retrieval,
	}
	invalid_hwnd := ^uintptr(0) // INVALID_HANDLE_VALUE
	status, _, _ := ql_proc_win_verify_trust.Call(
		invalid_hwnd,
		uintptr(unsafe.Pointer(&ql_wintrust_action_generic_v2)),
		uintptr(unsafe.Pointer(&wtd)),
	)
	// 始终关闭 WinVerifyTrust 状态数据，避免句柄泄漏。
	wtd.dw_state_action = ql_wtd_stateaction_close
	_, _, _ = ql_proc_win_verify_trust.Call(
		invalid_hwnd,
		uintptr(unsafe.Pointer(&ql_wintrust_action_generic_v2)),
		uintptr(unsafe.Pointer(&wtd)),
	)
	if status != 0 {
		return false, nil, syscall.Errno(status)
	}
	signers, err := extract_authenticode_signer_names(exe_path)
	if err != nil {
		return false, nil, err
	}
	return true, signers, nil
}

// extract_authenticode_signer_names 通过 CryptQueryObject 读取嵌入 PKCS7 签名者证书的 CN / O / SimpleDisplayName。
func extract_authenticode_signer_names(exe_path string) ([]string, error) {
	path_ptr, err := windows.UTF16PtrFromString(exe_path)
	if err != nil {
		return nil, err
	}
	var encoding, content_type, format_type uint32
	var cert_store, crypt_msg uintptr
	r1, _, call_err := ql_proc_crypt_query_object.Call(
		uintptr(ql_cert_query_object_file),
		uintptr(unsafe.Pointer(path_ptr)),
		uintptr(ql_cert_query_content_pkcs7_emb),
		uintptr(ql_cert_query_format_binary),
		0,
		uintptr(unsafe.Pointer(&encoding)),
		uintptr(unsafe.Pointer(&content_type)),
		uintptr(unsafe.Pointer(&format_type)),
		uintptr(unsafe.Pointer(&cert_store)),
		uintptr(unsafe.Pointer(&crypt_msg)),
		0,
	)
	if r1 == 0 || cert_store == 0 || crypt_msg == 0 {
		if call_err != nil {
			return nil, call_err
		}
		return nil, errors.New("CryptQueryObject failed")
	}
	defer ql_proc_cert_close_store.Call(cert_store, 0)
	defer ql_proc_crypt_msg_close.Call(crypt_msg)

	var signer_info_size uint32
	ok, _, _ := ql_proc_crypt_msg_get_param.Call(
		crypt_msg,
		uintptr(ql_cmsg_signer_info_param),
		0,
		0,
		uintptr(unsafe.Pointer(&signer_info_size)),
	)
	if ok == 0 || signer_info_size < uint32(unsafe.Sizeof(win_cmsg_signer_info{})) {
		return nil, errors.New("CryptMsgGetParam size query failed")
	}
	buf := make([]byte, signer_info_size)
	ok, _, _ = ql_proc_crypt_msg_get_param.Call(
		crypt_msg,
		uintptr(ql_cmsg_signer_info_param),
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&signer_info_size)),
	)
	if ok == 0 {
		return nil, errors.New("CryptMsgGetParam read failed")
	}
	signer_info := (*win_cmsg_signer_info)(unsafe.Pointer(&buf[0]))
	lookup := win_cert_info_lookup{
		issuer:        signer_info.issuer,
		serial_number: signer_info.serial_number,
	}
	cert_ctx, _, _ := ql_proc_cert_find_in_store.Call(
		cert_store,
		uintptr(ql_x509_asn_encoding|ql_pkcs_7_asn_encoding),
		0,
		uintptr(ql_cert_find_subject_cert),
		uintptr(unsafe.Pointer(&lookup)),
		0,
	)
	if cert_ctx == 0 {
		return nil, errors.New("CertFindCertificateInStore failed")
	}
	defer ql_proc_cert_free_context.Call(cert_ctx)

	var names []string
	for _, oid := range []string{"2.5.4.3", "2.5.4.10"} { // CN, O
		if val := query_cert_attr_string(cert_ctx, oid); val != "" {
			names = append(names, val)
		}
	}
	if simple := query_cert_simple_name(cert_ctx); simple != "" {
		names = append(names, simple)
	}
	if len(names) == 0 {
		return nil, errors.New("no signer subject name found")
	}
	return names, nil
}

func query_cert_attr_string(cert_ctx uintptr, oid string) string {
	oid_bytes := append([]byte(oid), 0)
	n, _, _ := ql_proc_cert_get_name_string.Call(
		cert_ctx,
		uintptr(ql_cert_name_attr_type),
		0,
		uintptr(unsafe.Pointer(&oid_bytes[0])),
		0,
		0,
	)
	if n <= 1 {
		return ""
	}
	out := make([]uint16, n)
	n2, _, _ := ql_proc_cert_get_name_string.Call(
		cert_ctx,
		uintptr(ql_cert_name_attr_type),
		0,
		uintptr(unsafe.Pointer(&oid_bytes[0])),
		uintptr(unsafe.Pointer(&out[0])),
		uintptr(len(out)),
	)
	if n2 <= 1 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(out))
}

func query_cert_simple_name(cert_ctx uintptr) string {
	n, _, _ := ql_proc_cert_get_name_string.Call(
		cert_ctx,
		uintptr(ql_cert_name_simple_display_type),
		0,
		0,
		0,
		0,
	)
	if n <= 1 {
		return ""
	}
	out := make([]uint16, n)
	n2, _, _ := ql_proc_cert_get_name_string.Call(
		cert_ctx,
		uintptr(ql_cert_name_simple_display_type),
		0,
		0,
		uintptr(unsafe.Pointer(&out[0])),
		uintptr(len(out)),
	)
	if n2 <= 1 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(out))
}

// windows_handle_signature_verifier 使用指定已锁定句柄校验 Authenticode 签名。
type windows_handle_signature_verifier struct {
	handle windows.Handle
}

func (v windows_handle_signature_verifier) verify_file_signature(exe_path string) (bool, []string, error) {
	return verify_authenticode_handle(exe_path, v.handle)
}
