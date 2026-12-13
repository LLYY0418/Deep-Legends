/* R325 W3 T13：海斗选人客户端叠加独立脚本（零首屏增量，不进主包）。
 * 通过 desktop/overlay-preload.cjs 暴露的只读通道 window.mayhemOverlay.onUpdate(cb) 接收选人快照，
 * 严守 CSP（无内联 style/script）、全点击穿透不抢焦、设置开关默认关闭、D10 降级与文案红线。 */
(function (root, factory) {
  "use strict";
  const api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = api;
  } else {
    root.deepLegendsMayhemChampOverlay = api;
    api.mount();
  }
})(typeof window === "undefined" ? globalThis : window, function create_mayhem_champ_overlay(default_root) {
  "use strict";

  const BASE_WIDTH = 1600;
  const BASE_HEIGHT = 900;
  const BENCH_BASE_X = 439.75 + 30.75;
  const BENCH_STEP_X = 73.25;
  const BENCH_TOP_Y = 80;
  // 左侧己方英雄槽（1600x900 基准）：头像右缘约 144px，名称/玩家名左缘对齐 159px、玩家名底线约中心 +18.5px，
  // 槽位底部分隔线位于中心 +50px；芯片以顶边锚定在中心 +22px（高 24px），独立成行且留在本槽内不遮挡名称。
  const TEAM_LEFT_X = 159;
  const TEAM_CENTER_Y = 368.5;
  const TEAM_CHIP_OFFSET_Y = 22;
  const TEAM_STEP_Y = 100;
  const MAX_BENCH_SLOTS = 10;
  const MAX_TEAM_SLOTS = 5;

  const TIER_ICON_MAP = Object.freeze({
    OP: "op",
    S: "yourgg-s",
    A: "yourgg-a",
    B: "yourgg-b",
    C: "yourgg-c",
    D: "yourgg-d",
  });

  const TIER_CLASS_MAP = Object.freeze({
    OP: "mayhem-co-tier-op",
    S: "mayhem-co-tier-s",
    A: "mayhem-co-tier-a",
    B: "mayhem-co-tier-b",
    C: "mayhem-co-tier-c",
    D: "mayhem-co-tier-d",
  });

  const STYLE_LABELS = Object.freeze({
    topWinRate: "最高胜率",
    topGames: "最高场次",
  });

  function escape_html(value) {
    return String(value ?? "").replace(/[&<>"']/g, (ch) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    })[ch]);
  }

  // 严格校验同源相对路径，阻断外链、协议相对地址及 javascript:/data: 等非法 URL。
  function safe_same_origin_url(raw) {
    const text = String(raw || "").trim();
    if (!text) return "";
    if (text.startsWith("/") && !text.startsWith("//") && !/[\\\u0000-\u001f]/.test(text)) return text;
    return "";
  }

  function normalize_tier(raw) {
    const value = String(raw || "").trim().toUpperCase();
    return Object.prototype.hasOwnProperty.call(TIER_ICON_MAP, value) ? value : "";
  }

  function tier_class(tier) {
    return TIER_CLASS_MAP[normalize_tier(tier)] || "";
  }

  function render_tier_icon(tier, size_class) {
    const normalized = normalize_tier(tier);
    if (!normalized) return "";
    const icon = TIER_ICON_MAP[normalized];
    return `<img class="mayhem-co-tier-icon ${size_class}" src="/tier-icons/${icon}.svg" alt="${normalized}" decoding="async">`;
  }

  function format_win_rate(raw_rate) {
    if (raw_rate === null || raw_rate === undefined || raw_rate === "") return "—";
    const num = Number(raw_rate);
    if (!Number.isFinite(num) || num <= 0) return "—";
    const pct = num <= 1 ? num * 100 : num;
    return `${pct.toFixed(1)}%`;
  }

  function format_delta_pct(raw_delta) {
    if (raw_delta === null || raw_delta === undefined || raw_delta === "") return "";
    const num = Number(raw_delta);
    if (!Number.isFinite(num)) return "";
    const pct = Math.abs(num) <= 1 ? num * 100 : num;
    const sign = pct >= 0 ? "+" : "";
    return `${sign}${pct.toFixed(1)}%`;
  }

  function format_games(raw_games) {
    const num = Number(raw_games);
    if (!Number.isFinite(num) || num <= 0) return "";
    if (num >= 100000) return `${(num / 10000).toFixed(0)}万局`;
    if (num >= 10000) return `${(num / 10000).toFixed(1)}万局`;
    return `${Math.trunc(num)}局`;
  }

  const MAX_ITEM_SOURCES = 4;
  const ITEM_ICON_FALLBACK_ATTR = "data-icon-fallbacks";

  function format_rank_total(rank, total) {
    const r = Number(rank);
    const t = Number(total);
    if (!Number.isInteger(r) || r <= 0) return "";
    if (Number.isInteger(t) && t >= r) return `${r}/${t}`;
    return String(r);
  }

  function render_avatar(icon_url, name, size_class) {
    const safe_url = safe_same_origin_url(icon_url);
    const label = String(name || "").trim();
    const initial = escape_html(label.slice(0, 1) || "?");
    const inner = safe_url
      ? `<img src="${escape_html(safe_url)}" alt="${escape_html(label)}" decoding="async">`
      : `<span>${initial}</span>`;
    return `<span class="mayhem-co-avatar ${size_class}">${inner}</span>`;
  }

  // 解析叠加层设置开关：按 W3 约定读取 settings.roster / settings.panel，缺失或非布尔 true 一律默认关闭。
  function resolve_settings(payload) {
    const raw = payload && typeof payload.settings === "object" && payload.settings !== null
      ? payload.settings
      : null;
    return {
      roster: raw?.roster === true,
      panel: raw?.panel === true,
    };
  }

  function compute_bench_coords(index) {
    return {
      left: BENCH_BASE_X + index * BENCH_STEP_X,
      top: BENCH_TOP_Y,
    };
  }

  function compute_team_coords(index, count) {
    return {
      left: TEAM_LEFT_X,
      top: TEAM_CENTER_Y + TEAM_CHIP_OFFSET_Y + (index - (count - 1) / 2) * TEAM_STEP_Y,
    };
  }

  function create_instance(root) {
    let stage_el = null;
    let unsubscribe = null;
    let latest_payload = null;
    let resize_bound = false;
    let disposed = false;
    // 实例私有的失败图标地址集合：同一次叠加窗生命周期内避免重复打到本机代理，dispose() 时清空释放。
    const failed_icon_urls = new Set();

    function resolve_item_icon(style, raw_id) {
      const id = Number(raw_id);
      if (!Number.isInteger(id) || id <= 0) return null;
      const entry = Array.isArray(style?.itemIcons)
        ? style.itemIcons.find((item) => Number(item?.id) === id) || null
        : null;
      const candidates = Array.isArray(entry?.sources) ? entry.sources : [];
      const sources = [];
      for (const raw of candidates) {
        const safe = safe_same_origin_url(raw);
        if (!safe || failed_icon_urls.has(safe) || sources.includes(safe)) continue;
        sources.push(safe);
        if (sources.length >= MAX_ITEM_SOURCES) break;
      }
      return { id, name: String(entry?.name || "").trim(), sources };
    }

    // 装备图标：有候选时渲染 <img>（失败逐个回退，全部失败后隐藏），无候选时直接渲染等宽占位，不出现破图。
    function render_item_icon(style, raw_id, extra_class) {
      const resolved = resolve_item_icon(style, raw_id);
      if (!resolved) return "";
      const cls = `mayhem-co-item${extra_class ? ` ${extra_class}` : ""}`;
      const label = escape_html(resolved.name || String(resolved.id));
      if (!resolved.sources.length) {
        return `<span class="${cls} is-missing" data-item-id="${resolved.id}" title="${label}"></span>`;
      }
      const [first, ...rest] = resolved.sources;
      const fallback_attr = rest.length ? ` ${ITEM_ICON_FALLBACK_ATTR}="${escape_html(JSON.stringify(rest))}"` : ` ${ITEM_ICON_FALLBACK_ATTR}="[]"`;
      return `<span class="${cls}" data-item-id="${resolved.id}" title="${label}"><img src="${escape_html(first)}" alt=""${fallback_attr} decoding="async"></span>`;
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
        if (Array.isArray(parsed)) rest = parsed.map(safe_same_origin_url).filter((url) => url && !failed_icon_urls.has(url));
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

    function resolve_stage() {
      if (stage_el && stage_el.isConnected) return stage_el;
      stage_el = root.document?.getElementById?.("mayhem-champ-overlay-stage") || null;
      return stage_el;
    }

    function update_scale(stage, payload) {
      if (!stage?.style?.setProperty) return 1;
      const win_w = Number(root.innerWidth) || 0;
      const win_h = Number(root.innerHeight) || 0;
      let width = win_w;
      let height = win_h;
      if (width <= 0 || height <= 0) {
        // payload.clientRect 为屏幕物理像素，回退计算缩放前按 devicePixelRatio 折算为 DIP 宽高，避免高 DPI 首帧放大溢出。
        const raw_dpr = Number(root.devicePixelRatio);
        const dpr = Number.isFinite(raw_dpr) && raw_dpr > 0 ? raw_dpr : 1;
        const phys_w = Number(payload?.clientRect?.w ?? payload?.clientRect?.width) || 0;
        const phys_h = Number(payload?.clientRect?.h ?? payload?.clientRect?.height) || 0;
        width = phys_w > 0 ? phys_w / dpr : BASE_WIDTH;
        height = phys_h > 0 ? phys_h / dpr : BASE_HEIGHT;
      }
      const raw_scale = Math.min(width / BASE_WIDTH, height / BASE_HEIGHT);
      const scale = Number.isFinite(raw_scale) && raw_scale > 0 ? raw_scale : 1;
      stage.style.setProperty("--co-scale", String(scale));
      return scale;
    }

    // 通过 CSSOM 应用全部动态锚点坐标与进度条宽度（严格遵守 CSP style-src 'self'）。
    function apply_dynamic_layout(stage) {
      if (!stage?.querySelectorAll) return;
      for (const node of stage.querySelectorAll("[data-pos-x][data-pos-y]")) {
        const x = Number(node.dataset.posX);
        const y = Number(node.dataset.posY);
        if (Number.isFinite(x)) node.style.left = `${x}px`;
        if (Number.isFinite(y)) node.style.top = `${y}px`;
      }
      for (const bar of stage.querySelectorAll("[data-bar-width]")) {
        const pct = Math.max(0, Math.min(100, Number(bar.dataset.barWidth) || 0));
        bar.style.width = `${pct}%`;
      }
      // 装备图标失败回退：error 事件不冒泡，逐个 <img> 绑定（严守 CSP，不用内联 onerror）。
      for (const img of stage.querySelectorAll(`img[${ITEM_ICON_FALLBACK_ATTR}]`)) {
        img.addEventListener("error", handle_item_icon_error);
        // 绑定前已经失败的图片（缓存的失败结果）不会再触发 error，这里主动补一次。
        if (img.complete === true && img.naturalWidth === 0 && img.getAttribute("src")) {
          handle_item_icon_error({ target: img });
        }
      }
    }

    // 洞察/流派尚未到位的骨架态：仅用占位块表示「数据稍后到」，不加任何说明文字。
    function render_rate_cell(rate_text, tone, is_loading) {
      if (is_loading && rate_text === "—") return '<span class="mayhem-co-skel-dot" data-overlay-skeleton="rate"></span>';
      return `<span class="${tone}">${escape_html(rate_text)}</span>`;
    }

    function render_skeleton_block(kind, title) {
      return `<div class="mayhem-co-block is-skeleton" data-overlay-skeleton="${kind}"><h4 class="mayhem-co-heading">${title}</h4><div class="mayhem-co-skel-line"></div><div class="mayhem-co-skel-line is-short"></div></div>`;
    }

    function render_candidate_delta(delta) {
      const text = format_delta_pct(delta);
      if (!text) return "";
      const tone = Number(delta) < 0 ? "is-down" : "is-up";
      return `<span class="mayhem-co-delta ${tone}">${escape_html(text)}</span>`;
    }

    function render_candidate_comparison(payload) {
      const self_id = Number(payload.selfChampionId) || 0;
      if (self_id <= 0 || !Array.isArray(payload.bench)) return "";
      const rows = [];
      for (const item of payload.bench.slice(0, MAX_BENCH_SLOTS)) {
        const id = Number(item?.championId);
        const delta = render_candidate_delta(item?.deltaWinRate);
        if (!Number.isInteger(id) || id <= 0 || id === self_id || !delta) continue;
        const name = escape_html(item.name || `英雄 ${id}`);
        rows.push(`<span class="mayhem-co-candidate" data-overlay-candidate-delta="${id}"><span class="mayhem-co-swap-name">${name}</span>${delta}</span>`);
      }
      return rows.length
        ? `<div class="mayhem-co-block"><h4 class="mayhem-co-heading">候选胜率差</h4><div class="mayhem-co-candidates">${rows.join("")}</div></div>`
        : "";
    }

    function render_roster_html(payload) {
      const is_loading = payload.loading === true;
      const parts = [];
      const is_bench_mode = payload.benchEnabled === true && payload.candidateSource !== "subset";
      const bench_list = is_bench_mode && Array.isArray(payload.bench)
        ? payload.bench.slice(0, MAX_BENCH_SLOTS)
        : [];
      for (let i = 0; i < bench_list.length; i += 1) {
        const item = bench_list[i];
        if (!item || typeof item !== "object") continue;
        const champ_id = Number(item.championId) || 0;
        if (champ_id <= 0) continue;
        const pos = compute_bench_coords(i);
        const tier_html = render_tier_icon(item.tier, "is-sm");
        const rate_text = format_win_rate(item.winRate);
        const tone = tier_class(item.tier);
        const is_better = item.betterThanSelf === true;
        const up_html = is_better ? '<span class="mayhem-co-up" aria-hidden="true">▲</span>' : "";
        const better_cls = is_better ? " is-better" : "";
        parts.push(
          `<div class="mayhem-co-bchip${better_cls}" data-overlay-bench="${champ_id}" data-pos-x="${pos.left.toFixed(2)}" data-pos-y="${pos.top.toFixed(2)}">${tier_html}${render_rate_cell(rate_text, tone, is_loading)}${up_html}</div>`,
        );
      }

      const team_list = Array.isArray(payload.team) ? payload.team.slice(0, MAX_TEAM_SLOTS) : [];
      for (let i = 0; i < team_list.length; i += 1) {
        const member = team_list[i];
        if (!member || typeof member !== "object") continue;
        const champ_id = Number(member.championId) || 0;
        if (champ_id <= 0) continue;
        const pos = compute_team_coords(i, team_list.length);
        const tier_html = render_tier_icon(member.tier, "is-md");
        const rate_text = format_win_rate(member.winRate);
        const tone = tier_class(member.tier);
        const rank = Number(member.rank);
        const rank_total = Number(payload.insight?.rankTotal);
        const rank_html = Number.isInteger(rank) && rank > 0
          ? `<span class="mayhem-co-rank">#${escape_html(format_rank_total(rank, rank_total))}</span>`
          : "";
        const self_cls = member.isSelf === true ? " is-self" : "";
        parts.push(
          `<div class="mayhem-co-tchip${self_cls}" data-overlay-team="${champ_id}" data-overlay-self="${member.isSelf === true ? "true" : "false"}" data-pos-x="${pos.left.toFixed(2)}" data-pos-y="${pos.top.toFixed(2)}">${tier_html}${render_rate_cell(rate_text, tone, is_loading)}${rank_html}</div>`,
        );
      }
      return parts.join("");
    }

    function render_style_item(style) {
      if (!style || typeof style !== "object") return "";
      const kind = style.kind === "topWinRate" || style.kind === "topGames" ? style.kind : "";
      if (!kind) return "";
      const is_top = kind === "topWinRate";
      const label = STYLE_LABELS[kind];
      const name_html = escape_html(String(style.name || label));
      const wr_html = escape_html(format_win_rate(style.winRate));
      const games_text = format_games(style.games);
      const augments = Array.isArray(style.augments) ? style.augments.slice(0, 3) : [];
      const augs_html = augments.map((aug, index) => {
        const plus = index > 0 ? '<span class="mayhem-co-sep-mark">+</span>' : "";
        const safe_icon = safe_same_origin_url(aug?.iconPath);
        const aug_name = String(aug?.name || "");
        const initial = escape_html(aug_name.slice(0, 1) || "海");
        const core_cls = aug?.core === true ? " is-core" : "";
        const inner = safe_icon
          ? `<img src="${escape_html(safe_icon)}" alt="${escape_html(aug_name)}" decoding="async">`
          : `<span>${initial}</span>`;
        return `${plus}<span class="mayhem-co-aug${core_cls}">${inner}</span>`;
      }).join("");
      const core_items = Array.isArray(style.coreItems) ? style.coreItems.slice(0, 3) : [];
      const items_html = core_items.map((raw_id) => render_item_icon(style, raw_id)).filter(Boolean).join("");
      // 出门装与鞋子：同一流派的第二行，仅图标，与核心装共用同一套候选解析。
      const starter_ids = Array.isArray(style.starterItems) ? style.starterItems.slice(0, 3) : [];
      const boot_ids = Array.isArray(style.boots) ? style.boots.slice(0, 2) : [];
      const starter_html = starter_ids.map((raw_id) => render_item_icon(style, raw_id)).filter(Boolean).join("");
      const boots_html = boot_ids.map((raw_id) => render_item_icon(style, raw_id, "is-boots")).filter(Boolean).join("");
      const extra_groups = [];
      if (starter_html) extra_groups.push(`<span class="mayhem-co-extra-group" data-overlay-starter><span class="mayhem-co-extra-label">出门</span><span class="mayhem-co-items">${starter_html}</span></span>`);
      if (boots_html) extra_groups.push(`<span class="mayhem-co-extra-group" data-overlay-boots><span class="mayhem-co-extra-label">鞋子</span><span class="mayhem-co-items">${boots_html}</span></span>`);
      const extra_html = extra_groups.length ? `<div class="mayhem-co-style-extra">${extra_groups.join("")}</div>` : "";
      const arrow_html = augs_html && items_html ? '<span class="mayhem-co-sep-mark">→</span>' : "";
      const items_wrap = items_html ? `<span class="mayhem-co-items">${items_html}</span>` : "";
      const games_html = games_text ? `<span class="mayhem-co-games">${escape_html(games_text)}</span>` : "";
      const top_cls = is_top ? " is-top" : "";
      const tag_cls = is_top ? "is-top" : "is-games";
      return `<article class="mayhem-co-style${top_cls}" data-overlay-style-kind="${kind}"><div class="mayhem-co-style-head"><span class="mayhem-co-tag ${tag_cls}">${label}</span><span class="mayhem-co-style-name">${name_html}</span><span class="mayhem-co-style-wr">${wr_html}</span></div><div class="mayhem-co-style-body">${augs_html}${arrow_html}${items_wrap}${games_html}</div>${extra_html}</article>`;
    }

    function render_panel_html(payload) {
      const is_loading = payload.loading === true;
      const blocks = [];
      const team_list = Array.isArray(payload.team) ? payload.team : [];
      const self_id = Number(payload.selfChampionId) || 0;
      const self_member = team_list.find((m) => m?.isSelf === true)
        || (self_id > 0 ? team_list.find((m) => Number(m?.championId) === self_id) : null)
        || null;

      // 1. 当前英雄
      let current_body = '<p class="mayhem-co-empty">尚未选定英雄</p>';
      if (self_id > 0) {
        const self_name = String(payload.selfChampionName || self_member?.name || `英雄 ${self_id}`);
        const self_icon = payload.selfChampionIcon || self_member?.iconUrl || "";
        const self_tier = self_member?.tier || "";
        const self_rate = format_win_rate(self_member?.winRate);
        const self_rank = Number(self_member?.rank);
        const self_rank_text = format_rank_total(self_rank, payload.insight?.rankTotal);
        const rank_html = self_rank_text
          ? `<span class="mayhem-co-rank">${self_rank_text.includes("/") ? `第 ${escape_html(self_rank_text.replace("/", " / 共 "))}` : `排名 #${escape_html(self_rank_text)}`}</span>`
          : "";
        current_body = `<div class="mayhem-co-me-head">${render_avatar(self_icon, self_name, "is-hero")}<div class="mayhem-co-me-copy"><strong class="mayhem-co-me-name">${escape_html(self_name)}</strong>${rank_html}</div><div class="mayhem-co-me-metric">${render_tier_icon(self_tier, "is-lg")}<b class="mayhem-co-me-rate ${tier_class(self_tier)}">${escape_html(self_rate)}</b></div></div>`;
      }
      blocks.push(`<div class="mayhem-co-block" data-overlay-current><h4 class="mayhem-co-heading">当前英雄</h4>${current_body}</div>`);

      // 2. 团队强度（D10：insight.team 为 null 或缺少有效百分位时整块不显示；不显示五人贡献与预估胜率）
      const team_strength = payload.insight?.team || null;
      const raw_pct = Number(team_strength?.percentile);
      if (team_strength && Number.isFinite(raw_pct) && (normalize_tier(team_strength.tier) || team_strength.label)) {
        const pct_clamped = Math.max(0, Math.min(100, raw_pct));
        const pct_round = Math.round(pct_clamped);
        const t_tier = normalize_tier(team_strength.tier);
        const t_label = String(team_strength.label || "中等");
        let duo_html = "";
        const duo = team_strength.duo;
        if (duo && Number(duo.championA) > 0 && Number(duo.championB) > 0 && Number.isFinite(Number(duo.delta))) {
          const name_a = String(duo.nameA || `英雄 ${duo.championA}`);
          const name_b = String(duo.nameB || `英雄 ${duo.championB}`);
          const delta_text = format_delta_pct(duo.delta);
          duo_html = `<div class="mayhem-co-duo" data-overlay-duo><span class="mayhem-co-duo-icons">${render_avatar(duo.iconUrlA, name_a, "is-duo")}${render_avatar(duo.iconUrlB, name_b, "is-duo")}</span><span>双人协同</span><b class="mayhem-co-duo-delta">${escape_html(delta_text)}</b></div>`;
        }
        const meter_html = `<div class="mayhem-co-meter"><div class="mayhem-co-meter-track"><span class="mayhem-co-meter-fill" data-bar-width="${pct_clamped.toFixed(1)}"></span></div><div class="mayhem-co-meter-scale"><span>弱</span><span>强</span></div></div>`;
        const team_body = `<div class="mayhem-co-team-row">${render_tier_icon(t_tier, "is-lg")}<div class="mayhem-co-team-val"><strong class="mayhem-co-team-label ${tier_class(t_tier)}">${escape_html(t_label)}</strong><span class="mayhem-co-team-pct">强于 <b>${pct_round}%</b> 的阵容</span></div>${meter_html}</div>${duo_html}`;
        blocks.push(`<div class="mayhem-co-block" data-overlay-team-strength><h4 class="mayhem-co-heading">团队强度</h4>${team_body}</div>`);
      }

      // 洞察尚未返回时先给团队强度占位（仅五人齐备才会有团队强度，未满五人保持空态不占位）。
      if (is_loading && !blocks.some((html) => html.includes("data-overlay-team-strength"))
        && team_list.filter((m) => Number(m?.championId) > 0).length >= MAX_TEAM_SLOTS) {
        blocks.push(render_skeleton_block("team", "团队强度"));
      }

      const comparison = render_candidate_comparison(payload);
      if (comparison) blocks.push(comparison);

      // 3. 备选席 / 可选英雄更强提示
      const best_swap = payload.insight?.bestSwap || null;
      if (best_swap && Number(best_swap.championId) > 0 && Number(best_swap.championId) !== self_id) {
        const swap_name = String(best_swap.name || `英雄 ${best_swap.championId}`);
        const swap_tier = normalize_tier(best_swap.tier);
        const swap_rate = format_win_rate(best_swap.winRate);
        const swap_title = payload.candidateSource === "subset" ? "可选英雄更强" : "备选席更强";
        let lift_text = format_delta_pct(best_swap.deltaWinRate);
        if (!lift_text && Number.isFinite(Number(best_swap.teamPercentile))) {
          lift_text = `强于 ${Math.round(Math.max(0, Math.min(100, Number(best_swap.teamPercentile))))}%`;
        }
        const stat_html = swap_tier || swap_rate !== "—"
          ? `<span class="mayhem-co-swap-stat">${render_tier_icon(swap_tier, "is-sm")}<span class="${tier_class(swap_tier)}">${escape_html(swap_rate)}</span></span>`
          : "";
        blocks.push(
          `<div class="mayhem-co-block" data-overlay-swap><h4 class="mayhem-co-heading">${swap_title}</h4><div class="mayhem-co-swap">${render_avatar(best_swap.iconUrl, swap_name, "is-swap")}<div class="mayhem-co-swap-copy"><strong class="mayhem-co-swap-name">${escape_html(swap_name)}</strong>${stat_html}</div><span class="mayhem-co-swap-lift">${escape_html(lift_text)}</span></div></div>`,
        );
      }

      // 4. 海克斯流派（仅最高胜率、最高场次两套）
      const styles = Array.isArray(payload.styles)
        ? payload.styles.filter((s) => s?.kind === "topWinRate" || s?.kind === "topGames").slice(0, 2)
        : [];
      const style_cards = styles.map(render_style_item).filter(Boolean).join("");
      let written_html = "";
      if (payload.itemSetWritten === true) {
        written_html = '<div class="mayhem-co-written" data-overlay-written><span class="mayhem-co-written-mark">✓</span><span>方案已写入游戏商店</span></div>';
      } else if (payload.autoWriteEnabled === true) {
        written_html = '<div class="mayhem-co-written" data-overlay-auto-write><span class="mayhem-co-written-mark">✓</span><span>已开启自动写入商店方案</span></div>';
      }
      if (style_cards || written_html) {
        const list_html = style_cards ? `<div class="mayhem-co-styles">${style_cards}</div>` : "";
        blocks.push(`<div class="mayhem-co-block" data-overlay-styles><h4 class="mayhem-co-heading">海克斯流派</h4>${list_html}${written_html}</div>`);
      }

      // 流派数据尚未返回时先占位，数据到位后由下一帧替换。
      if (is_loading && self_id > 0 && !style_cards && !written_html) {
        blocks.push(render_skeleton_block("styles", "海克斯流派"));
      }

      return `<aside class="mayhem-co-panel" data-overlay-panel aria-label="海斗选人面板">${blocks.join('<div class="mayhem-co-sep"></div>')}</aside>`;
    }

    function clear_stage() {
      const stage = resolve_stage();
      if (!stage) return;
      stage.innerHTML = "";
      stage.hidden = true;
    }

    function render(payload) {
      latest_payload = payload || null;
      const stage = resolve_stage();
      if (!stage || disposed) return "";
      if (!payload || typeof payload !== "object" || payload.type !== "champ-select" || payload.visible !== true || payload.foreground === false) {
        clear_stage();
        return "";
      }
      const settings = resolve_settings(payload);
      if (!settings.roster && !settings.panel) {
        clear_stage();
        return "";
      }
      update_scale(stage, payload);
      const roster_html = settings.roster ? render_roster_html(payload) : "";
      const panel_html = settings.panel ? render_panel_html(payload) : "";
      const markup = `${roster_html}${panel_html}`;
      stage.innerHTML = markup;
      stage.hidden = !markup;
      apply_dynamic_layout(stage);
      return markup;
    }

    function on_resize() {
      if (disposed || !latest_payload) return;
      const stage = resolve_stage();
      if (stage && !stage.hidden) {
        update_scale(stage, latest_payload);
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
      latest_payload = null;
      failed_icon_urls.clear();
      clear_stage();
    }

    return {
      mount,
      render,
      clear: clear_stage,
      dispose,
      resolveSettings: resolve_settings,
      computeBenchCoords: compute_bench_coords,
      computeTeamCoords: compute_team_coords,
    };
  }

  const instance = create_instance(default_root);
  instance.create = create_instance;
  return instance;
});
