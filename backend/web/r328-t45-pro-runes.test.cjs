"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");

const source = read("gameplay.js");
const rawGameplaySource = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const compile = (names, deps) => compileFromSource(source, names, deps);

// T45 AC1-1：删除前端 30 天过滤，34 天前的最新赛段（Worlds 2026）样本仍完整保留并展示。
test("R328 T45 34 天前的职业选手样本不被 30 天截断且正常渲染", () => {
  const now = Date.parse("2026-12-13T07:00:00Z");
  const playedAt = now - 34.3 * 86400000;
  const row = {
    key: "pro-opgg-kaisa-1",
    title: "BLG Viper",
    playerName: "Viper",
    championId: 145,
    position: "下路",
    playedAt,
    eventLabel: "Worlds · 2026-11-08 · BLG vs T1 第 1 局",
    recordGames: 3,
    recordWins: 2,
    selectedComplete: true,
    itemIds: [3095, 3006, 3124],
  };
  const state = {
    live: { mapId: 11, gameMode: "CLASSIC" },
    proRunes: new Map([["145:adc", { pros: [row], stale: false, readAt: new Date(now).toISOString() }]]),
    specialistPlayerTabs: new Map(),
    selectedRecommendation: "pro-opgg-kaisa-1",
  };
  const fn = compile(["livePositionValue", "proRequestTarget", "proRunesFor", "renderRuneSourceSection", "renderSpecialistPlayers", "proRuneRecordLabel", "renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"], {
    state,
    Date: { now: () => now, parse: Date.parse },
    liveRecommendationTarget: () => ({ championId: 145, position: "bottom" }),
    liveRecommendationsFor: () => ({ resolvedPosition: "adc", runes: { pros: [] } }),
    specialistRequestTarget: () => null,
    escapeHTML,
    runeConfigurationTitle: () => "致命节奏 + 启迪",
    renderUnifiedRuneBoard: () => "<runes></runes>",
    renderItemIcon: (id) => `<item>${id}</item>`,
    renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
    iconFigure: () => "<icon></icon>",
  });

  const runes = fn.proRunesFor(state.live);
  assert.deepEqual(runes.map((item) => item.key), ["pro-opgg-kaisa-1"]);

  const html = fn.renderRuneSourceSection({
    key: "pro",
    items: runes,
    proStatus: state.proRunes.get("145:adc"),
  }, true);
  assert.match(html, /BLG Viper/);
  assert.match(html, /Worlds · 2026-11-08/);
  assert.doesNotMatch(html, /职业赛事数据暂不可用|暂无职业选手符文/);
});

// T45 AC1-2：bottom→adc 归一化不漂移且不重复请求；other→adc 位置变化时主推荐返回与切 tab 均可补拉。
test("R328 T45 bottom 到 adc 位置归一化与切 tab 缺数据补拉且不重复请求", async () => {
  const proRow = { key: "pro-opgg-145", title: "BLG Viper", playerName: "Viper", playedAt: Date.parse("2026-11-08T22:59:20Z") };
  let lcuPosition = "bottom";
  const target = () => ({
    championId: 145,
    position: lcuPosition,
    key: `145:${lcuPosition}:CLASSIC:11:emerald_plus:none`,
    gameMode: "CLASSIC",
    mapId: 11,
    queueId: 420,
    tier: "emerald_plus",
    gameId: 9001,
    scopeGameId: 9001,
    self: { championId: 145, championLocked: true },
  });
  const data = { mapId: 11, gameMode: "CLASSIC", queueId: 420, phase: "ChampSelect" };
  const state = {
    live: data,
    section: "live",
    runeSourceTab: "opgg",
    liveGameGeneration: 1,
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationSkipDiagnostics: new Set(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    specialistPlayerTabs: new Map(),
  };
  const proCalls = [];
  const noop = () => {};
  const fn = compile([
    "livePositionValue",
    "proRequestTarget",
    "proRunesFor",
    "ensureProRunes",
    "ensureLiveRecommendations",
    "hasUsableLiveRecommendations",
    "liveRecommendationFlightActive",
    "bindLiveNode",
    "bindRuneWorkspaceControls",
  ], {
    state,
    URLSearchParams,
    CSS: { escape: String },
    setTimeout: () => 0,
    clearTimeout: noop,
    liveRecommendationTarget: target,
    liveRecommendationRoster: () => null,
    liveRecommendationsFor: () => state.liveRecommendations.get(target().key) || null,
    newLiveRecommendationTraceId: () => "trace-t45",
    recordItemSetClientDiagnostic: noop,
    recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop,
    retainRuneStarterItems: noop,
    ensurePerks: noop,
    ensureItems: noop,
    ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop,
    ensureRuneStarterItems: noop,
    clearRuneStarterRetries: noop,
    refreshLiveRuneWorkspace: noop,
    specialistRequestTarget: () => null,
    renderLive: noop,
    api: async (url) => {
      if (url.startsWith("/api/gameplay/pro-runes")) {
        proCalls.push(url);
        return { pros: [proRow], reason: "", stale: false, readAt: new Date().toISOString() };
      }
      if (url.startsWith("/api/gameplay/recommendations")) {
        return {
          recommendations: {
            resolvedPosition: "adc",
            runes: { opgg: [{ key: "opgg-1" }] },
            build: { position: "adc" },
          },
        };
      }
      throw new Error(`unexpected api: ${url}`);
    },
  });

  // 1. 初始位置为 LCU "bottom"/"middle"/"utility"：归一化键应与后端 resolvedPosition 一致
  lcuPosition = "middle";
  assert.equal(fn.proRequestTarget(data).key, "145:mid");
  lcuPosition = "utility";
  assert.equal(fn.proRequestTarget(data).key, "145:support");
  lcuPosition = "bottom";
  assert.equal(fn.proRequestTarget(data).position, "adc");
  assert.equal(fn.proRequestTarget(data).key, "145:adc");

  await fn.ensureProRunes(data);
  assert.equal(proCalls.length, 1);
  assert.match(proCalls[0], /championId=145&position=adc/);

  // 2. 主推荐返回 resolvedPosition="adc"，调用 ensureProRunes 时应命中同一缓存键，不重复请求
  await fn.ensureLiveRecommendations(data);
  assert.equal(proCalls.length, 1, "bottom 归一化为 adc 后主推荐返回不应重复请求");
  assert.deepEqual(fn.proRunesFor(data).map((item) => item.key), ["pro-opgg-145"]);

  // 3. 切到职业选手 tab 时已有有效缓存，同样不重复请求
  const dom = new JSDOM('<button data-rune-source="pro">职业选手</button>');
  try {
    fn.bindRuneWorkspaceControls(dom.window.document);
    dom.window.document.querySelector('[data-rune-source="pro"]').click();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(proCalls.length, 1, "切 tab 命中缓存不应重复请求");

    // 4. 若初始为未分配位置 "other"，主推荐返回 resolvedPosition="adc" 后缓存键漂移，应自动补拉一次
    lcuPosition = "other";
    state.liveRecommendations.clear();
    state.proRunes.clear();
    await fn.ensureProRunes(data);
    assert.equal(proCalls.length, 2);
    assert.equal(fn.proRequestTarget(data).key, "145:other");

    await fn.ensureLiveRecommendations(data);
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(fn.proRequestTarget(data).key, "145:adc");
    assert.equal(proCalls.length, 3, "位置从 other 变为 adc 时主推荐返回应自动补拉");
    assert.deepEqual(fn.proRunesFor(data).map((item) => item.key), ["pro-opgg-145"]);

    // 5. 若目标位置缺失缓存，用户切到职业选手 tab 也能立即补拉一次，且再次点击不重复请求
    state.proRunes.delete("145:adc");
    dom.window.document.querySelector('[data-rune-source="pro"]').click();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(proCalls.length, 4, "切到职业选手 tab 缺数据时应补拉");
    assert.deepEqual(fn.proRunesFor(data).map((item) => item.key), ["pro-opgg-145"]);

    dom.window.document.querySelector('[data-rune-source="pro"]').click();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(proCalls.length, 4, "补拉完成后再切 tab 不应重复请求");
  } finally {
    dom.window.close();
  }
});

// T45 AC1-3 & AC1-4：no-sample 文案简洁且无重试按钮；只有真实上游错误/请求失败才显示暂不可用与重试按钮。
test("R328 T45 no-sample 无重试按钮，upstream-error 与网络失败才有重试按钮", () => {
  const { renderRuneSourceSection } = compile(["renderRuneSourceSection"], {
    escapeHTML,
    renderSpecialistPlayers: () => "<div>rows</div>",
  });

  // no-sample：显示准确简洁文案、不显示重试按钮、不附带统计口径说明
  const noSampleHTML = renderRuneSourceSection({
    key: "pro",
    items: [],
    proStatus: { reason: "no-sample", stale: false, readAt: new Date(Date.now() - 600000).toISOString() },
  }, true);
  assert.match(noSampleHTML, /暂无职业选手符文/);
  assert.match(noSampleHTML, /近期职业赛事暂无该英雄样本。/);
  assert.doesNotMatch(noSampleHTML, /data-retry-pro-runes/);
  assert.doesNotMatch(noSampleHTML, /职业赛事数据暂不可用|当前所选位置|统计口径|方法论|上一赛段/);

  // upstream-error：显示「职业赛事数据暂不可用」并展示重试按钮
  const upstreamErrorHTML = renderRuneSourceSection({
    key: "pro",
    items: [],
    proStatus: { reason: "upstream-error", stale: true },
  }, true);
  assert.match(upstreamErrorHTML, /职业赛事数据暂不可用/);
  assert.match(upstreamErrorHTML, /data-retry-pro-runes/);

  // network-unavailable / upstream-timeout：真实故障态也展示重试按钮
  for (const reason of ["network-unavailable", "upstream-timeout"]) {
    const html = renderRuneSourceSection({
      key: "pro",
      items: [],
      proStatus: { reason, stale: true },
    }, true);
    assert.match(html, /data-retry-pro-runes/);
  }

  // proStatus 尚未到达（undefined）时显示准备中，不误报暂不可用且不显示重试按钮
  const pendingHTML = renderRuneSourceSection({
    key: "pro",
    items: [],
    proStatus: undefined,
  }, true);
  assert.match(pendingHTML, /正在准备职业选手数据/);
  assert.doesNotMatch(pendingHTML, /职业赛事数据暂不可用|data-retry-pro-runes/);
});

// T45 返工1：懒加载脚本前先占用 proRuneFlights，且 RequestCancelled 后会短间隔自动补拉自愈，不停死在准备中。
test("R328 T45 返工1：懒加载先占 proRuneFlights 且 RequestCancelled 后自动自愈", async () => {
  // 1. 真实 gameplay.js 桥接：懒加载 live-specialist-runes 期间先占住 proRuneFlights 并阻止重复加载，失败时先清在飞再渲染。
  let loadCalls = 0;
  let resolveLoad;
  let renderLoadingState = null;
  const state1 = {
    live: { mapId: 11, gameMode: "CLASSIC" },
    liveGameGeneration: 1,
    proRunes: new Map(),
    proRuneFlights: new Map(),
  };
  const win1 = {
    deepLegendsSpecialistRunes: {},
    deepLegendsSections: {
      load: () => {
        loadCalls += 1;
        return new Promise((resolve, reject) => { resolveLoad = { resolve, reject }; });
      },
    },
  };
  const noop = () => {};
  const bridge = compileFromSource(rawGameplaySource, ["ensureProRunes"], {
    state: state1,
    requestProRunes: null,
    window: win1,
    proRequestTarget: () => ({ championId: 145, position: "adc", key: "145:adc" }),
    noteChampSelectReady: noop,
    api: noop,
    retainRuneStarterItems: noop,
    ensurePerks: noop,
    ensureItems: noop,
    renderLive: () => { renderLoadingState = state1.proRuneFlights.has("145:adc"); },
  });

  const p1 = bridge.ensureProRunes(state1.live);
  assert.equal(state1.proRuneFlights.has("145:adc"), true, "懒加载开始前必须先占住 proRuneFlights");
  // 并发第二次调用必须被 proRuneFlights 拦住，不重复触发脚本加载。
  await bridge.ensureProRunes(state1.live);
  assert.equal(loadCalls, 1, "懒加载期间并发调用不应重复加载脚本");
  resolveLoad.reject(new Error("chunk load failed"));
  await p1;
  assert.equal(state1.proRuneFlights.has("145:adc"), false, "加载失败后必须释放 proRuneFlights");
  assert.equal(renderLoadingState, false, "加载失败回调 renderLive 时 proRuneFlights 应已清除");
  assert.equal(state1.proRunes.get("145:adc")?.reason, "network-unavailable");

  // 2. RequestCancelled 取消且无缓存时，finally 清理在飞并注册 3200ms 短周期定时器，触发后自动补拉自愈。
  const timers = [];
  let apiCalls = 0;
  const state2 = {
    live: { mapId: 11, gameMode: "CLASSIC" },
    section: "live",
    liveGameGeneration: 1,
    proRunes: new Map(),
    proRuneFlights: new Map(),
    proRuneTimer: 0,
  };
  const fn2 = compile(["livePositionValue", "proRequestTarget", "ensureProRunes"], {
    state: state2,
    URLSearchParams,
    liveRecommendationTarget: () => ({ championId: 145, position: "bottom" }),
    liveRecommendationsFor: () => null,
    noteChampSelectReady: noop,
    retainRuneStarterItems: noop,
    ensurePerks: noop,
    ensureItems: noop,
    renderLive: noop,
    clearTimeout: noop,
    setTimeout: (cb, ms) => { timers.push({ cb, ms }); return timers.length; },
    api: async () => {
      apiCalls += 1;
      if (apiCalls === 1) {
        const err = new Error("请求已取消");
        err.name = "RequestCancelled";
        throw err;
      }
      return { pros: [{ key: "pro-opgg-recovered", title: "BLG Viper" }], reason: "", stale: false, readAt: new Date().toISOString() };
    },
  });

  await fn2.ensureProRunes(state2.live);
  assert.equal(apiCalls, 1);
  assert.equal(state2.proRuneFlights.has("145:adc"), false);
  assert.equal(state2.proRunes.has("145:adc"), false);
  assert.equal(timers.length, 1);
  assert.equal(timers[0].ms, 3200, "RequestCancelled 无结果后必须安排 3200ms 短间隔自愈重试，而非 5 分钟");

  // 触发自愈定时器，验证自动重新拉取并恢复数据。
  timers[0].cb();
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(apiCalls, 2);
  assert.deepEqual(state2.proRunes.get("145:adc")?.pros?.map((r) => r.key), ["pro-opgg-recovered"]);
  assert.equal(timers.at(-1).ms, 300000, "自愈成功后应恢复 300000ms 常规刷新周期");
});
