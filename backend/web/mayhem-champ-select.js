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
  const INSIGHT_CACHE_TTL_MS = 10 * 60 * 1000;
  const STYLE_CACHE_TTL_MS = 30 * 60 * 1000;
  const INSIGHT_RETRY_BACKOFF_MS = 15000;
  const CATALOG_RETRY_BACKOFF_MS = 30000;
  const FETCH_TIMEOUT_MS = 15000;
  const MAX_TEAM_SIZE = 5;
  const MAX_BENCH_SIZE = 10;
  const HEXTECH_QUEUE_IDS = new Set([2300, 2400, 3270]);
  const STYLE_LABELS = Object.freeze({
    topWinRate: "最高胜率",
    topGames: "最高场次",
  });
  const STYLE_KIND_ORDER = Object.freeze({
    topWinRate: 0,
    topGames: 1,
  });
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
    const number_format = new Intl.NumberFormat("zh-CN");
    const insight_cache = new Map();
    const fallback_style_cache = new Map();
    const fallback_style_flights = new Map();
    const data_synced_lite_versions = new WeakMap();
    let local_champion_catalog = null;
    let catalog_flight = null;
    let catalog_failed_at = 0;
    let fallback_style_epoch = 0;
    let active_query_key = "";
    let latest_request_seq = 0;
    let in_flight_key = "";
    let in_flight_promise = null;
    let in_flight_controller = null;
    let last_lite_detail = null;
    let tracked_game_id = 0;
    let last_seen_data = null;
    let last_committed_lite_version = 0;
    let last_context = null;
    let mounted_container = null;
    let last_assist_render_event = null;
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

    function create_abort_controller() {
      if (typeof root.AbortController === "function") return new root.AbortController();
      if (typeof AbortController === "function") return new AbortController();
      return null;
    }

    // 统一为 fetch 附加超时控制；支持外部传入 AbortController 以便区分主动取消与超时。
    async function fetch_with_timeout(url, options, timeout_ms = FETCH_TIMEOUT_MS, external_controller = null) {
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") {
        const error = new Error("fetch_unavailable");
        error.errorKind = "network";
        throw error;
      }
      const controller = external_controller || create_abort_controller();
      let timed_out = false;
      let timer = null;
      if (controller && timeout_ms > 0) {
        const set_timer = root.setTimeout || setTimeout;
        timer = set_timer(() => {
          timed_out = true;
          try {
            controller.abort();
          } catch (_) {
            // 忽略 AbortController 兼容差异。
          }
        }, timeout_ms);
      }
      const next_options = controller ? { ...options, signal: controller.signal } : { ...options };
      try {
        return await Promise.resolve(fetch_fn(url, next_options));
      } catch (error) {
        if (timed_out) {
          const timeout_error = new Error("request_timeout");
          timeout_error.isTimeout = true;
          timeout_error.errorKind = "timeout";
          throw timeout_error;
        }
        throw error;
      } finally {
        if (timer != null) {
          const clear_timer = root.clearTimeout || clearTimeout;
          clear_timer(timer);
        }
      }
    }

    function safe_asset_url(raw_url) {
      const text = String(raw_url || "").trim();
      if (!text) return "";
      if (text.startsWith("/") && !text.startsWith("//")) return text;
      if (/^https?:\/\//i.test(text)) return text;
      return "";
    }

    // 手动兜底移除选人区块前同步清除宿主面板与根容器的缓存标记，避免重开开关后被跳过恢复。
    function remove_section_and_clear_cache(section) {
      if (!section) return;
      const panel = section.closest?.(".recommendation-panel");
      if (panel) delete panel._livePanelMarkup;
      const live_body = section.closest?.("[data-live-body]");
      const live_root = live_body?.parentElement || get_host().nodes?.liveContent;
      if (live_root) delete live_root._recommendationMarkup;
      section.remove();
    }

    function is_cache_entry_fresh(entry, ttl_ms) {
      return Boolean(entry && entry.status === "ready" && Date.now() - Number(entry.fetched_at || 0) < ttl_ms);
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

    function is_live_styles_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("liveStyles"));
      }
      return true;
    }

    function is_hextech_classic_label(label) {
      return label.includes("经典模式版") || /(?:aram mayhem|hextech aram).*classic/i.test(label);
    }

    // 仅海克斯大乱斗选人阶段生效，与后端 resolveGameplayRecommendationMode 口径一致：
    // 排除经典模式版（含 queueLabel），认白名单 [2300,2400,3270] 与 KIWI/ARAM_MAYHEM，无海斗信号默认 false。
    function is_hextech_champ_select(data) {
      if (!data || data.phase !== "ChampSelect") return false;
      const mode_group = String(data.modeGroup || "").trim().toLowerCase();
      const game_mode = String(data.gameMode || "").trim().toUpperCase();
      const queue_label = String(data.queueLabel || "").trim();
      if (mode_group === "hextech-classic" || game_mode === "ARAM_MAYHEM_CLASSIC" || is_hextech_classic_label(queue_label)) {
        return false;
      }
      const queue_id = Number(data.queueId) || 0;
      const map_id = Number(data.mapId) || 0;
      if (HEXTECH_QUEUE_IDS.has(queue_id)) {
        if (game_mode && NON_HEXTECH_MODES.has(game_mode)) return false;
        if (map_id > 0 && map_id !== 12) return false;
        return true;
      }
      if (mode_group === "hextech-aram" || mode_group === "hextech-qualifier") {
        if (game_mode && NON_HEXTECH_MODES.has(game_mode)) return false;
        if (map_id > 0 && map_id !== 12) return false;
        return true;
      }
      if ((game_mode === "KIWI" || game_mode === "ARAM_MAYHEM") && (map_id === 0 || map_id === 12)) {
        return true;
      }
      return false;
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

    function reset_lite_session_state() {
      last_lite_detail = null;
      tracked_game_id = 0;
      last_seen_data = null;
      last_committed_lite_version = 0;
      active_query_key = "";
      abort_in_flight();
    }

    // 根据游戏局号变更同步重置跨局残留的 champselect-lite 状态。
    function sync_session_game_scope(data) {
      const data_game_id = Number(data?.gameId) || 0;
      if (tracked_game_id > 0 && data_game_id !== tracked_game_id) {
        last_lite_detail = null;
        last_seen_data = null;
        last_committed_lite_version = 0;
        active_query_key = "";
        abort_in_flight();
      }
      if (data_game_id > 0) {
        tracked_game_id = data_game_id;
      } else if (tracked_game_id > 0) {
        tracked_game_id = 0;
      }
    }

    function resolve_latest_lite(data) {
      const host_state = get_host().state;
      // 宿主显式清空 state.champSelectLite 时同步置空本地缓存，防止旧局数据在新局 gameId===0 时串入。
      if (host_state && Object.prototype.hasOwnProperty.call(host_state, "champSelectLite") && host_state.champSelectLite == null) {
        last_lite_detail = null;
        return null;
      }
      const host_lite = host_state?.champSelectLite || null;
      const data_game_id = Number(data?.gameId) || 0;
      if (last_lite_detail) {
        const saved_game_id = Number(last_lite_detail.gameId) || 0;
        if (data_game_id > 0 && saved_game_id > 0 && saved_game_id !== data_game_id) {
          last_lite_detail = null;
        }
      }
      const candidates = [host_lite, last_lite_detail].filter((item) => item && typeof item === "object");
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

    // 识别 gameplay.js mergeChampSelectFields 对旧快照做的浅拷贝：仅拷贝 players，C3 数组/对象引用与旧快照一致。
    function is_shallow_merge_of(next_data, prev_data) {
      if (!next_data || !prev_data || next_data === prev_data) return false;
      if (Number(next_data.gameId || 0) !== Number(prev_data.gameId || 0)) return false;
      if (Array.isArray(next_data.benchChampionIds) && next_data.benchChampionIds === prev_data.benchChampionIds) return true;
      if (Array.isArray(next_data.subsetChampionIds) && next_data.subsetChampionIds === prev_data.subsetChampionIds) return true;
      if (next_data.timer && next_data.timer === prev_data.timer) return true;
      if (next_data.capabilities && next_data.capabilities === prev_data.capabilities) return true;
      return false;
    }

    // 按实际收到的 data 对象引用记录其已同步的 champSelectLite 版本，避免 loadLive() 请求前抬高
    // state.liveLiteRequestVersion 或请求失败/中止时错误回退到旧快照的备选席。
    function resolve_data_synced_version(data) {
      if (!data || typeof data !== "object") return 0;
      if (data_synced_lite_versions.has(data)) {
        const known = data_synced_lite_versions.get(data);
        last_seen_data = data;
        return known;
      }
      const host_state = get_host().state;
      let synced_version;
      if (is_shallow_merge_of(data, last_seen_data)) {
        synced_version = data_synced_lite_versions.get(last_seen_data) ?? last_committed_lite_version;
      } else if (host_state?.liveLoading === true && host_state?.liveProgressSnapshot?.live !== data
        && !(last_seen_data && data === host_state?.live && !host_state?.liveProgressSnapshot)) {
        synced_version = last_committed_lite_version;
      } else {
        synced_version = Number(host_state?.liveLiteRequestVersion || 0);
        last_committed_lite_version = synced_version;
      }
      data_synced_lite_versions.set(data, synced_version);
      last_seen_data = data;
      return synced_version;
    }

    function lookup_catalog_entry(champion_id) {
      const id = Number(champion_id) || 0;
      if (id <= 0) return null;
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
          const name = String(hit.nameZh || hit.name || hit.title || "").trim();
          return {
            name,
            imageSource: String(hit.imageSource || "").trim(),
            imagePath: String(hit.imagePath || "").trim(),
          };
        }
      }
      if (local_champion_catalog instanceof Map && local_champion_catalog.has(id)) {
        return local_champion_catalog.get(id);
      }
      return null;
    }

    // 冷启动英雄目录未加载时，单飞拉取现有 /api/champions/catalog，完成后重绘展示真实英雄名与图标。
    function ensure_champion_catalog() {
      if (disposed || local_champion_catalog instanceof Map) {
        return Promise.resolve(local_champion_catalog);
      }
      if (catalog_flight) return catalog_flight;
      if (catalog_failed_at > 0 && Date.now() - catalog_failed_at < CATALOG_RETRY_BACKOFF_MS) {
        return Promise.resolve(null);
      }
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      const task = fetch_with_timeout(
        "/api/champions/catalog",
        {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        },
        FETCH_TIMEOUT_MS,
      )
        .then(async (response) => {
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(`champion catalog http ${status_code}`);
            error.httpStatus = status_code;
            throw error;
          }
          const payload = await response.json();
          const rows = Array.isArray(payload?.champions) ? payload.champions : [];
          if (!rows.length) {
            catalog_failed_at = Date.now();
            return null;
          }
          const next_map = new Map();
          for (const row of rows) {
            const id = Number(row?.id || row?.championId) || 0;
            if (!Number.isInteger(id) || id <= 0) continue;
            const name = String(row.nameZh || row.name || row.title || "").trim();
            if (!name) continue;
            next_map.set(id, {
              name,
              imageSource: String(row.imageSource || "").trim(),
              imagePath: String(row.imagePath || "").trim(),
            });
          }
          if (!next_map.size) {
            catalog_failed_at = Date.now();
            return null;
          }
          local_champion_catalog = next_map;
          catalog_failed_at = 0;
          if (!disposed) {
            const current_data = get_host().state?.live || last_context?.data;
            if (is_hextech_champ_select(current_data) && (is_roster_enabled() || is_panel_enabled())) {
              notify_update("mayhem-champ-select-catalog");
            }
          }
          return local_champion_catalog;
        })
        .catch((error) => {
          catalog_failed_at = Date.now();
          const status_code = Number(error?.httpStatus) || 0;
          root.reportFlowDiagnostic?.("mayhem_champ_select_catalog", "failed", {
            endpoint: "champions-catalog",
            httpStatus: status_code,
            errorKind: error?.isTimeout ? "timeout" : status_code === 401 ? "unauthorized" : status_code > 0 ? "http" : "network",
          });
          return null;
        })
        .finally(() => {
          if (catalog_flight === task) catalog_flight = null;
        });

      catalog_flight = task;
      return task;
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
      const catalog_entry = lookup_catalog_entry(id);
      if (catalog_entry?.name) return catalog_entry.name;
      const host_state = get_host().state;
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
      void ensure_champion_catalog();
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
      sync_session_game_scope(data);
      const lite = resolve_latest_lite(data);
      const data_synced_version = resolve_data_synced_version(data);
      const lite_is_newer = Boolean(lite && Number(lite.version || 0) > data_synced_version);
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
      // 卡片选人模式：benchIds 为空且 subsetChampionIds 非空时，排除 selfId 并截断 ≤10 作为候选池展示并传给 C2 bench。
      const subset_candidates = [];
      const subset_seen = new Set();
      for (const raw of raw_subset) {
        const id = Number(raw);
        if (!Number.isInteger(id) || id <= 0 || id === self_id || subset_seen.has(id)) continue;
        subset_seen.add(id);
        subset_candidates.push(id);
        if (subset_candidates.length >= MAX_BENCH_SIZE) break;
      }
      const use_subset_candidates = bench_ids.length === 0 && subset_candidates.length > 0;
      const candidate_ids = use_subset_candidates ? subset_candidates : bench_ids;
      const candidate_source = use_subset_candidates ? "subset" : "bench";
      const timer = (lite_is_newer && lite?.timer) || data?.timer || lite?.timer || null;

      // 全队未选人但已有候选英雄（卡片选人）时同样生成查询键，仅候选请求照常返回候选英雄自身的层级/胜率。
      const query_key = team_ids.length || candidate_ids.length
        ? `${team_ids.join(",")}|${self_id}|${candidate_ids.join(",")}`
        : "";
      return {
        data,
        target,
        selfId: self_id,
        teamMembers: ally_players,
        teamIds: team_ids,
        benchEnabled: bench_enabled,
        benchIds: bench_ids,
        subsetIds: subset_ids,
        candidateIds: candidate_ids,
        candidateSource: candidate_source,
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
      // 严守数据准确性红线：percentile 缺失时绝不回退 50% 推断值，直接降级返回 null。
      if (!Number.isFinite(percentile) || (!tier && !label)) return null;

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
        percentile,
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
          const raw_rank = Number(row.rank);
          const rank = Number.isInteger(raw_rank) && raw_rank > 0 ? raw_rank : 0;
          if (!tier && (!Number.isFinite(win_rate) || win_rate < 0)) continue;
          champions[String(id)] = {
            tier,
            winRate: Number.isFinite(win_rate) && win_rate >= 0 ? win_rate : NaN,
            games,
            rank,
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

    // 当前查询是否有在途请求：以此区分「等待响应」与「根本没有请求」。
    function is_insight_pending(context) {
      return Boolean(context?.queryKey) && in_flight_key === context.queryKey && Boolean(in_flight_promise);
    }

    function build_insight_url(context) {
      const params = new URLSearchParams();
      if (context.teamIds.length) {
        params.set("team", context.teamIds.join(","));
      }
      params.set("self", String(context.selfId || 0));
      const bench_list = Array.isArray(context.candidateIds) ? context.candidateIds : context.benchIds;
      if (bench_list.length) {
        params.set("bench", bench_list.join(","));
      }
      return `/api/mayhem/champ-select-insight?${params.toString()}`;
    }

    // 请求节流与过期响应丢弃：team/self/bench 未变化不重复请求，变更后旧响应一律丢弃；附超时与 401 区分。
    function ensure_insight(context) {
      const query_key = context?.queryKey || "";
      if (!query_key || (!is_roster_enabled() && !is_panel_enabled())) {
        return Promise.resolve(null);
      }

      const cached = insight_cache.get(query_key);
      if (is_cache_entry_fresh(cached, INSIGHT_CACHE_TTL_MS)) {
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

      const controller = create_abort_controller();
      in_flight_controller = controller;
      const request_started_at = Date.now();

      const fetch_promise = fetch_with_timeout(
        build_insight_url(context),
        {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        },
        FETCH_TIMEOUT_MS,
        controller,
      );

      const task = fetch_promise
        .then(async (response) => {
          if (disposed || seq !== latest_request_seq || query_key !== active_query_key) {
            return null;
          }
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(status_code === 401 ? "页面会话已过期，请刷新页面" : `mayhem champ-select insight http ${status_code}`);
            error.httpStatus = status_code;
            error.errorKind = status_code === 401 ? "unauthorized" : "http";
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
            message: "",
          };
          set_insight_cache(query_key, entry);
          root.reportFlowDiagnostic?.("mayhem_champ_select_client", "complete", {
            httpStatus: Number(response.status) || 200,
            errorKind: "none",
            durationMs: Date.now() - request_started_at,
            itemCount: Object.keys(entry.data.champions).length,
          });
          notify_update("mayhem-champ-select");
          return entry;
        })
        .catch((error) => {
          const is_timeout = Boolean(error?.isTimeout || error?.errorKind === "timeout");
          if (disposed || seq !== latest_request_seq || query_key !== active_query_key || (!is_timeout && error?.name === "AbortError")) {
            return null;
          }
          const status_code = Number(error?.httpStatus) || 0;
          const error_kind = error?.errorKind || (is_timeout ? "timeout" : status_code === 401 ? "unauthorized" : status_code > 0 ? "http" : "network");
          const message = status_code === 401
            ? "页面会话已过期，请刷新页面"
            : is_timeout
              ? "选人数据读取超时"
              : "选人数据读取失败";
          const entry = {
            status: "error",
            queryKey: query_key,
            data: null,
            fetched_at: Date.now(),
            errorKind: error_kind,
            message,
            error: String(error?.message || "request_failed"),
          };
          set_insight_cache(query_key, entry);
          root.reportFlowDiagnostic?.("mayhem_champ_select_client", "failed", {
            httpStatus: status_code,
            errorKind: error_kind,
            durationMs: Date.now() - request_started_at,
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

    // 独立兜底路径归一化流派：按 kind 去重并固定 topWinRate 在前、topGames 在后，规范海克斯与出装字段。
    function normalize_fallback_styles(payload) {
      const live_normalize = get_live_module()?.normalizeStyles;
      if (typeof live_normalize === "function") return live_normalize(payload);
      const raw_list = Array.isArray(payload?.styles) ? payload.styles : [];
      const seen_kinds = new Set();
      const styles = [];
      for (const item of raw_list) {
        if (!item || typeof item !== "object") continue;
        const kind = item.kind === "topWinRate" || item.kind === "topGames" ? item.kind : "";
        if (!kind || seen_kinds.has(kind)) continue;
        const raw_augs = Array.isArray(item.augments) ? item.augments : [];
        const augments = [];
        for (const aug of raw_augs) {
          if (!aug || typeof aug !== "object") continue;
          const id = Number(aug.id) || 0;
          const name = String(aug.name || "").trim();
          if (!name && id <= 0) continue;
          augments.push({
            id,
            name: name || `海克斯 ${id}`,
            iconPath: safe_asset_url(aug.iconPath),
            core: aug.core === true,
          });
        }
        augments.sort((a, b) => Number(b.core) - Number(a.core));
        const normalized_augs = augments.slice(0, 3);
        const name = String(item.name || "").trim() || normalized_augs.map((aug) => aug.name).join("+");
        if (!name && !normalized_augs.length) continue;
        seen_kinds.add(kind);
        styles.push({
          kind,
          label: STYLE_LABELS[kind],
          name,
          augments: normalized_augs,
          winRate: Number(item.winRate),
          games: Math.max(0, Math.trunc(Number(item.games) || 0)),
          coreItems: normalize_positive_id_list(item.coreItems, 6, false),
        });
      }
      styles.sort((a, b) => STYLE_KIND_ORDER[a.kind] - STYLE_KIND_ORDER[b.kind]);
      return styles.slice(0, 2);
    }

    // 优先复用 T5（mayhem-live.js）的流派缓存与拉取去重，避免重复请求 /api/mayhem/styles。
    function get_styles_entry(champion_id) {
      const id = Number(champion_id) || 0;
      if (id <= 0) return null;
      const live_mod = get_live_module();
      if (typeof live_mod?.getStylesState === "function") {
        return live_mod.getStylesState(id);
      }
      const entry = fallback_style_cache.get(id) || null;
      if (entry?.status === "ready" && !is_cache_entry_fresh(entry, STYLE_CACHE_TTL_MS)) return null;
      return entry;
    }

    function ensure_styles_for_panel(champion_id) {
      const id = Number(champion_id) || 0;
      if (id <= 0 || !is_panel_enabled() || !is_live_styles_enabled()) return Promise.resolve(null);
      const live_mod = get_live_module();
      if (typeof live_mod?.ensureStyles === "function") {
        const existing = live_mod.getStylesState?.(id);
        if (existing?.status === "ready") return Promise.resolve(existing);
        return Promise.resolve(live_mod.ensureStyles(id, false)).then((entry) => {
          if (!disposed && is_panel_enabled() && is_live_styles_enabled() && mounted_container && last_context) {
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
      if (is_cache_entry_fresh(cached, STYLE_CACHE_TTL_MS)) return Promise.resolve(cached);
      if (cached?.status === "error" && Date.now() - cached.fetched_at < INSIGHT_RETRY_BACKOFF_MS) {
        return Promise.resolve(cached);
      }
      if (fallback_style_flights.has(id)) return fallback_style_flights.get(id);
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      const request_epoch = fallback_style_epoch;
      const fetch_promise = fetch_with_timeout(
        `/api/mayhem/styles?championId=${encodeURIComponent(String(id))}`,
        {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        },
        FETCH_TIMEOUT_MS,
      );

      const task = fetch_promise
        .then(async (response) => {
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(status_code === 401 ? "页面会话已过期，请刷新页面" : `styles http ${status_code}`);
            error.httpStatus = status_code;
            error.errorKind = status_code === 401 ? "unauthorized" : "http";
            throw error;
          }
          const payload = await response.json();
          const styles = normalize_fallback_styles(payload);
          const entry = { status: "ready", championId: id, styles, fetched_at: Date.now() };
          if (!disposed && request_epoch === fallback_style_epoch) {
            fallback_style_cache.set(id, entry);
          }
          return entry;
        })
        .catch((error) => {
          const status_code = Number(error?.httpStatus) || 0;
          const entry = {
            status: "error",
            championId: id,
            styles: [],
            fetched_at: Date.now(),
            errorKind: error?.errorKind || (error?.isTimeout ? "timeout" : status_code === 401 ? "unauthorized" : status_code > 0 ? "http" : "network"),
          };
          if (!disposed && request_epoch === fallback_style_epoch) {
            fallback_style_cache.set(id, entry);
          }
          return entry;
        })
        .finally(() => {
          if (fallback_style_flights.get(id) === task) {
            fallback_style_flights.delete(id);
          }
        });

      fallback_style_flights.set(id, task);
      void task.then((entry) => {
        if (disposed || request_epoch !== fallback_style_epoch || !is_panel_enabled() || !is_live_styles_enabled() || !last_context) return;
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

    function format_games(raw_games) {
      const live_format = get_live_module()?.formatGames;
      if (typeof live_format === "function") return live_format(raw_games);
      const num = Number(raw_games);
      if (!Number.isFinite(num) || num <= 0) return "—";
      if (num >= 100000) return `${(num / 10000).toFixed(0)}万`;
      if (num >= 10000) return `${(num / 10000).toFixed(1)}万`;
      return number_format.format(Math.trunc(num));
    }

    function format_rank(raw_rank) {
      const rank = Number(raw_rank);
      return Number.isInteger(rank) && rank > 0 ? `#${rank}` : "";
    }

    function resolve_fallback_champion_icon_url(champion_id) {
      const entry = lookup_catalog_entry(champion_id);
      if (entry?.imageSource && entry?.imagePath) {
        return `/api/champion-asset?source=${encodeURIComponent(entry.imageSource)}&path=${encodeURIComponent(entry.imagePath)}`;
      }
      return `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/champion-icons/${champion_id}.png`)}`;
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
      const icon_url = safe_asset_url(resolve_fallback_champion_icon_url(id));
      const img_html = icon_url
        ? `<img data-queued-src="${escape_html(icon_url)}" alt="${escape_html(label)}" loading="lazy" decoding="async" data-game-image>`
        : "";
      return `<span class="game-icon is-${escape_html(size)} is-champion-art" data-champion-icon="${id}"><span aria-hidden="true">${initial}</span>${img_html}</span>`;
    }

    function render_fallback_item_icon(item_id) {
      const host_render_item = get_host().renderItemIcon;
      if (typeof host_render_item === "function") return host_render_item(item_id);
      const label = `装备 ${item_id}`;
      const label_html = escape_html(label);
      const icon_url = `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/items/${item_id}.png`)}`;
      return `<span class="item-option-button" role="img" tabindex="-1" data-item-id="${item_id}" aria-label="${label_html}" data-tooltip="${label_html}"><span class="game-icon is-large"><span aria-hidden="true">${escape_html(String(item_id).slice(-2))}</span><img data-queued-src="${escape_html(icon_url)}" alt="${label_html}" loading="lazy" decoding="async" data-game-image></span></span>`;
    }

    function render_fallback_augment_icon(augment) {
      const name_html = escape_html(augment.name);
      const initial_html = escape_html(augment.name.slice(0, 1) || "海");
      const rarity_class = augment.core ? "is-gold" : "is-unknown";
      const icon_url = safe_asset_url(augment.iconPath);
      const inner = icon_url
        ? `<span class="game-icon is-large"><span aria-hidden="true">${initial_html}</span><img data-queued-src="${escape_html(icon_url)}" alt="${name_html}" loading="lazy" decoding="async" data-game-image></span>`
        : `<span class="game-icon is-large has-image-error"><span aria-hidden="true">${initial_html}</span></span>`;
      return `<span class="arena-augment-icon ${rarity_class}" tabindex="0" data-tooltip="${name_html}" aria-label="${name_html}">${inner}</span>`;
    }

    function render_roster_section(context, insight_entry) {
      const champions = insight_entry?.data?.champions || {};
      const self_info = context.selfId > 0 ? champions[String(context.selfId)] : null;
      const self_win_rate = Number(self_info?.winRate);
      // 仅在请求确实在途时显示加载占位；没有请求（无查询键、无法发请求）时显示「—」，不再永久停在「…」。
      const is_loading = !insight_entry && is_insight_pending(context);
      const is_error = insight_entry?.status === "error";
      const candidates = Array.isArray(context.candidateIds) ? context.candidateIds : context.benchIds;
      const is_subset = context.candidateSource === "subset";

      let bench_html = "";
      if (candidates.length > 0 || context.benchEnabled) {
        const bench_items = candidates.map((champ_id) => {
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
        const count_badge = candidates.length ? `<span class="mayhem-cs-subcount">${candidates.length}</span>` : "";
        const group_title = is_subset ? "可选英雄卡" : "备选席";
        bench_html = `<div class="mayhem-cs-group" data-mayhem-cs-bench data-mayhem-cs-candidate-source="${is_subset ? "subset" : "bench"}"><div class="mayhem-cs-group-head"><h4>${group_title}</h4>${count_badge}</div>${bench_body}</div>`;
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
        const rank_text = info ? format_rank(info.rank) : "";
        const rank_html = rank_text ? `<span class="mayhem-cs-rank" data-mayhem-cs-rank="${info.rank}">${escape_html(rank_text)}</span>` : "";
        const role_text = resolve_player_label(member, ally_seq);
        const self_class = member.isCurrent ? " is-self" : "";
        const self_attr = member.isCurrent ? ' data-mayhem-cs-self="true"' : "";
        const role_chip = member.isCurrent
          ? '<span class="mayhem-cs-role-chip is-self">自己</span>'
          : `<span class="mayhem-cs-role-chip">${escape_html(role_text)}</span>`;
        const name_html = escape_html(champ_name);

        return `<div class="mayhem-cs-team-row${self_class}" data-mayhem-cs-team-item="${champ_id}"${self_attr}><div class="mayhem-cs-team-who">${render_champion_icon(champ_id, champ_name, "small")}<div class="mayhem-cs-team-copy"><strong class="mayhem-cs-champ-name">${name_html}</strong>${role_chip}</div></div><span class="mayhem-cs-badge">${tier_html}<b class="mayhem-cs-win-rate ${tone}">${escape_html(rate_text)}</b>${rank_html}</span></div>`;
      }).join("");

      const error_copy = escape_html(insight_entry?.message || "选人数据读取失败");
      const roster_error = is_error && !is_panel_enabled()
        ? `<p class="mayhem-cs-error" data-mayhem-cs-error role="status">${error_copy}</p>`
        : "";
      const team_html = `<div class="mayhem-cs-group" data-mayhem-cs-team><div class="mayhem-cs-group-head"><h4>我方阵容</h4><span class="mayhem-cs-subcount">${context.teamMembers.length}</span></div><div class="mayhem-cs-team-list">${team_rows || '<p class="mayhem-cs-empty">等待队友选定英雄</p>'}</div></div>`;

      return `<div class="mayhem-cs-roster" data-mayhem-cs-roster>${roster_error}${bench_html}${team_html}</div>`;
    }

    function render_compact_style_fallback(style) {
      const kind_class = style.kind === "topWinRate" ? "is-top-win-rate" : "is-top-games";
      const label = style.kind === "topWinRate" ? "最高胜率" : "最高场次";
      const name_html = escape_html(style.name || label);
      const win_html = escape_html(format_win_rate(style.winRate));
      const augments = Array.isArray(style.augments) ? style.augments.slice(0, 3) : [];
      const aug_row_html = augments.map((augment, index) => {
        const plus = index > 0 ? '<span class="mayhem-style-compact-plus" aria-hidden="true">+</span>' : "";
        const role_class = augment.core ? "is-core" : "is-pair";
        return `${plus}<span class="mayhem-style-compact-aug ${role_class}" data-augment-id="${augment.id}" data-augment-role="${augment.core ? "core" : "pair"}">${render_fallback_augment_icon(augment)}</span>`;
      }).join("");
      const core_items = Array.isArray(style.coreItems) ? style.coreItems.slice(0, 3) : [];
      const core_icons_html = core_items.map((id) => `<span class="config-item">${render_fallback_item_icon(id)}</span>`).join("");
      const arrow_html = aug_row_html && core_icons_html ? '<span class="mayhem-style-compact-arrow" aria-hidden="true">→</span>' : "";
      const items_wrap = core_icons_html ? `<span class="mayhem-style-compact-items">${core_icons_html}</span>` : "";
      const games_html = escape_html(format_games(style.games));
      const compact_row = aug_row_html || items_wrap
        ? `<div class="mayhem-style-compact-row"><span class="mayhem-style-compact-augs">${aug_row_html}</span>${arrow_html}${items_wrap}<span class="mayhem-style-compact-games">${games_html}</span></div>`
        : "";
      return `<article class="mayhem-style-card is-compact ${kind_class}" data-mayhem-style-kind="${escape_html(style.kind)}"><header class="mayhem-style-compact-head"><span class="mayhem-style-badge ${kind_class}">${label}</span><strong class="mayhem-style-name" data-tooltip="${name_html}" data-tooltip-overflow="self">${name_html}</strong><span class="mayhem-style-compact-win win-rate-value">${win_html}</span></header>${compact_row}</article>`;
    }

    function render_panel_section(context, insight_entry) {
      const champions = insight_entry?.data?.champions || {};
      const self_id = context.selfId;
      const self_name = self_id > 0 ? resolve_champion_name(self_id, context.data) : "";
      const self_info = self_id > 0 ? champions[String(self_id)] || null : null;
      const self_tone = self_info ? tier_tone_class(self_info.tier) : "";
      const self_tier_html = self_info ? render_tier_badge(self_info.tier, "mayhem-cs-tier-lg") : "";
      const self_rate_text = self_id > 0 ? (self_info ? format_win_rate(self_info.winRate) : (!insight_entry && is_insight_pending(context) ? "…" : "—")) : "—";
      const self_rank_text = self_info ? format_rank(self_info.rank) : "";
      const self_rank_html = self_rank_text
        ? `<span class="mayhem-cs-rank" data-mayhem-cs-rank="${self_info.rank}">排名 ${escape_html(self_rank_text)}</span>`
        : "";

      const current_body = self_id > 0
        ? `<div class="mayhem-cs-current-row">${render_champion_icon(self_id, self_name, "live")}<div class="mayhem-cs-current-copy"><strong class="mayhem-cs-current-name">${escape_html(self_name)}</strong>${self_rank_html}</div><div class="mayhem-cs-current-metric">${self_tier_html}<b class="mayhem-cs-current-rate ${self_tone}">${escape_html(self_rate_text)}</b></div></div>`
        : '<p class="mayhem-cs-empty">尚未选定英雄</p>';
      const current_block = `<div class="mayhem-cs-block" data-mayhem-cs-current><h4>当前英雄</h4>${current_body}</div>`;

      // 团队强度区块：梯度 + 档位 + 「强于 xx% 的阵容」+ 进度条 + 双人协同（不含五人贡献，不含预估胜率）。
      // 当后端返回 team 为 null（self 无效、我方 5 人任一缺席或任一成员无排行数据）时整块不显示，不加任何解释或提示文字。
      let team_block = "";
      if (insight_entry?.status === "error") {
        const error_copy = escape_html(insight_entry.message || "选人数据读取失败");
        team_block = `<div class="mayhem-cs-block" data-mayhem-cs-team-strength><h4>团队强度</h4><p class="mayhem-cs-error" data-mayhem-cs-error role="status">${error_copy}</p></div>`;
      } else if (!insight_entry) {
        if (context.queryKey && self_id > 0 && context.teamIds.length >= MAX_TEAM_SIZE) {
          team_block = '<div class="mayhem-cs-block" data-mayhem-cs-team-strength><h4>团队强度</h4><p class="mayhem-cs-loading" role="status">正在评估阵容强度…</p></div>';
        }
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
        const team_body = `<div class="mayhem-cs-team-strength"><div class="mayhem-cs-team-strength-main">${tier_html}<div class="mayhem-cs-team-strength-copy"><strong class="mayhem-cs-team-label ${tone}">${escape_html(team.label)}</strong><span class="mayhem-cs-team-pct">强于 <b>${pct_round}%</b> 的阵容</span></div></div><div class="mayhem-cs-meter"><div class="mayhem-cs-meter-track"><span class="mayhem-cs-meter-fill ${tone}" data-bar-width="${pct_clamped.toFixed(1)}" role="progressbar" aria-label="团队强度" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${pct_round}"></span></div><div class="mayhem-cs-meter-scale"><span>弱</span><span>强</span></div></div></div>${duo_html}`;
        team_block = `<div class="mayhem-cs-block" data-mayhem-cs-team-strength><h4>团队强度</h4>${team_body}</div>`;
      }

      // 备选席 / 可选英雄卡更强提示：仅当 swaps 非空时展示第一项，swaps 为空时不渲染。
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
        const swap_title = context.candidateSource === "subset" ? "可选英雄更强" : "备选席更强";
        swap_block = `<div class="mayhem-cs-block" data-mayhem-cs-swap><h4>${swap_title}</h4><div class="mayhem-cs-swap-card">${render_champion_icon(swap_id, swap_name, "small")}<div class="mayhem-cs-swap-copy"><strong>换 ${escape_html(swap_name)} 阵容更强</strong>${swap_rate_html}</div><span class="mayhem-cs-swap-lift">${escape_html(next_copy)}</span></div></div>`;
      }

      // 海克斯流派：受「海克斯流派」开关（liveStyles）控制；开启时展示最多 2 个流派并同步显示写入状态，关闭时不渲染标题与占位。
      let styles_block = "";
      if (self_id > 0 && is_live_styles_enabled()) {
        const styles_entry = get_styles_entry(self_id);
        const styles = styles_entry?.status === "ready" && Array.isArray(styles_entry.styles)
          ? styles_entry.styles.slice(0, 2)
          : [];
        const manual_apply = get_live_module()?.getApplyState?.(self_id, context.data) || null;
        const apply_status_class = manual_apply?.status === "success"
          ? " is-success"
          : manual_apply?.status === "error"
            ? " is-error"
            : manual_apply?.status === "writing"
              ? " is-writing"
              : "";
        const manual_apply_html = manual_apply && manual_apply.status !== "idle" && manual_apply.message
          ? `<div class="mayhem-cs-apply-status${apply_status_class}" data-mayhem-cs-apply-status="${escape_html(manual_apply.status)}" role="status" aria-live="polite">${escape_html(manual_apply.message)}</div>`
          : "";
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
          styles_block = `<div class="mayhem-cs-block" data-mayhem-cs-styles><h4>海克斯流派</h4><div class="mayhem-cs-styles-list" data-style-count="${styles.length}">${cards_html}</div>${manual_apply_html}${auto_note}</div>`;
        } else if (manual_apply_html) {
          styles_block = `<div class="mayhem-cs-block" data-mayhem-cs-styles><h4>海克斯流派</h4>${manual_apply_html}</div>`;
        }
      }

      return `<aside class="mayhem-cs-panel" data-mayhem-cs-panel aria-label="当前英雄选人面板">${current_block}${team_block}${swap_block}${styles_block}</aside>`;
    }

    function render(data, target) {
      last_context = { data, target };
      if (!is_hextech_champ_select(data)) {
        // 离开选人阶段或切到非海斗模式时立即清零上一局 champselect-lite 状态，防新局串入。
        reset_lite_session_state();
        return "";
      }

      const show_roster = is_roster_enabled();
      const show_panel = is_panel_enabled();
      if (!show_roster && !show_panel) return "";

      const context = extract_champ_select_context(data, target);
      if (context.queryKey) {
        void ensure_insight(context);
      }
      if (show_panel && is_live_styles_enabled() && context.selfId > 0) {
        void ensure_styles_for_panel(context.selfId);
      }

      const cached_insight = context.queryKey ? insight_cache.get(context.queryKey) || null : null;
      const insight_entry = cached_insight && (cached_insight.status === "error" || is_cache_entry_fresh(cached_insight, INSIGHT_CACHE_TTL_MS))
        ? cached_insight
        : null;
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

    function on_assist_changed(event) {
      if (disposed) return;
      const show_roster = is_roster_enabled();
      const show_panel = is_panel_enabled();
      if (!show_roster && !show_panel) {
        abort_in_flight();
        if (mounted_container) mounted_container.innerHTML = "";
        if (root.document?.querySelectorAll) {
          for (const node of root.document.querySelectorAll("[data-mayhem-champ-select]")) {
            remove_section_and_clear_cache(node);
          }
        }
      } else if (!is_live_styles_enabled() && root.document?.querySelectorAll) {
        // 兜底：在非对局页关闭海克斯流派开关时，立即移除选人洞察内的流派区并清宿主缓存，防止切回后残留。
        for (const node of root.document.querySelectorAll("[data-mayhem-cs-styles]")) {
          remove_section_and_clear_cache(node);
        }
      }
      // 若 mayhem-live 已挂接本模块并为同一开关切换事件触发过宿主重绘，跳过重复 host.renderLive，仅同步独立挂载容器。
      const live_mod = get_live_module();
      const handled_by_live = Boolean(
        event && live_mod?.mountChampSelect === mount_champ_select && live_mod?.hasHandledAssistEvent?.(event),
      );
      if (handled_by_live) {
        if (mounted_container && last_context) {
          mounted_container.innerHTML = render(last_context.data, last_context.target);
          apply_metric_bars(mounted_container);
        }
        return;
      }
      const host = get_host();
      if (event && typeof host.renderLive === "function" && host.state?.live) {
        last_assist_render_event = event;
      }
      notify_update("mayhem-assist");
    }

    // 后端海斗数据版本变更时失效选人洞察与兜底流派缓存，并按需触发重拉刷新。
    function on_mayhem_data_changed() {
      if (disposed) return;
      fallback_style_epoch += 1;
      insight_cache.clear();
      fallback_style_cache.clear();
      fallback_style_flights.clear();
      active_query_key = "";
      abort_in_flight();
      const current_data = get_host().state?.live || last_context?.data;
      if (is_hextech_champ_select(current_data) && (is_roster_enabled() || is_panel_enabled())) {
        notify_update("mayhem-data-changed");
      }
    }

    // 对局阶段离开选人或切到新对局时清零 champselect-lite 状态，避免上一局数据残留。
    function on_gameflow(event) {
      if (disposed) return;
      const detail = event?.detail;
      if (!detail || typeof detail !== "object") return;
      const phase = String(detail.phase || "");
      const next_game_id = Number(detail.gameId) || 0;
      if ((phase && phase !== "ChampSelect") || (tracked_game_id > 0 && next_game_id > 0 && next_game_id !== tracked_game_id)) {
        reset_lite_session_state();
      }
    }

    function on_champ_select_lite(event) {
      if (disposed) return;
      const detail = event?.detail;
      if (!detail || !Array.isArray(detail.cells)) return;
      const detail_game_id = Number(detail.gameId) || 0;
      const last_game_id = Number(last_lite_detail?.gameId) || 0;
      if (last_lite_detail && detail_game_id === last_game_id
        && Number(detail.version || 0) <= Number(last_lite_detail.version || 0)) {
        return;
      }
      if (last_lite_detail && detail_game_id !== last_game_id) {
        last_committed_lite_version = 0;
        last_seen_data = null;
      }
      last_lite_detail = detail;
      if (detail_game_id > 0) tracked_game_id = detail_game_id;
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
      last_assist_render_event = null;
      abort_in_flight();
      root.removeEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
      root.removeEventListener?.("deep-legends:mayhem-data-changed", on_mayhem_data_changed);
      root.removeEventListener?.("deep-legends:gameflow", on_gameflow);
      root.removeEventListener?.("deep-legends:champselect-lite", on_champ_select_lite);
    }

    root.addEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
    root.addEventListener?.("deep-legends:mayhem-data-changed", on_mayhem_data_changed);
    root.addEventListener?.("deep-legends:gameflow", on_gameflow);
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
      hasHandledAssistEvent: (event) => !disposed && Boolean(event && last_assist_render_event === event),
      dispose,
    };
  }

  const instance = create_instance(default_root);
  instance.create = create_instance;
  return instance;
});
