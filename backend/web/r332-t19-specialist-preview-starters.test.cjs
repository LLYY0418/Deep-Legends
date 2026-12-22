"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const vm = require("node:vm");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");
const runtime = compileFromSource(read("runtime.js"), ["skillPriority"], {});

const gameplaySource = read("gameplay.js");
const compile = (names, deps) => compileFromSource(gameplaySource, names, deps);

function loadSpecialistRunesModule() {
  const ctx = { window: { deepLegendsSections: { register() {} } }, setTimeout, clearTimeout, Date, URLSearchParams, Map, Set, Number, String, Array, Object, Math, Promise, JSON, Error, RegExp };
  vm.runInNewContext(read("live-specialist-runes.js"), ctx);
  return ctx.window.deepLegendsSpecialistRunes;
}

test("R332 T19 预览行不再被排除在补全之外，出门装与加点同一次回填一起出现", async () => {
  const dom = new JSDOM(`
    <div id="live">
      <div class="specialist-game-row is-selected" role="radio" aria-checked="true" data-rune-choice="specialist-preview-0-0">
        <div class="specialist-game-runes">
          <div class="unified-rune-board"></div>
          <div class="specialist-game-footer">
            <div class="sg-items"><span class="sg-label">最终装备</span><div class="sg-icons"></div></div>
          </div>
        </div>
      </div>
    </div>
  `);
  try {
    const doc = dom.window.document;
    Object.defineProperty(doc, "hidden", { value: false });
    const liveContent = doc.getElementById("live");
    const rowBefore = doc.querySelector('[data-rune-choice="specialist-preview-0-0"]');
    const runes = [
      { key: "specialist-preview-0-0", title: "FastOne#KR1", playedAt: 1700000001000, itemIds: [3006] },
    ];
    const state = {
      section: "live",
      runeSourceTab: "specialist",
      liveGameGeneration: 1,
      live: { phase: "ChampSelect" },
      runeStarterRequests: new Map(),
      controllers: new Map(),
    };
    const apiCalls = [];
    const mod = loadSpecialistRunesModule();
    const renderers = compile(["renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"], {
      state,
      document: doc,
      window: { deepLegendsRuntime: runtime },
      escapeHTML,
      renderItemIcon: (id) => `<item>${id}</item>`,
      renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
    });
    const fn = mod.createRuneRowFill({
      state,
      document: doc,
      window: dom.window,
      nodes: { liveContent },
      escapeHTML,
      setTimeout: () => 0,
      clearTimeout: () => {},
      fetch: () => Promise.resolve({ ok: true }),
      specialistRequestTarget: () => ({ key: "64:mid", championId: 64, position: "mid" }),
      specialistRunesFor: () => runes,
      proRequestTarget: () => null,
      proRunesFor: () => [],
      renderRuneEquipment: renderers.renderRuneEquipment,
      renderProSkillOrder: renderers.renderProSkillOrder,
      prepareImages: () => {},
      rememberLiveRecommendationMarkup: () => {},
      api: async (_url, opts) => {
        const payload = JSON.parse(opts.body);
        apiCalls.push(payload);
        return {
          starters: [
            {
              key: "specialist-preview-0-0",
              playedAt: 1700000001000,
              starterItemIds: [1055, 2003],
              skillOrder: ["Q", "W", "E", "R"],
            },
          ],
          failed: [],
        };
      },
    });

    await fn.ensureRuneStarterItems(state.live);
    fn.dispose();
    assert.equal(apiCalls.length, 1, "预览行应发起补全请求");
    assert.deepEqual(apiCalls[0].rows, [{ key: "specialist-preview-0-0", playedAt: 1700000001000 }]);

    const rowAfter = doc.querySelector('[data-rune-choice="specialist-preview-0-0"]');
    assert.equal(rowAfter, rowBefore, "局部回填不应重建节点");
    assert.ok(rowAfter.querySelector(".sg-starters"), "出门装应已渲染");
    assert.ok(rowAfter.querySelector(".sg-skills"), "加点应同一次回填渲染");
    assert.deepEqual(runes[0].starterItemIds, [1055, 2003]);
    assert.deepEqual(runes[0].build.skillOrder, ["Q", "W", "E", "R"]);
  } finally {
    dom.window.close();
  }
});

test("R332 T19 预览行替换为正式行时保留已显示的出门装与加点不丢失", () => {
  const { retainRuneStarterItems } = loadSpecialistRunesModule();
  const previewRows = [
    {
      key: "specialist-preview-0-0",
      title: "FastOne#KR1",
      playedAt: 1700000001000,
      starterItemIds: [1055, 2003],
      build: { skillOrder: ["Q", "W", "E", "R"] },
    },
  ];
  const finalRows = [
    {
      key: "specialist-0",
      title: "FastOne#KR1",
      playedAt: 1700000001000,
    },
    {
      key: "specialist-1",
      title: "SlowTwo#KR1",
      playedAt: 1700000002000,
    },
  ];

  retainRuneStarterItems(finalRows, previewRows);
  assert.deepEqual(finalRows[0].starterItemIds, [1055, 2003], "预览行换成正式行不应丢失出门装");
  assert.deepEqual(finalRows[0].build?.skillOrder, ["Q", "W", "E", "R"], "预览行换成正式行不应丢失加点");
  assert.equal(finalRows[1].starterItemIds, undefined, "无关行不应被误填充");
});

test("R332 T19 预览补全在途时正式行到达：按 title+playedAt 回填正式行并补拉其余行，失败冷却不循环，切英雄不串写", async () => {
  const dom = new JSDOM(`
    <div id="live">
      <div class="specialist-game-row is-selected" data-rune-choice="specialist-preview-0-0">
        <div class="specialist-game-runes"><div class="specialist-game-footer"></div></div>
      </div>
    </div>
  `);
  try {
    const doc = dom.window.document;
    Object.defineProperty(doc, "hidden", { value: false });
    const liveContent = doc.getElementById("live");
    let target = { key: "64:mid", championId: 64, position: "mid" };
    let runes = [
      { key: "specialist-preview-0-0", title: "FastOne#KR1", playedAt: 1700000001000, itemIds: [3006] },
    ];
    const state = {
      section: "live",
      runeSourceTab: "specialist",
      liveGameGeneration: 1,
      live: { phase: "ChampSelect" },
      runeStarterRequests: new Map(),
      controllers: new Map(),
    };
    const apiCalls = [];
    let releasePreview;
    const mod = loadSpecialistRunesModule();
    const renderers = compile(["renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"], {
      state,
      document: doc,
      window: { deepLegendsRuntime: runtime },
      escapeHTML,
      renderItemIcon: (id) => `<item>${id}</item>`,
      renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
    });
    const fn = mod.createRuneRowFill({
      state,
      document: doc,
      window: dom.window,
      nodes: { liveContent },
      escapeHTML,
      setTimeout: () => 0,
      clearTimeout: () => {},
      fetch: () => Promise.resolve({ ok: true }),
      specialistRequestTarget: () => target,
      specialistRunesFor: () => runes,
      proRequestTarget: () => null,
      proRunesFor: () => [],
      renderRuneEquipment: renderers.renderRuneEquipment,
      renderProSkillOrder: renderers.renderProSkillOrder,
      prepareImages: () => {},
      rememberLiveRecommendationMarkup: () => {},
      api: (_url, opts) => {
        const payload = JSON.parse(opts.body);
        apiCalls.push(payload);
        const key = payload.rows[0]?.key;
        if (key === "specialist-preview-0-0") {
          return new Promise((resolve) => { releasePreview = resolve; });
        }
        if (key === "specialist-1") {
          return Promise.resolve({
            starters: [{ key: "specialist-1", playedAt: 1700000002000, starterItemIds: [1056], skillOrder: ["W", "Q"] }],
            failed: [],
          });
        }
        // specialist-2 故意省略（模拟失败）
        return Promise.resolve({ starters: [], failed: [] });
      },
    });

    // 1. 发出预览行补全（尚未返回）
    const previewFlight = fn.ensureRuneStarterItems(state.live);
    assert.equal(apiCalls.length, 1);
    assert.deepEqual(apiCalls[0].rows, [{ key: "specialist-preview-0-0", playedAt: 1700000001000 }]);

    // 2. 在途期间 complete=1 正式行到达并替换 DOM
    runes = [
      { key: "specialist-0", title: "FastOne#KR1", playedAt: 1700000001000, itemIds: [3006] },
      { key: "specialist-1", title: "FastOne#KR1", playedAt: 1700000002000, itemIds: [3006] },
      { key: "specialist-2", title: "FastOne#KR1", playedAt: 1700000003000, itemIds: [3006] },
    ];
    liveContent.innerHTML = runes.map((r) =>
      `<div class="specialist-game-row" data-rune-choice="${r.key}"><div class="specialist-game-runes"><div class="specialist-game-footer"></div></div></div>`
    ).join("");
    await fn.ensureRuneStarterItems(state.live);
    // T24 逐行并发：specialist-0 延续预览行在途状态不重复发，specialist-1 与 specialist-2 立即各自发 1 个单行请求。
    assert.equal(apiCalls.length, 3, "预览行不重复发请求，其余两行立即各自单行补拉");
    assert.deepEqual(apiCalls.slice(1).map((c) => c.rows.map((r) => r.key)), [["specialist-1"], ["specialist-2"]]);

    // 3. 预览响应回来：应按 title+playedAt 填到 specialist-0，失败行进入退避冷却不立即循环
    releasePreview({
      starters: [
        { key: "specialist-preview-0-0", playedAt: 1700000001000, starterItemIds: [1055, 2003], skillOrder: ["Q", "W", "E", "R"] },
      ],
      failed: [],
    });
    await previewFlight;
    for (let i = 0; i < 6; i++) await Promise.resolve();

    assert.deepEqual(runes[0].starterItemIds, [1055, 2003], "预览响应应回填到对应正式行 specialist-0");
    assert.deepEqual(runes[0].build?.skillOrder, ["Q", "W", "E", "R"]);
    assert.equal(apiCalls.length, 3, "失败行遵守退避冷却，不得立即循环请求");
    assert.deepEqual(runes[1].starterItemIds, [1056]);
    assert.equal(runes[2].starterItemIds, undefined, "失败行遵守冷却，不得形成循环请求");
    fn.dispose();

    // 4. 切换英雄后旧在途响应不得写入新英雄
    target = { key: "103:mid", championId: 103, position: "mid" };
    const newHeroRunes = [{ key: "specialist-0", title: "AhriMain#KR1", playedAt: 1700000009000, itemIds: [3006] }];
    runes = newHeroRunes;
    liveContent.innerHTML = `<div class="specialist-game-row" data-rune-choice="specialist-0"><div class="specialist-game-runes"><div class="specialist-game-footer"></div></div></div>`;
    let releaseOld;
    const fn2 = mod.createRuneRowFill({
      state,
      document: doc,
      window: dom.window,
      nodes: { liveContent },
      escapeHTML,
      setTimeout: () => 0,
      clearTimeout: () => {},
      fetch: () => Promise.resolve({ ok: true }),
      specialistRequestTarget: () => target,
      specialistRunesFor: () => runes,
      proRequestTarget: () => null,
      proRunesFor: () => [],
      renderRuneEquipment: renderers.renderRuneEquipment,
      renderProSkillOrder: renderers.renderProSkillOrder,
      prepareImages: () => {},
      rememberLiveRecommendationMarkup: () => {},
      api: () => new Promise((resolve) => { releaseOld = resolve; }),
    });
    const oldFlight = fn2.ensureRuneStarterItems(state.live);
    target = { key: "157:mid", championId: 157, position: "mid" };
    const switchedRunes = [{ key: "specialist-0", title: "AhriMain#KR1", playedAt: 1700000009000, itemIds: [3006] }];
    runes = switchedRunes;
    releaseOld({ starters: [{ key: "specialist-0", playedAt: 1700000009000, starterItemIds: [1055], skillOrder: ["Q"] }], failed: [] });
    await oldFlight;
    assert.equal(switchedRunes[0].starterItemIds, undefined, "切换英雄后旧响应不得写入新英雄");
    fn2.dispose();
  } finally {
    dom.window.close();
  }
});

test("R332 T19 retainRuneStarterItems 的 title+playedAt 回退仅在 playedAt > 0 时生效", () => {
  const { retainRuneStarterItems } = compile(["retainRuneStarterItems"], {});
  const prev = [
    { key: "specialist-preview-0-0", title: "ZeroTime#KR1", playedAt: 0, starterItemIds: [1055], build: { skillOrder: ["Q"] } },
  ];
  const next = [
    { key: "specialist-0", title: "ZeroTime#KR1", playedAt: 0 },
  ];
  retainRuneStarterItems(next, prev);
  assert.equal(next[0].starterItemIds, undefined, "playedAt<=0 时不得走 title+playedAt 回退");
});

test("R332 T19 live-specialist-runes 收到 ranksPending 时静默轮询最多 3 次合并段位，保留出门装/加点，切目标或 dispose 立即停止", async () => {
  const liveSpecialistSource = read("live-specialist-runes.js");
  const timers = new Map();
  let nextTimerId = 1;
  const fakeSetTimeout = (fn, ms) => {
    const id = nextTimerId++;
    timers.set(id, { fn, ms });
    return id;
  };
  const fakeClearTimeout = (id) => { timers.delete(id); };
  const runNextTimer = async () => {
    const [first] = timers.entries();
    if (!first) return false;
    const [id, item] = first;
    timers.delete(id);
    await item.fn();
    return true;
  };

  const sandbox = { window: { deepLegendsSections: { register() {} } }, URLSearchParams, Date, setTimeout: fakeSetTimeout, clearTimeout: fakeClearTimeout };
  const vm = require("node:vm");
  vm.runInNewContext(liveSpecialistSource, sandbox);

  let target = { key: "64:mid", championId: 64, position: "mid", clientPosition: "mid" };
  const state = {
    destroyed: false,
    section: "live",
    live: { phase: "ChampSelect" },
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    controllers: new Map(),
  };
  const apiUrls = [];
  let renderCount = 0;
  let flightSeenDuringRefresh = false;
  const ensureSpecialistRunes = sandbox.window.deepLegendsSpecialistRunes.create({
    state,
    specialistRequestTarget: () => target,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => ({}),
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: () => false,
    specialistRuneTargetFlightActive: () => false,
    specialistRuneFailure: () => null,
    renderLive: () => { renderCount++; },
    retainRuneStarterItems: compile(["retainRuneStarterItems"], {}).retainRuneStarterItems,
    ensurePerks: () => {},
    api: async (url) => {
      apiUrls.push(url);
      if (apiUrls.length === 1) {
        return {
          position: "mid",
          pending: false,
          ranksPending: true,
          runes: [{
            key: "specialist-0",
            title: "FastOne#KR1",
            playedAt: 1700000001000,
            starterItemIds: [1055, 2003],
            build: { skillOrder: ["Q", "W"] },
          }],
        };
      }
      if (state.specialistRuneFlights.size > 0) flightSeenDuringRefresh = true;
      if (apiUrls.length === 2) {
        // 第 1 次重取段位仍未就绪，且响应省略 starter/skillOrder，不得清掉已有数据也不闪动。
        return {
          position: "mid",
          pending: false,
          ranksPending: true,
          runes: [{ key: "specialist-0", title: "FastOne#KR1", playedAt: 1700000001000 }],
        };
      }
      return {
        position: "mid",
        pending: false,
        ranksPending: false,
        runes: [{
          key: "specialist-0",
          title: "FastOne#KR1",
          playedAt: 1700000001000,
          opponentTier: "CHALLENGER",
          opponentDivision: "I",
          opponentWinRate: 58,
        }],
      };
    },
  });

  await ensureSpecialistRunes(state.live);
  assert.equal(apiUrls.length, 1);
  assert.equal(timers.size, 1, "ranksPending=true 时应排程段位静默重取");
  const rendersAfterInitial = renderCount;

  // 第 1 次静默重取（段位无变化）：不应增加 renderCount，不显示加载态，不清掉出门装/加点
  await runNextTimer();
  assert.equal(apiUrls.length, 2);
  assert.equal(flightSeenDuringRefresh, false, "段位重取不得写入 specialistRuneFlights 触发加载态");
  assert.equal(renderCount, rendersAfterInitial, "段位无变化时不应触发多余重绘闪动");
  assert.deepEqual(state.specialistRunes.get("64:mid")[0].starterItemIds, [1055, 2003]);
  assert.deepEqual(state.specialistRunes.get("64:mid")[0].build.skillOrder, ["Q", "W"]);

  // 第 2 次静默重取（段位就绪）：合并段位并停止后续轮询，保留出门装/加点
  await runNextTimer();
  assert.equal(apiUrls.length, 3);
  assert.equal(timers.size, 0, "ranksPending=false 后应停止轮询");
  const row = state.specialistRunes.get("64:mid")[0];
  assert.equal(row.opponentTier, "CHALLENGER");
  assert.equal(row.opponentDivision, "I");
  assert.equal(row.opponentWinRate, 58);
  assert.deepEqual(row.starterItemIds, [1055, 2003]);
  assert.deepEqual(row.build.skillOrder, ["Q", "W"]);
  assert.ok(renderCount > rendersAfterInitial, "段位更新后应刷新显示");

  // 验证最多 3 次上限 + 切目标/dispose 立即停止
  state.specialistRunes.clear();
  apiUrls.length = 0;
  const cappedEnsure = sandbox.window.deepLegendsSpecialistRunes.create({
    state,
    specialistRequestTarget: () => target,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => ({}),
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: () => false,
    specialistRuneTargetFlightActive: () => false,
    specialistRuneFailure: () => null,
    renderLive: () => {},
    retainRuneStarterItems: compile(["retainRuneStarterItems"], {}).retainRuneStarterItems,
    ensurePerks: () => {},
    api: async (url) => {
      apiUrls.push(url);
      return { position: "mid", pending: false, ranksPending: true, runes: [{ key: "specialist-0", title: "FastOne#KR1", playedAt: 1700000001000 }] };
    },
  });
  await cappedEnsure(state.live);
  assert.equal(apiUrls.length, 1);
  for (let i = 0; i < 5; i++) await runNextTimer();
  assert.equal(apiUrls.length, 4, "最多静默重取 3 次（含首请求共 4 次）");
  assert.equal(timers.size, 0);

  // 目标切换或 dispose 时立即停止，不再发起新请求
  state.specialistRunes.clear();
  apiUrls.length = 0;
  await cappedEnsure(state.live);
  assert.equal(timers.size, 1);
  state.destroyed = true;
  await runNextTimer();
  assert.equal(apiUrls.length, 1, "dispose 后不得再发段位重取请求");
});
