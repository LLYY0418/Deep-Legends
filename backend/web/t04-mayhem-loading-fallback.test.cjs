"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("../../desktop/node_modules/jsdom");

const overlay_html = fs.readFileSync(path.join(__dirname, "mayhem-augment-overlay.html"), "utf8");
const overlay_api = require("./mayhem-augment-overlay.js");

function create_fake_clock_harness() {
  const dom = new JSDOM(overlay_html, { url: "http://127.0.0.1:41234/mayhem-augment-overlay.html" });
  const win = dom.window;
  let now_ms = 0;
  let next_id = 1;
  const timers = new Map();

  const set_timeout_fn = (fn, delay = 0) => {
    const id = next_id++;
    const ms = Number.isFinite(Number(delay)) ? Math.max(0, Number(delay)) : 0;
    timers.set(id, { id, fn, due: now_ms + ms });
    return id;
  };
  const clear_timeout_fn = (id) => {
    timers.delete(id);
  };

  const inst = overlay_api.create(win, {
    setTimeoutFn: set_timeout_fn,
    clearTimeoutFn: clear_timeout_fn,
    nowFn: () => now_ms,
  });

  function advance(ms) {
    const target = now_ms + ms;
    while (true) {
      let earliest = null;
      for (const entry of timers.values()) {
        if (entry.due <= target && (!earliest || entry.due < earliest.due)) {
          earliest = entry;
        }
      }
      if (!earliest) break;
      timers.delete(earliest.id);
      now_ms = earliest.due;
      earliest.fn();
    }
    now_ms = target;
  }

  return {
    stage: win.document.getElementById("mayhem-augment-overlay-stage"),
    inst,
    advance,
    pending_timer_count: () => timers.size,
    close: () => {
      inst.dispose();
      dom.window.close();
    },
  };
}

function make_payload(slot0_card) {
  return {
    type: "in-game",
    visible: true,
    foreground: true,
    championId: 136,
    round: 1,
    rarity: "prismatic",
    cardCount: 3,
    statsReady: true,
    stylesReady: true,
    settings: { recommendBadge: true, styleFitHint: true },
    cards: [
      slot0_card,
      {
        slot: 1,
        status: "ready",
        augmentId: 1002,
        name: "尖端发明家",
        tier: "S",
        winRate: 0.552,
        pickRate: 0.12,
        stageRank: 2,
        stageTotal: 50,
        games: 5000,
      },
      {
        slot: 2,
        status: "ready",
        augmentId: 1004,
        name: "回归基本功",
        tier: "A",
        winRate: 0.518,
        pickRate: 0.08,
        stageRank: 10,
        stageTotal: 50,
        games: 3200,
      },
    ],
  };
}

test("T04：单槽持续 loading 超过 1500ms 后自动落地为未识别态，绝不无限识别中", () => {
  const h = create_fake_clock_harness();
  try {
    h.inst.render(make_payload({ slot: 0, status: "loading", augmentId: 0 }));
    const slot0_before = h.stage.querySelector('[data-overlay-slot="0"]');
    assert.equal(slot0_before.dataset.cardStatus, "loading");
    assert.match(slot0_before.textContent, /识别中/);

    // 1400ms 时仍处于 loading
    h.advance(1400);
    assert.equal(h.stage.querySelector('[data-overlay-slot="0"]').dataset.cardStatus, "loading");

    // 到达 1500ms 后自动落地为 unknown（未识别），且其余槽保持正常数据
    h.advance(100);
    const slot0_after = h.stage.querySelector('[data-overlay-slot="0"]');
    assert.equal(slot0_after.dataset.cardStatus, "unknown");
    assert.match(slot0_after.textContent, /未识别/);
    assert.equal(h.stage.querySelector('[data-overlay-slot="1"]').dataset.cardStatus, "ready");
    assert.equal(h.stage.querySelector('[data-overlay-slot="2"]').dataset.cardStatus, "ready");
    assert.equal(h.pending_timer_count(), 0);
  } finally {
    h.close();
  }
});

test("T04：单槽 loading 在超时前恢复 ready 时立即展示数据并取消落地定时器", () => {
  const h = create_fake_clock_harness();
  try {
    h.inst.render(make_payload({ slot: 0, status: "loading", augmentId: 0 }));
    assert.equal(h.pending_timer_count(), 1);

    h.advance(600);
    h.inst.render(make_payload({
      slot: 0,
      status: "ready",
      augmentId: 1054,
      name: "物法皆修",
      tier: "A",
      winRate: 0.531,
      pickRate: 0.06,
      stageRank: 8,
      stageTotal: 50,
      games: 4100,
    }));
    assert.equal(h.pending_timer_count(), 0);
    const slot0 = h.stage.querySelector('[data-overlay-slot="0"]');
    assert.equal(slot0.dataset.cardStatus, "ready");
    assert.equal(slot0.dataset.augmentId, "1054");

    // 继续推进超过 1500ms 不应被误降级为 unknown
    h.advance(2000);
    assert.equal(h.stage.querySelector('[data-overlay-slot="0"]').dataset.cardStatus, "ready");
  } finally {
    h.close();
  }
});
