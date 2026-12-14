"use strict";

// R325 T12：海斗实时助手 Electron 叠加窗主进程控制器（延迟 require 加载）。
// 职责边界：
// - 主进程直连后端 SSE `GET /api/mayhem/overlay-stream`（携带 X-Local-Token 鉴权）；
// - 按消息 type 管理两个透明、无边框、置顶、不抢焦点、点击穿透、不进任务栏的叠加窗：
//   champ-select（选人客户端叠加）与 in-game（局内海克斯卡片正上方安全带）；
// - 首次收到合法 visible:true 时按需创建窗口，叠加页未就绪（加载中/4xx/5xx/失败）时不显示；
// - 全路径保留 thickFrame:false 与全透明背景；仅局内三选一叠加窗且硬件加速与 GPU 合成可用时采用
//   opacity:0 ↔ 1 软隐藏与 moveTop 瞬显（绕过 Windows DWM 淡入动画）；选人阶段、切后台、SSE 断线、
//   禁用硬件加速或无法确认 GPU 合成时维持真正 hide()/showInactive()；离局/退出时彻底 destroy()；
// - SSE 断线指数退避重连，最新态覆盖，发送前 JSON diff 去重，无任何常驻轮询。

const http = require("node:http");
const https = require("node:https");
const path = require("node:path");

const OVERLAY_STREAM_PATH = "/api/mayhem/overlay-stream";
const OVERLAY_UPDATE_CHANNEL = "mayhem-overlay-update";
const TARGET_CHAMP_SELECT = "champ-select";
const TARGET_IN_GAME = "in-game";
const VALID_TARGETS = Object.freeze([TARGET_CHAMP_SELECT, TARGET_IN_GAME]);

// 独立叠加页路径约定（由后续 T13/T14 后端静态资源提供，零首屏增量）。
const OVERLAY_PAGE_PATHS = Object.freeze({
  [TARGET_CHAMP_SELECT]: "/mayhem-champ-overlay.html",
  [TARGET_IN_GAME]: "/mayhem-augment-overlay.html",
});

// 局内海克斯卡片正上方安全带跨分辨率几何兜底参数（对齐 T10 backend/mayhem_recognizer_geometry.go 默认参数表）。
// 当后端 SSE 消息提供物理像素 overlayRect 时优先使用，仅在缺失或非法时使用此常量表按 gameRect 兜底推算。
const IN_GAME_BAND_GEOMETRY = Object.freeze({
  cardWidthRatio: 0.16643,
  cardGapRatio: 0.02565,
  fourCardWidthRatio: 0.16643,
  fourCardGapRatio: 0.02565,
  maxGroupWidthRatio: 0.94,
  topRatio: 0.065,
  bottomRatio: 0.168,
  aspectRatio: 16 / 9,
  minCards: 2,
  maxCards: 4,
  defaultCards: 3,
});

// 局内/选人预建隐藏窗在尚未获得真实几何时的占位 DIP 尺寸（show:false 不可见，首条真实可见帧会按精确 bounds 重定位）。
const DEFAULT_PREWARM_BOUNDS = Object.freeze({
  [TARGET_IN_GAME]: Object.freeze({ x: 0, y: 0, width: 1058, height: 111 }),
  [TARGET_CHAMP_SELECT]: Object.freeze({ x: 0, y: 0, width: 1280, height: 720 }),
});

const DEFAULT_INITIAL_BACKOFF_MS = 1000;
const DEFAULT_MAX_BACKOFF_MS = 30_000;
const DEFAULT_BACKOFF_FACTOR = 2;
const DEFAULT_CONNECT_TIMEOUT_MS = 10_000;
const DEFAULT_PAGE_RETRY_COOLDOWN_MS = 30_000;
const MAX_SSE_BUFFER_CHARS = 512 * 1024;
// 非 200 或非 SSE 响应排空时允许消费的最大字节数，超出后立即销毁流以防异常大响应体占用连接。
const MAX_REJECTED_RESPONSE_BYTES = 64 * 1024;
const LOOPBACK_HOSTS = new Set(["127.0.0.1", "::1", "[::1]", "localhost"]);

// 判断主机名是否为本机回环地址，防止叠加窗加载或连接非本机源。
function is_loopback_host(hostname) {
  return LOOPBACK_HOSTS.has(String(hostname || "").toLowerCase());
}

// 安全解析 URL，非法时返回 null。
function parse_safe_url(raw_url, base_url) {
  try {
    return base_url ? new URL(raw_url, base_url) : new URL(raw_url);
  } catch (_) {
    return null;
  }
}

// 校验并构造本机后端目标 URL（强制 http/https 且必须回环同源）。
function build_backend_url(base_url, relative_path) {
  if (typeof base_url !== "string" || typeof relative_path !== "string") return "";
  const trimmed_path = relative_path.trim();
  if (!trimmed_path.startsWith("/")) return "";
  const base = parse_safe_url(base_url);
  if (!base || (base.protocol !== "http:" && base.protocol !== "https:") || !is_loopback_host(base.hostname)) {
    return "";
  }
  const target = parse_safe_url(trimmed_path, base.origin);
  if (!target || target.origin !== base.origin) return "";
  return target.toString();
}

// 将后端物理像素矩形规范化为 { x, y, width, height }，兼容 w/h 与 width/height。
function normalize_physical_rect(raw_rect) {
  if (!raw_rect || typeof raw_rect !== "object" || Array.isArray(raw_rect)) return null;
  const x = Number(raw_rect.x);
  const y = Number(raw_rect.y);
  const width = Number(raw_rect.w !== undefined ? raw_rect.w : raw_rect.width);
  const height = Number(raw_rect.h !== undefined ? raw_rect.h : raw_rect.height);
  if (!Number.isFinite(x) || !Number.isFinite(y) || !Number.isFinite(width) || !Number.isFinite(height)) {
    return null;
  }
  if (width <= 0 || height <= 0) return null;
  return { x, y, width, height };
}

// 解析有效卡片数量（2–4，默认 3）。
function resolve_card_count(payload) {
  const raw_count = Number(payload?.cardCount);
  if (Number.isInteger(raw_count) && raw_count >= IN_GAME_BAND_GEOMETRY.minCards && raw_count <= IN_GAME_BAND_GEOMETRY.maxCards) {
    return raw_count;
  }
  if (Array.isArray(payload?.cards)) {
    const len = payload.cards.length;
    if (len >= IN_GAME_BAND_GEOMETRY.minCards && len <= IN_GAME_BAND_GEOMETRY.maxCards) return len;
  }
  return IN_GAME_BAND_GEOMETRY.defaultCards;
}

// 计算局内卡片正上方安全带的物理像素矩形（与 T10 ComputeMayhemLayout 对齐：按高度 H 导出 16:9 虚拟参考宽、
// 区分四选一独立参数、受 0.94 宽限约束并绕画面水平居中）。
function compute_in_game_band_physical_rect(game_rect, card_count = IN_GAME_BAND_GEOMETRY.defaultCards) {
  const normalized = normalize_physical_rect(game_rect);
  if (!normalized) return null;
  const count = Number.isInteger(card_count)
    && card_count >= IN_GAME_BAND_GEOMETRY.minCards
    && card_count <= IN_GAME_BAND_GEOMETRY.maxCards
    ? card_count
    : IN_GAME_BAND_GEOMETRY.defaultCards;
  const card_width_ratio = count === 4
    ? IN_GAME_BAND_GEOMETRY.fourCardWidthRatio
    : IN_GAME_BAND_GEOMETRY.cardWidthRatio;
  const card_gap_ratio = count === 4
    ? IN_GAME_BAND_GEOMETRY.fourCardGapRatio
    : IN_GAME_BAND_GEOMETRY.cardGapRatio;

  const w_ref = normalized.height * IN_GAME_BAND_GEOMETRY.aspectRatio;
  let card_w = card_width_ratio * w_ref;
  let gap = card_gap_ratio * w_ref;
  let total_w = count * card_w + (count - 1) * gap;
  const max_w = IN_GAME_BAND_GEOMETRY.maxGroupWidthRatio * normalized.width;
  if (max_w > 0 && total_w > max_w) {
    const scale = max_w / total_w;
    card_w *= scale;
    gap *= scale;
    total_w = count * card_w + (count - 1) * gap;
  }

  const local_left = (normalized.width - total_w) / 2;
  const local_right = local_left + total_w;
  const max_local_x = Math.round(normalized.width);
  const max_local_y = Math.round(normalized.height);
  const clamped_left = Math.max(0, Math.min(max_local_x, Math.round(local_left)));
  const clamped_right = Math.max(clamped_left, Math.min(max_local_x, Math.round(local_right)));
  const clamped_top = Math.max(0, Math.min(max_local_y, Math.round(IN_GAME_BAND_GEOMETRY.topRatio * normalized.height)));
  const clamped_bottom = Math.max(clamped_top, Math.min(max_local_y, Math.round(IN_GAME_BAND_GEOMETRY.bottomRatio * normalized.height)));

  const band_width = clamped_right - clamped_left;
  const band_height = clamped_bottom - clamped_top;
  if (!Number.isFinite(band_width) || !Number.isFinite(band_height) || band_width <= 0 || band_height <= 0) {
    return null;
  }
  return {
    x: Math.round(normalized.x) + clamped_left,
    y: Math.round(normalized.y) + clamped_top,
    width: band_width,
    height: band_height,
  };
}

// 校验并规范化 DPI 缩放比例（仅接受有限值且在 [0.5, 4] 合理范围内，其他一律返回 0）。
function normalize_dpi_scale(raw_scale) {
  const scale = Number(raw_scale);
  if (!Number.isFinite(scale) || scale < 0.5 || scale > 4) return 0;
  return scale;
}

// 从消息载荷中提取直传的 DPI 缩放倍率（优先使用显式 dpiScale，其次由 gameRect/clientRectDip 推导）。
function resolve_payload_dpi_scale(payload) {
  if (!payload || typeof payload !== "object") return 0;
  const direct = normalize_dpi_scale(payload.dpiScale);
  if (direct > 0) return direct;
  const phys = normalize_physical_rect(payload.gameRect) || normalize_physical_rect(payload.clientRect);
  const dip = normalize_physical_rect(payload.clientRectDip);
  if (phys && dip) {
    return normalize_dpi_scale(phys.width / dip.width);
  }
  return 0;
}

// 将屏幕物理像素矩形转换为 Electron BrowserWindow 所需的整数 DIP 矩形。
// Windows 实机走 Electron screen.screenToDipRect(null, ...) 按显示器拓扑精确换算；
// 当 screenToDipRect 不可用且提供成对的 physicalRect/clientRectDip 或直传 dpiScale 时，直接按 DPI 换算跳过 screen 探测；
// getDisplayMatching 路径仅作非 Windows 或测试替身最终降级，不承担多屏异 DPI 副屏定位。
function convert_physical_rect_to_dip(phys_rect, screen_api, dip_context = null) {
  const normalized = normalize_physical_rect(phys_rect);
  if (!normalized) return null;
  const rounded_phys = {
    x: Math.round(normalized.x),
    y: Math.round(normalized.y),
    width: Math.max(1, Math.round(normalized.width)),
    height: Math.max(1, Math.round(normalized.height)),
  };
  const explicit_scale = normalize_dpi_scale(dip_context?.dpiScale);
  let dip_rect = rounded_phys;
  if (typeof screen_api?.screenToDipRect === "function") {
    const converted = screen_api.screenToDipRect(null, rounded_phys);
    if (converted && typeof converted === "object") {
      dip_rect = converted;
    }
  } else if (dip_context?.physicalRect && dip_context?.dipRect) {
    const scale_x = dip_context.physicalRect.width / dip_context.dipRect.width;
    const scale_y = dip_context.physicalRect.height / dip_context.dipRect.height;
    if (Number.isFinite(scale_x) && scale_x > 0 && Number.isFinite(scale_y) && scale_y > 0) {
      dip_rect = {
        x: dip_context.dipRect.x + (rounded_phys.x - dip_context.physicalRect.x) / scale_x,
        y: dip_context.dipRect.y + (rounded_phys.y - dip_context.physicalRect.y) / scale_y,
        width: rounded_phys.width / scale_x,
        height: rounded_phys.height / scale_y,
      };
    }
  } else if (explicit_scale > 0) {
    dip_rect = {
      x: rounded_phys.x / explicit_scale,
      y: rounded_phys.y / explicit_scale,
      width: rounded_phys.width / explicit_scale,
      height: rounded_phys.height / explicit_scale,
    };
  } else if (typeof screen_api?.getDisplayMatching === "function") {
    // 非 Windows / 测试环境降级：Electron getDisplayMatching 语义为 DIP 入参且直接除以 scaleFactor
    // 仅适用于单屏或同 DPI 估算，不承担多屏异 DPI 副屏定位。
    const display = screen_api.getDisplayMatching(rounded_phys);
    const scale_factor = Number(display?.scaleFactor);
    if (Number.isFinite(scale_factor) && scale_factor > 0 && scale_factor !== 1) {
      dip_rect = {
        x: rounded_phys.x / scale_factor,
        y: rounded_phys.y / scale_factor,
        width: rounded_phys.width / scale_factor,
        height: rounded_phys.height / scale_factor,
      };
    }
  }
  const x = Math.round(Number(dip_rect.x));
  const y = Math.round(Number(dip_rect.y));
  const width = Math.round(Number(dip_rect.width));
  const height = Math.round(Number(dip_rect.height));
  if (!Number.isFinite(x) || !Number.isFinite(y) || !Number.isFinite(width) || !Number.isFinite(height)) {
    return null;
  }
  if (width < 1 || height < 1) return null;
  return { x, y, width, height };
}

// 按目标叠加窗类型计算最终 DIP bounds（选人覆盖全客户区；局内有物理矩形且 screenToDipRect 可用时优先按多屏拓扑换算，
// 缺失 screenToDipRect 或无物理矩形时才以 payload.overlayRectDip 兜底，遵守 mayhem_window.go R1-T9-3 约定）。
function compute_overlay_bounds(target, payload, screen_api, fallback_dpi_scale = 0) {
  const payload_dpi_scale = resolve_payload_dpi_scale(payload) || normalize_dpi_scale(fallback_dpi_scale);
  if (target === TARGET_CHAMP_SELECT) {
    const client_rect = normalize_physical_rect(payload?.clientRect);
    if (!client_rect) return null;
    const client_dip = normalize_physical_rect(payload?.clientRectDip);
    const dip_context = client_dip
      ? { physicalRect: client_rect, dipRect: client_dip, dpiScale: payload_dpi_scale }
      : (payload_dpi_scale > 0 ? { dpiScale: payload_dpi_scale } : null);
    return convert_physical_rect_to_dip(client_rect, screen_api, dip_context);
  }
  if (target === TARGET_IN_GAME) {
    // 优先使用后端 SSE 下发的物理像素 overlayRect（以 T10 几何参数表为单一事实来源），
    // 未提供或非法（含零值结构体）时才用对齐 T10 的本地常量兜底推算。
    const game_rect = normalize_physical_rect(payload?.gameRect);
    const client_dip = normalize_physical_rect(payload?.clientRectDip);
    const backend_overlay_rect = normalize_physical_rect(payload?.overlayRect);
    const band_rect = backend_overlay_rect
      || compute_in_game_band_physical_rect(game_rect, resolve_card_count(payload));
    const dip_context = game_rect && client_dip
      ? { physicalRect: game_rect, dipRect: client_dip, dpiScale: payload_dpi_scale }
      : (payload_dpi_scale > 0 ? { dpiScale: payload_dpi_scale } : null);

    // Windows 多屏异 DPI 实机约定（R1-T9-3）：有物理矩形且 screen.screenToDipRect 可用时保持第一优先，防止异 DPI 副屏错位。
    if (band_rect && typeof screen_api?.screenToDipRect === "function") {
      const converted = convert_physical_rect_to_dip(band_rect, screen_api, dip_context);
      if (converted) return converted;
    }

    // 仅在缺少 screenToDipRect 或无物理矩形时，才将 payload.overlayRectDip 作为兜底直接整数化使用。
    const direct_overlay_dip = normalize_physical_rect(payload?.overlayRectDip);
    if (direct_overlay_dip) {
      const x = Math.round(direct_overlay_dip.x);
      const y = Math.round(direct_overlay_dip.y);
      const width = Math.round(direct_overlay_dip.width);
      const height = Math.round(direct_overlay_dip.height);
      if (Number.isFinite(x) && Number.isFinite(y) && width >= 1 && height >= 1) {
        return { x, y, width, height };
      }
    }

    if (!band_rect) return null;
    return convert_physical_rect_to_dip(band_rect, screen_api, dip_context);
  }
  return null;
}

// 判断两个 DIP bounds 是否完全一致，避免重复 setBounds 导致闪烁。
function is_same_bounds(left, right) {
  if (!left || !right) return false;
  return left.x === right.x
    && left.y === right.y
    && left.width === right.width
    && left.height === right.height;
}

// 增量 SSE 帧解析器：兼容 \r\n 与 \n、跨 chunk 分片、注释行与多行 data 字段；
// 单行缓冲与多行 data 累计长度共同受 MAX_SSE_BUFFER_CHARS 上限约束。
function create_sse_parser({ on_event, on_comment, on_overflow }) {
  let buffer = "";
  let event_name = "";
  let data_lines = [];
  let data_chars = 0;

  function reset_state() {
    buffer = "";
    event_name = "";
    data_lines = [];
    data_chars = 0;
  }

  function trigger_overflow() {
    reset_state();
    on_overflow?.();
  }

  function dispatch_current_event() {
    if (data_lines.length === 0) {
      event_name = "";
      data_chars = 0;
      return;
    }
    const event = {
      event: event_name || "message",
      data: data_lines.join("\n"),
    };
    event_name = "";
    data_lines = [];
    data_chars = 0;
    on_event(event);
  }

  function process_line(raw_line) {
    const line = raw_line.endsWith("\r") ? raw_line.slice(0, -1) : raw_line;
    if (line === "") {
      dispatch_current_event();
      return false;
    }
    if (line.startsWith(":")) {
      on_comment?.(line.slice(1));
      return false;
    }
    const colon_index = line.indexOf(":");
    const field = colon_index === -1 ? line : line.slice(0, colon_index);
    let value = colon_index === -1 ? "" : line.slice(colon_index + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    if (field === "event") {
      event_name = value;
    } else if (field === "data") {
      // 多行 data 累计长度（含行间换行符）同样受 MAX_SSE_BUFFER_CHARS 约束，防止无空行短行流耗尽内存。
      const next_data_chars = data_chars + value.length + (data_lines.length > 0 ? 1 : 0);
      if (next_data_chars > MAX_SSE_BUFFER_CHARS) {
        trigger_overflow();
        return true;
      }
      data_lines.push(value);
      data_chars = next_data_chars;
    }
    return false;
  }

  return {
    feed(chunk) {
      if (typeof chunk !== "string" || chunk.length === 0) return;
      buffer += chunk;
      if (buffer.length > MAX_SSE_BUFFER_CHARS) {
        trigger_overflow();
        return;
      }
      let start_index = 0;
      while (true) {
        const newline_index = buffer.indexOf("\n", start_index);
        if (newline_index === -1) break;
        const overflowed = process_line(buffer.slice(start_index, newline_index));
        if (overflowed) return;
        start_index = newline_index + 1;
      }
      if (start_index > 0) {
        buffer = buffer.slice(start_index);
      }
      // 剩余 buffer 不含换行符，必然属于当前尚未闭合的同一事件；合并校验防止半截长行与已累积 data 叠加超限。
      if (data_chars + buffer.length > MAX_SSE_BUFFER_CHARS) {
        trigger_overflow();
      }
    },
    reset() {
      reset_state();
    },
  };
}

// 解析单条 SSE 事件为规范化业务消息，忽略握手与心跳。
function parse_overlay_sse_event(sse_event, log) {
  if (!sse_event || typeof sse_event.data !== "string") return null;
  if (sse_event.event === "heartbeat") return null;
  const trimmed = sse_event.data.trim();
  if (!trimmed || trimmed === "ready") return null;
  let payload;
  try {
    payload = JSON.parse(trimmed);
  } catch (_) {
    log?.("海斗叠加窗 SSE 消息 JSON 解析失败，已忽略该帧。");
    return null;
  }
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) return null;
  const message_type = typeof payload.type === "string" && payload.type
    ? payload.type
    : (sse_event.event !== "message" ? sse_event.event : "");
  if (!message_type) return null;
  if (payload.type === message_type) return payload;
  return { ...payload, type: message_type };
}

// 解析 prewarm 指令的目标槽位（缺省默认局内叠加窗 in-game）。
function resolve_prewarm_target(target) {
  if (target === undefined || target === null || target === "") return TARGET_IN_GAME;
  if (target === TARGET_IN_GAME || target === TARGET_CHAMP_SELECT) return target;
  return "";
}

// 判断消息是否为进局预热指令（兼容独立 type:"prewarm" 与 { type, visible:false, prewarm:true } 两种形态）。
function is_prewarm_message(message) {
  if (!message || typeof message !== "object") return false;
  if (message.type === "prewarm") return true;
  return (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME)
    && message.visible !== true
    && message.prewarm === true;
}

// 判断消息是否为待显示的活跃可见帧（与 handle_state_message 的 should_show 规则保持一致）。
function is_visible_state_message(message) {
  if (!message || typeof message !== "object") return false;
  return (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME)
    && message.visible === true
    && message.foreground !== false;
}

// 对同一次 TCP chunk 内到达的多条消息按槽位执行最新态折叠，同时保留 destroy 语义边界与活跃可见帧优先权。
function coalesce_batch_messages(messages) {
  const result = [];
  const latest_index_by_target = new Map();

  // 判断队列中的待发消息是否作用于指定槽位（兼容 prewarm 缺省槽与 hide(all) 广播）。
  function matches_target(item, target) {
    if (!item) return false;
    if (item.type === "prewarm") return resolve_prewarm_target(item.target) === target;
    if (item.type === "hide") return resolve_hide_targets(item.target).includes(target);
    return item.type === target;
  }

  // 清除指定槽位自上次 destroy:true 以来全部待发的非销毁消息，防止 [hide(destroy:false), prewarm, visible:true] 残留软隐藏引发闪烁。
  function clear_pending_for(target) {
    for (let i = result.length - 1; i >= 0; i -= 1) {
      const item = result[i];
      if (!item || !matches_target(item, target)) continue;
      if (item.type === "hide" && item.destroy === true) {
        break;
      }
      result[i] = null;
    }
    latest_index_by_target.delete(target);
  }

  for (const message of messages) {
    if (!message) continue;
    if (is_prewarm_message(message)) {
      const target = message.type === "prewarm"
        ? resolve_prewarm_target(message.target)
        : message.type;
      if (!target) continue;
      const previous_index = latest_index_by_target.get(target);
      const previous = previous_index !== undefined ? result[previous_index] : null;
      // 同批迟到的 prewarm 绝不能覆盖前面待显示的 visible:true 可见帧，与 handle_prewarm_message 防卫保持一致。
      if (is_visible_state_message(previous)) {
        continue;
      }
      // 仅折叠同槽紧邻的重复 prewarm，绝不抹除前面待执行的软隐藏（hide/visible:false）。
      if (is_prewarm_message(previous)) {
        result[previous_index] = null;
      }
      latest_index_by_target.set(target, result.length);
      result.push(message.type === "prewarm" ? { ...message, type: "prewarm", target } : message);
      continue;
    }
    if (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME) {
      clear_pending_for(message.type);
      latest_index_by_target.set(message.type, result.length);
      result.push(message);
      continue;
    }
    if (message.type === "hide") {
      const targets = resolve_hide_targets(message.target);
      if (message.destroy === true) {
        for (const target of targets) {
          for (let i = 0; i < result.length; i += 1) {
            const item = result[i];
            if (!item) continue;
            const item_target = item.type === "prewarm"
              ? resolve_prewarm_target(item.target)
              : (item.type === "hide" ? item.target : item.type);
            if (item_target === target) {
              result[i] = null;
            }
          }
          latest_index_by_target.delete(target);
        }
        result.push(message);
      } else {
        // 全局 hide(all/空) 或已标记 forceNativeHide 的隐藏指令在拆成逐槽消息时必须保留强制真隐藏语义。
        const force_native_hide = message.forceNativeHide === true || is_global_hide_target(message.target);
        for (const target of targets) {
          clear_pending_for(target);
          latest_index_by_target.set(target, result.length);
          result.push(force_native_hide
            ? { type: "hide", target, destroy: false, forceNativeHide: true }
            : { type: "hide", target, destroy: false });
        }
      }
    }
  }
  return result.filter(Boolean);
}

// 判断 hide 目标是否表示全局广播隐藏（缺省/空串/"all"）。
function is_global_hide_target(target) {
  return target === undefined || target === null || target === "" || target === "all";
}

// 解析 hide 指令作用的目标槽位列表。
function resolve_hide_targets(target) {
  if (target === TARGET_CHAMP_SELECT || target === TARGET_IN_GAME) return [target];
  if (is_global_hide_target(target)) {
    return [...VALID_TARGETS];
  }
  return [];
}

// 空错误兜底函数，防止 HTTP 流销毁后底层 socket 异步发出 error 事件导致主进程未捕获异常。
function ignore_stream_error() {}

// 精准解绑本模块注册的单个流事件监听，避免无参 removeAllListeners 误删 Node 内部或调用方监听。
function detach_stream_listener(stream, event_name, listener) {
  if (!stream || typeof listener !== "function") return;
  if (typeof stream.off === "function") {
    stream.off(event_name, listener);
  } else if (typeof stream.removeListener === "function") {
    stream.removeListener(event_name, listener);
  }
}

// 为流挂载去重后的空 error 兜底监听，防止流排空或销毁期间底层异步 error 成为未捕获异常。
function attach_ignore_stream_error(stream) {
  if (!stream) return;
  detach_stream_listener(stream, "error", ignore_stream_error);
  stream.on?.("error", ignore_stream_error);
}

// 安全销毁 http.ClientRequest / http.IncomingMessage：仅移除本模块注册的业务监听、挂载空 error 兜底后再 destroy。
function safely_destroy_stream(stream, owned_listeners = []) {
  if (!stream) return;
  for (const [event_name, listener] of owned_listeners) {
    detach_stream_listener(stream, event_name, listener);
  }
  attach_ignore_stream_error(stream);
  stream.destroy?.();
}

// 将准备发送给渲染页的载荷序列化为去重键，失败时返回空串以退回保守发送。
function serialize_payload_key(payload) {
  if (!payload || typeof payload !== "object") return "";
  try {
    return JSON.stringify(payload);
  } catch (_) {
    return "";
  }
}

// 判断窗口是否支持 setOpacity，以决定是否具备 opacity 软显隐能力。
function supports_opacity_toggle(win) {
  return typeof win?.setOpacity === "function";
}

// 规整 GPU 合成特性状态文本（仅保留受限特性枚举字符，绝不输出驱动/硬件等隐私信息）。
function format_gpu_compositing_state(gpu_status) {
  if (!gpu_status || typeof gpu_status !== "object") return "unavailable";
  const raw = typeof gpu_status.gpu_compositing === "string"
    ? gpu_status.gpu_compositing.trim().toLowerCase()
    : "";
  if (!raw) return "missing";
  return /^[a-z0-9_-]{1,48}$/.test(raw) ? raw : "unknown";
}

// 判断 GPU 特性状态是否明确确认启用硬件合成；软渲染、禁用、缺字段或未知状态均按不可确认处理。
function is_gpu_compositing_confirmed(gpu_status) {
  const state = format_gpu_compositing_state(gpu_status);
  return state === "enabled" || state === "enabled_on" || state === "enabled_force";
}

// 规整 GPU 探测异常摘要（仅保留受限安全字符，排除本地路径/驱动等潜在隐私信息）。
function format_gpu_probe_error(error) {
  const raw = typeof error?.message === "string" ? error.message.trim() : "";
  if (!raw) return "unknown";
  return /^[A-Za-z0-9 _.-]{1,80}$/.test(raw) ? raw : "unknown";
}

// 在 Electron 运行时读取 app.getGPUFeatureStatus()；非 Electron 环境返回 { available: false } 表示不启用运行时探测。
function read_electron_gpu_feature_status() {
  if (!process?.versions?.electron) {
    return { available: false, status: undefined, error: null };
  }
  try {
    const electron_mod = require("electron");
    if (typeof electron_mod?.app?.getGPUFeatureStatus !== "function") {
      return { available: true, status: null, error: null };
    }
    return { available: true, status: electron_mod.app.getGPUFeatureStatus(), error: null };
  } catch (error) {
    return { available: true, status: null, error };
  }
}

// 统计流分片字节数，兼容 Buffer、字符串及测试桩对象。
function measure_chunk_bytes(chunk) {
  if (typeof chunk === "string") return Buffer.byteLength(chunk, "utf8");
  if (Buffer.isBuffer(chunk)) return chunk.length;
  return Number(chunk?.length) || 0;
}

// 创建海斗叠加窗主进程控制器。
function create_mayhem_overlay_controller({
  BrowserWindow,
  screen,
  http: http_client = http,
  https: https_client = https,
  isPackaged = false,
  hardwareAccelerationDisabled = false,
  getGpuFeatureStatus,
  getBackendReady,
  pagePaths = OVERLAY_PAGE_PATHS,
  streamPath = OVERLAY_STREAM_PATH,
  preloadPath = path.join(__dirname, "overlay-preload.cjs"),
  initialBackoffMs = DEFAULT_INITIAL_BACKOFF_MS,
  maxBackoffMs = DEFAULT_MAX_BACKOFF_MS,
  backoffFactor = DEFAULT_BACKOFF_FACTOR,
  connectTimeoutMs = DEFAULT_CONNECT_TIMEOUT_MS,
  pageRetryCooldownMs = DEFAULT_PAGE_RETRY_COOLDOWN_MS,
  setTimeoutFn = setTimeout,
  clearTimeoutFn = clearTimeout,
  now = Date.now,
  log,
  reportPresentTiming,
} = {}) {
  const effective_page_paths = Object.freeze({
    [TARGET_CHAMP_SELECT]: typeof pagePaths?.[TARGET_CHAMP_SELECT] === "string"
      ? pagePaths[TARGET_CHAMP_SELECT]
      : OVERLAY_PAGE_PATHS[TARGET_CHAMP_SELECT],
    [TARGET_IN_GAME]: typeof pagePaths?.[TARGET_IN_GAME] === "string"
      ? pagePaths[TARGET_IN_GAME]
      : OVERLAY_PAGE_PATHS[TARGET_IN_GAME],
  });

  const slots = {
    [TARGET_CHAMP_SELECT]: create_empty_slot(TARGET_CHAMP_SELECT),
    [TARGET_IN_GAME]: create_empty_slot(TARGET_IN_GAME),
  };

  let started = false;
  let disposed = false;
  let reconnect_attempt = 0;
  let reconnect_timer = null;
  let connect_timer = null;
  let active_request = null;
  let active_request_listeners = [];
  let active_response = null;
  let active_response_listeners = [];
  const draining_streams = new Set();
  let stream_generation = 0;
  // 连续相同断开原因的日志去重状态，防止持续 404/403 每 30s 重复刷屏。
  let last_disconnect_reason = "";
  let consecutive_same_disconnects = 0;
  let suppressed_disconnect_logs = 0;
  let max_backoff_summary_logged = false;
  // 首次建窗 GPU 降级日志防重标记（正常降级与探测抛错统一收口）。
  let gpu_fallback_logged = false;
  // R329 T59：首显呈现耗时诊断限流状态（仅在隐藏→显示边沿上报，至少间隔 150ms 且每分钟不超过 30 条）。
  let last_present_timing_at = 0;
  let present_timing_window_start = 0;
  let present_timing_window_count = 0;

  function create_empty_slot(target) {
    return {
      target,
      window: null,
      state: "idle", // idle | loading | ready | failed
      visible_desired: false,
      presented: false,
      opacity_mode: false,
      opacity: 1,
      latest_payload: null,
      latest_bounds: null,
      last_applied_bounds: null,
      last_sent_payload_key: "",
      dpi_scale: 0,
      load_token: 0,
      failed_at: 0,
      present_started_at: 0,
      present_prewarm_hit: false,
      present_state_to_sse_ms: 0,
      present_hero_cache_hit: false,
    };
  }

  // R329 T59：上报局内叠加窗从 SSE 到达至呈现的限流脱敏耗时事件（绝不阻塞或抛错干扰渲染）。
  function emit_present_timing(slot, use_opacity) {
    if (typeof reportPresentTiming !== "function" || slot.target !== TARGET_IN_GAME) return;
    const ts = now();
    if (last_present_timing_at > 0 && ts - last_present_timing_at < 150) return;
    if (present_timing_window_start <= 0 || ts - present_timing_window_start >= 60000) {
      present_timing_window_start = ts;
      present_timing_window_count = 0;
    }
    if (present_timing_window_count >= 30) return;
    last_present_timing_at = ts;
    present_timing_window_count += 1;

    const payload = slot.latest_payload || {};
    const raw_state_to_sse = Number.isFinite(payload.stateToSseMs)
      ? payload.stateToSseMs
      : slot.present_state_to_sse_ms;
    const state_to_sse_ms = Number.isFinite(raw_state_to_sse)
      ? Math.max(0, Math.min(60000, Math.round(raw_state_to_sse)))
      : 0;
    const hero_cache_hit = typeof payload.heroCacheHit === "boolean"
      ? payload.heroCacheHit
      : Boolean(slot.present_hero_cache_hit);
    const sse_to_present_ms = slot.present_started_at > 0
      ? Math.max(0, Math.min(60000, Math.round(ts - slot.present_started_at)))
      : 0;
    try {
      reportPresentTiming({
        event: "mayhem_overlay_present_timing",
        reason: "presented",
        state_to_sse_ms,
        sse_to_present_ms,
        prewarm_hit: Boolean(slot.present_prewarm_hit),
        opacity_mode: Boolean(use_opacity),
        hero_cache_hit,
      });
    } catch {
      // 诊断上报异常绝不影响叠加窗正常呈现。
    }
  }

  // 探测当前 GPU 合成特性状态，仅提取规整后的特性枚举值或脱敏错误摘要，供建窗判定与一次性降级日志使用。
  function probe_gpu_compositing_state() {
    if (hardwareAccelerationDisabled) {
      return { confirmed: false, state_label: "hardware_acceleration_disabled", error_detail: "" };
    }
    if (typeof getGpuFeatureStatus === "function") {
      try {
        const status = getGpuFeatureStatus();
        return {
          confirmed: is_gpu_compositing_confirmed(status),
          state_label: format_gpu_compositing_state(status),
          error_detail: "",
        };
      } catch (error) {
        return {
          confirmed: false,
          state_label: "probe_error",
          error_detail: format_gpu_probe_error(error),
        };
      }
    }
    const electron_probe = read_electron_gpu_feature_status();
    if (!electron_probe.available) {
      return { confirmed: true, state_label: "unprobed", error_detail: "" };
    }
    if (electron_probe.error) {
      return {
        confirmed: false,
        state_label: "probe_error",
        error_detail: format_gpu_probe_error(electron_probe.error),
      };
    }
    return {
      confirmed: is_gpu_compositing_confirmed(electron_probe.status),
      state_label: format_gpu_compositing_state(electron_probe.status),
      error_detail: "",
    };
  }

  // 首次建窗检测到 GPU 合成降级或探测抛错时记录一次性脱敏日志，避免多次建窗重复刷屏。
  function log_gpu_fallback_once(state_label, error_detail = "") {
    if (gpu_fallback_logged) return;
    gpu_fallback_logged = true;
    const detail_suffix = error_detail ? `，detail=${error_detail}` : "";
    log?.(`海斗叠加窗检测到 GPU 合成降级（gpu_compositing=${state_label}${detail_suffix}），局内叠加窗回退 hide/showInactive。`);
  }

  // 判断当前运行环境是否明确启用 GPU 合成：禁用硬件加速或无法确认 GPU 合成时一律回退 hide/showInactive，
  // 避免 Windows 软渲染透明窗（UpdateLayeredWindow）与 SetLayeredWindowAttributes 冲突导致不可见/黑框。
  function resolve_gpu_compositing_confirmed() {
    const probe = probe_gpu_compositing_state();
    if (!probe.confirmed) {
      log_gpu_fallback_once(probe.state_label, probe.error_detail);
      return false;
    }
    return true;
  }

  // opacity 软隐藏仅用于局内三选一叠加窗且确认启用 GPU 合成；选人阶段及软渲染环境一律走 hide/showInactive。
  function can_use_opacity_for_target(target) {
    return target === TARGET_IN_GAME && resolve_gpu_compositing_confirmed();
  }

  function should_use_opacity_window(slot, win) {
    return Boolean(slot?.opacity_mode) && supports_opacity_toggle(win);
  }

  function clear_timers() {
    if (reconnect_timer !== null) {
      clearTimeoutFn(reconnect_timer);
      reconnect_timer = null;
    }
    if (connect_timer !== null) {
      clearTimeoutFn(connect_timer);
      connect_timer = null;
    }
  }

  // 清理所有尚未自然排空结束的非 200 / 非 SSE 响应流，避免重连或销毁时残留连接。
  function destroy_draining_streams() {
    for (const entry of [...draining_streams]) {
      entry.destroy();
    }
    draining_streams.clear();
  }

  // 优雅排空非 200 或非 SSE 响应体，使底层连接正常触发 end 并释放；超限、重连或 dispose 时强制销毁。
  function track_draining_response(request, response) {
    if (!response) {
      if (request) safely_destroy_stream(request);
      return;
    }
    let settled = false;
    let drained_bytes = 0;
    const drain_listeners = [];

    const detach_drain_listeners = () => {
      for (const [event_name, listener] of drain_listeners) {
        detach_stream_listener(response, event_name, listener);
      }
      drain_listeners.length = 0;
    };

    const finish_drain = () => {
      if (settled) return;
      settled = true;
      draining_streams.delete(entry);
      detach_drain_listeners();
    };

    const destroy_drain = () => {
      if (settled) return;
      settled = true;
      draining_streams.delete(entry);
      const listeners_snapshot = [...drain_listeners];
      drain_listeners.length = 0;
      safely_destroy_stream(response, listeners_snapshot);
      if (request) safely_destroy_stream(request);
    };

    const entry = { destroy: destroy_drain };
    draining_streams.add(entry);

    attach_ignore_stream_error(response);
    if (request) attach_ignore_stream_error(request);

    const on_drain_data = (chunk) => {
      drained_bytes += measure_chunk_bytes(chunk);
      if (drained_bytes > MAX_REJECTED_RESPONSE_BYTES) {
        destroy_drain();
      }
    };
    const on_drain_end = () => finish_drain();
    const on_drain_close = () => finish_drain();

    drain_listeners.push(
      ["data", on_drain_data],
      ["end", on_drain_end],
      ["close", on_drain_close],
    );
    response.on?.("data", on_drain_data);
    response.on?.("end", on_drain_end);
    response.on?.("close", on_drain_close);
    response.resume?.();
  }

  function abort_active_stream() {
    stream_generation += 1;
    if (connect_timer !== null) {
      clearTimeoutFn(connect_timer);
      connect_timer = null;
    }
    const response = active_response;
    const response_listeners = active_response_listeners;
    const request = active_request;
    const request_listeners = active_request_listeners;
    active_response = null;
    active_response_listeners = [];
    active_request = null;
    active_request_listeners = [];
    if (response) {
      safely_destroy_stream(response, response_listeners);
    }
    if (request) {
      safely_destroy_stream(request, request_listeners);
    }
    destroy_draining_streams();
  }

  function hide_slot(target, { force_native_hide = false } = {}) {
    const slot = slots[target];
    if (!slot) return;
    slot.visible_desired = false;
    slot.present_started_at = 0;
    slot.present_prewarm_hit = false;
    slot.present_state_to_sse_ms = 0;
    slot.present_hero_cache_hit = false;
    const was_presented = slot.presented;
    slot.presented = false;
    // 无论窗口是否已就绪，隐藏都先清空待发帧缓存与去重键，防止未就绪期或再次出现时残留旧帧。
    const had_payload = slot.latest_payload !== null;
    slot.latest_payload = null;
    slot.last_sent_payload_key = "";
    const win = slot.window;
    if (!win || win.isDestroyed?.()) {
      if (win) slot.window = null;
      slot.opacity = slot.opacity_mode ? 0 : 1;
      return;
    }
    const use_opacity = should_use_opacity_window(slot, win);
    // 仅局内三选一正常收起使用 opacity 软隐藏；选人阶段、切后台、SSE 断线、全局隐藏或降级模式必须真正调用 win.hide()。
    const soft_hide_with_opacity = use_opacity && !force_native_hide;
    if (use_opacity && (was_presented || slot.opacity !== 0)) {
      // 先瞬时将透明度置 0（0ms 瞬隐，防旧卡残影与 DWM 过渡动画），再通知页面清空旧卡片。
      win.setOpacity(0);
      slot.opacity = 0;
    }
    // 隐藏时同步通知已就绪渲染页清空旧卡片，避免下次显示瞬间闪出上轮旧数据。
    if (slot.state === "ready" && had_payload) {
      win.webContents?.send?.(OVERLAY_UPDATE_CHANNEL, { type: "hide", target, destroy: false });
    }
    if (!soft_hide_with_opacity && win.isVisible?.() !== false) {
      win.hide?.();
    }
  }

  function hide_all_windows() {
    for (const target of VALID_TARGETS) {
      // 后端断连期间强制真正隐藏全部叠加窗，避免透明顶层 HWND 残留在游戏或客户端上方。
      hide_slot(target, { force_native_hide: true });
    }
  }

  function destroy_slot(target, { preserve_failure = false } = {}) {
    const slot = slots[target];
    if (!slot) return;
    slot.load_token += 1;
    slot.visible_desired = false;
    slot.presented = false;
    slot.present_started_at = 0;
    slot.present_prewarm_hit = false;
    slot.present_state_to_sse_ms = 0;
    slot.present_hero_cache_hit = false;
    slot.opacity_mode = false;
    slot.opacity = 1;
    slot.latest_payload = null;
    slot.latest_bounds = null;
    slot.last_applied_bounds = null;
    slot.last_sent_payload_key = "";
    slot.dpi_scale = 0;
    const win = slot.window;
    slot.window = null;
    if (preserve_failure) {
      slot.state = "failed";
      slot.failed_at = now();
    } else {
      slot.state = "idle";
      slot.failed_at = 0;
    }
    if (win && !win.isDestroyed?.()) {
      win.destroy?.();
    }
  }

  function destroy_all_windows() {
    for (const target of VALID_TARGETS) {
      destroy_slot(target);
    }
  }

  function apply_window_bounds(slot, bounds) {
    const win = slot.window;
    if (!win || win.isDestroyed?.() || !bounds) return;
    if (!is_same_bounds(slot.last_applied_bounds, bounds)) {
      win.setBounds?.(bounds);
      slot.last_applied_bounds = { ...bounds };
    }
  }

  // 为局内叠加页补齐主进程已掌握的 DPI 与实际窗口 DIP 安全带尺寸，避免隐藏预建窗、多屏异 DPI 或高 DPI 首帧错算缩放。
  function build_renderer_payload(slot) {
    const payload = slot.latest_payload;
    if (!payload || slot.target !== TARGET_IN_GAME) {
      return payload;
    }
    const need_dpi = !(normalize_dpi_scale(payload.dpiScale) > 0) && slot.dpi_scale > 0;
    const existing_dip = normalize_physical_rect(payload.overlayRectDip);
    const target_dip = slot.latest_bounds;
    const need_dip = Boolean(target_dip) && (
      !existing_dip
      || existing_dip.x !== target_dip.x
      || existing_dip.y !== target_dip.y
      || existing_dip.width !== target_dip.width
      || existing_dip.height !== target_dip.height
    );
    if (!need_dpi && !need_dip) {
      return payload;
    }
    const enriched = { ...payload };
    if (need_dpi) {
      enriched.dpiScale = slot.dpi_scale;
    }
    if (need_dip) {
      enriched.overlayRectDip = {
        x: target_dip.x,
        y: target_dip.y,
        w: target_dip.width,
        h: target_dip.height,
      };
    }
    return enriched;
  }

  function present_ready_slot(slot) {
    const win = slot.window;
    if (disposed || !win || win.isDestroyed?.() || slot.state !== "ready") return;
    const use_opacity = should_use_opacity_window(slot, win);
    if (!slot.visible_desired || !slot.latest_bounds) {
      const was_presented = slot.presented;
      slot.presented = false;
      slot.last_sent_payload_key = "";
      if (use_opacity && (was_presented || slot.opacity !== 0)) {
        win.setOpacity(0);
        slot.opacity = 0;
      }
      if ((!use_opacity || !slot.latest_bounds) && win.isVisible?.()) {
        win.hide?.();
      }
      return;
    }

    const need_present = !slot.presented;
    const already_native_visible = Boolean(win.isVisible?.());

    // 从隐藏进入显示前先确保不透明度为 0，完成定位与内容推送后再瞬时置 1，避免闪烁旧内容或旧位置。
    if (need_present && use_opacity && (!already_native_visible || slot.opacity !== 0)) {
      win.setOpacity(0);
      slot.opacity = 0;
    }

    apply_window_bounds(slot, slot.latest_bounds);

    if (slot.latest_payload !== null) {
      const renderer_payload = build_renderer_payload(slot);
      const payload_key = serialize_payload_key(renderer_payload);
      if (need_present || !payload_key || payload_key !== slot.last_sent_payload_key) {
        win.webContents?.send?.(OVERLAY_UPDATE_CHANNEL, renderer_payload);
        slot.last_sent_payload_key = payload_key;
      }
    }

    if (need_present) {
      win.setAlwaysOnTop?.(true, "screen-saver");
      win.setIgnoreMouseEvents?.(true);
      if (!already_native_visible) {
        // 首次显示配合 thickFrame:false + opacity:0 调用 showInactive，不抢焦点且禁用 DWM 淡入过渡。
        win.showInactive?.();
      } else {
        // 软隐藏后窗口句柄保持常驻，仅提层并 setOpacity(1) 瞬显，避免再次触发 Windows DWM ShowWindow 淡入。
        win.moveTop?.();
      }
      if (use_opacity) {
        win.setOpacity(1);
        slot.opacity = 1;
      }
      slot.presented = true;
      emit_present_timing(slot, use_opacity);
      slot.present_started_at = 0;
    }
  }

  function create_and_load_slot_window(slot, page_url, allowed_origin, initial_bounds, { is_placeholder = false } = {}) {
    if (disposed || typeof BrowserWindow !== "function") return;
    const bounds = initial_bounds || slot.latest_bounds;
    if (!bounds) return;

    const load_token = ++slot.load_token;
    const enable_opacity_mode = can_use_opacity_for_target(slot.target);
    slot.state = "loading";
    slot.presented = false;
    slot.opacity_mode = enable_opacity_mode;
    slot.opacity = enable_opacity_mode ? 0 : 1;
    slot.last_sent_payload_key = "";
    slot.last_applied_bounds = is_placeholder ? null : { ...bounds };

    const window_options = {
      x: bounds.x,
      y: bounds.y,
      width: bounds.width,
      height: bounds.height,
      show: false,
      thickFrame: false,
      backgroundColor: "#00000000",
      frame: false,
      transparent: true,
      resizable: false,
      movable: false,
      minimizable: false,
      maximizable: false,
      skipTaskbar: true,
      fullscreenable: false,
      focusable: false,
      hasShadow: false,
      alwaysOnTop: true,
      webPreferences: {
        nodeIntegration: false,
        contextIsolation: true,
        sandbox: true,
        webSecurity: true,
        devTools: !isPackaged,
        backgroundThrottling: false,
        spellcheck: false,
        preload: preloadPath,
      },
    };
    // 仅在启用 opacity 软隐藏（局内三选一且确认 GPU 合成）时传入 opacity:0；
    // 软渲染/禁用硬件加速及选人阶段不传 opacity，防止 Windows 触发 SetLayeredWindowAttributes 与 UpdateLayeredWindow 冲突。
    if (enable_opacity_mode) {
      window_options.opacity = 0;
    }
    const win = new BrowserWindow(window_options);
    slot.window = win;

    win.setAlwaysOnTop?.(true, "screen-saver");
    win.setIgnoreMouseEvents?.(true);
    win.webContents?.setWindowOpenHandler?.(() => ({ action: "deny" }));
    win.webContents?.on?.("will-prevent-unload", (event) => event?.preventDefault?.());
    win.webContents?.on?.("will-navigate", (event, target_url) => {
      const parsed = parse_safe_url(target_url);
      if (!parsed || parsed.origin !== allowed_origin) {
        event?.preventDefault?.();
      }
    });

    let load_error_reason = "";
    const mark_load_error = (reason) => {
      if (!load_error_reason) load_error_reason = reason;
    };

    win.webContents?.on?.("did-navigate", (_event, _url, http_response_code) => {
      if (typeof http_response_code === "number" && http_response_code !== -1 && (http_response_code < 200 || http_response_code >= 300)) {
        mark_load_error(`HTTP ${http_response_code}`);
      }
    });
    win.webContents?.on?.("did-fail-load", (_event, error_code, error_description, _url, is_main_frame) => {
      if (is_main_frame === false) return;
      mark_load_error(`did-fail-load ${error_code}${error_description ? ` ${error_description}` : ""}`);
    });
    win.on?.("closed", () => {
      if (slot.window === win) {
        slot.window = null;
        slot.presented = false;
        slot.opacity_mode = false;
        slot.opacity = 1;
        slot.last_sent_payload_key = "";
        slot.last_applied_bounds = null;
        if (slot.state !== "failed") slot.state = "idle";
      }
    });
    win.webContents?.on?.("render-process-gone", (_event, details) => {
      if (slot.window !== win) return;
      log?.(`海斗叠加窗渲染进程异常退出（${slot.target}：${details?.reason || "unknown"}），已清理等待重建。`);
      destroy_slot(slot.target);
    });

    const handle_load_failure = (reason) => {
      if (disposed || slot.load_token !== load_token || slot.window !== win) return;
      log?.(`海斗叠加窗页面未就绪（${slot.target}：${reason}），保持不显示。`);
      destroy_slot(slot.target, { preserve_failure: true });
    };

    let load_promise;
    try {
      load_promise = Promise.resolve(win.loadURL(page_url));
    } catch (error) {
      handle_load_failure(error?.message || "loadURL 同步失败");
      return;
    }

    load_promise.then(
      () => {
        if (disposed || slot.load_token !== load_token || slot.window !== win || win.isDestroyed?.()) return;
        if (load_error_reason) {
          handle_load_failure(load_error_reason);
          return;
        }
        slot.state = "ready";
        slot.failed_at = 0;
        present_ready_slot(slot);
      },
      (error) => {
        handle_load_failure(load_error_reason || error?.message || "loadURL 失败");
      },
    );
  }

  // 根据物理矩形与换算后 DIP 矩形记录有效 DPI 比例，供后续帧或渲染页直接复用，免首帧再探测。
  // 当已有精确传入的 dpi_scale 且推算值仅因整数取整产生微小误差（<=0.05）时，保留原精确值避免舍入漂移。
  function remember_slot_dpi_scale(slot, payload, dip_bounds) {
    const direct_dpi = resolve_payload_dpi_scale(payload);
    if (direct_dpi > 0) {
      slot.dpi_scale = direct_dpi;
      return;
    }
    if (!dip_bounds || dip_bounds.width <= 0) return;
    let phys = null;
    if (slot.target === TARGET_IN_GAME) {
      phys = normalize_physical_rect(payload?.overlayRect)
        || compute_in_game_band_physical_rect(normalize_physical_rect(payload?.gameRect), resolve_card_count(payload));
    } else if (slot.target === TARGET_CHAMP_SELECT) {
      phys = normalize_physical_rect(payload?.clientRect);
    }
    if (phys && phys.width > 0) {
      const derived = normalize_dpi_scale(phys.width / dip_bounds.width);
      if (derived > 0 && (slot.dpi_scale <= 0 || Math.abs(derived - slot.dpi_scale) > 0.05)) {
        slot.dpi_scale = derived;
      }
    }
  }

  // 进入海斗对局时预建 show:false 隐藏叠加窗并预加载页面资源；首轮到达时直接复用并 showInactive，零冷建窗延迟。
  function handle_prewarm_message(target, payload = {}) {
    const resolved_target = resolve_prewarm_target(target);
    const slot = slots[resolved_target];
    if (!slot || disposed) return;
    // 若窗口已存在且处于可见态（或等待显示态），忽略迟到的 prewarm，避免覆盖当前活跃帧几何与 DPI。
    if (slot.visible_desired && slot.window && !slot.window.isDestroyed?.()) {
      return;
    }

    const direct_dpi = resolve_payload_dpi_scale(payload);
    if (direct_dpi > 0) {
      slot.dpi_scale = direct_dpi;
    }

    const computed_bounds = compute_overlay_bounds(resolved_target, payload, screen, slot.dpi_scale);
    if (computed_bounds) {
      remember_slot_dpi_scale(slot, payload, computed_bounds);
      slot.latest_bounds = computed_bounds;
    }

    if (slot.window && !slot.window.isDestroyed?.()) {
      // 窗口已存在时仅提前对齐隐藏窗几何，不重复创建、不抢焦点、不提前显示。
      if (computed_bounds && !slot.visible_desired) {
        apply_window_bounds(slot, computed_bounds);
      }
      return;
    }

    if (slot.state === "failed" && now() - slot.failed_at < pageRetryCooldownMs) {
      return;
    }

    const ready = getBackendReady?.();
    const page_path = effective_page_paths[resolved_target];
    const page_url = build_backend_url(ready?.baseUrl, page_path);
    if (!page_url) {
      log?.(`海斗叠加窗页面路径未就绪（${resolved_target}），跳过预建。`);
      return;
    }
    const allowed_origin = new URL(page_url).origin;
    slot.visible_desired = false;
    const is_placeholder = !computed_bounds;
    const initial_bounds = computed_bounds || DEFAULT_PREWARM_BOUNDS[resolved_target];
    create_and_load_slot_window(slot, page_url, allowed_origin, initial_bounds, { is_placeholder });
  }

  function handle_state_message(target, payload) {
    const slot = slots[target];
    if (!slot || disposed) return;

    // 兼容 { type: "in-game", visible: false, prewarm: true, ... } 形式的进局预热指令。
    if (payload.visible !== true && payload.prewarm === true) {
      handle_prewarm_message(target, payload);
      return;
    }

    // 选人与局内叠加窗均兼容 foreground:false 隐藏语义（缺省 foreground 视为前台可见）。
    const should_show = payload.visible === true && payload.foreground !== false;
    if (!should_show) {
      // 游戏/客户端切后台（foreground:false）时强制真正隐藏原生窗口，避免后台常驻顶层窗口。
      hide_slot(target, { force_native_hide: payload.foreground === false });
      return;
    }

    const bounds = compute_overlay_bounds(target, payload, screen, slot.dpi_scale);
    if (!bounds) {
      hide_slot(target, { force_native_hide: true });
      return;
    }
    remember_slot_dpi_scale(slot, payload, bounds);

    if (target === TARGET_IN_GAME && !slot.visible_desired) {
      slot.present_started_at = now();
      slot.present_prewarm_hit = Boolean(slot.window && !slot.window.isDestroyed?.() && slot.state === "ready");
      slot.present_state_to_sse_ms = Number.isFinite(payload.stateToSseMs) ? payload.stateToSseMs : 0;
      slot.present_hero_cache_hit = Boolean(payload.heroCacheHit);
    }
    slot.visible_desired = true;
    slot.latest_payload = payload;
    slot.latest_bounds = bounds;

    if (slot.window && !slot.window.isDestroyed?.()) {
      if (slot.state === "ready") {
        present_ready_slot(slot);
      }
      // loading 态下仅覆写最新 payload 与 bounds，绝不提前 showInactive。
      return;
    }

    if (slot.state === "failed" && now() - slot.failed_at < pageRetryCooldownMs) {
      return;
    }

    const ready = getBackendReady?.();
    const page_path = effective_page_paths[target];
    const page_url = build_backend_url(ready?.baseUrl, page_path);
    if (!page_url) {
      log?.(`海斗叠加窗页面路径未就绪（${target}），跳过创建。`);
      return;
    }
    const allowed_origin = new URL(page_url).origin;
    create_and_load_slot_window(slot, page_url, allowed_origin, bounds);
  }

  function handle_message(message) {
    if (disposed || !message || typeof message !== "object") return;
    if (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME) {
      handle_state_message(message.type, message);
      return;
    }
    if (message.type === "prewarm") {
      handle_prewarm_message(message.target, message);
      return;
    }
    if (message.type === "hide") {
      const targets = resolve_hide_targets(message.target);
      const force_native_hide = message.forceNativeHide === true || is_global_hide_target(message.target);
      for (const target of targets) {
        if (message.destroy === true) destroy_slot(target);
        else hide_slot(target, { force_native_hide });
      }
    }
  }

  function compute_next_backoff_ms() {
    const exponent = Math.max(0, reconnect_attempt);
    const delay = initialBackoffMs * Math.pow(backoffFactor, exponent);
    reconnect_attempt += 1;
    return Math.min(maxBackoffMs, Math.max(1, Math.round(delay)));
  }

  function mark_stream_healthy() {
    reconnect_attempt = 0;
    if (last_disconnect_reason) {
      if (suppressed_disconnect_logs > 0) {
        log?.(`海斗叠加窗 SSE 已恢复连接（期间已抑制 ${suppressed_disconnect_logs} 次 ${last_disconnect_reason} 重复断开日志）。`);
      } else {
        log?.("海斗叠加窗 SSE 已恢复连接。");
      }
      last_disconnect_reason = "";
      consecutive_same_disconnects = 0;
      suppressed_disconnect_logs = 0;
      max_backoff_summary_logged = false;
    }
  }

  function log_disconnect_throttled(reason, delay_ms) {
    if (reason !== last_disconnect_reason) {
      const prev_suppressed = suppressed_disconnect_logs;
      const prev_reason = last_disconnect_reason;
      last_disconnect_reason = reason;
      consecutive_same_disconnects = 1;
      suppressed_disconnect_logs = 0;
      max_backoff_summary_logged = false;
      const suppressed_hint = prev_suppressed > 0
        ? `（此前已抑制 ${prev_suppressed} 次 ${prev_reason} 重复日志）`
        : "";
      log?.(`海斗叠加窗 SSE 断开（${reason}），${delay_ms}ms 后重连${suppressed_hint}。`);
      return;
    }
    consecutive_same_disconnects += 1;
    // 连续相同断开原因仅在首次触达最大退避时汇总记录一次，后续保持静音直至原因变更或恢复连接。
    if (delay_ms >= maxBackoffMs && !max_backoff_summary_logged) {
      max_backoff_summary_logged = true;
      log?.(`海斗叠加窗 SSE 连续 ${consecutive_same_disconnects} 次因相同原因断开（${reason}），已达最大退避 ${delay_ms}ms，后续相同错误将抑制重复日志直至恢复。`);
      return;
    }
    suppressed_disconnect_logs += 1;
  }

  function schedule_reconnect(reason) {
    if (disposed || !started) return;
    if (reconnect_timer !== null) return;
    // 后端断连期间立即隐藏已显示的叠加窗，避免旧画面残留在游戏或客户端上方。
    hide_all_windows();
    const delay_ms = compute_next_backoff_ms();
    log_disconnect_throttled(reason, delay_ms);
    reconnect_timer = setTimeoutFn(() => {
      reconnect_timer = null;
      if (!disposed && started) connect_stream();
    }, delay_ms);
    reconnect_timer?.unref?.();
  }

  function connect_stream() {
    if (disposed || !started) return;
    abort_active_stream();

    const ready = getBackendReady?.();
    const stream_url = build_backend_url(ready?.baseUrl, streamPath);
    const token = typeof ready?.token === "string" ? ready.token : "";
    if (!stream_url || !token) {
      schedule_reconnect("后端连接信息未就绪");
      return;
    }

    const generation = stream_generation;
    const parsed_url = new URL(stream_url);
    const transport = parsed_url.protocol === "https:" ? https_client : http_client;
    let settled_disconnect = false;
    const on_disconnect = (reason) => {
      if (disposed || generation !== stream_generation || settled_disconnect) return;
      settled_disconnect = true;
      abort_active_stream();
      schedule_reconnect(reason);
    };
    // 非 200 或非 SSE 响应先交由优雅排空路径消费响应体并让连接自然 end，同时立即安排退避重连。
    const on_rejected_response = (response, reason) => {
      if (disposed || generation !== stream_generation || settled_disconnect) return;
      settled_disconnect = true;
      stream_generation += 1;
      if (connect_timer !== null) {
        clearTimeoutFn(connect_timer);
        connect_timer = null;
      }
      const owned_request = active_request;
      const owned_request_listeners = active_request_listeners;
      active_request = null;
      active_request_listeners = [];
      active_response = null;
      active_response_listeners = [];
      if (owned_request) {
        for (const [event_name, listener] of owned_request_listeners) {
          detach_stream_listener(owned_request, event_name, listener);
        }
      }
      track_draining_response(owned_request, response);
      schedule_reconnect(reason);
    };

    let request;
    try {
      // 传入字符串 URL（与仓库其余 http.request 调用习惯保持一致，兼容包装/代理层按字符串处理 URL）。
      request = transport.request(
        stream_url,
        {
          method: "GET",
          headers: {
            "X-Local-Token": token,
            Accept: "text/event-stream",
            "Cache-Control": "no-cache",
          },
        },
        (response) => {
          if (disposed || generation !== stream_generation) {
            attach_ignore_stream_error(response);
            response.resume?.();
            safely_destroy_stream(response);
            return;
          }
          if (connect_timer !== null) {
            clearTimeoutFn(connect_timer);
            connect_timer = null;
          }
          if (response.statusCode !== 200) {
            const status_code = response.statusCode;
            on_rejected_response(response, `HTTP ${status_code}`);
            return;
          }
          const content_type = String(response.headers?.["content-type"] || "").toLowerCase();
          if (!content_type.includes("text/event-stream")) {
            on_rejected_response(response, `非 SSE 响应类型 ${content_type || "unknown"}`);
            return;
          }
          // 响应头已到达，进入长连接 SSE 模式；清除 socket 超时避免空闲时误断。
          request?.setTimeout?.(0);
          active_response = response;
          response.setEncoding?.("utf8");

          const chunk_messages = [];
          const parser = create_sse_parser({
            on_event(sse_event) {
              // 收到任意合法 SSE 帧（包括 ready/heartbeat/业务数据）后复位退避与日志去重状态。
              mark_stream_healthy();
              const parsed_message = parse_overlay_sse_event(sse_event, log);
              if (parsed_message) chunk_messages.push(parsed_message);
            },
            on_comment() {
              // 收到服务端保活注释也说明 SSE 通道存活，复位退避与日志去重状态。
              mark_stream_healthy();
            },
            on_overflow() {
              log?.("海斗叠加窗 SSE 帧缓冲超限，触发重连。");
              on_disconnect("帧缓冲超限");
            },
          });

          const on_response_data = (chunk) => {
            if (disposed || generation !== stream_generation) return;
            chunk_messages.length = 0;
            parser.feed(typeof chunk === "string" ? chunk : chunk.toString("utf8"));
            if (disposed || generation !== stream_generation) return;
            const coalesced = coalesce_batch_messages(chunk_messages);
            chunk_messages.length = 0;
            for (const message of coalesced) {
              handle_message(message);
            }
          };
          const on_response_end = () => on_disconnect("流结束");
          const on_response_close = () => on_disconnect("连接关闭");
          const on_response_error = (error) => on_disconnect(error?.message || "读取异常");

          active_response_listeners = [
            ["data", on_response_data],
            ["end", on_response_end],
            ["close", on_response_close],
            ["error", on_response_error],
          ];
          response.on("data", on_response_data);
          response.on("end", on_response_end);
          response.on("close", on_response_close);
          response.on("error", on_response_error);
        },
      );
    } catch (error) {
      on_disconnect(error?.message || "发起连接失败");
      return;
    }

    // 若 transport.request 内部同步触发了断开或控制器已销毁，不得再把过期 request 挂回或重挂 connect_timer。
    if (disposed || generation !== stream_generation) {
      safely_destroy_stream(request);
      return;
    }

    const on_request_error = (error) => on_disconnect(error?.message || "请求异常");
    active_request = request;
    active_request_listeners = [["error", on_request_error]];
    request.on?.("error", on_request_error);
    if (active_response) {
      // 响应已在 transport.request 内部同步到达，补清 socket 超时且不再挂连接超时定时器。
      request.setTimeout?.(0);
    } else {
      connect_timer = setTimeoutFn(() => {
        connect_timer = null;
        on_disconnect("连接超时");
      }, connectTimeoutMs);
      connect_timer?.unref?.();
    }

    request.end?.();
  }

  function start() {
    if (disposed || started) return;
    started = true;
    if (hardwareAccelerationDisabled) {
      log?.("海斗叠加窗已启动（注意：硬件加速已禁用，透明窗口可能存在渲染兼容性降级）。");
    }
    connect_stream();
  }

  function dispose() {
    if (disposed) return;
    disposed = true;
    started = false;
    clear_timers();
    abort_active_stream();
    destroy_all_windows();
  }

  function get_state() {
    return {
      started,
      disposed,
      reconnectAttempt: reconnect_attempt,
      windows: {
        [TARGET_CHAMP_SELECT]: Boolean(slots[TARGET_CHAMP_SELECT].window && !slots[TARGET_CHAMP_SELECT].window.isDestroyed?.()),
        [TARGET_IN_GAME]: Boolean(slots[TARGET_IN_GAME].window && !slots[TARGET_IN_GAME].window.isDestroyed?.()),
      },
      slotStates: {
        [TARGET_CHAMP_SELECT]: slots[TARGET_CHAMP_SELECT].state,
        [TARGET_IN_GAME]: slots[TARGET_IN_GAME].state,
      },
    };
  }

  function prewarm(target = TARGET_IN_GAME, payload = {}) {
    handle_prewarm_message(target, payload);
  }

  return {
    start,
    dispose,
    prewarm,
    handleMessage: handle_message,
    getState: get_state,
  };
}

module.exports = {
  OVERLAY_STREAM_PATH,
  OVERLAY_UPDATE_CHANNEL,
  OVERLAY_PAGE_PATHS,
  IN_GAME_BAND_GEOMETRY,
  TARGET_CHAMP_SELECT,
  TARGET_IN_GAME,
  normalizePhysicalRect: normalize_physical_rect,
  computeInGameBandPhysicalRect: compute_in_game_band_physical_rect,
  convertPhysicalRectToDip: convert_physical_rect_to_dip,
  computeOverlayBounds: compute_overlay_bounds,
  coalesceBatchMessages: coalesce_batch_messages,
  createSseParser: create_sse_parser,
  createMayhemOverlayController: create_mayhem_overlay_controller,
};
