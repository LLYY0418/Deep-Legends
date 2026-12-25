"use strict";

// R341 P3/P4 前端性能、首屏体积、赛后秒刷、对局零唤醒与 R340 边界收口单测
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const vm = require("node:vm");
const zlib = require("node:zlib");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile } = require("./r188-harness.cjs");
const { harness: app_harness } = require("./update-harness.cjs");
const integrity = require("../../desktop/backend-integrity.cjs");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const flush_microtasks = async () => {
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((resolve) => setImmediate(resolve));
};

// ---------------------------------------------------------------------------
// 1. 首屏初始资产 Gzip(level=1) 预算与 game-center 体积上限
// ---------------------------------------------------------------------------

test("R341 P3-1 首屏初始资产 gzip(level=1) <= 422,500 B（距 416 KiB 余量 >= 3.4 KiB）且游戏中心 <= 15 KiB", () => {
  const dom = new JSDOM(read_web("index.html"));
  let initial_assets;
  try {
    initial_assets = [...dom.window.document.querySelectorAll("script[src],link[rel=stylesheet]")]
      .map((node) => node.getAttribute("src") || node.getAttribute("href"));
  } finally {
    dom.window.close();
  }
  const total_gzip = initial_assets.reduce(
    (sum, file) => sum + zlib.gzipSync(read_web(file), { level: 1 }).length,
    0,
  );
  assert.ok(total_gzip <= 422500, `首屏初始资产 gzip=${total_gzip} 超过 422,500 B 上限`);
  assert.ok(416 * 1024 - total_gzip >= 3400, `首屏初始资产 gzip=${total_gzip} 距 416 KiB 余量不足 3.4 KiB`);

  const gc_total = zlib.gzipSync(read_web("game-center.js"), { level: 1 }).length
    + zlib.gzipSync(read_web("game-center.css"), { level: 1 }).length;
  assert.ok(gc_total <= 15 * 1024, `game-center.js + css gzip=${gc_total} 超过 15 KiB 上限`);
});

// ---------------------------------------------------------------------------
// 2. R340 边界收口：app.js gc_toggle 与 game-center.js on_gameflow
// ---------------------------------------------------------------------------

test("R341 P3-2a 非 game-center 页收到 game-center-back 或 back-from-game-center 不隐藏当前面板", async () => {
  const h = app_harness();
  try {
    await flush_microtasks();
    // 初始停留在 overview 页，触发两种返回事件不得隐藏 #overview-panel
    assert.equal(h.get("overview-panel").hidden, false);
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:game-center-back"));
    assert.equal(h.get("overview-panel").hidden, false, "overview 页收到 game-center-back 不得隐藏面板");
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:navigate", { detail: { action: "back-from-game-center" } }));
    assert.equal(h.get("overview-panel").hidden, false, "overview 页收到 back-from-game-center 不得隐藏面板");

    // 切到 champions 页后再次触发两种返回事件，仍保持 #champions-panel 可见
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:navigate", { detail: { section: "champions" } }));
    assert.equal(h.get("champions-panel").hidden, false);
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:game-center-back"));
    assert.equal(h.get("champions-panel").hidden, false, "champions 页收到 game-center-back 不得隐藏面板");
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:navigate", { detail: { action: "back-from-game-center" } }));
    assert.equal(h.get("champions-panel").hidden, false, "champions 页收到 back-from-game-center 不得隐藏面板");

    // 真正进入游戏中心后，两种返回路径都应回到进入前的 champions 页
    h.get("game-center-button").click();
    assert.equal(h.get("game-center-panel").hidden, false);
    assert.equal(h.get("champions-panel").hidden, true);
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:game-center-back"));
    assert.equal(h.get("champions-panel").hidden, false);
    assert.equal(h.get("game-center-panel").hidden, true);

    h.get("game-center-button").click();
    assert.equal(h.get("game-center-panel").hidden, false);
    h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:navigate", { detail: { action: "back-from-game-center" } }));
    assert.equal(h.get("champions-panel").hidden, false);
    assert.equal(h.get("game-center-panel").hidden, true);
  } finally {
    h.close();
  }
});

test("R341 P3-2b game-center 收到非对局 changed:true 不误停训练，收到无 phase 的 changed:true 或 ChampSelect 立即销毁", async () => {
  const dom = new JSDOM(
    '<!doctype html><html><body><button id="game-center-button" type="button"></button><section id="game-center-panel"></section></body></html>',
    { url: "http://127.0.0.1/", pretendToBeVisual: true, runScripts: "dangerously" },
  );
  const win = dom.window;
  const doc = win.document;
  const panel = doc.getElementById("game-center-panel");
  const noop = () => {};
  const grad_stub = { addColorStop: noop };
  const ctx2d_stub = new Proxy({ createLinearGradient: () => grad_stub, measureText: () => ({ width: 20 }) }, {
    get: (target, prop) => (prop in target ? target[prop] : noop),
  });
  win.HTMLCanvasElement.prototype.getContext = () => ctx2d_stub;
  const raf_map = new Map();
  let raf_seq = 0;
  win.requestAnimationFrame = (fn) => {
    const id = ++raf_seq;
    raf_map.set(id, fn);
    return id;
  };
  win.cancelAnimationFrame = (id) => { raf_map.delete(id); };
  win.fetch = async () => ({ ok: true, status: 200, json: async () => ({ keys: ["D", "F"], flashSlot: 1 }) });
  try {
    win.eval(read_web("game-center.js"));
    win.deepLegendsGameCenter.mount(panel);
    win.deepLegendsGameCenter.open_game("malphite-dodge", panel);
    await flush_microtasks();

    const canvas = panel.querySelector("canvas");
    assert.ok(canvas && canvas.width > 0);
    assert.equal(raf_map.size, 1);

    // None / Lobby / Matchmaking 带 changed:true 时必须保持训练运行
    for (const phase of ["None", "Lobby", "Matchmaking"]) {
      win.dispatchEvent(new win.CustomEvent("deep-legends:gameflow", { detail: { phase, changed: true } }));
      const st = win.deepLegendsGameCenter.getState();
      assert.equal(st.view, "game", `${phase} + changed:true 不得退出小游戏`);
      assert.ok(st.active_game_state && !st.active_game_state.destroyed, `${phase} + changed:true 不得销毁训练状态`);
      assert.equal(canvas.isConnected, true, `${phase} + changed:true 不得移除画布`);
      assert.ok(canvas.width > 0 && raf_map.size === 1, `${phase} + changed:true 不得清零画布或停掉 RAF`);
    }

    // 无 phase 的 { changed: true }（champselect:changed）必须立即销毁
    win.dispatchEvent(new win.CustomEvent("deep-legends:gameflow", { detail: { changed: true } }));
    assert.equal(win.deepLegendsGameCenter.getState().view, "lobby");
    assert.equal(win.deepLegendsGameCenter.getState().active_game_state, null);
    assert.equal(canvas.width, 0);
    assert.equal(canvas.isConnected, false);
    assert.equal(raf_map.size, 0);

    // 重新进入训练后，ChampSelect 立即销毁
    win.deepLegendsGameCenter.open_game("malphite-dodge", panel);
    const canvas_second = panel.querySelector("canvas");
    assert.ok(canvas_second && canvas_second.width > 0);
    win.dispatchEvent(new win.CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect" } }));
    assert.equal(win.deepLegendsGameCenter.getState().view, "lobby");
    assert.equal(canvas_second.width, 0);
    assert.equal(canvas_second.isConnected, false);
    assert.equal(raf_map.size, 0);
  } finally {
    win.dispatchEvent(new win.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// 3. 赛后秒刷总览：SSE 桥接 + 0ms 触发 + 结算回 Lobby / 切回 overview >2s 提前刷新
// ---------------------------------------------------------------------------

test("R341 P3-3a app.js SSE 识别 overview:match-ready 与带 gameId 负载并派发事件", async () => {
  const h = app_harness();
  try {
    await flush_microtasks();
    assert.equal(h.streams.length, 1);
    const received = [];
    // 提取纯字段避免 JSDOM 跨 realm 原型差异影响 strict deepEqual
    h.w.addEventListener("deep-legends:overview-match-ready", (event) => received.push({ gameId: event.detail?.gameId }));

    h.streams[0].onmessage({ data: "overview:match-ready" });
    h.streams[0].onmessage({ data: "overview:match-ready:9014822625" });
    h.streams[0].onmessage({ data: JSON.stringify({ type: "overview:match-ready", gameId: 9014822626 }) });

    assert.deepEqual(received, [
      { gameId: 0 },
      { gameId: 9014822625 },
      { gameId: 9014822626 },
    ]);
  } finally {
    h.close();
  }
});

test("R341 P3-3b gameplay.js 收到 overview-match-ready 时 0ms 立即触发 loadOverview(tab, true)，且结算回 Lobby / 切回 overview 超 2s 立即刷新一次", async () => {
  const gameplay_source = read_web("gameplay.js");

  // 提取真实的 deep-legends:overview-match-ready 监听代码块
  const listener_marker = 'window.addEventListener("deep-legends:overview-match-ready",';
  const listener_start = gameplay_source.indexOf(listener_marker);
  assert.ok(listener_start >= 0, "gameplay.js 必须监听 deep-legends:overview-match-ready");
  const listener_end = gameplay_source.indexOf("\n  });", listener_start);
  assert.ok(listener_end > listener_start);
  const listener_block = gameplay_source.slice(listener_start, listener_end + 6);

  function create_dirty_env() {
    let now = 100000;
    let timer_seq = 0;
    const jobs = new Map();
    const loads = [];
    const listeners = new Map();
    const self_tab = { current: true, key: "self", matchFilter: "all", latestAllGameId: "100", data: { matches: [{ gameId: 100 }] }, matchViews: new Map() };
    const peer_tab = { current: false, key: "peer", playerRef: "peer-1", matchFilter: "all", latestAllGameId: "200", data: { matches: [{ gameId: 200 }] }, matchViews: new Map() };
    const state = {
      destroyed: false,
      section: "overview",
      beacon: { phase: "InProgress", active: true, acked: false },
      tabs: [self_tab, peer_tab],
      live: { gameId: 9014822625, queueId: 420, players: [{ playerRef: "peer-1" }] },
      liveExpectedGameId: 9014822625,
      controllers: new Map(),
    };
    const document = { hidden: false };
    const window = {
      addEventListener: (name, fn) => listeners.set(name, fn),
      dispatchEvent: () => {},
      reportFlowDiagnostic: () => {},
    };
    const deps = {
      state,
      document,
      window,
      Date: { now: () => now },
      riotTab: () => false,
      connected: () => true,
      activeTab: () => self_tab,
      overviewGroupForSection: () => "players",
      tabReady: () => true,
      shouldReloadOverview: () => false,
      renderOverview: () => {},
      clearRuneStarterRetries: () => {},
      setPlayerGroupMenu: () => {},
      closeOverlay: () => {},
      renderBeacon: () => {},
      scheduleLiveRefresh: () => {},
      liveGamePhase: (p) => ["ChampSelect", "GameStart", "InProgress", "Reconnect"].includes(p),
      normalizeLiveGameId: (v) => (Number.isSafeInteger(Number(v)) && Number(v) > 0 ? Number(v) : 0),
      recordLiveObservation: () => {},
      recordLiveRefresh: () => {},
      invalidateLiveForNewGame: () => {},
      updateBeacon: (phase) => { state.beacon.phase = phase; },
      scheduleBeaconPoll: () => {},
      readSetting: () => "false",
      renderLive: () => {},
      queueLiveEventRefresh: () => {},
      clearTimeout: (id) => { jobs.delete(id); },
      setTimeout: (fn, delay) => {
        const id = ++timer_seq;
        jobs.set(id, { fn, delay, due: now + delay });
        return id;
      },
      loadOverview: async (tab, force) => {
        loads.push({ key: tab.key, force, at: now });
        tab.expectedGamePresent = true;
        tab.latestAllGameId = "9014822625";
        return true;
      },
    };
    const api = compile(
      gameplay_source,
      ["markOverviewAfterGame", "scheduleDirtyOverview", "reportDirtyOverview", "handleGameplayPhase", "activateSection"],
      deps,
    );
    vm.runInNewContext(listener_block, { ...deps, ...api });
    return {
      api,
      state,
      self_tab,
      peer_tab,
      jobs,
      loads,
      listeners,
      advance: (ms) => { now += ms; },
      run_next_timer: async () => {
        const entry = [...jobs.entries()].sort((a, b) => a[1].due - b[1].due)[0];
        assert.ok(entry, "期望存在待执行定时器");
        jobs.delete(entry[0]);
        await entry[1].fn();
        return entry[1].delay;
      },
    };
  }

  // 场景 1：收到 deep-legends:overview-match-ready 后，原本 7000ms 退避立刻切为 0ms 触发 loadOverview(tab, true)
  const env1 = create_dirty_env();
  env1.api.markOverviewAfterGame("EndOfGame", "9014822625", 420);
  assert.equal(env1.jobs.size, 1);
  assert.equal([...env1.jobs.values()][0].delay, 7000, "原有 7s 兜底退避不得被改坏");
  env1.advance(500);
  env1.listeners.get("deep-legends:overview-match-ready")({ detail: { gameId: 9014822625 } });
  assert.equal(env1.jobs.size, 1);
  assert.equal([...env1.jobs.values()][0].delay, 0, "收到 overview-match-ready 后必须 0ms 立即调度");
  assert.equal(env1.peer_tab.dirtyDueAt, 100500, "未激活脏页签仅提前 dirtyDueAt 不抢发网络请求");
  const delay1 = await env1.run_next_timer();
  assert.equal(delay1, 0);
  assert.deepEqual(env1.loads, [{ key: "self", force: true, at: 100500 }]);
  assert.equal(env1.self_tab.dirty, false);

  // 场景 2：从结算阶段切回 Lobby：<=2000ms 不提前；>2000ms 立即提前刷新一次
  const env2 = create_dirty_env();
  env2.api.handleGameplayPhase("EndOfGame", "sse", false, 9014822625);
  assert.equal([...env2.jobs.values()][0].delay, 7000);
  env2.advance(1500);
  env2.api.handleGameplayPhase("Lobby", "sse", false, 0);
  assert.equal([...env2.jobs.values()][0].delay, 7000, "等待未超过 2000ms 不提前刷新");

  const env3 = create_dirty_env();
  env3.api.handleGameplayPhase("EndOfGame", "sse", false, 9014822625);
  env3.advance(2500);
  env3.api.handleGameplayPhase("Lobby", "sse", false, 0);
  assert.equal(env3.jobs.size, 1);
  assert.equal([...env3.jobs.values()][0].delay, 0, "结算切回 Lobby 且等待超 2000ms 必须 0ms 立即刷新");
  await env3.run_next_timer();
  assert.deepEqual(env3.loads, [{ key: "self", force: true, at: 102500 }]);

  // 场景 3：从其他页签切回 overview 且 dirty 已等待超 2000ms -> 0ms 立即刷新一次
  const env4 = create_dirty_env();
  env4.state.section = "live";
  env4.api.markOverviewAfterGame("EndOfGame", "9014822625", 420);
  assert.equal([...env4.jobs.values()][0].delay, 7000);
  env4.advance(2500);
  env4.api.activateSection("overview");
  assert.equal(env4.jobs.size, 1);
  assert.equal([...env4.jobs.values()][0].delay, 0, "切回 overview 且等待超 2000ms 必须 0ms 立即刷新");
  await env4.run_next_timer();
  assert.deepEqual(env4.loads, [{ key: "self", force: true, at: 102500 }]);
});

// ---------------------------------------------------------------------------
// 4. 对局期零唤醒与零无限动画（friends.js、gameplay.js、patch-notes.css）
// ---------------------------------------------------------------------------

test("R341 P3-5a friends.js 在 data-in-game 或 hidden 时零定时器唤醒，恢复后立即补刷时长并重启", async () => {
  const dom = new JSDOM(
    `<button id="friends-toggle"><span id="friends-count"></span></button>
     <aside id="friends-dock"><button id="friends-close"></button><input id="friends-search-input">
     <span id="friends-summary"></span><div id="friends-list"></div></aside>`,
    { url: "http://127.0.0.1/", runScripts: "outside-only" },
  );
  const w = dom.window;
  const doc = w.document;
  let now = 1_700_000_000_000;
  let hidden_flag = false;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden_flag });
  w.Date.now = () => now;
  const intervals = new Map();
  let interval_seq = 0;
  w.setInterval = (fn, ms) => {
    const id = ++interval_seq;
    intervals.set(id, { fn, ms });
    return id;
  };
  w.clearInterval = (id) => { intervals.delete(id); };
  w.deepLegendsRuntime = {
    escapeHTML: (v) => String(v ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c])),
  };
  const started_at = now - 60_000;
  w.fetch = async () => ({
    ok: true,
    json: async () => ({
      groups: [{ id: 1, name: "默认分组" }],
      friends: [{
        playerRef: "friend-1",
        gameName: "开黑队友",
        tagLine: "0001",
        groupId: 1,
        availability: "dnd",
        gameStatus: "inGame",
        queueLabel: "排位赛",
        championName: "盲僧",
        gameStartedAt: started_at,
      }],
    }),
  });

  try {
    w.eval(read_web("friends.js"));
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true } }));
    await flush_microtasks();

    // 打开好友面板，正常开启 1000ms 定时器
    doc.getElementById("friends-toggle").click();
    await flush_microtasks();
    assert.equal(intervals.size, 1, "非对局可见态打开好友面板应有 1 个 1000ms 定时器");
    assert.equal(doc.querySelector("[data-started]").textContent, "1:00");

    // 进入 :root[data-in-game] -> 立即 stopTick()，定时器归零
    doc.documentElement.setAttribute("data-in-game", "");
    await flush_microtasks();
    assert.equal(intervals.size, 0, "进入 data-in-game 后好友面板不得保留任何定时器");

    // 推进 2 分钟并离开 data-in-game -> 立即 updateDurations() 更新至 3:00 并恢复 startTick()
    now += 120_000;
    doc.documentElement.removeAttribute("data-in-game");
    await flush_microtasks();
    assert.equal(doc.querySelector("[data-started]").textContent, "3:00", "离开对局后应立即补刷对局时长");
    assert.equal(intervals.size, 1, "离开对局且面板打开时应恢复定时器");

    // 窗口隐藏 -> stopTick()，恢复可见 -> 立即补刷并恢复 startTick()
    hidden_flag = true;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    assert.equal(intervals.size, 0, "窗口隐藏后不得保留好友时长定时器");

    now += 30_000;
    hidden_flag = false;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    assert.equal(doc.querySelector("[data-started]").textContent, "3:30");
    assert.equal(intervals.size, 1);

    // 关闭好友面板后，离开 data-in-game 不得误启定时器
    doc.getElementById("friends-close").click();
    assert.equal(intervals.size, 0);
    doc.documentElement.setAttribute("data-in-game", "");
    await flush_microtasks();
    doc.documentElement.removeAttribute("data-in-game");
    await flush_microtasks();
    assert.equal(intervals.size, 0, "面板收起状态下离开对局不得启动定时器");
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

test("R341 P3-5b gameplay.js 在 data-in-game / hidden / 非 overview 零唤醒，后台时间线补拉在对局期暂停并在离开后恢复", () => {
  const gameplay_source = read_web("gameplay.js");

  // 1) 提取 playerDurationTimer 回调验证零 querySelectorAll 唤醒
  const timer_start = gameplay_source.indexOf("const playerDurationTimer = setInterval(() => {");
  assert.ok(timer_start >= 0);
  const timer_end = gameplay_source.indexOf("}, 1_000);", timer_start);
  assert.ok(timer_end > timer_start);
  const timer_block = gameplay_source.slice(timer_start, timer_end + 10);

  let tick_callback = null;
  let query_calls = 0;
  const start_node = { dataset: { playerGameStart: String(100000 - 65000) }, textContent: "" };
  const live_node = { dataset: { currentGameStart: new Date(100000 - 125000).toISOString() }, textContent: "" };
  let in_game_attr = false;
  const doc_mock = {
    hidden: false,
    documentElement: { hasAttribute: (name) => name === "data-in-game" && in_game_attr },
    querySelectorAll: (selector) => {
      query_calls += 1;
      if (selector === "[data-player-game-start]") return [start_node];
      if (selector === "[data-current-game-start]") return [live_node];
      return [];
    },
  };
  const state = { section: "overview" };
  vm.runInNewContext(timer_block, {
    setInterval: (fn) => { tick_callback = fn; return 1; },
    document: doc_mock,
    state,
    Date: { now: () => 100000, parse: Date.parse },
    friendGameDuration: (ts) => `已进行 ${Math.floor((100000 - ts) / 1000)}s`,
  });
  assert.equal(typeof tick_callback, "function");

  // 正常 overview 可见非对局：更新两个节点
  tick_callback();
  assert.equal(query_calls, 2);
  assert.equal(start_node.textContent, "已进行 65s");
  assert.equal(live_node.textContent, "已进行 2:05");

  // 对局中 data-in-game：0 次 querySelectorAll
  query_calls = 0;
  in_game_attr = true;
  tick_callback();
  assert.equal(query_calls, 0, "data-in-game 时 playerDurationTimer 必须直接早退");

  // 窗口隐藏：0 次 querySelectorAll
  in_game_attr = false;
  doc_mock.hidden = true;
  tick_callback();
  assert.equal(query_calls, 0, "document.hidden 时 playerDurationTimer 必须直接早退");

  // 非 overview 页：0 次 querySelectorAll
  doc_mock.hidden = false;
  state.section = "champions";
  tick_callback();
  assert.equal(query_calls, 0, "非 overview 页时 playerDurationTimer 必须直接早退");

  // 2) matchTagsBackgroundAllowed 在 data-in-game 及 GameStart/Reconnect 均暂停，离开对局按需恢复
  const tab = { key: "self" };
  const bg_state = { destroyed: false, section: "overview", beacon: { phase: "Lobby", active: false, acked: false } };
  let bg_in_game = false;
  let hydrated = 0;
  const bg_doc = {
    hidden: false,
    documentElement: {
      hasAttribute: (name) => name === "data-in-game" && bg_in_game,
      toggleAttribute: (name, force) => { if (name === "data-in-game") bg_in_game = Boolean(force); },
    },
  };
  const bg_api = compile(gameplay_source, ["matchTagsBackgroundAllowed", "updateBeacon"], {
    state: bg_state,
    document: bg_doc,
    globalThis: { document: bg_doc },
    beaconPhases: new Set(["ChampSelect", "GameStart", "InProgress", "Reconnect"]),
    riotTab: () => false,
    connected: () => true,
    tabGroup: () => "players",
    activeTab: () => tab,
    overviewGroupForSection: () => "players",
    overviewContainer: () => ({ isConnected: true }),
    hydrateVisibleMatchTags: () => { hydrated += 1; },
    renderBeacon: () => {},
  });
  assert.equal(bg_api.matchTagsBackgroundAllowed(tab), true);
  bg_in_game = true;
  assert.equal(bg_api.matchTagsBackgroundAllowed(tab), false, "存在 data-in-game 时必须暂停后台时间线补拉");
  bg_in_game = false;
  for (const phase of ["ChampSelect", "GameStart", "InProgress", "Reconnect"]) {
    bg_state.beacon.phase = phase;
    assert.equal(bg_api.matchTagsBackgroundAllowed(tab), false, `${phase} 阶段必须暂停后台时间线补拉`);
  }
  bg_state.beacon.phase = "Lobby";
  bg_api.updateBeacon("InProgress");
  assert.equal(bg_in_game, true);
  assert.equal(hydrated, 0);
  bg_api.updateBeacon("Lobby");
  assert.equal(bg_in_game, false);
  assert.equal(hydrated, 1, "离开 data-in-game 且停留在 overview 时应按需恢复时间线补拉");

  // 3) patch-notes.css 补齐 :root[data-in-game] .pn-loading i { animation: none !important; }
  assert.match(read_web("patch-notes.css"), /:root\[data-in-game\]\s+\.pn-loading\s+i\s*\{\s*animation\s*:\s*none\s*!important\s*;?\s*\}/);
});

// ---------------------------------------------------------------------------
// 5. 2149+ 皮肤列表 content-visibility 与 image-queue 卸载跳过 + 后台对局清理
// ---------------------------------------------------------------------------

test("R341 P3-4 collection.css 具备 .skin-grid .champion-group 离屏跳过渲染，image-queue 跳过卸载节点并在后台对局清理待发队列", async () => {
  const collection_css = read_web("collection.css");
  assert.match(
    collection_css,
    /\.skin-grid\s+\.champion-group\s*\{[^}]*content-visibility\s*:\s*auto[^}]*contain-intrinsic-size\s*:\s*auto\s+360px/,
    "collection.css 必须为 .skin-grid .champion-group 配置 content-visibility: auto 与 contain-intrinsic-size: auto 360px",
  );

  // 场景 A：已卸载 DOM 节点（含 MutationObserver 与 deepLegendsQueueImage 两种入队路径）出队时零请求跳过
  const dom = new JSDOM("<main></main>", { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  const assigned_urls = [];
  const src_desc = Object.getOwnPropertyDescriptor(w.HTMLImageElement.prototype, "src");
  Object.defineProperty(w.HTMLImageElement.prototype, "src", {
    ...src_desc,
    set(value) {
      assigned_urls.push(value);
      src_desc.set.call(this, value);
    },
  });
  let hidden_flag = false;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden_flag });

  try {
    w.eval(read_web("image-queue.js"));
    const main = doc.querySelector("main");

    // 占满全部 5 个活跃名额
    const active_imgs = Array.from({ length: 5 }, (_, i) => {
      const img = doc.createElement("img");
      img.setAttribute("data-queued-src", `/api/image?active=${i}`);
      main.append(img);
      return img;
    });
    await flush_microtasks();
    assert.equal(active_imgs.filter((img) => img.hasAttribute("src")).length, 5);

    // 排队第 6、7 张 DOM 图片（分别经属性观察与 deepLegendsQueueImage 入队）
    const detached_dom_img = doc.createElement("img");
    detached_dom_img.setAttribute("data-queued-src", "/api/image?detached-dom");
    main.append(detached_dom_img);
    const detached_api_img = doc.createElement("img");
    main.append(detached_api_img);
    w.deepLegendsQueueImage(detached_api_img, "/api/image?detached-api");
    await flush_microtasks();
    assert.equal(detached_dom_img.hasAttribute("src"), false);
    assert.equal(detached_api_img.hasAttribute("src"), false);

    // 在 MutationObserver 回调前同步移除节点并立刻腾出活跃名额，检验 pump() 出队前直接丢弃
    detached_dom_img.remove();
    detached_api_img.remove();
    active_imgs[0].dispatchEvent(new w.Event("load"));
    active_imgs[1].dispatchEvent(new w.Event("load"));
    await flush_microtasks();
    assert.equal(detached_dom_img.hasAttribute("src"), false, "已卸载 DOM 图片不得发起请求");
    assert.equal(detached_api_img.hasAttribute("src"), false, "经 deepLegendsQueueImage 入队的已卸载 DOM 图片不得发起请求");
    assert.equal(assigned_urls.includes("/api/image?detached-dom"), false);
    assert.equal(assigned_urls.includes("/api/image?detached-api"), false);

    // 场景 B：:root[data-in-game] 且 document.hidden 时清理队列中尚未发出的离屏低优先级等待项
    for (const img of active_imgs.slice(2)) img.dispatchEvent(new w.Event("load"));
    await flush_microtasks();

    const batch_active = Array.from({ length: 5 }, (_, i) => {
      const img = doc.createElement("img");
      img.setAttribute("data-queued-src", `/api/image?slot=${i}`);
      main.append(img);
      return img;
    });
    await flush_microtasks();
    assert.equal(batch_active.filter((img) => img.hasAttribute("src")).length, 5);

    const lazy_img = doc.createElement("img");
    lazy_img.loading = "lazy";
    lazy_img.setAttribute("data-queued-src", "/api/image?lazy-offscreen");
    main.append(lazy_img);
    const prefetch_img = new w.Image();
    w.deepLegendsQueueImage(prefetch_img, "/api/image?prefetch-offscreen");
    await flush_microtasks();

    // 进入对局且窗口隐藏，触发清理队列中的离屏等待项
    doc.documentElement.setAttribute("data-in-game", "");
    hidden_flag = true;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    await flush_microtasks();

    // 释放全部活跃名额后，被清理的离屏/低优先级等待项不得在后台对局期发起加载
    for (const img of batch_active) img.dispatchEvent(new w.Event("load"));
    await flush_microtasks();
    assert.equal(lazy_img.hasAttribute("src"), false, "对局隐藏态下已清理的离屏等待项不得被调度加载");
    assert.equal(prefetch_img.hasAttribute("src"), false, "对局隐藏态下已清理的预取等待项不得被调度加载");

    // 离开对局并回到可见后，仍挂在文档中的 DOM 图片可自动恢复加载
    doc.documentElement.removeAttribute("data-in-game");
    hidden_flag = false;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    await flush_microtasks();
    assert.equal(lazy_img.getAttribute("src"), "/api/image?lazy-offscreen", "回到前台且离开对局后仍在屏 DOM 图片应恢复加载");
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// 6. desktop/backend-integrity.cjs 基础校验（含兼容 T01 prewarmBackendHash）
// ---------------------------------------------------------------------------

test("R341 P4 backend-integrity 校验正常摘要通过且篡改内容必抛失败", async () => {
  const temp_dir = fs.mkdtempSync(path.join(os.tmpdir(), "r341-integrity-"));
  const file_path = path.join(temp_dir, "backend.bin");
  try {
    fs.writeFileSync(file_path, Buffer.alloc(64 * 1024, 0x41));
    const expected = integrity.backendHash(file_path);
    assert.equal(integrity.verifyBackend(file_path, expected), true);

    if (typeof integrity.prewarmBackendHash === "function") {
      await integrity.prewarmBackendHash(file_path);
      assert.equal(integrity.verifyBackend(file_path, expected), true);
    }

    // 同长度篡改单字节必须立即抛出校验失败
    const tampered = Buffer.alloc(64 * 1024, 0x41);
    tampered[1234] = 0x42;
    fs.writeFileSync(file_path, tampered);
    assert.throws(() => integrity.verifyBackend(file_path, expected), /校验失败/);
  } finally {
    fs.rmSync(temp_dir, { recursive: true, force: true });
  }
});
