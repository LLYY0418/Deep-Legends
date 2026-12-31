'use strict';
// Legacy function-extraction fixtures test rich markup synchronously. Join the
// real moved bodies here, not in initial production assets; dedicated deferred
// tests separately execute the real asynchronous loader and recovery path.
const fs=require('node:fs'),path=require('node:path');
const rich=fs.readFileSync(path.join(__dirname,'match-details.js'),'utf8');
const history=fs.readFileSync(path.join(__dirname,'history-filters.js'),'utf8'),live=fs.readFileSync(path.join(__dirname,'live-arena.js'),'utf8');
const historyNames=['ensureHistoryFilterSearch','advancedHistoryState','advancedHistoryHasMore','loadAdvancedHistory','advancedFilterContext'],liveNames=['renderLivePlayer','renderLiveInsights','liveConfidenceText','liveEvidenceSuffix','renderLiveARAMKitCombos','renderLiveRecentPositions'];
const specialist=fs.readFileSync(path.join(__dirname,'live-specialist-runes.js'),'utf8');
const names=['renderBuildPlayers','renderBuildAugments','renderBuild','bindRuneEffectLinks','recordBuildSpellShape','matchTableRows','matchTableShell','renderMatchOverview','renderArenaMatchOverview','isARAMRelatedMatch','teamAnalysisMetricsFor','teamAnalysisMembers','teamAnalysisMetricValue','teamAnalysisMetricLabel','renderTeamAnalysis','renderItemRoute','skillPrioritySummary','renderSkillOrder','perkEffectLines','selectedRuneEffects','runeEffectTotals','renderRuneYield','renderRuneEffects'];
const cache=new Map();
// 直接提取函数体而不触发 join 递归，省去未命中路径中对整份源码的 replaceAll 拷贝。
function extract_direct(text, name) {
 let start = text.indexOf(`function ${name}(`);
 if (start < 0) throw Error(`Missing function ${name}`);
 if (text.slice(start - 6, start) === 'async ') start -= 6;
 const body = text.indexOf(') {', start) + 2;
 let depth = 0, quote = '', escaped = false;
 for (let i = body; i < text.length; i++) {
  const c = text[i];
  if (quote) { if (escaped) escaped = false; else if (c === '\\') escaped = true; else if (c === quote) quote = ''; continue; }
  if (c === '"' || c === "'" || c === '`') { quote = c; continue; }
  if (c === '{') depth++;
  if (c === '}' && --depth === 0) return text.slice(start, i + 1);
 }
 throw Error(`Unbalanced function ${name}`);
}
// 固定延迟模块的函数体只提取一次，避免因 r188 8 槽缓存淘汰导致重复解析。
const deferred_body_cache = new Map();
function deferred_body(text, name) {
 let map = deferred_body_cache.get(text);
 if (!map) deferred_body_cache.set(text, map = new Map());
 if (!map.has(name)) map.set(name, extract_direct(text, name));
 return map.get(name);
}
function join(source){
 if(cache.has(source))return cache.get(source);const original=source;
 if(source.includes('T24 deferred specialist request')) {
  const bridge=extract_direct(source,'ensureSpecialistRunes');
  source=source.replace(bridge,deferred_body(specialist,'ensureSpecialistRunes'));
 }
 if(source.includes('T30 deferred pro runes request')) {
  const bridge=extract_direct(source,'ensureProRunes');
  source=source.replace(bridge,deferred_body(specialist,'ensureProRunes'));
 }
 for(const [text,group,label]of [[history,historyNames,'history'],[live,liveNames,'live']])for(const name of group){if(source.includes(`R309 deferred ${label} renderer: ${name}`)){const old=extract_direct(source,name);source=source.replace(old,deferred_body(text,name));}}
 const appended=[];
 for(const name of names){const body=deferred_body(rich,name);if(source.includes(`function ${name}(`)){const old=extract_direct(source,name);if(old.includes('R277 deferred detail renderer:'))source=source.replace(old,body);}else appended.push(body);}
 if(appended.length){const joined_tail=appended.join('\n');if(/\}\)\(\);\s*$/.test(source))source=source.replace(/\}\)\(\);\s*$/,joined_tail+'\n})();');else source+='\n'+joined_tail;}
 if(cache.size>=8)cache.delete(cache.keys().next().value);cache.set(original,source);return source;
}
module.exports={join};
