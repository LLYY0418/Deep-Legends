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
  TARGET_CHAMP_SELECT,
  TARGET_IN_GAME,
  computeInGameBandPhysicalRect,
  computeOverlayBounds,
  createSseParser,
  createMayhemOverlayController,
} = require("./mayhem-overlay.cjs");

const VALID_TOKEN = "T".repeat(40);

function flush_microtasks() {
  return new Promise((resolve) => setImmediate(resolve));
}

// 参照 share-export.test.cjs:72-96 构造可控 FakeBrowserWindow。
function create_fake_browser_window_factory({ on_load_url } = {}) {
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

  // hide(destroy:false) 必须调用 hide() 且不销毁。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(first_win.visible, false);
  assert.equal(first_win.destroyed, false);
  assert.equal(first_win.actions.filter(([name]) => name === "hide").length, 1);

  // 再次可见时复用同一个窗口实例并重新置顶 showInactive。
  controller.handleMessage({
    type: TARGET_IN_GAME,
    visible: true,
    gameRect: { x: 0, y: 0, w: 1920, h: 1080 },
    round: 2,
  });
  await flush_microtasks();
  assert.equal(instances.length, 1, "hide 后复用已创建窗口，不得重复新建");
  assert.equal(first_win.visible, true);
  assert.equal(first_win.sent.at(-1).payload.round, 2);
  assert.equal(first_win.actions.filter(([name]) => name === "showInactive").length, 2);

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

  // 2. 局内 16:9 1080p 三选一安全带（y = 0.065H~0.168H）。
  const band_1080p = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 1920, h: 1080 }, 3);
  assert.deepEqual(band_1080p, { x: 430, y: 70, width: 1060, height: 111 });

  // 3. 局内 16:10 2878×1798 实机分辨率三选一（与录像实测误差 <= 6px）。
  const band_16_10 = computeInGameBandPhysicalRect({ x: 0, y: 0, w: 2878, h: 1798 }, 3);
  assert.ok(Math.abs(band_16_10.x - 556) <= 2, `16:10 x=${band_16_10.x}`);
  assert.ok(Math.abs(band_16_10.width - 1765) <= 2, `16:10 width=${band_16_10.width}`);
  assert.equal(band_16_10.y, 117);
  assert.equal(band_16_10.height, 185);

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
  assert.deepEqual(in_game_dip, { x: 287, y: 47, width: 707, height: 74 });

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
    progress: () => ({ visible: instances[0]?.visible, connections: connection_count }),
  });
  await waitFor(() => connection_count === 4 && instances[0].visible === true && instances[0].sent.at(-1).payload.seq === 99, {
    label: "等待指数退避重连成功并应用最新态覆盖",
    idleMs: 3000,
    hardMs: 10000,
    progress: () => ({ connections: connection_count, visible: instances[0]?.visible, seq: instances[0]?.sent.at(-1)?.payload?.seq }),
  });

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
  parser.feed("x".repeat(600 * 1024));
  assert.equal(overflow_count, 1);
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

  // 把其中一个窗口先 hide()，验证 dispose() 连隐藏窗口一并彻底销毁，不阻塞 window-all-closed。
  controller.handleMessage({ type: "hide", target: TARGET_IN_GAME, destroy: false });
  assert.equal(instances[1].visible, false);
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
});
