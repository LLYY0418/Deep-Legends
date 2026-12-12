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
