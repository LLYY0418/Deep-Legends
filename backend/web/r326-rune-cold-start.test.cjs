"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const { compile } = require("./r188-harness.cjs");

const source = fs.readFileSync(path.join(__dirname, "gameplay.js"), "utf8");
const specialistSource = fs.readFileSync(path.join(__dirname, "live-specialist-runes.js"), "utf8");

test("R326 练习模式并行请求推荐和绝活哥，先显示首批符文再补全", async () => {
  const data = { gameMode: "PRACTICETOOL", mapId: 11 };
  const target = {
    key: "build", championId: 13, clientPosition: "other", position: "other",
    gameMode: data.gameMode, mapId: data.mapId, queueId: 3140, tier: "emerald_plus", spellKey: "4-11",
  };
  const state = {
    live: data, liveRecommendations: new Map(), liveRecommendationFlights: new Map(),
    liveRecommendationTraces: new Map(), liveRecommendationFailures: new Map(),
    specialistRunes: new Map(), specialistRuneFailures: new Map(), specialistRuneFlights: new Map(),
  };
  const requests = [];
  const renders = [];
  const noop = () => {};
  let now = 10_000;
  const clock = { now: () => now };
  let finishLoading;
  const loads = [];
  const browser = {
    deepLegendsSections: {
      load: name => {
        loads.push(name);
        return new Promise(resolve => {
          finishLoading = () => {
            Function("window", "Date", specialistSource)(browser, clock);
            resolve();
          };
        });
      },
      register: () => {},
    },
  };
  const functions = compile(source, [
    "ensureLiveRecommendations", "recommendationQueueHasTopPlayers", "specialistPosition",
    "specialistRequestTarget", "ensureSpecialistRunes", "retainRuneStarterItems", "specialistRuneFlightActive",
    "specialistRuneFailure",
  ], {
    state, URLSearchParams, Date: clock, window: browser, requestSpecialistRunes: undefined, liveRecommendationTarget: () => target,
    liveRecommendationsFor: () => state.liveRecommendations.get(target.key),
    liveRecommendationRoster: () => null, liveRecommendationFlightActive: () => false,
    hasUsableLiveRecommendations: value => Boolean(value?.build), newLiveRecommendationTraceId: () => "trace",
    recordItemSetClientDiagnostic: noop, recordLiveRecommendationSkip: noop, noteChampSelectReady: noop,
    recordSpecialistRuneClientSkip: noop,
    ensurePerks: noop, ensureItems: noop, ensureSummonerSpells: noop,
    renderLive: reason => renders.push(reason),
    api: url => new Promise(resolve => requests.push({ url: new URL(url, "http://fixture.invalid"), resolve })),
  });
  assert.equal(functions.recommendationQueueHasTopPlayers(data), true);
  assert.equal(functions.recommendationQueueHasTopPlayers({ ...data, mapId: 12 }), false);
  const recommendation = functions.ensureLiveRecommendations(data);
  assert.deepEqual(loads, ["live-specialist-runes"]);
  assert.deepEqual(requests.map(row => row.url.pathname), ["/api/gameplay/recommendations"]);
  finishLoading();
  await new Promise(setImmediate);
  assert.deepEqual(requests.map(row => row.url.pathname), [
    "/api/gameplay/recommendations", "/api/gameplay/specialist-runes",
  ]);
  assert.equal(requests[1].url.searchParams.get("resolvePosition"), "1");
  assert.equal(requests[1].url.searchParams.get("position"), "other");

  // A recommendation arriving before the specialist result still shares the request.
  requests[0].resolve({ recommendations: { resolvedPosition: "top", hasTopPlayers: true, build: {} } });
  await recommendation;
  assert.equal(requests.length, 2);
  const first = { key: "specialist-preview-0-0", title: "fixture", playedAt: 123, position: "top", selectedPerkIDs: [8005] };
  requests[1].resolve({ position: "top", pending: true, runes: [first] });
  await new Promise(setImmediate);
  assert.equal(state.specialistRunes.get("13:top")[0], first);
  assert.equal(requests[2].url.searchParams.get("complete"), "1");
  assert.equal(requests[2].url.searchParams.get("position"), "top");
  state.selectedRecommendation = first.key;

  requests[2].resolve({ position: "top", reason: "upstream-timeout", runes: [] });
  await new Promise(setImmediate);
  assert.equal(state.specialistRunes.get("13:top")[0], first);
  await functions.ensureSpecialistRunes(data);
  assert.equal(requests.length, 3);
  now += 60_001;
  const completion = functions.ensureSpecialistRunes(data);
  assert.equal(requests[3].url.searchParams.get("complete"), "1");

  const full = { ...first, key: "specialist-0", opponentTier: "DIAMOND" };
  requests[3].resolve({ position: "top", pending: false, runes: [full] });
  await completion;
  assert.equal(state.specialistRunes.get("13:top")[0], full);
  assert.equal(state.selectedRecommendation, full.key);
  assert.equal(state.specialistRuneFlights.size, 0);
  assert.ok(renders.includes("rune"));
});
