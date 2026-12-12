"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");
const { compile } = require("./r188-harness.cjs");

const source = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const specialistSource = fs.readFileSync(path.join(__dirname, "live-specialist-runes.js"), "utf8");

function loadSpecialistModule() {
  const registered = [];
  const sandbox = {
    URLSearchParams,
    setTimeout,
    clearTimeout,
    Date,
    Number,
    String,
    Array,
    Map,
    Set,
    Object,
    Error,
    Promise,
    deepLegendsSections: { register: (name, fn) => registered.push({ name, fn }) },
  };
  sandbox.window = sandbox;
  sandbox.globalThis = sandbox;
  vm.runInNewContext(specialistSource, sandbox, { filename: "live-specialist-runes.js" });
  return sandbox.deepLegendsSpecialistRunes;
}

const specialistModule = loadSpecialistModule();

test("T30 首帧立显符文后静默增量补齐 counters 与 item_depths，不清掉已显示的符文和选中态", async () => {
  const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, phase: "ChampSelect" };
  const target = {
    key: "13:other:PRACTICETOOL:3140:emerald_plus", championId: 13, clientPosition: "other", position: "other",
    gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus", spellKey: "4-12",
  };
  const state = {
    live: data, liveGameGeneration: 1, selectedRecommendation: "opgg",
    liveRecommendations: new Map(), liveRecommendationFlights: new Map(),
    liveRecommendationSupplementFlights: new Map(),
    liveRecommendationTraces: new Map(), liveRecommendationFailures: new Map(),
  };
  const requests = [];
  const renders = [];
  const noop = () => {};
  const functions = compile(source, [
    "ensureLiveRecommendations", "hasUsableLiveRecommendations", "liveRecommendationFlightActive",
  ], {
    state, URLSearchParams, setTimeout: fn => { fn(); return 0; },
    globalThis: { deepLegendsSpecialistRunes: specialistModule },
    liveRecommendationTarget: () => target,
    liveRecommendationRoster: () => null,
    newLiveRecommendationTraceId: () => "trace-t30",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop, ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop,
    renderLive: reason => renders.push(reason),
    api: (url, options, key) => new Promise((resolve, reject) => {
      requests.push({ url: new URL(url, "http://fixture.invalid"), options, key, resolve, reject });
    }),
  });

  const firstRune = { key: "opgg", primaryStyleId: 8200, subStyleId: 8400, selectedPerkIds: [8230, 8226, 8210, 8237, 8473, 8451] };
  const loadPromise = functions.ensureLiveRecommendations(data);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url.searchParams.get("supplement"), null);

  // 1. 首次响应只带符文与核心装，counters 与 4/5 件仍在后台补齐（detailsPending: true）。
  requests[0].resolve({
    recommendations: {
      resolvedPosition: "top", hasTopPlayers: true, hasCounters: true, hasItemDepths: true,
      detailsPending: true,
      hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
      runes: { opgg: [firstRune], specialists: [], pros: [] },
      build: {
        position: "top", itemChainStatus: "pending",
        coreOptions: [{ ids: [3040, 3157, 3089] }],
        fourthOptions: [], fifthOptions: [], sixthOptions: [],
      },
    },
  });
  await loadPromise;

  // 符文立即可用，且自动发起了带 supplement=1 与已解析分路 top 的增量请求。
  const firstCached = state.liveRecommendations.get(target.key);
  assert.equal(firstCached.runes.opgg.length, 1);
  assert.equal(firstCached.detailsPending, true);
  assert.equal(state.selectedRecommendation, "opgg");
  assert.equal(requests.length, 2);
  assert.equal(requests[1].url.searchParams.get("supplement"), "1");
  assert.equal(requests[1].url.searchParams.get("position"), "top");
  assert.equal(requests[1].key, `live-recommendations-supplement:${target.key}`);
  assert.equal(state.liveRecommendationFlights.size, 0, "首帧完成后主 flight 已释放，不触发 loading 遮罩");

  // 2. 增量响应到达：补齐 counters 与 4/5 件出装，且保留已有符文与选中态。
  const rendersBeforeSupplement = renders.length;
  requests[1].resolve({
    recommendations: {
      resolvedPosition: "top", hasTopPlayers: true, hasCounters: true, hasItemDepths: true,
      detailsPending: false,
      hero: {
        winRate: 52.5,
        strongAgainst: [{ championId: 24, championName: "贾克斯", winRate: 56.4, games: 410 }],
        weakAgainst: [{ championId: 122, championName: "德莱厄斯", winRate: 43.2, games: 320 }],
      },
      runes: { opgg: [], specialists: [], pros: [] }, // 即便增量包未重复返回符文，也不得清除已显示符文
      build: {
        position: "top", itemChainStatus: "ready", itemSource: "OP.GG",
        coreOptions: [{ ids: [3040, 3157, 3089] }],
        fourthOptions: [{ ids: [3157] }],
        fifthOptions: [{ ids: [3089] }],
        sixthOptions: [],
      },
    },
  });
  await new Promise(setImmediate);

  const merged = state.liveRecommendations.get(target.key);
  assert.equal(merged.detailsPending, false);
  assert.equal(merged.runes.opgg.length, 1);
  assert.equal(merged.runes.opgg[0], firstRune);
  assert.equal(state.selectedRecommendation, "opgg");
  assert.equal(merged.hero.strongAgainst[0].championId, 24);
  assert.equal(merged.hero.weakAgainst[0].championId, 122);
  assert.equal(merged.build.itemChainStatus, "ready");
  assert.equal(merged.build.fourthOptions[0].ids[0], 3157);
  assert.equal(merged.build.fifthOptions[0].ids[0], 3089);
  assert.ok(renders.length > rendersBeforeSupplement, "增量到达后应触发局部重渲染");
  assert.equal(state.liveRecommendationSupplementFlights.size, 0);
});

test("T30 增量补齐失败或跨局迟到时，保留已显示符文且不污染新局缓存", async () => {
  const data = { gameMode: "CLASSIC", mapId: 11, queueId: 420, phase: "ChampSelect" };
  const target = {
    key: "13:top:CLASSIC:420:emerald_plus", championId: 13, clientPosition: "top", position: "top",
    gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus",
  };
  const state = {
    live: data, liveGameGeneration: 3, selectedRecommendation: "opgg",
    liveRecommendations: new Map(), liveRecommendationFlights: new Map(),
    liveRecommendationSupplementFlights: new Map(),
    liveRecommendationTraces: new Map(), liveRecommendationFailures: new Map(),
  };
  const requests = [];
  const noop = () => {};
  const api = (url, options, key) => new Promise((resolve, reject) => {
    requests.push({ url: new URL(url, "http://fixture.invalid"), options, key, resolve, reject });
  });
  const functions = compile(source, [
    "ensureLiveRecommendations", "hasUsableLiveRecommendations", "liveRecommendationFlightActive",
  ], {
    state, URLSearchParams, setTimeout,
    globalThis: { deepLegendsSpecialistRunes: specialistModule },
    liveRecommendationTarget: () => target,
    liveRecommendationRoster: () => null,
    newLiveRecommendationTraceId: () => "trace-t30-err",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop, ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop, renderLive: noop, api,
  });

  const firstRune = { key: "opgg", primaryStyleId: 8200, subStyleId: 8400, selectedPerkIds: [8230, 8226, 8210, 8237, 8473, 8451] };
  const p1 = functions.ensureLiveRecommendations(data);
  requests[0].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      hero: { winRate: 52.5 },
      runes: { opgg: [firstRune] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await p1;
  assert.equal(requests.length, 2);

  // 场景 A：增量补齐网络失败 -> 保留已显示符文，收敛 pending 状态，不写入主推荐失败退避。
  requests[1].reject(new Error("network failed"));
  await new Promise(setImmediate);
  const settled = state.liveRecommendations.get(target.key);
  assert.equal(settled.runes.opgg[0], firstRune);
  assert.equal(settled.detailsPending, false);
  assert.equal(settled.build.itemChainStatus, "unavailable");
  assert.equal(state.liveRecommendationFailures.has(target.key), false);

  // 场景 B：跨局（liveGameGeneration 递增）后，迟到的旧增量包不得覆盖新局缓存。
  state.liveRecommendations.set(target.key, {
    resolvedPosition: "top", detailsPending: true,
    runes: { opgg: [firstRune] }, build: { position: "top", coreOptions: [{ ids: [3040] }] },
  });
  const pendingSupp = specialistModule.supplementRecommendation(
    target, new URLSearchParams({ championId: "13", position: "top" }), 3,
    { state, api, usable: functions.hasUsableLiveRecommendations, target: () => target, render: noop }, 0,
  );
  assert.equal(requests.length, 3);
  state.liveGameGeneration = 4;
  state.liveRecommendations.clear();
  requests[2].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: false,
      runes: { opgg: [{ key: "stale" }] }, build: { position: "top", coreOptions: [{ ids: [9999] }] },
    },
  });
  await pendingSupp;
  assert.equal(state.liveRecommendations.has(target.key), false);

  // 场景 C：按需模块加载失败时收敛 pending 状态并重绘，不卡死占位文案。
  const stateC = {
    live: data, liveGameGeneration: 5,
    liveRecommendations: new Map(), liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(), liveRecommendationFailures: new Map(),
  };
  const rendersC = [];
  const functionsC = compile(source, [
    "ensureLiveRecommendations", "hasUsableLiveRecommendations", "liveRecommendationFlightActive",
  ], {
    state: stateC, URLSearchParams, setTimeout,
    globalThis: {
      deepLegendsSections: { load: () => Promise.reject(new Error("chunk failed")) },
    },
    liveRecommendationTarget: () => target,
    liveRecommendationRoster: () => null,
    newLiveRecommendationTraceId: () => "trace-t30-chunk",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop, ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop, renderLive: r => rendersC.push(r),
    api: async () => ({
      recommendations: {
        resolvedPosition: "top", detailsPending: true,
        hero: { winRate: 52.5 },
        runes: { opgg: [firstRune] },
        build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
      },
    }),
  });
  await functionsC.ensureLiveRecommendations(data);
  await new Promise(setImmediate);
  const settledC = stateC.liveRecommendations.get(target.key);
  assert.equal(settledC.runes.opgg[0], firstRune);
  assert.equal(settledC.detailsPending, false);
  assert.equal(settledC.build.itemChainStatus, "unavailable");
  assert.ok(rendersC.length >= 2);
});

test("T30 pending 渲染占位在增量补齐前后平滑切换，不闪烁不错误显示无样本", () => {
  const payload = {
    resolvedPosition: "top", hasCounters: true, hasItemDepths: true, detailsPending: true,
    positions: [{ position: "top", roleRate: 80, play: 500 }],
    hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
    build: {
      position: "top", itemChainStatus: "pending",
      coreOptions: [{ ids: [3040, 3157, 3089] }],
      fourthOptions: [], fifthOptions: [], sixthOptions: [],
    },
  };
  const data = { phase: "ChampSelect", gameMode: "CLASSIC", mapId: 11, queueId: 420 };
  const self = { isCurrent: true, championId: 13, championName: "瑞兹", position: "top" };
  const state = { live: data, items: { items: [] } };
  const functions = compile(source, [
    "renderChampionRecommendationHeader", "renderBuildRecommendation",
  ], {
    state,
    LIVE_CORE_OPTION_LIMIT: 15,
    escapeHTML: v => String(v ?? ""),
    liveRecommendationChampionId: () => 13,
    liveRecommendationTarget: () => ({ key: "k", championId: 13, position: "top" }),
    liveRecommendationsFor: () => payload,
    livePositionValue: v => v || "",
    livePositionDisplay: v => v || "",
    positionLabel: v => v || "",
    positionIcon: () => "",
    iconFigure: () => "<img/>",
    percent: v => `${v}%`,
    number: v => String(v),
    rate: v => `${v}%`,
    championDisplayName: id => `英雄${id}`,
    liveAugmentRecommendationSource: () => "",
    gradeBadge: () => "",
    recommendationCapabilities: () => ({ hasRunes: true, hasAugments: false, hasCounters: true, hasItemDepths: true }),
    recommendationEmptyPanel: () => "",
    renderConfigOption: opt => `<div class="opt">${(opt.ids || []).join("-")}</div>`,
    renderDepthStats: () => "",
    renderCoreStats: () => "",
    renderSkillPlan: () => "",
    renderRecommendationStats: () => "",
    buildItemSetPayload: () => ({ blocks: [{ type: "核心装", items: [{ id: 3040 }] }] }),
  });

  // 1. pending 阶段：展示“正在补充对线数据…”与“正在补充第四件/第五件推荐…”，不闪现“暂无对线样本”。
  const pendingHeader = functions.renderChampionRecommendationHeader(payload.hero, self, data);
  assert.match(pendingHeader, /正在补充对线数据/);
  assert.doesNotMatch(pendingHeader, /该位置暂无对线样本/);
  const pendingBuild = functions.renderBuildRecommendation(payload.build, self, [], data);
  assert.match(pendingBuild, /正在补充第四件推荐/);
  assert.match(pendingBuild, /正在补充第五件推荐/);

  // 2. 增量到达后：渲染出真实对位与第四/五件出装。
  payload.detailsPending = false;
  payload.hero.strongAgainst = [{ championId: 24, championName: "贾克斯", winRate: 56.4, games: 410 }];
  payload.hero.weakAgainst = [{ championId: 122, championName: "德莱厄斯", winRate: 43.2, games: 320 }];
  payload.build.itemChainStatus = "ready";
  payload.build.fourthOptions = [{ ids: [3157] }];
  payload.build.fifthOptions = [{ ids: [3089] }];

  const readyHeader = functions.renderChampionRecommendationHeader(payload.hero, self, data);
  assert.match(readyHeader, /贾克斯/);
  assert.match(readyHeader, /德莱厄斯/);
  assert.doesNotMatch(readyHeader, /正在补充对线数据/);
  const readyBuild = functions.renderBuildRecommendation(payload.build, self, [], data);
  assert.match(readyBuild, /3157/);
  assert.match(readyBuild, /3089/);
  assert.doesNotMatch(readyBuild, /正在补充第四件推荐/);
});

test("T30 增量期间不盖 loading 遮罩，且空增量不倒退已有 QQ101 后续装备", () => {
  const target = { key: "13:top" };
  const state = {
    liveRecommendationFlights: new Map(),
    liveRecommendationSupplementFlights: new Map([["1:13:top", Date.now()]]),
  };
  const functions = compile(source, [
    "recommendationPanelBusy", "liveRecommendationFlightActive",
  ], { state });

  const previous = {
    traceId: "t1", recommendationKey: "13:top", detailsPending: true,
    runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
    hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
    build: {
      position: "top", itemSource: "QQ101", itemWindow: "国服 16.17", itemChainStatus: "ready",
      coreOptions: [{ ids: [3040] }],
      fourthOptions: [{ ids: [3157] }], fifthOptions: [{ ids: [3089] }], sixthOptions: [{ ids: [3135] }],
      fourthSample: 100, fifthSample: 80, sixthSample: 60,
    },
  };
  assert.equal(functions.recommendationPanelBusy("runes", target, previous), false);
  assert.equal(functions.recommendationPanelBusy("build", target, previous), false);

  const merged = specialistModule.mergeRecommendationSupplement(previous, {
    detailsPending: false,
    hero: { strongAgainst: [{ championId: 24, championName: "贾克斯" }], weakAgainst: [] },
    runes: { opgg: [] },
    build: { position: "top", itemChainStatus: "unavailable", fourthOptions: [], fifthOptions: [], sixthOptions: [] },
  });
  assert.equal(merged.runes.opgg.length, 1);
  assert.equal(merged.build.fourthOptions[0].ids[0], 3157);
  assert.equal(merged.build.itemSource, "QQ101");
  assert.equal(merged.build.itemChainStatus, "ready");
  assert.equal(merged.hero.strongAgainst[0].championId, 24);
});

test("T30 返工1：第 2 次 supplement 仍然 pending 时强制收敛，不再卡死也不无限重试", async () => {
  const data = { gameMode: "CLASSIC", mapId: 11, queueId: 420, phase: "ChampSelect" };
  const target = {
    key: "13:top:CLASSIC:420:emerald_plus", championId: 13, clientPosition: "top", position: "top",
    gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus",
  };
  const state = {
    live: data, liveGameGeneration: 7,
    liveRecommendations: new Map([[target.key, {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
      hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    }]]),
    liveRecommendationSupplementFlights: new Map(),
  };
  const timers = [];
  const requests = [];
  const renders = [];
  const customSandbox = {
    URLSearchParams, Date, Number, String, Array, Map, Set, Object, Error, Promise,
    setTimeout: (fn, delay) => { const id = timers.length + 1; timers.push({ id, fn, delay, cleared: false }); return id; },
    clearTimeout: (id) => { const t = timers.find(x => x.id === id); if (t) t.cleared = true; },
    deepLegendsSections: { register: () => {} },
  };
  customSandbox.window = customSandbox;
  customSandbox.globalThis = customSandbox;
  vm.runInNewContext(specialistSource, customSandbox, { filename: "live-specialist-runes.js" });
  const mod = customSandbox.deepLegendsSpecialistRunes;
  const api = (url, options, key) => new Promise((resolve, reject) => {
    requests.push({ url: new URL(url, "http://fixture.invalid"), options, key, resolve, reject });
  });
  const usable = r => Boolean(r && (r.runes?.opgg?.length || r.build?.coreOptions?.length));
  const deps = { state, api, usable, target: () => target, render: r => renders.push(r) };

  const p0 = mod.supplementRecommendation(target, new URLSearchParams({ championId: "13", position: "top" }), 7, deps, 0);
  assert.equal(requests.length, 1);
  // 第 1 次 supplement 仍然 pending -> 保持 pending 并调度 600ms 重试。
  requests[0].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
      runes: { opgg: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await p0;
  assert.equal(state.liveRecommendations.get(target.key).detailsPending, true);
  assert.equal(timers.length, 1);
  assert.equal(timers[0].delay, 600);

  // 触发第 2 次 supplement：依然返回 detailsPending: true -> 必须立即收敛！
  timers[0].fn();
  assert.equal(requests.length, 2);
  requests[1].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      hero: { winRate: 52.5, strongAgainst: [], weakAgainst: [] },
      runes: { opgg: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await new Promise(setImmediate);

  const settled = state.liveRecommendations.get(target.key);
  assert.equal(settled.detailsPending, false);
  assert.equal(settled.build.itemChainStatus, "unavailable");
  assert.equal(settled.runes.opgg.length, 1, "收敛后不能丢失已有符文");
  assert.equal(requests.length, 2, "达到上限后不再发第 3 次请求");
  assert.equal(timers.length, 1, "达到上限后不再排新定时器");
  assert.equal(state.liveRecommendationSupplementFlights.size, 0);
  assert.ok(renders.length >= 2);
});

test("T30 返工1：补齐期间切英雄跳过、切英雄再切回、同局取消与换局均收敛不卡死", async () => {
  const heroA = { key: "13:top:CLASSIC:420:emerald_plus", championId: 13, position: "top", gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus" };
  const heroB = { key: "24:top:CLASSIC:420:emerald_plus", championId: 24, position: "top", gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus" };
  let currentTarget = heroA;

  const timers = [];
  const clearedTimers = [];
  const customSandbox = {
    URLSearchParams, Date, Number, String, Array, Map, Set, Object, Error, Promise,
    setTimeout: (fn, delay) => { const id = timers.length + 1; timers.push({ id, fn, delay }); return id; },
    clearTimeout: (id) => { if (id) clearedTimers.push(id); },
    deepLegendsSections: { register: () => {} },
  };
  customSandbox.window = customSandbox;
  customSandbox.globalThis = customSandbox;
  vm.runInNewContext(specialistSource, customSandbox, { filename: "live-specialist-runes.js" });
  const mod = customSandbox.deepLegendsSpecialistRunes;

  const state = {
    live: { phase: "ChampSelect", gameMode: "CLASSIC", mapId: 11, queueId: 420 },
    liveGameGeneration: 10,
    controllers: new Map(),
    liveRecommendations: new Map([[heroA.key, {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    }]]),
    liveRecommendationFlights: new Map(),
    liveRecommendationSupplementFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationRosters: new Map(),
  };
  const requests = [];
  const aborted = [];
  const api = (url, options, key) => {
    state.controllers.set(key, { abort: () => aborted.push(key) });
    return new Promise((resolve, reject) => {
      requests.push({ url: new URL(url, "http://fixture.invalid"), options, key, resolve, reject });
    });
  };
  const usable = r => Boolean(r && (r.runes?.opgg?.length || r.build?.coreOptions?.length));
  const noop = () => {};
  const deps = { state, api, usable, target: () => currentTarget, render: noop };

  // 1. 英雄 A 收到 detailsPending:true 并排定 600ms 重试；600ms 触发前玩家切去英雄 B。
  const pA = mod.supplementRecommendation(heroA, new URLSearchParams({ championId: "13", position: "top" }), 10, deps, 0);
  requests[0].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await pA;
  currentTarget = heroB;
  timers[0].fn();
  // 因切英雄被跳过：英雄 A 必须立刻收敛为 detailsPending:false / unavailable，切回后不会卡死！
  assert.equal(state.liveRecommendations.get(heroA.key).detailsPending, false);
  assert.equal(state.liveRecommendations.get(heroA.key).build.itemChainStatus, "unavailable");
  assert.equal(requests.length, 1);

  // 2. 切回英雄 A 时若缓存因故仍为 detailsPending:true，ensureLiveRecommendations 命中缓存时自动补发 supplement。
  currentTarget = heroA;
  state.liveRecommendations.set(heroA.key, {
    resolvedPosition: "top", detailsPending: true,
    runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
    build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
  });
  const funcs = compile(source, [
    "ensureLiveRecommendations", "hasUsableLiveRecommendations", "liveRecommendationFlightActive", "resetLiveGameScopedState",
  ], {
    state, URLSearchParams, setTimeout: customSandbox.setTimeout, clearTimeout: customSandbox.clearTimeout,
    globalThis: { deepLegendsSpecialistRunes: mod },
    liveRecommendationTarget: () => currentTarget,
    liveRecommendationRoster: () => null,
    newLiveRecommendationTraceId: () => "trace-reenter",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop, ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop, clearRuneStarterRetries: noop, renderLive: noop, api,
  });
  await funcs.ensureLiveRecommendations(state.live);
  assert.equal(requests.length, 2);
  assert.equal(requests[1].url.searchParams.get("supplement"), "1");

  // 3. 同局 supplement 被 RequestCancelled 取消：必须收敛 pending。
  const cancelErr = Object.assign(new Error("cancelled"), { name: "RequestCancelled" });
  requests[1].reject(cancelErr);
  await new Promise(setImmediate);
  assert.equal(state.liveRecommendations.get(heroA.key).detailsPending, false);
  assert.equal(state.liveRecommendations.get(heroA.key).build.itemChainStatus, "unavailable");

  // 4. 换局 resetLiveGameScopedState：同步 abort 在途 supplement、清理挂起 timer 并清空 map。
  state.liveRecommendations.set(heroA.key, {
    resolvedPosition: "top", detailsPending: true,
    runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
    build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
  });
  const pReset = mod.supplementRecommendation(heroA, new URLSearchParams({ championId: "13", position: "top" }), 10, deps, 0);
  assert.equal(requests.length, 3);
  state.liveRecommendationSupplementFlights.get(`10:${heroA.key}`).timer = 999;
  funcs.resetLiveGameScopedState();
  assert.ok(aborted.includes(`live-recommendations-supplement:${heroA.key}`), "换局必须 abort 在途 supplement");
  assert.ok(clearedTimers.includes(999), "换局必须 clearTimeout 挂起的重试定时器");
  assert.equal(state.liveRecommendationSupplementFlights.size, 0, "换局必须清空 liveRecommendationSupplementFlights");
  requests[2].reject(cancelErr);
  await pReset;
});

test("T30 返工1：ensureProRunes 守卫、分阶段样本兜底与冷门分路自动回退携带 resolvedPosition", async () => {
  // 1. ensureProRunes 按需加载期间同局换英雄不发旧请求；跨局失败不污染新局缓存。
  let activeChampId = 13;
  let resolveLoad, rejectLoad;
  const createdProCalls = [];
  const statePro = {
    live: { phase: "ChampSelect", gameMode: "CLASSIC", mapId: 11 },
    liveGameGeneration: 1,
    proRunes: new Map(),
    proRuneFlights: new Map(),
  };
  const win1 = {
    deepLegendsSpecialistRunes: {},
    deepLegendsSections: {
      load: () => new Promise((res) => { resolveLoad = res; }),
    },
  };
  const proFuncs1 = compile(source, ["ensureProRunes"], {
    state: statePro,
    requestProRunes: null,
    window: win1,
    proRequestTarget: () => ({ key: `${activeChampId}:mid`, championId: activeChampId, position: "mid" }),
    noteChampSelectReady: () => {}, api: () => {}, retainRuneStarterItems: () => {},
    ensurePerks: () => {}, ensureItems: () => {}, renderLive: () => {},
  });
  const pSwitch = proFuncs1.ensureProRunes(statePro.live);
  activeChampId = 24; // 同局换英雄
  win1.deepLegendsSpecialistRunes.createPro = () => (d, f) => createdProCalls.push({ d, f });
  resolveLoad();
  await pSwitch;
  assert.equal(createdProCalls.length, 0, "按需加载期间同局换英雄后，旧调用醒来不得发起旧英雄请求");

  const statePro2 = {
    live: { phase: "ChampSelect", gameMode: "CLASSIC", mapId: 11 },
    liveGameGeneration: 2,
    proRunes: new Map(),
    proRuneFlights: new Map(),
  };
  const proFuncs2 = compile(source, ["ensureProRunes"], {
    state: statePro2,
    requestProRunes: null,
    window: {
      deepLegendsSpecialistRunes: {},
      deepLegendsSections: { load: () => new Promise((_, rej) => { rejectLoad = rej; }) },
    },
    proRequestTarget: () => ({ key: "13:mid", championId: 13, position: "mid" }),
    noteChampSelectReady: () => {}, api: () => {}, retainRuneStarterItems: () => {},
    ensurePerks: () => {}, ensureItems: () => {}, renderLive: () => {},
  });
  const pCrossGameFail = proFuncs2.ensureProRunes(statePro2.live);
  statePro2.liveGameGeneration = 3; // 跨局
  rejectLoad(new Error("chunk failed"));
  await pCrossGameFail;
  assert.equal(statePro2.proRunes.size, 0, "跨局加载失败不得把旧局错误态写进新局 proRunes");

  // 2. mergeRecommendationSupplement 分阶段独立保留样本和元信息。
  const partialMerged = specialistModule.mergeRecommendationSupplement(
    {
      detailsPending: true,
      build: {
        position: "mid", itemSource: "QQ101", itemWindow: "国服 16.17", itemChainStatus: "ready",
        fourthOptions: [{ ids: [3157] }], fifthOptions: [{ ids: [3089] }], sixthOptions: [{ ids: [3135] }],
        fourthSample: 100, fifthSample: 80, sixthSample: 60,
      },
    },
    {
      detailsPending: false,
      build: {
        position: "mid", itemSource: "OP.GG", itemWindow: "当前版本", itemChainStatus: "ready",
        fourthOptions: [{ ids: [3116] }], fifthOptions: [], sixthOptions: [],
        fourthSample: 500, fifthSample: 0, sixthSample: 0,
      },
    },
  );
  assert.equal(partialMerged.build.fourthOptions[0].ids[0], 3116);
  assert.equal(partialMerged.build.fourthSample, 500);
  assert.equal(partialMerged.build.fifthOptions[0].ids[0], 3089);
  assert.equal(partialMerged.build.fifthSample, 80, "新包第五件为空时必须保留旧第五件样本数");
  assert.equal(partialMerged.build.sixthSample, 60, "新包第六件为空时必须保留旧第六件样本数");

  const fifthOnlyFallback = specialistModule.mergeRecommendationSupplement(
    {
      detailsPending: true,
      build: {
        position: "mid", itemSource: "QQ101", itemWindow: "国服 16.17", itemChainStatus: "ready",
        fourthOptions: [], fifthOptions: [{ ids: [3089] }], sixthOptions: [],
        fifthSample: 77,
      },
    },
    {
      detailsPending: false,
      build: {
        position: "mid", itemChainStatus: "unavailable",
        fourthOptions: [], fifthOptions: [], sixthOptions: [],
      },
    },
  );
  assert.equal(fifthOnlyFallback.build.fifthSample, 77);
  assert.equal(fifthOnlyFallback.build.itemSource, "QQ101");
  assert.equal(fifthOnlyFallback.build.itemChainStatus, "ready");

  // 3. 冷门分路（非 other，如 support）自动回退到 mid 时，supplement 携带 resolvedPosition=mid；
  // 若用户手动覆盖了 positionOverride，则尊重手动覆盖。
  const suppQueries = [];
  const statePos = {
    live: { phase: "ChampSelect" },
    liveGameGeneration: 1,
    liveRecommendations: new Map([
      ["13:support", { resolvedPosition: "mid", detailsPending: true, runes: { opgg: [{ key: "opgg" }] } }],
      ["13:top-override", { resolvedPosition: "mid", detailsPending: true, runes: { opgg: [{ key: "opgg" }] } }],
    ]),
    liveRecommendationSupplementFlights: new Map(),
  };
  const posApi = async (url) => {
    suppQueries.push(new URL(url, "http://fixture.invalid"));
    return { recommendations: { detailsPending: false, runes: { opgg: [{ key: "opgg" }] } } };
  };
  await specialistModule.supplementRecommendation(
    { key: "13:support", championId: 13, position: "support", positionOverride: "" },
    new URLSearchParams({ championId: "13", position: "support" }),
    1,
    { state: statePos, api: posApi, usable: () => true, target: () => ({ key: "13:support" }), render: () => {} },
  );
  assert.equal(suppQueries[0].searchParams.get("position"), "mid");

  await specialistModule.supplementRecommendation(
    { key: "13:top-override", championId: 13, position: "top", positionOverride: "top" },
    new URLSearchParams({ championId: "13", position: "top" }),
    1,
    { state: statePos, api: posApi, usable: () => true, target: () => ({ key: "13:top-override" }), render: () => {} },
  );
  assert.equal(suppQueries[1].searchParams.get("position"), "top");
});

test("T30 返工2：disposeGameplay 清理 supplement 定时器、回调守卫 destroyed、refresh=true 清理旧 flight", async () => {
  const timers = [];
  const clearedTimers = [];
  const sandbox = {
    URLSearchParams, Date, Number, String, Array, Map, Set, Object, Error, Promise,
    setTimeout: (fn, delay) => { const id = timers.length + 1; timers.push({ id, fn, delay }); return id; },
    clearTimeout: (id) => { if (id) clearedTimers.push(id); },
    deepLegendsSections: { register: () => {} },
  };
  sandbox.window = sandbox;
  sandbox.globalThis = sandbox;
  vm.runInNewContext(specialistSource, sandbox, { filename: "live-specialist-runes.js" });
  const mod = sandbox.deepLegendsSpecialistRunes;

  const target = {
    key: "13:top:CLASSIC:420:emerald_plus", championId: 13, position: "top",
    gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus",
  };
  const requests = [];
  const aborted = [];
  let renderCalls = 0;
  const state = {
    destroyed: false,
    tabs: [],
    overlay: [],
    live: { phase: "ChampSelect", gameMode: "CLASSIC", mapId: 11, queueId: 420 },
    liveGameGeneration: 7,
    controllers: new Map(),
    seasonProgressRefreshes: new Map(),
    liveRecommendations: new Map([[target.key, {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    }]]),
    liveRecommendationFlights: new Map(),
    liveRecommendationSupplementFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationRosters: new Map(),
    liveRecommendationScopes: new Map(),
  };
  const api = (url, options, key) => {
    state.controllers.set(key, { abort: () => aborted.push(key) });
    return new Promise((resolve, reject) => {
      requests.push({ url: new URL(url, "http://fixture.invalid"), options, key, resolve, reject });
    });
  };
  const noop = () => {};
  const funcs = compile(source, [
    "ensureLiveRecommendations", "hasUsableLiveRecommendations", "liveRecommendationFlightActive", "disposeGameplay",
  ], {
    state, URLSearchParams, Date,
    setTimeout: sandbox.setTimeout, clearTimeout: sandbox.clearTimeout, clearInterval: noop,
    globalThis: { deepLegendsSpecialistRunes: mod, deepLegendsHistoryRecovery: { cancelAll: noop } },
    document: { removeEventListener: noop },
    playerDurationTimer: 0, beaconPollTimer: 0, playerGroupOpenTimer: 0, playerGroupCloseTimer: 0,
    closePlayerGroupOnOutsidePointer: noop, flushLiveRenderRebuild: noop, flushLiveProgressApply: noop,
    liveRecommendationTarget: () => target,
    liveRecommendationRoster: () => null,
    newLiveRecommendationTraceId: () => "trace-r2",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop,
    noteChampSelectReady: noop, ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    ensureSpecialistRunes: noop,
    renderLive: () => { renderCalls++; },
    api,
  });

  // 1. 先进入挂起的 600ms supplement 重试，再触发同局强制刷新（refresh=true）。
  const deps = { state, api, target: () => target, render: () => { renderCalls++; } };
  const pOld = mod.supplementRecommendation(target, new URLSearchParams({ championId: "13", position: "top" }), 7, deps, 0);
  requests[0].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await pOld;
  assert.equal(timers.length, 1);
  assert.equal(state.liveRecommendationSupplementFlights.size, 1);

  // 强制刷新：必须清掉旧 flight、clearTimeout 旧重试定时器，且中止同 targetKey 旧 supplement 控制器。
  const pRefresh = funcs.ensureLiveRecommendations(state.live, true);
  assert.ok(clearedTimers.includes(timers[0].id), "refresh=true 必须 clearTimeout 旧 supplement 定时器");
  assert.ok(aborted.includes(`live-recommendations-supplement:${target.key}`), "refresh=true 必须中止旧 supplement 控制器");
  assert.equal(state.liveRecommendationSupplementFlights.size, 0, "refresh=true 必须清掉旧 supplement flight");

  // 即使旧 600ms 回调被手动唤醒，因为 flightEntry.cancelled=true 也不得发请求或改动缓存。
  timers[0].fn();
  assert.equal(requests.length, 2, "已取消的旧 600ms 回调不得发起请求");
  assert.equal(requests[1].key, `live-recommendations:${target.key}`);

  // 新主请求返回 detailsPending:true，应顺利重新拉起新的 supplement=1（不被旧 flight 拦截）。
  requests[1].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await pRefresh;
  assert.equal(requests.length, 3, "新主请求完成后必须能发起新的 supplement=1");
  assert.equal(requests[2].url.searchParams.get("supplement"), "1");

  // 1.5 在途旧 supplement 被 refresh=true 主动取消后 reject RequestCancelled，不得误把新主请求的 detailsPending 清掉。
  const pRefresh2 = funcs.ensureLiveRecommendations(state.live, true);
  assert.equal(requests.length, 4);
  requests[3].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [{ key: "opgg", selectedPerkIds: [8230] }] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await pRefresh2;
  requests[2].reject(Object.assign(new Error("cancelled"), { name: "RequestCancelled" }));
  await new Promise(setImmediate);
  assert.equal(state.liveRecommendations.get(target.key).detailsPending, true, "被 refresh 取消的旧 supplement catch 不得清空新主请求的 detailsPending");
  assert.equal(requests.length, 5);
  assert.equal(requests[4].url.searchParams.get("supplement"), "1");

  // 让新 supplement 进入 600ms 重试等待态，然后调用 disposeGameplay。
  requests[4].resolve({
    recommendations: {
      resolvedPosition: "top", detailsPending: true,
      runes: { opgg: [] },
      build: { position: "top", itemChainStatus: "pending", coreOptions: [{ ids: [3040] }] },
    },
  });
  await new Promise(setImmediate);
  assert.equal(timers.length, 2);
  const rendersBeforeDispose = renderCalls;

  funcs.disposeGameplay();
  assert.equal(state.destroyed, true);
  assert.ok(clearedTimers.includes(timers[1].id), "disposeGameplay 必须清掉 supplement 定时器");
  assert.equal(state.liveRecommendationSupplementFlights.size, 0, "disposeGameplay 必须清空 supplement flights");

  // 即使 600ms 回调在 destroyed 后被触发，必须直接退出，不发新请求也不渲染。
  timers[1].fn();
  assert.equal(requests.length, 5, "destroyed 后回调不得发起新请求");
  assert.equal(renderCalls, rendersBeforeDispose, "destroyed 后回调不得触发渲染");
});
