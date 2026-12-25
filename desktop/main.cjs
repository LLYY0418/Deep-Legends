"use strict";

// First executable statement in the shell. Everything before this mark is
// Windows loading the executable plus Electron/Chromium cold boot -- on a
// freshly installed, unsigned build that also includes the antivirus scan of
// the new binaries, and no splash window can possibly appear during it.
// Recording it here is the only way to tell that cost apart from our own.
const startupMarks = { jsEntry: Date.now() };

const { app, BrowserWindow, clipboard, dialog, ipcMain, nativeTheme, session, shell, powerMonitor } = require("electron");
const { spawn } = require("node:child_process");
const http = require("node:http");
const fs = require("node:fs");
const path = require("node:path");
const licenseEnabled = require("./license-build.cjs").enabled === true;

function installDesktopCrashDiagnostics() {
  const record = (kind, details) => {
    const { desktopCrashEvent } = require("./desktop-log.cjs");
    appendDesktopLog("进程异常 " + JSON.stringify(desktopCrashEvent(kind, details)));
  };
  app.on("render-process-gone", (_event, _contents, details) => record("render-process-gone", details));
  app.on("child-process-gone", (_event, details) => {
    record("child-process-gone", details);
    const { isNetworkService, recoverNetworkService } = require("./desktop-log.cjs");
    if (isNetworkService?.(details)) void recoverNetworkService(mainWindow, event => appendDesktopLog("网络服务 " + JSON.stringify(event)));
  });
  // Monitoring writes synchronously without swallowing the uncaught exception
  // or replacing Node/Electron's fatal-exception behavior.
  process.on("uncaughtExceptionMonitor", error => record("uncaughtException", { name: error?.name }));
}
installDesktopCrashDiagnostics();

// Deliberately NOT required at module scope: none of these are needed before
// the splash window exists, and every require() resolved out of the asar
// archive delays the first frame the user sees.
let attachDiagnosticsExport = null;
let resolveSystemProxy = null;
let createShareExportController = null;
let createMayhemOverlayController = null;
let windowBoundsForWorkArea = null;
let readWindowBounds = null;
let writeWindowBounds = null;
let autoScaleFor = null;
let normalizeScale = null;

function loadDeferredModules() {
  if (attachDiagnosticsExport) return;
  ({ attachDiagnosticsExport } = require("./diagnostics-export.cjs"));
  const proxyResolution = require("./proxy-resolution.cjs");
  resolveSystemProxy = proxyResolution.resolveSystemProxy;
  pushSystemProxy.policy = proxyResolution.createProxyRefreshPolicy?.(require("node:os").networkInterfaces);
  ({ createShareExportController } = require("./share-export.cjs"));
  ({ createMayhemOverlayController } = require("./mayhem-overlay.cjs"));
  ({ windowBoundsForWorkArea } = require("./window-bounds.cjs"));
  ({ readWindowBounds, writeWindowBounds } = require("./window-bounds-store.cjs"));
  ({ autoScaleFor, normalizeScale } = require("./ui-scale.cjs"));
}

const APP_ID = "cn.hexcore.lootassistant";
const READY_PREFIX = "LOOT_READY ";
const READY_TIMEOUT_MS = 25_000;
const SHUTDOWN_TIMEOUT_MS = 5_000; // Includes the backend's two-second disk flush.
const DESKTOP_RENDERER_PERMISSIONS = new Set(["fullscreen", "clipboard-sanitized-write"]);
// localStorage, cookies and the V8 code cache are keyed by origin, which
// includes the port. A random port per launch silently reset every saved
// page setting (default page, match count, saved history filters, search
// region...) on each restart, so ask for one stable loopback port and let the
// backend fall back to a random one only when it is busy.
const BACKEND_UI_PORT = 47391;
const BACKEND_ARGS = ["--desktop", "--no-browser", "--listen", `127.0.0.1:${BACKEND_UI_PORT}`, "--listen-fallback"];

let mainWindow = null;
let splashWindow = null;
let backend = null;
let backendReady = null;
let backendExit = null;
let backendStderrTail = Buffer.alloc(0);
let readyTimer = null;
let stdoutBuffer = "";
let quitting = false;
let shutdownStarted = false;
let userQuitPending = false;
let backendQuitAcknowledged = null;
const appearanceCachePath=path.join(app.getPath("userData"),"appearance-theme.json");
let rendererTheme = "dark";
try { const cached=JSON.parse(fs.readFileSync(appearanceCachePath,"utf8"));if(["light","dark"].includes(cached.theme))rendererTheme=cached.theme; } catch (_) {}
// Windows uses Chromium's native palette for newly exposed resize surfaces.
if (process.platform === "win32") nativeTheme.themeSource = rendererTheme;
let modalOpen = false;
let shareExportController = null;
let mayhemOverlay = null;
let backendStarted = false;
let backendStartTimer = null;
let processMetrics = null;
let uiScalePreference = "auto";
let currentUiScale = 1;
let licenseWindow = null;
let licenseWindowRead = null;
let licenseWindowSequence = 0;
let licenseRenderSequence = 0;
const licenseRenderWaiters = new Map();
let startupStageAgent = null;
const reportedStartupStages = new Set();

app.setAppUserModelId(APP_ID);

// Read before app.ready: this preference affects Chromium process creation.
const desktopPreferencePath = path.join(app.getPath("userData"), "application-preferences.json");
const desktopPreferenceDefaults = {contentProtection:false, closeBehavior:"exit", disableHardwareAcceleration:false};
function validateDesktopPreferences(value) {
  const result = {};
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("设置格式无效");
  for (const key of ["contentProtection", "disableHardwareAcceleration"]) {
    if (key in value) {
      if (typeof value[key] !== "boolean") throw new Error("设置格式无效");
      result[key] = value[key];
    }
  }
  if ("closeBehavior" in value) {
    if (!["exit", "tray"].includes(value.closeBehavior)) throw new Error("设置格式无效");
    result.closeBehavior = value.closeBehavior;
  }
  return result;
}
let desktopPreferences = {...desktopPreferenceDefaults};
try {
  if (fs.statSync(desktopPreferencePath).size <= 4096) Object.assign(desktopPreferences, validateDesktopPreferences(JSON.parse(fs.readFileSync(desktopPreferencePath,"utf8"))));
} catch (_) { /* Missing or invalid preferences use defaults. */ }
const hardwareAccelerationDisabledAtStartup = desktopPreferences.disableHardwareAcceleration;
if (hardwareAccelerationDisabledAtStartup) app.disableHardwareAcceleration();
let applicationTray = null;
function showMainWindow() {
  if (quitting || !mainWindow || mainWindow.isDestroyed() || licenseEnabled && !licenseWindow?.canShow()) return;
  if (mainWindow.isMinimized()) mainWindow.restore();
  mainWindow.show();
  mainWindow.focus();
}
function syncApplicationTray() {
  if (desktopPreferences.closeBehavior !== "tray") {
    applicationTray?.destroy(); applicationTray = null; return;
  }
  if (applicationTray) return;
  const {Tray, Menu} = require("electron");
  applicationTray = new Tray(iconPath());
  applicationTray.setToolTip(require("./app-title.cjs"));
  applicationTray.setContextMenu(Menu.buildFromTemplate([
    {label:"显示主窗口", click:showMainWindow},
    {label:"退出", click:()=>app.quit()},
  ]));
  applicationTray.on("click", showMainWindow);
}
function updateDesktopPreferences(patch) {
  const next = {...desktopPreferences, ...validateDesktopPreferences(patch)};
  fs.mkdirSync(path.dirname(desktopPreferencePath), {recursive:true});
  fs.writeFileSync(`${desktopPreferencePath}.tmp`, JSON.stringify(next), {mode:0o600});
  fs.renameSync(`${desktopPreferencePath}.tmp`, desktopPreferencePath);
  desktopPreferences = next;
  mainWindow?.setContentProtection(next.contentProtection);
  syncApplicationTray();
  return {...next, hardwareAccelerationDisabledAtStartup};
}
function backendDataDirectory() {
  if (process.env.LOL_LOOT_DATA_DIR?.trim()) return path.resolve(process.env.LOL_LOOT_DATA_DIR.trim());
  const home = app.getPath("home");
  const cache = process.platform === "win32" ? process.env.LOCALAPPDATA || path.join(home,"AppData","Local")
    : process.platform === "darwin" ? path.join(home,"Library","Caches")
    : process.env.XDG_CACHE_HOME || path.join(home,".cache");
  return path.join(cache,"LOLLootAssistant");
}


const hasInstanceLock = app.requestSingleInstanceLock();
if (!hasInstanceLock) {
  app.quit();
} else {
  app.on("second-instance", () => {
    if (quitting) return;
    if (!mainWindow || !startupMarks.mainShown) {
      if (startupMarks.splashWindowShown) { splashWindow?.show(); splashWindow?.focus(); }
      return;
    }
    if (licenseEnabled && !licenseWindow?.canShow()) return;
    if (mainWindow.isMinimized()) mainWindow.restore();
    mainWindow.show();
    mainWindow.focus();
  });
}

function projectRoot() {
  return path.resolve(__dirname, "..");
}

function packagedBackendPath() {
  return path.join(process.resourcesPath, "app.asar.unpacked", "backend", "loot-service.exe");
}

// R341 P1-3：在启动页创建后异步预热后端二进制 SHA-256 摘要，兼容仅导出 verifyBackend 的测试替身。
function prewarmPackagedBackend() {
  if (!app.isPackaged) return;
  try {
    const command = packagedBackendPath();
    if (!fs.existsSync(command)) return;
    const integrity = require("./backend-integrity.cjs");
    if (typeof integrity.prewarmBackendHash === "function") {
      void integrity.prewarmBackendHash(command);
    }
  } catch (_) {
    // 预热失败静默降级，启动后端时仍由 verifyBackend 同步重算。
  }
}

function backendSpec() {
  if (app.isPackaged) {
    // The expected digest is generated before packing and protected inside
    // app.asar; an adjacent mutable checksum is never a trust root.
    const command = packagedBackendPath();
    if (!fs.existsSync(command)) {
      const error = new Error("内置数据服务文件缺失或不完整，请重新下载完整客户端。");
      error.diagnostics = [`missing backend executable: ${command}`];
      throw error;
    }
    require("./backend-integrity.cjs").verifyBackend(command, require("./backend-digest.cjs"));
    return {
      command,
      args: BACKEND_ARGS,
      cwd: path.dirname(command),
    };
  }
  const configured = process.env.LOOT_BACKEND;
  if (configured) {
    return { command: configured, args: BACKEND_ARGS, cwd: projectRoot() };
  }
  return { command: "go", args: ["run", "./backend", ...BACKEND_ARGS], cwd: projectRoot() };
}

function iconPath() {
  return path.join(__dirname, "assets", process.platform === "win32" ? "hexcore-icon.ico" : "hexcore-icon-1024.png");
}

function createSplashWindow() {
  let logo = "";
  try {
    // Deliberately NOT hexcore-icon.ico: that file carries seven frames up to
    // 256px (160KB), which became a ~225KB data: URL that Chromium had to parse
    // and decode before the splash could paint anything. Measured cold-start
    // splash paint was 975ms. splash-mark.png is the single 128px frame lifted
    // out of the same icon (31KB), which is still sharp at the 94px render size
    // on HiDPI displays.
    logo = `data:image/png;base64,${fs.readFileSync(path.join(__dirname, "assets", "splash-mark.png")).toString("base64")}`;
  } catch (error) {
    appendDesktopLog(`启动标识读取失败：${error.message}`);
  }
  splashWindow = new BrowserWindow({
    width: 460,
    height: 292,
    show: false,
    frame: false,
    resizable: false,
    movable: true,
    center: true,
    alwaysOnTop: true,
    skipTaskbar: true,
    backgroundColor: "#07090b",
    icon: iconPath(),
    webPreferences: {
      nodeIntegration: false,
      contextIsolation: true,
      sandbox: true,
      webSecurity: true,
      devTools: false,
    },
  });
  splashWindow.once("ready-to-show", () => {
    if (quitting || !splashWindow || splashWindow.isDestroyed()) return;
    splashWindow.show();
    startupMarks.splashWindowShown = Date.now();
  });
  // Preserve the R77 renderer-load cue for backend startup. This historical
  // splashPaint mark is separate from actual window visibility above.
  splashWindow.webContents.once("did-finish-load", () => {
    if (!startupMarks.splashPainted) startupMarks.splashPainted = Date.now();
    startBackendOnce();
  });
  splashWindow.on("closed", () => { splashWindow = null; });
  const markup = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><style>
    :root{color-scheme:dark}*{box-sizing:border-box}body{margin:0;height:100vh;overflow:hidden;background:#07090b;color:#f1ede7;font-family:"Segoe UI","Microsoft YaHei UI",sans-serif;-webkit-user-select:none}main{position:relative;display:grid;height:100%;place-items:center;overflow:hidden;border:1px solid #332d26;background:radial-gradient(circle at 50% 36%,#20201c 0,#0d1012 48%,#07090b 76%)}main:before,main:after{position:absolute;width:260px;height:260px;border:1px solid #9c672f;clip-path:polygon(25% 7%,75% 7%,100% 50%,75% 93%,25% 93%,0 50%);content:"";opacity:.16}main:before{top:-168px;right:-92px;transform:rotate(16deg)}main:after{bottom:-190px;left:-112px;transform:rotate(-14deg)}section{position:relative;z-index:1;display:grid;justify-items:center;padding:28px;text-align:center}.mark{display:grid;width:94px;height:94px;place-items:center;margin-bottom:16px}.mark img{width:94px;height:94px;object-fit:contain;filter:drop-shadow(0 12px 24px #0009)}h1{margin:0;font-size:27px;line-height:1.2;letter-spacing:.02em}p{margin:7px 0 0;color:#aaa39a;font-size:12px}.progress{position:relative;width:176px;height:2px;margin-top:26px;overflow:hidden;background:#282522;border-radius:99px}.progress:after{position:absolute;inset:0;width:42%;background:linear-gradient(90deg,transparent,#d27a28,#f3b36d,transparent);content:"";animation:loading 1.2s ease-in-out infinite}@keyframes loading{from{transform:translateX(-110%)}to{transform:translateX(290%)}}@media(prefers-reduced-motion:reduce){.progress:after{animation-duration:.01ms;animation-iteration-count:1;width:100%}}
  </style></head><body><main><section><div class="mark">${logo ? `<img src="${logo}" alt="">` : ""}</div><h1>Deep Legends</h1><p id="splash-status">正在启动本地数据服务</p><div class="progress" aria-hidden="true"></div></section></main></body></html>`;
  splashWindow.loadURL(`data:text/html;charset=utf-8,${encodeURIComponent(markup)}`).catch((error) => appendDesktopLog(`启动页加载失败：${error.message}`));
}

function setSplashStatus(text) {
  if (!splashWindow || splashWindow.isDestroyed()) return;
  const script = `(() => { const node = document.getElementById("splash-status"); if (node) node.textContent = ${JSON.stringify(String(text))}; })();`;
  splashWindow.webContents.executeJavaScript(script, true).catch(() => {});
}

function closeSplashWindow() {
  if (!splashWindow || splashWindow.isDestroyed()) return;
  splashWindow.close();
}

// Each stage is submitted when it happens, even if the main window never shows.
// One socket preserves event order without waiting on diagnostics to build or
// reveal a window. This is separate from the existing success-only summary.
function reportStartupStage(stage) {
  if (!backendReady || reportedStartupStages.has(stage)) return;
  reportedStartupStages.add(stage);
  const body = Buffer.from(JSON.stringify({ stage, elapsedMs: Math.max(0, Date.now() - startupMarks.jsEntry) }), "utf8");
  try {
    if (!startupStageAgent) startupStageAgent = new http.Agent({ keepAlive: true, maxSockets: 1 });
    const request = http.request(`${backendReady.baseUrl}/api/diagnostics/startup-stage`, {
      method: "POST", agent: startupStageAgent,
      headers: { "X-Local-Token": backendReady.token, "Content-Type": "application/json", "Content-Length": body.length },
      timeout: 2000,
    }, (response) => {
      if (response.statusCode !== 204) appendDesktopLog(`启动阶段记录失败：${stage} HTTP ${response.statusCode}`);
      response.resume();
    });
    request.once("error", () => appendDesktopLog(`启动阶段发送失败：${stage}`));
    request.once("timeout", () => request.destroy());
    request.end(body);
  } catch (_) { appendDesktopLog(`启动阶段发送失败：${stage}`); }
}

// Keep the historical timing summary and payload unchanged; it is emitted only
// after the main window is shown and remains the A/B collector's data source.
function reportStartupPhases() {
  const marks = startupMarks;
  if (marks.reported || !backendReady) return;
  marks.reported = true;
  // Electron exposes the real OS process creation time; falling back to the
  // first JS statement would silently hide the Electron boot cost, which is
  // the exact thing we are trying to measure.
  const created = typeof process.getCreationTime === "function" ? process.getCreationTime() : null;
  const origin = Number.isFinite(created) ? created : marks.jsEntry;
  const span = (from, to) => (Number.isFinite(from) && Number.isFinite(to) ? Math.max(0, Math.round(to - from)) : 0);
  const payload = {
    processToJs: span(origin, marks.jsEntry),
    jsToReady: span(marks.jsEntry, marks.appReady),
    readyToSplash: span(marks.appReady, marks.splashCreated),
    splashPaint: span(marks.splashCreated, marks.splashPainted),
    splashWindowShown: span(origin, marks.splashWindowShown),
    spawnToReady: span(marks.backendSpawn, marks.backendReady),
    readyToWindow: span(marks.backendReady, marks.mainShown),
    total: span(origin, marks.mainShown),
  };
  appendDesktopLog(`启动耗时 ${JSON.stringify(payload)}`);
  const body = Buffer.from(JSON.stringify(payload), "utf8");
  const request = http.request(`${backendReady.baseUrl}/api/diagnostics/startup`, {
    method: "POST",
    headers: { "X-Local-Token": backendReady.token, "Content-Type": "application/json", "Content-Length": body.length },
    timeout: 2000,
  }, (response) => response.resume());
  request.once("error", () => {});
  request.once("timeout", () => request.destroy());
  request.end(body);
}

function titleBarOverlay(theme, dimmed = modalOpen, scale = currentUiScale) {
  const dark = theme ? theme === "dark" : nativeTheme.shouldUseDarkColors;
  // The topbar and native controls both stay at 56 DIP at every content zoom.
  const height = 56;
  if (dimmed) return { color: dark ? "#05070B" : "#8a8a8a", symbolColor: "#ffffff", height };
  return { color: dark ? "#0B0E14" : "#ffffff", symbolColor: dark ? "#E8EAF0" : "#24211f", height };
}

function syncTitleBar(scale = currentUiScale) {
  if (process.platform === "win32" && mainWindow && !mainWindow.isDestroyed()) mainWindow.setTitleBarOverlay(titleBarOverlay(rendererTheme, modalOpen, scale));
}

function uiScaleState(window = mainWindow) {
  if (licenseEnabled && !licenseWindow?.isActive()) return { mode: "fixed", value: 1, auto: 1 };
  const auto = autoScaleFor(window.getContentBounds());
  return { mode: uiScalePreference === "auto" ? "auto" : "fixed", value: uiScalePreference === "auto" ? auto : uiScalePreference, auto };
}

const windowScaleFits = new WeakMap();
function applyUiScale(window, scale, force = false) {
  // The renderer performs the actual zoom (CSS `zoom` on .app-frame) so that the
  // browser preview scales as well; the shell must NOT call setZoomFactor here or
  // the two would multiply. Only the native chrome follows the step: the Windows
  // caption overlay is DIP while --topbar-height is CSS px, and the minimum size
  // has to grow or a 780px window would drop into the phone breakpoints.
  if (!window || window !== mainWindow || window.isDestroyed()) return;
  if (licenseEnabled && !licenseWindow?.isActive()) {
    currentUiScale = 1;
    syncTitleBar(1);
    window.setMinimumSize(0, 0);
    return;
  }
  const { screen } = require("electron");
  const workArea = screen.getDisplayMatching(window.getBounds()).workArea;
  let fit = windowScaleFits.get(window);
  if (!fit) {
    fit = { area: "", restore: null };
    windowScaleFits.set(window, fit);
    // Electron emits these only for manual actions, never setBounds/setSize.
    const manual = () => { fit.restore = null; };
    window.on("will-resize", manual);
    window.on("will-move", manual);
    window.on("maximize", manual);
  }
  const area = JSON.stringify(workArea);
  if (!force && currentUiScale === scale && fit.area === area) return;
  const fromScale = currentUiScale, before = window.getBounds();
  const minimum = [Math.min(Math.round(780 * scale), workArea.width), Math.min(Math.round(600 * scale), workArea.height)];
  const normal = !window.isMaximized() && !window.isFullScreen();
  const restored = normal && scale < fromScale && !!fit.restore;
  const target = restored ? fit.restore.bounds : before;
  const width = Math.min(workArea.width, Math.max(minimum[0], target.width));
  const height = Math.min(workArea.height, Math.max(minimum[1], target.height));
  const after = { x: Math.max(workArea.x, Math.min(target.x, workArea.x + workArea.width - width)), y: Math.max(workArea.y, Math.min(target.y, workArea.y + workArea.height - height)), width, height };
  const changed = Object.keys(after).some(key => after[key] !== before[key]);
  if (restored) fit.restore = null;
  else if (normal && scale > fromScale && changed && !fit.restore) fit.restore = { bounds: before, scale: fromScale };
  fit.area = area;
  currentUiScale = scale;
  syncTitleBar(scale);
  window.setMinimumSize(...minimum);
  if (changed && normal) window.setBounds(after);
  appendDesktopLog("window_scale_fit " + JSON.stringify({ event: "window_scale_fit", from_scale: fromScale, to_scale: scale, before_bounds: before, after_bounds: window.getBounds(), work_area: workArea, minimum, restored, clamped: Object.keys(after).some(key => after[key] !== target[key]) }));
}

function appendDesktopLog(message) {
  try { require("./desktop-log.cjs").appendDesktopLogFile(path.join(app.getPath("userData"), "logs"), message); } catch (_) {}
}

// Spawning the backend is NOT free on the main thread: libuv runs CreateProcessW
// inline inside uv_spawn, and on a freshly installed unsigned build Windows
// scans the new image while the process is being created. An earlier attempt to
// start it before app.whenReady() -- on the theory that the backend is the long
// pole -- backfired badly on real hardware: js_to_ready went 170ms -> 1557ms and
// the splash slid from 2630ms to 4038ms after process start, which is exactly
// the "nothing on screen" wait being complained about. Pixels first, then the
// expensive work. The timer is a floor, not a schedule: if the splash renderer
// never reports back we must still boot.
function startBackendOnce() {
  if (quitting) return;
  if (backendStarted) return;
  backendStarted = true;
  clearTimeout(backendStartTimer);
  backendStartTimer = null;
  startBackend();
  // Warm the deferred modules in the same window. The backend needs ~1.9s to
  // answer on a cold start and nothing else competes for the main thread until
  // it does, so paying the require cost here keeps it off the path between
  // "backend ready" and "main window visible".
  loadDeferredModules();
}

function startBackend() {
  let spec;
  try {
    spec = backendSpec();
  } catch (error) {
    if (Array.isArray(error.diagnostics)) appendDesktopLog(error.diagnostics.join(" | "));
    failStartup(`本地数据服务准备失败：${error.message}`);
    return;
  }
  const childEnvironment = { ...process.env };
  delete childEnvironment.ELECTRON_RUN_AS_NODE;
  startupMarks.backendSpawn = Date.now();
  backendStderrTail = Buffer.alloc(0);
  backend = spawn(spec.command, spec.args, {
    cwd: spec.cwd,
    windowsHide: true,
    stdio: ["ignore", "pipe", "pipe"],
    env: { ...childEnvironment, LOOT_DESKTOP_PID: String(process.pid) },
  });
  readyTimer = setTimeout(() => failStartup("本地数据服务启动超时，请重新打开客户端。"), READY_TIMEOUT_MS);
  backend.stdout.setEncoding("utf8");
  backend.stdout.on("data", onBackendStdout);
  backend.stderr.setEncoding("utf8");
  backend.stderr.on("data", chunk => {
    const { stderrTail } = require("./backend-evidence.cjs");
    backendStderrTail = stderrTail(backendStderrTail, chunk);
    appendDesktopLog(chunk);
  });
  backend.on("error", (error) => failStartup(`本地数据服务无法启动：${error.message}`));
  // close follows stdout EOF; exit may precede the final LOOT_QUIT message.
  backend.on("close", onBackendClosed);
}

// Only the child-process lifecycle confirms death, never HTTP polling failures.
// Keep close (rather than exit) so a final LOOT_QUIT line can mark intentional exit.
function recordRelaunchCompletion() {
  const { consumeRelaunchMarker } = require("./backend-evidence.cjs");
  const relaunchEvidence = consumeRelaunchMarker(app.getPath("userData"));
  if (relaunchEvidence) appendDesktopLog("后端证据 " + JSON.stringify(relaunchEvidence));
}

function onBackendClosed(code, signal) {
  disposeMayhemOverlay();
  const { backendExitEvidence } = require("./backend-evidence.cjs");
  appendDesktopLog("后端证据 " + JSON.stringify(backendExitEvidence(code, signal, Math.max(0, Date.now() - startupMarks.backendSpawn), backendStderrTail)));
  backendStderrTail = Buffer.alloc(0);
  clearTimeout(readyTimer);
  backend = null;
  if (quitting || shutdownStarted) return;
  backendExit = { state: "exited", code, signal: signal || null };
  const message = `本地数据服务已退出（${signal || (code ?? "未知原因")}）。`;
  if (!backendReady || !mainWindow || mainWindow.isDestroyed()) {
    failStartup(message);
    return;
  }
  appendDesktopLog(message);
  // Retain the snapshot: the renderer may still be loading or reloading.
  if (isTrustedRenderer(mainWindow.webContents)) mainWindow.webContents.send("desktop-backend-state", backendExit);
}

function setupBackendIPC() {
  const trusted = event => event.sender === mainWindow?.webContents && event.senderFrame === mainWindow?.webContents.mainFrame && isTrustedRenderer(event.sender);
  for (const channel of ["desktop-preferences-get", "desktop-preferences-update", "desktop-open-directory", "desktop-open-github"]) ipcMain.removeHandler(channel);
  ipcMain.handle("desktop-preferences-get", event => trusted(event) ? {...desktopPreferences, hardwareAccelerationDisabledAtStartup} : null);
  ipcMain.handle("desktop-preferences-update", (event, patch) => {
    if (!trusted(event)) throw new Error("untrusted renderer");
    return updateDesktopPreferences(patch);
  });
  ipcMain.handle("desktop-open-directory", async (event, kind) => {
    if (!trusted(event) || !["data", "logs"].includes(kind)) return false;
    const directory = kind === "data" ? backendDataDirectory() : path.join(backendDataDirectory(), "logs");
    fs.mkdirSync(directory, {recursive:true});
    return (await shell.openPath(directory)) === "";
  });
  ipcMain.handle("desktop-open-github", event => {
    if (!trusted(event)) return false;
    return shell.openExternal("https://github.com/LLYY0418/Deep-Legends");
  });
  ipcMain.removeAllListeners("desktop-license-observed");
  ipcMain.on("desktop-license-observed", event => {
    if (trusted(event)) void refreshLicenseWindow().then(() => { if (licenseWindow?.isActive()) return pushSystemProxy(); }).catch(() => {});
  });
  ipcMain.removeAllListeners("desktop-license-rendered");
  ipcMain.on("desktop-license-rendered", async (event, id) => {
    if (!trusted(event) || !Number.isSafeInteger(id)) return;
    const waiter = licenseRenderWaiters.get(id);
    if (!waiter || waiter.window !== mainWindow) return;
    // The renderer supplies timing only. Recheck authenticated Go state before
    // restoring opacity, including changes while the two frames were pending.
    const value = await readWindowLicense();
    if (!licenseRenderWaiters.has(id)) return;
    if (value.state !== waiter.state) {
      waiter.finish({ stale: true, mismatch: true });
      void refreshLicenseWindow();
    } else if (value.generation !== waiter.snapshot.generation) {
      waiter.snapshot = value; waiter.mismatch = true; waiter.send();
    } else waiter.finish({ mismatch: waiter.mismatch });
  });
  ipcMain.removeAllListeners("desktop-license-active");
  ipcMain.on("desktop-license-active", event => {
    if (!trusted(event)) return;
    void refreshLicenseWindow().then(() => { if (licenseWindow?.isActive()) return pushSystemProxy(); }).catch(() => {});
  });
  ipcMain.removeAllListeners("desktop-license-changed");
  ipcMain.on("desktop-license-changed", event => {
    if (trusted(event)) void refreshLicenseWindow();
  });
  ipcMain.removeAllListeners("desktop-update-ready");
  ipcMain.on("desktop-update-ready", event => {
    if (!trusted(event) || !mainWindow || mainWindow.isDestroyed()) return;
    if (mainWindow.isMinimized() || !mainWindow.isFocused()) mainWindow.flashFrame(true);
  });
  ipcMain.removeAllListeners("desktop-proxy-refresh");
  ipcMain.on("desktop-proxy-refresh", event => { if (trusted(event)) void pushSystemProxy(true); });
  ipcMain.removeHandler("desktop-backend-state");
  ipcMain.handle("desktop-backend-state", event => {
    if (!trusted(event)) return null;
    return backendExit || { state: backend && backendReady ? "running" : "unknown" };
  });
  ipcMain.removeHandler("desktop-backend-restart");
  ipcMain.handle("desktop-backend-restart", event => {
    if (!trusted(event) || !backendExit || quitting || shutdownStarted) return false;
    // A dead backend cannot serve /api/quit or be revived by location.reload().
    const { writeRelaunchMarker } = require("./backend-evidence.cjs");
    appendDesktopLog("后端证据 " + JSON.stringify({ event: "desktop_relaunch_requested" }));
    writeRelaunchMarker(app.getPath("userData"));
    app.relaunch();
    quitting = true;
    app.quit();
    return true;
  });
}

let updateApplyOrigin = 0;
function onBackendStdout(chunk) {
  stdoutBuffer += chunk;
  const lines = stdoutBuffer.split(/\r?\n/);
  stdoutBuffer = lines.pop() || "";
  for (const line of lines) {
    if (backendReady && /^LOOT_UPDATE_TIMING \d+$/.test(line)) { updateApplyOrigin = Number(line.slice(19)); continue; }
    if (backendReady && line === "LOOT_UPDATE_STARTED") {
      // Hide immediately; backend performs its normal flush before LOOT_QUIT.
      quitting = true;
      disposeMayhemOverlay();
      processMetrics?.dispose(); processMetrics = null;
      for (const window of BrowserWindow.getAllWindows()) {
        if (!window.isDestroyed()) window.hide();
      }
      require("./update-apply-timing.cjs").markWindowsHidden(backendDataDirectory(), updateApplyOrigin);
      continue;
    }
    if (backendReady && (line === "LOOT_QUIT update" || line === "LOOT_QUIT user")) {
      quitting = true;
      shutdownStarted = true;
      clearTimeout(readyTimer);
      if (backendQuitAcknowledged) backendQuitAcknowledged();
      else if (!userQuitPending) app.quit();
      continue;
    }
    if (!line.startsWith(READY_PREFIX)) continue;
    try {
      const payload = JSON.parse(line.slice(READY_PREFIX.length));
      acceptReadyPayload(payload);
    } catch (_) {
      failStartup("本地数据服务返回了无效的启动信息。未写入任何客户端凭据。");
    }
  }
}

function acceptReadyPayload(payload) {
  if (backendReady) return;
  const base = new URL(payload.baseUrl);
  const bootstrap = new URL(payload.bootstrapUrl);
  if (base.protocol !== "http:" || bootstrap.origin !== base.origin || !isLoopback(base.hostname) || typeof payload.token !== "string" || payload.token.length < 32) {
    failStartup("本地数据服务的监听地址未通过安全校验。");
    return;
  }
  clearTimeout(readyTimer);
  backendReady = { baseUrl: base.origin, bootstrapUrl: bootstrap.toString(), token: payload.token };
  startupMarks.backendReady = Date.now();
  reportStartupStage("backend_ready");
  setSplashStatus("正在加载界面");
  createMainWindow();
  startMayhemOverlay();
  void pushSystemProxy(true);
}

// 按需启动与销毁海斗叠加窗控制器，确保退出或主窗关闭时不残留隐藏窗口阻塞退出。
function disposeMayhemOverlay() {
  mayhemOverlay?.dispose();
  mayhemOverlay = null;
}

// R329 T59：异步上报局内叠加窗从主后端 SSE 到 Electron 呈现的脱敏耗时，失败静默不干扰对局。
function reportMayhemOverlayPresentTiming(timing) {
  if (quitting || shutdownStarted || !backendReady || !timing || typeof timing !== "object") return;
  const body = Buffer.from(JSON.stringify(timing), "utf8");
  const request = http.request(`${backendReady.baseUrl}/api/diagnostics/client`, {
    method: "POST",
    headers: {
      "X-Local-Token": backendReady.token,
      "Content-Type": "application/json",
      "Content-Length": body.length,
    },
    timeout: 2000,
  }, (response) => response.resume());
  request.once("error", () => {});
  request.once("timeout", () => request.destroy());
  request.end(body);
}

function startMayhemOverlay() {
  if (quitting || shutdownStarted || !backendReady) return;
  loadDeferredModules();
  if (typeof createMayhemOverlayController !== "function") return;
  disposeMayhemOverlay();
  const { screen } = require("electron");
  mayhemOverlay = createMayhemOverlayController({
    BrowserWindow,
    screen,
    http,
    isPackaged: app.isPackaged,
    hardwareAccelerationDisabled: hardwareAccelerationDisabledAtStartup,
    getBackendReady: () => backendReady,
    log: appendDesktopLog,
    reportPresentTiming: reportMayhemOverlayPresentTiming,
  });
  mayhemOverlay.start();
}

function requireActiveDesktopLicense() {
  if (!licenseEnabled) return Promise.resolve(async () => {});
  return require("./license-gate.cjs").requireActiveLicense(http, () => backend && backendReady, true);
}

function readWindowLicense() {
  if (!licenseEnabled) return Promise.resolve({ state: "DISABLED" });
  return require("./license-gate.cjs").readLicenseSnapshot(http, () => backend && backendReady, true)
    .catch(() => ({ state: "NETWORK_LOCKED", generation: 0, message: "无法连接激活服务，请联网后重试" }));
}

function waitForLicenseRender(state, snapshot) {
  if (!mainWindow || mainWindow.isDestroyed()) return Promise.resolve({ stale: true });
  return new Promise(resolve => {
    const id = ++licenseRenderSequence, window = mainWindow;
    const waiter = { window, state, snapshot, mismatch: false,
      send() {
        if (window === mainWindow && !window.isDestroyed() && isTrustedRenderer(window.webContents))
          window.webContents.send("desktop-license-apply", { state, generation: waiter.snapshot.generation, message: waiter.snapshot.message, license_expires_at: waiter.snapshot.license_expires_at, renderId: id });
      },
      finish(result) { clearTimeout(timer); licenseRenderWaiters.delete(id); resolve(result); },
    };
    const timer = setTimeout(() => waiter.finish({ timedOut: true }), 1500);
    licenseRenderWaiters.set(id, waiter); waiter.send();
  });
}

function refreshLicenseWindow() {
  if (!licenseEnabled) return Promise.resolve();
  const window = mainWindow, controller = licenseWindow, sequence = ++licenseWindowSequence, started = Date.now();
  // IPC is only a notification. Native sizing trusts the authenticated Go state.
  licenseWindowRead = readWindowLicense()
    .then(async value => {
      if (sequence !== licenseWindowSequence || window !== mainWindow || window?.isDestroyed()) return;
      await controller.setState(value.state, { ...value, statusReadMs: Date.now() - started });
      appendDesktopLog("授权窗口状态 " + JSON.stringify({ state: value.state, elapsedMs: Date.now() - started, beforeFirstShow: !startupMarks.mainShown }));
    });
  return licenseWindowRead;
}

require("./resize-border.cjs").setResizeBorderReporter(event=>appendDesktopLog("原生边缘 " + JSON.stringify(event)));

function reportLicenseWindowState(value) {
  appendDesktopLog("license_window_state " + JSON.stringify(value));
  if (!backendReady) return;
  const body = Buffer.from(JSON.stringify({ event: "license_window_state", reason: "transition", licenseWindow: value }));
  const request = http.request(`${backendReady.baseUrl}/api/diagnostics/client`, {
    method: "POST", headers: { "X-Local-Token": backendReady.token, "Content-Type": "application/json", "Content-Length": body.length }, timeout: 2000,
  }, response => { if (response.statusCode !== 204) appendDesktopLog("授权窗口诊断发送失败：HTTP " + response.statusCode); response.resume(); });
  request.once("error", () => appendDesktopLog("授权窗口诊断发送失败"));
  request.once("timeout", () => request.destroy()); request.end(body);
}

// 系统代理解析不再阻塞后端启动：后端就绪后异步解析并下发，
// 英雄数据的联网请求在拿到结果前按“系统/环境代理”规则直连。
let lastSystemProxy;
let proxyPushPending=false;
async function readSystemProxyTargets(ready) {
  return new Promise((resolve, reject) => {
    const request = http.request(`${ready.baseUrl}/api/system-proxy`, {method:"GET",headers:{"X-Local-Token":ready.token},timeout:3000}, response => {
      let body="";
      response.setEncoding("utf8");
      response.on("data", chunk => {body+=chunk;if(body.length>32768)request.destroy(new Error("proxy targets too large"));});
      response.on("error", reject);
      response.on("end", () => {try {const data=JSON.parse(body);if(response.statusCode!==200 || !data.targets || typeof data.targets!=="object")throw Error("proxy targets unavailable");resolve(data.targets);} catch(error){reject(error);}});
    });
    request.once("error",reject);request.once("timeout",()=>request.destroy(new Error("proxy targets timeout")));request.end();
  });
}
async function pushSystemProxy(force = false) {
  if (!backendReady) return;
  if (proxyPushPending) {
    if (force) pushSystemProxy.queued = true;
    return;
  }
  loadDeferredModules();
  if (pushSystemProxy.policy && !pushSystemProxy.policy.due(force)) return;
  proxyPushPending = true;
  const ready = backendReady;
  const finish = (retry = false) => {
    if (retry) pushSystemProxy.policy?.retry();
    proxyPushPending = false;
    if (pushSystemProxy.queued) {
      pushSystemProxy.queued = false;
      void pushSystemProxy(true);
    }
  };
  try {
    const targets = await readSystemProxyTargets(ready);
    const chromium = session.defaultSession;
    if (chromium.forceReloadProxyConfig) {
      let reloadTimer;
      try {
        await Promise.race([chromium.forceReloadProxyConfig(), new Promise(resolve => { reloadTimer = setTimeout(resolve, 2500); })]);
      } catch {} finally { clearTimeout(reloadTimer); }
    }
    const previous = lastSystemProxy ? JSON.parse(lastSystemProxy).routes : {};
    const entries = await Promise.all(Object.entries(targets).sort(([a], [b]) => a.localeCompare(b)).map(
      async ([host, target]) => [host, await resolveSystemProxy(chromium, target, 2500, previous[host] || "")]
    ));
    const routes = Object.fromEntries(entries);
    const proxy = routes["lol-api-champion.op.gg"] || "";
    const signature = JSON.stringify({ backend: ready.baseUrl, token: ready.token, routes });
    if (backendReady !== ready || signature === lastSystemProxy) { finish(); return; }
    const body = JSON.stringify({ proxy, routes });
    const request = http.request(`${ready.baseUrl}/api/system-proxy`, {
      method: "POST",
      headers: {
        "X-Local-Token": ready.token,
        "Content-Type": "application/json",
        "Content-Length": Buffer.byteLength(body),
      },
      timeout: 3000,
    }, response => {
      const delivered = response.statusCode === 200 && backendReady === ready;
      if (delivered) lastSystemProxy = signature;
      response.resume();
      finish(!delivered);
    });
    request.once("error", error => { appendDesktopLog(`系统代理下发失败：${error.message}`); finish(true); });
    request.once("timeout", () => request.destroy());
    request.end(body);
  } catch { finish(true); }
}

function isLoopback(hostname) {
  return hostname === "127.0.0.1" || hostname === "::1" || hostname === "[::1]" || hostname === "localhost";
}

// Size the window to the current display so it opens at a comfortable
// proportion on any resolution (small laptops through 4K monitors).
function initialWindowBounds() {
  const { screen } = require("electron");
  const display = screen.getPrimaryDisplay();
  return windowBoundsForWorkArea(display.workAreaSize);
}

function createMainWindow() {
  loadDeferredModules();
  const { screen } = require("electron");
  const boundsPath = path.join(app.getPath("userData"), "window-bounds.json");
  const scalePath = path.join(app.getPath("userData"), "ui-scale.json");
  uiScalePreference = "auto";
  currentUiScale = 1;
  const persistUiScalePreference = () => {
    const fixed = uiScalePreference !== "auto";
    const stored = { mode: fixed ? "fixed" : "auto", ...(fixed ? { value: uiScalePreference } : {}), defaultAuto: 1 };
    try {
      fs.mkdirSync(path.dirname(scalePath), { recursive: true });
      fs.writeFileSync(`${scalePath}.tmp`, JSON.stringify(stored), { mode: 0o600 });
      fs.renameSync(`${scalePath}.tmp`, scalePath);
    } catch (error) { appendDesktopLog(`界面缩放偏好保存失败：${error.message}`); }
  };
  let scaleMigrated = false;
  try {
    if (fs.statSync(scalePath).size <= 1024) {
      const stored = JSON.parse(fs.readFileSync(scalePath, "utf8"));
      if (stored.defaultAuto === 1) {
        scaleMigrated = true;
        uiScalePreference = stored.mode === "fixed" ? normalizeScale(stored.value) : "auto";
        if(stored.mode === "fixed" && [2.25,2.5].includes(Number(stored.value)))persistUiScalePreference();
      }
    }
  } catch (_) { /* Missing or invalid preferences use auto. */ }
  // R238: reset pre-migration preferences once; subsequent user choices survive.
  if (!scaleMigrated) persistUiScalePreference();
  const storedBounds = readWindowBounds(boundsPath, screen.getAllDisplays());
  const bounds = storedBounds || initialWindowBounds();
  mainWindow = new BrowserWindow({
    title: require("./app-title.cjs"),
    width: bounds.width,
    height: bounds.height,
    minWidth: 780,
    minHeight: 600,
    ...(storedBounds ? { x: bounds.x, y: bounds.y } : { center: true }),
    show: false,
    autoHideMenuBar: true,
    backgroundColor: titleBarOverlay(rendererTheme).color,
    icon: iconPath(),
    titleBarStyle: "hidden",
    titleBarOverlay: process.platform === "win32" ? titleBarOverlay(rendererTheme) : undefined,
    webPreferences: {
      nodeIntegration: false,
      contextIsolation: true,
      sandbox: true,
      preload: path.join(__dirname, "preload.cjs"),
      webSecurity: true,
      devTools: !app.isPackaged,
      spellcheck: false,
      // The authorization handshake uses two animation frames while opacity is
      // zero, including an unfocused/minimized startup. Keep those frames live.
      ...(licenseEnabled ? { backgroundThrottling: false, additionalArguments: ["--deep-legends-license"] } : {}),
    },
  });
  require("./resize-border.cjs").installResizeBorder(mainWindow);
  mainWindow.webContents.on("will-prevent-unload", event => event.preventDefault());
  mainWindow.setContentProtection(desktopPreferences.contentProtection);
  syncApplicationTray();
  reportStartupStage("main_window_created");
  mainWindow.on("page-title-updated", event => event.preventDefault());
  if (licenseEnabled) licenseWindow = require("./license-window.cjs").createLicenseWindowController({
    window: mainWindow, normalBounds: bounds, getInitialBounds: initialWindowBounds,
    getWorkArea: () => screen.getDisplayMatching(mainWindow.getBounds()).workArea,
    getDisplayScale: () => screen.getDisplayMatching(mainWindow.getBounds()).scaleFactor || 1,
    waitForRender: waitForLicenseRender,
    recordState: reportLicenseWindowState,
    onScale: () => { applyUiScale(mainWindow, uiScaleState().value, true); publishUiScale(true); },
    writeBounds: value => writeWindowBounds(boundsPath, value),
  });
  if (!licenseEnabled && storedBounds?.maximized) mainWindow.maximize();
  let boundsWriteTimer = null;
  const persistBounds = () => {
    if (!mainWindow || mainWindow.isDestroyed()) return;
    if (licenseEnabled) { licenseWindow.persistBounds(); return; }
    const normal = mainWindow.isMaximized() ? mainWindow.getNormalBounds() : mainWindow.getBounds();
    writeWindowBounds(boundsPath, { ...normal, maximized: mainWindow.isMaximized() });
  };
  const scheduleBoundsWrite = () => {
    clearTimeout(boundsWriteTimer);
    boundsWriteTimer = setTimeout(() => {
      if (!mainWindow || mainWindow.isDestroyed()) return;
      applyUiScale(mainWindow, uiScaleState().value);
      publishUiScale();
      persistBounds();
    }, 150);
  };
  require("./window-resize-trace.cjs").attachWindowResizeTrace(mainWindow,{scale:()=>currentUiScale,theme:()=>rendererTheme});
  mainWindow.on("resize", scheduleBoundsWrite);
  mainWindow.on("move", scheduleBoundsWrite);
  mainWindow.on("show",()=>mainWindow?.webContents.send("desktop-window-visible"));
  mainWindow.on("focus", () => {mainWindow?.flashFrame(false);void pushSystemProxy();});
  mainWindow.on("close", event => {
    clearTimeout(boundsWriteTimer);
    persistBounds();
    if (!quitting && desktopPreferences.closeBehavior === "tray") { event.preventDefault(); mainWindow.hide(); }
  });
  mainWindow.once("ready-to-show", async () => {
    reportStartupStage("main_window_ready_to_show");
    // Hidden normal-sized construction overlaps rendering and the local status
    // read. First show also waits for the authoritative renderer handshake.
    if (licenseEnabled) {
      let pending;
      do { pending = licenseWindowRead; await pending; } while (pending !== licenseWindowRead);
    }
    if (quitting || !mainWindow || mainWindow.isDestroyed()) return;
    if (licenseEnabled) { if (!licenseWindow?.showInitial()) return; }
    else mainWindow?.show();
    closeSplashWindow();
    startupMarks.mainShown = Date.now();
    reportStartupPhases();
  });
  let lastScaleState = "";
  const publishUiScale = (force = false) => {
    const state = uiScaleState();
    const serialized = JSON.stringify(state);
    if (!force && serialized === lastScaleState) return;
    lastScaleState = serialized;
    mainWindow.webContents.send("desktop-scale-changed", state);
  };
  void refreshLicenseWindow();
  mainWindow.webContents.on("did-finish-load", () => {
    require("./resize-border.cjs").installResizeBorder(mainWindow);
    for (const waiter of licenseRenderWaiters.values()) waiter.send();
    reportStartupStage("main_window_did_finish_load");
    applyUiScale(mainWindow, uiScaleState().value, true);
    publishUiScale(true);
  });
  const onDisplayMetricsChanged = () => {
    applyUiScale(mainWindow, uiScaleState().value);
    publishUiScale();
  };
  screen.on("display-metrics-changed", onDisplayMetricsChanged);
  const onThemeUpdated = () => syncTitleBar();
  nativeTheme.on("updated", onThemeUpdated);
  setupBackendIPC();
  ipcMain.removeHandler("desktop-scale-get");
  ipcMain.handle("desktop-scale-get", (event) => {
    if (!isTrustedRenderer(event.sender) || event.sender !== mainWindow?.webContents) return null;
    return uiScaleState();
  });
  ipcMain.removeHandler("desktop-copy-text");
  ipcMain.handle("desktop-copy-text", (event, text) => {
    if (!isTrustedRenderer(event.sender) || event.sender !== mainWindow?.webContents || event.senderFrame !== mainWindow?.webContents.mainFrame) return false;
    if (typeof text !== "string" || !text || text.length > 256) return false;
    clipboard.writeText(text);
    return true;
  });
  ipcMain.removeAllListeners("desktop-scale-set");
  ipcMain.on("desktop-scale-set", (event, mode, value) => {
    if (!isTrustedRenderer(event.sender)) return;
    if (event.sender !== mainWindow?.webContents || !["auto", "fixed"].includes(mode)) return;
    const next = mode === "auto" ? "auto" : normalizeScale(value);
    if (mode === "fixed" && next === "auto") return;
    if (next !== uiScalePreference) {
      uiScalePreference = next;
      persistUiScalePreference();
    }
    applyUiScale(mainWindow, uiScaleState().value);
    publishUiScale();
  });
  ipcMain.removeAllListeners("desktop-scale-applied");
  ipcMain.on("desktop-scale-applied", (event, scale) => {
    if (!isTrustedRenderer(event.sender) || event.sender !== mainWindow?.webContents) return;
    const step = normalizeScale(scale);
    if (step === "auto") return;
    applyUiScale(mainWindow, step, true);
  });
  shareExportController?.clear();
  const diagnosticsDirectory = require("./diagnostics-directory.cjs").createDiagnosticsDirectoryController({app,dialog,fileSystem:fs,isTrustedRenderer,getMainWindow:()=>mainWindow,onChanged:payload=>{if(!mainWindow?.webContents.isDestroyed())mainWindow.webContents.send("desktop-export-directory-changed",payload);}});
  ipcMain.removeHandler("desktop-share-set-directory");
  ipcMain.handle("desktop-share-set-directory",(event,directory)=>diagnosticsDirectory.setSaveDirectory(event,directory));
  const windowShareExportController = createShareExportController({
    directoryController: diagnosticsDirectory,
    BrowserWindow,
    app,
    dialog,
    fileSystem: fs,
    isTrustedRenderer,
    requireLicense: requireActiveDesktopLicense,
    getBaseURL: () => backendReady?.baseUrl || "",
    log: appendDesktopLog,
  });
  shareExportController = windowShareExportController;
  for (const [channel, method] of [["desktop-diagnostics-get-directory", "getSaveDirectory"], ["desktop-diagnostics-choose-directory", "chooseSaveDirectory"]]) {
    ipcMain.removeHandler(channel);
    ipcMain.handle(channel, event => {
      if (event.sender !== mainWindow?.webContents || !isTrustedRenderer(event.sender)) throw Error("untrusted renderer");
      return diagnosticsDirectory[method](event);
    });
  }
  const diagnosticsFiles = new Map();
  const removeDiagnosticsExport = attachDiagnosticsExport({
    session: mainWindow.webContents.session,
    sender: mainWindow.webContents,
    getBaseURL: () => backendReady?.baseUrl || "",
    getDefaultDirectory: () => app.getPath("downloads"),
    getDirectory: diagnosticsDirectory.getDirectory,
    prepareFile: diagnosticsDirectory.prepareFile,
    finalizeFile: diagnosticsDirectory.finalizeFile,
    discardFile: diagnosticsDirectory.discardFile,
    onError: error => mainWindow?.webContents.send("desktop-diagnostics-error", error.message),
    fileSystem: fs,
    getDesktopLog: () => require("./desktop-log.cjs").desktopLogForExport(path.join(app.getPath("userData"), "logs")),
    onCompleted(file, exportID) {
      if (!diagnosticsDirectory.getDirectory()) diagnosticsDirectory.rememberFile(file);
      diagnosticsFiles.set(exportID, file);
      while (diagnosticsFiles.size > 8) diagnosticsFiles.delete(diagnosticsFiles.keys().next().value);
      if (!mainWindow?.webContents.isDestroyed()) mainWindow.webContents.send("desktop-diagnostics-completed", exportID);
    },
  });
  ipcMain.removeHandler("desktop-diagnostics-open-folder");
  ipcMain.handle("desktop-diagnostics-open-folder", (event, exportID) => {
    if (event.sender !== mainWindow?.webContents || !isTrustedRenderer(event.sender) || typeof exportID !== "string" || !diagnosticsFiles.has(exportID)) return false;
    shell.showItemInFolder(diagnosticsFiles.get(exportID));
    diagnosticsFiles.delete(exportID);
    return true;
  });
  mainWindow.webContents.once("destroyed", removeDiagnosticsExport);
  ipcMain.removeHandler("desktop-share-prepare-save");
  ipcMain.handle("desktop-share-prepare-save", (event, suggestedName) => windowShareExportController.prepareSave(event, suggestedName));
  ipcMain.removeHandler("desktop-share-get-directory");
  ipcMain.handle("desktop-share-get-directory", async (event) => {
    await requireActiveDesktopLicense();
    return windowShareExportController.getSaveDirectory(event);
  });
  ipcMain.removeHandler("desktop-share-choose-directory");
  ipcMain.handle("desktop-share-choose-directory", (event) => windowShareExportController.chooseSaveDirectory(event));
  ipcMain.removeHandler("desktop-share-capture-and-save");
  ipcMain.handle("desktop-share-capture-and-save", (event, payload) => windowShareExportController.captureAndSave(event, payload));
  ipcMain.removeAllListeners("desktop-theme");
  ipcMain.on("desktop-theme", (_event, theme) => {
    if (mainWindow && !mainWindow.isDestroyed() && (theme === "dark" || theme === "light")) {
      if(rendererTheme!==theme){try {fs.writeFileSync(appearanceCachePath+".tmp",JSON.stringify({theme}),{mode:0o600});fs.renameSync(appearanceCachePath+".tmp",appearanceCachePath);} catch (_) {}}
      rendererTheme = theme;
      if (process.platform === "win32") nativeTheme.themeSource = rendererTheme;
      syncTitleBar();
      mainWindow.setBackgroundColor(titleBarOverlay(rendererTheme).color);
    }
  });
  ipcMain.removeAllListeners("desktop-modal");
  ipcMain.on("desktop-modal", (_event, open) => {
    const nextModalOpen = Boolean(open);
    if (modalOpen === nextModalOpen) return;
    modalOpen = nextModalOpen;
    syncTitleBar();
  });
  let forcingWindowed = false;
  const forceWindowed = () => {
    if (forcingWindowed || !mainWindow || mainWindow.isDestroyed()) return;
    forcingWindowed = true;
    if (mainWindow.isFullScreen()) mainWindow.setFullScreen(false);
    else if (typeof mainWindow.isSimpleFullScreen === "function" && mainWindow.isSimpleFullScreen()) mainWindow.setSimpleFullScreen(false);
    setImmediate(() => { forcingWindowed = false; });
  };
  ipcMain.removeAllListeners("desktop-fullscreen-exit");
  ipcMain.on("desktop-fullscreen-exit", (event) => {
    if (!isTrustedRenderer(event.sender)) return;
    forceWindowed();
  });
  mainWindow.webContents.on("leave-html-full-screen", () => setImmediate(forceWindowed));
  mainWindow.webContents.once("did-finish-load", () => {
    const screenshotPath = !app.isPackaged ? process.env.LOOT_SCREENSHOT_PATH : "";
    if (!screenshotPath) return;
    setTimeout(async () => {
      try {
        const image = await mainWindow?.webContents.capturePage();
        if (image) fs.writeFileSync(path.resolve(screenshotPath), image.toPNG());
      } catch (error) {
        appendDesktopLog(`自动截图失败：${error.message}`);
      } finally {
        app.quit();
      }
    }, 1200);
  });
  mainWindow.on("closed", () => {
    clearTimeout(boundsWriteTimer);
    nativeTheme.removeListener("updated", onThemeUpdated);
    screen.removeListener("display-metrics-changed", onDisplayMetricsChanged);
    ipcMain.removeHandler("desktop-backend-state");
    ipcMain.removeHandler("desktop-backend-restart");
    ipcMain.removeAllListeners("desktop-update-ready");
    ipcMain.removeHandler("desktop-scale-get");
    ipcMain.removeAllListeners("desktop-scale-set");
    windowShareExportController.clear();
    if (shareExportController === windowShareExportController) shareExportController = null;
    for (const waiter of licenseRenderWaiters.values()) waiter.finish({ stale: true });
    disposeMayhemOverlay();
    mainWindow = null;
    licenseWindow = null;
    ++licenseWindowSequence;
    if (!quitting) app.quit();
  });
  const allowedOrigin = new URL(backendReady.baseUrl).origin;
  mainWindow.webContents.on("will-navigate", (event, target) => {
    const parsed = safeURL(target);
    if (!parsed || parsed.origin !== allowedOrigin) event.preventDefault();
  });
  mainWindow.webContents.setWindowOpenHandler(({ url }) => {
    const parsed = safeURL(url);
    if (parsed && parsed.protocol === "https:") void shell.openExternal(parsed.toString());
    return { action: "deny" };
  });
  mainWindow.loadURL(backendReady.bootstrapUrl).catch((error) => failStartup(`客户端界面加载失败：${error.message}`));
}

function safeURL(value) {
  try { return new URL(value); } catch (_) { return null; }
}

function isTrustedRenderer(webContents) {
  if (!backendReady || !webContents || webContents.isDestroyed()) return false;
  const current = safeURL(webContents.getURL());
  return Boolean(current && current.origin === new URL(backendReady.baseUrl).origin);
}

function failStartup(message) {
  clearTimeout(readyTimer);
  clearTimeout(backendStartTimer);
  appendDesktopLog(message);
  if (quitting) return;
  void dialog.showMessageBox({ type: "error", title: "Deep Legends", message, detail: "可在本地数据目录的 logs 文件夹查看脱敏日志。" }).finally(() => {
    closeSplashWindow();
    quitting = true;
    if (backend) backend.kill();
    app.quit();
  });
}

function requestBackendQuit(ready) {
  const request = http.request(`${ready.baseUrl}/api/quit`, {
    method: "POST",
    headers: { "X-Local-Token": ready.token, "Content-Length": "0" },
    timeout: 800,
  }, response => response.resume());
  request.on("error", () => {});
  request.once("timeout", () => request.destroy());
  request.end();
  return request;
}

async function shutdownBackend() {
  disposeMayhemOverlay();
  processMetrics?.dispose();
  processMetrics = null;
  if (shutdownStarted) return;
  shutdownStarted = true;
  const child = backend;
  if (!child) return;
  let timeout, closed, request;
  try {
    const completed = new Promise(resolve => {
      closed = () => resolve(true);
      child.once("close", closed);
      backendQuitAcknowledged = closed;
      timeout = setTimeout(() => resolve(false), SHUTDOWN_TIMEOUT_MS);
    });
    if (backendReady) {
      try { request = requestBackendQuit(backendReady); } catch {}
    }
    if (!await completed && backend === child && child.exitCode == null && child.signalCode == null) child.kill();
  } finally {
    clearTimeout(timeout);
    child.removeListener("close", closed);
    backendQuitAcknowledged = null;
    request?.destroy();
  }
}

app.whenReady().then(() => {
  if (!hasInstanceLock) return;
  powerMonitor.on("resume", () => void pushSystemProxy(true));
  // Check interface changes cheaply. Full PAC resolution is gated by the policy.
  const proxyTimer=setInterval(()=>void pushSystemProxy(),60000);proxyTimer.unref();
  startupMarks.appReady = Date.now();
  recordRelaunchCompletion();
  processMetrics=require("./process-metrics.cjs").startProcessMetrics({app,getBackendPid:()=>backend?.pid,report:row=>appendDesktopLog("进程指标 "+JSON.stringify(row))});
  // navigator.clipboard.writeText asks for clipboard-sanitized-write; denying it
  // made every in-page copy (skin ID, diagnostics, summoner name) fail with
  // "Write permission denied". Reading the clipboard stays denied.
  const allowedPermission = (webContents, permission) => DESKTOP_RENDERER_PERMISSIONS.has(permission) && isTrustedRenderer(webContents);
  session.defaultSession.setPermissionCheckHandler((webContents, permission) => allowedPermission(webContents, permission));
  session.defaultSession.setPermissionRequestHandler((webContents, permission, callback) => callback(allowedPermission(webContents, permission)));
  createSplashWindow();
  startupMarks.splashCreated = Date.now();
  prewarmPackagedBackend();
  // Normally the splash's did-finish-load starts the backend a few frames from
  // now. This is the fallback for a splash that fails to render at all.
  backendStartTimer = setTimeout(startBackendOnce, 400);
});

app.on("activate", () => {
  if (quitting) return;
  if (mainWindow && startupMarks.mainShown && (!licenseEnabled || licenseWindow?.canShow())) mainWindow.show();
  else if (startupMarks.splashWindowShown) splashWindow?.show();
});

app.on("before-quit", (event) => {
  clearTimeout(backendStartTimer);
  disposeMayhemOverlay();
  applicationTray?.destroy(); applicationTray = null;
  if (userQuitPending) { event.preventDefault(); return; }
  if (quitting) return;
  event.preventDefault();
  quitting = true;
  userQuitPending = true;
  const flush = mainWindow && !mainWindow.isDestroyed()
    ? mainWindow.webContents.executeJavaScript("window.deepLegendsAutoConfig?.flushDraft(); window.deepLegendsPreferenceStorage?.flush()").catch(() => {})
    : Promise.resolve();
  if (mainWindow && !mainWindow.isDestroyed()) mainWindow.hide?.();
  if (splashWindow && !splashWindow.isDestroyed()) splashWindow.hide?.();
  void Promise.race([flush, new Promise(resolve => setTimeout(resolve, 1000))]).finally(() => shutdownBackend().finally(() => {
    userQuitPending = false;
    app.quit();
  }));
});

app.on("window-all-closed", () => app.quit());
