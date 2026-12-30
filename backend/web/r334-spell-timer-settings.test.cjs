"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");

const tick = () => new Promise((resolve) => setImmediate(resolve));

function setupSpellTimerSettingsHarness(handlers = {}) {
  const calls = [];
  const h = require("./update-harness.cjs").harness(undefined, (url, options = {}) => {
    calls.push({ url, method: options.method || "GET", body: options.body ? JSON.parse(options.body) : undefined });
    if (handlers[url]) return handlers[url](options);
    if (url === "/api/ui-preferences") return Promise.resolve({ ok: true, json: async () => ({ schema: 1, values: {}, mayhemAssist: { enabled: true } }) });
    if (url === "/api/github/stars") return Promise.resolve({ ok: true, json: async () => ({ count: 0 }) });
    if (url === "/api/settings/summoner-keys") return Promise.resolve({ ok: true, json: async () => ({ keys: ["D", "F"], flashSlot: null }) });
    if (url === "/api/update/settings") return Promise.resolve({ ok: true, json: async () => ({ automatic: true, autoDownload: true }) });
    if (url === "/api/client-autostart") return Promise.resolve({ ok: true, json: async () => ({ block: true }) });
    if (url === "/api/champions/network") return Promise.resolve({ ok: true, json: async () => ({ mode: "auto", url: "" }) });
    if (url === "/api/watch/rules") return Promise.resolve({ ok: true, json: async () => ({ schemaVersion: 1, masterEnabled: false, rules: {}, facade: {}, champSelect: { enabled: false, groups: {} } }) });
    if (url === "/api/auto-config/settings") return Promise.resolve({ ok: true, json: async () => ({ version: 1, enabled: false, runes: false, spells: false, items: false, champions: {} }) });
    return Promise.resolve({ ok: true, json: async () => ({}) });
  });

  h.w.AbortSignal = AbortSignal;
  let initialize;
  h.w.deepLegendsSections = { register: (name, fn) => { if (name === "settings-preferences") initialize = fn; } };
  h.w.eval(fs.readFileSync(path.join(__dirname, "ui-preferences.js"), "utf8"));
  h.w.eval(fs.readFileSync(path.join(__dirname, "settings-preferences.js"), "utf8"));

  return {
    ...h,
    calls,
    async ready() {
      await h.w.deepLegendsPreferenceStorage.ready;
      initialize();
      await tick();
      await tick();
    },
  };
}

test("R334-T03 双入口 HTML 在战绩与对局-对局分组内包含敌方技能计时卡片且文案符合规范", () => {
  for (const rel of ["index.html", path.join("default", "index.html")]) {
    const html = fs.readFileSync(path.join(__dirname, rel), "utf8");
    const panelMatch = html.match(/<section id="settings-gameplay-panel"[\s\S]*?<\/section>\s*<section id="settings-mayhem-panel"/);
    assert.ok(panelMatch, `${rel}: 缺少 settings-gameplay-panel`);
    const panelHTML = panelMatch[0];
    assert.ok(panelHTML.includes("敌方技能计时"), `${rel}: 缺少标题「敌方技能计时」`);
    assert.ok(panelHTML.includes("在战绩面板点敌方召唤师技能图标，记录冷却时间；右键取消。"), `${rel}: 缺少规定说明文案`);
    assert.ok(panelHTML.includes('id="setting-spell-timer"'), `${rel}: 缺少开关元素`);
    assert.ok(panelHTML.includes('id="setting-spell-timer-confirm"'), `${rel}: 缺少「需要重新确认」按钮`);
  }
});

test("R334-T03 unsupported 时禁用开关；declined 回退关闭且不弹错误；needs-confirm 显示重新确认", async () => {
  // 1. unsupported
  const h1 = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ supported: false, enabled: false, state: "unsupported", busy: false }) }),
  });
  try {
    await h1.ready();
    assert.equal(h1.get("setting-spell-timer").disabled, true);
    assert.equal(h1.get("setting-spell-timer").checked, false);
    assert.equal(h1.get("setting-spell-timer-confirm").hidden, true);
  } finally {
    h1.w.close();
  }

  // 2. declined 时开关回到关闭，不弹错误 toast
  const h2 = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ supported: true, enabled: false, state: "off", busy: false }) }),
    "/api/spell-timer/enabled": () => Promise.resolve({ ok: true, json: async () => ({ supported: true, enabled: false, state: "off", busy: false, declined: true }) }),
  });
  try {
    await h2.ready();
    const input = h2.get("setting-spell-timer");
    const toast = h2.get("toast");
    toast.textContent = "";
    toast.hidden = true;
    input.checked = true;
    input.dispatchEvent(new h2.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(input.checked, false);
    assert.equal(toast.hidden, true, "declined 时不得弹错误 toast");
  } finally {
    h2.w.close();
  }

  // 3. needs-confirm 显示按钮并触发 confirm；对局中返回 409 弹提示
  let confirmCalls = 0;
  const h3 = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ supported: true, enabled: true, state: "needs-confirm", busy: false }) }),
    "/api/spell-timer/confirm": () => {
      confirmCalls++;
      return Promise.resolve({ ok: false, status: 409, json: async () => ({ supported: true, enabled: true, state: "needs-confirm", busy: false, error: "对局结束后再打开" }) });
    },
  });
  try {
    await h3.ready();
    const btn = h3.get("setting-spell-timer-confirm");
    assert.equal(btn.hidden, false);
    btn.click();
    await tick();
    await tick();
    assert.equal(confirmCalls, 1);
    assert.equal(h3.get("toast").textContent, "对局结束后再打开");
  } finally {
    h3.w.close();
  }
});

test("R334-T03 恢复设置备份不得自动打开敌方技能计时、不得触发确认接口", async () => {
  const h = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ supported: true, enabled: false, state: "off", busy: false }) }),
  });
  try {
    await h.ready();
    const exported = await h.w.deepLegendsSettingsBackup.createBackup();
    assert.equal("spellTimer" in exported, false, "导出备份不应包含 spellTimer");

    // 即使外部备份 JSON 夹带 spellTimer.enabled=true，恢复也不得调用 /api/spell-timer/enabled 或 confirm
    await h.w.deepLegendsSettingsBackup.applyBackup({
      renderer: { theme: "dark" },
      spellTimer: { enabled: true, equipment: true },
    });
    const timerPosts = h.calls.filter((c) => c.url.startsWith("/api/spell-timer/") && c.method === "POST");
    assert.equal(timerPosts.length, 0, "恢复备份不得触发任何 /api/spell-timer POST 请求");
  } finally {
    h.w.close();
  }
});

test("R352-P5 双入口 HTML 包含 Tab 装备价值开关；依赖技能计时、独立提交、不触发确认且存储失败回滚", async () => {
  for (const rel of ["index.html", path.join("default", "index.html")]) {
    const html = fs.readFileSync(path.join(__dirname, rel), "utf8");
    const panelMatch = html.match(/<section id="settings-gameplay-panel"[\s\S]*?<\/section>\s*<section id="settings-mayhem-panel"/);
    assert.ok(panelMatch, `${rel}: 缺少 settings-gameplay-panel`);
    const panelHTML = panelMatch[0];
    assert.ok(panelHTML.includes("Tab 装备价值"), `${rel}: 缺少标题「Tab 装备价值」`);
    assert.ok(panelHTML.includes('id="setting-spell-timer-equipment"'), `${rel}: 缺少装备价值开关元素`);
    assert.ok(panelHTML.includes('id="setting-spell-timer-equipment-row"'), `${rel}: 缺少装备价值卡片容器`);
  }

  // 1. 计时关闭时装备价值默认关闭且禁用；重开计时后恢复可操作
  let curStatus = { supported: true, enabled: false, equipment: false, state: "off", busy: false };
  const h1 = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ ...curStatus }) }),
    "/api/spell-timer/enabled": (opts) => {
      const body = JSON.parse(opts.body);
      curStatus = { ...curStatus, enabled: body.enabled, state: body.enabled ? "ready" : "off" };
      return Promise.resolve({ ok: true, json: async () => ({ ...curStatus }) });
    },
    "/api/spell-timer/equipment": (opts) => {
      const body = JSON.parse(opts.body);
      curStatus = { ...curStatus, equipment: body.enabled };
      return Promise.resolve({ ok: true, json: async () => ({ ...curStatus }) });
    },
  });
  try {
    await h1.ready();
    const timerInput = h1.get("setting-spell-timer");
    const equipInput = h1.get("setting-spell-timer-equipment");
    assert.equal(equipInput.checked, false);
    assert.equal(equipInput.disabled, true, "计时关闭时装备价值开关必须禁用");

    // 开启计时 -> 装备开关解锁但仍默认关闭
    timerInput.checked = true;
    timerInput.dispatchEvent(new h1.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(equipInput.disabled, false);
    assert.equal(equipInput.checked, false);

    // 开启装备价值 -> 仅调用 /api/spell-timer/equipment，不触发 /api/spell-timer/confirm
    equipInput.checked = true;
    equipInput.dispatchEvent(new h1.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(equipInput.checked, true);
    const equipPosts = h1.calls.filter((c) => c.url === "/api/spell-timer/equipment" && c.method === "POST");
    const confirmPosts = h1.calls.filter((c) => c.url === "/api/spell-timer/confirm");
    assert.equal(equipPosts.length, 1);
    assert.equal(equipPosts[0].body.enabled, true);
    assert.equal(confirmPosts.length, 0, "切换装备价值不得触发原计时确认接口");

    // 关闭计时再重开：关闭时禁用，重开后恢复勾选状态
    timerInput.checked = false;
    timerInput.dispatchEvent(new h1.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(equipInput.disabled, true);
    timerInput.checked = true;
    timerInput.dispatchEvent(new h1.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(equipInput.disabled, false);
    assert.equal(equipInput.checked, true);
  } finally {
    h1.w.close();
  }

  // 2. 存储失败返回 500 时回滚开关并弹错误提示
  const h2 = setupSpellTimerSettingsHarness({
    "/api/spell-timer/status": () => Promise.resolve({ ok: true, json: async () => ({ supported: true, enabled: true, equipment: false, state: "ready", busy: false }) }),
    "/api/spell-timer/equipment": () => Promise.resolve({ ok: false, status: 500, json: async () => ({ supported: true, enabled: true, equipment: false, state: "ready", busy: false, error: "设置保存失败" }) }),
  });
  try {
    await h2.ready();
    const equipInput = h2.get("setting-spell-timer-equipment");
    equipInput.checked = true;
    equipInput.dispatchEvent(new h2.w.Event("change", { bubbles: true }));
    await tick();
    await tick();
    assert.equal(equipInput.checked, false, "存储失败时必须回滚勾选态");
    assert.equal(h2.get("toast").textContent, "设置保存失败");
  } finally {
    h2.w.close();
  }
});
