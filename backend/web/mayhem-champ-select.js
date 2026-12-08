/* R325 T6：对局页海斗选人阶段「选人兜底」按需加载模块。
 * 仅在海克斯大乱斗（hextech）选人阶段由 mayhem-live.js 的 loadChampSelect 按需加载：
 * - champSelectRoster：备选席、友方与自己英雄的层级（tier-icons）与胜率标签；
 * - champSelectPanel：右侧当前英雄卡（当前英雄、团队强度与双人协同、备选席更强提示、两个流派）。
 * 严守界面红线：不显示五人贡献、不显示预估胜率、不添加口径/免责文字、不使用内联 style。 */
(function (root, factory) {
  "use strict";
  const module_api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = module_api;
  } else {
    root.deepLegendsMayhemChampSelect = module_api;
    if (root.deepLegendsMayhemLive) {
      root.deepLegendsMayhemLive.mountChampSelect = module_api.mountChampSelect;
    }
    root.deepLegendsSections?.register?.("mayhem-champ-select", () => module_api.refresh());
    const initial_live = root.deepLegendsGameAutoConfig?.state?.live;
    if (initial_live && module_api.isHextechChampSelect(initial_live)) {
      queueMicrotask(() => module_api.refresh());
    }
  }
})(typeof window === "undefined" ? globalThis : window, function create_mayhem_champ_select_module(default_root) {
  "use strict";

  const INSIGHT_CACHE_LIMIT = 16;
  const INSIGHT_RETRY_BACKOFF_MS = 15000;
  const MAX_TEAM_SIZE = 5;
  const MAX_BENCH_SIZE = 10;
  const VALID_TIERS = Object.freeze({
    OP: true,
    S: true,
    A: true,
    B: true,
    C: true,
    D: true,
  });
  const TIER_TONE_CLASSES = Object.freeze({
    OP: "is-tier-op",
    S: "is-tier-s",
    A: "is-tier-a",
    B: "is-tier-b",
    C: "is-tier-c",
    D: "is-tier-d",
  });
  const LAYOUT_CLASSES = Object.freeze({
    both: "is-both",
    roster: "is-roster",
    panel: "is-panel",
  });
  const TIER_ICON_NAMES = Object.freeze({
    OP: "op",
    S: "yourgg-s",
    A: "yourgg-a",
    B: "yourgg-b",
    C: "yourgg-c",
    D: "yourgg-d",
  });
  const NON_HEXTECH_MODES = new Set([
    "CLASSIC",
    "ARAM",
    "CHERRY",
    "ARENA",
    "ARAM_MAYHEM_CLASSIC",
    "URF",
    "ULTBOOK",
    "ONEFORALL",
    "NEXUSBLITZ",
    "SWIFTPLAY",
    "PRACTICETOOL",
  ]);

  function create_instance(root) {
    const insight_cache = new Map();
    const fallback_style_cache = new Map();
    const fallback_style_flights = new Map();
    let active_query_key = "";
    let latest_request_seq = 0;
    let in_flight_key = "";
    let in_flight_promise = null;
    let in_flight_controller = null;
    let last_lite_detail = null;
    let last_context = null;
    let mounted_container = null;
    let disposed = false;

    function get_host() {
      return root.deepLegendsGameAutoConfig || {};
    }

    function get_live_module() {
      return root.deepLegendsMayhemLive || null;
    }

    function get_fetch() {
      return root.fetch || globalThis.fetch;
    }

    function escape_html(value) {
      const helper = get_live_module()?.escapeHtml || get_host().escapeHTML || root.deepLegendsRuntime?.escapeHTML;
      if (typeof helper === "function") return helper(value);
      return String(value ?? "").replace(/[&<>"']/g, (ch) => ({
        "&": "&amp;",
        "<": "&lt;",
        ">": "&gt;",
        '"': "&quot;",
        "'": "&#39;",
      })[ch]);
    }

    function is_roster_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("champSelectRoster"));
      }
      return true;
    }

    function is_panel_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("champSelectPanel"));
      }
      return true;
    }

    function is_auto_write_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("autoWriteItemSets"));
      }
      return false;
    }

    // 仅海克斯大乱斗选人阶段生效，排除经典模式版与非海斗队列。
    function is_hextech_champ_select(data) {
      if (!data || data.phase !== "ChampSelect") return false;
      const mode_group = String(data.modeGroup || "").trim().toLowerCase();
      if (mode_group === "hextech-classic") return false;
      const game_mode = String(data.gameMode || "").trim().toUpperCase();
      if (game_mode === "ARAM_MAYHEM_CLASSIC") return false;
      const queue_id = Number(data.queueId) || 0;
      const map_id = Number(data.mapId) || 0;
      if (game_mode && NON_HEXTECH_MODES.has(game_mode) && queue_id !== 2400) return false;
      if (map_id > 0 && map_id !== 12 && queue_id !== 2400) return false;
      if (queue_id > 0 && queue_id !== 2400 && game_mode !== "KIWI" && game_mode !== "ARAM_MAYHEM" && mode_group !== "hextech-aram" && mode_group !== "hextech-qualifier") {
        return false;
      }
      return true;
    }

    function normalize_positive_id_list(list, limit, deduplicate = false) {
      if (!Array.isArray(list)) return [];
      const out = [];
      const seen = new Set();
      for (const raw of list) {
        const id = Number(raw);
        if (!Number.isInteger(id) || id <= 0) continue;
        if (deduplicate && seen.has(id)) continue;
        seen.add(id);
        out.push(id);
        if (out.length >= limit) break;
      }
      return out;
    }

    function resolve_latest_lite(data) {
      const host_lite = get_host().state?.champSelectLite || null;
      const candidates = [host_lite, last_lite_detail].filter((item) => item && typeof item === "object");
      const data_game_id = Number(data?.gameId) || 0;
      let best = null;
      for (const candidate of candidates) {
        const lite_game_id = Number(candidate.gameId) || 0;
        if (data_game_id > 0 && lite_game_id > 0 && lite_game_id !== data_game_id) continue;
        if (!best || Number(candidate.version || 0) >= Number(best.version || 0)) {
          best = candidate;
        }
      }
      return best;
    }

    function resolve_champion_name(champion_id, data) {
      const id = Number(champion_id) || 0;
      if (id <= 0) return "";
      const players = Array.isArray(data?.players) ? data.players : [];
      for (const player of players) {
        const pid = Number(player?.championId) || Number(player?.championPickIntent) || 0;
        if (pid === id && String(player?.championName || "").trim()) {
          return String(player.championName).trim();
        }
      }
      const host_state = get_host().state;
      const catalogs = [
        root.deepLegendsChampionSearch?.getCatalog?.(),
        host_state?.historyFilterCatalog,
        host_state?.championCatalog,
      ];
      for (const catalog of catalogs) {
        const list = Array.isArray(catalog?.champions) ? catalog.champions : Array.isArray(catalog) ? catalog : [];
        const hit = list.find((item) => Number(item?.id || item?.championId) === id);
        if (hit) {
          const found = String(hit.nameZh || hit.name || hit.title || "").trim();
          if (found) return found;
        }
      }
      const map_names = host_state?.championNames;
      if (map_names instanceof Map && map_names.get(id)) {
        return String(map_names.get(id)).trim();
      }
      if (map_names && typeof map_names === "object" && map_names[id]) {
        return String(map_names[id]).trim();
      }
      const hero = data?.recommendations?.hero;
      if (Number(hero?.id || hero?.championId) === id && String(hero?.name || "").trim()) {
        return String(hero.name).trim();
      }
      return `英雄 ${id}`;
    }

    function resolve_player_label(player, ally_index) {
      if (player?.isCurrent) return "自己";
      const mask_names = Boolean(get_host().state?.settings?.maskNames);
      if (mask_names || player?.hidden === true) return `队友 ${ally_index}`;
      const raw = String(player?.displayName || player?.gameName || "").trim();
      return raw || `队友 ${ally_index}`;
    }

    // 融合 /api/gameplay/live 与 SSE champselect-lite 的 C3 字段（含备选席、子集、计时器）。
    function extract_champ_select_context(data, target) {
      const lite = resolve_latest_lite(data);
      const live_lite_version = Number(get_host().state?.liveLiteRequestVersion || 0);
      const lite_is_newer = Boolean(lite && Number(lite.version || 0) > live_lite_version);
      const lite_cells = new Map(
        (Array.isArray(lite?.cells) ? lite.cells : []).map((cell) => [Number(cell?.cellId), cell]),
      );

      const raw_players = Array.isArray(data?.players) ? data.players : [];
      const self_player = raw_players.find((player) => player?.isCurrent === true) || null;
      const self_team_id = Number(self_player?.teamId) || 0;

      const ally_players = [];
      const seen_player_keys = new Set();
      for (let i = 0; i < raw_players.length; i += 1) {
        const player = raw_players[i];
        if (!player || typeof player !== "object") continue;
        const player_team_id = Number(player.teamId) || 0;
        const is_enemy = !player.isCurrent && !player.isAlly && self_team_id > 0 && player_team_id > 0 && player_team_id !== self_team_id;
        if (is_enemy) continue;
        const is_ally = player.isCurrent === true || player.isAlly === true || (self_team_id > 0 && player_team_id === self_team_id);
        if (!is_ally) continue;

        const key = player.cellId != null ? `cell:${player.cellId}` : player.playerRef ? `ref:${player.playerRef}` : `idx:${i}`;
        if (seen_player_keys.has(key)) continue;
        seen_player_keys.add(key);

        const cell = lite_is_newer && player.cellId != null ? lite_cells.get(Number(player.cellId)) : null;
        const raw_champ_id = cell
          ? Number(cell.championId) || (Number(cell.pickIntent) > 0 ? Number(cell.pickIntent) : 0)
          : Number(player.championId) || (player.championPickPending ? 0 : Math.max(0, Number(player.championPickIntent) || 0));
        const champion_id = Number.isInteger(raw_champ_id) && raw_champ_id > 0 ? raw_champ_id : 0;
        const champion_name = String((cell?.championName || player.championName || "")).trim()
          || (champion_id > 0 ? resolve_champion_name(champion_id, data) : "");

        ally_players.push({
          isCurrent: player.isCurrent === true,
          cellId: player.cellId,
          championId: champion_id,
          championName: champion_name,
          displayName: player.displayName || player.gameName || "",
          hidden: player.hidden === true,
        });
      }

      const self_member = ally_players.find((member) => member.isCurrent) || null;
      const from_target = Number(target?.championId) || 0;
      const from_data_self = Number(data?.currentChampionId) || Number(data?.resolvedChampionId) || 0;
      const self_id = self_member
        ? self_member.championId
        : (Number.isInteger(from_target) && from_target > 0
          ? from_target
          : (Number.isInteger(from_data_self) && from_data_self > 0 ? from_data_self : 0));

      if (!ally_players.length && self_id > 0) {
        ally_players.push({
          isCurrent: true,
          cellId: null,
          championId: self_id,
          championName: resolve_champion_name(self_id, data),
          displayName: "",
          hidden: false,
        });
      }

      const team_ids = [];
      const team_set = new Set();
      for (const member of ally_players) {
        if (member.championId > 0 && !team_set.has(member.championId) && team_ids.length < MAX_TEAM_SIZE) {
          team_set.add(member.championId);
          team_ids.push(member.championId);
        }
      }
      if (self_id > 0 && !team_set.has(self_id) && team_ids.length < MAX_TEAM_SIZE) {
        team_set.add(self_id);
        team_ids.push(self_id);
      }

      const bench_enabled = lite_is_newer && typeof lite?.benchEnabled === "boolean"
        ? lite.benchEnabled
        : (typeof data?.benchEnabled === "boolean" ? data.benchEnabled : Boolean(lite?.benchEnabled));
      const raw_bench = lite_is_newer && Array.isArray(lite?.benchChampionIds)
        ? lite.benchChampionIds
        : (Array.isArray(data?.benchChampionIds)
          ? data.benchChampionIds
          : (Array.isArray(lite?.benchChampionIds) ? lite.benchChampionIds : []));
      const bench_ids = normalize_positive_id_list(raw_bench, MAX_BENCH_SIZE, false);
      const raw_subset = lite_is_newer && Array.isArray(lite?.subsetChampionIds)
        ? lite.subsetChampionIds
        : (Array.isArray(data?.subsetChampionIds)
          ? data.subsetChampionIds
          : (Array.isArray(lite?.subsetChampionIds) ? lite.subsetChampionIds : []));
      const subset_ids = normalize_positive_id_list(raw_subset, MAX_BENCH_SIZE, true);
      const timer = (lite_is_newer && lite?.timer) || data?.timer || lite?.timer || null;

      const query_key = team_ids.length ? `${team_ids.join(",")}|${self_id}|${bench_ids.join(",")}` : "";
      return {
        data,
        target,
        selfId: self_id,
        teamMembers: ally_players,
        teamIds: team_ids,
        benchEnabled: bench_enabled,
        benchIds: bench_ids,
        subsetIds: subset_ids,
        timer,
        queryKey: query_key,
      };
    }

    function normalize_tier(raw_tier) {
      const value = String(raw_tier || "").trim().toUpperCase();
      return VALID_TIERS[value] ? value : "";
    }

    function normalize_team_strength(raw_team) {
      if (!raw_team || typeof raw_team !== "object") return null;
      const tier = normalize_tier(raw_team.tier);
      const label = String(raw_team.label || "").trim();
      const raw_pct = Number(raw_team.percentile);
      const percentile = Number.isFinite(raw_pct) ? Math.max(0, Math.min(100, raw_pct)) : NaN;
      const score = Number(raw_team.score);
      if (!tier && !label && !Number.isFinite(percentile)) return null;

      let duo = null;
      if (raw_team.duo && typeof raw_team.duo === "object") {
        const champ_a = Number(raw_team.duo.championA) || 0;
        const champ_b = Number(raw_team.duo.championB) || 0;
        const delta = Number(raw_team.duo.delta);
        if (champ_a > 0 && champ_b > 0 && Number.isFinite(delta)) {
          duo = { championA: champ_a, championB: champ_b, delta };
        }
      }
      return {
        tier,
        label: label || "中等",
        percentile: Number.isFinite(percentile) ? percentile : 50,
        score: Number.isFinite(score) ? score : 0,
        duo,
      };
    }

    // 按 C2 契约严格归一化选人洞察响应，忽略任何非契约字段（绝不读取或输出预估胜率）。
    function normalize_insight_payload(payload) {
      const champions = {};
      if (payload?.champions && typeof payload.champions === "object") {
        for (const [key, row] of Object.entries(payload.champions)) {
          if (!row || typeof row !== "object") continue;
          const id = Number(key);
          if (!Number.isInteger(id) || id <= 0) continue;
          const tier = normalize_tier(row.tier);
          const win_rate = Number(row.winRate);
          const games = Math.max(0, Math.trunc(Number(row.games) || 0));
          if (!tier && (!Number.isFinite(win_rate) || win_rate < 0)) continue;
          champions[String(id)] = {
            tier,
            winRate: Number.isFinite(win_rate) && win_rate >= 0 ? win_rate : NaN,
            games,
          };
        }
      }

      const team = normalize_team_strength(payload?.team);
      const swaps = [];
      if (Array.isArray(payload?.swaps)) {
        for (const item of payload.swaps) {
          if (!item || typeof item !== "object") continue;
          const champ_id = Number(item.championId) || 0;
          const next_team = normalize_team_strength(item.team);
          if (champ_id > 0 && next_team) {
            swaps.push({ championId: champ_id, team: next_team });
          }
        }
      }
      return {
        patch: String(payload?.patch || ""),
        champions,
        team,
        swaps,
      };
    }

    function set_insight_cache(query_key, entry) {
      if (insight_cache.has(query_key)) insight_cache.delete(query_key);
      insight_cache.set(query_key, entry);
      while (insight_cache.size > INSIGHT_CACHE_LIMIT) {
        const oldest = insight_cache.keys().next().value;
        insight_cache.delete(oldest);
      }
    }

    function abort_in_flight() {
      if (in_flight_controller) {
        try {
          in_flight_controller.abort();
        } catch (_) {
          // 忽略 AbortController 兼容差异。
        }
        in_flight_controller = null;
      }
      in_flight_key = "";
      in_flight_promise = null;
    }

    // CSP 合规：静态 HTML 不含 style= 属性，独立挂载时通过 CSSOM 同步进度条宽度。
    function apply_metric_bars(container) {
      if (!container?.querySelectorAll) return;
      for (const node of container.querySelectorAll("[data-bar-width]")) {
        const pct = Math.max(0, Math.min(100, Number(node.dataset.barWidth) || 0));
        node.style.width = `${pct}%`;
      }
    }

    function notify_update(reason) {
      if (disposed) return;
      const host = get_host();
      if (typeof host.renderLive === "function" && host.state?.live) {
        host.renderLive(reason);
      }
      if (mounted_container && last_context) {
        mounted_container.innerHTML = render(last_context.data, last_context.target);
        apply_metric_bars(mounted_container);
      }
    }

    function build_insight_url(context) {
      const params = new URLSearchParams();
      params.set("team", context.teamIds.join(","));
      params.set("self", String(context.selfId || 0));
      if (context.benchIds.length) {
        params.set("bench", context.benchIds.join(","));
      }
      return `/api/mayhem/champ-select-insight?${params.toString()}`;
    }

    // 请求节流与过期响应丢弃：team/self/bench 未变化不重复请求，变更后旧响应一律丢弃。
    function ensure_insight(context) {
      const query_key = context?.queryKey || "";
      if (!query_key || (!is_roster_enabled() && !is_panel_enabled())) {
        return Promise.resolve(null);
      }

      const cached = insight_cache.get(query_key);
      if (cached?.status === "ready") {
        active_query_key = query_key;
        return Promise.resolve(cached);
      }
      if (cached?.status === "error" && Date.now() - cached.fetched_at < INSIGHT_RETRY_BACKOFF_MS) {
        active_query_key = query_key;
        return Promise.resolve(cached);
      }
      if (in_flight_key === query_key && in_flight_promise) {
        return in_flight_promise;
      }

      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      abort_in_flight();
      const seq = ++latest_request_seq;
      active_query_key = query_key;
      in_flight_key = query_key;

      const controller = typeof root.AbortController === "function"
        ? new root.AbortController()
        : typeof AbortController === "function"
          ? new AbortController()
          : null;
      in_flight_controller = controller;

      const fetch_options = {
        credentials: "same-origin",
        headers: { Accept: "application/json" },
      };
      if (controller) fetch_options.signal = controller.signal;

      let fetch_promise;
      try {
        fetch_promise = Promise.resolve(fetch_fn(build_insight_url(context), fetch_options));
      } catch (sync_error) {
        fetch_promise = Promise.reject(sync_error);
      }

      const task = fetch_promise
        .then(async (response) => {
          if (disposed || seq !== latest_request_seq || query_key !== active_query_key) {
            return null;
          }
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(`mayhem champ-select insight http ${status_code}`);
            error.httpStatus = status_code;
            throw error;
          }
          const payload = await response.json();
          if (disposed || seq !== latest_request_seq || query_key !== active_query_key) {
            return null;
          }
          const entry = {
            status: "ready",
            queryKey: query_key,
            data: normalize_insight_payload(payload),
            fetched_at: Date.now(),
            error: "",
          };
          set_insight_cache(query_key, entry);
          notify_update("mayhem-champ-select");
          return entry;
        })
        .catch((error) => {
          if (disposed || seq !== latest_request_seq || query_key !== active_query_key || error?.name === "AbortError") {
            return null;
          }
          const entry = {
            status: "error",
            queryKey: query_key,
            data: null,
            fetched_at: Date.now(),
            error: String(error?.message || "request_failed"),
          };
          set_insight_cache(query_key, entry);
          root.reportFlowDiagnostic?.("mayhem_champ_select_client", "failed", {
            endpoint: "mayhem-champ-select-insight",
            httpStatus: Number(error?.httpStatus) || 0,
            errorKind: Number(error?.httpStatus) > 0 ? "http" : "network",
          });
          notify_update("mayhem-champ-select");
          return entry;
        })
        .finally(() => {
          if (in_flight_key === query_key && latest_request_seq === seq) {
            in_flight_key = "";
            in_flight_promise = null;
            in_flight_controller = null;
          }
        });

      in_flight_promise = task;
      return task;
    }

    // 优先复用 T5（mayhem-live.js）的流派缓存与拉取去重，避免重复请求 /api/mayhem/styles。
    function get_styles_entry(champion_id) {
      const id = Number(champion_id) || 0;
      if (id <= 0) return null;
      const live_mod = get_live_module();
      if (typeof live_mod?.getStylesState === "function") {
        return live_mod.getStylesState(id);
      }
      return fallback_style_cache.get(id) || null;
    }

    function ensure_styles_for_panel(champion_id) {
      const id = Number(champion_id) || 0;
      if (id <= 0 || !is_panel_enabled()) return Promise.resolve(null);
      const live_mod = get_live_module();
      if (typeof live_mod?.ensureStyles === "function") {
        const existing = live_mod.getStylesState?.(id);
        if (existing?.status === "ready") return Promise.resolve(existing);
        return Promise.resolve(live_mod.ensureStyles(id, true)).then((entry) => {
          if (!disposed && mounted_container && last_context) {
            const current_self = extract_champ_select_context(last_context.data, last_context.target).selfId;
            if (current_self === id && entry?.status === "ready") {
              mounted_container.innerHTML = render(last_context.data, last_context.target);
              apply_metric_bars(mounted_container);
            }
          }
          return entry;
        });
      }

      const cached = fallback_style_cache.get(id);
      if (cached?.status === "ready") return Promise.resolve(cached);
      if (cached?.status === "error" && Date.now() - cached.fetched_at < INSIGHT_RETRY_BACKOFF_MS) {
        return Promise.resolve(cached);
      }
      if (fallback_style_flights.has(id)) return fallback_style_flights.get(id);
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      let fetch_promise;
      try {
        fetch_promise = Promise.resolve(fetch_fn(`/api/mayhem/styles?championId=${encodeURIComponent(String(id))}`, {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        }));
      } catch (sync_error) {
        fetch_promise = Promise.reject(sync_error);
      }

      const task = fetch_promise
        .then(async (response) => {
          if (!response || !response.ok) throw new Error("styles_failed");
          const payload = await response.json();
          const styles = Array.isArray(payload?.styles)
            ? payload.styles
              .filter((row) => row && (row.kind === "topWinRate" || row.kind === "topGames"))
              .slice(0, 2)
            : [];
          const entry = { status: "ready", championId: id, styles, fetched_at: Date.now() };
          fallback_style_cache.set(id, entry);
          return entry;
        })
        .catch(() => {
          const entry = { status: "error", championId: id, styles: [], fetched_at: Date.now() };
          fallback_style_cache.set(id, entry);
          return entry;
        })
        .finally(() => {
          fallback_style_flights.delete(id);
        });

      fallback_style_flights.set(id, task);
      void task.then((entry) => {
        if (disposed || !is_panel_enabled() || !last_context) return;
        const current_self = extract_champ_select_context(last_context.data, last_context.target).selfId;
        if (current_self === id && entry?.status === "ready") {
          notify_update("mayhem-champ-select-styles");
        }
      });
      return task;
    }

    function render_tier_badge(tier, extra_class = "") {
      const normalized = normalize_tier(tier);
      if (!normalized) return "";
      const runtime_badge = root.deepLegendsRuntime?.gradeBadge;
      if (typeof runtime_badge === "function") {
        return runtime_badge(normalized, extra_class);
      }
      const icon = TIER_ICON_NAMES[normalized];
      const cls = extra_class ? ` ${extra_class}` : "";
      return `<img class="tier-badge${cls}" src="/tier-icons/${icon}.svg" alt="梯度 ${normalized}" decoding="async">`;
    }

    function tier_tone_class(tier) {
      return TIER_TONE_CLASSES[normalize_tier(tier)] || "";
    }

    function format_win_rate(raw_rate) {
      const num = Number(raw_rate);
      if (!Number.isFinite(num) || num < 0) return "—";
      const pct = num <= 1 ? num * 100 : num;
      return `${pct.toFixed(1)}%`;
    }

    function format_delta_percent(raw_delta) {
      const num = Number(raw_delta);
      if (!Number.isFinite(num)) return "";
      const pct = Math.abs(num) <= 1 ? num * 100 : num;
      const sign = pct >= 0 ? "+" : "";
      return `${sign}${pct.toFixed(1)}%`;
    }

    function render_champion_icon(champion_id, name, size = "small") {
      const id = Number(champion_id) || 0;
      const label = String(name || (id > 0 ? `英雄 ${id}` : "未选定"));
      if (id <= 0) {
        return `<span class="game-icon is-${escape_html(size)} is-champion-art" aria-hidden="true"><span>?</span></span>`;
      }
      const icon_figure = get_host().iconFigure || root.deepLegendsGameIcons?.iconFigure;
      if (typeof icon_figure === "function") {
        return icon_figure("champion", id, label, size, false);
      }
      const initial = escape_html(label.slice(0, 1) || "?");
      return `<span class="game-icon is-${escape_html(size)} is-champion-art" data-champion-icon="${id}"><span aria-hidden="true">${initial}</span></span>`;
    }

    function render_roster_section(context, insight_entry) {
      const champions = insight_entry?.data?.champions || {};
      const self_info = context.selfId > 0 ? champions[String(context.selfId)] : null;
      const self_win_rate = Number(self_info?.winRate);
      const is_loading = !insight_entry;
      const is_error = insight_entry?.status === "error";

      let bench_html = "";
      if (context.benchIds.length > 0 || context.benchEnabled) {
        const bench_items = context.benchIds.map((champ_id) => {
          const champ_name = resolve_champion_name(champ_id, context.data);
          const info = champions[String(champ_id)] || null;
          const tone = info ? tier_tone_class(info.tier) : "";
          const is_better = Boolean(
            info && Number.isFinite(info.winRate) && Number.isFinite(self_win_rate) && info.winRate > self_win_rate + 1e-6,
          );
          const tier_html = info ? render_tier_badge(info.tier, "mayhem-cs-tier-sm") : "";
          const rate_text = info ? format_win_rate(info.winRate) : (is_loading ? "…" : "—");
          const up_html = is_better ? '<span class="mayhem-cs-up-mark" aria-label="高于当前英雄">▲</span>' : "";
          const better_class = is_better ? " is-better" : "";
          const better_attr = is_better ? ' data-bench-better="true"' : "";
          const name_html = escape_html(champ_name);

          return `<div class="mayhem-cs-bench-item${better_class}" data-mayhem-cs-bench-item="${champ_id}"${better_attr}>${render_champion_icon(champ_id, champ_name, "small")}<div class="mayhem-cs-bench-meta"><strong class="mayhem-cs-champ-name" data-tooltip="${name_html}" data-tooltip-overflow="self">${name_html}</strong><span class="mayhem-cs-rate-chip">${tier_html}<b class="mayhem-cs-win-rate ${tone}">${escape_html(rate_text)}</b>${up_html}</span></div></div>`;
        }).join("");

        const bench_body = bench_items
          ? `<div class="mayhem-cs-bench-grid">${bench_items}</div>`
          : '<p class="mayhem-cs-empty">备选席暂无英雄</p>';
        const count_badge = context.benchIds.length ? `<span class="mayhem-cs-subcount">${context.benchIds.length}</span>` : "";
        bench_html = `<div class="mayhem-cs-group" data-mayhem-cs-bench><div class="mayhem-cs-group-head"><h4>备选席</h4>${count_badge}</div>${bench_body}</div>`;
      }

      let ally_seq = 0;
      const team_rows = context.teamMembers.map((member) => {
        if (!member.isCurrent) ally_seq += 1;
        const champ_id = member.championId;
        const champ_name = champ_id > 0 ? (member.championName || resolve_champion_name(champ_id, context.data)) : "未选定";
        const info = champ_id > 0 ? champions[String(champ_id)] || null : null;
        const tone = info ? tier_tone_class(info.tier) : "";
        const tier_html = info ? render_tier_badge(info.tier, "mayhem-cs-tier-md") : "";
        const rate_text = champ_id <= 0 ? "—" : (info ? format_win_rate(info.winRate) : (is_loading ? "…" : "—"));
        const role_text = resolve_player_label(member, ally_seq);
        const self_class = member.isCurrent ? " is-self" : "";
        const self_attr = member.isCurrent ? ' data-mayhem-cs-self="true"' : "";
        const role_chip = member.isCurrent
          ? '<span class="mayhem-cs-role-chip is-self">自己</span>'
          : `<span class="mayhem-cs-role-chip">${escape_html(role_text)}</span>`;
        const name_html = escape_html(champ_name);

        return `<div class="mayhem-cs-team-row${self_class}" data-mayhem-cs-team-item="${champ_id}"${self_attr}><div class="mayhem-cs-team-who">${render_champion_icon(champ_id, champ_name, "small")}<div class="mayhem-cs-team-copy"><strong class="mayhem-cs-champ-name">${name_html}</strong>${role_chip}</div></div><span class="mayhem-cs-badge">${tier_html}<b class="mayhem-cs-win-rate ${tone}">${escape_html(rate_text)}</b></span></div>`;
      }).join("");

      const roster_error = is_error && !is_panel_enabled()
        ? '<p class="mayhem-cs-error" data-mayhem-cs-error role="status">选人数据读取失败</p>'
        : "";
      const team_html = `<div class="mayhem-cs-group" data-mayhem-cs-team><div class="mayhem-cs-group-head"><h4>我方阵容</h4><span class="mayhem-cs-subcount">${context.teamMembers.length}</span></div><div class="mayhem-cs-team-list">${team_rows || '<p class="mayhem-cs-empty">等待队友选定英雄</p>'}</div></div>`;

      return `<div class="mayhem-cs-roster" data-mayhem-cs-roster>${roster_error}${bench_html}${team_html}</div>`;
    }

    function render_compact_style_fallback(style) {
      const kind_class = style.kind === "topWinRate" ? "is-top-win-rate" : "is-top-games";
      const label = style.kind === "topWinRate" ? "最高胜率" : "最高场次";
      const name_html = escape_html(style.name || label);
      const win_html = escape_html(format_win_rate(style.winRate));
      return `<article class="mayhem-style-card is-compact ${kind_class}" data-mayhem-style-kind="${escape_html(style.kind)}"><header class="mayhem-style-compact-head"><span class="mayhem-style-badge ${kind_class}">${label}</span><strong class="mayhem-style-name">${name_html}</strong><span class="mayhem-style-compact-win win-rate-value">${win_html}</span></header></article>`;
    }

    function render_panel_section(context, insight_entry) {
      const champions = insight_entry?.data?.champions || {};
      const self_id = context.selfId;
      const self_name = self_id > 0 ? resolve_champion_name(self_id, context.data) : "";
      const self_info = self_id > 0 ? champions[String(self_id)] || null : null;
      const self_tone = self_info ? tier_tone_class(self_info.tier) : "";
      const self_tier_html = self_info ? render_tier_badge(self_info.tier, "mayhem-cs-tier-lg") : "";
      const self_rate_text = self_id > 0 ? (self_info ? format_win_rate(self_info.winRate) : (!insight_entry ? "…" : "—")) : "—";

      const current_body = self_id > 0
        ? `<div class="mayhem-cs-current-row">${render_champion_icon(self_id, self_name, "live")}<div class="mayhem-cs-current-copy"><strong class="mayhem-cs-current-name">${escape_html(self_name)}</strong></div><div class="mayhem-cs-current-metric">${self_tier_html}<b class="mayhem-cs-current-rate ${self_tone}">${escape_html(self_rate_text)}</b></div></div>`
        : '<p class="mayhem-cs-empty">尚未选定英雄</p>';
      const current_block = `<div class="mayhem-cs-block" data-mayhem-cs-current><h4>当前英雄</h4>${current_body}</div>`;

      // 团队强度区块：梯度 + 档位 + 「强于 xx% 的阵容」+ 进度条 + 双人协同（不含五人贡献，不含预估胜率）。
      let team_body = "";
      if (insight_entry?.status === "error") {
        team_body = '<p class="mayhem-cs-error" data-mayhem-cs-error role="status">选人数据读取失败</p>';
      } else if (!insight_entry) {
        team_body = '<p class="mayhem-cs-loading" role="status">正在评估阵容强度…</p>';
      } else if (insight_entry.data?.team) {
        const team = insight_entry.data.team;
        const pct_clamped = Math.max(0, Math.min(100, Number(team.percentile) || 0));
        const pct_round = Math.round(pct_clamped);
        const tone = tier_tone_class(team.tier);
        const tier_html = render_tier_badge(team.tier, "mayhem-cs-tier-lg");
        const duo = team.duo;
        let duo_html = "";
        if (duo && duo.championA > 0 && duo.championB > 0) {
          const name_a = resolve_champion_name(duo.championA, context.data);
          const name_b = resolve_champion_name(duo.championB, context.data);
          const delta_text = format_delta_percent(duo.delta);
          duo_html = `<div class="mayhem-cs-duo" data-mayhem-cs-duo><span class="mayhem-cs-duo-icons">${render_champion_icon(duo.championA, name_a, "small")}${render_champion_icon(duo.championB, name_b, "small")}</span><span class="mayhem-cs-duo-text">双人协同 · ${escape_html(name_a)} + ${escape_html(name_b)}</span><b class="mayhem-cs-duo-delta">${escape_html(delta_text)}</b></div>`;
        }
        team_body = `<div class="mayhem-cs-team-strength"><div class="mayhem-cs-team-strength-main">${tier_html}<div class="mayhem-cs-team-strength-copy"><strong class="mayhem-cs-team-label ${tone}">${escape_html(team.label)}</strong><span class="mayhem-cs-team-pct">强于 <b>${pct_round}%</b> 的阵容</span></div></div><div class="mayhem-cs-meter"><div class="mayhem-cs-meter-track"><span class="mayhem-cs-meter-fill ${tone}" data-bar-width="${pct_clamped.toFixed(1)}" role="progressbar" aria-label="团队强度" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${pct_round}"></span></div><div class="mayhem-cs-meter-scale"><span>弱</span><span>强</span></div></div></div>${duo_html}`;
      } else {
        team_body = '<p class="mayhem-cs-empty">暂无团队强度数据</p>';
      }
      const team_block = `<div class="mayhem-cs-block" data-mayhem-cs-team-strength><h4>团队强度</h4>${team_body}</div>`;

      // 备选席更强提示：仅当 swaps 非空时展示第一项，swaps 为空时不渲染。
      const first_swap = insight_entry?.status === "ready" && Array.isArray(insight_entry.data?.swaps)
        ? insight_entry.data.swaps.find((item) => item && item.championId > 0 && item.championId !== self_id) || null
        : null;
      let swap_block = "";
      if (first_swap) {
        const swap_id = first_swap.championId;
        const swap_name = resolve_champion_name(swap_id, context.data);
        const swap_champ_info = champions[String(swap_id)] || null;
        const swap_tone = swap_champ_info ? tier_tone_class(swap_champ_info.tier) : "";
        const swap_tier_html = swap_champ_info ? render_tier_badge(swap_champ_info.tier, "mayhem-cs-tier-sm") : "";
        const swap_rate_html = swap_champ_info
          ? `<span class="mayhem-cs-swap-stat">${swap_tier_html}<b class="mayhem-cs-win-rate ${swap_tone}">${escape_html(format_win_rate(swap_champ_info.winRate))}</b></span>`
          : "";
        const next_pct = Math.round(Math.max(0, Math.min(100, Number(first_swap.team?.percentile) || 0)));
        const next_tier = normalize_tier(first_swap.team?.tier);
        const next_copy = next_tier ? `${next_tier} · 强于 ${next_pct}%` : `强于 ${next_pct}%`;
        swap_block = `<div class="mayhem-cs-block" data-mayhem-cs-swap><h4>备选席更强</h4><div class="mayhem-cs-swap-card">${render_champion_icon(swap_id, swap_name, "small")}<div class="mayhem-cs-swap-copy"><strong>换 ${escape_html(swap_name)} 阵容更强</strong>${swap_rate_html}</div><span class="mayhem-cs-swap-lift">${escape_html(next_copy)}</span></div></div>`;
      }

      // 海克斯流派：最多 2 个（最高胜率 / 最高场次），复用 T5 渲染。
      let styles_block = "";
      if (self_id > 0) {
        const styles_entry = get_styles_entry(self_id);
        const styles = styles_entry?.status === "ready" && Array.isArray(styles_entry.styles)
          ? styles_entry.styles.slice(0, 2)
          : [];
        if (styles.length > 0) {
          const live_render = get_live_module()?.renderStyleCard;
          const cards_html = styles.map((style) => (
            typeof live_render === "function"
              ? live_render(style, { compact: true })
              : render_compact_style_fallback(style)
          )).join("");
          const auto_note = is_auto_write_enabled()
            ? '<div class="mayhem-cs-auto-write" data-mayhem-cs-auto-write>已开启自动写入商店方案</div>'
            : "";
          styles_block = `<div class="mayhem-cs-block" data-mayhem-cs-styles><h4>海克斯流派</h4><div class="mayhem-cs-styles-list" data-style-count="${styles.length}">${cards_html}</div>${auto_note}</div>`;
        }
      }

      return `<aside class="mayhem-cs-panel" data-mayhem-cs-panel aria-label="当前英雄选人面板">${current_block}${team_block}${swap_block}${styles_block}</aside>`;
    }

    function render(data, target) {
      last_context = { data, target };
      if (!is_hextech_champ_select(data)) return "";

      const show_roster = is_roster_enabled();
      const show_panel = is_panel_enabled();
      if (!show_roster && !show_panel) return "";

      const context = extract_champ_select_context(data, target);
      if (context.queryKey) {
        void ensure_insight(context);
      }
      if (show_panel && context.selfId > 0) {
        void ensure_styles_for_panel(context.selfId);
      }

      const insight_entry = context.queryKey ? insight_cache.get(context.queryKey) || null : null;
      const layout_mode = show_roster && show_panel ? "both" : show_roster ? "roster" : "panel";
      const layout_class = LAYOUT_CLASSES[layout_mode];
      const roster_html = show_roster ? render_roster_section(context, insight_entry) : "";
      const panel_html = show_panel ? render_panel_section(context, insight_entry) : "";

      return `<section class="mayhem-cs-section" data-mayhem-champ-select data-mayhem-cs-layout="${layout_mode}" data-champion-id="${context.selfId}" aria-label="选人洞察"><header class="mayhem-cs-header"><h3>选人洞察</h3></header><div class="mayhem-cs-layout ${layout_class}">${roster_html}${panel_html}</div></section>`;
    }

    // 同时支持 mountChampSelect(data, target) 返回 HTML 与 mountChampSelect(container, data, target) 挂载 DOM。
    function mount_champ_select(first_arg, second_arg, third_arg) {
      if (first_arg && typeof first_arg === "object" && first_arg.nodeType === 1) {
        mounted_container = first_arg;
        const html = render(second_arg, third_arg);
        mounted_container.innerHTML = html;
        apply_metric_bars(mounted_container);
        return html;
      }
      return render(first_arg, second_arg);
    }

    function refresh() {
      notify_update("mayhem-champ-select");
    }

    function on_assist_changed() {
      if (disposed) return;
      const show_roster = is_roster_enabled();
      const show_panel = is_panel_enabled();
      if (!show_roster && !show_panel) {
        abort_in_flight();
        if (mounted_container) mounted_container.innerHTML = "";
        if (root.document?.querySelectorAll) {
          for (const node of root.document.querySelectorAll("[data-mayhem-champ-select]")) {
            node.remove();
          }
        }
      }
      notify_update("mayhem-assist");
    }

    function on_champ_select_lite(event) {
      if (disposed) return;
      const detail = event?.detail;
      if (!detail || !Array.isArray(detail.cells)) return;
      if (last_lite_detail && Number(detail.version || 0) <= Number(last_lite_detail.version || 0)
        && Number(detail.gameId || 0) === Number(last_lite_detail.gameId || 0)) {
        return;
      }
      last_lite_detail = detail;
      const live_data = get_host().state?.live || last_context?.data;
      if (!is_hextech_champ_select(live_data)) return;
      if (!is_roster_enabled() && !is_panel_enabled()) return;
      queueMicrotask(() => {
        if (disposed) return;
        const current_data = get_host().state?.live || last_context?.data;
        if (!is_hextech_champ_select(current_data)) return;
        const next_ctx = extract_champ_select_context(current_data, last_context?.target);
        if (next_ctx.queryKey && next_ctx.queryKey !== active_query_key) {
          notify_update("mayhem-champ-select-lite");
        }
      });
    }

    function dispose() {
      if (disposed) return;
      disposed = true;
      abort_in_flight();
      root.removeEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
      root.removeEventListener?.("deep-legends:champselect-lite", on_champ_select_lite);
    }

    root.addEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
    root.addEventListener?.("deep-legends:champselect-lite", on_champ_select_lite);
    root.addEventListener?.("deep-legends:dispose", dispose, { once: true });

    return {
      render,
      mountChampSelect: mount_champ_select,
      isHextechChampSelect: is_hextech_champ_select,
      refresh,
      ensureInsight: ensure_insight,
      extractContext: extract_champ_select_context,
      applyMetricBars: apply_metric_bars,
      dispose,
    };
  }

  const instance = create_instance(default_root);
  instance.create = create_instance;
  return instance;
});
