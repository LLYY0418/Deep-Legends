"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const http = require("node:http");
const path = require("node:path");
const vm = require("node:vm");
const { EventEmitter } = require("node:events");
const { waitFor } = require("../scripts/lib/wait-progress.cjs");

const {
  OVERLAY_STREAM_PATH,
  OVERLAY_UPDATE_CHANNEL,
  OVERLAY_PAGE_PATHS,
  IN_GAME_BAND_GEOMETRY,
  TARGET_CHAMP_SELECT,
  TARGET_IN_GAME,
  computeInGameBandPhysicalRect,
  computeOverlayBounds,
  coalesceBatchMessages,
  createSseParser,
  createMayhemOverlayController,
} = require("./mayhem-overlay.cjs");

const VALID_TOKEN = "T".repeat(40);

function flush_microtasks() {
  return new Promise((resolve) => setImmediate(resolve));
}

// 判断测试桩窗口是否处于视觉可见态（兼容 opacity 无淡入显隐与降级 hide/showInactive）。
function is_window_shown(win) {
  return Boolean(win && !win.destroyed && win.visible && win.opacity > 0);
}

// 参照 share-export.test.cjs:72-96 构造可控 FakeBrowserWindow。
function create_fake_browser_window_factory({ on_load_url, with_opacity = true } = {}) {
  const instances = [];

  class FakeBrowserWindow extends EventEmitter {
    constructor(options) {
      super();
      this.options = options;
      this.bounds = {
        x: options.x,
        y: options.y,
        width: options.width,
        height: options.height,
      };
      this.visible = options.show !== false;
      this.opacity = with_opacity && options.opacity !== undefined ? options.opacity : 1;
      this.destroyed = false;
      this.actions = [];
      this.sent = [];
      this.window_open_handler = null;
      const web_contents = new EventEmitter();
      web_contents.setWindowOpenHandler = (handler) => {
        this.window_open_handler = handler;
        this.actions.push(["setWindowOpenHandler", handler({}).action]);
      };
      web_contents.send = (channel, payload) => {
        this.sent.push({ channel, payload });
        this.actions.push(["send", channel, payload]);
      };
      this.webContents = web_contents;
      if (with_opacity) {
        this.setOpacity = (value) => {
          this.opacity = value;
          this.actions.push(["setOpacity", value]);
        };
        this.getOpacity = () => this.opacity;
      }
      instances.push(this);
    }

    setAlwaysOnTop(flag, level) {
      this.actions.push(["setAlwaysOnTop", flag, level]);
    }

    setIgnoreMouseEvents(ignore, options) {
      this.actions.push(["setIgnoreMouseEvents", ignore, options]);
    }

    setBounds(rect) {
      this.bounds = { ...rect };
      this.actions.push(["setBounds", { ...rect }]);
    }

    moveTop() {
      this.actions.push(["moveTop"]);
    }

    show() {
      this.visible = true;
      this.actions.push(["show"]);
    }

    focus() {
      this.actions.push(["focus"]);
    }

    showInactive() {
      assert.equal(this.destroyed, false, "已销毁窗口不能调用 showInactive");
      this.visible = true;
      this.actions.push(["showInactive"]);
    }

    hide() {
      this.visible = false;
      this.actions.push(["hide"]);
    }

    isVisible() {
      return this.visible;
    }

    isDestroyed() {
      return this.destroyed;
    }

    loadURL(url) {
      this.actions.push(["loadURL", url]);
      if (on_load_url) return on_load_url(this, url);
      this.webContents.emit("did-navigate", {}, url, 200, "OK");
      return Promise.resolve();
    }

    destroy() {
      if (this.destroyed) return;
      this.destroyed = true;
      this.visible = false;
      this.actions.push(["destroy"]);
      this.emit("closed");
    }
  }

  return { FakeBrowserWindow, instances };
}

// 构造可控本地假 SSE 服务，支持校验鉴权、按需推帧与主动断连。
async function start_fake_sse_server(t, handler) {
  const sockets = new Set();
  const server = http.createServer(handler);
  server.on("connection", (socket) => {
    sockets.add(socket);
    socket.on("close", () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(async () => {
    for (const socket of sockets) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
  });
  const address = server.address();
  return {
    server,
    base_url: `http://127.0.0.1:${address.port}`,
    destroy_sockets() {
      for (const socket of sockets) socket.destroy();
    },
  };
}

test("非可见消息与隐藏指令下保持零窗口，首次可见才按需创建并遵守叠加窗安全属性", async () => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const screen = {
    screenToDipRect: (_win, rect) => ({ ...rect }),
  };
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen,
    isPackaged: true,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  // 非可见态、非前台、非法矩形与 hide 均不得创建任何窗口。
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: false, clientRect: { x: 100, y: 50, w: 1600, h: 900 } });
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: true, foreground: false, clientRect: { x: 100, y: 50, w: 1600, h: 900 } });
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: true, clientRect: { x: 0, y: 0, w: 0, h: 900 } });
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false, gameRect: { x: 0, y: 0, w: 1920, h: 1080 } });
  controller.handleMessage({ type: "hide", target: TARGET_CHAMP_SELECT, destroy: false });
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  await flush_microtasks();
  assert.equal(instances.length, 0, "未收到合法可见消息前必须零窗口");

  // 首次收到选人可见消息，仅创建选人窗口。
  const champ_payload = {
    type: TARGET_CHAMP_SELECT,
    visible: true,
    foreground: true,
    clientRect: { x: 160, y: 90, w: 1600, h: 900 },
    selfChampionId: 145,
  };
  controller.handleMessage(champ_payload);
  await flush_microtasks();
  assert.equal(instances.length, 1);
  const champ_win = instances[0];
  assert.equal(champ_win.options.show, false);
  assert.equal(champ_win.options.frame, false);
  assert.equal(champ_win.options.transparent, true);
  assert.equal(champ_win.options.alwaysOnTop, true);
  assert.equal(champ_win.options.focusable, false);
  assert.equal(champ_win.options.skipTaskbar, true);
  assert.equal(champ_win.options.fullscreenable, false);
  assert.equal(champ_win.options.hasShadow, false);
  assert.equal(champ_win.options.webPreferences.nodeIntegration, false);
  assert.equal(champ_win.options.webPreferences.contextIsolation, true);
  assert.equal(champ_win.options.webPreferences.sandbox, true);
  assert.equal(champ_win.options.webPreferences.webSecurity, true);
  assert.equal(champ_win.options.webPreferences.backgroundThrottling, false);
  assert.equal(champ_win.options.webPreferences.devTools, false);
  assert.equal(path.basename(champ_win.options.webPreferences.preload), "overlay-preload.cjs");
  assert.equal(champ_win.actions.some(([name]) => name === "show" || name === "focus"), false, "叠加窗严禁抢焦点");
  assert.deepEqual(
    champ_win.actions.find(([name]) => name === "loadURL"),
    ["loadURL", `http://127.0.0.1:47391${OVERLAY_PAGE_PATHS[TARGET_CHAMP_SELECT]}`],
  );
  assert.deepEqual(
    champ_win.actions.find(([name]) => name === "setAlwaysOnTop"),
    ["setAlwaysOnTop", true, "screen-saver"],
  );
  assert.deepEqual(
    champ_win.actions.find(([name]) => name === "setIgnoreMouseEvents"),
    ["setIgnoreMouseEvents", true, undefined],
  );
  assert.equal(champ_win.visible, true);
  assert.equal(champ_win.sent.length, 1);
  assert.equal(champ_win.sent[0].channel, OVERLAY_UPDATE_CHANNEL);
  assert.deepEqual(champ_win.sent[0].payload, champ_payload);

  // 校验导航拦截：非同源导航被阻止，同源允许。
  let prevented = false;
  champ_win.webContents.emit("will-navigate", { preventDefault() { prevented = true; } }, "https://evil.example/");
  assert.equal(prevented, true);
  assert.equal(champ_win.window_open_handler({ url: "https://example.com" }).action, "deny");

  // 首次收到局内可见消息，才创建第二个窗口。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    cardCount: 3,
    cards: [{ slot: 0 }, { slot: 1 }, { slot: 2 }],
  });
  await flush_microtasks();
  assert.equal(instances.length, 2);
  assert.deepEqual(
    instances[1].actions.find(([name]) => name === "loadURL"),
    ["loadURL", `http://127.0.0.1:47391${OVERLAY_PAGE_PATHS[TARGET_IN_GAME]}`],
  );
  assert.equal(instances[1].visible, true);

  controller.dispose();
});

test("叠加页未就绪（加载中、HTTP 404、加载异常）时不显示窗口，加载期间最新态覆盖", async () => {
  // 场景 1：加载中挂起，连续推新态只下发最后一帧，加载完前不 showInactive。
  let resolve_load;
  const loading_factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      return new Promise((resolve) => {
        resolve_load = () => {
          win.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const loading_controller = createMayhemOverlayController({
    BrowserWindow: loading_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  loading_controller.handleMessage({
    type: TARGET_CHAMP_SELECT,
    visible: true,
    clientRect: { x: 10, y: 20, w: 1600, h: 900 },
    seq: 1,
  });
  loading_controller.handleMessage({
    type: TARGET_CHAMP_SELECT,
    visible: true,
    clientRect: { x: 40, y: 60, w: 1600, h: 900 },
    seq: 2,
  });
  await flush_microtasks();
  assert.equal(loading_factory.instances.length, 1);
  const win = loading_factory.instances[0];
  assert.equal(win.visible, false, "页面加载未就绪时不得显示窗口");
  assert.equal(win.sent.length, 0);

  resolve_load();
  await flush_microtasks();
  assert.equal(win.visible, true);
  assert.equal(win.sent.length, 1, "加载完成后只推送最新覆盖态");
  assert.equal(win.sent[0].payload.seq, 2);
  assert.deepEqual(win.bounds, { x: 40, y: 60, width: 1600, height: 900 });
  loading_controller.dispose();

  // 场景 2：后端页面返回 HTTP 404（T13/T14 尚未提供内容），绝不显示且销毁失败窗并在冷却期不重复重建。
  let fake_now = 10_000;
  const logs = [];
  const not_found_factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      win.webContents.emit("did-navigate", {}, url, 404, "Not Found");
      return Promise.resolve();
    },
  });
  const not_found_controller = createMayhemOverlayController({
    BrowserWindow: not_found_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    pageRetryCooldownMs: 30_000,
    now: () => fake_now,
    log: (msg) => logs.push(msg),
  });

  not_found_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  await flush_microtasks();
  assert.equal(not_found_factory.instances.length, 1);
  assert.equal(not_found_factory.instances[0].actions.some(([name]) => name === "showInactive"), false);
  assert.equal(not_found_factory.instances[0].destroyed, true, "404 失败窗应立即销毁不占内存");
  assert.match(logs.join("\n"), /HTTP 404/);

  // 冷却期内再次收到 visible:true 不反复创建。
  not_found_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  await flush_microtasks();
  assert.equal(not_found_factory.instances.length, 1);

  // 场景 3：加载中收到 hide(destroy:false)，加载完成后保持隐藏绝不 showInactive。
  let resolve_hidden_load;
  const hidden_load_factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      return new Promise((resolve) => {
        resolve_hidden_load = () => {
          win.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const hidden_load_controller = createMayhemOverlayController({
    BrowserWindow: hidden_load_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  hidden_load_controller.handleMessage({
    type: TARGET_CHAMP_SELECT,
    visible: true,
    clientRect: { x: 0, y: 0, w: 1600, h: 900 },
  });
  hidden_load_controller.handleMessage({ type: "hide", target: TARGET_CHAMP_SELECT, destroy: false });
  resolve_hidden_load();
  await flush_microtasks();
  assert.equal(hidden_load_factory.instances[0].visible, false);
  assert.equal(hidden_load_factory.instances[0].actions.some(([name]) => name === "showInactive"), false);
  hidden_load_controller.dispose();

  // 场景 4：loadURL reject 时不显示并销毁窗口。
  const reject_factory = create_fake_browser_window_factory({
    on_load_url() {
      return Promise.reject(new Error("ERR_CONNECTION_REFUSED"));
    },
  });
  const reject_controller = createMayhemOverlayController({
    BrowserWindow: reject_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    log: (msg) => logs.push(msg),
  });
  reject_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  await flush_microtasks();
  assert.equal(reject_factory.instances[0].destroyed, true);
  assert.equal(reject_factory.instances[0].actions.some(([name]) => name === "showInactive"), false);
  reject_controller.dispose();
  not_found_controller.dispose();
});

test("hide 仅隐藏不销毁并复用原窗，destroy 彻底销毁后下次可见重新创建", async () => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  // 创建并显示局内叠加窗。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    round: 1,
  });
  await flush_microtasks();
  assert.equal(instances.length, 1);
  const first_win = instances[0];
  assert.equal(first_win.visible, true);
  assert.equal(first_win.destroyed, false);

  // hide(destroy:false) 走 setOpacity(0) 瞬隐且不销毁（不再调用 win.hide() 避免下次 DWM 淡入）。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(is_window_shown(first_win), false);
  assert.equal(first_win.opacity, 0);
  assert.equal(first_win.destroyed, false);
  assert.equal(first_win.actions.filter(([name]) => name === "hide").length, 0);

  // 再次可见时复用同一个窗口实例，通过 moveTop + setOpacity(1) 瞬显，不重复 showInactive。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    round: 2,
  });
  await flush_microtasks();
  assert.equal(instances.length, 1, "hide 后复用已创建窗口，不得重复新建");
  assert.equal(is_window_shown(first_win), true);
  assert.equal(first_win.opacity, 1);
  assert.equal(first_win.sent.at(-1).payload.round, 2);
  assert.equal(first_win.actions.filter(([name]) => name === "showInactive").length, 1);

  // destroy:true 必须彻底销毁。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(first_win.destroyed, true);
  assert.equal(controller.getState().windows[TARGET_IN_GAME], false);

  // destroy 后再次可见，按需创建新窗口。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    round: 3,
  });
  await flush_microtasks();
  assert.equal(instances.length, 2);
  assert.equal(instances[1].visible, true);
  assert.equal(instances[1].destroyed, false);

  // 渲染进程异常退出时立即清理并允许下次可见自动重建。
  instances[1].webContents.emit("render-process-gone", {}, { reason: "crashed" });
  assert.equal(instances[1].destroyed, true);
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    round: 4,
  });
  await flush_microtasks();
  assert.equal(instances.length, 3);
  assert.equal(instances[2].visible, true);

  controller.dispose();
});

test("定位换算正确处理选人客户区、局内多分辨率安全带、四选一与 DPI 缩放", () => {
  const screen_150_dpi = {
    screenToDipRect(_win, rect) {
      return {
        x: Math.round(rect.x / 1.5),
        y: Math.round(rect.y / 1.5),
        width: Math.round(rect.width / 1.5),
        height: Math.round(rect.height / 1.5),
      };
    },
  };

  // 1. 选人客户区按 screenToDipRect 完整换算（含副屏偏移）。
  const champ_dip = computeOverlayBounds(
    TARGET_CHAMP_SELECT,
    { clientRect: { x: 240, y: 150, w: 1920, h: 1080 } },
    screen_150_dpi,
  );
  assert.deepEqual(champ_dip, { x: 160, y: 100, width: 1280, height: 720 });

  // 2. 局内 16:9 1080p 三选一安全带（对齐 T10 默认几何参数表，y = 0.065H~0.168H）。
  const band_1080p = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 1920, h: 1080 }, 3);
  assert.deepEqual(band_1080p, { x: 431, y: 70, width: 1058, height: 111 });

  // 3. 局内 16:10 2878×1798 实机分辨率三选一（与 T10 OverlayScreenRect 逐像素对齐）。
  const band_16_10 = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 2878, h: 1798 }, 3);
  assert.deepEqual(band_16_10, { x: 559, y: 117, width: 1760, height: 185 });

  // 4. 局内 21:9 带鱼屏（2560×1080）：宽度按高度标尺不变，仅水平居中偏移。
  const band_21_9 = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 2560, h: 1080 }, 3);
  assert.equal(band_21_9.width, band_1080p.width);
  assert.equal(band_21_9.x, Math.round((2560 - band_21_9.width) / 2));

  // 5. 局内四选一比三选一更宽且仍水平居中。
  const band_4cards = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 1920, h: 1080 }, 4);
  assert.ok(band_4cards.width > band_1080p.width);
  assert.equal(band_4cards.x, Math.round((1920 - band_4cards.width) / 2));

  // 6. 局内带 DPI 缩放。
  const in_game_dip = computeOverlayBounds(
    TARGET_IN_GAME,
    { gameRect: { x: 0, y: 0, w: 1920, h: 1080 }, cardCount: 3 },
    screen_150_dpi,
  );
  assert.deepEqual(in_game_dip, { x: 287, y: 47, width: 705, height: 74 });

  // 7. 非 Windows 无 screenToDipRect 时按 getDisplayMatching().scaleFactor 降级换算。
  const fallback_dip = computeOverlayBounds(
    TARGET_CHAMP_SELECT,
    { clientRect: { x: 200, y: 100, w: 1600, h: 900 } },
    { getDisplayMatching: () => ({ scaleFactor: 2 }) },
  );
  assert.deepEqual(fallback_dip, { x: 100, y: 50, width: 800, height: 450 });

  // 8. 非法坐标返回 null。
  assert.equal(computeOverlayBounds(TARGET_CHAMP_SELECT, { clientRect: { x: 0, y: 0, w: -10, h: 900 } }, screen_150_dpi), null);
  assert.equal(computeOverlayBounds(TARGET_IN_GAME, { gameRect: { x: 0, y: 0, w: NaN, h: 1080 } }, screen_150_dpi), null);
});

test("假 SSE 端到端：鉴权头、跨分片解析、断线指数退避重连与最新态覆盖", async (t) => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const requests = [];
  const reconnect_delays = [];
  const active_streams = [];
  let connection_count = 0;

  const sse_server = await start_fake_sse_server(t, (req, res) => {
    requests.push({
      url: req.url,
      token: req.headers["x-local-token"],
      accept: req.headers.accept,
    });
    if (req.headers["x-local-token"] !== VALID_TOKEN) {
      res.writeHead(401);
      res.end("unauthorized");
      return;
    }
    connection_count += 1;
    // 第 2、3 次连接分别返回 503，用于验证指数退避翻倍递增。
    if (connection_count === 2 || connection_count === 3) {
      res.writeHead(503);
      res.end("temporarily unavailable");
      return;
    }
    res.writeHead(200, {
      "Content-Type": "text/event-stream",
      "Cache-Control": "no-store",
    });
    active_streams.push(res);

    if (connection_count === 1) {
      res.write(": keepalive\n\n");
      res.write("data: ready\n\n");
      res.write("event: heartbeat\ndata: ready\n\n");
      // 故意跨 chunk 切分 UTF-8 中文消息，并紧跟第二条同槽消息测试最新态覆盖。
      const msg1 = JSON.stringify({
        type: TARGET_CHAMP_SELECT,
        visible: true,
        foreground: true,
        clientRect: { x: 100, y: 80, w: 1600, h: 900 },
        team: [{ name: "影流之主" }],
        seq: 1,
      });
      const msg2 = JSON.stringify({
        type: TARGET_CHAMP_SELECT,
        visible: true,
        foreground: true,
        clientRect: { x: 120, y: 80, w: 1600, h: 900 },
        team: [{ name: "邪恶小法师" }],
        seq: 2,
      });
      const raw_buf = Buffer.from(`data: ${msg1}\n\ndata: ${msg2}\n\n`, "utf8");
      const split_at = raw_buf.indexOf(Buffer.from("影流之主", "utf8")) + 2;
      res.write(raw_buf.subarray(0, split_at));
      setTimeout(() => {
        if (!res.destroyed) res.write(raw_buf.subarray(split_at));
      }, 15);
    } else if (connection_count === 4) {
      // 重连成功后推送最新态，覆写旧数据并恢复显示。
      const latest_msg = JSON.stringify({
        type: TARGET_CHAMP_SELECT,
        visible: true,
        foreground: true,
        clientRect: { x: 200, y: 120, w: 1600, h: 900 },
        team: [{ name: "虚空之女" }],
        seq: 99,
      });
      res.write(`data: ${latest_msg}\n\n`);
    }
  });

  const logs = [];
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
    initialBackoffMs: 25,
    maxBackoffMs: 100,
    backoffFactor: 2,
    setTimeoutFn(fn, delay) {
      if (delay <= 100) reconnect_delays.push(delay);
      return setTimeout(fn, delay);
    },
    clearTimeoutFn: clearTimeout,
    log: (msg) => logs.push(msg),
  });
  t.after(() => controller.dispose());

  controller.start();
  await waitFor(() => instances.length === 1 && instances[0].visible === true, {
    label: "等待首个叠加窗通过假 SSE 加载并显示",
    idleMs: 3000,
    hardMs: 10000,
    progress: () => ({ count: instances.length, visible: instances[0]?.visible, connections: connection_count }),
  });

  assert.equal(requests[0].url, OVERLAY_STREAM_PATH);
  assert.equal(requests[0].token, VALID_TOKEN);
  assert.equal(requests[0].accept, "text/event-stream");
  // 验证同一批次到达的两条消息最新态覆盖：仅保留 seq=2。
  assert.equal(instances[0].sent.at(-1).payload.seq, 2);
  assert.equal(instances[0].sent.at(-1).payload.team[0].name, "邪恶小法师");

  // 模拟首次 SSE 断线：已显示窗口立即隐藏，随后触发指数退避重连（25 -> 50 -> 100）。
  active_streams[0].end();
  sse_server.destroy_sockets();

  await waitFor(() => instances[0].visible === false, {
    label: "等待断线后叠加窗立即隐藏",
    idleMs: 3000,
    hardMs: 10000,
    progress: () => ({ visible: instances[0]?.visible, opacity: instances[0]?.opacity, connections: connection_count }),
  });
  await waitFor(() => connection_count === 4 && instances[0].visible === true && instances[0].sent.at(-1).payload.seq === 99, {
    label: "等待指数退避重连成功并应用最新态覆盖",
    idleMs: 3000,
    hardMs: 10000,
    progress: () => ({ connections: connection_count, visible: instances[0]?.visible, opacity: instances[0]?.opacity, seq: instances[0]?.sent.at(-1)?.payload?.seq }),
  });
  assert.equal(instances[0].actions.some(([name]) => name === "setOpacity"), false, "选人阶段窗口不得使用 setOpacity");

  assert.deepEqual(reconnect_delays.slice(0, 3), [25, 50, 100], `指数退避序列应递增封顶，实际：${JSON.stringify(reconnect_delays)}`);
  assert.equal(instances.length, 1, "重连恢复应复用窗口实例");
  assert.deepEqual(instances[0].bounds, { x: 200, y: 120, width: 1600, height: 900 });
  assert.equal(controller.getState().reconnectAttempt, 0, "重连并收到事件后退避计数应归零");
  // 日志中严禁泄露 token。
  assert.equal(logs.join("\n").includes(VALID_TOKEN), false);
});

test("SSE 解析器正确容错超限缓冲、CRLF 与多行 data", () => {
  const received = [];
  let overflow_count = 0;
  const parser = createSseParser({
    on_event: (event) => received.push(event),
    on_overflow: () => { overflow_count += 1; },
  });
  parser.feed("event: custom\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\n");
  assert.deepEqual(received, [{ event: "custom", data: "{\"a\":\n1}" }]);

  // 单行未切分缓冲超限触发 overflow。
  parser.feed("x".repeat(600 * 1024));
  assert.equal(overflow_count, 1);

  // T12-3：连续大量短 data: 行无空行结束，累计长度超过 512 KiB 也必须受同一上限约束并清空状态。
  const short_line = `data: ${"a".repeat(1024)}\n`;
  for (let i = 0; i < 600 && overflow_count === 1; i += 1) {
    parser.feed(short_line);
  }
  assert.equal(overflow_count, 2, "多行 data 累计长度超限应触发 on_overflow");
  // 超限后应已清空残缺事件，后续空行不应派发脏数据，新事件可正常解析。
  parser.feed("\n");
  assert.equal(received.length, 1);
  parser.feed("data: {\"ok\":true}\n\n");
  assert.deepEqual(received.at(-1), { event: "message", data: "{\"ok\":true}" });

  // 同一 chunk 内（chunk 本身 < 512 KiB）通过多行 data 叠加已累积长度触发超限时，应立即中止该 chunk。
  for (let i = 0; i < 400; i += 1) {
    parser.feed(short_line);
  }
  assert.equal(overflow_count, 2);
  const burst_tail = `${short_line.repeat(120)}\ndata: {"after":1}\n\n`;
  parser.feed(burst_tail);
  assert.equal(overflow_count, 3);
  assert.equal(received.length, 2, "同一 chunk 内多行 data 溢出后应中止解析，不得派发溢出后的残片");

  // 两个各约 300 KiB 的合法事件在连续 chunk 边界平滑衔接时不得误判超限。
  const big_payload_a = "A".repeat(300 * 1024);
  const big_payload_b = "B".repeat(300 * 1024);
  parser.feed(`data: ${big_payload_a}\n`);
  parser.feed(`\ndata: ${big_payload_b}\n\n`);
  assert.equal(overflow_count, 3);
  assert.equal(received.length, 4);
  assert.equal(received[2].data.length, 300 * 1024);
  assert.equal(received[3].data.length, 300 * 1024);
});

test("退出清理销毁全部窗口（含隐藏窗）、取消重连并验证 main.cjs 挂载与 package.json 白名单", async (t) => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  let scheduled_timers = 0;
  let cleared_timers = 0;
  let active_server_res = null;

  const sse_server = await start_fake_sse_server(t, (_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    active_server_res = res;
    res.write(`data: ${JSON.stringify({ type: TARGET_CHAMP_SELECT, visible: true, clientRect: { x: 0, y: 0, w: 1600, h: 900 } })}\n\n`);
    res.write(`data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: true, gameRect: { x: 0, y: 0, w: 1920, h: 1080 } })}\n\n`);
  });

  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
    initialBackoffMs: 500,
    setTimeoutFn(fn, delay) {
      scheduled_timers += 1;
      return setTimeout(fn, delay);
    },
    clearTimeoutFn(id) {
      cleared_timers += 1;
      clearTimeout(id);
    },
  });

  controller.start();
  await waitFor(() => instances.length === 2 && instances.every((win) => win.visible), {
    label: "等待选人与局内两个叠加窗均显示",
    idleMs: 3000,
    hardMs: 10000,
    progress: () => ({ count: instances.length, visibles: instances.map((w) => w.visible) }),
  });

  // 把其中一个窗口先软隐藏，验证 dispose() 连隐藏窗口一并彻底销毁，不阻塞 window-all-closed。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(is_window_shown(instances[1]), false);
  assert.equal(instances[1].opacity, 0);
  assert.equal(instances[1].destroyed, false);

  controller.dispose();
  assert.equal(instances[0].destroyed, true, "dispose 必须销毁选人叠加窗");
  assert.equal(instances[1].destroyed, true, "dispose 必须销毁隐藏中的局内叠加窗");
  assert.equal(controller.getState().disposed, true);
  assert.ok(cleared_timers >= 1 && scheduled_timers >= 1);

  // dispose 后再收到消息或服务端断开均不得复活窗口或继续重连。
  active_server_res?.end();
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: true, clientRect: { x: 0, y: 0, w: 1600, h: 900 } });
  await flush_microtasks();
  assert.equal(instances.length, 2);
  // 幂等校验。
  controller.dispose();

  // 结构守卫：main.cjs 延迟 require、最小挂载及四处退出清理点。
  const main_source = fs.readFileSync(path.join(__dirname, "main.cjs"), "utf8");
  const top_before_deferred = main_source.slice(0, main_source.indexOf("function loadDeferredModules()"));
  assert.doesNotMatch(top_before_deferred, /mayhem-overlay\.cjs/, "mayhem-overlay.cjs 必须延迟加载，不得在顶层 require");
  assert.match(main_source, /function loadDeferredModules\(\)[\s\S]*require\("\.\/mayhem-overlay\.cjs"\)/);
  assert.match(main_source, /LOOT_UPDATE_STARTED"\)[\s\S]*?disposeMayhemOverlay\(\)/);
  assert.match(main_source, /mainWindow\.on\("closed"[\s\S]*?disposeMayhemOverlay\(\)/);
  assert.match(main_source, /app\.on\("before-quit"[\s\S]*?disposeMayhemOverlay\(\)/);
  assert.match(main_source, /function onBackendClosed[\s\S]*?disposeMayhemOverlay\(\)/);

  // 打包白名单与零新增依赖检查。
  const pkg = JSON.parse(fs.readFileSync(path.join(__dirname, "package.json"), "utf8"));
  assert.ok(pkg.build.files.includes("mayhem-overlay.cjs"));
  assert.ok(pkg.build.files.includes("overlay-preload.cjs"));
  assert.equal(pkg.dependencies, undefined);
});

test("overlay-preload 严格单向只读：无 send/invoke，支持首帧回放与取消订阅", async () => {
  const preload_source = fs.readFileSync(path.join(__dirname, "overlay-preload.cjs"), "utf8");
  assert.doesNotMatch(preload_source, /ipcRenderer\.(send|sendSync|invoke|postMessage|sendToHost|sendTo)\b/);

  const exposed = new Map();
  const ipc_emitter = new EventEmitter();
  const forbidden_call = (name) => () => {
    throw new Error(`叠加窗 preload 禁止调用 ipcRenderer.${name}`);
  };
  const sandbox = {
    require(name) {
      assert.equal(name, "electron");
      return {
        contextBridge: {
          exposeInMainWorld(key, api) {
            exposed.set(key, api);
          },
        },
        ipcRenderer: {
          on: (channel, listener) => ipc_emitter.on(channel, listener),
          removeListener: (channel, listener) => ipc_emitter.removeListener(channel, listener),
          send: forbidden_call("send"),
          sendSync: forbidden_call("sendSync"),
          invoke: forbidden_call("invoke"),
          postMessage: forbidden_call("postMessage"),
          sendToHost: forbidden_call("sendToHost"),
        },
      };
    },
    queueMicrotask,
  };

  vm.runInNewContext(preload_source, sandbox, { filename: "overlay-preload.cjs" });
  assert.deepEqual([...exposed.keys()], ["mayhemOverlay"]);
  const api = exposed.get("mayhemOverlay");
  assert.deepEqual(Object.keys(api), ["onUpdate"]);
  assert.equal(Object.isFrozen(api), true);
  assert.equal(Object.hasOwn(api, "ipcRenderer"), false);

  // 主进程先于渲染进程注册监听器推送首帧，订阅时应通过微任务回放最新一帧。
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 1 });
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 2 });

  const received = [];
  const unsubscribe = api.onUpdate((payload) => received.push(payload));
  assert.equal(typeof unsubscribe, "function");
  assert.equal(received.length, 0, "回放应异步微任务执行");
  await Promise.resolve();
  assert.deepEqual(received, [{ type: TARGET_IN_GAME, round: 2 }]);

  // 后续推送即时送达。
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 3 });
  assert.deepEqual(received, [
    { type: TARGET_IN_GAME, round: 2 },
    { type: TARGET_IN_GAME, round: 3 },
  ]);

  // 取消订阅后不再收到推送；非法回调不报错。
  unsubscribe();
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 4 });
  assert.equal(received.length, 2);
  const noop = api.onUpdate("not-a-function");
  assert.equal(typeof noop, "function");
  noop();

  // T12-4：微任务回放前若同步到达更新的 IPC 帧，版本号已递进，过期快照不得覆盖新帧。
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 10 });
  const ordered = [];
  const unsub_ordered = api.onUpdate((payload) => ordered.push(payload.round));
  assert.deepEqual(ordered, [], "首帧回放尚未执行");
  // 在微任务运行前同步推送新帧 round=11。
  ipc_emitter.emit(OVERLAY_UPDATE_CHANNEL, {}, { type: TARGET_IN_GAME, round: 11 });
  assert.deepEqual(ordered, [11], "新帧应立即送达");
  await Promise.resolve();
  assert.deepEqual(ordered, [11], "过期首帧微任务快照不得在新帧之后回放覆盖");
  unsub_ordered();

  // 取消订阅后立即重订阅同一回调，不得重复回放旧微任务。
  const dedup_received = [];
  const dedup_cb = (payload) => dedup_received.push(payload.round);
  const first_unsub = api.onUpdate(dedup_cb);
  first_unsub();
  const second_unsub = api.onUpdate(dedup_cb);
  await Promise.resolve();
  assert.deepEqual(dedup_received, [11], "同一回调退订后重订应仅回放一次");
  second_unsub();
});

test("T12-1：流销毁后异步触发 error 不抛出未捕获异常（覆盖 dispose、断线重连与过期响应）", async () => {
  const { FakeBrowserWindow } = create_fake_browser_window_factory();
  const created_requests = [];
  const created_responses = [];
  const pending_async_errors = [];
  const uncaught_errors = [];

  function schedule_async_error(emitter, message) {
    pending_async_errors.push(new Promise((resolve) => {
      setImmediate(() => {
        try {
          emitter.emit("error", new Error(message));
        } catch (err) {
          uncaught_errors.push(err);
        }
        resolve();
      });
    }));
  }

  function make_fake_stream(label) {
    const stream = new EventEmitter();
    stream.destroyed = false;
    stream.resumed = false;
    stream.setTimeout = () => {};
    stream.setEncoding = () => {};
    stream.resume = () => {
      stream.resumed = true;
    };
    stream.end = () => {};
    stream.destroy = () => {
      if (stream.destroyed) return;
      stream.destroyed = true;
      // 模拟底层 socket 在 destroy() 之后异步发出 ECONNRESET/aborted。
      schedule_async_error(stream, `${label}:ECONNRESET`);
    };
    return stream;
  }

  let response_callbacks = [];
  const fake_http = {
    request(_url, _options, on_response) {
      const req = make_fake_stream(`req-${created_requests.length + 1}`);
      created_requests.push(req);
      response_callbacks.push(on_response);
      return req;
    },
  };

  let next_timer_fn = null;
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: fake_http,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    initialBackoffMs: 1000,
    connectTimeoutMs: 10_000,
    setTimeoutFn(fn, delay) {
      if (delay < 10_000) next_timer_fn = fn;
      return { unref() {} };
    },
    clearTimeoutFn() {},
  });

  // 场景 1：建立 200 SSE 连接后，中途断线触发 abort_active_stream()，销毁后的异步 error 不得抛异常。
  controller.start();
  const res1 = make_fake_stream("res-1");
  res1.statusCode = 200;
  res1.headers = { "content-type": "text/event-stream" };
  created_responses.push(res1);
  response_callbacks[0](res1);

  res1.emit("end");
  assert.equal(res1.destroyed, true);
  assert.equal(created_requests[0].destroyed, true);
  assert.ok(res1.listenerCount("error") >= 1, "response 销毁后必须保留 error 兜底监听");
  assert.ok(created_requests[0].listenerCount("error") >= 1, "request 销毁后必须保留 error 兜底监听");

  // 场景 2：重连后收到非 200 响应，先通过 resume() 优雅排空响应体并保留 error 兜底监听；
  // 若在下一次重连前仍未自然结束，则由下次重连清理并安全销毁，销毁后异步 error 不得抛异常。
  assert.equal(typeof next_timer_fn, "function");
  next_timer_fn();
  next_timer_fn = null;
  const res2 = make_fake_stream("res-2-404");
  res2.statusCode = 404;
  res2.headers = { "content-type": "text/plain" };
  created_responses.push(res2);
  response_callbacks[1](res2);
  assert.equal(res2.resumed, true, "非 200 响应应先通过 resume() 优雅排空");
  assert.equal(res2.destroyed, false, "非 200 响应在排空未超限时不应同步强拆");
  assert.ok(res2.listenerCount("error") >= 1);
  assert.ok(created_requests[1].listenerCount("error") >= 1);

  // 场景 3：再次重连（自动销毁上一轮未结束的排空流）并调用 dispose()，同时触发过期响应回调，均不得抛出未捕获异常。
  assert.equal(typeof next_timer_fn, "function");
  next_timer_fn();
  assert.equal(created_requests[1].destroyed, true);
  assert.equal(res2.destroyed, true);
  assert.ok(res2.listenerCount("error") >= 1);
  const stale_callback = response_callbacks[2];
  controller.dispose();
  assert.equal(created_requests[2].destroyed, true);
  assert.ok(created_requests[2].listenerCount("error") >= 1);

  const stale_res = make_fake_stream("res-3-stale");
  stale_res.statusCode = 200;
  stale_res.headers = { "content-type": "text/event-stream" };
  stale_callback(stale_res);
  assert.equal(stale_res.destroyed, true);
  assert.ok(stale_res.listenerCount("error") >= 1);

  await Promise.all(pending_async_errors);
  assert.deepEqual(uncaught_errors, [], "销毁后异步触发的 error 事件不得成为未捕获异常");
});

test("T12-2：局内定位优先使用后端 overlayRect，缺失或非法时按 T10 参数表兜底（含 0.94 宽限与四选一）", () => {
  // 1. 兜底常量与 T10 backend/mayhem_recognizer_geometry.go 默认参数表对齐。
  assert.equal(IN_GAME_BAND_GEOMETRY.cardWidthRatio, 0.16643);
  assert.equal(IN_GAME_BAND_GEOMETRY.cardGapRatio, 0.02565);
  assert.equal(IN_GAME_BAND_GEOMETRY.fourCardWidthRatio, 0.16643);
  assert.equal(IN_GAME_BAND_GEOMETRY.fourCardGapRatio, 0.02565);
  assert.equal(IN_GAME_BAND_GEOMETRY.maxGroupWidthRatio, 0.94);
  assert.equal(IN_GAME_BAND_GEOMETRY.topRatio, 0.065);
  assert.equal(IN_GAME_BAND_GEOMETRY.bottomRatio, 0.168);

  // 2. 局内消息含物理像素 overlayRect 时优先使用 overlayRect，并交由 screenToDipRect 按显示器换算。
  const received_phys_rects = [];
  const multi_monitor_screen = {
    screenToDipRect(_win, rect) {
      received_phys_rects.push({ ...rect });
      // 模拟副屏 200% 缩放，原点位于主屏右侧 DIP x=1920（物理 x=1920）。
      return {
        x: 1920 + Math.round((rect.x - 1920) / 2),
        y: Math.round(rect.y / 2),
        width: Math.round(rect.width / 2),
        height: Math.round(rect.height / 2),
      };
    },
  };
  const from_overlay_rect = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      overlayRect: { x: 2420, y: 140, w: 1200, h: 160 },
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      cardCount: 3,
    },
    multi_monitor_screen,
  );
  assert.deepEqual(received_phys_rects[0], { x: 2420, y: 140, width: 1200, height: 160 });
  assert.deepEqual(from_overlay_rect, { x: 2170, y: 70, width: 600, height: 80 });

  // 仅提供 overlayRect（不提供 gameRect）也必须生效。
  const overlay_only = computeOverlayBounds(
    TARGET_IN_GAME,
    { overlayRect: { x: 2120, y: 100, width: 1000, height: 120 } },
    multi_monitor_screen,
  );
  assert.deepEqual(overlay_only, { x: 2020, y: 50, width: 500, height: 60 });

  // 3. overlayRect 缺失或为零值（如后端未填充结构体）时，回退到 gameRect 兜底推算。
  const identity_screen = { screenToDipRect: (_w, rect) => ({ ...rect }) };
  const fallback_from_zero_overlay = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      overlayRect: { x: 0, y: 0, w: 0, h: 0 },
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      cardCount: 3,
    },
    identity_screen,
  );
  assert.deepEqual(fallback_from_zero_overlay, { x: 431, y: 70, width: 1058, height: 111 });

  // 4. 4:3 窄屏四选一（1280×960）严格受 maxGroupWidthRatio=0.94 约束，与 T10 计算一致。
  const narrow_4card = computeInGameBandPhysicalRect({ x: 100, y: 50, w: 1280, h: 960 }, 4);
  assert.deepEqual(narrow_4card, { x: 138, y: 112, width: 1204, height: 99 });
  assert.ok(narrow_4card.width <= Math.ceil(1280 * 0.94), `4:3 四选一宽度应受 0.94 宽限约束，实际=${narrow_4card.width}`);

  // 1024×768 四选一（对应 T10 narrow-4card-fallback 用例）。
  const narrow_1024_4card = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 1024, h: 768 }, 4);
  assert.deepEqual(narrow_1024_4card, { x: 31, y: 50, width: 962, height: 79 });
});

test("T12-6：重连日志对持续 404/403 去重降频且支持恢复汇报，局内 foreground:false 隐藏", async () => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const logs = [];
  const scheduled_reconnects = [];
  let response_mode = 404;

  const fake_http = {
    request(_url, _options, on_response) {
      const req = new EventEmitter();
      req.setTimeout = () => {};
      req.destroy = () => {};
      req.end = () => {
        const res = new EventEmitter();
        res.statusCode = response_mode;
        res.headers = {
          "content-type": response_mode === 200 ? "text/event-stream" : "text/plain",
        };
        res.setEncoding = () => {};
        res.resume = () => {};
        res.destroy = () => {};
        on_response(res);
        if (response_mode === 200) {
          res.emit("data", ": keepalive\n\n");
        }
      };
      return req;
    },
  };

  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: fake_http,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    initialBackoffMs: 1000,
    maxBackoffMs: 4000,
    backoffFactor: 2,
    connectTimeoutMs: 10_000,
    setTimeoutFn(fn, delay) {
      const handle = { fn, delay, cleared: false, unref() {} };
      if (delay <= 4000) scheduled_reconnects.push(handle);
      return handle;
    },
    clearTimeoutFn(handle) {
      if (handle) handle.cleared = true;
    },
    log: (msg) => logs.push(msg),
  });

  // 1. 持续 HTTP 404 重连 8 次（退避 1000 -> 2000 -> 4000 -> 4000 ...）：
  // 仅首次和首次触达最大退避时各记 1 条日志，绝不每次重连刷屏。
  controller.start();
  for (let i = 0; i < 7; i += 1) {
    const handle = scheduled_reconnects.at(-1);
    assert.ok(handle && !handle.cleared);
    handle.fn();
  }
  assert.equal(scheduled_reconnects.length, 8);
  assert.equal(logs.length, 2, `持续 8 次 HTTP 404 应只记首次与退避满汇总共 2 条日志，实际：${JSON.stringify(logs)}`);
  assert.match(logs[0], /HTTP 404/);
  assert.match(logs[1], /HTTP 404/);

  // 2. 错误码变为持续 HTTP 403 重连 6 次：记录首次 403 与退避满汇总后继续静音。
  response_mode = 403;
  for (let i = 0; i < 6; i += 1) {
    scheduled_reconnects.at(-1).fn();
  }
  assert.equal(logs.length, 4, `切换为持续 6 次 HTTP 403 后总计应只新增 2 条日志，实际：${JSON.stringify(logs)}`);
  assert.match(logs[2], /HTTP 403/);
  assert.match(logs[3], /HTTP 403/);

  // 3. 恢复返回 200 SSE 并收到保活帧后，记录 1 条恢复日志且退避归零。
  response_mode = 200;
  scheduled_reconnects.at(-1).fn();
  assert.equal(logs.length, 5);
  assert.match(logs[4], /已恢复连接/);
  assert.equal(controller.getState().reconnectAttempt, 0);

  // 4. 局内消息携带 foreground:false 时不得显示，已显示窗口应立即隐藏。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: false,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  await flush_microtasks();
  assert.equal(instances.length, 0, "局内 foreground:false 时不得创建窗口");

  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  await flush_microtasks();
  assert.equal(instances.length, 1);
  assert.equal(instances[0].visible, true);

  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: false,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
  });
  assert.equal(instances[0].visible, false, "局内切后台 foreground:false 时必须真正 hide 叠加窗");
  assert.equal(is_window_shown(instances[0]), false);
  assert.equal(instances[0].opacity, 0);
  assert.equal(instances[0].actions.filter(([name]) => name === "hide").length, 1);

  controller.dispose();
});

test("T12-7：connect_stream 同步触发错误或响应时不残留 connect_timer", () => {
  const { FakeBrowserWindow } = create_fake_browser_window_factory();

  // 场景 A：transport.request 内部同步回调返回 HTTP 500 触发 on_disconnect，不得再挂 connect_timer。
  const timers_a = [];
  const controller_a = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: {
      request(_url, _options, on_response) {
        const req = new EventEmitter();
        req.setTimeout = () => {};
        req.destroy = () => {};
        req.end = () => {};
        const res = new EventEmitter();
        res.statusCode = 500;
        res.headers = { "content-type": "text/plain" };
        res.resume = () => {};
        res.destroy = () => {};
        on_response(res);
        return req;
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    initialBackoffMs: 500,
    connectTimeoutMs: 10_000,
    setTimeoutFn(fn, delay) {
      const handle = { fn, delay, cleared: false, unref() {} };
      timers_a.push(handle);
      return handle;
    },
    clearTimeoutFn(handle) {
      if (handle) handle.cleared = true;
    },
  });
  controller_a.start();
  const leaked_connect_timers_a = timers_a.filter((item) => item.delay === 10_000 && !item.cleared);
  assert.equal(leaked_connect_timers_a.length, 0, "同步 HTTP 500 断开后不得残留 connect_timer");
  controller_a.dispose();

  // 场景 B：transport.request 内部同步返回 HTTP 200 SSE 响应，不得再挂 connect_timer。
  const timers_b = [];
  let set_timeout_zero_called = false;
  const controller_b = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: {
      request(_url, _options, on_response) {
        const req = new EventEmitter();
        req.setTimeout = (ms) => { if (ms === 0) set_timeout_zero_called = true; };
        req.destroy = () => {};
        req.end = () => {};
        const res = new EventEmitter();
        res.statusCode = 200;
        res.headers = { "content-type": "text/event-stream" };
        res.setEncoding = () => {};
        res.resume = () => {};
        res.destroy = () => {};
        on_response(res);
        return req;
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    connectTimeoutMs: 10_000,
    setTimeoutFn(fn, delay) {
      const handle = { fn, delay, cleared: false, unref() {} };
      timers_b.push(handle);
      return handle;
    },
    clearTimeoutFn(handle) {
      if (handle) handle.cleared = true;
    },
  });
  controller_b.start();
  const leaked_connect_timers_b = timers_b.filter((item) => item.delay === 10_000 && !item.cleared);
  assert.equal(leaked_connect_timers_b.length, 0, "同步 200 SSE 响应后不得残留 connect_timer");
  assert.equal(set_timeout_zero_called, true, "同步 200 SSE 响应也应清除 socket 超时");
  controller_b.dispose();

  // 场景 C：request.end() 同步触发 error 事件，已挂起的 connect_timer 必须立即清理。
  const timers_c = [];
  const controller_c = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: {
      request() {
        const req = new EventEmitter();
        req.setTimeout = () => {};
        req.destroy = () => {};
        req.end = () => {
          req.emit("error", new Error("ECONNREFUSED"));
        };
        return req;
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    initialBackoffMs: 500,
    connectTimeoutMs: 10_000,
    setTimeoutFn(fn, delay) {
      const handle = { fn, delay, cleared: false, unref() {} };
      timers_c.push(handle);
      return handle;
    },
    clearTimeoutFn(handle) {
      if (handle) handle.cleared = true;
    },
  });
  controller_c.start();
  const leaked_connect_timers_c = timers_c.filter((item) => item.delay === 10_000 && !item.cleared);
  assert.equal(leaked_connect_timers_c.length, 0, "request.end 同步 error 后不得残留 connect_timer");
  controller_c.dispose();
});

test("T12-8：transport.request 传入字符串 URL、不清除外部监听，且非 200 响应优雅排空与超限强拆", async (t) => {
  const { FakeBrowserWindow } = create_fake_browser_window_factory();

  // 场景 1：真实 node:http + 类似 startup-stages.cjs 的包装层，收到 404 时：
  // - 首个参数必须为字符串（支持 url.includes）；
  // - 包装层在 response 上注册的 once("end") 必须正常触发，不被 removeAllListeners 或同步 destroy 阻断。
  const server = http.createServer((_req, res) => {
    res.writeHead(404, { "Content-Type": "text/plain; charset=utf-8" });
    res.end("404 page not found\n");
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise((resolve) => server.close(resolve)));

  const port = server.address().port;
  const observed_urls = [];
  let response_ended_resolve;
  const response_ended = new Promise((resolve) => {
    response_ended_resolve = resolve;
  });

  const wrapped_http = {
    request(url, options, callback) {
      observed_urls.push(url);
      assert.equal(typeof url, "string", "transport.request 首参必须为字符串 URL");
      assert.equal(url.includes(OVERLAY_STREAM_PATH), true);
      const req = http.request(url, options, (res) => {
        res.once("end", () => response_ended_resolve(res.statusCode));
        callback(res);
      });
      return req;
    },
  };

  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: wrapped_http,
    getBackendReady: () => ({ baseUrl: `http://127.0.0.1:${port}`, token: VALID_TOKEN }),
    initialBackoffMs: 60_000,
    connectTimeoutMs: 10_000,
  });

  controller.start();
  const status_code = await response_ended;
  assert.equal(status_code, 404, "404 响应应经 resume() 排空并正常触发外部 end 监听");
  assert.equal(observed_urls.length, 1);
  controller.dispose();

  // 场景 2：流销毁时仅解绑本模块自身监听，不得通过 removeAllListeners 删除调用方或外部监听；
  // 且非 200 响应体超过 64KB 排空上限时立即安全销毁。
  let external_req_marker_called = 0;
  let external_res_marker_called = 0;
  let captured_req = null;
  let captured_res_callback = null;
  const fake_http = {
    request(url, _options, on_response) {
      assert.equal(typeof url, "string");
      const req = new EventEmitter();
      req.destroyed = false;
      req.setTimeout = () => {};
      req.end = () => {};
      req.destroy = () => { req.destroyed = true; };
      req.on("external-marker", () => { external_req_marker_called += 1; });
      captured_req = req;
      captured_res_callback = on_response;
      return req;
    },
  };

  const controller_oversize = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    http: fake_http,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    initialBackoffMs: 60_000,
    connectTimeoutMs: 10_000,
  });

  controller_oversize.start();
  const oversized_res = new EventEmitter();
  oversized_res.statusCode = 500;
  oversized_res.headers = { "content-type": "text/plain" };
  oversized_res.destroyed = false;
  oversized_res.resume = () => {};
  oversized_res.destroy = () => { oversized_res.destroyed = true; };
  oversized_res.on("external-marker", () => { external_res_marker_called += 1; });

  captured_res_callback(oversized_res);
  assert.equal(oversized_res.destroyed, false, "未超限前保持优雅排空");
  oversized_res.emit("data", Buffer.alloc(65 * 1024));
  assert.equal(oversized_res.destroyed, true, "非 200 响应体超过 64KB 必须立即销毁");
  assert.equal(captured_req.destroyed, true, "超限销毁响应时应一并销毁请求");

  captured_req.emit("external-marker");
  oversized_res.emit("external-marker");
  assert.equal(external_req_marker_called, 1, "安全销毁不得误删请求上的外部监听");
  assert.equal(external_res_marker_called, 1, "安全销毁不得误删响应上的外部监听");
  controller_oversize.dispose();
});

test("T14：局内卡片叠加端到端（开关关闭零窗口零请求 → 开关打开 SSE 到真实叠加页渲染 → Visible:false 隐藏清屏 → 离局销毁）", async (t) => {
  const { JSDOM } = require("jsdom");
  const web_dir = path.join(__dirname, "..", "backend", "web");
  const augment_html = fs.readFileSync(path.join(web_dir, "mayhem-augment-overlay.html"), "utf8");
  const augment_js = fs.readFileSync(path.join(web_dir, "mayhem-augment-overlay.js"), "utf8");
  const preload_source = fs.readFileSync(path.join(__dirname, "overlay-preload.cjs"), "utf8");

  // 1. 验证无 screenToDipRect 时优先利用 overlayRect + clientRectDip 完成高 DPI 定位换算。
  const dip_from_client_rect = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      clientRectDip: { x: 0, y: 0, w: 1280, h: 720 },
      cardCount: 3,
    },
    {},
  );
  assert.deepEqual(dip_from_client_rect, { x: 287, y: 47, width: 705, height: 74 });

  // 2. 启动本地真实 SSE 服务端并统计 /mayhem-augment-overlay.html 请求次数。
  let active_sse_res = null;
  let overlay_page_requests = 0;
  const sse_server = await start_fake_sse_server(t, (req, res) => {
    if (req.url === OVERLAY_STREAM_PATH) {
      res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store" });
      res.write("data: ready\n\n");
      active_sse_res = res;
      return;
    }
    if (req.url === OVERLAY_PAGE_PATHS[TARGET_IN_GAME]) {
      overlay_page_requests += 1;
      res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
      res.end(augment_html);
      return;
    }
    res.writeHead(404);
    res.end("not found");
  });

  // 3. 在 FakeBrowserWindow.loadURL 时真实运行 overlay-preload.cjs 与 mayhem-augment-overlay.js。
  const mounted_doms = [];
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory({
    async on_load_url(win, page_url) {
      const html_body = await new Promise((resolve, reject) => {
        http.get(page_url, (resp) => {
          let text = "";
          resp.setEncoding("utf8");
          resp.on("data", (chunk) => { text += chunk; });
          resp.on("end", () => resolve({ status: resp.statusCode, text }));
        }).on("error", reject);
      });
      win.webContents.emit("did-navigate", {}, page_url, html_body.status, "OK");
      if (html_body.status !== 200) throw new Error(`HTTP ${html_body.status}`);

      const dom = new JSDOM(html_body.text, { url: page_url, runScripts: "outside-only" });
      const w = dom.window;
      Object.defineProperty(w, "innerWidth", { value: win.bounds.width, configurable: true, writable: true });
      Object.defineProperty(w, "innerHeight", { value: win.bounds.height, configurable: true, writable: true });
      Object.defineProperty(w, "devicePixelRatio", { value: 1.5, configurable: true, writable: true });

      const ipc_emitter = new EventEmitter();
      const orig_send = win.webContents.send.bind(win.webContents);
      win.webContents.send = (channel, payload) => {
        orig_send(channel, payload);
        ipc_emitter.emit(channel, {}, payload);
      };
      const fake_electron = {
        ipcRenderer: { on: (ch, fn) => ipc_emitter.on(ch, fn) },
        contextBridge: { exposeInMainWorld: (name, obj) => { w[name] = obj; } },
      };
      vm.runInNewContext(preload_source, {
        require: (id) => {
          if (id === "electron") return fake_electron;
          throw new Error(`unexpected require ${id}`);
        },
        queueMicrotask,
        Object,
        Set,
      });
      w.eval(augment_js);
      win.dom = dom;
      mounted_doms.push(dom);
    },
  });
  t.after(() => {
    for (const dom of mounted_doms) {
      dom.window.deepLegendsMayhemAugmentOverlay?.dispose?.();
      dom.window.close();
    }
  });

  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: {},
    isPackaged: true,
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
    initialBackoffMs: 25,
    maxBackoffMs: 100,
  });
  t.after(() => controller.dispose());
  controller.start();

  await waitFor(() => Boolean(active_sse_res), {
    label: "等待 SSE 建立握手",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ connected: Boolean(active_sse_res) }),
  });

  // 阶段 A（第一版默认开关关闭，后端不发 in-game 可见帧）：零局内窗口、零叠加页请求。
  await flush_microtasks();
  assert.equal(instances.length, 0);
  assert.equal(overlay_page_requests, 0);

  // 阶段 B（内部开关开启后后端推送模拟识别事件）：按 overlayRect + clientRectDip 定位并真实渲染卡片。
  const appear_msg = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    clientRectDip: { x: 0, y: 0, w: 1280, h: 720 },
    championId: 145,
    round: 2,
    rarity: "gold",
    cardCount: 3,
    settings: { recommendBadge: true, styleFitHint: true },
    cards: [
      {
        slot: 0,
        status: "ready",
        augmentId: 1029,
        tier: "S",
        winRate: 0.552,
        deltaWinRate: 0.016,
        pickRate: 0.124,
        stageRank: 2,
        stageTotal: 58,
        games: 12000,
        recommended: true,
        styleFit: { name: "攻速暴击", coreItems: [6672, 3031] },
      },
      { slot: 1, status: "loading", augmentId: 0 },
      { slot: 2, status: "unknown", augmentId: 0 },
    ],
  };
  active_sse_res.write(`data: ${JSON.stringify(appear_msg)}\n\n`);

  await waitFor(() => instances.length === 1 && instances[0].visible && instances[0].dom && !instances[0].dom.window.document.getElementById("mayhem-augment-overlay-stage").hidden, {
    label: "等待局内叠加窗创建加载并真实渲染卡片",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ count: instances.length, visible: instances[0]?.visible }),
  });

  const ig_win = instances[0];
  const stage = ig_win.dom.window.document.getElementById("mayhem-augment-overlay-stage");
  assert.equal(overlay_page_requests, 1);
  assert.deepEqual(ig_win.bounds, { x: 287, y: 47, width: 705, height: 74 });
  assert.equal(stage.querySelectorAll("[data-overlay-slot]").length, 3);
  assert.ok(stage.querySelector("[data-overlay-recommended]"));
  assert.match(stage.textContent, /55\.2%.*第 2 轮胜率.*契合 攻速暴击 流派/);
  assert.match(stage.textContent, /识别中/);
  assert.match(stage.textContent, /未识别/);

  // 阶段 C（选卡结束 Visible:false / hide destroy:false）：窗口瞬隐不销毁，渲染页同步清空隐藏。
  active_sse_res.write(`data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: false })}\n\n`);
  await waitFor(() => !is_window_shown(ig_win) && stage.hidden && stage.innerHTML === "", {
    label: "等待 Visible:false 隐藏窗口并清空渲染页",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: ig_win.visible, opacity: ig_win.opacity, stageHidden: stage.hidden }),
  });
  assert.equal(ig_win.destroyed, false, "Visible:false 软隐藏不得销毁窗口");

  // 阶段 D（离开对局 hide destroy:true）：彻底销毁局内窗口。
  active_sse_res.write(`data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: true })}\n\n`);
  await waitFor(() => ig_win.destroyed, {
    label: "等待离开对局彻底销毁局内窗口",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ destroyed: ig_win.destroyed }),
  });
  assert.equal(controller.getState().windows[TARGET_IN_GAME], false);
});

test("R326 T22：冷加载期间快速最小化/还原只呈现最后一帧，已就绪窗口快速显隐不残留旧帧", async () => {
  let resolve_load;
  const factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      return new Promise((resolve) => {
        resolve_load = () => {
          win.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const controller = createMayhemOverlayController({
    BrowserWindow: factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  const visible = (seq, x) => ({ type: TARGET_CHAMP_SELECT, visible: true, clientRect: { x, y: 20, w: 1600, h: 900 }, seq });

  // 冷加载：可见 → 最小化(foreground:false) → 还原到新位置，加载完成后只应用最后一帧。
  controller.handleMessage(visible(1, 10));
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: true, foreground: false, clientRect: { x: 10, y: 20, w: 1600, h: 900 }, seq: 2 });
  controller.handleMessage(visible(3, 70));
  await flush_microtasks();
  const win = factory.instances[0];
  assert.equal(win.visible, false, "冷加载未完成前不得显示");
  resolve_load();
  await flush_microtasks();
  assert.equal(win.visible, true);
  assert.equal(win.sent.length, 1, "冷加载首帧只推送最后一帧，旧帧被丢弃");
  assert.equal(win.sent[0].payload.seq, 3);
  assert.deepEqual(win.bounds, { x: 70, y: 20, width: 1600, height: 900 });
  assert.equal(win.actions.filter(([name]) => name === "showInactive").length, 1);

  // 已就绪：选人阶段维持真正 hide/showInactive，不启用 opacity 常驻；隐藏后清屏，再次可见只带新帧。
  assert.equal(win.options.opacity, undefined, "选人阶段窗口不得设置 opacity 构造项");
  controller.handleMessage({ type: "hide", target: TARGET_CHAMP_SELECT, destroy: false });
  assert.equal(win.visible, false);
  assert.equal(is_window_shown(win), false);
  assert.equal(win.sent.at(-1).payload.type, "hide", "隐藏时应通知页面清空旧内容");
  controller.handleMessage(visible(5, 120));
  assert.equal(win.visible, true);
  assert.equal(is_window_shown(win), true);
  assert.equal(win.sent.at(-1).payload.seq, 5);
  assert.equal(win.sent.filter((entry) => entry.payload.seq === 3).length, 1, "旧帧 seq=3 不得在还原时被重放");
  assert.deepEqual(win.bounds, { x: 120, y: 20, width: 1600, height: 900 });

  // 连续快速显隐：最后一条是隐藏则最终必须真正隐藏，且全程不调用 setOpacity。
  controller.handleMessage(visible(6, 130));
  controller.handleMessage({ type: "hide", target: TARGET_CHAMP_SELECT, destroy: false });
  controller.handleMessage(visible(7, 140));
  controller.handleMessage({ type: "hide", target: TARGET_CHAMP_SELECT, destroy: false });
  assert.equal(win.visible, false, "最后一条消息是隐藏时窗口必须处于隐藏");
  assert.equal(win.actions.some(([name]) => name === "setOpacity"), false, "选人阶段不得调用 setOpacity");
  controller.dispose();
});

test("R327 T32：进入海斗对局预建隐藏局内叠加窗，首轮零冷创建直接显示，离局彻底销毁", async (t) => {
  // 场景 1：通过 prewarm 提前预建 show:false 隐藏窗口并完成 loadURL，首轮 visible:true 到达时零新建、零重加载直接显示。
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    isPackaged: true,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  // 进入海斗对局发送 prewarm：创建隐藏窗且加载局内叠加页，绝不显示、绝不抢焦点。
  controller.handleMessage({
    type: "prewarm",
    target: TARGET_IN_GAME,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    dpiScale: 1,
  });
  await flush_microtasks();
  assert.equal(instances.length, 1, "进局 prewarm 应提前预建 1 个局内叠加窗");
  const win = instances[0];
  assert.equal(win.options.show, false);
  assert.equal(win.options.transparent, true);
  assert.equal(win.options.focusable, false);
  assert.equal(win.options.skipTaskbar, true);
  assert.equal(win.visible, false, "预建完成后必须保持隐藏");
  assert.equal(win.actions.some(([name]) => name === "show" || name === "focus" || name === "showInactive"), false);
  assert.deepEqual(
    win.actions.find(([name]) => name === "setIgnoreMouseEvents"),
    ["setIgnoreMouseEvents", true, undefined],
  );
  assert.equal(controller.getState().windows[TARGET_IN_GAME], true);
  assert.equal(controller.getState().slotStates[TARGET_IN_GAME], "ready");

  // 重复 prewarm 必须幂等，不得新建第二个窗口。
  controller.prewarm(TARGET_IN_GAME, { gameRect: { x: 0, y: 0, w: 1920, h: 1080 }, dpiScale: 1 });
  await flush_microtasks();
  assert.equal(instances.length, 1);

  // 首轮三选一到达：同步直接显示，不再创建新窗、不再调用 loadURL。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(instances.length, 1, "首轮可见必须直接复用预建窗口");
  assert.equal(win.actions.filter(([name]) => name === "loadURL").length, 1, "首轮可见不得重新 loadURL");
  assert.equal(win.visible, true, "首轮可见应同步立即 showInactive");
  assert.equal(win.actions.filter(([name]) => name === "showInactive").length, 1);

  // 活跃可见态下收到迟到的 prewarm，不得覆盖当前窗口位置或新建窗口。
  controller.handleMessage({
    type: "prewarm",
    target: TARGET_IN_GAME,
    gameRect: { x: 100, y: 100, w: 1280, h: 720 },
    dpiScale: 2,
  });
  assert.equal(instances.length, 1);
  assert.equal(win.visible, true);
  assert.deepEqual(win.bounds, { x: 431, y: 70, width: 1058, height: 111 });

  // 离局 destroy:true 彻底销毁。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(win.destroyed, true);
  assert.equal(controller.getState().windows[TARGET_IN_GAME], false);

  // 场景 2：支持 { type: "in-game", visible: false, prewarm: true } 无坐标占位预建；未曾显示直接离局也彻底销毁。
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false, prewarm: true });
  await flush_microtasks();
  assert.equal(instances.length, 2);
  const placeholder_win = instances[1];
  assert.equal(placeholder_win.visible, false);
  assert.equal(controller.getState().slotStates[TARGET_IN_GAME], "ready");
  // 未曾弹出任何三选一就离开对局，必须彻底销毁预建隐藏窗。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(placeholder_win.destroyed, true);
  assert.equal(controller.getState().windows[TARGET_IN_GAME], false);

  // 场景 3：预建 loadURL 尚未完成时离局 destroy:true，异步加载完成后绝不复活或显示。
  let resolve_slow_prewarm;
  const slow_factory = create_fake_browser_window_factory({
    on_load_url(w, url) {
      return new Promise((resolve) => {
        resolve_slow_prewarm = () => {
          w.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const slow_controller = createMayhemOverlayController({
    BrowserWindow: slow_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  slow_controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME });
  assert.equal(slow_factory.instances.length, 1);
  assert.equal(slow_controller.getState().slotStates[TARGET_IN_GAME], "loading");
  slow_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(slow_factory.instances[0].destroyed, true);
  resolve_slow_prewarm();
  await flush_microtasks();
  assert.equal(slow_factory.instances[0].visible, false);
  assert.equal(slow_controller.getState().windows[TARGET_IN_GAME], false);
  slow_controller.dispose();

  // 场景 4：通过真实 SSE 流验证同 chunk 内 prewarm + hide(destroy:true) 折叠不误建窗，以及正常 prewarm -> visible:true 复用。
  const sse_factory = create_fake_browser_window_factory();
  let sse_res = null;
  const sse_server = await start_fake_sse_server(t, (_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store" });
    res.write("data: ready\n\n");
    sse_res = res;
  });
  const sse_controller = createMayhemOverlayController({
    BrowserWindow: sse_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
  });
  t.after(() => sse_controller.dispose());
  sse_controller.start();
  await waitFor(() => Boolean(sse_res), {
    label: "等待 T32 预建 SSE 握手",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ connected: Boolean(sse_res) }),
  });

  // 同批 prewarm + destroy:true 折叠后不得建窗。
  sse_res.write(
    `data: ${JSON.stringify({ type: "prewarm", target: TARGET_IN_GAME })}\n\n`
    + `data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: true })}\n\n`,
  );
  await flush_microtasks();
  assert.equal(sse_factory.instances.length, 0, "同批 prewarm 后紧跟 destroy:true 不得误建窗");

  // 正常进局 prewarm -> 首轮 visible:true 复用同一窗口。
  sse_res.write(`data: ${JSON.stringify({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1 })}\n\n`);
  await waitFor(() => sse_factory.instances.length === 1 && sse_controller.getState().slotStates[TARGET_IN_GAME] === "ready", {
    label: "等待 SSE prewarm 预建就绪",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ count: sse_factory.instances.length, state: sse_controller.getState().slotStates[TARGET_IN_GAME] }),
  });
  assert.equal(sse_factory.instances[0].visible, false);

  sse_res.write(`data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: true, overlayRect: { x: 431, y: 70, w: 1058, h: 111 }, round: 1 })}\n\n`);
  await waitFor(() => sse_factory.instances[0].visible === true, {
    label: "等待首轮复用预建窗立即显示",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible }),
  });
  assert.equal(sse_factory.instances.length, 1);
  assert.deepEqual(sse_factory.instances[0].bounds, { x: 431, y: 70, width: 1058, height: 111 });

  // 场景 5：同批 TCP chunk 收到 [visible:true, prewarm]（两种 prewarm 形态），迟到 prewarm 绝不能抹除前一条可见帧。
  sse_res.write(`data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: false })}\n\n`);
  await waitFor(() => !is_window_shown(sse_factory.instances[0]), {
    label: "等待先隐藏窗口准备验证同批 [visible:true, prewarm]",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible, opacity: sse_factory.instances[0].opacity }),
  });

  sse_res.write(
    `data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: true, foreground: true, overlayRect: { x: 440, y: 72, w: 1058, h: 111 }, round: 2 })}\n\n`
    + `data: ${JSON.stringify({ type: "prewarm", target: TARGET_IN_GAME, gameRect: { x: 0, y: 0, w: 1280, h: 720 } })}\n\n`,
  );
  await waitFor(() => is_window_shown(sse_factory.instances[0]) && sse_factory.instances[0].bounds.x === 440, {
    label: "等待同批 [visible:true, type:prewarm] 保留可见帧弹出",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible, opacity: sse_factory.instances[0].opacity, bounds: sse_factory.instances[0].bounds }),
  });

  sse_res.write(`data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: false })}\n\n`);
  await waitFor(() => !is_window_shown(sse_factory.instances[0]), {
    label: "等待隐藏窗口准备验证同批 [visible:true, visible:false+prewarm:true]",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible, opacity: sse_factory.instances[0].opacity }),
  });

  sse_res.write(
    `data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: true, foreground: true, overlayRect: { x: 452, y: 74, w: 1058, h: 111 }, round: 3 })}\n\n`
    + `data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: false, prewarm: true, gameRect: { x: 0, y: 0, w: 1280, h: 720 } })}\n\n`,
  );
  await waitFor(() => is_window_shown(sse_factory.instances[0]) && sse_factory.instances[0].bounds.x === 452, {
    label: "等待同批 [visible:true, visible:false+prewarm:true] 保留可见帧弹出",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible, opacity: sse_factory.instances[0].opacity, bounds: sse_factory.instances[0].bounds }),
  });

  // 场景 6：同批 TCP chunk 收到 [hide(destroy:false), prewarm, visible:true]，必须清掉前置软隐藏避免多余隐藏闪烁。
  const action_count_before_fold = sse_factory.instances[0].actions.length;
  sse_res.write(
    `data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: false })}\n\n`
    + `data: ${JSON.stringify({ type: "prewarm", target: TARGET_IN_GAME, gameRect: { x: 0, y: 0, w: 1280, h: 720 } })}\n\n`
    + `data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: true, foreground: true, overlayRect: { x: 468, y: 76, w: 1058, h: 111 }, round: 4 })}\n\n`,
  );
  await waitFor(() => is_window_shown(sse_factory.instances[0]) && sse_factory.instances[0].bounds.x === 468, {
    label: "等待同批 [hide(destroy:false), prewarm, visible:true] 直接更新可见帧",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_factory.instances[0].visible, opacity: sse_factory.instances[0].opacity, bounds: sse_factory.instances[0].bounds }),
  });
  const actions_after_fold = sse_factory.instances[0].actions.slice(action_count_before_fold);
  assert.equal(
    actions_after_fold.some(([action, value]) => action === "hide" || (action === "setOpacity" && value === 0)),
    false,
    `同批 [hide(destroy:false), prewarm, visible:true] 不应残留隐藏或 setOpacity(0) 引发闪烁: ${JSON.stringify(actions_after_fold)}`,
  );

  // 纯函数级核验 coalesceBatchMessages 各种组合边界。
  const visible_frame = { type: TARGET_IN_GAME, visible: true, foreground: true, round: 1 };
  assert.deepEqual(
    coalesceBatchMessages([visible_frame, { type: "prewarm", target: TARGET_IN_GAME }]),
    [visible_frame],
    "同批 [visible:true, type:prewarm] 必须忽略迟到 prewarm",
  );
  assert.deepEqual(
    coalesceBatchMessages([visible_frame, { type: TARGET_IN_GAME, visible: false, prewarm: true }]),
    [visible_frame],
    "同批 [visible:true, visible:false+prewarm:true] 必须忽略迟到 prewarm",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
    ]),
    [
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
    ],
    "同批 [hide(destroy:false), prewarm] 不得抹除前置软隐藏指令",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1.25 },
      { type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1.5 },
    ]),
    [
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1.5 },
    ],
    "同批 [hide(destroy:false), prewarm1, prewarm2] 应折叠重复 prewarm 且保留前置软隐藏",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
      visible_frame,
    ]),
    [visible_frame],
    "同批 [hide(destroy:false), prewarm, visible:true] 必须清掉前置软隐藏与 prewarm，避免闪烁",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: TARGET_IN_GAME, visible: false, prewarm: true },
      visible_frame,
    ]),
    [visible_frame],
    "同批 [hide(destroy:false), visible:false+prewarm:true, visible:true] 必须清掉前置软隐藏与 prewarm",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: true },
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
      visible_frame,
    ]),
    [
      { type: "hide", target: TARGET_IN_GAME, destroy: true },
      visible_frame,
    ],
    "clear_pending_for 仅清除上次 destroy:true 之后的待发非销毁消息，必须保留 destroy:true 边界",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: "all", destroy: true },
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
      visible_frame,
    ]),
    [
      { type: "hide", target: "all", destroy: true },
      visible_frame,
    ],
    "broadcast destroy:true 边界同样不得被后续 clear_pending_for 误删",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_CHAMP_SELECT, destroy: false },
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
      visible_frame,
    ]),
    [
      { type: "hide", target: TARGET_CHAMP_SELECT, destroy: false },
      visible_frame,
    ],
    "clear_pending_for 必须严格按槽位隔离，不得误清其他槽的待发消息",
  );
  assert.deepEqual(
    coalesceBatchMessages([
      { type: "hide", target: TARGET_IN_GAME, destroy: false },
      { type: "prewarm", target: TARGET_IN_GAME },
      { type: "hide", target: TARGET_IN_GAME, destroy: true },
    ]),
    [{ type: "hide", target: TARGET_IN_GAME, destroy: true }],
    "同批末尾 destroy:true 必须清理前面全部同槽隐藏与预热消息",
  );

  controller.dispose();
});

test("R327 T32：多屏 screenToDipRect 第一优先，overlayRectDip 与 dpiScale 仅作无拓扑兜底并透传渲染页", async () => {
  let display_matching_calls = 0;
  let screen_to_dip_calls = 0;

  // 1. 无 screenToDipRect 时直接消费 payload.dpiScale，绝不调用 getDisplayMatching 做探测。
  const dip_from_scale = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      dpiScale: 1.5,
      cardCount: 3,
    },
    {
      getDisplayMatching() {
        display_matching_calls += 1;
        return { scaleFactor: 1 };
      },
    },
  );
  assert.deepEqual(dip_from_scale, { x: 287, y: 47, width: 705, height: 74 });
  assert.equal(display_matching_calls, 0, "直传 dpiScale 时不得触发 getDisplayMatching 探测");

  // 2a. 多屏异 DPI 优先级（遵守 mayhem_window.go R1-T9-3）：
  // 存在物理 overlayRect（例如左副屏 150% DPI 负物理坐标）且 screen.screenToDipRect 可用时，
  // 必须优先使用 screenToDipRect 按系统虚拟桌面拓扑换算，绝不被单屏估算的 overlayRectDip 抢占导致副屏错位。
  const dip_multi_monitor = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
      overlayRect: { x: -2449, y: 70, w: 1058, h: 111 },
      overlayRectDip: { x: -2593, y: 47, w: 705, h: 74 }, // 单屏物理原点估算值（相对虚拟桌面 DIP 已错位）
      dpiScale: 1.5,
    },
    {
      screenToDipRect(_win, rect) {
        screen_to_dip_calls += 1;
        assert.deepEqual(rect, { x: -2449, y: 70, width: 1058, height: 111 });
        // 左副屏真实虚拟桌面 DIP 原点为 -1920：(-2449 - (-2880))/1.5 - 1920 = -1633。
        return { x: -1633, y: 47, width: 705, height: 74 };
      },
      getDisplayMatching() {
        display_matching_calls += 1;
        return { scaleFactor: 1 };
      },
    },
  );
  assert.deepEqual(dip_multi_monitor, { x: -1633, y: 47, width: 705, height: 74 });
  assert.equal(screen_to_dip_calls, 1, "有物理矩形且 screenToDipRect 可用时必须第一优先调用 screenToDipRect");
  assert.equal(display_matching_calls, 0);

  // 2b. 仅当缺少 screenToDipRect（或缺少物理矩形）时，overlayRectDip 作为兜底直接生效且不触发 getDisplayMatching。
  const dip_fallback_no_api = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
      overlayRectDip: { x: 287, y: 47, w: 705, h: 74 },
    },
    {
      getDisplayMatching() {
        display_matching_calls += 1;
        return { scaleFactor: 1 };
      },
    },
  );
  assert.deepEqual(dip_fallback_no_api, { x: 287, y: 47, width: 705, height: 74 });
  assert.equal(display_matching_calls, 0, "无 screenToDipRect 时 overlayRectDip 兜底不得触发 getDisplayMatching");

  const dip_fallback_no_phys = computeOverlayBounds(
    TARGET_IN_GAME,
    {
      overlayRectDip: { x: 287, y: 47, w: 705, h: 74 },
    },
    {
      screenToDipRect() {
        screen_to_dip_calls += 1;
        return { x: 0, y: 0, width: 1, height: 1 };
      },
    },
  );
  assert.deepEqual(dip_fallback_no_phys, { x: 287, y: 47, width: 705, height: 74 });
  assert.equal(screen_to_dip_calls, 1, "无物理矩形时才直接使用 overlayRectDip，不调用 screenToDipRect");

  // 2c. 控制器端到端验证：多屏异 DPI 下窗口 bounds 与发往渲染页的 overlayRectDip 均以 screenToDipRect 拓扑结果为准。
  const multi_factory = create_fake_browser_window_factory();
  const multi_controller = createMayhemOverlayController({
    BrowserWindow: multi_factory.FakeBrowserWindow,
    screen: {
      screenToDipRect: () => ({ x: -1633, y: 47, width: 705, height: 74 }),
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  multi_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
    overlayRect: { x: -2449, y: 70, w: 1058, h: 111 },
    overlayRectDip: { x: -2593, y: 47, w: 705, h: 74 },
    dpiScale: 1.5,
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  await flush_microtasks();
  assert.equal(multi_factory.instances.length, 1);
  assert.deepEqual(multi_factory.instances[0].bounds, { x: -1633, y: 47, width: 705, height: 74 });
  assert.deepEqual(
    multi_factory.instances[0].sent[0].payload.overlayRectDip,
    { x: -1633, y: 47, w: 705, h: 74 },
    "发往渲染页的 overlayRectDip 必须同步对齐 screenToDipRect 实际窗口 DIP 坐标",
  );
  multi_controller.dispose();

  // 3. prewarm 直传 dpiScale 后，首帧 visible:true 即使未重复带 dpiScale/clientRectDip 也能免探测并透传给渲染页。
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  let controller_display_probes = 0;
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: {
      getDisplayMatching() {
        controller_display_probes += 1;
        return { scaleFactor: 1 };
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1.5 });
  await flush_microtasks();
  assert.equal(instances.length, 1);

  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(controller_display_probes, 0, "预热已传入 dpiScale，首帧不得再探测显示器缩放");
  assert.deepEqual(instances[0].bounds, { x: 287, y: 47, width: 705, height: 74 });
  assert.equal(instances[0].sent.length, 1);
  assert.equal(instances[0].sent[0].payload.dpiScale, 1.5, "主进程应向渲染页直传 dpiScale");
  assert.deepEqual(instances[0].sent[0].payload.overlayRectDip, { x: 287, y: 47, w: 705, h: 74 }, "主进程应向渲染页直传 overlayRectDip");

  // 离局销毁后，缓存的 dpiScale 必须清空。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
  });
  await flush_microtasks();
  assert.equal(controller_display_probes, 1, "离局销毁清空缓存后，无 dpiScale 才回退探测");

  controller.dispose();
});

test("R325 T14b：窗口未就绪时收到 hide_slot 清空缓存旧帧，就绪后不发送旧帧", async () => {
  let resolve_load;
  const factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      return new Promise((resolve) => {
        resolve_load = () => {
          win.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const controller = createMayhemOverlayController({
    BrowserWindow: factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  const make_in_game_frame = (seq) => ({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    cardCount: 3,
    seq,
  });

  // 1. 推送首帧触发创建局内窗口，此时窗口停留在 loading（未就绪）态并缓存了 seq=1。
  controller.handleMessage(make_in_game_frame(1));
  await flush_microtasks();
  assert.equal(factory.instances.length, 1);
  const win = factory.instances[0];
  assert.equal(win.visible, false, "窗口未就绪时不得提前显示");
  assert.equal(win.sent.length, 0, "窗口未就绪时不得发送旧帧");

  // 2. 窗口尚未就绪时收到软隐藏 hide_slot，应立刻清空 latest_payload 且不向未就绪页面发 IPC。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(win.destroyed, false, "软隐藏不得销毁窗口");
  assert.equal(win.visible, false);
  assert.equal(win.sent.length, 0, "未就绪态 hide_slot 不得向渲染页发送 IPC");

  // 3. 窗口加载完成后进入 ready 态：不得显示窗口，也不得发送隐藏前的旧帧 seq=1。
  resolve_load();
  await flush_microtasks();
  assert.equal(win.visible, false, "未就绪期已隐藏的窗口在晚就绪后必须保持隐藏");
  assert.equal(win.sent.length, 0, "晚就绪后不得发送被 hide_slot 清除的旧帧");
  assert.equal(win.actions.filter(([name]) => name === "showInactive").length, 0);

  // 4. 就绪后再次收到软隐藏：由于未就绪期已清掉 latest_payload，不得残留旧帧引用而误发 hide IPC。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(win.sent.length, 0, "未就绪期 hide_slot 必须已清空 latest_payload，就绪后再次隐藏不应补发 hide");

  // 5. 后续真正到来新帧 seq=2 时正常显示且仅发送新帧，不含旧帧 seq=1。
  controller.handleMessage(make_in_game_frame(2));
  assert.equal(win.visible, true);
  assert.equal(win.sent.length, 1);
  assert.equal(win.sent[0].payload.seq, 2);
  controller.dispose();
});

test("R327 T32 收尾：对齐后端 prewarm/dpiScale/foreground 契约的异 DPI 副屏与切后台完整链路", async () => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  let screen_to_dip_calls = 0;
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: {
      screenToDipRect(_win, rect) {
        screen_to_dip_calls += 1;
        // 模拟左副屏 150% DPI（物理起点 -2880 对应虚拟桌面 DIP 起点 -1920）
        return {
          x: -1920 + Math.round((rect.x - (-2880)) / 1.5),
          y: Math.round(rect.y / 1.5),
          width: Math.round(rect.width / 1.5),
          height: Math.round(rect.height / 1.5),
        };
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  // 1. 后端进局发出 MayhemOverlayPrewarmMessage（含负物理坐标副屏 gameRect 与 dpiScale:1.5）。
  controller.handleMessage({
    type: "prewarm",
    target: TARGET_IN_GAME,
    gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
    clientRectDip: { x: -1920, y: 0, w: 1920, h: 1200 },
    dpiScale: 1.5,
  });
  await flush_microtasks();
  assert.equal(instances.length, 1);
  const win = instances[0];
  assert.equal(win.visible, false, "进局 prewarm 必须保持隐藏");
  assert.equal(controller.getState().slotStates[TARGET_IN_GAME], "ready");

  // 2. 后端透传 dpiScale + foreground:true 首帧：复用预建窗直接 showInactive 并精确落在副屏 DIP 坐标。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
    overlayRect: { x: -2449, y: 117, w: 2018, h: 185 },
    clientRectDip: { x: -1920, y: 0, w: 1920, h: 1200 },
    dpiScale: 1.5,
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(instances.length, 1, "必须复用预建窗");
  assert.equal(win.visible, true);
  assert.ok(screen_to_dip_calls >= 1, "异 DPI 副屏定位必须走 screenToDipRect");
  assert.equal(win.sent.at(-1).payload.dpiScale, 1.5);

  // 3. 游戏切后台（后端补发 foreground:false）：立刻软隐藏但不销毁预建窗。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: false,
    gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
    overlayRect: { x: -2449, y: 117, w: 2018, h: 185 },
    dpiScale: 1.5,
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(win.visible, false, "foreground:false 必须立刻真正隐藏原生窗口");
  assert.equal(is_window_shown(win), false);
  assert.equal(win.opacity, 0);
  assert.equal(win.actions.filter(([name]) => name === "hide").length, 1);
  assert.equal(win.destroyed, false, "切后台不得销毁叠加窗");

  // 4. 切回前台（foreground:true）：立刻复用窗口通过 showInactive 恢复显示。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    gameRect: { x: -2880, y: 0, w: 2880, h: 1800 },
    overlayRect: { x: -2449, y: 117, w: 2018, h: 185 },
    dpiScale: 1.5,
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(win.visible, true, "切回前台必须立即恢复显示");
  assert.equal(is_window_shown(win), true);
  assert.equal(win.opacity, 1);
  assert.equal(win.actions.filter(([name]) => name === "showInactive").length, 2, "后台真隐藏后回前台应重新 showInactive");
  assert.equal(instances.length, 1);

  // 5. 换局或离局发 hide(destroy:true) 彻底销毁，新局 prewarm 重新建窗。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(win.destroyed, true);
  controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1.25 });
  await flush_microtasks();
  assert.equal(instances.length, 2, "新局 prewarm 应重建隐藏窗");
  assert.equal(instances[1].visible, false);

  controller.dispose();
});

test("R327 T32 返工：异常 dpiScale（非有限或超出 0.5-4）按未知 0 忽略，缺失 foreground 默认前台可见", async () => {
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  let display_probes = 0;
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: {
      getDisplayMatching() {
        display_probes += 1;
        return { scaleFactor: 1 };
      },
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  // 1. prewarm 带超范围或非有限 dpiScale：全部当作未知（0），不得污染缓存的 dpiScale。
  for (const bad_dpi of [0, -1, 0.25, 0.49, 4.01, 5, 99, Number.NaN, Number.POSITIVE_INFINITY]) {
    controller.handleMessage({
      type: "prewarm",
      target: TARGET_IN_GAME,
      dpiScale: bad_dpi,
    });
  }
  await flush_microtasks();
  assert.equal(instances.length, 1);

  // 2. 缺失 foreground 且带超范围 dpiScale:5：按默认前台可见显示，且触发降级探测（证明非法 dpiScale 未被采纳）。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 288, y: 70, w: 1344, h: 111 },
    dpiScale: 5,
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  const win = instances[0];
  assert.equal(win.visible, true, "缺失 foreground 必须默认前台可见");
  assert.ok(display_probes >= 1, "超范围 dpiScale:5 必须按未知 0 忽略并回退探测");

  // 3. 合法边界 dpiScale:0.5 与 4.0 应正常被记住并免探测透传。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  const probes_before_05 = display_probes;
  controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 0.5 });
  await flush_microtasks();
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 288, y: 70, w: 1344, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(display_probes, probes_before_05, "边界 0.5 有效，不应回退探测");
  assert.equal(instances[1].sent.at(-1).payload.dpiScale, 0.5, "边界 0.5 应被有效记住并透传");

  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  const probes_before_4 = display_probes;
  controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 4 });
  await flush_microtasks();
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    overlayRect: { x: 288, y: 70, w: 1344, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(display_probes, probes_before_4, "边界 4.0 有效，不应回退探测");
  assert.equal(instances[2].sent.at(-1).payload.dpiScale, 4, "边界 4.0 应被有效记住并透传");

  controller.dispose();
});

test("R328 T43：叠加窗无 DWM 淡入显示路径（选项、调用顺序、软隐藏不闪旧内容、IPC 去重与降级兜底）", async () => {
  // 1. 预建窗与首次显示：禁用 Windows thickFrame 动画、全透明底色、初始 opacity:0，首次调用顺序严格先送内容再显窗再置不透明。
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    isPackaged: true,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  controller.handleMessage({ type: "prewarm", target: TARGET_IN_GAME, dpiScale: 1 });
  await flush_microtasks();
  assert.equal(instances.length, 1);
  const win = instances[0];
  assert.equal(win.options.show, false);
  assert.equal(win.options.opacity, 0, "窗口初始 opacity 必须为 0，避免未就绪或定位前闪烁");
  assert.equal(win.options.thickFrame, false, "Windows 必须设 thickFrame:false 禁用 DWM 窗口过渡动画");
  assert.equal(win.options.backgroundColor, "#00000000", "透明叠加窗必须显式设置全透明背景防白/黑闪");
  assert.equal(win.options.frame, false);
  assert.equal(win.options.transparent, true);
  assert.equal(win.options.focusable, false);
  assert.equal(win.options.skipTaskbar, true);
  assert.equal(win.options.hasShadow, false);
  assert.equal(win.options.alwaysOnTop, true);
  assert.equal(win.opacity, 0);
  assert.equal(is_window_shown(win), false);

  const actions_before_first_show = win.actions.length;
  const round1_frame = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };
  controller.handleMessage(round1_frame);
  const first_show_actions = win.actions.slice(actions_before_first_show).map(([name, arg1]) => (
    name === "setOpacity" ? `${name}:${arg1}` : name
  ));
  assert.deepEqual(
    first_show_actions,
    ["setOpacity:0", "setBounds", "send", "setAlwaysOnTop", "setIgnoreMouseEvents", "showInactive", "setOpacity:1"],
    `首次显示必须按 setOpacity(0)->定位->send->置顶穿透->showInactive->setOpacity(1) 顺序执行，实际：${JSON.stringify(first_show_actions)}`,
  );
  assert.equal(win.actions.some(([name]) => name === "show" || name === "focus"), false, "严禁抢焦点");

  // 2. 可见态推送内容完全相同的 payload：主进程 JSON diff 去重，零重复 webContents.send 与原生调用。
  const sent_before_dup = win.sent.length;
  const actions_before_dup = win.actions.length;
  controller.handleMessage(JSON.parse(JSON.stringify(round1_frame)));
  assert.equal(win.sent.length, sent_before_dup, "相同 payload 不得重复 IPC 发送");
  assert.equal(win.actions.length, actions_before_dup, "相同 payload 不得触发多余窗口操作");

  // 3. 软隐藏（收起卡片）：先 setOpacity(0) 瞬隐再 send(hide) 清旧内容，绝不调用 win.hide()。
  const actions_before_hide = win.actions.length;
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  const hide_actions = win.actions.slice(actions_before_hide).map(([name, arg1]) => (
    name === "setOpacity" ? `${name}:${arg1}` : name
  ));
  assert.deepEqual(
    hide_actions,
    ["setOpacity:0", "send"],
    `软隐藏必须先 setOpacity(0) 瞬隐再发 hide 清旧内容，不得调 win.hide()，实际：${JSON.stringify(hide_actions)}`,
  );
  assert.equal(win.sent.at(-1).payload.type, "hide");
  assert.equal(win.opacity, 0);
  assert.equal(win.destroyed, false);

  // 重复软隐藏必须幂等，不再刷 setOpacity 或 send。
  const actions_before_second_hide = win.actions.length;
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  assert.equal(win.actions.length, actions_before_second_hide, "重复软隐藏应幂等无多余调用");

  // 4. 软隐藏后再次出现：不调用 showInactive，仅定位->推送新内容->置顶穿透->moveTop->setOpacity(1) 瞬显。
  const actions_before_reshow = win.actions.length;
  controller.handleMessage({
    ...round1_frame,
    overlayRect: { x: 440, y: 72, w: 1058, h: 111 },
    round: 2,
  });
  const reshow_actions = win.actions.slice(actions_before_reshow).map(([name, arg1]) => (
    name === "setOpacity" ? `${name}:${arg1}` : name
  ));
  assert.deepEqual(
    reshow_actions,
    ["setBounds", "send", "setAlwaysOnTop", "setIgnoreMouseEvents", "moveTop", "setOpacity:1"],
    `再次显示必须绕过 showInactive 走 moveTop + setOpacity(1) 瞬显，实际：${JSON.stringify(reshow_actions)}`,
  );
  assert.equal(win.actions.filter(([name]) => name === "showInactive").length, 1, "整个窗口生命周期仅首次调用 1 次 showInactive");
  assert.equal(win.actions.filter(([name]) => name === "hide").length, 0, "软隐藏不得调用 win.hide()");
  assert.equal(win.opacity, 1);

  controller.dispose();

  // 5. 降级兼容：当窗口对象不支持 setOpacity 时，优雅回退到 hide/showInactive。
  const fallback_factory = create_fake_browser_window_factory({ with_opacity: false });
  const fallback_controller = createMayhemOverlayController({
    BrowserWindow: fallback_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  fallback_controller.handleMessage(round1_frame);
  await flush_microtasks();
  const fb_win = fallback_factory.instances[0];
  assert.equal(fb_win.visible, true);
  fallback_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(fb_win.visible, false);
  assert.equal(fb_win.actions.filter(([name]) => name === "hide").length, 1);
  fallback_controller.handleMessage({ ...round1_frame, round: 2 });
  assert.equal(fb_win.visible, true);
  assert.equal(fb_win.actions.filter(([name]) => name === "showInactive").length, 2);
  fallback_controller.dispose();
});

test("R328 T43 返工1：硬件加速禁用或无法确认 GPU 合成时回退 hide/showInactive 并保留 thickFrame:false", async () => {
  const frame_r1 = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };

  // 分支 A：明确确认启用 GPU 合成且未禁用硬件加速 -> 局内三选一走 opacity:0 ↔ 1 + thickFrame:false。
  const gpu_factory = create_fake_browser_window_factory();
  const gpu_controller = createMayhemOverlayController({
    BrowserWindow: gpu_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    hardwareAccelerationDisabled: false,
    getGpuFeatureStatus: () => ({ gpu_compositing: "enabled" }),
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  gpu_controller.handleMessage(frame_r1);
  await flush_microtasks();
  const gpu_win = gpu_factory.instances[0];
  assert.equal(gpu_win.options.thickFrame, false);
  assert.equal(gpu_win.options.opacity, 0, "GPU 合成启用时局内窗应传 opacity:0");
  assert.equal(is_window_shown(gpu_win), true);
  gpu_controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  assert.equal(gpu_win.visible, true, "GPU 合成启用时局内软隐藏保留原生句柄避免 DWM 淡入");
  assert.equal(gpu_win.opacity, 0);
  assert.equal(gpu_win.actions.filter(([name]) => name === "hide").length, 0);
  gpu_controller.handleMessage({ ...frame_r1, round: 2 });
  assert.equal(gpu_win.opacity, 1);
  assert.equal(gpu_win.actions.filter(([name]) => name === "showInactive").length, 1);
  assert.equal(gpu_win.actions.filter(([name]) => name === "moveTop").length, 1);
  gpu_controller.dispose();

  // 分支 B：hardwareAccelerationDisabled=true -> 不传 opacity 构造项、零 setOpacity、保留 thickFrame:false、回退 hide/showInactive。
  const sw_factory = create_fake_browser_window_factory();
  const sw_controller = createMayhemOverlayController({
    BrowserWindow: sw_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    hardwareAccelerationDisabled: true,
    getGpuFeatureStatus: () => ({ gpu_compositing: "enabled" }),
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });
  sw_controller.handleMessage(frame_r1);
  await flush_microtasks();
  const sw_win = sw_factory.instances[0];
  assert.equal(sw_win.options.thickFrame, false, "禁用硬件加速时必须保留 thickFrame:false");
  assert.equal(sw_win.options.opacity, undefined, "禁用硬件加速时严禁传 opacity 构造项避免触发 SetLayeredWindowAttributes");
  assert.equal(sw_win.visible, true);
  sw_controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  assert.equal(sw_win.visible, false);
  assert.equal(sw_win.actions.filter(([name]) => name === "hide").length, 1);
  assert.equal(sw_win.sent.at(-1).payload.type, "hide");
  sw_controller.handleMessage({ ...frame_r1, round: 2 });
  assert.equal(sw_win.visible, true);
  assert.equal(sw_win.actions.filter(([name]) => name === "showInactive").length, 2);
  assert.equal(sw_win.actions.some(([name]) => name === "setOpacity"), false, "禁用硬件加速全程严禁调用 setOpacity");
  sw_controller.dispose();

  // 分支 C：未显式禁用硬件加速，但 GPU 合成处于软渲染、缺字段或探测抛错（无法确认 GPU 合成）-> 同样回退 hide/showInactive。
  const unconfirmed_probes = [
    { label: "disabled_software", fn: () => ({ gpu_compositing: "disabled_software" }) },
    { label: "unavailable_software", fn: () => ({ gpu_compositing: "unavailable_software" }) },
    { label: "empty_status", fn: () => ({}) },
    {
      label: "probe_throw",
      fn: () => {
        throw new Error("gpu info unavailable");
      },
    },
  ];
  for (const probe of unconfirmed_probes) {
    const logs = [];
    const probe_factory = create_fake_browser_window_factory();
    const probe_controller = createMayhemOverlayController({
      BrowserWindow: probe_factory.FakeBrowserWindow,
      screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
      hardwareAccelerationDisabled: false,
      getGpuFeatureStatus: probe.fn,
      getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
      log: (msg) => logs.push(msg),
    });
    probe_controller.handleMessage(frame_r1);
    await flush_microtasks();
    const pwin = probe_factory.instances[0];
    assert.equal(pwin.options.thickFrame, false, `${probe.label} 必须保留 thickFrame:false`);
    assert.equal(pwin.options.opacity, undefined, `${probe.label} 无法确认 GPU 合成时不得传 opacity 构造项`);
    assert.equal(pwin.visible, true);
    probe_controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
    assert.equal(pwin.visible, false, `${probe.label} 必须走真正 win.hide()`);
    assert.equal(pwin.actions.filter(([name]) => name === "hide").length, 1);
    probe_controller.handleMessage({ ...frame_r1, round: 2 });
    assert.equal(pwin.visible, true);
    assert.equal(pwin.actions.filter(([name]) => name === "showInactive").length, 2);
    assert.equal(pwin.actions.some(([name]) => name === "setOpacity"), false, `${probe.label} 全程不得调用 setOpacity`);
    if (probe.label === "probe_throw") {
      assert.equal(logs.some((line) => line.includes("gpu info unavailable")), true, "GPU 状态读取抛错时应记录日志而非静默吞错");
    }
    probe_controller.dispose();
  }
});

test("R328 T43 返工1：opacity 软隐藏仅限局内三选一，选人、后台、SSE 断线与对局结束均真正 hide 或 destroy", async (t) => {
  // 1. 选人阶段（champ-select）：保留 thickFrame:false，但始终真正 hide/showInactive，全程零 setOpacity。
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  const champ_frame = {
    type: TARGET_CHAMP_SELECT,
    visible: true,
    foreground: true,
    clientRect: { x: 100, y: 60, w: 1600, h: 900 },
    seq: 1,
  };
  controller.handleMessage(champ_frame);
  await flush_microtasks();
  const champ_win = instances[0];
  assert.equal(champ_win.options.thickFrame, false);
  assert.equal(champ_win.options.opacity, undefined, "选人阶段不得启用 opacity 构造项");
  assert.equal(champ_win.visible, true);
  controller.handleMessage({ type: TARGET_CHAMP_SELECT, visible: false });
  assert.equal(champ_win.visible, false, "选人阶段隐藏必须调用真正 win.hide()");
  assert.equal(champ_win.actions.filter(([name]) => name === "hide").length, 1);
  controller.handleMessage({ ...champ_frame, seq: 2 });
  assert.equal(champ_win.visible, true);
  assert.equal(champ_win.actions.filter(([name]) => name === "showInactive").length, 2);
  assert.equal(champ_win.actions.some(([name]) => name === "setOpacity"), false, "选人阶段全程严禁 setOpacity");

  // 2. 局内三选一（in-game）：正常收起走 opacity 软隐藏；切后台（含可见态与已软隐藏态）真正 win.hide()；
  //    全局 hide(all) 真正 win.hide()；对局结束 destroy:true 彻底销毁。
  const ig_frame = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };
  controller.handleMessage(ig_frame);
  await flush_microtasks();
  const ig_win = instances[1];
  assert.equal(ig_win.options.opacity, 0);
  assert.equal(is_window_shown(ig_win), true);

  // 2a. 正常选卡收起 -> 仅 setOpacity(0)，不调 win.hide()。
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  assert.equal(ig_win.visible, true);
  assert.equal(ig_win.opacity, 0);
  assert.equal(ig_win.actions.filter(([name]) => name === "hide").length, 0);

  // 2b. 已处于软隐藏态时游戏切后台（foreground:false）-> 必须把常驻窗真正 win.hide() 释放顶层状态。
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false, foreground: false });
  assert.equal(ig_win.visible, false, "软隐藏态切后台也必须真正 win.hide()");
  assert.equal(ig_win.actions.filter(([name]) => name === "hide").length, 1);

  // 2c. 切回前台恢复 -> 经 showInactive + setOpacity(1) 恢复显示。
  controller.handleMessage({ ...ig_frame, round: 2 });
  assert.equal(ig_win.visible, true);
  assert.equal(ig_win.opacity, 1);
  assert.equal(ig_win.actions.filter(([name]) => name === "showInactive").length, 2);

  // 2d. 全局 hide(target:"all", destroy:false) -> 两个窗口均真正 win.hide()。
  controller.handleMessage({ type: "hide", target: "all", destroy: false });
  assert.equal(champ_win.visible, false);
  assert.equal(ig_win.visible, false, "全局 hide(all) 必须真正 win.hide()");
  assert.equal(ig_win.actions.filter(([name]) => name === "hide").length, 2);

  // 2e. 恢复后再收到对局结束（destroy:true）-> 彻底销毁。
  controller.handleMessage({ ...ig_frame, round: 3 });
  assert.equal(is_window_shown(ig_win), true);
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  assert.equal(ig_win.destroyed, true, "对局结束 destroy:true 必须彻底销毁局内窗");
  assert.equal(controller.getState().windows[TARGET_IN_GAME], false);
  controller.dispose();

  // 3. 局内 SSE 断线（可见态断线与软隐藏态断线）均必须真正 win.hide()，重连后经 showInactive + setOpacity(1) 恢复。
  let stream_count = 0;
  let active_res = null;
  const sse_server = await start_fake_sse_server(t, (req, res) => {
    if (req.url !== OVERLAY_STREAM_PATH) {
      res.writeHead(404);
      res.end();
      return;
    }
    stream_count += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store" });
    active_res = res;
    if (stream_count === 1) {
      res.write(`data: ${JSON.stringify(ig_frame)}\n\n`);
    } else if (stream_count === 2) {
      res.write(`data: ${JSON.stringify({ ...ig_frame, round: 2 })}\n\n`);
    } else {
      res.write(`data: ${JSON.stringify({ ...ig_frame, round: 3 })}\n\n`);
    }
  });
  const sse_factory = create_fake_browser_window_factory();
  const sse_controller = createMayhemOverlayController({
    BrowserWindow: sse_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
    initialBackoffMs: 25,
    maxBackoffMs: 50,
  });
  t.after(() => {
    sse_controller.dispose();
  });

  sse_controller.start();
  await waitFor(() => sse_factory.instances.length === 1 && is_window_shown(sse_factory.instances[0]), {
    label: "等待局内 SSE 首帧显示",
    idleMs: 2000,
    hardMs: 5000,
  });
  const sse_win = sse_factory.instances[0];

  // 可见态断线 -> 真正 win.hide()（visible:false, opacity:0）。
  active_res.end();
  sse_server.destroy_sockets();
  await waitFor(() => sse_win.visible === false && sse_win.opacity === 0, {
    label: "等待可见态 SSE 断线后真正 hide 局内窗",
    idleMs: 2000,
    hardMs: 5000,
    progress: () => ({ visible: sse_win.visible, opacity: sse_win.opacity }),
  });
  assert.equal(sse_win.actions.filter(([name]) => name === "hide").length, 1);

  // 重连恢复 round 2 -> showInactive + setOpacity(1)。
  await waitFor(() => stream_count === 2 && sse_win.visible === true && sse_win.opacity === 1 && sse_win.sent.at(-1).payload.round === 2, {
    label: "等待 SSE 重连恢复局内窗显示",
    idleMs: 2000,
    hardMs: 5000,
  });
  assert.equal(sse_win.actions.filter(([name]) => name === "showInactive").length, 2);

  // 软隐藏态下再次断线 -> 同样必须把 opacity:0 常驻窗真正 win.hide()。
  active_res.write(`data: ${JSON.stringify({ type: TARGET_IN_GAME, visible: false })}\n\n`);
  await waitFor(() => sse_win.visible === true && sse_win.opacity === 0, {
    label: "等待进入软隐藏态",
    idleMs: 2000,
    hardMs: 5000,
  });
  active_res.end();
  sse_server.destroy_sockets();
  await waitFor(() => sse_win.visible === false, {
    label: "等待软隐藏态断线后真正 hide 局内窗",
    idleMs: 2000,
    hardMs: 5000,
  });
  assert.equal(sse_win.actions.filter(([name]) => name === "hide").length, 2);
});

test("R328 T43 返工1：IPC diff 去重不吞同内容复显与仅改 bounds 更新", async () => {
  let dip_scale = 1;
  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: {
      screenToDipRect: (_w, rect) => ({
        x: Math.round(rect.x / dip_scale),
        y: Math.round(rect.y / dip_scale),
        width: Math.round(rect.width / dip_scale),
        height: Math.round(rect.height / dip_scale),
      }),
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
  });

  const round1_frame = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };

  controller.handleMessage(round1_frame);
  await flush_microtasks();
  const win = instances[0];
  assert.equal(win.sent.length, 1);

  // 1. 软隐藏后以完全相同内容复显：不得被 IPC diff 吞掉，必须重新发送给渲染页并恢复可见。
  controller.handleMessage({ type: TARGET_IN_GAME, visible: false });
  assert.equal(win.sent.at(-1).payload.type, "hide");
  const sent_before_same_reshow = win.sent.length;
  controller.handleMessage(JSON.parse(JSON.stringify(round1_frame)));
  assert.equal(win.sent.length, sent_before_same_reshow + 1, "软隐藏后同内容复显绝不能被 IPC 去重吞掉");
  assert.equal(win.sent.at(-1).payload.type, TARGET_IN_GAME);
  assert.equal(win.sent.at(-1).payload.round, 1);
  assert.equal(is_window_shown(win), true);

  // 2. 切后台真隐藏后以完全相同内容恢复前台：同样不得被 IPC diff 吞掉。
  controller.handleMessage({ ...round1_frame, foreground: false });
  assert.equal(win.visible, false);
  const sent_before_fg_restore = win.sent.length;
  controller.handleMessage(JSON.parse(JSON.stringify(round1_frame)));
  assert.equal(win.sent.length, sent_before_fg_restore + 1, "切后台真隐藏后同内容恢复前台不得被 IPC 去重吞掉");
  assert.equal(win.visible, true);
  assert.equal(win.opacity, 1);

  // 3. 可见态卡片内容完全不变，仅改 overlayRect bounds：setBounds 与 webContents.send 均必须触发。
  const sent_before_bounds_only = win.sent.length;
  const bounds_calls_before = win.actions.filter(([name]) => name === "setBounds").length;
  controller.handleMessage({
    ...JSON.parse(JSON.stringify(round1_frame)),
    overlayRect: { x: 500, y: 90, w: 1200, h: 126 },
  });
  assert.equal(win.actions.filter(([name]) => name === "setBounds").length, bounds_calls_before + 1, "仅改 overlayRect 必须触发 setBounds");
  assert.deepEqual(win.bounds, { x: 500, y: 90, width: 1200, height: 126 });
  assert.equal(win.sent.length, sent_before_bounds_only + 1, "仅改 overlayRect 必须向渲染页发送带新 overlayRectDip 的更新");
  assert.deepEqual(win.sent.at(-1).payload.overlayRectDip, { x: 500, y: 90, w: 1200, h: 126 });

  // 4. 可见态原始 payload 一字未改，仅显示器 screenToDipRect 缩放改变导致 DIP bounds 变更：同样不吞更新。
  dip_scale = 1.5;
  const sent_before_dpi_bounds = win.sent.length;
  const bounds_calls_before_dpi = win.actions.filter(([name]) => name === "setBounds").length;
  controller.handleMessage({
    ...JSON.parse(JSON.stringify(round1_frame)),
    overlayRect: { x: 500, y: 90, w: 1200, h: 126 },
  });
  assert.equal(win.actions.filter(([name]) => name === "setBounds").length, bounds_calls_before_dpi + 1, "仅 DIP 缩放变更必须触发 setBounds");
  assert.deepEqual(win.bounds, { x: 333, y: 60, width: 800, height: 84 });
  assert.equal(win.sent.length, sent_before_dpi_bounds + 1, "仅 DIP bounds 变更必须刷新渲染页 overlayRectDip");
  assert.deepEqual(win.sent.at(-1).payload.overlayRectDip, { x: 333, y: 60, w: 800, h: 84 });

  // 5. 选人窗可见态仅改 clientRect（其余字段不变）：setBounds 与 send 均不被去重吞掉。
  dip_scale = 1;
  const champ_base = {
    type: TARGET_CHAMP_SELECT,
    visible: true,
    foreground: true,
    clientRect: { x: 100, y: 50, w: 1600, h: 900 },
    selfChampionId: 145,
  };
  controller.handleMessage(champ_base);
  await flush_microtasks();
  const champ_win = instances[1];
  const champ_sent_before = champ_win.sent.length;
  const champ_bounds_before = champ_win.actions.filter(([name]) => name === "setBounds").length;
  controller.handleMessage({ ...champ_base, clientRect: { x: 180, y: 90, w: 1600, h: 900 } });
  assert.equal(champ_win.actions.filter(([name]) => name === "setBounds").length, champ_bounds_before + 1);
  assert.deepEqual(champ_win.bounds, { x: 180, y: 90, width: 1600, height: 900 });
  assert.equal(champ_win.sent.length, champ_sent_before + 1);

  controller.dispose();
});

test("R328 T43 返工2：全局 hide(all/空/缺省, destroy:false) 经 coalesceBatchMessages 与真实 SSE 路径均真正 win.hide()", async (t) => {
  const ig_frame = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };

  // 1. 纯函数级核验 coalesceBatchMessages 拆槽时保留全局强制真隐藏标记，且不影响单槽软隐藏。
  for (const global_hide of [
    { type: "hide", target: "all", destroy: false },
    { type: "hide", target: "", destroy: false },
    { type: "hide", destroy: false },
  ]) {
    assert.deepEqual(
      coalesceBatchMessages([global_hide]),
      [
        { type: "hide", target: TARGET_CHAMP_SELECT, destroy: false, forceNativeHide: true },
        { type: "hide", target: TARGET_IN_GAME, destroy: false, forceNativeHide: true },
      ],
      `全局 hide(${JSON.stringify(global_hide)}) 拆槽后必须透传 forceNativeHide:true`,
    );
  }
  assert.deepEqual(
    coalesceBatchMessages([{ type: "hide", target: TARGET_IN_GAME, destroy: false }]),
    [{ type: "hide", target: TARGET_IN_GAME, destroy: false }],
    "单槽 hide(in-game, destroy:false) 必须保持软隐藏语义，不得附加 forceNativeHide:true",
  );
  assert.deepEqual(
    coalesceBatchMessages([{ type: "hide", target: "all", destroy: false }, ig_frame]),
    [
      { type: "hide", target: TARGET_CHAMP_SELECT, destroy: false, forceNativeHide: true },
      ig_frame,
    ],
    "同批 [全局 hide(all), 局内可见帧] 应折叠局内待隐藏并保留选人槽 forceNativeHide:true",
  );

  // 2. 完整真实 SSE 链路端到端验证：response data -> SSE parser -> coalesce_batch_messages -> handle_message -> hide_slot。
  let active_res = null;
  const sse_server = await start_fake_sse_server(t, (req, res) => {
    if (req.url !== OVERLAY_STREAM_PATH) {
      res.writeHead(404);
      res.end();
      return;
    }
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store" });
    active_res = res;
    res.write(`data: ${JSON.stringify(ig_frame)}\n\n`);
  });

  const { FakeBrowserWindow, instances } = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => ({ gpu_compositing: "enabled" }),
    getBackendReady: () => ({ baseUrl: sse_server.base_url, token: VALID_TOKEN }),
  });
  t.after(() => {
    controller.dispose();
  });

  controller.start();
  await waitFor(() => instances.length === 1 && is_window_shown(instances[0]), {
    label: "等待 SSE 首帧展示局内窗",
    idleMs: 2000,
    hardMs: 5000,
  });
  const win = instances[0];
  assert.equal(win.options.opacity, 0);
  assert.equal(win.visible, true);
  assert.equal(win.opacity, 1);

  // 2a. 经真实 SSE 发送单槽 hide(in-game, destroy:false) -> 维持 opacity:0 软隐藏，不调用 win.hide()。
  active_res.write(`data: ${JSON.stringify({ type: "hide", target: TARGET_IN_GAME, destroy: false })}\n\n`);
  await waitFor(() => win.opacity === 0 && win.sent.at(-1)?.payload?.type === "hide", {
    label: "等待单槽 hide 软隐藏生效",
    idleMs: 2000,
    hardMs: 5000,
  });
  assert.equal(win.visible, true, "单槽 hide(in-game, destroy:false) 仍应维持 opacity 软隐藏");
  assert.equal(win.actions.filter(([name]) => name === "hide").length, 0);

  // 2b. 经真实 SSE 发送全局 hide(target:"all", destroy:false) -> 即使处于软隐藏态也必须真正 win.hide()。
  active_res.write(`data: ${JSON.stringify({ type: "hide", target: "all", destroy: false })}\n\n`);
  await waitFor(() => win.visible === false && win.actions.filter(([name]) => name === "hide").length === 1, {
    label: "等待真实 SSE 全局 hide(all) 触发 win.hide()",
    idleMs: 2000,
    hardMs: 5000,
  });

  // 2c. 经真实 SSE 恢复显示后，发送全局 hide(target:"", destroy:false) -> 可见态同样先归零再真正 win.hide()。
  active_res.write(`data: ${JSON.stringify({ ...ig_frame, round: 2 })}\n\n`);
  await waitFor(() => is_window_shown(win) && win.sent.at(-1)?.payload?.round === 2, {
    label: "等待局内窗恢复显示 round 2",
    idleMs: 2000,
    hardMs: 5000,
  });
  active_res.write(`data: ${JSON.stringify({ type: "hide", target: "", destroy: false })}\n\n`);
  await waitFor(() => win.visible === false && win.opacity === 0 && win.actions.filter(([name]) => name === "hide").length === 2, {
    label: "等待真实 SSE 全局 hide(空 target) 触发 win.hide()",
    idleMs: 2000,
    hardMs: 5000,
  });

  // 2d. 经真实 SSE 恢复显示后，发送缺省 target 的全局 hide(destroy:false) -> 同样真正 win.hide()。
  active_res.write(`data: ${JSON.stringify({ ...ig_frame, round: 3 })}\n\n`);
  await waitFor(() => is_window_shown(win) && win.sent.at(-1)?.payload?.round === 3, {
    label: "等待局内窗恢复显示 round 3",
    idleMs: 2000,
    hardMs: 5000,
  });
  active_res.write(`data: ${JSON.stringify({ type: "hide", destroy: false })}\n\n`);
  await waitFor(() => win.visible === false && win.opacity === 0 && win.actions.filter(([name]) => name === "hide").length === 3, {
    label: "等待真实 SSE 全局 hide(缺省 target) 触发 win.hide()",
    idleMs: 2000,
    hardMs: 5000,
  });
});

test("R328 T43 返工2：首次建窗 GPU 降级记一次性脱敏特性日志", async () => {
  const frame_r1 = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };

  // 1. 首次检测到 GPU 降级记一次性日志，只记 GPU 特性状态且绝不泄漏其他字段或隐私路径。
  const initial_logs = [];
  const initial_factory = create_fake_browser_window_factory();
  const initial_controller = createMayhemOverlayController({
    BrowserWindow: initial_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => ({
      gpu_compositing: "disabled_software",
      gpu_driver: "C:\\Users\\secret_user\\driver.dll",
    }),
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    log: (msg) => initial_logs.push(msg),
  });
  initial_controller.handleMessage(frame_r1);
  await flush_microtasks();
  initial_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  initial_controller.handleMessage({ ...frame_r1, round: 2 });
  await flush_microtasks();
  const fallback_logs = initial_logs.filter((line) => line.includes("GPU 合成降级"));
  assert.equal(fallback_logs.length, 1, "首次 GPU 降级应仅记录一条日志避免刷屏");
  assert.match(fallback_logs[0], /gpu_compositing=disabled_software/);
  assert.doesNotMatch(initial_logs.join("\n"), /secret_user|driver\.dll/, "日志严禁包含驱动或用户隐私字段");
  initial_controller.dispose();

  // 2. 非法/含隐私路径的异常状态值应规整为 unknown，不把原文写入日志。
  const sanitize_logs = [];
  const sanitize_factory = create_fake_browser_window_factory();
  const sanitize_controller = createMayhemOverlayController({
    BrowserWindow: sanitize_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => ({ gpu_compositing: "bad /Users/private/info" }),
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    log: (msg) => sanitize_logs.push(msg),
  });
  sanitize_controller.handleMessage(frame_r1);
  await flush_microtasks();
  assert.equal(sanitize_logs.some((line) => line.includes("gpu_compositing=unknown")), true);
  assert.doesNotMatch(sanitize_logs.join("\n"), /private/, "异常状态值不得原样落盘");
  sanitize_controller.dispose();
});

test("R328 T43 返工3：GPU 探测连续抛错纳入 log_gpu_fallback_once 统一防重只记 1 条脱敏日志", async () => {
  const frame_r1 = {
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029, winRate: 0.552, games: 120 }],
  };

  // 1. 跨局连续建窗均触发 getGpuFeatureStatus() 抛错时，统一经 log_gpu_fallback_once 防重只记 1 条日志。
  const throw_logs = [];
  let probe_calls = 0;
  const throw_factory = create_fake_browser_window_factory();
  const throw_controller = createMayhemOverlayController({
    BrowserWindow: throw_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => {
      probe_calls += 1;
      throw new Error("gpu info unavailable");
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    log: (msg) => throw_logs.push(msg),
  });
  throw_controller.handleMessage(frame_r1);
  await flush_microtasks();
  throw_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  throw_controller.handleMessage({ ...frame_r1, round: 2 });
  await flush_microtasks();
  throw_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  throw_controller.handleMessage({ ...frame_r1, round: 3 });
  await flush_microtasks();

  assert.equal(probe_calls, 3, "三次独立建窗均应读取一次 GPU 特性状态");
  assert.equal(throw_factory.instances.length, 3);
  for (const win of throw_factory.instances) {
    assert.equal(win.options.opacity, undefined, "探测抛错时建窗不得启用 opacity 模式");
    assert.equal(win.actions.some(([name]) => name === "setOpacity"), false);
  }
  assert.equal(throw_logs.length, 1, "连续探测抛错必须经 log_gpu_fallback_once 统一防重只记 1 条日志");
  assert.match(throw_logs[0], /gpu_compositing=probe_error/);
  assert.match(throw_logs[0], /gpu info unavailable/);
  throw_controller.dispose();

  // 2. 抛错消息含本地路径或隐私信息时应规整为 unknown，连续抛错仍只记 1 条日志。
  const private_logs = [];
  const private_factory = create_fake_browser_window_factory();
  const private_controller = createMayhemOverlayController({
    BrowserWindow: private_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => {
      throw new Error("failed reading C:\\Users\\secret_user\\gpu.dll");
    },
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    log: (msg) => private_logs.push(msg),
  });
  private_controller.handleMessage(frame_r1);
  await flush_microtasks();
  private_controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: true });
  private_controller.handleMessage({ ...frame_r1, round: 2 });
  await flush_microtasks();

  assert.equal(private_logs.length, 1, "含路径抛错连续触发仍应仅记 1 条日志");
  assert.match(private_logs[0], /gpu_compositing=probe_error/);
  assert.match(private_logs[0], /detail=unknown/);
  assert.doesNotMatch(private_logs.join("\n"), /secret_user|gpu\.dll/, "抛错日志严禁泄漏本地路径或用户隐私");
  private_controller.dispose();
});

test("R329 T59：局内叠加窗首次呈现上报脱敏 mayhem_overlay_present_timing（含 prewarm_hit/opacity_mode/限流与异常隔离）", async () => {
  let clock = 10000;
  const reported = [];
  const factory = create_fake_browser_window_factory();
  const controller = createMayhemOverlayController({
    BrowserWindow: factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    getGpuFeatureStatus: () => ({ gpu_compositing: "enabled" }),
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    now: () => clock,
    reportPresentTiming: (ev) => reported.push(ev),
  });

  // 1. 预建就绪后收到 appear 首帧：prewarm_hit=true、opacity_mode=true、精确透传 state_to_sse_ms 与 hero_cache_hit。
  controller.handleMessage({
    type: "prewarm",
    target: TARGET_IN_GAME,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    dpiScale: 1.5,
  });
  await flush_microtasks();
  assert.equal(reported.length, 0, "prewarm 阶段不得上报 present_timing");

  clock += 500;
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    stateToSseMs: 12,
    heroCacheHit: true,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  assert.equal(reported.length, 1);
  assert.deepEqual(reported[0], {
    event: "mayhem_overlay_present_timing",
    reason: "presented",
    state_to_sse_ms: 12,
    sse_to_present_ms: 0,
    prewarm_hit: true,
    opacity_mode: true,
    hero_cache_hit: true,
  });

  // 2. 可见态后续 update 不重复上报；150ms 限流窗内快速收起再展开被限流；超过 150ms 后再次呈现正常上报。
  clock += 20;
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    stateToSseMs: 8,
    heroCacheHit: true,
    cards: [{ slot: 0, status: "ready", augmentId: 1030 }],
  });
  assert.equal(reported.length, 1, "已呈现后的增量 update 不应重复上报 present_timing");

  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  clock += 50;
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    stateToSseMs: 5,
    heroCacheHit: true,
    cards: [{ slot: 0, status: "ready", augmentId: 1030 }],
  });
  assert.equal(reported.length, 1, "150ms 限流窗内不应重复上报");

  // 3. 销毁后冷建窗（加载耗 28ms）且禁用硬件加速（opacity_mode=false）：prewarm_hit=false、sse_to_present_ms=28。
  controller.dispose();
  let cold_clock = 50000;
  const cold_reported = [];
  let resolve_cold_load;
  const cold_factory = create_fake_browser_window_factory({
    on_load_url(win, url) {
      return new Promise((resolve) => {
        resolve_cold_load = () => {
          win.webContents.emit("did-navigate", {}, url, 200, "OK");
          resolve();
        };
      });
    },
  });
  const cold_controller = createMayhemOverlayController({
    BrowserWindow: cold_factory.FakeBrowserWindow,
    screen: { screenToDipRect: (_w, rect) => ({ ...rect }) },
    hardwareAccelerationDisabled: true,
    getBackendReady: () => ({ baseUrl: "http://127.0.0.1:47391", token: VALID_TOKEN }),
    now: () => cold_clock,
    reportPresentTiming: (ev) => cold_reported.push(ev),
  });
  cold_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    stateToSseMs: 7,
    heroCacheHit: true,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  // 冷建窗加载期间到达不含 appear 字段的 update 帧，仍须保留首帧 stateToSseMs 与 heroCacheHit。
  cold_clock += 10;
  cold_controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    foreground: true,
    overlayRect: { x: 431, y: 70, w: 1058, h: 111 },
    round: 1,
    cardCount: 3,
    cards: [{ slot: 0, status: "ready", augmentId: 1029 }],
  });
  cold_clock += 18;
  resolve_cold_load();
  await flush_microtasks();
  assert.equal(cold_reported.length, 1);
  assert.deepEqual(cold_reported[0], {
    event: "mayhem_overlay_present_timing",
    reason: "presented",
    state_to_sse_ms: 7,
    sse_to_present_ms: 28,
    prewarm_hit: false,
    opacity_mode: false,
    hero_cache_hit: true,
  });
  cold_controller.dispose();
});
