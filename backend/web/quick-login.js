(function (root, factory) {
  "use strict";
  const api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = api;
    return;
  }
  root.deepLegendsQuickLogin = api;
  root.deepLegendsSections?.register("quick-login", () => {});
})(typeof window === "undefined" ? globalThis : window, (root) => {
  "use strict";

  const poll_interval_ms = 500;
  let poll_timer = 0;
  let active_dialog = null;
  let active_dialog_finish = null;
  let dialog_open_seq = 0;
  let run_in_flight = false;
  let style_promise = null;
  let status_listener_bound = false;

  // 内置 29 大区兜底列表，仅在接口暂未返回列表时使用（与后端 quick_login_servers.go 保持一致）。
  const fallback_servers = [
    { id: "hn1", name: "艾欧尼亚", group: "电信", alliance: "独立大区", pinyin: "aioniya aony" },
    { id: "hn2", name: "祖安", group: "电信", alliance: "联盟一区", pinyin: "zuan za" },
    { id: "hn3", name: "诺克萨斯", group: "电信", alliance: "联盟二区", pinyin: "nuokesasi nkss" },
    { id: "hn4", name: "班德尔城", group: "电信", alliance: "联盟三区", pinyin: "bandeercheng bdec" },
    { id: "hn5", name: "皮尔特沃夫", group: "电信", alliance: "联盟一区", pinyin: "piertewofu petwf" },
    { id: "hn6", name: "战争学院", group: "电信", alliance: "联盟二区", pinyin: "zhanzhengxueyuan zzxy" },
    { id: "hn7", name: "巨神峰", group: "电信", alliance: "联盟一区", pinyin: "jushenfeng jsf" },
    { id: "hn8", name: "雷瑟守备", group: "电信", alliance: "联盟二区", pinyin: "leiseshoubei lssb" },
    { id: "hn9", name: "裁决之地", group: "电信", alliance: "联盟三区", pinyin: "caijuezhidi cjzd" },
    { id: "hn10", name: "黑色玫瑰", group: "电信", alliance: "独立大区", pinyin: "heisemeigui hsmg" },
    { id: "hn11", name: "暗影岛", group: "电信", alliance: "联盟二区", pinyin: "anyingdao ayd" },
    { id: "hn12", name: "钢铁烈阳", group: "电信", alliance: "联盟三区", pinyin: "gangtielieyang gtly" },
    { id: "hn13", name: "水晶之痕", group: "电信", alliance: "联盟三区", pinyin: "shuijingzhihen sjzh" },
    { id: "hn14", name: "均衡教派", group: "电信", alliance: "联盟一区", pinyin: "junhengjiaopai jhjp" },
    { id: "hn15", name: "影流", group: "电信", alliance: "联盟一区", pinyin: "yingliu yl" },
    { id: "hn16", name: "守望之海", group: "电信", alliance: "联盟一区", pinyin: "shouwangzhihai swzh" },
    { id: "hn17", name: "征服之海", group: "电信", alliance: "联盟二区", pinyin: "zhengfuzhihai zfzh" },
    { id: "hn18", name: "卡拉曼达", group: "电信", alliance: "联盟二区", pinyin: "kalamanda klmd" },
    { id: "hn19", name: "皮城警备", group: "电信", alliance: "联盟三区", pinyin: "pichengjingbei pcjb" },
    { id: "wt1", name: "比尔吉沃特", group: "网通", alliance: "联盟四区", pinyin: "bierjiwote bejwt" },
    { id: "wt2", name: "德玛西亚", group: "网通", alliance: "联盟五区", pinyin: "demaxiya dmxy" },
    { id: "wt3", name: "弗雷尔卓德", group: "网通", alliance: "联盟四区", pinyin: "fuleierzhuode flezd" },
    { id: "wt4", name: "无畏先锋", group: "网通", alliance: "联盟五区", pinyin: "wuweixianfeng wwxf" },
    { id: "wt5", name: "恕瑞玛", group: "网通", alliance: "联盟五区", pinyin: "shuruima srm" },
    { id: "wt6", name: "扭曲丛林", group: "网通", alliance: "联盟四区", pinyin: "niuquconglin nqcl" },
    { id: "wt7", name: "巨龙之巢", group: "网通", alliance: "联盟五区", pinyin: "julongzhichao jlzc" },
    { id: "edu1", name: "教育网专区", group: "教育网", alliance: "联盟一区", pinyin: "jiaoyuwangzhuanqu jiaoyuwang jyw" },
    { id: "bg1", name: "男爵领域", group: "全网络", alliance: "联盟一区", pinyin: "nanjuelingyu njly" },
    { id: "bg2", name: "峡谷之巅", group: "全网络", alliance: "独立大区", pinyin: "xiaguzhidian xgzd" },
  ];

  function ensure_style() {
    if (style_promise) return style_promise;
    style_promise = Promise.resolve()
      .then(() => root.deepLegendsSections?.loadStyle?.("quick-login"))
      .catch(() => { style_promise = null; });
    return style_promise;
  }

  async function request_json(url, options = {}) {
    const fetch_fn = root.fetch;
    if (typeof fetch_fn !== "function") throw new Error("网络请求不可用");
    const response = await fetch_fn(url, {
      headers: { Accept: "application/json", ...(options.body ? { "Content-Type": "application/json" } : {}) },
      ...options,
    });
    if (!response.ok) {
      const err_text = (await response.text().catch(() => "")).trim();
      throw new Error(err_text || "操作失败");
    }
    if (response.status === 204) return null;
    return response.json();
  }

  function show_toast(text) {
    const doc = root.document;
    const node = doc?.getElementById("toast");
    if (!node || !text) return;
    node.textContent = text;
    node.hidden = false;
    clearTimeout(show_toast.timer);
    show_toast.timer = setTimeout(() => { node.hidden = true; }, 3200);
  }

  function populate_server_select(select_el, servers, selected_id) {
    const doc = select_el.ownerDocument;
    select_el.replaceChildren();
    const groups = new Map();
    for (const srv of servers) {
      const group_name = srv.group || "其他";
      if (!groups.has(group_name)) groups.set(group_name, []);
      groups.get(group_name).push(srv);
    }
    let matched_selected = false;
    for (const [group_name, items] of groups.entries()) {
      const optgroup = doc.createElement("optgroup");
      optgroup.label = group_name;
      for (const srv of items) {
        const option = doc.createElement("option");
        option.value = srv.id;
        option.textContent = srv.alliance ? `${srv.name}（${srv.alliance}）` : srv.name;
        if (srv.id === selected_id) {
          option.selected = true;
          matched_selected = true;
        }
        optgroup.append(option);
      }
      select_el.append(optgroup);
    }
    if (!matched_selected && servers.length > 0) {
      select_el.value = servers[0].id;
    }
  }

  // load_saved_credentials 从本机接口读取已保存的明文账号与密码，仅用于编辑弹窗预填；失败时返回 null 走留空保持原值。
  async function load_saved_credentials() {
    try {
      const creds = await request_json("/api/quick-login/credentials", { cache: "no-store" });
      if (!creds?.has_credential) return null;
      creds.account = String(creds.account || "");
      creds.password = String(creds.password || "");
      return creds;
    } catch (_) {
      return null;
    }
  }

  function notify_config_changed(cfg) {
    if (typeof root.dispatchEvent === "function" && typeof root.CustomEvent === "function") {
      root.dispatchEvent(new root.CustomEvent("deep-legends:quick-login-config-changed", { detail: cfg }));
    }
  }

  function bind_status_listener() {
    if (status_listener_bound || typeof root.addEventListener !== "function") return;
    status_listener_bound = true;
    root.addEventListener("deep-legends:status", (event) => {
      if (event?.detail?.connected) {
        stop_status_polling();
        remove_status_banner();
      }
    });
  }

  function stop_status_polling() {
    if (poll_timer) {
      clearTimeout(poll_timer);
      poll_timer = 0;
    }
  }

  function remove_status_banner() {
    const banner = root.document?.getElementById("quick_login_banner");
    if (banner) banner.remove();
  }

  function render_status_banner(st) {
    const doc = root.document;
    const launchpad = doc?.getElementById("client-launchpad");
    if (!launchpad || !st || st.stage === "idle" || st.stage === "cancelled_silent") {
      remove_status_banner();
      return;
    }
    let banner = doc.getElementById("quick_login_banner");
    if (!banner) {
      banner = doc.createElement("div");
      banner.id = "quick_login_banner";
      banner.setAttribute("role", "status");
      banner.setAttribute("aria-live", "polite");
      launchpad.append(banner);
    }
    const is_error = st.stage === "failed" || st.stage === "failed_auth";
    banner.className = "quick_login_banner" + (is_error ? " quick_login_banner_error" : st.needs_user_action ? " quick_login_banner_attention" : "");
    banner.replaceChildren();

    const text_span = doc.createElement("span");
    text_span.className = "quick_login_banner_text";
    text_span.textContent = st.message || "正在自动登录…";
    banner.append(text_span);

    if (st.can_cancel && st.active) {
      const cancel_btn = doc.createElement("button");
      cancel_btn.type = "button";
      cancel_btn.className = "text-button";
      cancel_btn.textContent = "取消自动登录";
      cancel_btn.addEventListener("click", async () => {
        cancel_btn.disabled = true;
        try {
          const cancelled_st = await request_json("/api/quick-login/cancel", { method: "POST" });
          stop_status_polling();
          render_status_banner(cancelled_st);
          setTimeout(() => remove_status_banner(), 1800);
        } catch (err) {
          cancel_btn.disabled = false;
          show_toast(err.message);
        }
      });
      banner.append(cancel_btn);
    }
  }

  function schedule_status_poll() {
    stop_status_polling();
    poll_timer = setTimeout(async () => {
      poll_timer = 0;
      try {
        const st = await request_json("/api/quick-login/status");
        render_status_banner(st);
        if (st?.active) {
          schedule_status_poll();
        } else if (st?.finished && st?.success) {
          show_toast("已进入游戏大厅");
          setTimeout(() => remove_status_banner(), 2200);
        }
      } catch (_) {
        // 短暂轮询失败时停止无限报错，避免界面刷屏
      }
    }, poll_interval_ms);
  }

  async function start_quick_login() {
    bind_status_listener();
    await ensure_style();
    const initial = await request_json("/api/quick-login/start", {
      method: "POST",
      body: JSON.stringify({}),
    });
    render_status_banner(initial);
    if (initial?.active) {
      schedule_status_poll();
    } else if (initial?.finished && initial?.success) {
      show_toast("已进入游戏大厅");
      setTimeout(() => remove_status_banner(), 2200);
    }
    return initial;
  }

  function create_eye_icon(doc, closed) {
    const svg = doc.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("class", closed ? "control-icon quick_login_eye_closed" : "control-icon quick_login_eye_open");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("aria-hidden", "true");
    const path = doc.createElementNS("http://www.w3.org/2000/svg", "path");
    path.setAttribute("d", closed
      ? "m3 3 18 18M10.6 5.1 12 5c6 0 10 7 10 7a23 23 0 0 1-3 3.6M6.5 6.5C3.6 8.5 2 12 2 12s4 7 10 7c2 0 3.8-.8 5.3-1.8M10 10a3 3 0 0 0 4 4"
      : "M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12Z");
    svg.append(path);
    if (!closed) {
      const circle = doc.createElementNS("http://www.w3.org/2000/svg", "circle");
      circle.setAttribute("cx", "12");
      circle.setAttribute("cy", "12");
      circle.setAttribute("r", "3");
      svg.append(circle);
    }
    return svg;
  }

  // open_config_dialog 弹出快捷登录配置框（支持首次弹窗「保存并登录 / 自己登录」以及设置页编辑模式）。
  async function open_config_dialog(options = {}) {
    const my_seq = ++dialog_open_seq;
    await ensure_style();
    const doc = root.document;
    if (!doc?.body) return { action: "cancel" };

    const cfg = options.config || await request_json("/api/quick-login/config");
    // 若在异步请求期间已有更新的弹窗打开请求抢占，直接取消本次旧请求，杜绝并发叠出双弹窗。
    if (my_seq !== dialog_open_seq) {
      return { action: "cancel" };
    }
    // 将清理旧弹窗延后到 await request_json 之后、new Promise 之前，避免并发请求交替创建双弹窗。
    if (typeof active_dialog_finish === "function") {
      active_dialog_finish({ action: "cancel" });
    } else if (active_dialog) {
      try { active_dialog.close(); } catch (_) {}
      active_dialog.remove();
      active_dialog = null;
    }

    const servers = Array.isArray(cfg?.servers) && cfg.servers.length ? cfg.servers : fallback_servers;
    const is_settings = Boolean(options.is_settings);
    const has_existing = Boolean(cfg?.has_credential);
    const saved_creds = has_existing ? await load_saved_credentials() : null;
    if (my_seq !== dialog_open_seq) {
      if (saved_creds) {
        saved_creds.account = "";
        saved_creds.password = "";
      }
      return { action: "cancel" };
    }

    return new Promise((resolve) => {
      let settled = false;
      const finish = (result) => {
        if (settled) return;
        settled = true;
        if (active_dialog_finish === finish) active_dialog_finish = null;
        // 无论提交、取消或关闭，立刻清空 DOM 中的明文账号与密码输入框内容
        account_input.value = "";
        password_input.value = "";
        if (dialog.open) {
          try { dialog.close(); } catch (_) {}
        }
        dialog.remove();
        if (active_dialog === dialog) active_dialog = null;
        resolve(result);
      };
      active_dialog_finish = finish;

      const dialog = doc.createElement("dialog");
      dialog.id = "quick_login_dialog";
      dialog.className = "quick_login_dialog";
      dialog.setAttribute("aria-labelledby", "quick_login_dialog_title");

      const form = doc.createElement("form");
      form.className = "quick_login_sheet";
      form.setAttribute("autocomplete", "off");

      const head = doc.createElement("header");
      head.className = "quick_login_head";
      const title = doc.createElement("h2");
      title.id = "quick_login_dialog_title";
      title.textContent = is_settings ? "国服快捷登录设置" : "国服快捷登录";
      const close_btn = doc.createElement("button");
      close_btn.type = "button";
      close_btn.className = "dialog-close-button control-icon-button";
      close_btn.setAttribute("aria-label", "关闭快捷登录窗口");
      close_btn.textContent = "×";
      close_btn.addEventListener("click", () => finish({ action: "cancel" }));
      head.append(title, close_btn);

      const body = doc.createElement("div");
      body.className = "quick_login_body";

      // QQ 账号输入
      const account_field = doc.createElement("label");
      account_field.className = "quick_login_field";
      const account_label = doc.createElement("span");
      account_label.className = "quick_login_label";
      account_label.textContent = "QQ 账号";
      const account_input = doc.createElement("input");
      account_input.id = "quick_login_account";
      account_input.className = "quick_login_input";
      account_input.type = "text";
      account_input.inputMode = "numeric";
      account_input.maxLength = 12;
      account_input.autocomplete = "off";
      account_input.spellcheck = false;
      account_input.placeholder = has_existing && !saved_creds && cfg.account_masked ? `已保存 ${cfg.account_masked}，留空保持不变` : "请输入 QQ 号";
      if (saved_creds) account_input.value = saved_creds.account;
      account_field.append(account_label, account_input);

      // QQ 密码输入（支持显示切换，关闭/保存后立即清空 value）
      const password_field = doc.createElement("div");
      password_field.className = "quick_login_field";
      const password_label = doc.createElement("label");
      password_label.className = "quick_login_label";
      password_label.htmlFor = "quick_login_password";
      password_label.textContent = "QQ 密码";
      const password_wrap = doc.createElement("div");
      password_wrap.className = "quick_login_input_wrap";
      const password_input = doc.createElement("input");
      password_input.id = "quick_login_password";
      password_input.className = "quick_login_input quick_login_password_input";
      password_input.type = "password";
      password_input.maxLength = 128;
      password_input.autocomplete = "off";
      password_input.spellcheck = false;
      password_input.placeholder = has_existing && !saved_creds ? "已保存，留空保持原密码" : "请输入 QQ 密码";
      if (saved_creds) {
        password_input.value = saved_creds.password;
        // 预填完成后立即清空接口返回对象上的明文账密引用，避免在闭包中继续驻留
        saved_creds.account = "";
        saved_creds.password = "";
      }
      const reveal_btn = doc.createElement("button");
      reveal_btn.type = "button";
      reveal_btn.className = "quick_login_reveal_btn";
      reveal_btn.setAttribute("aria-label", "显示密码");
      reveal_btn.setAttribute("aria-pressed", "false");
      reveal_btn.append(create_eye_icon(doc, false), create_eye_icon(doc, true));
      reveal_btn.addEventListener("click", () => {
        const revealed = reveal_btn.getAttribute("aria-pressed") === "true";
        const next_revealed = !revealed;
        reveal_btn.setAttribute("aria-pressed", String(next_revealed));
        password_input.type = next_revealed ? "text" : "password";
      });
      password_wrap.append(password_input, reveal_btn);
      password_field.append(password_label, password_wrap);

      // 目标大区下拉（由 app.js 的统一下拉 enhanceNativeSelect 接管外观）
      const server_field = doc.createElement("div");
      server_field.className = "quick_login_field";
      const server_label = doc.createElement("span");
      server_label.className = "quick_login_label";
      server_label.id = "quick_login_server_label";
      server_label.textContent = "目标大区";
      const server_wrap = doc.createElement("div");
      server_wrap.className = "select-wrap quick_login_select_wrap";
      const server_select = doc.createElement("select");
      server_select.id = "quick_login_server";
      server_select.className = "quick_login_select";
      server_select.setAttribute("aria-labelledby", "quick_login_server_label");
      server_select.setAttribute("aria-label", "目标大区");
      populate_server_select(server_select, servers, cfg?.target_server_id || "hn1");
      server_wrap.append(server_select);
      server_field.append(server_label, server_wrap);

      const error_box = doc.createElement("p");
      error_box.id = "quick_login_error";
      error_box.className = "quick_login_error";
      error_box.setAttribute("role", "alert");
      error_box.hidden = true;

      body.append(account_field, password_field, server_field, error_box);

      const foot = doc.createElement("footer");
      foot.className = "quick_login_foot";

      if (!is_settings) {
        const manual_btn = doc.createElement("button");
        manual_btn.id = "quick_login_manual";
        manual_btn.type = "button";
        manual_btn.className = "text-button quick_login_manual_btn";
        manual_btn.textContent = "自己登录";
        manual_btn.addEventListener("click", async () => {
          manual_btn.disabled = true;
          submit_btn.disabled = true;
          error_box.hidden = true;
          try {
            const saved = await request_json("/api/quick-login/config", {
              method: "POST",
              body: JSON.stringify({ mode: "manual" }),
            });
            notify_config_changed(saved);
            finish({ action: "manual", config: saved });
          } catch (err) {
            error_box.textContent = err.message || "保存失败";
            error_box.hidden = false;
            manual_btn.disabled = false;
            submit_btn.disabled = false;
          }
        });
        foot.append(manual_btn);
      }

      const submit_btn = doc.createElement("button");
      submit_btn.id = "quick_login_submit";
      submit_btn.type = "submit";
      submit_btn.className = "button button-primary";
      submit_btn.textContent = is_settings ? "保存" : "保存并登录";
      foot.append(submit_btn);

      form.append(head, body, foot);
      dialog.append(form);

      form.addEventListener("submit", async (event) => {
        event.preventDefault();
        error_box.hidden = true;
        const account = account_input.value.trim();
        const password = password_input.value;
        const server_id = server_select.value;
        const keep_password = has_existing && !password;

        if (!server_id) {
          error_box.textContent = "请选择目标大区";
          error_box.hidden = false;
          return;
        }
        if (!has_existing && (!account || !password)) {
          error_box.textContent = !account ? "请输入 QQ 账号" : "请输入 QQ 密码";
          error_box.hidden = false;
          return;
        }
        if (account && !/^[0-9]{5,12}$/.test(account)) {
          error_box.textContent = "请输入 5 到 12 位数字 QQ 账号";
          error_box.hidden = false;
          return;
        }

        submit_btn.disabled = true;
        try {
          const saved = await request_json("/api/quick-login/config", {
            method: "POST",
            body: JSON.stringify({
              mode: "auto",
              account,
              password,
              keep_password,
              target_server_id: server_id,
            }),
          });
          // 保存后立刻清空密码框与局部变量
          password_input.value = "";
          account_input.value = "";
          notify_config_changed(saved);
          finish({ action: "saved", config: saved });
        } catch (err) {
          error_box.textContent = err.message || "保存失败";
          error_box.hidden = false;
          submit_btn.disabled = false;
        }
      });

      // 大区菜单展开时按 Esc 只收起菜单，不关闭整个弹窗（捕获阶段先于菜单自身的 keydown 处理）。
      dialog.addEventListener("keydown", (event) => {
        if (event.key !== "Escape") return;
        if (dialog.querySelector('.native-select-menu [data-app-select-trigger][aria-expanded="true"]')) {
          event.preventDefault();
        }
      }, true);

      dialog.addEventListener("cancel", (event) => {
        event.preventDefault();
        finish({ action: "cancel" });
      });
      // 兜底监听原生 close 事件，保证任何路径关闭弹窗时 Promise 必定 settle 且明文被清空。
      dialog.addEventListener("close", () => finish({ action: "cancel" }), { once: true });

      doc.body.append(dialog);
      active_dialog = dialog;
      root.deepLegendsSelects?.enhance?.(dialog);
      if (typeof dialog.showModal === "function") {
        dialog.showModal();
      } else {
        dialog.setAttribute("open", "");
      }
    });
  }

  // run 为点击「国服纯净入口」时的总入口（带 in_flight 防重入保护）：
  // 返回 true 表示本次点击已由快捷登录流程接管；返回 false 表示继续走原纯净登录。
  async function run(_button, launch_plain) {
    if (run_in_flight) return true;
    run_in_flight = true;
    try {
      bind_status_listener();
      let cfg;
      try {
        cfg = await request_json("/api/quick-login/config");
      } catch (_) {
        return false;
      }

      // 用户曾选「自己登录」：本软件完全不干预，直接走原纯净启动
      if (cfg.mode === "manual") {
        return false;
      }

      // 首次点击或尚未完成配置：弹出快捷登录配置窗
      if (cfg.mode === "unset" || !cfg.enabled) {
        const outcome = await open_config_dialog({ config: cfg, is_settings: false });
        if (outcome.action === "manual") {
          if (typeof launch_plain === "function") {
            await launch_plain();
            return true;
          }
          return false;
        }
        if (outcome.action === "saved") {
          try {
            await start_quick_login();
          } catch (err) {
            show_toast(err.message);
          }
          return true;
        }
        // 用户直接关闭弹窗：不启动登录器
        return true;
      }

      // 已保存并开启快捷登录：直接启动自动登录状态机
      try {
        await start_quick_login();
      } catch (err) {
        show_toast(err.message);
      }
      return true;
    } finally {
      run_in_flight = false;
    }
  }

  return Object.freeze({
    run,
    open_config_dialog,
    start_quick_login,
    render_status_banner,
    stop_status_polling,
    fallback_servers,
  });
});
