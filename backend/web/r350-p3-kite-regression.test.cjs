"use strict";

// R350 P3 独立回归单测：
// 1. 1366×661 在 125% 缩放下按实际 1.25 倍绘制（不再降到 0.85），最高 1.5 倍、总像素上限 150 万；
// 2. 倒数 3 秒期间窗口失焦（blur）或切后台（visibilitychange hidden），取消倒数并保持暂停，回来后需重新按继续、重新倒数；
// 3. 血空提前结束时最高只能评 A，S 必须撑满 60 秒。
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const C_ATKT = 2;
const C_STOP = 4;
const E_MEL = 1;

function create_r350_kite_harness({
  dpr = 1.25,
  viewport = { width: 1420, height: 885 },
  shell_rect = { left: 0, top: 204, width: 1366, height: 661 },
} = {}) {
  const html = `<!doctype html><html><body>
    <button id="game-center-button" type="button" aria-pressed="false"></button>
    <input id="global-search-input" type="text">
    <section id="game-center-panel" class="game-center-page"></section>
  </body></html>`;
  const dom = new JSDOM(html, { url: "http://127.0.0.1/", pretendToBeVisual: true, runScripts: "dangerously" });
  const win = dom.window;
  const doc = win.document;

  let fake_now = 1000;
  let next_timer_id = 1;
  const timers = new Map();
  let next_raf_id = 1;
  const raf_callbacks = new Map();

  win.devicePixelRatio = dpr;
  Object.defineProperty(win, "innerWidth", { get: () => viewport.width, configurable: true });
  Object.defineProperty(win, "innerHeight", { get: () => viewport.height, configurable: true });
  win.performance.now = () => fake_now;
  win.setTimeout = (fn, delay = 0) => {
    const id = next_timer_id++;
    timers.set(id, { fn, due: fake_now + Number(delay || 0) });
    return id;
  };
  win.clearTimeout = (id) => timers.delete(id);
  win.requestAnimationFrame = (fn) => {
    const id = next_raf_id++;
    raf_callbacks.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => raf_callbacks.delete(id);

  const noop = () => {};
  const ctx2d_stub = new Proxy(
    { createLinearGradient: () => ({ addColorStop: noop }), measureText: () => ({ width: 16 }) },
    { get: (target, prop) => (prop in target ? target[prop] : noop) },
  );
  win.HTMLCanvasElement.prototype.getContext = () => ctx2d_stub;
  const orig_gbr = win.HTMLElement.prototype.getBoundingClientRect;
  win.HTMLElement.prototype.getBoundingClientRect = function get_rect() {
    if (this.classList?.contains("gc-arena-shell") || this.tagName === "CANVAS") {
      const h = parseFloat(this.style?.getPropertyValue?.("--gc-canvas-h") || "") || shell_rect.height;
      return { left: shell_rect.left, top: shell_rect.top, width: shell_rect.width, height: h, right: shell_rect.left + shell_rect.width, bottom: shell_rect.top + h };
    }
    return orig_gbr.call(this);
  };
  Object.defineProperty(win.HTMLElement.prototype, "clientWidth", {
    get() {
      return this.classList?.contains("gc-arena-shell") ? shell_rect.width : 0;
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

  const sections = new Map();
  let kite_loaded = false;
  win.deepLegendsSections = {
    register: (name, cb) => sections.set(name, cb),
    listen: (type, cb) => win.addEventListener(type, cb),
    load: (name) => {
      if (name === "game-center-kite" && !kite_loaded) {
        kite_loaded = true;
        win.eval(read_web("game-center-kite.js"));
      }
      return Promise.resolve();
    },
  };

  const panel = doc.getElementById("game-center-panel");
  win.eval(read_web("game-center.js"));
  sections.get("game-center")?.({ detail: { name: "game-center" } });

  function advance_time(ms) {
    const target = fake_now + ms;
    while (true) {
      let next_entry = null;
      for (const [id, item] of timers.entries()) {
        if (item.due <= target && (!next_entry || item.due < next_entry.due)) {
          next_entry = { id, ...item };
        }
      }
      if (!next_entry) break;
      fake_now = next_entry.due;
      timers.delete(next_entry.id);
      next_entry.fn();
    }
    fake_now = target;
  }

  async function open_kite() {
    let handle = null;
    win.eval(read_web("game-center-kite.js"));
    kite_loaded = true;
    const orig_mount = win.deepLegendsKiteMount;
    win.deepLegendsKiteMount = (host, ctx) => {
      handle = orig_mount(host, ctx);
      return handle;
    };
    panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await Promise.resolve();
    await new Promise((r) => setImmediate(r));
    assert.ok(handle);
    return handle;
  }

  return {
    win,
    doc,
    panel,
    raf_callbacks,
    advance_time,
    open_kite,
    close: () => {
      win.dispatchEvent(new win.Event("deep-legends:dispose"));
      dom.window.close();
    },
  };
}

test("R350 P3：1366×661在125%缩放按实际1.25倍绘制且总像素<=150万；3秒恢复倒数期间失焦/切后台取消倒数并保持暂停；血空提前结束最高评A而撑满60秒可评S", async () => {
  // 1) 1366×661 在 100% / 125% 缩放与 150% 缩放下的实际绘制倍率与 150 万像素上限验证
  const h_100 = create_r350_kite_harness({ dpr: 1.0 });
  try {
    await h_100.open_kite();
    const ar = h_100.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.w_px, 1366);
    assert.equal(ar.h_px, 661);
    assert.equal(ar.dpr, 1.0);
    assert.equal(ar.cw * ar.ch, 1366 * 661);
  } finally {
    h_100.close();
  }

  const h_125 = create_r350_kite_harness({ dpr: 1.25 });
  try {
    await h_125.open_kite();
    const ar = h_125.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.w_px, 1366);
    assert.equal(ar.h_px, 661);
    assert.ok(Math.abs(ar.dpr - 1.25) < 0.002, "1366×661 @ 125% 必须按 1.25 倍绘制，实际=" + ar.dpr);
    assert.ok(ar.cw * ar.ch <= 1_500_000, "总像素必须 <= 1,500,000，实际=" + ar.cw * ar.ch);
  } finally {
    h_125.close();
  }

  const h_150 = create_r350_kite_harness({
    dpr: 1.5,
    viewport: { width: 1280, height: 780 },
    shell_rect: { left: 0, top: 204, width: 1180, height: 556 },
  });
  try {
    await h_150.open_kite();
    const ar = h_150.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.dpr, 1.5);
    assert.ok(ar.cw * ar.ch <= 1_500_000);
  } finally {
    h_150.close();
  }

  // 2) 恢复倒数 3 秒期间窗口失焦（blur）或切后台（visibilitychange hidden）：必须取消倒数并保持暂停，回来后需重新按继续、重新从 3 秒倒数
  const h_cd = create_r350_kite_harness({ dpr: 1.25 });
  try {
    const api_h = await h_cd.open_kite();
    const t = api_h.test_api;
    t.steps(60, false);

    h_cd.win.dispatchEvent(new h_cd.win.Event("blur"));
    assert.equal(api_h.get_state().paused, true);
    h_cd.panel.querySelector("[data-kt-resume]").click();
    assert.equal(api_h.get_state().resume_cd, 3);
    assert.equal(api_h.get_state().timer_active, true);

    h_cd.advance_time(1000);
    assert.equal(api_h.get_state().resume_cd, 2);

    h_cd.win.dispatchEvent(new h_cd.win.Event("blur"));
    assert.equal(api_h.get_state().paused, true);
    assert.equal(api_h.get_state().resume_cd, 0, "倒数途中失焦必须立即取消倒数");
    assert.equal(api_h.get_state().timer_active, false);
    assert.ok(h_cd.panel.querySelector("[data-kt-resume]"));

    h_cd.advance_time(5000);
    h_cd.win.dispatchEvent(new h_cd.win.Event("focus"));
    assert.equal(api_h.get_state().paused, true, "切回窗口后必须保持暂停");
    assert.equal(h_cd.raf_callbacks.size, 0);

    h_cd.panel.querySelector("[data-kt-resume]").click();
    assert.equal(api_h.get_state().resume_cd, 3);
    h_cd.advance_time(2000);
    assert.equal(api_h.get_state().resume_cd, 1);
    Object.defineProperty(h_cd.doc, "hidden", { value: true, configurable: true });
    h_cd.doc.dispatchEvent(new h_cd.win.Event("visibilitychange"));
    assert.equal(api_h.get_state().paused, true);
    assert.equal(api_h.get_state().resume_cd, 0, "倒数途中切后台必须立即取消倒数");
    assert.equal(api_h.get_state().timer_active, false);

    Object.defineProperty(h_cd.doc, "hidden", { value: false, configurable: true });
    h_cd.doc.dispatchEvent(new h_cd.win.Event("visibilitychange"));
    assert.equal(api_h.get_state().paused, true);
    h_cd.win.dispatchEvent(new h_cd.win.KeyboardEvent("keydown", { key: "Enter", code: "Enter", bubbles: true }));
    assert.equal(api_h.get_state().resume_cd, 3);
    h_cd.advance_time(3000);
    assert.equal(api_h.get_state().paused, false);

    // 3) 血空提前结束（分数 >= 1450）：最高只能评 A；存活撑满 60 秒且分数 >= 1450 才评 S
    t.reset("ezreal", true);
    h_cd.raf_callbacks.clear();
    t.set_pos(500, 500);
    for (let k = 0; k < 24; k += 1) {
      const ei = t.spawn_e(E_MEL, 760, 500, 10);
      t.cmd(C_ATKT, 760, 500, ei);
      t.steps(100, true);
    }
    assert.ok(api_h.get_state().score >= 1600);
    for (let m = 0; m < 3; m += 1) t.spawn_e(E_MEL, 560, 500, 5000);
    t.cmd(C_STOP, 500, 500);
    for (let step_i = 0; step_i < 600 && api_h.get_state().phase === "playing"; step_i += 1) {
      t.steps(1, true);
    }
    const dead_st = api_h.get_state();
    assert.equal(dead_st.phase, "settled");
    assert.equal(dead_st.hp, 0);
    assert.ok(dead_st.score >= 1450);
    assert.equal(h_cd.panel.querySelector("[data-kt-grade]")?.dataset?.ktGrade, "A");

    t.reset("ezreal", true);
    h_cd.raf_callbacks.clear();
    t.set_pos(500, 500);
    for (let k = 0; k < 24; k += 1) {
      const ei = t.spawn_e(E_MEL, 760, 500, 10);
      t.cmd(C_ATKT, 760, 500, ei);
      t.steps(100, true);
    }
    while (api_h.get_state().phase === "playing") {
      t.steps(120, true);
    }
    const full_st = api_h.get_state();
    assert.equal(full_st.phase, "settled");
    assert.ok(full_st.hp > 0);
    assert.equal(full_st.elapsed, 60);
    assert.ok(full_st.score >= 1450);
    assert.equal(h_cd.panel.querySelector("[data-kt-grade]")?.dataset?.ktGrade, "S");
  } finally {
    h_cd.close();
  }
});
