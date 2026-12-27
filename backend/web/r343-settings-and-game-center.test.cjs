"use strict";

// R343 T05：P6 闪现位置按搭配设置 + 游戏中心按搭配不同步 + P9 游戏中心尺寸与等比画布
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const clone = (v) => JSON.parse(JSON.stringify(v));
const tick = () => new Promise(setImmediate);

const EXPECTED_PAIR_ITEMS = [
  ["14", "闪现 + 点燃"],
  ["12", "闪现 + 传送"],
  ["7", "闪现 + 治疗"],
  ["21", "闪现 + 屏障"],
  ["1", "闪现 + 净化"],
  ["3", "闪现 + 虚弱"],
  ["6", "闪现 + 幽灵疾步"],
  ["11", "闪现 + 惩戒"],
  ["32", "闪现 + 标记（雪球）"],
  ["other", "闪现 + 其他技能"],
];

function create_settings_harness({
  initial_keys = { keys: ["D", "F"], flashSlot: 0, mode: "fixed", pairSlots: {}, pairInitialized: false },
  spells_catalog = [
    { id: 4, name: "闪现", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_flash.png" },
    { id: 14, name: "引燃", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_ignite.png" },
    { id: 12, name: "传送", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_teleport.png" },
    { id: 7, name: "治疗术", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_heal.png" },
    { id: 21, name: "屏障", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_barrier.png" },
    { id: 1, name: "净化", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_boost.png" },
    { id: 3, name: "虚弱", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_exhaust.png" },
    { id: 6, name: "幽灵疾步", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_haste.png" },
    { id: 11, name: "惩戒", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_smite.png" },
    { id: 32, name: "标记", iconPath: "/lol-game-data/assets/DATA/Spells/Icons2D/Summoner_Mark.png" },
  ],
} = {}) {
  let state_keys = clone(initial_keys);
  const writes = [];
  const changed_events = [];
  const h = require("./update-harness.cjs").harness(undefined, (url, options = {}) => {
    if (url === "/api/settings/summoner-keys") {
      if (options.method === "PUT") {
        const patch = JSON.parse(options.body);
        writes.push(clone(patch));
        state_keys = {
          ...state_keys,
          ...patch,
          ...(Object.hasOwn(patch, "pairSlots") ? { pairSlots: clone(patch.pairSlots) } : {}),
        };
      }
      return Promise.resolve({ ok: true, json: async () => clone(state_keys) });
    }
    if (url === "/api/gameplay/summoner-spells") {
      return Promise.resolve({ ok: true, json: async () => ({ spells: clone(spells_catalog) }) });
    }
    return Promise.resolve({ ok: true, json: async () => ({}) });
  });

  h.w.addEventListener("deep-legends:summoner-keys-changed", (e) => {
    changed_events.push(clone(e.detail));
  });

  let initialize;
  h.w.deepLegendsSections = { register: (_name, fn) => { initialize = fn; } };
  h.w.eval(read_web("settings-preferences.js"));
  initialize();

  return {
    ...h,
    writes,
    changed_events,
    get_state_keys: () => clone(state_keys),
    set_state_keys: (next) => { state_keys = clone(next); },
  };
}

function create_p9_game_center_harness({
  summoner_keys_response = { keys: ["D", "F"], flashSlot: 0, mode: "fixed", pairSlots: {} },
  saved_prefs = null,
  viewport = { width: 1600, height: 960 },
  shell_layout = { left: 48, top: 200, width: 1400, fb_height: 42 },
  random_value = 0.5,
} = {}) {
  const html = `<!doctype html><html><body>
    <button id="game-center-button" type="button" aria-pressed="false"></button>
    <div id="app-scroll" class="app-scroll">
      <main class="shell">
        <section id="game-center-panel" class="game-center-page" hidden></section>
        <section id="overview-panel" class="panel gameplay-panel"></section>
      </main>
    </div>
  </body></html>`;
  const dom = new JSDOM(html, { url: "http://127.0.0.1/", pretendToBeVisual: true, runScripts: "dangerously" });
  const win = dom.window;
  const doc = win.document;

  const vp = { ...viewport };
  const layout = { ...shell_layout };
  Object.defineProperty(win, "innerWidth", { get: () => vp.width, configurable: true });
  Object.defineProperty(win, "innerHeight", { get: () => vp.height, configurable: true });
  Object.defineProperty(win, "devicePixelRatio", { get: () => 1, configurable: true });

  // 追踪 ResizeObserver 观察对象，允许测试模拟容器缩放通知
  const resize_observers = [];
  win.ResizeObserver = class FakeResizeObserver {
    constructor(cb) {
      this.cb = cb;
      this.targets = new Set();
      resize_observers.push(this);
    }
    observe(el) { this.targets.add(el); }
    unobserve(el) { this.targets.delete(el); }
    disconnect() { this.targets.clear(); }
  };

  let fake_now = 1000;
  let next_timer_id = 1;
  const timers = new Map();
  let next_raf_id = 1;
  const raf_callbacks = new Map();

  win.performance.now = () => fake_now;
  win.Math.random = () => random_value;
  win.setTimeout = (fn, delay = 0) => {
    const id = next_timer_id++;
    timers.set(id, { fn, due: fake_now + Number(delay || 0) });
    return id;
  };
  win.clearTimeout = (id) => { timers.delete(id); };
  win.requestAnimationFrame = (fn) => {
    const id = next_raf_id++;
    raf_callbacks.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => { raf_callbacks.delete(id); };

  // 记录 Canvas2D 的 scale() 调用，验证 X/Y 等比无拉伸
  const scale_calls = [];
  const noop = () => {};
  const grad_stub = { addColorStop: noop };
  const ctx2d_stub = new Proxy(
    {
      createLinearGradient: () => grad_stub,
      measureText: () => ({ width: 20 }),
      scale: (sx, sy) => { scale_calls.push([sx, sy]); },
    },
    { get: (target, prop) => (prop in target ? target[prop] : noop) },
  );
  win.HTMLCanvasElement.prototype.getContext = () => ctx2d_stub;

  // 为关键布局节点提供受控几何尺寸（响应动态 --gc-canvas-h 变化）
  const orig_rect = win.Element.prototype.getBoundingClientRect;
  win.Element.prototype.getBoundingClientRect = function mock_rect() {
    if (this.id === "app-scroll") {
      return { left: 0, top: 0, width: vp.width, height: vp.height, right: vp.width, bottom: vp.height };
    }
    if (this.classList?.contains("gc-arena-shell")) {
      const h = parseFloat(this.style?.getPropertyValue?.("--gc-canvas-h")) || 440;
      const total = h + layout.fb_height;
      return { left: layout.left, top: layout.top, width: layout.width, height: total, right: layout.left + layout.width, bottom: layout.top + total };
    }
    if (this.classList?.contains("gc-feedback-bar")) {
      return { left: layout.left, top: layout.top + 440, width: layout.width, height: layout.fb_height, right: layout.left + layout.width, bottom: layout.top + 440 + layout.fb_height };
    }
    if (this.classList?.contains("gc-canvas")) {
      const shell = this.closest?.(".gc-arena-shell");
      const h = parseFloat(shell?.style?.getPropertyValue?.("--gc-canvas-h")) || this.height || 440;
      return { left: layout.left, top: layout.top, width: layout.width, height: h, right: layout.left + layout.width, bottom: layout.top + h };
    }
    return orig_rect.call(this);
  };
  Object.defineProperty(win.HTMLElement.prototype, "clientWidth", {
    get() {
      if (this.classList?.contains("gc-arena-shell")) return layout.width;
      return 0;
    },
    configurable: true,
  });

  // 最小 Web Audio 桩
  class FakeAudioContext {
    constructor() { this.state = "running"; this.currentTime = 0; this.sampleRate = 22050; this.destination = {}; }
    createOscillator() { return { type: "sine", frequency: { setValueAtTime: noop, exponentialRampToValueAtTime: noop }, connect: noop, start: noop, stop: noop }; }
    createGain() { return { gain: { setValueAtTime: noop, exponentialRampToValueAtTime: noop }, connect: noop }; }
    createBiquadFilter() { return { type: "lowpass", frequency: { setValueAtTime: noop, exponentialRampToValueAtTime: noop }, connect: noop }; }
    createBuffer(_ch, len) { return { getChannelData: () => new Float32Array(len) }; }
    createBufferSource() { return { buffer: null, connect: noop, start: noop }; }
    suspend() { this.state = "suspended"; return Promise.resolve(); }
    resume() { this.state = "running"; return Promise.resolve(); }
    close() { this.state = "closed"; return Promise.resolve(); }
  }
  win.AudioContext = FakeAudioContext;

  const storage_map = new Map();
  if (saved_prefs != null) {
    storage_map.set("lol-loot-game-center-v1", typeof saved_prefs === "string" ? saved_prefs : JSON.stringify(saved_prefs));
  }
  win.deepLegendsPreferenceStorage = {
    getItem: (k) => (storage_map.has(k) ? storage_map.get(k) : null),
    setItem: (k, v) => { storage_map.set(k, String(v)); },
    removeItem: (k) => { storage_map.delete(k); },
  };

  win.fetch = async (url) => {
    if (String(url) === "/api/settings/summoner-keys") {
      return { ok: true, status: 200, json: async () => clone(summoner_keys_response) };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  };

  const registered = new Map();
  win.deepLegendsSections = {
    register: (name, cb) => registered.set(name, cb),
    listen: (type, cb) => win.addEventListener(type, cb),
  };

  const panel = doc.getElementById("game-center-panel");
  panel.hidden = false;
  win.eval(read_web("game-center.js"));
  registered.get("game-center")?.({ detail: { name: "game-center" } });

  function advance_to_next_timer() {
    let next = null;
    for (const [id, item] of timers.entries()) {
      if (!next || item.due < next.due) next = { id, ...item };
    }
    assert.ok(next, "期望存在待触发定时器");
    fake_now = next.due;
    timers.delete(next.id);
    next.fn();
  }

  function advance_time(ms) {
    const target = fake_now + ms;
    while (true) {
      let next = null;
      for (const [id, item] of timers.entries()) {
        if (item.due <= target && (!next || item.due < next.due)) next = { id, ...item };
      }
      if (!next) break;
      fake_now = next.due;
      timers.delete(next.id);
      next.fn();
    }
    fake_now = target;
  }

  function step_raf(delta_ms = 16) {
    fake_now += delta_ms;
    const batch = [...raf_callbacks.entries()];
    raf_callbacks.clear();
    for (const [, fn] of batch) fn(fake_now);
  }

  function resize_window({ width, height, shell_width, shell_top }) {
    if (width != null) vp.width = width;
    if (height != null) vp.height = height;
    if (shell_width != null) layout.width = shell_width;
    if (shell_top != null) layout.top = shell_top;
    win.dispatchEvent(new win.Event("resize"));
    for (const obs of resize_observers) {
      if (obs.targets.size > 0) obs.cb([...obs.targets].map((target) => ({ target })));
    }
  }

  return {
    dom,
    win,
    doc,
    panel,
    scale_calls,
    resize_observers,
    advance_to_next_timer,
    advance_time,
    step_raf,
    resize_window,
    flush_microtasks: async () => { await Promise.resolve(); await Promise.resolve(); await tick(); },
    close: () => dom.window.close(),
  };
}

// ---------------------------------------------------------------------------
// P6 测试：双 HTML、设置页按搭配交互与事件派发、demo 兼容、游戏中心不同步
// ---------------------------------------------------------------------------

test("R343 P6-1 双 HTML 闪现位置说明文案与三段按钮骨架严格同步且无硬编码裸色", () => {
  const snapshots = [];
  for (const rel of ["index.html", "default/index.html"]) {
    const dom = new JSDOM(read_web(rel));
    try {
      const card = dom.window.document.querySelector(".ac-setting-flash");
      assert.ok(card, `${rel} 缺少 .ac-setting-flash`);
      assert.equal(card.querySelector("p")?.textContent.trim(), "应用对局页推荐时，闪现放在哪个键");

      const host = card.querySelector("#setting-flash-keys");
      assert.ok(host, `${rel} 缺少 #setting-flash-keys`);
      const buttons = [...host.querySelectorAll("button")];
      assert.equal(buttons.length, 3, `${rel} 分段按钮应为 3 项`);
      assert.equal(buttons[0].disabled, true);
      assert.equal(buttons[1].disabled, true);
      assert.equal(buttons[2].disabled, false);
      assert.equal(buttons[2].dataset.flashMode, "pair");
      assert.ok(buttons[2].textContent.includes("按搭配"));
      assert.ok(!buttons[2].textContent.includes("⌄"), "R345 P5：箭头改用标准 SVG，不再使用文字字符 ⌄");
      const caretSvg = buttons[2].querySelector("svg.ac-flash-caret");
      assert.ok(caretSvg, "按搭配按钮应内嵌标准箭头 SVG");
      assert.equal(caretSvg.querySelector("path")?.getAttribute("d"), "m6 9 6 6 6-6");
      snapshots.push(card.outerHTML);
    } finally {
      dom.window.close();
    }
  }
  assert.equal(snapshots[0], snapshots[1], "index.html 与 default/index.html 的闪现位置卡片必须严格一致");

  const css = read_web("settings-preferences.css");
  assert.match(css, /\.ac-flash-pairs\s*\{[^}]*grid-template-columns:\s*repeat\(2,\s*minmax\(0,\s*1fr\)\)/);
  assert.match(css, /\.ac-flash-pair-row\s*\{[^}]*height:\s*48px/);
  assert.match(css, /\.ac-flash-icon\s*\{[^}]*width:\s*28px[^}]*height:\s*28px/);
  assert.doesNotMatch(css, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "settings-preferences.css 不得包含硬编码 hex");
});

test("R343 P6-2 首次切入按搭配继承原固定键位，再点按搭配只折展不取消，切回固定保留映射并派发变更事件", async () => {
  const h = create_settings_harness({
    initial_keys: { keys: ["D", "F"], flashSlot: 0, mode: "fixed", pairSlots: {}, pairInitialized: false },
  });
  try {
    await tick();
    await tick();

    const host = h.get("setting-flash-keys");
    const buttons = () => [...host.querySelectorAll("button")];
    assert.equal(buttons().length, 3);
    assert.equal(buttons()[0].getAttribute("aria-pressed"), "true");
    assert.equal(buttons()[2].getAttribute("aria-pressed"), "false");

    const get_panel = () => h.get("setting-flash-pairs");
    assert.ok(!get_panel() || get_panel().hidden, "固定模式下按搭配面板应收起");

    // 首次点击 [按搭配 ⌄]：切入 pair 模式、展开面板、10 项全部继承原 flashSlot=0 并立即 PUT + 派发事件
    buttons()[2].click();
    await tick();
    await tick();

    assert.equal(h.writes.length, 1);
    assert.equal(h.writes[0].mode, "pair");
    assert.equal(h.writes[0].pairInitialized, true);
    for (const [key] of EXPECTED_PAIR_ITEMS) {
      assert.equal(h.writes[0].pairSlots[key], 0, `首次切换应为 ${key} 继承原固定键位 0`);
    }
    assert.equal(h.changed_events.length, 1);
    assert.equal(h.changed_events[0].mode, "pair");
    assert.equal(buttons()[0].getAttribute("aria-pressed"), "false");
    assert.equal(buttons()[2].getAttribute("aria-pressed"), "true");
    assert.equal(buttons()[2].getAttribute("aria-expanded"), "true");
    assert.equal(get_panel().hidden, false);

    // 再次点击 [按搭配 ⌄]：仅收起面板，不发送 PUT，不取消 pair 模式
    buttons()[2].click();
    await tick();
    assert.equal(h.writes.length, 1, "已处于按搭配模式时再点不得取消或写接口");
    assert.equal(buttons()[2].getAttribute("aria-pressed"), "true");
    assert.equal(buttons()[2].getAttribute("aria-expanded"), "false");
    assert.equal(get_panel().hidden, true);

    // 第三次点击 [按搭配 ⌄]：仅重新展开面板，仍不发送 PUT
    buttons()[2].click();
    await tick();
    assert.equal(h.writes.length, 1);
    assert.equal(buttons()[2].getAttribute("aria-expanded"), "true");
    assert.equal(get_panel().hidden, false);

    // 修改点燃（"14"）到槽位 1，然后切回固定 F（槽位 1）：保留 pairSlots 并收起面板
    get_panel().querySelector('[data-pair-key="14"] [data-pair-slot="1"]').click();
    await tick();
    await tick();
    assert.equal(h.get_state_keys().pairSlots["14"], 1);
    assert.equal(h.changed_events.length, 2);

    buttons()[1].click();
    await tick();
    await tick();
    assert.equal(h.get_state_keys().mode, "fixed");
    assert.equal(h.get_state_keys().flashSlot, 1);
    assert.equal(h.get_state_keys().pairSlots["14"], 1, "切回固定模式必须保留既有 pairSlots");
    assert.equal(get_panel().hidden, true, "切回固定模式必须收起按搭配面板");
    assert.equal(h.changed_events.length, 3);
    assert.equal(h.changed_events[2].mode, "fixed");

    // 再点已选固定键 F：取消固定选择（flashSlot: null），仍保留 pairSlots
    buttons()[1].click();
    await tick();
    await tick();
    assert.equal(h.get_state_keys().mode, "fixed");
    assert.equal(h.get_state_keys().flashSlot, null);
    assert.equal(h.get_state_keys().pairSlots["14"], 1);
    assert.equal(h.changed_events.length, 4);

    // 再次切入按搭配（pairInitialized 已为 true）：不得覆盖既有映射
    buttons()[2].click();
    await tick();
    await tick();
    assert.equal(h.get_state_keys().mode, "pair");
    assert.equal(h.get_state_keys().pairSlots["14"], 1);
    assert.equal(h.get_state_keys().pairSlots["12"], 0);
    assert.equal(get_panel().hidden, false);
  } finally {
    h.close();
  }
});

test("R343 P6-3 10 项精确顺序、图标左右跟随、再点取消显「按推荐」、真实键名与空键禁用", async () => {
  const h = create_settings_harness({
    initial_keys: { keys: ["N", "M"], flashSlot: 1, mode: "fixed", pairSlots: {}, pairInitialized: false },
  });
  try {
    await tick();
    await tick();
    const host = h.get("setting-flash-keys");
    host.querySelector('[data-flash-mode="pair"]').click();
    await tick();
    await tick();

    const panel = h.get("setting-flash-pairs");
    assert.ok(panel && !panel.hidden);
    const rows = [...panel.querySelectorAll(".ac-flash-pair-row")];
    assert.equal(rows.length, 10);
    assert.deepEqual(
      rows.map((row) => [row.dataset.pairKey, row.querySelector(".ac-flash-pair-name")?.textContent.trim()]),
      EXPECTED_PAIR_ITEMS,
    );

    // 继承 flashSlot=1（右侧 M）：每行图标顺序必须为 [搭档, 闪现]，键名显示客户端真实键 N / M
    const ignite_row = panel.querySelector('[data-pair-key="14"]');
    const icon_ids = (row) => [...row.querySelectorAll(".ac-flash-icon")].map((n) => n.dataset.spellId);
    assert.deepEqual(icon_ids(ignite_row), ["14", "4"], "闪现在右侧槽位 1 时应排在右图标位");
    assert.deepEqual(
      [...ignite_row.querySelectorAll("[data-pair-slot]")].map((b) => b.textContent.trim()),
      ["N", "M"],
      "每行小分段按钮必须显示客户端真实键名",
    );
    assert.equal(ignite_row.querySelector('[data-pair-slot="1"]').getAttribute("aria-pressed"), "true");
    assert.equal(ignite_row.querySelector(".ac-flash-default-tag"), null);

    // 点击左侧槽位 0（N）：图标立即切换为 [闪现, 点燃]
    ignite_row.querySelector('[data-pair-slot="0"]').click();
    await tick();
    await tick();
    const ignite_after_left = panel.querySelector('[data-pair-key="14"]');
    assert.deepEqual(icon_ids(ignite_after_left), ["4", "14"], "闪现在左侧槽位 0 时应排在左图标位");
    assert.equal(ignite_after_left.querySelector('[data-pair-slot="0"]').getAttribute("aria-pressed"), "true");

    // 再点一次已选项（槽位 0）：从 pairSlots 删除 "14"，行内清晰显示「按推荐」并派发事件
    const events_before = h.changed_events.length;
    ignite_after_left.querySelector('[data-pair-slot="0"]').click();
    await tick();
    await tick();
    assert.equal(Object.hasOwn(h.get_state_keys().pairSlots, "14"), false, "再点已选项必须从 pairSlots 删除该键");
    assert.equal(h.changed_events.length, events_before + 1);
    const ignite_after_cancel = panel.querySelector('[data-pair-key="14"]');
    assert.equal(ignite_after_cancel.querySelector(".ac-flash-default-tag")?.textContent.trim(), "按推荐");
    assert.equal(ignite_after_cancel.querySelector('[data-pair-slot="0"]').getAttribute("aria-pressed"), "false");
    assert.equal(ignite_after_cancel.querySelector('[data-pair-slot="1"]').getAttribute("aria-pressed"), "false");

    // 其他技能行（"other"）使用占位矢量图标并同样支持左右切换
    const other_row = panel.querySelector('[data-pair-key="other"]');
    assert.ok(other_row.querySelector('[data-spell-id="other"] svg'), "其他技能行右侧搭档应有精简矢量图标");
    assert.deepEqual(icon_ids(other_row), ["other", "4"]);

    // 键位为空时小号按钮显示 — 并禁用
    h.set_state_keys({ ...h.get_state_keys(), keys: ["", ""] });
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:section", { detail: { name: "settings" } }));
    await tick();
    await tick();
    const disabled_btns = [...panel.querySelectorAll('[data-pair-key="12"] [data-pair-slot]')];
    assert.deepEqual(disabled_btns.map((b) => [b.textContent.trim(), b.disabled]), [["—", true], ["—", true]]);
  } finally {
    h.close();
  }
});

test("R343 P6-4 游戏中心在按搭配模式下不自动同步覆盖用户闪现键位，固定模式正常同步", async () => {
  // 按搭配模式（即使 flashSlot=0），游戏中心必须保留用户默认/自选的 F，不得自动覆盖成 D
  const pair_h = create_p9_game_center_harness({
    summoner_keys_response: { keys: ["D", "F"], flashSlot: 0, mode: "pair", pairSlots: { "14": 0 }, pairInitialized: true },
  });
  try {
    await pair_h.flush_microtasks();
    assert.equal(pair_h.win.deepLegendsGameCenter.getState().prefs.flashKey, "F", "按搭配模式不得自动覆盖游戏中心闪现键");
  } finally {
    pair_h.close();
  }

  // 固定模式且 flashSlot=0 时正常同步为 D
  const fixed_h = create_p9_game_center_harness({
    summoner_keys_response: { keys: ["D", "F"], flashSlot: 0, mode: "fixed", pairSlots: {} },
  });
  try {
    await fixed_h.flush_microtasks();
    assert.equal(fixed_h.win.deepLegendsGameCenter.getState().prefs.flashKey, "D", "固定模式应正常同步闪现键 D");
  } finally {
    fixed_h.close();
  }

  // 固定模式且 flashSlot=null 时不覆盖默认键
  const unset_h = create_p9_game_center_harness({
    summoner_keys_response: { keys: ["D", "F"], flashSlot: null, mode: "fixed", pairSlots: {} },
  });
  try {
    await unset_h.flush_microtasks();
    assert.equal(unset_h.win.deepLegendsGameCenter.getState().prefs.flashKey, "F");
  } finally {
    unset_h.close();
  }
});

test("R343 P6-5 demo-data.js 的 /api/settings/summoner-keys 兼容 mode 与 pairSlots", async () => {
  const dom = new JSDOM("<!doctype html><html><body></body></html>", {
    url: "http://127.0.0.1/?demo=1",
    runScripts: "dangerously",
  });
  try {
    dom.window.structuredClone = structuredClone;
    dom.window.Response = class MockResponse {
      constructor(body, init = {}) { this._body = body; this.status = init.status || 200; this.ok = this.status < 400; }
      async json() { return JSON.parse(this._body); }
    };
    dom.window.fetch = async () => new dom.window.Response("{}");
    dom.window.eval(read_web("demo-data.js"));

    const get_res = await dom.window.fetch("/api/settings/summoner-keys");
    const init_val = await get_res.json();
    assert.equal(init_val.mode, "fixed");
    assert.deepEqual(init_val.pairSlots, {});

    const put_res = await dom.window.fetch("/api/settings/summoner-keys", {
      method: "PUT",
      body: JSON.stringify({ flashSlot: 0, mode: "pair", pairSlots: { "14": 1 }, pairInitialized: true }),
    });
    const saved = await put_res.json();
    assert.equal(saved.mode, "pair");
    assert.deepEqual(saved.pairSlots, { "14": 1 });
    assert.equal(saved.pairInitialized, true);
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P9 测试：去掉 1120px 上限、画布铺满与 440~680px 高度、等比不拉伸、缩放坐标精确、局中冻结
// ---------------------------------------------------------------------------

test("R343 P9-1 游戏中心去掉 1120px 上限与左右双重缩进，画布铺满宽度无 840px 上限", () => {
  const css = read_web("game-center.css");
  assert.doesNotMatch(css, /max-width\s*:\s*1120px/, "必须去掉 1120px 上限");
  assert.doesNotMatch(css, /\.gc-canvas\s*\{[^}]*max-width\s*:\s*840px/, "画布必须去掉 840px 宽度上限与左右空边");
  assert.doesNotMatch(css, /\.gc-canvas\s*\{[^}]*aspect-ratio/, "画布不得锁死旧 840/440 纵横比");
  assert.match(css, /\.game-center-page\s*\{[^}]*padding\s*:\s*0\b/, "游戏中心容器不得叠加额外左右 padding 导致与总览页错位");
  assert.match(css, /\.gc-canvas\s*\{[^}]*width\s*:\s*100%[^}]*height\s*:\s*var\(--gc-canvas-h/, "画布应铺满宽度并由 --gc-canvas-h 控制动态高度");
});

test("R343 P9-2 动态高度 440~680px、等比放大不拉伸、草丛与出生点按当前宽度换算", async () => {
  // 高窗口（1080px）：高度应钳制到上限 680px，宽度铺满 1400px，等比缩放且草丛/出生点按宽度比例换算
  const tall = create_p9_game_center_harness({
    viewport: { width: 1600, height: 1080 },
    shell_layout: { left: 48, top: 200, width: 1400, fb_height: 42 },
  });
  try {
    tall.win.deepLegendsGameCenter.open_game("malphite-dodge", tall.panel);
    await tall.flush_microtasks();
    tall.step_raf(16);

    const st = tall.win.deepLegendsGameCenter.getState().active_game_state;
    assert.ok(st.arena, "get_state 应暴露 arena 尺寸与缩放状态");
    assert.equal(st.arena.width, 1400, "画布应铺满游戏区宽度 1400px");
    assert.equal(st.arena.height, 680, "高窗口画布高度应钳制到 680px");
    assert.ok(st.arena.scale > 1.5, `高窗口等比比例尺应放大，实际=${st.arena.scale}`);

    // 验证 Canvas2D scale(sx, sy) 严格等比（sx === sy），绝不拉伸变形
    assert.ok(tall.scale_calls.length > 0, "draw() 必须调用 ctx.scale");
    const [sx, sy] = tall.scale_calls.at(-1);
    assert.ok(Math.abs(sx - sy) < 1e-6, `绘制缩放必须等比不拉伸：sx=${sx}, sy=${sy}`);

    // 草丛位置与出生点按当前 world_w 比例换算
    const expected_fog_ratio = 565 / 840;
    assert.ok(Math.abs(st.arena.fog_x / st.arena.world_w - expected_fog_ratio) < 0.02, `草丛比例漂移：fog_x=${st.arena.fog_x}, world_w=${st.arena.world_w}`);
    assert.ok(st.malphite.x > st.arena.fog_x, "墨菲特出生点应按新场地宽度落在右侧区域");
    assert.ok(st.player.x < st.arena.world_w * 0.4, "玩家出生点应按新场地宽度落在左侧区域");
  } finally {
    tall.close();
  }

  // 中等窗口（760px）：高度按剩余空间动态计算并保证顶部/数据卡/底部提示完整留在窗口内
  const mid = create_p9_game_center_harness({
    viewport: { width: 1280, height: 760 },
    shell_layout: { left: 36, top: 200, width: 1120, fb_height: 42 },
  });
  try {
    mid.win.deepLegendsGameCenter.open_game("malphite-dodge", mid.panel);
    await mid.flush_microtasks();
    const st = mid.win.deepLegendsGameCenter.getState().active_game_state;
    assert.ok(st.arena.height > 440 && st.arena.height < 680, `中等窗口高度应在 440~680 间，实际=${st.arena.height}`);
    assert.ok(200 + st.arena.height + 42 <= 760, "顶部标题、数据卡与底部操作提示不得被挤出窗口");
  } finally {
    mid.close();
  }

  // 矮窗口（600px）：高度钳制在下限 440px
  const short = create_p9_game_center_harness({
    viewport: { width: 1024, height: 600 },
    shell_layout: { left: 24, top: 200, width: 920, fb_height: 42 },
  });
  try {
    short.win.deepLegendsGameCenter.open_game("malphite-dodge", short.panel);
    await short.flush_microtasks();
    const st = short.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.arena.height, 440, "矮窗口画布高度应钳制到下限 440px");
  } finally {
    short.close();
  }
});

test("R343 P9-3 局中冻结场地尺寸、局末自动应用新尺寸，且缩放后右键走位与闪现坐标准确", async () => {
  const h = create_p9_game_center_harness({
    viewport: { width: 1200, height: 760 },
    shell_layout: { left: 40, top: 200, width: 1000, fb_height: 42 },
    random_value: 0.5,
  });
  try {
    h.win.deepLegendsGameCenter.open_game("malphite-dodge", h.panel);
    await h.flush_microtasks();

    const canvas = h.panel.querySelector("canvas");
    const init_arena = clone(h.win.deepLegendsGameCenter.getState().active_game_state.arena);
    assert.equal(init_arena.width, 1000);
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "waiting");

    // 1. waiting 进行中缩放窗口：必须冻结场地尺寸不变
    h.resize_window({ width: 1600, height: 1080, shell_width: 1440 });
    let st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.arena.width, init_arena.width, "waiting 阶段不得改变场地宽度");
    assert.equal(st.arena.height, init_arena.height, "waiting 阶段不得改变场地高度");
    assert.equal(st.arena.pending_resize, true);

    // 2. casting 猛冲进行中再次缩放：依然必须冻结场地尺寸不变
    h.advance_to_next_timer();
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "casting");
    h.resize_window({ width: 1680, height: 1080, shell_width: 1480 });
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.arena.width, init_arena.width, "casting 阶段不得改变场地宽度");
    assert.equal(st.arena.height, init_arena.height, "casting 阶段不得改变场地高度");
    assert.equal(st.arena.pending_resize, true);

    // 3. 闪现躲开结束本局（phase -> resolved）：立即应用挂起的新尺寸 1480x680
    const rect_before = canvas.getBoundingClientRect();
    const dodge_client_x = rect_before.left + ((st.impact_point.x + 220) / st.arena.world_w) * rect_before.width;
    const dodge_client_y = rect_before.top + (st.impact_point.y / st.arena.world_h) * rect_before.height;
    canvas.dispatchEvent(new h.win.MouseEvent("mousemove", { clientX: dodge_client_x, clientY: dodge_client_y, bubbles: true }));
    h.advance_time(140);
    h.win.dispatchEvent(new h.win.KeyboardEvent("keydown", { key: "d", code: "KeyD", bubbles: true, cancelable: true }));

    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "resolved");
    assert.equal(st.last_result, "dodge");
    assert.equal(st.arena.width, 1480, "本局结束后必须应用新的场地宽度");
    assert.equal(st.arena.height, 680, "本局结束后必须应用新的场地高度");
    assert.equal(st.arena.pending_resize, false);

    // 4. 进入下一局并验证缩放后右键走位与鼠标闪现指向坐标精确换算
    h.advance_to_next_timer();
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "waiting");
    const rect = canvas.getBoundingClientRect();
    assert.equal(rect.width, 1480);
    assert.equal(rect.height, 680);

    const target_x = rect.left + rect.width * 0.75;
    const target_y = rect.top + rect.height * 0.25;
    const px_before = st.player.x;
    canvas.dispatchEvent(new h.win.MouseEvent("mousedown", { button: 2, clientX: target_x, clientY: target_y, bubbles: true, cancelable: true }));
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.ok(Math.abs(st.mouse.x - st.arena.world_w * 0.75) < 0.5, `缩放后鼠标 X 换算偏差：got=${st.mouse.x}, want=${st.arena.world_w * 0.75}`);
    assert.ok(Math.abs(st.mouse.y - st.arena.world_h * 0.25) < 0.5, `缩放后鼠标 Y 换算偏差：got=${st.mouse.y}, want=${st.arena.world_h * 0.25}`);
    h.step_raf(50);
    assert.ok(h.win.deepLegendsGameCenter.getState().active_game_state.player.x > px_before, "缩放后右键走位方向必须准确");

    // 触发新一轮大招，鼠标指向落点上方 180 世界单位并闪现 -> 准确向上闪出击飞圈
    h.advance_to_next_timer();
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "casting");
    const flash_wx = st.impact_point.x;
    const flash_wy = Math.max(40, st.impact_point.y - 180);
    const flash_cx = rect.left + (flash_wx / st.arena.world_w) * rect.width;
    const flash_cy = rect.top + (flash_wy / st.arena.world_h) * rect.height;
    canvas.dispatchEvent(new h.win.MouseEvent("mousemove", { clientX: flash_cx, clientY: flash_cy, bubbles: true }));
    h.advance_time(150);
    h.win.dispatchEvent(new h.win.KeyboardEvent("keydown", { key: "d", code: "KeyD", bubbles: true, cancelable: true }));
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.last_result, "dodge", "缩放后朝落点外闪现必须准确判定躲避成功");
    assert.ok(st.player.y < st.impact_point.y - 75, "缩放后闪现落点方向应精确朝向鼠标位置");
  } finally {
    h.close();
  }
});
