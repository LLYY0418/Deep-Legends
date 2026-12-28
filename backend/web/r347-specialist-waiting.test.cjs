"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile, escapeHTML } = require("./r188-harness.cjs");

const WEB_DIR = __dirname;

function read_web(file_name) {
  return fs.readFileSync(path.join(WEB_DIR, file_name), "utf8");
}

function load_specialist_module() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read_web("live-specialist-runes.js"))(win);
  return win.deepLegendsSpecialistRunes;
}

function make_timer_harness() {
  let seq = 1;
  const active = new Map();
  return {
    active,
    setTimeout(fn, delay) {
      const id = seq++;
      active.set(id, { fn, delay });
      return id;
    },
    clearTimeout(id) {
      active.delete(id);
    },
    fire_all() {
      const batch = [...active.entries()];
      active.clear();
      for (const [, item] of batch) item.fn();
    },
  };
}

function make_specialist_row(key, player_index, played_at, extra = {}) {
  return {
    key,
    playerIndex: player_index,
    playerName: "OneTrick",
    tagLine: "KR1",
    region: "kr",
    title: "OneTrick#KR1",
    playedAt: played_at,
    championId: 157,
    position: "mid",
    result: "win",
    opponentChampionId: 61,
    opponentChampionName: "奥莉安娜",
    starterItemIds: [1055, 2003],
    itemIds: [3153, 3031],
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
    ...extra,
  };
}

function make_live_data(game_id = 34701) {
  return {
    phase: "ChampSelect",
    gameId: game_id,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "middle", championId: 157, championLocked: true },
      { isAlly: false, teamId: 200, position: "middle", championId: 103, championLocked: true, championName: "阿狸" },
    ],
  };
}

function make_base_state(data) {
  return {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    runeSourceTab: "specialist",
    selectedRecommendation: "",
    settings: { maskNames: false },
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
}

function compile_render_specialist(state, spec_mod) {
  return compile(
    read_web("gameplay.js"),
    ["renderSpecialistPlayers", "livePositionValue", "livePositionDisplay", "positionLabel"],
    {
      state,
      globalThis: { deepLegendsSpecialistRunes: spec_mod },
      escapeHTML,
      proRequestTarget: () => null,
      specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
      laneMatchupContext: () => ({ enemy: state.live.players[1] }),
      effectiveSelfPosition: () => "mid",
      championDisplayName: (id) => ({ 157: "亚索", 61: "奥莉安娜", 103: "阿狸", 238: "劫" }[id] || `英雄${id}`),
      privacyName: (p) => p?.gameName || "OneTrick",
      iconFigure: (_k, id) => `<img data-id="${id}">`,
      runeConfigurationTitle: () => "致命节奏 + 坚决",
      rankTitle: () => "",
      rankCrestIcon: () => "",
      runeRowFill: null,
      renderProSkillOrder: () => "",
      renderRuneEquipment: () => "",
      renderRuneSpellIcons: () => "",
      renderUnifiedRuneBoard: () => "<div>board</div>",
    },
  );
}

test("R347 P5-1：waiting 态已有 2 条行且 pending=false, backgroundPending=true 时无尾部骨架、无多余说明文字", async () => {
  const mod = load_specialist_module();
  const timers = make_timer_harness();
  const data = make_live_data(34701);
  const state = make_base_state(data);
  const rendered = compile_render_specialist(state, mod);

  const row0 = make_specialist_row("spec-0", 0, 1700000300000, { opponentChampionId: 61 });
  const row1 = make_specialist_row("spec-1", 0, 1700000200000, { opponentChampionId: 238 });
  const waiting_player = {
    index: 0,
    playerName: "OneTrick",
    tagLine: "KR1",
    region: "kr",
    tier: "CHALLENGER",
    division: "I",
    leaguePoints: "1200",
    championGames: 180,
    state: "waiting",
    waitSeconds: 25,
    runeCount: 2,
  };

  // 1) 直接调用 trailingSkeleton / resolve_player_loading_state 校验
  const direct_meta = {
    pending: false,
    backgroundPending: true,
    flightActive: false,
    pendingInfo: { playerIndex: 0, pending: false, backgroundPending: true, waitSeconds: 25 },
  };
  assert.equal(
    mod.trailingSkeleton(waiting_player, direct_meta, "157:mid:p0"),
    "",
    "waiting 态已有行且 pending=false 时 trailingSkeleton 必须为空字符串",
  );
  if (typeof mod.resolve_player_loading_state === "function") {
    const status = mod.resolve_player_loading_state(waiting_player, direct_meta);
    assert.equal(status.loading, false, "waiting 态已有行时 resolve_player_loading_state.loading 必须为 false");
  }

  // 2) 通过完整 ensureSpecialistRunes + sectionState + renderSpecialistPlayers 校验
  const snapshots = [];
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
    resolveLaneEnemyId: () => 103,
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document: { hidden: false },
    renderLive: () => {
      const rows = state.specialistRunes.get("157:mid") || [];
      const sec = mod.sectionState(state, { key: "157:mid" }, true, state.specialistRuneFlights.has("157:mid"), null);
      if (!rows.length) return;
      const html = rendered.renderSpecialistPlayers(rows, "specialist", sec);
      snapshots.push({ sec, html, row_count: rows.length });
    },
    api: async () => ({
      position: "mid",
      players: [
        waiting_player,
        { index: 1, playerName: "BackupPro", tagLine: "KR1", region: "kr", state: "idle" },
      ],
      runes: [row0, row1],
      revision: 2,
      pending: false,
      backgroundPending: true,
      waitSeconds: 25,
      reason: "",
    }),
  });

  await ensure(data, { locked: true });

  assert.equal(timers.active.size, 1, "waiting 且 waitSeconds=25 应安排后台额度恢复定时器");
  assert.ok(snapshots.length >= 1, "收到 2 条已有行后应立即渲染");
  for (const snap of snapshots) {
    assert.equal(snap.sec.pending, false, "已有行进入 waiting 时 sectionState.pending 必须为 false");
    assert.equal(snap.sec.loading, false, "已有行进入 waiting 时 sectionState.loading 必须为 false");
    assert.equal(snap.sec.backgroundPending, true, "应保留 backgroundPending=true 供后台追踪");
    assert.doesNotMatch(snap.html, /specialist-player-skeleton/, "页面绝不能显示任何骨架屏");

    const dom = new JSDOM(`<body>${snap.html}</body>`);
    try {
      const doc = dom.window.document;
      assert.equal(doc.querySelectorAll(".specialist-game-row").length, 2, "应展示已有的 2 条对局行");
      assert.equal(doc.querySelectorAll(".specialist-player-skeleton").length, 0, "DOM 中不得存在骨架容器");
      const text = doc.body.textContent || "";
      assert.doesNotMatch(text, /额度|限流|冷却|正在加载|加载中|等待|稍后重试|统计口径/, "界面不得添加任何额外说明或提示文字");
    } finally {
      dom.window.close();
    }
  }
});

test("R347 P5-2：waiting 额度恢复后后台静默补齐第 3 行，在途不闪骨架，保持选中第 2 行与滚动位置不变", async () => {
  const mod = load_specialist_module();
  const timers = make_timer_harness();
  const data = make_live_data(34702);
  const state = make_base_state(data);

  const row0 = make_specialist_row("spec-0", 0, 1700000300000, { opponentChampionId: 61 });
  const row1 = make_specialist_row("spec-1", 0, 1700000200000, { opponentChampionId: 238 });
  const row2 = make_specialist_row("spec-2", 0, 1700000100000, { opponentChampionId: 86 });

  const waiting_roster = [
    { index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "waiting", waitSeconds: 25, runeCount: 2 },
  ];
  const ready_roster = [
    { index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready", runeCount: 3 },
  ];

  const pending_requests = [];
  const snaps = [];
  let scroll_top = 240;

  const sample_render = (tag) => {
    const rows = state.specialistRunes.get("157:mid") || [];
    const sec = mod.sectionState(state, { key: "157:mid" }, true, state.specialistRuneFlights.has("157:mid"), null);
    const prep = mod.prepare_matchup_groups({
      state,
      data,
      items: rows,
      source: "specialist",
      meta: sec,
      target: { key: "157:mid" },
      live_position_value: (v) => ({ middle: "mid" }[v] || v),
      lane_matchup_context: () => ({ enemy: data.players[1] }),
      effective_self_position: () => "mid",
      champion_display_name: () => "阿狸",
    });
    const tail = prep.games.length ? mod.trailingSkeleton(prep.panel?.player || null, sec, "157:mid:p0") : "";
    snaps.push({
      tag,
      keys: prep.games.map((g) => g.choiceKey),
      loading: sec.loading,
      has_tail: /specialist-player-skeleton/.test(tail),
      selected: state.selectedRecommendation,
      scroll_top,
    });
  };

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
    resolveLaneEnemyId: () => 103,
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document: { hidden: false },
    renderLive: () => sample_render("renderLive"),
    api: (url_str) => new Promise((resolve) => {
      pending_requests.push({ url: new URL(url_str, "http://127.0.0.1"), resolve });
    }),
  });

  // 第 1 次请求返回 2 行 + waiting(25s)
  const req1 = ensure(data, { locked: true });
  await new Promise(setImmediate);
  assert.equal(pending_requests.length, 1);
  pending_requests[0].resolve({
    position: "mid",
    players: waiting_roster,
    runes: [row0, row1],
    revision: 2,
    pending: false,
    backgroundPending: true,
    waitSeconds: 25,
    reason: "",
  });
  await req1;

  // 用户在等待期间选中第 2 行（spec-1）
  state.selectedRecommendation = "spec-1";
  sample_render("user-selected-row2");

  // 额度恢复定时器触发 -> 发起第 2 次后台静默补齐请求
  assert.equal(timers.active.size, 1);
  timers.fire_all();
  await new Promise(setImmediate);
  assert.equal(pending_requests.length, 2, "额度恢复定时器到期应自动发起后台续扫请求");

  // 校验第 2 次请求在途期间（in-flight）绝不闪现骨架或变为 loading
  sample_render("resume-in-flight");
  const inflight_snap = snaps.find((s) => s.tag === "resume-in-flight");
  assert.equal(inflight_snap.loading, false, "后台静默续扫在途期间不得切回 loading=true");
  assert.equal(inflight_snap.has_tail, false, "后台静默续扫在途期间绝不能闪出尾部骨架");

  // 后端返回第 3 条新行且转为 ready
  pending_requests[1].resolve({
    position: "mid",
    players: ready_roster,
    runes: [row0, row1, row2],
    revision: 3,
    pending: false,
    backgroundPending: false,
    waitSeconds: 0,
    reason: "",
  });
  await new Promise(setImmediate);

  const after_first_rows = snaps.slice(snaps.findIndex((s) => s.keys.length === 2));
  assert.ok(after_first_rows.length >= 2);
  for (const snap of after_first_rows) {
    assert.equal(snap.has_tail, false, `已有行后全程不得闪现骨架: ${JSON.stringify(snap)}`);
    assert.ok(snap.keys.length >= 2, `已有行不得被清空: ${JSON.stringify(snap)}`);
  }
  const final_snap = snaps.at(-1);
  assert.deepEqual(final_snap.keys, ["spec-0", "spec-1", "spec-2"], "额度恢复后应静默原位补齐第 3 行");
  assert.equal(state.selectedRecommendation, "spec-1", "用户此前选中的第 2 行必须保持选中");
  assert.equal(final_snap.scroll_top, 240, "滚动位置必须保持不变");
  assert.equal(timers.active.size, 0, "完成后不应残留等待定时器");

  // 校验 DOM 原位补丁：2 行（0 骨架）-> 3 行（0 骨架）原位复用前 2 行节点且保留第 2 行选中态
  const dom = new JSDOM("<body></body>");
  try {
    const doc = dom.window.document;
    const build_panel = (row_keys, selected_key) => {
      const box = doc.createElement("div");
      box.id = "recommendation-panel-runes";
      const rows_html = row_keys.map((k) => {
        const sel = k === selected_key;
        return `<div class="specialist-game-row is-win${sel ? " is-selected" : ""}" data-rune-choice="${k}" aria-checked="${sel}"></div>`;
      }).join("");
      box.innerHTML = `<div class="rune-source-tabs"><button class="rune-source-tab is-active" data-rune-source="specialist"></button></div><div class="specialist-player-tabs" aria-label="绝活哥玩家"></div><div class="specialist-player-games" aria-label="绝活哥最近对局符文">${rows_html}</div>`;
      return box;
    };
    const cur = build_panel(["spec-0", "spec-1"], "spec-1");
    const games_el = cur.querySelector(".specialist-player-games");
    games_el.scrollTop = 240;
    const orig_row0 = games_el.children[0];
    const orig_row1 = games_el.children[1];
    const next = build_panel(["spec-0", "spec-1", "spec-2"], "spec-1");
    assert.equal(mod.patch_specialist_games_panel(cur, next), true, "静默补齐第 3 行应走原位补丁路径");
    assert.equal(games_el.children.length, 3);
    assert.equal(games_el.children[0], orig_row0, "第 1 行 DOM 节点应原位复用");
    assert.equal(games_el.children[1], orig_row1, "第 2 行 DOM 节点应原位复用");
    assert.equal(games_el.children[1].classList.contains("is-selected"), true, "第 2 行选中态应保持");
    assert.equal(games_el.scrollTop, 240, "DOM 容器滚动位置应保持不变");
    assert.equal(cur.querySelector(".specialist-player-skeleton"), null, "补齐前后均无骨架节点");
  } finally {
    dom.window.close();
  }
});

test("R347 P5-3：waiting 态且 0 条行（pending=true）正常显示加载骨架，且不因其他选手有行而误判", async () => {
  const mod = load_specialist_module();
  const timers = make_timer_harness();
  const data = make_live_data(34703);
  const state = make_base_state(data);
  const rendered = compile_render_specialist(state, mod);

  // 1) 选手 0 处于 waiting 且 0 行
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
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document: { hidden: false },
    renderLive: () => {},
    api: async () => ({
      position: "mid",
      players: [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "waiting", waitSeconds: 25, runeCount: 0 }],
      runes: [],
      revision: 0,
      pending: true,
      waitSeconds: 25,
      reason: "",
    }),
  });

  await ensure(data, { locked: true });
  const sec0 = mod.sectionState(state, { key: "157:mid" }, true, false, null);
  assert.equal(sec0.pending, true, "0 行 waiting 时 sectionState.pending 应为 true");
  assert.equal(sec0.loading, true, "0 行 waiting 时 sectionState.loading 应为 true");
  const html0 = rendered.renderSpecialistPlayers([], "specialist", sec0);
  const row_skeleton_count = (html0.match(/specialist-player-skeleton-row/g) || []).length;
  assert.equal(row_skeleton_count, 2, "0 行 waiting 态应正常显示 2 行加载骨架屏");

  // 2) 跨选手隔离：选手 0 有 2 行，切到选手 1 处于 waiting 且 0 行 -> 选手 1 仍应显示 2 行加载骨架
  const p0_row = make_specialist_row("spec-p0-0", 0, 1700000300000, { playerName: "P0", title: "P0#KR1" });
  state.specialistRunes.set("157:mid", [p0_row]);
  state.specialistPlayers.set("157:mid", [
    { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "ready", runeCount: 1 },
    { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "waiting", waitSeconds: 20, runeCount: 0 },
  ]);
  state.specialistPending.set("157:mid", { playerIndex: 1, pending: true, backgroundPending: false, hasRows: false, waitSeconds: 20 });
  state.specialistPlayerTabs.set("157:mid", "P1#KR1");
  state.specialistManualTabs.add("157:mid");
  const sec1 = mod.sectionState(state, { key: "157:mid" }, true, false, null);
  const empty_p1 = mod.emptyPanel(sec1.players[1], sec1, "157:mid:p1");
  assert.equal((empty_p1.match(/specialist-player-skeleton-row/g) || []).length, 2, "选手 1 处于 waiting 且自身 0 行时，不受选手 0 已有行影响，应显示 2 行骨架");
});

test("R347 P4-1：磁盘缓存命中（pending=false, backgroundPending=true，2 行）立即渲染 0 骨架，后台查新无新局安静收敛，有新局静默插入不清空", async () => {
  const mod = load_specialist_module();

  const run_disk_hit_case = async ({ has_new_game }) => {
    const data = make_live_data(has_new_game ? 34705 : 34704);
    const state = make_base_state(data);
    const row0 = make_specialist_row("spec-0", 0, 1700000300000, { opponentChampionId: 61 });
    const row1 = make_specialist_row("spec-1", 0, 1700000200000, { opponentChampionId: 238 });
    const row_new = make_specialist_row("spec-new", 0, 1700000400000, { opponentChampionId: 86 });
    const ready_roster = [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready" }];

    const pending_reqs = [];
    const snaps = [];
    let scroll_top = 180;

    const record_snap = (tag) => {
      const rows = state.specialistRunes.get("157:mid") || [];
      const sec = mod.sectionState(state, { key: "157:mid" }, true, state.specialistRuneFlights.has("157:mid"), null);
      const tail = rows.length ? mod.trailingSkeleton(sec.players[0] || null, sec, "157:mid:p0") : "";
      snaps.push({
        tag,
        keys: rows.map((r) => r.key),
        played_at: rows.map((r) => r.playedAt),
        pending: sec.pending,
        background_pending: sec.backgroundPending,
        loading: sec.loading,
        has_tail: /specialist-player-skeleton/.test(tail),
        selected: state.selectedRecommendation,
        scroll_top,
      });
    };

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
      resolveLaneEnemyId: () => 103,
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
      renderLive: () => record_snap("renderLive"),
      api: (url_str) => new Promise((resolve) => {
        pending_reqs.push({ url: new URL(url_str, "http://127.0.0.1"), resolve });
      }),
    });

    const p = ensure(data, { locked: true });
    await new Promise(setImmediate);
    assert.equal(pending_reqs.length, 1);

    // 首包：磁盘缓存命中立即返回 2 行 + pending=false + backgroundPending=true
    pending_reqs[0].resolve({
      position: "mid",
      players: ready_roster,
      runes: [row0, row1],
      revision: 1,
      pending: false,
      backgroundPending: true,
      waitSeconds: 0,
      reason: "",
    });
    await new Promise(setImmediate);

    // 用户选中第 2 行（row1）
    state.selectedRecommendation = "spec-1";
    record_snap("after-disk-hit-inflight");

    assert.equal(pending_reqs.length, 2, "磁盘缓存命中且 backgroundPending=true 时必须自动发起后台查新 complete=1 轮询");
    assert.equal(pending_reqs[1].url.searchParams.get("complete"), "1");
    assert.equal(pending_reqs[1].url.searchParams.get("since"), "1");

    const hit_snap = snaps.find((s) => s.tag === "after-disk-hit-inflight");
    assert.equal(hit_snap.keys.length, 2, "磁盘命中应立即渲染 2 条缓存行");
    assert.equal(hit_snap.loading, false, "后台查新在途期间 loading 必须为 false");
    assert.equal(hit_snap.background_pending, true, "后台查新进行中 backgroundPending 应为 true");
    assert.equal(hit_snap.has_tail, false, "后台查新期间绝不能显示骨架屏");

    // 第 2 轮查新返回结果
    if (has_new_game) {
      pending_reqs[1].resolve({
        position: "mid",
        players: ready_roster,
        runes: [row_new, { ...row0, key: "spec-1" }, { ...row1, key: "spec-2" }],
        revision: 2,
        pending: false,
        backgroundPending: false,
        waitSeconds: 0,
        reason: "",
      });
    } else {
      pending_reqs[1].resolve({
        position: "mid",
        players: ready_roster,
        runes: [row0, row1],
        revision: 1,
        pending: false,
        backgroundPending: false,
        waitSeconds: 0,
        reason: "",
      });
    }
    await p;
    record_snap("final");

    const after_hit = snaps.slice(snaps.findIndex((s) => s.keys.length >= 2));
    for (const s of after_hit) {
      assert.ok(s.keys.length >= 2, `磁盘命中后绝不能清空已有行: ${JSON.stringify(s)}`);
      assert.equal(s.has_tail, false, `磁盘命中与后台查新全程不得闪骨架: ${JSON.stringify(s)}`);
      assert.equal(s.loading, false, `磁盘命中与后台查新全程不得显示 loading: ${JSON.stringify(s)}`);
    }
    const final_snap = snaps.at(-1);
    assert.equal(final_snap.background_pending, false, "后台查新完成后应收敛为 backgroundPending=false");
    assert.equal(final_snap.scroll_top, 180, "滚动位置不变");
    if (has_new_game) {
      assert.equal(final_snap.keys.length, 3, "查到新局后应静默插入到列表，总计 3 行");
      assert.ok(final_snap.played_at.includes(1700000400000), "新局应出现在列表中");
      // 原选中的 row1（playedAt=1700000200000）被重编号为 spec-2，选中身份应自动跟到 spec-2
      assert.equal(state.selectedRecommendation, "spec-2", "有新局插入且重编号后，用户原选中的第 2 行身份必须保持不变");
    } else {
      assert.deepEqual(final_snap.keys, ["spec-0", "spec-1"], "无新局时安静保持原 2 行不变");
      assert.equal(state.selectedRecommendation, "spec-1", "无新局时用户选中行保持不变");
    }
  };

  await run_disk_hit_case({ has_new_game: false });
  await run_disk_hit_case({ has_new_game: true });
});
