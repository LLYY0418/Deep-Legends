"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");

const tick = () => new Promise((resolve) => setImmediate(resolve));
const clone = (value) => JSON.parse(JSON.stringify(value));

const DEFAULT_MAYHEM = {
  enabled: true,
  augmentCards: true,
  recommendBadge: true,
  styleFitHint: true,
  champSelectRoster: true,
  champSelectPanel: true,
  liveStyles: true,
  autoWriteItemSets: false,
};

function setupSettingsHarness({
  initialMayhem = DEFAULT_MAYHEM,
  initialValues = {},
  localStorageSeeds = {},
  forceChildrenHiddenBeforeInit = false,
  omitMayhemOnGet = false,
  failNextSave = false,
} = {}) {
  const saved = { schema: 1, values: clone(initialValues), mayhemAssist: clone(initialMayhem) };
  const posts = [];
  let shouldFail = failNextSave;

  const h = require("./update-harness.cjs").harness(undefined, (url, options = {}) => {
    if (url === "/api/ui-preferences") {
      if (options.method === "POST") {
        if (shouldFail) {
          shouldFail = false;
          return Promise.resolve({ ok: false, status: 500, json: async () => ({}) });
        }
        const body = JSON.parse(options.body);
        posts.push(body);
        if (body.mayhemAssist) saved.mayhemAssist = { ...saved.mayhemAssist, ...body.mayhemAssist };
        return Promise.resolve({ ok: true, json: async () => clone(saved) });
      }
      const payload = omitMayhemOnGet ? { schema: 1, values: clone(saved.values) } : clone(saved);
      return Promise.resolve({ ok: true, json: async () => payload });
    }
    if (url === "/api/github/stars") return Promise.resolve({ ok: true, json: async () => ({ count: 0 }) });
    if (url === "/api/settings/summoner-keys") return Promise.resolve({ ok: true, json: async () => ({ keys: ["D", "F"], flashSlot: null }) });
    if (url === "/api/update/settings") return Promise.resolve({ ok: true, json: async () => ({ automatic: true, autoDownload: true, mirrors: [""] }) });
    if (url === "/api/client-autostart") return Promise.resolve({ ok: true, json: async () => ({ block: true }) });
    return Promise.resolve({ ok: true, json: async () => ({}) });
  });

  for (const [key, value] of Object.entries(localStorageSeeds)) {
    h.w.localStorage.setItem(key, value);
  }
  if (forceChildrenHiddenBeforeInit) {
    h.get("setting-mayhem-children").hidden = true;
  }

  h.w.AbortSignal = AbortSignal;
  let initialize;
  h.w.deepLegendsSections = { register: (name, fn) => { if (name === "settings-preferences") initialize = fn; } };
  h.w.eval(fs.readFileSync(path.join(__dirname, "ui-preferences.js"), "utf8"));
  h.w.eval(fs.readFileSync(path.join(__dirname, "settings-preferences.js"), "utf8"));

  return {
    ...h,
    saved,
    posts,
    setFailNextSave(value) { shouldFail = Boolean(value); },
    async ready() {
      await h.w.deepLegendsPreferenceStorage.ready;
      initialize();
      await tick();
    },
  };
}

test("R325-T2 海斗助手分页位于战绩与对局之后，且双入口 HTML 同步且不含副标题", () => {
  for (const rel of ["index.html", path.join("default", "index.html")]) {
    const html = fs.readFileSync(path.join(__dirname, rel), "utf8");
    const gameplayIdx = html.indexOf('data-settings-page="gameplay"');
    const mayhemIdx = html.indexOf('data-settings-page="mayhem"');
    const tagsIdx = html.indexOf('data-settings-page="player-tags"');
    assert.ok(gameplayIdx > 0 && mayhemIdx > gameplayIdx && tagsIdx > mayhemIdx, `${rel}: 海斗助手分页必须紧跟在战绩与对局之后`);

    const panelMatch = html.match(/<section id="settings-mayhem-panel"[\s\S]*?<\/section>\s*<section id="settings-player-tags-panel"/);
    assert.ok(panelMatch, `${rel}: 缺少 settings-mayhem-panel`);
    const panelHTML = panelMatch[0];
    assert.doesNotMatch(panelHTML, /<p[\s>]/i, `${rel}: 海斗助手设置页不应包含说明性副标题 <p>`);
    for (const label of [
      "海斗助手",
      "游戏内",
      "海克斯推荐卡片",
      "「推荐」标记",
      "流派契合提示",
      "选人阶段",
      "备选席与队友数据",
      "右侧英雄面板",
      "对局页",
      "海克斯流派",
      "选定英雄后自动写入装备方案",
    ]) {
      assert.ok(panelHTML.includes(label), `${rel}: 缺少文案「${label}」`);
    }
  }
});

test("R325-T2/R328-T39 海斗助手默认展开且不可收起，总开关关闭时子行禁用并保留原值", async () => {
  const h = setupSettingsHarness();
  try {
    await h.ready();
    const tab = h.get("settings-tab-mayhem");
    const panel = h.get("settings-mayhem-panel");
    const masterRow = h.get("setting-mayhem-master-row");
    const masterInput = h.get("setting-mayhem-enabled");
    const masterToggle = masterInput.closest(".toggle-control");
    const children = h.get("setting-mayhem-children");
    const childRows = [...children.querySelectorAll("[data-mayhem-assist-row]")];
    const events = [];
    h.w.addEventListener("deep-legends:mayhem-assist-changed", (event) => events.push(event.detail));

    // 切到海斗助手分页，默认展开且无折叠状态属性。
    tab.click();
    assert.equal(panel.hidden, false);
    assert.equal(masterRow.hasAttribute("aria-expanded"), false, "总开关行不应带 aria-expanded");
    assert.equal(masterRow.hasAttribute("role"), false, "总开关行不应作为可收起按钮");
    assert.equal(children.hidden, false, "海斗助手子开关应默认展开");
    assert.equal(childRows.length, 7);

    // 1. 点总开关（input 或 toggle-control）正常切换总开关，不收起子分组。
    masterInput.click();
    await tick();
    await tick();
    assert.equal(children.hidden, false, "点击总开关 input 不应收起子开关");
    assert.equal(masterInput.checked, false);
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), false);

    masterToggle.click();
    await tick();
    await tick();
    assert.equal(children.hidden, false, "点击 toggle-control 不应收起子开关");
    assert.equal(masterInput.checked, true);
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), true);

    // 2. 点总开关行标题区域不会收起子开关。
    masterRow.querySelector("h3").click();
    assert.equal(masterRow.hasAttribute("aria-expanded"), false);
    assert.equal(masterRow.classList.contains("is-expanded"), false);
    assert.equal(children.hidden, false);

    // 修改两个子项以验证关闭总开关后保留各自原值。
    const badgeInput = h.get("setting-mayhem-recommend-badge");
    const autoWriteInput = h.get("setting-mayhem-auto-write-item-sets");
    assert.equal(badgeInput.checked, true);
    assert.equal(autoWriteInput.checked, false);
    badgeInput.click();
    await tick();
    await tick();
    autoWriteInput.click();
    await tick();
    await tick();
    assert.equal(h.w.mayhemAssistEnabled("recommendBadge"), false);
    assert.equal(h.w.mayhemAssistEnabled("autoWriteItemSets"), true);

    // 3. 点击总开关关闭：保持展开，所有子行进入 is-disabled 且保留各自 checked 值。
    masterInput.click();
    await tick();
    await tick();
    assert.equal(masterRow.hasAttribute("aria-expanded"), false);
    assert.equal(children.hidden, false, "切换总开关不应收起子开关");
    assert.equal(masterInput.checked, false);
    for (const row of childRows) {
      const input = row.querySelector("input[data-mayhem-assist-key]");
      assert.equal(row.classList.contains("is-disabled"), true, `${row.dataset.mayhemAssistRow} 应带有 is-disabled`);
      assert.equal(input.disabled, true, `${row.dataset.mayhemAssistRow} 开关应禁用`);
      assert.equal(h.w.mayhemAssistEnabled(row.dataset.mayhemAssistRow), false, "总开关关闭时所有子项必须返回 false");
    }
    assert.equal(h.w.mayhemAssistEnabled("enabled"), false);
    assert.equal(h.w.mayhemAssistEnabled("unknown"), false);
    assert.equal(badgeInput.checked, false, "总开关关闭后应保留 recommendBadge=false");
    assert.equal(autoWriteInput.checked, true, "总开关关闭后应保留 autoWriteItemSets=true");
    assert.equal(h.get("setting-mayhem-augment-cards").checked, true, "总开关关闭后应保留 augmentCards=true");

    // 4. 重新打开总开关：移除 is-disabled，恢复各自原值与 mayhemAssistEnabled。
    masterInput.click();
    await tick();
    await tick();
    assert.equal(masterInput.checked, true);
    for (const row of childRows) {
      const input = row.querySelector("input[data-mayhem-assist-key]");
      assert.equal(row.classList.contains("is-disabled"), false);
      assert.equal(input.disabled, false);
    }
    assert.equal(badgeInput.checked, false);
    assert.equal(autoWriteInput.checked, true);
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), true);
    assert.equal(h.w.mayhemAssistEnabled("recommendBadge"), false);
    assert.equal(h.w.mayhemAssistEnabled("autoWriteItemSets"), true);

    // 5. 再次点击总开关行及按键盘 Enter / Space 均不可收起。
    masterRow.click();
    assert.equal(children.hidden, false, "点击总开关行不应收起");
    masterRow.dispatchEvent(new h.w.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    assert.equal(children.hidden, false, "按 Enter 不应收起");
    masterRow.dispatchEvent(new h.w.KeyboardEvent("keydown", { key: " ", bubbles: true }));
    assert.equal(children.hidden, false, "按 Space 不应收起");

    // 验证已派发变更通知且持久化写入服务端。
    assert.ok(events.length >= 4, "设置变更后应通知前端");
    assert.equal(h.saved.mayhemAssist.recommendBadge, false);
    assert.equal(h.saved.mayhemAssist.autoWriteItemSets, true);
  } finally {
    h.close();
  }
});

test("R325-T2 旧配置回退默认值、SSE 推送同步与保存失败回滚", async () => {
  const h = setupSettingsHarness({ omitMayhemOnGet: true });
  try {
    await h.ready();
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), true);
    assert.equal(h.w.mayhemAssistEnabled("autoWriteItemSets"), false);

    // 模拟后端 SSE 广播 mayhem-assist-changed，前端应实时同步状态与 DOM。
    const notified = [];
    h.w.addEventListener("deep-legends:mayhem-assist-changed", (e) => notified.push(e.detail));
    const stream = h.streams[0];
    assert.ok(stream && typeof stream.onmessage === "function", "应存在 EventSource 实时连接");
    stream.onmessage({
      data: JSON.stringify({
        type: "mayhem-assist-changed",
        mayhemAssist: { ...DEFAULT_MAYHEM, enabled: false, liveStyles: false },
      }),
    });
    assert.equal(notified.length, 1);
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), false);
    assert.equal(h.get("setting-mayhem-enabled").checked, false);
    assert.equal(h.get("setting-mayhem-live-styles").checked, false);
    assert.equal(h.get("setting-mayhem-children").querySelector('[data-mayhem-assist-row="liveStyles"]').classList.contains("is-disabled"), true);

    // 模拟保存失败：UI 与内存状态均应回滚并给出 toast 提示。
    h.setFailNextSave(true);
    h.get("setting-mayhem-enabled").click();
    await tick();
    await tick();
    assert.equal(h.get("setting-mayhem-enabled").checked, false, "保存失败后应回滚勾选态");
    assert.equal(h.w.mayhemAssistEnabled("augmentCards"), false, "保存失败后不应改变生效状态");
    assert.equal(h.get("toast").hidden, false, "保存失败后应弹出错误提示");
  } finally {
    h.close();
  }
});

test("R327-P2 「推荐」标记与流派契合提示在双入口 HTML 中缩进为海克斯推荐卡片的下级，且具备缩进样式与零说明文案", () => {
  const { JSDOM } = require("../../desktop/node_modules/jsdom");
  const css = fs.readFileSync(path.join(__dirname, "settings-preferences.css"), "utf8");
  assert.match(css, /\.mayhem-assist-subchildren\s*\{[^}]*margin:\s*0 0 4px 22px[^}]*padding-left:\s*14px[^}]*border-left:/s, "settings-preferences.css 必须提供下级开关缩进与引导竖线样式");

  for (const rel of ["index.html", path.join("default", "index.html")]) {
    const html = fs.readFileSync(path.join(__dirname, rel), "utf8");
    const dom = new JSDOM(html);
    try {
      const d = dom.window.document;
      const panel = d.getElementById("settings-mayhem-panel");
      assert.ok(panel, `${rel}: 缺少 settings-mayhem-panel`);
      assert.equal(panel.querySelectorAll("p").length, 0, `${rel}: 不得新增说明性段落`);

      const cards_row = panel.querySelector('[data-mayhem-assist-row="augmentCards"]');
      assert.ok(cards_row, `${rel}: 缺少 augmentCards 行`);
      const sub_group = cards_row.nextElementSibling;
      assert.ok(sub_group && sub_group.classList.contains("mayhem-assist-subchildren"), `${rel}: augmentCards 下方应紧跟 .mayhem-assist-subchildren 容器`);

      const sub_rows = [...sub_group.querySelectorAll("[data-mayhem-assist-row]")];
      assert.deepEqual(
        sub_rows.map((row) => row.dataset.mayhemAssistRow),
        ["recommendBadge", "styleFitHint"],
        `${rel}: 下级容器内应依次包含 recommendBadge 与 styleFitHint`,
      );
      for (const row of sub_rows) {
        assert.equal(row.dataset.mayhemAssistParent, "augmentCards", `${rel}: ${row.dataset.mayhemAssistRow} 必须声明上级 augmentCards`);
      }
    } finally {
      dom.window.close();
    }
  }
});

test("R327-P2 关闭海克斯推荐卡片时禁用两个下级开关并保留原值，重开后恢复可操作，且兼容初始关闭、总开关嵌套、SSE 与失败回滚", async () => {
  const h = setupSettingsHarness();
  try {
    await h.ready();
    h.get("settings-tab-mayhem").click();
    h.get("setting-mayhem-master-row").querySelector("h3").click();

    const master_input = h.get("setting-mayhem-enabled");
    const cards_input = h.get("setting-mayhem-augment-cards");
    const badge_input = h.get("setting-mayhem-recommend-badge");
    const fit_input = h.get("setting-mayhem-style-fit-hint");
    const live_styles_input = h.get("setting-mayhem-live-styles");
    const children = h.get("setting-mayhem-children");
    const badge_row = children.querySelector('[data-mayhem-assist-row="recommendBadge"]');
    const fit_row = children.querySelector('[data-mayhem-assist-row="styleFitHint"]');
    const live_styles_row = children.querySelector('[data-mayhem-assist-row="liveStyles"]');

    // 先把「推荐」标记改为关闭、保持「流派契合提示」为开启，形成不对称原值。
    badge_input.click();
    await tick();
    await tick();
    assert.equal(badge_input.checked, false);
    assert.equal(fit_input.checked, true);
    assert.equal(h.saved.mayhemAssist.recommendBadge, false);
    assert.equal(h.saved.mayhemAssist.styleFitHint, true);

    // 1. 关闭父开关「海克斯推荐卡片」：两下级开关禁用变灰且原值不丢，其他同级开关仍可用。
    cards_input.click();
    await tick();
    await tick();
    assert.equal(cards_input.checked, false);
    assert.equal(badge_row.classList.contains("is-disabled"), true, "父开关关闭时 recommendBadge 应置灰");
    assert.equal(fit_row.classList.contains("is-disabled"), true, "父开关关闭时 styleFitHint 应置灰");
    assert.equal(badge_input.disabled, true, "父开关关闭时 recommendBadge 应禁用");
    assert.equal(fit_input.disabled, true, "父开关关闭时 styleFitHint 应禁用");
    assert.equal(badge_input.checked, false, "禁用时必须保留 recommendBadge 原值 false");
    assert.equal(fit_input.checked, true, "禁用时必须保留 styleFitHint 原值 true");
    assert.equal(h.saved.mayhemAssist.recommendBadge, false, "关闭父开关不得改写服务端 recommendBadge");
    assert.equal(h.saved.mayhemAssist.styleFitHint, true, "关闭父开关不得改写服务端 styleFitHint");
    assert.equal(live_styles_row.classList.contains("is-disabled"), false, "其他同级开关不应受影响");
    assert.equal(live_styles_input.disabled, false, "其他同级开关应保持可操作");

    // 禁用期间点击下级开关无效，不发保存请求也不改变值。
    const post_count_before = h.posts.length;
    badge_input.click();
    fit_input.click();
    await tick();
    await tick();
    assert.equal(h.posts.length, post_count_before, "禁用状态下点击下级开关不得触发保存");
    assert.equal(badge_input.checked, false);
    assert.equal(fit_input.checked, true);

    // 2. 在父开关关闭状态下切换总开关关→开：两下级仍保持禁用且保留原值，父开关与其他同级恢复可操作。
    master_input.click();
    await tick();
    await tick();
    assert.equal(cards_input.disabled, true);
    assert.equal(badge_input.disabled, true);
    assert.equal(fit_input.disabled, true);
    assert.equal(live_styles_input.disabled, true);

    master_input.click();
    await tick();
    await tick();
    assert.equal(cards_input.disabled, false);
    assert.equal(cards_input.checked, false);
    assert.equal(live_styles_input.disabled, false);
    assert.equal(badge_row.classList.contains("is-disabled"), true, "总开关重开但父开关仍关时，recommendBadge 应继续禁用");
    assert.equal(fit_row.classList.contains("is-disabled"), true, "总开关重开但父开关仍关时，styleFitHint 应继续禁用");
    assert.equal(badge_input.disabled, true);
    assert.equal(fit_input.disabled, true);
    assert.equal(badge_input.checked, false);
    assert.equal(fit_input.checked, true);

    // 3. 重新打开父开关失败时回滚：两下级继续保持禁用。
    h.setFailNextSave(true);
    cards_input.click();
    await tick();
    await tick();
    assert.equal(cards_input.checked, false);
    assert.equal(badge_input.disabled, true);
    assert.equal(fit_input.disabled, true);

    // 4. 成功重新打开父开关：两下级解除禁用并保留原值，可继续切换。
    cards_input.click();
    await tick();
    await tick();
    assert.equal(cards_input.checked, true);
    assert.equal(badge_row.classList.contains("is-disabled"), false);
    assert.equal(fit_row.classList.contains("is-disabled"), false);
    assert.equal(badge_input.disabled, false);
    assert.equal(fit_input.disabled, false);
    assert.equal(badge_input.checked, false, "重开父开关后 recommendBadge 原值应保留");
    assert.equal(fit_input.checked, true, "重开父开关后 styleFitHint 原值应保留");

    fit_input.click();
    await tick();
    await tick();
    assert.equal(fit_input.checked, false, "重开父开关后应可继续切换下级开关");
    assert.equal(h.saved.mayhemAssist.styleFitHint, false);

    // 5. SSE 推送 augmentCards=false 时两下级实时进入禁用态且保留原值。
    h.streams[0].onmessage({
      data: JSON.stringify({
        type: "mayhem-assist-changed",
        mayhemAssist: { ...DEFAULT_MAYHEM, enabled: true, augmentCards: false, recommendBadge: false, styleFitHint: true },
      }),
    });
    assert.equal(badge_row.classList.contains("is-disabled"), true);
    assert.equal(fit_row.classList.contains("is-disabled"), true);
    assert.equal(badge_input.disabled, true);
    assert.equal(fit_input.disabled, true);
    assert.equal(badge_input.checked, false);
    assert.equal(fit_input.checked, true);
  } finally {
    h.close();
  }

  // 6. 初始配置即为 augmentCards=false 时，首次加载即禁用两下级且保留原值。
  const h_init = setupSettingsHarness({
    initialMayhem: { ...DEFAULT_MAYHEM, enabled: true, augmentCards: false, recommendBadge: false, styleFitHint: true },
  });
  try {
    await h_init.ready();
    const children = h_init.get("setting-mayhem-children");
    const badge_row = children.querySelector('[data-mayhem-assist-row="recommendBadge"]');
    const fit_row = children.querySelector('[data-mayhem-assist-row="styleFitHint"]');
    assert.equal(h_init.get("setting-mayhem-augment-cards").checked, false);
    assert.equal(h_init.get("setting-mayhem-augment-cards").disabled, false);
    assert.equal(badge_row.classList.contains("is-disabled"), true);
    assert.equal(fit_row.classList.contains("is-disabled"), true);
    assert.equal(h_init.get("setting-mayhem-recommend-badge").disabled, true);
    assert.equal(h_init.get("setting-mayhem-style-fit-hint").disabled, true);
    assert.equal(h_init.get("setting-mayhem-recommend-badge").checked, false);
    assert.equal(h_init.get("setting-mayhem-style-fit-hint").checked, true);
  } finally {
    h_init.close();
  }
});

test("R328 T39 N8：双入口 HTML 与样式无海斗助手收起入口，且已存旧收起状态值完全忽略", async () => {
  const { JSDOM } = require("../../desktop/node_modules/jsdom");
  const css = fs.readFileSync(path.join(__dirname, "settings-preferences.css"), "utf8");
  assert.doesNotMatch(css, /\.mayhem-assist-chevron\b/, "settings-preferences.css 不应保留收起箭头样式");
  assert.doesNotMatch(css, /\.setting-card\.mayhem-assist-master\s*\{[^}]*cursor:\s*pointer/s, "总开关行不应呈现可点击收起手形光标");

  for (const rel of ["index.html", path.join("default", "index.html")]) {
    const html = fs.readFileSync(path.join(__dirname, rel), "utf8");
    const dom = new JSDOM(html);
    try {
      const d = dom.window.document;
      const panel = d.getElementById("settings-mayhem-panel");
      const masterRow = d.getElementById("setting-mayhem-master-row");
      const children = d.getElementById("setting-mayhem-children");
      assert.ok(panel && masterRow && children, `${rel}: 缺少海斗助手设置节点`);
      assert.equal(panel.querySelector(".mayhem-assist-chevron"), null, `${rel}: DOM 中不得存在收起箭头`);
      assert.equal(panel.querySelector("button"), null, `${rel}: 海斗助手分组内不应存在收起按钮`);
      assert.equal(panel.querySelector("[aria-expanded]"), null, `${rel}: 海斗助手分组内不应存在 aria-expanded 折叠入口`);
      assert.equal(masterRow.hasAttribute("role"), false, `${rel}: 总开关行不应设置 role="button"`);
      assert.equal(masterRow.hasAttribute("tabindex"), false, `${rel}: 总开关行不应设置 tabindex`);
      assert.equal(masterRow.hasAttribute("aria-controls"), false, `${rel}: 总开关行不应设置 aria-controls`);
      assert.equal(children.hasAttribute("hidden"), false, `${rel}: 子开关容器默认必须展开（不带 hidden）`);
    } finally {
      dom.window.close();
    }
  }

  // 预置可能存在的历史收起存储值与残留 hidden 状态，初始化后必须忽略并保持展开。
  const legacyCollapseSeeds = {
    "lol-loot-mayhem-assist-expanded": "false",
    "lol-loot-mayhem-assist-collapsed": "true",
    "lol-loot-settings-mayhem-collapsed": "true",
  };
  const h = setupSettingsHarness({
    initialMayhem: { ...DEFAULT_MAYHEM, expanded: false, collapsed: true },
    initialValues: legacyCollapseSeeds,
    localStorageSeeds: legacyCollapseSeeds,
    forceChildrenHiddenBeforeInit: true,
  });
  try {
    await h.ready();
    h.get("settings-tab-mayhem").click();
    const masterRow = h.get("setting-mayhem-master-row");
    const children = h.get("setting-mayhem-children");

    assert.equal(children.hidden, false, "历史收起存储值与残留 hidden 必须被忽略，保持展开");
    assert.equal(masterRow.hasAttribute("aria-expanded"), false);
    assert.equal(masterRow.querySelector(".mayhem-assist-chevron"), null);

    // 点击标题行与按键不触发收起，也不向服务端或本地写入新的收起状态。
    const postsBefore = h.posts.length;
    masterRow.querySelector("h3").click();
    masterRow.click();
    masterRow.dispatchEvent(new h.w.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    masterRow.dispatchEvent(new h.w.KeyboardEvent("keydown", { key: " ", bubbles: true }));
    await tick();
    assert.equal(children.hidden, false);
    assert.equal(h.posts.length, postsBefore, "点击标题行不应产生任何保存请求");

    // 侧边栏收起按钮等其他设置控件保持正常存在，不受影响。
    assert.ok(h.get("settings-sidebar-toggle"), "其他设置项（如侧边栏收起）不应受影响");
  } finally {
    h.close();
  }
});
