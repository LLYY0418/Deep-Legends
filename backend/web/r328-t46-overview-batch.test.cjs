'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const zlib = require('node:zlib');
const { JSDOM } = require('../../desktop/node_modules/jsdom');
const { compile } = require('./r188-harness.cjs');

const WEB = __dirname;
const gameplaySource = fs.readFileSync(path.join(WEB, 'gameplay.js'), 'utf8');
const shareSource = fs.readFileSync(path.join(WEB, 'overview-share.js'), 'utf8');
const embeddedGo = fs.readFileSync(path.join(WEB, '..', 'embedded_assets.go'), 'utf8');

test('R328 T46 连接初期身份、战绩、补齐三类事件在短时间内连续到达时，只做一次全量渲染', async () => {
  const dom = new JSDOM('<main id="overview"><section class="summoner-strip"></section><div class="overview-layout"><div class="match-list"><article class="match-entry match-pending"></article></div></div></main>', { url: 'http://localhost/' });
  try {
    const document = dom.window.document;
    const container = document.getElementById('overview');
    const timers = [];
    let fullRenders = 0;
    let tabRenders = 0;
    let filteredRenders = 0;
    let careerRenders = 0;
    const tab = {
      key: 'current',
      current: true,
      playerRef: 'self_ref',
      label: '旧名字#OLD',
      icon: 1,
      matchFilter: 'all',
      openMatches: new Set(),
      data: {
        player: { playerRef: 'self_ref', gameName: '旧名字', tagLine: 'OLD', displayName: '旧名字', profileIconId: 1, summonerLevel: 50 },
        matches: [{ gameId: 100, queueId: 420, revision: 'r1' }],
        pagination: { hasMore: true },
        rankedQueues: { 420: { recentRanked: { games: 5 }, seasonGames: 10 } },
        recentRanked: { games: 5 },
      },
    };
    container._overviewViewTab = tab;
    const state = { status: { connected: true }, tabs: [tab], overlay: [], destroyed: false };

    const f = compile(gameplaySource, ['applyOverviewPlayerIdentity', 'handleOverviewMatches', 'handleOverviewIncremental', 'scheduleOverviewBatch'], {
      state,
      document,
      window: dom.window,
      connected: () => true,
      summonerLabel: s => `${s.gameName || ''}#${s.tagLine || ''}`,
      overviewContainer: () => container,
      computeOverviewStreak: () => null,
      syncOverviewStreak: () => {},
      renderSummonerStrip: data => `<section class="summoner-strip">${data.player.gameName}</section>`,
      bindOverviewContent: () => {},
      prepareImages: () => {},
      renderPlayerTabs: () => { tabRenders += 1; },
      rerenderTab: () => { fullRenders += 1; },
      renderFilteredMatchView: () => { filteredRenders += 1; },
      updateCareerCards: () => { careerRenders += 1; },
      setTimeout: (fn, delay) => { const job = { fn, delay, cleared: false }; timers.push(job); return job; },
      clearTimeout: job => { if (job) job.cleared = true; },
    });

    // 1. 骨架态（含 .match-pending）：身份、战绩替换、战绩补齐、统计补齐在短时间内依次到达
    assert.equal(f.applyOverviewPlayerIdentity({ gameName: '新名字', tagLine: 'CN1', displayName: '新名字', profileIconId: 9, summonerLevel: 51 }, true), true);
    f.handleOverviewMatches({ account: 'self_ref', replace: true, historyGeneration: 2, matches: [{ gameId: 101, queueId: 420, revision: 'r2' }, { gameId: 100, queueId: 420, revision: 'r1' }], pagination: { hasMore: true } }, true);
    f.handleOverviewMatches({ account: 'self_ref', replace: false, matches: [{ gameId: 101, queueId: 420, revision: 'r2', lpDelta: 21 }] }, true);
    assert.equal(await f.handleOverviewIncremental({ type: 'overview-incremental', account: 'self_ref', headGameId: 101, recentRanked: { games: 12 }, rankedQueues: { 420: { recentRanked: { games: 12 } } } }, true), true);

    assert.equal(timers.length, 1, '三类事件必须合并到同一个微批定时器');
    assert.ok(timers[0].delay >= 16 && timers[0].delay <= 50, `微批窗口应在 16-50ms，实际 ${timers[0].delay}ms`);
    assert.equal(fullRenders, 0, '微批到期前不得提前全量渲染');

    // 触发微批 flush：只执行一次全量渲染，且三类事件最新数据都已落到 tab.data
    timers.shift().fn();
    assert.equal(fullRenders, 1, '连接初期三类事件连续到达后只应做一次全量渲染');
    assert.equal(filteredRenders, 0);
    assert.equal(careerRenders, 0);
    assert.equal(tab.data.player.gameName, '新名字');
    assert.equal(tab.data.matches[0].gameId, 101);
    assert.equal(tab.data.matches[0].lpDelta, 21);
    assert.equal(tab.data.recentRanked.games, 12);
    assert.equal(tabRenders, 1);

    // 2. 列表已就绪态（无 .match-pending）：三类事件再短时间连发 -> 0 次全量重建，仅局部更新各区块 1 次
    container.querySelector('.match-pending').classList.remove('match-pending');
    assert.equal(f.applyOverviewPlayerIdentity({ gameName: '再改名', tagLine: 'CN1', displayName: '再改名', profileIconId: 9, summonerLevel: 52 }, true), true);
    f.handleOverviewMatches({ account: 'self_ref', replace: true, historyGeneration: 3, matches: [{ gameId: 101, queueId: 420, revision: 'r2', lpDelta: 21 }], pagination: { hasMore: true } }, true);
    f.handleOverviewMatches({ account: 'self_ref', replace: false, matches: [{ gameId: 101, queueId: 420, revision: 'r2', lpDelta: 24 }] }, true);
    assert.equal(await f.handleOverviewIncremental({ type: 'overview-incremental', account: 'self_ref', headGameId: 101, recentRanked: { games: 14 }, rankedQueues: { 420: { recentRanked: { games: 14 } } } }, true), true);

    assert.equal(timers.length, 1, '就绪态三类事件也必须合并到单次微批');
    timers.shift().fn();
    assert.equal(fullRenders, 1, '就绪态不得再触发全量渲染');
    assert.equal(filteredRenders, 1, '多次 overview-matches 合并为单次局部列表协调');
    assert.equal(careerRenders, 1, '统计补齐仅局部更新生涯卡 1 次');
    assert.equal(container.querySelector('.summoner-strip').textContent, '再改名');
  } finally {
    dom.window.close();
  }
});

test('R328 T46 同 match revision 仅局部更新 LP chip，跳过深序列化且 images_recreated=0', () => {
  const dom = new JSDOM('<main><div class="match-list"></div></main>');
  try {
    const document = dom.window.document;
    const list = document.querySelector('.match-list');
    const reports = [];
    let matchVersionCalls = 0;
    const tab = {
      current: true,
      matchFilter: 'all',
      lpRenderSource: 'complete',
      openMatches: new Set(),
      data: {
        player: { playerRef: 'self' },
        matches: [
          { gameId: 1, queueId: 420, revision: 'rev-same-1', lpPending: true },
          { gameId: 2, queueId: 440, revision: 'rev-same-2', lpDelta: -15 },
        ],
        pagination: {},
      },
    };
    const f = compile(gameplaySource, ['reconcileFilteredMatchList'], {
      document,
      window: { reportFlowDiagnostic: (_e, _r, fields) => reports.push(fields) },
      filteredMatches: rows => rows,
      matchContentVersion: () => { matchVersionCalls += 1; return 'same'; },
      bindOverviewContent: () => {},
      bindMatchFilterControls: () => {},
      renderMatchFilters: () => '',
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      boundMatchDOM: () => {},
      renderMatch: m => `<article class="match-entry" data-match-id="${m.gameId}"><img src="/hero.png"><span class="result-word">${m.lpDelta != null ? `<b class="lp-delta">${m.lpDelta > 0 ? '+' : '−'}${Math.abs(m.lpDelta)} LP</b>` : '<b class="lp-delta is-pending"></b>'}</span></article>`,
    });

    f.reconcileFilteredMatchList(list, tab);
    const firstRow = list.children[0];
    const imgsBefore = [...list.querySelectorAll('img')];
    matchVersionCalls = 0;

    // 同一 revision 仅补齐 LP 变化
    tab.lpRenderSource = 'patch';
    tab.data.matches = [
      { gameId: 1, queueId: 420, revision: 'rev-same-1', lpDelta: 23, lpPending: false },
      { gameId: 2, queueId: 440, revision: 'rev-same-2', lpDelta: -15 },
    ];
    f.reconcileFilteredMatchList(list, tab);

    assert.equal(matchVersionCalls, 0, '同 revision 应走快速路径，跳过 matchContentVersion 深度序列化');
    assert.equal(list.children[0], firstRow, '卡片节点必须复用');
    assert.ok(imgsBefore.every((img, idx) => img === list.querySelectorAll('img')[idx]), '所有 img 节点必须复用');
    assert.equal(firstRow.querySelector('.lp-delta').textContent, '+23 LP');
    assert.equal(reports.at(-1).images_recreated, 0);
    assert.equal(reports.at(-1).revision_skipped, 2);
  } finally {
    dom.window.close();
  }
});

test('R328 T46 并发目录加载合并成单次 catalog 重绘，避免连接初期 images_recreated 三连', () => {
  const state = { destroyed: false, perksLoading: true, itemsLoading: true, summonerSpellsLoading: true };
  const frames = [];
  const timers = [];
  let renders = 0;
  const f = compile(gameplaySource, ['scheduleCatalogViews'], {
    state,
    requestAnimationFrame: fn => { frames.push(fn); return frames.length; },
    setTimeout: (fn, delay) => { const t = { fn, delay, cleared: false }; timers.push(t); return t; },
    clearTimeout: t => { if (t) t.cleared = true; },
    rerenderCatalogViews: () => { renders += 1; },
  });

  // 1. perks 先到（items 与 spells 仍在 loading）-> 进入 32ms 合并窗口
  state.perksLoading = false;
  f.scheduleCatalogViews(true);
  assert.equal(frames.length, 0);
  assert.equal(timers.length, 1);
  assert.equal(timers[0].delay, 32);

  // 2. items 到达（spells 仍在 loading）-> 复用同一合并定时器
  state.itemsLoading = false;
  f.scheduleCatalogViews(true);
  assert.equal(frames.length, 0);
  assert.equal(timers.length, 1);

  // 3. summoner-spells 到达（全部完成）-> 清理定时器并单帧合并渲染 1 次
  state.summonerSpellsLoading = false;
  f.scheduleCatalogViews(true);
  assert.equal(timers[0].cleared, true);
  assert.equal(frames.length, 1);
  frames.shift()();
  assert.equal(renders, 1, '三个并发目录先后抵达只应触发 1 次全量目录重绘');
});

test('R328 T46 overview-share 按需懒加载模块工作完整且已登记 embedded_assets.go', async () => {
  assert.match(embeddedGo, /web\/overview-share\.js/, 'embedded_assets.go 必须嵌入 web/overview-share.js');
  const html = fs.readFileSync(path.join(WEB, 'index.html'), 'utf8');
  assert.doesNotMatch(html, /overview-share\.js/, 'overview-share.js 不得进入首屏 index.html');

  const dom = new JSDOM('<div id="overview"><section class="summoner-strip">me</section><div class="overview-layout"><div class="match-list"><article class="match-entry">1</article><article class="match-entry">2</article></div><div class="match-pagination">more</div></div></div>');
  try {
    const w = dom.window;
    const saved = [];
    const registered = [];
    w.deepLegendsSections = { register: (name, cb) => registered.push([name, cb]) };
    w.desktopShare = {
      preparePngSave: async name => ({ canceled: false, token: 'tok', directory: '/dir', name }),
      captureAndSavePng: async payload => { saved.push(payload); return { ok: true, pixelWidth: 1488, pixelHeight: 900 }; },
    };
    vm.runInNewContext(shareSource, { window: w, document: w.document, CustomEvent: w.CustomEvent, clearTimeout, setTimeout, Date });
    assert.ok(w.deepLegendsOverviewShare, '模块应注册 deepLegendsOverviewShare');
    assert.equal(registered[0][0], 'overview-share');

    const statuses = [];
    const toasts = [];
    await w.deepLegendsOverviewShare.generate(
      w.document.getElementById('overview'),
      { data: { player: { gameName: 'Fiora' } } },
      {
        state: { overviewShareStatus: 'idle', settings: { matchCount: 1, maskNames: false } },
        privacyName: () => 'masked',
        normalizeMatchCount: n => Number(n) || 1,
        setOverviewShareStatus: s => statuses.push(s),
        resetOverviewShareStatus: () => {},
        showToast: msg => toasts.push(msg),
      },
    );
    assert.deepEqual(statuses, ['choosing', 'rendering', 'success']);
    assert.equal(saved.length, 1);
    assert.match(saved[0].markup, /overview-share-surface/);
    assert.match(saved[0].markup, /DEEP LEGENDS/);
    assert.doesNotMatch(saved[0].markup, /match-pagination/);
    assert.equal((saved[0].markup.match(/match-entry/g) || []).length, 1);
    assert.match(toasts[0], /分享图已保存/);
  } finally {
    dom.window.close();
  }
});

test('R328 T46 gameplay.js 首屏 gzip 净增 <= 0B 且满足 4 KiB 预算余量', () => {
  const gpBytes = zlib.gzipSync(gameplaySource, { level: 1 }).length;
  assert.ok(gpBytes <= 221059, `gameplay.js gzip=${gpBytes} exceeded pre-change baseline 221059`);
});

test('R328 T46 分享图懒加载防重入且失败后下次点击可重试', async () => {
  const dom = new JSDOM('<div id="overview"><button class="overview-share-action is-idle" data-generate-overview-share><span>生成分享图</span></button></div>');
  try {
    const w = dom.window;
    const toasts = [];
    let loadCalls = 0;
    let generateCalls = 0;
    let resolveLoad;
    let rejectLoad;
    let mode = 'hang-then-succeed';
    const state = { overviewShareStatus: 'idle', overviewShareLoading: false, overviewShareResetTimer: 0, settings: { matchCount: 20, maskNames: false } };
    w.deepLegendsSections = {
      load(name) {
        assert.equal(name, 'overview-share');
        loadCalls += 1;
        return new Promise((resolve, reject) => {
          resolveLoad = () => {
            w.deepLegendsOverviewShare = {
              setStatus: (st, s) => { st.overviewShareStatus = s; },
              resetStatus: () => {},
              async generate(_c, _t, deps) {
                generateCalls += 1;
                deps.state.overviewShareStatus = 'success';
                deps.showToast('分享图已保存');
              },
            };
            resolve();
          };
          rejectLoad = err => reject(err);
          if (mode === 'fail-once') reject(new Error('脚本加载失败'));
        });
      },
    };
    const f = compile(gameplaySource, ['generateOverviewShare'], {
      state,
      window: w,
      document: w.document,
      privacyName: () => 'masked',
      normalizeMatchCount: n => Number(n) || 20,
      showToast: msg => toasts.push(msg),
      setTimeout,
      clearTimeout,
    });

    // 1. 懒加载挂起期间双击重入：只触发 1 次 load 与 1 次 generate，不重复弹 toast
    const p1 = f.generateOverviewShare(w.document.getElementById('overview'), { data: {} });
    const p2 = f.generateOverviewShare(w.document.getElementById('overview'), { data: {} });
    assert.equal(state.overviewShareLoading, true, '加载期间应立起防重入守卫');
    assert.equal(loadCalls, 1, '重复点击只允许发起一次模块加载');
    resolveLoad();
    await Promise.all([p1, p2]);
    assert.equal(state.overviewShareLoading, false, '完成后必须释放防重入守卫');
    assert.equal(generateCalls, 1, '重复点击只允许执行一次分享生成');
    assert.deepEqual(toasts, ['分享图已保存']);

    // 2. 首次加载失败 -> 状态落到 error 并弹 toast；再次点击 -> 可重新加载并成功恢复
    delete w.deepLegendsOverviewShare;
    state.overviewShareStatus = 'idle';
    toasts.length = 0;
    loadCalls = 0;
    generateCalls = 0;
    mode = 'fail-once';
    await f.generateOverviewShare(w.document.getElementById('overview'), { data: {} });
    assert.equal(loadCalls, 1);
    assert.equal(state.overviewShareLoading, false, '失败后必须释放防重入守卫');
    assert.equal(state.overviewShareStatus, 'error');
    assert.match(toasts[0], /脚本加载失败/);
    assert.match(w.document.querySelector('[data-generate-overview-share]').textContent, /生成失败/);

    mode = 'hang-then-succeed';
    const retry = f.generateOverviewShare(w.document.getElementById('overview'), { data: {} });
    assert.equal(loadCalls, 2, '加载失败后再次点击必须允许重试');
    resolveLoad();
    await retry;
    assert.equal(generateCalls, 1);
    assert.equal(state.overviewShareStatus, 'success');
    assert.equal(toasts.at(-1), '分享图已保存');
  } finally {
    dom.window.close();
  }
});

test('R328 T46 同 match revision 但后置字段变化时必须重绘卡片不走跳过', () => {
  const dom = new JSDOM('<main><div class="match-list"></div></main>');
  try {
    const document = dom.window.document;
    const list = document.querySelector('.match-list');
    const makeMatch = (overrides = {}, pOverrides = {}) => ({
      gameId: 10,
      queueId: 420,
      revision: 'rev-fixed',
      tagsAvailable: false,
      perkStatsStale: false,
      participants: [{
        participantId: 1,
        playerRef: 'ref-1',
        keyword: '',
        proPlayer: null,
        taggable: false,
        isCurrent: false,
        ...pOverrides,
      }],
      ...overrides,
    });
    const tab = {
      current: true,
      matchFilter: 'all',
      openMatches: new Set(),
      data: { player: { playerRef: 'ref-1' }, matches: [makeMatch()], pagination: {} },
    };
    const f = compile(gameplaySource, ['reconcileFilteredMatchList'], {
      document,
      window: { reportFlowDiagnostic: () => {} },
      filteredMatches: rows => rows,
      bindOverviewContent: () => {},
      bindMatchFilterControls: () => {},
      renderMatchFilters: () => '',
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      boundMatchDOM: () => {},
      renderMatch: m => {
        const p = m.participants[0];
        return `<article class="match-entry" data-match-id="${m.gameId}" data-tags="${m.tagsAvailable}" data-kw="${p.keyword}" data-pro="${p.proPlayer?.playerName || ''}" data-sec="${Boolean(p.proPlayer?.secondary)}" data-taggable="${p.taggable}" data-cur="${p.isCurrent}"></article>`;
      },
    });

    f.reconcileFilteredMatchList(list, tab);
    const cases = [
      ['tagsAvailable', { tagsAvailable: true }, {}, node => assert.equal(node.dataset.tags, 'true')],
      ['keyword', { tagsAvailable: true }, { keyword: 'carry' }, node => assert.equal(node.dataset.kw, 'carry')],
      ['proPlayer', { tagsAvailable: true }, { keyword: 'carry', proPlayer: { teamCode: 'T1', playerName: 'Faker' } }, node => assert.equal(node.dataset.pro, 'Faker')],
      ['proPlayer.secondary', { tagsAvailable: true }, { keyword: 'carry', proPlayer: { teamCode: 'T1', playerName: 'Faker', secondary: true } }, node => assert.equal(node.dataset.sec, 'true')],
      ['taggable', { tagsAvailable: true }, { keyword: 'carry', proPlayer: { teamCode: 'T1', playerName: 'Faker', secondary: true }, taggable: true }, node => assert.equal(node.dataset.taggable, 'true')],
      ['isCurrent', { tagsAvailable: true }, { keyword: 'carry', proPlayer: { teamCode: 'T1', playerName: 'Faker', secondary: true }, taggable: true, isCurrent: true }, node => assert.equal(node.dataset.cur, 'true')],
    ];
    for (const [label, mOver, pOver, check] of cases) {
      const beforeNode = list.children[0];
      tab.data.matches = [makeMatch(mOver, pOver)];
      f.reconcileFilteredMatchList(list, tab);
      assert.notEqual(list.children[0], beforeNode, `${label} 变化即使 revision 相同也必须重绘卡片`);
      check(list.children[0]);
    }
  } finally {
    dom.window.close();
  }
});

test('R328 T46 翻页不吞微批，且局部更新 summoner-strip 同步 _backgroundArt 与好友在局状态', async () => {
  const dom = new JSDOM('<main id="overview"><section class="summoner-strip">旧名字</section><div class="overview-layout"><div class="match-list"></div><div class="match-pagination" data-match-sentinel></div></div></main>', { url: 'http://localhost/' });
  try {
    const document = dom.window.document;
    const container = document.getElementById('overview');
    const list = container.querySelector('.match-list');
    const timers = [];
    let presenceCalls = 0;
    let resolvePage;
    const tab = {
      key: 'self',
      current: true,
      playerRef: 'self_ref',
      label: '旧名字#CN1',
      icon: 1,
      matchFilter: 'all',
      openMatches: new Set(),
      data: {
        player: { playerRef: 'self_ref', gameName: '旧名字', tagLine: 'CN1', displayName: '旧名字', backgroundSource: 'ddragon', backgroundPath: '/old.jpg' },
        matches: [{ gameId: 100, queueId: 420, revision: 'r1', lpPending: true }],
        pagination: { begIndex: 0, count: 1, hasMore: true },
      },
    };
    container._overviewViewTab = tab;
    const state = { status: { connected: true, clientView: { state: 'ready', generation: 1 } }, tabs: [tab], overlay: [], destroyed: false, settings: { matchCount: 20 }, controllers: new Map() };

    const f = compile(gameplaySource, ['loadOverview', 'applyOverviewPlayerIdentity', 'handleOverviewMatches', 'reconcileFilteredMatchList', 'renderFilteredMatchView', 'appendOverviewMatches'], {
      state,
      document,
      window: dom.window,
      connected: () => true,
      tabReady: () => true,
      riotTab: () => false,
      tabGroup: () => 'players',
      tabServerID: () => '',
      historyServiceState: () => null,
      historyRecoveryActive: () => false,
      summonerLabel: s => `${s.gameName || ''}#${s.tagLine || ''}`,
      playerLabel: p => `${p.gameName || ''}#${p.tagLine || ''}`,
      overviewContainer: () => container,
      computeOverviewStreak: () => null,
      syncOverviewStreak: () => {},
      syncOverviewSupplementRefs: () => {},
      rememberTabPlayerRef: () => {},
      showLoadingMoreState: () => {},
      renderPlayerTabs: () => {},
      rerenderTab: () => {},
      updateCareerCards: () => {},
      renderSummonerStrip: data => `<section class="summoner-strip">${data.player.gameName}</section>`,
      bindOverviewContent: () => {},
      bindMatchFilterControls: () => {},
      renderMatchFilters: () => '',
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      boundMatchDOM: () => {},
      observeMatchTierVisibility: () => {},
      matchTierScope: () => 'cn:current:self_ref',
      fitMatchTags: () => {},
      bindMatchSentinel: () => {},
      paginationCopyFor: () => '',
      matchSentinelShouldHide: () => true,
      normalizedPagination: p => ({ begIndex: 1, count: (p.matches || []).length, hasMore: false, nextBegIndex: 2 }),
      filteredMatches: rows => rows,
      renderMatch: m => `<article class="match-entry" data-match-id="${m.gameId}"><span class="result-word">${m.lpDelta != null ? `<b class="lp-delta">+${m.lpDelta} LP</b>` : '<b class="lp-delta is-pending"></b>'}</span></article>`,
      updateFriendPresenceChips: () => { presenceCalls += 1; },
      showToast: msg => { throw new Error(`unexpected toast during append: ${msg}`); },
      AUTO_PAGE_DELAY_MS: 400,
      AUTO_PAGE_MAX_BACKOFF_MS: 8000,
      MAX_BROWSE_MATCHES: 1000,
      api: () => new Promise(resolve => { resolvePage = resolve; }),
      setTimeout: (fn, delay) => { const job = { fn, delay, cleared: false }; timers.push(job); return job; },
      clearTimeout: job => { if (job) job.cleared = true; },
    });

    // 先渲染初始列表（含待补齐 LP）
    f.reconcileFilteredMatchList(list, tab);
    assert.equal(list.querySelector('.lp-delta').textContent, '');

    // 启动翻页 append=true（返回空新增页以覆盖最严苛边界）
    const paging = f.loadOverview(tab, false, true, true);
    // 翻页进行中抵达身份变更与旧对局 LP patch（挂起微批尚未到期）
    f.applyOverviewPlayerIdentity({ gameName: '新名字', tagLine: 'CN1', displayName: '新名字', backgroundSource: 'ddragon', backgroundPath: '/new.jpg' }, true);
    f.handleOverviewMatches({ account: 'self_ref', replace: false, matches: [{ gameId: 100, queueId: 420, revision: 'r1', lpDelta: 25, lpPending: false }] }, true);
    assert.ok(tab._batchTimer, '翻页期间事件应挂起微批');

    // 翻页返回（空页）：不能吞掉挂起的微批，必须刷落新名字、_backgroundArt、presence 与 LP
    resolvePage({ player: tab.data.player, matches: [], pagination: { begIndex: 1, count: 0, hasMore: false } });
    await paging;

    assert.equal(container.querySelector('.summoner-strip').textContent, '新名字', '翻页后必须保留并刷落身份微批');
    assert.match(container._backgroundArt, /\/new\.jpg/, '局部替换 summoner-strip 必须同步更新 _backgroundArt');
    assert.equal(presenceCalls, 1, '局部替换 summoner-strip 必须补调 updateFriendPresenceChips');
    assert.equal(list.querySelector('.lp-delta').textContent, '+25 LP', '翻页后必须保留并刷落 LP patch 微批');
  } finally {
    dom.window.close();
  }
});

test('R328 T46 切号、换版本、断线、关页签与页面隐藏均正确清理定时并在恢复可见时补刷', () => {
  const dom = new JSDOM('<main id="overview"><section class="summoner-strip">初始</section><div class="overview-layout"><div class="match-list"><article class="match-entry" data-match-id="1"></article></div></div></main>', { url: 'http://localhost/' });
  try {
    const document = dom.window.document;
    const container = document.getElementById('overview');
    let hidden = false;
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden });

    const timers = [];
    const frames = [];
    let catalogRenders = 0;
    let filteredRenders = 0;
    let presenceCalls = 0;
    const selfTab = {
      key: 'current',
      current: true,
      region: '',
      serverId: 'HN1',
      group: 'players',
      identity: { playerRef: 'p1', gameName: '旧号', tagLine: '1' },
      data: { player: { playerRef: 'p1', gameName: '旧号', backgroundPath: '/a.jpg' }, matches: [{ gameId: 1 }] },
    };
    const otherTab = { key: 'other', current: false, group: 'players', data: { player: { gameName: '好友' }, matches: [] } };
    const overlayTab = { key: 'ov', overlay: true, data: { player: { gameName: '弹窗' }, matches: [] } };
    container._overviewViewTab = selfTab;

    const state = {
      destroyed: false,
      section: 'overview',
      activeGroup: 'players',
      activeTabs: { players: 'current' },
      tabHistories: { players: [] },
      playerTabOrder: [],
      tabs: [selfTab, otherTab],
      overlay: [overlayTab],
      controllers: new Map(),
      catalogVersion: '16.23.1',
      perksLoading: true,
      itemsLoading: false,
      summonerSpellsLoading: false,
      beacon: { phase: 'None' },
      status: { connected: true, clientView: { state: 'ready', generation: 1 }, serverId: 'HN1', summoner: { playerRef: 'p1' } },
    };

    const f = compile(gameplaySource, ['applyClientViewStatus', 'closePlayerTab', 'overlayBack', 'scheduleOverviewBatch', 'scheduleCatalogViews', 'handleVisibilityChange', 'softResetGameplayState'], {
      state,
      document,
      window: dom.window,
      nodes: { overviewContent: container, playerOverlay: null },
      connected: () => state.status?.clientView?.state === 'ready',
      clientRegion: () => '',
      riotTab: t => Boolean(t?.region === 'kr'),
      tabGroup: t => t.group || 'players',
      activeTab: () => selfTab,
      summonerLabel: s => s.gameName || '',
      overviewContainer: () => container,
      renderSummonerStrip: d => `<section class="summoner-strip">${d.player.gameName}</section>`,
      bindOverviewContent: () => {},
      prepareImages: () => {},
      renderPlayerTabs: () => {},
      renderOverlay: () => {},
      rerenderTab: () => {},
      updateCareerCards: () => {},
      renderFilteredMatchView: () => { filteredRenders += 1; },
      rerenderCatalogViews: () => { catalogRenders += 1; },
      updateFriendPresenceChips: () => { presenceCalls += 1; },
      activateOverviewTabPanel: () => {},
      activateOverviewView: () => {},
      loadOverview: () => {},
      resetTencentTabsAfterDisconnect: () => {},
      resetLiveGameScopedState: () => {},
      updateBeacon: () => {},
      updateDisconnectedPlayerDOM: () => {},
      savePlayerScroll: () => {},
      playerTabOrderIdentity: () => '',
      writeSetting: () => {},
      liveGamePhase: () => false,
      scheduleLiveRefresh: () => {},
      refreshAfterResync: () => {},
      queueLiveEventRefresh: () => {},
      scheduleBeaconPoll: () => {},
      setTimeout: (fn, delay) => { const job = { fn, delay, cleared: false }; timers.push(job); return job; },
      clearTimeout: job => { if (job) job.cleared = true; },
      requestAnimationFrame: fn => { frames.push(fn); return frames.length; },
      cancelAnimationFrame: () => {},
    });

    // 1. 关页签 & 关覆盖层清 _batchTimer
    f.scheduleOverviewBatch(otherTab, 'matches', 't1');
    const otherTimer = otherTab._batchTimer;
    f.closePlayerTab('other');
    assert.equal(otherTimer.cleared, true, '关页签必须清 _batchTimer');
    assert.equal(otherTab._batchTimer, 0);

    f.scheduleOverviewBatch(overlayTab, 'matches', 't2');
    const ovTimer = overlayTab._batchTimer;
    f.overlayBack();
    assert.equal(ovTimer.cleared, true, '关闭覆盖层必须清 _batchTimer');
    assert.equal(overlayTab._batchTimer, 0);

    // 2. 页面隐藏：清 _batchTimer（保留 _batchKinds）与 catalogCoalesceTimer（记待刷）；恢复可见时补刷
    selfTab.data.player.gameName = '隐藏前改名';
    f.scheduleOverviewBatch(selfTab, 'identity', 'vis');
    f.scheduleOverviewBatch(selfTab, 'matches', 'vis');
    f.scheduleCatalogViews(true);
    const batchBeforeHide = selfTab._batchTimer;
    const catBeforeHide = state.catalogCoalesceTimer;
    assert.ok(batchBeforeHide && catBeforeHide);

    hidden = true;
    f.handleVisibilityChange();
    assert.equal(batchBeforeHide.cleared, true, '页面隐藏必须清 _batchTimer');
    assert.equal(selfTab._batchTimer, 0);
    assert.equal(catBeforeHide.cleared, true, '页面隐藏必须清 catalogCoalesceTimer');
    assert.equal(state.catalogCoalesceTimer, 0);
    assert.equal(filteredRenders, 0, '隐藏态不得渲染');
    assert.equal(catalogRenders, 0, '隐藏态不得触发 catalog 重绘');

    hidden = false;
    state.perksLoading = false;
    f.handleVisibilityChange();
    assert.equal(container.querySelector('.summoner-strip').textContent, '隐藏前改名', '恢复可见后必须补刷挂起的 identity');
    assert.equal(filteredRenders, 1, '恢复可见后必须补刷挂起的 matches');
    assert.equal(presenceCalls, 1, '恢复可见补刷 strip 同步更新好友在局状态');
    while (frames.length) frames.shift()();
    assert.equal(catalogRenders, 1, '恢复可见后必须补刷挂起的 catalog 重绘');

    // 3. 切号清 _batchTimer，换版本清 catalogCoalesceTimer
    state.perksLoading = true;
    f.scheduleOverviewBatch(selfTab, 'matches', 'switch');
    f.scheduleCatalogViews(true);
    const batchBeforeSwitch = selfTab._batchTimer;
    const catBeforeVersion = state.catalogCoalesceTimer;
    f.applyClientViewStatus({
      connected: true,
      clientView: { state: 'ready', generation: 2 },
      clientVersion: '16.24.1',
      serverId: 'HN1',
      summoner: { playerRef: 'p2', gameName: '新号', tagLine: '2' },
    });
    assert.equal(batchBeforeSwitch.cleared, true, '切号必须清 _batchTimer');
    assert.equal(selfTab._batchTimer, 0);
    assert.equal(catBeforeVersion.cleared, true, '换版本必须清 catalogCoalesceTimer');
    assert.equal(state.catalogCoalesceTimer, 0);

    // 4. 断线清 catalogCoalesceTimer，并清理被移除国服 overlay 的 _batchTimer/_batchKinds 且置 closed=true（保留外服 overlay）
    const cnOverlay = { key: 'ov-cn', overlay: true, region: '', data: { player: { gameName: '国服弹窗' }, matches: [] } };
    const krOverlay = { key: 'ov-kr', overlay: true, region: 'kr', data: { player: { gameName: '韩服弹窗' }, matches: [] } };
    state.overlay = [cnOverlay, krOverlay];
    f.scheduleOverviewBatch(cnOverlay, 'matches', 'disc-cn');
    f.scheduleOverviewBatch(krOverlay, 'matches', 'disc-kr');
    const cnOvTimer = cnOverlay._batchTimer;
    const krOvTimer = krOverlay._batchTimer;
    assert.ok(cnOvTimer && krOvTimer);
    state.perksLoading = true;
    f.scheduleCatalogViews(true);
    const catBeforeDisconnect = state.catalogCoalesceTimer;
    assert.ok(catBeforeDisconnect);
    f.applyClientViewStatus({ connected: false, clientView: { state: 'no-client', generation: 3 } });
    assert.equal(catBeforeDisconnect.cleared, true, '断线必须清 catalogCoalesceTimer');
    assert.equal(state.catalogCoalesceTimer, 0);
    assert.equal(cnOverlay.closed, true, '断线移除国服 overlay 必须置 closed=true');
    assert.equal(cnOvTimer.cleared, true, '断线移除国服 overlay 必须清 _batchTimer');
    assert.equal(cnOverlay._batchTimer, 0);
    assert.equal(cnOverlay._batchKinds.size, 0, '断线移除国服 overlay 必须清空 _batchKinds');
    assert.deepEqual(state.overlay, [krOverlay], '断线仅保留外服 overlay');
    assert.notEqual(krOverlay.closed, true, '外服 overlay 不得被误关闭');
    assert.equal(krOvTimer.cleared, false, '外服 overlay 定时器不得被误清');

    // 5. softResetGameplayState 清理所有页签/overlay 的 _batchTimer/_batchKinds 与 catalogCoalesceTimer
    f.scheduleOverviewBatch(selfTab, 'matches', 'soft');
    state.perksLoading = true;
    f.scheduleCatalogViews(true);
    const softSelfTimer = selfTab._batchTimer;
    const softCatTimer = state.catalogCoalesceTimer;
    assert.ok(softSelfTimer && softCatTimer);
    f.softResetGameplayState();
    assert.equal(softSelfTimer.cleared, true, 'softResetGameplayState 必须清 tab._batchTimer');
    assert.equal(selfTab._batchTimer, 0);
    assert.equal(selfTab._batchKinds.size, 0);
    assert.equal(krOvTimer.cleared, true, 'softResetGameplayState 必须清 overlay._batchTimer');
    assert.equal(krOverlay._batchTimer, 0);
    assert.equal(softCatTimer.cleared, true, 'softResetGameplayState 必须清 catalogCoalesceTimer');
    assert.equal(state.catalogCoalesceTimer, 0);
    assert.equal(state.catalogRenderDeferred, false);
  } finally {
    dom.window.close();
  }
});

test('R328 T46 页面隐藏态空页翻页不提前覆写 list._matchData，恢复可见后非 LP 卡片更新必须重绘', async () => {
  const dom = new JSDOM('<main id="overview"><section class="summoner-strip">初始</section><div class="overview-layout"><div class="match-list"></div><div class="match-pagination" data-match-sentinel></div></div></main>', { url: 'http://localhost/' });
  try {
    const document = dom.window.document;
    const container = document.getElementById('overview');
    const list = container.querySelector('.match-list');
    let hidden = false;
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden });

    const timers = [];
    let resolvePage;
    const makeMatch = (overrides = {}, pOverrides = {}) => ({
      gameId: 100,
      queueId: 420,
      revision: 'rev-1',
      tagsAvailable: false,
      participants: [{
        participantId: 1,
        playerRef: 'self_ref',
        keyword: '',
        proPlayer: null,
        taggable: false,
        isCurrent: true,
        ...pOverrides,
      }],
      ...overrides,
    });
    const initialMatch = makeMatch();
    const tab = {
      key: 'self',
      current: true,
      playerRef: 'self_ref',
      label: '玩家#CN1',
      icon: 1,
      matchFilter: 'all',
      openMatches: new Set(),
      data: {
        player: { playerRef: 'self_ref', gameName: '玩家', tagLine: 'CN1', displayName: '玩家' },
        matches: [initialMatch],
        pagination: { begIndex: 0, count: 1, hasMore: true },
      },
    };
    container._overviewViewTab = tab;
    const state = {
      destroyed: false,
      pageHidden: false,
      beacon: { phase: 'None' },
      status: { connected: true, clientView: { state: 'ready', generation: 1 } },
      tabs: [tab],
      overlay: [],
      settings: { matchCount: 20 },
      controllers: new Map(),
    };

    const f = compile(gameplaySource, ['loadOverview', 'handleOverviewMatches', 'reconcileFilteredMatchList', 'renderFilteredMatchView', 'appendOverviewMatches', 'handleVisibilityChange'], {
      state,
      document,
      window: dom.window,
      connected: () => true,
      tabReady: () => true,
      riotTab: () => false,
      tabGroup: () => 'players',
      tabServerID: () => '',
      historyServiceState: () => null,
      historyRecoveryActive: () => false,
      playerLabel: p => `${p.gameName || ''}#${p.tagLine || ''}`,
      overviewContainer: () => container,
      computeOverviewStreak: () => null,
      syncOverviewStreak: () => {},
      syncOverviewSupplementRefs: () => {},
      rememberTabPlayerRef: () => {},
      showLoadingMoreState: () => {},
      renderPlayerTabs: () => {},
      rerenderTab: () => {},
      updateCareerCards: () => {},
      renderSummonerStrip: d => `<section class="summoner-strip">${d.player.gameName}</section>`,
      bindOverviewContent: () => {},
      bindMatchFilterControls: () => {},
      renderMatchFilters: () => '',
      applyRenderedMetricStyles: () => {},
      prepareImages: () => {},
      boundMatchDOM: () => {},
      observeMatchTierVisibility: () => {},
      matchTierScope: () => 'cn:current:self_ref',
      fitMatchTags: () => {},
      bindMatchSentinel: () => {},
      paginationCopyFor: () => '',
      matchSentinelShouldHide: () => true,
      normalizedPagination: p => ({ begIndex: 1, count: (p.matches || []).length, hasMore: false, nextBegIndex: 2 }),
      filteredMatches: rows => rows,
      renderMatch: m => {
        const p = m.participants[0];
        return `<article class="match-entry" data-match-id="${m.gameId}" data-tags="${m.tagsAvailable}" data-kw="${p.keyword}" data-pro="${p.proPlayer?.playerName || ''}"></article>`;
      },
      liveGamePhase: () => false,
      scheduleLiveRefresh: () => {},
      refreshAfterResync: () => {},
      queueLiveEventRefresh: () => {},
      scheduleBeaconPoll: () => {},
      showToast: msg => { throw new Error(`unexpected toast: ${msg}`); },
      AUTO_PAGE_DELAY_MS: 400,
      AUTO_PAGE_MAX_BACKOFF_MS: 8000,
      MAX_BROWSE_MATCHES: 1000,
      api: () => new Promise(resolve => { resolvePage = resolve; }),
      setTimeout: (fn, delay) => { const job = { fn, delay, cleared: false }; timers.push(job); return job; },
      clearTimeout: job => { if (job) job.cleared = true; },
    });

    // 1. 初始渲染卡片（keyword=""、tagsAvailable=false）
    f.reconcileFilteredMatchList(list, tab);
    const oldNode = list.children[0];
    assert.equal(oldNode.dataset.kw, '');
    assert.equal(oldNode.dataset.tags, 'false');
    assert.equal(list._matchData.get('100'), initialMatch);

    // 2. 切入页面隐藏态并发起翻页
    hidden = true;
    f.handleVisibilityChange();
    assert.equal(state.pageHidden, true);
    const paging = f.loadOverview(tab, false, true, true);

    // 3. 翻页期间抵达含非 LP 变更的 overview-matches（挂起微批被隐藏态延后）
    const updatedMatch = makeMatch(
      { revision: 'rev-2', tagsAvailable: true },
      { keyword: 'carry', proPlayer: { teamCode: 'T1', playerName: 'Faker' } },
    );
    f.handleOverviewMatches({ account: 'self_ref', replace: false, matches: [updatedMatch] }, true);

    // 4. 翻页返回空新增页：不得提前把 list._matchData 覆写成 updatedMatch
    resolvePage({ player: tab.data.player, matches: [], pagination: { begIndex: 1, count: 0, hasMore: false } });
    await paging;
    assert.equal(tab._batchKinds?.has('matches'), true, '隐藏态翻页结束后 matches 微批必须保留待恢复补刷');
    assert.equal(list._matchData.get('100'), initialMatch, '隐藏态空页翻页不得提前覆写 list._matchData');
    assert.equal(list.children[0], oldNode, '隐藏态期间卡片 DOM 尚未重绘');

    // 5. 页面恢复可见：补刷 reconcileFilteredMatchList 必须重绘卡片并落到最新非 LP 字段
    hidden = false;
    f.handleVisibilityChange();
    assert.notEqual(list.children[0], oldNode, '恢复可见后必须重绘被延后的卡片更新');
    assert.equal(list.children[0].dataset.tags, 'true');
    assert.equal(list.children[0].dataset.kw, 'carry');
    assert.equal(list.children[0].dataset.pro, 'Faker');
  } finally {
    dom.window.close();
  }
});
