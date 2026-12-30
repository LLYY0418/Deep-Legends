"use strict";

// R351 P4 极限走A 模块卸载与重开真实 <script> 标签回归测试：
// 覆盖首次走 section-loader、register 使用内置无捕获函数、退出释放引用与移除 script、
// 卸载态 null 绕过 ready 缓存走本地 script、onload/onerror 解除、重开途中离页/选人、
// kite_p 并发合并、失败重试（含 HTTP 500 与空脚本）、多次开合不累积 script、以及代际保护。
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const http = require("node:http");
const path = require("node:path");
const { JSDOM, VirtualConsole } = require("../../desktop/node_modules/jsdom");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");

async function wait_until(predicate, timeout_ms = 3000) {
  const deadline = Date.now() + timeout_ms;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 10));
  }
  throw new Error("等待条件超时");
}

async function create_real_script_harness() {
  const section_loader_js = read_web("section-loader.js");
  const game_center_js = read_web("game-center.js");
  const game_center_css = read_web("game-center.css");
  const kite_js = read_web("game-center-kite.js");

  const kite_requests = [];
  let kite_mode = "ok"; // "ok" | "error_500" | "empty_200" | "hold"
  const held_responses = [];

  const server = http.createServer((req, res) => {
    const req_path = (req.url || "").split("?")[0];
    if (req_path === "/section-loader.js") {
      res.writeHead(200, { "content-type": "application/javascript; charset=utf-8" });
      res.end(section_loader_js);
      return;
    }
    if (req_path === "/game-center.js") {
      res.writeHead(200, { "content-type": "application/javascript; charset=utf-8" });
      res.end(game_center_js);
      return;
    }
    if (req_path === "/game-center.css") {
      res.writeHead(200, { "content-type": "text/css; charset=utf-8" });
      res.end(game_center_css);
      return;
    }
    if (req_path === "/game-center-kite.js") {
      const idx = kite_requests.length + 1;
      kite_requests.push({ idx, mode: kite_mode });
      if (kite_mode === "error_500") {
        res.writeHead(500, { "content-type": "text/plain; charset=utf-8" });
        res.end("ERR_NET_RAW_INTERNAL_500");
        return;
      }
      if (kite_mode === "empty_200") {
        res.writeHead(200, { "content-type": "application/javascript; charset=utf-8" });
        res.end("/* 空脚本：不导出 deepLegendsKiteMount */");
        return;
      }
      if (kite_mode === "hold") {
        held_responses.push({
          resolve_ok: () => {
            res.writeHead(200, { "content-type": "application/javascript; charset=utf-8" });
            res.end(kite_js);
          },
          resolve_err: () => {
            res.writeHead(500, { "content-type": "text/plain; charset=utf-8" });
            res.end("ERR_HOLD_FAILED");
          },
        });
        return;
      }
      res.writeHead(200, { "content-type": "application/javascript; charset=utf-8" });
      res.end(kite_js);
      return;
    }
    res.writeHead(404);
    res.end();
  });

  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  const base_url = `http://127.0.0.1:${port}/`;

  const html = `<!doctype html><html><head></head><body>
    <button id="game-center-button" type="button" aria-pressed="false"></button>
    <input id="global-search-input" type="text">
    <section id="game-center-panel" class="game-center-page"></section>
  </body></html>`;

  const virtual_console = new VirtualConsole();
  virtual_console.on("jsdomError", () => {});

  const dom = new JSDOM(html, {
    url: base_url,
    pretendToBeVisual: true,
    runScripts: "dangerously",
    resources: "usable",
    virtualConsole: virtual_console,
  });
  const win = dom.window;
  const doc = win.document;

  // 画布、rAF、存储与网络最小桩（不替代 script 标签加载链路）
  let next_raf_id = 1;
  const raf_callbacks = new Map();
  win.requestAnimationFrame = (fn) => {
    const id = next_raf_id++;
    raf_callbacks.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => {
    raf_callbacks.delete(id);
  };
  const noop = () => {};
  const ctx2d_stub = new Proxy(
    { createLinearGradient: () => ({ addColorStop: noop }), measureText: () => ({ width: 16 }) },
    { get: (target, prop) => (prop in target ? target[prop] : noop) },
  );
  win.HTMLCanvasElement.prototype.getContext = () => ctx2d_stub;
  const orig_gbr = win.HTMLElement.prototype.getBoundingClientRect;
  win.HTMLElement.prototype.getBoundingClientRect = function get_rect() {
    if (this.classList?.contains("gc-arena-shell") || this.tagName === "CANVAS") {
      return { left: 0, top: 180, width: 1000, height: 520, right: 1000, bottom: 700 };
    }
    return orig_gbr.call(this);
  };
  Object.defineProperty(win.HTMLElement.prototype, "clientWidth", {
    get() {
      return this.classList?.contains("gc-arena-shell") ? 1000 : 0;
    },
    configurable: true,
  });
  const store = new Map([["lol-loot-game-center-v1", JSON.stringify({ soundOn: false, difficulty: "ranked" })]]);
  win.deepLegendsPreferenceStorage = {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
    removeItem: (k) => store.delete(k),
  };
  win.fetch = async () => ({ ok: true, status: 200, json: async () => ({ keys: ["D", "F"], flashSlot: 1, mode: "fixed" }) });

  // 通过真实 <script> 标签加载 section-loader.js，并记录 register 调用参数与 load 调用次数
  await new Promise((resolve, reject) => {
    const s = doc.createElement("script");
    s.src = "/section-loader.js";
    s.onload = resolve;
    s.onerror = reject;
    doc.head.append(s);
  });

  const registered_callbacks = new Map();
  let section_load_kite_calls = 0;
  const real_sections = win.deepLegendsSections;
  win.deepLegendsSections = Object.freeze({
    activate: real_sections.activate,
    loadStyle: real_sections.loadStyle,
    listen: real_sections.listen,
    register: (name, cb) => {
      registered_callbacks.set(name, cb);
      return real_sections.register(name, cb);
    },
    load: (name) => {
      if (name === "game-center-kite") section_load_kite_calls += 1;
      return real_sections.load(name);
    },
  });

  // 通过真实 section-loader 激活 game-center
  await win.deepLegendsSections.activate("game-center");
  const panel = doc.getElementById("game-center-panel");
  await wait_until(() => Boolean(panel.querySelector('[data-gc-start="kite-trainer"]')));

  const kite_scripts = () => [...doc.querySelectorAll('script[src="/game-center-kite.js"]')];

  return {
    win,
    doc,
    panel,
    raf_callbacks,
    kite_requests,
    held_responses,
    registered_callbacks,
    kite_scripts,
    get_section_load_kite_calls: () => section_load_kite_calls,
    set_kite_mode: (mode) => {
      kite_mode = mode;
    },
    close: async () => {
      win.dispatchEvent(new win.Event("deep-legends:dispose"));
      win.close();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

test("R351 P4-1 真实 script 标签：首次走 section-loader、register 传内置无捕获函数、退出释放引用与节点、重开绕过 ready 缓存并解除回调", async () => {
  const h = await create_real_script_harness();
  try {
    assert.equal(h.win.deepLegendsKiteMount, undefined, "首次进入前应为 undefined");
    assert.equal(h.kite_scripts().length, 0);

    // 1) 首次进入走A：走 section-loader.load
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");

    assert.equal(h.get_section_load_kite_calls(), 1, "首次应走 deepLegendsSections.load");
    assert.equal(h.kite_requests.length, 1);
    assert.equal(typeof h.win.deepLegendsKiteMount, "function");
    assert.equal(h.registered_callbacks.get("game-center-kite"), h.win.Boolean, "register 回调必须为无捕获的内置 Boolean");
    const first_scripts = h.kite_scripts();
    assert.equal(first_scripts.length, 1);
    assert.equal(first_scripts[0].dataset.sectionModule, "game-center-kite");
    assert.equal(first_scripts[0].onload, null);
    assert.equal(first_scripts[0].onerror, null);

    // 2) 退出走A：释放 deepLegendsKiteMount=null，移除 script，清空 canvas/rAF
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null, "退出后必须置为明确卸载态 null");
    assert.equal(h.kite_scripts().length, 0, "退出后必须移除所属 script 标签");
    assert.equal(h.panel.querySelector("canvas"), null);
    assert.equal(h.raf_callbacks.size, 0);

    // 3) 再次进入走A：必须绕过 section-loader 的 ready 缓存，走本地 script 加载分支
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");

    assert.equal(h.get_section_load_kite_calls(), 1, "卸载态 null 重开不得再走 section-loader.load");
    assert.equal(h.kite_requests.length, 2, "重开必须重新请求本地 /game-center-kite.js");
    assert.equal(typeof h.win.deepLegendsKiteMount, "function");
    const second_scripts = h.kite_scripts();
    assert.equal(second_scripts.length, 1);
    assert.equal(second_scripts[0].dataset.sectionModule, undefined, "重开应走本地 script 分支");
    assert.equal(second_scripts[0].onload, null, "重开加载成功后必须解除 script.onload");
    assert.equal(second_scripts[0].onerror, null, "重开加载成功后必须解除 script.onerror");

    // 4) 再次退出仍彻底释放
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);
    assert.equal(h.raf_callbacks.size, 0);
  } finally {
    await h.close();
  }
});

test("R351 P4-2 真实 script 标签：重开途中离页/进选人保护、kite_p 并发合并、旧回调不破坏新挂载", async () => {
  const h = await create_real_script_harness();
  try {
    // 先完成一次首次加载并退出，进入明确卸载态 null
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);

    // (a) 重开途中离开页面：响应到达后立即卸载 script 与挂载引用且不得挂载画布，随后切回正常服务可重新下载进入
    h.set_kite_mode("hold");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.held_responses.length === 1);
    assert.equal(h.kite_scripts().length, 1);
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:before-section"));
    h.held_responses.shift().resolve_ok();
    await wait_until(() => h.kite_scripts().length === 0 && h.win.deepLegendsKiteMount === null);

    assert.equal(h.kite_scripts().length, 0, "重开途中离页后必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null, "重开途中离页后必须释放 deepLegendsKiteMount 为 null");
    assert.equal(h.panel.querySelector("canvas"), null, "重开途中离页后不得挂载画布");
    assert.equal(h.raf_callbacks.size, 0, "重开途中离页后不得启动 rAF");

    // 切回正常服务并回到游戏中心再次进入，必须重新下载并正常挂载，退出后彻底释放
    const req_before_a_reenter = h.kite_requests.length;
    h.set_kite_mode("ok");
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:section", { detail: { name: "game-center" } }));
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.equal(h.kite_requests.length, req_before_a_reenter + 1, "卸载后再次进入必须重新下载 /game-center-kite.js");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);

    // (b) 重开途中进入选人（ChampSelect）：响应到达后立即卸载且不得挂载
    h.set_kite_mode("hold");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.held_responses.length === 1);
    assert.equal(h.kite_scripts().length, 1);
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect" } }));
    h.held_responses.shift().resolve_ok();
    await wait_until(() => h.kite_scripts().length === 0 && h.win.deepLegendsKiteMount === null);

    assert.equal(h.win.deepLegendsGameCenter.getState().view, "lobby");
    assert.equal(h.kite_scripts().length, 0, "重开途中进选人后必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null, "重开途中进选人后必须释放 deepLegendsKiteMount 为 null");
    assert.equal(h.panel.querySelector("canvas"), null, "重开途中进选人不得挂载画布");
    assert.equal(h.raf_callbacks.size, 0);

    // 切回正常服务，对局结束回到大厅，再次进入必须重新下载并退出回到 null 态
    const req_before_b_reenter = h.kite_requests.length;
    h.set_kite_mode("ok");
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase: "None" } }));
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.equal(h.kite_requests.length, req_before_b_reenter + 1, "进选人卸载后再次进入必须重新下载 /game-center-kite.js");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);

    // (c) 重开途中并发重入（点击进入 -> 离页 -> 在请求未返回前再次进入）：合并为 1 个请求且旧回调不破坏新挂载
    const req_before = h.kite_requests.length;
    h.set_kite_mode("hold");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.held_responses.length === 1);
    h.win.deepLegendsGameCenter.open_lobby();
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();

    assert.equal(h.kite_requests.length, req_before + 1, "kite_p 必须合并并发重开请求");
    assert.equal(h.kite_scripts().length, 1, "并发重开不得插入多个 script 标签");

    h.held_responses.shift().resolve_ok();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.ok(h.panel.querySelector("canvas"), "新挂载必须正常运行，不得被旧回调破坏");
    assert.equal(h.kite_scripts().length, 1);
    assert.equal(h.kite_scripts()[0].onload, null);
    assert.equal(h.kite_scripts()[0].onerror, null);

    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);
  } finally {
    await h.close();
  }
});

test("R351 P4-3 真实 script 标签：重开失败（500 与空脚本）清理节点可重试、多次开合不累积 script、旧实例 destroy 不误清更新一代", async () => {
  const h = await create_real_script_harness();
  try {
    // 首次加载并退出进入 null 态
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);

    // 1) 重开遭遇 HTTP 500：清理失败 script 并可重试
    h.set_kite_mode("error_500");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => Boolean(h.panel.querySelector("[data-gc-retry]")));

    assert.equal(h.kite_scripts().length, 0, "加载 500 失败必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.panel.textContent.includes("ERR_NET_RAW_INTERNAL_500"), false);

    // 2) 重试遭遇空脚本（触发 onload 但未导出 deepLegendsKiteMount）：同样清理 script 并可重试
    h.set_kite_mode("empty_200");
    h.panel.querySelector("[data-gc-retry]").click();
    await wait_until(() => h.kite_requests.length >= 3 && Boolean(h.panel.querySelector("[data-gc-retry]")));
    assert.equal(h.kite_scripts().length, 0, "onload 未导出挂载函数时也必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null);

    // 3) 恢复正常后重试成功挂载
    h.set_kite_mode("ok");
    h.panel.querySelector("[data-gc-retry]").click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.equal(h.kite_scripts().length, 1);
    assert.equal(h.kite_scripts()[0].onload, null);
    assert.equal(h.kite_scripts()[0].onerror, null);
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);

    // 4) 连续 5 轮开合（交替使用返回大厅、切页、进选人）绝不累积 script
    for (let round_i = 0; round_i < 5; round_i += 1) {
      h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
      await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
      assert.equal(h.kite_scripts().length, 1, `第 ${round_i + 1} 轮运行中应仅存在 1 个 script`);
      if (round_i % 3 === 0) {
        h.panel.querySelector("[data-kt-lobby]").click();
      } else if (round_i % 3 === 1) {
        h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:before-section"));
        h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:section", { detail: { name: "game-center" } }));
      } else {
        h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect" } }));
        h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase: "None" } }));
      }
      assert.equal(h.win.deepLegendsKiteMount, null, `第 ${round_i + 1} 轮退出后必须为 null`);
      assert.equal(h.kite_scripts().length, 0, `第 ${round_i + 1} 轮退出后不得残留 script`);
      assert.equal(h.raf_callbacks.size, 0);
    }

    // 5) 代际保护：旧实例 destroy 不得误清更新一代的 deepLegendsKiteMount 与 script
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    const old_mount = h.win.deepLegendsKiteMount;
    const old_script = h.kite_scripts()[0];
    assert.ok(old_script);

    // 模拟更新一代脚本覆盖 window.deepLegendsKiteMount
    const newer_script = h.doc.createElement("script");
    newer_script.src = "/game-center-kite.js";
    await new Promise((resolve, reject) => {
      newer_script.onload = resolve;
      newer_script.onerror = reject;
      h.doc.head.append(newer_script);
    });
    const newer_mount = h.win.deepLegendsKiteMount;
    assert.notEqual(newer_mount, old_mount, "新一代脚本必须生成新的 mount_kite 引用");

    // 销毁旧实例：不得误清 newer_mount，且只移除 old_script
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, newer_mount, "旧实例退出不得误清更新一代 deepLegendsKiteMount");
    assert.equal(old_script.isConnected, false, "旧实例所属 script 必须被移除");
    assert.equal(newer_script.isConnected, true, "更新一代 script 不得被旧实例误删");
    newer_script.remove();
  } finally {
    await h.close();
  }
});

test("R351 P4-4 真实 script 标签：首次加载途中退出及同代 panel 隐藏时立即卸载，切回正常后可重新下载进入", async () => {
  const h = await create_real_script_harness();
  try {
    assert.equal(h.win.deepLegendsKiteMount, undefined, "首次加载前应为 undefined");
    assert.equal(h.get_section_load_kite_calls(), 0);

    // 1) 首次加载途中退回大厅：响应到达后必须移除 script、置 null、不挂载画布与 rAF
    h.set_kite_mode("hold");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.held_responses.length === 1);
    assert.equal(h.get_section_load_kite_calls(), 1, "首次加载应走 deepLegendsSections.load");
    assert.equal(h.kite_scripts().length, 1);

    h.win.deepLegendsGameCenter.open_lobby();
    h.held_responses.shift().resolve_ok();
    await wait_until(() => h.kite_scripts().length === 0 && h.win.deepLegendsKiteMount === null);

    assert.equal(h.kite_scripts().length, 0, "首次加载途中退出后必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null, "首次加载途中退出后必须置为卸载态 null");
    assert.equal(h.panel.querySelector("canvas"), null, "首次加载途中退出后不得挂载画布");
    assert.equal(h.raf_callbacks.size, 0, "首次加载途中退出后不得启动 rAF");

    // 切回正常服务后再次进入：必须绕过 section-loader 缓存走本地 script 重新下载
    h.set_kite_mode("ok");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.equal(h.get_section_load_kite_calls(), 1, "首次卸载为 null 后重入不得再走 section-loader.load");
    assert.equal(h.kite_requests.length, 2, "重入必须重新下载 /game-center-kite.js");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);

    // 2) 同代有效但 panel 已隐藏：加载完成不得挂载且立即卸载，恢复显示后可重新下载进入
    const req_before_hidden = h.kite_requests.length;
    h.set_kite_mode("hold");
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.held_responses.length === 1);
    assert.equal(h.kite_scripts().length, 1);

    h.panel.hidden = true;
    h.held_responses.shift().resolve_ok();
    await wait_until(() => h.kite_scripts().length === 0 && h.win.deepLegendsKiteMount === null);

    assert.equal(h.kite_scripts().length, 0, "同代但 panel 隐藏时必须移除 script 标签");
    assert.equal(h.win.deepLegendsKiteMount, null, "同代但 panel 隐藏时必须置为 null");
    assert.equal(h.panel.querySelector("canvas"), null, "panel 隐藏时不得挂载画布");
    assert.equal(h.raf_callbacks.size, 0, "panel 隐藏时不得启动 rAF");

    h.panel.hidden = false;
    h.set_kite_mode("ok");
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:section", { detail: { name: "game-center" } }));
    assert.equal(h.win.deepLegendsGameCenter.getState().view, "lobby");
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_id, null);
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await wait_until(() => h.win.deepLegendsGameCenter.getState().active_game_state?.phase === "playing");
    assert.equal(h.kite_requests.length, req_before_hidden + 2, "panel 隐藏卸载后再次进入必须重新下载");
    h.panel.querySelector("[data-kt-lobby]").click();
    assert.equal(h.win.deepLegendsKiteMount, null);
    assert.equal(h.kite_scripts().length, 0);
  } finally {
    await h.close();
  }
});
