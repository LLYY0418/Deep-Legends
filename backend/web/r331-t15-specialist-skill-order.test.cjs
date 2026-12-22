"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const vm = require("node:vm");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");
const runtime = compileFromSource(read("runtime.js"), ["skillPriority"], {});
const announcementsAPI = require("./announcements.js");

const gameplaySource = read("gameplay.js");
const compile = (names, deps) => compileFromSource(gameplaySource, names, deps);

function loadSpecialistRunesModule() {
  const ctx = { window: { deepLegendsSections: { register() {} } }, setTimeout, clearTimeout, Date, URLSearchParams, Map, Set, Number, String, Array, Object, Math, Promise, JSON, Error, RegExp };
  vm.runInNewContext(read("live-specialist-runes.js"), ctx);
  return ctx.window.deepLegendsSpecialistRunes;
}

test("R331 T15 绝活哥行与职业选手共用 renderProSkillOrder，无加点时不渲染空块", () => {
  const state = {
    selectedRecommendation: "spec-with-skills",
    specialistPlayerTabs: new Map(),
    settings: {},
  };
  const fn = compile(
    ["renderSpecialistPlayers", "renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder", "proRuneRecordLabel"],
    {
      state,
      window: { deepLegendsRuntime: runtime },
      escapeHTML,
      specialistRequestTarget: () => ({ key: "157:mid" }),
      proRequestTarget: () => null,
      championDisplayName: () => "亚索",
      positionLabel: (p) => p,
      livePositionDisplay: (p) => p,
      iconFigure: () => "<icon></icon>",
      runeConfigurationTitle: () => "致命节奏 + 坚决",
      privacyName: () => "对手",
      rankTitle: () => "王者",
      rankCrestIcon: () => "",
      renderUnifiedRuneBoard: () => "<div class=\"unified-rune-board\"></div>",
      renderItemIcon: (id) => `<item>${id}</item>`,
      renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
    }
  );

  const specWithSkills = {
    key: "spec-with-skills",
    playerName: "绝活哥A",
    championId: 157,
    position: "mid",
    result: "win",
    itemIds: [3006, 3031],
    starterItemIds: [1055, 2003],
    build: { skillOrder: ["Q", "E", "W", "Q", "Q", "R", "Q", "E", "Q", "E"] },
  };
  const specWithoutSkills = {
    key: "spec-no-skills",
    playerName: "绝活哥A",
    championId: 157,
    position: "mid",
    result: "loss",
    itemIds: [3006],
    starterItemIds: [1055],
    build: { skillOrder: [] },
  };

  const html = fn.renderSpecialistPlayers([specWithSkills, specWithoutSkills], "specialist");
  const dom = new JSDOM(html);
  try {
    const rows = [...dom.window.document.querySelectorAll(".specialist-game-row")];
    assert.equal(rows.length, 2);

    // 有加点的绝活哥行：包含 has-skills、sg-skills、主副摘要与 10 个加点格。
    const firstRunes = rows[0].querySelector(".specialist-game-runes");
    assert.equal(firstRunes.classList.contains("has-skills"), true);
    assert.ok(rows[0].querySelector(".sg-skills"));
    assert.match(rows[0].querySelector(".skill-priority-summary").textContent, /主Q副E/);
    assert.equal(rows[0].querySelectorAll(".sg-skills .skill-order span").length, 10);

    // 无加点的绝活哥行：不加 has-skills，不渲染 .sg-skills 空块。
    const secondRunes = rows[1].querySelector(".specialist-game-runes");
    assert.equal(secondRunes.classList.contains("has-skills"), false);
    assert.equal(rows[1].querySelector(".sg-skills"), null);
  } finally {
    dom.window.close();
  }
});

test("R331 T15 绝活哥异步补取加点：局部更新不跳动选中态、出门装已有时也补取、明确无加点后不循环", async () => {
  const dom = new JSDOM(`
    <div id="live">
      <div class="specialist-game-row is-selected" role="radio" aria-checked="true" data-rune-choice="spec-1">
        <div class="specialist-game-runes">
          <div class="unified-rune-board"></div>
          <div class="specialist-game-footer">
            <div class="sg-items"><span class="sg-label">最终装备</span><div class="sg-icons"></div></div>
          </div>
        </div>
      </div>
      <div class="specialist-game-row" role="radio" aria-checked="false" data-rune-choice="spec-2">
        <div class="specialist-game-runes">
          <div class="unified-rune-board"></div>
          <div class="specialist-game-footer">
            <div class="sg-items sg-starters"><span class="sg-label">出门装</span><div class="sg-icons"></div></div>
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
    const firstRowBefore = doc.querySelector('[data-rune-choice="spec-1"]');
    const runes = [
      // spec-1：出门装和加点都缺失
      { key: "spec-1", playedAt: 1700000001000, itemIds: [3006] },
      // spec-2：出门装已有，但加点缺失（旧缓存场景）
      { key: "spec-2", playedAt: 1700000002000, itemIds: [3006], starterItemIds: [1055] },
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
    const renderers = compile(
      ["renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"],
      {
        state,
        document: doc,
        window: { deepLegendsRuntime: runtime },
        escapeHTML,
        renderItemIcon: (id) => `<item>${id}</item>`,
        renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
      }
    );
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
        const key = payload.rows[0]?.key;
        if (key === "spec-1") {
          return {
            starters: [{ key: "spec-1", playedAt: 1700000001000, starterItemIds: [1055, 2003], skillOrder: ["Q", "W", "E", "Q", "Q", "R"] }],
            failed: [],
          };
        }
        // spec-2 后端明确省略 skillOrder（表示该局无加点）
        return {
          starters: [{ key: "spec-2", playedAt: 1700000002000, starterItemIds: [1055] }],
          failed: [],
        };
      },
    });

    await fn.ensureRuneStarterItems(state.live);
    assert.equal(apiCalls.length, 2, "T24 改为逐行请求，两行各发 1 次请求");
    assert.deepEqual(apiCalls.map((c) => c.rows.map((r) => r.key)), [["spec-1"], ["spec-2"]]);

    // spec-1 局部补上出门装和技能加点，节点未重建、选中状态不变。
    const firstRowAfter = doc.querySelector('[data-rune-choice="spec-1"]');
    assert.equal(firstRowAfter, firstRowBefore);
    assert.equal(firstRowAfter.classList.contains("is-selected"), true);
    assert.equal(firstRowAfter.getAttribute("aria-checked"), "true");
    assert.ok(firstRowAfter.querySelector(".sg-starters"));
    assert.ok(firstRowAfter.querySelector(".sg-skills"));
    assert.equal(firstRowAfter.querySelector(".specialist-game-runes").classList.contains("has-skills"), true);
    assert.equal(firstRowAfter.querySelectorAll(".sg-skills .skill-order span").length, 6);

    // spec-2 后端无加点：写入空数组 []，不渲染 .sg-skills，也不加 has-skills。
    assert.deepEqual(runes[1].build.skillOrder, []);
    const secondRow = doc.querySelector('[data-rune-choice="spec-2"]');
    assert.equal(secondRow.querySelector(".sg-skills"), null);
    assert.equal(secondRow.querySelector(".specialist-game-runes").classList.contains("has-skills"), false);

    // 再次触发补取：两条均已完成，不再发任何请求。
    await fn.ensureRuneStarterItems(state.live);
    assert.equal(apiCalls.length, 2);

    // retainRuneStarterItems 同步保留出门装与加点（包括 spec-2 的空数组 []）。
    const refreshed = [
      { key: "spec-1", playedAt: 1700000001000 },
      { key: "spec-2", playedAt: 1700000002000 },
    ];
    mod.retainRuneStarterItems(refreshed, runes);
    fn.dispose();
    assert.deepEqual(refreshed[0].starterItemIds, [1055, 2003]);
    assert.deepEqual(refreshed[0].build.skillOrder, ["Q", "W", "E", "Q", "Q", "R"]);
    assert.deepEqual(refreshed[1].starterItemIds, [1055]);
    assert.deepEqual(refreshed[1].build.skillOrder, []);
  } finally {
    dom.window.close();
  }
});

test("R331 T15 职业选手出门装补取不受绝活哥加点条件影响", async () => {
  const dom = new JSDOM('<div id="live"><div class="specialist-game-row" data-rune-choice="pro-1"><div class="specialist-game-runes"></div></div></div>');
  try {
    const doc = dom.window.document;
    Object.defineProperty(doc, "hidden", { value: false });
    const proRunes = [{ key: "pro-1", playedAt: 1700000001000, starterItemIds: [1055] }];
    const state = {
      section: "live",
      runeSourceTab: "pro",
      liveGameGeneration: 1,
      live: { phase: "ChampSelect" },
      runeStarterRequests: new Map(),
      controllers: new Map(),
    };
    let calls = 0;
    const mod = loadSpecialistRunesModule();
    const fn = mod.createRuneRowFill({
      state,
      document: doc,
      window: dom.window,
      nodes: { liveContent: doc.getElementById("live") },
      setTimeout: () => 0,
      clearTimeout: () => {},
      fetch: () => Promise.resolve({ ok: true }),
      proRequestTarget: () => ({ key: "64:mid", championId: 64, position: "mid" }),
      proRunesFor: () => proRunes,
      specialistRequestTarget: () => null,
      specialistRunesFor: () => [],
      renderRuneEquipment: () => "",
      renderProSkillOrder: () => "",
      prepareImages: () => {},
      rememberLiveRecommendationMarkup: () => {},
      escapeHTML,
      api: async () => {
        calls++;
        return { starters: [], failed: [] };
      },
    });
    await fn.ensureRuneStarterItems(state.live);
    fn.dispose();
    assert.equal(calls, 0, "职业选手已有出门装时不应因无 skillOrder 触发补取");
  } finally {
    dom.window.close();
  }
});

test("R331 T15 公告空列表下不弹窗、不报错、没有未读标记", async () => {
  const bundled = require("../announcements/announcements.json");
  assert.ok(Array.isArray(bundled));
  assert.equal(bundled.some((item) => item.id === "cn-history-evening-20261014"), false);

  const dom = new JSDOM(
    '<button id="announcements-button"></button><dialog id="announcements-dialog"><button data-announcements-close></button><div data-announcements-content></div></dialog>',
    { url: "https://fixture.test" }
  );
  const w = dom.window;
  try {
    const memory = new Map();
    Object.defineProperty(w, "localStorage", { value: { getItem: (k) => memory.get(k), setItem: (k, v) => memory.set(k, v) } });
    Object.defineProperty(w.document, "hidden", { value: false });
    w.AbortSignal = AbortSignal;
    w.setInterval = () => 1;
    w.clearInterval = () => {};
    w.fetch = async (url) => ({
      ok: true,
      json: async () => (url.includes("/phase") ? { phase: "None" } : { announcements: [], source: "bundled" }),
    });
    const dialog = w.document.querySelector("#announcements-dialog");
    dialog.showModal = function () { this.open = true; };
    dialog.close = function () { this.open = false; };

    const mounted = announcementsAPI.mount(w);
    for (let i = 0; i < 6; i++) await new Promise(setImmediate);

    assert.equal(dialog.open, false);
    assert.equal(w.document.querySelector("#announcements-button").classList.contains("has-announcement-unread"), false);
    assert.equal(w.document.querySelector("#announcements-button").dataset.tooltip, "公告");

    // 手动打开时正常显示空态，不报错。
    mounted.open();
    assert.equal(dialog.open, true);
    assert.match(w.document.querySelector("[data-announcements-content]").textContent, /暂无公告/);
  } finally {
    w.close();
  }
});
