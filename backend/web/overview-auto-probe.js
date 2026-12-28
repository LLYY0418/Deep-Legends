(() => {
  "use strict";
  // R345/R346 P8：看别人战绩自动刷新控制器（按需懒加载，0 字节进首屏）。
  // 支持：好友对局结束 10/30/60/120s 阶梯查新、停留他人页每 60s 轻量查新、恢复可见立查、
  // 单飞防重、429 退避、失败续跑、连续 2 次非 429 4xx 静默完整总览兜底刷新与脱敏失败诊断。
  window.deepLegendsOtherProbe = (ctx) => {
    const active = ["ChampSelect", "GameStart", "InProgress", "Reconnect"];
    const fail_4xx = new Map();
    const set_t = (fn, ms) => { const f = ctx.setTimeout; return f ? f(fn, ms) : setTimeout(fn, ms); };
    const clr_t = (id) => { const f = ctx.clearTimeout; if (f) f(id); else clearTimeout(id); };
    const in_match = (f) => Boolean(
      f
      && (!f.product || f.product === "league_of_legends")
      && ["ingame", "inprogress", "gamestart", "reconnect", "championselect"].includes(String(f.gameStatus || "").toLowerCase()),
    );
    const region_kind_of = (tab) => {
      const raw = String(tab?.region || tab?.data?.player?.region || "").trim().toLowerCase();
      if (!raw) return "none";
      if (raw === "cn") return "cn";
      if (typeof ctx.apiRegion === "function" && ctx.apiRegion(raw)) return "riot";
      return "none";
    };
    const error_fields_of = (tab, err, res) => {
      const status = Math.max(0, Math.min(999, Math.floor(Number(err?.status) || 0)));
      const raw_kind = String(err?.errorKind || "");
      const known = ["http", "timeout", "network", "decode", "read", "canceled", "invalid-response", "relay-backoff", "rate-limited", "other"];
      const error_kind = res === "rate-limited" || status === 429
        ? "rate-limited"
        : known.includes(raw_kind)
          ? raw_kind
          : status >= 400
            ? "http"
            : err?.name === "AbortError"
              ? "timeout"
              : err?.name === "TypeError"
                ? "network"
                : "other";
      return {
        result: res,
        http_status: status,
        error_kind,
        region_kind: region_kind_of(tab),
      };
    };
    const report_diag = (reason, fields) => {
      ctx.window?.reportFlowDiagnostic?.("overview_reload_reason", reason, fields);
    };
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
    // 连续 2 次非 429 的 4xx 时，按与手动刷新相同的完整总览请求安静地兜底刷新一次（不置 loading、不闪骨架、保滚动与展开态）。
    const quiet_full_overview = async (tab, reason) => {
      if (!tab || tab.closed || ctx.state.destroyed || target() !== tab) return "error";
      tab._hp = "skipped";
      tab._he = null;
      const count = Math.max(5, Number(ctx.state.settings?.matchCount || 20));
      try {
        await ctx.probe(tab, reason, {
          url: "/api/gameplay/overview",
          full: true,
          body: { count, begIndex: 0, force: true, freshHistory: true },
        });
        const res = tab._hp || "unchanged";
        if (res === "rate-limited" || res === "error") {
          report_diag(reason, error_fields_of(tab, tab._he, res));
        }
        return res;
      } catch (err) {
        report_diag(reason, error_fields_of(tab, err, "error"));
        return "error";
      }
    };
    const run = async (tab, r) => {
      const s = ctx.state;
      if (target() !== tab) { stop(); report_diag(r, { result: "skipped" }); return "skipped"; }
      if (s._or || tab.headProbeRunning) { report_diag(r, { result: "skipped" }); return "skipped"; }
      if (ctx.now() < Number(tab.detailRetryNotBefore || 0)) { report_diag(r, { result: "rate-limited" }); return "rate-limited"; }
      s._or = 1;
      tab._hp = "skipped";
      tab._he = null;
      try {
        await ctx.probe(tab, r);
        const res = tab._hp || "unchanged";
        if (res === "skipped") {
          report_diag(r, { result: "skipped" });
          return "skipped";
        }
        if (res === "updated" || res === "unchanged") {
          fail_4xx.delete(tab.key);
          return res;
        }
        if (res === "rate-limited") {
          report_diag(r, error_fields_of(tab, tab._he, "rate-limited"));
          return "rate-limited";
        }
        const err_fields = error_fields_of(tab, tab._he, "error");
        report_diag(r, err_fields);
        const is_non_429_4xx = err_fields.http_status >= 400 && err_fields.http_status < 500 && err_fields.http_status !== 429;
        if (is_non_429_4xx) {
          const next_count = (fail_4xx.get(tab.key) || 0) + 1;
          if (next_count >= 2) {
            fail_4xx.delete(tab.key);
            return await quiet_full_overview(tab, r);
          }
          fail_4xx.set(tab.key, next_count);
        } else {
          fail_4xx.delete(tab.key);
        }
        return "error";
      } catch (err) {
        report_diag(r, error_fields_of(tab, err, "error"));
        return "error";
      } finally {
        s._or = 0;
      }
    };
    const sync = () => {
      const s = ctx.state;
      const tab = target();
      if (!tab) return stop();
      if (s.otherOverviewTargetKey && s.otherOverviewTargetKey !== tab.key) {
        fail_4xx.clear();
        stop();
      }
      s.otherOverviewTargetKey = tab.key;
      if (!s._oi) {
        s._oi = set_t(async () => {
          s._oi = 0;
          if (target() !== tab) return stop();
          try { await run(tab, "interval-60s"); } catch {}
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
          let res = "error";
          try { res = await run(tab, "friend-game-ended"); } catch {}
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
