(() => {
  "use strict";

  function create({
    state, specialistRequestTarget, recommendationQueueHasTopPlayers, recordSpecialistRuneClientSkip,
    liveRecommendationsFor, noteChampSelectReady, specialistRuneFlightActive, specialistRuneTargetFlightActive,
    specialistRuneFailure, renderLive, api, retainRuneStarterItems, ensurePerks,
    setTimeout: setTimerFn, clearTimeout: clearTimerFn, document: docOverride,
  }) {
    async function ensureSpecialistRunes(data) {
      const options = arguments[1] || {};
      const _setTimer = typeof setTimerFn === "function" ? setTimerFn : (...args) => setTimeout(...args);
      const _clearTimer = typeof clearTimerFn === "function" ? clearTimerFn : (id) => clearTimeout(id);
      const _doc = typeof docOverride !== "undefined" && docOverride ? docOverride : (typeof document !== "undefined" ? document : null);
      state._clearSpecialistWaitTimer = _clearTimer;
      const waitTimers = (state.specialistWaitTimers ||= new Map());
      const clearWaitTimer = (key) => {
        if (!key) return;
        const id = waitTimers.get(key);
        if (id) { _clearTimer(id); waitTimers.delete(key); }
      };
      const clearOtherWaitTimers = (keepKeys) => {
        for (const waitKey of [...waitTimers.keys()]) {
          if (!keepKeys || !keepKeys.has(waitKey)) clearWaitTimer(waitKey);
        }
      };
      const target = specialistRequestTarget(data);
      if (!target) { clearOtherWaitTimers(null); recordSpecialistRuneClientSkip("no-target", null, data); return; }
      if (!recommendationQueueHasTopPlayers(data)) { clearOtherWaitTimers(null); recordSpecialistRuneClientSkip("no-top-players", target, data); return; }
      const recommendation = liveRecommendationsFor(data);
      const embedded = recommendation?.runes?.specialists;
      if (Array.isArray(embedded) && embedded.length) { clearOtherWaitTimers(null); noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key); recordSpecialistRuneClientSkip("embedded", target, data); return; }

      const isManualRetry = options?.retry === true;
      const playersStore = (state.specialistPlayers ||= new Map());
      const pendingStore = (state.specialistPending ||= new Map());
      const flightPlayers = (state.specialistRuneFlightPlayers ||= new Map());
      const playerFailures = (state.specialistPlayerFailures ||= new Map());
      const playerTabKeyOf = (p) => {
        if (!p) return "";
        return p.playerName && p.tagLine ? `${p.playerName}#${p.tagLine}` : String(p.playerName || "");
      };
      const resolveSelectedPlayerIndex = (key) => {
        if (Number.isInteger(options?.playerIndex) && options.playerIndex >= 0) return options.playerIndex;
        const list = playersStore.get(key);
        if (!Array.isArray(list) || !list.length) return 0;
        const activeTab = state.specialistPlayerTabs?.get?.(key) || "";
        if (activeTab) {
          const hit = list.find((p) => playerTabKeyOf(p) === activeTab);
          if (hit && Number.isInteger(Number(hit.index)) && Number(hit.index) >= 0) return Number(hit.index);
        }
        const firstIdx = Number(list[0]?.index);
        return Number.isInteger(firstIdx) && firstIdx >= 0 ? firstIdx : 0;
      };
      const requestedPlayerIndex = resolveSelectedPlayerIndex(target.key);

      const isPreviewRunes = (rows) => Array.isArray(rows) && rows.some(row => String(row?.key || "").startsWith("specialist-preview-"));
      const hasCompleteRunes = (key) => {
        const existing = state.specialistRunes.get(key);
        return Array.isArray(existing) && existing.length > 0 && !isPreviewRunes(existing);
      };
      const cached = state.specialistRunes.get(target.key);
      const cachedPlayers = playersStore.get(target.key);
      const previewPosition = cached?.[0]?.key?.startsWith("specialist-preview-") ? cached[0].position : "";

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

      // 同一目标进行中的手动重试合并成一次；非重试时若同一选手在途也直接跳过。
      if (flightActiveForTarget) {
        const inFlightPlayer = flightPlayers.get(target.key);
        if (isManualRetry || inFlightPlayer === undefined || inFlightPlayer === requestedPlayerIndex) {
          recordSpecialistRuneClientSkip("in-flight", target, data);
          return;
        }
        // 切到另一位选手时中止旧选手的在途请求，立即扫描当前选手。
        state.specialistRuneFlights.delete(target.key);
        state.specialistRuneFlightTokens?.delete(target.key);
        flightPlayers.delete(target.key);
        state.controllers?.get?.(`live-specialist-runes:${target.key}`)?.abort?.();
      }

      // 切到别的选手时，在任何提前 return 之前清掉另一位选手遗留的等待定时器与 pending 状态。
      const relatedKeys = new Set([target.key]);
      if (recommendation?.resolvedPosition && !target.positionOverride && target.championId != null) {
        relatedKeys.add(`${target.championId}:${recommendation.resolvedPosition}`);
      }
      if (!target.positionOverride && target.championId != null) {
        const cp = target.clientPosition;
        const ak = !cp || /^(other|none)$/i.test(cp)
          ? (target.tier === undefined ? "" : `${target.championId}:auto:${target.tier}`)
          : `${target.championId}:${cp}`;
        if (ak) relatedKeys.add(ak);
      }
      // 切到别的英雄时，在任何提前 return（含命中缓存）之前清掉其他目标遗留的等待定时器。
      clearOtherWaitTimers(relatedKeys);
      for (const relKey of relatedKeys) {
        const prevPending = pendingStore.get(relKey);
        if (prevPending && prevPending.playerIndex != null && Number(prevPending.playerIndex) !== requestedPlayerIndex) {
          clearWaitTimer(relKey);
          pendingStore.delete(relKey);
        }
      }

      const hasRoster = Array.isArray(cachedPlayers) && cachedPlayers.length > 0;
      const parseRawFailure = (raw) => {
        if (!raw) return null;
        const parsed = specialistRuneFailure(raw);
        if (!parsed) return null;
        const playerIdx = typeof raw === "object" && raw !== null && raw.playerIndex != null && Number.isInteger(Number(raw.playerIndex))
          ? Number(raw.playerIndex)
          : null;
        return { ...parsed, playerIndex: playerIdx };
      };

      if (!isManualRetry) {
        if (hasRoster) {
          const currentPlayer = cachedPlayers.find((p) => Number(p?.index) === requestedPlayerIndex);
          const pendingInfo = pendingStore.get(target.key);
          const waitingForCurrent = pendingInfo && Number(pendingInfo.playerIndex) === requestedPlayerIndex && pendingInfo.waitSeconds > 0;
          if (waitingForCurrent) {
            recordSpecialistRuneClientSkip("waiting-quota", target, data);
            return;
          }
          if (currentPlayer && (currentPlayer.state === "ready" || currentPlayer.state === "empty") && !previewPosition) {
            if (!state.specialistRuneFailures.has(target.key)) noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key);
            recordSpecialistRuneClientSkip(currentPlayer.state === "ready" ? "cached" : "cached-empty", target, data);
            return;
          }
        } else if (cached && !previewPosition) {
          if (!state.specialistRuneFailures.has(target.key)) noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key);
          recordSpecialistRuneClientSkip(cached.length ? "cached" : "cached-empty", target, data);
          return;
        }
        // 失败冷却按选手隔离：全局原因仍拦截所有选手，非全局原因在已有选手名册时仅拦截同一选手。
        const rawTargetFailure = parseRawFailure(state.specialistRuneFailures.get(target.key));
        const rawPlayerFailure = hasRoster ? parseRawFailure(playerFailures.get(`${target.key}#${requestedPlayerIndex}`)) : null;
        const activeFailure = (() => {
          if (rawTargetFailure && ["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable"].includes(rawTargetFailure.reason)) return rawTargetFailure;
          if (hasRoster) {
            if (rawPlayerFailure) return rawPlayerFailure;
            if (rawTargetFailure && (rawTargetFailure.playerIndex === null || rawTargetFailure.playerIndex === requestedPlayerIndex)) return rawTargetFailure;
            return null;
          }
          return rawTargetFailure;
        })();
        if (activeFailure && now - activeFailure.at < 60_000) {
          recordSpecialistRuneClientSkip(activeFailure.reason === "riot-key-missing" ? "riot-key-missing-cooldown" : "recent-failure-cooldown", target, data);
          return;
        }
      }

      if (isManualRetry || !hasRoster) {
        state.specialistRuneFailures.delete(target.key);
      } else {
        const curRaw = parseRawFailure(state.specialistRuneFailures.get(target.key));
        if (curRaw && (curRaw.playerIndex === null || curRaw.playerIndex === requestedPlayerIndex)) {
          state.specialistRuneFailures.delete(target.key);
        }
      }
      playerFailures.delete(`${target.key}#${requestedPlayerIndex}`);
      clearWaitTimer(target.key);
      // 切英雄或发出明确位置请求时，中止其他目标的旧在途请求并清理其等待定时器。
      for (const flightKey of [...state.specialistRuneFlights.keys()]) {
        if (flightKey === target.key) continue;
        state.specialistRuneFlights.delete(flightKey);
        state.specialistRuneFlightTokens?.delete(flightKey);
        flightPlayers.delete(flightKey);
        state.controllers?.get?.(`live-specialist-runes:${flightKey}`)?.abort?.();
      }
      for (const waitKey of [...waitTimers.keys()]) {
        if (waitKey !== target.key) clearWaitTimer(waitKey);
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
        const tagged = failure && typeof failure === "object" ? { ...failure, playerIndex: requestedPlayerIndex } : failure;
        if (!hasCompleteRunes(target.key)) state.specialistRuneFailures.set(target.key, tagged);
        if (resolvedKey !== target.key && !hasCompleteRunes(resolvedKey)) state.specialistRuneFailures.set(resolvedKey, tagged);
        if (tagged && typeof tagged === "object") {
          playerFailures.set(`${target.key}#${requestedPlayerIndex}`, tagged);
          if (resolvedKey !== target.key) playerFailures.set(`${resolvedKey}#${requestedPlayerIndex}`, tagged);
        }
        if (!syncInherited) return;
        const inherited = inheritedActiveTarget();
        if (inherited && inherited.key !== target.key && inherited.key !== resolvedKey && !hasCompleteRunes(inherited.key)) {
          state.specialistRuneFailures.set(inherited.key, tagged);
        }
      };
      const savePlayers = (list) => {
        if (!Array.isArray(list) || !list.length) return;
        playersStore.set(resolvedKey, list);
        if (target.key !== resolvedKey && target.key.includes(":auto:")) playersStore.set(target.key, list);
      };
      const setPendingState = (info) => {
        if (!info) {
          pendingStore.delete(resolvedKey);
          if (target.key !== resolvedKey) pendingStore.delete(target.key);
          return;
        }
        pendingStore.set(resolvedKey, info);
        if (target.key !== resolvedKey && target.key.includes(":auto:")) pendingStore.set(target.key, info);
      };
      const scheduleQuotaWait = (waitSec) => {
        const delayMs = Math.max(1000, Math.min((waitSec + 1) * 1000, waitSec * 1000));
        state.specialistRuneFailures.delete(target.key);
        state.specialistRuneFailures.delete(resolvedKey);
        setPendingState({ playerIndex: requestedPlayerIndex, pending: true, waitSeconds: waitSec });
        clearWaitTimer(resolvedKey);
        clearWaitTimer(target.key);
        const timerKey = resolvedKey;
        const timerId = _setTimer(() => {
          waitTimers.delete(timerKey);
          setPendingState(null);
          if (state.destroyed || !currentGeneration()) return;
          // 窗口隐藏或不在对局页时不发请求也不重排，待回到对局页或窗口恢复由对局刷新自动继续。
          if (_doc?.hidden || state.section !== "live") return;
          if (activeTarget()) {
            void ensureSpecialistRunes(state.live, { playerIndex: requestedPlayerIndex });
          }
        }, delayMs);
        waitTimers.set(timerKey, timerId);
        if (activeTarget()) renderLive("rune");
      };
      const stopRankRefresh = () => {
        clearTimeout(state.specialistRankTimer);
        state.specialistRankTimer = 0;
        state.specialistRankToken = Number(state.specialistRankToken || 0) + 1;
      };
      stopRankRefresh();
      (state.specialistRuneFlightTokens ||= new Map()).set(target.key, flightToken);
      state.specialistRuneFlights.set(target.key, now);
      flightPlayers.set(target.key, requestedPlayerIndex);
      if (activeTarget()) renderLive("rune");
      const query = new URLSearchParams({
        championId: String(target.championId),
        position: previewPosition || target.position,
        progressive: "1",
        player: String(requestedPlayerIndex),
      });
      if (isManualRetry) query.set("retry", "1");
      if (previewPosition) {
        query.set("complete", "1");
        query.set("since", "0");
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
            const retryQuery = new URLSearchParams({ championId: String(target.championId), position: inherited.position, progressive: "1", player: String(requestedPlayerIndex) });
            if (isManualRetry) retryQuery.set("retry", "1");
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
            // 增量追加或预览转正式时，保留用户已选中的符文行，不因键变更重置选择。
            if (activeTarget() && Array.isArray(previous) && previous.length && state.selectedRecommendation) {
              const selected = previous.find((row) => String(row?.key || "") === String(state.selectedRecommendation));
              if (selected && !runes.some((row) => String(row?.key || "") === String(state.selectedRecommendation))) {
                const selected_id = rowIdentityOf(selected);
                const updated = runes.find((row) => rowIdentityOf(row) === selected_id || (row.title === selected.title && Number(row.playedAt) === Number(selected.playedAt)));
                if (updated?.key) state.selectedRecommendation = String(updated.key);
              }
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
        const hasPlayersRoster = (resp) => Array.isArray(resp?.players) && resp.players.length > 0;
        const isFailureReason = (r) => ["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable", "position-source-unavailable", "rate-limited"].includes(r) || r.startsWith("upstream-");
        // 读取响应顶层数字 revision（旧响应无此字段时返回 null）。
        const read_revision = (resp) => (
          typeof resp?.revision === "number" && Number.isFinite(resp.revision) && resp.revision >= 0
            ? Math.floor(resp.revision)
            : null
        );
        // 判断目标选手是否仍在扫描中（pending 针对目标选手，终态 ready/empty/failed 立即收敛）。
        const is_target_pending = (resp) => {
          if (resp?.pending !== true) return false;
          if (hasPlayersRoster(resp)) {
            const entry = resp.players.find((p) => Number(p?.index) === requestedPlayerIndex);
            if (entry && ["ready", "empty", "failed"].includes(String(entry.state || ""))) return false;
            return true;
          }
          if (read_revision(resp) !== null) return true;
          return !hasCompleteRunes(resolvedKey);
        };
        const write_empty_sample = (resp) => {
          const failure = { reason: "no-position-sample", at: Date.now() };
          const write_empty = (key) => {
            if (!key || hasCompleteRunes(key)) return;
            state.specialistRuneFailures.set(key, failure);
            state.specialistRunes.set(key, []);
          };
          write_empty(resolvedKey);
          if (target.key.includes(":auto:")) write_empty(target.key);
          if (!resp?.position) {
            const inherited = inheritedActiveTarget();
            if (inherited && inherited.key !== resolvedKey) write_empty(inherited.key);
          }
        };
        // 按目标选手合并连续完整前缀：已显示行保序不闪，新增行按对局时间从新到旧稳定追加，保留其他选手缓存。
        const merge_specialist_runes = (previous_rows, incoming_rows, is_streaming_pending, roster_players) => {
          const incoming_list = Array.isArray(incoming_rows) ? incoming_rows : [];
          if (!incoming_list.length) return [];
          if (isPreviewRunes(incoming_list)) return incoming_list;
          const prev_list = Array.isArray(previous_rows) && !isPreviewRunes(previous_rows) ? previous_rows : [];
          const roster = Array.isArray(roster_players) && roster_players.length ? roster_players : (playersStore.get(resolvedKey) || []);
          const target_entry = roster.find((p) => Number(p?.index) === requestedPlayerIndex) || null;
          const target_tab_key = playerTabKeyOf(target_entry);
          const is_target_row = (row) => {
            if (!row) return false;
            if (row.playerIndex != null && Number.isInteger(Number(row.playerIndex))) {
              return Number(row.playerIndex) === requestedPlayerIndex;
            }
            if (target_tab_key) return playerTabKeyOf(row) === target_tab_key;
            return !roster.length;
          };
          const row_sig = (row) => {
            const id = rowIdentityOf(row);
            return id !== "\u00000" ? id : String(row?.key || "");
          };

          const incoming_others = [];
          const incoming_target = [];
          for (const row of incoming_list) {
            if (is_target_row(row)) incoming_target.push(row);
            else incoming_others.push(row);
          }

          // 流式未完成时仅截取目标选手连续完整前缀（符文、出装、加点齐全才显示）。
          let usable_target = incoming_target;
          if (is_streaming_pending) {
            usable_target = [];
            for (const row of incoming_target) {
              if (!rowDataComplete(row, "specialist")) break;
              usable_target.push(row);
            }
          }

          const prev_others = [];
          const prev_target = [];
          for (const row of prev_list) {
            if (is_target_row(row)) prev_target.push(row);
            else prev_others.push(row);
          }

          const incoming_target_by_sig = new Map();
          const incoming_target_by_key = new Map();
          for (const row of usable_target) {
            incoming_target_by_sig.set(row_sig(row), row);
            if (row?.key) incoming_target_by_key.set(String(row.key), row);
          }

          const merged_target = [];
          const used_target = new Set();
          // 已有行保持原位顺序，不重排不闪烁。
          for (const old_row of prev_target) {
            const hit = incoming_target_by_sig.get(row_sig(old_row)) || (old_row?.key ? incoming_target_by_key.get(String(old_row.key)) : null);
            if (hit) {
              merged_target.push(hit);
              used_target.add(hit);
            } else if (is_streaming_pending) {
              merged_target.push(old_row);
            }
          }
          // 新完成的行按对局时间从新到旧稳定追加。
          const added_target = usable_target
            .filter((row) => !used_target.has(row))
            .sort((a, b) => Number(b?.playedAt || 0) - Number(a?.playedAt || 0));
          merged_target.push(...added_target);

          // 合并其他选手已有行与响应中附带的其他选手行。
          const merged_others = [];
          const seen_others = new Set();
          for (const row of incoming_others) {
            const sig = row_sig(row);
            if (seen_others.has(sig)) continue;
            seen_others.add(sig);
            merged_others.push(row);
          }
          for (const row of prev_others) {
            const sig = row_sig(row);
            if (seen_others.has(sig)) continue;
            seen_others.add(sig);
            merged_others.push(row);
          }
          return [...merged_others, ...merged_target];
        };

        savePlayers(response?.players);
        const runes = Array.isArray(response) ? response : Array.isArray(response?.runes) ? response.runes : null;
        if (!runes) throw new Error("绝活哥符文数据不完整");
        const reason = String(response?.reason || "");
        const waitSec = Math.max(0, Math.round(Number(response?.waitSeconds) || 0));
        const initial_rev = read_revision(response);
        const initial_pending = is_target_pending(response);
        if (waitSec > 0) {
          // 已有正式行但仍在等额度续扫时，保留并原位更新正式行，不按预览行丢弃。
          if (runes.length) {
            const merged_wait = merge_specialist_runes(state.specialistRunes.get(resolvedKey), runes, true, response?.players);
            if (merged_wait.length) update(merged_wait, isPreviewRunes(merged_wait));
          }
          scheduleQuotaWait(waitSec);
          return;
        }
        if (partial && !runes.length && !hasPlayersRoster(response) && !(initial_pending && initial_rev !== null)) {
          throw new Error("绝活哥符文补全失败");
        }
        if (isFailureReason(reason)) {
          // 失败结果不能删除或覆盖已有缓存；若其他选手有行则先保留其他选手的行。
          if (runes.length && hasPlayersRoster(response)) {
            const merged_fail = merge_specialist_runes(state.specialistRunes.get(resolvedKey), runes, false, response?.players);
            if (merged_fail.length) update(merged_fail, isPreviewRunes(merged_fail));
          }
          const failureReason = reason === "position-source-unavailable" ? "upstream-error" : reason;
          setPendingState(null);
          recordFailure({ reason: failureReason, at: Date.now() }, !response?.position);
        } else if (reason === "no-position-sample" && !runes.length) {
          setPendingState(null);
          write_empty_sample(response);
        } else {
          if (initial_pending) {
            setPendingState({ playerIndex: requestedPlayerIndex, pending: true, waitSeconds: 0 });
            const merged_init = runes.length ? merge_specialist_runes(state.specialistRunes.get(resolvedKey), runes, true, response?.players) : [];
            if (merged_init.length) update(merged_init, isPreviewRunes(merged_init));
            else if (hasPlayersRoster(response) && activeTarget()) renderLive("rune");
          } else {
            setPendingState(null);
            const merged_init = runes.length ? merge_specialist_runes(state.specialistRunes.get(resolvedKey), runes, false, response?.players) : [];
            update(merged_init, isPreviewRunes(merged_init));
          }
        }

        const needs_complete = initial_pending
          && (runes.length > 0 || hasPlayersRoster(response) || initial_rev !== null)
          && (!partial || initial_rev !== null);
        if (needs_complete && !isFailureReason(reason)) {
          let since_rev = initial_rev !== null ? initial_rev : 0;
          const max_complete_rounds = 12;
          let complete_rounds = 0;
          let stalled_rounds = 0;
          while (isActiveFlight() && complete_rounds < max_complete_rounds) {
            complete_rounds += 1;
            partial = true;
            const complete = new URLSearchParams({
              championId: String(target.championId),
              position: response.position || resolvedPosition || target.position,
              progressive: "1",
              complete: "1",
              player: String(requestedPlayerIndex),
              since: String(since_rev),
            });
            response = await api(`/api/gameplay/specialist-runes?${complete}`, {}, `live-specialist-runes:${target.key}`, 30000);
            if (!isActiveFlight()) return;
            if (response?.position) {
              resolvedPosition = response.position;
              resolvedKey = `${target.championId}:${response.position}`;
            }
            savePlayers(response?.players);
            const complete_wait = Math.max(0, Math.round(Number(response?.waitSeconds) || 0));
            const complete_runes = Array.isArray(response?.runes) ? response.runes : null;
            const complete_rev = read_revision(response);
            const complete_pending = is_target_pending(response);
            if (complete_wait > 0) {
              if (complete_runes?.length) {
                const merged_wait = merge_specialist_runes(state.specialistRunes.get(resolvedKey), complete_runes, true, response?.players);
                if (merged_wait.length) update(merged_wait, isPreviewRunes(merged_wait));
              }
              scheduleQuotaWait(complete_wait);
              return;
            }
            const complete_reason = String(response?.reason || "");
            if (isFailureReason(complete_reason)) {
              if (complete_runes?.length && hasPlayersRoster(response)) {
                const merged_fail = merge_specialist_runes(state.specialistRunes.get(resolvedKey), complete_runes, false, response?.players);
                if (merged_fail.length) update(merged_fail, isPreviewRunes(merged_fail));
              }
              setPendingState(null);
              recordFailure({ reason: complete_reason === "position-source-unavailable" ? "upstream-error" : complete_reason, at: Date.now() }, !response?.position);
              return;
            }
            if (complete_reason === "no-position-sample" && (!complete_runes || !complete_runes.length)) {
              setPendingState(null);
              write_empty_sample(response);
              return;
            }
            if (!complete_runes) throw new Error("绝活哥符文补全失败");
            if (!complete_runes.length && !hasPlayersRoster(response) && !(complete_pending && complete_rev !== null)) {
              throw new Error("绝活哥符文补全失败");
            }
            // 兼容旧响应：complete=1 未返回数字 revision 时只执行一轮，防止死循环。
            const should_continue = Boolean(complete_pending && complete_rev !== null);
            if (should_continue) {
              setPendingState({ playerIndex: requestedPlayerIndex, pending: true, waitSeconds: 0 });
            } else {
              setPendingState(null);
            }
            const merged = complete_runes.length
              ? merge_specialist_runes(state.specialistRunes.get(resolvedKey), complete_runes, should_continue, response?.players)
              : [];
            if (merged.length) {
              update(merged, isPreviewRunes(merged));
            } else if (hasPlayersRoster(response) && activeTarget()) {
              renderLive("rune");
            }
            if (!should_continue) break;
            if (complete_rev > since_rev) {
              since_rev = complete_rev;
              stalled_rounds = 0;
            } else {
              stalled_rounds += 1;
              if (stalled_rounds >= 2) {
                setPendingState(null);
                if (activeTarget()) renderLive("rune");
                break;
              }
            }
          }
          if (complete_rounds >= max_complete_rounds && isActiveFlight()) {
            setPendingState(null);
          }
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
                const q = new URLSearchParams({ championId: String(target.championId), position: resolvedPosition, progressive: "1", complete: "1", player: String(requestedPlayerIndex), since: "0" });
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
          setPendingState(null);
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
          flightPlayers.delete(target.key);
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

  // 换局或更换 Key 时只清绝活哥选手状态；行内补全控制器要留给下一局继续用，不能走 cancelAll 的 dispose。
  function resetPlayers(state) {
    const clearFn = typeof state?._clearSpecialistWaitTimer === "function" ? state._clearSpecialistWaitTimer : clearTimeout;
    for (const timerId of state.specialistWaitTimers?.values?.() || []) clearFn(timerId);
    for (const key of ["specialistWaitTimers", "specialistPending", "specialistPlayers", "specialistRuneFlightPlayers", "specialistPlayerFailures"]) state[key]?.clear?.();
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
      resetPlayers(state);
      state._runeRowFill?.dispose?.();
    } else if (targetKey && state) {
      const clearFn = typeof state._clearSpecialistWaitTimer === "function" ? state._clearSpecialistWaitTimer : clearTimeout;
      const timerId = state.specialistWaitTimers?.get?.(targetKey);
      if (timerId) {
        clearFn(timerId);
        state.specialistWaitTimers.delete(targetKey);
      }
      state.specialistPending?.delete?.(targetKey);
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

  // 保留已有出门装与加点数据，避免刷新或预览换正式行时丢失。
  function retainRuneStarterItems(runes, prev) {
    const map = new Map();
    for (const row of prev || []) {
      if (!Array.isArray(row.starterItemIds) && !Array.isArray(row.build?.skillOrder)) continue;
      map.set(String(row.key), row);
      const playedAt = Number(row.playedAt);
      if (row.title && playedAt > 0) map.set(`${row.title}\0${playedAt}`, row);
    }
    for (const row of runes || []) {
      const playedAt = Number(row.playedAt);
      const cached = map.get(String(row.key)) || (row.title && playedAt > 0 && map.get(`${row.title}\0${playedAt}`));
      if (!cached || Number(cached.playedAt) !== playedAt) continue;
      if (row.starterItemIds === undefined && Array.isArray(cached.starterItemIds)) row.starterItemIds = [...cached.starterItemIds];
      if (!Array.isArray(row.build?.skillOrder) && Array.isArray(cached.build?.skillOrder)) row.build = { ...row.build, skillOrder: [...cached.build.skillOrder] };
    }
  }

  const ROW_FILL_MAX_CONCURRENT = 3;
  const ROW_FILL_GLOBAL_MAX_CONCURRENT = 6;
  const ROW_FILL_BACKOFF_MS = [2000, 4000, 8000, 16000, 30000, 60000];
  const ROW_FILL_TIMEOUT_MS = 25000;
  const ROW_FILL_FAST_THRESHOLD_MS = 1500;
  const ROW_FILL_MAX_RETRY_AFTER_MS = 125000;
  const ROW_FILL_TERMINAL_RECOVER_MS = 60000;
  const ROW_FILL_ERROR_ENUM = new Set([
    "rate-limit", "rate-limited", "timeout", "canceled", "not-found", "forbidden", "upstream",
    "parse", "network", "row-missing", "unavailable", "no-key", "other",
    "client-timeout", "client-network",
  ]);

  function normalizeRowFillError(reason) {
    const value = String(reason || "").trim();
    return ROW_FILL_ERROR_ENUM.has(value) ? value : "other";
  }

  function rowIdentityOf(row) {
    const playedAt = Number(row?.playedAt || 0);
    if (row?.title && playedAt > 0) return `${row.title}\0${playedAt}`;
    return `${String(row?.key || "")}\0${playedAt}`;
  }

  function rowDataComplete(row, source) {
    if (!row) return true;
    if (source === "specialist" && row.timelineSettled === true) return true;
    return row.starterItemIds !== undefined && (source === "pro" || Array.isArray(row.build?.skillOrder));
  }

  // T24：逐行补全、逐行重试、绝活哥整行一起出现与诊断上报状态机。
  function createRuneRowFill(deps) {
    const {
      state, nodes, api, specialistRequestTarget, specialistRunesFor, proRequestTarget, proRunesFor,
      renderRuneEquipment, renderProSkillOrder, prepareImages, rememberLiveRecommendationMarkup,
      renderRecommendationArea, escapeHTML,
    } = deps;
    const doc = deps.document || (typeof document !== "undefined" ? document : null);
    const win = deps.window || (typeof window !== "undefined" ? window : null);
    const nowFn = typeof deps.now === "function" ? deps.now : () => Date.now();
    const setTimer = typeof deps.setTimeout === "function" ? deps.setTimeout : (...args) => setTimeout(...args);
    const clearTimer = typeof deps.clearTimeout === "function" ? deps.clearTimeout : (id) => clearTimeout(id);
    const fetchFn = typeof deps.fetch === "function" ? deps.fetch : (typeof fetch === "function" ? (...args) => fetch(...args) : null);

    let lastGeneration = Number(state.liveGameGeneration || 0);
    let visibilityBound = false;
    let disposed = false;

    const getStore = () => (state.runeStarterRequests ||= new Map());

    const currentTargetFor = (source, data = state.live) => (
      source === "pro" ? proRequestTarget(data) : source === "specialist" ? specialistRequestTarget(data) : null
    );

    const visibleRowKeys = () => {
      const root = nodes?.liveContent;
      if (!root?.querySelectorAll) return new Set();
      return new Set([...root.querySelectorAll(".specialist-game-row[data-rune-choice]")].map((el) => el.dataset.runeChoice));
    };

    const isViewActive = (source, targetKey) => {
      if (disposed || state.destroyed) return false;
      if (state.section !== "live" || !["ChampSelect", "InProgress"].includes(state.live?.phase)) return false;
      if (doc?.hidden) return false;
      if (source && state.runeSourceTab !== source) return false;
      if (targetKey) {
        const current = currentTargetFor(source, state.live);
        if (!current || current.key !== targetKey) return false;
      }
      return true;
    };

    const isRowVisible = (entry) => {
      if (!isViewActive(entry.source, entry.targetKey)) return false;
      return visibleRowKeys().has(String(entry.rowKey));
    };

    // 按约定上报 rune_row_fill，严格限制字段集合，失败静默。
    const reportDiagnostic = (entry, reason, lastErrorOverride) => {
      if (!fetchFn || !entry) return;
      const now = nowFn();
      const rawError = lastErrorOverride !== undefined ? lastErrorOverride : (entry.lastError || "");
      const originAt = entry.firstSeenAt && entry.firstRequestedAt
        ? Math.min(entry.firstSeenAt, entry.firstRequestedAt)
        : (entry.firstSeenAt || entry.firstRequestedAt || now);
      const payload = {
        event: "rune_row_fill",
        reason,
        source: entry.source === "pro" ? "pro" : "specialist",
        rowOrdinal: Math.min(9, Math.max(1, Math.round(Number(entry.rowOrdinal) || 1))),
        attempts: Math.min(20, Math.max(0, Math.round(Number(entry.attempts) || 0))),
        elapsedMs: Math.min(600000, Math.max(0, Math.round(now - originAt))),
        lastError: rawError ? normalizeRowFillError(rawError) : "",
        visible: Boolean(isRowVisible(entry)),
      };
      try {
        Promise.resolve(fetchFn("/api/diagnostics/client", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        })).catch(() => {});
      } catch (_) {
        // 诊断上报静默失败，不影响主流程。
      }
    };

    const clearEntryTimers = (entry) => {
      if (!entry) return;
      if (entry.retryTimer) { clearTimer(entry.retryTimer); entry.retryTimer = 0; }
    };

    // 清空所有状态并中止在途请求（用于对局重置、代次变化、销毁）。
    const resetAllEntries = () => {
      const store = getStore();
      for (const [key, entry] of [...store.entries()]) {
        clearEntryTimers(entry);
        entry.cancelled = true;
        if (entry.inFlight) {
          state.controllers?.get?.(`live-rune-starters:${key}`)?.abort?.();
        }
      }
      store.clear();
      lastGeneration = Number(state.liveGameGeneration || 0);
    };

    const syncGeneration = () => {
      const currentGen = Number(state.liveGameGeneration || 0);
      if (currentGen !== lastGeneration) {
        resetAllEntries();
      }
      return currentGen;
    };

    // 暂停非当前视图的调度和定时器，但不中断已在途请求，并对未完成行上报 left-view。
    const pauseInactive = (activeSource = "", activeTargetKey = "") => {
      const store = getStore();
      for (const entry of store.values()) {
        if (!entry || typeof entry !== "object") continue;
        if (activeSource && activeTargetKey && entry.source === activeSource && entry.targetKey === activeTargetKey && !doc?.hidden) continue;
        clearEntryTimers(entry);
        if (!entry.done && !entry.terminal && !entry.leftViewReported) {
          entry.leftViewReported = true;
          reportDiagnostic(entry, "left-view");
        }
      }
    };

    // 按目标键找到当时的列表，确保页签切走或窗口隐藏期间返回的数据也能写回。
    const candidateListsFor = (source, targetKey, championId) => {
      const lists = [];
      const addList = (list) => {
        if (Array.isArray(list) && !lists.includes(list)) lists.push(list);
      };
      const current = currentTargetFor(source, state.live);
      const sameChampion = !current || Number(current.championId) === Number(championId);
      if (source === "pro") {
        addList(state.proRunes?.get?.(targetKey)?.pros);
        if (sameChampion) {
          addList(proRunesFor(state.live));
          if (current?.key && current.key !== targetKey) addList(state.proRunes?.get?.(current.key)?.pros);
        }
      } else {
        addList(state.specialistRunes?.get?.(targetKey));
        if (sameChampion) {
          addList(specialistRunesFor(state.live));
          if (current?.key && current.key !== targetKey) addList(state.specialistRunes?.get?.(current.key));
        }
      }
      return lists;
    };

    const matchesEntryRow = (row, entry, requestedKey = "") => {
      if (!row) return false;
      const playedAt = Number(row.playedAt || 0);
      if (playedAt !== entry.playedAt) return false;
      if (rowIdentityOf(row) === entry.rowId) return true;
      const rk = String(row.key || "");
      return rk === entry.rowKey || (requestedKey && rk === requestedKey);
    };

    const findConfigInLists = (source, targetKey, championId, entry) => {
      for (const list of candidateListsFor(source, targetKey, championId)) {
        const found = list.find((row) => matchesEntryRow(row, entry));
        if (found) return found;
      }
      return null;
    };

    // 获取或创建行状态；预览行换正式行时通过 rowId 延续首次出现时间与重试状态。
    // firstSeenAt 仅在行首次渲染可见时开始计时，避免后台排队的非可见行提前消耗 1500ms 窗口。
    const ensureEntry = (source, target, row, ordinal, visible = false) => {
      syncGeneration();
      const store = getStore();
      const id = rowIdentityOf(row);
      const stateKey = `${source}:${target.key}:${id}`;
      let entry = store.get(stateKey);
      const now = nowFn();
      if (!entry) {
        entry = {
          stateKey,
          source,
          targetKey: target.key,
          rowId: id,
          rowKey: String(row.key || ""),
          playedAt: Number(row.playedAt || 0),
          title: String(row.title || ""),
          championId: Number(target.championId || 0),
          position: String(target.position || ""),
          generation: Number(state.liveGameGeneration || 0),
          firstSeenAt: visible ? now : 0,
          firstRequestedAt: 0,
          attempts: 0,
          inFlight: false,
          nextRetryAt: 0,
          rateLimitUntil: 0,
          lastAttemptAt: 0,
          lastError: "",
          terminal: false,
          terminalReason: "",
          done: rowDataComplete(row, source),
          reportedSuccess: rowDataComplete(row, source),
          leftViewReported: false,
          retryTimer: 0,
          manualPriority: false,
          manualRetry: false,
          cancelled: false,
          rowOrdinal: Math.min(9, Math.max(1, ordinal || 1)),
        };
        store.set(stateKey, entry);
      } else {
        entry.rowKey = String(row.key || entry.rowKey);
        if (row.title && !entry.title) entry.title = String(row.title);
        if (Number(target.championId) > 0) entry.championId = Number(target.championId);
        if (target.position) entry.position = String(target.position);
        if (ordinal >= 1) entry.rowOrdinal = Math.min(9, Math.max(1, ordinal));
        if (visible && !entry.firstSeenAt) entry.firstSeenAt = now;
        if (rowDataComplete(row, source)) {
          entry.done = true;
          entry.terminal = false;
          entry.terminalReason = "";
        } else if (entry.done) {
          entry.done = false;
        }
      }
      return entry;
    };

    // 渲染绝活哥页脚：装备有了直接显示，加点未到时留固定高度空白，不显示任何加载或重试文案；职业选手保持原样。
    const renderSpecialistRowFooter = (config, source = "specialist", targetKey = "") => {
      const skillsHtml = source === "pro" || source === "specialist" ? renderProSkillOrder(config.build) : "";
      if (source !== "specialist") {
        return { html: renderRuneEquipment(config, skillsHtml, false), hasSkills: Boolean(skillsHtml) };
      }
      if (Array.isArray(config.build?.skillOrder)) {
        return { html: renderRuneEquipment(config, skillsHtml, false), hasSkills: Boolean(skillsHtml) };
      }
      const current = currentTargetFor("specialist", state.live);
      const target = current && (!targetKey || current.key === targetKey)
        ? current
        : targetKey
          ? { key: targetKey, championId: Number(config.championId || current?.championId || 0), position: config.position || current?.position || "" }
          : current;
      if (target?.key) ensureEntry("specialist", target, config, 0, true);
      const emptySkills = '<div class="sg-skills is-fill-empty" aria-hidden="true"></div>';
      return { html: renderRuneEquipment(config, emptySkills, false), hasSkills: true };
    };

    const findDomRow = (rowKey) => {
      const root = nodes?.liveContent;
      if (!root?.querySelectorAll) return null;
      for (const el of root.querySelectorAll(".specialist-game-row[data-rune-choice]")) {
        if (el.dataset.runeChoice === String(rowKey)) return el;
      }
      return null;
    };

    // 保留导出兼容旧调用点；绝活哥行内不再渲染重试按钮。
    const bindRetryButtons = () => {};

    // 同步 #recommendation-panel-runes._livePanelMarkup 与行 _liveMarkup，避免后续 updateLivePanels 误重建节点。
    const syncRowMarkupCache = (rowNode) => {
      const panel = nodes?.liveContent?.querySelector?.("#recommendation-panel-runes");
      if (typeof renderRecommendationArea === "function" && panel && state.live && doc) {
        const snapshot = doc.createElement("div");
        snapshot.innerHTML = renderRecommendationArea(state.live);
        const expected = snapshot.querySelector("#recommendation-panel-runes");
        if (expected) {
          panel._livePanelMarkup = expected.innerHTML;
          for (const expectedRow of expected.querySelectorAll("[data-rune-choice]")) {
            if (expectedRow.dataset.runeChoice === rowNode.dataset.runeChoice) {
              rowNode._liveMarkup = expectedRow.outerHTML;
              break;
            }
          }
          rememberLiveRecommendationMarkup?.();
          return;
        }
      }
      if (rowNode) rowNode._liveMarkup = rowNode.outerHTML;
      if (panel) panel._livePanelMarkup = panel.innerHTML;
      rememberLiveRecommendationMarkup?.();
    };

    // 仅局部更新单行页脚 DOM，保留 [data-card-spells] 与 .sg-spells 位置并维持现有布局契约。
    const patchSingleRowDOM = (config, source, targetKey) => {
      if (!config || !doc) return false;
      const rowNode = findDomRow(config.key);
      if (!rowNode || typeof rowNode.querySelector !== "function") return false;
      const host = rowNode.querySelector(".specialist-game-runes");

      const oldFooter = rowNode.querySelector(".specialist-game-footer");
      const hasEmptyPlaceholder = Boolean(oldFooter?.querySelector(".is-fill-empty"));
      const needsEmptyFooter = source === "specialist" && !Array.isArray(config.build?.skillOrder);

      if (source === "pro" || !host || (oldFooter && !hasEmptyPlaceholder && !needsEmptyFooter)) {
        const addSkills = Boolean(config?.build?.skillOrder?.length) && !rowNode.querySelector(".sg-skills");
        if (!addSkills && !config?.starterItemIds?.length) return false;
        const tmp = doc.createElement("div");
        tmp.innerHTML = renderRuneEquipment(config, addSkills ? renderProSkillOrder(config.build) : "");
        const st = tmp.querySelector(".sg-starters");
        const sk = tmp.querySelector(".sg-skills");
        const cur = rowNode.querySelector(".sg-starters");
        const fin = rowNode.querySelector(".sg-items");
        let ft = oldFooter;
        if (!ft && host) {
          ft = doc.createElement("div");
          ft.className = "specialist-game-footer";
          host.insertBefore(ft, host.querySelector(".pro-rune-status"));
        }
        if (st) {
          if (cur) cur.replaceWith(st);
          else if (fin) fin.before(st);
          else ft?.prepend(st);
          prepareImages?.(st);
        }
        if (sk && ft) {
          ft.insertBefore(sk, ft.querySelector(":scope > [data-card-spells], :scope > .sg-spells"));
          host?.classList.add("has-skills");
        }
        syncRowMarkupCache(rowNode);
        return true;
      }

      const movedSpells = oldFooter?.querySelector(":scope > [data-card-spells]") || oldFooter?.querySelector(":scope > .sg-spells") || null;
      const { html, hasSkills } = renderSpecialistRowFooter(config, "specialist", targetKey);
      const tmp = doc.createElement("div");
      tmp.innerHTML = html;
      const nextFooter = tmp.querySelector(".specialist-game-footer");
      if (nextFooter) {
        if (movedSpells) nextFooter.append(movedSpells);
        if (oldFooter) oldFooter.replaceWith(nextFooter);
        else host.insertBefore(nextFooter, host.querySelector(".pro-rune-status"));
        prepareImages?.(nextFooter);
        bindRetryButtons(nextFooter);
      } else if (oldFooter) {
        if (movedSpells) {
          oldFooter.className = "specialist-game-footer";
          oldFooter.replaceChildren(movedSpells);
        } else {
          oldFooter.remove();
        }
      }
      host.classList.toggle("has-skills", hasSkills);
      syncRowMarkupCache(rowNode);
      return true;
    };

    const patchRuneStarterEquipment = (configs) => {
      const source = state.runeSourceTab === "pro" ? "pro" : "specialist";
      const targetKey = currentTargetFor(source, state.live)?.key || "";
      let patched = false;
      for (const config of configs || []) {
        if (patchSingleRowDOM(config, source, targetKey)) patched = true;
      }
      if (!patched) rememberLiveRecommendationMarkup?.();
    };

    const scheduleRetryTimer = (entry, delayMs) => {
      if (!isViewActive(entry.source, entry.targetKey)) return;
      if (entry.retryTimer) clearTimer(entry.retryTimer);
      entry.retryTimer = setTimer(() => {
        entry.retryTimer = 0;
        if (!disposed && !state.destroyed && entry.generation === Number(state.liveGameGeneration || 0) && isViewActive(entry.source, entry.targetKey)) {
          void ensureRuneStarterItems(state.live);
        }
      }, delayMs);
    };

    const settleTerminal = (entry, terminalReason, normalized) => {
      entry.terminal = true;
      entry.terminalReason = terminalReason;
      clearEntryTimers(entry);
      reportDiagnostic(entry, terminalReason, normalized);
    };

    const classifyClientError = (error) => {
      if (!error) return { cancelled: false, reason: "other", retryAfterSeconds: 0 };
      if (error.name === "RequestCancelled" || error.name === "AbortError" || error.errorKind === "canceled") {
        return { cancelled: true, reason: "canceled", retryAfterSeconds: 0 };
      }
      if (error.name === "TimeoutError" || error.errorKind === "timeout") {
        return { cancelled: false, reason: "client-timeout", retryAfterSeconds: 0 };
      }
      if (Number(error.status) === 429 || error.errorKind === "rate-limited") {
        return { cancelled: false, reason: "rate-limited", retryAfterSeconds: Number(error.retryAfter || 0) };
      }
      if (Number(error.status) === 403 || Number(error.status) === 401) {
        return { cancelled: false, reason: "forbidden", retryAfterSeconds: 0 };
      }
      if (Number(error.status) === 404) {
        return { cancelled: false, reason: "not-found", retryAfterSeconds: 0 };
      }
      if (Number(error.status) >= 500) {
        return { cancelled: false, reason: "upstream", retryAfterSeconds: 0 };
      }
      if (error.errorKind === "network" || error.name === "TypeError") {
        return { cancelled: false, reason: "client-network", retryAfterSeconds: 0 };
      }
      return { cancelled: false, reason: "other", retryAfterSeconds: 0 };
    };

    const handleRowFailure = (entry, reason, retryable, retryAfterSeconds) => {
      const now = nowFn();
      const normalized = normalizeRowFillError(reason);
      entry.lastAttemptAt = now;
      entry.lastError = normalized;
      if (!retryable) {
        settleTerminal(entry, "not-retryable", normalized);
        return;
      }
      // 多次失败保持空白并在后台持续带退避重试（封顶 60s，或遵守后端 retryAfterSeconds），切走视图即停。
      const backoffMs = ROW_FILL_BACKOFF_MS[Math.min(Math.max(0, entry.attempts - 1), ROW_FILL_BACKOFF_MS.length - 1)];
      const raMs = Number(retryAfterSeconds) > 0 ? Math.min(ROW_FILL_MAX_RETRY_AFTER_MS, Math.round(Number(retryAfterSeconds) * 1000)) : 0;
      const delayMs = Math.min(ROW_FILL_MAX_RETRY_AFTER_MS, Math.max(backoffMs, raMs));
      entry.nextRetryAt = now + delayMs;
      if (raMs > 0) entry.rateLimitUntil = Math.max(entry.rateLimitUntil || 0, now + raMs);
      reportDiagnostic(entry, "retrying", normalized);
      scheduleRetryTimer(entry, delayMs);
    };

    const launchRowRequest = (entry) => {
      if (entry.inFlight || entry.done || entry.terminal) return;
      entry.inFlight = true;
      entry.manualPriority = false;
      const retryFlag = Boolean(entry.manualRetry);
      entry.manualRetry = false;
      entry.leftViewReported = false;
      if (!entry.firstRequestedAt) entry.firstRequestedAt = nowFn();
      entry.attempts += 1;
      if (entry.retryTimer) { clearTimer(entry.retryTimer); entry.retryTimer = 0; }
      const requestKey = entry.rowKey;
      const requestGen = entry.generation;
      const payload = {
        source: entry.source,
        championId: entry.championId,
        position: entry.position,
        rows: [{ key: requestKey, playedAt: entry.playedAt }],
      };
      if (retryFlag) payload.retry = true;
      const body = JSON.stringify(payload);
      let promise;
      try {
        promise = Promise.resolve(api(
          "/api/gameplay/rune-starters",
          { method: "POST", body },
          `live-rune-starters:${entry.stateKey}`,
          ROW_FILL_TIMEOUT_MS,
        ));
      } catch (syncError) {
        promise = Promise.reject(syncError);
      }
      return promise.then((res) => {
        if (disposed || state.destroyed || entry.cancelled) return;
        if (requestGen !== Number(state.liveGameGeneration || 0)) return;

        const starters = Array.isArray(res?.starters) ? res.starters : [];
        const failedList = Array.isArray(res?.failed) ? res.failed : [];
        const matchResponseRow = (item) => item && Number(item.playedAt) === entry.playedAt && (String(item.key) === requestKey || String(item.key) === entry.rowKey);
        const hit = starters.find(matchResponseRow);
        if (hit) {
          const starterIDs = Array.isArray(hit.starterItemIds)
            ? hit.starterItemIds.map(Number).filter((id) => Number.isInteger(id) && id > 0).slice(0, 6)
            : [];
          const skillOrder = entry.source === "specialist"
            ? (Array.isArray(hit.skillOrder) ? hit.skillOrder.filter((k) => /^[QWER]$/.test(k)).slice(0, 18) : [])
            : null;
          // 同代次内换英雄时 candidateListsFor 仅写回该目标自身缓存，不碰当前英雄与 DOM。
          const lists = candidateListsFor(entry.source, entry.targetKey, entry.championId);
          let matchedConfig = null;
          for (const list of lists) {
            for (const row of list) {
              if (!matchesEntryRow(row, entry, requestKey)) continue;
              row.starterItemIds = [...starterIDs];
              if (entry.source === "specialist") {
                row.build = { ...row.build, skillOrder: [...skillOrder] };
              }
              matchedConfig = row;
            }
          }
          entry.done = true;
          entry.terminal = false;
          entry.terminalReason = "";
          entry.lastError = "";
          entry.lastAttemptAt = nowFn();
          clearEntryTimers(entry);
          if (!entry.reportedSuccess) {
            entry.reportedSuccess = true;
            // 数据在行首次可见前已取到时直接算 filled；否则以首次可见时间起算 1500ms。
            const filledFast = !entry.firstSeenAt || (nowFn() - entry.firstSeenAt <= ROW_FILL_FAST_THRESHOLD_MS);
            reportDiagnostic(entry, filledFast ? "filled" : "filled-late", "");
          }
          // 页签切走、换英雄或窗口隐藏时只写入数据、不碰 DOM；视图激活时立刻局部更新该行。
          if (matchedConfig && isViewActive(entry.source, entry.targetKey)) {
            patchSingleRowDOM(matchedConfig, entry.source, entry.targetKey);
          }
          return;
        }

        const failedItem = failedList.find(matchResponseRow);
        if (failedItem) {
          handleRowFailure(
            entry,
            failedItem.reason || "other",
            failedItem.retryable !== false,
            Number(failedItem.retryAfterSeconds || res?.retryAfterSeconds || 0),
          );
          return;
        }

        // 响应里两边都没有：按 row-missing 可重试失败处理。
        handleRowFailure(entry, "row-missing", true, Number(res?.retryAfterSeconds || 0));
      }, (error) => {
        if (disposed || state.destroyed || entry.cancelled || requestGen !== Number(state.liveGameGeneration || 0)) {
          entry.attempts = Math.max(0, entry.attempts - 1);
          return;
        }
        const classified = classifyClientError(error);
        if (classified.cancelled) {
          // 主动取消不算失败次数。
          entry.attempts = Math.max(0, entry.attempts - 1);
          return;
        }
        handleRowFailure(entry, classified.reason, true, classified.retryAfterSeconds);
      }).finally(() => {
        entry.inFlight = false;
        // 任何请求结束后，针对当前激活的来源和目标重新调度，避免旧请求占槽后新视图饥饿。
        if (!disposed && !state.destroyed && requestGen === Number(state.liveGameGeneration || 0)) {
          const activeSource = state.runeSourceTab;
          const activeTarget = currentTargetFor(activeSource, state.live);
          if (activeTarget && isViewActive(activeSource, activeTarget.key)) {
            void ensureRuneStarterItems(state.live);
          }
        }
      });
    };

    // 手动重试单行：清零次数、带 retry:true 置队首优先并走统一调度。
    const manualRetryRow = (choiceKey) => {
      if (!choiceKey || disposed || state.destroyed) return;
      syncGeneration();
      const source = state.runeSourceTab === "pro" ? "pro" : "specialist";
      const target = currentTargetFor(source, state.live);
      if (!target) return;
      const list = source === "pro" ? proRunesFor(state.live) : specialistRunesFor(state.live);
      const index = (list || []).findIndex((row) => String(row.key) === String(choiceKey));
      if (index < 0) return;
      const config = list[index];
      const entry = ensureEntry(source, target, config, index + 1, true);
      clearEntryTimers(entry);
      entry.attempts = 0;
      entry.terminal = false;
      entry.terminalReason = "";
      entry.done = false;
      entry.nextRetryAt = 0;
      entry.rateLimitUntil = 0;
      entry.manualPriority = true;
      entry.manualRetry = true;
      reportDiagnostic(entry, "manual-retry");
      void ensureRuneStarterItems(state.live);
    };

    // 取消或暂停：对局代次变化时全部清空并中止；否则仅暂停非激活目标。
    const clearRuneStarterRetries = (src = "", tk = "") => {
      const currentGen = Number(state.liveGameGeneration || 0);
      if (currentGen !== lastGeneration) {
        resetAllEntries();
        return;
      }
      pauseInactive(src, tk);
    };

    const inFlightCounts = (source, targetKey) => {
      let targetInFlight = 0;
      let globalInFlight = 0;
      for (const entry of getStore().values()) {
        if (!entry?.inFlight) continue;
        globalInFlight += 1;
        if (entry.source === source && entry.targetKey === targetKey) targetInFlight += 1;
      }
      return { targetInFlight, globalInFlight };
    };

    const ensureRuneStarterItems = (data = state.live) => {
      if (disposed || state.destroyed) return;
      syncGeneration();
      ensureVisibilityListener();
      const source = state.runeSourceTab;
      const isPro = source === "pro";
      const target = currentTargetFor(source, data);
      if (!target || !isViewActive(source, target.key)) {
        pauseInactive(source, target?.key || "");
        return;
      }
      pauseInactive(source, target.key);
      const runes = isPro ? proRunesFor(data) : specialistRunesFor(data);
      if (!Array.isArray(runes) || !runes.length) return;

      const vis = visibleRowKeys();
      const now = nowFn();
      const candidates = isPro
        ? runes.filter((r) => vis.has(String(r.key))).slice(0, 5).map((row, idx) => ({ row, ordinal: idx + 1, visible: true }))
        : runes.slice(0, 9).map((row, idx) => ({ row, ordinal: idx + 1, visible: vis.has(String(row.key)) }));

      // 绝活哥：当前显示的选手行优先，其余随后。
      if (!isPro) {
        candidates.sort((a, b) => Number(b.visible) - Number(a.visible) || a.ordinal - b.ordinal);
      }

      const pendingLaunch = [];
      for (const { row, ordinal, visible } of candidates) {
        const entry = ensureEntry(source, target, row, ordinal, visible);
        const returning = entry.leftViewReported;
        entry.leftViewReported = false;

        // 离开期间已完成的数据：回到视图时立刻同步 DOM。
        if (entry.done || rowDataComplete(row, source)) {
          entry.done = true;
          if (visible && isViewActive(source, target.key)) {
            const domRow = findDomRow(row.key);
            if (domRow?.querySelector && (domRow.querySelector(".is-fill-empty") || (isPro && row.starterItemIds?.length && !domRow.querySelector(".sg-starters")))) {
              patchSingleRowDOM(row, source, target.key);
            }
          }
          continue;
        }

        // 不可重试终态行距最后一次尝试超过 60 秒，回来时给一轮新的尝试。
        if (entry.terminal) {
          if (entry.lastAttemptAt > 0 && now - entry.lastAttemptAt >= ROW_FILL_TERMINAL_RECOVER_MS) {
            entry.terminal = false;
            entry.terminalReason = "";
            entry.attempts = 0;
            entry.nextRetryAt = Math.max(0, entry.rateLimitUntil || 0);
          } else {
            continue;
          }
        }

        // 切回恢复时不等旧退避定时器，但仍遵守限流时间。
        if (returning && !entry.inFlight) {
          entry.nextRetryAt = Math.max(0, entry.rateLimitUntil || 0);
        }

        if (entry.inFlight) continue;

        if (entry.nextRetryAt > now) {
          if (!entry.retryTimer) scheduleRetryTimer(entry, entry.nextRetryAt - now);
          continue;
        }
        pendingLaunch.push(entry);
      }

      // 手动重试优先于普通队列；当前来源+目标并发上限 3，全局在途上限 6。
      pendingLaunch.sort((a, b) => Number(b.manualPriority) - Number(a.manualPriority));
      const flights = [];
      let { targetInFlight, globalInFlight } = inFlightCounts(source, target.key);
      // 全局槽被旧视图占满时，中止最早的旧视图请求让位（取消不计失败）；其 finally 会按当前视图重新调度。
      const slotsShort = Math.min(ROW_FILL_MAX_CONCURRENT - targetInFlight, pendingLaunch.length) - (ROW_FILL_GLOBAL_MAX_CONCURRENT - globalInFlight);
      if (slotsShort > 0) {
        const stale = [...getStore().values()]
          .filter((entry) => entry.inFlight && (entry.source !== source || entry.targetKey !== target.key))
          .sort((a, b) => a.firstRequestedAt - b.firstRequestedAt);
        for (const entry of stale.slice(0, slotsShort)) {
          state.controllers?.get?.(`live-rune-starters:${entry.stateKey}`)?.abort?.();
        }
      }
      for (const entry of pendingLaunch) {
        if (targetInFlight >= ROW_FILL_MAX_CONCURRENT || globalInFlight >= ROW_FILL_GLOBAL_MAX_CONCURRENT) break;
        targetInFlight += 1;
        globalInFlight += 1;
        const p = launchRowRequest(entry);
        if (p) flights.push(p);
      }
      if (flights.length) return Promise.all(flights);
    };

    const onVisibilityChange = () => {
      if (disposed || state.destroyed) return;
      if (doc?.hidden) {
        pauseInactive("", "");
      } else if (state.section === "live" && ["ChampSelect", "InProgress"].includes(state.live?.phase) && ["specialist", "pro"].includes(state.runeSourceTab)) {
        void ensureRuneStarterItems(state.live);
      }
    };

    const ensureVisibilityListener = () => {
      if (visibilityBound || !doc?.addEventListener) return;
      visibilityBound = true;
      doc.addEventListener("visibilitychange", onVisibilityChange);
      win?.addEventListener?.("deep-legends:dispose", dispose, { once: true });
    };

    const dispose = () => {
      if (disposed) return;
      disposed = true;
      resetAllEntries();
      if (visibilityBound && doc?.removeEventListener) {
        doc.removeEventListener("visibilitychange", onVisibilityChange);
        visibilityBound = false;
      }
    };

    ensureVisibilityListener();

    return {
      ensureRuneStarterItems,
      clearRuneStarterRetries,
      patchRuneStarterEquipment,
      renderSpecialistRowFooter,
      bindRetryButtons,
      manualRetryRow,
      dispose,
    };
  }

  // 按后端名册（players）为绝活哥对局行分组，最多保留前 3 位选手。
  function groupRoster(players, items) {
    if (!Array.isArray(players) || !players.length) return null;
    const groups = [];
    const byPlayer = new Map();
    const byIndex = new Map();
    for (const p of players.slice(0, 3)) {
      const idx = Number.isInteger(Number(p?.index)) ? Number(p.index) : groups.length;
      const key = p?.playerName && p?.tagLine ? `${p.playerName}#${p.tagLine}` : p?.playerName || `绝活哥 ${idx + 1}`;
      const entry = { key, games: [], player: { ...p, index: idx } };
      groups.push(entry);
      byPlayer.set(key, entry);
      byIndex.set(idx, entry);
    }
    for (const [index, item] of (items || []).entries()) {
      const idx = item.playerIndex != null && Number.isInteger(Number(item.playerIndex)) ? Number(item.playerIndex) : -1;
      const fallbackKey = item.playerName && item.tagLine ? `${item.playerName}#${item.tagLine}` : item.playerName || item.title || "绝活哥";
      const targetEntry = (idx >= 0 ? byIndex.get(idx) : null) || byPlayer.get(fallbackKey);
      if (targetEntry) {
        targetEntry.games.push({ config: item, choiceKey: String(item.key || `specialist-${index}`) });
      }
    }
    return groups;
  }

  // 转义骨架属性文本，避免特殊字符破坏标签结构。
  function escape_skeleton_attr(value) {
    return String(value ?? "").replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  }

  // 生成贴近真实对局行形状的单行骨架（标题行、三列符文图标、装备与加点行），不含任何可见文字。
  function skeleton_row_markup(row_key) {
    return `<div class="specialist-player-skeleton-row" data-skeleton-row-key="${escape_skeleton_attr(row_key)}" aria-hidden="true"><div class="specialist-skeleton-head"><span class="specialist-skeleton-choice"><span class="specialist-skeleton-dot"></span><span class="specialist-skeleton-avatar"></span><span class="specialist-skeleton-bar is-title"></span></span><span class="specialist-skeleton-opponent"><span class="specialist-skeleton-avatar"></span><span class="specialist-skeleton-bar is-meta"></span></span></div><div class="specialist-skeleton-board"><div class="specialist-skeleton-col"><span class="specialist-skeleton-keystone"></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span></div><div class="specialist-skeleton-col"><span class="specialist-skeleton-keystone"></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots"><i></i><i></i><i></i></span></div><div class="specialist-skeleton-col"><span class="specialist-skeleton-keystone"></span><span class="specialist-skeleton-dots is-shards"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots is-shards"><i></i><i></i><i></i></span><span class="specialist-skeleton-dots is-shards"><i></i><i></i><i></i></span></div></div><div class="specialist-skeleton-footer"><span class="specialist-skeleton-items"><i></i><i></i><i></i><i></i><i></i><i></i></span><span class="specialist-skeleton-skills"><i></i><i></i><i></i><i></i><i></i><i></i><i></i><i></i></span></div></div>`;
  }

  // 绝活哥等待额度恢复或扫描中的骨架占位，支持指定行数与稳定复用键。
  function skeletonMarkup(label = "正在加载选手符文", row_count = 2, scope_key = "default") {
    const safe_count = Math.max(1, Math.min(3, Math.round(Number(row_count) || 2)));
    const safe_scope = String(scope_key || "default");
    const rows_html = Array.from({ length: safe_count }, (_, idx) => skeleton_row_markup(`${safe_scope}:${idx}`)).join("");
    return `<div class="specialist-player-skeleton" role="status" aria-label="${escape_skeleton_attr(label)}" data-skeleton-key="${escape_skeleton_attr(safe_scope)}">${rows_html}</div>`;
  }

  // 判断当前选中选手的加载、失败与请求在途状态，供空态与尾部骨架共用。
  function resolve_player_loading_state(player, meta) {
    if (!player) {
      const has_pending = Boolean(meta?.pendingInfo && (meta.pendingInfo.pending || Number(meta.pendingInfo.waitSeconds) > 0));
      return { failed: false, loading: Boolean(has_pending || meta?.flightActive), flight_matches: Boolean(meta?.flightActive) };
    }
    const player_index = Number(player.index);
    const has_index = Number.isInteger(player_index) && player_index >= 0;
    const player_state = String(player.state || "");
    const pending_matches = Boolean(
      meta?.pendingInfo
      && (meta.pendingInfo.pending || Number(meta.pendingInfo.waitSeconds) > 0)
      && (!has_index || meta.pendingInfo.playerIndex == null || Number(meta.pendingInfo.playerIndex) === player_index)
    );
    const flight_matches = Boolean(
      meta?.flightActive
      && (!has_index || meta.flightPlayer == null || Number(meta.flightPlayer) === player_index)
    );
    if (player_state === "failed" && !pending_matches && !flight_matches) {
      return { failed: true, loading: false, flight_matches };
    }
    const loading = Boolean(
      pending_matches
      || flight_matches
      || (!has_index && meta?.loading)
      || ["idle", "scanning", "waiting"].includes(player_state)
    );
    return { failed: false, loading, flight_matches };
  }

  // 渲染无对局行时当前选中选手的空态（按选手精确判断加载中、失败提示或骨架占位）。
  function emptyPanel(player, meta, scope_key = "") {
    if (!player) return "";
    const status = resolve_player_loading_state(player, meta);
    if (status.failed) {
      return `<div class="recommendation-empty"><strong>韩服绝活哥符文读取失败，请稍后重试。</strong><button class="text-button" type="button" data-retry-specialist-runes${status.flight_matches ? ' disabled aria-busy="true"' : ""}>重试</button></div>`;
    }
    if (status.loading) {
      const key = scope_key || `player:${player.index ?? 0}`;
      return skeletonMarkup("正在加载选手符文", 2, key);
    }
    return "";
  }

  // 已有对局行但尚未扫完时，在列表尾部保留 1 个稳定键骨架行；扫完或失败时返回空字符串。
  function trailingSkeleton(player, meta, scope_key = "") {
    const status = resolve_player_loading_state(player, meta);
    if (status.failed || !status.loading) return "";
    const key = scope_key || `player:${player?.index ?? 0}`;
    return skeletonMarkup("正在加载更多选手符文", 1, key);
  }

  // 原位更新绝活哥对局列表 DOM：按稳定键复用已有对局行与骨架节点，避免重渲染打断选中态或重置动画寿命。
  function patch_specialist_games_panel(current, next, preserve_images, stamp_rows, stats) {
    if (!current || !next) return false;
    const cur_games = current.querySelector?.(".specialist-player-games");
    const next_games = next.querySelector?.(".specialist-player-games");
    if (!cur_games || !next_games) return false;
    const cur_source_tabs = current.querySelector?.(".rune-source-tabs");
    const next_source_tabs = next.querySelector?.(".rune-source-tabs");
    if ((cur_source_tabs?.outerHTML || "") !== (next_source_tabs?.outerHTML || "")) return false;
    const cur_player_tabs = current.querySelector?.(".specialist-player-tabs");
    const next_player_tabs = next.querySelector?.(".specialist-player-tabs");
    if ((cur_player_tabs?.outerHTML || "") !== (next_player_tabs?.outerHTML || "")) return false;
    const header = ".recommendation-champion-summary";
    if (current.querySelector?.(header)?.outerHTML !== next.querySelector?.(header)?.outerHTML) return false;

    if (typeof stamp_rows === "function") stamp_rows(next_games);
    const old_rows = new Map();
    for (const child of [...cur_games.children]) {
      if (child.classList?.contains("specialist-game-row") && child.dataset?.runeChoice) {
        old_rows.set(child.dataset.runeChoice, child);
      }
    }
    const old_skeleton = [...cur_games.children].find(
      (child) => child.classList?.contains("specialist-player-skeleton") && child.dataset?.skeletonKey
    ) || null;

    const desired_nodes = [];
    for (const child of [...next_games.children]) {
      if (child.classList?.contains("specialist-game-row") && child.dataset?.runeChoice) {
        const old = old_rows.get(child.dataset.runeChoice);
        if (old && (old._liveMarkup || old.outerHTML) === child.outerHTML) {
          desired_nodes.push(old);
        } else {
          if (typeof preserve_images === "function") preserve_images(old || cur_games, child, stats);
          desired_nodes.push(child);
        }
      } else if (child.classList?.contains("specialist-player-skeleton") && child.dataset?.skeletonKey) {
        if (old_skeleton && old_skeleton.dataset.skeletonKey === child.dataset.skeletonKey) {
          // 复用同一个骨架容器和骨架行节点，保证 CSS 动画不断流、不重置 15s 寿命。
          const next_label = child.getAttribute("aria-label");
          if (next_label != null) old_skeleton.setAttribute("aria-label", next_label);
          const old_srows = new Map();
          for (const srow of [...old_skeleton.children]) {
            if (srow.dataset?.skeletonRowKey) old_srows.set(srow.dataset.skeletonRowKey, srow);
          }
          const desired_srows = [];
          for (const next_srow of [...child.children]) {
            const srow_key = next_srow.dataset?.skeletonRowKey;
            const reused = srow_key ? old_srows.get(srow_key) : null;
            desired_srows.push(reused || next_srow);
          }
          const desired_srow_set = new Set(desired_srows);
          for (const srow of [...old_skeleton.children]) {
            if (!desired_srow_set.has(srow)) srow.remove();
          }
          for (let i = 0; i < desired_srows.length; i += 1) {
            const cursor = old_skeleton.children[i];
            if (cursor !== desired_srows[i]) old_skeleton.insertBefore(desired_srows[i], cursor || null);
          }
          desired_nodes.push(old_skeleton);
        } else {
          desired_nodes.push(child);
        }
      } else {
        desired_nodes.push(child);
      }
    }

    const desired_set = new Set(desired_nodes);
    for (const child of [...cur_games.children]) {
      if (!desired_set.has(child)) child.remove();
    }
    for (let i = 0; i < desired_nodes.length; i += 1) {
      const cursor = cur_games.children[i];
      if (cursor !== desired_nodes[i]) cur_games.insertBefore(desired_nodes[i], cursor || null);
    }

    // 同步底部操作栏（例如首局到达后“应用所选符文”文案与可点态更新）。
    const cur_action = current.querySelector?.(".recommendation-action");
    const next_action = next.querySelector?.(".recommendation-action");
    if (cur_action && next_action && cur_action.outerHTML !== next_action.outerHTML) {
      cur_action.replaceWith(next_action);
    }
    return true;
  }

  // 计算绝活哥页签在渲染时的名册、等待、加载与失败状态，减少首屏 gameplay.js 体积。
  function sectionState(state, target, hasTopPlayers, flightActive, failureInfo) {
    const players = target ? (state.specialistPlayers?.get(target.key) || []) : [];
    const pendingInfo = target ? state.specialistPending?.get(target.key) : null;
    const activeFlight = Boolean(hasTopPlayers && flightActive);
    const loading = Boolean(activeFlight || (hasTopPlayers && (pendingInfo?.pending || Number(pendingInfo?.waitSeconds) > 0)));
    const failed = Boolean(target && !loading && failureInfo && !state.specialistRunes.has(target.key) && !players.length);
    const flightPlayer = activeFlight && target ? state.specialistRuneFlightPlayers?.get?.(target.key) : undefined;
    return { players: hasTopPlayers ? players : [], pendingInfo, loading, failed, flightActive: activeFlight, flightPlayer };
  }

  window.deepLegendsSpecialistRunes = Object.freeze({
    create,
    createPro,
    createRuneRowFill,
    retainRuneStarterItems,
    mergeRecommendationSupplement,
    supplementRecommendation,
    cancelAll,
    resetPlayers,
    groupRoster,
    skeletonMarkup,
    emptyPanel,
    trailingSkeleton,
    patch_specialist_games_panel,
    sectionState,
  });
  window.deepLegendsSections.register("live-specialist-runes", () => {});
})();
