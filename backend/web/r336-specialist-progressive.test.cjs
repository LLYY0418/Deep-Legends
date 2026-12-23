"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { read } = require("./r188-harness.cjs");

function load_specialist_module() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read("live-specialist-runes.js"))(win);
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

function make_complete_row(key, player_index, played_at, player_name = "AceOne") {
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
    starterItemIds: [1055, 2003],
    itemIds: [3153, 3031],
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R"] },
  };
}

function make_base_state(champion_id = 157, position = "mid") {
  return {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    selectedRecommendation: "",
    live: { phase: "ChampSelect", championId: champion_id, position },
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    controllers: new Map(),
  };
}

// 轻量 DOM 节点，用于验证 patch_specialist_games_panel 的原位复用与节点引用稳定性。
function make_mini_node(tag, attrs = {}, children = []) {
  const node = {
    tagName: tag.toUpperCase(),
    attrs: { ...attrs },
    dataset: {},
    children: [],
    parentNode: null,
    _classes: new Set(String(attrs.class || "").split(/\s+/).filter(Boolean)),
    get className() { return [...this._classes].join(" "); },
    classList: {
      contains(name) { return node._classes.has(name); },
    },
    getAttribute(name) {
      return Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name] : null;
    },
    setAttribute(name, value) {
      this.attrs[name] = String(value);
      if (name === "class") {
        this._classes = new Set(String(value).split(/\s+/).filter(Boolean));
      } else if (name.startsWith("data-")) {
        const camel = name.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
        this.dataset[camel] = String(value);
      }
    },
    get outerHTML() {
      const attr_str = Object.entries(this.attrs).map(([k, v]) => ` ${k}="${v}"`).join("");
      const inner = this.children.map((c) => c.outerHTML).join("");
      return `<${tag}${attr_str}>${inner}</${tag}>`;
    },
    appendChild(child) {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      this.children.push(child);
      return child;
    },
    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) {
        this.children.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    },
    insertBefore(child, ref) {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      if (!ref) {
        this.children.push(child);
        return child;
      }
      const idx = this.children.indexOf(ref);
      if (idx < 0) this.children.push(child);
      else this.children.splice(idx, 0, child);
      return child;
    },
    remove() {
      if (this.parentNode) this.parentNode.removeChild(this);
    },
    replaceWith(other) {
      if (!this.parentNode) return;
      const parent = this.parentNode;
      parent.insertBefore(other, this);
      parent.removeChild(this);
    },
    querySelector(selector) {
      const class_name = selector.startsWith(".") ? selector.slice(1) : "";
      for (const child of this.children) {
        if (class_name && child.classList.contains(class_name)) return child;
        const found = child.querySelector(selector);
        if (found) return found;
      }
      return null;
    },
  };
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith("data-")) {
      const camel = k.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
      node.dataset[camel] = String(v);
    }
  }
  for (const child of children) node.appendChild(child);
  return node;
}

test("R336 P2：since=0->1->2 逐局增量显示，尾部保留 1 个骨架行并在完成后移除，选中态不重置", async () => {
  const mod = load_specialist_module();
  const state = make_base_state(157, "mid");
  const urls = [];
  const snapshots = [];

  const row_newest = make_complete_row("spec-0", 0, 1700000300000);
  const row_mid = make_complete_row("spec-1", 0, 1700000200000);
  Object.assign(row_mid, { timelineSettled: true, starterItemIds: undefined, build: undefined }); // 时间线 404 仍应立即追加
  const row_oldest = make_complete_row("spec-2", 0, 1700000100000);
  const base_roster = [
    { index: 0, playerName: "AceOne", tagLine: "KR1", region: "kr", state: "scanning" },
    { index: 1, playerName: "AceTwo", tagLine: "KR1", region: "kr", state: "idle" },
  ];

  let step = 0;
  const ensure = mod.create({
    state,
    specialistRequestTarget: (d) => (d?.championId ? { key: `${d.championId}:${d.position}`, championId: d.championId, position: d.position } : null),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: (raw) => (raw && typeof raw === "object" ? raw : null),
    renderLive: () => {
      const rows = state.specialistRunes.get("157:mid") || [];
      const sec = mod.sectionState(state, { key: "157:mid" }, true, state.specialistRuneFlights.has("157:mid"), null);
      const groups = mod.groupRoster(sec.players, rows) || [];
      const p0 = groups[0]?.player || null;
      const tail = rows.length ? mod.trailingSkeleton(p0, sec, "157:mid:p0") : "";
      // 模拟用户在第 1 局出现时立刻选中它。
      if (rows.length === 1 && !state.selectedRecommendation) {
        state.selectedRecommendation = rows[0].key;
      }
      snapshots.push({
        keys: rows.map((r) => r.key),
        played_at: rows.map((r) => r.playedAt),
        has_tail_skeleton: /specialist-player-skeleton-row/.test(tail),
        tail_row_count: (tail.match(/specialist-player-skeleton-row/g) || []).length,
        selected: state.selectedRecommendation,
      });
    },
    api: async (url_str) => {
      const u = new URL(url_str, "http://127.0.0.1");
      urls.push(u);
      step += 1;
      if (step === 1) {
        return { position: "mid", players: base_roster, runes: [], revision: 0, pending: true, waitSeconds: 0, reason: "" };
      }
      if (step === 2) {
        return { position: "mid", players: base_roster, runes: [row_newest], revision: 1, pending: true, waitSeconds: 0, reason: "" };
      }
      if (step === 3) {
        return { position: "mid", players: base_roster, runes: [row_newest, row_mid], revision: 2, pending: true, waitSeconds: 0, reason: "" };
      }
      return {
        position: "mid",
        players: [{ ...base_roster[0], state: "ready" }, base_roster[1]],
        runes: [row_newest, row_mid, row_oldest],
        revision: 3,
        pending: false,
        waitSeconds: 0,
        reason: "",
      };
    },
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
  });

  await ensure(state.live);

  assert.equal(urls.length, 4, "应发 1 次首请求 + 3 次 since 增量 complete 请求");
  assert.equal(urls[1].searchParams.get("complete"), "1");
  assert.equal(urls[1].searchParams.get("player"), "0");
  assert.equal(urls[1].searchParams.get("since"), "0");
  assert.equal(urls[2].searchParams.get("since"), "1");
  assert.equal(urls[3].searchParams.get("since"), "2");

  const one_row_snap = snapshots.find((s) => s.keys.length === 1);
  const two_row_snap = snapshots.find((s) => s.keys.length === 2);
  const final_snap = snapshots[snapshots.length - 1];

  assert.ok(one_row_snap, "第 1 局完成后应立即渲染");
  assert.equal(one_row_snap.tail_row_count, 1, "未扫完时已有行下应保留 1 个骨架行");
  assert.ok(two_row_snap, "第 2 局完成后应立即追加渲染");
  assert.deepEqual(two_row_snap.keys, ["spec-0", "spec-1"]);
  assert.equal(two_row_snap.tail_row_count, 1);
  assert.deepEqual(final_snap.keys, ["spec-0", "spec-1", "spec-2"], "3 局应按从新到旧稳定追加");
  assert.deepEqual(final_snap.played_at, [1700000300000, 1700000200000, 1700000100000]);
  assert.equal(final_snap.has_tail_skeleton, false, "扫完后应移除尾部骨架行");
  assert.equal(state.selectedRecommendation, "spec-0", "用户已选中的第 1 局不得被重置");
});

test("R336 P2：流式响应仅追加连续完整前缀，缺加点/出装的行不提前露出，也不越序显示后续行", async () => {
  const mod = load_specialist_module();
  const state = make_base_state(157, "mid");
  const seen_counts = [];

  const row0 = make_complete_row("spec-0", 0, 1700000300000);
  const row1_incomplete = {
    ...make_complete_row("spec-1", 0, 1700000200000),
    build: {}, // 缺少 skillOrder
  };
  const row1_complete = make_complete_row("spec-1", 0, 1700000200000);
  const row2 = make_complete_row("spec-2", 0, 1700000100000);
  const roster = [{ index: 0, playerName: "AceOne", tagLine: "KR1", region: "kr", state: "scanning" }];

  let step = 0;
  const ensure = mod.create({
    state,
    specialistRequestTarget: (d) => ({ key: `${d.championId}:${d.position}`, championId: d.championId, position: d.position }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: () => null,
    renderLive: () => {
      seen_counts.push((state.specialistRunes.get("157:mid") || []).map((r) => r.key));
    },
    api: async () => {
      step += 1;
      if (step === 1) {
        return { position: "mid", players: roster, runes: [row0, row1_incomplete, row2], revision: 1, pending: true, waitSeconds: 0, reason: "" };
      }
      return {
        position: "mid",
        players: [{ ...roster[0], state: "ready" }],
        runes: [row0, row1_complete, row2],
        revision: 3,
        pending: false,
        waitSeconds: 0,
        reason: "",
      };
    },
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
  });

  await ensure(state.live);
  assert.ok(seen_counts.some((keys) => keys.length === 1 && keys[0] === "spec-0"), "首轮应只露出连续完整前缀 [spec-0]");
  assert.equal(seen_counts.some((keys) => keys.includes("spec-2") && !keys.includes("spec-1")), false, "不得越过不完整行显示 spec-2");
  assert.deepEqual(state.specialistRunes.get("157:mid").map((r) => r.key), ["spec-0", "spec-1", "spec-2"]);
});

test("R336 P2：280(previewPosition) 与 430(ranksPending) 入口均带 player 与 since=0，且兼容无 revision 旧响应", async () => {
  const mod = load_specialist_module();
  const state = make_base_state(157, "mid");
  const urls = [];
  // 预置 preview 行以触发 280 入口。
  state.specialistRunes.set("157:mid", [{
    key: "specialist-preview-0",
    playerIndex: 0,
    playerName: "AceOne",
    tagLine: "KR1",
    title: "AceOne#KR1",
    playedAt: 1700000300000,
    position: "mid",
  }]);
  state.selectedRecommendation = "specialist-preview-0";

  let step = 0;
  const orig_set_timeout = globalThis.setTimeout;
  const rank_timers = [];
  globalThis.setTimeout = (fn) => {
    rank_timers.push(fn);
    return rank_timers.length;
  };
  try {
    const ensure = mod.create({
      state,
      specialistRequestTarget: (d) => ({ key: `${d.championId}:${d.position}`, championId: d.championId, position: d.position }),
      recommendationQueueHasTopPlayers: () => true,
      recordSpecialistRuneClientSkip: () => {},
      liveRecommendationsFor: () => null,
      noteChampSelectReady: () => {},
      specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
      specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
      specialistRuneFailure: () => null,
      renderLive: () => {},
      api: async (url_str) => {
        urls.push(new URL(url_str, "http://127.0.0.1"));
        step += 1;
        if (step === 1) {
          // 280 入口返回 revision=1, pending=true
          return {
            position: "mid",
            players: [{ index: 0, playerName: "AceOne", tagLine: "KR1", region: "kr", state: "scanning" }],
            runes: [make_complete_row("spec-formal-0", 0, 1700000300000)],
            revision: 1,
            pending: true,
            waitSeconds: 0,
            reason: "",
          };
        }
        if (step === 2) {
          // 第 2 轮返回旧式完成响应（无 revision），带 ranksPending=true 触发 430 入口。
          return {
            position: "mid",
            players: [{ index: 0, playerName: "AceOne", tagLine: "KR1", region: "kr", state: "ready" }],
            runes: [make_complete_row("spec-formal-0", 0, 1700000300000)],
            pending: false,
            ranksPending: true,
            waitSeconds: 0,
            reason: "",
          };
        }
        // 430 入口段位补齐
        return {
          position: "mid",
          pending: false,
          ranksPending: false,
          runes: [{ ...make_complete_row("spec-formal-0", 0, 1700000300000), opponentTier: "CHALLENGER", opponentDivision: "I" }],
        };
      },
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
    });

    await ensure(state.live);
    assert.equal(urls[0].searchParams.get("complete"), "1", "280 入口应带 complete=1");
    assert.equal(urls[0].searchParams.get("player"), "0", "280 入口应带 player");
    assert.equal(urls[0].searchParams.get("since"), "0", "280 入口应带 since=0");
    assert.equal(urls[1].searchParams.get("since"), "1", "280 入口 pending=true 时应继续按 since=1 轮询");
    assert.equal(state.selectedRecommendation, "spec-formal-0", "预览行转正式行应迁移用户选中项");

    assert.equal(rank_timers.length, 1, "ranksPending=true 应触发 430 入口");
    await rank_timers[0]();
    assert.equal(urls[2].searchParams.get("complete"), "1", "430 入口应带 complete=1");
    assert.equal(urls[2].searchParams.get("player"), "0", "430 入口应带 player");
    assert.equal(urls[2].searchParams.get("since"), "0", "430 入口应带 since=0");
    assert.equal(state.specialistRunes.get("157:mid")[0].opponentTier, "CHALLENGER");
  } finally {
    globalThis.setTimeout = orig_set_timeout;
  }
});

test("R336 P2：切选手、切英雄、等额度恢复与失败/空态终态均正确处理", async () => {
  const mod = load_specialist_module();
  const timers = make_timer_harness();
  const state = make_base_state(157, "mid");
  const pending_calls = [];
  let aborted_keys = [];

  const ensure = mod.create({
    state,
    specialistRequestTarget: (d) => (d?.championId ? { key: `${d.championId}:${d.position}`, championId: d.championId, position: d.position } : null),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: (raw) => (raw && typeof raw === "object" ? raw : null),
    renderLive: () => {},
    api: (url_str, _opts, ctrl_key) => new Promise((resolve, reject) => {
      state.controllers.set(ctrl_key, {
        abort() {
          aborted_keys.push(ctrl_key);
          const err = new Error("cancelled");
          err.name = "RequestCancelled";
          reject(err);
        },
      });
      pending_calls.push({ url: new URL(url_str, "http://127.0.0.1"), resolve, reject });
    }),
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document: { hidden: false },
  });

  const roster = [
    { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "scanning" },
    { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "idle" },
    { index: 2, playerName: "P2", tagLine: "KR1", region: "kr", state: "empty" },
  ];

  // 1) 选手 0 拿到第 1 局后进入 since=1 轮询，此时切到选手 1 -> 旧请求取消，选手 1 接管。
  const p0_req = ensure(state.live);
  await new Promise(setImmediate);
  pending_calls[0].resolve({
    position: "mid",
    players: roster,
    runes: [make_complete_row("p0-r0", 0, 1700000300000, "P0")],
    revision: 1,
    pending: true,
    waitSeconds: 0,
    reason: "",
  });
  await new Promise(setImmediate);
  assert.equal(pending_calls.length, 2);
  assert.equal(pending_calls[1].url.searchParams.get("since"), "1");

  state.specialistPlayerTabs.set("157:mid", "P1#KR1");
  const p1_req = ensure(state.live, { playerIndex: 1 });
  await new Promise(setImmediate);
  await p0_req;
  assert.ok(aborted_keys.includes("live-specialist-runes:157:mid"), "切选手应中止旧选手在途轮询");
  assert.equal(pending_calls[2].url.searchParams.get("player"), "1");

  // 2) 选手 1 遇到等额度（waitSeconds=2），先保留已完成的 1 局，到点后自动补齐。
  pending_calls[2].resolve({
    position: "mid",
    players: [
      { ...roster[0], state: "ready" },
      { ...roster[1], state: "waiting" },
      roster[2],
    ],
    runes: [make_complete_row("p1-r0", 1, 1700000250000, "P1")],
    revision: 1,
    pending: true,
    waitSeconds: 2,
    reason: "",
  });
  await p1_req;
  assert.equal(timers.active.size, 1, "等额度应安排恢复定时器");
  assert.equal(state.specialistRunes.get("157:mid").filter((r) => r.playerIndex === 0).length, 1, "切到选手 1 不应丢弃选手 0 已有缓存");

  timers.fire_all();
  await new Promise(setImmediate);
  assert.equal(pending_calls.length, 4);
  assert.equal(pending_calls[3].url.searchParams.get("player"), "1");

  // 3) 恢复中切英雄（157 -> 238）：旧英雄请求取消且迟到响应不串写。
  state.live = { phase: "ChampSelect", championId: 238, position: "mid" };
  const hero2_req = ensure(state.live);
  await new Promise(setImmediate);
  assert.equal(pending_calls[4].url.searchParams.get("championId"), "238");

  // 新英雄直接返回选手 0 failed，选手 1 empty -> 验证终态渲染（无骨架）。
  pending_calls[4].resolve({
    position: "mid",
    players: [
      { index: 0, playerName: "Zed0", tagLine: "KR1", region: "kr", state: "failed" },
      { index: 1, playerName: "Zed1", tagLine: "KR1", region: "kr", state: "empty" },
    ],
    runes: [],
    revision: 0,
    pending: false,
    waitSeconds: 0,
    reason: "",
  });
  await hero2_req;

  const sec238 = mod.sectionState(state, { key: "238:mid" }, true, false, null);
  const failed_html = mod.emptyPanel(sec238.players[0], sec238, "238:mid:p0");
  assert.match(failed_html, /data-retry-specialist-runes/, "failed 终态应走重试按钮");
  assert.doesNotMatch(failed_html, /specialist-player-skeleton/, "failed 终态不得显示骨架");
  const empty_html = mod.emptyPanel(sec238.players[1], sec238, "238:mid:p1");
  assert.equal(empty_html, "", "empty 终态不得显示骨架，交由现有空态文案渲染");
  assert.equal(mod.trailingSkeleton(sec238.players[1], sec238, "238:mid:p1"), "", "终态不得残留尾部骨架");
});

test("R336 P4：DOM 按稳定键原位复用已有行与骨架节点，保留选中与动画寿命；CSS 符合 15s/GPU/减弱动画规范", () => {
  const mod = load_specialist_module();

  // 1) 校验骨架 HTML 结构：无可见加载文案，保留 aria-label 与稳定键，包含标题/符文/底栏占位。
  const skel_html = mod.skeletonMarkup("正在加载选手符文", 2, "157:mid:p0");
  assert.match(skel_html, /role="status"/);
  assert.match(skel_html, /aria-label="正在加载选手符文"/);
  assert.match(skel_html, /data-skeleton-key="157:mid:p0"/);
  assert.match(skel_html, /data-skeleton-row-key="157:mid:p0:0"/);
  assert.match(skel_html, /data-skeleton-row-key="157:mid:p0:1"/);
  assert.match(skel_html, /specialist-skeleton-head/);
  assert.match(skel_html, /specialist-skeleton-board/);
  assert.match(skel_html, /specialist-skeleton-footer/);
  const visible_text = skel_html.replace(/<[^>]+>/g, "").trim();
  assert.equal(visible_text, "", "骨架屏不得显示任何可见加载文字");

  // 2) 校验 patch_specialist_games_panel 原位复用：0行(2骨架) -> 1行+1骨架 -> 2行+1骨架 -> 3行(无骨架)。
  const make_panel = (row_specs, skeleton_spec) => {
    const games_children = row_specs.map(({ key, selected }) => make_mini_node("div", {
      class: `specialist-game-row is-win${selected ? " is-selected" : ""}`,
      "data-rune-choice": key,
      "aria-checked": String(Boolean(selected)),
    }));
    if (skeleton_spec) {
      const srows = Array.from({ length: skeleton_spec.count }, (_, idx) => make_mini_node("div", {
        class: "specialist-player-skeleton-row",
        "data-skeleton-row-key": `${skeleton_spec.scope}:${idx}`,
      }));
      games_children.push(make_mini_node("div", {
        class: "specialist-player-skeleton",
        role: "status",
        "aria-label": skeleton_spec.label,
        "data-skeleton-key": skeleton_spec.scope,
      }, srows));
    }
    return make_mini_node("div", { id: "recommendation-panel-runes" }, [
      make_mini_node("div", { class: "rune-source-tabs" }),
      make_mini_node("div", { class: "specialist-player-tabs" }),
      make_mini_node("div", { class: "specialist-player-games" }, games_children),
    ]);
  };

  const current = make_panel([], { scope: "157:mid:p0", count: 2, label: "正在加载选手符文" });
  const initial_skeleton_box = current.querySelector(".specialist-player-skeleton");
  const initial_skeleton_row0 = initial_skeleton_box.children[0];

  // 第 1 局到达（选中），尾部剩 1 个骨架行 -> 原骨架容器与第 0 个骨架行必须复用（===），动画不断。
  const next1 = make_panel([{ key: "spec-0", selected: true }], { scope: "157:mid:p0", count: 1, label: "正在加载更多选手符文" });
  assert.equal(mod.patch_specialist_games_panel(current, next1), true);
  const games_el = current.querySelector(".specialist-player-games");
  assert.equal(games_el.children.length, 2);
  const row0_node = games_el.children[0];
  assert.equal(row0_node.dataset.runeChoice, "spec-0");
  assert.equal(row0_node.classList.contains("is-selected"), true);
  assert.equal(games_el.children[1], initial_skeleton_box, "骨架容器应原位复用，不重建");
  assert.equal(initial_skeleton_box.children.length, 1);
  assert.equal(initial_skeleton_box.children[0], initial_skeleton_row0, "骨架首行节点应原位复用，保留动画寿命");

  // 第 2 局到达 -> 第 1 局行节点与骨架行节点均严格复用，选中态保留。
  const next2 = make_panel([{ key: "spec-0", selected: true }, { key: "spec-1", selected: false }], { scope: "157:mid:p0", count: 1, label: "正在加载更多选手符文" });
  assert.equal(mod.patch_specialist_games_panel(current, next2), true);
  assert.equal(games_el.children.length, 3);
  assert.equal(games_el.children[0], row0_node, "已有对局行应原位复用");
  assert.equal(games_el.children[0].classList.contains("is-selected"), true, "已有对局行选中态应保留");
  assert.equal(games_el.children[1].dataset.runeChoice, "spec-1");
  assert.equal(games_el.children[2], initial_skeleton_box);
  assert.equal(games_el.children[2].children[0], initial_skeleton_row0);

  // 第 3 局到达完成 -> 骨架移除，前 2 行保持原节点引用。
  const row1_node = games_el.children[1];
  const next3 = make_panel([{ key: "spec-0", selected: true }, { key: "spec-1", selected: false }, { key: "spec-2", selected: false }], null);
  assert.equal(mod.patch_specialist_games_panel(current, next3), true);
  assert.equal(games_el.children.length, 3);
  assert.equal(games_el.children[0], row0_node);
  assert.equal(games_el.children[1], row1_node);
  assert.equal(current.querySelector(".specialist-player-skeleton"), null, "完成后应移除骨架");
  const changed = make_panel([], null);
  changed.children.push(make_mini_node("section", { class: "recommendation-champion-summary" }));
  assert.equal(mod.patch_specialist_games_panel(current, changed), false, "英雄头部更新不能被局部补丁吞掉");
  const waitLine = read("gameplay.js").split("\n").find(line => line.includes(":wait`"));
  assert.match(waitLine, /target\?\.key/, "等额度时使用当前函数的目标");

  // 3) 校验 gameplay.css 骨架动画规范：仅 opacity/transform、无 background-position、约 15s 上限、减弱动画、主题变量。
  const css = read("gameplay.css");
  const skel_block_start = css.indexOf("@keyframes specialist-skeleton-breathe");
  assert.ok(skel_block_start >= 0, "gameplay.css 应定义 specialist-skeleton 动画");
  const skel_block_end = css.indexOf(".sg-skills .skill-priority-summary", skel_block_start);
  const skel_block = css.slice(skel_block_start, skel_block_end > skel_block_start ? skel_block_end : skel_block_start + 4000);
  assert.doesNotMatch(skel_block, /background-position/, "绝活哥骨架动画禁止使用 background-position");
  assert.match(skel_block, /opacity/, "绝活哥骨架动画应使用 opacity");
  assert.match(skel_block, /transform:\s*translateX/, "绝活哥骨架扫光应使用 transform");
  assert.match(skel_block, /1\.5s\s+ease-in-out\s+10\s+forwards/, "绝活哥骨架动画应限制约 15 秒后静止");
  assert.match(skel_block, /prefers-reduced-motion:\s*reduce/, "应支持 prefers-reduced-motion 关闭动画");
  assert.match(skel_block, /var\(--skeleton-base\)/, "应复用项目骨架底色变量兼容深浅主题");
  assert.match(skel_block, /var\(--skeleton-glint\)/, "应复用项目骨架高光变量兼容深浅主题");
});

test("R336 回归：ensureSpecialistRunes 独立抽取不依赖外层辅助函数，且不触发原生 title 正则", async () => {
  const src = read("live-specialist-runes.js");
  // 按旧测试方式单独抽取 ensureSpecialistRunes（作用域内无 rowIdentityOf / rowDataComplete）。
  const start = src.indexOf("async function ensureSpecialistRunes(data)");
  assert.ok(start >= 0);
  let depth = 0, end = -1;
  for (let i = src.indexOf("{", start); i < src.length; i += 1) {
    if (src[i] === "{") depth += 1;
    else if (src[i] === "}") {
      depth -= 1;
      if (depth === 0) { end = i + 1; break; }
    }
  }
  const fn_src = src.slice(start, end);
  assert.doesNotMatch(fn_src, /\stitle="|\.title\s*=/, "ensureSpecialistRunes 不得触发原生 title 属性正则");
  const state = make_base_state(157, "mid");
  state.specialistRunes.set("157:mid", [{ key: "specialist-preview-0", title: "AceOne#KR1", playedAt: 1700000300000, position: "mid" }]);
  state.selectedRecommendation = "specialist-preview-0";
  const ensure = new Function("deps", `with (deps) { ${fn_src} return ensureSpecialistRunes; }`)({
    state,
    specialistRequestTarget: (d) => ({ key: `${d.championId}:${d.position}`, championId: d.championId, position: d.position }),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: () => null,
    renderLive: () => {},
    api: async () => ({
      position: "mid",
      players: [{ index: 0, playerName: "AceOne", tagLine: "KR1", region: "kr", state: "ready" }],
      runes: [make_complete_row("spec-formal-0", 0, 1700000300000)],
      pending: false,
    }),
    retainRuneStarterItems: () => {},
    ensurePerks: () => {},
    setTimerFn: undefined,
    clearTimerFn: undefined,
    docOverride: undefined,
  });

  await ensure(state.live);
  assert.equal(state.specialistRunes.get("157:mid")?.[0]?.key, "spec-formal-0");
  assert.equal(state.selectedRecommendation, "spec-formal-0");
});

test("R336 回归：patch_specialist_games_panel 仅用于绝活哥，职业选手页及外层状态变化走完整路径", () => {
  const mod = load_specialist_module();
  const make_pro_panel = (with_retry) => {
    const section_children = [
      make_mini_node("div", { class: "specialist-player-tabs", "aria-label": "职业选手" }, [
        make_mini_node("button", { class: "specialist-player-tab pro-player-tab is-active" }),
      ]),
      make_mini_node("div", { class: "specialist-player-games", "aria-label": "职业比赛符文" }, [
        make_mini_node("div", { class: "specialist-game-row is-win", "data-rune-choice": "pro-0" }),
      ]),
    ];
    if (with_retry) section_children.push(make_mini_node("button", { class: "text-button", "data-retry-pro-runes": "" }));
    return make_mini_node("div", { id: "recommendation-panel-runes" }, [
      make_mini_node("div", { class: "rune-source-tabs" }, [
        make_mini_node("button", { class: "rune-source-tab is-active", "data-rune-source": "pro" }),
      ]),
      make_mini_node("section", { class: "rune-source-section" }, section_children),
    ]);
  };

  assert.equal(mod.patch_specialist_games_panel(make_pro_panel(false), make_pro_panel(true)), false, "职业选手页 offline 重试出现不得被局部补丁截获");

  // 绝活哥外层状态（如 rune-source-section 内新增提示节点）变化时回退完整路径。
  const make_spec_panel = (extra_outer) => {
    const section_children = [
      make_mini_node("div", { class: "specialist-player-tabs", "aria-label": "绝活哥玩家" }),
      make_mini_node("div", { class: "specialist-player-games", "aria-label": "绝活哥最近对局符文" }, [
        make_mini_node("div", { class: "specialist-game-row is-win is-selected", "data-rune-choice": "spec-0" }),
      ]),
    ];
    if (extra_outer) section_children.unshift(make_mini_node("p", { class: "pro-rune-status" }));
    return make_mini_node("div", { id: "recommendation-panel-runes" }, [
      make_mini_node("div", { class: "rune-source-tabs" }, [
        make_mini_node("button", { class: "rune-source-tab is-active", "data-rune-source": "specialist" }),
      ]),
      make_mini_node("section", { class: "rune-source-section" }, section_children),
    ]);
  };

  assert.equal(mod.patch_specialist_games_panel(make_spec_panel(false), make_spec_panel(true)), false, "外层状态变化应走完整路径");
  assert.equal(mod.patch_specialist_games_panel(make_spec_panel(false), make_spec_panel(false)), true, "绝活哥仅对局列表更新应走局部补丁");
});
