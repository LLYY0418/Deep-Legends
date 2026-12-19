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
	mu                     sync.Mutex
	store                  *quick_login_store
	next_run_id            uint64
	starting               bool
	active_cancel          context.CancelFunc
	active_cancel_run_id   uint64
	active_fsm             *quick_login_fsm
	last_status            quick_login_status
	platform_factory       func(*app) quick_login_platform
	timeouts               quick_login_timeouts
	on_before_handoff_lock func()
	on_run_defer_done      func(run_id uint64)
	on_ensure_helper_task  func(context.Context) (bool, error)
	on_delete_helper_task  func(context.Context) (bool, error)
}

func (c *quick_login_controller) ensure_helper_task(ctx context.Context) {
	c.mu.Lock()
	fn := c.on_ensure_helper_task
	c.mu.Unlock()
	if fn != nil {
		_, _ = fn(ctx)
		return
	}
	_, _ = ensure_native_quick_login_helper_task(ctx)
}

func (c *quick_login_controller) delete_helper_task(ctx context.Context) {
	c.mu.Lock()
	fn := c.on_delete_helper_task
	c.mu.Unlock()
	if fn != nil {
		_, _ = fn(ctx)
		return
	}
	_, _ = delete_native_quick_login_helper_task(ctx)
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
		prev_mode := ctrl.store.public_config().Mode
		cfg, err := ctrl.store.save_config(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// 首次开启快捷登录时触发一次提权计划任务注册；关闭快捷登录开关时删除计划任务（拒绝 UAC 均静默）。
		if cfg.Mode == quick_login_mode_auto && prev_mode != quick_login_mode_auto {
			ctrl.ensure_helper_task(r.Context())
		} else if cfg.Mode != quick_login_mode_auto && prev_mode == quick_login_mode_auto {
			ctrl.delete_helper_task(r.Context())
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

// handle_quick_login_credentials 处理 GET /api/quick-login/credentials（设置页编辑弹窗读取本机明文预填）
// 与 DELETE /api/quick-login/credentials（彻底销毁本机加密凭据）。
func (a *app) handle_quick_login_credentials(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.handle_quick_login_credentials_reveal(w)
		return
	}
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
	ctrl.delete_helper_task(r.Context())
	a.recordDiagnostic(map[string]any{
		"event":          "quick_login_credentials_cleared",
		"has_credential": cfg.HasCredential,
	})
	respondJSON(w, cfg)
}

// handle_quick_login_credentials_reveal 返回本机解密后的账号与密码，仅经本地令牌鉴权访问；
// 响应禁止缓存，诊断只记录 has_account 布尔，绝不写入账号或密码。
func (a *app) handle_quick_login_credentials_reveal(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	view, err := a.ensure_quick_login().store.reveal_credentials()
	if err != nil {
		a.recordDiagnostic(map[string]any{
			"event":       "quick_login_credentials_reveal_failed",
			"has_account": false,
		})
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	respondJSON(w, view)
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

// start_quick_login_init_worker 启动需同步等待初始化结果的后台工作协程；
// 通过 defer close(init_done) 与 defer recoverPanic 保证初始化阶段发生 panic 时调用方绝不永久死锁。
func start_quick_login_init_worker(panic_site string, worker func(signal_ready func(bool))) bool {
	init_done := make(chan bool, 1)
	var ready_once sync.Once
	signal_ready := func(ok bool) {
		ready_once.Do(func() {
			init_done <- ok
		})
	}
	go func() {
		defer close(init_done)
		defer recoverPanic(panic_site)
		worker(signal_ready)
	}()
	ok, received := <-init_done
	return received && ok
}

func (c *quick_login_controller) start(a *app) (quick_login_status, error) {
	c.mu.Lock()
	if c.starting {
		st := c.last_status
		c.mu.Unlock()
		return st, err_quick_login_busy
	}
	prev_status := c.last_status
	if c.active_fsm != nil {
		st := c.active_fsm.snapshot()
		if st.Active {
			c.mu.Unlock()
			return st, err_quick_login_busy
		}
		// 清理尚未由旧协程 defer 摘除的非活跃旧实例，避免并发查询误读旧终态，并以旧终态作为失败回滚快照。
		prev_status = st
		c.active_fsm = nil
	}
	// 先在锁内预占启动槽并写入 launching/Active:true 快照，把耗时的凭据解密与平台/OCR 初始化完全移出 c.mu。
	c.starting = true
	c.next_run_id++
	run_id := c.next_run_id
	run_ctx, cancel := context.WithCancel(context.Background())
	c.active_cancel = cancel
	c.active_cancel_run_id = run_id
	c.last_status = quick_login_status{
		RunID:     run_id,
		Active:    true,
		Stage:     ql_stage_launching,
		Message:   "正在启动国服客户端…",
		CanCancel: true,
	}
	factory := c.platform_factory
	timeouts := c.timeouts
	before_handoff_lock := c.on_before_handoff_lock
	c.mu.Unlock()

	handed_off := false
	cancelled_before_handoff := false
	var secret *quick_login_secret_bytes
	var platform quick_login_platform
	defer func() {
		if handed_off {
			return
		}
		cancel()
		if secret != nil {
			secret.clear_all()
		}
		if closer, ok := platform.(interface{ close() }); ok {
			closer.close()
		}
		c.mu.Lock()
		if c.active_cancel_run_id == run_id {
			c.starting = false
			c.active_cancel = nil
			c.active_cancel_run_id = 0
			if !cancelled_before_handoff && c.active_fsm == nil {
				c.last_status = prev_status
			}
		}
		c.mu.Unlock()
	}()

	loaded_secret, target_server, err := c.store.load_secret_for_run()
	if err != nil {
		return quick_login_status{}, err
	}
	secret = loaded_secret

	if run_ctx.Err() != nil {
		cancelled_before_handoff = true
		st := quick_login_status{
			RunID:          run_id,
			Stage:          ql_stage_cancelled,
			Message:        "已取消快捷登录",
			Finished:       true,
			Active:         false,
			CanCancel:      false,
			TargetServerID: target_server.ID,
		}
		c.mu.Lock()
		if c.active_cancel_run_id == run_id {
			c.last_status = st
		}
		c.mu.Unlock()
		return st, nil
	}

	if factory != nil {
		platform = factory(a)
	} else {
		platform = new_native_quick_login_platform(a)
	}

	if run_ctx.Err() != nil {
		cancelled_before_handoff = true
		st := quick_login_status{
			RunID:          run_id,
			Stage:          ql_stage_cancelled,
			Message:        "已取消快捷登录",
			Finished:       true,
			Active:         false,
			CanCancel:      false,
			TargetServerID: target_server.ID,
		}
		c.mu.Lock()
		if c.active_cancel_run_id == run_id {
			c.last_status = st
		}
		c.mu.Unlock()
		return st, nil
	}

	var fsm *quick_login_fsm
	fsm = new_quick_login_fsm(
		run_id,
		platform,
		target_server,
		timeouts,
		func(st quick_login_status) {
			c.mu.Lock()
			// 仅当该实例仍是当前活跃实例时才回写 last_status，防止过期协程覆盖新任务状态。
			if c.active_fsm == fsm {
				c.last_status = st
			}
			c.mu.Unlock()
		},
		func(ev map[string]any) {
			a.recordDiagnostic(ev)
		},
	)

	if before_handoff_lock != nil {
		before_handoff_lock()
	}
	c.mu.Lock()
	// 交接拿锁后再次核查取消信号：若在拿锁窗口内已被取消，直接返回已取消且绝不拉起后台协程。
	if run_ctx.Err() != nil {
		cancelled_before_handoff = true
		st := quick_login_status{
			RunID:          run_id,
			Stage:          ql_stage_cancelled,
			Message:        "已取消快捷登录",
			Finished:       true,
			Active:         false,
			CanCancel:      false,
			TargetServerID: target_server.ID,
		}
		if c.active_cancel_run_id == run_id {
			c.last_status = st
		}
		c.mu.Unlock()
		return st, nil
	}
	c.starting = false
	c.active_fsm = fsm
	c.active_cancel = cancel
	c.active_cancel_run_id = run_id
	initial := fsm.snapshot()
	c.last_status = initial
	defer_done_cb := c.on_run_defer_done
	handed_off = true
	c.mu.Unlock()

	// 严格使用带 recoverPanic 的后台协程（满足 R175 协程保护护栏）；
	// 终态回写、active_fsm 清理、凭据清零与平台释放全部置于 defer，且只清属于本 run_id 的 cancel。
	go func() {
		completed := false
		var final_status quick_login_status
		defer func() {
			cancel()
			secret.clear_all()
			if closer, ok := platform.(interface{ close() }); ok {
				closer.close()
			}
			c.mu.Lock()
			if c.active_fsm == fsm {
				if !completed {
					st := fsm.snapshot()
					st.Active = false
					st.CanCancel = false
					st.Finished = true
					st.Success = false
					st.Stage = ql_stage_failed
					st.Message = "快捷登录运行异常，请手动完成登录"
					final_status = st
				}
				c.last_status = final_status
				c.active_fsm = nil
			}
			if c.active_cancel_run_id == run_id {
				c.active_cancel = nil
				c.active_cancel_run_id = 0
			}
			c.mu.Unlock()
			if defer_done_cb != nil {
				defer_done_cb(run_id)
			}
		}()
		defer recoverPanic("quick_login.run")
		final_status = fsm.run(run_ctx, secret)
		completed = true
	}()

	return initial, nil
}

func (c *quick_login_controller) cancel_active() quick_login_status {
	c.mu.Lock()
	cancel := c.active_cancel
	fsm := c.active_fsm
	starting := c.starting
	last := c.last_status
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
	if starting && cancel != nil && last.Active {
		last.Active = false
		last.CanCancel = false
		last.Finished = true
		last.Success = false
		last.Stage = ql_stage_cancelled
		last.Message = "已取消快捷登录"
		return last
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
