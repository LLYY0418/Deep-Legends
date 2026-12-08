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
  const STYLE_RETRY_BACKOFF_MS = 30000;
  const CHAMP_SELECT_MODULE_NAME = "mayhem-champ-select";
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
    let champ_select_flight = null;
    let champ_select_unavailable = false;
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

    function get_styles_state(champion_id) {
      const id = Number(champion_id) || 0;
      if (!Number.isInteger(id) || id <= 0) return null;
      return style_cache.get(id) || null;
    }

    function ensure_styles(champion_id, force_fetch = false) {
      if (!Number.isInteger(champion_id) || champion_id <= 0) return Promise.resolve(null);
      if (!force_fetch && !is_live_styles_enabled()) return Promise.resolve(null);

      const cached = style_cache.get(champion_id);
      if (cached?.status === "ready") return Promise.resolve(cached);
      if (cached?.status === "error" && Date.now() - cached.fetched_at < STYLE_RETRY_BACKOFF_MS) {
        return Promise.resolve(cached);
      }
      if (style_flights.has(champion_id)) return style_flights.get(champion_id);

      const fetch_fn = get_fetch();
      if (typeof fetch_fn !== "function") return Promise.resolve(null);

      let fetch_promise;
      try {
        fetch_promise = Promise.resolve(fetch_fn(`/api/mayhem/styles?championId=${encodeURIComponent(String(champion_id))}`, {
          credentials: "same-origin",
          headers: { Accept: "application/json" },
        }));
      } catch (sync_error) {
        fetch_promise = Promise.reject(sync_error);
      }

      const task = fetch_promise
        .then(async (response) => {
          if (!response || !response.ok) {
            const status_code = Number(response?.status) || 0;
            const error = new Error(`mayhem styles http ${status_code}`);
            error.httpStatus = status_code;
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
          set_cache_entry(champion_id, entry);
          return entry;
        })
        .catch((error) => {
          const entry = {
            status: "error",
            championId: champion_id,
            patch: "",
            styles: [],
            fetched_at: Date.now(),
            error: String(error?.message || "request_failed"),
          };
          set_cache_entry(champion_id, entry);
          root.reportFlowDiagnostic?.("mayhem_styles_client", "failed", {
            endpoint: "mayhem-styles",
            championId: champion_id,
            httpStatus: Number(error?.httpStatus) || 0,
            errorKind: Number(error?.httpStatus) > 0 ? "http" : "network",
          });
          return entry;
        })
        .finally(() => {
          style_flights.delete(champion_id);
        });

      style_flights.set(champion_id, task);
      void task.then((entry) => {
        if (disposed) return;
        const need_live = is_live_styles_enabled();
        const need_panel = force_fetch && is_champ_select_panel_enabled() && last_context?.data?.phase === "ChampSelect";
        if (!need_live && !need_panel) return;
        const active_champion_id = resolve_champion_id(last_context?.data, last_context?.target);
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
      apply_state = {
        scope_key,
        champion_id,
        status: "idle",
        titles: [],
        message: "",
        request_seq: apply_state.request_seq + 1,
      };
    }

    function map_apply_error_message(status_code, body) {
      const code = String(body?.error || "").trim();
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

      if (active_apply_flights.has(scope_key)) return active_apply_flights.get(scope_key);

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

      let fetch_promise;
      try {
        fetch_promise = Promise.resolve(fetch_fn("/api/mayhem/item-sets/apply", {
          method: "POST",
          credentials: "same-origin",
          headers: {
            Accept: "application/json",
            "Content-Type": "application/json",
          },
          body: JSON.stringify(payload_body),
        }));
      } catch (sync_error) {
        fetch_promise = Promise.reject(sync_error);
      }

      const task = fetch_promise
        .then(async (response) => {
          let body = null;
          try {
            body = await response.json();
          } catch (_) {
            body = null;
          }
          if (disposed || apply_state.request_seq !== seq || apply_state.scope_key !== scope_key) {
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
              errorKind: status_code === 409 ? "client_unavailable" : "http",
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
        .catch(() => {
          if (disposed || apply_state.request_seq !== seq || apply_state.scope_key !== scope_key) {
            return null;
          }
          apply_state = {
            ...apply_state,
            status: "error",
            titles: [],
            message: "写入失败：请求异常",
          };
          root.reportFlowDiagnostic?.("mayhem_item_sets_apply", "failed", {
            endpoint: "mayhem-item-sets-apply",
            championId: id,
            httpStatus: 0,
            errorKind: "network",
          });
          return null;
        })
        .finally(() => {
          active_apply_flights.delete(scope_key);
          if (!disposed && apply_state.request_seq === seq && apply_state.scope_key === scope_key) {
            notify_update("mayhem-apply");
          }
        });

      active_apply_flights.set(scope_key, task);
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
      const champ_select_html = render_champ_select_part(data, target);
      if (!is_live_styles_enabled()) return champ_select_html;

      const champion_id = resolve_champion_id(data, target);
      if (champion_id <= 0) return champ_select_html;

      const scope_key = resolve_scope_key(data, champion_id);
      sync_apply_scope(scope_key, champion_id);

      const cached = style_cache.get(champion_id);
      if (!cached || (cached.status === "error" && Date.now() - cached.fetched_at >= STYLE_RETRY_BACKOFF_MS)) {
        void ensure_styles(champion_id);
        return champ_select_html;
      }
      if (cached.status !== "ready" || !cached.styles.length) return champ_select_html;

      const cards_html = cached.styles.map((style) => render_style_card(style)).join("");
      const count_text = `${cached.styles.length} 套流派`;
      const footer_html = render_action_footer(champion_id, cached.styles);
      const styles_html = `<section class="live-augment-recommendations is-hextech mayhem-styles-section" data-mayhem-styles data-champion-id="${champion_id}" aria-label="海克斯流派"><header class="mayhem-styles-header"><h3>海克斯流派</h3><span class="mayhem-styles-count">${escape_html(count_text)}</span></header><div class="mayhem-styles-grid" data-style-count="${cached.styles.length}">${cards_html}</div>${footer_html}</section>`;

      return `${champ_select_html}${styles_html}`;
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

    // C4 预留挂点：T6 启用后从此处按需加载选人洞察样式与脚本，先 CSS 后 JS 避免无样式闪烁。
    async function load_champ_select() {
      if (typeof api.mountChampSelect === "function") return api.mountChampSelect;
      if (champ_select_unavailable) return null;
      const sections = root.deepLegendsSections;
      const loader = sections?.load;
      if (typeof loader !== "function") return null;
      if (!champ_select_flight) {
        champ_select_flight = (async () => {
          if (typeof sections.loadStyle === "function") {
            await sections.loadStyle(CHAMP_SELECT_MODULE_NAME);
          }
          await loader(CHAMP_SELECT_MODULE_NAME);
          return typeof api.mountChampSelect === "function" ? api.mountChampSelect : null;
        })()
          .catch(() => {
            champ_select_unavailable = true;
            return null;
          })
          .finally(() => {
            champ_select_flight = null;
          });
      }
      return champ_select_flight;
    }

    function on_document_click(event) {
      const button = event?.target?.closest?.("[data-mayhem-apply-item-sets]");
      if (!button || button.disabled) return;
      const champion_id = Number(button.getAttribute("data-mayhem-apply-item-sets")) || 0;
      void apply_item_sets(champion_id);
    }

    function on_assist_changed() {
      if (disposed) return;
      notify_update("mayhem-assist");
      // 兜底：当宿主未使用 renderLive 托管 DOM 时，关闭开关立即移除现有区块。
      if (!is_live_styles_enabled() && root.document?.querySelectorAll) {
        for (const section of root.document.querySelectorAll("[data-mayhem-styles]")) {
          section.remove();
        }
      }
      if (!is_champ_select_roster_enabled() && !is_champ_select_panel_enabled() && root.document?.querySelectorAll) {
        for (const section of root.document.querySelectorAll("[data-mayhem-champ-select]")) {
          section.remove();
        }
      }
    }

    function dispose() {
      if (disposed) return;
      disposed = true;
      root.document?.removeEventListener?.("click", on_document_click);
      root.removeEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
    }

    root.document?.addEventListener?.("click", on_document_click);
    root.addEventListener?.("deep-legends:mayhem-assist-changed", on_assist_changed);
    root.addEventListener?.("deep-legends:dispose", dispose, { once: true });

    const api = {
      render,
      mount,
      refresh,
      ensureStyles: ensure_styles,
      getStylesState: get_styles_state,
      renderStyleCard: render_style_card,
      normalizeStyles: normalize_styles,
      formatWinRate: format_win_rate,
      formatGames: format_games,
      escapeHtml: escape_html,
      resolveChampionId: resolve_champion_id,
      applyItemSets: apply_item_sets,
      loadChampSelect: load_champ_select,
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
