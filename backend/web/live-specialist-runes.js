(() => {
  "use strict";

  function create({
    state, specialistRequestTarget, recommendationQueueHasTopPlayers, recordSpecialistRuneClientSkip,
    liveRecommendationsFor, noteChampSelectReady, specialistRuneFlightActive, specialistRuneTargetFlightActive,
    specialistRuneFailure, renderLive, api, retainRuneStarterItems, ensurePerks,
  }) {
    async function ensureSpecialistRunes(data) {
      const target = specialistRequestTarget(data);
      if (!target) { recordSpecialistRuneClientSkip("no-target", null, data); return; }
      if (!recommendationQueueHasTopPlayers(data)) { recordSpecialistRuneClientSkip("no-top-players", target, data); return; }
      const recommendation = liveRecommendationsFor(data);
      const embedded = recommendation?.runes?.specialists;
      if (Array.isArray(embedded) && embedded.length) { noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key); recordSpecialistRuneClientSkip("embedded", target, data); return; }
      const isPreviewRunes = (rows) => Array.isArray(rows) && rows.some(row => String(row?.key || "").startsWith("specialist-preview-"));
      const hasCompleteRunes = (key) => {
        const existing = state.specialistRunes.get(key);
        return Array.isArray(existing) && existing.length > 0 && !isPreviewRunes(existing);
      };
      const cached = state.specialistRunes.get(target.key);
      const previewPosition = cached?.[0]?.key?.startsWith("specialist-preview-") ? cached[0].position : "";
      if (cached && !previewPosition) {
        if (!state.specialistRuneFailures.has(target.key)) noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key);
        recordSpecialistRuneClientSkip(cached.length ? "cached" : "cached-empty", target, data);
        return;
      }
      const now = Date.now();
      const flightActiveForTarget = typeof specialistRuneTargetFlightActive === "function"
        ? specialistRuneTargetFlightActive(target, recommendation, now)
        : (() => {
            const clientPosition = target.clientPosition;
            const autoKey = !clientPosition || /^(other|none)$/i.test(clientPosition)
              ? `${target.championId}:auto:${target.tier}` : `${target.championId}:${clientPosition}`;
            return specialistRuneFlightActive(target.key, now) ||
              (recommendation?.resolvedPosition && !target.positionOverride && autoKey !== target.key && specialistRuneFlightActive(autoKey, now));
          })();
      if (flightActiveForTarget) {
        recordSpecialistRuneClientSkip("in-flight", target, data);
        return;
      }
      const specialistFailure = specialistRuneFailure(state.specialistRuneFailures.get(target.key));
      if (specialistFailure && now - specialistFailure.at < 60_000) {
        recordSpecialistRuneClientSkip(specialistFailure.reason === "riot-key-missing" ? "riot-key-missing-cooldown" : "recent-failure-cooldown", target, data);
        return;
      }
      state.specialistRuneFailures.delete(target.key);
      // 发出明确位置请求时，作废同英雄的 :auto: 在途请求，避免旧 auto 结果乱序覆盖完整缓存。
      if (!target.key.includes(":auto:") && target.championId != null) {
        const autoPrefix = `${target.championId}:auto:`;
        for (const flightKey of [...state.specialistRuneFlights.keys()]) {
          if (!flightKey.startsWith(autoPrefix)) continue;
          state.specialistRuneFlights.delete(flightKey);
          state.specialistRuneFlightTokens?.delete(flightKey);
          state.controllers?.get?.(`live-specialist-runes:${flightKey}`)?.abort?.();
        }
      }
      const gameGeneration = Number(state.liveGameGeneration || 0);
      const keyGeneration = Number(state.riotKeyGeneration || 0);
      const flightToken = (state.specialistRuneFlightSeq = Number(state.specialistRuneFlightSeq || 0) + 1);
      const currentGeneration = () => gameGeneration === Number(state.liveGameGeneration || 0) && keyGeneration === Number(state.riotKeyGeneration || 0);
      const isActiveFlight = () => currentGeneration() && state.specialistRuneFlights.get(target.key) === now && state.specialistRuneFlightTokens?.get(target.key) === flightToken;
      let resolvedKey = target.key;
      const activeTarget = () => {
        const key = specialistRequestTarget(state.live)?.key;
        return key === target.key || key === resolvedKey;
      };
      (state.specialistRuneFlightTokens ||= new Map()).set(target.key, flightToken);
      state.specialistRuneFlights.set(target.key, now);
      if (activeTarget()) renderLive("rune");
      const query = new URLSearchParams({ championId: String(target.championId), position: previewPosition || target.position, progressive: "1" });
      if (previewPosition) {
        query.set("complete", "1");
      } else if (!target.positionOverride && !recommendation?.resolvedPosition && target.tier !== undefined) {
        query.set("resolvePosition", "1");
        query.set("tier", target.tier);
        query.set("gameMode", target.gameMode || "");
        if (String(target.spellKey || "").split("-").includes("11")) query.set("smite", "1");
      }
      let partial = Boolean(previewPosition);
      try {
        let response = await api(`/api/gameplay/specialist-runes?${query}`, {}, `live-specialist-runes:${target.key}`, 30000);
        if (!isActiveFlight()) return;
        if (response?.position) resolvedKey = `${target.championId}:${response.position}`;
        const update = (runes, incomingPreview = isPreviewRunes(runes)) => {
          // preview 或空结果绝不能覆盖已有的完整缓存。
          const canWriteResolved = !hasCompleteRunes(resolvedKey) || (!incomingPreview && runes.length > 0);
          const canWriteTarget = target.key.includes(":auto:") && (!hasCompleteRunes(target.key) || (!incomingPreview && runes.length > 0));
          if (!canWriteResolved && !canWriteTarget) return;
          if (canWriteResolved) {
            const previous = state.specialistRunes.get(resolvedKey);
            retainRuneStarterItems(runes, previous);
            if (partial && activeTarget()) {
              const selected = previous?.find(row => row.key === state.selectedRecommendation);
              const updated = selected && runes.find(({ title, playedAt }) => title === selected.title && playedAt === selected.playedAt);
              if (updated) state.selectedRecommendation = updated.key;
            }
            state.specialistRunes.set(resolvedKey, runes);
            state.specialistRuneFailures.delete(resolvedKey);
          }
          if (canWriteTarget) {
            state.specialistRunes.set(target.key, runes);
            state.specialistRuneFailures.delete(target.key);
          }
          if (runes.length) ensurePerks();
          noteChampSelectReady("specialists_ready", activeTarget());
          if (activeTarget()) renderLive("rune");
        };
        const runes = Array.isArray(response) ? response : Array.isArray(response?.runes) ? response.runes : null;
        if (!runes) throw new Error("绝活哥符文数据不完整");
        const reason = String(response?.reason || "");
        if (partial && !runes.length) throw new Error("绝活哥符文补全失败");
        if (["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable"].includes(reason) || reason.startsWith("upstream-")) {
          // 失败结果不能删除或覆盖已有缓存（尤其是完整缓存与预览缓存）。
          const failure = { reason, at: Date.now() };
          if (!hasCompleteRunes(target.key)) state.specialistRuneFailures.set(target.key, failure);
          if (!hasCompleteRunes(resolvedKey)) state.specialistRuneFailures.set(resolvedKey, failure);
        } else if (reason === "no-position-sample" && !runes.length) {
          const failure = { reason, at: Date.now() };
          if (!hasCompleteRunes(resolvedKey)) {
            state.specialistRuneFailures.set(resolvedKey, failure);
            state.specialistRunes.set(resolvedKey, []);
          }
          if (target.key.includes(":auto:") && !hasCompleteRunes(target.key)) {
            state.specialistRuneFailures.set(target.key, failure);
            state.specialistRunes.set(target.key, []);
          }
        } else {
          update(runes, response?.pending === true || isPreviewRunes(runes));
        }
        if (response?.pending === true && runes.length && !hasCompleteRunes(resolvedKey)) {
          partial = true;
          const complete = new URLSearchParams({ championId: String(target.championId), position: response.position || target.position, progressive: "1", complete: "1" });
          response = await api(`/api/gameplay/specialist-runes?${complete}`, {}, `live-specialist-runes:${target.key}`, 30000);
          if (!isActiveFlight()) return;
          if (!Array.isArray(response?.runes) || !response.runes.length) throw new Error("绝活哥符文补全失败");
          update(response.runes, isPreviewRunes(response.runes));
        }
      } catch (error) {
        if (isActiveFlight() && error.name !== "RequestCancelled") {
          const failure = { reason: "request-failed", at: Date.now() };
          if (!hasCompleteRunes(target.key)) state.specialistRuneFailures.set(target.key, failure);
          if (partial) {
            if (!hasCompleteRunes(resolvedKey)) state.specialistRuneFailures.set(resolvedKey, failure);
            recordSpecialistRuneClientSkip("enrichment-failed", target, data);
          }
        }
      } finally {
        if (currentGeneration() && state.specialistRuneFlights.get(target.key) === now && state.specialistRuneFlightTokens?.get(target.key) === flightToken) {
          state.specialistRuneFlights.delete(target.key);
          state.specialistRuneFlightTokens.delete(target.key);
        }
        if (activeTarget()) renderLive("rune");
      }
    }

    return ensureSpecialistRunes;
  }

  window.deepLegendsSpecialistRunes = Object.freeze({ create });
  window.deepLegendsSections.register("live-specialist-runes", () => {});
})();
