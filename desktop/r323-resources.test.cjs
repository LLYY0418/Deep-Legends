"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { EventEmitter } = require("node:events");

test("R323 Windows minute metrics sample starts no child process", async () => {
  const source = fs.readFileSync(path.join(__dirname, "process-metrics.cjs"), "utf8");
  const module = { exports: {} };
  const started = [], metrics = [];
  vm.runInNewContext(source, {
    module, process: { platform: "win32" },
    require(name) {
      assert.equal(name, "node:child_process");
      return { execFile(command, _args, _options, done) { started.push(command); done(null, "1048576"); } };
    },
  });
  let tick;
  module.exports.startProcessMetrics({
    app: { getAppMetrics: () => [] }, getBackendPid: () => 123,
    report: row => metrics.push(row), interval: (fn, ms) => { assert.equal(ms, 60000); tick = fn; },
    clear() {},
  });
  await tick();
  assert.equal(metrics.length, 1);
  assert.deepEqual(started, []);
});

test("R323 idle proxy polls skip PAC, network change and wake re-resolve routes", async () => {
  const main = fs.readFileSync(path.join(__dirname, "main.cjs"), "utf8");
  const start = main.indexOf("async function pushSystemProxy(");
  assert.ok(start >= 0);
  const source = main.slice(start, main.indexOf("\n}", start) + 2);
  let address = "192.0.2.1", now = 0, pacRefreshes = 0, resolutions = 0;
  const posts = [];
  const context = vm.createContext({
    backendReady: { baseUrl: "http://127.0.0.1:10", token: "fixture" },
    session: { defaultSession: { async forceReloadProxyConfig() { pacRefreshes++; } } },
    Buffer, setTimeout, clearTimeout, loadDeferredModules() {},
    readSystemProxyTargets: async () => ({ "lol-api-champion.op.gg": "https://lol-api-champion.op.gg/" }),
    resolveSystemProxy: async () => { resolutions++; return `http://${address}:8080`; },
    http: { request(_url, _opts, callback) {
      const request = new EventEmitter();
      request.end = body => { posts.push(JSON.parse(body)); callback({ statusCode: 200, resume() {} }); };
      return request;
    } },
  });
  vm.runInContext("let lastSystemProxy, proxyPushPending=false;\n" + source, context);
  const makePolicy = require("./proxy-resolution.cjs").createProxyRefreshPolicy;
  if (makePolicy) context.pushSystemProxy.policy = makePolicy(() => ({ Ethernet: [{ address, family: "IPv4", internal: false }] }), () => now);
  await context.pushSystemProxy();
  now += 60_000;
  await context.pushSystemProxy();
  assert.equal(resolutions, 1, "unchanged network avoids recurring PAC resolution");
  address = "198.51.100.2";
  await context.pushSystemProxy();
  assert.equal(posts.at(-1).proxy, "http://198.51.100.2:8080");
  await context.pushSystemProxy(true);
  assert.equal(resolutions, 3, "resume or settings change refreshes an unchanged adapter");
  now += 300_000;
  await context.pushSystemProxy();
  assert.equal(resolutions, 4, "fallback eventually refreshes PAC on an unchanged adapter");
  assert.equal(pacRefreshes, 4);
});
