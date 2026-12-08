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

    // 仅开启 champSelectPanel（关闭 roster 和 liveStyles）：隐藏标签，显示右侧卡且仍展示两个流派
    h.setSwitches({ champSelectRoster: false, champSelectPanel: true, liveStyles: false });
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-cs-roster]'), null);
    assert.ok(h.d.querySelector('[data-mayhem-cs-panel]'));
    assert.equal(h.d.querySelector('[data-mayhem-champ-select]').dataset.mayhemCsLayout, 'panel');
    assert.equal(h.d.querySelectorAll('[data-mayhem-cs-styles] .mayhem-style-card').length, 2,
      'liveStyles 关闭但 champSelectPanel 开启时，右侧卡仍应展示两个流派');
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, 'liveStyles 关闭时下方独立流派区保持隐藏');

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
