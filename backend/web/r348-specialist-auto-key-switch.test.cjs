"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { compile, escapeHTML } = require("./r188-harness.cjs");

const WEB_DIR = __dirname;

// 读取前端静态脚本源码，用于真实加载模块与编译真实 gameplay 辅助函数。
function read_web(file_name) {
  return fs.readFileSync(path.join(WEB_DIR, file_name), "utf8");
}

// 加载真实 live-specialist-runes.js 模块。
function load_specialist_module() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read_web("live-specialist-runes.js"))(win);
  return win.deepLegendsSpecialistRunes;
}

// 构造绝活哥完整对局符文行夹具。
function make_specialist_row(player_index, row_seq, played_at, extra = {}) {
  const names = ["AceOne", "AceTwo", "AceThree"];
  const player_name = names[player_index] || `Ace${player_index + 1}`;
  return {
    key: `spec-p${player_index}-${row_seq}`,
    playerIndex: player_index,
    playerName: player_name,
    tagLine: "KR1",
    region: "kr",
    title: `${player_name}#KR1`,
    playedAt: played_at,
    championId: 804,
    position: "adc",
    result: "win",
    opponentChampionId: 222,
    opponentChampionName: "金克丝",
    starterItemIds: [1055, 2003],
    itemIds: [3031, 3094],
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
    timelineSettled: true,
    ...extra,
  };
}

// 构造 3 位绝活哥名册快照。
function make_roster(states = ["idle", "idle", "idle"]) {
  const names = ["AceOne", "AceTwo", "AceThree"];
  return names.map((player_name, idx) => ({
    index: idx,
    playerName: player_name,
    tagLine: "KR1",
    region: "kr",
    tier: "CHALLENGER",
    division: "I",
    leaguePoints: String(1200 - idx * 100),
    championGames: 200 - idx * 20,
    state: states[idx] || "idle",
  }));
}

// 构造真实运行环境（使用真实 live-specialist-runes.js 与真实 gameplay.js 键计算/在途判定/渲染函数）。
function create_r348_harness({ has_lane }) {
  const spec_mod = load_specialist_module();
  const gameplay_src = read_web("gameplay.js");
  // players 中必须带 isCurrent: true 与 championLocked: false，真实还原未锁选人阶段。
  const data = {
    phase: "ChampSelect",
    gameId: has_lane ? 34801 : 34802,
    queueId: has_lane ? 420 : 3140,
    gameMode: has_lane ? "CLASSIC" : "PRACTICETOOL",
    mapId: 11,
    players: [
      {
        isCurrent: true,
        isAlly: true,
        teamId: 100,
        position: has_lane ? "bottom" : "",
        championId: 804,
        championLocked: false,
      },
    ],
  };

  let recommendation = has_lane ? { resolvedPosition: "adc" } : null;
  const state = {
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

  const make_live_rec_target = (d) => {
    const self = (d?.players || []).find((p) => p?.isCurrent) || null;
    const client_pos = has_lane ? "adc" : "";
    return {
      self,
      championId: 804,
      position: client_pos,
      clientPosition: client_pos,
      positionOverride: "",
      gameMode: d?.gameMode || "",
      mapId: Number(d?.mapId || 11),
      queueId: Number(d?.queueId || 0),
      tier: "emerald_plus",
      spellKey: "4-7",
      key: `804:${client_pos}:${d?.gameMode}:11:emerald_plus:4-7`,
    };
  };

  const funcs = compile(
    gameplay_src,
    [
      "specialistPosition",
      "specialistRequestTarget",
      "specialistRuneFlightActive",
      "specialistRuneTargetFlightActive",
      "specialistRuneFailure",
      "specialistRunesFor",
      "renderSpecialistPlayers",
      "livePositionValue",
      "livePositionDisplay",
      "positionLabel",
    ],
    {
      state,
      globalThis: { deepLegendsSpecialistRunes: spec_mod },
      escapeHTML,
      liveRecommendationTarget: make_live_rec_target,
      liveRecommendationsFor: () => recommendation,
      proRequestTarget: () => null,
      laneMatchupContext: () => ({ enemy: null }),
      effectiveSelfPosition: () => (recommendation?.resolvedPosition || (has_lane ? "adc" : "")),
      championDisplayName: (id) => ({ 804: "芸阿娜", 222: "金克丝" }[id] || `英雄${id}`),
      privacyName: (p) => p?.gameName || "",
      iconFigure: (_k, id) => `<img data-id="${id}">`,
      runeConfigurationTitle: () => "致命节奏 + 启迪",
      rankTitle: () => "",
      rankCrestIcon: () => "",
      runeRowFill: null,
      renderProSkillOrder: () => "",
      renderRuneEquipment: () => "",
      renderRuneSpellIcons: () => "",
      renderUnifiedRuneBoard: () => "<div>board</div>",
    },
  );

  const requests = [];
  const aborted_keys = [];
  const skipped = [];
  let render_count = 0;

  const ensure = spec_mod.create({
    state,
    specialistRequestTarget: funcs.specialistRequestTarget,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: (reason, target) => {
      skipped.push({ reason, key: target?.key || "" });
    },
    liveRecommendationsFor: () => recommendation,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: funcs.specialistRuneFlightActive,
    specialistRuneTargetFlightActive: funcs.specialistRuneTargetFlightActive,
    specialistRuneFailure: funcs.specialistRuneFailure,
    resolveLaneEnemyId: () => 0,
    retainRuneStarterItems: spec_mod.retainRuneStarterItems,
    ensurePerks: () => {},
    renderLive: () => {
      render_count += 1;
    },
    api: (url_str, _opts, controller_key) => new Promise((resolve, reject) => {
      const parsed = new URL(url_str, "http://127.0.0.1");
      const req = {
        url: parsed,
        player: Number(parsed.searchParams.get("player")),
        complete: parsed.searchParams.get("complete") === "1",
        since: parsed.searchParams.get("since"),
        controller_key,
        aborted: false,
        settled: false,
        resolve(payload) {
          if (this.settled) return;
          this.settled = true;
          resolve(payload);
        },
        reject(err) {
          if (this.settled) return;
          this.settled = true;
          reject(err);
        },
      };
      if (controller_key) {
        state.controllers.set(controller_key, {
          abort: () => {
            req.aborted = true;
            aborted_keys.push(controller_key);
            const err = new Error("aborted");
            err.name = "AbortError";
            req.reject(err);
          },
        });
      }
      requests.push(req);
    }),
  });

  // 模拟真实 gameplay.js 点击绝活哥选手页签路径。
  const click_player = (player_index) => {
    const target = funcs.specialistRequestTarget(state.live);
    const roster = state.specialistPlayers?.get(target.key) || make_roster();
    const entry = roster.find((p) => Number(p.index) === player_index);
    const tab_val = entry ? `${entry.playerName}#${entry.tagLine}` : `Ace${player_index + 1}#KR1`;
    state.specialistPlayerTabs.set(target.key, tab_val);
    state.specialistManualTabs.add(target.key);
    return ensure(state.live, { playerIndex: player_index, manual: true });
  };

  // 计算当前渲染态与 HTML 输出，验证真实展示效果。
  const render_current = () => {
    const target = funcs.specialistRequestTarget(state.live);
    const flight_active = funcs.specialistRuneTargetFlightActive(target, recommendation);
    const fail_info = target ? funcs.specialistRuneFailure(state.specialistRuneFailures.get(target.key)) : null;
    const sec = spec_mod.sectionState(state, target, true, flight_active, fail_info);
    const rows = funcs.specialistRunesFor(state.live);
    const html = funcs.renderSpecialistPlayers(rows, "specialist", sec);
    return { target, flight_active, sec, rows, html };
  };

  const set_recommendation = (next_rec) => {
    recommendation = next_rec;
  };

  return {
    spec_mod,
    funcs,
    data,
    state,
    ensure,
    requests,
    aborted_keys,
    skipped,
    click_player,
    render_current,
    set_recommendation,
    get_render_count: () => render_count,
  };
}

// 刷新微任务队列，确保异步状态推进到位。
async function flush_microtasks(turns = 4) {
  for (let i = 0; i < turns; i += 1) {
    await new Promise(setImmediate);
  }
}

// 构建 8 组矩阵的统一执行器：分路「有/无」×「第一位加载中/已完成」×「先点 2 再点 3 / 先点 3 再点 2」。
async function run_matrix_case({ has_lane, first_loading, click_order }) {
  const h = create_r348_harness({ has_lane });
  const player_states = ["scanning", "idle", "idle"];
  const p0_row0 = make_specialist_row(0, 0, 1700000300000);
  const p0_row1 = make_specialist_row(0, 1, 1700000200000);
  const rows_by_player = {
    0: [p0_row0, p0_row1],
    1: [
      make_specialist_row(1, 0, 1700000400000),
      make_specialist_row(1, 1, 1700000350000),
    ],
    2: [
      make_specialist_row(2, 0, 1700000500000),
      make_specialist_row(2, 1, 1700000450000),
    ],
  };

  // 第 1 步：启动第一位（索引 0）请求。
  const first_promise = h.ensure(h.data);
  await flush_microtasks();
  assert.equal(h.requests.length, 1, "初始应发出第 1 位请求");
  assert.equal(h.requests[0].player, 0, "首次请求应指向第 1 位（index=0）");

  if (!has_lane) {
    assert.equal(
      h.state.specialistRuneFlights.has("804:auto:emerald_plus"),
      true,
      "无分路首次请求应使用 auto key 在途",
    );
  } else {
    assert.equal(
      h.state.specialistRuneFlights.has("804:adc"),
      true,
      "有分路首次请求应使用明确分路 key 在途",
    );
  }

  if (first_loading) {
    // 第一位首包返回分路 adc + 3 人名册 + 1 条部分行，但仍 pending=true 进入 complete=1 轮询。
    h.requests[0].resolve({
      position: "adc",
      players: make_roster(["scanning", "idle", "idle"]),
      runes: [p0_row0],
      revision: 1,
      pending: true,
      reason: "",
    });
    // 同时推荐接口解析出分路 adc，无分路场景下 target.key 从 804:auto:emerald_plus 变为 804:adc。
    if (!has_lane) h.set_recommendation({ resolvedPosition: "adc" });
    await flush_microtasks();
    assert.equal(h.requests.length, 2, "第一位加载中应进入 complete=1 流式轮询");
    assert.equal(h.requests[1].player, 0);
    assert.equal(h.requests[1].complete, true);
    assert.equal(h.funcs.specialistRequestTarget(h.data).key, "804:adc");
  } else {
    // 第一位直接加载完成。
    player_states[0] = "ready";
    h.requests[0].resolve({
      position: "adc",
      players: make_roster([...player_states]),
      runes: rows_by_player[0],
      revision: 2,
      pending: false,
      reason: "",
    });
    if (!has_lane) h.set_recommendation({ resolvedPosition: "adc" });
    await first_promise;
    await flush_microtasks();
    assert.equal(h.state.specialistRuneFlights.size, 0, "第一位完成后不应残留活跃在途请求");
  }

  // 第 2 步：按顺序点击两位目标选手，验证每一位都真正发出请求并成功渲染显示。
  for (const target_idx of click_order) {
    const before_count = h.requests.length;
    const click_promise = h.click_player(target_idx);
    await flush_microtasks();

    const new_reqs = h.requests.slice(before_count);
    const matched_req = new_reqs.find((r) => r.player === target_idx);
    assert.ok(
      matched_req,
      `点击第 ${target_idx + 1} 位(index=${target_idx})必须立即发出对应后端请求（实际未发出，skipped=${JSON.stringify(h.skipped)}）`,
    );

    // 后端返回该选手的完整结果并标为 ready。
    player_states[target_idx] = "ready";
    matched_req.resolve({
      position: "adc",
      players: make_roster([...player_states]),
      runes: rows_by_player[target_idx],
      revision: 2,
      pending: false,
      reason: "",
    });
    await click_promise;
    await flush_microtasks();

    const view = h.render_current();
    const roster_entry = view.sec.players.find((p) => Number(p.index) === target_idx);
    assert.equal(roster_entry?.state, "ready", `第 ${target_idx + 1} 位选手状态必须收敛为 ready，不能停在 idle`);
    assert.equal(view.sec.loading, false, `第 ${target_idx + 1} 位完成后不应卡在 loading`);
    assert.match(
      view.html,
      new RegExp(`data-rune-choice="spec-p${target_idx}-0"`),
      `第 ${target_idx + 1} 位选手的对局符文行必须成功渲染显示`,
    );
    assert.doesNotMatch(
      view.html,
      /specialist-player-skeleton/,
      `第 ${target_idx + 1} 位选手完成后不得残留加载骨架`,
    );
  }

  await first_promise;
}

const MATRIX_CASES = [
  { id: 1, label: "有分路 × 第一位加载中 × 先点 2 再点 3", has_lane: true, first_loading: true, click_order: [1, 2] },
  { id: 2, label: "有分路 × 第一位加载中 × 先点 3 再点 2", has_lane: true, first_loading: true, click_order: [2, 1] },
  { id: 3, label: "有分路 × 第一位已完成 × 先点 2 再点 3", has_lane: true, first_loading: false, click_order: [1, 2] },
  { id: 4, label: "有分路 × 第一位已完成 × 先点 3 再点 2", has_lane: true, first_loading: false, click_order: [2, 1] },
  { id: 5, label: "无分路 × 第一位加载中 × 先点 2 再点 3", has_lane: false, first_loading: true, click_order: [1, 2] },
  { id: 6, label: "无分路 × 第一位加载中 × 先点 3 再点 2", has_lane: false, first_loading: true, click_order: [2, 1] },
  { id: 7, label: "无分路 × 第一位已完成 × 先点 2 再点 3", has_lane: false, first_loading: false, click_order: [1, 2] },
  { id: 8, label: "无分路 × 第一位已完成 × 先点 3 再点 2", has_lane: false, first_loading: false, click_order: [2, 1] },
];

for (const mc of MATRIX_CASES) {
  test(`R348 P1 矩阵[${mc.id}/8]：${mc.label}`, async () => {
    await run_matrix_case(mc);
  });
}

test("R348 P1 补充(a)：无分路第一位加载中已显示部分行，快速连点 2→3→1，切回第 1 位已显示行不丢并继续加载完成", async () => {
  const h = create_r348_harness({ has_lane: false });
  const p0_row0 = make_specialist_row(0, 0, 1700000300000);
  const p0_row1 = make_specialist_row(0, 1, 1700000200000);
  const p0_row2 = make_specialist_row(0, 2, 1700000100000);

  // 启动第 1 位（auto key），首包返回 1 行且仍在扫描中。
  const p0_init = h.ensure(h.data);
  await flush_microtasks();
  h.requests[0].resolve({
    position: "adc",
    players: make_roster(["scanning", "idle", "idle"]),
    runes: [p0_row0],
    revision: 1,
    pending: true,
    reason: "",
  });
  h.set_recommendation({ resolvedPosition: "adc" });
  await flush_microtasks();

  assert.equal(h.requests.length, 2, "第一位应正在进行 complete=1 轮询");
  assert.equal(h.state.specialistRunes.get("804:adc").length, 1, "第一位应已显示 1 条部分行");

  // 快速连点 2 → 3 → 1（前两步均在途即被下一次点击打断）。
  const p1_click = h.click_player(1);
  await flush_microtasks();
  assert.equal(h.requests.at(-1).player, 1, "点击第 2 位应中止第 1 位并立即发出第 2 位请求");
  assert.equal(h.requests[1].aborted, true, "第 1 位旧 auto key 请求必须被中止");

  const p2_click = h.click_player(2);
  await flush_microtasks();
  assert.equal(h.requests.at(-1).player, 2, "快速再点第 3 位应中止第 2 位并立即发出第 3 位请求");

  const p0_back_click = h.click_player(0);
  await flush_microtasks();
  const p0_resume_req = h.requests.at(-1);
  assert.equal(p0_resume_req.player, 0, "切回第 1 位必须重新发起 player=0 请求以继续加载");

  // 切回第 1 位在途期间，之前已显示的 1 行绝对不能丢失。
  const mid_view = h.render_current();
  assert.match(mid_view.html, /data-rune-choice="spec-p0-0"/, "切回第 1 位时此前已显示的行不能丢失");

  // 第 1 位继续加载完成，补齐到 3 行。
  p0_resume_req.resolve({
    position: "adc",
    players: make_roster(["ready", "idle", "idle"]),
    runes: [p0_row0, p0_row1, p0_row2],
    revision: 3,
    pending: false,
    reason: "",
  });
  await Promise.all([p0_init, p1_click, p2_click, p0_back_click]);
  await flush_microtasks();

  const final_view = h.render_current();
  assert.equal(final_view.sec.loading, false, "第 1 位加载完成后不应处于 loading");
  assert.match(final_view.html, /data-rune-choice="spec-p0-0"/);
  assert.match(final_view.html, /data-rune-choice="spec-p0-1"/);
  assert.match(final_view.html, /data-rune-choice="spec-p0-2"/);
  assert.doesNotMatch(final_view.html, /specialist-player-skeleton/);
});

test("R348 P1 补充(b)：加载中重复点击同一位（含 auto key 在途），合并去重不发出重复请求", async () => {
  const h = create_r348_harness({ has_lane: false });
  const p0_row0 = make_specialist_row(0, 0, 1700000300000);
  const p1_row0 = make_specialist_row(1, 0, 1700000400000);

  // 第 1 位在 auto key 下加载中，且推荐已解析为 804:adc。
  const p0_promise = h.ensure(h.data);
  await flush_microtasks();
  h.requests[0].resolve({
    position: "adc",
    players: make_roster(["scanning", "idle", "idle"]),
    runes: [p0_row0],
    revision: 1,
    pending: true,
    reason: "",
  });
  h.set_recommendation({ resolvedPosition: "adc" });
  await flush_microtasks();
  assert.equal(h.requests.length, 2);

  // 重复点击第 1 位：虽 target.key 已是 804:adc 而真实在途在 auto key，仍应识别为同一位并合并去重。
  await h.click_player(0);
  await flush_microtasks();
  assert.equal(h.requests.length, 2, "auto key 在途期间重复点击第 1 位不得发出重复请求");
  assert.equal(h.requests[1].aborted, false, "重复点击同一位不得中止正在进行的请求");
  assert.equal(h.skipped.at(-1)?.reason, "in-flight");

  // 切到第 2 位（在 804:adc 下在途）后再重复点击第 2 位，同样合并去重。
  const p1_promise = h.click_player(1);
  await flush_microtasks();
  assert.equal(h.requests.length, 3);
  assert.equal(h.requests[2].player, 1);

  await h.click_player(1);
  await flush_microtasks();
  assert.equal(h.requests.length, 3, "明确 key 在途期间重复点击第 2 位不得发出重复请求");
  assert.equal(h.requests[2].aborted, false);

  h.requests[2].resolve({
    position: "adc",
    players: make_roster(["idle", "ready", "idle"]),
    runes: [p1_row0],
    revision: 2,
    pending: false,
    reason: "",
  });
  await Promise.all([p0_promise, p1_promise]);
});

test("R348 P1 补充(c)：sectionState 在 auto key 在途时正确读取 flightPlayer 与 flightMeta，不把第 1 位加载态误显示到其他选手", async () => {
  const h = create_r348_harness({ has_lane: false });
  const now = Date.now();
  h.set_recommendation({ resolvedPosition: "adc" });
  const target = h.funcs.specialistRequestTarget(h.data);
  assert.equal(target.key, "804:adc");

  // 模拟第 1 位仍在 804:auto:emerald_plus 上在途，但名册已写入 804:adc。
  h.state.specialistRuneFlights.set("804:auto:emerald_plus", now);
  h.state.specialistRuneFlightPlayers = new Map([["804:auto:emerald_plus", 0]]);
  h.state.specialistFlightMeta = new Map([["804:auto:emerald_plus", { locked: "0", enemy: 0, silentBackground: false }]]);
  h.state.specialistPlayers = new Map([
    ["804:adc", make_roster(["scanning", "failed", "empty"])],
  ]);

  const flight_active = h.funcs.specialistRuneTargetFlightActive(target, { resolvedPosition: "adc" }, now);
  assert.equal(flight_active, true);

  const sec = h.spec_mod.sectionState(h.state, target, true, flight_active, null);
  assert.equal(sec.flightPlayer, 0, "auto key 在途时 sectionState 必须读出真实 flightPlayer=0");

  const st_p0 = h.spec_mod.resolve_player_loading_state(sec.players[0], sec);
  assert.equal(st_p0.flight_matches, true, "第 1 位应匹配在途加载");
  assert.equal(st_p0.loading, true);

  const st_p1_failed = h.spec_mod.resolve_player_loading_state(sec.players[1], sec);
  assert.equal(st_p1_failed.flight_matches, false, "第 1 位在途绝不能误匹配到第 2 位");
  assert.equal(st_p1_failed.failed, true, "第 2 位失败态不应被第 1 位加载态盖成加载中");
  assert.equal(st_p1_failed.loading, false);

  const st_p2_empty = h.spec_mod.resolve_player_loading_state(sec.players[2], sec);
  assert.equal(st_p2_empty.flight_matches, false, "第 1 位在途绝不能误匹配到第 3 位");
  assert.equal(st_p2_empty.loading, false, "第 3 位空态不应误显示第 1 位的加载骨架");

  // 校验 silentBackground 同样能从 auto key 的 flightMeta 正确读取。
  h.state.specialistFlightMeta.set("804:auto:emerald_plus", { locked: "0", enemy: 0, silentBackground: true });
  const sec_silent = h.spec_mod.sectionState(h.state, target, true, flight_active, null);
  assert.equal(sec_silent.loading, false, "auto key 后台静默续扫时 sectionState.loading 必须为 false");
});

test("R348 P1 补充(d)：兜底补发逻辑 — 请求结束时手动选中选手仍为 idle 且无在途请求则自动补发一次，每位每次点击最多一次绝不死循环", async () => {
  // 子场景 1：模拟第 1 位结束时，用户已手动选中第 2 位但第 2 位仍处于 idle（漏发场景），兜底自动补发一次并渲染成功。
  {
    const h = create_r348_harness({ has_lane: false });
    const p0_row0 = make_specialist_row(0, 0, 1700000300000);
    const p1_row0 = make_specialist_row(1, 0, 1700000400000);

    const first_promise = h.ensure(h.data);
    await flush_microtasks();
    assert.equal(h.requests.length, 1);

    // 推荐解析为 adc，并模拟用户手动切到第 2 位但未触发请求（仅更新手动页签状态）。
    h.set_recommendation({ resolvedPosition: "adc" });
    h.state.specialistPlayerTabs.set("804:adc", "AceTwo#KR1");
    h.state.specialistManualTabs.add("804:adc");

    // 第 1 位结束，名册中第 2 位仍为 idle。
    h.requests[0].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [p0_row0],
      revision: 2,
      pending: false,
      reason: "",
    });
    await first_promise;
    await flush_microtasks();

    assert.equal(h.requests.length, 2, "请求结束时手动选中选手仍为 idle 且无在途请求，必须自动补发 1 次");
    assert.equal(h.requests[1].player, 1, "兜底补发必须指向当前手动选中的第 2 位");

    h.requests[1].resolve({
      position: "adc",
      players: make_roster(["ready", "ready", "idle"]),
      runes: [p1_row0],
      revision: 3,
      pending: false,
      reason: "",
    });
    await flush_microtasks();

    const view = h.render_current();
    assert.equal(view.sec.loading, false);
    assert.match(view.html, /data-rune-choice="spec-p1-0"/, "兜底补发完成后第 2 位必须成功渲染显示");
  }

  // 子场景 2：补发后若后端仍返回 idle，每位每次点击最多补发一次，绝不死循环；重新手动点击后可再获得 1 次兜底机会。
  {
    const h = create_r348_harness({ has_lane: true });
    const p0_row0 = make_specialist_row(0, 0, 1700000300000);

    const first_promise = h.ensure(h.data);
    await flush_microtasks();

    h.state.specialistPlayerTabs.set("804:adc", "AceTwo#KR1");
    h.state.specialistManualTabs.add("804:adc");

    h.requests[0].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [p0_row0],
      revision: 1,
      pending: false,
      reason: "",
    });
    await first_promise;
    await flush_microtasks();
    assert.equal(h.requests.length, 2, "首次检测到手动选中选手仍为 idle 应补发 1 次");

    // 故意让补发请求返回后第 2 位依然处于 idle。
    h.requests[1].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [],
      revision: 1,
      pending: false,
      reason: "",
    });
    await flush_microtasks(8);
    assert.equal(h.requests.length, 2, "同一次点击最多补发 1 次，补发后仍 idle 绝不能死循环");

    // 用户重新手动点击第 2 位（新点击世代），若再次意外结束于 idle，最多只补发 1 次即停。
    const manual_click = h.click_player(1);
    await flush_microtasks();
    assert.equal(h.requests.length, 3, "重新手动点击应发出新的请求");
    h.requests[2].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [],
      revision: 1,
      pending: false,
      reason: "",
    });
    await manual_click;
    await flush_microtasks();
    assert.equal(h.requests.length, 4, "新一次点击结束仍 idle 最多允许补发 1 次");

    h.requests[3].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [],
      revision: 1,
      pending: false,
      reason: "",
    });
    await flush_microtasks(8);
    assert.equal(h.requests.length, 4, "新一次点击的兜底补发后仍 idle 必须立即停止，绝不循环");
  }

  // 子场景 3：未手动选择页签（specialistManualTabs 为空）时，不触发兜底补发。
  {
    const h = create_r348_harness({ has_lane: true });
    const p0_row0 = make_specialist_row(0, 0, 1700000300000);
    const first_promise = h.ensure(h.data);
    await flush_microtasks();
    h.state.specialistPlayerTabs.set("804:adc", "AceTwo#KR1");
    h.requests[0].resolve({
      position: "adc",
      players: make_roster(["ready", "idle", "idle"]),
      runes: [p0_row0],
      revision: 1,
      pending: false,
      reason: "",
    });
    await first_promise;
    await flush_microtasks(6);
    assert.equal(h.requests.length, 1, "未手动点选选手页签时不应触发兜底补发");
  }
});
