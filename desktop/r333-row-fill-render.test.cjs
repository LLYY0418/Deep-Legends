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

test("R333 真实页面渲染：绝活哥页脚三种状态（占位、加载中、重试按钮）、样式防溢出及点击不选中行", async () => {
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
    await waitFor(() => w.document.querySelector('[data-rune-choice="spec-row-0"] .sg-fill-placeholder'), { label: "占位" });

    // 页面后台刷新时会整行重建节点，每次都按当前页面取行，不持有旧节点。
    const row0 = () => w.document.querySelector('#live-content [data-rune-choice="spec-row-0"]');
    const row1 = () => w.document.querySelector('#live-content [data-rune-choice="spec-row-1"]');
    assert.ok(row0() && row1(), "绝活哥两行应已渲染");

    // 1. 状态一：1500ms 内等待占位「装备与加点加载中」
    const placeholder = row0().querySelector(".sg-fill-placeholder");
    assert.ok(placeholder, "1500ms 内应显示占位");
    assert.equal(placeholder.textContent, "装备与加点加载中");
    const placeholderFooter = row0().querySelector(".specialist-game-footer.is-row-fill-placeholder");
    assert.ok(placeholderFooter);
    assert.equal(w.getComputedStyle(placeholderFooter).minHeight, "56px", "占位页脚应维持与正常页脚一致的最小高度");

    // 2. 状态二：超过 1500ms 后显示最终装备 +「加载中」
    await waitFor(() => !row0().querySelector(".sg-fill-placeholder"), { label: "超时后撤掉占位" });
    assert.equal(row0().querySelector(".sg-fill-placeholder"), null);
    assert.ok(row0().querySelector(".sg-items"), "超时后应显示最终装备");
    const loadingText = row0().querySelector(".sg-fill-status");
    assert.ok(loadingText, "超时后加点位置应显示加载中");
    assert.equal(loadingText.textContent, "加载中");

    // 3. 状态三：row1 不可重试进入终态，显示重试按钮「暂时没取到，点此重试」
    mode = "fail-permanent";
    resolvers.get("spec-row-1")?.({
      starters: [],
      failed: [{ key: "spec-row-1", playedAt: 1700000002000, reason: "forbidden", retryable: false, retryAfterSeconds: 0 }],
    });
    await waitFor(() => row1().querySelector("[data-retry-rune-row]"), { label: "重试按钮" });
    const retryBtn = row1().querySelector("[data-retry-rune-row]");
    assert.ok(retryBtn, "终态失败行应渲染重试按钮");
    assert.equal(retryBtn.textContent, "暂时没取到，点此重试");

    // 窄宽度防溢出样式检查
    const btnStyle = w.getComputedStyle(retryBtn);
    assert.equal(btnStyle.maxWidth, "100%");
    assert.equal(btnStyle.overflow, "hidden");
    assert.equal(btnStyle.textOverflow, "ellipsis");

    // 4. 点击重试按钮：只重试 spec-row-1，不选中 spec-row-1
    const wasSelected = row1().classList.contains("is-selected");
    mode = "succeed";
    const beforeCalls = starterCalls.length;
    retryBtn.click();
    await waitFor(() => row1().querySelector(".sg-starters"), { label: "手动重试补齐" });
    assert.equal(row1().classList.contains("is-selected"), wasSelected, "点击重试按钮不得改变行选中态");
    assert.equal(starterCalls.length, beforeCalls + 1, "点击重试只发 1 次请求");
    assert.equal(starterCalls.at(-1).rows[0].key, "spec-row-1");
    assert.ok(row1().querySelector(".sg-starters"), "手动重试成功后应补上出门装");
    assert.ok(row1().querySelector(".sg-skills:not(.is-fill-status)"), "手动重试成功后应补上加点");

    // 释放 row0 避免残留挂起 Promise
    resolvers.get("spec-row-0")?.({
      starters: [{ key: "spec-row-0", playedAt: 1700000001000, starterItemIds: [1101], skillOrder: ["Q", "W"] }],
      failed: [],
    });
    await waitFor(() => row0().querySelector(".sg-starters"), { label: "首行补齐" });
    assert.deepEqual(errors, []);
  } finally {
    w.dispatchEvent(new w.Event("deep-legends:dispose"));
    dom.window.close();
  }
});
