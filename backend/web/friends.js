// 好友面板：右侧浮窗展示本机客户端的好友列表。
// 分组、顺序、折叠初始态与备注完全来自客户端（/api/social/friends），只读。
(() => {
  "use strict";

  const escapeHTML = window.deepLegendsRuntime.escapeHTML;

  const el = {
    toggle: document.getElementById("friends-toggle"),
    count: document.getElementById("friends-count"),
    dock: document.getElementById("friends-dock"),
    close: document.getElementById("friends-close"),
    search: document.getElementById("friends-search-input"),
    list: document.getElementById("friends-list"),
    summary: document.getElementById("friends-summary"),
  };
  if (!el.toggle || !el.dock) return;

  const OFFLINE_KEY = "offline";
  const state = {
    open: false,
    connected: false,
    loading: false,
    error: "",
    groups: [],
    friends: [],
    filter: "",
    collapsed: loadCollapsed(),
    stale: true,
    refreshTimer: 0,
    tickTimer: 0,
  };

  /* ---------- 小工具 ---------- */
  function loadCollapsed() {
    try { return JSON.parse(localStorage.getItem("lol-loot-friends-collapsed") || "{}") || {}; } catch (_) { return {}; }
  }
  function saveCollapsed() {
    try { localStorage.setItem("lol-loot-friends-collapsed", JSON.stringify(state.collapsed)); } catch (_) {}
  }
  function profileIcon(icon) {
    if (!icon) return "/image-unavailable.svg";
    return `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/profile-icons/${icon}.jpg`)}`;
  }
  function championIcon(championId) {
    return `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/champion-icons/${championId}.png`)}`;
  }
  function formatDuration(ms) {
    const total = Math.max(0, Math.floor(ms / 1000));
    const minutes = Math.floor(total / 60);
    const seconds = total % 60;
    if (minutes >= 60) return `${Math.floor(minutes / 60)}:${String(minutes % 60).padStart(2, "0")}:${String(seconds).padStart(2, "0")}`;
    return `${minutes}:${String(seconds).padStart(2, "0")}`;
  }
  function relativeTime(iso) {
    const timestamp = Date.parse(iso || "");
    if (!Number.isFinite(timestamp)) return "";
    const elapsed = Date.now() - timestamp;
    if (elapsed < 60_000) return "刚刚";
    const minutes = Math.floor(elapsed / 60_000);
    if (minutes < 60) return `${minutes} 分钟前`;
    const hours = Math.floor(minutes / 60);
    if (hours < 24) return `${hours} 小时前`;
    const days = Math.floor(hours / 24);
    if (days < 30) return `${days} 天前`;
    return "一个月前";
  }

  /* ---------- 状态语义 ---------- */
  function presenceKind(friend) {
    const availability = friend.availability || "";
    if (!availability || availability === "offline" || availability === "none") return "offline";
    if (availability === "mobile") return "mobile";
    if (availability === "away") return "away";
    if (availability === "spectating") return "ingame";
    // Lobby members are online, not playing. Chat availability alone does not
    // describe LoL activity: the client also publishes its game phase.
    if (friend.gameStatus === "lobby") return "online";
    if (["inGame", "championSelect", "inQueue", "spectating"].includes(friend.gameStatus)) return "ingame";
    if (availability === "dnd") return "ingame";
    return "online";
  }
  const PRESENCE_WEIGHT = { ingame: 4, online: 3, away: 2, mobile: 1, offline: 0 };

  function statusHTML(friend, kind) {
    if (kind === "offline") {
      const seen = relativeTime(friend.lastSeenAt);
      return escapeHTML(seen ? `${seen}在线` : "离线");
    }
    if (kind === "mobile") return "手机在线";
    if (kind === "away") return "离开";
    if (friend.availability === "spectating") return "观战中";
    const product = (friend.product || "").toLowerCase();
    if (product && product !== "league_of_legends") {
      const label = friend.productName || "其他产品";
      return escapeHTML(friend.gameStatus === "inGame" ? `${label} · 对局中` : label);
    }
    switch (friend.gameStatus) {
      case "inGame": {
        const parts = [friend.queueLabel || "对局中"];
        if (friend.championName) parts.push(friend.championName);
        const started = Number(friend.gameStartedAt);
        const duration = Number.isFinite(started) && started > 0 ? ` · <b data-started="${started}">${formatDuration(Date.now() - started)}</b>` : "";
        return escapeHTML(parts.join(" · ")) + duration;
      }
      case "championSelect": return "英雄选择中";
      case "inQueue": return escapeHTML(friend.queueLabel ? `匹配中 · ${friend.queueLabel}` : "匹配中");
      case "spectating": return "观战中";
      case "lobby": {
        const size = Number(friend.partySize), capacity = Number(friend.partyCapacity);
        const validSize = Number.isInteger(size) && size > 0 && size <= 100;
        const validCapacity = Number.isInteger(capacity) && capacity >= size && capacity <= 100;
        if (validSize && validCapacity) return escapeHTML(`${size}/${capacity} ${friend.queueLabel || "组队大厅"}`);
        const party = validSize ? `${size} 人组队` : "组队大厅";
        return escapeHTML(friend.queueLabel ? `${party} · ${friend.queueLabel}` : party);
      }
    }
    if (kind === "ingame") return "游戏中";
    return escapeHTML(friend.statusMessage ? `在线 · ${friend.statusMessage}` : "在线");
  }

  /* ---------- 数据 ---------- */
  async function loadFriends(source = "direct") {
    if (!state.connected || state.destroyed) return;
    if (state.loading) { state.refreshPending = true; state.refreshPendingSource = source; return; }
    if (typeof window !== "undefined") window.reportFlowDiagnostic?.("automatic_read_client", "request", { endpoint: "friends", source });
    state.loading = true;
    const generation = state.requestGeneration = Number(state.requestGeneration || 0) + 1;
    const controller = new AbortController();
    state.controller = controller;
    let timedOut = false;
    const timeout = setTimeout(() => { timedOut = true; controller.abort(); }, 10000);
    state.error = "";
    if (state.open && !state.friends.length) renderSkeleton();
    try {
      const response = await fetch("/api/social/friends", { headers: { Accept: "application/json" }, signal: controller.signal });
      if (!response.ok) throw new Error((await response.text()).trim() || `本地服务返回 HTTP ${response.status}`);
      const data = await response.json();
      if (generation !== state.requestGeneration || !state.connected || controller.signal.aborted || state.destroyed) return;
      state.groups = Array.isArray(data.groups) ? data.groups : [];
      state.friends = Array.isArray(data.friends) ? data.friends : [];
      state.stale = false;
      publishFriendPresence();
      if (state.open) startTick();
    } catch (error) {
      if (generation !== state.requestGeneration || state.destroyed || (error.name === "AbortError" && !timedOut)) return;
      state.stale = true;
      stopTick();
      state.error = timedOut ? "好友列表读取超时，请重试" : error?.message || "读取好友列表失败";
      window.reportFlowDiagnostic?.("local_request_client", "failed", { endpoint: "friends", httpStatus: Number(error?.status || 0), errorKind: timedOut ? "timeout" : error?.errorKind || (error?.status ? "http" : "network") });
    } finally {
      clearTimeout(timeout);
      if (generation !== state.requestGeneration) return;
      state.controller = null;
      state.loading = false;
      updateBadge();
      if (state.open) render();
      if (state.refreshPending && state.connected) {
        state.refreshPending = false;
        void loadFriends(state.refreshPendingSource || "event");
      }
    }
  }

  function publishFriendPresence() {
    window.dispatchEvent(new CustomEvent("deep-legends:friends-presence", { detail: { friends: state.friends } }));
  }

  function matchesFilter(friend) {
    if (!state.filter) return true;
    const query = state.filter;
    return [friend.gameName, friend.tagLine, friend.note, friend.statusMessage]
      .some((field) => String(field || "").toLowerCase().includes(query));
  }

  function buildSections() {
    const known = new Map(state.groups.map((group) => [group.id, true]));
    const buckets = new Map(state.groups.map((group) => [group.id, []]));
    const offlineCounts = new Map();
    const fallback = state.groups.find((group) => group.isMetaGroup) || state.groups[0];
    const offline = [];
    const homeGroup = (friend) => {
      if (known.has(friend.displayGroupId)) return friend.displayGroupId;
      if (known.has(friend.groupId)) return friend.groupId;
      return fallback ? fallback.id : null;
    };
    for (const friend of state.friends) {
      const groupId = homeGroup(friend);
      if (groupId === null) continue;
      if (presenceKind(friend) === "offline") {
        // 离线好友统一归入底部“离线”组（与客户端一致），但仍计入原分组总数。
        offline.push(friend);
        offlineCounts.set(groupId, (offlineCounts.get(groupId) || 0) + 1);
        continue;
      }
      buckets.get(groupId).push(friend);
    }
    const sections = state.groups.map((group) => {
      const members = buckets.get(group.id) || [];
      members.sort((a, b) => {
        const weight = PRESENCE_WEIGHT[presenceKind(b)] - PRESENCE_WEIGHT[presenceKind(a)];
        if (weight) return weight;
        return String(a.gameName).localeCompare(String(b.gameName), "zh-Hans-CN");
      });
      const total = members.length + (offlineCounts.get(group.id) || 0);
      return { key: `g${group.id}`, name: group.name, members, total, online: members.length, defaultCollapsed: Boolean(group.collapsed), offline: false };
    });
    offline.sort((a, b) => (Date.parse(b.lastSeenAt || "") || 0) - (Date.parse(a.lastSeenAt || "") || 0));
    sections.push({ key: OFFLINE_KEY, name: "离线", members: offline, total: offline.length, online: 0, defaultCollapsed: true, offline: true });
    return sections;
  }

  function isCollapsed(section) {
    if (state.filter) return false;
    const preference = state.collapsed[section.key];
    return typeof preference === "boolean" ? preference : section.defaultCollapsed;
  }

  /* ---------- 渲染 ---------- */
  function renderSkeleton() {
    el.list.setAttribute("aria-busy", "true");
    el.list.innerHTML = '<div class="friends-skeleton" aria-hidden="true"><span></span><span></span><span></span></div>';
  }

  function renderEmpty(icon, text, retry) {
    const icons = {
      disconnected: '<path d="M8.5 9.5a3.2 3.2 0 1 1 3.2 3.2M2.8 20.4c.7-3.1 3.1-4.9 6-4.9 1.2 0 2.3.3 3.2.9"/><path d="m15.5 15.5 5 5m0-5-5 5"/>',
      search: '<circle cx="10.5" cy="10.5" r="6.5"/><path d="m16 16 5 5"/>',
      empty: '<circle cx="9" cy="8" r="3.4"/><path d="M2.8 20c.7-3.2 3.2-5 6.2-5s5.5 1.8 6.2 5"/><circle cx="17" cy="9" r="2.6"/><path d="M16.4 15.2c2.5.2 4.3 1.8 4.8 4.3"/>',
    };
    el.list.setAttribute("aria-busy", "false");
    el.list.innerHTML = `<div class="friends-empty"><svg viewBox="0 0 24 24" aria-hidden="true">${icons[icon] || icons.empty}</svg><span>${text}</span>${retry ? '<button id="friends-retry" class="text-button" type="button">重试</button>' : ""}</div>`;
  }

  function renderFriendRow(friend, offlineSection) {
    const kind = presenceKind(friend);
    const masked=window.deepLegendsPrivacy?.masked();
    const displayName=masked?window.deepLegendsPrivacy.name(friend,{index:Math.max(0,state.friends.indexOf(friend)),context:"friends"}):friend.gameName;
    const nameTitle = masked?displayName:`${friend.gameName}${friend.tagLine ? ` #${friend.tagLine}` : ""}`;
    const note = !masked && friend.note ? `<span class="friend-note">· ${escapeHTML(friend.note)}</span>` : "";
    const tag = !masked && friend.tagLine ? `<span class="friend-tag">#${escapeHTML(friend.tagLine)}</span>` : "";
    const champion = !offlineSection && kind === "ingame" && ["inGame", "championSelect"].includes(friend.gameStatus) && friend.championId && (friend.product || "league_of_legends") === "league_of_legends"
      ? `<img class="friend-champion" data-queued-src="${championIcon(friend.championId)}" alt="" loading="lazy" decoding="async">`
      : "";
    return `<button class="friend-row${offlineSection ? " is-offline" : ""}" type="button" role="listitem" data-player-ref="${escapeHTML(friend.playerRef || "")}" data-tooltip="${escapeHTML(nameTitle)}" data-tooltip-overflow=".friend-game-name" data-tooltip-size="compact"${friend.playerRef ? "" : " disabled"}>
      <span class="friend-avatar">${masked?'<span class="game-icon" aria-hidden="true">◉</span>':`<img data-queued-src="${profileIcon(friend.icon)}" alt="" loading="lazy" decoding="async">`}<span class="friend-presence ${kind}"></span></span>
      <span class="friend-copy">
        <span class="friend-name"><span class="friend-player-name"><span class="friend-game-name">${escapeHTML(displayName)}</span>${tag}</span>${note}</span>
        <span class="friend-status ${kind}">${statusHTML(friend, kind)}</span>
      </span>
      ${champion}<span class="friend-open-hint" aria-hidden="true">战绩 ›</span>
    </button>`;
  }

  function render() {
    if (!state.connected) { renderEmpty("disconnected", "未连接英雄联盟客户端<br>登录并进入大厅后自动读取好友"); updateSummary(); return; }
    if (state.error && !state.friends.length) { renderEmpty("empty", escapeHTML(state.error), true); updateSummary(); return; }
    if (state.loading && !state.friends.length) { renderSkeleton(); return; }
    const sections = buildSections();
    if (!state.friends.length) { renderEmpty("empty", "客户端好友列表为空"); updateSummary(); return; }
    if (!el.list.querySelector("[data-friends-group]")) el.list.replaceChildren();
    const rows = new Map();
    for(const row of el.list.querySelectorAll(".friend-row")){const key=row.dataset.playerRef||"";if(!rows.has(key))rows.set(key,[]);rows.get(key).push(row);}
    const groups = new Map([...el.list.querySelectorAll("[data-friends-group]")].map(group => [group.dataset.friendsGroup, group]));
    const retained = new Set();
    for (const section of sections) {
      if (!section.total && section.offline) continue;
      let group = groups.get(section.key);
      if (!group) {
        group = document.createElement("section"); group.dataset.friendsGroup = section.key;
        group.innerHTML = `<button class="friends-group-head" type="button" data-group-key="${section.key}"><span class="friends-group-arrow" aria-hidden="true"></span><span class="friends-group-name"></span><span class="friends-group-count"></span></button><div class="friends-group-members" role="list"></div>`;
      }
      retained.add(group);
      const head = group.firstElementChild, members = group.lastElementChild;
      const collapsed = isCollapsed(section);
      head.classList.toggle("is-offline-group", section.offline);
      head.setAttribute("aria-expanded", String(!collapsed));
      setText(head.querySelector(".friends-group-arrow"), collapsed ? "▸" : "▾");
      setText(head.querySelector(".friends-group-name"), section.name);
      const count = section.offline ? `${section.total}` : `<b>${section.online}</b> / ${section.total}`;
      if (head.querySelector(".friends-group-count").innerHTML !== count) head.querySelector(".friends-group-count").innerHTML = count;
      members.hidden = collapsed;
      let matching = 0;
      for (const [index, friend] of section.members.entries()) {
        const key = friend.playerRef;
        const template = document.createElement("template"); template.innerHTML = renderFriendRow(friend, section.offline);
        let row = rows.get(key||"")?.shift();
        if (!row) row = template.content.firstElementChild;
        else patchFriendNode(row, template.content.firstElementChild);
        row.hidden = !matchesFilter(friend); if (!row.hidden) matching++;
        if (members.children[index] !== row) members.insertBefore(row, members.children[index] || null);
        retained.add(row);
      }
      group.hidden = Boolean(state.filter && !matching);
      const position = sections.slice(0, sections.indexOf(section)).filter(value => value.total || !value.offline).length;
      if (el.list.children[position] !== group) el.list.insertBefore(group, el.list.children[position] || null);
    }
    for (const row of el.list.querySelectorAll(".friend-row")) if (!retained.has(row)) row.remove();
    for (const group of groups.values()) if (!retained.has(group)) group.remove();
    let notice = el.list.querySelector(".friends-stale-notice");
    if (state.stale) {
      if (!notice) { notice = document.createElement("div"); notice.className = "friends-stale-notice"; notice.setAttribute("role", "alert"); el.list.prepend(notice); }
      const markup = `<strong>好友列表可能已过期</strong><span>${escapeHTML(state.error || "上次读取结果仍可查看，正在等待更新")}</span><button id="friends-retry" class="text-button" type="button">重试</button>`;
      if (notice.innerHTML !== markup) notice.innerHTML = markup;
    } else notice?.remove();
    el.list.setAttribute("aria-busy", "false");
    updateSummary();
  }

  function setText(node, value) { if (node.textContent !== value) node.textContent = value; }

  // Patch only changed fields. Images with the same URL keep their decoded node;
  // changed images replace it only once their replacement has loaded.
  function patchFriendNode(node, fresh) {
    if (node.nodeType === 3) { if (node.data !== fresh.data) node.data = fresh.data; return; }
    if (node.tagName === "IMG") {
      const url = fresh.getAttribute("data-queued-src");
      if(url===(node.getAttribute("data-queued-src")||node.getAttribute("src"))){node._friendImageURL=null;return;}
      if(node._friendImageURL===url)return;
      node._friendImageURL=url;
      const replacement = new Image();
      replacement.className = fresh.className; replacement.alt = "";
      replacement.onload = () => { if (node.isConnected && node._friendImageURL === url) node.replaceWith(replacement); };
      replacement.src = url;
      return;
    }
    for (const attr of [...node.attributes]) if (!fresh.hasAttribute(attr.name) && attr.name !== "hidden") node.removeAttribute(attr.name);
    for (const attr of fresh.attributes) if (node.getAttribute(attr.name) !== attr.value) node.setAttribute(attr.name, attr.value);
    for (let i = 0; i < fresh.childNodes.length; i++) {
      const next = fresh.childNodes[i], old = node.childNodes[i];
      if (!old) node.append(next.cloneNode(true));
      else if (old.nodeType !== next.nodeType || old.nodeName !== next.nodeName) node.replaceChild(next.cloneNode(true), old);
      else patchFriendNode(old, next);
    }
    while (node.childNodes.length > fresh.childNodes.length) node.lastChild.remove();
  }

  function updateSummary() {
    if (!state.connected || !state.friends.length) { el.summary.textContent = ""; return; }
    const online = state.friends.filter((friend) => presenceKind(friend) !== "offline").length;
    el.summary.innerHTML = `在线 <b>${online}</b> / ${state.friends.length}`;
  }

  function updateBadge() {
    const online = state.friends.filter((friend) => presenceKind(friend) !== "offline").length;
    el.count.textContent = String(online);
    el.count.hidden = !state.connected || !state.friends.length;
    el.toggle.dataset.tooltip = state.connected ? `好友（在线 ${online} / ${state.friends.length}）` : "好友（未连接客户端）";
    if (el.toggle.hasAttribute("aria-describedby")) document.dispatchEvent(new CustomEvent("deep-legends:tooltip-hide", { detail: { anchor: el.toggle } }));
  }

  /* ---------- 对局时长每秒原位刷新，避免整列表重绘 ---------- */
  function tick_suppressed() {
    return Boolean(document.hidden || document.documentElement?.hasAttribute?.("data-in-game"));
  }
  function updateDurations() {
    for (const node of el.list.querySelectorAll("[data-started]")) {
      node.textContent = formatDuration(Date.now() - Number(node.dataset.started));
    }
  }
  // 后台或对局中暂停每秒刷新，恢复可见且离开对局后立即补刷并重启
  function startTick() {
    stopTick();
    if (!state.open || state.destroyed || tick_suppressed()) return;
    state.tickTimer = setInterval(updateDurations, 1_000);
  }
  function stopTick() { clearInterval(state.tickTimer); state.tickTimer = 0; }
  function sync_tick() {
    if (state.destroyed) return;
    if (!state.open || tick_suppressed()) { stopTick(); return; }
    if (!state.tickTimer) { updateDurations(); startTick(); }
  }

  /* ---------- 打开 / 收起 ---------- */
  function setOpen(open) {
    if (state.open === open) return;
    state.open = open;
    el.toggle.setAttribute("aria-expanded", String(open));
    if (open) {
      el.dock.classList.add("is-open");
      render();
      void loadFriends();
      startTick();
      el.search.focus({ preventScroll: true });
    } else {
      el.dock.classList.remove("is-open");
      stopTick();
      if (el.dock.contains(document.activeElement)) el.toggle.focus();
    }
  }

  window.addEventListener("deep-legends:privacy-changed",render);
  /* ---------- 事件 ---------- */
  el.toggle.addEventListener("click", () => setOpen(!state.open));
  el.close.addEventListener("click", () => setOpen(false));

  el.search.addEventListener("input", () => {
    state.filter = el.search.value.trim().toLowerCase();
    render();
  });

  el.list.addEventListener("click", (event) => {
    const retry = event.target.closest("#friends-retry");
    if (retry) { void loadFriends("manual"); return; }
    const groupHead = event.target.closest(".friends-group-head");
    if (groupHead) {
      if (state.filter) return;
      const key = groupHead.dataset.groupKey;
      const sections = buildSections();
      const section = sections.find((item) => item.key === key);
      state.collapsed[key] = section ? !isCollapsed(section) : true;
      saveCollapsed();
      const collapsed = state.collapsed[key];
      groupHead.setAttribute("aria-expanded", String(!collapsed));
      setText(groupHead.querySelector(".friends-group-arrow"), collapsed ? "▸" : "▾");
      groupHead.nextElementSibling.hidden = collapsed;
      return;
    }
    const row = event.target.closest(".friend-row");
    if (!row?.dataset.playerRef) return;
    const friend=state.friends.find(value=>value.playerRef===row.dataset.playerRef);
    window.dispatchEvent(new CustomEvent("deep-legends:open-player", {
      detail: { playerRef: row.dataset.playerRef, gameName: friend?.gameName, tagLine: friend?.tagLine, region: "cn", source: "search" },
    }));
    setOpen(false);
  });

  // 头像 / 英雄小图加载失败时退回占位图（error 不冒泡，用捕获阶段委托）。
  el.list.addEventListener("error", (event) => {
    const image = event.target;
    if (!(image instanceof HTMLImageElement) || image.dataset.fallback) return;
    image.dataset.fallback = "1";
    image.src = "/image-unavailable.svg";
  }, true);

  document.addEventListener("pointerdown", (event) => {
    if (!state.open) return;
    if (el.dock.contains(event.target) || el.toggle.contains(event.target)) return;
    setOpen(false);
  });

  document.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || !state.open) return;
    if (document.querySelector("dialog[open]")) return;
    event.stopPropagation();
    setOpen(false);
  }, true);

  el.toggle.disabled = true;
  updateBadge();
  const onStatus = (event) => {
    const connected = Boolean(event.detail?.connected);
    if (connected === state.connected) return;
    state.connected = connected;
    el.toggle.disabled = !connected;
    if (connected) {
      state.stale = true;
      void loadFriends();
    } else {
      state.requestGeneration = Number(state.requestGeneration || 0) + 1;
      state.controller?.abort();
      state.loading = false;
      state.refreshPending = false;
      clearTimeout(state.refreshTimer);
      state.refreshTimer = 0;
      state.groups = [];
      state.friends = [];
      publishFriendPresence();
      state.error = "";
      updateBadge();
      if (state.open) render();
    }
  };
  if (window.deepLegendsSections) window.deepLegendsSections.listen("deep-legends:status", onStatus);
  else window.addEventListener("deep-legends:status", onStatus);

  window.addEventListener("deep-legends:friends-updated", () => {
    if (!state.connected) return;
    if (state.refreshTimer) return;
    state.refreshTimer = setTimeout(() => { state.refreshTimer = 0; state.stale = true; if (state.open) render(); void loadFriends("event"); }, 300);
  });

  // 监听窗口可见性、对局阶段与 :root[data-in-game] 属性变化，即时启停时长定时器
  document.addEventListener("visibilitychange", sync_tick);
  window.addEventListener("deep-legends:gameflow", sync_tick);
  const in_game_observer = typeof MutationObserver === "function" && document.documentElement
    ? new MutationObserver(sync_tick)
    : null;
  in_game_observer?.observe(document.documentElement, { attributes: true, attributeFilter: ["data-in-game"] });

  function disposeFriends() {
    state.destroyed = true;
    stopTick();
    document.removeEventListener("visibilitychange", sync_tick);
    window.removeEventListener("deep-legends:gameflow", sync_tick);
    in_game_observer?.disconnect();
    state.requestGeneration = Number(state.requestGeneration || 0) + 1;
    state.controller?.abort();
    clearTimeout(state.refreshTimer);
    state.refreshPending = false;
  }
  window.addEventListener("deep-legends:dispose", disposeFriends, { once: true });
  window.addEventListener("beforeunload", disposeFriends, { once: true });

  window.deepLegendsFriendsReady = true;
  window.deepLegendsSections?.register("friends", () => {});
})();
