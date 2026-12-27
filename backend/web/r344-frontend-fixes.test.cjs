"use strict";

// R344 T04（P1 / P2 / P6 / P7 / P8 / P9）前端修复复现与回归验收测试
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { compile } = require("./r188-harness.cjs");

const web_root = __dirname;
const read_web = (name) => fs.readFileSync(path.join(web_root, name), "utf8");
const flush_microtasks = async () => {
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((resolve) => setImmediate(resolve));
};

function make_match(id, extra = {}) {
  return {
    gameId: id,
    createdAt: 1_700_000_000_000 + id * 1000,
    ...extra,
  };
}

function make_match_range(from_id, to_id) {
  const list = [];
  for (let id = from_id; id >= to_id; id -= 1) {
    list.push(make_match(id));
  }
  return list;
}

// ---------------------------------------------------------------------------
// P1：后台查新只在收到完整概览（headScope === "full"）时更新统计和玩家信息
// ---------------------------------------------------------------------------

test("R344 P1 probeOverviewHead 收到非完整概览（外服残缺/国服 unchanged/兜底）绝不覆盖玩家名、近期排位与总计；仅 headScope==='full' 时更新且保护非空 displayName", async () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div class="overview-root"><section class="summoner-strip"></section><div class="overview-layout"><div class="match-list"></div></div></div></div>', { url: "http://127.0.0.1/" });
  const doc = dom.window.document;
  const container = doc.querySelector(".overview-root");
  let now = 1_700_000_000_000;
  let next_response = null;
  const batch_flushes = [];

  const create_tab = (overrides = {}) => ({
    key: "player-p1",
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: "ref-p1",
    serverId: "HN1",
    region: "",
    matchFilter: "all",
    overviewRequestToken: 1,
    loadedAt: now - 120_000,
    data: {
      player: {
        playerRef: "ref-p1",
        gameName: "Hide on bush",
        tagLine: "KR1",
        displayName: "Hide on bush#KR1",
      },
      matches: [make_match(2002), make_match(2001)],
      recentRanked: { games: 2, wins: 2, winRate: 100 },
      overall: { games: 2, wins: 2, winRate: 100 },
      ranks: [{ queueType: "RANKED_SOLO_5x5", tier: "CHALLENGER", division: "I" }],
      championStats: [{ championId: 103, games: 2 }],
    },
    ...overrides,
  });

  const state = {
    destroyed: false,
    section: "overview",
    activeGroup: "players",
    tabs: [],
    controllers: new Map(),
  };

  const fn = compile(gameplay_source, ["probeOverviewHead", "overviewHeadProbeKey"], {
    state,
    document: doc,
    window: { reportFlowDiagnostic: () => {} },
    Date: { now: () => now },
    riotTab: (t) => Boolean(t.region),
    tabServerID: (t) => t.serverId || "",
    tabReady: () => true,
    historyServiceState: () => "",
    overviewContainer: () => container,
    computeOverviewStreak: () => null,
    flushOverviewBatch: (tab, kinds, reason) => {
      batch_flushes.push({ key: tab.key, kinds: [...kinds], reason });
      return true;
    },
    renderFilteredMatchView: () => {},
    loadOverview: async () => true,
    api: async () => next_response,
  });

  try {
    // 场景 1：外服旧残缺结构（无 headScope，带空 player 与全 0 recentRanked / overall）
    const riot_tab = create_tab({ key: "kr-p1", region: "kr", serverId: "" });
    container._overviewViewTab = riot_tab;
    next_response = {
      player: { displayName: "", gameName: "", tagLine: "" },
      matches: [make_match(2003), make_match(2002)],
      recentRanked: { games: 0, wins: 0, winRate: 0 },
      overall: { games: 0, wins: 0, winRate: 0 },
      ranks: [],
    };
    await fn.probeOverviewHead(riot_tab, "head-probe");
    assert.equal(riot_tab.data.matches[0].gameId, 2003, "应追加外服新对局 2003");
    assert.equal(riot_tab.data.matches.length, 3);
    assert.equal(riot_tab.data.player.displayName, "Hide on bush#KR1", "残缺响应绝不能清空 displayName");
    assert.equal(riot_tab.data.recentRanked.games, 2, "残缺响应绝不能把 recentRanked 覆盖成 0");
    assert.equal(riot_tab.data.overall.games, 2, "残缺响应绝不能把 overall 覆盖成 0");

    // 场景 2：国服 unchanged=true、headScope="matches-only" 但页签比缓存旧（仍有新增对局）
    now += 20_000;
    const cn_unchanged_tab = create_tab({ key: "cn-unchanged" });
    container._overviewViewTab = cn_unchanged_tab;
    next_response = {
      headScope: "matches-only",
      unchanged: true,
      player: { displayName: "", gameName: "" },
      matches: [make_match(2003), make_match(2002)],
      recentRanked: { games: 0, wins: 0 },
      overall: { games: 0, wins: 0 },
    };
    await fn.probeOverviewHead(cn_unchanged_tab, "head-probe");
    assert.equal(cn_unchanged_tab.data.matches[0].gameId, 2003);
    assert.equal(cn_unchanged_tab.data.player.displayName, "Hide on bush#KR1", "国服 unchanged matches-only 绝不能清空玩家名");
    assert.equal(cn_unchanged_tab.data.recentRanked.games, 2, "国服 unchanged matches-only 绝不能把近期排位覆盖成 0");
    assert.equal(cn_unchanged_tab.data.overall.games, 2, "国服 unchanged matches-only 绝不能把总计覆盖成 0");

    // 场景 3：国服兜底分支 headScope="matches-only"（仅含 matches）
    now += 20_000;
    const cn_fallback_tab = create_tab({ key: "cn-fallback" });
    container._overviewViewTab = cn_fallback_tab;
    next_response = {
      headScope: "matches-only",
      matches: [make_match(2003), make_match(2002)],
    };
    await fn.probeOverviewHead(cn_fallback_tab, "head-probe");
    assert.equal(cn_fallback_tab.data.matches[0].gameId, 2003);
    assert.equal(cn_fallback_tab.data.player.displayName, "Hide on bush#KR1");
    assert.equal(cn_fallback_tab.data.recentRanked.games, 2);
    assert.equal(cn_fallback_tab.data.overall.games, 2);
    assert.equal(batch_flushes.at(-1).kinds.includes("identity"), false, "matches-only 不应触发 identity 重绘");

    // 场景 4：明确完整概览 headScope="full"，允许更新统计与玩家字段，同时保护已有非空 displayName 不被空串覆盖
    now += 20_000;
    const full_tab = create_tab({ key: "kr-full", region: "kr", serverId: "" });
    container._overviewViewTab = full_tab;
    next_response = {
      headScope: "full",
      player: { playerRef: "ref-p1", gameName: "Hide on bush", tagLine: "KR1", displayName: "" },
      matches: [make_match(2004), make_match(2003), make_match(2002)],
      recentRanked: { games: 3, wins: 3, winRate: 100 },
      overall: { games: 3, wins: 3, winRate: 100 },
      ranks: [{ queueType: "RANKED_SOLO_5x5", tier: "CHALLENGER", division: "I", leaguePoints: 1200 }],
    };
    await fn.probeOverviewHead(full_tab, "head-probe");
    assert.equal(full_tab.data.matches[0].gameId, 2004);
    assert.equal(full_tab.data.player.displayName, "Hide on bush#KR1", "即使 full 概览也不得用空串覆盖已有非空 displayName");
    assert.equal(full_tab.data.recentRanked.games, 3, "full 概览应更新 recentRanked");
    assert.equal(full_tab.data.overall.games, 3, "full 概览应更新 overall");
    assert.equal(full_tab.data.ranks[0].leaguePoints, 1200, "full 概览应更新 ranks");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P2：防断档拼接（replaceMatches 替换 + 无衔接点回退静默完整拉取）
// ---------------------------------------------------------------------------

test("R344 P2 probeOverviewHead 防断档：replaceMatches 无缝保留已翻旧页、新增 25 局不拼断档旧页、5 局无衔接点触发静默完整首页拉取", async () => {
  const gameplay_source = read_web("gameplay.js");
  const dom = new JSDOM('<div id="app-scroll"><div class="overview-root"><div class="match-list"></div></div></div>', { url: "http://127.0.0.1/" });
  const doc = dom.window.document;
  const container = doc.querySelector(".overview-root");
  let now = 1_700_000_000_000;
  let next_response = null;
  const full_reloads = [];

  const state = { destroyed: false, section: "overview", activeGroup: "players", tabs: [], controllers: new Map() };
  const fn = compile(gameplay_source, ["probeOverviewHead", "overviewHeadProbeKey"], {
    state,
    document: doc,
    window: { reportFlowDiagnostic: () => {} },
    Date: { now: () => now },
    riotTab: () => false,
    tabServerID: (t) => t.serverId || "",
    tabReady: () => true,
    historyServiceState: () => "",
    overviewContainer: () => container,
    computeOverviewStreak: () => null,
    flushOverviewBatch: () => true,
    renderFilteredMatchView: () => {},
    loadOverview: async (tab, force, append, manual, quiet) => {
      full_reloads.push({ key: tab.key, force, append, manual, quiet });
      return true;
    },
    api: async () => next_response,
  });

  const make_tab = (key, matches) => ({
    key,
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: `ref-${key}`,
    serverId: "HN1",
    region: "",
    matchFilter: "all",
    overviewRequestToken: 1,
    nextBegIndex: matches.length,
    loadedAt: now - 120_000,
    data: {
      player: { playerRef: `ref-${key}`, serverId: "HN1", displayName: "测试玩家" },
      matches,
      overall: { games: matches.length, winRate: 50 },
      pagination: { begIndex: 0, count: matches.length, hasMore: true },
    },
  });

  try {
    // 场景 1：用户已翻页有 1020..981（40 局），新增 8 局，后端返回 replaceMatches=true 的连续首页 1028..1009（20 局）
    const tab_replace_paged = make_tab("replace-paged", make_match_range(1020, 981));
    container._overviewViewTab = tab_replace_paged;
    next_response = {
      headScope: "full",
      replaceMatches: true,
      matches: make_match_range(1028, 1009),
      overall: { games: 20, winRate: 60 },
    };
    await fn.probeOverviewHead(tab_replace_paged, "head-probe");
    const ids_paged = tab_replace_paged.data.matches.map((m) => m.gameId);
    assert.deepEqual(ids_paged, Array.from({ length: 48 }, (_, i) => 1028 - i), "replaceMatches 应无缝衔接已翻旧页（1028..981，连续无重复）");
    assert.equal(full_reloads.length, 0);

    // 场景 2：用户有 1020..1001（20 局），新增 25 局，后端返回 replaceMatches=true 的新首页 1045..1026（与旧列表无交集）
    now += 20_000;
    const tab_replace_25 = make_tab("replace-25", make_match_range(1020, 1001));
    container._overviewViewTab = tab_replace_25;
    next_response = {
      headScope: "full",
      replaceMatches: true,
      matches: make_match_range(1045, 1026),
      pagination: { begIndex: 0, count: 20, hasMore: true },
      overall: { games: 20, winRate: 70 },
    };
    await fn.probeOverviewHead(tab_replace_25, "head-probe");
    const ids_25 = tab_replace_25.data.matches.map((m) => m.gameId);
    assert.deepEqual(ids_25, Array.from({ length: 20 }, (_, i) => 1045 - i), "新增 25 局与旧页无交集时必须直接用连续首页 1045..1026，不得拼出中间漏掉 1025..1021 的断档列表");
    assert.equal(full_reloads.length, 0);

    // 场景 3：未设 replaceMatches，后端只返回最新 5 局 1028..1024，与旧列表 1020..1001 毫无衔接点（漏了 1023..1021）
    now += 20_000;
    const tab_gap = make_tab("gap-5", make_match_range(1020, 1001));
    container._overviewViewTab = tab_gap;
    next_response = {
      headScope: "matches-only",
      matches: make_match_range(1028, 1024),
    };
    await fn.probeOverviewHead(tab_gap, "head-probe");
    assert.equal(tab_gap.data.matches[0].gameId, 1020, "发现断档时绝不能把 1028..1024 直接拼在 1020 前面");
    assert.equal(tab_gap.data.matches.length, 20, "断档回退前必须保持原列表完整不被破坏");
    assert.equal(full_reloads.length, 1, "无衔接点时必须触发一次静默完整首页拉取");
    assert.equal(full_reloads[0].key, "gap-5");
    assert.equal(full_reloads[0].force, true);

    // 场景 4：正常新增 2 局，5 局窗口内包含衔接点（1022..1018 与 1020..1001 有交集）-> 直接前缀拼接，不触发 loadOverview
    now += 20_000;
    const tab_overlap = make_tab("overlap-2", make_match_range(1020, 1001));
    container._overviewViewTab = tab_overlap;
    next_response = {
      headScope: "full",
      matches: make_match_range(1022, 1018),
      overall: { games: 20, winRate: 55 },
    };
    await fn.probeOverviewHead(tab_overlap, "head-probe");
    assert.deepEqual(tab_overlap.data.matches.map((m) => m.gameId), Array.from({ length: 22 }, (_, i) => 1022 - i));
    assert.equal(full_reloads.length, 1, "存在衔接点时不得额外触发全量拉取");
  } finally {
    dom.window.close();
  }
});

// ---------------------------------------------------------------------------
// P6：符文应用返回 spellApplied === false 时优先提示 spellError 或回退标准文案
// ---------------------------------------------------------------------------

test("R344 P6 applyRunes 返回 spellApplied===false 时优先提示 spellError 或回退「符文已应用，召唤师技能未能同步」", async () => {
  const gameplay_source = read_web("gameplay.js");
  const state = {
    live: { players: [{ isCurrent: true, championId: 222, championName: "金克丝" }] },
    applyRuneSpells: true,
  };
  const recommendation = {
    sourceLabel: "OPGG",
    championId: 222,
    primaryStyleId: 8000,
    subStyleId: 8200,
    selectedPerkIds: [8008, 9101, 9103, 8014, 8234, 8236, 5005, 5008, 5001],
  };
  const toasts = [];
  let api_reply = { applied: true, spellApplied: false, spellError: "自定义同步失败原因" };
  const fn = compile(gameplay_source, ["applyRunes"], {
    state,
    selectedRuneRecommendation: () => recommendation,
    liveRecommendationChampionId: (p) => p.championId,
    recommendedRuneSpellIDs: () => [4, 21],
    api: async () => api_reply,
    showToast: (msg) => toasts.push(msg),
  });

  const button = { disabled: false, textContent: "应用所选符文" };
  await fn.applyRunes({ currentTarget: button });
  assert.equal(toasts.at(-1), "自定义同步失败原因", "存在 spellError 时应优先显示");

  api_reply = { applied: true, spellApplied: false };
  await fn.applyRunes({ currentTarget: button });
  assert.equal(toasts.at(-1), "符文已应用，召唤师技能未能同步", "无 spellError 时应回退标准文案");
});

// ---------------------------------------------------------------------------
// P7：海克斯图标真实地址独立 3 并发通道（不与 communitydragon/ddragon 共用名额，也不饿死本机图标）
// ---------------------------------------------------------------------------

function create_image_queue_harness({ client_connected }) {
  const dom = new JSDOM("<body></body>", { url: "http://127.0.0.1/", runScripts: "outside-only" });
  const w = dom.window;
  const doc = w.document;
  const timers = new Map();
  let seq = 0;
  let now = 1_700_000_000_000;
  w.Date.now = () => now;
  w.setTimeout = (fn, ms) => {
    const id = ++seq;
    timers.set(id, { fn, at: now + Math.max(0, Number(ms) || 0) });
    return id;
  };
  w.clearTimeout = (id) => { timers.delete(id); };
  if (client_connected) {
    w.deepLegendsClientConnected = true;
    doc.documentElement.dataset.clientConnected = "true";
  }
  w.eval(read_web("image-queue.js"));
  const add = (url) => {
    const img = doc.createElement("img");
    img.setAttribute("data-queued-src", url);
    doc.body.append(img);
    return img;
  };
  return {
    w,
    doc,
    add,
    now: () => now,
    tick: (ms) => { now += ms; },
    dispose: () => { w.dispatchEvent(new w.Event("deep-legends:dispose")); dom.window.close(); },
  };
}

const real_augment_url = (i) => `/api/champion-asset?source=communitydragon&path=${encodeURIComponent(`/latest/game/assets/ux/kiwi/augments/icons/aug_${i}_large.png`)}`;
const slow_cdragon_url = (i) => `/api/champion-asset?source=communitydragon&path=${encodeURIComponent(`/latest/game/assets/characters/ahri/skins/skin${i}.jpg`)}`;
const slow_ddragon_url = (i) => `/api/champion-asset?source=ddragon&path=${encodeURIComponent(`/cdn/img/perk-images/StatMods/stat_${i}.png`)}`;
const local_champ_url = (i) => `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/champion-icons/${100 + i}.png`)}`;
const local_item_url = (i) => `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/items/${3000 + i}.png`)}`;

test("R344 P7-1 已连接客户端时，2 张慢 communitydragon 图与 2 张慢 ddragon 图均不能堵住真实海克斯图标（独立 3 并发）", async () => {
  for (const [label, slow_urls] of [
    ["2 张慢 communitydragon", [slow_cdragon_url(1), slow_cdragon_url(2)]],
    ["2 张慢 ddragon", [slow_ddragon_url(1), slow_ddragon_url(2)]],
    ["2 张慢 communitydragon + 2 张慢 ddragon", [slow_cdragon_url(1), slow_cdragon_url(2), slow_ddragon_url(1), slow_ddragon_url(2)]],
  ]) {
    const h = create_image_queue_harness({ client_connected: true });
    try {
      const slow_imgs = slow_urls.map((u) => h.add(u));
      const aug_imgs = Array.from({ length: 20 }, (_, i) => h.add(real_augment_url(i)));
      let peak_aug = 0;
      const started = h.now();
      for (let round = 0; round < 60; round += 1) {
        await flush_microtasks();
        const in_flight_aug = aug_imgs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
        peak_aug = Math.max(peak_aug, in_flight_aug.length);
        if (!in_flight_aug.length) break;
        h.tick(10);
        for (const img of in_flight_aug) img.dispatchEvent(new h.w.Event("load"));
      }
      const in_flight_slow = slow_imgs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      assert.equal(in_flight_slow.length, Math.min(slow_urls.length, 3), `${label}：慢图在途上限应受远程通道总限额约束`);
      assert.equal(aug_imgs.filter((img) => img.dataset.imageReady === "true").length, 20, `${label}：20 张真实海克斯图标必须全部显示`);
      if (slow_urls.length === 2) {
        // R345 P10：远程 + 海克斯合计上限 <= 4（至少留 1 个名额给本机图片），2 张慢远程图在途时海克斯可达 2 并发且全量加载完成。
        assert.equal(peak_aug, 2, `${label}：2 张慢远程图在途时，海克斯并发上限应为 2（远程+海克斯<=4，保底本机 1 槽）`);
      } else {
        assert.ok(peak_aug >= 1 && peak_aug <= 3, `${label}：极端 4 慢图排队下海克斯仍应推进加载`);
      }
      assert.ok(h.now() - started <= 1000, `${label}：20 张海克斯图标应在 1s 内完成`);
    } finally {
      h.dispose();
    }
  }
});

test("R344 P7-2 已连接客户端时，海克斯图标自身变慢卡住最多只占 3 个名额，本机英雄头像与装备图标仍能全部加载", async () => {
  const h = create_image_queue_harness({ client_connected: true });
  try {
    const slow_augs = Array.from({ length: 5 }, (_, i) => h.add(real_augment_url(i)));
    const local_icons = [
      ...Array.from({ length: 5 }, (_, i) => h.add(local_champ_url(i))),
      ...Array.from({ length: 5 }, (_, i) => h.add(local_item_url(i))),
    ];
    let peak_aug = 0;
    let peak_total = 0;
    for (let round = 0; round < 60; round += 1) {
      await flush_microtasks();
      const aug_in_flight = slow_augs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      const local_in_flight = local_icons.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      peak_aug = Math.max(peak_aug, aug_in_flight.length);
      peak_total = Math.max(peak_total, aug_in_flight.length + local_in_flight.length);
      if (local_icons.every((img) => img.dataset.imageReady === "true")) break;
      h.tick(10);
      for (const img of local_in_flight) img.dispatchEvent(new h.w.Event("load"));
    }
    assert.equal(peak_aug, 3, "海克斯通道并发上限必须固定为 3，不能占满 5 个总名额");
    assert.ok(peak_total <= 5, "总并发不得超过 5");
    assert.equal(local_icons.filter((img) => img.dataset.imageReady === "true").length, 10, "海克斯慢图卡住时英雄头像和装备图标必须全部正常加载");
  } finally {
    h.dispose();
  }
});

test("R344 P7-3 客户端未连接时，真实海克斯图标地址保持原有远程通道行为（最多 2 并发）", async () => {
  const h = create_image_queue_harness({ client_connected: false });
  try {
    const slow_augs = Array.from({ length: 5 }, (_, i) => h.add(real_augment_url(i)));
    const local_icons = Array.from({ length: 6 }, (_, i) => h.add(local_champ_url(i)));
    let peak_aug = 0;
    for (let round = 0; round < 40; round += 1) {
      await flush_microtasks();
      const aug_in_flight = slow_augs.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      const local_in_flight = local_icons.filter((img) => img.hasAttribute("src") && img.dataset.imageReady !== "true");
      peak_aug = Math.max(peak_aug, aug_in_flight.length);
      if (local_icons.every((img) => img.dataset.imageReady === "true")) break;
      for (const img of local_in_flight) img.dispatchEvent(new h.w.Event("load"));
    }
    assert.equal(peak_aug, 2, "客户端未连接时海克斯图标必须保持原远程道 2 并发上限");
    assert.equal(local_icons.filter((img) => img.dataset.imageReady === "true").length, 6);
  } finally {
    h.dispose();
  }
});

// ---------------------------------------------------------------------------
// P8：首次从上游加载 15 秒内不再多查一次，旧缓存查 1 次，同一玩家 15 秒内不重复
// ---------------------------------------------------------------------------

test("R344 P8 loadOverview 15 秒内刚从上游抓取时查新为 0 且记录去重时间戳；旧缓存查 1 次；15 秒内切回不重复", async () => {
  const gameplay_source = read_web("gameplay.js");
  let now = 1_700_000_000_000;
  const head_calls = [];
  let overview_reply = null;

  const make_tab = (key) => ({
    key,
    current: false,
    closed: false,
    loading: false,
    loadingMore: false,
    playerRef: `ref-${key}`,
    serverId: "HN1",
    region: "",
    matchFilter: "all",
    overviewRequestToken: 0,
    openMatches: new Set(),
    matchDetailTabs: new Map(),
    data: null,
  });

  const state = {
    destroyed: false,
    section: "overview",
    activeGroup: "players",
    activeTabs: { players: "self" },
    tabHistories: { players: [] },
    controllers: new Map(),
    settings: { matchCount: 20 },
    tabs: [],
    overlay: [],
    lastCapabilities: [],
  };

  const fn = compile(gameplay_source, ["loadOverview", "probeOverviewHead", "overviewHeadProbeKey", "selectPlayerTab"], {
    state,
    document: { getElementById: () => null },
    window: { reportFlowDiagnostic: () => {} },
    connected: () => true,
    riotTab: () => false,
    tabGroup: () => "players",
    tabServerID: (t) => t.serverId || "",
    tabReady: () => true,
    activeTab: () => state.tabs.find((t) => t.key === state.activeTabs.players),
    rerenderTab: () => {},
    renderPlayerTabs: () => {},
    renderOverview: () => {},
    savePlayerScroll: () => {},
    cancelHistoryRecovery: () => {},
    cancelAdvancedMatchSearch: () => {},
    scheduleDirtyOverview: () => {},
    cancelOverviewProgress: () => {},
    historyServiceState: () => "",
    overviewContainer: () => null,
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
    flushOverviewBatch: () => true,
    renderFilteredMatchView: () => {},
    requestOverviewWithReferenceRetry: async (_tab, body, req) => req(body, false),
    api: async (url, init) => {
      if (url === "/api/gameplay/history-head") {
        head_calls.push({ url, body: JSON.parse(init.body), at: now });
        return { headScope: "matches-only", matches: [], unchanged: true };
      }
      return overview_reply;
    },
    Date: { now: () => now },
    AUTO_PAGE_DELAY_MS: 400,
    MAX_BROWSE_MATCHES: 1000,
  });

  // 1) 首次从上游刚抓取（historyFetchedAtMs 在 15 秒内）-> 查新次数为 0
  const fresh_tab = make_tab("fresh-player");
  state.tabs.push(fresh_tab);
  overview_reply = {
    player: { playerRef: "ref-fresh-player", serverId: "HN1", gameName: "刚抓玩家" },
    matches: [make_match(5001)],
    pagination: { begIndex: 0, count: 1, hasMore: false },
    historyFetchedAtMs: now - 500,
  };
  await fn.loadOverview(fresh_tab);
  await flush_microtasks();
  assert.equal(head_calls.length, 0, "15 秒内刚从上游抓取的数据不得再触发一次查新");

  // 10 秒内切回该玩家页签 -> 仍在 15 秒去重窗口内，不重复查新
  now += 10_000;
  fn.selectPlayerTab("fresh-player");
  await flush_microtasks();
  assert.equal(head_calls.length, 0, "首次刚抓取后 15 秒内切回同一玩家页签不得重复查新");

  // 超过 15 秒后再切回该玩家页签 -> 允许查新 1 次
  now += 6_000;
  fn.selectPlayerTab("fresh-player");
  await flush_microtasks();
  assert.equal(head_calls.length, 1, "满 15 秒后切回玩家页签应正常查新 1 次");

  // 2) 从旧缓存加载（historyFetchedAtMs 超过 15 秒）-> 立即触发 1 次查新
  const stale_tab = make_tab("stale-player");
  state.tabs.push(stale_tab);
  overview_reply = {
    player: { playerRef: "ref-stale-player", serverId: "HN1", gameName: "旧缓存玩家" },
    matches: [make_match(6001)],
    pagination: { begIndex: 0, count: 1, hasMore: false },
    historyFetchedAtMs: now - 60_000,
  };
  await fn.loadOverview(stale_tab);
  await flush_microtasks();
  assert.equal(head_calls.length, 2, "从超过 15 秒的旧缓存加载后应触发 1 次后台查新");

  // 3) 兼容无 historyFetchedAtMs 字段的旧缓存响应 -> 正常触发 1 次查新
  const legacy_tab = make_tab("legacy-player");
  state.tabs.push(legacy_tab);
  overview_reply = {
    player: { playerRef: "ref-legacy-player", serverId: "HN1", gameName: "兼容缓存玩家" },
    matches: [make_match(7001)],
    pagination: { begIndex: 0, count: 1, hasMore: false },
  };
  await fn.loadOverview(legacy_tab);
  await flush_microtasks();
  assert.equal(head_calls.length, 3, "未提供 historyFetchedAtMs 的旧缓存响应应正常触发 1 次查新");
});

// ---------------------------------------------------------------------------
// P9：海克斯浮层未识别态仅显示「未识别」，删掉「等待下一帧重试」且排版对齐
// ---------------------------------------------------------------------------

test("R344 P9 海克斯浮层未识别态仅显示「未识别」且不含「等待下一帧重试」，样式保持垂直居中", () => {
  const overlay_html = read_web("mayhem-augment-overlay.html");
  const overlay_js = read_web("mayhem-augment-overlay.js");
  const overlay_css = read_web("mayhem-augment-overlay.css");

  const dom = new JSDOM(overlay_html, {
    url: "http://127.0.0.1:41234/mayhem-augment-overlay.html",
    runScripts: "outside-only",
  });
  const w = dom.window;
  let listener = null;
  w.mayhemOverlay = Object.freeze({
    onUpdate(cb) { listener = cb; return () => { listener = null; }; },
  });

  try {
    w.eval(overlay_js);
    listener({
      type: "in-game",
      visible: true,
      foreground: true,
      round: 2,
      rarity: "gold",
      cardCount: 3,
      statsReady: true,
      stylesReady: true,
      settings: { recommendBadge: true, styleFitHint: true },
      cards: [
        { slot: 0, status: "ready", augmentId: 1029, tier: "S", winRate: 0.55, games: 5000 },
        { slot: 1, status: "unknown", augmentId: 0 },
        { slot: 2, status: "ready", augmentId: 1068, tier: "A", winRate: 0.52, games: 3000 },
      ],
    });
    const unknown_slot = w.document.querySelector('[data-overlay-slot="1"]');
    assert.ok(unknown_slot);
    assert.equal(unknown_slot.dataset.cardStatus, "unknown");
    assert.equal(unknown_slot.querySelector(".mayhem-ao-state-title")?.textContent, "未识别");
    assert.equal(unknown_slot.querySelector(".mayhem-ao-wr-label"), null, "未识别卡片不得渲染副行提示标签");
    assert.doesNotMatch(unknown_slot.textContent, /等待下一帧重试/, "未识别卡片不得显示「等待下一帧重试」");
    // 核查 CSS 对齐规则：? 图标与「未识别」通过 .mayhem-ao-main align-items:center 及 .is-unknown justify-content:center 保持垂直居中
    assert.match(overlay_css, /\.mayhem-ao-chip\.is-unknown\s*\{[^}]*justify-content:\s*center/);
    assert.match(overlay_css, /\.mayhem-ao-main\s*\{[^}]*display:\s*flex;[^}]*align-items:\s*center/);
  } finally {
    w.deepLegendsMayhemAugmentOverlay?.dispose?.();
    dom.window.close();
  }
});
