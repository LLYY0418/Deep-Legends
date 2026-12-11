"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const webDir = __dirname;
const mayhemLiveSource = fs.readFileSync(path.join(webDir, "mayhem-live.js"), "utf8");

function createJsonResponse(body, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    async json() {
      return body;
    },
  };
}

function flushMicrotasks() {
  return new Promise((resolve) => setImmediate(resolve)).then(() => new Promise((resolve) => setImmediate(resolve)));
}

function createBorderlessHarness({
  enabled = true,
  augmentCards = true,
  liveStyles = false,
  phase = "InProgress",
  gameId = 9101,
  overlayMode = "log-only",
  fetchImpl,
} = {}) {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"><div data-live-body><div class="recommendation-panel"><main id="mount"></main></div></div></div></body></html>', {
    url: "http://fixture/",
    runScripts: "outside-only",
  });
  const w = dom.window;
  const switches = { enabled, augmentCards, liveStyles, autoWriteItemSets: false };
  const fetchCalls = [];
  const diagnostics = [];
  let renderLiveCount = 0;

  w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
  w.reportFlowDiagnostic = (...args) => diagnostics.push(args);
  w.fetch = async (url, options = {}) => {
    fetchCalls.push({ url: String(url), options });
    if (typeof fetchImpl === "function") return fetchImpl(String(url), options);
    if (String(url) === "/api/mayhem/runtime-state") {
      return createJsonResponse({
        windowMode: "fullscreen",
        windowModeRaw: 0,
        exclusiveFullscreen: true,
        recognizerState: "running",
        overlayMode,
      }, 200);
    }
    return createJsonResponse({ championId: 145, patch: "16.23", styles: [] }, 200);
  };

  const liveData = {
    available: true,
    phase,
    gameId,
    queueId: 2400,
    gameMode: "KIWI",
    mapId: 12,
    currentChampionId: 145,
    players: [{ isCurrent: true, championId: 145, championLocked: true }],
  };
  const target = { championId: 145, gameId, key: "145:KIWI:12" };
  const mountEl = w.document.getElementById("mount");

  w.deepLegendsGameAutoConfig = {
    state: { section: "live", live: liveData },
    nodes: { liveContent: w.document.getElementById("live-content") },
    escapeHTML: (value) => String(value ?? "").replace(/[&<>"']/g, (c) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    })[c]),
    renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
    renderLive: () => {
      renderLiveCount += 1;
      mountEl.innerHTML = w.deepLegendsMayhemLive.render(w.deepLegendsGameAutoConfig.state.live, target);
    },
  };

  w.eval(mayhemLiveSource);

  return {
    dom,
    w,
    d: w.document,
    mountEl,
    liveData,
    target,
    switches,
    fetchCalls,
    diagnostics,
    getRenderLiveCount() {
      return renderLiveCount;
    },
    resetCounters() {
      fetchCalls.length = 0;
      renderLiveCount = 0;
    },
    setLiveData(nextLive) {
      w.deepLegendsGameAutoConfig.state.live = nextLive;
    },
    setSwitches(patch) {
      Object.assign(switches, patch);
      w.dispatchEvent(new w.CustomEvent("deep-legends:mayhem-assist-changed", { detail: { ...switches } }));
    },
    render() {
      mountEl.innerHTML = w.deepLegendsMayhemLive.render(liveData, target);
      return mountEl.innerHTML;
    },
    close() {
      w.dispatchEvent(new w.Event("deep-legends:dispose"));
      dom.window.close();
    },
  };
}

test("T21：局内叠加开启时，独占全屏仍提示切换无边框", async () => {
  const h = createBorderlessHarness({ overlayMode: "overlay" });
  try {
    h.render();
    await flushMicrotasks();
    const banner = h.d.querySelector("[data-mayhem-fullscreen-banner]");
    assert.match(banner?.textContent ?? "", /当前为独占全屏，叠加窗不可见/);
    assert.equal(banner.querySelector("[data-mayhem-switch-borderless]").textContent, "切换为无边框");
    assert.ok(h.fetchCalls.every(({ options }) => options.method !== "POST"));
  } finally {
    h.close();
  }
});

test("R325 W3 T13：非独占全屏或关闭 augmentCards 不显示全屏提示，且绝不自动调用切无边框接口", async () => {
  // 1. augmentCards 关闭：不查 runtime-state，不显示提示
  {
    const h = createBorderlessHarness({ augmentCards: false });
    try {
      h.render();
      await flushMicrotasks();
      assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null);
      assert.equal(h.fetchCalls.filter((c) => c.url.includes("runtime-state")).length, 0);
      assert.equal(h.fetchCalls.filter((c) => c.url.includes("borderless")).length, 0);
    } finally {
      h.close();
    }
  }

  // 2. 非独占全屏（无边框）：查 runtime-state 但不显示提示条
  {
    const h = createBorderlessHarness({
      fetchImpl: async (url) => {
        if (url === "/api/mayhem/runtime-state") {
          return createJsonResponse({
            windowMode: "borderless",
            windowModeRaw: 2,
            exclusiveFullscreen: false,
            recognizerState: "running",
            overlayMode: "log-only",
          }, 200);
        }
        throw new Error(`unexpected ${url}`);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      assert.equal(h.fetchCalls.filter((c) => c.url === "/api/mayhem/runtime-state").length, 1);
      assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null);
      assert.equal(h.fetchCalls.filter((c) => c.url.includes("borderless")).length, 0);
    } finally {
      h.close();
    }
  }
});

test("R325 W3 T13：独占全屏显示提示与切换无边框按钮，仅点击触发 POST 并覆盖下局生效/立即生效/只读/错误全路径", async () => {
  let resolvePost;
  let postMode = "pending";
  const h = createBorderlessHarness({
    fetchImpl: async (url, options) => {
      if (url === "/api/mayhem/runtime-state") {
        return createJsonResponse({
          windowMode: "fullscreen",
          windowModeRaw: 0,
          exclusiveFullscreen: true,
          recognizerState: "running",
          overlayMode: "log-only",
        }, 200);
      }
      if (url === "/api/mayhem/window-mode/borderless") {
        assert.equal(options.method, "POST");
        assert.equal(options.headers["Content-Type"], "application/json");
        assert.equal(options.body, "{}");
        if (postMode === "pending") {
          return new Promise((resolve) => { resolvePost = resolve; });
        }
        if (postMode === "409") return createJsonResponse({ error: "clientUnavailable" }, 409);
        if (postMode === "403") return createJsonResponse({ error: "licenseInvalid" }, 403);
        if (postMode === "401") return createJsonResponse({ error: "unauthorized" }, 401);
        if (postMode === "502") return createJsonResponse({ error: "lcuPatchFailed" }, 502);
        if (postMode === "network") throw new Error("network down");
        if (postMode === "next_game") {
          return createJsonResponse({ windowMode: "borderless", windowModeRaw: 2, effectiveNextGame: true, saved: true, fileSkipped: "in_game" }, 200);
        }
        if (postMode === "next_game_ro") {
          return createJsonResponse({ windowMode: "borderless", windowModeRaw: 2, effectiveNextGame: true, saved: true, fileSkipped: "read_only" }, 200);
        }
        if (postMode === "immediate") {
          return createJsonResponse({ windowMode: "borderless", windowModeRaw: 2, effectiveNextGame: false, saved: true }, 200);
        }
        if (postMode === "immediate_ro") {
          return createJsonResponse({ windowMode: "borderless", windowModeRaw: 2, effectiveNextGame: false, saved: true, fileSkipped: "read_only" }, 200);
        }
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    h.render();
    await flushMicrotasks();

    const banner = h.d.querySelector("[data-mayhem-fullscreen-banner]");
    assert.ok(banner, "独占全屏下应显示提示条");
    assert.match(banner.textContent, /当前为独占全屏，叠加窗不可见/);
    assert.equal(h.fetchCalls.filter((c) => c.url.includes("borderless")).length, 0, "未点击按钮前不得发 POST");
    assert.doesNotMatch(banner.outerHTML, /\sstyle=/i, "禁止内联 style 属性");
    assert.doesNotMatch(banner.textContent, /统计口径|口径|免责|仅供参考|方法论|ARAMKit/i, "遵守界面文案红线");

    // 1. 点击进入切换中（禁用防重入）
    postMode = "pending";
    const btn = h.d.querySelector("[data-mayhem-switch-borderless]");
    assert.equal(btn.textContent, "切换为无边框");
    btn.click();
    const busyBtn = h.d.querySelector("[data-mayhem-switch-borderless]");
    assert.equal(busyBtn.disabled, true);
    assert.equal(busyBtn.getAttribute("aria-busy"), "true");
    assert.equal(busyBtn.textContent, "切换中…");
    busyBtn.click();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes("borderless")).length, 1, "切换中重复点击不重复发 POST");

    // 2. 先验证 409 / 403 / 401 / 502 / network 失败提示且保留重试按钮
    resolvePost(createJsonResponse({ error: "clientUnavailable" }, 409));
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "切换失败：未连接客户端");
    assert.equal(h.d.querySelector("[data-mayhem-switch-borderless]").disabled, false);

    for (const [mode, expected] of [
      ["403", "切换失败：授权已失效"],
      ["401", "切换失败：页面会话已过期，请刷新页面"],
      ["502", "切换失败：客户端设置写入失败"],
      ["network", "切换失败：请求异常"],
    ]) {
      postMode = mode;
      h.d.querySelector("[data-mayhem-switch-borderless]").click();
      await flushMicrotasks();
      assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, expected);
    }

    // 3. 成功：局内下局生效
    postMode = "next_game";
    h.d.querySelector("[data-mayhem-switch-borderless]").click();
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "已切换为无边框，下局生效");
    assert.equal(h.d.querySelector("[data-mayhem-switch-borderless]"), null, "切换成功后隐藏按钮避免重复误点");

    // 4. 新对局：验证只读下局生效、立即生效、只读未同步
    for (const [idx, [mode, expected]] of [
      ["next_game_ro", "已切换为无边框，配置文件为只读，下局生效"],
      ["immediate", "已切换为无边框"],
      ["immediate_ro", "已切换为无边框，配置文件为只读未同步"],
    ].entries()) {
      h.liveData.gameId = 9200 + idx;
      h.render();
      await flushMicrotasks();
      postMode = mode;
      h.d.querySelector("[data-mayhem-switch-borderless]").click();
      await flushMicrotasks();
      assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, expected);
    }

    // 5. 关闭开关：立即移除提示条
    h.setSwitches({ augmentCards: false });
    assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null);
  } finally {
    h.close();
  }
});

test("R325 W3 T13：切换无边框超时提示、gameflow 重查清除过期错误与总开关重开恢复", async () => {
  let runtimeExclusive = true;
  const h = createBorderlessHarness({
    fetchImpl: async (url, options = {}) => {
      if (url === "/api/mayhem/runtime-state") {
        return createJsonResponse({
          windowMode: runtimeExclusive ? "fullscreen" : "borderless",
          windowModeRaw: runtimeExclusive ? 0 : 2,
          exclusiveFullscreen: runtimeExclusive,
          recognizerState: "running",
          overlayMode: "log-only",
        }, 200);
      }
      if (url === "/api/mayhem/window-mode/borderless") {
        return new Promise((_, reject) => {
          options.signal?.addEventListener("abort", () => {
            const err = new Error("aborted");
            err.name = "AbortError";
            reject(err);
          });
        });
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    h.render();
    await flushMicrotasks();
    assert.ok(h.d.querySelector("[data-mayhem-fullscreen-banner]"));

    // 1. 触发超时分支
    const origSetTimeout = h.w.setTimeout;
    const origClearTimeout = h.w.clearTimeout;
    h.w.setTimeout = (fn) => origSetTimeout(fn, 10);
    h.w.clearTimeout = (id) => origClearTimeout(id);
    try {
      h.d.querySelector("[data-mayhem-switch-borderless]").click();
      await new Promise((resolve) => origSetTimeout(resolve, 40));
      await flushMicrotasks();
    } finally {
      h.w.setTimeout = origSetTimeout;
      h.w.clearTimeout = origClearTimeout;
    }
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "切换失败：请求超时，请重试");
    assert.equal(h.diagnostics.some((entry) => entry[0] === "mayhem_window_mode_borderless_client" && entry[2]?.errorKind === "timeout"), true);

    // 2. 用户在游戏内自行切无边框，gameflow 变化重查 runtime-state 后自动清除过期错误条
    runtimeExclusive = false;
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:gameflow", { detail: { phase: "InProgress" } }));
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null);

    // 3. 重新变为独占全屏并关闭总开关再重开后恢复提示
    runtimeExclusive = true;
    h.setSwitches({ enabled: false });
    assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null);
    h.setSwitches({ enabled: true });
    await flushMicrotasks();
    assert.ok(h.d.querySelector("[data-mayhem-fullscreen-banner]"));
  } finally {
    h.close();
  }
});

test("R325 W3 T13-3：非海克斯大乱斗模式不请求 runtime-state、不重渲染（含常驻后切排位/普通大乱斗/竞技场/经典版）", async () => {
  const h = createBorderlessHarness({
    phase: "InProgress",
    gameId: 9401,
    fetchImpl: async (url) => {
      if (url === "/api/mayhem/runtime-state") {
        return createJsonResponse({
          windowMode: "fullscreen",
          windowModeRaw: 0,
          exclusiveFullscreen: true,
          recognizerState: "off",
          overlayMode: "log-only",
        }, 200);
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    const check = h.w.deepLegendsMayhemLive.isHextechMayhemLive;
    assert.equal(typeof check, "function");
    // 海斗正例
    assert.equal(check({ augmentSource: "hextech", phase: "InProgress" }), true);
    for (const queueId of [2300, 2400, 3270]) {
      assert.equal(check({ queueId, phase: "ChampSelect" }), true);
    }
    assert.equal(check({ gameMode: "KIWI", mapId: 12 }), true);
    assert.equal(check({ gameMode: "ARAM_MAYHEM", mapId: 0 }), true);
    assert.equal(check({ modeGroup: "hextech-aram", mapId: 12 }), true);
    assert.equal(check({ modeGroup: "hextech-qualifier", mapId: 12 }), true);
    // 非海斗反例
    assert.equal(check(null), false);
    assert.equal(check({}), false);
    assert.equal(check({ queueId: 420, gameMode: "CLASSIC", mapId: 11 }), false);
    assert.equal(check({ queueId: 450, gameMode: "ARAM", mapId: 12 }), false);
    assert.equal(check({ queueId: 1700, gameMode: "CHERRY", mapId: 30, augmentSource: "arena" }), false);
    assert.equal(check({ queueId: 2400, modeGroup: "hextech-classic", mapId: 12 }), false);
    assert.equal(check({ queueId: 2400, gameMode: "ARAM_MAYHEM_CLASSIC", mapId: 12 }), false);
    assert.equal(check({ queueId: 2400, queueLabel: "海克斯大乱斗（经典模式版）", mapId: 12 }), false);
    assert.equal(check({ queueId: 2400, gameMode: "ARAM", mapId: 12 }), false);

    // 先在海斗对局中渲染一次，模拟 mayhem-live.js 懒加载常驻且 last_context 持有上一局海斗引用
    h.render();
    await flushMicrotasks();
    assert.ok(h.d.querySelector("[data-mayhem-fullscreen-banner]"));

    const nonMayhemCases = [
      { label: "单双排位", data: { available: true, phase: "InProgress", gameId: 9402, queueId: 420, gameMode: "CLASSIC", mapId: 11 } },
      { label: "普通大乱斗", data: { available: true, phase: "ChampSelect", gameId: 9403, queueId: 450, gameMode: "ARAM", mapId: 12 } },
      { label: "斗魂竞技场", data: { available: true, phase: "InProgress", gameId: 9404, queueId: 1700, gameMode: "CHERRY", mapId: 30, augmentSource: "arena" } },
      { label: "海斗经典版", data: { available: true, phase: "InProgress", gameId: 9405, queueId: 2400, gameMode: "ARAM_MAYHEM_CLASSIC", modeGroup: "hextech-classic", mapId: 12 } },
      { label: "无对局态", data: null },
    ];

    for (const tc of nonMayhemCases) {
      h.resetCounters();
      h.setLiveData(tc.data);
      // 模拟 gameflow 切换事件：不得回退上一局海斗 last_context，不得请求 runtime-state，不得触发 renderLive
      h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:gameflow", { detail: { phase: tc.data?.phase || "Lobby", gameId: tc.data?.gameId || 0 } }));
      await h.w.deepLegendsMayhemLive.ensureRuntimeState(tc.data, true);
      await flushMicrotasks();
      assert.equal(h.fetchCalls.filter((c) => c.url.includes("runtime-state")).length, 0, `${tc.label} 不得请求 runtime-state`);
      assert.equal(h.getRenderLiveCount(), 0, `${tc.label} 不得触发 renderLive 重渲染`);
      if (tc.data) {
        const html = h.w.deepLegendsMayhemLive.render(tc.data, { championId: 145, gameId: tc.data.gameId });
        assert.doesNotMatch(html, /data-mayhem-fullscreen-banner/, `${tc.label} render 不得输出全屏提示条`);
      }
    }
  } finally {
    h.close();
  }
});

test("R325 W3 T13-5：选人阶段局外切无边框立即生效进入同 gameId 局内自动收起横幅，局内下局生效则保留", async () => {
  let runtimeExclusive = true;
  let postNextGame = false;
  const h = createBorderlessHarness({
    phase: "ChampSelect",
    gameId: 9501,
    fetchImpl: async (url) => {
      if (url === "/api/mayhem/runtime-state") {
        return createJsonResponse({
          windowMode: runtimeExclusive ? "fullscreen" : "borderless",
          windowModeRaw: runtimeExclusive ? 0 : 2,
          exclusiveFullscreen: runtimeExclusive,
          recognizerState: "running",
          overlayMode: "log-only",
        }, 200);
      }
      if (url === "/api/mayhem/window-mode/borderless") {
        runtimeExclusive = false;
        return createJsonResponse({
          windowMode: "borderless",
          windowModeRaw: 2,
          effectiveNextGame: postNextGame,
          saved: true,
        }, 200);
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    // 1. ChampSelect 局外点击切无边框（effectiveNextGame=false）
    h.render();
    await flushMicrotasks();
    assert.ok(h.d.querySelector("[data-mayhem-fullscreen-banner]"));
    postNextGame = false;
    h.d.querySelector("[data-mayhem-switch-borderless]").click();
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "已切换为无边框");

    // 2. 同 gameId=9501 进入 GameStart 再进入 InProgress（此时游戏已是无边框）→ 自动收起绿色成功横幅
    h.liveData.phase = "GameStart";
    h.render();
    assert.ok(h.d.querySelector("[data-mayhem-fullscreen-banner]"), "尚未进入 InProgress 前保持提示");

    h.liveData.phase = "InProgress";
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:gameflow", { detail: { phase: "InProgress", gameId: 9501 } }));
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-fullscreen-banner]"), null, "同局进入 InProgress 后应自动收起局外切换成功横幅");

    // 3. 新局 InProgress 局内切换（effectiveNextGame=true）→ 同局保留「下局生效」提示
    runtimeExclusive = true;
    postNextGame = true;
    h.liveData.gameId = 9502;
    h.liveData.phase = "InProgress";
    h.render();
    await flushMicrotasks();
    assert.ok(h.d.querySelector("[data-mayhem-switch-borderless]"));
    h.d.querySelector("[data-mayhem-switch-borderless]").click();
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "已切换为无边框，下局生效");

    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:gameflow", { detail: { phase: "InProgress", gameId: 9502 } }));
    await flushMicrotasks();
    assert.equal(h.d.querySelector("[data-mayhem-borderless-status]").textContent, "已切换为无边框，下局生效");
  } finally {
    h.close();
  }
});
