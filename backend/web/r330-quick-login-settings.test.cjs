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

// 从 app.js 截取统一下拉实现（enhanceNativeSelect 及其依赖），按 app.js 暴露方式挂到 window.deepLegendsSelects。
function native_select_source() {
  const app_js = read_web("app.js");
  const start = app_js.indexOf("const nativeSelectSearchThreshold");
  const end_marker = "window.deepLegendsSelects = { enhance: enhanceNativeSelects, sync: syncNativeSelectMenu };";
  const end = app_js.indexOf(end_marker);
  assert.ok(start > 0 && end > start, "app.js 统一下拉实现结构变化，需同步更新测试截取范围");
  return `(() => { const escapeHTML = (v) => String(v).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);\n${app_js.slice(start, end + end_marker.length)}\n})();`;
}

function create_dom(fetch_handler) {
  const dom = new JSDOM(read_web("default/index.html"), { url: "http://127.0.0.1:18765/", runScripts: "outside-only" });
  const w = dom.window;
  w.deepLegendsSections = { register: () => {}, loadStyle: async () => {}, load: async () => {} };
  w.fetch = fetch_handler;
  w.HTMLDialogElement.prototype.showModal = function () { this.setAttribute("open", ""); this.open = true; };
  w.HTMLDialogElement.prototype.close = function () { this.removeAttribute("open"); this.open = false; this.dispatchEvent(new w.Event("close")); };
  w.eval(native_select_source());
  w.eval(read_web("quick-login.js"));
  return { dom, w, d: w.document };
}

const saved_cfg = { mode: "auto", enabled: true, has_credential: true, has_password: true, account_masked: "10*****99", target_server_id: "hn10", target_server_name: "黑色玫瑰" };

function json_response(body) {
  return { ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) };
}

test("R330 T05 设置弹窗预填已保存账号与圆点密码，去掉大区搜索框并使用统一下拉", async () => {
  const requests = [];
  const cred_payload = { has_credential: true, account: fake_qq, password: fake_pwd };
  const h = create_dom(async (url, opts = {}) => {
    const method = opts.method || "GET";
    requests.push({ url, method, body: opts.body ? JSON.parse(opts.body) : null, cache: opts.cache });
    if (url === "/api/quick-login/credentials" && method === "GET") {
      return json_response(cred_payload);
    }
    if (url === "/api/quick-login/config" && method === "POST") return json_response(saved_cfg);
    return json_response({});
  });
  try {
    const pending = h.w.deepLegendsQuickLogin.open_config_dialog({ config: saved_cfg, is_settings: true });
    await new Promise((r) => setTimeout(r, 15));
    const dialog = h.d.getElementById("quick_login_dialog");
    assert.ok(dialog && dialog.open);
    assert.ok(requests.some((r) => r.url === "/api/quick-login/credentials" && r.method === "GET" && r.cache === "no-store"));

    const acct = h.d.getElementById("quick_login_account");
    const pwd = h.d.getElementById("quick_login_password");
    assert.equal(acct.value, fake_qq, "账号框必须预填已保存的明文账号");
    assert.equal(pwd.value, fake_pwd, "密码框必须预填已保存的密码");
    assert.equal(cred_payload.account, "", "预填后接口返回对象上的 account 字段必须立即清空");
    assert.equal(cred_payload.password, "", "预填后接口返回对象上的 password 字段必须立即清空");
    assert.equal(pwd.type, "password", "密码默认以圆点显示");
    assert.doesNotMatch(acct.placeholder + pwd.placeholder, /留空|已保存/, "预填成功后不再出现留空保持提示");

    assert.equal(h.d.getElementById("quick_login_server_filter"), null, "大区搜索框必须移除");
    const loose_search = [...dialog.querySelectorAll('input[type="search"]')].filter((n) => !n.closest(".native-select-menu"));
    assert.equal(loose_search.length, 0, "弹窗内不得再有独立的大区搜索输入框");
    const select = h.d.getElementById("quick_login_server");
    assert.ok(select.closest(".select-wrap"), "大区 select 必须位于统一下拉容器内");
    const menu_root = select.parentElement.querySelector(":scope > .native-select-menu");
    assert.ok(menu_root, "大区 select 必须被 enhanceNativeSelect 增强");
    assert.ok(select.classList.contains("sr-only"));
    const trigger = menu_root.querySelector("[data-app-select-trigger]");
    assert.match(trigger.textContent, /黑色玫瑰/, "触发按钮显示已保存的大区");
    assert.equal(menu_root.querySelectorAll('[role="menuitemradio"]').length, 29);

    // 通过统一下拉选择另一个大区
    trigger.click();
    assert.equal(menu_root.querySelector("[data-app-select-menu]").hidden, false);
    menu_root.querySelector('[data-native-select-value="wt2"]').click();
    assert.equal(select.value, "wt2");

    // 修改密码后保存：提交框内当前值
    pwd.value = "ChangedFakePwd#1";
    dialog.querySelector("form").dispatchEvent(new h.w.Event("submit", { cancelable: true }));
    const result = await pending;
    assert.equal(result.action, "saved");
    const post = requests.find((r) => r.url === "/api/quick-login/config" && r.method === "POST");
    assert.deepEqual(post.body, { mode: "auto", account: fake_qq, password: "ChangedFakePwd#1", keep_password: false, target_server_id: "wt2" });
    assert.equal(acct.value, "");
    assert.equal(pwd.value, "");
  } finally {
    h.dom.window.close();
  }
});

test("R330 T05 关闭设置弹窗立即清空预填的账号与密码", async () => {
  const h = create_dom(async (url) => {
    if (url === "/api/quick-login/credentials") return json_response({ has_credential: true, account: fake_qq, password: fake_pwd });
    return json_response({});
  });
  try {
    const pending = h.w.deepLegendsQuickLogin.open_config_dialog({ config: saved_cfg, is_settings: true });
    await new Promise((r) => setTimeout(r, 15));
    const acct = h.d.getElementById("quick_login_account");
    const pwd = h.d.getElementById("quick_login_password");
    assert.equal(pwd.value, fake_pwd);
    h.d.querySelector("#quick_login_dialog .dialog-close-button").click();
    assert.equal((await pending).action, "cancel");
    assert.equal(acct.value, "", "关闭后账号框必须清空");
    assert.equal(pwd.value, "", "关闭后密码框必须清空");
    assert.equal(h.d.getElementById("quick_login_dialog"), null);
  } finally {
    h.dom.window.close();
  }
});

test("R330 T05 读取凭据失败时回退为留空保持原值，首次配置不请求凭据", async () => {
  const urls = [];
  const h = create_dom(async (url, opts = {}) => {
    urls.push(`${opts.method || "GET"} ${url}`);
    if (url === "/api/quick-login/credentials") return { ok: false, status: 500, text: async () => "解密本机凭据失败" };
    return json_response({});
  });
  try {
    const p1 = h.w.deepLegendsQuickLogin.open_config_dialog({ config: saved_cfg, is_settings: true });
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(h.d.getElementById("quick_login_password").value, "");
    assert.match(h.d.getElementById("quick_login_password").placeholder, /留空保持原密码/);
    h.d.getElementById("quick_login_dialog").close();
    await p1;

    urls.length = 0;
    const p2 = h.w.deepLegendsQuickLogin.open_config_dialog({ config: { mode: "unset", has_credential: false }, is_settings: false });
    await new Promise((r) => setTimeout(r, 15));
    assert.ok(!urls.some((u) => u.includes("/api/quick-login/credentials")), "未保存凭据时不得请求明文接口");
    h.d.getElementById("quick_login_dialog").close();
    await p2;
  } finally {
    h.dom.window.close();
  }
});

test("R330 T05 快捷登录脚本不再包含大区搜索死代码，弹窗不裁切统一下拉菜单", () => {
  const js = read_web("quick-login.js");
  const css = read_web("quick-login.css");
  assert.doesNotMatch(js, /quick_login_server_filter|filter_servers/);
  assert.match(css, /\.quick_login_dialog\s*\{[^}]*overflow:\s*visible/s);
  assert.match(css, /\.quick_login_select_wrap \.app-select-menu\s*\{[^}]*z-index:/s);
});
