"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require(path.join(__dirname, "..", "..", "desktop", "node_modules", "jsdom"));

const appSource = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");
const gameplaySource = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const gameplayCSS = fs.readFileSync(path.join(__dirname, "gameplay.css"), "utf8");
const championCSS = fs.readFileSync(path.join(__dirname, "champions.css"), "utf8");
const liveHTML = fs.readFileSync(path.join(__dirname, "index.html"), "utf8");

test("R136 live status belongs to toolbar and leaves content without a fixed placeholder", () => {
  assert.match(liveHTML, /class="live-toolbar"[^>]*>.*data-live-status.*id="live-refresh"/);
  assert.doesNotMatch(liveHTML.match(/<div id="live-content"[^>]*>/)?.[0] || "", /data-live-status/);
  assert.doesNotMatch(functionSource(gameplaySource, "renderLive"), /nodes\.liveContent\.querySelector\("\[data-live-status\]"\)|<div data-live-status>/);
  assert.doesNotMatch(gameplayCSS, /^\[data-live-status\] \{ min-height/m);
  assert.match(gameplayCSS, /#live-content \{ padding-top: 0; \}/);
  assert.doesNotMatch(functionSource(gameplaySource, "renderLiveRefreshStatus"), /data-live-refresh/);
});



function functionSource(source, name) {
  const start = source.indexOf(`function ${name}(`);
  assert.notEqual(start, -1, `missing ${name}`);
  const bodyStart = source.indexOf("{", source.indexOf(")", start));
  let depth = 0, quote = "", escaped = false;
  for (let index = bodyStart; index < source.length; index++) {
    const char = source[index];
    if (quote) {
      if (escaped) escaped = false;
      else if (char === "\\") escaped = true;
      else if (char === quote) quote = "";
      continue;
    }
    if (char === '"' || char === "'" || char === "`") { quote = char; continue; }
    if (char === "{") depth++;
    if (char === "}" && --depth === 0) return source.slice(start, index + 1);
  }
  assert.fail(`unclosed ${name}`);
}

function payload(count = 1) {
  return { summoner: { displayName: "测试玩家", summonerLevel: 21 },
    account: { loot: [{ lootId: "CHEST_1", category: "材料", count, asset: "/loot.png" }] },
    rewards: [], capabilities: [] };
}

function accountHarness(source = appSource, nextFrame = fn => fn()) {
  const dom = new JSDOM('<div id="account"></div><span id="live"></span>', { url: "http://fixture/" });
  const { window } = dom;
  window.deepLegendsGameIcons = { iconFigure: (_type, id) => id ? `<img data-profile-icon="${id}">` : "", prepareImages: () => {} };
  const el = { accountContent: window.document.querySelector("#account"), accountLiveState: window.document.querySelector("#live") };
  const state = { status: { connected: true, eventStream: true }, destroyed: false };
  let apiImpl = async () => payload();
  const deps = {
    state, el, window, document:window.document, requestAnimationFrame:nextFrame, api: (...args) => apiImpl(...args),
    escapeHTML: (value) => String(value ?? ""), formatNumber: (value) => String(value ?? 0),
    playerName: () => "测试玩家", lootCategorySlug: Function(`${functionSource(appSource,"lootCategorySlug")};return lootCategorySlug;`)(), lootCategoryIcon: () => "◇",
    lootCard: (item) => `<article data-loot-collection-id="${item.lootId}"><div class="loot-art"><img src="${item.asset}" alt=""><b>${item.count}</b></div></article>`,
    capabilityName: (value) => value, sourceStateLabel: (value) => value,
    rewardStatusLabel: (value) => value, formatDateTime: (value) => value,
    loadNextLootImage: () => {}, renderPanelError: () => { throw new Error("unexpected panel error"); },
  };
  const names = Object.keys(deps);
  const loadAccount = Function(...names, `${functionSource(source,"reconcileAccountRegions")} ${functionSource(source,"reconcileAccountLoot")} async ${functionSource(source, "loadAccount")}; return loadAccount;`)(...names.map((name) => deps[name]));
  return { window, el, state, loadAccount, setAPI: (value) => { apiImpl = value; }, close: () => window.close() };
}

async function accountReloadResult(source = appSource, changed = false) {
  const h = accountHarness(source);
  try {
    await h.loadAccount();
    const firstImage = h.el.accountContent.querySelector(".loot-art img");
    assert.ok(firstImage);
    const mutations = [];
    const observer = new h.window.MutationObserver((items) => mutations.push(...items));
    observer.observe(h.el.accountContent, { childList: true, subtree: true });
    h.setAPI(async () => payload(changed ? 2 : 1));
    await h.loadAccount();
    await Promise.resolve();
    mutations.push(...observer.takeRecords());
    observer.disconnect();
    const loadingInserted = mutations.some((item) => [...item.addedNodes].some((node) =>
      node.nodeType === 1 && (node.matches?.(".account-loading") || node.querySelector?.(".account-loading"))));
    return { loadingInserted, sameImage: firstImage === h.el.accountContent.querySelector(".loot-art img"),
      count: h.el.accountContent.querySelector(".loot-art b")?.textContent };
  } finally { h.close(); }
}

test("R136 account background refresh retains identical image nodes and never reinserts skeleton", async () => {
  assert.deepEqual(await accountReloadResult(), { loadingInserted: false, sameImage: true, count: "1" });
  assert.deepEqual(await accountReloadResult(appSource, true), { loadingInserted: false, sameImage: false, count: "2" });
});

test("R136 account request sequence discards an older response that finishes last", async () => {
  const h = accountHarness();
  try {
    await h.loadAccount();
    const pending = [];
    h.setAPI(() => new Promise((resolve) => pending.push(resolve)));
    const older = h.loadAccount();
    const newer = h.loadAccount();
    pending[1](payload(3));
    await newer;
    pending[0](payload(2));
    await older;
    assert.equal(h.el.accountContent.querySelector(".loot-art b")?.textContent, "3");
  } finally { h.close(); }
});

test("R136 account skeleton and markup guards kill their original mutations", async () => {
  const skeletonGuard = 'if (!el.accountContent._accountMarkup) el.accountContent.innerHTML =';
  const skeletonMutant = appSource.replace(skeletonGuard, 'el.accountContent.innerHTML =');
  assert.notEqual(skeletonMutant, appSource);
  assert.equal((await accountReloadResult(skeletonMutant)).loadingInserted, true);
  const markupGuard = 'if (markup !== el.accountContent._accountMarkup) {';
  const markupMutant = appSource.replace(markupGuard, 'if (true) {');
  assert.notEqual(markupMutant, appSource);
  assert.equal((await accountReloadResult(markupMutant)).sameImage, false);
});

test("R136 pools background refresh preserves rows and picker options", async () => {
  const dom = new JSDOM('<div id="pools"></div><div class="pool-picker-wrap"><select id="picker"></select></div>', { url: "http://fixture/" });
  const { window } = dom;
  const el = { poolsContent: window.document.querySelector("#pools"), poolPicker: window.document.querySelector("#picker"), poolPageTabs: [] };
  const state = { destroyed: false };
  let items = [{ id: "pool-1", name: "三合一奖池", entryCount: 5, selected: true }];
  const deps = { state, el, Option: window.Option, api: async () => ({ items }), escapeHTML: String,
    formatNumber: String, selectPool: () => {}, loadPoolCatalog: async () => {}, loadHistory: async () => {},
    renderPanelError: () => { throw new Error("unexpected pool error"); } };
  const loadPools = Function(...Object.keys(deps), `async ${functionSource(appSource, "loadPools")}; return loadPools;`)(...Object.values(deps));
  try {
    await loadPools();
    const row = el.poolsContent.querySelector("tr td");
    const option = el.poolPicker.querySelector("option");
    const mutations = [];
    const observer = new window.MutationObserver((records) => mutations.push(...records));
    observer.observe(el.poolsContent, { childList: true, subtree: true });
    await loadPools();
    mutations.push(...observer.takeRecords()); observer.disconnect();
    assert.equal(el.poolsContent.querySelector("tr td"), row);
    assert.equal(el.poolPicker.querySelector("option"), option);
    assert.equal(mutations.length, 0);
    items = [{ ...items[0], entryCount: 6 }];
    await loadPools();
    assert.notEqual(el.poolsContent.querySelector("tr td"), row);
    assert.match(el.poolsContent.textContent, /6/);
  } finally { window.close(); }
});

test("R323 same-account refresh updates identity, pending state, empty inventory and sources", async () => {
  const h = accountHarness();
  try {
    const data = payload();
    data.summoner.profileIconId = 1;
    data.account.loot = [];
    data.account.capabilities = [{ name: "player-loot", state: "pending" }];
    h.setAPI(async () => structuredClone(data));
    await h.loadAccount();
    const root = h.el.accountContent;
    assert.match(root.textContent, /仓库当前没有可展示物品/);
    assert.match(root.textContent, /客户端数据暂未同步/);
    const claim = root.querySelector("button");
    claim.focus();
    data.summoner = { ...data.summoner, summonerLevel: 22, profileIconId: 2 };
    data.account.capabilities[0].state = "success";
    data.account.loot = payload().account.loot;
    data.account.rewards = [{ title: "奖励已更新", status: "ready" }];
    await h.loadAccount();
    assert.match(root.textContent, /等级 22/);
    assert.ok(root.querySelector('[data-profile-icon="2"]'));
    assert.doesNotMatch(root.textContent, /客户端数据暂未同步|仓库当前没有可展示物品/);
    assert.match(root.textContent, /奖励已更新/);
    assert.match(root.querySelector(".capability-list").textContent, /success/);
    assert.equal(h.window.document.activeElement, claim);
    data.account.loot = [];
    await h.loadAccount();
    assert.match(root.textContent, /仓库当前没有可展示物品/);
    assert.equal(root.querySelectorAll(".loot-card-grid article").length, 0);
  } finally { h.close(); }
});

test("R323 repeated response finishes a superseded large inventory render and ignores another account", async () => {
  const frames = [];
  const h = accountHarness(appSource, fn => frames.push(fn));
  try {
    h.state.status.collectionAccount = "first";
    await h.loadAccount();
    const data = payload();
    data.account.loot.push(...Array.from({ length: 85 }, (_, i) => ({
      lootId: `MORE_${i}`, category: "材料", count: i, asset: "/loot.png",
    })));
    h.setAPI(async () => structuredClone(data));
    const existing = h.el.accountContent.querySelector(".loot-art img");
    await h.loadAccount();
    assert.ok(frames.length);
    await h.loadAccount();
    while (frames.length) frames.shift()();
    assert.equal(h.el.accountContent.querySelectorAll(".loot-card-grid article").length, 86);
    assert.equal(h.el.accountContent.querySelector(".loot-art img"), existing);

    let resolveOld;
    h.setAPI(() => new Promise(resolve => { resolveOld = resolve; }));
    const pending = h.loadAccount();
    h.state.status.collectionAccount = "second";
    h.setAPI(async () => payload(7));
    await h.loadAccount();
    resolveOld(data);
    await pending;
    while (frames.length) frames.shift()();
    assert.equal(h.el.accountContent.querySelectorAll(".loot-card-grid article").length, 1);
    assert.equal(h.el.accountContent.querySelector(".loot-art b").textContent, "7");
  } finally { h.close(); }
});
