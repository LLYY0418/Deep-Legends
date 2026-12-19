package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// 非敏感快捷登录偏好文件（模式、目标大区、脱敏账号提示），位于本地存储根目录。
	quick_login_config_file = "quick-login-config.json"
	// 加密凭据文件（Windows DPAPI + 独立附加熵，0600 原子写），绝不进入诊断/日志/导出。
	quick_login_cred_file = "quick-login-cred.dat"
	// 加密凭据文件体积上限（4 KiB），防异常膨胀或符号链接攻击。
	quick_login_cred_max_bytes = 4096
	// 配置模式常量。
	quick_login_mode_unset  = "unset"
	quick_login_mode_manual = "manual"
	quick_login_mode_auto   = "auto"
)

// quick_login_persisted_config 保存非敏感偏好，不含有任何明文账号或密码。
type quick_login_persisted_config struct {
	Mode           string `json:"mode"`
	TargetServerID string `json:"target_server_id,omitempty"`
	AccountMasked  string `json:"account_masked,omitempty"`
	HasCredential  bool   `json:"has_credential"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// quick_login_public_config 返回给前端展示的脱敏配置视图，严禁含明文 QQ 号或密码。
type quick_login_public_config struct {
	Mode             string               `json:"mode"`
	Enabled          bool                 `json:"enabled"`
	HasCredential    bool                 `json:"has_credential"`
	HasPassword      bool                 `json:"has_password"`
	AccountMasked    string               `json:"account_masked"`
	TargetServerID   string               `json:"target_server_id"`
	TargetServerName string               `json:"target_server_name"`
	Servers          []quick_login_server `json:"servers"`
}

// quick_login_secret_payload 仅用于加解密编解码，明文结构体不在内存中长期留存。
type quick_login_secret_payload struct {
	Version  int    `json:"v"`
	Account  string `json:"a"`
	Password string `json:"p"`
}

// quick_login_secret_bytes 为执行期一次性解密得到的临时字节切片，调用方必须在 defer 中调用 clear_all()。
type quick_login_secret_bytes struct {
	account  []byte
	password []byte
}

// clear_all 立刻清零内存中的明文账号与密码字节切片。
func (s *quick_login_secret_bytes) clear_all() {
	if s == nil {
		return
	}
	clear(s.account)
	clear(s.password)
	s.account = nil
	s.password = nil
}

// quick_login_store 管理快捷登录配置与本机加密凭据，不在结构体中常驻任何明文凭据。
type quick_login_store struct {
	mu      sync.Mutex
	storage *localStore
	config  quick_login_persisted_config
}

// load_quick_login_store 初始化快捷登录存储，仅加载非敏感配置并校验凭据文件是否存在。
func load_quick_login_store(storage *localStore) *quick_login_store {
	out := &quick_login_store{
		storage: storage,
		config:  quick_login_persisted_config{Mode: quick_login_mode_unset},
	}
	if storage == nil {
		return out
	}
	cfg_path := filepath.Join(storage.root, quick_login_config_file)
	if info, err := os.Lstat(cfg_path); err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && info.Size() <= quick_login_cred_max_bytes {
		if raw, read_err := os.ReadFile(cfg_path); read_err == nil {
			var parsed quick_login_persisted_config
			if json.Unmarshal(raw, &parsed) == nil {
				out.config = normalize_quick_login_persisted_config(parsed)
			}
		}
	}
	out.config.HasCredential = quick_login_cred_file_valid(storage)
	if !out.config.HasCredential {
		out.config.AccountMasked = ""
		if out.config.Mode == quick_login_mode_auto {
			out.config.Mode = quick_login_mode_manual
		}
	}
	return out
}

func normalize_quick_login_persisted_config(cfg quick_login_persisted_config) quick_login_persisted_config {
	switch cfg.Mode {
	case quick_login_mode_auto, quick_login_mode_manual, quick_login_mode_unset:
	default:
		cfg.Mode = quick_login_mode_unset
	}
	if cfg.TargetServerID != "" {
		if srv, ok := find_quick_login_server(cfg.TargetServerID); ok {
			cfg.TargetServerID = srv.ID
		} else {
			cfg.TargetServerID = ""
		}
	}
	if len(cfg.AccountMasked) > 32 {
		cfg.AccountMasked = ""
	}
	return cfg
}

// quick_login_cred_file_valid 使用 os.Lstat 校验凭据文件是可信常规非符号链接文件且体积在 4 KiB 以内。
func quick_login_cred_file_valid(storage *localStore) bool {
	if storage == nil {
		return false
	}
	path := filepath.Join(storage.root, quick_login_cred_file)
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && info.Size() > 0 && info.Size() <= quick_login_cred_max_bytes
}

// mask_qq_account 对 QQ 账号做脱敏掩码（仅保留首2位与尾2位，绝不暴露完整号码）。
func mask_qq_account(account string) string {
	trimmed := strings.TrimSpace(account)
	n := len(trimmed)
	if n == 0 {
		return ""
	}
	if n <= 4 {
		return strings.Repeat("*", n)
	}
	return trimmed[:2] + strings.Repeat("*", n-4) + trimmed[n-2:]
}

// validate_qq_account 校验 QQ 账号为 5–12 位纯数字。
func validate_qq_account(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if len(cleaned) < 5 || len(cleaned) > 12 {
		return "", errors.New("请输入 5 到 12 位 QQ 账号")
	}
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] < '0' || cleaned[i] > '9' {
			return "", errors.New("QQ 账号只能包含数字")
		}
	}
	return cleaned, nil
}

// validate_qq_password 校验密码长度合法且不含控制换行符。
func validate_qq_password(raw string) error {
	if raw == "" {
		return errors.New("请输入 QQ 密码")
	}
	if len(raw) > 128 || strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("QQ 密码格式无效")
	}
	return nil
}

// public_config 返回供界面展示的脱敏配置快照。
func (s *quick_login_store) public_config() quick_login_public_config {
	s.mu.Lock()
	defer s.mu.Unlock()
	has_cred := quick_login_cred_file_valid(s.storage)
	s.config.HasCredential = has_cred
	if !has_cred {
		s.config.AccountMasked = ""
		if s.config.Mode == quick_login_mode_auto {
			s.config.Mode = quick_login_mode_manual
		}
	}
	server_name := ""
	if srv, ok := find_quick_login_server(s.config.TargetServerID); ok {
		server_name = srv.Name
	}
	return quick_login_public_config{
		Mode:             s.config.Mode,
		Enabled:          s.config.Mode == quick_login_mode_auto && has_cred && server_name != "",
		HasCredential:    has_cred,
		HasPassword:      has_cred,
		AccountMasked:    s.config.AccountMasked,
		TargetServerID:   s.config.TargetServerID,
		TargetServerName: server_name,
		Servers:          all_quick_login_servers(),
	}
}

// quick_login_save_request 为保存快捷登录配置请求结构。
type quick_login_save_request struct {
	Mode           string `json:"mode"`
	Account        string `json:"account"`
	Password       string `json:"password"`
	KeepPassword   bool   `json:"keep_password"`
	TargetServerID string `json:"target_server_id"`
}

// save_config 根据用户选择保存模式、大区和可选本机加密凭据。
// 当 mode=="manual"（选择「自己登录」）时绝不创建凭据文件。
func (s *quick_login_store) save_config(req quick_login_save_request) (quick_login_public_config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storage == nil {
		return quick_login_public_config{}, errors.New("本地存储不可用")
	}
	mode := strings.TrimSpace(req.Mode)
	switch mode {
	case quick_login_mode_manual:
		s.config.Mode = quick_login_mode_manual
		if req.TargetServerID != "" {
			if srv, ok := find_quick_login_server(req.TargetServerID); ok {
				s.config.TargetServerID = srv.ID
			}
		}
		s.config.HasCredential = quick_login_cred_file_valid(s.storage)
		if !s.config.HasCredential {
			s.config.AccountMasked = ""
		}
		s.config.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := s.write_config_locked(); err != nil {
			return quick_login_public_config{}, err
		}
		return s.public_config_locked(), nil

	case quick_login_mode_auto:
		srv, ok := find_quick_login_server(req.TargetServerID)
		if !ok {
			return quick_login_public_config{}, errors.New("请选择目标大区")
		}
		// 检查是否沿用已有凭据（修改大区或重新开启开关，或仅改账号/保留原密码）
		has_existing := quick_login_cred_file_valid(s.storage)
		trimmed_account := strings.TrimSpace(req.Account)
		password_value := req.Password

		// 场景 1：仅切换大区或重新开启开关（未重新提交账号与密码，要求本机已有有效凭据）
		if trimmed_account == "" && password_value == "" && req.KeepPassword && has_existing {
			s.config.Mode = quick_login_mode_auto
			s.config.TargetServerID = srv.ID
			s.config.HasCredential = true
			s.config.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			if err := s.write_config_locked(); err != nil {
				return quick_login_public_config{}, err
			}
			return s.public_config_locked(), nil
		}

		// 场景 2：写入新账号/新密码（或保留旧密码仅更新账号）
		var existing_secret *quick_login_secret_bytes
		if req.KeepPassword && password_value == "" && has_existing {
			loaded, load_err := s.load_secret_locked()
			if load_err != nil {
				return quick_login_public_config{}, errors.New("已保存的凭据无法读取，请重新输入密码")
			}
			existing_secret = loaded
			defer existing_secret.clear_all()
			if trimmed_account == "" {
				trimmed_account = string(existing_secret.account)
			}
			password_value = string(existing_secret.password)
		}

		valid_account, err := validate_qq_account(trimmed_account)
		if err != nil {
			return quick_login_public_config{}, err
		}
		if err := validate_qq_password(password_value); err != nil {
			return quick_login_public_config{}, err
		}
		if err := s.write_secret_locked(valid_account, password_value); err != nil {
			return quick_login_public_config{}, err
		}
		s.config.Mode = quick_login_mode_auto
		s.config.TargetServerID = srv.ID
		s.config.AccountMasked = mask_qq_account(valid_account)
		s.config.HasCredential = true
		s.config.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := s.write_config_locked(); err != nil {
			return quick_login_public_config{}, err
		}
		return s.public_config_locked(), nil

	default:
		return quick_login_public_config{}, errors.New("无效的快捷登录模式")
	}
}

// clear_credentials 删除本机加密凭据文件并关闭快捷登录（保留目标大区以便后续重新开启时少选一次）。
func (s *quick_login_store) clear_credentials() (quick_login_public_config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storage == nil {
		return quick_login_public_config{}, errors.New("本地存储不可用")
	}
	cred_path := filepath.Join(s.storage.root, quick_login_cred_file)
	if info, err := os.Lstat(cred_path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return quick_login_public_config{}, errors.New("凭据文件路径异常")
		}
		if rm_err := os.Remove(cred_path); rm_err != nil && !os.IsNotExist(rm_err) {
			return quick_login_public_config{}, errors.New("清除凭据失败")
		}
	}
	s.config.HasCredential = false
	s.config.AccountMasked = ""
	if s.config.Mode == quick_login_mode_auto {
		s.config.Mode = quick_login_mode_manual
	}
	s.config.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.write_config_locked(); err != nil {
		return quick_login_public_config{}, err
	}
	return s.public_config_locked(), nil
}

// load_secret_for_run 执行快捷登录时一次性解密读取凭据字节切片，调用方必须立刻 defer clear_all()。
func (s *quick_login_store) load_secret_for_run() (*quick_login_secret_bytes, quick_login_server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storage == nil {
		return nil, quick_login_server{}, errors.New("本地存储不可用")
	}
	if s.config.Mode != quick_login_mode_auto {
		return nil, quick_login_server{}, errors.New("快捷登录未开启")
	}
	srv, ok := find_quick_login_server(s.config.TargetServerID)
	if !ok {
		return nil, quick_login_server{}, errors.New("尚未选择目标大区")
	}
	secret, err := s.load_secret_locked()
	if err != nil {
		return nil, quick_login_server{}, err
	}
	return secret, srv, nil
}

func (s *quick_login_store) write_config_locked() error {
	raw, err := json.Marshal(s.config)
	if err != nil {
		return errors.New("快捷登录配置保存失败")
	}
	if err := writeLocalStoreFile(s.storage, quick_login_config_file, raw); err != nil {
		return errors.New("快捷登录配置保存失败")
	}
	return nil
}

func (s *quick_login_store) write_secret_locked(account, password string) error {
	plain, err := json.Marshal(quick_login_secret_payload{
		Version:  1,
		Account:  account,
		Password: password,
	})
	if err != nil {
		return errors.New("凭据保存失败")
	}
	defer clear(plain)
	cipher, err := protect_quick_login_secret(plain)
	if err != nil {
		return errors.New("凭据加密保存失败")
	}
	if len(cipher) > quick_login_cred_max_bytes {
		return errors.New("凭据体积超出安全上限")
	}
	cred_path := filepath.Join(s.storage.root, quick_login_cred_file)
	if info, stat_err := os.Lstat(cred_path); stat_err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("凭据文件路径异常")
	}
	if err := writeLocalStoreFile(s.storage, quick_login_cred_file, cipher); err != nil {
		return errors.New("凭据写入失败")
	}
	return nil
}

func (s *quick_login_store) load_secret_locked() (*quick_login_secret_bytes, error) {
	cred_path := filepath.Join(s.storage.root, quick_login_cred_file)
	info, err := os.Lstat(cred_path)
	if err != nil {
		return nil, errors.New("尚未保存快捷登录凭据")
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > quick_login_cred_max_bytes {
		return nil, errors.New("本机凭据文件不可信")
	}
	cipher, err := os.ReadFile(cred_path)
	if err != nil {
		return nil, errors.New("读取本机凭据失败")
	}
	plain, err := unprotect_quick_login_secret(cipher)
	if err != nil {
		return nil, errors.New("解密本机凭据失败，请在设置中重新保存")
	}
	defer clear(plain)
	var payload quick_login_secret_payload
	if err := json.Unmarshal(plain, &payload); err != nil || payload.Version != 1 {
		return nil, errors.New("本机凭据格式损坏，请在设置中重新保存")
	}
	if _, err := validate_qq_account(payload.Account); err != nil {
		return nil, errors.New("本机凭据内容无效")
	}
	if err := validate_qq_password(payload.Password); err != nil {
		return nil, errors.New("本机凭据内容无效")
	}
	return &quick_login_secret_bytes{
		account:  []byte(payload.Account),
		password: []byte(payload.Password),
	}, nil
}

func (s *quick_login_store) public_config_locked() quick_login_public_config {
	server_name := ""
	if srv, ok := find_quick_login_server(s.config.TargetServerID); ok {
		server_name = srv.Name
	}
	return quick_login_public_config{
		Mode:             s.config.Mode,
		Enabled:          s.config.Mode == quick_login_mode_auto && s.config.HasCredential && server_name != "",
		HasCredential:    s.config.HasCredential,
		HasPassword:      s.config.HasCredential,
		AccountMasked:    s.config.AccountMasked,
		TargetServerID:   s.config.TargetServerID,
		TargetServerName: server_name,
		Servers:          all_quick_login_servers(),
	}
}

// quick_login_credentials_view 仅供设置页编辑弹窗预填使用的本机明文视图，不得写入诊断、日志或导出。
type quick_login_credentials_view struct {
	HasCredential bool   `json:"has_credential"`
	Account       string `json:"account"`
	Password      string `json:"password"`
}

// reveal_credentials 一次性解密本机凭据供编辑弹窗预填；无凭据时返回 has_credential=false 且不报错。
func (s *quick_login_store) reveal_credentials() (quick_login_credentials_view, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storage == nil {
		return quick_login_credentials_view{}, errors.New("本地存储不可用")
	}
	if !quick_login_cred_file_valid(s.storage) {
		return quick_login_credentials_view{}, nil
	}
	secret, err := s.load_secret_locked()
	if err != nil {
		return quick_login_credentials_view{}, err
	}
	defer secret.clear_all()
	return quick_login_credentials_view{
		HasCredential: true,
		Account:       string(secret.account),
		Password:      string(secret.password),
	}, nil
}
