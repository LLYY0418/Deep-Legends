"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { EventEmitter } = require("node:events");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const webDir = __dirname;
const overlayHTML = fs.readFileSync(path.join(webDir, "mayhem-augment-overlay.html"), "utf8");
const overlayJS = fs.readFileSync(path.join(webDir, "mayhem-augment-overlay.js"), "utf8");
const overlayCSS = fs.readFileSync(path.join(webDir, "mayhem-augment-overlay.css"), "utf8");
const indexHTML = fs.readFileSync(path.join(webDir, "index.html"), "utf8");
const defaultIndexHTML = fs.readFileSync(path.join(webDir, "default", "index.html"), "utf8");
const embeddedAssetsGo = fs.readFileSync(path.join(webDir, "..", "embedded_assets.go"), "utf8");
const preloadSource = fs.readFileSync(path.join(webDir, "..", "..", "desktop", "overlay-preload.cjs"), "utf8");

function sampleInGameOverlayPayload(overrides = {}) {
  return {
    type: "in-game",
    visible: true,
    foreground: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    clientRectDip: { x: 0, y: 0, w: 1920, h: 1080 },
    championId: 145,
    championIcon: "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fchampion-icons%2F145.png",
    patch: "16.23",
    round: 2,
    rarity: "gold",
    cardCount: 3,
    statsReady: true,
    stylesReady: true,
    settings: { recommendBadge: true, styleFitHint: true },
    cards: [
      {
        slot: 0,
        status: "ready",
        augmentId: 1029,
        name: "尖端发明家",
        tier: "S",
        winRate: 0.552,
        deltaWinRate: 0.016,
        pickRate: 0.124,
        stageRank: 2,
        stageTotal: 58,
        games: 12000,
        recommended: true,
        styleFit: { name: "攻速暴击", coreItems: [6672, 3031] },
      },
      {
        slot: 1,
        status: "ready",
        augmentId: 1068,
        name: "火上浇油",
        tier: "A",
        winRate: 0.529,
        deltaWinRate: -0.007,
        pickRate: 0.068,
        stageRank: 9,
        stageTotal: 58,
        games: 6840,
        recommended: false,
        styleFit: { name: "法强", coreItems: [3115, 4645] },
      },
      {
        slot: 2,
        status: "ready",
        augmentId: 1077,
        name: "关键暴击",
        tier: "C",
        winRate: 0.481,
        deltaWinRate: -0.055,
        pickRate: 0.021,
        stageRank: 41,
        stageTotal: 58,
        games: 2105,
        recommended: false,
      },
    ],
    ...overrides,
  };
}

function createAugmentOverlayHarness({ width = 1058, height = 111, devicePixelRatio = 1, useRealPreload = false, fakeClock = false } = {}) {
  const dom = new JSDOM(overlayHTML, {
    url: "http://127.0.0.1:41234/mayhem-augment-overlay.html",
    runScripts: "outside-only",
  });
  const w = dom.window;
  Object.defineProperty(w, "innerWidth", { value: width, configurable: true, writable: true });
  Object.defineProperty(w, "innerHeight", { value: height, configurable: true, writable: true });
  Object.defineProperty(w, "devicePixelRatio", { value: devicePixelRatio, configurable: true, writable: true });

  let clock_now = 0;
  let next_timer_id = 1;
  const scheduled_timers = new Map();
  if (fakeClock) {
    w.setTimeout = (fn, delay = 0) => {
      const id = next_timer_id++;
      const ms = Number.isFinite(Number(delay)) ? Math.max(0, Number(delay)) : 0;
      scheduled_timers.set(id, { id, fn, due: clock_now + ms });
      return id;
    };
    w.clearTimeout = (id) => {
      scheduled_timers.delete(id);
    };
  }

  const fetchCalls = [];
  w.fetch = async (url) => {
    fetchCalls.push(String(url));
    throw new Error("augment overlay page must not initiate fetch");
  };

  let ipcEmitter = null;
  const listeners = new Set();
  if (useRealPreload) {
    ipcEmitter = new EventEmitter();
    const fakeElectron = {
      ipcRenderer: {
        on: (ch, fn) => ipcEmitter.on(ch, fn),
      },
      contextBridge: {
        exposeInMainWorld: (name, obj) => {
          w[name] = obj;
        },
      },
    };
    const sandbox = {
      require: (id) => {
        if (id === "electron") return fakeElectron;
        throw new Error(`unexpected require ${id}`);
      },
      queueMicrotask,
      Object,
      Set,
    };
    vm.runInNewContext(preloadSource, sandbox);
  } else {
    w.mayhemOverlay = Object.freeze({
      onUpdate(cb) {
        listeners.add(cb);
        return () => listeners.delete(cb);
      },
    });
  }

  w.eval(overlayJS);

  return {
    dom,
    w,
    d: w.document,
    stage: w.document.getElementById("mayhem-augment-overlay-stage"),
    fetchCalls,
    push(payload) {
      if (useRealPreload) {
        ipcEmitter.emit("mayhem-overlay-update", {}, payload);
      } else {
        for (const cb of [...listeners]) cb(payload);
      }
    },
    advance(ms) {
      if (!fakeClock) throw new Error("advance() requires fakeClock: true");
      const target = clock_now + Math.max(0, Number(ms) || 0);
      while (true) {
        let next_due = null;
        for (const entry of scheduled_timers.values()) {
          if (entry.due <= target && (!next_due || entry.due < next_due.due || (entry.due === next_due.due && entry.id < next_due.id))) {
            next_due = entry;
          }
        }
        if (!next_due) break;
        scheduled_timers.delete(next_due.id);
        clock_now = next_due.due;
        next_due.fn();
      }
      clock_now = target;
    },
    pendingTimerCount() {
      return scheduled_timers.size;
    },
    close() {
      w.deepLegendsMayhemAugmentOverlay?.dispose?.();
      dom.window.close();
    },
  };
}

test("R325 W3 T14：局内叠加页独立静态资源、零首屏侵入、CSP 无内联、零动画与全点击穿透", () => {
  assert.doesNotMatch(indexHTML, /mayhem-augment-overlay/, "index.html 严禁引用局内叠加页资源");
  assert.doesNotMatch(defaultIndexHTML, /mayhem-augment-overlay/, "default/index.html 严禁引用局内叠加页资源");
  assert.match(embeddedAssetsGo, /web\/mayhem-augment-overlay\.html/, "embedded_assets.go 必须嵌入 HTML");
  assert.match(embeddedAssetsGo, /web\/mayhem-augment-overlay\.js/, "embedded_assets.go 必须嵌入 JS");

  // CSP 合规：无内联 script、无 style 属性、无 hex 字面量（遵守 R117）
  assert.doesNotMatch(overlayHTML, /<script(?![^>]*\bsrc=)/i, "局内叠加页 HTML 禁止内联 script");
  assert.doesNotMatch(overlayHTML, /\sstyle=/i, "局内叠加页 HTML 禁止内联 style 属性");
  assert.doesNotMatch(overlayJS.replace(/\/\*[\s\S]*?\*\//g, ""), /\sstyle=["'`$]/i, "局内叠加页 JS 禁止内联 style 属性");
  assert.doesNotMatch(overlayCSS, /#[0-9A-Fa-f]{3,6}\b/, "局内叠加页 CSS 零新增 hex 字面量");

  // 透明、无动画、全点击穿透、不抢焦点
  assert.match(overlayCSS, /background:\s*transparent/);
  assert.match(overlayCSS, /pointer-events:\s*none/);
  assert.match(overlayCSS, /user-select:\s*none/);
  assert.doesNotMatch(overlayCSS, /@keyframes|animation\s*:|transition\s*:/i, "叠加窗严禁 CSS 动画以防压降 DWM 帧率");
});

test("R325 W3 T14：经真实 overlay-preload 渲染三选一、单卡刷新清旧、推荐切换与四选一降级", () => {
  const h = createAugmentOverlayHarness({ width: 1058, height: 111, useRealPreload: true, fakeClock: true });
  try {
    assert.equal(h.stage.hidden, true, "未收到局内事件前默认隐藏");

    // 状态 A：第 2 轮黄金三选一出现
    h.push(sampleInGameOverlayPayload());
    assert.equal(h.stage.hidden, false);
    assert.equal(h.fetchCalls.length, 0, "局内叠加页绝不自行发起业务 fetch");
    assert.equal(h.stage.dataset.round, "2");
    assert.equal(h.stage.dataset.rarity, "gold");
    assert.equal(h.stage.dataset.cardCount, "3");
    assert.equal(h.stage.querySelectorAll("button, input, a, select, textarea, [tabindex]").length, 0);

    const slotsA = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slotsA.length, 3);
    assert.equal(slotsA[0].dataset.cardStatus, "ready");
    assert.ok(slotsA[0].querySelector("[data-overlay-recommended]"), "槽 0 应显示推荐角标");
    assert.match(slotsA[0].textContent, /55\.2%.*第 2 轮胜率.*较均值 \+1\.6.*12\.4%.*#2\/58.*1\.2万.*契合 攻速暴击 流派/);
    assert.equal(slotsA[0].querySelectorAll(".mayhem-ao-item img").length, 2);
    assert.ok(slotsA[0].querySelector("[data-overlay-style-fit]"), "命中推荐流派应保留正向流派契合提示");
    assert.equal(slotsA[1].querySelector("[data-overlay-recommended]"), null);
    assert.match(slotsA[1].textContent, /52\.9%.*较均值 -0\.7.*6,840.*契合 法强 流派/);
    assert.ok(slotsA[1].querySelector("[data-overlay-style-fit]"), "槽 1 命中推荐流派应保留正向提示");
    assert.equal(slotsA[2].querySelector("[data-overlay-style-fit]"), null, "未命中推荐流派不应渲染正向流派提示");
    assert.equal(slotsA[2].querySelector("[data-overlay-style-fit-none]"), null, "未命中推荐流派不得渲染否定提示");
    assert.equal(slotsA[2].querySelector(".mayhem-ao-tag"), null, "未命中推荐流派不得保留底部空标签占位");
    assert.doesNotMatch(slotsA[2].textContent, /不在.*流派/);

    // 红线文案检查
    assert.doesNotMatch(h.stage.textContent, /统计口径|口径|免责|预估胜率|五人贡献|ARAMKit|仅供参考|强烈建议/i);

    // 状态 B：第 3 张点刷新，300ms 内先抑制短暂中间态，超过 300ms 仍未恢复则清掉旧数据显示识别中骨架屏
    h.push(sampleInGameOverlayPayload({
      cards: [
        sampleInGameOverlayPayload().cards[0],
        sampleInGameOverlayPayload().cards[1],
        { slot: 2, status: "loading", augmentId: 0 },
      ],
    }));
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[2].dataset.cardStatus, "ready", "300ms 内应抑制短暂 loading 闪烁");
    h.advance(300);
    const slotsB = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slotsB[2].dataset.cardStatus, "loading");
    assert.match(slotsB[2].textContent, /识别中/);
    assert.doesNotMatch(slotsB[2].textContent, /48\.1|2,105/, "刷新中严禁残留旧卡数据");

    // 状态 C：刷新完成，第 3 张胜率最高接管推荐角标
    h.push(sampleInGameOverlayPayload({
      cards: [
        { ...sampleInGameOverlayPayload().cards[0], recommended: false },
        sampleInGameOverlayPayload().cards[1],
        {
          slot: 2,
          status: "ready",
          augmentId: 1088,
          tier: "OP",
          winRate: 0.564,
          deltaWinRate: 0.028,
          pickRate: 0.093,
          stageRank: 1,
          stageTotal: 58,
          games: 9215,
          recommended: true,
          styleFit: { name: "攻速暴击", coreItems: [6672, 3031] },
        },
      ],
    }));
    const slotsC = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slotsC[0].querySelector("[data-overlay-recommended]"), null);
    assert.ok(slotsC[2].querySelector("[data-overlay-recommended]"));
    assert.match(slotsC[2].textContent, /56\.4%.*较均值 \+2\.8.*#1\/58/);

    // 状态 D：四选一 + 无胜率统计占位（不再显示样本不足）+ 未识别虚线框
    h.push(sampleInGameOverlayPayload({
      round: 3,
      rarity: "prismatic",
      cardCount: 4,
      cards: [
        { slot: 0, status: "ready", augmentId: 2001, tier: "A", winRate: 0.53, deltaWinRate: -0.006, pickRate: 0.077, stageRank: 6, stageTotal: 41, games: 5120 },
        { slot: 1, status: "ready", augmentId: 2002, tier: "S", winRate: 0.547, deltaWinRate: 0.011, pickRate: 0.102, stageRank: 3, stageTotal: 41, games: 8033, recommended: true },
        { slot: 2, status: "ready", augmentId: 2003, games: 120 },
        { slot: 3, status: "unknown", augmentId: 0 },
      ],
    }));
    const slotsD = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slotsD.length, 4);
    assert.equal(h.stage.querySelector(".mayhem-ao-band").classList.contains("is-cols-4"), true);
    assert.equal(slotsD[2].dataset.cardStatus, "no-stats");
    assert.equal(slotsD[2].querySelector(".mayhem-ao-wr-val").textContent, "—");
    assert.equal(slotsD[2].querySelector(".mayhem-ao-stat-games").textContent, "120");
    assert.doesNotMatch(slotsD[2].textContent, /样本不足|仅\s*\d+\s*场/);
    assert.equal(slotsD[3].dataset.cardStatus, "unknown");
    assert.match(slotsD[3].textContent, /未识别/);
    assert.doesNotMatch(slotsD[3].textContent, /等待下一帧重试/);
    assert.equal(slotsD[3].querySelector(".mayhem-ao-chip").classList.contains("is-unknown"), true);
  } finally {
    h.close();
  }
});

test("T21：统计先展示，流派未就绪时省略契合结论，就绪后仅展示命中流派的正向提示", () => {
  const h = createAugmentOverlayHarness();
  try {
    const { cards } = sampleInGameOverlayPayload();
    const readyCards = cards.map(({ styleFit, ...card }) => card);
    h.push(sampleInGameOverlayPayload({ statsReady: false, stylesReady: false, cards: [
      { slot: 0, status: "ready", augmentId: 1029 },
    ] }));
    assert.doesNotMatch(h.stage.textContent, /样本不足/);

    // 流派未就绪时，即使卡片带 styleFit 也不渲染底行，先展示统计。
    h.push(sampleInGameOverlayPayload({ stylesReady: false, cards }));
    assert.ok(h.stage.querySelector("[data-overlay-recommended]"));
    assert.match(h.stage.textContent, /55\.2/);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit-none]"), null);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit]"), null);
    assert.equal(h.stage.querySelector(".mayhem-ao-tag"), null);

    // 流派就绪但三张卡均不在推荐流派里：不渲染任何否定提示或底行占位。
    h.push(sampleInGameOverlayPayload({ stylesReady: true, cards: readyCards }));
    assert.equal(h.stage.querySelector("[data-overlay-style-fit-none]"), null);
    assert.equal(h.stage.querySelector(".mayhem-ao-tag"), null);
    assert.doesNotMatch(h.stage.textContent, /不在.*流派/);

    // 流派就绪且前两张卡命中推荐流派、第三张未命中：仅前两张渲染正向流派契合提示。
    h.push(sampleInGameOverlayPayload({ stylesReady: true, cards }));
    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.ok(slots[0].querySelector("[data-overlay-style-fit]"));
    assert.ok(slots[1].querySelector("[data-overlay-style-fit]"));
    assert.equal(slots[2].querySelector(".mayhem-ao-tag"), null);
    assert.doesNotMatch(h.stage.textContent, /不在.*流派/);
  } finally {
    h.close();
  }
});

test("R325 W3 T14：子开关控制、Visible:false / foreground:false / hide 隐藏清理与 XSS 防护", () => {
  const h = createAugmentOverlayHarness();
  try {
    // 子开关关闭时隐藏推荐标与流派契合，同时对流派名做 XSS 转义
    h.push(sampleInGameOverlayPayload({
      settings: { recommendBadge: false, styleFitHint: false },
    }));
    assert.equal(h.stage.hidden, false);
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit]"), null);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit-none]"), null);

    // 开启 styleFitHint 验证 XSS 转义与装备 ID 校验
    h.push(sampleInGameOverlayPayload({
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        {
          slot: 0,
          status: "ready",
          augmentId: 1029,
          tier: "S",
          winRate: 0.552,
          games: 12000,
          recommended: true,
          styleFit: { name: "<img onerror=1>小蜜蜂", coreItems: [6672, -1] },
        },
      ],
    }));
    assert.equal(h.stage.querySelector(".mayhem-ao-tag-name img"), null);
    assert.equal(h.stage.querySelector(".mayhem-ao-tag-name").textContent, "<img onerror=1>小蜜蜂");
    assert.equal(h.stage.querySelectorAll(".mayhem-ao-item img").length, 1);

    // Visible:false 立即清空并隐藏
    h.push(sampleInGameOverlayPayload({ visible: false }));
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");

    // foreground:false 立即清空并隐藏
    h.push(sampleInGameOverlayPayload());
    assert.equal(h.stage.hidden, false);
    h.push(sampleInGameOverlayPayload({ foreground: false }));
    assert.equal(h.stage.hidden, true);

    // hide 指令（destroy:false 与 destroy:true）均清空并隐藏
    h.push(sampleInGameOverlayPayload());
    assert.equal(h.stage.hidden, false);
    h.push({ type: "hide", target: "in-game", destroy: false });
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");

    h.push(sampleInGameOverlayPayload());
    h.push({ type: "hide", target: "in-game", destroy: true });
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");
  } finally {
    h.close();
  }
});

test("R325 W3 T14：高 DPI 首帧隐藏态回退优先结合 clientRectDip 推导缩放，避免放大溢出", () => {
  // 150% DPI 下 1920x1080 对应 clientRectDip 1280x720，overlayRect 物理像素 1058x111 折算 DIP 为 705.33x74，
  // 缩放比应精确为 74/111 = 0.6667（而不是误用 1.0）。
  const h = createAugmentOverlayHarness({ width: 0, height: 0, devicePixelRatio: 1 });
  try {
    h.push(sampleInGameOverlayPayload({
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      clientRectDip: { x: 0, y: 0, w: 1280, h: 720 },
    }));
    const scale = Number(h.stage.style.getPropertyValue("--ao-scale"));
    assert.ok(Math.abs(scale - (1 / 1.5)) < 0.01, `expected scale ~0.6667 from clientRectDip, got ${scale}`);

    // 缺少 clientRectDip 时回退 devicePixelRatio
    h.w.devicePixelRatio = 1.25;
    h.push(sampleInGameOverlayPayload({
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      clientRectDip: null,
    }));
    const dprScale = Number(h.stage.style.getPropertyValue("--ao-scale"));
    assert.ok(Math.abs(dprScale - (1 / 1.25)) < 0.01, `expected scale ~0.8 from dpr, got ${dprScale}`);

    // R327 T32：直传 dpiScale 与 overlayRectDip 时优先直接缩放，避免首帧再探测
    h.w.devicePixelRatio = 1;
    h.push(sampleInGameOverlayPayload({
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      clientRectDip: null,
      dpiScale: 1.5,
    }));
    const directDpiScale = Number(h.stage.style.getPropertyValue("--ao-scale"));
    assert.ok(Math.abs(directDpiScale - (1 / 1.5)) < 0.01, `expected scale ~0.6667 from dpiScale, got ${directDpiScale}`);

    // 即使预建窗 innerWidth 尚未 resize，直传 overlayRectDip 也能立刻算出精确缩放
    h.w.innerWidth = 1058;
    h.w.innerHeight = 111;
    h.push(sampleInGameOverlayPayload({
      overlayRectDip: { x: 287, y: 47, w: 705, h: 74 },
    }));
    const directDipRectScale = Number(h.stage.style.getPropertyValue("--ao-scale"));
    assert.ok(Math.abs(directDipRectScale - (74 / 111)) < 0.01, `expected scale ~0.6667 from overlayRectDip, got ${directDipRectScale}`);
  } finally {
    h.close();
  }
});

test("R328 T43：去掉 500 场门槛与「样本不足」文案/样式，有多少数据显示多少，无统计以「—」占位", () => {
  // 1. 静态检查：CSS 与 JS 彻底删除样本不足规则、500 场门槛与相关文案。
  assert.doesNotMatch(overlayCSS, /\.is-low-sample|\.mayhem-ao-low-sample-title|\.mayhem-ao-low-sample-games/, "CSS 不得残留样本不足样式规则");
  assert.doesNotMatch(overlayJS, /MIN_SAMPLE_GAMES|样本不足|is-low-sample|mayhem-ao-low-sample/, "JS 不得残留 500 场门槛与样本不足文案");

  // 2. DOM 渲染：有胜率哪怕场次 <500 且带样本不足字段也直接显示真实统计；无胜率以「—」占位且无说明文字。
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    h.push(sampleInGameOverlayPayload({
      statsReady: true,
      stylesReady: false,
      cards: [
        { slot: 0, status: "ready", augmentId: 1056, games: 291, lowSample: true },
        { slot: 1, status: "ready", augmentId: 1028, tier: "A", winRate: 0.52, deltaWinRate: 0.014, pickRate: 0.045, stageRank: 12, stageTotal: 58, games: 186, lowSample: true, insufficientSample: true },
        { slot: 2, status: "ready", augmentId: 1347, games: 0 },
      ],
    }));

    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots.length, 3);
    assert.doesNotMatch(h.stage.textContent, /样本不足|仅\s*\d+\s*场|统计口径|免责|仅供参考/, "界面严禁出现样本不足与任何说明性文字");
    assert.equal(h.stage.querySelector(".is-low-sample"), null);

    // 槽 0：无胜率但有 291 场，胜率以「—」占位、场次如实展示 291
    assert.equal(slots[0].dataset.cardStatus, "no-stats");
    assert.equal(slots[0].querySelector(".mayhem-ao-wr-val").textContent, "—");
    assert.equal(slots[0].querySelector(".mayhem-ao-stat-pick").textContent, "—");
    assert.equal(slots[0].querySelector(".mayhem-ao-stat-rank").textContent, "—");
    assert.equal(slots[0].querySelector(".mayhem-ao-stat-games").textContent, "291");

    // 槽 1：186 场（<500）但有胜率 52.0%，必须直接完整展示统计，且忽略 lowSample/insufficientSample 字段
    assert.equal(slots[1].dataset.cardStatus, "ready");
    assert.equal(slots[1].querySelector(".mayhem-ao-wr-val").textContent, "52.0%");
    assert.match(slots[1].textContent, /52\.0%.*较均值 \+1\.4.*4\.5%.*#12\/58.*186/);

    // 槽 2：彻底无统计数据（games: 0、无 winRate），各项指标统一以「—」占位
    assert.equal(slots[2].dataset.cardStatus, "no-stats");
    assert.equal(slots[2].querySelector(".mayhem-ao-wr-val").textContent, "—");
    assert.equal(slots[2].querySelector(".mayhem-ao-stat-games").textContent, "—");

    // 边界：极小样本（12 场、499 场）带胜率均正常显示；缺失 games 与无 winRate 时全为「—」
    h.push(sampleInGameOverlayPayload({
      statsReady: true,
      cards: [
        { slot: 0, status: "ready", augmentId: 1347 },
        { slot: 1, status: "ready", augmentId: 1348, winRate: 0.612, games: 12 },
        { slot: 2, status: "ready", augmentId: 1349, winRate: 0.495, games: 499 },
      ],
    }));
    const edgeSlots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(edgeSlots[0].dataset.cardStatus, "no-stats");
    assert.equal(edgeSlots[0].querySelector(".mayhem-ao-wr-val").textContent, "—");
    assert.equal(edgeSlots[0].querySelector(".mayhem-ao-stat-games").textContent, "—");
    assert.equal(edgeSlots[1].dataset.cardStatus, "ready");
    assert.equal(edgeSlots[1].querySelector(".mayhem-ao-wr-val").textContent, "61.2%");
    assert.equal(edgeSlots[1].querySelector(".mayhem-ao-stat-games").textContent, "12");
    assert.equal(edgeSlots[2].dataset.cardStatus, "ready");
    assert.equal(edgeSlots[2].querySelector(".mayhem-ao-wr-val").textContent, "49.5%");
    assert.equal(edgeSlots[2].querySelector(".mayhem-ao-stat-games").textContent, "499");
    assert.doesNotMatch(h.stage.textContent, /样本不足|仅\s*\d+\s*场/);

    // 3. 数据未就绪 / 识别中（加载中状态）仍显示骨架屏，不误显无数据占位
    h.push(sampleInGameOverlayPayload({
      statsReady: false,
      stylesReady: false,
      cards: [
        { slot: 0, status: "loading", augmentId: 0 },
        { slot: 1, status: "ready", augmentId: 1056, games: 0 },
        { slot: 2, status: "ready", augmentId: 1028, games: 186 },
      ],
    }));
    const loadingSlots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(loadingSlots[0].dataset.cardStatus, "loading");
    assert.equal(loadingSlots[1].dataset.cardStatus, "pending-stats");
    assert.equal(loadingSlots[2].dataset.cardStatus, "pending-stats");
    assert.doesNotMatch(h.stage.textContent, /样本不足|仅\s*\d+\s*场/);
  } finally {
    h.close();
  }
});

test("R328 T43：前端增量更新（相同 payload 不动 DOM、单槽变化只改该槽）", () => {
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    const base_payload = sampleInGameOverlayPayload();
    h.push(base_payload);

    const band_before = h.stage.querySelector("[data-overlay-band]");
    const slots_before = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    const chips_before = slots_before.map((el) => el.querySelector(".mayhem-ao-chip"));
    const imgs_before = slots_before.map((el) => el.querySelector("img"));

    const records = [];
    const observer = new h.w.MutationObserver((list) => records.push(...list));
    observer.observe(h.stage, { subtree: true, childList: true, attributes: true, characterData: true });

    // 1. 推送完全相同的深拷贝 payload（含可忽略的样本不足标记字段）：零 DOM 变更、节点引用完全不变。
    const dup_payload = JSON.parse(JSON.stringify(base_payload));
    dup_payload.cards[0].lowSample = true;
    h.push(dup_payload);
    records.push(...observer.takeRecords());
    assert.equal(records.length, 0, `相同 payload 不得触发任何 DOM 变更，实际变更数=${records.length}`);
    assert.equal(h.stage.querySelector("[data-overlay-band]"), band_before, "band 容器节点必须复用");
    const slots_after_dup = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    for (let i = 0; i < 3; i += 1) {
      assert.equal(slots_after_dup[i], slots_before[i], `槽 ${i} 容器节点必须保持同一引用`);
      assert.equal(slots_after_dup[i].querySelector(".mayhem-ao-chip"), chips_before[i], `槽 ${i} 卡片节点不得重建`);
      assert.equal(slots_after_dup[i].querySelector("img"), imgs_before[i], `槽 ${i} 图标节点不得重建`);
    }

    // 2. 仅槽 1 发生变化：只更新槽 1，band、槽 0、槽 2 的 DOM 节点和子树纹丝不动。
    const single_slot_payload = JSON.parse(JSON.stringify(base_payload));
    single_slot_payload.cards[1] = {
      ...single_slot_payload.cards[1],
      augmentId: 1099,
      tier: "S",
      winRate: 0.541,
      deltaWinRate: 0.005,
      games: 7100,
    };
    h.push(single_slot_payload);
    const single_mutations = observer.takeRecords();
    assert.ok(single_mutations.length > 0, "变化的槽 1 必须执行 DOM 更新");
    assert.equal(h.stage.querySelector("[data-overlay-band]"), band_before, "单槽更新不得重建 band");
    const slots_after_patch = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_after_patch[0], slots_before[0]);
    assert.equal(slots_after_patch[0].querySelector(".mayhem-ao-chip"), chips_before[0], "未变槽 0 卡片不得重绘");
    assert.equal(slots_after_patch[0].querySelector("img"), imgs_before[0], "未变槽 0 图标不得重绘");
    assert.equal(slots_after_patch[2], slots_before[2]);
    assert.equal(slots_after_patch[2].querySelector(".mayhem-ao-chip"), chips_before[2], "未变槽 2 卡片不得重绘");
    assert.equal(slots_after_patch[2].querySelector("img"), imgs_before[2], "未变槽 2 图标不得重绘");
    assert.equal(slots_after_patch[1].dataset.augmentId, "1099");
    assert.match(slots_after_patch[1].textContent, /54\.1%/);
    for (const mutation of single_mutations) {
      assert.equal(
        slots_before[1] === mutation.target || slots_before[1].contains(mutation.target),
        true,
        `单槽变更不得波及未变槽，意外变更目标=${mutation.target?.outerHTML || mutation.target?.nodeName}`,
      );
    }

    observer.disconnect();
  } finally {
    h.close();
  }
});

test("R328 T43：短暂中间态抑制（≤300ms 恢复零闪烁、>300ms 提交真实状态、新卡瞬切与跨轮/隐藏清理）", () => {
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    const base_payload = sampleInGameOverlayPayload();
    h.push(base_payload);

    const observer = new h.w.MutationObserver(() => {});
    observer.observe(h.stage, { subtree: true, childList: true, attributes: true, characterData: true });

    // 场景 A：悬停抖动使槽 1 瞬变 loading -> unknown，并伴随 D9 将槽 0 推荐临时撤掉，但在 280ms 内恢复为同一结果。
    const hover_loading = JSON.parse(JSON.stringify(base_payload));
    hover_loading.cards[0].recommended = false;
    hover_loading.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    h.push(hover_loading);
    assert.equal(observer.takeRecords().length, 0, "刚跌入 loading 时应抑制闪烁，零 DOM 变更");
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[1].dataset.cardStatus, "ready");
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"), "抑制期连带保住推荐角标防闪烁");

    // 180ms 时再推一次 unknown，不得顺延计时器且仍零变更。
    h.advance(180);
    const hover_unknown = JSON.parse(JSON.stringify(hover_loading));
    hover_unknown.cards[1] = { slot: 1, status: "unknown", augmentId: 0 };
    h.push(hover_unknown);
    assert.equal(observer.takeRecords().length, 0, "280ms 内切换 unknown 仍应被抑制");

    // 280ms 恢复为同一结果：取消定时器，全程零 DOM 变更，再推进 500ms 亦无回退。
    h.advance(100);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    assert.equal(observer.takeRecords().length, 0, "≤300ms 恢复原卡全程应零 DOM 变更");
    assert.equal(h.pendingTimerCount(), 0, "恢复后必须取消抑制定时器");
    h.advance(500);
    assert.equal(observer.takeRecords().length, 0);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[1].dataset.cardStatus, "ready");

    // 场景 B：持续超过 300ms 未恢复（真重随慢加载或真遮挡），且中途每 100ms 收到帧绝不无限顺延。
    h.push(hover_loading);
    h.advance(100);
    h.push(hover_loading);
    h.advance(199);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[1].dataset.cardStatus, "ready", "299ms 仍处于抑制窗内");
    h.advance(1); // 满 300ms
    const slots_expired = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_expired[1].dataset.cardStatus, "loading", "满 300ms 后必须提交真实 loading 中间态");
    assert.equal(slots_expired[0].querySelector("[data-overlay-recommended]"), null, "满 300ms 后同步应用最新 D9 推荐状态");
    assert.equal(h.pendingTimerCount(), 0);
    observer.takeRecords();

    // 场景 C：在 ≤300ms 抑制期内快速重随出新卡（augmentId 变化），立刻切到新卡无需干等满 300ms。
    h.push(JSON.parse(JSON.stringify(base_payload)));
    observer.takeRecords();
    h.push(hover_loading);
    h.advance(120);
    const rerolled_new = JSON.parse(JSON.stringify(base_payload));
    rerolled_new.cards[1] = {
      slot: 1,
      status: "ready",
      augmentId: 1999,
      tier: "OP",
      winRate: 0.588,
      deltaWinRate: 0.052,
      pickRate: 0.141,
      stageRank: 1,
      stageTotal: 58,
      games: 4200,
      recommended: true,
    };
    rerolled_new.cards[0].recommended = false;
    h.push(rerolled_new);
    assert.equal(h.pendingTimerCount(), 0, "新卡到达应立即取消抑制定时器");
    const slots_rerolled = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_rerolled[1].dataset.augmentId, "1999");
    assert.match(slots_rerolled[1].textContent, /58\.8%/);
    assert.ok(slots_rerolled[1].querySelector("[data-overlay-recommended]"));
    assert.equal(slots_rerolled[0].querySelector("[data-overlay-recommended]"), null);

    // 场景 D：抑制期内发生跨轮切换或 visible:false，立刻清理定时器且不跨轮残留旧卡。
    const hold_again = JSON.parse(JSON.stringify(rerolled_new));
    hold_again.cards[2] = { slot: 2, status: "unknown", augmentId: 0 };
    h.push(hold_again);
    assert.equal(h.pendingTimerCount(), 1);
    h.push(sampleInGameOverlayPayload({
      round: 3,
      cards: [
        { slot: 0, status: "loading", augmentId: 0 },
        { slot: 1, status: "loading", augmentId: 0 },
        { slot: 2, status: "loading", augmentId: 0 },
      ],
    }));
    assert.equal(h.pendingTimerCount(), 0, "跨轮切换必须立即清空上一轮抑制定时器");
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[2].dataset.cardStatus, "loading", "跨轮时不得沿用旧轮卡片");

    // 抑制期内收到 visible:false 必须清掉定时器，推进 500ms 后绝不幽灵回显。
    h.push(sampleInGameOverlayPayload({ round: 3 }));
    const r3_drop = sampleInGameOverlayPayload({ round: 3 });
    r3_drop.cards[0] = { slot: 0, status: "loading", augmentId: 0 };
    h.push(r3_drop);
    assert.equal(h.pendingTimerCount(), 1);
    h.push({ type: "in-game", visible: false });
    assert.equal(h.pendingTimerCount(), 0);
    assert.equal(h.stage.hidden, true);
    h.advance(500);
    assert.equal(h.stage.hidden, true, "隐藏后定时器不得回显旧舞台");

    observer.disconnect();
  } finally {
    h.close();
  }
});

test("R328 T43 返工1：抑制期 D9 严格一致（槽1抑制+槽2换卡、抑制槽自身旧推荐、recommendBadge 关闭与多槽交错到期）", () => {
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    const base_payload = sampleInGameOverlayPayload();
    h.push(base_payload);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));

    // 场景 1（槽 1 抑制 + 槽 2 换新卡）：
    // t=0 槽 1 跌入 loading（被抑制），槽 0/2 未换卡 -> 槽 0 暂保留旧★推荐。
    const slot1_loading = JSON.parse(JSON.stringify(base_payload));
    slot1_loading.cards[0].recommended = false;
    slot1_loading.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    h.push(slot1_loading);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"), "非抑制槽均未换卡时允许暂保旧★推荐");

    // t=100ms 槽 1 仍在抑制期，槽 2 重随出更高胜率新卡 1999（后端按 D9 全组 recommended:false）-> 必须立刻清掉整组★推荐。
    h.advance(100);
    const slot1_hold_slot2_swap = JSON.parse(JSON.stringify(slot1_loading));
    slot1_hold_slot2_swap.cards[2] = {
      slot: 2,
      status: "ready",
      augmentId: 1999,
      tier: "OP",
      winRate: 0.62,
      deltaWinRate: 0.084,
      pickRate: 0.16,
      stageRank: 1,
      stageTotal: 58,
      games: 8400,
      recommended: false,
    };
    h.push(slot1_hold_slot2_swap);
    const slots_after_swap = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_after_swap[1].dataset.cardStatus, "ready", "槽 1 仍处于 300ms 抑制窗内");
    assert.equal(slots_after_swap[2].dataset.augmentId, "1999", "槽 2 必须立刻切到新卡");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "槽 1 抑制 + 槽 2 换卡时整组严禁保留旧★推荐（违背 D9）");

    // t=150ms 再次推同帧：确认旧★推荐绝不幽灵复活。
    h.advance(50);
    h.push(JSON.parse(JSON.stringify(slot1_hold_slot2_swap)));
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "连续帧不得让旧★推荐幽灵复活");

    // 场景 2（原★推荐槽 0 自身进入抑制期 + 槽 2 换新卡）：抑制槽自身的 recommended 也必须一并清掉，且后续帧不复活。
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));
    const slot0_loading = JSON.parse(JSON.stringify(base_payload));
    slot0_loading.cards[0] = { slot: 0, status: "loading", augmentId: 0 };
    h.push(slot0_loading);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"), "槽 0 单独短暂抖动、槽 1/2 未换卡时暂保旧★推荐");

    h.advance(80);
    const slot0_hold_slot2_swap = JSON.parse(JSON.stringify(slot0_loading));
    slot0_hold_slot2_swap.cards[2] = { ...slot1_hold_slot2_swap.cards[2] };
    h.push(slot0_hold_slot2_swap);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[0].dataset.cardStatus, "ready");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "抑制槽自身为旧推荐且他槽换卡时，抑制槽也必须清掉★推荐");

    h.advance(60);
    h.push(JSON.parse(JSON.stringify(slot0_hold_slot2_swap)));
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "抑制槽缓存的 recommended 已清空，后续帧不得幽灵复活");

    // 场景 3（recommendBadge === false）：关闭推荐标开关进入抑制期，整组清掉 recommended，不得写入残留推荐态。
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    const badge_off_loading = JSON.parse(JSON.stringify(base_payload));
    badge_off_loading.settings.recommendBadge = false;
    badge_off_loading.cards[0].recommended = false;
    badge_off_loading.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    h.push(badge_off_loading);
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "recommendBadge 关闭时不得保留旧★推荐");
    // 在同一抑制期内重新开启 recommendBadge 但后端仍发 recommended:false：因前一步已清掉缓存推荐，不会错把脏推荐复活。
    h.advance(50);
    const badge_on_again = JSON.parse(JSON.stringify(badge_off_loading));
    badge_on_again.settings.recommendBadge = true;
    h.push(badge_on_again);
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null);

    // 场景 4（多槽交错到期）：t=0 槽 1 进抑制，t=100ms 槽 2 进抑制；t=300ms 槽 1 先到期为真实 loading 时，槽 0 旧★推荐必须立刻清掉。
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));
    h.push(slot1_loading);
    h.advance(100);
    const slot1_and_slot2_loading = JSON.parse(JSON.stringify(slot1_loading));
    slot1_and_slot2_loading.cards[2] = { slot: 2, status: "loading", augmentId: 0 };
    h.push(slot1_and_slot2_loading);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"), "槽 1/2 均在抑制窗且槽 0 未变时暂保推荐");
    h.advance(200); // t=300ms：槽 1 到期为真实 loading，槽 2 仍余 100ms 抑制
    const staggered_slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(staggered_slots[1].dataset.cardStatus, "loading");
    assert.equal(staggered_slots[2].dataset.cardStatus, "ready");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "槽 1 真实显露 loading 时，非抑制槽不再完整就绪，必须立刻清掉★推荐");
  } finally {
    h.close();
  }
});

test("R328 T43 返工2：抑制窗内非抑制槽同 ID 变为无统计或 games===0 时立刻撤除★推荐（严守 D20）", () => {
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    const base_payload = sampleInGameOverlayPayload();
    h.push(base_payload);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));

    // 场景 1（抑制窗内非抑制槽同 ID 变为无统计：缺 winRate）：
    // t=0 槽 1 跌入 loading 进入 300ms 抑制，槽 0/2 有效统计且未换卡 -> 槽 0 暂保留★推荐。
    const slot1_loading = JSON.parse(JSON.stringify(base_payload));
    slot1_loading.cards[0].recommended = false;
    slot1_loading.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    h.push(slot1_loading);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));

    // t=80ms 槽 1 仍在抑制窗内，槽 2 保持同 augmentId=1077 但统计突变为无 winRate（后端按 D20 撤除整组 recommended）。
    h.advance(80);
    const slot2_no_stats = JSON.parse(JSON.stringify(slot1_loading));
    slot2_no_stats.cards[2] = {
      slot: 2,
      status: "ready",
      augmentId: 1077,
      games: 120,
      recommended: false,
    };
    h.push(slot2_no_stats);
    const slots_no_stats = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_no_stats[1].dataset.cardStatus, "ready", "槽 1 仍处于 300ms 抑制窗内");
    assert.equal(slots_no_stats[2].dataset.cardStatus, "no-stats", "槽 2 应立即刷新为无统计占位");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "非抑制槽同 ID 变为无统计时必须立刻撤除★推荐（D20）");

    // 后续同帧不幽灵复活★推荐。
    h.advance(50);
    h.push(JSON.parse(JSON.stringify(slot2_no_stats)));
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null);

    // 场景 2（抑制窗内非抑制槽同 ID 变为 games === 0，即使仍携带 winRate）：
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));
    h.push(JSON.parse(JSON.stringify(slot1_loading)));
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));

    h.advance(80);
    const slot2_zero_games = JSON.parse(JSON.stringify(slot1_loading));
    slot2_zero_games.cards[2] = {
      ...slot2_zero_games.cards[2],
      games: 0,
      recommended: false,
    };
    h.push(slot2_zero_games);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[1].dataset.cardStatus, "ready");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "非抑制槽同 ID 变为 games===0 时必须立刻撤除★推荐（D20）");

    // 场景 3（原★推荐槽 0 自身在抑制窗内 + 非抑制槽 2 同 ID 变为 games === 0）：抑制槽缓存的 recommended 也必须清掉且不复活。
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    const slot0_loading = JSON.parse(JSON.stringify(base_payload));
    slot0_loading.cards[0] = { slot: 0, status: "loading", augmentId: 0 };
    h.push(slot0_loading);
    assert.ok(h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"));

    h.advance(80);
    const slot0_hold_slot2_zero = JSON.parse(JSON.stringify(slot0_loading));
    slot0_hold_slot2_zero.cards[2] = {
      ...slot0_hold_slot2_zero.cards[2],
      games: 0,
      recommended: false,
    };
    h.push(slot0_hold_slot2_zero);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[0].dataset.cardStatus, "ready");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "抑制槽自身为旧推荐且他槽 games===0 时必须清掉★推荐");
    h.advance(50);
    h.push(JSON.parse(JSON.stringify(slot0_hold_slot2_zero)));
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "已清掉的抑制槽缓存推荐不得在后续帧幽灵复活");
    // 抑制窗内三槽恢复有效统计且槽 0 重新 ready 并携带 recommended:true -> 取消抑制缓存并重新亮起★推荐。
    h.advance(50);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    assert.equal(h.pendingTimerCount(), 0, "槽 0 恢复有效帧后应取消剩余抑制定时器");
    assert.ok(
      h.stage.querySelectorAll("[data-overlay-slot]")[0].querySelector("[data-overlay-recommended]"),
      "三槽恢复有效帧后 [data-overlay-recommended] 必须重新出现",
    );

    // 场景 4（刚进入抑制窗的首帧即伴随非抑制槽同 ID 变为 games===0）：首帧就不得保留旧★推荐。
    h.advance(300);
    h.push(JSON.parse(JSON.stringify(base_payload)));
    const first_frame_zero_games = JSON.parse(JSON.stringify(base_payload));
    first_frame_zero_games.cards[0].recommended = false;
    first_frame_zero_games.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    first_frame_zero_games.cards[2] = { ...first_frame_zero_games.cards[2], games: 0 };
    h.push(first_frame_zero_games);
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null, "进入抑制窗首帧即存在 games===0 槽时不得暂留★推荐");
  } finally {
    h.close();
  }
});

test("R328 T43 返工1：全槽同时跌为 loading/unknown 时跳过 300ms 抑制立即提交", () => {
  const h = createAugmentOverlayHarness({ fakeClock: true });
  try {
    const base_payload = sampleInGameOverlayPayload();
    h.push(base_payload);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]").length, 3);

    // 场景 1：同上下文（round/rarity/championId/cardCount 均未变）下 3 槽同时跌入 loading/unknown（如界面切走或 ESC 遮挡）-> 0ms 立即提交。
    const all_dropped = JSON.parse(JSON.stringify(base_payload));
    all_dropped.cards = [
      { slot: 0, status: "loading", augmentId: 0 },
      { slot: 1, status: "unknown", augmentId: 0 },
      { slot: 2, status: "loading", augmentId: 0 },
    ];
    h.push(all_dropped);
    assert.equal(h.pendingTimerCount(), 0, "全槽同时跌为 loading/unknown 时不得启动 300ms 抑制定时器");
    const slots_immediate = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_immediate[0].dataset.cardStatus, "loading");
    assert.equal(slots_immediate[1].dataset.cardStatus, "unknown");
    assert.equal(slots_immediate[2].dataset.cardStatus, "loading");
    assert.equal(h.stage.querySelector("[data-overlay-recommended]"), null);
    assert.doesNotMatch(h.stage.textContent, /55\.2|52\.9|48\.1/, "全槽跌落时不得滞留旧卡数据");

    // 场景 2：已有单槽处于 300ms 抑制期时，随后全槽同时跌为 loading/unknown -> 立即清理旧抑制定时器并整排 0ms 提交。
    h.push(JSON.parse(JSON.stringify(base_payload)));
    const single_drop = JSON.parse(JSON.stringify(base_payload));
    single_drop.cards[0].recommended = false;
    single_drop.cards[1] = { slot: 1, status: "loading", augmentId: 0 };
    h.push(single_drop);
    assert.equal(h.pendingTimerCount(), 1, "单槽抖动应正常进入 300ms 抑制");

    h.advance(100);
    h.push(JSON.parse(JSON.stringify(all_dropped)));
    assert.equal(h.pendingTimerCount(), 0, "全槽同时跌落必须立即清空此前挂起的单槽抑制定时器");
    const slots_after_all = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_after_all[0].dataset.cardStatus, "loading");
    assert.equal(slots_after_all[1].dataset.cardStatus, "unknown");
    assert.equal(slots_after_all[2].dataset.cardStatus, "loading");
    // 推进 500ms 确认无残留定时器副作用。
    h.advance(500);
    assert.equal(h.stage.querySelectorAll("[data-overlay-slot]")[1].dataset.cardStatus, "unknown");
  } finally {
    h.close();
  }
});

test("R327 T29：round 不在 1..4（如退回全轮 All 表下发 0 或超界 5）时显示总胜率与总排名且无口径说明", () => {
  const h = createAugmentOverlayHarness();
  try {
    // 退回全轮 All 表：后端下发 round=0，前端显示「总胜率」「总排名」并移除 stage.dataset.round。
    h.push(sampleInGameOverlayPayload({ round: 0 }));
    assert.equal(h.stage.hidden, false);
    assert.equal(h.stage.dataset.round, undefined);
    const slots_zero = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots_zero.length, 3);
    for (const slot of slots_zero) {
      assert.match(slot.textContent, /总胜率/);
      assert.match(slot.textContent, /总排名/);
      assert.doesNotMatch(slot.textContent, /第\s*\d+\s*轮胜率|本轮胜率|本轮排名/);
    }
    assert.doesNotMatch(h.stage.textContent, /统计口径|口径|免责|预估胜率|五人贡献|ARAMKit|仅供参考|强烈建议/i);

    // 超界轮次（round=5）：同样降级为「总胜率」「总排名」。
    h.push(sampleInGameOverlayPayload({ round: 5 }));
    const slots_five = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    for (const slot of slots_five) {
      assert.match(slot.textContent, /总胜率/);
      assert.match(slot.textContent, /总排名/);
      assert.doesNotMatch(slot.textContent, /第\s*5\s*轮胜率|本轮胜率|本轮排名/);
    }

    // 正常分轮（round=1 与 round=4）：保持「第 N 轮胜率」「本轮排名」。
    for (const stage_round of [1, 4]) {
      h.push(sampleInGameOverlayPayload({ round: stage_round }));
      assert.equal(h.stage.dataset.round, String(stage_round));
      const slots_stage = [...h.stage.querySelectorAll("[data-overlay-slot]")];
      for (const slot of slots_stage) {
        assert.match(slot.textContent, new RegExp(`第 ${stage_round} 轮胜率`));
        assert.match(slot.textContent, /本轮排名/);
        assert.doesNotMatch(slot.textContent, /总胜率|总排名/);
      }
    }
  } finally {
    h.close();
  }
});

test("R329 T56：不在推荐流派时不渲染否定提示且卡片自然收紧，命中流派保留正向提示", () => {
  // 1. 静态守卫：源码彻底移除「不在推荐流派里」文案、属性与死样式，卡片布局贴底收紧不留空白条。
  assert.doesNotMatch(overlayJS, /不在推荐流派里|data-overlay-style-fit-none|mayhem-ao-tag\s+is-none/, "JS 不得残留不在流派里的否定提示渲染");
  assert.doesNotMatch(overlayCSS, /\.mayhem-ao-tag\.is-none/, "CSS 不得残留 is-none 死样式");
  const slot_rule = overlayCSS.match(/\.mayhem-ao-slot\s*\{[^}]*\}/)?.[0] || "";
  const chip_rule = overlayCSS.match(/\.mayhem-ao-chip\s*\{[^}]*\}/)?.[0] || "";
  assert.match(slot_rule, /justify-content:\s*flex-end/, "槽位容器应底对齐，确保无流派提示卡片收紧后仍贴齐安全带底边");
  assert.doesNotMatch(chip_rule, /\bflex:\s*1\b|justify-content:\s*space-between/, "卡片不得强行拉伸撑满或两端分散导致空白条");
  assert.match(chip_rule, /max-height:\s*100%/, "卡片自然收紧同时须限制在安全带高度内");

  // 2. DOM 行为：命中流派保留正向提示，未命中或空白流派名均不渲染标签且不留空子元素。
  const h = createAugmentOverlayHarness();
  try {
    const base_cards = sampleInGameOverlayPayload().cards;
    h.push(sampleInGameOverlayPayload({
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        base_cards[0],
        { ...base_cards[1], styleFit: { name: "   ", coreItems: [3115] } },
        base_cards[2],
      ],
    }));

    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots.length, 3);
    // 槽 0：正向提示（含流派名与核心装图标）完整保留
    assert.ok(slots[0].querySelector("[data-overlay-style-fit]"));
    assert.match(slots[0].querySelector("[data-overlay-style-fit]").textContent, /契合 攻速暴击 流派/);
    assert.equal(slots[0].querySelectorAll(".mayhem-ao-item img").length, 2);
    // R330 D5 变更：流派标签已移出数据框主体外挂在 .mayhem-ao-wrap 左上边缘，主体仅保留推荐角标与两段数据块。
    assert.deepEqual(
      [...slots[0].querySelector(".mayhem-ao-chip").children].map((el) => el.classList[0]),
      ["mayhem-ao-rec", "mayhem-ao-main", "mayhem-ao-stats"],
    );

    // 槽 1（空白流派名）与槽 2（无 styleFit）：不渲染任何流派标签或空占位
    for (const idx of [1, 2]) {
      const chip = slots[idx].querySelector(".mayhem-ao-chip");
      assert.equal(slots[idx].querySelector("[data-overlay-style-fit]"), null);
      assert.equal(slots[idx].querySelector("[data-overlay-style-fit-none]"), null);
      assert.equal(slots[idx].querySelector(".mayhem-ao-tag"), null);
      assert.deepEqual(
        [...chip.children].map((el) => el.classList[0]),
        ["mayhem-ao-main", "mayhem-ao-stats"],
        `槽 ${idx} 未命中流派时卡片子块应自然收紧为两段，不得残留空占位`,
      );
    }
    assert.doesNotMatch(h.stage.textContent, /不在推荐流派里|不在.*流派/);

    // 3. 增量切换：槽 0 换为不在流派的卡后正向提示消失且不出现否定提示；切回后正向提示恢复。
    h.push(sampleInGameOverlayPayload({
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        { ...base_cards[0], styleFit: null },
        { ...base_cards[1], styleFit: null },
        base_cards[2],
      ],
    }));
    assert.equal(h.stage.querySelector(".mayhem-ao-tag"), null);
    assert.doesNotMatch(h.stage.textContent, /不在.*流派/);

    h.push(sampleInGameOverlayPayload({
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: base_cards,
    }));
    assert.equal(h.stage.querySelectorAll("[data-overlay-style-fit]").length, 2);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit-none]"), null);
  } finally {
    h.close();
  }
});

test("T03 A5：局内卡片流派核心装图标按候选链逐个回退，全部失败隐藏图片保留占位，普通四位装备兼容", () => {
  const h = createAugmentOverlayHarness();
  try {
    const base_cards = sampleInGameOverlayPayload().cards;
    const lcu_src = "/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6697_Hubris.png";
    const aramkit_src = "/api/champion-asset?source=aramkit&path=%2Fassets%2Fitems%2F126697.png";
    h.push(sampleInGameOverlayPayload({
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        {
          ...base_cards[0],
          styleFit: {
            name: "穿甲爆发",
            coreItems: [126697, 3036],
            itemIcons: [
              { id: 126697, name: "狂妄", sources: [lcu_src, aramkit_src] },
            ],
          },
        },
        {
          ...base_cards[1],
          styleFit: {
            name: "无候选六位装",
            coreItems: [126699],
          },
        },
        base_cards[2],
      ],
    }));

    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    const items0 = [...slots[0].querySelectorAll(".mayhem-ao-item")];
    assert.equal(items0.length, 2);

    // 1. 6 位数装备 126697 先加载第 1 候选（LCU），触发 error 切换到第 2 候选（ARAMKit），再失败隐藏 img 保留 is-missing 占位。
    const img_six = items0[0].querySelector("img");
    assert.ok(img_six);
    assert.equal(img_six.getAttribute("src"), lcu_src);
    assert.equal(items0[0].classList.contains("is-missing"), false);

    const ViewEvent = h.stage.ownerDocument.defaultView.Event;
    img_six.dispatchEvent(new ViewEvent("error"));
    assert.equal(img_six.getAttribute("src"), aramkit_src);
    assert.equal(img_six.hidden, false);

    img_six.dispatchEvent(new ViewEvent("error"));
    assert.equal(img_six.hidden, true);
    assert.equal(img_six.getAttribute("src"), null);
    assert.equal(items0[0].classList.contains("is-missing"), true);

    // 2. 普通 4 位数装备 3036 在未传 itemIcons 条目时行为不变。
    const img_four = items0[1].querySelector("img");
    assert.ok(img_four);
    assert.equal(
      img_four.getAttribute("src"),
      "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fitems%2F3036.png",
    );

    // 3. 6 位数装备无候选时直接渲染等宽占位，不硬拼必败地址。
    const item_missing = slots[1].querySelector(".mayhem-ao-item");
    assert.ok(item_missing);
    assert.equal(item_missing.classList.contains("is-missing"), true);
    assert.equal(item_missing.querySelector("img"), null);
  } finally {
    h.close();
  }
});

test("T03 D5：流派标签移出数据框主体挂在左上边缘外挂，有/无流派三卡主体等高对齐且与推荐不重叠", () => {
  // 1. CSS 结构守卫：外挂标签脱离主体文档流，与 ★推荐 保持同一视觉语言（20px 高、11px 字号、10px 圆角），超长截断且与推荐左右不重叠。
  const wrap_rule = overlayCSS.match(/\.mayhem-ao-wrap\s*\{[^}]*\}/)?.[0] || "";
  const tag_rule = overlayCSS.match(/\.mayhem-ao-tag\s*\{[^}]*\}/)?.[0] || "";
  const tag_with_rec_rule = overlayCSS.match(/\.mayhem-ao-wrap\.has-rec\s+\.mayhem-ao-tag\s*\{[^}]*\}/)?.[0] || "";
  const tag_text_rule = overlayCSS.match(/\.mayhem-ao-tag-text\s*\{[^}]*\}/)?.[0] || "";
  assert.match(wrap_rule, /position:\s*relative/, "外层容器须为相对定位锚点");
  assert.match(tag_rule, /position:\s*absolute/, "流派标签须绝对定位脱离数据框主体流");
  assert.match(tag_rule, /left:\s*0/, "流派标签须锚定在左上边缘");
  assert.match(tag_rule, /bottom:\s*calc\(100%\s*-\s*1px\)/, "流派标签须向上外挂贴合数据框上沿");
  assert.match(tag_rule, /height:\s*20px/, "流派标签须与 ★推荐 保持同高度 20px");
  assert.match(tag_rule, /font-size:\s*11px/, "流派标签须与 ★推荐 保持同字号 11px");
  assert.match(tag_rule, /border-top-left-radius:\s*10px/, "流派标签须沿用 10px 圆角");
  assert.match(tag_with_rec_rule, /max-width:\s*calc\(100%\s*-\s*68px\)/, "与 ★推荐 同屏时须限定左侧宽度防止重叠");
  assert.match(tag_text_rule, /text-overflow:\s*ellipsis/, "过长流派文字须省略号截断");

  // 2. DOM 结构断言：有流派（含推荐）与无流派卡片的主体 .mayhem-ao-chip 内容流完全一致，外挂标签不在主体内。
  const h = createAugmentOverlayHarness();
  try {
    const base_cards = sampleInGameOverlayPayload().cards;
    h.push(sampleInGameOverlayPayload({
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        { ...base_cards[0], recommended: true, styleFit: { name: "叠角龙+缩小引擎超长流派名称测试", coreItems: [126697, 3036] } },
        { ...base_cards[1], recommended: false, styleFit: null },
        { ...base_cards[2], recommended: false, styleFit: null },
      ],
    }));

    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    const flow_children = (slot) => [...slot.querySelector(".mayhem-ao-chip").children]
      .filter((el) => !el.classList.contains("mayhem-ao-rec"))
      .map((el) => el.classList[0]);

    // 有流派槽 0 与无流派槽 1/2 的数据框主体内容流必须完全一致，保证三卡等高且上下对齐。
    assert.deepEqual(flow_children(slots[0]), ["mayhem-ao-main", "mayhem-ao-stats"]);
    assert.deepEqual(flow_children(slots[1]), ["mayhem-ao-main", "mayhem-ao-stats"]);
    assert.deepEqual(flow_children(slots[2]), ["mayhem-ao-main", "mayhem-ao-stats"]);

    const tag0 = slots[0].querySelector("[data-overlay-style-fit]");
    assert.ok(tag0, "命中流派槽 0 须渲染外挂标签");
    assert.equal(slots[0].querySelector(".mayhem-ao-chip [data-overlay-style-fit]"), null, "流派标签不得位于数据框主体 .mayhem-ao-chip 内");
    assert.equal(tag0.parentElement.classList.contains("mayhem-ao-wrap"), true, "流派标签须挂载在外层 .mayhem-ao-wrap");
    assert.equal(tag0.parentElement.classList.contains("has-rec"), true, "同屏有 ★推荐 时外层容器须标记 has-rec");
    assert.equal(slots[1].querySelector("[data-overlay-style-fit]"), null, "无流派槽不得渲染流派标签或空行");
    assert.equal(slots[2].querySelector("[data-overlay-style-fit]"), null, "无流派槽不得渲染流派标签或空行");
  } finally {
    h.close();
  }
});
