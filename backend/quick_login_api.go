package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// quick_login_controller 管理全局快捷登录配置存储与当前运行中的状态机实例（同时仅允许一个任务）。
type quick_login_controller struct {
	mu               sync.Mutex
	store            *quick_login_store
	next_run_id      uint64
	active_cancel    context.CancelFunc
	active_fsm       *quick_login_fsm
	last_status      quick_login_status
	platform_factory func(*app) quick_login_platform
	timeouts         quick_login_timeouts
}

func new_quick_login_controller(storage *localStore) *quick_login_controller {
	return &quick_login_controller{
		store: load_quick_login_store(storage),
		last_status: quick_login_status{
			Stage: ql_stage_idle,
		},
		timeouts: default_quick_login_timeouts(),
	}
}

// ensure_quick_login 懒初始化应用级快捷登录控制器，兼容测试中直接构造 &app{} 的场景。
func (a *app) ensure_quick_login() *quick_login_controller {
	a.quick_login_once.Do(func() {
		if a.quick_login == nil {
			a.quick_login = new_quick_login_controller(a.storage)
		}
	})
	return a.quick_login
}

// handle_quick_login_config 处理 GET/POST /api/quick-login/config（脱敏读取与保存配置）。
func (a *app) handle_quick_login_config(w http.ResponseWriter, r *http.Request) {
	ctrl := a.ensure_quick_login()
	switch r.Method {
	case http.MethodGet:
		respondJSON(w, ctrl.store.public_config())
		return
	case http.MethodPost:
		var req quick_login_save_request
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, "快捷登录配置请求格式无效", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "快捷登录配置请求格式无效", http.StatusBadRequest)
			return
		}
		cfg, err := ctrl.store.save_config(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.recordDiagnostic(map[string]any{
			"event":          "quick_login_config_saved",
			"mode":           cfg.Mode,
			"has_credential": cfg.HasCredential,
			"server_id":      cfg.TargetServerID,
		})
		respondJSON(w, cfg)
		return
	default:
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
	}
}

// handle_quick_login_credentials 处理 DELETE /api/quick-login/credentials（彻底销毁本机加密凭据）。
func (a *app) handle_quick_login_credentials(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
		return
	}
	ctrl := a.ensure_quick_login()
	ctrl.cancel_active()
	cfg, err := ctrl.store.clear_credentials()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.recordDiagnostic(map[string]any{
		"event":          "quick_login_credentials_cleared",
		"has_credential": cfg.HasCredential,
	})
	respondJSON(w, cfg)
}

// handle_quick_login_start 处理 POST /api/quick-login/start，启动异步快捷登录状态机。
func (a *app) handle_quick_login_start(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
		return
	}
	if a.licenseSideEffect(r.Context()) != nil {
		http.Error(w, "软件授权已失效", http.StatusForbidden)
		return
	}
	// 请求体若非空仅允许空 JSON 对象 {}，拒绝任何额外字段（防误传明文凭据至此接口）。
	body_bytes, read_err := io.ReadAll(io.LimitReader(r.Body, 512))
	if read_err != nil {
		http.Error(w, "启动请求无效", http.StatusBadRequest)
		return
	}
	if len(body_bytes) > 0 {
		var empty struct{}
		dec := json.NewDecoder(io.NopCloser(json_bytes_reader(body_bytes)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&empty); err != nil && err != io.EOF {
			http.Error(w, "启动请求格式无效", http.StatusBadRequest)
			return
		}
	}

	ctrl := a.ensure_quick_login()
	status, err := ctrl.start(a)
	if err != nil {
		if err == err_quick_login_busy {
			respondJSON(w, status)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	respondJSON(w, status)
}

// handle_quick_login_cancel 处理 POST /api/quick-login/cancel，取消正在进行的快捷登录。
func (a *app) handle_quick_login_cancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
		return
	}
	ctrl := a.ensure_quick_login()
	status := ctrl.cancel_active()
	respondJSON(w, status)
}

// handle_quick_login_status 处理 GET /api/quick-login/status，返回当前脱敏执行状态。
func (a *app) handle_quick_login_status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
		return
	}
	ctrl := a.ensure_quick_login()
	respondJSON(w, ctrl.current_status())
}

func (c *quick_login_controller) start(a *app) (quick_login_status, error) {
	c.mu.Lock()
	if c.active_fsm != nil {
		st := c.active_fsm.snapshot()
		if st.Active {
			c.mu.Unlock()
			return st, err_quick_login_busy
		}
	}
	c.mu.Unlock()

	secret, target_server, err := c.store.load_secret_for_run()
	if err != nil {
		return quick_login_status{}, err
	}

	c.mu.Lock()
	// 双重检查避免并发 start 竞态
	if c.active_fsm != nil && c.active_fsm.snapshot().Active {
		st := c.active_fsm.snapshot()
		c.mu.Unlock()
		secret.clear_all()
		return st, err_quick_login_busy
	}
	c.next_run_id++
	run_id := c.next_run_id
	var platform quick_login_platform
	if c.platform_factory != nil {
		platform = c.platform_factory(a)
	} else {
		platform = new_native_quick_login_platform(a)
	}
	timeouts := c.timeouts
	run_ctx, cancel := context.WithCancel(context.Background())

	fsm := new_quick_login_fsm(
		run_id,
		platform,
		target_server,
		timeouts,
		func(st quick_login_status) {
			c.mu.Lock()
			if c.active_fsm == nil || c.active_fsm.run_id == st.RunID {
				c.last_status = st
			}
			c.mu.Unlock()
		},
		func(ev map[string]any) {
			a.recordDiagnostic(ev)
		},
	)
	c.active_fsm = fsm
	c.active_cancel = cancel
	initial := fsm.snapshot()
	c.last_status = initial
	c.mu.Unlock()

	// 严格使用带 recoverPanic 的后台协程（满足 R175 协程保护护栏），并在结束时关闭平台资源与清零凭据。
	go func() {
		defer recoverPanic("quick_login.run")
		defer cancel()
		defer func() {
			if closer, ok := platform.(interface{ close() }); ok {
				closer.close()
			}
		}()
		final_status := fsm.run(run_ctx, secret)
		c.mu.Lock()
		if c.active_fsm == fsm {
			c.active_fsm = nil
			c.active_cancel = nil
		}
		c.last_status = final_status
		c.mu.Unlock()
	}()

	return initial, nil
}

func (c *quick_login_controller) cancel_active() quick_login_status {
	c.mu.Lock()
	cancel := c.active_cancel
	fsm := c.active_fsm
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if fsm != nil {
		st := fsm.snapshot()
		if st.Active {
			st.Active = false
			st.CanCancel = false
			st.Finished = true
			st.Success = false
			st.Stage = ql_stage_cancelled
			st.Message = "已取消快捷登录"
		}
		return st
	}
	return c.current_status()
}

func (c *quick_login_controller) current_status() quick_login_status {
	c.mu.Lock()
	fsm := c.active_fsm
	last := c.last_status
	c.mu.Unlock()
	if fsm != nil {
		return fsm.snapshot()
	}
	return last
}

// json_bytes_reader 将字节切片包装为 io.Reader，避免为极小请求额外引入新辅助。
func json_bytes_reader(raw []byte) io.Reader {
	return &slice_byte_reader{data: raw}
}

type slice_byte_reader struct {
	data []byte
	pos  int
}

func (r *slice_byte_reader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
