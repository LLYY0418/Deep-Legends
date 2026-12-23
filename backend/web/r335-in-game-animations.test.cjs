"use strict";
// R335 T13：验证对局中界面无常驻无限动画、选人阶段提示灯仅用伪元素 opacity/transform 呼吸、离开或断开后装饰动画恢复。
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const http = require("node:http");
const os = require("node:os");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { launchChrome } = require("../../scripts/chrome-test-launcher.cjs");
const { cleanupChromeTest } = require("../../scripts/chrome-test-cleanup.cjs");
const { serveStaticAPI } = require("../../scripts/r276-browser-api-fixtures.cjs");
const { waitOutcome } = require("../../scripts/lib/wait-progress.cjs");
const { waitAppReady } = require("../../scripts/lib/app-ready.cjs");

const ROOT = path.resolve(__dirname, "..", "..");
const WEB = __dirname;

function resolve_chrome_binary() {
  if (process.env.CHROME_BIN && fs.existsSync(process.env.CHROME_BIN)) return process.env.CHROME_BIN;
  const candidates = process.platform === "darwin"
    ? ["/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"]
    : process.platform === "win32"
      ? [
          "C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe",
          "C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe",
          "C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe",
          "C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe",
        ]
      : ["google-chrome-stable", "google-chrome", "chromium-browser", "chromium"];
  for (const candidate of candidates) {
    if (path.isAbsolute(candidate)) {
      if (fs.existsSync(candidate)) return candidate;
      continue;
    }
    try {
      const found = execFileSync("which", [candidate], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
      if (found) return found;
    } catch (_) {}
  }
  return "";
}

test("T13 CSS 合约：提示灯仅用伪元素 opacity/transform 呼吸，对局中停掉常驻装饰动画", () => {
  const gameplay_css = fs.readFileSync(path.join(WEB, "gameplay.css"), "utf8");
  const patch_notes_css = fs.readFileSync(path.join(WEB, "patch-notes.css"), "utf8");
  const friends_css = fs.readFileSync(path.join(WEB, "friends.css"), "utf8");

  const keyframes_match = gameplay_css.match(/@keyframes\s+beacon-breathe\s*\{[^\n]*\}/)
    || gameplay_css.match(/@keyframes\s+beacon-breathe\s*\{[\s\S]*?\n\}/);
  assert.ok(keyframes_match, "缺少 @keyframes beacon-breathe");
  assert.doesNotMatch(keyframes_match[0], /box-shadow/, "beacon-breathe 不得再对 box-shadow 做动画");
  assert.match(keyframes_match[0], /opacity/, "beacon-breathe 应包含 opacity");
  assert.match(keyframes_match[0], /transform:\s*scale\(/, "beacon-breathe 应包含 transform: scale(...)");

  assert.match(gameplay_css, /\.live-beacon::after\s*\{[^}]*animation:\s*beacon-breathe/s);
  assert.match(gameplay_css, /@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{\s*\.live-beacon::after\s*\{\s*animation:\s*none;\s*\}\s*\}/);
  assert.match(gameplay_css, /:root\[data-sidebar="collapsed"\]\s+#section-live\s+\.live-beacon\s*\{[^}]*right:\s*7px/s);
  assert.match(gameplay_css, /@media\s*\(max-width:\s*820px\)\s*\{[\s\S]*?#section-live\s+\.live-beacon\s*\{[^}]*right:\s*7px/);

  for (const selector of [
    ":root[data-in-game] .live-beacon::after",
    ":root[data-in-game] .summoner-streak svg *",
    ":root[data-in-game] .is-mk-4::before",
    ":root[data-in-game] .is-mk-5::after",
  ]) {
    assert.ok(gameplay_css.includes(selector), `gameplay.css 缺少对局停动画选择器: ${selector}`);
  }
  assert.match(patch_notes_css, /:root\[data-in-game\]\s+\.pn-loading\s+i\s*\{\s*animation:\s*none;?\s*\}/);
  assert.match(friends_css, /:root\[data-in-game\]\s+\.friends-skeleton\s+span\s*\{\s*animation:\s*none;?\s*\}/);
});

test("T13 真实浏览器 document.getAnimations()：选人呼吸、对局中无无限动画且提示灯常亮、离开与断开后恢复", async (t) => {
  const chrome_bin = resolve_chrome_binary();
  if (!chrome_bin) {
    t.skip("当前环境未找到可用的 Chromium/Chrome 可执行文件");
    return;
  }

  const temp_dir = fs.mkdtempSync(path.join(os.tmpdir(), "r335-t13-anim-"));
  const log_dir = path.join(temp_dir, "logs");
  let proc = null;
  let ws = null;
  let server = null;

  try {
    server = http.createServer((req, res) => {
      const pathname = new URL(req.url, "http://127.0.0.1").pathname;
      if (pathname === "/api/gameplay/phase") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ phase: "None", connected: true }));
        return;
      }
      if (pathname === "/api/events") {
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        res.write("event: heartbeat\ndata: {}\n\n");
        return;
      }
      if (serveStaticAPI(req, res)) return;
      const file = path.resolve(WEB, pathname === "/" ? "index.html" : "." + pathname);
      if (!file.startsWith(WEB + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) {
        res.statusCode = 404;
        res.end();
        return;
      }
      const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" };
      res.setHeader("Content-Type", types[path.extname(file)] || "application/octet-stream");
      res.end(fs.readFileSync(file));
    });
    await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));

    const launched = await launchChrome({
      executable: chrome_bin,
      args: [
        "--headless=new",
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-background-networking",
        "--remote-debugging-port=0",
        `--user-data-dir=${temp_dir}`,
        "about:blank",
      ],
      directory: log_dir,
    });
    proc = launched.child;
    ws = new WebSocket(launched.endpoint);
    await new Promise((resolve, reject) => {
      ws.addEventListener("open", resolve, { once: true });
      ws.addEventListener("error", reject, { once: true });
    });

    let seq = 0;
    const pending = new Map();
    ws.addEventListener("message", (event) => {
      const msg = JSON.parse(event.data);
      if (!pending.has(msg.id)) return;
      const [resolve, reject] = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.error) reject(new Error(JSON.stringify(msg.error)));
      else resolve(msg.result);
    });
    const send = (method, params = {}, session_id) => new Promise((resolve, reject) => {
      const id = ++seq;
      pending.set(id, [resolve, reject]);
      ws.send(JSON.stringify({ id, method, params, sessionId: session_id }));
    });

    const { targetId } = await send("Target.createTarget", { url: "about:blank" });
    const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
    const call = (method, params) => send(method, params, sessionId);
    const evaluate = async (expression) => {
      const result = await call("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
      if (result.exceptionDetails) throw new Error(JSON.stringify(result.exceptionDetails));
      return result.result.value;
    };

    await call("Page.enable");
    await call("Emulation.setEmulatedMedia", {
      features: [{ name: "prefers-reduced-motion", value: "no-preference" }],
    });
    await call("Page.navigate", { url: `http://127.0.0.1:${server.address().port}/?demo` });
    await waitAppReady({ evaluate });

    let last_progress = null;
    const overview_ready = await waitOutcome(async () => {
      last_progress = await evaluate(`(() => {
        const strip = document.querySelector("#overview-content .summoner-strip");
        const entries = document.querySelectorAll("#overview-content .match-entry").length;
        return { ready: Boolean(strip) && entries > 0, entries };
      })()`);
      return last_progress.ready;
    }, { idleMs: 10000, hardMs: 30000, intervalMs: 50, progress: () => last_progress });
    assert.ok(overview_ready.ok, `总览页未就绪: ${overview_ready.reason}`);

    // 在视口内挂一组常驻装饰动画样本（连胜火焰、连败雨滴、四杀光晕、五杀扫光），确保总览重绘时不丢失且均受真实浏览器检测。
    await evaluate(`(() => {
      const host = document.createElement("div");
      host.id = "t13-decor-probe";
      host.style.cssText = "position:fixed;left:0;bottom:0;display:flex;gap:8px;pointer-events:none;z-index:1;";
      host.innerHTML = [
        '<span class="summoner-streak is-win"><svg viewBox="0 0 24 24"><path class="streak-outer-flame" d="M12 2Z"/><path class="streak-inner-flame" d="M12 11Z"/></svg>3连胜</span>',
        '<span class="summoner-streak is-loss"><svg viewBox="0 0 24 24"><path class="streak-rain" d="m7 17-1 3"/></svg>3连败</span>',
        '<span class="match-tag is-mk-4" style="position:relative;display:inline-flex"><b>四杀</b></span>',
        '<span class="match-tag is-mk-5" style="position:relative;display:inline-flex"><b>五杀</b></span>',
      ].join("");
      document.body.append(host);
    })()`);

    const inspect_animations = async () => evaluate(`(async () => {
      await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
      const running_infinite = document.getAnimations()
        .filter(a => a.playState === "running" && a.effect?.getTiming?.().iterations === Infinity)
        .map(a => ({
          name: a.animationName || "",
          pseudo: a.effect?.pseudoElement || "",
          target_class: a.effect?.target?.className ? String(a.effect.target.className) : "",
          props: [...new Set((a.effect?.getKeyframes?.() || []).flatMap(k => Object.keys(k)))].filter(
            k => !["offset", "computedOffset", "easing", "composite"].includes(k)
          ),
        }));
      const dot = document.querySelector("#section-live .live-beacon");
      const dot_style = dot ? getComputedStyle(dot) : null;
      const dot_rect = dot ? dot.getBoundingClientRect() : null;
      return {
        in_game: document.documentElement.hasAttribute("data-in-game"),
        running_infinite,
        beacon: dot ? {
          opacity: dot_style.opacity,
          display: dot_style.display,
          visibility: dot_style.visibility,
          width: Math.round(dot_rect.width),
          height: Math.round(dot_rect.height),
        } : null,
      };
    })()`);

    // 1. AC2：选人阶段（ChampSelect）停在总览页，提示灯照常呼吸且只对伪元素 opacity/transform 做动画
    await evaluate(`window.dispatchEvent(new CustomEvent("deep-legends:gameflow", { detail: { phase: "ChampSelect", changed: true, gameId: 1001 } }))`);
    const champ_select = await inspect_animations();
    assert.equal(champ_select.in_game, false, "选人阶段不应设置 data-in-game");
    assert.ok(champ_select.beacon, "选人阶段应显示提示灯");
    const beacon_anim = champ_select.running_infinite.find((a) => a.name === "beacon-breathe");
    assert.ok(beacon_anim, `选人阶段应存在正在运行的 beacon-breathe 动画，实际: ${JSON.stringify(champ_select.running_infinite)}`);
    assert.equal(beacon_anim.pseudo, "::after", "呼吸动画应作用在 ::after 伪元素上");
    assert.ok(!beacon_anim.props.includes("boxShadow"), `呼吸动画不得动画化 boxShadow: ${JSON.stringify(beacon_anim.props)}`);
    assert.deepEqual([...beacon_anim.props].sort(), ["opacity", "transform"], `呼吸动画应仅动画化 opacity 和 transform，实际: ${JSON.stringify(beacon_anim.props)}`);

    // 2. AC1：进入 GameStart / InProgress / Reconnect 且停在总览页，无正在运行的无限动画且提示灯常亮可见
    for (const phase of ["GameStart", "InProgress", "Reconnect"]) {
      await evaluate(`window.dispatchEvent(new CustomEvent("deep-legends:gameflow", { detail: { phase: ${JSON.stringify(phase)}, changed: true, gameId: 1001 } }))`);
      const snap = await inspect_animations();
      assert.equal(snap.in_game, true, `${phase} 阶段应设置 data-in-game`);
      assert.deepEqual(snap.running_infinite, [], `${phase} 阶段停在总览页时不应存在正在运行的无限动画`);
      assert.ok(snap.beacon, `${phase} 阶段提示灯应存在`);
      assert.equal(snap.beacon.opacity, "1", `${phase} 阶段提示灯应常亮`);
      assert.notEqual(snap.beacon.display, "none", `${phase} 阶段提示灯应可见`);
      assert.equal(snap.beacon.visibility, "visible", `${phase} 阶段提示灯应可见`);
      assert.ok(snap.beacon.width >= 8 && snap.beacon.height >= 8, `${phase} 阶段提示灯尺寸应可见: ${JSON.stringify(snap.beacon)}`);
    }

    // 3. AC3：离开对局（None）后，data-in-game 清除且装饰动画恢复
    await evaluate(`window.dispatchEvent(new CustomEvent("deep-legends:gameflow", { detail: { phase: "None", changed: true, gameId: 0 } }))`);
    const left_game = await inspect_animations();
    assert.equal(left_game.in_game, false, "离开对局后应清除 data-in-game");
    const restored_names = new Set(left_game.running_infinite.map((a) => a.name));
    for (const name of ["streak-flame", "streak-glow", "streak-rain", "mk-glow", "mk-shine"]) {
      assert.ok(restored_names.has(name), `离开对局后装饰动画 ${name} 应恢复，实际: ${JSON.stringify([...restored_names])}`);
    }

    // 4. AC3：再次进入 InProgress 后模拟客户端断开连接，data-in-game 清除且装饰动画恢复
    await evaluate(`window.dispatchEvent(new CustomEvent("deep-legends:gameflow", { detail: { phase: "InProgress", changed: true, gameId: 1002 } }))`);
    const in_game_again = await inspect_animations();
    assert.equal(in_game_again.in_game, true);
    assert.deepEqual(in_game_again.running_infinite, []);

    await evaluate(`window.dispatchEvent(new CustomEvent("deep-legends:client-view", { detail: { type: "client-view", state: "no-client", generation: 9999 } }))`);
    const disconnected = await inspect_animations();
    assert.equal(disconnected.in_game, false, "断开连接后应清除 data-in-game");
    const after_disconnect = new Set(disconnected.running_infinite.map((a) => a.name));
    for (const name of ["streak-flame", "streak-glow", "streak-rain", "mk-glow", "mk-shine"]) {
      assert.ok(after_disconnect.has(name), `断开连接后装饰动画 ${name} 应恢复，实际: ${JSON.stringify([...after_disconnect])}`);
    }
  } finally {
    await cleanupChromeTest({ children: [proc], sockets: [ws], servers: [server], directories: [temp_dir] });
  }
});
