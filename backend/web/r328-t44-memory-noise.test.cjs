"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const webDir = __dirname;
const readWeb = (name) => fs.readFileSync(path.join(webDir, name), "utf8");

test("R328 T44 auto-config uses lazy images, unmounts hidden DOM on leave, and skips offscreen renders", async () => {
  const dom = new JSDOM(
    '<section id="suite-panel"><div id="suite-config-panel"><div id="suite-config-root"></div></div></section>',
    { url: "http://127.0.0.1", runScripts: "outside-only", pretendToBeVisual: true },
  );
  const w = dom.window;
  try {
    const champions = Array.from({ length: 170 }, (_, idx) => ({
      id: idx + 1,
      key: `Champ${idx + 1}`,
      nameZh: `英雄${idx + 1}`,
      titleZh: `称号${idx + 1}`,
      imageSource: "lcu",
      imagePath: `/lol-game-data/assets/v1/champion-icons/${idx + 1}.png`,
    }));
    const catalog = structuredClone(require("../testdata/r298-review-catalog.json").catalog);
    const fetches = [];
    w.fetch = async (url) => {
      fetches.push(String(url));
      const payload =
        url === "/api/auto-config/settings"
          ? { enabled: true, runes: true, spells: true, items: true, champions: {} }
          : url === "/api/auto-config/catalog"
            ? catalog
            : url === "/api/champions/catalog"
              ? { champions }
              : url === "/api/gameplay/masteries"
                ? { available: true, items: [] }
                : url === "/api/settings/summoner-keys"
                  ? { keys: ["D", "F"] }
                  : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {} };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};

    w.eval(readWeb("auto-config.js"));
    await w.deepLegendsAutoConfig.load(false);

    const root = w.document.getElementById("suite-config-root");
    const activeNodes = root.querySelectorAll("*").length;
    const activeImgs = [...root.querySelectorAll("img")];
    assert.ok(activeNodes > 1000, `expected >1000 active nodes, got ${activeNodes}`);
    assert.ok(activeImgs.length >= 170, `expected >=170 images, got ${activeImgs.length}`);
    for (const img of activeImgs) {
      assert.equal(img.getAttribute("loading"), "lazy", "all auto-config images must use loading=lazy");
    }

    // 切离 suite：卸载离屏 DOM，释放全部节点和图片引用。
    const panel = w.document.getElementById("suite-panel");
    panel.hidden = true;
    w.dispatchEvent(new w.CustomEvent("deep-legends:section", { detail: { name: "settings" } }));
    assert.equal(root.querySelectorAll("*").length, 0);
    assert.equal(root.querySelectorAll("img").length, 0);

    // 隐藏态收到 gameflow 变更不应触发 catalog 请求或向隐藏 DOM 注入节点。
    const fetchCountBeforeHiddenEvent = fetches.length;
    w.dispatchEvent(new w.CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect" } }));
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(fetches.length, fetchCountBeforeHiddenEvent);
    assert.equal(root.querySelectorAll("*").length, 0);

    // 切回 suite 后从缓存态立即恢复 DOM。
    panel.hidden = false;
    await w.deepLegendsAutoConfig.load(false);
    assert.ok(root.querySelectorAll("*").length > 1000);
  } finally {
    w.close();
  }
});

test("R328 T44 suite unmounts inactive subpanels, avoids background facade fetch on connect, and skips hidden gameflow renders", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    const requests = [];
    let autoConfigUnmounted = 0;
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = {
      load: async () => {},
      flushDraft() {},
      unmount() {
        autoConfigUnmounted += 1;
      },
    };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      requests.push(String(url));
      const payload =
        url.startsWith("/api/watch/rules")
          ? { masterEnabled: true, customPaused: false, rules: {} }
          : url.startsWith("/api/rig/status")
            ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
            : url.startsWith("/api/facade/state")
              ? {
                  connected: true,
                  summoner: { gameName: "Tester", tagLine: "001", summonerLevel: 100 },
                  profile: { backgroundSkinId: 37001 },
                  chat: { availability: "chat", statusMessage: "", lol: {} },
                  skins: Array.from({ length: 20 }, (_, i) => ({
                    id: 37000 + i,
                    championId: 37,
                    championName: "娑娜",
                    name: `皮肤${i}`,
                    owned: true,
                    tilePath: `/tiles/3700${i}.jpg`,
                  })),
                }
              : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    w.eval(
      readWeb("suite.js").replace(
        "  setupTabs();",
        "  window.__suiteT44={state,roots,activateTab,handleLazySection};setupTabs();",
      ),
    );
    const { roots, activateTab, handleLazySection } = w.__suiteT44;

    // 客户端刚连接但用户停留在 overview 时，不得后台请求 /api/facade/state。
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(requests.some((u) => u.startsWith("/api/facade/state")), false, "must not fetch facade while suite is inactive");
    assert.equal(roots.facade.querySelectorAll("*").length, 0);

    // 进入 suite 后挂载 watch 与 facade，离开 suite 时统一卸载所有子面板 DOM 并触发 auto-config unmount。
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.ok(roots.watch.querySelectorAll("*").length > 20);

    activateTab("facade");
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.ok(roots.facade.querySelectorAll("*").length > 20);

    // 离开 suite 切到 settings：全部子面板 DOM 卸载并触发 auto-config unmount。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(roots.facade.querySelectorAll("*").length, 0);
    assert.equal(roots.watch.querySelectorAll("*").length, 0);
    assert.equal(roots.rig.querySelectorAll("*").length, 0);
    assert.ok(autoConfigUnmounted >= 1);

    // 隐藏态收到 gameflow 变更不得重绘隐藏的 watch DOM。
    w.dispatchEvent(new w.CustomEvent("deep-legends:gameflow", { detail: { phase: "InProgress", changed: true } }));
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(roots.watch.querySelectorAll("*").length, 0);
  } finally {
    w.close();
  }
});

test("R328 T44 favorites-facade unmounts icon grid when leaving favorites section", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.requestAnimationFrame = (fn) => {
      fn();
      return 0;
    };
    w.fetch = async () => ({
      ok: true,
      json: async () => ({
        icons: Array.from({ length: 30 }, (_, i) => ({
          id: i + 1,
          title: `头像 ${i + 1}`,
          year: 2026,
          owned: true,
          sets: [],
        })),
      }),
    });
    const favoritesPanel = w.document.getElementById("favorites-panel");
    const panel = w.document.getElementById("favorites-facade-panel");
    favoritesPanel.hidden = false;
    panel.hidden = false;
    w.eval(readWeb("favorites-facade.js"));
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, lastSync: "1" } }));
    await new Promise((resolve) => setTimeout(resolve, 20));

    const grid = w.document.getElementById("facade-grid");
    assert.equal(grid.querySelectorAll(".skin-card").length, 30, "icons grid should render 30 cards while active");

    favoritesPanel.hidden = true;
    panel.hidden = true;
    w.dispatchEvent(new w.CustomEvent("deep-legends:section", { detail: { name: "settings" } }));
    assert.equal(grid.children.length, 0, "icons grid must unmount after leaving favorites");

    // 切回后复用内存缓存立即重建。
    favoritesPanel.hidden = false;
    panel.hidden = false;
    w.deepLegendsFavoritesFacade.activate();
    assert.equal(grid.querySelectorAll(".skin-card").length, 30, "icons grid should remount 30 cards from cached state");
  } finally {
    w.close();
  }
});
