"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compile_from_source, escapeHTML } = require("./r188-harness.cjs");

const gameplay_source = read("gameplay.js");
const gameplay_css = read("gameplay.css");
const specialist_source = read("live-specialist-runes.js");
const runtime = compile_from_source(read("runtime.js"), ["skillPriority"], {});

function load_specialist_module(extra = {}) {
  const win = { deepLegendsSections: { register() {} }, ...extra };
  new Function("window", "globalThis", specialist_source)(win, win);
  return win.deepLegendsSpecialistRunes;
}

function make_fake_clock(start_ms = 100000) {
  let now = start_ms;
  let seq = 0;
  const timers = new Map();
  return {
    timers,
    now: () => now,
    setTimeout(fn, ms) {
      const id = ++seq;
      timers.set(id, { fn, at: now + Math.max(0, Number(ms) || 0), delay: Number(ms) || 0 });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    async advance(ms) {
      const target = now + ms;
      while (true) {
        let next_id = 0;
        let next_job = null;
        for (const [id, job] of timers.entries()) {
          if (job.at <= target && (!next_job || job.at < next_job.at)) {
            next_id = id;
            next_job = job;
          }
        }
        if (!next_job) break;
        now = next_job.at;
        timers.delete(next_id);
        next_job.fn();
        for (let i = 0; i < 6; i += 1) await Promise.resolve();
      }
      now = target;
      for (let i = 0; i < 6; i += 1) await Promise.resolve();
    },
    async flush() {
      for (let i = 0; i < 10; i += 1) await Promise.resolve();
    },
  };
}

function make_champselect_snapshot(game_id = 33701, overrides = {}) {
  return {
    phase: "ChampSelect",
    available: true,
    gameId: game_id,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    players: [
      {
        cellId: 0,
        isCurrent: true,
        isAlly: true,
        teamId: 100,
        position: "middle",
        championId: 0,
        championPickIntent: 0,
        championLocked: false,
        championName: "",
        spell1Id: 4,
        spell2Id: 14,
      },
      {
        cellId: 5,
        isCurrent: false,
        isAlly: false,
        teamId: 200,
        position: "",
        championId: 0,
        championPickIntent: 0,
        championLocked: false,
        championName: "",
      },
      {
        cellId: 6,
        isCurrent: false,
        isAlly: false,
        teamId: 200,
        position: "",
        championId: 0,
        championPickIntent: 0,
        championLocked: false,
        championName: "",
      },
    ],
    ...overrides,
  };
}

function make_complete_spec_row(key, player_index, played_at, player_name, opp_id = 61) {
  return {
    key,
    playerIndex: player_index,
    playerName: player_name,
    tagLine: "KR1",
    region: "kr",
    title: `${player_name}#KR1`,
    playedAt: played_at,
    championId: 157,
    position: "mid",
    result: "win",
    opponentChampionId: opp_id,
    opponentChampionName: opp_id === 103 ? "阿狸" : opp_id === 238 ? "劫" : "奥莉安娜",
    starterItemIds: [1055, 2003],
    itemIds: [3153, 3031],
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
  };
}

// ---------------------------------------------------------------------------
// 1. P3：未锁定快速乱点分级去抖、命中缓存 0ms 直显、锁定 0ms 直通与脱敏计数
// ---------------------------------------------------------------------------

test("R337 P3：未锁定 1 秒内连切 8 英雄 0 外部请求；350ms 触发常规/职业/对位、700ms 触发绝活哥(locked=0)；锁定 0ms 直通(locked=1)；缓存 0ms 直显且诊断不刷屏", async () => {
  const clock = make_fake_clock();
  const mod = load_specialist_module();
  const api_calls = [];
  const fast_calls = [];
  const diag_events = [];
  const renders = [];
  const aborted_keys = [];

  const state = {
    destroyed: false,
    section: "live",
    beacon: { phase: "ChampSelect" },
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    liveExpectedGameId: 33701,
    champSelectLite: null,
    live: make_champselect_snapshot(33701),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationSkipDiagnostics: new Set(),
    liveRecommendationRosters: new Map(),
    livePositionOverride: new Map(),
    laneMatchupCandidates: new Map(),
    laneMatchupPairs: new Map(),
    laneMatchupLanes: new Map(),
    laneMatchupCardDiagnostics: new Set(),
    manualLaneOpponent: new Map(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistRuneSkipDiagnostics: new Set(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    proManualTabs: new Set(),
    manualRuneChoices: new Map(),
    specialistAutoSkipEmpty: new Set(),
    controllers: new Map(),
  };

  let spec_calls = 0;
  const external_calls = () => api_calls.filter((u) => !u.pathname.includes("client-recommendation"));
  const compiled = compile_from_source(gameplay_source, [
    "mergeChampSelectFields",
    "scheduleChampSelectLoads",
    "applyChampSelectLite",
    "resetRecommendationTabsOnChampionChange",
    "resetLiveGameScopedState",
    "liveRecommendationChampionId",
    "liveRecommendationTarget",
    "liveRecommendationRoster",
    "liveRecommendationsFor",
    "recommendationQueueHasTopPlayers",
    "specialistPosition",
    "specialistRequestTarget",
    "proRequestTarget",
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "laneMatchupTier",
    "laneMatchupOwnChampionId",
    "laneMatchupOwnLocked",
    "laneMatchupCandidateKey",
    "laneMatchupPairKey",
    "ensureLiveRecommendations",
    "hasUsableLiveRecommendations",
    "liveRecommendationFlightActive",
    "ensureProRunes",
    "ensureSpecialistRunes",
    "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive",
    "specialistRuneFailure",
    "recordItemSetClientDiagnostic",
  ], {
    state,
    URLSearchParams,
    Date: { now: clock.now },
    performance: { now: clock.now },
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    globalThis: { deepLegendsSpecialistRunes: mod },
    window: { deepLegendsSpecialistRunes: mod, deepLegendsSections: { load: async () => {} } },
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    R116D_MATCHUP_PHASES: ["inprogress", "reconnect"],
    R116D_ROSTER_SIDE_LIMIT: 5,
    requestProRunes: null,
    requestSpecialistRunes: null,
    connected: () => true,
    normalizeLiveGameId: (v) => Number(v) || 0,
    liveAugmentRecommendationSource: () => "",
    liveRecommendationTier: () => "emerald_plus",
    championDisplayName: (id) => `英雄${id}`,
    noteChampSelectLatency: () => {},
    noteChampSelectReady: () => {},
    recordLiveRecommendationSkip: () => {},
    recordSpecialistRuneClientSkip: () => {},
    newLiveRecommendationTraceId: () => "trace-r337",
    retainRuneStarterItems: mod.retainRuneStarterItems,
    clearRuneStarterRetries: () => {},
    ensurePerks: () => {},
    ensureItems: () => {},
    ensureSummonerSpells: () => {},
    renderLive: (src) => renders.push({ src, champ: state.live?.resolvedChampionId || 0 }),
    ensureFastClientRecommendation: (d) => { fast_calls.push(d?.resolvedChampionId || 0); },
    ensureLaneMatchupCandidates: (d) => {
      const u = new URL(`http://local/api/gameplay/lane-matchup?champion=${d?.resolvedChampionId || 0}`);
      api_calls.push(u);
    },
    fetch: async (_url, opts) => {
      diag_events.push(JSON.parse(opts.body));
      return { ok: true, status: 204 };
    },
    api: async (url_str, _opts, ctrl_key) => {
      const u = new URL(url_str, "http://local");
      api_calls.push(u);
      state.controllers.set(ctrl_key, { abort: () => aborted_keys.push(ctrl_key) });
      if (u.pathname === "/api/gameplay/recommendations") {
        return { recommendations: { resolvedPosition: "mid", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "mid" } } };
      }
      if (u.pathname === "/api/gameplay/pro-runes") {
        return { pros: [{ key: "pro-1", title: "T1 Faker", playerName: "Faker", playedAt: 1000 }], stale: false };
      }
      if (u.pathname === "/api/gameplay/specialist-runes") {
        spec_calls += 1;
        return {
          position: "mid",
          players: [{ index: 0, playerName: "Ace0", tagLine: "KR1", region: "kr", state: "ready" }],
          runes: [make_complete_spec_row(`spec-${spec_calls}`, 0, 1700000100000, "Ace0")],
          pending: false,
          waitSeconds: 0,
        };
      }
      return {};
    },
  });

  // 1) 在 1 秒内以 100ms 间隔连切 8 个不同未锁定预选英雄。
  const hover_heroes = [11, 12, 13, 14, 15, 16, 17, 157];
  for (let i = 0; i < hover_heroes.length; i += 1) {
    compiled.applyChampSelectLite({
      version: i + 1,
      gameId: 33701,
      eventAtMs: clock.now(),
      cells: [
        { cellId: 0, championId: 0, pickIntent: hover_heroes[i], locked: false, assignedPosition: "middle", spell1Id: 4, spell2Id: 14 },
        { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
      ],
    });
    if (i < hover_heroes.length - 1) await clock.advance(100);
  }

  assert.equal(renders.length, 8, "每次预选切换应 0ms 立即更新界面渲染");
  assert.equal(fast_calls.length, 8, "每次预选切换应 0ms 触发本机快速推荐");
  assert.equal(external_calls().length, 0, "连切 8 个英雄期间外部请求必须为 0");

  // 2) 停稳 349ms 时仍为 0；满 350ms 发常规、职业、对位及 0 Riot 额度名单预热(warmOnly=1)，绝活哥正式轻扫仍未发。
  await clock.advance(349);
  assert.equal(external_calls().length, 0, "349ms 时不得提前发外部请求");
  await clock.advance(1);
  const at_350 = external_calls().map((u) => u.pathname);
  const formal_spec_calls = () => external_calls().filter((u) => u.pathname === "/api/gameplay/specialist-runes" && u.searchParams.get("warmOnly") !== "1");
  const warm_spec_calls = () => external_calls().filter((u) => u.pathname === "/api/gameplay/specialist-runes" && u.searchParams.get("warmOnly") === "1");
  assert.ok(at_350.includes("/api/gameplay/recommendations"), "350ms 后应发常规推荐");
  assert.ok(at_350.includes("/api/gameplay/pro-runes"), "350ms 后应发职业符文");
  assert.ok(at_350.includes("/api/gameplay/lane-matchup"), "350ms 后应发对位查询");
  assert.equal(warm_spec_calls().length, 1, "350ms 后应发 1 次 warmOnly=1 名单预热（0 Riot 额度）");
  assert.equal(warm_spec_calls()[0].searchParams.get("complete"), "0");
  assert.equal(formal_spec_calls().length, 0, "350ms 时绝活哥正式轻扫不得提前触发");

  // 校验防抖诊断仅汇总上报 1 次，计数为 7（前 7 次预选被取消）。
  const deb_diags_350 = diag_events.filter((e) => e.event === "champselect_hover_debounced");
  assert.equal(deb_diags_350.length, 1, "停稳时应汇总上报 1 次防抖诊断不刷屏");
  assert.equal(deb_diags_350[0].reason, "settled");
  assert.equal(deb_diags_350[0].count, 7);
  assert.equal(deb_diags_350[0].championId, 157);
  assert.equal(deb_diags_350[0].gameId, 33701);

  // 3) 停稳 549ms 时绝活哥正式轻扫仍未发；满 550ms 才发正式绝活哥轻扫且携带 locked=0 与 enemy=103。
  await clock.advance(199);
  assert.equal(formal_spec_calls().length, 0, "549ms 时绝活哥正式轻扫不得提前触发");
  await clock.advance(1);
  const spec_hover = formal_spec_calls();
  assert.equal(spec_hover.length, 1, "550ms 后应发绝活哥轻扫请求");
  assert.equal(spec_hover[0].searchParams.get("locked"), "0");
  assert.equal(spec_hover[0].searchParams.get("enemy"), "103");
  assert.equal(diag_events.filter((e) => e.event === "champselect_hover_debounced").length, 1, "550ms 时不应重复刷屏上报诊断");

  // 4) 命中内存缓存的英雄（157 已缓存）：先短暂预选 238 再立即切回 157，157 0ms 直显且不发外部请求。
  const calls_before_cached = external_calls().length;
  compiled.applyChampSelectLite({
    version: 20,
    gameId: 33701,
    eventAtMs: clock.now(),
    cells: [
      { cellId: 0, championId: 0, pickIntent: 238, locked: false, assignedPosition: "middle", spell1Id: 4, spell2Id: 14 },
      { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
    ],
  });
  await clock.advance(50);
  // 为 157 补齐 laneMatchup 缓存以测试全缓存命中。
  const ctx157 = { self: state.live.players[0], enemy: state.live.players[1], position: "mid" };
  state.laneMatchupPairs.set(`157:103:mid:emerald_plus`, { status: "succeeded", data: { winRate: 51 } });
  state.laneMatchupCandidates.set(`103:mid:emerald_plus`, { status: "succeeded", rows: [] });
  compiled.applyChampSelectLite({
    version: 21,
    gameId: 33701,
    eventAtMs: clock.now(),
    cells: [
      { cellId: 0, championId: 0, pickIntent: 157, locked: false, assignedPosition: "middle", spell1Id: 4, spell2Id: 14 },
      { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
    ],
  });
  await clock.advance(1000);
  assert.equal(external_calls().length, calls_before_cached, "已命中内存缓存的英雄预选应 0ms 直接展示且不发外部请求");

  // 5) 快速预选未缓存英雄 238 后 100ms 立即锁定 157：上报 reason="locked" 并 0ms 直通且绝活哥携带 locked=1。
  compiled.applyChampSelectLite({
    version: 22,
    gameId: 33701,
    eventAtMs: clock.now(),
    cells: [
      { cellId: 0, championId: 0, pickIntent: 238, locked: false, assignedPosition: "middle", spell1Id: 4, spell2Id: 14 },
      { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
    ],
  });
  await clock.advance(100);
  const spec_before_lock = external_calls().filter((u) => u.pathname === "/api/gameplay/specialist-runes").length;
  compiled.applyChampSelectLite({
    version: 23,
    gameId: 33701,
    eventAtMs: clock.now(),
    cells: [
      { cellId: 0, championId: 157, pickIntent: 0, locked: true, assignedPosition: "middle", spell1Id: 4, spell2Id: 14 },
      { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
    ],
  });
  await clock.flush();
  const spec_after_lock = external_calls().filter((u) => u.pathname === "/api/gameplay/specialist-runes");
  assert.equal(spec_after_lock.length, spec_before_lock + 1, "锁定后应 0ms 立即触发绝活哥 locked=1 升级请求");
  assert.equal(spec_after_lock.at(-1).searchParams.get("locked"), "1");
  assert.equal(spec_after_lock.at(-1).searchParams.get("enemy"), "103");
  const locked_diag = diag_events.filter((e) => e.event === "champselect_hover_debounced" && e.reason === "locked");
  assert.equal(locked_diag.length, 1, "锁定时应上报一次 reason=locked 的跳过汇总");
  assert.equal(locked_diag[0].count, 1);

  // 6) 换局 resetLiveGameScopedState 清空未触发的去抖定时器，避免跨局残留触发。
  state.live = make_champselect_snapshot(33702);
  state.liveExpectedGameId = 33702;
  compiled.applyChampSelectLite({
    version: 24,
    gameId: 33702,
    eventAtMs: clock.now(),
    cells: [{ cellId: 0, championId: 0, pickIntent: 91, locked: false, assignedPosition: "middle" }],
  });
  const calls_before_reset = external_calls().length;
  compiled.resetLiveGameScopedState(false, { reason: "game_changed", previous: { gameId: 33702 }, next: { gameId: 33703 } });
  await clock.advance(1000);
  assert.equal(external_calls().length, calls_before_reset, "换局清理后不得有残留定时器触发");
});

test("R337 P3：切预选英雄立即中止上一预选英雄在途的绝活哥长轮询请求", async () => {
  const clock = make_fake_clock();
  const aborted = [];
  const state = {
    destroyed: false,
    liveGameGeneration: 1,
    live: make_champselect_snapshot(33709),
    liveRecommendations: new Map(),
    proRunes: new Map(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map([["157:mid", clock.now()]]),
    specialistRuneFlightTokens: new Map([["157:mid", 1]]),
    specialistRuneFlightPlayers: new Map([["157:mid", 0]]),
    specialistFlightMeta: new Map([["157:mid", { locked: "0", enemy: 0 }]]),
    controllers: new Map([["live-specialist-runes:157:mid", { abort: () => aborted.push("157:mid") }]]),
    laneMatchupPairs: new Map(),
    laneMatchupCandidates: new Map(),
    manualLaneOpponent: new Map(),
  };
  state.live.players[0].championPickIntent = 238;
  const compiled = compile_from_source(gameplay_source, ["scheduleChampSelectLoads", "liveRecommendationChampionId"], {
    state,
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    liveRecommendationTarget: () => ({ key: "238:mid", championId: 238 }),
    proRequestTarget: () => ({ key: "238:mid", championId: 238 }),
    specialistRequestTarget: () => ({ key: "238:mid", championId: 238 }),
    recommendationQueueHasTopPlayers: () => true,
    laneMatchupContext: () => null,
    laneMatchupPairKey: () => "",
    laneMatchupCandidateKey: () => "",
    recordItemSetClientDiagnostic: () => {},
    ensureLiveRecommendations: () => {},
    ensureProRunes: () => {},
    ensureLaneMatchupCandidates: () => {},
    ensureSpecialistRunes: () => {},
  });
  compiled.scheduleChampSelectLoads(state.live);
  assert.deepEqual(aborted, ["157:mid"], "切预选英雄应立即中止上一个英雄的绝活哥在途长轮询");
  assert.equal(state.specialistRuneFlights.has("157:mid"), false);
});

// ---------------------------------------------------------------------------
// 2. P1：后端 inferredPosition 0 等待采纳、敌方未锁定保护、手动切换与换局清空
// ---------------------------------------------------------------------------

test("R337 P1：inferredPosition 0 请求直接定对位；未锁敌方不触发；手动切换覆盖并刷新，换局自动清空", async () => {
  const mod = load_specialist_module();
  const api_calls = [];
  const spec_refresh_calls = [];
  let render_count = 0;

  const state = {
    destroyed: false,
    section: "live",
    beacon: { phase: "ChampSelect" },
    liveGameGeneration: 1,
    liveExpectedGameId: 33710,
    champSelectLite: null,
    live: make_champselect_snapshot(33710),
    livePositionOverride: new Map(),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationSkipDiagnostics: new Set(),
    liveRecommendationRosters: new Map(),
    laneMatchupPairs: new Map(),
    laneMatchupCandidates: new Map(),
    laneMatchupLanes: new Map(),
    laneMatchupCardDiagnostics: new Set(),
    manualLaneOpponent: new Map(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFailures: new Map(),
    specialistRuneSkipDiagnostics: new Set(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    proManualTabs: new Set(),
    manualRuneChoices: new Map(),
    specialistAutoSkipEmpty: new Set(),
    controllers: new Map(),
  };

  const fn = compile_from_source(gameplay_source, [
    "mergeChampSelectFields",
    "resetLiveGameScopedState",
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "ensureLaneMatchupPositions",
    "laneMatchupAvailability",
    "laneMatchupOwnChampionId",
    "laneMatchupTier",
    "laneMatchupOwnLocked",
    "laneMatchupCandidateKey",
    "laneMatchupPairKey",
    "ensureLaneMatchupPair",
    "recordLaneMatchupCandidateSkip",
    "laneMatchupUnavailableReason",
    "recordLaneMatchupCandidateDiagnostic",
    "ensureLaneMatchupCandidates",
    "recordLaneMatchupCardDiagnostic",
    "renderLaneMatchupCard",
  ], {
    state,
    URLSearchParams,
    globalThis: { deepLegendsSpecialistRunes: mod },
    liveRecommendationTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
    liveRecommendationTier: () => "emerald_plus",
    championDisplayName: (id) => ({ 103: "阿狸", 238: "劫", 157: "亚索" }[id] || `英雄${id}`),
    escapeHTML,
    rate: (v) => `${Number(v).toFixed(1)}%`,
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${name}"></span>`,
    recordItemSetClientDiagnostic: () => {},
    clearRuneStarterRetries: () => {},
    renderLive: () => { render_count += 1; },
    api: async (url_str) => {
      api_calls.push(url_str);
      const u = new URL(url_str, "http://local");
      if (u.pathname === "/api/gameplay/lane-matchup") {
        return { championId: Number(u.searchParams.get("champion")), enemyChampionId: Number(u.searchParams.get("enemy")), winRate: 47.6, games: 500 };
      }
      return { counters: { weakAgainst: [] } };
    },
  });

  // 1) 敌方未锁定预选（locked=false）即使带 inferredPosition 也不参与对位、不显示卡片、不发对位请求。
  state.champSelectLite = {
    version: 1,
    gameId: 33710,
    myTeamBans: [11, 12],
    theirTeamBans: [21, 22],
    cells: [
      { cellId: 0, championId: 157, pickIntent: 0, locked: true, assignedPosition: "middle", championName: "亚索" },
      { cellId: 5, championId: 0, pickIntent: 103, locked: false, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
      { cellId: 6, championId: 0, pickIntent: 238, locked: false, assignedPosition: "", inferredPosition: "top", championName: "劫" },
    ],
  };
  state.live = fn.mergeChampSelectFields(state.live);
  assert.deepEqual(state.live.myTeamBans, [11, 12], "应同步我方 ban 列表");
  assert.deepEqual(state.live.theirTeamBans, [21, 22], "应同步敌方 ban 列表");
  assert.equal(state.live.players[1].inferredPosition, "mid");
  assert.equal(fn.laneMatchupContext(state.live), null, "未锁定敌方绝不可参与对位");
  assert.equal(fn.renderLaneMatchupCard(state.live, {}), "", "未锁定敌方不显示对位卡片");
  await fn.ensureLaneMatchupCandidates(state.live);
  assert.equal(api_calls.length, 0, "未锁定敌方不触发任何对位或分路请求");

  // 2) 敌方两英雄锁定，均 position=""，其中阿狸 inferredPosition="mid" -> 0 champion-lanes 请求直接定对位！
  state.champSelectLite = {
    version: 2,
    gameId: 33710,
    cells: [
      { cellId: 0, championId: 157, pickIntent: 0, locked: true, assignedPosition: "middle", championName: "亚索" },
      { cellId: 5, championId: 103, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "mid", championName: "阿狸" },
      { cellId: 6, championId: 238, pickIntent: 0, locked: true, assignedPosition: "", inferredPosition: "top", championName: "劫" },
    ],
  };
  state.live = fn.mergeChampSelectFields(state.live);
  const ctx = fn.laneMatchupContext(state.live);
  assert.equal(ctx?.enemy?.championId, 103, "应直接采纳后端 inferredPosition 确定对位阿狸");
  await fn.ensureLaneMatchupCandidates(state.live);
  assert.equal(api_calls.some((u) => u.includes("champion-lanes")), false, "命中 inferredPosition 时不得再发 champion-lanes 请求");
  assert.equal(api_calls.filter((u) => u.includes("lane-matchup")).length, 1);

  // 渲染的对位卡片保持原文本契约且附带可点击切换属性 data-lane-matchup-switch。
  const card_html = fn.renderLaneMatchupCard(state.live, {});
  const dom = new JSDOM(`<body><div data-lane-matchup-slot>${card_html}</div></body>`);
  try {
    const slot = dom.window.document.querySelector("[data-lane-matchup-slot]");
    assert.match(slot.textContent, /对位 阿狸偏劣势 47\.6%/, "对位区文本契约不得改变");
    const trigger = slot.querySelector("[data-lane-matchup-switch]");
    assert.ok(trigger, "对位头像区域应可点击切换对位英雄");

    // 3) 点击触发器展开当前敌方已锁英雄菜单（含阿狸、劫 + 自动），选劫(238)后覆盖自动推断并刷新。
    const menu = mod.open_lane_matchup_menu(trigger, {
      state,
      document: dom.window.document,
      live_position_value: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
      lane_matchup_context: fn.laneMatchupContext,
      champion_display_name: (id) => ({ 103: "阿狸", 238: "劫" }[id] || ""),
      icon_figure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${name}"></span>`,
      escape_html: escapeHTML,
      render_live: () => { render_count += 1; },
      ensure_lane_matchup_candidates: fn.ensureLaneMatchupCandidates,
      ensure_specialist_runes: (d) => { spec_refresh_calls.push(fn.laneMatchupContext(d)?.enemy?.championId || 0); },
      pro_request_target: () => ({ key: "157:mid" }),
      specialist_request_target: () => ({ key: "157:mid" }),
    });
    assert.ok(menu);
    const items = [...menu.querySelectorAll("[data-lane-matchup-pick]")];
    assert.deepEqual(items.map((el) => el.dataset.laneMatchupPick), ["103", "238", "0"], "菜单应含所有敌方已锁英雄及自动选项");
    items[1].click(); // 手动选择劫(238)
    assert.equal(state.manualLaneOpponent.get("33710"), 238);
    assert.equal(dom.window.document.querySelector("[data-lane-matchup-menu]"), null, "选择后弹层应关闭");
    assert.equal(fn.laneMatchupContext(state.live)?.enemy?.championId, 238, "手动对位应覆盖自动推断");
    assert.equal(spec_refresh_calls.at(-1), 238, "切换对位后应触发绝活哥按新对位刷新");
    assert.ok(render_count > 0);
    await new Promise(setImmediate);
    assert.ok(api_calls.some((u) => u.includes("enemy=238")), "应拉取新手动对位胜率");

    // 4) 切换对局（resetLiveGameScopedState）自动清空 manualLaneOpponent。
    fn.resetLiveGameScopedState(false, { reason: "game_changed", previous: { gameId: 33710 }, next: { gameId: 33711 } });
    assert.equal(state.manualLaneOpponent.size, 0, "换局后 manualLaneOpponent 必须清空");
    assert.equal(fn.laneMatchupContext(state.live)?.enemy?.championId, 103, "清空后恢复自动推断阿狸");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// 3. P2：职业选手 & 绝活哥同对位双置顶，且不抢用户手动焦点
// ---------------------------------------------------------------------------

test("R337 P2：职业选手第 4 位有同对位不被页签上限截丢，LPL/LCK 优先、双置顶带徽章与小头像，手动选择后不抢焦点", () => {
  const mod = load_specialist_module();
  const data = {
    phase: "ChampSelect",
    gameId: 33720,
    players: [
      { isCurrent: true, teamId: 100, position: "mid", championId: 157, championLocked: true },
      { teamId: 200, position: "", inferredPosition: "mid", championId: 103, championName: "阿狸", championLocked: true },
    ],
  };
  const state = {
    live: data,
    runeSourceTab: "pro",
    selectedRecommendation: "",
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    proManualTabs: new Set(),
    manualRuneChoices: new Map(),
    manualLaneOpponent: new Map(),
    settings: {},
  };

  const pro_rows = [
    // 第 1~3 位均无同对位（最新时间靠前）
    { key: "p1-g1", title: "T1 Faker", playerName: "Faker", eventLabel: "LCK · 2026-12-20", playedAt: 9000, opponentChampionId: 61, result: "win", recordGames: 2, recordWins: 2 },
    { key: "p2-g1", title: "GEN Chovy", playerName: "Chovy", eventLabel: "LCK · 2026-12-19", playedAt: 8500, opponentChampionId: 238, result: "win", recordGames: 2, recordWins: 1 },
    { key: "p3-g1", title: "G2 Caps", playerName: "Caps", eventLabel: "LEC · 2026-12-18", playedAt: 8000, opponentChampionId: 103, result: "win", recordGames: 1, recordWins: 1 }, // 非 LPL/LCK 同对位
    // 第 4 位选手（BLG Knight，LPL）包含非同对位新局 + 同对位旧局 -> 必须不被截断，且排第 1（压过非 LPL/LCK 的 G2 Caps），内部同对位行置顶第 1 行！
    { key: "p4-other", title: "BLG Knight", playerName: "Knight", eventLabel: "LPL · 2026-12-17", playedAt: 7900, opponentChampionId: 61, result: "loss", recordGames: 2, recordWins: 1 },
    { key: "p4-same", title: "BLG Knight", playerName: "Knight", eventLabel: "LPL · 2026-12-10", playedAt: 7000, opponentChampionId: 103, result: "win", recordGames: 2, recordWins: 1 },
  ];

  const fn = compile_from_source(gameplay_source, [
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "laneMatchupTier",
    "renderSpecialistPlayers",
    "proRuneRecordLabel",
    "renderRuneEquipment",
    "renderRuneSpellIcons",
    "renderProSkillOrder",
  ], {
    state,
    globalThis: { deepLegendsSpecialistRunes: mod },
    window: { deepLegendsRuntime: runtime },
    liveRecommendationTier: () => "emerald_plus",
    proRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
    specialistRequestTarget: () => null,
    championDisplayName: (id) => ({ 103: "阿狸", 61: "奥莉安娜", 238: "劫" }[id] || ""),
    escapeHTML,
    privacyName: ({ gameName }) => gameName || "",
    positionLabel: (p) => p,
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${name}"></span>`,
    runeConfigurationTitle: (c) => c.key,
    rankTitle: () => "",
    rankCrestIcon: () => "",
    renderUnifiedRuneBoard: () => "<div class=\"unified-rune-board\"></div>",
    renderItemIcon: (id) => `<i>${id}</i>`,
    renderSummonerSpellIcon: (id) => `<s>${id}</s>`,
  });

  const html = fn.renderSpecialistPlayers(pro_rows, "pro");
  const dom = new JSDOM(html);
  try {
    const tabs = [...dom.window.document.querySelectorAll("[data-specialist-player]")];
    assert.equal(tabs.length, 4, "职业选手全部候选不被截断丢弃");
    assert.equal(tabs[0].dataset.specialistPlayer, "BLG Knight", "第 4 位 LPL 同对位选手应排第 1 位");
    assert.equal(tabs[1].dataset.specialistPlayer, "G2 Caps", "非 LPL/LCK 同对位选手应排第 2 位");
    assert.equal(tabs[2].dataset.specialistPlayer, "T1 Faker", "其余选手按原序补位");
    assert.ok(tabs[0].querySelector('.matchup-tab-icon img[data-champion="103"]'), "同对位选手页签应带敌方对位小头像");
    assert.ok(tabs[1].querySelector('.matchup-tab-icon img[data-champion="103"]'));
    assert.equal(tabs[2].querySelector(".matchup-tab-icon"), null, "无同对位选手不显对位小头像");
    assert.ok(dom.window.document.querySelector("[data-lane-matchup-switch]"), "职业栏应提供手动切换对位入口");

    const rows = [...dom.window.document.querySelectorAll(".specialist-game-row")];
    assert.equal(rows[0].dataset.runeChoice, "p4-same", "同对位对局应置顶排第 1 行");
    assert.equal(rows[0].querySelector(".matchup-same-badge")?.textContent, "同对位", "同对位对局头部应有醒目徽章");
    assert.equal(rows[1].querySelector(".matchup-same-badge"), null);
    assert.equal(state.selectedRecommendation, "p4-same", "未手动选择时应自动聚焦第 1 行同对位符文");

    // 用户手动切换到 T1 Faker 并选定其符文行后，再次渲染不得被抢焦点。
    state.specialistPlayerTabs.set("pro:157:mid", "T1 Faker");
    state.proManualTabs.add("pro:157:mid");
    state.selectedRecommendation = "p1-g1";
    state.manualRuneChoices.set("pro:157:mid", "p1-g1");
    const html2 = fn.renderSpecialistPlayers(pro_rows, "pro");
    const dom2 = new JSDOM(html2);
    try {
      const active_tab = dom2.window.document.querySelector("[data-specialist-player].is-active");
      assert.equal(active_tab?.dataset.specialistPlayer, "T1 Faker", "用户手动选定选手页签后不得被抢回焦点");
      assert.equal(state.selectedRecommendation, "p1-g1", "用户手动选定符文行后不得被抢回焦点");
    } finally {
      dom2.window.close();
    }
  } finally {
    dom.window.close();
  }
});

test("R337 P2：绝活哥透传 locked=1 与 enemy，同对位选手双置顶、自动切并拉取未扫同对位选手，手动选择不抢焦点", async () => {
  const mod = load_specialist_module();
  const urls = [];
  const data = {
    phase: "ChampSelect",
    gameId: 33721,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    players: [
      { isCurrent: true, teamId: 100, position: "mid", championId: 157, championLocked: true },
      { teamId: 200, position: "", inferredPosition: "mid", championId: 103, championName: "阿狸", championLocked: true },
    ],
  };
  const state = {
    section: "live",
    destroyed: false,
    runeSourceTab: "specialist",
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    selectedRecommendation: "",
    live: data,
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    manualLaneOpponent: new Map(),
    controllers: new Map(),
    settings: {},
  };

  const row_p0 = make_complete_spec_row("p0-other", 0, 1700000300000, "SpecZero", 61);
  const row_p1_other = make_complete_spec_row("p1-other", 1, 1700000400000, "SpecOne", 61);
  const row_p1_same = make_complete_spec_row("p1-same", 1, 1700000200000, "SpecOne", 103);

  const ensure = mod.create({
    state,
    specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid", self: data.players[0] }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: () => null,
    resolveLaneEnemyId: (d) => Number(mod.resolve_lane_enemy(state, d, (v) => v)?.enemy?.championId || 0),
    renderLive: () => {},
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    api: async (url_str) => {
      const u = new URL(url_str, "http://local");
      urls.push(u);
      const player_idx = Number(u.searchParams.get("player"));
      if (player_idx === 0) {
        return {
          position: "mid",
          players: [
            { index: 0, playerName: "SpecZero", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: false },
            { index: 1, playerName: "SpecOne", tagLine: "KR1", region: "kr", state: "idle", hasSameMatchup: true, sameMatchupCount: 1 },
          ],
          runes: [row_p0],
          pending: false,
          waitSeconds: 0,
        };
      }
      return {
        position: "mid",
        players: [
          { index: 0, playerName: "SpecZero", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: false },
          { index: 1, playerName: "SpecOne", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: true, sameMatchupCount: 1 },
        ],
        runes: [row_p0, row_p1_other, row_p1_same],
        pending: false,
        waitSeconds: 0,
      };
    },
  });

  await ensure(data);
  await new Promise(setImmediate);

  assert.equal(urls.length, 2, "首位非同对位而次位 hasSameMatchup 且未加载时应自动切并拉取次位完整行");
  assert.equal(urls[0].searchParams.get("enemy"), "103");
  assert.equal(urls[0].searchParams.get("locked"), "1");
  assert.equal(urls[1].searchParams.get("player"), "1");
  assert.equal(urls[1].searchParams.get("enemy"), "103");
  assert.equal(urls[1].searchParams.get("locked"), "1");

  const prep = mod.prepare_matchup_groups({
    state,
    data,
    items: state.specialistRunes.get("157:mid"),
    source: "specialist",
    meta: { players: state.specialistPlayers.get("157:mid") },
    target: { key: "157:mid" },
    live_position_value: (v) => v,
  });
  assert.equal(prep.limited[0].key, "SpecOne#KR1", "含同对位绝活哥应排第 1 位");
  assert.equal(prep.active_key, "SpecOne#KR1", "未手动选定时应自动聚焦第 1 位同对位绝活哥");
  assert.equal(prep.games[0].choiceKey, "p1-same", "同对位完整行应置顶第 1 行");
  assert.equal(state.selectedRecommendation, "p1-same", "应自动选中第 1 行同对位符文");

  // 手动点选 SpecZero 及其非同对位行后，不得抢焦点。
  state.specialistPlayerTabs.set("157:mid", "SpecZero#KR1");
  state.specialistManualTabs.add("157:mid");
  state.selectedRecommendation = "p0-other";
  state.manualRuneChoices.set("specialist:157:mid", "p0-other");
  const prep2 = mod.prepare_matchup_groups({
    state,
    data,
    items: state.specialistRunes.get("157:mid"),
    source: "specialist",
    meta: { players: state.specialistPlayers.get("157:mid") },
    target: { key: "157:mid" },
    live_position_value: (v) => v,
  });
  assert.equal(prep2.active_key, "SpecZero#KR1", "手动点选页签后不得抢焦点");
  assert.equal(state.selectedRecommendation, "p0-other", "手动点选符文行后不得抢焦点");
});

// ---------------------------------------------------------------------------
// 4. P4（0.13.23 收口三项）：切英雄重置页签、首位 empty 自动顺延、骨架屏分阶段动画
// ---------------------------------------------------------------------------

test("R337 P4-1：切换我方英雄（A -> B -> A）重置绝活哥与职业选手页签回第 1 位；同英雄锁定或刷新保留手动页签", () => {
  const state = {
    recommendationTab: "runes",
    recommendationTabTouched: true,
    runeSourceTab: "specialist",
    specialistPlayerTabs: new Map([["157:mid", "Spec2#KR1"], ["pro:157:mid", "GEN Chovy"]]),
    specialistManualTabs: new Set(["157:mid"]),
    proManualTabs: new Set(["pro:157:mid"]),
    manualRuneChoices: new Map([["specialist:157:mid", "spec-2"]]),
    specialistAutoSkipEmpty: new Set(["157:mid#0"]),
  };
  const fn = compile_from_source(gameplay_source, ["resetRecommendationTabsOnChampionChange", "liveRecommendationChampionId"], {
    state,
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    liveRecommendationTarget: (d) => {
      const self = d?.players?.find((p) => p.isCurrent);
      const cid = (Number(self?.championId) || Number(self?.championPickIntent) || 0);
      return cid > 0 ? { championId: cid, key: `${cid}:mid` } : null;
    },
  });

  const hero_a_hover = { players: [{ isCurrent: true, championId: 0, championPickIntent: 157, championLocked: false }] };
  const hero_a_locked = { players: [{ isCurrent: true, championId: 157, championPickIntent: 0, championLocked: true }] };
  const hero_b_hover = { players: [{ isCurrent: true, championId: 0, championPickIntent: 238, championLocked: false }] };

  // 同英雄预选 -> 锁定：必须保留手动页签和手动符文记忆！
  fn.resetRecommendationTabsOnChampionChange(hero_a_hover, hero_a_locked);
  assert.equal(state.specialistPlayerTabs.get("157:mid"), "Spec2#KR1", "同英雄锁定必须保留绝活哥手动页签");
  assert.equal(state.specialistPlayerTabs.get("pro:157:mid"), "GEN Chovy", "同英雄锁定必须保留职业手动页签");
  assert.equal(state.specialistManualTabs.has("157:mid"), true);

  // A -> B：清空全部选手页签和手动记忆。
  fn.resetRecommendationTabsOnChampionChange(hero_a_hover, hero_b_hover);
  assert.equal(state.specialistPlayerTabs.size, 0, "切英雄 A -> B 应清空选手页签记忆");
  assert.equal(state.specialistManualTabs.size, 0);
  assert.equal(state.proManualTabs.size, 0);
  assert.equal(state.manualRuneChoices.size, 0);
  assert.equal(state.specialistAutoSkipEmpty.size, 0);

  // 在 B 下点选第 2 位，再切回 A（B -> A）：同样清空，回到第 1 位。
  state.specialistPlayerTabs.set("238:mid", "Zed2#KR1");
  state.specialistManualTabs.add("238:mid");
  fn.resetRecommendationTabsOnChampionChange(hero_b_hover, hero_a_hover);
  assert.equal(state.specialistPlayerTabs.size, 0, "切回 A（B -> A）同样重置回第 1 位");
});

test("R337 P4-2：绝活哥首位 state=empty 自动顺延第 2 位并触发扫描；全空显空态不循环；waiting 限流绝不顺延", async () => {
  const mod = load_specialist_module();

  // 场景 A：P0 empty -> 自动顺延 P1（ready），立即触发 player=1 扫描。
  {
    const clock = make_fake_clock();
    const asked_players = [];
    const state = {
      section: "live",
      destroyed: false,
      liveGameGeneration: 1,
      riotKeyGeneration: 1,
      live: { phase: "ChampSelect", championId: 157, position: "mid" },
      specialistRunes: new Map(),
      specialistRuneFlights: new Map(),
      specialistRuneFlightTokens: new Map(),
      specialistRuneFailures: new Map(),
      specialistPlayerTabs: new Map(),
      specialistManualTabs: new Set(),
      controllers: new Map(),
    };
    const ensure = mod.create({
      state,
      specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
      recommendationQueueHasTopPlayers: () => true,
      recordSpecialistRuneClientSkip: () => {},
      liveRecommendationsFor: () => null,
      noteChampSelectReady: () => {},
      specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
      specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
      specialistRuneFailure: () => null,
      renderLive: () => {},
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
      setTimeout: clock.setTimeout,
      clearTimeout: clock.clearTimeout,
      api: async (url_str) => {
        const p = Number(new URL(url_str, "http://local").searchParams.get("player"));
        asked_players.push(p);
        if (p === 0) {
          return {
            position: "mid",
            players: [
              { index: 0, playerName: "Empty0", tagLine: "KR1", region: "kr", state: "empty" },
              { index: 1, playerName: "Good1", tagLine: "KR1", region: "kr", state: "idle" },
              { index: 2, playerName: "Idle2", tagLine: "KR1", region: "kr", state: "idle" },
            ],
            runes: [],
            pending: false,
            waitSeconds: 0,
          };
        }
        return {
          position: "mid",
          players: [
            { index: 0, playerName: "Empty0", tagLine: "KR1", region: "kr", state: "empty" },
            { index: 1, playerName: "Good1", tagLine: "KR1", region: "kr", state: "ready" },
            { index: 2, playerName: "Idle2", tagLine: "KR1", region: "kr", state: "idle" },
          ],
          runes: [make_complete_spec_row("good-1", 1, 1700000200000, "Good1")],
          pending: false,
          waitSeconds: 0,
        };
      },
    });
    await ensure(state.live);
    await clock.flush();
    assert.deepEqual(asked_players, [0, 1], "首位 empty 应自动顺延扫描第 2 位");
    assert.equal(state.specialistPlayerTabs.get("157:mid"), "Good1#KR1");
    assert.equal(state.specialistRunes.get("157:mid")?.[0]?.key, "good-1");
  }

  // 场景 B：全部 3 位候选都确认 empty -> 依次尝试 0 -> 1 -> 2 后停止，不循环，展示空态。
  {
    const clock = make_fake_clock();
    const asked_players = [];
    const state = {
      section: "live",
      destroyed: false,
      liveGameGeneration: 1,
      riotKeyGeneration: 1,
      live: { phase: "ChampSelect", championId: 157, position: "mid" },
      specialistRunes: new Map(),
      specialistRuneFlights: new Map(),
      specialistRuneFlightTokens: new Map(),
      specialistRuneFailures: new Map(),
      specialistPlayerTabs: new Map(),
      specialistManualTabs: new Set(),
      controllers: new Map(),
    };
    const ensure = mod.create({
      state,
      specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
      recommendationQueueHasTopPlayers: () => true,
      recordSpecialistRuneClientSkip: () => {},
      liveRecommendationsFor: () => null,
      noteChampSelectReady: () => {},
      specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
      specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
      specialistRuneFailure: () => null,
      renderLive: () => {},
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
      setTimeout: clock.setTimeout,
      clearTimeout: clock.clearTimeout,
      api: async (url_str) => {
        const p = Number(new URL(url_str, "http://local").searchParams.get("player"));
        asked_players.push(p);
        return {
          position: "mid",
          players: [
            { index: 0, playerName: "E0", tagLine: "KR1", region: "kr", state: p >= 0 ? "empty" : "idle" },
            { index: 1, playerName: "E1", tagLine: "KR1", region: "kr", state: p >= 1 ? "empty" : "idle" },
            { index: 2, playerName: "E2", tagLine: "KR1", region: "kr", state: p >= 2 ? "empty" : "idle" },
          ],
          runes: [],
          pending: false,
          waitSeconds: 0,
        };
      },
    });
    await ensure(state.live);
    await clock.flush();
    assert.deepEqual(asked_players, [0, 1, 2], "全空时应逐个顺延一次后停止，不得循环回跳");
    assert.deepEqual(state.specialistRunes.get("157:mid"), []);
  }

  // 场景 C：首位 state === "waiting"（限流等待额度）绝不顺延！
  {
    const clock = make_fake_clock();
    const asked_players = [];
    const state = {
      section: "live",
      destroyed: false,
      liveGameGeneration: 1,
      riotKeyGeneration: 1,
      live: { phase: "ChampSelect", championId: 157, position: "mid" },
      specialistRunes: new Map(),
      specialistRuneFlights: new Map(),
      specialistRuneFlightTokens: new Map(),
      specialistRuneFailures: new Map(),
      specialistPlayerTabs: new Map(),
      specialistManualTabs: new Set(),
      controllers: new Map(),
    };
    const ensure = mod.create({
      state,
      specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
      recommendationQueueHasTopPlayers: () => true,
      recordSpecialistRuneClientSkip: () => {},
      liveRecommendationsFor: () => null,
      noteChampSelectReady: () => {},
      specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
      specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
      specialistRuneFailure: () => null,
      renderLive: () => {},
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
      setTimeout: clock.setTimeout,
      clearTimeout: clock.clearTimeout,
      api: async (url_str) => {
        const p = Number(new URL(url_str, "http://local").searchParams.get("player"));
        asked_players.push(p);
        return {
          position: "mid",
          players: [
            { index: 0, playerName: "Wait0", tagLine: "KR1", region: "kr", state: "waiting" },
            { index: 1, playerName: "Idle1", tagLine: "KR1", region: "kr", state: "idle" },
          ],
          runes: [],
          pending: true,
          waitSeconds: 3,
        };
      },
    });
    await ensure(state.live);
    await clock.flush();
    assert.deepEqual(asked_players, [0], "限流 waiting 状态绝不可顺延到第 2 位");
    assert.equal(state.specialistPlayerTabs.get("157:mid"), undefined);
    mod.cancelAll(state);
  }
});

test("R337 P4-3：骨架屏动画在 ChampSelect 为 infinite，在 GameStart/InProgress/Reconnect 为 10 次静止，reduced-motion 禁用", () => {
  const skel_start = gameplay_css.indexOf("@keyframes specialist-skeleton-breathe");
  const skel_end = gameplay_css.indexOf(".sg-skills .skill-priority-summary", skel_start);
  assert.ok(skel_start >= 0 && skel_end > skel_start);
  const block = gameplay_css.slice(skel_start, skel_end);

  // 选人阶段（无 data-in-game）：infinite 循环。
  assert.match(block, /\.specialist-player-skeleton-row\s*\{[^}]*animation:\s*specialist-skeleton-breathe\s+1\.5s\s+ease-in-out\s+infinite/);
  assert.match(block, /\.specialist-player-skeleton-row::after\s*\{[^}]*animation:\s*specialist-skeleton-shimmer\s+1\.5s\s+ease-in-out\s+infinite/);

  // 对局进行中（:root[data-in-game]）：最多播放 10 次（15 秒）后静止。
  assert.match(block, /:root\[data-in-game\]\s+\.specialist-player-skeleton-row\s*\{[^}]*animation:\s*specialist-skeleton-breathe\s+1\.5s\s+ease-in-out\s+10\s+forwards/);
  assert.match(block, /:root\[data-in-game\]\s+\.specialist-player-skeleton-row::after\s*\{[^}]*animation:\s*specialist-skeleton-shimmer\s+1\.5s\s+ease-in-out\s+10\s+forwards/);

  // prefers-reduced-motion 禁用两种阶段下的骨架屏动画。
  assert.match(block, /@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{[^}]*\.specialist-player-skeleton-row,\s*:root\[data-in-game\]\s+\.specialist-player-skeleton-row\s*\{\s*animation:\s*none;/);

  // 校验 updateBeacon 正确按阶段切换 :root[data-in-game]（ChampSelect 移除，GameStart/InProgress/Reconnect 开启）。
  const dom = new JSDOM("<!doctype html><html><body></body></html>");
  try {
    const state = { beacon: { active: false, acked: false, phase: "" }, section: "live" };
    const { updateBeacon } = compile_from_source(gameplay_source, ["updateBeacon"], {
      state,
      beaconPhases: new Set(["ChampSelect", "GameStart", "InProgress", "Reconnect"]),
      globalThis: { document: dom.window.document },
      renderBeacon: () => {},
    });
    updateBeacon("ChampSelect");
    assert.equal(dom.window.document.documentElement.hasAttribute("data-in-game"), false, "ChampSelect 不得设置 data-in-game");
    for (const phase of ["GameStart", "InProgress", "Reconnect"]) {
      updateBeacon(phase);
      assert.equal(dom.window.document.documentElement.hasAttribute("data-in-game"), true, `${phase} 必须设置 data-in-game`);
    }
    updateBeacon("ChampSelect");
    assert.equal(dom.window.document.documentElement.hasAttribute("data-in-game"), false, "回到 ChampSelect 应清除 data-in-game");
  } finally {
    dom.window.close();
  }
});
