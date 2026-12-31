"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile } = require("./r188-harness.cjs");

const champions_js = read("champions.js");
const champions_css = read("champions.css");

const flush_microtasks = () => new Promise((resolve) => setImmediate(resolve));

// 构造可控延迟的异步队列，模拟真实网络耗时与乱序响应
function create_deferred() {
  let resolve_fn;
  let reject_fn;
  const promise = new Promise((resolve, reject) => {
    resolve_fn = resolve;
    reject_fn = reject;
  });
  return { promise, resolve: resolve_fn, reject: reject_fn };
}

// 构建排位详情定向 DOM 测试夹具
function create_ranked_harness(initial_cache = []) {
  const dom = new JSDOM('<!doctype html><html><body><main id="root"></main></body></html>');
  const root = dom.window.document.getElementById("root");
  const state = {
    mode: "ranked",
    tier: "emerald_plus",
    position: "all",
    selected: null,
    detail: null,
    detailChampionID: 0,
    detailByMode: {},
    detailPosition: null,
    detailCache: new Map(initial_cache),
    detailRequestToken: 0,
    loading: false,
    error: "",
    runePage: 0,
    listScroll: 0,
  };
  const requests = [];
  const render_snapshots = [];
  const position_options = [
    { value: "all", label: "全部" },
    { value: "top", label: "上单" },
    { value: "jungle", label: "打野" },
    { value: "mid", label: "中单" },
    { value: "adc", label: "下路" },
    { value: "support", label: "辅助" },
  ];
  const meta_map = {
    266: { id: 266, slug: "aatrox", nameZh: "暗裔剑魔", titleZh: "亚托克斯", imageSource: "ddragon", imagePath: "/aatrox.png" },
    103: { id: 103, slug: "ahri", nameZh: "九尾妖狐", titleZh: "阿狸", imageSource: "ddragon", imagePath: "/ahri.png" },
  };

  let api_handler = (url) => {
    const deferred = create_deferred();
    requests.push({ url, deferred });
    return deferred.promise;
  };

  let compiled;
  const render = () => {
    if (state.selected) {
      compiled.renderDetail();
    } else {
      root.innerHTML = `<div class="champion-list-view" data-loading="${String(state.loading)}"></div>`;
    }
    render_snapshots.push({
      loading: state.loading,
      has_skeleton: Boolean(root.querySelector(".champion-detail-skeleton")),
      has_error: Boolean(root.querySelector(".champion-state.is-error")),
      has_content: Boolean(root.querySelector("[data-real-detail]")),
      tier: state.tier,
      position: state.detailPosition,
      champion_id: state.selected?.championId || 0,
    });
  };

  compiled = compile(
    champions_js,
    [
      "openDetail",
      "closeDetail",
      "switchDetailPosition",
      "switchDetailTier",
      "renderDetail",
      "renderDetailSkeleton",
      "renderError",
    ],
    {
      root,
      state,
      positionOptions: position_options,
      window: dom.window,
      requestAnimationFrame: (fn) => fn(),
      appScroll: { scrollTop: 120, scrollTo: () => {} },
      normalizeChampionDetailID: (v) => Number(v) || 0,
      normalizeRunePage: (v) => Number(v) || 0,
      normalizeTier: (v) => String(v || "emerald_plus"),
      readSetting: (_k, fallback) => fallback,
      writeSetting: () => {},
      selectArenaChampion: () => {},
      selectMayhemChampion: () => {},
      refreshRankingsForDetailTier: () => {},
      championMeta: (id) => meta_map[Number(id)] || null,
      firstPositionOf: (row) => {
        const pos = String(row?.position || "").toLowerCase();
        return ["top", "jungle", "mid", "adc", "support"].includes(pos) ? pos : "";
      },
      positionIcon: (pos) => `<i data-pos-icon="${pos}"></i>`,
      positionLabel: (pos) => ({ top: "上单", jungle: "打野", mid: "中单", adc: "下路", support: "辅助" }[pos] || pos),
      tierLabel: (tier) => ({ emerald_plus: "翡翠+", diamond_plus: "钻石+" }[tier] || tier),
      renderTierOptions: () => '<option value="emerald_plus">翡翠+</option><option value="diamond_plus">钻石+</option>',
      heroArtworkURL: () => "/art.jpg",
      imageURL: () => "/icon.png",
      escapeHTML: (v) => String(v ?? ""),
      gradeBadge: (g) => `<span class="tier-badge">${g || ""}</span>`,
      metric: (label, val) => `<div><span>${label}</span><strong>${val}</strong></div>`,
      percent: (v) => `${Number(v || 0).toFixed(1)}%`,
      number: (v) => String(v ?? 0),
      renderDetailContent: (detail) => `<div class="champion-detail-content"><div data-real-detail="${detail.position || ""}:${detail.tier || ""}">${detail.label || "detail"}</div></div>`,
      render,
      api: (url) => api_handler(url),
    },
  );

  return {
    dom,
    root,
    state,
    requests,
    render_snapshots,
    set_api: (fn) => { api_handler = fn; },
    cleanup: () => dom.window.close(),
    ...compiled,
  };
}

const aatrox_row = {
  championId: 266,
  key: "aatrox",
  name: "暗裔剑魔",
  position: "top",
  grade: "S",
  winRate: 51.2,
  pickRate: 8.4,
  banRate: 12.1,
  positions: [
    { position: "top", winRate: 51.2, roleRate: 88.5, grade: "S" },
    { position: "mid", winRate: 50.1, roleRate: 11.5, grade: "B" },
  ],
};

const ahri_row = {
  championId: 103,
  key: "ahri",
  name: "九尾妖狐",
  position: "mid",
  grade: "A",
  winRate: 50.8,
  pickRate: 9.1,
  banRate: 4.3,
  positions: [{ position: "mid", winRate: 50.8, roleRate: 96.0, grade: "A" }],
};

test("R353 P1 排位首开可控延迟：展示结构化骨架并保留头部/返回/分路，无假数据与交互焦点，加载后移除", async () => {
  const harness = create_ranked_harness();
  try {
    const pending = harness.openDetail(aatrox_row);
    await flush_microtasks();

    // 加载中必须保留已知英雄头、返回按钮、段位选择和分路切换
    assert.ok(harness.root.querySelector("[data-champion-back]"), "保留返回按钮");
    assert.ok(harness.root.querySelector(".champion-detail-hero h2")?.textContent.includes("暗裔剑魔"), "保留已知英雄头");
    assert.equal(harness.root.querySelectorAll("[data-detail-position]").length, 2, "保留分路切换");
    assert.ok(harness.root.querySelector("[data-champion-tier]"), "保留段位选择");

    // 结构化骨架可见且具备无障碍属性
    const content_wrap = harness.root.querySelector(".champion-detail-content");
    assert.equal(content_wrap?.getAttribute("aria-busy"), "true");
    const skeleton = harness.root.querySelector(".champion-detail-skeleton");
    assert.ok(skeleton, "加载中展示骨架");
    assert.equal(skeleton.getAttribute("role"), "status");
    assert.equal(skeleton.getAttribute("aria-busy"), "true");
    assert.equal(skeleton.getAttribute("aria-label"), "正在读取英雄详情");
    assert.equal(skeleton.dataset.skeletonVariant, "ranked");

    // 对照真实布局：具备符文、技能、侧边栏、出装与对抗统计占位
    assert.ok(skeleton.querySelector(".cds-rune-board"), "包含符文树占位");
    assert.ok(skeleton.querySelector(".cds-skill-order"), "包含技能加点占位");
    assert.equal(skeleton.querySelectorAll(".cds-side-card").length, 3, "包含三张侧边配置占位");
    assert.ok(skeleton.querySelector(".cds-build-cols"), "包含出装列占位");
    assert.equal(skeleton.querySelectorAll(".cds-counter-card").length, 3, "包含三张对抗/玩家占位");

    // 不造假数据、不加说明文字、无任何交互焦点
    assert.equal(skeleton.textContent.trim(), "", "骨架内不得出现任何假数据或说明文案");
    assert.equal(skeleton.querySelectorAll("button, a, input, select, textarea, [tabindex]").length, 0, "骨架内不得存在可聚焦交互元素");

    // 返回真实详情后骨架消失
    assert.equal(harness.requests.length, 1);
    harness.requests[0].deferred.resolve({ position: "top", tier: "emerald_plus", label: "剑魔上单" });
    await pending;

    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null, "加载完成后骨架必须消失");
    assert.equal(harness.root.querySelector(".champion-detail-content")?.getAttribute("aria-busy"), null);
    assert.ok(harness.root.querySelector('[data-real-detail="top:emerald_plus"]'));
  } finally {
    harness.cleanup();
  }
});

test("R353 P1 排位缓存命中：openDetail / switchDetailPosition / switchDetailTier 均直接展示，不闪骨架不重复请求", async () => {
  const cached_top_em = { position: "top", tier: "emerald_plus", label: "缓存-上单-翡翠" };
  const cached_mid_em = { position: "mid", tier: "emerald_plus", label: "缓存-中单-翡翠" };
  const cached_mid_dia = { position: "mid", tier: "diamond_plus", label: "缓存-中单-钻石" };
  const harness = create_ranked_harness([
    ["266:top:emerald_plus", cached_top_em],
    ["266:mid:emerald_plus", cached_mid_em],
    ["266:mid:diamond_plus", cached_mid_dia],
  ]);
  try {
    await harness.openDetail(aatrox_row);
    assert.equal(harness.requests.length, 0, "openDetail 命中缓存不发网络请求");
    assert.equal(harness.render_snapshots.some((s) => s.has_skeleton), false, "openDetail 命中缓存绝不闪骨架");
    assert.ok(harness.root.querySelector('[data-real-detail="top:emerald_plus"]'));

    await harness.switchDetailPosition("mid");
    assert.equal(harness.requests.length, 0, "switchDetailPosition 命中缓存不发网络请求");
    assert.equal(harness.render_snapshots.some((s) => s.has_skeleton), false, "switchDetailPosition 命中缓存绝不闪骨架");
    assert.ok(harness.root.querySelector('[data-real-detail="mid:emerald_plus"]'));

    harness.switchDetailTier("diamond_plus");
    await flush_microtasks();
    assert.equal(harness.requests.length, 0, "switchDetailTier 命中缓存不发网络请求");
    assert.equal(harness.render_snapshots.some((s) => s.has_skeleton), false, "switchDetailTier 命中缓存绝不闪骨架");
    assert.ok(harness.root.querySelector('[data-real-detail="mid:diamond_plus"]'));
  } finally {
    harness.cleanup();
  }
});

test("R353 P1 排位切路/切段位未命中缓存：展示骨架、切换激活态，完成后清除骨架", async () => {
  const cached_top = { position: "top", tier: "emerald_plus", label: "上单" };
  const harness = create_ranked_harness([["266:top:emerald_plus", cached_top]]);
  try {
    await harness.openDetail(aatrox_row);
    assert.equal(harness.requests.length, 0);

    // 切到未缓存的 mid 分路
    const switch_pos_promise = harness.switchDetailPosition("mid");
    await flush_microtasks();
    assert.ok(harness.root.querySelector(".champion-detail-skeleton"), "切路加载中显示骨架");
    assert.equal(harness.root.querySelector(".champion-detail-title p")?.textContent, "韩服 · 翡翠+ · 中单");
    assert.equal(harness.root.querySelector(".champion-detail-content")?.getAttribute("aria-busy"), "true");
    assert.equal(harness.root.querySelector('[data-detail-position="mid"]')?.getAttribute("aria-pressed"), "true");
    assert.equal(harness.root.querySelector('[data-detail-position="top"]')?.getAttribute("aria-pressed"), "false");

    harness.requests[0].deferred.resolve({ position: "mid", tier: "emerald_plus", label: "中单" });
    await switch_pos_promise;
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null);
    assert.ok(harness.root.querySelector('[data-real-detail="mid:emerald_plus"]'));

    // 切到未缓存的 diamond_plus 段位
    harness.switchDetailTier("diamond_plus");
    await flush_microtasks();
    assert.ok(harness.root.querySelector(".champion-detail-skeleton"), "切段位加载中显示骨架");
    assert.equal(harness.requests.length, 2);
    assert.match(harness.requests[1].url, /tier=diamond_plus/);

    harness.requests[1].deferred.resolve({ position: "mid", tier: "diamond_plus", label: "中单钻石" });
    await flush_microtasks();
    await flush_microtasks();
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null);
    assert.ok(harness.root.querySelector('[data-real-detail="mid:diamond_plus"]'));
  } finally {
    harness.cleanup();
  }
});

test("R353 P1 失败重试、加载中返回、旧响应与快速切换均正确处理", async () => {
  const harness = create_ranked_harness();
  try {
    // 1) 请求失败：骨架消失并展示错误态；重试后恢复加载并成功
    const fail_open = harness.openDetail(aatrox_row);
    await flush_microtasks();
    assert.ok(harness.root.querySelector(".champion-detail-skeleton"));
    harness.requests[0].deferred.reject(new Error("网络波动"));
    await fail_open;
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null, "失败后骨架必须消失");
    assert.ok(harness.root.querySelector(".champion-state.is-error"), "失败后展示错误态");
    assert.ok(harness.root.querySelector("[data-champion-retry]"), "保留错误重试按钮");

    const retry_open = harness.openDetail(aatrox_row);
    await flush_microtasks();
    assert.ok(harness.root.querySelector(".champion-detail-skeleton"), "重试重新展示骨架");
    harness.requests[1].deferred.resolve({ position: "top", tier: "emerald_plus", label: "重试成功" });
    await retry_open;
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null);
    assert.ok(harness.root.querySelector('[data-real-detail="top:emerald_plus"]'));

    // 2) 快速切换英雄：旧响应晚到被 token 丢弃
    const open_slow = harness.openDetail(ahri_row);
    await flush_microtasks();
    const slow_req = harness.requests[2];
    const open_fast = harness.openDetail({ ...aatrox_row, position: "mid" });
    await flush_microtasks();
    const fast_req = harness.requests[3];

    fast_req.deferred.resolve({ position: "mid", tier: "emerald_plus", label: "后发先至" });
    await open_fast;
    assert.ok(harness.root.querySelector('[data-real-detail="mid:emerald_plus"]'));

    slow_req.deferred.resolve({ position: "mid", tier: "emerald_plus", label: "旧阿狸响应" });
    await open_slow;
    assert.equal(harness.state.selected?.championId, 266, "旧响应不得覆盖当前英雄");
    assert.equal(harness.state.detail?.label, "后发先至", "旧响应不得覆盖当前详情");

    // 3) 加载中返回：清空 loading 与选中态，且旧响应晚到不污染列表
    const pending_return = harness.openDetail(ahri_row);
    await flush_microtasks();
    assert.equal(harness.state.loading, true);
    harness.closeDetail();
    assert.equal(harness.state.loading, false, "加载中返回必须复位 loading");
    assert.equal(harness.state.selected, null);
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null);
    harness.requests[4].deferred.resolve({ position: "mid", tier: "emerald_plus", label: "返回后的旧响应" });
    await pending_return;
    assert.equal(harness.state.selected, null, "返回后晚到响应不得切回详情");
    assert.equal(harness.root.querySelector(".champion-detail-skeleton"), null);
  } finally {
    harness.cleanup();
  }
});

test("R353 P1 海克斯、斗魂与图鉴详情加载态分别适配结构化骨架且保留头部", () => {
  const dom = new JSDOM("<!doctype html><html><body><div id=\"host\"></div></body></html>");
  const host = dom.window.document.getElementById("host");
  try {
    const state = {
      mode: "aram-mayhem",
      selected: aatrox_row,
      detail: null,
      mayhemDetailLoading: true,
      mayhemDetailError: "",
      arenaDetailLoading: true,
      arenaDetailError: "",
    };
    const fns = compile(
      champions_js,
      ["renderDetailSkeleton", "renderMayhemDetailPane", "renderArenaDetailPane"],
      {
        state,
        championMeta: () => ({ nameZh: "暗裔剑魔", titleZh: "亚托克斯", imageSource: "ddragon", imagePath: "/a.png" }),
        mayhemHeroTier: () => ({ grade: "S", locallyCalculated: false }),
        metric: (l, v) => `<div><span>${l}</span><strong>${v}</strong></div>`,
        percent: (v) => `${Number(v || 0).toFixed(1)}%`,
        compactNumber: (v) => String(v || 0),
        number: (v) => String(v || 0),
        gradeBadge: (g) => `<span>${g}</span>`,
        heroArtworkURL: () => "/art.jpg",
        heroArtworkFallbackURL: () => "/art-fb.jpg",
        imageURL: () => "/icon.png",
        escapeHTML: (v) => String(v ?? ""),
        renderError: (m) => `<div class="champion-state is-error">${m}</div>`,
        mayhemDetailWorkspace: () => "<div data-mayhem-real></div>",
        arenaOverviewMetric: (l, v) => `<div>${l}:${v}</div>`,
        renderArenaSortBar: () => "",
        renderArenaFirstPlaces: () => "",
        renderArenaDetailContent: () => "<div data-arena-real></div>",
      },
    );

    // 海克斯加载态
    host.innerHTML = fns.renderMayhemDetailPane(aatrox_row);
    assert.ok(host.querySelector(".mayhem-overview-strip"), "海克斯保留已知头部");
    const mayhem_skel = host.querySelector(".champion-detail-skeleton");
    assert.equal(mayhem_skel?.dataset.skeletonVariant, "mayhem");
    assert.equal(mayhem_skel?.getAttribute("aria-busy"), "true");
    assert.equal(mayhem_skel?.textContent.trim(), "");
    assert.equal(mayhem_skel?.querySelectorAll("button, a, input, select, [tabindex]").length, 0);

    // 海克斯加载完成后骨架消失
    state.mayhemDetailLoading = false;
    state.detail = { stats: { winRate: 52.3 } };
    host.innerHTML = fns.renderMayhemDetailPane(aatrox_row);
    assert.equal(host.querySelector(".champion-detail-skeleton"), null);
    assert.ok(host.querySelector("[data-mayhem-real]"));

    // 斗魂加载态
    state.mode = "arena";
    state.detail = null;
    state.arenaDetailLoading = true;
    host.innerHTML = fns.renderArenaDetailPane(aatrox_row);
    assert.ok(host.querySelector(".arena-overview-strip"), "斗魂保留已知头部");
    const arena_skel = host.querySelector(".champion-detail-skeleton");
    assert.equal(arena_skel?.dataset.skeletonVariant, "arena");
    assert.equal(arena_skel?.getAttribute("aria-busy"), "true");
    assert.equal(arena_skel?.textContent.trim(), "");
    assert.equal(arena_skel?.querySelectorAll("button, a, input, select, [tabindex]").length, 0);

    // 图鉴骨架变体
    host.innerHTML = fns.renderDetailSkeleton("atlas");
    const atlas_skel = host.querySelector(".champion-detail-skeleton");
    assert.equal(atlas_skel?.dataset.skeletonVariant, "atlas");
    assert.equal(atlas_skel?.getAttribute("aria-busy"), "true");
    assert.equal(atlas_skel?.textContent.trim(), "");
  } finally {
    dom.window.close();
  }
});

test("R353 P1 CSS 合同：复用色板、禁止交互、窄屏适配与减少动画", () => {
  // 禁止交互和选中
  assert.match(champions_css, /\.champion-detail-skeleton\s*\{[^}]*pointer-events:\s*none/s);
  assert.match(champions_css, /\.champion-detail-skeleton\s*\{[^}]*user-select:\s*none/s);
  // 复用现有色板变量（亮暗主题自动适配）
  assert.match(champions_css, /\.cds-card\s*\{[^}]*background:\s*var\(--surface\)[^}]*border:\s*1px solid var\(--line\)/s);
  assert.match(champions_css, /\.cds-bone\s*\{[^}]*var\(--surface-strong\)[^}]*var\(--line\)/s);
  // 窄屏响应式折行
  assert.match(champions_css, /@media \(max-width: 1180px\)\s*\{[\s\S]*\.cds-loadout-row[\s\S]*\.cds-counter-row/s);
  assert.match(champions_css, /@media \(max-width: 760px\)\s*\{[\s\S]*\.cds-loadout-side[\s\S]*\.cds-build-cols/s);
  // 减少动画关闭 shimmer
  assert.match(champions_css, /@media \(prefers-reduced-motion: reduce\)\s*\{[\s\S]*\.champion-detail-skeleton \.cds-bone\s*\{\s*animation:\s*none;\s*\}/s);
});
