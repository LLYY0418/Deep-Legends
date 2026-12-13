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

test("R328 T44 rework: suite facade remounts with children>0 after unmount + stale/unchanged reload", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    const facadePayload = {
      connected: true,
      summoner: { gameName: "Tester", tagLine: "001", summonerLevel: 100 },
      profile: { backgroundSkinId: 37001 },
      chat: { availability: "chat", statusMessage: "", lol: {} },
      skins: Array.from({ length: 12 }, (_, i) => ({
        id: 37000 + i,
        championId: 37,
        championName: "娑娜",
        name: `皮肤${i}`,
        owned: true,
        tilePath: `/tiles/3700${i}.jpg`,
      })),
    };
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = { load: async () => {}, flushDraft() {}, unmount() {} };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      const payload =
        url.startsWith("/api/watch/rules")
          ? { masterEnabled: true, customPaused: false, rules: {} }
          : url.startsWith("/api/rig/status")
            ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
            : url.startsWith("/api/facade/state")
              ? structuredClone(facadePayload)
              : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    w.eval(
      readWeb("suite.js").replace(
        "  setupTabs();",
        "  window.__suiteRework={state,roots,activateTab,handleLazySection,loadFacade};setupTabs();",
      ),
    );
    const { state, roots, activateTab, handleLazySection, loadFacade } = w.__suiteRework;

    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    handleLazySection({ detail: { name: "suite", navigation: { section: "suite", tab: "facade" } } });
    activateTab("facade");
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.ok(roots.facade.children.length > 0, "initial facade mount should render children");

    // 场景 1：离开 suite 卸载 DOM 后，超过 30 秒再切回且服务端数据未变，容器不得白屏。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(roots.facade.children.length, 0);
    state.facadeLoadedAt = Date.now() - 60000;
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.ok(roots.facade.children.length > 0, "facade must remount after >30s stale unchanged poll");
    assert.ok(roots.facade.querySelector(".facade-controls"), "facade controls must be present after remount");

    // 场景 2：离开 suite 期间收到 facade-changed 清零 facadeLoadedAt，再切回且数据未变，容器仍必须重绘。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(roots.facade.children.length, 0);
    w.dispatchEvent(new w.CustomEvent("deep-legends:facade-changed"));
    assert.equal(state.facadeLoadedAt, 0);
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.ok(roots.facade.children.length > 0, "facade must remount after facade-changed + unchanged poll");

    // 场景 3：即使在请求返回走到 unchanged 分支时容器恰为空，也必须补绘恢复 children > 0。
    roots.facade.replaceChildren();
    roots.facade._facadeMarkup = "";
    state.facadeLoadedAt = 0;
    const pending = loadFacade(true, true, "poll");
    roots.facade.replaceChildren();
    roots.facade._facadeMarkup = "";
    await pending;
    assert.ok(roots.facade.children.length > 0, "unchanged branch must redraw when facade root is empty");
  } finally {
    w.close();
  }
});

test("R328 T44 rework: inactive suite blocks background watch events, render* calls, and errorCard writes", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    let failRequests = false;
    let rafCalls = 0;
    let cancelRafCalls = 0;
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = { load: async () => {}, flushDraft() {}, unmount() {} };
    w.requestAnimationFrame = () => {
      rafCalls += 1;
      return rafCalls;
    };
    w.cancelAnimationFrame = () => {
      cancelRafCalls += 1;
    };
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      if (failRequests) {
        return { ok: false, status: 500, text: async () => JSON.stringify({ message: "simulated error" }) };
      }
      const payload =
        url.startsWith("/api/watch/rules")
          ? { masterEnabled: true, customPaused: false, rules: {}, champSelect: { enabled: true, groups: { ranked: { ban: {}, pick: {}, bench: {} } } } }
          : url.startsWith("/api/rig/status")
            ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
            : url.startsWith("/api/facade/state")
              ? { connected: true, summoner: { gameName: "Tester", tagLine: "001" }, profile: {}, chat: { lol: {} }, skins: [] }
              : url.startsWith("/api/claim/scan")
                ? { items: [], sources: {} }
                : url.startsWith("/api/champselect/groups")
                  ? [{ groupId: "ranked", name: "排位", hasBan: true, banLimit: 5, pickLimit: 5, positions: ["middle"] }]
                  : url.startsWith("/api/champions/catalog")
                    ? { champions: [] }
                    : url.startsWith("/api/champselect/state")
                      ? { active: false }
                      : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    w.eval(
      readWeb("suite.js").replace(
        "  setupTabs();",
        "  window.__suiteGuard={state,roots,handleLazySection,renderWatch,renderRig,renderFacade,renderClaims,renderChampSelect,loadWatch,loadRig,loadFacade,loadClaims,loadChampSelect};setupTabs();",
      ),
    );
    const h = w.__suiteGuard;

    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    h.handleLazySection({ detail: { name: "suite" } });
    await Promise.all([h.loadWatch(true), h.loadRig(true), h.loadFacade(true, false, "manual"), h.loadClaims(true), h.loadChampSelect(true)]);
    assert.ok(h.roots.watch.children.length > 0);

    // 离开工具页，全部子容器卸载并取消倒计时动画帧。
    h.handleLazySection({ detail: { name: "settings" } });
    for (const key of ["watch", "rig", "facade", "sweep", "champselect"]) {
      assert.equal(h.roots[key].children.length, 0, `${key} should be empty after leaving suite`);
    }
    assert.ok(cancelRafCalls >= 1, "leaving suite must cancel countdown rAF");

    // 离屏收到各类 deep-legends:watch 后台事件不得重建 roots.watch 或重启 rAF。
    const rafBeforeWatch = rafCalls;
    w.dispatchEvent(new w.CustomEvent("deep-legends:watch", { detail: { event: "watch:armed:accept:3000" } }));
    w.dispatchEvent(new w.CustomEvent("deep-legends:watch", { detail: { event: "watch:fired:accept" } }));
    w.dispatchEvent(new w.CustomEvent("deep-legends:watch", { detail: { event: "watch:priority:honoring" } }));
    w.dispatchEvent(new w.CustomEvent("deep-legends:watch", { detail: { event: "watch:session:paused_custom" } }));
    assert.equal(h.roots.watch.children.length, 0, "background watch events must not remount roots.watch");
    assert.equal(rafCalls, rafBeforeWatch, "background watch events must not start countdown rAF while inactive");
    assert.equal(h.state.watchFired, 1, "watch state counters should still update while inactive");

    // 离屏直接调用各 render* 均不得写入离屏 DOM。
    h.renderWatch();
    h.renderRig();
    h.renderFacade();
    h.renderClaims();
    h.renderChampSelect();
    for (const key of ["watch", "rig", "facade", "sweep", "champselect"]) {
      assert.equal(h.roots[key].children.length, 0, `render for ${key} must be guarded when inactive`);
    }

    // 离屏期间请求失败走 errorCard 路径不得向已卸载容器写回错误卡片。
    failRequests = true;
    h.state.facade = null;
    await Promise.all([
      h.loadWatch(true),
      h.loadRig(true),
      h.loadFacade(true, false, "manual"),
      h.loadClaims(true),
      h.loadChampSelect(true),
    ]);
    for (const key of ["watch", "rig", "facade", "sweep", "champselect"]) {
      assert.equal(h.roots[key].children.length, 0, `errorCard for ${key} must not mount while inactive`);
    }
  } finally {
    w.close();
  }
});

test("R328 T44 rework: favorites-facade syncs pending search input into query before deactivate clears debounce timer", async () => {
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
        icons: [
          { id: 1, title: "星之守护者", year: 2026, owned: true, sets: [] },
          { id: 2, title: "源计划", year: 2026, owned: true, sets: [] },
          { id: 3, title: "暗星", year: 2026, owned: true, sets: [] },
        ],
      }),
    });
    const favoritesPanel = w.document.getElementById("favorites-panel");
    const panel = w.document.getElementById("favorites-facade-panel");
    favoritesPanel.hidden = false;
    panel.hidden = false;
    w.eval(readWeb("favorites-facade.js"));
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, lastSync: "1" } }));
    await new Promise((resolve) => setTimeout(resolve, 20));

    const search = w.document.getElementById("facade-search");
    const grid = w.document.getElementById("facade-grid");
    assert.equal(grid.querySelectorAll(".skin-card").length, 3);

    // 在 150ms 防抖触发前立刻离开收藏页。
    search.value = "源计划";
    search.dispatchEvent(new w.Event("input", { bubbles: true }));
    favoritesPanel.hidden = true;
    panel.hidden = true;
    w.dispatchEvent(new w.CustomEvent("deep-legends:section", { detail: { name: "settings" } }));
    assert.equal(grid.children.length, 0);

    // 切回后输入框和筛选结果必须同步为“源计划”（仅 1 张卡片）。
    favoritesPanel.hidden = false;
    panel.hidden = false;
    w.deepLegendsFavoritesFacade.activate();
    assert.equal(search.value, "源计划");
    assert.equal(grid.querySelectorAll(".skin-card").length, 1);
  } finally {
    w.close();
  }
});

test("R328 T44 rework2: leaving suite during pending facadeRefreshTimer or deferred refresh invalidates cache and refetches on return", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    let statusMessage = "old-status";
    let facadeFetches = 0;
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = { load: async () => {}, flushDraft() {}, unmount() {} };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      if (url.startsWith("/api/facade/state")) {
        facadeFetches += 1;
        const payload = {
          connected: true,
          challengesReady: true,
          summoner: { gameName: "Tester", tagLine: "001", summonerLevel: 100 },
          profile: { backgroundSkinId: 37001 },
          chat: { availability: "chat", statusMessage, lol: {} },
          skins: [{ id: 37001, championId: 37, championName: "娑娜", name: "皮肤1", owned: true, tilePath: "/tiles/37001.jpg" }],
        };
        return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
      }
      const payload = url.startsWith("/api/watch/rules")
        ? { masterEnabled: true, customPaused: false, rules: {} }
        : url.startsWith("/api/rig/status")
          ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
          : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    w.eval(
      readWeb("suite.js").replace(
        "  setupTabs();",
        "  window.__suiteRework2Refresh={state,roots,activateTab,handleLazySection,disposeSuite};setupTabs();",
      ),
    );
    const { state, roots, activateTab, handleLazySection, disposeSuite } = w.__suiteRework2Refresh;

    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    handleLazySection({ detail: { name: "suite", navigation: { section: "suite", tab: "facade" } } });
    activateTab("facade");
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 1);
    assert.equal(roots.facade.querySelector("[data-facade-status]")?.value, "old-status");

    // 场景 A：800ms 防抖窗内离开工具页，再在 30s 新鲜期内切回，必须重新拉取最新服务端状态。
    statusMessage = "updated-after-debounce-leave";
    w.dispatchEvent(new w.CustomEvent("deep-legends:facade-changed"));
    assert.ok(state.facadeRefreshTimer, "facade-changed must arm debounce timer while active on facade");
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(state.facadeRefreshTimer, 0);
    assert.equal(state.facadeLoadedAt, 0, "canceling pending facadeRefreshTimer must invalidate facadeLoadedAt");
    assert.equal(state.facadeRefreshDeferred, false);

    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 2, "returning after canceled facadeRefreshTimer must refetch");
    assert.equal(roots.facade.querySelector("[data-facade-status]")?.value, "updated-after-debounce-leave");

    // 场景 B：存在交互挂起态 facadeRefreshDeferred 时离开，再切回也必须清标记并重新拉取。
    statusMessage = "updated-after-deferred-leave";
    state.facadeRefreshDeferred = true;
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(state.facadeLoadedAt, 0, "leaving with facadeRefreshDeferred must invalidate facadeLoadedAt");
    assert.equal(state.facadeRefreshDeferred, false, "leaving must clear facadeRefreshDeferred");

    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 3, "returning after deferred refresh leave must refetch");
    assert.equal(roots.facade.querySelector("[data-facade-status]")?.value, "updated-after-deferred-leave");
    disposeSuite();
  } finally {
    w.close();
  }
});

test("R328 T44 rework2: leaving suite during pending facadeChallengeRetryTimer invalidates cache and resumes challenge retry on return", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    let challengesReady = false;
    let challenges = [];
    let facadeFetches = 0;
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = { load: async () => {}, flushDraft() {}, unmount() {} };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      if (url.startsWith("/api/facade/state")) {
        facadeFetches += 1;
        const payload = {
          connected: true,
          challengesReady,
          challenges,
          summoner: { gameName: "Tester", tagLine: "001", summonerLevel: 100 },
          profile: { backgroundSkinId: 37001 },
          chat: { availability: "chat", statusMessage: "", lol: {} },
          skins: [{ id: 37001, championId: 37, championName: "娑娜", name: "皮肤1", owned: true, tilePath: "/tiles/37001.jpg" }],
        };
        return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
      }
      const payload = url.startsWith("/api/watch/rules")
        ? { masterEnabled: true, customPaused: false, rules: {} }
        : url.startsWith("/api/rig/status")
          ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
          : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    w.eval(
      readWeb("suite.js").replace(
        "  setupTabs();",
        "  window.__suiteRework2Retry={state,roots,activateTab,handleLazySection,disposeSuite};setupTabs();",
      ),
    );
    const { state, roots, activateTab, handleLazySection, disposeSuite } = w.__suiteRework2Retry;

    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    handleLazySection({ detail: { name: "suite", navigation: { section: "suite", tab: "facade" } } });
    activateTab("facade");
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 1);
    assert.ok(state.facadeLoadedAt > 0);
    assert.ok(state.facadeChallengeRetryTimer, "challengesReady=false must schedule 3s challenge retry timer");

    // 在 3 秒挑战重试窗内离开工具页，定时器被取消且 facadeLoadedAt 必须归零。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(state.facadeChallengeRetryTimer, 0);
    assert.equal(state.facadeLoadedAt, 0, "canceling pending facadeChallengeRetryTimer must invalidate facadeLoadedAt");

    // 切回后服务端仍未就绪：必须重新拉取并重新排程挑战重试，不得永久中断。
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 2, "returning after canceled challenge retry timer must refetch");
    assert.ok(state.facadeChallengeRetryTimer, "challenge retry timer must be rescheduled when still not ready");

    // 再次在重试窗内离开，服务端随后就绪，再切回能拉到最新挑战勋章。
    challengesReady = true;
    challenges = [{ id: "101", name: "五杀勋章", iconPath: "/challenges/101.png" }];
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(state.facadeLoadedAt, 0);
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 3);
    assert.equal(state.facade.challengesReady, true);
    assert.equal(state.facadeChallengeRetryTimer, 0);
    assert.ok(roots.facade.innerHTML.includes("五杀勋章"));
    disposeSuite();
  } finally {
    w.close();
  }
});

test("R328 T44 rework2: fresh empty facade renders once and offscreen disconnect/reconnect remounts cleanly", async () => {
  const dom = new JSDOM(readWeb("default/index.html"), {
    url: "http://localhost",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  try {
    let facadeFetches = 0;
    let renderFacadeCalls = 0;
    w.deepLegendsRuntime = { escapeHTML: (v) => String(v ?? "") };
    w.deepLegendsSections = { register() {}, listen(type, cb) { w.addEventListener(type, cb); } };
    w.deepLegendsAutoConfig = { load: async () => {}, flushDraft() {}, unmount() {} };
    w.requestAnimationFrame = () => 0;
    w.cancelAnimationFrame = () => {};
    w.document.querySelector("#app-scroll").scrollTo = () => {};
    w.fetch = async (url) => {
      if (url.startsWith("/api/facade/state")) {
        facadeFetches += 1;
        const payload = {
          connected: true,
          challengesReady: true,
          summoner: { gameName: "Tester", tagLine: "001", summonerLevel: 100 },
          profile: { backgroundSkinId: 37001 },
          chat: { availability: "chat", statusMessage: "ready", lol: {} },
          skins: [{ id: 37001, championId: 37, championName: "娑娜", name: "皮肤1", owned: true, tilePath: "/tiles/37001.jpg" }],
        };
        return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
      }
      const payload = url.startsWith("/api/watch/rules")
        ? { masterEnabled: true, customPaused: false, rules: {} }
        : url.startsWith("/api/rig/status")
          ? { connected: true, settingsKnown: true, settingsLocked: true, cameraMode: "none" }
          : {};
      return { ok: true, json: async () => payload, text: async () => JSON.stringify(payload) };
    };

    const instrumented = readWeb("suite.js")
      .replace("  function renderFacade() {", "  function renderFacade() { window.__renderFacadeCount = (window.__renderFacadeCount || 0) + 1;")
      .replace("  setupTabs();", "  window.__suiteRework2Render={state,roots,activateTab,handleLazySection,disposeSuite};setupTabs();");
    w.eval(instrumented);
    const { state, roots, activateTab, handleLazySection, disposeSuite } = w.__suiteRework2Render;

    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    handleLazySection({ detail: { name: "suite", navigation: { section: "suite", tab: "facade" } } });
    activateTab("facade");
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, 1);
    assert.ok(roots.facade.children.length > 0);

    // 1. 30s 新鲜期内离屏卸载再切回（fresh && facadeEmpty），renderFacade 仅应调用 1 次且不发冗余请求。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(roots.facade.children.length, 0);
    assert.ok(state.facadeLoadedAt > 0, "clean leave without pending timers should keep facadeLoadedAt fresh");
    w.__renderFacadeCount = 0;
    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 20));
    renderFacadeCalls = w.__renderFacadeCount;
    assert.equal(facadeFetches, 1, "fresh return should reuse cached facade");
    assert.equal(renderFacadeCalls, 1, "fresh && facadeEmpty must call renderFacade exactly once");
    assert.ok(roots.facade.children.length > 0);
    assert.ok(roots.facade.querySelector(".facade-controls"));

    // 2. 离屏期间断连再重连，离屏期不得后台拉取；切回工具页后应拉取并完整显示。
    handleLazySection({ detail: { name: "settings" } });
    assert.equal(roots.facade.children.length, 0);
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: false } }));
    assert.equal(state.facade, null);
    assert.equal(state.facadeLoadedAt, 0);

    const fetchesBeforeReconnect = facadeFetches;
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true, summoner: { gameName: "Tester", tagLine: "001" } } }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.equal(facadeFetches, fetchesBeforeReconnect, "offscreen reconnect must not fetch facade in background");
    assert.equal(roots.facade.children.length, 0);

    handleLazySection({ detail: { name: "suite" } });
    await new Promise((resolve) => setTimeout(resolve, 25));
    assert.equal(facadeFetches, fetchesBeforeReconnect + 1, "returning after offscreen reconnect must fetch facade once");
    assert.ok(roots.facade.children.length > 0, "facade must render after offscreen reconnect");
    assert.ok(roots.facade.querySelector(".facade-controls"), "facade controls must render after offscreen reconnect");
    disposeSuite();
  } finally {
    w.close();
  }
});
