'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { JSDOM } = require('../../desktop/node_modules/jsdom');
const { read, compile } = require('./r188-harness.cjs');

const webDir = __dirname;
const runtimeSource = read('runtime.js');
const sectionLoaderSource = read('section-loader.js');
const gameplaySource = read('gameplay.js');
const mayhemLiveSource = fs.readFileSync(path.join(webDir, 'mayhem-live.js'), 'utf8');
const mayhemChampSelectSource = fs.readFileSync(path.join(webDir, 'mayhem-champ-select.js'), 'utf8');
const mayhemChampSelectCSS = fs.readFileSync(path.join(webDir, 'mayhem-champ-select.css'), 'utf8');
const indexHTML = read('index.html');
const embeddedAssetsGo = fs.readFileSync(path.join(webDir, '..', 'embedded_assets.go'), 'utf8');

function createJsonResponse(body, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    async json() {
      return body;
    },
  };
}

function flushMicrotasks() {
  return new Promise((resolve) => setImmediate(resolve))
    .then(() => new Promise((resolve) => setImmediate(resolve)))
    .then(() => new Promise((resolve) => setImmediate(resolve)));
}

function sampleStylesPayload(championId = 145) {
  return {
    championId,
    patch: '16.23',
    styles: [
      {
        kind: 'topWinRate',
        name: '小蜜蜂+牙仙子+回归基本功',
        augments: [
          { id: 1001, name: '小蜜蜂', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png', core: true },
          { id: 1002, name: '牙仙子', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fteeth.png', core: false },
          { id: 1003, name: '回归基本功', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbasics.png', core: false },
        ],
        winRate: 0.588,
        games: 423000,
        coreItems: [6655, 3089, 4645],
        starterItems: [3802],
        boots: [3020],
      },
      {
        kind: 'topGames',
        name: '虚幻武器+小蜜蜂',
        augments: [
          { id: 1004, name: '虚幻武器', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fether.png', core: true },
          { id: 1001, name: '小蜜蜂', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png', core: false },
        ],
        winRate: 0.535,
        games: 808000,
        coreItems: [6655, 2510, 4645],
        starterItems: [1042],
        boots: [3006],
      },
    ],
  };
}

function sampleInsightPayload({
  withDuo = true,
  withSwaps = true,
  teamTier = 'A',
  teamLabel = '较强',
  percentile = 76.4,
} = {}) {
  return {
    patch: '16.23',
    champions: {
      238: { tier: 'C', winRate: 0.475, games: 12000 },
      89: { tier: 'A', winRate: 0.518, games: 18500 },
      145: { tier: 'B', winRate: 0.487, games: 41000 },
      63: { tier: 'OP', winRate: 0.562, games: 39000 },
      875: { tier: 'A', winRate: 0.524, games: 24000 },
      103: { tier: 'A', winRate: 0.516, games: 28000 },
      86: { tier: 'D', winRate: 0.449, games: 9800 },
      99: { tier: 'S', winRate: 0.531, games: 36000 },
      45: { tier: 'OP', winRate: 0.554, games: 31000 },
    },
    team: {
      tier: teamTier,
      label: teamLabel,
      percentile,
      score: 0.42,
      ...(withDuo ? { duo: { championA: 63, championB: 875, delta: 0.031 } } : {}),
    },
    swaps: withSwaps
      ? [
        {
          championId: 45,
          team: { tier: 'S', label: '很强', percentile: 88.2, score: 0.71 },
        },
        {
          championId: 99,
          team: { tier: 'A', label: '较强', percentile: 81.0, score: 0.59 },
        },
      ]
      : [],
  };
}

function sampleChampSelectLiveData(overrides = {}) {
  return {
    available: true,
    phase: 'ChampSelect',
    gameId: 9001,
    queueId: 2400,
    gameMode: 'KIWI',
    mapId: 12,
    currentChampionId: 145,
    benchEnabled: true,
    benchChampionIds: [103, 86, 99, 45],
    subsetChampionIds: [],
    timer: { phase: 'FINALIZATION', adjustedTimeLeftInPhase: 21000, internalNowInEpochMs: 1700000000000 },
    players: [
      { isAlly: true, teamId: 100, cellId: 0, championId: 238, championName: '影流之主', displayName: '队友一' },
      { isAlly: true, teamId: 100, cellId: 1, championId: 89, championName: '曙光女神', displayName: '队友二' },
      { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 145, championName: '卡莎', displayName: '自己' },
      { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂', displayName: '队友四' },
      { isAlly: true, teamId: 100, cellId: 4, championId: 875, championName: '腕豪', displayName: '队友五' },
      // 敌方不应出现在我方选人洞察中
      { isAlly: false, teamId: 200, cellId: 5, championId: 222, championName: '金克丝', displayName: '对手一' },
    ],
    ...overrides,
  };
}

function createHarness({
  enabled = true,
  champSelectRoster = true,
  champSelectPanel = true,
  liveStyles = true,
  autoWriteItemSets = false,
  fetchImpl,
  liveData = sampleChampSelectLiveData(),
  withMayhemLive = true,
} = {}) {
  const dom = new JSDOM('<!doctype html><html><head></head><body><main id="mount"></main></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  const switches = { enabled, champSelectRoster, champSelectPanel, liveStyles, autoWriteItemSets };
  const fetchCalls = [];
  const diagnostics = [];
  let renderLiveCount = 0;

  w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
  w.cancelAnimationFrame = (id) => clearTimeout(id);
  w.eval(runtimeSource);
  w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
  w.reportFlowDiagnostic = (...args) => diagnostics.push(args);
  w.fetch = async (url, options = {}) => {
    fetchCalls.push({ url: String(url), options });
    if (typeof fetchImpl === 'function') return fetchImpl(String(url), options);
    if (String(url).startsWith('/api/mayhem/champ-select-insight')) {
      return createJsonResponse(sampleInsightPayload(), 200);
    }
    if (String(url).startsWith('/api/mayhem/styles')) {
      return createJsonResponse(sampleStylesPayload(), 200);
    }
    throw new Error(`unexpected fetch: ${url}`);
  };

  const championCatalog = {
    champions: [
      { id: 238, nameZh: '影流之主' },
      { id: 89, nameZh: '曙光女神' },
      { id: 145, nameZh: '卡莎' },
      { id: 63, nameZh: '复仇焰魂' },
      { id: 875, nameZh: '腕豪' },
      { id: 103, nameZh: '九尾妖狐' },
      { id: 86, nameZh: '德玛西亚之力' },
      { id: 99, nameZh: '光辉女郎' },
      { id: 45, nameZh: '邪恶小法师' },
      { id: 222, nameZh: '暴走萝莉' },
    ],
  };

  w.deepLegendsChampionSearch = { getCatalog: () => championCatalog };

  const mountEl = d.getElementById('mount');
  const target = { championId: liveData.currentChampionId || 0, gameId: liveData.gameId || 9001 };
  const hostState = {
    section: 'live',
    live: liveData,
    champSelectLite: null,
    liveLiteRequestVersion: 0,
    historyFilterCatalog: championCatalog,
    augmentCatalog: new Map([[1001, { rarity: 'gold' }], [1003, { rarity: 'prismatic' }]]),
  };

  let lastRawHTML = '';
  const renderIntoMount = () => {
    lastRawHTML = withMayhemLive
      ? w.deepLegendsMayhemLive.render(hostState.live, target)
      : w.deepLegendsMayhemChampSelect.render(hostState.live, target);
    mountEl.innerHTML = lastRawHTML;
    w.deepLegendsMayhemChampSelect?.applyMetricBars?.(mountEl);
  };

  w.deepLegendsGameAutoConfig = {
    state: hostState,
    escapeHTML: w.deepLegendsRuntime.escapeHTML,
    iconFigure: (kind, id, label, size = '') => `<span class="game-icon is-${size} is-champion-art" data-reused-icon="${kind}:${id}"><img data-queued-src="/api/image?id=${id}" alt="${label}" data-game-image></span>`,
    renderItemIcon: (id) => `<span class="item-option-button" data-reused-item="${id}" role="img" tabindex="-1"><span class="game-icon is-large"><img data-queued-src="/api/image?item=${id}" alt="装备 ${id}" data-game-image></span></span>`,
    renderLive: () => {
      renderLiveCount += 1;
      renderIntoMount();
    },
  };

  const registered = new Map();
  w.deepLegendsSections = {
    register: (name, cb) => registered.set(name, cb),
    loadStyle: async () => {},
    load: async () => {},
  };

  if (withMayhemLive) {
    w.eval(mayhemLiveSource);
  }
  w.eval(mayhemChampSelectSource);

  return {
    dom,
    w,
    d,
    mountEl,
    hostState,
    target,
    switches,
    fetchCalls,
    diagnostics,
    registered,
    get lastRawHTML() { return lastRawHTML; },
    get renderLiveCount() { return renderLiveCount; },
    render() {
      renderIntoMount();
      return lastRawHTML;
    },
    setSwitches(patch) {
      Object.assign(switches, patch);
      w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed', { detail: { ...switches } }));
    },
    close() {
      w.dispatchEvent(new w.Event('deep-legends:dispose'));
      dom.window.close();
    },
  };
}

test('R325 T6：备选席/友方/自己层级胜率标签与右侧当前英雄卡完整渲染，复用 T5 流派且严守红线', async () => {
  const h = createHarness();
  try {
    h.render();
    await flushMicrotasks();

    // 校验 C2 接口参数：仅含己方 5 人（不含敌方 222）、self=145、bench 按顺序传入
    const insightCalls = h.fetchCalls.filter((c) => c.url.startsWith('/api/mayhem/champ-select-insight'));
    assert.equal(insightCalls.length, 1);
    const parsedUrl = new URL(insightCalls[0].url, 'http://fixture');
    assert.equal(parsedUrl.searchParams.get('team'), '238,89,145,63,875');
    assert.equal(parsedUrl.searchParams.get('self'), '145');
    assert.equal(parsedUrl.searchParams.get('bench'), '103,86,99,45');

    // 流派只请求一次（T5 与 T6 共享缓存）
    const styleCalls = h.fetchCalls.filter((c) => c.url.startsWith('/api/mayhem/styles'));
    assert.equal(styleCalls.length, 1);
    assert.equal(styleCalls[0].url, '/api/mayhem/styles?championId=145');

    const root = h.d.querySelector('[data-mayhem-champ-select]');
    assert.ok(root, '应渲染选人兜底区块');
    assert.equal(root.dataset.mayhemCsLayout, 'both');

    // 1. 备选席标签（复用 tier-icons，显示 OP/S/A/D 与胜率，高于自己的有 ▲）
    const benchItems = [...root.querySelectorAll('[data-mayhem-cs-bench-item]')];
    assert.equal(benchItems.length, 4);
    assert.deepEqual(benchItems.map((el) => el.dataset.mayhemCsBenchItem), ['103', '86', '99', '45']);

    const veigarBench = benchItems[3];
    assert.equal(veigarBench.dataset.benchBetter, 'true');
    assert.equal(veigarBench.querySelector('img.tier-badge').getAttribute('src'), '/tier-icons/op.svg');
    assert.match(veigarBench.textContent, /邪恶小法师/);
    assert.match(veigarBench.textContent, /55\.4%/);
    assert.match(veigarBench.textContent, /▲/);

    const garenBench = benchItems[1];
    assert.equal(garenBench.dataset.benchBetter, undefined);
    assert.equal(garenBench.querySelector('img.tier-badge').getAttribute('src'), '/tier-icons/yourgg-d.svg');
    assert.match(garenBench.textContent, /44\.9%/);
    assert.doesNotMatch(garenBench.textContent, /▲/);

    // 2. 友方与自己标签（不含敌方 222，自己行带标记）
    const teamRows = [...root.querySelectorAll('[data-mayhem-cs-team-item]')];
    assert.equal(teamRows.length, 5);
    assert.deepEqual(teamRows.map((el) => el.dataset.mayhemCsTeamItem), ['238', '89', '145', '63', '875']);
    const selfRow = root.querySelector('[data-mayhem-cs-self="true"]');
    assert.ok(selfRow, '自己行应有标识');
    assert.equal(selfRow.dataset.mayhemCsTeamItem, '145');
    assert.equal(selfRow.querySelector('img.tier-badge').getAttribute('src'), '/tier-icons/yourgg-b.svg');
    assert.match(selfRow.textContent, /卡莎.*自己.*48\.7%/);

    // 3. 右侧当前英雄卡
    const panel = root.querySelector('[data-mayhem-cs-panel]');
    assert.ok(panel);

    // 当前英雄
    const current = panel.querySelector('[data-mayhem-cs-current]');
    assert.match(current.textContent, /卡莎/);
    assert.match(current.textContent, /48\.7%/);
    assert.equal(current.querySelector('img.tier-badge').getAttribute('src'), '/tier-icons/yourgg-b.svg');

    // 团队强度：梯度（tier+label）、「强于 xx% 的阵容」、进度条（percentile）、双人协同
    const strength = panel.querySelector('[data-mayhem-cs-team-strength]');
    assert.equal(strength.querySelector('img.tier-badge').getAttribute('src'), '/tier-icons/yourgg-a.svg');
    assert.match(strength.textContent, /较强/);
    assert.match(strength.textContent, /强于\s*76%\s*的阵容/);
    const bar = strength.querySelector('.mayhem-cs-meter-fill');
    assert.equal(bar.dataset.barWidth, '76.4');
    assert.equal(bar.getAttribute('aria-valuenow'), '76');
    assert.equal(bar.style.width, '76.4%', '进度条应经 CSSOM 同步宽度');

    const duo = strength.querySelector('[data-mayhem-cs-duo]');
    assert.ok(duo, '有 duo 时应显示双人协同');
    assert.match(duo.textContent, /双人协同/);
    assert.match(duo.textContent, /复仇焰魂/);
    assert.match(duo.textContent, /腕豪/);
    assert.match(duo.textContent, /\+3\.1%/);

    // 备选席更强提示（swaps 第一项）
    const swap = panel.querySelector('[data-mayhem-cs-swap]');
    assert.ok(swap);
    assert.match(swap.textContent, /换 邪恶小法师 阵容更强/);
    assert.match(swap.textContent, /55\.4%/);
    assert.match(swap.textContent, /S · 强于 88%/);

    // 两个流派（最高胜率 / 最高场次，复用 T5 卡片）
    const styleCards = [...panel.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card')];
    assert.equal(styleCards.length, 2);
    assert.deepEqual(styleCards.map((c) => c.dataset.mayhemStyleKind), ['topWinRate', 'topGames']);
    assert.match(styleCards[0].textContent, /最高胜率.*小蜜蜂\+牙仙子\+回归基本功.*58\.8%/);
    assert.match(styleCards[1].textContent, /最高场次.*虚幻武器\+小蜜蜂.*53\.5%/);
    assert.ok(styleCards[0].querySelector('[data-reused-item="6655"]'), '流派核心装应复用 renderItemIcon');

    // 红线检查：原始 HTML 无内联 style= / <script>，无五人贡献、无预估胜率、无口径/免责/来源标注文字
    assert.doesNotMatch(h.lastRawHTML, /\sstyle=/i, '渲染 HTML 禁止包含内联 style 属性');
    assert.doesNotMatch(h.lastRawHTML, /<script/i, '渲染 HTML 禁止包含 script 标签');
    assert.equal(panel.querySelector('.contrib'), null, '禁止显示五人贡献');
    assert.doesNotMatch(root.textContent, /预估胜率|预测胜率|阵容胜率|五人贡献|个人贡献|统计口径|口径|免责|仅供参考|不构成|贝叶斯|ARAMKit|强烈建议/i,
      '不得含预估胜率、五人贡献、口径、免责或来源标注文字');
  } finally {
    h.close();
  }
});

test('R325 T6：champSelectRoster / champSelectPanel 与总开关独立显隐，事件即时生效', async () => {
  const h = createHarness({
    champSelectRoster: false,
    champSelectPanel: false,
    liveStyles: false,
  });
  try {
    // 初始两个选人开关都关闭：不渲染也不发请求
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]'), null);
    assert.equal(h.fetchCalls.length, 0, '开关关闭时不得发选人洞察或流派请求');

    // 仅开启 champSelectRoster：显示标签，隐藏右侧卡，不拉流派
    h.setSwitches({ champSelectRoster: true });
    await flushMicrotasks();
    assert.ok(h.d.querySelector('[data-mayhem-cs-roster]'));
    assert.equal(h.d.querySelector('[data-mayhem-cs-panel]'), null);
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]').dataset.mayhemCsLayout, 'roster');
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 0, '仅开 roster 不拉流派');

    // 仅开启 champSelectPanel（关闭 roster 和 liveStyles）：隐藏标签，显示右侧卡但隐藏海克斯流派且不拉流派
    h.setSwitches({ champSelectRoster: false, champSelectPanel: true, liveStyles: false });
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-roster]'), null);
    assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]').dataset.mayhemCsLayout, 'panel');
    assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null,
      'liveStyles 关闭时，右侧卡不展示海克斯流派');
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 0, 'liveStyles 关闭时不拉流派');
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, 'liveStyles 关闭时下方独立流派区保持隐藏');

    // 打开 liveStyles：实时拉取并展示右侧卡流派与下方独立流派区
    h.setSwitches({ liveStyles: true });
    await flushMicrotasks();
    assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2,
      'liveStyles 与 champSelectPanel 同时开启时，右侧卡展示两个流派');
    assert.ok(h.d.querySelector('[data-mayhem-styles]'), 'liveStyles 开启时下方独立流派区展示');

    // 两个同时开启
    h.setSwitches({ champSelectRoster: true, champSelectPanel: true });
    assert.ok(h.d.querySelector('[data-mayhem-cs-roster]'));
    assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]').dataset.mayhemCsLayout, 'both');

    // 总开关关闭：整个选人兜底立即消失
    h.setSwitches({ enabled: false });
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]'), null, '总开关关闭后立即隐藏');

    // 总开关重新开启：按各自子开关状态恢复显示
    h.setSwitches({ enabled: true });
    assert.ok(h.d.querySelector('[data-mayhem-cs-roster]'));
    assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));
  } finally {
    h.close();
  }
});

test('R325 T6：swaps 为空不显示更强提示、无 duo 不显示协同、self=0 与接口失败优雅降级', async () => {
  // 1. swaps 为空且无 duo
  {
    const h = createHarness({
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse(sampleInsightPayload({ withDuo: false, withSwaps: false }), 200);
        }
        return createJsonResponse(sampleStylesPayload(), 200);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      assert.equal(h.d.querySelector('[data-mayhem-cs-swap]'), null, 'swaps 为空时不显示备选席更强提示');
      assert.equal(h.d.querySelector('[data-mayhem-cs-duo]'), null, '无 duo 时不显示双人协同');
      assert.ok(h.d.querySelector('[data-mayhem-cs-team-strength]'), '团队强度主体仍正常显示');
    } finally {
      h.close();
    }
  }

  // 2. self=0（自己尚未选定英雄，但队友已选）
  {
    const liveData = sampleChampSelectLiveData({
      currentChampionId: 0,
      players: [
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 0, championName: '' },
        { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂' },
      ],
    });
    const h = createHarness({
      liveData,
      fetchImpl: async (url) => {
        const parsed = new URL(url, 'http://fixture');
        assert.equal(parsed.searchParams.get('team'), '63');
        assert.equal(parsed.searchParams.get('self'), '0');
        return createJsonResponse(sampleInsightPayload({ withDuo: false, withSwaps: false }), 200);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      assert.match(h.d.querySelector('[data-mayhem-cs-current]').textContent, /尚未选定英雄/);
      assert.equal(h.d.querySelector('[data-mayhem-cs-swap]'), null);
      assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null);
    } finally {
      h.close();
    }
  }

  // 3. 接口返回 502：显示简短错误提示，不抛异常且退避不重复请求
  {
    const h = createHarness({
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse({ error: 'upstream' }, 502);
        }
        return createJsonResponse({ error: 'upstream' }, 502);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      const errNode = h.d.querySelector('[data-mayhem-cs-error]');
      assert.ok(errNode, '接口失败时卡片应显示简短错误');
      assert.match(errNode.textContent, /选人数据读取失败/);
      assert.equal(h.diagnostics.some((entry) => entry[0] === 'mayhem_champ_select_client'), true);

      const callsBefore = h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length;
      assert.equal(callsBefore, 1);
      h.render();
      await flushMicrotasks();
      assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 1, '退避期内不重复请求');
    } finally {
      h.close();
    }
  }
});

test('R325 T6：请求节流（team/self/bench 未变化不重复请求）与英雄切换后过期响应丢弃', async () => {
  const resolvers = new Map();
  const h = createHarness({
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        const parsed = new URL(url, 'http://fixture');
        const key = `${parsed.searchParams.get('self')}|${parsed.searchParams.get('bench') || ''}`;
        return new Promise((resolve) => {
          resolvers.set(key, resolve);
        });
      }
      return createJsonResponse(sampleStylesPayload(), 200);
    },
  });

  try {
    // 第一次渲染：self=145, bench=103,86,99,45
    h.render();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 1);

    // 仅 timer 变化，team/self/bench 未变：绝不重复请求
    h.hostState.live.timer = { phase: 'FINALIZATION', adjustedTimeLeftInPhase: 18000, internalNowInEpochMs: 1700000003000 };
    h.render();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 1, '在途同参数不重复请求');

    // 英雄切换为 45（邪恶小法师），备选席换回 145
    h.hostState.live.currentChampionId = 45;
    h.hostState.live.players[2].championId = 45;
    h.hostState.live.players[2].championName = '邪恶小法师';
    h.hostState.live.benchChampionIds = [103, 86, 99, 145];
    h.target.championId = 45;
    h.render();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 2, '换英雄后应发新请求');

    // 新请求先返回（S / 很强 / 91%）
    const resolveNew = resolvers.get('45|103,86,99,145');
    assert.ok(resolveNew);
    resolveNew(createJsonResponse(sampleInsightPayload({
      withDuo: false,
      withSwaps: false,
      teamTier: 'S',
      teamLabel: '很强',
      percentile: 91.2,
    }), 200));
    await flushMicrotasks();

    assert.match(h.d.querySelector('[data-mayhem-cs-team-strength]').textContent, /很强.*强于 91% 的阵容/);

    // 相同 team/self/bench 再次渲染（命中缓存）：不发第 3 次请求
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 2, '命中缓存后未变化不重复请求');

    // 旧请求延迟返回（D / 很弱 / 12%）：必须丢弃，不得回写覆盖新英雄数据
    const resolveOld = resolvers.get('145|103,86,99,45');
    assert.ok(resolveOld);
    resolveOld(createJsonResponse(sampleInsightPayload({
      withDuo: true,
      withSwaps: true,
      teamTier: 'D',
      teamLabel: '很弱',
      percentile: 12.0,
    }), 200));
    await flushMicrotasks();

    const strengthText = h.d.querySelector('[data-mayhem-cs-team-strength]').textContent;
    assert.match(strengthText, /很强.*强于 91% 的阵容/, '过期响应不得覆盖当前英雄团队强度');
    assert.doesNotMatch(strengthText, /很弱|12%/, '过期响应数据不得出现在 DOM 中');
    assert.equal(h.d.querySelector('[data-mayhem-cs-swap]'), null, '过期响应的 swaps 不得回写');

    // 通过 SSE champselect-lite 变更备选席（即使 live.benchChampionIds 未被合并）也能触发新请求
    const liteDetail = {
      type: 'champselect-lite',
      version: 5,
      gameId: 9001,
      benchEnabled: true,
      benchChampionIds: [103, 99],
      subsetChampionIds: [],
      cells: [
        { cellId: 2, championId: 45, championName: '邪恶小法师', locked: true },
      ],
    };
    h.hostState.champSelectLite = liteDetail;
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:champselect-lite', { detail: liteDetail }));
    await flushMicrotasks();
    const callsAfterLite = h.fetchCalls.filter((c) => c.url.includes('champ-select-insight'));
    assert.equal(callsAfterLite.length, 3, 'champselect-lite 更新备选席应触发新请求');
    assert.equal(new URL(callsAfterLite[2].url, 'http://fixture').searchParams.get('bench'), '103,99');
  } finally {
    h.close();
  }
});

test('R325 T6：非海斗与非选人阶段不加载，海斗选人阶段经 mayhem-live 按需加载并兼容 updateLivePanels', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
  w.cancelAnimationFrame = (id) => clearTimeout(id);
  w.eval(runtimeSource);
    w.eval(sectionLoaderSource);
    const scripts = () => [...d.querySelectorAll('script[data-section-module]')];
    const styles = () => [...d.querySelectorAll('link[data-section-style]')];

    const state = {
      section: 'live',
      recommendationTab: 'build',
      recommendationTabTouched: true,
      liveRecommendations: new Map(),
      liveRecommendationFailures: new Map(),
      live: null,
      historyFilterCatalog: {
        champions: [{ id: 145, nameZh: '卡莎' }, { id: 63, nameZh: '复仇焰魂' }, { id: 45, nameZh: '邪恶小法师' }],
      },
    };
    const nodes = { liveContent: d.getElementById('live-content') };
    let currentSource = '';

    const deps = {
      window: w,
      document: d,
      state,
      nodes,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 9001 }),
      liveRecommendationsFor: () => ({ hero: { id: 145 }, build: { ok: true } }),
      liveAugmentRecommendationSource: () => currentSource,
      recommendationCapabilities: () => ({ hasRunes: false, hasAugments: currentSource === 'hextech' || currentSource === 'arena', hasItemDepths: false }),
      recommendationTabSpecs: () => [['build', '海克斯与出装'], ['insight', '详情']],
      recommendationActiveTab: () => 'build',
      recommendationPanelBusy: () => false,
      liveRecommendationFlightActive: () => false,
      selectedRuneRecommendation: () => null,
      renderLiveInsights: () => '<div class="live-teams"></div>',
      renderLaneMatchupCard: () => '',
      renderRecommendationDataNotices: () => '',
      renderLiveAugmentRecommendations: () => '<section class="live-augment-recommendations is-hextech"><header><h3>海克斯推荐</h3></header></section>',
      renderBuildRecommendation: () => '<section class="build-recommendation is-mayhem-build"></section>',
      renderChampionRecommendationHeader: () => '<header class="champion-recommendation-header"></header>',
      recommendationEmptyPanel: (t) => `<strong>${t}</strong>`,
      ensureLiveRecommendationForRender: () => {},
      recordLiveRecommendationRender: () => {},
      recordLiveRenderRebuild: () => {},
      bindLiveContent: () => {},
      bindLivePanelScope: () => {},
      prepareImages: () => {},
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      patchLiveRosterPanel: () => false,
    };

    const fns = compile(
      gameplaySource,
      ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels', 'applyRenderedMetricStyles'],
      deps,
    );

    const inProgressData = sampleChampSelectLiveData({ phase: 'InProgress' });

    // 1. 非海斗：绝不加载 mayhem-live 与 mayhem-champ-select
    currentSource = 'arena';
    fns.renderRecommendationArea(sampleChampSelectLiveData({ gameMode: 'CHERRY', mapId: 30, queueId: 1700 }));
    await flushMicrotasks();
    assert.equal(scripts().length, 0);
    assert.equal(styles().length, 0);

    // 2. 海斗但非选人阶段（InProgress）：只加载 mayhem-live，绝不加载 mayhem-champ-select
    currentSource = 'hextech';
    state.live = inProgressData;
    const initialMarkup = fns.renderRecommendationArea(inProgressData);
    nodes.liveContent.innerHTML = `<div data-live-body>${initialMarkup}</div>`;
    fns.stampLiveRows(nodes.liveContent);
    await flushMicrotasks();

    const liveCss = styles().find((n) => n.dataset.sectionStyle === 'mayhem-live');
    assert.ok(liveCss);
    liveCss.onload();
    await flushMicrotasks();
    const liveJs = scripts().find((n) => n.dataset.sectionModule === 'mayhem-live');
    assert.ok(liveJs);

    const patchResults = [];
    w.mayhemAssistEnabled = () => true;
    w.fetch = async (url) => {
      if (String(url).startsWith('/api/mayhem/champ-select-insight')) {
        return createJsonResponse(sampleInsightPayload(), 200);
      }
      return createJsonResponse(sampleStylesPayload(), 200);
    };
    w.deepLegendsGameAutoConfig = {
      state,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      iconFigure: (kind, id, label, size = '') => `<span class="game-icon is-${size}" data-icon="${kind}:${id}">${label}</span>`,
      renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
      renderLive: () => {
        const nextMarkup = fns.renderRecommendationArea(state.live);
        patchResults.push(fns.updateLivePanels(nextMarkup));
      },
    };

    w.eval(mayhemLiveSource);
    liveJs.onload();
    await flushMicrotasks();
    assert.equal(styles().filter((n) => n.dataset.sectionStyle === 'mayhem-champ-select').length, 0, '非选人阶段不得加载选人样式');
    assert.equal(scripts().filter((n) => n.dataset.sectionModule === 'mayhem-champ-select').length, 0, '非选人阶段不得加载选人脚本');
    assert.equal(d.querySelector('[data-mayhem-champ-select]'), null);

    // 3. 切入海斗选人阶段：由 mayhem-live.js 按需先加载 CSS 后加载 JS
    state.live = sampleChampSelectLiveData({ phase: 'ChampSelect' });
    w.deepLegendsGameAutoConfig.renderLive();
    await flushMicrotasks();

    const csCss = styles().find((n) => n.dataset.sectionStyle === 'mayhem-champ-select');
    assert.ok(csCss, '海斗选人阶段应按需加载 mayhem-champ-select.css');
    assert.equal(csCss.getAttribute('href'), '/mayhem-champ-select.css');
    assert.equal(scripts().filter((n) => n.dataset.sectionModule === 'mayhem-champ-select').length, 0, 'CSS 就绪前不插入 JS');

    csCss.onload();
    await flushMicrotasks();
    const csJs = scripts().find((n) => n.dataset.sectionModule === 'mayhem-champ-select');
    assert.ok(csJs, 'CSS 就绪后应按需加载 mayhem-champ-select.js');
    assert.equal(csJs.getAttribute('src'), '/mayhem-champ-select.js');

    w.eval(mayhemChampSelectSource);
    csJs.onload();
    await flushMicrotasks();

    assert.equal(typeof w.deepLegendsMayhemLive.mountChampSelect, 'function');
    assert.ok(patchResults.length >= 1 && patchResults.every(Boolean), '选人数据到达后应走 updateLivePanels 增量更新');

    const csSection = d.querySelector('[data-mayhem-champ-select]');
    assert.ok(csSection, '选人阶段应渲染选人兜底区块');
    const meter = csSection.querySelector('.mayhem-cs-meter-fill');
    assert.equal(meter.style.width, '76.4%', 'gameplay.js applyRenderedMetricStyles 应自动应用进度条宽度');

    // 验证 DOM 顺序保持 .live-augment-recommendations + .build-recommendation 紧邻
    const classes = [...d.querySelector('#recommendation-panel-build').children].map((el) => el.className);
    const csIdx = classes.findIndex((c) => c.includes('mayhem-cs-section'));
    const styleIdx = classes.findIndex((c) => c.includes('mayhem-styles-section'));
    const augIdx = classes.findIndex((c) => c.includes('live-augment-recommendations') && !c.includes('mayhem-styles-section'));
    const buildIdx = classes.findIndex((c) => c.includes('build-recommendation'));
    assert.ok(csIdx > 0 && styleIdx > csIdx && augIdx > styleIdx && buildIdx === augIdx + 1, `顺序异常: ${classes.join(' | ')}`);

    // 4. 离开选人阶段进入 InProgress：选人兜底区块立即消失，流派区保留
    state.live = inProgressData;
    w.deepLegendsGameAutoConfig.renderLive();
    await flushMicrotasks();
    assert.equal(d.querySelector('[data-mayhem-champ-select]'), null, '离开选人阶段后选人兜底应消失');
    assert.ok(d.querySelector('[data-mayhem-styles]'), '海克斯流派区在局内应保留');
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T6：XSS 转义与资源登记、样式边界检查', async () => {
  const liveData = sampleChampSelectLiveData({
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 145, championName: '<img src=x onerror=1>卡莎', displayName: '<b>自己</b>' },
      { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '<script>alert(1)</script>火男', displayName: '<svg onload=1>' },
    ],
    benchChampionIds: [45],
  });
  const h = createHarness({
    liveData,
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        return createJsonResponse(sampleInsightPayload({ teamLabel: '<b>很强</b>' }), 200);
      }
      return createJsonResponse(sampleStylesPayload(), 200);
    },
  });
  try {
    h.render();
    await flushMicrotasks();
    const section = h.d.querySelector('[data-mayhem-champ-select]');
    assert.ok(section);
    assert.equal(section.querySelector('script'), null, '不得解析出 script 节点');
    assert.equal(section.querySelector('svg'), null, '不得解析出 svg 注入节点');
    assert.equal(section.querySelector('.mayhem-cs-current-name img'), null, '英雄名不得解析为 DOM');
    assert.match(section.querySelector('.mayhem-cs-current-name').textContent, /<img src=x onerror=1>卡莎/);
    assert.doesNotMatch(h.lastRawHTML, /\sstyle=/i, '禁止内联 style');
  } finally {
    h.close();
  }

  // 资源与边界检查
  assert.doesNotMatch(indexHTML, /mayhem-champ-select\.(?:js|css)/, 'index.html 不得静态引入选人兜底资源');
  assert.doesNotMatch(sectionLoaderSource, /mayhem-champ-select/, '不改动 section-loader.js');
  assert.match(embeddedAssetsGo, /web\/mayhem-champ-select\.js/, 'embedded_assets.go 必须登记 web/mayhem-champ-select.js');
  assert.match(mayhemChampSelectCSS, /@container\s+mayhem-cs\s*\(max-width:/);
  assert.match(mayhemChampSelectCSS, /@media\s*\(max-width:/);
  assert.doesNotMatch(mayhemChampSelectCSS.replace(/\/\*[\s\S]*?\*\//g, ''), /#[0-9a-fA-F]{3,6}\b/, '样式应全部复用 CSS 变量，不写硬编码 hex');
});

test('R325 T6：支持独立容器挂载 mountChampSelect(container, data, target) 且非海斗队列直接短路不发请求', async () => {
  const h = createHarness({
    withMayhemLive: false,
    liveData: sampleChampSelectLiveData({ gameMode: 'CLASSIC', mapId: 11, queueId: 420 }),
  });
  try {
    // 非海斗与海斗经典模式版均直接短路，不发请求
    for (const nonMayhem of [
      sampleChampSelectLiveData({ gameMode: 'CLASSIC', mapId: 11, queueId: 420 }),
      sampleChampSelectLiveData({ gameMode: 'ARAM', mapId: 12, queueId: 450 }),
      sampleChampSelectLiveData({ gameMode: 'CHERRY', mapId: 30, queueId: 1700 }),
      sampleChampSelectLiveData({ modeGroup: 'hextech-classic', gameMode: 'ARAM_MAYHEM_CLASSIC', queueId: 0 }),
      sampleChampSelectLiveData({ phase: 'InProgress' }),
    ]) {
      h.hostState.live = nonMayhem;
      const out = h.w.deepLegendsMayhemChampSelect.mountChampSelect(h.mountEl, nonMayhem, h.target);
      assert.equal(out, '');
    }
    await flushMicrotasks();
    assert.equal(h.fetchCalls.length, 0, '非海斗或非选人阶段不得发起任何请求');

    // 海斗选人阶段：独立容器挂载并自动通过 CSSOM 设置进度条宽度
    const mayhemLiveData = sampleChampSelectLiveData();
    h.hostState.live = mayhemLiveData;
    h.w.deepLegendsMayhemChampSelect.mountChampSelect(h.mountEl, mayhemLiveData, h.target);
    await flushMicrotasks();
    assert.ok(h.mountEl.querySelector('[data-mayhem-champ-select]'));
    assert.equal(h.mountEl.querySelector('.mayhem-cs-meter-fill').style.width, '76.4%');
    assert.equal(h.mountEl.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2);

    // 开关关闭后容器即时清空
    h.setSwitches({ enabled: false });
    assert.equal(h.mountEl.querySelector('[data-mayhem-champ-select]'), null);
  } finally {
    h.close();
  }
});

test('R325 T56r1 #1：设置页关闭总开关/选人开关后清缓存，重开切回对局页经真实 updateLivePanels 同时恢复选人区与流派区', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
    w.cancelAnimationFrame = (id) => clearTimeout(id);
    w.eval(runtimeSource);

    const switches = { enabled: true, champSelectRoster: true, champSelectPanel: true, liveStyles: true, autoWriteItemSets: false };
    w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
    w.fetch = async (url) => {
      if (String(url).startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(sampleInsightPayload(), 200);
      if (String(url).startsWith('/api/mayhem/styles')) return createJsonResponse(sampleStylesPayload(), 200);
      throw new Error(`unexpected ${url}`);
    };

    const state = {
      section: 'live',
      recommendationTab: 'build',
      recommendationTabTouched: true,
      liveRecommendations: new Map(),
      liveRecommendationFailures: new Map(),
      live: sampleChampSelectLiveData(),
      historyFilterCatalog: {
        champions: [238, 89, 145, 63, 875, 103, 86, 99, 45].map((id) => ({ id, nameZh: `英雄名${id}` })),
      },
    };
    const nodes = { liveContent: d.getElementById('live-content') };
    const deps = {
      window: w,
      document: d,
      state,
      nodes,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 9001 }),
      liveRecommendationsFor: () => ({ hero: { id: 145 }, build: { ok: true } }),
      liveAugmentRecommendationSource: () => 'hextech',
      recommendationCapabilities: () => ({ hasRunes: false, hasAugments: true, hasItemDepths: false }),
      recommendationTabSpecs: () => [['build', '海克斯与出装'], ['insight', '详情']],
      recommendationActiveTab: () => 'build',
      recommendationPanelBusy: () => false,
      liveRecommendationFlightActive: () => false,
      selectedRuneRecommendation: () => null,
      renderLiveInsights: () => '<div class="live-teams"></div>',
      renderLaneMatchupCard: () => '',
      renderRecommendationDataNotices: () => '',
      renderLiveAugmentRecommendations: () => '<section class="live-augment-recommendations is-hextech"></section>',
      renderBuildRecommendation: () => '<section class="build-recommendation is-mayhem-build"></section>',
      renderChampionRecommendationHeader: () => '<header class="champion-recommendation-header"></header>',
      recommendationEmptyPanel: (t) => `<strong>${t}</strong>`,
      ensureLiveRecommendationForRender: () => {},
      recordLiveRecommendationRender: () => {},
      recordLiveRenderRebuild: () => {},
      bindLiveContent: () => {},
      bindLivePanelScope: () => {},
      prepareImages: () => {},
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      patchLiveRosterPanel: () => false,
    };

    const fns = compile(
      gameplaySource,
      ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels', 'applyRenderedMetricStyles'],
      deps,
    );

    const renderLive = () => {
      if (state.section !== 'live') return;
      const markup = fns.renderRecommendationArea(state.live);
      if (nodes.liveContent._recommendationMarkup === markup && nodes.liveContent.querySelector('[data-live-body]')) {
        return;
      }
      if (fns.updateLivePanels(markup)) {
        nodes.liveContent._recommendationMarkup = markup;
        return;
      }
      nodes.liveContent._recommendationMarkup = markup;
      nodes.liveContent.innerHTML = `<div data-live-body>${markup}</div>`;
      fns.stampLiveRows(nodes.liveContent);
      fns.applyRenderedMetricStyles(nodes.liveContent);
    };

    w.deepLegendsGameAutoConfig = {
      state,
      nodes,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      iconFigure: (kind, id, label, size = '') => `<span class="game-icon is-${size}" data-icon="${kind}:${id}">${label}</span>`,
      renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
      renderLive,
    };
    w.deepLegendsSections = { register: () => {}, loadStyle: async () => {}, load: async () => {} };

    w.eval(mayhemLiveSource);
    w.eval(mayhemChampSelectSource);
    renderLive();
    await flushMicrotasks();

    const buildPanel = d.querySelector('#recommendation-panel-build');
    assert.ok(d.querySelector('[data-mayhem-champ-select]'));
    assert.ok(d.querySelector('[data-mayhem-styles]'));

    // 切设置页关闭总开关：兜底移除 DOM 并清除 _livePanelMarkup 与 _recommendationMarkup
    state.section = 'settings';
    switches.enabled = false;
    w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed'));
    assert.equal(d.querySelector('[data-mayhem-champ-select]'), null);
    assert.equal(d.querySelector('[data-mayhem-styles]'), null);
    assert.equal(buildPanel._livePanelMarkup, undefined);
    assert.equal(nodes.liveContent._recommendationMarkup, undefined);

    // 重新开启总开关并切回对局页：经真实 updateLivePanels 全部恢复
    switches.enabled = true;
    w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed'));
    state.section = 'live';
    renderLive();
    await flushMicrotasks();
    assert.ok(d.querySelector('[data-mayhem-champ-select]'), '选人兜底区必须恢复显示');
    assert.ok(d.querySelector('[data-mayhem-styles]'), '海克斯流派区必须恢复显示');
    assert.equal(d.querySelector('.mayhem-cs-meter-fill').style.width, '76.4%');
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T56r1 #2：isHextechChampSelect 完整判定分支（2300/2400/3270、KIWI/ARAM_MAYHEM、经典模式版排除、全空为 false）', () => {
  const h = createHarness({ withMayhemLive: false });
  try {
    const check = h.w.deepLegendsMayhemChampSelect.isHextechChampSelect;

    // 1. 白名单队列 2300 / 2400 / 3270（即使 gameMode 为空、mapId 为 0 也应识别）
    for (const queueId of [2300, 2400, 3270]) {
      assert.equal(check({ phase: 'ChampSelect', queueId, gameMode: '', mapId: 0 }), true, `队列 ${queueId} 应识别为海斗`);
    }

    // 2. KIWI / ARAM_MAYHEM（mapId 0 或 12 为 true，非 12 为 false）
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, gameMode: 'KIWI', mapId: 12 }), true);
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, gameMode: 'KIWI', mapId: 0 }), true);
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, gameMode: 'ARAM_MAYHEM', mapId: 12 }), true);
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, gameMode: 'KIWI', mapId: 11 }), false, 'KIWI 非 map 12 必须排除');

    // 3. modeGroup 识别
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, modeGroup: 'hextech-aram' }), true);
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, modeGroup: 'hextech-qualifier' }), true);
    assert.equal(check({ phase: 'ChampSelect', queueId: 2400, modeGroup: 'hextech-classic' }), false);

    // 4. queueLabel 经典模式版与 ARAM_MAYHEM_CLASSIC 必须排除（即便 queueId 为 2400）
    assert.equal(check({ phase: 'ChampSelect', queueId: 2400, gameMode: 'ARAM_MAYHEM_CLASSIC', mapId: 12 }), false);
    assert.equal(check({ phase: 'ChampSelect', queueId: 2400, queueLabel: '海克斯大乱斗（经典模式版）', mapId: 12 }), false);
    assert.equal(check({ phase: 'ChampSelect', queueId: 2400, queueLabel: 'ARAM Mayhem Classic', mapId: 12 }), false);

    // 5. 全空字段无任何海斗信号必须返回 false
    assert.equal(check({ phase: 'ChampSelect', queueId: 0, gameMode: '', mapId: 0 }), false, '无海斗信号默认返回 false');

    // 6. 非海斗队列与非选人阶段返回 false
    assert.equal(check({ phase: 'ChampSelect', queueId: 420, gameMode: 'CLASSIC', mapId: 11 }), false);
    assert.equal(check({ phase: 'ChampSelect', queueId: 450, gameMode: 'ARAM', mapId: 12 }), false);
    assert.equal(check({ phase: 'ChampSelect', queueId: 1700, gameMode: 'CHERRY', mapId: 30 }), false);
    assert.equal(check({ phase: 'ChampSelect', queueId: 2400, gameMode: 'ARAM', mapId: 12 }), false);
    assert.equal(check({ phase: 'InProgress', queueId: 2300, gameMode: 'KIWI', mapId: 12 }), false);
  } finally {
    h.close();
  }
});

test('R325 T56r1 #3：benchIds 为空且 subsetChampionIds 非空时排除 selfId 并截断 ≤10，渲染可选英雄卡并传入 C2 bench', async () => {
  // 12 个候选含 selfId(145) 和重复项 103 -> 排除 145 去重后应保留前 10 个
  const subsetList = [145, 103, 103, 86, 99, 45, 1, 2, 3, 4, 5, 6, 7];
  const liveData = sampleChampSelectLiveData({
    benchEnabled: false,
    benchChampionIds: [],
    subsetChampionIds: subsetList,
  });
  const h = createHarness({
    liveData,
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        return createJsonResponse(sampleInsightPayload(), 200);
      }
      if (url.startsWith('/api/mayhem/styles')) {
        return createJsonResponse(sampleStylesPayload(), 200);
      }
      if (url === '/api/champions/catalog') {
        return createJsonResponse({
          champions: [1, 2, 3, 4, 5, 6, 7].map((id) => ({ id, nameZh: `测试英雄${id}` })),
        }, 200);
      }
      throw new Error(`unexpected ${url}`);
    },
  });
  try {
    h.render();
    await flushMicrotasks();

    const insightCalls = h.fetchCalls.filter((c) => c.url.startsWith('/api/mayhem/champ-select-insight'));
    assert.equal(insightCalls.length, 1);
    const benchParam = new URL(insightCalls[0].url, 'http://fixture').searchParams.get('bench');
    assert.equal(benchParam, '103,86,99,45,1,2,3,4,5,6', 'subset 应排除 selfId、去重并截断至 10 个传入 C2 bench');

    const benchGroup = h.d.querySelector('[data-mayhem-cs-bench]');
    assert.ok(benchGroup);
    assert.equal(benchGroup.dataset.mayhemCsCandidateSource, 'subset');
    assert.equal(benchGroup.querySelector('h4').textContent, '可选英雄卡');
    assert.equal(benchGroup.querySelectorAll('[data-mayhem-cs-bench-item]').length, 10);
    assert.equal(benchGroup.querySelector('[data-mayhem-cs-bench-item="145"]'), null, '不得包含 selfId');
    assert.equal(h.d.querySelector('[data-mayhem-cs-swap] h4').textContent, '可选英雄更强');

    // 当 benchChampionIds 非空时应优先使用 benchChampionIds 而非 subsetChampionIds
    const mixedCtx = h.w.deepLegendsMayhemChampSelect.extractContext(
      sampleChampSelectLiveData({ benchChampionIds: [99, 45], subsetChampionIds: [1, 2, 3] }),
      h.target,
    );
    assert.equal(mixedCtx.candidateSource, 'bench');
    assert.deepEqual([...mixedCtx.candidateIds], [99, 45]);
  } finally {
    h.close();
  }
});

test('R325 T56r1 #5：champselect-lite 后 loadLive 在 gameplay.js:6162 抬版本号、6169 用旧 state.live 重绘并 abort 时备选席不回退', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><main id="mount"></main></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
    w.cancelAnimationFrame = (id) => clearTimeout(id);
    w.eval(runtimeSource);
    w.mayhemAssistEnabled = () => true;

    const initialLive = sampleChampSelectLiveData({
      benchChampionIds: [103, 86],
      capabilities: { hasAugments: true },
    });
    const state = {
      destroyed: false,
      section: 'live',
      beacon: { phase: 'ChampSelect' },
      live: initialLive,
      champSelectLite: null,
      liveLiteRequestVersion: 0,
      liveExpectedGameId: 9001,
      liveLoading: false,
      liveError: '',
      liveRequestToken: 0,
      controllers: new Map(),
      clientRuneCache: new Map(),
      clientRuneFailures: new Map(),
      historyFilterCatalog: {
        champions: [238, 89, 145, 63, 875, 103, 86, 99, 45].map((id) => ({ id, nameZh: `英雄${id}` })),
      },
    };

    const mountEl = d.getElementById('mount');
    const insightBenchHistory = [];
    w.fetch = async (url) => {
      if (String(url).startsWith('/api/mayhem/champ-select-insight')) {
        insightBenchHistory.push(new URL(String(url), 'http://fixture').searchParams.get('bench'));
        return createJsonResponse(sampleInsightPayload(), 200);
      }
      if (String(url).startsWith('/api/mayhem/styles')) {
        return createJsonResponse(sampleStylesPayload(), 200);
      }
      throw new Error(`unexpected ${url}`);
    };

    const renderHistory = [];
    const renderLive = (source) => {
      const target = { championId: 145, gameId: 9001 };
      const html = w.deepLegendsMayhemChampSelect.render(state.live, target);
      mountEl.innerHTML = html;
      const renderedBench = [...mountEl.querySelectorAll('[data-mayhem-cs-bench-item]')].map((el) => Number(el.dataset.mayhemCsBenchItem));
      renderHistory.push({ source, renderedBench, liveLoading: state.liveLoading, reqVer: state.liveLiteRequestVersion });
    };

    let nextApiMode = 'abort';
    let resolveLoadLive;
    const deps = {
      window: w,
      document: d,
      state,
      performance: w.performance,
      connected: () => true,
      normalizeLiveGameId: (v) => Number(v) || 0,
      livePositionDisplay: (v) => String(v || ''),
      championDisplayName: (id) => `英雄${id}`,
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 9001 }),
      resetRecommendationTabsOnChampionChange: () => {},
      renderLive,
      noteChampSelectLatency: () => {},
      ensureFastClientRecommendation: () => Promise.resolve(),
      ensureLiveRecommendations: () => Promise.resolve(),
      ensureProRunes: () => Promise.resolve(),
      ensureSpecialistRunes: () => Promise.resolve(),
      ensureLaneMatchupCandidates: () => Promise.resolve(),
      recordLiveRefresh: () => {},
      invalidateLiveForNewGame: () => false,
      liveRenderTriggerLabel: (s) => s || 'direct',
      updateLiveLoadingVisibility: () => {},
      api: () => {
        if (nextApiMode === 'abort') {
          const err = new Error('请求已取消');
          err.name = 'RequestCancelled';
          return Promise.reject(err);
        }
        return new Promise((resolve) => { resolveLoadLive = resolve; });
      },
      recordLiveObservation: () => {},
      liveSnapshotBehindPhase: () => false,
      liveGamePhase: (p) => p === 'ChampSelect' || p === 'InProgress',
      shouldResetLiveGameScopedState: () => false,
      resetLiveGameScopedState: () => {},
      resetLivePositionOverrides: () => {},
      retainArenaBravery: () => {},
      updateBeacon: () => {},
      renderCapabilitySettings: () => {},
      liveRecommendationsFor: () => null,
      ensurePerks: () => {},
      ensureItems: () => {},
      ensureSummonerSpells: () => {},
      syncLiveRetryBudget: () => {},
      scheduleLiveRefresh: () => {},
      queueLiveEventRefresh: () => {},
    };

    const fns = compile(gameplaySource, ['mergeChampSelectFields', 'applyChampSelectLite', 'loadLive'], deps);

    w.deepLegendsGameAutoConfig = {
      state,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      renderLive,
    };
    w.deepLegendsSections = { register: () => {}, loadStyle: async () => {}, load: async () => {} };
    w.eval(mayhemChampSelectSource);

    // 1. 初始快照渲染：备选席 [103, 86]
    renderLive('initial');
    await flushMicrotasks();
    assert.deepEqual(renderHistory.at(-1).renderedBench, [103, 86]);

    // 2. 收到 champselect-lite (version=5, bench=[103, 99, 45])：走真实 applyChampSelectLite
    const lite5 = {
      type: 'champselect-lite',
      version: 5,
      gameId: 9001,
      benchEnabled: true,
      benchChampionIds: [103, 99, 45],
      subsetChampionIds: [],
      cells: [{ cellId: 2, championId: 145, championName: '卡莎', locked: true }],
    };
    assert.equal(fns.applyChampSelectLite(lite5), true);
    w.dispatchEvent(new w.CustomEvent('deep-legends:champselect-lite', { detail: lite5 }));
    await flushMicrotasks();
    assert.deepEqual(renderHistory.at(-1).renderedBench, [103, 99, 45], 'SSE 到达后应切到新备选席');

    // 3. 紧接着触发真实 loadLive()：gameplay.js:6162 抬 liveLiteRequestVersion=5、6169 用旧 state.live 重绘、随后请求被 abort
    renderHistory.length = 0;
    nextApiMode = 'abort';
    await fns.loadLive(false, 'event');
    await flushMicrotasks();
    assert.equal(state.liveLiteRequestVersion, 5);
    assert.ok(renderHistory.length >= 2, '应包含 6169 加载中重绘与 6230 失败后重绘');
    for (const frame of renderHistory) {
      assert.deepEqual(frame.renderedBench, [103, 99, 45], `loadLive 6169/abort 期间不得回退旧备选席: ${JSON.stringify(frame)}`);
    }
    assert.equal(insightBenchHistory.filter((b) => b === '103,86').length, 1, '绝不能回退重发旧备选席请求');

    // 4. 下一次 loadLive() 真正成功返回全新快照对象（bench=[45, 99]）：应切到新快照数据
    nextApiMode = 'resolve';
    const pendingLoad = fns.loadLive(false, 'event');
    resolveLoadLive(JSON.parse(JSON.stringify(sampleChampSelectLiveData({ benchChampionIds: [45, 99] }))));
    await pendingLoad;
    await flushMicrotasks();
    assert.deepEqual(renderHistory.at(-1).renderedBench, [45, 99], 'loadLive 真正返回新快照后应采纳新备选席');
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T56r1 #6（R327-P3 口径）：liveStyles 在途期间被关闭后不显示流派，重开时直接复用缓存刷新', async () => {
  let resolveStyles;
  const h = createHarness({
    liveStyles: true,
    champSelectPanel: true,
    champSelectRoster: true,
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        return createJsonResponse(sampleInsightPayload(), 200);
      }
      if (url.startsWith('/api/mayhem/styles')) {
        return new Promise((resolve) => { resolveStyles = resolve; });
      }
      throw new Error(`unexpected ${url}`);
    },
  });
  try {
    // 1. 先由 T5 (liveStyles=true) 发起 ensureStyles(145, false) 且请求挂起在途
    void h.w.deepLegendsMayhemLive.ensureStyles(145, false);
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 1);

    // 2. 请求仍在途时用户关闭 liveStyles，保持 champSelectPanel 开启
    h.setSwitches({ liveStyles: false });
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 1);
    assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null);

    // 3. 在途请求返回：因为 liveStyles 已关闭，右侧卡与独立流派区均不得展示海克斯流派
    resolveStyles(createJsonResponse(sampleStylesPayload(), 200));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null, 'liveStyles 关闭时在途请求返回也不得在选人洞察展示流派');
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, 'liveStyles 关闭时独立流派区仍隐藏');

    // 4. 重新打开 liveStyles：直接复用已缓存结果实时刷新右侧卡与独立流派区，不重发第二次请求
    h.setSwitches({ liveStyles: true });
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 1, '重开应复用缓存，不得重复发请求');
    assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '重开后右侧卡立即展示两套流派');
    assert.ok(h.d.querySelector('[data-mayhem-styles]'), '重开后独立流派区立即展示');
  } finally {
    h.close();
  }
});

test('R325 T56r1 #7：gameplay.js noChampion 分支在海斗选人 self=0 时挂接 T6 入口，非海斗/非选人及开关关闭行为不变', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
    w.cancelAnimationFrame = (id) => clearTimeout(id);
    w.eval(runtimeSource);
    w.eval(sectionLoaderSource);

    const scripts = () => [...d.querySelectorAll('script[data-section-module]')];
    const styles = () => [...d.querySelectorAll('link[data-section-style]')];
    let currentSource = '';
    const state = {
      section: 'live',
      recommendationTab: 'build',
      recommendationTabTouched: true,
      liveRecommendations: new Map(),
      liveRecommendationFailures: new Map(),
      live: null,
      historyFilterCatalog: {
        champions: [{ id: 63, nameZh: '复仇焰魂' }, { id: 103, nameZh: '九尾妖狐' }, { id: 45, nameZh: '邪恶小法师' }],
      },
    };
    const nodes = { liveContent: d.getElementById('live-content') };
    const deps = {
      window: w,
      document: d,
      state,
      nodes,
      escapeHTML: w.deepLegendsRuntime.escapeHTML,
      // 关键：self=0 时 liveRecommendationTarget 返回 null，命中 gameplay.js:7818 noChampion 分支
      liveRecommendationTarget: () => null,
      liveRecommendationsFor: () => null,
      liveAugmentRecommendationSource: () => currentSource,
      recommendationCapabilities: () => ({ hasRunes: currentSource === '', hasAugments: currentSource === 'hextech' || currentSource === 'arena', hasItemDepths: false }),
      recommendationTabSpecs: (caps) => (caps.hasAugments ? [['build', '海克斯与出装'], ['insight', '详情']] : [['runes', '符文'], ['insight', '详情'], ['build', '出装与技能']]),
      recommendationActiveTab: (keys, caps) => (caps.hasAugments ? 'build' : keys[0]),
      recommendationPanelBusy: () => false,
      liveRecommendationFlightActive: () => false,
      selectedRuneRecommendation: () => null,
      renderLiveInsights: () => '<div class="live-teams"></div>',
      renderLaneMatchupCard: () => '',
      renderRecommendationDataNotices: () => '',
      renderLiveAugmentRecommendations: () => '',
      renderBuildRecommendation: () => '',
      renderChampionRecommendationHeader: () => '',
      recommendationEmptyPanel: (t, c) => `<div class="empty-state"><strong>${t}</strong><p>${c}</p></div>`,
      ensureLiveRecommendationForRender: () => {},
      recordLiveRecommendationRender: () => {},
      recordLiveRenderRebuild: () => {},
      bindLiveContent: () => {},
      bindLivePanelScope: () => {},
      prepareImages: () => {},
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      patchLiveRosterPanel: () => false,
    };

    const fns = compile(
      gameplaySource,
      ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels', 'applyRenderedMetricStyles'],
      deps,
    );

    const selfZeroLive = sampleChampSelectLiveData({
      currentChampionId: 0,
      benchChampionIds: [103, 45],
      players: [
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 0, championName: '' },
        { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂' },
      ],
    });

    // 1. 非海斗与海斗非选人阶段：noChampion 不触发 mayhem-live 懒加载
    currentSource = '';
    const classicHtml = fns.renderRecommendationArea({ ...selfZeroLive, queueId: 420, gameMode: 'CLASSIC', mapId: 11 });
    assert.match(classicHtml, /请先选定英雄/);
    currentSource = 'hextech';
    fns.renderRecommendationArea({ ...selfZeroLive, phase: 'InProgress' });
    await flushMicrotasks();
    assert.equal(scripts().length, 0, '非海斗或非选人阶段不得加载 mayhem-live');

    // 2. 海斗选人 self=0 且选人开关关闭：加载 mayhem-live 后绝不加载 mayhem-champ-select、不发 C2 请求、仅留空态
    const switches = { enabled: true, champSelectRoster: false, champSelectPanel: false, liveStyles: true };
    const fetchCalls = [];
    w.mayhemAssistEnabled = (k) => Boolean(switches.enabled && switches[k]);
    w.fetch = async (url) => {
      fetchCalls.push(String(url));
      return createJsonResponse(sampleInsightPayload({ withDuo: false, withSwaps: false }), 200);
    };
    state.live = selfZeroLive;
    const renderLive = () => {
      const nextMarkup = fns.renderRecommendationArea(state.live);
      if (!fns.updateLivePanels(nextMarkup)) {
        nodes.liveContent.innerHTML = `<div data-live-body>${nextMarkup}</div>`;
        fns.stampLiveRows(nodes.liveContent);
        fns.applyRenderedMetricStyles(nodes.liveContent);
      }
    };
    w.deepLegendsGameAutoConfig = { state, nodes, escapeHTML: w.deepLegendsRuntime.escapeHTML, renderLive };

    renderLive();
    await flushMicrotasks();
    const liveCss = styles().find((n) => n.dataset.sectionStyle === 'mayhem-live');
    assert.ok(liveCss);
    liveCss.onload();
    await flushMicrotasks();
    const liveJs = scripts().find((n) => n.dataset.sectionModule === 'mayhem-live');
    assert.ok(liveJs);
    w.eval(mayhemLiveSource);
    liveJs.onload();
    await flushMicrotasks();

    assert.equal(styles().filter((n) => n.dataset.sectionStyle === 'mayhem-champ-select').length, 0, '选人开关关闭时不得加载 T6 样式');
    assert.equal(d.querySelector('[data-mayhem-champ-select]'), null);
    assert.equal(fetchCalls.length, 0, '选人开关关闭时不得发起 C2 或 styles 请求');

    // 3. 打开选人开关：海斗选人 self=0 立即加载并渲染 T6 面板（同时保留请先选定英雄提示）
    switches.champSelectRoster = true;
    switches.champSelectPanel = true;
    w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed'));
    await flushMicrotasks();

    const csCss = styles().find((n) => n.dataset.sectionStyle === 'mayhem-champ-select');
    assert.ok(csCss, '开启开关后 self=0 应加载 mayhem-champ-select.css');
    csCss.onload();
    await flushMicrotasks();
    const csJs = scripts().find((n) => n.dataset.sectionModule === 'mayhem-champ-select');
    assert.ok(csJs);
    w.eval(mayhemChampSelectSource);
    csJs.onload();
    await flushMicrotasks();

    assert.ok(d.querySelector('[data-mayhem-champ-select]'), 'self=0 时对局页必须渲染 T6 选人面板');
    assert.match(d.querySelector('[data-mayhem-cs-current]').textContent, /尚未选定英雄/);
    assert.match(d.querySelector('#recommendation-panel-build').textContent, /请先选定英雄/);
    assert.equal(fetchCalls.filter((u) => u.includes('champ-select-insight') && u.includes('self=0')).length, 1);
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T56r1 #8：右侧卡同步显示 T5 手动写入状态（写入中/已写入/失败），换英雄不串状态', async () => {
  let resolveApply;
  let applyStatus = 200;
  const h = createHarness({
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(sampleInsightPayload(), 200);
      if (url.startsWith('/api/mayhem/styles')) return createJsonResponse(sampleStylesPayload(), 200);
      if (url === '/api/mayhem/item-sets/apply') {
        if (applyStatus === 'pending') return new Promise((resolve) => { resolveApply = resolve; });
        return createJsonResponse({ error: 'clientUnavailable' }, 409);
      }
      throw new Error(`unexpected ${url}`);
    },
  });
  try {
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-apply-status]'), null, '未点击写入前右侧卡不显示手动写入状态');

    // 点击 T5 写入按钮：右侧卡同步显示写入中
    applyStatus = 'pending';
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    assert.equal(h.d.querySelector('[data-mayhem-cs-apply-status]').dataset.mayhemCsApplyStatus, 'writing');
    assert.match(h.d.querySelector('[data-mayhem-cs-apply-status]').textContent, /正在写入商店方案/);

    // 写入完成：右侧卡同步显示已写入标题
    resolveApply(createJsonResponse({
      championId: 145,
      written: [{ kind: 'topWinRate', title: '小蜜蜂+牙仙子 58.8%' }],
    }, 200));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-apply-status]').dataset.mayhemCsApplyStatus, 'success');
    assert.match(h.d.querySelector('[data-mayhem-cs-apply-status]').textContent, /已写入：小蜜蜂\+牙仙子 58\.8%/);

    // 409 失败：右侧卡同步显示错误提示
    applyStatus = 409;
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-apply-status]').dataset.mayhemCsApplyStatus, 'error');
    assert.match(h.d.querySelector('[data-mayhem-cs-apply-status]').textContent, /未连接客户端/);

    // 切换英雄 45：旧英雄写入状态不串入新英雄右侧卡
    h.hostState.live.currentChampionId = 45;
    h.hostState.live.players[2].championId = 45;
    h.target.championId = 45;
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-apply-status]'), null, '换英雄后右侧卡不得串入旧英雄写入状态');
  } finally {
    h.close();
  }
});

test('R325 T56r1 #8：insight_cache 支持 TTL 过期重拉与 mayhem-data-changed 失效，fetch 区分超时与 401', async () => {
  const realNow = Date.now;
  let fakeNow = 1_700_000_000_000;
  let mode = 'ok';
  let label = '较强';
  const h = createHarness({
    fetchImpl: async (url, options = {}) => {
      if (url.startsWith('/api/mayhem/styles')) return createJsonResponse(sampleStylesPayload(), 200);
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        if (mode === '401') return createJsonResponse({ error: 'unauthorized' }, 401);
        if (mode === 'timeout') {
          return new Promise((_, reject) => {
            options.signal?.addEventListener('abort', () => {
              const err = new Error('aborted');
              err.name = 'AbortError';
              reject(err);
            });
          });
        }
        return createJsonResponse(sampleInsightPayload({ teamLabel: label }), 200);
      }
      throw new Error(`unexpected ${url}`);
    },
  });
  Date.now = () => fakeNow;
  h.w.Date.now = () => fakeNow;
  try {
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 1);
    assert.match(h.d.querySelector('[data-mayhem-cs-team-strength]').textContent, /较强/);

    // 1. TTL 过期（+11 分钟）再次 render 触发重拉
    label = '很强';
    fakeNow += 11 * 60 * 1000;
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 2, 'TTL 过期后应重拉 insight');
    assert.match(h.d.querySelector('[data-mayhem-cs-team-strength]').textContent, /很强/);

    // 2. 收到 mayhem-data-changed 立即失效并重拉，且 401 显示会话过期文案
    mode = '401';
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:mayhem-data-changed'));
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 3);
    assert.match(h.d.querySelector('[data-mayhem-cs-error]').textContent, /页面会话已过期/);
    assert.equal(h.diagnostics.some((e) => e[0] === 'mayhem_champ_select_client' && e[2]?.errorKind === 'unauthorized'), true);

    // 3. 超时分支：使用快速假定时器触发超时，区分 errorKind=timeout 与超时提示文案
    const origSetTimeout = h.w.setTimeout;
    const origClearTimeout = h.w.clearTimeout;
    h.w.setTimeout = (fn) => origSetTimeout(fn, 10);
    h.w.clearTimeout = (id) => origClearTimeout(id);
    mode = 'timeout';
    fakeNow += 20_000;
    try {
      h.render();
      await new Promise((resolve) => origSetTimeout(resolve, 40));
      await flushMicrotasks();
    } finally {
      h.w.setTimeout = origSetTimeout;
      h.w.clearTimeout = origClearTimeout;
    }
    assert.match(h.d.querySelector('[data-mayhem-cs-error]').textContent, /选人数据读取超时/);
    assert.equal(h.diagnostics.some((e) => e[0] === 'mayhem_champ_select_client' && e[2]?.errorKind === 'timeout'), true);
  } finally {
    Date.now = realNow;
    h.close();
  }
});

test('R325 T56r1 #9：C2 返回 rank>0 时在我方阵容与当前英雄卡显示排名，rank 为 0 或缺失时不显示不报错', async () => {
  const payload = sampleInsightPayload();
  payload.champions[63].rank = 1;
  payload.champions[145].rank = 18;
  payload.champions[89].rank = 0;
  // 238 与 875 保持缺失 rank
  const h = createHarness({
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(payload, 200);
      return createJsonResponse(sampleStylesPayload(), 200);
    },
  });
  try {
    h.render();
    await flushMicrotasks();

    // 队友 63 (rank=1) 与自己 145 (rank=18) 显示排名
    const brandRow = h.d.querySelector('[data-mayhem-cs-team-item="63"]');
    assert.equal(brandRow.querySelector('[data-mayhem-cs-rank]').textContent, '#1');
    const selfRow = h.d.querySelector('[data-mayhem-cs-team-item="145"]');
    assert.equal(selfRow.querySelector('[data-mayhem-cs-rank]').textContent, '#18');

    // 右侧当前英雄卡显示 排名 #18
    const currentCard = h.d.querySelector('[data-mayhem-cs-current]');
    assert.equal(currentCard.querySelector('[data-mayhem-cs-rank]').textContent, '排名 #18');

    // rank=0 (89) 与 rank 缺失 (238, 875) 均不显示 rank 标签且不报错
    assert.equal(h.d.querySelector('[data-mayhem-cs-team-item="89"] [data-mayhem-cs-rank]'), null);
    assert.equal(h.d.querySelector('[data-mayhem-cs-team-item="238"] [data-mayhem-cs-rank]'), null);
    assert.equal(h.d.querySelector('[data-mayhem-cs-team-item="875"] [data-mayhem-cs-rank]'), null);
    assert.doesNotMatch(h.d.querySelector('[data-mayhem-champ-select]').textContent, /#0|undefined|NaN/);
  } finally {
    h.close();
  }
});

test('R325 T56r1 #10：离开选人、换局（含新局 gameId===0）或 champSelectLite==null 时置空 last_lite_detail，旧局数据不串入新局', async () => {
  const h = createHarness();
  try {
    // 1. 第一局 (gameId=9001) 收到 champselect-lite，含旧备选席 [103, 99]
    h.render();
    await flushMicrotasks();
    const game1Lite = {
      type: 'champselect-lite',
      version: 12,
      gameId: 9001,
      benchEnabled: true,
      benchChampionIds: [103, 99],
      subsetChampionIds: [],
      cells: [{ cellId: 2, championId: 145, championName: '卡莎', locked: true }],
    };
    h.hostState.champSelectLite = game1Lite;
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:champselect-lite', { detail: game1Lite }));
    await flushMicrotasks();
    assert.deepEqual(
      [...h.w.deepLegendsMayhemChampSelect.extractContext(h.hostState.live, h.target).benchIds],
      [103, 99],
    );

    // 2. 换新局且新局早期 gameId===0、champSelectLite===null：旧局 [103, 99] 绝不得串入
    h.hostState.champSelectLite = null;
    const game2Early = sampleChampSelectLiveData({ gameId: 0, benchChampionIds: [45] });
    h.hostState.live = game2Early;
    const ctxAfterNull = h.w.deepLegendsMayhemChampSelect.extractContext(game2Early, { championId: 145, gameId: 0 });
    assert.deepEqual([...ctxAfterNull.benchIds], [45], 'champSelectLite==null 且新局 gameId===0 时必须清空旧 last_lite_detail');

    // 3. 独立无 hostState.champSelectLite 属性场景：离开选人（InProgress）后开新局 gameId===0 也必须清空
    delete h.hostState.champSelectLite;
    h.hostState.live = sampleChampSelectLiveData({ gameId: 9001, benchChampionIds: [86] });
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:champselect-lite', { detail: game1Lite }));
    await flushMicrotasks();
    assert.deepEqual([...h.w.deepLegendsMayhemChampSelect.extractContext(h.hostState.live, h.target).benchIds], [103, 99]);

    // 离开选人阶段
    h.hostState.live = sampleChampSelectLiveData({ phase: 'InProgress', gameId: 9001 });
    h.render();
    const game3Early = sampleChampSelectLiveData({ phase: 'ChampSelect', gameId: 0, benchChampionIds: [86] });
    h.hostState.live = game3Early;
    const ctxAfterLeave = h.w.deepLegendsMayhemChampSelect.extractContext(game3Early, { championId: 145, gameId: 0 });
    assert.deepEqual([...ctxAfterLeave.benchIds], [86], '离开选人后再进新局 gameId===0 不得串入上一局 lite');

    // 4. 直接跨局（gameId 从 9001 切到 9002，未经过 InProgress）也必须清空旧 lite
    h.hostState.live = sampleChampSelectLiveData({ gameId: 9001, benchChampionIds: [86] });
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:champselect-lite', { detail: game1Lite }));
    await flushMicrotasks();
    const game4 = sampleChampSelectLiveData({ gameId: 9002, benchChampionIds: [63] });
    h.hostState.live = game4;
    const ctxGame4 = h.w.deepLegendsMayhemChampSelect.extractContext(game4, { championId: 145, gameId: 9002 });
    assert.deepEqual([...ctxGame4.benchIds], [63], '换局 gameId 变化时不得串入上一局 lite');
  } finally {
    h.close();
  }
});

test('R325 T56r1 #11：冷启动英雄目录未加载时单飞拉一次 /api/champions/catalog 并在返回后重绘真实英雄名', async () => {
  let resolveCatalog;
  let catalogRequests = 0;
  const h = createHarness({
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(sampleInsightPayload(), 200);
      if (url.startsWith('/api/mayhem/styles')) return createJsonResponse(sampleStylesPayload(), 200);
      if (url === '/api/champions/catalog') {
        catalogRequests += 1;
        return new Promise((resolve) => { resolveCatalog = resolve; });
      }
      throw new Error(`unexpected ${url}`);
    },
  });
  // 模拟冷启动：无任何已加载目录，备选席 103/86/99/45 均未命中 players
  h.w.deepLegendsChampionSearch = null;
  h.hostState.historyFilterCatalog = null;
  h.hostState.championCatalog = null;

  try {
    h.render();
    await flushMicrotasks();

    // 4 个备选席英雄 + 更强提示同时未命中，同一时刻必须严格单飞只发 1 次请求
    assert.equal(catalogRequests, 1, '冷启动多英雄未命中必须单飞只发 1 次 /api/champions/catalog');
    assert.match(h.d.querySelector('[data-mayhem-cs-bench-item="45"]').textContent, /英雄 45/);
    assert.match(h.d.querySelector('[data-mayhem-cs-swap]').textContent, /换 英雄 45 阵容更强/);

    // 再次 render（请求仍在途）：依然不发第 2 次
    h.render();
    assert.equal(catalogRequests, 1, '目录请求在途不得重复发起');

    // 目录返回后自动重绘，备选席与更强提示全部展示真实中文名
    resolveCatalog(createJsonResponse({
      champions: [
        { id: 103, nameZh: '九尾妖狐' },
        { id: 86, nameZh: '德玛西亚之力' },
        { id: 99, nameZh: '光辉女郎' },
        { id: 45, nameZh: '邪恶小法师' },
      ],
    }, 200));
    await flushMicrotasks();

    assert.match(h.d.querySelector('[data-mayhem-cs-bench-item="103"]').textContent, /九尾妖狐/);
    assert.match(h.d.querySelector('[data-mayhem-cs-bench-item="45"]').textContent, /邪恶小法师/);
    assert.match(h.d.querySelector('[data-mayhem-cs-swap]').textContent, /换 邪恶小法师 阵容更强/);
    assert.equal(catalogRequests, 1, '目录就绪后不再重复请求');
  } finally {
    h.close();
  }
});

test('R325 T56r1 #12：独立兜底模式对流派排序去重并补齐英雄、海克斯与核心装备图标', async () => {
  // 无序且含重复 topGames 的流派响应
  const unorderedStyles = {
    championId: 145,
    patch: '16.23',
    styles: [
      sampleStylesPayload().styles[1], // topGames 在前
      { ...sampleStylesPayload().styles[1], name: '重复的最高场次' },
      sampleStylesPayload().styles[0], // topWinRate 在后
    ],
  };
  const h = createHarness({
    withMayhemLive: false,
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(sampleInsightPayload(), 200);
      if (url.startsWith('/api/mayhem/styles')) return createJsonResponse(unorderedStyles, 200);
      throw new Error(`unexpected ${url}`);
    },
  });
  // 移除宿主图标助手，强制走独立兜底图标渲染路径
  delete h.w.deepLegendsGameAutoConfig.iconFigure;
  delete h.w.deepLegendsGameAutoConfig.renderItemIcon;

  try {
    h.w.deepLegendsMayhemChampSelect.mountChampSelect(h.mountEl, h.hostState.live, h.target);
    await flushMicrotasks();

    // 1. 独立兜底流派列表必须去重并排序：topWinRate 在前、topGames 在后
    const cards = [...h.mountEl.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card')];
    assert.equal(cards.length, 2, '重复 kind 必须去重');
    assert.deepEqual(cards.map((c) => c.dataset.mayhemStyleKind), ['topWinRate', 'topGames'], '顺序必须固定 topWinRate 在前、topGames 在后');
    assert.doesNotMatch(h.mountEl.textContent, /重复的最高场次/);

    // 2. 独立兜底补齐海克斯图标与核心装备图标（沿用 /api/image?path=... 项目图标取法）
    const firstCard = cards[0];
    assert.equal(firstCard.querySelectorAll('.mayhem-style-compact-aug img[data-queued-src]').length, 3, '独立兜底应渲染海克斯图标');
    const itemImgs = [...firstCard.querySelectorAll('.mayhem-style-compact-items img[data-queued-src]')];
    assert.equal(itemImgs.length, 3, '独立兜底应渲染 3 件核心装备图标');
    assert.match(itemImgs[0].getAttribute('data-queued-src'), /\/api\/image\?path=.*items%2F6655\.png/);

    // 3. 独立兜底补齐英雄图标（沿用 /api/image?path=...champion-icons/...）
    const benchImg = h.mountEl.querySelector('[data-mayhem-cs-bench-item="45"] img[data-queued-src]');
    assert.ok(benchImg, '独立兜底应渲染英雄图标');
    assert.match(benchImg.getAttribute('data-queued-src'), /\/api\/image\?path=.*champion-icons%2F45\.png/);
    const rawHtml = h.w.deepLegendsMayhemChampSelect.render(h.hostState.live, h.target);
    assert.doesNotMatch(rawHtml, /\sstyle=/i, '独立兜底渲染 HTML 禁止包含内联 style');
  } finally {
    h.close();
  }
});

test('R325 T456r2 #6：loadLive 收尾窗口内（6202 state.live=nextLive 后、6225 liveLoading=false 前）同步重绘不得把新快照记成旧版本号', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><main id="mount"></main></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
    w.cancelAnimationFrame = (id) => clearTimeout(id);
    w.eval(runtimeSource);
    w.mayhemAssistEnabled = () => true;

    const initialLive = sampleChampSelectLiveData({
      benchChampionIds: [103, 86],
      capabilities: { hasAugments: true },
    });
    const state = {
      destroyed: false,
      section: 'live',
      beacon: { phase: 'ChampSelect' },
      live: initialLive,
      champSelectLite: null,
      liveLiteRequestVersion: 0,
      liveExpectedGameId: 9001,
      liveLoading: false,
      liveError: '',
      liveRequestToken: 0,
      controllers: new Map(),
      clientRuneCache: new Map(),
      clientRuneFailures: new Map(),
      historyFilterCatalog: {
        champions: [238, 89, 145, 63, 875, 103, 86, 99, 45].map((id) => ({ id, nameZh: `英雄${id}` })),
      },
    };

    const mountEl = d.getElementById('mount');
    w.fetch = async (url) => {
      if (String(url).startsWith('/api/mayhem/champ-select-insight')) {
        return createJsonResponse(sampleInsightPayload(), 200);
      }
      if (String(url).startsWith('/api/mayhem/styles')) {
        return createJsonResponse(sampleStylesPayload(), 200);
      }
      throw new Error(`unexpected ${url}`);
    };

    const renderHistory = [];
    const renderLive = (source) => {
      const target = { championId: 145, gameId: 9001 };
      mountEl.innerHTML = w.deepLegendsMayhemChampSelect.render(state.live, target);
      const renderedBench = [...mountEl.querySelectorAll('[data-mayhem-cs-bench-item]')].map((el) => Number(el.dataset.mayhemCsBenchItem));
      renderHistory.push({ source, renderedBench, liveLoading: state.liveLoading, reqVer: state.liveLiteRequestVersion });
    };

    let resolveLoadLive;
    let triggerSyncRenderInEnsure = false;
    const deps = {
      window: w,
      document: d,
      state,
      performance: w.performance,
      connected: () => true,
      normalizeLiveGameId: (v) => Number(v) || 0,
      livePositionDisplay: (v) => String(v || ''),
      championDisplayName: (id) => `英雄${id}`,
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 9001 }),
      resetRecommendationTabsOnChampionChange: () => {},
      renderLive,
      noteChampSelectLatency: () => {},
      ensureFastClientRecommendation: () => Promise.resolve(),
      // 模拟真实 gameplay.js:6698 在 loadLive:6215 收尾窗口内（liveLoading 仍为 true）同步触发 renderLive("recommendation")
      ensureLiveRecommendations: () => {
        if (triggerSyncRenderInEnsure) renderLive('recommendation');
        return Promise.resolve();
      },
      ensureProRunes: () => Promise.resolve(),
      ensureSpecialistRunes: () => Promise.resolve(),
      ensureLaneMatchupCandidates: () => Promise.resolve(),
      recordLiveRefresh: () => {},
      invalidateLiveForNewGame: () => false,
      liveRenderTriggerLabel: (s) => s || 'direct',
      updateLiveLoadingVisibility: () => {},
      api: () => new Promise((resolve) => { resolveLoadLive = resolve; }),
      recordLiveObservation: () => {},
      liveSnapshotBehindPhase: () => false,
      liveGamePhase: (p) => p === 'ChampSelect' || p === 'InProgress',
      shouldResetLiveGameScopedState: () => false,
      resetLiveGameScopedState: () => {},
      resetLivePositionOverrides: () => {},
      retainArenaBravery: () => {},
      updateBeacon: () => {},
      renderCapabilitySettings: () => {},
      liveRecommendationsFor: () => null,
      ensurePerks: () => {},
      ensureItems: () => {},
      ensureSummonerSpells: () => {},
      syncLiveRetryBudget: () => {},
      scheduleLiveRefresh: () => {},
      queueLiveEventRefresh: () => {},
    };

    const fns = compile(gameplaySource, ['mergeChampSelectFields', 'applyChampSelectLite', 'loadLive'], deps);
    w.deepLegendsGameAutoConfig = { state, escapeHTML: w.deepLegendsRuntime.escapeHTML, renderLive };
    w.deepLegendsSections = { register: () => {}, loadStyle: async () => {}, load: async () => {} };
    w.eval(mayhemChampSelectSource);

    // 1. 初始渲染 [103, 86]
    renderLive('initial');
    await flushMicrotasks();
    assert.deepEqual(renderHistory.at(-1).renderedBench, [103, 86]);

    // 2. 收到 champselect-lite v5 ([103, 99, 45])
    const lite5 = {
      type: 'champselect-lite',
      version: 5,
      gameId: 9001,
      benchEnabled: true,
      benchChampionIds: [103, 99, 45],
      subsetChampionIds: [],
      cells: [{ cellId: 2, championId: 145, championName: '卡莎', locked: true }],
    };
    assert.equal(fns.applyChampSelectLite(lite5), true);
    w.dispatchEvent(new w.CustomEvent('deep-legends:champselect-lite', { detail: lite5 }));
    await flushMicrotasks();
    assert.deepEqual(renderHistory.at(-1).renderedBench, [103, 99, 45]);

    // 3. 触发 loadLive，并在 6215 ensureLiveRecommendations 内同步调用 renderLive('recommendation')
    renderHistory.length = 0;
    triggerSyncRenderInEnsure = true;
    const pendingLoad = fns.loadLive(false, 'event');
    resolveLoadLive(JSON.parse(JSON.stringify(sampleChampSelectLiveData({ benchChampionIds: [45, 99] }))));
    await pendingLoad;
    await flushMicrotasks();

    const syncFrame = renderHistory.find((f) => f.source === 'recommendation');
    assert.ok(syncFrame, '应经过 loadLive:6215 同步重绘窗口');
    assert.equal(syncFrame.liveLoading, true, '同步重绘时 liveLoading 仍为 true');
    assert.deepEqual(syncFrame.renderedBench, [45, 99], '收尾窗口内同步重绘必须把新快照记为新版本号并展示 [45, 99]');
    assert.deepEqual(renderHistory.at(-1).renderedBench, [45, 99], 'loadLive 完成后也不得回退到旧 lite5 [103, 99, 45]');
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T456r2 #1：self=0、缺席（<5人）与无排行数据成员三种场景下 team=null 时整块不显示且无解释文字', async () => {
  const assertNoTeamStrength = (doc, label) => {
    const panel = doc.querySelector('[data-mayhem-cs-panel]');
    assert.ok(panel, `${label}：右侧卡应正常渲染`);
    assert.equal(panel.querySelector('[data-mayhem-cs-team-strength]'), null, `${label}：团队强度整块必须不显示`);
    assert.doesNotMatch(
      panel.textContent,
      /团队强度|强于\s*\d+%|暂无团队强度|等待选定|缺少数据|样本不足|正在评估阵容强度/,
      `${label}：不得显示推断强度或任何解释/提示文字`,
    );
  };

  // 1. self=0（自己尚未选定英雄，即便 5 名队友或部分队友已选，后端返回 team=null）
  {
    const liveData = sampleChampSelectLiveData({
      currentChampionId: 0,
      players: [
        { isAlly: true, teamId: 100, cellId: 0, championId: 238, championName: '影流之主', displayName: '队友一' },
        { isAlly: true, teamId: 100, cellId: 1, championId: 89, championName: '曙光女神', displayName: '队友二' },
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 0, championName: '', displayName: '自己' },
        { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂', displayName: '队友四' },
        { isAlly: true, teamId: 100, cellId: 4, championId: 875, championName: '腕豪', displayName: '队友五' },
      ],
    });
    const h = createHarness({
      liveData,
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse({ ...sampleInsightPayload({ withDuo: false, withSwaps: false }), team: null }, 200);
        }
        return createJsonResponse(sampleStylesPayload(), 200);
      },
    });
    try {
      // 加载中也不应闪现团队强度块
      h.render();
      assertNoTeamStrength(h.d, 'self=0 加载中');
      await flushMicrotasks();
      assertNoTeamStrength(h.d, 'self=0 加载完成');
      assert.match(h.d.querySelector('[data-mayhem-cs-current]').textContent, /尚未选定英雄/);
      assert.equal(h.d.querySelectorAll('[data-mayhem-cs-team-item]').length, 5, '我方阵容列表应正常保留');
    } finally {
      h.close();
    }
  }

  // 2. 我方 5 人任一缺席（仅 4 人选定英雄，self=145，后端返回 team=null）
  {
    const liveData = sampleChampSelectLiveData({
      players: [
        { isAlly: true, teamId: 100, cellId: 0, championId: 238, championName: '影流之主', displayName: '队友一' },
        { isAlly: true, teamId: 100, cellId: 1, championId: 89, championName: '曙光女神', displayName: '队友二' },
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 145, championName: '卡莎', displayName: '自己' },
        { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂', displayName: '队友四' },
        { isAlly: true, teamId: 100, cellId: 4, championId: 0, championName: '', displayName: '队友五' },
      ],
    });
    const h = createHarness({
      liveData,
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse({ ...sampleInsightPayload({ withDuo: false, withSwaps: false }), team: null }, 200);
        }
        return createJsonResponse(sampleStylesPayload(), 200);
      },
    });
    try {
      h.render();
      assertNoTeamStrength(h.d, '缺席成员加载中');
      await flushMicrotasks();
      assertNoTeamStrength(h.d, '缺席成员加载完成');
      assert.match(h.d.querySelector('[data-mayhem-cs-current]').textContent, /卡莎/);
      assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '流派卡应正常展示');
    } finally {
      h.close();
    }
  }

  // 3. 我方 5 人满编但任一成员无排行数据（如队友 99999 不在 champions 中，后端返回 team=null）
  {
    const liveData = sampleChampSelectLiveData({
      players: [
        { isAlly: true, teamId: 100, cellId: 0, championId: 238, championName: '影流之主', displayName: '队友一' },
        { isAlly: true, teamId: 100, cellId: 1, championId: 89, championName: '曙光女神', displayName: '队友二' },
        { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 145, championName: '卡莎', displayName: '自己' },
        { isAlly: true, teamId: 100, cellId: 3, championId: 63, championName: '复仇焰魂', displayName: '队友四' },
        { isAlly: true, teamId: 100, cellId: 4, championId: 99999, championName: '未知新英雄', displayName: '队友五' },
      ],
    });
    const h = createHarness({
      liveData,
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse({ ...sampleInsightPayload({ withDuo: false, withSwaps: false }), team: null }, 200);
        }
        return createJsonResponse(sampleStylesPayload(), 200);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      assertNoTeamStrength(h.d, '无排行数据成员');
      assert.match(h.d.querySelector('[data-mayhem-cs-team-item="99999"]').textContent, /未知新英雄.*—/);
      assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '流派卡应正常展示');
    } finally {
      h.close();
    }
  }

  // 4. 异常残缺 team（缺 percentile）也不得用 50% 兜底推断
  {
    const h = createHarness({
      fetchImpl: async (url) => {
        if (url.startsWith('/api/mayhem/champ-select-insight')) {
          return createJsonResponse({
            ...sampleInsightPayload({ withDuo: false, withSwaps: false }),
            team: { tier: 'B', label: '中等' },
          }, 200);
        }
        return createJsonResponse(sampleStylesPayload(), 200);
      },
    });
    try {
      h.render();
      await flushMicrotasks();
      assertNoTeamStrength(h.d, '缺少 percentile 降级');
    } finally {
      h.close();
    }
  }
});

test('R325 T456r2 #4：开关切换时 mayhem-live 与 mayhem-champ-select 合并为单次 renderLive 重绘，且独立模式保持正常', async () => {
  // 1. 双模块协同加载（常规路径）：每次切换开关 renderLive 只触发 1 次（非 2 次）
  {
    const h = createHarness({
      enabled: true,
      champSelectRoster: true,
      champSelectPanel: true,
      liveStyles: true,
    });
    try {
      h.render();
      await flushMicrotasks();

      const expectSingleRedraw = (patch, label) => {
        const before = h.renderLiveCount;
        h.setSwitches(patch);
        assert.equal(h.renderLiveCount - before, 1, `${label}：应合并为 1 次 renderLive，而非 2 次`);
      };

      expectSingleRedraw({ champSelectRoster: false }, '关闭 champSelectRoster');
      assert.equal(h.d.querySelector('[data-mayhem-cs-roster]'), null);
      assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));

      expectSingleRedraw({ champSelectPanel: false }, '关闭 champSelectPanel');
      assert.equal(h.d.querySelector('[data-mayhem-champ-select]'), null);

      expectSingleRedraw({ enabled: false }, '关闭总开关');
      assert.equal(h.d.querySelector('[data-mayhem-styles]'), null);
      assert.equal(h.d.querySelector('[data-mayhem-champ-select]'), null);

      expectSingleRedraw({ enabled: true, champSelectRoster: true, champSelectPanel: true, liveStyles: true }, '重新全部开启');
      assert.ok(h.d.querySelector('[data-mayhem-cs-roster]'));
      assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));
      assert.ok(h.d.querySelector('[data-mayhem-styles]'));

      expectSingleRedraw({ liveStyles: false }, '仅关闭 liveStyles');
      assert.equal(h.d.querySelector('[data-mayhem-styles]'), null);
      assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null);
      assert.ok(h.d.querySelector('[data-mayhem-champ-select]'));
    } finally {
      h.close();
    }
  }

  // 2. 独立加载 mayhem-champ-select（无 mayhem-live）：每次切换开关仍正常触发 1 次 renderLive
  {
    const h = createHarness({ withMayhemLive: false });
    try {
      h.render();
      await flushMicrotasks();
      const beforeClose = h.renderLiveCount;
      h.setSwitches({ enabled: false });
      assert.equal(h.renderLiveCount - beforeClose, 1, '独立模式关闭开关应触发 1 次 renderLive');
      assert.equal(h.d.querySelector('[data-mayhem-champ-select]'), null);

      const beforeOpen = h.renderLiveCount;
      h.setSwitches({ enabled: true });
      assert.equal(h.renderLiveCount - beforeOpen, 1, '独立模式重新打开开关应触发 1 次 renderLive');
      assert.ok(h.d.querySelector('[data-mayhem-champ-select]'));
    } finally {
      h.close();
    }
  }
});

// ---------- R326 T22：全队未选人时候选卡不再永久「…」 ----------

function sampleCandidateOnlyLiveData(overrides = {}) {
  return sampleChampSelectLiveData({
    queueId: 3270,
    currentChampionId: 0,
    benchEnabled: false,
    benchChampionIds: [],
    subsetChampionIds: [32, 904],
    players: [
      { isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 0, championName: '' },
    ],
    ...overrides,
  });
}

function sampleCandidateInsight() {
  return {
    patch: '16.23',
    champions: {
      32: { tier: 'A', winRate: 0.531, games: 20000, rank: 12 },
      904: { tier: 'S', winRate: 0.552, games: 15000, rank: 4 },
    },
    team: null,
    swaps: [],
  };
}

function benchRateTexts(h) {
  return [...h.d.querySelectorAll('[data-mayhem-cs-bench-item] .mayhem-cs-win-rate')].map((node) => node.textContent.trim());
}

test('R326 T22：全队未选人（候选 32/904）发起仅候选请求，候选卡显示自身层级/胜率而不是永久「…」', async () => {
  const insightUrls = [];
  const h = createHarness({
    liveData: sampleCandidateOnlyLiveData(),
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        insightUrls.push(url);
        return createJsonResponse(sampleCandidateInsight(), 200);
      }
      return createJsonResponse(sampleStylesPayload(), 200);
    },
  });
  try {
    h.render();
    // 请求在途时允许短暂显示加载占位。
    assert.equal(insightUrls.length, 1, '候选存在时必须发出请求，不能因 team 为空而零请求');
    const parsed = new URL(insightUrls[0], 'http://fixture');
    assert.equal(parsed.searchParams.has('team'), false, '仅候选请求不带 team 参数');
    assert.equal(parsed.searchParams.get('self'), '0');
    assert.equal(parsed.searchParams.get('bench'), '32,904');

    await flushMicrotasks();
    h.render();
    const rates = benchRateTexts(h);
    assert.deepEqual(rates, ['53.1%', '55.2%'], '候选英雄应显示自身胜率');
    assert.equal(h.d.querySelectorAll('[data-mayhem-cs-bench-item] .mayhem-cs-tier-sm, [data-mayhem-cs-bench-item] [class*="tier"]').length > 0, true, '候选英雄应显示层级');
    assert.doesNotMatch(h.mountEl.textContent, /…/, '数据返回后不得残留加载占位');
    assert.match(h.d.querySelector('[data-mayhem-cs-current]').textContent, /尚未选定英雄/);
  } finally {
    h.close();
  }
});

test('R326 T22：未选人 → 选中 → 换局，每次上下文变化都会重新请求并刷新候选卡', async () => {
  const urls = [];
  const h = createHarness({
    liveData: sampleCandidateOnlyLiveData(),
    fetchImpl: async (url) => {
      if (url.startsWith('/api/mayhem/champ-select-insight')) {
        urls.push(url);
        const parsed = new URL(url, 'http://fixture');
        const self = parsed.searchParams.get('self');
        return createJsonResponse({
          patch: '16.23',
          champions: {
            32: { tier: 'A', winRate: self === '904' ? 0.5 : 0.531, games: 20000, rank: 12 },
            904: { tier: 'S', winRate: 0.552, games: 15000, rank: 4 },
            77: { tier: 'B', winRate: 0.49, games: 9000, rank: 90 },
          },
          team: null,
          swaps: [],
        }, 200);
      }
      return createJsonResponse(sampleStylesPayload(904), 200);
    },
  });
  try {
    h.render();
    await flushMicrotasks();
    h.render();
    assert.equal(urls.length, 1);
    assert.deepEqual(benchRateTexts(h), ['53.1%', '55.2%']);

    // 选中 904：自己进入 team，候选排除自己，需要重新请求并刷新。
    h.hostState.live = sampleCandidateOnlyLiveData({
      currentChampionId: 904,
      players: [{ isCurrent: true, isAlly: true, teamId: 100, cellId: 2, championId: 904, championName: '佐伊' }],
    });
    h.render();
    await flushMicrotasks();
    h.render();
    assert.equal(urls.length, 2, '选中后必须重新请求');
    const second = new URL(urls[1], 'http://fixture');
    assert.equal(second.searchParams.get('team'), '904');
    assert.equal(second.searchParams.get('self'), '904');
    assert.equal(second.searchParams.get('bench'), '32');
    assert.deepEqual(benchRateTexts(h), ['50.0%'], '选中后候选卡刷新为新数据且排除自己');

    // 换局：新 gameId 与新候选，旧缓存不得串入。
    h.hostState.live = sampleCandidateOnlyLiveData({ gameId: 9002, subsetChampionIds: [77] });
    h.render();
    await flushMicrotasks();
    h.render();
    assert.equal(urls.length, 3, '新局必须重新请求');
    assert.equal(new URL(urls[2], 'http://fixture').searchParams.get('bench'), '77');
    assert.deepEqual(benchRateTexts(h), ['49.0%']);
  } finally {
    h.close();
  }
});

test('R326 T22：候选请求失败显示简短错误且不再停留在「…」，并上报洞察失败诊断', async () => {
  const h = createHarness({
    liveData: sampleCandidateOnlyLiveData(),
    fetchImpl: async () => createJsonResponse({ error: 'upstream' }, 502),
  });
  try {
    h.render();
    await flushMicrotasks();
    h.render();
    assert.ok(h.d.querySelector('[data-mayhem-cs-error]'), '失败应显示简短错误');
    assert.match(h.d.querySelector('[data-mayhem-cs-error]').textContent, /选人数据读取失败/);
    assert.deepEqual(benchRateTexts(h), ['—', '—']);
    assert.doesNotMatch(h.mountEl.textContent, /…/);
    const failed = h.diagnostics.find((entry) => entry[0] === 'mayhem_champ_select_client' && entry[1] === 'failed');
    assert.ok(failed, '失败必须上报洞察诊断');
    assert.equal(failed[2].httpStatus, 502);
    assert.equal(failed[2].errorKind, 'http');
  } finally {
    h.close();
  }
});

test('R326 T22：洞察成功同样上报耗时与返回英雄数；无候选且无阵容时不发请求也不显示「…」', async () => {
  const h = createHarness({
    liveData: sampleCandidateOnlyLiveData(),
    fetchImpl: async () => createJsonResponse(sampleCandidateInsight(), 200),
  });
  try {
    h.render();
    await flushMicrotasks();
    const ok = h.diagnostics.find((entry) => entry[0] === 'mayhem_champ_select_client' && entry[1] === 'complete');
    assert.ok(ok, '成功应上报 complete');
    assert.equal(ok[2].itemCount, 2);
    assert.equal(ok[2].httpStatus, 200);
  } finally {
    h.close();
  }

  const empty = createHarness({
    liveData: sampleCandidateOnlyLiveData({ subsetChampionIds: [] }),
    fetchImpl: async () => { throw new Error('不应发起请求'); },
  });
  try {
    empty.render();
    await flushMicrotasks();
    assert.equal(empty.fetchCalls.filter((c) => c.url.includes('champ-select-insight')).length, 0);
    assert.doesNotMatch(empty.mountEl.textContent, /…/);
  } finally {
    empty.close();
  }
});

test('R327-P3：海斗流派开关关闭时对局页选人洞察不渲染海克斯流派及标题占位，切换开关实时生效', async () => {
  // 1. 初始 liveStyles=false（即使 autoWriteItemSets=true）：选人洞察不显示海克斯流派且不拉取流派接口
  {
    const h = createHarness({
      enabled: true,
      champSelectRoster: true,
      champSelectPanel: true,
      liveStyles: false,
      autoWriteItemSets: true,
    });
    try {
      h.render();
      await flushMicrotasks();

      const section = h.d.querySelector('[data-mayhem-champ-select]');
      assert.ok(section, '选人洞察主体应正常显示');
      assert.ok(section.querySelector('[data-mayhem-cs-roster]'), '备选席与我方阵容应正常显示');
      assert.ok(section.querySelector('[data-mayhem-cs-panel]'), '右侧当前英雄面板应正常显示');
      assert.ok(section.querySelector('[data-mayhem-cs-current]'), '当前英雄块应正常显示');
      assert.ok(section.querySelector('[data-mayhem-cs-team-strength]'), '团队强度块应正常显示');
      assert.equal(section.querySelector('[data-mayhem-cs-styles]'), null, 'liveStyles 关闭时选人洞察不得渲染海克斯流派区块');
      assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, 'liveStyles 关闭时独立流派区保持隐藏');
      assert.doesNotMatch(section.textContent, /海克斯流派/, 'liveStyles 关闭时选人洞察不得残留「海克斯流派」标题或占位');
      assert.equal(h.fetchCalls.filter((c) => c.url.includes('/api/mayhem/styles')).length, 0, 'liveStyles 关闭时不得拉取 /api/mayhem/styles');

      // 2. 实时打开 liveStyles：无需重启，立刻拉取并显示选人洞察流派与独立流派区
      h.setSwitches({ liveStyles: true });
      await flushMicrotasks();
      assert.equal(h.fetchCalls.filter((c) => c.url.includes('/api/mayhem/styles')).length, 1, '打开 liveStyles 后应按需拉取流派');
      assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '打开 liveStyles 后选人洞察应显示 2 套海克斯流派');
      assert.ok(h.d.querySelector('[data-mayhem-styles]'), '打开 liveStyles 后独立流派区应显示');

      // 3. 实时再次关闭 liveStyles：立刻移除选人洞察海克斯流派与标题占位，其他洞察区块保持完好
      h.setSwitches({ liveStyles: false });
      assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null, '再次关闭 liveStyles 后选人洞察海克斯流派应立即隐藏');
      assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, '再次关闭 liveStyles 后独立流派区应立即隐藏');
      assert.doesNotMatch(h.d.querySelector('[data-mayhem-champ-select]').textContent, /海克斯流派/);
      assert.ok(h.d.querySelector('[data-mayhem-cs-current]'), '关闭流派开关后当前英雄信息保持完好');
      assert.ok(h.d.querySelector('[data-mayhem-cs-team-strength]'), '关闭流派开关后团队强度保持完好');
    } finally {
      h.close();
    }
  }

  // 4. 独立模式（无 mayhem-live.js）：同样受 liveStyles 控制且实时生效
  {
    const h = createHarness({
      withMayhemLive: false,
      enabled: true,
      champSelectRoster: true,
      champSelectPanel: true,
      liveStyles: false,
    });
    try {
      h.render();
      await flushMicrotasks();
      assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null, '独立模式 liveStyles 关闭时不得渲染海克斯流派');
      assert.equal(h.fetchCalls.filter((c) => c.url.includes('/api/mayhem/styles')).length, 0);

      h.setSwitches({ liveStyles: true });
      await flushMicrotasks();
      assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '独立模式打开 liveStyles 后应实时展示流派');

      h.setSwitches({ liveStyles: false });
      assert.equal(h.d.querySelector('[data-mayhem-cs-styles]'), null, '独立模式关闭 liveStyles 后应立即隐藏流派');
    } finally {
      h.close();
    }
  }

  // 5. 设置页（非 live 页）关闭 liveStyles 后清缓存，切回对局页不残留、重开后经真实 updateLivePanels 恢复
  {
    const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
      url: 'http://fixture/',
      runScripts: 'outside-only',
    });
    const w = dom.window;
    const d = w.document;
    try {
      w.requestAnimationFrame = (fn) => setTimeout(fn, 0);
      w.cancelAnimationFrame = (id) => clearTimeout(id);
      w.eval(runtimeSource);

      const switches = { enabled: true, champSelectRoster: true, champSelectPanel: true, liveStyles: true, autoWriteItemSets: false };
      w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
      w.fetch = async (url) => {
        if (String(url).startsWith('/api/mayhem/champ-select-insight')) return createJsonResponse(sampleInsightPayload(), 200);
        if (String(url).startsWith('/api/mayhem/styles')) return createJsonResponse(sampleStylesPayload(), 200);
        throw new Error(`unexpected ${url}`);
      };

      const state = {
        section: 'live',
        recommendationTab: 'build',
        recommendationTabTouched: true,
        liveRecommendations: new Map(),
        liveRecommendationFailures: new Map(),
        live: sampleChampSelectLiveData(),
        historyFilterCatalog: {
          champions: [238, 89, 145, 63, 875, 103, 86, 99, 45].map((id) => ({ id, nameZh: `英雄名${id}` })),
        },
      };
      const nodes = { liveContent: d.getElementById('live-content') };
      const deps = {
        window: w,
        document: d,
        state,
        nodes,
        escapeHTML: w.deepLegendsRuntime.escapeHTML,
        liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 9001 }),
        liveRecommendationsFor: () => ({ hero: { id: 145 }, build: { ok: true } }),
        liveAugmentRecommendationSource: () => 'hextech',
        recommendationCapabilities: () => ({ hasRunes: false, hasAugments: true, hasItemDepths: false }),
        recommendationTabSpecs: () => [['build', '海克斯与出装'], ['insight', '详情']],
        recommendationActiveTab: () => 'build',
        recommendationPanelBusy: () => false,
        liveRecommendationFlightActive: () => false,
        selectedRuneRecommendation: () => null,
        renderLiveInsights: () => '<div class="live-teams"></div>',
        renderLaneMatchupCard: () => '',
        renderRecommendationDataNotices: () => '',
        renderLiveAugmentRecommendations: () => '<section class="live-augment-recommendations is-hextech"></section>',
        renderBuildRecommendation: () => '<section class="build-recommendation is-mayhem-build"></section>',
        renderChampionRecommendationHeader: () => '<header class="champion-recommendation-header"></header>',
        recommendationEmptyPanel: (t) => `<strong>${t}</strong>`,
        ensureLiveRecommendationForRender: () => {},
        recordLiveRecommendationRender: () => {},
        recordLiveRenderRebuild: () => {},
        bindLiveContent: () => {},
        bindLivePanelScope: () => {},
        prepareImages: () => {},
        captureLiveScroll: () => [],
        restoreLiveScroll: () => {},
        patchLiveRosterPanel: () => false,
      };
      const fns = compile(
        gameplaySource,
        ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels', 'applyRenderedMetricStyles'],
        deps,
      );
      const renderLive = () => {
        if (state.section !== 'live') return;
        const markup = fns.renderRecommendationArea(state.live);
        if (nodes.liveContent._recommendationMarkup === markup && nodes.liveContent.querySelector('[data-live-body]')) return;
        if (fns.updateLivePanels(markup)) {
          nodes.liveContent._recommendationMarkup = markup;
          return;
        }
        nodes.liveContent._recommendationMarkup = markup;
        nodes.liveContent.innerHTML = `<div data-live-body>${markup}</div>`;
        fns.stampLiveRows(nodes.liveContent);
        fns.applyRenderedMetricStyles(nodes.liveContent);
      };
      w.deepLegendsGameAutoConfig = {
        state,
        nodes,
        escapeHTML: w.deepLegendsRuntime.escapeHTML,
        iconFigure: (kind, id, label, size = '') => `<span class="game-icon is-${size}" data-icon="${kind}:${id}">${label}</span>`,
        renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
        renderLive,
      };
      w.deepLegendsSections = { register: () => {}, loadStyle: async () => {}, load: async () => {} };

      w.eval(mayhemLiveSource);
      w.eval(mayhemChampSelectSource);
      renderLive();
      await flushMicrotasks();

      const build_panel = d.querySelector('#recommendation-panel-build');
      assert.equal(d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2);
      assert.ok(d.querySelector('[data-mayhem-styles]'));

      // 切到设置页关闭 liveStyles：DOM 兜底移除选人洞察流派与独立流派区，并清除宿主缓存
      state.section = 'settings';
      switches.liveStyles = false;
      w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed', { detail: { ...switches } }));
      assert.equal(d.querySelector('[data-mayhem-cs-styles]'), null, '设置页关闭 liveStyles 后应立即移除选人洞察流派');
      assert.equal(d.querySelector('[data-mayhem-styles]'), null, '设置页关闭 liveStyles 后应立即移除独立流派区');
      assert.equal(build_panel._livePanelMarkup, undefined);
      assert.equal(nodes.liveContent._recommendationMarkup, undefined);

      // 切回对局页：选人洞察保持存在，且完全不含海克斯流派
      state.section = 'live';
      renderLive();
      await flushMicrotasks();
      assert.ok(d.querySelector('[data-mayhem-champ-select]'));
      assert.equal(d.querySelector('[data-mayhem-cs-styles]'), null);
      assert.equal(d.querySelector('[data-mayhem-styles]'), null);

      // 再次切去设置页打开 liveStyles 并切回对局页：两处海克斯流派均恢复
      state.section = 'settings';
      switches.liveStyles = true;
      w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed', { detail: { ...switches } }));
      state.section = 'live';
      renderLive();
      await flushMicrotasks();
      assert.equal(d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2, '重开 liveStyles 切回对局页后选人洞察流派应恢复');
      assert.ok(d.querySelector('[data-mayhem-styles]'), '重开 liveStyles 切回对局页后独立流派区应恢复');
    } finally {
      w.dispatchEvent(new w.Event('deep-legends:dispose'));
      dom.window.close();
    }
  }
});
