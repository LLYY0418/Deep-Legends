"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compile_from_source, escapeHTML } = require("./r188-harness.cjs");

const gameplay_source = read("gameplay.js");
const specialist_source = read("live-specialist-runes.js");
const tactics_source = read("live-tactics.js");
const tactics_css = fs.readFileSync(path.join(__dirname, "live-tactics.css"), "utf8");
const index_html = fs.readFileSync(path.join(__dirname, "index.html"), "utf8");

function load_specialist_module(extra = {}) {
  const win = { deepLegendsSections: { register() {} }, ...extra };
  new Function("window", "globalThis", specialist_source)(win, win);
  return win.deepLegendsSpecialistRunes;
}

function load_tactics_factory(extra = {}) {
  const win = { deepLegendsSections: { register() {} }, ...extra };
  new Function("window", "globalThis", tactics_source)(win, win);
  return win.deepLegendsLiveTactics;
}

function make_fake_clock(start_ms = 200000) {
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
      for (let i = 0; i < 12; i += 1) await Promise.resolve();
    },
  };
}

function make_spec_row(key, player_index, played_at, player_name, opp_id = 61) {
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

function make_champselect_data(overrides = {}) {
  return {
    phase: "ChampSelect",
    available: true,
    gameId: 33801,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    myTeamBans: [11, 22],
    theirTeamBans: [33],
    players: [
      {
        cellId: 0,
        isCurrent: true,
        isAlly: true,
        teamId: 100,
        position: "middle",
        championId: 0,
        championPickIntent: 157,
        championLocked: false,
        championName: "亚索",
        primaryPosition: "mid",
        spell1Id: 4,
        spell2Id: 14,
      },
      {
        cellId: 1,
        isCurrent: false,
        isAlly: true,
        teamId: 100,
        position: "jungle",
        championId: 64,
        championPickIntent: 0,
        championLocked: true,
        championName: "盲僧",
      },
      {
        cellId: 5,
        isCurrent: false,
        isAlly: false,
        teamId: 200,
        position: "",
        inferredPosition: "mid",
        championId: 103,
        championPickIntent: 0,
        championLocked: true,
        championName: "阿狸",
      },
    ],
    ...overrides,
  };
}

// ---------------------------------------------------------------------------
// 1. P1 前端：350ms 名单预热 / 550ms 轻扫 / 切走双取消 / 取消不冷却 / 已 ready 不重复发 / 同对位 pending 深扫
// ---------------------------------------------------------------------------

test("R338 P1：350ms 发 warmOnly=1 预热、550ms 发轻扫，切走立即中止在途 warm 与 runes 控制器", async () => {
  const clock = make_fake_clock();
  const spec_mod = load_specialist_module();
  const api_calls = [];
  const aborted_keys = [];
  const pending_requests = new Map();

  const state = {
    destroyed: false,
    section: "live",
    beacon: { phase: "ChampSelect" },
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    liveExpectedGameId: 33801,
    live: make_champselect_data(),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationRosters: new Map(),
    livePositionOverride: new Map(),
    laneMatchupCandidates: new Map(),
    laneMatchupPairs: new Map(),
    laneMatchupLanes: new Map(),
    manualLaneOpponent: new Map(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    controllers: new Map(),
  };

  const compiled = compile_from_source(gameplay_source, [
    "mergeChampSelectFields",
    "scheduleChampSelectLoads",
    "applyChampSelectLite",
    "resetRecommendationTabsOnChampionChange",
    "liveRecommendationChampionId",
    "liveRecommendationTarget",
    "liveRecommendationsFor",
    "recommendationQueueHasTopPlayers",
    "specialistPosition",
    "specialistRequestTarget",
    "proRequestTarget",
    "livePositionValue",
    "effectiveSelfPosition",
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "laneMatchupTier",
    "laneMatchupOwnChampionId",
    "laneMatchupOwnLocked",
    "laneMatchupCandidateKey",
    "laneMatchupPairKey",
    "ensureSpecialistRunes",
    "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive",
    "specialistRuneFailure",
  ], {
    state,
    URLSearchParams,
    Date: { now: clock.now },
    performance: { now: clock.now },
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    globalThis: { deepLegendsSpecialistRunes: spec_mod },
    window: { deepLegendsSpecialistRunes: spec_mod, deepLegendsSections: { load: async () => {} } },
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    requestSpecialistRunes: null,
    connected: () => true,
    normalizeLiveGameId: (v) => Number(v) || 0,
    liveAugmentRecommendationSource: () => "",
    liveRecommendationTier: () => "emerald_plus",
    championDisplayName: (id) => `英雄${id}`,
    noteChampSelectLatency: () => {},
    noteChampSelectReady: () => {},
    recordSpecialistRuneClientSkip: () => {},
    recordItemSetClientDiagnostic: () => {},
    retainRuneStarterItems: spec_mod.retainRuneStarterItems,
    ensurePerks: () => {},
    ensureLiveRecommendations: () => {},
    ensureProRunes: () => {},
    ensureLaneMatchupCandidates: () => {},
    ensureFastClientRecommendation: () => {},
    renderLive: () => {},
    api: (url_str, _opts, ctrl_key) => new Promise((resolve, reject) => {
      const u = new URL(url_str, "http://local");
      api_calls.push({ url: u, ctrl_key });
      state.controllers.set(ctrl_key, {
        abort() {
          aborted_keys.push(ctrl_key);
          const err = new Error("cancelled");
          err.name = "RequestCancelled";
          reject(err);
        },
      });
      pending_requests.set(ctrl_key, { resolve, reject, url: u });
    }),
  });

  // 1) 预选英雄 157：350ms 触发 warmOnly=1（controller 为 live-specialist-warm:157:mid），550ms 前不发正式轻扫。
  compiled.scheduleChampSelectLoads(state.live);
  await clock.advance(349);
  assert.equal(api_calls.length, 0);
  await clock.advance(1);
  assert.equal(api_calls.length, 1);
  assert.equal(api_calls[0].url.searchParams.get("warmOnly"), "1");
  assert.equal(api_calls[0].url.searchParams.get("complete"), "0");
  assert.equal(api_calls[0].ctrl_key, "live-specialist-warm:157:middle");

  // 2) 在 warmOnly 尚未返回时于 450ms 切走预选英雄到 238 -> 立即中止 live-specialist-warm:157:middle。
  await clock.advance(100);
  state.live.players[0].championPickIntent = 238;
  compiled.scheduleChampSelectLoads(state.live);
  await clock.flush();
  assert.ok(aborted_keys.includes("live-specialist-warm:157:middle"), "切走预选英雄应立即中止在途 warmOnly 名单预热");
  assert.equal(state.specialistRuneFailures.size, 0, "中止预热绝不可写入失败冷却");

  // 3) 238 停稳 350ms 发 warmOnly=1 并完成，550ms 发正式轻扫 locked=0，随后在 600ms 切走到 91 -> 中止在途长轮询。
  await clock.advance(350);
  const warm238 = pending_requests.get("live-specialist-warm:238:middle");
  assert.ok(warm238, "238 停稳 350ms 应发起 warmOnly=1");
  warm238.resolve({ position: "mid", players: [{ index: 0, playerName: "ZedAce", tagLine: "KR1", region: "kr", state: "idle" }], runes: [], pending: false });
  await clock.advance(199);
  assert.equal(pending_requests.has("live-specialist-runes:238:middle"), false, "549ms 时不得提前发正式轻扫");
  await clock.advance(1);
  assert.ok(pending_requests.has("live-specialist-runes:238:middle"), "550ms 时应发起正式轻扫");
  assert.equal(pending_requests.get("live-specialist-runes:238:middle").url.searchParams.get("locked"), "0");

  state.live.players[0].championPickIntent = 91;
  compiled.scheduleChampSelectLoads(state.live);
  await clock.flush();
  assert.ok(aborted_keys.includes("live-specialist-runes:238:middle"), "切走预选英雄应立即中止在途绝活哥正式轻扫");
});

test("R338 P1：RequestCancelled / reason=canceled 绝不进入 60s 冷却；已 ready 英雄重复调度 0 重复请求", async () => {
  const clock = make_fake_clock();
  const spec_mod = load_specialist_module();
  const urls = [];
  const state = {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    live: make_champselect_data(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    controllers: new Map(),
  };

  let mode = "abort";
  const ensure = spec_mod.create({
    state,
    specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid", self: state.live.players[0] }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: (raw) => (raw && typeof raw === "object" ? raw : null),
    resolveLaneEnemyId: () => 103,
    renderLive: () => {},
    retainRuneStarterItems: spec_mod.retainRuneStarterItems,
    ensurePerks: () => {},
    api: async (url_str) => {
      urls.push(new URL(url_str, "http://local"));
      if (mode === "abort") {
        const err = new Error("aborted");
        err.name = "RequestCancelled";
        throw err;
      }
      if (mode === "backend-canceled") {
        return { position: "mid", players: [], runes: [], pending: false, reason: "canceled" };
      }
      return {
        position: "mid",
        players: [{ index: 0, playerName: "Ace0", tagLine: "KR1", region: "kr", state: "ready" }],
        runes: [make_spec_row("r0", 0, 1700000100000, "Ace0", 61)],
        pending: false,
        waitSeconds: 0,
      };
    },
  });

  // 1) 前端 RequestCancelled 不进 60s 冷却。
  await ensure(state.live, { locked: false });
  assert.equal(state.specialistRuneFailures.size, 0, "RequestCancelled 不得写入 specialistRuneFailures");
  assert.equal(state.specialistPlayerFailures?.size || 0, 0, "RequestCancelled 不得写入 specialistPlayerFailures");

  // 2) 后端返回 reason="canceled" 同样不进 60s 冷却。
  mode = "backend-canceled";
  await ensure(state.live, { locked: false });
  assert.equal(urls.length, 2, "切回后应立即允许再次请求");
  assert.equal(state.specialistRuneFailures.size, 0, "reason=canceled 不得写入失败冷却");
  assert.equal(state.specialistPlayerFailures?.size || 0, 0);

  // 3) 正式返回 ready（1~3 行）后，多次重复调用均跳过，不再发 0ms HTTP 请求。
  mode = "ready";
  await ensure(state.live, { locked: false });
  assert.equal(urls.length, 3);
  await ensure(state.live, { locked: false });
  await ensure(state.live, { locked: false });
  assert.equal(urls.length, 3, "已 ready 的未锁定英雄重复调用不得重发 HTTP 请求");

  // 锁定升级仅发 1 次 locked=1，完成后重复调用同样 0 重复请求。
  state.live.players[0].championId = 157;
  state.live.players[0].championLocked = true;
  await ensure(state.live, { locked: true });
  assert.equal(urls.length, 4);
  assert.equal(urls[3].searchParams.get("locked"), "1");
  await ensure(state.live, { locked: true });
  await ensure(state.live, { locked: true });
  assert.equal(urls.length, 4, "已 ready 的已锁定英雄重复定时刷新不得重发 0ms HTTP 请求");
  await clock.flush();
});

test("R338 P1：同对位深扫 state=ready 且 pending=true 时继续 since 长轮询至 pending=false，稳定保留已选符文行", async () => {
  const spec_mod = load_specialist_module();
  const urls = [];
  const data = make_champselect_data();
  data.players[0].championId = 157;
  data.players[0].championLocked = true;

  const state = {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    runeSourceTab: "specialist",
    selectedRecommendation: "",
    live: data,
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    controllers: new Map(),
  };

  const reg1 = make_spec_row("spec-0", 0, 1700000300000, "Ace0", 61);
  const reg2 = make_spec_row("spec-1", 0, 1700000200000, "Ace0", 238);
  const reg3 = make_spec_row("spec-2", 0, 1700000100000, "Ace0", 7);
  const same_row = make_spec_row("spec-0", 0, 1700000400000, "Ace0", 103); // 同对位新行插入到 key="spec-0"，原 reg1 键顺延为 "spec-1"
  const reg1_shifted = { ...reg1, key: "spec-1" };
  const reg2_shifted = { ...reg2, key: "spec-2" };

  let step = 0;
  const ensure = spec_mod.create({
    state,
    specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid", self: data.players[0] }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: () => null,
    resolveLaneEnemyId: () => 103,
    renderLive: () => {
      // 用户在深扫结果到达前手动选中了第 1 条常规行 reg1（原 key="spec-0"）。
      if (step === 1 && !state.selectedRecommendation) {
        state.selectedRecommendation = "spec-0";
        state.manualRuneChoices.set("specialist:157:mid", "spec-0");
      }
    },
    retainRuneStarterItems: spec_mod.retainRuneStarterItems,
    ensurePerks: () => {},
    api: async (url_str) => {
      urls.push(new URL(url_str, "http://local"));
      step += 1;
      if (step === 1) {
        // 已有 3 条常规行且 state="ready"，但同对位深扫仍在后台跑 -> pending: true, revision: 1。
        return {
          position: "mid",
          players: [{ index: 0, playerName: "Ace0", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: false }],
          runes: [reg1, reg2, reg3],
          revision: 1,
          pending: true,
          waitSeconds: 0,
        };
      }
      // 第 2 帧：深扫命中同对位阿狸，revision 升至 2，pending 收敛为 false。
      return {
        position: "mid",
        players: [{ index: 0, playerName: "Ace0", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: true, sameMatchupCount: 1 }],
        runes: [same_row, reg1_shifted, reg2_shifted],
        revision: 2,
        pending: false,
        waitSeconds: 0,
      };
    },
  });

  await ensure(data, { locked: true });
  assert.equal(urls.length, 2, "state=ready 但 pending=true 时必须继续以 since=1 长轮询直到 pending=false");
  assert.equal(urls[1].searchParams.get("complete"), "1");
  assert.equal(urls[1].searchParams.get("since"), "1");
  assert.equal(state.specialistPlayers.get("157:mid")[0].hasSameMatchup, true, "应刷新 hasSameMatchup 标记");
  const final_rows = state.specialistRunes.get("157:mid");
  assert.ok(final_rows.some((r) => r.opponentChampionId === 103), "应合并新增的同对位对局行");
  // reg1 的 key 从 spec-0 变为 spec-1，用户原选中的 reg1 身份应稳定迁移到 spec-1 而不是误跳到新插入的 spec-0。
  assert.equal(state.selectedRecommendation, "spec-1", "重编号后仍应稳定保留用户原选中行（按 title+playedAt）");
});

// ---------------------------------------------------------------------------
// 2. P2 训练模式 / 自定义房间无系统分路自动回退与对位识别
// ---------------------------------------------------------------------------

test("R338 P2：训练模式 InProgress 无系统分路时按 primaryPosition / 惩戒 / 手动覆盖回退，识别 5 敌方电脑对位与双置顶；空英雄空态兼容", () => {
  const spec_mod = load_specialist_module();
  const state = {
    live: null,
    livePositionOverride: new Map(),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    manualLaneOpponent: new Map(),
    laneMatchupLanes: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    proManualTabs: new Set(),
    manualRuneChoices: new Map(),
    runeSourceTab: "pro",
    selectedRecommendation: "",
    champSelectLite: null,
  };

  const fn = compile_from_source(gameplay_source, [
    "mergeChampSelectFields",
    "livePositionValue",
    "livePositionDisplay",
    "effectiveSelfPosition",
    "liveRecommendationChampionId",
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "laneMatchupTier",
  ], {
    state,
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    liveAugmentRecommendationSource: (d) => (Number(d?.mapId) === 30 ? "arena" : Number(d?.mapId) === 12 && d?.gameMode === "KIWI" ? "hextech" : ""),
    liveRecommendationTier: () => "emerald_plus",
    liveRecommendationTarget: () => null,
    liveRecommendationsFor: (d) => d?.recommendations || null,
    championDisplayName: (id) => ({ 157: "亚索", 103: "阿狸", 64: "盲僧", 266: "亚托克斯", 222: "金克丝", 412: "锤石" }[id] || `英雄${id}`),
  });

  // 1) mergeChampSelectFields 同步 primaryPosition。
  const cs = make_champselect_data({
    players: [{ cellId: 0, isCurrent: true, isAlly: true, teamId: 100, position: "", championId: 0, championPickIntent: 0 }],
  });
  state.champSelectLite = {
    version: 5,
    gameId: 33801,
    cells: [{ cellId: 0, championId: 157, pickIntent: 0, locked: true, assignedPosition: "", primaryPosition: "middle", spell1Id: 4, spell2Id: 14 }],
  };
  const merged = fn.mergeChampSelectFields(cs);
  assert.equal(merged.players[0].primaryPosition, "mid", "mergeChampSelectFields 应同步并归一化 primaryPosition");

  // 2) 训练模式 InProgress（queueId=3140, gameMode="PRACTICETOOL", self.position=""），含 5 名敌方电脑。
  const practice_game = {
    phase: "InProgress",
    available: true,
    gameId: 33840,
    queueId: 3140,
    gameMode: "PRACTICETOOL",
    mapId: 11,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "", championId: 157, championName: "亚索", primaryPosition: "mid", spell1Id: 4, spell2Id: 14 },
      { isAlly: false, teamId: 200, position: "", championId: 266, championName: "亚托克斯", primaryPosition: "top" },
      { isAlly: false, teamId: 200, position: "", championId: 64, championName: "盲僧", primaryPosition: "jungle" },
      { isAlly: false, teamId: 200, position: "", championId: 103, championName: "阿狸", primaryPosition: "mid" },
      { isAlly: false, teamId: 200, position: "", championId: 222, championName: "金克丝", primaryPosition: "adc" },
      { isAlly: false, teamId: 200, position: "", championId: 412, championName: "锤石", primaryPosition: "support" },
    ],
  };
  state.live = practice_game;

  // (a) 默认按 primaryPosition 回退为 mid，自动识别对位阿狸(103)。
  assert.equal(fn.effectiveSelfPosition(practice_game), "mid");
  assert.equal(fn.laneMatchupContext(practice_game)?.enemy?.championId, 103, "训练模式应识别中路对位阿狸");
  const lane_mid = spec_mod.resolve_lane_enemy(state, practice_game, fn.livePositionValue, fn.laneMatchupContext, fn.effectiveSelfPosition);
  assert.equal(lane_mid.self_pos_known, true);
  assert.equal(lane_mid.enemies.length, 5, "训练模式应收集全部 5 名敌方电脑");
  assert.equal(lane_mid.enemy?.championId, 103);

  // 校验对位切换按钮和手动切菜单（含 5 名敌方电脑 + 自动）及职业选手同对位双置顶。
  const switch_html = spec_mod.render_matchup_switch({
    enemy_id: lane_mid.enemy.championId,
    enemy_name: lane_mid.enemy.championName,
    enemies: lane_mid.enemies,
    self_pos_known: lane_mid.self_pos_known,
    icon_figure: (_k, id, name) => `<img data-champion="${id}" alt="${name}">`,
    escape_html: escapeHTML,
  });
  assert.match(switch_html, /对位 阿狸/, "训练模式 InProgress 应显示「对位 阿狸」切换按钮");

  const dom = new JSDOM(`<body>${switch_html}</body>`);
  try {
    const trigger = dom.window.document.querySelector("[data-lane-matchup-switch]");
    const menu = spec_mod.open_lane_matchup_menu(trigger, {
      state,
      document: dom.window.document,
      live_position_value: fn.livePositionValue,
      lane_matchup_context: fn.laneMatchupContext,
      effective_self_position: fn.effectiveSelfPosition,
      champion_display_name: (id) => `英雄${id}`,
      icon_figure: (_k, id, name) => `<img data-champion="${id}" alt="${name}">`,
      escape_html: escapeHTML,
      render_live: () => {},
      ensure_lane_matchup_candidates: () => {},
      ensure_specialist_runes: () => {},
      pro_request_target: () => ({ key: "157:mid" }),
      specialist_request_target: () => ({ key: "157:mid" }),
    });
    const picks = [...menu.querySelectorAll("[data-lane-matchup-pick]")].map((n) => n.dataset.laneMatchupPick);
    assert.deepEqual(picks, ["266", "64", "103", "222", "412", "0"], "菜单应列出 5 名敌方电脑及自动选项");
    spec_mod.close_lane_matchup_menu(dom.window.document);
  } finally {
    dom.window.close();
  }

  const pro_groups = spec_mod.prepare_matchup_groups({
    state,
    data: practice_game,
    items: [
      { key: "p1", title: "T1 Faker", playerName: "Faker", eventLabel: "LCK", playedAt: 9000, opponentChampionId: 61 },
      { key: "p2", title: "BLG Knight", playerName: "Knight", eventLabel: "LPL", playedAt: 8000, opponentChampionId: 103 },
    ],
    source: "pro",
    meta: null,
    target: { key: "157:mid" },
    live_position_value: fn.livePositionValue,
    lane_matchup_context: fn.laneMatchupContext,
    effective_self_position: fn.effectiveSelfPosition,
  });
  assert.equal(pro_groups.limited[0].key, "BLG Knight", "训练模式识别对位后应触发同对位双置顶");
  assert.equal(state.selectedRecommendation, "p2");

  // (b) 携带惩戒（spell2Id=11）时优先回退 jungle -> 自动识别敌方打野盲僧(64)。
  practice_game.players[0].spell2Id = 11;
  assert.equal(fn.effectiveSelfPosition(practice_game), "jungle", "训练模式带惩戒应优先回退为 jungle");
  assert.equal(fn.laneMatchupContext(practice_game)?.enemy?.championId, 64);

  // (c) 手动覆盖分路 livePositionOverride 优先于惩戒与 primaryPosition -> top 识别亚托克斯(266)。
  state.livePositionOverride.set("157:PRACTICETOOL:11", "top");
  assert.equal(fn.effectiveSelfPosition(practice_game), "top", "手动分路覆盖优先级应高于惩戒与主分路");
  assert.equal(fn.laneMatchupContext(practice_game)?.enemy?.championId, 266);

  // (d) 娱乐模式（大乱斗 / 斗魂）与空英雄空分路均返回 ""，保持空态兼容。
  assert.equal(fn.effectiveSelfPosition({ phase: "InProgress", gameMode: "ARAM", mapId: 12, players: [{ isCurrent: true, position: "", championId: 157, primaryPosition: "mid" }] }), "");
  assert.equal(fn.effectiveSelfPosition({ phase: "InProgress", gameMode: "CHERRY", mapId: 30, players: [{ isCurrent: true, position: "", championId: 157, primaryPosition: "mid" }] }), "");
  assert.equal(fn.effectiveSelfPosition({ phase: "ChampSelect", gameMode: "PRACTICETOOL", mapId: 11, players: [{ isCurrent: true, position: "", championId: 0, championPickIntent: 0 }] }), "");
});

// ---------------------------------------------------------------------------
// 3. P3 五维反制选人请求防乱点 & 顶栏胶囊 & R128 无口径红线
// ---------------------------------------------------------------------------

test("R338 P3：未锁定连换 8 个我方预选英雄 /api/gameplay/draft-coach 严格只发 1 次；顶栏反制胶囊与 Top 5 卡片合规渲染", async () => {
  const tactics_factory = load_tactics_factory();
  const api_calls = [];
  const data = make_champselect_data();
  const state = {
    destroyed: false,
    liveGameGeneration: 1,
    recommendationTab: "runes",
    live: data,
    laneMatchupPairs: new Map([["157:103:mid:emerald_plus", { status: "succeeded", data: { winRate: 47.6, games: 500 } }]]),
    laneMatchupCandidates: new Map(),
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };

  const coach_payload = {
    position: "mid",
    enemyChampionId: 103,
    tier: "emerald_plus",
    recommendations: [
      { championId: 157, championName: "亚索", score: 90.2, winRate: 53.1, counterDelta: 3.1, games: 1420, proWins: 2, proGames: 2, proPlayers: ["Chovy", "Knight"], synergyPartnerId: 64, synergyPartnerName: "盲僧", synergyWinRate: 55.4, masteryLevel: 7, tags: ["高分克制 +3.1%", "职业 2胜0负", "熟练"] },
      { championId: 7, championName: "乐芙兰", score: 86.0, winRate: 52.4, counterDelta: 2.4, games: 980, proWins: 1, proGames: 1, proPlayers: ["Faker"], tags: ["高分克制 +2.4%", "职业 1胜0负"] },
      { championId: 61, championName: "奥莉安娜", score: 84.5, winRate: 51.8, counterDelta: 1.8, games: 1100, tags: ["克制 +1.8%", "补法伤"] },
      { championId: 112, championName: "维克托", score: 82.1, winRate: 51.2, counterDelta: 1.2, games: 760, tags: ["克制 +1.2%"] },
      { championId: 134, championName: "辛德拉", score: 80.0, winRate: 50.9, counterDelta: 0.9, games: 640, tags: ["克制 +0.9%"] },
    ],
    teamAnalysis: {
      ally: { physicalPct: 62, magicPct: 30, truePct: 8, tags: ["偏物理", "强开团"] },
      enemy: { physicalPct: 24, magicPct: 68, truePct: 8, tags: ["偏法伤", "强回复"] },
      counterTips: ["宜水银鞋", "早做重伤", "留反手控"],
    },
  };

  const tactics = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => ({ 157: "亚索", 7: "乐芙兰", 61: "奥莉安娜", 112: "维克托", 134: "辛德拉", 103: "阿狸" }[id] || `英雄${id}`),
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${escapeHTML(name)}"></span>`,
    renderLive: () => {},
    api: async (url_str) => {
      api_calls.push(new URL(url_str, "http://local"));
      return coach_payload;
    },
  });

  // 1) 未锁定快速连切 8 个预选英雄：签名必须完全不变，/api/gameplay/draft-coach 严格只发 1 次！
  const hovers = [157, 238, 91, 7, 134, 61, 112, 84];
  const sigs = new Set();
  for (const cid of hovers) {
    data.players[0].championPickIntent = cid;
    sigs.add(tactics.draftCoachSignature(data));
    await tactics.ensureDraftCoach(data);
  }
  assert.equal(sigs.size, 1, "未锁定连换 8 个预选英雄时 draftCoachSignature 必须保持完全不变");
  assert.equal(api_calls.length, 1, "未锁定连换 8 个预选英雄时 /api/gameplay/draft-coach 必须严格只发 1 次");
  assert.equal(api_calls[0].pathname, "/api/gameplay/draft-coach");
  assert.equal(api_calls[0].searchParams.get("position"), "mid");
  assert.equal(api_calls[0].searchParams.get("enemyChampionId"), "103");
  assert.equal(api_calls[0].searchParams.get("allyChampionIds"), "64", "未锁定的本人预选英雄绝不可出现在 allyChampionIds 中");
  assert.equal(api_calls[0].searchParams.get("enemyChampionIds"), "103");
  assert.equal(api_calls[0].searchParams.get("bannedChampionIds"), "11,22,33");
  assert.ok(state.draftCoachCache.has([...sigs][0]), "响应应写入 state.draftCoachCache");

  // 2) 顶栏反制胶囊集成 renderLaneMatchupCard：展示前 4 个反制英雄、带完整 tooltip 且保留「对位 阿狸偏劣势 47.6%」。
  data.players[0].championPickIntent = 157;
  const matchup_fn = compile_from_source(gameplay_source, [
    "laneMatchupEnemies",
    "laneMatchupInference",
    "laneMatchupContext",
    "laneMatchupOwnChampionId",
    "laneMatchupOwnLocked",
    "laneMatchupTier",
    "laneMatchupCandidateKey",
    "laneMatchupPairKey",
    "recordLaneMatchupCardDiagnostic",
    "renderLaneMatchupCard",
  ], {
    state,
    globalThis: { deepLegendsLiveTactics: tactics },
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    escapeHTML,
    rate: (v) => `${Number(v).toFixed(1)}%`,
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${escapeHTML(name)}"></span>`,
    recordItemSetClientDiagnostic: () => {},
  });

  const topbar_html = matchup_fn.renderLaneMatchupCard(data, {});
  const dom = new JSDOM(`<body>${topbar_html}</body>`);
  try {
    assert.match(dom.window.document.body.textContent, /对位 阿狸偏劣势 47\.6%/, "叠加反制胶囊不得破坏对位胜率文本契约");
    const pills = [...dom.window.document.querySelectorAll(".draft-coach-pill")];
    assert.equal(pills.length, 4, "顶栏反制胶囊应展示前 4 个反制英雄");
    assert.match(pills[0].dataset.tooltip, /高分克制 \+3\.1% · 职业 2胜0负 · 熟练/, "胶囊 tooltip 应包含完整标签");
    assert.match(pills[0].textContent, /\+3\.1%/);
  } finally {
    dom.window.close();
  }

  // 3) 校验未锁定时「对位与战术」展开 Top 5，锁定后自动收起为折叠条，且全篇严格遵守 R128 红线。
  const unlocked_board = tactics.render(data);
  assert.match(unlocked_board, /data-tactics-section="draft"/);
  assert.equal((unlocked_board.match(/data-draft-rec="/g) || []).length, 5, "Top 5 推荐卡应完整展示 5 位反制英雄");
  assert.doesNotMatch(unlocked_board, /tactics-draft-collapse/, "未锁定时 Top 5 推荐卡应展开");
  assert.doesNotMatch(unlocked_board, /统计口径|贝叶斯收缩|仅描述关联|样本估算|免责声明/, "严格遵守 R128 界面文案红线");

  data.players[0].championId = 157;
  data.players[0].championLocked = true;
  assert.equal(tactics.renderTopbarPills(data), "", "锁定我方英雄后顶栏反制胶囊应隐藏");
  const locked_board = tactics.render(data);
  assert.doesNotMatch(locked_board, /data-tactics-section="draft"/, "新签名缓存到达前不渲染旧反制推荐卡");
  // 锁定后 allyLocked 改变，把同份推荐缓存给新签名以验证收起态渲染。
  state.draftCoachCache.set(tactics.draftCoachSignature(data), coach_payload);
  const locked_board_cached = tactics.render(data);
  assert.match(locked_board_cached, /<details class="tactics-draft-collapse">/, "锁定我方英雄后 Top 5 推荐卡应自动收起为折叠条");
});

// ---------------------------------------------------------------------------
// 4. P4 「对位与战术」页签命名兼容、四大模块完整渲染、0 inline style、手动点击应用符文与懒加载边界
// ---------------------------------------------------------------------------

test("R338 P4：海斗/斗魂保留「详情」页签，峡谷开启独立「战术」4 页签且「详情」统一复名，资源不进首屏", () => {
  const { recommendationTabSpecs } = compile_from_source(gameplay_source, ["recommendationTabSpecs"], {});
  assert.deepEqual(recommendationTabSpecs({ hasRunes: false, hasAugments: true }), [["build", "海克斯与出装"], ["insight", "详情"]]);
  assert.deepEqual(recommendationTabSpecs({ hasRunes: true, hasAugments: true }), [["runes", "符文"], ["build", "海克斯与出装"], ["insight", "详情"]]);
  assert.deepEqual(recommendationTabSpecs({ hasRunes: true, hasAugments: false }), [["runes", "符文"], ["insight", "详情"], ["build", "出装与技能"]]);
  assert.deepEqual(recommendationTabSpecs({ hasRunes: true, hasAugments: false, hasTactics: true }), [["runes", "符文"], ["tactics", "战术"], ["insight", "详情"], ["build", "出装与技能"]]);
  assert.deepEqual(recommendationTabSpecs({ hasRunes: false, hasAugments: false }), [["insight", "详情"], ["build", "出装与技能"]]);

  assert.equal(index_html.includes("live-tactics.js"), false, "live-tactics.js 不得进入首屏 index.html");
  assert.equal(index_html.includes("live-tactics.css"), false, "live-tactics.css 不得进入首屏 index.html");
  assert.doesNotMatch(tactics_css, /#[0-9A-Fa-f]{3,8}\b/, "live-tactics.css 不得硬编码任何 hex 颜色");
});

test("R338 P4：「对位与战术」四大模块完整渲染（SVG 伤害条/时长走势/差异符文/针对装/冷却窗口/26.24 改动），0 style 属性，点击才写入符文", async () => {
  const tactics_factory = load_tactics_factory();
  const data = make_champselect_data();
  data.players[0].championId = 157;
  data.players[0].championLocked = true;

  const post_calls = [];
  const toasts = [];
  const state = {
    destroyed: false,
    liveGameGeneration: 1,
    recommendationTab: "tactics",
    applyRuneSpells: true,
    live: data,
    perks: {
      perks: [
        { id: 8008, name: "致命节奏" },
        { id: 8444, name: "复苏之风" },
        { id: 8451, name: "过度生长" },
      ],
      styles: [],
      statModSlots: [],
    },
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };

  const tactics_payload = {
    position: "mid",
    championId: 157,
    enemyChampionId: 103,
    teamAnalysis: {
      ally: { physicalPct: 60, magicPct: 32, truePct: 8, tags: ["偏物理", "强开团"] },
      enemy: { physicalPct: 22, magicPct: 70, truePct: 8, tags: ["高法伤", "灵活拉扯"] },
      counterTips: ["宜水银鞋", "早做饮魔刀", "留反手控"],
    },
    matchup: {
      available: true,
      source: "opgg",
      winRate: 52.4,
      games: 1840,
      laneAdvantage: 54.1,
      soloKillAdvantage: 56.2,
      gameLengths: [
        { label: "0-25分", minutes: 25, winRate: 54.6 },
        { label: "25-35分", minutes: 35, winRate: 52.1 },
        { label: "35+分", minutes: 40, winRate: 48.8 },
      ],
      runePage: {
        key: "tactics-157-103",
        title: "致命节奏 + 坚决",
        sourceLabel: "对位方案",
        championId: 157,
        primaryStyleId: 8000,
        subStyleId: 8400,
        selectedPerkIds: [8008, 9111, 9104, 8299, 8444, 8451, 5005, 5008, 5001],
        statModIds: [5005, 5008, 5001],
        winRate: 53.8,
        games: 620,
        pickRate: 33.7,
        diffPerkIds: [8444, 8451],
        spell1Id: 4,
        spell2Id: 14,
      },
      starterItems: [1055, 2003],
      boots: [3006],
      coreItems: [3153, 3031, 3033],
      situationalItems: [
        { itemId: 3033, reason: "重伤克制回复" },
        { itemId: 3156, reason: "魔抗护盾防爆发" },
      ],
    },
    enemyAbilities: [
      { slot: "Q", name: "欺诈宝珠", iconPath: "/lol-game-data/assets/v1/q.png", cooldowns: [7, 7, 7, 7, 7] },
      { slot: "W", name: "妖异狐火", iconPath: "/lol-game-data/assets/v1/w.png", cooldowns: [9, 8, 7, 6, 5] },
      { slot: "E", name: "魅惑妖术", iconPath: "/lol-game-data/assets/v1/e.png", cooldowns: [16, 14.5, 13, 11.5, 10] },
      { slot: "R", name: "灵魄突袭", iconPath: "/lol-game-data/assets/v1/r.png", cooldowns: [130, 115, 100] },
    ],
    patchChanges: {
      version: "26.24",
      self: { championName: "亚索", trend: "buff", changes: ["基础护甲 30 -> 32"] },
      enemy: { championName: "阿狸", trend: "nerf", changes: ["E 冷却提高 1 秒"] },
    },
  };

  const tactics = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => ({ 157: "亚索", 103: "阿狸" }[id] || `英雄${id}`),
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-id="${id}" alt="${escapeHTML(name)}"></span>`,
    assetIcon: (p, name) => `<span class="game-icon"><img src="${escapeHTML(p)}" alt="${escapeHTML(name)}"></span>`,
    renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}">${id}</span>`,
    renderRuneSpellIcons: (cfg) => `<span data-spells="${cfg.spell1Id}-${cfg.spell2Id}"></span>`,
    ensurePerks: () => {},
    ensureItems: () => {},
    ensureSummonerSpells: () => {},
    renderLive: () => {},
    showToast: (msg) => toasts.push(msg),
    api: async (url_str, opts) => {
      if (url_str.startsWith("/api/gameplay/tactics")) return tactics_payload;
      if (url_str === "/api/gameplay/runes/apply") {
        post_calls.push({ url: url_str, method: opts.method, body: JSON.parse(opts.body) });
        return { spellApplied: true };
      }
      return {};
    },
  });

  await tactics.ensureTactics(data);
  const html = tactics.render(data);

  // 严格禁止任何 inline style="..." 属性以遵守 CSP style-src 'self'。
  assert.doesNotMatch(html, /\sstyle=/i, "渲染的 HTML 严禁包含任何 style= 内联样式属性");
  assert.doesNotMatch(html, /统计口径|贝叶斯收缩|仅描述关联|样本估算|免责声明/, "严格遵守 R128 界面文案红线");

  const dom = new JSDOM(`<body><div id="panel">${html}</div></body>`);
  try {
    const root = dom.window.document.getElementById("panel");
    tactics.bind(root);

    // 模块 1：双方阵容 SVG 三色比例条与应对建议。
    const dmg_svgs = root.querySelectorAll(".tactics-dmg-svg");
    assert.equal(dmg_svgs.length, 2, "应渲染双方 2 条 SVG 伤害比例条");
    assert.equal(dmg_svgs[0].querySelector(".tactics-dmg-ad")?.getAttribute("width"), "60");
    assert.equal(dmg_svgs[0].querySelector(".tactics-dmg-ap")?.getAttribute("width"), "32");
    assert.equal(dmg_svgs[0].querySelector(".tactics-dmg-true")?.getAttribute("width"), "8");
    assert.match(root.textContent, /宜水银鞋/);
    assert.match(root.textContent, /早做饮魔刀/);

    // 模块 3：对线态势、时长走势 SVG、差异符文高亮、针对装与手动点击应用符文。
    assert.match(root.textContent, /52\.4%/);
    assert.match(root.textContent, /线权 54\.1%/);
    assert.match(root.textContent, /单杀 56\.2%/);
    assert.equal(root.querySelectorAll(".tactics-length-bar").length, 3, "应渲染 3 档时长胜率柱");
    const diff_perks = [...root.querySelectorAll(".tactics-perk.is-diff")].map((el) => el.dataset.tacticsPerk);
    assert.deepEqual(diff_perks, ["8444", "8451"], "应高亮 diffPerkIds 中的对位差异符文");
    assert.match(root.textContent, /重伤克制回复/);
    assert.match(root.textContent, /魔抗护盾防爆发/);

    // 渲染阶段绝不能自动写入符文！
    assert.equal(post_calls.length, 0, "渲染对位符文时绝不可自动写入客户端");
    const apply_btn = root.querySelector("[data-tactics-apply-runes]");
    assert.ok(apply_btn && !apply_btn.disabled);
    apply_btn.click();
    await new Promise(setImmediate);
    assert.equal(post_calls.length, 1, "点击「应用此符文」后应发 1 次 POST /api/gameplay/runes/apply");
    assert.equal(post_calls[0].method, "POST");
    assert.equal(post_calls[0].body.primaryStyleId, 8000);
    assert.equal(post_calls[0].body.subStyleId, 8400);
    assert.deepEqual(post_calls[0].body.selectedPerkIds, [8008, 9111, 9104, 8299, 8444, 8451, 5005, 5008, 5001]);
    assert.equal(post_calls[0].body.spell1Id, 4);
    assert.equal(post_calls[0].body.spell2Id, 14);
    assert.equal(toasts.length, 1, "应用成功后应弹出 toast 反馈");

    // 模块 4：敌方技能冷却窗口与 26.24 改动折叠摘要。
    assert.equal(root.querySelectorAll(".tactics-ability-item").length, 4, "应渲染 Q/W/E/R 四项敌方冷却");
    assert.match(root.querySelector('[data-ability-slot="E"]').textContent, /16\/14\.5\/13\/11\.5\/10s/);
    assert.match(root.querySelector('[data-ability-slot="Q"]').textContent, /7s/);
    const patch_el = root.querySelector("[data-tactics-patch]");
    assert.ok(patch_el, "命中 26.24 改动时应展示折叠摘要");
    assert.match(patch_el.textContent, /26\.24 版本改动提醒/);
    assert.match(patch_el.textContent, /基础护甲 30 -> 32/);
    assert.match(patch_el.textContent, /E 冷却提高 1 秒/);
  } finally {
    dom.window.close();
  }

  // 无 26.24 改动命中时不渲染折叠块。
  tactics_payload.patchChanges = { version: "26.24", self: null, enemy: null };
  const html_no_patch = tactics.render(data);
  assert.doesNotMatch(html_no_patch, /data-tactics-patch/, "双方均无版本改动时不得渲染空折叠块");
});

test("R338 联调契约：严格按 backend/draft_coach.go 真实 JSON 结构渲染全部四大模块并提交 OPGG 来源符文", async () => {
  const mod = load_tactics_factory();
  const state = {
    live: null,
    section: "live",
    recommendationTab: "tactics",
    liveGameGeneration: 1,
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
    draftCoachCache: new Map(),
    draftCoachFlights: new Map(),
    tacticsCache: new Map(),
    tacticsFlights: new Map(),
    applyRuneSpells: true,
    perks: { perks: [{ id: 8473, name: "骸骨镀层" }], styles: [], statModSlots: [] },
  };
  const post_calls = [];
  const data = {
    phase: "ChampSelect",
    available: true,
    gameId: 33899,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    players: [
      { isCurrent: true, teamId: 100, position: "middle", championId: 112, championLocked: true, championName: "维克托" },
      { teamId: 200, position: "middle", championId: 103, championLocked: true, championName: "阿狸" },
    ],
  };
  state.live = data;
  const backend_tactics = {
    championId: 112,
    enemyChampionId: 103,
    position: "mid",
    tier: "emerald_plus",
    teamAnalysis: {
      ally: { championCount: 2, damage: { physical: 30, magic: 65, true: 5 }, tags: ["偏重法伤 65%"] },
      enemy: { championCount: 2, damage: { physical: 82, magic: 14, true: 4 }, tags: ["偏重物伤 82%", "强回复"] },
      counterTips: ["宜护甲鞋", "早做重伤"],
    },
    matchup: {
      source: "opgg-mcp",
      championId: 112,
      enemyChampionId: 103,
      position: "mid",
      winRate: 51.8,
      games: 4007,
      laneAdvantage: "self",
      soloKillAdvantage: "even",
      gameLengths: [
        { gameLength: 0, label: "前期", winRate: 48.0, average: 50 },
        { gameLength: 25, label: "中期", winRate: 52.4, average: 50 },
      ],
      runePage: {
        championId: 112,
        championName: "维克托",
        source: "OPGG",
        primaryStyleId: 8200,
        subStyleId: 8400,
        selectedPerkIds: [8229, 8226, 8210, 8237, 8401, 8473, 5005, 5008, 5001],
        statModIds: [5005, 5008, 5001],
        spell1Id: 4,
        spell2Id: 12,
        winRate: 51.2,
        pickRate: 47.2,
        games: 2352,
        diffPerkIds: [8473],
      },
      starterItems: [{ itemIds: [1056, 2003, 2003], winRate: 49.5, games: 96 }],
      boots: [{ itemIds: [3047], tag: "对抗重物伤" }, { itemIds: [3020] }],
      coreItems: [{ itemIds: [2503, 3100, 3157], winRate: 54.7, games: 318 }],
      situationalItems: [{ itemIds: [3916], reason: "重伤" }],
    },
    enemyAbilities: [{ slot: "E", name: "魅惑妖术", cooldowns: [14, 13, 12, 11, 10] }],
    patchChanges: [
      { version: "26.24", championId: 103, championName: "阿狸", side: "enemy", direction: "nerf", summary: ["E 冷却时间上调"] },
    ],
  };
  const tactics = mod.create({
    state,
    escapeHTML: (s) => String(s ?? ""),
    championDisplayName: (id) => ({ 112: "维克托", 103: "阿狸" })[id] || `英雄 ${id}`,
    iconFigure: (kind, id) => `<span data-kind="${kind}" data-id="${id}"></span>`,
    renderItemIcon: (id) => `<span data-item-id="${id}"></span>`,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" })[String(v || "").toLowerCase()] || String(v || "").toLowerCase(),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    renderLive: () => {},
    showToast: () => {},
    api: async (url, init) => {
      if (init?.method === "POST") {
        post_calls.push(JSON.parse(init.body));
        return { ok: true, spellApplied: true };
      }
      if (url.startsWith("/api/gameplay/tactics")) return backend_tactics;
      return { recommendations: [] };
    },
  });

  await tactics.ensureTactics(data);
  const html = tactics.render(data);
  assert.doesNotMatch(html, /\sstyle\s*=/i, "真实后端结构渲染也不得包含 inline style");
  const dom = new JSDOM(`<body><div id="root">${html}</div></body>`);
  try {
    const root = dom.window.document.getElementById("root");
    assert.match(root.textContent, /物理 82%/, "嵌套 damage 对象应正确渲染三色条");
    assert.match(root.textContent, /线权优势/, "字符串 laneAdvantage=self 应渲染线权优势徽章");
    assert.match(root.textContent, /单杀均势/, "字符串 soloKillAdvantage=even 应渲染单杀均势徽章");
    assert.ok(root.querySelector('[data-item-id="1056"]'), "itemIds 出门装应渲染");
    assert.ok(root.querySelector('[data-item-id="3047"]') && root.querySelector('[data-item-id="3020"]'), "多双鞋子 itemIds 应全部渲染");
    assert.ok(root.querySelector('[data-item-id="3916"]'), "situationalItems[].itemIds 应渲染重伤散件");
    assert.match(root.textContent, /26\.24 版本改动提醒/, "patchChanges 数组结构应渲染版本改动折叠摘要");
    assert.match(root.textContent, /E 冷却时间上调/);
    tactics.bind(root);
    root.querySelector("[data-tactics-apply-runes]").click();
    await new Promise(setImmediate);
    assert.equal(post_calls.length, 1);
    assert.equal(post_calls[0].source, "OPGG", "应透传后端校验通过的 runePage.source=OPGG");
  } finally {
    dom.window.close();
  }
});
