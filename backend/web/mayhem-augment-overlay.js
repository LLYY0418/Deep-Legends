/* R325 W3 T14：海斗局内海克斯卡片叠加独立脚本（零首屏增量，不进主包）。
 * 通过 desktop/overlay-preload.cjs 暴露的单向只读通道 window.mayhemOverlay.onUpdate(cb) 接收 SSE in-game 快照，
 * 严守 CSP（无内联 style/script）、全点击穿透不抢焦、零业务 fetch、刷新即清旧数据、DPI 安全缩放与文案红线。 */
(function (root, factory) {
  "use strict";
  const api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = api;
  } else {
    root.deepLegendsMayhemAugmentOverlay = api;
    api.mount();
  }
})(typeof window === "undefined" ? globalThis : window, function create_mayhem_augment_overlay(default_root) {
  "use strict";

  // 与 T10 backend/mayhem_recognizer_geometry.go 及 T12 desktop/mayhem-overlay.cjs 对齐的 1080p 基准安全带几何：
  // 单卡 320px、卡间距 49px（比例 49/320 ≈ 0.02565/0.16643），安全带高度 111px（0.103 * 1080）。
  const BASE_CARD_WIDTH = 320;
  const BASE_CARD_GAP = 49;
  const BASE_BAND_HEIGHT = 111;
  // R328 T43：已有识别结果的槽位短暂跌入 loading/unknown 时最多抑制 300ms，避免悬停抖动闪烁。
  const DEFAULT_TRANSIENT_HOLD_MS = 300;
  // T04：任意槽位停留在 loading（识别中）最多 1500ms 后必须落地为「未识别」态，绝不无限识别中。
  const DEFAULT_LOADING_FALLBACK_MS = 1500;
  const MIN_CARDS = 2;
  const MAX_CARDS = 4;
  const DEFAULT_CARDS = 3;
  // 与选人浮层一致：单件装备最多保留 4 个同源图标候选，error 时依次回退，全部失败隐藏图片保留占位。
  const ITEM_ICON_FALLBACK_ATTR = "data-item-icon-fallbacks";
  const MAX_ITEM_SOURCES = 4;

  const BAND_GEOMETRY_RATIOS = Object.freeze({
    cardWidthRef: 0.16643,
    cardGapRef: 0.02565,
    maxGroupWidthRatio: 0.94,
    bandHeightRatio: 0.103,
    aspectRatio: 16 / 9,
  });

  const TIER_ICON_MAP = Object.freeze({
    OP: "op",
    S: "yourgg-s",
    A: "yourgg-a",
    B: "yourgg-b",
    C: "yourgg-c",
    D: "yourgg-d",
  });

  const TIER_CLASS_MAP = Object.freeze({
    OP: "mayhem-ao-tier-op",
    S: "mayhem-ao-tier-s",
    A: "mayhem-ao-tier-a",
    B: "mayhem-ao-tier-b",
    C: "mayhem-ao-tier-c",
    D: "mayhem-ao-tier-d",
  });

  const RARITY_CLASS_MAP = Object.freeze({
    gold: "mayhem-ao-rar-gold",
    prismatic: "mayhem-ao-rar-prismatic",
    silver: "mayhem-ao-rar-silver",
  });

  const COLS_CLASS_MAP = Object.freeze({
    2: "is-cols-2",
    3: "is-cols-3",
    4: "is-cols-4",
  });

  const REC_STAR_SVG = '<svg class="mayhem-ao-rec-star" viewBox="0 0 12 12" aria-hidden="true"><path fill="currentColor" d="M6 .6l1.6 3.4 3.7.4-2.8 2.5.8 3.7L6 8.7 2.7 10.6l.8-3.7L.7 4.4l3.7-.4z"/></svg>';

  function escape_html(value) {
    return String(value ?? "").replace(/[&<>"']/g, (ch) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    })[ch]);
  }

  // 严格校验同源相对路径，拦截外链、协议相对地址及 javascript:/data: 等非法 URL。
  function safe_same_origin_url(raw) {
    const text = String(raw || "").trim();
    if (!text) return "";
    if (text.startsWith("/") && !text.startsWith("//")) return text;
    return "";
  }

  function normalize_tier(raw) {
    const value = String(raw || "").trim().toUpperCase();
    return Object.prototype.hasOwnProperty.call(TIER_ICON_MAP, value) ? value : "";
  }

  function normalize_rarity(raw) {
    const value = String(raw || "").trim().toLowerCase();
    return Object.prototype.hasOwnProperty.call(RARITY_CLASS_MAP, value) ? value : "";
  }

  function normalize_rect(raw) {
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
    const w = Number(raw.w !== undefined ? raw.w : raw.width);
    const h = Number(raw.h !== undefined ? raw.h : raw.height);
    if (!Number.isFinite(w) || !Number.isFinite(h) || w <= 0 || h <= 0) return null;
    return { w, h };
  }

  function resolve_card_count(payload) {
    const raw = Number(payload?.cardCount);
    if (Number.isInteger(raw) && raw >= MIN_CARDS && raw <= MAX_CARDS) {
      return raw;
    }
    if (Array.isArray(payload?.cards)) {
      const len = payload.cards.length;
      if (len >= MIN_CARDS && len <= MAX_CARDS) return len;
    }
    return DEFAULT_CARDS;
  }

  function base_band_width(card_count) {
    return card_count * BASE_CARD_WIDTH + (card_count - 1) * BASE_CARD_GAP;
  }

  // 解析局内卡片子开关：缺失或非布尔 true 时默认关闭，防止未授权字段误显示。
  function resolve_settings(payload) {
    const raw = payload && typeof payload.settings === "object" && payload.settings !== null
      ? payload.settings
      : null;
    return {
      recommendBadge: raw?.recommendBadge === true,
      styleFitHint: raw?.styleFitHint === true,
    };
  }

  function format_win_rate_number(raw_rate) {
    if (raw_rate === null || raw_rate === undefined || raw_rate === "") return "";
    const num = Number(raw_rate);
    if (!Number.isFinite(num) || num <= 0) return "";
    const pct = num <= 1 ? num * 100 : num;
    return pct.toFixed(1);
  }

  function format_delta_value(raw_delta) {
    if (raw_delta === null || raw_delta === undefined || raw_delta === "") return null;
    const num = Number(raw_delta);
    if (!Number.isFinite(num)) return null;
    const pct = Math.abs(num) <= 1 ? num * 100 : num;
    const sign = pct >= 0 ? "+" : "";
    return {
      text: `${sign}${pct.toFixed(1)}`,
      up: pct >= 0,
    };
  }

  function format_pick_rate(raw_pick) {
    if (raw_pick === null || raw_pick === undefined || raw_pick === "") return "—";
    const num = Number(raw_pick);
    if (!Number.isFinite(num) || num <= 0) return "—";
    const pct = num <= 1 ? num * 100 : num;
    return `${pct.toFixed(1)}%`;
  }

  function format_games(raw_games) {
    const num = Number(raw_games);
    if (!Number.isFinite(num) || num <= 0) return "—";
    if (num >= 10000) return `${(num / 10000).toFixed(1)}万`;
    return Math.trunc(num).toLocaleString("en-US");
  }

  function item_icon_url(item_id) {
    const id = Number(item_id);
    if (!Number.isInteger(id) || id <= 0) return "";
    return safe_same_origin_url(`/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/items/${id}.png`)}`);
  }

  function render_tier_badge(tier) {
    const normalized = normalize_tier(tier);
    if (!normalized) {
      return '<span class="mayhem-ao-tb mayhem-ao-tb-placeholder">—</span>';
    }
    const icon = TIER_ICON_MAP[normalized];
    return `<img class="mayhem-ao-tb" src="/tier-icons/${icon}.svg" alt="${normalized}" decoding="async">`;
  }

  // 根据直传 DIP 安全带、视口尺寸或 DPI 比例推算安全带可用 DIP 宽高，避免预建隐藏窗或高 DPI 首帧再探测。
  function resolve_viewport_dip(root, payload, card_count) {
    const direct_overlay_dip = normalize_rect(payload?.overlayRectDip);
    if (direct_overlay_dip) {
      return direct_overlay_dip;
    }

    const win_w = Number(root.innerWidth) || 0;
    const win_h = Number(root.innerHeight) || 0;
    if (win_w > 0 && win_h > 0) {
      return { w: win_w, h: win_h };
    }

    const overlay_phys = normalize_rect(payload?.overlayRect);
    const game_phys = normalize_rect(payload?.gameRect);
    const client_dip = normalize_rect(payload?.clientRectDip);

    // 优先使用直传 dpiScale，其次使用 gameRect/clientRectDip 比值，最后才回退 devicePixelRatio。
    const direct_dpi = Number(payload?.dpiScale);
    let dpi_scale = Number.isFinite(direct_dpi) && direct_dpi > 0 ? direct_dpi : 0;
    if (!dpi_scale && game_phys && client_dip) {
      const derived = game_phys.w / client_dip.w;
      if (Number.isFinite(derived) && derived > 0) {
        dpi_scale = derived;
      }
    }
    if (!dpi_scale) {
      const dpr = Number(root.devicePixelRatio);
      dpi_scale = Number.isFinite(dpr) && dpr > 0 ? dpr : 1;
    }

    if (overlay_phys) {
      return { w: overlay_phys.w / dpi_scale, h: overlay_phys.h / dpi_scale };
    }

    const ref_dip = client_dip || (game_phys ? { w: game_phys.w / dpi_scale, h: game_phys.h / dpi_scale } : null);
    if (ref_dip) {
      const w_ref = ref_dip.h * BAND_GEOMETRY_RATIOS.aspectRatio;
      const raw_total_w = card_count * BAND_GEOMETRY_RATIOS.cardWidthRef * w_ref
        + (card_count - 1) * BAND_GEOMETRY_RATIOS.cardGapRef * w_ref;
      const total_w = Math.min(raw_total_w, BAND_GEOMETRY_RATIOS.maxGroupWidthRatio * ref_dip.w);
      const band_h = BAND_GEOMETRY_RATIOS.bandHeightRatio * ref_dip.h;
      if (total_w > 0 && band_h > 0) {
        return { w: total_w, h: band_h };
      }
    }
    return { w: base_band_width(card_count), h: BASE_BAND_HEIGHT };
  }

  // 按槽位索引 0..card_count-1 对齐卡片列表，防止刷新期间稀疏/乱序导致串槽。
  function align_cards_to_slots(raw_cards, card_count) {
    const slots = new Array(card_count).fill(null);
    if (!Array.isArray(raw_cards)) return slots;
    for (let i = 0; i < raw_cards.length; i += 1) {
      const card = raw_cards[i];
      if (!card || typeof card !== "object") continue;
      const slot_index = Number.isInteger(card.slot) ? card.slot : i;
      if (slot_index >= 0 && slot_index < card_count) {
        slots[slot_index] = card;
      }
    }
    return slots;
  }

  // 判断槽位是否处于瞬时中间态（显式 loading 或 unknown；缺失槽位不纳入抑制）。
  function is_transient_card(card) {
    return Boolean(card) && (card.status === "loading" || card.status === "unknown");
  }

  // 判断槽位是否已有可展示的识别结果（非缺失/loading/unknown 且统计未处于整组加载态）。
  function is_resolved_card(card, stats_ready) {
    if (!card || stats_ready === false || is_transient_card(card)) return false;
    const aug_id = Number(card.augmentId);
    if (Number.isInteger(aug_id) && aug_id > 0) return true;
    return Boolean(format_win_rate_number(card.winRate));
  }

  // 判断卡片是否具备有效统计（有效胜率且场次 > 0），用于抑制期严守 D20（任一槽无统计或 Games==0 整组不出★推荐）。
  function has_valid_recommend_stats(card) {
    if (!card || typeof card !== "object") return false;
    if (!format_win_rate_number(card.winRate)) return false;
    const games = Number(card.games);
    return Number.isFinite(games) && games > 0;
  }

  // 构造同轮上下文键：英雄、轮次、品质或卡数任一变化时视为切换卡组，绝不跨轮保留旧槽抑制状态。
  function build_context_key(payload, card_count, rarity, round_num) {
    const champ_id = Number(payload?.championId) || 0;
    return `${champ_id}|${round_num}|${rarity}|${card_count}`;
  }

  // 生成单个槽位的增量渲染描述（按 D16 有多少数据显示多少，忽略低样本标记字段，无统计以「—」占位）。
  function build_slot_render(card, rarity_cls, round_num, settings, { statsReady, stylesReady }, render_item_icon_fn) {
    const base_cls = `mayhem-ao-chip${rarity_cls ? ` ${rarity_cls}` : ""}`;
    if (!card || card.status === "loading") {
      return {
        card_status: "loading",
        augment_id: "",
        chip_html: `<div class="${base_cls} is-loading"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder"></span><div class="mayhem-ao-wr"><span class="mayhem-ao-sk mayhem-ao-sk-lg"></span><span class="mayhem-ao-sk mayhem-ao-sk-sm"></span></div><span class="mayhem-ao-loading-lbl">识别中</span></div><div class="mayhem-ao-stats"><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div></div></div>`,
      };
    }
    if (card.status === "unknown") {
      return {
        card_status: "unknown",
        augment_id: "",
        chip_html: `<div class="${base_cls} is-unknown"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder">?</span><div class="mayhem-ao-wr"><b class="mayhem-ao-state-title">未识别</b><span class="mayhem-ao-wr-label">等待下一帧重试</span></div></div></div>`,
      };
    }
    const augment_id = String(Number(card.augmentId) || 0);
    if (statsReady === false) {
      return {
        card_status: "pending-stats",
        augment_id,
        chip_html: `<div class="${base_cls} is-loading"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder"></span><div class="mayhem-ao-wr"><span class="mayhem-ao-sk mayhem-ao-sk-lg"></span><span class="mayhem-ao-sk mayhem-ao-sk-sm"></span></div></div></div>`,
      };
    }

    const wr_num = format_win_rate_number(card.winRate);
    const has_win_rate = Boolean(wr_num);
    const tier = normalize_tier(card.tier);
    const tier_cls = TIER_CLASS_MAP[tier] || "";
    const is_best = settings.recommendBadge && card.recommended === true;
    const rec_html = is_best ? `<span class="mayhem-ao-rec" data-overlay-recommended>${REC_STAR_SVG}<span>推荐</span></span>` : "";
    // 仅当后端下发有效分轮号 1..4 时显示分轮口径，否则（如退回全轮表 Round=0）显示总胜率与总排名。
    const has_stage_round = Number.isInteger(round_num) && round_num >= 1 && round_num <= 4;
    const wr_label = has_stage_round ? `第 ${round_num} 轮胜率` : "总胜率";
    const rank_label = has_stage_round ? "本轮排名" : "总排名";
    const wr_val_html = has_win_rate
      ? `<b class="mayhem-ao-wr-val ${tier_cls}">${escape_html(wr_num)}<small class="mayhem-ao-wr-unit">%</small></b>`
      : '<b class="mayhem-ao-wr-val">—</b>';

    const delta_info = format_delta_value(card.deltaWinRate);
    const delta_html = delta_info
      ? `<span class="mayhem-ao-delta ${delta_info.up ? "is-up" : "is-down"}">较均值 ${escape_html(delta_info.text)}</span>`
      : "";

    const pick_text = format_pick_rate(card.pickRate);
    const stage_rank = Number(card.stageRank) || 0;
    const stage_total = Number(card.stageTotal) || 0;
    const rank_html = stage_rank > 0
      ? `#${stage_rank}${stage_total > 0 ? `<span class="mayhem-ao-stat-total">/${stage_total}</span>` : ""}`
      : "—";
    const games_text = format_games(card.games);

    // 仅命中推荐流派时渲染正向流派契合提示；未命中时不渲染否定提示也不留占位。
    let tag_html = "";
    if (settings.styleFitHint && stylesReady !== false) {
      const style_fit = card.styleFit && typeof card.styleFit === "object" ? card.styleFit : null;
      const style_name = String(style_fit?.name || "").trim();
      if (style_name) {
        const core_items = Array.isArray(style_fit.coreItems) ? style_fit.coreItems.slice(0, 2) : [];
        const items_html = core_items.map((raw_id) => render_item_icon_fn(style_fit, raw_id)).filter(Boolean).join("");
        const items_wrap = items_html ? `<span class="mayhem-ao-items">${items_html}</span>` : "";
        tag_html = `<div class="mayhem-ao-tag" data-overlay-style-fit><span class="mayhem-ao-tag-dot"></span><span class="mayhem-ao-tag-text">契合 <b class="mayhem-ao-tag-name">${escape_html(style_name)}</b> 流派</span>${items_wrap}</div>`;
      }
    }

    const best_cls = is_best ? " is-best" : "";
    const wrap_cls = is_best ? "mayhem-ao-wrap has-rec" : "mayhem-ao-wrap";
    // R330 D5：流派标签移出数据框主体，挂在 .mayhem-ao-wrap 左上边缘向上外挂，确保三卡主体等高对齐。
    return {
      card_status: has_win_rate ? "ready" : "no-stats",
      augment_id,
      chip_html: `<div class="${wrap_cls}"><div class="${base_cls}${best_cls}">${rec_html}<div class="mayhem-ao-main">${render_tier_badge(tier)}<div class="mayhem-ao-wr">${wr_val_html}<span class="mayhem-ao-wr-label">${wr_label}</span></div>${delta_html}</div><div class="mayhem-ao-stats"><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">选取率</em><b class="mayhem-ao-stat-val mayhem-ao-stat-pick">${escape_html(pick_text)}</b></div><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">${rank_label}</em><b class="mayhem-ao-stat-val mayhem-ao-stat-rank">${rank_html}</b></div><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">场次</em><b class="mayhem-ao-stat-val mayhem-ao-stat-games">${escape_html(games_text)}</b></div></div></div>${tag_html}</div>`,
    };
  }

  function serialize_slot_markup(slot_index, render_info) {
    const aug_attr = render_info.augment_id !== "" ? ` data-augment-id="${render_info.augment_id}"` : "";
    return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="${render_info.card_status}"${aug_attr}>${render_info.chip_html}</div>`;
  }

  function create_instance(root, options = {}) {
    const set_timeout_fn = typeof options.setTimeoutFn === "function"
      ? options.setTimeoutFn
      : (fn, delay) => (typeof root?.setTimeout === "function" ? root.setTimeout(fn, delay) : setTimeout(fn, delay));
    const clear_timeout_fn = typeof options.clearTimeoutFn === "function"
      ? options.clearTimeoutFn
      : (id) => (typeof root?.clearTimeout === "function" ? root.clearTimeout(id) : clearTimeout(id));
    const raw_hold_ms = options.transientHoldMs;
    const transient_hold_ms = raw_hold_ms !== undefined && Number.isFinite(Number(raw_hold_ms)) && Number(raw_hold_ms) >= 0
      ? Number(raw_hold_ms)
      : DEFAULT_TRANSIENT_HOLD_MS;
    const raw_loading_fallback_ms = options.loadingFallbackMs;
    const loading_fallback_ms = raw_loading_fallback_ms !== undefined && Number.isFinite(Number(raw_loading_fallback_ms)) && Number(raw_loading_fallback_ms) >= 0
      ? Number(raw_loading_fallback_ms)
      : DEFAULT_LOADING_FALLBACK_MS;

    let stage_el = null;
    let band_el = null;
    let slot_els = [];
    let rendered_slots = [];
    const held_slots = new Map();
    const expired_hold_slots = new Set();
    const loading_timers = new Map();
    const loading_started_at = new Map();
    const loading_timed_out_slots = new Set();
    const now_ms_fn = typeof options.nowFn === "function" ? options.nowFn : () => Date.now();
    let active_context_key = "";
    let active_cols_cls = "";
    let last_scale_str = "";
    let last_markup = "";
    let unsubscribe = null;
    let latest_payload = null;
    let resize_bound = false;
    let disposed = false;
    // 实例私有的失败装备图标集合，避免同一叠加窗生命周期内重复请求已失败地址，dispose() 时清空。
    const failed_icon_urls = new Set();

    function resolve_item_icon(style_fit, raw_id) {
      const id = Number(raw_id);
      if (!Number.isInteger(id) || id <= 0) return null;
      const entry = Array.isArray(style_fit?.itemIcons)
        ? style_fit.itemIcons.find((item) => Number(item?.id) === id) || null
        : null;
      const sources = [];
      if (entry) {
        const candidates = Array.isArray(entry.sources) ? entry.sources : [];
        for (const raw of candidates) {
          const safe = safe_same_origin_url(raw);
          if (!safe || failed_icon_urls.has(safe) || sources.includes(safe)) continue;
          sources.push(safe);
          if (sources.length >= MAX_ITEM_SOURCES) break;
        }
      } else if (id < 10000) {
        // 普通 4 位数装备在无 itemIcons 字段时沿用既有代理路径，保持向后兼容。
        const fallback_url = item_icon_url(id);
        if (fallback_url && !failed_icon_urls.has(fallback_url)) {
          sources.push(fallback_url);
        }
      }
      return { id, name: String(entry?.name || "").trim(), sources };
    }

    // 装备图标：有候选时渲染 <img> 并附带剩余候选列表，无候选时直接渲染等宽占位，不出现破图。
    function render_item_icon(style_fit, raw_id) {
      const resolved = resolve_item_icon(style_fit, raw_id);
      if (!resolved) return "";
      const label = escape_html(resolved.name || String(resolved.id));
      if (!resolved.sources.length) {
        return `<span class="mayhem-ao-item is-missing" data-item-id="${resolved.id}" title="${label}"></span>`;
      }
      const [first, ...rest] = resolved.sources;
      const fallback_attr = ` ${ITEM_ICON_FALLBACK_ATTR}="${escape_html(JSON.stringify(rest))}"`;
      return `<span class="mayhem-ao-item" data-item-id="${resolved.id}" title="${label}"><img src="${escape_html(first)}" alt="${escape_html(String(resolved.id))}"${fallback_attr} decoding="async"></span>`;
    }

    // 图标加载失败：记录失败地址并切换到下一个候选；候选耗尽后隐藏 <img>、给容器加 is-missing 占位。
    function handle_item_icon_error(event) {
      if (disposed) return;
      const img = event?.target;
      if (!img || typeof img.getAttribute !== "function") return;
      const failed = img.getAttribute("src");
      if (failed) failed_icon_urls.add(failed);
      let rest = [];
      try {
        const parsed = JSON.parse(img.getAttribute(ITEM_ICON_FALLBACK_ATTR) || "[]");
        if (Array.isArray(parsed)) {
          rest = parsed.map(safe_same_origin_url).filter((url) => url && !failed_icon_urls.has(url));
        }
      } catch (_) {
        rest = [];
      }
      const next = rest.shift();
      if (next) {
        img.setAttribute(ITEM_ICON_FALLBACK_ATTR, JSON.stringify(rest));
        img.setAttribute("src", next);
        return;
      }
      img.hidden = true;
      img.removeAttribute("src");
      img.parentElement?.classList?.add("is-missing");
    }

    // error 事件不冒泡，挂载后逐个 <img> 绑定回退监听（严守 CSP，不使用内联 onerror）。
    function bind_item_icon_fallbacks(container) {
      if (!container?.querySelectorAll) return;
      for (const img of container.querySelectorAll(`img[${ITEM_ICON_FALLBACK_ATTR}]`)) {
        img.addEventListener("error", handle_item_icon_error);
        if (img.complete === true && img.naturalWidth === 0 && img.getAttribute("src")) {
          handle_item_icon_error({ target: img });
        }
      }
    }

    function resolve_stage() {
      if (stage_el && stage_el.isConnected) return stage_el;
      stage_el = root.document?.getElementById?.("mayhem-augment-overlay-stage") || null;
      return stage_el;
    }

    function cancel_slot_hold(slot_index) {
      const entry = held_slots.get(slot_index);
      if (!entry) return;
      held_slots.delete(slot_index);
      if (entry.timer !== null) {
        clear_timeout_fn(entry.timer);
      }
    }

    function cancel_slot_loading_timer(slot_index) {
      const timer = loading_timers.get(slot_index);
      if (timer !== undefined) {
        loading_timers.delete(slot_index);
        clear_timeout_fn(timer);
      }
      loading_started_at.delete(slot_index);
      loading_timed_out_slots.delete(slot_index);
    }

    function clear_all_loading_timers() {
      for (const timer of loading_timers.values()) {
        clear_timeout_fn(timer);
      }
      loading_timers.clear();
      loading_started_at.clear();
      loading_timed_out_slots.clear();
    }

    function clear_all_holds() {
      for (const entry of held_slots.values()) {
        if (entry.timer !== null) {
          clear_timeout_fn(entry.timer);
        }
      }
      held_slots.clear();
      expired_hold_slots.clear();
    }

    function reset_dom_cache() {
      band_el = null;
      slot_els = [];
      rendered_slots = [];
      active_context_key = "";
      active_cols_cls = "";
      last_scale_str = "";
      last_markup = "";
    }

    function update_scale(stage, payload, card_count) {
      if (!stage?.style?.setProperty) return 1;
      const dip = resolve_viewport_dip(root, payload, card_count);
      const target_w = base_band_width(card_count);
      const raw_scale = Math.min(dip.w / target_w, dip.h / BASE_BAND_HEIGHT);
      const scale = Number.isFinite(raw_scale) && raw_scale > 0 ? raw_scale : 1;
      const scale_str = String(scale);
      if (scale_str !== last_scale_str) {
        stage.style.setProperty("--ao-scale", scale_str);
        last_scale_str = scale_str;
      }
      return scale;
    }

    function clear_stage() {
      clear_all_holds();
      clear_all_loading_timers();
      reset_dom_cache();
      const stage = resolve_stage();
      if (!stage) return;
      if (stage.innerHTML !== "") stage.innerHTML = "";
      if (stage.hidden !== true) stage.hidden = true;
      if (stage.dataset.round !== undefined) delete stage.dataset.round;
      if (stage.dataset.rarity !== undefined) delete stage.dataset.rarity;
      if (stage.dataset.cardCount !== undefined) delete stage.dataset.cardCount;
    }

    function apply_slot_patch(slot_el, next_render) {
      if (slot_el.dataset.cardStatus !== next_render.card_status) {
        slot_el.dataset.cardStatus = next_render.card_status;
      }
      if (next_render.augment_id !== "") {
        if (slot_el.dataset.augmentId !== next_render.augment_id) {
          slot_el.dataset.augmentId = next_render.augment_id;
        }
      } else if (slot_el.dataset.augmentId !== undefined) {
        delete slot_el.dataset.augmentId;
      }
      slot_el.innerHTML = next_render.chip_html;
      bind_item_icon_fallbacks(slot_el);
    }

    function apply_render(payload) {
      const stage = resolve_stage();
      if (!stage || disposed) return "";
      if (
        !payload
        || typeof payload !== "object"
        || payload.type !== "in-game"
        || payload.visible !== true
        || payload.foreground === false
      ) {
        clear_stage();
        return "";
      }

      const card_count = resolve_card_count(payload);
      const aligned = align_cards_to_slots(payload.cards, card_count);
      const has_any_card = aligned.some(Boolean);
      if (!has_any_card) {
        clear_stage();
        return "";
      }

      const settings = resolve_settings(payload);
      const rarity = normalize_rarity(payload.rarity);
      const rarity_cls = RARITY_CLASS_MAP[rarity] || "";
      const round_num = Number(payload.round) || 0;
      const cols_cls = COLS_CLASS_MAP[card_count] || COLS_CLASS_MAP[DEFAULT_CARDS];
      const context_key = build_context_key(payload, card_count, rarity, round_num);
      const context_changed = active_context_key !== "" && active_context_key !== context_key;

      // 若外部意外移除了已挂载的带容器，重置缓存重新创建。
      if (band_el && (!band_el.isConnected || band_el.parentNode !== stage)) {
        reset_dom_cache();
      }

      // 全槽均跌入 loading/unknown（无任一槽保持已识别结果）时属于界面切走或全盘刷新，跳过 300ms 抑制直接提交。
      const all_slots_transient = aligned.every((card) => !card || is_transient_card(card));

      // 切轮/换卡数/换品质/整组统计未就绪/全槽同时跌入中间态时立刻解除所有中间态抑制，绝不跨轮或切走后滞留旧卡。
      if (context_changed || payload.statsReady === false || all_slots_transient) {
        clear_all_holds();
      }
      if (context_changed || all_slots_transient) {
        clear_all_loading_timers();
      }

      // 按槽解析有效展示卡：已有识别结果跌入 loading/unknown 时最多抑制 transient_hold_ms（默认 300ms）。
      const can_hold = !context_changed && payload.statsReady !== false && !all_slots_transient && transient_hold_ms > 0;
      const effective_cards = new Array(card_count);
      for (let index = 0; index < card_count; index += 1) {
        const incoming = aligned[index];
        const prev_rendered = rendered_slots[index] || null;
        const existing_hold = held_slots.get(index) || null;

        if (is_transient_card(incoming)) {
          if (can_hold && existing_hold) {
            // 抑制期内继续收到中间态，沿用既有计时器而不顺延，保证超时必提交真实中间态。
            effective_cards[index] = existing_hold.card;
            continue;
          }
          if (
            can_hold
            && !expired_hold_slots.has(index)
            && prev_rendered
            && is_resolved_card(prev_rendered.card, prev_rendered.stats_ready)
          ) {
            const held_card = prev_rendered.card;
            const entry = { card: held_card, timer: null };
            entry.timer = set_timeout_fn(() => {
              if (disposed || held_slots.get(index) !== entry) return;
              held_slots.delete(index);
              expired_hold_slots.add(index);
              try {
                if (latest_payload) apply_render(latest_payload);
              } finally {
                expired_hold_slots.delete(index);
              }
            }, transient_hold_ms);
            held_slots.set(index, entry);
            effective_cards[index] = held_card;
            continue;
          }
          cancel_slot_hold(index);
          effective_cards[index] = incoming;
        } else {
          // 有效结果到达（恢复原卡或重随出新卡）：立即解除该槽抑制并应用新状态。
          cancel_slot_hold(index);
          effective_cards[index] = incoming;
        }
      }

      // T04 loading 落地兜底：在部分槽已出结果（!all_slots_transient）时，任意槽位实际处于 loading（识别中）
      // 超过 loading_fallback_ms（默认 1500ms）后自动落地为现有「未识别」态，绝不无限停留在「识别中」。
      const now_ms = now_ms_fn();
      for (let index = 0; index < card_count; index += 1) {
        const eff_card = effective_cards[index];
        const is_loading = !eff_card || eff_card.status === "loading";
        if (is_loading && !all_slots_transient && payload.statsReady !== false && loading_fallback_ms > 0) {
          if (!loading_started_at.has(index)) {
            loading_started_at.set(index, now_ms);
          }
          const elapsed_ms = now_ms - loading_started_at.get(index);
          if (loading_timed_out_slots.has(index) || elapsed_ms >= loading_fallback_ms) {
            loading_timed_out_slots.add(index);
            effective_cards[index] = {
              ...(eff_card && typeof eff_card === "object" ? eff_card : {}),
              slot: index,
              status: "unknown",
              augmentId: 0,
            };
          } else if (!loading_timers.has(index) && !expired_hold_slots.has(index)) {
            const remaining_ms = Math.max(1, loading_fallback_ms - elapsed_ms);
            const timer_id = set_timeout_fn(() => {
              if (disposed || loading_timers.get(index) !== timer_id) return;
              loading_timers.delete(index);
              loading_timed_out_slots.add(index);
              if (latest_payload) {
                apply_render(latest_payload);
              }
            }, remaining_ms);
            loading_timers.set(index, timer_id);
          }
        } else {
          cancel_slot_loading_timer(index);
        }
      }

      // D9 / D20 抑制期推荐角标保护：
      // 仅当 recommendBadge 开启、所有非抑制槽保持原 augmentId 且整组每槽（含抑制槽）均具备有效胜率与 games > 0 时，
      // 才在短暂抑制期内保留旧★推荐防闪烁；否则（开关关闭、任一非抑制槽换卡、进入非就绪态或任一槽无统计/games===0）
      // 立刻清掉整组（含抑制槽缓存）的 recommended，严守 D9 与 D20。
      if (held_slots.size > 0) {
        let unheld_count = 0;
        let all_unheld_unchanged = true;
        for (let index = 0; index < card_count; index += 1) {
          const cur = effective_cards[index];
          if (held_slots.has(index)) {
            if (!has_valid_recommend_stats(cur)) {
              all_unheld_unchanged = false;
              break;
            }
            continue;
          }
          unheld_count += 1;
          const prev_card = rendered_slots[index]?.card || null;
          const cur_id = Number(cur?.augmentId) || 0;
          const prev_id = Number(prev_card?.augmentId) || 0;
          if (
            !is_resolved_card(cur, payload.statsReady !== false)
            || !is_resolved_card(prev_card, rendered_slots[index]?.stats_ready)
            || !has_valid_recommend_stats(cur)
            || cur_id <= 0
            || cur_id !== prev_id
          ) {
            all_unheld_unchanged = false;
            break;
          }
        }

        const can_preserve_old_recommended = settings.recommendBadge === true && unheld_count > 0 && all_unheld_unchanged;
        if (can_preserve_old_recommended) {
          if (effective_cards.every((card) => !card || card.recommended !== true)) {
            for (let index = 0; index < card_count; index += 1) {
              if (held_slots.has(index)) continue;
              const cur = effective_cards[index];
              const prev_card = rendered_slots[index]?.card || null;
              if (cur && prev_card && prev_card.recommended === true && cur.recommended !== true) {
                effective_cards[index] = { ...cur, recommended: true };
              }
            }
          }
        } else {
          for (let index = 0; index < card_count; index += 1) {
            const cur = effective_cards[index];
            if (cur && cur.recommended === true) {
              effective_cards[index] = { ...cur, recommended: false };
            }
          }
          for (const entry of held_slots.values()) {
            if (entry.card && entry.card.recommended === true) {
              entry.card = { ...entry.card, recommended: false };
            }
          }
        }
      }

      update_scale(stage, payload, card_count);

      const doc = stage.ownerDocument || root.document;
      const band_was_mounted = Boolean(band_el);
      let structure_changed = false;

      if (!band_el) {
        band_el = doc.createElement("div");
        band_el.className = `mayhem-ao-band ${cols_cls}`;
        band_el.setAttribute("data-overlay-band", "");
        active_cols_cls = cols_cls;
        structure_changed = true;
      } else if (active_cols_cls !== cols_cls) {
        band_el.className = `mayhem-ao-band ${cols_cls}`;
        active_cols_cls = cols_cls;
        structure_changed = true;
      }

      // 调整槽位数量：仅增删差异尾部槽，保留既有槽容器与未变节点引用。
      while (slot_els.length > card_count) {
        const removed_index = slot_els.length - 1;
        cancel_slot_hold(removed_index);
        cancel_slot_loading_timer(removed_index);
        const removed_el = slot_els.pop();
        if (removed_el && removed_el.parentNode === band_el) {
          band_el.removeChild(removed_el);
        }
        rendered_slots.pop();
        structure_changed = true;
      }
      while (slot_els.length < card_count) {
        const next_index = slot_els.length;
        const slot_el = doc.createElement("div");
        slot_el.className = "mayhem-ao-slot";
        slot_el.dataset.overlaySlot = String(next_index);
        band_el.appendChild(slot_el);
        slot_els.push(slot_el);
        rendered_slots.push(null);
        structure_changed = true;
      }

      let any_slot_changed = structure_changed;
      for (let index = 0; index < card_count; index += 1) {
        const eff_card = effective_cards[index];
        const next_render = build_slot_render(eff_card, rarity_cls, round_num, settings, payload, render_item_icon);
        const prev_render = rendered_slots[index];
        const same = Boolean(prev_render)
          && prev_render.card_status === next_render.card_status
          && prev_render.augment_id === next_render.augment_id
          && prev_render.chip_html === next_render.chip_html;
        if (!same) {
          any_slot_changed = true;
          apply_slot_patch(slot_els[index], next_render);
        }
        rendered_slots[index] = {
          card_status: next_render.card_status,
          augment_id: next_render.augment_id,
          chip_html: next_render.chip_html,
          card: eff_card,
          stats_ready: payload.statsReady !== false,
        };
      }

      if (!band_was_mounted) {
        stage.appendChild(band_el);
      }
      if (stage.hidden !== false) {
        stage.hidden = false;
      }
      const card_count_str = String(card_count);
      if (stage.dataset.cardCount !== card_count_str) {
        stage.dataset.cardCount = card_count_str;
      }
      if (round_num > 0) {
        const round_str = String(round_num);
        if (stage.dataset.round !== round_str) {
          stage.dataset.round = round_str;
        }
      } else if (stage.dataset.round !== undefined) {
        delete stage.dataset.round;
      }
      if (rarity) {
        if (stage.dataset.rarity !== rarity) {
          stage.dataset.rarity = rarity;
        }
      } else if (stage.dataset.rarity !== undefined) {
        delete stage.dataset.rarity;
      }

      active_context_key = context_key;
      if (any_slot_changed || !last_markup) {
        const slots_markup = rendered_slots
          .map((item, index) => serialize_slot_markup(index, item))
          .join("");
        last_markup = `<div class="mayhem-ao-band ${cols_cls}" data-overlay-band>${slots_markup}</div>`;
      }
      return last_markup;
    }

    function render(payload) {
      latest_payload = payload || null;
      return apply_render(latest_payload);
    }

    function on_resize() {
      if (disposed || !latest_payload) return;
      const stage = resolve_stage();
      if (stage && !stage.hidden) {
        update_scale(stage, latest_payload, resolve_card_count(latest_payload));
      }
    }

    function mount() {
      if (disposed) return;
      if (!resize_bound && typeof root.addEventListener === "function") {
        resize_bound = true;
        root.addEventListener("resize", on_resize);
      }
      if (!unsubscribe && typeof root.mayhemOverlay?.onUpdate === "function") {
        unsubscribe = root.mayhemOverlay.onUpdate((payload) => {
          render(payload);
        });
      }
    }

    function dispose() {
      if (disposed) return;
      disposed = true;
      if (typeof unsubscribe === "function") {
        unsubscribe();
        unsubscribe = null;
      }
      if (resize_bound && typeof root.removeEventListener === "function") {
        resize_bound = false;
        root.removeEventListener("resize", on_resize);
      }
      failed_icon_urls.clear();
      clear_stage();
    }

    return {
      mount,
      render,
      clear: clear_stage,
      dispose,
      resolveSettings: resolve_settings,
      resolveCardCount: resolve_card_count,
    };
  }

  const instance = create_instance(default_root);
  instance.create = create_instance;
  return instance;
});
