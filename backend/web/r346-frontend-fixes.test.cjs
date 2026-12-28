"use strict";

// R346 T04（P2 / P3 / P4 前端 / P7 / P8）前端修复复现与回归验收测试
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile, escapeHTML } = require("./r188-harness.cjs");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const flush_microtasks = async () => {
  for (let i = 0; i < 6; i += 1) await Promise.resolve();
  await new Promise((resolve) => setImmediate(resolve));
};

// ---------------------------------------------------------------------------
// P2：战术时长胜率柱状图与下方数据对齐（1-5 段、共用 N 等分列、正圆点、不拉伸线宽、0 内联 style）
// ---------------------------------------------------------------------------

test("R346 P2 战术时长胜率柱状图与下方标签共用 N 等分列，支持 1-5 段，正圆不拉伸且零内联 style", () => {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", "globalThis", read_web("live-tactics.js"))(win, win);
  const factory = win.deepLegendsLiveTactics;
  const tactics_css = read_web("live-tactics.css");

  const game = {
    phase: "ChampSelect",
    available: true,
    gameId: 34602,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "bottom", championId: 222, championLocked: true, championName: "金克丝" },
      { isAlly: false, teamId: 200, position: "bottom", championId: 110, championLocked: true, championName: "韦鲁斯" },
    ],
  };

  const sample_lengths = [
    { label: "0-20分", minutes: 20, winRate: 46.8 },
    { label: "20-25分", minutes: 25, winRate: 49.5 },
    { label: "25-30分", minutes: 30, winRate: 53.2 },
    { label: "30-35分", minutes: 35, winRate: 56.1 },
    { label: "35分+", minutes: 40, winRate: 58.4 },
  ];

  // CSS 必须定义 1-5 等分列网格且零裸 hex
  assert.doesNotMatch(tactics_css, /#[0-9A-Fa-f]{3,8}\b/, "live-tactics.css 不得含硬编码裸 hex");
  for (let n = 1; n <= 5; n += 1) {
    assert.match(
      tactics_css,
      new RegExp(`\\.is-cols-${n}[^{]*\\{[^}]*grid-template-columns:\\s*repeat\\(${n},\\s*minmax\\(0,\\s*1fr\\)\\)`),
      `live-tactics.css 必须提供 ${n} 等分列网格规则`,
    );
  }

  for (let count = 1; count <= 5; count += 1) {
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
        winRate: 52.4,
        games: 420,
        gameLengths: sample_lengths.slice(0, count),
      },
    });

    const html = mod.render(game);
    assert.doesNotMatch(html, /\sstyle\s*=/i, `${count} 段柱图 HTML 严禁包含任何内联 style=`);

    const dom = new JSDOM(`<body>${html}</body>`);
    try {
      const doc = dom.window.document;
      const cols = doc.querySelector(`.tactics-length-cols.is-cols-${count}`);
      const labels = doc.querySelector(`.tactics-length-labels.is-cols-${count}`);
      assert.ok(cols, `${count} 段柱图容器必须带有 .tactics-length-cols.is-cols-${count}`);
      assert.ok(labels, `${count} 段标签容器必须带有 .tactics-length-labels.is-cols-${count}`);
      assert.equal(cols.querySelectorAll(".tactics-length-col").length, count);
      assert.equal(cols.querySelectorAll(".tactics-length-bar").length, count);
      assert.equal(cols.querySelectorAll(".tactics-length-dot").length, count);
      assert.equal(labels.querySelectorAll(".tactics-length-cell").length, count);

      // 每个圆点位于 1:1 比例的列内 SVG，避免被横向拉伸变形
      for (const dot of cols.querySelectorAll(".tactics-length-dot")) {
        const dot_svg = dot.closest("svg");
        assert.ok(dot_svg && dot_svg.getAttribute("preserveAspectRatio") !== "none", "圆点不得位于非等比拉伸 SVG 中");
      }

      const line_svg = doc.querySelector(".tactics-length-line-svg");
      const polyline = doc.querySelector(".tactics-length-line");
      if (count >= 2) {
        assert.ok(line_svg, `${count} 段应渲染折线层 SVG`);
        assert.equal(line_svg.getAttribute("preserveAspectRatio"), "none");
        assert.equal(polyline?.getAttribute("vector-effect"), "non-scaling-stroke");
        const pts = String(polyline?.getAttribute("points") || "").trim().split(/\s+/).map((pt) => Number(pt.split(",")[0]));
        assert.equal(pts.length, count);
        for (let i = 0; i < count; i += 1) {
          const expected_x = ((i + 0.5) / count) * 100;
          assert.ok(Math.abs(pts[i] - expected_x) < 0.05, `${count} 段第 ${i} 点 x=${pts[i]} 应精确对齐列中心 ${expected_x}`);
        }
      } else {
        assert.equal(polyline, null, "1 段数据时不渲染折线");
      }
    } finally {
      dom.window.close();
    }
  }
});

// ---------------------------------------------------------------------------
// P3：「按搭配」按钮不受 min-width: 96px 限制，左右可见间隙相等约 10-12px，固定按钮不变
// ---------------------------------------------------------------------------

test("R346 P3「按搭配」按钮覆盖 min-width:auto 并收紧右侧可见间隙与左侧相等，固定按钮样式不变", () => {
  const css = read_web("settings-preferences.css");
  assert.doesNotMatch(css, /#(?:[0-9a-f]{3}|[0-9a-f]{6})\b/i, "settings-preferences.css 不得含硬编码裸色");
  // 左右两固定按钮保持 min-width: 96px
  assert.match(css, /\.ac-setting-flash\s+\.ac-flash-seg\s+button\s*\{[^}]*min-width:\s*96px/, "固定按钮仍保留 min-width: 96px");

  // 针对按搭配按钮单独覆盖 min-width: auto 并按 14px SVG 箭头右侧约 2.9px 内嵌空白微调 padding
  const pair_rule = css.match(/\.ac-setting-flash\s+\.ac-flash-seg\s+button\[data-flash-mode="pair"\]\s*\{([^}]+)\}/);
  assert.ok(pair_rule, "必须存在 .ac-setting-flash .ac-flash-seg button[data-flash-mode=\"pair\"] 专用样式规则");
  const decl = pair_rule[1];
  assert.match(decl, /min-width:\s*auto/, "「按搭配」按钮必须覆盖 min-width: auto");

  // 解析 padding-inline 或四值 padding，核验文字左边缘到左边界与箭头可见右边缘（padding-right + 2.917px）到右边界均在 10-12px 且相差 <= 1px
  const pad_inline = decl.match(/padding-inline:\s*(\d+(?:\.\d+)?)px\s+(\d+(?:\.\d+)?)px/);
  const pad_4 = decl.match(/padding:\s*(\d+(?:\.\d+)?)px\s+(\d+(?:\.\d+)?)px\s+(\d+(?:\.\d+)?)px\s+(\d+(?:\.\d+)?)px/);
  assert.ok(pad_inline || pad_4, "应显式配置左右 padding 精确平衡左右可见间隙");
  const pad_left = pad_inline ? Number(pad_inline[1]) : Number(pad_4[4]);
  const pad_right = pad_inline ? Number(pad_inline[2]) : Number(pad_4[2]);
  const svg_right_inset = (5 / 24) * 14; // viewBox=24, stroke x=6..18, stroke-width=2 round -> ink right=19, inset=5/24*14≈2.917px
  const visible_left = pad_left;
  const visible_right = pad_right + svg_right_inset;
  assert.ok(visible_left >= 10 && visible_left <= 12, `左侧可见间隙=${visible_left}px 应在 10-12px`);
  assert.ok(visible_right >= 10 && visible_right <= 12, `右侧可见间隙=${visible_right.toFixed(2)}px 应在 10-12px`);
  assert.ok(Math.abs(visible_left - visible_right) <= 1, `左右可见间隙差=${Math.abs(visible_left - visible_right).toFixed(2)}px 必须 <= 1px`);
});

// ---------------------------------------------------------------------------
// P4：绝活哥前端配合（同位对局后台到达插到异位前面静默保选不闪骨架；耗尽无结果选手隐藏空页签）
// ---------------------------------------------------------------------------

function load_specialist_module() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", "globalThis", read_web("live-specialist-runes.js"))(win, win);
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

test("R346 P4-1 异位对局先出后，后台同位对局到达插到异位前面，静默原位更新且不改当前选中行与滚动、不出骨架", async () => {
  const mod = load_specialist_module();
  const data = {
    phase: "ChampSelect",
    gameId: 34604,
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

  const off_role_row = make_specialist_row("spec-0", 0, 1700000300000, { position: "top", offRole: true, opponentChampionId: 86 });
  const same_pos_row = make_specialist_row("spec-0", 0, 1700000200000, { position: "mid", offRole: false, opponentChampionId: 61 });
  const off_role_renumbered = { ...off_role_row, key: "spec-1" };

  const urls = [];
  const snaps = [];
  let step = 0;
  let scroll_top = 196;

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
        // 用户在同位置未到达前已选中异位对局
        state.selectedRecommendation = "spec-0";
      }
      const tail = prep.games.length ? mod.trailingSkeleton(prep.panel?.player || null, sec, "157:mid:p0") : "";
      snaps.push({
        step,
        positions: prep.games.map((g) => g.config.position),
        off_roles: prep.games.map((g) => Boolean(g.config.offRole)),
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
          runes: [off_role_row],
          revision: 1,
          pending: false,
          samePositionPending: true,
          waitSeconds: 0,
        };
      }
      return {
        position: "mid",
        players: [{ index: 0, playerName: "OneTrick", tagLine: "KR1", region: "kr", state: "ready" }],
        runes: [same_pos_row, off_role_renumbered],
        revision: 2,
        pending: false,
        samePositionPending: false,
        waitSeconds: 0,
      };
    },
  });

  await ensure(data, { locked: true });

  assert.equal(urls.length, 2, "异位先出且 samePositionPending=true 时必须继续静默 since=1 轮询");
  assert.equal(urls[1].searchParams.get("since"), "1");
  const s1 = snaps.find((s) => s.step === 1 && s.keys.length === 1);
  assert.ok(s1, "首轮应立即展示异位对局");
  assert.equal(s1.has_tail, false, "选手已就绪时绝不画出尾部骨架");

  const final_snap = snaps.at(-1);
  assert.deepEqual(final_snap.positions, ["mid", "top"], "后台到达的同位置对局必须插入到异位对局前面");
  assert.deepEqual(final_snap.off_roles, [false, true]);
  assert.equal(final_snap.has_tail, false, "同位插入完成后绝不重新画骨架");
  assert.equal(state.selectedRecommendation, "spec-1", "用户此前选中的异位对局被重编号为 spec-1 后，选中项身份必须保持在原异位行");
  assert.equal(final_snap.scroll_top, 196);
});

test("R346 P4-2 耗尽上限无合格对局（state=empty 且无行）的选手不显示空页签；全部为空时保留兜底不崩", () => {
  const mod = load_specialist_module();
  const data = {
    phase: "ChampSelect",
    gameId: 34605,
    players: [{ isCurrent: true, isAlly: true, teamId: 100, position: "middle", championId: 157, championLocked: true }],
  };
  const make_state = () => ({
    selectedRecommendation: "",
    specialistPlayerTabs: new Map(),
    specialistManualTabs: new Set(),
    manualRuneChoices: new Map(),
    runeSourceTab: "specialist",
  });

  // 1) P0 耗尽 empty 无行，P1 ready 有行，P2 idle -> limited 中绝不出现 P0 空页签
  const state1 = make_state();
  const prep1 = mod.prepare_matchup_groups({
    state: state1,
    data,
    items: [make_specialist_row("p1-0", 1, 1700000100000, { playerName: "ActiveOne", title: "ActiveOne#KR1" })],
    source: "specialist",
    meta: {
      players: [
        { index: 0, playerName: "EmptyOne", tagLine: "KR1", region: "kr", state: "empty" },
        { index: 1, playerName: "ActiveOne", tagLine: "KR1", region: "kr", state: "ready" },
        { index: 2, playerName: "IdleTwo", tagLine: "KR1", region: "kr", state: "idle" },
      ],
    },
    target: { key: "157:mid" },
    live_position_value: (v) => ({ middle: "mid" }[v] || v),
    lane_matchup_context: () => null,
    effective_self_position: () => "mid",
    champion_display_name: () => "",
  });
  assert.deepEqual(prep1.limited.map((g) => g.key), ["ActiveOne#KR1", "IdleTwo#KR1"], "state=empty 且无行的选手不得显示空页签");
  assert.equal(prep1.active_key, "ActiveOne#KR1");

  // 2) 全部候选都 empty -> 不崩，保留兜底列表用于空态渲染
  const state2 = make_state();
  const prep2 = mod.prepare_matchup_groups({
    state: state2,
    data,
    items: [],
    source: "specialist",
    meta: {
      players: [
        { index: 0, playerName: "Empty0", tagLine: "KR1", region: "kr", state: "empty" },
        { index: 1, playerName: "Empty1", tagLine: "KR1", region: "kr", state: "empty" },
      ],
    },
    target: { key: "157:mid" },
    live_position_value: (v) => ({ middle: "mid" }[v] || v),
    lane_matchup_context: () => null,
    effective_self_position: () => "mid",
    champion_display_name: () => "",
  });
  assert.equal(prep2.limited.length, 2, "全部候选都为空时应保留用于展示空态");
});

// ---------------------------------------------------------------------------
// P7：选人时 400 修复（draft-coach 严禁发空/非法分路，tactics 严禁发 other）+ local_request_client 脱敏路径
// ---------------------------------------------------------------------------

test("R346 P7-1 训练模式未锁定无分路时不发 draft-coach 400，非法分路 other 不发给 tactics 并正确回退或省略", async () => {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", "globalThis", read_web("live-tactics.js"))(win, win);
  const factory = win.deepLegendsLiveTactics;

  const calls = [];
  const state = {
    destroyed: false,
    recommendationTab: "tactics",
    liveGameGeneration: 1,
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };
  const tactics = factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => String(v || "").trim().toLowerCase(),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => `英雄${id}`,
    iconFigure: () => "<span></span>",
    renderLive: () => {},
    api: async (url_str) => {
      calls.push(new URL(url_str, "http://127.0.0.1"));
      return { ok: true };
    },
  });

  // 1) 训练模式未锁定，self.position 为空，敌方已锁定人机 -> 不得发 /api/gameplay/draft-coach?position=
  const training_unlocked = {
    phase: "ChampSelect",
    available: true,
    gameId: 34607,
    queueId: 0,
    gameMode: "PRACTICETOOL",
    mapId: 11,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "", championId: 0, championPickIntent: 157, championLocked: false, primaryPosition: "mid" },
      { isAlly: false, teamId: 200, position: "", championId: 103, championLocked: true, primaryPosition: "mid" },
    ],
  };
  assert.equal(tactics.draftCoachSignature(training_unlocked), "", "无有效五分路时不得生成 draft-coach 签名");
  await tactics.ensureDraftCoach(training_unlocked);
  assert.equal(calls.length, 0, "训练模式未锁定无有效分路时严禁发出 /api/gameplay/draft-coach 请求");

  // 2) self.position 为非法值 "other" 且未锁定 -> draft-coach 仍不得发出
  const invalid_pos = {
    ...training_unlocked,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "other", championId: 0, championPickIntent: 157, championLocked: false, primaryPosition: "other" },
      { isAlly: false, teamId: 200, position: "mid", championId: 103, championLocked: true },
    ],
  };
  await tactics.ensureDraftCoach(invalid_pos);
  assert.equal(calls.length, 0, "分路为 other 且无有效回退时严禁发出 draft-coach");

  // 3) 锁定英雄且主分路有效 ("mid") -> draft-coach 传入有效 position=mid
  const training_locked = {
    ...training_unlocked,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "", championId: 157, championLocked: true, primaryPosition: "mid" },
      { isAlly: false, teamId: 200, position: "mid", championId: 103, championLocked: true },
    ],
  };
  await tactics.ensureDraftCoach(training_locked);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].pathname, "/api/gameplay/draft-coach");
  assert.equal(calls[0].searchParams.get("position"), "mid");

  // 4) build_tactics_params / ensureTactics：当 self.position="other" 且 primaryPosition 也无效时，绝不传 position=other，应省略 position 参数
  const tactics_with_other = {
    ...training_unlocked,
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, position: "other", championId: 157, championLocked: true, primaryPosition: "other" },
      { isAlly: false, teamId: 200, position: "mid", championId: 103, championLocked: true },
    ],
  };
  const tactics_lane = factory.create({
    state: { ...state, tacticsCache: new Map(), tacticsFlights: new Map(), tacticsFailures: new Map() },
    escapeHTML,
    livePositionValue: (v) => String(v || "").trim().toLowerCase(),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    laneMatchupContext: () => ({ enemy: tactics_with_other.players[1] }),
    championDisplayName: (id) => `英雄${id}`,
    iconFigure: () => "<span></span>",
    renderLive: () => {},
    api: async (url_str) => {
      calls.push(new URL(url_str, "http://127.0.0.1"));
      return { ok: true };
    },
  });
  await tactics_lane.ensureTactics(tactics_with_other);
  const tactics_call = calls.find((u) => u.pathname === "/api/gameplay/tactics");
  assert.ok(tactics_call, "应允许在无有效分路时省略 position 发出 /api/gameplay/tactics");
  assert.equal(tactics_call.searchParams.has("position"), false, "无有效五分路时必须省略 position 参数，绝不传 position=other 或空串");
});

test("R346 P7-2 runtime.js local_request_client failed 补充脱敏静态路径 path，严禁泄露查询串或玩家名", async () => {
  const dom = new JSDOM("<!doctype html><body></body>", { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const posted = [];
  w.fetch = async (url, init) => {
    if (String(url).includes("/api/diagnostics/client")) {
      posted.push(JSON.parse(init.body));
      return { ok: true, status: 204, headers: { get: () => null } };
    }
    return { ok: true, status: 200, headers: { get: () => "2" }, text: async () => "{}" };
  };
  try {
    w.eval(read_web("runtime.js"));
    const perf = w.deepLegendsPerformance;
    assert.ok(perf?.measuredFetch);

    // 1) 400 失败：静态路径 /api/gameplay/draft-coach 应完整保留，查询串与敏感参数彻底剥离
    const native_400 = async () => ({ ok: false, status: 400, headers: { get: () => "19" } });
    await perf.measuredFetch(
      native_400,
      w.reportFlowDiagnostic,
      "http://127.0.0.1/api/gameplay/draft-coach?position=&playerName=SecretPlayer%231234&token=topsecret",
    );
    await flush_microtasks();
    const fail1 = posted.find((p) => p.event === "local_request_client" && p.reason === "failed" && p.httpStatus === 400);
    assert.ok(fail1, "应上报 local_request_client failed 事件");
    assert.equal(fail1.path, "/api/gameplay/draft-coach", "failed 诊断应附带脱敏静态路径");
    assert.doesNotMatch(JSON.stringify(fail1), /SecretPlayer|topsecret|position=/, "诊断严禁包含查询串或玩家名");

    // 2) 含动态数字 ID 或玩家名段落的路径必须脱敏归类
    const native_404 = async () => ({ ok: false, status: 404, headers: { get: () => "10" } });
    await perf.measuredFetch(
      native_404,
      w.reportFlowDiagnostic,
      "http://127.0.0.1/api/gameplay/players/SecretPlayer%23KR1/987654321?foo=bar",
    );
    await flush_microtasks();
    const fail2 = posted.find((p) => p.event === "local_request_client" && p.reason === "failed" && p.httpStatus === 404);
    assert.ok(fail2);
    assert.equal(fail2.path, "/api/gameplay/players/:id", "含动态段落/玩家名时必须脱敏归类截断");
    assert.doesNotMatch(JSON.stringify(fail2), /SecretPlayer|987654321|foo=bar/);
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P8：好友战绩自动刷新全链路修复（统一请求区服、真实入口、全 8 入口、引用失效重试、失败续跑与 2x4xx 静默兜底）
// ---------------------------------------------------------------------------

function create_full_p8_env({ strict_cn_reject = true } = {}) {
  const dom = new JSDOM(read_web("index.html"), { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  let now = 1_700_000_000_000;
  let timer_seq = 0;
  const timers = new Map();
  let hidden = false;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden });
  doc.hasFocus = () => !hidden;
  w.requestAnimationFrame = (cb) => { cb(now); return 1; };
  w.cancelAnimationFrame = () => {};
  w.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
  w.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  w.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
  w.Element.prototype.scrollIntoView = () => {};
  w.Date = class extends Date {
    constructor(...args) { super(...(args.length ? args : [now])); }
    static now() { return now; }
  };
  w.setTimeout = (cb, ms) => {
    const id = ++timer_seq;
    timers.set(id, { cb, at: now + Math.max(0, Number(ms) || 0), delay: Math.max(0, Number(ms) || 0) });
    return id;
  };
  w.clearTimeout = (id) => { timers.delete(id); };
  w.setInterval = () => 999999;
  w.clearInterval = () => {};

  const requests = [];
  const diagnostics = [];
  const VALID_RIOT = new Set(["kr", "jp1", "na1", "euw1", "eun1", "oc1", "tw2", "sg2", "vn2", "la1", "la2", "br1", "tr1", "ru", "me1"]);

  let friends_data = {
    groups: [{ id: 1, name: "好友", priority: 1 }],
    friends: [
      {
        playerRef: "cn-friend-hn10",
        gameName: "CrossFriend",
        tagLine: "1001",
        availability: "dnd",
        gameStatus: "inGame",
        product: "league_of_legends",
        groupId: 1,
        groupName: "好友",
      },
    ],
  };

  let head_handler = (body) => ({
    headScope: "matches-only",
    matches: [
      { gameId: 9002, createdAt: now, duration: 1800, queueId: 420, win: true, championId: 157, participants: [{ participantId: 1, playerRef: body.playerRef || "cn-friend-hn10", championId: 157, win: true, teamId: 100 }] },
      { gameId: 9001, createdAt: now - 60_000, duration: 1700, queueId: 420, win: true, championId: 157, participants: [{ participantId: 1, playerRef: body.playerRef || "cn-friend-hn10", championId: 157, win: true, teamId: 100 }] },
    ],
  });

  const make_overview_payload = (body) => {
    const inferred_riot = body.playerRef === "p-ladder" ? "kr" : "";
    const reg = String(body.region || inferred_riot || "").toLowerCase();
    const is_riot = VALID_RIOT.has(reg);
    const player_ref = body.playerRef || (is_riot ? `ref-${reg}-${body.gameName || "p"}` : `ref-cn-${body.gameName || "p"}`);
    const srv = is_riot ? "" : (body.serverId || (player_ref === "cn-friend-hn10" ? "HN10" : "HN1"));
    return {
      player: {
        playerRef: player_ref,
        gameName: body.gameName || "CrossFriend",
        tagLine: body.tagLine || "1001",
        displayName: `${body.gameName || "CrossFriend"}#${body.tagLine || "1001"}`,
        region: is_riot ? reg : "cn",
        serverId: srv,
        serverName: srv === "HN10" ? "黑色玫瑰" : "艾欧尼亚",
        profileIconId: 1,
      },
      matches: [
        {
          gameId: 9001,
          createdAt: now - 60_000,
          duration: 1700,
          queueId: 420,
          win: true,
          championId: 157,
          participants: [
            { participantId: 1, playerRef: player_ref, gameName: body.gameName || "CrossFriend", tagLine: body.tagLine || "1001", championId: 157, win: true, teamId: 100 },
            { participantId: 2, playerRef: "cn-teammate-hn10", gameName: "Teammate", tagLine: "2002", championId: 64, win: true, teamId: 100 },
          ],
        },
      ],
      pagination: { begIndex: 0, count: 1, hasMore: true, filter: body.matchFilter || "all" },
      historyFetchedAtMs: now - 30_000,
      capabilities: [],
    };
  };

  let overview_handler = (body) => make_overview_payload(body);

  const json_resp = (status, data) => ({
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (k) => (String(k).toLowerCase() === "content-type" ? "application/json" : null) },
    text: async () => (typeof data === "string" ? data : JSON.stringify(data)),
    json: async () => (typeof data === "string" ? JSON.parse(data) : data),
  });

  w.deepLegendsDemoNativeFetch = true;
  w.fetch = async (url, init = {}) => {
    const u = new URL(String(url), "http://127.0.0.1");
    const pathname = u.pathname;
    if (pathname === "/api/diagnostics/client") {
      try { diagnostics.push(JSON.parse(init.body)); } catch {}
      return json_resp(204, "");
    }
    const body = init.body ? JSON.parse(init.body) : null;
    requests.push({ pathname, method: init.method || "GET", body, at: now });

    // 真实 Go 后端严格校验：传入无效 region（含 0.13.31 漏传的 region:"cn"）一律返回 400
    if (strict_cn_reject && body && typeof body.region === "string" && body.region !== "" && !VALID_RIOT.has(body.region.toLowerCase())) {
      return json_resp(400, { error: "无效的区服" });
    }

    if (pathname === "/api/social/friends") return json_resp(200, friends_data);
    if (pathname === "/api/gameplay/history-head") return json_resp(200, await head_handler(body));
    if (pathname === "/api/gameplay/overview") return json_resp(200, await overview_handler(body));
    if (pathname === "/api/gameplay/match-tiers") return json_resp(200, {});
    if (pathname === "/api/gameplay/perks") return json_resp(200, { perks: [], styles: [], statModSlots: [] });
    if (pathname === "/api/gameplay/items") return json_resp(200, { items: [] });
    if (pathname === "/api/gameplay/summoner-spells") return json_resp(200, { spells: [] });
    if (pathname === "/api/gameplay/augments") return json_resp(200, { augments: [] });
    if (pathname === "/api/gameplay/season-summary") return json_resp(200, {});
    if (pathname === "/api/gameplay/current-game") return json_resp(200, { status: "none" });
    if (pathname === "/api/gameplay/mayhem-rating") return json_resp(200, {});
    return json_resp(200, {});
  };

  // 加载真实 runtime.js -> overview-auto-probe.js -> gameplay.js -> friends.js
  w.eval(read_web("privacy.js"));
  w.eval(read_web("runtime.js"));
  w.eval(read_web("overview-auto-probe.js"));
  w.eval(read_web("gameplay.js"));
  w.eval(read_web("friends.js"));

  // 模拟客户端已连接国服 HN1
  w.dispatchEvent(new w.CustomEvent("deep-legends:status", {
    detail: {
      connected: true,
      clientRegion: "TENCENT",
      serverId: "HN1",
      summoner: { playerRef: "self-hn1", gameName: "Me", tagLine: "0001", profileIconId: 1 },
      clientView: { type: "client-view", state: "ready", generation: 1, region: "TENCENT", serverId: "HN1", summoner: { playerRef: "self-hn1", gameName: "Me", tagLine: "0001" } },
    },
  }));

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
    w,
    doc,
    requests,
    diagnostics,
    timers,
    advance,
    set_hidden: (v) => { hidden = Boolean(v); },
    set_friends: (f) => { friends_data = { friends: f }; },
    set_head_handler: (fn) => { head_handler = fn; },
    set_overview_handler: (fn) => { overview_handler = fn; },
    now: () => now,
    tick: (ms) => { now += ms; },
    close: () => {
      w.dispatchEvent(new w.Event("deep-legends:dispose"));
      dom.window.close();
    },
  };
}

test("R346 P8-1 真实入口全链路：friends.js 点击跨区国服好友 -> open-player -> inGame 变 outOfGame -> 10s history-head 无 region:cn 且带 HN10 -> 页面渲染新对局", async () => {
  const env = create_full_p8_env({ strict_cn_reject: true });
  try {
    // 1) 打开好友面板，加载真实好友列表并渲染 .friend-row
    env.doc.getElementById("friends-toggle").click();
    await flush_microtasks();
    const row = env.doc.querySelector('.friend-row[data-player-ref="cn-friend-hn10"]');
    assert.ok(row, "friends.js 应渲染真实好友行");

    // 2) 真实点击好友行 -> 派发 deep-legends:open-player(region:"cn") -> gameplay.js 打开跨区 HN10 好友页签
    row.click();
    await flush_microtasks();
    await flush_microtasks();

    const ov_req = env.requests.find((r) => r.pathname === "/api/gameplay/overview" && r.body?.playerRef === "cn-friend-hn10");
    assert.ok(ov_req, "点击好友后应向 /api/gameplay/overview 发起请求");
    assert.notEqual(ov_req.body?.region, "cn", "overview 请求绝不可发送 region:'cn'");
    assert.ok(env.doc.querySelector('.match-entry[data-match-id="9001"]'), "好友初始战绩 9001 应渲染到页面");

    // 3) 好友状态由 inGame 变为 outOfGame -> 派发 deep-legends:friends-presence -> 启动 10s 阶梯检查
    const scroller = env.doc.getElementById("app-scroll");
    if (scroller) scroller.scrollTop = 310;
    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:friends-presence", {
      detail: {
        friends: [{ playerRef: "cn-friend-hn10", gameName: "CrossFriend", tagLine: "1001", availability: "dnd", gameStatus: "inGame", product: "league_of_legends" }],
      },
    }));
    await flush_microtasks();
    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:friends-presence", {
      detail: {
        friends: [{ playerRef: "cn-friend-hn10", gameName: "CrossFriend", tagLine: "1001", availability: "chat", gameStatus: "outOfGame", product: "league_of_legends" }],
      },
    }));
    await flush_microtasks();

    // 推进 10s -> 发出 history-head，必须无 region:"cn" 且带上跨区 serverId:"HN10"，并自动把 9002 渲染到页面
    await env.advance(10_000);
    const head_reqs = env.requests.filter((r) => r.pathname === "/api/gameplay/history-head" && r.body?.playerRef === "cn-friend-hn10");
    assert.ok(head_reqs.length >= 1, "好友对局结束 10s 后必须触发 history-head 检查");
    for (const req of head_reqs) {
      assert.notEqual(req.body.region, "cn", "history-head 绝不可带 region:'cn'");
      assert.equal(req.body.serverId, "HN10", "跨区国服好友必须携带正确的 serverId:'HN10'");
    }
    assert.ok(env.doc.querySelector('.match-entry[data-match-id="9002"]'), "新对局 9002 必须自动静默渲染到页面");
    if (scroller) assert.equal(scroller.scrollTop, 310, "静默更新必须保持滚动位置");
  } finally {
    env.close();
  }
});

test("R346 P8-2 覆盖 60s 周期、窗口恢复可见、切页签、返回总览四种自动刷新触发器且均不传 region:cn", async () => {
  const env = create_full_p8_env({ strict_cn_reject: true });
  try {
    env.set_head_handler(() => ({
      headScope: "matches-only",
      matches: [{ gameId: 9001, createdAt: env.now() - 60_000, duration: 1700, queueId: 420, win: true, championId: 157, participants: [{ participantId: 1, playerRef: "cn-friend-hn10", championId: 157, win: true, teamId: 100 }] }],
    }));

    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:open-player", {
      detail: { playerRef: "cn-friend-hn10", gameName: "CrossFriend", tagLine: "1001", region: "cn", source: "search" },
    }));
    await flush_microtasks();
    await flush_microtasks();
    const count_head = () => env.requests.filter((r) => r.pathname === "/api/gameplay/history-head").length;

    // 1) 60s 周期检查
    const before_60 = count_head();
    await env.advance(60_000);
    assert.ok(count_head() > before_60, "停留 60s 应触发周期 history-head 检查");

    // 2) 窗口隐藏后恢复可见
    const before_vis = count_head();
    env.set_hidden(true);
    env.doc.dispatchEvent(new env.w.Event("visibilitychange"));
    await flush_microtasks();
    env.set_hidden(false);
    env.doc.dispatchEvent(new env.w.Event("visibilitychange"));
    await flush_microtasks();
    assert.ok(count_head() > before_vis, "窗口恢复可见应触发 history-head 检查");

    // 3) 切到别的 section 超 15s 后返回 overview
    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:section", { detail: { name: "champions" } }));
    await flush_microtasks();
    env.tick(20_000);
    const before_ret = count_head();
    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:section", { detail: { name: "overview" } }));
    await flush_microtasks();
    assert.ok(count_head() > before_ret, "返回总览应触发 history-head 检查");

    // 4) 打开第二个页签后再切回原好友页签
    env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:open-player", {
      detail: { playerRef: "cn-friend-2", gameName: "OtherCN", tagLine: "2222", region: "cn", serverId: "HN1", source: "search" },
    }));
    await flush_microtasks();
    await flush_microtasks();
    env.tick(20_000);
    const before_tab = count_head();
    const first_tab_btn = [...env.doc.querySelectorAll("[data-player-tab]")].find((b) => b.textContent.includes("CrossFriend"));
    assert.ok(first_tab_btn, "应能找到第一个好友页签按钮");
    first_tab_btn.click();
    await flush_microtasks();
    assert.ok(count_head() > before_tab, "切回好友页签应触发 history-head 检查");

    // 全部 history-head 请求均无 region:"cn" 且带合法 serverId
    for (const req of env.requests.filter((r) => r.pathname === "/api/gameplay/history-head")) {
      assert.notEqual(req.body.region, "cn");
      assert.ok(req.body.serverId === "HN10" || req.body.serverId === "HN1");
    }
  } finally {
    env.close();
  }
});

test("R346 P8-3 覆盖全部 8 个打开入口，打开后触发自动检查均无 region:cn 且无 400", async () => {
  const entries = [
    { name: "1-好友列表", detail: { playerRef: "p-friend", gameName: "FriendOne", tagLine: "1001", region: "cn", source: "search" }, expect_region: "", expect_srv: "HN1" },
    { name: "2-顶部搜索国服", detail: { gameName: "SearchCN", tagLine: "1002", region: "cn", serverId: "HN10", source: "search" }, expect_region: "", expect_srv: "HN10" },
    { name: "3-顶部搜索外服", detail: { gameName: "SearchJP", tagLine: "JP1", region: "jp1", serverId: "", source: "search" }, expect_region: "jp1", expect_srv: "" },
    { name: "4-对局页玩家", detail: { playerRef: "p-live", gameName: "LiveAlly", tagLine: "1004", region: "", serverId: "HN1", source: "live" }, expect_region: "", expect_srv: "HN1" },
    { name: "5-战绩里的玩家", detail: { playerRef: "p-match", gameName: "MatchMate", tagLine: "1005", region: "cn", serverId: "HN10", source: "search" }, expect_region: "", expect_srv: "HN10" },
    { name: "6-天梯", detail: { source: "ladder", region: "kr", gameName: "LadderKing", tagLine: "KR1", playerRef: "p-ladder" }, expect_region: "kr", expect_srv: "" },
    { name: "7-职业选手", detail: { source: "pro-players", region: "kr", serverId: "", gameName: "Faker", tagLine: "KR1", teamCode: "T1", playerName: "Faker" }, expect_region: "kr", expect_srv: "" },
    { name: "8-绝活哥", detail: { source: "live-specialist", region: "kr", gameName: "OtpYasuo", tagLine: "KR1" }, expect_region: "kr", expect_srv: "" },
  ];

  for (const entry of entries) {
    const env = create_full_p8_env({ strict_cn_reject: true });
    try {
      env.w.dispatchEvent(new env.w.CustomEvent("deep-legends:open-player", { detail: entry.detail }));
      await flush_microtasks();
      await flush_microtasks();
      await env.advance(60_000);

      const api_reqs = env.requests.filter((r) => r.method === "POST" && (r.pathname === "/api/gameplay/overview" || r.pathname === "/api/gameplay/history-head"));
      assert.ok(api_reqs.some((r) => r.pathname === "/api/gameplay/overview"), `${entry.name}: 必须发起 overview 请求`);
      const head_reqs = api_reqs.filter((r) => r.pathname === "/api/gameplay/history-head");
      assert.ok(head_reqs.length >= 1, `${entry.name}: 打开后 60s 周期必须触发 history-head 检查`);
      for (const req of api_reqs) {
        assert.notEqual(req.body?.region, "cn", `${entry.name}: 绝不可发送 region:'cn'`);
        if (entry.expect_region) {
          if (req.pathname === "/api/gameplay/history-head" || !req.body?.playerRef) {
            assert.equal(req.body?.region, entry.expect_region, `${entry.name}: 外服必须带合法外服区服 ${entry.expect_region}`);
          }
        } else {
          assert.equal(req.body?.region || "", "", `${entry.name}: 国服请求 region 必须为空或省略`);
          if (entry.expect_srv && req.pathname === "/api/gameplay/history-head") {
            assert.equal(req.body?.serverId, entry.expect_srv, `${entry.name}: 国服必须带正确 serverId`);
          }
        }
      }
    } finally {
      env.close();
    }
  }
});

test("R346 P8-4 requestOverviewWithReferenceRetry 与 ensureScoreDetails 对国服 region:'cn' 绝不发 region:'cn' 且带 HN10", async () => {
  const gameplay_source = read_web("gameplay.js");
  const retry_bodies = [];
  const score_bodies = [];
  const state = {
    tabs: [],
    overlay: [],
    lastRiotKeyChangeAt: 0,
  };
  const fn = compile(gameplay_source, [
    "riotRegion",
    "apiRegion",
    "riotTab",
    "tabServerID",
    "tabGroup",
    "requestOverviewWithReferenceRetry",
    "ensureScoreDetails",
  ], {
    state,
    window: { reportFlowDiagnostic() {}, dispatchEvent() {} },
    CustomEvent: class { constructor(t, o) { this.type = t; this.detail = o?.detail; } },
    matchSubject: (m) => m.participants[0],
    overviewContainer: () => null,
    readMatchScores: () => new Map(),
    scoreChip: () => "",
    api: async (_url, opts) => {
      const b = JSON.parse(opts.body);
      score_bodies.push(b);
      return { gameId: b.gameId, subjectParticipantId: 1, participants: [{ participantId: 1, playerRef: b.playerRef, score: { parts: [1] } }] };
    },
  });

  // 1) 引用失效重试：国服好友 tab.region === "cn", serverId === "HN10"
  const cn_tab = {
    key: "p-cn",
    region: "cn",
    serverId: "HN10",
    playerRef: "expired-ref",
    riotId: { gameName: "CrossFriend", tagLine: "1001" },
    data: { player: { playerRef: "expired-ref", region: "cn", serverId: "HN10", gameName: "CrossFriend", tagLine: "1001" }, matches: [] },
  };
  let attempt = 0;
  const res = await fn.requestOverviewWithReferenceRetry(
    cn_tab,
    JSON.stringify({ playerRef: "expired-ref", serverId: "HN10", begIndex: 0, count: 20 }),
    async (raw_body) => {
      attempt += 1;
      const parsed = JSON.parse(raw_body);
      retry_bodies.push(parsed);
      if (attempt === 1) {
        const err = new Error("玩家引用已失效");
        err.status = 404;
        throw err;
      }
      if (parsed.region === "cn") {
        const err = new Error("无效的区服");
        err.status = 400;
        throw err;
      }
      return { ok: true };
    },
  );
  assert.deepEqual(res, { ok: true });
  assert.equal(retry_bodies.length, 2);
  assert.equal(retry_bodies[1].region, "", "引用失效重试对国服绝不可发送 region:'cn'");
  assert.equal(retry_bodies[1].serverId, "HN10", "引用失效重试必须保留跨区 serverId:'HN10'");

  // 2) ensureScoreDetails 单场详情补拉：国服 tab.region === "cn" 不得发送 region:"cn"
  const match = {
    gameId: 9901,
    participants: [{ participantId: 1, playerRef: "expired-ref", score: { total: 8.5 } }],
  };
  cn_tab.data.matches = [match];
  await fn.ensureScoreDetails(match, cn_tab);
  assert.equal(score_bodies.length, 1);
  assert.equal(score_bodies[0].region, "", "单场详情 score-parts 对国服绝不可发送 region:'cn'");
  assert.equal(score_bodies[0].serverId, "HN10");
});

test("R346 P8-5 失败不停止 10/30/60/120s 阶梯与 60s 周期；连续 2 次非 429 4xx 自动静默完整总览刷新且诊断带 http_status/error_kind/region_kind", async () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div class="overview-root"><div class="match-list"></div></div></div>', { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  const scroller = doc.getElementById("app-scroll");
  const container = doc.querySelector(".overview-root");
  let hidden = false;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden });

  let now = 1_700_000_000_000;
  let seq = 0;
  const timers = new Map();
  const delays = [];
  const posted_diags = [];
  const api_calls = [];

  // 走真实 runtime.js 的 reportFlowDiagnostic 验证 http_status 与 region_kind 不会被白名单剥离！
  w.deepLegendsDemoNativeFetch = true;
  w.fetch = async (url, init) => {
    if (String(url).includes("/api/diagnostics/client")) {
      posted_diags.push(JSON.parse(init.body));
      return { ok: true, status: 204, headers: { get: () => null } };
    }
    return { ok: true, status: 200, headers: { get: () => null }, text: async () => "{}" };
  };
  w.eval(read_web("runtime.js"));
  w.eval(read_web("overview-auto-probe.js"));

  const state = {
    destroyed: false,
    section: "overview",
    activeGroup: "players",
    activeTabs: { players: "other-cn" },
    beacon: { phase: "None" },
    live: null,
    settings: { matchCount: 20 },
    tabs: [],
    overlay: [],
    friendPresence: new Map(),
    controllers: new Map(),
  };

  const tab = {
    key: "other-cn",
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: "ref-cn-10",
    serverId: "HN10",
    region: "cn",
    matchFilter: "solo",
    overviewRequestToken: 1,
    openMatches: new Set(["9001"]),
    loadedAt: now - 30_000,
    data: {
      player: { playerRef: "ref-cn-10", region: "cn", serverId: "HN10", gameName: "SecretFriend", displayName: "SecretFriend#1001" },
      matches: [{ gameId: 9001, createdAt: now - 60_000 }],
      pagination: { begIndex: 0, count: 1, hasMore: true },
    },
  };
  state.tabs.push(tab);
  container._overviewViewTab = tab;
  scroller.scrollTop = 360;

  let head_mode = "400";
  let overview_fallback_hits = 0;

  const fn = compile(gameplay_source, [
    "riotRegion",
    "apiRegion",
    "riotTab",
    "tabServerID",
    "otherProbe",
    "overviewHeadProbeKey",
    "probeOverviewHead",
  ], {
    state,
    document: doc,
    window: w,
    globalThis: { document: doc, window: w },
    Date: { now: () => now },
    setTimeout: (cb, ms) => {
      const id = ++seq;
      const delay = Math.max(0, Number(ms) || 0);
      delays.push(delay);
      timers.set(id, { cb, at: now + delay, delay });
      return id;
    },
    clearTimeout: (id) => { timers.delete(id); },
    activeTab: () => state.tabs[0],
    tabReady: () => true,
    historyServiceState: () => "",
    overviewContainer: () => container,
    computeOverviewStreak: () => null,
    flushOverviewBatch: () => true,
    renderFilteredMatchView: () => {},
    loadOverview: async () => true,
    updateFriendPresenceChips: () => {},
    api: async (url, opts) => {
      const body = JSON.parse(opts.body);
      api_calls.push({ url, body, at: now });
      if (url === "/api/gameplay/history-head") {
        if (head_mode === "400") {
          const err = new Error("bad request");
          err.status = 400;
          err.errorKind = "http";
          throw err;
        }
        if (head_mode === "500") {
          const err = new Error("server error");
          err.status = 500;
          err.errorKind = "http";
          throw err;
        }
        if (head_mode === "network") {
          const err = new TypeError("failed to fetch");
          err.errorKind = "network";
          throw err;
        }
        return { headScope: "matches-only", matches: [{ gameId: 9001, createdAt: now - 60_000 }] };
      }
      if (url === "/api/gameplay/overview") {
        overview_fallback_hits += 1;
        assert.equal(tab.loading, false, "静默完整总览刷新绝不可置 tab.loading=true");
        return {
          player: tab.data.player,
          matches: [
            { gameId: 9002, createdAt: now },
            { gameId: 9001, createdAt: now - 60_000 },
          ],
          pagination: { begIndex: 0, count: 2, hasMore: true },
        };
      }
      return {};
    },
  });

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

  try {
    const op = fn.otherProbe();

    // 1) 好友对局结束 -> 第 1 步 10s 收到 400 失败 -> 绝不能停掉阶梯，继续排入 30s
    op.presence([{ playerRef: "ref-cn-10", gameStatus: "inGame", product: "league_of_legends" }]);
    op.presence([{ playerRef: "ref-cn-10", gameStatus: "outOfGame", product: "league_of_legends" }]);
    await advance(10_000);
    assert.equal(overview_fallback_hits, 0, "仅 1 次 4xx 不应触发兜底完整总览刷新");
    assert.equal(delays.at(-1), 30_000, "第 1 步 400 失败后必须继续排入第 2 阶梯 30s");

    // 检查诊断：经由真实 runtime.js 上报的 overview_reload_reason 包含 result/http_status/error_kind/region_kind 且无隐私
    const err_diag = posted_diags.find((d) => d.event === "overview_reload_reason" && d.r278?.result === "error");
    assert.ok(err_diag, "失败时必须通过 overview_reload_reason 上报诊断");
    assert.equal(err_diag.r278.http_status, 400);
    assert.equal(err_diag.r278.error_kind, "http");
    assert.equal(err_diag.r278.region_kind, "cn");
    assert.doesNotMatch(JSON.stringify(err_diag), /SecretFriend|ref-cn-10|HN10/, "诊断严禁包含任何玩家标识或大区");

    // 2) 第 2 步 30s 连续第 2 次收到非 429 4xx -> 自动静默完整总览刷新一次，不闪骨架、保滚动与展开态
    await advance(30_000);
    assert.equal(overview_fallback_hits, 1, "同一目标连续 2 次非 429 4xx 必须触发静默完整总览刷新");
    const ov_call = api_calls.find((c) => c.url === "/api/gameplay/overview");
    assert.ok(ov_call, "应调用完整 /api/gameplay/overview");
    assert.equal(ov_call.body.force, true);
    assert.equal(ov_call.body.freshHistory, true);
    assert.notEqual(ov_call.body.region, "cn");
    assert.equal(ov_call.body.serverId, "HN10");
    assert.equal(tab.data.matches[0].gameId, 9002, "静默完整总览刷新应更新到最新对局 9002");
    assert.equal(tab.loading, false);
    assert.equal(scroller.scrollTop, 360);
    assert.equal(tab.openMatches.has("9001"), true);

    // 3) 60s 周期在 500 和网络错误后绝不停止，继续排入下一个 60s
    head_mode = "500";
    op.sync();
    await advance(60_000);
    assert.ok(timers.size > 0, "60s 周期遇 500 错误后绝不能停止后续周期");
    head_mode = "network";
    await advance(60_000);
    assert.ok(timers.size > 0, "60s 周期遇网络错误后绝不能停止后续周期");
  } finally {
    fn.otherProbe("stop");
    dom.window.close();
  }
});
