"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compile_from_source, escapeHTML } = require("./r188-harness.cjs");

const gameplay_source = read("gameplay.js");
const tactics_source = read("live-tactics.js");
const tactics_css = fs.readFileSync(path.join(__dirname, "live-tactics.css"), "utf8");
const index_html = fs.readFileSync(path.join(__dirname, "index.html"), "utf8");

function load_tactics_factory(extra = {}) {
  const win = { deepLegendsSections: { register() {} }, ...extra };
  new Function("window", "globalThis", tactics_source)(win, win);
  return win.deepLegendsLiveTactics;
}

function make_rift_game(overrides = {}) {
  return {
    phase: "ChampSelect",
    available: true,
    gameId: 33901,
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
        championLocked: false,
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

function make_full_tactics_payload() {
  return {
    championId: 222,
    enemyChampionId: 110,
    position: "adc",
    tier: "emerald_plus",
    enemySkillPriority: "主 Q 副 E",
    teamAnalysis: {
      ally: {
        championCount: 4,
        tankCount: 0,
        damage: { physical: 82, magic: 10, true: 8 },
        tags: ["偏重物伤 82%", "缺前排", "脆皮偏多"],
      },
      enemy: {
        championCount: 5,
        tankCount: 2,
        damage: { physical: 44, magic: 46, true: 10 },
        tags: ["伤害均衡", "多突进", "强回复", "多硬控", "前排扎实"],
      },
      counterTips: ["早做重伤", "宜水银鞋", "留反手控"],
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
        { spellIds: [4, 21], winRate: 54.4, pickRate: 62.5, games: 1210 },
        { spellIds: [4, 1], winRate: 52.1, pickRate: 24.8, games: 480 },
      ],
      combatTips: [
        "避开满蓄力 Q 消耗",
        "6级留闪现躲腐败锁链",
        "补刀发育等两件套团战接管",
        "Avoid trading into full stacks in early lane",
      ],
      gameLengths: [
        { gameLength: 25, label: "0-25分", winRate: 48.2 },
        { gameLength: 30, label: "25-30分", winRate: 51.4 },
        { gameLength: 35, label: "30-35分", winRate: 54.8 },
        { gameLength: 40, label: "35-40分", winRate: 56.1 },
        { gameLength: 45, label: "40分+", winRate: 57.5 },
      ],
      runePage: {
        championId: 222,
        championName: "金克丝",
        source: "OPGG",
        primaryStyleId: 8000,
        subStyleId: 8200,
        selectedPerkIds: [8008, 9101, 9103, 8014, 8234, 8236, 5005, 5008, 5001],
        statModIds: [5005, 5008, 5001],
        spell1Id: 4,
        spell2Id: 21,
        winRate: 55.6,
        pickRate: 28.4,
        games: 527,
        diffPerkIds: [9101, 8234],
      },
      skillOrder: ["Q", "W", "E", "Q", "Q", "R", "Q", "W", "Q", "W", "R", "W", "W", "E", "E"],
      skillPriority: ["Q", "W", "E"],
      skillWinRate: 54.9,
      skillPickRate: 71.2,
      skillGames: 1380,
      starterItems: [{ itemIds: [1055, 2003], winRate: 53.8, games: 1520 }],
      boots: [{ itemIds: [3006] }],
      coreItems: [{ itemIds: [3032, 3085, 3031], winRate: 56.2, games: 610 }],
      situationalItems: [
        { itemIds: [3033], reason: "重伤克制回复" },
        { itemIds: [3139], reason: "解控保命" },
      ],
    },
    enemyAbilities: [
      { slot: "Q", name: "穿刺之箭", iconPath: "/lol-game-data/assets/v1/q.png", cooldowns: [16, 14.5, 13, 11.5, 10] },
      { slot: "W", name: "枯萎箭袋", iconPath: "/lol-game-data/assets/v1/w.png", cooldowns: [40, 40, 40, 40, 40] },
      { slot: "E", name: "恶灵箭雨", iconPath: "/lol-game-data/assets/v1/e.png", cooldowns: [18, 16, 14, 12, 10] },
      { slot: "R", name: "腐败锁链", iconPath: "/lol-game-data/assets/v1/r.png", cooldowns: [100, 80, 60, 60, 60] },
    ],
    synergyAndThreat: {
      allyPartner: {
        championId: 412,
        championName: "锤石",
        position: "support",
        winRate: 54.8,
        games: 860,
        comboTags: ["先手留人", "灯笼救场"],
      },
      enemyThreat: {
        championId: 64,
        championName: "盲僧",
        position: "jungle",
        threatTags: ["前期早抓", "野区入侵"],
        responseTips: ["河道早做视野", "前期慎压过河"],
      },
    },
    patchChanges: [
      { version: "26.24", championId: 110, championName: "韦鲁斯", side: "enemy", direction: "nerf", summary: ["Q 满蓄力基础伤害下调"] },
    ],
  };
}

// ---------------------------------------------------------------------------
// 1. P4 §1：4 页签拆分、模式门控与 insight 统一恢复「详情」
// ---------------------------------------------------------------------------

test("R339 P4 §1：峡谷排位/匹配/训练/自定义展示 4 页签，大乱斗/海斗/斗魂/人机/娱乐不开启战术页且 insight 统一为「详情」", () => {
  const fn = compile_from_source(gameplay_source, [
    "matchQueueLabel",
    "queueDefinitionFor",
    "queueModeGroup",
    "isHextechClassic",
    "isHextechQualifier",
    "isOrdinaryHextechMatch",
    "liveAugmentRecommendationSource",
    "recommendationQueueHasTopPlayers",
    "recommendationCapabilities",
    "recommendationTabSpecs",
    "recommendationActiveTab",
  ], {
    state: {
      recommendationTab: "runes",
      recommendationTabTouched: false,
      queueGroups: [
        { id: 1700, modeGroup: "arena", augmentSource: "arena" },
        { id: 1710, modeGroup: "arena", augmentSource: "arena" },
        { id: 2300, modeGroup: "hextech-aram", augmentSource: "hextech" },
        { id: 2400, modeGroup: "hextech-aram", augmentSource: "hextech" },
      ],
    },
    liveRecommendationsFor: (d) => d?.recommendations || null,
  });

  // 应开启独立「战术」4 页签的召唤师峡谷模式
  const rift_cases = [
    { name: "单双排 420", data: { queueId: 420, gameMode: "CLASSIC", mapId: 11 } },
    { name: "灵活组排 440", data: { queueId: 440, gameMode: "CLASSIC", mapId: 11 } },
    { name: "匹配征召 400", data: { queueId: 400, gameMode: "CLASSIC", mapId: 11 } },
    { name: "匹配盲选 430", data: { queueId: 430, gameMode: "CLASSIC", mapId: 11 } },
    { name: "峡谷快速 480", data: { queueId: 480, gameMode: "SWIFTPLAY", mapId: 11 } },
    { name: "峡谷快速 490", data: { queueId: 490, gameMode: "SWIFTPLAY", mapId: 11 } },
    { name: "训练模式 3140 map11", data: { queueId: 3140, gameMode: "PRACTICETOOL", mapId: 11 } },
    { name: "训练模式 3140 map0", data: { queueId: 3140, gameMode: "PRACTICETOOL", mapId: 0 } },
    { name: "自定义峡谷 0 map11", data: { queueId: 0, gameMode: "CLASSIC", mapId: 11 } },
    { name: "自定义峡谷 0 map0 CLASSIC", data: { queueId: 0, gameMode: "CLASSIC", mapId: 0 } },
    { name: "竞技征召 3130 map11", data: { queueId: 3130, gameMode: "CLASSIC", mapId: 11 } },
  ];
  for (const item of rift_cases) {
    const caps = fn.recommendationCapabilities(item.data, { hasRunes: true });
    assert.equal(caps.hasTactics, true, `${item.name} 应开启 hasTactics`);
    const specs = fn.recommendationTabSpecs(caps);
    assert.deepEqual(
      specs,
      [["runes", "符文"], ["tactics", "战术"], ["insight", "详情"], ["build", "出装与技能"]],
      `${item.name} 应按顺序返回 4 页签`,
    );
    assert.equal(fn.recommendationActiveTab(specs.map(([k]) => k), caps), "runes", `${item.name} 默认激活页签仍为 runes`);
  }

  // 不应开启「战术」页签的非五路对抗模式
  const non_tactics_cases = [
    { name: "极地大乱斗 450", data: { queueId: 450, gameMode: "ARAM", mapId: 12 }, payload: { hasRunes: true } },
    { name: "海克斯大乱斗 2300", data: { queueId: 2300, gameMode: "KIWI", mapId: 12 }, payload: { hasRunes: false, hasAugments: true } },
    { name: "海克斯大乱斗 2400", data: { queueId: 2400, gameMode: "KIWI", mapId: 12 }, payload: { hasRunes: true } },
    { name: "斗魂竞技场 1700", data: { queueId: 1700, gameMode: "CHERRY", mapId: 30 }, payload: { hasRunes: false, hasAugments: true } },
    { name: "斗魂 1710", data: { queueId: 1710, gameMode: "ARENA", mapId: 30 }, payload: { hasRunes: false, hasAugments: true } },
    { name: "人机 830", data: { queueId: 830, gameMode: "CLASSIC", mapId: 11 }, payload: { hasRunes: true } },
    { name: "人机 850", data: { queueId: 850, gameMode: "CLASSIC", mapId: 11 }, payload: { hasRunes: true } },
    { name: "人机 890", data: { queueId: 890, gameMode: "CLASSIC", mapId: 11 }, payload: { hasRunes: true } },
    { name: "无限火力 900", data: { queueId: 900, gameMode: "URF", mapId: 11 }, payload: { hasRunes: true } },
    { name: "克隆 1020", data: { queueId: 1020, gameMode: "ONEFORALL", mapId: 11 }, payload: { hasRunes: true } },
    { name: "冠军杯 700", data: { queueId: 700, gameMode: "CLASSIC", mapId: 11 }, payload: { hasRunes: true } },
    { name: "空等待态", data: {}, payload: {} },
  ];
  for (const item of non_tactics_cases) {
    const caps = fn.recommendationCapabilities(item.data, item.payload);
    assert.equal(caps.hasTactics, false, `${item.name} 不得开启 hasTactics`);
    const specs = fn.recommendationTabSpecs(caps);
    assert.equal(specs.some(([k]) => k === "tactics"), false, `${item.name} 不得包含 tactics 页签`);
    const insight_spec = specs.find(([k]) => k === "insight");
    assert.ok(insight_spec && insight_spec[1] === "详情", `${item.name} 的 insight 页签名称必须为「详情」`);
  }

  // 兼容既有单测：未传 hasTactics 时严格返回 3 页签且 insight 名为「详情」
  assert.deepEqual(
    fn.recommendationTabSpecs({ hasRunes: true, hasAugments: false }),
    [["runes", "符文"], ["insight", "详情"], ["build", "出装与技能"]],
  );
});

test("R339 P4 §1：renderRecommendationArea 将战术内容与详情页签彻底分离，增量更新循环包含 tactics 且顶栏胶囊保留", () => {
  const state = {
    recommendationTab: "tactics",
    recommendationTabTouched: true,
    runeSourceTab: "opgg",
    applyRuneSpells: true,
    liveRecommendations: new Map(),
  };
  const data = make_rift_game();
  const rendered_area = compile_from_source(gameplay_source, [
    "matchQueueLabel",
    "queueDefinitionFor",
    "queueModeGroup",
    "isHextechClassic",
    "isHextechQualifier",
    "isOrdinaryHextechMatch",
    "liveAugmentRecommendationSource",
    "recommendationQueueHasTopPlayers",
    "recommendationCapabilities",
    "recommendationTabSpecs",
    "recommendationActiveTab",
    "recommendationEmptyPanel",
    "renderRecommendationArea",
  ], {
    state,
    escapeHTML,
    window: { deepLegendsAutoConfigLive: null, deepLegendsMayhemLive: null },
    globalThis: {
      deepLegendsLiveTactics: {
        render: () => `<div class="live-tactics-board" data-live-tactics-board>TACTICS_CONTENT</div>`,
      },
      deepLegendsSections: { load: async () => {} },
    },
    liveRecommendationTarget: () => ({ key: "222:adc", championId: 222 }),
    liveRecommendationsFor: () => ({ hasRunes: true, hero: { id: 222 }, build: {} }),
    recordLiveRecommendationRender: () => {},
    ensureLiveRecommendationForRender: () => {},
    selectedRuneRecommendation: () => null,
    recommendationPanelBusy: () => false,
    renderRecommendationDataNotices: () => "",
    renderLaneMatchupCard: () => `<div class="draft-coach-pills">PILLS</div>`,
    renderLiveInsights: () => `<div class="roster-only">ROSTER_ONLY</div>`,
    renderChampionRecommendationHeader: () => "",
    renderRuneRecommendations: () => "",
    recommendedRuneSpellIDs: () => [],
    runeConfigurationTitle: () => "",
    renderLiveAugmentRecommendations: () => "",
    renderBuildRecommendation: () => "",
  }).renderRecommendationArea(data);

  const dom = new JSDOM(`<body>${rendered_area}</body>`);
  try {
    const doc = dom.window.document;
    const tabs = [...doc.querySelectorAll("[data-recommendation-tab]")].map((el) => [el.dataset.recommendationTab, el.textContent]);
    assert.deepEqual(tabs, [["runes", "符文"], ["tactics", "战术"], ["insight", "详情"], ["build", "出装与技能"]]);
    assert.match(doc.querySelector("#recommendation-panel-tactics").textContent, /TACTICS_CONTENT/);
    assert.doesNotMatch(doc.querySelector("#recommendation-panel-insight").textContent, /TACTICS_CONTENT/, "详情页签不得混入战术内容");
    assert.match(doc.querySelector("#recommendation-panel-insight").textContent, /ROSTER_ONLY/, "详情页签仅渲染双方玩家战绩列表");
    assert.match(doc.querySelector("[data-lane-matchup-slot]").textContent, /PILLS/, "任意页签下选人顶栏反制胶囊均保留");
  } finally {
    dom.window.close();
  }

  // 确认 gameplay.js 增量 DOM 更新循环包含 tactics，且 live-tactics 资源 0 字节进入首屏
  assert.match(gameplay_source, /for\s*\(\s*const\s+key\s+of\s*\[\s*"runes"\s*,\s*"tactics"\s*,\s*"build"\s*,\s*"insight"\s*\]\s*\)/);
  assert.equal(index_html.includes("live-tactics.js"), false);
  assert.equal(index_html.includes("live-tactics.css"), false);
});

// ---------------------------------------------------------------------------
// 2. P4 §3：六大标准 .recommendation-section + 联动防抓卡完整渲染、数据校准与红线检查
// ---------------------------------------------------------------------------

test("R339 P4 §3：战术页全部 7 个 .recommendation-section 与 T03 契约字段完整渲染，0 内联 style、0 R128 禁词、0 裸 hex", async () => {
  const tactics_factory = load_tactics_factory();
  const data = make_rift_game();
  const post_calls = [];
  const state = {
    destroyed: false,
    liveGameGeneration: 1,
    recommendationTab: "tactics",
    applyRuneSpells: true,
    live: data,
    perks: {
      perks: [
        { id: 8008, name: "致命节奏" },
        { id: 9101, name: "吸收生命" },
        { id: 8234, name: "迅捷" },
      ],
      styles: [],
      statModSlots: [],
    },
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };

  const coach_payload = {
    position: "adc",
    enemyChampionId: 110,
    tier: "emerald_plus",
    recommendations: [
      {
        championId: 115,
        championName: "吉格斯",
        winRate: 51.8,
        counterWinRate: 56.6,
        counterGames: 113,
        counterDelta: 3.9,
        pro: { wins: 2, games: 2, players: ["Gumayusi", "Elk"] },
        tags: ["高分克制 +3.9%", "职业 2胜0负"],
      },
      {
        championId: 51,
        championName: "凯特琳",
        winRate: 52.1,
        counterWinRate: 0,
        counterGames: 0,
        games: 980,
        counterDelta: 2.1,
        tags: ["分路强势"],
      },
    ],
  };

  const tactics_payload = make_full_tactics_payload();
  const tactics = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => ({ 222: "金克丝", 110: "韦鲁斯", 412: "锤石", 64: "盲僧", 115: "吉格斯", 51: "凯特琳" }[id] || `英雄${id}`),
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-id="${id}" alt="${escapeHTML(name)}"></span>`,
    assetIcon: (p, name) => `<span class="game-icon"><img src="${escapeHTML(p)}" alt="${escapeHTML(name)}"></span>`,
    renderItemIcon: (id) => `<span class="item-option-button" data-item-id="${id}">${id}</span>`,
    renderRuneSpellIcons: (cfg) => `<span class="spell-pair" data-spells="${cfg.spell1Id}-${cfg.spell2Id}"></span>`,
    ensurePerks: () => {},
    ensureItems: () => {},
    ensureSummonerSpells: () => {},
    renderLive: () => {},
    showToast: () => {},
    api: async (url_str, opts) => {
      if (url_str.startsWith("/api/gameplay/draft-coach")) return coach_payload;
      if (url_str.startsWith("/api/gameplay/tactics")) return tactics_payload;
      if (url_str === "/api/gameplay/runes/apply") {
        post_calls.push(JSON.parse(opts.body));
        return { spellApplied: true };
      }
      return {};
    },
  });

  await tactics.ensureDraftCoach(data);
  await tactics.ensureTactics(data);
  const html = tactics.render(data);

  // 红线校验：0 内联 style、0 R128 统计口径/免责声明、0 透传英文原句、0 裸 hex
  assert.doesNotMatch(html, /\sstyle\s*=/i, "渲染 HTML 严禁包含任何内联 style= 属性");
  assert.doesNotMatch(html, /统计口径|贝叶斯收缩|仅描述关联|样本估算|免责声明|不构成因果/, "严格遵守 R128 §2.5 文案红线");
  assert.doesNotMatch(html, /Avoid trading into full stacks/, "严禁透传上游英文对线提示");
  assert.doesNotMatch(tactics_css, /#[0-9A-Fa-f]{3,8}\b/, "live-tactics.css 不得包含硬编码裸 hex");

  const dom = new JSDOM(`<body><div id="panel">${html}</div></body>`);
  try {
    const root = dom.window.document.getElementById("panel");
    tactics.bind(root);

    // 7 个标准 .recommendation-section（6 大常规板块 + 反制选人卡）
    const sections = [...root.querySelectorAll("section.recommendation-section")].map((s) => s.dataset.tacticsSection);
    assert.deepEqual(sections, ["comp", "draft", "matchup", "runes", "items", "intel", "synergy"]);

    // 板块一：双方阵容分析 — 标题栏无孤立黄块，伤害胶囊与应对建议左右同行，特征标签语义着色
    const comp = root.querySelector('[data-tactics-section="comp"]');
    assert.equal(comp.querySelector("header .tactics-tip-chip"), null, "标题栏右上角不得再放置孤立黄色建议块");
    const bar_rows = comp.querySelectorAll(".tactics-dmg-bar-row");
    assert.equal(bar_rows.length, 2, "双方各有一行左右分布的伤害胶囊与建议行");
    assert.equal(bar_rows[0].querySelectorAll(".tactics-dmg-pill.is-ad, .tactics-dmg-pill.is-ap, .tactics-dmg-pill.is-true").length, 3);
    assert.match(bar_rows[0].querySelector(".tactics-side-tips").textContent, /缺前排/, "我方栏右侧展示阵容缺口提示");
    assert.match(bar_rows[0].querySelector(".tactics-side-tips").textContent, /缺法伤/, "我方极低法伤时右侧简洁提示缺法伤");
    assert.match(bar_rows[1].querySelector(".tactics-side-tips").textContent, /早做重伤/);
    assert.match(bar_rows[1].querySelector(".tactics-side-tips").textContent, /宜水银鞋/);
    assert.ok(comp.querySelector(".tactics-tag.is-tag-balanced"), "伤害均衡带青蓝语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-ad"), "偏重物伤带暖橙语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-dive"), "多突进带绯红语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-heal"), "强回复带翠绿语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-cc"), "多硬控带紫晶语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-tank"), "前排扎实带古铜语义类");
    assert.ok(comp.querySelector(".tactics-tag.is-tag-poke"), "脆皮偏多带琥珀金语义类");

    // 板块二：反制选人推荐 — 右侧副标题优先「对位 XX.X% · N 场」，无对位样本回退分路胜率
    const draft_rows = root.querySelectorAll("[data-draft-rec]");
    assert.equal(draft_rows.length, 2);
    assert.match(draft_rows[0].querySelector(".tactics-draft-metrics").textContent, /\+3\.9%/);
    assert.match(draft_rows[0].querySelector(".tactics-draft-metrics small").textContent, /对位 56\.6% · 113 场/);
    assert.match(draft_rows[1].querySelector(".tactics-draft-metrics small").textContent, /^52\.1% · 980 场$/);

    // 板块三：对位核心态势 — 紧凑三栏横排仪表带 + 切换对位按钮 + Top2 召唤师技能 + 中文短签 + 5 段发力期
    const matchup_sec = root.querySelector('[data-tactics-section="matchup"]');
    assert.ok(matchup_sec.querySelector("[data-lane-matchup-switch]"), "包含切换对位按钮");
    assert.ok(matchup_sec.querySelector(".tactics-matchup-strip.is-cols-3"), "三栏完整数据时渲染紧凑三栏仪表带");
    assert.match(matchup_sec.querySelector("[data-tactics-playstyle]").textContent, /宜稳健发育/);
    assert.equal(matchup_sec.querySelectorAll(".tactics-spell-combo").length, 2, "中栏展示 Top 2 召唤师技能组合");
    assert.equal(matchup_sec.querySelectorAll(".tactics-combat-tip").length, 3, "中栏展示 3 条纯中文博弈短签");
    assert.equal(matchup_sec.querySelectorAll(".tactics-length-bar").length, 5, "右栏展示 5 段发力期柱图");
    assert.match(matchup_sec.textContent, /40分\+/);

    // 板块四：对位专属符文与加点 — 9 符文差异金圈+「改」角标 + 1~15 级彩色加点条 + 手动点击应用
    const runes_sec = root.querySelector('[data-tactics-section="runes"]');
    assert.match(runes_sec.querySelector("header").textContent, /对位专属符文与加点/);
    assert.match(runes_sec.querySelector("header").textContent, /55\.6%.*28\.4%.*527 场/);
    assert.match(runes_sec.querySelector(".tactics-diff-count").textContent, /针对调整 2 处/);
    assert.equal(runes_sec.querySelectorAll(".tactics-perk.is-diff .tactics-perk-diff-badge").length, 2);
    assert.equal(runes_sec.querySelector(".tactics-perk.is-diff .tactics-perk-diff-badge").textContent, "改");
    assert.match(runes_sec.querySelector("[data-tactics-skill-priority]").textContent, /主 Q 副 W/);
    const skill_cells = [...runes_sec.querySelectorAll("[data-tactics-skill-order] .tactics-skill-cell")];
    assert.equal(skill_cells.length, 15, "展示完整 1~15 级加点序列");
    assert.equal(skill_cells[0].textContent, "Q1");
    assert.equal(skill_cells[5].textContent, "R6");
    assert.ok(skill_cells[0].classList.contains("is-skill-q"));
    assert.ok(skill_cells[1].classList.contains("is-skill-w"));
    assert.ok(skill_cells[2].classList.contains("is-skill-e"));
    assert.ok(skill_cells[5].classList.contains("is-skill-r"));
    assert.equal(post_calls.length, 0, "渲染绝不自动写入符文");
    runes_sec.querySelector("[data-tactics-apply-runes]").click();
    await new Promise(setImmediate);
    assert.equal(post_calls.length, 1, "点击应用此符文才触发 POST");

    // 板块五：对位出装与针对散件 — 四组单行排布 + 竖向分割线样式校验
    const items_sec = root.querySelector('[data-tactics-section="items"]');
    const item_groups = [...items_sec.querySelectorAll(".tactics-items-single-row .tactics-item-col")].map((n) => n.dataset.tacticsItemGroup);
    assert.deepEqual(item_groups, ["starter", "boots", "core", "situational"], "出门装/鞋子/核心装/针对散件四组位于同一行容器");
    assert.match(tactics_css, /\.tactics-item-col\s*\{[^}]*padding:\s*2px 18px;/);
    assert.match(tactics_css, /\.tactics-item-col\s*\+\s*\.tactics-item-col\s*\{\s*border-left:\s*1px solid var\(--line\);/);

    // 板块六：敌方技能冷却窗口 — 敌方常用主副升 + R 技能防御性截断 3 级
    const intel_sec = root.querySelector('[data-tactics-section="intel"]');
    assert.match(intel_sec.querySelector("[data-tactics-enemy-priority]").textContent, /敌方常用：主 Q 副 E/);
    assert.equal(intel_sec.querySelector('[data-ability-slot="R"] .tactics-ability-cd').textContent, "100/80/60s", "大招 R 冷却必须截断冗余尾值仅展示 3 级");
    assert.equal(intel_sec.querySelector('[data-ability-slot="W"] .tactics-ability-cd').textContent, "40s");
    assert.equal(intel_sec.querySelector('[data-ability-slot="Q"] .tactics-ability-cd').textContent, "16/14.5/13/11.5/10s");

    // 板块七：联动协同与防抓重点 — 双栏完整渲染
    const syn_sec = root.querySelector('[data-tactics-section="synergy"]');
    assert.match(syn_sec.querySelector("[data-tactics-ally-partner]").textContent, /锤石.*54\.8%.*860 场/);
    assert.match(syn_sec.querySelector("[data-tactics-ally-partner]").textContent, /先手留人/);
    assert.match(syn_sec.querySelector("[data-tactics-enemy-threat]").textContent, /盲僧.*前期早抓.*河道早做视野/);
  } finally {
    dom.window.close();
  }
});

test("R339 P4 §3：联动协同与防抓单侧识别只渲染单栏，双侧为空自动隐藏整卡；局内模式禁用符文写入按钮", async () => {
  const tactics_factory = load_tactics_factory();
  const data = make_rift_game({ phase: "InProgress" });
  data.players[0].championLocked = true;
  const state = {
    destroyed: false,
    liveGameGeneration: 1,
    recommendationTab: "tactics",
    live: data,
    manualLaneOpponent: new Map(),
    livePositionOverride: new Map(),
  };
  const payload = make_full_tactics_payload();
  payload.synergyAndThreat = { allyPartner: payload.synergyAndThreat.allyPartner, enemyThreat: null };

  const tactics = tactics_factory.create({
    state,
    escapeHTML,
    livePositionValue: (v) => ({ middle: "mid", bottom: "adc", utility: "support" }[v] || v || ""),
    liveRecommendationTier: () => "emerald_plus",
    liveAugmentRecommendationSource: () => "",
    championDisplayName: (id) => `英雄${id}`,
    iconFigure: (_k, id, name) => `<span class="game-icon"><img data-id="${id}" alt="${escapeHTML(name)}"></span>`,
    renderItemIcon: (id) => `<span data-item-id="${id}"></span>`,
    renderRuneSpellIcons: () => `<span class="spells"></span>`,
    renderLive: () => {},
    api: async () => payload,
  });

  await tactics.ensureTactics(data);
  const single_html = tactics.render(data);
  assert.match(single_html, /tactics-synergy-grid is-single/, "仅识别单侧搭档时应切为单栏避免留白");
  assert.doesNotMatch(single_html, /data-tactics-enemy-threat/);
  assert.match(single_html, /data-tactics-apply-runes="[^"]+" disabled/, "非选人阶段应禁用应用符文按钮");

  // 两侧均未识别时整卡自动隐藏，不留空壳
  payload.synergyAndThreat = { allyPartner: null, enemyThreat: null };
  const hidden_html = tactics.render(data);
  assert.doesNotMatch(hidden_html, /data-tactics-section="synergy"/, "双方均未识别时整张联动防抓卡必须自动隐藏");

  // 非峡谷模式（人机 850 / 大乱斗 450）不渲染战术面板
  assert.equal(tactics.render(make_rift_game({ queueId: 850 })), "");
  assert.equal(tactics.render(make_rift_game({ queueId: 450, gameMode: "ARAM", mapId: 12 })), "");
});
