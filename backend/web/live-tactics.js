/* R339 P4：召唤师峡谷独立「战术」页签与五维反制选人按需模块。
 * 仅在非海克斯的召唤师峡谷五路对抗模式中由 section-loader 按需加载（0 字节进首屏），
 * 负责：
 *  1. 五维反制选人请求（/api/gameplay/draft-coach，签名不含未锁定预选英雄，防乱点）与顶栏胶囊；
 *  2. 独立「战术」页签六大标准 .recommendation-section 模块 + 联动协同与防抓重点卡 + 版本改动折叠：
 *     双方阵容分析、反制选人推荐、对位核心态势（三栏横排仪表带）、对位专属符文与加点（含 1~15 级加点）、
 *     对位出装与针对散件（单行竖线分隔）、敌方技能冷却窗口（含敌方常用主副升与大招 3 级校准）、
 *     联动协同与防抓重点（我方核心搭档 + 敌方威胁防抓）。 */
(function (root, factory) {
  "use strict";
  const module_api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = module_api;
  } else {
    root.deepLegendsLiveTactics = module_api;
    const boot_live_tactics = () => {
      const live_data = root.deepLegendsGameAutoConfig?.state?.live;
      if (live_data?.available) {
        module_api.sync(live_data);
        root.deepLegendsGameAutoConfig?.renderLive?.("tactics");
      }
    };
    root.deepLegendsSections?.register?.("live-tactics", boot_live_tactics);
    // section-loader.load() 加载完成后不自动执行 register 回调，通过微任务触发首次同步与重绘。
    if (root.deepLegendsGameAutoConfig?.state?.live?.available) {
      queueMicrotask(boot_live_tactics);
    }
  }
})(typeof window === "undefined" ? globalThis : window, function create_live_tactics_factory(default_root) {
  "use strict";

  const VALID_POSITIONS = new Set(["top", "jungle", "mid", "adc", "support"]);
  const ACTIVE_PHASES = new Set(["ChampSelect", "GameStart", "InProgress", "Reconnect"]);
  const RIFT_STANDARD_QUEUES = new Set([400, 420, 430, 440, 480, 490]);
  const EXPLICIT_FLASH_PAIRS = new Set([14, 12, 7, 21, 1, 3, 6, 11, 32]);
  const FAILURE_BACKOFF_MS = 30_000;
  const POSITION_NAMES = Object.freeze({
    top: "上路",
    jungle: "打野",
    mid: "中路",
    adc: "下路",
    support: "辅助",
  });
  const SKILL_TONE_CLASSES = Object.freeze({
    Q: "is-skill-q",
    W: "is-skill-w",
    E: "is-skill-e",
    R: "is-skill-r",
  });
  const NUMBER_FORMAT = new Intl.NumberFormat("zh-CN");

  function create_instance(deps_override = null) {
    function get_host() {
      if (deps_override) return deps_override;
      return default_root.deepLegendsGameAutoConfig || {};
    }

    function escape_html(value) {
      const host_escape = get_host().escapeHTML || default_root.deepLegendsRuntime?.escapeHTML;
      if (typeof host_escape === "function") return host_escape(value);
      return String(value ?? "").replace(/[&<>"']/g, (ch) => (
        { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch]
      ));
    }

    function norm_pos(value) {
      const host_norm = get_host().livePositionValue;
      if (typeof host_norm === "function") return host_norm(value);
      const raw = String(value || "").trim().toLowerCase();
      return ({ middle: "mid", bottom: "adc", utility: "support" })[raw] || raw;
    }

    // 与 gameplay.js 中 capabilities.hasTactics 保持完全一致的召唤师峡谷五路对抗判定。
    function is_rift_mode(data) {
      if (!data || !ACTIVE_PHASES.has(String(data.phase || ""))) return false;
      const host = get_host();
      if (typeof host.liveAugmentRecommendationSource === "function" && host.liveAugmentRecommendationSource(data)) {
        return false;
      }
      const map_id = Number(data.mapId || 0);
      if (map_id === 12 || map_id === 30) return false;
      const mode = String(data.gameMode || "").trim().toUpperCase();
      if (["ARAM", "KIWI", "CHERRY", "ARENA"].includes(mode)) return false;
      const queue_id = Number(data.queueId || 0);
      if (RIFT_STANDARD_QUEUES.has(queue_id)) return true;
      if ((queue_id === 3140 || mode === "PRACTICETOOL") && (map_id === 11 || map_id === 0)) return true;
      if ((queue_id === 0 || queue_id === 3130) && (map_id === 11 || (map_id === 0 && mode === "CLASSIC")) && (!mode || mode === "CLASSIC")) {
        return true;
      }
      return false;
    }

    function find_self(data) {
      return (data?.players || []).find((p) => p?.isCurrent) || null;
    }

    function is_own_locked(data, self) {
      if (!self) return false;
      if (String(data?.phase || "") !== "ChampSelect") return Number(self.championId) > 0;
      return self.championLocked === true;
    }

    function own_champion_id(data, self) {
      if (!self) return Number(data?.currentChampionId || data?.resolvedChampionId || 0);
      if (Number(self.championId) > 0) return Number(self.championId);
      if (self.championPickPending) return 0;
      return Number(self.championPickIntent || data?.currentChampionId || data?.resolvedChampionId || 0);
    }

    // 计算稳定分路：供 draft-coach 签名使用，未锁定时不依赖预选英雄的 primaryPosition 抖动。
    function stable_draft_position(data, self) {
      const direct = norm_pos(self?.position);
      if (VALID_POSITIONS.has(direct)) return direct;
      const host = get_host();
      const state = host.state || {};
      const locked = is_own_locked(data, self);
      const own_id = locked ? Number(self?.championId || 0) : 0;
      if (own_id > 0) {
        const mode = String(data?.gameMode || "").trim().toUpperCase();
        const map_id = Number(data?.mapId || 0);
        const override = norm_pos(state.livePositionOverride?.get?.(`${own_id}:${mode}:${map_id}`));
        if (VALID_POSITIONS.has(override)) return override;
      }
      if (locked && typeof host.effectiveSelfPosition === "function") {
        const eff = norm_pos(host.effectiveSelfPosition(data, self));
        if (VALID_POSITIONS.has(eff)) return eff;
      }
      if (String(data?.phase || "") !== "ChampSelect" && (Number(self?.spell1Id) === 11 || Number(self?.spell2Id) === 11)) {
        return "jungle";
      }
      if (locked) {
        const primary = norm_pos(self?.primaryPosition);
        if (VALID_POSITIONS.has(primary)) return primary;
      }
      return "";
    }

    function effective_position(data, self) {
      const host = get_host();
      if (typeof host.effectiveSelfPosition === "function") {
        const eff = norm_pos(host.effectiveSelfPosition(data, self));
        if (VALID_POSITIONS.has(eff)) return eff;
      }
      const direct = norm_pos(self?.position);
      if (VALID_POSITIONS.has(direct)) return direct;
      const own_id = own_champion_id(data, self);
      const mode = String(data?.gameMode || "").trim().toUpperCase();
      const map_id = Number(data?.mapId || 0);
      const override = own_id > 0 ? norm_pos(host.state?.livePositionOverride?.get?.(`${own_id}:${mode}:${map_id}`)) : "";
      if (VALID_POSITIONS.has(override)) return override;
      if (String(data?.phase || "") !== "ChampSelect" && (Number(self?.spell1Id) === 11 || Number(self?.spell2Id) === 11)) {
        return "jungle";
      }
      if (own_id > 0) {
        const rec_pos = norm_pos(host.liveRecommendationsFor?.(data)?.resolvedPosition);
        if (VALID_POSITIONS.has(rec_pos)) return rec_pos;
        const primary = norm_pos(self?.primaryPosition);
        if (VALID_POSITIONS.has(primary)) return primary;
      }
      return "";
    }

    function collect_locked_sides(data, self) {
      const players = Array.isArray(data?.players) ? data.players : [];
      const self_team = Number(self?.teamId || 0) || 100;
      const in_select = String(data?.phase || "") === "ChampSelect";
      const ally_locked = [];
      const enemy_locked = [];
      for (const p of players) {
        const cid = Number(p?.championId || 0);
        if (cid <= 0) continue;
        if (in_select && p.championLocked !== true) continue;
        const team = Number(p?.teamId || 0);
        if (p.isCurrent || p.isAlly || (team > 0 && team === self_team)) {
          if (!ally_locked.includes(cid)) ally_locked.push(cid);
        } else if (team > 0 && team !== self_team) {
          if (!enemy_locked.includes(cid)) enemy_locked.push(cid);
        }
      }
      ally_locked.sort((a, b) => a - b);
      enemy_locked.sort((a, b) => a - b);
      return { ally_locked, enemy_locked };
    }

    function collect_banned_ids(data) {
      const bans = new Set();
      for (const id of [...(data?.myTeamBans || []), ...(data?.theirTeamBans || [])]) {
        const num = Number(id || 0);
        if (num > 0) bans.add(num);
      }
      return [...bans].sort((a, b) => a - b);
    }

    function resolve_enemy_player(data, self, pos) {
      const host = get_host();
      const state = host.state || {};
      const in_select = String(data?.phase || "") === "ChampSelect";
      if (in_select && typeof host.laneMatchupContext === "function") {
        const ctx = host.laneMatchupContext(data);
        if (ctx?.enemy && Number(ctx.enemy.championId) > 0) return ctx.enemy;
      }
      const spec_mod = default_root.deepLegendsSpecialistRunes;
      if (spec_mod?.resolve_lane_enemy) {
        const lane = spec_mod.resolve_lane_enemy(state, data, norm_pos, host.laneMatchupContext, host.effectiveSelfPosition);
        if (lane?.enemy && Number(lane.enemy.championId) > 0) return lane.enemy;
      }
      const self_team = Number(self?.teamId || 0);
      const enemies = (data?.players || []).filter((p) => (
        !p?.isAlly && !p?.isCurrent
        && self_team > 0 && Number(p?.teamId || 0) > 0 && Number(p.teamId) !== self_team
        && Number(p?.championId || 0) > 0
        && (!in_select || p.championLocked === true)
      ));
      if (!enemies.length || !VALID_POSITIONS.has(pos)) return null;
      const manual_id = Number(state.manualLaneOpponent?.get?.(String(data?.gameId || "")) || 0);
      const manual = manual_id > 0 ? enemies.find((p) => Number(p.championId) === manual_id) : null;
      const known = enemies.find((p) => norm_pos(p.position) === pos);
      const inferred = enemies.find((p) => !norm_pos(p.position) && norm_pos(p.inferredPosition) === pos);
      const primary = enemies.find((p) => !norm_pos(p.position) && !norm_pos(p.inferredPosition) && norm_pos(p.primaryPosition) === pos);
      return manual || known || inferred || primary || null;
    }

    function current_tier() {
      const host = get_host();
      return String(host.liveRecommendationTier?.() || "emerald_plus");
    }

    // 构造反制选人请求上下文：签名严格排除我方未锁定的预选英雄 ID；无有效五分路时不发请求，避免 400。
    function build_draft_coach_params(data) {
      if (!is_rift_mode(data)) return null;
      const self = find_self(data);
      const pos = stable_draft_position(data, self);
      if (!VALID_POSITIONS.has(pos)) return null;
      const { ally_locked, enemy_locked } = collect_locked_sides(data, self);
      const banned_ids = collect_banned_ids(data);
      const enemy_player = resolve_enemy_player(data, self, pos);
      const enemy_id = Number(enemy_player?.championId || 0);
      const tier = current_tier();
      if (!ally_locked.length && !enemy_locked.length) return null;
      const signature = `${pos}|${enemy_id}|${ally_locked.join(",")}|${enemy_locked.join(",")}|${banned_ids.join(",")}|${tier}`;
      return {
        signature,
        position: pos,
        enemy_id,
        ally_locked,
        enemy_locked,
        banned_ids,
        tier,
        self,
        enemy_player,
      };
    }

    function draft_coach_signature(data) {
      return build_draft_coach_params(data)?.signature || "";
    }

    // 构造 1v1 对位战术请求上下文：非法分路优先回退英雄主分路，仍无效则置空省略。
    function build_tactics_params(data) {
      if (!is_rift_mode(data)) return null;
      const self = find_self(data);
      const own_id = own_champion_id(data, self);
      let pos = effective_position(data, self);
      if (!VALID_POSITIONS.has(pos)) {
        const primary = norm_pos(self?.primaryPosition);
        pos = VALID_POSITIONS.has(primary) ? primary : "";
      }
      const enemy_player = resolve_enemy_player(data, self, pos);
      const enemy_id = Number(enemy_player?.championId || 0);
      if (own_id <= 0 || enemy_id <= 0) return null;
      const { ally_locked, enemy_locked } = collect_locked_sides(data, self);
      const ally_ids = ally_locked.includes(own_id) ? ally_locked : [...ally_locked, own_id].sort((a, b) => a - b);
      const enemy_ids = enemy_locked.includes(enemy_id) ? enemy_locked : [...enemy_locked, enemy_id].sort((a, b) => a - b);
      const tier = current_tier();
      const signature = `${own_id}|${enemy_id}|${pos}|${ally_ids.join(",")}|${enemy_ids.join(",")}|${tier}`;
      return {
        signature,
        champion_id: own_id,
        enemy_id,
        position: pos,
        ally_ids,
        enemy_ids,
        tier,
        self,
        enemy_player,
      };
    }

    // R343 P5：按对局 ID 与我方英雄同步战术作用域；仅进入新对局或换自己英雄时清空旧战术缓存。
    function reconcile_scope(data, target_state) {
      const state = target_state || get_host().state;
      if (!state) return;
      const game_id = Number(data?.gameId || 0);
      const self = find_self(data);
      const own_id = own_champion_id(data, self);
      const prev = state.tacticsLastScope;
      if (prev) {
        if (game_id > 0 && prev.game_id > 0 && game_id !== prev.game_id) {
          reset(state);
        } else if (own_id > 0 && prev.champion_id > 0 && own_id !== prev.champion_id) {
          on_champion_change(state);
        }
      }
      state.tacticsLastScope = {
        game_id: game_id || state.tacticsLastScope?.game_id || 0,
        champion_id: own_id || state.tacticsLastScope?.champion_id || 0,
      };
    }

    function on_champion_change(state_arg) {
      const target_state = state_arg || get_host().state;
      if (!target_state) return;
      for (const key of ["tacticsCache", "tacticsFlights", "tacticsFailures"]) {
        target_state[key]?.clear?.();
      }
      delete target_state.tacticsLastTactics;
    }

    async function ensure_draft_coach(data, silent_start = false) {
      const host = get_host();
      const state = host.state;
      if (!state || state.destroyed || typeof host.api !== "function") return null;
      reconcile_scope(data, state);
      const params = build_draft_coach_params(data);
      if (!params) return null;
      const cache = (state.draftCoachCache ||= new Map());
      if (cache.has(params.signature)) return cache.get(params.signature);
      const flights = (state.draftCoachFlights ||= new Map());
      if (flights.has(params.signature)) return null;
      const failures = (state.draftCoachFailures ||= new Map());
      const failed_at = Number(failures.get(params.signature) || 0);
      if (failed_at > 0 && Date.now() - failed_at < FAILURE_BACKOFF_MS) return null;

      const gen = Number(state.liveGameGeneration || 0);
      const query = new URLSearchParams({
        position: params.position,
        enemyChampionId: String(params.enemy_id),
        allyChampionIds: params.ally_locked.join(","),
        enemyChampionIds: params.enemy_locked.join(","),
        bannedChampionIds: params.banned_ids.join(","),
        tier: params.tier,
      });
      flights.set(params.signature, Date.now());
      if (!silent_start && state.recommendationTab === "tactics") host.renderLive?.("tactics");
      try {
        const res = await host.api(
          `/api/gameplay/draft-coach?${query}`,
          { priority: "low" },
          `live-draft-coach:${params.signature}`,
          15000,
        );
        if (state.destroyed || gen !== Number(state.liveGameGeneration || 0)) return null;
        if (res && typeof res === "object") {
          cache.set(params.signature, res);
          failures.delete(params.signature);
          state.tacticsLastCoach = { signature: params.signature, data: res, game_id: Number(data?.gameId || 0), locked: is_own_locked(data, params.self) };
          host.renderLive?.("tactics");
          return res;
        }
      } catch (error) {
        if (!state.destroyed && gen === Number(state.liveGameGeneration || 0)) {
          const is_cancelled = error?.name === "RequestCancelled" || error?.name === "AbortError";
          if (!is_cancelled) failures.set(params.signature, Date.now());
          if (state.recommendationTab === "tactics") host.renderLive?.("tactics");
        }
      } finally {
        flights.delete(params.signature);
      }
      return null;
    }

    async function ensure_tactics(data, silent_start = false) {
      const host = get_host();
      const state = host.state;
      if (!state || state.destroyed || typeof host.api !== "function") return null;
      reconcile_scope(data, state);
      const params = build_tactics_params(data);
      if (!params) return null;
      const cache = (state.tacticsCache ||= new Map());
      if (cache.has(params.signature)) return cache.get(params.signature);
      const flights = (state.tacticsFlights ||= new Map());
      if (flights.has(params.signature)) return null;
      const failures = (state.tacticsFailures ||= new Map());
      const failed_at = Number(failures.get(params.signature) || 0);
      if (failed_at > 0 && Date.now() - failed_at < FAILURE_BACKOFF_MS) return null;

      const gen = Number(state.liveGameGeneration || 0);
      const query_fields = {
        championId: String(params.champion_id),
        enemyChampionId: String(params.enemy_id),
        allyChampionIds: params.ally_ids.join(","),
        enemyChampionIds: params.enemy_ids.join(","),
        tier: params.tier,
      };
      if (VALID_POSITIONS.has(params.position)) query_fields.position = params.position;
      const query = new URLSearchParams(query_fields);
      flights.set(params.signature, Date.now());
      if (!silent_start && state.recommendationTab === "tactics") host.renderLive?.("tactics");
      try {
        const res = await host.api(
          `/api/gameplay/tactics?${query}`,
          {},
          `live-tactics:${params.signature}`,
          18000,
        );
        if (state.destroyed || gen !== Number(state.liveGameGeneration || 0)) return null;
        if (res && typeof res === "object") {
          cache.set(params.signature, res);
          failures.delete(params.signature);
          state.tacticsLastTactics = {
            signature: params.signature,
            data: res,
            game_id: Number(data?.gameId || 0),
            champion_id: params.champion_id,
            enemy_id: params.enemy_id,
            position: params.position,
          };
          host.ensurePerks?.();
          host.ensureItems?.();
          host.ensureSummonerSpells?.();
          host.renderLive?.("tactics");
          return res;
        }
      } catch (error) {
        if (!state.destroyed && gen === Number(state.liveGameGeneration || 0)) {
          const is_cancelled = error?.name === "RequestCancelled" || error?.name === "AbortError";
          if (!is_cancelled) failures.set(params.signature, Date.now());
          if (state.recommendationTab === "tactics") host.renderLive?.("tactics");
        }
      } finally {
        flights.delete(params.signature);
      }
      return null;
    }

    function sync(data) {
      if (!is_rift_mode(data)) return;
      const state = get_host().state;
      reconcile_scope(data, state);
      const self = find_self(data);
      const locked = is_own_locked(data, self);
      const { enemy_locked } = collect_locked_sides(data, self);
      // 未锁人且敌方已锁定英雄，或用户正在查看独立「战术」页签时拉取反制/阵容数据。
      if ((!locked && enemy_locked.length > 0) || state?.recommendationTab === "tactics") {
        void ensure_draft_coach(data);
      }
      if (state?.recommendationTab === "tactics") {
        void ensure_tactics(data);
      }
    }

    function on_tab_activate(data) {
      if (!is_rift_mode(data)) return;
      void ensure_draft_coach(data);
      void ensure_tactics(data);
    }

    function reset(state_arg) {
      const target_state = state_arg || get_host().state;
      if (!target_state) return;
      for (const key of [
        "draftCoachCache",
        "draftCoachFlights",
        "draftCoachFailures",
        "tacticsCache",
        "tacticsFlights",
        "tacticsFailures",
      ]) {
        target_state[key]?.clear?.();
      }
      delete target_state.tacticsLastScope;
      delete target_state.tacticsLastCoach;
      delete target_state.tacticsLastTactics;
    }

    function format_pct(value) {
      const num = Number(value);
      if (!Number.isFinite(num)) return "—";
      return `${num.toFixed(1).replace(/\.0$/, "")}%`;
    }

    function format_delta(value) {
      const num = Number(value);
      if (!Number.isFinite(num)) return "";
      const sign = num > 0 ? "+" : "";
      return `${sign}${num.toFixed(1)}%`;
    }

    function format_games(value) {
      const num = Math.round(Number(value) || 0);
      return num > 0 ? `${NUMBER_FORMAT.format(num)} 场` : "";
    }

    function is_clean_chinese_copy(text) {
      const trimmed = String(text || "").trim();
      if (!trimmed) return false;
      // 严守 R128 红线：过滤纯英文长句及任何方法论或免责提示文案。
      if (/\u7edf\u8ba1\u53e3\u5f84|\u8d1d\u53f6\u65af\u6536\u7f29|\u4ec5\u63cf\u8ff0|\u6837\u672c\u4f30\u7b97|\u514d\u8d23\u58f0\u660e|\u4e0d\u6784\u6210\u56e0\u679c/.test(trimmed)) return false;
      if (!/[\u4e00-\u9fff]/.test(trimmed) && /[A-Za-z]{4,}\s+[A-Za-z]{3,}/.test(trimmed)) return false;
      return true;
    }

    function champion_name(id, fallback = "") {
      if (fallback) return String(fallback);
      const host = get_host();
      if (typeof host.championDisplayName === "function") return host.championDisplayName(id) || `英雄 ${id}`;
      return `英雄 ${id}`;
    }

    function champion_icon(id, name, size = "small") {
      const host = get_host();
      if (typeof host.iconFigure === "function") return host.iconFigure("champion", id, name, size, false);
      return `<span class="game-icon is-${escape_html(size)}"><img data-champion="${Number(id) || 0}" alt="${escape_html(name)}"></span>`;
    }

    function item_icon(id) {
      const host = get_host();
      if (typeof host.renderItemIcon === "function") return host.renderItemIcon(id);
      return `<span class="item-option-button" data-item-id="${Number(id) || 0}">${Number(id) || 0}</span>`;
    }

    // R343 P7：与后端 T02 和 gameplay.js 共用完全一致的闪现位置排序规则（支持固定模式与按搭配模式）。
    function reorder_flash_spells(spells) {
      const host = get_host();
      const settings = host.state?.summonerKeys;
      if (typeof host.reorderFlashSpellsForSettings === "function") {
        return host.reorderFlashSpellsForSettings(spells, settings);
      }
      const pair = Array.isArray(spells) ? spells.map(Number) : [];
      if (pair.length !== 2 || pair.some((id) => !Number.isInteger(id) || id <= 0 || id > 100000) || pair[0] === pair[1]) return pair;
      if (pair[0] !== 4 && pair[1] !== 4) return pair;
      if (!settings || typeof settings !== "object") return pair;
      const mode = String(settings.mode || "fixed").trim().toLowerCase();
      let slot = null;
      if (mode === "pair") {
        const other_id = pair[0] === 4 ? pair[1] : pair[0];
        const norm_id = other_id === 39 ? 32 : other_id;
        const map = settings.pairSlots && typeof settings.pairSlots === "object" ? settings.pairSlots : null;
        if (map) {
          const key = EXPLICIT_FLASH_PAIRS.has(norm_id) ? String(norm_id) : "other";
          const raw = Object.prototype.hasOwnProperty.call(map, key) ? map[key] : null;
          if (raw === 0 || raw === 1) slot = raw;
        }
      } else if (settings.flashSlot === 0 || settings.flashSlot === 1) {
        slot = settings.flashSlot;
      }
      if ((slot === 0 && pair[1] === 4) || (slot === 1 && pair[0] === 4)) return [pair[1], pair[0]];
      return pair;
    }

    // R343 P8 兼容：极小样本或显式 hideRates 时隐藏胜率与选用率，避免出现「胜率 0%」或个位数场次胜率。
    function should_hide_rates(entry, win_rate, pick_rate, games) {
      if (entry?.hideRates === true) return true;
      const w = Number(win_rate);
      const p = Number(pick_rate);
      const g = Number(games);
      if ((!Number.isFinite(w) || w <= 0) && (!Number.isFinite(p) || p <= 0)) return true;
      if (Number.isFinite(g) && g > 0 && g < 10) return true;
      return false;
    }

    function spell_icons(spell1_id, spell2_id) {
      const raw = [Number(spell1_id), Number(spell2_id)].filter((id) => id > 0);
      const ordered = raw.length === 2 ? reorder_flash_spells(raw) : raw;
      const host = get_host();
      if (typeof host.renderRuneSpellIcons === "function") {
        return host.renderRuneSpellIcons({ spell1Id: ordered[0], spell2Id: ordered[1], fromTactics: true });
      }
      return ordered.map((id) => `<span class="item-option-button" data-spell-id="${id}">${id}</span>`).join("");
    }

    function normalize_rec_tags(rec) {
      if (Array.isArray(rec?.tags) && rec.tags.length) {
        return rec.tags.map((t) => String(t || "").trim()).filter(is_clean_chinese_copy);
      }
      const list = [];
      const delta = Number(rec?.counterDelta);
      if (Number.isFinite(delta) && delta !== 0) list.push(`克制 ${format_delta(delta)}`);
      const pro_games = Number(rec?.pro?.games ?? rec?.proGames ?? 0);
      const pro_wins = Number(rec?.pro?.wins ?? rec?.proWins ?? 0);
      if (pro_games > 0) list.push(`职业 ${pro_wins}胜${Math.max(0, pro_games - pro_wins)}负`);
      const syn_name = rec?.synergy?.allyChampionName || rec?.synergyPartnerName || "";
      if (syn_name) list.push(`搭 ${syn_name}`);
      if (Number(rec?.masteryLevel || 0) >= 5) list.push("熟练");
      return list;
    }

    // 按语义为阵容特征标签分配专属色系类（类名均显式字面量，便于样式表引用审计）。
    function classify_comp_tag(text) {
      const raw = String(text || "").trim();
      if (/均衡/.test(raw)) return "is-tag-balanced";
      if (/真伤|真实伤害/.test(raw)) return "is-tag-true";
      if (/物伤|物理/.test(raw)) return "is-tag-ad";
      if (/法伤|法术/.test(raw)) return "is-tag-ap";
      if (/突进|爆发|刺客/.test(raw)) return "is-tag-dive";
      if (/回复|吸血|治疗|续航/.test(raw)) return "is-tag-heal";
      if (/硬控|开团|控制|反手/.test(raw)) return "is-tag-cc";
      if (!/缺/.test(raw) && /前排|重装|坦克/.test(raw)) return "is-tag-tank";
      if (/脆皮|消耗|拉扯|长手|缺/.test(raw)) return "is-tag-poke";
      return "";
    }

    // 顶栏右上角反制推荐胶囊（我方未锁人、敌方已锁 >= 1 人且 draft-coach 已返回推荐）。
    function render_topbar_pills(data) {
      if (!is_rift_mode(data) || String(data?.phase || "") !== "ChampSelect") return "";
      const self = find_self(data);
      if (is_own_locked(data, self)) return "";
      const params = build_draft_coach_params(data);
      if (!params || !params.enemy_locked.length) return "";
      const state = get_host().state;
      const coach = state?.draftCoachCache?.get?.(params.signature);
      const recs = Array.isArray(coach?.recommendations) ? coach.recommendations.filter((r) => Number(r?.championId) > 0) : [];
      if (!recs.length) return "";
      const pills = recs.slice(0, 4).map((rec) => {
        const cid = Number(rec.championId);
        const name = champion_name(cid, rec.championName);
        const tags = normalize_rec_tags(rec);
        const delta = Number.isFinite(Number(rec.counterDelta)) && Number(rec.counterDelta) !== 0
          ? Number(rec.counterDelta)
          : (Number.isFinite(Number(rec.winRate)) ? Number(rec.winRate) - 50 : 0);
        const metric_text = delta !== 0 ? format_delta(delta) : format_pct(rec.winRate);
        const badge_tag = tags.find((t) => /职业|熟练|搭|补/.test(t)) || "";
        const short_badge = badge_tag ? (badge_tag.includes("职业") ? "职业" : badge_tag.includes("熟练") ? "熟练" : badge_tag.slice(0, 3)) : "";
        const tip = [name, ...tags].filter(Boolean).join(" · ");
        return `<div class="draft-coach-pill" data-draft-pill="${cid}" aria-label="${escape_html(tip)}" data-tooltip="${escape_html(tip)}">${champion_icon(cid, name, "small")}<span class="draft-coach-pill-metric">${escape_html(metric_text)}</span>${short_badge ? `<b class="draft-coach-pill-tag">${escape_html(short_badge)}</b>` : ""}</div>`;
      }).join("");
      return `<div class="draft-coach-pills" data-draft-coach-pills aria-label="反制推荐">${pills}</div>`;
    }

    // 归一化三色伤害占比为 0..100 整数（总和 100），兼容扁平与嵌套 damage 对象。
    function normalize_damage_split(side) {
      if (!side || typeof side !== "object") return null;
      const src = side.damage && typeof side.damage === "object" ? side.damage : side;
      let phys = Number(src.physicalPct ?? src.physicalShare ?? src.physical ?? src.adPct ?? src.ad ?? 0);
      let magic = Number(src.magicPct ?? src.magicShare ?? src.magic ?? src.apPct ?? src.ap ?? 0);
      let true_dmg = Number(src.truePct ?? src.trueShare ?? src.true ?? src.trueDamagePct ?? 0);
      if (!Number.isFinite(phys)) phys = 0;
      if (!Number.isFinite(magic)) magic = 0;
      if (!Number.isFinite(true_dmg)) true_dmg = 0;
      const sum = phys + magic + true_dmg;
      if (sum <= 0) return null;
      const scale = sum <= 1.05 ? 100 : 100 / sum;
      const ad_pct = Math.max(0, Math.min(100, Math.round(phys * scale)));
      const ap_pct = Math.max(0, Math.min(100 - ad_pct, Math.round(magic * scale)));
      const tr_pct = Math.max(0, 100 - ad_pct - ap_pct);
      return { ad_pct, ap_pct, tr_pct };
    }

    function read_tag_list(raw) {
      if (!Array.isArray(raw)) return [];
      return raw
        .map((item) => (typeof item === "string" ? item : item?.label || item?.text || ""))
        .map((s) => String(s || "").trim())
        .filter(is_clean_chinese_copy);
    }

    // 板块一：双方阵容分析（标题栏干净无孤立黄块，伤害胶囊与应对建议左右同行分布，特征标签按语义着色）。
    function render_comp_section(team_analysis) {
      if (!team_analysis || typeof team_analysis !== "object") return "";
      const ally = team_analysis.ally;
      const enemy = team_analysis.enemy;
      const ally_split = normalize_damage_split(ally);
      const enemy_split = normalize_damage_split(enemy);
      const raw_ally_tags = read_tag_list(ally?.tags || ally?.labels || ally?.traits);
      const enemy_tags = read_tag_list(enemy?.tags || enemy?.labels || enemy?.traits);
      const enemy_tips = read_tag_list(team_analysis.counterTips || team_analysis.tips || team_analysis.advice);

      // 我方阵容缺口提示放入我方栏第 3 行右侧，与敌方应对建议左右呼应且不与第 4 行重复。
      const ally_gap_tips = [];
      const ally_tags = [];
      for (const tag of raw_ally_tags) {
        if (/^缺/.test(tag)) {
          if (!ally_gap_tips.includes(tag)) ally_gap_tips.push(tag);
        } else {
          ally_tags.push(tag);
        }
      }
      const ally_count = Number(ally?.championCount || 0);
      if (ally_count >= 3 && Number(ally?.tankCount || 0) === 0 && !ally_gap_tips.includes("缺前排")) {
        ally_gap_tips.push("缺前排");
      }
      if (ally_count >= 3 && ally_split && ally_split.ap_pct <= 15 && ally_split.ad_pct >= 75 && !ally_gap_tips.includes("缺法伤")) {
        ally_gap_tips.push("缺法伤");
      }
      if (ally_count >= 3 && ally_split && ally_split.ad_pct <= 15 && ally_split.ap_pct >= 75 && !ally_gap_tips.includes("缺物伤")) {
        ally_gap_tips.push("缺物伤");
      }

      if (!ally_split && !enemy_split && !ally_tags.length && !enemy_tags.length && !enemy_tips.length && !ally_gap_tips.length) {
        return "";
      }

      const render_side = (label, tone, split, side_tips, tags) => {
        const bar_svg = split
          ? `<svg class="tactics-dmg-svg" viewBox="0 0 100 8" preserveAspectRatio="none" role="img" aria-label="${escape_html(`${label}物理 ${split.ad_pct}% · 法术 ${split.ap_pct}% · 真实 ${split.tr_pct}%`)}">${split.ad_pct > 0 ? `<rect class="tactics-dmg-ad" x="0" y="0" width="${split.ad_pct}" height="8"></rect>` : ""}${split.ap_pct > 0 ? `<rect class="tactics-dmg-ap" x="${split.ad_pct}" y="0" width="${split.ap_pct}" height="8"></rect>` : ""}${split.tr_pct > 0 ? `<rect class="tactics-dmg-true" x="${split.ad_pct + split.ap_pct}" y="0" width="${split.tr_pct}" height="8"></rect>` : ""}</svg>`
          : "";
        const dmg_pills = split
          ? `<div class="tactics-dmg-pills"><span class="tactics-dmg-pill is-ad">物理 ${split.ad_pct}%</span><span class="tactics-dmg-pill is-ap">法术 ${split.ap_pct}%</span><span class="tactics-dmg-pill is-true">真实 ${split.tr_pct}%</span></div>`
          : "";
        const tip_cls = tone === "ally" ? "tactics-tip-chip is-gap" : "tactics-tip-chip";
        const tips_box = side_tips.length
          ? `<div class="tactics-side-tips" aria-label="${tone === "ally" ? "我方阵容缺口提示" : "本局应对建议"}">${side_tips.slice(0, 4).map((t) => `<span class="${tip_cls}">${escape_html(t)}</span>`).join("")}</div>`
          : "";
        const bar_meta_row = (dmg_pills || tips_box)
          ? `<div class="tactics-dmg-bar-row">${dmg_pills}${tips_box}</div>`
          : "";
        const tag_html = tags.length
          ? `<div class="tactics-tag-row">${tags.slice(0, 5).map((t) => {
              const cls = classify_comp_tag(t);
              return `<span class="tactics-tag${cls ? ` ${cls}` : ""}">${escape_html(t)}</span>`;
            }).join("")}</div>`
          : "";
        return `<div class="tactics-comp-side is-${tone}"><div class="tactics-side-head"><strong>${escape_html(label)}</strong></div>${bar_svg}${bar_meta_row}${tag_html}</div>`;
      };

      return `<section class="recommendation-section tactics-section tactics-comp-section" data-tactics-section="comp"><header><h3>双方阵容分析</h3></header><div class="tactics-section-body tactics-comp-grid">${render_side("我方阵容", "ally", ally_split, ally_gap_tips, ally_tags)}${render_side("敌方阵容", "enemy", enemy_split, enemy_tips, enemy_tags)}</div></section>`;
    }

    // 板块二：反制选人推荐（未锁人展开 Top 5，右侧副标题优先展示「对位 XX.X% · N 场」；已锁人或局内收起为单行折叠条）。
    function render_draft_section(data, coach, own_locked) {
      const phase = String(data?.phase || "");
      const recs = Array.isArray(coach?.recommendations) ? coach.recommendations.filter((r) => Number(r?.championId) > 0).slice(0, 5) : [];
      if (!recs.length) return "";
      const is_collapsed = own_locked || phase !== "ChampSelect";

      const rows_html = recs.map((rec, idx) => {
        const cid = Number(rec.championId);
        const name = champion_name(cid, rec.championName);
        const tags = normalize_rec_tags(rec);
        const delta = Number.isFinite(Number(rec.counterDelta)) && Number(rec.counterDelta) !== 0
          ? Number(rec.counterDelta)
          : (Number.isFinite(Number(rec.winRate)) ? Number(rec.winRate) - 50 : 0);
        const delta_tone = delta > 0 ? "is-strong" : delta < 0 ? "is-weak" : "is-even";
        const pro_list = Array.isArray(rec.proPlayers) ? rec.proPlayers : (Array.isArray(rec.pro?.players) ? rec.pro.players : []);
        const pro_players = pro_list.length ? pro_list.slice(0, 3).join(" / ") : "";
        const counter_wr = Number(rec.counterWinRate);
        const counter_games = Number(rec.counterGames || 0);
        const sub_copy = Number.isFinite(counter_wr) && counter_wr > 0
          ? `对位 ${format_pct(counter_wr)}${format_games(counter_games) ? ` · ${format_games(counter_games)}` : ""}`
          : `${format_pct(rec.winRate)}${format_games(rec.games ?? counter_games) ? ` · ${format_games(rec.games ?? counter_games)}` : ""}`;
        return `<article class="tactics-draft-row" data-draft-rec="${cid}"><b class="tactics-draft-rank">${idx + 1}</b>${champion_icon(cid, name, "small")}<div class="tactics-draft-copy"><div class="tactics-draft-name"><strong>${escape_html(name)}</strong>${pro_players ? `<small class="tactics-pro-names">${escape_html(pro_players)}</small>` : ""}</div><div class="tactics-tag-row">${tags.slice(0, 4).map((t) => `<span class="tactics-tag">${escape_html(t)}</span>`).join("")}</div></div><div class="tactics-draft-metrics"><strong class="tactics-delta ${delta_tone}">${escape_html(format_delta(delta))}</strong><small>${escape_html(sub_copy)}</small></div></article>`;
      }).join("");

      if (is_collapsed) {
        return `<section class="recommendation-section tactics-section tactics-draft-section is-collapsed" data-tactics-section="draft"><details class="tactics-draft-collapse"><summary><span>反制选人推荐</span><small>已锁定英雄 · 展开反制选人参考（前 ${recs.length} 位）</small></summary><div class="tactics-section-body"><div class="tactics-draft-list">${rows_html}</div></div></details></section>`;
      }
      const pos_label = POSITION_NAMES[norm_pos(coach?.position)] || "";
      return `<section class="recommendation-section tactics-section tactics-draft-section" data-tactics-section="draft"><header><h3>反制选人推荐${pos_label ? ` · ${escape_html(pos_label)}` : ""}</h3><span class="tactics-head-meta">前 ${recs.length} 位</span></header><div class="tactics-section-body"><div class="tactics-draft-list">${rows_html}</div></div></section>`;
    }

    function format_advantage_badge(label, value) {
      if (value === null || value === undefined || value === "") return "";
      const text = String(value).trim().toLowerCase();
      if (text === "self" || text === "advantage") return `<span class="tactics-adv-badge is-strong">${escape_html(label)}优势</span>`;
      if (text === "enemy" || text === "disadvantage") return `<span class="tactics-adv-badge is-weak">${escape_html(label)}劣势</span>`;
      if (text === "even") return `<span class="tactics-adv-badge is-even">${escape_html(label)}均势</span>`;
      const num = Number(value);
      if (!Number.isFinite(num)) return "";
      if (num >= 25 && num <= 100) {
        const tone = num > 50 ? "is-strong" : num < 50 ? "is-weak" : "is-even";
        return `<span class="tactics-adv-badge ${tone}">${escape_html(label)} ${escape_html(format_pct(num))}</span>`;
      }
      if (num === 0) return "";
      const tone = num > 0 ? "is-strong" : "is-weak";
      return `<span class="tactics-adv-badge ${tone}">${escape_html(label)} ${escape_html(format_delta(num))}</span>`;
    }

    function format_play_style_badge(label) {
      const text = String(label || "").trim();
      if (!is_clean_chinese_copy(text)) return "";
      const tone = /主动|换血|压制|进攻/.test(text)
        ? "is-style-aggressive"
        : /游走|推线|支援/.test(text)
          ? "is-style-roam"
          : /稳健|发育|防守|抗压/.test(text)
            ? "is-style-defensive"
            : "is-even";
      return `<span class="tactics-adv-badge ${tone}" data-tactics-playstyle>${escape_html(text)}</span>`;
    }

    // 前/中/后期时长胜率走势柱状+折线图（1-5 段共用 N 等分列，正圆点与不拉伸线宽，0 inline style）。
    function render_game_lengths_svg(lengths) {
      const valid = (Array.isArray(lengths) ? lengths : []).filter((row) => Number.isFinite(Number(row?.winRate)) && Number(row.winRate) > 0).slice(0, 5);
      if (!valid.length) return "";
      const count = valid.length;
      const col_cls = `is-cols-${count}`;
      const height = 46;
      const y_of = (wr) => {
        const clamped = Math.max(35, Math.min(65, Number(wr)));
        return Math.round(height - 5 - ((clamped - 35) / 30) * (height - 12));
      };
      const points = [];
      const cols_html = valid.map((row, idx) => {
        const wr = Number(row.winRate);
        const cy = y_of(wr);
        const h = Math.max(4, height - 5 - cy);
        const tone = wr >= 50 ? "is-strong" : "is-weak";
        const pct_x = Number((((idx + 0.5) / count) * 100).toFixed(4));
        points.push(`${pct_x},${cy}`);
        return `<div class="tactics-length-col"><svg class="tactics-length-col-svg is-bar" viewBox="0 0 24 ${height}" aria-hidden="true"><rect class="tactics-length-bar ${tone}" x="4" y="${cy}" width="16" height="${h}" rx="2"></rect></svg><svg class="tactics-length-col-svg is-dot" viewBox="0 0 24 ${height}" aria-hidden="true"><circle class="tactics-length-dot" cx="12" cy="${cy}" r="2.5"></circle></svg></div>`;
      }).join("");
      const line_svg = points.length >= 2
        ? `<svg class="tactics-length-line-svg" viewBox="0 0 100 ${height}" preserveAspectRatio="none" aria-hidden="true"><polyline class="tactics-length-line" points="${points.join(" ")}" fill="none" vector-effect="non-scaling-stroke"></polyline></svg>`
        : "";
      const labels = valid.map((row) => {
        const mins = Number(row.minutes ?? row.gameLength ?? 0);
        const label = row.label || (mins > 0 ? `${mins}分` : "前期");
        const wr = Number(row.winRate);
        const tone = wr >= 50 ? "is-strong" : "is-weak";
        return `<div class="tactics-length-cell"><b class="${tone}">${escape_html(format_pct(wr))}</b><small>${escape_html(label)}</small></div>`;
      }).join("");
      return `<div class="tactics-length-wrap"><div class="tactics-length-plot" role="img" aria-label="对局时长胜率走势"><div class="tactics-length-cols ${col_cls}">${cols_html}</div>${line_svg}</div><div class="tactics-length-labels ${col_cls}">${labels}</div></div>`;
    }

    function render_summoner_spell_combos(raw_spells) {
      const list = (Array.isArray(raw_spells) ? raw_spells : [])
        .map((entry) => {
          const ids = (Array.isArray(entry?.spellIds) ? entry.spellIds : []).map(Number).filter((id) => id > 0);
          return {
            ids: ids.slice(0, 2),
            win_rate: Number(entry?.winRate),
            pick_rate: Number(entry?.pickRate),
            games: Number(entry?.games || 0),
            hideRates: entry?.hideRates === true,
          };
        })
        .filter((entry) => entry.ids.length >= 2)
        .slice(0, 2);
      if (!list.length) return "";
      return `<div class="tactics-spell-combos" data-tactics-spell-combos>${list.map((combo) => {
        const hide_rates = should_hide_rates(combo, combo.win_rate, combo.pick_rate, combo.games);
        const wr_tone = Number.isFinite(combo.win_rate) ? (combo.win_rate >= 50 ? "is-strong" : "is-weak") : "is-even";
        const sub = hide_rates
          ? (combo.games >= 10 ? format_games(combo.games) : "")
          : (Number.isFinite(combo.pick_rate) && combo.pick_rate > 0
            ? `选用 ${format_pct(combo.pick_rate)}`
            : format_games(combo.games));
        return `<div class="tactics-spell-combo"><div class="tactics-combo-icons">${spell_icons(combo.ids[0], combo.ids[1])}</div><div class="tactics-combo-meta">${!hide_rates && Number.isFinite(combo.win_rate) && combo.win_rate > 0 ? `<b class="${wr_tone}">${escape_html(format_pct(combo.win_rate))}</b>` : ""}${sub ? `<small>${escape_html(sub)}</small>` : ""}</div></div>`;
      }).join("")}</div>`;
    }

    // 板块三：对位核心态势（紧凑三栏横排仪表带：胜率与线权 | 对线博弈要点 | 发力期走势）。
    function render_matchup_overview_section(params, tactics) {
      if (!params) return "";
      const own_name = champion_name(params.champion_id, params.self?.championName);
      const enemy_name = champion_name(params.enemy_id, params.enemy_player?.championName);
      const pos_label = POSITION_NAMES[params.position] || "";
      const switch_btn = `<button type="button" class="rune-matchup-switch" data-lane-matchup-switch aria-haspopup="menu" aria-label="切换本局对位英雄">${champion_icon(params.enemy_id, enemy_name, "small")}<span>切换对位</span></button>`;
      const header = `<header><div class="tactics-vs-title">${champion_icon(params.champion_id, own_name, "small")}<h3>${escape_html(own_name)}<span class="tactics-vs-sep">vs</span>${champion_icon(params.enemy_id, enemy_name, "small")}${escape_html(enemy_name)}</h3>${pos_label ? `<span class="tactics-pos-badge">${escape_html(pos_label)}</span>` : ""}</div>${switch_btn}</header>`;

      const state = get_host().state;
      const loading = Boolean(state?.tacticsFlights?.has?.(params.signature));
      if (!tactics) {
        const copy = loading ? "正在读取本局对位战术与针对构筑…" : "暂无本局对位战术数据";
        return `<section class="recommendation-section tactics-section tactics-matchup-section" data-tactics-section="matchup">${header}<div class="tactics-section-body"><p class="tactics-empty-copy">${escape_html(copy)}</p></div></section>`;
      }

      const matchup = tactics.matchup || {};
      if (matchup.available === false) {
        return `<section class="recommendation-section tactics-section tactics-matchup-section" data-tactics-section="matchup">${header}<div class="tactics-section-body"><p class="tactics-empty-copy">当前对位暂无足够样本</p></div></section>`;
      }

      const wr = Number(matchup.winRate);
      const matchup_games = Number(matchup.games || 0);
      // R345 P11：样本不足 30 场仍可展示胜率与场次（除非后端显式 hideRates），但不展示强行推导的优劣徽标。
      const hide_matchup_wr = matchup.hideRates === true;
      const low_sample_conclusion = matchup_games > 0 && matchup_games < 30;
      const wr_tone = !low_sample_conclusion && Number.isFinite(wr) ? (wr > 50 ? "is-strong" : wr < 50 ? "is-weak" : "is-even") : "is-even";
      const games_copy = hide_matchup_wr ? "" : format_games(matchup_games);
      const lane_badge = low_sample_conclusion ? "" : format_advantage_badge("线权", matchup.laneAdvantage);
      const solo_badge = low_sample_conclusion ? "" : format_advantage_badge("单杀", matchup.soloKillAdvantage);
      const style_badge = low_sample_conclusion ? "" : format_play_style_badge(matchup.playStyleLabel);
      const adv_row = (lane_badge || solo_badge || style_badge)
        ? `<div class="tactics-adv-row">${lane_badge}${solo_badge}${style_badge}</div>`
        : "";
      const col_left = `<div class="tactics-strip-col is-primary">${!hide_matchup_wr && Number.isFinite(wr) && wr > 0 ? `<div class="tactics-wr-block"><strong class="${wr_tone}">${escape_html(format_pct(wr))}</strong><span>对位胜率${games_copy ? ` · ${escape_html(games_copy)}` : ""}</span></div>` : ""}${adv_row}</div>`;

      const spells_html = render_summoner_spell_combos(matchup.summonerSpells);
      const combat_tips = (Array.isArray(matchup.combatTips) ? matchup.combatTips : [])
        .map((t) => String(t || "").trim())
        .filter(is_clean_chinese_copy)
        .slice(0, 3);
      const tips_html = combat_tips.length
        ? `<div class="tactics-combat-tips" data-tactics-combat-tips>${combat_tips.map((tip) => `<span class="tactics-combat-tip">${escape_html(tip)}</span>`).join("")}</div>`
        : "";
      const has_middle = Boolean(spells_html || tips_html);
      const col_middle = has_middle ? `<div class="tactics-strip-col is-combat">${spells_html}${tips_html}</div>` : "";

      const lengths_html = render_game_lengths_svg(matchup.gameLengths);
      const has_right = Boolean(lengths_html);
      const col_right = has_right ? `<div class="tactics-strip-col is-curve">${lengths_html}</div>` : "";

      const cols = [col_left, col_middle, col_right].filter(Boolean);
      const col_cls = cols.length === 3 ? "is-cols-3" : cols.length === 2 ? "is-cols-2" : "is-cols-1";
      return `<section class="recommendation-section tactics-section tactics-matchup-section" data-tactics-section="matchup">${header}<div class="tactics-section-body tactics-matchup-strip ${col_cls}">${cols.join("")}</div></section>`;
    }

    function lookup_perk_meta(perk_id) {
      const perks_data = get_host().state?.perks;
      if (!perks_data) return null;
      const target_id = Number(perk_id);
      const flat = [...(perks_data.perks || [])];
      for (const s of perks_data.styles || []) {
        for (const slot of s.slots || []) flat.push(...(slot.perks || []));
      }
      for (const slot of perks_data.statModSlots || []) flat.push(...(slot.perks || []));
      return flat.find((p) => Number(p?.id) === target_id) || null;
    }

    function perk_icon_html(perk_id, is_diff) {
      const host = get_host();
      const id = Number(perk_id);
      const meta = lookup_perk_meta(id);
      const name = meta?.name || `符文 ${id}`;
      const tip = is_diff ? `${name} · 对位专属调整` : name;
      const icon = meta?.iconPath && typeof host.assetIcon === "function"
        ? host.assetIcon(meta.iconPath, name, "rune", false)
        : (typeof host.iconFigure === "function" ? host.iconFigure("perk", id, name, "rune", false) : `<span class="game-icon is-rune"><span>${id}</span></span>`);
      return `<span class="tactics-perk${is_diff ? " is-diff" : ""}" data-tactics-perk="${id}" data-tooltip="${escape_html(tip)}" aria-label="${escape_html(tip)}">${icon}${is_diff ? '<i class="tactics-perk-diff-badge">改</i>' : ""}</span>`;
    }

    function style_icon_html(style_id) {
      const names = { 8000: "precision", 8100: "domination", 8200: "sorcery", 8300: "inspiration", 8400: "resolve" };
      const labels = { 8000: "精密", 8100: "主宰", 8200: "巫术", 8300: "启迪", 8400: "坚决" };
      const id = Number(style_id);
      const file = names[id];
      const label = labels[id] || "符文系";
      if (!file) return `<span class="tactics-style-label">${escape_html(label)}</span>`;
      return `<span class="game-icon is-rune-style" data-tooltip="${escape_html(label)}"><img src="/rune-styles/${file}.svg" alt="${escape_html(label)}" loading="lazy" decoding="async"></span>`;
    }

    function normalize_skill_order(raw_order) {
      return (Array.isArray(raw_order) ? raw_order : [])
        .map((s) => String(s || "").trim().toUpperCase())
        .filter((s) => s === "Q" || s === "W" || s === "E" || s === "R")
        .slice(0, 15);
    }

    function normalize_skill_priority(raw_priority, order) {
      const picked = [];
      for (const item of Array.isArray(raw_priority) ? raw_priority : []) {
        const key = String(item || "").trim().toUpperCase();
        if ((key === "Q" || key === "W" || key === "E") && !picked.includes(key)) picked.push(key);
      }
      if (picked.length >= 2) return picked.slice(0, 3);
      if (order.length >= 4) {
        const counts = { Q: 0, W: 0, E: 0 };
        const first_max = [];
        for (const key of order) {
          if (key === "Q" || key === "W" || key === "E") {
            counts[key] += 1;
            if (counts[key] === 5 && !first_max.includes(key)) first_max.push(key);
          }
        }
        const by_count = ["Q", "W", "E"].sort((a, b) => counts[b] - counts[a]);
        for (const key of [...first_max, ...by_count]) {
          if (counts[key] > 0 && !picked.includes(key)) picked.push(key);
        }
      }
      return picked.slice(0, 3);
    }

    function render_priority_pill_html(priority) {
      if (!priority.length) return "";
      const primary = priority[0];
      const secondary = priority[1];
      const p_cls = SKILL_TONE_CLASSES[primary] || "";
      const s_cls = SKILL_TONE_CLASSES[secondary] || "";
      const inner = secondary
        ? `主 <b class="${p_cls}">${escape_html(primary)}</b> 副 <b class="${s_cls}">${escape_html(secondary)}</b>`
        : `主 <b class="${p_cls}">${escape_html(primary)}</b>`;
      return `<span class="tactics-skill-pill" data-tactics-skill-priority>${inner}</span>`;
    }

    function render_inline_skill_text(raw_text) {
      const text = String(raw_text || "").trim();
      if (!text) return "";
      const match = text.match(/主\s*([QWE])\s*副\s*([QWE])/i);
      if (!match) return escape_html(text);
      const first = match[1].toUpperCase();
      const second = match[2].toUpperCase();
      return `主 <b class="${SKILL_TONE_CLASSES[first] || ""}">${first}</b> 副 <b class="${SKILL_TONE_CLASSES[second] || ""}">${second}</b>`;
    }

    // 板块四：对位专属符文与加点（上半区 9 符文差异金圈+「改」角标与一键应用，下半区主副升胶囊+1~15 级加点格）。
    function render_runes_and_skills_section(data, params, tactics, apply_waiting = false) {
      if (!params || !tactics) return "";
      const matchup = tactics.matchup || {};
      if (matchup.available === false) return "";

      const rp = matchup.runePage;
      const perks_list = Array.isArray(rp?.selectedPerkIds) ? rp.selectedPerkIds.map(Number).filter((id) => id > 0) : [];
      const has_runes = Boolean(rp && perks_list.length >= 6);
      const skill_order = normalize_skill_order(matchup.skillOrder);
      const skill_priority = normalize_skill_priority(matchup.skillPriority, skill_order);
      const has_skills = skill_order.length > 0 || skill_priority.length > 0;
      if (!has_runes && !has_skills) return "";

      const diff_set = new Set((rp?.diffPerkIds || []).map(Number).filter((id) => id > 0));
      const rune_meta_parts = [];
      if (has_runes) {
        const hide_rune_rates = should_hide_rates(rp, rp.winRate, rp.pickRate, rp.games);
        if (!hide_rune_rates) {
          if (Number(rp.winRate) > 0) rune_meta_parts.push(`胜率 ${format_pct(rp.winRate)}`);
          if (Number(rp.pickRate) > 0) rune_meta_parts.push(`选用 ${format_pct(rp.pickRate)}`);
          const games_str = format_games(rp.games);
          if (games_str) rune_meta_parts.push(games_str);
        } else if (Number(rp.games || 0) >= 10) {
          rune_meta_parts.push(format_games(rp.games));
        }
      }
      const meta_html = rune_meta_parts.length ? `<span class="tactics-head-meta">${escape_html(rune_meta_parts.join(" · "))}</span>` : "";
      const diff_html = diff_set.size > 0 ? `<span class="tactics-diff-count">针对调整 ${diff_set.size} 处</span>` : "";

      let apply_btn = "";
      if (has_runes) {
        const can_apply = !apply_waiting && String(data?.phase || "") === "ChampSelect" && Number(rp.primaryStyleId) > 0 && Number(rp.subStyleId) > 0;
        const btn_copy = apply_waiting ? "正在更新…" : (String(data?.phase || "") === "ChampSelect" ? "应用此符文" : "仅英雄选择阶段可应用");
        apply_btn = `<button type="button" class="button button-primary tactics-apply-runes" data-tactics-apply-runes="${escape_html(params.signature)}"${can_apply ? "" : " disabled"}>${escape_html(btn_copy)}</button>`;
      }

      let rune_strip_html = "";
      if (has_runes) {
        const stat_mods = Array.isArray(rp.statModIds) && rp.statModIds.length === 3
          ? rp.statModIds.map(Number)
          : (perks_list.length >= 9 ? perks_list.slice(-3) : []);
        const primary_perks = perks_list.slice(0, 4);
        const sub_perks = perks_list.slice(4, 6);
        const spells_html = spell_icons(rp.spell1Id, rp.spell2Id);
        rune_strip_html = `<div class="tactics-rune-strip" data-tactics-rune-block><div class="tactics-rune-group">${style_icon_html(rp.primaryStyleId)}${primary_perks.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div><div class="tactics-rune-group">${style_icon_html(rp.subStyleId)}${sub_perks.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div>${stat_mods.length ? `<div class="tactics-rune-group is-shards">${stat_mods.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div>` : ""}${spells_html ? `<div class="tactics-rune-spells">${spells_html}</div>` : ""}</div>`;
      }

      let skill_html = "";
      if (has_skills) {
        const skill_meta_parts = [];
        const hide_skill_rates = matchup.skillHideRates === true
          || matchup.hideSkillRates === true
          || should_hide_rates(null, matchup.skillWinRate, matchup.skillPickRate, matchup.skillGames);
        if (!hide_skill_rates) {
          if (Number(matchup.skillWinRate) > 0) skill_meta_parts.push(`胜率 ${format_pct(matchup.skillWinRate)}`);
          if (Number(matchup.skillPickRate) > 0) skill_meta_parts.push(`选用 ${format_pct(matchup.skillPickRate)}`);
          const s_games = format_games(matchup.skillGames);
          if (s_games) skill_meta_parts.push(s_games);
        } else if (Number(matchup.skillGames || 0) >= 10) {
          skill_meta_parts.push(format_games(matchup.skillGames));
        }
        const priority_box = `<div class="tactics-skill-summary">${render_priority_pill_html(skill_priority)}${skill_meta_parts.length ? `<small class="tactics-skill-meta">${escape_html(skill_meta_parts.join(" · "))}</small>` : ""}</div>`;
        const grid_box = skill_order.length
          ? `<div class="tactics-skill-grid" data-tactics-skill-order aria-label="1至15级技能加点顺序">${skill_order.map((letter, idx) => `<span class="tactics-skill-cell ${SKILL_TONE_CLASSES[letter] || ""}" data-skill-level="${idx + 1}"><b>${escape_html(letter)}</b><small>${idx + 1}</small></span>`).join("")}</div>`
          : "";
        skill_html = `<div class="tactics-skill-block${has_runes ? " has-divider" : ""}" data-tactics-skill-block>${priority_box}${grid_box}</div>`;
      }

      return `<section class="recommendation-section tactics-section tactics-runes-section" data-tactics-section="runes"><header><div class="tactics-section-head-copy"><h3>对位专属符文与加点</h3>${meta_html}${diff_html}</div>${apply_btn}</header><div class="tactics-section-body tactics-runes-body">${rune_strip_html}${skill_html}</div></section>`;
    }

    function extract_item_ids(list, first_bundle_only = true) {
      const ids = [];
      for (const entry of Array.isArray(list) ? list : []) {
        if (typeof entry === "number" || typeof entry === "string") {
          const n = Number(entry);
          if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
        } else if (entry && (Array.isArray(entry.itemIds) || Array.isArray(entry.ids))) {
          for (const raw of (Array.isArray(entry.itemIds) ? entry.itemIds : entry.ids)) {
            const n = Number(raw);
            if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
          }
          if (first_bundle_only) break;
        } else if (entry && typeof entry === "object") {
          const n = Number(entry.itemId || entry.id || 0);
          if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
        }
      }
      return ids;
    }

    // 板块五：对位出装与针对散件（出门装 | 鞋子 | 核心装 | 针对散件四组单行排布 + 1px 竖向分割线）。
    function render_items_section(tactics) {
      if (!tactics) return "";
      const matchup = tactics.matchup || {};
      if (matchup.available === false) return "";

      const starter_ids = extract_item_ids(matchup.starterItems, true).slice(0, 4);
      const boot_ids = extract_item_ids(matchup.boots, false).slice(0, 3);
      const core_ids = extract_item_ids(matchup.coreItems, true).slice(0, 5);
      const raw_sit = Array.isArray(matchup.situationalItems) && matchup.situationalItems.length
        ? matchup.situationalItems
        : (Array.isArray(tactics.situationalItems) ? tactics.situationalItems : []);
      const sit_rows = raw_sit
        .map((item) => ({
          item_id: Number(item?.itemId || item?.id || (Array.isArray(item?.itemIds) ? item.itemIds[0] : 0) || 0),
          reason: String(item?.reason || item?.tag || item?.label || "").trim(),
        }))
        .filter((item) => item.item_id > 0)
        .slice(0, 4);

      const cols = [];
      if (starter_ids.length) {
        cols.push(`<div class="tactics-item-col" data-tactics-item-group="starter"><span class="tactics-item-label">出门装</span><div class="tactics-item-icons">${starter_ids.map((id) => item_icon(id)).join("")}</div></div>`);
      }
      if (boot_ids.length) {
        cols.push(`<div class="tactics-item-col" data-tactics-item-group="boots"><span class="tactics-item-label">鞋子</span><div class="tactics-item-icons">${boot_ids.map((id) => item_icon(id)).join("")}</div></div>`);
      }
      if (core_ids.length) {
        cols.push(`<div class="tactics-item-col" data-tactics-item-group="core"><span class="tactics-item-label">核心装</span><div class="tactics-item-icons">${core_ids.map((id) => item_icon(id)).join("")}</div></div>`);
      }
      if (sit_rows.length) {
        cols.push(`<div class="tactics-item-col is-situational" data-tactics-item-group="situational"><span class="tactics-item-label">针对散件</span><div class="tactics-sit-list">${sit_rows.map((row) => `<div class="tactics-sit-chip">${item_icon(row.item_id)}${row.reason && is_clean_chinese_copy(row.reason) ? `<span>${escape_html(row.reason)}</span>` : ""}</div>`).join("")}</div></div>`);
      }
      if (!cols.length) return "";

      return `<section class="recommendation-section tactics-section tactics-items-section" data-tactics-section="items"><header><h3>对位出装与针对散件</h3></header><div class="tactics-section-body"><div class="tactics-items-single-row" data-tactics-items>${cols.join("")}</div></div></section>`;
    }

    // 格式化技能冷却：对大招 R 防御性截断尾部重复值并最多显示 3 级，常规技能最多 5 级。
    function format_cooldowns(values, slot = "") {
      const nums = (Array.isArray(values) ? values : []).map(Number).filter((n) => Number.isFinite(n) && n > 0);
      const is_ult = String(slot || "").trim().toUpperCase() === "R";
      const max_ranks = is_ult ? 3 : 5;
      while (nums.length > max_ranks && nums[nums.length - 1] === nums[nums.length - 2]) nums.pop();
      const sliced = nums.slice(0, max_ranks);
      if (!sliced.length) return "—";
      const fmt = (n) => (Number.isInteger(n) ? String(n) : n.toFixed(1).replace(/\.0$/, ""));
      if (sliced.every((n) => n === sliced[0])) return `${fmt(sliced[0])}s`;
      return `${sliced.map(fmt).join("/")}s`;
    }

    // 板块六：敌方技能冷却窗口（标题栏右侧带敌方常用主副升，主体 4 列展示 Q/W/E/R 真实各级冷却）。
    function render_abilities_section(tactics) {
      if (!tactics) return "";
      const abilities = (Array.isArray(tactics.enemyAbilities) ? tactics.enemyAbilities : [])
        .filter((ab) => ab && (ab.slot || ab.name))
        .slice(0, 4);
      if (!abilities.length) return "";

      const host = get_host();
      const enemy_priority = String(tactics.enemySkillPriority || "").trim();
      const priority_html = enemy_priority && is_clean_chinese_copy(enemy_priority)
        ? `<span class="tactics-enemy-priority" data-tactics-enemy-priority>敌方常用：${render_inline_skill_text(enemy_priority)}</span>`
        : "";

      const grid_html = abilities.map((ab) => {
        const slot = String(ab.slot || "").toUpperCase();
        const name = String(ab.name || `${slot} 技能`);
        const cd_text = format_cooldowns(ab.cooldowns, slot);
        const icon = ab.iconPath && typeof host.assetIcon === "function"
          ? host.assetIcon(ab.iconPath, name, "small", false)
          : `<span class="tactics-skill-slot">${escape_html(slot)}</span>`;
        return `<article class="tactics-ability-item" data-ability-slot="${escape_html(slot)}">${icon}<div class="tactics-ability-copy"><div class="tactics-ability-head"><b>${escape_html(slot)}</b><span>${escape_html(name)}</span></div><small class="tactics-ability-cd">${escape_html(cd_text)}</small></div></article>`;
      }).join("");

      return `<section class="recommendation-section tactics-section tactics-abilities-section" data-tactics-section="intel"><header><h3>敌方技能冷却窗口</h3>${priority_html}</header><div class="tactics-section-body"><div class="tactics-abilities-grid">${grid_html}</div></div></section>`;
    }

    // 板块七：联动协同与防抓重点（左栏我方核心搭档 2v2 协同，右栏敌方打野/游走核心威胁与防抓；仅渲染已识别侧，双空则隐藏）。
    function render_synergy_and_threat_section(tactics) {
      const data = tactics?.synergyAndThreat;
      if (!data || typeof data !== "object") return "";
      const ally = data.allyPartner && Number(data.allyPartner.championId) > 0 ? data.allyPartner : null;
      const threat = data.enemyThreat && Number(data.enemyThreat.championId) > 0 ? data.enemyThreat : null;
      if (!ally && !threat) return "";

      const cols = [];
      if (ally) {
        const cid = Number(ally.championId);
        const name = champion_name(cid, ally.championName);
        const pos = POSITION_NAMES[norm_pos(ally.position)] || "";
        const wr = Number(ally.winRate);
        const wr_tone = Number.isFinite(wr) ? (wr >= 50 ? "is-strong" : "is-weak") : "is-even";
        const games_copy = format_games(ally.games);
        const combo_tags = read_tag_list(ally.comboTags).slice(0, 4);
        cols.push(`<div class="tactics-synergy-col is-ally" data-tactics-ally-partner="${cid}"><div class="tactics-synergy-subhead"><span>我方核心搭档</span>${pos ? `<small>${escape_html(pos)}</small>` : ""}</div><div class="tactics-synergy-hero">${champion_icon(cid, name, "small")}<div class="tactics-synergy-hero-name"><strong>${escape_html(name)}</strong>${combo_tags.length ? `<div class="tactics-tag-row">${combo_tags.map((t) => `<span class="tactics-tag is-tag-ally">${escape_html(t)}</span>`).join("")}</div>` : ""}</div>${Number.isFinite(wr) && wr > 0 ? `<div class="tactics-synergy-metric"><strong class="${wr_tone}">${escape_html(format_pct(wr))}</strong><small>协同${games_copy ? ` · ${escape_html(games_copy)}` : ""}</small></div>` : ""}</div></div>`);
      }

      if (threat) {
        const cid = Number(threat.championId);
        const name = champion_name(cid, threat.championName);
        const pos = POSITION_NAMES[norm_pos(threat.position)] || "";
        const threat_tags = read_tag_list(threat.threatTags).slice(0, 4);
        const response_tips = read_tag_list(threat.responseTips).slice(0, 4);
        cols.push(`<div class="tactics-synergy-col is-threat" data-tactics-enemy-threat="${cid}"><div class="tactics-synergy-subhead"><span>敌方威胁与防抓</span>${pos ? `<small>${escape_html(pos)}</small>` : ""}</div><div class="tactics-synergy-hero">${champion_icon(cid, name, "small")}<div class="tactics-synergy-hero-name"><strong>${escape_html(name)}</strong>${threat_tags.length ? `<div class="tactics-tag-row">${threat_tags.map((t) => `<span class="tactics-tag is-tag-dive">${escape_html(t)}</span>`).join("")}</div>` : ""}</div></div>${response_tips.length ? `<div class="tactics-response-tips">${response_tips.map((tip) => `<span class="tactics-tip-chip">${escape_html(tip)}</span>`).join("")}</div>` : ""}</div>`);
      }

      const grid_cls = cols.length === 1 ? "tactics-synergy-grid is-single" : "tactics-synergy-grid";
      return `<section class="recommendation-section tactics-section tactics-synergy-section" data-tactics-section="synergy"><header><h3>联动协同与防抓重点</h3></header><div class="tactics-section-body ${grid_cls}">${cols.join("")}</div></section>`;
    }

    function normalize_patch_entry(entry, fallback_role) {
      if (!entry) return null;
      if (typeof entry === "string") {
        const text = entry.trim();
        return text ? { role: fallback_role, title: fallback_role, trend: "", lines: [text] } : null;
      }
      if (Array.isArray(entry)) {
        const lines = entry.map((x) => (typeof x === "string" ? x : x?.summary || x?.text || x?.description || "")).map((s) => String(s || "").trim()).filter(Boolean);
        return lines.length ? { role: fallback_role, title: fallback_role, trend: "", lines } : null;
      }
      if (typeof entry === "object") {
        const title = String(entry.championName || entry.name || fallback_role).trim();
        const trend = String(entry.trend || entry.direction || entry.type || "").trim().toLowerCase();
        const lines = [];
        if (Array.isArray(entry.summary)) {
          for (const s of entry.summary) if (String(s || "").trim()) lines.push(String(s).trim());
        } else if (entry.summary) {
          lines.push(String(entry.summary).trim());
        }
        for (const list of [entry.changes, entry.details, entry.lines, entry.items]) {
          if (!Array.isArray(list)) continue;
          for (const item of list) {
            const text = typeof item === "string" ? item : item?.summary || item?.text || item?.detail || "";
            if (String(text).trim()) lines.push(String(text).trim());
          }
        }
        const unique_lines = [...new Set(lines)].filter(Boolean);
        if (!unique_lines.length) return null;
        return { role: fallback_role, title, trend, lines: unique_lines };
      }
      return null;
    }

    // 底部折叠版本改动提醒（双方均未命中版本改动时完全隐藏）。
    function render_patch_details(tactics) {
      if (!tactics) return "";
      const pc = tactics.patchChanges || null;
      let self_patch = null;
      let enemy_patch = null;
      let patch_version = "26.24";
      if (Array.isArray(pc)) {
        for (const item of pc) {
          if (!item || typeof item !== "object") continue;
          if (item.version) patch_version = String(item.version);
          if (String(item.side || "").toLowerCase() === "self" && !self_patch) self_patch = normalize_patch_entry(item, "我方英雄");
          else if (String(item.side || "").toLowerCase() === "enemy" && !enemy_patch) enemy_patch = normalize_patch_entry(item, "对位敌方");
        }
      } else if (pc && typeof pc === "object") {
        if (pc.version) patch_version = String(pc.version);
        self_patch = normalize_patch_entry(pc.self, "我方英雄");
        enemy_patch = normalize_patch_entry(pc.enemy, "对位敌方");
      }
      const hits = [self_patch, enemy_patch].filter(Boolean);
      if (!hits.length) return "";

      const hit_names = hits.map((h) => h.title).join(" / ");
      const trend_label = (t) => (t === "buff" ? "加强" : t === "nerf" ? "削弱" : t === "adjust" || t === "adjusted" ? "调整" : "");
      const body_html = hits.map((h) => {
        const tl = trend_label(h.trend);
        const tone = h.trend === "buff" ? "is-strong" : h.trend === "nerf" ? "is-weak" : "is-even";
        return `<div class="tactics-patch-hero"><div class="tactics-patch-hero-head"><strong>${escape_html(h.title)}</strong>${tl ? `<span class="tactics-adv-badge ${tone}">${escape_html(tl)}</span>` : ""}</div><ul>${h.lines.slice(0, 6).map((line) => `<li>${escape_html(line)}</li>`).join("")}</ul></div>`;
      }).join("");
      return `<details class="tactics-patch-details" data-tactics-patch><summary>${escape_html(patch_version)} 版本改动提醒 · ${escape_html(hit_names)}</summary><div class="tactics-patch-body">${body_html}</div></details>`;
    }

    // R343 P5：对位英雄切换且新数据尚未到达时，用等结构骨架占位各对位板块，保留原高度且绝不泄露旧对位数据。
    function render_matchup_skeleton_sections(params, prev_data) {
      if (!params) return [];
      const own_name = champion_name(params.champion_id, params.self?.championName);
      const enemy_name = champion_name(params.enemy_id, params.enemy_player?.championName);
      const pos_label = POSITION_NAMES[params.position] || "";
      const switch_btn = `<button type="button" class="rune-matchup-switch" data-lane-matchup-switch aria-haspopup="menu" aria-label="切换本局对位英雄">${champion_icon(params.enemy_id, enemy_name, "small")}<span>切换对位</span></button>`;
      const matchup_header = `<header><div class="tactics-vs-title">${champion_icon(params.champion_id, own_name, "small")}<h3>${escape_html(own_name)}<span class="tactics-vs-sep">vs</span>${champion_icon(params.enemy_id, enemy_name, "small")}${escape_html(enemy_name)}</h3>${pos_label ? `<span class="tactics-pos-badge">${escape_html(pos_label)}</span>` : ""}</div>${switch_btn}</header>`;
      const circles = (n) => '<span class="tactics-skel-circle" aria-hidden="true"></span>'.repeat(n);
      const boxes = (n) => '<span class="tactics-skel-box" aria-hidden="true"></span>'.repeat(n);
      const cells = '<span class="tactics-skel-cell" aria-hidden="true"></span>'.repeat(15);
      const sections = [
        `<section class="recommendation-section tactics-section tactics-matchup-section is-tactics-skeleton" data-tactics-section="matchup" aria-busy="true">${matchup_header}<div class="tactics-section-body tactics-matchup-strip is-cols-3"><div class="tactics-strip-col is-primary"><span class="tactics-skel-bar is-lg"></span><span class="tactics-skel-bar is-sm"></span></div><div class="tactics-strip-col is-combat"><span class="tactics-skel-bar"></span><span class="tactics-skel-bar is-sm"></span></div><div class="tactics-strip-col is-curve"><span class="tactics-skel-chart"></span></div></div></section>`,
        `<section class="recommendation-section tactics-section tactics-runes-section is-tactics-skeleton" data-tactics-section="runes" aria-busy="true"><header><div class="tactics-section-head-copy"><h3>对位专属符文与加点</h3></div><button type="button" class="button button-primary tactics-apply-runes" data-tactics-apply-runes="${escape_html(params.signature)}" disabled>正在更新…</button></header><div class="tactics-section-body tactics-runes-body"><div class="tactics-rune-strip"><div class="tactics-rune-group">${circles(4)}</div><div class="tactics-rune-group">${circles(2)}</div><div class="tactics-rune-group is-shards">${circles(3)}</div></div><div class="tactics-skill-block has-divider"><div class="tactics-skill-summary"><span class="tactics-skel-bar"></span></div><div class="tactics-skill-grid">${cells}</div></div></div></section>`,
        `<section class="recommendation-section tactics-section tactics-items-section is-tactics-skeleton" data-tactics-section="items" aria-busy="true"><header><h3>对位出装与针对散件</h3></header><div class="tactics-section-body"><div class="tactics-items-single-row"><div class="tactics-item-col"><span class="tactics-item-label">出门装</span><div class="tactics-item-icons">${boxes(2)}</div></div><div class="tactics-item-col"><span class="tactics-item-label">鞋子</span><div class="tactics-item-icons">${boxes(1)}</div></div><div class="tactics-item-col"><span class="tactics-item-label">核心装</span><div class="tactics-item-icons">${boxes(3)}</div></div><div class="tactics-item-col is-situational"><span class="tactics-item-label">针对散件</span><div class="tactics-item-icons">${boxes(2)}</div></div></div></div></section>`,
        `<section class="recommendation-section tactics-section tactics-abilities-section is-tactics-skeleton" data-tactics-section="intel" aria-busy="true"><header><h3>敌方技能冷却窗口</h3></header><div class="tactics-section-body"><div class="tactics-abilities-grid">${'<span class="tactics-skel-card" aria-hidden="true"></span>'.repeat(4)}</div></div></section>`,
      ];
      if (prev_data?.synergyAndThreat?.allyPartner || prev_data?.synergyAndThreat?.enemyThreat) {
        sections.push(`<section class="recommendation-section tactics-section tactics-synergy-section is-tactics-skeleton" data-tactics-section="synergy" aria-busy="true"><header><h3>联动协同与防抓重点</h3></header><div class="tactics-section-body tactics-synergy-grid"><div class="tactics-synergy-col"><span class="tactics-skel-bar"></span><span class="tactics-skel-bar is-sm"></span></div><div class="tactics-synergy-col"><span class="tactics-skel-bar"></span><span class="tactics-skel-bar is-sm"></span></div></div></section>`);
      }
      return sections;
    }

    // 渲染完整独立「战术」页签。
    function render(data) {
      if (!is_rift_mode(data)) return "";
      const state = get_host().state;
      if (!state) return "";
      reconcile_scope(data, state);
      const self = find_self(data);
      const locked = is_own_locked(data, self);
      const draft_params = build_draft_coach_params(data);
      const tactics_params = build_tactics_params(data);
      const exact_coach = draft_params ? state.draftCoachCache?.get?.(draft_params.signature) || null : null;
      const exact_tactics = tactics_params ? state.tacticsCache?.get?.(tactics_params.signature) || null : null;

      if (exact_coach) {
        state.tacticsLastCoach = { signature: draft_params.signature, data: exact_coach, game_id: Number(data?.gameId || 0), locked };
      }
      if (exact_tactics) {
        state.tacticsLastTactics = {
          signature: tactics_params.signature,
          data: exact_tactics,
          game_id: Number(data?.gameId || 0),
          champion_id: tactics_params.champion_id,
          enemy_id: tactics_params.enemy_id,
          position: tactics_params.position,
        };
      }

      // 在选人未锁定时按防乱点签名确保已拉取反制推荐；查看「战术」页签时按需拉取 1v1 对位战术。
      if (draft_params && !exact_coach && ((!locked && draft_params.enemy_locked.length > 0) || state.recommendationTab === "tactics")) {
        void ensure_draft_coach(data, true);
      }
      if (tactics_params && !exact_tactics && state.recommendationTab === "tactics") {
        void ensure_tactics(data, true);
      }

      const last_coach = state.tacticsLastCoach || null;
      const display_coach = exact_coach || (last_coach && last_coach.locked === locked ? last_coach.data : null);
      const prev_tactics = state.tacticsLastTactics || null;
      const same_own = Boolean(prev_tactics && tactics_params && prev_tactics.champion_id === tactics_params.champion_id);
      const opponent_changed = Boolean(same_own && prev_tactics.enemy_id !== tactics_params.enemy_id);
      const tactics_waiting = Boolean(
        tactics_params
        && !exact_tactics
        && (state.tacticsFlights?.has?.(tactics_params.signature) || !state.tacticsFailures?.has?.(tactics_params.signature)),
      );

      // 阵容分析与反制推荐：新数据到达前保留上一份内容，防止整页塌缩。
      const team_analysis = exact_tactics?.teamAnalysis
        || display_coach?.teamAnalysis
        || last_coach?.data?.teamAnalysis
        || (!opponent_changed ? prev_tactics?.data?.teamAnalysis : null)
        || null;

      let matchup_sections;
      if (exact_tactics) {
        matchup_sections = [
          render_matchup_overview_section(tactics_params, exact_tactics),
          render_runes_and_skills_section(data, tactics_params, exact_tactics, false),
          render_items_section(exact_tactics),
          render_abilities_section(exact_tactics),
          render_synergy_and_threat_section(exact_tactics),
          render_patch_details(exact_tactics),
        ];
      } else if (opponent_changed && tactics_waiting) {
        // 对位英雄已变且正在拉新：禁止显示旧对位数据，改用等结构骨架维持页面高度。
        matchup_sections = render_matchup_skeleton_sections(tactics_params, prev_tactics.data);
      } else if (same_own && !opponent_changed && prev_tactics?.data) {
        // 同一对位下其他阵容变化或请求失败：保留上一份内容，等待新数据期间禁用「应用此符文」。
        matchup_sections = [
          render_matchup_overview_section(tactics_params, prev_tactics.data),
          render_runes_and_skills_section(data, tactics_params, prev_tactics.data, tactics_waiting),
          render_items_section(prev_tactics.data),
          render_abilities_section(prev_tactics.data),
          render_synergy_and_threat_section(prev_tactics.data),
          render_patch_details(prev_tactics.data),
        ];
      } else {
        matchup_sections = [render_matchup_overview_section(tactics_params, null)];
      }

      const sections = [
        render_comp_section(team_analysis),
        render_draft_section(data, display_coach, locked),
        ...matchup_sections,
      ].filter(Boolean);

      if (!sections.length) {
        const loading = Boolean(
          (draft_params && state.draftCoachFlights?.has?.(draft_params.signature))
          || (tactics_params && state.tacticsFlights?.has?.(tactics_params.signature)),
        );
        const title = loading ? "正在读取本局战术分析" : "等待双方选定英雄";
        const copy = loading ? "正在汇总双方阵容、反制选人与对位针对方案。" : "双方选定英雄后，这里会展示阵容分析、反制选人与对位战术方案。";
        return `<div class="recommendation-empty is-panel" data-tactics-empty><span aria-hidden="true">⬡</span><strong>${escape_html(title)}</strong><p>${escape_html(copy)}</p></div>`;
      }
      return `<div class="live-tactics-board" data-live-tactics-board>${sections.join("")}</div>`;
    }

    // R343 P5：按板块原地增量替换战术页 DOM，未变更板块原节点保活，避免清空容器造成高度塌缩与跳顶。
    function patch_panel(current, next, preserve_images, stats) {
      if (!current || !next) return false;
      const cur_board = current.querySelector?.("[data-live-tactics-board]");
      const next_board = next.querySelector?.("[data-live-tactics-board]");
      if (!cur_board || !next_board) return false;
      const key_of = (node) => node?.dataset?.tacticsSection || (node?.hasAttribute?.("data-tactics-patch") ? "__patch__" : "");
      const old_map = new Map();
      for (const child of [...cur_board.children]) {
        const k = key_of(child);
        if (k) old_map.set(k, child);
      }
      const desired = [];
      for (const child of [...next_board.children]) {
        const k = key_of(child);
        const old = k ? old_map.get(k) : null;
        if (old && (old._tacticsMarkup || old.outerHTML) === child.outerHTML) {
          desired.push(old);
        } else {
          child._tacticsMarkup = child.outerHTML;
          if (typeof preserve_images === "function") preserve_images(old || cur_board, child, stats || { imagesRecreated: 0, rowsReplaced: 0 });
          desired.push(child);
        }
      }
      const keep = new Set(desired);
      for (const child of [...cur_board.children]) if (!keep.has(child)) child.remove();
      for (let i = 0; i < desired.length; i += 1) {
        if (cur_board.children[i] !== desired[i]) cur_board.insertBefore(desired[i], cur_board.children[i] || null);
      }
      return true;
    }

    // 用户点击「应用此符文」：走既有 POST /api/gameplay/runes/apply 写入通道，绝不自动写入。
    async function apply_tactics_runes(button, data_override = null) {
      const host = get_host();
      const state = host.state;
      const data = data_override || state?.live;
      if (!button || button.disabled || !data || String(data.phase || "") !== "ChampSelect" || typeof host.api !== "function") return false;
      const sig = String(button.dataset?.tacticsApplyRunes || "");
      const tactics = (sig && state?.tacticsCache?.get?.(sig)) || (() => {
        const params = build_tactics_params(data);
        return params ? state?.tacticsCache?.get?.(params.signature) : null;
      })();
      const rp = tactics?.matchup?.runePage;
      const self = find_self(data);
      const cid = Number(rp?.championId || own_champion_id(data, self) || 0);
      const perk_ids = Array.isArray(rp?.selectedPerkIds) ? rp.selectedPerkIds.map(Number).filter((id) => id > 0) : [];
      if (!rp || cid <= 0 || !Number(rp.primaryStyleId) || !Number(rp.subStyleId) || perk_ids.length < 6) {
        host.showToast?.("对位符文数据不完整，暂时不能应用");
        return false;
      }
      const champ_name = String(self?.championName || champion_name(cid)).trim();
      const payload = {
        championName: champ_name,
        source: String(rp.source || rp.sourceLabel || "OPGG"),
        championId: cid,
        primaryStyleId: Number(rp.primaryStyleId),
        subStyleId: Number(rp.subStyleId),
        selectedPerkIds: perk_ids,
      };
      const raw_spells = state?.applyRuneSpells === false ? [] : [Number(rp.spell1Id || 0), Number(rp.spell2Id || 0)].filter((id) => id > 0 && id <= 100000);
      const spells = raw_spells.length === 2 && raw_spells[0] !== raw_spells[1] ? reorder_flash_spells(raw_spells) : [];
      if (spells.length === 2) {
        payload.spell1Id = spells[0];
        payload.spell2Id = spells[1];
      }
      button.disabled = true;
      button.textContent = "正在应用…";
      try {
        const res = await host.api(
          "/api/gameplay/runes/apply",
          { method: "POST", body: JSON.stringify(payload) },
          "apply-tactics-runes",
          15000,
        );
        host.showToast?.(
          payload.spell1Id
            ? (res?.spellApplied === true ? "对位符文和召唤师技能已应用" : (res?.spellNotice || res?.spellError || res?.notice || "对位符文已应用，召唤师技能未能同步"))
            : "对位符文已应用并设为当前页",
        );
        button.textContent = "再次应用";
        return true;
      } catch (error) {
        host.showToast?.(error?.message || "对位符文应用失败");
        button.textContent = "应用此符文";
        return false;
      } finally {
        button.disabled = false;
      }
    }

    function bind(scope) {
      if (!scope?.querySelectorAll) return;
      const host = get_host();
      for (const btn of scope.querySelectorAll("[data-tactics-apply-runes]")) {
        if (typeof host.bindLiveNode === "function") {
          host.bindLiveNode(btn, "click", "tactics-apply-runes", () => { void apply_tactics_runes(btn); });
        } else if (!btn._tacticsBound) {
          btn._tacticsBound = true;
          btn.addEventListener("click", () => { void apply_tactics_runes(btn); });
        }
      }
    }

    return Object.freeze({
      render,
      renderTopbarPills: render_topbar_pills,
      draftCoachSignature: draft_coach_signature,
      ensureDraftCoach: ensure_draft_coach,
      ensureTactics: ensure_tactics,
      sync,
      onTabActivate: on_tab_activate,
      onChampionChange: on_champion_change,
      patch_panel,
      applyTacticsRunes: apply_tactics_runes,
      bind,
      reset,
    });
  }

  const default_api = create_instance(null);
  return Object.freeze({
    ...default_api,
    create: create_instance,
  });
});
