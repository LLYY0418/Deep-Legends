"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { JSDOM } = require(require.resolve("jsdom", { paths: [path.join(__dirname, "..", "..", "desktop")] }));
const {source,ids,available,harness,renderScenarios}=require("./update-harness.cjs");
test("real app bootstrap registers every updater element and renders every state", () => {
 const h=harness();try {
  // R340 在 #refresh 与 #announcements-button 之间新增了极轻量游戏中心入口按钮
  assert.equal(h.get("refresh").nextElementSibling.id,"game-center-button");assert.equal(h.get("game-center-button").nextElementSibling.id,"announcements-button");assert.equal(h.get("announcements-button").nextElementSibling.id,"update-button");
  assert.equal(h.get("update-button").nextElementSibling.id,"quit");
  assert.equal(h.get("update-button").hidden,true);
  renderScenarios(h);
  h.probe.renderUpdateStatus(available);
  assert.equal(h.get("update-button").hidden,false);
  assert.equal(h.get("update-dialog").open,false,"checks never open a dialog");
  assert.equal(h.get("update-notes").querySelector("h3").textContent,"新增");
  assert.equal(h.get("update-meta").textContent.includes("100.0 MB"),true);
  assert.equal(h.get("update-button").classList.contains("fresh"),true);
  h.get("update-button").click();
  assert.equal(h.get("update-dialog").open,true);
  assert.equal(h.get("update-button").querySelector(".dot").hidden,true);
  h.get("update-later").click();assert.equal(h.get("update-dialog").open,false);
 }finally{h.close();}
});
test("existing SSE drives progress and persists it across close/reopen without polling",()=>{
 const h=harness();try {
  assert.equal(h.streams.length,1);assert.equal(h.streams[0].url,"/api/events");
  h.streams[0].emit("update:status",{...available,state:"downloading"});
  h.streams[0].emit("update:progress",{receivedBytes:42,totalBytes:100,bytesPerSecond:10,etaSeconds:6});
  assert.equal(h.get("update-progress-percent").textContent,"42%");
  assert.ok(Math.abs(Number(h.get("update-button").querySelector(".update-border-progress").getAttribute("stroke-dashoffset"))-100*.58)<1e-9);
  h.get("update-button").click();h.get("update-dialog-close").click();h.get("update-button").click();
  assert.equal(h.get("update-progress-percent").textContent,"42%");
  assert.equal(h.requests.some(([url])=>url.startsWith("/api/update/")),false,"opening/closing must not poll or cancel");
  h.get("update-cancel").click();assert.equal(h.requests.filter(([url])=>url==="/api/update/cancel").length,1);
  h.streams[0].emit("update:status",{...available,state:"ready"});
  assert.equal(h.get("update-button").classList.contains("ready"),true);
  assert.match(h.get("update-meta").textContent,/SHA-256/);
 }finally{h.close();}
});
test("portable, minimum supported, offline, game warning and no-update behavior",()=>{
 const h=harness();try {
  for(const extra of [{portable:true},{manualOnly:true}]){
   h.probe.renderUpdateStatus({...available,...extra});
   assert.equal(h.get("update-start").hidden,false);assert.equal(h.get("update-start").textContent,"立即升级");assert.equal(h.get("update-apply").hidden,true);
   assert.equal(h.get("update-release-link").hidden,true);assert.doesNotMatch(h.get("update-notes").textContent,/便携版请|当前版本较旧/);
   h.probe.renderUpdateStatus({...available,...extra,state:"downloading",progress:{receivedBytes:42,totalBytes:100}});assert.equal(h.get("update-progress").hidden,false);assert.equal(h.get("update-progress-percent").textContent,"42%");
   h.probe.renderUpdateStatus({...available,...extra,state:"ready"});assert.equal(h.get("update-apply").hidden,false);assert.equal(h.get("update-apply").textContent,"立即升级");
   h.probe.renderUpdateStatus({...available,...extra,state:"failed",error:"安装失败"});assert.equal(h.get("update-release-link").hidden,false);
  }
  h.probe.renderUpdateStatus({...available,state:"ready"});h.get("update-button").click();
  h.w.dispatchEvent(new h.w.CustomEvent("deep-legends:gameflow",{detail:{phase:"ChampSelect"}}));
  assert.match(h.get("update-alert").textContent,/你正在对局中，建议打完再升级/);
  assert.equal(h.get("update-apply").disabled,false);
  h.probe.renderUpdateStatus({...available,state:"failed",error:"最后线路：HTTP 503"});
  assert.match(h.get("update-alert").textContent,/最后线路：HTTP 503/);
  assert.equal(h.get("update-notes").parentElement.hidden,true);
  assert.equal(h.get("update-meta").hidden,true);
  assert.equal(h.get("update-release-link").href,"https://github.com/LLYY0418/Deep-Legends/releases");
  for(const status of [{...available,supported:false},{...available,state:"idle"},{...available,state:"idle",error:"断网"}]){
   h.probe.renderUpdateStatus(status);assert.equal(h.get("update-button").hidden,true);
  }
 }finally{h.close();}
});
function assertSafeNotes(h){
 const node=h.get("update-notes");
 node.innerHTML=h.probe.renderUpdateNotes('### 标题\n- <img src=x onerror=alert(1)>\n- [危险](javascript:alert)\n- [普通](http://example.com)\n- [安全](https://example.com/?a=1&b=2)\n- [属性](https://example.com/"onmouseover="alert)\n- `**原样**`\n- **粗体**');
 assert.equal(node.querySelector("img"),null);assert.match(node.textContent,/<img src=x onerror=alert\(1\)>/);
 const links=[...node.querySelectorAll("a")];assert.equal(links.length,2);
 for(const link of links){assert.equal(new URL(link.href).protocol,"https:");assert.equal(link.target,"_blank");assert.equal(link.rel,"noopener noreferrer");assert.equal(link.getAttribute("onmouseover"),null);}
 assert.equal(node.querySelector("code").textContent,"**原样**");
}
test("notes allow only escaped whitelist Markdown",()=>{const h=harness();try{assertSafeNotes(h);}finally{h.close();}});
test("all updater registry ids are killed by the real renderer",async()=>{
 for(const id of ids){
  const mutated=source.replace(`"${id}",`,"");assert.notEqual(mutated,source,id);
  let h;
  assert.throws(()=>{h=harness(mutated);renderScenarios(h);h.probe.showUpdateCheckFeedback("");},undefined,id);
  if(h)await h.ready.catch(()=>{});
  h?.close();
 }
});
test("escaping, https whitelist and unsupported-button mutants fail the same checks",()=>{
 const mutants=[
  [source.replace('escapeHTML(String(notes || ""))','String(notes || "")'),assertSafeNotes],
  [source.replace('link && /^https:\\/\\//i.test(link[2])','link'),assertSafeNotes],
  [source.replace('current.supported && ["available"','true && ["available"'),h=>{h.probe.renderUpdateStatus({...available,supported:false});assert.equal(h.get("update-button").hidden,true);}]
 ];
 for(const [script,check] of mutants){assert.notEqual(script,source);const h=harness(script);try{assert.throws(()=>check(h));}finally{h.close();}}
});

const idle = { supported: true, current: "0.12.1", state: "idle", checking: false };
const response = (value, status = 200) => Promise.resolve({ ok: status >= 200 && status < 300, status, json: async () => value, text: async () => String(value) });
const flush = () => new Promise(resolve => setImmediate(resolve));
const checks = h => h.requests.filter(([url]) => url === "/api/update/check");
const forceClick = h => h.get("settings-update-check").dispatchEvent(new h.w.Event("click"));

async function assertManualAvailable(script = source) {
  const h = harness(script, url => url === "/api/update/check" ? response(available) : null);
  const automatic = harness();
  try {
    h.probe.renderUpdateStatus(idle);
    const button = h.get("settings-update-check");
    assert.equal(button.closest("#settings-panel")?.id, "settings-panel");
    assert.equal(h.get("settings-build-identity").nextElementSibling, button);
    assert.equal(button.hidden, false);
    assert.equal(button.disabled, false);
    button.click();
    assert.equal(button.disabled, true);
    assert.equal(button.textContent, "正在检查…");
    await flush();
    assert.equal(checks(h).length, 1);
    assert.equal(checks(h)[0][1].method, "POST");
    assert.equal(checks(h)[0][1].headers.get("Accept"), "application/json", "reuse api() headers");
    assert.equal(h.get("update-dialog").open, true);
    assert.equal(h.w.document.querySelectorAll("#update-dialog").length, 1);
    automatic.probe.renderUpdateStatus(available);
    automatic.get("update-button").click();
    assert.equal(h.get("update-dialog").innerHTML, automatic.get("update-dialog").innerHTML, "manual and notification entry share the renderer");
    assert.equal(h.get("settings-update-feedback").textContent, "");
    assert.equal(button.disabled, false);
  } finally { h.close(); automatic.close(); }
}

test("manual update check posts through api and opens the existing notification dialog", async () => {
  await assertManualAvailable();
});

test("manual check waits beyond the HTTP acknowledgement for SSE completion", async () => {
  const h = harness(source, url => url === "/api/update/check" ? response({ ...idle, state: "checking", checking: true }) : null);
  try {
    h.probe.renderUpdateStatus(idle);
    h.get("settings-update-check").click();
    await flush();
    assert.equal(h.get("settings-update-check").disabled, true);
    assert.equal(h.get("settings-update-feedback").textContent, "");
    forceClick(h);
    assert.equal(checks(h).length, 1);
    h.streams[0].emit("update:status", { ...available, checking: false });
    assert.equal(h.get("update-dialog").open, true);
    assert.equal(h.get("settings-update-check").disabled, false);
  } finally { h.close(); }
});

test("late checking acknowledgement cannot overwrite an earlier SSE result", async () => {
  let reply;
  const h = harness(source, url => url === "/api/update/check" ? new Promise(resolve => { reply = resolve; }) : null);
  try {
    h.probe.renderUpdateStatus(idle);
    h.get("settings-update-check").click();
    h.streams[0].emit("update:status", { ...available, checking: false });
    forceClick(h);
    assert.equal(checks(h).length, 1, "keep HTTP request locked until it returns");
    reply(await response({ ...idle, state: "checking", checking: true }));
    await flush();
    assert.equal(h.probe.updateUI.status.state, "available");
    assert.equal(h.get("update-dialog").open, true);
    assert.equal(h.get("settings-update-check").disabled, false);
  } finally { h.close(); }
});

test("no-update feedback expires and a new check clears the previous timer", async () => {
  const h = harness(source, url => url === "/api/update/check" ? response(idle) : null);
  try {
    const timers = new Map();
    const originalSet = h.w.setTimeout.bind(h.w), originalClear = h.w.clearTimeout.bind(h.w);
    let timerID = 100000;
    h.w.setTimeout = (fn, ms, ...args) => ms === 5000 ? (timers.set(++timerID, fn), timerID) : originalSet(fn, ms, ...args);
    h.w.clearTimeout = id => { timers.delete(id); originalClear(id); };
    h.probe.renderUpdateStatus(idle);
    h.get("settings-update-check").click();
    await flush();
    assert.equal(h.get("settings-update-feedback").textContent, "已是最新版本");
    assert.equal(h.get("update-dialog").open, false);
    assert.equal(timers.size, 1);
    h.get("settings-update-check").click();
    assert.equal(h.get("settings-update-feedback").textContent, "");
    assert.equal(timers.size, 0);
    await flush();
    assert.equal(timers.size, 1);
    [...timers.values()][0]();
    assert.equal(h.get("settings-update-feedback").textContent, "");
    assert.equal(h.get("settings-update-check").disabled, false);
  } finally { h.close(); }
});

test("HTTP, network and asynchronous check failures show errors instead of latest-version success", async () => {
  for (const failure of [() => response("当前构建不支持更新", 400), () => Promise.reject(new Error("网络不可用")), () => response({ ...idle, error: "无法检查更新：HTTP 503" })]) {
    const h = harness(source, url => url === "/api/update/check" ? failure() : null);
    try {
      h.probe.renderUpdateStatus(idle);
      h.get("settings-update-check").click();
      await flush();
      assert.match(h.get("settings-update-feedback").textContent, /当前构建不支持更新|网络不可用|HTTP 503/);
      assert.doesNotMatch(h.get("settings-update-feedback").textContent, /已是最新/);
      assert.equal(h.get("settings-update-check").disabled, false);
    } finally { h.close(); }
  }
  const h = harness(source, url => url === "/api/update/check" ? response({ ...idle, state: "checking", checking: true }) : null);
  try {
    h.probe.renderUpdateStatus(idle);
    h.get("settings-update-check").click();
    await flush();
    h.streams[0].emit("update:status", { ...idle, error: "无法检查更新：所有线路超时" });
    assert.match(h.get("settings-update-feedback").textContent, /所有线路超时/);
    assert.equal(h.get("settings-update-check").disabled, false);
  } finally { h.close(); }
});

async function assertManualBlocked(script = source) {
  const h = harness(script);
  try {
    for (const status of [{ ...idle, supported: false }, ...["checking", "downloading", "verifying", "applying"].map(state => ({ ...available, state }))]) {
      h.probe.renderUpdateStatus(status);
      assert.equal(h.get("settings-update-check").disabled, true, status.state);
      forceClick(h);
      assert.equal(checks(h).length, 0, status.state);
    }
    h.probe.renderUpdateStatus(idle);
    h.probe.updateUI.pending = true;
    h.probe.renderUpdateStatus(idle);
    assert.equal(h.get("settings-update-check").disabled, true);
    forceClick(h);
    assert.equal(checks(h).length, 0);
    h.probe.updateUI.pending = false;
    h.probe.renderUpdateStatus(idle);
    h.get("settings-update-check").click();
    forceClick(h); forceClick(h);
    assert.equal(checks(h).length, 1, "one unresolved manual request");
    assert.equal(h.get("settings-update-check").disabled, true);
  } finally { h.close(); }
}

test("unsupported, updater busy and manual in-flight checks cannot issue duplicate requests", async () => {
  await assertManualBlocked();
});

test("manual-check request, shared-dialog, support and busy mutations are all detected", async () => {
  const mutants = [
    [source.replace('api("/api/update/check", { method: "POST" }', 'api("/api/update/status", { method: "GET" }'), assertManualAvailable],
    [source.replace('].includes(current.state)) openUpdateDialog();', '].includes(current.state)) { const duplicate = el.updateDialog.cloneNode(true); document.body.append(duplicate); duplicate.showModal(); }'), assertManualAvailable],
    [source.replace('return current.supported !== true || updateUI.checkPending', 'return false || updateUI.checkPending'), assertManualBlocked],
    [source.replace('if (manualUpdateCheckBlocked()) return;', 'if (false) return;'), assertManualBlocked],
    [source.replace('if (result && updateUI.statusEventRevision === revision)', 'if (result)'), async script => {
      let reply;
      const h = harness(script, url => url === "/api/update/check" ? new Promise(resolve => { reply = resolve; }) : null);
      try {
        h.probe.renderUpdateStatus(idle); h.get("settings-update-check").click();
        h.streams[0].emit("update:status", available);
        reply(await response({ ...idle, state: "checking", checking: true })); await flush();
        assert.equal(h.get("update-dialog").open, true);
      } finally { h.close(); }
    }],
  ];
  for (const [script, check] of mutants) {
    assert.notEqual(script, source, "mutation must change production source");
    await assert.rejects(() => check(script));
  }
});

test("R297 unknown install target offers full installer and cannot upgrade",()=>{
 const h=harness();try{
  for(const state of ['available','ready','failed']){
   h.probe.renderUpdateStatus({...available,state,installTargetBlocked:true});
   assert.equal(h.get('update-start').hidden,true);
   assert.equal(h.get('update-apply').hidden,true);
   assert.equal(h.get('update-release-link').hidden,false);
   assert.match(h.get('update-alert').textContent,/安装位置无法确认，请下载完整安装包/);
  }
 }finally{h.close()}
});

test("R334 P2 update dialog keeps release notes across downloading/verifying/ready without resetting scroll and hides empty notes", () => {
 const h = harness();
 try {
  h.probe.renderUpdateStatus(available);
  h.get("update-button").click();
  const body = h.get("update-notes").parentElement;
  const heading = h.get("update-notes").querySelector("h3");
  assert.equal(body.hidden, false);
  assert.equal(heading.textContent, "新增");
  body.scrollTop = 128;

  // 下载中、多次进度刷新、校验中、准备就绪都应保留原更新内容节点和滚动位置
  h.streams[0].emit("update:status", { ...available, state: "downloading" });
  h.streams[0].emit("update:progress", { receivedBytes: 30, totalBytes: 100, bytesPerSecond: 10, etaSeconds: 7 });
  h.streams[0].emit("update:progress", { receivedBytes: 75, totalBytes: 100, bytesPerSecond: 15, etaSeconds: 2 });
  assert.strictEqual(h.get("update-notes").querySelector("h3"), heading, "进度刷新不得重写更新内容节点");
  assert.equal(body.scrollTop, 128, "进度刷新不得重置滚动位置");
  assert.doesNotMatch(h.get("update-notes").textContent, /可以点「后台下载」|安装包已下载并通过校验/);

  h.streams[0].emit("update:status", { ...available, state: "verifying" });
  assert.strictEqual(h.get("update-notes").querySelector("h3"), heading);
  assert.equal(body.scrollTop, 128);

  h.streams[0].emit("update:status", { ...available, state: "ready" });
  assert.strictEqual(h.get("update-notes").querySelector("h3"), heading);
  assert.equal(body.scrollTop, 128);
  assert.doesNotMatch(h.get("update-notes").textContent, /安装包已下载并通过校验/);

  // 版本或内容变化时应更新节点
  h.probe.renderUpdateStatus({ ...available, latest: "0.12.1", notes: "### 修复\n- 新的修复说明" });
  assert.notStrictEqual(h.get("update-notes").querySelector("h3"), heading);
  assert.equal(h.get("update-notes").querySelector("h3").textContent, "修复");

  // 没有更新内容时隐藏容器，不留空白、不放提示语
  for (const emptyNotes of ["", "   \n\t  ", null, undefined]) {
   h.probe.renderUpdateStatus({ ...available, state: "downloading", notes: emptyNotes });
   assert.equal(body.hidden, true);
   assert.equal(h.get("update-notes").textContent, "");
  }
 } finally {
  h.close();
 }
});
