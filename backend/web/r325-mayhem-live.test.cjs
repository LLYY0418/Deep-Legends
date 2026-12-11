'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { JSDOM } = require('../../desktop/node_modules/jsdom');
const { read, compile } = require('./r188-harness.cjs');

const webDir = __dirname;
const mayhemLiveSource = fs.readFileSync(path.join(webDir, 'mayhem-live.js'), 'utf8');
const mayhemLiveCSS = fs.readFileSync(path.join(webDir, 'mayhem-live.css'), 'utf8');
const gameplaySource = read('gameplay.js');
const sectionLoaderSource = read('section-loader.js');
const indexHTML = read('index.html');
const embeddedAssetsGo = fs.readFileSync(path.join(webDir, '..', 'embedded_assets.go'), 'utf8');

function sampleStylesPayload(count = 2) {
  const topWinRate = {
    kind: 'topWinRate',
    name: '小蜜蜂+牙仙子',
    augments: [
      { id: 1001, name: '小蜜蜂', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png', core: true },
      { id: 1002, name: '牙仙子', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fteeth.png', core: false },
    ],
    winRate: 0.588,
    games: 22000,
    coreItems: [6655, 3089, 4645],
    starterItems: [3802],
    boots: [3020],
  };
  const topGames = {
    kind: 'topGames',
    name: '小蜜蜂+回归基本功',
    augments: [
      { id: 1001, name: '小蜜蜂', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png', core: true },
      { id: 1003, name: '回归基本功', iconPath: '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbasics.png', core: false },
    ],
    winRate: 0.562,
    games: 73100,
    coreItems: [3087, 3115, 2510],
    starterItems: [1042, 3113],
    boots: [3006],
  };
  const styles = count === 0 ? [] : count === 1 ? [topWinRate] : [topWinRate, topGames];
  return { championId: 145, patch: '16.23', styles, candidates: styles };
}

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
  return new Promise((resolve) => setImmediate(resolve)).then(() => new Promise((resolve) => setImmediate(resolve)));
}

function createLiveHarness({
  liveStyles = true,
  autoWriteItemSets = false,
  fetchImpl,
  championId = 145,
  gameId = 9001,
} = {}) {
  const dom = new JSDOM('<!doctype html><html><head></head><body><main id="mount"></main></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const switches = { enabled: true, liveStyles, autoWriteItemSets };
  const renderedItemIds = [];
  const fetchCalls = [];
  let renderLiveCount = 0;

  w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
  w.fetch = async (url, options = {}) => {
    fetchCalls.push({ url: String(url), options });
    if (typeof fetchImpl === 'function') return fetchImpl(String(url), options);
    return createJsonResponse(sampleStylesPayload(2), 200);
  };

  const liveData = {
    available: true,
    phase: 'ChampSelect',
    gameId,
    queueId: 2400,
    gameMode: 'KIWI',
    mapId: 12,
    currentChampionId: championId,
    players: [{ isCurrent: true, championId, championLocked: true }],
  };
  const target = { championId, gameId, key: `${championId}:KIWI:12` };
  const mountEl = w.document.getElementById('mount');

  w.deepLegendsGameAutoConfig = {
    state: { section: 'live', live: liveData, augmentCatalog: new Map([[1001, { rarity: 'gold' }], [1003, { rarity: 'prismatic' }]]) },
    escapeHTML: (value) => String(value ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]),
    renderItemIcon: (id) => {
      renderedItemIds.push(id);
      return `<span class="item-option-button" data-reused-item="${id}" role="img" tabindex="-1"><span class="game-icon is-large"><img data-queued-src="/api/image?item=${id}" alt="装备 ${id}" data-game-image></span></span>`;
    },
    renderLive: () => {
      renderLiveCount++;
      mountEl.innerHTML = w.deepLegendsMayhemLive.render(liveData, target);
    },
  };

  const registered = new Map();
  w.deepLegendsSections = {
    register: (name, cb) => registered.set(name, cb),
    load: async () => { throw new Error('missing module'); },
  };

  w.eval(mayhemLiveSource);

  return {
    dom,
    w,
    d: w.document,
    mountEl,
    liveData,
    target,
    switches,
    fetchCalls,
    renderedItemIds,
    registered,
    get renderLiveCount() { return renderLiveCount; },
    setSwitches(patch) {
      Object.assign(switches, patch);
      w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed', { detail: { ...switches } }));
    },
    render() {
      mountEl.innerHTML = w.deepLegendsMayhemLive.render(liveData, target);
      return mountEl.innerHTML;
    },
    close() {
      w.dispatchEvent(new w.Event('deep-legends:dispose'));
      dom.window.close();
    },
  };
}

test('R325 T5：0 / 1 / 2 套流派渲染正确，复用物品图标渲染方式，无内联样式与禁用文案', async () => {
  // 0 套流派：不显示整个区块
  {
    const h = createLiveHarness({
      fetchImpl: async () => createJsonResponse(sampleStylesPayload(0), 200),
    });
    try {
      h.render();
      await flushMicrotasks();
      assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, '0 套流派时不显示区块');
    } finally {
      h.close();
    }
  }

  // 1 套流派：仅显示最高胜率卡
  {
    const h = createLiveHarness({
      fetchImpl: async () => createJsonResponse(sampleStylesPayload(1), 200),
    });
    try {
      h.render();
      await flushMicrotasks();
      const section = h.d.querySelector('[data-mayhem-styles]');
      assert.ok(section, '1 套流派时应渲染区块');
      const cards = [...section.querySelectorAll('.mayhem-style-card')];
      assert.equal(cards.length, 1);
      assert.equal(section.querySelector('.mayhem-styles-grid').dataset.styleCount, '1');
      assert.equal(cards[0].dataset.mayhemStyleKind, 'topWinRate');
      assert.match(cards[0].textContent, /最高胜率/);
      assert.doesNotMatch(cards[0].textContent, /最高场次/);
    } finally {
      h.close();
    }
  }

  // 2 套流派：完整字段、图标、格式、复用 renderItemIcon、红线检查
  {
    const h = createLiveHarness({
      fetchImpl: async () => createJsonResponse(sampleStylesPayload(2), 200),
    });
    try {
      h.render();
      await flushMicrotasks();
      const section = h.d.querySelector('[data-mayhem-styles]');
      assert.ok(section, '2 套流派时应渲染区块');
      assert.equal(h.fetchCalls.length, 1);
      assert.equal(h.fetchCalls[0].url, '/api/mayhem/styles?championId=145');

      const cards = [...section.querySelectorAll('.mayhem-style-card')];
      assert.equal(cards.length, 2);
      assert.deepEqual(cards.map((c) => c.dataset.mayhemStyleKind), ['topWinRate', 'topGames']);

      // 第一张：最高胜率
      assert.match(cards[0].querySelector('.mayhem-style-badge').textContent, /^最高胜率$/);
      assert.equal(cards[0].querySelector('.mayhem-style-name').textContent, '小蜜蜂+牙仙子');
      assert.match(cards[0].textContent, /58\.8%/);
      assert.match(cards[0].textContent, /2\.2万/);
      const firstAugs = [...cards[0].querySelectorAll('.mayhem-style-augment')];
      assert.equal(firstAugs.length, 2);
      assert.equal(firstAugs[0].dataset.augmentRole, 'core');
      assert.match(firstAugs[0].textContent, /小蜜蜂.*核心/);
      assert.equal(firstAugs[0].querySelector('img').getAttribute('data-queued-src'), '/api/champion-asset?source=aramkit&path=%2Fassets%2Fbees.png');
      assert.equal(firstAugs[1].dataset.augmentRole, 'pair');
      assert.match(firstAugs[1].textContent, /牙仙子.*搭配/);

      // 第二张：最高场次
      assert.match(cards[1].querySelector('.mayhem-style-badge').textContent, /^最高场次$/);
      assert.equal(cards[1].querySelector('.mayhem-style-name').textContent, '小蜜蜂+回归基本功');
      assert.match(cards[1].textContent, /56\.2%/);
      assert.match(cards[1].textContent, /7\.3万/);

      // 出装复用 renderItemIcon，覆盖核心装、起始装、鞋
      assert.ok(h.renderedItemIds.includes(6655));
      assert.ok(h.renderedItemIds.includes(3089));
      assert.ok(h.renderedItemIds.includes(4645));
      assert.ok(h.renderedItemIds.includes(3802));
      assert.ok(h.renderedItemIds.includes(3020));
      assert.ok(h.renderedItemIds.includes(3006));
      assert.equal(cards[0].querySelectorAll('.mayhem-style-route .route-arrow').length, 2, '三件核心装应有 2 个箭头');
      assert.ok(cards[0].querySelector('.mayhem-style-build-group.is-starter [data-reused-item="3802"]'));
      assert.ok(cards[0].querySelector('.mayhem-style-build-group.is-boots [data-reused-item="3020"]'));

      // 界面文案红线与无内联样式
      const html = section.outerHTML;
      assert.doesNotMatch(html, /\sstyle=/i, '禁止内联 style 属性');
      assert.doesNotMatch(html, /<script/i, '禁止内联 script');
      assert.doesNotMatch(section.textContent, /统计口径|口径|免责|预估胜率|仅供参考|不构成|贝叶斯|ARAMKit|强烈建议/i, '不得含口径/免责/预估胜率/来源标注文字');
      assert.equal(section.querySelector('[data-mayhem-auto-write-status]'), null, '默认关闭 autoWriteItemSets 不显示自动写入行');
    } finally {
      h.close();
    }
  }
});

test('R325 T5：liveStyles 开关关闭隐藏且不发请求，deep-legends:mayhem-assist-changed 即时生效', async () => {
  const h = createLiveHarness({ liveStyles: false, autoWriteItemSets: false });
  try {
    // 初始关闭：不显示，也不拉取 /api/mayhem/styles
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null);
    assert.equal(h.fetchCalls.length, 0, 'liveStyles 关闭时不得拉取 /api/mayhem/styles');

    // 打开开关并派发事件：立即拉取并显示
    h.setSwitches({ liveStyles: true });
    await flushMicrotasks();
    assert.equal(h.fetchCalls.length, 1);
    assert.ok(h.d.querySelector('[data-mayhem-styles]'), '打开开关后立即显示');

    // 打开自动写入开关：立即显示「已开启自动写入」状态，且绝不自动发 POST
    h.setSwitches({ autoWriteItemSets: true });
    const autoLine = h.d.querySelector('[data-mayhem-auto-write-status]');
    assert.ok(autoLine, 'autoWriteItemSets 开启时应显示状态行');
    assert.match(autoLine.textContent, /已开启自动写入/);
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/item-sets/apply')).length, 0, '自动写入开关开启时前端不主动 POST');

    // 关闭总开关（enabled=false）：区块立即隐藏
    h.setSwitches({ enabled: false });
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, '总开关关闭后立即隐藏');

    // 重新打开总开关：恢复显示，且保留自动写入状态行
    h.setSwitches({ enabled: true });
    assert.ok(h.d.querySelector('[data-mayhem-styles]'));
    assert.ok(h.d.querySelector('[data-mayhem-auto-write-status]'));

    // 仅关闭 liveStyles 子开关：立即隐藏
    h.setSwitches({ liveStyles: false });
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, 'liveStyles 关闭后立即隐藏');
  } finally {
    h.close();
  }
});

test('R325 T5：写入商店方案调用 C1，覆盖写入中 / 已写入（含 title）/ 失败三态与防重', async () => {
  let resolveApply;
  let applyMode = 'success';
  const h = createLiveHarness({
    fetchImpl: async (url, options) => {
      if (url.startsWith('/api/mayhem/styles')) {
        return createJsonResponse(sampleStylesPayload(2), 200);
      }
      if (url === '/api/mayhem/item-sets/apply') {
        assert.equal(options.method, 'POST');
        assert.equal(options.headers['Content-Type'], 'application/json');
        const body = JSON.parse(options.body);
        assert.deepEqual(body, { championId: 145, kinds: ['topWinRate', 'topGames'] });
        if (applyMode === 'pending') {
          return new Promise((resolve) => { resolveApply = resolve; });
        }
        if (applyMode === '409') {
          return createJsonResponse({ error: 'clientUnavailable' }, 409);
        }
        if (applyMode === 'notMayhem') {
          return createJsonResponse({ error: 'notMayhem' }, 409);
        }
        if (applyMode === '502') {
          return createJsonResponse({ error: 'upstream' }, 502);
        }
        if (applyMode === '500') {
          return createJsonResponse({ error: 'writeFailed' }, 500);
        }
        if (applyMode === 'network') {
          throw new Error('network down');
        }
        return createJsonResponse({
          championId: 145,
          patch: '16.23',
          written: [
            { kind: 'topWinRate', title: '小蜜蜂+牙仙子 58.8%' },
            { kind: 'topGames', title: '小蜜蜂+回归基本功 56.2%' },
          ],
          skipped: [],
        }, 200);
      }
      throw new Error(`unexpected fetch: ${url}`);
    },
  });

  try {
    h.render();
    await flushMicrotasks();

    // 未点击前绝不发写入请求
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/item-sets/apply')).length, 0);

    // 1. 写入中 → 已写入
    applyMode = 'pending';
    const button = h.d.querySelector('[data-mayhem-apply-item-sets]');
    assert.ok(button);
    assert.equal(button.textContent, '写入商店方案');
    button.click();

    const busyButton = h.d.querySelector('[data-mayhem-apply-item-sets]');
    assert.equal(busyButton.disabled, true, '写入中按钮应禁用');
    assert.equal(busyButton.getAttribute('aria-busy'), 'true');
    assert.equal(busyButton.textContent, '正在写入…');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');

    // 写入中重复点击不再发第二次 POST
    busyButton.click();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/item-sets/apply')).length, 1);

    // 完成写入
    resolveApply(createJsonResponse({
      championId: 145,
      patch: '16.23',
      written: [
        { kind: 'topWinRate', title: '小蜜蜂+牙仙子 58.8%' },
        { kind: 'topGames', title: '小蜜蜂+回归基本功 56.2%' },
      ],
      skipped: [],
    }, 200));
    await flushMicrotasks();

    const okStatus = h.d.querySelector('[data-mayhem-apply-status]');
    assert.equal(okStatus.dataset.mayhemApplyStatus, 'success');
    assert.match(okStatus.textContent, /已写入：小蜜蜂\+牙仙子 58\.8%、小蜜蜂\+回归基本功 56\.2%/);
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, false);

    // 2. 409 clientUnavailable 失败态
    applyMode = '409';
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    await flushMicrotasks();
    const err409 = h.d.querySelector('[data-mayhem-apply-status]');
    assert.equal(err409.dataset.mayhemApplyStatus, 'error');
    assert.equal(err409.textContent, '写入失败：未连接客户端');

    // 2b. 409 notMayhem（后端确认当前不是海斗对局）：只显示简短错误，不带口径或免责说明
    applyMode = 'notMayhem';
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    await flushMicrotasks();
    const errNotMayhem = h.d.querySelector('[data-mayhem-apply-status]');
    assert.equal(errNotMayhem.dataset.mayhemApplyStatus, 'error');
    assert.equal(errNotMayhem.textContent, '写入失败：当前不是海克斯大乱斗');

    // 3. 502 / 500 / 网络异常失败态
    for (const [mode, expected] of [
      ['502', '写入失败：数据读取失败'],
      ['500', '写入失败：保存方案失败'],
      ['network', '写入失败：请求异常'],
    ]) {
      applyMode = mode;
      h.d.querySelector('[data-mayhem-apply-item-sets]').click();
      await flushMicrotasks();
      assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'error');
      assert.equal(h.d.querySelector('[data-mayhem-apply-status]').textContent, expected);
    }

    // 所有状态下均无内联样式
    assert.doesNotMatch(h.mountEl.innerHTML, /\sstyle=/i);
  } finally {
    h.close();
  }
});

test('R325 T5：换英雄后重置写入状态并丢弃过期写入响应', async () => {
  let resolveOldApply;
  const h = createLiveHarness({
    fetchImpl: async (url) => {
      if (url.includes('championId=145')) return createJsonResponse(sampleStylesPayload(2), 200);
      if (url.includes('championId=86')) {
        return createJsonResponse({
          championId: 86,
          patch: '16.23',
          styles: [{
            kind: 'topWinRate',
            name: '回归基本功+无尽',
            augments: [{ id: 2001, name: '回归基本功', iconPath: '/api/image?a=1', core: true }],
            winRate: 0.551,
            games: 15400,
            coreItems: [3071, 3053, 3742],
            starterItems: [1054],
            boots: [3006],
          }],
        }, 200);
      }
      if (url === '/api/mayhem/item-sets/apply') {
        return new Promise((resolve) => { resolveOldApply = resolve; });
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    h.render();
    await flushMicrotasks();
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');

    // 切换到新英雄 86
    h.liveData.currentChampionId = 86;
    h.liveData.players[0].championId = 86;
    h.target.championId = 86;
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'idle');

    // 旧英雄 145 的写入响应延迟返回，不得污染英雄 86
    resolveOldApply(createJsonResponse({
      championId: 145,
      written: [{ kind: 'topWinRate', title: '旧英雄方案 58.8%' }],
    }, 200));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'idle');
    assert.doesNotMatch(h.mountEl.textContent, /旧英雄方案/);
  } finally {
    h.close();
  }
});

test('R325 T5：安全过滤恶意图标 URL 并转义特殊字符，且保留 C4 T6 挂点', async () => {
  const h = createLiveHarness({
    fetchImpl: async () => createJsonResponse({
      championId: 145,
      patch: '16.23',
      styles: [{
        kind: 'topWinRate',
        name: '<img onerror=1>流派',
        augments: [{ id: 1, name: '<b>海克斯</b>', iconPath: 'javascript:alert(1)', core: true }],
        winRate: 0.6,
        games: 1200,
        coreItems: [6655],
        starterItems: [],
        boots: [],
      }],
    }, 200),
  });

  try {
    // C4 预留挂点检查
    assert.equal(h.w.deepLegendsMayhemLive.mountChampSelect, null);
    assert.equal(typeof h.w.deepLegendsMayhemLive.loadChampSelect, 'function');
    // T6 模块尚未存在时，loadChampSelect 安全跳过返回 null 不抛错
    const mounted = await h.w.deepLegendsMayhemLive.loadChampSelect();
    assert.equal(mounted, null);

    h.render();
    await flushMicrotasks();
    const html = h.mountEl.innerHTML;
    assert.doesNotMatch(html, /javascript:/i, '恶意 URL 必须过滤');
    assert.equal(h.d.querySelector('.mayhem-style-name img'), null, '流派名不得解析为 DOM 元素');
    assert.equal(h.d.querySelector('.mayhem-style-name').textContent, '<img onerror=1>流派');
    assert.equal(h.d.querySelector('.mayhem-style-augment b'), null, '海克斯名不得解析为 DOM 元素');
    assert.equal(h.d.querySelector('.mayhem-style-augment-copy strong').textContent, '<b>海克斯</b>');
    assert.equal(h.d.querySelector('.mayhem-style-augment img'), null, '非法 iconPath 不渲染 img');
  } finally {
    h.close();
  }
});

test('R325 T5：非海斗不加载 mayhem-live 资源，海斗经 section-loader 懒加载且兼容 updateLivePanels 与分隔线', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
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
    };
    const nodes = { liveContent: d.getElementById('live-content') };
    let currentSource = '';

    const deps = {
      window: w,
      document: d,
      state,
      nodes,
      escapeHTML: (v) => String(v ?? ''),
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 77 }),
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
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      patchLiveRosterPanel: () => false,
    };

    const fns = compile(
      gameplaySource,
      ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels'],
      deps,
    );

    const baseData = { available: true, phase: 'ChampSelect', gameId: 77, players: [{ isCurrent: true, championId: 145 }] };

    // 1. 非海斗（经典 / 斗魂）：绝不触发 mayhem-live 懒加载
    for (const nonMayhem of ['', 'arena']) {
      currentSource = nonMayhem;
      fns.renderRecommendationArea(baseData);
      await flushMicrotasks();
      assert.equal(styles().filter((n) => n.dataset.sectionStyle === 'mayhem-live').length, 0, `非海斗(${nonMayhem})不得加载 mayhem-live.css`);
      assert.equal(scripts().filter((n) => n.dataset.sectionModule === 'mayhem-live').length, 0, `非海斗(${nonMayhem})不得加载 mayhem-live.js`);
    }

    // 2. 进入海斗：触发 section-loader 加载 mayhem-live.css → mayhem-live.js
    currentSource = 'hextech';
    state.live = baseData;
    const initialMarkup = fns.renderRecommendationArea(baseData);
    nodes.liveContent.innerHTML = `<div data-live-body>${initialMarkup}</div>`;
    fns.stampLiveRows(nodes.liveContent);
    await flushMicrotasks();

    const styleLink = styles().find((n) => n.dataset.sectionStyle === 'mayhem-live');
    assert.ok(styleLink, '海斗模式应动态插入 mayhem-live.css');
    assert.equal(styleLink.getAttribute('href'), '/mayhem-live.css');

    // 完成 CSS 加载后插入 JS
    styleLink.onload();
    await flushMicrotasks();
    const scriptTag = scripts().find((n) => n.dataset.sectionModule === 'mayhem-live');
    assert.ok(scriptTag, 'CSS 就绪后应动态插入 mayhem-live.js');
    assert.equal(scriptTag.getAttribute('src'), '/mayhem-live.js');

    // 准备宿主与 mock fetch，执行 mayhem-live.js 并触发脚本 onload
    let patchResults = [];
    w.mayhemAssistEnabled = (key) => key === 'liveStyles';
    w.fetch = async () => createJsonResponse(sampleStylesPayload(2), 200);
    w.deepLegendsGameAutoConfig = {
      state,
      escapeHTML: deps.escapeHTML,
      renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
      renderLive: () => {
        const nextMarkup = fns.renderRecommendationArea(baseData);
        patchResults.push(fns.updateLivePanels(nextMarkup));
      },
    };
    w.eval(mayhemLiveSource);
    scriptTag.onload();
    await flushMicrotasks();

    assert.ok(patchResults.length >= 1 && patchResults.every(Boolean), '流派数据到达后必须走 updateLivePanels 增量 diff 而不是全量重建');

    const buildPanel = d.querySelector('#recommendation-panel-build');
    const children = [...buildPanel.children];
    const classes = children.map((el) => el.className);
    const headerIdx = classes.findIndex((c) => c.includes('champion-recommendation-header'));
    const styleIdx = classes.findIndex((c) => c.includes('mayhem-styles-section'));
    const augmentIdx = classes.findIndex((c) => c.includes('live-augment-recommendations') && !c.includes('mayhem-styles-section'));
    const buildIdx = classes.findIndex((c) => c.includes('build-recommendation'));

    assert.ok(headerIdx >= 0 && styleIdx > headerIdx && augmentIdx > styleIdx && buildIdx === augmentIdx + 1,
      `挂载顺序必须为 概览 → 流派 → 海克斯推荐 → 出装推荐，且保持 .live-augment-recommendations + .build-recommendation 紧邻，实际: ${classes.join(' | ')}`);
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T5：资源登记与样式边界检查（不改 index.html，不依赖 champions.css，同步 T6 登记）', () => {
  assert.doesNotMatch(indexHTML, /mayhem-live\.(?:js|css)/, 'index.html 不得静态引入 mayhem-live 资源');
  assert.match(sectionLoaderSource, /"mayhem-live":\s*\["mayhem-live"\]/, 'section-loader.js 必须注册 mayhem-live 样式映射');
  assert.doesNotMatch(sectionLoaderSource, /live:\s*\[[^\]]*mayhem-live/, 'mayhem-live 不得放进 modules.live 避免非海斗加载');
  assert.match(embeddedAssetsGo, /web\/mayhem-live\.js/, 'embedded_assets.go 必须登记 web/mayhem-live.js');
  assert.match(embeddedAssetsGo, /web\/mayhem-champ-select\.js/, 'T6 已在 embedded_assets.go 登记 web/mayhem-champ-select.js');
  assert.doesNotMatch(mayhemLiveSource, /mayhem-champ-select\.(?:js|css)/, '避免字面量后缀触发 R265 嵌入守卫');
  assert.match(mayhemLiveCSS, /\.mayhem-styles-grid\s*\{/);
  assert.match(mayhemLiveCSS, /@container\s+mayhem-styles\s*\(max-width:/);
  assert.doesNotMatch(mayhemLiveCSS.replace(/\/\*[\s\S]*?\*\//g, ''), /@import|champions\.css/);
});

test('R325 T5：拉取 /api/mayhem/styles 失败时隐藏区块并退避，不循环重试', async () => {
  const diagnostics = [];
  const h = createLiveHarness({
    fetchImpl: async () => createJsonResponse({ error: 'upstream' }, 502),
  });
  h.w.reportFlowDiagnostic = (...args) => diagnostics.push(args);
  try {
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-styles]'), null, '拉取失败时不得显示空区块');
    assert.equal(h.fetchCalls.length, 1);
    assert.equal(diagnostics.length, 1);
    assert.equal(diagnostics[0][0], 'mayhem_styles_client');

    // 退避期内再次 render 不重复发请求
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.length, 1, '退避期内不得重复发请求');
  } finally {
    h.close();
  }
});

test('R325 T56r1 #1：设置页关开关触发兜底 remove 后清缓存，重开切回对局页经真实 updateLivePanels 恢复流派区', async () => {
  const dom = new JSDOM('<!doctype html><html><head></head><body><div id="live-content"></div></body></html>', {
    url: 'http://fixture/',
    runScripts: 'outside-only',
  });
  const w = dom.window;
  const d = w.document;
  try {
    const switches = { enabled: true, liveStyles: true, autoWriteItemSets: false };
    w.mayhemAssistEnabled = (key) => Boolean(switches.enabled && switches[key]);
    w.fetch = async () => createJsonResponse(sampleStylesPayload(2), 200);

    const state = {
      section: 'live',
      recommendationTab: 'build',
      recommendationTabTouched: true,
      liveRecommendations: new Map(),
      liveRecommendationFailures: new Map(),
      live: { available: true, phase: 'InProgress', gameId: 77, players: [{ isCurrent: true, championId: 145 }] },
    };
    const nodes = { liveContent: d.getElementById('live-content') };
    const deps = {
      window: w,
      document: d,
      state,
      nodes,
      escapeHTML: (v) => String(v ?? ''),
      liveRecommendationTarget: () => ({ key: '145:KIWI:12', championId: 145, gameId: 77 }),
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
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      captureLiveScroll: () => [],
      restoreLiveScroll: () => {},
      patchLiveRosterPanel: () => false,
    };
    const fns = compile(
      gameplaySource,
      ['renderRecommendationArea', 'liveBodyChrome', 'stampLiveRows', 'preserveLiveImages', 'updateLivePanels'],
      deps,
    );

    // 真实复现 gameplay.js:7101 / 7158-7165 的 section 守卫与 _recommendationMarkup + updateLivePanels 路径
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
    };

    w.deepLegendsGameAutoConfig = {
      state,
      nodes,
      escapeHTML: deps.escapeHTML,
      renderItemIcon: (id) => `<span class="item-option-button" data-item="${id}"></span>`,
      renderLive,
    };
    w.eval(mayhemLiveSource);
    renderLive();
    await flushMicrotasks();

    const buildPanel = d.querySelector('#recommendation-panel-build');
    assert.ok(d.querySelector('[data-mayhem-styles]'), '对局页初始应渲染流派区');
    assert.ok(typeof buildPanel._livePanelMarkup === 'string', 'stampLiveRows 应已缓存 _livePanelMarkup');
    assert.ok(typeof nodes.liveContent._recommendationMarkup === 'string', 'renderLive 应已缓存 _recommendationMarkup');

    // 1. 切到设置页关闭总开关：renderLive 因 section!=="live" 跳过，兜底移除 DOM 且清除两处缓存
    state.section = 'settings';
    switches.enabled = false;
    w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed'));
    assert.equal(d.querySelector('[data-mayhem-styles]'), null, '关闭后应立即从 DOM 移除');
    assert.equal(buildPanel._livePanelMarkup, undefined, 'remove 前必须清除 _livePanelMarkup');
    assert.equal(nodes.liveContent._recommendationMarkup, undefined, 'remove 前必须清除 _recommendationMarkup');

    // 2. 在设置页重新打开总开关，再切回对局页走真实 renderLive/updateLivePanels
    switches.enabled = true;
    w.dispatchEvent(new w.CustomEvent('deep-legends:mayhem-assist-changed'));
    state.section = 'live';
    renderLive();
    await flushMicrotasks();
    assert.ok(d.querySelector('[data-mayhem-styles]'), '重开开关并切回对局页后流派区必须恢复显示');
  } finally {
    w.dispatchEvent(new w.Event('deep-legends:dispose'));
    dom.window.close();
  }
});

test('R325 T56r1 #4：loadChampSelect 首次加载失败后按退避间隔重试，退避期过后恢复加载成功', async () => {
  const h = createLiveHarness();
  const realNow = Date.now;
  let fakeNow = 1_700_000_000_000;
  const diagnostics = [];
  let loadStyleAttempts = 0;
  let loadAttempts = 0;
  let shouldFail = true;

  Date.now = () => fakeNow;
  h.w.Date.now = () => fakeNow;
  h.w.reportFlowDiagnostic = (...args) => diagnostics.push(args);
  h.w.deepLegendsSections = {
    register: () => {},
    loadStyle: async () => {
      loadStyleAttempts += 1;
      if (shouldFail) throw new Error('css transient failed');
    },
    load: async () => {
      loadAttempts += 1;
      h.w.deepLegendsMayhemLive.mountChampSelect = () => '<section data-mayhem-champ-select></section>';
    },
  };

  try {
    // 1. 首次 CSS 加载失败，不永久置死，记录诊断
    const first = await h.w.deepLegendsMayhemLive.loadChampSelect();
    assert.equal(first, null);
    assert.equal(loadStyleAttempts, 1);
    assert.equal(loadAttempts, 0);
    assert.equal(diagnostics.some((entry) => entry[0] === 'mayhem_champ_select_load'), true);

    // 2. 退避期内（+5s）调用直接跳过，不发重试
    fakeNow += 5_000;
    const second = await h.w.deepLegendsMayhemLive.loadChampSelect();
    assert.equal(second, null);
    assert.equal(loadStyleAttempts, 1, '退避期内不得重复加载');

    // 3. 超过退避期（+16s）允许重试并成功挂载
    shouldFail = false;
    fakeNow += 16_000;
    const third = await h.w.deepLegendsMayhemLive.loadChampSelect();
    assert.equal(typeof third, 'function', '退避期过后应重试并成功返回 mountChampSelect');
    assert.equal(loadStyleAttempts, 2);
    assert.equal(loadAttempts, 1);
  } finally {
    Date.now = realNow;
    h.close();
  }
});

test('R325 T56r1 #8：写入在途期间 A->B->A 快速切回再点立即反馈写入中并在原请求完成时展示结果', async () => {
  let resolveApply;
  let applyPostCount = 0;
  const h = createLiveHarness({
    fetchImpl: async (url) => {
      if (url.includes('championId=145')) return createJsonResponse(sampleStylesPayload(2), 200);
      if (url.includes('championId=86')) {
        return createJsonResponse({
          championId: 86,
          patch: '16.23',
          styles: [{
            kind: 'topWinRate',
            name: '回归基本功+无尽',
            augments: [{ id: 2001, name: '回归基本功', iconPath: '/api/image?a=1', core: true }],
            winRate: 0.551,
            games: 15400,
            coreItems: [3071],
            starterItems: [],
            boots: [],
          }],
        }, 200);
      }
      if (url === '/api/mayhem/item-sets/apply') {
        applyPostCount += 1;
        return new Promise((resolve) => { resolveApply = resolve; });
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  try {
    // 1. 英雄 A (145) 点击写入，请求在途
    h.render();
    await flushMicrotasks();
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    assert.equal(applyPostCount, 1);
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');

    // 2. 快速切到英雄 B (86)
    h.liveData.currentChampionId = 86;
    h.liveData.players[0].championId = 86;
    h.target.championId = 86;
    h.render();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'idle');

    // 3. 在写入仍在途时切回英雄 A (145)：自动恢复写入中（按钮禁用），重复触发 applyItemSets 仍复用同一在途请求
    h.liveData.currentChampionId = 145;
    h.liveData.players[0].championId = 145;
    h.target.championId = 145;
    h.render();
    const buttonA = h.d.querySelector('[data-mayhem-apply-item-sets]');
    assert.equal(buttonA.disabled, true, '切回仍在途的 scope 时应自动恢复禁用写入按钮');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');
    void h.w.deepLegendsMayhemLive.applyItemSets(145);

    // 复用同一在途请求（不发第 2 次 POST），且保持「正在写入…」反馈
    assert.equal(applyPostCount, 1, '同 scope_key 在途不重复发 POST');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, true);

    // 4. 在途请求完成后立即展示最终写入结果
    resolveApply(createJsonResponse({
      championId: 145,
      written: [{ kind: 'topWinRate', title: '小蜜蜂+牙仙子 58.8%' }],
    }, 200));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'success');
    assert.match(h.d.querySelector('[data-mayhem-apply-status]').textContent, /已写入：小蜜蜂\+牙仙子 58\.8%/);
  } finally {
    h.close();
  }
});

test('R325 T56r1 #8：style_cache 支持 TTL 过期重拉并在 deep-legends:mayhem-data-changed 时失效，fetch 超时与 401 区分提示', async () => {
  const realNow = Date.now;
  let fakeNow = 1_700_000_000_000;
  let patchVersion = '16.23';
  let applyMode = '401';
  const diagnostics = [];

  const h = createLiveHarness({
    fetchImpl: async (url, options = {}) => {
      if (url.startsWith('/api/mayhem/styles')) {
        return createJsonResponse({
          ...sampleStylesPayload(1),
          patch: patchVersion,
          styles: [{ ...sampleStylesPayload(1).styles[0], name: `流派-${patchVersion}` }],
        }, 200);
      }
      if (url === '/api/mayhem/item-sets/apply') {
        if (applyMode === '401') {
          return createJsonResponse({ error: 'unauthorized' }, 401);
        }
        if (applyMode === 'timeout') {
          return new Promise((_, reject) => {
            options.signal?.addEventListener('abort', () => {
              const err = new Error('aborted');
              err.name = 'AbortError';
              reject(err);
            });
          });
        }
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  Date.now = () => fakeNow;
  h.w.Date.now = () => fakeNow;
  h.w.reportFlowDiagnostic = (...args) => diagnostics.push(args);

  try {
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 1);
    assert.match(h.d.querySelector('.mayhem-style-name').textContent, /流派-16\.23/);

    // 1. TTL 过期（+31 分钟）再次 render 触发重拉
    patchVersion = '16.24';
    fakeNow += 31 * 60 * 1000;
    h.render();
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 2, 'TTL 过期后应重拉 styles');
    assert.match(h.d.querySelector('.mayhem-style-name').textContent, /流派-16\.24/);

    // 2. 收到 deep-legends:mayhem-data-changed 立即失效并重拉
    patchVersion = '16.25';
    h.w.dispatchEvent(new h.w.CustomEvent('deep-legends:mayhem-data-changed'));
    await flushMicrotasks();
    assert.equal(h.fetchCalls.filter((c) => c.url.includes('/styles')).length, 3, '收到数据变更事件应立即失效重拉');
    assert.match(h.d.querySelector('.mayhem-style-name').textContent, /流派-16\.25/);

    // 3. 写入返回 401 区分会话过期提示与诊断
    applyMode = '401';
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').textContent, '写入失败：页面会话已过期，请刷新页面');
    assert.equal(diagnostics.some((entry) => entry[0] === 'mayhem_item_sets_apply' && entry[2]?.errorKind === 'unauthorized'), true);

    // 4. 写入超时：使用快速假定时器触发超时分支，确认提示与 errorKind=timeout
    const origSetTimeout = h.w.setTimeout;
    const origClearTimeout = h.w.clearTimeout;
    h.w.setTimeout = (fn) => origSetTimeout(fn, 10);
    h.w.clearTimeout = (id) => origClearTimeout(id);
    applyMode = 'timeout';
    try {
      h.d.querySelector('[data-mayhem-apply-item-sets]').click();
      await new Promise((resolve) => origSetTimeout(resolve, 40));
      await flushMicrotasks();
    } finally {
      h.w.setTimeout = origSetTimeout;
      h.w.clearTimeout = origClearTimeout;
    }
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').textContent, '写入失败：请求超时，请重试');
    assert.equal(diagnostics.some((entry) => entry[0] === 'mayhem_item_sets_apply' && entry[2]?.errorKind === 'timeout'), true);
  } finally {
    Date.now = realNow;
    h.close();
  }
});

test('R325 T456r2 #2：写入在途期间 A->B->A 切回不点击即自动恢复写入中，请求完成后自动显示成功/失败结果', async () => {
  let resolveApply;
  let applyPostCount = 0;
  const h = createLiveHarness({
    fetchImpl: async (url) => {
      if (url.includes('championId=145')) return createJsonResponse(sampleStylesPayload(2), 200);
      if (url.includes('championId=86')) {
        return createJsonResponse({
          championId: 86,
          patch: '16.23',
          styles: [{
            kind: 'topWinRate',
            name: '回归基本功+无尽',
            augments: [{ id: 2001, name: '回归基本功', iconPath: '/api/image?a=1', core: true }],
            winRate: 0.551,
            games: 15400,
            coreItems: [3071],
            starterItems: [],
            boots: [],
          }],
        }, 200);
      }
      if (url === '/api/mayhem/item-sets/apply') {
        applyPostCount += 1;
        return new Promise((resolve) => { resolveApply = resolve; });
      }
      throw new Error(`unexpected ${url}`);
    },
  });

  const switchChampion = (id) => {
    h.liveData.currentChampionId = id;
    h.liveData.players[0].championId = id;
    h.target.championId = id;
    h.render();
  };

  try {
    // 1. 英雄 A (145) 点击写入，请求在途
    h.render();
    await flushMicrotasks();
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    assert.equal(applyPostCount, 1);
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');

    // 2. 切到英雄 B (86)：B 为 idle 且按钮可点
    switchChampion(86);
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'idle');
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, false);

    // 3. 在途期间切回英雄 A (145)，用户不点击：必须自动恢复为「写入中」且按钮禁用
    switchChampion(145);
    const buttonA = h.d.querySelector('[data-mayhem-apply-item-sets]');
    assert.equal(buttonA.disabled, true, 'A->B->A 切回不点击也应恢复按钮禁用态');
    assert.equal(buttonA.getAttribute('aria-busy'), 'true');
    assert.equal(buttonA.textContent, '正在写入…');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').textContent, '正在写入商店方案…');
    assert.equal(h.w.deepLegendsMayhemLive.getApplyState(145, h.liveData)?.status, 'writing');
    assert.equal(applyPostCount, 1);

    // 4. 原请求成功返回（全程未再点击）：结果必须展示而非被静默丢弃
    resolveApply(createJsonResponse({
      championId: 145,
      written: [{ kind: 'topWinRate', title: '小蜜蜂+牙仙子 58.8%' }],
    }, 200));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'success');
    assert.match(h.d.querySelector('[data-mayhem-apply-status]').textContent, /已写入：小蜜蜂\+牙仙子 58\.8%/);
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, false);

    // 5. 再次 A->B->A 不点击，验证失败结果（409）同样能恢复并反馈，不静默丢弃
    h.d.querySelector('[data-mayhem-apply-item-sets]').click();
    assert.equal(applyPostCount, 2);
    switchChampion(86);
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'idle');
    switchChampion(145);
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'writing');
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, true);
    resolveApply(createJsonResponse({ error: 'clientUnavailable' }, 409));
    await flushMicrotasks();
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').dataset.mayhemApplyStatus, 'error');
    assert.equal(h.d.querySelector('[data-mayhem-apply-status]').textContent, '写入失败：未连接客户端');
    assert.equal(h.d.querySelector('[data-mayhem-apply-item-sets]').disabled, false);
  } finally {
    h.close();
  }
});
