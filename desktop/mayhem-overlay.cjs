"use strict";

// R325 T12：海斗实时助手 Electron 叠加窗主进程控制器（延迟 require 加载）。
// 职责边界：
// - 主进程直连后端 SSE `GET /api/mayhem/overlay-stream`（携带 X-Local-Token 鉴权）；
// - 按消息 type 管理两个透明、无边框、置顶、不抢焦点、点击穿透、不进任务栏的叠加窗：
//   champ-select（选人客户端叠加）与 in-game（局内海克斯卡片正上方安全带）；
// - 首次收到合法 visible:true 时按需创建窗口，叠加页未就绪（加载中/4xx/5xx/失败）时不显示；
// - 平时 hide() 释放 DWM 合成压力，destroy:true 或离局/关主窗/更新/退出时彻底 destroy()；
// - SSE 断线指数退避重连，最新态覆盖，无任何常驻轮询。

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

// 局内海克斯卡片正上方安全带跨分辨率几何参数（见 video-analysis.md §3.1/§6 与 T7 §一.1）。
const IN_GAME_BAND_GEOMETRY = Object.freeze({
  cardWidthRatio: 0.1665,
  cardGapRatio: 0.0264,
  topRatio: 0.065,
  bottomRatio: 0.168,
  aspectRatio: 16 / 9,
  minCards: 2,
  maxCards: 4,
  defaultCards: 3,
});

const DEFAULT_INITIAL_BACKOFF_MS = 1000;
const DEFAULT_MAX_BACKOFF_MS = 30_000;
const DEFAULT_BACKOFF_FACTOR = 2;
const DEFAULT_CONNECT_TIMEOUT_MS = 10_000;
const DEFAULT_PAGE_RETRY_COOLDOWN_MS = 30_000;
const MAX_SSE_BUFFER_CHARS = 512 * 1024;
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

// 计算局内卡片正上方安全带的物理像素矩形（按高度 H 导出 16:9 虚拟参考宽并绕画面居中）。
function compute_in_game_band_physical_rect(game_rect, card_count = IN_GAME_BAND_GEOMETRY.defaultCards) {
  const normalized = normalize_physical_rect(game_rect);
  if (!normalized) return null;
  const count = Number.isInteger(card_count)
    && card_count >= IN_GAME_BAND_GEOMETRY.minCards
    && card_count <= IN_GAME_BAND_GEOMETRY.maxCards
    ? card_count
    : IN_GAME_BAND_GEOMETRY.defaultCards;
  const span = IN_GAME_BAND_GEOMETRY.cardWidthRatio * count + IN_GAME_BAND_GEOMETRY.cardGapRatio * (count - 1);
  const w_ref = Math.min(normalized.height * IN_GAME_BAND_GEOMETRY.aspectRatio, normalized.width / span);
  const band_width = Math.min(normalized.width, w_ref * span);
  const band_left = normalized.x + (normalized.width - band_width) / 2;
  const band_top = normalized.y + normalized.height * IN_GAME_BAND_GEOMETRY.topRatio;
  const band_height = normalized.height * (IN_GAME_BAND_GEOMETRY.bottomRatio - IN_GAME_BAND_GEOMETRY.topRatio);
  if (!Number.isFinite(band_left) || !Number.isFinite(band_top) || band_width <= 0 || band_height <= 0) {
    return null;
  }
  return {
    x: Math.round(band_left),
    y: Math.round(band_top),
    width: Math.max(1, Math.round(band_width)),
    height: Math.max(1, Math.round(band_height)),
  };
}

// 将屏幕物理像素矩形转换为 Electron BrowserWindow 所需的整数 DIP 矩形。
function convert_physical_rect_to_dip(phys_rect, screen_api) {
  const normalized = normalize_physical_rect(phys_rect);
  if (!normalized) return null;
  const rounded_phys = {
    x: Math.round(normalized.x),
    y: Math.round(normalized.y),
    width: Math.max(1, Math.round(normalized.width)),
    height: Math.max(1, Math.round(normalized.height)),
  };
  let dip_rect = rounded_phys;
  if (typeof screen_api?.screenToDipRect === "function") {
    const converted = screen_api.screenToDipRect(null, rounded_phys);
    if (converted && typeof converted === "object") {
      dip_rect = converted;
    }
  } else if (typeof screen_api?.getDisplayMatching === "function") {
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

// 按目标叠加窗类型计算最终 DIP bounds（选人覆盖全客户区，局内仅覆盖卡片上方安全带）。
function compute_overlay_bounds(target, payload, screen_api) {
  if (target === TARGET_CHAMP_SELECT) {
    const client_rect = normalize_physical_rect(payload?.clientRect);
    if (!client_rect) return null;
    return convert_physical_rect_to_dip(client_rect, screen_api);
  }
  if (target === TARGET_IN_GAME) {
    const band_rect = compute_in_game_band_physical_rect(payload?.gameRect, resolve_card_count(payload));
    if (!band_rect) return null;
    return convert_physical_rect_to_dip(band_rect, screen_api);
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

// 增量 SSE 帧解析器：兼容 \r\n 与 \n、跨 chunk 分片、注释行与多行 data 字段。
function create_sse_parser({ on_event, on_comment, on_overflow }) {
  let buffer = "";
  let event_name = "";
  let data_lines = [];

  function dispatch_current_event() {
    if (data_lines.length === 0) {
      event_name = "";
      return;
    }
    const event = {
      event: event_name || "message",
      data: data_lines.join("\n"),
    };
    event_name = "";
    data_lines = [];
    on_event(event);
  }

  function process_line(raw_line) {
    const line = raw_line.endsWith("\r") ? raw_line.slice(0, -1) : raw_line;
    if (line === "") {
      dispatch_current_event();
      return;
    }
    if (line.startsWith(":")) {
      on_comment?.(line.slice(1));
      return;
    }
    const colon_index = line.indexOf(":");
    const field = colon_index === -1 ? line : line.slice(0, colon_index);
    let value = colon_index === -1 ? "" : line.slice(colon_index + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    if (field === "event") {
      event_name = value;
    } else if (field === "data") {
      data_lines.push(value);
    }
  }

  return {
    feed(chunk) {
      if (typeof chunk !== "string" || chunk.length === 0) return;
      buffer += chunk;
      if (buffer.length > MAX_SSE_BUFFER_CHARS) {
        buffer = "";
        event_name = "";
        data_lines = [];
        on_overflow?.();
        return;
      }
      let start_index = 0;
      while (true) {
        const newline_index = buffer.indexOf("\n", start_index);
        if (newline_index === -1) break;
        process_line(buffer.slice(start_index, newline_index));
        start_index = newline_index + 1;
      }
      if (start_index > 0) {
        buffer = buffer.slice(start_index);
      }
    },
    reset() {
      buffer = "";
      event_name = "";
      data_lines = [];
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

// 对同一次 TCP chunk 内到达的多条消息按槽位执行最新态折叠，同时保留 destroy 语义边界。
function coalesce_batch_messages(messages) {
  const result = [];
  const latest_index_by_target = new Map();

  function clear_pending_for(target) {
    const previous_index = latest_index_by_target.get(target);
    if (previous_index !== undefined) {
      result[previous_index] = null;
      latest_index_by_target.delete(target);
    }
  }

  for (const message of messages) {
    if (!message) continue;
    if (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME) {
      clear_pending_for(message.type);
      latest_index_by_target.set(message.type, result.length);
      result.push(message);
      continue;
    }
    if (message.type === "hide") {
      const targets = resolve_hide_targets(message.target);
      if (message.destroy === true) {
        for (const target of targets) clear_pending_for(target);
        result.push(message);
      } else {
        for (const target of targets) {
          clear_pending_for(target);
          latest_index_by_target.set(target, result.length);
          result.push({ type: "hide", target, destroy: false });
        }
      }
    }
  }
  return result.filter(Boolean);
}

// 解析 hide 指令作用的目标槽位列表。
function resolve_hide_targets(target) {
  if (target === TARGET_CHAMP_SELECT || target === TARGET_IN_GAME) return [target];
  if (target === undefined || target === null || target === "" || target === "all") {
    return [...VALID_TARGETS];
  }
  return [];
}

// 创建海斗叠加窗主进程控制器。
function create_mayhem_overlay_controller({
  BrowserWindow,
  screen,
  http: http_client = http,
  https: https_client = https,
  isPackaged = false,
  hardwareAccelerationDisabled = false,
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
  let active_response = null;
  let stream_generation = 0;

  function create_empty_slot(target) {
    return {
      target,
      window: null,
      state: "idle", // idle | loading | ready | failed
      visible_desired: false,
      latest_payload: null,
      latest_bounds: null,
      last_applied_bounds: null,
      load_token: 0,
      failed_at: 0,
    };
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

  function abort_active_stream() {
    stream_generation += 1;
    if (connect_timer !== null) {
      clearTimeoutFn(connect_timer);
      connect_timer = null;
    }
    const response = active_response;
    const request = active_request;
    active_response = null;
    active_request = null;
    if (response) {
      response.removeAllListeners?.();
      response.destroy?.();
    }
    if (request) {
      request.removeAllListeners?.();
      request.destroy?.();
    }
  }

  function hide_slot(target) {
    const slot = slots[target];
    if (!slot) return;
    slot.visible_desired = false;
    const win = slot.window;
    if (!win || win.isDestroyed?.()) {
      if (win) slot.window = null;
      return;
    }
    win.hide?.();
  }

  function hide_all_windows() {
    for (const target of VALID_TARGETS) {
      hide_slot(target);
    }
  }

  function destroy_slot(target, { preserve_failure = false } = {}) {
    const slot = slots[target];
    if (!slot) return;
    slot.load_token += 1;
    slot.visible_desired = false;
    slot.latest_payload = null;
    slot.latest_bounds = null;
    slot.last_applied_bounds = null;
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

  function present_ready_slot(slot) {
    const win = slot.window;
    if (disposed || !win || win.isDestroyed?.() || slot.state !== "ready") return;
    if (!slot.visible_desired || !slot.latest_bounds) {
      if (win.isVisible?.()) win.hide?.();
      return;
    }
    if (slot.latest_payload !== null) {
      win.webContents?.send?.(OVERLAY_UPDATE_CHANNEL, slot.latest_payload);
    }
    apply_window_bounds(slot, slot.latest_bounds);
    const already_visible = Boolean(win.isVisible?.());
    if (!already_visible) {
      win.setAlwaysOnTop?.(true, "screen-saver");
      win.setIgnoreMouseEvents?.(true);
      win.showInactive?.();
    }
  }

  function create_and_load_slot_window(slot, page_url, allowed_origin) {
    if (disposed || typeof BrowserWindow !== "function") return;
    const bounds = slot.latest_bounds;
    if (!bounds) return;

    const load_token = ++slot.load_token;
    slot.state = "loading";
    slot.last_applied_bounds = { ...bounds };

    const win = new BrowserWindow({
      x: bounds.x,
      y: bounds.y,
      width: bounds.width,
      height: bounds.height,
      show: false,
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
    });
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

  function handle_state_message(target, payload) {
    const slot = slots[target];
    if (!slot || disposed) return;

    const should_show = payload.visible === true
      && (target !== TARGET_CHAMP_SELECT || payload.foreground !== false);
    if (!should_show) {
      hide_slot(target);
      return;
    }

    const bounds = compute_overlay_bounds(target, payload, screen);
    if (!bounds) {
      hide_slot(target);
      return;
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
    create_and_load_slot_window(slot, page_url, allowed_origin);
  }

  function handle_message(message) {
    if (disposed || !message || typeof message !== "object") return;
    if (message.type === TARGET_CHAMP_SELECT || message.type === TARGET_IN_GAME) {
      handle_state_message(message.type, message);
      return;
    }
    if (message.type === "hide") {
      const targets = resolve_hide_targets(message.target);
      for (const target of targets) {
        if (message.destroy === true) destroy_slot(target);
        else hide_slot(target);
      }
    }
  }

  function compute_next_backoff_ms() {
    const exponent = Math.max(0, reconnect_attempt);
    const delay = initialBackoffMs * Math.pow(backoffFactor, exponent);
    reconnect_attempt += 1;
    return Math.min(maxBackoffMs, Math.max(1, Math.round(delay)));
  }

  function schedule_reconnect(reason) {
    if (disposed || !started) return;
    if (reconnect_timer !== null) return;
    // 后端断连期间立即隐藏已显示的叠加窗，避免旧画面残留在游戏或客户端上方。
    hide_all_windows();
    const delay_ms = compute_next_backoff_ms();
    log?.(`海斗叠加窗 SSE 断开（${reason}），${delay_ms}ms 后重连。`);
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

    let request;
    try {
      request = transport.request(
        parsed_url,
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
            response.resume?.();
            response.destroy?.();
            return;
          }
          if (connect_timer !== null) {
            clearTimeoutFn(connect_timer);
            connect_timer = null;
          }
          if (response.statusCode !== 200) {
            const status_code = response.statusCode;
            response.resume?.();
            on_disconnect(`HTTP ${status_code}`);
            return;
          }
          const content_type = String(response.headers?.["content-type"] || "").toLowerCase();
          if (!content_type.includes("text/event-stream")) {
            response.resume?.();
            on_disconnect(`非 SSE 响应类型 ${content_type || "unknown"}`);
            return;
          }
          // 响应头已到达，进入长连接 SSE 模式；清除 socket 超时避免空闲时误断。
          request.setTimeout?.(0);
          active_response = response;
          response.setEncoding?.("utf8");

          const chunk_messages = [];
          const parser = create_sse_parser({
            on_event(sse_event) {
              // 收到任意合法 SSE 帧（包括 ready/heartbeat/业务数据）后复位退避计数。
              reconnect_attempt = 0;
              const parsed_message = parse_overlay_sse_event(sse_event, log);
              if (parsed_message) chunk_messages.push(parsed_message);
            },
            on_comment() {
              // 收到服务端保活注释也说明 SSE 通道存活，复位退避计数。
              reconnect_attempt = 0;
            },
            on_overflow() {
              log?.("海斗叠加窗 SSE 帧缓冲超限，触发重连。");
              on_disconnect("帧缓冲超限");
            },
          });

          response.on("data", (chunk) => {
            if (disposed || generation !== stream_generation) return;
            chunk_messages.length = 0;
            parser.feed(typeof chunk === "string" ? chunk : chunk.toString("utf8"));
            if (disposed || generation !== stream_generation) return;
            const coalesced = coalesce_batch_messages(chunk_messages);
            chunk_messages.length = 0;
            for (const message of coalesced) {
              handle_message(message);
            }
          });
          response.on("end", () => on_disconnect("流结束"));
          response.on("close", () => on_disconnect("连接关闭"));
          response.on("error", (error) => on_disconnect(error?.message || "读取异常"));
        },
      );
    } catch (error) {
      on_disconnect(error?.message || "发起连接失败");
      return;
    }

    active_request = request;
    connect_timer = setTimeoutFn(() => {
      connect_timer = null;
      on_disconnect("连接超时");
    }, connectTimeoutMs);
    connect_timer?.unref?.();

    request.on?.("error", (error) => on_disconnect(error?.message || "请求异常"));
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
    };
  }

  return {
    start,
    dispose,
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
  createSseParser: create_sse_parser,
  createMayhemOverlayController: create_mayhem_overlay_controller,
};
