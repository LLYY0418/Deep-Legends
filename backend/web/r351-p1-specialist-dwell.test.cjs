"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read: read_with_deferred, compile: compile_from_source } = require("./r188-harness.cjs");

const WEB_DIR = __dirname;
const RAW_GAMEPLAY_SOURCE = fs.readFileSync(path.join(WEB_DIR, "gameplay.js"), "utf8");
const SPECIALIST_SOURCE = fs.readFileSync(path.join(WEB_DIR, "live-specialist-runes.js"), "utf8");

function load_specialist_module(win_obj) {
  const target_win = win_obj || {};
  target_win.deepLegendsSections ||= { register() {} };
  new Function("window", "globalThis", SPECIALIST_SOURCE)(target_win, target_win);
  return target_win.deepLegendsSpecialistRunes;
}

function create_fake_clock(start_ms = 0) {
  let now_ms = start_ms;
  let seq = 0;
  const timers = new Map();
  const flush_microtasks = async (rounds = 8) => {
    for (let i = 0; i < rounds; i += 1) await Promise.resolve();
  };
  return {
    timers,
    now: () => now_ms,
    setTimeout(fn, delay) {
      const id = ++seq;
      timers.set(id, { fn, due: now_ms + Math.max(0, Number(delay) || 0), delay: Number(delay) || 0 });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    async flush(rounds = 10) {
      await flush_microtasks(rounds);
    },
    async advance(delta_ms) {
      const end_ms = now_ms + delta_ms;
      while (true) {
        let next_id = 0;
        let next_job = null;
        for (const [id, job] of timers.entries()) {
          if (job.due <= end_ms && (!next_job || job.due < next_job.due)) {
            next_id = id;
            next_job = job;
          }
        }
        if (!next_job) break;
        timers.delete(next_id);
        now_ms = next_job.due;
        next_job.fn();
        await flush_microtasks(8);
      }
      now_ms = end_ms;
      await flush_microtasks(8);
    },
  };
}

function make_row(key, player_index, played_at, champ_id, position = "adc") {
  return {
    key,
    playerIndex: player_index,
    playerName: `Player${player_index}`,
    tagLine: "KR1",
    region: "kr",
    title: `Player${player_index}#KR1`,
    playedAt: played_at,
    championId: champ_id,
    position,
    result: "win",
    starterItemIds: [1055, 2003],
    itemIds: [3078, 3042],
    timelineSettled: true,
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
  };
}

function make_roster(champ_id, active_idx, active_state, unlocked_single_paused) {
  return [
    {
      index: 0,
      playerName: "Player0",
      tagLine: "KR1",
      region: "kr",
      state: active_idx === 0 ? active_state : "idle",
      unlockedSinglePaused: active_idx === 0 && Boolean(unlocked_single_paused),
    },
    {
      index: 1,
      playerName: "Player1",
      tagLine: "KR1",
      region: "kr",
      state: active_idx === 1 ? active_state : "idle",
      unlockedSinglePaused: active_idx === 1 && Boolean(unlocked_single_paused),
    },
    {
      index: 2,
      playerName: "Player2",
      tagLine: "KR1",
      region: "kr",
      state: active_idx === 2 ? active_state : "idle",
      unlockedSinglePaused: active_idx === 2 && Boolean(unlocked_single_paused),
    },
  ];
}

function make_live_snapshot(champ_id, locked = false, overrides = {}) {
  const position = overrides.position || "bottom";
  return {
    phase: "ChampSelect",
    available: true,
    gameId: overrides.gameId || 35101,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    resolvedChampionId: champ_id,
    currentChampionId: locked ? champ_id : 0,
    players: [
      {
        cellId: 0,
        isCurrent: true,
        isAlly: true,
        teamId: 100,
        position,
        championId: locked ? champ_id : 0,
        championPickIntent: champ_id,
        championLocked: locked,
        championName: champ_id > 0 ? `英雄${champ_id}` : "",
        spell1Id: 4,
        spell2Id: 7,
      },
    ],
    ...overrides,
  };
}

/**
 * 构建生产调度入口（gameplay.js 原样 scheduleChampSelectLoads + applyChampSelectLite + ensureSpecialistRunes）
 * 与真实 live-specialist-runes.js 模块的联测夹具。
 */
function build_scheduler_harness(opts = {}) {
  const dom = new JSDOM("<!doctype html><html><body></body></html>", { pretendToBeVisual: true });
  const win = dom.window;
  const doc = win.document;
  let doc_hidden = false;
  Object.defineProperty(doc, "hidden", {
    configurable: true,
    get: () => doc_hidden,
  });

  const clock = create_fake_clock(0);
  const deferred_load_mode = Boolean(opts.deferredLoad);
  const use_extracted_fixture = Boolean(opts.useExtractedFixture);
  let module_load_count = 0;
  let deferred_load_gate = null;
  let specialist_mod = null;

  const ensure_mod_loaded = () => {
    if (!specialist_mod) {
      specialist_mod = load_specialist_module(win);
      win.deepLegendsSpecialistRunes = specialist_mod;
    }
    return specialist_mod;
  };
  if (!deferred_load_mode) {
    ensure_mod_loaded();
  } else {
    win.deepLegendsSpecialistRunes = null;
  }

  win.deepLegendsSections = {
    register() {},
    async load(name) {
      if (name !== "live-specialist-runes") return;
      module_load_count += 1;
      if (opts.holdDeferredLoad) {
        await new Promise((resolve) => {
          deferred_load_gate = () => {
            ensure_mod_loaded();
            resolve();
          };
        });
        return;
      }
      await Promise.resolve();
      ensure_mod_loaded();
    },
  };

  const state = {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    champSelectLite: null,
    champSelectChampionId: 0,
    champSelectPickVersion: 0,
    champSelectRecommendationStarted: 0,
    champSelectReadyVersions: new Map(),
    liveExpectedGameId: 35101,
    liveRecommendationScopeGameId: 35101,
    beacon: { phase: "ChampSelect", active: true, acked: true },
    runeSourceTab: "specialist",
    recommendationTab: "runes",
    recommendationTabTouched: false,
    selectedRecommendation: "",
    live: make_live_snapshot(0, false),
    liveRecommendations: new Map(),
    liveRecommendationScopes: new Map(),
    liveRecommendationSpells: new Map(),
    liveRecommendationFlights: new Map(),
    liveRecommendationFailures: new Map(),
    liveRecommendationTraces: new Map(),
    liveRecommendationSkipDiagnostics: new Set(),
    liveRecommendationSupplementFlights: new Map(),
    livePositionOverride: new Map(),
    liveRosterRenderDiagnostics: new Set(),
    clientRuneCache: new Map(),
    clientRuneFlights: new Map(),
    clientRuneFailures: new Map(),
    laneMatchupCandidates: new Map(),
    laneMatchupPairs: new Map(),
    laneMatchupLanes: new Map(),
    laneMatchupCardDiagnostics: new Set(),
    laneMatchupDiagnosticSkips: new Set(),
    manualLaneOpponent: new Map(),
    proRunes: new Map(),
    proRuneFlights: new Map(),
    proManualTabs: new Set(),
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistRuneSkipDiagnostics: new Set(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    specialistAutoSkipEmpty: new Set(),
    controllers: new Map(),
  };

  const requests = [];
  const timeline = [];
  const aborted_keys = [];
  const renders = [];
  let remaining_quota = opts.remainingQuota ?? 100;
  let custom_api_handler = opts.apiHandler || null;

  const api = (url_str, fetch_opts, ctrl_key) => {
    const u = new URL(url_str, "http://local");
    const rec = {
      at_ms: clock.now(),
      url: url_str,
      pathname: u.pathname,
      params: Object.fromEntries(u.searchParams.entries()),
      ctrl_key,
      aborted: false,
    };
    requests.push(rec);
    timeline.push({ type: "request", at_ms: clock.now(), pathname: u.pathname, params: rec.params, ctrl_key });

    let reject_abort = null;
    const ctrl = {
      abort() {
        if (rec.aborted) return;
        rec.aborted = true;
        aborted_keys.push({ at_ms: clock.now(), ctrl_key, params: rec.params });
        timeline.push({ type: "abort", at_ms: clock.now(), ctrl_key, params: rec.params });
        if (reject_abort && !opts.ignoreAbortReject) {
          const err = new Error("Aborted");
          err.name = "RequestCancelled";
          reject_abort(err);
        }
      },
    };
    if (ctrl_key) state.controllers.set(ctrl_key, ctrl);

    if (custom_api_handler) {
      return custom_api_handler({
        url: u,
        rec,
        ctrl,
        set_reject_abort: (fn) => { reject_abort = fn; },
        get_remaining_quota: () => remaining_quota,
      });
    }

    if (u.pathname === "/api/gameplay/recommendations") {
      return Promise.resolve({
        recommendations: {
          resolvedPosition: "adc",
          hasTopPlayers: true,
          runes: { opgg: [{ key: "opgg" }] },
          build: { position: "adc" },
        },
      });
    }
    if (u.pathname === "/api/gameplay/pro-runes") {
      return Promise.resolve({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }], stale: false });
    }
    if (u.pathname === "/api/gameplay/specialist-runes") {
      const cid = Number(u.searchParams.get("championId") || 0);
      const raw_pos = u.searchParams.get("position") || "adc";
      const pos = ({ bottom: "adc", middle: "mid", utility: "support" })[raw_pos.toLowerCase()] || raw_pos;
      const p_idx = Number(u.searchParams.get("player") || 0);
      const is_warm = u.searchParams.get("warmOnly") === "1";
      const is_locked = u.searchParams.get("locked") === "1";
      const is_refill = u.searchParams.get("refill") === "1";

      if (is_warm) {
        return Promise.resolve({
          position: pos,
          players: make_roster(cid, -1, "idle", false),
          runes: [],
        });
      }
      const allow_full = is_locked || (is_refill && remaining_quota >= 70);
      const rows = allow_full
        ? [
            make_row(`spec-${cid}-${p_idx}-0`, p_idx, 3000, cid, pos),
            make_row(`spec-${cid}-${p_idx}-1`, p_idx, 2000, cid, pos),
            make_row(`spec-${cid}-${p_idx}-2`, p_idx, 1000, cid, pos),
          ]
        : [make_row(`spec-${cid}-${p_idx}-0`, p_idx, 3000, cid, pos)];
      return Promise.resolve({
        position: pos,
        pending: false,
        backgroundPending: false,
        unlockedSinglePaused: !allow_full,
        waitSeconds: 0,
        revision: allow_full ? 3 : 1,
        players: make_roster(cid, p_idx, "ready", !allow_full),
        runes: rows,
      });
    }
    return Promise.resolve({});
  };

  // 将真实模块与假时钟、假 document 桥接起来，确保生产入口 scheduleChampSelectLoads 与真实模块共用同一时钟。
  const create_proxy_mod = (raw_mod) => {
    if (!raw_mod) return raw_mod;
    return {
      ...raw_mod,
      create(deps) {
        return raw_mod.create({
          ...deps,
          setTimeout: clock.setTimeout,
          clearTimeout: clock.clearTimeout,
          document: doc,
        });
      },
    };
  };

  const window_proxy = new Proxy(win, {
    get(target, prop) {
      if (prop === "deepLegendsSpecialistRunes") {
        return create_proxy_mod(target.deepLegendsSpecialistRunes);
      }
      const val = target[prop];
      return typeof val === "function" ? val.bind(target) : val;
    },
  });

  const source_to_compile = use_extracted_fixture ? read_with_deferred("gameplay.js") : RAW_GAMEPLAY_SOURCE;
  const compiled = compile_from_source(source_to_compile, [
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
    document: doc,
    window: window_proxy,
    globalThis: window_proxy,
    USE_CHAMPION_PICK_INTENT_FOR_RECOMMENDATIONS: true,
    R116D_MATCHUP_PHASES: ["inprogress", "reconnect"],
    R116D_ROSTER_SIDE_LIMIT: 5,
    requestProRunes: null,
    requestSpecialistRunes: null,
    connected: () => true,
    normalizeLiveGameId: (v) => Number(v) || 0,
    liveAugmentRecommendationSource: () => "",
    liveRecommendationTier: () => "emerald_plus",
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" })[String(v || "").toLowerCase()] || String(v || "").toLowerCase(),
    livePositionDisplay: (v) => ({ mid: "middle", adc: "bottom", support: "utility" })[String(v || "").toLowerCase()] || String(v || "").toLowerCase(),
    championDisplayName: (id) => `英雄${id}`,
    noteChampSelectLatency: () => {},
    noteChampSelectReady: () => {},
    recordLiveRecommendationSkip: () => {},
    recordSpecialistRuneClientSkip: () => {},
    newLiveRecommendationTraceId: () => "trace-r351",
    retainRuneStarterItems: () => {},
    clearRuneStarterRetries: () => {},
    ensurePerks: () => {},
    ensureItems: () => {},
    ensureSummonerSpells: () => {},
    renderLive: (src) => {
      const target = compiled.specialistRequestTarget(state.live);
      const rows = target ? (state.specialistRunes.get(target.key) || []) : [];
      renders.push({ at_ms: clock.now(), src, key: target?.key || "", row_count: rows.length });
    },
    ensureFastClientRecommendation: () => {},
    ensureLaneMatchupCandidates: () => {},
    fetch: async () => ({ ok: true, status: 204 }),
    api,
  });

  // 按生产顺序注册 gameplay.js 的 champselect-lite 监听（早于 live-specialist-runes.js 首次挂载）。
  win.addEventListener("deep-legends:champselect-lite", (ev) => compiled.applyChampSelectLite(ev.detail));

  let lite_version = 0;
  const push_champ_select_lite = (champ_id, locked = false, extra = {}) => {
    lite_version += 1;
    const detail = {
      version: lite_version,
      gameId: extra.gameId || state.live?.gameId || 35101,
      localPlayerCellId: 0,
      cells: [
        {
          cellId: 0,
          championId: locked ? champ_id : 0,
          pickIntent: champ_id,
          locked,
          assignedPosition: extra.assignedPosition || "bottom",
          spell1Id: 4,
          spell2Id: 7,
        },
      ],
    };
    timeline.push({ type: "champselect_lite", at_ms: clock.now(), champ_id, locked, version: lite_version });
    win.dispatchEvent(new win.CustomEvent("deep-legends:champselect-lite", { detail }));
  };

  return {
    dom,
    win,
    doc,
    clock,
    state,
    compiled,
    requests,
    timeline,
    aborted_keys,
    renders,
    push_champ_select_lite,
    set_hidden(hidden) {
      doc_hidden = Boolean(hidden);
      timeline.push({ type: "visibilitychange", at_ms: clock.now(), hidden: doc_hidden });
      doc.dispatchEvent(new win.Event("visibilitychange"));
    },
    leave_live_section(next_section = "overview") {
      timeline.push({ type: "before_section", at_ms: clock.now(), next_section });
      win.dispatchEvent(new win.CustomEvent("deep-legends:before-section"));
      state.section = next_section;
    },
    enter_live_section() {
      state.section = "live";
      timeline.push({ type: "enter_section", at_ms: clock.now() });
      compiled.scheduleChampSelectLoads(state.live);
    },
    set_remaining_quota(q) {
      remaining_quota = q;
    },
    set_api_handler(fn) {
      custom_api_handler = fn;
    },
    resolve_deferred_load() {
      if (deferred_load_gate) deferred_load_gate();
    },
    get_module_load_count: () => module_load_count,
    specialist_requests() {
      return requests.filter((r) => r.pathname === "/api/gameplay/specialist-runes");
    },
    refill_requests() {
      return requests.filter((r) => r.pathname === "/api/gameplay/specialist-runes" && r.params.refill === "1");
    },
    warm_requests() {
      return requests.filter((r) => r.pathname === "/api/gameplay/specialist-runes" && r.params.warmOnly === "1");
    },
    non_warm_specialist_requests() {
      return requests.filter((r) => r.pathname === "/api/gameplay/specialist-runes" && r.params.warmOnly !== "1");
    },
    section_state_for(champ_id, pos = "adc") {
      const mod = win.deepLegendsSpecialistRunes;
      const key = `${champ_id}:${pos}`;
      return mod.sectionState(state, { key, championId: champ_id, position: pos }, true, state.specialistRuneFlights.has(key), null);
    },
    cleanup() {
      clearTimeout(state.proRuneTimer);
      state.proRuneTimer = 0;
      win.deepLegendsSpecialistRunes?.cancelAll?.(state);
      dom.window.close();
    },
  };
}

const collected_evidence = {};

test("R351 P1 对照1（不切换）：350ms预热、550ms首显1条无骨架、4.9s不触发、5.0s补齐到3条且不预取他人", async () => {
  const h = build_scheduler_harness();
  try {
    h.push_champ_select_lite(81, false);
    await h.clock.advance(349);
    assert.equal(h.specialist_requests().length, 0, "350ms 前不得发任何绝活哥请求");

    await h.clock.advance(1); // t=350
    assert.equal(h.warm_requests().length, 1, "350ms 触发一次 warmOnly 预热");
    assert.equal(h.non_warm_specialist_requests().length, 0, "550ms 前不得发正式首条请求");

    await h.clock.advance(200); // t=550
    assert.equal(h.non_warm_specialist_requests().length, 1, "550ms 发首条正式请求");
    assert.equal(h.non_warm_specialist_requests()[0].params.locked, "0");
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1, "未锁定首显 1 条完整行");
    assert.equal(h.section_state_for(81).loading, false, "单条停下后零骨架");

    await h.clock.advance(4900); // t=5450 (首显后 4.9s)
    assert.equal(h.refill_requests().length, 0, "首显后 4.9s 不得提前补齐");

    await h.clock.advance(100); // t=5550 (首显后 5.0s)
    assert.equal(h.refill_requests().length, 1, "首显后满 5.0s 触发一次 refill=1 补齐");
    assert.equal(h.state.specialistRunes.get("81:adc").length, 3, "补齐后达到 3 条");
    assert.equal(
      h.non_warm_specialist_requests().every((r) => r.params.player === "0"),
      true,
      "不得预取未查看选手"
    );
    collected_evidence.control_no_switch = {
      first_show_ms: 550,
      refill_at_ms: h.refill_requests()[0].at_ms,
      final_rows: h.state.specialistRunes.get("81:adc").length,
      warm_count: h.warm_requests().length,
      refill_count: h.refill_requests().length,
    };
  } finally {
    h.cleanup();
  }
});

test("R351 P1 对照2（外层调度中止对照）：从 B 切回已缓存 A 时，外层 scheduleChampSelectLoads 立即中止 B 的在途请求", async () => {
  const h = build_scheduler_harness();
  let b_gate_resolve = null;
  try {
    // 先让 A 首显 1 条缓存
    h.push_champ_select_lite(81, false);
    await h.clock.advance(550);
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1);

    // 切 B，并让 B 的正式首条请求挂起在途
    h.set_api_handler(({ url, set_reject_abort }) => {
      if (url.pathname === "/api/gameplay/recommendations") {
        return Promise.resolve({ recommendations: { resolvedPosition: "adc", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "adc" } } });
      }
      if (url.pathname === "/api/gameplay/pro-runes") {
        return Promise.resolve({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }] });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("warmOnly") === "1") {
        return Promise.resolve({ position: "adc", players: make_roster(67, -1, "idle", false), runes: [] });
      }
      return new Promise((resolve, reject) => {
        set_reject_abort(reject);
        b_gate_resolve = () => resolve({
          position: "adc",
          pending: false,
          unlockedSinglePaused: true,
          revision: 1,
          players: make_roster(67, 0, "ready", true),
          runes: [make_row("spec-67-0-0", 0, 3000, 67)],
        });
      });
    });

    h.push_champ_select_lite(67, false);
    await h.clock.advance(550);
    const b_req = h.non_warm_specialist_requests().find((r) => r.params.championId === "67");
    assert.ok(b_req, "B 应已发出正式请求");
    assert.equal(b_req.aborted, false);

    // 切回已缓存 A：外层调度立即中止 B 的在途请求
    h.push_champ_select_lite(81, false);
    await h.clock.flush();
    assert.equal(b_req.aborted, true, "切回已缓存 A 时外层调度必须中止 B 的在途请求");
    if (b_gate_resolve) b_gate_resolve();
    await h.clock.flush();
    assert.equal(h.state.specialistRunes.has("67:adc"), false, "B 被中止后迟到结果不得写入缓存");
  } finally {
    h.cleanup();
  }
});

test("R351 P1 核心1（A→B→A 切回补齐）：切回已缓存单条 A 立即展示、不重发首条、重新停留 4.9s 不触发、满 5.0s 补齐到 3 条", async () => {
  const h = build_scheduler_harness();
  try {
    // t=0 悬停 A，t=550 首显 1 条（unlockedSinglePaused=true）
    h.push_champ_select_lite(81, false);
    await h.clock.advance(550);
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1);
    const a_first_requests = h.non_warm_specialist_requests().filter((r) => r.params.championId === "81");
    assert.equal(a_first_requests.length, 1);

    // t=3550 (首显后 3 秒) 切 B
    await h.clock.advance(3000);
    h.push_champ_select_lite(67, false);
    await h.clock.advance(1050); // t=4600，B 也已首显 1 条
    assert.equal(h.state.specialistRunes.get("67:adc").length, 1);

    // t=4600 切回 A
    h.push_champ_select_lite(81, false);
    await h.clock.flush();
    // 立即展示已读 1 条，不重发首条、不发 warmOnly、零骨架
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1, "切回 A 立即保留并展示已读行");
    assert.equal(
      h.non_warm_specialist_requests().filter((r) => r.params.championId === "81" && r.params.refill !== "1").length,
      1,
      "切回 A 绝不能重复请求首条"
    );
    assert.equal(
      h.warm_requests().filter((r) => r.params.championId === "81").length,
      1,
      "切回已缓存 A 不得重复预热"
    );
    assert.equal(h.section_state_for(81).loading, false, "切回已缓存 A 不得显示骨架");

    // 切回后 4.9 秒（t=9500）：未满 5 秒不补齐
    await h.clock.advance(4900);
    assert.equal(h.refill_requests().filter((r) => r.params.championId === "81").length, 0, "切回后 4.9s 不得提前补齐");

    // 切回后满 5.0 秒（t=9600）：只发一次 refill=1，补齐到 3 条
    await h.clock.advance(100);
    const a_refills = h.refill_requests().filter((r) => r.params.championId === "81");
    assert.equal(a_refills.length, 1, "切回 A 重新停留满 5 秒应只发一次补齐");
    assert.equal(a_refills[0].at_ms, 9600, "切回后精确在 4600+5000=9600ms 触发补齐");
    assert.equal(h.state.specialistRunes.get("81:adc").length, 3, "补齐后达到 3 条");
    assert.equal(h.section_state_for(81).loading, false, "补齐完成零骨架");

    // 再等 6 秒也不会重复发补齐
    await h.clock.advance(6000);
    assert.equal(h.refill_requests().filter((r) => r.params.championId === "81").length, 1, "补满后不得再重复发补齐");
    collected_evidence.switch_back_aba = {
      a_first_show_ms: 550,
      switch_to_b_ms: 3550,
      switch_back_a_ms: 4600,
      a_refill_at_ms: a_refills[0].at_ms,
      a_non_refill_requests: h.non_warm_specialist_requests().filter((r) => r.params.championId === "81" && r.params.refill !== "1").length,
      a_final_rows: h.state.specialistRunes.get("81:adc").length,
    };
  } finally {
    h.cleanup();
  }
});

test("R351 P1 核心2（取消悬停 cid=0）：5550ms 补齐在途、5650ms 取消悬停必须中止旧请求并阻止迟到 3 条回写", async () => {
  const h = build_scheduler_harness({ ignoreAbortReject: true });
  let resolve_late_refill = null;
  try {
    h.set_api_handler(({ url }) => {
      if (url.pathname === "/api/gameplay/recommendations") {
        return Promise.resolve({ recommendations: { resolvedPosition: "adc", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "adc" } } });
      }
      if (url.pathname === "/api/gameplay/pro-runes") {
        return Promise.resolve({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }] });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("warmOnly") === "1") {
        return Promise.resolve({ position: "adc", players: make_roster(81, -1, "idle", false), runes: [] });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("refill") === "1") {
        return new Promise((resolve) => {
          resolve_late_refill = () => resolve({
            position: "adc",
            pending: false,
            unlockedSinglePaused: false,
            revision: 3,
            players: make_roster(81, 0, "ready", false),
            runes: [
              make_row("spec-81-0-0", 0, 3000, 81),
              make_row("spec-81-0-1", 0, 2000, 81),
              make_row("spec-81-0-2", 0, 1000, 81),
            ],
          });
        });
      }
      return Promise.resolve({
        position: "adc",
        pending: false,
        unlockedSinglePaused: true,
        revision: 1,
        players: make_roster(81, 0, "ready", true),
        runes: [make_row("spec-81-0-0", 0, 3000, 81)],
      });
    });

    h.push_champ_select_lite(81, false);
    await h.clock.advance(5550);
    const refill_req = h.refill_requests()[0];
    assert.ok(refill_req, "5550ms 应发出 refill=1 补齐请求");
    assert.equal(refill_req.aborted, false);

    // 5650ms 取消悬停（cid 变为 0）
    await h.clock.advance(100);
    h.push_champ_select_lite(0, false);
    await h.clock.flush();
    assert.equal(refill_req.aborted, true, "cid <= 0 取消悬停必须立即中止在途补齐请求");
    assert.equal(h.state.specialistRuneFlights.size, 0, "取消悬停后在途表应清空");

    // 迟到 3 条结果到达：绝不得回写覆盖已读 1 条
    resolve_late_refill();
    await h.clock.flush();
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1, "迟到补齐结果不得把缓存写回 3 条");

    // 重新悬停 A：仍应正常恢复 5 秒停留补齐（验证 d.championId/settled700 在 cid=0 时已清理）
    h.set_api_handler(null);
    h.push_champ_select_lite(81, false);
    await h.clock.advance(5000);
    assert.equal(h.refill_requests().length, 2, "重新悬停 A 满 5 秒应恢复补齐");
    assert.equal(h.state.specialistRunes.get("81:adc").length, 3);
    collected_evidence.cancel_hover = {
      refill_started_ms: refill_req.at_ms,
      aborted_at_ms: h.aborted_keys.find((x) => x.params.refill === "1")?.at_ms,
      rows_after_late_response: 1,
      rows_after_rehover_refill: h.state.specialistRunes.get("81:adc").length,
    };
  } finally {
    h.cleanup();
  }
});

test("R351 P1 核心3（同目标重复不推迟 & 有效切换清零）：每 2 秒重入/推送/推荐回调保持原定 5 秒补齐", async () => {
  const h = build_scheduler_harness();
  try {
    h.push_champ_select_lite(81, false);
    await h.clock.advance(550);
    assert.equal(h.state.specialistRunes.get("81:adc").length, 1);

    // 首显后每 2 秒交替触发：直接调 ensureSpecialistRunes、重复 champselect-lite 推送、推荐回调触发 ensure
    await h.clock.advance(2000); // t=2550 (首显后 2s)
    await h.compiled.ensureSpecialistRunes(h.state.live, { locked: false });
    h.push_champ_select_lite(81, false);
    await h.clock.flush();

    await h.clock.advance(2000); // t=4550 (首显后 4s)
    await h.compiled.ensureSpecialistRunes(h.state.live); // 模拟推荐回调无 options 重入
    await h.compiled.ensureSpecialistRunes(h.state.live, { locked: false });
    await h.clock.flush();
    assert.equal(h.refill_requests().length, 0, "第 4 秒尚未到期");

    // 再推进 1 秒即达原定第 5 秒（t=5550），绝不能被推迟到第 9/13 秒
    await h.clock.advance(1000); // t=5550
    assert.equal(h.refill_requests().length, 1, "连续重复重入后仍必须在原定第 5 秒补齐");
    assert.equal(h.refill_requests()[0].at_ms, 5550, "截止时间必须精确保持 5550ms");
    assert.equal(h.state.specialistRunes.get("81:adc").length, 3);

    // 验证有效切换（同英雄切换分路）会清零计时，不误补旧分路
    const h2 = build_scheduler_harness();
    try {
      h2.push_champ_select_lite(81, false, { assignedPosition: "top" });
      await h2.clock.advance(550);
      await h2.clock.advance(3000); // 在 top 停留 3 秒
      // 手动切换分路覆盖为 mid
      h2.state.livePositionOverride.set("81:CLASSIC:11", "mid");
      await h2.compiled.ensureSpecialistRunes(h2.state.live, { locked: false });
      await h2.clock.advance(2500); // 距 top 首显已 5.5 秒，距 mid 仅 2.5 秒
      assert.equal(h2.refill_requests().length, 0, "有效切换分路后旧计时必须清零，不得给旧分路补齐");
    } finally {
      h2.cleanup();
    }
  } finally {
    h.cleanup();
  }
});

test("R351 P1 核心4（模块独立取消 + 全生命周期中止与防旧回写）：到期后在途补齐身份与模块单独切回缓存英雄、切选手、离页、隐藏、换局、换凭据", async () => {
  // 场景 A：模块单独从 B（在途普通请求 & 在途补齐请求）切回已缓存 A（不走外层 scheduleChampSelectLoads）
  const h_mod = build_scheduler_harness({ ignoreAbortReject: true });
  let resolve_b_refill = null;
  try {
    // 预热缓存 A（1 条）和 B（1 条）
    await h_mod.compiled.ensureSpecialistRunes(make_live_snapshot(81, false), { locked: false });
    h_mod.state.live = make_live_snapshot(67, false);
    await h_mod.compiled.ensureSpecialistRunes(h_mod.state.live, { locked: false });
    assert.equal(h_mod.state.specialistRunes.get("81:adc").length, 1);
    assert.equal(h_mod.state.specialistRunes.get("67:adc").length, 1);

    // 挂起 B 的 5 秒到期补齐请求
    h_mod.set_api_handler(({ url }) => {
      if (url.searchParams.get("refill") === "1" && url.searchParams.get("championId") === "67") {
        return new Promise((resolve) => {
          resolve_b_refill = () => resolve({
            position: "adc",
            pending: false,
            unlockedSinglePaused: false,
            revision: 3,
            players: make_roster(67, 0, "ready", false),
            runes: [
              make_row("spec-67-0-0", 0, 3000, 67),
              make_row("spec-67-0-1", 0, 2000, 67),
              make_row("spec-67-0-2", 0, 1000, 67),
            ],
          });
        });
      }
      return Promise.resolve({ position: "adc", pending: false, unlockedSinglePaused: true, revision: 1, players: make_roster(81, 0, "ready", true), runes: [make_row("spec-81-0-0", 0, 3000, 81)] });
    });

    await h_mod.clock.advance(5000);
    const b_refill = h_mod.refill_requests().find((r) => r.params.championId === "67");
    assert.ok(b_refill, "B 到期应发出补齐请求");
    assert.equal(h_mod.state.specialist_dwell_state, null, "到期后 specialist_dwell_state 为 null（待触发计时与在途补齐分离）");

    // 仅通过模块单独切回已缓存 A（不经过 scheduleChampSelectLoads）
    h_mod.state.live = make_live_snapshot(81, false);
    await h_mod.compiled.ensureSpecialistRunes(h_mod.state.live, { locked: false });
    assert.equal(b_refill.aborted, true, "模块单独切回已缓存 A 也必须立即中止 B 的在途补齐请求");

    // B 的补齐迟到到达：不得覆盖 B 的已读 1 条，也不得干扰 A
    resolve_b_refill();
    await h_mod.clock.flush();
    assert.equal(h_mod.state.specialistRunes.get("67:adc").length, 1, "B 的迟到补齐不得写回");
  } finally {
    h_mod.cleanup();
  }

  // 场景 B：隐藏（visibilitychange）、离页（before-section）、切选手、换局、换凭据，均中止在途补齐、阻断迟到回写、保留已读行且回来能续查
  const lifecycle_cases = ["hide", "leave", "switch_player", "new_game", "new_key"];
  for (const mode of lifecycle_cases) {
    const h = build_scheduler_harness({ ignoreAbortReject: true });
    let resolve_late = null;
    try {
      h.set_api_handler(({ url }) => {
        if (url.pathname === "/api/gameplay/recommendations") {
          return Promise.resolve({ recommendations: { resolvedPosition: "adc", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "adc" } } });
        }
        if (url.pathname === "/api/gameplay/pro-runes") {
          return Promise.resolve({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }] });
        }
        if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("warmOnly") === "1") {
          return Promise.resolve({ position: "adc", players: make_roster(81, -1, "idle", false), runes: [] });
        }
        if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("refill") === "1") {
          return new Promise((resolve) => {
            resolve_late = () => resolve({
              position: "adc",
              pending: false,
              unlockedSinglePaused: false,
              revision: 3,
              players: make_roster(81, 0, "ready", false),
              runes: [
                make_row("spec-81-0-0", 0, 3000, 81),
                make_row("spec-81-0-1", 0, 2000, 81),
                make_row("spec-81-0-2", 0, 1000, 81),
              ],
            });
          });
        }
        const p_idx = Number(url.searchParams.get("player") || 0);
        return Promise.resolve({
          position: "adc",
          pending: false,
          unlockedSinglePaused: true,
          revision: 1,
          players: make_roster(81, p_idx, "ready", true),
          runes: [make_row(`spec-81-${p_idx}-0`, p_idx, 3000, 81)],
        });
      });

      h.push_champ_select_lite(81, false);
      await h.clock.advance(5550);
      const refill_req = h.refill_requests()[0];
      assert.ok(refill_req, `${mode}: 5550ms 应发起补齐`);
      assert.equal(h.state.specialist_dwell_state, null, `${mode}: 到期后待触发计时为空`);

      const req_count_before = h.requests.length;
      if (mode === "hide") {
        h.set_hidden(true);
      } else if (mode === "leave") {
        h.leave_live_section("overview");
      } else if (mode === "switch_player") {
        h.state.specialistPlayerTabs.set("81:adc", "Player1#KR1");
        h.state.specialistManualTabs.add("81:adc");
        await h.compiled.ensureSpecialistRunes(h.state.live, { playerIndex: 1, manual: true, locked: false });
      } else if (mode === "new_game") {
        h.compiled.resetLiveGameScopedState(false, { reason: "game_changed", previous: h.state.live, next: make_live_snapshot(81, false, { gameId: 35102 }) });
      } else if (mode === "new_key") {
        h.state.riotKeyGeneration += 1;
        h.win.deepLegendsSpecialistRunes.resetPlayers(h.state);
      }
      await h.clock.flush();

      assert.equal(refill_req.aborted, true, `${mode}: 必须立即中止在途补齐请求`);
      if (mode === "hide" || mode === "leave") {
        await h.clock.advance(6000);
        assert.equal(h.requests.length, req_count_before, `${mode}: 离开/隐藏后不得再发新请求`);
      }

      // 迟到结果不得覆盖
      resolve_late();
      await h.clock.flush();
      if (mode === "hide" || mode === "leave") {
        assert.equal(h.state.specialistRunes.get("81:adc").length, 1, `${mode}: 保留已读 1 条，迟到 3 条不得回写`);
        // 回来后能续查并补齐到 3 条
        h.set_api_handler(null);
        if (mode === "hide") h.set_hidden(false);
        else h.enter_live_section();
        await h.clock.advance(5000);
        assert.equal(h.state.specialistRunes.get("81:adc").length, 3, `${mode}: 回来后满 5 秒应续查补齐到 3 条`);
      } else if (mode === "switch_player") {
        const p0_rows = (h.state.specialistRunes.get("81:adc") || []).filter((r) => r.playerIndex === 0);
        assert.equal(p0_rows.length, 1, "切选手后旧选手的迟到补齐不得覆盖，已读 1 条仍保留");
      } else if (mode === "new_game") {
        assert.equal(h.state.specialistRunes.size, 0, "换局后迟到补齐不得写入新局缓存");
      } else if (mode === "new_key") {
        assert.equal(h.state.specialistRunes.get("81:adc").length, 1, "换凭据后旧凭据迟到补齐不得回写");
      }
    } finally {
      h.cleanup();
    }
  }
});

test("R351 P1 核心5（额度 69/70/71 边界 + 锁定优先与竞态）", async () => {
  // 1) 额度 69 / 70 / 71 对照
  for (const quota of [69, 70, 71]) {
    const h = build_scheduler_harness({ remainingQuota: quota });
    try {
      h.push_champ_select_lite(81, false);
      await h.clock.advance(550);
      assert.equal(h.state.specialistRunes.get("81:adc").length, 1);

      await h.clock.advance(5000);
      assert.equal(h.refill_requests().length, 1, `额度=${quota}: 停留满 5 秒应发一次 refill=1`);
      const expected_rows = quota >= 70 ? 3 : 1;
      assert.equal(h.state.specialistRunes.get("81:adc").length, expected_rows, `额度=${quota}: 预期行数 ${expected_rows}`);
      assert.equal(h.section_state_for(81).loading, false, `额度=${quota}: 零骨架`);

      // 额度 69 停在 1 条后不得无限循环每 5 秒重发
      await h.clock.advance(10000);
      assert.equal(h.refill_requests().length, 1, `额度=${quota}: 不得循环重发 refill=1`);
    } finally {
      h.cleanup();
    }
  }

  // 2) 锁定立即优先补满（不等计时），以及与 5 秒定时器同时触发竞态
  const h_lock = build_scheduler_harness({ ignoreAbortReject: true });
  let resolve_refill_race = null;
  let resolve_locked_req = null;
  try {
    h_lock.set_api_handler(({ url }) => {
      if (url.pathname === "/api/gameplay/recommendations") {
        return Promise.resolve({ recommendations: { resolvedPosition: "adc", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "adc" } } });
      }
      if (url.pathname === "/api/gameplay/pro-runes") {
        return Promise.resolve({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }] });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("warmOnly") === "1") {
        return Promise.resolve({ position: "adc", players: make_roster(81, -1, "idle", false), runes: [] });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("refill") === "1") {
        return new Promise((resolve) => {
          resolve_refill_race = () => resolve({
            position: "adc",
            pending: false,
            unlockedSinglePaused: true,
            revision: 2,
            players: make_roster(81, 0, "ready", true),
            runes: [make_row("spec-81-0-0", 0, 3000, 81)],
          });
        });
      }
      if (url.pathname === "/api/gameplay/specialist-runes" && url.searchParams.get("locked") === "1") {
        return new Promise((resolve) => {
          resolve_locked_req = () => resolve({
            position: "adc",
            pending: false,
            unlockedSinglePaused: false,
            revision: 4,
            players: make_roster(81, 0, "ready", false),
            runes: [
              make_row("spec-81-0-0", 0, 3000, 81),
              make_row("spec-81-0-1", 0, 2000, 81),
              make_row("spec-81-0-2", 0, 1000, 81),
            ],
          });
        });
      }
      return Promise.resolve({
        position: "adc",
        pending: false,
        unlockedSinglePaused: true,
        revision: 1,
        players: make_roster(81, 0, "ready", true),
        runes: [make_row("spec-81-0-0", 0, 3000, 81)],
      });
    });

    h_lock.push_champ_select_lite(81, false);
    await h_lock.clock.advance(5550);
    // 5550ms 恰好 refill=1 刚发出，同 tick 玩家锁定英雄
    const refill_req = h_lock.refill_requests()[0];
    assert.ok(refill_req);
    h_lock.push_champ_select_lite(81, true);
    await h_lock.clock.flush();

    const locked_req = h_lock.non_warm_specialist_requests().find((r) => r.params.locked === "1");
    assert.ok(locked_req, "锁定必须立即发出 locked=1 完整请求");
    assert.equal(refill_req.aborted, true, "锁定必须立即中止同时在途的 refill=1");
    assert.equal(h_lock.section_state_for(81).loading, false, "已有 1 条行升级锁定时后台静默补齐零骨架");

    // 反向竞态：locked=1 在途时若被误调用 dwellRefill，绝不得打断 locked=1
    await h_lock.compiled.ensureSpecialistRunes(h_lock.state.live, { playerIndex: 0, locked: false, silentBackground: true, dwellRefill: true });
    assert.equal(locked_req.aborted, false, "dwellRefill 绝不能反向打断在途 locked=1 请求");

    // 旧 refill 迟到、新 locked=1 随后完成
    resolve_refill_race();
    await h_lock.clock.flush();
    assert.equal(h_lock.state.specialistRunes.get("81:adc").length, 1);
    resolve_locked_req();
    await h_lock.clock.flush();
    assert.equal(h_lock.state.specialistRunes.get("81:adc").length, 3, "locked=1 完成后补满 3 条");
  } finally {
    h_lock.cleanup();
  }
});

test("R351 P1 核心6（延后加载路径 + r277-deferred-fixture 独立函数抽取兼容）", async () => {
  // 1) 真实延后加载路径（初始模块未加载，经 deepLegendsSections.load 异步载入）
  const h_def = build_scheduler_harness({ deferredLoad: true });
  try {
    assert.equal(h_def.get_module_load_count(), 0);
    h_def.push_champ_select_lite(81, false);
    await h_def.clock.advance(550);
    assert.equal(h_def.get_module_load_count(), 1, "首次触发绝活哥应通过延后加载载入模块");
    assert.equal(h_def.state.specialistRunes.get("81:adc").length, 1);

    // 3s 后切 B，4.6s 切回 A，5s 后补齐到 3 条
    await h_def.clock.advance(3000);
    h_def.push_champ_select_lite(67, false);
    await h_def.clock.advance(1050);
    h_def.push_champ_select_lite(81, false);
    await h_def.clock.advance(5000);
    assert.equal(h_def.state.specialistRunes.get("81:adc").length, 3, "延后加载路径切回 A 满 5 秒应补齐到 3 条");
  } finally {
    h_def.cleanup();
  }

  // 2) r277-deferred-fixture 独立抽取 ensureSpecialistRunes 兼容路径
  const h_ext = build_scheduler_harness({ useExtractedFixture: true });
  try {
    h_ext.push_champ_select_lite(81, false);
    await h_ext.clock.advance(550);
    assert.equal(h_ext.state.specialistRunes.get("81:adc").length, 1);

    // 重复重入不推迟
    await h_ext.clock.advance(2000);
    await h_ext.compiled.ensureSpecialistRunes(h_ext.state.live, { locked: false });
    await h_ext.clock.advance(3000);
    assert.equal(h_ext.refill_requests().length, 1, "独立抽取函数同样保持原 5 秒截止时间");
    assert.equal(h_ext.state.specialistRunes.get("81:adc").length, 3);
  } finally {
    h_ext.cleanup();
  }
});

test("R351 P4 前端渐进请求链（预热→防抖→首包→complete轮询→首显计时→停留补齐轮询→切走取消与迟到拦截）", async () => {
  const h = build_scheduler_harness({ ignoreAbortReject: true });
  let delayed_resolvers = [];
  const schedule_reply = (delay_ms, payload_fn) => new Promise((resolve) => {
    const id = h.clock.setTimeout(() => resolve(payload_fn()), delay_ms);
    delayed_resolvers.push({ id, resolve, payload_fn });
  });

  try {
    h.set_api_handler(({ url }) => {
      if (url.pathname === "/api/gameplay/recommendations") {
        return schedule_reply(40, () => ({ recommendations: { resolvedPosition: "adc", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "adc" } } }));
      }
      if (url.pathname === "/api/gameplay/pro-runes") {
        return schedule_reply(40, () => ({ pros: [{ key: "pro-1", title: "Pro", playerName: "Pro", playedAt: 1000 }] }));
      }
      if (url.pathname === "/api/gameplay/specialist-runes") {
        const cid = Number(url.searchParams.get("championId"));
        const p_idx = Number(url.searchParams.get("player") || 0);
        const is_warm = url.searchParams.get("warmOnly") === "1";
        const is_complete = url.searchParams.get("complete") === "1";
        const is_refill = url.searchParams.get("refill") === "1";
        const since = Number(url.searchParams.get("since") || 0);

        if (is_warm) {
          return schedule_reply(50, () => ({ position: "adc", players: make_roster(cid, -1, "idle", false), runes: [] }));
        }
        if (!is_refill && !is_complete) {
          // 首包：正在扫描中（pending=true, rev=0, 0 行）
          return schedule_reply(80, () => ({
            position: "adc",
            pending: true,
            backgroundPending: false,
            waitSeconds: 0,
            revision: 0,
            players: make_roster(cid, p_idx, "scanning", false),
            runes: [],
          }));
        }
        if (!is_refill && is_complete) {
          // 轮询返回首条完整行（耗时 120ms，首显发生在 550+80+120=750ms）
          return schedule_reply(120, () => ({
            position: "adc",
            pending: false,
            backgroundPending: false,
            unlockedSinglePaused: true,
            waitSeconds: 0,
            revision: 1,
            players: make_roster(cid, p_idx, "ready", true),
            runes: [make_row(`spec-${cid}-${p_idx}-0`, p_idx, 3000, cid)],
          }));
        }
        if (is_refill && !is_complete) {
          // 补齐首包：后台静默补齐中（pending=false, backgroundPending=true, rev=1）
          return schedule_reply(60, () => ({
            position: "adc",
            pending: false,
            backgroundPending: true,
            unlockedSinglePaused: true,
            waitSeconds: 0,
            revision: 1,
            players: make_roster(cid, p_idx, "ready", true),
            runes: [make_row(`spec-${cid}-${p_idx}-0`, p_idx, 3000, cid)],
          }));
        }
        // 补齐 complete=1&since=1 轮询：返回完整 3 条
        assert.equal(since, 1);
        return schedule_reply(140, () => ({
          position: "adc",
          pending: false,
          backgroundPending: false,
          unlockedSinglePaused: false,
          waitSeconds: 0,
          revision: 3,
          players: make_roster(cid, p_idx, "ready", false),
          runes: [
            make_row(`spec-${cid}-${p_idx}-0`, p_idx, 3000, cid),
            make_row(`spec-${cid}-${p_idx}-1`, p_idx, 2000, cid),
            make_row(`spec-${cid}-${p_idx}-2`, p_idx, 1000, cid),
          ],
        }));
      }
      return Promise.resolve({});
    });

    // t=0 悬停英雄 81
    h.push_champ_select_lite(81, false);
    await h.clock.advance(750);
    // 校验：350ms 预热，550ms 首包(630ms回)，630ms complete=1&since=0(750ms回首条完整行)
    const first_visible_render = h.renders.find((r) => r.key === "81:adc" && r.row_count >= 1);
    assert.ok(first_visible_render, "应记录首条完整可见渲染");
    assert.equal(first_visible_render.at_ms, 750, "首显前等待 = 550ms防抖 + 80ms首包 + 120ms轮询 = 750ms");

    // 区分首显前等待与首显后停留：在 t=5650（距切换 5.65s，但距首显 750ms 仅 4.9s）不得补齐
    await h.clock.advance(4900); // t=5650
    assert.equal(h.refill_requests().length, 0, "距首显仅 4.9s（即使距切换已 5.65s）不得提前补齐");

    // 再推进 100ms 到 t=5750（距首显恰好 5.0s）：触发 refill=1 渐进补齐链
    await h.clock.advance(100); // t=5750
    assert.equal(h.refill_requests().length, 1, "距首显恰好 5.0s 触发 refill=1");
    assert.equal(h.section_state_for(81).loading, false, "refill=1 首包在途期间零骨架");

    await h.clock.advance(60); // t=5810，收到 backgroundPending=true，发出 complete=1&since=1&refill=1
    assert.equal(h.refill_requests().length, 2, "后台补齐应进入 complete=1&since=1&refill=1 轮询");
    assert.equal(h.section_state_for(81).loading, false, "refill=1 轮询期间零骨架");

    await h.clock.advance(140); // t=5950，3 条补齐完毕
    assert.equal(h.state.specialistRunes.get("81:adc").length, 3, "真实渐进轮询链补齐到 3 条");

    // 再切到英雄 67，在首包 complete=1 轮询在途时（t=5950+650=6600）切走去 236，验证取消与迟到不回写
    h.push_champ_select_lite(67, false);
    await h.clock.advance(650); // 350 warm + 550 init + 80 init reply = 630 -> complete=1 在途
    const c67_poll = h.specialist_requests().find((r) => r.params.championId === "67" && r.params.complete === "1");
    assert.ok(c67_poll, "英雄 67 应进入 complete=1 轮询");
    assert.equal(c67_poll.aborted, false);

    h.push_champ_select_lite(236, false);
    await h.clock.flush();
    assert.equal(c67_poll.aborted, true, "切到 236 时必须中止 67 的在途轮询");
    await h.clock.advance(200); // 让 67 迟到响应触发
    assert.equal(h.state.specialistRunes.has("67:adc"), false, "67 切走后迟到的轮询结果不得写入缓存");

    collected_evidence.progressive_chain = {
      first_show_ms: first_visible_render.at_ms,
      refill_init_ms: h.refill_requests()[0].at_ms,
      refill_poll_ms: h.refill_requests()[1].at_ms,
      final_rows_81: h.state.specialistRunes.get("81:adc").length,
      c67_poll_aborted: c67_poll.aborted,
      c67_late_blocked: !h.state.specialistRunes.has("67:adc"),
      requests: h.specialist_requests().map((r) => ({
        at_ms: r.at_ms,
        params: r.params,
        aborted: r.aborted,
      })),
    };
  } finally {
    h.cleanup();
  }
});

test("R351 回归：norm_spec_key / needs_dwell_refill / schedule_readiness 统一分路别名查找键（直接模块调用 + 实际入口）", async () => {
  const dom = new JSDOM("<!doctype html><html><body></body></html>");
  try {
    const mod = load_specialist_module(dom.window);
    assert.equal(typeof mod.norm_spec_key, "function", "应导出共用纯函数 norm_spec_key");

    // 1) 直接模块调用：norm_spec_key 覆盖原始键、别名键、大小写、其他分路与非两段键
    assert.equal(mod.norm_spec_key("81:bottom"), "81:adc");
    assert.equal(mod.norm_spec_key("81:BOTTOM"), "81:adc");
    assert.equal(mod.norm_spec_key("81:adc"), "81:adc");
    assert.equal(mod.norm_spec_key("157:middle"), "157:mid");
    assert.equal(mod.norm_spec_key("157:mid"), "157:mid");
    assert.equal(mod.norm_spec_key("412:utility"), "412:support");
    assert.equal(mod.norm_spec_key("412:support"), "412:support");
    assert.equal(mod.norm_spec_key("81:top"), "81:top");
    assert.equal(mod.norm_spec_key("81:auto:0"), "81:auto:0");

    // 2) 直接模块调用：needs_dwell_refill 与 schedule_readiness 双向兼容别名键，且不混分路与对位
    const alias_pairs = [
      { cid: 81, canon: "81:adc", alias: "81:bottom", other_lane: "81:top", enemy: 222 },
      { cid: 157, canon: "157:mid", alias: "157:middle", other_lane: "157:top", enemy: 238 },
      { cid: 412, canon: "412:support", alias: "412:utility", other_lane: "412:mid", enemy: 89 },
    ];
    for (const pair of alias_pairs) {
      // 正向：缓存存规范键，用原始键与别名键查询
      const st_canon = {
        specialistRunes: new Map([[pair.canon, [make_row(`r-${pair.cid}`, 0, 3000, pair.cid)]]]),
        specialistPlayers: new Map([[pair.canon, [
          { index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
          { index: 1, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
        ]]]),
        specialistRequestMeta: new Map([[pair.canon, { enemy: pair.enemy, unlockedSinglePaused: true }]]),
        specialistPending: new Map(),
        specialistPlayerTabs: new Map([[pair.canon, "Alpha#KR1"]]),
      };
      assert.equal(mod.needs_dwell_refill(st_canon, { key: pair.canon }), true, `规范键 ${pair.canon} 应命中 paused`);
      assert.equal(mod.needs_dwell_refill(st_canon, { key: pair.alias }), true, `别名键 ${pair.alias} 应命中 ${pair.canon}`);
      assert.deepEqual(mod.schedule_readiness(st_canon, { key: pair.alias }, pair.enemy), { ready: true, paused: true, has_players: true });
      // 不同分路绝不混用
      assert.equal(mod.needs_dwell_refill(st_canon, { key: pair.other_lane }), false, `另一分路 ${pair.other_lane} 不得混入`);
      assert.deepEqual(mod.schedule_readiness(st_canon, { key: pair.other_lane }, pair.enemy), { ready: false, paused: false, has_players: false });
      // 不同对位绝不混用
      assert.deepEqual(mod.schedule_readiness(st_canon, { key: pair.alias }, pair.enemy + 1), { ready: false, paused: false, has_players: true });
      // 选手 tab 指向非暂停选手时，别名键同样返回 false
      st_canon.specialistPlayerTabs.set(pair.canon, "Beta#KR1");
      assert.equal(mod.needs_dwell_refill(st_canon, { key: pair.alias }), false, "切换到已完整选手后别名键应返回 false");
      assert.deepEqual(mod.schedule_readiness(st_canon, { key: pair.alias }, pair.enemy), { ready: true, paused: false, has_players: true });

      // 反向：缓存存别名键，用规范键查询
      const st_alias = {
        specialistRunes: new Map([[pair.alias, [make_row(`ra-${pair.cid}`, 0, 3000, pair.cid)]]]),
        specialistPlayers: new Map([[pair.alias, [{ index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true }]]]),
        specialistRequestMeta: new Map([[pair.alias, { enemy: pair.enemy, unlockedSinglePaused: true }]]),
        specialistPending: new Map(),
        specialistPlayerTabs: new Map([[pair.alias, "Alpha#KR1"]]),
      };
      assert.equal(mod.needs_dwell_refill(st_alias, { key: pair.canon }), true, `规范键 ${pair.canon} 应反向命中别名缓存 ${pair.alias}`);
      assert.deepEqual(mod.schedule_readiness(st_alias, { key: pair.canon }, pair.enemy), { ready: true, paused: true, has_players: true });
      assert.deepEqual(mod.schedule_readiness(st_alias, { key: pair.canon }, pair.enemy + 1), { ready: false, paused: false, has_players: true });
    }
  } finally {
    dom.window.close();
  }

  // 3) 实际入口验证：经 gameplay.js 原样 scheduleChampSelectLoads 校验别名分路命中、异分路隔离与异对位隔离
  const h = build_scheduler_harness();
  try {
    h.state.specialistPlayers ||= new Map();
    h.state.specialistRequestMeta ||= new Map();
    h.state.specialistPlayerTabs ||= new Map();
    const make_entry_live = (cid, live_pos, enemy_id) => make_live_snapshot(cid, false, {
      position: live_pos,
      players: [
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 0, position: live_pos, championId: 0, championPickIntent: cid, championLocked: false, spell1Id: 4, spell2Id: 7 },
        { isCurrent: false, isAlly: false, teamId: 200, cellId: 5, position: live_pos, championId: enemy_id, championLocked: true, spell1Id: 4, spell2Id: 7 },
      ],
    });
    const lane_cases = [
      { cid: 81, live_pos: "bottom", cache_key: "81:adc", enemy_id: 222 },
      { cid: 157, live_pos: "middle", cache_key: "157:mid", enemy_id: 238 },
      { cid: 412, live_pos: "utility", cache_key: "412:support", enemy_id: 89 },
    ];
    for (const c of lane_cases) {
      const canon_lane = c.cache_key.split(":")[1];
      h.state.specialistRunes.set(c.cache_key, [make_row(`cached-${c.cid}`, 0, 3000, c.cid, canon_lane)]);
      h.state.specialistPlayers.set(c.cache_key, make_roster(c.cid, 0, "ready", true));
      h.state.specialistRequestMeta.set(c.cache_key, { enemy: c.enemy_id, locked: "0", unlockedSinglePaused: true });
      h.state.specialistPlayerTabs.set(c.cache_key, `P${c.cid}_0#KR1`);

      h.state.live = make_entry_live(c.cid, c.live_pos, c.enemy_id);
      const rt = h.compiled.liveRecommendationTarget(h.state.live);
      if (rt?.key) {
        h.state.liveRecommendations.set(rt.key, {
          resolvedPosition: canon_lane,
          hasTopPlayers: true,
          runes: { opgg: [{ key: "opgg" }] },
          build: { position: canon_lane },
        });
      }
      const before_reqs = h.specialist_requests().length;
      h.compiled.scheduleChampSelectLoads(h.state.live);
      await h.clock.flush();
      assert.ok(h.state.specialist_dwell_state?.timer_id, `${c.live_pos}/${c.cache_key} 实际入口应识别暂停态并立即挂起停留计时`);
      await h.clock.advance(600);
      assert.equal(h.specialist_requests().length, before_reqs, `${c.live_pos}/${c.cache_key} 命中缓存时不得再发 550ms 首包请求`);
      await h.clock.advance(4400);
      assert.equal(h.refill_requests().filter((r) => Number(r.params.championId) === c.cid).length, 1, `${c.live_pos}/${c.cache_key} 停留满 5 秒应发出 refill=1`);
    }

    // 缓存仅存别名键 99:middle 时，实际入口 scheduleChampSelectLoads 经 schedule_readiness 同样命中就绪态（不触发 550ms 防抖首包）
    h.state.specialistRunes.set("99:middle", [make_row("cached-99", 0, 3000, 99, "mid")]);
    h.state.specialistPlayers.set("99:middle", make_roster(99, 0, "ready", false));
    h.state.specialistRequestMeta.set("99:middle", { enemy: 238, locked: "0", unlockedSinglePaused: false });
    h.state.live = make_entry_live(99, "middle", 238);
    const rt_99 = h.compiled.liveRecommendationTarget(h.state.live);
    if (rt_99?.key) {
      h.state.liveRecommendations.set(rt_99.key, { resolvedPosition: "mid", hasTopPlayers: true, runes: { opgg: [{ key: "opgg" }] }, build: { position: "mid" } });
    }
    const before_alias_99 = h.specialist_requests().length;
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.advance(600);
    assert.equal(h.specialist_requests().length, before_alias_99, "缓存仅存 99:middle 时实际入口应识别已就绪，不再重发首包");

    // 另一分路（81:top）不得误命中 81:adc 缓存
    h.state.specialist_dwell_state = null;
    h.state.specialist_dwell_done_stay = null;
    h.state.live = make_entry_live(81, "top", 222);
    const before_top = h.specialist_requests().length;
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.flush();
    assert.equal(h.state.specialist_dwell_state, null, "另一分路 81:top 不得误命中 81:adc 缓存挂起停留计时");
    await h.clock.advance(550);
    assert.ok(h.specialist_requests().length > before_top, "另一分路 81:top 应按未命中缓存走正常首包请求");

    // 相同分路但不同对位（敌方从 222 换为 51）不得误命中 81:adc(enemy=222) 缓存
    h.state.specialistRunes.set("81:adc", [make_row("cached-81-e222", 0, 3000, 81, "adc")]);
    h.state.specialistPlayers.set("81:adc", make_roster(81, 0, "ready", true));
    h.state.specialistRequestMeta.set("81:adc", { enemy: 222, locked: "0", unlockedSinglePaused: true });
    h.state.specialist_dwell_state = null;
    h.state.specialist_dwell_done_stay = null;
    h.state.live = make_entry_live(81, "bottom", 51);
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.flush();
    assert.equal(h.state.specialist_dwell_state, null, "不同对位（enemy=51 vs 222）不得误命中旧缓存挂起停留计时");
  } finally {
    h.cleanup();
  }
});

test("R351 回归：原键与规范键并存时按单一主缓存键配套读取，防止跨键拼接（直接模块 + 实际入口切回与敌人变化）", async () => {
  const dom = new JSDOM("<!doctype html><html><body></body></html>");
  try {
    const mod = load_specialist_module(dom.window);

    // 1) 两键并存且五表（meta/pending/players/runes/tab）相反：各自严格按主缓存键配套读取
    const st_opposite = {
      specialistRunes: new Map([
        ["81:bottom", [make_row("r-bottom", 0, 3000, 81, "bottom")]],
        ["81:adc", [make_row("r-adc", 0, 3000, 81, "adc")]],
      ]),
      specialistPlayers: new Map([
        ["81:bottom", [
          { index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
          { index: 1, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
        ]],
        ["81:adc", [
          { index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
          { index: 1, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
        ]],
      ]),
      specialistRequestMeta: new Map([
        ["81:bottom", { enemy: 222, unlockedSinglePaused: false }],
        ["81:adc", { enemy: 51, unlockedSinglePaused: true }],
      ]),
      specialistPending: new Map([
        ["81:bottom", { pending: false, sameMatchupPending: false }],
        ["81:adc", { pending: true, sameMatchupPending: false }],
      ]),
      specialistPlayerTabs: new Map([
        ["81:bottom", "Beta#KR1"],
        ["81:adc", "Alpha#KR1"],
      ]),
    };
    assert.equal(mod.needs_dwell_refill(st_opposite, { key: "81:bottom" }), false, "查询 81:bottom 应读自身 tab=Beta(paused=false)");
    assert.deepEqual(mod.schedule_readiness(st_opposite, { key: "81:bottom" }, 222), { ready: true, paused: false, has_players: true });
    assert.deepEqual(mod.schedule_readiness(st_opposite, { key: "81:bottom" }, 51), { ready: false, paused: false, has_players: true }, "81:bottom 不得借用 81:adc 的 enemy=51");
    assert.equal(mod.needs_dwell_refill(st_opposite, { key: "81:adc" }), true, "查询 81:adc 应读自身 tab=Alpha(paused=true)");
    assert.deepEqual(mod.schedule_readiness(st_opposite, { key: "81:adc" }, 51), { ready: false, paused: false, has_players: true }, "81:adc 有效 pending=true 不得被丢弃");
    st_opposite.specialistPending.delete("81:adc");
    assert.deepEqual(mod.schedule_readiness(st_opposite, { key: "81:adc" }, 51), { ready: true, paused: true, has_players: true });
    assert.deepEqual(mod.schedule_readiness(st_opposite, { key: "81:adc" }, 222), { ready: false, paused: false, has_players: true });

    // 2) 原键仅有残留 meta/tab/pending(false)，规范键有活跃缓存与有效 pending(true) 和不同敌人：活跃键优先，禁止跨键拼接
    const st_stale_raw = {
      specialistRunes: new Map([["81:adc", [make_row("r-adc-live", 0, 3000, 81, "adc")]]]),
      specialistPlayers: new Map([["81:adc", [
        { index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
        { index: 1, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
      ]]]),
      specialistRequestMeta: new Map([
        ["81:bottom", { enemy: 222, unlockedSinglePaused: false }],
        ["81:adc", { enemy: 51, unlockedSinglePaused: true }],
      ]),
      specialistPending: new Map([
        ["81:bottom", { pending: false, sameMatchupPending: false }],
        ["81:adc", { pending: true, sameMatchupPending: false }],
      ]),
      specialistPlayerTabs: new Map([
        ["81:bottom", "Beta#KR1"],
        ["81:adc", "Alpha#KR1"],
      ]),
    };
    assert.deepEqual(
      mod.schedule_readiness(st_stale_raw, { key: "81:bottom" }, 222),
      { ready: false, paused: false, has_players: true },
      "不得把 81:bottom 残留 meta(enemy=222)/pending(false) 与 81:adc 活跃数据拼接误判 ready"
    );
    assert.equal(
      mod.needs_dwell_refill(st_stale_raw, { key: "81:bottom" }),
      true,
      "活跃键 81:adc 优先于 81:bottom 残留 tab=Beta，应返回 Alpha 的 paused=true"
    );
    // 清除 81:adc 的 pending 后，仍严格按 81:adc 的 enemy=51 判定，不允许 enemy=222 跨敌人误判 ready
    st_stale_raw.specialistPending.delete("81:adc");
    assert.deepEqual(
      mod.schedule_readiness(st_stale_raw, { key: "81:bottom" }, 222),
      { ready: false, paused: false, has_players: true },
      "清除 pending 后 enemy=222 仍不得跨敌人命中 81:adc(enemy=51)"
    );
    assert.deepEqual(
      mod.schedule_readiness(st_stale_raw, { key: "81:bottom" }, 51),
      { ready: true, paused: true, has_players: true },
      "enemy=51 命中 81:adc 且 readiness 与 paused 同键一致"
    );

    // 3) runes 在原键而 players 在规范键时，不得把规范键 players 拼到原键上
    const st_split_runes_players = {
      specialistRunes: new Map([["157:middle", [make_row("r-mid", 0, 3000, 157, "mid")]]]),
      specialistPlayers: new Map([["157:mid", [
        { index: 0, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
      ]]]),
      specialistRequestMeta: new Map([
        ["157:middle", { enemy: 238, unlockedSinglePaused: true }],
        ["157:mid", { enemy: 7, unlockedSinglePaused: false }],
      ]),
      specialistPending: new Map(),
      specialistPlayerTabs: new Map([["157:mid", "Beta#KR1"]]),
    };
    assert.equal(mod.needs_dwell_refill(st_split_runes_players, { key: "157:middle" }), true, "157:middle 应读自身 meta.unlockedSinglePaused=true，不拼接 157:mid 的 players");
    assert.deepEqual(
      mod.schedule_readiness(st_split_runes_players, { key: "157:middle" }, 238),
      { ready: true, paused: true, has_players: false },
      "157:middle 不得借用 157:mid 的 players 导致 has_players/paused 错配"
    );

    // 4) 仅别名存在且规范键仅残留 tab：活跃别名键优先于残留 tab
    const st_alias_only_with_stale_tab = {
      specialistRunes: new Map([["412:utility", [make_row("r-sup", 0, 3000, 412, "support")]]]),
      specialistPlayers: new Map([["412:utility", [
        { index: 0, playerName: "Alpha", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
        { index: 1, playerName: "Beta", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
      ]]]),
      specialistRequestMeta: new Map([["412:utility", { enemy: 89, unlockedSinglePaused: true }]]),
      specialistPending: new Map(),
      specialistPlayerTabs: new Map([
        ["412:support", "Beta#KR1"],
        ["412:utility", "Alpha#KR1"],
      ]),
    };
    assert.equal(mod.needs_dwell_refill(st_alias_only_with_stale_tab, { key: "412:support" }), true, "仅别名 412:utility 活跃时，412:support 残留 tab 不得抢占");
    assert.deepEqual(
      mod.schedule_readiness(st_alias_only_with_stale_tab, { key: "412:support" }, 89),
      { ready: true, paused: true, has_players: true }
    );
  } finally {
    dom.window.close();
  }

  // 5) 实际入口验证：81:bottom 残留旧 tab/meta/pending(false) 时，切英雄再切回 81(enemy=222) 按 81:adc 补齐；敌人变为 51 不得误判 ready
  const h = build_scheduler_harness();
  try {
    h.state.specialistPlayers ||= new Map();
    h.state.specialistRequestMeta ||= new Map();
    h.state.specialistPending ||= new Map();
    h.state.specialistPlayerTabs ||= new Map();
    const make_entry_live = (cid, live_pos, enemy_id) => make_live_snapshot(cid, false, {
      position: live_pos,
      players: [
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 0, position: live_pos, championId: 0, championPickIntent: cid, championLocked: false, spell1Id: 4, spell2Id: 7 },
        { isCurrent: false, isAlly: false, teamId: 200, cellId: 5, position: live_pos, championId: enemy_id, championLocked: true, spell1Id: 4, spell2Id: 7 },
      ],
    });

    // 81:adc 为真实活跃缓存（enemy=222，首位暂停，第二位完整）；81:bottom 残留相反 meta(enemy=51)/tab(第二位)/pending(false)
    h.state.specialistRunes.set("81:adc", [make_row("cached-81-adc", 0, 3000, 81, "adc")]);
    h.state.specialistPlayers.set("81:adc", [
      { index: 0, playerName: "P81_0", tagLine: "KR1", state: "ready", unlockedSinglePaused: true },
      { index: 1, playerName: "P81_1", tagLine: "KR1", state: "ready", unlockedSinglePaused: false },
    ]);
    h.state.specialistRequestMeta.set("81:adc", { enemy: 222, locked: "0", unlockedSinglePaused: true });
    h.state.specialistPlayerTabs.set("81:adc", "P81_0#KR1");
    h.state.specialistRequestMeta.set("81:bottom", { enemy: 51, locked: "0", unlockedSinglePaused: false });
    h.state.specialistPending.set("81:bottom", { pending: false, sameMatchupPending: false });
    h.state.specialistPlayerTabs.set("81:bottom", "P81_1#KR1");

    // 先切去英雄 236，再切回 81(bottom, enemy=222)
    h.state.live = make_entry_live(236, "bottom", 222);
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.flush();

    h.state.live = make_entry_live(81, "bottom", 222);
    const rt_81 = h.compiled.liveRecommendationTarget(h.state.live);
    if (rt_81?.key) {
      h.state.liveRecommendations.set(rt_81.key, {
        resolvedPosition: "adc",
        hasTopPlayers: true,
        runes: { opgg: [{ key: "opgg" }] },
        build: { position: "adc" },
      });
    }
    const before_return = h.specialist_requests().length;
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.flush();
    assert.ok(h.state.specialist_dwell_state?.timer_id, "切回 81(bottom, enemy=222) 应命中 81:adc 活跃缓存并挂起停留计时，不受 81:bottom 残留 meta/tab 污染");
    await h.clock.advance(600);
    assert.equal(h.specialist_requests().length, before_return, "切回命中 81:adc 缓存时不得重发 550ms 首包");
    await h.clock.advance(4400);
    assert.equal(h.refill_requests().filter((r) => Number(r.params.championId) === 81).length, 1, "切回停留满 5 秒应触发一次 refill=1");

    // 敌人变化为 51（与 81:bottom 残留 meta 相同、与 81:adc 实际缓存不同）：不得误判 ready，应走正常首包
    h.state.specialist_dwell_state = null;
    h.state.specialist_dwell_done_stay = null;
    h.state.live = make_entry_live(81, "bottom", 51);
    const before_enemy_change = h.specialist_requests().length;
    h.compiled.scheduleChampSelectLoads(h.state.live);
    await h.clock.flush();
    assert.equal(h.state.specialist_dwell_state, null, "敌人变为 51 时不得受 81:bottom 残留 meta(enemy=51) 误导挂起停留计时");
    await h.clock.advance(550);
    assert.ok(h.specialist_requests().length > before_enemy_change, "敌人变为 51 时应按未命中缓存重新发起首包请求");
  } finally {
    h.cleanup();
  }
});

test("R351 回归：原键残留空数组/旧非空runes且同批meta落规范键时，按响应归属与同对位优先级选中主缓存键（含真实ensure→响应→schedule、反向别名与不同enemy隔离）", async () => {
  const make_entry_live = (cid, live_pos, enemy_id) => make_live_snapshot(cid, false, {
    position: live_pos,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, cellId: 0, position: live_pos, championId: 0, championPickIntent: cid, championLocked: false, spell1Id: 4, spell2Id: 7 },
      { isCurrent: false, isAlly: false, teamId: 200, cellId: 5, position: live_pos, championId: enemy_id, championLocked: true, spell1Id: 4, spell2Id: 7 },
    ],
  });

  // 1) 真实 ensure -> write_empty_sample 给 81:bottom 写 [] -> 再次 ensure 响应回 position=adc（同批 meta 写两键）-> pending 解除后 paused + schedule 切回补齐
  {
    let step = "empty_sample";
    let release_complete = null;
    const h = build_scheduler_harness({
      apiHandler: ({ url }) => {
        if (url.pathname === "/api/gameplay/recommendations") {
          return Promise.resolve({
            recommendations: {
              resolvedPosition: "bottom",
              hasTopPlayers: true,
              runes: { opgg: [{ key: "opgg" }] },
              build: { position: "bottom" },
            },
          });
        }
        if (url.pathname === "/api/gameplay/pro-runes") {
          return Promise.resolve({ pros: [], stale: false });
        }
        if (url.pathname === "/api/gameplay/specialist-runes") {
          const is_complete = url.searchParams.get("complete") === "1";
          const is_refill = url.searchParams.get("refill") === "1";
          if (step === "empty_sample") {
            return Promise.resolve({ reason: "no-position-sample", runes: [] });
          }
          if (is_refill) {
            return Promise.resolve({
              position: "adc",
              pending: false,
              unlockedSinglePaused: false,
              players: make_roster(81, 0, "ready", false),
              runes: [
                make_row("r81-0", 0, 3000, 81, "adc"),
                make_row("r81-1", 0, 2000, 81, "adc"),
                make_row("r81-2", 0, 1000, 81, "adc"),
              ],
            });
          }
          if (!is_complete) {
            return Promise.resolve({
              position: "adc",
              pending: true,
              revision: 1,
              unlockedSinglePaused: false,
              players: make_roster(81, 0, "scanning", false),
              runes: [],
            });
          }
          return new Promise((resolve) => {
            release_complete = () => resolve({
              position: "adc",
              pending: false,
              revision: 2,
              unlockedSinglePaused: true,
              players: make_roster(81, 0, "ready", true),
              runes: [make_row("r81-0", 0, 3000, 81, "adc")],
            });
          });
        }
        return Promise.resolve({});
      },
    });
    try {
      h.state.live = make_entry_live(81, "bottom", 222);
      const rt = h.compiled.liveRecommendationTarget(h.state.live);
      if (rt?.key) {
        h.state.liveRecommendations.set(rt.key, {
          resolvedPosition: "bottom",
          hasTopPlayers: true,
          runes: { opgg: [{ key: "opgg" }] },
          build: { position: "bottom" },
        });
      }
      // 第一轮：无 position 的 no-position-sample 写入 81:bottom = []
      await h.compiled.ensureSpecialistRunes(h.state.live, { locked: false });
      assert.deepEqual(h.state.specialistRunes.get("81:bottom"), [], "write_empty_sample 应给 81:bottom 写入空数组");
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 222),
        { ready: true, paused: false, has_players: false },
        "有效空样本单独存在时仍应判定为已完成"
      );

      // 第二轮：同目标重试返回 position=adc 且 pending=true，players/pending 仅写 81:adc，同批 meta 写两键
      step = "resolved_adc";
      const flight_promise = h.compiled.ensureSpecialistRunes(h.state.live, { locked: false, retry: true });
      await h.clock.flush();
      assert.equal(typeof release_complete, "function", "应进入 complete=1 等待态");
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 222),
        { ready: false, paused: false, has_players: true },
        "81:bottom 残留 [] 时不得抢先返回 ready，应采信实际响应归属 81:adc 的 pending 与 players"
      );

      // pending 解除后返回单条暂停态
      release_complete();
      await flight_promise;
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 222),
        { ready: true, paused: true, has_players: true },
        "pending 解除后应读取 81:adc 的 paused=true 与 has_players=true"
      );
      assert.equal(h.win.deepLegendsSpecialistRunes.needs_dwell_refill(h.state, { key: "81:bottom" }), true);

      // 真实 scheduleChampSelectLoads 切去 236 再切回 81(bottom, enemy=222)，应挂起停留计时并补齐
      h.state.live = make_entry_live(236, "bottom", 222);
      h.compiled.scheduleChampSelectLoads(h.state.live);
      await h.clock.flush();

      h.state.live = make_entry_live(81, "bottom", 222);
      const before_return = h.specialist_requests().length;
      h.compiled.scheduleChampSelectLoads(h.state.live);
      await h.clock.flush();
      assert.ok(h.state.specialist_dwell_state?.timer_id, "切回 81(bottom) 应识别 81:adc 的 paused=true 并挂起 5 秒停留计时");
      await h.clock.advance(600);
      assert.equal(h.specialist_requests().length, before_return, "命中缓存切回时不应重发首包");
      await h.clock.advance(4400);
      assert.equal(h.refill_requests().filter((r) => Number(r.params.championId) === 81).length, 1, "停留满 5 秒应触发一次 refill=1");
    } finally {
      h.cleanup();
    }
  }

  // 2) 真实 ensure -> 原键 81:bottom 残留旧非空 runes + 响应回 position=adc（同批 meta 写两键）
  {
    let release_complete = null;
    const h = build_scheduler_harness({
      apiHandler: ({ url }) => {
        if (url.pathname === "/api/gameplay/specialist-runes") {
          const is_complete = url.searchParams.get("complete") === "1";
          if (!is_complete) {
            return Promise.resolve({
              position: "adc",
              pending: true,
              revision: 1,
              unlockedSinglePaused: false,
              players: make_roster(81, 0, "scanning", false),
              runes: [],
            });
          }
          return new Promise((resolve) => {
            release_complete = () => resolve({
              position: "adc",
              pending: false,
              revision: 2,
              unlockedSinglePaused: true,
              players: make_roster(81, 0, "ready", true),
              runes: [make_row("r81-fresh", 0, 4000, 81, "adc")],
            });
          });
        }
        return Promise.resolve({});
      },
    });
    try {
      h.state.live = make_entry_live(81, "bottom", 222);
      const rt = h.compiled.liveRecommendationTarget(h.state.live);
      if (rt?.key) {
        h.state.liveRecommendations.set(rt.key, {
          resolvedPosition: "bottom",
          hasTopPlayers: true,
          runes: { opgg: [{ key: "opgg" }] },
          build: { position: "bottom" },
        });
      }
      // 预置 81:bottom 旧非空 runes
      h.state.specialistRunes.set("81:bottom", [make_row("r81-stale-bottom", 0, 1000, 81, "bottom")]);
      const flight_promise = h.compiled.ensureSpecialistRunes(h.state.live, { locked: false, retry: true });
      await h.clock.flush();
      assert.equal(typeof release_complete, "function");
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 222),
        { ready: false, paused: false, has_players: true },
        "81:bottom 残留旧非空 runes 时，同批响应归属 81:adc 仍应优先返回 pending 未就绪"
      );

      release_complete();
      await flight_promise;
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 222),
        { ready: true, paused: true, has_players: true },
        "pending 解除后应继续采信 81:adc 的 paused=true 与 players"
      );
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:bottom" }, 51),
        { ready: false, paused: false, has_players: true },
        "不同 enemy(51 vs 222) 不得误判为 ready"
      );
    } finally {
      h.cleanup();
    }
  }

  // 3) 反向别名：真实 ensure 请求 81:adc（原键残留空数组），响应回 position=bottom
  {
    let release_complete = null;
    const h = build_scheduler_harness({
      apiHandler: ({ url }) => {
        if (url.pathname === "/api/gameplay/specialist-runes") {
          const is_complete = url.searchParams.get("complete") === "1";
          if (!is_complete) {
            return Promise.resolve({
              position: "bottom",
              pending: true,
              revision: 1,
              unlockedSinglePaused: false,
              players: make_roster(81, 0, "scanning", false),
              runes: [],
            });
          }
          return new Promise((resolve) => {
            release_complete = () => resolve({
              position: "bottom",
              pending: false,
              revision: 2,
              unlockedSinglePaused: true,
              players: make_roster(81, 0, "ready", true),
              runes: [make_row("r81-rev-bottom", 0, 4000, 81, "bottom")],
            });
          });
        }
        return Promise.resolve({});
      },
    });
    try {
      h.state.live = make_entry_live(81, "adc", 222);
      const rt = h.compiled.liveRecommendationTarget(h.state.live);
      if (rt?.key) {
        h.state.liveRecommendations.set(rt.key, {
          resolvedPosition: "adc",
          hasTopPlayers: true,
          runes: { opgg: [{ key: "opgg" }] },
          build: { position: "adc" },
        });
      }
      h.state.specialistRunes.set("81:adc", []);
      const flight_promise = h.compiled.ensureSpecialistRunes(h.state.live, { locked: false, retry: true });
      await h.clock.flush();
      assert.equal(typeof release_complete, "function");
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:adc" }, 222),
        { ready: false, paused: false, has_players: true },
        "反向别名 81:adc -> 81:bottom 时，81:adc 残留 [] 不得抢先返回 ready"
      );

      release_complete();
      await flight_promise;
      assert.deepEqual(
        h.win.deepLegendsSpecialistRunes.schedule_readiness(h.state, { key: "81:adc" }, 222),
        { ready: true, paused: true, has_players: true },
        "反向别名 pending 解除后应读取 81:bottom 的 paused=true 与 has_players=true"
      );
    } finally {
      h.cleanup();
    }
  }

  // 4) 缺 resolved_key 标记的兼容优先级与不同 enemy 隔离
  const dom = new JSDOM("<!doctype html><html><body></body></html>");
  try {
    const mod = load_specialist_module(dom.window);

    // 4a) 同对位（无 resolved_key）：有效 pending / sameMatchupPending > 非空玩家 > 非空符文 > 空数组 > 纯 meta
    const st_same_enemy = {
      specialistRunes: new Map([["81:bottom", [make_row("stale-non-empty", 0, 1000, 81, "bottom")]]]),
      specialistPlayers: new Map([["81:adc", make_roster(81, 0, "ready", true)]]),
      specialistRequestMeta: new Map([
        ["81:bottom", { enemy: 222, unlockedSinglePaused: false }],
        ["81:adc", { enemy: 222, unlockedSinglePaused: false }],
      ]),
      specialistPending: new Map([["81:adc", { pending: false, sameMatchupPending: true }]]),
      specialistPlayerTabs: new Map(),
    };
    assert.deepEqual(
      mod.schedule_readiness(st_same_enemy, { key: "81:bottom" }, 222),
      { ready: false, paused: false, has_players: true },
      "缺标记同对位时，81:adc 的 sameMatchupPending 应优先于 81:bottom 旧非空 runes"
    );
    st_same_enemy.specialistPending.delete("81:adc");
    assert.deepEqual(
      mod.schedule_readiness(st_same_enemy, { key: "81:bottom" }, 222),
      { ready: false, paused: false, has_players: true },
      "pending 解除后同对位非空 players 优先于 81:bottom 旧非空 runes，且五表只读 81:adc 不跨键借用 81:bottom 的 runes"
    );
    assert.equal(mod.needs_dwell_refill(st_same_enemy, { key: "81:bottom" }), true, "pending 解除后应读取 81:adc 的 paused=true");
    st_same_enemy.specialistRunes.set("81:adc", [make_row("fresh-adc", 0, 3000, 81, "adc")]);
    assert.deepEqual(
      mod.schedule_readiness(st_same_enemy, { key: "81:bottom" }, 222),
      { ready: true, paused: true, has_players: true },
      "81:adc 写入符文后，schedule_readiness 应返回 ready=true、paused=true、has_players=true"
    );

    // 4b) 同对位：非空符文 > 空数组
    const st_empty_vs_nonempty = {
      specialistRunes: new Map([
        ["81:bottom", []],
        ["81:adc", [make_row("real-adc", 0, 2000, 81, "adc")]],
      ]),
      specialistPlayers: new Map(),
      specialistRequestMeta: new Map([
        ["81:bottom", { enemy: 222, unlockedSinglePaused: false }],
        ["81:adc", { enemy: 222, unlockedSinglePaused: true }],
      ]),
      specialistPending: new Map(),
      specialistPlayerTabs: new Map(),
    };
    assert.deepEqual(
      mod.schedule_readiness(st_empty_vs_nonempty, { key: "81:bottom" }, 222),
      { ready: true, paused: true, has_players: false },
      "同对位时非空符文应优先于空数组"
    );

    // 4c) 不同 enemy 且原键已有真实数据时，不被另一对位的 pending 抢占
    const st_diff_enemy_real = {
      specialistRunes: new Map([["81:bottom", [make_row("real-e222", 0, 3000, 81, "bottom")]]]),
      specialistPlayers: new Map([["81:adc", make_roster(81, 0, "scanning", true)]]),
      specialistRequestMeta: new Map([
        ["81:bottom", { enemy: 222, unlockedSinglePaused: false }],
        ["81:adc", { enemy: 51, unlockedSinglePaused: true }],
      ]),
      specialistPending: new Map([["81:adc", { pending: true, sameMatchupPending: false }]]),
      specialistPlayerTabs: new Map(),
    };
    assert.deepEqual(
      mod.schedule_readiness(st_diff_enemy_real, { key: "81:bottom" }, 222),
      { ready: true, paused: false, has_players: false },
      "不同 enemy(222 vs 51) 且原键已有真实数据时，不得被另一对位 pending 抢占"
    );
    assert.equal(mod.needs_dwell_refill(st_diff_enemy_real, { key: "81:bottom" }), false);
  } finally {
    dom.window.close();
  }
});

test.after(() => {
  if (process.env.R351_DWELL_EVIDENCE_OUT) {
    fs.mkdirSync(path.dirname(process.env.R351_DWELL_EVIDENCE_OUT), { recursive: true });
    fs.writeFileSync(
      process.env.R351_DWELL_EVIDENCE_OUT,
      JSON.stringify({ generated_at: new Date().toISOString(), evidence: collected_evidence }, null, 2)
    );
  }
});
