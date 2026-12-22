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

test("R333 场景④：多次失败保持空白并在后台继续带退避重试，恢复后自动补齐，切走即停", async () => {
  const runes = makeRows(2);
  let failRow0 = true;
  const h = createRowFillHarness({
    runes,
    visibleCount: 2,
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      if (r.key === "spec-0" && failRow0) {
        return {
          starters: [],
          failed: [{ key: r.key, playedAt: r.playedAt, reason: "rate-limited", retryable: true, retryAfterSeconds: 0 }],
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
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    for (const delay of [2000, 4000, 8000, 16000, 30000]) {
      await h.clock.advance(delay);
    }
    const row0Calls = h.apiCalls.filter((c) => c.payload.rows[0].key === "spec-0");
    assert.equal(row0Calls.length, 6, "前 6 次按退避表尝试");
    // 多次失败后不显示重试按钮或任何加载文字，保持固定高度空白占位
    assert.equal(row0El.querySelector("[data-retry-rune-row]"), null, "不得渲染「暂时没取到，点此重试」按钮");
    assert.ok(row0El.querySelector(".sg-skills.is-fill-empty"), "多次失败后加点区应保持空白占位");
    assert.equal(row0El.querySelector(".sg-skills.is-fill-empty").textContent, "");

    // 切走页签后停止后台重试
    h.state.runeSourceTab = "opgg";
    h.ctrl.clearRuneStarterRetries();
    await h.clock.advance(60000);
    assert.equal(h.apiCalls.filter((c) => c.payload.rows[0].key === "spec-0").length, 6, "切走后不再后台刷屏");

    // 切回并恢复正常：后台继续重试（封顶 60s 退避）并自动补齐
    failRow0 = false;
    h.state.runeSourceTab = "specialist";
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.deepEqual(runes[0].starterItemIds, [1055]);
    assert.ok(row0El.querySelector(".sg-skills:not(.is-fill-empty)"));
    assert.equal(row0El.querySelector(".sg-skills.is-fill-empty"), null);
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
    assert.ok(rowEl.querySelector(".sg-skills.is-fill-empty"), "隐藏期间不碰 DOM");

    // 恢复可见：立即更新 DOM 显示结果
    h.setHidden(false);
    await h.clock.flush();
    assert.equal(rowEl.querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(rowEl.querySelector(".sg-starters"));
    assert.ok(rowEl.querySelector(".sg-skills:not(.is-fill-empty)"));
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

test("R333 场景⑨：预览行换成正式行时不重复请求，等待期间直接显示装备与空白加点区", async () => {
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
    const rowEl = h.liveContent.querySelector('[data-rune-choice="specialist-0"]');
    assert.ok(rowEl.querySelector(".sg-items"), "装备有了应立即显示");
    assert.ok(rowEl.querySelector(".sg-skills.is-fill-empty"), "加点区保留固定高度空白");
    assert.equal(rowEl.querySelector(".sg-skills.is-fill-empty").textContent, "");

    // 响应到达后回填到正式行
    release({
      starters: [{ key: "specialist-preview-0-0", playedAt: 1700000001000, starterItemIds: [1055], skillOrder: ["Q", "W"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.deepEqual(formal[0].starterItemIds, [1055]);
    assert.ok(rowEl.querySelector(".sg-starters"));
    assert.equal(rowEl.querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(rowEl.querySelector(".sg-skills:not(.is-fill-empty)"));
  } finally {
    h.cleanup();
  }
});

test("R333 场景⑩：装备立即显示、加点区固定空白无加载文字，数据到达后直接显示", async () => {
  const runes = makeRows(2);
  const resolvers = new Map();
  const h = createRowFillHarness({
    runes,
    visibleCount: 2,
    apiHandler: (payload) => new Promise((resolve) => resolvers.set(payload.rows[0].key, resolve)),
  });
  try {
    // 初始等待态：装备立即可见，加点区留空，不显示任何加载文字
    const row0 = h.liveContent.querySelector('[data-rune-choice="spec-0"]');
    const row1 = h.liveContent.querySelector('[data-rune-choice="spec-1"]');
    assert.equal(row0.querySelector(".sg-fill-placeholder"), null);
    assert.ok(row0.querySelector(".sg-items"), "装备有了立即显示，不再等加点");
    assert.ok(row0.querySelector(".sg-skills.is-fill-empty"));
    assert.equal(row0.querySelector(".sg-skills.is-fill-empty").textContent, "");
    assert.ok(row0.querySelector(".specialist-game-runes").classList.contains("has-skills"));
    assert.ok(row1.querySelector(".sg-items"));
    assert.ok(row1.querySelector(".sg-skills.is-fill-empty"));

    void h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.advance(800);
    // spec-0 到达：补上出门装和加点，has-skills 保持不变
    resolvers.get("spec-0")({
      starters: [{ key: "spec-0", playedAt: runes[0].playedAt, starterItemIds: [1055], skillOrder: ["Q", "W", "E"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.ok(row0.querySelector(".sg-starters"));
    assert.ok(row0.querySelector(".sg-items:not(.sg-starters)"));
    assert.equal(row0.querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(row0.querySelector(".sg-skills:not(.is-fill-empty)"));
    assert.ok(row0.querySelector(".specialist-game-runes").classList.contains("has-skills"));

    // 推进超过 1500ms：spec-1 仍保持装备 + 空白加点区，无「加载中」
    await h.clock.advance(1000);
    assert.ok(row1.querySelector(".sg-items"));
    assert.ok(row1.querySelector(".sg-skills.is-fill-empty"));
    assert.doesNotMatch(row1.textContent, /加载中|装备与加点加载中|暂时没取到/);

    // 之后 spec-1 到达，直接补上出门装和加点
    resolvers.get("spec-1")({
      starters: [{ key: "spec-1", playedAt: runes[1].playedAt, starterItemIds: [1056], skillOrder: ["E", "Q"] }],
      failed: [],
    });
    await h.clock.flush();
    assert.ok(row1.querySelector(".sg-starters"));
    assert.equal(row1.querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(row1.querySelector(".sg-skills:not(.is-fill-empty)"));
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

    // 手动重试 spec-0：不得超过 3 并发，且发出时带 retry:true
    failRow0 = false;
    h.ctrl.manualRetryRow("spec-0");
    await h.clock.flush();
    assert.equal(maxInFlight, 3, "手动重试不得突破 3 并发上限");

    // 释放 1 个槽位：下一个发出的必须是手动重试的 spec-0（优先于排队的 spec-4）且带 retry:true
    const firstKey = [...resolvers.keys()][0];
    resolvers.get(firstKey)({ starters: [{ key: "spec-1", playedAt: runes[1].playedAt, starterItemIds: [1055], skillOrder: ["Q"] }], failed: [] });
    await h.clock.flush();
    assert.equal(order.at(-1), "spec-0", "手动重试行应排在队首优先发出");
    assert.equal(h.apiCalls.at(-1).payload.retry, true, "手动重试请求体应携带 retry:true");
  } finally {
    h.cleanup();
  }
});

test("R333 返工④：切到第 2 位选手直接显示最终装备与固定空白加点区，无加载文字", async () => {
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
    await h.clock.advance(2000);
    h.mountRows(runes.slice(3, 6));
    const row3 = h.liveContent.querySelector('[data-rune-choice="spec-3"]');
    assert.ok(row3.querySelector(".sg-items"), "切到第 2 位选手应直接显示最终装备");
    assert.ok(row3.querySelector(".sg-skills.is-fill-empty"), "加点区保留固定高度空白");
    assert.doesNotMatch(row3.textContent, /加载中|装备与加点加载中|暂时没取到/);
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

test("R334 T05 C1：名单一到即渲染三位选手页签，切选手带 player=N，切英雄中止旧请求，waitSeconds 自动继续，retry=1 合并且失败提示只留一句", async () => {
  const mod = loadSpecialistRunesModule();
  const clock = createFakeClock();
  const requests = [];
  const aborted = [];
  let renderCount = 0;
  let target = { key: "64:jungle", championId: 64, position: "jungle", clientPosition: "jungle", tier: "emerald_plus", gameMode: "CLASSIC" };
  const state = {
    section: "live",
    runeSourceTab: "specialist",
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    live: { phase: "ChampSelect", queueId: 420, gameMode: "CLASSIC", mapId: 11 },
    specialistRunes: new Map(),
    specialistPlayers: new Map(),
    specialistPending: new Map(),
    specialistWaitTimers: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFlightPlayers: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    controllers: new Map(),
    settings: {},
  };

  const compiled = compileFromSource(gameplaySource, [
    "specialistRuneFailure",
    "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive",
    "renderRuneRecommendations",
    "renderRuneSourceSection",
    "renderSpecialistPlayers",
    "renderRuneEquipment",
    "renderRuneSpellIcons",
    "renderProSkillOrder",
  ], {
    state,
    globalThis: { deepLegendsSpecialistRunes: mod },
    window: { deepLegendsRuntime: runtime, deepLegendsAutoConfigLive: null },
    escapeHTML,
    privacyName: ({ gameName, tagLine }) => (tagLine ? `${gameName}#${tagLine}` : gameName),
    positionLabel: (p) => p,
    livePositionDisplay: (p) => p,
    recommendationQueueHasTopPlayers: () => true,
    liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => ({ hasTopPlayers: true, runes: { opgg: [] } }),
    proRequestTarget: () => null,
    proRunesFor: () => [],
    specialistRequestTarget: () => target,
    specialistRunesFor: () => state.specialistRunes.get(target.key) || [],
    renderRuneChoice: () => "",
    recommendedRuneSpellIDs: () => [],
    renderRuneSpellPair: () => "",
    iconFigure: () => "<i></i>",
    championDisplayName: () => "盲僧",
    runeConfigurationTitle: (c) => c.title || "绝活哥",
    rankTitle: () => "",
    rankCrestIcon: () => "",
    renderUnifiedRuneBoard: () => '<div class="unified-rune-board"></div>',
    renderItemIcon: (id) => `<i data-item="${id}"></i>`,
    renderSummonerSpellIcon: (id) => `<i data-spell="${id}"></i>`,
    runeRowFill: () => null,
  });

  const ensureSpecialistRunes = mod.create({
    state,
    specialistRequestTarget: () => target,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => ({ hasTopPlayers: true, runes: { opgg: [] } }),
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: compiled.specialistRuneFlightActive,
    specialistRuneTargetFlightActive: compiled.specialistRuneTargetFlightActive,
    specialistRuneFailure: compiled.specialistRuneFailure,
    renderLive: () => { renderCount += 1; },
    api: (url, _opts, controllerKey) => {
      state.controllers.set(controllerKey, { abort: () => aborted.push(controllerKey) });
      return new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), controllerKey, resolve, reject }));
    },
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
  });

  const roster = [
    { index: 0, playerName: "OneTrickA", tagLine: "KR1", region: "kr", state: "scanning" },
    { index: 1, playerName: "OneTrickB", tagLine: "KR1", region: "kr", state: "idle" },
    { index: 2, playerName: "OneTrickC", tagLine: "KR1", region: "kr", state: "idle" },
  ];

  try {
    // 1. 首次请求带 player=0，名单先到（runes 为空、pending=true）立刻渲染 3 个选手页签和骨架
    const firstReq = ensureSpecialistRunes(state.live);
    await new Promise(setImmediate);
    assert.equal(requests.length, 1);
    assert.equal(requests[0].url.searchParams.get("player"), "0");
    requests[0].resolve({ players: roster, runes: [], position: "jungle", pending: true, waitSeconds: 0, reason: "" });
    await new Promise(setImmediate);

    const rosterHtml = compiled.renderRuneRecommendations(state.live, true);
    assert.match(rosterHtml, /OneTrickA/);
    assert.match(rosterHtml, /OneTrickB/);
    assert.match(rosterHtml, /OneTrickC/);
    assert.match(rosterHtml, /data-specialist-player-index="1"/);
    assert.match(rosterHtml, /specialist-player-skeleton/);
    assert.equal(requests.length, 2, "名单返回 pending=true 后自动发 complete=1");
    assert.equal(requests[1].url.searchParams.get("complete"), "1");
    assert.equal(requests[1].url.searchParams.get("player"), "0");

    // 2. 选手 0 扫完返回行数据；点第 2 位选手发起 player=1 请求
    requests[1].resolve({
      players: [
        { ...roster[0], state: "ready" },
        { ...roster[1], state: "idle" },
        { ...roster[2], state: "idle" },
      ],
      runes: [{ key: "spec-p0", playerIndex: 0, playerName: "OneTrickA", tagLine: "KR1", region: "kr", title: "OneTrickA#KR1", playedAt: 1001, itemIds: [3071] }],
      position: "jungle",
      pending: false,
      waitSeconds: 0,
      reason: "",
    });
    await firstReq;

    state.specialistPlayerTabs.set(target.key, "OneTrickB#KR1");
    const secondReq = ensureSpecialistRunes(state.live, { playerIndex: 1 });
    await new Promise(setImmediate);
    assert.equal(requests.length, 3);
    assert.equal(requests[2].url.searchParams.get("player"), "1");

    // 3. 选手 1 返回 waitSeconds=1：保持骨架不显示错误，到点后自动重新请求
    requests[2].resolve({
      players: [
        { ...roster[0], state: "ready" },
        { ...roster[1], state: "waiting" },
        { ...roster[2], state: "idle" },
      ],
      runes: [{ key: "spec-p0", playerIndex: 0, playerName: "OneTrickA", tagLine: "KR1", region: "kr", title: "OneTrickA#KR1", playedAt: 1001, itemIds: [3071] }],
      position: "jungle",
      pending: true,
      waitSeconds: 1,
      reason: "",
    });
    await secondReq;
    assert.equal(state.specialistRuneFailures.has(target.key), false, "waitSeconds>0 不得记录失败");
    const waitingHtml = compiled.renderRuneRecommendations(state.live, true);
    assert.match(waitingHtml, /specialist-player-skeleton/);
    assert.doesNotMatch(waitingHtml, /data-retry-specialist-runes|超时|失败/);

    // 使用假时钟推进到 waitSeconds 到点：到点前不请求，到点后恰好请求一次
    await clock.advance(999);
    assert.equal(requests.length, 3, "waitSeconds 到点前不得提前重新请求");
    await clock.advance(1);
    assert.equal(requests.length, 4, "waitSeconds 到点后自动重新请求一次");
    assert.equal(requests[3].url.searchParams.get("player"), "1");

    // 4. 切英雄时中止旧英雄的在途 HTTP 请求
    target = { key: "103:mid", championId: 103, position: "mid", clientPosition: "mid", tier: "emerald_plus", gameMode: "CLASSIC" };
    const newHeroReq = ensureSpecialistRunes(state.live);
    await new Promise(setImmediate);
    assert.ok(aborted.includes("live-specialist-runes:64:jungle"), "切英雄必须中止旧英雄 HTTP 请求");
    assert.equal(requests.length, 5);

    // 5. 失败提示只留一句（无重复 <p>），且手动重试带 retry=1、进行中重复点击合并成一次
    requests[4].resolve({ players: [], runes: [], position: "mid", pending: false, waitSeconds: 0, reason: "rate-limited" });
    await newHeroReq;
    const failedHtml = compiled.renderRuneRecommendations(state.live, true);
    assert.match(failedHtml, /<strong>请求额度已达上限，请稍后重试。<\/strong>/);
    assert.doesNotMatch(failedHtml, /<p>/, "失败提示只保留一句，不再重复输出 <p>");
    assert.match(failedHtml, /data-retry-specialist-runes/);

    // 连续两次手动重试合并成一次，请求带 retry=1，且进行中按钮 disabled
    const retry1 = ensureSpecialistRunes(state.live, { retry: true });
    const retry2 = ensureSpecialistRunes(state.live, { retry: true });
    await new Promise(setImmediate);
    assert.equal(requests.length, 6, "进行中重复触发重试应合并成一次");
    assert.equal(requests[5].url.searchParams.get("retry"), "1");
    requests[5].resolve({
      runes: [{ key: "legacy-0", playerName: "LegacyPro", tagLine: "KR1", region: "kr", title: "LegacyPro#KR1", playedAt: 2001, itemIds: [3089] }],
      position: "mid",
    });
    await Promise.all([retry1, retry2]);

    // 6. 旧响应（无 players 字段）照常正常显示
    const legacyHtml = compiled.renderRuneRecommendations(state.live, true);
    assert.match(legacyHtml, /LegacyPro/);
    assert.match(legacyHtml, /sg-skills is-fill-empty/);
    assert.ok(renderCount > 0);
  } finally {
    mod.cancelAll(state);
  }
});

test("R334 T05：职业选手（pro）行内填充与 renderSpecialistRowFooter 零回归", async () => {
  const proRows = [
    { key: "pro-0", title: "Faker", playedAt: 1700000010000, itemIds: [3089, 3157] },
  ];
  const h = createRowFillHarness({
    runes: proRows,
    visibleCount: 1,
    source: "pro",
    target: { key: "103:mid", championId: 103, position: "mid" },
    apiHandler: async (payload) => {
      const r = payload.rows[0];
      return {
        starters: [{ key: r.key, playedAt: r.playedAt, starterItemIds: [1056, 2003] }],
        failed: [],
      };
    },
  });
  try {
    const rowEl = h.liveContent.querySelector('[data-rune-choice="pro-0"]');
    // 职业选手不渲染绝活哥空白加点占位
    assert.equal(rowEl.querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(rowEl.querySelector(".sg-items"));
    await h.ctrl.ensureRuneStarterItems(h.state.live);
    await h.clock.flush();
    assert.deepEqual(proRows[0].starterItemIds, [1056, 2003]);
    assert.ok(rowEl.querySelector(".sg-starters"));
  } finally {
    h.cleanup();
  }
});

function createSpecialistControllerHarness({ target: initialTarget, hidden: initialHidden = false } = {}) {
  const mod = loadSpecialistRunesModule();
  const clock = createFakeClock();
  const requests = [];
  const aborted = [];
  let hidden = initialHidden;
  let target = initialTarget || { key: "64:jungle", championId: 64, position: "jungle", clientPosition: "jungle", tier: "emerald_plus", gameMode: "CLASSIC" };
  const fakeDoc = { get hidden() { return hidden; } };
  const state = {
    section: "live",
    runeSourceTab: "specialist",
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    live: { phase: "ChampSelect", queueId: 420, gameMode: "CLASSIC", mapId: 11 },
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    controllers: new Map(),
    settings: {},
  };
  const compiled = compileFromSource(gameplaySource, [
    "specialistRuneFailure",
    "specialistRuneFlightActive",
    "specialistRuneTargetFlightActive",
    "renderRuneRecommendations",
    "renderRuneSourceSection",
    "renderSpecialistPlayers",
    "renderRuneEquipment",
    "renderRuneSpellIcons",
    "renderProSkillOrder",
  ], {
    state,
    globalThis: { deepLegendsSpecialistRunes: mod },
    window: { deepLegendsRuntime: runtime, deepLegendsAutoConfigLive: null },
    escapeHTML,
    privacyName: ({ gameName, tagLine }) => (tagLine ? `${gameName}#${tagLine}` : gameName),
    positionLabel: (p) => p,
    livePositionDisplay: (p) => p,
    recommendationQueueHasTopPlayers: () => true,
    liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => ({ hasTopPlayers: true, runes: { opgg: [] } }),
    proRequestTarget: () => null,
    proRunesFor: () => [],
    specialistRequestTarget: () => target,
    specialistRunesFor: () => state.specialistRunes.get(target.key) || [],
    renderRuneChoice: () => "",
    recommendedRuneSpellIDs: () => [],
    renderRuneSpellPair: () => "",
    iconFigure: () => "<i></i>",
    championDisplayName: () => "盲僧",
    runeConfigurationTitle: (c) => c.title || "绝活哥",
    rankTitle: () => "",
    rankCrestIcon: () => "",
    renderUnifiedRuneBoard: () => '<div class="unified-rune-board"></div>',
    renderItemIcon: (id) => `<i data-item="${id}"></i>`,
    renderSummonerSpellIcon: (id) => `<i data-spell="${id}"></i>`,
    runeRowFill: () => null,
  });
  const ensureSpecialistRunes = mod.create({
    state,
    specialistRequestTarget: () => target,
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => ({ hasTopPlayers: true, runes: { opgg: [] } }),
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: compiled.specialistRuneFlightActive,
    specialistRuneTargetFlightActive: compiled.specialistRuneTargetFlightActive,
    specialistRuneFailure: compiled.specialistRuneFailure,
    renderLive: () => {},
    api: (url, _opts, controllerKey) => {
      state.controllers.set(controllerKey, { abort: () => aborted.push(controllerKey) });
      return new Promise((resolve, reject) => requests.push({ url: new URL(url, "http://fixture.invalid"), controllerKey, resolve, reject }));
    },
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    document: fakeDoc,
  });
  return {
    mod, clock, requests, aborted, state, compiled, ensureSpecialistRunes,
    setHidden(v) { hidden = Boolean(v); },
    setTarget(t) { target = t; },
    cleanup() { mod.cancelAll(state); },
  };
}

test("R334 T05 返工2-1：等待额度定时器在窗口隐藏或离开对局页时不发请求不重排，恢复后自动继续，OPGG页签后台预取保留", async () => {
  for (const mode of ["hidden", "left-live"]) {
    const h = createSpecialistControllerHarness();
    try {
      const req = h.ensureSpecialistRunes(h.state.live);
      await h.clock.flush();
      assert.equal(h.requests.length, 1);
      h.requests[0].resolve({
        players: [{ index: 0, playerName: "A", tagLine: "KR1", region: "kr", state: "waiting" }],
        runes: [],
        position: "jungle",
        pending: true,
        waitSeconds: 2,
        reason: "",
      });
      await req;
      assert.equal(h.clock.timers.size, 1);

      if (mode === "hidden") h.setHidden(true);
      else h.state.section = "overview";

      // 到点时先清 waitTimers 和 pending，不发请求也不重新排定时器
      await h.clock.advance(2000);
      assert.equal(h.requests.length, 1, `${mode} 到点时不得发请求`);
      assert.equal(h.clock.timers.size, 0, `${mode} 到点后不得重排定时器`);
      assert.equal(h.state.specialistPending?.has("64:jungle"), false);

      // 恢复后由对局刷新再次调用 ensureSpecialistRunes，恰好发 1 次
      h.setHidden(false);
      h.state.section = "live";
      const resumeReq = h.ensureSpecialistRunes(h.state.live);
      await h.clock.flush();
      assert.equal(h.requests.length, 2, `${mode} 恢复后调用应恰好发 1 次`);
      h.requests[1].resolve({ players: [{ index: 0, playerName: "A", tagLine: "KR1", region: "kr", state: "ready" }], runes: [{ key: "r0", playerIndex: 0, title: "A#KR1", playedAt: 1001 }], position: "jungle", pending: false, waitSeconds: 0, reason: "" });
      await resumeReq;
    } finally {
      h.cleanup();
    }
  }

  // OPGG 页签下在 live 页面且未隐藏时，到点照常后台预取
  const h = createSpecialistControllerHarness();
  try {
    h.state.runeSourceTab = "opgg";
    const req = h.ensureSpecialistRunes(h.state.live);
    await h.clock.flush();
    h.requests[0].resolve({
      players: [{ index: 0, playerName: "A", tagLine: "KR1", region: "kr", state: "waiting" }],
      runes: [],
      position: "jungle",
      pending: true,
      waitSeconds: 2,
      reason: "",
    });
    await req;
    await h.clock.advance(2000);
    assert.equal(h.requests.length, 2, "OPGG 页签下后台预取等待到点仍应自动继续");
  } finally {
    h.cleanup();
  }
});

test("R334 T05 返工2-2：切到别的选手清掉旧选手等待定时器与 pending；选手 2 failed 显示重试按钮而非骨架", async () => {
  const h = createSpecialistControllerHarness();
  try {
    const roster = [
      { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "ready" },
      { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "waiting" },
      { index: 2, playerName: "P2", tagLine: "KR1", region: "kr", state: "failed" },
    ];
    const p0Row = { key: "spec-p0", playerIndex: 0, playerName: "P0", tagLine: "KR1", region: "kr", title: "P0#KR1", playedAt: 1001, itemIds: [3071] };
    // 先让选手 1 进入等待额度状态
    h.state.specialistPlayers = new Map([["64:jungle", roster]]);
    h.state.specialistRunes.set("64:jungle", [p0Row]);
    h.state.specialistPlayerTabs.set("64:jungle", "P1#KR1");
    const waitReq = h.ensureSpecialistRunes(h.state.live, { playerIndex: 1 });
    await h.clock.flush();
    assert.equal(h.requests.length, 1);
    h.requests[0].resolve({ players: roster, runes: [p0Row], position: "jungle", pending: true, waitSeconds: 3, reason: "" });
    await waitReq;
    assert.equal(h.clock.timers.size, 1);

    // 1. 还在等待选手 1 时切到选手 2（failed）：渲染应看到重试按钮而不是骨架
    h.state.specialistPlayerTabs.set("64:jungle", "P2#KR1");
    const p2Html = h.compiled.renderRuneRecommendations(h.state.live, true);
    assert.match(p2Html, /data-retry-specialist-runes/, "选手 2 failed 应显示重试按钮");
    assert.doesNotMatch(p2Html, /specialist-player-skeleton/, "选手 2 failed 不应误显选手 1 的骨架");

    // 2. 从选手 1 切回选手 0（ready）：清掉选手 1 的等待定时器和 pending，到点不再请求 player=1
    h.state.specialistPlayerTabs.set("64:jungle", "P0#KR1");
    await h.ensureSpecialistRunes(h.state.live, { playerIndex: 0 });
    assert.equal(h.clock.timers.size, 0, "切回选手 0 应清掉选手 1 的等待定时器");
    assert.equal(h.state.specialistPending?.has("64:jungle"), false);
    await h.clock.advance(5000);
    assert.equal(h.requests.length, 1, "到点后不得再请求 player=1");
  } finally {
    h.cleanup();
  }
});

test("R334 T05 返工2-3：失败冷却按选手隔离，选手 0 rate-limited 后 60 秒内点选手 1 照常请求，点回选手 0 不发请求", async () => {
  const h = createSpecialistControllerHarness();
  try {
    const rosterFailed0 = [
      { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "failed" },
      { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "idle" },
    ];
    // 选手 0 失败（rate-limited）
    const req0 = h.ensureSpecialistRunes(h.state.live, { playerIndex: 0 });
    await h.clock.flush();
    assert.equal(h.requests.length, 1);
    h.requests[0].resolve({ players: rosterFailed0, runes: [], position: "jungle", pending: false, waitSeconds: 0, reason: "rate-limited" });
    await req0;

    // 60 秒内点选手 1：不拦截，发出 player=1
    h.state.specialistPlayerTabs.set("64:jungle", "P1#KR1");
    const req1 = h.ensureSpecialistRunes(h.state.live, { playerIndex: 1 });
    await h.clock.flush();
    assert.equal(h.requests.length, 2, "选手 0 失败不得拦截 60 秒内切到选手 1");
    assert.equal(h.requests[1].url.searchParams.get("player"), "1");
    h.requests[1].resolve({
      players: [
        { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "failed" },
        { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "ready" },
      ],
      runes: [{ key: "spec-p1", playerIndex: 1, playerName: "P1", tagLine: "KR1", region: "kr", title: "P1#KR1", playedAt: 2001, itemIds: [3071] }],
      position: "jungle",
      pending: false,
      waitSeconds: 0,
      reason: "",
    });
    await req1;

    // 再点回选手 0（仍在 60 秒内）：应被选手 0 自己的冷却拦截，不发请求
    h.state.specialistPlayerTabs.set("64:jungle", "P0#KR1");
    await h.ensureSpecialistRunes(h.state.live, { playerIndex: 0 });
    assert.equal(h.requests.length, 2, "60 秒内点回已失败的选手 0 不得重复发请求");

    // 全局错误（riot-key-missing）仍拦截所有选手
    h.state.specialistRuneFailures.set("64:jungle", { reason: "riot-key-missing", at: Date.now(), playerIndex: 0 });
    h.state.specialistPlayers.set("64:jungle", [
      { index: 0, playerName: "P0", tagLine: "KR1", region: "kr", state: "failed" },
      { index: 1, playerName: "P1", tagLine: "KR1", region: "kr", state: "idle" },
    ]);
    await h.ensureSpecialistRunes(h.state.live, { playerIndex: 1 });
    assert.equal(h.requests.length, 2, "riot-key-missing 必须继续拦截其他选手");
  } finally {
    h.cleanup();
  }
});

test("R334 换局清空绝活哥选手状态，但行内补全控制器留给下一局继续用", () => {
  const fs = require("node:fs"), path = require("node:path");
  const src = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
  const start = src.indexOf("  function resetLiveGameScopedState(");
  const body = src.slice(start, src.indexOf("\n  }\n", start) + 4);
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", "globalThis", fs.readFileSync(path.join(__dirname, "live-specialist-runes.js"), "utf8"))(win, win);
  const mod = win.deepLegendsSpecialistRunes;
  let disposed = 0, clearedTimers = 0;
  const names = ["specialistPending", "specialistPlayers", "specialistRuneFlightPlayers", "specialistPlayerFailures"];
  const fill = (state) => { for (const name of names) state[name] = new Map([["64:jungle", 1]]); state.specialistWaitTimers = new Map([["64:jungle", 0]]); return state; };
  const state = fill({ controllers: new Map(), _runeRowFill: { dispose: () => { disposed++; } } });
  const stubs = new Proxy({ state, globalThis: { deepLegendsSpecialistRunes: mod }, fetch: undefined, clearTimeout: () => { clearedTimers++; } }, {
    has: (_, key) => typeof key === "string",
    get: (t, key) => key === Symbol.unscopables ? undefined : key in t ? t[key] : key in globalThis ? globalThis[key] : () => {},
  });
  const reset = new Function("scope", `with (scope) { ${body}; return resetLiveGameScopedState; }`)(stubs);
  reset(false, { reason: "game_changed", previous: { gameId: 1 }, next: { gameId: 2 } });
  for (const name of [...names, "specialistWaitTimers"]) assert.equal(state[name].size, 0, name);
  assert.ok(clearedTimers > 0);
  assert.equal(disposed, 0, "换局不得停掉行内补全控制器，否则第二局起不再补出装和加点");
  mod.cancelAll(fill(state));
  assert.equal(disposed, 1, "页面销毁仍须停掉控制器");
  assert.equal(state.specialistPlayers.size, 0);
});
