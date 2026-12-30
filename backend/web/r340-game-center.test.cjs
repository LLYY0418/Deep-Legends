"use strict";

// R340：顶部极轻量「游戏中心」与「势不可挡 · 闪现躲石头人大招」完整单测
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const zlib = require("node:zlib");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");

// 构造受控的 JSDOM 沙箱（含可控时钟、定时器、RAF、Canvas2D、AudioContext 与偏好存储）
function create_game_center_harness({
  summoner_keys_response = { keys: ["D", "F"], flashSlot: 0 },
  saved_prefs = null,
  with_toggle_button = true,
  random_value = 0.25,
} = {}) {
  const html = `<!doctype html><html><body>
    ${with_toggle_button ? '<button id="game-center-button" type="button" aria-pressed="false"></button>' : ""}
    <input id="global-search-input" type="text">
    <section id="game-center-panel" class="game-center-page" hidden></section>
  </body></html>`;
  const dom = new JSDOM(html, { url: "http://127.0.0.1/", pretendToBeVisual: true, runScripts: "dangerously" });
  const win = dom.window;
  const doc = win.document;

  // 可控单调时钟与定时器队列（零真实等待，保证测试毫秒级确定性）
  let fake_now = 1000;
  let next_timer_id = 1;
  const timers = new Map();
  let next_raf_id = 1;
  const raf_callbacks = new Map();
  let raf_request_count = 0;
  let raf_cancel_count = 0;

  win.performance.now = () => fake_now;
  win.Math.random = () => random_value;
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
    raf_request_count += 1;
    raf_callbacks.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => {
    if (raf_callbacks.delete(id)) raf_cancel_count += 1;
  };

  // Canvas 2D 轻量桩（记录绘制调用，保留真实 width/height 属性以便验证清零）
  const noop = () => {};
  const grad_stub = { addColorStop: noop };
  const ctx2d_stub = new Proxy(
    {
      createLinearGradient: () => grad_stub,
      measureText: () => ({ width: 20 }),
    },
    { get: (target, prop) => (prop in target ? target[prop] : noop) },
  );
  win.HTMLCanvasElement.prototype.getContext = function get_context() {
    return ctx2d_stub;
  };
  win.HTMLCanvasElement.prototype.getBoundingClientRect = () => ({
    left: 0,
    top: 0,
    width: 840,
    height: 440,
    right: 840,
    bottom: 440,
  });

  // Web Audio 桩：追踪创建、挂起、恢复、发声与 close() 销毁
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
      return {
        gain: { setValueAtTime: noop, exponentialRampToValueAtTime: noop },
        connect: noop,
      };
    }
    createBiquadFilter() {
      return {
        type: "lowpass",
        frequency: { setValueAtTime: noop, exponentialRampToValueAtTime: noop },
        connect: noop,
      };
    }
    createBuffer(ch, len) {
      return { getChannelData: () => new Float32Array(len) };
    }
    createBufferSource() {
      return { buffer: null, connect: noop, start: noop };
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

  // 本机偏好存储桩（验证读写键 lol-loot-game-center-v1）
  const storage_map = new Map();
  if (saved_prefs != null) {
    storage_map.set("lol-loot-game-center-v1", typeof saved_prefs === "string" ? saved_prefs : JSON.stringify(saved_prefs));
  }
  win.deepLegendsPreferenceStorage = {
    getItem: (k) => (storage_map.has(k) ? storage_map.get(k) : null),
    setItem: (k, v) => {
      storage_map.set(k, String(v));
    },
    removeItem: (k) => {
      storage_map.delete(k);
    },
  };

  // 只读 fetch 桩（记录请求方法，断言不反写客户端设置）
  const fetch_calls = [];
  win.fetch = async (url, options = {}) => {
    fetch_calls.push({ url: String(url), method: (options.method || "GET").toUpperCase() });
    if (String(url) === "/api/settings/summoner-keys") {
      return { ok: true, status: 200, json: async () => summoner_keys_response };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  };

  // section-loader 注册表桩
  const registered_sections = new Map();
  win.deepLegendsSections = {
    register: (name, cb) => registered_sections.set(name, cb),
    listen: (type, cb) => win.addEventListener(type, cb),
  };

  // 模拟顶栏 #game-center-button 首次点击按需加载 game-center.js
  let loaded = false;
  let button_clicks = 0;
  const toggle_btn = doc.getElementById("game-center-button");
  const panel = doc.getElementById("game-center-panel");
  if (toggle_btn) {
    toggle_btn.addEventListener("click", () => {
      button_clicks += 1;
      if (panel.hidden) {
        panel.hidden = false;
        toggle_btn.setAttribute("aria-pressed", "true");
        if (!loaded) {
          loaded = true;
          win.eval(read_web("game-center.js"));
        }
        registered_sections.get("game-center")?.({ detail: { name: "game-center" } });
      } else {
        panel.hidden = true;
        toggle_btn.setAttribute("aria-pressed", "false");
        win.dispatchEvent(new win.CustomEvent("deep-legends:before-section"));
        win.dispatchEvent(new win.CustomEvent("deep-legends:section", { detail: { name: "overview" } }));
      }
    });
  } else {
    loaded = true;
    panel.hidden = false;
    win.eval(read_web("game-center.js"));
  }

  function advance_to_next_timer() {
    let next_entry = null;
    for (const [id, item] of timers.entries()) {
      if (!next_entry || item.due < next_entry.due) next_entry = { id, ...item };
    }
    assert.ok(next_entry, "期望存在待触发的定时器");
    fake_now = next_entry.due;
    timers.delete(next_entry.id);
    next_entry.fn();
  }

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

  function step_raf(delta_ms = 16) {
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
    toggle_btn,
    storage_map,
    fetch_calls,
    audio_stats,
    timers,
    raf_callbacks,
    get raf_request_count() {
      return raf_request_count;
    },
    get raf_cancel_count() {
      return raf_cancel_count;
    },
    get button_clicks() {
      return button_clicks;
    },
    advance_time,
    advance_to_next_timer,
    step_raf,
    flush_microtasks,
    close: () => dom.window.close(),
  };
}

// ---------------------------------------------------------------------------
// P4 第 1 节：首屏隔离、双 HTML 一致性、体积上限、CSP 与文案红线
// ---------------------------------------------------------------------------

test("R340 P4-1a 双 HTML 均含游戏中心入口且首屏不加载 game-center 静态资源", () => {
  for (const rel of ["default/index.html", "index.html"]) {
    const html = read_web(rel);
    assert.match(html, /id="game-center-button"/, `${rel} 缺少 #game-center-button`);
    assert.match(html, /id="game-center-panel"/, `${rel} 缺少 #game-center-panel`);
    assert.doesNotMatch(html, /game-center\.js/, `${rel} 首屏不得直接引入 game-center.js`);
    assert.doesNotMatch(html, /game-center\.css/, `${rel} 首屏不得直接引入 game-center.css`);
  }
});

test("R340 P4-1b 合计 gzip <= 15 KiB、零内联 style=、零硬编码 hex、零 R128 违禁词", () => {
  const js_src = read_web("game-center.js");
  const css_src = read_web("game-center.css");
  const js_gz = zlib.gzipSync(Buffer.from(js_src, "utf8"), { level: 1 }).length;
  const css_gz = zlib.gzipSync(Buffer.from(css_src, "utf8"), { level: 1 }).length;
  assert.ok(js_gz + css_gz <= 15 * 1024, `合计 gzip 超限：js=${js_gz} + css=${css_gz} = ${js_gz + css_gz} > 15360`);

  const stripped_js = js_src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
  assert.doesNotMatch(stripped_js, /\sstyle=["'`$]/, "game-center.js 严禁出现 style= 内联属性");
  assert.doesNotMatch(css_src, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "game-center.css 严禁出现硬编码 hex 色值");
  assert.doesNotMatch(js_src, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "game-center.js 严禁出现硬编码 hex 色值");

  for (const banned of ["统计口径", "不构成因果", "仅描述赛后关联", "口径为"]) {
    assert.equal(js_src.includes(banned), false, `game-center.js 出现 R128 违禁词：${banned}`);
    assert.equal(css_src.includes(banned), false, `game-center.css 出现 R128 违禁词：${banned}`);
  }
});

// ---------------------------------------------------------------------------
// P4 第 2 节：按需大厅、零常驻资源、插件注册与返回逻辑
// ---------------------------------------------------------------------------

test("R340 P4-2a 点击顶栏按钮按需渲染大厅：零 Canvas/RAF/AudioContext，支持插件注册与返回上一页", async () => {
  const h = create_game_center_harness();
  try {
    h.toggle_btn.click();
    await h.flush_microtasks();

    assert.equal(h.doc.querySelector("#game-center-title")?.textContent, "游戏中心");
    assert.ok(h.panel.textContent.includes("势不可挡 · 闪现躲石头人大招"));
    assert.ok(h.panel.textContent.includes("反应 · 闪现微操"));
    assert.ok(h.panel.textContent.includes("尚未挑战"));

    // 大厅态严禁存在 Canvas、活跃 RAF 或 AudioContext
    assert.equal(h.doc.querySelector("canvas"), null, "大厅态不得创建 <canvas>");
    assert.equal(h.raf_callbacks.size, 0, "大厅态不得挂起 requestAnimationFrame");
    assert.equal(h.audio_stats.created, 0, "大厅态不得创建 AudioContext");

    // 首次打开自动只读同步 /api/settings/summoner-keys (flashSlot=0 -> D)
    assert.deepEqual(h.fetch_calls, [{ url: "/api/settings/summoner-keys", method: "GET" }]);
    assert.equal(h.win.deepLegendsGameCenter.getState().prefs.flashKey, "D");
    assert.equal(h.panel.querySelector('[data-gc-key="D"]')?.getAttribute("aria-pressed"), "true");

    // 验证插件注册表可扩展自动生成新卡片（内置墨菲特 + 极限走A共 2 张，新增插件后为 3 张）
    assert.equal(h.panel.querySelectorAll(".gc-card").length, 2);
    h.win.deepLegendsGameCenter.register_mini_game({
      id: "smite-baron",
      title: "惩戒抢龙训练",
      category: "打野 · 斩杀节奏",
      summary: "模拟大龙团血线骤降，精准按下惩戒。",
      controlsHint: "D/F 惩戒",
      getStatsSummary: () => "尚未挑战",
      mount: () => ({ destroy() {} }),
    });
    assert.equal(h.panel.querySelectorAll(".gc-card").length, 3);
    assert.ok(h.panel.textContent.includes("惩戒抢龙训练"));

    // 点击「← 返回」优先模拟点击 #game-center-button 切回进入前的常规页签
    const clicks_before = h.button_clicks;
    h.panel.querySelector("[data-gc-back]").click();
    assert.equal(h.button_clicks, clicks_before + 1);
    assert.equal(h.panel.hidden, true);
  } finally {
    h.close();
  }
});

test("R340 P4-2a2 无 #game-center-button 时点击返回派发 deep-legends:navigate overview", () => {
  const h = create_game_center_harness({ with_toggle_button: false });
  try {
    h.win.deepLegendsGameCenter.mount(h.panel);
    let nav_detail = null;
    h.win.addEventListener("deep-legends:navigate", (e) => {
      nav_detail = e.detail;
    });
    h.panel.querySelector("[data-gc-back]").click();
    assert.equal(nav_detail?.section, "overview");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// P4 第 2 节：墨菲特挑战 4 种实战判定、严格键位、输入框防抢键与本机持久化
// ---------------------------------------------------------------------------

test("R340 P4-2b 墨菲特挑战：同步 D/F 键位、4 种实战判定、严格键位、输入框保护与持久化", async () => {
  const h = create_game_center_harness({ summoner_keys_response: { keys: ["D", "F"], flashSlot: 0 }, random_value: 0.5 });
  try {
    h.toggle_btn.click();
    await h.flush_microtasks();
    // 点击「开始训练」进入墨菲特挑战
    h.panel.querySelector('[data-gc-start="malphite-dodge"]').click();
    await h.flush_microtasks();

    const canvas = h.panel.querySelector("canvas");
    assert.ok(canvas, "进入游戏后应创建 <canvas>");
    assert.ok(canvas.width > 0 && canvas.width <= 840 * 2);
    assert.ok(canvas.height > 0 && canvas.height <= 460 * 2);
    assert.equal(h.win.deepLegendsGameCenter.getState().prefs.flashKey, "D");
    assert.equal(h.raf_callbacks.size, 1, "训练中应存在活跃 RAF 循环");

    const fire_key = (key, code, target = h.win) => {
      target.dispatchEvent(new h.win.KeyboardEvent("keydown", { key, code, bubbles: true, cancelable: true }));
    };
    const move_mouse = (x, y) => {
      canvas.dispatchEvent(new h.win.MouseEvent("mousemove", { clientX: x, clientY: y, bubbles: true }));
    };

    // 输入框聚焦时不抢键盘按键
    const search_input = h.doc.getElementById("global-search-input");
    search_input.focus();
    fire_key("d", "KeyD", search_input);
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "waiting", "输入框聚焦时不得触发闪现");
    search_input.blur();

    // 右键走位：阻止默认菜单且推动玩家平滑移动
    const ctx_ev = new h.win.MouseEvent("contextmenu", { bubbles: true, cancelable: true });
    canvas.dispatchEvent(ctx_ev);
    assert.equal(ctx_ev.defaultPrevented, true, "画布必须阻止默认右键菜单");
    const pos_before = h.win.deepLegendsGameCenter.getState().active_game_state.player;
    canvas.dispatchEvent(new h.win.MouseEvent("mousedown", { button: 2, clientX: pos_before.x + 120, clientY: pos_before.y, bubbles: true, cancelable: true }));
    h.step_raf(50);
    const pos_after = h.win.deepLegendsGameCenter.getState().active_game_state.player;
    assert.ok(pos_after.x > pos_before.x, "右键地板应平滑移动英雄");

    // 判定 ①：墨菲特尚未开大提前按闪现 -> 空闪
    fire_key("d", "KeyD");
    let st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.last_result, "early_flash");
    assert.equal(st.streak, 0);
    assert.ok(h.panel.querySelector("[data-gc-fb]").textContent.includes("空闪！墨菲特尚未开大，闪现已交掉"));

    // 判定 ②：下一回合开大后鼠标拉远按闪现 -> 完美躲开 + 记录反应毫秒 + 连躲 +1 + 持久化
    h.advance_to_next_timer(); // 进入下一回合等待
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "waiting");
    h.advance_to_next_timer(); // 精确推进到墨菲特施放大招瞬间
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "casting", "等待计时结束后墨菲特应施放大招");
    assert.ok(st.flight_ms >= 210 && st.flight_ms <= 245, `排位实战窗口应在 210~245ms，实际=${st.flight_ms}`);
    const reaction_delta = 168;
    move_mouse(st.impact_point.x + 220, st.impact_point.y);
    h.advance_time(reaction_delta);
    fire_key("d", "KeyD");
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.last_result, "dodge");
    assert.equal(st.last_ms, reaction_delta);
    assert.equal(st.streak, 1);
    const fb_dodge = h.panel.querySelector("[data-gc-fb]").textContent;
    assert.ok(fb_dodge.includes("完美躲开！反应 168 ms"), `期望完美躲开提示，实际：${fb_dodge}`);
    assert.ok(fb_dodge.includes("王者神反应"), `168ms 应评级王者神反应，实际：${fb_dodge}`);

    // 验证本机持久化（lol-loot-game-center-v1 且 JSON < 300B）
    const raw_saved = h.storage_map.get("lol-loot-game-center-v1");
    assert.ok(raw_saved && Buffer.byteLength(raw_saved, "utf8") < 300, `持久化 JSON 应 < 300B，实际=${raw_saved}`);
    const saved_obj = JSON.parse(raw_saved);
    assert.equal(saved_obj.flashKey, "D");
    assert.equal(saved_obj.malphite.bestMs, 168);
    assert.equal(saved_obj.malphite.bestStreak, 1);
    assert.equal(saved_obj.malphite.dodges, 1);
    assert.equal(saved_obj.malphite.attempts, 2);

    // 判定 ③：开大后鼠标留在 75px 落点圈内按闪现 -> 撞进落点（方向失误）
    h.advance_to_next_timer();
    h.advance_to_next_timer();
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "casting");
    move_mouse(st.impact_point.x + 32, st.impact_point.y);
    h.advance_time(142);
    fire_key("f", "KeyF"); // 非严格模式下 F 也可触发闪现
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.last_result, "bad_direction");
    assert.equal(st.streak, 0);
    assert.ok(h.panel.querySelector("[data-gc-fb]").textContent.includes("撞进落点！反应 142 ms，但鼠标未拉出击飞圈"));

    // 判定 ④：超时未按闪现 -> 被击飞且连躲归零
    h.advance_to_next_timer();
    h.advance_to_next_timer();
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "casting");
    h.step_raf(Math.ceil(st.flight_ms) + 20);
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.last_result, "hit");
    assert.equal(st.streak, 0);
    assert.ok(h.panel.querySelector("[data-gc-fb]").textContent.includes("被势不可挡击飞！（窗口"));

    // 严格键位验证：当前闪现键为 D，开启严格键位后按 F / Space / 侧键均不触发闪现并提示按错键
    h.panel.querySelector("[data-gc-strict]").click();
    h.advance_to_next_timer();
    h.advance_to_next_timer();
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "casting");
    move_mouse(600, 220);
    h.advance_time(120);
    fire_key("f", "KeyF");
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "casting", "严格键位按错键不应触发闪现");
    assert.ok(h.panel.querySelector("[data-gc-fb]").textContent.includes("按错召唤师技能键！"));
    fire_key(" ", "Space");
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "casting", "严格键位按 Space 不应触发闪现");
    canvas.dispatchEvent(new h.win.MouseEvent("mousedown", { button: 3, clientX: 600, clientY: 220, bubbles: true, cancelable: true }));
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.phase, "casting", "严格键位按侧键不应触发闪现");
    fire_key("d", "KeyD");
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state.last_result, "dodge");

    // 难度档位（王者极限 155~195ms）、草丛迷雾、关闭音效静音与重置战绩
    h.panel.querySelector('[data-gc-diff="challenger"]').click();
    h.panel.querySelector("[data-gc-fog]").click();
    h.panel.querySelector("[data-gc-sound]").click();
    assert.equal(h.panel.querySelector("[data-gc-sound]").textContent, "音效：关");
    const tones_muted_before = h.audio_stats.tones;
    h.advance_to_next_timer();
    h.advance_to_next_timer();
    st = h.win.deepLegendsGameCenter.getState().active_game_state;
    assert.equal(st.phase, "casting");
    assert.ok(st.flight_ms >= 155 && st.flight_ms <= 195, `王者极限窗口应在 155~195ms，实际=${st.flight_ms}`);
    assert.equal(h.audio_stats.tones, tones_muted_before, "关闭音效后不得发声");

    h.panel.querySelector("[data-gc-reset]").click();
    const after_reset = JSON.parse(h.storage_map.get("lol-loot-game-center-v1"));
    assert.equal(after_reset.malphite.bestMs, null);
    assert.equal(after_reset.malphite.attempts, 0);
    assert.equal(after_reset.malphite.dodges, 0);

    // 仅允许只读 GET /api/settings/summoner-keys，手动切键不反写客户端设置
    h.panel.querySelector('[data-gc-key="F"]').click();
    assert.equal(h.fetch_calls.filter((c) => c.method !== "GET").length, 0, "严禁反写 /api/settings/summoner-keys");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// P4 第 2 节：切走页面、窗口后台暂停与对局进入（ChampSelect/InProgress）彻底销毁
// ---------------------------------------------------------------------------

test("R340 P4-2c 窗口失焦暂停，切走页签（before-section）与进入对局（ChampSelect/InProgress）立即彻底销毁释放资源", async () => {
  const h = create_game_center_harness({ random_value: 0.5 });
  try {
    h.toggle_btn.click();
    await h.flush_microtasks();
    h.panel.querySelector('[data-gc-start="malphite-dodge"]').click();

    let canvas = h.panel.querySelector("canvas");
    assert.ok(canvas && canvas.width > 0 && canvas.height > 0);
    assert.ok(h.audio_stats.created >= 1);

    // 1. 窗口失焦 -> 立即暂停动画循环与等待计时器、挂起音频
    h.win.dispatchEvent(new h.win.Event("blur"));
    assert.equal(h.raf_callbacks.size, 0, "失焦后不得有活跃 RAF");
    assert.equal(h.timers.size, 0, "失焦后应清理等待计时器");
    assert.ok(h.audio_stats.suspended >= 1, "失焦后应挂起 AudioContext");
    assert.equal(h.panel.querySelector("[data-gc-ov]").hidden, false);

    // 按 Enter 恢复训练
    h.win.dispatchEvent(new h.win.KeyboardEvent("keydown", { key: "Enter", code: "Enter", bubbles: true, cancelable: true }));
    assert.equal(h.raf_callbacks.size, 1);

    // 2. 切走侧栏页面（deep-legends:before-section）-> 彻底销毁画布、RAF、音频与键盘监听
    const cancel_before = h.raf_cancel_count;
    const closed_before = h.audio_stats.closed;
    h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:before-section"));
    assert.equal(canvas.width, 0, "切走页签后 canvas.width 必须清零");
    assert.equal(canvas.height, 0, "切走页签后 canvas.height 必须清零");
    assert.equal(canvas.isConnected, false, "切走页签后 canvas 必须从 DOM 移除");
    assert.ok(h.raf_cancel_count > cancel_before, "切走页签后必须调用 cancelAnimationFrame");
    assert.ok(h.audio_stats.closed > closed_before, "切走页签后必须调用 AudioContext.close()");
    assert.equal(h.win.deepLegendsGameCenter.getState().active_game_state, null);

    // 销毁后按键不再触发任何游戏逻辑或发声
    const tones_after_leave = h.audio_stats.tones;
    h.win.dispatchEvent(new h.win.KeyboardEvent("keydown", { key: "d", code: "KeyD", bubbles: true, cancelable: true }));
    assert.equal(h.audio_stats.tones, tones_after_leave);

    // 3. 重新进入游戏，再收到 deep-legends:gameflow（ChampSelect / InProgress）-> 彻底销毁并退回大厅显示状态条
    for (const phase of ["ChampSelect", "InProgress"]) {
      h.win.deepLegendsGameCenter.open_game("malphite-dodge", h.panel);
      canvas = h.panel.querySelector("canvas");
      assert.ok(canvas && canvas.width > 0);
      const c_before = h.raf_cancel_count;
      const a_before = h.audio_stats.closed;

      h.win.dispatchEvent(new h.win.CustomEvent("deep-legends:gameflow", { detail: { phase } }));

      assert.equal(canvas.width, 0, `${phase} 触发后 canvas.width 必须清零`);
      assert.equal(canvas.height, 0, `${phase} 触发后 canvas.height 必须清零`);
      assert.equal(canvas.isConnected, false, `${phase} 触发后 canvas 必须移除`);
      assert.ok(h.raf_cancel_count > c_before, `${phase} 触发后必须取消 RAF`);
      assert.ok(h.audio_stats.closed > a_before, `${phase} 触发后必须关闭 AudioContext`);
      assert.equal(h.doc.querySelector("canvas"), null, `${phase} 退回大厅后不得残留 canvas`);
      assert.equal(h.win.deepLegendsGameCenter.getState().view, "lobby");
      assert.ok(h.panel.textContent.includes("检测到正在对局，训练已自动暂停并释放内存"));

      const t_before = h.audio_stats.tones;
      h.win.dispatchEvent(new h.win.KeyboardEvent("keydown", { key: "f", code: "KeyF", bubbles: true, cancelable: true }));
      assert.equal(h.audio_stats.tones, t_before, `${phase} 销毁后按键不得再触发任何游戏逻辑`);
    }
  } finally {
    h.close();
  }
});
