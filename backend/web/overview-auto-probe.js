(() => {
  "use strict";
  // R345 P8：看别人战绩自动刷新控制器（按需懒加载，0 字节进首屏）。
  // 支持：好友对局结束 10/30/60/120s 阶梯查新、停留他人页每 60s 轻量查新、恢复可见立查、单飞防重与 429 退避。
  window.deepLegendsOtherProbe = (ctx) => {
    const active = ["ChampSelect", "GameStart", "InProgress", "Reconnect"];
    const set_t = (fn, ms) => { const f = ctx.setTimeout; return f ? f(fn, ms) : setTimeout(fn, ms); };
    const clr_t = (id) => { const f = ctx.clearTimeout; if (f) f(id); else clearTimeout(id); };
    const in_match = (f) => Boolean(
      f
      && (!f.product || f.product === "league_of_legends")
      && ["ingame", "inprogress", "gamestart", "reconnect", "championselect"].includes(String(f.gameStatus || "").toLowerCase()),
    );
    const target = () => {
      const s = ctx.state;
      const d = ctx.document;
      if (s.destroyed || d?.hidden || d?.documentElement?.hasAttribute?.("data-in-game") || active.includes(s.beacon?.phase) || active.includes(s.live?.phase)) {
        return null;
      }
      const t = s.overlay?.at(-1) || (s.section === "overview" ? ctx.activeTab() : null);
      return t && !t.current && !t.closed && t.data && !t.overviewSubpage ? t : null;
    };
    const stop = () => {
      const s = ctx.state;
      clr_t(s._oi);
      clr_t(s._ol);
      s._oi = 0;
      s._ol = 0;
      s.otherOverviewLadder = null;
      s.otherOverviewTargetKey = "";
    };
    const run = async (tab, r) => {
      const s = ctx.state;
      const rep = (res) => ctx.window?.reportFlowDiagnostic?.("overview_reload_reason", r, { result: res });
      if (target() !== tab) { stop(); rep("skipped"); return "skipped"; }
      if (s._or || tab.headProbeRunning) { rep("skipped"); return "skipped"; }
      if (ctx.now() < Number(tab.detailRetryNotBefore || 0)) { rep("rate-limited"); return "rate-limited"; }
      s._or = 1;
      tab._hp = "skipped";
      try {
        await ctx.probe(tab, r);
        if (tab._hp === "skipped") rep("skipped");
        return tab._hp || "unchanged";
      } finally {
        s._or = 0;
      }
    };
    const sync = () => {
      const s = ctx.state;
      const tab = target();
      if (!tab) return stop();
      if (s.otherOverviewTargetKey && s.otherOverviewTargetKey !== tab.key) stop();
      s.otherOverviewTargetKey = tab.key;
      if (!s._oi) {
        s._oi = set_t(async () => {
          s._oi = 0;
          if (target() !== tab) return stop();
          await run(tab, "interval-60s");
          if (target() === tab) sync();
        }, Math.max(60_000, Number(tab.detailRetryNotBefore || 0) - ctx.now()));
      }
    };
    const ladder = (tab) => {
      const s = ctx.state;
      if (!tab || target() !== tab) return;
      clr_t(s._ol);
      s._ol = 0;
      const steps = [10_000, 30_000, 60_000, 120_000];
      const l = { key: tab.key, step: 0 };
      s.otherOverviewLadder = l;
      const go = () => {
        if (s.otherOverviewLadder !== l || l.step >= steps.length) {
          if (s.otherOverviewLadder === l) s.otherOverviewLadder = null;
          return;
        }
        s._ol = set_t(async () => {
          s._ol = 0;
          if (s.otherOverviewLadder !== l || target() !== tab) return stop();
          const res = await run(tab, "friend-game-ended");
          if (s.otherOverviewLadder !== l || target() !== tab) return;
          if (res === "updated") { s.otherOverviewLadder = null; return; }
          l.step += 1;
          go();
        }, Math.max(steps[l.step], Number(tab.detailRetryNotBefore || 0) - ctx.now()));
      };
      go();
    };
    const presence = (raw) => {
      const s = ctx.state;
      const prev = s.friendPresence;
      s.friendPresence = new Map((Array.isArray(raw) ? raw : []).filter((f) => f?.playerRef).map((f) => [f.playerRef, f]));
      ctx.updateChips();
      const tab = target();
      if (!tab || !(prev instanceof Map)) return;
      const refs = [tab.playerRef, ...(tab.playerRefs || []), tab.data?.player?.playerRef].filter(Boolean);
      if (in_match(refs.map((r) => prev.get(r)).find(Boolean)) && !in_match(refs.map((r) => s.friendPresence.get(r)).find(Boolean))) {
        ladder(tab);
      }
    };
    const vis = () => {
      if (ctx.document?.hidden) return stop();
      const tab = target();
      sync();
      if (tab) void run(tab, "visibility-resume");
    };
    return { target, in_match, stop, run, sync, ladder, presence, vis };
  };
})();
