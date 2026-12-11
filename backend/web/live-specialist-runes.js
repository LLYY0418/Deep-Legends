(() => {
  "use strict";

  function create({
    state, specialistRequestTarget, recommendationQueueHasTopPlayers, recordSpecialistRuneClientSkip,
    liveRecommendationsFor, noteChampSelectReady, specialistRuneFlightActive, specialistRuneFailure,
    renderLive, api, retainRuneStarterItems, ensurePerks,
  }) {
    async function ensureSpecialistRunes(data) {
      const target = specialistRequestTarget(data);
      if (!target) { recordSpecialistRuneClientSkip("no-target", null, data); return; }
      if (!recommendationQueueHasTopPlayers(data)) { recordSpecialistRuneClientSkip("no-top-players", target, data); return; }
      const recommendation = liveRecommendationsFor(data);
      const embedded = recommendation?.runes?.specialists;
      if (Array.isArray(embedded) && embedded.length) { noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key); recordSpecialistRuneClientSkip("embedded", target, data); return; }
      const cached = state.specialistRunes.get(target.key);
      const previewPosition = cached?.[0]?.key?.startsWith("specialist-preview-") ? cached[0].position : "";
      if (cached && !previewPosition) {
        if (!state.specialistRuneFailures.has(target.key)) noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key);
        recordSpecialistRuneClientSkip(cached.length ? "cached" : "cached-empty", target, data);
        return;
      }
      const now = Date.now();
      const clientPosition = target.clientPosition;
      const autoKey = !clientPosition || /^(other|none)$/i.test(clientPosition)
        ? `${target.championId}:auto:${target.tier}` : `${target.championId}:${clientPosition}`;
      if (specialistRuneFlightActive(target.key, now) ||
          (recommendation?.resolvedPosition && !target.positionOverride && autoKey !== target.key && specialistRuneFlightActive(autoKey, now))) {
        recordSpecialistRuneClientSkip("in-flight", target, data);
        return;
      }
      const specialistFailure = specialistRuneFailure(state.specialistRuneFailures.get(target.key));
      if (specialistFailure && now - specialistFailure.at < 60_000) {
        recordSpecialistRuneClientSkip(specialistFailure.reason === "riot-key-missing" ? "riot-key-missing-cooldown" : "recent-failure-cooldown", target, data);
        return;
      }
      state.specialistRuneFailures.delete(target.key);
      const gameGeneration = Number(state.liveGameGeneration || 0);
      const keyGeneration = Number(state.riotKeyGeneration || 0);
      const currentGeneration = () => gameGeneration === Number(state.liveGameGeneration || 0) && keyGeneration === Number(state.riotKeyGeneration || 0);
      let resolvedKey = target.key;
      const activeTarget = () => {
        const key = specialistRequestTarget(state.live)?.key;
        return key === target.key || key === resolvedKey;
      };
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
        if (!currentGeneration()) return;
        if (response?.position) resolvedKey = `${target.championId}:${response.position}`;
        const update = (runes) => {
          const previous = state.specialistRunes.get(resolvedKey);
          retainRuneStarterItems(runes, previous);
          if (partial && activeTarget()) {
            const selected = previous?.find(row => row.key === state.selectedRecommendation);
            const updated = selected && runes.find(({ title, playedAt }) => title === selected.title && playedAt === selected.playedAt);
            if (updated) state.selectedRecommendation = updated.key;
          }
          state.specialistRunes.set(resolvedKey, runes);
          if (target.key.includes(":auto:")) state.specialistRunes.set(target.key, runes);
          state.specialistRuneFailures.delete(resolvedKey);
          state.specialistRuneFailures.delete(target.key);
          if (runes.length) ensurePerks();
          noteChampSelectReady("specialists_ready", activeTarget());
          if (activeTarget()) renderLive("rune");
        };
        const runes = Array.isArray(response) ? response : Array.isArray(response?.runes) ? response.runes : null;
        if (!runes) throw new Error("绝活哥符文数据不完整");
        const reason = String(response?.reason || "");
        if (partial && !runes.length) throw new Error("绝活哥符文补全失败");
        if (["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable"].includes(reason) || reason.startsWith("upstream-")) {
          const failure = { reason, at: Date.now() };
          state.specialistRuneFailures.set(target.key, failure);
          state.specialistRuneFailures.set(resolvedKey, failure);
          state.specialistRunes.delete(resolvedKey);
        } else if (reason === "no-position-sample" && !runes.length) {
          const failure = { reason, at: Date.now() };
          state.specialistRuneFailures.set(resolvedKey, failure);
          state.specialistRunes.set(resolvedKey, []);
          if (target.key.includes(":auto:")) {
            state.specialistRuneFailures.set(target.key, failure);
            state.specialistRunes.set(target.key, []);
          }
        } else {
          update(runes);
        }
        if (response?.pending === true && runes.length) {
          partial = true;
          const complete = new URLSearchParams({ championId: String(target.championId), position: response.position || target.position, progressive: "1", complete: "1" });
          response = await api(`/api/gameplay/specialist-runes?${complete}`, {}, `live-specialist-runes:${target.key}`, 30000);
          if (!currentGeneration()) return;
          if (!Array.isArray(response?.runes) || !response.runes.length) throw new Error("绝活哥符文补全失败");
          update(response.runes);
        }
      } catch (error) {
        if (currentGeneration() && error.name !== "RequestCancelled") {
          const failure = { reason: "request-failed", at: Date.now() };
          state.specialistRuneFailures.set(target.key, failure);
          if (partial) {
            state.specialistRuneFailures.set(resolvedKey, failure);
            recordSpecialistRuneClientSkip("enrichment-failed", target, data);
          }
        }
      } finally {
        if (currentGeneration() && state.specialistRuneFlights.get(target.key) === now) state.specialistRuneFlights.delete(target.key);
        if (activeTarget()) renderLive("rune");
      }
    }

    return ensureSpecialistRunes;
  }

  window.deepLegendsSpecialistRunes = Object.freeze({ create });
  window.deepLegendsSections.register("live-specialist-runes", () => {});
})();
