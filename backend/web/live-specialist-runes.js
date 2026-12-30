(() => {
  "use strict";

  // R350 P2：未锁定英雄在同一位选手持续停留满 5 秒后才发起静默补齐请求（由后端按可用线路剩余额度 >= 70 把关）。
  const SPECIALIST_DWELL_REFILL_MS = 5000;

  // 绝活哥分路规范化映射：仅统一 middle/mid、bottom/adc、utility/support，不跨分路混用。
  const SPEC_LANE_ALIASES = Object.freeze({
    bottom: "adc",
    middle: "mid",
    utility: "support",
    adc: "adc",
    mid: "mid",
    support: "support",
    top: "top",
    jungle: "jungle",
  });
  const SPEC_LANE_REVERSE_ALIASES = Object.freeze({
    adc: "bottom",
    mid: "middle",
    support: "utility",
  });

  // 统一绝活哥缓存键中的分路别名（bottom→adc / middle→mid / utility→support），其他分路及非两段键保持原样。
  function norm_spec_key(raw_key) {
    const text = String(raw_key || "");
    const parts = text.split(":");
    if (parts.length !== 2) return text;
    const mapped = SPEC_LANE_ALIASES[parts[1].toLowerCase()];
    return mapped ? `${parts[0]}:${mapped}` : text;
  }

  // 生成同一分路的等价缓存键查找顺序（原始键 -> 规范键 -> 别名键），绝不混入其他分路。
  function spec_cache_keys(raw_key) {
    const raw = String(raw_key || "");
    if (!raw) return [];
    const keys = [raw];
    const norm = norm_spec_key(raw);
    if (norm && !keys.includes(norm)) keys.push(norm);
    const parts = norm.split(":");
    if (parts.length === 2) {
      const alt_lane = SPEC_LANE_REVERSE_ALIASES[parts[1]];
      if (alt_lane) {
        const alt_key = `${parts[0]}:${alt_lane}`;
        if (!keys.includes(alt_key)) keys.push(alt_key);
      }
    }
    return keys;
  }

  // 评估单个绝活哥缓存键的数据优先级：有效在途 pending > 非空玩家 > 非空符文 > 空符文数组 > 纯请求元数据 > 无数据。
  function spec_cache_key_rank(state, cache_key) {
    if (!state || !cache_key) return 0;
    const pend = state.specialistPending?.get?.(cache_key);
    if (pend && (pend.pending || pend.sameMatchupPending)) return 5;
    const players = state.specialistPlayers?.get?.(cache_key);
    if (Array.isArray(players) && players.length > 0) return 4;
    if (state.specialistRunes?.has?.(cache_key)) {
      const runes = state.specialistRunes.get(cache_key);
      return Array.isArray(runes) && runes.length > 0 ? 3 : 2;
    }
    if (state.specialistRequestMeta?.get?.(cache_key)) return 1;
    return 0;
  }

  // 按等价分路键优先序选定唯一主缓存键：
  // 1) 优先尊重实际响应归属：仅当同批 meta.resolved_key 落在等价键内、两键仍共享同一 meta 且目标键有数据或有效请求时采信；
  // 2) 缺标记时在同对位等价键中按 有效pending > 非空玩家 > 非空符文 > 空符文数组 > 纯meta 排序；
  //    原键已有真实数据（rank >= 3）时，不让不同 enemy 的候选键跨对位抢占。
  function select_spec_cache_key(state, keys) {
    if (!state || !Array.isArray(keys) || !keys.length) return "";
    const raw_key = keys[0];
    const raw_meta = state.specialistRequestMeta?.get?.(raw_key) || null;
    const owner_key = typeof raw_meta?.resolved_key === "string"
      ? raw_meta.resolved_key
      : (typeof raw_meta?.resolvedKey === "string" ? raw_meta.resolvedKey : "");
    if (
      owner_key
      && owner_key !== raw_key
      && keys.includes(owner_key)
      && state.specialistRequestMeta?.get?.(owner_key) === raw_meta
      && spec_cache_key_rank(state, owner_key) >= 2
    ) {
      return owner_key;
    }

    let best_key = raw_key;
    let best_rank = spec_cache_key_rank(state, best_key);
    let best_meta = raw_meta;
    for (let i = 1; i < keys.length; i += 1) {
      const k = keys[i];
      const rank = spec_cache_key_rank(state, k);
      if (rank <= best_rank) continue;
      const k_meta = state.specialistRequestMeta?.get?.(k) || null;
      const diff_enemy = Boolean(
        best_meta && k_meta && Number(best_meta.enemy || 0) !== Number(k_meta.enemy || 0)
      );
      if (best_rank >= 3 && diff_enemy) continue;
      best_key = k;
      best_rank = rank;
      best_meta = k_meta;
    }
    return best_key || "";
  }

  // 清理待触发停留计时，并独立于 specialist_dwell_state 中止符合条件的在途请求。
  function clear_dwell_refill_timer(state, abort_mode = false, filter_opts = null) {
    if (!state) return;
    const norm_opts = typeof filter_opts === "number" ? { keep_champ_id: filter_opts } : filter_opts;
    const clear_fn = typeof state._clearSpecialistWaitTimer === "function" ? state._clearSpecialistWaitTimer : clearTimeout;
    const keep_champ_id = norm_opts && norm_opts.keep_champ_id != null ? Number(norm_opts.keep_champ_id) : null;
    const keep_target_keys = norm_opts?.keep_target_keys instanceof Set ? norm_opts.keep_target_keys : null;
    const dwell = state.specialist_dwell_state;
    const keep_dwell = Boolean(
      dwell
      && ((keep_target_keys && keep_target_keys.has(dwell.target_key))
        || (keep_champ_id !== null && keep_champ_id > 0 && dwell.champ_id === keep_champ_id && !keep_target_keys))
    );
    if (dwell && !keep_dwell) {
      if (dwell.timer_id) clear_fn(dwell.timer_id);
      state.specialist_dwell_state = null;
    }
    const done_stay = state.specialist_dwell_done_stay;
    const keep_done = Boolean(
      done_stay
      && ((keep_target_keys && keep_target_keys.has(done_stay.target_key))
        || (keep_champ_id !== null && keep_champ_id > 0 && done_stay.champ_id === keep_champ_id && !keep_target_keys))
    );
    if (done_stay && !keep_done) state.specialist_dwell_done_stay = null;
    if (!abort_mode) return;
    if (state.specialistRuneFlights?.size) {
      const pending_store = state.specialistPending;
      const aborted_store = (state.specialistAbortedPending ||= new Set());
      for (const fk of [...state.specialistRuneFlights.keys()]) {
        if (keep_target_keys && keep_target_keys.has(fk)) continue;
        const fm = state.specialistFlightMeta?.get?.(fk);
        const flight_cid = Number(fm?.champ_id || String(fk).split(":")[0] || 0);
        if (keep_champ_id !== null && keep_champ_id > 0 && flight_cid === keep_champ_id && !keep_target_keys) continue;
        const should_abort = abort_mode === "all" || abort_mode === "other"
          ? true
          : abort_mode === "unlocked"
            ? (fm?.locked === "0" || fm?.dwell_refill === true)
            : Boolean(fm?.dwell_refill === true);
        if (!should_abort) continue;
        const fp = state.specialistRuneFlightPlayers?.get?.(fk);
        const pend = pending_store?.get?.(fk);
        if (pend?.pending === true && fp !== undefined && fm?.dwell_refill !== true) {
          aborted_store.add(`${fk}#${fp}`);
        }
        state.specialistRuneFlights.delete(fk);
        state.specialistRuneFlightTokens?.delete?.(fk);
        state.specialistRuneFlightPlayers?.delete?.(fk);
        state.specialistFlightMeta?.delete?.(fk);
        if (fm?.dwell_refill === true) pending_store?.delete?.(fk);
        state.controllers?.get?.(`live-specialist-runes:${fk}`)?.abort?.();
      }
    }
    if ((abort_mode === "all" || abort_mode === "other") && state.specialistWarmFlights?.size) {
      for (const fk of [...state.specialistWarmFlights.keys()]) {
        if (keep_target_keys && keep_target_keys.has(fk)) continue;
        const warm_cid = Number(String(fk).split(":")[0] || 0);
        if (keep_champ_id !== null && keep_champ_id > 0 && warm_cid === keep_champ_id && !keep_target_keys) continue;
        state.specialistWarmFlights.delete(fk);
        state.controllers?.get?.(`live-specialist-warm:${fk}`)?.abort?.();
      }
    }
  }

  function create({
    state, specialistRequestTarget, recommendationQueueHasTopPlayers, recordSpecialistRuneClientSkip,
    liveRecommendationsFor, noteChampSelectReady, specialistRuneFlightActive, specialistRuneTargetFlightActive,
    specialistRuneFailure, renderLive, api, retainRuneStarterItems, ensurePerks, resolveLaneEnemyId,
    setTimeout: setTimerFn, clearTimeout: clearTimerFn, document: docOverride,
  }) {
    async function ensureSpecialistRunes(data) {
      const options = arguments[1] || {};
      const _setTimer = typeof setTimerFn === "function" ? setTimerFn : (...args) => setTimeout(...args);
      const _clearTimer = typeof clearTimerFn === "function" ? clearTimerFn : (id) => clearTimeout(id);
      const _doc = typeof docOverride !== "undefined" && docOverride ? docOverride : (typeof document !== "undefined" ? document : null);
      state._clearSpecialistWaitTimer = _clearTimer;
      // 内置自包含停留计时清理与页面离开/切英雄/可见性监听（不依赖外层作用域标识符，保持 r277-deferred-fixture 独立函数抽取兼容）。
      const dwell_refill_ms = 5000;
      const clear_local_dwell = (abort_mode = false, filter_opts = null) => {
        if (!state) return;
        const clear_fn = typeof state._clearSpecialistWaitTimer === "function" ? state._clearSpecialistWaitTimer : clearTimeout;
        const keep_champ_id = filter_opts && filter_opts.keep_champ_id != null ? Number(filter_opts.keep_champ_id) : null;
        const keep_target_keys = filter_opts?.keep_target_keys instanceof Set ? filter_opts.keep_target_keys : null;
        const dwell = state.specialist_dwell_state;
        const keep_dwell = Boolean(
          dwell
          && ((keep_target_keys && keep_target_keys.has(dwell.target_key))
            || (keep_champ_id !== null && keep_champ_id > 0 && dwell.champ_id === keep_champ_id && !keep_target_keys))
        );
        if (dwell && !keep_dwell) {
          if (dwell.timer_id) clear_fn(dwell.timer_id);
          state.specialist_dwell_state = null;
        }
        const done_stay = state.specialist_dwell_done_stay;
        const keep_done = Boolean(
          done_stay
          && ((keep_target_keys && keep_target_keys.has(done_stay.target_key))
            || (keep_champ_id !== null && keep_champ_id > 0 && done_stay.champ_id === keep_champ_id && !keep_target_keys))
        );
        if (done_stay && !keep_done) state.specialist_dwell_done_stay = null;
        if (!abort_mode) return;
        if (state.specialistRuneFlights?.size) {
          const p_store = state.specialistPending;
          const ab_store = (state.specialistAbortedPending ||= new Set());
          for (const fk of [...state.specialistRuneFlights.keys()]) {
            if (keep_target_keys && keep_target_keys.has(fk)) continue;
            const fm = state.specialistFlightMeta?.get?.(fk);
            const flight_cid = Number(fm?.champ_id || String(fk).split(":")[0] || 0);
            if (keep_champ_id !== null && keep_champ_id > 0 && flight_cid === keep_champ_id && !keep_target_keys) continue;
            const should_abort = abort_mode === "all" || abort_mode === "other"
              ? true
              : abort_mode === "unlocked"
                ? (fm?.locked === "0" || fm?.dwell_refill === true)
                : Boolean(fm?.dwell_refill === true);
            if (!should_abort) continue;
            const fp = state.specialistRuneFlightPlayers?.get?.(fk);
            const pend = p_store?.get?.(fk);
            if (pend?.pending === true && fp !== undefined && fm?.dwell_refill !== true) ab_store.add(`${fk}#${fp}`);
            state.specialistRuneFlights.delete(fk);
            state.specialistRuneFlightTokens?.delete?.(fk);
            state.specialistRuneFlightPlayers?.delete?.(fk);
            state.specialistFlightMeta?.delete?.(fk);
            if (fm?.dwell_refill === true) p_store?.delete?.(fk);
            state.controllers?.get?.(`live-specialist-runes:${fk}`)?.abort?.();
          }
        }
        if ((abort_mode === "all" || abort_mode === "other") && state.specialistWarmFlights?.size) {
          for (const fk of [...state.specialistWarmFlights.keys()]) {
            if (keep_target_keys && keep_target_keys.has(fk)) continue;
            const warm_cid = Number(String(fk).split(":")[0] || 0);
            if (keep_champ_id !== null && keep_champ_id > 0 && warm_cid === keep_champ_id && !keep_target_keys) continue;
            state.specialistWarmFlights.delete(fk);
            state.controllers?.get?.(`live-specialist-warm:${fk}`)?.abort?.();
          }
        }
      };
      if (state && !state._specialist_dwell_listeners_bound) {
        state._specialist_dwell_listeners_bound = true;
        const win_obj = _doc?.defaultView || (typeof window !== "undefined" ? window : null);
        win_obj?.addEventListener?.("deep-legends:before-section", () => {
          clear_local_dwell("unlocked");
        });
        // 区分待触发计时与在途补齐：即使 specialist_dwell_state 已到期清空，取消悬停/切英雄/锁定时仍必须中止旧在途请求。
        win_obj?.addEventListener?.("deep-legends:champselect-lite", () => {
          const cur_target = typeof specialistRequestTarget === "function" ? specialistRequestTarget(state.live) : null;
          const cur_cid = Number(cur_target?.championId || 0);
          const cur_self = cur_target?.self || (Array.isArray(state.live?.players) ? state.live.players.find((p) => p?.isCurrent) : null);
          const cur_locked = cur_self?.championLocked === true;
          if (cur_cid <= 0) {
            clear_local_dwell("unlocked");
          } else if (cur_locked) {
            clear_local_dwell("refill");
          } else {
            clear_local_dwell("unlocked", { keep_champ_id: cur_cid });
          }
        });
        _doc?.addEventListener?.("visibilitychange", () => {
          if (_doc.hidden) {
            clear_local_dwell("refill");
            return;
          }
          // 窗口恢复可见时，若仍停留在对局选人页的未锁定单条暂停态，自动续挂 5 秒停留补齐计时。
          if (state.destroyed || (state.section && state.section !== "live") || state.live?.phase !== "ChampSelect") return;
          const cur_target = typeof specialistRequestTarget === "function" ? specialistRequestTarget(state.live) : null;
          if (!cur_target) return;
          const cur_self = cur_target.self || (Array.isArray(state.live?.players) ? state.live.players.find((p) => p?.isCurrent) : null);
          const is_unlocked = Boolean(cur_self && (cur_self.championLocked === false || (cur_self.championLocked !== true && !(Number(cur_self.championId) > 0))));
          if (!is_unlocked) return;
          const cur_players = state.specialistPlayers?.get?.(cur_target.key);
          const cur_meta = state.specialistRequestMeta?.get?.(cur_target.key);
          if ((Array.isArray(cur_players) && cur_players.some((p) => p?.unlockedSinglePaused === true)) || cur_meta?.unlockedSinglePaused === true) {
            void ensureSpecialistRunes(state.live, { locked: false });
          }
        });
      }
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
      if (!target) { clear_local_dwell("unlocked"); clearOtherWaitTimers(null); recordSpecialistRuneClientSkip("no-target", null, data); return; }
      if (!recommendationQueueHasTopPlayers(data)) { clear_local_dwell("unlocked"); clearOtherWaitTimers(null); recordSpecialistRuneClientSkip("no-top-players", target, data); return; }
      const recommendation = liveRecommendationsFor(data);
      const embedded = recommendation?.runes?.specialists;
      if (Array.isArray(embedded) && embedded.length) { clear_local_dwell(false); clearOtherWaitTimers(null); noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key); recordSpecialistRuneClientSkip("embedded", target, data); return; }

      const isManualRetry = options?.retry === true;
      const is_warm_only = options?.warmOnly === true;
      const is_dwell_refill = options?.dwellRefill === true;
      // 额度恢复后、停留满 5 秒补齐或低额度单条升级为锁定后，已有行的后台静默补齐标记：在途期间不触发前台 loading 骨架。
      let is_silent_background = options?.silentBackground === true || is_dwell_refill;
      const playersStore = (state.specialistPlayers ||= new Map());
      const pendingStore = (state.specialistPending ||= new Map());
      const flightPlayers = (state.specialistRuneFlightPlayers ||= new Map());
      const playerFailures = (state.specialistPlayerFailures ||= new Map());
      const requestMetaStore = (state.specialistRequestMeta ||= new Map());
      const flightMetaStore = (state.specialistFlightMeta ||= new Map());
      const warmFlights = (state.specialistWarmFlights ||= new Map());
      const skipEmptyStore = (state.specialistAutoSkipEmpty ||= new Set());
      const playerTabKeyOf = (p) => {
        if (!p) return "";
        return p.playerName && p.tagLine ? `${p.playerName}#${p.tagLine}` : String(p.playerName || "");
      };
      // 计算当前请求应透传的 locked 标志与已锁对位敌方英雄 ID（不依赖外层函数，保持独立抽取兼容）。
      const locked_flag = (() => {
        if (options?.locked !== undefined) return options.locked ? "1" : "0";
        const phase = String(data?.phase || "");
        if (["GameStart", "InProgress", "Reconnect"].includes(phase)) return "1";
        const self_player = target?.self || (Array.isArray(data?.players) ? data.players.find((p) => p?.isCurrent) : null);
        if (self_player && typeof self_player.championLocked === "boolean") {
          return self_player.championLocked ? "1" : "0";
        }
        return "1";
      })();
      const enemy_id = (() => {
        if (Number(options?.enemyChampionId) > 0) return Number(options.enemyChampionId);
        if (typeof resolveLaneEnemyId === "function") return Number(resolveLaneEnemyId(data) || 0);
        if (typeof laneMatchupContext === "function") {
          const ctx_id = Number(laneMatchupContext(data)?.enemy?.championId || 0);
          if (ctx_id > 0) return ctx_id;
        }
        if (typeof globalThis !== "undefined" && globalThis.deepLegendsSpecialistRunes?.resolve_lane_enemy) {
          return Number(globalThis.deepLegendsSpecialistRunes.resolve_lane_enemy(state, data, typeof livePositionValue === "function" ? livePositionValue : null, typeof laneMatchupContext === "function" ? laneMatchupContext : null, typeof effectiveSelfPosition === "function" ? effectiveSelfPosition : null)?.enemy?.championId || 0);
        }
        return 0;
      })();
      const is_manual_tab = (key) => Boolean(
        options?.manual === true
        || state.specialistManualTabs?.has?.(key)
        || state.specialistManualTabs?.has?.(target.key)
      );
      const has_same_matchup_player = (p) => Boolean(enemy_id > 0 && p && (p.hasSameMatchup === true || Number(p.sameMatchupCount || 0) > 0));
      const pick_next_unskipped = (roster, key, exclude_idx) => {
        if (!Array.isArray(roster) || !roster.length) return null;
        const ordered = enemy_id > 0
          ? [...roster].sort((a, b) => Number(has_same_matchup_player(b)) - Number(has_same_matchup_player(a)))
          : roster;
        return ordered.find((p) => {
          const idx = Number(p?.index);
          if (!Number.isInteger(idx) || idx < 0 || idx === exclude_idx) return false;
          const st = String(p?.state || "");
          if (st === "empty" || st === "failed") return false;
          return !skipEmptyStore.has(`${key}#${idx}`) && !skipEmptyStore.has(`${target.key}#${idx}`);
        }) || null;
      };
      const resolveSelectedPlayerIndex = (key) => {
        if (Number.isInteger(options?.playerIndex) && options.playerIndex >= 0) return options.playerIndex;
        const list = playersStore.get(key);
        if (!Array.isArray(list) || !list.length) return 0;
        const activeTab = state.specialistPlayerTabs?.get?.(key) || "";
        if (!is_manual_tab(key) && enemy_id > 0) {
          const same_hit = list.find((p) => has_same_matchup_player(p) && p.state !== "empty" && p.state !== "failed" && !skipEmptyStore.has(`${key}#${Number(p.index)}`));
          if (same_hit && Number.isInteger(Number(same_hit.index)) && Number(same_hit.index) >= 0) {
            state.specialistPlayerTabs?.set?.(key, playerTabKeyOf(same_hit));
            return Number(same_hit.index);
          }
        }
        if (activeTab) {
          const hit = list.find((p) => playerTabKeyOf(p) === activeTab);
          if (hit && Number.isInteger(Number(hit.index)) && Number(hit.index) >= 0) {
            // 若未手动选定且当前缓存选手已确认空态，自动顺延到下一位候选选手。
            if (hit.state === "empty" && !is_manual_tab(key)) {
              const next_p = pick_next_unskipped(list, key, Number(hit.index));
              if (next_p) {
                state.specialistPlayerTabs?.set?.(key, playerTabKeyOf(next_p));
                return Number(next_p.index);
              }
            }
            return Number(hit.index);
          }
        }
        const firstIdx = Number(list[0]?.index);
        return Number.isInteger(firstIdx) && firstIdx >= 0 ? firstIdx : 0;
      };
      const requestedPlayerIndex = resolveSelectedPlayerIndex(target.key);
      // 锁定优先：当前英雄已锁定时，停留补齐请求绝不得启动或反向打断 locked=1。
      const self_player_cur = target?.self || (Array.isArray(data?.players) ? data.players.find((p) => p?.isCurrent) : null);
      const live_self_cur = Array.isArray(state.live?.players) ? state.live.players.find((p) => p?.isCurrent) : null;
      const target_already_locked = Boolean(
        ["GameStart", "InProgress", "Reconnect"].includes(String(data?.phase || ""))
        || self_player_cur?.championLocked === true
        || (live_self_cur?.championLocked === true && Number(live_self_cur.championId || 0) === Number(target.championId || 0))
      );
      if (is_dwell_refill && target_already_locked) {
        recordSpecialistRuneClientSkip("locked-priority", target, data);
        return;
      }
      const rec_resolved_key = recommendation?.resolvedPosition && !target.positionOverride && target.championId != null
        ? `${target.championId}:${recommendation.resolvedPosition}`
        : "";
      // 优先复用模块顶层纯函数 norm_spec_key；独立抽取 ensureSpecialistRunes 单测无外层作用域时回退内联实现。
      const resolve_norm_spec_key = typeof norm_spec_key === "function"
        ? norm_spec_key
        : (raw_key) => {
          const text = String(raw_key || "");
          const parts = text.split(":");
          if (parts.length !== 2) return text;
          const mapped = {
            bottom: "adc",
            middle: "mid",
            utility: "support",
            adc: "adc",
            mid: "mid",
            support: "support",
            top: "top",
            jungle: "jungle",
          }[parts[1].toLowerCase()];
          return mapped ? `${parts[0]}:${mapped}` : text;
        };
      const normalized_target_key = resolve_norm_spec_key(target.key);
      const effective_dwell_key = resolve_norm_spec_key(rec_resolved_key || target.key);
      const is_same_dwell_entry = (entry, cand_key, cand_player_idx) => {
        if (!entry) return false;
        if (entry.game_gen !== Number(state.liveGameGeneration || 0)) return false;
        if (entry.key_gen !== Number(state.riotKeyGeneration || 0)) return false;
        if (entry.champ_id !== Number(target.championId || 0)) return false;
        if (entry.player_index !== cand_player_idx) return false;
        if (Number(entry.enemy_id || 0) !== enemy_id) return false;
        const n_entry = resolve_norm_spec_key(entry.target_key);
        const n_cand = resolve_norm_spec_key(cand_key);
        if (n_entry === n_cand) return true;
        if (!target.positionOverride && (n_cand.includes(":auto:") || n_entry.includes(":auto:"))) {
          return n_entry.startsWith(`${Number(target.championId || 0)}:`);
        }
        return false;
      };
      // 换英雄、换分路、换选手、换对位、换局/换凭据或锁定英雄时立即清零旧停留计时（若旧停留补齐正在途中则一并中止）。
      if (!is_warm_only) {
        if (state.specialist_dwell_state && (locked_flag === "1" || target_already_locked || !is_same_dwell_entry(state.specialist_dwell_state, effective_dwell_key, requestedPlayerIndex))) {
          clear_local_dwell("refill");
        }
        if (state.specialist_dwell_done_stay && (locked_flag === "1" || target_already_locked || !is_same_dwell_entry(state.specialist_dwell_done_stay, effective_dwell_key, requestedPlayerIndex))) {
          state.specialist_dwell_done_stay = null;
        }
      }
      const schedule_dwell_refill = (dwell_key, dwell_player_idx) => {
        if (locked_flag !== "0" || target_already_locked || is_dwell_refill || is_warm_only || state.destroyed) return;
        if (_doc?.hidden || (state.section && state.section !== "live")) return;
        const dwell_gen = Number(state.liveGameGeneration || 0);
        const dwell_key_gen = Number(state.riotKeyGeneration || 0);
        const champ_id_num = Number(target.championId || 0);
        const normalized_dwell_key = dwell_key || target.key;
        // 同局、同凭据、同有效目标与同选手的重复推送/推荐回调保持原截止时间，不推迟补齐。
        if (state.specialist_dwell_state?.timer_id && is_same_dwell_entry(state.specialist_dwell_state, normalized_dwell_key, dwell_player_idx)) {
          return;
        }
        // 本次未中断停留已发过一次额度不足补齐时，不因同目标重复事件循环重发。
        if (is_same_dwell_entry(state.specialist_dwell_done_stay, normalized_dwell_key, dwell_player_idx)) {
          return;
        }
        clear_local_dwell(false);
        const timer_id = _setTimer(() => {
          if (state.specialist_dwell_state?.timer_id === timer_id) state.specialist_dwell_state = null;
          if (state.destroyed || dwell_gen !== Number(state.liveGameGeneration || 0) || dwell_key_gen !== Number(state.riotKeyGeneration || 0)) return;
          if (_doc?.hidden || (state.section && state.section !== "live")) return;
          const cur_target = specialistRequestTarget(state.live);
          if (!cur_target || Number(cur_target.championId || 0) !== champ_id_num) return;
          const cur_rec = liveRecommendationsFor(state.live);
          const cur_resolved_key = resolve_norm_spec_key(
            cur_rec?.resolvedPosition && !cur_target.positionOverride && cur_target.championId != null
              ? `${cur_target.championId}:${cur_rec.resolvedPosition}`
              : cur_target.key
          );
          const norm_dwell = resolve_norm_spec_key(normalized_dwell_key);
          const same_target_key = cur_resolved_key === norm_dwell
            || resolve_norm_spec_key(cur_target.key) === norm_dwell
            || (!cur_target.positionOverride && (String(cur_target.key || "").includes(":auto:") || norm_dwell.includes(":auto:")));
          if (!same_target_key) return;
          const cur_self = cur_target.self || (Array.isArray(state.live?.players) ? state.live.players.find((p) => p?.isCurrent) : null);
          if (cur_self?.championLocked === true) return;
          const cur_selected_idx = resolveSelectedPlayerIndex(normalized_dwell_key);
          if (cur_selected_idx !== dwell_player_idx) return;
          void ensureSpecialistRunes(state.live, {
            playerIndex: dwell_player_idx,
            locked: false,
            silentBackground: true,
            dwellRefill: true,
          });
        }, dwell_refill_ms);
        state.specialist_dwell_state = {
          timer_id,
          game_gen: dwell_gen,
          key_gen: dwell_key_gen,
          champ_id: champ_id_num,
          target_key: normalized_dwell_key,
          player_index: dwell_player_idx,
          enemy_id,
        };
      };
      const manual_click_gens = (state.specialistManualClickGens ||= new Map());
      const idle_backfill_gens = (state.specialistIdleBackfillGens ||= new Map());
      const aborted_pending_store = (state.specialistAbortedPending ||= new Set());
      const click_player_scope_key = (champ_id, p_idx) => `${Number(state.liveGameGeneration || 0)}:${Number(champ_id || 0)}:${p_idx}`;
      // 内置在途 key 解析辅助函数（不依赖外层函数，保持 ensureSpecialistRunes 独立抽取兼容）。
      const specialist_auto_flight_key = (candidate) => {
        if (!candidate || candidate.positionOverride || candidate.championId == null) return "";
        const client_pos = candidate.clientPosition;
        if (!client_pos || /^(other|none)$/i.test(client_pos)) {
          return candidate.tier === undefined ? "" : `${candidate.championId}:auto:${candidate.tier}`;
        }
        return `${candidate.championId}:${client_pos}`;
      };
      const resolve_active_flight_key = (cur_state, candidate, rec, flight_active_fn, check_now = Date.now(), allow_without_rec = false) => {
        if (!candidate) return "";
        const is_key_active = (key) => {
          if (!key) return false;
          if (typeof flight_active_fn === "function") return Boolean(flight_active_fn(key, check_now));
          return Boolean(cur_state?.specialistRuneFlights?.has?.(key));
        };
        if (is_key_active(candidate.key)) return candidate.key;
        if (candidate.positionOverride || candidate.championId == null) return "";
        if (!allow_without_rec && !rec?.resolvedPosition) return "";
        const auto_key = specialist_auto_flight_key(candidate);
        if (auto_key && auto_key !== candidate.key && is_key_active(auto_key)) return auto_key;
        if (allow_without_rec && (!candidate.clientPosition || /^(other|none)$/i.test(candidate.clientPosition)) && candidate.tier === undefined) {
          const auto_prefix = `${candidate.championId}:auto:`;
          for (const flight_key of cur_state?.specialistRuneFlights?.keys?.() || []) {
            if (flight_key !== candidate.key && String(flight_key).startsWith(auto_prefix) && is_key_active(flight_key)) {
              return flight_key;
            }
          }
        }
        return "";
      };
      // 记录用户手动点击绝活哥页签的世代，供兜底补发按「每位每次点击最多一次」去重。
      if (options?.manual === true && options?.idleBackfill !== true) {
        const next_click_seq = (state.specialistManualClickSeq = Number(state.specialistManualClickSeq || 0) + 1);
        manual_click_gens.set(click_player_scope_key(target.championId, requestedPlayerIndex), next_click_seq);
      }
      const prev_meta = requestMetaStore.get(`${target.key}#${requestedPlayerIndex}`)
        || requestMetaStore.get(target.key)
        || (rec_resolved_key ? (requestMetaStore.get(`${rec_resolved_key}#${requestedPlayerIndex}`) || requestMetaStore.get(rec_resolved_key)) : null)
        || null;
      const upgraded_locked = Boolean(prev_meta && prev_meta.locked === "0" && locked_flag === "1");
      const enemy_changed = Boolean(prev_meta && Number(prev_meta.enemy || 0) !== enemy_id);
      const force_meta_refresh = upgraded_locked || enemy_changed;

      const rowId = (row) => {
        const t = Number(row?.playedAt || 0);
        return `${row?.title && t > 0 ? row.title : String(row?.key || "")}\0${t}`;
      };
      const rowReady = (row) => !row || row.timelineSettled === true || (row.starterItemIds !== undefined && Array.isArray(row.build?.skillOrder));
      const isPreviewRunes = (rows) => Array.isArray(rows) && rows.some(row => String(row?.key || "").startsWith("specialist-preview-"));
      const hasCompleteRunes = (key) => {
        const existing = state.specialistRunes.get(key);
        return Array.isArray(existing) && existing.length > 0 && !isPreviewRunes(existing);
      };
      const cached = state.specialistRunes.get(target.key) || (normalized_target_key !== target.key ? state.specialistRunes.get(normalized_target_key) : undefined);
      const cachedPlayers = playersStore.get(target.key) || (normalized_target_key !== target.key ? playersStore.get(normalized_target_key) : undefined);
      const previewPosition = cached?.[0]?.key?.startsWith("specialist-preview-") ? cached[0].position : "";
      if (!is_silent_background && upgraded_locked) {
        const existing_for_upgrade = cached || (rec_resolved_key ? state.specialistRunes.get(rec_resolved_key) : null);
        if (Array.isArray(existing_for_upgrade) && existing_for_upgrade.some((r) => r && !String(r.key || "").startsWith("specialist-preview-") && (r.playerIndex == null || Number(r.playerIndex) === requestedPlayerIndex))) {
          is_silent_background = true;
        }
      }

      const now = Date.now();
      // R338 P1：350ms 轻量名单预热（仅拉取 OP.GG 专家榜名单，0 Riot 额度，不写失败冷却也不占正式扫描槽）。
      if (is_warm_only) {
        if ((Array.isArray(cachedPlayers) && cachedPlayers.length > 0) || hasCompleteRunes(target.key) || warmFlights.has(target.key)) {
          return;
        }
        for (const fk of [...warmFlights.keys()]) {
          if (fk === target.key) continue;
          warmFlights.delete(fk);
          state.controllers?.get?.(`live-specialist-warm:${fk}`)?.abort?.();
        }
        const warm_gen = Number(state.liveGameGeneration || 0);
        const warm_key_gen = Number(state.riotKeyGeneration || 0);
        warmFlights.set(target.key, now);
        const warm_query = new URLSearchParams({
          championId: String(target.championId),
          position: previewPosition || target.position,
          progressive: "1",
          complete: "0",
          warmOnly: "1",
          locked: locked_flag,
        });
        if (enemy_id > 0) warm_query.set("enemy", String(enemy_id));
        if (!target.positionOverride && !recommendation?.resolvedPosition && target.tier !== undefined) {
          warm_query.set("resolvePosition", "1");
          warm_query.set("tier", target.tier);
          warm_query.set("gameMode", target.gameMode || "");
          if (String(target.spellKey || "").split("-").includes("11")) warm_query.set("smite", "1");
        }
        try {
          const warm_resp = await api(`/api/gameplay/specialist-runes?${warm_query}`, { priority: "low" }, `live-specialist-warm:${target.key}`, 15000);
          if (warm_gen !== Number(state.liveGameGeneration || 0) || warm_key_gen !== Number(state.riotKeyGeneration || 0) || warmFlights.get(target.key) !== now) return;
          if (Array.isArray(warm_resp?.players) && warm_resp.players.length) {
            const warm_players = warm_resp.players.map((p) => ({ ...p, state: "idle" }));
            const warm_resolved = warm_resp.position ? `${target.championId}:${warm_resp.position}` : target.key;
            if (!playersStore.get(warm_resolved)?.length) playersStore.set(warm_resolved, warm_players);
            if (target.key !== warm_resolved && target.key.includes(":auto:") && !playersStore.get(target.key)?.length) {
              playersStore.set(target.key, warm_players);
            }
          }
        } catch (_) {
          // 预热失败或取消绝不写入失败冷却表。
        } finally {
          if (warmFlights.get(target.key) === now) warmFlights.delete(target.key);
        }
        return;
      }
      const flightActiveForTarget = typeof specialistRuneTargetFlightActive === "function"
        ? specialistRuneTargetFlightActive(target, recommendation, now)
        : (() => {
            const clientPosition = target.clientPosition;
            const autoKey = !clientPosition || /^(other|none)$/i.test(clientPosition)
              ? `${target.championId}:auto:${target.tier}` : `${target.championId}:${clientPosition}`;
            return specialistRuneFlightActive(target.key, now) ||
              (recommendation?.resolvedPosition && !target.positionOverride && autoKey !== target.key && specialistRuneFlightActive(autoKey, now));
          })();

      // 同一目标进行中的手动重试合并成一次；非重试时若同一选手且锁定/对位参数一致也在途跳过。
      if (flightActiveForTarget) {
        // 先找出真正在途的 key（target.key 或对应的 auto key），再读取其选手与元数据判断是否同一位。
        const active_flight_key = resolve_active_flight_key(state, target, recommendation, specialistRuneFlightActive, now, false)
          || resolve_active_flight_key(state, target, recommendation, specialistRuneFlightActive, now, true)
          || target.key;
        const in_flight_player = flightPlayers.get(active_flight_key);
        const in_flight_meta = flightMetaStore.get(active_flight_key);
        // 锁定优先：同目标同选手已有 locked=1 在途时，未锁定或停留补齐请求绝不得反向打断。
        if (in_flight_meta?.locked === "1" && (is_dwell_refill || locked_flag === "0") && (in_flight_player === undefined || in_flight_player === requestedPlayerIndex)) {
          recordSpecialistRuneClientSkip("in-flight", target, data);
          return;
        }
        const same_meta = !in_flight_meta || (in_flight_meta.locked === locked_flag && Number(in_flight_meta.enemy || 0) === enemy_id && (!is_dwell_refill || in_flight_meta.dwell_refill === true));
        if ((isManualRetry || (!force_meta_refresh && same_meta)) && (in_flight_player === undefined || in_flight_player === requestedPlayerIndex)) {
          recordSpecialistRuneClientSkip("in-flight", target, data);
          return;
        }
        // 若被中止的旧选手仍在流式前台加载中，记录未完成标记以确保切回时继续加载且已展示行不丢失。
        if (in_flight_player !== undefined && in_flight_player !== requestedPlayerIndex && in_flight_meta?.dwell_refill !== true) {
          const prev_flight_pending = pendingStore.get(target.key)
            || (active_flight_key !== target.key ? pendingStore.get(active_flight_key) : null)
            || (rec_resolved_key ? pendingStore.get(rec_resolved_key) : null);
          if (prev_flight_pending?.pending === true && (prev_flight_pending.playerIndex == null || Number(prev_flight_pending.playerIndex) === in_flight_player)) {
            aborted_pending_store.add(`${target.key}#${in_flight_player}`);
            if (active_flight_key !== target.key) aborted_pending_store.add(`${active_flight_key}#${in_flight_player}`);
            if (rec_resolved_key) aborted_pending_store.add(`${rec_resolved_key}#${in_flight_player}`);
          }
        }
        // 切到另一位选手，或从预选升为锁定 / 切换对位敌方时中止旧在途 key（含 auto key）与当前 key 的请求，立即按新参数扫描。
        const abort_keys = active_flight_key === target.key ? [target.key] : [active_flight_key, target.key];
        for (const abort_key of abort_keys) {
          if (flightMetaStore.get(abort_key)?.dwell_refill === true) pendingStore.delete(abort_key);
          state.specialistRuneFlights.delete(abort_key);
          state.specialistRuneFlightTokens?.delete(abort_key);
          flightPlayers.delete(abort_key);
          flightMetaStore.delete(abort_key);
          state.controllers?.get?.(`live-specialist-runes:${abort_key}`)?.abort?.();
        }
      }

      // 切到别的选手或别的英雄（含已缓存目标）时，在任何提前 return 之前清掉旧目标在途请求与等待定时器。
      const relatedKeys = new Set([target.key]);
      if (normalized_target_key && normalized_target_key !== target.key) relatedKeys.add(normalized_target_key);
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
      clear_local_dwell("other", { keep_target_keys: relatedKeys });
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

      if (!isManualRetry && !force_meta_refresh && !is_dwell_refill) {
        if (hasRoster) {
          const currentPlayer = cachedPlayers.find((p) => Number(p?.index) === requestedPlayerIndex);
          const pendingInfo = pendingStore.get(target.key) || (rec_resolved_key ? pendingStore.get(rec_resolved_key) : null);
          const waitingForCurrent = pendingInfo && Number(pendingInfo.playerIndex) === requestedPlayerIndex && pendingInfo.waitSeconds > 0;
          if (waitingForCurrent) {
            recordSpecialistRuneClientSkip("waiting-quota", target, data);
            return;
          }
          const pendingForCurrent = Boolean(
            pendingInfo
            && (pendingInfo.pending || pendingInfo.sameMatchupPending || pendingInfo.backgroundPending)
            && (pendingInfo.playerIndex == null || Number(pendingInfo.playerIndex) === requestedPlayerIndex)
          );
          const was_aborted_incomplete = Boolean(
            aborted_pending_store.has(`${target.key}#${requestedPlayerIndex}`)
            || (rec_resolved_key && aborted_pending_store.has(`${rec_resolved_key}#${requestedPlayerIndex}`))
          );
          if (!pendingForCurrent && !was_aborted_incomplete && currentPlayer && (currentPlayer.state === "ready" || currentPlayer.state === "empty") && !previewPosition) {
            const is_cached_paused = Boolean(
              currentPlayer.unlockedSinglePaused === true
              || (currentPlayer.unlockedSinglePaused === undefined && prev_meta?.unlockedSinglePaused === true)
            );
            if (locked_flag === "0" && is_cached_paused) {
              schedule_dwell_refill(rec_resolved_key || target.key, requestedPlayerIndex);
            }
            if (!state.specialistRuneFailures.has(target.key)) noteChampSelectReady("specialists_ready", specialistRequestTarget(state.live)?.key === target.key);
            recordSpecialistRuneClientSkip(currentPlayer.state === "ready" ? "cached" : "cached-empty", target, data);
            return;
          }
        } else if (cached && !previewPosition && !pendingStore.get(target.key)?.pending && !pendingStore.get(target.key)?.sameMatchupPending && !pendingStore.get(target.key)?.backgroundPending) {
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
      aborted_pending_store.delete(`${target.key}#${requestedPlayerIndex}`);
      if (rec_resolved_key) aborted_pending_store.delete(`${rec_resolved_key}#${requestedPlayerIndex}`);
      clearWaitTimer(target.key);
      // 切英雄或发出明确位置请求时，中止其他目标的旧在途请求并清理其等待定时器。
      for (const flightKey of [...state.specialistRuneFlights.keys()]) {
        if (flightKey === target.key) continue;
        state.specialistRuneFlights.delete(flightKey);
        state.specialistRuneFlightTokens?.delete(flightKey);
        flightPlayers.delete(flightKey);
        flightMetaStore.delete(flightKey);
        state.controllers?.get?.(`live-specialist-runes:${flightKey}`)?.abort?.();
      }
      for (const waitKey of [...waitTimers.keys()]) {
        if (waitKey !== target.key) clearWaitTimer(waitKey);
      }

      const gameGeneration = Number(state.liveGameGeneration || 0);
      const keyGeneration = Number(state.riotKeyGeneration || 0);
      const flightToken = (state.specialistRuneFlightSeq = Number(state.specialistRuneFlightSeq || 0) + 1);
      const currentGeneration = () => gameGeneration === Number(state.liveGameGeneration || 0) && keyGeneration === Number(state.riotKeyGeneration || 0);
      const isActiveFlight = () => !state.destroyed && currentGeneration() && state.specialistRuneFlights.get(target.key) === now && state.specialistRuneFlightTokens?.get(target.key) === flightToken;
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
      const scheduleQuotaWait = (waitSec, wait_opts = {}) => {
        const delayMs = Math.max(1000, Math.min((waitSec + 1) * 1000, waitSec * 1000));
        const silent_wait = Boolean(wait_opts.silent_wait);
        const has_rows = Boolean(wait_opts.has_rows);
        const bg_pending = Boolean(wait_opts.background_pending || silent_wait);
        const same_pending = Boolean(wait_opts.same_matchup_pending);
        state.specialistRuneFailures.delete(target.key);
        state.specialistRuneFailures.delete(resolvedKey);
        setPendingState({
          playerIndex: requestedPlayerIndex,
          pending: !silent_wait,
          backgroundPending: bg_pending,
          sameMatchupPending: same_pending,
          hasRows: has_rows,
          waitSeconds: waitSec,
        });
        clearWaitTimer(resolvedKey);
        clearWaitTimer(target.key);
        const timerKey = resolvedKey;
        const timerId = _setTimer(() => {
          waitTimers.delete(timerKey);
          if (silent_wait) {
            // 已有行进入静默续扫时清零 waitSeconds 并保留 backgroundPending，避免请求在途瞬间闪现骨架。
            setPendingState({
              playerIndex: requestedPlayerIndex,
              pending: false,
              backgroundPending: true,
              sameMatchupPending: same_pending,
              hasRows: has_rows,
              waitSeconds: 0,
            });
          } else {
            setPendingState(null);
          }
          if (state.destroyed || !currentGeneration()) {
            if (silent_wait) setPendingState(null);
            return;
          }
          // 窗口隐藏或不在对局页时不发请求也不重排，待回到对局页或窗口恢复由对局刷新自动继续。
          if (_doc?.hidden || state.section !== "live") {
            if (silent_wait) setPendingState(null);
            return;
          }
          if (activeTarget()) {
            void ensureSpecialistRunes(state.live, { playerIndex: requestedPlayerIndex, silentBackground: silent_wait });
          } else if (silent_wait) {
            setPendingState(null);
          }
        }, delayMs);
        waitTimers.set(timerKey, timerId);
        if (!wait_opts.skip_render && activeTarget()) renderLive("rune");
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
      flightMetaStore.set(target.key, {
        champ_id: Number(target.championId || 0),
        target_key: target.key,
        player_index: requestedPlayerIndex,
        locked: locked_flag,
        enemy: enemy_id,
        silentBackground: is_silent_background,
        dwell_refill: is_dwell_refill,
      });
      const attach_matchup_params = (params) => {
        params.set("locked", locked_flag);
        if (enemy_id > 0) params.set("enemy", String(enemy_id));
        if (is_dwell_refill) params.set("refill", "1");
        return params;
      };
      if (!is_silent_background && activeTarget()) renderLive("rune");
      const query = attach_matchup_params(new URLSearchParams({
        championId: String(target.championId),
        position: previewPosition || target.position,
        progressive: "1",
        player: String(requestedPlayerIndex),
      }));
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
      let auto_next_player_index = null;
      const save_request_meta = (paused_flag = false) => {
        // 记录本批响应实际归属的缓存键 resolved_key，供等价分路键查找时识别真实数据落点。
        const meta = {
          championId: Number(target.championId || 0),
          position: resolvedPosition || target.position || "",
          locked: locked_flag,
          enemy: enemy_id,
          playerIndex: requestedPlayerIndex,
          unlockedSinglePaused: Boolean(paused_flag),
          resolved_key: resolvedKey,
        };
        requestMetaStore.set(resolvedKey, meta);
        requestMetaStore.set(`${resolvedKey}#${requestedPlayerIndex}`, meta);
        if (target.key !== resolvedKey) {
          requestMetaStore.set(target.key, meta);
          requestMetaStore.set(`${target.key}#${requestedPlayerIndex}`, meta);
        }
      };
      try {
        let response = await api(`/api/gameplay/specialist-runes?${query}`, {}, `live-specialist-runes:${target.key}`, 30000);
        if (!isActiveFlight()) return;
        // 若 auto 请求因分路源不可用失败，而推荐结果已先解析出明确分路，则按已知分路补拉一次。
        if (!partial && !response?.position && String(response?.reason || "") === "position-source-unavailable") {
          const inherited = inheritedActiveTarget();
          if (inherited && inherited.key !== target.key && inherited.position && !/^(other|none)$/i.test(inherited.position) && !hasCompleteRunes(inherited.key)) {
            resolvedKey = inherited.key;
            resolvedPosition = inherited.position;
            const retryQuery = attach_matchup_params(new URLSearchParams({ championId: String(target.championId), position: inherited.position, progressive: "1", player: String(requestedPlayerIndex) }));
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
            // 增量追加、同对位插入或预览转正式时，按稳定身份（title+playedAt）保留用户已选中的符文行，不跳动。
            if (activeTarget() && Array.isArray(previous) && previous.length && state.selectedRecommendation) {
              const selected = previous.find((row) => String(row?.key || "") === String(state.selectedRecommendation));
              if (selected) {
                const selected_id = rowId(selected);
                const same_key_row = runes.find((row) => String(row?.key || "") === String(state.selectedRecommendation));
                const same_identity = Boolean(
                  same_key_row
                  && (rowId(same_key_row) === selected_id || ((same_key_row?.title ?? "") === (selected?.title ?? "") && Number(same_key_row?.playedAt) === Number(selected?.playedAt)))
                );
                if (!same_identity) {
                  const updated = runes.find((row) => rowId(row) === selected_id || ((row?.title ?? "") === (selected?.title ?? "") && Number(row?.playedAt) === Number(selected?.playedAt)));
                  if (updated?.key) {
                    state.selectedRecommendation = String(updated.key);
                    const choice_scope = `specialist:${resolvedKey}`;
                    if (state.manualRuneChoices?.has?.(choice_scope)) state.manualRuneChoices.set(choice_scope, String(updated.key));
                  }
                }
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
        // R345 P6 / R346 P4 / R347 P4-P5：拆分「当前选手前台加载 (pending)」、「后台静默查新/补齐 (backgroundPending)」与「后台同对位/同位置静默补全」。
        const is_same_matchup_pending = (resp) => Boolean(resp?.sameMatchupPending === true || resp?.samePositionPending === true);
        const is_background_pending = (resp) => Boolean(resp?.backgroundPending === true);
        // 统计当前列表里属于目标选手的非预览行数，避免把其他选手的缓存行误算给当前选手。
        const count_target_rows = (rows, roster_players) => {
          if (!Array.isArray(rows) || !rows.length || isPreviewRunes(rows)) return 0;
          const roster = Array.isArray(roster_players) && roster_players.length ? roster_players : (playersStore.get(resolvedKey) || []);
          const target_entry = roster.find((p) => Number(p?.index) === requestedPlayerIndex) || null;
          const target_tab_key = playerTabKeyOf(target_entry);
          let count = 0;
          for (const row of rows) {
            if (!row || String(row.key || "").startsWith("specialist-preview-")) continue;
            if (row.playerIndex != null && Number.isInteger(Number(row.playerIndex))) {
              if (Number(row.playerIndex) === requestedPlayerIndex) count += 1;
            } else if (target_tab_key) {
              if (playerTabKeyOf(row) === target_tab_key) count += 1;
            } else if (!roster.length) {
              count += 1;
            }
          }
          return count;
        };
        const is_target_pending = (resp) => {
          if (resp?.pending !== true) return false;
          if (hasPlayersRoster(resp)) {
            const entry = resp.players.find((p) => Number(p?.index) === requestedPlayerIndex);
            if (entry && ["empty", "failed"].includes(String(entry.state || ""))) return false;
            if (entry && String(entry.state || "") === "ready") {
              return Boolean((enemy_id > 0 && locked_flag === "1") || read_revision(resp) !== null);
            }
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
            const id = rowId(row);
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
              if (!rowReady(row)) break;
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
          const target_pos = String(resolvedPosition || target.position || "").trim().toLowerCase();
          const valid_pos = (v) => ["top", "jungle", "mid", "adc", "support"].includes(v);
          const is_off_role_row = (row) => {
            if (!row) return false;
            if (row.offRole === true) return true;
            const rp = String(row.position || "").trim().toLowerCase();
            return Boolean(target_pos && valid_pos(target_pos) && rp && valid_pos(rp) && rp !== target_pos);
          };
          // 已有行保持原位顺序，不重排不闪烁；按 key 兜底时校验 playedAt 一致，避免同对位/同位置插入重排键号错配。
          for (const old_row of prev_target) {
            const by_key = old_row?.key ? incoming_target_by_key.get(String(old_row.key)) : null;
            const safe_by_key = by_key && (!Number(old_row?.playedAt) || !Number(by_key?.playedAt) || Number(old_row.playedAt) === Number(by_key.playedAt)) ? by_key : null;
            const hit = incoming_target_by_sig.get(row_sig(old_row)) || safe_by_key;
            if (hit) {
              merged_target.push(hit);
              used_target.add(hit);
            } else if (is_streaming_pending) {
              merged_target.push(old_row);
            }
          }
          // 新完成的行按对局时间从新到旧稳定归类：后到达的同位置对局插到异位对局前面，已有同位置行顺序不变。
          const added_target = usable_target
            .filter((row) => !used_target.has(row))
            .sort((a, b) => Number(b?.playedAt || 0) - Number(a?.playedAt || 0));
          const prev_same_pos = merged_target.filter((row) => !is_off_role_row(row));
          const prev_off_role = merged_target.filter((row) => is_off_role_row(row));
          const added_same_pos = added_target.filter((row) => !is_off_role_row(row));
          const added_off_role = added_target.filter((row) => is_off_role_row(row));
          const ordered_target = [...prev_same_pos, ...added_same_pos, ...prev_off_role, ...added_off_role];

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
          return [...merged_others, ...ordered_target];
        };

        // 检查名册是否需要自动聚焦同对位选手或空态顺延至下一位候选选手。
        const check_auto_switch_player = (resp, is_pending, wait_sec) => {
          if (!hasPlayersRoster(resp) || is_manual_tab(resolvedKey)) return false;
          const roster = resp.players;
          const cur_entry = roster.find((p) => Number(p?.index) === requestedPlayerIndex) || null;
          // 1) 未手动选定时，若出现带同对位标记的候选选手且当前扫描选手非同对位，自动切换并拉取其完整行。
          if (enemy_id > 0 && !has_same_matchup_player(cur_entry)) {
            const same_candidate = roster.find((p) => {
              const idx = Number(p?.index);
              if (!Number.isInteger(idx) || idx < 0 || idx === requestedPlayerIndex) return false;
              const st = String(p?.state || "");
              if (st === "empty" || st === "failed") return false;
              return has_same_matchup_player(p) && !skipEmptyStore.has(`${resolvedKey}#${idx}`) && !skipEmptyStore.has(`${target.key}#${idx}`);
            });
            if (same_candidate) {
              const tab_val = playerTabKeyOf(same_candidate);
              state.specialistPlayerTabs?.set?.(resolvedKey, tab_val);
              if (target.key !== resolvedKey && target.key.includes(":auto:")) state.specialistPlayerTabs?.set?.(target.key, tab_val);
              if (String(same_candidate.state || "") !== "ready") {
                auto_next_player_index = Number(same_candidate.index);
                setPendingState(null);
                return true;
              }
            }
          }
          // 2) 当前选手确认 0 局（state === "empty"，绝非 waiting/scanning/failed）时自动顺延下一位未确认空态的选手。
          if (!is_pending && wait_sec === 0 && String(cur_entry?.state || "") === "empty") {
            skipEmptyStore.add(`${resolvedKey}#${requestedPlayerIndex}`);
            if (target.key !== resolvedKey) skipEmptyStore.add(`${target.key}#${requestedPlayerIndex}`);
            const next_candidate = pick_next_unskipped(roster, resolvedKey, requestedPlayerIndex);
            if (next_candidate) {
              const tab_val = playerTabKeyOf(next_candidate);
              state.specialistPlayerTabs?.set?.(resolvedKey, tab_val);
              if (target.key !== resolvedKey && target.key.includes(":auto:")) state.specialistPlayerTabs?.set?.(target.key, tab_val);
              if (String(next_candidate.state || "") !== "ready") {
                auto_next_player_index = Number(next_candidate.index);
              }
              return true;
            }
          }
          return false;
        };

        // 统一处理首包与 complete=1 轮询响应，消除重复分支。
        const apply_poll_response = (response, is_complete_round) => {
          if (response?.position) {
            resolvedPosition = response.position;
            resolvedKey = `${target.championId}:${response.position}`;
          }
          savePlayers(response?.players);
          const list = !is_complete_round && Array.isArray(response) ? response : Array.isArray(response?.runes) ? response.runes : null;
          const cur_entry = hasPlayersRoster(response)
            ? response.players.find((p) => Number(p?.index) === requestedPlayerIndex) || null
            : null;
          const single_paused = Boolean(locked_flag === "0" && (response?.unlockedSinglePaused === true || cur_entry?.unlockedSinglePaused === true));
          save_request_meta(single_paused);
          const top_wait_sec = Math.max(0, Math.round(Number(response?.waitSeconds) || 0));
          const player_wait_sec = String(cur_entry?.state || "") === "waiting"
            ? Math.max(0, Math.round(Number(cur_entry?.waitSeconds) || 0))
            : 0;
          const wait_sec = top_wait_sec > 0 ? top_wait_sec : player_wait_sec;
          const rev = read_revision(response);
          const pending = is_target_pending(response);
          const same_matchup_pending = is_same_matchup_pending(response);
          const background_pending = is_background_pending(response);
          const resp_reason = String(response?.reason || "");
          // 后端返回取消原因时直接退出且绝不记入 60s 失败冷却，方便切回英雄立即重试。
          if (resp_reason === "canceled" || resp_reason === "cancelled") {
            setPendingState(null);
            return { action: "return" };
          }
          if (wait_sec > 0) {
            const merged_wait = list?.length
              ? merge_specialist_runes(state.specialistRunes.get(resolvedKey), list, true, response?.players)
              : [];
            const rows_for_count = merged_wait.length ? merged_wait : state.specialistRunes.get(resolvedKey);
            const has_rows = count_target_rows(rows_for_count, response?.players) > 0 || Number(cur_entry?.runeCount) > 0;
            // R347 P5：选手处于 waiting 且已有 >= 1 行（或后端显式 pending === false）时，转入后台静默等待，不展示加载骨架。
            const silent_wait = Boolean(has_rows || response?.pending === false);
            scheduleQuotaWait(wait_sec, {
              silent_wait,
              has_rows,
              background_pending,
              same_matchup_pending,
              skip_render: Boolean(merged_wait.length),
            });
            if (merged_wait.length) {
              update(merged_wait, isPreviewRunes(merged_wait));
            }
            return { action: "return" };
          }
          if (isFailureReason(resp_reason)) {
            if (list?.length && hasPlayersRoster(response)) {
              const merged_fail = merge_specialist_runes(state.specialistRunes.get(resolvedKey), list, false, response?.players);
              if (merged_fail.length) update(merged_fail, isPreviewRunes(merged_fail));
            }
            setPendingState(null);
            recordFailure({ reason: resp_reason === "position-source-unavailable" ? "upstream-error" : resp_reason, at: Date.now() }, !response?.position);
            return { action: is_complete_round ? "return" : "stop", rev, pending, same_matchup_pending, background_pending, list, reason: resp_reason };
          }
          if (resp_reason === "no-position-sample" && (!list || !list.length)) {
            setPendingState(null);
            if (check_auto_switch_player(response, false, 0)) {
              return { action: "stop", rev, pending: false, same_matchup_pending: false, background_pending: false, list: [], reason: "" };
            }
            write_empty_sample(response);
            return { action: is_complete_round ? "return" : "stop", rev, pending, same_matchup_pending, background_pending, list, reason: resp_reason };
          }
          if (!list) throw new Error(is_complete_round ? "绝活哥符文补全失败" : "绝活哥符文数据不完整");
          if ((is_complete_round || partial) && !list.length && !hasPlayersRoster(response) && !hasCompleteRunes(resolvedKey) && !((pending || same_matchup_pending || background_pending) && rev !== null)) {
            throw new Error("绝活哥符文补全失败");
          }
          const keep_player_pending = is_complete_round ? Boolean(pending && rev !== null) : pending;
          const keep_same_matchup = is_complete_round ? Boolean(same_matchup_pending && rev !== null) : same_matchup_pending;
          const keep_background = is_complete_round ? Boolean(background_pending && rev !== null) : background_pending;
          const keep_polling = keep_player_pending || keep_same_matchup || keep_background;
          const merged = list.length ? merge_specialist_runes(state.specialistRunes.get(resolvedKey), list, keep_player_pending, response?.players) : [];
          const has_rows = count_target_rows(merged.length ? merged : state.specialistRunes.get(resolvedKey), response?.players) > 0 || Number(cur_entry?.runeCount) > 0;
          // 当本轮已无前台 pending（进入后台静默查新/同对位补全，或已收敛完毕尚未退出 finally 清理 flight）时，
          // 同步把当前 flight 标为 silentBackground，避免 update() 触发渲染时因 flightActive=true 闪出 loading=true。
          if (!keep_player_pending) {
            const fm = flightMetaStore.get(target.key);
            if (fm) fm.silentBackground = true;
          }
          setPendingState(keep_polling
            ? {
                playerIndex: requestedPlayerIndex,
                pending: keep_player_pending,
                sameMatchupPending: keep_same_matchup,
                backgroundPending: keep_background,
                hasRows: has_rows,
                waitSeconds: 0,
              }
            : null);
          const switched = check_auto_switch_player(response, keep_player_pending, 0);
          if (merged.length || (!keep_polling && !is_complete_round && !switched)) {
            update(merged, isPreviewRunes(merged));
          } else if (hasPlayersRoster(response) && activeTarget()) {
            renderLive("rune");
          }
          if (switched && auto_next_player_index !== null) {
            return { action: "stop", rev, pending: false, same_matchup_pending: false, background_pending: false, list, reason: resp_reason };
          }
          if (!keep_polling && wait_sec === 0 && !switched && locked_flag === "0") {
            if (!is_dwell_refill && single_paused) {
              schedule_dwell_refill(resolvedKey, requestedPlayerIndex);
            } else if (is_dwell_refill && single_paused) {
              // 停留补齐因额度不足仍停在单条时，记录本次停留已完成补齐尝试，防止同目标重复推送循环重发。
              state.specialist_dwell_done_stay = {
                game_gen: gameGeneration,
                key_gen: keyGeneration,
                champ_id: Number(target.championId || 0),
                target_key: resolvedKey,
                player_index: requestedPlayerIndex,
                enemy_id,
              };
            } else if (!single_paused) {
              state.specialist_dwell_done_stay = null;
            }
          }
          return { action: keep_polling ? "continue" : "stop", rev, pending, same_matchup_pending, background_pending, list, reason: resp_reason };
        };

        const init_res = apply_poll_response(response, false);
        if (init_res.action === "return") return;

        const needs_complete = init_res.action === "continue"
          && (init_res.list.length > 0 || hasPlayersRoster(response) || init_res.rev !== null)
          && (!partial || init_res.rev !== null);
        if (needs_complete && !isFailureReason(init_res.reason)) {
          let since_rev = init_res.rev !== null ? init_res.rev : 0;
          const max_complete_rounds = 12;
          let complete_rounds = 0;
          let stalled_rounds = 0;
          while (isActiveFlight() && complete_rounds < max_complete_rounds) {
            complete_rounds += 1;
            partial = true;
            const complete = attach_matchup_params(new URLSearchParams({
              championId: String(target.championId),
              position: response.position || resolvedPosition || target.position,
              progressive: "1",
              complete: "1",
              player: String(requestedPlayerIndex),
              since: String(since_rev),
            }));
            response = await api(`/api/gameplay/specialist-runes?${complete}`, {}, `live-specialist-runes:${target.key}`, 30000);
            if (!isActiveFlight()) return;
            const step_res = apply_poll_response(response, true);
            if (step_res.action === "return") return;
            if (step_res.action !== "continue") break;
            if (step_res.rev > since_rev) {
              since_rev = step_res.rev;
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
        if (response?.ranksPending === true && !response?.pending && !response?.sameMatchupPending && !response?.backgroundPending && resolvedPosition) {
          const rankToken = (state.specialistRankToken = Number(state.specialistRankToken || 0) + 1);
          const rankActive = () => !state.destroyed && state.specialistRankToken === rankToken && currentGeneration()
            && state.section === "live" && ["ChampSelect", "InProgress"].includes(state.live?.phase) && activeTarget();
          const pollRanks = (attempt) => {
            if (attempt >= 3 || !rankActive()) return;
            state.specialistRankTimer = setTimeout(async () => {
              state.specialistRankTimer = 0;
              if (!rankActive()) return;
              try {
                const q = attach_matchup_params(new URLSearchParams({ championId: String(target.championId), position: resolvedPosition, progressive: "1", complete: "1", player: String(requestedPlayerIndex), since: "0" }));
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
        const is_cancelled = error?.name === "RequestCancelled" || error?.name === "AbortError" || error?.errorKind === "canceled";
        if (isActiveFlight() && !is_cancelled) {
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
          flightMetaStore.delete(target.key);
        }
        // 兜底补发：请求结束且无在途请求时，若手动选中的选手仍处于 idle，按点击世代去重自动补发一次，绝不循环。
        const try_backfill_manual_idle_player = () => {
          if (state.destroyed || !currentGeneration() || !activeTarget()) return false;
          const cur_target = specialistRequestTarget(state.live);
          if (!cur_target) return false;
          const cur_rec = liveRecommendationsFor(state.live);
          const check_now = Date.now();
          const cur_flight_active = (typeof specialistRuneTargetFlightActive === "function"
            && Boolean(specialistRuneTargetFlightActive(cur_target, cur_rec, check_now)))
            || Boolean(resolve_active_flight_key(state, cur_target, cur_rec, specialistRuneFlightActive, check_now, true));
          if (cur_flight_active) return false;

          const cur_auto_key = specialist_auto_flight_key(cur_target);
          const tab_key_candidates = [];
          for (const candidate_key of [cur_target.key, resolvedKey, target.key, cur_auto_key]) {
            if (candidate_key && !tab_key_candidates.includes(candidate_key)) tab_key_candidates.push(candidate_key);
          }
          let manual_tab_value = "";
          for (const candidate_key of tab_key_candidates) {
            if (state.specialistManualTabs?.has?.(candidate_key)) {
              const tab_val = state.specialistPlayerTabs?.get?.(candidate_key) || "";
              if (tab_val) {
                manual_tab_value = tab_val;
                if (candidate_key !== cur_target.key) {
                  state.specialistPlayerTabs?.set?.(cur_target.key, tab_val);
                  state.specialistManualTabs?.add?.(cur_target.key);
                }
                break;
              }
            }
          }
          if (!manual_tab_value) return false;

          let roster = null;
          for (const candidate_key of tab_key_candidates) {
            const list = playersStore.get(candidate_key);
            if (Array.isArray(list) && list.length) {
              roster = list;
              break;
            }
          }
          if (!roster) return false;

          const selected_entry = roster.find((p) => playerTabKeyOf(p) === manual_tab_value);
          const selected_idx = Number(selected_entry?.index);
          if (!selected_entry || !Number.isInteger(selected_idx) || selected_idx < 0) return false;
          if (String(selected_entry.state || "") !== "idle") return false;

          const cur_pending = pendingStore.get(cur_target.key)
            || (resolvedKey !== cur_target.key ? pendingStore.get(resolvedKey) : null);
          if (cur_pending && Number(cur_pending.playerIndex) === selected_idx && Number(cur_pending.waitSeconds) > 0) {
            return false;
          }
          const raw_target_fail = parseRawFailure(state.specialistRuneFailures.get(cur_target.key));
          const raw_player_fail = parseRawFailure(playerFailures.get(`${cur_target.key}#${selected_idx}`));
          const active_fail = (() => {
            if (raw_target_fail && ["riot-key-missing", "riot-key-invalid", "riot-relay-unavailable"].includes(raw_target_fail.reason)) return raw_target_fail;
            if (raw_player_fail) return raw_player_fail;
            if (raw_target_fail && (raw_target_fail.playerIndex === null || raw_target_fail.playerIndex === selected_idx)) return raw_target_fail;
            return null;
          })();
          if (active_fail && check_now - active_fail.at < 60_000) return false;

          const backfill_key = click_player_scope_key(cur_target.championId, selected_idx);
          const cur_click_gen = Number(manual_click_gens.get(backfill_key) || 0);
          if (idle_backfill_gens.has(backfill_key) && idle_backfill_gens.get(backfill_key) === cur_click_gen) {
            return false;
          }
          idle_backfill_gens.set(backfill_key, cur_click_gen);
          void ensureSpecialistRunes(state.live, {
            playerIndex: selected_idx,
            idleBackfill: true,
          });
          return true;
        };
        if (auto_next_player_index !== null && !state.destroyed && currentGeneration() && activeTarget()) {
          void ensureSpecialistRunes(state.live, {
            playerIndex: auto_next_player_index,
            locked: locked_flag === "1",
            enemyChampionId: enemy_id,
            autoAdvance: true,
          });
        } else if (!try_backfill_manual_idle_player() && activeTarget()) {
          renderLive("rune");
        }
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
    clear_dwell_refill_timer(state, "all");
    const clearFn = typeof state?._clearSpecialistWaitTimer === "function" ? state._clearSpecialistWaitTimer : clearTimeout;
    for (const timerId of state.specialistWaitTimers?.values?.() || []) clearFn(timerId);
    for (const key of ["specialistWaitTimers", "specialistPending", "specialistPlayers", "specialistRuneFlightPlayers", "specialistPlayerFailures", "specialistAutoSkipEmpty", "specialistRequestMeta", "specialistFlightMeta", "specialistWarmFlights", "specialistManualClickGens", "specialistIdleBackfillGens", "specialistAbortedPending"]) state[key]?.clear?.();
    if (state) {
      state.specialistManualClickSeq = 0;
      state.specialist_dwell_done_stay = null;
    }
    close_lane_matchup_menu();
  }

  // 清理挂起的 supplement 重试定时器与 flight 记账；传入 targetKey 时仅清该目标并中止其在途请求。
  function cancelAll(state, targetKey) {
    if (!targetKey && state) {
      clear_dwell_refill_timer(state, "unlocked");
      clearTimeout(state.proRuneTimer);
      state.proRuneTimer = 0;
      state.proRuneCancelRetries?.clear?.();
      clearTimeout(state.specialistRankTimer);
      state.specialistRankTimer = 0;
      state.specialistRankToken = Number(state.specialistRankToken || 0) + 1;
      clearTimeout(state.champSelectDebounce?.timer350);
      clearTimeout(state.champSelectDebounce?.timer700);
      state.champSelectDebounce = null;
      resetPlayers(state);
      state._runeRowFill?.dispose?.();
    } else if (targetKey && state) {
      if (state.specialist_dwell_state?.target_key === targetKey) {
        clear_dwell_refill_timer(state, false);
      }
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
    const dots = "<p><i></i><i></i><i></i></p>".repeat(3);
    const col = `<div><b></b>${dots}</div>`;
    return `<div class="specialist-player-skeleton-row" data-skeleton-row-key="${escape_skeleton_attr(row_key)}" aria-hidden="true"><div class="specialist-skeleton-head"><span><i></i><u></u><b></b></span><span><u></u><b></b></span></div><div class="specialist-skeleton-board">${col}${col}<div class="is-shards"><b></b>${dots}</div></div><div class="specialist-skeleton-footer"><span>${"<i></i>".repeat(6)}</span><p>${"<i></i>".repeat(8)}</p></div></div>`;
  }

  // 绝活哥等待额度恢复或扫描中的骨架占位，支持指定行数与稳定复用键。
  function skeletonMarkup(label = "正在加载选手符文", row_count = 2, scope_key = "default") {
    const safe_count = Math.max(1, Math.min(3, Math.round(Number(row_count) || 2)));
    const safe_scope = String(scope_key || "default");
    const rows_html = Array.from({ length: safe_count }, (_, idx) => skeleton_row_markup(`${safe_scope}:${idx}`)).join("");
    return `<div class="specialist-player-skeleton" role="status" aria-label="${escape_skeleton_attr(label)}" data-skeleton-key="${escape_skeleton_attr(safe_scope)}">${rows_html}</div>`;
  }

  // 判断指定选手是否已拥有至少 1 条非预览符文行（优先按选手精确统计，避免跨选手误判）。
  function player_has_existing_rows(player, meta, options) {
    if (options?.has_rows === true) return true;
    if (options?.has_rows === false) return false;
    if (Number(player?.runeCount) > 0) return true;
    const player_index = Number(player?.index);
    const has_index = Number.isInteger(player_index) && player_index >= 0;
    if (meta?.rowCounts && typeof meta.rowCounts.get === "function" && has_index) {
      return Number(meta.rowCounts.get(player_index) || 0) > 0;
    }
    if (meta?.hasRows === true || Number(meta?.rowCount) > 0) return true;
    const pending_info = meta?.pendingInfo;
    if (pending_info && pending_info.hasRows === true) {
      if (!has_index || pending_info.playerIndex == null || Number(pending_info.playerIndex) === player_index) {
        return true;
      }
    }
    return false;
  }

  // 判断当前选中选手的加载、失败与请求在途状态，供空态与尾部骨架共用。
  // R345 P6 / R347 P5：
  // 1) 当前选手已 ready，或仅有后台静默任务（sameMatchupPending/backgroundPending 且 !pending）时立即停止骨架；
  // 2) 选手处于 waiting 且已有 >= 1 条行（或显式 pending === false）时绝不显示骨架，仅 0 行时显示加载骨架。
  function resolve_player_loading_state(player, meta, options) {
    const pending_info = meta?.pendingInfo || null;
    const has_explicit_meta_pending = typeof meta?.pending === "boolean";
    const has_explicit_info_pending = typeof pending_info?.pending === "boolean";
    const explicit_not_pending = Boolean(
      (has_explicit_meta_pending && meta.pending === false)
      || (!has_explicit_meta_pending && has_explicit_info_pending && pending_info.pending === false)
    );
    const wait_seconds = Number(pending_info?.waitSeconds || 0);
    const has_background_flag = Boolean(
      meta?.sameMatchupPending === true
      || meta?.backgroundPending === true
      || pending_info?.sameMatchupPending === true
      || pending_info?.backgroundPending === true
    );
    const background_only = Boolean(
      has_background_flag
      && (has_explicit_meta_pending ? meta.pending === false : true)
      && (has_explicit_info_pending ? pending_info.pending === false : true)
    );
    const has_rows = player_has_existing_rows(player, meta, options);

    if (!player) {
      if (background_only || (explicit_not_pending && (wait_seconds <= 0 || has_rows))) {
        return { failed: false, loading: false, flight_matches: Boolean(meta?.flightActive) };
      }
      const has_pending = Boolean(
        (has_explicit_meta_pending && meta.pending)
        || (pending_info && (pending_info.pending === true || (wait_seconds > 0 && !explicit_not_pending && !has_rows)))
      );
      return { failed: false, loading: Boolean(has_pending || meta?.flightActive), flight_matches: Boolean(meta?.flightActive) };
    }
    const player_index = Number(player.index);
    const has_index = Number.isInteger(player_index) && player_index >= 0;
    const player_state = String(player.state || "");
    const flight_matches = Boolean(
      meta?.flightActive
      && (!has_index || meta.flightPlayer == null || Number(meta.flightPlayer) === player_index)
    );
    if (player_state === "ready") {
      return { failed: false, loading: false, flight_matches };
    }
    // R347 P5：额度冷却 waiting 态下已有 >= 1 条行（或后端显式 pending === false）时绝不显示骨架。
    if (player_state === "waiting" && (has_rows || explicit_not_pending)) {
      return { failed: false, loading: false, flight_matches };
    }
    const info_matches_player = Boolean(
      !has_index || !pending_info || pending_info.playerIndex == null || Number(pending_info.playerIndex) === player_index
    );
    const wait_pending = Boolean(wait_seconds > 0 && !explicit_not_pending && !has_rows);
    const pending_matches = Boolean(
      ((has_explicit_meta_pending && meta.pending)
        || (pending_info && (pending_info.pending === true || wait_pending)))
      && info_matches_player
    );
    if (player_state === "failed" && !pending_matches && !(flight_matches && !background_only)) {
      return { failed: true, loading: false, flight_matches };
    }
    if (background_only || (explicit_not_pending && (wait_seconds <= 0 || has_rows))) {
      return { failed: false, loading: false, flight_matches };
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
    const status = resolve_player_loading_state(player, meta, { has_rows: false });
    if (status.failed) {
      return `<div class="recommendation-empty"><strong>韩服绝活哥符文读取失败，请稍后重试。</strong><button class="text-button" type="button" data-retry-specialist-runes${status.flight_matches ? ' disabled aria-busy="true"' : ""}>重试</button></div>`;
    }
    if (status.loading) {
      const key = scope_key || `player:${player.index ?? 0}`;
      return skeletonMarkup("正在加载选手符文", 2, key);
    }
    return "";
  }

  // 已有对局行但尚未扫完时，在列表尾部保留 1 个稳定键骨架行；waiting/扫完/后台静默任务/失败时返回空字符串。
  function trailingSkeleton(player, meta, scope_key = "") {
    const status = resolve_player_loading_state(player, meta, { has_rows: true });
    if (status.failed || !status.loading) return "";
    const key = scope_key || `player:${player?.index ?? 0}`;
    return skeletonMarkup("正在加载更多选手符文", 1, key);
  }

  // 仅原位更新绝活哥对局列表：职业选手页或外层状态变化时返回 false，回退完整更新路径。
  function patch_specialist_games_panel(current, next, preserve_images, stamp_rows, stats) {
    if (!current || !next) return false;
    const cur_games = current.querySelector?.(".specialist-player-games");
    const next_games = next.querySelector?.(".specialist-player-games");
    if (!cur_games || !next_games) return false;
    const cur_tab = current.querySelector?.(".rune-source-tabs")?.querySelector?.(".is-active");
    const next_tab = next.querySelector?.(".rune-source-tabs")?.querySelector?.(".is-active");
    if ((cur_tab && cur_tab.dataset?.runeSource !== "specialist") || (next_tab && next_tab.dataset?.runeSource !== "specialist")) {
      return false;
    }
    const cur_player_tabs = current.querySelector?.(".specialist-player-tabs");
    const next_player_tabs = next.querySelector?.(".specialist-player-tabs");
    if (
      cur_games.getAttribute?.("aria-label") === "职业比赛符文"
      || next_games.getAttribute?.("aria-label") === "职业比赛符文"
      || cur_player_tabs?.getAttribute?.("aria-label") === "职业选手"
      || next_player_tabs?.getAttribute?.("aria-label") === "职业选手"
      || current.querySelector?.(".pro-player-tab")
      || next.querySelector?.(".pro-player-tab")
    ) {
      return false;
    }
    // 沿祖先链核对除对局列表与底部操作栏之外的全部同级节点，外层状态任一变化均走完整路径。
    let cur_branch = cur_games;
    let next_branch = next_games;
    while (cur_branch && next_branch && cur_branch !== current && next_branch !== next) {
      const cur_parent = cur_branch.parentNode;
      const next_parent = next_branch.parentNode;
      if (!cur_parent || !next_parent) return false;
      const cur_kids = [...cur_parent.children];
      const next_kids = [...next_parent.children];
      if (cur_kids.length !== next_kids.length) return false;
      for (let i = 0; i < cur_kids.length; i += 1) {
        const c = cur_kids[i];
        const n = next_kids[i];
        if (c === cur_branch && n === next_branch) continue;
        if (c === cur_branch || n === next_branch) return false;
        if (c.classList?.contains("recommendation-action") && n.classList?.contains("recommendation-action")) continue;
        if (c.outerHTML !== n.outerHTML) return false;
      }
      cur_branch = cur_parent;
      next_branch = next_parent;
    }
    if (cur_branch !== current || next_branch !== next) return false;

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

  // 完整替换路径按稳定键复用骨架行，保留动画寿命。
  function reuse_skeleton_rows(current, next) {
    const old_rows = new Map([...current.querySelectorAll(".specialist-player-skeleton-row[data-skeleton-row-key]")].map((row) => [row.dataset.skeletonRowKey, row]));
    for (const row of next.querySelectorAll(".specialist-player-skeleton-row[data-skeleton-row-key]")) {
      const old = old_rows.get(row.dataset.skeletonRowKey);
      if (old) row.replaceWith(old);
    }
  }

  // 常见 LPL/LCK 队伍缩写，用于在国际赛事（Worlds/MSI 等）中保持赛区优先排序。
  const PRIORITY_PRO_TEAMS = new Set([
    "BLG", "AL", "TES", "JDG", "WE", "LGD", "TT", "EDG", "NIP", "IG", "WB", "WBG", "LNG", "FPX", "RNG", "OMG", "RA", "UP",
    "HLE", "T1", "GEN", "KT", "DK", "BRO", "BFX", "KRX", "DRX", "NS", "DNS", "KDF", "FOX", "OKB",
  ]);
  const VALID_LANE_POSITIONS = new Set(["top", "jungle", "mid", "adc", "support"]);

  // 判断职业对局行是否属于 LPL/LCK 优先赛区。
  function is_priority_pro_row(cfg) {
    if (!cfg) return false;
    const league = String(cfg.league || cfg.region || "").trim().toUpperCase();
    if (league === "LPL" || league === "LCK") return true;
    const ev = String(cfg.eventLabel || "").trim().toUpperCase();
    if (/^(LPL|LCK)\b/.test(ev)) return true;
    const team = String(cfg.title || "").trim().split(/\s+/)[0].toUpperCase();
    return PRIORITY_PRO_TEAMS.has(team);
  }

  // 判断绝活哥对局行是否为可用于同对位双置顶的完整行（排除 preview 与碎片不完整行）。
  function is_complete_matchup_row(row) {
    if (!row) return false;
    if (String(row.key || "").startsWith("specialist-preview-")) return false;
    return row.selectedComplete !== false;
  }

  // 峡谷无系统分路时的内联回退（训练模式 / 自定义房间：手动覆盖 > 进局惩戒打野 > 已解析分路 > 英雄主分路）。
  function fallback_self_position(state, data, self, norm_pos) {
    const direct = norm_pos(self?.position);
    if (VALID_LANE_POSITIONS.has(direct)) return direct;
    const mode = String(data?.gameMode || "").trim().toUpperCase();
    const map_id = Number(data?.mapId || 0);
    if (map_id === 12 || map_id === 30 || ["ARAM", "KIWI", "CHERRY", "ARENA"].includes(mode)) return "";
    const own_id = Number(self?.championId) > 0
      ? Number(self.championId)
      : (self?.championLocked !== true && Number(self?.championPickIntent) > 0 ? Number(self.championPickIntent) : 0);
    const base_key = own_id > 0 ? `${own_id}:${mode}:${map_id}` : "";
    const override = base_key ? norm_pos(state?.livePositionOverride?.get?.(base_key)) : "";
    if (VALID_LANE_POSITIONS.has(override)) return override;
    const phase = String(data?.phase || "");
    if (["GameStart", "InProgress", "Reconnect"].includes(phase) && (Number(self?.spell1Id) === 11 || Number(self?.spell2Id) === 11)) {
      return "jungle";
    }
    if (own_id <= 0) return "";
    const rec_pos = norm_pos(data?.recommendations?.resolvedPosition);
    if (VALID_LANE_POSITIONS.has(rec_pos)) return rec_pos;
    const primary = norm_pos(self?.primaryPosition);
    return VALID_LANE_POSITIONS.has(primary) ? primary : "";
  }

  // 解析本局敌方已锁定英雄列表与当前生效的对位敌方（选人阶段严格仅含已锁定敌方，支持训练模式回退）。
  function resolve_lane_enemy(state, data, live_position_value, lane_matchup_context, effective_self_position) {
    const empty = { enemy: null, enemies: [], position: "", manual_id: 0, self_pos_known: false };
    if (!data || !Array.isArray(data.players)) return empty;
    const phase = String(data.phase || "");
    const in_champ_select = phase === "ChampSelect";
    const in_active_game = in_champ_select || ["GameStart", "InProgress", "Reconnect"].includes(phase);
    if (!in_active_game) return empty;
    const self = data.players.find((p) => p?.isCurrent);
    if (!self) return empty;
    const norm_pos = typeof live_position_value === "function" ? live_position_value : (v) => String(v || "").toLowerCase();
    const position = typeof effective_self_position === "function"
      ? norm_pos(effective_self_position(data, self))
      : fallback_self_position(state, data, self, norm_pos);
    const self_pos_known = VALID_LANE_POSITIONS.has(position);
    const self_team = Number(self.teamId || 0);
    const enemies = data.players.filter((p) => (
      !p?.isAlly && !p?.isCurrent
      && self_team > 0 && Number(p?.teamId || 0) > 0 && Number(p.teamId) !== self_team
      && Number(p?.championId || 0) > 0
      && (!in_champ_select || p.championLocked === true)
    ));
    if (!self_pos_known || !enemies.length) {
      return { enemy: null, enemies, position, manual_id: 0, self_pos_known };
    }
    const game_key = String(data.gameId || "");
    const manual_id = Number(state?.manualLaneOpponent?.get?.(game_key) || 0);
    if (in_champ_select && typeof lane_matchup_context === "function") {
      const ctx = lane_matchup_context(data);
      return { enemy: ctx?.enemy || null, enemies, position, manual_id, self_pos_known };
    }
    const manual = manual_id > 0 ? enemies.find((p) => Number(p.championId) === manual_id) : null;
    const known = enemies.find((p) => norm_pos(p.position) === position);
    const inferred = enemies.find((p) => !norm_pos(p.position) && norm_pos(p.inferredPosition) === position);
    const primary = enemies.find((p) => !norm_pos(p.position) && !norm_pos(p.inferredPosition) && norm_pos(p.primaryPosition) === position);
    return { enemy: manual || known || inferred || primary || null, enemies, position, manual_id, self_pos_known };
  }

  // 统一完成职业选手与绝活哥的全量分组、同对位双置顶排序、页签截断与非侵入式自动聚焦。
  function prepare_matchup_groups({
    state, data, items, source, meta, target, live_position_value, lane_matchup_context, champion_display_name, effective_self_position,
  }) {
    const is_pro = source === "pro";
    const lane = resolve_lane_enemy(state, data, live_position_value, lane_matchup_context, effective_self_position);
    const enemy_id = Number(lane.enemy?.championId || 0);
    const enemy_name = lane.enemy?.championName || (enemy_id > 0 && typeof champion_display_name === "function" ? champion_display_name(enemy_id) : "") || "";

    // 全量归组，绝不在排序前提前截断候选选手。
    const groups = [];
    const roster_players = !is_pro && Array.isArray(meta?.players) && meta.players.length ? meta.players : null;
    if (roster_players) {
      const by_player = new Map();
      const by_index = new Map();
      roster_players.forEach((p, orig_idx) => {
        const idx = Number.isInteger(Number(p?.index)) ? Number(p.index) : orig_idx;
        const key = p?.playerName && p?.tagLine ? `${p.playerName}#${p.tagLine}` : p?.playerName || `绝活哥 ${idx + 1}`;
        const entry = { key, games: [], player: { ...p, index: idx }, orig_idx };
        groups.push(entry);
        by_player.set(key, entry);
        by_index.set(idx, entry);
      });
      for (const [index, item] of (items || []).entries()) {
        const idx = item.playerIndex != null && Number.isInteger(Number(item.playerIndex)) ? Number(item.playerIndex) : -1;
        const fallback_key = item.playerName && item.tagLine ? `${item.playerName}#${item.tagLine}` : item.playerName || item.title || "绝活哥";
        const target_entry = (idx >= 0 ? by_index.get(idx) : null) || by_player.get(fallback_key);
        if (target_entry) {
          target_entry.games.push({ config: item, choiceKey: String(item.key || `specialist-${index}`) });
        }
      }
    } else {
      const by_player = new Map();
      for (const [index, item] of (items || []).entries()) {
        const key = is_pro
          ? (item.title || item.playerName || "职业选手")
          : (item.playerName && item.tagLine ? `${item.playerName}#${item.tagLine}` : item.playerName || item.title || "绝活哥");
        if (!by_player.has(key)) {
          const entry = { key, games: [], player: null, orig_idx: groups.length };
          by_player.set(key, entry);
          groups.push(entry);
        }
        by_player.get(key).games.push({ config: item, choiceKey: String(item.key || `${is_pro ? "pro" : "specialist"}-${index}`) });
      }
    }

    const row_is_same = (cfg) => Boolean(
      enemy_id > 0
      && Number(cfg?.opponentChampionId || 0) === enemy_id
      && (is_pro || is_complete_matchup_row(cfg))
    );

    // 计算每位候选选手的同对位标记、赛区优先级与排序时间，先全量排序再截断页签上限（3 位）。
    for (const group of groups) {
      const same_games = enemy_id > 0 ? group.games.filter((g) => row_is_same(g.config)) : [];
      group.has_same = Boolean(
        enemy_id > 0
        && (same_games.length > 0 || (!is_pro && (group.player?.hasSameMatchup === true || Number(group.player?.sameMatchupCount || 0) > 0)))
      );
      if (is_pro) {
        group.is_priority = group.games.some((g) => is_priority_pro_row(g.config));
        const latest_same = same_games.reduce((m, g) => Math.max(m, Number(g.config?.playedAt || 0)), 0);
        const latest_all = group.games.reduce((m, g) => Math.max(m, Number(g.config?.playedAt || 0)), 0);
        group.sort_time = same_games.length > 0 ? latest_same : latest_all;
      }
    }

    // R346 P4：耗尽上限且无合格对局（state === "empty" 且无行）的绝活哥不显示空页签（除非全部候选都为空）。
    let visible_groups = groups;
    if (!is_pro && groups.length > 0) {
      const non_empty = groups.filter((g) => !(String(g.player?.state || "") === "empty" && g.games.length === 0));
      if (non_empty.length > 0) visible_groups = non_empty;
    }

    if (enemy_id > 0) {
      if (is_pro) {
        visible_groups.sort((a, b) => (
          Number(b.has_same) - Number(a.has_same)
          || Number(b.is_priority) - Number(a.is_priority)
          || b.sort_time - a.sort_time
          || a.orig_idx - b.orig_idx
        ));
      } else {
        visible_groups.sort((a, b) => Number(b.has_same) - Number(a.has_same) || a.orig_idx - b.orig_idx);
      }
    }

    const limited = is_pro ? visible_groups : visible_groups.slice(0, 3);
    const tab_key = is_pro ? `pro:${target?.key}` : target?.key;
    const manual_tabs = is_pro ? state.proManualTabs : state.specialistManualTabs;
    const user_picked_tab = Boolean(tab_key && manual_tabs?.has?.(tab_key));

    let active_key = state.specialistPlayerTabs?.get?.(tab_key) || limited[0]?.key || "";
    if (!user_picked_tab) {
      // 未手动点选页签时：优先自动聚焦第 1 位同对位选手；绝活哥首位确认空态时优先落到已有数据的选手。
      if (enemy_id > 0 && limited[0]?.has_same && limited[0]?.player?.state !== "empty") {
        active_key = limited[0].key;
      } else if (!is_pro) {
        const cur_entry = limited.find((e) => e.key === active_key) || limited[0];
        if (cur_entry?.player?.state === "empty") {
          const non_empty = limited.find((e) => e.player?.state !== "empty" && e.player?.state !== "failed");
          if (non_empty) active_key = non_empty.key;
        }
      }
    }
    if (target && active_key && !limited.some((entry) => entry.key === active_key)) {
      active_key = limited[0]?.key || "";
    }
    if (target && active_key && state.specialistPlayerTabs?.get?.(tab_key) !== active_key) {
      state.specialistPlayerTabs?.set?.(tab_key, active_key);
    }

    const panel = limited.find((entry) => entry.key === active_key) || limited[0] || null;
    const raw_games = panel?.games || [];
    let ordered_games;
    if (is_pro) {
      ordered_games = [...raw_games].sort((a, b) => (
        Number(row_is_same(b.config)) - Number(row_is_same(a.config))
        || Number(b.config?.playedAt || 0) - Number(a.config?.playedAt || 0)
      )).slice(0, 5);
    } else if (enemy_id > 0) {
      ordered_games = raw_games
        .map((g, idx) => ({ g, idx, same: row_is_same(g.config) }))
        .sort((a, b) => (
          Number(b.same) - Number(a.same)
          || (a.same && b.same ? Number(b.g.config?.playedAt || 0) - Number(a.g.config?.playedAt || 0) : a.idx - b.idx)
        ))
        .map((x) => x.g);
    } else {
      ordered_games = raw_games;
    }

    // 未手动选定符文行且当前列表尚未选中已有行时，自动聚焦第 1 行同对位符文；同对位迟到插入绝不抢占当前已选中的符文行。
    const choice_scope = `${source}:${target?.key || ""}`;
    const user_picked_row = Boolean(state.manualRuneChoices?.has?.(choice_scope));
    const already_selected_here = Boolean(
      state.selectedRecommendation
      && ordered_games.some((g) => g.choiceKey === String(state.selectedRecommendation))
    );
    if (
      !user_picked_row
      && !already_selected_here
      && enemy_id > 0
      && ordered_games.length > 0
      && row_is_same(ordered_games[0].config)
      && (!state.runeSourceTab || state.runeSourceTab === source)
    ) {
      state.selectedRecommendation = ordered_games[0].choiceKey;
    }

    return {
      limited,
      tab_key,
      active_key,
      panel,
      games: ordered_games,
      enemy_id,
      enemy_name,
      enemies: lane.enemies,
      self_pos_known: lane.self_pos_known,
      manual_id: lane.manual_id,
      row_is_same,
    };
  }

  // 与 renderSpecialistPlayers 保持一致的默认首选符文计算（用于底部应用栏同步显示同对位首选）。
  function preferred_rune_choice({
    state, data, source, items, target, meta, live_position_value, lane_matchup_context, champion_display_name, effective_self_position,
  }) {
    if (!["pro", "specialist"].includes(source) || !Array.isArray(items) || !items.length) return null;
    const choice_scope = `${source}:${target?.key || ""}`;
    if (state.manualRuneChoices?.has?.(choice_scope)) return null;
    const prep = prepare_matchup_groups({
      state, data, items, source, meta, target, live_position_value, lane_matchup_context, champion_display_name, effective_self_position,
    });
    if (prep.enemy_id > 0 && prep.games.length && prep.row_is_same(prep.games[0].config)) {
      return prep.games[0].choiceKey;
    }
    return null;
  }

  // 在职业选手 / 绝活哥栏右侧渲染本局对位切换触发器（敌方有 ≥1 已锁定英雄且我方分路明确时展示）。
  function render_matchup_switch({ enemy_id, enemy_name, enemies, self_pos_known, icon_figure, escape_html }) {
    if (!self_pos_known || !Array.isArray(enemies) || !enemies.length) return "";
    if (enemy_id > 0) {
      const label = enemy_name || "敌方英雄";
      return `<button type="button" class="rune-matchup-switch" data-lane-matchup-switch aria-haspopup="menu" aria-label="切换本局对位英雄">${icon_figure("champion", enemy_id, label, "small")}<span>对位 ${escape_html(label)}</span></button>`;
    }
    return `<button type="button" class="rune-matchup-switch is-unset" data-lane-matchup-switch aria-haspopup="menu" aria-label="选择本局对位英雄"><span>选对位</span></button>`;
  }

  let active_matchup_menu_cleanup = null;

  // 关闭当前打开的手动对位英雄弹层。
  function close_lane_matchup_menu(doc) {
    if (typeof active_matchup_menu_cleanup === "function") {
      const cleanup = active_matchup_menu_cleanup;
      active_matchup_menu_cleanup = null;
      cleanup();
      return;
    }
    const target_doc = doc || (typeof document !== "undefined" ? document : null);
    target_doc?.querySelector?.("[data-lane-matchup-menu]")?.remove?.();
  }

  // 展开当前敌方已锁定英雄小列表（含可选「自动」恢复默认），选择后即时更新对位与双置顶并刷新数据。
  function open_lane_matchup_menu(trigger, deps) {
    const {
      state, live_position_value, lane_matchup_context, effective_self_position, champion_display_name, icon_figure, escape_html,
      render_live, ensure_lane_matchup_candidates, ensure_specialist_runes,
      pro_request_target, specialist_request_target, document: doc_override,
    } = deps;
    const doc = doc_override || trigger?.ownerDocument || (typeof document !== "undefined" ? document : null);
    if (!doc || !trigger || !state?.live) return null;
    const existing = doc.querySelector("[data-lane-matchup-menu]");
    const same_trigger = existing && existing._trigger === trigger;
    close_lane_matchup_menu(doc);
    if (same_trigger) return null;

    const lane = resolve_lane_enemy(state, state.live, live_position_value, lane_matchup_context, effective_self_position);
    if (!lane.self_pos_known || !lane.enemies.length) return null;
    const active_id = lane.manual_id > 0 ? lane.manual_id : Number(lane.enemy?.championId || 0);
    const items_html = lane.enemies.map((foe) => {
      const cid = Number(foe.championId);
      const name = foe.championName || (typeof champion_display_name === "function" ? champion_display_name(cid) : "") || `英雄 ${cid}`;
      const selected = cid === active_id;
      return `<button type="button" role="menuitemradio" aria-checked="${selected}" class="lane-matchup-menu-item${selected ? " is-active" : ""}" data-lane-matchup-pick="${cid}">${icon_figure("champion", cid, name, "small")}<span>${escape_html(name)}</span></button>`;
    }).join("")
      + `<button type="button" role="menuitemradio" aria-checked="${lane.manual_id === 0}" class="lane-matchup-menu-item is-auto${lane.manual_id === 0 ? " is-active" : ""}" data-lane-matchup-pick="0"><span>自动</span></button>`;

    const menu = doc.createElement("div");
    menu.className = "lane-matchup-menu";
    menu.setAttribute("role", "menu");
    menu.setAttribute("aria-label", "选择本局对位英雄");
    menu.setAttribute("data-lane-matchup-menu", "");
    menu._trigger = trigger;
    menu.innerHTML = items_html;
    doc.body.append(menu);

    const rect = trigger.getBoundingClientRect?.();
    if (rect && (rect.width || rect.height || rect.top || rect.left)) {
      const vw = doc.defaultView?.innerWidth || 1280;
      const top = Math.round(rect.bottom + 6);
      const left = Math.max(8, Math.min(Math.round(rect.left), vw - 188));
      menu.style.top = `${top}px`;
      menu.style.left = `${left}px`;
    }

    const on_pointer_down = (event) => {
      if (menu.contains(event.target) || trigger.contains(event.target)) return;
      close_lane_matchup_menu(doc);
    };
    const on_key_down = (event) => {
      if (event.key === "Escape") close_lane_matchup_menu(doc);
    };
    const cleanup = () => {
      doc.removeEventListener("pointerdown", on_pointer_down, true);
      doc.removeEventListener("keydown", on_key_down, true);
      menu.remove();
    };
    active_matchup_menu_cleanup = cleanup;
    doc.addEventListener("pointerdown", on_pointer_down, true);
    doc.addEventListener("keydown", on_key_down, true);

    for (const btn of menu.querySelectorAll("[data-lane-matchup-pick]")) {
      btn.addEventListener("click", () => {
        const pick_id = Number(btn.dataset.laneMatchupPick || 0);
        const game_key = String(state.live?.gameId || "");
        const store = (state.manualLaneOpponent ||= new Map());
        if (pick_id > 0) store.set(game_key, pick_id);
        else store.delete(game_key);
        close_lane_matchup_menu(doc);
        // 若用户未手动固定选手页签，清除记忆以便新对位立即置顶聚焦。
        const pro_target = typeof pro_request_target === "function" ? pro_request_target(state.live) : null;
        if (pro_target && !state.proManualTabs?.has?.(`pro:${pro_target.key}`)) {
          state.specialistPlayerTabs?.delete?.(`pro:${pro_target.key}`);
        }
        const spec_target = typeof specialist_request_target === "function" ? specialist_request_target(state.live) : null;
        if (spec_target && !state.specialistManualTabs?.has?.(spec_target.key)) {
          state.specialistPlayerTabs?.delete?.(spec_target.key);
        }
        render_live?.("selection");
        void ensure_lane_matchup_candidates?.(state.live);
        void ensure_specialist_runes?.(state.live);
        globalThis.deepLegendsLiveTactics?.sync?.(state.live);
      });
    }
    return menu;
  }

  // 按与 gameplay.js specialistRuneTargetFlightActive 一致的规则计算目标对应的 auto/客户端分路 key。
  function section_auto_flight_key(target) {
    if (!target || target.positionOverride || target.championId == null) return "";
    const client_pos = target.clientPosition;
    if (!client_pos || /^(other|none)$/i.test(client_pos)) {
      return target.tier === undefined ? "" : `${target.championId}:auto:${target.tier}`;
    }
    return `${target.championId}:${client_pos}`;
  }

  // 查找 sectionState 渲染时目标当前真正在途的 flight key（优先 target.key，其次对应的 auto/客户端分路 key）。
  function resolve_section_active_flight_key(state, target) {
    if (!target) return "";
    if (state?.specialistRuneFlights?.has?.(target.key)) return target.key;
    if (target.positionOverride || target.championId == null) return "";
    const auto_key = section_auto_flight_key(target);
    if (auto_key && auto_key !== target.key && state?.specialistRuneFlights?.has?.(auto_key)) return auto_key;
    if ((!target.clientPosition || /^(other|none)$/i.test(target.clientPosition)) && target.tier === undefined) {
      const auto_prefix = `${target.championId}:auto:`;
      for (const flight_key of state?.specialistRuneFlights?.keys?.() || []) {
        if (flight_key !== target.key && String(flight_key).startsWith(auto_prefix)) return flight_key;
      }
    }
    return "";
  }

  // 计算绝活哥页签在渲染时的名册、等待、加载与失败状态，减少首屏 gameplay.js 体积。
  function sectionState(state, target, hasTopPlayers, flightActive, failureInfo) {
    const activeFlight = Boolean(hasTopPlayers && flightActive);
    // 统一按真实在途 key（target.key 或对应的 auto key）读取 flightMeta 与 flightPlayer，防止错把他人加载态显示到当前选手上。
    const active_flight_key = activeFlight && target
      ? (resolve_section_active_flight_key(state, target) || target.key)
      : (target?.key || "");
    const players = target
      ? (state.specialistPlayers?.get(target.key)
        || (activeFlight && active_flight_key && active_flight_key !== target.key ? state.specialistPlayers?.get(active_flight_key) : null)
        || [])
      : [];
    const pendingInfo = target
      ? (state.specialistPending?.get(target.key)
        || (activeFlight && active_flight_key && active_flight_key !== target.key ? state.specialistPending?.get(active_flight_key) : null)
        || null)
      : null;
    const sameMatchupPending = Boolean(hasTopPlayers && pendingInfo?.sameMatchupPending);
    const backgroundPending = Boolean(hasTopPlayers && pendingInfo?.backgroundPending);
    const flight_meta = activeFlight && target
      ? (state.specialistFlightMeta?.get?.(active_flight_key) ?? state.specialistFlightMeta?.get?.(target.key) ?? null)
      : null;
    const silent_flight = Boolean(flight_meta?.silentBackground);
    // 按选手索引统计目标下已有非预览符文行数，供 waiting 态精确区分“已有行无骨架”与“0 行显示加载”。
    const cached_runes = target ? state.specialistRunes?.get?.(target.key) : null;
    const row_counts = new Map();
    if (Array.isArray(cached_runes)) {
      for (const row of cached_runes) {
        if (!row || String(row.key || "").startsWith("specialist-preview-")) continue;
        const p_idx = row.playerIndex != null && Number.isInteger(Number(row.playerIndex)) ? Number(row.playerIndex) : -1;
        if (p_idx >= 0) row_counts.set(p_idx, (row_counts.get(p_idx) || 0) + 1);
      }
    }
    const has_explicit_info_pending = typeof pendingInfo?.pending === "boolean";
    const wait_is_pending = Boolean(
      Number(pendingInfo?.waitSeconds) > 0
      && !(has_explicit_info_pending && pendingInfo.pending === false)
      && !pendingInfo?.hasRows
    );
    const pending = Boolean(hasTopPlayers && (pendingInfo?.pending === true || wait_is_pending));
    const background_only = Boolean((sameMatchupPending || backgroundPending || silent_flight) && !pending);
    const loading = Boolean((activeFlight && !background_only) || pending);
    const failed = Boolean(target && !loading && failureInfo && !state.specialistRunes.has(target.key) && !players.length);
    const flightPlayer = activeFlight && target
      ? (state.specialistRuneFlightPlayers?.has?.(active_flight_key)
        ? state.specialistRuneFlightPlayers.get(active_flight_key)
        : state.specialistRuneFlightPlayers?.get?.(target.key))
      : undefined;
    return {
      players: hasTopPlayers ? players : [],
      pendingInfo,
      pending: pendingInfo ? pending : (silent_flight ? false : undefined),
      sameMatchupPending,
      backgroundPending,
      rowCounts: row_counts,
      loading,
      failed,
      flightActive: activeFlight,
      flightPlayer,
    };
  }

  function isOffRoleRow(config, target, normPos) {
    if (!config) return false;
    if (config.offRole) return true;
    const rp = config.position && typeof normPos === "function" ? normPos(config.position) : "";
    const mp = typeof normPos === "function" ? normPos(target?.position) : "";
    return Boolean(rp && mp && rp !== mp && ["top", "jungle", "mid", "adc", "support"].includes(rp));
  }

  // 按已选定的单一主缓存键判断是否处于未锁定单条暂停态，确保玩家/元数据/页签来自同一键。
  function needs_dwell_refill_for_key(state, cache_key) {
    if (!state || !cache_key) return false;
    const players = state.specialistPlayers?.get?.(cache_key);
    const meta = state.specialistRequestMeta?.get?.(cache_key);
    if (Array.isArray(players) && players.length) {
      const tab_key = state.specialistPlayerTabs?.get?.(cache_key) || "";
      const active = (tab_key && players.find((p) => (p?.playerName && p?.tagLine ? `${p.playerName}#${p.tagLine}` : String(p?.playerName || "")) === tab_key)) || players[0];
      if (active?.unlockedSinglePaused === true) return true;
      if (active?.unlockedSinglePaused === false) return false;
    }
    return Boolean(meta?.unlockedSinglePaused === true);
  }

  // 判断已缓存目标是否仍处于未锁定单条暂停态（按 spec_cache_keys 选定唯一主缓存键配套读取，绝不跨键或跨分路混用）。
  function needs_dwell_refill(state, target) {
    if (!state || !target?.key) return false;
    const cache_key = select_spec_cache_key(state, spec_cache_keys(target.key));
    return needs_dwell_refill_for_key(state, cache_key);
  }

  // 计算绝活哥缓存就绪态、单条暂停待补齐态与名单缓存态（同一次调用共用同一主缓存键，保证 readiness 与 paused 一致）。
  function schedule_readiness(state, target, cur_enemy = 0) {
    if (!state || !target?.key) return { ready: false, paused: false, has_players: false };
    const cache_key = select_spec_cache_key(state, spec_cache_keys(target.key));
    const players = (cache_key ? state.specialistPlayers?.get?.(cache_key) : null) || null;
    const meta = (cache_key ? state.specialistRequestMeta?.get?.(cache_key) : null) || null;
    const pend = (cache_key ? state.specialistPending?.get?.(cache_key) : null) || null;
    const is_pending = Boolean(pend && (pend.pending || pend.sameMatchupPending));
    const is_done = (p) => p?.state === "ready" || p?.state === "empty";
    const has_runes = Boolean(cache_key && state.specialistRunes?.has?.(cache_key));
    const ready = Boolean(!is_pending && (!meta || Number(meta.enemy || 0) === Number(cur_enemy || 0)) && (
      (has_runes && (!players?.length || players.some(is_done)))
      || (Array.isArray(players) && players.length > 0 && players.every(is_done))
    ));
    return {
      ready,
      paused: Boolean(ready && needs_dwell_refill_for_key(state, cache_key)),
      has_players: Boolean(players?.length),
    };
  }

  window.deepLegendsSpecialistRunes = Object.freeze({
    SPECIALIST_DWELL_REFILL_MS,
    norm_spec_key,
    clear_dwell_refill_timer,
    needs_dwell_refill,
    schedule_readiness,
    isOffRoleRow,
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
    resolve_player_loading_state,
    emptyPanel,
    trailingSkeleton,
    patch_specialist_games_panel,
    reuse_skeleton_rows,
    sectionState,
    resolve_lane_enemy,
    prepare_matchup_groups,
    preferred_rune_choice,
    render_matchup_switch,
    open_lane_matchup_menu,
    close_lane_matchup_menu,
  });
  window.deepLegendsSections.register("live-specialist-runes", () => {});
})();
