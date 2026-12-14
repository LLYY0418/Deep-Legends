"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");

const source = read("gameplay.js");

function compileProModeHarness(overrides = {}) {
  const state = overrides.state || {
    live: null,
    section: "live",
    runeSourceTab: "opgg",
    liveGameGeneration: 1,
    liveRecommendationScopeGameId: 0,
    livePositionOverride: new Map(),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationSpells: new Map(),
    specialistRunes: new Map(),
    specialistRuneFailures: new Map(),
    specialistRuneFlights: new Map(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    queueGroups: [
      { id: 1700, modeGroup: "arena", augmentSource: "arena" },
      { id: 1750, modeGroup: "arena", augmentSource: "arena" },
      { id: 2300, modeGroup: "hextech-aram", augmentSource: "hextech" },
      { id: 2400, modeGroup: "hextech-aram", augmentSource: "hextech" },
      { id: 3270, modeGroup: "hextech-aram", augmentSource: "hextech" },
    ],
  };
  const noop = () => {};
  const fn = compileFromSource(source, [
    "queueDefinitionFor",
    "matchQueueLabel",
    "queueModeGroup",
    "isHextechClassic",
    "isHextechQualifier",
    "isOrdinaryHextechMatch",
    "liveAugmentRecommendationSource",
    "liveRecommendationChampionId",
    "liveRecommendationTarget",
    "livePositionValue",
    "livePositionDisplay",
    "proRequestTarget",
    "proRunesFor",
    "ensureProRunes",
    "recommendationQueueHasTopPlayers",
    "specialistRuneFailure",
    "renderRuneRecommendations",
    "renderRuneSourceSection",
  ], {
    state,
    URLSearchParams,
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    window: { deepLegendsAutoConfigLive: null },
    escapeHTML,
    liveRecommendationTier: () => "emerald_plus",
    liveRecommendationsFor: (data) => data?.recommendations || null,
    specialistRequestTarget: () => null,
    specialistRunesFor: () => [],
    specialistRuneTargetFlightActive: () => false,
    renderSpecialistPlayers: (items, kind) => `<div data-rendered-source="${kind}">${items.map((row) => row.title).join(",")}</div>`,
    renderRuneChoice: () => "",
    recommendedRuneSpellIDs: () => [],
    renderRuneSpellPair: () => "",
    noteChampSelectReady: noop,
    retainRuneStarterItems: noop,
    ensurePerks: noop,
    ensureItems: noop,
    renderLive: noop,
    setTimeout: () => 0,
    clearTimeout: noop,
    api: overrides.api || (async () => ({ pros: [], reason: "no-sample", stale: false })),
    ...overrides.deps,
  });
  return { state, fn };
}

test("R329 T60 训练营/快速匹配/ARAM/URF/自定义/其他模式均渲染职业选手 tab 并发起请求", async () => {
  const modes = [
    { name: "训练营 3140", queueId: 3140, gameMode: "PRACTICETOOL", mapId: 11, hasTopPlayers: true },
    { name: "快速模式 480", queueId: 480, gameMode: "SWIFTPLAY", mapId: 11, hasTopPlayers: false },
    { name: "极地大乱斗 450", queueId: 450, gameMode: "ARAM", mapId: 12, hasTopPlayers: false },
    { name: "经典模式版海克斯大乱斗", queueId: 2400, gameMode: "ARAM_MAYHEM_CLASSIC", mapId: 12, hasTopPlayers: false },
    { name: "无限火力 900", queueId: 900, gameMode: "URF", mapId: 11, hasTopPlayers: false },
    { name: "自定义 3100", queueId: 3100, gameMode: "CLASSIC", mapId: 11, hasTopPlayers: true },
    { name: "未登记未知模式", queueId: 99999, gameMode: "NEW_EVENT", mapId: 11, hasTopPlayers: false },
  ];

  for (const mode of modes) {
    const proCalls = [];
    const { state, fn } = compileProModeHarness({
      api: async (url) => {
        proCalls.push(url);
        return {
          pros: [{ key: "pro-opgg-145", title: "BLG Viper", playerName: "Viper" }],
          reason: "",
          stale: false,
          readAt: new Date().toISOString(),
        };
      },
    });
    const data = {
      phase: "ChampSelect",
      gameId: 9131348857,
      queueId: mode.queueId,
      gameMode: mode.gameMode,
      mapId: mode.mapId,
      players: [{ isCurrent: true, championId: 145, championLocked: true, position: "bottom" }],
      recommendations: {
        resolvedPosition: "adc",
        hasRunes: true,
        hasTopPlayers: mode.hasTopPlayers,
        runes: { opgg: [{ key: "opgg-1" }] },
      },
    };
    state.live = data;

    const target = fn.proRequestTarget(data);
    assert.ok(target, `${mode.name} 必须返回有效的职业选手目标`);
    assert.equal(target.key, "145:adc", `${mode.name} 应归一化为 145:adc`);

    await fn.ensureProRunes(data);
    assert.equal(proCalls.length, 1, `${mode.name} 应发起一次职业选手符文请求`);
    assert.match(proCalls[0], /\/api\/gameplay\/pro-runes\?championId=145&position=adc/);

    state.runeSourceTab = "pro";
    const html = fn.renderRuneRecommendations(data, true);
    assert.match(html, /data-rune-source="pro"/, `${mode.name} 必须渲染职业选手 tab`);
    assert.match(html, /BLG Viper/, `${mode.name} 切到职业选手 tab 应展示选手样本`);
  }
});

test("R329 T60 缺少 position 与 resolvedPosition 时发出 position=other 且不误填分路", async () => {
  const cases = [
    { name: "极地大乱斗 450 无分路", queueId: 450, gameMode: "ARAM", mapId: 12, recommendations: { hasRunes: true, hasTopPlayers: false, runes: { opgg: [] } } },
    { name: "训练营 3140 尚未解析分路", queueId: 3140, gameMode: "PRACTICETOOL", mapId: 11, recommendations: null },
  ];

  for (const tc of cases) {
    const proCalls = [];
    const { state, fn } = compileProModeHarness({
      api: async (url) => {
        proCalls.push(url);
        return { pros: [], reason: "no-sample", stale: false, readAt: new Date().toISOString() };
      },
    });
    const data = {
      phase: "ChampSelect",
      gameId: 9131348858,
      queueId: tc.queueId,
      gameMode: tc.gameMode,
      mapId: tc.mapId,
      players: [{ isCurrent: true, championId: 145, championLocked: true }],
      recommendations: tc.recommendations,
    };
    state.live = data;

    const target = fn.proRequestTarget(data);
    assert.ok(target, `${tc.name} 必须返回有效职业选手目标`);
    assert.equal(target.position, "other", `${tc.name} 缺分路时应保持 other，不得误填分路`);
    assert.equal(target.key, "145:other", `${tc.name} 缓存键应为 145:other`);

    await fn.ensureProRunes(data);
    assert.equal(proCalls.length, 1, `${tc.name} 应发起一次职业选手符文请求`);
    const parsed = new URL(proCalls[0], "http://fixture.invalid");
    assert.equal(parsed.pathname, "/api/gameplay/pro-runes");
    assert.equal(parsed.searchParams.get("championId"), "145");
    assert.equal(parsed.searchParams.get("position"), "other", `${tc.name} 必须发出 position=other`);
  }
});

test("R329 T60 海克斯大乱斗与斗魂竞技场（无符文页）不请求职业选手接口也不渲染 pro tab", async () => {
  const augmentModes = [
    { name: "海克斯大乱斗 3270", queueId: 3270, gameMode: "KIWI", mapId: 12 },
    { name: "海克斯大乱斗 2400", queueId: 2400, gameMode: "KIWI", mapId: 12 },
    { name: "海克斯大乱斗海选赛", queueId: 2600, queueLabel: "海克斯大乱斗 海选赛", gameMode: "KIWI", mapId: 12 },
    { name: "斗魂竞技场 1700", queueId: 1700, gameMode: "CHERRY", mapId: 30 },
    { name: "斗魂竞技场 1750", queueId: 1750, gameMode: "CHERRY", mapId: 30 },
  ];

  for (const mode of augmentModes) {
    const proCalls = [];
    const { state, fn } = compileProModeHarness({
      api: async (url) => {
        proCalls.push(url);
        return { pros: [] };
      },
    });
    const data = {
      phase: "ChampSelect",
      gameId: 9131356686,
      queueId: mode.queueId,
      queueLabel: mode.queueLabel || "",
      gameMode: mode.gameMode,
      mapId: mode.mapId,
      players: [{ isCurrent: true, championId: 145, championLocked: true, position: "bottom" }],
      recommendations: { hasRunes: false, runes: { opgg: [] } },
    };
    state.live = data;

    assert.equal(fn.proRequestTarget(data), null, `${mode.name} 必须排除职业选手请求`);
    await fn.ensureProRunes(data);
    assert.equal(proCalls.length, 0, `${mode.name} 不得发出 /api/gameplay/pro-runes 请求`);
    const html = fn.renderRuneRecommendations(data, true);
    assert.doesNotMatch(html, /data-rune-source="pro"/, `${mode.name} 不应渲染职业选手 tab`);
  }
});

test("R329 T60 未选定英雄与两种空态（真无样本 vs 冷启动预算截断）文案与重试按钮合规", () => {
  const { state, fn } = compileProModeHarness();
  const unselectedData = {
    phase: "ChampSelect",
    queueId: 3140,
    gameMode: "PRACTICETOOL",
    mapId: 11,
    players: [{ isCurrent: true, championId: 0, position: "other" }],
    recommendations: { runes: { opgg: [] } },
  };
  state.live = unselectedData;
  state.runeSourceTab = "pro";

  // 未选英雄时仍保留职业选手 tab，文案仅提示先选定英雄且不误显报错/重试按钮。
  const unselectedHTML = fn.renderRuneRecommendations(unselectedData, false);
  assert.match(unselectedHTML, /data-rune-source="pro"/);
  assert.match(unselectedHTML, /请先选定英雄/);
  assert.doesNotMatch(unselectedHTML, /职业赛事数据暂不可用|data-retry-pro-runes/);

  // 真无样本（no-sample && !stale）：简短空态、无重试按钮、无统计口径/免责声明。
  const noSampleHTML = fn.renderRuneSourceSection({
    key: "pro",
    items: [],
    proStatus: { reason: "no-sample", stale: false, readAt: new Date().toISOString() },
  }, true);
  assert.match(noSampleHTML, /暂无职业选手符文/);
  assert.match(noSampleHTML, /近期职业赛事暂无该英雄样本。/);
  assert.doesNotMatch(noSampleHTML, /data-retry-pro-runes/);
  assert.doesNotMatch(noSampleHTML, /统计口径|方法论|仅供参考|不构成|OPGG|绝活哥/);

  // 冷启动预算截断为空（no-sample && stale）：明确提示未加载完成并提供重试按钮，无口径/免责声明。
  const truncatedHTML = fn.renderRuneSourceSection({
    key: "pro",
    items: [],
    proStatus: { reason: "no-sample", stale: true, readAt: "0001-01-01T00:00:00Z" },
  }, true);
  assert.match(truncatedHTML, /暂无职业选手符文/);
  assert.match(truncatedHTML, /职业赛事数据暂未加载完成，请重试。/);
  assert.match(truncatedHTML, /data-retry-pro-runes/);
  assert.doesNotMatch(truncatedHTML, /近期职业赛事暂无该英雄样本|统计口径|方法论|仅供参考|不构成/);
});
