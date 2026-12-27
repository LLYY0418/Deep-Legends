(() => {
  "use strict";
  const IMAGE_QUEUE_LIMIT = 5;
  // R127/R343 P3/R344 P7/R345 P10：单远程主机 <=2，海克斯 <=3，远程+海克斯 <=4（本机至少留 1 槽）。
  const REMOTE_LANE_LIMIT = 2;
  const AUGMENT_LANE_LIMIT = 3;
  const NON_LOCAL_LIMIT = IMAGE_QUEUE_LIMIT - 1;
  const LOCAL_IMAGE_TIMEOUT_MS = 4000;
  const REMOTE_IMAGE_TIMEOUT_MS = 10000;
  const SLOW_ACTIVE_MS = 3000;
  const REPORTABLE_IMAGE_SOURCES = ["lcu", "communitydragon", "ddragon", "gtimg", "builtin"];
  const limit = IMAGE_QUEUE_LIMIT, pending = new Map(), active = new Map(), failed = new Map();
  const seen = new WeakMap(), retries = new WeakMap(), cooldowns = new Map();
  const loadedURLs = new Map();
  const queuedAt = new WeakMap(), admittedAt = new WeakMap(), admittedLane = new WeakMap(), admittedHost = new WeakMap();
  let currentRemoteHost = "";
  const retryDelay = 10000, maxRetries = 1;
  let lastSlowSuccessReportAt = 0;
  let disposed = false;
  const visible = new WeakSet(), prefetch = new WeakSet(), succeeded = new WeakMap();
  const connected = img => img.isConnected || prefetch.has(img);
  let was_hidden_in_game = false;
  // 对局且窗口不可见时清理未发出的离屏/低优先级等待项，恢复后按需重扫
  const is_hidden_in_game = () => Boolean(document.hidden && document.documentElement?.hasAttribute?.("data-in-game"));
  const is_offscreen_low_priority = img => prefetch.has(img) || img.loading === "lazy" || img.getAttribute("fetchpriority") === "low" || !visible.has(img);
  function sync_hidden_in_game() {
    if (disposed) return;
    const suppressed = is_hidden_in_game();
    if (suppressed) {
      was_hidden_in_game = true;
      for (const img of [...pending.keys()]) {
        if (!is_offscreen_low_priority(img)) continue;
        pending.delete(img);
        queuedAt.delete(img);
        prefetch.delete(img);
      }
      return;
    }
    if (was_hidden_in_game) {
      was_hidden_in_game = false;
      scan();
    }
  }
  const augmentIconPattern = /augments%2Ficons|augments\/icons/i;
  const remoteAssetPattern = /augments%2Ficons|augments\/icons|[?&]art=2|\/api\/(?:skin-art|prestige-image)\?/i;
  const clientConnected = () => window.deepLegendsClientConnected === true || document.documentElement?.dataset?.clientConnected === "true";
  function isAugmentIconUrl(url) { return augmentIconPattern.test(String(url || "")); }
  function imageSourceOf(url) {
    const match = /[?&]source=([^&#]*)/.exec(String(url || ""));
    if (!match) return "";
    try { return decodeURIComponent(match[1]).toLowerCase(); } catch (_) { return String(match[1]).toLowerCase(); }
  }
  function externalHostOf(url) {
    if (!/^https?:\/\//i.test(url)) return "";
    try { const u = new URL(url, location.href); return u.origin !== location.origin ? u.host.toLowerCase() : ""; } catch (_) { return ""; }
  }
  function imageSourceLabel(url) {
    const value = String(url || ""), source = imageSourceOf(value);
    if (source) return REPORTABLE_IMAGE_SOURCES.includes(source) ? source : "";
    return /\/api\/(?:skin-art|prestige-image)\?/i.test(value) ? "gtimg" : "lcu";
  }
  function remoteHostOf(url) {
    const v = String(url || ""), s = imageSourceOf(v);
    if (s) return s;
    if (/\/api\/(?:skin-art|prestige-image)\?/i.test(v)) return "gtimg";
    return externalHostOf(v) || (remoteAssetPattern.test(v) ? "communitydragon" : "remote");
  }
  function laneOf(url) {
    const v = String(url || ""), s = imageSourceOf(v);
    // R344 P7：客户端已连接时，海克斯图标（含 communitydragon 真实地址与本地代理地址）归入独立海克斯通道。
    if (clientConnected() && isAugmentIconUrl(v)) return "augment";
    if (s) return s === "lcu" || s === "builtin" ? "local" : "remote";
    if (/\/api\/(?:skin-art|prestige-image)\?/i.test(v) || externalHostOf(v)) return "remote";
    if (clientConnected() && /^\/api\/(?:image\?|assets\/)/i.test(v)) return "local";
    return remoteAssetPattern.test(v) ? "remote" : "local";
  }
  function activeLaneCount(lane) {
    let total = 0, hostCount = 0, nonLocal = 0;
    for (const img of active.keys()) {
      const l = admittedLane.get(img);
      if (l !== "local") nonLocal++;
      if (l !== lane) continue;
      total++;
      if (lane === "remote" && currentRemoteHost && admittedHost.get(img) === currentRemoteHost) hostCount++;
    }
    if (lane === "augment") return nonLocal >= NON_LOCAL_LIMIT ? AUGMENT_LANE_LIMIT : total;
    const cap = clientConnected() ? NON_LOCAL_LIMIT - 1 : NON_LOCAL_LIMIT;
    return lane === "remote" && currentRemoteHost ? (nonLocal >= NON_LOCAL_LIMIT || total >= cap ? REMOTE_LANE_LIMIT : hostCount) : total;
  }
  function slowActiveCount() {
    const now = Date.now();
    let count = 0;
    for (const img of active.keys()) {
      const at = admittedAt.get(img);
      if (at && now - at > SLOW_ACTIVE_MS) count++;
    }
    return count;
  }
  const observer = typeof IntersectionObserver === "function" ? new IntersectionObserver(entries => {
    for (const entry of entries) {
      if (entry.isIntersecting) { visible.add(entry.target); enqueue(entry.target); }
      else visible.delete(entry.target);
    }
  }, {rootMargin: "160px"}) : null;
  function enqueue(img) {
    if (disposed) return;
    const url = img.getAttribute("data-queued-src");
    if (!url || !connected(img) || active.has(img) || (seen.get(img) === url && !(succeeded.get(img) === url && !img.getAttribute("src")))) return;
    if (is_hidden_in_game() && is_offscreen_low_priority(img)) {
      was_hidden_in_game = true;
      if (prefetch.has(img)) prefetch.delete(img);
      else if (img.loading === "lazy" && observer) observer.observe(img);
      return;
    }
    if (img.loading === "lazy" && observer && !visible.has(img)) { observer.observe(img); return; }
    if (loadedURLs.has(url) && Date.now() - loadedURLs.get(url) >= 600000) loadedURLs.delete(url);
    if (!pending.has(img)) queuedAt.set(img, Date.now());
    pending.set(img, url); pump();
  }
  function coolDown(url) {
    if (cooldowns.has(url) || disposed) return;
    const until = failed.get(url) || 0;
    cooldowns.set(url, setTimeout(() => {
      cooldowns.delete(url);
      if ((failed.get(url) || 0) <= Date.now()) failed.delete(url);
      pump();
    }, Math.max(1, until - Date.now())));
  }
  function pump() {
    if (disposed) return;
    sync_hidden_in_game();
    for (const [img, url] of pending) {
      if (active.size >= limit) break;
      // 出队启动前再次确认节点仍在文档树，避免快速筛选卸载旧节点后发起废图请求与解码
      if (!connected(img)) { pending.delete(img); queuedAt.delete(img); continue; }
      if (img.getAttribute("data-queued-src") !== url) { pending.delete(img); enqueue(img); continue; }
      if (img.loading === "lazy" && observer && !visible.has(img)) { pending.delete(img); continue; }
      if ((failed.get(url) || 0) > Date.now()) { coolDown(url); continue; }
      const lane = laneOf(url);
      const host = lane === "remote" ? remoteHostOf(url) : "";
      currentRemoteHost = host;
      if (lane === "remote" && activeLaneCount("remote") >= REMOTE_LANE_LIMIT) continue;
      if (lane === "augment" && activeLaneCount("augment") >= AUGMENT_LANE_LIMIT) continue;
      pending.delete(img);
      seen.set(img, url);
      const admittedAtMs = Date.now();
      const queueWaitMs = Math.max(0, admittedAtMs - (queuedAt.get(img) || admittedAtMs));
      queuedAt.delete(img);
      admittedAt.set(img, admittedAtMs);
      admittedLane.set(img, lane);
      admittedHost.set(img, host);
      let timer, timedOut = false, exhausted = false, wasConnected = true;
      const finish = (error, cancelled = false) => {
        if (!active.has(img)) return;
        clearTimeout(timer); img.removeEventListener("load", loaded); img.removeEventListener("error", errored, true);
        active.delete(img);
        const loadMs = Math.max(0, Date.now() - admittedAtMs);
        const activeSlowCount = slowActiveCount();
        admittedAt.delete(img); admittedLane.delete(img); admittedHost.delete(img);
        if (cancelled) {
          seen.delete(img);
        } else if (error) {
          delete img.dataset.imageReady;
          // 失败上报补齐排队/加载时长、慢图数与来源类别
          window.reportFlowDiagnostic?.("local_request_client", "failed", {
            endpoint: "image", httpStatus: 0, errorKind: timedOut ? "timeout" : "network",
            queueWaitMs, loadMs, activeSlowCount, imageSource: imageSourceLabel(url),
          });
          succeeded.delete(img);
          failed.set(url, Date.now() + retryDelay);
          if (failed.size > 512) failed.delete(failed.keys().next().value);
          const retry = retries.get(img);
          const count = retry?.url === url ? retry.count : 0;
          if (count < maxRetries) {
            retries.set(img, {url, count: count + 1});
            seen.delete(img);
            if (connected(img)) { queuedAt.set(img, Date.now()); pending.set(img, url); }
            coolDown(url);
          } else {
            // 先记录连接态再清理 prefetch，确保补发 error 有效
            wasConnected = connected(img);
            prefetch.delete(img);
            exhausted = true;
          }
        } else {
          img.dataset.imageReady = "true";
          const reportedAt = Date.now();
          if ((queueWaitMs >= 1500 || loadMs >= 1500) && reportedAt - lastSlowSuccessReportAt >= 10000) {
            lastSlowSuccessReportAt = reportedAt;
            window.reportFlowDiagnostic?.("image_queue_slow", "loaded", {
              queueWaitMs, loadMs, activeSlowCount, imageSource: imageSourceLabel(url),
            });
          }
          succeeded.set(img, url);
          loadedURLs.delete(url);
          loadedURLs.set(url, Date.now());
          if (loadedURLs.size > 2048) loadedURLs.delete(loadedURLs.keys().next().value);
          retries.delete(img);
          prefetch.delete(img);
        }
        // 超时彻底放弃时补发合成 error 通知调用方推进候选地址
        if (exhausted && !cancelled && wasConnected && img.getAttribute("data-queued-src") === url) {
          try { img.dispatchEvent(new Event("error")); } catch (_) {}
        }
        if (img.getAttribute("data-queued-src") !== url) {
          pending.delete(img); seen.delete(img); enqueue(img);
        }
        pump();
      };
      const loaded = () => finish(false), errored = (event) => {
        if ((lane === "local" || lane === "augment") && /\/api\/image\?/.test(url) && !imageSourceOf(url)) {
          event.stopImmediatePropagation();
          img.setAttribute("data-queued-src", `${url}&source=communitydragon`);
        }
        finish(true);
      };
      active.set(img, () => { img.removeAttribute("src"); finish(false, true); });
      img.addEventListener("load", loaded); img.addEventListener("error", errored, true);
      timer = setTimeout(() => { timedOut = true; img.removeAttribute("src"); finish(true); }, lane === "local" ? LOCAL_IMAGE_TIMEOUT_MS : REMOTE_IMAGE_TIMEOUT_MS);
      delete img.dataset.imageReady;
      img.hidden = false;
      img.loading = "eager";
      img.src = url;
    }
    currentRemoteHost = "";
  }
  function scan(root = document) {
    if (disposed || !window.document) return;
    if (root.matches?.("img[data-queued-src]")) enqueue(root);
    for (const img of root.querySelectorAll?.("img[data-queued-src]") || []) enqueue(img);
  }
  function prune() {
    for (const [img, cancel] of active) if (!connected(img)) cancel();
    for (const img of pending.keys()) if (!connected(img)) pending.delete(img);
  }
  const mutations = new MutationObserver(records => {
    prune();
    for (const record of records) {
      if (record.type === "attributes") {
        if (record.attributeName === "data-in-game") sync_hidden_in_game();
        else if (record.attributeName === "data-client-connected") pump();
        else enqueue(record.target);
      } else for (const node of record.addedNodes) scan(node);
    }
  });
  mutations.observe(document.documentElement,{childList:true,subtree:true,attributes:true,attributeFilter:["data-queued-src","data-in-game","data-client-connected"]});
  document.addEventListener("visibilitychange", sync_hidden_in_game);
  const dispose = () => { disposed = true; document.removeEventListener("visibilitychange", sync_hidden_in_game); mutations.disconnect(); observer?.disconnect(); for (const cancel of active.values()) cancel(); for (const timer of cooldowns.values()) clearTimeout(timer); cooldowns.clear(); pending.clear(); };
  window.addEventListener("deep-legends:dispose", dispose, {once:true});
  window.addEventListener("beforeunload", dispose, {once:true});
  scan();
  window.deepLegendsImageQueueLimit = IMAGE_QUEUE_LIMIT;
  // 导出统一图片来源分类供卡片看门狗复用
  window.deepLegendsImageSourceLabel = imageSourceLabel;
  window.deepLegendsImageQueueRemoteLimit = REMOTE_LANE_LIMIT;
  window.deepLegendsImageQueueAugmentLimit = AUGMENT_LANE_LIMIT;
  // 仅未挂载节点加入 prefetch，避免已卸载 DOM 被误保活
  window.deepLegendsQueueImage = (img, url) => { if (!img.isConnected) prefetch.add(img); img.setAttribute("data-queued-src", url); enqueue(img); };
  window.deepLegendsStatusRecovery = unavailable => {
    let bar = document.getElementById("local-status-recovery");
    if (!bar && unavailable) { bar = document.createElement("div"); bar.id = "local-status-recovery"; bar.className = "local-status-recovery"; bar.setAttribute("role","status"); bar.textContent = "本地助手暂时响应较慢，正在自动重试；已加载内容仍可使用。"; document.body.prepend(bar); }
    if (bar) bar.hidden = !unavailable;
  };
})();
