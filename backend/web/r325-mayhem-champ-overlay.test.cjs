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

    // 友方 5 人坐标、排名与自己高亮
    const teamChips = [...h.stage.querySelectorAll("[data-overlay-team]")];
    assert.equal(teamChips.length, 5);
    assert.equal(teamChips[0].style.left, "290px");
    assert.equal(teamChips[0].style.top, "168.5px");
    assert.equal(teamChips[2].dataset.overlaySelf, "true");
    assert.equal(teamChips[2].classList.contains("is-self"), true);
    assert.equal(teamChips[2].style.top, "368.5px");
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
