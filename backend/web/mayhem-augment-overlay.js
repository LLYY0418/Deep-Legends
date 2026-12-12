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
  const MIN_SAMPLE_GAMES = 500;
  const MIN_CARDS = 2;
  const MAX_CARDS = 4;
  const DEFAULT_CARDS = 3;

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

  function render_card_html(card, slot_index, rarity_cls, round_num, settings, { statsReady, stylesReady }) {
    const base_cls = `mayhem-ao-chip${rarity_cls ? ` ${rarity_cls}` : ""}`;
    if (!card || card.status === "loading") {
      return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="loading"><div class="${base_cls} is-loading"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder"></span><div class="mayhem-ao-wr"><span class="mayhem-ao-sk mayhem-ao-sk-lg"></span><span class="mayhem-ao-sk mayhem-ao-sk-sm"></span></div><span class="mayhem-ao-loading-lbl">识别中</span></div><div class="mayhem-ao-stats"><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div><div class="mayhem-ao-stat"><span class="mayhem-ao-sk mayhem-ao-sk-stat"></span></div></div></div></div>`;
    }
    if (card.status === "unknown") {
      return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="unknown"><div class="${base_cls} is-unknown"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder">?</span><div class="mayhem-ao-wr"><b class="mayhem-ao-state-title">未识别</b><span class="mayhem-ao-wr-label">等待下一帧重试</span></div></div></div></div>`;
    }
    if (statsReady === false) {
      return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="pending-stats" data-augment-id="${Number(card.augmentId) || 0}"><div class="${base_cls} is-loading"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder"></span><div class="mayhem-ao-wr"><span class="mayhem-ao-sk mayhem-ao-sk-lg"></span><span class="mayhem-ao-sk mayhem-ao-sk-sm"></span></div></div></div></div>`;
    }

    const wr_num = format_win_rate_number(card.winRate);
    const games_num = Number(card.games) || 0;
    const has_enough_sample = Boolean(wr_num) && (games_num === 0 || games_num >= MIN_SAMPLE_GAMES);
    if (!has_enough_sample) {
      // R327 T32：醒目展示「!」+「样本不足」，仅当场次严格低于最低样本阈值时附加「仅 X 场」，严禁解释性文案。
      const games_html = Number.isFinite(games_num) && games_num > 0 && games_num < MIN_SAMPLE_GAMES
        ? `<span class="mayhem-ao-low-sample-games">仅 ${escape_html(format_games(games_num))} 场</span>`
        : "";
      return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="low-sample" data-augment-id="${Number(card.augmentId) || 0}"><div class="${base_cls} is-low-sample"><div class="mayhem-ao-main"><span class="mayhem-ao-tb mayhem-ao-tb-placeholder" aria-hidden="true">!</span><div class="mayhem-ao-wr"><b class="mayhem-ao-low-sample-title">样本不足</b>${games_html}</div></div></div></div>`;
    }

    const tier = normalize_tier(card.tier);
    const tier_cls = TIER_CLASS_MAP[tier] || "";
    const is_best = settings.recommendBadge && card.recommended === true;
    const rec_html = is_best ? `<span class="mayhem-ao-rec" data-overlay-recommended>${REC_STAR_SVG}<span>推荐</span></span>` : "";
    // 仅当后端下发有效分轮号 1..4 时显示分轮口径，否则（如退回全轮表 Round=0）显示总胜率与总排名。
    const has_stage_round = Number.isInteger(round_num) && round_num >= 1 && round_num <= 4;
    const wr_label = has_stage_round ? `第 ${round_num} 轮胜率` : "总胜率";
    const rank_label = has_stage_round ? "本轮排名" : "总排名";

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

    let tag_html = "";
    if (settings.styleFitHint && stylesReady !== false) {
      const style_fit = card.styleFit && typeof card.styleFit === "object" ? card.styleFit : null;
      const style_name = String(style_fit?.name || "").trim();
      if (style_name) {
        const core_items = Array.isArray(style_fit.coreItems) ? style_fit.coreItems.slice(0, 2) : [];
        const items_html = core_items.map((raw_id) => {
          const url = item_icon_url(raw_id);
          if (!url) return "";
          return `<span class="mayhem-ao-item"><img src="${escape_html(url)}" alt="${escape_html(String(raw_id))}" decoding="async"></span>`;
        }).filter(Boolean).join("");
        const items_wrap = items_html ? `<span class="mayhem-ao-items">${items_html}</span>` : "";
        tag_html = `<div class="mayhem-ao-tag" data-overlay-style-fit><span class="mayhem-ao-tag-dot"></span><span class="mayhem-ao-tag-text">契合 <b class="mayhem-ao-tag-name">${escape_html(style_name)}</b> 流派</span>${items_wrap}</div>`;
      } else if (stylesReady === true) {
        tag_html = '<div class="mayhem-ao-tag is-none" data-overlay-style-fit-none><span class="mayhem-ao-tag-dot"></span><span class="mayhem-ao-tag-text">不在推荐流派里</span></div>';
      }
    }

    const best_cls = is_best ? " is-best" : "";
    return `<div class="mayhem-ao-slot" data-overlay-slot="${slot_index}" data-card-status="ready" data-augment-id="${Number(card.augmentId) || 0}"><div class="${base_cls}${best_cls}">${rec_html}<div class="mayhem-ao-main">${render_tier_badge(tier)}<div class="mayhem-ao-wr"><b class="mayhem-ao-wr-val ${tier_cls}">${escape_html(wr_num)}<small class="mayhem-ao-wr-unit">%</small></b><span class="mayhem-ao-wr-label">${wr_label}</span></div>${delta_html}</div><div class="mayhem-ao-stats"><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">选取率</em><b class="mayhem-ao-stat-val mayhem-ao-stat-pick">${escape_html(pick_text)}</b></div><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">${rank_label}</em><b class="mayhem-ao-stat-val mayhem-ao-stat-rank">${rank_html}</b></div><div class="mayhem-ao-stat"><em class="mayhem-ao-stat-label">场次</em><b class="mayhem-ao-stat-val mayhem-ao-stat-games">${escape_html(games_text)}</b></div></div>${tag_html}</div></div>`;
  }

  function create_instance(root) {
    let stage_el = null;
    let unsubscribe = null;
    let latest_payload = null;
    let resize_bound = false;
    let disposed = false;

    function resolve_stage() {
      if (stage_el && stage_el.isConnected) return stage_el;
      stage_el = root.document?.getElementById?.("mayhem-augment-overlay-stage") || null;
      return stage_el;
    }

    function update_scale(stage, payload, card_count) {
      if (!stage?.style?.setProperty) return 1;
      const dip = resolve_viewport_dip(root, payload, card_count);
      const target_w = base_band_width(card_count);
      const raw_scale = Math.min(dip.w / target_w, dip.h / BASE_BAND_HEIGHT);
      const scale = Number.isFinite(raw_scale) && raw_scale > 0 ? raw_scale : 1;
      stage.style.setProperty("--ao-scale", String(scale));
      return scale;
    }

    function clear_stage() {
      const stage = resolve_stage();
      if (!stage) return;
      stage.innerHTML = "";
      stage.hidden = true;
      delete stage.dataset.round;
      delete stage.dataset.rarity;
      delete stage.dataset.cardCount;
    }

    function render(payload) {
      latest_payload = payload || null;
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

      update_scale(stage, payload, card_count);
      const slots_html = aligned
        .map((card, index) => render_card_html(card, index, rarity_cls, round_num, settings, payload))
        .join("");
      const markup = `<div class="mayhem-ao-band ${cols_cls}" data-overlay-band>${slots_html}</div>`;
      stage.innerHTML = markup;
      stage.hidden = false;
      stage.dataset.cardCount = String(card_count);
      if (round_num > 0) stage.dataset.round = String(round_num);
      else delete stage.dataset.round;
      if (rarity) stage.dataset.rarity = rarity;
      else delete stage.dataset.rarity;
      return markup;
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
