"use strict";

// 真实页面与真实样式渲染验证：绝活哥行页脚三种状态（占位、加载中、重试按钮）、窄宽度不溢出与点击不选中行。
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require("jsdom");
const { waitFor } = require("../scripts/lib/wait-progress.cjs");

const WEB = path.join(__dirname, "..", "backend", "web");

function bootSpecialistRenderPage({ starterHandler }) {
  const dom = new JSDOM(fs.readFileSync(path.join(WEB, "index.html"), "utf8"), {
    url: "http://127.0.0.1:1/?demo",
    runScripts: "outside-only",
    pretendToBeVisual: true,
  });
  const w = dom.window;
  const errors = [];
  const starterCalls = [];

  w.onerror = (_, __, ___, ____, error) => errors.push(String(error));
  w.console.error = (...args) => errors.push(args.join(" "));
  w.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
  w.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  w.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
  w.scrollTo = () => {};
  w.HTMLElement.prototype.scrollIntoView = () => {};
  w.Element.prototype.scrollTo = () => {};
  w.CSS ||= {};
  w.CSS.escape ||= (value) => String(value).replace(/[^a-zA-Z0-9_-]/g, (c) => `\\${c}`);
  w.structuredClone = structuredClone;
  w.fetch = fetch;
  w.Response = Response;
  w.Headers = Headers;
  w.Request = Request;

  // 注入真实样式以核对布局规则与窄宽度约束。
  for (const cssFile of ["app.css", "gameplay.css"]) {
    const style = w.document.createElement("style");
    style.textContent = fs.readFileSync(path.join(WEB, cssFile), "utf8");
    w.document.head.append(style);
  }

  require("./license-render-fixture.cjs").installLicenseRenderFixture(w);

  const specialistRunes = [
    {
      key: "spec-row-0",
      title: "RowPlayerA#T1",
      playerName: "RowPlayerA",
      tagLine: "T1",
      region: "kr",
      championId: 64,
      championName: "盲僧",
      position: "jungle",
      result: "win",
      playedAt: 1700000001000,
      primaryStyleId: 8000,
      subStyleId: 8100,
      perkIds: [8010, 9111, 9104, 8014, 8139, 8135, 5005, 5008, 5001],
      selectedPerkIds: [8010, 9111, 9104, 8014, 8139, 8135, 5005, 5008, 5001],
      selectedComplete: true,
      spell1Id: 4,
      spell2Id: 11,
      itemIds: [3071, 3047, 3053],
    },
    {
      key: "spec-row-1",
      title: "RowPlayerA#T1",
      playerName: "RowPlayerA",
      tagLine: "T1",
      region: "kr",
      championId: 64,
      championName: "盲僧",
      position: "jungle",
      result: "loss",
      playedAt: 1700000002000,
      primaryStyleId: 8000,
      subStyleId: 8100,
      perkIds: [8010, 9111, 9104, 8014, 8139, 8135, 5005, 5008, 5001],
      selectedPerkIds: [8010, 9111, 9104, 8014, 8139, 8135, 5005, 5008, 5001],
      selectedComplete: true,
      spell1Id: 4,
      spell2Id: 11,
      itemIds: [3071, 3111],
    },
  ];

  for (const file of ["privacy.js", "runtime.js", "demo-data.js", "license-ui.js", "app.js", "gameplay.js", "champions.js", "friends.js", "suite.js"]) {
    w.eval(fs.readFileSync(path.join(WEB, file), "utf8"));
    if (file === "gameplay.js") {
      const sections = w.deepLegendsSections;
      w.deepLegendsSections = { register() {} };
      w.eval(fs.readFileSync(path.join(WEB, "auto-config-live.js"), "utf8"));
      w.eval(fs.readFileSync(path.join(WEB, "live-specialist-runes.js"), "utf8"));
      if (sections) w.deepLegendsSections = sections;
      else delete w.deepLegendsSections;
    }
    if (file !== "demo-data.js") continue;
    const demoFetch = w.fetch;
    w.fetch = async (input, init) => {
      const url = typeof input === "string" ? input : input.url;
      if (url.startsWith("/api/diagnostics/client")) {
        return new Response(null, { status: 204 });
      }
      if (url.startsWith("/api/gameplay/specialist-runes")) {
        return new Response(JSON.stringify({ runes: specialistRunes, position: "jungle" }), {
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.startsWith("/api/gameplay/rune-starters")) {
        const body = JSON.parse(init?.body || "{}");
        starterCalls.push(body);
        const result = await starterHandler(body);
        return new Response(JSON.stringify(result), {
          headers: { "Content-Type": "application/json" },
        });
      }
      const response = await demoFetch(input, init);
      if (!url.startsWith("/api/gameplay/live")) return response;
      const payload = await response.json();
      const self = payload.players.find((p) => p.isCurrent);
      self.championId = 64;
      self.championName = "盲僧";
      self.position = "jungle";
      payload.recommendations.hasTopPlayers = true;
      payload.recommendations.resolvedPosition = "jungle";
      if (payload.recommendations.runes) payload.recommendations.runes.specialists = [];
      return new Response(JSON.stringify(payload), { headers: { "Content-Type": "application/json" } });
    };
  }

  return { dom, w, errors, starterCalls };
}

test("R333/R334 真实页面渲染：绝活哥装备立显与固定空白加点区、无加载或重试文案、失败后台重试与补齐", async () => {
  const resolvers = new Map();
  let mode = "hold";
  const { dom, w, errors, starterCalls } = bootSpecialistRenderPage({
    starterHandler: (body) => {
      const key = body.rows?.[0]?.key || "";
      if (mode === "hold") {
        return new Promise((resolve) => { resolvers.set(key, resolve); });
      }
      if (mode === "fail-permanent") {
        return {
          starters: [],
          failed: [{ key, playedAt: body.rows[0].playedAt, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }],
        };
      }
      return {
        starters: [{ key, playedAt: body.rows[0].playedAt, starterItemIds: [1101, 2003], skillOrder: ["Q", "W", "E", "Q", "Q", "R"] }],
        failed: [],
      };
    },
  });

  try {
    w.document.dispatchEvent(new w.Event("DOMContentLoaded", { bubbles: true }));
    await waitFor(() => w.document.querySelector('[data-section="live"]'), { label: "对局入口" });
    w.document.querySelector('[data-section="live"]').click();
    await waitFor(() => w.document.querySelector('[data-rune-source="specialist"]'), { label: "绝活哥页签" });
    const tab = w.document.querySelector('[data-rune-source="specialist"]');
    assert.ok(tab, "绝活哥页签应存在");
    tab.click();
    await waitFor(() => w.document.querySelector('#live-content [data-rune-choice="spec-row-0"] .sg-items'), { label: "绝活哥行装备立显" });

    // 页面后台刷新时会整行重建节点，每次都按当前页面取行，不持有旧节点。
    const row0 = () => w.document.querySelector('#live-content [data-rune-choice="spec-row-0"]');
    const row1 = () => w.document.querySelector('#live-content [data-rune-choice="spec-row-1"]');
    assert.ok(row0() && row1(), "绝活哥两行应已渲染");

    // 1. 装备立即可见，无 1500ms 整行占位、无「装备与加点加载中」、无「加载中」
    assert.equal(row0().querySelector(".sg-fill-placeholder"), null);
    assert.equal(row0().querySelector(".sg-fill-status"), null);
    assert.ok(row0().querySelector(".sg-items"), "装备有了应立即显示，不再等加点");
    const emptySkill0 = row0().querySelector(".sg-skills.is-fill-empty");
    assert.ok(emptySkill0, "加点区应保留固定高度空白容器");
    assert.equal(emptySkill0.textContent, "");
    assert.equal(w.getComputedStyle(emptySkill0).minHeight, "34px", "空白加点区应固定 34px 最小高度避免行高跳动");
    assert.ok(row0().querySelector(".specialist-game-runes").classList.contains("has-skills"), "has-skills 应全程保持");
    assert.doesNotMatch(row0().textContent, /装备与加点加载中|加载中|暂时没取到/);

    // 2. row1 失败后仍保持空白，不渲染「暂时没取到，点此重试」按钮
    mode = "fail-permanent";
    resolvers.get("spec-row-1")?.({
      starters: [],
      failed: [{ key: "spec-row-1", playedAt: 1700000002000, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }],
    });
    await waitFor(() => starterCalls.some((c) => c.rows?.[0]?.key === "spec-row-1"), { label: "row1 已请求" });
    assert.equal(row1().querySelector("[data-retry-rune-row]"), null, "失败后不得渲染重试按钮");
    assert.ok(row1().querySelector(".sg-skills.is-fill-empty"), "失败后仍保持空白加点区");
    assert.doesNotMatch(row1().textContent, /暂时没取到|加载中/);

    // 3. row0 数据到达后直接补上出门装和加点，行布局类 has-skills 不变
    resolvers.get("spec-row-0")?.({
      starters: [{ key: "spec-row-0", playedAt: 1700000001000, starterItemIds: [1101, 2003], skillOrder: ["Q", "W", "E", "Q", "Q", "R"] }],
      failed: [],
    });
    await waitFor(() => row0().querySelector(".sg-starters"), { label: "首行补齐" });
    assert.equal(row0().querySelector(".sg-skills.is-fill-empty"), null);
    assert.ok(row0().querySelector(".sg-skills:not(.is-fill-empty)"));
    assert.ok(row0().querySelector(".specialist-game-runes").classList.contains("has-skills"));
    assert.deepEqual(errors, []);
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});
