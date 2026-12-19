"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require(require.resolve("jsdom", { paths: [path.join(__dirname, "..", "..", "desktop")] }));

const web_dir = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_dir, name), "utf8");
const fake_qq = "100008899";
const fake_pwd = "FakeUiPwd#2026";

function create_quick_login_dom(fetch_handler) {
  const html = read_web("default/index.html");
  const dom = new JSDOM(html, { url: "http://127.0.0.1:18765/", runScripts: "outside-only" });
  const w = dom.window;
  const loaded_styles = [];
  w.deepLegendsSections = {
    register: () => {},
    loadStyle: async (name) => { loaded_styles.push(name); },
    load: async (name) => {
      if (name === "quick-login" && !w.deepLegendsQuickLogin) {
        w.eval(read_web("quick-login.js"));
      }
    },
  };
  w.fetch = fetch_handler;
  // jsdom 未实现 HTMLDialogElement.showModal/close，补轻量桩便于测弹窗交互
  w.HTMLDialogElement.prototype.showModal = function () { this.setAttribute("open", ""); this.open = true; };
  w.HTMLDialogElement.prototype.close = function () { this.removeAttribute("open"); this.open = false; this.dispatchEvent(new w.Event("close")); };
  w.eval(read_web("quick-login.js"));
  return { dom, w, d: w.document, loaded_styles };
}

test("R329 T58 快捷登录资源保持按需懒加载、已嵌入且遵守 R128 文案红线", () => {
  const index_html = read_web("index.html");
  const default_html = read_web("default/index.html");
  const embedded_go = fs.readFileSync(path.join(web_dir, "..", "embedded_assets.go"), "utf8");
  const ql_js = read_web("quick-login.js");

  for (const html of [index_html, default_html]) {
    assert.doesNotMatch(html, /quick-login\.js/, "quick-login.js 不得进入首屏 HTML");
    assert.doesNotMatch(html, /quick-login\.css/, "quick-login.css 不得进入首屏 HTML");
  }
  assert.match(embedded_go, /web\/quick-login\.js/, "embedded_assets.go 必须嵌入 web/quick-login.js");
  assert.doesNotMatch(ql_js, /免责声明|统计口径|不构成因果|风险自担/, "界面文案不得违反 R128 红线");
});

test("R329 T58 首次点击弹窗点「自己登录」记录偏好并不再干预", async () => {
  const requests = [];
  let config_state = { mode: "unset", enabled: false, has_credential: false, account_masked: "", target_server_id: "", target_server_name: "" };
  const h = create_quick_login_dom(async (url, opts = {}) => {
    requests.push({ url, method: opts.method || "GET", body: opts.body ? JSON.parse(opts.body) : null });
    if (url === "/api/quick-login/config" && (opts.method || "GET") === "GET") {
      return { ok: true, status: 200, json: async () => config_state };
    }
    if (url === "/api/quick-login/config" && opts.method === "POST") {
      config_state = { ...config_state, mode: "manual", enabled: false };
      return { ok: true, status: 200, json: async () => config_state };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });
  try {
    let plain_calls = 0;
    const run_promise = h.w.deepLegendsQuickLogin.run(null, async () => { plain_calls += 1; });
    await new Promise((r) => setTimeout(r, 15));
    const dialog = h.d.getElementById("quick_login_dialog");
    assert.ok(dialog && dialog.open, "首次点击必须弹出快捷登录配置弹窗");
    assert.equal(h.d.getElementById("quick_login_password").getAttribute("autocomplete"), "off");
    assert.ok(h.d.querySelectorAll("#quick_login_server option").length === 29, "弹窗下拉必须包含全部 29 个大区");

    // 点击「自己登录」
    h.d.getElementById("quick_login_manual").click();
    const handled = await run_promise;
    assert.equal(handled, true);
    assert.equal(plain_calls, 1, "点自己登录后应立刻走原纯净启动");
    assert.equal(h.d.getElementById("quick_login_dialog"), null, "弹窗关闭后应从 DOM 移除");
    const post_req = requests.find((r) => r.url === "/api/quick-login/config" && r.method === "POST");
    assert.deepEqual(post_req.body, { mode: "manual" });

    // 第二次再点：直接返回 false，不弹窗不干预
    const second_handled = await h.w.deepLegendsQuickLogin.run(null, async () => { plain_calls += 1; });
    assert.equal(second_handled, false, "记住自己登录后不应再干预");
    assert.equal(h.d.getElementById("quick_login_dialog"), null);
  } finally {
    h.w.deepLegendsQuickLogin.stop_status_polling();
    h.dom.window.close();
  }
});

test("R329 T58 首次保存并登录清空密码 DOM、展示验证码暂停提示并支持取消", async () => {
  const requests = [];
  let config_state = { mode: "unset", enabled: false, has_credential: false, account_masked: "", target_server_id: "", target_server_name: "" };
  const h = create_quick_login_dom(async (url, opts = {}) => {
    const body = opts.body ? JSON.parse(opts.body) : null;
    requests.push({ url, method: opts.method || "GET", body });
    if (url === "/api/quick-login/config" && (opts.method || "GET") === "GET") {
      return { ok: true, status: 200, json: async () => config_state };
    }
    if (url === "/api/quick-login/config" && opts.method === "POST") {
      config_state = { mode: "auto", enabled: true, has_credential: true, account_masked: "10*****99", target_server_id: body.target_server_id, target_server_name: "黑色玫瑰" };
      return { ok: true, status: 200, json: async () => config_state };
    }
    if (url === "/api/quick-login/start") {
      return { ok: true, status: 200, json: async () => ({ run_id: 1, active: true, stage: "paused_captcha", message: "请在登录器完成图形验证，完成后自动继续", needs_user_action: true, can_cancel: true }) };
    }
    if (url === "/api/quick-login/cancel") {
      return { ok: true, status: 200, json: async () => ({ run_id: 1, active: false, finished: true, stage: "cancelled", message: "已取消快捷登录", can_cancel: false }) };
    }
    return { ok: true, status: 200, json: async () => ({ active: false, stage: "idle" }) };
  });
  try {
    h.d.getElementById("client-launchpad").hidden = false;
    const run_promise = h.w.deepLegendsQuickLogin.run(null, async () => {});
    await new Promise((r) => setTimeout(r, 15));

    // 大区独立搜索框已移除，直接在下拉里选择目标大区
    assert.equal(h.d.getElementById("quick_login_server_filter"), null);
    const server_select = h.d.getElementById("quick_login_server");
    server_select.value = "hn10";
    assert.equal(server_select.value, "hn10");

    const acct_input = h.d.getElementById("quick_login_account");
    const pwd_input = h.d.getElementById("quick_login_password");
    acct_input.value = fake_qq;
    pwd_input.value = fake_pwd;

    h.d.querySelector("#quick_login_dialog form").dispatchEvent(new h.w.Event("submit", { cancelable: true }));
    await run_promise;

    assert.equal(pwd_input.value, "", "保存后必须立即清空密码框 DOM 值");
    assert.equal(acct_input.value, "", "保存后必须立即清空账号框 DOM 值");
    const banner = h.d.getElementById("quick_login_banner");
    assert.ok(banner, "运行态必须渲染快捷登录状态条");
    assert.match(banner.textContent, /完成图形验证/);
    assert.ok(banner.classList.contains("quick_login_banner_attention"));

    // 点击取消自动登录
    banner.querySelector("button").click();
    await new Promise((r) => setTimeout(r, 15));
    assert.ok(requests.some((r) => r.url === "/api/quick-login/cancel" && r.method === "POST"));
    assert.match(h.d.getElementById("quick_login_banner").textContent, /已取消快捷登录/);
  } finally {
    h.w.deepLegendsQuickLogin.stop_status_polling();
    h.dom.window.close();
  }
});

test("R329 T58 设置页可开关、重新开启、清除凭据，且设置导出备份不含快捷登录凭据", async () => {
  const html = read_web("default/index.html");
  const dom = new JSDOM(html, { url: "http://127.0.0.1:18765/", runScripts: "outside-only" });
  const w = dom.window;
  let ql_cfg = { mode: "auto", enabled: true, has_credential: true, account_masked: "10*****99", target_server_id: "hn10", target_server_name: "黑色玫瑰" };
  let delete_calls = 0;

  w.fetch = async (url, opts = {}) => {
    const method = opts.method || "GET";
    if (url === "/api/quick-login/config" && method === "GET") {
      return { ok: true, status: 200, json: async () => ql_cfg };
    }
    if (url === "/api/quick-login/config" && method === "POST") {
      const body = JSON.parse(opts.body);
      ql_cfg = { ...ql_cfg, mode: body.mode, enabled: body.mode === "auto" };
      return { ok: true, status: 200, json: async () => ql_cfg };
    }
    if (url === "/api/quick-login/credentials" && method === "DELETE") {
      delete_calls += 1;
      ql_cfg = { mode: "manual", enabled: false, has_credential: false, account_masked: "", target_server_id: "hn10", target_server_name: "黑色玫瑰" };
      return { ok: true, status: 200, json: async () => ql_cfg };
    }
    if (url === "/api/auto-config/settings") return { ok: true, status: 200, json: async () => ({ version: 1, enabled: false, runes: true, spells: true, items: true, champions: {} }) };
    if (url === "/api/settings/summoner-keys") return { ok: true, status: 200, json: async () => ({ keys: ["D", "F"], flashSlot: null }) };
    if (url === "/api/update/settings") return { ok: true, status: 200, json: async () => ({ automatic: true, autoDownload: true }) };
    if (url === "/api/client-autostart") return { ok: true, status: 200, json: async () => ({ block: true }) };
    if (url === "/api/champions/network") return { ok: true, status: 200, json: async () => ({ mode: "auto", url: "" }) };
    if (url === "/api/watch/rules") return { ok: true, status: 200, json: async () => ({ schemaVersion: 1, masterEnabled: false }) };
    return { ok: true, status: 200, json: async () => ({}) };
  };
  let init_settings;
  w.deepLegendsSections = {
    register: (name, fn) => { if (name === "settings-preferences") init_settings = fn; },
    load: async () => {},
    loadStyle: async () => {},
  };
  try {
    w.eval(read_web("settings-preferences.js"));
    init_settings();
    await new Promise((r) => setTimeout(r, 20));

    const toggle = w.document.getElementById("setting_quick_login_enabled");
    const state_el = w.document.getElementById("setting_quick_login_state");
    const clear_btn = w.document.getElementById("setting_quick_login_clear");
    assert.ok(toggle && state_el && clear_btn, "设置页必须挂载快捷登录卡片");
    assert.equal(toggle.checked, true);
    assert.match(state_el.textContent, /已开启.*10\*\*\*\*\*99.*黑色玫瑰/);
    assert.equal(clear_btn.disabled, false);

    // 关闭开关 -> 切为自己登录
    toggle.checked = false;
    toggle.dispatchEvent(new w.Event("change"));
    await new Promise((r) => setTimeout(r, 20));
    assert.match(state_el.textContent, /已关闭/);

    // 重新开启（已有凭据无需重填）
    toggle.checked = true;
    toggle.dispatchEvent(new w.Event("change"));
    await new Promise((r) => setTimeout(r, 20));
    assert.match(state_el.textContent, /已开启/);

    // 导出设置备份不得包含快捷登录账号或凭据字段
    const backup = await w.deepLegendsSettingsBackup.createBackup();
    const backup_str = JSON.stringify(backup);
    assert.ok(!backup_str.includes("quickLogin") && !backup_str.includes("quick_login") && !backup_str.includes("10*****99"));

    // 清除凭据
    clear_btn.click();
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(delete_calls, 1);
    assert.equal(clear_btn.disabled, true);
    assert.equal(toggle.checked, false);
  } finally {
    dom.window.close();
  }
});

test("R329 T58 run() 防重入且重复打开或直接 close() 时旧弹窗 Promise 必定 settle", async () => {
  let config_gets = 0;
  const h = create_quick_login_dom(async (url, opts = {}) => {
    if (url === "/api/quick-login/config" && (opts.method || "GET") === "GET") {
      config_gets += 1;
      await new Promise((r) => setTimeout(r, 25));
      return { ok: true, status: 200, json: async () => ({ mode: "unset", enabled: false, has_credential: false }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });
  try {
    // 1. 连续两次并发调用 run()：第二次必须直接短路防重入，不重复请求配置或叠弹窗
    const first_run = h.w.deepLegendsQuickLogin.run(null);
    const second_run = await h.w.deepLegendsQuickLogin.run(null);
    assert.equal(second_run, true, "重入调用应立即短路返回 true");
    await new Promise((r) => setTimeout(r, 40));
    assert.equal(config_gets, 1, "并发重入不得发出第二次 config 请求");

    // 通过直接调用 dialog.close() 验证 close 事件兜底 settle 旧 Promise
    const first_dialog = h.d.getElementById("quick_login_dialog");
    assert.ok(first_dialog && first_dialog.open);
    first_dialog.close();
    assert.equal(await first_run, true, "直接 close() 必须让 run() Promise 正常 settle");

    // 2. 连续两次 open_config_dialog()：第一次弹窗的 Promise 必须被自动 cancel settle
    const p1 = h.w.deepLegendsQuickLogin.open_config_dialog({ config: { mode: "unset", has_credential: false }, is_settings: true });
    await new Promise((r) => setTimeout(r, 15));
    const p2 = h.w.deepLegendsQuickLogin.open_config_dialog({ config: { mode: "unset", has_credential: false }, is_settings: true });
    const res1 = await p1;
    assert.equal(res1.action, "cancel", "重新打开弹窗时旧 Promise 必须自动 settle 为 cancel");
    await new Promise((r) => setTimeout(r, 15));
    h.d.getElementById("quick_login_dialog").close();
    const res2 = await p2;
    assert.equal(res2.action, "cancel");
  } finally {
    h.w.deepLegendsQuickLogin.stop_status_polling();
    h.dom.window.close();
  }
});

test("R329 T58 并发 open_config_dialog() 在异步请求乱序/重叠返回时绝不叠出双弹窗", async () => {
  const pending_configs = [];
  const h = create_quick_login_dom((url, opts = {}) => {
    if (url === "/api/quick-login/config" && (opts.method || "GET") === "GET") {
      return new Promise((resolve) => {
        pending_configs.push(() => resolve({
          ok: true,
          status: 200,
          json: async () => ({ mode: "unset", enabled: false, has_credential: false }),
        }));
      });
    }
    return Promise.resolve({ ok: true, status: 200, json: async () => ({}) });
  });
  try {
    // 场景 A：并发发起两次未传 config 的打开请求，且后发请求先返回、先发请求后返回
    const first_p = h.w.deepLegendsQuickLogin.open_config_dialog({ is_settings: true });
    const second_p = h.w.deepLegendsQuickLogin.open_config_dialog({ is_settings: true });
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(pending_configs.length, 2, "两次并发调用均应进入异步拉取配置");

    // 第二次请求先返回并挂载弹窗
    pending_configs[1]();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(h.d.querySelectorAll("dialog.quick_login_dialog").length, 1, "此时 DOM 中仅允许存在 1 个弹窗");

    // 第一次过期请求后返回：必须识别序号落后直接 cancel，不得叠出第二个弹窗
    pending_configs[0]();
    const first_res = await first_p;
    assert.equal(first_res.action, "cancel", "被抢占的旧请求必须返回 cancel");
    assert.equal(h.d.querySelectorAll("dialog.quick_login_dialog").length, 1, "乱序返回后仍只能有 1 个弹窗");

    // 场景 B：已有弹窗打开时，再发起第三次异步打开，返回后应先清掉第二个再挂载第三个（仍不叠双弹窗）
    const third_p = h.w.deepLegendsQuickLogin.open_config_dialog({ is_settings: true });
    await new Promise((r) => setTimeout(r, 10));
    pending_configs[2]();
    const second_res = await second_p;
    assert.equal(second_res.action, "cancel", "被新请求替换的旧弹窗必须自动 settle 为 cancel");
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(h.d.querySelectorAll("dialog.quick_login_dialog").length, 1, "顺序替换后仍只能有 1 个弹窗");

    h.d.getElementById("quick_login_dialog").close();
    const third_res = await third_p;
    assert.equal(third_res.action, "cancel");
    assert.equal(h.d.querySelectorAll("dialog.quick_login_dialog").length, 0);
  } finally {
    h.w.deepLegendsQuickLogin.stop_status_polling();
    h.dom.window.close();
  }
});

test("T01 静默取消终态（UAC 被拒/登录器退出）不渲染提示条且不弹 toast", async () => {
  let poll_count = 0;
  let toast_calls = 0;
  const h = create_quick_login_dom(async (url) => {
    if (url === "/api/quick-login/start") {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          run_id: 9,
          active: false,
          finished: true,
          success: false,
          stage: "cancelled_silent",
          message: "",
          needs_user_action: false,
          can_cancel: false,
        }),
      };
    }
    if (url === "/api/quick-login/status") {
      poll_count += 1;
      return { ok: true, status: 200, json: async () => ({ active: false, stage: "idle" }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });
  h.w.showToast = () => { toast_calls += 1; };
  try {
    h.d.getElementById("client-launchpad").hidden = false;
    const st = await h.w.deepLegendsQuickLogin.start_quick_login();
    assert.equal(st.stage, "cancelled_silent");
    assert.equal(h.d.getElementById("quick_login_banner"), null, "静默终态不得展示状态条或文案");
    assert.equal(toast_calls, 0, "静默终态不得弹出 toast");
    await new Promise((r) => setTimeout(r, 30));
    assert.equal(poll_count, 0, "静默终态不得继续轮询状态");
  } finally {
    h.w.deepLegendsQuickLogin.stop_status_polling();
    h.dom.window.close();
  }
});
