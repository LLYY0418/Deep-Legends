"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const { read } = require("./r188-harness.cjs");

function loadSpecialistRunesModule() {
  const win = { deepLegendsSections: { register() {} } };
  new Function("window", read("live-specialist-runes.js"))(win);
  return win.deepLegendsSpecialistRunes;
}

function makeTimerHarness() {
  let seq = 1;
  const active = new Map();
  return {
    active,
    setTimeout(fn, delay) {
      const id = seq++;
      active.set(id, { fn, delay });
      return id;
    },
    clearTimeout(id) {
      active.delete(id);
    },
    fireAll() {
      const batch = [...active.entries()];
      active.clear();
      for (const [, item] of batch) item.fn();
    },
  };
}

function makeRuneRow(idx, playedAt, skillOrder) {
  return {
    key: `specialist-${idx}`,
    playerIndex: 0,
    playerName: "FgAce",
    tagLine: "KR1",
    region: "kr",
    title: "FgAce#KR1",
    playedAt,
    championId: 157,
    position: "mid",
    starterItemIds: [1055, 2003],
    build: { skillOrder },
  };
}

test("R335 T11 AC4：有行但未完成时行一直在且原位补齐到 3 局，不出加载文字不闪动", async () => {
  const mod = loadSpecialistRunesModule();
  const timers = makeTimerHarness();
  const renderSnapshots = [];
  const row0 = makeRuneRow(0, 1700000001000, ["Q", "E", "W", "Q"]);
  const row1 = makeRuneRow(1, 1700000002000, ["Q", "W", "E", "Q"]);
  const row2 = makeRuneRow(2, 1700000003000, ["Q", "E", "W", "E"]);

  const state = {
    section: "live",
    destroyed: false,
    liveGameGeneration: 1,
    riotKeyGeneration: 1,
    live: { phase: "ChampSelect", championId: 157, position: "mid" },
    specialistRunes: new Map(),
    specialistRuneFlights: new Map(),
    specialistRuneFlightTokens: new Map(),
    specialistRuneFailures: new Map(),
    specialistPlayerTabs: new Map(),
    controllers: new Map(),
  };

  let callNum = 0;
  const ensureSpecialistRunes = mod.create({
    state,
    specialistRequestTarget: (data) => (data?.championId ? { key: `${data.championId}:${data.position}`, championId: data.championId, position: data.position } : null),
    recommendationQueueHasTopPlayers: () => true,
    recordSpecialistRuneClientSkip: () => {},
    liveRecommendationsFor: () => null,
    noteChampSelectReady: () => {},
    specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
    specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
    specialistRuneFailure: (raw) => (raw && typeof raw === "object" ? raw : null),
    renderLive: () => {
      const target = { key: "157:mid" };
      const rows = state.specialistRunes.get("157:mid") || [];
      const sec = mod.sectionState(state, target, true, state.specialistRuneFlights.has("157:mid"), null);
      const groups = mod.groupRoster(sec.players, rows) || [];
      const p0Games = groups[0]?.games || [];
      const emptyHtml = p0Games.length ? "" : mod.emptyPanel(groups[0]?.player, sec);
      renderSnapshots.push({ rowCount: p0Games.length, emptyHtml });
    },
    api: async () => {
      callNum += 1;
      if (callNum === 1) {
        // 第 1 次：额度暂停，返回已有 1 局 + waiting + waitSeconds
        return {
          position: "mid",
          players: [{ index: 0, playerName: "FgAce", tagLine: "KR1", region: "kr", state: "waiting" }],
          runes: [row0],
          pending: true,
          waitSeconds: 3,
          reason: "",
        };
      }
      if (callNum === 2) {
        // 第 2 次到点自动续扫：假设先返回 2 局仍在 waiting（验证原位更新不被 preview 标志拦掉）
        return {
          position: "mid",
          players: [{ index: 0, playerName: "FgAce", tagLine: "KR1", region: "kr", state: "waiting" }],
          runes: [row0, row1],
          pending: true,
          waitSeconds: 2,
          reason: "",
        };
      }
      // 第 3 次到点自动续扫：补齐 3 局 ready
      return {
        position: "mid",
        players: [{ index: 0, playerName: "FgAce", tagLine: "KR1", region: "kr", state: "ready" }],
        runes: [row0, row1, row2],
        pending: false,
        waitSeconds: 0,
        reason: "",
      };
    },
    retainRuneStarterItems: mod.retainRuneStarterItems,
    ensurePerks: () => {},
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document: { hidden: false },
  });

  await ensureSpecialistRunes(state.live);
  assert.equal(state.specialistRunes.get("157:mid").length, 1, "首次应显示 1 局");
  assert.equal(timers.active.size, 1, "应安排 1 个额度恢复定时器");

  // 触发第 2 次自动拉取：1 局 -> 2 局，行不能消失或降级，也不能出加载文字。
  timers.fireAll();
  await new Promise((r) => setImmediate(r));
  assert.equal(state.specialistRunes.get("157:mid").length, 2, "续扫中间态应原位更新为 2 局");
  assert.equal(timers.active.size, 1, "应继续安排下一次恢复定时器");

  // 触发第 3 次自动拉取：2 局 -> 3 局 ready，定时器清零。
  timers.fireAll();
  await new Promise((r) => setImmediate(r));
  assert.equal(state.specialistRunes.get("157:mid").length, 3, "最终应原位补齐为 3 局");
  assert.equal(timers.active.size, 0, "完成后不应有残留定时器");

  // 从第一次拿到 1 局之后，任何一次渲染都不应回到 0 行或输出加载文字。
  const afterFirstRow = renderSnapshots.slice(renderSnapshots.findIndex((s) => s.rowCount >= 1));
  assert.ok(afterFirstRow.length > 0);
  for (const snap of afterFirstRow) {
    assert.ok(snap.rowCount >= 1, `已有行后不应闪回 0 行: ${JSON.stringify(snap)}`);
    assert.equal(snap.emptyHtml, "", `有行时不应出现骨架或加载文字: ${snap.emptyHtml}`);
  }
});

test("R335 T11 AC4：换英雄（含命中缓存）、换局、销毁后均无残留定时器", async () => {
  const mod = loadSpecialistRunesModule();

  const createEnv = () => {
    const timers = makeTimerHarness();
    const state = {
      section: "live",
      destroyed: false,
      liveGameGeneration: 1,
      riotKeyGeneration: 1,
      live: { phase: "ChampSelect", championId: 157, position: "mid" },
      specialistRunes: new Map([["238:mid", [makeRuneRow(0, 1700000009000, ["Q", "W", "E"])]]]),
      specialistPlayers: new Map([["238:mid", [{ index: 0, playerName: "CachedZed", tagLine: "KR1", region: "kr", state: "ready" }]]]),
      specialistRuneFlights: new Map(),
      specialistRuneFlightTokens: new Map(),
      specialistRuneFailures: new Map(),
      specialistPlayerTabs: new Map(),
      controllers: new Map(),
    };
    const ensureSpecialistRunes = mod.create({
      state,
      specialistRequestTarget: (data) => (data?.championId ? { key: `${data.championId}:${data.position}`, championId: data.championId, position: data.position } : null),
      recommendationQueueHasTopPlayers: () => true,
      recordSpecialistRuneClientSkip: () => {},
      liveRecommendationsFor: () => null,
      noteChampSelectReady: () => {},
      specialistRuneFlightActive: (k) => state.specialistRuneFlights.has(k),
      specialistRuneTargetFlightActive: (t) => Boolean(t && state.specialistRuneFlights.has(t.key)),
      specialistRuneFailure: () => null,
      renderLive: () => {},
      api: async () => ({
        position: "mid",
        players: [{ index: 0, playerName: "FgAce", tagLine: "KR1", region: "kr", state: "waiting" }],
        runes: [makeRuneRow(0, 1700000001000, ["Q", "E", "W"])],
        pending: true,
        waitSeconds: 10,
        reason: "",
      }),
      retainRuneStarterItems: mod.retainRuneStarterItems,
      ensurePerks: () => {},
      setTimeout: timers.setTimeout,
      clearTimeout: timers.clearTimeout,
      document: { hidden: false },
    });
    return { state, timers, ensureSpecialistRunes };
  };

  // 1) 换英雄（切到已缓存的 238:mid）必须清掉 157:mid 的等待定时器。
  {
    const { state, timers, ensureSpecialistRunes } = createEnv();
    await ensureSpecialistRunes(state.live);
    assert.equal(timers.active.size, 1);
    state.live = { phase: "ChampSelect", championId: 238, position: "mid" };
    await ensureSpecialistRunes(state.live);
    assert.equal(timers.active.size, 0, "切到已缓存英雄后不应残留旧英雄定时器");
    assert.equal(state.specialistWaitTimers.size, 0);
  }

  // 2) 换局（resetPlayers + liveGameGeneration 递增）必须清掉所有定时器。
  {
    const { state, timers, ensureSpecialistRunes } = createEnv();
    await ensureSpecialistRunes(state.live);
    assert.equal(timers.active.size, 1);
    state.liveGameGeneration += 1;
    mod.resetPlayers(state);
    assert.equal(timers.active.size, 0, "换局后不应残留定时器");
    assert.equal(state.specialistWaitTimers.size, 0);
  }

  // 3) 销毁（cancelAll + destroyed=true）必须清掉所有定时器。
  {
    const { state, timers, ensureSpecialistRunes } = createEnv();
    await ensureSpecialistRunes(state.live);
    assert.equal(timers.active.size, 1);
    state.destroyed = true;
    mod.cancelAll(state);
    assert.equal(timers.active.size, 0, "销毁后不应残留定时器");
    assert.equal(state.specialistWaitTimers.size, 0);
  }
});
