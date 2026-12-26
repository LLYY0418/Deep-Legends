"use strict";

// R343 T04（P3 / P4 / P5 / P7 / P8 兼容 / P10-3 / P11-3）前端核心行为复现与验收测试
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile, escapeHTML } = require("./r188-harness.cjs");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const flush_microtasks = async () => {
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((resolve) => setImmediate(resolve));
};

function load_tactics_factory(extra = {}) {
  const win = { deepLegendsSections: { register() {} }, ...extra };
  new Function("window", "globalThis", read_web("live-tactics.js"))(win, win);
  return win.deepLegendsLiveTactics;
}

function make_rift_game(overrides = {}) {
  return {
    phase: "ChampSelect",
    available: true,
    gameId: 34301,
    queueId: 420,
    gameMode: "CLASSIC",
    mapId: 11,
    myTeamBans: [53],
    theirTeamBans: [89],
    players: [
      {
        cellId: 0,
        isCurrent: true,
        isAlly: true,
        teamId: 100,
        position: "bottom",
        championId: 222,
        championPickIntent: 222,
        championLocked: true,
        championName: "金克丝",
        primaryPosition: "adc",
        spell1Id: 4,
        spell2Id: 21,
      },
      {
        cellId: 1,
        isCurrent: false,
        isAlly: true,
        teamId: 100,
        position: "utility",
        championId: 412,
        championLocked: true,
        championName: "锤石",
      },
      {
        cellId: 5,
        isCurrent: false,
        isAlly: false,
        teamId: 200,
        position: "bottom",
        championId: 110,
        championLocked: true,
        championName: "韦鲁斯",
      },
      {
        cellId: 6,
        isCurrent: false,
        isAlly: false,
        teamId: 200,
        position: "jungle",
        championId: 64,
        championLocked: true,
        championName: "盲僧",
      },
    ],
    ...overrides,
  };
}

function make_tactics_payload(overrides = {}) {
  const base = {
    championId: 222,
    enemyChampionId: 110,
    position: "adc",
    tier: "emerald_plus",
    enemySkillPriority: "主 Q 副 E",
    teamAnalysis: {
      ally: { championCount: 2, tankCount: 1, damage: { physical: 70, magic: 20, true: 10 }, tags: ["偏重物伤"] },
      enemy: { championCount: 2, tankCount: 0, damage: { physical: 60, magic: 30, true: 10 }, tags: ["多突进"] },
      counterTips: ["宜护甲鞋"],
    },
    matchup: {
      available: true,
      source: "opgg-mcp",
      championId: 222,
      enemyChampionId: 110,
      position: "adc",
      winRate: 53.6,
      games: 1940,
      laneAdvantage: "self",
      soloKillAdvantage: "enemy",
      playStyleLabel: "宜稳健发育",
      summonerSpells: [
        { spellIds: [21, 4], winRate: 54.4, pickRate: 62.5, games: 1210 },
        { spellIds: [4, 1], winRate: 52.1, pickRate: 24.8, games: 480 },
      ],
      combatTips: ["避开满蓄力 Q 消耗", "6级留闪现躲腐败锁链"],
      gameLengths: [
        { gameLength: 25, label: "0-25分", winRate: 48.2 },
        { gameLength: 30, label: "25-30分", winRate: 51.4 },
        { gameLength: 35, label: "30-35分", winRate: 54.8 },
      ],
      runePage: {
        championId: 222,
        championName: "金克丝",
        source: "OPGG",
        primaryStyleId: 8000,
        subStyleId: 8200,
        selectedPerkIds: [8008, 9101, 9103, 8014, 8234, 8236, 5005, 5008, 5001],
        statModIds: [5005, 5008, 5001],
        spell1Id: 21,
        spell2Id: 4,
        winRate: 55.6,
        pickRate: 28.4,
        games: 527,
        diffPerkIds: [9101],
      },
      skillOrder: ["Q", "W", "E", "Q", "Q", "R", "Q", "W", "Q", "W", "R", "W", "W", "E", "E"],
      skillPriority: ["Q", "W", "E"],
      skillWinRate: 54.9,
      skillPickRate: 71.2,
      skillGames: 1380,
      starterItems: [{ itemIds: [1055, 2003], winRate: 53.8, games: 1520 }],
      boots: [{ itemIds: [3006] }],
      coreItems: [{ itemIds: [3032, 3085, 3031], winRate: 56.2, games: 610 }],
      situationalItems: [{ itemIds: [3033], reason: "重伤克制回复" }],
    },
    enemyAbilities: [
      { slot: "Q", name: "穿刺之箭", iconPath: "/lol-game-data/assets/v1/q.png", cooldowns: [16, 14.5, 13, 11.5, 10] },
      { slot: "W", name: "枯萎箭袋", iconPath: "/lol-game-data/assets/v1/w.png", cooldowns: [40, 40, 40, 40, 40] },
      { slot: "E", name: "恶灵箭雨", iconPath: "/lol-game-data/assets/v1/e.png", cooldowns: [18, 16, 14, 12, 10] },
      { slot: "R", name: "腐败锁链", iconPath: "/lol-game-data/assets/v1/r.png", cooldowns: [100, 80, 60] },
    ],
    synergyAndThreat: {
      allyPartner: { championId: 412, championName: "锤石", position: "support", winRate: 54.8, games: 860, comboTags: ["先手留人"] },
      enemyThreat: { championId: 64, championName: "盲僧", position: "jungle", threatTags: ["前期早抓"], responseTips: ["河道早做视野"] },
    },
    patchChanges: [
      { version: "26.24", championId: 110, championName: "韦鲁斯", side: "enemy", direction: "nerf", summary: ["Q 伤害下调"] },
    ],
  };
  return { ...base, ...overrides, matchup: { ...base.matchup, ...(overrides.matchup || {}) } };
}

// ---------------------------------------------------------------------------
// P3：海克斯图标本机道 + 远程按主机独立限额 + StatMods 本地优先
// ---------------------------------------------------------------------------

test("R343 P3-1 已连接客户端时 2 张 DataDragon 远程图卡 8 秒，20 张海克斯图标走本机道 <= 1s 全部显示且不阻塞其他远程主机", async () => {
  const dom = new JSDOM("<body></body>", { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  const timers = new Map();
  let timer_seq = 0;
  let now = 1_700_000_000_000;
  w.Date.now = () => now;
  w.setTimeout = (fn, ms) => {
    const id = ++timer_seq;
    timers.set(id, { fn, at: now + Math.max(0, Number(ms) || 0) });
    return id;
  };
  w.clearTimeout = (id) => { timers.delete(id); };
  w.deepLegendsClientConnected = true;
  doc.documentElement.dataset.clientConnected = "true";

  try {
    w.eval(read_web("image-queue.js"));
    const add_img = (url) => {
      const img = doc.createElement("img");
      img.setAttribute("data-queued-src", url);
      doc.body.append(img);
      return img;
    };

    // 2 张 DataDragon 远程图模拟卡 8 秒（不触发 load）
    const slow_ddragon = [
      add_img("/api/champion-asset?source=ddragon&path=%2Fcdn%2Fimg%2Fperk-images%2FStatMods%2FStatModsAdaptiveForceIcon.png"),
      add_img("/api/champion-asset?source=ddragon&path=%2Fcdn%2Fimg%2Fperk-images%2FStatMods%2FStatModsHealthPlusIcon.png"),
    ];
    // 20 张海克斯图标（客户端本地路径，含 augments/icons 与 /api/assets/）
    const hextech_imgs = Array.from({ length: 20 }, (_, i) => add_img(
      i < 16
        ? `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/ASSETS/UX/Kiwi/Augments/Icons/aug_${i}_large.png`)}&art=2`
        : `/api/assets/augments/icons/aug_${i}.png`,
    ));
    // 2 张其他远程主机图片（gtimg / communitydragon），不应被 2 张卡死的 ddragon 阻塞
    const other_host_imgs = [
      add_img("/api/skin-art?id=1001"),
      add_img("/api/champion-asset?source=communitydragon&path=%2Flatest%2Fother.png"),
    ];

    const started_at = now;
    for (let round = 0; round < 40; round += 1) {
      await flush_microtasks();
      const ready_hex = hextech_imgs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      const ready_other = other_host_imgs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      if (!ready_hex.length && !ready_other.length) break;
      now += 10; // 每次完成模拟 10ms
      for (const img of [...ready_hex, ...ready_other]) img.dispatchEvent(new w.Event("load"));
    }

    const elapsed_ms = now - started_at;
    assert.equal(slow_ddragon.every((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true"), true, "2 张慢 ddragon 图仍在途");
    assert.equal(hextech_imgs.filter((img) => img.dataset.imageReady === "true").length, 20, "20 张海克斯图标必须全部完成显示");
    assert.ok(elapsed_ms <= 1000, `20 张海克斯图标耗时 ${elapsed_ms}ms，必须 <= 1000ms`);
    assert.equal(other_host_imgs.filter((img) => img.dataset.imageReady === "true").length, 2, "慢 ddragon 主机不得堵住其他远程主机图片加载");
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});

test("R343 P3-2 gameplay.js 同步客户端连接态，且属性碎片图标优先使用客户端本地 LCU 路径", () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://127.0.0.1/" });
  const win = dom.window;
  const doc = win.document;

  try {
    // 1) renderRuneOption：带本地 LCU 路径时优先走本地 /api/image，并挂 ddragon 回退；无本地路径或 ddragon: 前缀时回退 DataDragon
    const rune_api = compile(gameplay_source, ["renderRuneOption", "dataDragonRuneShardPath", "runeShardDescription", "proxyAsset", "assetIcon", "remoteStaticIcon", "iconFigure", "assetPath"], {
      escapeHTML,
      plainText: (s) => String(s || ""),
    });
    const local_html = rune_api.renderRuneOption({
      id: 5008,
      name: "适应之力",
      iconPath: "/lol-game-data/assets/v1/perk-images/StatMods/StatModsAdaptiveForceIcon.png",
    }, true);
    assert.match(local_html, /data-queued-src="\/api\/image\?path=%2Flol-game-data%2Fassets%2Fv1%2Fperk-images%2FStatMods%2FStatModsAdaptiveForceIcon\.png"/, "带本地 LCU 路径的属性碎片必须优先走本地 /api/image");
    assert.match(local_html, /data-augment-fallback="\/api\/champion-asset\?source=ddragon/, "本地属性碎片失败后应可回退 DataDragon");

    const fallback_html = rune_api.renderRuneOption({
      id: 5008,
      name: "适应之力",
      iconPath: "ddragon:/cdn/img/perk-images/StatMods/StatModsAdaptiveForceIcon.png",
    }, true);
    assert.match(fallback_html, /data-queued-src="\/api\/champion-asset\?source=ddragon/, "ddragon: 前缀碎片应回退 DataDragon");

    // 2) applyClientViewStatus 同步 window.deepLegendsClientConnected 与 documentElement.dataset.clientConnected
    const state = {
      status: { clientView: { state: "no-client", generation: 1 } },
      tabs: [],
      overlay: [],
      controllers: new Map(),
      activeTabs: {},
      activeGroup: "players",
      section: "overview",
    };
    const status_api = compile(gameplay_source, ["connected", "selfTabReady", "applyClientViewStatus"], {
      state,
      window: win,
      document: doc,
      clientRegion: () => "",
      summonerLabel: () => "测试玩家",
      renderPlayerTabs: () => {},
      activateOverviewView: () => {},
      activateOverviewTabPanel: () => {},
      loadOverview: () => {},
      loadLive: () => {},
      scheduleBeaconPoll: () => {},
      resetTencentTabsAfterDisconnect: () => {},
      resetLiveGameScopedState: () => {},
      updateBeacon: () => {},
      updateDisconnectedPlayerDOM: () => {},
      cancelOverviewProgress: () => {},
      resetPlayerHistoryConditions: () => {},
      resetCareerState: () => {},
      cancelAdvancedMatchSearch: () => {},
      activeTab: () => null,
      nodes: { overviewContent: doc.createElement("div") },
      localStorage: { setItem: () => {} },
    });
    status_api.applyClientViewStatus({ clientView: { state: "ready", generation: 2 }, serverId: "HN1", summoner: {} });
    assert.equal(win.deepLegendsClientConnected, true);
    assert.equal(doc.documentElement.dataset.clientConnected, "true");
    status_api.applyClientViewStatus({ clientView: { state: "no-client", generation: 3 } });
    assert.equal(win.deepLegendsClientConnected, false);
    assert.equal(doc.documentElement.dataset.clientConnected, "false");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P4：打开/切回其他玩家页签无感后台查最新战绩（15s 去重、不显示加载态、不改滚动位置）
// ---------------------------------------------------------------------------

test("R343 P4 缓存 4 分钟后重开或切回玩家页签后台无感拉新，15s 内不重查、不置 loading、不改 scrollTop，覆盖国服与外服", async () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div class="overview-root"><section class="summoner-strip"></section><div class="overview-layout"><div class="match-list"><article class="match-entry" data-match-id="1001"></article></div></div></div></div>', { url: "http://127.0.0.1/" });
  const doc = dom.window.document;
  const scroller = doc.getElementById("app-scroll");
  const container = doc.querySelector(".overview-root");
  scroller.scrollTop = 420;

  let now = 1_700_000_000_000;
  const api_calls = [];
  const batch_flushes = [];
  const cn_tab = {
    key: "player-cn-1",
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: "ref-cn-1",
    serverId: "HN1",
    region: "",
    matchFilter: "all",
    overviewRequestToken: 1,
    loadedAt: now - 240_000, // 4 分钟前缓存
    data: {
      player: { playerRef: "ref-cn-1", serverId: "HN1", gameName: "队友A" },
      matches: [{ gameId: 1001, createdAt: now - 300_000 }],
      overall: { games: 10, winRate: 50 },
      ranks: [{ queueType: "RANKED_SOLO_5x5", tier: "GOLD", division: "I" }],
    },
  };
  const kr_tab = {
    key: "player-kr-1",
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: "ref-kr-1",
    region: "kr",
    serverId: "",
    riotId: { gameName: "Faker", tagLine: "KR1" },
    matchFilter: "all",
    overviewRequestToken: 1,
    loadedAt: now - 240_000,
    data: {
      player: { playerRef: "ref-kr-1", region: "kr", gameName: "Faker", tagLine: "KR1" },
      matches: [{ gameId: 2001, createdAt: now - 300_000 }],
      overall: { games: 10, winRate: 60 },
      ranks: [],
    },
  };
  container._overviewViewTab = cn_tab;

  const state = {
    destroyed: false,
    section: "overview",
    activeGroup: "players",
    activeTabs: { players: "self", kr: "self-kr" },
    tabHistories: { players: [], kr: [] },
    tabs: [{ key: "self", current: true, group: "players", data: { matches: [] } }, cn_tab, kr_tab],
    controllers: new Map(),
  };

  let loading_seen_true = false;
  const watched_loading = (tab) => {
    let val = false;
    Object.defineProperty(tab, "loading", {
      configurable: true,
      get: () => val,
      set: (v) => { if (v) loading_seen_true = true; val = v; },
    });
  };
  watched_loading(cn_tab);
  watched_loading(kr_tab);

  let next_cn_matches = [{ gameId: 1002, createdAt: now - 10_000 }, { gameId: 1001, createdAt: now - 300_000 }];
  let next_kr_matches = [{ gameId: 2002, createdAt: now - 10_000 }, { gameId: 2001, createdAt: now - 300_000 }];

  const fn = compile(gameplay_source, ["selectPlayerTab", "probeOverviewHead", "overviewHeadProbeKey"], {
    state,
    document: doc,
    window: { reportFlowDiagnostic: () => {} },
    Date: { now: () => now },
    tabGroup: (t) => (t.region === "kr" ? "kr" : "players"),
    riotTab: (t) => t.region === "kr",
    tabServerID: (t) => t.serverId || "",
    tabReady: () => true,
    activeTab: () => state.tabs.find((t) => t.key === state.activeTabs[state.activeGroup]),
    cancelHistoryRecovery: () => {},
    cancelAdvancedMatchSearch: () => {},
    savePlayerScroll: () => {},
    renderPlayerTabs: () => {},
    renderOverview: () => {},
    scheduleDirtyOverview: () => {},
    loadOverview: () => { assert.fail("已有缓存时切回不得重新走全量 loadOverview"); },
    historyServiceState: () => "",
    overviewContainer: (t) => (t === cn_tab ? container : null),
    computeOverviewStreak: () => null,
    flushOverviewBatch: (tab, kinds, reason) => {
      batch_flushes.push({ key: tab.key, kinds, reason });
      // 模拟局部插入新对局时若未恢复滚动可能出现偏移
      scroller.scrollTop = 420;
      return true;
    },
    renderFilteredMatchView: (tab) => {
      batch_flushes.push({ key: tab.key, kinds: ["matches"], reason: "filtered" });
    },
    api: async (url, init) => {
      const body = JSON.parse(init.body);
      api_calls.push({ url, body, at: now });
      if (body.region === "kr") {
        return {
          headScope: "full",
          player: { playerRef: "ref-kr-1", region: "kr", gameName: "Faker", tagLine: "KR1" },
          matches: next_kr_matches,
          overall: { games: 11, winRate: 63.6 },
        };
      }
      return {
        headScope: "full",
        player: { playerRef: "ref-cn-1", serverId: "HN1", gameName: "队友A" },
        matches: next_cn_matches,
        overall: { games: 11, winRate: 54.5 },
        ranks: [{ queueType: "RANKED_SOLO_5x5", tier: "PLATINUM", division: "IV" }],
      };
    },
  });

  try {
    // 1) 切回缓存 4 分钟的国服玩家页签 -> 立即后台查新、插入新对局 1002、更新汇总卡片、loading 始终 false、scrollTop 不变
    fn.selectPlayerTab("player-cn-1");
    await flush_microtasks();
    assert.equal(api_calls.length, 1, "切回已缓存玩家页签必须后台触发一次查新");
    assert.equal(api_calls[0].url, "/api/gameplay/history-head");
    assert.equal(api_calls[0].body.freshHistory, true);
    assert.equal(cn_tab.data.matches[0].gameId, 1002, "必须将新对局原地插入顶部");
    assert.equal(cn_tab.data.matches.length, 2, "不能清空旧对局列表");
    assert.equal(cn_tab.data.overall.games, 11, "必须同步更新汇总卡片数据");
    assert.equal(cn_tab.data.ranks[0].tier, "PLATINUM", "必须同步更新段位卡片数据");
    assert.equal(loading_seen_true, false, "无感查新期间绝不能置 tab.loading=true");
    assert.equal(scroller.scrollTop, 420, "插入新对局不得改变滚动位置");
    assert.ok(batch_flushes.some((f) => f.key === "player-cn-1" && f.kinds.includes("career") && f.kinds.includes("matches")));

    // 2) 15 秒内再次切回同一玩家 -> 不得发起第二次请求
    now += 10_000;
    fn.selectPlayerTab("player-cn-1");
    await flush_microtasks();
    assert.equal(api_calls.length, 1, "同一玩家 15 秒内重复切回不得发第二次请求");

    // 3) 超过 15 秒再次切回 -> 允许再次查新
    now += 6_000;
    fn.selectPlayerTab("player-cn-1");
    await flush_microtasks();
    assert.equal(api_calls.length, 2, "超过 15 秒后切回可再次后台查新");

    // 4) 外服玩家页签同样覆盖，并传递 region，且尊重外服 quotaRetry 保护
    fn.selectPlayerTab("player-kr-1");
    await flush_microtasks();
    assert.equal(api_calls.length, 3, "外服玩家切回必须同样后台查新");
    assert.equal(api_calls[2].body.region, "kr");
    assert.equal(kr_tab.data.matches[0].gameId, 2002);

    now += 20_000;
    kr_tab.quotaRetry = { retryAt: now + 30_000 };
    fn.selectPlayerTab("player-kr-1");
    await flush_microtasks();
    assert.equal(api_calls.length, 3, "外服处于额度退避时不得发起查新");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P5 + P8：战术页刷新保高度防跳顶、对位切换骨架占位、等待期禁用应用符文、四页签稳滚动、极小样本隐藏胜率
// ---------------------------------------------------------------------------

test("R343 P5-1 滚到底部连续 5 次选人变化：中间帧保高度不塌缩、滚动误差 <= 2px、对位换人用骨架不漏旧数据、等待期应用按钮禁用、换自己英雄才清空", async () => {
  const gameplay_source = read_web("gameplay.js");
  const tactics_factory = load_tactics_factory();
  const dom = new JSDOM('<div id="app-scroll"><div id="live-content"></div></div>', { url: "http://127.0.0.1/" });
  const win = dom.window;
  const doc = win.document;
  const scroller = doc.getElementById("app-scroll");
  const live_content = doc.getElementById("live-content");

  // 模拟真实浏览器的滚动高度约束：高度骤减时会强制把 scrollTop 截断到 maxScrollTop
  const estimate_height = (root) => {
    const sections = root.querySelectorAll("[data-tactics-section]").length;
    const skeleton_sections = root.querySelectorAll("[data-tactics-section].is-tactics-skeleton").length;
    const empty_only = root.querySelectorAll(".tactics-empty-copy, [data-tactics-empty]").length;
    // 每个完整板块或完整结构骨架约占 220px；短空提示卡只有 90px
    return sections * 220 + (skeleton_sections > 0 ? 0 : 0) + (sections === 0 && empty_only ? 90 : 0);
  };
  let cur_scroll_top = 0;
  Object.defineProperty(scroller, "scrollTop", {
    configurable: true,
    get: () => cur_scroll_top,
    set: (v) => {
      const max_scroll = Math.max(0, estimate_height(live_content) - 400);
      cur_scroll_top = Math.max(0, Math.min(max_scroll, Number(v) || 0));
    },
  });
  const clamp_browser_scroll = () => {
    const max_scroll = Math.max(0, estimate_height(live_content) - 400);
    if (cur_scroll_top > max_scroll) cur_scroll_top = max_scroll;
  };

  let game = make_rift_game();
  const state = {
    destroyed: false,
    section: "live",
    recommendationTab: "tactics",
    recommendationTabTouched: true,
    liveGameGeneration: 1,
    live: game,
    liveCardStylesReady: true,
    beacon: { phase: "ChampSelect", active: true, acked: true },
    summonerKeys: { keys: ["D", "F"], mode: "fixed", flashSlot: 0 },
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };

  const pending_requests = [];
  const tactics_mod = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => ({ 222: "金克丝", 412: "锤石", 110: "韦鲁斯", 119: "德莱文", 64: "盲僧", 103: "阿狸", 157: "亚索", 81: "伊泽瑞尔" }[id] || `英雄${id}`),
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-champion="${id}" alt="${escapeHTML(name)}"></span>`,
    renderItemIcon: (id) => `<span class="item-option-button" data-item-id="${id}">${id}</span>`,
    renderRuneSpellIcons: (cfg) => `<span data-spells="${cfg.spell1Id}-${cfg.spell2Id}"></span>`,
    assetIcon: (p, n) => `<span class="game-icon"><img src="${escapeHTML(p)}" alt="${escapeHTML(n)}"></span>`,
    showToast: () => {},
    renderLive: () => { render_cycle(); },
    api: (url) => new Promise((resolve, reject) => { pending_requests.push({ url, resolve, reject }); }),
  });

  const live_api = compile(gameplay_source, ["updateLivePanels", "liveBodyChrome", "captureLiveScroll", "restoreLiveScroll", "stampLiveRows", "preserveLiveImages", "patchLiveRosterPanel"], {
    document: doc,
    nodes: { liveContent: live_content },
    globalThis: { deepLegendsLiveTactics: tactics_mod, deepLegendsSpecialistRunes: null },
    recordLiveRenderRebuild: () => {},
    bindLivePanelScope: () => {},
    bindLiveContent: () => {},
    applyRenderedMetricStyles: () => {},
    prepareImages: () => {},
  });

  const build_markup = () => {
    const html = tactics_mod.render(state.live);
    return `<div data-live-notice="squad"></div><section class="recommendation-area"><div data-live-notice="data"></div><div class="recommendation-tab-row"><div class="recommendation-tabs"><button data-recommendation-tab="runes">符文</button><button data-recommendation-tab="tactics" class="is-active">战术</button><button data-recommendation-tab="insight">详情</button><button data-recommendation-tab="build">出装与技能</button></div><div data-lane-matchup-slot></div><div data-live-notice="roster"></div></div><div id="recommendation-panel-runes" class="recommendation-panel" hidden>runes</div><div id="recommendation-panel-tactics" class="recommendation-panel">${html}</div><div id="recommendation-panel-insight" class="recommendation-panel" hidden>insight</div><div id="recommendation-panel-build" class="recommendation-panel" hidden>build</div></section>`;
  };
  const render_cycle = () => {
    const markup = build_markup();
    if (!live_content.querySelector("[data-live-body]")) {
      const body = doc.createElement("div");
      body.setAttribute("data-live-body", "");
      body.innerHTML = markup;
      live_content.replaceChildren(body);
      live_api.stampLiveRows(live_content);
    } else {
      live_api.updateLivePanels(markup);
    }
    clamp_browser_scroll();
  };

  try {
    // 初始加载完整战术页（6 个板块 -> 约 1320px）
    render_cycle();
    for (const req of pending_requests.splice(0)) {
      if (req.url.includes("/api/gameplay/tactics")) req.resolve(make_tactics_payload());
      else req.resolve({ position: "adc", recommendations: [{ championId: 222, championName: "金克丝", winRate: 53, counterDelta: 2.5, games: 1000 }], teamAnalysis: make_tactics_payload().teamAnalysis });
    }
    await flush_microtasks();
    const initial_height = estimate_height(live_content);
    assert.ok(initial_height >= 1200, `初始战术页高度应 >= 1200，实际 ${initial_height}`);

    // 滚到底部
    const target_scroll = initial_height - 400;
    scroller.scrollTop = target_scroll;
    assert.equal(scroller.scrollTop, target_scroll);

    // 连续模拟 5 次选人阵容变化（第 1~3 次非对位英雄变化，第 4 次敌方辅助锁定且请求失败，第 5 次对位英雄从韦鲁斯换成德莱文）
    const changes = [
      () => { state.live = { ...state.live, players: [...state.live.players, { cellId: 2, isAlly: true, teamId: 100, position: "middle", championId: 103, championLocked: true, championName: "阿狸" }] }; },
      () => { state.live = { ...state.live, players: [...state.live.players, { cellId: 7, isAlly: false, teamId: 200, position: "middle", championId: 157, championLocked: true, championName: "亚索" }] }; },
      () => { state.live = { ...state.live, players: [...state.live.players, { cellId: 3, isAlly: true, teamId: 100, position: "top", championId: 86, championLocked: true, championName: "盖伦" }] }; },
      () => { state.live = { ...state.live, players: [...state.live.players, { cellId: 8, isAlly: false, teamId: 200, position: "utility", championId: 117, championLocked: true, championName: "璐璐" }] }; },
      () => {
        state.live = {
          ...state.live,
          players: state.live.players.map((p) => (p.cellId === 5 ? { ...p, championId: 119, championName: "德莱文" } : p)),
        };
      },
    ];

    for (let i = 0; i < changes.length; i += 1) {
      changes[i]();
      render_cycle();

      const mid_height = estimate_height(live_content);
      assert.ok(mid_height >= initial_height - 220, `第 ${i + 1} 次选人变化中间帧高度骤减：${mid_height} vs ${initial_height}`);
      assert.ok(Math.abs(scroller.scrollTop - target_scroll) <= 2, `第 ${i + 1} 次变化等待期滚动位置跳动：${scroller.scrollTop} vs ${target_scroll}`);
      const apply_btn = live_content.querySelector("[data-tactics-apply-runes]");
      assert.ok(apply_btn, `第 ${i + 1} 次变化等待期仍应保留应用按钮占位`);
      assert.equal(apply_btn.disabled, true, `第 ${i + 1} 次变化等待新数据期间「应用此符文」必须禁用`);

      if (i === 4) {
        // 第 5 次：对位英雄换成了德莱文，绝不能把韦鲁斯的旧数据当成德莱文展示，且 0 内联 style
        const matchup_panel = live_content.querySelector("#recommendation-panel-tactics");
        assert.doesNotMatch(matchup_panel.innerHTML, /\sstyle=/, "骨架占位绝不能使用内联 style=");
        assert.equal(matchup_panel.textContent.includes("穿刺之箭"), false, "对位换人后不得把旧对位技能（穿刺之箭）当新对位展示");
        assert.equal(matchup_panel.textContent.includes("53.6%"), false, "对位换人后不得把旧对位胜率当新对位展示");
        assert.ok(matchup_panel.querySelector("[data-tactics-section='matchup'].is-tactics-skeleton"), "对位换人后对位区域必须用骨架占位");
      }

      // 兑现或拒绝本轮请求
      const batch = pending_requests.splice(0);
      for (const req of batch) {
        if (i === 3) {
          req.reject(new Error("timeout"));
        } else if (req.url.includes("/api/gameplay/tactics")) {
          const enemy_id = i === 4 ? 119 : 110;
          req.resolve(make_tactics_payload({
            enemyChampionId: enemy_id,
            matchup: { enemyChampionId: enemy_id, winRate: i === 4 ? 49.2 : 54.1 },
            enemyAbilities: i === 4
              ? [{ slot: "Q", name: "旋转飞斧", iconPath: "/lol-game-data/assets/v1/q2.png", cooldowns: [12, 11, 10, 9, 8] }]
              : make_tactics_payload().enemyAbilities,
          }));
        } else {
          req.resolve({ position: "adc", recommendations: [{ championId: 222, championName: "金克丝", winRate: 53, counterDelta: 2.5, games: 1000 }], teamAnalysis: make_tactics_payload().teamAnalysis });
        }
      }
      await flush_microtasks();
      assert.ok(Math.abs(scroller.scrollTop - target_scroll) <= 2, `第 ${i + 1} 次变化响应后滚动位置误差必须 <= 2px`);
    }

    // 换自己的英雄（金克丝 -> 伊泽瑞尔）时必须清空旧战术缓存与内容
    state.live = {
      ...state.live,
      players: state.live.players.map((p) => (p.isCurrent ? { ...p, championId: 81, championPickIntent: 81, championName: "伊泽瑞尔" } : p)),
    };
    render_cycle();
    assert.equal(live_content.textContent.includes("旋转飞斧"), false, "换自己的英雄后必须清空旧战术内容");
  } finally {
    dom.window.close();
  }
});

test("R343 P5-2 + P8 战术页极小样本（hideRates / winRate<=0&pickRate<=0 / 个位数场次）不显示胜率 0% 或个位数场次胜率", () => {
  const tactics_factory = load_tactics_factory();
  const game = make_rift_game();
  const state = { destroyed: false, recommendationTab: "tactics", liveGameGeneration: 1, live: game, tacticsCache: new Map(), draftCoachCache: new Map() };
  const mod = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => `英雄${id}`,
    iconFigure: (_k, id) => `<span data-id="${id}"></span>`,
    renderItemIcon: (id) => `<span data-item="${id}"></span>`,
    renderRuneSpellIcons: (cfg) => `<span data-spells="${cfg.spell1Id}-${cfg.spell2Id}"></span>`,
  });
  const payload = make_tactics_payload({
    matchup: {
      skillWinRate: 0,
      skillPickRate: 0,
      skillGames: 4,
      skillHideRates: true,
      summonerSpells: [{ spellIds: [4, 21], winRate: 100, pickRate: 14.3, games: 1, hideRates: true }],
      runePage: { ...make_tactics_payload().matchup.runePage, winRate: 100, pickRate: 14.3, games: 1, hideRates: true },
    },
  });
  // 写入对应签名缓存
  const html_before = mod.render(game);
  assert.ok(typeof html_before === "string");
  const sig = "222|110|adc|222,412|64,110|emerald_plus";
  state.tacticsCache.set(sig, payload);
  const html = mod.render(game);
  assert.doesNotMatch(html, /胜率\s*0%/, "不得显示胜率 0%");
  assert.doesNotMatch(html, /胜率\s*100%/, "不得显示个位数场次 100% 胜率");
  assert.doesNotMatch(html, /100%\s*·\s*1\s*场/, "不得显示 100% · 1 场");
});

// ---------------------------------------------------------------------------
// P7：四处统一闪现排序 + deep-legends:summoner-keys-changed 即时刷新 + 未同步提示
// ---------------------------------------------------------------------------

test("R343 P7-1 reorderFlashSpellsForSettings 覆盖 fixed / pair / 39->32 / 显式 9 项不回退 other / 非 9 项查 other", () => {
  const gameplay_source = read_web("gameplay.js");
  const api = compile(gameplay_source, ["reorderFlashSpellsForSettings", "resolveFlashSlotForSettings"], {
    state: { summonerKeys: null },
  });

  // 1) fixed 模式（含兼容无 mode 旧文件）
  assert.deepEqual(api.reorderFlashSpellsForSettings([14, 4], { flashSlot: 0 }), [4, 14]);
  assert.deepEqual(api.reorderFlashSpellsForSettings([4, 14], { mode: "fixed", flashSlot: 1 }), [14, 4]);
  assert.deepEqual(api.reorderFlashSpellsForSettings([14, 4], { mode: "fixed", flashSlot: null }), [14, 4]);

  // 2) pair 模式：显式 9 项 [14,12,7,21,1,3,6,11,32] + 39 归一 32 + 未设显式项不回退 other + 非 9 项查 other
  const pair_settings = {
    mode: "pair",
    flashSlot: 1, // pair 模式下不得误用 fixed 的 flashSlot
    pairSlots: { "14": 0, "12": 1, "32": 0, "other": 1 },
  };
  assert.deepEqual(api.reorderFlashSpellsForSettings([14, 4], pair_settings), [4, 14], "点燃+闪现应按 pairSlots['14']=0 排 D 闪");
  assert.deepEqual(api.reorderFlashSpellsForSettings([4, 12], pair_settings), [12, 4], "传送+闪现应按 pairSlots['12']=1 排 F 闪");
  assert.deepEqual(api.reorderFlashSpellsForSettings([39, 4], pair_settings), [4, 39], "雪球 39 应归一查 '32' 并保留原 ID 39");
  assert.deepEqual(api.reorderFlashSpellsForSettings([4, 7], pair_settings), [4, 7], "治疗 7 属显式 9 项但未设置，应按推荐保持原序，不得回退 other");
  assert.deepEqual(api.reorderFlashSpellsForSettings([7, 4], pair_settings), [7, 4], "治疗 7 未设置，原序 [7,4] 保持不变");
  assert.deepEqual(api.reorderFlashSpellsForSettings([4, 13], pair_settings), [13, 4], "清晰术 13 非显式 9 项，应查 other=1 排 F 闪");
  assert.deepEqual(api.reorderFlashSpellsForSettings([14, 12], pair_settings), [14, 12], "不含闪现的组合保持原序");
});

test("R343 P7-2 战术/OPGG/绝活哥/职业选手四处显示与应用统一遵循排序规则，改设置立即刷新且未同步清晰提示", async () => {
  const gameplay_source = read_web("gameplay.js");
  const tactics_factory = load_tactics_factory();
  const state = {
    destroyed: false,
    section: "live",
    recommendationTab: "runes",
    runeSourceTab: "opgg",
    selectedRecommendation: "opgg",
    applyRuneSpells: true,
    summonerKeys: { keys: ["D", "F"], mode: "fixed", flashSlot: 0 },
    summonerSpells: { spells: [{ id: 4, name: "闪现" }, { id: 14, name: "点燃" }, { id: 12, name: "传送" }, { id: 21, name: "屏障" }] },
    live: make_rift_game(),
    liveGameGeneration: 1,
    tacticsCache: new Map(),
  };

  const toasts = [];
  const applied_payloads = [];
  const fn = compile(gameplay_source, ["reorderFlashSpellsForSettings", "resolveFlashSlotForSettings", "recommendedRuneSpellIDs", "renderRuneSpellPair", "renderRuneSpellIcons", "applyRunes"], {
    state,
    escapeHTML,
    liveRecommendationsFor: () => ({ build: { spellOptions: [{ ids: [14, 4] }] } }),
    renderSummonerSpellIcon: (id) => `<i data-spell="${id}"></i>`,
    selectedRuneRecommendation: () => state._selected,
    liveRecommendationChampionId: () => 222,
    showToast: (msg) => toasts.push(msg),
    api: async (_url, init) => {
      applied_payloads.push(JSON.parse(init.body));
      return { applied: true, spellApplied: false, spellNotice: "召唤师技能未能同步" };
    },
  });

  const tactics_mod = tactics_factory.create({
    state,
    escapeHTML,
    reorderFlashSpellsForSettings: fn.reorderFlashSpellsForSettings,
    livePositionValue: (v) => ({ bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => `英雄${id}`,
    iconFigure: (_k, id) => `<span data-id="${id}"></span>`,
    renderItemIcon: (id) => `<span data-item="${id}"></span>`,
    renderRuneSpellIcons: (cfg) => fn.renderRuneSpellIcons(cfg),
    showToast: (msg) => toasts.push(msg),
    api: async (_url, init) => {
      applied_payloads.push(JSON.parse(init.body));
      return { applied: true, spellApplied: false };
    },
  });

  const sig = "222|110|adc|222,412|64,110|emerald_plus";
  state.tacticsCache.set(sig, make_tactics_payload()); // 原始 spell1Id=21, spell2Id=4

  const extract_spell_order = (html) => [...html.matchAll(/data-spell="(\d+)"/g)].map((m) => Number(m[1]));

  const modes = [
    { name: "固定 D", settings: { keys: ["D", "F"], mode: "fixed", flashSlot: 0 }, opgg: [4, 14], spec: [4, 12], pro: [4, 14], tactics: [4, 21] },
    { name: "固定 F", settings: { keys: ["D", "F"], mode: "fixed", flashSlot: 1 }, opgg: [14, 4], spec: [12, 4], pro: [14, 4], tactics: [21, 4] },
    { name: "按搭配", settings: { keys: ["D", "F"], mode: "pair", pairSlots: { "14": 1, "12": 0, "21": 0 } }, opgg: [14, 4], spec: [4, 12], pro: [14, 4], tactics: [4, 21] },
  ];

  for (const m of modes) {
    state.summonerKeys = m.settings;
    // OPGG
    assert.deepEqual(fn.recommendedRuneSpellIDs(state.live, { sourceLabel: "OPGG" }), m.opgg, `${m.name} OPGG 应用顺序`);
    assert.deepEqual(extract_spell_order(fn.renderRuneSpellPair([14, 4])), m.opgg, `${m.name} OPGG 显示顺序`);
    // 绝活哥
    assert.deepEqual(fn.recommendedRuneSpellIDs(state.live, { sourceLabel: "绝活哥", spell1Id: 12, spell2Id: 4 }), m.spec, `${m.name} 绝活哥 应用顺序`);
    assert.deepEqual(extract_spell_order(fn.renderRuneSpellIcons({ spell1Id: 12, spell2Id: 4, primaryStyleId: 8000 })), m.spec, `${m.name} 绝活哥 显示顺序`);
    // 职业选手
    assert.deepEqual(fn.recommendedRuneSpellIDs(state.live, { sourceLabel: "职业选手", spell1Id: 4, spell2Id: 14 }), m.pro, `${m.name} 职业选手 应用顺序`);
    assert.deepEqual(extract_spell_order(fn.renderRuneSpellIcons({ spell1Id: 4, spell2Id: 14, primaryStyleId: 8000 })), m.pro, `${m.name} 职业选手 显示顺序`);
    // 战术页（显示 + 应用）
    const tactics_html = tactics_mod.render(state.live);
    assert.deepEqual(extract_spell_order(tactics_html).slice(0, 2), m.tactics, `${m.name} 战术页对位技能显示顺序`);
    const btn = { dataset: { tacticsApplyRunes: sig }, disabled: false, textContent: "应用此符文" };
    await tactics_mod.applyTacticsRunes(btn, state.live);
    const last_tactics = applied_payloads.at(-1);
    assert.deepEqual([last_tactics.spell1Id, last_tactics.spell2Id], m.tactics, `${m.name} 战术页应用提交顺序`);
  }

  // 应用未同步反馈提示
  state._selected = { sourceLabel: "OPGG", championId: 222, primaryStyleId: 8000, subStyleId: 8200, selectedPerkIds: [8008, 9101, 9103, 8014, 8234, 8236, 5005, 5008, 5001] };
  await fn.applyRunes({ currentTarget: { disabled: false, textContent: "应用所选符文" } });
  assert.ok(toasts.some((msg) => msg.includes("召唤师技能未能同步")), "召唤师技能未同步时必须通过 toast 提示用户");

  // 确认 gameplay.js 监听 deep-legends:summoner-keys-changed 并立即更新 state.summonerKeys 与重绘
  assert.match(gameplay_source, /deep-legends:summoner-keys-changed/, "gameplay.js 必须监听 deep-legends:summoner-keys-changed 事件");
});

// ---------------------------------------------------------------------------
// P10-3：champselect-latency 计时起点改为选定/切换英雄的瞬间
// ---------------------------------------------------------------------------

test("R343 P10-3 选人阶段停留 150 秒后再选/切换英雄，champselect-latency 从选定瞬间计时，绝不上报 > 120s", () => {
  const gameplay_source = read_web("gameplay.js");
  let perf_now = 1_000;
  let date_now = 1_700_000_000_000;
  const posted = [];
  const state = {
    destroyed: false,
    beacon: { phase: "ChampSelect" },
    liveExpectedGameId: 9001,
    liveGameGeneration: 1,
    live: {
      phase: "ChampSelect",
      gameId: 9001,
      players: [
        { cellId: 0, isCurrent: true, championId: 0, championPickIntent: 0, championLocked: false },
        { cellId: 5, isCurrent: false, championId: 0, championPickIntent: 0, championLocked: false },
      ],
    },
  };

  const fn = compile(gameplay_source, ["noteChampSelectLatency", "noteChampSelectReady", "applyChampSelectLite", "mergeChampSelectFields"], {
    state,
    connected: () => true,
    normalizeLiveGameId: (v) => Number(v) || 0,
    livePositionDisplay: (v) => v || "",
    livePositionValue: (v) => v || "",
    championDisplayName: (id) => `英雄${id}`,
    liveRecommendationTarget: (d) => {
      const self = (d?.players || []).find((p) => p.isCurrent);
      const cid = Number(self?.championId || self?.championPickIntent || 0);
      return cid > 0 ? { key: `${cid}:mid`, championId: cid } : null;
    },
    resetRecommendationTabsOnChampionChange: () => {},
    scheduleChampSelectLoads: () => {},
    renderLive: () => {},
    ensureFastClientRecommendation: () => {},
    performance: { now: () => perf_now },
    Date: { now: () => date_now },
    fetch: async (_url, init) => {
      posted.push(JSON.parse(init.body));
      return { ok: true, status: 204 };
    },
  });

  // t = 0s：刚进选人，未选英雄
  fn.applyChampSelectLite({
    gameId: 9001,
    version: 1,
    eventAtMs: date_now,
    localPlayerCellId: 0,
    cells: [
      { cellId: 0, championId: 0, pickIntent: 0, locked: false },
      { cellId: 5, championId: 0, pickIntent: 0, locked: false },
    ],
  });
  assert.equal(posted.length, 0, "未选英雄前不得上报选人推荐延迟");

  // 经过 150 秒（> 120s），用户选定亚索（157），且故意传入旧 eventAtMs
  perf_now += 150_000;
  date_now += 150_000;
  fn.applyChampSelectLite({
    gameId: 9001,
    version: 2,
    eventAtMs: date_now - 150_000,
    localPlayerCellId: 0,
    cells: [
      { cellId: 0, championId: 157, pickIntent: 157, locked: true },
      { cellId: 5, championId: 0, pickIntent: 0, locked: false },
    ],
  });
  assert.ok(posted.length >= 1, "选定英雄后应上报延迟");
  assert.ok(posted.every((p) => p.durationMs >= 0 && p.durationMs < 1000), `选定英雄瞬间的耗时应接近 0ms，实际 ${JSON.stringify(posted)}`);

  // 选定后 300ms 推荐就绪
  perf_now += 300;
  date_now += 300;
  fn.noteChampSelectReady("build_ready", true);
  assert.equal(posted.at(-1).stage, "build_ready");
  assert.equal(posted.at(-1).durationMs, 300);

  // 再过 130 秒（累计距上次选英雄 > 120s），敌方选人导致 version=3，但我方英雄未变
  perf_now += 130_000;
  date_now += 130_000;
  const count_before = posted.length;
  fn.applyChampSelectLite({
    gameId: 9001,
    version: 3,
    eventAtMs: date_now,
    localPlayerCellId: 0,
    cells: [
      { cellId: 0, championId: 157, pickIntent: 157, locked: true },
      { cellId: 5, championId: 103, pickIntent: 103, locked: true },
    ],
  });
  fn.noteChampSelectReady("build_ready", true);
  assert.equal(posted.length, count_before, "敌方选人但我方英雄未变时不得重报超 120s 的延迟");

  // 切换我方英雄到阿狸（103），从切换瞬间重新开始计时
  perf_now += 500;
  date_now += 500;
  fn.applyChampSelectLite({
    gameId: 9001,
    version: 4,
    eventAtMs: date_now,
    localPlayerCellId: 0,
    cells: [
      { cellId: 0, championId: 103, pickIntent: 103, locked: false },
      { cellId: 5, championId: 103, pickIntent: 103, locked: true },
    ],
  });
  perf_now += 240;
  fn.noteChampSelectReady("build_ready", true);
  assert.equal(posted.at(-1).stage, "build_ready");
  assert.equal(posted.at(-1).durationMs, 240, "切换英雄后必须从切换瞬间重新计时");
  assert.ok(posted.every((p) => p.durationMs <= 120000), "任何上报绝不能超过 120000ms");
});

// ---------------------------------------------------------------------------
// P11-3：对局中好友游戏时长与总览「已进行」窗口可见时每秒更新，隐藏才暂停
// ---------------------------------------------------------------------------

test("R343 P11-3 对局中窗口可见时 friends.js 与 gameplay.js 每秒更新时长，仅窗口隐藏时暂停", async () => {
  // 1) friends.js：data-in-game 且可见时保持 tickTimer 运行并每秒更新；hidden 才暂停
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
  let seq = 0;
  w.setInterval = (fn, ms) => { const id = ++seq; intervals.set(id, { fn, ms }); return id; };
  w.clearInterval = (id) => { intervals.delete(id); };
  w.deepLegendsRuntime = { escapeHTML };
  w.fetch = async () => ({
    ok: true,
    json: async () => ({
      groups: [{ id: 1, name: "默认分组" }],
      friends: [{ playerRef: "f1", gameName: "队友", tagLine: "1", groupId: 1, availability: "dnd", gameStatus: "inGame", queueLabel: "排位赛", championName: "盲僧", gameStartedAt: now - 60_000 }],
    }),
  });
  try {
    w.eval(read_web("friends.js"));
    w.dispatchEvent(new w.CustomEvent("deep-legends:status", { detail: { connected: true } }));
    await flush_microtasks();
    doc.getElementById("friends-toggle").click();
    await flush_microtasks();

    // 进入 data-in-game 且窗口可见 -> 定时器保持运行，推进 1 秒应更新为 1:01
    doc.documentElement.setAttribute("data-in-game", "");
    await flush_microtasks();
    assert.equal(intervals.size, 1, "对局中窗口可见时好友时长定时器必须继续运行");
    now += 1_000;
    [...intervals.values()][0].fn();
    assert.equal(doc.querySelector("[data-started]").textContent, "1:01");

    // 窗口隐藏 -> 暂停定时器；恢复可见 -> 立即补刷并重启
    hidden_flag = true;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    assert.equal(intervals.size, 0, "窗口隐藏时必须暂停好友时长定时器");
    now += 15_000;
    hidden_flag = false;
    doc.dispatchEvent(new w.Event("visibilitychange"));
    assert.equal(doc.querySelector("[data-started]").textContent, "1:16");
    assert.equal(intervals.size, 1);
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }

  // 2) gameplay.js playerDurationTimer：data-in-game 且可见在 overview 页每秒更新，隐藏或离开 overview 暂停
  const gameplay_source = read_web("gameplay.js");
  const timer_start = gameplay_source.indexOf("const playerDurationTimer = setInterval(() => {");
  const timer_end = gameplay_source.indexOf("}, 1_000);", timer_start);
  const timer_block = gameplay_source.slice(timer_start, timer_end + 10);
  let tick_cb = null;
  let query_calls = 0;
  let t_now = 200_000;
  const start_node = { dataset: { playerGameStart: String(200_000 - 60_000) }, textContent: "" };
  const live_node = { dataset: { currentGameStart: new Date(200_000 - 120_000).toISOString() }, textContent: "" };
  const doc_mock = {
    hidden: false,
    documentElement: { hasAttribute: (name) => name === "data-in-game" },
    querySelectorAll: (sel) => {
      query_calls += 1;
      if (sel === "[data-player-game-start]") return [start_node];
      if (sel === "[data-current-game-start]") return [live_node];
      return [];
    },
  };
  const st = { section: "overview" };
  vm.runInNewContext(timer_block, {
    setInterval: (fn) => { tick_cb = fn; return 1; },
    document: doc_mock,
    state: st,
    Date: { now: () => t_now, parse: Date.parse },
    friendGameDuration: (ts) => `已进行 ${Math.floor((t_now - ts) / 1000)}s`,
  });

  // data-in-game=true 且窗口可见在总览页 -> 必须每秒更新
  t_now += 1_000;
  tick_cb();
  assert.equal(query_calls, 2, "对局中窗口可见且在总览页时必须更新时长");
  assert.equal(start_node.textContent, "已进行 61s");
  assert.equal(live_node.textContent, "已进行 2:01");

  // 窗口隐藏 -> 早退
  query_calls = 0;
  doc_mock.hidden = true;
  tick_cb();
  assert.equal(query_calls, 0);

  // 非总览页 -> 早退
  doc_mock.hidden = false;
  st.section = "live";
  tick_cb();
  assert.equal(query_calls, 0);
});

test("R343 P5-3 四页签（runes/tactics/insight/build）自动刷新与整页重建均保持 #app-scroll 滚动位置误差 <= 2px", () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div id="live-content"></div></div>', { url: "http://127.0.0.1/" });
  const doc = dom.window.document;
  const scroller = doc.getElementById("app-scroll");
  const live_content = doc.getElementById("live-content");
  scroller.scrollTop = 360;

  let current_tab = "runes";
  let version = 1;
  const build_html = () => `<div data-live-notice="squad">${version === 3 ? "<p>notice</p>" : ""}</div><section class="recommendation-area"><div data-live-notice="data"></div><div class="recommendation-tab-row"><div class="recommendation-tabs"><button data-recommendation-tab="runes">符文</button><button data-recommendation-tab="tactics">战术</button><button data-recommendation-tab="insight">详情</button><button data-recommendation-tab="build">出装与技能</button></div><div data-lane-matchup-slot></div><div data-live-notice="roster"></div></div><div id="recommendation-panel-runes" class="recommendation-panel" ${current_tab !== "runes" ? "hidden" : ""}>runes-v${version}</div><div id="recommendation-panel-tactics" class="recommendation-panel" ${current_tab !== "tactics" ? "hidden" : ""}>tactics-v${version}</div><div id="recommendation-panel-insight" class="recommendation-panel" ${current_tab !== "insight" ? "hidden" : ""}>insight-v${version}</div><div id="recommendation-panel-build" class="recommendation-panel" ${current_tab !== "build" ? "hidden" : ""}>build-v${version}</div></section>`;

  const state = {
    destroyed: false,
    section: "live",
    liveCardStylesReady: true,
    live: { available: true, phase: "ChampSelect", players: [] },
    beacon: { phase: "ChampSelect" },
  };
  const api = compile(gameplay_source, ["renderLive", "updateLivePanels", "liveBodyChrome", "captureLiveScroll", "restoreLiveScroll", "stampLiveRows", "preserveLiveImages", "patchLiveRosterPanel"], {
    state,
    document: doc,
    nodes: { liveContent: live_content, liveRefresh: null },
    globalThis: { deepLegendsLiveTactics: null, deepLegendsSpecialistRunes: null },
    connected: () => true,
    liveRenderTriggerLabel: (s) => s,
    renderLiveRefreshStatus: () => "",
    renderSessionSummary: () => {},
    liveRecommendationMarkup: () => build_html(),
    recordLiveRenderRebuild: () => {},
    bindLivePanelScope: () => {},
    bindLiveContent: () => {},
    applyRenderedMetricStyles: () => {},
    prepareImages: () => {},
  });

  try {
    api.renderLive("init");
    for (const tab of ["runes", "tactics", "insight", "build"]) {
      current_tab = tab;
      scroller.scrollTop = 360;
      version += 1;
      // 模拟局部刷新中浏览器若归零 scrollTop 必须被恢复到 360
      const orig_replace = live_content.replaceChildren.bind(live_content);
      live_content.replaceChildren = (...args) => { scroller.scrollTop = 0; return orig_replace(...args); };
      api.renderLive("sse");
      assert.ok(Math.abs(scroller.scrollTop - 360) <= 2, `${tab} 页签自动刷新后滚动位置不得跳动`);
    }
  } finally {
    dom.window.close();
  }
});

test("R343 P4-2 关闭玩家页签后重新打开（后端返回 4 分钟缓存）自动后台无感查新并插入新对局", async () => {
  const gameplay_source = read_web("gameplay.js");
  const now = 1_700_000_000_000;
  const probes = [];
  const state = { destroyed: false, controllers: new Map(), settings: { matchCount: 20 }, tabs: [], overlay: [], lastCapabilities: [] };
  const reopened_tab = {
    key: "player-reopened",
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: "ref-reopened",
    serverId: "HN1",
    region: "",
    matchFilter: "all",
    overviewRequestToken: 0,
    openMatches: new Set(),
    matchDetailTabs: new Map(),
    data: null,
  };
  const fn = compile(gameplay_source, ["loadOverview"], {
    state,
    connected: () => true,
    riotTab: () => false,
    tabGroup: () => "players",
    tabReady: () => true,
    rerenderTab: () => {},
    cancelOverviewProgress: () => {},
    normalizedPagination: (p) => ({ begIndex: 0, count: (p.matches || []).length, hasMore: false, nextBegIndex: (p.matches || []).length }),
    acceptRankRecords: (_t, p) => p,
    mergeMatchLP: (_o, m) => m,
    ensureRankRecordFill: () => {},
    finishOverviewLoad: () => {},
    reportDeferredMatchesCard: () => {},
    computeOverviewStreak: () => null,
    syncOverviewSupplementRefs: () => {},
    rememberTabPlayerRef: () => {},
    playerLabel: (p) => p.gameName || "玩家",
    renderCapabilitySettings: () => {},
    loadMayhemRating: () => {},
    loadOPGGSeasonSummary: () => {},
    loadOverviewCurrentGame: () => {},
    historyRecoveryActive: () => false,
    requestOverviewWithReferenceRetry: async (_tab, body, req) => req(body, false),
    overviewHeadProbeKey: (t) => `HN1:${t.playerRef}`,
    probeOverviewHead: async (t, reason) => { probes.push({ key: t.key, reason }); return true; },
    api: async () => ({
      player: { playerRef: "ref-reopened", serverId: "HN1", gameName: "老友" },
      matches: [{ gameId: 3001, createdAt: now - 240_000 }],
      pagination: { begIndex: 0, count: 1, hasMore: false },
    }),
    Date: { now: () => now },
    AUTO_PAGE_DELAY_MS: 400,
    MAX_BROWSE_MATCHES: 1000,
  });

  const ok = await fn.loadOverview(reopened_tab);
  assert.equal(ok, true);
  assert.equal(reopened_tab.data.matches[0].gameId, 3001);
  assert.deepEqual(probes, [{ key: "player-reopened", reason: "head-probe" }], "重新打开拿到后端缓存后必须自动触发后台查新");
});

test("R343 P7-3 收到 deep-legends:summoner-keys-changed 后立即更新 state.summonerKeys 并重绘当前页面", () => {
  const gameplay_source = read_web("gameplay.js");
  const match = /const onSummonerKeysChanged\s*=[\s\S]*?window\.addEventListener\("deep-legends:summoner-keys-changed",\s*onSummonerKeysChanged\);/.exec(gameplay_source);
  assert.ok(match, "gameplay.js 必须注册 deep-legends:summoner-keys-changed 监听");
  const listeners = new Map();
  const renders = [];
  const state = { section: "live", summonerKeys: { keys: ["D", "F"], mode: "fixed", flashSlot: 0 } };
  vm.runInNewContext(match[0], {
    state,
    window: { addEventListener: (name, fn) => listeners.set(name, fn) },
    renderLive: (src) => renders.push(src),
    ensureSummonerKeys: () => {},
  });
  const handler = listeners.get("deep-legends:summoner-keys-changed");
  assert.equal(typeof handler, "function");
  handler({ detail: { keys: ["D", "F"], mode: "pair", pairSlots: { "14": 1 } } });
  assert.equal(state.summonerKeys.mode, "pair");
  assert.equal(state.summonerKeys.pairSlots["14"], 1);
  assert.deepEqual(renders, ["settings"]);
});

