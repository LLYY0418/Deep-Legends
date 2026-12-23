'use strict';
const assert = require('node:assert/strict');
// Explicit R309 user-approved delta to the immutable R287 workflow snapshot.
// No current-workflow input is used to construct the expected definitions.
function approvedWorkflow(baseline) {
  const expected = structuredClone(baseline), job = expected.jobs['quality-web'];
  // 将 quality-go 竞态测试命令超时从默认 10m 调整为 20m，防止后端完整测试在临界耗时处触发超时
  const race_test_step = expected.jobs['quality-go'].steps.find(step => step.name === 'Test with race detector');
  assert.equal(race_test_step?.run, 'node scripts/r276-offline.cjs -- go test -count=1 -race ./...', 'approved baseline must retain the race detector test step');
  race_test_step.run = 'node scripts/r276-offline.cjs -- go test -count=1 -race -timeout 20m ./...';
  // R335: Windows 流水线补跑计时助手测试（命名管道等代码只在 Windows 编译），只新增一步，不改原有步骤
  const windowsSteps = expected.jobs['windows-tests'].steps;
  const installerSuite = windowsSteps.findIndex(step => step.name === 'Test full Windows installer suite');
  assert(installerSuite >= 0, 'approved baseline must retain the Windows installer suite');
  windowsSteps.splice(installerSuite, 0, {name: 'Test Windows spell input helper', if: '${{ !cancelled() }}', run: 'go test ./spellinput/... -count=1 -v'});
  job.permissions = {contents:'read', actions:'read'};
  job.strategy = {'fail-fast': false, matrix: {shard: [1, 2]}};
  const once = '${{ !cancelled() && matrix.shard == 1 }}';
  for (const step of job.steps) {
    if (['Audit browser process and directory cleanup', 'Validate frontend JavaScript', 'Test Riot relay Worker'].includes(step.name)) step.if = once;
    if (step.name === 'Test frontend and desktop renderers') step.run += ' --shard "${{ matrix.shard }}"';
    if (['renderer-timings-linux', 'renderer-budget-gate-linux'].includes(step.with?.name)) step.with.name += '-${{ matrix.shard }}';
    if (step.with?.name === 'r287-quality-web-audits') step.if = '${{ always() && matrix.shard == 1 }}';
  }
  const after = job.steps.find(step => step.id === 'cal_after');
  after.env = {GH_TOKEN: '${{ github.token }}'};
  after.run += '\nnode scripts/renderer-calibration-history.cjs "$RUNNER_TEMP/runner-calibration-before.json" "$RUNNER_TEMP/runner-calibration-after.json" "${{ matrix.shard }}"\n';
  const index = job.steps.findIndex(step => step.id === 'cal_before');
  assert(index >= 0, 'approved baseline must retain renderer calibrations');
  job.steps.splice(index, 0,
    {name: 'Verify renderer file partition', if: '${{ !cancelled() }}', run: 'node scripts/renderer-shards.cjs > "$RUNNER_TEMP/renderer-shards.json"'},
    {name: 'Prove renderer shard and total guards', if: once, run: 'node scripts/renderer-shard-mutations.cjs "$RUNNER_TEMP/renderer-shard-mutations"'});
  job.steps.push({uses: 'actions/upload-artifact@v4', if: '${{ always() && matrix.shard == 1 }}', with: {
    name: 'renderer-shard-mutations', path: '${{ runner.temp }}/renderer-shard-mutations/**', 'if-no-files-found': 'error'}});
  expected.jobs['quality-web-total'] = {
    needs: ['quality-web'], if: '${{ always() && !cancelled() }}', 'runs-on': 'ubuntu-24.04', permissions: {contents: 'read', actions: 'read'}, steps: [
      {uses: 'actions/checkout@v4'},
      {uses: 'actions/setup-node@v4', with: {'node-version': '22'}},
      ...['renderer-timings-linux-*', 'renderer-budget-gate-linux-*'].map(pattern => ({uses: 'actions/download-artifact@v4', if: '${{ !cancelled() }}', with: {
        pattern, 'merge-multiple': false, path: '${{ runner.temp }}/renderer-shards',
        'github-token': '${{ github.token }}', 'run-id': '${{ github.run_id }}'}})),
      {name: 'Enforce complete renderer coverage and total reference cost', if: '${{ !cancelled() }}',
        run: 'node scripts/renderer-shard-total.cjs "$RUNNER_TEMP/renderer-shards" "$RUNNER_TEMP/renderer-total.json"'},
      {uses: 'actions/upload-artifact@v4', if: 'always()', with: {name: 'renderer-total-linux', path: '${{ runner.temp }}/renderer-total.json', 'if-no-files-found': 'error'}}
    ]
  };
  expected.jobs['triage-legacy'].needs.splice(expected.jobs['triage-legacy'].needs.indexOf('quality-web') + 1, 0, 'quality-web-total');
  return expected;
}
function verifyRendererJobs(workflow) {
  const expected = approvedWorkflow(require('./r277-ci-legacy-baseline.json').workflow);
  for (const name of ['quality-web', 'quality-web-total']) assert.deepEqual(workflow.jobs?.[name], expected.jobs[name], 'approved renderer sharding must preserve every CI guard: ' + name);
  assert(workflow.jobs?.['triage-legacy']?.needs?.includes('quality-web-total'), 'triage must wait for the renderer total guard');
}
module.exports = {approvedWorkflow, verifyRendererJobs};
