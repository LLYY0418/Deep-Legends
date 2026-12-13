"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { EventEmitter } = require("node:events");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const webDir = __dirname;
const overlayHTML = fs.readFileSync(path.join(webDir, "mayhem-champ-overlay.html"), "utf8");
const overlayJS = fs.readFileSync(path.join(webDir, "mayhem-champ-overlay.js"), "utf8");
const overlayCSS = fs.readFileSync(path.join(webDir, "mayhem-champ-overlay.css"), "utf8");
const indexHTML = fs.readFileSync(path.join(webDir, "index.html"), "utf8");
const defaultIndexHTML = fs.readFileSync(path.join(webDir, "default", "index.html"), "utf8");
const embeddedAssetsGo = fs.readFileSync(path.join(webDir, "..", "embedded_assets.go"), "utf8");
const preloadSource = fs.readFileSync(path.join(webDir, "..", "..", "desktop", "overlay-preload.cjs"), "utf8");

function sampleChampSelectOverlayPayload(overrides = {}) {
  return {
    type: "champ-select",
    visible: true,
    clientRect: { x: 160, y: 90, w: 1600, h: 900 },
    foreground: true,
    settings: { roster: true, panel: true },
    selfChampionId: 145,
    selfChampionName: "虚空之女",
    selfChampionIcon: "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fchampion-icons%2F145.png",
    team: [
      { cellId: 0, championId: 238, name: "影流之主", isSelf: false, tier: "C", winRate: 0.475, rank: 131 },
      { cellId: 1, championId: 89, name: "曙光女神", isSelf: false, tier: "A", winRate: 0.518, rank: 41 },
      { cellId: 2, championId: 145, name: "虚空之女", isSelf: true, tier: "B", winRate: 0.487, rank: 103 },
      { cellId: 3, championId: 63, name: "复仇焰魂", isSelf: false, tier: "OP", winRate: 0.562, rank: 2 },
      { cellId: 4, championId: 875, name: "腕豪", isSelf: false, tier: "A", winRate: 0.524, rank: 29 },
    ],
    benchEnabled: true,
    candidateSource: "bench",
    bench: [
      { championId: 103, name: "九尾妖狐", tier: "A", winRate: 0.516, rank: 45, betterThanSelf: true },
      { championId: 45, name: "邪恶小法师", tier: "OP", winRate: 0.554, rank: 1, betterThanSelf: true },
      { championId: 81, name: "探险家", tier: "C", winRate: 0.472, rank: 140, betterThanSelf: false },
    ],
    insight: {
      patch: "16.23",
      team: {
        tier: "A",
        label: "较强",
        percentile: 76.4,
        duo: {
          championA: 63,
          championB: 875,
          nameA: "复仇焰魂",
          nameB: "腕豪",
          iconUrlA: "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fchampion-icons%2F63.png",
          iconUrlB: "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fchampion-icons%2F875.png",
          delta: 0.031,
        },
      },
      bestSwap: {
        championId: 45,
        name: "邪恶小法师",
        iconUrl: "/api/image?path=%2Flol-game-data%2Fassets%2Fv1%2Fchampion-icons%2F45.png",
        tier: "OP",
        winRate: 0.554,
        deltaWinRate: 0.067,
        teamTier: "S",
        teamPercentile: 89,
      },
    },
    styles: [
      {
        kind: "topWinRate",
        name: "小蜜蜂+牙仙子+回归基本功",
        winRate: 0.588,
        games: 423000,
        augments: [
          { id: 1001, name: "小蜜蜂", iconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png", core: true },
          { id: 1002, name: "牙仙子", iconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fteeth.png", core: false },
        ],
        coreItems: [6655, 3089, 4645],
      },
      {
        kind: "topGames",
        name: "虚幻武器+小蜜蜂",
        winRate: 0.535,
        games: 808000,
        augments: [
          { id: 1004, name: "虚幻武器", iconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fether.png", core: true },
        ],
        coreItems: [6655, 2510, 4645],
      },
    ],
    itemSetWritten: true,
    autoWriteEnabled: false,
    ...overrides,
  };
}

function createOverlayHarness({ width = 1600, height = 900, devicePixelRatio = 1, useRealPreload = false } = {}) {
  const dom = new JSDOM(overlayHTML, {
    url: "http://127.0.0.1:41234/mayhem-champ-overlay.html",
    runScripts: "outside-only",
  });
  const w = dom.window;
  Object.defineProperty(w, "innerWidth", { value: width, configurable: true, writable: true });
  Object.defineProperty(w, "innerHeight", { value: height, configurable: true, writable: true });
  Object.defineProperty(w, "devicePixelRatio", { value: devicePixelRatio, configurable: true, writable: true });

  const fetchCalls = [];
  w.fetch = async (url) => {
    fetchCalls.push(String(url));
    throw new Error("overlay page must not initiate fetch");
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
    stage: w.document.getElementById("mayhem-champ-overlay-stage"),
    fetchCalls,
    push(payload) {
      if (useRealPreload) {
        ipcEmitter.emit("mayhem-overlay-update", {}, payload);
      } else {
        for (const cb of [...listeners]) cb(payload);
      }
    },
    close() {
      w.deepLegendsMayhemChampOverlay?.dispose?.();
      dom.window.close();
    },
  };
}

test("R325 W3 T13：选人叠加页独立静态资源、零首屏侵入、CSP 无内联与全点击穿透", () => {
  assert.doesNotMatch(indexHTML, /mayhem-champ-overlay/, "index.html 严禁引用叠加页资源");
  assert.doesNotMatch(defaultIndexHTML, /mayhem-champ-overlay/, "default/index.html 严禁引用叠加页资源");
  assert.match(embeddedAssetsGo, /web\/mayhem-champ-overlay\.html/, "embedded_assets.go 必须嵌入 HTML");
  assert.match(embeddedAssetsGo, /web\/mayhem-champ-overlay\.js/, "embedded_assets.go 必须嵌入 JS");

  // CSP 合规：无内联 script、无 style 属性
  assert.doesNotMatch(overlayHTML, /<script(?![^>]*\bsrc=)/i, "叠加页 HTML 禁止内联 script");
  assert.doesNotMatch(overlayHTML, /\sstyle=/i, "叠加页 HTML 禁止内联 style 属性");
  assert.doesNotMatch(overlayJS.replace(/\/\*[\s\S]*?\*\//g, ""), /\sstyle=["'`$]/i, "叠加页 JS 模板禁止内联 style 属性");

  // 透明、无动画、全点击穿透、不抢焦点
  assert.match(overlayCSS, /background:\s*transparent/);
  assert.match(overlayCSS, /pointer-events:\s*none/);
  assert.match(overlayCSS, /user-select:\s*none/);
  assert.doesNotMatch(overlayCSS, /@keyframes|animation\s*:/i, "叠加窗严禁 CSS 动画以防压降 DWM 帧率");
});

test("R325 W3 T13：经真实 overlay-preload 通道渲染选人叠加（备选席/队友锚点、缩放、右侧卡片、无聚焦元素）", async () => {
  const h = createOverlayHarness({ width: 1280, height: 720, useRealPreload: true });
  try {
    assert.equal(h.stage.hidden, true, "未收到数据前保持隐藏");

    const payload = sampleChampSelectOverlayPayload();
    h.push(payload);

    assert.equal(h.stage.hidden, false);
    assert.equal(h.fetchCalls.length, 0, "叠加页绝不自行发起业务 fetch");
    assert.equal(h.stage.style.getPropertyValue("--co-scale"), "0.8", "1280x720 缩放系数应为 0.8");

    // 无可聚焦交互元素
    assert.equal(h.stage.querySelectorAll("button, input, a, select, textarea, [tabindex]").length, 0);

    // 备选席 3 项坐标与高于当前标记
    const benches = [...h.stage.querySelectorAll("[data-overlay-bench]")];
    assert.equal(benches.length, 3);
    assert.equal(benches[0].style.left, "470.5px");
    assert.equal(benches[0].style.top, "80px");
    assert.equal(benches[1].style.left, "543.75px");
    assert.equal(benches[1].classList.contains("is-better"), true);
    assert.equal(benches[2].classList.contains("is-better"), false);

    // 友方 5 人坐标（位于英雄名称与玩家名下方独立一行）、排名与自己高亮
    const teamChips = [...h.stage.querySelectorAll("[data-overlay-team]")];
    assert.equal(teamChips.length, 5);
    assert.equal(teamChips[0].style.left, "159px");
    assert.equal(teamChips[0].style.top, "190.5px");
    assert.equal(teamChips[2].dataset.overlaySelf, "true");
    assert.equal(teamChips[2].classList.contains("is-self"), true);
    assert.equal(teamChips[2].style.top, "390.5px");
    assert.match(teamChips[2].textContent, /48\.7%.*#103/);

    // 右侧面板：当前英雄、团队强度进度条、双人协同、备选更强、两套流派、已写入商店
    const panel = h.stage.querySelector("[data-overlay-panel]");
    assert.ok(panel);
    assert.match(panel.querySelector("[data-overlay-current]").textContent, /虚空之女.*排名 #103.*48\.7%/);
    const fill = panel.querySelector(".mayhem-co-meter-fill");
    assert.equal(fill.style.width, "76.4%");
    assert.match(panel.querySelector("[data-overlay-team-strength]").textContent, /较强.*强于 76% 的阵容/);
    assert.match(panel.querySelector("[data-overlay-duo]").textContent, /双人协同.*\+3\.1%/);
    assert.match(panel.querySelector("[data-overlay-swap]").textContent, /备选席更强.*邪恶小法师.*\+6\.7%/);

    const styles = [...panel.querySelectorAll("[data-overlay-style-kind]")];
    assert.equal(styles.length, 2);
    assert.deepEqual(styles.map((s) => s.dataset.overlayStyleKind), ["topWinRate", "topGames"]);
    assert.match(panel.querySelector("[data-overlay-written]").textContent, /方案已写入游戏商店/);

    // 红线检查：无预估胜率、无五人贡献、无统计口径/免责/ARAMKit
    assert.doesNotMatch(h.stage.textContent, /统计口径|口径|免责|预估胜率|五人贡献|ARAMKit|仅供参考/i);

    // resize 后动态更新缩放系数
    h.w.innerWidth = 1600;
    h.w.innerHeight = 900;
    h.w.dispatchEvent(new h.w.Event("resize"));
    assert.equal(h.stage.style.getPropertyValue("--co-scale"), "1");
  } finally {
    h.close();
  }
});

test("R325 W3 T13：选人叠加设置开关默认关闭，支持单独显隐 roster / panel 与 hide 隐藏", () => {
  const h = createOverlayHarness();
  try {
    // 1. settings 缺失或为空对象时默认关闭（不渲染）
    h.push(sampleChampSelectOverlayPayload({ settings: undefined }));
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");

    h.push(sampleChampSelectOverlayPayload({ settings: {} }));
    assert.equal(h.stage.hidden, true);

    // 2. 仅开 roster
    h.push(sampleChampSelectOverlayPayload({ settings: { roster: true, panel: false } }));
    assert.equal(h.stage.hidden, false);
    assert.equal(h.stage.querySelectorAll("[data-overlay-team]").length, 5);
    assert.equal(h.stage.querySelector("[data-overlay-panel]"), null);

    // 3. 仅开 panel
    h.push(sampleChampSelectOverlayPayload({ settings: { roster: false, panel: true } }));
    assert.equal(h.stage.hidden, false);
    assert.equal(h.stage.querySelectorAll("[data-overlay-team]").length, 0);
    assert.ok(h.stage.querySelector("[data-overlay-panel]"));

    // 4. foreground:false 或 hide 立即隐藏并清空
    h.push(sampleChampSelectOverlayPayload({ foreground: false }));
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");

    h.push(sampleChampSelectOverlayPayload());
    assert.equal(h.stage.hidden, false);
    h.push({ type: "hide", target: "champ-select", destroy: true });
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");
  } finally {
    h.close();
  }
});

test("R325 W3 T13：D10 team=null 降级隐藏、subset 卡片模式不乱贴顶槽、XSS 转义与非法 URL 拦截", () => {
  const h = createOverlayHarness();
  try {
    h.push(sampleChampSelectOverlayPayload({
      benchEnabled: false,
      candidateSource: "subset",
      selfChampionName: "<img onerror=1>卡莎",
      selfChampionIcon: "javascript:alert(1)",
      insight: {
        patch: "16.23",
        team: null,
        bestSwap: {
          championId: 45,
          name: "<b>小法</b>",
          iconUrl: "https://evil.example/x.png",
          tier: "OP",
          winRate: 0.554,
          deltaWinRate: 0.067,
        },
      },
      styles: [],
      itemSetWritten: false,
      autoWriteEnabled: true,
    }));

    // subset 模式下客户端顶槽无备选席，不应渲染顶部 bchip，但右侧显示「可选英雄更强」
    assert.equal(h.stage.querySelectorAll("[data-overlay-bench]").length, 0);
    assert.equal(h.stage.querySelector("[data-overlay-team-strength]"), null, "team=null 时团队强度整块隐藏");
    assert.match(h.stage.querySelector("[data-overlay-swap]").textContent, /可选英雄更强/);
    assert.ok(h.stage.querySelector("[data-overlay-auto-write]"));

    // XSS 转义与外链/javascript: URL 过滤
    assert.equal(h.stage.querySelector(".mayhem-co-me-name img"), null);
    assert.equal(h.stage.querySelector(".mayhem-co-me-name").textContent, "<img onerror=1>卡莎");
    assert.equal(h.stage.querySelector(".mayhem-co-swap-name b"), null);
    assert.equal(h.stage.querySelector(".mayhem-co-swap-name").textContent, "<b>小法</b>");
    assert.doesNotMatch(h.stage.innerHTML, /javascript:|https:\/\/evil\.example/i);
  } finally {
    h.close();
  }
});

test("R325 W3 T13-4：innerWidth<=0 回退路径将物理像素 clientRect 按 devicePixelRatio 折算为 DIP 缩放", () => {
  // 150% DPI 下 1600x900 客户端对应物理像素 2400x1350，回退缩放系数应为 1（不可误算成 1.5）
  const h = createOverlayHarness({ width: 0, height: 0, devicePixelRatio: 1.5 });
  try {
    h.push(sampleChampSelectOverlayPayload({
      clientRect: { x: 240, y: 135, w: 2400, h: 1350 },
    }));
    assert.equal(h.stage.style.getPropertyValue("--co-scale"), "1");

    // 150% DPI 下 1280x720 客户端对应物理像素 1920x1080，回退缩放系数应为 0.8
    h.push(sampleChampSelectOverlayPayload({
      clientRect: { x: 0, y: 0, w: 1920, h: 1080 },
    }));
    assert.equal(h.stage.style.getPropertyValue("--co-scale"), "0.8");

    // clientRect 缺失时回退基准尺寸 1600x900（缩放系数 1，不应再被 DPR 除小）
    h.push(sampleChampSelectOverlayPayload({
      clientRect: null,
    }));
    assert.equal(h.stage.style.getPropertyValue("--co-scale"), "1");
  } finally {
    h.close();
  }
});

// ---------- R326 T22：装备图标解析/兜底、出门装与鞋子、候选胜率差、排名分母、骨架首帧 ----------

function r326StylePayload(itemIcons, overrides = {}) {
  return {
    kind: "topWinRate",
    name: "狂妄流",
    winRate: 0.588,
    games: 423000,
    augments: [{ id: 1001, name: "小蜜蜂", iconPath: "/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png", core: true }],
    coreItems: [126697, 6676, 3031],
    starterItems: [1055],
    boots: [3006],
    itemIcons,
    ...overrides,
  };
}

const R326_HUBRIS_LCU = "/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6697_Hubris.png";
const R326_HUBRIS_ARAMKIT = "/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F126697-03089e4db5e1.webp";

function r326ItemNode(h, id) {
  return h.stage.querySelector(`[data-overlay-style-kind] [data-item-id="${id}"]`);
}

test("R326 T22：装备图标按后端精确候选加载，六位模式专用 ID 不再硬拼默认路径", () => {
  const h = createOverlayHarness();
  try {
    h.push(sampleChampSelectOverlayPayload({
      styles: [r326StylePayload([
        { id: 126697, name: "狂妄", sources: [R326_HUBRIS_LCU, R326_HUBRIS_ARAMKIT] },
        { id: 6676, name: "收集者", sources: ["/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6676_Marksman_T3_TheCollector.png"] },
        { id: 3031, name: "无尽之刃", sources: ["/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F3031-1dd45a28b705.webp"] },
        { id: 1055, name: "多兰之刃", sources: ["/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F1055-x.webp"] },
        { id: 3006, name: "狂战士胫甲", sources: ["/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F3006-d954ceac7771.webp"] },
      ])],
    }));
    const hubris = r326ItemNode(h, 126697).querySelector("img");
    assert.equal(hubris.getAttribute("src"), R326_HUBRIS_LCU, "首选候选应是 LCU 目录里的真实路径");
    assert.doesNotMatch(h.stage.innerHTML, /v1%2Fitems%2F126697\.png/, "六位 ID 不得出现默认拼法");
    assert.equal(hubris.getAttribute("alt"), "", "破图不得露出 alt 文字");
    assert.equal(r326ItemNode(h, 126697).getAttribute("title"), "狂妄");
    assert.ok(h.stage.querySelector("[data-overlay-starter] [data-item-id=\"1055\"] img"), "应显示出门装");
    assert.ok(h.stage.querySelector("[data-overlay-boots] [data-item-id=\"3006\"] img"), "应显示鞋子");
  } finally {
    h.close();
  }
});

test("R326 T22：图标三种错误路径——首选失败回退下一候选、全部失败隐藏图片、后端无候选直接占位", () => {
  const h = createOverlayHarness();
  try {
    const payload = sampleChampSelectOverlayPayload({
      styles: [r326StylePayload([
        { id: 126697, name: "狂妄", sources: [R326_HUBRIS_LCU, R326_HUBRIS_ARAMKIT] },
        { id: 6676, name: "收集者", sources: ["/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F6676-a.webp"] },
        { id: 3031, name: "无尽之刃", sources: [] },
      ], { starterItems: [], boots: [] })],
    });
    h.push(payload);

    // 路径一：LCU 返回 400 → 回退同版 ARAMKit 资源。
    const hubrisImg = r326ItemNode(h, 126697).querySelector("img");
    hubrisImg.dispatchEvent(new h.w.Event("error"));
    assert.equal(hubrisImg.getAttribute("src"), R326_HUBRIS_ARAMKIT);
    assert.equal(r326ItemNode(h, 126697).classList.contains("is-missing"), false);

    // 路径二：全部候选失败 → 隐藏图片并保留等宽占位，不出现破图。
    hubrisImg.dispatchEvent(new h.w.Event("error"));
    assert.equal(hubrisImg.hidden, true);
    assert.equal(hubrisImg.hasAttribute("src"), false);
    assert.equal(r326ItemNode(h, 126697).classList.contains("is-missing"), true);

    const collectorImg = r326ItemNode(h, 6676).querySelector("img");
    collectorImg.dispatchEvent(new h.w.Event("error"));
    assert.equal(collectorImg.hidden, true, "单候选失败后同样隐藏");

    // 路径三：后端明确无候选 → 直接渲染占位，不请求任何图片。
    const edge = r326ItemNode(h, 3031);
    assert.equal(edge.classList.contains("is-missing"), true);
    assert.equal(edge.querySelector("img"), null);

    // 已失败的地址在下一次重绘时被跳过，不再重复请求。
    h.push({ ...payload, selfChampionName: "虚空之女" });
    const rerendered = r326ItemNode(h, 126697);
    assert.equal(rerendered.classList.contains("is-missing"), true, "两个候选都已确认失败，重绘后直接占位");
    assert.equal(rerendered.querySelector("img"), null);
    assert.equal(h.fetchCalls.length, 0);
  } finally {
    h.close();
  }
});

test("R326 T22：所有缺少目录条目的装备直接占位", () => {
  const h = createOverlayHarness();
  try {
    h.push(sampleChampSelectOverlayPayload({ styles: [r326StylePayload(undefined, { starterItems: [], boots: [] })] }));
    for (const id of [3031, 6676, 126697]) {
      const item = r326ItemNode(h, id);
      assert.equal(item.classList.contains("is-missing"), true);
      assert.equal(item.querySelector("img"), null);
    }
  } finally {
    h.close();
  }
});

test("R326 T22：3270 卡片选人仅有一名队员时仍在面板显示候选胜率差", () => {
  const h = createOverlayHarness();
  try {
    const base = sampleChampSelectOverlayPayload({
      benchEnabled: false,
      candidateSource: "subset",
      team: [{ championId: 904, isSelf: true, winRate: 0.508, rank: 38 }],
      selfChampionId: 904,
      bench: [
        { championId: 32, name: "殇之木乃伊", deltaWinRate: -0.021 },
        { championId: 45, name: "邪恶小法师", deltaWinRate: 0.030 },
        { championId: 81, name: "探险家" },
      ],
      insight: { team: null, rankTotal: 173 },
    });
    h.push(base);
    assert.equal(h.stage.querySelector("[data-overlay-bench]"), null);
    assert.equal(h.stage.querySelector("[data-overlay-swap]"), null);
    assert.match(h.stage.querySelector("[data-overlay-candidate-delta='32']").textContent, /殇之木乃伊-2\.1%/);
    assert.match(h.stage.querySelector("[data-overlay-candidate-delta='45']").textContent, /邪恶小法师\+3\.0%/);
    assert.equal(h.stage.querySelector("[data-overlay-candidate-delta='81']"), null);

    h.push({ ...base, settings: { roster: false, panel: true }, benchEnabled: true, candidateSource: "bench" });
    assert.equal(h.stage.querySelectorAll("[data-overlay-candidate-delta]").length, 2);

    h.push({ ...base, selfChampionId: 0, team: [] });
    assert.equal(h.stage.querySelector("[data-overlay-candidate-delta]"), null);
  } finally {
    h.close();
  }
});

test("R326 T22：候选胜率差、排名分母与骨架首帧", () => {
  const h = createOverlayHarness();
  try {
    const base = sampleChampSelectOverlayPayload();
    h.push({
      ...base,
      bench: [
        { championId: 45, name: "邪恶小法师", tier: "OP", winRate: 0.554, rank: 1, betterThanSelf: true, deltaWinRate: 0.067 },
        { championId: 81, name: "探险家", tier: "C", winRate: 0.472, rank: 140, betterThanSelf: false, deltaWinRate: -0.015 },
        { championId: 103, name: "九尾妖狐", tier: "A", winRate: 0.516, betterThanSelf: false },
      ],
      insight: { ...base.insight, rankTotal: 173 },
    });
    const deltas = [...h.stage.querySelectorAll("[data-overlay-candidate-delta] .mayhem-co-delta")];
    assert.deepEqual(deltas.map((n) => n.textContent), ["+6.7%", "-1.5%"], "只有给出差值的候选才显示，且保留符号");
    assert.equal(deltas[0].classList.contains("is-up"), true);
    assert.equal(deltas[1].classList.contains("is-down"), true);

    const teamChips = [...h.stage.querySelectorAll("[data-overlay-team]")];
    assert.match(teamChips[2].textContent, /#103\/173/, "队友芯片显示名次/总数");
    assert.match(h.stage.querySelector("[data-overlay-current]").textContent, /第 103 \/ 共 173/, "当前英雄显示「第 N / 共 M」");

    // 没有排名分母时保持原样，不显示错误数值。
    h.push(base);
    assert.match(h.stage.querySelector("[data-overlay-current]").textContent, /排名 #103/);
    assert.doesNotMatch(h.stage.textContent, /\/173/);

    // 骨架首帧：几何已到、数据未到 → 占位块；数据到位后占位消失。
    h.push({ ...base, loading: true, insight: undefined, styles: [], itemSetWritten: false, autoWriteEnabled: false, bench: base.bench.map(({ tier, winRate, rank, betterThanSelf, ...rest }) => rest), team: base.team.map(({ tier, winRate, rank, ...rest }) => rest) });
    assert.ok(h.stage.querySelector("[data-overlay-skeleton=\"team\"]"), "五人齐备且洞察未到时占位团队强度");
    assert.ok(h.stage.querySelector("[data-overlay-skeleton=\"styles\"]"), "已选英雄且流派未到时占位流派");
    assert.ok(h.stage.querySelector("[data-overlay-skeleton=\"rate\"]"), "胜率未到时用占位点而不是「—」");
    assert.doesNotMatch(h.stage.textContent, /…|加载|正在/, "骨架不加说明文字");
    h.push(base);
    assert.equal(h.stage.querySelector("[data-overlay-skeleton]"), null);
  } finally {
    h.close();
  }
});

test("R326 T22：failed_icon_urls 归属实例内部，实例间隔离且 dispose() 清空并阻止滞后写入", () => {
  const h = createOverlayHarness();
  try {
    const api = h.w.deepLegendsMayhemChampOverlay;
    const instA = api.create(h.w);
    const instB = api.create(h.w);
    const payload = sampleChampSelectOverlayPayload({
      styles: [r326StylePayload([
        { id: 126697, name: "狂妄", sources: [R326_HUBRIS_LCU, R326_HUBRIS_ARAMKIT] },
      ], { coreItems: [126697], starterItems: [], boots: [] })],
    });

    // 实例 A 触发首选图标失败，重绘后实例 A 跳过已失败 URL。
    instA.render(payload);
    const imgA = r326ItemNode(h, 126697).querySelector("img");
    assert.equal(imgA.getAttribute("src"), R326_HUBRIS_LCU);
    imgA.dispatchEvent(new h.w.Event("error"));
    assert.equal(imgA.getAttribute("src"), R326_HUBRIS_ARAMKIT);

    instA.render(payload);
    assert.equal(r326ItemNode(h, 126697).querySelector("img").getAttribute("src"), R326_HUBRIS_ARAMKIT, "实例 A 重绘应跳过本实例已失败 URL");

    // 实例 B 不受实例 A 失败集合污染，仍优先尝试 R326_HUBRIS_LCU。
    instB.render(payload);
    assert.equal(r326ItemNode(h, 126697).querySelector("img").getAttribute("src"), R326_HUBRIS_LCU, "实例 B 必须拥有独立 failed_icon_urls");

    // dispose() 清空实例内 failed_icon_urls 并清空舞台，滞后 error 事件不再生效。
    instA.dispose();
    assert.equal(h.stage.hidden, true);
    assert.equal(h.stage.innerHTML, "");
    assert.doesNotThrow(() => imgA.dispatchEvent(new h.w.Event("error")));
    instB.dispose();

    // 结构护栏：failed_icon_urls 位于 create_instance 内部，且 dispose() 显式调用 clear()。
    const factoryIdx = overlayJS.indexOf("function create_instance(root)");
    const setIdx = overlayJS.indexOf("const failed_icon_urls = new Set()");
    assert.ok(factoryIdx > 0 && setIdx > factoryIdx, "failed_icon_urls 必须定义在 create_instance 内部而非模块全局");
    assert.match(overlayJS, /function dispose\(\)\s*\{[\s\S]*?failed_icon_urls\.clear\(\);/, "dispose() 必须清空 failed_icon_urls");
  } finally {
    h.close();
  }
});

test("R328 T39 N7：选人左侧英雄胜率面板位于英雄名称与玩家名下方独立一行，多人数/长名称/多缩放均不遮挡", () => {
  // 1. 样式定位契约：改为顶边锚定于名称下方独立一行（无 translateY(-50%)），紧凑高度留在本槽底线之内，保留原视觉风格。
  const tchipBlockMatch = overlayCSS.match(/\.mayhem-co-tchip\s*\{([^}]*)\}/);
  assert.ok(tchipBlockMatch, "缺少 .mayhem-co-tchip 样式规则");
  const tchipBlock = tchipBlockMatch[1];
  assert.doesNotMatch(tchipBlock, /translateY\(-50%\)/, ".mayhem-co-tchip 不得再使用 translateY(-50%) 居中压在名称行上");
  const heightMatch = tchipBlock.match(/height\s*:\s*(\d+(?:\.\d+)?)px/);
  assert.ok(heightMatch, ".mayhem-co-tchip 必须声明明确高度");
  const chipHeight = Number(heightMatch[1]);
  assert.ok(chipHeight >= 20 && chipHeight <= 26, `独立一行芯片高度应在 20..26px 内，实际为 ${chipHeight}px`);
  assert.match(tchipBlock, /linear-gradient\(/, "保持现有渐变背景风格");
  assert.match(overlayCSS, /\.mayhem-co-tchip\.is-self\s*\{[^}]*border-color:/, "保持自己高亮边框风格");

  // 2. 1 人、3 人、5 人不同槽数与不同名称长度下，均在英雄/玩家名底线下方且不越出本槽底部分隔线。
  const SLOT_CENTER_BASE_Y = 368.5;
  const SLOT_STEP_Y = 100;
  const AVATAR_RIGHT_X = 144;
  const NAME_BOTTOM_OFFSET_Y = 18.5;
  const SLOT_BOTTOM_OFFSET_Y = 50;

  for (const count of [1, 3, 5]) {
    const h = createOverlayHarness({ width: 1600, height: 900 });
    try {
      const team = Array.from({ length: count }, (_, idx) => ({
        cellId: idx,
        championId: 100 + idx,
        name: idx === 0 ? "灰烬驱魔人超长英雄名称占位测试" : "烬",
        isSelf: idx === Math.floor(count / 2),
        tier: idx === 0 ? "C" : "A",
        winRate: 0.459 + idx * 0.01,
        rank: 153 - idx * 10,
      }));
      h.push(sampleChampSelectOverlayPayload({
        team,
        selfChampionId: team[Math.floor(count / 2)].championId,
        insight: { ...sampleChampSelectOverlayPayload().insight, rankTotal: 173 },
      }));
      const chips = [...h.stage.querySelectorAll(".mayhem-co-tchip[data-overlay-team]")];
      assert.equal(chips.length, count);
      let prevBottom = -Infinity;
      for (let i = 0; i < count; i += 1) {
        const chip = chips[i];
        const left = Number.parseFloat(chip.style.left);
        const top = Number.parseFloat(chip.style.top);
        const slotCenterY = SLOT_CENTER_BASE_Y + (i - (count - 1) / 2) * SLOT_STEP_Y;
        const nameBottomY = slotCenterY + NAME_BOTTOM_OFFSET_Y;
        const slotBottomY = slotCenterY + SLOT_BOTTOM_OFFSET_Y;

        assert.equal(chip.dataset.posX, left.toFixed(2));
        assert.equal(chip.dataset.posY, top.toFixed(2));
        assert.ok(left >= AVATAR_RIGHT_X + 10 && left <= 170, `count=${count} slot=${i}: 应与头像右侧文字左缘对齐，实际 left=${left}`);
        assert.ok(top >= nameBottomY + 2, `count=${count} slot=${i}: 芯片顶边 ${top} 必须位于玩家名底线 ${nameBottomY} 下方`);
        assert.ok(top + chipHeight <= slotBottomY - 2, `count=${count} slot=${i}: 芯片底边 ${top + chipHeight} 不得越过槽位底线 ${slotBottomY}`);
        assert.ok(top > prevBottom + 40, `count=${count} slot=${i}: 相邻槽芯片不得重叠`);
        prevBottom = top + chipHeight;
      }
      assert.match(chips[0].textContent, /45\.9%.*#153\/173/);
    } finally {
      h.close();
    }
  }

  // 3. 不同客户端尺寸与 DPI 缩放下，舞台整体等比缩放，芯片锚点保持相对槽位不变，且右侧面板/顶槽不受影响。
  for (const [width, height, dpr, expectedScale] of [
    [1280, 720, 1, "0.8"],
    [1600, 900, 1, "1"],
    [1920, 1080, 1, "1.2"],
    [0, 0, 1.5, "0.8"],
  ]) {
    const h = createOverlayHarness({ width, height, devicePixelRatio: dpr });
    try {
      h.push(sampleChampSelectOverlayPayload({
        clientRect: width === 0 ? { x: 0, y: 0, w: 1920, h: 1080 } : { x: 0, y: 0, w: width, h: height },
      }));
      assert.equal(h.stage.style.getPropertyValue("--co-scale"), expectedScale);
      const firstChip = h.stage.querySelector(".mayhem-co-tchip[data-overlay-team]");
      assert.equal(firstChip.style.left, "159px");
      assert.equal(firstChip.style.top, "190.5px");
      assert.ok(h.stage.querySelector("[data-overlay-panel]"), "右侧面板应正常保留");
      assert.equal(h.stage.querySelectorAll("[data-overlay-bench]").length, 3, "顶部备选席应正常保留");
    } finally {
      h.close();
    }
  }
});
