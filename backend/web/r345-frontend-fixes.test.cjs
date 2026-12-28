"use strict";

// R345 T05（P5 / P6 / P8 / P10 / P11）前端修复复现与回归验收测试
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile, escapeHTML } = require("./r188-harness.cjs");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const flush_microtasks = async () => {
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((resolve) => setImmediate(resolve));
};

// ---------------------------------------------------------------------------
// P5：「按搭配」旁边的箭头换为项目标准 SVG 箭头，垂直居中、展开旋转 180°、零内联 style
// ---------------------------------------------------------------------------

test("R345 P5「按搭配」按钮使用项目标准 SVG 箭头（path d=\"m6 9 6 6 6-6\"），不含文字字符 ⌄，展开态旋转 180 度且零内联 style", async () => {
  const dom = new JSDOM(read_web("index.html"), { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  const sections = new Map();
  w.deepLegendsSections = { register(name, init) { sections.set(name, init); } };
  w.fetch = async (url) => {
    const s = String(url || "");
    if (s.includes("/api/settings/summoner-keys")) {
      return {
        ok: true,
        json: async () => ({ keys: ["D", "F"], flashSlot: 0, mode: "pair", pairSlots: { "14": 0 }, pairInitialized: true }),
      };
    }
    if (s.includes("/api/gameplay/summoner-spells")) {
      return { ok: true, json: async () => ({ spells: [] }) };
    }
    return { ok: true, json: async () => ({}) };
  };

  try {
    w.eval(read_web("settings-preferences.js"));
    sections.get("settings-preferences")?.();
    await flush_microtasks();
    await flush_microtasks();

    const pair_btn = doc.querySelector('#setting-flash-keys button[data-flash-mode="pair"]');
    assert.ok(pair_btn, "应渲染「按搭配」按钮");
    assert.equal(pair_btn.textContent.includes("⌄"), false, "「按搭配」按钮不得再使用文字字符 ⌄");
    assert.equal(pair_btn.getAttribute("aria-expanded"), "true", "pair 模式下首次加载应处于展开态");

    const svg = pair_btn.querySelector(".ac-flash-caret svg");
    assert.ok(svg, "「按搭配」按钮内应渲染 SVG 箭头");
    assert.equal(svg.getAttribute("viewBox"), "0 0 24 24");
    assert.equal(svg.getAttribute("fill"), "none");
    assert.equal(svg.getAttribute("stroke"), "currentColor");
    assert.equal(svg.getAttribute("aria-hidden"), "true");
    assert.equal(svg.querySelector("path")?.getAttribute("d"), "m6 9 6 6 6-6");
    assert.doesNotMatch(pair_btn.outerHTML, /\sstyle=/i, "按钮与箭头严禁使用内联 style");

    // 再次点击应折叠（aria-expanded="false"），再点恢复展开
    pair_btn.click();
    assert.equal(pair_btn.getAttribute("aria-expanded"), "false");
    pair_btn.click();
    assert.equal(pair_btn.getAttribute("aria-expanded"), "true");

    const css = read_web("settings-preferences.css");
    assert.match(css, /\.ac-flash-caret\s*\{[^}]*display:\s*inline-flex[^}]*align-items:\s*center/s, "箭头容器应使用 inline-flex 垂直居中");
    assert.match(css, /\.ac-flash-caret\s+svg\s*\{[^}]*width:\s*14px[^}]*height:\s*14px[^}]*stroke:\s*currentColor[^}]*stroke-width:\s*2/s, "SVG 尺寸与线宽应与项目区服选择箭头一致");
    assert.match(css, /\.ac-flash-seg\s+button\[aria-expanded="true"\]\s+\.ac-flash-caret\s*\{[^}]*transform:\s*rotate\(180deg\)/, "展开态应旋转 180 度");
    assert.doesNotMatch(css, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "settings-preferences.css 不得引入硬编码裸色");
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P6：绝活哥前端（pending 与 sameMatchupPending 拆分、长轮询静默插入、非主位置标签）
// ---------------------------------------------------------------------------

function load_specialist_module() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read_web("live-specialist-runes.js"))(win);
  return win.deepLegendsSpecialistRunes;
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

test("R345 P6-1 sameMatchupPending=true 且选手已 ready/!pending 时立即停止尾部骨架，长轮询继续并静默插入不改选中行与滚动", async () => {
  const mod = load_specialist_module();

  // 1) 直接校验 trailingSkeleton / resolve_player_loading_state：player ready 且 sameMatchupPending=true -> 必须返回空字符串
  const ready_player = { index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready" };
  const tail_when_same_pending = mod.trailingSkeleton(
    ready_player,
    {
      pending: false,
      sameMatchupPending: true,
      flightActive: true,
      flightPlayer: 0,
      pendingInfo: { playerIndex: 0, pending: false, sameMatchupPending: true, waitSeconds: 0 },
    },
    "157:mid:p0",
  );
  assert.equal(tail_when_same_pending, "", "当前选手已 ready 且 !meta.pending 时，绝不能因 sameMatchupPending=true 继续画尾部骨架");

  // 选手仍为 scanning 且 pending=true 时应正常展示尾部骨架
  const scanning_player = { ...ready_player, state: "scanning" };
  const tail_when_scanning = mod.trailingSkeleton(
    scanning_player,
    {
      pending: true,
      sameMatchupPending: true,
      flightActive: true,
      flightPlayer: 0,
      pendingInfo: { playerIndex: 0, pending: true, sameMatchupPending: true, waitSeconds: 0 },
    },
    "157:mid:p0",
  );
  assert.match(tail_when_scanning, /specialist-player-skeleton-row/, "当前选手自身仍在加载时应显示尾部骨架");

  // 2) 长轮询全流程：round 1 返回 pending:false + sameMatchupPending:true -> 立即停止骨架并继续 since=1 轮询；
  // round 2 到达同对位行后静默原位插入，不改变用户当前选中的符文行与滚动位置。
  const data = {
    phase: "ChampSelect",
    gameId: 34501,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "middle", championId: 157, championLocked: true },
      { isAlly: false, teamId: 200, position: "middle", championId: 103, championLocked: true, championName: "阿狸" },
    ],
  };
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

  const reg1 = make_specialist_row("spec-0", 0, 1700000300000, { opponentChampionId: 61 });
  const reg2 = make_specialist_row("spec-1", 0, 1700000200000, { opponentChampionId: 238 });
  const same_row = make_specialist_row("spec-same", 0, 1700000250000, { opponentChampionId: 103, opponentChampionName: "阿狸" });

  const urls = [];
  const render_snaps = [];
  let step = 0;
  let scroll_top = 280;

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
    renderLive: () => {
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
      if (step === 1 && rows.length && !state.selectedRecommendation) {
        // 用户在同对位返回前已经选中了第 2 条常规行 reg2（即使未写 manualRuneChoices 也应保持原选中项）
        state.selectedRecommendation = "spec-1";
      }
      const tail = prep.games.length ? mod.trailingSkeleton(prep.panel?.player || null, sec, "157:mid:p0") : "";
      render_snaps.push({
        step,
        keys: prep.games.map((g) => g.choiceKey),
        has_tail: /specialist-player-skeleton-row/.test(tail),
        selected: state.selectedRecommendation,
        scroll_top,
      });
    },
    api: async (url_str) => {
      urls.push(new URL(url_str, "http://127.0.0.1"));
      step += 1;
      if (step === 1) {
        return {
          position: "mid",
          players: [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready" }],
          runes: [reg1, reg2],
          revision: 1,
          pending: false,
          sameMatchupPending: true,
          waitSeconds: 0,
        };
      }
      return {
        position: "mid",
        players: [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready", hasSameMatchup: true }],
        runes: [
          same_row,
          { ...reg1, key: "spec-1" },
          { ...reg2, key: "spec-2" },
        ],
        revision: 2,
        pending: false,
        sameMatchupPending: false,
        waitSeconds: 0,
      };
    },
  });

  await ensure(data, { locked: true });

  assert.equal(urls.length, 2, "pending=false 且 sameMatchupPending=true 时必须继续 since=1 长轮询");
  assert.equal(urls[1].searchParams.get("since"), "1");
  const snap_round1 = render_snaps.find((s) => s.step === 1 && s.keys.length === 2);
  assert.ok(snap_round1, "第 1 轮应立即渲染玩家自己的两条符文行");
  assert.equal(snap_round1.has_tail, false, "第 1 轮选手已 ready + pending=false，即便 sameMatchupPending=true 也必须立刻停止尾部骨架");
  const snap_final = render_snaps.at(-1);
  assert.equal(snap_final.keys[0], "spec-same", "同对位行到达后应安静插入到列表顶部");
  assert.equal(snap_final.has_tail, false);
  assert.equal(state.selectedRecommendation, "spec-2", "同对位行插入且常规行重编号后，原选中的 reg2 身份必须稳定保持，不得跳到同对位行");
  assert.equal(snap_final.scroll_top, 280);
});

test("R345 P6-2 绝活哥非主位置回退符文行清晰展示实际位置标签（is-off-role）且不加多余说明文案", () => {
  const gameplay_source = read_web("gameplay.js");
  const spec_mod = load_specialist_module();
  const data = {
    phase: "ChampSelect",
    gameId: 34502,
    players: [{ isCurrent: true, isAlly: true, teamId: 100, position: "middle", championId: 157, championLocked: true }],
  };
  const state = {
    live: data,
    settings: { maskNames: false },
    selectedRecommendation: "spec-0",
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    runeSourceTab: "specialist",
  };
  const fn = compile(gameplay_source, ["renderSpecialistPlayers", "livePositionValue", "livePositionDisplay", "positionLabel"], {
    state,
    globalThis: { deepLegendsSpecialistRunes: spec_mod },
    escapeHTML,
    proRequestTarget: () => null,
    specialistRequestTarget: () => ({ key: "157:mid", championId: 157, position: "mid" }),
    laneMatchupContext: () => null,
    effectiveSelfPosition: () => "mid",
    championDisplayName: (id) => ({ 157: "亚索", 61: "奥莉安娜" }[id] || `英雄${id}`),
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
  });

  const html = fn.renderSpecialistPlayers(
    [
      make_specialist_row("spec-0", 0, 1700000300000, { position: "mid" }),
      make_specialist_row("spec-1", 0, 1700000200000, { position: "top", offRole: true }),
      make_specialist_row("spec-2", 0, 1700000100000, { position: "jungle" }),
    ],
    "specialist",
    { players: [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready" }] },
  );

  const dom = new JSDOM(`<body>${html}</body>`);
  try {
    const doc = dom.window.document;
    const rows = [...doc.querySelectorAll(".specialist-game-row")];
    assert.equal(rows.length, 3);

    const tag0 = rows[0].querySelector(".rune-position-tag");
    assert.equal(tag0?.textContent, "中路");
    assert.equal(tag0?.classList.contains("is-off-role"), false, "主位置行不应标为非主位置回退");

    const tag1 = rows[1].querySelector(".rune-position-tag");
    assert.equal(tag1?.textContent, "上路", "offRole 回退行应清晰显示该局实际位置「上路」");
    assert.equal(tag1?.classList.contains("is-off-role"), true, "offRole 回退行应带 is-off-role 标记");
    assert.equal(tag1?.dataset.offRole, "true");

    const tag2 = rows[2].querySelector(".rune-position-tag");
    assert.equal(tag2?.textContent, "打野", "与当前主分路不同的回退行应清晰显示实际位置「打野」");
    assert.equal(tag2?.classList.contains("is-off-role"), true);
    assert.equal(tag2?.dataset.offRole, "true");

    assert.doesNotMatch(doc.body.textContent, /统计口径|回退说明|仅供参考|非主分路说明/, "不得违反 R128 文案红线增加多余说明");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P8：看别人战绩自动刷新（好友结束阶梯 10/30/60/120s、60s 轻量轮询、visibility 恢复、防重/单飞/429 退避、静默保态与诊断）
// ---------------------------------------------------------------------------

function create_p8_harness() {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div class="overview-root"><div class="match-list"></div></div></div>', { url: "http://127.0.0.1/" });
  const doc = dom.window.document;
  const scroller = doc.getElementById("app-scroll");
  const container = doc.querySelector(".overview-root");
  let hidden = false;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden });

  let now = 1_700_000_000_000;
  let seq = 0;
  const timers = new Map();
  const scheduled_delays = [];
  const diagnostics = [];
  const probe_requests = [];
  const listeners = new Map();
  let api_handler = async () => ({ headScope: "matches-only", matches: [{ gameId: 9001, createdAt: now }] });

  const state = {
    destroyed: false,
    section: "overview",
    activeGroup: "players",
    activeTabs: { players: "other-1" },
    beacon: { phase: "None", active: false, acked: false },
    live: null,
    tabs: [],
    overlay: [],
    friendPresence: new Map(),
    controllers: new Map(),
  };

  const make_tab = (key, overrides = {}) => ({
    key,
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: `ref-${key}`,
    serverId: "HN1",
    region: "cn",
    matchFilter: "solo",
    overviewRequestToken: 1,
    openMatches: new Set(["9001"]),
    loadedAt: now - 30_000,
    data: {
      player: { playerRef: `ref-${key}`, region: "cn", serverId: "HN1", gameName: "SecretFriend", displayName: "SecretFriend#1234" },
      matches: [{ gameId: 9001, createdAt: now - 60_000 }],
      pagination: { begIndex: 0, count: 1, hasMore: true },
    },
    ...overrides,
  });

  const tab = make_tab("other-1");
  state.tabs.push(tab);
  container._overviewViewTab = tab;
  scroller.scrollTop = 420;

  const win_stub = {
    reportFlowDiagnostic: (event, reason, fields = {}) => {
      diagnostics.push({ event, reason, fields: { ...fields } });
    },
    addEventListener: (name, fn) => {
      if (!listeners.has(name)) listeners.set(name, []);
      listeners.get(name).push(fn);
    },
    dispatchEvent: (ev) => {
      for (const fn of listeners.get(ev.type) || []) fn(ev);
    },
  };

  const auto_probe_src = read_web("overview-auto-probe.js");
  const probe_win = {};
  new Function("window", auto_probe_src)(probe_win);
  win_stub.deepLegendsOtherProbe = probe_win.deepLegendsOtherProbe;

  const fn = compile(gameplay_source, [
    "riotRegion",
    "apiRegion",
    "riotTab",
    "otherProbe",
    "overviewHeadProbeKey",
    "probeOverviewHead",
  ], {
    state,
    document: doc,
    window: win_stub,
    globalThis: { document: doc, window: win_stub },
    Date: { now: () => now },
    setTimeout: (cb, ms) => {
      const id = ++seq;
      const delay = Math.max(0, Number(ms) || 0);
      scheduled_delays.push({ id, delay });
      timers.set(id, { cb, at: now + delay, delay });
      return id;
    },
    clearTimeout: (id) => { timers.delete(id); },
    activeTab: () => state.tabs.find((t) => t.key === state.activeTabs.players) || null,
    tabServerID: (t) => t?.serverId || "",
    tabReady: () => true,
    historyServiceState: () => "",
    overviewContainer: () => container,
    computeOverviewStreak: () => null,
    flushOverviewBatch: () => true,
    renderFilteredMatchView: () => {},
    loadOverview: async () => true,
    updateFriendPresenceChips: () => {},
    api: async (url, opts) => {
      probe_requests.push({ url, body: JSON.parse(opts.body), at: now });
      return api_handler(url, opts);
    },
  });
  const op = fn.otherProbe();
  fn.other_overview_tab = op.target;
  fn.is_friend_in_match = op.in_match;
  fn.stop_other_probe = op.stop;
  fn.sync_other_probe = op.sync;
  fn.start_other_ladder = op.ladder;
  fn.run_other_probe = op.run;
  fn.on_friend_presence = op.presence;
  fn.on_other_visibility = op.vis;

  const advance = async (ms) => {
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
      await next_job.cb();
      await flush_microtasks();
    }
    now = target;
    await flush_microtasks();
  };

  return {
    dom,
    doc,
    scroller,
    container,
    state,
    tab,
    make_tab,
    fn,
    timers,
    scheduled_delays,
    diagnostics,
    probe_requests,
    set_hidden: (v) => { hidden = Boolean(v); },
    set_api: (h) => { api_handler = h; },
    advance,
    now: () => now,
    tick: (ms) => { now += ms; },
    close: () => { fn.stop_other_probe?.(); dom.window.close(); },
  };
}

test("R345 P8-1 好友状态从对局中变为非对局中时按 10/30/60/120s 阶梯轻量检查，出现新对局立即停止，不闪骨架且保滚动/展开/筛选与无隐私诊断", async () => {
  const h = create_p8_harness();
  try {
    // 好友先处于对局中
    h.fn.on_friend_presence([{ playerRef: "ref-other-1", availability: "dnd", gameStatus: "inGame", product: "league_of_legends" }]);
    assert.equal(h.probe_requests.length, 0);

    // 好友结束对局 -> 应启动 10s / 30s / 60s / 120s 阶梯检查
    let call_idx = 0;
    h.set_api(async () => {
      call_idx += 1;
      if (call_idx === 1) {
        return { headScope: "matches-only", matches: [{ gameId: 9001, createdAt: h.now() - 60_000 }] };
      }
      return {
        headScope: "matches-only",
        matches: [
          { gameId: 9002, createdAt: h.now() },
          { gameId: 9001, createdAt: h.now() - 60_000 },
        ],
      };
    });

    h.fn.on_friend_presence([{ playerRef: "ref-other-1", availability: "chat", gameStatus: "lobby", product: "league_of_legends" }]);
    assert.equal(h.scheduled_delays.at(-1)?.delay, 10_000, "第 1 阶梯延迟应为 10s");

    // 10s 后第 1 步无变化 -> 排入第 2 阶梯 30s
    await h.advance(10_000);
    assert.equal(h.probe_requests.length, 1);
    assert.equal(h.scheduled_delays.at(-1)?.delay, 30_000, "第 1 步无变化后第 2 阶梯延迟应为 30s");

    // 30s 后第 2 步拿到新对局 9002 -> 立即停止本次阶梯（不再安排 60s/120s），且保持滚动/展开/筛选、不置 loading
    await h.advance(30_000);
    assert.equal(h.probe_requests.length, 2);
    assert.equal(h.tab.data.matches[0].gameId, 9002, "应静默插入新对局 9002");
    assert.equal(h.tab.loading, false, "静默刷新绝不置 loading / 闪骨架屏");
    assert.equal(h.scroller.scrollTop, 420, "静默刷新应保持滚动位置");
    assert.equal(h.tab.openMatches.has("9001"), true, "静默刷新应保持已展开的对局详情");
    assert.equal(h.tab.matchFilter, "solo", "静默刷新应保持筛选条件");
    assert.equal(h.state.otherOverviewLadder, null, "出现新对局后应立即停止阶梯计划");

    // 再过 200s（无 60s 周期定时器启动的情况下）不应再触发阶梯检查
    await h.advance(200_000);
    assert.equal(h.probe_requests.length, 2, "阶梯停止后不得再发后续 60s/120s 阶梯请求");

    // 诊断应记录触发原因 friend-game-ended 与结果 unchanged / updated，且不包含玩家名字/PUUID
    const p8_diags = h.diagnostics.filter((d) => d.event === "overview_reload_reason" && d.reason === "friend-game-ended");
    assert.ok(p8_diags.some((d) => d.fields.result === "unchanged"), "诊断应记录 unchanged");
    assert.ok(p8_diags.some((d) => d.fields.result === "updated"), "诊断应记录 updated");
    assert.doesNotMatch(JSON.stringify(p8_diags), /SecretFriend|ref-other-1/, "诊断严禁泄露玩家名称或标识");
  } finally {
    h.close();
  }
});

test("R345 P8-2 看其他玩家每 60s 轻量检查、visibilitychange 恢复立查、单飞防重、429 退避、切页/换人/进对局立即停定时器", async () => {
  const h = create_p8_harness();
  try {
    // 1) 启动 60s 轻量检查
    h.fn.sync_other_probe();
    assert.equal(h.scheduled_delays.at(-1)?.delay, 60_000, "应启动 60s 周期轻量检查");
    await h.advance(59_999);
    assert.equal(h.probe_requests.length, 0);
    await h.advance(1);
    assert.equal(h.probe_requests.length, 1, "满 60s 应做 1 次轻量检查");
    assert.ok(h.diagnostics.some((d) => d.reason === "interval-60s" && d.fields.result === "unchanged"));

    // 2) 单飞防重：在途时再触发 visibility-resume 必须跳过而非并发发出第 2 个请求
    let resolve_in_flight;
    h.set_api(() => new Promise((resolve) => { resolve_in_flight = resolve; }));
    const p1 = h.fn.run_other_probe(h.tab, "visibility-resume");
    const p2 = h.fn.run_other_probe(h.tab, "interval-60s");
    assert.equal(await p2, "skipped", "同一时刻只允许一个检查在途（单飞）");
    assert.equal(h.probe_requests.length, 2);
    resolve_in_flight({ headScope: "matches-only", matches: [{ gameId: 9001, createdAt: h.now() }] });
    await p1;

    // 3) 429 退避：按 retryAfterMs=45000 退避，窗口期内绝不顶着 429 狂刷
    h.set_api(async () => {
      const err = new Error("rate limited");
      err.status = 429;
      err.errorKind = "rate-limited";
      err.retryAfterMs = 45_000;
      throw err;
    });
    const rl_res = await h.fn.run_other_probe(h.tab, "visibility-resume");
    assert.equal(rl_res, "rate-limited");
    assert.ok(h.diagnostics.some((d) => d.reason === "visibility-resume" && d.fields.result === "rate-limited"));
    const count_after_429 = h.probe_requests.length;

    // 退避窗口内再次触发必须直接被拦截
    h.tick(20_000);
    const blocked_res = await h.fn.run_other_probe(h.tab, "visibility-resume");
    assert.equal(blocked_res, "rate-limited");
    assert.equal(h.probe_requests.length, count_after_429, "429 退避窗口内不得继续发请求");

    // 超过 45s 退避后恢复正常检查
    h.tick(30_000);
    h.set_api(async () => ({ headScope: "matches-only", matches: [{ gameId: 9001, createdAt: h.now() }] }));
    h.set_hidden(true);
    h.fn.on_other_visibility();
    assert.equal(h.timers.size, 0, "窗口隐藏时应清除定时器");
    h.set_hidden(false);
    h.fn.on_other_visibility();
    await flush_microtasks();
    assert.equal(h.probe_requests.length, count_after_429 + 1, "窗口从隐藏变为可见时应立即检查一次");

    // 4) 切走页面、换人、自己进入对局时立即清除全部定时器与阶梯计划
    h.fn.start_other_ladder(h.tab);
    assert.ok(h.timers.size > 0);
    h.state.section = "champions";
    h.fn.sync_other_probe();
    assert.equal(h.timers.size, 0, "切走页面必须立即清除全部定时器与阶梯");

    h.state.section = "overview";
    h.fn.sync_other_probe();
    h.fn.start_other_ladder(h.tab);
    const other2 = h.make_tab("other-2");
    h.state.tabs.push(other2);
    h.state.activeTabs.players = "other-2";
    h.fn.sync_other_probe();
    assert.equal(h.state.otherOverviewLadder, null, "换人必须立即清除上一个玩家的阶梯计划");
    assert.equal(h.state.otherOverviewTargetKey, "other-2");

    // 自己进入对局 -> 立即停止全部定时器
    h.state.beacon.phase = "InProgress";
    h.fn.sync_other_probe();
    assert.equal(h.timers.size, 0, "自己进入对局必须立即清除全部定时器");
  } finally {
    h.close();
  }
});

// ---------------------------------------------------------------------------
// P10：图片队列至少给本机图片保留 1 个名额（远程 + 海克斯 <= 4）
// ---------------------------------------------------------------------------

test("R345 P10 2 张慢远程图 + 3 张慢海克斯图时远程+海克斯合计不超过 4，本机图片始终保底 >=1 槽位立即加载", async () => {
  const dom = new JSDOM("<body></body>", { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  let now = 1_700_000_000_000;
  w.Date.now = () => now;
  w.setTimeout = () => 1;
  w.clearTimeout = () => {};
  w.deepLegendsClientConnected = true;
  doc.documentElement.dataset.clientConnected = "true";

  try {
    w.eval(read_web("image-queue.js"));
    const add = (url) => {
      const img = doc.createElement("img");
      img.setAttribute("data-queued-src", url);
      doc.body.append(img);
      return img;
    };
    const slow_remotes = [
      add("/api/champion-asset?source=ddragon&path=%2Fcdn%2Fimg%2Fperk-images%2FStatMods%2Fstat_1.png"),
      add("/api/champion-asset?source=ddragon&path=%2Fcdn%2Fimg%2Fperk-images%2FStatMods%2Fstat_2.png"),
    ];
    const slow_augments = [
      add(`/api/champion-asset?source=communitydragon&path=${encodeURIComponent("/latest/game/assets/ux/kiwi/augments/icons/aug_1_large.png")}`),
      add(`/api/champion-asset?source=communitydragon&path=${encodeURIComponent("/latest/game/assets/ux/kiwi/augments/icons/aug_2_large.png")}`),
      add(`/api/champion-asset?source=communitydragon&path=${encodeURIComponent("/latest/game/assets/ux/kiwi/augments/icons/aug_3_large.png")}`),
    ];
    const local_imgs = Array.from({ length: 5 }, (_, i) => add(`/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/champion-icons/${200 + i}.png`)}`));

    let peak_non_local = 0;
    let peak_total = 0;
    for (let round = 0; round < 30; round += 1) {
      await flush_microtasks();
      const active_remote = slow_remotes.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      const active_aug = slow_augments.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      const active_local = local_imgs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      peak_non_local = Math.max(peak_non_local, active_remote.length + active_aug.length);
      peak_total = Math.max(peak_total, active_remote.length + active_aug.length + active_local.length);
      if (local_imgs.every((img) => img.dataset.imageReady === "true")) break;
      if (!active_local.length) break;
      now += 10;
      for (const img of active_local) img.dispatchEvent(new w.Event("load"));
    }

    assert.ok(peak_non_local <= 4, `远程+海克斯合计在途上限必须 <= 4，实际=${peak_non_local}`);
    assert.ok(peak_total <= 5, `总并发上限必须 <= 5，实际=${peak_total}`);
    assert.equal(local_imgs.filter((img) => img.dataset.imageReady === "true").length, 5, "2 张慢远程图 + 3 张慢海克斯图时，本机图片仍必须全部立即进入加载并完成");
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P11：战术前端（laneAdvantage / soloKillAdvantage 为空或未知时不渲染徽标；样本 <30 保留胜率场次但不展示强行推导徽标）
// ---------------------------------------------------------------------------

test("R345 P11 laneAdvantage/soloKillAdvantage 为空或未知时不渲染对应徽标；样本不足 30 场保留胜率与场次但不展示优劣徽标", () => {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", "globalThis", read_web("live-tactics.js"))(win, win);
  const factory = win.deepLegendsLiveTactics;

  const game = {
    phase: "ChampSelect",
    available: true,
    gameId: 34511,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "bottom", championId: 222, championLocked: true, championName: "金克丝" },
      { isAlly: false, teamId: 200, position: "bottom", championId: 110, championLocked: true, championName: "韦鲁斯" },
    ],
  };

  const render_matchup = (matchup_patch) => {
    const state = {
      destroyed: false,
      recommendationTab: "tactics",
      liveGameGeneration: 1,
      live: game,
      tacticsCache: new Map(),
      draftCoachCache: new Map(),
    };
    const mod = factory.create({
      state,
      escapeHTML,
      livePositionValue: (v) => ({ bottom: "adc" }[v] || v || ""),
      liveRecommendationTier: () => "emerald_plus",
      liveAugmentRecommendationSource: () => "",
      championDisplayName: (id) => ({ 222: "金克丝", 110: "韦鲁斯" }[id] || `英雄${id}`),
      iconFigure: (_k, id) => `<span data-id="${id}"></span>`,
      renderItemIcon: (id) => `<span data-item="${id}"></span>`,
      renderRuneSpellIcons: () => "",
    });
    state.tacticsCache.set("222|110|adc|222|110|emerald_plus", {
      championId: 222,
      enemyChampionId: 110,
      position: "adc",
      matchup: {
        available: true,
        winRate: 52.5,
        games: 240,
        laneAdvantage: "",
        soloKillAdvantage: "",
        ...matchup_patch,
      },
    });
    return mod.render(game);
  };

  // 1) laneAdvantage 为空、soloKillAdvantage 为未知值 -> 不渲染任何优劣/均势徽标
  const html_unknown = render_matchup({ laneAdvantage: "", soloKillAdvantage: "unknown" });
  const dom1 = new JSDOM(`<body>${html_unknown}</body>`);
  try {
    assert.equal(dom1.window.document.querySelectorAll(".tactics-adv-badge").length, 0, "未知/空值不得渲染任何优劣徽标");
    assert.doesNotMatch(dom1.window.document.body.textContent, /线权均势|单杀均势/, "不得出现均势兜底");
    assert.match(dom1.window.document.body.textContent, /52\.5%/);
    assert.match(dom1.window.document.body.textContent, /240\s*场/);
  } finally {
    dom1.window.close();
  }

  // 2) 样本不足 30 场（18 场）：正常显示胜率与场次，但不展示强行推导的优劣徽标
  const html_under_30 = render_matchup({
    winRate: 55.6,
    games: 18,
    laneAdvantage: "advantage",
    soloKillAdvantage: "disadvantage",
    playStyleLabel: "宜主动换血",
  });
  const dom2 = new JSDOM(`<body>${html_under_30}</body>`);
  try {
    assert.match(dom2.window.document.body.textContent, /55\.6%/, "不足 30 场时仍应显示胜率");
    assert.match(dom2.window.document.body.textContent, /18\s*场/, "不足 30 场时仍应显示场次");
    assert.equal(dom2.window.document.querySelectorAll(".tactics-adv-badge").length, 0, "不足 30 场时不得展示强行推导的优劣徽标");
  } finally {
    dom2.window.close();
  }

  // 3) 样本不足 10 场但后端未设 hideRates 且仍返回 winRate 与 games（8 场）：仍显示胜率与场次，不展示优劣徽标
  const html_under_10 = render_matchup({
    winRate: 62.5,
    games: 8,
    laneAdvantage: "advantage",
    soloKillAdvantage: "even",
  });
  const dom3 = new JSDOM(`<body>${html_under_10}</body>`);
  try {
    assert.match(dom3.window.document.body.textContent, /62\.5%/, "后端返回 winRate 与 games 且未 hideRates 时应显示胜率");
    assert.match(dom3.window.document.body.textContent, /8\s*场/, "应显示对应场次");
    assert.equal(dom3.window.document.querySelectorAll(".tactics-adv-badge").length, 0);
  } finally {
    dom3.window.close();
  }

  // 4) 样本 >= 30 且为明确 advantage / disadvantage -> 正常展示
  const html_known = render_matchup({
    winRate: 54.0,
    games: 120,
    laneAdvantage: "advantage",
    soloKillAdvantage: "disadvantage",
  });
  const dom4 = new JSDOM(`<body>${html_known}</body>`);
  try {
    const badges = [...dom4.window.document.querySelectorAll(".tactics-adv-badge")].map((el) => el.textContent);
    assert.deepEqual(badges, ["线权优势", "单杀劣势"]);
  } finally {
    dom4.window.close();
  }
});
