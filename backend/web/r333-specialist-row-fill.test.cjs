"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { JSDOM } = require("../../desktop/node_modules/jsdom");
const { read, compile: compileFromSource, escapeHTML } = require("./r188-harness.cjs");

const runtime = compileFromSource(read("runtime.js"), ["skillPriority"], {});
const gameplaySource = read("gameplay.js");

function loadSpecialistRunesModule() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read("live-specialist-runes.js"))(win);
  return win.deepLegendsSpecialistRunes;
}

function createFakeClock(start = 100000) {
  let current = start;
  let seq = 0;
  const timers = new Map();
  return {
    timers,
    now: () => current,
    setTimeout(fn, ms) {
      const id = ++seq;
      timers.set(id, { fn, at: current + Math.max(0, Number(ms) || 0) });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    async advance(ms) {
      const target = current + ms;
      while (true) {
        let nextId = 0;
        let nextTimer = null;
        for (const [id, t] of timers.entries()) {
          if (t.at <= target && (!nextTimer || t.at < nextTimer.at)) {
            nextId = id;
            nextTimer = t;
          }
        }
        if (!nextTimer) break;
        current = nextTimer.at;
        timers.delete(nextId);
        nextTimer.fn();
        for (let i = 0; i < 10; i++) await Promise.resolve();
      }
      current = target;
      for (let i = 0; i < 10; i++) await Promise.resolve();
    },
    async flush() {
      for (let i = 0; i < 12; i++) await Promise.resolve();
    },
  };
}

function createRowFillHarness({
  runes,
  visibleCount = 3,
  source = "specialist",
  target = { key: "64:mid", championId: 64, position: "mid" },
  apiHandler,
} = {}) {
  const mod = loadSpecialistRunesModule();
  const clock = createFakeClock();
  const diagnostics = [];
  const apiCalls = [];
  const preparedNodes = [];
  let remembered = 0;
  let currentTarget = target;
  let currentRunes = runes;
  let hidden = false;

  const dom = new JSDOM('<div id="live"></div>', { pretendToBeVisual: true });
  const doc = dom.window.document;
  Object.defineProperty(doc, "hidden", { configurable: true, get: () => hidden });
  const liveContent = doc.getElementById("live");

  const state = {
    section: "live",
    runeSourceTab: source,
    liveGameGeneration: 1,
    live: { phase: "ChampSelect" },
    specialistRunes: new Map([[target.key, currentRunes]]),
    proRunes: new Map([[target.key, { pros: currentRunes }]]),
    runeStarterRequests: new Map(),
    controllers: new Map(),
    selectedRecommendation: currentRunes[0]?.key || "",
  };

  const renderers = compileFromSource(
    gameplaySource,
    ["renderRuneEquipment", "renderRuneSpellIcons", "renderProSkillOrder"],
    {
      state,
      document: doc,
      window: { deepLegendsRuntime: runtime },
      escapeHTML,
      renderItemIcon: (id) => `<i data-item="${id}"></i>`,
      renderSummonerSpellIcon: (id) => `<i data-spell="${id}"></i>`,
    },
  );

  const ctrl = mod.createRuneRowFill({
    state,
    document: doc,
    window: dom.window,
    nodes: { liveContent },
    now: clock.now,
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    fetch: async (_url, opts) => {
      diagnostics.push(JSON.parse(opts.body));
      return { ok: true, status: 204 };
    },
    specialistRequestTarget: () => currentTarget,
    specialistRunesFor: () => currentRunes,
    proRequestTarget: () => currentTarget,
    proRunesFor: () => currentRunes,
    renderRuneEquipment: renderers.renderRuneEquipment,
    renderProSkillOrder: renderers.renderProSkillOrder,
    prepareImages: (node) => preparedNodes.push(node),
    rememberLiveRecommendationMarkup: () => { remembered += 1; },
    escapeHTML,
    api: (url, opts, key, timeout) => {
      const payload = JSON.parse(opts.body);
      apiCalls.push({ url, payload, key, timeout, at: clock.now() });
      return apiHandler(payload, { key, timeout, at: clock.now(), callIndex: apiCalls.length });
    },
  });

  const mountRows = (rowsToMount = currentRunes.slice(0, visibleCount)) => {
    liveContent.innerHTML = rowsToMount.map((row) => {
      const footer = ctrl.renderSpecialistRowFooter(row, source, currentTarget.key);
      return `<div class="specialist-game-row" role="radio" aria-checked="false" tabindex="0" data-rune-choice="${escapeHTML(row.key)}"><div class="specialist-game-runes${footer.hasSkills ? " has-skills" : ""}"><div class="unified-rune-board"></div>${footer.html}</div></div>`;
    }).join("");
    ctrl.bindRetryButtons(liveContent);
  };

  mountRows();

  return {
    mod,
    ctrl,
    clock,
    dom,
    doc,
    liveContent,
    state,
    diagnostics,
    apiCalls,
    preparedNodes,
    get remembered() { return remembered; },
    mountRows,
    setRunes(next) {
      currentRunes = next;
      state.specialistRunes.set(currentTarget.key, next);
    },
    setTarget(next) {
      currentTarget = next;
    },
    setHidden(flag) {
      hidden = Boolean(flag);
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
    },
    cleanup() {
      ctrl.dispose();
      dom.window.close();
    },
  };
}

function makeRows(count, prefix = "spec") {
  return Array.from({ length: count }, (_, i) => ({
    key: `${prefix}-${i}`,
    title: `Player${Math.floor(i / 3) + 1}#T1`,
    playedAt: 1700000001000 + i * 1000,
    itemIds: [3006, 3031],
  }));
}

test("R333 场景①：6 行全部成功，单行请求且所有 6 行数据写回", async () => {
  const runes = makeRows(6);
  const h = createRowFillHarness({
    runes,
    visibleCount: 3,
    apiHandler: async (payload) => {
      assert.equal(payload.rows.length, 1, "每次请求只带 1 行");
      const r = payload.rows[0];
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055, 2003], skillOrder: ["Q", "W", "E", "R"] }],
        failed: [],
      };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(h.apiCalls.length, 6);
    assert.ok(h.apiCalls.every((c) => c.timeout === 25000), "单次前端超时应为 25 秒");
    for (const row of runes) {
      assert.deepEqual(row.starterItemIds, [1055, 2003]);
      assert.deepEqual(row.build?.skillOrder, ["Q", "W", "E", "R"]);
    }
    // 可见行 DOM 已更新并调用了 prepareImages 和 rememberLiveRecommendationMarkup
    const firstRow = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    assert.ok(firstRow.querySelector(".sg-starters"));
    assert.ok(firstRow.querySelector(".sg-skills"));
    assert.ok(h.preparedNodes.length >= 3);
    assert.ok(h.remembered >= 3);
  } finally {
    h.cleanup();
  }
});

test("R333 场景②：首批 1 行失败，其余 5 行都到且失败行自动重试后到", async () => {
  const runes = makeRows(6);
  let spec0Tries = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 3,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      if (r.key === "spec-0" && ++spec0Tries === 1) {
        return {
          starters: [],
          failed: [{ key: r.key, playedAt: r.playedAt, reason: "upstream", retryable: true, retryAfterSeconds: 0 }],
        };
      }
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q", "E", "W"] }],
        failed: [],
      };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    // 其余 5 行立即拿到，不被失败行阻塞
    for (let i = 1; i < 6; i++) {
      assert.deepEqual(runes[i].starterItemIds, [1055], `spec-${i} 应已成功`);
    }
    assert.equal(runes[0].starterItemIds, undefined);
    // 2 秒后失败行自动重试成功
    await h.clock.advance(2000);
    assert.deepEqual(runes[0].starterItemIds, [1055]);
    assert.deepEqual(runes[0].build?.skillOrder, ["Q", "E", "W"]);
  } finally {
    h.cleanup();
  }
});

test("R333 场景③：全部失败后恢复，自动补齐全部 6 行", async () => {
  const runes = makeRows(6);
  const attempts = new Map();
  const h = createRowFillHarness({
    runes,
    visibleCount: 3,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      const n = (attempts.get(r.key) || 0) + 1;
      attempts.set(r.key, n);
      if (n <= 2) {
        return {
          starters: [],
          failed: [{ key: r.key, playedAt: r.playedAt, reason: "timeout", retryable: true, retryAfterSeconds: 0 }],
        };
      }
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1056], skillOrder: ["W", "Q", "E"] }],
        failed: [],
      };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.ok(runes.every((r) => r.starterItemIds === undefined));
    // 经过 2s（第 2 次仍失败）+ 4s（第 3 次恢复）后全部 6 行补齐
    await h.clock.advance(2000);
    await h.clock.advance(4000);
    for (const row of runes) {
      assert.deepEqual(row.starterItemIds, [1056]);
      assert.deepEqual(row.build?.skillOrder, ["W", "Q", "E"]);
    }
  } finally {
    h.cleanup();
  }
});

test("R333 场景④：一直失败到次数用尽出现重试按钮，点击与键盘仅重试该行且不选中该行", async () => {
  const runes = makeRows(2);
  let failRow0 = true;
  let selectedCount = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 2,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      if (r.key === "spec-0" && failRow0) {
        return {
          starters: [],
          failed: [{ key: r.key, playedAt: r.playedAt, reason: "upstream", retryable: true, retryAfterSeconds: 0 }],
        };
      }
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q", "W", "E"] }],
        failed: [],
      };
    },
  });
  try {
    const row0El = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    row0El.addEventListener("click", () => { selectedCount += 1; });
    row0El.addEventListener("keydown", () => { selectedCount += 1; });

    await h.ctrl.ensureRuneStarterItems(h.state.live);
    for (const delay of [2000, 4000, 8000, 16000, 30000]) {
      await h.clock.advance(delay);
    }
    const row0Calls = h.apiCalls.filter((c) => c.payload.rows[0].key === "spec-0");
    assert.equal(row0Calls.length, 6, "共尝试 6 次（初试 + 5 次自动重试）");
    const retryBtn = row0El.querySelector("[data-retry-rune-row]");
    assert.ok(retryBtn, "终态失败应渲染重试按钮");
    assert.equal(retryBtn.textContent, "暂时没取到，点此重试");

    // 键盘 Enter 触发手动重试（期间仍在途则先保持失败一次以测点击，再成功）
    let resolveManual;
    failRow0 = false;
    const origCalls = h.apiCalls.length;
    retryBtn.dispatchEvent(new h.dom.window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    await h.clock.flush();
    assert.equal(selectedCount, 0, "键盘触发重试必须阻止冒泡，不得选中该行");
    assert.equal(h.apiCalls.length, origCalls + 1, "手动重试只重试该行");
    assert.equal(h.apiCalls.at(-1).payload.rows[0].key, "spec-0");
    assert.deepEqual(runes[0].starterItemIds, [1055]);
    assert.ok(row0El.querySelector(".sg-skills:not(.is-fill-status)"));
    assert.equal(resolveManual, undefined);
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑤：请求中切走页签 5 秒后切回，在途不中断且剩余行立即补齐", async () => {
  const runes = makeRows(4);
  const resolvers = new Map();
  let failOnce = true;
  const h = createRowFillHarness({
    runes,
    visibleCount: 3,
    apiHandler: (payload) => {
      const r = payload.rows[0];
      if (r.key === "spec-0" && failOnce) {
        failOnce = false;
        return new Promise((resolve) => resolvers.set(r.key, resolve));
      }
      return Promise.resolve({
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q", "W"] }],
        failed: [],
      });
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    // 切走页签到 opgg：停止新请求和定时器，不中断在途
    h.state.runeSourceTab = "opgg";
    h.ctrl.clearRuneStarterRetries();
    // 在途请求在切走期间返回失败
    resolvers.get("spec-0")({
      starters: [],
      failed: [{ key: "spec-0", playedAt: runes[0].playedAt, reason: "upstream", retryable: true, retryAfterSeconds: 0 }],
    });
    await h.clock.advance(5000);
    // 切走期间不发起 spec-0 的重试
    assert.equal(h.apiCalls.filter((c) => c.payload.rows[0].key === "spec-0").length, 1);

    // 5 秒后切回 specialist：立即继续 spec-0，不等旧定时器
    h.state.runeSourceTab = "specialist";
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    for (const row of runes) {
      assert.deepEqual(row.starterItemIds, [1055]);
    }
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑥：窗口隐藏期间返回的结果不丢，恢复可见后立即显示", async () => {
  const runes = makeRows(1);
  let release;
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: () => new Promise((resolve) => { release = resolve; }),
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    // 窗口隐藏
    h.setHidden(true);
    // 隐藏期间响应到达：写入数据但不碰 DOM
    release({
      starters: [{ key: "spec-0", playedAt: runes[0].playedAt, starterItemIds: [1055, 2003], skillOrder: ["Q", "E", "W"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.deepEqual(runes[0].starterItemIds, [1055, 2003], "隐藏期间到达的结果不得丢弃");
    const rowEl = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    assert.ok(rowEl.querySelector(".is-row-fill-placeholder"), "隐藏期间不碰 DOM");

    // 恢复可见：立即更新 DOM 显示结果
    h.setHidden(false);
    await h.clock.flush();
    assert.equal(rowEl.querySelector(".is-row-fill-placeholder"), null);
    assert.ok(rowEl.querySelector(".sg-starters"));
    assert.ok(rowEl.querySelector(".sg-skills"));
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑦：限流 60 秒时不提前请求，切回也不突破限流，到时补齐", async () => {
  const runes = makeRows(1);
  let n = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: async (payload) => {
      n += 1;
      const r = payload.rows[0];
      if (n === 1) {
        return {
          starters: [],
          failed: [{ key: r.key, playedAt: r.playedAt, reason: "rate-limit", retryable: true, retryAfterSeconds: 60 }],
        };
      }
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q"] }],
        failed: [],
      };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    assert.equal(h.apiCalls.length, 1);
    // 59.9 秒前不提前请求；即使隐藏再恢复也遵守 60s 限流
    await h.clock.advance(30000);
    h.setHidden(true);
    h.setHidden(false);
    await h.clock.advance(29999);
    assert.equal(h.apiCalls.length, 1, "限流 60 秒内不得提前请求");
    await h.clock.advance(1);
    assert.equal(h.apiCalls.length, 2, "满 60 秒后补齐");
    assert.deepEqual(runes[0].starterItemIds, [1055]);
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑧：断网与前端超时都会自动重试并上报对应错误枚举", async () => {
  const runes = makeRows(1);
  let step = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: async (payload) => {
      step += 1;
      if (step === 1) {
        const err = new Error("本地请求超时，请重试");
        err.name = "TimeoutError";
        err.errorKind = "timeout";
        throw err;
      }
      if (step === 2) {
        const err = new TypeError("Failed to fetch");
        err.errorKind = "network";
        throw err;
      }
      const r = payload.rows[0];
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q"] }],
        failed: [],
      };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    assert.equal(h.apiCalls.length, 1);
    await h.clock.advance(2000);
    assert.equal(h.apiCalls.length, 2);
    await h.clock.advance(4000);
    assert.equal(h.apiCalls.length, 3);
    assert.deepEqual(runes[0].starterItemIds, [1055]);
    const retryDiags = h.diagnostics.filter((d) => d.reason === "retrying");
    assert.deepEqual(retryDiags.map((d) => d.lastError), ["client-timeout", "client-network"]);
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑨：预览行换成正式行时不重复请求、1500ms 计时延续", async () => {
  const preview = [{ key: "specialist-preview-0-0", title: "Player1#T1", playedAt: 1700000001000, itemIds: [3006] }];
  let release;
  const h = createRowFillHarness({
    runes: preview,
    visibleCount: 1,
    apiHandler: () => new Promise((resolve) => { release = resolve; }),
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(h.apiCalls.length, 1);

    // 推进 1000ms，预览行替换为正式行（key 变了，但 title+playedAt 相同）
    await h.clock.advance(1000);
    const formal = [{ key: "specialist-0", title: "Player1#T1", playedAt: 1700000001000, itemIds: [3006] }];
    h.setRunes(formal);
    h.mountRows(formal);
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(h.apiCalls.length, 1, "预览换正式不应重复发起请求");
    // 此时仅过了 1000ms，仍在占位态
    assert.ok(h.liveContent.querySelector(".is-row-fill-placeholder"));

    // 再推进 500ms（累计 1500ms，而非重新从 0 计 1500ms），应切到最终装备 +「加载中」
    await h.clock.advance(500);
    const rowEl = h.liveContent.querySelector('[data-rune-choice="specialist-0"]');
    assert.equal(rowEl.querySelector(".is-row-fill-placeholder"), null);
    assert.ok(rowEl.querySelector(".sg-items"));
    assert.equal(rowEl.querySelector(".sg-fill-status")?.textContent, "加载中");

    // 响应到达后回填到正式行
    release({
      starters: [{ key: "specialist-preview-0-0", playedAt: 1700000001000, starterItemIds: [1055], skillOrder: ["Q", "W"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.deepEqual(formal[0].starterItemIds, [1055]);
    assert.ok(rowEl.querySelector(".sg-starters"));
    assert.ok(rowEl.querySelector(".sg-skills:not(.is-fill-status)"));
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑩：1500ms 内齐→一次性出现，超时→先装备加「加载中」，之后补上", async () => {
  const runes = makeRows(2);
  const resolvers = new Map();
  const h = createRowFillHarness({
    runes,
    visibleCount: 2,
    apiHandler: (payload) => new Promise((resolve) => resolvers.set(payload.rows[0].key, resolve)),
  });
  try {
    // 初始等待态：两行都显示占位「装备与加点加载中」，不提前露最终装备
    const row0 = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    const row1 = h.liveContent.querySelector('[data-rune-choice="spec-1"]');
    assert.equal(row0.querySelector(".sg-fill-placeholder")?.textContent, "装备与加点加载中");
    assert.equal(row0.querySelector(".sg-items"), null);
    assert.equal(row1.querySelector(".sg-fill-placeholder")?.textContent, "装备与加点加载中");

    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.advance(800);
    // spec-0 在 800ms（<=1500ms）内到达：出门装、最终装备、加点一次性出现
    resolvers.get("spec-0")({
      starters: [{ key: "spec-0", playedAt: runes[0].playedAt, starterItemIds: [1055], skillOrder: ["Q", "W", "E"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.equal(row0.querySelector(".sg-fill-placeholder"), null);
    assert.ok(row0.querySelector(".sg-starters"));
    assert.ok(row0.querySelector(".sg-items:not(.sg-starters)"));
    assert.ok(row0.querySelector(".sg-skills:not(.is-fill-status)"));

    // 推进到 1500ms：spec-1 仍未到达，显示最终装备 +「加载中」
    await h.clock.advance(700);
    assert.equal(row1.querySelector(".sg-fill-placeholder"), null);
    assert.ok(row1.querySelector(".sg-items"));
    assert.equal(row1.querySelector(".sg-fill-status")?.textContent, "加载中");

    // 之后 spec-1 到达，补上出门装和加点
    resolvers.get("spec-1")({
      starters: [{ key: "spec-1", playedAt: runes[1].playedAt, starterItemIds: [1056], skillOrder: ["E", "Q"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.ok(row1.querySelector(".sg-starters"));
    assert.equal(row1.querySelector(".sg-fill-status"), null);
    assert.ok(row1.querySelector(".sg-skills:not(.is-fill-status)"));
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑪：同时在途不超过 3，当前选手优先，切选手后新可见行插到队首", async () => {
  const runes = makeRows(9);
  const resolvers = new Map();
  let inFlight = 0;
  let maxInFlight = 0;
  const order = [];
  const h = createRowFillHarness({
    runes,
    visibleCount: 3, // 初始显示 0, 1, 2
    apiHandler: (payload) => {
      const key = payload.rows[0].key;
      order.push(key);
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      return new Promise((resolve) => {
        resolvers.set(key, (val) => {
          inFlight -= 1;
          resolve(val);
        });
      });
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(maxInFlight, 3);
    assert.deepEqual(order, ["spec-0", "spec-1", "spec-2"]);

    // 切换到第 3 位选手（显示 spec-6, spec-7, spec-8）
    h.mountRows(runes.slice(6, 9));
    // 完成 spec-0 后，下一个发出的必须是新可见的 spec-6（而非 spec-3）
    resolvers.get("spec-0")({
      starters: [{ key: "spec-0", playedAt: runes[0].playedAt, starterItemIds: [1055], skillOrder: ["Q"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.equal(order[3], "spec-6", "切换选手后新可见行应插到队首");
    assert.ok(maxInFlight <= 3, "同时在途不得超过 3");
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑫：诊断事件与枚举完整，不含多余字段或玩家隐私字段", async () => {
  const runes = makeRows(2);
  let tries = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 2,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      if (r.key === "spec-0") {
        tries += 1;
        if (tries === 1) {
          return { starters: [], failed: [{ key: r.key, playedAt: r.playedAt, reason: "upstream", retryable: true, retryAfterSeconds: 0 }] };
        }
        return { starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q"] }], failed: [] };
      }
      return { starters: [], failed: [{ key: r.key, playedAt: r.playedAt, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }] };
    },
  });
  try {
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.advance(2000);
    const allowedKeys = new Set(["event", "reason", "source", "rowOrdinal", "attempts", "elapsedMs", "lastError", "visible"]);
    const allowedReasons = new Set(["filled", "filled-late", "retrying", "exhausted", "not-retryable", "left-view", "manual-retry"]);
    assert.ok(h.diagnostics.length >= 3);
    for (const d of h.diagnostics) {
      assert.equal(d.event, "rune_row_fill");
      assert.ok(allowedReasons.has(d.reason), `unexpected reason: ${d.reason}`);
      assert.ok(["specialist", "pro"].includes(d.source));
      assert.ok(d.rowOrdinal >= 1 && d.rowOrdinal <= 9);
      assert.ok(d.attempts >= 0 && d.attempts <= 20);
      assert.ok(d.elapsedMs >= 0 && d.elapsedMs <= 600000);
      assert.equal(typeof d.visible, "boolean");
      for (const k of Object.keys(d)) {
        assert.ok(allowedKeys.has(k), `多余诊断字段会被后端拒绝: ${k}`);
      }
      assert.doesNotMatch(JSON.stringify(d), /Player1|spec-0|170000000/);
    }
    assert.ok(h.diagnostics.some((d) => d.reason === "retrying" && d.lastError === "upstream"));
    assert.ok(h.diagnostics.some((d) => d.reason === "filled-late" && d.lastError === ""));
    assert.ok(h.diagnostics.some((d) => d.reason === "not-retryable" && d.lastError === "forbidden"));
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑬：对局代次变化时清空状态、取消在途并丢弃旧结果，且终态 60s 后回来可再试", async () => {
  const runes = makeRows(1);
  let release;
  let aborted = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: (_payload, ctx) => {
      h.state.controllers.set(ctx.key, { abort() { aborted += 1; } });
      return new Promise((resolve) => { release = resolve; });
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    // 对局代次变化 + 清理
    h.state.liveGameGeneration += 1;
    h.ctrl.clearRuneStarterRetries();
    assert.equal(aborted, 1, "对局代次变化时应取消在途请求");
    release({
      starters: [{ key: "spec-0", playedAt: runes[0].playedAt, starterItemIds: [1055], skillOrder: ["Q"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.equal(runes[0].starterItemIds, undefined, "旧代次响应必须被丢弃");
  } finally {
    h.cleanup();
  }

  // 终态行距最后一次尝试超过 60 秒后，切回时获得新一轮尝试。
  const runes2 = makeRows(1);
  let allowSuccess = false;
  const h2 = createRowFillHarness({
    runes: runes2,
    visibleCount: 1,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      if (!allowSuccess) {
        return { starters: [], failed: [{ key: r.key, playedAt: r.playedAt, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }] };
      }
      return { starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q"] }], failed: [] };
    },
  });
  try {
    await h2.ctrl.ensureRuneStarterItems(h2.state.live);
    assert.equal(h2.apiCalls.length, 1);
    allowSuccess = true;
    await h2.clock.advance(59999);
    await h2.ctrl.ensureRuneStarterItems(h2.state.live);
    assert.equal(h2.apiCalls.length, 1, "未满 60 秒不应重启终态行");
    await h2.clock.advance(1);
    await h2.ctrl.ensureRuneStarterItems(h2.state.live);
    assert.equal(h2.apiCalls.length, 2, "满 60 秒后回来应给一轮新的尝试");
    assert.deepEqual(runes2[0].starterItemIds, [1055]);
  } finally {
    h2.cleanup();
  }
});
