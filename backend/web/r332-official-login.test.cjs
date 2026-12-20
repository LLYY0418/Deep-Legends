"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require(require.resolve("jsdom", { paths: [path.join(__dirname, "..", "..", "desktop")] }));

const web_dir = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_dir, name), "utf8");
const app_source = read_web("app.js");

// 从 app.js 提取指定函数源码，与既有 official-login.test.cjs 保持一致。
function extract_function_source(name) {
  let start = app_source.indexOf(`function ${name}(`);
  assert.notEqual(start, -1, `${name} must exist in app.js`);
  if (app_source.slice(Math.max(0, start - 6), start) === "async ") start -= 6;
  const body_start = app_source.indexOf("{", start);
  let depth = 0;
  let quote = "";
  let escaped = false;
  for (let i = body_start; i < app_source.length; i += 1) {
    const ch = app_source[i];
    if (quote) {
      if (escaped) escaped = false;
      else if (ch === "\\") escaped = true;
      else if (ch === quote) quote = "";
      continue;
    }
    if (ch === '"' || ch === "'" || ch === "`") {
      quote = ch;
      continue;
    }
    if (ch === "{") depth += 1;
    if (ch === "}" && --depth === 0) return app_source.slice(start, i + 1);
  }
  assert.fail(`${name} body is not balanced`);
}

function compile_launch_official_login(deps) {
  const keys = Object.keys(deps);
  const prelude = require("./r220-harness-support.cjs").prelude(app_source, deps);
  return Function(...keys, `"use strict"; ${prelude} return (${extract_function_source("launchOfficialLogin")});`)(...keys.map((k) => deps[k]));
}

test("R332 点击国服登录按钮只发一次 /api/client-launch 且不加载额外登录模块", async () => {
  const api_calls = [];
  const loaded_sections = [];
  const toasts = [];
  let monitored = 0;
  let rendered = 0;
  let resolve_launch;
  const state = { clientLaunchInFlight: "", clientLaunched: null, officialLoginMessage: "" };

  const prev_sections = globalThis.deepLegendsSections;
  globalThis.deepLegendsSections = {
    load: async (name) => {
      loaded_sections.push(name);
      throw new Error("should not load extra login section");
    },
  };
  try {
    const launch = compile_launch_official_login({
      state,
      renderLaunchpad: () => { rendered += 1; },
      monitorClientLaunch: () => { monitored += 1; },
      showToast: (msg) => { toasts.push(msg); },
      refreshStatus: () => {},
      setTimeout: () => 0,
      api: (url, opts) => {
        api_calls.push({ url, method: opts?.method, body: opts?.body ? JSON.parse(opts.body) : null });
        return new Promise((resolve) => { resolve_launch = resolve; });
      },
    });

    const button = { disabled: false };
    const first_run = launch(button);
    // 重复点击保护：请求进行中再次点击不应发出第二次请求。
    const second_run = launch(button);
    assert.equal(api_calls.length, 1);
    assert.equal(state.clientLaunchInFlight, "tcls");

    resolve_launch({ ok: true });
    await Promise.all([first_run, second_run]);

    assert.deepEqual(loaded_sections, []);
    assert.deepEqual(api_calls, [{ url: "/api/client-launch", method: "POST", body: { id: "tcls" } }]);
    assert.equal(state.clientLaunchInFlight, "");
    assert.equal(state.clientLaunched?.id, "tcls");
    assert.equal(state.clientLaunchWaiting?.tcls?.id, "tcls");
    assert.equal(monitored, 1);
    assert.ok(rendered >= 2);
    assert.deepEqual(toasts, ["国服客户端已打开"]);
  } finally {
    if (prev_sections === undefined) delete globalThis.deepLegendsSections;
    else globalThis.deepLegendsSections = prev_sections;
  }
});

test("R332 系统权限窗口点否取消后静默恢复未登录状态", async () => {
  const api_calls = [];
  const toasts = [];
  let monitored = 0;
  const state = { clientLaunchInFlight: "", clientLaunched: null, officialLoginMessage: "" };

  const launch = compile_launch_official_login({
    state,
    renderLaunchpad: () => {},
    monitorClientLaunch: () => { monitored += 1; },
    showToast: (msg) => { toasts.push(msg); },
    refreshStatus: () => {},
    setTimeout: () => 0,
    api: async (url, opts) => {
      api_calls.push({ url, method: opts?.method, body: opts?.body ? JSON.parse(opts.body) : null });
      return { cancelled: true };
    },
  });

  await launch({ disabled: false });

  assert.deepEqual(api_calls, [{ url: "/api/client-launch", method: "POST", body: { id: "tcls" } }]);
  assert.equal(state.clientLaunchInFlight, "");
  assert.equal(state.clientLaunched, null);
  assert.equal(state.officialLoginMessage, "");
  assert.equal(state.clientLaunchPending?.tcls, undefined);
  assert.equal(monitored, 0);
  assert.deepEqual(toasts, []);
});

test("R332 设置页不渲染多余登录设置卡片且无空卡片", async () => {
  const html = read_web("default/index.html");
  const dom = new JSDOM(html, { url: "http://127.0.0.1:18765/", runScripts: "outside-only" });
  const w = dom.window;
  const requested_urls = [];
  w.fetch = async (url) => {
    requested_urls.push(String(url));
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
    const cards_before = w.document.querySelectorAll("#settings-panel .setting-card").length;
    w.eval(read_web("settings-preferences.js"));
    assert.equal(typeof init_settings, "function");
    init_settings();
    await new Promise((r) => setTimeout(r, 20));

    const cards_after = [...w.document.querySelectorAll("#settings-panel .setting-card")];
    assert.equal(cards_after.length, cards_before, "设置页初始化后不应动态注入额外的登录设置卡片");
    for (const card of cards_after) {
      assert.ok(card.textContent.trim().length > 0, "设置页不应存在空卡片");
    }
    assert.ok(
      requested_urls.every((u) => !u.includes("login")),
      `设置页不应请求任何登录配置接口，实际请求: ${requested_urls.join(", ")}`,
    );
  } finally {
    dom.window.close();
  }
});

test("R332 打开登录程序失败后解除占用并显示错误，可再次点击", async () => {
  const state = {}, toasts = [];
  let calls = 0;
  const launch = compile_launch_official_login({
    state, renderLaunchpad() {}, monitorClientLaunch() {}, refreshStatus() {}, setTimeout: () => 0,
    showToast: (msg) => { toasts.push(msg); },
    api: async () => { calls += 1; throw new Error("找不到登录程序"); },
  });
  await launch({});
  assert.equal(state.clientLaunchPending.tcls, undefined);
  assert.equal(state.clientLaunchInFlight, "");
  assert.equal(state.officialLoginMessage, "找不到登录程序");
  assert.deepEqual(toasts, ["找不到登录程序"]);
  await launch({});
  assert.equal(calls, 2);
});
