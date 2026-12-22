'use strict';
// Focused legacy harnesses need the actual platform helpers introduced by R220.
const {extract} = require('./r188-harness.cjs');
const prelude_helper_names = ['casualOverview','retainArenaBravery','liveBraveryPortrait','setRefreshBusy','resetCareerState','sidebarConstraint','finishOverviewLoad','collectionRenderSignature','collectionIsRendered','renderRankMilestones','probeOverviewHead','retryHistoryRegion','handleHistoryServiceRecovered','renderCareerPendingMarkup','ensureScoreDetails','bindScoreDetails','scoreChip','readMatchScores','resolveOverviewFrame','reportClientView','boundMatchDOM','scheduleQuotaCountdown','scorePlacementChip','scoreRankChip','ordinalLabel','requestOverviewWithReferenceRetry','lootPendingAccount','scheduleQuotaRetry','historyRecoveryActive','cancelHistoryRecovery','serviceOutageIcon','historyServiceState','renderHistoryServiceStatus','historyStatsPending','championStatsPending','riotTab','savePlayerScroll','relaySlowState','renderRelaySlowNotice','retryCollectionAfterConnection','scheduleHistoryServerRetry','visiblePlayerTabs','scheduleCatalogViews','resetPlayerHistoryConditions','cancelAdvancedMatchSearch','overviewDetailArrow','maskedPlayerName','playerLabel','recordBuildPlayerSelection','resetBuildPlayerSelection','disposeMatchRowHeight','observeMatchRowHeight','selfTabReady','updateClientView','applyClientViewStatus','acceptClientView','renderClientConnection','riotRegion','clientRegion','isRiotSearchRegion','practicePlayerPosition','livePositionValue','livePositionDisplay'];
const prelude_cache = new Map();
function prelude(source, dependencies = {}) {
  // 按 source 缓存常量匹配、r307 状态标记与可用 helper 列表，避免每次调用重复扫描源码。
  let cached = prelude_cache.get(source);
  if (!cached) {
    if (prelude_cache.size >= 8) prelude_cache.delete(prelude_cache.keys().next().value);
    cached = {
      constants: ['RIOT_REGIONS','RIOT_REGION_LABELS'].map(name => source.match(new RegExp(`const ${name} = [^\\n]+`))?.[0] || '').join('\n'),
      available_helpers: prelude_helper_names.filter(name => source.includes(`function ${name}(`)),
      has_r307_state: source.includes('let mayhemHeroRankings ='),
      cn_server_labels: source.match(/const CN_SERVER_LABELS = Object.freeze\(\{[\s\S]*?\}\);/)?.[0] || '',
    };
    prelude_cache.set(source, cached);
  }
  const helpers = cached.available_helpers.filter(name => !dependencies[name]).map(name => extract(source, name)).join('\n');
  const r307State = cached.has_r307_state ? ['mayhemHeroRankings','mayhemHeroRankingsFlight','mayhemHeroRankingsRetryAt'].filter(name=>!(name in dependencies)).map(name=>`let ${name} = ${name==='mayhemHeroRankings'?'new Map()':name==='mayhemHeroRankingsRetryAt'?'0':'null'};`).join('\n') : '';
  return r307State+'\n'+cached.constants+'\n'+(!dependencies.CN_SERVER_LABELS && cached.cn_server_labels || '')+'\nlet sidebarOverride=null; let multikillGradientSeq = 0; let searchClientPlatform = "",searchClientReady=false,searchClientServer="",searchClientIdentity="";\n'+helpers+'\n';
}
module.exports={prelude};
