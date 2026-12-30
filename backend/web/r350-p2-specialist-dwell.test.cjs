"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const WEB_DIR = __dirname;

function load_specialist_module(win_override) {
  const win = win_override || { deepLegendsSections: { register() {} } };
  win.deepLegendsSections ||= { register() {} };
  const code = fs.readFileSync(path.join(WEB_DIR, "live-specialist-runes.js"), "utf8");
  new Function("window", code)(win);
  return win.deepLegendsSpecialistRunes;
}

function create_controllable_clock() {
  let now_ms = 0;
  let seq = 1;
  const timers = new Map();
  return {
    timers,
    now: () => now_ms,
    set_timeout(fn, delay) {
      const id = seq++;
      timers.set(id, { fn, due: now_ms + Math.max(0, Number(delay || 0)), delay: Number(delay || 0) });
      return id;
    },
    clear_timeout(id) {
      timers.delete(id);
    },
    advance(delta_ms) {
      const end_ms = now_ms + delta_ms;
      while (true) {
        let next_id = null;
        let next_due = Infinity;
        for (const [id, item] of timers.entries()) {
          if (item.due <= end_ms && item.due < next_due) {
            next_due = item.due;
            next_id = id;
          }
        }
        if (next_id === null) break;
        const item = timers.get(next_id);
        timers.delete(next_id);
        now_ms = item.due;
        item.fn();
      }
      now_ms = end_ms;
    },
  };
}

function make_row(key, player_index, played_at, champ_id = 81) {
  return {
    key,
    playerIndex: player_index,
    playerName: `Player${player_index}`,
    tagLine: "KR1",
    region: "kr",
    title: `Player${player_index}#KR1`,
    playedAt: played_at,
    championId: champ_id,
    position: "adc",
    result: "win",
    starterItemIds: [1055, 2003],
    itemIds: [3078, 3042],
    timelineSettled: true,
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
  };
}

function build_harness(initial_champ_id = 81, locked = false) {
  const dom = new JSDOM("<!doctype html><html><body></body></html>", { pretendToBeVisual: true });
  const spec_mod = load_specialist_module(dom.window);
  const clock = create_controllable_clock();
  const state = {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    runeSourceTab: "specialist",
    selectedRecommendation: "",
    live: {
      phase: "ChampSelect",
      gameId: 35002,
      players: [
        { isCurrent: true, isAlly: true, teamId: 100, position: "bottom", championId: initial_champ_id, championLocked: locked },
      ],
    },
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    controllers: new Map(),
  };

  const api_calls = [];
  let pending_refill_gate = null;

  const specialist_request_target = (data) => {
    const self_p = (data?.players || []).find((p) => p.isCurrent);
    const cid = Number(self_p?.championId || 0);
    if (!cid) return null;
    return { key: `${cid}:adc`, championId: cid, position: "adc", clientPosition: "adc", self: self_p };
  };

  const api = (url, _opts, controller_key) => {
    let aborted = false;
    let reject_fn = null;
    const ctrl = {
      abort() {
        aborted = true;
        if (reject_fn) {
          const err = new Error("Aborted");
          err.name = "RequestCancelled";
          reject_fn(err);
        }
      },
    };
    if (controller_key) state.controllers.set(controller_key, ctrl);
    api_calls.push({ url, controller_key, is_aborted: () => aborted });

    const parsed = new URL(`http://local${url}`);
    const cid = Number(parsed.searchParams.get("championId"));
    const p_idx = Number(parsed.searchParams.get("player") || 0);
    const is_locked = parsed.searchParams.get("locked") === "1";
    const is_refill = parsed.searchParams.get("refill") === "1";

    if (is_refill && pending_refill_gate) {
      return new Promise((resolve, reject) => {
        reject_fn = reject;
        pending_refill_gate.resolve = () => {
          if (aborted) return;
          resolve({
            position: "adc",
            pending: false,
            backgroundPending: false,
            waitSeconds: 0,
            revision: 3,
            players: [
              { index: 0, playerName: "Player0", tagLine: "KR1", region: "kr", state: "ready" },
              { index: 1, playerName: "Player1", tagLine: "KR1", region: "kr", state: "idle" },
            ],
            runes: [
              make_row(`spec-${p_idx}-0`, p_idx, 3000, cid),
              make_row(`spec-${p_idx}-1`, p_idx, 2000, cid),
              make_row(`spec-${p_idx}-2`, p_idx, 1000, cid),
            ],
          });
        };
      });
    }

    const full_three = is_locked || is_refill;
    const rows = full_three
      ? [
          make_row(`spec-${p_idx}-0`, p_idx, 3000, cid),
          make_row(`spec-${p_idx}-1`, p_idx, 2000, cid),
          make_row(`spec-${p_idx}-2`, p_idx, 1000, cid),
        ]
      : [make_row(`spec-${p_idx}-0`, p_idx, 3000, cid)];

    return Promise.resolve({
      position: "adc",
      pending: false,
      backgroundPending: false,
      unlockedSinglePaused: !full_three,
      waitSeconds: 0,
      revision: full_three ? 3 : 1,
      players: [
        { index: 0, playerName: "Player0", tagLine: "KR1", region: "kr", state: p_idx === 0 ? "ready" : "idle", unlockedSinglePaused: p_idx === 0 && !full_three },
        { index: 1, playerName: "Player1", tagLine: "KR1", region: "kr", state: p_idx === 1 ? "ready" : "idle", unlockedSinglePaused: p_idx === 1 && !full_three },
      ],
      runes: rows,
    });
  };

  const ensure_specialist = spec_mod.create({
    state,
    specialistRequestTarget: specialist_request_target,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => ({ resolvedPosition: "adc" }),
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: (f) => f,
    renderLive: () => {},
    api,
    retainRuneStarterItems: () => {},
    ensurePerks: () => {},
    resolveLaneEnemyId: () => 0,
    setTimeout: (fn, ms) => clock.set_timeout(fn, ms),
    clearTimeout: (id) => clock.clear_timeout(id),
    document: dom.window.document,
  });

  return {
    dom,
    spec_mod,
    clock,
    state,
    api_calls,
    ensure_specialist,
    specialist_request_target,
    set_refill_gate(gate) {
      pending_refill_gate = gate;
    },
  };
}

test("R350 P2 前端：未锁定单条无骨架停下；停留满 5 秒静默补齐 3 条；换选手/换英雄/离开页面立即清零计时并中止在途补齐", async () => {
  // 1) 未锁定首显 1 条完整行，loading=false 无尾部骨架；停留满 5000ms 静默发起 refill=1 补到 3 条。
  const h1 = build_harness(81, false);
  await h1.ensure_specialist(h1.state.live, { locked: false });
  assert.equal(h1.api_calls.length, 1);
  assert.equal(h1.state.specialistRunes.get("81:adc").length, 1);
  const sec_after_single = h1.spec_mod.sectionState(h1.state, { key: "81:adc", championId: 81, position: "adc" }, true, false, null);
  assert.equal(sec_after_single.loading, false, "单条停下后绝不出尾部骨架");

  // 4.9 秒（< 5 秒）尚未触发补齐。
  h1.clock.advance(4900);
  assert.equal(h1.api_calls.length, 1, "未满 5 秒不得触发补齐");

  // 满 5.0 秒触发静默补齐 refill=1，在途期间 sectionState.loading 仍保持 false（零骨架）。
  const gate1 = {};
  h1.set_refill_gate(gate1);
  h1.clock.advance(100);
  await Promise.resolve();
  assert.equal(h1.api_calls.length, 2);
  assert.match(h1.api_calls[1].url, /refill=1/);
  const sec_during_refill = h1.spec_mod.sectionState(
    h1.state,
    { key: "81:adc", championId: 81, position: "adc" },
    true,
    h1.state.specialistRuneFlights.has("81:adc"),
    null
  );
  assert.equal(sec_during_refill.loading, false, "静默停留补齐在途期间不得闪现加载骨架");
  gate1.resolve();
  await new Promise((r) => setImmediate(r));
  assert.equal(h1.state.specialistRunes.get("81:adc").length, 3, "停留满 5 秒静默补齐到 3 条");

  // 2) 停留 3 秒时切换选手页签：旧选手的停留计时立即清零，满 5 秒后不会给旧选手发 refill=1。
  const h2 = build_harness(81, false);
  await h2.ensure_specialist(h2.state.live, { locked: false, playerIndex: 0 });
  h2.clock.advance(3000);
  h2.state.specialistPlayerTabs.set("81:adc", "Player1#KR1");
  h2.state.specialistManualTabs.add("81:adc");
  await h2.ensure_specialist(h2.state.live, { locked: false, playerIndex: 1, manual: true });
  h2.clock.advance(2500); // 距 Player0 已过 5.5 秒，距 Player1 仅 2.5 秒
  assert.equal(
    h2.api_calls.filter((c) => c.url.includes("refill=1")).length,
    0,
    "切换选手必须清零旧选手停留计时，不得给旧选手补齐"
  );

  // 3) 补齐期间离开页面（deep-legends:before-section）或换英雄（deep-legends:champselect-lite）：立即清零计时并 abort 在途补齐请求。
  const h3 = build_harness(81, false);
  await h3.ensure_specialist(h3.state.live, { locked: false });
  const gate3 = {};
  h3.set_refill_gate(gate3);
  h3.clock.advance(5000);
  await Promise.resolve();
  assert.equal(h3.api_calls.length, 2);
  assert.equal(h3.api_calls[1].is_aborted(), false);
  h3.dom.window.dispatchEvent(new h3.dom.window.CustomEvent("deep-legends:before-section"));
  assert.equal(h3.api_calls[1].is_aborted(), true, "补齐期间离开对局页必须立即中止在途补齐请求");

  const h4 = build_harness(81, false);
  await h4.ensure_specialist(h4.state.live, { locked: false });
  assert.ok(h4.state.specialist_dwell_state, "首显单条后应挂载停留计时");
  h4.state.live.players[0].championId = 67;
  h4.dom.window.dispatchEvent(new h4.dom.window.CustomEvent("deep-legends:champselect-lite"));
  assert.equal(h4.state.specialist_dwell_state, null, "选人悬停切到新英雄时立即清零旧停留计时");
  h4.clock.advance(6000);
  assert.equal(h4.api_calls.filter((c) => c.url.includes("refill=1")).length, 0);
});
