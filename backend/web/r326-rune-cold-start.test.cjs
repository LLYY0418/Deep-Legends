"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const { compile } = require("./r188-harness.cjs");

const source = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const specialistSource = fs.readFileSync(path.join(__dirname, "live-specialist-runes.js"), "utf8");

test("R326 练习模式并行请求推荐和绝活哥，先显示首批符文再补全", async () => {
  const data = { gameMode: "PRACTICETOOL", mapId: 11 };
  const target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    gameMode: data.gameMode, mapId: data.mapId, queueId: 3140, tier: "emerald_plus", spellKey: "4-11",
  };
  const state = {
    live: data, liveRecommendations: new Map(), liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(), liveRecommendationFailures: new Map(),
    specialistRunes: new Map(), specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
  };
  const requests = [];
  const renders = [];
  const noop = () => {};
  let now = 10_000;
  const clock = { now: () => now };
  let finishLoading;
  const loads = [];
  const browser = {
    deepLegendsSections: {
      load: name => {
        loads.push(name);
        return new Promise(resolve => {
          finishLoading = () => {
            Function("window", "Date", specialistSource)(browser, clock);
            resolve();
          };
        });
      },
      register: () => {},
    },
  };
  const functions = compile(source, [
    "ensureLiveRecommendations", "recommendationQueueHasTopPlayers", "specialistPosition",
    "specialistRequestTarget", "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
    "specialistRuneFailure",
  ], {
    state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined, liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => state.liveRecommendations.get(target.key),
    liveRecommendationRoster: () => null, liveRecommendationFlightActive: () => false,
    hasUsableLiveRecommendations: value => Boolean(value?.build), newLiveRecommendationTraceId: () => "trace",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop, noteChampSelectReady: noop,
    recordSpecialistRuneClientSkip: noop,
    ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    renderLive: reason => renders.push(reason),
    api: url => new Promise(resolve => requests.push({ url: new URL(url, "http://fixture.invalid"), resolve })),
  });
  assert.equal(functions.recommendationQueueHasTopPlayers(data), true);
  assert.equal(functions.recommendationQueueHasTopPlayers({ ...data, mapId: 12 }), false);
  const recommendation = functions.ensureLiveRecommendations(data);
  assert.deepEqual(loads, ["live-specialist-runes"]);
  assert.deepEqual(requests.map(row => row.url.pathname), ["/api/gameplay/recommendations"]);
  finishLoading();
  await new Promise(setImmediate);
  assert.deepEqual(requests.map(row => row.url.pathname), [
    "/api/gameplay/recommendations", "/api/gameplay/specialist-runes",
  ]);
  assert.equal(requests[1].url.searchParams.get("resolvePosition"), "1");
  assert.equal(requests[1].url.searchParams.get("position"), "other");

  // A recommendation arriving before the specialist result still shares the request.
  requests[0].resolve({ recommendations: { resolvedPosition: "top", hasTopPlayers: true, build: {} } });
  await recommendation;
  assert.equal(requests.length, 2);
  const first = { key: "specialist-preview-0-0", title: "fixture", playedAt: 123, position: "top", selectedPerkIDs: [8005] };
  requests[1].resolve({ position: "top", pending: true, runes: [first] });
  await new Promise(setImmediate);
  assert.equal(state.specialistRunes.get("13:top")[0], first);
  assert.equal(requests[2].url.searchParams.get("complete"), "1");
  assert.equal(requests[2].url.searchParams.get("position"), "top");
  state.selectedRecommendation = first.key;

  requests[2].resolve({ position: "top", reason: "upstream-timeout", runes: [] });
  await new Promise(setImmediate);
  assert.equal(state.specialistRunes.get("13:top")[0], first);
  await functions.ensureSpecialistRunes(data);
  assert.equal(requests.length, 3);
  now += 60_001;
  const completion = functions.ensureSpecialistRunes(data);
  assert.equal(requests[3].url.searchParams.get("complete"), "1");

  const full = { ...first, key: "specialist-0", opponentTier: "DIAMOND" };
  requests[3].resolve({ position: "top", pending: false, runes: [full] });
  await completion;
  assert.equal(state.specialistRunes.get("13:top")[0], full);
  assert.equal(state.selectedRecommendation, full.key);
  assert.equal(state.specialistRuneFlights.size, 0);
  assert.ok(renders.includes("rune"));
});

test("R326 明确位置请求作废同英雄 auto 在途请求，乱序 preview 与失败不覆盖完整缓存", async () => {
  const data = { gameMode: "CLASSIC", mapId: 11 };
  let target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    positionOverride: "", gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus", spellKey: "4-12",
  };
  let now = 20_000;
  const clock = { now: () => now };
  const aborted = [];
  const controllers = new Map();
  const state = {
    live: data, liveGameGeneration: 1, riotKeyGeneration: 1,
    liveRecommendations: new Map(), specialistRunes: new Map(),
    specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
    controllers,
  };
  const requests = [];
  const noop = () => {};
  const browser = { deepLegendsSections: { register: noop } };
  Function("window", "Date", specialistSource)(browser, clock);
  const functions = compile(source, [
    "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
    "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive", "specialistRuneFailure",
  ], {
    state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined,
    liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => state.liveRecommendations.get("build"),
    noteChampSelectReady: noop, recordSpecialistRuneClientSkip: noop,
    ensurePerks: noop, renderLive: noop,
    api: (url, _options, controllerKey) => {
      controllers.set(controllerKey, { abort: () => aborted.push(controllerKey) });
      return new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), controllerKey, resolve, reject }));
    },
  });

  // 1. 先发出 auto 请求（位置未知）
  const autoReq = functions.ensureSpecialistRunes(data);
  await new Promise(setImmediate);
  assert.equal(requests.length, 1);
  assert.equal(state.specialistRuneFlights.has("13:auto:emerald_plus"), true);

  // 2. LCU 更新 clientPosition 为明确分路 top，发出明确位置请求并作废同英雄 auto 在途请求
  target = { ...target, clientPosition: "top", position: "top" };
  const explicitReq = functions.ensureSpecialistRunes(data);
  await new Promise(setImmediate);
  assert.equal(requests.length, 2);
  assert.deepEqual(aborted, ["live-specialist-runes:13:auto:emerald_plus"]);
  assert.equal(state.specialistRuneFlights.has("13:auto:emerald_plus"), false);
  assert.equal(state.specialistRuneFlights.has("13:top"), true);

  // 3. 明确位置先返回完整符文，滞后的 auto 再返回 preview，不能覆盖完整缓存也不应发 complete=1
  const full = { key: "specialist-0", title: "完整绝活哥", playedAt: 456, position: "top", selectedPerkIDs: [8005], opponentTier: "MASTER" };
  const stalePreview = { key: "specialist-preview-0-0", title: "旧预览", playedAt: 123, position: "top", selectedPerkIDs: [8005] };
  requests[1].resolve({ position: "top", pending: false, runes: [full] });
  await explicitReq;
  assert.equal(state.specialistRunes.get("13:top")[0], full);

  requests[0].resolve({ position: "top", pending: true, runes: [stalePreview] });
  await autoReq;
  assert.equal(state.specialistRunes.get("13:top")[0], full);
  assert.equal(requests.length, 2);

  // 4. 即使已有完整缓存被并发请求撞上，后到达的 preview 或失败结果也不能删除/覆盖完整缓存
  const direct = browser.deepLegendsSpecialistRunes.create({
    state, specialistRequestTarget: () => ({ ...target, key: "13:top" }),
    recommendationQueueHasTopPlayers: () => true, recordSpecialistRuneClientSkip: noop,
    liveRecommendationsFor: () => null, noteChampSelectReady: noop,
    specialistRuneFlightActive: functions.specialistRuneFlightActive,
    specialistRuneTargetFlightActive: functions.specialistRuneTargetFlightActive,
    specialistRuneFailure: functions.specialistRuneFailure,
    renderLive: noop, retainRuneStarterItems: functions.retainRuneStarterItems, ensurePerks: noop,
    api: () => new Promise((resolve, reject) => requests.push({ resolve, reject })),
  });
  for (const outcome of [
    { position: "top", pending: true, runes: [stalePreview] },
    { position: "top", reason: "upstream-timeout", runes: [] },
    { position: "top", reason: "no-position-sample", runes: [] },
  ]) {
    state.specialistRunes.delete("13:top");
    state.specialistRuneFailures.clear();
    const race = direct(data);
    // 请求在途期间完整缓存已就绪
    state.specialistRunes.set("13:top", [full]);
    requests.at(-1).resolve(outcome);
    await race;
    assert.deepEqual(state.specialistRunes.get("13:top"), [full], `outcome=${JSON.stringify(outcome)} 不应覆盖完整缓存`);
    assert.equal(state.specialistRuneFailures.has("13:top"), false, `outcome=${JSON.stringify(outcome)} 不应给完整缓存写入失败状态`);
  }
});

test("R326 推荐先返回时绝活哥页签复用 autoKey 在途状态，不闪现空态", () => {
  let now = 30_000;
  const clock = { now: () => now };
  const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140 };
  let target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    positionOverride: "", gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus",
  };
  const payload = { resolvedPosition: "top", runes: { opgg: [] }, hasTopPlayers: true };
  const state = {
    live: data, runeSourceTab: "specialist",
    specialistRunes: new Map(), specialistRuneFailures: new Map(),
    specialistRuneFlights: new Map([["13:auto:emerald_plus", now]]),
  };
  const functions = compile(source, [
    "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
    "specialistRuneFlightActive", "specialistRuneTargetFlightActive", "specialistRuneFailure",
    "renderRuneRecommendations", "renderRuneSourceSection",
  ], {
    state, Date: clock,
    escapeHTML: value => String(value ?? ""),
    positionLabel: value => value,
    livePositionDisplay: value => value,
    liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => payload,
    proRequestTarget: () => null,
    specialistRunesFor: () => [],
    renderSpecialistPlayers: () => "",
    renderRuneChoice: () => "",
    recommendedRuneSpellIDs: () => [],
    renderRuneSpellPair: () => "",
  });

  // 推荐先返回后 specialistRequestTarget.key 已变成 13:top，但 13:auto:emerald_plus 仍在途
  assert.equal(functions.specialistRequestTarget(data).key, "13:top");
  const html = functions.renderRuneRecommendations(data, true);
  assert.match(html, /正在读取韩服绝活哥符文/);
  assert.doesNotMatch(html, /暂无可核验的韩服绝活哥符文/);

  // 手动切换明确位置 override 时，不应借用旧 autoKey 的在途状态
  target = { ...target, position: "mid", positionOverride: "mid" };
  assert.equal(functions.specialistRuneTargetFlightActive(functions.specialistRequestTarget(data), payload, now), false);
});

test("R326 按需加载期间同局换英雄，旧调用醒来不发旧英雄请求", async () => {
  let currentChampionId = 13;
  const makeTarget = (data) => {
    const championId = data?.championId || currentChampionId;
    return {
      key: `build:${championId}`, championId, clientPosition: "top", position: "top",
      positionOverride: "", gameMode: "CLASSIC", mapId: 11, queueId: 420, tier: "emerald_plus",
    };
  };
  const state = {
    live: { championId: 13, gameMode: "CLASSIC", mapId: 11, queueId: 420 },
    liveGameGeneration: 7, riotKeyGeneration: 1,
    liveRecommendations: new Map(), specialistRunes: new Map(),
    specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
  };
  let finishLoading;
  const requests = [];
  const noop = () => {};
  const browser = {
    deepLegendsSections: {
      load: () => new Promise(resolve => {
        finishLoading = () => {
          Function("window", specialistSource)(browser);
          resolve();
        };
      }),
      register: noop,
    },
  };
  const functions = compile(source, [
    "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
    "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive", "specialistRuneFailure",
  ], {
    state, URLSearchParams, window: browser, requestSpecialistRunes: undefined,
    liveRecommendationTarget: makeTarget,
    liveRecommendationsFor: () => null,
    noteChampSelectReady: noop, recordSpecialistRuneClientSkip: noop,
    ensurePerks: noop, renderLive: noop,
    api: async url => {
      requests.push(new URL(url, "http://fixture.invalid"));
      return { position: "top", pending: false, runes: [{ key: "specialist-0", position: "top" }] };
    },
  });

  // 发起英雄 13 的按需加载；加载期间同局换英雄为 103（liveGameGeneration 不变）
  const staleCall = functions.ensureSpecialistRunes(state.live);
  currentChampionId = 103;
  state.live = { championId: 103, gameMode: "CLASSIC", mapId: 11, queueId: 420 };
  finishLoading();
  await staleCall;
  assert.equal(requests.length, 0, "旧英雄调用在换英雄后醒来不得发出请求");

  // 随后为当前英雄 103 发起请求，应正常只请求 103
  await functions.ensureSpecialistRunes(state.live);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].searchParams.get("championId"), "103");
});

test("R326 推荐先返回切到具体分路后，auto 请求无 position 失败能退出 loading 并可重试", async () => {
  const scenarios = [
    {
      name: "riot-key-missing",
      settle: req => req.resolve({ reason: "riot-key-missing", runes: [] }),
      expectedReason: "riot-key-missing",
      expectedPattern: /未配置 Riot Key[\s\S]*data-open-riot-settings/,
      retryable: false,
    },
    {
      name: "upstream-error",
      settle: req => req.resolve({ reason: "upstream-error", runes: [] }),
      expectedReason: "upstream-error",
      expectedPattern: /上游数据异常[\s\S]*data-retry-specialist-runes/,
      retryable: true,
    },
    {
      name: "network-timeout",
      settle: req => req.reject(new Error("timeout")),
      expectedReason: "request-failed",
      expectedPattern: /韩服绝活哥符文读取失败[\s\S]*data-retry-specialist-runes/,
      retryable: true,
    },
  ];

  for (const scenario of scenarios) {
    let now = 40_000;
    const clock = { now: () => now };
    const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140 };
    const target = {
      key: "build", championId: 13, clientPosition: "other", position: "other",
      positionOverride: "", gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus", spellKey: "4-12",
    };
    const state = {
      live: data, runeSourceTab: "specialist", liveGameGeneration: 1, riotKeyGeneration: 1,
      liveRecommendations: new Map(), specialistRunes: new Map(),
      specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
    };
    const requests = [];
    const renders = [];
    const noop = () => {};
    const browser = { deepLegendsSections: { register: noop } };
    Function("window", "Date", specialistSource)(browser, clock);
    const functions = compile(source, [
      "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
      "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
      "specialistRuneTargetFlightActive", "specialistRuneFailure", "specialistRunesFor",
      "renderRuneRecommendations", "renderRuneSourceSection",
    ], {
      state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined,
      escapeHTML: value => String(value ?? ""),
      positionLabel: value => value,
      livePositionDisplay: value => value,
      liveRecommendationTarget: () => target,
      liveRecommendationsFor: () => state.liveRecommendations.get("build"),
      proRequestTarget: () => null,
      renderSpecialistPlayers: items => `<div class="specialist-ok">${items.length}</div>`,
      renderRuneChoice: () => "",
      recommendedRuneSpellIDs: () => [],
      renderRuneSpellPair: () => "",
      noteChampSelectReady: noop, recordSpecialistRuneClientSkip: noop, ensurePerks: noop,
      renderLive: reason => renders.push(reason),
      api: url => new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), resolve, reject })),
    });

    // 1. 位置未知时发起 auto 请求
    const autoReq = functions.ensureSpecialistRunes(data);
    await new Promise(setImmediate);
    assert.equal(requests.length, 1, scenario.name);
    assert.equal(state.specialistRuneFlights.has("13:auto:emerald_plus"), true, scenario.name);

    // 2. 推荐先返回 resolvedPosition=top，当前目标切到 13:top 并沿用 loading 状态
    state.liveRecommendations.set("build", { resolvedPosition: "top", runes: { opgg: [] }, hasTopPlayers: true });
    assert.equal(functions.specialistRequestTarget(data).key, "13:top", scenario.name);
    assert.match(functions.renderRuneRecommendations(data, true), /正在读取韩服绝活哥符文/, scenario.name);
    renders.length = 0;

    // 3. 在途 auto 请求以无 position 失败结束，必须触发 renderLive("rune")、退出 loading 并写入 13:top 失败态
    scenario.settle(requests[0]);
    await autoReq;
    assert.equal(state.specialistRuneFlights.size, 0, scenario.name);
    assert.deepEqual(renders, ["rune"], `${scenario.name}: finally 必须触发 renderLive("rune")`);
    assert.equal(state.specialistRuneFailures.get("13:top")?.reason, scenario.expectedReason, scenario.name);

    const failedHtml = functions.renderRuneRecommendations(data, true);
    assert.doesNotMatch(failedHtml, /正在读取韩服绝活哥符文/, `${scenario.name}: 不得卡在 loading`);
    assert.match(failedHtml, scenario.expectedPattern, scenario.name);

    // 4. 可重试场景下模拟点击重试，应按已知分路 top 重新拉取并恢复
    if (scenario.retryable) {
      state.specialistRuneFailures.delete("13:top");
      state.specialistRunes.delete("13:top");
      const retryReq = functions.ensureSpecialistRunes(data);
      await new Promise(setImmediate);
      assert.equal(requests.length, 2, scenario.name);
      assert.equal(requests[1].url.searchParams.get("position"), "top", scenario.name);
      assert.equal(requests[1].url.searchParams.get("resolvePosition"), null, scenario.name);
      requests[1].resolve({ position: "top", pending: false, runes: [{ key: "specialist-0", position: "top", selectedPerkIDs: [8005] }] });
      await retryReq;
      assert.match(functions.renderRuneRecommendations(data, true), /specialist-ok/, scenario.name);
    }
  }
});

test("R326 auto 请求返回 position-source-unavailable 时按已知分路补拉，成功或失败都退出 loading 且可重试", async () => {
  for (const retrySucceeds of [true, false]) {
    let now = 50_000;
    const clock = { now: () => now };
    const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140 };
    const target = {
      key: "build", championId: 13, clientPosition: "other", position: "other",
      positionOverride: "", gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus", spellKey: "4-12",
    };
    const state = {
      live: data, runeSourceTab: "specialist", liveGameGeneration: 1, riotKeyGeneration: 1,
      liveRecommendations: new Map(), specialistRunes: new Map(),
      specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
    };
    const requests = [];
    const renders = [];
    const noop = () => {};
    const browser = { deepLegendsSections: { register: noop } };
    Function("window", "Date", specialistSource)(browser, clock);
    const functions = compile(source, [
      "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
      "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
      "specialistRuneTargetFlightActive", "specialistRuneFailure", "specialistRunesFor",
      "renderRuneRecommendations", "renderRuneSourceSection",
    ], {
      state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined,
      escapeHTML: value => String(value ?? ""),
      positionLabel: value => value,
      livePositionDisplay: value => value,
      liveRecommendationTarget: () => target,
      liveRecommendationsFor: () => state.liveRecommendations.get("build"),
      proRequestTarget: () => null,
      renderSpecialistPlayers: items => `<div class="specialist-ok">${items.length}</div>`,
      renderRuneChoice: () => "",
      recommendedRuneSpellIDs: () => [],
      renderRuneSpellPair: () => "",
      noteChampSelectReady: noop, recordSpecialistRuneClientSkip: noop, ensurePerks: noop,
      renderLive: reason => renders.push(reason),
      api: url => new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), resolve, reject })),
    });

    const autoReq = functions.ensureSpecialistRunes(data);
    await new Promise(setImmediate);
    assert.equal(requests.length, 1);
    assert.equal(requests[0].url.searchParams.get("resolvePosition"), "1");

    // 推荐先返回 top，随后 auto 请求返回 position-source-unavailable（无 position）
    state.liveRecommendations.set("build", { resolvedPosition: "top", runes: { opgg: [] }, hasTopPlayers: true });
    renders.length = 0;
    requests[0].resolve({ reason: "position-source-unavailable", runes: [] });
    await new Promise(setImmediate);

    // 应自动按已知分路 top 补拉一次（不再带 resolvePosition=1）
    assert.equal(requests.length, 2);
    assert.equal(requests[1].url.searchParams.get("position"), "top");
    assert.equal(requests[1].url.searchParams.get("resolvePosition"), null);

    if (retrySucceeds) {
      requests[1].resolve({ position: "top", pending: false, runes: [{ key: "specialist-0", position: "top", selectedPerkIDs: [8005] }] });
      await autoReq;
      assert.equal(state.specialistRuneFlights.size, 0);
      assert.ok(renders.includes("rune"));
      const html = functions.renderRuneRecommendations(data, true);
      assert.doesNotMatch(html, /正在读取韩服绝活哥符文/);
      assert.match(html, /specialist-ok/);
    } else {
      requests[1].resolve({ reason: "upstream-timeout", runes: [] });
      await autoReq;
      assert.equal(state.specialistRuneFlights.size, 0);
      assert.ok(renders.includes("rune"));
      assert.equal(state.specialistRuneFailures.get("13:top")?.reason, "upstream-timeout");
      const html = functions.renderRuneRecommendations(data, true);
      assert.doesNotMatch(html, /正在读取韩服绝活哥符文/);
      assert.match(html, /韩服接口响应超时[\s\S]*data-retry-specialist-runes/);

      // 用户点击重试后按 top 拉取成功
      state.specialistRuneFailures.delete("13:top");
      state.specialistRunes.delete("13:top");
      const retryReq = functions.ensureSpecialistRunes(data);
      await new Promise(setImmediate);
      assert.equal(requests.length, 3);
      assert.equal(requests[2].url.searchParams.get("position"), "top");
      requests[2].resolve({ position: "top", pending: false, runes: [{ key: "specialist-0", position: "top", selectedPerkIDs: [8005] }] });
      await retryReq;
      assert.match(functions.renderRuneRecommendations(data, true), /specialist-ok/);
    }
  }
});

test("R326 手动 override 分路后，未作废的旧 auto 失败不得污染新分路或误触发渲染", async () => {
  let now = 60_000;
  const clock = { now: () => now };
  const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140 };
  let target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    positionOverride: "", gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus",
  };
  const state = {
    live: data, liveGameGeneration: 1, riotKeyGeneration: 1,
    liveRecommendations: new Map([["build", { resolvedPosition: "top", hasTopPlayers: true }]]),
    specialistRunes: new Map(), specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
  };
  const requests = [];
  const renders = [];
  const noop = () => {};
  const browser = { deepLegendsSections: { register: noop } };
  Function("window", "Date", specialistSource)(browser, clock);
  const direct = browser.deepLegendsSpecialistRunes.create({
    state,
    specialistRequestTarget: () => ({
      ...target,
      key: target.positionOverride ? `${target.championId}:${target.positionOverride}` : `${target.championId}:auto:${target.tier}`,
    }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: noop,
    liveRecommendationsFor: () => null,
    noteChampSelectReady: noop,
    specialistRuneFlightActive: key => state.specialistRuneFlights.has(key),
    specialistRuneTargetFlightActive: () => false,
    specialistRuneFailure: v => v || null,
    renderLive: reason => renders.push(reason),
    retainRuneStarterItems: noop,
    ensurePerks: noop,
    api: url => new Promise((resolve, reject) => requests.push({ url, resolve, reject })),
  });

  const autoReq = direct(data);
  await new Promise(setImmediate);
  renders.length = 0;

  // 用户手动切到 mid（带 positionOverride）
  target = { ...target, position: "mid", positionOverride: "mid" };
  requests[0].reject(new Error("timeout"));
  await autoReq;
  assert.equal(state.specialistRuneFailures.has("13:mid"), false);
  assert.deepEqual(renders, []);
});

test("R326 auto 返回 position-source-unavailable 且无已知分路时不补拉、不卡 loading 也不空白", async () => {
  let now = 70_000;
  const clock = { now: () => now };
  const data = { gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140 };
  const target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    positionOverride: "", gameMode: "PRACTICETOOL", mapId: 11, queueId: 3140, tier: "emerald_plus", spellKey: "4-12",
  };
  const state = {
    live: data, runeSourceTab: "specialist", liveGameGeneration: 1, riotKeyGeneration: 1,
    liveRecommendations: new Map(), specialistRunes: new Map(),
    specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
  };
  const requests = [];
  const renders = [];
  const noop = () => {};
  const browser = { deepLegendsSections: { register: noop } };
  Function("window", "Date", specialistSource)(browser, clock);
  const functions = compile(source, [
    "recommendationQueueHasTopPlayers", "specialistPosition", "specialistRequestTarget",
    "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive", "specialistRuneFailure", "specialistRunesFor",
    "renderRuneRecommendations", "renderRuneSourceSection",
  ], {
    state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined,
    escapeHTML: value => String(value ?? ""),
    positionLabel: value => value,
    livePositionDisplay: value => value,
    liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => state.liveRecommendations.get("build"),
    proRequestTarget: () => null,
    renderSpecialistPlayers: items => `<div class="specialist-ok">${items.length}</div>`,
    renderRuneChoice: () => "",
    recommendedRuneSpellIDs: () => [],
    renderRuneSpellPair: () => "",
    noteChampSelectReady: noop, recordSpecialistRuneClientSkip: noop, ensurePerks: noop,
    renderLive: reason => renders.push(reason),
    api: url => new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), resolve, reject })),
  });

  // 1. 推荐尚未返回（无已知分路），auto 请求返回 position-source-unavailable。
  const autoReq = functions.ensureSpecialistRunes(data);
  await new Promise(setImmediate);
  assert.equal(requests.length, 1);
  renders.length = 0;
  requests[0].resolve({ reason: "position-source-unavailable", runes: [] });
  await autoReq;

  // 不会触发补拉，直接落到 upstream-error、退出 loading 并展示可重试错误文案（不空白）。
  assert.equal(requests.length, 1);
  assert.equal(state.specialistRuneFlights.size, 0);
  assert.equal(state.specialistRuneFailures.get("13:auto:emerald_plus")?.reason, "upstream-error");
  assert.deepEqual(renders, ["rune"]);
  const html = functions.renderRuneRecommendations(data, true);
  assert.doesNotMatch(html, /正在读取韩服绝活哥符文/);
  assert.match(html, /上游数据异常[\s\S]*data-retry-specialist-runes/);

  // 2. 随后推荐解析出 top，再次触发 ensureSpecialistRunes 按已知分路正常拉取。
  state.liveRecommendations.set("build", { resolvedPosition: "top", runes: { opgg: [] }, hasTopPlayers: true });
  const explicitReq = functions.ensureSpecialistRunes(data);
  await new Promise(setImmediate);
  assert.equal(requests.length, 2);
  assert.equal(requests[1].url.searchParams.get("position"), "top");
  assert.equal(requests[1].url.searchParams.get("resolvePosition"), null);
  requests[1].resolve({ position: "top", pending: false, runes: [{ key: "specialist-0", position: "top", selectedPerkIDs: [8005] }] });
  await explicitReq;
  assert.match(functions.renderRuneRecommendations(data, true), /specialist-ok/);
});
