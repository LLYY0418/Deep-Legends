'use strict';
// R326 T22：选人洞察（C2）失败/成功埋点必须穿过 runtime.js 传输白名单真正落到 POST body。
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const runtimeSource = fs.readFileSync(path.join(__dirname, 'runtime.js'), 'utf8');
const flush = () => new Promise((resolve) => setImmediate(resolve));

function transportHarness(source) {
  const posts = [];
  const context = {
    Date: { now: () => 100000 },
    setTimeout: () => 1,
    clearTimeout: () => {},
    window: {},
    AbortController,
    document: { hidden: false },
    state: { section: 'live' },
    connected: () => true,
    fetch: async (url, options) => { posts.push({ url, body: JSON.parse(options.body) }); return { status: 204 }; },
  };
  vm.runInNewContext(source, context);
  return { posts, context };
}

test('R326 T22：mayhem_champ_select_client 失败与成功埋点穿过 runtime.js 白名单，且不带阵容或路径', async () => {
  const h = transportHarness(runtimeSource);
  h.context.window.reportFlowDiagnostic('mayhem_champ_select_client', 'failed', {
    httpStatus: 502, errorKind: 'http', durationMs: 321, itemCount: 0, url: '/api/mayhem/champ-select-insight?team=1,2,3', team: [1, 2, 3],
  });
  h.context.window.reportFlowDiagnostic('mayhem_champ_select_client', 'complete', {
    httpStatus: 200, errorKind: 'none', durationMs: 88, itemCount: 2,
  });
  await flush();
  assert.equal(h.posts.length, 2, '两条埋点都必须真的发出去，不能被白名单拦下');
  const [failed, complete] = h.posts.map((entry) => entry.body);
  assert.equal(failed.event, 'mayhem_champ_select_client');
  assert.equal(failed.reason, 'failed');
  assert.equal(failed.httpStatus, 502);
  assert.equal(failed.errorKind, 'http');
  assert.equal(failed.durationMs, 321);
  assert.equal(complete.reason, 'complete');
  assert.equal(complete.itemCount, 2);
  assert.doesNotMatch(JSON.stringify(h.posts), /champ-select-insight|team/, '诊断不得携带请求路径或阵容');
});

test('R326 T22：未登记的事件名仍被 runtime.js 拦截（对抗变异：去掉白名单项则本用例的上一条必须失败）', async () => {
  const mutated = transportHarness(runtimeSource.replace(', "mayhem_champ_select_client"]', ']'));
  mutated.context.window.reportFlowDiagnostic('mayhem_champ_select_client', 'failed', { httpStatus: 502, errorKind: 'http' });
  await flush();
  assert.equal(mutated.posts.length, 0, '去掉白名单项后埋点必须被拦下，证明放行确实来自该白名单');
});
