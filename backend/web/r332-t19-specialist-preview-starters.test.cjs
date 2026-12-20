"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");
const runtime = compileFromSource(read("runtime.js"), ["skillPriority"], {});

const gameplaySource = read("gameplay.js");
const compile = (names, deps) => compileFromSource(gameplaySource, names, deps);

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
    const fn = compile(
      ["retainRuneStarterItems", "clearRuneStarterRetries", "runeStarterTargetActive", "ensureRuneStarterItems", "patchRuneStarterEquipment", "renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"],
      {
        state,
        document: doc,
        window: { deepLegendsRuntime: runtime },
        nodes: { liveContent },
        escapeHTML,
        setTimeout: () => 0,
        clearTimeout: () => {},
        specialistRequestTarget: () => ({ key: "64:mid", championId: 64, position: "mid" }),
        specialistRunesFor: () => runes,
        proRequestTarget: () => null,
        proRunesFor: () => [],
        renderItemIcon: (id) => `<item>${id}</item>`,
        renderSummonerSpellIcon: (id) => `<spell>${id}</spell>`,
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
          };
        },
      }
    );

    await fn.ensureRuneStarterItems(state.live);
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
  const { retainRuneStarterItems } = compile(["retainRuneStarterItems"], {});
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
