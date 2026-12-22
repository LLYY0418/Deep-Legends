'use strict';
const fs = require('node:fs');
const path = require('node:path');
const web = __dirname;
// Only immutable source text is shared. Mutants use their full final source as
// the key; compile() still instantiates fresh closures with each test's state.
const extractedSources = new Map();
function read(name, directory = web) { const source=fs.readFileSync(path.join(directory,name),'utf8');return name==='gameplay.js'?require('./r277-deferred-fixture.cjs').join(source):source; }
function extract(source, name) {
  // 先按原始 source 命中缓存，避免每次调用都对约 1MB 源码做三次全量 includes 扫描。
  const raw_source = source;
  const cached_functions = extractedSources.get(raw_source);
  if (cached_functions && cached_functions.has(name)) return cached_functions.get(name);
  let target_source = raw_source;
  if (target_source.includes('R277 deferred detail renderer: ' + name) || target_source.includes('R309 deferred history renderer: ' + name) || target_source.includes('R309 deferred live renderer: ' + name)) {
    target_source = require('./r277-deferred-fixture.cjs').join(target_source);
  }
  const target_cached = target_source !== raw_source ? extractedSources.get(target_source) : null;
  let body_text;
  if (target_cached && target_cached.has(name)) {
    body_text = target_cached.get(name);
  } else {
    let start = target_source.indexOf(`function ${name}(`);
    if (start < 0) throw Error(`Missing function ${name}`);
    if (target_source.slice(start - 6, start) === 'async ') start -= 6;
    const body = target_source.indexOf(') {', start) + 2;
    let depth = 0, quote = '', escaped = false;
    for (let i = body; i < target_source.length; i++) {
      const c = target_source[i];
      if (quote) { if (escaped) escaped = false; else if (c === '\\') escaped = true; else if (c === quote) quote = ''; continue; }
      if (c === '"' || c === "'" || c === '`') { quote = c; continue; }
      if (c === '{') depth++;
      if (c === '}' && --depth === 0) {
        body_text = target_source.slice(start, i + 1);
        break;
      }
    }
    if (body_text === undefined) throw Error(`Unbalanced function ${name}`);
  }
  let functions = extractedSources.get(raw_source);
  if (!functions) {
    if (extractedSources.size >= 8) extractedSources.delete(extractedSources.keys().next().value);
    extractedSources.set(raw_source, functions = new Map());
  }
  functions.set(name, body_text);
  if (target_cached) target_cached.set(name, body_text);
  return body_text;
}
function compile(source, names, dependencies = {}) {
  dependencies=require("./r211-harness-support.cjs").environment(dependencies);
  names = require("./r211-harness-support.cjs").expand(source,names,dependencies);
  for (const name of ['scorePlacementChip','scoreRankChip','ordinalLabel','renderOverviewPendingPage','matchesPending','renderPendingMatches','reportDeferredMatchesCard','syncCollectionSession','requestOverviewWithReferenceRetry']) {
    if (!names.includes(name) && !dependencies[name] && source.includes(`function ${name}(`) && names.some(n => extract(source,n).includes(`${name}(`))) names.push(name);
  }
  dependencies = { state:{}, recordLiveRecommendationRender: () => {}, ensureLiveRecommendationForRender: () => {}, ...dependencies };
  return Function(...Object.keys(dependencies), require('./r220-harness-support.cjs').prelude(source,{...dependencies,...Object.fromEntries(names.map(name=>[name,true]))}) + names.map(name => extract(source, name)).join('\n') + `\nreturn {${names.join(',')}};`)(...Object.values(dependencies));
}
const escapeHTML = value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('"', '&quot;').replaceAll('<', '&lt;').replaceAll('>', '&gt;');
function fixture({directory = web, gameplaySource, active = 'runes', locked = false, pending = false, notice = ''} = {}) {
  const source = gameplaySource || read('gameplay.js', directory);
  const data = {phase: 'ChampSelect', available: true, queueId: 440, gameId: 188, champSelectNotice: notice, players: [
    {isCurrent: true, teamId: 100, position: 'mid', championId: locked ? 69 : 0, championPickIntent: 69, championLocked: locked},
    {teamId: 200, position: 'mid', championId: 103, championName: '阿狸', championLocked: true},
  ]};
  const state = {settings: {maskNames: false}, recommendationTab: active, laneMatchupCandidates: new Map(), laneMatchupPairs: new Map()};
  const events = [];
  const names = ['laneMatchupEnemies', 'laneMatchupInference', 'laneMatchupContext', 'laneMatchupOwnChampionId', 'laneMatchupOwnLocked', 'laneMatchupTier', 'laneMatchupCandidateKey', 'laneMatchupPairKey', 'recordLaneMatchupCardDiagnostic', 'renderLaneMatchupCard', 'renderRecommendationArea', 'livePremadeRoster', 'renderLivePremadeTag', 'liveDisplayedChampionId', 'maskedPlayerName'];
  const iconFigure = (_kind, id, name) => `<span class="game-icon"><img width="22" height="22" src="/fixture-icon/${id}" alt="${escapeHTML(name)}"></span>`;
  const deps = {state, escapeHTML, iconFigure, rate: value => `${Number(value).toFixed(1)}%`, LIVE_PREMADE_MIN_SHARED_GAMES: 5,
    liveRecommendationTier: () => 'emerald_plus', livePositionValue: value => value || '',
    playerLabel: player => player.gameName + (player.tagLine ? '#' + player.tagLine : ''),
    proxyAsset: value => `/api/image?path=${encodeURIComponent(value)}`, assetPath: (kind, id) => `${kind}/${id}`,
    recordItemSetClientDiagnostic: (event, reason, fields) => events.push({event, reason, ...fields}),
    liveRecommendationTarget: () => ({championId: 69, key: 'self'}), liveRecommendationsFor: () => ({}), liveAugmentRecommendationSource: () => '',
    recommendationCapabilities: () => ({hasRunes: true, hasAugments: false}), recommendationTabSpecs: () => [['runes', '符文'], ['build', '出装'], ['insight', '详情']],
    recommendationActiveTab: () => state.recommendationTab, selectedRuneRecommendation: () => null, recommendationPanelBusy: () => false,
    renderLiveInsights: () => '<div class="live-player-list"></div>', renderChampionRecommendationHeader: () => '', renderRuneRecommendations: () => '',
    renderBuildRecommendation: () => '', renderRecommendationDataNotices: () => '', recommendationEmptyPanel: () => '',
  };
  const functions = compile(source, names, deps);
  const context = functions.laneMatchupContext(data);
  const pair = {status: pending ? 'pending' : 'succeeded', data: pending ? null : {winRate: 47.6}};
  const candidates = {rows: [
    {championId: 61, name: '奥莉安娜', winRate: 47.9}, {championId: 7, name: '乐芙兰', winRate: 46.7},
    {championId: 112, name: '维克托', winRate: 48.2}, {championId: 134, name: '辛德拉', winRate: 48.9},
  ]};
  state.laneMatchupPairs.set(functions.laneMatchupPairKey(data, context), pair);
  state.laneMatchupCandidates.set(functions.laneMatchupCandidateKey(context), pending ? {rows: []} : candidates);
  return {source, data, state, pair, candidates, events, ...functions};
}
function visibleCareerText(html) {
  const {JSDOM}=require('../../desktop/node_modules/jsdom'),dom=new JSDOM(html);
  dom.window.document.querySelectorAll('.career-pending[aria-hidden="true"],.is-career-pending>header>:not(h3)').forEach(n=>n.remove());
  const text=dom.window.document.body.textContent;dom.window.close();return text;
}
module.exports = {read, extract, compile, escapeHTML, fixture, visibleCareerText};
