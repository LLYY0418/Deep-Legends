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

function createAugmentOverlayHarness({ width = 1058, height = 111, devicePixelRatio = 1, useRealPreload = false } = {}) {
  const dom = new JSDOM(overlayHTML, {
    url: "http://127.0.0.1:41234/mayhem-augment-overlay.html",
    runScripts: "outside-only",
  });
  const w = dom.window;
  Object.defineProperty(w, "innerWidth", { value: width, configurable: true, writable: true });
  Object.defineProperty(w, "innerHeight", { value: height, configurable: true, writable: true });
  Object.defineProperty(w, "devicePixelRatio", { value: devicePixelRatio, configurable: true, writable: true });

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
  const h = createAugmentOverlayHarness({ width: 1058, height: 111, useRealPreload: true });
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
    assert.equal(slotsA[1].querySelector("[data-overlay-recommended]"), null);
    assert.match(slotsA[1].textContent, /52\.9%.*较均值 -0\.7.*6,840/);
    assert.ok(slotsA[2].querySelector("[data-overlay-style-fit-none]"), "未命中推荐流派应提示不在推荐流派里");

    // 红线文案检查
    assert.doesNotMatch(h.stage.textContent, /统计口径|口径|免责|预估胜率|五人贡献|ARAMKit|仅供参考|强烈建议/i);

    // 状态 B：第 3 张点刷新，旧数据立即清掉显示识别中骨架屏
    h.push(sampleInGameOverlayPayload({
      cards: [
        sampleInGameOverlayPayload().cards[0],
        sampleInGameOverlayPayload().cards[1],
        { slot: 2, status: "loading", augmentId: 0 },
      ],
    }));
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

    // 状态 D：四选一 + 样本不足 + 未识别虚线框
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
    assert.equal(slotsD[2].dataset.cardStatus, "low-sample");
    assert.match(slotsD[2].textContent, /样本不足/);
    assert.equal(slotsD[3].dataset.cardStatus, "unknown");
    assert.match(slotsD[3].textContent, /未识别.*等待下一帧重试/);
    assert.equal(slotsD[3].querySelector(".mayhem-ao-chip").classList.contains("is-unknown"), true);
  } finally {
    h.close();
  }
});

test("T21：统计先展示，流派未就绪时省略契合结论", () => {
  const h = createAugmentOverlayHarness();
  try {
    const { cards } = sampleInGameOverlayPayload();
    const readyCards = cards.map(({ styleFit, ...card }) => card);
    h.push(sampleInGameOverlayPayload({ statsReady: false, stylesReady: false, cards: [
      { slot: 0, status: "ready", augmentId: 1029 },
    ] }));
    assert.doesNotMatch(h.stage.textContent, /样本不足/);

    h.push(sampleInGameOverlayPayload({ stylesReady: false, cards: readyCards }));
    assert.ok(h.stage.querySelector("[data-overlay-recommended]"));
    assert.match(h.stage.textContent, /55\.2/);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit-none]"), null);
    assert.equal(h.stage.querySelector("[data-overlay-style-fit]"), null);

    h.push(sampleInGameOverlayPayload({ cards: readyCards }));
    assert.equal(h.stage.querySelectorAll("[data-overlay-style-fit-none]").length, 3);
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

test("R327 T32：「样本不足」醒目样式、! 图标与「仅 X 场」文案（含无场次），且加载中绝不误显", () => {
  // 1. CSS 静态约束：字号 ≥14px（16px）、粗体、琥珀高对比（仅 rgb/rgba、零动画）。
  const titleRule = overlayCSS.match(/\.mayhem-ao-low-sample-title\s*\{([^}]+)\}/);
  assert.ok(titleRule, "缺少 .mayhem-ao-low-sample-title 样式规则");
  const titleFontSize = titleRule[1].match(/font-size\s*:\s*(\d+)px/);
  assert.ok(titleFontSize && Number(titleFontSize[1]) >= 14, `样本不足标题字号应 ≥14px，实际：${titleRule[1]}`);
  assert.match(titleRule[1], /font-weight\s*:\s*(700|800|bold)/, "样本不足标题必须粗体");
  assert.match(titleRule[1], /color\s*:\s*rgba?\(/, "样本不足标题必须使用 rgb/rgba 琥珀色");

  const chipRule = overlayCSS.match(/\.mayhem-ao-chip\.is-low-sample\s*\{([^}]+)\}/);
  assert.ok(chipRule, "缺少 .mayhem-ao-chip.is-low-sample 样式规则");
  assert.match(chipRule[1], /border-color\s*:\s*rgba?\(/, "样本不足卡片必须设置琥珀边框");
  assert.match(chipRule[1], /background\s*:\s*linear-gradient\([^)]*rgba?\(/, "样本不足卡片必须设置高对比背景");

  const badgeRule = overlayCSS.match(/\.mayhem-ao-chip\.is-low-sample\s+\.mayhem-ao-tb-placeholder\s*\{([^}]+)\}/);
  assert.ok(badgeRule, "缺少样本不足 ! 徽章高对比样式规则");
  assert.match(badgeRule[1], /background\s*:\s*rgba?\(/);

  // 2. DOM 渲染：有场次显示「!」+「样本不足」+「仅 X 场」，无场次不显示数字；绝无解释性文案；加载中绝不误显。
  const h = createAugmentOverlayHarness();
  try {
    h.push(sampleInGameOverlayPayload({
      statsReady: true,
      cards: [
        { slot: 0, status: "ready", augmentId: 1056, games: 291 },
        { slot: 1, status: "ready", augmentId: 1028, winRate: 0.52, games: 186 },
        { slot: 2, status: "ready", augmentId: 1347, games: 0 },
      ],
    }));

    const slots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(slots.length, 3);

    // 槽 0：真实 291 场（<500）
    assert.equal(slots[0].dataset.cardStatus, "low-sample");
    assert.equal(slots[0].querySelector(".mayhem-ao-tb-placeholder").textContent, "!");
    assert.equal(slots[0].querySelector(".mayhem-ao-low-sample-title").textContent, "样本不足");
    assert.equal(slots[0].querySelector(".mayhem-ao-low-sample-games").textContent, "仅 291 场");
    assert.equal(slots[0].textContent, "!样本不足仅 291 场", "不得包含任何多余解释性文字");

    // 槽 1：带 winRate 但 games=186 (<500) 同样判定为样本不足并显示「仅 186 场」
    assert.equal(slots[1].dataset.cardStatus, "low-sample");
    assert.equal(slots[1].querySelector(".mayhem-ao-tb-placeholder").textContent, "!");
    assert.equal(slots[1].querySelector(".mayhem-ao-low-sample-title").textContent, "样本不足");
    assert.equal(slots[1].querySelector(".mayhem-ao-low-sample-games").textContent, "仅 186 场");

    // 槽 2：无有效场次（games: 0），仅显示「!」与「样本不足」，不显示数字与「场」
    assert.equal(slots[2].dataset.cardStatus, "low-sample");
    assert.equal(slots[2].querySelector(".mayhem-ao-tb-placeholder").textContent, "!");
    assert.equal(slots[2].querySelector(".mayhem-ao-low-sample-title").textContent, "样本不足");
    assert.equal(slots[2].querySelector(".mayhem-ao-low-sample-games"), null, "无场次时不得渲染场次数字");
    assert.equal(slots[2].textContent, "!样本不足", "无场次时只显示 ! 与样本不足，不得加解释性文字");

    // 槽缺失 games 字段（undefined）同样不显示数字；异常脏数据（games >= 500 但缺 winRate）绝不误显「仅 800 场」
    h.push(sampleInGameOverlayPayload({
      statsReady: true,
      cards: [
        { slot: 0, status: "ready", augmentId: 1347 },
        { slot: 1, status: "ready", augmentId: 1348, games: 499 },
        { slot: 2, status: "ready", augmentId: 1349, games: 800 },
      ],
    }));
    const edgeSlots = [...h.stage.querySelectorAll("[data-overlay-slot]")];
    assert.equal(edgeSlots[0].dataset.cardStatus, "low-sample");
    assert.equal(edgeSlots[0].querySelector(".mayhem-ao-low-sample-games"), null);
    assert.equal(edgeSlots[0].textContent, "!样本不足");
    assert.equal(edgeSlots[1].dataset.cardStatus, "low-sample");
    assert.equal(edgeSlots[1].querySelector(".mayhem-ao-low-sample-games").textContent, "仅 499 场");
    assert.equal(edgeSlots[2].dataset.cardStatus, "low-sample");
    assert.equal(edgeSlots[2].querySelector(".mayhem-ao-low-sample-games"), null, "games >= MIN_SAMPLE_GAMES 时不得显示「仅 X 场」");
    assert.equal(edgeSlots[2].textContent, "!样本不足");

    // 3. 数据未就绪 / 识别中（加载中状态）绝不能误显成「样本不足」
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
    assert.doesNotMatch(h.stage.textContent, /样本不足|仅\s*\d+\s*场/, "加载中状态严禁误显样本不足");
    assert.equal(h.stage.querySelector(".is-low-sample"), null);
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
