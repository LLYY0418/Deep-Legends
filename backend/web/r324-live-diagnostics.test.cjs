"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const gameplaySource = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const runtimeSource = fs.readFileSync(path.join(__dirname, "runtime.js"), "utf8");

function extract(name) {
  let start = gameplaySource.indexOf(`function ${name}(`);
  assert.ok(start >= 0, `missing function ${name}`);
  if (gameplaySource.slice(start - 6, start) === "async ") start -= 6;
  return gameplaySource.slice(start, gameplaySource.indexOf("\n  }", start) + 4);
}

function createLoadLiveHarness(initialClock = 10_000) {
  let now = initialClock;
  const reports = [];
  const requests = [];
  const state = {
    section: "live",
    beacon: { phase: "InProgress" },
    live: { gameId: 9001, phase: "ChampSelect", available: true, players: [{ isCurrent: true, championId: 157 }] },
    liveExpectedGameId: 9001,
    settings: { liveRefresh: true },
    controllers: new Map(),
    liveGameGeneration: 0,
  };
  const noop = () => {};
  const context = {
    state,
    document: { hidden: false },
    window: { reportFlowDiagnostic: (event, reason, fields) => reports.push({ event, reason, ...fields }) },
    Date: { now: () => now },
    setTimeout: () => 1,
    clearTimeout: noop,
    connected: () => true,
    api: url => new Promise((resolve, reject) => { requests.push({ url, resolve, reject }); }),
    recordLiveRefresh: noop,
    updateLiveLoadingVisibility: noop,
    renderLive: noop,
    invalidateLiveForNewGame: () => false,
    shouldResetLiveGameScopedState: () => false,
    resetLiveGameScopedState: noop,
    resetLivePositionOverrides: noop,
    resetRecommendationTabsOnChampionChange: noop,
    mergeChampSelectFields: data => data,
    retainArenaBravery: noop,
    updateBeacon: phase => { if (phase) state.beacon.phase = phase; },
    renderCapabilitySettings: noop,
    liveRecommendationsFor: () => null,
    ensurePerks: noop,
    ensureItems: noop,
    ensureSummonerSpells: noop,
    ensureFastClientRecommendation: noop,
    ensureLiveRecommendations: noop,
    ensureSpecialistRunes: noop,
    ensureProRunes: noop,
    ensureLaneMatchupCandidates: noop,
    syncLiveRetryBudget: noop,
    scheduleLiveRefresh: noop,
    queueLiveEventRefresh: noop,
  };
  const names = [
    "loadLive",
    "liveRenderTriggerLabel",
    "liveGamePhase",
    "normalizeLiveGameId",
    "liveGameIdComparison",
    "recordLiveObservation",
    "liveSnapshotBehindPhase",
  ];
  vm.runInNewContext(names.map(extract).join("\n"), context);
  return {
    state,
    reports,
    requests,
    loadLive: context.loadLive,
    advance(ms) { now += ms; },
  };
}

test("R324 AC1 behind_phase reports force=false/true, throttles within 5s and accumulates suppressed", async () => {
  // Fresh manual trigger reports force=true immediately.
  const manualOnly = createLoadLiveHarness(10_000);
  const manualPending = manualOnly.loadLive(true, "manual");
  manualOnly.requests[0].resolve({ gameId: 9001, phase: "GameStart", available: true, players: [] });
  await manualPending;
  const manualDrops = manualOnly.reports.filter(r => r.event === "live_snapshot_dropped");
  assert.equal(manualDrops.length, 1);
  assert.deepEqual(manualDrops[0], {
    event: "live_snapshot_dropped",
    reason: "behind_phase",
    drop_reason: "behind_phase",
    beacon_phase: "InProgress",
    live_phase: "GameStart",
    game_id: 9001,
    expected_game_id: 9001,
    force: true,
    source: "manual",
    consecutive: 1,
    suppressed: 0,
  });

  // Automatic followed by repeated drops within 5s, then manual after 5s.
  const h = createLoadLiveHarness(20_000);
  const p1 = h.loadLive(false, "interval");
  h.requests[0].resolve({ gameId: 9001, phase: "GameStart", available: true, players: [] });
  await p1;

  // Repeat automatic + manual inside the 5s window: both suppressed.
  h.advance(1000);
  const p2 = h.loadLive(false, "interval");
  h.requests[1].resolve({ gameId: 9001, phase: "GameStart", available: true, players: [] });
  await p2;

  h.advance(2000);
  const p3 = h.loadLive(true, "manual");
  h.requests[2].resolve({ gameId: 9001, phase: "GameStart", available: true, players: [] });
  await p3;

  let drops = h.reports.filter(r => r.event === "live_snapshot_dropped");
  assert.equal(drops.length, 1, "repeats within 5s must be throttled to 1 report");
  assert.equal(drops[0].drop_reason, "behind_phase");
  assert.equal(drops[0].force, false);
  assert.equal(drops[0].source, "interval");
  assert.equal(drops[0].consecutive, 1);
  assert.equal(drops[0].suppressed, 0);
  assert.equal(h.state.live.phase, "ChampSelect", "business behavior unchanged: dropped snapshot not applied");

  // Advance past 5s window and trigger manual refresh: reports accumulated suppressed=2 and consecutive=4.
  h.advance(2000);
  const p4 = h.loadLive(true, "manual");
  h.requests[3].resolve({ gameId: 9001, phase: "GameStart", available: true, players: [] });
  await p4;

  drops = h.reports.filter(r => r.event === "live_snapshot_dropped");
  assert.equal(drops.length, 2);
  assert.equal(drops[1].drop_reason, "behind_phase");
  assert.equal(drops[1].force, true);
  assert.equal(drops[1].source, "manual");
  assert.equal(drops[1].consecutive, 4);
  assert.equal(drops[1].suppressed, 2);
});

test("R324 all four drop branches report live_snapshot_dropped and successful apply resets consecutive", async () => {
  const h = createLoadLiveHarness(30_000);

  // 1. behind_phase
  const p1 = h.loadLive(false, "poll");
  h.requests[0].resolve({ gameId: 9001, phase: "ChampSelect", available: true, players: [] });
  await p1;

  // 2. queued_phase_mismatch (queued during in-flight API call)
  h.state.beacon.phase = "ChampSelect";
  const p2 = h.loadLive(false, "event");
  h.state.livePhaseRefreshQueued = true;
  h.requests[1].resolve({ gameId: 9001, phase: "InProgress", available: true, players: [] });
  await p2;

  // 3. awaiting_game
  h.state.beacon.phase = "InProgress";
  h.state.liveAwaitingGame = true;
  h.state.liveExpectedGameId = 0;
  const p3 = h.loadLive(false, "resync");
  h.requests[2].resolve({ gameId: 0, phase: "Lobby", available: false, players: [] });
  await p3;

  // 4. stale_response (keeps gameflow_phase_client stale-response AND reports live_snapshot_dropped)
  h.state.liveAwaitingGame = true;
  h.state.liveExpectedGameId = 9002;
  const p4 = h.loadLive(true, "manual");
  h.requests[3].resolve({ gameId: 9001, phase: "InProgress", available: true, players: [] });
  await p4;

  const drops = h.reports.filter(r => r.event === "live_snapshot_dropped");
  assert.deepEqual(drops.map(d => [d.drop_reason, d.consecutive, d.suppressed]), [
    ["behind_phase", 1, 0],
    ["queued_phase_mismatch", 2, 0],
    ["awaiting_game", 3, 0],
    ["stale_response", 4, 0],
  ]);
  assert.ok(h.reports.some(r => r.event === "gameflow_phase_client" && r.reason === "stale-response"), "existing stale-response observation preserved");

  // 5. Successful snapshot application resets consecutive to 0.
  const ok = h.loadLive(true, "manual");
  h.requests[4].resolve({ gameId: 9002, phase: "InProgress", available: true, players: [{ isCurrent: true, championId: 157 }] });
  await ok;
  assert.equal(h.state.live.gameId, 9002);
  assert.equal(h.state.liveDropConsecutive, 0);

  // Next drop after >= 5s starts back at consecutive=1.
  h.advance(6000);
  const p6 = h.loadLive(false, "interval");
  h.requests[5].resolve({ gameId: 9002, phase: "GameStart", available: true, players: [] });
  await p6;
  const afterReset = h.reports.filter(r => r.event === "live_snapshot_dropped").at(-1);
  assert.equal(afterReset.drop_reason, "behind_phase");
  assert.equal(afterReset.consecutive, 1);
  assert.equal(afterReset.suppressed, 0);
});

test("R324 runtime.js whitelists manual source on live_refresh_client and sanitizes live_snapshot_dropped", async () => {
  const sent = [];
  let now = 50_000;
  const context = {
    window: {},
    Date: { now: () => now },
    fetch: (_url, init) => {
      sent.push(JSON.parse(init.body));
      return Promise.resolve({ status: 204 });
    },
  };
  vm.runInNewContext(runtimeSource, context);
  const report = context.window.reportFlowDiagnostic;

  // live_refresh_client accepts manual source.
  report("live_refresh_client", "load", { source: "manual", section: "live", hidden: false, phaseChanged: false, liveRefreshQueued: false });
  await new Promise(setImmediate);
  assert.equal(sent.length, 1);
  assert.equal(sent[0].event, "live_refresh_client");
  assert.equal(sent[0].source, "manual");

  // live_snapshot_dropped forwards exact contract fields and strips secrets.
  const payload = {
    drop_reason: "behind_phase",
    beacon_phase: "InProgress",
    live_phase: "GameStart",
    game_id: 9001,
    expected_game_id: 9001,
    force: true,
    source: "manual",
    consecutive: 2,
    suppressed: 1,
    puuid: "secret-puuid",
    playerRef: "secret-ref",
    gameName: "SecretName#CN1",
    token: "secret-token",
    url: "https://127.0.0.1:54321",
  };
  report("live_snapshot_dropped", "behind_phase", payload);
  await new Promise(setImmediate);
  // Repeating the exact same payload 6s later must not be suppressed by 30s flowSamples dedup.
  now += 6000;
  report("live_snapshot_dropped", "behind_phase", payload);
  await new Promise(setImmediate);

  assert.equal(sent.length, 3);
  for (const row of sent.slice(1)) {
    assert.equal(row.event, "live_snapshot_dropped");
    assert.equal(row.drop_reason, "behind_phase");
    assert.equal(row.beacon_phase, "InProgress");
    assert.equal(row.live_phase, "GameStart");
    assert.equal(row.game_id, 9001);
    assert.equal(row.expected_game_id, 9001);
    assert.equal(row.force, true);
    assert.equal(row.source, "manual");
    assert.equal(row.consecutive, 2);
    assert.equal(row.suppressed, 1);
  }
  assert.doesNotMatch(JSON.stringify(sent), /secret|SecretName|54321/);

  // Invalid drop_reason is rejected; non-phase strings in phase fields are stripped.
  assert.equal(report("live_snapshot_dropped", "unknown_reason", { drop_reason: "unknown_reason" }), false);
  report("live_snapshot_dropped", "behind_phase", { drop_reason: "behind_phase", beacon_phase: "Secret#CN1", live_phase: "http://127.0.0.1:54321", source: "evil" });
  await new Promise(setImmediate);
  assert.equal(sent.at(-1).beacon_phase, "");
  assert.equal(sent.at(-1).live_phase, "");
  assert.equal(sent.at(-1).source, "");
});
