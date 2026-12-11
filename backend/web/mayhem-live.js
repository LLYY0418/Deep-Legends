/* R325 T5：对局页「海克斯流派」懒加载模块。
 * 仅在海克斯大乱斗（hextech）模式下由 gameplay.js 通过 section-loader 按需加载，
 * 负责拉取 /api/mayhem/styles 渲染最多两套流派（最高胜率、最高场次），
 * 提供用户点击触发的商店方案写入交互（POST /api/mayhem/item-sets/apply），
 * 并按 C4 预留 T6 选人面板的按需加载挂点。 */
(function (root, factory) {
  "use strict";
  const module_api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = module_api;
  } else {
    root.deepLegendsMayhemLive = module_api;
    root.deepLegendsSections?.register?.("mayhem-live", () => module_api.refresh());
    if (root.deepLegendsGameAutoConfig?.state?.live) {
      queueMicrotask(() => module_api.refresh());
    }
  }
})(typeof window === "undefined" ? globalThis : window, function create_mayhem_live_module(default_root) {
  "use strict";

  const STYLE_CACHE_LIMIT = 32;
  const STYLE_CACHE_TTL_MS = 30 * 60 * 1000;
  const STYLE_RETRY_BACKOFF_MS = 30000;
  const CHAMP_SELECT_RETRY_BACKOFF_MS = 15000;
  const RUNTIME_STATE_TTL_MS = 15000;
  const RUNTIME_STATE_RETRY_BACKOFF_MS = 30000;
  const FETCH_TIMEOUT_MS = 15000;
  const CHAMP_SELECT_MODULE_NAME = "mayhem-champ-select";
  const RUNTIME_ACTIVE_PHASES = new Set(["ChampSelect", "GameStart", "InProgress", "Reconnect"]);
  const HEXTECH_QUEUE_IDS = new Set([2300, 2400, 3270]);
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
  const STYLE_LABELS = Object.freeze({
    topWinRate: "最高胜率",
    topGames: "最高场次",
  });
  const STYLE_KIND_ORDER = Object.freeze({
    topWinRate: 0,
    topGames: 1,
  });

  function create_instance(root) {
    const number_format = new Intl.NumberFormat("zh-CN");
    const style_cache = new Map();
    const style_flights = new Map();
    const active_apply_flights = new Map();
    let last_context = null;
    let mounted_container = null;
    let apply_state = {
      scope_key: "",
      champion_id: 0,
      status: "idle",
      titles: [],
      message: "",
      request_seq: 0,
    };
    let style_cache_epoch = 0;
    let champ_select_flight = null;
    let champ_select_failed_at = 0;
    let last_assist_render_event = null;
    let runtime_state = {
      status: "idle",
      phase: "",
      game_id: 0,
      windowMode: "unknown",
      windowModeRaw: -1,
      exclusiveFullscreen: false,
      recognizerState: "off",
      overlayMode: "log-only",
      fetched_at: 0,
    };
    let runtime_state_flight = null;
    let borderless_state = {
      game_id: 0,
      phase: "",
      status: "idle",
      message: "",
      effectiveNextGame: false,
      fileSkipped: "",
      request_seq: 0,
    };
    let borderless_flight = null;
    let disposed = false;

    function get_host() {
      return root.deepLegendsGameAutoConfig || {};
    }

    function escape_html(value) {
      const host_escape = get_host().escapeHTML || root.deepLegendsRuntime?.escapeHTML;
      if (typeof host_escape === "function") return host_escape(value);
      return String(value ?? "").replace(/[&<>"']/g, (ch) => ({
        "&": "&amp;",
        "<": "&lt;",
        ">": "&gt;",
        '"': "&quot;",
        "'": "&#39;",
      })[ch]);
    }

    function get_fetch() {
      return root.fetch || globalThis.fetch;
    }

    // 统一为前端 fetch 附加超时控制，避免请求无限挂起，并区分超时与网络异常。
    async function fetch_with_timeout(url, options, timeout_ms = FETCH_TIMEOUT_MS) {
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") {
        const error = new Error("fetch_unavailable");
        error.errorKind = "network";
        throw error;
      }
      const ControllerCtor = typeof root.AbortController === "function"
        ? root.AbortController
        : typeof AbortController === "function"
          ? AbortController
          : null;
      const controller = ControllerCtor ? new ControllerCtor() : null;
      let timed_out = false;
      let timer = null;
      if (controller && timeout_ms > 0) {
        const set_timer = root.setTimeout || setTimeout;
        timer = set_timer(() => {
          timed_out = true;
          try {
            controller.abort();
          } catch (_) {
            // 忽略运行环境对 AbortController.abort 的兼容差异。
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

    // 手动兜底移除区块前同步清除宿主面板与根容器的 HTML 缓存标记，防止重开开关切回对局页时被 updateLivePanels/renderLive 跳过恢复。
    function remove_section_and_clear_cache(section) {
      if (!section) return;
      const panel = section.closest?.(".recommendation-panel");
      if (panel) delete panel._livePanelMarkup;
      const live_body = section.closest?.("[data-live-body]");
      const live_root = live_body?.parentElement || get_host().nodes?.liveContent;
      if (live_root) delete live_root._recommendationMarkup;
      section.remove();
    }

    // 读取总开关与子开关；旧环境未挂载 mayhemAssistEnabled 时保持默认显隐策略。
    function is_live_styles_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("liveStyles"));
      }
      return true;
    }

    function is_auto_write_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("autoWriteItemSets"));
      }
      return false;
    }

    function is_champ_select_roster_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("champSelectRoster"));
      }
      return true;
    }

    function is_champ_select_panel_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("champSelectPanel"));
      }
      return true;
    }

    function is_augment_cards_enabled() {
      if (typeof root.mayhemAssistEnabled === "function") {
        return Boolean(root.mayhemAssistEnabled("augmentCards"));
      }
      return false;
    }

    function resolve_champion_id(data, target) {
      const from_target = Number(target?.championId);
      if (Number.isInteger(from_target) && from_target > 0) return from_target;
      const self_player = (Array.isArray(data?.players) ? data.players : []).find((player) => player?.isCurrent);
      const from_self = Number(self_player?.championId) || Number(self_player?.championPickIntent) || 0;
      if (Number.isInteger(from_self) && from_self > 0) return from_self;
      const from_live = Number(data?.currentChampionId) || Number(data?.resolvedChampionId) || 0;
      return Number.isInteger(from_live) && from_live > 0 ? from_live : 0;
    }

    function resolve_scope_key(data, champion_id) {
      const game_id = Number(data?.gameId) || 0;
      return `${game_id}:${champion_id}`;
    }

    function safe_asset_url(raw_url) {
      const text = String(raw_url || "").trim();
      if (!text) return "";
      if (text.startsWith("/") && !text.startsWith("//")) return text;
      if (/^https?:\/\//i.test(text)) return text;
      return "";
    }

    function format_win_rate(raw_rate) {
      const num = Number(raw_rate);
      if (!Number.isFinite(num) || num < 0) return "—";
      const pct = num <= 1 ? num * 100 : num;
      return `${pct.toFixed(1)}%`;
    }

    function format_games(raw_games) {
      const num = Number(raw_games);
      if (!Number.isFinite(num) || num <= 0) return "—";
      if (num >= 100000) return `${(num / 10000).toFixed(0)}万`;
      if (num >= 10000) return `${(num / 10000).toFixed(1)}万`;
      return number_format.format(Math.trunc(num));
    }

    function normalize_item_ids(list) {
      if (!Array.isArray(list)) return [];
      const out = [];
      for (const raw_id of list) {
        const id = Number(raw_id);
        if (Number.isInteger(id) && id > 0) out.push(id);
      }
      return out;
    }

    function normalize_augments(list) {
      if (!Array.isArray(list)) return [];
      const normalized = [];
      for (const item of list) {
        if (!item || typeof item !== "object") continue;
        const id = Number(item.id) || 0;
        const name = String(item.name || "").trim();
        if (!name && id <= 0) continue;
        normalized.push({
          id,
          name: name || `海克斯 ${id}`,
          iconPath: safe_asset_url(item.iconPath),
          core: item.core === true,
        });
      }
      normalized.sort((a, b) => Number(b.core) - Number(a.core));
      return normalized.slice(0, 3);
    }

    // 仅保留 topWinRate 与 topGames 两套有效流派，并固定顺序。
    function normalize_styles(payload) {
      const raw_list = Array.isArray(payload?.styles) ? payload.styles : [];
      const seen_kinds = new Set();
      const styles = [];
      for (const item of raw_list) {
        if (!item || typeof item !== "object") continue;
        const kind = item.kind === "topWinRate" || item.kind === "topGames" ? item.kind : "";
        if (!kind || seen_kinds.has(kind)) continue;
        const augments = normalize_augments(item.augments);
        const name = String(item.name || "").trim() || augments.map((aug) => aug.name).join("+");
        if (!name && !augments.length) continue;
        seen_kinds.add(kind);
        styles.push({
          kind,
          label: STYLE_LABELS[kind],
          name,
          augments,
          winRate: Number(item.winRate),
          games: Math.max(0, Math.trunc(Number(item.games) || 0)),
          coreItems: normalize_item_ids(item.coreItems),
          starterItems: normalize_item_ids(item.starterItems),
          boots: normalize_item_ids(item.boots),
        });
      }
      styles.sort((a, b) => STYLE_KIND_ORDER[a.kind] - STYLE_KIND_ORDER[b.kind]);
      return styles.slice(0, 2);
    }

    function set_cache_entry(champion_id, entry) {
      if (style_cache.has(champion_id)) style_cache.delete(champion_id);
      style_cache.set(champion_id, entry);
      while (style_cache.size > STYLE_CACHE_LIMIT) {
        const oldest_key = style_cache.keys().next().value;
        style_cache.delete(oldest_key);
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
      }
    }

    function is_ready_style_fresh(entry) {
      return Boolean(entry && entry.status === "ready" && Date.now() - Number(entry.fetched_at || 0) < STYLE_CACHE_TTL_MS);
    }

    function get_styles_state(champion_id) {
      const id = Number(champion_id) || 0;
      if (!Number.isInteger(id) || id <= 0) return null;
      const entry = style_cache.get(id) || null;
      if (entry?.status === "ready" && !is_ready_style_fresh(entry)) return null;
      return entry;
    }

    // 供选人右侧卡片同步读取当前英雄的手动写入状态（只读，不触发写入）。
    function get_apply_state(champion_id, data) {
      const id = Number(champion_id) || 0;
      if (!Number.isInteger(id) || id <= 0) return null;
      if (apply_state.champion_id !== id) return null;
      const scope_key = data ? resolve_scope_key(data, id) : "";
      if (scope_key && apply_state.scope_key && apply_state.scope_key !== scope_key) return null;
      if (apply_state.status === "idle" && !apply_state.message) return null;
      return {
        status: apply_state.status,
        titles: apply_state.titles.slice(),
        message: apply_state.message,
      };
    }

    function ensure_styles(champion_id, force_fetch = false) {
      if (!Number.isInteger(champion_id) || champion_id <= 0) return Promise.resolve(null);
      if (!force_fetch && !is_live_styles_enabled()) return Promise.resolve(null);

      const cached = style_cache.get(champion_id);
      if (is_ready_style_fresh(cached)) return Promise.resolve(cached);
      if (cached?.status === "error" && Date.now() - cached.fetched_at < STYLE_RETRY_BACKOFF_MS) {
        return Promise.resolve(cached);
      }
      if (style_flights.has(champion_id)) return style_flights.get(champion_id);

      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      const request_epoch = style_cache_epoch;
      const fetch_promise = fetch_with_timeout(
        `/api/mayhem/styles?championId=${encodeURIComponent(String(champion_id))}`,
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
            const error = new Error(status_code === 401 ? "页面会话已过期，请刷新页面" : `mayhem styles http ${status_code}`);
            error.httpStatus = status_code;
            error.errorKind = status_code === 401 ? "unauthorized" : "http";
            throw error;
          }
          const payload = await response.json();
          const entry = {
            status: "ready",
            championId: champion_id,
            patch: String(payload?.patch || ""),
            styles: normalize_styles(payload),
            fetched_at: Date.now(),
            error: "",
          };
          if (!disposed && request_epoch === style_cache_epoch) {
            set_cache_entry(champion_id, entry);
          }
          return entry;
        })
        .catch((error) => {
          const status_code = Number(error?.httpStatus) || 0;
          const error_kind = error?.errorKind || (error?.isTimeout ? "timeout" : status_code === 401 ? "unauthorized" : status_code > 0 ? "http" : "network");
          const entry = {
            status: "error",
            championId: champion_id,
            patch: "",
            styles: [],
            fetched_at: Date.now(),
            errorKind: error_kind,
            error: status_code === 401 ? "页面会话已过期，请刷新页面" : String(error?.message || "request_failed"),
          };
          if (!disposed && request_epoch === style_cache_epoch) {
            set_cache_entry(champion_id, entry);
          }
          root.reportFlowDiagnostic?.("mayhem_styles_client", "failed", {
            endpoint: "mayhem-styles",
            championId: champion_id,
            httpStatus: status_code,
            errorKind: error_kind,
          });
          return entry;
        })
        .finally(() => {
          if (style_flights.get(champion_id) === task) {
            style_flights.delete(champion_id);
          }
        });

      style_flights.set(champion_id, task);
      void task.then((entry) => {
        if (disposed || request_epoch !== style_cache_epoch) return;
        const active_data = last_context?.data || get_host().state?.live;
        const need_live = is_live_styles_enabled();
        // 直接按当前开关状态判定是否需要刷新选人右侧卡，避免 liveStyles 在途关闭时复用旧请求跳过刷新。
        const need_panel = is_champ_select_panel_enabled() && active_data?.phase === "ChampSelect";
        if (!need_live && !need_panel) return;
        const active_champion_id = resolve_champion_id(active_data, last_context?.target);
        if (active_champion_id > 0 && active_champion_id !== champion_id) return;
        if (entry?.status === "ready" && (entry.styles.length > 0 || need_panel)) {
          notify_update("mayhem-styles");
        }
      });
      return task;
    }

    function lookup_augment_rarity(augment_id, is_core) {
      const state = get_host().state;
      const from_catalog = state?.augmentCatalog?.get?.(augment_id);
      const from_perks = (state?.perks?.augments || []).find((row) => Number(row?.id) === augment_id);
      const raw = String(from_catalog?.rarity || from_perks?.rarity || "")
        .trim()
        .replace(/^k/, "")
        .toLowerCase();
      if (["bronze", "silver", "gold", "prismatic"].includes(raw)) return `is-${raw}`;
      if (raw === "eventchoice" || raw === "event") return "is-event";
      return is_core ? "is-gold" : "is-unknown";
    }

    function render_augment_icon(augment) {
      const name_html = escape_html(augment.name);
      const initial_html = escape_html(augment.name.slice(0, 1) || "海");
      const rarity_class = lookup_augment_rarity(augment.id, augment.core);
      const icon_url = safe_asset_url(augment.iconPath);
      const inner = icon_url
        ? `<span class="game-icon is-large"><span aria-hidden="true">${initial_html}</span><img data-queued-src="${escape_html(icon_url)}" alt="${name_html}" loading="lazy" decoding="async" data-game-image></span>`
        : `<span class="game-icon is-large has-image-error"><span aria-hidden="true">${initial_html}</span></span>`;
      return `<span class="arena-augment-icon ${rarity_class}" tabindex="0" data-tooltip="${name_html}" aria-label="${name_html}">${inner}</span>`;
    }

    function render_item_icon(item_id) {
      const host_render_item = get_host().renderItemIcon;
      if (typeof host_render_item === "function") return host_render_item(item_id);
      const label = `装备 ${item_id}`;
      const label_html = escape_html(label);
      return `<span class="item-option-button" role="img" tabindex="-1" data-item-id="${item_id}" aria-label="${label_html}" data-tooltip="${label_html}"><span class="game-icon is-large"><span aria-hidden="true">${escape_html(String(item_id).slice(-2))}</span></span></span>`;
    }

    function render_route_items(item_ids) {
      if (!item_ids.length) return "";
      const steps = item_ids.map((id, index) => {
        const arrow = index > 0 ? '<span class="route-arrow" aria-hidden="true">›</span>' : "";
        return `<span class="route-step">${arrow}<span class="config-item">${render_item_icon(id)}</span></span>`;
      }).join("");
      return `<div class="mayhem-style-build-group is-core"><span class="mayhem-style-build-label">核心装</span><div class="config-icons mayhem-style-route" data-icon-count="${item_ids.length}">${steps}</div></div>`;
    }

    function render_flat_items(label, modifier, item_ids) {
      if (!item_ids.length) return "";
      const icons = item_ids.map((id) => `<span class="config-item">${render_item_icon(id)}</span>`).join("");
      return `<div class="mayhem-style-build-group ${modifier}"><span class="mayhem-style-build-label">${escape_html(label)}</span><div class="config-icons" data-icon-count="${item_ids.length}">${icons}</div></div>`;
    }

    function render_style_card(style, options) {
      const kind_class = style.kind === "topWinRate" ? "is-top-win-rate" : "is-top-games";
      const name_html = escape_html(style.name);
      const label_html = escape_html(style.label);
      const win_rate_html = escape_html(format_win_rate(style.winRate));
      const games_html = escape_html(format_games(style.games));

      // 选人右侧卡片复用紧凑版海克斯流派：保留标签、组合名、胜率、海克斯图标、核心装与场次。
      if (options?.compact === true) {
        const aug_row_html = style.augments.map((augment, index) => {
          const plus = index > 0 ? '<span class="mayhem-style-compact-plus" aria-hidden="true">+</span>' : "";
          const role_class = augment.core ? "is-core" : "is-pair";
          return `${plus}<span class="mayhem-style-compact-aug ${role_class}" data-augment-id="${augment.id}" data-augment-role="${augment.core ? "core" : "pair"}">${render_augment_icon(augment)}</span>`;
        }).join("");
        const core_icons_html = style.coreItems.slice(0, 3).map((id) => `<span class="config-item">${render_item_icon(id)}</span>`).join("");
        const arrow_html = aug_row_html && core_icons_html ? '<span class="mayhem-style-compact-arrow" aria-hidden="true">→</span>' : "";
        const items_wrap = core_icons_html ? `<span class="mayhem-style-compact-items">${core_icons_html}</span>` : "";
        const games_wrap = `<span class="mayhem-style-compact-games">${games_html}</span>`;
        return `<article class="mayhem-style-card is-compact ${kind_class}" data-mayhem-style-kind="${escape_html(style.kind)}"><header class="mayhem-style-compact-head"><span class="mayhem-style-badge ${kind_class}">${label_html}</span><strong class="mayhem-style-name" data-tooltip="${name_html}" data-tooltip-overflow="self">${name_html}</strong><span class="mayhem-style-compact-win win-rate-value">${win_rate_html}</span></header><div class="mayhem-style-compact-row"><span class="mayhem-style-compact-augs">${aug_row_html}</span>${arrow_html}${items_wrap}${games_wrap}</div></article>`;
      }

      const augments_html = style.augments.map((augment) => {
        const role_class = augment.core ? "is-core" : "is-pair";
        const role_label = augment.core ? "核心" : "搭配";
        const aug_name_html = escape_html(augment.name);
        return `<div class="mayhem-style-augment ${role_class}" data-augment-id="${augment.id}" data-augment-role="${augment.core ? "core" : "pair"}">${render_augment_icon(augment)}<span class="mayhem-style-augment-copy"><strong data-tooltip="${aug_name_html}" data-tooltip-overflow="self">${aug_name_html}</strong><span class="mayhem-style-augment-role ${role_class}">${role_label}</span></span></div>`;
      }).join("");

      const core_html = render_route_items(style.coreItems);
      const starter_html = render_flat_items("起始装", "is-starter", style.starterItems);
      const boots_html = render_flat_items("鞋子", "is-boots", style.boots);
      const sub_build_html = (starter_html || boots_html)
        ? `<div class="mayhem-style-build-sub">${starter_html}${boots_html}</div>`
        : "";
      const build_html = (core_html || sub_build_html)
        ? `<div class="mayhem-style-build">${core_html}${sub_build_html}</div>`
        : "";

      const augments_block = augments_html ? `<div class="mayhem-style-augments">${augments_html}</div>` : "";
      return `<article class="mayhem-style-card ${kind_class}" data-mayhem-style-kind="${escape_html(style.kind)}"><header class="mayhem-style-card-head"><div class="mayhem-style-card-heading"><span class="mayhem-style-badge ${kind_class}">${label_html}</span><strong class="mayhem-style-name" data-tooltip="${name_html}" data-tooltip-overflow="self">${name_html}</strong></div><dl class="mayhem-style-metrics"><div class="is-win"><dt>胜率</dt><dd class="win-rate-value">${win_rate_html}</dd></div><div class="is-games"><dt>场次</dt><dd>${games_html}</dd></div></dl></header><div class="mayhem-style-body">${augments_block}${build_html}</div></article>`;
    }

    function sync_apply_scope(scope_key, champion_id) {
      if (apply_state.scope_key === scope_key && apply_state.champion_id === champion_id) return;
      const next_seq = apply_state.request_seq + 1;
      // 切回仍有在途写盘请求的 scope 时自动恢复为「写入中」并接管其完成反馈，防止按钮回弹或结果静默丢失。
      const existing_flight = active_apply_flights.get(scope_key);
      if (existing_flight) {
        existing_flight.seq = next_seq;
        apply_state = {
          scope_key,
          champion_id,
          status: "writing",
          titles: [],
          message: "正在写入商店方案…",
          request_seq: next_seq,
        };
        return;
      }
      apply_state = {
        scope_key,
        champion_id,
        status: "idle",
        titles: [],
        message: "",
        request_seq: next_seq,
      };
    }

    function map_apply_error_message(status_code, body) {
      const code = String(body?.error || "").trim();
      if (status_code === 401) return "写入失败：页面会话已过期，请刷新页面";
      // 后端校验当前不是海斗对局时返回 409 notMayhem，只给简短错误，不加口径说明。
      if (code === "notMayhem") return "写入失败：当前不是海克斯大乱斗";
      if (status_code === 409 || code === "clientUnavailable") return "写入失败：未连接客户端";
      if (status_code === 400) return "写入失败：参数无效";
      if (status_code === 502) return "写入失败：数据读取失败";
      if (status_code === 500) return "写入失败：保存方案失败";
      return "写入失败：请求异常";
    }

    async function apply_item_sets(champion_id, explicit_kinds) {
      const id = Number(champion_id) || resolve_champion_id(last_context?.data, last_context?.target);
      if (!Number.isInteger(id) || id <= 0) return null;

      const scope_key = resolve_scope_key(last_context?.data, id);
      sync_apply_scope(scope_key, id);

      // 快速切换 A->B->A 后再次点击写入：复用同一 scope_key 的在途写盘请求并重新接管状态反馈，避免无响应。
      const existing_flight = active_apply_flights.get(scope_key);
      if (existing_flight) {
        if (apply_state.status !== "writing" || apply_state.request_seq !== existing_flight.seq) {
          const next_seq = apply_state.request_seq + 1;
          existing_flight.seq = next_seq;
          apply_state = {
            scope_key,
            champion_id: id,
            status: "writing",
            titles: [],
            message: "正在写入商店方案…",
            request_seq: next_seq,
          };
          notify_update("mayhem-apply");
        }
        return existing_flight.promise;
      }

      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") {
        apply_state = {
          ...apply_state,
          status: "error",
          titles: [],
          message: "写入失败：请求异常",
        };
        notify_update("mayhem-apply");
        return null;
      }

      const cached_styles = style_cache.get(id)?.styles || [];
      const kinds = Array.isArray(explicit_kinds) && explicit_kinds.length
        ? explicit_kinds.filter((k) => k === "topWinRate" || k === "topGames")
        : cached_styles.map((style) => style.kind);
      const payload_body = kinds.length ? { championId: id, kinds } : { championId: id };

      const seq = apply_state.request_seq + 1;
      apply_state = {
        scope_key,
        champion_id: id,
        status: "writing",
        titles: [],
        message: "正在写入商店方案…",
        request_seq: seq,
      };
      notify_update("mayhem-apply");

      const flight = { seq, promise: null };
      const fetch_promise = fetch_with_timeout(
        "/api/mayhem/item-sets/apply",
        {
          method: "POST",
          credentials: "same-origin",
          headers: {
            Accept: "application/json",
            "Content-Type": "application/json",
          },
          body: JSON.stringify(payload_body),
        },
        FETCH_TIMEOUT_MS,
      );

      const task = fetch_promise
        .then(async (response) => {
          let body = null;
          try {
            body = await response.json();
          } catch (_) {
            body = null;
          }
          if (disposed || apply_state.request_seq !== flight.seq || apply_state.scope_key !== scope_key) {
            return body;
          }
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            apply_state = {
              ...apply_state,
              status: "error",
              titles: [],
              message: map_apply_error_message(status_code, body),
            };
            root.reportFlowDiagnostic?.("mayhem_item_sets_apply", "failed", {
              endpoint: "mayhem-item-sets-apply",
              championId: id,
              httpStatus: status_code,
              errorKind: status_code === 401
                ? "unauthorized"
                : String(body?.error || "") === "notMayhem"
                  ? "not_mayhem"
                  : status_code === 409
                    ? "client_unavailable"
                    : "http",
            });
            return body;
          }
          const written = Array.isArray(body?.written) ? body.written : [];
          const titles = written.map((row) => String(row?.title || "").trim()).filter(Boolean);
          apply_state = {
            ...apply_state,
            status: "success",
            titles,
            message: titles.length ? `已写入：${titles.join("、")}` : "当前暂无可写入方案",
          };
          return body;
        })
        .catch((error) => {
          if (disposed || apply_state.request_seq !== flight.seq || apply_state.scope_key !== scope_key) {
            return null;
          }
          const is_timeout = Boolean(error?.isTimeout || error?.errorKind === "timeout");
          apply_state = {
            ...apply_state,
            status: "error",
            titles: [],
            message: is_timeout ? "写入失败：请求超时，请重试" : "写入失败：请求异常",
          };
          root.reportFlowDiagnostic?.("mayhem_item_sets_apply", "failed", {
            endpoint: "mayhem-item-sets-apply",
            championId: id,
            httpStatus: 0,
            errorKind: is_timeout ? "timeout" : "network",
          });
          return null;
        })
        .finally(() => {
          if (active_apply_flights.get(scope_key) === flight) {
            active_apply_flights.delete(scope_key);
          }
          if (!disposed && apply_state.request_seq === flight.seq && apply_state.scope_key === scope_key) {
            notify_update("mayhem-apply");
          }
        });

      flight.promise = task;
      active_apply_flights.set(scope_key, flight);
      return task;
    }

    function render_action_footer(champion_id, styles) {
      const is_current_scope = apply_state.champion_id === champion_id;
      const status = is_current_scope ? apply_state.status : "idle";
      const is_writing = status === "writing";
      const status_class = status === "success" ? " is-success" : status === "error" ? " is-error" : status === "writing" ? " is-writing" : "";
      const default_copy = `${styles.length} 套流派方案`;
      const status_text = is_current_scope && apply_state.message ? apply_state.message : default_copy;
      const auto_write_html = is_auto_write_enabled()
        ? '<span class="mayhem-styles-auto-status" data-mayhem-auto-write-status>已开启自动写入</span>'
        : "";
      const button_label = is_writing ? "正在写入…" : "写入商店方案";
      const button_attrs = is_writing ? ' disabled aria-busy="true"' : "";

      return `<footer class="recommendation-action mayhem-styles-action"><div class="mayhem-styles-action-copy"><strong>游戏装备方案</strong><span class="mayhem-styles-status${status_class}" data-mayhem-apply-status="${escape_html(status)}" role="status" aria-live="polite">${escape_html(status_text)}</span>${auto_write_html}</div><div class="mayhem-styles-action-controls"><button class="button button-primary mayhem-apply-item-sets" type="button" data-mayhem-apply-item-sets="${champion_id}"${button_attrs}>${button_label}</button></div></footer>`;
    }

    function is_hextech_classic_label(label) {
      return label.includes("经典模式版") || /(?:aram mayhem|hextech aram).*classic/i.test(label);
    }

    // 严格校验对局数据属于海克斯大乱斗（支持 augmentSource、2300/2400/3270 队列、KIWI/ARAM_MAYHEM，排除经典模式版与所有非海斗模式）。
    function is_hextech_mayhem_live_data(data) {
      if (!data || typeof data !== "object") return false;
      const mode_group = String(data.modeGroup || "").trim().toLowerCase();
      const game_mode = String(data.gameMode || "").trim().toUpperCase();
      const queue_label = String(data.queueLabel || data.queueName || "").trim();
      const augment_source = String(data.augmentSource || "").trim().toLowerCase();
      if (
        mode_group === "hextech-classic"
        || game_mode === "ARAM_MAYHEM_CLASSIC"
        || is_hextech_classic_label(queue_label)
      ) {
        return false;
      }
      const queue_id = Number(data.queueId) || 0;
      const map_id = Number(data.mapId) || 0;
      if (augment_source === "hextech") {
        if (game_mode && NON_HEXTECH_MODES.has(game_mode)) return false;
        if (map_id > 0 && map_id !== 12) return false;
        return true;
      }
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

    function is_runtime_active_phase(data) {
      return Boolean(data && RUNTIME_ACTIVE_PHASES.has(String(data.phase || "")) && is_hextech_mayhem_live_data(data));
    }

    function sync_borderless_scope(data) {
      const next_game_id = Number(data?.gameId) || 0;
      const next_phase = String(data?.phase || "");
      if (borderless_state.game_id !== next_game_id) {
        borderless_state = {
          game_id: next_game_id,
          phase: next_phase,
          status: "idle",
          message: "",
          effectiveNextGame: false,
          fileSkipped: "",
          request_seq: borderless_state.request_seq + 1,
        };
        return true;
      }
      // 选人阶段局外切无边框立即生效（effectiveNextGame=false）后，进入同 gameId 的 InProgress 且非独占全屏时自动收起绿色成功横幅。
      if (
        borderless_state.status === "success"
        && !borderless_state.effectiveNextGame
        && borderless_state.phase === "ChampSelect"
        && next_phase === "InProgress"
        && runtime_state.exclusiveFullscreen !== true
      ) {
        borderless_state = {
          ...borderless_state,
          phase: next_phase,
          status: "idle",
          message: "",
          effectiveNextGame: false,
          fileSkipped: "",
          request_seq: borderless_state.request_seq + 1,
        };
        return true;
      }
      return false;
    }

    // 按需读取 GET /api/mayhem/runtime-state，检测当前是否处于独占全屏；仅在局内卡片开关开启且处于海斗对局阶段时拉取。
    function ensure_runtime_state(data, force = false) {
      if (disposed || !is_augment_cards_enabled() || !is_runtime_active_phase(data)) {
        return Promise.resolve(null);
      }
      const phase = String(data.phase || "");
      const game_id = Number(data.gameId) || 0;
      const now = Date.now();
      const same_scope = runtime_state.phase === phase && runtime_state.game_id === game_id;
      if (!force && same_scope) {
        if (runtime_state.status === "ready" && now - runtime_state.fetched_at < RUNTIME_STATE_TTL_MS) {
          return Promise.resolve(runtime_state);
        }
        if (runtime_state.status === "error" && now - runtime_state.fetched_at < RUNTIME_STATE_RETRY_BACKOFF_MS) {
          return Promise.resolve(runtime_state);
        }
      }
      if (runtime_state_flight) return runtime_state_flight;
      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      const task = fetch_with_timeout(
        "/api/mayhem/runtime-state",
        {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        },
        FETCH_TIMEOUT_MS,
      )
        .then(async (response) => {
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(`mayhem runtime-state http ${status_code}`);
            error.httpStatus = status_code;
            throw error;
          }
          const payload = await response.json();
          const prev_exclusive = runtime_state.exclusiveFullscreen === true;
          const next_exclusive = payload?.exclusiveFullscreen === true;
          const had_stale_error = !next_exclusive && borderless_state.status === "error";
          if (had_stale_error) {
            borderless_state = {
              ...borderless_state,
              status: "idle",
              message: "",
            };
          }
          runtime_state = {
            status: "ready",
            phase,
            game_id,
            windowMode: String(payload?.windowMode || "unknown"),
            windowModeRaw: Number.isFinite(Number(payload?.windowModeRaw)) ? Number(payload.windowModeRaw) : -1,
            exclusiveFullscreen: next_exclusive,
            recognizerState: String(payload?.recognizerState || "off"),
            overlayMode: String(payload?.overlayMode || "log-only"),
            fetched_at: Date.now(),
          };
          const current_live = get_host().state?.live;
          const still_mayhem_active = current_live
            ? is_runtime_active_phase(current_live)
            : is_runtime_active_phase(data);
          if (!disposed && is_augment_cards_enabled() && still_mayhem_active && (prev_exclusive !== next_exclusive || had_stale_error)) {
            notify_update("mayhem-runtime-state");
          }
          return runtime_state;
        })
        .catch(() => {
          runtime_state = {
            ...runtime_state,
            status: "error",
            phase,
            game_id,
            fetched_at: Date.now(),
          };
          return runtime_state;
        })
        .finally(() => {
          if (runtime_state_flight === task) runtime_state_flight = null;
        });

      runtime_state_flight = task;
      return task;
    }

    function map_borderless_error_message(status_code, body) {
      const code = String(body?.error || "").trim();
      if (status_code === 401) return "切换失败：页面会话已过期，请刷新页面";
      if (status_code === 403 || code === "licenseInvalid") return "切换失败：授权已失效";
      if (status_code === 409 || code === "clientUnavailable") return "切换失败：未连接客户端";
      if (status_code === 502) return "切换失败：客户端设置写入失败";
      if (status_code === 400) return "切换失败：请求无效";
      return "切换失败：请求异常";
    }

    function map_borderless_success_message(body) {
      const next_game = body?.effectiveNextGame === true;
      const skipped = String(body?.fileSkipped || "").trim();
      if (next_game && skipped === "read_only") {
        return "已切换为无边框，配置文件为只读，下局生效";
      }
      if (next_game) {
        return "已切换为无边框，下局生效";
      }
      if (skipped === "read_only") {
        return "已切换为无边框，配置文件为只读未同步";
      }
      return "已切换为无边框";
    }

    // 严格仅由用户点击「切换为无边框」按钮触发，不接入任何后台阶段监听或自动调用。
    async function switch_to_borderless() {
      if (disposed) return null;
      if (borderless_flight) return borderless_flight;
      const active_data = last_context?.data || get_host().state?.live;
      sync_borderless_scope(active_data);

      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") {
        borderless_state = {
          ...borderless_state,
          status: "error",
          message: "切换失败：请求异常",
        };
        notify_update("mayhem-borderless");
        return null;
      }

      const seq = borderless_state.request_seq + 1;
      const game_id = borderless_state.game_id;
      const switch_phase = String(active_data?.phase || "");
      borderless_state = {
        game_id,
        phase: switch_phase,
        status: "switching",
        message: "正在切换为无边框…",
        effectiveNextGame: false,
        fileSkipped: "",
        request_seq: seq,
      };
      notify_update("mayhem-borderless");

      const task = fetch_with_timeout(
        "/api/mayhem/window-mode/borderless",
        {
          method: "POST",
          credentials: "same-origin",
          headers: {
            Accept: "application/json",
            "Content-Type": "application/json",
          },
          body: "{}",
        },
        FETCH_TIMEOUT_MS,
      )
        .then(async (response) => {
          let body = null;
          try {
            body = await response.json();
          } catch (_) {
            body = null;
          }
          if (disposed || borderless_state.request_seq !== seq) {
            return body;
          }
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            borderless_state = {
              ...borderless_state,
              status: "error",
              message: map_borderless_error_message(status_code, body),
            };
            root.reportFlowDiagnostic?.("mayhem_window_mode_borderless_client", "failed", {
              endpoint: "mayhem-window-mode-borderless",
              httpStatus: status_code,
              errorKind: status_code === 401 ? "unauthorized" : status_code === 409 ? "client_unavailable" : status_code === 403 ? "license_invalid" : "http",
            });
            return body;
          }
          const effective_next_game = body?.effectiveNextGame === true;
          const file_skipped = String(body?.fileSkipped || "").trim();
          runtime_state = {
            ...runtime_state,
            status: "ready",
            windowMode: String(body?.windowMode || "borderless"),
            windowModeRaw: Number.isFinite(Number(body?.windowModeRaw)) ? Number(body.windowModeRaw) : 2,
            exclusiveFullscreen: false,
            fetched_at: Date.now(),
          };
          borderless_state = {
            ...borderless_state,
            status: "success",
            message: map_borderless_success_message(body),
            effectiveNextGame: effective_next_game,
            fileSkipped: file_skipped,
          };
          return body;
        })
        .catch((error) => {
          if (disposed || borderless_state.request_seq !== seq) {
            return null;
          }
          const is_timeout = Boolean(error?.isTimeout || error?.errorKind === "timeout");
          borderless_state = {
            ...borderless_state,
            status: "error",
            message: is_timeout ? "切换失败：请求超时，请重试" : "切换失败：请求异常",
          };
          root.reportFlowDiagnostic?.("mayhem_window_mode_borderless_client", "failed", {
            endpoint: "mayhem-window-mode-borderless",
            httpStatus: 0,
            errorKind: is_timeout ? "timeout" : "network",
          });
          return null;
        })
        .finally(() => {
          if (borderless_flight === task) borderless_flight = null;
          if (!disposed && borderless_state.request_seq === seq) {
            notify_update("mayhem-borderless");
          }
        });

      borderless_flight = task;
      return task;
    }

    // 独占全屏提示与「切换为无边框」操作条（仅限必要操作提示与错误/结果，不加口径与免责文字）。
    function render_fullscreen_banner(data) {
      if (!is_augment_cards_enabled() || !is_runtime_active_phase(data)) return "";
      sync_borderless_scope(data);
      if (borderless_state.status !== "switching" && borderless_state.status !== "success") {
        void ensure_runtime_state(data);
      }
      const is_exclusive = runtime_state.status === "ready" && runtime_state.exclusiveFullscreen === true;
      const status = borderless_state.status;
      if (!is_exclusive && status === "idle") return "";

      const banner_tone = status === "success" ? " is-success" : status === "error" ? " is-error" : "";
      const is_switching = status === "switching";
      const headline = status === "success" ? borderless_state.message : "当前为独占全屏，叠加窗不可见";
      const sub_copy = status === "error" || status === "switching"
        ? `<span class="mayhem-fullscreen-status${status === "error" ? " is-error" : " is-switching"}" data-mayhem-borderless-status="${escape_html(status)}" role="status" aria-live="polite">${escape_html(borderless_state.message)}</span>`
        : status === "success"
          ? `<span class="mayhem-fullscreen-status is-success" data-mayhem-borderless-status="success" role="status" aria-live="polite">${escape_html(borderless_state.message)}</span>`
          : "";
      const copy_html = status === "success"
        ? `<div class="mayhem-fullscreen-copy"><strong>无边框模式</strong>${sub_copy}</div>`
        : `<div class="mayhem-fullscreen-copy"><strong>${escape_html(headline)}</strong>${sub_copy}</div>`;
      const action_html = status === "success"
        ? ""
        : `<div class="mayhem-fullscreen-controls"><button class="button button-primary mayhem-switch-borderless" type="button" data-mayhem-switch-borderless${is_switching ? ' disabled aria-busy="true"' : ""}>${is_switching ? "切换中…" : "切换为无边框"}</button></div>`;
      return `<section class="mayhem-fullscreen-banner${banner_tone}" data-mayhem-fullscreen-banner data-mayhem-borderless-state="${escape_html(status)}" role="region" aria-label="显示模式提示">${copy_html}${action_html}</section>`;
    }

    function render_champ_select_part(data, target) {
      if (data?.phase !== "ChampSelect") return "";
      if (!is_champ_select_roster_enabled() && !is_champ_select_panel_enabled()) return "";
      if (typeof api.mountChampSelect === "function") {
        return String(api.mountChampSelect(data, target) || "");
      }
      void load_champ_select();
      return "";
    }

    function render(data, target) {
      last_context = { data, target };
      const champion_id = resolve_champion_id(data, target);
      if (champion_id > 0) {
        const scope_key = resolve_scope_key(data, champion_id);
        sync_apply_scope(scope_key, champion_id);
      }
      const fullscreen_html = render_fullscreen_banner(data);
      const champ_select_html = render_champ_select_part(data, target);
      const prefix_html = `${fullscreen_html}${champ_select_html}`;
      if (!is_live_styles_enabled()) return prefix_html;
      if (champion_id <= 0) return prefix_html;

      const cached = style_cache.get(champion_id);
      if (!cached
        || (cached.status === "ready" && !is_ready_style_fresh(cached))
        || (cached.status === "error" && Date.now() - cached.fetched_at >= STYLE_RETRY_BACKOFF_MS)) {
        void ensure_styles(champion_id);
        return prefix_html;
      }
      if (cached.status !== "ready" || !cached.styles.length) return prefix_html;

      const cards_html = cached.styles.map((style) => render_style_card(style)).join("");
      const count_text = `${cached.styles.length} 套流派`;
      const footer_html = render_action_footer(champion_id, cached.styles);
      const styles_html = `<section class="live-augment-recommendations is-hextech mayhem-styles-section" data-mayhem-styles data-champion-id="${champion_id}" aria-label="海克斯流派"><header class="mayhem-styles-header"><h3>海克斯流派</h3><span class="mayhem-styles-count">${escape_html(count_text)}</span></header><div class="mayhem-styles-grid" data-style-count="${cached.styles.length}">${cards_html}</div>${footer_html}</section>`;

      return `${prefix_html}${styles_html}`;
    }

    function mount(container, data, target) {
      mounted_container = container || null;
      const html = render(data, target);
      if (mounted_container) mounted_container.innerHTML = html;
      return html;
    }

    function refresh() {
      notify_update("mayhem-live");
    }

    // C4 预留挂点：T6 启用后从此处按需加载选人洞察样式与脚本，先 CSS 后 JS；失败后按退避间隔重试。
    async function load_champ_select() {
      if (typeof api.mountChampSelect === "function") return api.mountChampSelect;
      if (champ_select_failed_at > 0 && Date.now() - champ_select_failed_at < CHAMP_SELECT_RETRY_BACKOFF_MS) {
        return null;
      }
      const sections = root.deepLegendsSections;
      const loader = sections?.load;
      if (typeof loader !== "function") return null;
      if (!champ_select_flight) {
        champ_select_flight = (async () => {
          if (typeof sections.loadStyle === "function") {
            await sections.loadStyle(CHAMP_SELECT_MODULE_NAME);
          }
          await loader(CHAMP_SELECT_MODULE_NAME);
          if (typeof api.mountChampSelect === "function") {
            champ_select_failed_at = 0;
            return api.mountChampSelect;
          }
          champ_select_failed_at = Date.now();
          return null;
        })()
          .catch((error) => {
            champ_select_failed_at = Date.now();
            root.reportFlowDiagnostic?.("mayhem_champ_select_load", "failed", {
              endpoint: CHAMP_SELECT_MODULE_NAME,
              errorKind: "asset_load",
              message: String(error?.message || "load_failed").slice(0, 120),
            });
            return null;
          })
          .finally(() => {
            champ_select_flight = null;
          });
      }
      return champ_select_flight;
    }

    function on_document_click(event) {
      const borderless_button = event?.target?.closest?.("[data-mayhem-switch-borderless]");
      if (borderless_button && !borderless_button.disabled) {
        void switch_to_borderless();
        return;
      }
      const button = event?.target?.closest?.("[data-mayhem-apply-item-sets]");
      if (!button || button.disabled) return;
      const champion_id = Number(button.getAttribute("data-mayhem-apply-item-sets")) || 0;
      void apply_item_sets(champion_id);
    }

    function on_assist_changed(event) {
      if (disposed) return;
      if (!is_augment_cards_enabled()) {
        runtime_state = {
          ...runtime_state,
          status: "idle",
          exclusiveFullscreen: false,
          fetched_at: 0,
        };
        borderless_state = {
          ...borderless_state,
          status: "idle",
          message: "",
          request_seq: borderless_state.request_seq + 1,
        };
      }
      const host = get_host();
      // 若选人模块已为同一开关切换事件触发过宿主重绘，仅更新独立容器并执行兜底清理，合并为单次 renderLive。
      const handled_by_cs = Boolean(event && root.deepLegendsMayhemChampSelect?.hasHandledAssistEvent?.(event));
      if (!handled_by_cs) {
        if (event && typeof host.renderLive === "function" && host.state?.live) {
          last_assist_render_event = event;
        }
        notify_update("mayhem-assist");
      } else if (mounted_container && last_context) {
        mounted_container.innerHTML = render(last_context.data, last_context.target);
      }
      // 兜底：当宿主处于非 live 页跳过 renderLive 或未使用 renderLive 托管 DOM 时，关闭开关立即移除区块并清空缓存标记。
      if (!is_live_styles_enabled() && root.document?.querySelectorAll) {
        for (const section of root.document.querySelectorAll("[data-mayhem-styles]")) {
          remove_section_and_clear_cache(section);
        }
      }
      if (!is_champ_select_roster_enabled() && !is_champ_select_panel_enabled() && root.document?.querySelectorAll) {
        for (const section of root.document.querySelectorAll("[data-mayhem-champ-select]")) {
          remove_section_and_clear_cache(section);
        }
      }
      if (!is_augment_cards_enabled() && root.document?.querySelectorAll) {
        for (const banner of root.document.querySelectorAll("[data-mayhem-fullscreen-banner]")) {
          remove_section_and_clear_cache(banner);
        }
      }
    }

    function on_gameflow(event) {
      if (disposed) return;
      // 仅读取宿主当前活跃对局，不回退可能滞留上一局海斗的 last_context.data，非海斗模式直接跳过不请求、不重渲染。
      const active_data = get_host().state?.live;
      if (!is_hextech_mayhem_live_data(active_data)) {
        return;
      }
      const event_phase = String(event?.detail?.phase || "").trim();
      const event_game_id = Number(event?.detail?.gameId) || 0;
      const active_game_id = Number(active_data?.gameId) || 0;
      if (event_game_id > 0 && active_game_id > 0 && event_game_id !== active_game_id) {
        return;
      }
      const effective_phase = event_phase || String(active_data?.phase || "");
      if (!RUNTIME_ACTIVE_PHASES.has(effective_phase)) {
        runtime_state.fetched_at = 0;
        return;
      }
      const effective_data = effective_phase === active_data.phase
        ? active_data
        : { ...active_data, phase: effective_phase };
      const scope_reset = sync_borderless_scope(effective_data);
      runtime_state.fetched_at = 0;
      if (scope_reset) {
        notify_update("mayhem-borderless");
      }
      if (is_augment_cards_enabled()) {
        void ensure_runtime_state(effective_data, true);
      }
    }

    // 后端海斗数据版本变更时失效流派缓存，并按需触发重拉刷新。
    function on_mayhem_data_changed() {
      if (disposed) return;
      style_cache_epoch += 1;
      style_cache.clear();
      style_flights.clear();
      const active_data = last_context?.data || get_host().state?.live;
      if (is_live_styles_enabled() || (is_champ_select_panel_enabled() && active_data?.phase === "ChampSelect")) {
        notify_update("mayhem-data-changed");
      }
    }

    function dispose() {
      if (disposed) return;
      disposed = true;
      last_assist_render_event = null;
      root.document?.removeEventListener?.("click", on_document_click);
      root.removeEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
      root.removeEventListener?.("deep-legends:mayhem-data-changed", on_mayhem_data_changed);
      root.removeEventListener?.("deep-legends:gameflow", on_gameflow);
    }

    root.document?.addEventListener?.("click", on_document_click);
    root.addEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
    root.addEventListener?.("deep-legends:mayhem-data-changed", on_mayhem_data_changed);
    root.addEventListener?.("deep-legends:gameflow", on_gameflow);
    root.addEventListener?.("deep-legends:dispose", dispose, { once: true });

    const api = {
      render,
      mount,
      refresh,
      ensureStyles: ensure_styles,
      getStylesState: get_styles_state,
      getApplyState: get_apply_state,
      ensureRuntimeState: ensure_runtime_state,
      getRuntimeState: () => ({ ...runtime_state }),
      isHextechMayhemLive: is_hextech_mayhem_live_data,
      switchToBorderless: switch_to_borderless,
      renderStyleCard: render_style_card,
      normalizeStyles: normalize_styles,
      formatWinRate: format_win_rate,
      formatGames: format_games,
      escapeHtml: escape_html,
      resolveChampionId: resolve_champion_id,
      applyItemSets: apply_item_sets,
      loadChampSelect: load_champ_select,
      hasHandledAssistEvent: (event) => !disposed && Boolean(event && last_assist_render_event === event),
      // C4 约定挂点：由 T6 模块加载完成后写入挂载函数。
      mountChampSelect: null,
      dispose,
    };
    return api;
  }

  const instance = create_instance(default_root);
  instance.create = create_instance;
  return instance;
});
