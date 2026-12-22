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

test("R333 返工①：3 槽被旧英雄/旧来源占满时切英雄或切职业选手，新视图立即发请求并全部补齐", async () => {
  // 1A：切英雄
  const heroARunes = makeRows(3, "heroA");
  const heroBRunes = makeRows(3, "heroB");
  const resolvers = new Map();
  const h = createRowFillHarness({
    runes: heroARunes,
    visibleCount: 3,
    target: { key: "64:mid", championId: 64, position: "mid" },
    apiHandler: (payload) => {
      const key = payload.rows[0].key;
      return new Promise((resolve) => resolvers.set(key, resolve));
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(h.apiCalls.length, 3, "旧英雄占满 3 个槽位");

    // 切到英雄 B（同对局代次）
    h.setTarget({ key: "103:mid", championId: 103, position: "mid" });
    h.setRunes(heroBRunes);
    h.mountRows(heroBRunes);
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    const heroBCalls = h.apiCalls.filter((c) => c.payload.championId === 103);
    assert.equal(heroBCalls.length, 3, "切到新英雄后应立即发出 3 个请求，不被旧英雄占槽拖住");

    // 释放英雄 B 响应
    for (const row of heroBRunes) {
      resolvers.get(row.key)({ starters: [{ key: row.key, playedAt: row.playedAt, starterItemIds: [1056], skillOrder: ["Q", "W"] }], failed: [] });
    }
    await h.clock.flush();
    for (const row of heroBRunes) assert.deepEqual(row.starterItemIds, [1056]);
  } finally {
    h.cleanup();
  }

  // 1B：切到「职业选手」且全局 6 槽被占满后再释放时，finally 仍重新调度当前激活视图
  const specRunes = makeRows(3, "spec");
  const proRunes = makeRows(3, "pro");
  const resolvers2 = new Map();
  const h2 = createRowFillHarness({
    runes: specRunes,
    visibleCount: 3,
    source: "specialist",
    target: { key: "64:mid", championId: 64, position: "mid" },
    apiHandler: (payload) => {
      const key = payload.rows[0].key;
      return new Promise((resolve) => resolvers2.set(key, resolve));
    },
  });
  try {
    void h2.ctrl.ensureRuneStarterItems(h2.state.live);
    await h2.clock.flush();
    assert.equal(h2.apiCalls.length, 3);

    // 切到职业选手页签
    h2.state.runeSourceTab = "pro";
    h2.state.proRunes.set("64:mid", { pros: proRunes });
    h2.setRunes(proRunes);
    h2.mountRows(proRunes);
    void h2.ctrl.ensureRuneStarterItems(h2.state.live);
    await h2.clock.flush();
    const proCalls = h2.apiCalls.filter((c) => c.payload.source === "pro");
    assert.equal(proCalls.length, 3, "切到职业选手后应立即发出 3 个请求");
    for (const row of proRunes) {
      resolvers2.get(row.key)({ starters: [{ key: row.key, playedAt: row.playedAt, starterItemIds: [1055] }], failed: [] });
    }
    await h2.clock.flush();
    for (const row of proRunes) assert.deepEqual(row.starterItemIds, [1055]);
  } finally {
    h2.cleanup();
  }
});

test("R333 返工②：InProgress 离开对局页再切回（走真实 activateSection），重建定时器并补齐", async () => {
  const runes = makeRows(1);
  let calls = 0;
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: async (payload) => {
      calls += 1;
      const r = payload.rows[0];
      if (calls === 1) {
        return { starters: [], failed: [{ key: r.key, playedAt: r.playedAt, reason: "upstream", retryable: true, retryAfterSeconds: 0 }] };
      }
      return { starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q", "E"] }], failed: [] };
    },
  });
  try {
    h.state.live = { phase: "InProgress", available: true };
    h.state.beacon = { phase: "InProgress" };
    const { activateSection } = compileFromSource(gameplaySource, ["activateSection"], {
      state: h.state,
      clearRuneStarterRetries: h.ctrl.clearRuneStarterRetries,
      ensureRuneStarterItems: h.ctrl.ensureRuneStarterItems,
      clearTimeout: h.clock.clearTimeout,
      setPlayerGroupMenu: () => {},
      closeOverlay: () => {},
      renderBeacon: () => {},
      connected: () => true,
      renderLive: () => {}, // 模拟标记相同直接 return，不重绑
      liveSnapshotComplete: () => true,
      loadLive: () => {},
      ensureLiveRecommendations: () => {},
      scheduleLiveRefresh: () => {},
      overviewGroupForSection: () => "cn",
      activeTab: () => null,
      renderOverview: () => {},
    });

    // 首次失败进入 2s 退避与 1500ms 占位
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    assert.equal(calls, 1);

    // 切去总览页（清除所有定时器）
    activateSection("overview");
    assert.equal(h.clock.timers.size, 0, "离开对局页应清除定时器");

    // 推进 1600ms（已超过 1500ms 揭示窗口）后切回对局页
    await h.clock.advance(1600);
    activateSection("live");
    await h.clock.flush();
    assert.equal(calls, 2, "切回对局页后应立即恢复调度并补齐");
    assert.deepEqual(runes[0].starterItemIds, [1055]);
  } finally {
    h.cleanup();
  }
});

test("R333 返工③：manualRetryRow 遵守 3 并发上限并排在队首，真正发出后清标记", async () => {
  const runes = makeRows(5);
  const resolvers = new Map();
  let inFlight = 0;
  let maxInFlight = 0;
  let failRow0 = true;
  const order = [];
  const h = createRowFillHarness({
    runes,
    visibleCount: 5,
    apiHandler: (payload) => {
      const r = payload.rows[0];
      order.push(r.key);
      if (r.key === "spec-0" && failRow0) {
        return Promise.resolve({ starters: [], failed: [{ key: r.key, playedAt: r.playedAt, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }] });
      }
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      return new Promise((resolve) => {
        resolvers.set(`${r.key}:${order.length}`, (val) => {
          inFlight -= 1;
          resolve(val);
        });
      });
    },
  });
  try {
    // 启动：spec-0 立刻进入终态，spec-1/2/3 占满 3 个并发槽，spec-4 排队
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(inFlight, 3, "应有 3 个在途请求");
    assert.equal(maxInFlight, 3);

    // 点击 spec-0 重试按钮：不得超过 3 并发
    failRow0 = false;
    const retryBtn = h.liveContent.querySelector('[data-rune-choice="spec-0"] [data-retry-rune-row]');
    assert.ok(retryBtn);
    retryBtn.click();
    await h.clock.flush();
    assert.equal(maxInFlight, 3, "手动重试不得突破 3 并发上限");

    // 释放 1 个槽位：下一个发出的必须是手动重试的 spec-0（优先于排队的 spec-4）
    const firstKey = [...resolvers.keys()][0];
    resolvers.get(firstKey)({ starters: [{ key: "spec-1", playedAt: runes[1].playedAt, starterItemIds: [1055], skillOrder: ["Q"] }], failed: [] });
    await h.clock.flush();
    assert.equal(order.at(-1), "spec-0", "手动重试行应排在队首优先发出");
  } finally {
    h.cleanup();
  }
});

test("R333 返工④：非可见行入队不计 firstSeenAt，首次切到第 2 位选手仍享有 1500ms 整行等待", async () => {
  const runes = makeRows(6);
  const resolvers = new Map();
  const h = createRowFillHarness({
    runes,
    visibleCount: 3, // 仅选手 1 的 0,1,2 可见
    apiHandler: (payload) => {
      const key = payload.rows[0].key;
      return new Promise((resolve) => resolvers.set(key, resolve));
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    // 等待 2000ms（超过 1500ms）后再首次切到选手 2（行 3,4,5）
    await h.clock.advance(2000);
    h.mountRows(runes.slice(3, 6));
    const row3 = h.liveContent.querySelector('[data-rune-choice="spec-3"]');
    assert.equal(row3.querySelector(".sg-fill-placeholder")?.textContent, "装备与加点加载中", "首次切到第 2 位选手应从此刻开始 1500ms 整行等待");

    // 1000ms 后仍在等待窗口内
    await h.clock.advance(1000);
    assert.ok(row3.querySelector(".sg-fill-placeholder"));
    // 再过 500ms（累计 1500ms）才切到「加载中」
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.advance(500);
    assert.equal(row3.querySelector(".sg-fill-status")?.textContent, "加载中");
  } finally {
    h.cleanup();
  }
});

test("R333 返工⑤：局部补全同步 _livePanelMarkup 与 _liveMarkup，后续无变化 updateLivePanels 不重建行节点", async () => {
  const runes = makeRows(1);
  const h = createRowFillHarness({
    runes,
    visibleCount: 1,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      return { starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1055], skillOrder: ["Q", "W"] }], failed: [] };
    },
  });
  try {
    // 构造带 data-live-body 与 #recommendation-panel-runes 的真实面板壳
    const buildMarkup = () => {
      const footer = h.ctrl.renderSpecialistRowFooter(runes[0], "specialist", "64:mid");
      return `<div class="recommendation-area"><section id="recommendation-panel-runes" class="recommendation-panel"><div class="specialist-game-row" role="radio" aria-checked="false" tabindex="0" data-rune-choice="spec-0"><div class="specialist-game-runes${footer.hasSkills ? " has-skills" : ""}"><div class="unified-rune-board"></div>${footer.html}</div></div></section></div>`;
    };
    h.liveContent.innerHTML = `<div data-live-body>${buildMarkup()}</div>`;
    const liveFns = compileFromSource(gameplaySource, ["liveBodyChrome", "stampLiveRows", "preserveLiveImages", "patchLiveRosterPanel", "updateLivePanels"], {
      document: h.doc,
      nodes: { liveContent: h.liveContent },
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      bindLivePanelScope: () => {},
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      recordLiveRenderRebuild: () => {},
    });
    liveFns.stampLiveRows(h.liveContent);
    const rowBefore = h.liveContent.querySelector('[data-rune-choice="spec-0"]');

    // 执行局部补全
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.ok(rowBefore.querySelector(".sg-starters"));

    // 触发一次无内容变化的 updateLivePanels：行节点必须是同一个 DOM 对象
    liveFns.updateLivePanels(buildMarkup());
    const rowAfter = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    assert.equal(rowAfter, rowBefore, "局部补全后 updateLivePanels 不应重建行节点");
  } finally {
    h.cleanup();
  }
});

test("R333 返工⑥：同代次在途时换英雄，原英雄响应写回其缓存且不串写新英雄，换回直接可用", async () => {
  const heroARunes = makeRows(1, "heroA");
  const heroBRunes = makeRows(1, "heroB");
  let releaseA;
  const h = createRowFillHarness({
    runes: heroARunes,
    visibleCount: 1,
    target: { key: "64:mid", championId: 64, position: "mid" },
    apiHandler: (payload) => {
      if (payload.championId === 64) return new Promise((resolve) => { releaseA = resolve; });
      return new Promise(() => {});
    },
  });
  try {
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.equal(h.apiCalls.length, 1);

    // 切换到英雄 B
    h.setTarget({ key: "103:mid", championId: 103, position: "mid" });
    h.state.specialistRunes.set("103:mid", heroBRunes);
    h.setRunes(heroBRunes);
    h.mountRows(heroBRunes);

    // 英雄 A 的在途响应到达：应写回 heroARunes 缓存，绝不污染 heroBRunes
    releaseA({ starters: [{ key: "heroA-0", playedAt: heroARunes[0].playedAt, starterItemIds: [1055], skillOrder: ["Q", "W"] }], failed: [] });
    await h.clock.flush();
    assert.deepEqual(heroARunes[0].starterItemIds, [1055], "同代次原英雄响应应写回其自身缓存");
    assert.equal(heroBRunes[0].starterItemIds, undefined, "不得污染新英雄");

    // 换回英雄 A：数据已齐，不再重复发请求
    const callsBeforeBack = h.apiCalls.length;
    h.setTarget({ key: "64:mid", championId: 64, position: "mid" });
    h.setRunes(heroARunes);
    h.mountRows(heroARunes);
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    assert.equal(h.apiCalls.length, callsBeforeBack, "换回原英雄后数据已就绪，无需重复请求");
  } finally {
    h.cleanup();
  }
});

test("R333 复审：全局 6 槽被两个旧英雄占满时，切到第三个英雄立即让位取数，换回旧英雄仍能补齐", async () => {
  const heroes = [64, 103, 7].map((championId) => ({ championId, target: { key: `${championId}:mid`, championId, position: "mid" }, runes: makeRows(3, `hero${championId}`) }));
  let stuck = true;
  const h = createRowFillHarness({
    runes: heroes[0].runes,
    visibleCount: 3,
    target: heroes[0].target,
    apiHandler: (payload, ctx) => {
      const [row] = payload.rows;
      if (stuck && payload.championId !== 7) {
        return new Promise((_resolve, reject) => h.state.controllers.set(ctx.key, {
          abort() { const error = new Error("请求已取消"); error.name = "RequestCancelled"; reject(error); },
        }));
      }
      return Promise.resolve({ starters: [{ key: row.key, playedAt: row.playedAt, starterItemIds: [1056], skillOrder: ["Q", "W"] }], failed: [] });
    },
  });
  const show = async (hero) => {
    h.setTarget(hero.target);
    h.setRunes(hero.runes);
    h.mountRows(hero.runes);
    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
  };
  try {
    await show(heroes[0]);
    await show(heroes[1]);
    assert.equal(h.apiCalls.length, 6, "两个旧英雄占满全局 6 槽");
    await show(heroes[2]);
    for (const row of heroes[2].runes) assert.deepEqual(row.starterItemIds, [1056], "第三个英雄不必等旧请求超时");
    stuck = false;
    await show(heroes[0]);
    for (const row of heroes[0].runes) assert.deepEqual(row.starterItemIds, [1056], "被让位的旧英雄换回后重新取到");
  } finally {
    h.cleanup();
  }
});
