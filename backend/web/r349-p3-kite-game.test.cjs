"use strict";

// R349 P3：游戏中心按需加载小游戏「极限走A」完整单测与 1800 局三策略平衡验证
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const zlib = require("node:zlib");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");

// 指令与类型常量（与 game-center-kite.js 一致）
const C_MOVE = 1;
const C_ATKT = 2;
const C_ATKM = 3;
const C_STOP = 4;
const C_Q = 5;
const C_E = 6;
const E_MEL = 1;
const E_BLZ = 2;
const E_MRG = 3;

function create_kite_harness({
  saved_prefs = null,
  auto_load_kite = true,
  fail_kite_loads = 0,
  dpr = 1.5,
  viewport = { width: 1280, height: 800 },
  shell_rect = { left: 0, top: 180, width: 1000, height: 520 },
} = {}) {
  const html = `<!doctype html><html><body>
    <button id="game-center-button" type="button" aria-pressed="false"></button>
    <input id="global-search-input" type="text">
    <section id="game-center-panel" class="game-center-page" hidden></section>
  </body></html>`;
  const dom = new JSDOM(html, { url: "http://127.0.0.1/", pretendToBeVisual: true, runScripts: "dangerously" });
  const win = dom.window;
  const doc = win.document;

  let fake_now = 1000;
  let next_timer_id = 1;
  const timers = new Map();
  let next_raf_id = 1;
  const raf_callbacks = new Map();
  let raf_req_count = 0;
  let raf_cancel_count = 0;

  win.devicePixelRatio = dpr;
  Object.defineProperty(win, "innerWidth", { get: () => viewport.width, configurable: true });
  Object.defineProperty(win, "innerHeight", { get: () => viewport.height, configurable: true });

  win.performance.now = () => fake_now;
  win.setTimeout = (fn, delay = 0) => {
    const id = next_timer_id++;
    timers.set(id, { fn, due: fake_now + Number(delay || 0) });
    return id;
  };
  win.clearTimeout = (id) => {
    timers.delete(id);
  };
  win.requestAnimationFrame = (fn) => {
    const id = next_raf_id++;
    raf_req_count += 1;
    raf_callbacks.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => {
    if (raf_callbacks.delete(id)) raf_cancel_count += 1;
  };

  const noop = () => {};
  const ctx2d_stub = new Proxy(
    {
      createLinearGradient: () => ({ addColorStop: noop }),
      measureText: () => ({ width: 16 }),
    },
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

  // 追踪 Image 创建与释放
  const created_images = [];
  class FakeImage {
    constructor() {
      this._src = "";
      this.decoding = "async";
      this.complete = false;
      this.naturalWidth = 0;
      this.onload = null;
      this.onerror = null;
      created_images.push(this);
    }
    get src() {
      return this._src;
    }
    set src(val) {
      this._src = String(val || "");
      this.complete = Boolean(this._src);
      this.naturalWidth = this._src ? 64 : 0;
    }
  }
  win.Image = FakeImage;

  // 追踪 Web Audio 单例与静音零创建
  const audio_stats = { created: 0, closed: 0, suspended: 0, resumed: 0, tones: 0 };
  class FakeAudioContext {
    constructor() {
      audio_stats.created += 1;
      this.state = "running";
      this.currentTime = 0;
      this.sampleRate = 22050;
      this.destination = {};
    }
    createOscillator() {
      audio_stats.tones += 1;
      return {
        type: "sine",
        frequency: { setValueAtTime: noop, exponentialRampToValueAtTime: noop },
        connect: noop,
        start: noop,
        stop: noop,
      };
    }
    createGain() {
      return { gain: { setValueAtTime: noop, exponentialRampToValueAtTime: noop }, connect: noop };
    }
    createBiquadFilter() {
      return { type: "lowpass", frequency: { setValueAtTime: noop, exponentialRampToValueAtTime: noop }, connect: noop };
    }
    suspend() {
      this.state = "suspended";
      audio_stats.suspended += 1;
      return Promise.resolve();
    }
    resume() {
      this.state = "running";
      audio_stats.resumed += 1;
      return Promise.resolve();
    }
    close() {
      this.state = "closed";
      audio_stats.closed += 1;
      return Promise.resolve();
    }
  }
  win.AudioContext = FakeAudioContext;

  // 追踪 window / document 监听泄漏
  let active_win_listeners = 0;
  let active_doc_listeners = 0;
  const orig_w_add = win.addEventListener.bind(win);
  const orig_w_rem = win.removeEventListener.bind(win);
  const w_set = new Set();
  win.addEventListener = (type, fn, op) => {
    if (!String(fn).includes("[native code]")) {
      w_set.add({ type: `${type}`, fn });
      active_win_listeners = w_set.size;
    }
    return orig_w_add(type, fn, op);
  };
  win.removeEventListener = (type, fn, op) => {
    for (const item of w_set) {
      if (item.type === `${type}` && item.fn === fn) {
        w_set.delete(item);
        break;
      }
    }
    active_win_listeners = w_set.size;
    return orig_w_rem(type, fn, op);
  };
  const orig_d_add = doc.addEventListener.bind(doc);
  const orig_d_rem = doc.removeEventListener.bind(doc);
  const d_set = new Set();
  doc.addEventListener = (type, fn, op) => {
    if (!String(fn).includes("[native code]")) {
      d_set.add({ type: `${type}`, fn });
      active_doc_listeners = d_set.size;
    }
    return orig_d_add(type, fn, op);
  };
  doc.removeEventListener = (type, fn, op) => {
    for (const item of d_set) {
      if (item.type === `${type}` && item.fn === fn) {
        d_set.delete(item);
        break;
      }
    }
    active_doc_listeners = d_set.size;
    return orig_d_rem(type, fn, op);
  };

  // 偏好存储桩（统计写入次数）
  const storage_map = new Map();
  let storage_writes = 0;
  if (saved_prefs != null) {
    storage_map.set("lol-loot-game-center-v1", typeof saved_prefs === "string" ? saved_prefs : JSON.stringify(saved_prefs));
  }
  win.deepLegendsPreferenceStorage = {
    getItem: (k) => (storage_map.has(k) ? storage_map.get(k) : null),
    setItem: (k, v) => {
      storage_writes += 1;
      storage_map.set(k, String(v));
    },
    removeItem: (k) => storage_map.delete(k),
  };

  win.fetch = async (url) => {
    if (String(url) === "/api/settings/summoner-keys") {
      return { ok: true, status: 200, json: async () => ({ keys: ["D", "F"], flashSlot: 1, mode: "fixed" }) };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  };

  // 按需模块加载桩：支持延迟手动 resolve / reject
  const registered_sections = new Map();
  const pending_loads = [];
  let kite_load_calls = 0;
  let kite_evaluated = false;
  let remaining_failures = fail_kite_loads;

  win.deepLegendsSections = {
    register: (name, cb) => registered_sections.set(name, cb),
    listen: (type, cb) => win.addEventListener(type, cb),
    load: (name) => {
      if (name === "game-center-kite") {
        kite_load_calls += 1;
        if (!auto_load_kite) {
          return new Promise((resolve, reject) => {
            pending_loads.push({
              resolve: () => {
                if (!kite_evaluated) {
                  kite_evaluated = true;
                  win.eval(read_web("game-center-kite.js"));
                }
                resolve();
              },
              reject,
            });
          });
        }
        if (remaining_failures > 0) {
          remaining_failures -= 1;
          return Promise.reject(new Error("ERR_NET_RAW_INTERNAL_503"));
        }
        if (!kite_evaluated) {
          kite_evaluated = true;
          win.eval(read_web("game-center-kite.js"));
        }
        return Promise.resolve();
      }
      return Promise.resolve();
    },
  };

  const panel = doc.getElementById("game-center-panel");
  panel.hidden = false;
  win.eval(read_web("game-center.js"));
  registered_sections.get("game-center")?.({ detail: { name: "game-center" } });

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

  function step_raf(delta_ms = 1000 / 60) {
    fake_now += delta_ms;
    const batch = [...raf_callbacks.entries()];
    raf_callbacks.clear();
    for (const [, fn] of batch) fn(fake_now);
  }

  async function flush_microtasks() {
    await Promise.resolve();
    await Promise.resolve();
    await new Promise((r) => setImmediate(r));
  }

  return {
    dom,
    win,
    doc,
    panel,
    storage_map,
    audio_stats,
    timers,
    raf_callbacks,
    pending_loads,
    created_images,
    get kite_load_calls() {
      return kite_load_calls;
    },
    get kite_evaluated() {
      return kite_evaluated;
    },
    get storage_writes() {
      return storage_writes;
    },
    get active_win_listeners() {
      return active_win_listeners;
    },
    get active_doc_listeners() {
      return active_doc_listeners;
    },
    get raf_req_count() {
      return raf_req_count;
    },
    get raf_cancel_count() {
      return raf_cancel_count;
    },
    advance_time,
    step_raf,
    flush_microtasks,
    close: () => {
      win.dispatchEvent(new win.Event("deep-legends:dispose"));
      dom.window.close();
    },
  };
}

// 挂载并返回沙箱测试句柄（通过 register_mini_game 包装拦截拿到 active handle 的 test_api）
async function open_kite_with_api(h) {
  let latest_handle = null;
  const orig_mount = h.win.deepLegendsKiteMount;
  if (orig_mount) {
    h.win.deepLegendsKiteMount = (host, ctx) => {
      latest_handle = orig_mount(host, ctx);
      return latest_handle;
    };
  } else {
    h.win.eval(read_web("game-center-kite.js"));
    const loaded_mount = h.win.deepLegendsKiteMount;
    h.win.deepLegendsKiteMount = (host, ctx) => {
      latest_handle = loaded_mount(host, ctx);
      return latest_handle;
    };
  }
  h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
  await h.flush_microtasks();
  assert.ok(latest_handle, "应成功挂载极限走A实例");
  return latest_handle;
}

// ---------------------------------------------------------------------------
// 1. 首屏隔离、嵌入声明、Gzip 硬上限、无 WebGL/离屏画布/第三方库、画布像素上限
// ---------------------------------------------------------------------------

test("R349 P3-1 首屏不加载 game-center-kite.js、embedded_assets 完整收录、gzip 严守硬上限且遵守视觉与红线", () => {
  for (const rel of ["index.html", "default/index.html"]) {
    const html = read_web(rel);
    assert.doesNotMatch(html, /game-center-kite\.js/, `${rel} 首屏严禁引入 game-center-kite.js`);
  }

  const embed_go = fs.readFileSync(path.join(web_root, "..", "embedded_assets.go"), "utf8");
  assert.match(embed_go, /\bweb\/game-center-kite\.js\b/, "embedded_assets.go 必须内嵌 web/game-center-kite.js");

  const gc_js = read_web("game-center.js");
  const gc_css = read_web("game-center.css");
  const kite_js = read_web("game-center-kite.js");

  const gc_gz1 = zlib.gzipSync(Buffer.from(gc_js, "utf8"), { level: 1 }).length
    + zlib.gzipSync(Buffer.from(gc_css, "utf8"), { level: 1 }).length;
  const kite_gz1 = zlib.gzipSync(Buffer.from(kite_js, "utf8"), { level: 1 }).length;
  const kite_gz6 = zlib.gzipSync(Buffer.from(kite_js, "utf8"), { level: 6 }).length;

  assert.ok(gc_gz1 <= 15360, `game-center.js + css level=1 gzip=${gc_gz1} > 15360`);
  assert.ok(kite_gz1 <= 16384, `game-center-kite.js level=1 gzip=${kite_gz1} > 16384`);
  assert.ok(kite_gz6 <= 16384, `game-center-kite.js level=6 gzip=${kite_gz6} > 16384`);

  const stripped = kite_js.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
  assert.doesNotMatch(stripped, /\sstyle=["'`$]/, "game-center-kite.js 严禁内联 style=");
  assert.doesNotMatch(kite_js, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "game-center-kite.js 严禁硬编码 hex 色值");
  assert.doesNotMatch(stripped, /\b(?:webgl|webgl2|OffscreenCanvas)\b/i, "只允许单块 Canvas 2D，严禁 WebGL 或离屏画布");
  for (const banned of ["统计口径", "不构成因果", "仅描述赛后关联", "口径为"]) {
    assert.equal(kite_js.includes(banned), false, `出现 R128 违禁词：${banned}`);
  }

  // 验证高分屏大窗口下画布总像素严格 <= 1,500,000 且 DPR <= 1.5
  const h = create_kite_harness({
    dpr: 3,
    viewport: { width: 2560, height: 1440 },
    shell_rect: { left: 0, top: 180, width: 1800, height: 680 },
  });
  try {
    h.win.eval(read_web("game-center-kite.js"));
    h.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    const st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.ok(st.arena.dpr <= 1.5, `DPR 上限必须 <= 1.5，实际=${st.arena.dpr}`);
    assert.ok(
      st.arena.cw * st.arena.ch <= 1_500_000,
      `画布总像素不得超过 150 万：${st.arena.cw}x${st.arena.ch}=${st.arena.cw * st.arena.ch}`,
    );
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 2. 不玩不占、加载途中离开 / 进选人中止启动、加载失败干净重试不露原始报错
// ---------------------------------------------------------------------------

test("R349 P3-2 大厅态不加载走A脚本；加载途中离开或进入选人后加载完成不再启动；加载失败可重试且不显示原始报错", async () => {
  // (a) 打开大厅不加载 game-center-kite.js，加载期间离开页面不再挂载
  const h1 = create_kite_harness({ auto_load_kite: false });
  try {
    assert.equal(h1.kite_load_calls, 0, "仅打开大厅不得加载 game-center-kite.js");
    assert.equal(h1.doc.querySelector("canvas"), null);
    assert.equal(h1.raf_callbacks.size, 0);
    assert.equal(h1.audio_stats.created, 0);

    h1.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    assert.equal(h1.kite_load_calls, 1, "点击开始训练才按需请求 game-center-kite");
    assert.equal(h1.pending_loads.length, 1);

    // 加载尚未完成时离开页面
    h1.win.dispatchEvent(new h1.win.CustomEvent("deep-legends:before-section"));
    h1.pending_loads[0].resolve();
    await h1.flush_microtasks();

    assert.equal(h1.doc.querySelector("canvas"), null, "加载途中离开页面后不得再创建画布");
    assert.equal(h1.raf_callbacks.size, 0, "加载途中离开页面后不得启动动画循环");
    assert.equal(h1.win.deepLegendsGameCenter.getState().active_game_state, null);
  } finally {
    h1.close();
  }

  // (b) 加载期间收到 ChampSelect，加载完成后绝不启动游戏
  const h2 = create_kite_harness({ auto_load_kite: false });
  try {
    h2.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    assert.equal(h2.pending_loads.length, 1);
    h2.win.dispatchEvent(new h2.win.CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect" } }));
    h2.pending_loads[0].resolve();
    await h2.flush_microtasks();

    assert.equal(h2.win.deepLegendsGameCenter.getState().view, "lobby");
    assert.equal(h2.doc.querySelector("canvas"), null, "加载期间进选人后不得再挂载画布");
    assert.equal(h2.raf_callbacks.size, 0);
  } finally {
    h2.close();
  }

  // (c) 加载失败不显示原始报错（ERR_NET_RAW_INTERNAL_503），点击重新加载可正常恢复启动
  const h3 = create_kite_harness({ auto_load_kite: true, fail_kite_loads: 1 });
  try {
    h3.panel.querySelector('[data-gc-start="kite-trainer"]').click();
    await h3.flush_microtasks();

    assert.equal(h3.panel.textContent.includes("ERR_NET_RAW_INTERNAL_503"), false, "严禁显示原始错误文本");
    const retry_btn = h3.panel.querySelector("[data-gc-retry]");
    assert.ok(retry_btn, "加载失败应提供重试按钮");

    retry_btn.click();
    await h3.flush_microtasks();
    assert.ok(h3.panel.querySelector("canvas"), "点击重试后应正常加载并启动极限走A");
    assert.equal(h3.win.deepLegendsGameCenter.getState().active_game_state?.phase, "playing");
  } finally {
    h3.close();
  }
});

// ---------------------------------------------------------------------------
// 3. 1/120s 固定步长跨 60/144/240Hz 一致性、单帧最多补 50ms、低帧率弹道线段不穿透
// ---------------------------------------------------------------------------

test("R349 P3-3 固定 1/120s 步长在 60Hz/144Hz/240Hz 下结果严格一致，单帧最多补 50ms，高速弹道低帧率不穿透", async () => {
  async function run_hz_trace(hz) {
    const h = create_kite_harness();
    try {
      const api_h = await open_kite_with_api(h);
      const t = api_h.test_api;
      t.set_seed(20261230);
      t.reset("ezreal", false);

      const base_now = h.win.performance.now();
      // 用精确时钟对齐总时长 3.0 秒（360 个 1/120s 逻辑步），按固定逻辑步注入相同操作避免浮点帧边界抖动
      const total_frames = Math.round(3 * hz);
      let did_move = false;
      let did_q = false;
      for (let f = 1; f <= total_frames; f += 1) {
        const now = base_now + (f * 1000) / hz;
        t.frame(now);
        const el = api_h.get_state().elapsed;
        if (!did_move && el >= 0.5 - 1e-6) {
          did_move = true;
          t.cmd(C_MOVE, 620, 420);
        }
        if (!did_q && el >= 1.25 - 1e-6) {
          did_q = true;
          const es = t.enemies();
          if (es[0]) t.cmd(C_Q, es[0].x, es[0].y);
        }
      }
      const st = api_h.get_state();
      return {
        elapsed: Math.round(st.elapsed * 120),
        x: Math.round(st.player.x * 100),
        y: Math.round(st.player.y * 100),
        score: st.score,
        q_cd: Math.round(st.player.q_cd * 100),
        hp: st.hp,
      };
    } finally {
      h.close();
    }
  }

  const r60 = await run_hz_trace(60);
  const r144 = await run_hz_trace(144);
  const r240 = await run_hz_trace(240);
  assert.deepEqual(r144, r60, `144Hz 与 60Hz 结果必须一致：144=${JSON.stringify(r144)} vs 60=${JSON.stringify(r60)}`);
  assert.deepEqual(r240, r60, `240Hz 与 60Hz 结果必须一致：240=${JSON.stringify(r240)} vs 60=${JSON.stringify(r60)}`);

  // 单帧卡顿 400ms 时最多只补 50ms（6 个 1/120s 步）且高速弹道按线段扫过必命中不穿透
  const h = create_kite_harness();
  try {
    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;
    t.set_seed(77);
    t.reset("kalista", true);
    t.set_pos(500, 500);
    // 在极近距离放一个薄血敌人，卡莉丝塔 Q 弹速 2400，单帧推进 50ms（位移 120 单位）验证线段扫过命中
    const ei = t.spawn_e(E_MRG, 555, 500, 50);
    assert.ok(ei >= 0);
    t.cmd(C_Q, 900, 500);
    t.steps(30, true); // 完成 0.25s 施法，Q 刚出手
    t.steps(6, true); // 50ms 飞行
    assert.equal(t.enemy(ei), null, "高速直线弹道按线段扫过判定，不得穿透薄目标");

    // 验证 tick 单帧最多补 50ms
    t.reset("ezreal", false);
    t.frame(5000);
    const e0 = api_h.get_state().elapsed;
    t.frame(5400); // 间隔 400ms
    const delta = api_h.get_state().elapsed - e0;
    assert.ok(delta <= 0.05 + 1e-5 && delta >= 0.049, `单帧最多补 50ms，实际补了 ${delta}s`);
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 4. 通用走A手感：前摇内移动取消、前摇后移动不取消、走近再打、A键选最近、指令缓冲不丢
// ---------------------------------------------------------------------------

test("R349 P3-4 前摇内移动取消平A、前摇后移动不取消必中、超出射程先走近再打、A键选离鼠标最近敌人、指令不丢", async () => {
  const h = create_kite_harness();
  try {
    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;

    // 1) 伊泽瑞尔前摇内移动：取消平A、不出伤害、不进冷却、记 1 次取消平A
    t.reset("ezreal", true);
    t.set_pos(600, 500);
    const e1 = t.spawn_e(E_MEL, 1000, 500, 500); // 中心距 400，边缘距 400-54-58=288 <= 550
    t.cmd(C_ATKT, 1000, 500, e1);
    assert.equal(api_h.get_state().player.act, 1, "应进入普攻前摇");
    t.steps(6, true); // 0.05s < 前摇 (~0.145s)
    t.cmd(C_MOVE, 400, 500);
    let st = api_h.get_state();
    assert.equal(st.player.act, 0, "前摇内移动必须立即取消攻击");
    assert.equal(st.player.aa_cd, 0, "取消平A不得进入攻击冷却");
    assert.equal(st.stats.aac, 1, "应记 1 次取消平A");
    assert.equal(st.stats.aaf, 0, "取消平A不得出手弹道");
    assert.equal(t.enemy(e1).hp, 500, "取消平A不得造成伤害");

    // 2) 前摇结束后立刻移动：不取消、普攻弹道必中
    t.reset("ezreal", true);
    t.set_pos(600, 500);
    const e2 = t.spawn_e(E_MEL, 1050, 500, 500);
    t.cmd(C_ATKT, 1050, 500, e2);
    // 排位实战攻速 1.3，前摇 = (1/1.3)*0.18839 ≈ 0.1449s ≈ 18 步
    t.steps(19, true);
    st = api_h.get_state();
    assert.equal(st.stats.aaf, 1, "前摇完成应射出普攻");
    assert.ok(st.player.aa_cd > 0, "出手后进入后摇冷却");
    const x_at_fire = st.player.x;
    t.cmd(C_MOVE, 350, 500);
    t.steps(35, true);
    st = api_h.get_state();
    assert.equal(st.stats.aac, 0, "前摇后移动不得记取消平A");
    assert.ok(st.player.x < x_at_fire - 60, "前摇结束后立刻可以移动拉扯");
    assert.equal(st.stats.aah, 1, "已出手的普攻弹道必须必中");
    assert.ok(t.enemy(e2).hp < 500);

    // 3) 右键超出射程的敌人：先走近到边缘距离 <= 射程再出手
    t.reset("ezreal", true);
    t.set_pos(400, 500);
    const e3 = t.spawn_e(E_MRG, 1300, 500, 500); // 边缘距 900-54-56=790 > 550
    t.enemy(e3);
    t.cmd(C_ATKT, 1300, 500, e3);
    assert.equal(api_h.get_state().player.act, 0, "超出射程时不得原地前摇");
    t.steps(40, true);
    assert.ok(api_h.get_state().player.x > 500, "应先朝目标走近");
    t.steps(90, true);
    assert.ok(api_h.get_state().stats.aaf >= 1, "走近进入边缘射程后自动出手攻击");

    // 4) A 键攻击移动：优先攻击射程内离鼠标最近的敌人；射程内无敌人则朝鼠标移动并在途中自动攻击
    t.reset("vayne", true);
    t.set_pos(600, 500);
    const near_player = t.spawn_e(E_MEL, 820, 500, 500); // 离玩家更近
    const near_mouse = t.spawn_e(E_MEL, 1080, 520, 500); // 仍在 550 边缘射程内，且离鼠标 (1120,520) 更近
    t.cmd(C_ATKM, 1120, 520);
    t.steps(45, true);
    assert.equal(t.enemy(near_player).hp, 500, "A键不得打离鼠标更远的敌人");
    assert.ok(t.enemy(near_mouse).hp < 500, "A键必须命中射程内离鼠标最近的敌人");

    // 射程内无敌人时 A 键朝鼠标走，途中遇到敌人自动攻击（使用近战目标避免莫甘娜反向风筝定身）
    t.reset("vayne", true);
    t.set_pos(350, 500);
    const far_e = t.spawn_e(E_MEL, 1080, 500, 500); // 边缘距 730-112=618 > 550
    t.cmd(C_ATKM, 1400, 500);
    t.steps(65, true);
    assert.ok(api_h.get_state().stats.aaf >= 1 && t.enemy(far_e).hp < 500, "A键移动途中遇到敌人应自动停下攻击");

    // 5) 施法/位移期间输入的最后一次指令不丢，结束后立即接上
    t.reset("ezreal", true);
    t.set_pos(700, 500);
    t.cmd(C_Q, 1200, 500); // 0.25s 施法 (30 步)
    assert.equal(api_h.get_state().player.act, 2);
    t.steps(10, true);
    t.cmd(C_MOVE, 700, 220); // 第一次缓冲指令
    t.steps(5, true);
    t.cmd(C_MOVE, 700, 820); // 最后一次缓冲指令（向下走）
    t.steps(35, true); // 施法结束并立即接上向下移动
    assert.ok(api_h.get_state().player.y > 530, "施法期间最后一次移动指令必须在结束后立即生效");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 5. 三英雄专属技能机制精确验证（伊泽瑞尔 / 薇恩 / 卡莉丝塔）
// ---------------------------------------------------------------------------

test("R349 P3-5 伊泽瑞尔Q减CD不减闪现；薇恩Q重置普攻与不可取消、W三环、E推墙眩晕；卡莉丝塔被动跳跃与拔矛击杀刷新", async () => {
  const h = create_kite_harness();
  try {
    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;

    // --- 伊泽瑞尔 ---
    t.reset("ezreal", true);
    t.set_pos(600, 500);
    const ez_target = t.spawn_e(E_MEL, 950, 500, 800);
    assert.equal(t.flash(650, 500), true);
    t.cmd(C_E, 700, 500);
    t.steps(32, true); // E 落地，E 进入冷却，闪现也在冷却
    const flash_before_q = api_h.get_state().player.flash_cd;
    const e_before_q = api_h.get_state().player.e_cd;
    t.cmd(C_Q, 1200, 500);
    t.steps(30, true); // Q 刚出手（0.25s），此时 q_cd ≈ 4.25s
    const q_right_after_cast = api_h.get_state().player.q_cd;
    t.steps(18, true); // 0.15s 内命中目标
    let st = api_h.get_state();
    assert.ok(q_right_after_cast - st.player.q_cd >= 1.55, `Q 命中应减少 Q 1.5s 冷却：before=${q_right_after_cast}, after=${st.player.q_cd}`);
    assert.ok(e_before_q - st.player.e_cd >= 1.85, `Q 命中应减少 E 1.5s 冷却（含0.4s流逝）：before=${e_before_q}, after=${st.player.e_cd}`);
    assert.ok(Math.abs((flash_before_q - st.player.flash_cd) - 0.4) < 0.03, "Q 命中不得减少闪现冷却");
    assert.ok(t.enemy(ez_target).hp < 800);

    // 伊泽瑞尔 Q 空放不减冷却
    t.reset("ezreal", true);
    t.set_pos(600, 500);
    t.cmd(C_Q, 600, 200); // 无人方向
    t.steps(30, true);
    const q_cast_miss = api_h.get_state().player.q_cd;
    t.steps(60, true); // 0.5s
    assert.ok(Math.abs((q_cast_miss - api_h.get_state().player.q_cd) - 0.5) < 0.03, "Q 未命中不得减冷却");

    // --- 薇恩 ---
    // (a) Q 翻滚重置普攻 + 强化普攻前摇不可取消 + W 三环真伤与换目标清零
    t.reset("vayne", true);
    t.set_pos(600, 500);
    const vn_e1 = t.spawn_e(E_MEL, 980, 500, 1000);
    const vn_e2 = t.spawn_e(E_MEL, 980, 650, 1000);
    t.cmd(C_ATKT, 980, 500, vn_e1);
    t.steps(20, true); // 第 1 发普攻出手，进入 aa_cd
    assert.ok(api_h.get_state().player.aa_cd > 0.4);
    t.cmd(C_Q, 660, 500); // 翻滚立即重置 aa_cd
    t.steps(55, true); // 翻滚结束，第 1 发弹道也已命中（1 环）
    st = api_h.get_state();
    assert.equal(st.player.aa_cd, 0, "翻滚结束后立刻可以攻击");
    assert.ok(st.player.vn_qt > 2, "翻滚后 3 秒强化普攻增益生效");
    assert.equal(st.player.vn_ws, 1);

    // 强化普攻前摇期间输入移动：不能被取消！
    t.cmd(C_ATKT, 980, 500, vn_e1);
    assert.equal(api_h.get_state().player.act, 1);
    t.steps(5, true);
    t.cmd(C_MOVE, 400, 500); // 试图取消前摇
    assert.equal(api_h.get_state().stats.aac, 0, "薇恩 Q 后的强化普攻前摇不能被移动取消");
    t.steps(35, true); // 第 2 环命中
    assert.equal(api_h.get_state().player.vn_ws, 2);

    // 第 3 次普攻触发三环额外伤害并清零层数
    const hp_before_3rd = t.enemy(vn_e1).hp;
    t.steps(90, true);
    t.cmd(C_ATKT, 980, 500, vn_e1);
    t.steps(40, true);
    const dmg_3rd = hp_before_3rd - t.enemy(vn_e1).hp;
    assert.ok(dmg_3rd >= 68 + 102 - 1, `第 3 环应造成普攻+三环额外伤害，实际=${dmg_3rd}`);
    assert.equal(api_h.get_state().player.vn_ws, 0, "触发三环后层数归零");

    // 换目标清空原目标三环
    t.steps(90, true);
    t.cmd(C_ATKT, 980, 500, vn_e1);
    t.steps(40, true);
    assert.equal(api_h.get_state().player.vn_ws, 1);
    t.steps(90, true);
    t.cmd(C_ATKT, 980, 650, vn_e2);
    t.steps(40, true);
    assert.equal(api_h.get_state().player.vn_ws, 1, "切换攻击目标后旧目标层数清空并从 1 重新计");

    // (b) 薇恩 E 推墙眩晕 1.5s + 追加伤害 vs 空地不撞墙不眩晕
    t.reset("vayne", true);
    const wall_x = api_h.get_state().arena.wall;
    t.set_pos(wall_x + 480, 500);
    const near_wall_e = t.spawn_e(E_BLZ, wall_x + 220, 500, 600); // 往左击退 475 必撞左墙
    t.cmd(C_E, wall_x + 220, 500);
    t.steps(65, true);
    assert.ok(t.enemy(near_wall_e).stun > 1.0, `撞墙应眩晕 1.5s，当前剩余=${t.enemy(near_wall_e).stun}`);
    assert.equal(api_h.get_state().stats.wls, 1);
    assert.ok(t.enemy(near_wall_e).hp <= 600 - 62 - 108 + 1, "撞墙应追加额外伤害");

    t.reset("vayne", true);
    t.set_pos(700, 500);
    const open_e = t.spawn_e(E_BLZ, 950, 500, 600); // 往右击退 475 落点 1425，场地宽 >2000 不撞墙
    t.cmd(C_E, 950, 500);
    t.steps(75, true);
    assert.equal(t.enemy(open_e).stun, 0, "未撞到场地边缘墙不得眩晕");
    assert.equal(api_h.get_state().stats.wls, 0);

    // --- 卡莉丝塔 ---
    // (a) 前摇不可取消 + 前摇内移动触发被动跳跃 + 跳跃中不能攻击
    t.reset("kalista", true);
    t.set_pos(800, 500);
    const kl_e = t.spawn_e(E_MEL, 1180, 500, 1200);
    t.cmd(C_ATKT, 1180, 500, kl_e);
    assert.equal(api_h.get_state().player.act, 1);
    t.steps(8, true);
    t.cmd(C_MOVE, 500, 500); // 背向目标移动（期望背向跳 225）
    assert.equal(api_h.get_state().stats.aac, 0, "卡莉丝塔普攻前摇不能被移动取消");
    // 推进到前摇刚结束进入跳跃（act === 3）
    let entered_dash = false;
    for (let k = 0; k < 45; k += 1) {
      t.steps(1, true);
      if (api_h.get_state().player.act === 3) {
        entered_dash = true;
        // 跳跃中尝试平A不能立即打断跳跃出手
        const aaf_mid = api_h.get_state().stats.aaf;
        t.cmd(C_ATKT, 1180, 500, kl_e);
        assert.equal(api_h.get_state().player.act, 3, "跳跃中不能打断跳跃攻击");
        assert.equal(api_h.get_state().stats.aaf, aaf_mid);
        break;
      }
    }
    assert.equal(entered_dash, true, "前摇中输入移动必须在出手后立即触发跳跃");
    t.steps(40, true);
    assert.equal(api_h.get_state().stats.hops, 1);
    assert.ok(Math.abs((800 - api_h.get_state().player.x) - 225) < 12, `背向跳跃距离应约 225，实际=${800 - api_h.get_state().player.x}`);

    // (b) 前摇中最后一次指令不是移动就不跳
    t.reset("kalista", true);
    t.set_pos(800, 500);
    const kl_e2 = t.spawn_e(E_MEL, 1180, 500, 1200);
    t.cmd(C_ATKT, 1180, 500, kl_e2);
    t.steps(6, true);
    t.cmd(C_MOVE, 500, 500); // 先输入移动
    t.steps(4, true);
    t.cmd(C_STOP, 500, 500); // 最后一次指令改为停止（非移动）
    t.steps(60, true);
    assert.equal(api_h.get_state().stats.hops, 0, "前摇中最后一次指令不是移动时不得触发跳跃");
    assert.equal(api_h.get_state().player.x, 800);

    // (c) 普攻与Q插矛，E 拔矛击杀立即刷新冷却且不打断移动，未击杀进入 8s 冷却
    t.reset("kalista", true);
    t.set_pos(800, 500);
    const spear_low = t.spawn_e(E_MEL, 1150, 500, 80); // 1 普攻(37) + 1 Q(64) -> Q 直接死？设 120 血：37+64=101 剩 19 血含 2 根矛，E(33+21=54) 必杀！
    t.enemy(spear_low);
    const kl_kill = t.spawn_e(E_MEL, 1150, 540, 120);
    // 先移除 spear_low 保持单目标清晰
    t.reset("kalista", true);
    t.set_pos(800, 500);
    const target_kill = t.spawn_e(E_MEL, 1150, 500, 120);
    t.cmd(C_ATKT, 1150, 500, target_kill);
    t.steps(55, true); // 1 发普攻命中 -> 剩 83 血，1 根矛
    assert.equal(t.enemy(target_kill).spears, 1);
    t.cmd(C_STOP, 800, 500); // 先停下持续攻击指令，防止 Q 施法完毕立刻自动接第 2 发不可取消普攻
    t.cmd(C_Q, 1150, 500);
    t.steps(50, true); // Q 命中 -> 剩 19 血，2 根矛
    assert.equal(t.enemy(target_kill).spears, 2);

    // 开始向下移动同时按 E 拔矛：击杀刷新 E 冷却且不打断向下移动
    t.cmd(C_MOVE, 800, 820);
    t.steps(6, true);
    const y_before_rend = api_h.get_state().player.y;
    t.cmd(C_E, 1150, 500);
    assert.equal(t.enemy(target_kill), null, "E 拔矛应击杀残血目标");
    assert.equal(api_h.get_state().player.e_cd, 0, "E 拔矛击杀必须立即刷新冷却");
    assert.equal(api_h.get_state().stats.rnk, 1);
    t.steps(12, true);
    assert.ok(api_h.get_state().player.y > y_before_rend + 20, "E 拔矛不得打断当前移动");

    // 未击杀时 E 进入 8 秒冷却
    const tank_e = t.spawn_e(E_BLZ, 1100, 700, 500);
    t.cmd(C_ATKT, 1100, 700, tank_e);
    t.steps(65, true);
    assert.ok(t.enemy(tank_e).spears >= 1);
    t.cmd(C_E, 1100, 700);
    assert.ok(api_h.get_state().player.e_cd >= 7.9, `拔矛未击杀应进入 8s 冷却，实际=${api_h.get_state().player.e_cd}`);
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 6. 敌人与公平保护：近战走开打空、禁锢禁位移不禁普攻、双控>=0.6s间隔与0.8s免控、80单位擦肩躲控计分
// ---------------------------------------------------------------------------

test("R349 P3-6 近战走开打空、莫甘娜禁锢禁移动位移但可普攻放技能、控制间隔与免控保护、80单位内擦肩才计躲开", async () => {
  const h = create_kite_harness();
  try {
    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;

    // 1) 近战靠近后 0.35s 前摇，走出范围打空不扣血
    t.reset("ezreal", true);
    t.set_pos(800, 500);
    const mel = t.spawn_e(E_MEL, 960, 500, 300); // 边缘距 160-112=48 <= 68
    t.steps(30, true); // 0.25s 触发近战 0.35s 挥砍前摇
    assert.ok(t.enemy(mel).cast > 0, "近战应进入 0.35s 攻击前摇");
    t.flash(450, 500); // 闪现拉开
    t.steps(50, true);
    assert.equal(api_h.get_state().hp, 5, "走出近战挥砍范围后应打空不扣血");

    // 2) 莫甘娜命中禁锢 1.2s：不能移动/位移/闪现，但可以普攻与放非位移技能；结束后有 0.8s 免控
    t.reset("ezreal", true);
    t.set_pos(800, 500);
    const mrg = t.spawn_e(E_MRG, 1180, 500, 500);
    // 等莫甘娜出 Q 命中站桩玩家
    for (let k = 0; k < 300 && api_h.get_state().player.root_t <= 0; k += 1) t.steps(1, true);
    assert.ok(api_h.get_state().player.root_t > 1.0, "应被莫甘娜暗影禁锢命中 1.2s");
    assert.equal(api_h.get_state().hp, 4);

    const rx = api_h.get_state().player.x;
    t.cmd(C_MOVE, 500, 500);
    t.steps(10, true);
    assert.equal(api_h.get_state().player.x, rx, "禁锢期间不能移动");
    assert.equal(t.flash(500, 500), false, "禁锢期间不能闪现");
    t.cmd(C_E, 500, 500);
    assert.equal(api_h.get_state().player.e_cd, 0, "禁锢期间不能施放伊泽瑞尔 E 位移");

    // 禁锢期间可以普攻和放 Q（在射程内放置一名近战目标用于验证被禁锢普攻）
    const root_dummy = t.spawn_e(E_MEL, rx + 300, 500, 500);
    t.cmd(C_Q, rx + 300, 500);
    assert.ok(api_h.get_state().player.q_cd > 0, "禁锢期间可以施放非位移技能 Q");
    t.steps(35, true); // Q 施法完成后仍处于 1.2s 禁锢内
    assert.ok(api_h.get_state().player.root_t > 0.5, "仍处于禁锢状态");
    t.cmd(C_ATKT, t.enemy(root_dummy).x, t.enemy(root_dummy).y, root_dummy);
    t.steps(25, true);
    assert.ok(api_h.get_state().stats.aaf >= 1, "禁锢期间可以正常普攻");

    // 推进到禁锢结束，检查 0.8s 免控保护
    for (let k = 0; k < 160 && api_h.get_state().player.root_t > 0; k += 1) t.steps(1, true);
    assert.ok(api_h.get_state().player.imm_t >= 0.78, "被控结束后必须获得 0.8s 不再受控保护");

    // 3) 两个控制技能间隔 >= 0.6s
    t.reset("ezreal", true);
    t.set_pos(700, 500);
    const b1 = t.spawn_e(E_BLZ, 1380, 420, 500);
    const m1 = t.spawn_e(E_MRG, 1380, 580, 500);
    const cast_starts = [];
    let prev_b = 0;
    let prev_m = 0;
    for (let k = 0; k < 420; k += 1) {
      t.steps(1, true);
      const eb = t.enemy(b1)?.cast || 0;
      const em = t.enemy(m1)?.cast || 0;
      if (eb > 0 && prev_b === 0) cast_starts.push(api_h.get_state().elapsed);
      if (em > 0 && prev_m === 0) cast_starts.push(api_h.get_state().elapsed);
      prev_b = eb;
      prev_m = em;
    }
    assert.ok(cast_starts.length >= 2, "双控敌人应先后施放控制技能");
    for (let i = 1; i < cast_starts.length; i += 1) {
      assert.ok(cast_starts[i] - cast_starts[i - 1] >= 0.6, `两次控制技能间隔必须 >= 0.6s，实际=${cast_starts[i] - cast_starts[i - 1]}`);
    }

    // 4) 躲避得分判定：弹道离身体 <= 80 单位且未命中才算躲开（+30分），站远处不得分
    t.set_seed(42);
    t.reset("ezreal", true);
    t.set_pos(500, 500);
    t.spawn_e(E_BLZ, 1250, 500, 500);
    // 等布里茨出钩后，微移使弹道擦过身体 <= 80 单位（玩家半径54+钩半径70=124，中心距在 130..195 即间隙 6..71 <= 80）
    let hooked_proj = false;
    for (let k = 0; k < 320; k += 1) {
      t.steps(1, true);
      if (!hooked_proj && t.cc_projs().length > 0) {
        hooked_proj = true;
        const pj = t.cc_projs()[0];
        // 将玩家放到弹道法线方向偏移 165（边缘间隙 ≈ 165 - 54 - 70 = 41 <= 80）
        const sp = Math.hypot(pj.vx, pj.vy);
        const nx = -pj.vy / sp;
        const ny = pj.vx / sp;
        t.set_pos(pj.x + (pj.vx / sp) * 300 + nx * 165, pj.y + (pj.vy / sp) * 300 + ny * 165);
      }
    }
    assert.equal(api_h.get_state().stats.dod, 1, "距离身体 80 单位内擦肩躲过应计 1 次躲开");
    assert.ok(api_h.get_state().score >= 30, "擦肩躲开应得 30 分");

    // 站极远处（距离弹道 > 300 单位）不得分
    t.set_seed(42);
    t.reset("ezreal", true);
    t.set_pos(500, 500);
    t.spawn_e(E_BLZ, 1250, 500, 500);
    let moved_far = false;
    for (let k = 0; k < 320; k += 1) {
      t.steps(1, true);
      if (!moved_far && t.cc_projs().length > 0) {
        moved_far = true;
        t.set_pos(300, 160); // 远离弹道轨迹 > 300 单位
      }
    }
    assert.equal(api_h.get_state().stats.dod, 0, "站远处未擦肩不得计为躲开");
    assert.equal(api_h.get_state().score, 0, "站远处不得分");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 7. 对局中途切换英雄 100 次、失焦暂停与 3 秒恢复倒数、进选人销毁、静音零 AudioContext、旧存档兼容
// ---------------------------------------------------------------------------

test("R349 P3-7 对局中途切换英雄100次无残留且复用画布循环监听；失焦暂停倒数3秒不计入本局；进选人彻底释放；兼容旧存档", async () => {
  const legacy_malphite_prefs = {
    flashKey: "D",
    soundOn: false,
    strictKey: true,
    fogMode: true,
    difficulty: "ranked",
    malphite: { bestMs: 162, bestStreak: 9, attempts: 20, dodges: 18 },
  };
  const h = create_kite_harness({ saved_prefs: legacy_malphite_prefs });
  try {
    const win_listeners_lobby = h.active_win_listeners;
    const doc_listeners_lobby = h.active_doc_listeners;

    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;
    const first_canvas = h.panel.querySelector("canvas");
    const base_listeners = api_h.get_state().counts.listeners;

    // 声音关闭时不创建 AudioContext
    t.cmd(C_Q, 900, 500);
    t.steps(40, false);
    assert.equal(h.audio_stats.created, 0, "音效关闭时严禁创建 AudioContext");

    // 对局中途连切英雄 100 次：制造弹道、插矛、三环、冷却后切换，检查零残留与复用不重建
    const hero_cycle = ["ezreal", "vayne", "kalista"];
    for (let i = 0; i < 100; i += 1) {
      t.cmd(C_Q, 1100, 500);
      const es = t.enemies();
      if (es[0]) t.cmd(C_ATKT, es[0].x, es[0].y, es[0].idx);
      t.steps(22, false);
      const next_hero = hero_cycle[(i + 1) % 3];
      h.panel.querySelector(`[data-kt-hero="${next_hero}"]`).click();

      const st = api_h.get_state();
      assert.equal(st.hero, next_hero);
      assert.equal(st.counts.projs, 0, `第 ${i + 1} 次切换后不得残留弹道`);
      assert.equal(st.player.q_cd, 0, `第 ${i + 1} 次切换后不得残留 Q 冷却`);
      assert.equal(st.player.e_cd, 0, `第 ${i + 1} 次切换后不得残留 E 冷却`);
      assert.equal(st.player.vn_ws, 0, `第 ${i + 1} 次切换后不得残留三环`);
      for (const rem_e of t.enemies()) {
        assert.equal(rem_e.spears, 0, "新开局敌人身上不得残留矛层数");
      }
      assert.equal(st.counts.listeners, base_listeners, "100 次切换监听数量必须严格不变");
      assert.equal(h.raf_callbacks.size, 1, "100 次切换动画循环始终复用单飞");
      assert.equal(h.panel.querySelector("canvas"), first_canvas, "画布必须原地复用不重建");
      // 仅当前激活英雄按钮内含 <img>，其余两个英雄按钮不含 <img>
      const btn_imgs = [...h.panel.querySelectorAll("[data-kt-hero] img")];
      assert.equal(btn_imgs.length, 1, "顶栏英雄切换只能加载当前英雄头像");
    }
    // 旧英雄 Image 已被释放（src 置空）
    const active_imgs = h.created_images.filter((im) => im.src !== "");
    assert.ok(active_imgs.length <= 4, `运行期仅保留当前英雄与当前阶段敌人头像，实际活跃=${active_imgs.length}`);

    // 开启音效后最多只创建 1 个 AudioContext
    h.panel.querySelector("[data-gc-sound]").click();
    t.cmd(C_Q, 1100, 500);
    t.steps(40, false);
    t.flash(700, 450);
    assert.equal(h.audio_stats.created, 1, "整个小游戏最多创建 1 个 AudioContext");

    // 失焦自动暂停 -> 0 RAF；恢复时先倒数 3 秒，暂停和倒数时间均不计入本局 elapsed
    const elapsed_before_pause = api_h.get_state().elapsed;
    h.win.dispatchEvent(new h.win.Event("blur"));
    assert.equal(api_h.get_state().paused, true);
    assert.equal(h.raf_callbacks.size, 0, "暂停时不得跑动画循环");

    h.advance_time(15_000); // 后台停留 15 秒
    assert.equal(api_h.get_state().elapsed, elapsed_before_pause, "暂停时间不得计入本局");

    h.panel.querySelector("[data-kt-resume]").click();
    assert.equal(api_h.get_state().resume_cd, 3, "点击继续应进入 3 秒倒数");
    assert.equal(h.raf_callbacks.size, 0, "倒数期间不跑游戏帧循环");
    h.advance_time(2000);
    assert.equal(api_h.get_state().resume_cd, 1);
    assert.equal(api_h.get_state().paused, true);
    h.advance_time(1000);
    assert.equal(api_h.get_state().paused, false, "倒数 3 秒结束恢复游戏");
    assert.equal(api_h.get_state().elapsed, elapsed_before_pause, "3 秒倒数时间不得扣除局内时间");
    assert.equal(h.raf_callbacks.size, 1);

    // 结算存档：按「英雄 + 难度」分别保存，结算时只写一次，且完整保留石头人旧战绩；自定义攻速打开不计入最高分
    const writes_before_settle = h.storage_writes;
    t.steps(7300, false); // 跑满 60 秒进入结算
    assert.equal(api_h.get_state().phase, "settled");
    assert.equal(h.raf_callbacks.size, 0, "结算态不得跑动画循环");
    assert.equal(h.storage_writes, writes_before_settle + 1, "成绩在结算时只写一次");

    const saved_after = JSON.parse(h.storage_map.get("lol-loot-game-center-v1"));
    assert.deepEqual(saved_after.malphite, legacy_malphite_prefs.malphite, "必须完整兼容保留石头人战绩");
    const current_hero = api_h.get_state().hero;
    assert.equal(saved_after.kite.hero, current_hero, "记住上次选的英雄");
    assert.ok(saved_after.kite.records[`${current_hero}_ranked`], "按英雄+难度保存战绩");

    // 打开自定义攻速跑完一局，不得写入最高分或局数
    const rec_snapshot = JSON.stringify(saved_after.kite.records);
    h.panel.querySelector("[data-kt-cas]").click();
    assert.equal(api_h.get_state().custom_as_on, true);
    const writes_cas = h.storage_writes;
    t.steps(7300, false);
    assert.equal(api_h.get_state().phase, "settled");
    assert.equal(h.storage_writes, writes_cas, "自定义攻速开启时结算不得写入最高分存档");
    assert.equal(JSON.stringify(JSON.parse(h.storage_map.get("lol-loot-game-center-v1")).kite.records), rec_snapshot);

    // 进入选人 / 游戏启动 / 对局中 / 重连立即销毁并释放全部资源（画布/音频/监听/定时器/RAF 全归 0）
    for (const gp of ["ChampSelect", "GameStart", "InProgress", "Reconnect"]) {
      h.win.deepLegendsGameCenter.open_game("kite-trainer", h.panel);
      await h.flush_microtasks();
      const cv = h.panel.querySelector("canvas");
      assert.ok(cv && cv.width > 0);
      h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase: gp } }));
      assert.equal(cv.width, 0);
      assert.equal(cv.height, 0);
      assert.equal(cv.isConnected, false);
      assert.equal(h.raf_callbacks.size, 0);
      assert.equal(h.timers.size, 0);
      assert.equal(h.active_win_listeners, win_listeners_lobby, `${gp} 销毁后 window 监听必须归零回大厅基线`);
      assert.equal(h.active_doc_listeners, doc_listeners_lobby, `${gp} 销毁后 document 监听必须归零回大厅基线`);
    }
    assert.equal(h.audio_stats.closed, h.audio_stats.created, "销毁后 AudioContext 必须全部 close");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 8. 三英雄 × 三种自动策略 × 200 局（共 1800 局）平衡与评分验证
// ---------------------------------------------------------------------------

test("R349 P3-8 三英雄 × 三种自动策略各跑 200 局：正常走A明显最高，站桩与只跑不打均拿不到 B 以上，三英雄均分差 <= 15%", async () => {
  const h = create_kite_harness({ saved_prefs: { soundOn: false, difficulty: "ranked" } });
  try {
    const api_h = await open_kite_with_api(h);
    const t = api_h.test_api;
    const grade_of = (s, full = true) => (s >= 1450 && full ? "S" : s >= 1050 ? "A" : s >= 700 ? "B" : s >= 360 ? "C" : "D");

    function run_bot_round(hero_id, strategy, seed) {
      t.set_seed(seed);
      t.reset(hero_id, false);
      // 停掉异步 RAF，完全由 1/120s 确定性步进驱动完整 60s（7200 步）
      h.raf_callbacks.clear();

      for (let tick = 0; tick < 7200; tick += 1) {
        const st = api_h.get_state();
        if (st.phase !== "playing") break;

        if (tick % 6 === 0 && strategy !== "stand_still") {
          const px = st.player.x;
          const py = st.player.y;
          const aw = st.arena.aw;
          const ah = st.arena.ah;
          const projs = t.cc_projs();
          const enemies = t.enemies();

          // 检测飞向玩家的控制弹道并横向躲避
          let dodge_x = null;
          let dodge_y = null;
          for (const pj of projs) {
            const dx = px - pj.x;
            const dy = py - pj.y;
            const sp = Math.hypot(pj.vx, pj.vy) || 1;
            const ux = pj.vx / sp;
            const uy = pj.vy / sp;
            const along = dx * ux + dy * uy;
            const perp = dx * (-uy) + dy * ux;
            if (along > -40 && along < 680 && Math.abs(perp) < 185) {
              const side = perp >= 0 ? 1 : -1;
              dodge_x = px + (-uy) * side * 260;
              dodge_y = py + ux * side * 260;
              if (dodge_y < 140 || dodge_y > ah - 140) dodge_y = py - ux * side * 260;
              if (dodge_x < 140 || dodge_x > aw - 140) dodge_x = px - (-uy) * side * 260;
              break;
            }
          }

          if (strategy === "run_only") {
            if (dodge_x != null) {
              t.cmd(C_MOVE, dodge_x, dodge_y);
            } else {
              // 绕场远离最近敌人，不普攻不放伤害技能，同时避免故意擦弹道刷躲避分
              const ang = tick * 0.018;
              t.cmd(C_MOVE, aw * 0.5 + Math.cos(ang) * (aw * 0.34), ah * 0.5 + Math.sin(ang) * (ah * 0.32));
            }
          } else if (strategy === "normal_kite") {
            // 选取离玩家最近敌人拉扯走A并施放技能
            let best_e = null;
            let best_d = 1e9;
            for (const e of enemies) {
              const d = Math.hypot(e.x - px, e.y - py) - st.player.r - e.r;
              if (d < best_d) {
                best_d = d;
                best_e = e;
              }
            }

            if (dodge_x != null) {
              if (hero_id === "vayne" && st.player.q_cd <= 0 && st.player.act !== 1) {
                t.cmd(C_Q, dodge_x, dodge_y);
              } else if (hero_id === "ezreal" && st.player.e_cd <= 0 && best_d < 220) {
                t.cmd(C_E, dodge_x, dodge_y);
              } else if (st.player.act !== 1 || hero_id === "kalista") {
                t.cmd(C_MOVE, dodge_x, dodge_y);
              }
            } else if (best_e) {
              const dx = px - best_e.x;
              const dy = py - best_e.y;
              const dist = Math.hypot(dx, dy) || 1;
              // 保持在射程边缘环绕拉扯，避免退入死角
              const orbit_x = best_e.x + (dx / dist) * (st.player.range * 0.86) + (-dy / dist) * 140;
              const orbit_y = best_e.y + (dy / dist) * (st.player.range * 0.86) + (dx / dist) * 140;
              const kite_x = Math.min(aw - 130, Math.max(130, orbit_x));
              const kite_y = Math.min(ah - 130, Math.max(130, orbit_y));

              if (hero_id === "kalista") {
                // 卡莉丝塔：拔矛斩杀或叠满 4 层拔矛；前摇期间输入拉扯方向触发被动跳
                if (st.player.e_cd <= 0 && best_e.spears >= 1 && (best_e.hp <= 33 + 21 * (best_e.spears - 1) || best_e.spears >= 5)) {
                  t.cmd(C_E, best_e.x, best_e.y);
                } else if (st.player.act === 1) {
                  t.cmd(C_MOVE, kite_x, kite_y);
                } else if (st.player.q_cd <= 0 && st.player.act === 0 && best_d <= 980) {
                  t.cmd(C_Q, best_e.x, best_e.y);
                } else if (st.player.aa_cd <= 0 && st.player.act === 0) {
                  t.cmd(C_ATKT, best_e.x, best_e.y, best_e.idx);
                } else if (st.player.act === 0) {
                  t.cmd(C_MOVE, kite_x, kite_y);
                }
              } else if (hero_id === "ezreal") {
                if (st.player.act !== 1) {
                  if (st.player.e_cd <= 0 && best_d < 150) {
                    t.cmd(C_E, kite_x, kite_y);
                  } else if (st.player.q_cd <= 0 && best_d <= 980) {
                    t.cmd(C_Q, best_e.x, best_e.y);
                  } else if (st.player.aa_cd <= 0 && best_d <= st.player.range) {
                    t.cmd(C_ATKT, best_e.x, best_e.y, best_e.idx);
                  } else {
                    t.cmd(C_MOVE, best_d > st.player.range ? best_e.x : kite_x, best_d > st.player.range ? best_e.y : kite_y);
                  }
                }
              } else {
                // 薇恩：普攻后接 Q 重置普攻，近身或靠墙用 E 推开
                if (st.player.act !== 1) {
                  const near_wall = best_e.x < 360 || best_e.x > aw - 360 || best_e.y < 360 || best_e.y > ah - 360;
                  if (st.player.e_cd <= 0 && best_d <= 540 && (near_wall || best_d < 130)) {
                    t.cmd(C_E, best_e.x, best_e.y);
                  } else if (st.player.q_cd <= 0 && st.player.aa_cd > 0.22 && best_d <= st.player.range + 120) {
                    t.cmd(C_Q, kite_x, kite_y);
                  } else if (st.player.aa_cd <= 0 && best_d <= st.player.range) {
                    t.cmd(C_ATKT, best_e.x, best_e.y, best_e.idx);
                  } else {
                    t.cmd(C_MOVE, best_d > st.player.range ? best_e.x : kite_x, best_d > st.player.range ? best_e.y : kite_y);
                  }
                }
              }
            }
          }
        } else if (strategy === "stand_still" && tick % 12 === 0) {
          // 站着不动（允许原地平A射程内贴脸敌人，绝不移动、不躲技能）
          const st_s = api_h.get_state();
          if (st_s.player.act === 0 && st_s.player.aa_cd <= 0) {
            t.cmd(C_ATKM, st_s.player.x, st_s.player.y);
          }
        }
        t.steps(1, false);
      }

      const end_st = api_h.get_state();
      const dom_grade = h.panel.querySelector("[data-kt-grade]")?.dataset?.ktGrade
        || grade_of(end_st.score, end_st.hp > 0 && end_st.elapsed >= 60);
      return { score: end_st.score, grade: dom_grade, kills: end_st.stats.kills };
    }

    const summary = {};
    for (const hero_id of ["ezreal", "vayne", "kalista"]) {
      summary[hero_id] = {};
      for (const strategy of ["stand_still", "run_only", "normal_kite"]) {
        let sum = 0;
        let max_s = 0;
        let min_s = 1e9;
        const grades = { S: 0, A: 0, B: 0, C: 0, D: 0 };
        for (let g = 0; g < 200; g += 1) {
          const r = run_bot_round(hero_id, strategy, 10000 + g * 97);
          sum += r.score;
          if (r.score > max_s) max_s = r.score;
          if (r.score < min_s) min_s = r.score;
          grades[r.grade] += 1;
        }
        summary[hero_id][strategy] = { avg: Math.round(sum / 200), min: min_s, max: max_s, grades };
      }

      const st_stand = summary[hero_id].stand_still;
      const st_run = summary[hero_id].run_only;
      const st_kite = summary[hero_id].normal_kite;

      // 站着不动与只跑不打 200 局内绝不能拿到 B 及以上（S/A/B 局数必须为 0）
      assert.equal(
        st_stand.grades.S + st_stand.grades.A + st_stand.grades.B,
        0,
        `${hero_id} 站着不动出现 B 以上评级：${JSON.stringify(st_stand)}`,
      );
      assert.equal(
        st_run.grades.S + st_run.grades.A + st_run.grades.B,
        0,
        `${hero_id} 只跑不打出现 B 以上评级：${JSON.stringify(st_run)}`,
      );
      assert.ok(
        st_kite.avg > Math.max(st_stand.avg, st_run.avg) * 2.5 && st_kite.avg >= 1000,
        `${hero_id} 正常走A分数必须明显最高：${JSON.stringify(summary[hero_id])}`,
      );
    }

    const kite_avgs = ["ezreal", "vayne", "kalista"].map((k) => summary[k].normal_kite.avg);
    const max_avg = Math.max(...kite_avgs);
    const min_avg = Math.min(...kite_avgs);
    const spread = (max_avg - min_avg) / max_avg;
    console.log("R349_P3_1800_GAMES_SUMMARY:", JSON.stringify({ summary, spread_pct: Number((spread * 100).toFixed(2)) }));
    assert.ok(
      spread <= 0.15,
      `三英雄正常走A 200 局平均分差距必须 <= 15%：avgs=${JSON.stringify(kite_avgs)}, spread=${(spread * 100).toFixed(2)}%`,
    );
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// 9. R350 P3 回归：1366×661 @ 125% 缩放按 1.25 倍绘制（上限 1.5 倍 / 150 万像素）、3 秒倒数失焦或切后台取消倒数保持暂停、血空提前结束最高评 A
// ---------------------------------------------------------------------------

test("R350 P3：1366×661在125%缩放按实际1.25倍绘制且总像素<=150万；3秒恢复倒数期间失焦/切后台取消倒数并保持暂停；血空提前结束最高评A而撑满60秒可评S", async () => {
  // 1) 1366×661 在 100% / 125% / 150% 缩放下的实际绘制倍率与 150 万总像素硬上限验证
  const h_100 = create_kite_harness({
    dpr: 1.0,
    viewport: { width: 1420, height: 885 },
    shell_rect: { left: 0, top: 204, width: 1366, height: 661 },
  });
  try {
    await open_kite_with_api(h_100);
    const ar = h_100.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.w_px, 1366);
    assert.equal(ar.h_px, 661);
    assert.equal(ar.dpr, 1.0);
    assert.equal(ar.cw * ar.ch, 1366 * 661);
  } finally {
    h_100.close();
  }

  const h_125 = create_kite_harness({
    dpr: 1.25,
    viewport: { width: 1420, height: 885 },
    shell_rect: { left: 0, top: 204, width: 1366, height: 661 },
  });
  try {
    await open_kite_with_api(h_125);
    const ar = h_125.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.w_px, 1366);
    assert.equal(ar.h_px, 661);
    assert.ok(Math.abs(ar.dpr - 1.25) < 0.002, `1366×661 @ 125% 必须按 1.25 倍绘制（绝不能降为 0.85），实际 dpr=${ar.dpr}`);
    assert.ok(ar.cw * ar.ch <= 1_500_000, `总像素必须 <= 1,500,000，实际=${ar.cw * ar.ch}`);
  } finally {
    h_125.close();
  }

  const h_150_fit = create_kite_harness({
    dpr: 1.5,
    viewport: { width: 1280, height: 780 },
    shell_rect: { left: 0, top: 204, width: 1180, height: 556 },
  });
  try {
    await open_kite_with_api(h_150_fit);
    const ar = h_150_fit.win.deepLegendsGameCenter.getState().active_game_state.arena;
    assert.equal(ar.dpr, 1.5, "未超 150 万像素时 150% 缩放按完整 1.5 倍绘制");
    assert.ok(ar.cw * ar.ch <= 1_500_000);
  } finally {
    h_150_fit.close();
  }

  // 2) 恢复倒数 3 秒期间窗口失焦（blur）或切后台（visibilitychange hidden）：必须立即取消倒数并保持暂停，回来后需重新按继续、重新从 3 秒倒数
  const h_cd = create_kite_harness({ saved_prefs: { soundOn: false, difficulty: "ranked" } });
  try {
    const api_h = await open_kite_with_api(h_cd);
    const t = api_h.test_api;
    t.steps(60, false);

    // 首次失焦暂停 -> 点继续开始 3 秒倒数 -> 倒数过 1 秒（剩 2 秒）时再次失焦（blur）
    h_cd.win.dispatchEvent(new h_cd.win.Event("blur"));
    assert.equal(api_h.get_state().paused, true);
    h_cd.panel.querySelector("[data-kt-resume]").click();
    assert.equal(api_h.get_state().resume_cd, 3);
    assert.equal(api_h.get_state().timer_active, true);

    h_cd.advance_time(1000);
    assert.equal(api_h.get_state().resume_cd, 2);

    // 倒数途中失焦：必须取消倒数定时器、清零 resume_cd、重新显示继续按钮并保持暂停
    h_cd.win.dispatchEvent(new h_cd.win.Event("blur"));
    assert.equal(api_h.get_state().paused, true);
    assert.equal(api_h.get_state().resume_cd, 0, "倒数途中失焦必须立即取消倒数");
    assert.equal(api_h.get_state().timer_active, false, "倒数定时器必须已清除");
    assert.ok(h_cd.panel.querySelector("[data-kt-resume]"), "必须重新展示继续按钮");

    // 即使时间流逝 5 秒并触发 focus 回来，也绝不能自动恢复开局
    h_cd.advance_time(5000);
    h_cd.win.dispatchEvent(new h_cd.win.Event("focus"));
    assert.equal(api_h.get_state().paused, true, "切回窗口后必须保持暂停，等待用户重新点击继续");
    assert.equal(h_cd.raf_callbacks.size, 0);

    // 再次点击继续，重新从 3 开始倒数；并在倒数剩 1 秒时模拟 visibilitychange 切后台同样取消倒数
    h_cd.panel.querySelector("[data-kt-resume]").click();
    assert.equal(api_h.get_state().resume_cd, 3, "重新点击继续必须重新从 3 秒开始倒数");
    h_cd.advance_time(2000);
    assert.equal(api_h.get_state().resume_cd, 1);
    Object.defineProperty(h_cd.doc, "hidden", { value: true, configurable: true });
    h_cd.doc.dispatchEvent(new h_cd.win.Event("visibilitychange"));
    assert.equal(api_h.get_state().paused, true);
    assert.equal(api_h.get_state().resume_cd, 0, "倒数途中切后台必须取消倒数");
    assert.equal(api_h.get_state().timer_active, false);

    // 恢复前台后重新按 Enter 重新倒数满 3 秒才真正恢复
    Object.defineProperty(h_cd.doc, "hidden", { value: false, configurable: true });
    h_cd.doc.dispatchEvent(new h_cd.win.Event("visibilitychange"));
    assert.equal(api_h.get_state().paused, true);
    h_cd.win.dispatchEvent(new h_cd.win.KeyboardEvent("keydown", { key: "Enter", code: "Enter", bubbles: true }));
    assert.equal(api_h.get_state().resume_cd, 3);
    h_cd.advance_time(3000);
    assert.equal(api_h.get_state().paused, false, "重新倒数满 3 秒后正常恢复");

    // 3) 血空提前结束（分数 >= 1450）：最高只能评 A，绝不能评 S；撑满 60 秒且分数 >= 1450 才评 S
    t.reset("ezreal", true);
    h_cd.raf_callbacks.clear();
    t.set_pos(500, 500);
    // 连续击杀脆皮近战刷到 > 1600 分（>= 1450 S 线），随后让近战贴身在 < 60 秒把 5 格血砍空提前结束
    for (let k = 0; k < 24; k += 1) {
      const ei = t.spawn_e(E_MEL, 760, 500, 10);
      t.cmd(C_ATKT, 760, 500, ei);
      t.steps(100, true);
    }
    assert.ok(api_h.get_state().score >= 1600, `刷分应超过 1450 S 线，实际=${api_h.get_state().score}`);
    assert.ok(api_h.get_state().elapsed < 30, "当前仍在 60 秒中途");

    // 放 3 个高血近战贴脸把玩家砍到 hp=0 提前结束
    for (let m = 0; m < 3; m += 1) t.spawn_e(E_MEL, 560, 500, 5000);
    t.cmd(C_STOP, 500, 500);
    for (let step_i = 0; step_i < 600 && api_h.get_state().phase === "playing"; step_i += 1) {
      t.steps(1, true);
    }
    const dead_st = api_h.get_state();
    assert.equal(dead_st.phase, "settled");
    assert.equal(dead_st.hp, 0);
    assert.ok(dead_st.elapsed < 60);
    assert.ok(dead_st.score >= 1450);
    assert.equal(
      h_cd.panel.querySelector("[data-kt-grade]")?.dataset?.ktGrade,
      "A",
      `血空提前结束即使分数=${dead_st.score}>=1450 也最高只能评 A`,
    );

    // 对照：分数 >= 1450 且存活撑满 60 秒（hp > 0）正常评 S
    t.reset("ezreal", true);
    h_cd.raf_callbacks.clear();
    t.set_pos(500, 500);
    for (let k = 0; k < 24; k += 1) {
      const ei = t.spawn_e(E_MEL, 760, 500, 10);
      t.cmd(C_ATKT, 760, 500, ei);
      t.steps(100, true);
    }
    // 场上无敌人，安全撑满剩余时间到 60 秒
    while (api_h.get_state().phase === "playing") {
      t.steps(120, true);
    }
    const full_st = api_h.get_state();
    assert.equal(full_st.phase, "settled");
    assert.ok(full_st.hp > 0);
    assert.equal(full_st.elapsed, 60);
    assert.ok(full_st.score >= 1450);
    assert.equal(
      h_cd.panel.querySelector("[data-kt-grade]")?.dataset?.ktGrade,
      "S",
      "存活撑满 60 秒且分数 >= 1450 应评为 S",
    );
  } finally {
    h_cd.close();
  }
});
