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
      let resolvedPosition = previewPosition || target.position;
      const autoKeyOf = (candidate) => {
        if (!candidate || candidate.championId == null) return "";
        const clientPosition = candidate.clientPosition;
        if (!clientPosition || /^(other|none)$/i.test(clientPosition)) {
          return candidate.tier === undefined ? "" : `${candidate.championId}:auto:${candidate.tier}`;
        }
        return `${candidate.championId}:${clientPosition}`;
      };
      // 当前目标未手动覆盖分路且其 autoKey 正是本次请求 key 时，说明正借用本次 auto 请求的 loading 状态。
      const inheritedActiveTarget = () => {
        if (target.positionOverride) return null;
        const current = specialistRequestTarget(state.live);
        if (!current || current.positionOverride) return null;
        return autoKeyOf(current) === target.key ? current : null;
      };
      const activeTarget = () => {
        const current = specialistRequestTarget(state.live);
        const key = current?.key;
        if (!key) return false;
        if (key === target.key || key === resolvedKey) return true;
        return !target.positionOverride && !current.positionOverride && autoKeyOf(current) === target.key;
      };
      // 响应未携带分路时，把失败状态同步写入借用本次 auto 请求的当前分路 key，确保退出 loading 且可重试。
      const recordFailure = (failure, syncInherited) => {
        if (!hasCompleteRunes(target.key)) state.specialistRuneFailures.set(target.key, failure);
        if (resolvedKey !== target.key && !hasCompleteRunes(resolvedKey)) state.specialistRuneFailures.set(resolvedKey, failure);
        if (!syncInherited) return;
        const inherited = inheritedActiveTarget();
        if (inherited && inherited.key !== target.key && inherited.key !== resolvedKey && !hasCompleteRunes(inherited.key)) {
          state.specialistRuneFailures.set(inherited.key, failure);
        }
      };
      const stopRankRefresh = () => {
        clearTimeout(state.specialistRankTimer);
        state.specialistRankTimer = 0;
        state.specialistRankToken = Number(state.specialistRankToken || 0) + 1;
      };
      stopRankRefresh();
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
        // 若 auto 请求因分路源不可用失败，而推荐结果已先解析出明确分路，则按已知分路补拉一次。
        if (!partial && !response?.position && String(response?.reason || "") === "position-source-unavailable") {
          const inherited = inheritedActiveTarget();
          if (inherited && inherited.key !== target.key && inherited.position && !/^(other|none)$/i.test(inherited.position) && !hasCompleteRunes(inherited.key)) {
            resolvedKey = inherited.key;
            resolvedPosition = inherited.position;
            const retryQuery = new URLSearchParams({ championId: String(target.championId), position: inherited.position, progressive: "1" });
            response = await api(`/api/gameplay/specialist-runes?${retryQuery}`, {}, `live-specialist-runes:${target.key}`, 30000);
            if (!isActiveFlight()) return;
          }
        }
        if (response?.position) {
          resolvedPosition = response.position;
          resolvedKey = `${target.championId}:${response.position}`;
        }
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
        if (["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable", "position-source-unavailable"].includes(reason) || reason.startsWith("upstream-")) {
          // 失败结果不能删除或覆盖已有缓存（尤其是完整缓存与预览缓存）。
          const failureReason = reason === "position-source-unavailable" ? "upstream-error" : reason;
          recordFailure({ reason: failureReason, at: Date.now() }, !response?.position);
        } else if (reason === "no-position-sample" && !runes.length) {
          const failure = { reason, at: Date.now() };
          const writeEmpty = (key) => {
            if (!key || hasCompleteRunes(key)) return;
            state.specialistRuneFailures.set(key, failure);
            state.specialistRunes.set(key, []);
          };
          writeEmpty(resolvedKey);
          if (target.key.includes(":auto:")) writeEmpty(target.key);
          if (!response?.position) {
            const inherited = inheritedActiveTarget();
            if (inherited && inherited.key !== resolvedKey) writeEmpty(inherited.key);
          }
        } else {
          update(runes, response?.pending === true || isPreviewRunes(runes));
        }
        if (response?.pending === true && runes.length && !hasCompleteRunes(resolvedKey)) {
          partial = true;
          const complete = new URLSearchParams({ championId: String(target.championId), position: response.position || resolvedPosition || target.position, progressive: "1", complete: "1" });
          response = await api(`/api/gameplay/specialist-runes?${complete}`, {}, `live-specialist-runes:${target.key}`, 30000);
          if (!isActiveFlight()) return;
          if (!Array.isArray(response?.runes) || !response.runes.length) throw new Error("绝活哥符文补全失败");
          update(response.runes, isPreviewRunes(response.runes));
        }
        // 段位软超时后，后端会异步回填内存缓存；此处静默轮询最多 3 次，仅合并段位，不闪动、不显示加载态。
        if (response?.ranksPending === true && !response?.pending && resolvedPosition) {
          const rankToken = (state.specialistRankToken = Number(state.specialistRankToken || 0) + 1);
          const rankActive = () => !state.destroyed && state.specialistRankToken === rankToken && currentGeneration()
            && state.section === "live" && ["ChampSelect", "InProgress"].includes(state.live?.phase) && activeTarget();
          const pollRanks = (attempt) => {
            if (attempt >= 3 || !rankActive()) return;
            state.specialistRankTimer = setTimeout(async () => {
              state.specialistRankTimer = 0;
              if (!rankActive()) return;
              try {
                const q = new URLSearchParams({ championId: String(target.championId), position: resolvedPosition, progressive: "1", complete: "1" });
                const fresh = await api(`/api/gameplay/specialist-runes?${q}`, {}, `live-specialist-ranks:${resolvedKey}`, 10000);
                if (!rankActive() || !Array.isArray(fresh?.runes)) return;
                const existing = state.specialistRunes.get(resolvedKey);
                if (!Array.isArray(existing) || !existing.length) return;
                const byKey = new Map(fresh.runes.map(r => [String(r.key), r]));
                let changed = false;
                for (const row of existing) {
                  const next = byKey.get(String(row.key));
                  if (!next || Number(next.playedAt) !== Number(row.playedAt)) continue;
                  if (next.opponentTier && next.opponentTier !== row.opponentTier) { row.opponentTier = next.opponentTier; changed = true; }
                  if (next.opponentDivision && next.opponentDivision !== row.opponentDivision) { row.opponentDivision = next.opponentDivision; changed = true; }
                  if (next.opponentWinRate !== undefined && next.opponentWinRate !== row.opponentWinRate) { row.opponentWinRate = next.opponentWinRate; changed = true; }
                }
                if (changed) renderLive("rune");
                if (fresh.ranksPending === true) pollRanks(attempt + 1);
              } catch (_) {
              }
            }, 2000);
          };
          pollRanks(0);
        }
      } catch (error) {
        if (isActiveFlight() && error.name !== "RequestCancelled") {
          const failure = { reason: "request-failed", at: Date.now() };
          recordFailure(failure, !partial || resolvedKey === target.key);
          if (partial) {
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

  // T30：按需加载职业选手符文请求，减轻首屏 gameplay.js 体积预算。
  function createPro({
    state, proRequestTarget, noteChampSelectReady, api, retainRuneStarterItems,
    ensurePerks, ensureItems, renderLive,
  }) {
    async function ensureProRunes(data, force = false) {
      if (state.destroyed) return;
      const target = proRequestTarget(data);
      if (!target || state.proRuneFlights.has(target.key)) return;
      const cached = state.proRunes.get(target.key);
      if (!force && cached && Date.now() - cached.receivedAt < (cached.preparing || cached.outcomesLoading ? 3000 : cached.reason ? 60000 : 300000)) { if (!cached.preparing && !cached.outcomesLoading && !cached.stale && !cached.reason) noteChampSelectReady("pros_ready", proRequestTarget(state.live)?.key === target.key); return; }
      const generation = Number(state.liveGameGeneration || 0);
      const cancelRetries = (state.proRuneCancelRetries ||= new Map());
      const retryPrefix = `${generation}:`;
      const retryKey = `${retryPrefix}${target.key}`;
      if (force) cancelRetries.delete(retryKey);
      state.proRuneFlights.set(target.key, true);
      let cancelled = false;
      try {
        const query = new URLSearchParams({ championId: String(target.championId), position: target.position || "", ...(force ? { refresh: "1" } : {}) });
        const response = await api(`/api/gameplay/pro-runes?${query}`, {}, `live-pro-runes:${target.key}`, 28000);
        if (state.destroyed || generation !== Number(state.liveGameGeneration || 0)) return;
        if (!Array.isArray(response?.pros)) throw new Error("职业符文数据不完整");
        retainRuneStarterItems(response.pros, cached?.pros);
        if (!response.preparing && !response.outcomesLoading && !response.stale && !response.reason) noteChampSelectReady("pros_ready", proRequestTarget(state.live)?.key === target.key);
        cancelRetries.delete(retryKey);
        state.proRunes.set(target.key, { ...response, receivedAt: Date.now() });
        if (response.pros.length) { ensurePerks(); ensureItems(); }
      } catch (error) {
        if (state.destroyed || generation !== Number(state.liveGameGeneration || 0)) return;
        if (error?.name === "RequestCancelled") { cancelled = true; return; }
        cancelRetries.delete(retryKey);
        state.proRunes.set(target.key, { ...cached, pros: cached?.pros || [], stale: true, reason: "network-unavailable", receivedAt: Date.now() });
      } finally {
        if (generation === Number(state.liveGameGeneration || 0)) {
          state.proRuneFlights.delete(target.key);
          if (!state.destroyed && proRequestTarget(state.live)?.key === target.key) {
            clearTimeout(state.proRuneTimer);
            state.proRuneTimer = 0;
            let entry = state.proRunes.get(target.key);
            if (!entry && cancelled) {
              // 清理跨局遗留计数，防止 map 长期累积。
              for (const k of [...cancelRetries.keys()]) if (!k.startsWith(retryPrefix)) cancelRetries.delete(k);
              // 同局 RequestCancelled 且尚无结果时，最多退避自愈重试 3 次（3.2s → 6.4s → 12.8s），超限后落入可手动重试态，避免死循环。
              const attempt = Number(cancelRetries.get(retryKey) || 0) + 1;
              if (attempt <= 3) {
                cancelRetries.set(retryKey, attempt);
                const delay = 3200 * (2 ** (attempt - 1));
                renderLive("rune");
                state.proRuneTimer = setTimeout(() => {
                  if (!state.destroyed && state.section === "live" && generation === Number(state.liveGameGeneration || 0)) void ensureProRunes(state.live);
                }, delay);
              } else {
                cancelRetries.delete(retryKey);
                entry = { pros: [], stale: true, reason: "network-unavailable", receivedAt: Date.now() };
                state.proRunes.set(target.key, entry);
                renderLive("rune");
              }
            } else {
              if (entry) cancelRetries.delete(retryKey);
              renderLive("rune");
              if (entry) {
                state.proRuneTimer = setTimeout(() => {
                  if (!state.destroyed && state.section === "live" && generation === Number(state.liveGameGeneration || 0)) void ensureProRunes(state.live);
                }, entry.preparing || entry.outcomesLoading ? 3200 : 300000);
              }
            }
          }
        }
      }
    }

    return ensureProRunes;
  }

  // T30：将对局推荐的慢依赖增量补齐结果（counters / item_depths）无闪烁合并进首帧快照，
  // 绝不清除或降级已显示的符文与已有有效装备选项。
  function mergeRecommendationSupplement(previous, incoming) {
    if (!previous || typeof previous !== "object") return incoming;
    if (!incoming || typeof incoming !== "object") return previous;
    const prevRunes = previous.runes || {};
    const nextRunes = incoming.runes || {};
    const mergedRunes = {
      ...prevRunes,
      ...nextRunes,
      opgg: Array.isArray(nextRunes.opgg) && nextRunes.opgg.length ? nextRunes.opgg : (prevRunes.opgg || []),
      specialists: Array.isArray(nextRunes.specialists) && nextRunes.specialists.length ? nextRunes.specialists : (prevRunes.specialists || []),
      pros: Array.isArray(nextRunes.pros) && nextRunes.pros.length ? nextRunes.pros : (prevRunes.pros || []),
    };
    const prevHero = previous.hero || {};
    const nextHero = incoming.hero || {};
    const mergedHero = {
      ...prevHero,
      ...nextHero,
      strongAgainst: Array.isArray(nextHero.strongAgainst) && nextHero.strongAgainst.length ? nextHero.strongAgainst : (prevHero.strongAgainst || []),
      weakAgainst: Array.isArray(nextHero.weakAgainst) && nextHero.weakAgainst.length ? nextHero.weakAgainst : (prevHero.weakAgainst || []),
    };
    const prevBuild = previous.build || {};
    const nextBuild = incoming.build || {};
    const preferList = (nextList, prevList) => (Array.isArray(nextList) && nextList.length ? nextList : (prevList || []));
    const mergedBuild = {
      ...prevBuild,
      ...nextBuild,
      spellOptions: preferList(nextBuild.spellOptions, prevBuild.spellOptions),
      starterOptions: preferList(nextBuild.starterOptions, prevBuild.starterOptions),
      bootOptions: preferList(nextBuild.bootOptions, prevBuild.bootOptions),
      coreOptions: preferList(nextBuild.coreOptions, prevBuild.coreOptions),
      fourthOptions: preferList(nextBuild.fourthOptions, prevBuild.fourthOptions),
      fifthOptions: preferList(nextBuild.fifthOptions, prevBuild.fifthOptions),
      sixthOptions: preferList(nextBuild.sixthOptions, prevBuild.sixthOptions),
      prismOptions: preferList(nextBuild.prismOptions, prevBuild.prismOptions),
    };
    const keptFourth = !(Array.isArray(nextBuild.fourthOptions) && nextBuild.fourthOptions.length) && Array.isArray(prevBuild.fourthOptions) && prevBuild.fourthOptions.length > 0;
    const keptFifth = !(Array.isArray(nextBuild.fifthOptions) && nextBuild.fifthOptions.length) && Array.isArray(prevBuild.fifthOptions) && prevBuild.fifthOptions.length > 0;
    const keptSixth = !(Array.isArray(nextBuild.sixthOptions) && nextBuild.sixthOptions.length) && Array.isArray(prevBuild.sixthOptions) && prevBuild.sixthOptions.length > 0;
    if (keptFourth) mergedBuild.fourthSample = prevBuild.fourthSample;
    if (keptFifth) mergedBuild.fifthSample = prevBuild.fifthSample;
    if (keptSixth) mergedBuild.sixthSample = prevBuild.sixthSample;
    const nextHasAnyDepth = Boolean(nextBuild.fourthOptions?.length || nextBuild.fifthOptions?.length || nextBuild.sixthOptions?.length);
    if ((keptFourth || keptFifth || keptSixth) && !nextHasAnyDepth) {
      if (prevBuild.itemSource) mergedBuild.itemSource = prevBuild.itemSource;
      if (prevBuild.itemWindow) mergedBuild.itemWindow = prevBuild.itemWindow;
      if (prevBuild.itemChainStatus === "ready") mergedBuild.itemChainStatus = "ready";
    } else if ((keptFourth || keptFifth || keptSixth) && prevBuild.itemChainStatus === "ready" && mergedBuild.itemChainStatus !== "ready") {
      mergedBuild.itemChainStatus = "ready";
    }
    return {
      ...previous,
      ...incoming,
      traceId: previous.traceId || incoming.traceId,
      recommendationKey: previous.recommendationKey || incoming.recommendationKey,
      positions: Array.isArray(incoming.positions) && incoming.positions.length ? incoming.positions : (previous.positions || []),
      runes: mergedRunes,
      hero: mergedHero,
      build: mergedBuild,
      detailsPending: Boolean(incoming.detailsPending),
    };
  }

  function defaultUsableRecommendations(recommendations) {
    if (!recommendations || typeof recommendations !== "object") return false;
    return ["runes", "build", "hero", "augments"].some((key) => {
      const branch = recommendations[key];
      if (Array.isArray(branch)) return branch.length > 0;
      if (!branch || typeof branch !== "object") return false;
      return Object.keys(branch).some((childKey) => {
        const value = branch[childKey];
        return Array.isArray(value) ? value.length > 0 : value != null && (typeof value !== "object" || Object.keys(value).length > 0);
      });
    });
  }

  // 清理挂起的 supplement 重试定时器与 flight 记账；传入 targetKey 时仅清该目标并中止其在途请求。
  function cancelAll(state, targetKey) {
    if (!targetKey && state) {
      clearTimeout(state.proRuneTimer);
      state.proRuneTimer = 0;
      state.proRuneCancelRetries?.clear?.();
      clearTimeout(state.specialistRankTimer);
      state.specialistRankTimer = 0;
      state.specialistRankToken = Number(state.specialistRankToken || 0) + 1;
    }
    const flights = state?.liveRecommendationSupplementFlights;
    if (flights?.entries) {
      for (const [key, entry] of [...flights.entries()]) {
        if (targetKey && entry?.key !== targetKey && !key.endsWith(`:${targetKey}`)) continue;
        if (entry && typeof entry === "object") entry.cancelled = true;
        clearTimeout(entry?.timer);
        flights.delete(key);
      }
    }
    if (targetKey) {
      state?.controllers?.get?.(`live-recommendations-supplement:${targetKey}`)?.abort?.();
    }
  }

  // T30：首帧符文显示后，静默发起 supplement=1 增量补齐请求，不触发 loading 遮罩；
  // 达到重试上限、因切英雄跳过、或同局被取消时一律收敛为 detailsPending:false / itemChainStatus:"unavailable"。
  async function supplementRecommendation(target, baseQuery, gameGeneration, deps = {}, attempt = 0) {
    const state = deps.state;
    const targetKey = target?.key;
    if (!state || state.destroyed || !targetKey || gameGeneration !== Number(state.liveGameGeneration || 0)) return;
    const settlePending = () => {
      if (state.destroyed || gameGeneration !== Number(state.liveGameGeneration || 0)) return;
      const previous = state.liveRecommendations?.get?.(targetKey);
      if (!previous?.detailsPending) return;
      const settled = { ...previous, detailsPending: false };
      if (settled.build?.itemChainStatus === "pending") {
        settled.build = { ...settled.build, itemChainStatus: "unavailable" };
      }
      state.liveRecommendations.set(targetKey, settled);
      if (!deps.target || deps.target(state.live)?.key === targetKey) {
        deps.render?.("recommendation");
      }
    };
    if (attempt >= 2) {
      settlePending();
      return;
    }
    const flights = (state.liveRecommendationSupplementFlights ||= new Map());
    const flightKey = `${gameGeneration}:${targetKey}`;
    if (flights.has(flightKey)) return;
    const flightEntry = { key: targetKey, timer: 0, cancelled: false };
    flights.set(flightKey, flightEntry);
    const query = baseQuery
      ? new URLSearchParams(baseQuery)
      : new URLSearchParams({
          championId: String(target.championId || 0),
          position: target.position || "other",
          queueId: String(target.queueId || 0),
          gameMode: target.gameMode || "",
          mapId: String(target.mapId || 0),
          tier: target.tier || "",
          recommendationKey: targetKey,
        });
    query.set("supplement", "1");
    const currentCached = state.liveRecommendations?.get?.(targetKey);
    // 冷门分路自动回退时直接使用后端解析后的 resolvedPosition，避免 supplement 先等错误分路；
    // 若用户显式手动覆盖了分路（positionOverride），仍尊重用户选择。
    if (currentCached?.resolvedPosition && !target?.positionOverride) {
      query.set("position", currentCached.resolvedPosition);
    }
    let scheduleRetry = false;
    try {
      const response = await deps.api(`/api/gameplay/recommendations?${query}`, { priority: "low" }, `live-recommendations-supplement:${targetKey}`, 12000);
      if (flightEntry.cancelled || state.destroyed || gameGeneration !== Number(state.liveGameGeneration || 0)) return;
      const incoming = response?.recommendations;
      const isUsable = typeof deps.usable === "function" ? deps.usable : defaultUsableRecommendations;
      if (!incoming || !isUsable(incoming)) {
        settlePending();
        return;
      }
      const previous = state.liveRecommendations.get(targetKey);
      const merged = mergeRecommendationSupplement(previous, incoming);
      if (merged.detailsPending) {
        if (attempt + 1 < 2) {
          scheduleRetry = true;
        } else {
          // 第 2 次 supplement 仍未完成时强制收敛，禁止 UI 永久卡在「正在补充…」。
          merged.detailsPending = false;
          if (merged.build?.itemChainStatus === "pending") {
            merged.build = { ...merged.build, itemChainStatus: "unavailable" };
          }
        }
      }
      state.liveRecommendations.set(targetKey, merged);
      if (!deps.target || deps.target(state.live)?.key === targetKey) {
        deps.render?.("recommendation");
      }
    } catch (_) {
      // 同局内无论网络失败还是被取消（含 RequestCancelled）均须收敛 pending；
      // 跨局、页面卸载或被 refresh 主动取代的旧 flight 直接退出。
      if (!flightEntry.cancelled && !state.destroyed && gameGeneration === Number(state.liveGameGeneration || 0)) {
        settlePending();
      }
    } finally {
      if (!flightEntry.cancelled && scheduleRetry && !state.destroyed && gameGeneration === Number(state.liveGameGeneration || 0)) {
        flightEntry.timer = setTimeout(() => {
          if (flights.get(flightKey) === flightEntry) flights.delete(flightKey);
          if (flightEntry.cancelled || state.destroyed || gameGeneration !== Number(state.liveGameGeneration || 0)) return;
          if (deps.target && deps.target(state.live)?.key !== targetKey) {
            // 补齐重试期间玩家已切英雄：跳过请求并立即收敛旧英雄缓存，防止切回后永久卡住。
            settlePending();
            return;
          }
          void supplementRecommendation(target, query, gameGeneration, deps, attempt + 1);
        }, 600);
      } else if (flights.get(flightKey) === flightEntry) {
        flights.delete(flightKey);
      }
    }
  }

  window.deepLegendsSpecialistRunes = Object.freeze({ create, createPro, mergeRecommendationSupplement, supplementRecommendation, cancelAll });
  window.deepLegendsSections.register("live-specialist-runes", () => {});
})();
