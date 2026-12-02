'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const {execFileSync} = require('node:child_process');
const {calibrate, median} = require('./runner-calibration.cjs');
const reference = require('./renderer-calibration-reference.json');
const archived = require('./renderer-calibration-history.json');

// Keep samples specific to the shard. Archived results remain usable after
// GitHub expires artifacts. New successful push runs take precedence.
function recentFactors(index) {
  assert([1, 2].includes(index));
  const gh = args => execFileSync('gh', args, {encoding:'utf8', timeout:60000});
  const runs = JSON.parse(gh(['run','list','--workflow','ci.yml','--event','push','--status','success',
    '--limit','100','--json','databaseId,headBranch'])).filter(run =>
    (!process.env.GITHUB_RUN_ID || run.databaseId < Number(process.env.GITHUB_RUN_ID)) &&
    (run.headBranch === 'main' || run.headBranch.startsWith('codex/release-'))).slice(0, 5);
  assert.equal(runs.length, 5, 'five successful renderer results are required');
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'renderer-calibration-history-'));
  try {
    return runs.map(({databaseId}) => {
      let factor = archived[databaseId]?.[index - 1];
      if (factor === undefined) {
        const target = path.join(directory, String(databaseId));
        gh(['run','download',String(databaseId),'-n','renderer-total-linux','-D',target]);
        const total = JSON.parse(fs.readFileSync(path.join(target,'renderer-total.json'),'utf8'));
        const shard = total.shards.find(s => s.index === index && s.source.run_id === String(databaseId));
        assert(total.ok && shard?.gate.ok);
        factor = shard.factor;
      }
      assert(Number.isFinite(factor) && factor > 0);
      return {run:databaseId, factor};
    });
  } finally { fs.rmSync(directory, {recursive:true, force:true}); }
}

async function checkCalibration(before, after, history, measure = calibrate) {
  const typical = median(history.map(row => row.factor));
  const factor = (before.median_ms + after.median_ms) / (2 * reference.reference_ms);
  if (factor >= typical * 0.75 && factor <= typical * 1.25) return after;
  const repeat = await measure();
  return {...after, history, repeat};
}

module.exports = {recentFactors, checkCalibration};
if (require.main === module) {
  const [beforePath, afterPath, shard] = process.argv.slice(2);
  const read = file => JSON.parse(fs.readFileSync(file, 'utf8'));
  checkCalibration(read(beforePath), read(afterPath), recentFactors(Number(shard))).then(result => {
    fs.writeFileSync(afterPath, JSON.stringify(result,null,2)+'\n');
  }).catch(error => { console.error(error); process.exitCode = 1; });
}
