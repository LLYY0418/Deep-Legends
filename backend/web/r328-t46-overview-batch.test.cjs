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
