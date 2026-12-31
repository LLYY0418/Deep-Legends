'use strict';
// Focused legacy harnesses compile the production dependencies introduced by R211.
// Respect injected dependencies; do not replace behavior with test-only stubs.
const expandedSources = new Map();
const helper_names = ['flushOverviewBatch','scheduleOverviewBatch','specialistRuneTargetFlightActive','specialistRuneFlightActive','syncRecentHeadingTypography','reportRankRecordState','acceptRankRecords','ensureRankRecordFill','prepareImages','advancedHistoryState','advancedHistoryHasMore','loadAdvancedHistory','filteredMatches','advancedFilterContext','syncChampionViewport','closeMayhemTierDialog','restoreMatchScrollTop','matchScrollRoot','matchRenderWindow','loadNextMatchWindow','revealLoadedMatchWindow','renderLiveARAMKitCombos','renderMayhemHeroBadge','ensureMayhemHeroRankings','championDisplayName','mergeChampSelectFields','ensureFastClientRecommendation','noteChampSelectReady','noteChampSelectLatency','ensureHistoryFilterSearch','renderRuneSpellIcons','renderProSkillOrder','liveClientPositionsPending','champSelectEnemyPlaceholder','readSetting','applySidebar','preference','savePreference','liveTagVisible','privacyName','renderCollectionCounts','bindOverviewSubpageLinks','reportMatchFilterView','mergeMatchLP','matchContentVersion','renderLPChip','patchLPChip','retainFallbackFilterMatches','runPrestigeTasks','buildSubject','casualOverview','updateCareerCards','renderCollectionSkeleton','retainArenaBravery','liveBraveryPortrait','setRefreshBusy','resetCareerState','sidebarConstraint','cancelOverviewProgress','renderPendingMatchFilters','tabServerTitle','tabServerLabel','tabServerID','renderSummonerStrip','renderOverviewStreak','summonerRegionChip','summonerProChip','renderSummonerHighlights','highestCurrentRank','iconFigure','maskedProfileIcon','renderCareerSections','careerSectionEntries','rankedQueueData','rankedQueueSwitcher','rankedQueueLabel','rankedQueueNoun','isMayhemQueueId','finishOverviewLoad','renderCareerPendingMarkup','ensureScoreDetails','bindScoreDetails','scoreChip','readMatchScores','resolveOverviewFrame','reportClientView','boundMatchDOM','scheduleQuotaCountdown','scorePlacementChip','scoreRankChip','ordinalLabel','renderOverviewPendingPage','requestOverviewWithReferenceRetry','lootPendingAccount','recordTimelineClient','matchesPending','renderPendingMatches','reportDeferredMatchesCard','syncCollectionSession','scheduleQuotaRetry','historyRecoveryActive','cancelHistoryRecovery','historyServiceState','renderHistoryServiceStatus','historyStatsPending','serviceOutageIcon','riotTab','riotRegion','visiblePlayerTabs','savePlayerScroll','relaySlowState','renderRelaySlowNotice','retryCollectionAfterConnection','scheduleHistoryServerRetry','applyRenderedMetricStyles','scheduleCatalogViews','resetPlayerHistoryConditions','cancelAdvancedMatchSearch','disposeMatchRowHeight','observeMatchRowHeight','updateClientView','applyClientViewStatus','acceptClientView','renderClientConnection','selfTabReady','renderSeasonDataNote','renderRankWindowNote','bindSeasonDataNotes','syncOverviewStreak','bindMayhemRatingControls','mergeCurrentHistoryHead','updateMayhemRatingPopover','mayhemRatingStatus','renderRankMMRPopover','arenaPlacementResult','matchDataTags','fitMatchTags','stashMatchFilterDOM','restoreMatchFilterDOM','refreshMatchFilterHead','overviewDetailArrow','championTableQueueTabs','maskedPlayerName','playerLabel','recordBuildPlayerSelection','resetBuildPlayerSelection','overviewRenderCacheFields', 'resetOverviewRenderCache', 'reportOverviewCardReady', 'copySummonerText', 'masteryMarkProgress', 'masteryGradeBoxes', 'computeOverviewStreak', 'renderOverviewStreak', 'bindSummonerCopy', 'reportDirtyOverview', 'matchSubject', 'readMatchScores', 'championTableNumber', 'championTableSortedRows', 'renderChampionTable', 'bindChampionTable', 'renderMatchTags', 'renderMultiKillTag', 'matchKeywordMetadata', 'matchTimelineKey', 'hydrateVisibleMatchTags', 'matchTagsBackgroundAllowed', 'matchTierScrollRoot', 'matchTierNodeIsVisible', 'initial_match_hydrate_limit', 'render_virtual_match_entry', 'hydrate_virtual_matches', 'schedule_player_tab_scroll_controls', 'updatePlayerTabScrollControls', 'matchResultKind', 'sync_shell_element_attributes'];
// 预计算每个 helper 是否纯 \w 标识符，非纯 \w（如含 $）回退原边界正则。
const helper_specs = helper_names.map(name => ({
  name,
  is_word: /^\w+$/.test(name),
  pattern: /^\w+$/.test(name) ? null : new RegExp(`\\b${name}\\b`),
}));
function expand(source, names, dependencies = {}) {
  const result = [...names];
  let source_entry = expandedSources.get(source);
  if (!source_entry) {
    if (expandedSources.size >= 8) expandedSources.delete(expandedSources.keys().next().value);
    // 按 source 缓存存在的 helper 列表与函数体分词结果，避免重复扫描整份源码。
    const available_helpers = helper_specs.filter(spec => source.includes(`function ${spec.name}(`));
    source_entry = {
      variants: new Map(),
      available_helpers,
      has_non_word_helper: available_helpers.some(spec => !spec.is_word),
      token_cache: new Map(),
    };
    expandedSources.set(source, source_entry);
  }
  const { variants, available_helpers, has_non_word_helper, token_cache } = source_entry;
  const key = JSON.stringify([names, helper_names.filter(name => dependencies[name])]);
  if (variants.has(key)) return [...variants.get(key)];
  const {extract} = require('./r188-harness.cjs');
  const result_set = new Set(result);
  const token_set = new Set();
  const bodies_parts = has_non_word_helper ? [] : null;
  let processed_count = 0;
  for (let changed = true; changed;) {
    changed = false;
    // 每轮仅对新加入的函数体增量提取 token，保持「每轮 bodies 只算一次」的顺序语义。
    for (let i = processed_count; i < result.length; i++) {
      const fn_name = result[i];
      let fn_tokens = token_cache.get(fn_name);
      if (!fn_tokens) {
        const body = extract(source, fn_name);
        fn_tokens = body.match(/\w+/g) || [];
        token_cache.set(fn_name, fn_tokens);
        if (bodies_parts) bodies_parts.push(body);
      } else if (bodies_parts) {
        bodies_parts.push(extract(source, fn_name));
      }
      for (let j = 0; j < fn_tokens.length; j++) token_set.add(fn_tokens[j]);
    }
    processed_count = result.length;
    const bodies_text = bodies_parts ? bodies_parts.join('\n') : '';
    for (const spec of available_helpers) {
      const helper = spec.name;
      if (!result_set.has(helper) && !dependencies[helper] && (spec.is_word ? token_set.has(helper) : spec.pattern.test(bodies_text))) {
        result.push(helper);
        result_set.add(helper);
        changed = true;
      }
    }
  }
  if (variants.size >= 64) variants.delete(variants.keys().next().value);
  variants.set(key, [...result]);
  return result;
}
function environment(dependencies={}) {
 const window=dependencies.window || dependencies.document?.defaultView || new EventTarget();
 const events=new EventTarget();
 for(const name of ['addEventListener','removeEventListener','dispatchEvent']) if(typeof window[name]!=='function')window[name]=events[name].bind(events);
 window.deepLegendsPrivacy ||= require('./privacy.js');
 window.Event ||= Event;
 return {liveRecommendationsFor:()=>null,CustomEvent:window.CustomEvent || CustomEvent,...dependencies,window};
}
module.exports = {expand,environment};
